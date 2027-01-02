#!/usr/bin/env bash
#
# cn_smoke.sh — the lane smoke of the cn agent: one DN-role dnv_tgt with
# three dn agents, two CN-role dnv_tgt with a cn agent each, all of the test
# builds (dnv_tgt's and dnv-agent-test), each dnv_tgt with its role's
# start-up config and a core mask of its own, driven over gRPC by
# integtest/cnagentctl and integtest/dnagentctl, which play a minimal worker;
# the lane's kernel NVMe/TCP host is the pool's host.
# What it proves is cnagent.md's (Integration test plan).
#
#   integtest/cn_smoke.sh [--no-stage] [--cleanup-only] <ssh destination>
#
# The lane's name may come before or after the flags. --cleanup-only runs
# nothing of the smoke: it takes the lane, removes what an earlier run left
# (its processes, by the mark below; its kernel controllers, by address and
# port; its run folders; SPDK's files of processes gone), gives the hugepage
# pool back and checks the residue (integtest/lanelib.sh, lane_cleanup_only),
# and exits 0 when the lane is clean of it.
#
# It builds dnv-agent-test (go build -tags dnvtest) and both drivers,
# CGO_ENABLED=0 so that they run on the lane as they are, stages both builds
# of dnv_tgt (make -C dataplane stage; --no-stage uses the stage as it is),
# deploys the stage and checks the lane, takes the lane, reserves its
# hugepage pool and copies the binaries, the role configs and the helper
# below into a run folder there (integtest/lanelib.sh; dataplane.md DP26).
# Then the stages, each named in the output with the trace id its calls
# carry:
#
#   start     a DN-role dnv_tgt (its unit's core mask) and two CN-role ones
#             (the CN unit's mask, and a core of neither), each -s 1024; three
#             dn agents, each on a 2 GiB image file of its own, and a cn agent
#             beside each CN-role dnv_tgt, each agent with its own gRPC port,
#             NVMe/TCP port and local store
#   dn        SyncupDn of each dn agent: its disk, its store, its listener
#   sides     the pool's record (cnagentctl pool-req): one slice, a metadata
#             and a data group of two legs each over the three disk nodes;
#             each side's lvol, then the fence round of term 1: each side's leg
#             subsystem admitting cn1's host NQN of term 1 alone
#   pool      SyncupCn of each cn agent; cn2's cntlr the standby and cn1's the
#             primary at term 1, with the sides' confirmations relayed; the
#             primary builds the stack and serves the term; the worker records
#             the mirrors, the store and the volume created from its report
#             (cnagentctl apply-report) and sends both cntlrs again
#   host      the kernel host connects to the subsystem through both cntlrs'
#             listeners (native multipath: one namespace head, two paths, cn1's
#             optimized and cn2's inaccessible); a sampler records the host's
#             state of each path every 100 ms; a fio loop writes a 32 MiB range
#             of the namespace and reads it back (verify=crc32c, a fixed seed),
#             pass after pass
#   handover  the planned handover to cn2 at term 2: cn1's release in HOLD (its
#             listener optimized, its gates queueing), the fence round over
#             every side at once, cn2 promoted with the relayed confirmations,
#             then cn1's release in FLIP once cn2 serves, and its request with
#             no release once its gates have no base; no fio pass fails, and no
#             sample of the host shows every path inaccessible; the largest IO
#             latency since HOLD is logged (pause_s), and the time from FLIP to
#             every gate with no base
#   takeover  cn2's dnv_tgt killed (SIGKILL); once cn2's agent reports its data
#             plane gone, the takeover at term 3: the fence round, cn1 promoted;
#             it serves only after the whole lease plus margin; the pause of the
#             host's paths from the kill is logged (pause_s), and no fio pass
#             fails; then cn2's dnv_tgt started again: cn2's agent reports the
#             restart, takes its standby request at term 3, and the host's path
#             through it comes back, inaccessible
#   agent     cn1's agent killed (SIGKILL) and started again while fio runs:
#             the IO goes on; the restarted agent sends dnv_tgt no mutating call
#             (its log names each at Info, msg "tgt rpc"), sees no restart of
#             the data plane and reports the term served; cn2's agent sends
#             none either meanwhile; the largest IO latency from the kill on is
#             logged (pause_s)
#   verify    the fio loop ends after a whole pass, and one more fio run reads
#             the range back and verifies it (verify_only); the timings of the
#             run are logged
#   teardown  the kernel controllers of this run disconnected; the pool
#             deleted: SyncupCn with no cntlr, SyncupDn with no side; the
#             CN-role dnv_tgt list nothing, and the agents' stores keep no file
#             of the pool; the agents stopped; the DN stores unloaded and the
#             disks deleted by hand, so that dnv_tgt's listings hold no dnv
#             object; every dnv_tgt stopped, which must exit 0 with no
#             sanitizer finding
#
# At the end, also when a stage fails or a signal comes, the fio loop, the
# sampler, the kernel controllers of this run (by subsystem NQN, address and
# port; this script never disconnects another controller, since the lane's
# kernel may be the build host's too, and never unloads a module) and the
# agents are stopped, then lanelib.sh's release stops dnv_tgt, gives the
# hugepage pool back and checks that no SPDK process and no hugepage is left.
# The deploy and the release leave the kernel's NVMe controllers alone
# (LANE_KEEP_KERNEL_HOST=1). Every process the helper below starts on the
# lane (the agents, the fio loop, the sampler) carries the mark
# DNV_LANE_SUITE=cn_smoke in its environment, by which --cleanup-only and
# integtest/runner.sh's look at the lane find it. A failed stage prints the
# failure report the runner reads (lanelib.sh, lane_fail_report). The logs
# (the agents', each dnv_tgt's, the host's samples, the fio passes) land in
# integtest/bin/lane/cn_smoke-<run>/, with the replies the stages judged, the
# pool's record and the last request each cntlr was sent (rec/).
#
# Needs go and jq on this machine, where the gojq drop-in of integtest/bin
# stands in for a missing jq (built there when it is not), and nvme-cli, fio
# and jq on the lane (which dataplane/scripts/vm/setup.sh installs), whose
# kernel has native NVMe multipath on (nvme_core multipath=Y).
#
# Exit status: 0 when every stage passed; 1 when a stage failed, when a
# dnv_tgt did not stop cleanly or reported a sanitizer finding, or when
# residue is left; 2 on wrong use; 75 when the lane stays in use by another
# run for DNV_LOCK_WAIT seconds.
set -euo pipefail
shopt -s inherit_errexit

LANE_PROG=cn_smoke.sh
LANE_SUITE=cn_smoke
# The deploy's clean steps and the release leave the kernel's NVMe
# controllers alone, which the lane's kernel shares with the build host: the
# smoke disconnects its own (smoke_cleanup).
LANE_KEEP_KERNEL_HOST=1
# shellcheck source=lanelib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lanelib.sh"

usage() {
	awk 'NR >= 3 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0" >&2
	exit 2
}

# ---------------------------------------------------------------------------
# Constants
# ---------------------------------------------------------------------------

