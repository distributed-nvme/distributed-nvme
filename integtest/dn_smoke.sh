#!/usr/bin/env bash
#
# dn_smoke.sh — the lane smoke of the dn agent: one DN-role dnv_tgt of the
# test build, two dn agents of the test build (dnv-agent-test) beside it,
# each on an image file of its own, and a third one with no side for the
# probe stage, driven over gRPC by integtest/dnagentctl, and the lane's
# kernel NVMe/TCP host in the place of the cntlr whose host NQN the pool's
# fence admits.
# What it proves is dnagent.md's (Integration test plan).
#
#   integtest/dn_smoke.sh [--no-stage] [--cleanup-only] <ssh destination>
#
# The lane's name may come before or after the flags. --cleanup-only runs
# nothing of the smoke: it takes the lane, removes what an earlier run left
# (its processes, by the mark below; its kernel controllers, by address and
# port; its run folders; SPDK's files of processes gone), gives the hugepage
# pool back and checks the residue (integtest/lanelib.sh, lane_cleanup_only),
# and exits 0 when the lane is clean of it.
#
# It builds dnv-agent-test (go build -tags dnvtest) and the driver, both
# CGO_ENABLED=0 so that they run on the lane as they are, stages both builds
# of dnv_tgt (make -C dataplane stage; --no-stage uses the stage as it is),
# deploys the stage and checks the lane, takes the lane, reserves its
# hugepage pool and copies the binaries, the role configs and the helper
# below into a run folder there (integtest/lanelib.sh; dataplane.md DP26).
# Then the stages, each named in the output with the trace id its calls
# carry:
#
#   start     the test build's dnv_tgt with deploy/dnv/dnv-tgt-dn.json, as its
#             unit starts it; two dn agents, each with its own disk (a 2 GiB
#             image file, kind aio), gRPC port, NVMe/TCP port and local store
#   dn        SyncupDn: the disk, the store made on it (one cluster per 64 MiB
#             extent, the first extent its metadata's), the listener, and the
#             data plane's API version and build (test, which the agents of
#             the test build accept, and dnv_tgt_get_info answers the same);
#             then the request with formatted set, as the worker sends it
#             once the store is reported
#   side      SyncupSide with the pool's fence {term 1, the cntlr's host NQN of
#             term 1}: the side's thick lvol first, then, provisioned, its leg
#             subsystem with the identity dataplane.md (Names of SPDK objects)
#             gives it, admitting the fence's host alone
#   connect   the kernel host connects to both leg subsystems with the fence's
#             host NQN; another cntlr's host NQN is refused
#   io        dd writes a random pattern to each side through the kernel host
#             and reads it back (sha256)
#   agent     dn1's agent killed (SIGKILL) and started again while IO runs on
#             its side: the IO goes on (its longest pass is logged, pause_s);
#             the restarted agent sends dnv_tgt no mutating call (its log
#             names each at Info, msg "tgt rpc") and sees no restart of the
#             data plane; dn2's agent sends none either
#   tgt       dnv_tgt killed (SIGKILL) and started again: the agents report
#             the data plane's restart, the store loads, the exports come back
#             admitting the stored host alone, the kernel host's controllers
#             reconnect and read the pattern back; another host stays refused.
#             Each leg's time from the kill to its controller live again is
#             logged (pause_s), measured, never judged
#   loglevel  dn2's agent at its start level logs no debug record of a check
#             round; SIGUSR1 sets debug, SIGUSR2 its start level again
#   probe     a third dn agent, on an image of its own with a store and no
#             side, so that no export meets the fault: its image cut to 512
#             bytes, so that the read of block 0 comes back short and SPDK's
#             aio module fails it and keeps the bdev; the agent's disk probe
#             then makes the disk row an error ("probe: ...") within 40 s,
#             the DN store row (lvstore_info) stays OK, the agent logs
#             "dn disk probe failed" once and sends no mutating call; the
#             image grown back with its content makes the row OK again and
#             the agent logs "dn disk probe recovered" once; the agent
#             stopped, its store unloaded and its disk deleted by hand
#   teardown  the kernel controllers of this run disconnected; SyncupDn with
#             no side: the subsystems, the lvols and the side and fence files
#             go; the agents stopped; the stores unloaded and the disks deleted
#             by hand, so that dnv_tgt's listings hold no dnv object; dnv_tgt
#             stopped, which must exit 0 with no sanitizer finding
#
# At the end, also when a stage fails or a signal comes, the IO loop, the
# kernel controllers of this run (by subsystem NQN, address and port; this
# script never disconnects another controller, since the lane's kernel may be
# the build host's too, and never unloads a module) and the agents are
# stopped, then lanelib.sh's release stops dnv_tgt, gives the hugepage pool
# back and checks that no SPDK process and no hugepage is left. The deploy
# and the release leave the kernel's NVMe controllers alone
# (LANE_KEEP_KERNEL_HOST=1). Every process the helper below starts on the
# lane (the agents, the IO loop, the controllers' watch) carries the mark
# DNV_LANE_SUITE=dn_smoke in its environment, by which --cleanup-only and
# integtest/runner.sh's look at the lane find it. A failed stage prints the
# failure report the runner reads (lanelib.sh, lane_fail_report). The logs
# (the agents', dnv_tgt's, the IO loop's) land in
# integtest/bin/lane/dn_smoke-<run>/.
#
# Needs go and jq on this machine, where the gojq drop-in of integtest/bin
# stands in for a missing jq (built there when it is not), and nvme-cli on
# the lane (which dataplane/scripts/vm/setup.sh installs).
#
# Exit status: 0 when every stage passed; 1 when a stage failed, when dnv_tgt
# did not stop cleanly or reported a sanitizer finding, or when residue is
# left; 2 on wrong use; 75 when the lane stays in use by another run for
# DNV_LOCK_WAIT seconds.
set -euo pipefail
shopt -s inherit_errexit

LANE_PROG=dn_smoke.sh
LANE_SUITE=dn_smoke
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

CLUSTER=0xd5
# The extent: the DN store's cluster (common.MinDnExtSize).
EXTENT=$((64 << 20))
DISK_BYTES=$((2 << 30))
# The store's data clusters: the disk's extents but the first, which holds
# the store's metadata.
STORE_EXTENTS=$((DISK_BYTES / EXTENT - 1))
SP=0x10
GRP=0x11
EXT_CNT=2
SIDE_BYTES=$((EXT_CNT * EXTENT))
# The pool's primary cntlr, whose host NQN of TERM the fence admits, and
# another cntlr of the pool, whose host is refused.
CNTLR=0x16
OTHER_CNTLR=0x17
TERM=1
ADDR=127.0.0.1
# Per agent, 1-indexed.
# The third disk node, of the probe stage, has no side.
DN=("" 0xd1 0xd2 0xd3)
LEG=("" 0x12 0x14)
SIDE=("" 0x13 0x15)
GRPC_PORT=("" 29571 29572 29573)
TR_PORT=("" 4571 4572 4573)
# The pattern the io stage writes at the start of each side, and where the
# agent stage's IO loop writes it again and again.
PATTERN_MIB=8
LOOP_SEEK_MIB=32
# The IO loop ends by itself after this many seconds.
LOOP_MAX_S=900
SYNCUP_TIMEOUT=60
FRESH_TIMEOUT=30
# The probe stage: the size the third disk node's image is cut to, below one
# 4096-byte block and not 0, and the bound of a poll for its disk row.
SHRUNK_BYTES=512
PROBE_TIMEOUT=40
# The bound of a poll that waits for the exports after a restart of dnv_tgt,
# and of a kernel controller's reconnect (its ctrl-loss-tmo is 120 s).
EXPORT_TIMEOUT=120
LIVE_TIMEOUT=110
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
TRACE=dnsmoke-setup
LANE_STAGE_NOW=$STAGE LANE_TRACE_NOW=$TRACE
DNREV=("" 0 0 0)
SIDEREV=("" 0 0)
AGENT_STARTS=("" 0 0 0)
AGENT_LOG=("" "" "" "")
DEV=("" "" "")
LEG_NQN=("" "" "")
HOST_NQN=
HOST_ID=
OTHER_NQN=
OTHER_ID=
PATTERN_SUM=
# ON_LANE is 1 once the run folder on the lane holds the helper: from then on
# the exit handler stops what the stages started.
ON_LANE=0
LOOP_STARTED=0
WATCH_STARTED=0
# SHRUNK is 1 while the probe stage's image is cut and its content saved
# aside: the exit handler grows it back before dnv_tgt stops.
SHRUNK=0

