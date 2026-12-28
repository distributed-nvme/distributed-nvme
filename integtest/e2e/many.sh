#!/usr/bin/env bash
#
# many.sh — the end-to-end suite's many-pools case, an opt-in case
# (e2e_integtest.md): its state, its steps and the functions only this case
# calls, with the lane-side helper and the host1 calls the soak and upgrade
# cases use too. Sourced, never run, by integtest/e2e_test.sh, after lib.sh,
# setup.sh, smoke.sh, ops.sh, copy.sh, react.sh and cutoff.sh; the rules of
# the suite, its constants and its state are in that driver's header, which
# also lists the parts and what each holds.

# ---------------------------------------------------------------------------
# The lane side of the opt-in cases: a helper the case installs in the run
# folder, run as root (bash $CASES_C_HELPER <command> <arg>...)
# ---------------------------------------------------------------------------
#
# host0's paths come from sysfs, host1's from its JSON-RPC socket; both are
# printed in one form, `P <h> <subnqn> <uuid> <traddr> <trsvcid> <ana>
# <state>`, state `live` for a controller that serves (host0's controller
# state, host1's controller enabled). host0's writers are fio jobs, started
# as processes of host0 (lanesuite.sh's ls_start), and its verify too, since
# a read of a namespace with no path left waits: only what cannot block runs
# in the helper's foreground. Every process this helper signals is named by
# its role's pid file and start file, as lanesuite.sh's helper names them.
CASES_C_LANE_TEXT=$(
	cat <<'EOF'
# e2e_cases_c.sh — the e2e suite's opt-in cases (many, soak, upgrade) on the
# lane, run as root: bash e2e_cases_c.sh <command> <arg>...
set -u
export PATH=$PATH:/usr/sbin:/sbin LC_ALL=C
[[ -e /etc/dnv-test-vm ]] || { echo "no marker /etc/dnv-test-vm: nothing done" >&2; exit 1; }
cmd=${1:-}
(($#)) && shift

# ours DIR NAME: the pid of process NAME of the role folder DIR while the
# process its pid file and start file name runs (lanesuite.sh's helper).
ours() {
	local pid st s f
	pid=$(cat "$1/$2.pid" 2> /dev/null) || return 1
	[[ $pid =~ ^[0-9]+$ ]] || return 1
	st=$(cat "$1/$2.start" 2> /dev/null) || return 1
	s=$(cat "/proc/$pid/stat" 2> /dev/null) || return 1
	s=${s##*) }
	read -r -a f <<< "$s"
	[[ ${f[0]} != Z && -n $st && ${f[19]:-} == "$st" ]] || return 1
	printf '%s\n' "$pid"
}

# h1_paths PREFIX SOCK: the SPDK host's paths of the subsystems PREFIX
# starts.
h1_paths() {
	[[ -S $2 ]] || return 0
	python3 - "$@" << 'PY'
import json, socket, sys
pfx, sock = sys.argv[1], sys.argv[2]
s = socket.socket(socket.AF_UNIX)
s.settimeout(60)
s.connect(sock)
dec = json.JSONDecoder()
txt = ""
def call(n, method):
    global txt
    s.sendall(json.dumps({"jsonrpc": "2.0", "id": n, "method": method}).encode())
    while True:
        try:
            ans, end = dec.raw_decode(txt.lstrip())
            txt = txt.lstrip()[end:]
            return ans.get("result") or []
        except ValueError:
            chunk = s.recv(1 << 20)
            if not chunk:
                sys.exit("%s: the connection closed" % method)
            txt += chunk.decode()
state = {}
for c in call(1, "bdev_nvme_get_controllers"):
    for x in c.get("ctrlrs") or []:
        t = x.get("trid") or {}
        state[(t.get("subnqn"), t.get("traddr"), t.get("trsvcid"))] = x.get("state")
for b in call(2, "bdev_get_bdevs"):
    for n in (b.get("driver_specific") or {}).get("nvme") or []:
        t = n.get("trid") or {}
        sub = t.get("subnqn") or ""
        if not sub.startswith(pfx):
            continue
        st = state.get((sub, t.get("traddr"), t.get("trsvcid")), "none")
        print("P 1 %s %s %s %s %s %s" % (sub, b.get("uuid") or "-", t.get("traddr"),
              t.get("trsvcid"), (n.get("ns_data") or {}).get("ana_state") or "none",
              "live" if st == "enabled" else st))
PY
}

# paths H0NQN PREFIX SOCK: every path of host0 (its controllers of host NQN
# H0NQN) and of host1 (the SPDK host at SOCK) to a subsystem whose NQN
# starts with PREFIX, one P line each.
paths() {
	local h0=$1 pfx=$2 sock=$3 c nqn a svc st p kv
	for c in /sys/class/nvme/nvme*; do
		[[ -r $c/subsysnqn && $(cat "$c/hostnqn" 2> /dev/null) == "$h0" ]] || continue
		nqn=$(cat "$c/subsysnqn" 2> /dev/null) || continue
		[[ $nqn == "$pfx"* ]] || continue
		a="" svc=""
		for kv in $(tr ',' ' ' < "$c/address" 2> /dev/null); do
			case $kv in
			traddr=*) a=${kv#traddr=} ;;
			trsvcid=*) svc=${kv#trsvcid=} ;;
			esac
		done
		st=$(cat "$c/state" 2> /dev/null)
		for p in "$c"/nvme*c*n*; do
			[[ -e $p/ana_state ]] || continue
			echo "P 0 $nqn $(cat "$p/uuid" 2> /dev/null) $a $svc $(cat "$p/ana_state" 2> /dev/null) ${st:-none}"
		done
	done
	h1_paths "$pfx" "$sock"
	return 0
}

case $cmd in
rpcs) # SOCK B64: the base64 JSON list [[method, params], ...] called in
	# order on one connection; one line each: {"result": ...} or {"error": ...}
	python3 - "$@" << 'PY'
import base64, json, socket, sys
sock = sys.argv[1]
calls = json.loads(base64.b64decode(sys.argv[2]))
s = socket.socket(socket.AF_UNIX)
s.settimeout(900)
s.connect(sock)
dec = json.JSONDecoder()
txt = ""
for i, (m, p) in enumerate(calls):
    req = {"jsonrpc": "2.0", "id": i + 1, "method": m}
    if p is not None:
        req["params"] = p
    s.sendall(json.dumps(req).encode())
    while True:
        try:
            ans, end = dec.raw_decode(txt.lstrip())
            txt = txt.lstrip()[end:]
            break
        except ValueError:
            chunk = s.recv(1 << 20)
            if not chunk:
                print(json.dumps({"error": "%s: the connection closed" % m}))
                sys.exit(1)
            txt += chunk.decode()
    if "error" in ans:
        print(json.dumps({"error": ans["error"]}, separators=(",", ":")))
    else:
        print(json.dumps({"result": ans.get("result")}, separators=(",", ":")))
PY
	;;
paths) # H0NQN PREFIX SOCK
	paths "$@"
	;;
sampler) # FILE SECS H0NQN PREFIX SOCK: a sample of every path twice a second
	# into FILE, a `T <epoch>` line and the P lines, until FILE.stop or SECS
	file=$1 end=$((SECONDS + $2))
	shift 2
	while [[ ! -e $file.stop ]] && ((SECONDS < end)); do
		{ echo "T $EPOCHREALTIME"; paths "$@"; } >> "$file"
		sleep 0.5
	done
	;;
fio_job) # DIR IOPS BYTES OFF SEED UUID...: host0's writers' job file, one job
	# per namespace in order, DIR/jobs (`<i> <uuid> <node> <off>` each);
	# prints `job=<i> uuid=<uuid> node=<dev>` per job
	dir=$1 iops=$2 bytes=$3 off=$4 seed=$5 i=0
	shift 5
	mkdir -p "$dir" || exit 1
	rm -f "$dir"/lat_*.log "$dir/write.json" "$dir/write.err"
	: > "$dir/jobs"
	{
		printf '[global]\nrw=write\nbs=4k\nioengine=psync\niodepth=1\n'
		printf 'direct=1\nsync=1\nrate_iops=%s\nverify=crc32c\n' "$iops"
		printf 'do_verify=0\nverify_state_save=0\ncontinue_on_error=write\n'
		printf 'write_lat_log=%s/lat\nlog_unix_epoch=1\nlog_offset=1\n' "$dir"
		printf 'thread\noffset=%s\nsize=%s\nrandseed=%s\n' "$off" "$bytes" "$seed"
	} > "$dir/write.fio"
	for uuid; do
		node=$(readlink -f "/dev/disk/by-id/nvme-uuid.$uuid" 2> /dev/null) || node=""
		[[ -n $node && -b $node ]] || { echo "fio_job: nvme-uuid.$uuid names no block device ('$node')" >&2; exit 1; }
		printf '[mw%s]\nfilename=%s\n' "$i" "$node" >> "$dir/write.fio"
		echo "$i $uuid $node $off" >> "$dir/jobs"
		echo "job=$i uuid=$uuid node=$node"
		i=$((i + 1))
	done
	;;
fio_jobs) # DIR ROLEDIR NAME [all]: per job `job=<i> wios=<writes its device
	# completed> done=<completed writes> last_ms=<epoch ms> errs=<failed writes
	# before the last completed one> max_off=<offset of the last completed
	# write, or -1>` (the last four from the latency log fio writes as it ends),
	# with `all` one `err=<i> <offset> <epoch ms of the completion before it,
	# or 0> <its place in the run of failed writes after it>` line per failed
	# write; then `running=yes|no`
	dir=$1 rdir=$2 name=$3 all=${4:-}
	errs_of() {
		awk -F', *' -v base="$2" '
			{ t[$5 + 0] = $1; if ($5 + 0 > m) m = $5 + 0; n++ }
			END {
				if (!n) exit
				p = 0
				for (o = base + 0; o < m; o += 4096) {
					if (o in t) { p = t[o]; j = 0 }
					else printf "%.0f %.0f %d\n", o, p, ++j
				}
			}' "$1" 2> /dev/null
		return 0
	}
	if [[ -s $dir/jobs ]]; then
		while read -r i uuid node off; do
			log=$dir/lat_lat.$((i + 1)).log
			wios=$(awk '{ print $5 }' "/sys/block/${node##*/}/stat" 2> /dev/null)
			read -r nok last maxo < <(awk -F', *' '
				{ n++; t = $1; if ($5 + 0 > m) m = $5 + 0 }
				END { printf "%d %.0f %.0f\n", n, (n ? t : 0), (n ? m : -1) }' \
				"$log" 2> /dev/null || echo "0 0 -1")
			errs=$(errs_of "$log" "$off" | grep -c .)
			echo "job=$i wios=${wios:-0} done=${nok:-0} last_ms=${last:-0} errs=${errs:-0} max_off=$maxo"
			[[ $all != all ]] || errs_of "$log" "$off" | sed "s/^/err=$i /"
		done < "$dir/jobs"
	fi
	if ours "$rdir" "$name" > /dev/null; then echo running=yes; else echo running=no; fi
	;;
lat_max) # DIR FROM_MS TO_MS: per job `lat=<i> <the longest latency in ms of a
	# write completed between the two epoch times> <the writes completed then>`
	dir=$1
	while read -r i uuid node off; do
		awk -F', *' -v a="$2" -v b="$3" -v i="$i" '
			$1 + 0 >= a + 0 && $1 + 0 <= b + 0 { n++; if ($2 + 0 > m) m = $2 + 0 }
			END { printf "lat=%s %d %d\n", i, m / 1000000, n }' \
			"$dir/lat_lat.$((i + 1)).log" 2> /dev/null || echo "lat=$i 0 0"
	done < "$dir/jobs"
	;;