CLUSTER=0xc5
# The extent: the DN stores' cluster (common.MinDnExtSize).
EXTENT=$((64 << 20))
DISK_BYTES=$((2 << 30))
# The store's data clusters: the disk's extents but the first, which holds
# the store's metadata.
STORE_EXTENTS=$((DISK_BYTES / EXTENT - 1))
# The pool: its ids, each side of its data group DATA_EXT_CNT extents.
SP=0x20
SLICE=0x23
MD_GRP=0x24
DATA_GRP=0x29
DATA_EXT_CNT=4
TD=0x2e
TD_BYTES=$((128 << 20))
SS=0x2f
NS=0x30
NS_IDX=1
SUB_NQN=nqn.2026-12.io.dnv-smoke:cn-smoke-vol
HOST_NQN=nqn.2026-12.io.dnv-smoke:cn-smoke-host
ADDR=127.0.0.1
# Per leg, 1-indexed: its group, its id, its side, the dn agent of the side.
LEG_GRP=("" "$MD_GRP" "$MD_GRP" "$DATA_GRP" "$DATA_GRP")
LEG=("" 0x25 0x27 0x2a 0x2c)
LEG_SIDE=("" 0x26 0x28 0x2b 0x2d)
LEG_DN=("" 1 2 2 3)
LEGS=(1 2 3 4)
# Per dn agent, 1-indexed.
DN=("" 0xd1 0xd2 0xd3)
DN_GRPC=("" 29591 29592 29593)
DN_TR=("" 4591 4592 4593)
# Per cn agent, 1-indexed: the CN, its cntlr of the pool and the cntlr's
# cntlid slot, the agent's gRPC port and its host-facing listener's port.
CN=("" 0xc1 0xc2)
CNTLR=("" 0x21 0x22)
SLOT=("" 0 1)
CN_GRPC=("" 29581 29582)
CN_TR=("" 4581 4582)
CN_CAPACITY=1099511627776
# The pool's terms: the creation's, the planned handover's, the takeover's.
TERM_CREATE=1
TERM_HANDOVER=2
TERM_TAKEOVER=3
# Each dnv_tgt's -s: the lab's CN size; three processes of the role units'
# sizes would take more of the lane's pool than it holds.
DN_MEM=1024
CN_MEM=1024
# The second CN-role dnv_tgt's core: one of neither role unit's mask.
CN2_MASK=0x4
# The fio load: the range of each pass, from the namespace's start, and the
# seed of its offsets and data; the loop ends by itself after FIO_MAX_S.
FIO_MIB=32
FIO_SEED=24301
FIO_MAX_S=1800
# The gate's longest suspend deadline (ms; common.MaxGateSuspendMs): the
# bound of an IO held from HOLD to FLIP.
HOLD_MAX_MS=20000
SYNCUP_TIMEOUT=60
# How long a syncup is sent again while the agent answers that removals are
# left, as the worker does.
RESEND_S=60
FRESH_TIMEOUT=30
SERVE_TIMEOUT=120
EXPORT_TIMEOUT=120
# The bound of the host's paths reaching a state, a kernel controller's
# reconnect among them.
PATHS_TIMEOUT=120
# The jq program that keeps, of an agent's log, the method of each call to
# dnv_tgt that is no read (agent/tgt's IsRead: a method with a "get" word, or
# one of the three reads named otherwise). Lines that are no JSON are skipped.
JQ_MUTATIONS='fromjson? | select(.msg == "tgt rpc")
	| select(((.method // "") | split("_") | index("get")) == null)
	| select(.method != "dnv_tgt_probe_bdev" and .method != "dnv_mirror_read_superblock"
		and .method != "dnvtest_read_raw")
	| .method'

# State. STAGE and TRACE are the stage the run is in and its trace id, which
# lanelib.sh's own failure reports name too (LANE_STAGE_NOW, LANE_TRACE_NOW).
STAGE="(setup)"
TRACE=cnsmoke-setup
LANE_STAGE_NOW=$STAGE LANE_TRACE_NOW=$TRACE
POOL_REV=0
DNREV=("" 0 0 0)
CNREV=("" 0 0)
declare -A AGENT_STARTS=() AGENT_LOG=()
AGENTS=(dn1 dn2 dn3 cn1 cn2)
LEG_NQN=("" "" "" "" "")
LEG_EXT=("" "" "" "" "")
# HOST_OF[c,t]: cntlr c's host NQN of term t.
declare -A HOST_OF=()
HOST_ID=
DEV=
REC=
REC_DIR=
# What the last fence round's sides reported: the legs, the term, the host.
CONF_LEGS=
CONF_TERM=
CONF_HOST=
# ON_LANE is 1 once the run folder on the lane holds the helper: from then on
# the exit handler stops what the stages started.
ON_LANE=0
FIO_STARTED=0
WATCH_STARTED=0
# The pool's lease plus margin in seconds, from its record: a takeover's
# least wait.
LEASE_WAIT_S=
# The timings the verify stage logs.
declare -A TIMING=()

# ---------------------------------------------------------------------------
# Logging and assertions
# ---------------------------------------------------------------------------

# stage NAME TEXT names the step for a failure, the smoke's own and
# lanelib.sh's, and sets the trace id that every driver call of the step
# carries, and so every record the agents log for it.
stage() {
	STAGE="$1: $2"
	TRACE="cnsmoke-$1"
	LANE_STAGE_NOW=$STAGE LANE_TRACE_NOW=$TRACE
	printf '\n=== %s: %s   [trace_id %s]\n' "$1" "$2" "$TRACE"
}

# fail REASON...: the stage's failure report, as the runner reads it.
fail() {
	lane_fail_report "$STAGE" "$TRACE" "$*"
	exit 1
}

# jqr JSON FILTER: the filter's raw output over JSON.
jqr() { jq -r "$2" <<< "$1"; }

# want GOT WANT WHAT
want() { [[ $1 == "$2" ]] || fail "$3: got '$1', want '$2'"; }

# want_ok JSON WHAT PATH...: each row at PATH of JSON is RES_STATUS_OK.
want_ok() {
	local json=$1 what=$2 path status
	shift 2
	for path; do
		status=$(jqr "$json" "$path.status // \"absent\"")
		[[ $status == RES_STATUS_OK ]] ||
			fail "$what: $path is $status ($(jqr "$json" "$path.details // \"\""))"
	done
}

# k ID: the JSON key of an id in a map of the replies, decimal and quoted.
k() { printf '"%d"' "$1"; }

# save NAME TEXT: TEXT kept as NAME.json in the run's local log folder.
save() { printf '%s\n' "$2" > "$LANE_LOCAL/$1.json"; }

# secs_between FROM TO: TO - FROM in seconds, two decimals.
secs_between() { awk -v a="$1" -v b="$2" 'BEGIN { printf "%.2f\n", b - a }'; }

# ---------------------------------------------------------------------------
# The lane side: the helper, run as root in the run folder
# ---------------------------------------------------------------------------

HELPER_TEXT=$(
	cat << 'EOF'
# cn_smoke_helper.sh — cn_smoke.sh's commands on the lane, run as root:
#   bash cn_smoke_helper.sh <command> <arg>...
set -u
export PATH=$PATH:/usr/sbin:/sbin LC_ALL=C
# The suite's mark: every process this helper starts carries it, so that a
# cleanup-only run and the runner's look at the lane find it.
export DNV_LANE_SUITE=cn_smoke
[[ -e /etc/dnv-test-vm ]] || { echo "no marker /etc/dnv-test-vm: nothing done" >&2; exit 1; }
cmd=${1:-}
shift

# exe_is PID BIN: process PID runs BIN.
exe_is() {
	local exe
	exe=$(readlink "/proc/$1/exe" 2> /dev/null) || return 1
	exe=${exe% (deleted)}
	[[ $exe == "$(readlink -f "$2")" || $exe == "$2" ]]
}

# pid_of PIDFILE: the pid the file holds.
pid_of() {
	local pid
	pid=$(cat "$1" 2> /dev/null) || return 1
	[[ $pid =~ ^[0-9]+$ ]] || return 1
	printf '%s\n' "$pid"
}

# ours ADDR PORTS NQN: the kernel's NVMe/TCP controllers of this run, those
# of subsystem NQN at ADDR and a port of PORTS (blank-separated), one line
# each: name, port, host NQN, state.
ours() {
	local addr=$1 ports=$2 nqn=$3 c a p port
	for c in /sys/class/nvme/nvme*; do
		[[ -r $c/subsysnqn && $(cat "$c/transport" 2> /dev/null) == tcp ]] || continue
		[[ $(cat "$c/subsysnqn") == "$nqn" ]] || continue
		a=,$(cat "$c/address" 2> /dev/null),
		[[ $a == *",traddr=$addr,"* ]] || continue
		port=
		for p in $ports; do
			[[ $a == *",trsvcid=$p,"* ]] && port=$p
		done
		[[ -n $port ]] || continue
		printf '%s %s %s %s\n' "${c##*/}" "$port" "$(cat "$c/hostnqn" 2> /dev/null)" \
			"$(cat "$c/state" 2> /dev/null)"
	done
}

# paths ADDR PORTS NQN: one word per controller of this run, by port:
# port:state:ana, the ANA state of its path to the namespace (none while
# the host has none).
paths() {
	local name port host state ana n out=()
	while read -r name port host state; do
		ana=none
		for n in /sys/class/nvme/"$name"/nvme*c*n*; do
			[[ -r $n/ana_state ]] && { ana=$(cat "$n/ana_state" 2> /dev/null); break; }
		done
		out+=("$port:$state:$ana")
	done < <(ours "$@" | sort -k2)
	echo "${out[*]}"
}

# head_of CTRL: the namespace head of the controller's subsystem,
# /dev/nvme<i>n<j>.
head_of() {
	local s n b
	for s in /sys/class/nvme-subsystem/nvme-subsys*; do
		[[ -e $s/$1 ]] || continue
		for n in "$s"/nvme*n*; do
			b=${n##*/}
			[[ $b =~ ^nvme[0-9]+n[0-9]+$ && -b /dev/$b ]] && { printf '/dev/%s\n' "$b"; return 0; }
		done
	done
	return 1
}

# fio_args DEV MIB SEED: the fio job of every pass: MIB from the device's
# start written at random 4 KiB offsets, each block once, its data and its
# order from SEED, then read back and verified.
fio_args() {
	printf '%s\n' --name=cnsmoke "--filename=$1" --direct=1 --ioengine=libaio --iodepth=8 \
		--rw=randwrite --bs=4k "--size=${2}M" --verify=crc32c --verify_fatal=1 --do_verify=1 \
		--randrepeat=1 "--randseed=$3" --verify_state_save=0 --output-format=json
}

# fio_judge JSON: the job's error and its largest IO latency in ns, of a
# fio JSON output.
fio_judge() {
	jq -r '[([.jobs[].error] | max // -1), ([.jobs[] | (.write.lat_ns.max // 0),
		(.read.lat_ns.max // 0)] | max // 0)] | @tsv' "$1" 2> /dev/null
}

case $cmd in
mpath) # nvme_core's native multipath is on
	[[ $(cat /sys/module/nvme_core/parameters/multipath 2> /dev/null) == Y ]]
	;;
now) # this machine's time, in seconds since the epoch
	echo "$EPOCHREALTIME"
	;;
mkimg) # PATH BYTES: a sparse image file
	rm -f "$1" && truncate -s "$2" "$1"
	;;
start) # PIDFILE LOG BIN ARG...: BIN in a session of its own, output to LOG
	pidfile=$1 log=$2 bin=$3
	shift 2
	rm -f "$pidfile"
	# shellcheck disable=SC2016 # the started shell's own script
	setsid bash -c 'echo $$ > "$1"; shift; exec "$@"' cn-smoke-start "$pidfile" "$@" \
		>> "$log" 2>&1 < /dev/null &
	end=$((SECONDS + 10))
	while ((SECONDS < end)); do
		pid=$(pid_of "$pidfile") && exe_is "$pid" "$bin" && { echo "$pid"; exit 0; }
		sleep 0.1
	done
	echo "$bin did not start; $log ends:" >&2
	tail -n 20 "$log" >&2
	exit 1
	;;
stop) # PIDFILE BIN SIG SECS: SIG to the process, then wait up to SECS for its end
	pid=$(pid_of "$1") && exe_is "$pid" "$2" || { rm -f "$1"; echo "not running"; exit 0; }
	kill -"$3" "$pid"
	end=$((SECONDS + $4))
	while exe_is "$pid" "$2" && ((SECONDS < end)); do sleep 0.1; done
	if exe_is "$pid" "$2"; then
		echo "still running $4 s after SIG$3"
		exit 1
	fi
	rm -f "$1"
	echo stopped
	;;
tgt_kill) # DIR NAME BIN: kill -9 the dnv_tgt NAME, as a crash; prints the time of the kill
	dir=$1 name=$2 bin=$3
	pid=$(pid_of "$dir/$name.pid") && exe_is "$pid" "$bin" || { echo "$name does not run" >&2; exit 1; }
	at=$EPOCHREALTIME
	kill -KILL "$pid"
	end=$((SECONDS + 30))
	while exe_is "$pid" "$bin" && ((SECONDS < end)); do sleep 0.1; done
	exe_is "$pid" "$bin" && { echo "$name: still there 30 s after SIGKILL" >&2; exit 1; }
	end=$((SECONDS + 10))
	while [[ ! -s $dir/$name.rc ]] && ((SECONDS < end)); do sleep 0.1; done
	# What SPDK leaves of a process killed: its socket, and its hugepage and
	# shared memory files, which hold their pages until removed.
	rm -f "$dir/$name.sock" "$dir/$name.sock.lock" /dev/hugepages/spdk_pid"$pid"map_* \
		/dev/shm/*_trace.pid"$pid" /dev/shm/spdk_pid"$pid"*
	rm -rf /var/run/dpdk/spdk_pid"$pid"
	echo "$at"
	;;
rpc) # SOCK METHOD [PARAMS]: one JSON-RPC call; its result as one line of JSON
	python3 - "$@" << 'PY'
import json, socket, sys
sock, method = sys.argv[1], sys.argv[2]
req = {"jsonrpc": "2.0", "id": 1, "method": method}
if len(sys.argv) > 3 and sys.argv[3]:
    req["params"] = json.loads(sys.argv[3])
s = socket.socket(socket.AF_UNIX)
s.settimeout(60)
s.connect(sock)
s.sendall(json.dumps(req).encode())
dec = json.JSONDecoder()
buf = ""
while True:
    chunk = s.recv(1 << 16)
    if not chunk:
        sys.exit("%s: the connection closed before an answer" % method)
    buf += chunk.decode()
    try:
        ans, _ = dec.raw_decode(buf.lstrip())
        break
    except ValueError:
        continue
if "error" in ans:
    sys.exit("%s: %s" % (method, json.dumps(ans["error"])))
print(json.dumps(ans.get("result"), separators=(",", ":")))
PY
	;;
connect) # ADDR PORT NQN HOSTNQN HOSTID: a kernel NVMe/TCP controller
	command -v nvme > /dev/null || { echo "no nvme-cli on the lane" >&2; exit 1; }
	# Loaded if it is not; never unloaded.
	modprobe nvme-tcp 2> /dev/null
	nvme connect -t tcp -a "$1" -s "$2" -n "$3" --hostnqn "$4" --hostid "$5" \
		--nr-io-queues 2 --reconnect-delay 1 --ctrl-loss-tmo 600
	;;
ours) # ADDR PORTS NQN
	ours "$@"
	;;
paths) # ADDR PORTS NQN
	paths "$@"
	;;
wait_paths) # ADDR PORTS NQN WANT SECS: until every word of WANT is one of the paths' words
	addr=$1 ports=$2 nqn=$3 want=$4 end=$((SECONDS + $5))
	while :; do
		got=$(paths "$addr" "$ports" "$nqn")
		ok=1
		for w in $want; do
			[[ " $got " == *" $w "* ]] || ok=0
		done
		((ok)) && { echo "$got"; exit 0; }
		((SECONDS < end)) || { echo "the host's paths are '$got' after $5 s, want $want" >&2; exit 1; }
		sleep 0.2
	done
	;;
head) # ADDR PORTS NQN SECS: the namespace head, once a controller of this run is live and the head stands
	end=$((SECONDS + $4))
	while ((SECONDS < end)); do
		while read -r name _ _ state; do
			[[ $state == live ]] && dev=$(head_of "$name") && { echo "$dev"; exit 0; }
		done < <(ours "$1" "$2" "$3")
		sleep 0.2
	done
	echo "no namespace head for $3 within $4 s: $(paths "$1" "$2" "$3")" >&2
	exit 1
	;;
disconnect) # ADDR PORTS NQN: nvme disconnect of each controller of this run
	left=
	while read -r name _; do
		nvme disconnect -d "$name" > /dev/null 2>&1 && echo "disconnected $name"
	done < <(ours "$@")
	end=$((SECONDS + 15))
	while left=$(ours "$@") && [[ -n $left ]] && ((SECONDS < end)); do sleep 0.2; done
	[[ -z $left ]] || { echo "still connected: $left" >&2; exit 1; }
	;;
watch_run) # DIR ADDR PORTS NQN: a sample of the paths every 100 ms until DIR/watch.stop
	dir=$1
	shift
	echo $$ > "$dir/watch.pid"
	while [[ ! -e $dir/watch.stop ]]; do
		printf '%s %s\n' "$EPOCHREALTIME" "$(paths "$@")" >> "$dir/ana-samples.log"
		sleep 0.1
	done
	rm -f "$dir/watch.pid"
	;;
watch_start) # DIR ADDR PORTS NQN
	rm -f "$1/watch.stop"
	setsid bash "$0" watch_run "$@" > /dev/null 2>&1 < /dev/null &
	end=$((SECONDS + 10))
	until [[ -s $1/ana-samples.log ]] || ((SECONDS >= end)); do sleep 0.1; done
	[[ -s $1/ana-samples.log ]] || { echo "the sampler did not start" >&2; exit 1; }
	;;
watch_stop) # DIR
	[[ -e $1/ana-samples.log ]] || exit 0
	touch "$1/watch.stop"
	pid=$(pid_of "$1/watch.pid") || exit 0
	end=$((SECONDS + 5))
	while grep -qs watch_run "/proc/$pid/cmdline" && ((SECONDS < end)); do sleep 0.1; done
	grep -qs watch_run "/proc/$pid/cmdline" && kill -KILL -- "-$pid" 2> /dev/null
	exit 0
	;;
judge) # DIR FROM TO: the samples from FROM to TO: how many, the dark ones (no
	# live path optimized or non-optimized), the longest dark run, the first
	# dark sample, and the first light one after it
	awk -v from="$2" -v to="$3" '
	$1 >= from && $1 <= to {
		n++
		light = 0
		for (i = 2; i <= NF; i++) if ($i ~ /:live:(optimized|non-optimized)$/) light = 1
		if (!light) {
			dark++
			if (first == "") first = $1
			if (!run) runstart = $1
			run = 1
			lastdark = $1
		} else {
			if (run) { len = $1 - runstart; if (len > longest) longest = len; run = 0 }
			if (first != "" && resume == "") resume = $1
		}
	}
	END {
		if (run) { len = lastdark - runstart; if (len > longest) longest = len }
		printf "samples=%d dark=%d longest_dark_s=%.2f first_dark=%s resume=%s\n", n, dark,
			longest, (first == "" ? "none" : first), (resume == "" ? "none" : resume)
	}' "$1/ana-samples.log"
	;;
fio_run) # DIR DEV MIB SEED SECS: fio passes until DIR/fio.stop
	dir=$1 dev=$2 mib=$3 seed=$4 secs=$5
	echo $$ > "$dir/fio.pid"
	mapfile -t args < <(fio_args "$dev" "$mib" "$seed")
	n=0 bad=0 end=$((SECONDS + secs))
	echo "$n $bad" > "$dir/fio.status"
	while [[ ! -e $dir/fio.stop ]] && ((SECONDS < end)); do
		pass=$((n + bad + 1)) t0=$EPOCHREALTIME rc=0
		rm -f "$dir/fio.json"
		fio "${args[@]}" "--output=$dir/fio.json" >> "$dir/fio.log" 2>&1 || rc=$?
		read -r err lat < <(fio_judge "$dir/fio.json") || { err=unknown lat=0; }
		printf '%s %s %s %s %s %s\n' "$pass" "$t0" "$EPOCHREALTIME" "$rc" "${err:-unknown}" \
			"${lat:-0}" >> "$dir/fio-passes.log"
		if ((rc == 0)) && [[ $err == 0 || $err == unknown ]]; then
			n=$((n + 1))
		else
			bad=$((bad + 1))
			cp "$dir/fio.json" "$dir/fio.fail.$pass.json" 2> /dev/null
			echo "$(date -Is) pass $pass: exit status $rc, error $err" >> "$dir/fio.log"
		fi
		echo "$n $bad" > "$dir/fio.status.tmp" && mv "$dir/fio.status.tmp" "$dir/fio.status"
	done
	echo "$n $bad ended" > "$dir/fio.status"
	rm -f "$dir/fio.pid"
	;;
fio_start) # DIR DEV MIB SEED SECS
	command -v fio > /dev/null || { echo "no fio on the lane" >&2; exit 1; }
	rm -f "$1/fio.stop" "$1/fio.status" "$1/fio.pid"
	setsid bash "$0" fio_run "$@" > /dev/null 2>&1 < /dev/null &
	end=$((SECONDS + 10))
	until [[ -s $1/fio.status ]] || ((SECONDS >= end)); do sleep 0.1; done
	[[ -s $1/fio.status ]] || { echo "the fio loop did not start" >&2; exit 1; }
	;;
fio_status) # DIR: passes done and passes failed
	cat "$1/fio.status"
	;;
fio_stop) # DIR SECS: the loop asked to end after its pass; killed with its group after SECS
	dir=$1
	[[ -e $dir/fio.status ]] || { echo "no fio loop"; exit 0; }
	touch "$dir/fio.stop"
	pid=$(pid_of "$dir/fio.pid") || pid=
	end=$((SECONDS + $2))
	while [[ -n $pid ]] && grep -qs fio_run "/proc/$pid/cmdline" && ((SECONDS < end)); do sleep 0.2; done
	if [[ -n $pid ]] && grep -qs fio_run "/proc/$pid/cmdline"; then
		kill -KILL -- "-$pid" 2> /dev/null
		echo "$(cat "$dir/fio.status") killed after $2 s"
		exit 0
	fi
	cat "$dir/fio.status"
	;;
fio_verify) # DIR DEV MIB SEED: one run that reads the range back and verifies it
	mapfile -t args < <(fio_args "$2" "$3" "$4")
	# A fio that checks each block's header seed checks it against the seed
	# its own writes would use: off, where the option exists, for a run that
	# writes nothing.
	fio --cmdhelp=verify_header_seed 2>&1 | grep -q '^verify_header_seed' &&
		args+=(--verify_header_seed=0)
	rc=0
	fio "${args[@]}" --verify_only "--output=$1/fio-verify.json" >> "$1/fio.log" 2>&1 || rc=$?
	read -r err _ < <(fio_judge "$1/fio-verify.json") || err=unknown
	echo "$rc ${err:-unknown}"
	;;
fio_maxlat) # DIR FROM: the largest IO latency, in seconds, of the passes that ended after FROM
	awk -v from="$2" '$3 >= from && $6 > m { m = $6 } END { printf "%.2f\n", m / 1e9 }' \
		"$1/fio-passes.log"
	;;
lines) # FILE: its line count
	wc -l < "$1"
	;;
crashes) # DIR: Go's crash lines in the agents' logs of the run folder
	grep -E -n -a '^(panic|fatal error)' "$1"/agent-*.log
	;;
*)
	echo "unknown command '$cmd'" >&2
	exit 2
	;;
esac
EOF
)

# helper CMD ARG...: a helper command on the lane, as root.
helper() { lane_sudo bash "$LANE_DIR/cn_smoke_helper.sh" "$@"; }

# rpc NAME METHOD [PARAMS]: a call to the run's dnv_tgt NAME (dn, cn1,
# cn2); its result, or the stage fails.
rpc() {
	local name=$1 out
	shift
	out=$(helper rpc "$(lane_tgt_sock "$name")" "$@") || fail "$name's $1 failed: $out"
	printf '%s\n' "$out"
}

# lane_now: the lane's time, in seconds since the epoch.
lane_now() { helper now; }

# lane_put PATH TEXT: TEXT into PATH on the lane, as the ssh user.
lane_put() {
	printf '%s\n' "$2" | ssh "${DNV_SSH[@]}" "$LANE" "cat > $(lane_q "$1")" ||
		fail "cannot write $1 on the lane"
}

# wait_paths WANT...: until the host's paths show every word of WANT.
wait_paths() {
	local out
	out=$(helper wait_paths "$ADDR" "${CN_TR[*]:1}" "$SUB_NQN" "$*" "$PATHS_TIMEOUT" 2>&1) ||
		fail "$out"
	lane_say "the host's paths: $out"
}

# ---------------------------------------------------------------------------
# The agents and the drivers
# ---------------------------------------------------------------------------

# dnctl I SUBCOMMAND FLAG...: dnagentctl on the lane against dn agent I,
# under the stage's trace id; its one line of JSON on stdout, its notes on
# stderr, its exit status (non-zero on a gRPC error or a code other than
# --expect-code).
dnctl() {
	local i=$1 sub=$2
	shift 2
	lane_run "$DNCTL_BIN" "$sub" --addr "$ADDR:${DN_GRPC[i]}" \
		--cluster "$CLUSTER" --dn "${DN[i]}" --trace-id "$TRACE" "$@"
}

# cnctl C SUBCOMMAND FLAG...: cnagentctl on the lane against cn agent C, as
# dnctl.
cnctl() {
	local c=$1 sub=$2
	shift 2
	lane_run "$CNCTL_BIN" "$sub" --addr "$ADDR:${CN_GRPC[c]}" \
		--cluster "$CLUSTER" --cn "${CN[c]}" --trace-id "$TRACE" "$@"
}

# dnctl_ok, cnctl_ok: dnctl and cnctl, failing the stage when they fail.
dnctl_ok() {
	local out
	out=$(dnctl "$@") || fail "dnagentctl $2 of dn$1 failed: $out"
	printf '%s\n' "$out"
}
cnctl_ok() {
	local out
	out=$(cnctl "$@") || fail "cnagentctl $2 of cn$1 failed: $out"
	printf '%s\n' "$out"
}

# agent_start NAME: agent NAME (dn1, dn2, dn3, cn1, cn2) started, its log a
# new file of the run folder.
agent_start() {
	local name=$1 i=${1:2} log
	AGENT_STARTS[$name]=$((${AGENT_STARTS[$name]:-0} + 1))
	log=$LANE_DIR/agent-$name.${AGENT_STARTS[$name]}.log
	AGENT_LOG[$name]=$log
	lane_say "start $name's agent, log ${log##*/}"
	case $name in
	dn*)
		helper start "$LANE_DIR/agent-$name.pid" "$log" "$AGENT_BIN" dn \
			--disk "$LANE_DIR/$name.img" --disk-kind aio \
			--tgt-socket "$(lane_tgt_sock dn)" \
			--grpc-network tcp --grpc-address "$ADDR:${DN_GRPC[i]}" \
			--tr-type tcp --adr-fam ipv4 --tr-addr "$ADDR" --tr-svc-id "${DN_TR[i]}" \
			--local-store "$LANE_DIR/store-$name" > /dev/null
		;;
	cn*)
		helper start "$LANE_DIR/agent-$name.pid" "$log" "$AGENT_BIN" cn \
			--capacity "$CN_CAPACITY" --tgt-socket "$(lane_tgt_sock "$name")" \
			--grpc-network tcp --grpc-address "$ADDR:${CN_GRPC[i]}" \
			--tr-type tcp --adr-fam ipv4 --tr-addr "$ADDR" --tr-svc-id "${CN_TR[i]}" \
			--local-store "$LANE_DIR/store-$name" > /dev/null
		;;
	esac || fail "$name's agent did not start"
}