# ---------------------------------------------------------------------------
# Logging and assertions
# ---------------------------------------------------------------------------

# stage NAME TEXT names the step for a failure, the smoke's own and
# lanelib.sh's, and sets the trace id that every driver call of the step
# carries, and so every record the agents log for it.
stage() {
	STAGE="$1: $2"
	TRACE="dnsmoke-$1"
	LANE_STAGE_NOW=$STAGE LANE_TRACE_NOW=$TRACE
	printf '\n=== %s: %s   [trace_id %s]\n' "$1" "$2" "$TRACE"
}

# fail REASON...: the stage's failure report, as the runner reads it.
fail() {
	lane_fail_report "$STAGE" "$TRACE" "$*"
	exit 1
}

# secs_between FROM TO: TO - FROM in seconds, two decimals.
secs_between() { awk -v a="$1" -v b="$2" 'BEGIN { printf "%.2f\n", b - a }'; }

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

# ---------------------------------------------------------------------------
# The lane side: the helper, run as root in the run folder
# ---------------------------------------------------------------------------

HELPER_TEXT=$(
	cat << 'EOF'
# dn_smoke_helper.sh — dn_smoke.sh's commands on the lane, run as root:
#   bash dn_smoke_helper.sh <command> <arg>...
set -u
export PATH=$PATH:/usr/sbin:/sbin LC_ALL=C
# The suite's mark: every process this helper starts carries it, so that a
# cleanup-only run and the runner's look at the lane find it.
export DNV_LANE_SUITE=dn_smoke
[[ -e /etc/dnv-test-vm ]] || { echo "no marker /etc/dnv-test-vm: nothing done" >&2; exit 1; }
cmd=${1:-}
shift

# usecs: this machine's time in microseconds since the epoch.
usecs() { echo "${EPOCHREALTIME//[!0-9]/}"; }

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

# ours ADDR PORTS NQNS: the kernel's NVMe/TCP controllers of this run, those
# of a subsystem NQN of NQNS at ADDR and a port of PORTS (blank-separated
# lists), one line each: name, subsystem NQN, host NQN, state.
ours() {
	local addr=$1 ports=$2 nqns=$3 c nqn a p ok
	for c in /sys/class/nvme/nvme*; do
		[[ -r $c/subsysnqn && $(cat "$c/transport" 2> /dev/null) == tcp ]] || continue
		nqn=$(cat "$c/subsysnqn")
		[[ " $nqns " == *" $nqn "* ]] || continue
		a=,$(cat "$c/address" 2> /dev/null),
		[[ $a == *",traddr=$addr,"* ]] || continue
		ok=0
		for p in $ports; do
			[[ $a == *",trsvcid=$p,"* ]] && ok=1
		done
		((ok)) || continue
		printf '%s %s %s %s\n' "${c##*/}" "$nqn" "$(cat "$c/hostnqn" 2> /dev/null)" \
			"$(cat "$c/state" 2> /dev/null)"
	done
}

# ctrl_of NQN ADDR PORT HOSTNQN: the name and state of the controller of this
# run of that subsystem and host.
ctrl_of() {
	local name nqn host state
	while read -r name nqn host state; do
		[[ $host == "$4" ]] && { printf '%s %s\n' "$name" "$state"; return 0; }
	done < <(ours "$2" "$3" "$1")
	return 1
}

# ns_dev CTRL: the block device of the controller's namespace, nvme<i>n1:
# the multipath head in its subsystem, else the namespace below the
# controller.
ns_dev() {
	local s n b
	for s in /sys/class/nvme-subsystem/nvme-subsys*; do
		[[ -e $s/$1 ]] || continue
		for n in "$s"/nvme*n* /sys/class/nvme/"$1"/nvme*n*; do
			b=${n##*/}
			[[ $b =~ ^nvme[0-9]+n[0-9]+$ && -b /dev/$b ]] && { printf '/dev/%s\n' "$b"; return 0; }
		done
	done
	return 1
}

case $cmd in
now) # this machine's time, in seconds since the epoch
	echo "$EPOCHREALTIME"
	;;
mkimg) # PATH BYTES: a sparse image file
	rm -f "$1" && truncate -s "$2" "$1"
	;;
shrink) # PATH BYTES SAVE: the file's content saved to SAVE, the file cut to
	# BYTES; prints its size
	cp --sparse=always "$1" "$3" && truncate -s "$2" "$1" && stat -c %s "$1"
	;;
regrow) # PATH BYTES SAVE: the file grown to BYTES, the content SAVE holds
	# written back in place, SAVE removed; prints its size
	truncate -s "$2" "$1" && dd if="$3" of="$1" bs=1M conv=notrunc,sparse status=none &&
		rm -f "$3" && stat -c %s "$1"
	;;
start) # PIDFILE LOG BIN ARG...: BIN in a session of its own, output to LOG
	pidfile=$1 log=$2 bin=$3
	shift 2
	rm -f "$pidfile"
	# shellcheck disable=SC2016 # the started shell's own script
	setsid bash -c 'echo $$ > "$1"; shift; exec "$@"' dn-smoke-start "$pidfile" "$@" \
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
alive) # PIDFILE BIN
	pid=$(pid_of "$1") && exe_is "$pid" "$2"
	;;
signal) # PIDFILE BIN SIG: SIG to the running process
	pid=$(pid_of "$1") && exe_is "$pid" "$2" || { echo "$2 does not run" >&2; exit 1; }
	kill -"$3" "$pid"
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
tgt_kill) # DIR NAME BIN: kill -9 the dnv_tgt NAME, as a crash; its pid file stays;
	# the last line is "killed_at <the time of the kill>"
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
	echo "$name: pid $pid killed, exit status $(cat "$dir/$name.rc" 2> /dev/null || echo unknown)"
	echo "killed_at $at"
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
connect) # ADDR PORT NQN HOSTNQN HOSTID [dup]: a kernel NVMe/TCP controller; with
	# dup, nvme-cli does not refuse it itself for a controller it holds of the
	# same subsystem and port, so that the target judges it
	command -v nvme > /dev/null || { echo "no nvme-cli on the lane" >&2; exit 1; }
	# Loaded if it is not; never unloaded.
	modprobe nvme-tcp 2> /dev/null
	dup=()
	[[ ${6:-} == dup ]] && dup=(--duplicate-connect)
	nvme connect -t tcp -a "$1" -s "$2" -n "$3" --hostnqn "$4" --hostid "$5" \
		--nr-io-queues 2 --reconnect-delay 1 --ctrl-loss-tmo 120 "${dup[@]}"
	;;
