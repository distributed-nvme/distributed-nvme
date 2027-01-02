#!/usr/bin/env bash
#
# setup.sh — the end-to-end suite's setup and the ending every case shares
# (e2e_integtest.md), in the lane mode of the system suites: the role
# helpers, the programs, the control plane and the nodes, preflight,
# cleanup, the crash scan, the diagnostics on failure, setup steps 1-12, the
# ending, and the functions only they call. Sourced, never run, by
# integtest/e2e_test.sh, after lib.sh; the rules of the suite, its constants
# and its state are in that driver's header, which also lists the parts and
# what each holds.

# ---------------------------------------------------------------------------
# Driver tooling: jq and the Go constants
# ---------------------------------------------------------------------------

need_local() {
	command -v "$1" >/dev/null 2>&1 || die "missing: $1 on the driver"
}

# resolve_jq picks the driver's JSON parser exactly as the other suites do:
# a system jq if there is one, else the gojq drop-in built into the
# gitignored integtest/bin with the Go toolchain the driver already needs.
# Every filter in this suite is written to the intersection of the two, and
# every filter runs on the DRIVER.
resolve_jq() {
	if command -v jq >/dev/null 2>&1; then
		JQ=jq
		return
	fi
	JQ="$BIN_DIR/gojq"
	[ -x "$JQ" ] || GOBIN="$BIN_DIR" GOFLAGS=-mod=mod \
		go install github.com/itchyny/gojq/cmd/gojq@v0.12.17 >&2 ||
		die "missing: jq on the driver, and building gojq failed"
	log "driver json parser: $JQ (no system jq)"
}

# read_constants is how this shell reads a Go value instead of copying it
# (read_constants (worker_test.sh)): `workerctl constants` opens no etcd
# client and reads no key, so it runs on the driver. It runs after
# resolve_jq and before derive_params, which takes --legs' default from it.
read_constants() {
	local json key val
	json=$("$WORKERCTL_BIN" constants) ||
		die "\`workerctl constants\` failed: this suite reads the Go" \
			"constants from it and must not guess them"
	for key in EtcdMaxTxnOps EtcdMaxRequestBytes MaxLegCntPerGrp \
		DefaultLegCntPerGrp DefaultHealthCheckInterval \
		DefaultPrimaryUnhealthy DemotionHoldTimeout FenceRoundIntervals \
		DefaultStartHoldSeconds DefaultStripeUnit MaxNvmeTcpCmdBytes \
		DefaultStoreClusterSize DefaultMirrorRegionSize DefaultLeaseMs \
		DefaultDeadlineMs DefaultMarginMs DefaultHoldMs MaxSliceCntPerSp; do
		val=$(jq_of "$json" ".$key")
		case "$val" in
		'' | *[!0-9]* | 0)
			die "workerctl constants: $key is '$val' in $json"
			;;
		esac
		case "$key" in
		EtcdMaxTxnOps) ETCD_MAX_TXN_OPS=$val ;;
		EtcdMaxRequestBytes) ETCD_MAX_REQUEST_BYTES=$val ;;
		MaxLegCntPerGrp) MAX_LEG_CNT_PER_GRP=$val ;;
		DefaultLegCntPerGrp) DEFAULT_LEG_CNT_PER_GRP=$val ;;
		DefaultHealthCheckInterval) DEFAULT_HC_INTERVAL=$val ;;
		DefaultPrimaryUnhealthy) DEFAULT_PRIMARY_UNHEALTHY=$val ;;
		DemotionHoldTimeout) DEMOTION_HOLD_TIMEOUT=$val ;;
		FenceRoundIntervals) FENCE_ROUND_INTERVALS=$val ;;
		DefaultStartHoldSeconds) DEFAULT_START_HOLD=$val ;;
		DefaultStripeUnit) DEFAULT_STRIPE_SIZE=$val ;;
		MaxNvmeTcpCmdBytes) MAX_NVME_TCP_CMD_BYTES=$val ;;
		DefaultStoreClusterSize) DEFAULT_STORE_CLUSTER_SIZE=$val ;;
		DefaultMirrorRegionSize) DEFAULT_MIRROR_REGION_SIZE=$val ;;
		DefaultLeaseMs) DEFAULT_LEASE_MS=$val ;;
		DefaultDeadlineMs) DEFAULT_DEADLINE_MS=$val ;;
		DefaultMarginMs) DEFAULT_MARGIN_MS=$val ;;
		DefaultHoldMs) DEFAULT_HOLD_MS=$val ;;
		MaxSliceCntPerSp)
			[ "$val" = "$SLICE_CNT_DEFAULT" ] ||
				die "common.MaxSliceCntPerSp is $val, SLICE_CNT_DEFAULT" \
					"$SLICE_CNT_DEFAULT: the suite's ceiling must follow it"
			;;
		esac
	done
	# react's strided writes are written for REACT_STRIPE_SIZE, which its
	# pool takes whole only if the cluster stores it and REACT_SLICE_CAP
	# slices of it stay within the bound.
	if [ "$DEFAULT_STRIPE_SIZE" != "$REACT_STRIPE_SIZE" ] ||
		[ $((REACT_SLICE_CAP * REACT_STRIPE_SIZE)) -gt \
			"$MAX_NVME_TCP_CMD_BYTES" ]; then
		die "react needs a $REACT_STRIPE_SIZE-byte stripe unit at" \
			"REACT_SLICE_CAP $REACT_SLICE_CAP slices, but a cluster stores" \
			"$DEFAULT_STRIPE_SIZE and a pool's stripe times its slices may" \
			"be at most $MAX_NVME_TCP_CMD_BYTES: re-derive REACT_SLICE_CAP" \
			"and REACT_STRIPE_SIZE"
	fi
	# The cutoff set's primary threshold: two of the cluster's
	# cntlr_interval, the shortest the gateway accepts.
	THR_CUT_PRIMARY=$((2 * DEFAULT_HC_INTERVAL))
	THR_CUT="--thr-primary $THR_CUT_PRIMARY --thr-cntlr $THR_CUT_CNTLR"
	THR_CUT="$THR_CUT --thr-side $THR_CUT_SIDE --thr-leg $THR_CUT_LEG"
	for val in "quiet $THR_QUIET_PRIMARY" "reacting $THR_REACT_PRIMARY" \
		"cutoff $THR_CUT_PRIMARY" "shipped $DEFAULT_PRIMARY_UNHEALTHY" \
		"reboot $THR_REBOOT_PRIMARY"; do
		[ "${val#* }" -ge "$((2 * DEFAULT_HC_INTERVAL))" ] ||
			die "the ${val%% *} threshold set's primary_unhealthy ${val#* }" \
				"is under two of common.DefaultHealthCheckInterval" \
				"($DEFAULT_HC_INTERVAL), which the gateway refuses at" \
				"\`sp create\` (architecture.md, Common validation)"
	done
	log "  --max-txn-ops = common.EtcdMaxTxnOps = $ETCD_MAX_TXN_OPS," \
		"--max-request-bytes = common.EtcdMaxRequestBytes = $ETCD_MAX_REQUEST_BYTES"
	log "  health timers: common.DefaultHealthCheckInterval" \
		"$DEFAULT_HC_INTERVAL s, common.DefaultPrimaryUnhealthy" \
		"$DEFAULT_PRIMARY_UNHEALTHY s, common.DemotionHoldTimeout" \
		"$DEMOTION_HOLD_TIMEOUT s; the cutoff set is $THR_CUT"
	log "  the mirrors' timers: lease $DEFAULT_LEASE_MS ms, leg deadline" \
		"$DEFAULT_DEADLINE_MS ms, margin $DEFAULT_MARGIN_MS ms, gate hold" \
		"$DEFAULT_HOLD_MS ms (the pauses they make are measured, never gated)"
}

# ---------------------------------------------------------------------------
# Host identity (e2e_integtest.md, Topology and parameters)
#
# Both hosts reach their namespaces under the suite's own host NQNs
# (lanesuite.sh's ls_host_nqn host0 and host1), never under the lane's
# /etc/nvme/hostnqn, which is the build host's too: the suite's kernel
# controllers are known by their host NQN alone. host0 passes its host id
# (ls_host_id) explicitly on every connect (rule 2). `ss set-hosts` names
# both.
# ---------------------------------------------------------------------------

HOST_NQN=()
HOST_HOSTID=()

read_host_identity() {
	local h
	for h in "${!HOST[@]}"; do
		HOST_NQN[h]=$(ls_host_nqn "host$h") || die "no host NQN for host$h"
		HOST_HOSTID[h]=$(ls_host_id "${HOST_NQN[$h]}")
	done
	log "  host0 (kernel) ${HOST_NQN[0]} / ${HOST_HOSTID[0]}; host1 (SPDK)" \
		"${HOST_NQN[1]}"
}

# ---------------------------------------------------------------------------
# The role helpers (E2E8)
# ---------------------------------------------------------------------------
#
# One generated script per ROLE — cp0, cn0.., dn0.., host0 — shipped into
# the run folder on the lane ($LANE_DIR/helpers/e2e-<role>.sh) and run as
# root through helper_cp / helper_cn / helper_dn / helper_host. Everything
# multi-statement that runs on the lane lives here rather than in an ssh
# command string (a newline does not survive %q-quoting into one line, and
# a run's cleanup must work when everything else has already failed).
#
# The script is an EXPANDED preamble (the role's folder, address, host
# identity and the run's settings, straight from the driver, so nothing is
# re-typed) plus a LITERAL body (`<<'EOF'`). Every function in the body may
# use only variables the preamble sets — the script runs with `set -u`.
#
# Every process a helper starts carries the suite's mark (the preamble
# exports DNV_LANE_SUITE, DNV_LANE_RUN and DNV_LANE_DIR, the dispatcher
# DNV_LANE_NAME=v-<verb>), so lanesuite.sh's sweep, its residue check and the
# runner's lane check find it; a helper that must leave a process running
# starts it through the role's launcher (lane_detach), in the role's process
# group, and stops it by its name (kill_named), never by a pattern (rule 3).
#
# The body is best-effort by design: cleanup must survive a crashed prior run,
# so a verb reports what it could not do and returns 0 rather than aborting
# half way.

# helper_preamble ROLE: the role's settings.
helper_preamble() { # <role>
	local role=$1 kind
	kind=$(ls_kind "$role") || die "helper_preamble: no role '$role'"
	printf '#!/usr/bin/env bash\n'
	printf '#\n# e2e-%s.sh — the %s helper of integtest/e2e_test.sh, GENERATED by\n' "$role" "$role"
	printf '# that suite into its run folder on the lane. Editing it here changes\n'
	printf '# nothing. No iflag=/oflag= appears in it (uutils dd), no pkill.\n'
	# The verbs run through the dispatcher, and the preamble is every
	# role's: neither an uncalled function nor an unread setting is a fault.
	printf '# shellcheck disable=SC2034,SC2329\n'
	printf 'set -uo pipefail\n'
	printf 'export PATH=$PATH:/usr/sbin:/sbin LC_ALL=C\n'
	printf 'ROLE=%q\n' "$role"
	printf 'ROLE_KIND="%s"\n' "$kind"
	printf 'ROLE_DIR=%q\n' "$(ls_dir "$role")"
	# WORK is the role's folder: every verb's files live below it.
	printf 'WORK=%q\n' "$(ls_dir "$role")"
	printf 'HOST_ADDR=%q\n' "${LS_ADDR[$role]:-}"
	printf 'TGT_SOCK=%q\n' "$(ls_dir "$role")/tgt.sock"
	printf 'LANE_DIR=%q\n' "$LANE_DIR"
	printf 'LS_HELPER=%q\n' "$LS_HELPER"
	printf 'LS_SUITE=%q\n' "$LS_SUITE"
	printf 'LS_RUN=%q\n' "$LS_RUN"
	printf 'LS_NQN_PREFIX=%q\n' "$LS_NQN_PREFIX"
	printf 'NQN_PREFIX=%q\n' "$NQN_PREFIX"
	printf 'NQN_IT=%q\n' "$NQN_IT"
	# The autoconnector's state before the run's first mask (host0's mask
	# and unmask), outside the run folder: a later run's cleanup finds the
	# state a killed run recorded.
	printf 'MASK_STATE=%q\n' "$DNV_VM_DIR/go/.e2e-autoconnect.state"
	if [ "$kind" = host ]; then
		printf 'HOST_NQN=%q\n' "$(ls_host_nqn "$role")"
		printf 'HOST_ID=%q\n' "$(ls_host_id "$(ls_host_nqn "$role")")"
	fi
	printf 'export DNV_LANE_SUITE=%q DNV_LANE_RUN=%q DNV_LANE_DIR=%q\n' \
		"$LS_SUITE" "$LS_RUN" "$(ls_dir "$role")"
}

# --- the body every role shares --------------------------------------------
helper_common_source() {
	cat <<'HELPER_COMMON_EOF'

# --- processes ---------------------------------------------------------------

# lane_detach NAME CMD...: CMD started by the role's launcher (lanesuite.sh's
# lane-side `start`), in the role's process group and with the suite's
# mark, its output appended to ROLE_DIR/NAME.log; prints its pid.
lane_detach() { # <name> <cmd…>
	local name=$1 req
	shift
	req=$(printf '%s\0' "$name" root "$ROLE_DIR/$name.log" "$ROLE_DIR" 0 "$@" |
		base64 -w0) || return 1
	# Without the verb's own name: a launcher this start brings up must carry
	# none (lanesuite.sh lists a launcher as role/-).
	env -u DNV_LANE_NAME bash "$LS_HELPER" start "$ROLE_DIR" "$LS_SUITE" \
		"$LS_RUN" "$name" "$req" 10
}

# kill_named NAME...: SIGKILL to every process of this role whose
# DNV_LANE_NAME is one of NAME (the suite's mark: a process lane_detach
# started under that name, and its children, or one a verb of that name
# started), then up to 10 s for them to end. A process in D state stays
# until its device answers (E2E7); the kill is sent all the same.
kill_named() { # <name…>
	local p pid n w left pids=()
	for p in /proc/[0-9]*; do
		pid=${p#/proc/}
		[ "$pid" != "$$" ] && [ "$pid" != "$BASHPID" ] || continue
		[ -r "$p/environ" ] || continue
		grep -qzxF -e "DNV_LANE_DIR=$ROLE_DIR" "$p/environ" 2>/dev/null || continue
		for n in "$@"; do
			if grep -qzxF -e "DNV_LANE_NAME=$n" "$p/environ" 2>/dev/null; then
				pids+=("$pid")
				break
			fi
		done
	done
	[ "${#pids[@]}" -gt 0 ] || return 0
	kill -KILL "${pids[@]}" 2>/dev/null
	for ((w = 0; w < 40; w++)); do
		left=0
		for pid in "${pids[@]}"; do
			[ -e "/proc/$pid/stat" ] || continue
			case "$(awk '{print $3}' "/proc/$pid/stat" 2>/dev/null)" in
			Z | X | '') ;;
			*) left=1 ;;
			esac
		done
		[ "$left" = 0 ] && break
		sleep 0.25
	done
	return 0
}

# pidfile_parts PIDFILE: the folder and the name of a launcher's pid file
# (<folder>/<name>.pid), the two words lanesuite.sh's process commands take.
pidfile_parts() { # <pidfile>
	local d=${1%/*} n=${1##*/}
	n=${n%.pid}
	printf '%s %s\n' "$d" "$n"
}

# kill_pidfile stops ONE process the launcher started (its pid file and its
# start file name it, so a later process of the same pid is never hit):
# SIGCONT, then SIGTERM and up to <secs> for its end, then SIGKILL.
kill_pidfile() { # <pidfile> [secs]
	local d n secs=${2:-15}
	read -r d n <<<"$(pidfile_parts "$1")"
	bash "$LS_HELPER" signal "$d" "$n" CONT >/dev/null 2>&1
	if bash "$LS_HELPER" stop "$d" "$n" TERM "$secs" >/dev/null 2>&1; then
		echo "stopped $n"
	elif bash "$LS_HELPER" stop "$d" "$n" KILL 10 >/dev/null 2>&1; then
		echo "killed $n"
	else
		echo "STILL_RUNNING $n"
	fi
	return 0
}

# alive reports whether one launched process still runs, as a word.
alive() { # <pidfile>
	local d n
	[ -f "$1" ] || {
		echo nofile
		return 0
	}
	read -r d n <<<"$(pidfile_parts "$1")"
	if bash "$LS_HELPER" alive "$d" "$n" >/dev/null 2>&1; then
		echo alive
	else
		echo dead
	fi
	return 0
}

# sig_pidfile sends STOP or CONT to ONE launched process and prints the
# state /proc then shows for it (`state=<letter>`: T is stopped; `gone` a
# process that is not there), read back for a moment, as delivery is
# asynchronous.
sig_pidfile() { # <pidfile> <STOP|CONT>
	local d n sig=$2 pid stat rest st="" i
	case "$sig" in
	STOP | CONT) ;;
	*)
		echo "sig_pidfile: refusing signal '$sig'"
		return 0
		;;
	esac
	read -r d n <<<"$(pidfile_parts "$1")"
	pid=$(bash "$LS_HELPER" signal "$d" "$n" "$sig" 2>/dev/null) || {
		echo "state=gone"
		return 0
	}
	for ((i = 0; i < 20; i++)); do
		stat=$(cat "/proc/$pid/stat" 2>/dev/null) || {
			st=gone
			break
		}
		rest=${stat##*) }
		st=${rest%% *}
		case "$sig:$st" in
		STOP:T | CONT:[!T]) break ;;
		esac
		sleep 0.1
	done
	printf 'state=%s\n' "$st"
	return 0
}

# --- ports -------------------------------------------------------------------

# listening is a PREDICATE: exit 0 when something listens on TCP <port> at
# the role's address, or at a wildcard address (which takes the port on
# every address, the role's too).
listening() { # <port>
	local n
	n=$(ss -ltnH 2>/dev/null | awk -v a="$HOST_ADDR" -v p="$1" '
		{ l = $4; port = l; sub(/.*:/, "", port); addr = l
		  sub(/:[^:]*$/, "", addr)
		  if (port == p && (addr == a || addr == "0.0.0.0" || addr == "*" ||
		      addr == "[::]")) n++ }
		END { print n + 0 }')
	[ "$n" != 0 ]
}

# ports_busy prints the subset of its arguments that already listens.
ports_busy() { # <port…>
	local p
	for p in "$@"; do
		listening "$p" && printf '%s\n' "$p"
	done
	return 0
}

# --- space (E2E5) ------------------------------------------------------------

# alloc prints "<allocated bytes> <path>" per argument — ALLOCATED, not
# apparent: an image file is sparse. stat's %b is in %B-sized units.
alloc() { # <path…>
	local p out b bs
	for p in "$@"; do
		if [ ! -e "$p" ]; then
			printf '0 %s\n' "$p"
			continue
		fi
		out=$(stat -c '%b %B' "$p" 2>/dev/null) || out=""
		b=${out%% *}
		bs=${out##* }
		case "$b" in '' | *[!0-9]*) b="" ;; esac
		case "$bs" in '' | *[!0-9]*) bs="" ;; esac
		if [ -n "$b" ] && [ -n "$bs" ]; then
			printf '%s %s\n' "$((b * bs))" "$p"
		else
			printf 'unknown %s\n' "$p"
		fi
	done
	return 0
}

# dir_bytes is `du -s` in bytes (multiplied in bash: awk would print large
# numbers in %g).
dir_bytes() { # <dir>
	local n
	[ -d "$1" ] || {
		printf '0'
		return 0
	}
	n=$(du -s --block-size=1 "$1" 2>/dev/null | awk 'NR==1{print $1}')
	case "$n" in
	'' | *[!0-9]*) n=0 ;;
	esac
	printf '%s' "$n"
}

# space reports the role's two numbers (E2E5) as key=value lines: what its
# folder holds, and what the file system under the run folder has free.
space() {
	local free
	free=$(df -Pk "$LANE_DIR" 2>/dev/null | awk 'NR==2{print $4}')
	case "$free" in
	'' | *[!0-9]*) free=0 ;;
	*) free=$((free * 1024)) ;;
	esac
	printf 'work=%s\n' "$(dir_bytes "$ROLE_DIR")"
	printf 'free=%s\n' "$free"
	return 0
}

# --- logs --------------------------------------------------------------------

# logtail prints the tail of each named file with a banner.
logtail() { # <lines> <file…>
	local n=$1 f
	shift
	for f in "$@"; do
		printf -- '--- tail -n %s %s ---\n' "$n" "$f"
		if [ -f "$f" ]; then
			tail -n "$n" "$f" 2>/dev/null
		else
			echo "(no such file)"
		fi
	done
	return 0
}

# grep_log is logtail's filter: a FIXED-STRING match, last <lines> hits. The
# dnv programs log slog JSON to stderr, which the launcher appends to the
# process's log.
grep_log() { # <fixed-string> <lines> <file…>
	local pat=$1 n=$2 f
	shift 2
	for f in "$@"; do
		printf -- '--- %s matching %s ---\n' "$f" "$pat"
		if [ -f "$f" ]; then
			grep -F -- "$pat" "$f" 2>/dev/null | tail -n "$n" || true
		else
			echo "(no such file)"
		fi
	done
	return 0
}
HELPER_COMMON_EOF
}