# agent_stop NAME SIG SECS: agent NAME stopped by SIG, waited for up to SECS.
agent_stop() {
	local out
	out=$(helper stop "$LANE_DIR/agent-$1.pid" "$AGENT_BIN" "$2" "$3") || fail "$1's agent: $out"
}

# agent_wait NAME: agent NAME answers and its startup pass is over.
agent_wait() {
	local name=$1 i=${1:2} out
	case $name in
	dn*)
		out=$(dnctl_ok "$i" get-dn-size --wait 60)
		want "$(jqr "$out" .size)" "$DISK_BYTES" "$name's GetDnSize"
		;;
	cn*)
		out=$(cnctl_ok "$i" get-cn-size --wait 60)
		want "$(jqr "$out" .size)" "$CN_CAPACITY" "$name's GetCnSize"
		;;
	esac
}

# agent_log NAME [FROM]: agent NAME's current log, from line FROM on.
agent_log() {
	local out
	out=$(lane_sudo tail -n +"${2:-1}" "${AGENT_LOG[$1]}") || fail "cannot read ${AGENT_LOG[$1]}"
	printf '%s\n' "$out"
}

# mutations TEXT: the methods of the mutating calls a log text records.
mutations() { jq -R -r "$JQ_MUTATIONS" <<< "$1"; }