fio_verify) # DIR OFF SEED I:BYTES...: host0 reads back, with fio's verify,
	# the first BYTES from OFF of job I's device (the writers' job file, with
	# verify_only and the seed of the writes); DIR/verify.out gets `vrc=<fio's
	# exit code>`, `vread=<i> <bytes read>` per job and `vfail=<i> <offset>` per
	# block that fails, then `vdone`. Run as a process of host0: it may wait.
	dir=$1 off=$2 seed=$3 rc=0
	shift 3
	out=$dir/verify.out
	: > "$out"
	{
		printf '[global]\nrw=write\nbs=4k\nioengine=psync\niodepth=1\n'
		printf 'direct=1\nverify=crc32c\nverify_only=1\nverify_header_seed=1\n'
		printf 'continue_on_error=verify\nthread\noffset=%s\nrandseed=%s\n' "$off" "$seed"
	} > "$dir/verify.fio"
	for spec; do
		i=${spec%%:*} bytes=${spec#*:}
		node=$(awk -v i="$i" '$1 == i { print $3 }' "$dir/jobs")
		[[ -n $node ]] || { echo "fio_verify: no job $i" >> "$out"; echo vdone >> "$out"; exit 1; }
		printf '[mw%s]\nfilename=%s\nsize=%s\n' "$i" "$node" "$bytes" >> "$dir/verify.fio"
	done
	fio "$dir/verify.fio" --output-format=json --output="$dir/verify.json" < /dev/null > /dev/null \
		2> "$dir/verify.err" || rc=$?
	{
		echo "vrc=$rc"
		awk '/"jobname"/ { gsub(/[",]/, ""); name = $3; sub(/^mw/, "", name) }
			/"read"[[:space:]]*:/ { r = 1 }
			r && /"io_bytes"/ { gsub(/[^0-9]/, ""); print "vread=" name " " $0; r = 0 }' \
			"$dir/verify.json" 2> /dev/null
		while read -r j uuid node n; do
			awk -v node="$node" -v j="$j" '
				index($0, "at file " node " offset ") {
					o = $0; sub(/.* offset /, "", o); sub(/[^0-9].*/, "", o)
					print "vfail=" j " " o
				}' "$dir/verify.err" 2> /dev/null
		done < "$dir/jobs"
		echo vdone
	} >> "$out"
	;;
devs) # present|absent UUID...: each uuid whose host0 link
	# /dev/disk/by-id/nvme-uuid.<uuid> is not as asked
	want=$1
	shift
	for u; do
		if [[ -e /dev/disk/by-id/nvme-uuid.$u ]]; then
			[[ $want == present ]] || echo "$u"
		else
			[[ $want == absent ]] || echo "$u"
		fi
	done
	;;
reset_conns) # ROLEDIR NAME ADDR PORT STATE: a TCP reset (ss -K) of every
	# socket of process NAME to ADDR:PORT in STATE (established, syn-sent),
	# one at a time, each named by both ends; prints the count
	pid=$(ours "$1" "$2") || { echo "reset_conns: $2 of $1 does not run" >&2; exit 1; }
	addr=$3 port=$4 st=$5 n=0
	while read -r la lp; do
		ss -K -t -n state "$st" src "$la:$lp" dst "$addr:$port" > /dev/null 2>&1 && n=$((n + 1))
	done < <(ss -t -n -p -H state "$st" 2> /dev/null | awk -v pid="pid=$pid," -v peer="$addr:$port" '
		index($0, pid) {
			k = 0
			for (i = 1; i <= NF; i++) if ($i ~ /^[0-9.]+:[0-9]+$/) e[++k] = $i
			if (k >= 2 && e[2] == peer) { la = e[1]; lp = la; sub(/.*:/, "", lp); sub(/:[0-9]+$/, "", la); print la, lp }
		}')
	echo "reset=$n"
	;;
pstate) # ROLEDIR NAME: the state letter of process NAME (R, S, T, ...)
	pid=$(ours "$1" "$2") || { echo "pstate: $2 of $1 does not run" >&2; exit 1; }
	s=$(cat "/proc/$pid/stat") || exit 1
	s=${s##*) }
	echo "state=${s%% *}"
	;;
duty) # ROLEDIR NAME STOP_MS PERIOD_MS: SIGSTOP of process NAME for STOP_MS of
	# every PERIOD_MS until this ends; SIGCONT as it ends
	rdir=$1 name=$2 stop=$3 period=$4
	cont() { pid=$(ours "$rdir" "$name") && kill -CONT "$pid" 2> /dev/null; exit 0; }
	trap cont TERM INT HUP EXIT
	while :; do
		pid=$(ours "$rdir" "$name") || exit 1
		kill -STOP "$pid" 2> /dev/null
		sleep "$(awk -v m="$stop" 'BEGIN { printf "%.3f", m / 1000 }')"
		kill -CONT "$pid" 2> /dev/null
		sleep "$(awk -v m="$((period - stop))" 'BEGIN { printf "%.3f", m / 1000 }')"
	done
	;;
proc_sample) # LABEL=ROLEDIR/NAME...: per program `<label> rss_kib=<n> fds=<n>
	# threads=<n>`, or `<label> gone`
	for spec; do
		label=${spec%%=*} p=${spec#*=}
		if pid=$(ours "${p%/*}" "${p##*/}"); then
			rss=$(awk '/^VmRSS:/ { print $2 }' "/proc/$pid/status" 2> /dev/null)
			thr=$(awk '/^Threads:/ { print $2 }' "/proc/$pid/status" 2> /dev/null)
			fds=$(find "/proc/$pid/fd" -mindepth 1 -maxdepth 1 2> /dev/null | wc -l)
			echo "$label rss_kib=${rss:-0} fds=$fds threads=${thr:-0}"
		else
			echo "$label gone"
		fi
	done
	;;
cmdline) # ROLEDIR NAME: the argv of process NAME, one word a line
	pid=$(ours "$1" "$2") || { echo "cmdline: $2 of $1 does not run" >&2; exit 1; }
	tr '\0' '\n' < "/proc/$pid/cmdline"
	;;
store_aside) # DIR: an agent's local store copied to DIR.aside and emptied
	[[ -d $1 ]] || { echo "store_aside: $1 is no directory" >&2; exit 1; }
	owner=$(stat -c %u:%g "$1")
	rm -rf "$1.aside" && cp -a "$1" "$1.aside" && rm -rf "$1" && mkdir "$1" && chown "$owner" "$1" ||
		{ echo "store_aside: copying $1 aside or emptying it failed" >&2; exit 1; }
	echo "aside=$1.aside files=$(find "$1.aside" -type f | wc -l)"
	;;
etcd_restore) # ETCDUTL SNAP DATADIR NAME PEERURL: the data directory moved
	# aside, the snapshot restored into it, owned as it was
	etcdutl=$1 snap=$2 dd=$3 name=$4 peer=$5
	[[ -d $dd ]] || { echo "etcd_restore: no $dd" >&2; exit 1; }
	owner=$(stat -c %u:%g "$dd")
	rm -rf "$dd.before-restore" && mv "$dd" "$dd.before-restore" || exit 1
	"$etcdutl" snapshot restore "$snap" --data-dir "$dd" --name "$name" \
		--initial-cluster "$name=$peer" --initial-advertise-peer-urls "$peer" || exit 1
	chown -R "$owner" "$dd"
	;;
pattern) # FILE MIB: MIB MiB of random bytes in FILE; prints its digest
	mkdir -p "$(dirname "$1")" && head -c "$(($2 << 20))" /dev/urandom > "$1" &&
		sha256sum "$1" | cut -c1-64
	;;
dev_write) # FILE UUID MIB: FILE's first MIB MiB written over host0's device of
	# the namespace UUID from its start, synced
	dev=$(readlink -f "/dev/disk/by-id/nvme-uuid.$2") && [[ -b $dev ]] ||
		{ echo "dev_write: nvme-uuid.$2 names no block device" >&2; exit 1; }
	dd if="$1" of="$dev" bs=1M count="$3" conv=fsync status=none
	;;
dev_sha) # UUID MIB: the digest of the first MIB MiB of host0's device of the
	# namespace UUID, read past the page cache's copy
	dev=$(readlink -f "/dev/disk/by-id/nvme-uuid.$1") && [[ -b $dev ]] ||
		{ echo "dev_sha: nvme-uuid.$1 names no block device" >&2; exit 1; }
	blockdev --flushbufs "$dev" || exit 1
	dd if="$dev" bs=1M count="$2" status=none | sha256sum | cut -c1-64
	;;
*)
	echo "unknown command '$cmd'" >&2
	exit 2
	;;
esac
EOF
)
CASES_C_HELPER=""

# cases_c_lane_up installs the lane-side helper in the run folder, once per
# run.
cases_c_lane_up() {
	local b64
	[ -z "$CASES_C_HELPER" ] || return 0
	b64=$(printf '%s\n' "$CASES_C_LANE_TEXT" | base64 -w0)
	# shellcheck disable=SC2016 # the lane's own script
	lane_root_script 'printf %s "$2" | base64 -d > "$1" && chmod 755 "$1"' \
		"$LANE_DIR/e2e_cases_c.sh" "$b64" ||
		die "cannot install the cases' helper in $LANE_DIR on the lane"
	CASES_C_HELPER=$LANE_DIR/e2e_cases_c.sh
}

# cases_c ARG...: one command of the lane-side helper, as root.
cases_c() {
	lane_sudo bash "$CASES_C_HELPER" "$@"
}

# cases_c_watched SECS ARG...: cases_c under a watchdog on the driver: a
# command that reads or writes a device of host0 may wait for a path, and
# the driver must not wait with it.
cases_c_watched() { # <secs> <arg…>
	local secs=$1
	shift
	lane_sudo_cmd bash "$CASES_C_HELPER" "$@"
	timeout -k 5 "$secs" "${LANE_CMD[@]}"
}

# cases_c_log_mark prints the line count of the log <file> on the lane.
cases_c_log_mark() { # <file>
	local n
	n=$(lane_sudo wc -l "$1") || die "cannot count the lines of $1 on the lane"
	n=${n%% *}
	case "$n" in
	'' | *[!0-9]*) die "the line count of $1 on the lane reads '$n'" ;;
	esac
	echo "$n"
}

# cases_c_log_after prints the lines of the log <file> on the lane after line
# <mark> that hold one of the fixed strings <str…>.
cases_c_log_after() { # <file> <mark> <str…>
	local file=$1 mark=$2
	shift 2
	# shellcheck disable=SC2016 # the lane's own script
	lane_root_script 'f=$1 from=$2
shift 2
args=()
for s in "$@"; do args+=(-e "$s"); done
tail -n +"$from" "$f" | grep -aF "${args[@]}" || [ $? -eq 1 ]' \
		"$file" "$((mark + 1))" "$@"
}

# ---------------------------------------------------------------------------
# host1, the SPDK host process: its calls (plan D.2.7, host1 on the lane)
# ---------------------------------------------------------------------------
#
# host1 is a test-build dnv_tgt with the host's start-up config
# (bdev_retry_count 3, so an IO that fails on one path is tried on
# another). It reaches a subsystem through the cdc when it runs a discovery
# service there (bdev_nvme_start_discovery: the service attaches every
# subsystem of host1's records, each path of a subsystem under one
# controller, multipath); without one, the case attaches each cntlr's path
# by hand (bdev_nvme_attach_controller, multipath "multipath"), as a second
# service would attach setup's subsystem again and the controller nodes
# refuse a second controller of one host at one listener. A namespace's bdev
# is found by its uuid. Its writers are dnvtest loads (dnvtest_load_start)
# with a journal on the lane, which dnvtest_verify replays when it reads
# their range back; a delay bdev over each namespace's bdev holds every IO's
# completion for a second divided by the writer's rate, so a load of one IO
# in flight runs at that rate, as host0's fio does.

H1_SPDK_ATTACH='{"ctrlr_loss_timeout_sec":-1,"reconnect_delay_sec":1}'
# The controllers a case attached by hand: name -> its subsystem.
declare -A H1_BYHAND=()

# h1_sock prints the socket of host1's dnv_tgt.
h1_sock() {
	ls_tgt_sock host1
}

# role_rpcs <role> CALL...: each CALL, `<method> <params JSON>` ("null" for
# none), on the dnv_tgt of <role> in order, on one connection; prints one
# `{"result": ...}` or `{"error": ...}` line per call.
role_rpcs() { # <role> <"method params">…
	local role=$1 list b64 c
	shift
	list=$(for c in "$@"; do printf '%s\n' "$c"; done |
		"$JQ" -R -c -s 'split("\n") | map(select(. != "")
			| capture("^(?<m>[^ ]+) (?<p>.*)$") | [.m, (.p | fromjson)])') ||
		die "role_rpcs: a call that does not parse: $*"
	b64=$(printf '%s' "$list" | base64 -w0)
	cases_c rpcs "$(ls_tgt_sock "$role")" "$b64"
}

# h1_rpcs CALL...: role_rpcs on host1.
h1_rpcs() { # <"method params">…
	role_rpcs host1 "$@"
}

# h1_rpc METHOD PARAMS: one call on host1; prints its result, dies on an
# error.
h1_rpc() { # <method> <params JSON>
	local out
	out=$(h1_rpcs "$1 ${2:-null}") || die "host1: $1 did not answer"
	if [ "$(jq_of "$out" 'has("error")')" = true ]; then
		die "host1: $1 failed: $(jq_of "$out" '.error | tostring')"
	fi
	jq_of "$out" '.result | tostring'
}