# --- the body of a node (a disk node machine or a controller node) ----------
#
# A node's objects are its dnv_tgt's, read and changed through its JSON-RPC
# socket (TGT_SOCK) by lanesuite.sh's lane-side `rpc` and `listing`.
helper_node_source() {
	cat <<'HELPER_NODE_EOF'

# rpc METHOD [PARAMS]: one call on the role's dnv_tgt; its result as one
# line of JSON, or a non-zero status with the error on stderr.
rpc() { # <method> [params json]
	bash "$LS_HELPER" rpc "$TGT_SOCK" "$@"
}

# listing [ALLOW_RE]: what the role's dnv_tgt holds (bdevs, stores,
# subsystems, controllers), or with ALLOW_RE the objects it does not allow,
# "<kind>: <name>" each (lanesuite.sh's lane-side `listing`).
listing() { # [allow re]
	bash "$LS_HELPER" listing "$TGT_SOCK" "$@"
}

# residue <cluster prefix> prints every object of the role's dnv_tgt that a
# pool of the cluster left: a disk node keeps its disk bdevs (…-dk) and its
# stores (dnv-{c}-{dn}) while its agents run, and nothing else of the
# cluster; a controller node keeps nothing at all. Objects of no dnv name
# are named too (nothing but the suite's runs on a role's dnv_tgt). Nothing
# at all when the role is clean; a listing that does not answer prints
# `unreadable: <why>`.
residue() { # <cluster prefix: dnv-<c16>->
	local allow out rc=0
	if [ "$ROLE_KIND" = dn ]; then
		allow="^${1}[0-9a-f]{16}(-dk)?\$"
	else
		allow='^$'
	fi
	out=$(listing "$allow") || rc=$?
	if [ "$rc" = 2 ]; then
		echo "unreadable: $out"
		return 0
	fi
	[ -z "$out" ] || printf '%s\n' "$out"
	return 0
}

# side_raw <bdev> <offset blocks> <blocks>: dnvtest_read_raw of up to 16
# blocks of a bdev of the role's dnv_tgt (the test build), then
# dnvtest_close of it (an open descriptor would keep the agent from deleting
# the bdev later). Prints `sha=<sha256 of the bytes read>`, or `failed=<why>`.
side_raw() { # <bdev> <offset blocks> <blocks>
	local out sha
	out=$(rpc dnvtest_read_raw \
		"{\"bdev\":\"$1\",\"offset_blocks\":$2,\"num_blocks\":$3}" 2>&1) || {
		echo "failed=${out//$'\n'/ }"
		return 0
	}
	rpc dnvtest_close "{\"bdev\":\"$1\"}" >/dev/null 2>&1 || true
	sha=$(printf '%s' "$out" | python3 -c '
import base64, hashlib, json, sys
r = json.load(sys.stdin)
if r.get("status") != "success" or "data" not in r:
    print("failed=" + json.dumps(r))
else:
    print("sha=" + hashlib.sha256(base64.b64decode(r["data"])).hexdigest())')
	printf '%s\n' "$sha"
	return 0
}

# plant <image file> <size bytes> <offset bytes> <pattern file>: the pattern
# written into a fresh image file at <offset>, before its agent starts (setup
# step 11's planted pattern); the file is made sparse at <size> first when
# absent.
plant() { # <image file> <size bytes> <offset bytes> <pattern file>
	[ -e "$1" ] || truncate -s "$2" "$1" || return 1
	dd if="$4" of="$1" bs=4096 seek=$(($3 / 4096)) conv=notrunc,fsync \
		status=none || return 1
	echo planted
	return 0
}

# kill_agents stops every agent of the role (processes agent*), as an
# orderly stop: SIGTERM, then SIGKILL after <secs>.
kill_agents() { # [secs]
	local f n
	for f in "$ROLE_DIR"/agent*.pid; do
		[ -e "$f" ] || continue
		n=${f##*/}
		n=${n%.pid}
		bash "$LS_HELPER" stop "$ROLE_DIR" "$n" TERM "${1:-30}" >/dev/null 2>&1 ||
			bash "$LS_HELPER" stop "$ROLE_DIR" "$n" KILL 10 >/dev/null 2>&1 ||
			echo "STILL_RUNNING $n"
	done
	echo killed
	return 0
}

# diag is the role's dump: what its dnv_tgt holds, its typed modules' state
# on a controller node, its processes, and its logs' tails.
diag() {
	local m
	echo "--- dnv_tgt listing ---"
	listing 2>&1
	for m in bdev_lvol_get_lvstores nvmf_get_subsystems bdev_nvme_get_controllers; do
		echo "--- $m ---"
		rpc "$m" 2>&1 | head -c 20000
		echo
	done
	if [ "$ROLE_KIND" = cn ]; then
		for m in dnv_mirror_get dnv_gate_get dnv_concat_get dnv_stripe_get; do
			echo "--- $m ---"
			rpc "$m" 2>&1 | head -c 20000
			echo
		done
	fi
	echo "--- processes ---"
	bash "$LS_HELPER" procs "$LS_SUITE" | awk -v d="$ROLE_DIR" '$3 == d'
	echo "--- space ---"
	space
	logtail 40 "$ROLE_DIR"/tgt.log
	logtail 60 "$ROLE_DIR"/agent*.log
	return 0
}
HELPER_NODE_EOF
}

# --- the control plane, cp0 -------------------------------------------------
helper_cp_source() {
	cat <<'HELPER_CP_EOF'

# reset_etcd wipes the etcd data directory, which is what carries the state;
# it refuses while etcd runs (removing a live etcd's data is a corruption).
reset_etcd() {
	if bash "$LS_HELPER" alive "$ROLE_DIR" etcd >/dev/null 2>&1; then
		echo "REFUSED: etcd still runs" >&2
		return 1
	fi
	rm -rf "$ROLE_DIR/etcd"
	echo reset
	return 0
}

diag() {
	echo "--- the control plane's processes ---"
	bash "$LS_HELPER" procs "$LS_SUITE" | awk -v d="$ROLE_DIR" '$3 == d'
	echo "--- listening on $HOST_ADDR ---"
	ss -ltn 2>/dev/null | awk -v a="$HOST_ADDR" 'NR == 1 || index($4, a ":") == 1'
	echo "--- space ---"
	space
	echo "--- last dnvctl call ---"
	local f
	for f in "$ROLE_DIR"/ctl/last.rc "$ROLE_DIR"/ctl/last.err "$ROLE_DIR"/ctl/last.out; do
		printf -- '--- %s ---\n' "$f"
		[ -f "$f" ] && head -c 20000 "$f" 2>/dev/null
	done
	return 0
}
HELPER_CP_EOF
}

helper_host_source() {
	cat <<'HELPER_HOST_EOF'

DISC_NQN=nqn.2014-08.org.nvmexpress.discovery

# identity prints this host's identity in the run: the suite's host NQN of
# the role and its host id (lanesuite.sh's ls_host_nqn and ls_host_id), which
# every connect and discover passes explicitly (rule 2). The lane's own
# /etc/nvme/hostnqn and hostid are never read or written: they are the build
# host's too, and a controller of the suite is known by its host NQN alone.
identity() {
	printf 'hostnqn=%s\n' "$HOST_NQN"
	printf 'hostid=%s\n' "$HOST_ID"
	return 0
}

# mask neutralises nvme-cli's autoconnector for the whole run (rule 6).
# /usr/lib/udev/rules.d/70-nvmf-autoconnect.rules starts nvmf-connect@.service
# on the discovery AEN this suite's own connects cause (NVME_AEN=0x70f002),
# and a connection made behind the
# suite's back would carry the node's default host id and appear in
# list-subsys as a path nothing here created. See do_mask (cdc_test.sh).
#
# IT VERIFIES RATHER THAN ANNOUNCING. The two `systemctl mask` calls carry
# `|| true` — a mask can fail on a read-only /etc, on a unit systemd does not
# know, or under a systemd that is not running at all — so an unconditional
# `echo masked` would make the driver's `assert_eq "$out" masked` prove nothing
# at all, and rule 6 is the whole basis of "every connect here is the suite's
# own act". `systemctl is-enabled` on a masked unit prints `masked` and exits
# 1, which is why each read carries its own `|| true`; the word is the
# evidence, not the status. Anything else comes back as the two states it
# actually read, so the driver's failure names them.
mask() {
	local svc tgt
	if [ ! -s "$MASK_STATE" ]; then
		mkdir -p "${MASK_STATE%/*}" || return 1
		printf 'service=%s\ntarget=%s\n' \
			"$(systemctl is-enabled nvmf-connect@.service 2>/dev/null || true)" \
			"$(systemctl is-enabled nvmf-connect.target 2>/dev/null || true)" \
			>"$MASK_STATE.tmp" && mv "$MASK_STATE.tmp" "$MASK_STATE" || return 1
	fi
	systemctl mask nvmf-connect@.service >/dev/null 2>&1 || true
	systemctl mask nvmf-connect.target >/dev/null 2>&1 || true
	svc=$(systemctl is-enabled nvmf-connect@.service 2>/dev/null) || true
	tgt=$(systemctl is-enabled nvmf-connect.target 2>/dev/null) || true
	if [ "$svc" = masked ] && [ "$tgt" = masked ]; then
		echo masked
	else
		printf 'service=%s target=%s\n' "${svc:-unreadable}" "${tgt:-unreadable}"
	fi
	return 0
}

# unmask puts the two units back as mask found them before the run's first
# mask (MASK_STATE, kept outside the run folder so that a later run's
# cleanup finds the state a killed run recorded): a unit that was masked
# already stays masked. Without a record it does nothing.
unmask() {
	local svc tgt
	[ -s "$MASK_STATE" ] || {
		echo unmasked
		return 0
	}
	svc=$(sed -n 's/^service=//p' "$MASK_STATE")
	tgt=$(sed -n 's/^target=//p' "$MASK_STATE")
	[ "$svc" = masked ] || systemctl unmask nvmf-connect@.service >/dev/null 2>&1 || true
	[ "$tgt" = masked ] || systemctl unmask nvmf-connect.target >/dev/null 2>&1 || true
	rm -f "$MASK_STATE"
	echo unmasked
	return 0
}

# stas_state reports the lane's own nvme-stas units, the distro's stafd and
# stacd. They must not be running or starting at preflight (E2E10) and nothing
# in the run starts them: the cutoff case runs host0's own nvme-stas as
# processes of the role (stas_start), never the lane's units, which would
# connect under the lane's identity. stacd connects on its own, stafd owns
# discovery controllers, and nvme-stas sends a DIM in-capsule to every
# discovery controller it knows.
stas_state() {
	printf 'stafd=%s stacd=%s\n' \
		"$(systemctl is-active stafd 2>/dev/null || true)" \
		"$(systemctl is-active stacd 2>/dev/null || true)"
	return 0
}

# stas_units_hold stops the lane's own nvme-stas units for the run when they
# run or start (an earlier suite's install, the cdc suite's, leaves them
# enabled and running), stacd first, and records which it stopped in
# STAS_UNITS_STATE, outside the run folders, so that the run's exit, also a
# later run's --cleanup-only, starts them again (stas_units_restore; never
# between cases, where host_cleanup runs too): "units=held <list>",
# "units=none", or "units=HOLD_FAILED: ..." with exit 1.
stas_units_hold() {
	local u held=""
	for u in stacd stafd; do
		case "$(systemctl is-active "$u" 2>/dev/null)" in
		activ* | reloading) held="$held $u" ;;
		esac
	done
	if [ -z "$held" ]; then
		echo "units=none"
		return 0
	fi
	if [ ! -e "$STAS_UNITS_STATE" ]; then
		printf '%s\n' $held >"$STAS_UNITS_STATE" || {
			echo "units=HOLD_FAILED: $STAS_UNITS_STATE could not be written"
			return 1
		}
	fi
	for u in $held; do
		systemctl stop "$u" || {
			echo "units=HOLD_FAILED: systemctl stop $u"
			return 1
		}
	done
	echo "units=held$held"
	return 0
}

# stas_units_restore starts again the lane's own units stas_units_hold
# stopped, stafd first: "units=restored <list>", "units=untouched", or
# "units=RESTORE_FAILED: ..." (the record stays).
stas_units_restore() {
	local u list
	if [ ! -e "$STAS_UNITS_STATE" ]; then
		echo "units=untouched"
		return 0
	fi
	list=$(sort -r "$STAS_UNITS_STATE")
	for u in $list; do
		systemctl start "$u" || {
			echo "units=RESTORE_FAILED: systemctl start $u"
			return 0
		}
	done
	rm -f "$STAS_UNITS_STATE"
	echo "units=restored" $list
	return 0
}

# --- nvme-stas, for the cutoff case on host0 ---------------------------------
#
# host0's nvme-stas is three processes of the role, each started by the
# role's launcher (lane_detach), so each carries the suite's mark and sits in
# the role's process group: a private bus (stas-bus), and stafd and stacd on
# it. Each daemon runs in a mount namespace of its own in which STAS_DIR/etc
# lies over /etc/stas, so that it reads host0's identity in the run (the
# suite's host NQN and host id, lanesuite.sh's ls_host_nqn and ls_host_id)
# from the fixed path /etc/stas/sys.conf, as the cdc suite runs each of its
# identities (cdc_test.sh, stas_start). Every controller nvme-stas makes then
# carries host0's host NQN: SS0 admits it, the cdc lists SS0 to it, and the
# suite's verbs (ours), its teardown and the runner's lane check find it.
#
# The settings are the cdc suite's, with ONE controller line: this run's cdc,
# connected from host0's address. stacd's own [Controllers] stays empty, so
# every path it makes comes from a discovery log entry and goes when the
# entry does, and nvme-cli's autoconnector stays masked (rule 6), so stacd is
# the only connector. The lane's /etc/stas and its own nvme-stas units are
# never touched. nvme-stas is never installed here: preflight checks it is
# there.
#
# nvme-stas writes nvme-cli's autoconnect rule override (STAS_UDEV_RULE) when
# a daemon starts and removes it when the daemon stops. Its state before the
# case's first daemon is recorded once in STAS_STATE, outside the run folders
# (beside MASK_STATE), and put back by stas_restore once host0's daemons are
# stopped, so that a run killed in between (its daemons then die by the
# sweep's SIGKILL and leave the override) leaves the record to the next run's
# host_cleanup or --cleanup-only.
STAS_DIR="$ROLE_DIR/stas"
STAS_STATE="${MASK_STATE%/*}/.e2e-stas-state"
STAS_UNITS_STATE="${MASK_STATE%/*}/.e2e-stas-units"
STAS_UDEV_RULE=/run/udev/rules.d/70-nvmf-autoconnect.rules
# The processes, in the order stas_restore stops them: stacd first, as a
# stacd that loses its stafd reads that as a restart and goes on acting on
# the connections it made; the bus last.
STAS_PROCS="stacd stafd stas-bus"

# STAS_EXEC runs one daemon (cdc_test.sh's STAS_EXEC): unshare starts it in a
# mount namespace of its own, the folder's etc/ is bound over /etc/stas there,
# then the daemon replaces the shell, in the process the launcher started.
# $1 is the folder, $2 the daemon's program, $3 its name (stafd or stacd).
# shellcheck disable=SC2016 # the inner shell's own script
STAS_EXEC='mount --bind "$1/etc" /etc/stas || exit 1
exec /usr/bin/python3 -u "$2" -f "$1/etc/$3.conf"'

# stas_check is the cutoff case's preflight: the version of both daemons — a
# 1.x stas would fail later and silently, never connecting — whether systemd
# knows both units (the lane's own, which must stay stopped), and the tools
# the case's own verbs need on this host.
stas_check() {
	local d v t missing=""
	for d in stafd stacd; do
		if command -v "$d" >/dev/null 2>&1; then
			v=$("$d" --version 2>&1 | head -n 1)
		else
			v=absent
		fi
		printf '%s_version=%s\n' "$d" "${v:-unreadable}"
		printf '%s_load=%s\n' "$d" \
			"$(systemctl show -p LoadState --value "$d.service" 2>/dev/null)"
	done
	for t in nohup dmesg readlink unshare mount dbus-daemon busctl /usr/bin/python3; do
		command -v "$t" >/dev/null 2>&1 || missing="$missing $t"
	done
	printf 'missing=%s\n' "${missing# }"
	return 0
}

# stas_conf_sum prints the digest of each of the lane's own nvme-stas files,
# or `absent`, on one line, so the case can prove that running host0's
# nvme-stas left them as it found them.
stas_conf_sum() {
	local f s
	for f in sys.conf stafd.conf stacd.conf; do
		if [ -f "/etc/stas/$f" ]; then
			s=$(sha256sum "/etc/stas/$f" 2>/dev/null | cut -d' ' -f1)
		else
			s=absent
		fi
		printf '%s=%s ' "$f" "${s:-unreadable}"
	done
	printf '\n'
	return 0
}

# stas_procs prints the names of host0's nvme-stas processes that run, on one
# `stas_procs=` line (empty when none does).
stas_procs() {
	local n run=""
	for n in $STAS_PROCS; do
		[ "$(alive "$ROLE_DIR/$n.pid")" = alive ] && run="$run $n"
	done
	printf 'stas_procs=%s\n' "${run# }"
	return 0
}

# stas_udev_save records the autoconnect rule override as it is, once: a
# record already there is an earlier run's, taken before its own daemons,
# and stays the truth.
stas_udev_save() {
	[ -d "$STAS_STATE" ] && return 0
	rm -rf "$STAS_STATE.tmp" && mkdir -p "$STAS_STATE.tmp" || return 1
	if [ -e "$STAS_UDEV_RULE" ] || [ -L "$STAS_UDEV_RULE" ]; then
		cp -P "$STAS_UDEV_RULE" "$STAS_STATE.tmp/udev.saved" || return 1
	else
		touch "$STAS_STATE.tmp/udev.absent" || return 1
	fi
	mv "$STAS_STATE.tmp" "$STAS_STATE"
}

# stas_bus_wait SECS NAMES: host0's private bus up within SECS, and each
# well-known name of NAMES (a space-separated list, `-` for none) owned on it.
stas_bus_wait() {
	local end=$((SECONDS + $1)) n
	until [ -S "$STAS_DIR/bus.sock" ]; do
		[ "$SECONDS" -lt "$end" ] || {
			echo "stas_start: no bus socket in $STAS_DIR after $1 s" >&2
			return 1
		}
		sleep 0.2
	done
	[ "$2" = - ] && return 0
	for n in $2; do
		until busctl --address="unix:path=$STAS_DIR/bus.sock" call \
			org.freedesktop.DBus /org/freedesktop/DBus org.freedesktop.DBus \
			NameHasOwner s "$n" 2>/dev/null | grep -qx 'b true'; do
			[ "$SECONDS" -lt "$end" ] || {
				echo "stas_start: nothing owns $n on host0's bus after $1 s" >&2
				return 1
			}
			sleep 0.5
		done
	done
	return 0
}

# stas_write_conf writes host0's nvme-stas folder: the identity (sys.conf),
# stafd's and stacd's settings and the private bus's config.
stas_write_conf() { # <cdc traddr> <cdc trsvcid>
	mkdir -p "$STAS_DIR/etc" "$STAS_DIR/run-stafd" "$STAS_DIR/run-stacd" ||
		return 1
	rm -f "$STAS_DIR/bus.sock"
	{
		echo '[Host]'
		echo "nqn = $HOST_NQN"
		echo "id = $HOST_ID"
		echo "symname = $ROLE"
	} >"$STAS_DIR/etc/sys.conf" || return 1
	{
		echo '[Global]'
		echo 'tron=false'
		echo 'hdr-digest=false'
		echo 'data-digest=false'
		echo 'kato=10'
		echo 'ignore-iface=false'
		echo 'ip-family=ipv4'
		# dnv-cdc advertises no PLEOS, so stafd would not use PLEO anyway;
		# saying so keeps the request shape pinned across stas versions.
		echo 'pleo=disabled'
		echo
		echo '[Service Discovery]'
		echo 'zeroconf=disabled'
		echo
		echo '[Discovery controller connection management]'
		echo 'persistent-connections=true'
		echo
		echo '[Controllers]'
		echo "controller = transport=tcp;traddr=$1;trsvcid=$2;host-traddr=$HOST_ADDR"
	} >"$STAS_DIR/etc/stafd.conf" || return 1
	{
		echo '[Global]'
		echo 'tron=false'
		echo 'hdr-digest=false'
		echo 'data-digest=false'
		echo 'ip-family=ipv4'
		echo
		echo '[I/O controller connection management]'
		# Connect every entry of the log, and disconnect what stacd itself
		# made once its entry is gone.
		echo 'disconnect-scope=only-stas-connections'
		echo 'disconnect-trtypes=tcp'
		echo 'connect-attempts-on-ncc=0'
		echo
		echo '[Controllers]'
	} >"$STAS_DIR/etc/stacd.conf" || return 1
	# A private bus that admits everything: the daemons take fixed
	# well-known names on their bus, which the lane's system bus may hold.
	cat >"$STAS_DIR/dbus.conf" <<DBUS_EOF || return 1
<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <type>system</type>
  <listen>unix:path=$STAS_DIR/bus.sock</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow user="*"/>
    <allow own="*"/>
    <allow send_destination="*"/>
    <allow receive_sender="*"/>
  </policy>
</busconfig>
DBUS_EOF
	return 0
}

# stas_start is non-zero on any failure, so the driver can die with a
# message. It refuses while the lane's own units run or start (preflight
# should have stopped the run before it) and while a daemon of host0's runs
# already.
stas_start() { # <cdc traddr> <cdc trsvcid>
	local f stafd stacd bus
	if ! { stafd=$(command -v stafd) && stacd=$(command -v stacd); }; then
		echo "stas_start: nvme-stas is not installed" >&2
		return 1
	fi
	# The words preflight refuses (preflight_stas): `is-active --quiet`
	# exits zero for active and reloading only, so a unit still activating
	# would pass it.
	for f in stafd stacd; do
		case "$(systemctl is-active "$f" 2>/dev/null)" in
		activ* | reloading)
			echo "stas_start: the lane's own $f runs or starts" >&2
			return 1
			;;
		esac
	done
	case "$(stas_procs)" in
	"stas_procs=") ;;
	*)
		echo "stas_start: host0's nvme-stas runs already ($(stas_procs))" >&2
		return 1
		;;
	esac
	stas_udev_save || {
		echo "stas_start: recording the autoconnect rule override failed" >&2
		return 1
	}
	stas_write_conf "$1" "$2" || {
		echo "stas_start: writing $STAS_DIR failed" >&2
		return 1
	}
	bus="unix:path=$STAS_DIR/bus.sock"
	lane_detach stas-bus /usr/bin/dbus-daemon \
		--config-file="$STAS_DIR/dbus.conf" --nofork >/dev/null || {
		echo "stas_start: starting host0's bus failed" >&2
		return 1
	}
	stas_bus_wait 30 - || return 1
	lane_detach stafd env "DBUS_SYSTEM_BUS_ADDRESS=$bus" \
		"RUNTIME_DIRECTORY=$STAS_DIR/run-stafd" \
		unshare --mount --propagation private bash -c "$STAS_EXEC" stafd \
		"$STAS_DIR" "$stafd" stafd >/dev/null || {
		echo "stas_start: starting stafd failed" >&2
		return 1
	}
	lane_detach stacd env "DBUS_SYSTEM_BUS_ADDRESS=$bus" \
		"RUNTIME_DIRECTORY=$STAS_DIR/run-stacd" \
		unshare --mount --propagation private bash -c "$STAS_EXEC" stacd \
		"$STAS_DIR" "$stacd" stacd >/dev/null || {
		echo "stas_start: starting stacd failed" >&2
		return 1
	}
	stas_bus_wait 60 "org.nvmexpress.staf org.nvmexpress.stac" || return 1
	echo "stas=started hostnqn=$HOST_NQN"
	return 0
}

# stas_restore stops host0's nvme-stas, stacd first, each by its pid file
# (SIGTERM, then SIGKILL), then puts the autoconnect rule override back as
# the record has it and removes the record. Both daemons keep their kernel
# connections when they stop (stacd always, stafd under
# persistent-connections), so what nvme-stas made stays until the caller
# disconnects it. With no daemon running and no record it does nothing at
# all (`stas=untouched`); a daemon that does not stop or an override that
# cannot be put back keeps the record and says so (`stas=RESTORE_FAILED`).
stas_restore() {
	local n out ran=0
	for n in $STAS_PROCS; do
		[ "$(alive "$ROLE_DIR/$n.pid")" = alive ] || continue
		ran=1
		out=$(kill_pidfile "$ROLE_DIR/$n.pid" 30)
		case "$out" in
		STILL_RUNNING*)
			echo "stas=RESTORE_FAILED: host0's $n still runs"
			return 0
			;;
		esac
	done
	if [ ! -d "$STAS_STATE" ]; then
		if [ "$ran" = 1 ]; then echo "stas=restored"; else echo "stas=untouched"; fi
		return 0
	fi
	if [ -e "$STAS_STATE/udev.saved" ] || [ -L "$STAS_STATE/udev.saved" ]; then
		if ! { mkdir -p "${STAS_UDEV_RULE%/*}" && rm -f "$STAS_UDEV_RULE" &&
			cp -P "$STAS_STATE/udev.saved" "$STAS_UDEV_RULE"; }; then
			echo "stas=RESTORE_FAILED: $STAS_UDEV_RULE could not be put back"
			return 0
		fi
	elif [ -e "$STAS_STATE/udev.absent" ]; then
		rm -f "$STAS_UDEV_RULE" || {
			echo "stas=RESTORE_FAILED: $STAS_UDEV_RULE could not be removed"
			return 0
		}
	fi
	rm -rf "$STAS_STATE"
	echo "stas=restored"
	return 0
}

# stas_journal is the diagnostics' view of host0's nvme-stas: its settings
# and the tails of its processes' logs.
stas_journal() {
	echo "--- $STAS_DIR/etc, comments dropped ---"
	grep -v -e '^#' -e '^[[:space:]]*$' "$STAS_DIR"/etc/*.conf 2>/dev/null ||
		echo "(no settings: host0's nvme-stas never started in this run)"
	logtail 60 "$ROLE_DIR"/stafd.log "$ROLE_DIR"/stacd.log "$ROLE_DIR"/stas-bus.log
	return 0
}

# --- the write loop and the kernel-log witness --------------------------------
#
# The loop is one of the host processes this suite leaves running detached
# (E2E7), and like the others it reports through files, because its writes
# are MEANT to block: through the stall between the old primary's path going
# and the new primary's namespace turning optimized, a write is queued in the
# kernel, not failed. The ops case's hold and the react case's group cuts run
# it too, and so does react's migrating-leg step (react_migr_cut), where a
# write waits in the primary's mirror until the mirror fails the silent leg;
# one loop at a time on host0. Each write is ONE 4 KiB dd with conv=fsync and
# no direct flag (rule 1), copied from slot <i mod slots> of a pattern file to
# the same slot of the device, whose range the case filled with that pattern
# before the start, so the range digests to the pattern at the end — a write
# that landed zeros or in the wrong place shows there. Each finished write
# appends one line, `ok <i> <slot> <t0> <t1>` or `fail … rc=<status>`, its
# times bash's EPOCHREALTIME in microseconds.
#
# THREE GUARDS keep it from writing anywhere else. First, it writes only to
# the kernel name the by-id link resolved to at its start. Its dd never
# creates that output (conv=nocreat), so a head that went away fails the write
# instead of turning it into a regular file in /dev, which would outlive the
# run and shadow the next head of that name. Before every write it also checks
# that the name is still a block device with the uuid it was given, which
# skips a head reborn under that name for another namespace. The check and
# dd's open are two steps, so a head reborn in the instant between them could
# still take one write; a head goes only when host0 loses its last path to
# the namespace, which no case that runs it expects. Second, it stops when
# its stop file appears or its directory goes, which a new wloop_start
# removes. Third, it stops by itself after <secs>, so a failed run left in
# place does not write for ever.
WLOOP_DIR="$WORK/wloop"

wloop_start() { # <uuid> <pattern file> <slots> <secs>
	local uuid=$1 src=$2 slots=$3 secs=$4 link node cur="" pid
	if [ -z "${EPOCHREALTIME:-}" ]; then
		echo "wloop_start: this bash has no EPOCHREALTIME" >&2
		return 1
	fi
	wloop_stop >/dev/null
	rm -rf "$WLOOP_DIR"
	mkdir -p "$WLOOP_DIR" || return 1
	link="/dev/disk/by-id/nvme-uuid.$uuid"
	node=$(readlink -f "$link" 2>/dev/null) || node=""
	[ -n "$node" ] && [ -b "$node" ] || {
		echo "wloop_start: $link resolves to no block device ('$node')" >&2
		return 1
	}
	{ read -r cur <"/sys/block/${node##*/}/uuid"; } 2>/dev/null || cur=""
	[ "$cur" = "$uuid" ] || {
		echo "wloop_start: /sys/block/${node##*/}/uuid reads '$cur'," \
			"not $uuid" >&2
		return 1
	}
	[ -s "$src" ] || {
		echo "wloop_start: no pattern file $src" >&2
		return 1
	}
	pid=$(lane_detach wloop bash "$0" wloop_run "$WLOOP_DIR" "$node" "$uuid" \
		"$src" "$slots" "$secs") || pid=""
	echo "$pid" >"$WLOOP_DIR/pid"
	sleep 0.5
	kill -0 "$pid" 2>/dev/null || {
		echo "wloop_start: the loop exited at once; run.err:" >&2
		tail -n 20 "$ROLE_DIR/wloop.log" >&2
		return 1
	}
	printf 'wloop=started pid=%s node=%s\n' "$pid" "$node"
	return 0
}

# wloop_run is the loop itself, started DETACHED by wloop_start under the
# launcher's name wloop, the mark by which wloop_stop's fallback sweep
# (kill_named) finds it.
wloop_run() { # <dir> <node> <uuid> <pattern file> <slots> <secs>
	local dir=$1 node=$2 uuid=$3 src=$4 slots=$5 secs=$6
	local name=${2##*/} i=0 slot t0 t1 rc cur end
	end=$((SECONDS + secs))
	while [ -d "$dir" ] && [ ! -e "$dir/stop" ] && [ "$SECONDS" -lt "$end" ]; do
		slot=$((i % slots))
		cur=""
		{ read -r cur <"/sys/block/$name/uuid"; } 2>/dev/null
		t0=${EPOCHREALTIME/[.,]/}
		if [ -b "$node" ] && [ "$cur" = "$uuid" ]; then
			dd if="$src" of="$node" bs=4096 count=1 skip="$slot" seek="$slot" \
				conv=fsync,nocreat status=none 2>>"$dir/dd.err"
			rc=$?
		else
			rc=nodev
		fi
		t1=${EPOCHREALTIME/[.,]/}
		if [ "$rc" = 0 ]; then
			echo "ok $i $slot $t0 $t1" >>"$dir/log"
		else
			echo "fail $i $slot $t0 $t1 rc=$rc" >>"$dir/log"
		fi
		i=$((i + 1))
		sleep 0.05
	done
	echo "$i" >"$dir/exit" 2>/dev/null
	return 0
}

# wloop_stat prints one summary line and then, when any write failed, the
# first failures and the tail of dd's stderr: `ok=N fail=M max_write_ms=X
# idle_ms=Y running=yes|no`. max_write_ms is the longest single write — the
# stall, since one dd is queued through all of it — and idle_ms is how long
# ago the last write finished, which grows while one is queued.
wloop_stat() {
	local pid running=no now
	[ -d "$WLOOP_DIR" ] || {
		echo "wloop=absent"
		return 0
	}
	pid=$(cat "$WLOOP_DIR/pid" 2>/dev/null) || pid=""
	case "$pid" in
	'' | *[!0-9]*) ;;
	*) kill -0 "$pid" 2>/dev/null && running=yes ;;
	esac
	now=${EPOCHREALTIME/[.,]/}
	{ cat "$WLOOP_DIR/log" 2>/dev/null; } | awk -v now="$now" -v running="$running" '
		$1 == "ok" { ok++ }
		$1 == "fail" {
			fail++
			if (fail <= 5) bad[fail] = $0
		}
		$1 == "ok" || $1 == "fail" {
			d = $5 - $4
			if (d > max) max = d
			last = $5
		}
		END {
			idle = (last > 0) ? (now - last) / 1000 : -1
			printf "ok=%d fail=%d max_write_ms=%d idle_ms=%d running=%s\n",
				ok, fail, max / 1000, idle, running
			for (i = 1; i <= fail && i <= 5; i++) print "wloop_fail: " bad[i]
		}'
	if [ -s "$WLOOP_DIR/dd.err" ]; then
		tail -n 5 "$WLOOP_DIR/dd.err" | sed 's/^/wloop_dd: /'
	fi
	return 0
}

# wloop_stop asks the loop to stop and waits for it, and kills it when the
# wait runs out: a write queued in the kernel holds the loop until the device
# serves IO again, and the dd itself may then stay behind in D state (E2E7)
# whatever is done to the loop. The fallback sweep (kill_named) reaches a
# loop whose pid file is gone, by the suite's mark, never by a pattern
# (rule 3).
wloop_stop() { # [secs]
	local secs=${1:-30} pid="" i
	if [ ! -d "$WLOOP_DIR" ]; then
		kill_named wloop
		echo "wloop=absent"
		return 0
	fi
	: >"$WLOOP_DIR/stop"
	pid=$(cat "$WLOOP_DIR/pid" 2>/dev/null) || pid=""
	case "$pid" in
	'' | *[!0-9]*) pid="" ;;
	esac
	for ((i = 0; i < secs * 4; i++)); do
		[ -e "$WLOOP_DIR/exit" ] && break
		if [ -z "$pid" ] || ! kill -0 "$pid" 2>/dev/null; then
			break
		fi
		sleep 0.25
	done
	if [ -e "$WLOOP_DIR/exit" ]; then
		echo "wloop=stopped"
		return 0
	fi
	if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
		kill -TERM "$pid" 2>/dev/null
		sleep 1
		kill -KILL "$pid" 2>/dev/null
		kill_named wloop
		echo "wloop=killed"
		return 0
	fi
	kill_named wloop
	echo "wloop=gone"
	return 0
}

# --- a fence writer of fio on host0, which no case starts ---------------------
#
# fio writes one thin device in order: one 4 KiB write in flight, each opened
# O_DIRECT and O_SYNC, so a write returns only once it is durable — one
# operation, with no separate flush whose failure would leave a written block
# in doubt — at a fixed rate, with fio's own verify (crc32c over each block,
# stamped with its offset) and its verify state saved when the job stops, at
# a write error too. fwrite_verify then reads back every block that saved
# state says completed, the first failed write's own block as zeros or that
# write's own bytes, and the rest of the range after it as zeros. Everything
# lives in $FWRITE_DIR, which host_cleanup's fwrite_stop removes. The cutoff
# case's fence writer is host1's dnvtest_io, so no verb here but fwrite_stop
# is called.
FWRITE_DIR="$WORK/fwrite"

# fwrite_start starts fio DETACHED (fwrite_run) on the device of <uuid> and
# answers once it runs: `fwrite=started pid=<pid> node=<node>`.
fwrite_start() { # <uuid> <range bytes> <iops>
	local uuid=$1 range=$2 iops=$3 link node pid
	fwrite_stop >/dev/null
	mkdir -p "$FWRITE_DIR" || return 1
	link="/dev/disk/by-id/nvme-uuid.$uuid"
	node=$(readlink -f "$link" 2>/dev/null) || node=""
	[ -n "$node" ] && [ -b "$node" ] || {
		echo "fwrite_start: $link resolves to no block device ('$node')" >&2
		return 1
	}
	pid=$(lane_detach fwrite bash "$0" fwrite_run "$FWRITE_DIR" "$node" \
		"$range" "$iops") || pid=""
	echo "$pid" >"$FWRITE_DIR/pid"
	sleep 1
	if [ -e "$FWRITE_DIR/rc" ] || ! kill -0 "$pid" 2>/dev/null; then
		echo "fwrite_start: fio exited at once:" >&2
		tail -n 20 "$FWRITE_DIR/write.out" "$ROLE_DIR/fwrite.log" >&2
		return 1
	fi
	printf 'fwrite=started pid=%s node=%s\n' "$pid" "$node"
	return 0
}

# fwrite_run is the writer itself, started by fwrite_start: fio in
# $FWRITE_DIR, where it saves its verify state, and fio's exit code in rc.
fwrite_run() { # <dir> <node> <range bytes> <iops>
	local dir=$1 node=$2 range=$3 iops=$4 rc=0
	cd "$dir" || return 1
	fio --name=fence --filename="$node" --rw=write --bs=4k --size="$range" \
		--ioengine=psync --iodepth=1 --direct=1 --sync=1 \
		--rate_iops="$iops" --verify=crc32c --do_verify=0 \
		--verify_state_save=1 --continue_on_error=none \
		>"$dir/write.out" 2>&1 || rc=$?
	echo "$rc" >"$dir/rc"
	return 0
}

# fwrite_stat answers `running=yes|no rc=<fio's exit code, or none>
# failed_offset=<byte offset of the first failed write, or none>
# issued=<writes fio issued, or none>`, then the tail of fio's output when it
# has stopped.
fwrite_stat() {
	local pid running=no rc=none off issued
	[ -d "$FWRITE_DIR" ] || {
		echo "fwrite=absent"
		return 0
	}
	pid=$(cat "$FWRITE_DIR/pid" 2>/dev/null) || pid=""
	case "$pid" in
	'' | *[!0-9]*) ;;
	*) kill -0 "$pid" 2>/dev/null && running=yes ;;
	esac
	[ -e "$FWRITE_DIR/rc" ] && rc=$(cat "$FWRITE_DIR/rc" 2>/dev/null)
	off=$(sed -n 's/.*io_u error.* write offset=\([0-9][0-9]*\).*/\1/p' \
		"$FWRITE_DIR/write.out" 2>/dev/null | head -n 1)
	issued=$(sed -n 's/.*issued rwts: total=[0-9]*,\([0-9][0-9]*\),.*/\1/p' \
		"$FWRITE_DIR/write.out" 2>/dev/null | head -n 1)
	printf 'running=%s rc=%s failed_offset=%s issued=%s\n' "$running" \
		"${rc:-none}" "${off:-none}" "${issued:-none}"
	if [ "$running" = no ]; then
		tail -n 12 "$FWRITE_DIR/write.out" 2>/dev/null
	fi
	return 0
}

# fwrite_verify reads back, through whatever path host0 now holds, every
# write the writer saw succeed — the bytes before <failed offset> — with
# fio's verify (verify_only, and the saved state, verify_state_load); reads
# the failed write's own 4 KiB block, which may hold zeros or, as a write an
# error was reported for may still have landed, that write's own bytes,
# told by fio's verify header at its start (the magic `ca ac` and, at byte
# 16, the block's offset as a little-endian 64-bit number); and checks that
# the range reads zeros from the next block to its end, with cmp against
# /dev/zero. The verify's size is <failed offset>: fio's saved state reads
# one block past the last write it completed (fio 3.41 does so with no
# error at all), which here is the failed write's block, which the header
# read judges. It answers `verify_rc=<n> verified_bytes=<n>
# failed_block=zeros|landed|other|failed zeros=ok|differ|failed`, then the
# tail of the verify's errors.
fwrite_verify() { # <uuid> <range bytes> <failed offset>
	local uuid=$1 range=$2 off=$3 node vrc=0 bytes zeros=ok blk="" want
	local failed_block
	node=$(readlink -f "/dev/disk/by-id/nvme-uuid.$uuid" 2>/dev/null) || node=""
	[ -n "$node" ] && [ -b "$node" ] || {
		echo "fwrite_verify: no block device for $uuid ('$node')" >&2
		return 1
	}
	cd "$FWRITE_DIR" || return 1
	fio --name=fence --filename="$node" --rw=write --bs=4k --size="$off" \
		--ioengine=psync --iodepth=1 --direct=1 --verify=crc32c \
		--verify_only=1 --verify_state_load=1 --output-format=json \
		>"$FWRITE_DIR/verify.json" 2>"$FWRITE_DIR/verify.err" || vrc=$?
	bytes=$(awk '/"read"[[:space:]]*:/ { r = 1 }
		r && /"io_bytes"/ { gsub(/[^0-9]/, ""); print; exit }' \
		"$FWRITE_DIR/verify.json")
	sync
	echo 3 >/proc/sys/vm/drop_caches
	if cmp -s -i "$off:0" -n 4096 "$node" /dev/zero; then
		failed_block=zeros
	else
		case $? in
		1)
			blk=$(dd if="$node" bs=4096 skip="$((off / 4096))" count=1 \
				status=none 2>/dev/null | od -A n -t x1 -N 24 -v |
				tr -d ' \n') || blk=""
			want=$(printf '%016x' "$off" | sed 's/../& /g' |
				awk '{for (i = NF; i > 0; i--) printf "%s", $i}')
			if [ "${blk:0:4}" = caac ] && [ "${blk:32:16}" = "$want" ]; then
				failed_block=landed
			elif [ -n "$blk" ]; then
				failed_block=other
			else
				failed_block=failed
			fi
			;;
		*) failed_block=failed ;;
		esac
	fi
	if cmp -s -i "$((off + 4096)):0" -n "$((range - off - 4096))" "$node" \
		/dev/zero; then
		zeros=ok
	else
		case $? in
		1) zeros=differ ;;
		*) zeros=failed ;;
		esac
	fi
	printf 'verify_rc=%s verified_bytes=%s failed_block=%s zeros=%s\n' \
		"$vrc" "${bytes:-none}" "$failed_block" "$zeros"
	tail -n 5 "$FWRITE_DIR/verify.err" 2>/dev/null
	return 0
}