# want_no_mutation TEXT WHAT: a log text records no mutating call.
want_no_mutation() {
	local m
	m=$(mutations "$1")
	[[ -z $m ]] || fail "$2 sent dnv_tgt mutating calls: $(tr '\n' ' ' <<< "$m")"
}

# ---------------------------------------------------------------------------
# The minimal worker
# ---------------------------------------------------------------------------

# syncup_dn I [FLAG...]: SyncupDn of dn agent I at its next revision, with
# the FLAGs (its sides, --formatted).
syncup_dn() {
	local i=$1
	shift
	DNREV[i]=$((DNREV[i] + 1))
	dnctl_ok "$i" syncup-dn --revision "${DNREV[i]}" --extent-size "$EXTENT" \
		--tr-addr "$ADDR" --tr-svc-id "${DN_TR[i]}" --timeout "$SYNCUP_TIMEOUT" "$@"
}

# dn_sides I: the --side flags of dn agent I's sides.
dn_sides() {
	local l
	for l in "${LEGS[@]}"; do
		((LEG_DN[l] == $1)) && printf '%s\n' --side "$SP:${LEG[l]}:${LEG_SIDE[l]}"
	done
	return 0
}

# side_sync L [FLAG...]: SyncupSide of leg L's side at the pool's revision.
side_sync() {
	local l=$1
	shift
	dnctl_ok "${LEG_DN[l]}" syncup-side --revision "$POOL_REV" --sp "$SP" \
		--leg "${LEG[l]}" --side "${LEG_SIDE[l]}" --grp "${LEG_GRP[l]}" \
		--ext-cnt "${LEG_EXT[l]}" --sp-level readwrite --timeout "$SYNCUP_TIMEOUT" "$@"
}

# fence_of JSON: a side's reply's fence as "term host confirmed".
fence_of() { jqr "$1" '.side_info.fence | "\(.term) \(.host_nqn) \(.confirmed // false)"'; }