ours) # ADDR PORTS NQNS
	ours "$@"
	;;
disconnect) # ADDR PORTS NQNS: nvme disconnect of each controller of this run
	left=
	while read -r name _; do
		nvme disconnect -d "$name" > /dev/null 2>&1 && echo "disconnected $name"
	done < <(ours "$@")
	end=$((SECONDS + 15))
	while left=$(ours "$@") && [[ -n $left ]] && ((SECONDS < end)); do sleep 0.2; done
	[[ -z $left ]] || { echo "still connected: $left" >&2; exit 1; }
	;;
dev) # NQN ADDR PORT HOSTNQN SECS: the controller's namespace block device, once it is live
	end=$((SECONDS + $5))
	while ((SECONDS < end)); do
		if read -r name state < <(ctrl_of "$1" "$2" "$3" "$4") && [[ $state == live ]] &&
			dev=$(ns_dev "$name"); then
			echo "$dev"
			exit 0
		fi
		sleep 0.2
	done
	echo "no live controller with a namespace device for $1 as $4 within $5 s: $(ctrl_of "$1" "$2" "$3" "$4")" >&2
	exit 1
	;;
live) # NQN ADDR PORT HOSTNQN SECS: wait until the controller is live again; its name
	end=$((SECONDS + $5))
	while ((SECONDS < end)); do
		read -r name state < <(ctrl_of "$1" "$2" "$3" "$4") && [[ $state == live ]] &&
			{ echo "$name"; exit 0; }
		sleep 0.5
	done
	echo "the controller of $1 as $4 is not live within $5 s: $(ctrl_of "$1" "$2" "$3" "$4")" >&2
	exit 1
	;;
pattern) # FILE MIB: random bytes; prints their sha256
	head -c $(($2 << 20)) /dev/urandom > "$1" && sha256sum < "$1" | cut -c1-64
	;;
write) # DEV FILE SEEK_MIB: the file to the device, synced (no direct IO: conv=fsync)
	dd if="$2" of="$1" bs=1M seek="$3" conv=fsync 2>&1 | tail -n 1
	exit "${PIPESTATUS[0]}"
	;;
sum) # DEV SKIP_MIB COUNT_MIB: the device's buffers dropped, the sha256 of the range
	set -o pipefail
	blockdev --flushbufs "$1" && dd if="$1" bs=1M skip="$2" count="$3" 2> /dev/null | sha256sum | cut -c1-64
	;;
ioloop_run) # DIR DEV FILE SEEK_MIB SECS: writes FILE at SEEK and reads it back until
	# DIR/ioloop.stop; its status: passes done, passes failed, and the longest
	# time from the loop's start or a pass's end to the next pass's end, in
	# microseconds
	dir=$1 dev=$2 file=$3 seek=$4 secs=$5
	echo $$ > "$dir/ioloop.pid"
	mib=$(($(stat -c %s "$file") >> 20))
	want=$(sha256sum < "$file" | cut -c1-64)
	n=0 bad=0 gap=0 last=$(usecs) end=$((SECONDS + secs))
	echo "$n $bad $gap" > "$dir/ioloop.status"
	while [[ ! -e $dir/ioloop.stop ]] && ((SECONDS < end)); do
		got=
		if dd if="$file" of="$dev" bs=1M seek="$seek" conv=fsync 2>> "$dir/ioloop.log" &&
			blockdev --flushbufs "$dev" 2>> "$dir/ioloop.log"; then
			got=$(dd if="$dev" bs=1M skip="$seek" count="$mib" 2>> "$dir/ioloop.log" | sha256sum | cut -c1-64)
		fi
		if [[ $got == "$want" ]]; then
			n=$((n + 1))
		else
			bad=$((bad + 1))
			echo "$(date -Is) pass $((n + bad)): read '$got', want '$want'" >> "$dir/ioloop.log"
		fi
		now=$(usecs)
		((now - last > gap)) && gap=$((now - last))
		last=$now
		echo "$n $bad $gap" > "$dir/ioloop.status.tmp" && mv "$dir/ioloop.status.tmp" "$dir/ioloop.status"
	done
	echo "$n $bad $gap ended" > "$dir/ioloop.status"
	rm -f "$dir/ioloop.pid"
	;;
ioloop_start) # DIR DEV FILE SEEK_MIB SECS
	rm -f "$1/ioloop.stop" "$1/ioloop.status" "$1/ioloop.pid"
	setsid bash "$0" ioloop_run "$@" > /dev/null 2>&1 < /dev/null &
	end=$((SECONDS + 10))
	until [[ -s $1/ioloop.status ]] || ((SECONDS >= end)); do sleep 0.1; done
	[[ -s $1/ioloop.status ]] || { echo "the IO loop did not start" >&2; exit 1; }
	;;
ioloop_status) # DIR: passes done, passes failed, the longest interval
	cat "$1/ioloop.status"
	;;
watch_run) # DIR ADDR PORTS NQNS SECS: every 0.2 s, the time and each controller of
	# this run with its state into DIR/ctrl-samples.log, until DIR/watch.stop
	dir=$1 addr=$2 ports=$3 nqns=$4 secs=$5
	echo $$ > "$dir/watch.pid"
	end=$((SECONDS + secs))
	while [[ ! -e $dir/watch.stop ]] && ((SECONDS < end)); do
		at=$EPOCHREALTIME
		while read -r name _ _ state; do
			printf '%s %s %s\n' "$at" "$name" "$state"
		done < <(ours "$addr" "$ports" "$nqns") >> "$dir/ctrl-samples.log"
		sleep 0.2
	done
	rm -f "$dir/watch.pid"
	;;
watch_start) # DIR ADDR PORTS NQNS SECS
	rm -f "$1/watch.stop" "$1/watch.pid" "$1/ctrl-samples.log"
	setsid bash "$0" watch_run "$@" > /dev/null 2>&1 < /dev/null &
	end=$((SECONDS + 10))
	until [[ -s $1/watch.pid ]] || ((SECONDS >= end)); do sleep 0.1; done
	[[ -s $1/watch.pid ]] || { echo "the watch did not start" >&2; exit 1; }
	;;
watch_stop) # DIR: the watch asked to end; killed with its group after 5 s
	dir=$1
	touch "$dir/watch.stop"
	pid=$(pid_of "$dir/watch.pid") || exit 0
	end=$((SECONDS + 5))
	while grep -qs watch_run "/proc/$pid/cmdline" && ((SECONDS < end)); do sleep 0.1; done
	grep -qs watch_run "/proc/$pid/cmdline" && kill -KILL -- "-$pid" 2> /dev/null
	exit 0
	;;
back_live) # DIR NAME SINCE: the time of the watch's first sample after SINCE that
	# shows controller NAME live after one that shows it not live
	awk -v n="$2" -v s="$3" '$2 == n && $1 + 0 >= s + 0 {
		if ($3 != "live") down = 1
		else if (down) { print $1; found = 1; exit }
	} END { exit !found }' "$1/ctrl-samples.log"
	;;