# h1_disc_name prints the name of host1's discovery service at the cdc, or
# nothing when it runs none.
h1_disc_name() {
	local out
	out=$(ls_rpc host1 bdev_nvme_get_discovery_info) ||
		die "host1: bdev_nvme_get_discovery_info did not answer"
	jq_of "$out" "[.[] | select(.trid.traddr == \"$CP_IP\" and
		(.trid.trsvcid | tostring) == \"$CDC_PORT\") | .name] | first // empty"
}

# h1_bdevs prints `<uuid> <bdev>` for every NVMe bdev of host1.
h1_bdevs() {
	local out
	out=$(ls_rpc host1 bdev_get_bdevs) || return 1
	jq_of "$out" '.[] | select(.driver_specific.nvme != null and .uuid != null)
		| "\(.uuid) \(.name)"'
}

# h1_bdev_of prints the name of host1's NVMe bdev of the namespace <uuid>, or
# nothing.
h1_bdev_of() { # <uuid>
	h1_bdevs | awk -v u="$1" '$1 == u { print $2; exit }'
}

# h1_has_bdevs is the predicate of a wait on host1's bdevs: one for every
# namespace <uuid…>; the bdev names go to H1_BDEV[uuid].
declare -A H1_BDEV=()
h1_has_bdevs() { # <uuid…>
	local all u b
	all=$(h1_bdevs) || return 1
	for u in "$@"; do
		b=$(printf '%s\n' "$all" | awk -v u="$u" '$1 == u { print $2; exit }')
		[ -n "$b" ] || return 1
		H1_BDEV[$u]=$b
	done
}

# h1_attach_pool <name> <nqn> attaches host1 to the subsystem <nqn> of the
# pool $SP by hand, a path through each enabled cntlr's listener, the
# primary's first, under controller <name>, unless host1 runs a discovery
# service at the cdc, which attaches it itself.
h1_attach_pool() { # <name> <nqn>
	local name=$1 nqn=$2 i order out
	[ -z "$(h1_disc_name)" ] || return 0
	sp_refresh
	sp_read_roles
	order="$PRIMARY_POS"
	for i in "${!CNTLR_IDS[@]}"; do
		[ "$i" = "$PRIMARY_POS" ] || order="$order $i"
	done
	for i in $order; do
		[ "${CNTLR_DISABLED[$i]}" = false ] || continue
		out=$(ls_spdk_attach host1 "$name" "${CNTLR_TRADDRS[$i]}" \
			"${CNTLR_TRSVCIDS[$i]}" "$nqn" --hostnqn "${HOST_NQN[1]}" \
			--params "$H1_SPDK_ATTACH") ||
			die "host1: bdev_nvme_attach_controller $name to $nqn at" \
				"${CNTLR_TRADDRS[$i]}:${CNTLR_TRSVCIDS[$i]} failed"
		log "  host1: $name attached to $nqn at ${CNTLR_TRADDRS[$i]}:${CNTLR_TRSVCIDS[$i]}: $out"
	done
	H1_BYHAND[$name]=$nqn
}