# fence_round TERM HOST: the worker's fence round (dnv-worker.md RW24): every
# side's SyncupSide with the fence {TERM, HOST}, provisioned, at the pool's
# revision, all at once; then each side's confirmation, from its reply or,
# while its disk node still waits for the old host's controllers to go, from
# a poll of the side's reports. CONF_* keep what the sides reported, which
# the new primary's request relays.
fence_round() {
	local term=$1 host=$2 l out dir pids=() err
	dir=$LANE_LOCAL/fence-$term
	mkdir -p "$dir"
	for l in "${LEGS[@]}"; do
		side_sync "$l" --provisioned --fence-term "$term" --fence-host "$host" \
			> "$dir/side$l.json" 2> "$dir/side$l.err" &
		pids[l]=$!
	done
	for l in "${LEGS[@]}"; do
		if ! wait "${pids[l]}"; then
			err=$(cat "$dir/side$l.err" "$dir/side$l.json")
			fail "the fence round of term $term: leg ${LEG[l]}'s side: $err"
		fi
	done
	for l in "${LEGS[@]}"; do
		out=$(cat "$dir/side$l.json")
		if [[ $(jqr "$out" '.side_info.export_info.status') != RES_STATUS_OK ||
			$(fence_of "$out") != "$term $host true" ]]; then
			lane_say "leg ${LEG[l]}'s side: fence $(fence_of "$out"); waiting for its confirmation"
			out=$(dnctl_ok "${LEG_DN[l]}" wait-export --sp "$SP" --leg "${LEG[l]}" \
				--side "${LEG_SIDE[l]}" --fence-term "$term" --fence-host "$host" \
				--timeout "$EXPORT_TIMEOUT")
		fi
		want "$(fence_of "$out")" "$term $host true" "leg ${LEG[l]}'s side's fence"
	done
	CONF_LEGS=$(IFS=,; echo "${LEG[*]:1}")
	CONF_TERM=$term
	CONF_HOST=$host
	lane_say "the sides confirmed the fence of term $term for $host"
}

# cntlr_sync C ROLE TERM [FLAG...]: cntlr C's SyncupCntlr: the pool's record
# as C's request in ROLE at TERM and the pool's revision, sent again while
# the agent answers that removals are left.
cntlr_sync() {
	local c=$1 role=$2 term=$3 out
	shift 3
	out=$(cnctl_ok "$c" syncup-cntlr --req "$REC" --sp "$SP" --cntlr "${CNTLR[c]}" \
		--slot "${SLOT[c]}" --tr-addr "$ADDR" --tr-svc-id "${CN_TR[c]}" --role "$role" \
		--term "$term" --revision "$POOL_REV" --resend-for "$RESEND_S" \
		--sent "$REC_DIR/sent-cn$c.json" --timeout "$SYNCUP_TIMEOUT" "$@")
	save "$TRACE-cn$c-$role-rev$POOL_REV" "$out"
	printf '%s\n' "$out"
}

# cntlr_primary C TERM: cntlr C's request as the pool's primary at TERM,
# relaying what the last fence round's sides reported.
cntlr_primary() {
	[[ $CONF_TERM == "$2" ]] || fail "no fence round of term $2 to relay (the last is '$CONF_TERM')"
	cntlr_sync "$1" primary "$2" --fence-legs "$CONF_LEGS" --fence-term "$CONF_TERM" \
		--fence-host "$CONF_HOST"
}

# cntlr_standby C TERM RELEASE: cntlr C's request as a standby at TERM, with
# RELEASE (none, hold or flip).
cntlr_standby() { cntlr_sync "$1" standby "$2" --release "$3"; }

# wait_cntlr C FLAG...: cnagentctl wait-cntlr of cntlr C.
wait_cntlr() {
	local c=$1 out
	shift
	out=$(cnctl_ok "$c" wait-cntlr --sp "$SP" --cntlr "${CNTLR[c]}" --timeout "$SERVE_TIMEOUT" "$@")
	save "$TRACE-cn$c-wait" "$out"
	printf '%s\n' "$out"
}

# check_cntlr C: a fresh round of cntlr C, its code not judged.
check_cntlr() {
	cnctl "$1" check-cntlr --fresh --sp "$SP" --cntlr "${CNTLR[$1]}" \
		--timeout "$FRESH_TIMEOUT" || true
}

# record_from JSON: the worker's write of the pool's records from its
# primary's report JSON (cnagentctl apply-report).
record_from() {
	local out
	lane_put "$REC_DIR/report.json" "$1"
	out=$(cnctl_ok 1 apply-report --req "$REC" --reply "$REC_DIR/report.json" --out "$REC")
	lane_say "the pool's record: $(jqr "$out" '.changes | join("; ")')"
}

# want_primary JSON WHAT TERM: a primary's report at TERM: every row of its
# stack OK, both mirrors running at TERM, the gate passing IO on its base,
# the term served.
want_primary() {
	local json=$1 what=$2 term=$3 l g
	want_ok "$json" "$what" ".cntlr_info.ss_id_to_subsystem[$(k "$SS")]" \
		".cntlr_info.ns_id_to_namespace[$(k "$NS")]" ".cntlr_info.ns_id_to_gate[$(k "$NS")]" \
		".cntlr_info.slice_id_to_concat[$(k "$SLICE")]" \
		".cntlr_info.slice_id_to_store[$(k "$SLICE")]" \
		".cntlr_info.td_id_to_volume[$(k "$TD")].slice_id_to_lvol[$(k "$SLICE")]"
	for l in "${LEGS[@]}"; do
		want_ok "$json" "$what" ".cntlr_info.leg_id_to_leg[$(k "${LEG[l]}")]"
	done
	for g in "$MD_GRP" "$DATA_GRP"; do
		want_ok "$json" "$what" ".cntlr_info.grp_id_to_mirror[$(k "$g")]"
		want "$(jqr "$json" ".cntlr_info.grp_id_to_mirror_info[$(k "$g")] | \"\(.state) \(.term)\"")" \
			"MIRROR_STATE_RUNNING $term" "$what: group $g's mirror"
	done
	want "$(jqr "$json" ".cntlr_info.ns_id_to_gate_info[$(k "$NS")] | \"\(.mode) \(.state)\"")" \
		"GATE_MODE_PASS GATE_STATE_ACTIVE" "$what: the gate"
	want "$(jqr "$json" '.cntlr_info.term_served // "0"')" "$term" "$what: term_served"
}

# want_standby JSON WHAT: a standby's report: its subsystem and its gate
# stand, the gate with no base, nothing left of a stack.
want_standby() {
	local json=$1 what=$2
	want_ok "$json" "$what" ".cntlr_info.ss_id_to_subsystem[$(k "$SS")]" \
		".cntlr_info.ns_id_to_gate[$(k "$NS")]"
	want "$(jqr "$json" ".cntlr_info.ns_id_to_gate_info[$(k "$NS")].state")" \
		GATE_STATE_NO_BASE "$what: the gate"
	want "$(jqr "$json" '.cntlr_info.term_served // "0"')" 0 "$what: term_served"
	want "$(jqr "$json" '.cntlr_info.stack_left // false')" false "$what: stack_left"
}

# tgt_ana C: the ANA state of the namespace's group at cntlr C's listener,
# as dnv_tgt lists it.
tgt_ana() {
	local out
	out=$(rpc "cn$1" nvmf_subsystem_get_listeners "{\"nqn\": \"$SUB_NQN\"}")
	jqr "$out" "[.[] | select(.address.trsvcid == \"${CN_TR[$1]}\") | .ana_states[]?
		| select(.ana_group == $NS_IDX) | .ana_state] | join(\",\")"
}

# want_no_stack C WHAT: cn C's dnv_tgt holds no leg controller and no store.
want_no_stack() {
	local out
	out=$(rpc "cn$1" bdev_nvme_get_controllers)
	want "$(jqr "$out" 'length')" 0 "$2: cn$1's leg controllers"
	out=$(rpc "cn$1" bdev_lvol_get_lvstores)
	want "$(jqr "$out" 'length')" 0 "$2: cn$1's stores"
}

# fio_count: the fio loop's passes done, after checking that none failed.
fio_count() {
	local n bad rest
	read -r n bad rest < <(helper fio_status "$LANE_DIR") || fail "no fio status"
	((bad == 0)) || fail "the fio loop failed $bad passes (fio.log, fio-passes.log)"
	printf '%s\n' "$n"
}

# wait_passes N SECS: until the fio loop has done N passes, within SECS.
wait_passes() {
	local end=$((SECONDS + $2)) n
	n=$(fio_count)
	while ((n < $1)); do
		((SECONDS < end)) || fail "the fio loop did only $n passes of $1 in $2 s"
		sleep 0.5
		n=$(fio_count)
	done
}

# judge FROM TO: the host's samples from FROM to TO (helper judge).
judge() {
	local out
	out=$(helper judge "$LANE_DIR" "$1" "$2") || fail "cannot judge the host's samples"
	printf '%s\n' "$out"
}

# field TEXT NAME: the value of NAME=value in TEXT.
field() { sed -n "s/.*\\b$2=\\([^ ]*\\).*/\\1/p" <<< "$1"; }

# ---------------------------------------------------------------------------
# The exit handler
# ---------------------------------------------------------------------------

# smoke_cleanup: what the stages started on the lane, in the order that
# leaves the kernel host nothing to wait for: the fio loop, the sampler, the
# kernel controllers of this run, the agents. dnv_tgt and the rest are
# lanelib's.
smoke_cleanup() {
	local a
	if ((FIO_STARTED)); then
		helper fio_stop "$LANE_DIR" 10 || lane_say "the fio loop did not stop"
	fi
	if ((WATCH_STARTED)); then
		helper watch_stop "$LANE_DIR" || lane_say "the sampler did not stop"
	fi
	helper disconnect "$ADDR" "${CN_TR[*]:1}" "$SUB_NQN" ||
		lane_say "a kernel controller of this run is left"
	if ((FIO_STARTED)); then
		helper fio_stop "$LANE_DIR" 30 > /dev/null || lane_say "the fio loop is left"
	fi
	for a in "${AGENTS[@]}"; do
		helper stop "$LANE_DIR/agent-$a.pid" "$AGENT_BIN" TERM 30 > /dev/null ||
			helper stop "$LANE_DIR/agent-$a.pid" "$AGENT_BIN" KILL 10 > /dev/null ||
			lane_say "$a's agent is left"
	done
	if [[ -n $REC_DIR ]]; then
		dnv_rsync -a "$LANE:$REC_DIR/" "$LANE_LOCAL/rec/" > /dev/null 2>&1 ||
			lane_say "could not fetch $REC_DIR"
	fi
}