ioloop_stop) # DIR SECS: the loop asked to end; killed with its group after SECS
	dir=$1
	[[ -e $dir/ioloop.status ]] || { echo "no IO loop"; exit 0; }
	touch "$dir/ioloop.stop"
	pid=$(pid_of "$dir/ioloop.pid") || pid=
	end=$((SECONDS + $2))
	while [[ -n $pid ]] && grep -qs ioloop_run "/proc/$pid/cmdline" && ((SECONDS < end)); do sleep 0.2; done
	if [[ -n $pid ]] && grep -qs ioloop_run "/proc/$pid/cmdline"; then
		kill -KILL -- "-$pid" 2> /dev/null
		echo "$(cat "$dir/ioloop.status") killed after $2 s"
		exit 0
	fi
	cat "$dir/ioloop.status"
	;;
lines) # FILE: its line count
	wc -l < "$1"
	;;
count) # FILE TEXT: the lines of FILE that hold TEXT
	grep -c -F -a -- "$2" "$1" || true
	;;
crashes) # DIR: Go's crash lines in the agents' logs of the run folder
	grep -E -n -a '^(panic|fatal error)' "$1"/agent-dn*.log
	;;
*)
	echo "unknown command '$cmd'" >&2
	exit 2
	;;
esac
EOF
)

# helper CMD ARG...: a helper command on the lane, as root.
helper() { lane_sudo bash "$LANE_DIR/dn_smoke_helper.sh" "$@"; }

# rpc METHOD [PARAMS]: a call to the run's dnv_tgt; its result, or the stage
# fails.
rpc() {
	local out
	out=$(helper rpc "$TGT_SOCK" "$@") || fail "dnv_tgt's $1 failed: $out"
	printf '%s\n' "$out"
}

# ---------------------------------------------------------------------------
# The agents and the driver
# ---------------------------------------------------------------------------

# ctl I SUBCOMMAND FLAG...: dnagentctl on the lane against agent I, under the
# stage's trace id; its one line of JSON on stdout, its notes on stderr, its
# exit status (non-zero on a gRPC error or a code other than --expect-code).
ctl() {
	local i=$1 sub=$2
	shift 2
	lane_run "$CTL_BIN" "$sub" --addr "$ADDR:${GRPC_PORT[i]}" \
		--cluster "$CLUSTER" --dn "${DN[i]}" --trace-id "$TRACE" "$@"
}

# ctl_ok I SUBCOMMAND FLAG...: ctl, failing the stage when it fails.
ctl_ok() {
	local out
	out=$(ctl "$@") || fail "dnagentctl $2 of dn$1 failed: $out"
	printf '%s\n' "$out"
}

# agent_start I: agent I started, its log a new file of the run folder.
agent_start() {
	local i=$1 log
	AGENT_STARTS[i]=$((AGENT_STARTS[i] + 1))
	log=$LANE_DIR/agent-dn$i.${AGENT_STARTS[i]}.log
	AGENT_LOG[i]=$log
	lane_say "start dn$i's agent, log ${log##*/}"
	helper start "$LANE_DIR/agent-dn$i.pid" "$log" "$AGENT_BIN" dn \
		--disk "$LANE_DIR/dn$i.img" --disk-kind aio \
		--tgt-socket "$TGT_SOCK" \
		--grpc-network tcp --grpc-address "$ADDR:${GRPC_PORT[i]}" \
		--tr-type tcp --adr-fam ipv4 --tr-addr "$ADDR" \
		--tr-svc-id "${TR_PORT[i]}" \
		--local-store "$LANE_DIR/store-dn$i" > /dev/null ||
		fail "dn$i's agent did not start"
}

# agent_stop I SIG SECS: agent I stopped by SIG, waited for up to SECS.
agent_stop() {
	local out
	out=$(helper stop "$LANE_DIR/agent-dn$1.pid" "$AGENT_BIN" "$2" "$3") ||
		fail "dn$1's agent: $out"
}

# agent_wait I: agent I answers and its startup pass is over; its disk's size
# is the image's.
agent_wait() {
	local out
	out=$(ctl_ok "$1" get-dn-size --wait 60)
	want "$(jqr "$out" .size)" "$DISK_BYTES" "dn$1's GetDnSize"
}

# agent_log I [FROM]: agent I's current log, from line FROM on; the stage
# fails when it cannot be read.
agent_log() {
	local out
	out=$(lane_sudo tail -n +"${2:-1}" "${AGENT_LOG[$1]}") ||
		fail "cannot read ${AGENT_LOG[$1]}"
	printf '%s\n' "$out"
}

# mutations TEXT: the methods of the mutating calls a log text records.
mutations() { jq -R -r "$JQ_MUTATIONS" <<< "$1"; }

# records TEXT TRACE: "msg|LEVEL" of each record of a log text under TRACE.
records() {
	jq -R -r --arg t "$2" 'fromjson? | select(.trace_id == $t) | "\(.msg)|\(.level)"' <<< "$1"
}

# syncup_dn I [FLAG...]: SyncupDn of agent I at its next revision, with the
# FLAGs: its side, and --formatted once the dn stage reported its store.
syncup_dn() {
	local i=$1
	shift
	DNREV[i]=$((DNREV[i] + 1))
	ctl_ok "$i" syncup-dn --revision "${DNREV[i]}" --extent-size "$EXTENT" \
		--tr-addr "$ADDR" --tr-svc-id "${TR_PORT[i]}" --timeout "$SYNCUP_TIMEOUT" "$@"
}

# syncup_side I [FLAG...]: SyncupSide of agent I's side at its next revision,
# with the pool's fence.
syncup_side() {
	local i=$1
	shift
	SIDEREV[i]=$((SIDEREV[i] + 1))
	ctl_ok "$i" syncup-side --revision "${SIDEREV[i]}" --sp "$SP" \
		--leg "${LEG[i]}" --side "${SIDE[i]}" --grp "$GRP" --ext-cnt "$EXT_CNT" \
		--sp-level readwrite --fence-term "$TERM" --fence-host "$HOST_NQN" \
		--timeout "$SYNCUP_TIMEOUT" "$@"
}

# side_flags I: the side pointer flags of agent I's side.
side_flags() { printf '%s\n' --sp "$SP" --leg "${LEG[$1]}" --side "${SIDE[$1]}"; }

# want_fence JSON WHAT: the reply's side info holds the pool's fence
# confirmed at TERM for HOST_NQN, and an export row that admits it.
want_fence() {
	want_ok "$1" "$2" .side_info.export_info
	want "$(jqr "$1" '.side_info.fence | "\(.term) \(.host_nqn) \(.confirmed)"')" \
		"$TERM $HOST_NQN true" "$2: the fence"
}

# want_export I WHAT: dnv_tgt lists agent I's leg subsystem as its identity
# gives it, admitting HOST_NQN alone, its namespace the side's lvol.
want_export() {
	local i=$1 what=$2 subs sub id
	subs=$(rpc nvmf_get_subsystems)
	sub=$(jq -c --arg n "${LEG_NQN[i]}" '.[] | select(.nqn == $n)' <<< "$subs")
	[[ -n $sub ]] || fail "$what: dnv_tgt lists no ${LEG_NQN[i]}: $subs"
	id=$(ctl_ok "$i" ns-id --sp "$SP" --leg "${LEG[i]}")
	want "$(jqr "$sub" '.allow_any_host')" false "$what: allow_any_host"
	want "$(jqr "$sub" '[.hosts[].nqn] | join(" ")')" "$HOST_NQN" "$what: the hosts"
	want "$(jqr "$sub" '.serial_number')" "$(jqr "$id" .serial)" "$what: the serial"
	want "$(jqr "$sub" '.model_number')" dnv "$what: the model"
	want "$(jqr "$sub" '"\(.min_cntlid)-\(.max_cntlid)"')" 10000-14999 "$what: the cntlids"
	want "$(jqr "$sub" '[.listen_addresses[] | "\(.traddr):\(.trsvcid)"] | join(" ")')" \
		"$ADDR:${TR_PORT[i]}" "$what: the listener"
	want "$(jqr "$sub" '[.namespaces[] | "\(.nsid) \(.uuid | ascii_downcase | gsub("-"; "")) \(.nguid | ascii_downcase)"] | join(",")')" \
		"1 $(jqr "$id" '.uuid | gsub("-"; "")') $(jqr "$id" .nguid)" "$what: the namespace"
}