# fwrite_verify_range reads back, with fio's verify and the writer's saved
# state, the first <bytes> of a range the writer wrote whole, as fwrite_verify
# reads the part before a failed write: `verify_rc=<n> verified_bytes=<n>`,
# then the tail of the verify's errors. No case calls it: the upgrade case's
# writer is host1's verified load.
fwrite_verify_range() { # <uuid> <bytes>
	local node vrc=0 bytes
	node=$(readlink -f "/dev/disk/by-id/nvme-uuid.$1" 2>/dev/null) || node=""
	[ -n "$node" ] && [ -b "$node" ] || {
		echo "fwrite_verify_range: no block device for $1 ('$node')" >&2
		return 1
	}
	cd "$FWRITE_DIR" || return 1
	fio --name=fence --filename="$node" --rw=write --bs=4k --size="$2" \
		--ioengine=psync --iodepth=1 --direct=1 --verify=crc32c \
		--verify_only=1 --verify_state_load=1 --output-format=json \
		>"$FWRITE_DIR/verify.json" 2>"$FWRITE_DIR/verify.err" || vrc=$?
	bytes=$(awk '/"read"[[:space:]]*:/ { r = 1 }
		r && /"io_bytes"/ { gsub(/[^0-9]/, ""); print; exit }' \
		"$FWRITE_DIR/verify.json")
	printf 'verify_rc=%s verified_bytes=%s\n' "$vrc" "${bytes:-none}"
	tail -n 5 "$FWRITE_DIR/verify.err" 2>/dev/null
	return 0
}

# fwrite_stop ends a writer still running and removes $FWRITE_DIR:
# `fwrite=stopped|absent`. A write queued in the kernel can keep fio in D
# state until the device answers (E2E7); the kill is sent all the same.
fwrite_stop() {
	local pid
	if [ -d "$FWRITE_DIR" ]; then
		pid=$(cat "$FWRITE_DIR/pid" 2>/dev/null) || pid=""
		case "$pid" in
		'' | *[!0-9]*) ;;
		*) kill -KILL "$pid" 2>/dev/null ;;
		esac
	fi
	kill_named fwrite
	if [ -d "$FWRITE_DIR" ]; then
		rm -rf "$FWRITE_DIR"
		echo "fwrite=stopped"
	else
		echo "fwrite=absent"
	fi
	return 0
}

# --- fio stamps on host0, which no case writes ------------------------------
#
# A stamp is data fio writes with its own verify headers: crc32c over every
# 4 KiB, each 4 KiB stamped with its own offset, so a later read through any
# device that keeps the offsets, the volume written or a clone of it, checks
# every block's place and content. Each verb runs fio once and waits for it:
# direct IO, one request of <bs> bytes in flight, from the device's start or
# from an <offset> stamp_write is given, with no saved verify state (the
# write is whole or the stage fails). The verify is the same job with
# verify_only, the same job name and options giving every block the same
# verify header, and must read the whole size back; stamp_verify takes no
# offset, so it checks only a stamp written from the device's start, as the
# verify header of each block carries its offset. Both run in $STAMP_DIR,
# which each verb removes when fio is done and host_cleanup's stamp_stop
# removes too. The copy case's stamps are host1's (ca_h1_stamp, ops.sh), so
# no verb here but stamp_stop is called.
STAMP_DIR="$WORK/stamp"

# stamp_fio <write|verify> <node> <size bytes> <bs bytes> [offset bytes]
# runs the job over <size> bytes from <offset>, the device's start when left
# out, and answers `rc=<fio's exit code> bytes=<io_bytes of the job's write
# or read side, or none>`, then the tail of fio's errors. The write leaves
# out fio's verify phase (do_verify=0); the verify keeps it, as verify_only
# runs that phase alone and do_verify=0 would skip it, reading nothing.
stamp_fio() {
	local mode=$1 node=$2 size=$3 bs=$4 offset=${5:-0} rc=0 side=write bytes
	local -a extra=(--do_verify=0)
	if [ "$mode" = verify ]; then
		extra=(--verify_only=1)
		side="read"
	fi
	[ "$offset" = 0 ] || extra+=(--offset="$offset")
	rm -rf "$STAMP_DIR"
	mkdir -p "$STAMP_DIR" || return 1
	(
		cd "$STAMP_DIR" || exit 1
		fio --name=stamp --filename="$node" --rw=write --bs="$bs" \
			--size="$size" --ioengine=psync --iodepth=1 --direct=1 \
			--verify=crc32c --verify_interval=4096 \
			--verify_state_save=0 "${extra[@]}" --output-format=json \
			>"$STAMP_DIR/out.json" 2>"$STAMP_DIR/err"
	) || rc=$?
	bytes=$(awk -v side="\"$side\"" '
		$0 ~ side "[[:space:]]*:" { r = 1 }
		r && /"io_bytes"/ { gsub(/[^0-9]/, ""); print; exit }' \
		"$STAMP_DIR/out.json" 2>/dev/null)
	printf 'rc=%s bytes=%s\n' "$rc" "${bytes:-none}"
	tail -n 5 "$STAMP_DIR/err" 2>/dev/null
	rm -rf "$STAMP_DIR"
	return 0
}

# stamp_node <uuid> prints the block device the namespace's uuid link names.
stamp_node() {
	local link="/dev/disk/by-id/nvme-uuid.$1" node
	node=$(readlink -f "$link" 2>/dev/null) || node=""
	if [ -z "$node" ] || [ ! -b "$node" ]; then
		echo "stamp: $link resolves to no block device ('$node')" >&2
		return 1
	fi
	echo "$node"
}

# stamp_write <uuid> <size bytes> <bs bytes> [offset bytes] stamps <size>
# bytes of the namespace whose uuid is <uuid> from <offset>, its first <size>
# bytes when left out: `stamp=written rc=<n> bytes=<n>`.
stamp_write() {
	local node out
	node=$(stamp_node "$1") || return 1
	out=$(stamp_fio write "$node" "$2" "$3" "${4:-0}") || return 1
	echo "stamp=written $out"
}

# stamp_verify <uuid> <size bytes> <bs bytes> reads the first <size> bytes of
# the namespace back with fio's verify: `stamp=verified rc=<n> bytes=<n>`.
# It reads through the namespace's own device, with no cache.
stamp_verify() {
	local node out
	node=$(stamp_node "$1") || return 1
	out=$(stamp_fio verify "$node" "$2" "$3") || return 1
	echo "stamp=verified $out"
}

# stamp_zeros <uuid> <from bytes> <to bytes> reads the namespace's bytes from
# <from> to <to> after a cache drop and answers `zeros=ok|differ|failed`, cmp
# against /dev/zero as fwrite_verify reads its tail.
stamp_zeros() {
	local node
	node=$(stamp_node "$1") || return 1
	sync
	echo 3 >/proc/sys/vm/drop_caches
	if cmp -s -i "$2:0" -n "$(($3 - $2))" "$node" /dev/zero; then
		echo "zeros=ok"
	else
		case $? in
		1) echo "zeros=differ" ;;
		*) echo "zeros=failed" ;;
		esac
	fi
	return 0
}

# stamp_stop ends a stamp's fio a failed run left and removes $STAMP_DIR:
# `stamp=stopped|absent`. A fio in D state stays until its device answers
# (E2E7); the kill is sent all the same.
stamp_stop() {
	kill_named v-stamp_write v-stamp_verify v-stamp_zeros
	if [ -d "$STAMP_DIR" ]; then
		rm -rf "$STAMP_DIR"
		echo "stamp=stopped"
	else
		echo "stamp=absent"
	fi
	return 0
}

# --- the stamped writer across a procedure, on host0 ---------------------------
#
# fio writes the range of a namespace of its own in passes, one fio run a
# pass: random writes of 4 KiB to 1 MiB, most of them small, eight in
# flight, with direct IO, at a fixed rate, over the whole range once, as fio's
# random map takes every block of the range once a pass; then fio's verify
# reads the range back, each 4 KiB block checked for its offset, its checksum
# and the seed of the write that put it there, so a write that was lost and
# a block an earlier pass left both fail the pass. Each pass draws its own
# order and seeds (its number is its seed). The runner starts a pass until
# its stop file appears, SWRITE_PASSES have run or SWRITE_MAX_SECS have gone
# by since it started, the last two outliving a passing run, and stops at
# the first pass that fails; its verify state is saved, as
# the fence writer's is. swrite_stop waits for the pass in hand to end, so
# the range ends as one pass wrote it, and swrite_verify then reads it whole
# once more with that pass's seeds, a read after the procedure whatever the
# pass's timing. swrite_fill writes the range whole first, in order, so
# every block a pass overwrites is mapped: a lost overwrite is then a lost
# acknowledged write and not a lost new block. Everything lives in
# $SWRITE_DIR, which host_cleanup's swrite_kill removes.
SWRITE_DIR="$WORK/swrite"
SWRITE_PASSES=400
SWRITE_MAX_SECS=1800
SWRITE_BSSPLIT="4k/50:64k/30:1m/20"

# swrite_fio <node> <range bytes> <pass> <fio args…> is one pass's job; the
# fill is pass 0, written in order in 1 MiB requests. A verify of a pass
# names the same pass, which gives it the same order and seeds.
swrite_fio() {
	local node=$1 range=$2 pass=$3
	shift 3
	if [ "$pass" = 0 ]; then
		fio --name=swrite --filename="$node" --rw=write --bs=1m \
			--size="$range" --ioengine=libaio --iodepth=8 --direct=1 \
			--randseed=0 --verify=crc32c --verify_interval=4096 \
			--continue_on_error=none "$@"
	else
		fio --name=swrite --filename="$node" --rw=randwrite \
			--bssplit="$SWRITE_BSSPLIT" --size="$range" \
			--ioengine=libaio --iodepth=8 --direct=1 --randseed="$pass" \
			--verify=crc32c --verify_interval=4096 \
			--continue_on_error=none "$@"
	fi
}

# swrite_json_sum <json file> prints "<write io_bytes> <read io_bytes>
# <largest write latency in ms> <error>" of the job fio's JSON output holds,
# or "none none none none" for a file that does not parse.
swrite_json_sum() {
	python3 - "$1" <<'PYEOF' 2>/dev/null || echo "none none none none"
import json, sys
try:
    with open(sys.argv[1]) as f:
        txt = f.read()
    doc = json.loads(txt[txt.index("{"):])
    job = doc["jobs"][0]
    w, r = job["write"], job["read"]
    wmax = w.get("lat_ns", {}).get("max", 0) / 1e6
    print(w["io_bytes"], r["io_bytes"], "%.0f" % wmax, job.get("error", 0))
except Exception:
    print("none none none none")
PYEOF
}

# swrite_node <uuid> prints the block device of the namespace's uuid link.
swrite_node() {
	local link="/dev/disk/by-id/nvme-uuid.$1" node
	node=$(readlink -f "$link" 2>/dev/null) || node=""
	if [ -z "$node" ] || [ ! -b "$node" ]; then
		echo "swrite: $link resolves to no block device ('$node')" >&2
		return 1
	fi
	echo "$node"
}

# swrite_fill <uuid> <range bytes> writes the range whole, in order, and
# reads it back (pass 0), in the foreground: `swrite=filled rc=<n>
# wbytes=<n> rbytes=<n>`.
swrite_fill() {
	local node rc=0
	node=$(swrite_node "$1") || return 1
	swrite_kill >/dev/null
	mkdir -p "$SWRITE_DIR" || return 1
	(
		cd "$SWRITE_DIR" || exit 1
		swrite_fio "$node" "$2" 0 --do_verify=1 --output-format=json \
			--output="$SWRITE_DIR/fill.json" 2>"$SWRITE_DIR/fill.err"
	) || rc=$?
	echo 0 >"$SWRITE_DIR/last"
	# shellcheck disable=SC2046 # the numbers, one word each
	set -- $(swrite_json_sum "$SWRITE_DIR/fill.json")
	printf 'swrite=filled rc=%s wbytes=%s rbytes=%s\n' "$rc" "$1" "$2"
	tail -n 5 "$SWRITE_DIR/fill.err" 2>/dev/null
	return 0
}

# swrite_start <uuid> <range bytes> <rate bytes/s> starts the runner
# DETACHED (swrite_run) and answers once it runs: `swrite=started pid=<pid>
# node=<node>`. swrite_fill must have run.
swrite_start() {
	local node pid
	node=$(swrite_node "$1") || return 1
	[ -e "$SWRITE_DIR/last" ] || {
		echo "swrite_start: the range was never filled (swrite_fill)" >&2
		return 1
	}
	rm -f "$SWRITE_DIR/stop" "$SWRITE_DIR/rc" "$SWRITE_DIR/passes"
	pid=$(lane_detach swrite bash "$0" swrite_run "$SWRITE_DIR" "$node" \
		"$2" "$3") || pid=""
	echo "$pid" >"$SWRITE_DIR/pid"
	sleep 1
	if [ -e "$SWRITE_DIR/rc" ] || ! kill -0 "$pid" 2>/dev/null; then
		echo "swrite_start: the runner exited at once:" >&2
		tail -n 20 "$SWRITE_DIR/passes" "$SWRITE_DIR/pass.err" \
			"$ROLE_DIR/swrite.log" >&2 2>/dev/null
		return 1
	fi
	printf 'swrite=started pid=%s node=%s\n' "$pid" "$node"
	return 0
}

# swrite_run is the runner: one pass after the other, each logged in passes
# as "start <pass> <epoch>" and "end <pass> <rc> <write bytes> <read bytes>
# <largest write ms> <error> <epoch>", its number in last once it passed,
# and the failed pass's output kept as failed.json and failed.err.
swrite_run() { # <dir> <node> <range bytes> <rate bytes/s>
	local dir=$1 node=$2 range=$3 rate=$4 k rc end=$((SECONDS + SWRITE_MAX_SECS))
	cd "$dir" || return 1
	for ((k = 1; k <= SWRITE_PASSES; k++)); do
		[ -e "$dir/stop" ] && break
		[ "$SECONDS" -lt "$end" ] || break
		echo "start $k $(date +%s.%N)" >>"$dir/passes"
		rc=0
		swrite_fio "$node" "$range" "$k" --rate=,"$rate" --do_verify=1 \
			--verify_state_save=1 --output-format=json \
			--output="$dir/pass.json" 2>"$dir/pass.err" || rc=$?
		echo "end $k $rc $(swrite_json_sum "$dir/pass.json") $(date +%s.%N)" \
			>>"$dir/passes"
		if [ "$rc" != 0 ]; then
			cp "$dir/pass.json" "$dir/failed.json" 2>/dev/null
			cp "$dir/pass.err" "$dir/failed.err" 2>/dev/null
			break
		fi
		echo "$k" >"$dir/last"
	done
	echo "done" >"$dir/rc"
	return 0
}

# swrite_stat answers `running=yes|no passed=<passes that passed>
# last=<the last pass that passed> failed=<the pass that failed, or none>
# stop=yes|no wmax_ms=<the largest write latency of any pass>`, then the
# tail of the passes log and, for a failed pass, its errors.
swrite_stat() {
	local pid running=no passed failed last stop=no wmax
	[ -d "$SWRITE_DIR" ] || {
		echo "swrite=absent"
		return 0
	}
	pid=$(cat "$SWRITE_DIR/pid" 2>/dev/null) || pid=""
	case "$pid" in
	'' | *[!0-9]*) ;;
	*) kill -0 "$pid" 2>/dev/null && [ ! -e "$SWRITE_DIR/rc" ] && running=yes ;;
	esac
	[ -e "$SWRITE_DIR/stop" ] && stop=yes
	passed=$(awk '$1 == "end" && $3 == 0 { n++ } END { print n + 0 }' \
		"$SWRITE_DIR/passes" 2>/dev/null)
	failed=$(awk '$1 == "end" && $3 != 0 { print $2; exit }' \
		"$SWRITE_DIR/passes" 2>/dev/null)
	wmax=$(awk '$1 == "end" && $6 ~ /^[0-9]+$/ && $6 > m { m = $6 }
		END { print m + 0 }' "$SWRITE_DIR/passes" 2>/dev/null)
	last=$(cat "$SWRITE_DIR/last" 2>/dev/null)
	printf 'running=%s passed=%s last=%s failed=%s stop=%s wmax_ms=%s\n' \
		"$running" "${passed:-0}" "${last:-none}" "${failed:-none}" \
		"$stop" "${wmax:-0}"
	tail -n 6 "$SWRITE_DIR/passes" 2>/dev/null
	if [ -n "$failed" ]; then
		tail -n 12 "$SWRITE_DIR/failed.err" 2>/dev/null
	fi
	return 0
}

# swrite_stop <secs> asks the runner to start no more passes and waits up to
# <secs> for the pass in hand to end: `swrite=stopped` then swrite_stat's
# answer, or `swrite=wedged` when it did not end, which leaves it running
# for the failure dump.
swrite_stop() {
	local t
	[ -d "$SWRITE_DIR" ] || {
		echo "swrite=absent"
		return 0
	}
	touch "$SWRITE_DIR/stop"
	for ((t = 0; t < $1; t++)); do
		[ -e "$SWRITE_DIR/rc" ] && break
		sleep 1
	done
	if [ -e "$SWRITE_DIR/rc" ]; then
		echo "swrite=stopped"
	else
		echo "swrite=wedged"
	fi
	swrite_stat
	return 0
}

# swrite_halt asks the runner to start no more passes and returns at once:
# `swrite=halted|absent`. No part calls it (host_cleanup's swrite_kill ends
# the writer).
swrite_halt() {
	if [ -d "$SWRITE_DIR" ]; then
		touch "$SWRITE_DIR/stop"
		echo "swrite=halted"
	else
		echo "swrite=absent"
	fi
	return 0
}

# swrite_verify <uuid> <range bytes> reads the range back with the verify of
# the last pass that passed (the fill's when none did), fio's verify_only
# with the header seed check that verify_only leaves off by default:
# `swrite=verified rc=<n> rbytes=<n> pass=<n> bad=<lines fio printed for a
# bad block>`, then the tail of its errors. fio stops at the first block that
# does not read back as the pass wrote it (`--continue_on_error=none`), so a
# non-zero rc means that at least one block is bad, and bad counts only the
# blocks named before fio stopped.
swrite_verify() {
	local node last rc=0 bad
	node=$(swrite_node "$1") || return 1
	last=$(cat "$SWRITE_DIR/last" 2>/dev/null) || last=""
	case "$last" in
	'' | *[!0-9]*)
		echo "swrite_verify: no pass of the range is recorded" >&2
		return 1
		;;
	esac
	(
		cd "$SWRITE_DIR" || exit 1
		swrite_fio "$node" "$2" "$last" --verify_only=1 \
			--verify_header_seed=1 --output-format=json \
			--output="$SWRITE_DIR/verify.json" 2>"$SWRITE_DIR/verify.err"
	) || rc=$?
	bad=$(grep -cE '^verify: bad|: verify failed at file' \
		"$SWRITE_DIR/verify.err" 2>/dev/null || true)
	# shellcheck disable=SC2046 # the numbers, one word each
	set -- $(swrite_json_sum "$SWRITE_DIR/verify.json")
	printf 'swrite=verified rc=%s rbytes=%s pass=%s bad=%s\n' "$rc" "$2" \
		"$last" "${bad:-0}"
	tail -n 5 "$SWRITE_DIR/verify.err" 2>/dev/null
	return 0
}

# swrite_kill ends every process of the writer and removes $SWRITE_DIR:
# `swrite=killed|absent`. A fio in D state stays until its device answers
# (E2E7); the kill is sent all the same.
swrite_kill() {
	local pid
	if [ -d "$SWRITE_DIR" ]; then
		pid=$(cat "$SWRITE_DIR/pid" 2>/dev/null) || pid=""
		case "$pid" in
		'' | *[!0-9]*) ;;
		*) kill -KILL "$pid" 2>/dev/null ;;
		esac
	fi
	kill_named swrite v-swrite_fill v-swrite_verify
	if [ -d "$SWRITE_DIR" ]; then
		rm -rf "$SWRITE_DIR"
		echo "swrite=killed"
	else
		echo "swrite=absent"
	fi
	return 0
}

# --- the writer to new blocks of the react case's flush and cut stages, on host0
#
# A python writer of the suite's own, not fio, as fio's latency logs carry
# no fsync: <jobs> threads at once, each in a region of its own, each
# writing 4 KiB blocks with direct IO at a fixed rate, every write <stride>
# bytes after the last, so that each lands in a pool block no write mapped
# before, and, with <fsync> 1, following each write with an fsync of the
# device, which it times: the fsync sends no flush, as every volume dnv
# exports reports no volatile write cache (architecture.md, The write
# cache). Each block carries a header: the bytes ca ac, then at byte 16 its
# offset as a little-endian 64-bit number, its write's number and its job's,
# the rest random. Each job logs every operation with the times this host read
# around it: "w <n> <offset> <issued> <written> <synced>" (synced "-" with
# no fsync), and on a failure "e <n> <offset> <issued> <failed> write|fsync
# <errno>", after which the job stops, as fio's would. fsync_judge then reads
# each logged block back and tells which writes' fsyncs had completed before
# the fault, which write or fsync was in flight then, and which came after:
# for the react case's kill of the primary's node and the cutoff case's cut
# from the disk nodes by the span the fault lies in, which the driver reads
# on the lane's clock, this host's, and for the group cut from the log
# alone, by the stall the cut made. Everything lives in $FSYNC_DIR, which
# host_cleanup's fsync_kill removes.
FSYNC_DIR="$WORK/fsync"
# How long fsync_watch_run's watch runs at most, and how many of its tries in
# a row must go unanswered to end it (no case starts the watch).
FSYNC_WATCH_SECS=60
FSYNC_WATCH_MISSES=4

# fsync_start <uuid> <jobs> <writes a job> <stride bytes> <iops a job>
# [<fsync 1|0|dsync> [<offset bytes>]] starts the writer DETACHED (fsync_run):
# `fsync=started pid=<pid> node=<node>`. With <fsync> 0 the writes take no
# fsync: each is durable once it completes, its block's mapping with it, as
# every write a host sees acknowledged is (architecture.md, The write
# cache), which is the writer of the react case's group cut; with dsync each
# write goes out with O_DSYNC and takes no fsync, so it completes only once
# it is durable; <offset> is where the first job's region starts.
fsync_start() {
	local node pid
	node=$(swrite_node "$1") || return 1
	fsync_kill >/dev/null
	mkdir -p "$FSYNC_DIR" || return 1
	pid=$(lane_detach fsync bash "$0" fsync_run "$FSYNC_DIR" "$node" "$2" \
		"$3" "$4" "$5" "${6:-1}" "${7:-0}") || pid=""
	echo "$pid" >"$FSYNC_DIR/pid"
	sleep 1
	if [ "$(cat "$FSYNC_DIR/rc" 2>/dev/null || echo 0)" != 0 ] ||
		{ [ ! -e "$FSYNC_DIR/rc" ] && ! kill -0 "$pid" 2>/dev/null; }; then
		echo "fsync_start: the writer failed at once:" >&2
		tail -n 20 "$FSYNC_DIR/err" "$ROLE_DIR/fsync.log" >&2 2>/dev/null
		return 1
	fi
	printf 'fsync=started pid=%s node=%s\n' "$pid" "$node"
	return 0
}

# fsync_run is the writer itself, its job logs w.<job>.log in $FSYNC_DIR,
# its exit code in rc: 0 when every job wrote all its blocks, 1 when one
# stopped at a failure.
fsync_run() { # <dir> <node> <jobs> <writes a job> <stride> <iops a job> <fsync 1|0|dsync> <offset>
	local dir=$1 rc=0
	cd "$dir" || return 1
	python3 - fsyncw "$@" 2>"$dir/err" <<'PYEOF' || rc=$?
import mmap, os, sys, threading, time
d, node = sys.argv[2], sys.argv[3]
jobs, n, stride = int(sys.argv[4]), int(sys.argv[5]), int(sys.argv[6])
iops, sync, off0 = float(sys.argv[7]), sys.argv[8] == "1", int(sys.argv[9])
flags = os.O_WRONLY | os.O_DIRECT | (os.O_DSYNC if sys.argv[8] == "dsync" else 0)
failed = []

def job(j):
    fd = os.open(node, flags)
    buf = mmap.mmap(-1, 4096)
    log = open(os.path.join(d, "w.%d.log" % (j + 1)), "w", buffering=1)
    base = off0 + j * n * stride
    t0 = time.time()
    for i in range(n):
        due = t0 + i / iops
        now = time.time()
        if due > now:
            time.sleep(due - now)
        off = base + i * stride
        buf[0:4096] = (b"\xca\xac" + bytes(14) + off.to_bytes(8, "little")
                       + i.to_bytes(4, "little") + j.to_bytes(4, "little")
                       + os.urandom(4064))
        ti = time.time()
        try:
            os.pwritev(fd, [buf], off)
        except OSError as e:
            log.write("e %d %d %.6f %.6f write %d\n" % (i, off, ti, time.time(), e.errno))
            failed.append(j)
            return
        tw = time.time()
        if not sync:
            log.write("w %d %d %.6f %.6f -\n" % (i, off, ti, tw))
            continue
        try:
            os.fsync(fd)
        except OSError as e:
            log.write("e %d %d %.6f %.6f fsync %d\n" % (i, off, ti, time.time(), e.errno))
            failed.append(j)
            return
        log.write("w %d %d %.6f %.6f %.6f\n" % (i, off, ti, tw, time.time()))

ts = [threading.Thread(target=job, args=(j,)) for j in range(jobs)]
for t in ts:
    t.start()
for t in ts:
    t.join()
sys.exit(1 if failed else 0)
PYEOF
	echo "$rc" >"$dir/rc"
	return 0
}

# fsync_progress answers `running=yes|no rc=<the writer's exit code, or
# none> done=<the fewest writes any job has completed>`.
fsync_progress() {
	local pid running=no rc=none low f c
	pid=$(cat "$FSYNC_DIR/pid" 2>/dev/null) || pid=""
	case "$pid" in
	'' | *[!0-9]*) ;;
	*) kill -0 "$pid" 2>/dev/null && [ ! -e "$FSYNC_DIR/rc" ] && running=yes ;;
	esac
	[ -e "$FSYNC_DIR/rc" ] && rc=$(cat "$FSYNC_DIR/rc" 2>/dev/null)
	low=""
	for f in "$FSYNC_DIR"/w.*.log; do
		[ -e "$f" ] || continue
		c=$(grep -c '^w ' "$f" 2>/dev/null || true)
		if [ -z "$low" ] || [ "${c:-0}" -lt "$low" ]; then
			low=${c:-0}
		fi
	done
	printf 'running=%s rc=%s done=%s\n' "$running" "${rc:-none}" "${low:-0}"
	return 0
}

# fsync_watch_start <ip> starts a watch of <ip>'s ssh port, DETACHED
# (fsync_watch_run), and answers once one of its tries was answered:
# `watch=started pid=<pid>`. It goes after fsync_start, whose fsync_kill
# would end it. No case starts it: the react case's kill of the primary's
# node kills the role's processes, which leaves the lane's ssh port
# answering, and its span is the lane clock read before the kill and the
# kill's own instant (react_power_loss).
fsync_watch_start() { # <ip>
	local pid i
	if [ ! -d "$FSYNC_DIR" ]; then
		echo "fsync_watch_start: no writer's folder $FSYNC_DIR" >&2
		return 1
	fi
	rm -f "$FSYNC_DIR/watch.log" "$FSYNC_DIR/watch.rc"
	pid=$(lane_detach fsync_watch bash "$0" fsync_watch_run "$FSYNC_DIR" "$1" \
		"$FSYNC_WATCH_SECS" "$FSYNC_WATCH_MISSES") || pid=""
	echo "$pid" >"$FSYNC_DIR/watch.pid"
	for ((i = 0; i < 50; i++)); do
		if grep -q ' ok$' "$FSYNC_DIR/watch.log" 2>/dev/null; then
			printf 'watch=started pid=%s\n' "$pid"
			return 0
		fi
		sleep 0.1
	done
	echo "fsync_watch_start: no try reached $1:22 in 5 s:" >&2
	tail -n 5 "$FSYNC_DIR/watch.log" "$FSYNC_DIR/watch.err" >&2 2>/dev/null
	return 1
}

# fsync_watch_run is the watch itself: a TCP connect to <ip>'s ssh port every
# 50 ms, each bounded by 0.3 s, logged in watch.log as "<start> <end> ok|no"
# on this host's clock, until <misses> tries in a row are not answered or
# <secs> have passed. A live machine answers a connect at once, so the loss
# of the machine <ip> names lies after the start of the last try answered
# and before the end of the try that ends the watch (fsync_watch_span).
# Several unanswered tries in a row end it, so that a lost try or two do not
# end it, or the span, while the machine still runs; the span stays far
# shorter than the failover, which no write the judge asserts can outrun.
fsync_watch_run() { # <dir> <ip> <secs> <misses>
	python3 - fsyncwatch "$@" >"$1/watch.log" 2>>"$1/watch.err" <<'PYEOF'
import socket, sys, time
ip, secs, misses = sys.argv[3], float(sys.argv[4]), int(sys.argv[5])
end, run = time.time() + secs, 0
while time.time() < end:
    s = time.time()
    try:
        socket.create_connection((ip, 22), timeout=0.3).close()
        r = "ok"
    except OSError:
        r = "no"
    print("%.6f %.6f %s" % (s, time.time(), r), flush=True)
    run = run + 1 if r == "no" else 0
    if run == misses:
        break
    time.sleep(0.05)
PYEOF
	echo "$?" >"$1/watch.rc"
	return 0
}

# fsync_watch_span <secs> waits up to <secs> for the watch to end and answers
# the span the machine's loss lies in, on this host's clock (no part calls
# it): `span=seen lo=<the start of the last try answered before the
# unanswered ones that ended the watch> hi=<the end of the last of them>
# tries=<n>`, or `span=unseen reason=<why> tries=<n>` when the watch did not
# end on FSYNC_WATCH_MISSES unanswered tries in a row or had none answered
# before them.
fsync_watch_span() { # <secs>
	local i
	for ((i = 0; i < $1 * 10; i++)); do
		[ -e "$FSYNC_DIR/watch.rc" ] && break
		sleep 0.1
	done
	python3 - "$FSYNC_DIR/watch.log" "$FSYNC_WATCH_MISSES" <<'PYEOF'
import sys
tries, misses, run = [], int(sys.argv[2]), 0
try:
    for ln in open(sys.argv[1]):
        f = ln.split()
        if len(f) == 3:
            tries.append((float(f[0]), float(f[1]), f[2]))
except OSError:
    pass
for i, t in enumerate(tries):
    run = run + 1 if t[2] == "no" else 0
    if run == misses:
        ok = [x for x in tries[:i + 1 - misses] if x[2] == "ok"]
        if not ok:
            print("span=unseen reason=no_try_answered_first tries=%d" % len(tries))
        else:
            print("span=seen lo=%.6f hi=%.6f tries=%d" % (ok[-1][0], t[1], len(tries)))
        sys.exit(0)
print("span=unseen reason=too_few_unanswered_in_a_row tries=%d" % len(tries))
PYEOF
}