# smoke_on_exit: the cleanup, then lanelib.sh's exit handler, whose stage
# line names the stage stage() last named when no report in this shell named
# one (most failure reports come from a command substitution,
# out=$(ctl_ok ...)).
smoke_on_exit() {
	local rc=$?
	set +e
	trap - EXIT
	if ((ON_LANE)); then
		smoke_cleanup
	fi
	(exit "$rc")
	lane_on_exit
}

# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------

no_stage=0 cleanup_only=0 words=()
while (($#)); do
	case "$1" in
	--no-stage) no_stage=1 ;;
	--cleanup-only) cleanup_only=1 ;;
	-h | --help) usage ;;
	-*) usage ;;
	*) words+=("$1") ;;
	esac
	shift
done
((${#words[@]} == 1)) || usage
((no_stage)) && export LANE_NO_STAGE=1

lane_init "${words[0]}"
if ((cleanup_only)); then
	lane_cleanup_only "$ADDR" "${CN_TR[@]:1}"
	exit 0
fi
lane_need_jq
trap smoke_on_exit EXIT

lane_role_env dn
DN_MASK=$LANE_MASK
lane_role_env cn
CN1_MASK=$LANE_MASK
((DN_MASK & CN1_MASK || DN_MASK & CN2_MASK || CN1_MASK & CN2_MASK)) &&
	lane_die "the core masks $DN_MASK, $CN1_MASK and $CN2_MASK overlap"

lane_say "build dnv-agent-test and the drivers"
(cd "$LANE_ROOT" && CGO_ENABLED=0 go build -tags dnvtest -o "$LANE_LOCAL/dnv-agent-test" ./cmd/dnv-agent) ||
	lane_die "dnv-agent-test does not build"
(cd "$LANE_ROOT" && CGO_ENABLED=0 go build -o "$LANE_LOCAL/dnagentctl" ./integtest/dnagentctl) ||
	lane_die "dnagentctl does not build"
(cd "$LANE_ROOT" && CGO_ENABLED=0 go build -o "$LANE_LOCAL/cnagentctl" ./integtest/cnagentctl) ||
	lane_die "cnagentctl does not build"
printf '%s\n' "$HELPER_TEXT" > "$LANE_LOCAL/cn_smoke_helper.sh"

lane_stage
lane_deploy
lane_lock
lane_check_stage
lane_hugepages_reserve 4096 $(((DN_MEM + 2 * CN_MEM + 1) / 2))
lane_prepare
lane_copy "$LANE_DIR" "$LANE_LOCAL/dnv-agent-test" "$LANE_LOCAL/dnagentctl" \
	"$LANE_LOCAL/cnagentctl" "$LANE_LOCAL/cn_smoke_helper.sh"
AGENT_BIN=$LANE_DIR/dnv-agent-test
DNCTL_BIN=$LANE_DIR/dnagentctl
CNCTL_BIN=$LANE_DIR/cnagentctl
TGT_BIN=$LANE_VM_STAGE/$LANE_TEST_TGT_REL
# The minimal worker's files, the ssh user's: the pool's record, the last
# request each cntlr was sent, the report a record write reads.
REC_DIR=$LANE_DIR/rec
lane_sudo install -d -m 0755 -o "$(lane_run id -un)" "$REC_DIR" ||
	lane_die "cannot make $REC_DIR on the lane"
REC=$REC_DIR/pool.json
ON_LANE=1

# --- start -------------------------------------------------------------------
stage start "a DN-role dnv_tgt with three dn agents, two CN-role dnv_tgt with a cn agent each"
helper mpath || fail "the lane's kernel has no native NVMe multipath (nvme_core multipath is not Y)"
for t in "$TERM_CREATE" "$TERM_HANDOVER" "$TERM_TAKEOVER"; do
	for c in 1 2; do
		out=$(dnctl_ok 1 host-nqn --sp "$SP" --cntlr "${CNTLR[c]}" --term "$t")
		HOST_OF[$c,$t]=$(jqr "$out" .host_nqn)
	done
done
HOST_ID=$(cnctl_ok 1 host-id --hostnqn "$HOST_NQN")
for l in "${LEGS[@]}"; do
	out=$(dnctl_ok 1 ns-id --sp "$SP" --leg "${LEG[l]}")
	LEG_NQN[l]=$(jqr "$out" .nqn)
done
# The kernel controllers a failed run of this smoke left.
left=$(helper ours "$ADDR" "${CN_TR[*]:1}" "$SUB_NQN") || fail "cannot list the kernel's controllers"
if [[ -n $left ]]; then
	lane_say "kernel controllers of an earlier run of this smoke: $left"
	helper disconnect "$ADDR" "${CN_TR[*]:1}" "$SUB_NQN" ||
		fail "the controllers of an earlier run do not go"
fi
lane_tgt_start dn test dn "$DN_MASK" "$DN_MEM"
lane_tgt_start cn1 test cn "$CN1_MASK" "$CN_MEM"
lane_tgt_start cn2 test cn "$CN2_MASK" "$CN_MEM"
for a in "${AGENTS[@]}"; do
	[[ $a == dn* ]] && helper mkimg "$LANE_DIR/$a.img" "$DISK_BYTES"
	lane_sudo mkdir -p "$LANE_DIR/store-$a"
	agent_start "$a"
done
for a in "${AGENTS[@]}"; do
	agent_wait "$a"
done

# --- dn ----------------------------------------------------------------------
stage dn "SyncupDn: each dn agent's disk, its store, its listener"
declare -a DN_INSTANCE STORE_NAME DISK_NAME
for i in 1 2 3; do
	mapfile -t sides < <(dn_sides "$i")
	out=$(syncup_dn "$i" "${sides[@]}")
	want_ok "$out" "dn$i's SyncupDn" .dn_info.disk_info .dn_info.lvstore_info \
		.dn_info.listener_info .dn_info.local_store_info
	want "$(jqr "$out" .dn_info.disk_counts.total_ext_cnt)" "$STORE_EXTENTS" "dn$i's store extents"
	DN_INSTANCE[i]=$(jqr "$out" .dn_info.data_plane.instance)
	STORE_NAME[i]=$(jqr "$out" .dn_info.lvstore_info.res_name)
	DISK_NAME[i]=$(jqr "$out" .dn_info.disk_info.res_name)
	out=$(syncup_dn "$i" --formatted "${sides[@]}")
	want_ok "$out" "dn$i's SyncupDn, formatted" .dn_info.disk_info .dn_info.lvstore_info
done
out=$(rpc dn dnv_tgt_get_info)
for i in 1 2 3; do
	want "${DN_INSTANCE[i]}" "$(jqr "$out" .instance)" "the instance dn$i read"
done

# --- sides -------------------------------------------------------------------
stage sides "the pool's record; each side's lvol, then the fence round of term $TERM_CREATE"
leg_flags=()
for l in "${LEGS[@]}"; do
	leg_flags+=(--leg "${LEG_GRP[l]}:${LEG[l]}:${LEG_SIDE[l]}:${DN[LEG_DN[l]]}:$ADDR:${DN_TR[LEG_DN[l]]}")
done
out=$(cnctl_ok 1 pool-req --sp "$SP" --slice "$SLICE" --md-grp "$MD_GRP" --data-grp "$DATA_GRP" \
	--extent-size "$EXTENT" --data-ext-cnt "$DATA_EXT_CNT" "${leg_flags[@]}" \
	--td "$TD" --td-size "$TD_BYTES" --nqn "$SUB_NQN" --ss "$SS" --ns "$NS" --ns-idx "$NS_IDX" \
	--host "$HOST_NQN")
lane_put "$REC" "$out"
save pool-record "$out"
slice_key=$(printf '%016x' "$SLICE")
md_ext=$(jqr "$out" ".id_to_slice[\"$slice_key\"].meta_grp_list[0].ext_cnt")
data_ext=$(jqr "$out" ".id_to_slice[\"$slice_key\"].data_grp_list[0].ext_cnt")
want "$data_ext" "$DATA_EXT_CNT" "the data group's ext_cnt in the record"
for l in "${LEGS[@]}"; do
	if [[ ${LEG_GRP[l]} == "$MD_GRP" ]]; then LEG_EXT[l]=$md_ext; else LEG_EXT[l]=$data_ext; fi
done
LEASE_WAIT_S=$(jqr "$out" '.bdev_conf.lease_conf | (.lease_ms + .margin_ms) / 1000')
lane_say "the record: the metadata group's sides of $md_ext extents, the data group's of" \
	"$data_ext; the lease plus margin $LEASE_WAIT_S s"
# The pool's creation: its primary cn1's cntlr at term 1, whose host each
# side's fence names from the first request on.
POOL_REV=1
for l in "${LEGS[@]}"; do
	out=$(side_sync "$l" --fence-term "$TERM_CREATE" --fence-host "${HOST_OF[1,$TERM_CREATE]}")
	want_ok "$out" "leg ${LEG[l]}'s side" .side_info.side_info
	dnctl_ok "${LEG_DN[l]}" wait-ready --sp "$SP" --leg "${LEG[l]}" --side "${LEG_SIDE[l]}" \
		--timeout 60 > /dev/null
done
# The sides reported ready: the record's sides provisioned.
POOL_REV=2
fence_round "$TERM_CREATE" "${HOST_OF[1,$TERM_CREATE]}"
subs=$(rpc dn nvmf_get_subsystems)
for l in "${LEGS[@]}"; do
	hosts=$(jq -r --arg n "${LEG_NQN[l]}" '.[] | select(.nqn == $n) | [.hosts[].nqn] | join(" ")' \
		<<< "$subs")
	want "$hosts" \
		"${HOST_OF[1,$TERM_CREATE]}" "leg ${LEG[l]}'s subsystem's hosts"
done

# --- pool --------------------------------------------------------------------
stage pool "SyncupCn; cn2 the standby, cn1 the primary at term $TERM_CREATE"
for c in 1 2; do
	CNREV[c]=1
	out=$(cnctl_ok "$c" syncup-cn --revision "${CNREV[c]}" --cntlr "$SP:${CNTLR[c]}" \
		--timeout "$SYNCUP_TIMEOUT")
	want_ok "$out" "cn$c's SyncupCn" .cn_info.listener_info .cn_info.local_store_info
	want "$(jqr "$out" .cn_info.data_plane.instance)" \
		"$(jqr "$(rpc "cn$c" dnv_tgt_get_info)" .instance)" "cn$c's instance"
done
out=$(cntlr_standby 2 "$TERM_CREATE" none)
want_standby "$out" "cn2's standby"
want "$(tgt_ana 2)" inaccessible "the standby's listener"
t_promote=$(lane_now)
cntlr_primary 1 "$TERM_CREATE" > /dev/null
out=$(wait_cntlr 1 --term-served "$TERM_CREATE")
TIMING[first_serve_s]=$(secs_between "$t_promote" "$(lane_now)")
want_primary "$out" "cn1's primary at term $TERM_CREATE" "$TERM_CREATE"
want "$(tgt_ana 1)" optimized "the primary's listener"
# The worker records what the report shows created, and sends both cntlrs
# the pool's new revision.
record_from "$out"
rec=$(lane_run cat "$REC")
save pool-record-created "$rec"
want "$(jqr "$rec" "[.id_to_slice[] | (.meta_grp_list + .data_grp_list)[] | .created // false] | all")" \
	true "the record's groups created"
want "$(jqr "$rec" ".id_to_slice[\"$slice_key\"].store_created // false")" true "the record's store created"
want "$(jqr "$rec" '.td_list[0].created // false')" true "the record's volume created"
POOL_REV=3
out=$(cntlr_primary 1 "$TERM_CREATE")
want_primary "$out" "cn1's primary with the record's created marks" "$TERM_CREATE"
out=$(cntlr_standby 2 "$TERM_CREATE" none)
want_standby "$out" "cn2's standby at the record's revision"

# --- host --------------------------------------------------------------------
stage host "the kernel host connects through both cntlrs; the sampler; the fio loop"
for c in 1 2; do
	helper connect "$ADDR" "${CN_TR[c]}" "$SUB_NQN" "$HOST_NQN" "$HOST_ID" ||
		fail "the kernel host's connect to cn$c failed"
done
DEV=$(helper head "$ADDR" "${CN_TR[*]:1}" "$SUB_NQN" 30) || fail "no namespace head: $DEV"
lane_say "the namespace head is $DEV"
wait_paths "${CN_TR[1]}:live:optimized" "${CN_TR[2]}:live:inaccessible"
helper watch_start "$LANE_DIR" "$ADDR" "${CN_TR[*]:1}" "$SUB_NQN" || fail "the sampler did not start"
WATCH_STARTED=1
helper fio_start "$LANE_DIR" "$DEV" "$FIO_MIB" "$FIO_SEED" "$FIO_MAX_S" || fail "the fio loop did not start"
FIO_STARTED=1
wait_passes 1 120

# --- handover ----------------------------------------------------------------
stage handover "cn1 to cn2 at term $TERM_HANDOVER: HOLD, the fence round, the promotion, FLIP"
# A planned handover starts once the primary reports its term served.
wait_cntlr 1 --term-served "$TERM_CREATE" > /dev/null
n_before=$(fio_count)
# The failover's transaction: cn2's cntlr the primary at term 2, cn1's a
# standby in HOLD.
POOL_REV=4
t_hold=$(lane_now)
out=$(cntlr_standby 1 "$TERM_HANDOVER" hold)
if [[ $(jqr "$out" '.cntlr_info.released // "0"') != "$TERM_HANDOVER" ]]; then
	out=$(wait_cntlr 1 --released "$TERM_HANDOVER")
fi
t_released=$(lane_now)
want "$(tgt_ana 1)" optimized "cn1's listener in HOLD"
want_no_stack 1 "cn1 released"
# The release reported: the sides fenced for cn2's host of term 2, then cn2
# promoted with their confirmations.
POOL_REV=5
fence_round "$TERM_HANDOVER" "${HOST_OF[2,$TERM_HANDOVER]}"
t_promote=$(lane_now)
out=$(cntlr_primary 2 "$TERM_HANDOVER")
if [[ $(jqr "$out" '.cntlr_info.term_served // "0"') == "$TERM_HANDOVER" ]]; then
	TIMING[handover_lease]=skipped
else
	TIMING[handover_lease]=waited
	out=$(wait_cntlr 2 --term-served "$TERM_HANDOVER")
fi
t_served=$(lane_now)
want_primary "$out" "cn2's primary at term $TERM_HANDOVER" "$TERM_HANDOVER"
want "$(tgt_ana 2)" optimized "cn2's listener"
# The new primary serves: cn1 in FLIP, then, its gates with no base, with
# no release.
POOL_REV=6
out=$(cntlr_standby 1 "$TERM_HANDOVER" flip)
t_flip=$(lane_now)
want "$(tgt_ana 1)" inaccessible "cn1's listener after FLIP"
out=$(wait_cntlr 1 --gates-no-base)
t_nobase=$(lane_now)
POOL_REV=7
out=$(cntlr_standby 1 "$TERM_HANDOVER" none)
want_standby "$out" "cn1's standby after the handover"
wait_paths "${CN_TR[1]}:live:inaccessible" "${CN_TR[2]}:live:optimized"
t_end=$(lane_now)
TIMING[handover_hold_s]=$(secs_between "$t_hold" "$t_flip")
TIMING[handover_release_s]=$(secs_between "$t_hold" "$t_released")
TIMING[handover_serve_s]=$(secs_between "$t_promote" "$t_served")
TIMING[handover_flip_nobase_s]=$(secs_between "$t_flip" "$t_nobase")
lane_say "HOLD to FLIP: ${TIMING[handover_hold_s]} s (the gates' queue deadline is" \
	"$((HOLD_MAX_MS / 1000)) s); the lease ${TIMING[handover_lease]}; FLIP to every gate of" \
	"cn1 with no base: ${TIMING[handover_flip_nobase_s]} s"
verdict=$(judge "$t_hold" "$t_end")
lane_say "the host's samples from HOLD to the end: $verdict"
(($(field "$verdict" samples) >= 10)) || fail "too few samples of the host's paths: $verdict"
want "$(field "$verdict" dark)" 0 "samples with every path of the host inaccessible"
wait_passes $((n_before + 2)) 180
TIMING[handover_pause_s]=$(helper fio_maxlat "$LANE_DIR" "$t_hold")
lane_say "pause_s=${TIMING[handover_pause_s]} (handover: the largest IO latency of the fio" \
	"passes since HOLD, an IO the gates held until FLIP; no sample with every path inaccessible)"

# --- takeover ----------------------------------------------------------------
stage takeover "cn2's dnv_tgt killed; cn1 takes over at term $TERM_TAKEOVER; cn2's dnv_tgt back"
old_instance=$(jqr "$(rpc cn2 dnv_tgt_get_info)" .instance)
n_before=$(fio_count)
t_kill=$(helper tgt_kill "$LANE_DIR" cn2 "$TGT_BIN") || fail "cn2's dnv_tgt was not killed: $t_kill"
# lanelib forgets the process killed and reports what its log holds.
lane_tgt_stop cn2 > "$LANE_LOCAL/tgt-cn2-killed.txt" 2>&1 || true
cat "$LANE_LOCAL/tgt-cn2-killed.txt"
! grep -q 'sanitizer or assert lines' "$LANE_LOCAL/tgt-cn2-killed.txt" ||
	fail "cn2's dnv_tgt's log holds sanitizer or assert lines"
# The worker's detection: cn2's agent reports its data plane gone (an
# error verdict, no data plane read, or its listener's row not OK).
end=$((SECONDS + 30))
while :; do
	out=$(cnctl 2 check-cn --fresh --timeout 10 2> /dev/null) || true
	if [[ -n $out ]] && [[ $(jqr "$out" '.agent_reply.code // 0') != 0 ||
		$(jqr "$out" '.cn_info.data_plane // null') == null ||
		$(jqr "$out" '.cn_info.listener_info.status // "absent"') != RES_STATUS_OK ]]; then
		break
	fi
	((SECONDS < end)) || fail "cn2's agent does not report its data plane gone: $out"
	sleep 0.5
done
t_detect=$(lane_now)
save "$TRACE-cn2-detected" "$out"
# The takeover's transaction: cn1's cntlr the primary at term 3.
POOL_REV=8
fence_round "$TERM_TAKEOVER" "${HOST_OF[1,$TERM_TAKEOVER]}"
t_promote=$(lane_now)
out=$(cntlr_primary 1 "$TERM_TAKEOVER")
out=$(wait_cntlr 1 --term-served "$TERM_TAKEOVER")
t_served=$(lane_now)
TIMING[takeover_serve_s]=$(secs_between "$t_promote" "$t_served")
awk -v s="${TIMING[takeover_serve_s]}" -v w="$LEASE_WAIT_S" 'BEGIN { exit !(s >= w) }' ||
	fail "cn1 served ${TIMING[takeover_serve_s]} s after its promotion: a takeover waits" \
		"the lease plus margin, $LEASE_WAIT_S s"
want_primary "$out" "cn1's primary at term $TERM_TAKEOVER" "$TERM_TAKEOVER"
want "$(tgt_ana 1)" optimized "cn1's listener at term $TERM_TAKEOVER"
wait_paths "${CN_TR[1]}:live:optimized"
# A second of samples past the path's return.
sleep 1
verdict=$(judge "$t_kill" "$(lane_now)")
resume=$(field "$verdict" resume)
[[ $resume != none ]] || fail "the host's samples show no path back after the kill: $verdict"
TIMING[takeover_pause_s]=$(secs_between "$t_kill" "$resume")
TIMING[takeover_detect_s]=$(secs_between "$t_kill" "$t_detect")
lane_say "pause_s=${TIMING[takeover_pause_s]} (takeover: the host's paths, from the kill to a live" \
	"optimized path; detection ${TIMING[takeover_detect_s]} s, promotion to served" \
	"${TIMING[takeover_serve_s]} s; $verdict)"
wait_passes $((n_before + 2)) 180
TIMING[takeover_io_max_lat_s]=$(helper fio_maxlat "$LANE_DIR" "$t_kill")
lane_say "the largest IO latency since the kill: ${TIMING[takeover_io_max_lat_s]} s"
# cn2's dnv_tgt again: its agent reports the restart and its cntlr, lost
# with the old instance, until its standby request of term 3.
lane_tgt_start cn2 test cn "$CN2_MASK" "$CN_MEM"
instance=$(jqr "$(rpc cn2 dnv_tgt_get_info)" .instance)
[[ $instance != "$old_instance" ]] || fail "cn2's dnv_tgt's instance did not change"
end=$((SECONDS + 60))
while :; do
	out=$(cnctl 2 check-cn --fresh --timeout "$FRESH_TIMEOUT" 2> /dev/null) || true
	[[ -n $out && $(jqr "$out" '.cn_info.data_plane.instance // ""') == "$instance" ]] && break
	((SECONDS < end)) || fail "cn2's agent does not read the new instance: $out"
	sleep 0.5
done
want "$(jqr "$out" '.obs_stamp.data_plane_restarted // false')" true "cn2's stamp after its dnv_tgt's restart"
out=$(check_cntlr 2)
save "$TRACE-cn2-lost" "$out"
want "$(jqr "$out" ".cntlr_info.ss_id_to_subsystem[$(k "$SS")].reason // \"\"")" \
	RES_REASON_DATA_PLANE_RESTARTED "cn2's cntlr before its request of term $TERM_TAKEOVER"
out=$(cntlr_standby 2 "$TERM_TAKEOVER" none)
want_standby "$out" "cn2's standby at term $TERM_TAKEOVER"
want "$(tgt_ana 2)" inaccessible "cn2's listener at term $TERM_TAKEOVER"
wait_paths "${CN_TR[1]}:live:optimized" "${CN_TR[2]}:live:inaccessible"

# --- agent -------------------------------------------------------------------
stage agent "cn1's agent killed and started again while fio runs"
out=$(cnctl_ok 1 check-cn --fresh --timeout "$FRESH_TIMEOUT")
start_before=$(jqr "$out" .obs_stamp.agent_start_time)
first_log=$(agent_log cn1)
mark2=$(($(helper lines "${AGENT_LOG[cn2]}") + 1))
n0=$(fio_count)
t_akill=$(lane_now)
agent_stop cn1 KILL 10
wait_passes $((n0 + 1)) 120
agent_start cn1
agent_wait cn1
out=$(cnctl_ok 1 check-cn --fresh --timeout "$FRESH_TIMEOUT")
want_ok "$out" "cn1's round after its restart" .cn_info.listener_info .cn_info.local_store_info
want "$(jqr "$out" '.obs_stamp.data_plane_restarted // false')" false \
	"the data plane's restart after an agent's"
[[ $(jqr "$out" .obs_stamp.agent_start_time) != "$start_before" ]] ||
	fail "cn1's agent_start_time did not change with its restart"
out=$(cnctl_ok 1 check-cntlr --fresh --sp "$SP" --cntlr "${CNTLR[1]}" --timeout "$FRESH_TIMEOUT")
save "$TRACE-cn1-restarted" "$out"
want_primary "$out" "cn1's primary after its agent's restart" "$TERM_TAKEOVER"
n1=$(fio_count)
wait_passes $((n1 + 1)) 120
TIMING[agent_pause_s]=$(helper fio_maxlat "$LANE_DIR" "$t_akill")
lane_say "pause_s=${TIMING[agent_pause_s]} (agent: the largest IO latency of the fio passes" \
	"since cn1's agent's SIGKILL, over its restart)"
# What the restarted agent sent: reads alone; its first start's log, the
# check that the judge sees mutating calls at all, names them.
log=$(agent_log cn1)
want_no_mutation "$log" "cn1's restarted agent"
m=$(mutations "$first_log" | sort -u | tr '\n' ' ')
for want_m in nvmf_create_subsystem dnv_gate_create bdev_nvme_attach_controller dnv_mirror_create \
	bdev_lvol_create_lvstore bdev_lvol_create nvmf_subsystem_listener_set_ana_state; do
	[[ " $m" == *" $want_m "* ]] || fail "cn1's first log names no $want_m: $m"
done
log=$(agent_log cn2 "$mark2")
want_no_mutation "$log" "cn2's agent, while cn1's restarted,"

# --- verify ------------------------------------------------------------------
stage verify "the fio loop ends after a whole pass; the range read back once more"
out=$(helper fio_stop "$LANE_DIR" 180)
FIO_STARTED=0
read -r n bad rest <<< "$out"
[[ $rest == ended ]] || fail "the fio loop did not end by itself: $out"
((bad == 0 && n > 0)) || fail "the fio loop: $out (fio.log, fio-passes.log)"
lane_say "the fio loop: $n passes, none failed"
out=$(helper fio_verify "$LANE_DIR" "$DEV" "$FIO_MIB" "$FIO_SEED") || fail "fio's verify run: $out"
read -r rc err <<< "$out"
[[ $rc == 0 && ($err == 0 || $err == unknown) ]] ||
	fail "fio's verify run: exit status $rc, error $err (fio.log, fio-verify.json)"
helper watch_stop "$LANE_DIR" || fail "the sampler did not stop"
WATCH_STARTED=0
mapfile -t keys < <(printf '%s\n' "${!TIMING[@]}" | sort)
for key in "${keys[@]}"; do
	lane_say "timing: $key=${TIMING[$key]}"
done

# --- teardown ----------------------------------------------------------------
stage teardown "the pool deleted; every object of the run goes; every dnv_tgt stops cleanly"
helper disconnect "$ADDR" "${CN_TR[*]:1}" "$SUB_NQN" ||
	fail "the kernel controllers of this run do not go"
POOL_REV=9
for c in 1 2; do
	CNREV[c]=$((CNREV[c] + 1))
	end=$((SECONDS + 60))
	while :; do
		out=$(cnctl_ok "$c" syncup-cn --revision "${CNREV[c]}" --resend-for "$RESEND_S" \
			--timeout "$SYNCUP_TIMEOUT")
		files=$(lane_sudo ls -1 "$LANE_DIR/store-cn$c")
		grep -qE '^(cntlr|term|made|clone-bm)-' <<< "$files" || break
		((SECONDS < end)) || fail "cn$c's store keeps $(tr '\n' ' ' <<< "$files")"
		sleep 1
	done
	want "$(jqr "$(rpc "cn$c" bdev_get_bdevs)" length)" 0 "cn$c's bdevs left"
	want "$(jqr "$(rpc "cn$c" bdev_lvol_get_lvstores)" length)" 0 "cn$c's stores left"
	want "$(jqr "$(rpc "cn$c" bdev_nvme_get_controllers)" length)" 0 "cn$c's controllers left"
	want "$(jqr "$(rpc "cn$c" nvmf_get_subsystems)" '[.[].subtype] | join(" ")')" Discovery \
		"cn$c's subsystems left"
done
for i in 1 2 3; do
	out=$(syncup_dn "$i" --formatted)
	want_ok "$out" "dn$i's SyncupDn with no side" .dn_info.disk_info .dn_info.lvstore_info
	out=$(dnctl_ok "$i" check-dn --fresh --timeout "$FRESH_TIMEOUT")
	want "$(jqr "$out" .dn_info.disk_counts.free_ext_cnt)" "$STORE_EXTENTS" "dn$i's free extents"
	files=$(lane_sudo ls -1 "$LANE_DIR/store-dn$i")
	! grep -qE '^(side|fence)-' <<< "$files" || fail "dn$i's store keeps $files"
done
out=$(rpc dn nvmf_get_subsystems)
want "$(jqr "$out" '[.[] | select(.nqn | startswith("nqn.2024-01.io.dnv:"))] | length')" 0 \
	"dnv's subsystems left on the disk node"
out=$(rpc dn bdev_lvol_get_lvols)
want "$(jqr "$out" length)" 0 "lvols left on the disk node"
for a in "${AGENTS[@]}"; do
	agent_stop "$a" TERM 30
done
for i in 1 2 3; do
	rpc dn bdev_lvol_unload_lvstore "{\"lvs_name\": \"${STORE_NAME[i]}\"}" > /dev/null
	rpc dn bdev_aio_delete "{\"name\": \"${DISK_NAME[i]}\"}" > /dev/null
done
want "$(jqr "$(rpc dn bdev_get_bdevs)" length)" 0 "bdevs left on the disk node"
want "$(jqr "$(rpc dn bdev_lvol_get_lvstores)" length)" 0 "stores left on the disk node"
want "$(jqr "$(rpc dn nvmf_get_subsystems)" '[.[].subtype] | join(" ")')" Discovery \
	"subsystems left on the disk node"
if crashes=$(helper crashes "$LANE_DIR"); then
	fail "an agent crashed: $crashes"
fi
for name in cn1 cn2 dn; do
	lane_tgt_stop "$name" || fail "$name's dnv_tgt did not stop cleanly (above)"
done
out=$(helper ours "$ADDR" "${CN_TR[*]:1}" "$SUB_NQN") || fail "cannot list the kernel's controllers"
[[ -z $out ]] || fail "a kernel controller of this run is left: $out"
lane_say "PASS"