# want_no_mutation TEXT WHAT: a log text records no mutating call.
want_no_mutation() {
	local m
	m=$(mutations "$1")
	[[ -z $m ]] || fail "$2 sent dnv_tgt mutating calls: $(tr '\n' ' ' <<< "$m")"
}

# loop_count: the IO loop's passes done, after checking that none failed.
loop_count() {
	local n bad rest
	read -r n bad rest < <(helper ioloop_status "$LANE_DIR") || fail "no IO loop status"
	((bad == 0)) || fail "the IO loop failed $bad passes (ioloop.log)"
	printf '%s\n' "$n"
}

# wait_loop N: until the IO loop has done N passes, within 60 s.
wait_loop() {
	local end=$((SECONDS + 60)) n
	n=$(loop_count)
	while ((n < $1)); do
		((SECONDS < end)) || fail "the IO loop did only $n passes in 60 s"
		sleep 0.5
		n=$(loop_count)
	done
}

# kernel_ours: the kernel controllers of this run, one line each.
kernel_ours() { helper ours "$ADDR" "${TR_PORT[*]:1:2}" "${LEG_NQN[*]:1}"; }

# connect I HOSTNQN HOSTID [dup]: the kernel host connects to agent I's leg
# subsystem as HOSTNQN.
connect() {
	helper connect "$ADDR" "${TR_PORT[$1]}" "${LEG_NQN[$1]}" "$2" "$3" "${4:-}"
}

# want_refused I: a connect to agent I's leg subsystem as another cntlr's host
# fails, dnv_tgt's log says that the subsystem does not allow the host, and no
# controller of that host is left.
want_refused() {
	local out text before
	text="Subsystem '${LEG_NQN[$1]}' does not allow host '$OTHER_NQN'"
	before=$(helper count "$LANE_DIR/dn.log" "$text")
	if out=$(connect "$1" "$OTHER_NQN" "$OTHER_ID" dup 2>&1); then
		fail "dn$1's leg subsystem admitted $OTHER_NQN: $out"
	fi
	lane_say "dn$1: $OTHER_NQN refused (${out//$'\n'/ })"
	(($(helper count "$LANE_DIR/dn.log" "$text") > before)) ||
		fail "dnv_tgt's log does not say why $OTHER_NQN failed: no \"$text\""
	out=$(kernel_ours) || fail "cannot list the kernel's controllers"
	! grep -qF " $OTHER_NQN " <<< "$out" || fail "a controller of $OTHER_NQN is left: $out"
}

# ---------------------------------------------------------------------------
# The exit handler
# ---------------------------------------------------------------------------