# fsync_judge <uuid> <stall ms> [<span lo> <span hi>] reads every block the
# writer logged back and judges it against the log. Given the span the fault
# lies in, as seconds on this host's clock, each write and its fsync is
# judged by it alone: one that ended before it came before, one that began
# after it came after, and one that overlaps it was in flight, as an fsync in
# flight when its fsync overlaps the span, since the write had then
# completed or may have, and as a write in flight otherwise. A job met the
# fault when its first operation that did not end before the span was in
# flight in it, failed, or waited over <stall ms>, as a job between two
# writes at the fault waits out the failover in its next one; a job whose
# write or fsync failed before the span did not meet it. With no span,
# in each job the first operation that waited
# over <stall ms> is the fault's stall: a write that waited is the write in
# flight then, an fsync that waited the fsync in flight, whose write had
# completed. A failed operation ends its job and counts as failed wherever it
# comes, its line, errno included, printed; with no span, one that comes
# before any such wait is also the job's stall. The writes before it are
# those whose fsync completed (or, without fsync, that completed) before the
# stall; the writes after it came after; a job met the fault when it has a
# stall. Each block is read with direct IO and called held when
# it carries its own header (the bytes ca ac and, at byte 16, its offset),
# lost when it reads zeros, as a pool block no write mapped does, error when
# the read fails, and other otherwise; other counts both. The answer is
# `fsync=judged writes=<n> stalled_jobs=<the jobs that met the fault>
# stall_ms=<the longest wait of the operation each such job met it in>
# before=<n>/<held> inflight_write=<n>/<held> inflight_fsync=<n>/<held>
# after=<n>/<held> failed=<n>/<held> other=<n> max_ms=<the longest write or
# fsync of any job, over the stall or not> after_fsync_median_ms=<the median
# fsync of the writes after the stall or the span, -1 with none>
# rule=span|stall`: an fsync that sends no
# flush takes a few microseconds, one whose flush reaches the disks takes
# more. Then a line for each block
# not held and for each in flight or failed, with the times this host read
# for it.
fsync_judge() { # <uuid> <stall ms> [<span lo> <span hi>]
	local node
	node=$(swrite_node "$1") || return 1
	python3 - "$node" "$FSYNC_DIR" "$2" "${3:-}" "${4:-}" <<'PYEOF'
import glob, mmap, os, sys
node, d, stall = sys.argv[1], sys.argv[2], float(sys.argv[3]) / 1000
span = None
if sys.argv[4] and sys.argv[5]:
    span = (float(sys.argv[4]), float(sys.argv[5]))
fd = os.open(node, os.O_RDONLY | os.O_DIRECT)
buf = mmap.mmap(-1, 4096)
def read(off):
    try:
        os.preadv(fd, [buf], off)
    except OSError:
        return "error"
    b = bytes(buf)
    if b == bytes(4096):
        return "lost"
    if b[0:2] == b"\xca\xac" and int.from_bytes(b[16:24], "little") == off:
        return "held"
    return "other"
cls = {"before": [0, 0], "inflight_write": [0, 0], "inflight_fsync": [0, 0],
       "after": [0, 0], "failed": [0, 0]}
lines, writes, stalled, longest, other, slowest = [], 0, 0, 0.0, 0, 0.0
after_fsync = []
for path in sorted(glob.glob(os.path.join(d, "w.*.log"))):
    ops = []
    for ln in open(path):
        f = ln.split()
        if len(f) >= 6 and f[0] == "w":
            ti, tw = float(f[3]), float(f[4])
            tf = None if f[5] == "-" else float(f[5])
            ops.append(("w", int(f[1]), int(f[2]), ti, tw, tf, ""))
        elif len(f) >= 7 and f[0] == "e":
            ops.append(("e", int(f[1]), int(f[2]), float(f[3]), float(f[4]),
                        None, f[5] + " errno " + f[6]))
    ops.sort(key=lambda o: o[1])
    kinds = []
    if span is None:
        cut, kind = None, None
        for i, (k, seq, off, ti, tw, tf, why) in enumerate(ops):
            if k == "e":
                cut, kind = i, "failed"
                longest = max(longest, tw - ti)
                break
            if tw - ti > stall:
                cut, kind = i, "inflight_write"
                longest = max(longest, tw - ti)
                break
            if tf is not None and tf - tw > stall:
                cut, kind = i, "inflight_fsync"
                longest = max(longest, tf - tw)
                break
        if cut is not None:
            stalled += 1
        for i, (k, seq, off, ti, tw, tf, why) in enumerate(ops):
            if k == "e":
                kinds.append("failed")
            elif cut is None or i < cut:
                kinds.append("before")
            elif i == cut:
                kinds.append(kind)
            else:
                kinds.append("after")
    else:
        lo, hi = span
        for k, seq, off, ti, tw, tf, why in ops:
            if k == "e":
                kinds.append("failed")
            elif (tw if tf is None else tf) < lo:
                kinds.append("before")
            elif ti > hi:
                kinds.append("after")
            elif tf is not None and tw <= hi:
                kinds.append("inflight_fsync")
            else:
                kinds.append("inflight_write")
        for (k, seq, off, ti, tw, tf, why), c in zip(ops, kinds):
            if (tw if tf is None else tf) < lo:
                continue
            wait = max(tw - ti, 0 if tf is None else tf - tw)
            if c != "after" or wait > stall:
                stalled += 1
                longest = max(longest, wait)
            break
    for (k, seq, off, ti, tw, tf, why), c in zip(ops, kinds):
        writes += 1
        slowest = max(slowest, tw - ti, 0 if tf is None else tf - tw)
        if c == "after" and tf is not None:
            after_fsync.append(tf - tw)
        r = read(off)
        cls[c][0] += 1
        if r == "held":
            cls[c][1] += 1
        if r in ("other", "error"):
            other += 1
        if r != "held" or c.startswith("inflight") or c == "failed":
            t = "issued %.3f, written %.3f" % (ti, tw)
            if tf is not None:
                t += ", synced %.3f (the fsync %.0f ms)" % (tf, (tf - tw) * 1000)
            if why:
                t += ", " + why
            lines.append("%s %s: %s offset %d, %s" %
                         (os.path.basename(path), c, r, off, t))
after_fsync.sort()
median = after_fsync[len(after_fsync) // 2] * 1000 if after_fsync else -1
print("fsync=judged writes=%d stalled_jobs=%d stall_ms=%.0f %s other=%d max_ms=%.0f after_fsync_median_ms=%.3f rule=%s" % (
    writes, stalled, longest * 1000,
    " ".join("%s=%d/%d" % (k, v[0], v[1]) for k, v in cls.items()), other,
    slowest * 1000, median, "stall" if span is None else "span"))
for ln in lines:
    print(ln)
PYEOF
}

# fsync_kill ends the writer and the watch, and removes $FSYNC_DIR:
# `fsync=killed|absent`.
fsync_kill() {
	local pid f
	if [ -d "$FSYNC_DIR" ]; then
		for f in pid watch.pid; do
			pid=$(cat "$FSYNC_DIR/$f" 2>/dev/null) || pid=""
			case "$pid" in
			'' | *[!0-9]*) ;;
			*) kill -KILL "$pid" 2>/dev/null ;;
			esac
		done
	fi
	kill_named fsync fsync_watch
	if [ -d "$FSYNC_DIR" ]; then
		rm -rf "$FSYNC_DIR"
		echo "fsync=killed"
	else
		echo "fsync=absent"
	fi
	return 0
}

# --- the ops case's fstrim, on host0 -----------------------------------------
#
# An ext4 file system on a namespace of its own, mounted under $TRIM_DIR:
# trim_mkfs makes and mounts it, with no journal and its tables written at
# once, so nothing writes into it later on its own, and with no discard of
# its own, which leaves the discards to fstrim; trim_fill writes files of
# random bytes, buffered and synced (E2E7); trim_unfill removes them and runs
# fstrim, which sends the free space down as discards; trim_umount takes the
# file system away, as host_cleanup does first.
TRIM_DIR="$WORK/trim"

# trim_mkfs <uuid> answers `trim=mounted dir=<dir>`.
trim_mkfs() {
	local node out
	node=$(swrite_node "$1") || return 1
	trim_umount >/dev/null
	mkdir -p "$TRIM_DIR" || return 1
	out=$(mkfs.ext4 -F -q -b 4096 -O ^has_journal \
		-E nodiscard,lazy_itable_init=0,lazy_journal_init=0 "$node" 2>&1) || {
		echo "trim_mkfs: mkfs.ext4 failed: $out" >&2
		return 1
	}
	out=$(mount -o nodiscard "$node" "$TRIM_DIR" 2>&1) || {
		echo "trim_mkfs: mount failed: $out" >&2
		return 1
	}
	echo "trim=mounted dir=$TRIM_DIR"
}

# trim_fill <files> <MiB each> writes the files and answers `trim=filled
# bytes=<n>`.
trim_fill() {
	local i
	for ((i = 0; i < $1; i++)); do
		dd if=/dev/urandom of="$TRIM_DIR/f$i" bs=1M count="$2" conv=fsync \
			status=none || return 1
	done
	sync
	echo "trim=filled bytes=$(($1 * $2 * 1048576))"
}

# trim_unfill removes every file and runs fstrim: `trim=trimmed
# fstrim=<fstrim's line>`.
trim_unfill() {
	local out
	rm -f "$TRIM_DIR"/f* || return 1
	sync
	out=$(fstrim -v "$TRIM_DIR" 2>&1) || {
		echo "trim_unfill: fstrim failed: $out" >&2
		return 1
	}
	echo "trim=trimmed fstrim=${out// /_}"
}

# trim_umount answers `trim=unmounted|absent`.
trim_umount() {
	if mountpoint -q "$TRIM_DIR" 2>/dev/null; then
		umount "$TRIM_DIR" 2>/dev/null || umount -l "$TRIM_DIR" 2>/dev/null
		echo "trim=unmounted"
	else
		echo "trim=absent"
	fi
	return 0
}

# kmsg_mark writes <tag> into the kernel log and answers `kmsg=marked` only if
# dmesg then shows it: the witness below counts from the LAST copy of the tag,
# so a log it cannot read must not pass for a clean one.
kmsg_mark() { # <tag>
	local n
	echo "$1" >/dev/kmsg 2>/dev/null || {
		echo "kmsg=unwritable"
		return 0
	}
	n=$(dmesg 2>/dev/null | grep -cF -- "$1" || true)
	if [ "${n:-0}" -ge 1 ]; then
		echo "kmsg=marked"
	else
		echo "kmsg=unreadable"
	fi
	return 0
}

# kmsg_errors is the second witness of the cutoff case's "no failed write",
# because dd's own status alone proves less than it seems (the ops case's
# READONLY rung says why), and the only one of the react and legs3 cases' "no
# IO error while a leg is repaired": the count of kernel lines after the last <tag> that
# report a failed IO — the block layer's `<kind> error, dev …`, a buffered
# write's `Buffer I/O error … lost async page write`, and multipath's `no
# available path - failing I/O` — then up to twenty of them. A readahead's
# failure (`… op 0x0:(READ) flags …` with REQ_RAHEAD, 0x80000, set: the
# block layer issues readahead fail-fast, never retried on another path,
# and no reader sees it, as a reader's own read is a request of its own) is
# not one: a path that turns inaccessible under a cut or a failover fails
# the readahead in flight on it. The tag gone from the ring buffer answers
# `unreadable`, never 0.
kmsg_errors() { # <tag>
	dmesg 2>/dev/null | awk -v tag="$1" '
		function hexval(h,   i, c, v) {
			v = 0
			h = tolower(h)
			for (i = 1; i <= length(h); i++) {
				c = index("0123456789abcdef", substr(h, i, 1))
				if (c == 0) return -1
				v = v * 16 + c - 1
			}
			return v
		}
		function readahead(line,   f) {
			if (line !~ /op 0x0:\(READ\) flags 0x[0-9a-fA-F]+/) return 0
			f = line
			sub(/.*op 0x0:\(READ\) flags 0x/, "", f)
			sub(/[^0-9a-fA-F].*/, "", f)
			f = hexval(f)
			return f >= 0 && int(f / 524288) % 2 == 1
		}
		index($0, tag) {
			seen = 1
			n = 0
			ra = 0
			next
		}
		seen && /I\/O error|error, dev |failing I\/O|lost (async|sync) page write/ {
			if (readahead($0)) {
				ra++
				next
			}
			n++
			if (n <= 20) hit[n] = $0
		}
		END {
			if (!seen) {
				print "kmsg_errors=unreadable"
				exit
			}
			print "kmsg_errors=" (n + 0)
			print "kmsg_readahead=" (ra + 0)
			for (i = 1; i <= n && i <= 20; i++) print "kmsg: " hit[i]
		}'
	return 0
}

# ours lists the kernel's NVMe/TCP controllers of the suite's host NQNs
# (LS_NQN_PREFIX: lanesuite.sh's ls_host_nqn): one line each, "<name>
# <subsystem NQN>". The lane's kernel is the build host's too, so every
# verb below reaches these controllers and no other (rule 4).
ours() {
	local c h
	for c in /sys/class/nvme/nvme*; do
		[ -r "$c/hostnqn" ] || continue
		h=$(cat "$c/hostnqn" 2>/dev/null) || continue
		case "$h" in
		"$LS_NQN_PREFIX"*) ;;
		*) continue ;;
		esac
		printf '%s %s\n' "${c##*/}" "$(cat "$c/subsysnqn" 2>/dev/null)"
	done
	return 0
}

# subsys_nqns: the subsystem NQNs the suite's controllers reach.
subsys_nqns() {
	ours | awk '{print $2}' | sort -u
	return 0
}

# disconnect_prefix disconnects each of the suite's controllers of a
# subsystem whose NQN starts with <prefix>, by device (-d), and waits up to
# 20 s for them to go.
disconnect_prefix() { # <nqn prefix>
	local name nqn i
	while read -r name nqn; do
		[ -n "$name" ] || continue
		case "$nqn" in
		"$1"*) timeout 30 nvme disconnect -d "$name" >/dev/null 2>&1 ;;
		esac
	done < <(ours)
	for ((i = 0; i < 80; i++)); do
		ours | awk -v p="$1" 'index($2, p) == 1 {f = 1} END {exit !f}' || break
		sleep 0.25
	done
	return 0
}

# disconnect_discovery drops the suite's discovery controllers pointing at
# one address, by DEVICE (-d): a discovery subsystem's NQN is the same
# well-known string for every target.
disconnect_discovery() { # <traddr>
	local name nqn addr
	while read -r name nqn; do
		[ "$nqn" = "$DISC_NQN" ] || continue
		addr=$(cat "/sys/class/nvme/$name/address" 2>/dev/null) || addr=""
		case "$addr" in
		*"traddr=$1"*) timeout 30 nvme disconnect -d "$name" >/dev/null 2>&1 || true ;;
		esac
	done < <(ours)
	return 0
}

# wipe drops every connection of the suite's host NQNs to a subsystem whose
# NQN starts with $NQN_IT or $NQN_PREFIX, plus its discovery controllers
# pointing at the cdc it is given; never `nvme disconnect-all` (rule 4).
# What is left of the suite's is reported on a `wipe_left=` line, and the
# `wiped` sentinel stays last.
wipe() { # [cdc traddr]
	local nqn left=""
	disconnect_prefix "$NQN_IT"
	disconnect_prefix "$NQN_PREFIX"
	if [ -n "${1:-}" ]; then
		disconnect_discovery "$1"
	fi
	for nqn in $(subsys_nqns); do
		case "$nqn" in
		"$NQN_IT"* | "$NQN_PREFIX"*) left="$left $nqn" ;;
		esac
	done
	[ -z "$left" ] || printf 'wipe_left=%s\n' "${left# }"
	echo wiped
	return 0
}

# discover runs ONE `nvme discover` against the cdc and prints its JSON log,
# propagating the exit status (a dead cdc is non-zero). -q and -I are the
# suite's identity of this host, passed explicitly (rule 2), and the
# connection's source is the host's own address (--host-traddr), so that a
# cut by address reaches it.
discover() { # <traddr> <trsvcid> <hostnqn> <hostid>
	nvme discover -t tcp -a "$1" -s "$2" -q "$3" -I "$4" \
		--host-traddr "$HOST_ADDR" -o json
}

# ctrls_of prints one line per controller of the suite's host NQNs to
# subsystem <nqn>, and nothing at all when there is none: the question
# `nvme connect` and `nvme connect-all` do not answer with their status. The
# controller's host NQN ends the line, so a caller can tell host0's own
# identity from another of the suite's.
ctrls_of() { # <nqn>
	local name nqn
	while read -r name nqn; do
		[ "$nqn" = "$1" ] || continue
		printf 'ctrl=%s state=%s addr=%s hostnqn=%s\n' "$name" \
			"$(cat "/sys/class/nvme/$name/state" 2>/dev/null)" \
			"$(cat "/sys/class/nvme/$name/address" 2>/dev/null | tr '\n' ' ')" \
			"$(cat "/sys/class/nvme/$name/hostnqn" 2>/dev/null)"
	done < <(ours)
	return 0
}

# report_ctrls is the tail both connect verbs print: every controller that
# exists for <nqn> NOW, one per line for the transcript, then the count as a
# machine-readable last line. The driver reads `ctrl_cnt=` and dies on 0.
#
# grep -c and never grep -q, and with its own `|| true`: the preamble sets
# `-o pipefail`, and a reader that closes the pipe early turns SIGPIPE on the
# writer into an abort.
report_ctrls() { # <nqn>
	local found cnt=0
	found=$(ctrls_of "$1")
	if [ -n "$found" ]; then
		printf '%s\n' "$found"
		cnt=$(printf '%s\n' "$found" | grep -c . || true)
	fi
	printf 'ctrl_cnt=%s\n' "$cnt"
	return 0
}

# connect_all is the suite's own act (rule 6): the autoconnector is masked, so
# every path a host holds was made here. --hostnqn and --hostid are always
# both given, for the reason above; --fast_io_fail_tmo, if a caller ever adds
# it through <extra…>, has UNDERSCORES.
#
# `nvme connect-all` EXITS 0 HAVING CONNECTED NOTHING, measured on this lab's
# nvme-cli in TWO shapes, and neither of them is a target
# refusing a connect:
#
#   * NOTHING LISTENING on an address the discovery log advertised: exit 0,
#     nothing on stdout, nothing on stderr, and
#     `failed to connect socket: -111` — ECONNREFUSED — in the host's dmesg,
#     once per discovery record. nvme-cli reports neither and returns 0.
#   * A DISCOVERY LOG WITH NO SUBSYSTEM RECORD. Presenting a hostnqn that is
#     not in the subsystem's allowed_hosts, DS4 hides the entry (cdc/view.go,
#     cdc.md DS4) and there is nothing to connect to: exit 0, nothing on
#     stdout, nothing on stderr, nothing in dmesg, and `nvme list-subsys`
#     empty afterwards. That was measured when such a log was empty. It now
#     holds the cdc's record of itself alone (cdc.md DS12), which nvme-cli
#     2.16's connect-all skips without a word, by its source (the
#     `lookup_ctrl` match in `__discover`, and libnvme's refusal of a current
#     discovery subsystem record); that shape is read, not measured.
#
# Read those as two observations rather than a law about nvme-cli: what is
# established is that on this lab's nvme-cli an empty log and a socket that
# refuses both leave rc 0 — not that every failure does. (Run as a non-root
# user the same command fails loudly with EACCES on /dev/nvme-fabrics and
# rc=1, so a silent success is not a sudo question.) So
# the status is reported as a word rather than propagated —
# connect_all (cdc_test.sh) swallows it with `|| true` for the same reason —
# and the SUBSYSTEM NQN is
# taken as an argument purely so report_ctrls can answer the only question that
# matters: does a controller for it exist now. The driver dies on zero
# (connect_verdict); nothing here interprets the number.
connect_all() { # <traddr> <trsvcid> <subnqn> <hostnqn> <hostid> [extra…]
	local a=$1 s=$2 sub=$3 nqn=$4 hid=$5 rc=0
	shift 5
	nvme connect-all -t tcp -a "$a" -s "$s" \
		--hostnqn "$nqn" --hostid "$hid" --host-traddr "$HOST_ADDR" "$@" 2>&1 || rc=$?
	printf 'rc=%s\n' "$rc"
	report_ctrls "$sub"
	return 0
}

# connect is the single-subsystem form, for a namespace reached without the
# discovery log. It already took the subsystem NQN, because -n needs it; the
# verification tail is the same one for the same reason.
connect() { # <traddr> <trsvcid> <subnqn> <hostnqn> <hostid> [extra…]
	local a=$1 s=$2 sub=$3 nqn=$4 hid=$5 rc=0
	shift 5
	nvme connect -t tcp -a "$a" -s "$s" -n "$sub" \
		--hostnqn "$nqn" --hostid "$hid" --host-traddr "$HOST_ADDR" "$@" 2>&1 || rc=$?
	printf 'rc=%s\n' "$rc"
	report_ctrls "$sub"
	return 0
}

# host_cleanup is a holder-first sweep of its own. The write loop, the fence
# writer of fio, a fio stamp, the stamped writer and the writer to new blocks
# go first, so none of them writes into a device while the sweep takes its
# paths away (the many-pools case's writers and path sampler, which the
# role's launcher started as processes of their own, are not stopped here),
# and the ops case's file system is unmounted, so no mount holds a device
# whose paths go; then the case's nvme-stas, so no stacd reconnects what
# `wipe` drops and no stafd re-creates the discovery controller, and the
# autoconnect rule override it wrote put back as its record has it; then the
# connections, and the autoconnector's masks put back. The role's folder
# stays: its launcher runs there until the role's reset between cases
# (role_reset) or the run's end, whose release removes the run folder. A run
# that never reached those steps finds none of them and moves on.
#
# An nvme-stas daemon that does not stop, or an override that cannot be put
# back, ends the sweep non-zero WITHOUT its sentinel and with a line saying
# what is left; the record stays outside the run folder, and the next sweep
# tries again.
host_cleanup() { # [cdc traddr]
	local stas
	wloop_stop >/dev/null
	fwrite_stop >/dev/null
	stamp_stop >/dev/null
	swrite_kill >/dev/null
	fsync_kill >/dev/null
	trim_umount >/dev/null
	stas=$(stas_restore)
	wipe "${1:-}" >/dev/null
	unmask >/dev/null
	case "$stas" in
	stas=RESTORE_FAILED*)
		echo "$stas; the record stays in $STAS_STATE"
		return 1
		;;
	esac
	echo cleaned
	return 0
}

# io_sizes prints the IO sizes the host's block layer took for the namespace
# whose uuid is <uuid>, one line per block device that carries it:
# `<head|path> <name> <queue/optimal_io_size> <queue/max_sectors_kb>`. The
# head is the device the by-id uuid link resolves to; the paths are the
# hidden per-controller devices (nvme<X>c<Y>n<Z>), found both under the
# head's multipath directory, where the kernel has one, and by their own
# uuid attribute, each named once. It judges nothing: the driver holds the
# numbers to the bound (host_io_sizes_check).
io_sizes() { # <uuid>
	local uuid=$1 link node head d cur oio msk seen=" "
	link="/dev/disk/by-id/nvme-uuid.$uuid"
	node=$(readlink -f "$link" 2>/dev/null) || node=""
	[ -n "$node" ] && [ -b "$node" ] || {
		echo "io_sizes: $link resolves to no block device ('$node')" >&2
		return 1
	}
	head=${node##*/}
	for d in "/sys/block/$head" "/sys/block/$head/multipath/"* \
		/sys/block/nvme*c*n*; do
		[ -d "$d/queue" ] || continue
		d=$(readlink -f "$d") || continue
		case "$seen" in
		*" ${d##*/} "*) continue ;;
		esac
		cur=""
		{ read -r cur <"$d/uuid"; } 2>/dev/null || cur=""
		[ "$cur" = "$uuid" ] || continue
		seen="$seen${d##*/} "
		read -r oio <"$d/queue/optimal_io_size" || return 1
		read -r msk <"$d/queue/max_sectors_kb" || return 1
		if [ "${d##*/}" = "$head" ]; then
			echo "head ${d##*/} $oio $msk"
		else
			echo "path ${d##*/} $oio $msk"
		fi
	done
	return 0
}

diag() {
	echo "--- the suite's controllers ---"
	ours
	echo "--- nvme list ---"
	nvme list 2>/dev/null
	echo "--- nvme list-subsys ---"
	nvme list-subsys 2>/dev/null
	echo "--- controllers ---"
	local c
	for c in /sys/class/nvme/nvme*; do
		[ -e "$c/subsysnqn" ] || continue
		printf '%s state=%s addr=%s nqn=%s\n' "${c##*/}" \
			"$(cat "$c/state" 2>/dev/null)" \
			"$(cat "$c/address" 2>/dev/null | tr '\n' ' ')" \
			"$(cat "$c/subsysnqn" 2>/dev/null)"
	done
	echo "--- ana states ---"
	local n
	for n in /sys/class/nvme/nvme*/nvme*n*; do
		[ -d "$n" ] || continue
		printf '%s uuid=%s ana_state=%s\n' "$n" \
			"$(cat "$n/uuid" 2>/dev/null)" \
			"$(cat "$n/ana_state" 2>/dev/null)"
	done
	# BOTH units, because the run depends on both: setup_infra asserts the
	# `mask` verb's answer, and that verb fails on either one being unmasked.
	# Dumping only the service would show the unit that is fine and say
	# nothing about the one that failed.
	echo "--- nvmf-connect mask ---"
	systemctl is-enabled nvmf-connect@.service 2>&1 || true
	systemctl is-enabled nvmf-connect.target 2>&1 || true
	echo "--- the lane's own nvme-stas units ---"
	stas_state
	# The cutoff case's own nvme-stas on this host: its processes, whether
	# the autoconnect rule override's record is still there (the case did not
	# get to put it back), its settings and its logs; then the summary and
	# logs of the case's last write loop.
	stas_procs
	echo "--- stas record kept: $([ -d "$STAS_STATE" ] && echo yes || echo no) ---"
	stas_journal
	echo "--- write loop (the cutoff case's or react's migrating-leg step's) ---"
	wloop_stat
	logtail 20 "$WLOOP_DIR/log" "$WLOOP_DIR/dd.err" "$ROLE_DIR/wloop.log"
	echo "--- blocked tasks ---"
	ps -eo stat,pid,comm 2>/dev/null | awk '$1 ~ /D/' || true
	echo "--- space ---"
	space
	echo "--- dmesg | tail -100 ---"
	dmesg 2>/dev/null | tail -n 100
	return 0
}
HELPER_HOST_EOF
}


# --- the dispatcher, last in every role's script ----------------------------
#
# It names an unknown verb and lists what the role's helper has, and it marks
# every process the verb starts with the verb's name (DNV_LANE_NAME), unless
# the role's launcher started it under a name of its own (lane_detach).
helper_dispatch_source() {
	cat <<'HELPER_DISPATCH_EOF'

# --- dispatch ---------------------------------------------------------------

__verb=${1:-}
export DNV_LANE_NAME=${DNV_LANE_NAME:-v-$__verb}
if [ -n "$__verb" ] && declare -F "$__verb" >/dev/null 2>&1; then
	"$@"
	exit $?
fi
if [ -z "$__verb" ]; then
	echo "e2e-$ROLE.sh: no verb given" >&2
else
	echo "e2e-$ROLE.sh: unknown verb '$__verb'" >&2
fi
echo "known verbs:" >&2
declare -F | awk '{print "  " $3}' >&2
exit 2
HELPER_DISPATCH_EOF
}

# helper_source writes the whole script of one role to stdout: a node (dn,
# cn) gets the node body, host0 the host body, cp0 the control plane's; a
# verb a role cannot use is a verb that can be called there by mistake.
helper_source() { # <role>
	local kind
	kind=$(ls_kind "$1") || return 1
	helper_preamble "$1"
	helper_common_source
	case "$kind" in
	dn | cn) helper_node_source ;;
	host) helper_host_source ;;
	cp) helper_cp_source ;;
	esac
	helper_dispatch_source
}

# HELPERS_SHIPPED is 1 once the role helpers are on the lane: the exit path
# calls host0's only then.
HELPERS_SHIPPED=0

# ship_helpers generates the role helpers, SYNTAX-CHECKS each on the driver
# and copies them into the run folder on the lane (helpers/), once the run
# folder exists (preflight_lane). host1, the SPDK host process, has none.
ship_helpers() {
	local d role roles=(cp0) v
	for v in "${!CN[@]}"; do roles+=("cn$v"); done
	for v in "${!DN[@]}"; do roles+=("dn$v"); done
	roles+=(host0)
	d="$LANE_LOCAL/helpers"
	mkdir -p "$d" || die "cannot make $d"
	for role in "${roles[@]}"; do
		helper_source "$role" >"$d/e2e-$role.sh" ||
			die "generating the $role helper failed"
		bash -n "$d/e2e-$role.sh" ||
			die "the generated $role helper is not valid bash"
	done
	lane_sudo mkdir -p "$LANE_DIR/helpers" ||
		die "cannot make $LANE_DIR/helpers on the lane"
	lane_copy "$LANE_DIR/helpers" "$d"/e2e-*.sh ||
		die "cannot copy the role helpers to the lane"
	HELPERS_SHIPPED=1
	log "  role helpers shipped to $LANE_DIR/helpers: ${roles[*]}"
}

# ---------------------------------------------------------------------------
# The programs (E2E2)
# ---------------------------------------------------------------------------

sha256_of() { sha256sum "$1" | cut -d' ' -f1; }

# preflight_driver is everything that must hold on THIS machine before the
# lane is touched: the tools, jq, workerctl and the Go constants it prints
# (derive_params reads --legs' default from them), the pinned etcd, and the
# planted pattern of setup step 11.
preflight_driver() {
	STAGE="preflight (driver)"
	log "=== preflight: driver"
	local tool
	for tool in go ssh rsync python3 base64 curl tar sha256sum flock awk sed \
		mktemp timeout head; do
		need_local "$tool"
	done
	resolve_jq
	log "  building integtest/bin/workerctl"
	(cd "$REPO_ROOT" && CGO_ENABLED=0 go build -o "$WORKERCTL_BIN" \
		./integtest/workerctl >&2) || die "building workerctl failed"
	read_constants
	fetch_etcd
	# The planted pattern (E2E5), one per run. head -c and not dd: a dd may
	# take a short read from /dev/urandom, and the flag that would stop it is
	# an iflag=, which rule 1 keeps out of this suite.
	head -c "$DN_PAT_BYTES" /dev/urandom >"$DN_PAT_LOCAL" ||
		die "writing the planted pattern $DN_PAT_LOCAL failed"
	DN_PAT_SHA=$(sha256_of "$DN_PAT_LOCAL") ||
		die "digesting the planted pattern $DN_PAT_LOCAL failed"
	assert_eq "${#DN_PAT_SHA}" 64 "the planted pattern's digest is 64 hex digits"
	log "  planted pattern $DN_PAT_LOCAL: $DN_PAT_BYTES bytes, sha256 $DN_PAT_SHA"
	status_check_samples
	log "preflight (driver) ok"
}

# build_lane_programs builds every Go program the lane runs, static, before
# the lane is taken (no build while the lane is held): the test build of the
# agent (dnvtest tag: it runs on the test build of dnv_tgt too,
# TakesTestBuild) and the product one, the gateway, the worker, the cdc and
# dnvctl; and adds the pinned etcd and etcdctl and the planted pattern.
# lanesuite.sh copies them to LS_BIN.
build_lane_programs() {
	STAGE="preflight (programs)"
	ls_build_go dnv-agent-test ./cmd/dnv-agent dnvtest || die "dnv-agent-test does not build"
	ls_build_go dnv-agent ./cmd/dnv-agent || die "dnv-agent does not build"
	ls_build_go dnv-gateway ./cmd/dnv-gateway || die "dnv-gateway does not build"
	ls_build_go dnv-worker ./cmd/dnv-worker || die "dnv-worker does not build"
	ls_build_go dnv-cdc ./cmd/dnv-cdc || die "dnv-cdc does not build"
	ls_build_go dnvctl ./cmd/dnvctl || die "dnvctl does not build"
	ls_add_file "$ETCD_CACHE_DIR/$ETCD_DIST/etcd" || die "no pinned etcd"
	ls_add_file "$ETCD_CACHE_DIR/$ETCD_DIST/etcdctl" || die "no pinned etcdctl"
	ls_add_file "$DN_PAT_LOCAL" || die "no planted pattern"
	local bin
	for bin in dnv-agent dnv-gateway dnv-worker dnv-cdc dnvctl; do
		log "  $("$LANE_LOCAL/bin/$bin" --version 2>&1 | head -n 1 || echo "$bin: --version did not run")"
	done
}

# ---------------------------------------------------------------------------
# Process control on cp0
# (the rest of this section is in integtest/e2e/lib.sh)
# ---------------------------------------------------------------------------

# remote_start starts one control-plane process of cp0 as the ssh user
# (the control plane needs no root) through the role's launcher (lanesuite.sh's
# ls_start): its log cp0/<name>.log. <target> is the lane's destination and
# <logfile> is kept for the callers' shape (the launcher names the log).
remote_start() { # <target> <name> <logfile> <cmd…>
	local name=$2 pid
	shift 3
	# shellcheck disable=SC2048,SC2086 # the words of the start line
	pid=$(ls_start cp0 "$name" --user -- $*) ||
		die "starting $name on cp0 failed (its log: $(ls_log cp0 "$name"))"
	RUNNING[$name]=1
	log "  $name started on cp0 ($CP_IP), pid $pid"
}

# ---------------------------------------------------------------------------
# The control plane on cp0 (e2e_integtest.md, Topology and parameters)
# ---------------------------------------------------------------------------

# The etcd --name.
ETCD_NAME=dnv-e2e-it