# h1_ctrlr_gone is true once host1 lists no controller <name>.
h1_ctrlr_gone() { # <name>
	local out
	out=$(ls_rpc host1 bdev_nvme_get_controllers 2>/dev/null) || return 1
	[ "$(jq_of "$out" "[.[] | select(.name == \"$1\")] | length")" = 0 ]
}

# h1_no_ctrlr_of is true once host1 holds no controller path to a subsystem
# whose NQN starts with <prefix>: a discovery service detaches those whose
# records the cdc no longer serves.
h1_no_ctrlr_of() { # <prefix>
	local out
	out=$(ls_rpc host1 bdev_nvme_get_controllers 2>/dev/null) || return 1
	[ "$(jq_of "$out" "[.[].ctrlrs[]? | select((.trid.subnqn // \"\") | startswith(\"$1\"))] | length")" = 0 ]
}

# h1_has_ctrlr_of is true while host1 holds a controller path to the
# subsystem <nqn>.
h1_has_ctrlr_of() { # <nqn>
	local out
	out=$(ls_rpc host1 bdev_nvme_get_controllers 2>/dev/null) || return 1
	[ "$(jq_of "$out" "[.[].ctrlrs[]? | select(.trid.subnqn == \"$1\")] | length")" != 0 ]
}

# h1_detach <name> detaches a controller attached by hand, every path, and
# waits until host1 lists it no more: host1 must not stop while one is torn
# down.
h1_detach() { # <name>
	[ -n "${H1_BYHAND[$1]:-}" ] || return 0
	ls_spdk_detach host1 "$1" >/dev/null || die "host1: the detach of $1 failed"
	wait_until "$WAIT_SHORT" "host1's controller $1 to be gone" h1_ctrlr_gone "$1"
	unset 'H1_BYHAND[$1]'
}

# h1_delay_create <name> <base bdev> <latency us>: a delay bdev over <base>,
# every IO's completion held <latency> us.
h1_delay_create() { # <name> <base> <us>
	h1_rpc bdev_delay_create "$("$JQ" -n -c --arg n "$1" --arg b "$2" --argjson u "$3" \
		'{name: $n, base_bdev_name: $b, avg_read_latency: $u, p99_read_latency: $u,
		  avg_write_latency: $u, p99_write_latency: $u}')" >/dev/null
}

# h1_delay_delete <name>: dnvtest's descriptor of the delay bdev closed, then
# the bdev deleted (gone already counts).
h1_delay_delete() { # <name>
	local out
	out=$(h1_rpcs "dnvtest_close {\"bdev\":\"$1\"}" \
		"bdev_delay_delete {\"name\":\"$1\"}") || die "host1: deleting $1 did not answer"
	log "  host1: $1 closed and deleted: $(printf '%s' "$out" | tr '\n' ' ')"
}

# h1_load_start <name> <bdev> <offset blocks> <blocks> <seed base> <journal>
# [append]: a dnvtest load, one write in flight, in its range.
h1_load_start() { # <name> <bdev> <off> <num> <seed base> <journal> [append]
	h1_rpc dnvtest_load_start "$("$JQ" -n -c --arg n "$1" --arg b "$2" \
		--argjson o "$3" --argjson c "$4" --argjson s "$5" --arg j "$6" \
		--argjson a "$([ "${7:-}" = append ] && echo true || echo false)" \
		'{name: $n, bdev: $b, offset_blocks: $o, num_blocks: $c, qd: 1,
		  write_pct: 100, seed_base: $s, io_blocks: 1, journal: $j, append: $a}')" \
		>/dev/null
}

# h1_loads prints, per load <name…>, `load=<name> state=<s> writes=<n>
# wfail=<n> rfail=<n> sfail=<n> viol=<n> inflight=<n>` (dnvtest_load_status;
# `load=<name> gone` for one that does not answer).
h1_loads() { # <name…>
	local n calls=()
	for n in "$@"; do calls+=("dnvtest_load_status {\"name\":\"$n\"}"); done
	h1_rpcs "${calls[@]}" | "$JQ" -r -s --args '[., $ARGS.positional] | transpose[]
		| if .[0].result then .[0].result
		  | "load=\(.name) state=\(.state) writes=\(.writes) wfail=\(.write_failures) rfail=\(.read_failures) sfail=\(.submit_failures) viol=\(.violations) inflight=\(.inflight)"
		  else "load=\(.[1]) gone" end' "$@"
}

# h1_loads_field prints the field <key> of every line of h1_loads <name…>,
# `<name> <value>` each.
h1_loads_field() { # <key> <name…>
	local k=$1
	shift
	h1_loads "$@" | awk -v k="$k" '{
		n = ""; v = "gone"
		for (i = 1; i <= NF; i++) {
			split($i, kv, "=")
			if (kv[1] == "load") n = kv[2]
			if (kv[1] == k) v = kv[2]
		}
		print n, v }'
}

# h1_load_stop <name>: the load stopped after its IO in flight; dies unless
# it saw no violation of what it wrote (a lost write, a read gone back in
# time); prints its stats line.
h1_load_stop() { # <name>
	local out
	out=$(h1_rpc dnvtest_load_stop "{\"name\":\"$1\",\"timeout_ms\":60000}")
	[ "$(jq_of "$out" '.stuck // false')" = false ] ||
		die "host1: the load $1 did not stop: an IO of it hangs ($out)"
	[ "$(jq_of "$out" '.violations')" = 0 ] ||
		die "host1: the load $1 saw what it wrote broken: $(jq_of "$out" '.violation_samples | tostring')"
	jq_of "$out" '"load=\(.name) writes=\(.writes) wfail=\(.write_failures) rfail=\(.read_failures) viol=\(.violations)"'
}

# h1_verify <bdev> <offset blocks> <blocks> <journal> <what>: dnvtest_verify
# replays the journal and reads the range back: every acknowledged write
# must read back, none older, nothing never written; a failed write's block
# may hold its write or what was there.
h1_verify() { # <bdev> <off> <num> <journal> <what>
	local out
	out=$(h1_rpc dnvtest_verify "$("$JQ" -n -c --arg b "$1" --argjson o "$2" \
		--argjson c "$3" --arg j "$4" \
		'{bdev: $b, offset_blocks: $o, num_blocks: $c, journal: $j}')")
	log "  host1 verify of $5: $(jq_of "$out" '"checked \(.checked) ok \(.ok) lost \(.lost) back_in_time \(.back_in_time) garbage \(.garbage) unexpected \(.unexpected) read_failures \(.read_failures) journal_lines \(.journal_lines) failed_seeds \(.failed_seeds)"')"
	assert_eq "$(jq_of "$out" '.status')" success "host1: the verify of $5 ran to its end"
	assert_eq "$(jq_of "$out" '[.lost, .back_in_time, .garbage, .unexpected,
		.read_failures, .unreadable, .journal_violations] | map(. // 0) | add')" 0 \
		"host1: blocks of $5 that lost an acknowledged write, went back in time, hold what no write wrote, or could not be read ($(jq_of "$out" '(.samples // [])[:5] | tostring'))"
	assert_eq "$(jq_of "$out" '.checked')" "$3" "host1: the blocks the verify of $5 read"
}

# ---------------------------------------------------------------------------
# A primary's stack, from its typed rows
# ---------------------------------------------------------------------------

STACK_ROWS_LAST=""

# typed_stack_ready is the predicate of a wait on the stack of the pool $SP's
# primary <cntlr id>, read from the typed rows of its `cntlr inspect`:
# every group's mirror, every slice's concat and store and every leg OK, as
# many of each as the pool's record holds; every subsystem, namespace and
# gate row it reports and every volume's lvol in every slice OK; and the
# term it serves at the cntlr's own term (CntlrInfo.term_served,
# Cntlr.primary_revision).
typed_stack_ready() { # <cntlr id>
	local term got want
	ctl_try sp get || return 1
	SP_JSON=$CTL_OUT
	term=$(jq_of "$SP_JSON" "[.sp_conf.cntlr_id_list, .cntlr_list] | transpose
		| map(select(.[0] == \"$1\")) | .[0][1].primary_revision // \"0\"")
	want=$(jq_of "$SP_JSON" '[([.slice_list[] | (.meta_grp_list + .data_grp_list)[]] | length),
		([.slice_list[] | (.meta_grp_list + .data_grp_list)[] | .leg_list[]] | length),
		(.slice_list | length)] | map(tostring) | join(" ")')
	ctl_try cntlr inspect --id "$1" || return 1
	got=$(jq_of "$CTL_OUT" 'def ok(m): [(m // {})[] | select(.status == "RES_STATUS_OK")] | length;
		def bad(m): [(m // {}) | to_entries[] | select(.value.status != "RES_STATUS_OK")
		  | "\(.key):\(.value.status) \(.value.details // "")"];
		.cntlr_info as $c
		| [ok($c.grp_id_to_mirror), ok($c.leg_id_to_leg), ok($c.slice_id_to_concat),
		 ok($c.slice_id_to_store)] as $n
		| ([bad($c.grp_id_to_mirror), bad($c.leg_id_to_leg), bad($c.slice_id_to_concat),
		    bad($c.slice_id_to_store), bad($c.ss_id_to_subsystem), bad($c.ns_id_to_namespace),
		    bad($c.ns_id_to_gate),
		    [($c.td_id_to_volume // {})[] | bad(.slice_id_to_lvol)[]]] | add) as $b
		| "\($n[0]) \($n[1]) \($n[2]) \($n[2] == $n[3]) \(ok($c.ns_id_to_gate))"
		  + " served=\($c.term_served // "0") bad=\($b | join("; "))"')
	if [ "$got" != "$STACK_ROWS_LAST" ]; then
		STACK_ROWS_LAST=$got
		log "  cntlr $1: mirrors legs concats store=concat gates: $got (want $want, term $term)"
	fi
	case "$got" in
	"$want true "*" served=$term bad=") ;;
	*) return 1 ;;
	esac
	[ "$term" != 0 ]
}

# ---------------------------------------------------------------------------
# The many-pools case (e2e_integtest.md, The cases, many), an opt-in case
# ---------------------------------------------------------------------------
#
# Under the CSI driver every volume is a pool of its own, so a controller node
# of a cluster with many volumes holds many primaries, and its loss fails all
# of them over at once. This case builds MANY_POOL_CNT one-slice pools of
# LEGS-leg mirrors over the three controller nodes, setup's pool as the
# first, each with two cntlrs, a thin device and a namespace both hosts reach
# through the cdc; puts a low write load from both hosts on every pool; and
# cuts the controller node that holds the most primaries twice, first by
# dropping every packet to and from its address (the suite's nftables table),
# then, once it is back, by stopping its cn agent. Per pool it records the
# time from the cut to the fence, to the failover and to each host's path
# turning optimized, the longest write host0 saw, the failed writes of both
# hosts and the failovers the worker logged, from the records on the lane
# and not from the driver's polls, which at many pools take seconds a sweep.
# Each cut picks the node again: the first moves every primary off the node
# it cuts. host1 never acts on a keep-alive left unanswered, so its
# connections to a node whose packets are dropped are reset at its
# keep-alive timeout, as a peer's reset would (the lab's takeover (d)), and
# its connects still waiting are reset once the drops end.
#
# The pools are built under the cutoff set: a failover within seconds of the
# cut, and nothing else (sp_thresholds).

# The pool count, setup's pool included: --pool-cnt (parse_args), at most
# LANE_POOL_CNT_MAX on the lane.
MANY_POOL_CNT=""

# The writers (many_writers): each host writes each pool's thin device, one
# 4 KiB write a second, over its own range of MANY_RANGE bytes, which lasts
# MANY_WRITE_SECS at least; host1's range follows host0's. host0 writes in
# order (fio), host1 at random in its range (a dnvtest load). The thin
# device holds both ranges whole, and so the pool's data group stays under
# its low water mark, as setup's pool stays with its baseline too: no grow
# runs while the case measures.
MANY_IOPS=1
MANY_WRITE_SECS=2400
MANY_RANGE=$((MANY_IOPS * MANY_WRITE_SECS * 4096))
MANY_TD=mt
MANY_TD_SIZE=$((20 << 20))

# The seconds from a packet cut to each moved pool's namespace optimized on
# both hosts that the case asserts (many_judge): an "eventually" bound (plan
# 5.5), the hosts' IO timeout twice over.
MANY_ANA_BOUND=60

# host1's keep-alive timeout (SPDK's default, keep_alive_timeout_ms 10000):
# the cut's reset of its connections comes then.
MANY_H1_KATO=10

# The samplers' own stop, should the run stop before it stops them: the sum
# of the bounds of every wait a cut spans (many_snapshot) and
# MANY_TIMER_SLACK.
MANY_SAMPLER_SECS=0
MANY_TIMER_SLACK=300

# The namespaces' uuids: MANY_UUID_BASE and the pool's index as four hex
# digits, so a host finds each by its uuid. Each namespace's NGUID is given
# the same 16 bytes: an SPDK host names a bdev by the namespace's NGUID where
# it has one (spdk-26.09 module/bdev/nvme/bdev_nvme.c, nvme_disk_create), and
# the gateway would mint a random one, so host1's bdev of a namespace carries
# its uuid only so.
MANY_UUID_BASE=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7d

# The records' times as epoch seconds: the log records' `time`, an RFC 3339
# time with a fraction and a zone, in jq.
MANY_EPOCH_JQ='def epoch: capture("^(?<d>[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?<f>\\.[0-9]+)?(?<z>Z|[+-][0-9]{2}:[0-9]{2})$")
	| ((.d + "Z") | fromdateiso8601) + ((.f // ".0") | ("0" + .) | tonumber)
	- (if .z == "Z" then 0 else ((.z[1:3] | tonumber) * 3600
	   + (.z[4:6] | tonumber) * 60) * (if .z[0:1] == "-" then -1 else 1 end) end);'

# Per pool i, 0 for setup's: its name, ids, subsystem, namespace index and
# uuid, the roles many_read_roles last read, and host1's bdev of its
# namespace, the delay bdev over it, its load and its journal.
MANY_NAME=()
MANY_SPID=()
MANY_SS=()
MANY_SSID=()
MANY_NSIDX=()
MANY_NSID=()
MANY_UUID=()
MANY_PRIM=()
MANY_PRIM_CN=()
MANY_PRIM_ADDR=()
MANY_STBY=()
MANY_STBY_CN=()
MANY_STBY_ADDR=()
MANY_H1_BDEV=()
MANY_H1_DLY=()
MANY_H1_LOAD=()
MANY_H1_JNL=()
# The generation of the writers (soak: one a cycle), which seeds host0's fio
# and sets host1's seed base, and the generations' failed writes host1 has
# counted, per load.
MANY_GEN=0
declare -A MANY_H1_WF_BASE=()
# The sides each disk node carries at the case's widest, by its address.
declare -A MANY_DN_SIDES=()
# What the two cuts recorded, one line per pool each, for the verdict.
MANY_ROWS=()
# host0's writers' folder on the lane, and the paths' last read.
MANY_DIR=""
MANY_PATHS=""
MANY_PATHS_LAST=""

# many_cn_role prints the lane role of controller node <v>.
many_cn_role() { # <v>
	printf 'cn%s\n' "$1"
}

# many_in runs <cmd…> on pool <i>: dnvctl's --sp and every helper that
# reads $SP name it while the command runs, as bash gives the callee the
# caller's locals.
many_in() { # <i> <cmd…>
	local SP=${MANY_NAME[$1]}
	shift
	"$@"
}

# many_read_roles reads pool <i>'s roles into the MANY_* arrays. It leaves
# SP_JSON and the CNTLR_* arrays at that pool's, so its callers read the
# roles of setup's pool again before the shared ending.
many_read_roles() { # <i>
	local i=$1
	many_in "$i" sp_refresh
	many_in "$i" sp_read_roles
	MANY_PRIM[i]=$PRIMARY_CNTLR_ID
	MANY_PRIM_CN[i]=$PRIMARY_CN
	MANY_PRIM_ADDR[i]=$PRIMARY_TRADDR
	MANY_STBY[i]=$STANDBY_CNTLR_ID
	MANY_STBY_CN[i]=$STANDBY_CN
	MANY_STBY_ADDR[i]=$STANDBY_TRADDR
}

# many_back_to_setup reads setup's pool's roles back into SP_JSON and the
# CNTLR_* arrays, which the shared ending reads.
many_back_to_setup() {
	sp_refresh
	sp_read_roles
}

# many_ms prints an epoch time in seconds as whole milliseconds, and
# many_after <t> <t0> the seconds from <t0> to <t> to a tenth: the lane's
# times carry fractions, which shell arithmetic does not.
many_ms() { awk -v t="$1" 'BEGIN { printf "%.0f", t * 1000 }'; }
many_after() { awk -v t="$1" -v t0="$2" 'BEGIN { printf "%.1f", t - t0 }'; }

# many_most_primaries prints the controller node that holds the most
# primaries of the case's pools, by the roles many_read_roles read, the
# lowest index among equals.
many_most_primaries() {
	local i v best=0 cnt=""
	local -a n=()
	for v in "${!CN[@]}"; do n[v]=0; done
	for i in "${!MANY_NAME[@]}"; do
		v=${MANY_PRIM_CN[$i]}
		n[v]=$((n[v] + 1))
	done
	for v in "${!CN[@]}"; do
		[ "${n[$v]}" -le "${n[$best]}" ] || best=$v
	done
	for v in "${!CN[@]}"; do
		cnt="$cnt cn$v:${n[$v]}"
	done
	log "  primaries per controller node:$cnt"
	echo "$best"
}

# --- step 0: setup's pool, the first of the case's ---------------------------
many_snapshot() {
	stage 00 "setup's pool $SP, the first of $MANY_POOL_CNT: a settled primary, both cntlrs listed"
	local ci hosts=${#HOST[@]}

	assert_eq "$CNTLR_CNT" 2 \
		"this case is written for a cntlr_cnt of 2 (one standby to elect)"
	assert_eq "$SLICE_CNT" 1 "this case builds one-slice pools"
	cases_c_lane_up
	ctl_ok cluster get --name "$CLUSTER"
	ci=$(jq_of "$CTL_OUT" '.cluster_conf.health_check_conf.cntlr_interval')
	assert_eq "$ci" "$DEFAULT_HC_INTERVAL" \
		"the cluster's cntlr_interval: created without one, it stores common.DefaultHealthCheckInterval"
	sp_refresh
	sp_read_roles
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the primary cntlr $PRIMARY_CNTLR_ID of $SP to be settled" \
		cntlr_field_is "$PRIMARY_CNTLR_ID" settling false
	wait_all_listed "$WAIT_PROVISION" \
		"both cntlrs of $SP to be in its discovery records"
	MANY_NAME=("$SP")
	MANY_SPID=("$SP_ID")
	MANY_SS=("$SS0")
	MANY_SSID=("$SS0_ID")
	MANY_NSIDX=(2)
	MANY_NSID=("")
	MANY_UUID=("$MANY_UUID_BASE$(printf '%04x' 0)")
	MANY_H1_BDEV=()
	MANY_H1_DLY=()
	MANY_H1_LOAD=()
	MANY_H1_JNL=()
	MANY_GEN=0
	MANY_H1_WF_BASE=()
	MANY_DN_SIDES=()
	MANY_ROWS=()
	MANY_WIN=()
	MANY_DIR=$(ls_dir host0)/many
	# The sampler outlasts every wait of a cut: the failovers, each host's
	# paths on the new primaries, its writes while cut off, the return's
	# listing, each host's paths again and its writes after the return.
	MANY_SAMPLER_SECS=$((hosts * WAIT_SHORT + MANY_H1_KATO + WAIT_REACT + 2 * MANY_POOL_CNT + hosts * (WAIT_BUILD + WAIT_HOST) + WAIT_BUILD + hosts * (WAIT_BUILD + WAIT_HOST) + MANY_TIMER_SLACK))
	log "  $MANY_POOL_CNT pools: $SP and $((MANY_POOL_CNT - 1)) more, each" \
		"one slice, $LEGS leg(s) a group, $CNTLR_CNT cntlrs, the $THR_SET set"
}

# --- step 1: the other pools, and every pool's thin device and namespace -----
#
# Every pool is created before any is waited for, so their builds overlap as
# a cluster's volumes made in a burst do. Setup's pool keeps its subsystem and
# its namespace 1; its writer's namespace is its index 2. Every other pool has
# a subsystem of its own with both hosts allowed and the writer's namespace
# as its index 1.
many_create() {
	stage 01 "sp create of $((MANY_POOL_CNT - 1)) more pools, then a thin device and a namespace on each"
	local i id
	# The failovers before the burst, which stage 02 compares with its own
	# count: none may come while the pools build.
	MANY_FO_BEFORE=$(worker_failover_cnt)
	MANY_T_CREATE=$SECONDS
	MANY_T_CREATE_EPOCH=$(ls_now)
	for ((i = 1; i < MANY_POOL_CNT; i++)); do
		MANY_NAME[i]="mp$i"
		MANY_SS[i]="$NQN_IT:mss$i"
		MANY_NSIDX[i]=1
		MANY_UUID[i]="$MANY_UUID_BASE$(printf '%04x' "$i")"
		# $THR unquoted: it splits into its flags.
		# shellcheck disable=SC2086
		many_in "$i" ctl_timeout 180 ctl_ok sp create \
			--cntlr-cnt "$CNTLR_CNT" --slice-cnt 1 \
			--init-ext-cnt "$INIT_EXT_CNT" --slots "$SLOTS" \
			--legs "$LEGS" $THR
		id=$(jq_of "$CTL_OUT" '.sp_id')
		case "$id" in
		'' | *[!0-9]*) die "sp create of ${MANY_NAME[$i]} returned sp_id '$id'" ;;
		esac
		MANY_SPID[i]=$id
	done
	for i in "${!MANY_NAME[@]}"; do
		many_in "$i" ctl_ok td create --name "$MANY_TD" --size "$MANY_TD_SIZE"
		if [ "$i" -gt 0 ]; then
			many_in "$i" ctl_ok ss create --nqn "${MANY_SS[$i]}"
			id=$(jq_of "$CTL_OUT" '.ss_id')
			case "$id" in
			'' | *[!0-9]*) die "ss create of ${MANY_SS[$i]} returned ss_id '$id'" ;;
			esac
			MANY_SSID[i]=$id
			many_in "$i" ctl_ok ss set-hosts --nqn "${MANY_SS[$i]}" \
				--hosts "${HOST_NQN[0]},${HOST_NQN[1]}"
		fi
		many_in "$i" ctl_ok ns create --nqn "${MANY_SS[$i]}" \
			--idx "${MANY_NSIDX[$i]}" --td "$MANY_TD" --uuid "${MANY_UUID[$i]}" \
			--nguid "${MANY_UUID[$i]//-/}"
		id=$(jq_of "$CTL_OUT" '.ns_id')
		case "$id" in
		'' | *[!0-9]*) die "ns create on ${MANY_SS[$i]} returned ns_id '$id'" ;;
		esac
		MANY_NSID[i]=$id
	done
	log "  $MANY_POOL_CNT pools, thin devices and namespaces created in" \
		"$((SECONDS - MANY_T_CREATE))s"
}

# --- step 2: every pool built and exported, both cntlrs listed ---------------
#
# Pool by pool, as the setup of one pool waits: every side provisioned, the
# thin device created, the primary settled, both cntlrs listed and the
# namespace exported by both. The pools build at once, so each wait after
# the slowest one passes at its first poll; the time is the case's build
# time for its pools.
many_wait_built() {
	stage 02 "wait: every one of the $MANY_POOL_CNT pools built, its primary settled, both cntlrs listed and its namespace exported by both"
	local i a
	for i in "${!MANY_NAME[@]}"; do
		SIDES_LEFT=-1
		many_in "$i" wait_until "$WAIT_BUILD" \
			"every side of ${MANY_NAME[$i]} to be provisioned" \
			sp_sides_provisioned
		many_in "$i" wait_until "$WAIT_BUILD" \
			"$MANY_TD of ${MANY_NAME[$i]} to report created" \
			td_created "$MANY_TD"
		many_read_roles "$i"
		CNTLR_FIELD_LAST=""
		many_in "$i" wait_until "$WAIT_BUILD" \
			"the primary cntlr ${MANY_PRIM[$i]} of ${MANY_NAME[$i]} to be settled" \
			cntlr_field_is "${MANY_PRIM[$i]}" settling false
		many_in "$i" wait_all_listed "$WAIT_PROVISION" \
			"both cntlrs of ${MANY_NAME[$i]} to be in its discovery records"
		many_in "$i" wait_ns_exported_all "${MANY_SS[$i]}" "${MANY_SSID[$i]}" \
			"${MANY_NSID[$i]}"
		many_read_roles "$i"
		# The disk nodes this pool's sides are on, for the log.
		for a in $(jq_of "$SP_JSON" "[$SP_SIDE_PATH | .addr_port] | .[]"); do
			MANY_DN_SIDES[$a]=$((${MANY_DN_SIDES[$a]:-0} + 1))
		done
	done
	MANY_T_BUILT=$SECONDS
	log "  every pool built and exported $((MANY_T_BUILT - MANY_T_CREATE))s" \
		"after the first create"
	log "  the most sides on one disk node: $(printf '%s\n' "${MANY_DN_SIDES[@]}" |
		sort -n | tail -n 1), on ${#MANY_DN_SIDES[@]} disk nodes"
	for a in "${!CN[@]}"; do
		log "  cn$a holds $(for i in "${!MANY_NAME[@]}"; do
			[ "${MANY_PRIM_CN[$i]}" != "$a" ] || echo p
			[ "${MANY_STBY_CN[$i]}" != "$a" ] || echo s
		done | sort | uniq -c | awk '{ printf "%s %s ", $1, ($2 == "p") ? "primaries" : "standbys" }')"
	done
	local fo
	fo=$(worker_failover_cnt)
	log "  failovers while the pools built: $((fo - MANY_FO_BEFORE))"
	many_round_report "while the pools built" "$MANY_T_CREATE_EPOCH"
	# No pool fails over while the pools build: a SyncupCn that only adds
	# cntlrs holds no read of a built cntlr off, so the rounds of the pools
	# built already answer from fresh observations.
	assert_eq "$fo" "$MANY_FO_BEFORE" \
		"no pool failed over while the pools built (the worker's failover count)"
	many_back_to_setup
}

# many_worker_recs prints the worker's records holding one of the fixed
# strings <str…>, as they are.
many_worker_recs() { # <str…>
	# shellcheck disable=SC2016 # the lane's own script
	lane_root_script 'f=$1
shift
args=()
for s in "$@"; do args+=(-e "$s"); done
grep -ahF "${args[@]}" "$f" || [ $? -eq 1 ]' "$(worker_log)" "$@"
}

# many_round_report logs what the worker's check rounds showed from <epoch>
# on: integtest/round_counts.sh over the worker's round records, and each
# reaction record with its pool and cntlrs. It judges nothing; the case
# reads it where a reaction came without a fault.
many_round_report() { # <what> <epoch>
	local tmp out
	tmp=$(mktemp) || die "mktemp on the driver failed"
	if ! many_worker_recs '"msg":"check round failed"' \
		'"msg":"check stream open failed"' '"msg":"check stream send failed"' \
		'"msg":"health changed"' '"msg":"late observation"' |
		"$JQ" -R -c "$MANY_EPOCH_JQ"' fromjson? // empty
			| select((.time | epoch) >= '"$2"')' >"$tmp"; then
		rm -f "$tmp"
		die "reading the worker's round records failed"
	fi
	log "  the worker's check rounds $1 (integtest/round_counts.sh):"
	bash "$REPO_ROOT/integtest/round_counts.sh" "$tmp" 2>&1 |
		grep -v '^  /' | sed 's/^/    /' >&2 || true
	rm -f "$tmp"
	out=$(many_worker_recs '"msg":"reaction applied"') ||
		die "reading the worker's reaction records failed"
	printf '%s\n' "$out" | "$JQ" -R -r "$MANY_EPOCH_JQ"' fromjson? // empty
		| (.time | epoch) as $t | select($t >= '"$2"')
		| "    \(.kind) of sp \(.sp_id) at +\($t - '"$2"' | floor)s: cntlr \(.old_cntlr_id // "-") to \(.new_cntlr_id // "-")"' >&2
}

# many_paths reads every path of both hosts to the case's subsystems into
# MANY_PATHS (the helper's P lines).
many_paths() {
	MANY_PATHS=$(cases_c paths "${HOST_NQN[0]}" "$NQN_IT" "$(h1_sock)")
}

# many_paths_ok is the predicate of every wait on the hosts' paths: on host
# <h>, by one read of the paths, every pool's namespace is optimized
# through its primary's address and inaccessible through its standby's, on
# live controllers. The pools out of step are logged when they change.
many_paths_ok() { # <h>
	local bad
	many_paths 2>/dev/null || return 1
	bad=$(many_paths_judge "$1" "$MANY_PATHS")
	if [ "$bad" != "$MANY_PATHS_LAST" ]; then
		MANY_PATHS_LAST=$bad
		[ -z "$bad" ] || log "  host$1 not yet: $bad"
	fi
	[ -z "$bad" ]
}

# many_paths_judge prints each pool whose paths many_paths_ok wants and the
# P lines <paths> do not show for host <h>, with what they show.
many_paths_judge() { # <h> <paths>
	local i want=""
	for i in "${!MANY_NAME[@]}"; do
		want="$want${MANY_SS[$i]} ${MANY_UUID[$i]} ${MANY_PRIM_ADDR[$i]} optimized $i"$'\n'
		want="$want${MANY_SS[$i]} ${MANY_UUID[$i]} ${MANY_STBY_ADDR[$i]} inaccessible $i"$'\n'
	done
	printf '%s\n' "$2" | awk -v h="$1" -v want="$want" '
		BEGIN {
			n = split(want, w, "\n")
			for (j = 1; j <= n; j++) if (w[j] != "") need[w[j]] = 1
		}
		$1 == "P" && $2 == h { seen[$3 " " $4 " " $5] = $7 " " $8 }
		END {
			for (k in need) {
				split(k, f, " ")
				key = f[1] " " f[2] " " f[3]
				got = (key in seen) ? seen[key] : "none"
				if (got != f[4] " live") printf "pool %s via %s: %s; ", f[5], f[3], got
			}
		}'
}

# many_moved_ana is the predicate of the wait on a cut's new primaries: on
# host <h>, every pool of <i…> is optimized through the primary
# many_read_roles last read.
many_moved_ana() { # <h> <i…>
	local h=$1 bad i want=""
	shift
	many_paths 2>/dev/null || return 1
	for i in "$@"; do
		want="$want${MANY_SS[$i]} ${MANY_UUID[$i]} ${MANY_PRIM_ADDR[$i]} $i"$'\n'
	done
	bad=$(printf '%s\n' "$MANY_PATHS" | awk -v h="$h" -v want="$want" '
		BEGIN { n = split(want, w, "\n"); for (j = 1; j <= n; j++) if (w[j] != "") need[w[j]] = 1 }
		$1 == "P" && $2 == h { seen[$3 " " $4 " " $5] = $7 }
		END {
			for (k in need) {
				split(k, f, " "); key = f[1] " " f[2] " " f[3]
				if (seen[key] != "optimized") printf "pool %s: %s; ", f[4], (key in seen) ? seen[key] : "none"
			}
		}')
	if [ "$bad" != "$MANY_PATHS_LAST" ]; then
		MANY_PATHS_LAST=$bad
		[ -z "$bad" ] || log "  host$h not yet: $bad"
	fi
	[ -z "$bad" ]
}

# many_disc_cnt is the polling predicate of step 3's discovery wait: host0's
# discovery log through the cdc holds a subsystem record for every listed
# cntlr of the case's pools, two per pool, and DISC_LAST holds what it held.
many_disc_cnt() { # <h>
	local json n
	json=$(host_disc "$1")
	[ -n "$json" ] || return 1
	DISC_LAST=$(disc_records "$json") || return 1
	n=$(printf '%s\n' "$DISC_LAST" | grep -c "^$NQN_IT:" || true)
	[ "$n" = "$((2 * MANY_POOL_CNT))" ]
}

# many_host_cost prints what the lane's kernel host holds now: its available
# memory and its TCP connections, the cost of its controllers (the lane's
# whole count: the lane is one machine).
many_host_cost() {
	# shellcheck disable=SC2016 # the lane's own script
	lane_root_script 'awk '"'"'/^MemAvailable/ { printf "mem_avail_kib=%s ", $2 }'"'"' /proc/meminfo
printf "tcp_estab=%s\n" "$(ss -t -a -n | grep -c ESTAB)"' | tr '\n' ' '
}

# many_devs_are is the predicate of the waits on host0's device links: every
# namespace of the case is <present|absent>, by one read.
many_devs_are() { # <present|absent>
	local out
	out=$(cases_c devs "$1" "${MANY_UUID[@]}") || return 1
	[ -z "$out" ]
}

# --- step 3: both hosts reach every pool's subsystem through the cdc ---------
#
# host0 connects through the cdc (connect-all), and waits for both paths of
# every pool. host1 reaches each pool's subsystem through its discovery
# service at the cdc, or, with none, by hand through each cntlr's listener
# (h1_attach_pool), setup's subsystem through the connection setup made (by
# hand too when setup made none); then a delay bdev over each namespace's
# bdev sets its writer's rate.
many_connect() {
	stage 03 "both hosts reach every pool's subsystem through its two cntlrs: $((2 * MANY_POOL_CNT)) paths each"
	local i before after us=$((1000000 / MANY_IOPS)) disc
	before=$(many_host_cost)
	DISC_LAST=""
	wait_until "$WAIT_HOST" \
		"the cdc to serve host0 a record for both cntlrs of every one of the $MANY_POOL_CNT pools" \
		many_disc_cnt 0
	host_connect_all 0 "${MANY_SS[$((MANY_POOL_CNT - 1))]}"
	disc=$(h1_disc_name)
	if [ -n "$disc" ]; then
		log "  host1: its discovery service $disc at the cdc attaches every pool's subsystem"
	else
		log "  host1: no discovery service at the cdc; each pool's subsystem attached by hand"
		if ! h1_has_ctrlr_of "${MANY_SS[0]}"; then
			many_in 0 h1_attach_pool mh0 "${MANY_SS[0]}"
		fi
		for ((i = 1; i < MANY_POOL_CNT; i++)); do
			many_in "$i" h1_attach_pool "mh$i" "${MANY_SS[$i]}"
		done
		many_back_to_setup
	fi
	MANY_PATHS_LAST=""
	wait_until "$WAIT_PROVISION" \
		"host0 to see every pool's namespace optimized through its primary and inaccessible through its standby, on live controllers" \
		many_paths_ok 0
	MANY_PATHS_LAST=""
	wait_until "$WAIT_PROVISION" \
		"host1 to see every pool's namespace optimized through its primary and inaccessible through its standby, on live controllers" \
		many_paths_ok 1
	after=$(many_host_cost)
	log "  the lane before the connect: $before"
	log "  the lane with $((4 * MANY_POOL_CNT)) more paths: $after"
	wait_until "$WAIT_HOST" \
		"host0 to hold the device link of every one of the $MANY_POOL_CNT namespaces" \
		many_devs_are present
	wait_until "$WAIT_HOST" "host1 to hold a bdev of every one of the $MANY_POOL_CNT namespaces" \
		h1_has_bdevs "${MANY_UUID[@]}"
	for i in "${!MANY_NAME[@]}"; do
		MANY_H1_BDEV[i]=${H1_BDEV[${MANY_UUID[$i]}]}
		MANY_H1_DLY[i]="mdly$i"
		MANY_H1_LOAD[i]="mw$i"
		MANY_H1_JNL[i]="$(ls_dir host1)/many-$i.jnl"
		h1_delay_create "${MANY_H1_DLY[$i]}" "${MANY_H1_BDEV[$i]}" "$us"
	done
	log "  host1: a delay bdev of ${us} us over each namespace's bdev:" \
		"$(for i in "${!MANY_NAME[@]}"; do printf '%s ' "${MANY_H1_DLY[$i]}/${MANY_H1_BDEV[$i]}"; done)"
}

# --- step 4: the writers -----------------------------------------------------
many_writers() {
	stage 04 "a writer on each host: one job per pool, $MANY_IOPS synced 4 KiB write a second each"
	many_writers_start 0 "$MANY_RANGE" "$MANY_IOPS"
	many_wios_mark
	wait_until "$WAIT_HOST" "every writer job on both hosts to complete three writes" \
		many_jobs_wrote 3
}

# many_writers_start <gen> <range> <iops> starts generation <gen> of the
# writers: host0's fio, one job per pool from offset 0 (seed gen + 1), and
# host1's loads, one per pool in its range after host0's (seed base gen x
# 10^9, appending to the journal after the first generation).
many_writers_start() { # <gen> <range> <iops>
	local gen=$1 range=$2 iops=$3 out i app=""
	MANY_GEN=$gen
	out=$(cases_c fio_job "$MANY_DIR" "$iops" "$range" 0 "$((gen + 1))" "${MANY_UUID[@]}") ||
		die "host0: the writers' job file was not written (its error is above)"
	printf '%s\n' "$out" | tail -n 1 >&2
	assert_eq "$(printf '%s\n' "$out" | grep -c '^job=' || true)" "${#MANY_NAME[@]}" \
		"host0: one writer job per pool"
	ls_start host0 mfio -- fio "$MANY_DIR/write.fio" --output-format=json \
		--output="$MANY_DIR/write.json" >/dev/null ||
		die "host0: fio did not start"
	sleep 1
	ls_alive host0 mfio || die "host0: fio exited at once: $(lane_sudo tail -n 20 "$(ls_log host0 mfio)")"
	[ "$gen" -eq 0 ] || app=append
	for i in "${!MANY_NAME[@]}"; do
		h1_load_start "${MANY_H1_LOAD[$i]}" "${MANY_H1_DLY[$i]}" "$((range / 4096))" \
			"$((range / 4096))" "$((gen * 1000000000))" "${MANY_H1_JNL[$i]}" $app
	done
	log "  generation $gen: host0's fio and host1's ${#MANY_NAME[@]} loads run"
}

# many_wios_mark reads the writes each job of both hosts has completed, the
# mark many_jobs_wrote counts from.
declare -A MANY_WIOS=()
many_wios_mark() {
	local out w rest n v
	out=$(cases_c fio_jobs "$MANY_DIR" "$(ls_dir host0)" mfio) || die "host0: reading the writers failed"
	while read -r w rest; do
		case "$w" in job=*) ;; *) continue ;; esac
		rest=${rest%% *}
		MANY_WIOS[0:${w#job=}]=${rest#wios=}
	done < <(printf '%s\n' "$out")
	while read -r n v; do
		MANY_WIOS[1:$n]=$v
	done < <(h1_loads_field writes "${MANY_H1_LOAD[@]}")
}

# many_jobs_wrote is the predicate of a wait on the writers: on both hosts
# the writers run, and every job has completed at least <n> writes since
# many_wios_mark.
many_jobs_wrote() { # <n>
	local out w rest bad=0 jobs=0 n v
	out=$(cases_c fio_jobs "$MANY_DIR" "$(ls_dir host0)" mfio) || return 1
	if [ "$(printf '%s\n' "$out" | grep -cx 'running=yes' || true)" != 1 ]; then
		printf '%s\n' "$out" >&2
		die "host0: the writers stopped"
	fi
	while read -r w rest; do
		case "$w" in job=*) ;; *) continue ;; esac
		rest=${rest%% *}
		jobs=$((jobs + 1))
		[ "${rest#wios=}" -ge $((${MANY_WIOS[0:${w#job=}]:-0} + $1)) ] ||
			bad=$((bad + 1))
	done < <(printf '%s\n' "$out")
	out=$(h1_loads "${MANY_H1_LOAD[@]}") || return 1
	if ! printf '%s\n' "$out" | awk '$NF == "gone" { bad = 1 }
		{ for (i = 1; i <= NF; i++) if ($i ~ /^state=/ && $i != "state=running") bad = 1 }
		END { exit bad }'; then
		printf '%s\n' "$out" >&2
		die "host1: a load stopped"
	fi
	while read -r n v; do
		jobs=$((jobs + 1))
		[ "$v" -ge $((${MANY_WIOS[1:$n]:-0} + $1)) ] || bad=$((bad + 1))
	done < <(printf '%s\n' "$out" | awk '{ n = ""; v = 0
		for (i = 1; i <= NF; i++) { split($i, kv, "="); if (kv[1] == "load") n = kv[2]; if (kv[1] == "writes") v = kv[2] }
		print n, v }')
	[ "$jobs" = "$((2 * ${#MANY_NAME[@]}))" ] && [ "$bad" = 0 ]
}

# many_h1_wfail prints the failed writes of host1's loads now, `<i> <n>`
# per pool (dnvtest's count, which no generation resets: the loads of each
# generation start from zero, so MANY_H1_WF_BASE carries the earlier ones).
many_h1_wfail() {
	local n v i
	while read -r n v; do
		i=${n#mw}
		[ "$v" != gone ] || v=0
		echo "$i $((${MANY_H1_WF_BASE[$i]:-0} + v))"
	done < <(h1_loads_field wfail "${MANY_H1_LOAD[@]}")
}

MANY_MOVED=()
MANY_LISTED=()

# many_moved is the predicate of a cut's failover wait: every pool of <i…>
# holds a primary other than the one many_read_roles read before the cut.
# It reads each pool still to move once a poll.
many_moved() { # <i…>
	local i p left=""
	for i in "$@"; do
		[ -z "${MANY_MOVED[$i]:-}" ] || continue
		many_in "$i" ctl_try sp get || {
			left="$left $i"
			continue
		}
		p=$(jq_of "$CTL_OUT" '[.sp_conf.cntlr_id_list, .cntlr_list] | transpose
			| map(select(.[1].primary)) | .[0][0] // ""')
		if [ -n "$p" ] && [ "$p" != "${MANY_PRIM[$i]}" ]; then
			MANY_MOVED[i]=$SECONDS
		else
			left="$left $i"
		fi
	done
	[ -z "$left" ]
}

# many_listed is the predicate of the wait for a cut's end: every enabled
# cntlr of every pool is in its discovery records, the primary by [D18] and
# each other with no err_epoch left (architecture.md [D18]; sp_all_listed).
many_listed() {
	local i
	for i in "${!MANY_NAME[@]}"; do
		[ -z "${MANY_LISTED[$i]:-}" ] || continue
		many_in "$i" sp_all_listed || return 1
		MANY_LISTED[i]=1
	done
	return 0
}

# many_records prints the worker's failover and fence records since <epoch>,
# one `F|D <sp_id> <epoch>` line each: `reaction applied` of a failover, and
# `sp demotion unsynced`, the fence of the old primary's sides when its
# demotion hold runs to its timer (dnv-worker.md RW22).
many_records() { # <epoch>
	local lines
	lines=$(many_worker_recs '"msg":"reaction applied"' '"msg":"sp demotion unsynced"') ||
		die "cannot read the failover records in the worker's log"
	[ -n "$lines" ] || return 0
	printf '%s\n' "$lines" | "$JQ" -R -r "$MANY_EPOCH_JQ"'
		fromjson? // empty
		| select((.msg == "reaction applied" and .kind == "failover")
		         or .msg == "sp demotion unsynced")
		| (.time | epoch) as $t | select($t >= '"$1"')
		| "\(if .msg == "sp demotion unsynced" then "D" else "F" end) \(.sp_id) \($t)"'
}

# many_ana_times prints, per pool of <i…>, `<i> <epoch>`: the first sample of
# the sampler file <tag> at or after <epoch> that shows host <h>'s path of
# the pool's namespace to the primary many_read_roles last read optimized,
# or `<i> none`.
many_ana_times() { # <h> <tag> <epoch> <i…>
	local h=$1 tag=$2 t0=$3 i want=""
	shift 3
	for i in "$@"; do
		want="$want${MANY_SS[$i]} ${MANY_UUID[$i]} ${MANY_PRIM_ADDR[$i]} $i"$'\n'
	done
	lane_sudo cat "$MANY_DIR/ana-$tag.log" | awk -v h="$h" -v want="$want" -v t0="$t0" '
		BEGIN {
			n = split(want, w, "\n")
			for (j = 1; j <= n; j++) if (w[j] != "") { split(w[j], f, " "); key[f[1] " " f[2] " " f[3]] = f[4]; pools[f[4]] = 1 }
		}
		$1 == "T" { t = $2; next }
		$1 == "P" && $2 == h && t + 0 >= t0 + 0 {
			k = $3 " " $4 " " $5
			if ((k in key) && $7 == "optimized" && $8 == "live" && !(key[k] in done)) done[key[k]] = t
		}
		END { for (q in pools) print q, ((q in done) ? done[q] : "none") }'
}

# many_sampled is the predicate of the wait for a sampler's first sample:
# the sampler file <tag> holds one.
many_sampled() { # <tag>
	local n
	n=$(lane_sudo grep -c '^T ' "$MANY_DIR/ana-$1.log" 2>/dev/null) || return 1
	[ "${n:-0}" -ge 1 ]
}

# many_pstate prints the state letter of controller node <v>'s agent.
many_pstate() { # <v>
	cases_c pstate "$(ls_dir "$(many_cn_role "$1")")" agent | sed -n 's/^state=//p'
}

# many_h1_reset <v> <state> resets host1's connections to controller node
# <v>'s host-facing listener that are in <state> (established: those of the
# cut node, which host1 would wait on for ever; syn-sent: its connects still
# backing off once the drops end).
many_h1_reset() { # <v> <state>
	local out
	out=$(cases_c reset_conns "$(ls_dir host1)" tgt "${CN_IP[$1]}" "$CN_TRSVCID" "$2") ||
		die "host1: resetting its $2 connections to cn$1 failed"
	log "  host1: its $2 connections to cn$1's listener reset (ss -K): ${out#reset=}"
}

# many_cut runs one cut of the controller node that holds the most
# primaries, <how> `net` (every packet to and from its address dropped) or
# `stop` (its cn agent stopped), from the sampler's start to the node's
# return as a standby, and appends one row per pool to MANY_ROWS. While the
# node is cut off, every pool whose primary it holds must fail over, and
# both hosts must see each such pool's namespace optimized through its new
# primary; after a packet cut every writer job must also have written again
# by then, through the new primary, while after an agent stop a host may
# still send its writes down the old primary's path, whose node serves on
# until its fence and lease end. Once the node is back, every pool must list
# both cntlrs again, both hosts must see every pool optimized through its
# primary and inaccessible through its standby, and every job must have
# written again after the return.
MANY_WIN=()
declare -A MANY_WF=()
many_cut() { # <n> <net|stop> <label>
	local n=$1 how=$2 label=$3 i v out t_cut t_back t_end tag="cut$1" role st
	local -a moved=()
	for i in "${!MANY_NAME[@]}"; do many_read_roles "$i"; done
	v=$(many_most_primaries)
	role=$(many_cn_role "$v")
	for i in "${!MANY_NAME[@]}"; do
		[ "${MANY_PRIM_CN[$i]}" != "$v" ] || moved+=("$i")
	done
	assert_ge "${#moved[@]}" 1 "cut $n: cn$v holds a primary to fail over"
	log "  cut $n ($label) on cn$v, which holds ${#moved[@]} of the" \
		"$MANY_POOL_CNT primaries"
	lane_sudo rm -f "$MANY_DIR/ana-$tag.log" "$MANY_DIR/ana-$tag.log.stop" ||
		die "host0: clearing the sampler's file failed"
	ls_start host0 "msamp$n" -- bash "$CASES_C_HELPER" sampler "$MANY_DIR/ana-$tag.log" \
		"$MANY_SAMPLER_SECS" "${HOST_NQN[0]}" "$NQN_IT" "$(h1_sock)" >/dev/null ||
		die "the path sampler did not start"
	wait_until "$WAIT_SHORT" "the path sampler to take its first sample" many_sampled "$tag"
	while read -r i st; do MANY_WF[$n:c:$i]=$st; done < <(many_h1_wfail)
	case "$how" in
	net)
		ls_nft_cut_node "many$n" "${CN_IP[$v]}" || die "cn$v: the cut did not go in"
		t_cut=$(ls_now)
		;;
	stop)
		ls_signal "$role" agent STOP || die "cn$v: stopping its agent failed"
		t_cut=$(ls_now)
		assert_eq "$(many_pstate "$v")" T \
			"cn$v's agent is stopped (SIGSTOP read back as state T)"
		;;
	esac
	case "$t_cut" in
	'' | *[!0-9.]*) die "cn$v: the cut's time reads '$t_cut'" ;;
	esac
	MANY_T0=$SECONDS
	if [ "$how" = net ]; then
		sleep "$MANY_H1_KATO"
		many_h1_reset "$v" established
	fi
	MANY_MOVED=()
	wait_until "$((WAIT_REACT + 2 * MANY_POOL_CNT))" \
		"the ${#moved[@]} pools whose primary is on cn$v to fail over" \
		many_moved "${moved[@]}"
	log "  cut $n: every primary of cn$v moved, $((SECONDS - MANY_T0))s by the driver's polls"
	for i in "${moved[@]}"; do many_read_roles "$i"; done
	for i in 0 1; do
		MANY_PATHS_LAST=""
		wait_until "$WAIT_BUILD" \
			"host$i to see every moved pool's namespace optimized through its new primary" \
			many_moved_ana "$i" "${moved[@]}"
	done
	log "  cut $n: every moved pool optimized on both hosts, $((SECONDS - MANY_T0))s by the driver's polls"
	if [ "$how" = net ]; then
		many_wios_mark
		wait_until "$WAIT_HOST" \
			"every writer job on both hosts to complete a write through the new primaries while cn$v is cut off" \
			many_jobs_wrote 1
	fi
	while read -r i st; do MANY_WF[$n:b:$i]=$st; done < <(many_h1_wfail)
	case "$how" in
	net)
		ls_nft_undo "many$n" || die "cn$v: the cut did not come off"
		t_back=$(ls_now)
		many_h1_reset "$v" syn-sent
		;;
	stop)
		ls_signal "$role" agent CONT || die "cn$v: continuing its agent failed"
		t_back=$(ls_now)
		assert_ne "$(many_pstate "$v")" T "cn$v's agent runs again (SIGCONT)"
		;;
	esac
	case "$t_back" in
	'' | *[!0-9.]*) die "cn$v: the return's time reads '$t_back'" ;;
	esac
	MANY_LISTED=()
	wait_until "$WAIT_BUILD" \
		"every pool to list both cntlrs again, cn$v's as standbys" \
		many_listed
	for i in "${!MANY_NAME[@]}"; do many_read_roles "$i"; done
	for i in 0 1; do
		MANY_PATHS_LAST=""
		wait_until "$WAIT_BUILD" \
			"host$i to see every pool optimized through its primary and inaccessible through its standby again" \
			many_paths_ok "$i"
	done
	many_wios_mark
	wait_until "$WAIT_HOST" \
		"every writer job on both hosts to complete a write after cn$v's return" \
		many_jobs_wrote 1
	log "  cut $n: cn$v back, a standby of every pool on it, and every job" \
		"writing, $((SECONDS - MANY_T0))s after the cut"
	t_end=$(ls_now)
	while read -r i st; do MANY_WF[$n:e:$i]=$st; done < <(many_h1_wfail)
	lane_sudo touch "$MANY_DIR/ana-$tag.log.stop" || die "stopping the path sampler failed"
	ls_stop host0 "msamp$n" TERM 10 || die "the path sampler did not stop"
	many_cut_rows "$n" "$how" "$v" "$t_cut" "$t_back" "$t_end" "${moved[@]}"
	log "  the lane's load after cut $n: $(lane_run cat /proc/loadavg)"
}

# many_cut_rows reads what cut <n> left in the records on the lane and
# appends one row per pool to MANY_ROWS: `cut=<n> how=<how> pool=<i>
# moved=0|1 fence=<s> failover=<s> fo=<failovers> ana0=<s> ana1=<s>`,
# every time in seconds after the cut and `-` where there is none: the
# worker's fence and first failover records of the pool, its failovers in the
# window, and each host's first sample of the pool optimized through its new
# primary; then host1's failed writes while the node was cut off and from its
# return to the window's end, `errs1=<n> rerrs1=<n>`, from its loads'
# counts at the cut, the return and the end. The window, from the cut to
# <t_end>, goes to MANY_WIN, and many_rows_finish adds host0's longest write
# and failed writes in it once its writers have stopped and written their
# logs.
many_cut_rows() { # <n> <how> <v> <t_cut> <t_back> <t_end> <moved i…>
	local n=$1 how=$2 v=$3 t_cut=$4 t_back=$5 t_end=$6 i h t recs row out
	local -A ana=() is_moved=()
	shift 6
	for i in "$@"; do is_moved[$i]=1; done
	recs=$(many_records "$t_cut") || die "reading the worker's records failed"
	for h in 0 1; do
		out=$(many_ana_times "$h" "cut$n" "$t_cut" "$@") ||
			die "reading the path sampler of cut $n failed"
		while read -r i t; do
			[ -n "$i" ] || continue
			ana[$h:$i]=$t
		done < <(printf '%s\n' "$out")
	done
	for i in "${!MANY_NAME[@]}"; do
		# The ids compare as strings: as numbers awk would round them to a
		# double's 53 bits, and two ids could compare equal.
		row=$(printf '%s\n' "$recs" | awk -v id="${MANY_SPID[$i]}" -v t0="$t_cut" '
			($2 "") == (id "") && $1 == "D" && d == "" { d = sprintf("%.1f", $3 - t0) }
			($2 "") == (id "") && $1 == "F" { if (f == "") f = sprintf("%.1f", $3 - t0); fo++ }
			END { printf "fence=%s failover=%s fo=%d", (d == "" ? "-" : d), (f == "" ? "-" : f), fo }')
		for h in 0 1; do
			if [ -n "${ana[$h:$i]:-}" ] && [ "${ana[$h:$i]}" != none ]; then
				row="$row ana$h=$(many_after "${ana[$h:$i]}" "$t_cut")"
			else
				row="$row ana$h=-"
			fi
		done
		row="$row errs1=$((${MANY_WF[$n:b:$i]:-0} - ${MANY_WF[$n:c:$i]:-0}))"
		row="$row rerrs1=$((${MANY_WF[$n:e:$i]:-0} - ${MANY_WF[$n:b:$i]:-0}))"
		MANY_ROWS+=("cut=$n how=$how pool=$i moved=${is_moved[$i]:-0} $row")
	done
	MANY_WIN[n]="$t_cut $t_back $t_end"
	log "  cut $n: cn$v cut at $t_cut, back $(many_after "$t_back" "$t_cut")s" \
		"later, the window $(many_after "$t_end" "$t_cut")s long;" \
		"$(ls_pause "cut $n of cn$v ($how), the window to every job writing after the return" "$t_cut" "$t_end")"
}

# many_rows_finish adds to every row of MANY_ROWS, from host0's stopped
# writers' latency logs, `lat0=<ms> errs0=<n> rerrs0=<n>`: the longest write
# host0 completed in the row's window, its failed writes sent while the node
# was cut off, and those sent from the node's return to the window's end. A
# failed write's send time is the completion before it plus one write
# interval per failed write from that completion to it, itself included. It
# sets MANY_ERRS_OUT to the failed writes of both hosts sent outside every
# window, which no fault explains: host1's are its loads' failed writes
# beyond those its rows counted. host1 keeps no write's latency (`lat1=-`).
MANY_ERRS_OUT=0
many_rows_finish() { # <host1's failed writes at the end, "<i> <n>" lines>
	local h1end=$1 n w i ms cnt out t0 tb t1 o p j sent row k part in1=0 tot1=0
	local -A lat=() errs=() rerrs=()
	MANY_ERRS_OUT=0
	for n in "${!MANY_WIN[@]}"; do
		read -r t0 tb t1 <<<"${MANY_WIN[$n]}"
		out=$(cases_c lat_max "$MANY_DIR" "$(many_ms "$t0")" "$(many_ms "$t1")") ||
			die "host0: reading the latency logs failed"
		while read -r i ms cnt; do
			[ -n "$i" ] || continue
			lat[$n:${i#lat=}]=$ms
		done < <(printf '%s\n' "$out")
	done
	out=$(cases_c fio_jobs "$MANY_DIR" "$(ls_dir host0)" mfio all) || die "host0: reading the writers failed"
	while read -r w o p j; do
		case "$w" in err=*) ;; *) continue ;; esac
		i=${w#err=}
		sent=$((p + ${j:-1} * 1000 / MANY_IOPS))
		k=""
		part=""
		for n in "${!MANY_WIN[@]}"; do
			read -r t0 tb t1 <<<"${MANY_WIN[$n]}"
			if [ "$sent" -ge "$(many_ms "$t0")" ] && [ "$sent" -le "$(many_ms "$t1")" ]; then
				k=$n
				part=cut
				[ "$sent" -lt "$(many_ms "$tb")" ] || part=return
			fi
		done
		case "$part" in
		cut) errs[$k:$i]=$((${errs[$k:$i]:-0} + 1)) ;;
		return) rerrs[$k:$i]=$((${rerrs[$k:$i]:-0} + 1)) ;;
		*)
			MANY_ERRS_OUT=$((MANY_ERRS_OUT + 1))
			log "!!! host0 job $i (pool ${MANY_NAME[$i]}): a write at $o failed outside both cuts, sent about ${sent} ms"
			;;
		esac
	done < <(printf '%s\n' "$out")
	for k in "${!MANY_ROWS[@]}"; do
		row=${MANY_ROWS[$k]}
		n=${row#cut=}
		n=${n%% *}
		i=${row#* pool=}
		i=${i%% *}
		row="$row lat0=${lat[$n:$i]:-0} errs0=${errs[$n:$i]:-0}"
		row="$row rerrs0=${rerrs[$n:$i]:-0} lat1=-"
		MANY_ROWS[k]=$row
		in1=$((in1 + $(printf '%s\n' "$row" | awk '{ for (f = 1; f <= NF; f++) { split($f, kv, "="); if (kv[1] == "errs1" || kv[1] == "rerrs1") s += kv[2] } } END { print s + 0 }')))
	done
	tot1=$(printf '%s\n' "$h1end" | awk '{ s += $2 } END { print s + 0 }')
	if [ "$tot1" -gt "$in1" ]; then
		log "!!! host1: $((tot1 - in1)) write(s) of its loads failed outside both cuts' windows"
		MANY_ERRS_OUT=$((MANY_ERRS_OUT + tot1 - in1))
	fi
}

# --- steps 5 and 6: the two cuts --------------------------------------------
many_net_cut() {
	stage 05 "cut 1: every packet to and from the controller node with the most primaries dropped"
	many_cut 1 net "packets dropped"
}

many_agent_stop() {
	stage 06 "cut 2: the cn agent of the controller node with the most primaries stopped"
	many_cut 2 stop "agent stopped"
}

# many_writers_stop stops both hosts' writers: host0's fio ends on SIGINT,
# after its write in flight, and writes its latency logs as it ends; host1's
# loads stop after their IO in flight, and must have seen no violation.
# MANY_H1_END gets host1's failed writes per pool, `<i> <n>` lines, the
# generations' counts summed.
MANY_H1_END=""
many_writers_stop() {
	local i out v
	ls_stop host0 mfio INT 60 || die "host0: the writers did not end on SIGINT (a write waits)"
	MANY_H1_END=""
	for i in "${!MANY_NAME[@]}"; do
		out=$(h1_load_stop "${MANY_H1_LOAD[$i]}")
		log "  host1 pool $i: $out"
		v=$(printf '%s\n' "$out" | sed -n 's/.* wfail=\([0-9]*\).*/\1/p')
		MANY_H1_WF_BASE[$i]=$((${MANY_H1_WF_BASE[$i]:-0} + ${v:-0}))
		MANY_H1_END="$MANY_H1_END$i ${MANY_H1_WF_BASE[$i]}"$'\n'
	done
}

# --- step 7: the writers stop, every acknowledged write reads back ----------
#
# The writers must end, and no write may have failed outside the two cuts'
# windows, each from its cut to the end of its wait after the node's return
# (many_rows_finish), where no fault was on. Each host's range is then read
# back: host0's of each job up to its last completed write, with fio's
# verify; host1's whole range, against its load's journal. A block whose
# write a host saw complete must read back; a block whose write failed may
# read what was there before or the write's own bytes, as a failed write can
# land (e2e_integtest.md, The cases, cutoff), and is counted.
many_verify() {
	stage 07 "the writers stop; every write a host saw complete reads back"
	many_writers_stop
	many_rows_finish "$MANY_H1_END"
	assert_eq "$MANY_ERRS_OUT" 0 \
		"failed writes sent outside both cuts' windows, where no fault was on"
	many_verify_writes "$((MANY_GEN + 1))" "$MANY_RANGE"
}

# many_verify_writes reads back what the stopped writers of generation
# <seed> - 1 wrote, host0's from offset 0 and host1's in its range after
# host0's, of <range> bytes each. host0's read-back holds only when fio's
# verify ran to its end, exit code 0 (under continue_on_error=verify a block
# that fails leaves it 0), and every job answered its `vread=` line with the
# job's whole range: an answer without them read nothing, and a lost write
# would pass unread. host0's verify runs as a process of host0, as a read
# of a namespace may wait, under a bound on the driver.
declare -A MANY_VSIZE=()
MANY_VERIFY_DONE=""
many_verify_done() {
	MANY_VERIFY_DONE=$(lane_sudo cat "$MANY_DIR/verify.out" 2>/dev/null) || return 1
	printf '%s\n' "$MANY_VERIFY_DONE" | grep -qx vdone
}
many_verify_writes() { # <seed> <range>
	local seed=$1 range=$2 out i size maxo bad vfail w a b c d vrc spec_i
	local -a spec=()
	local -A errset=() vread=()
	out=$(cases_c fio_jobs "$MANY_DIR" "$(ls_dir host0)" mfio all) || die "host0: reading the writers failed"
	while read -r w a b c d; do
		case "$w" in
		job=*)
			i=${w#job=}
			maxo=$(printf '%s\n' "$a $b $c $d" | sed -n 's/.*max_off=\(-*[0-9]*\).*/\1/p')
			assert_ge "$maxo" 0 "host0 job $i: it wrote a block"
			size=$((maxo + 4096))
			spec+=("$i:$size")
			MANY_VSIZE[$i]=$size
			;;
		err=*)
			errset[${w#err=}:$a]=1
			;;
		esac
	done < <(printf '%s\n' "$out")
	lane_sudo rm -f "$MANY_DIR/verify.out" || die "host0: clearing the verify's answer failed"
	ls_start host0 mverify -- bash "$CASES_C_HELPER" fio_verify "$MANY_DIR" 0 "$seed" "${spec[@]}" \
		>/dev/null || die "host0: the writers' verify did not start"
	wait_until "$((WAIT_HOST + ${#MANY_NAME[@]} * 2))" "host0's verify of its writers' ranges to end" \
		many_verify_done
	out=$MANY_VERIFY_DONE
	bad=0
	vrc=""
	while read -r w a b; do
		case "$w" in
		vrc=*)
			vrc=${w#vrc=}
			;;
		vread=*)
			assert_eq "$a" "${MANY_VSIZE[${w#vread=}]}" \
				"host0 job ${w#vread=}: the verify read the job's whole range"
			vread[${w#vread=}]=$((${vread[${w#vread=}]:-0} + 1))
			;;
		vfail=*)
			if [ -z "${errset[${w#vfail=}:$a]:-}" ]; then
				log "!!! host0 job ${w#vfail=} (pool ${MANY_NAME[${w#vfail=}]}): the block at $a fails fio's verify, and its write was not one fio saw fail"
				bad=$((bad + 1))
			fi
			;;
		esac
	done < <(printf '%s\n' "$out")
	assert_eq "$vrc" 0 "host0: fio's verify ran to its end (its exit code)"
	for spec_i in "${spec[@]}"; do
		i=${spec_i%%:*}
		assert_eq "${vread[$i]:-0}" 1 \
			"host0 job $i (pool ${MANY_NAME[$i]}): the verify's answers that it read the job's range"
	done
	vfail=$(printf '%s\n' "$out" | grep -c '^vfail=' || true)
	log "  host0: $vfail block(s) of failed writes read other than their write; ${#errset[@]} failed write(s)"
	assert_eq "$bad" 0 \
		"host0: blocks whose write fio saw complete that fail its verify (a lost acknowledged write)"
	for i in "${!MANY_NAME[@]}"; do
		h1_verify "${MANY_H1_DLY[$i]}" "$((range / 4096))" "$((range / 4096))" \
			"${MANY_H1_JNL[$i]}" "pool ${MANY_NAME[$i]}'s range"
	done
}

# --- step 8: the verdict -----------------------------------------------------
many_verdict() {
	stage 08 "what the two cuts did to each pool"
	local row bad
	log "  per pool, seconds after the cut: fence (the worker's fan-out when the"
	log "  demotion hold ran to its timer), failover (its record), ana<h> (host"
	log "  <h>'s first sample optimized on the new primary); fo, the failovers"
	log "  in the window; lat0, host0's longest write in the window in ms;"
	log "  errs<h>, host <h>'s failed writes sent while the node was cut off,"
	log "  rerrs<h> those sent from the node's return"
	for row in "${MANY_ROWS[@]}"; do
		log "  $row"
	done
	many_summary 1
	many_summary 2
	bad=$(many_judge 1 "$MANY_ANA_BOUND")
	[ -z "$bad" ] ||
		die "cut 1, every packet of a controller node dropped, wants one" \
			"failover of each pool whose primary the node held and none of" \
			"any other, no failed write while the node is cut off and each" \
			"moved pool optimized on both hosts within ${MANY_ANA_BOUND}s" \
			"(e2e_integtest.md, Known limits): $bad"
	log "  cut 1: one failover of each moved pool, none of the others, no" \
		"failed write while the node was cut off, each moved pool optimized" \
		"within ${MANY_ANA_BOUND}s; at its return" \
		"$(printf '%s\n' "${MANY_ROWS[@]}" | awk '$1 == "cut=1" {
			for (i = 1; i <= NF; i++) { split($i, kv, "="); if (kv[1] ~ /^rerrs/) n += kv[2] } }
			END { print n + 0 }') write(s) failed, which the case counts" \
		"(e2e_integtest.md, Known limits)"
}

# many_judge prints each row of cut <n> that breaks what a packet cut
# promises: a failover of each pool whose primary the node held, exactly
# one, none of any other pool (dnv-worker.md AR5, AR10), no failed write
# while the node is cut off, the failover a pause (architecture.md,
# Failover), and each moved pool optimized on both hosts within <bound>
# seconds of the cut. The writes that fail at the node's return are a known
# limit (architecture.md, Known limits), counted in the row's rerrs.
many_judge() { # <n> <bound>
	printf '%s\n' "${MANY_ROWS[@]}" | awk -v n="$1" -v b="$2" '
		{
			delete f
			for (i = 1; i <= NF; i++) { split($i, kv, "="); f[kv[1]] = kv[2] }
			if (f["cut"] != n) next
			p = "pool " f["pool"]
			if (f["moved"] == 1 && f["fo"] != 1) printf "%s: %s failovers; ", p, f["fo"]
			if (f["moved"] != 1 && f["fo"] != 0) printf "%s, not moved: %s failovers; ", p, f["fo"]
			if (f["errs0"] + f["errs1"] != 0) printf "%s: %d failed writes while the node was cut off; ", p, f["errs0"] + f["errs1"]
			if (f["moved"] == 1) {
				if (f["ana0"] == "-" || f["ana0"] + 0 > b + 0) printf "%s: host0 optimized at %s; ", p, f["ana0"]
				if (f["ana1"] == "-" || f["ana1"] + 0 > b + 0) printf "%s: host1 optimized at %s; ", p, f["ana1"]
			}
		}'
}

# many_summary logs, for cut <n>, the largest and the median of each time
# over the pools that moved, and the totals.
many_summary() { # <n>
	printf '%s\n' "${MANY_ROWS[@]}" | awk -v n="$1" '
		function stat(name,    k, a, c, i, j, t) {
			c = 0
			for (k in v) if (k ~ "^" name ":") a[++c] = v[k]
			if (!c) return name "=-"
			for (i = 1; i <= c; i++) for (j = i + 1; j <= c; j++) if (a[j] + 0 < a[i] + 0) { t = a[i]; a[i] = a[j]; a[j] = t }
			return sprintf("%s max %s median %s", name, a[c], a[int((c + 1) / 2)])
		}
		{
			delete f
			for (i = 1; i <= NF; i++) { split($i, kv, "="); f[kv[1]] = kv[2] }
			if (f["cut"] != n) next
			if (f["moved"] == 1) {
				moved++
				nk = split("fence failover ana0 ana1 lat0", ks, " ")
				for (j = 1; j <= nk; j++) if (f[ks[j]] != "-") v[ks[j] ":" moved] = f[ks[j]]
				if (f["fo"] != 1) notone++
			} else {
				if (f["fo"] != 0) others++
				if (f["lat0"] + 0 > ol) ol = f["lat0"] + 0
			}
			errs += f["errs0"] + f["errs1"]
			rerrs += f["rerrs0"] + f["rerrs1"]
		}
		END {
			printf "  cut %s: %d pools moved; %s; %s; %s; %s; %s\n", n, moved,
				stat("fence"), stat("failover"), stat("ana0"), stat("ana1"), stat("lat0")
			printf "  cut %s: moved pools with other than one failover %d; other pools with a failover %d; host0'"'"'s longest write of the other pools %d ms; failed writes %d while cut off, %d at the return\n",
				n, notone, others, ol, errs, rerrs
		}' >&2
}

# --- step 9: the case's pools go, and setup's writer namespace --------------
#
# host1 lets go of its delay bdevs first, then every namespace goes under the
# live controllers, then the hosts let go of every subsystem of the case but
# setup's, then the subsystems, the thin devices and the pools, whose drains
# run at once. Setup's pool keeps its subsystem and its namespace 1 for the
# shared ending.
many_teardown() {
	stage 09 "delete every namespace, subsystem, thin device and pool the case made"
	local i out name
	for i in "${!MANY_NAME[@]}"; do
		h1_delay_delete "${MANY_H1_DLY[$i]}"
	done
	for i in "${!MANY_NAME[@]}"; do
		many_in "$i" ctl_ok ns delete --nqn "${MANY_SS[$i]}" --idx "${MANY_NSIDX[$i]}"
	done
	wait_until "$WAIT_HOST" \
		"host0 to lose the device link of every one of the case's namespaces" \
		many_devs_are absent
	for ((i = 1; i < MANY_POOL_CNT; i++)); do
		ls_kh_disconnect "${MANY_SS[$i]}" >/dev/null ||
			die "host0: letting go of ${MANY_SS[$i]} failed"
	done
	out=$(ls_kh_ours) || die "host0: listing its controllers failed"
	assert_eq "$(printf '%s\n' "$out" | grep -c " $NQN_IT:mss" || true)" 0 \
		"host0 holds no controller of the case's pools after it lets go"
	for name in "${!H1_BYHAND[@]}"; do
		case "$name" in mh*) h1_detach "$name" ;; esac
	done
	for ((i = 1; i < MANY_POOL_CNT; i++)); do
		many_in "$i" ctl_ok ss delete --nqn "${MANY_SS[$i]}"
	done
	wait_until "$WAIT_HOST" "host1 to hold no controller of the case's subsystems" \
		h1_no_ctrlr_of "$NQN_IT:mss"
	for i in "${!MANY_NAME[@]}"; do
		many_in "$i" ctl_ok td delete --name "$MANY_TD"
	done
	for ((i = 1; i < MANY_POOL_CNT; i++)); do
		many_in "$i" ctl_ok sp delete
	done
	for ((i = 1; i < MANY_POOL_CNT; i++)); do
		many_in "$i" wait_until "$WAIT_DELETE" \
			"the drain of ${MANY_NAME[$i]} to make \`sp get\` answer NOT_FOUND" \
			sp_gone
	done
	many_back_to_setup
}

case_many() {
	CASE=many
	many_snapshot
	many_create
	many_wait_built
	many_connect
	many_writers
	many_net_cut
	many_agent_stop
	many_verify
	many_verdict
	many_teardown
	case_finish
}