# smoke_cleanup: what the stages started on the lane, in the order that
# leaves the kernel host nothing to wait for: the IO loop, the kernel
# controllers of this run, the agents. dnv_tgt and the rest are lanelib's.
smoke_cleanup() {
	local i
	if ((LOOP_STARTED)); then
		helper ioloop_stop "$LANE_DIR" 30 || lane_say "the IO loop did not stop"
	fi
	if ((WATCH_STARTED)); then
		helper watch_stop "$LANE_DIR" || lane_say "the controllers' watch did not stop"
	fi
	if [[ -n ${LEG_NQN[1]} ]]; then
		helper disconnect "$ADDR" "${TR_PORT[*]:1:2}" "${LEG_NQN[*]:1}" ||
			lane_say "a kernel controller of this run is left"
	fi
	if ((SHRUNK)); then
		helper regrow "$LANE_DIR/dn3.img" "$DISK_BYTES" "$LANE_DIR/dn3.save" > /dev/null ||
			lane_say "dn3's image is not grown back"
	fi
	for i in 1 2 3; do
		helper stop "$LANE_DIR/agent-dn$i.pid" "$AGENT_BIN" TERM 30 > /dev/null ||
			helper stop "$LANE_DIR/agent-dn$i.pid" "$AGENT_BIN" KILL 10 > /dev/null ||
			lane_say "dn$i's agent is left"
	done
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
	lane_cleanup_only "$ADDR" "${TR_PORT[@]:1}"
	exit 0
fi
lane_need_jq
trap smoke_on_exit EXIT

lane_role_env dn
TGT_MASK=$LANE_MASK
TGT_MEM=$LANE_MEM

lane_say "build dnv-agent-test and the driver"
(cd "$LANE_ROOT" && CGO_ENABLED=0 go build -tags dnvtest -o "$LANE_LOCAL/dnv-agent-test" ./cmd/dnv-agent) ||
	lane_die "dnv-agent-test does not build"
(cd "$LANE_ROOT" && CGO_ENABLED=0 go build -o "$LANE_LOCAL/dnagentctl" ./integtest/dnagentctl) ||
	lane_die "the driver does not build"
printf '%s\n' "$HELPER_TEXT" > "$LANE_LOCAL/dn_smoke_helper.sh"

lane_stage
lane_deploy
lane_lock
lane_check_stage
lane_hugepages_reserve 4096 $(((TGT_MEM + 1) / 2))
lane_prepare
lane_copy "$LANE_DIR" "$LANE_LOCAL/dnv-agent-test" "$LANE_LOCAL/dnagentctl" \
	"$LANE_LOCAL/dn_smoke_helper.sh"
AGENT_BIN=$LANE_DIR/dnv-agent-test
CTL_BIN=$LANE_DIR/dnagentctl
TGT_BIN=$LANE_VM_STAGE/$LANE_TEST_TGT_REL
TGT_SOCK=$(lane_tgt_sock dn)
ON_LANE=1

# --- start -------------------------------------------------------------------
stage start "dnv_tgt of the test build with the DN role's config; two dn agents"
out=$(ctl_ok 1 host-nqn --sp "$SP" --cntlr "$CNTLR" --term "$TERM")
HOST_NQN=$(jqr "$out" .host_nqn)
HOST_ID=$(jqr "$out" .host_id)
out=$(ctl_ok 1 host-nqn --sp "$SP" --cntlr "$OTHER_CNTLR" --term "$TERM")
OTHER_NQN=$(jqr "$out" .host_nqn)
OTHER_ID=$(jqr "$out" .host_id)
for i in 1 2; do
	out=$(ctl_ok "$i" ns-id --sp "$SP" --leg "${LEG[i]}")
	LEG_NQN[i]=$(jqr "$out" .nqn)
done
lane_say "the fence's host $HOST_NQN; the refused host $OTHER_NQN"
# The kernel controllers a failed run of this smoke left.
left=$(kernel_ours) || fail "cannot list the kernel's controllers"
if [[ -n $left ]]; then
	lane_say "kernel controllers of an earlier run of this smoke: $left"
	helper disconnect "$ADDR" "${TR_PORT[*]:1:2}" "${LEG_NQN[*]:1}" ||
		fail "the controllers of an earlier run do not go"
fi
lane_tgt_start dn test dn "$TGT_MASK" "$TGT_MEM"
for i in 1 2; do
	helper mkimg "$LANE_DIR/dn$i.img" "$DISK_BYTES"
	lane_sudo mkdir -p "$LANE_DIR/store-dn$i"
	agent_start "$i"
done
for i in 1 2; do
	agent_wait "$i"
done

# --- dn ----------------------------------------------------------------------
stage dn "SyncupDn: the disk, the store made on it, the listener"
declare -a INSTANCE STORE_NAME DISK_NAME
for i in 1 2; do
	out=$(syncup_dn "$i" --side "$SP:${LEG[i]}:${SIDE[i]}")
	want_ok "$out" "dn$i's SyncupDn" .dn_info.disk_info .dn_info.lvstore_info \
		.dn_info.listener_info .dn_info.local_store_info
	want "$(jqr "$out" .dn_info.lvstore.cluster_size)" "$EXTENT" "dn$i's store cluster"
	want "$(jqr "$out" .dn_info.disk_counts.total_ext_cnt)" "$STORE_EXTENTS" \
		"dn$i's store extents (the disk's but the first)"
	want "$(jqr "$out" .dn_info.data_plane.api_version)" 2 "dn$i's dnv_tgt API version"
	want "$(jqr "$out" .dn_info.data_plane.build)" test "dn$i's dnv_tgt build"
	INSTANCE[i]=$(jqr "$out" .dn_info.data_plane.instance)
	STORE_NAME[i]=$(jqr "$out" .dn_info.lvstore_info.res_name)
	DISK_NAME[i]=$(jqr "$out" .dn_info.disk_info.res_name)
	out=$(syncup_dn "$i" --formatted --side "$SP:${LEG[i]}:${SIDE[i]}")
	want_ok "$out" "dn$i's SyncupDn, formatted" .dn_info.disk_info .dn_info.lvstore_info
done
want "${INSTANCE[2]}" "${INSTANCE[1]}" "the instance the two agents read"
out=$(rpc dnv_tgt_get_info)
want "$(jqr "$out" .instance)" "${INSTANCE[1]}" "dnv_tgt_get_info's instance"
want "$(jqr "$out" .build)" test "dnv_tgt_get_info's build"
stores=$(rpc bdev_lvol_get_lvstores)
want "$(jq -r '[.[].name] | sort | join(" ")' <<< "$stores")" "${STORE_NAME[1]} ${STORE_NAME[2]}" \
	"the stores dnv_tgt lists"

# --- side --------------------------------------------------------------------
stage side "SyncupSide with the pool's fence: the side's lvol, then its leg subsystem"
for i in 1 2; do
	out=$(syncup_side "$i")
	want_ok "$out" "dn$i's SyncupSide" .side_info.side_info
	want "$(jqr "$out" .side_info.ready)" true "dn$i's side ready"
	want "$(jqr "$out" .side_info.export_info.status)" RES_STATUS_PROVISIONING \
		"dn$i's export before the side is provisioned"
	mapfile -t flags < <(side_flags "$i")
	ctl_ok "$i" wait-ready "${flags[@]}" --timeout 60 > /dev/null
	alias=$(jqr "$out" .side_info.side_info.res_name)
	bdev=$(rpc bdev_get_bdevs "{\"name\": \"$alias\"}")
	want "$(jqr "$bdev" '.[0] | .num_blocks * .block_size')" "$SIDE_BYTES" "dn$i's side size"
	lvols=$(rpc bdev_lvol_get_lvols)
	lvol=$(jq -c --arg a "$alias" '.[] | select(.alias == $a)' <<< "$lvols")
	want "$(jqr "$lvol" .is_thin_provisioned)" false "dn$i's side is thick"
	out=$(syncup_side "$i" --provisioned)
	want_ok "$out" "dn$i's provisioned SyncupSide" .side_info.side_info
	want_fence "$out" "dn$i's provisioned SyncupSide"
	want_export "$i" "dn$i's leg subsystem"
done

# --- connect -----------------------------------------------------------------
stage connect "the kernel host connects as the fence's host; another host is refused"
for i in 1 2; do
	want_refused "$i"
	connect "$i" "$HOST_NQN" "$HOST_ID" || fail "dn$i: the kernel host's connect failed"
	DEV[i]=$(helper dev "${LEG_NQN[i]}" "$ADDR" "${TR_PORT[i]}" "$HOST_NQN" 30) ||
		fail "dn$i: no namespace device"
	lane_say "dn$i's leg is ${DEV[i]}"
	mapfile -t flags < <(side_flags "$i")
	out=$(ctl_ok "$i" check-side --fresh "${flags[@]}" --timeout "$FRESH_TIMEOUT")
	want_fence "$out" "dn$i's round with the host connected"
done

# --- io ----------------------------------------------------------------------
stage io "dd writes a pattern to each side through the kernel host and reads it back"
PATTERN_SUM=$(helper pattern "$LANE_DIR/pattern.bin" "$PATTERN_MIB") || fail "no pattern"
for i in 1 2; do
	helper write "${DEV[i]}" "$LANE_DIR/pattern.bin" 0 || fail "dn$i: the write failed"
	want "$(helper sum "${DEV[i]}" 0 "$PATTERN_MIB")" "$PATTERN_SUM" "dn$i: the pattern read back"
done

# --- agent -------------------------------------------------------------------
stage agent "dn1's agent killed and started again while IO runs on its side"
out=$(ctl_ok 1 check-dn --fresh --timeout "$FRESH_TIMEOUT")
start_before=$(jqr "$out" .obs_stamp.agent_start_time)
first_log=$(agent_log 1)
mark2=$(($(helper lines "${AGENT_LOG[2]}") + 1))
helper ioloop_start "$LANE_DIR" "${DEV[1]}" "$LANE_DIR/pattern.bin" "$LOOP_SEEK_MIB" "$LOOP_MAX_S" ||
	fail "the IO loop did not start"
LOOP_STARTED=1
wait_loop 2
agent_stop 1 KILL 10
n0=$(loop_count)
sleep 3
n1=$(loop_count)
((n1 > n0)) || fail "no IO pass ended while dn1's agent was down ($n0, then $n1)"
agent_start 1
agent_wait 1
out=$(ctl_ok 1 check-dn --fresh --timeout "$FRESH_TIMEOUT")
want_ok "$out" "dn1's round after its restart" .dn_info.disk_info .dn_info.lvstore_info \
	.dn_info.listener_info .dn_info.local_store_info
want "$(jqr "$out" '.obs_stamp.data_plane_restarted // false')" false \
	"the data plane's restart after an agent's"
[[ $(jqr "$out" .obs_stamp.agent_start_time) != "$start_before" ]] ||
	fail "dn1's agent_start_time did not change with its restart"
mapfile -t flags < <(side_flags 1)
out=$(ctl_ok 1 check-side --fresh "${flags[@]}" --timeout "$FRESH_TIMEOUT")
want_fence "$out" "dn1's side after its restart"
n2=$(loop_count)
((n2 > n1)) || fail "no IO pass ended after dn1's agent came back ($n1, then $n2)"
out=$(helper ioloop_stop "$LANE_DIR" 60)
LOOP_STARTED=0
read -r n bad gap _ <<< "$out"
((bad == 0 && n > n2)) || fail "the IO loop: $out (ioloop.log)"
lane_say "the IO loop: $n passes, none failed"
lane_say "pause_s=$(secs_between 0 "$((gap))e-6") (agent: the longest IO pass on dn1's side, a" \
	"write of $PATTERN_MIB MiB with its fsync and its read back, while its agent was killed and" \
	"started again)"
# What the restarted agent sent: reads alone; its first start's log, the
# check that the judge sees mutating calls at all, names them.
log=$(agent_log 1)
want_no_mutation "$log" "dn1's restarted agent"
m=$(mutations "$first_log" | sort -u | tr '\n' ' ')
for want_m in bdev_aio_create bdev_lvol_create_lvstore bdev_lvol_create nvmf_create_subsystem \
	nvmf_subsystem_add_ns nvmf_subsystem_add_listener nvmf_subsystem_add_host; do
	[[ " $m" == *" $want_m "* ]] || fail "dn1's first log names no $want_m: $m"
done
log=$(agent_log 2 "$mark2")
want_no_mutation "$log" "dn2's agent, while dn1's restarted,"

# --- tgt ---------------------------------------------------------------------
stage tgt "dnv_tgt killed and started again"
# The kernel controllers' states, sampled from before the kill, measure the
# legs' pause on the host.
helper watch_start "$LANE_DIR" "$ADDR" "${TR_PORT[*]:1:2}" "${LEG_NQN[*]:1}" 300 ||
	fail "the controllers' watch did not start"
WATCH_STARTED=1
out=$(helper tgt_kill "$LANE_DIR" dn "$TGT_BIN") || fail "dnv_tgt was not killed: $out"
grep -v '^killed_at ' <<< "$out" || true
t_kill=$(awk '$1 == "killed_at" { print $2 }' <<< "$out")
[[ -n $t_kill ]] || fail "no time of the kill: $out"
# lanelib forgets the process killed and reports what its log holds.
lane_tgt_stop dn > "$LANE_LOCAL/tgt-killed.txt" 2>&1 || true
cat "$LANE_LOCAL/tgt-killed.txt"
! grep -q 'sanitizer or assert lines' "$LANE_LOCAL/tgt-killed.txt" ||
	fail "dnv_tgt's log holds sanitizer or assert lines"
for i in 1 2; do
	out=$(ctl "$i" check-dn --fresh --timeout "$FRESH_TIMEOUT") || true
	[[ $(jqr "$out" '.agent_reply.code // 0') != 0 && $(jqr "$out" '.dn_info.data_plane') == null ]] ||
		fail "dn$i's round with no dnv_tgt: $out"
done
lane_tgt_start dn test dn "$TGT_MASK" "$TGT_MEM"
t_up=$(helper now) || fail "no time on the lane"
out=$(rpc dnv_tgt_get_info)
instance=$(jqr "$out" .instance)
[[ $instance != "${INSTANCE[1]}" ]] || fail "dnv_tgt's instance did not change"
for i in 1 2; do
	mapfile -t flags < <(side_flags "$i")
	out=$(ctl_ok "$i" wait-export "${flags[@]}" --fence-term "$TERM" --fence-host "$HOST_NQN" \
		--timeout "$EXPORT_TIMEOUT")
	want "$(jqr "$out" '.obs_stamp.data_plane_restarted // false')" true \
		"dn$i reports the data plane's restart"
	out=$(ctl_ok "$i" check-dn --fresh --timeout "$FRESH_TIMEOUT")
	want_ok "$out" "dn$i's round after dnv_tgt's restart" .dn_info.disk_info \
		.dn_info.lvstore_info .dn_info.listener_info
	want "$(jqr "$out" .dn_info.data_plane.instance)" "$instance" "dn$i's instance"
	want "$(jqr "$out" '.obs_stamp.data_plane_restarted // false')" true "dn$i's stamp"
	want "$(jqr "$out" .dn_info.disk_counts.free_ext_cnt)" $((STORE_EXTENTS - EXT_CNT)) \
		"dn$i's free extents"
	want_export "$i" "dn$i's leg subsystem after dnv_tgt's restart"
done
declare -a CTRL
for i in 1 2; do
	CTRL[i]=$(helper live "${LEG_NQN[i]}" "$ADDR" "${TR_PORT[i]}" "$HOST_NQN" "$LIVE_TIMEOUT") ||
		fail "dn$i: the kernel host did not reconnect"
	lane_say "dn$i: ${CTRL[i]} live"
	DEV[i]=$(helper dev "${LEG_NQN[i]}" "$ADDR" "${TR_PORT[i]}" "$HOST_NQN" 30) ||
		fail "dn$i: no namespace device after the reconnect"
	want "$(helper sum "${DEV[i]}" 0 "$PATTERN_MIB")" "$PATTERN_SUM" \
		"dn$i: the pattern read back after dnv_tgt's restart"
	helper write "${DEV[i]}" "$LANE_DIR/pattern.bin" 16 || fail "dn$i: a write after the restart"
	want "$(helper sum "${DEV[i]}" 16 "$PATTERN_MIB")" "$PATTERN_SUM" \
		"dn$i: a pattern written after dnv_tgt's restart"
	want_refused "$i"
done
helper watch_stop "$LANE_DIR" || true
WATCH_STARTED=0
lane_say "dnv_tgt answered again $(secs_between "$t_kill" "$t_up") s after its kill (the smoke's" \
	"checks of the dead data plane included)"
for i in 1 2; do
	if t_live=$(helper back_live "$LANE_DIR" "${CTRL[i]}" "$t_kill"); then
		lane_say "pause_s=$(secs_between "$t_kill" "$t_live") (tgt: dn$i's leg on the kernel host, from" \
			"dnv_tgt's kill to its controller ${CTRL[i]} live again; $(secs_between "$t_up" "$t_live") s" \
			"after dnv_tgt answered again)"
	else
		lane_say "pause_s=unknown (tgt: dn$i's leg: the watch never saw ${CTRL[i]} down and live" \
			"again; ctrl-samples.log)"
	fi
done

# --- loglevel ----------------------------------------------------------------
stage loglevel "SIGUSR1 and SIGUSR2 change dn2's log level and back"
# level_changes TO FROM: dn2's records of a change of its level to TO from FROM.
level_changes() {
	local log
	log=$(agent_log 2)
	jq -R --arg to "$1" --arg from "$2" \
		'fromjson? | select(.msg == "log level changed" and .log_level == $to and .from == $from)' \
		<<< "$log" | jq -s length
}
# signal_level SIG TO FROM: the signal to dn2's agent, and its record.
signal_level() {
	local before end
	before=$(level_changes "$2" "$3")
	helper signal "$LANE_DIR/agent-dn2.pid" "$AGENT_BIN" "$1" || fail "no SIG$1 sent"
	end=$((SECONDS + 10))
	until (($(level_changes "$2" "$3") > before)); do
		((SECONDS < end)) || fail "no 'log level changed' to $2 from $3 after SIG$1"
		sleep 0.5
	done
}
# round_records TRACE: dn2's records of a fresh round under TRACE.
round_records() {
	local log
	TRACE=$1
	ctl_ok 2 check-dn --fresh --timeout "$FRESH_TIMEOUT" > /dev/null
	# A read logs once it ends; the round's reply came from it.
	log=$(agent_log 2)
	records "$log" "$1"
}
recs=$(round_records dnsmoke-loglevel-start)
grep -qx 'grpc server stream open|INFO' <<< "$recs" || fail "no record of the round at all: $recs"
! grep -q '|DEBUG$' <<< "$recs" || fail "a debug record at the start level: $recs"
signal_level USR1 debug info
recs=$(round_records dnsmoke-loglevel-debug)
grep -qx 'tgt rpc|DEBUG' <<< "$recs" || fail "no read of dnv_tgt logged at debug: $recs"
signal_level USR2 info debug
recs=$(round_records dnsmoke-loglevel-back)
! grep -q '|DEBUG$' <<< "$recs" || fail "a debug record after SIGUSR2: $recs"

# --- probe -------------------------------------------------------------------
stage probe "a third disk node whose disk fails its reads: its disk row in error, then OK again"
# probe_records MSG FROM: the records MSG of dn3's log from line FROM on.
probe_records() {
	local log
	log=$(agent_log 3 "$2")
	jq -R --arg m "$1" 'fromjson? | select(.msg == $m)' <<< "$log" | jq -s length
}
# probe_poll STATUS WHAT: fresh rounds of dn3 until its disk row reads
# STATUS, within PROBE_TIMEOUT; the last round.
probe_poll() {
	local end=$((SECONDS + PROBE_TIMEOUT)) out
	while :; do
		out=$(ctl_ok 3 check-dn --fresh --timeout "$FRESH_TIMEOUT")
		[[ $(jqr "$out" .dn_info.disk_info.status) == "$1" ]] && break
		((SECONDS < end)) ||
			fail "$2: dn3's disk row is not $1 within $PROBE_TIMEOUT s: $(jqr "$out" .dn_info.disk_info)"
		sleep 1
	done
	printf '%s\n' "$out"
}
helper mkimg "$LANE_DIR/dn3.img" "$DISK_BYTES"
lane_sudo mkdir -p "$LANE_DIR/store-dn3"
agent_start 3
agent_wait 3
out=$(syncup_dn 3)
want_ok "$out" "dn3's SyncupDn" .dn_info.disk_info .dn_info.lvstore_info
STORE_NAME[3]=$(jqr "$out" .dn_info.lvstore_info.res_name)
DISK_NAME[3]=$(jqr "$out" .dn_info.disk_info.res_name)
out=$(syncup_dn 3 --formatted)
want_ok "$out" "dn3's SyncupDn, formatted" .dn_info.disk_info .dn_info.lvstore_info
# The premise: a read of the whole image probes and reads OK.
out=$(ctl_ok 3 check-dn --fresh --timeout "$FRESH_TIMEOUT")
want_ok "$out" "dn3's round before the fault" .dn_info.disk_info .dn_info.lvstore_info
mark3=$(($(helper lines "${AGENT_LOG[3]}") + 1))
SHRUNK=1
size=$(helper shrink "$LANE_DIR/dn3.img" "$SHRUNK_BYTES" "$LANE_DIR/dn3.save") ||
	fail "dn3's image is not cut: $size"
want "$size" "$SHRUNK_BYTES" "dn3's image cut"
out=$(probe_poll RES_STATUS_ERROR "the disk failing its reads")
details=$(jqr "$out" .dn_info.disk_info.details)
[[ $details == "probe: "*"the read of block 0 of ${DISK_NAME[3]} failed"* ]] ||
	fail "dn3's disk row is not the probe's: $details"
lane_say "dn3's disk row: $details"
want_ok "$out" "dn3's round with its disk failing reads" .dn_info.lvstore_info
want "$(jqr "$out" '.agent_reply.code // 0')" 0 "dn3's verdict with its disk failing reads"
bdev=$(rpc bdev_get_bdevs "{\"name\": \"${DISK_NAME[3]}\"}")
want "$(jqr "$bdev" '.[0].name')" "${DISK_NAME[3]}" "dn3's disk bdev, kept by the aio module"
want "$(probe_records "dn disk probe failed" "$mark3")" 1 "dn3's records 'dn disk probe failed'"
size=$(helper regrow "$LANE_DIR/dn3.img" "$DISK_BYTES" "$LANE_DIR/dn3.save") ||
	fail "dn3's image is not grown back: $size"
SHRUNK=0
want "$size" "$DISK_BYTES" "dn3's image grown back"
out=$(probe_poll RES_STATUS_OK "the disk reading again")
want_ok "$out" "dn3's round with its disk reading again" .dn_info.disk_info .dn_info.lvstore_info
want "$(probe_records "dn disk probe recovered" "$mark3")" 1 "dn3's records 'dn disk probe recovered'"
want "$(probe_records "dn disk probe failed" "$mark3")" 1 "dn3's records 'dn disk probe failed'"
log=$(agent_log 3 "$mark3")
want_no_mutation "$log" "dn3's agent, while its disk failed reads and read again,"
agent_stop 3 TERM 30
rpc bdev_lvol_unload_lvstore "{\"lvs_name\": \"${STORE_NAME[3]}\"}" > /dev/null
rpc bdev_aio_delete "{\"name\": \"${DISK_NAME[3]}\"}" > /dev/null

# --- teardown ----------------------------------------------------------------
stage teardown "every object of the run goes; dnv_tgt stops cleanly"
helper disconnect "$ADDR" "${TR_PORT[*]:1:2}" "${LEG_NQN[*]:1}" ||
	fail "the kernel controllers of this run do not go"
for i in 1 2; do
	out=$(syncup_dn "$i" --formatted)
	want_ok "$out" "dn$i's SyncupDn with no side" .dn_info.disk_info .dn_info.lvstore_info
	out=$(ctl_ok "$i" check-dn --fresh --timeout "$FRESH_TIMEOUT")
	want "$(jqr "$out" .dn_info.disk_counts.free_ext_cnt)" "$STORE_EXTENTS" "dn$i's free extents"
	files=$(lane_sudo ls -1 "$LANE_DIR/store-dn$i")
	! grep -qE '^(side|fence)-' <<< "$files" || fail "dn$i's store keeps $files"
done
out=$(rpc nvmf_get_subsystems)
want "$(jqr "$out" '[.[] | select(.nqn | startswith("nqn.2024-01.io.dnv:"))] | length')" 0 \
	"dnv's subsystems left"
out=$(rpc bdev_lvol_get_lvols)
want "$(jqr "$out" length)" 0 "lvols left"
for i in 1 2; do
	agent_stop "$i" TERM 30
done
for i in 1 2; do
	rpc bdev_lvol_unload_lvstore "{\"lvs_name\": \"${STORE_NAME[i]}\"}" > /dev/null
	rpc bdev_aio_delete "{\"name\": \"${DISK_NAME[i]}\"}" > /dev/null
done
out=$(rpc bdev_get_bdevs)
want "$(jqr "$out" length)" 0 "bdevs left"
out=$(rpc bdev_lvol_get_lvstores)
want "$(jqr "$out" length)" 0 "stores left"
out=$(rpc nvmf_get_subsystems)
want "$(jqr "$out" '[.[].subtype] | join(" ")')" Discovery "subsystems left"
if crashes=$(helper crashes "$LANE_DIR"); then
	fail "an agent crashed: $crashes"
fi
lane_tgt_stop dn || fail "dnv_tgt did not stop cleanly (above)"
out=$(kernel_ours) || fail "cannot list the kernel's controllers"
[[ -z $out ]] || fail "a kernel controller of this run is left: $out"
lane_say "PASS"