# start_etcd. --max-txn-ops and --max-request-bytes are deployment
# requirements of every etcd serving dnv (read_constants). etcd binds cp0's
# address: every client of it runs on the lane. The cutoff case's outage
# stage starts it once more on the same data directory, by its last request
# (ls_restart): a member already initialized there ignores the --initial-*
# flags.
start_etcd() {
	[ -n "$ETCD_MAX_TXN_OPS" ] ||
		die "start_etcd before read_constants: --max-txn-ops would be empty"
	remote_start "$LANE_DEST" etcd etcd.log \
		"$LS_BIN/etcd --name $ETCD_NAME --data-dir $(cp_dir)/etcd" \
		"--listen-client-urls http://$CP_IP:$ETCD_CLIENT_PORT" \
		"--advertise-client-urls http://$CP_IP:$ETCD_CLIENT_PORT" \
		"--listen-peer-urls http://$CP_IP:$ETCD_PEER_PORT" \
		"--initial-advertise-peer-urls http://$CP_IP:$ETCD_PEER_PORT" \
		"--initial-cluster $ETCD_NAME=http://$CP_IP:$ETCD_PEER_PORT" \
		"--max-txn-ops=$ETCD_MAX_TXN_OPS" \
		"--max-request-bytes=$ETCD_MAX_REQUEST_BYTES" \
		"$(soak_etcd_flags)"
}

# soak_etcd_flags prints the long run's etcd flag (its automatic
# compaction), nothing for every other case.
soak_etcd_flags() {
	[ "$ONLY" != soak ] || printf '%s' "--auto-compaction-retention=1h"
}

start_gateway() {
	remote_start "$LANE_DEST" gateway gateway.log \
		"$LS_BIN/dnv-gateway --grpc-network tcp" \
		"--grpc-address $CP_IP:$GW_PORT" \
		"--etcd-endpoints $CP_IP:$ETCD_CLIENT_PORT --log-level debug"
}

# One worker with all three role loops; the vote timers are short because
# the react case's reactions cannot fire faster than the vote loop.
start_worker() {
	local vote="--vote-interval $VOTE_INTERVAL --vote-grace-time $VOTE_GRACE"
	vote="$vote --vote-leave-grace-time $VOTE_LEAVE_GRACE"
	[ "$ONLY" != soak ] || vote=""
	remote_start "$LANE_DEST" worker worker.log \
		"$LS_BIN/dnv-worker --etcd-endpoints $CP_IP:$ETCD_CLIENT_PORT" \
		"--roles ${WORKER_ROLES// /,} $vote --log-level debug"
}

# One cdc, serving every shard, on cp0's address: the address host0
# discovers against (E2E10) and host1's discovery dials.
start_cdc() {
	remote_start "$LANE_DEST" cdc cdc.log \
		"$LS_BIN/dnv-cdc --etcd-endpoints $CP_IP:$ETCD_CLIENT_PORT" \
		"--tr-type tcp --adr-fam ipv4 --tr-addr $CP_IP --tr-svc-id $CDC_PORT" \
		"--log-level debug"
}

# cp_port_up: something listens on <port> at cp0's address.
cp_port_up() { # <port>
	helper_cp listening "$1" >/dev/null 2>&1
}

# start_cp_daemons brings the control plane up in dependency order and proves
# each listener before the next process needs it; the worker binds no port.
start_cp_daemons() {
	ls_mkdir cp0 etcd --user >/dev/null || die "cannot make cp0's etcd folder"
	ls_mkdir cp0 ctl --user >/dev/null || die "cannot make cp0's ctl folder"
	start_etcd
	wait_until "$WAIT_SHORT" "etcd to listen on $CP_IP:$ETCD_CLIENT_PORT" \
		cp_port_up "$ETCD_CLIENT_PORT"
	start_gateway
	wait_until "$WAIT_SHORT" "the gateway to listen on $CP_IP:$GW_PORT" \
		cp_port_up "$GW_PORT"
	start_worker
	start_cdc
	wait_until "$WAIT_SHORT" "the cdc to listen on $CP_IP:$CDC_PORT" \
		cp_port_up "$CDC_PORT"
}

# stop_cp_daemons ends them in the reverse order. It never dies.
stop_cp_daemons() {
	stop_proc "$LANE_DEST" cdc || true
	stop_proc "$LANE_DEST" worker || true
	stop_proc "$LANE_DEST" gateway || true
	stop_proc "$LANE_DEST" etcd || true
	local name
	for name in etcd gateway worker cdc; do unset "RUNNING[$name]"; done
}

# ---------------------------------------------------------------------------
# The nodes (e2e_integtest.md, Topology and parameters)
# ---------------------------------------------------------------------------
#
# A disk node machine dn<v> is its DN-role dnv_tgt and DNS_PER_VM agents, one
# per image file; a controller node cn<v> its CN-role dnv_tgt and one agent
# (doc/llm/dataplane.md). Each starts its dnv_tgt first, then its agents
# (lanesuite.sh), and
# each agent checks the dnv_tgt it serves on (dnv_tgt_get_info and the
# role's settings) before it answers. host1 is a third dnv_tgt kind, the SPDK
# host process.

# node_builds selects the builds the nodes of case <case> start with: the
# product dnv_tgt and the product dnv-agent for the smoke case (the suite's
# run on the product builds, where setup step 11 skips its raw read of the
# sides), the test builds for every other case, for that read's
# dnvtest_read_raw (the product agent refuses a test-build dnv_tgt:
# BuildRefusal (agent/dataplane.go)). No case uses a fault bdev on a node or
# an agent's test hook.
node_builds() { # <case name>
	case "$1" in
	smoke)
		NODE_BUILD=product
		LS_AGENT_BIN=dnv-agent
		;;
	*)
		NODE_BUILD=test
		LS_AGENT_BIN=dnv-agent-test
		;;
	esac
	log "=== the $1 case's nodes: the $NODE_BUILD builds (dnv_tgt, $LS_AGENT_BIN)"
}

# start_dn_instance starts agent (v, k) of disk node machine v beside its
# dnv_tgt. A fresh image file gets the planted pattern first (setup step
# 11); a reused one keeps what it holds. A running agent is left as it is.
start_dn_instance() { # <v> <k>
	local v=$1 k=$2 img
	if ls_alive "dn$v" "agent$k" 2>/dev/null; then
		return 0
	fi
	img=$(dn_backing "$v" "$k")
	if ! ssh_dn "$v" "test -e $img"; then
		helper_dn "$v" plant "$img" "$((LS_DISK_GIB << 30))" "$DN_PAT_HEAD_OFF" \
			"$LS_BIN/${DN_PAT_LOCAL##*/}" >/dev/null &&
			helper_dn "$v" plant "$img" "$((LS_DISK_GIB << 30))" "$DN_PAT_TAIL_OFF" \
				"$LS_BIN/${DN_PAT_LOCAL##*/}" >/dev/null ||
			die "dn$v agent $k: planting the pattern into $img failed"
	fi
	ls_dn_agent_start "dn$v" "$k" --grpc-port "$(dn_grpc_port "$k")" \
		--tr-port "$(dn_trsvcid "$k")" --disk "$img" -- --log-level debug \
		>/dev/null || die "dn$v agent $k did not start (its log: $(dn_log "$v" "$k"))"
}

# start_dn_vm starts disk node machine v: its dnv_tgt (the run's build),
# then its agents.
start_dn_vm() { # <v>
	local v=$1 k
	if ! ls_alive "dn$v" tgt 2>/dev/null; then
		ls_tgt_start "dn$v" --build "$NODE_BUILD" --config dn ||
			die "dn$v's dnv_tgt did not start (its log: $(dn_tgt_log "$v"))"
	fi
	for ((k = 0; k < DNS_PER_VM; k++)); do
		start_dn_instance "$v" "$k"
	done
	log "  dn$v: dnv_tgt (${LS_MASK[dn$v]}, ${LS_MEM[dn$v]} MiB) and" \
		"$DNS_PER_VM agents on ${DN_IP[$v]}"
}

# start_cn_agent starts controller node v: its dnv_tgt, then its agent.
start_cn_agent() { # <v>
	local v=$1
	if ! ls_alive "cn$v" tgt 2>/dev/null; then
		ls_tgt_start "cn$v" --build "$NODE_BUILD" --config cn ||
			die "cn$v's dnv_tgt did not start (its log: $(cn_tgt_log "$v"))"
	fi
	if ! ls_alive "cn$v" agent 2>/dev/null; then
		ls_cn_agent_start "cn$v" --grpc-port "$CN_GRPC_PORT" \
			--tr-port "$CN_TRSVCID" -- --log-level debug >/dev/null ||
			die "cn$v's agent did not start (its log: $(cn_log "$v"))"
	fi
	log "  cn$v: dnv_tgt (${LS_MASK[cn$v]}, ${LS_MEM[cn$v]} MiB) and its agent" \
		"on ${CN_IP[$v]}"
}

# stop_dn_instance and stop_cn_agent stop an agent alone (SIGTERM, then
# SIGKILL), its dnv_tgt serving on: an agent restart never touches IO.
stop_dn_instance() { # <v> <k>
	ls_stop "dn$1" "agent$2" >/dev/null || ls_kill "dn$1" "agent$2" >/dev/null || true
}
stop_cn_agent() { # <v>
	ls_stop "cn$1" agent >/dev/null || ls_kill "cn$1" agent >/dev/null || true
}

# start_host1 starts host1's dnv_tgt (the test build, the host's config).
start_host1() {
	if ! ls_alive host1 tgt 2>/dev/null; then
		ls_tgt_start host1 --build test --config host ||
			die "host1's dnv_tgt did not start (its log: $(host_dir 1)/tgt.log)"
	fi
	log "  host1: the SPDK host process (${LS_MASK[host1]}, ${LS_MEM[host1]}" \
		"MiB) on ${HOST_IP[1]}, as ${HOST_NQN[1]}"
}

# ---------------------------------------------------------------------------
# Preflight on the lane (e2e_integtest.md, Preflight)
# ---------------------------------------------------------------------------

# The tools the lane's roles use: a node's helper (python3 for its RPCs,
# dd, truncate), host0's (nvme-cli, fio, its write loop's and writers'
# tools), lanesuite.sh's (ss, setpriv, flock, nft), and the crash scan's
# grep.
LANE_TOOLS="python3 base64 dd truncate du df ss setpriv flock nft nvme fio \
cmp readlink sha256sum awk sed grep timeout blkdiscard systemctl"

# The free bytes the lane's file system under the run folder must hold at
# preflight and after each case (E2E5): the image files grow by what their
# disk nodes allocate, and every log of the run lives there.
FREE_MIN_LANE=$((4 << 30))

# preflight_lane takes the lane: lanesuite.sh's ls_setup (the stage, the
# deploy, the lane's lock, the sweep of what an earlier run of the suite
# left, the run folder and the hugepage pool, at least the -s of every
# dnv_tgt of the run), then the role helpers. This is setup step 1's
# cleanup: the sweep kills every process of an earlier run of the suite,
# disconnects its kernel controllers, deletes its nftables table and removes
# its run folders.
preflight_lane() {
	local tgts="host1" v
	STAGE="preflight (lane)"
	for v in "${!CN[@]}"; do tgts="$tgts cn$v"; done
	for v in "${!DN[@]}"; do tgts="$tgts dn$v"; done
	log ""
	log "=== preflight: the lane ($LANE_DEST): stage, deploy, lock, sweep, pool"
	ls_setup --tgts "$tgts"
	read_host_identity
	ship_helpers
	# What a killed earlier run left masked (host0's mask state outside the
	# run folders): put back before this run masks again.
	helper_host 0 unmask >/dev/null || die "host0: the unmask verb failed"
}

# preflight_guests is the lane's own preflight: the tools, the ports of every
# role's address free, the file system's free space, the kernel's NVMe/TCP
# host, nvme-stas for the cutoff case, and the crash scan's proof on a
# planted sample.
preflight_guests() {
	local out missing="" t busy v
	STAGE="preflight (lane)"
	log "=== preflight: the lane's tools, ports and space"
	out=$(ssh_sudo "$LANE_DEST" "for t in $LANE_TOOLS; do command -v \$t >/dev/null 2>&1 || echo \$t; done") ||
		die "the lane did not answer the tool check"
	for t in $out; do missing="$missing $t"; done
	[ -z "$missing" ] || die "missing on the lane:$missing"
	ssh_sudo "$LANE_DEST" "modprobe nvme-tcp 2>/dev/null; test -e /dev/nvme-fabrics" ||
		die "the lane's kernel has no NVMe/TCP host (nvme-tcp, /dev/nvme-fabrics)"
	busy=$(helper_cp ports_busy "$ETCD_CLIENT_PORT" "$ETCD_PEER_PORT" "$GW_PORT" "$CDC_PORT")
	[ -z "$busy" ] || die "cp0 ($CP_IP): ports already listening: $busy"
	for v in "${!CN[@]}"; do
		busy=$(helper_cn "$v" ports_busy "$CN_GRPC_PORT" "$CN_TRSVCID")
		[ -z "$busy" ] || die "cn$v (${CN_IP[$v]}): ports already listening: $busy"
	done
	for v in "${!DN[@]}"; do
		local k ports=""
		for ((k = 0; k < DNS_PER_VM; k++)); do
			ports="$ports $(dn_grpc_port "$k") $(dn_trsvcid "$k")"
		done
		# shellcheck disable=SC2086 # the port words
		busy=$(helper_dn "$v" ports_busy $ports)
		[ -z "$busy" ] || die "dn$v (${DN_IP[$v]}): ports already listening: $busy"
	done
	read_space_role cp0
	assert_bytes "$SPACE_FREE" "$((FREE_MIN_LANE + DN_TOTAL * EXTENT_SIZE))" \
		"the lane: free bytes under the run folder (FREE_MIN_LANE and an extent a disk node)"
	if run_has_case cutoff; then
		preflight_stas
	fi
	panic_plant
	log "preflight (lane) ok: $DN_TOTAL disk nodes on $DN_VM_CNT machines," \
		"$CN_CNT controller nodes, host0 and host1"
}

# run_has_case answers whether this run executes <case>.
run_has_case() { # <case>
	local c
	for c in "${RUN_CASES[@]}"; do
		[ "$c" = "$1" ] && return 0
	done
	return 1
}

# preflight_stas is the cutoff case's: nvme-stas installed on the lane with
# the tools host0's own nvme-stas needs (stas_check), and neither of the
# lane's own units running or starting (E2E10), as the case runs host0's
# daemons itself: units that run are stopped for the run (stas_units_hold)
# and started again at the run's exit (stas_units_restore).
preflight_stas() {
	local out missing
	out=$(helper_host 0 stas_check) || die "host0: the stas_check verb failed"
	case "$out" in
	*stafd_version=absent* | *stacd_version=absent*)
		die "the cutoff case needs nvme-stas on the lane (apt-get install" \
			"nvme-stas): $out"
		;;
	esac
	missing=$(printf '%s\n' "$out" | sed -n 's/^missing=//p')
	[ -z "$missing" ] ||
		die "the cutoff case runs host0's nvme-stas with tools the lane lacks: $missing"
	out=$(helper_host 0 stas_state) || die "host0: the stas_state verb failed"
	case "$out" in
	*=activ* | *=reloading*)
		log "  the lane's own nvme-stas units run ($out): stopped for the run" \
			"(E2E10), started again at its end"
		out=$(helper_host 0 stas_units_hold) ||
			die "host0: the lane's own nvme-stas units could not be stopped: $out"
		log "  host0: $out"
		out=$(helper_host 0 stas_state) || die "host0: the stas_state verb failed"
		case "$out" in
		*=activ* | *=reloading*)
			die "the lane's own nvme-stas units still run ($out); the cutoff" \
				"case runs host0's nvme-stas itself"
			;;
		esac
		;;
	esac
}

# space_field reads one key=value line out of a `space` answer.
space_field() { # <answer> <key>
	printf '%s\n' "$1" | sed -n "s/^$2=//p" | head -n 1
}

# assert_bytes holds a byte count to a floor, naming both in GiB.
assert_bytes() { # <bytes> <floor> <what>
	[ "$1" -ge "$2" ] ||
		die "$3: $1 bytes ($(($1 >> 30)) GiB), want at least $2 ($(($2 >> 30)) GiB)"
}

# ---------------------------------------------------------------------------
# Cleanup (E2E6: between cases, and at the run's end through the exit
# handler)
# ---------------------------------------------------------------------------
#
# On the lane the cleanup is lanesuite.sh's in its two hard places: the
# sweep at the run's start (setup step 1, preflight_lane) kills every
# process of an earlier run of the suite, disconnects its kernel controllers,
# deletes its nftables table and removes its run folders; the exit handler's
# teardown stops every process, checks every dnv_tgt's stop, and checks that
# nothing of the suite is left. What this section adds is the cleanup
# BETWEEN cases (E2E11: every case from an empty etcd and fresh nodes on
# fresh image files), in the order that leaves nothing waiting:
#
#   1. HOSTS FIRST. host0 stops its writers, puts nvme-stas and the
#      autoconnector back, and disconnects the suite's controllers (by its
#      host NQN alone: rule 4); host1 detaches its controllers and stops its
#      discovery. A subsystem that goes under a live controller leaves it
#      retrying.
#   2. The NODES: each controller node, then each disk node machine — its
#      agents (SIGTERM), then its dnv_tgt (SIGTERM, its exit status and its
#      log's sanitizer and assert lines checked: a dnv_tgt that stops badly
#      is a finding, and the gate below stops the run on it), then its
#      launcher; its logs kept under cases/<case>/<role>/, its folder emptied
#      (image files, stores: the next case's disks carry no store).
#   3. The CONTROL PLANE: its four processes, its logs kept, its folder
#      emptied (the next case's etcd is empty).
#   4. The suite's nftables table (a case's packet faults).
# ---------------------------------------------------------------------------

# The roles a cleanup between cases resets, in its order.
cleanup_roles() {
	local v out="host0 host1"
	for v in "${!CN[@]}"; do out="$out cn$v"; done
	for v in "${!DN[@]}"; do out="$out dn$v"; done
	printf '%s cp0\n' "$out"
}

# CLEANUP_UNFINISHED names what the last cleanup could not do, one finding a
# line; cleanup_start_gate stops the run on it.
CLEANUP_UNFINISHED=""

cleanup_note() { # <finding>
	log "  WARNING: $1"
	CLEANUP_UNFINISHED+="$1"$'\n'
}

# role_keep_logs moves the logs of one role's folder to
# cases/<case>/<role>/ of the run folder, where the crash scan (which reads
# the role folders) no longer reads them and the release still fetches them.
role_keep_logs() { # <role> <case>
	local dest="$LANE_DIR/cases/$2/$1" dir
	dir=$(ls_dir "$1")
	ssh_sudo "$LANE_DEST" "mkdir -p $dest && for f in $dir/*.log; do [ -e \"\$f\" ] && mv \"\$f\" $dest/; done; true"
}

# role_reset stops every process of one role (its dnv_tgt checked), keeps
# its logs and empties its folder. It never dies.
role_reset() { # <role> <case>
	local role=$1
	if ! ls_node_down "$role" >/dev/null 2>&1; then
		cleanup_note "$role did not stop cleanly: its dnv_tgt failed its stop check (its log under cases/$2/$role/)"
	fi
	role_keep_logs "$role" "$2" ||
		cleanup_note "$role: its logs could not be kept"
	ls_helper role_wipe "$(ls_dir "$role")" >/dev/null 2>&1 ||
		cleanup_note "$role: its folder could not be emptied"
}

# cleanup_all is the cleanup between cases (above). It never dies: what it
# could not do is in CLEANUP_UNFINISHED.
cleanup_all() {
	local role out
	CLEANUP_UNFINISHED=""
	log ""
	log "=== cleanup between cases: hosts, nodes, control plane"
	out=$(helper_host 0 host_cleanup "$CP_IP" 2>&1) ||
		cleanup_note "host0's host_cleanup failed: $out"
	case "$out" in
	*cleaned*) ;;
	*) cleanup_note "host0's host_cleanup did not finish: $out" ;;
	esac
	if ls_alive host1 tgt 2>/dev/null; then
		host1_clean || cleanup_note "host1's controllers could not be detached"
	fi
	out=$(ls_kh_ours 2>&1) || out="unreadable: $out"
	[ -z "$out" ] ||
		cleanup_note "the suite's kernel controllers are left: $out"
	for role in $(cleanup_roles); do
		case "$role" in
		cp0) stop_cp_daemons ;;
		esac
		role_reset "$role" "$LOGS_CASE"
	done
	ls_nft_restore >/dev/null 2>&1 ||
		cleanup_note "the suite's nftables table could not be deleted"
	out=$(ls_proc_residue '^$' 2>&1) ||
		cleanup_note "processes of the suite are left: $out"
}

# cleanup_start_gate stops the run when the cleanup before a case could not
# do its work: the case would be built on what the previous one left.
cleanup_start_gate() { # <which>
	[ -z "$CLEANUP_UNFINISHED" ] && return 0
	CLEANUP_DIRTY=1
	die "the $1 cleanup did not finish:"$'\n'"$CLEANUP_UNFINISHED"
}

# keep_logs (--keep-logs DIR) copies every role's logs of the case that ran
# last to DIR/<case>/<role>/ on the driver, for integtest/round_counts.sh.
# It never dies. (Every log of the run is fetched into LANE_LOCAL at the
# run's end in any case.)
keep_logs() { # <case>
	[ -n "$KEEP_LOGS" ] || return 0
	local role dest
	for role in $(cleanup_roles); do
		dest="$KEEP_LOGS/$1/$role"
		mkdir -p "$dest" 2>/dev/null || continue
		dnv_rsync -a --include='*.log' --exclude='*' \
			"$LANE:$(ls_dir "$role")/" "$dest/" >/dev/null 2>&1 ||
			log "  --keep-logs: the logs of $role could not be copied"
	done
	log "  --keep-logs: the $1 case's logs in $KEEP_LOGS/$1"
}

# e2e_lane_restore is the exit path's own cleanup, before lanesuite's
# teardown: host0's writers stopped, nvme-stas and the autoconnector put
# back (rule 6), host1's controllers detached, the case's packet faults
# removed. Non-zero when the autoconnector or stas could not be put back.
e2e_lane_restore() {
	local out rc=0
	[ "${LS_ON_LANE:-0}" = 1 ] || return 0
	if [ "$HELPERS_SHIPPED" = 1 ]; then
		out=$(helper_host 0 host_cleanup "$CP_IP" 2>&1) || rc=1
		case "$out" in
		*cleaned*) ;;
		*)
			log "  host0's host_cleanup did not finish: $out"
			rc=1
			;;
		esac
		out=$(helper_host 0 stas_units_restore 2>&1) || rc=1
		case "$out" in
		*units=restored* | *units=untouched*) ;;
		*)
			log "  the lane's own nvme-stas units were not started again: $out"
			rc=1
			;;
		esac
	fi
	if ls_alive host1 tgt 2>/dev/null; then
		host1_clean >/dev/null 2>&1 || true
	fi
	ls_nft_restore >/dev/null 2>&1 || true
	return "$rc"
}

# e2e_cleanup_only_host is --cleanup-only's part beyond lanesuite's sweep:
# host0's nvme-stas and autoconnector put back as an earlier run that was
# killed left them (their states are kept outside the run folders).
e2e_cleanup_only_host() {
	local out
	read_host_identity
	ship_helpers
	out=$(helper_host 0 host_cleanup "$CP_IP" 2>&1) ||
		die "host0's host_cleanup failed: $out"
	case "$out" in
	*cleaned*) log "  host0: nvme-stas and the autoconnector are as the lane had them" ;;
	*) die "host0's host_cleanup did not finish: $out" ;;
	esac
	out=$(helper_host 0 stas_units_restore 2>&1) ||
		die "the lane's own nvme-stas units could not be started again: $out"
	case "$out" in
	*units=restored* | *units=untouched*) ;;
	*) die "the lane's own nvme-stas units were not started again: $out" ;;
	esac
}

# ---------------------------------------------------------------------------
# The crash scan (E2E13)
# ---------------------------------------------------------------------------

# PANIC_PAT matches the first line of the report Go's runtime writes to a
# program's stderr, which is its log, when the program dies of a panic or a
# fatal error. A JSON record starts with a brace, so a record that holds
# either word inside a field never matches. Every dnv_tgt log is read for
# the sanitizer's and the failed asserts' lines instead (LANE_SANITIZER_RE,
# lanelib.sh).
PANIC_PAT='^(panic: |fatal error: )'

# panic_scan fails the case when a log of the run's roles holds a crash
# line: a Go program's panic or fatal error, a dnv_tgt's sanitizer report or
# failed assert. run_case calls it as each case ends, before the cleanup
# between cases moves the logs.
panic_scan() {
	stage crash "the crash scan of every program log and every dnv_tgt log"
	local out rc=0
	out=$(ls_helper crash_scan "$LANE_DIR" "$LANE_SANITIZER_RE" "$PANIC_PAT" 2>&1) || rc=$?
	case "$rc" in
	0) log "  no crash line in the logs of the run's roles" ;;
	1) die "a program crashed; its log holds:"$'\n'"$out" ;;
	*) die "the crash scan could not read the logs under $LANE_DIR (exit $rc): $out" ;;
	esac
}

# panic_dump prints, on the failure path, every crash line the roles' logs
# hold, so that a crash that failed a case through another check is named.
# It never fails.
panic_dump() {
	local out rc=0
	out=$(diag_lane_sudo bash "$LS_HELPER" crash_scan "$LANE_DIR" \
		"$LANE_SANITIZER_RE" "$PANIC_PAT" 2>&1) || rc=$?
	log "--- crash lines in the logs of the run's roles"
	case "$rc" in
	0) log "    (none)" ;;
	1) log "$out" ;;
	*) log "    (the scan did not finish: exit $rc) $out" ;;
	esac
	return 0
}

# panic_plant proves the scan at preflight, on planted sample logs in a
# scratch folder of the run folder: in a Go program's log, a record that
# holds both prefixes inside a field must not match and the two crash lines
# planted after it must; in a dnv_tgt's log (a log beside its .tgt file), a
# sanitizer line and a failed assert must, and a Go panic line must not.
panic_plant() {
	local d="$LANE_DIR/crash-plant" l="$LANE_LOCAL/crash-plant" out rc=0 want
	rm -rf "$l"
	mkdir -p "$l/r" || die "cannot make $l"
	printf '%s\n' \
		'{"level":"ERROR","msg":"tgt rpc","error":"panic: in a field\nfatal error: in a field"}' \
		'panic: planted by the preflight' 'goroutine 1 [running]:' \
		'fatal error: planted by the preflight' >"$l/r/agent.log"
	printf '%s\n' 'panic: not a dnv_tgt line' \
		'==1==ERROR: AddressSanitizer: planted by the preflight' \
		"dnv_tgt: x.c:1: f: Assertion \`0' failed." >"$l/r/tgt.log"
	printf 'mask=0x1\n' >"$l/r/tgt.tgt"
	lane_sudo mkdir -p "$d" && lane_copy "$d" "$l/r" ||
		die "planting the crash scan's sample logs on the lane failed"
	out=$(ls_helper crash_scan "$d" "$LANE_SANITIZER_RE" "$PANIC_PAT" 2>&1) || rc=$?
	lane_sudo rm -rf "$d" || true
	rm -rf "$l"
	want="r/agent.log:2:panic: planted by the preflight"
	want+=$'\n'"r/agent.log:4:fatal error: planted by the preflight"
	want+=$'\n'"r/tgt.log:2:==1==ERROR: AddressSanitizer: planted by the preflight"
	want+=$'\n'"r/tgt.log:3:dnv_tgt: x.c:1: f: Assertion \`0' failed."
	assert_eq "$rc" 1 "the crash scan's exit status on its planted samples"
	assert_eq "$(printf '%s\n' "$out" | LC_ALL=C sort)" \
		"$(printf '%s\n' "$want" | LC_ALL=C sort)" \
		"the crash scan's hits on its planted samples"
	log "  crash scan: its planted Go crash lines, sanitizer line and failed" \
		"assert are found, a field and another kind's line are not"
}

# ---------------------------------------------------------------------------
# Diagnostics on failure (e2e_integtest.md, Diagnostics on failure)
# ---------------------------------------------------------------------------
#
# Taken while every process still runs, before lanesuite's teardown: each
# role's dump (its dnv_tgt's RPC listings and its logs' tails), host1's
# listings, the suite's processes, kernel controllers and nftables table, the
# control plane's view of the pool, and the crash lines. Every call is
# bounded (DIAG_TIMEOUT) and none dies.
DIAG_TIMEOUT=60

# DIAG_DN registers the disk nodes a case wants dumped in full ("v:k").
DIAG_DN=()

# diag_lane_sudo CMD...: a command on the lane as root, bounded by
# DIAG_TIMEOUT.
diag_lane_sudo() {
	timeout "$DIAG_TIMEOUT" ssh -n "${DNV_SSH[@]}" "$LANE_DEST" "sudo $(lane_q "$@")"
}

diag_note_dn() { # <v> <k>
	DIAG_DN+=("$1:$2")
}

diag_banner() { # <what>
	log ""
	log "---------- $1 ----------"
}

# diag_ctl runs one dnvctl read for the dump, bounded, and prints its output
# or its error.
diag_ctl() { # <args…>
	local saved=$CTL_TIMEOUT
	CTL_TIMEOUT=$DIAG_TIMEOUT
	if ctl_try "$@" 2>/dev/null; then
		printf '%s\n' "$CTL_OUT" | head -c 60000 >&2
		log ""
	else
		log "  dnvctl $*: ${CTL_ERR:-no answer}"
	fi
	CTL_TIMEOUT=$saved
}

diagnostics() {
	local v role id pair
	QUIET=1
	diag_banner "the suite's processes on the lane"
	diag_lane_sudo bash "$LS_HELPER" procs "$LS_SUITE" >&2 2>&1 ||
		log "  (the process list did not answer)"
	diag_banner "the suite's kernel controllers (host0) and nftables table"
	ls_kh_ours >&2 2>&1 || true
	ls_nft_list >&2 2>&1 || true
	for role in cp0 $(for v in "${!CN[@]}"; do printf 'cn%s ' "$v"; done) \
		$(for v in "${!DN[@]}"; do printf 'dn%s ' "$v"; done) host0; do
		diag_banner "$role"
		diag_lane_sudo bash "$(role_helper "$role")" diag >&2 2>&1 ||
			log "  ($role's dump did not finish)"
	done
	diag_banner "host1 (the SPDK host process)"
	ls_tgt_listing host1 >&2 2>&1 || log "  (host1's listing did not answer)"
	host1_ctrls >&2 2>&1 || true
	ssh_sudo "$LANE_DEST" "tail -n 60 $(host_dir 1)/tgt.log" >&2 2>&1 || true
	for pair in "${DIAG_DN[@]}"; do
		diag_banner "disk node ${pair%%:*} agent ${pair#*:}"
		diag_ctl dn inspect --addr "$(dn_addr "${pair%%:*}" "${pair#*:}")"
		ssh_sudo "$LANE_DEST" "tail -n 200 $(dn_log "${pair%%:*}" "${pair#*:}")" >&2 2>&1 || true
	done
	if [ -n "$CLUSTER_ID" ]; then
		diag_banner "the control plane's view"
		diag_ctl cluster get-status --json
		diag_ctl sp get
		for id in "${CNTLR_IDS[@]}"; do
			diag_ctl cntlr inspect --id "$id"
		done
		diag_ctl sp inspect
	fi
	diag_banner "the last ANA reading: ${ANA_LAST:-(none read)} on ${ANA_CTRL:-(none)}"
	panic_dump
	QUIET=0
	return 0
}

# ---------------------------------------------------------------------------
# Setup, steps 1-12 (e2e_integtest.md, The cases, Setup)
# ---------------------------------------------------------------------------
#
# Step 1 — the lane taken, what an earlier run of the suite left swept, and
# the lane's preflight — is main's (preflight_lane, preflight_guests), but
# for its stage 01 in setup_infra. The rest is here, in two phases:
#
#   setup_infra   steps 1-3. The PROCESSES: host0's autoconnector masked, the
#                 four control-plane daemons, each controller node's dnv_tgt
#                 and agent, each disk node machine's dnv_tgt and agents on
#                 fresh image files, and host1's dnv_tgt. It is also the
#                 rebuild half of setup_between_cases.
#   setup_case    steps 4-12. Everything that lives in etcd or on the hosts,
#                 built from an EMPTY etcd (E2E11): the cluster, every node
#                 record, the pool, the volume, the subsystem, the namespace,
#                 host0's connection, the look at what the create wrote on
#                 the sides, and the SHA0 baseline.
#   setup         setup_infra, the node check (03c) and setup_case.
#   setup_between_cases
#                 the cleanup between cases + setup_infra + setup_case.
#
# Every case starts on fresh image files and fresh local stores: a new
# `cluster create` mints a new cluster id and new disk node ids, and a disk
# node's store is named by them (dnv-{c}-{dn}); an agent never creates a
# store over a disk whose store does not load (non-destructive creation), so
# the previous case's stores must go with their image files.
#
# SETUP FACTS THAT ARE LOAD-BEARING HERE
#  a. Against an EMPTY etcd `cluster get` answers NOT_FOUND (gateway_serving).
#  b. While an agent is still starting, the gateway's inline size probe of a
#     node create fails (ctl_create_try retries any failure).
#  c. The ids for `cntlr inspect --id` are in sp_conf.cntlr_id_list, parallel
#     to cntlr_list (sp_read_roles).
#  d. Nothing here asserts `sp_rev.revision == 1`: the sp worker's flips
#     bump it.
# ---------------------------------------------------------------------------

# --- state this section fills; the cases read it ----------------------------

# SP_ID is the sp_id `sp create` minted; SP_JSON the whole reply of the last
# `sp get` (sp_refresh, setup_wait_stack).
SP_ID=""
SP_JSON=""

# The cntlrs, as seven PARALLEL arrays indexed by position in cntlr_list
# (setup fact (c)); sp_read_roles fills them.
CNTLR_IDS=()
CNTLR_ADDRS=()
CNTLR_TRADDRS=()
CNTLR_TRSVCIDS=()
CNTLR_DISABLED=()
CNTLR_PRIMARY=()
CNTLR_ERR_EPOCH=()

# The two roles, resolved by sp_read_roles: *_POS the position in those
# arrays, *_CN the controller node's index (cn<v>).
PRIMARY_POS=-1
PRIMARY_CNTLR_ID=""
PRIMARY_ADDR=""
PRIMARY_TRADDR=""
PRIMARY_TRSVCID=""
PRIMARY_CN=-1
STANDBY_POS=-1
STANDBY_CNTLR_ID=""
STANDBY_ADDR=""
STANDBY_TRADDR=""
STANDBY_TRSVCID=""
STANDBY_CN=-1

# The controller nodes carrying no cntlr (where AR7 lands).
IDLE_CN_LIST=()
IDLE_CN=-1

# The host-facing subsystem and the volume setup builds; both names are bare
# jq identifiers on purpose (`.name_to_td.t0`).
SS0="$NQN_IT:ss0"
SS0_ID=""
TD0=t0
TD0_ID=""
TD0_SIZE=""
NS1_ID=""

# The baseline (setup step 12): SHA0 is the digest every later stage
# compares against; PATTERN0 the file on host0 that produced it.
BASELINE_MIB=4
PATTERN0=""
SHA0=""

# Scratch of the progress-reporting predicates.
SIDES_LEFT=-1
STACK_LAST=""
DISC_WANT=""
DISC_LAST=""
DISC_JSON=""

# --- jq path fragments, so no filter spells the walk out twice --------------
#
# SP_GRP_PATH walks the slices outermost and, within each slice, the
# metadata group (concat member 0) before the data groups. SP_LEG_PATH is
# each group's leg_list, the mirror's legs. `sp get` holds no other leg of
# the pool: a repair's new leg lives in its repair until the finish.
SP_GRP_PATH='.slice_list[] | (.meta_grp_list[], .data_grp_list[])'
SP_LEG_PATH="$SP_GRP_PATH | .leg_list[]"
SP_SIDE_PATH="$SP_LEG_PATH | .side_list[]"

# A side's disk node machine: its addr_port's address (each machine has its
# own, DN_IP).
SP_SIDE_VM='.addr_port | split(":") | .[0]'

# How many sides are not provisioned yet (setup step 7's poll).
SP_UNPROV_CNT="[$SP_SIDE_PATH | select(.provisioned | not)] | length"

# ---------------------------------------------------------------------------
# Setup steps 1-3 — the infrastructure phase
# ---------------------------------------------------------------------------

setup_infra() {
	local h maskout v
	SETUP_DONE=1
	CASE=setup

	stage 01 "host0's folder and launcher; its autoconnector masked (rule 6)"
	# host0's folder holds its patterns and its writers' files, and its
	# launcher starts the writers a case leaves running (lane_detach).
	ls_role_up host0 || die "host0's folder and launcher could not be made"
	# The result is ASSERTED: `mask` reports the two units' real states when
	# either is not masked.
	maskout=$(helper_host 0 mask) ||
		die "host0: the mask verb itself failed; rule 6 cannot be satisfied"
	assert_eq "$maskout" masked \
		"host0: the nvmf-connect@.service and nvmf-connect.target masks (rule 6)"

	stage 02 "start etcd, dnv-gateway, dnv-worker and dnv-cdc on cp0 ($CP_IP)"
	start_cp_daemons
	# The gateway SERVES: NOT_FOUND is the healthy answer (setup fact (a)).
	wait_until "$WAIT_CP_READY" \
		"the gateway on $CP_IP:$GW_PORT to answer \`cluster get\`" \
		gateway_serving

	stage 03 "start ${#CN[@]} controller nodes, $DN_VM_CNT disk node machines ($DNS_PER_VM agents each) and host1, each node its dnv_tgt first ($NODE_BUILD builds)"
	for v in "${!CN[@]}"; do
		start_cn_agent "$v"
	done
	for v in "${!DN[@]}"; do
		start_dn_vm "$v"
	done
	start_host1
	# Every agent runs, and nothing else: no process of a role that should
	# not be there (lanesuite.sh's mark).
	local want=$((CN_CNT + DN_TOTAL)) n
	n=$(ls_proc_list | awk '$2 ~ /\/agent[0-9]*$/' | wc -l) ||
		die "the suite's process list did not answer"
	assert_eq "$n" "$want" "agents running ($CN_CNT cn, $DN_TOTAL dn)"
}

# setup_node_check is the node check (e2e_integtest.md, Preflight; dnagent.md
# CM5): once, in the first setup, after every node started and before the
# pool create, `dnv-agent check dn` against each disk node machine's
# dnv_tgt with its first agent's image file, and `dnv-agent check cn` against
# each controller node's (lanesuite.sh's ls_node_check: the settings folder
# holds what each dnv_tgt runs with, and a controller node's check takes the
# role's address as its leg source address). A check that does not exit 0
# fails the run with its report; a row the lane cannot hold by its nature
# (the shared hugepage pool, a role with no peer role's files) is judged by
# node_check_ok. A controller node's report holds its `leg source address`
# row once, and the row is ok: a missing row (the check given no address), a
# warning (the bind not read) or a second row fails the run.
setup_node_check() {
	CASE=setup
	stage 03c "dnv-agent check on every disk node machine and controller node"
	local v out rc
	for v in "${!DN[@]}"; do
		rc=0
		out=$(ls_node_check "dn$v" 0) || rc=$?
		node_check_ok "dn$v" "$out" "$rc"
	done
	for v in "${!CN[@]}"; do
		rc=0
		out=$(ls_node_check "cn$v") || rc=$?
		node_check_ok "cn$v" "$out" "$rc" 'leg source address'
	done
}

# NODE_CHECK_LANE_ROWS are the node check's rows the lane cannot pass by its
# nature, matched on the row's name: the hugepage pool is the lane's shared
# one, raised for every dnv_tgt of the run together (lanesuite.sh's
# ls_setup), and its count against one role's -s is not this role's; the
# transport caps are judged against the controller nodes' configs of
# /etc/dnv, which a role's settings folder holds only for its own role. A
# failed such row is logged, not fatal; every other failed row is. Both rows
# are held where they can pass: the runner's nodecheck run
# (integtest/nodecheck_lane.sh) checks each role's dnv_tgt with the kit's
# files as a machine of both roles holds them, on the pool node.env asks,
# and fails on either row.
NODE_CHECK_LANE_ROWS='hugepage|transport'

# node_check_ok judges one node's check report; <row>, when given, names a
# row the report must hold once, at level ok, whose detail it logs.
node_check_ok() { # <node> <json> <rc> [row]
	local failed lane warned n row
	failed=$(printf '%s' "$2" | "$JQ" -r --arg x "$NODE_CHECK_LANE_ROWS" '[.results[]
		| select(.level == "fail") | select(.name | test($x) | not)
		| "\(.name): \(.detail) (fix: \(.fix))"] | join("; ")' 2>/dev/null) ||
		die "$1: the node check printed no report (exit $3): $2"
	lane=$(printf '%s' "$2" | "$JQ" -r --arg x "$NODE_CHECK_LANE_ROWS" '[.results[]
		| select(.level == "fail") | select(.name | test($x))
		| "\(.name): \(.detail)"] | join("; ")')
	[ -z "$failed" ] ||
		die "$1: the node check exits $3: $failed"
	if [ "$3" != 0 ] && [ -z "$lane" ]; then
		die "$1: the node check exits $3 with no failed row: $2"
	fi
	[ -z "$lane" ] || log "  $1: rows the lane cannot hold by its nature fail: $lane"
	if [ -n "${4:-}" ]; then
		n=$(printf '%s' "$2" | "$JQ" -r --arg r "$4" \
			'[.results[] | select(.name == $r)] | length')
		row=$(printf '%s' "$2" | "$JQ" -r --arg r "$4" '[.results[]
			| select(.name == $r) | "\(.level): \(.detail)"] | join("; ")')
		[ "$n" = 1 ] ||
			die "$1: the node check reports $n rows '$4', not one${row:+: $row}"
		case $row in
		'ok: '*) log "  $1: $4 ${row#ok: }" ;;
		*) die "$1: the node check's row '$4' is not ok: $row" ;;
		esac
	fi
	warned=$(jq_of "$2" '[.results[] | select(.level == "warn") |
		"\(.name): \(.detail)"] | join("; ")')
	[ -z "$warned" ] || log "  $1: node check warns: $warned"
	log "  $1: node check ok"
}

# ---------------------------------------------------------------------------
# Setup step 4 — the cluster
# ---------------------------------------------------------------------------

setup_create_cluster() {
	stage 04 "cluster create --name $CLUSTER --extent-size $EXTENT_SIZE"
	local minted
	ctl_ok cluster create --name "$CLUSTER" --extent-size "$EXTENT_SIZE"
	minted=$(jq_of "$CTL_OUT" '.cluster_id')

	ctl_ok cluster get --name "$CLUSTER"
	CLUSTER_ID=$(jq_of "$CTL_OUT" '.cluster_id')
	case "$CLUSTER_ID" in
	'' | *[!0-9]*)
		die "cluster get returned cluster_id '$CLUSTER_ID', which is not a" \
			"decimal id; every name of this run is formatted from it"
		;;
	esac
	assert_eq "$CLUSTER_ID" "$minted" \
		"cluster get's cluster_id vs the CreateCluster reply's"
	assert_field "$CTL_OUT" '.cluster_name' "$CLUSTER" "cluster get's name"

	# What `--extent-size` bought: the operator's size on the default bin
	# ladder (an extent-size-only request takes the four default shifts).
	assert_field "$CTL_OUT" '.cluster_conf.dn_bin_conf.extent_size' \
		"$EXTENT_SIZE" "cluster_conf.dn_bin_conf.extent_size (uint64, a JSON string)"
	assert_field "$CTL_OUT" '.cluster_conf.dn_bin_conf.bin0_shift' 0 \
		"the default bin ladder survives an extent-size-only create (bin0)"
	assert_field "$CTL_OUT" '.cluster_conf.dn_bin_conf.bin1_shift' 4 \
		"the default bin ladder survives an extent-size-only create (bin1)"
	assert_field "$CTL_OUT" '.cluster_conf.dn_bin_conf.bin2_shift' 8 \
		"the default bin ladder survives an extent-size-only create (bin2)"
	assert_field "$CTL_OUT" '.cluster_conf.dn_bin_conf.bin3_shift' 12 \
		"the default bin ladder survives an extent-size-only create (bin3)"
	# The stripe unit the create resolved for the unit it was not given:
	# common.DefaultStripeUnit, the largest a pool that names none takes.
	CLUSTER_STRIPE=$(jq_of "$CTL_OUT" \
		'.cluster_conf.bdev_conf.stripe_conf.unit')
	assert_eq "$CLUSTER_STRIPE" "$DEFAULT_STRIPE_SIZE" \
		"cluster_conf's stripe unit is common.DefaultStripeUnit"
	log "  cluster_id $CLUSTER_ID = $(hex16 "$CLUSTER_ID") in every name;" \
		"stored stripe unit $CLUSTER_STRIPE"
}

# ---------------------------------------------------------------------------
# Setup step 5 — the node records
# ---------------------------------------------------------------------------

setup_register_nodes() {
	stage 05 "register $DN_TOTAL disk nodes and $CN_CNT controller nodes"
	local v k addr

	# E2E4: every agent of disk node machine v registers --location dn<v>, so
	# that a group's legs land on different machines (a scan returns at most
	# one candidate per location). The four --tr-* values are the agent's
	# own listener (DnConf.nvme_tr_conf), where the primary attaches its leg
	# controllers.
	for v in "${!DN[@]}"; do
		for ((k = 0; k < DNS_PER_VM; k++)); do
			addr=$(dn_addr "$v" "$k")
			wait_until "$WAIT_AGENT" \
				"dn create $addr to be accepted (the gateway calls that agent's GetDnSize inline)" \
				ctl_create_try dn create --addr "$addr" \
				--tr-type tcp --adr-fam ipv4 \
				--tr-addr "${DN_IP[$v]}" --tr-svc-id "$(dn_trsvcid "$k")" \
				--location "$(dn_location "$v")"
		done
		log "  dn$v: $DNS_PER_VM disk nodes at location $(dn_location "$v")"
	done

	# Every controller node registers --location cn<v>: each its own failure
	# domain, so the CNTLR_CNT cntlrs land on CNTLR_CNT nodes.
	for v in "${!CN[@]}"; do
		addr=$(cn_addr "$v")
		wait_until "$WAIT_AGENT" \
			"cn create $addr to be accepted (the gateway calls that agent's GetCnSize inline)" \
			ctl_create_try cn create --addr "$addr" \
			--tr-type tcp --adr-fam ipv4 \
			--tr-addr "${CN_IP[$v]}" --tr-svc-id "$CN_TRSVCID" \
			--location "$(cn_location "$v")"
	done
	log "  $CN_CNT controller nodes registered"

	# Readiness from the typed rows: each disk node's disk, listener, local
	# store and store (made: dnv-{c}-{dn} on its image file, the extent as
	# its cluster), and its dnv_tgt read; each controller node's listener
	# and local store and its dnv_tgt read.
	for v in "${!DN[@]}"; do
		for ((k = 0; k < DNS_PER_VM; k++)); do
			NODE_READY_LAST=""
			wait_until "$WAIT_PROVISION" \
				"dn$v agent $k at $(dn_addr "$v" "$k") to report disk, listener, local store and store OK" \
				dn_node_ready "$v" "$k"
			# The store's typed fields: its cluster is the extent, and it
			# holds one cluster fewer than the image file (its first extent
			# is its metadata's).
			assert_field "$CTL_OUT" '.dn_info.lvstore.cluster_size' "$EXTENT_SIZE" \
				"dn$v agent $k: its store's cluster is the extent"
			assert_field "$CTL_OUT" '.dn_info.lvstore.total_data_clusters' \
				"$(((LS_DISK_GIB << 30) / EXTENT_SIZE - 1))" \
				"dn$v agent $k: its store's data clusters (the image file's extents, less the metadata's)"
			assert_field "$CTL_OUT" '.dn_info.disk_counts.free_ext_cnt' \
				"$(((LS_DISK_GIB << 30) / EXTENT_SIZE - 1))" \
				"dn$v agent $k: every extent free"
		done
		log "  dn$v: $DNS_PER_VM disk nodes ready, each with its own listener on ${DN_IP[$v]}"
	done
	for v in "${!CN[@]}"; do
		NODE_READY_LAST=""
		wait_until "$WAIT_PROVISION" \
			"cn$v ($(cn_addr "$v")) to report its listener and local store OK" \
			cn_node_ready "$v"
	done
	log "  every node ready; each agent reads its dnv_tgt"
}

# ---------------------------------------------------------------------------
# Setup step 6 — the storage pool, and every assertion on its shape
# ---------------------------------------------------------------------------

# sp_thresholds selects the event_threshold set the NEXT `sp create` will
# carry; sp_shape the slice count it builds. main calls both before setup
# and before each setup_between_cases. An unknown case DIES rather than
# defaulting.
sp_thresholds() { # <case name>
	case "$1" in
	react | legs3)
		THR_SET=reacting
		THR_PRIMARY=$THR_REACT_PRIMARY
		THR_CNTLR=$THR_REACT_CNTLR
		THR_SIDE=$THR_REACT_SIDE
		THR_LEG=$THR_REACT_LEG
		THR=$THR_REACT
		;;
	cutoff | many)
		[ -n "$THR_CUT_PRIMARY" ] ||
			die "sp_thresholds $1 before read_constants: the cutoff" \
				"set's primary threshold is not known yet"
		THR_SET=cutoff
		THR_PRIMARY=$THR_CUT_PRIMARY
		THR_CNTLR=$THR_CUT_CNTLR
		THR_SIDE=$THR_CUT_SIDE
		THR_LEG=$THR_CUT_LEG
		THR=$THR_CUT
		;;
	soak)
		# The shipped thresholds: the create names none, so the pool stores
		# none and each resolves to its default when read.
		THR_SET=shipped
		THR_PRIMARY=0
		THR_CNTLR=0
		THR_SIDE=0
		THR_LEG=0
		THR=""
		;;
	reboot)
		THR_SET=reboot
		THR_PRIMARY=$THR_REBOOT_PRIMARY
		THR_CNTLR=$THR_REBOOT_CNTLR
		THR_SIDE=$THR_REBOOT_SIDE
		THR_LEG=$THR_REBOOT_LEG
		THR=$THR_REBOOT
		;;
	smoke | ops | copy | upgrade)
		THR_SET=quiet
		THR_PRIMARY=$THR_QUIET_PRIMARY
		THR_CNTLR=$THR_QUIET_CNTLR
		THR_SIDE=$THR_QUIET_SIDE
		THR_LEG=$THR_QUIET_LEG
		THR=$THR_QUIET
		;;
	*)
		die "sp_thresholds has no event_threshold set for case '$1'"
		;;
	esac
	log ""
	log "=== thresholds for the $1 case's sp: the $THR_SET set, $THR"
}

# SP_FILL_RATE is the `sp create` words of the pool's fill rate (a pool field
# fixed at its create: BdevConf.fill_rate_mib_s, which the controller node
# gives every mirror of the pool and sets again at every converge): the copy
# case's COPY_FILL_RATE_MIB_S, which holds its copies slow enough to be
# watched, the react case's REACT_FILL_RATE, which holds a fill in flight
# until the fault of react 07b and 10 meets it, and none for any other case
# (no cap).
SP_FILL_RATE=""

sp_shape() { # <case name>
	SP_FILL_RATE=""
	if [ "$1" = copy ] && [ -n "${COPY_FILL_RATE_MIB_S:-}" ]; then
		SP_FILL_RATE="--fill-rate-mib-s $COPY_FILL_RATE_MIB_S"
	elif [ "$1" = react ] && [ -n "${REACT_FILL_RATE:-}" ]; then
		SP_FILL_RATE="--fill-rate-mib-s $REACT_FILL_RATE"
	fi
	SLICE_CNT=$RUN_SLICE_CNT
	GRP_CNT=$RUN_GRP_CNT
	SP_ZERO_BYTES=$RUN_SP_ZERO_BYTES
	RUN_CAP_BYTES=$RUN_SHAPE_CAP_BYTES
	TD_UNIT=$RUN_TD_UNIT
	case "$1" in
	react)
		SLICE_CNT=$REACT_SLICE_CNT
		GRP_CNT=$REACT_GRP_CNT
		SP_ZERO_BYTES=$REACT_SP_ZERO_BYTES
		RUN_CAP_BYTES=$REACT_RUN_CAP_BYTES
		TD_UNIT=$REACT_TD_UNIT
		if [ "$REACT_SLICE_CNT" != "$RUN_SLICE_CNT" ]; then
			log "  react builds $REACT_SLICE_CNT slices, its cap" \
				"REACT_SLICE_CAP, not the run's $RUN_SLICE_CNT"
		fi
		;;
	soak) RUN_CAP_BYTES=$SOAK_RUN_CAP_BYTES ;;
	many) RUN_CAP_BYTES=$MANY_RUN_CAP_BYTES ;;
	esac
}

setup_create_sp() {
	stage 06 "sp create — $SLICE_CNT slices, $LEGS leg(s) a group, $GRP_CNT groups, $((GRP_CNT * LEGS)) sides"

	# ctl_timeout: the heaviest call of the suite (a DN candidate scan per
	# group, then one transaction of many compares). $THR is UNQUOTED so it
	# splits into its eight words; the read-backs below assert them one
	# field at a time. No --stripe-size: the pool takes the cluster's unit
	# narrowed to its slice count, which the stored conf is checked against.
	# shellcheck disable=SC2086
	ctl_timeout 180 ctl_ok sp create \
		--cntlr-cnt "$CNTLR_CNT" --slice-cnt "$SLICE_CNT" \
		--init-ext-cnt "$INIT_EXT_CNT" --slots "$SLOTS" \
		--legs "$LEGS" $THR $SP_FILL_RATE
	SP_ID=$(jq_of "$CTL_OUT" '.sp_id')
	case "$SP_ID" in
	'' | *[!0-9]*) die "sp create returned sp_id '$SP_ID'" ;;
	esac

	sp_refresh
	assert_field "$SP_JSON" '.sp_name' "$SP" "sp get's sp_name"
	assert_field "$SP_JSON" '.sp_conf.sp_id' "$SP_ID" \
		"sp_conf.sp_id vs the CreateStoragePool reply"
	assert_ge "$(sp_field '.sp_rev.revision')" 1 "sp_rev.revision"

	# --- the slice / group / leg / side shape ------------------------------
	#
	# Per slice one metadata group (concat member 0, the store's metadata
	# region) and one data group of init_ext_cnt extents, each a mirror of
	# LEGS legs with one side each.
	assert_field "$SP_JSON" '.slice_list | length' "$SLICE_CNT" "slices"
	assert_field "$SP_JSON" '.sp_conf.slice_id_list | length' "$SLICE_CNT" \
		"sp_conf.slice_id_list"
	assert_jq "$SP_JSON" \
		"[.slice_list[].slice_idx] | sort == [range(0; $SLICE_CNT)]" \
		"the slices are slice_idx 0..$((SLICE_CNT - 1)) with no gap"
	assert_jq "$SP_JSON" \
		'[.slice_list[]
		  | select((.meta_grp_list | length) != 1
		           or (.data_grp_list | length) != 1)] | length == 0' \
		"every slice has exactly one metadata group and one data group"
	assert_field "$SP_JSON" "[$SP_GRP_PATH] | length" "$GRP_CNT" \
		"groups (2 per slice)"
	assert_jq "$SP_JSON" \
		"[.slice_list[] | .data_grp_list[] | select(.ext_cnt != \"$INIT_EXT_CNT\")] | length == 0" \
		"every data group is --init-ext-cnt = $INIT_EXT_CNT extents"
	assert_jq "$SP_JSON" \
		"[$SP_GRP_PATH | select((.leg_list | length) != $LEGS)] | length == 0" \
		"every group's mirror has $LEGS leg(s)"
	assert_jq "$SP_JSON" \
		"[$SP_LEG_PATH | select((.side_list | length) != 1)] | length == 0" \
		"every leg has exactly one side"
	assert_jq "$SP_JSON" \
		"[$SP_GRP_PATH | select((.data_size | tonumber) <= 0
		  or (.data_size | tonumber) > (.ext_cnt | tonumber) * $EXTENT_SIZE)] | length == 0" \
		"every group's mirror data fits in its sides' extents (data_size)"
	assert_field "$SP_JSON" '.sp_conf.repair_name_list | length' 0 \
		"a fresh sp has no repair"

	# Every side of the WHOLE pool is on a DISTINCT disk node (the create's
	# black list grows with every pick), and the legs of one group are on
	# LEGS different machines (E2E4: a scan returns at most one candidate
	# per location).
	assert_field "$SP_JSON" "[$SP_SIDE_PATH] | length" "$((GRP_CNT * LEGS))" \
		"sides"
	assert_field "$SP_JSON" "[$SP_SIDE_PATH | .addr_port] | unique | length" \
		"$((GRP_CNT * LEGS))" \
		"DISTINCT disk nodes carrying a side (the black list grows with every pick)"
	assert_jq "$SP_JSON" \
		"[$SP_GRP_PATH
		  | select(([.leg_list[] | .side_list[] | $SP_SIDE_VM]
		            | unique | length) != $LEGS)] | length == 0" \
		"the $LEGS leg(s) of every group are on $LEGS different disk node machines (E2E4)"

	# --- the cntlrs --------------------------------------------------------
	assert_field "$SP_JSON" '.cntlr_list | length' "$CNTLR_CNT" "cntlrs"
	assert_field "$SP_JSON" '[.cntlr_list[] | select(.primary)] | length' 1 \
		"exactly one primary cntlr"
	assert_field "$SP_JSON" '[.cntlr_list[] | select(.disabled)] | length' 0 \
		"no cntlr is created disabled"
	assert_field "$SP_JSON" '[.cntlr_list[].addr_port] | unique | length' \
		"$CNTLR_CNT" "the cntlrs are on distinct controller nodes"
	assert_jq "$SP_JSON" ".sp_conf.cntlid_slot_list == [$SLOTS]" \
		"sp_conf.cntlid_slot_list is --slots as given"
	assert_jq "$SP_JSON" \
		"[.cntlr_list[].cntlid_slot] == .sp_conf.cntlid_slot_list[0:$CNTLR_CNT]" \
		"cntlr i carries cntlid_slot_list[i]"
	# The pool's term: the first primary's primary_revision, never zero.
	assert_jq "$SP_JSON" \
		'[.cntlr_list[] | select(.primary) | .primary_revision | tonumber] | first > 0' \
		"the first primary's primary_revision, the pool's term, is set"

	# --- the conf that was actually stored ---------------------------------
	# The stripe unit, read back: the cluster's narrowed to the largest power
	# of two whose product with the slice count is within
	# common.MaxNvmeTcpCmdBytes (model.FitStripe).
	STRIPE_SIZE=$(sp_field '.sp_conf.bdev_conf.stripe_conf.unit')
	case "$STRIPE_SIZE" in
	'' | *[!0-9]* | 0) die "the sp stores stripe unit '$STRIPE_SIZE'" ;;
	esac
	assert_le "$((SLICE_CNT * STRIPE_SIZE))" "$MAX_NVME_TCP_CMD_BYTES" \
		"the sp's stripe unit $STRIPE_SIZE x $SLICE_CNT slices is within common.MaxNvmeTcpCmdBytes"
	assert_le "$STRIPE_SIZE" "$CLUSTER_STRIPE" \
		"the sp's stripe unit is at most the cluster's $CLUSTER_STRIPE"
	assert_eq "$((STRIPE_SIZE & (STRIPE_SIZE - 1)))" 0 \
		"the sp's stripe unit $STRIPE_SIZE is a power of two"
	if [ "$STRIPE_SIZE" != "$CLUSTER_STRIPE" ]; then
		assert_ge "$((2 * SLICE_CNT * STRIPE_SIZE))" \
			"$((MAX_NVME_TCP_CMD_BYTES + 1))" \
			"the sp's stripe unit $STRIPE_SIZE is the largest the bound allows at $SLICE_CNT slices"
	fi
	assert_eq "$((TD_UNIT % (SLICE_CNT * STRIPE_SIZE)))" 0 \
		"TD_UNIT $TD_UNIT is a whole number of slice_cnt x stripe unit"
	# The pool's mirror and store: LEGS legs, the default region and store
	# cluster (the create names neither), the lease timers the defaults.
	assert_field "$SP_JSON" '.sp_conf.bdev_conf.redund_conf.redund_mirror.leg_cnt' \
		"$LEGS" "the pool's mirrors have --legs $LEGS legs"
	assert_field "$SP_JSON" '.sp_conf.bdev_conf.redund_conf.redund_mirror.region_size' \
		"$DEFAULT_MIRROR_REGION_SIZE" "the mirror's region, common.DefaultMirrorRegionSize"
	STORE_CLUSTER=$(sp_field '.sp_conf.bdev_conf.store_conf.cluster_size')
	assert_eq "$STORE_CLUSTER" "$DEFAULT_STORE_CLUSTER_SIZE" \
		"the slice stores' cluster, common.DefaultStoreClusterSize"
	assert_field "$SP_JSON" '.sp_conf.bdev_conf.lease_conf.lease_ms' \
		"$DEFAULT_LEASE_MS" "the mirrors' lease, common.DefaultLeaseMs"
	assert_field "$SP_JSON" '.sp_conf.bdev_conf.fill_rate_mib_s // 0' \
		"$(sp_fill_rate_want)" "the pool's fill rate"
	log "  stored stripe unit $STRIPE_SIZE (the cluster's $CLUSTER_STRIPE at" \
		"$SLICE_CNT slices); store cluster $STORE_CLUSTER; td unit $TD_UNIT"
	# CreateStoragePool stores EventThreshold exactly as sent; a create that
	# names no threshold sends none, which reads as zeros.
	assert_field "$SP_JSON" '.sp_conf.event_threshold.primary_unhealthy // 0' \
		"$THR_PRIMARY" "event_threshold.primary_unhealthy (uint32, a bare number)"
	assert_field "$SP_JSON" '.sp_conf.event_threshold.cntlr_unhealthy // 0' \
		"$THR_CNTLR" "event_threshold.cntlr_unhealthy"
	assert_field "$SP_JSON" '.sp_conf.event_threshold.side_unhealthy // 0' \
		"$THR_SIDE" "event_threshold.side_unhealthy"
	assert_field "$SP_JSON" '.sp_conf.event_threshold.leg_unhealthy // 0' \
		"$THR_LEG" "event_threshold.leg_unhealthy"
	assert_field "$SP_JSON" '.sp_conf.sp_level' SP_LEVEL_READWRITE \
		"a fresh sp is at SP_LEVEL_READWRITE"
	assert_field "$SP_JSON" '.sp_conf.deleting' false "a fresh sp is not deleting"

	sp_read_roles
}

# sp_fill_rate_want: the fill rate the pool must store, 0 for none.
sp_fill_rate_want() {
	if [ -n "$SP_FILL_RATE" ]; then
		printf '%s' "${SP_FILL_RATE#--fill-rate-mib-s }"
	else
		printf '0'
	fi
}

# ---------------------------------------------------------------------------
# Setup step 7 — provisioning, the primary's stack, the standby's shape
# ---------------------------------------------------------------------------

# setup_assert_standby holds a standby's reply to doc/llm/cnagent.md, The
# standby, the release and the deposed primary: a CntlrInfo, no stack left by
# its sweep, and no leg, mirror, concat, store or volume of the pool — its
# gates have no base and it attaches legs only once it takes the role over.
setup_assert_standby() { # <the standby's cntlr inspect reply>
	local doc=$1
	assert_field "$doc" '.cntlr_info | type' object \
		"the standby's InspectCntlr reply carries a CntlrInfo"
	assert_field "$doc" '.cntlr_info.stack_left // false' false \
		"the standby's sweep left no stack"
	assert_field "$doc" '(.cntlr_info.leg_id_to_leg // {}) | length' 0 \
		"a standby connects no leg"
	assert_field "$doc" '(.cntlr_info.grp_id_to_mirror // {}) | length' 0 \
		"a standby runs no mirror"
	assert_field "$doc" '(.cntlr_info.slice_id_to_concat // {}) | length' 0 \
		"a standby builds no concat"
	assert_field "$doc" '(.cntlr_info.slice_id_to_store // {}) | length' 0 \
		"a standby loads no store"
	assert_field "$doc" '(.cntlr_info.td_id_to_volume // {}) | length' 0 \
		"a standby holds no volume"
	assert_field "$doc" '.cntlr_info.term_served // "0"' 0 \
		"a standby serves no term"
}

setup_wait_stack() {
	stage 07 "wait: $((GRP_CNT * LEGS)) sides provisioned, then the primary's stack and the standby's shape"

	# A side is exported only once its disk node reports its lvol ready and
	# the sp worker flips Side.provisioned; until then no cntlr builds on it.
	SIDES_LEFT=-1
	wait_until "$WAIT_BUILD" \
		"every one of the $((GRP_CNT * LEGS)) sides of $SP to be provisioned" \
		sp_sides_provisioned
	SP_JSON=$CTL_OUT
	assert_field "$SP_JSON" "$SP_UNPROV_CNT" 0 "unprovisioned sides"
	sp_read_roles
	sp_totals

	assert_eq "$CNTLR_CNT" 2 \
		"setup's standby wait is written for a cntlr_cnt of 2"

	# NEITHER WAIT BELOW IS PINNED TO A CNTLR ID, and the stage exits only
	# when the primary holds a complete stack NOW: under react's threshold set
	# a failover during this build is expected, and the role can move in the
	# second wait, after the first has asserted a complete stack. The pair
	# runs in a loop bounded by SETUP_STACK_ROUNDS.
	local round=0 built="" t0 t1
	t0=$(ls_now)
	while :; do
		round=$((round + 1))
		if [ "$round" -gt "$SETUP_STACK_ROUNDS" ]; then
			die "the primary role of $SP moved after every one of" \
				"$SETUP_STACK_ROUNDS complete builds: this sp is not" \
				"converging under the $THR_SET threshold set ($THR)"
		fi
		stack_wait_reset
		wait_until "$WAIT_BUILD" \
			"the primary of $SP (cntlr $PRIMARY_CNTLR_ID on cn$PRIMARY_CN as this wait begins) to build its stores, concats, mirrors and legs and serve its term" \
			primary_stack_ready
		built=$PRIMARY_WAIT_ID
		assert_field "$CTL_OUT" '(.cntlr_info.slice_id_to_store // {}) | length' \
			"$SLICE_CNT" "the primary reports one store row per slice"
		assert_field "$CTL_OUT" '(.cntlr_info.grp_id_to_mirror // {}) | length' \
			"$SP_GRP_TOTAL" "the primary reports one mirror row per group"
		assert_field "$CTL_OUT" '(.cntlr_info.grp_id_to_mirror_info // {}) | length' \
			"$SP_GRP_TOTAL" "the primary reports every mirror's typed status"
		assert_jq "$CTL_OUT" \
			"[(.cntlr_info.grp_id_to_mirror_info // {})[]
			  | select(.state != \"MIRROR_STATE_RUNNING\" or (.lease.held | not)
			           or (.term != \"$SP_TERM\"))] | length == 0" \
			"every mirror of the primary runs at the pool's term $SP_TERM with its lease held"
		assert_jq "$CTL_OUT" \
			"[(.cntlr_info.slice_id_to_store_info // {})[]
			  | select(.cluster_size != \"$STORE_CLUSTER\")] | length == 0" \
			"every slice store's cluster is the pool's $STORE_CLUSTER"
		assert_ge "$(jq_of "$CTL_OUT" '.applied_revision')" 1 \
			"the primary has accepted at least one SyncupCntlr revision"

		# The roles are re-read: the wait may have followed a failover.
		sp_refresh
		sp_read_roles
		sp_totals
		if [ "$PRIMARY_CNTLR_ID" != "$built" ]; then
			log "!!! the primary moved again the moment its stack was" \
				"complete: cntlr $built built it, cntlr $PRIMARY_CNTLR_ID" \
				"holds the role now; that was round $round of $SETUP_STACK_ROUNDS."
			continue
		fi

		stack_wait_reset
		wait_until "$WAIT_BUILD" \
			"the standby of $SP (cntlr $STANDBY_CNTLR_ID on cn$STANDBY_CN as this wait begins) to hold no stack" \
			standby_shape_ready
		setup_assert_standby "$CTL_OUT"

		# THE EXIT CONDITION: the primary HOLDS a complete stack now.
		sp_refresh
		sp_read_roles
		sp_totals
		if [ "$PRIMARY_CNTLR_ID" != "$built" ]; then
			log "!!! the primary moved while the standby's shape was being" \
				"waited on; round $round of $SETUP_STACK_ROUNDS."
			continue
		fi
		STACK_LAST=""
		sp_totals_poll || die "sp get failed after the stack waits"
		if ! cntlr_stack_matches "$PRIMARY_CNTLR_ID"; then
			log "!!! cntlr $PRIMARY_CNTLR_ID is primary again but no longer" \
				"holds the stack it built; round $round of $SETUP_STACK_ROUNDS."
			continue
		fi
		break
	done
	t1=$(ls_now)
	log "  $(ls_pause "the pool's first serve: sides provisioned to the primary serving its term" "$t0" "$t1")"
	if [ "$SP_REPAIR_TOTAL" != 0 ] ||
		[ "$SP_LEG_TOTAL" != "$((GRP_CNT * LEGS))" ]; then
		log "!!! this build did not produce the fresh-sp shape:" \
			"$SP_LEG_TOTAL legs and $SP_REPAIR_TOTAL repair(s) against" \
			"$((GRP_CNT * LEGS)) legs and none. A reaction fired during setup;" \
			"the sp carries the $THR_SET threshold set ($THR)."
	fi
}

# ---------------------------------------------------------------------------
# Setup step 8 — the thin device
# ---------------------------------------------------------------------------

setup_create_td() {
	# A volume's size must be a positive multiple of slice_cnt x stripe
	# unit, of which TD_UNIT is a whole number; t0 is four of them.
	TD0_SIZE=$((4 * TD_UNIT))
	stage 08 "td create --name $TD0 --size $TD0_SIZE ($((TD0_SIZE / 1048576)) MiB, 4 x TD_UNIT)"
	ctl_ok td create --name "$TD0" --size "$TD0_SIZE"
	TD0_ID=$(jq_of "$CTL_OUT" '.td_id')
	case "$TD0_ID" in
	'' | *[!0-9]*) die "td create returned td_id '$TD0_ID'" ;;
	esac

	# The gateway always writes `created` false; only the sp worker flips it,
	# once the primary reports the volume's lvol in every slice.
	wait_until "$WAIT_PROVISION" "$TD0 to report created" td_created "$TD0"
	assert_field "$CTL_OUT" '.name_to_td | length' 1 \
		"the sp holds exactly one thin device"
	assert_field "$CTL_OUT" ".name_to_td.$TD0.td_id" "$TD0_ID" \
		"td list's td_id vs the CreateThinDevice reply"
	assert_field "$CTL_OUT" ".name_to_td.$TD0.size" "$TD0_SIZE" \
		"$TD0's stored size (uint64, a JSON string)"

	# And the primary holds the volume whole: its lvol in every slice and,
	# over several slices, its stripe (cntlr_raid0_ready).
	wait_until "$WAIT_PROVISION" \
		"the primary cntlr $PRIMARY_CNTLR_ID to build $TD0's volume" \
		cntlr_raid0_ready "$PRIMARY_CNTLR_ID" 1
}

# ---------------------------------------------------------------------------
# Setup step 9 — the subsystem, its hosts and the namespace
# ---------------------------------------------------------------------------

setup_export_ns() {
	stage 09 "ss create $SS0, set-hosts, ns create --idx 1 --td $TD0 --uuid $UUID1"

	# `ss create` is issued WITHOUT --hosts and the list is set afterwards,
	# which exercises UpdateSubsystemHosts; an empty allowed_hosts admits no
	# host and shows the subsystem's records to none.
	ctl_ok ss create --nqn "$SS0"
	SS0_ID=$(jq_of "$CTL_OUT" '.ss_id')
	case "$SS0_ID" in
	'' | *[!0-9]*) die "ss create returned ss_id '$SS0_ID'" ;;
	esac

	# Both hosts are allowed: host0 consumes the pool's namespace, host1 (the
	# SPDK host process) the namespaces the cases add here for its loads and
	# writes (the transfer and the cutoff case's fence have subsystems of
	# their own).
	ctl_ok ss set-hosts --nqn "$SS0" --hosts "${HOST_NQN[0]},${HOST_NQN[1]}"

	ctl_ok ns create --nqn "$SS0" --idx 1 --td "$TD0" --uuid "$UUID1"
	NS1_ID=$(jq_of "$CTL_OUT" '.ns_id')
	case "$NS1_ID" in
	'' | *[!0-9]*) die "ns create returned ns_id '$NS1_ID'" ;;
	esac

	ctl_ok ss list
	assert_field "$CTL_OUT" '.nqn_to_subsystem | length' 1 \
		"the sp holds exactly one subsystem"
	assert_field "$CTL_OUT" '[.nqn_to_subsystem | keys[]][0]' "$SS0" \
		"the subsystem's nqn is the --nqn string, unmunged (CT8)"
	assert_field "$CTL_OUT" '[.nqn_to_subsystem[]][0].ss_id' "$SS0_ID" \
		"ss list's ss_id vs the CreateSubsystem reply"
	assert_jq "$CTL_OUT" \
		"([.nqn_to_subsystem[]][0].allowed_hosts | sort)
		 == ([\"${HOST_NQN[0]}\", \"${HOST_NQN[1]}\"] | sort)" \
		"allowed_hosts is exactly the two hosts' NQNs"
	assert_field "$CTL_OUT" '[.nqn_to_subsystem[]][0].ns_list | length' 1 \
		"the subsystem holds one namespace"
	assert_field "$CTL_OUT" '[.nqn_to_subsystem[]][0].ns_list[0].ns_idx' 1 \
		"the namespace is nsid 1"
	assert_field "$CTL_OUT" '[.nqn_to_subsystem[]][0].ns_list[0].dev_uuid' \
		"$UUID1" "the namespace carries the uuid the suite chose"
	assert_field "$CTL_OUT" '[.nqn_to_subsystem[]][0].ns_list[0].td_id' \
		"$TD0_ID" "the namespace exports $TD0"
	assert_field "$CTL_OUT" '[.nqn_to_subsystem[]][0].ns_list[0].suspended' \
		false "the namespace is created live, not parked"
}

# ---------------------------------------------------------------------------
# Setup step 10 — host0 reaches the namespace, and only through the cdc
# ---------------------------------------------------------------------------

setup_connect_host0() {
	stage 10 "host0 discovers $SS0 through the cdc on $CP_IP:$CDC_PORT and connects; its IO sizes stay within the bound"

	wait_all_listed "$WAIT_PROVISION" \
		"both cntlrs of $SP to be in its discovery records (a zero err_epoch on the standby)"
	disc_want_of_sp "$SS0"
	DISC_LAST=""
	wait_until "$WAIT_HOST" \
		"the cdc to serve $SS0 to host0 over its $CNTLR_CNT cntlr transports" \
		host_disc_is 0
	log "  host0 discovery log:"
	printf '%s\n' "$DISC_LAST" >&2
	assert_field "$DISC_JSON" \
		"[.records[]? | select(.subnqn != \"$DISC_NQN\")] | length" \
		"$CNTLR_CNT" \
		"one discovery record per listed cntlr (architecture.md [D18])"
	assert_field "$DISC_JSON" \
		"[.records[]? | select(.subnqn == \"$DISC_NQN\")] | length" \
		1 "the cdc's record of itself in the discovery log (cdc.md DS12)"
	assert_field "$DISC_JSON" '.records[0].subnqn' "$DISC_NQN" \
		"the first discovery record is the cdc's own (cdc.md DS12)"

	# THE DISCOVERY LOG IS NOT THE DATA PLANE: every cntlr connect-all reaches
	# must have made the subsystem, its namespace and its gate first.
	wait_ns_exported_all "$SS0" "$SS0_ID" "$NS1_ID"

	# E2E10: the connect is the suite's own act (rule 6); host_connect_all
	# proves a controller for $SS0 exists afterwards.
	host_connect_all 0 "$SS0"

	# A namespace whose only path has never been usable gets no head disk,
	# so the ANA wait comes FIRST and wait_dev after it.
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" optimized
	wait_dev 0 "$UUID1"

	# The standby's path to the SAME namespace is inaccessible: its listener
	# is inaccessible and its gate has no base.
	host_wait_ana 0 "$SS0" "$STANDBY_TRADDR" "$UUID1" inaccessible

	assert_eq "$(host_path_state 0 "$SS0" "$PRIMARY_TRADDR")" live \
		"host0's path to the primary cn$PRIMARY_CN"
	assert_eq "$(host_path_state 0 "$SS0" "$STANDBY_TRADDR")" live \
		"host0's path to the standby cn$STANDBY_CN"
	log "  host0 device $(host_dev "$UUID1") via nvme controller" \
		"$(host_ctrl 0 "$SS0" "$PRIMARY_TRADDR") (optimized)"

	# The sizes host0's block layer took from the namespace: none may pass
	# common.MaxNvmeTcpCmdBytes; and the namespace's logical block is 4096
	# bytes.
	host_io_sizes_check 0 "$UUID1" "$CNTLR_CNT" "ns 1 of $SS0"
	assert_eq "$(ssh_host 0 "cat /sys/block/\$(basename \$(readlink -f $(host_dev "$UUID1")))/queue/logical_block_size")" \
		4096 "host0: the namespace's logical block size"
}

# ---------------------------------------------------------------------------
# Setup step 11 — what the create wrote on the sides
# ---------------------------------------------------------------------------

# setup_zeroing_scope looks at what the create wrote, after host0 connects
# and before any host writes into the pool: only the store's metadata region,
# the mirror's superblock area and the first MiB of each leg's data area (the
# mirror's create zeroes it, where the store's super block goes) are zeroed,
# and the controller node's zero-on-allocate zeroes each new data cluster.
#
# THE HOST HALF. host0 reads the whole of $TD0 and must see only zeros: no
# host has written it, so the volume has no cluster allocated, and a thin
# volume reads zeros there whatever the data legs under it hold — and they
# do hold other bytes, as the disk-node half shows.
#
# THE DISK-NODE HALF. Every fresh image file got the planted pattern before
# its agent started, at the head and at the tail of its second extent, the
# extent a fresh disk node's first side takes (its store hands its extents
# out from its first data cluster on; the first extent holds the store's
# metadata). The create puts at most one side of the pool on a disk node,
# so every side lies there. Read through each side lvol on its disk node's
# dnv_tgt (dnvtest_read_raw of 16 blocks):
#   every side   no longer holds the pattern at its head, where the mirror's
#                superblock area lies: the create wrote it
#   a data side  still holds the pattern at its tail, where no cluster of the
#                store is allocated: nothing zeroed the side
# A metadata side's tail is not read: the controller node's store create
# writes zeros over its metadata region, which may reach it.
#
# On the product build of dnv_tgt (no dnvtest RPCs) the disk-node half is
# skipped with a log line; a build that reacted (a repair, a side count other
# than the create's) skips it too, as a repair's new leg lies anywhere.
setup_zeroing_scope() {
	stage 11 "what the create wrote: $TD0 reads zero, every side's head is written, a data side's tail keeps the planted pattern"
	local dev mib zero got v ip kind ids id dn alias out want what
	local data_cnt=0 meta_cnt=0 sphex

	dev=$(host_dev "$UUID1")
	mib=$((TD0_SIZE / 1048576))
	zero=$(host_sha_range 0 /dev/zero "$mib") ||
		die "host0: digesting $mib MiB of /dev/zero failed"
	assert_eq "${#zero}" 64 "the all-zero reference digest is 64 hex digits"
	host_drop_caches 0
	got=$(host_sha_range 0 "$dev" "$mib") ||
		die "host0: reading $dev failed"
	assert_eq "$got" "$zero" \
		"host0's read of all $mib MiB of the fresh $TD0 (zeros: no cluster of it is allocated)"
	log "  host0 read all $mib MiB of $TD0 as zeros"

	setup_store_creates
	if [ "$NODE_BUILD" != test ]; then
		log "  the disk-node half SKIPPED: the nodes run the $NODE_BUILD build" \
			"of dnv_tgt, which has no dnvtest_read_raw"
		return 0
	fi
	sp_refresh
	sp_totals
	if [ "$SP_REPAIR_TOTAL" != 0 ] ||
		[ "$SP_SIDE_TOTAL" != "$((GRP_CNT * LEGS))" ]; then
		log "  the disk-node half SKIPPED: $SP holds $SP_SIDE_TOTAL side(s)" \
			"and $SP_REPAIR_TOTAL repair(s), not the create's" \
			"$((GRP_CNT * LEGS)) and none: its build reacted"
		return 0
	fi
	sphex=$(hex16 "$SP_ID") || die "sp_id '$SP_ID' is not a decimal id"
	for v in "${!DN[@]}"; do
		ip=${DN_IP[$v]}
		for kind in data meta; do
			ids=$(sp_field "[.slice_list[] | .${kind}_grp_list[] | .leg_list[]
				| .side_list[] | select(($SP_SIDE_VM) == \"$ip\")
				| \"\(.dn_id):\(.side_id):\(.addr_port)\"] | join(\" \")")
			for id in $ids; do
				dn=${id%%:*}
				id=${id#*:}
				alias=$(side_alias "$dn" "$SP_ID" "${id%%:*}")
				what="dn$v $kind side ${id%%:*} ($alias, disk node ${id#*:})"
				out=$(helper_dn "$v" side_raw "$alias" 0 16) ||
					die "$what: the side_raw verb failed"
				case "$out" in
				sha=*) ;;
				*) die "$what: dnvtest_read_raw of its head: $out" ;;
				esac
				assert_ne "${out#sha=}" "$DN_PAT_SHA" \
					"$what: its head no longer holds the planted pattern (the mirror's superblock area is written)"
				if [ "$kind" = data ]; then
					want=$(((EXTENT_SIZE - DN_PAT_BYTES) / 4096))
					out=$(helper_dn "$v" side_raw "$alias" "$want" 16) ||
						die "$what: the side_raw verb failed"
					assert_eq "$out" "sha=$DN_PAT_SHA" \
						"$what: its tail still holds the planted pattern (nothing zeroes a side's tail)"
					data_cnt=$((data_cnt + 1))
				else
					meta_cnt=$((meta_cnt + 1))
				fi
			done
		done
	done
	assert_eq "$data_cnt" "$((SLICE_CNT * LEGS))" \
		"data sides read on the disk nodes (every one the create built)"
	assert_eq "$meta_cnt" "$((SLICE_CNT * LEGS))" \
		"metadata sides read on the disk nodes (every one the create built)"
	log "  $((data_cnt + meta_cnt)) side(s): every head written by the create;" \
		"$data_cnt data side(s) keep the planted pattern at their tail"
	# The lvol of a side is not this suite's sides' only reading: the sides'
	# own typed rows, through `sp inspect-side`, hold the fence the disk node
	# confirmed for the primary's host NQN of the pool's term.
	setup_side_fences
}

# setup_store_creates reads what the agents asked their dnv_tgt for, from
# their logged mutating calls (agent_rpcs): every disk node agent created
# its store on its fresh disk with clear_method "none" (the create clears no
# data cluster), and every side lvol it created is thick; the controller
# nodes created each slice store over its concat with clear_method "none"
# (only the store's metadata region is written), once per slice.
setup_store_creates() {
	local v k out log what
	for v in "${!DN[@]}"; do
		for ((k = 0; k < DNS_PER_VM; k++)); do
			log=$(dn_log "$v" "$k")
			what="dn$v agent $k ($log)"
			out=$(agent_rpcs "$log" 0 \
				'select(.method == "bdev_lvol_create_lvstore") | (.params | objects | .clear_method) // "absent"') ||
				die "$what: its log could not be read"
			[ -n "$out" ] || die "$what logged no bdev_lvol_create_lvstore"
			assert_eq "$(printf '%s\n' "$out" | sort -u)" '"none"' \
				"$what: the clear_method of its store's create"
			out=$(agent_rpcs "$log" 0 \
				'select(.method == "bdev_lvol_create") | (.params | objects | .thin_provision) // false') ||
				die "$what: its log could not be read"
			[ -z "$out" ] || assert_eq "$(printf '%s\n' "$out" | sort -u)" false \
				"$what: every side lvol it created is thick"
		done
	done
	local all=""
	for v in "${!CN[@]}"; do
		out=$(agent_rpcs "$(cn_log "$v")" 0 \
			'select(.method == "bdev_lvol_create_lvstore") | (.params | objects | .clear_method) // "absent"') ||
			die "cn$v: its log could not be read"
		[ -z "$out" ] || all+="$out"$'\n'
	done
	# Each slice store is created once, whichever cntlr was primary then
	# (non-destructive creation: a store that exists is loaded, never made
	# again).
	assert_eq "$(printf '%s' "$all" | grep -c . || true)" "$SLICE_CNT" \
		"the slice stores the controller nodes created (their logged calls)"
	assert_eq "$(printf '%s' "$all" | sort -u)" '"none"' \
		"the clear_method of every slice store's create"
	log "  the agents' logged calls: every store created with clear_method" \
		"none, every side lvol thick"
}

# setup_side_fences holds every side's fence row to the pool's term and the
# primary's host NQN of that term, confirmed (doc/llm/dnagent.md, The
# fence).
setup_side_fences() {
	local id host term
	term=$(sp_field '[.cntlr_list[] | select(.primary) | .primary_revision] | first')
	host=$(cntlr_host_nqn "$SP_ID" "$PRIMARY_CNTLR_ID" "$term")
	for id in $(sp_field "[$SP_SIDE_PATH | .side_id] | .[]"); do
		ctl_ok sp inspect-side --id "$id"
		assert_jq "$CTL_OUT" \
			".side_info.fence.term == \"$term\" and .side_info.fence.host_nqn == \"$host\" and .side_info.fence.confirmed == true" \
			"side $id's fence: term $term, host $host, confirmed"
	done
	log "  every side's fence: term $term, the primary's host NQN, confirmed"
}

# ---------------------------------------------------------------------------
# Setup step 12 — the IO baseline every later stage compares against
# ---------------------------------------------------------------------------

setup_io_baseline() {
	stage 12 "host0 IO baseline: $BASELINE_MIB MiB written and read back as SHA0"
	local got dev
	dev=$(host_dev "$UUID1")
	PATTERN0="$(host_dir 0)/pattern0"

	# The reference is a FILE of /dev/urandom on host0, so the same bytes can
	# be rewritten later without regenerating them. Its digest is SHA0.
	host_make_pattern 0 "$PATTERN0" "$BASELINE_MIB"
	SHA0=$(host_sha_range 0 "$PATTERN0" "$BASELINE_MIB") ||
		die "host0: digesting the reference pattern failed"
	case "$SHA0" in
	'' | *[!0-9a-f]*)
		die "host0: the reference digest is '$SHA0', not 64 hex digits"
		;;
	esac
	assert_eq "${#SHA0}" 64 "the reference digest is 64 hex digits"

	# Write with conv=fsync (rule 1), then drop caches so the read is
	# answered by the volume and not by host0's page cache.
	host_write_range 0 "$PATTERN0" "$dev" "$BASELINE_MIB" 0
	host_drop_caches 0
	got=$(host_sha_range 0 "$dev" "$BASELINE_MIB") ||
		die "host0: reading $dev back failed"
	assert_eq "$got" "$SHA0" \
		"host0's read-back of the first $BASELINE_MIB MiB of $dev (SHA0)"
	log "  SHA0 = $SHA0 ($BASELINE_MIB MiB at offset 0 of $dev)"

	# The pool's space (InspectStoragePool), read from the primary: once its
	# report has read the stores since the write, every slice is read and
	# the data in use covers the baseline.
	wait_until "$WAIT_PROVISION" \
		"sp inspect to show $BASELINE_MIB MiB in use over $SLICE_CNT read slices" \
		sp_inspect_used "$((BASELINE_MIB * 1048576))"
	assert_field "$CTL_OUT" '.space.td_cnt' 1 "sp inspect: one thin device"
	assert_field "$CTL_OUT" '.space.virtual_bytes' "$TD0_SIZE" \
		"sp inspect: the thin device's size is the pool's virtual size"
	log "  sp inspect: $(jq_of "$CTL_OUT" '.space.used_data_bytes') of" \
		"$(jq_of "$CTL_OUT" '.space.data_bytes') data bytes in use"
}

# sp_inspect_used answers whether `sp inspect` reads every slice of $SP from
# the primary's report with at least <bytes> of data in use over them.
sp_inspect_used() { # <bytes>
	ctl_try sp inspect || return 1
	[ "$(jq_of "$CTL_OUT" '[.space.slice_list[] | select(.read)] | length')" = \
		"$SLICE_CNT" ] || return 1
	[ "$(jq_of "$CTL_OUT" '.space.used_data_bytes | tonumber')" -ge "$1" ]
}

# ---------------------------------------------------------------------------
# The phases
# ---------------------------------------------------------------------------

# setup_case is setup steps 4-12, from an EMPTY etcd (E2E11); every identity
# global is cleared first, so nothing of the previous case can be read by
# mistake.
setup_case() {
	SETUP_DONE=1
	CASE=setup
	CLUSTER_ID=""
	SP_ID=""
	SP_JSON=""
	CNTLR_IDS=()
	CNTLR_ADDRS=()
	CNTLR_TRADDRS=()
	CNTLR_TRSVCIDS=()
	CNTLR_DISABLED=()
	CNTLR_PRIMARY=()
	CNTLR_ERR_EPOCH=()
	SS0_ID=""
	TD0_ID=""
	NS1_ID=""
	SHA0=""
	STATUS_ALLOW=""
	DIAG_DN=()

	setup_create_cluster
	setup_register_nodes
	setup_create_sp
	setup_wait_stack
	setup_create_td
	setup_export_ns
	setup_connect_host0
	setup_zeroing_scope
	setup_io_baseline
	log ""
	log "=== setup complete: $SLICE_CNT slices, $GRP_CNT groups," \
		"$((GRP_CNT * LEGS)) sides on $DN_TOTAL disk nodes," \
		"$CNTLR_CNT cntlrs, host0 on $(host_dev "$UUID1")"
}

# setup is what main calls before the first case.
setup() {
	setup_infra
	setup_node_check
	setup_case
}

# setup_between_cases is the step the case loop runs BETWEEN cases (never
# after the last: the exit handler owns the end): the cleanup between cases,
# then setup_infra and setup_case on fresh nodes and an empty etcd (E2E11).
setup_between_cases() {
	CASE=setup
	stage 00 "between cases: the hosts' paths, the nodes and the control plane down; fresh image files, an empty etcd"
	keep_logs "$LOGS_CASE"
	cleanup_all
	cleanup_start_gate "between-cases"
	LOGS_CASE=setup
	setup_infra
	setup_case
}

# ---------------------------------------------------------------------------
# The ending every case shares (e2e_integtest.md, The cases; E2E5)
# ---------------------------------------------------------------------------
#
# Every case but the upgrade case ends the same way: judge the pool by the
# status read and the primary's typed rows while it stands (89), delete what
# the case built and the pool, and wait for the drain (90), check that no
# disk node holds an extent of it and that no dnv_tgt holds an object of it
# (91), the two E2E5 allocation caps (92), and every disk node's own counts
# against its record and its store's free clusters (93). `case_finish` is
# the five in order.
#
# THREE ORDERING FACTS:
#
#  a. The NAMESPACE goes first and the SUBSYSTEM only after the hosts have
#     let go: `ns delete` removes the namespace under live controllers and
#     host0 drops the head disk; a subsystem that disappears under a live
#     controller leaves it retrying.
#  b. `sp delete` is REFUSED while the pool still holds a thin device, a
#     subsystem, a clone or a transfer, so case_teardown asserts first that
#     the case left exactly one subsystem, one namespace and one thin
#     device.
#  c. `sp delete` LATCHES and returns: NOT_FOUND from `sp get` is the only
#     completion signal.
# ---------------------------------------------------------------------------

SHA_LAST=""
RESIDUE_LAST=""

# host_sha_is is the polling form of "the device reads back as <want>": caches
# dropped first, for a read that CANNOT block (rule 5).
host_sha_is() { # <h> <path> <countMiB> <want>
	local rc=0
	host_drop_caches "$1" >/dev/null || rc=$?
	host_watch_verdict "$rc" "$1" "the cache drop before reading $2" ||
		return 1
	SHA_LAST=$(host_sha_range "$1" "$2" "$3") || rc=$?
	host_watch_verdict "$rc" "$1" "the read of the first $3 MiB of $2" ||
		return 1
	[ "$SHA_LAST" = "$4" ]
}

# host_wait_sha is the bounded version: a read taken the instant a dnvctl
# call returns is a read of a stack the controller node has not converged
# yet.
host_wait_sha() { # <h> <path> <countMiB> <want> <secs> <label>
	SHA_LAST=""
	wait_until "$5" "$6" host_sha_is "$1" "$2" "$3" "$4"
	log "  host$1: sha256 of the first $3 MiB of $2 = $SHA_LAST"
}

# check_sha0: host0's namespace still holds the BASELINE_MIB MiB setup wrote.
check_sha0() { # <what just happened>
	local dev
	dev=$(host_dev "$UUID1")
	host_wait_sha 0 "$dev" "$BASELINE_MIB" "$SHA0" "$WAIT_HOST" \
		"host0 to read SHA0 back from $dev $1"
}

# host_kmsg_mark writes <tag> into host0's kernel log (the lane's), the
# marker the kernel-log witness counts from, and dies unless it reads back.
host_kmsg_mark() { # <h> <tag>
	local out
	out=$(helper_host "$1" kmsg_mark "$2") ||
		die "host$1: the kmsg_mark verb failed"
	assert_eq "$out" "kmsg=marked" \
		"host$1: the kernel-log marker '$2' is written and read back"
}

# host_kmsg_clean is the kernel-log witness: no line reporting a failed IO
# after the marker <tag>. The lane's kernel log is the build host's too, so
# a line of another device would fail it: the suite's run holds the lane
# alone (rule 7).
host_kmsg_clean() { # <h> <tag> <when>
	local out first
	out=$(helper_host "$1" kmsg_errors "$2") ||
		die "host$1: the kmsg_errors verb failed $3"
	first=$(printf '%s\n' "$out" | sed -n 1p)
	case "$first" in
	kmsg_errors=0) ;;
	kmsg_errors=unreadable)
		die "host$1's kernel log no longer holds the marker '$2' $3: the" \
			"ring buffer wrapped"
		;;
	*)
		printf '%s\n' "$out" >&2
		die "host$1's kernel log reports failed IO after the marker" \
			"'$2' $3 ($first); the lines are above"
		;;
	esac
	log "  host$1's kernel log $3: no failed IO after the marker" \
		"($(printf '%s\n' "$out" | sed -n 's/^kmsg_readahead=//p') readahead(s) a path failed fast)"
}

# sp_gone is the drain's completion signal (c): NOT_FOUND is the ONLY answer
# that counts.
sp_gone() {
	if ctl_try sp get; then
		return 1
	fi
	case "$CTL_ERR" in
	"dnvctl: NOT_FOUND: "*) return 0 ;;
	esac
	return 1
}

# dn_capacity_free: a disk node's record holds every extent free and points
# at no side (free_ext_cnt == total_ext_cnt, an empty side_ptr_list).
DN_CAP_LAST=""
dn_capacity_free() { # <v> <k>
	local free total sides sig
	if ! ctl_try dn get --addr "$(dn_addr "$1" "$2")"; then
		return 1
	fi
	free=$(jq_of "$CTL_OUT" '.dn_conf.free_ext_cnt')
	total=$(jq_of "$CTL_OUT" '.dn_conf.total_ext_cnt')
	sides=$(jq_of "$CTL_OUT" '.dn_conf.side_ptr_list | length')
	sig="free_ext_cnt $free of $total, $sides side pointer(s)"
	if [ "$sig" != "$DN_CAP_LAST" ]; then
		DN_CAP_LAST=$sig
		log "  dn$1 agent $2: $sig"
	fi
	case "$total" in
	'' | *[!0-9]* | 0) return 1 ;;
	esac
	[ "$free" = "$total" ] && [ "$sides" = 0 ]
}

# The residue predicates read one node's dnv_tgt (its RPC listings): a disk
# node machine holds its agents' disk bdevs and stores and nothing else of
# the cluster — no side lvol, no leg subsystem; a controller node holds
# nothing at all (the node helper's `residue`). Empty is the pass.
role_residue_empty() { # <role>
	local out
	out=$(ssh_sudo "$LANE_DEST" "bash $(role_helper "$1") residue $(cluster_obj_prefix)") ||
		return 1
	if [ -n "${out//[[:space:]]/}" ] && [ "$out" != "$RESIDUE_LAST" ]; then
		RESIDUE_LAST=$out
		log "  $1 still holds:"
		printf '%s\n' "$out" >&2
	fi
	[ -z "${out//[[:space:]]/}" ]
}
dn_residue_empty() { role_residue_empty "dn$1"; } # <v>
cn_residue_empty() { role_residue_empty "cn$1"; } # <v>

# host1_residue_empty: host1 holds no controller and no bdev.
host1_residue_empty() {
	local out
	out=$(host1_left) || return 1
	if [ -n "$out" ] && [ "$out" != "$RESIDUE_LAST" ]; then
		RESIDUE_LAST=$out
		log "  host1 still holds: $out"
	fi
	[ -z "$out" ]
}

case_teardown() {
	stage 90 "teardown: ns, hosts, ss, td, then \`sp delete\` and the drain"
	local wout left

	# (b): the case cleaned up after itself BEFORE anything is deleted.
	ctl_ok ss list
	assert_field "$CTL_OUT" '.nqn_to_subsystem | length' 1 \
		"the case must delete its own subsystems; only $SS0 may reach the teardown"
	assert_field "$CTL_OUT" '[.nqn_to_subsystem | keys[]][0]' "$SS0" \
		"the one surviving subsystem is $SS0"
	assert_field "$CTL_OUT" '[.nqn_to_subsystem[]][0].ns_list | length' 1 \
		"the case must delete its own namespaces; only ns_idx 1 may reach the teardown"
	ctl_ok td list
	assert_field "$CTL_OUT" '.name_to_td | length' 1 \
		"the case must delete its own thin devices; only $TD0 may reach the teardown"
	assert_jq "$CTL_OUT" ".name_to_td | has(\"$TD0\")" \
		"the one surviving thin device is $TD0"

	# (a), first half: the namespace, under the live controllers.
	ctl_ok ns delete --nqn "$SS0" --idx 1
	assert_field "$CTL_OUT" '.ns_id' "$NS1_ID" "DeleteNamespaceReply.ns_id"
	wait_dev_gone 0 "$UUID1"

	# (a), second half: the hosts let go, before the subsystem goes. host0's
	# wipe drops the suite's controllers of every $NQN_IT and $NQN_PREFIX
	# subsystem and its discovery controller of the cdc, and reports what is
	# left; host1 detaches every controller and stops every discovery.
	wout=$(helper_host 0 wipe "$CP_IP") ||
		die "host0: the wipe verb failed, so the subsystem below would go" \
			"under a live controller"
	case "$wout" in
	*wipe_left=*)
		printf '%s\n' "$wout" >&2
		left=$(printf '%s\n' "$wout" | sed -n 's/^wipe_left=//p' | tail -n 1)
		die "host0 still holds a connection to: $left: \`ss delete\` would" \
			"take the subsystem away under a live controller"
		;;
	esac
	host1_clean || die "host1: its controllers could not be detached"
	RESIDUE_LAST=""
	wait_until "$WAIT_HOST" "host1 to hold no controller and no bdev" \
		host1_residue_empty

	ctl_ok ss delete --nqn "$SS0"
	assert_field "$CTL_OUT" '.ss_id' "$SS0_ID" "DeleteSubsystemReply.ss_id"
	ctl_ok td delete --name "$TD0"
	assert_field "$CTL_OUT" '.td_id' "$TD0_ID" "DeleteThinDeviceReply.td_id"

	# (c): the latch, then the poll. Not through ctl_ok, so that a refusal
	# keeps its sentence.
	ctl_exec sp delete
	if [ "$CTL_RC" != 0 ]; then
		die "\`sp delete\` was refused, so the case left an object behind that" \
			"the teardown does not pre-check (a clone or a transfer):" \
			"$CTL_ERR"
	fi
	assert_eq "$CTL_ERR" "" "stderr of: dnvctl sp delete must be empty"
	assert_parses "$CTL_OUT" "dnvctl sp delete"
	assert_field "$CTL_OUT" '.sp_id' "$SP_ID" "DeleteStoragePoolReply.sp_id"
	wait_until "$WAIT_DELETE" \
		"the sp worker's drain to make \`sp get\` answer NOT_FOUND" \
		sp_gone
	SP_JSON=""

	ctl_ok sp list
	assert_jq "$CTL_OUT" "[.sp_name[]? | select(. == \"$SP\")] | length == 0" \
		"$SP is gone from \`sp list\` too"
	log "  $SP drained: gone from both \`sp get\` and \`sp list\`"
}

# NODE_PROC_ALLOW: the processes of the suite a case's end leaves running
# (role/name; lanesuite.sh's ls_proc_list): every node's dnv_tgt and agents,
# host1's dnv_tgt and the four control-plane daemons (launchers aside).
NODE_PROC_ALLOW='^(cn[0-9]+/(tgt|agent)|dn[0-9]+/(tgt|agent[0-9]+)|host1/tgt|cp0/(etcd|gateway|worker|cdc))$'

case_residue() {
	stage 91 "residue: no disk node extent held, no object of $SP on any dnv_tgt, no path, no stray process"
	local v k out

	# The capacity first: every disk node's record.
	DN_CAP_LAST=""
	for v in "${!DN[@]}"; do
		for ((k = 0; k < DNS_PER_VM; k++)); do
			wait_until "$WAIT_DELETE" \
				"dn$v agent $k ($(dn_addr "$v" "$k")) to get all its extents back" \
				dn_capacity_free "$v" "$k"
		done
		log "  dn$v: all $DNS_PER_VM disk nodes back to free_ext_cnt == total_ext_cnt"
	done

	# Then every dnv_tgt's RPC listings: a disk node machine keeps its disk
	# bdevs and stores and nothing else (no side lvol, no leg subsystem); a
	# controller node nothing at all (no leg controller, mirror, concat,
	# store, volume, stripe, gate, host-facing subsystem); host1 no
	# controller and no bdev.
	RESIDUE_LAST=""
	for v in "${!DN[@]}"; do
		wait_until "$WAIT_DELETE" \
			"dn$v's dnv_tgt to hold no side lvol and no leg subsystem" \
			dn_residue_empty "$v"
	done
	for v in "${!CN[@]}"; do
		wait_until "$WAIT_DELETE" \
			"cn$v's dnv_tgt to hold no object of the cluster" \
			cn_residue_empty "$v"
	done
	RESIDUE_LAST=""
	wait_until "$WAIT_HOST" "host1 to hold no controller and no bdev" \
		host1_residue_empty
	# host0 holds no controller of the suite's host NQNs (the discovery
	# controller went with the wipe), and the lane runs no process of the
	# suite but the nodes' and the control plane's.
	out=$(ls_kh_ours) || die "the lane's kernel controllers could not be listed"
	assert_eq "$out" "" "host0's controllers of the suite's host NQNs"
	out=$(ls_proc_residue "$NODE_PROC_ALLOW" 2>&1) ||
		die "processes of the suite are left beside the nodes and the control plane: $out"
	log "  every dnv_tgt is free of $SP's objects; no path and no stray process is left"
}

# read_space_role fills the two globals from one role's `space` verb, the
# numbers validated ONCE and in the parent shell.
SPACE_WORK=0
SPACE_FREE=0
read_space_role() { # <role>
	local out key
	out=$(ssh_sudo "$LANE_DEST" "bash $(role_helper "$1") space") ||
		die "$1: the space verb failed"
	SPACE_WORK=$(space_field "$out" work)
	SPACE_FREE=$(space_field "$out" free)
	for key in "$SPACE_WORK" "$SPACE_FREE"; do
		case "$key" in
		'' | *[!0-9]*)
			die "$1: the space verb answered '$out', which is not two byte counts"
			;;
		esac
	done
}

# read_lane_space fills SPACE_WORK with what the run folder holds on the lane
# (every role's folder, the stage aside) but the logs of the cases before,
# which the cleanup between cases keeps under cases/ and which their own
# case's guard measured, SPACE_KEPT with those, and SPACE_IMG_MAX with the
# largest image file's allocated bytes; SPACE_FREE as read_space_role's.
SPACE_IMG_MAX=0
SPACE_KEPT=0
read_lane_space() {
	local out bytes path v k paths all kept
	out=$(ssh_sudo "$LANE_DEST" "du -s --block-size=1 $LANE_DIR | awk 'NR==1{print \$1}'; if [ -d $LANE_DIR/cases ]; then du -s --block-size=1 $LANE_DIR/cases | awk 'NR==1{print \$1}'; else echo 0; fi") ||
		die "the run folder's size could not be read"
	all=$(printf '%s\n' "$out" | sed -n 1p)
	kept=$(printf '%s\n' "$out" | sed -n 2p)
	case "$all:$kept" in
	*[!0-9:]* | :* | *:) die "the run folder's size read '${out//$'\n'/ }'" ;;
	esac
	SPACE_KEPT=$kept
	SPACE_WORK=$((all - kept))
	SPACE_IMG_MAX=0
	for v in "${!DN[@]}"; do
		paths=""
		for ((k = 0; k < DNS_PER_VM; k++)); do
			paths="$paths $(dn_backing "$v" "$k")"
		done
		# shellcheck disable=SC2086 # one path per word, none with a space
		out=$(helper_dn "$v" alloc $paths) || die "dn$v: the alloc verb failed"
		while read -r bytes path; do
			[ -n "$path" ] || continue
			case "$bytes" in
			'' | *[!0-9]*)
				die "dn$v: alloc reported '$bytes' for $path: stat failed"
				;;
			esac
			[ "$bytes" -le "$SPACE_IMG_MAX" ] || SPACE_IMG_MAX=$bytes
		done < <(printf '%s\n' "$out")
	done
}

# case_space_guard is E2E5, run after every case.
#
#   DN_CAP_BYTES  ALLOCATED bytes of ONE image file: its store's metadata,
#                 the planted pattern, the superblock areas, the first MiB
#                 of each mirror's data area (the mirror's create zeroes it)
#                 and the metadata regions the create wrote through its
#                 sides, and every byte written into them since the file was
#                 made (a fresh one per case). Nothing discards a freed
#                 side's extents.
#   RUN_CAP_BYTES everything the run folder holds on the lane.
case_space_guard() {
	stage 92 "space guard (E2E5): the per-file and whole-run allocation caps"
	local v k paths out bytes path worst cap

	for v in "${!DN[@]}"; do
		paths=""
		for ((k = 0; k < DNS_PER_VM; k++)); do
			paths="$paths $(dn_backing "$v" "$k")"
		done
		# shellcheck disable=SC2086 # one path per word, none with a space
		out=$(helper_dn "$v" alloc $paths) || die "dn$v: the alloc verb failed"
		worst=0
		while read -r bytes path; do
			[ -n "$path" ] || continue
			case "$bytes" in
			'' | *[!0-9]*)
				die "dn$v: alloc reported '$bytes' for $path —" \
					"'unknown' means stat failed, which is a fault to chase"
				;;
			esac
			cap=$DN_CAP_BYTES
			# The many-pools case's disk nodes carry the sides of many
			# pools, the long run's every move and copy of hours: their caps
			# are the image file's size.
			if [ "$CASE" = many ] || [ "$CASE" = soak ]; then
				cap=$((LS_DISK_GIB << 30))
			fi
			assert_le "$bytes" "$cap" \
				"dn$v: allocated bytes of $path (its store's metadata, the planted pattern and what was written through its sides)"
			[ "$bytes" -le "$worst" ] || worst=$bytes
		done < <(printf '%s\n' "$out")
		log "  dn$v: largest image file allocates $worst bytes (cap $DN_CAP_BYTES)"
	done

	read_lane_space
	assert_le "$SPACE_WORK" "$RUN_CAP_BYTES" \
		"allocated bytes the run folder holds on the lane but the earlier cases' kept logs"
	read_space_role cp0
	assert_bytes "$SPACE_FREE" "$FREE_MIN_LANE" \
		"the lane: free bytes under the run folder after the case"
	log "  the run folder: $SPACE_WORK bytes (cap $RUN_CAP_BYTES), and $SPACE_KEPT bytes of the earlier cases' logs; free $SPACE_FREE"
}

# The disk nodes' own counts (`dn inspect`), the record's (`dn get`), and
# the stores' typed fields on their dnv_tgt (bdev_lvol_get_lvstores).
DN_COUNTS_LAST=""

# dn_counts_agree holds once a disk node's agent holds its record's revision
# and reports counts (beside an OK store row) whose free extents are its
# record's free count and total, and its store's typed fields read every
# data cluster free. While the counts are absent or the agent holds another
# revision it is false; once it would hold, a disagreement dies naming both.
dn_counts_agree() { # <v> <k>
	local addr rec ins rrev arev afree atotal rfree rtotal sfree stotal sig
	addr=$(dn_addr "$1" "$2")
	ctl_try dn get --addr "$addr" || return 1
	rec=$CTL_OUT
	ctl_try dn inspect --addr "$addr" || return 1
	ins=$CTL_OUT
	rrev=$(jq_of "$rec" '.dn_rev.revision')
	arev=$(jq_of "$ins" '.applied_revision')
	afree=$(jq_of "$ins" '.dn_info.disk_counts.free_ext_cnt // "none"')
	atotal=$(jq_of "$ins" '.dn_info.disk_counts.total_ext_cnt // "none"')
	sfree=$(jq_of "$ins" '.dn_info.lvstore.free_clusters // "none"')
	stotal=$(jq_of "$ins" '.dn_info.lvstore.total_data_clusters // "none"')
	sig="revision $arev of $rrev, counts $afree of $atotal, store $sfree of $stotal"
	if [ "$sig" != "$DN_COUNTS_LAST" ]; then
		DN_COUNTS_LAST=$sig
		log "  dn$1 agent $2: $sig"
	fi
	[ "$arev" = "$rrev" ] && [ "$afree" != none ] && [ "$sfree" != none ] ||
		return 1
	rfree=$(jq_of "$rec" '.dn_conf.free_ext_cnt')
	rtotal=$(jq_of "$rec" '.dn_conf.total_ext_cnt')
	if [ "$afree" != "$rfree" ] || [ "$afree" != "$rtotal" ] ||
		[ "$atotal" != "$rtotal" ] || [ "$sfree" != "$stotal" ] ||
		[ "$sfree" != "$afree" ]; then
		diag_note_dn "$1" "$2"
		die "dn$1 agent $2 ($addr) at revision $rrev: its agent counts" \
			"$afree free extents of $atotal and its store $sfree free clusters" \
			"of $stotal, its record $rfree of $rtotal"
	fi
}

# dn_store_free_rpc reads every disk node store of machine v straight from
# its dnv_tgt (bdev_lvol_get_lvstores): each must read every data cluster
# free. It prints the stores that do not, nothing when all do.
dn_store_free_rpc() { # <v>
	local j
	j=$(ls_rpc "dn$1" bdev_lvol_get_lvstores) ||
		die "dn$1's dnv_tgt did not list its stores"
	jq_of "$j" "[.[] | select(.name | startswith(\"$(cluster_obj_prefix)\"))
		| select(.free_clusters != .total_data_clusters)
		| \"\(.name): \(.free_clusters) of \(.total_data_clusters) free\"] | .[]"
}

case_dn_counts() {
	stage 93 "disk node counts: each agent and each store reads its whole data area free, as its record does, and the worker logged no disagreement"
	local v k out n
	DN_COUNTS_LAST=""
	for v in "${!DN[@]}"; do
		for ((k = 0; k < DNS_PER_VM; k++)); do
			wait_until "$WAIT_DELETE" \
				"dn$v agent $k ($(dn_addr "$v" "$k")) to report counts its record can be held to" \
				dn_counts_agree "$v" "$k"
		done
		out=$(dn_store_free_rpc "$v")
		assert_eq "$out" "" "dn$v's stores with a data cluster in use (its dnv_tgt's listing)"
		n=$(jq_of "$(ls_rpc "dn$v" bdev_lvol_get_lvstores)" \
			"[.[] | select(.name | startswith(\"$(cluster_obj_prefix)\"))] | length")
		assert_eq "$n" "$DNS_PER_VM" "dn$v's stores of the cluster, one per agent"
		log "  dn$v: all $DNS_PER_VM agents and stores count their whole data area free"
	done
	assert_eq "$(worker_msg_cnt "dn free count disagrees")" 0 \
		"the worker's 'dn free count disagrees' records of this case (dnv-worker.md, Log records)"
}

case_finish() {
	case_status_check
	case_teardown
	case_residue
	case_space_guard
	case_dn_counts
}

# --- the status check (e2e_integtest.md, The cases, The ending every case
# shares) --------------------------------------------------------------------
#
# Before the teardown, while the pool still stands, it is judged by one
# status read (GetClusterStatus, every page) and by the primary's typed rows.
# The status read must name no fault of the pool: no REPORT row (the read
# held no state to judge it by), no SPACE row (a store out of clusters or
# short of metadata pages), no ROW row (a row of the primary's report that
# reads ERROR), no GROUP row (a mirror not whole, a leg the lineage rule
# holds, the operator in charge, a forced-start mark, scrub mismatches), no
# MORE row (rows left out). STATUS_ALLOW lists the rows a stage of the case
# left on purpose and measured, one "<kind> <grp or slice id>" a line; they
# are logged as allowed. A case's setup clears it.
#
# The primary's typed rows: every slice's store row OK with its typed
# fields, every group's mirror running at the pool's term with its lease
# held, no resync, every slot of a leg healthy with no fill, as many slots
# as the group has legs. Both are read once the pool is settled, which is
# waited for first, with a bound (status_pool_settled): the primary's report
# of the pool's revision with no converge running, as a case can end while
# the primary still converges its last step, and no mirror copying, as a case
# can end while a mirror fills a leg.
STATUS_SETTLE_WAIT=600
STATUS_PAGE_MAX=8
STATUS_ALLOW=""
STATUS_FAULT_KINDS='STATUS_KIND_REPORT STATUS_KIND_SPACE STATUS_KIND_ROW STATUS_KIND_GROUP STATUS_KIND_MORE'

# status_pool_faults <get-status json> <sp> <allowed> prints one line per
# fault the status read names for the pool, "fault: <kind> <object>
# <reason>: <text>", or "allowed: ..." for a row STATUS_ALLOW names.
status_pool_faults() {
	printf '%s' "$1" | "$JQ" -r --arg sp "$2" --arg allow "$3" \
		--arg kinds "$STATUS_FAULT_KINDS" '
		($allow | split("\n") | map(select(. != ""))) as $ok
		| ($kinds | split(" ")) as $k
		| .row_list[]? | select(.sp_name == $sp)
		| select(.kind as $x | any($k[]; . == $x))
		| ("\(.kind) \(if (.grp_id // "0") != "0" then .grp_id else (.slice_id // "0") end)") as $key
		| (if any($ok[]; . == $key) then "allowed" else "fault" end)
		  + ": \(.kind) \(.object) \(.reason // ""): \(.text // "")"'
}

# status_mirror_fault <MirrorInfo json> <legs> <term> prints why one group's
# mirror is not whole and clean on the primary at the pool's term <term>, or
# nothing for one that is.
status_mirror_fault() { # <mirror info json> <legs> <term>
	printf '%s' "$1" | "$JQ" -r --argjson legs "$2" --arg term "$3" '
		if . == null then "the primary reports no typed status of its mirror"
		elif .state != "MIRROR_STATE_RUNNING" then "state \(.state)"
		elif (.lease.held | not) then "its lease is not held"
		elif .term != $term then "term \(.term), the pool'"'"'s is \($term)"
		elif (.resync.active // false) then "a resync runs (\(.resync.done)/\(.resync.total))"
		elif ([.slot_list[]? | select(.fill != null)] | length) > 0 then
			"a leg fills: \([.slot_list[] | select(.fill != null) | "slot \(.slot) \(.fill.mode) \(.fill.done)/\(.fill.total)"] | join(", "))"
		elif ([.slot_list[]? | select(.state != "MIRROR_SLOT_STATE_HEALTHY")] | length) > 0 then
			"slots not healthy: \([.slot_list[] | select(.state != "MIRROR_SLOT_STATE_HEALTHY") | "slot \(.slot) \(.state)"] | join(", "))"
		elif ([.slot_list[]?] | length) != $legs then
			"\([.slot_list[]?] | length) slot(s) hold a leg, the group has \($legs)"
		else empty end'
}

# status_check_samples is the check's own proof, run at every preflight: the
# pool filter must name a saved REPORT, SPACE, ROW, GROUP and MORE row of the
# pool, allow one STATUS_ALLOW names, and pass a row of another pool and a
# HEALTH row; the mirror filter must name a filling, a resyncing, a stopped,
# a leaseless, a short, an unhealthy and a stale mirror (another term) and
# pass a whole one. A filter that stopped matching would otherwise pass every
# case.
STATUS_SAMPLE='{"cluster_name":"e2e","row_list":[{"sp_name":"sp0","kind":"STATUS_KIND_REPORT","object":"pool sp0","status":"RES_STATUS_UNKNOWN","text":"the primary sends no report"},{"sp_name":"sp0","kind":"STATUS_KIND_SPACE","object":"slice 3 store","status":"RES_STATUS_OK","reason":"RES_REASON_NO_SPACE","text":"out of data clusters","slice_id":"3"},{"sp_name":"sp0","kind":"STATUS_KIND_ROW","object":"group 9 mirror","status":"RES_STATUS_ERROR","reason":"RES_REASON_LEASE_LOST","text":"the lease is not held","grp_id":"9"},{"sp_name":"sp0","kind":"STATUS_KIND_GROUP","object":"group 7 (slice 3)","text":"the mirror is not whole","slice_id":"3","grp_id":"7"},{"sp_name":"sp0","kind":"STATUS_KIND_MORE","object":"pool sp0","text":"4 more rows"},{"sp_name":"sp1","kind":"STATUS_KIND_ROW","object":"group 2 mirror","status":"RES_STATUS_ERROR","grp_id":"2"},{"sp_name":"sp0","kind":"STATUS_KIND_HEALTH","object":"cntlr 4","text":"err_epoch set"}],"sp_cnt":2}'
STATUS_SAMPLE_MIRROR='{"state":"MIRROR_STATE_RUNNING","term":"5","lease":{"held":true,"serving":true},"resync":{"active":false},"slot_list":[{"slot":0,"leg_id":"11","state":"MIRROR_SLOT_STATE_HEALTHY"},{"slot":1,"leg_id":"12","state":"MIRROR_SLOT_STATE_HEALTHY"}]}'
status_check_samples() {
	local out k m
	out=$(status_pool_faults "$STATUS_SAMPLE" sp0 "") ||
		die "the status check's pool filter did not run on its sample"
	for k in REPORT SPACE ROW GROUP MORE; do
		case "$out" in
		*"fault: STATUS_KIND_$k "*) ;;
		*) die "the status check's pool filter does not name the" \
			"STATUS_KIND_$k row of its saved sample (it printed '$out')" ;;
		esac
	done
	case "$out" in
	*"group 2 mirror"* | *STATUS_KIND_HEALTH*)
		die "the status check's pool filter names a row of another pool" \
			"or a HEALTH row (it printed '$out')"
		;;
	esac
	out=$(status_pool_faults "$STATUS_SAMPLE" sp0 "STATUS_KIND_GROUP 7") ||
		die "the status check's pool filter did not run on its sample"
	case "$out" in
	*"allowed: STATUS_KIND_GROUP group 7"*) ;;
	*) die "the status check's pool filter does not allow a row STATUS_ALLOW names (it printed '$out')" ;;
	esac
	[ -z "$(status_mirror_fault "$STATUS_SAMPLE_MIRROR" 2 5)" ] ||
		die "the status check's mirror filter fails a whole mirror"
	for m in '.slot_list[1].fill = {"mode":"FILL_MODE_COPY","done":"1","total":"8"}' \
		'.resync = {"active":true,"done":"1","total":"8"}' \
		'.state = "MIRROR_STATE_STOPPED"' '.lease.held = false' \
		'.slot_list |= .[0:1]' '.slot_list[1].state = "MIRROR_SLOT_STATE_OUT"' \
		'.term = "4"'; do
		[ -n "$(status_mirror_fault "$(jq_of "$STATUS_SAMPLE_MIRROR" "$m")" 2 5)" ] ||
			die "the status check's mirror filter passes a mirror with $m"
	done
	log "  status check: its filters name the saved REPORT, SPACE, ROW, GROUP" \
		"and MORE rows, allow an allowed row, pass another pool's and a" \
		"HEALTH row, and name a filling, resyncing, stopped, leaseless, short," \
		"unhealthy and stale mirror while they pass a whole one"
}

# status_pool_settled is true once the primary's report is of the pool as the
# case left it and no mirror of the pool on the primary runs a fill or a
# resync, read from one `cntlr inspect`; STATUS_INSPECT keeps the winning
# reply. The report is of the pool as the case left it once its
# applied_revision is at or past the pool's SpRev, which `sp get` reads again
# at every poll (as rep_report_current (lib.sh) does), and no converge of the
# cntlr, nor of its controller node (`cn inspect`), runs: obs_stamp's
# converge_start unset on both. A case's last step can leave the primary
# converging it, as a delete does for seconds at 32 slices, and no read of
# the cntlr runs while either converges (dnagent.md SH29, SH30): a status read
# can then find the primary's observation older than
# common.ObsMaxAgeIntervals of the cntlr interval and name a REPORT row for it.
STATUS_INSPECT=""
STATUS_SETTLED_LAST=""
status_pool_settled() { # <cntlr id>
	local pool rev conv node copying sig
	ctl_try sp get || return 1
	pool=$(jq_of "$CTL_OUT" '.sp_rev.revision')
	ctl_try cn inspect --addr "$PRIMARY_ADDR" || return 1
	node=$(jq_of "$CTL_OUT" '.obs_stamp.converge_start // ""')
	ctl_try cntlr inspect --id "$1" || return 1
	rev=$(jq_of "$CTL_OUT" '.applied_revision // "0"')
	conv=$(jq_of "$CTL_OUT" '.obs_stamp.converge_start // ""')
	copying=$(jq_of "$CTL_OUT" '[(.cntlr_info.grp_id_to_mirror_info // {}) | to_entries[]
		| select((.value.resync.active // false)
		         or ([.value.slot_list[]? | select(.fill != null)] | length) > 0)
		| "group \(.key)"] | join(", ")')
	sig="applied_revision $rev, the pool's revision $pool; converge of the cntlr running since: ${conv:-none}, of its node: ${node:-none}; mirrors still copying: ${copying:-none}"
	if [ "$sig" != "$STATUS_SETTLED_LAST" ]; then
		STATUS_SETTLED_LAST=$sig
		log "  cntlr $1: $sig"
	fi
	STATUS_INSPECT=$CTL_OUT
	case "$pool" in
	'' | *[!0-9]*) return 1 ;;
	esac
	case "$rev" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$rev" -ge "$pool" ] && [ -z "$conv" ] && [ -z "$node" ] && [ -z "$copying" ]
}

case_status_check() {
	stage 89 "status: the pool by the status read, its stores and mirrors by the primary's typed rows"
	local grps g faults line bad=0 st why n all token page s legs term mi

	sp_refresh
	sp_read_roles
	# shellcheck disable=SC2207
	grps=($(sp_field "[$SP_GRP_PATH | .grp_id] | .[]"))
	[ "${#grps[@]}" -gt 0 ] || die "sp get lists no group of $SP"
	term=$(sp_field '[.cntlr_list[] | select(.primary) | .primary_revision] | first')

	STATUS_SETTLED_LAST=""
	wait_until "$STATUS_SETTLE_WAIT" \
		"the primary, cntlr $PRIMARY_CNTLR_ID, to report the pool's revision with no converge running and its mirrors to run no fill and no resync" \
		status_pool_settled "$PRIMARY_CNTLR_ID"

	# Every page of the status read, its rows taken together.
	all='{"row_list":[]}'
	n=0
	token=""
	for ((page = 0; page < STATUS_PAGE_MAX; page++)); do
		if [ -n "$token" ]; then
			ctl_ok cluster get-status --json --page-token "$token"
		else
			ctl_ok cluster get-status --json
		fi
		all=$(printf '%s\n%s' "$all" "$CTL_OUT" | "$JQ" -s -c \
			'{row_list: (.[0].row_list + (.[1].row_list // []))}') ||
			die "the status read's pages did not join"
		n=$((n + $(jq_of "$CTL_OUT" '.sp_cnt // 0')))
		token=$(jq_of "$CTL_OUT" '.page_token // ""')
		[ -n "$token" ] || break
	done
	[ -z "$token" ] ||
		die "the status read still had a page after $STATUS_PAGE_MAX pages"
	assert_eq "$n" 1 "the status read read the case's one pool"
	faults=$(status_pool_faults "$all" "$SP" "$STATUS_ALLOW") ||
		die "the status check's pool filter did not run on the status read"
	while IFS= read -r line; do
		[ -n "$line" ] || continue
		case "$line" in
		allowed:*) log "  $line (a stage of the case left it and measured it)" ;;
		*)
			log "  $line"
			bad=1
			;;
		esac
	done <<<"$faults"
	[ "$bad" = 0 ] ||
		die "the status read names a fault of $SP (above): a case must end" \
			"with every store and mirror sound, and room"
	log "  the status read names no fault of $SP"

	# The primary's typed rows, from the winning reply of the wait above.
	for s in $(sp_field '.sp_conf.slice_id_list[]'); do
		st=$(jq_of "$STATUS_INSPECT" ".cntlr_info.slice_id_to_store[\"$s\"].status // \"absent\"")
		why=$(jq_of "$STATUS_INSPECT" ".cntlr_info.slice_id_to_store_info[\"$s\"] | type")
		if [ "$st" != RES_STATUS_OK ] || [ "$why" != object ]; then
			log "  slice $s's store on the primary: row $st, typed fields: $why"
			bad=1
		fi
	done
	for g in "${grps[@]}"; do
		legs=$(sp_field "[$SP_GRP_PATH | select(.grp_id == \"$g\") | .leg_list | length] | first")
		mi=$(jq_of "$STATUS_INSPECT" ".cntlr_info.grp_id_to_mirror_info[\"$g\"]")
		why=$(status_mirror_fault "$mi" "$legs" "$term")
		if [ -n "$why" ]; then
			case "$(printf '%s\n' "$STATUS_ALLOW" | grep -cx "STATUS_KIND_GROUP $g" || true)" in
			0)
				log "  group $g's mirror: $why"
				bad=1
				;;
			*) log "  group $g's mirror: $why (allowed: a stage of the case left it)" ;;
			esac
		fi
	done
	[ "$bad" = 0 ] ||
		die "the primary, cntlr $PRIMARY_CNTLR_ID, does not hold every store" \
			"and mirror of $SP sound (above): a case must end with every" \
			"mirror whole at the pool's term and every store read"
	log "  every store and every mirror of $SP (${#grps[@]} groups) reads sound" \
		"and whole on the primary, cntlr $PRIMARY_CNTLR_ID, at term $term"
}
