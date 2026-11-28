#!/usr/bin/env bash
#
# cdc_test.sh — the `dnv-cdc` integration test of cdc.md, Integration test
# plan. Four servers, a real single-node etcd, a real four-instance dnv-cdc
# fleet, real nvmet targets over dm-zero and two real kernel NVMe hosts, driven
# from this machine over ssh by integtest/cdcctl (the gateway's write path for
# CdcEntry keys).
#
#   bash integtest/cdc_test.sh [--only <case>] [--cleanup-only] \
#       user@<s1> user@<s2> user@<h1> user@<h2>
#
# Cases (Integration test plan, Cases), in order, each in its own cluster ids
# and each after a fleet restart and a `cdcctl wipe`: smoke, matrix, lowlevel,
# flood, manyhosts, stas, ha, outage. Cleanup runs unconditionally at the start and,
# on success only, at the end: a failing run leaves etcd's data, every cdc
# log, the nvmet/dm state and the host connections in place and dumps the
# diagnostics (Integration test plan, Cleanup).
#
# SUDO: s1 needs none — etcd, the cdc fleet and cdcctl are plain user
# processes. s2 and both hosts need passwordless sudo: nvmet configfs, device
# mapper, `nvme connect`, udev and systemd are all root.
#
# Log reading: every cdc log is one JSON object per line, and a log being
# appended to while we `cat` it can end in a torn line, so every read goes
# through `jq -R 'fromjson? // empty'` (recs below) — a partial last line is
# dropped, never fails an assertion.
#
# Three facts of the lab stack (Linux 7.0, nvme-cli 2.16, nvme-stas 2.4.1)
# that shape several assertions below:
#
#  1. The discovery AEN reaches a host as the udev property
#     NVME_AEN=0x70f002 (the AER completion's dword 0 verbatim), NOT as
#     `NVME_EVENT=discovery` — no kernel emits that. It is also exactly what
#     /usr/lib/udev/rules.d/70-nvmf-autoconnect.rules matches on.
#  2. That autoconnect rule fires nvmf-connect@.service, so setup MASKS that
#     unit on both hosts and cleanup unmasks it (nvme-stas 2.x has no knob of
#     its own). It is masked for EVERY case: it would otherwise connect behind
#     case L's back the instant an AEN landed, which is what case L measures.
#  3. nvme-stas sends the TP-8010 DIM command (opcode 21h) WITH in-capsule
#     data to every discovery controller. Terminating the connection over that
#     puts stas in a permanent connect/reset loop; refusing the command with
#     invalid opcode is what it expects (cdc.md NP2). Case T guards this.
#
set -euo pipefail

# ---------------------------------------------------------------------------
# Constants (Integration test plan, Topology, Cases and What a pass means)
# ---------------------------------------------------------------------------

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
BIN_DIR="$REPO_ROOT/integtest/bin"
CDC_BIN="$REPO_ROOT/bin/dnv-cdc"
CDCCTL_BIN="$BIN_DIR/cdcctl"
# workerctl is the worker suite's etcd driver and is never shipped anywhere by
# THIS suite. It is built here for one subcommand, `constants`, which prints
# the common package's constants as JSON on the driver (see read_constants).
WORKERCTL_BIN="$BIN_DIR/workerctl"

# The pinned etcd release, its place in integtest/bin/cache (ETCD_DIST under
# ETCD_CACHE_DIR) and its download-and-verify path come from one file, which
# every suite that starts an etcd shares with `make fetch-etcd`:
# fetch_etcd (integtest/fetch_etcd.sh).
. "$REPO_ROOT/integtest/fetch_etcd.sh"
# common.EtcdMaxTxnOps — a DEPLOYMENT requirement of every etcd serving dnv,
# not a knob of this suite. The value is NOT typed here: read_constants() fills
# it at preflight from `workerctl constants`, which prints the Go constants as
# JSON.
#
# Several transactions in dnv are above etcd's default cap of 128 with a size
# that named constants bound. The one that SIZES the requirement is
# CreateStoragePool at its widest shape — MaxSliceCntPerSp slices,
# MaxAllocLegPerGrp legs per group (raid1) and MaxCntlrCntPerSp cntlrs
# (architecture.md, Storage pools); the sp drain's D2 batch (dnv-worker.md
# SPD10), a created-flip transaction of MaxFlipCreatedPerTxn tds
# (dnv-worker.md RW19) and a clone flip over MaxCloneCntPerSp clones
# (dnv-worker.md MD6) are three more, and their compare counts are asserted
# from the named constants in gateway/txnbudget_test.go, not restated here.
# The cdc suite creates no storage pool, so none of these four runs and the
# flag changes nothing it observes; it is passed anyway so that every etcd
# this tree starts — in the shell suites that start one and in the Go test
# launchers of etcdutil, model, worker and gateway — gets the flag from the
# same constant.
ETCD_MAX_TXN_OPS=
# common.EtcdMaxRequestBytes — the --max-request-bytes every etcd serving dnv
# MUST run with (dnv-worker.md, Constants this document owns), read by
# read_constants() like ETCD_MAX_TXN_OPS. The request that SIZES it, the
# provisioned flip over every slice of a pool at the widest shape, never
# happens here, so this flag too changes nothing the suite observes and is
# passed for the same reason.
ETCD_MAX_REQUEST_BYTES=
# common.CdcMaxPendingConnCnt and common.DefaultCdcPendingTmoMs, the pending
# cap and the pre-Connect deadline of cdc.md NP1 and NP10, read the same way:
# the flood case sizes its flood by the cap and its waits by the deadline,
# rounded up to whole seconds here.
CDC_PENDING_CAP=
CDC_PENDING_TMO_S=

WORK=/var/tmp/dnv-cdc-integtest

# The ports (Integration test plan, Topology): none shared with the worker
# suite (12379/12380, 12381-12384 in its three-member mode, 296xx/297xx) or
# the agent suites (29528/29529/4200).
ETCD_CLIENT_PORT=13379
ETCD_PEER_PORT=13380
CDC_PORT_BASE=18009               # cdc0..cdc3 -> 18009..18012
NVMET_PORT_BASE=14420             # port1..port4 -> 14420..14423
S1_PORTS=(13379 13380 18009 18010 18011 18012)
S2_PORTS=(14420 14421 14422 14423)

# common.DnvPrefix — the first field of every dnv etcd key.
DNV_PREFIX=dnv

CDC_DIRS=(cdc0 cdc1 cdc2 cdc3)
# The range split (Integration test plan, Topology): two twins of the low
# half, two of the high half.
CDC_RANGE_LOW=0,1,2,3,4,5,6,7
CDC_RANGE_HIGH=8,9,a,b,c,d,e,f

# Polling budgets (Integration test plan, What a pass means).
WAIT_SHORT=5
WAIT_AEN=15
WAIT_CONN=20
WAIT_STAS=30
# How long a "nothing must happen" assertion settles for before it is checked.
SETTLE=3
# The outage case keeps every cdc down this long, past the 600 seconds after
# which the kernel gives up a host's lost connection to a cdc at its default
# ctrl_loss_tmo, and probes the host every OUTAGE_PROBE seconds meanwhile. A
# run of the outage case alone may give another length (--outage-secs); for
# one shorter than OUTAGE_GIVEUP no probe comes late enough to check that the
# kernel gave the discovery controllers up, and the case logs that it did not
# check it.
OUTAGE_SECS=900
OUTAGE_PROBE=30
# From OUTAGE_GIVEUP seconds into the outage, the kernel must have given up
# every host's discovery controller to the fleet: ctrl_loss_tmo's 600 plus a
# reconnect delay and a margin. Once the fleet is back, stafd connects again
# only at its own retry, 60 s after the kernel gave a controller up and every
# 60 s from then, so the hosts' reconnects get OUTAGE_RECONNECT seconds.
OUTAGE_GIVEUP=690
OUTAGE_RECONNECT=120
# The flood case opens twice the pending cap and FLOOD_EXTRA more: the
# connections past the first wave wait in cdc0's listen backlog from the
# start, and FLOOD_EXTRA of them still wait there once the second wave holds
# the cap.
FLOOD_EXTRA=16
# The manyhosts case: the stafd copies each host runs, each a host of its
# own; the entries of its own each copy gets in each half; the memory one
# copy needs, its stafd and its bus, rounded up from what the lab measures,
# and the memory the host must keep beyond the copies; and the bound of a
# wait for every copy, all of them reading their logs on one two-CPU host.
MANY_PER_HOST=16
MANY_OWN=3
MANY_COPY_MIB=48
MANY_SPARE_MIB=256
WAIT_MANY=120

NQN_PREFIX=nqn.2024-01.io.dnv-it:cdc
# DISC_NQN is the well-known discovery NQN: the SUBNQN of the record of the
# cdc itself that opens every discovery log (cdc.md DS12).
DISC_NQN=nqn.2014-08.org.nvmexpress.discovery
# The ghost identity (Integration test plan, Topology), used only through an
# explicit -q/-I pair from h1.
GHOST_NQN="$NQN_PREFIX:ghost"

# The test subsystems (Integration test plan, Topology), seven in this suite,
# created once at setup. SS_UUID is the namespace uuid a host waits for;
# SS_PORTS is the setup-shape port link list.
SS_NAMES=(ssa ssb ssc ssd sse ssf ssx)
UUID_PREFIX=0000cdc0-0000-4000-8000-0000000000
declare -A SS_UUID=(
	[ssa]="${UUID_PREFIX}01" [ssb]="${UUID_PREFIX}02" [ssc]="${UUID_PREFIX}03"
	[ssd]="${UUID_PREFIX}04" [sse]="${UUID_PREFIX}05" [ssf]="${UUID_PREFIX}06"
	[ssx]="${UUID_PREFIX}07"
)
declare -A SS_PORTS=(
	[ssa]="1" [ssb]="2" [ssc]="3" [ssd]="1 2" [sse]="3" [ssf]="4" [ssx]="4"
)

# The entry set: shard code, sp id and ss id per subsystem. ssC sits at
# shard 80, the high half's first code: range digit 8 owns the codes 80 to 8f
# (cdc.md DS2).
declare -A E_SHARD=(
	[ssa]=00 [ssb]=07 [ssc]=80 [ssd]=ff [sse]=3c [ssf]=81 [ssx]=05
)
declare -A E_SP=(
	[ssa]=0x1 [ssb]=0x1 [ssc]=0x2 [ssd]=0x2 [sse]=0x3 [ssf]=0x4 [ssx]=0x5
)
declare -A E_SS=(
	[ssa]=0xa [ssb]=0xb [ssc]=0xc [ssd]=0xd [sse]=0xe [ssf]=0xf [ssx]=0x11
)

# The cluster ids, one per case (Integration test plan, Cases). The
# cross-cluster entry (ssF) lives in the case id with a leading 1 nibble
# (M -> 0x1cdc2).
declare -A CASE_CID=(
	[smoke]=0xcdc1 [matrix]=0xcdc2 [lowlevel]=0xcdc3 [stas]=0xcdc4 [ha]=0xcdc5
	[flood]=0xcdc6 [manyhosts]=0xcdc7 [outage]=0xcdc8
)

# flood and manyhosts run before stas: like lowlevel, they need the host's
# own stas daemons stopped.
CASES=(smoke matrix lowlevel flood manyhosts stas ha outage)

# The uevent property the discovery-log-change AEN reaches a host as (header
# item 1).
AEN_PROP='NVME_AEN=0x70f002'

# ---------------------------------------------------------------------------
# Mutable state
# ---------------------------------------------------------------------------

S1="" S2="" H1="" H2=""
IP1="" IP2="" IPH1="" IPH2=""
# H1NQN/H2NQN are the hosts' own /etc/nvme/hostnqn, read at setup
# (Integration test plan, Topology).
H1NQN="" H2NQN=""
GHOST_ID=""
JQ=jq
ONLY=""
CLEANUP_ONLY=0
# --outage-secs as the command line gives it, empty when absent (parse_args).
OUTAGE_SECS_OPT=""
CASE=setup
CID=""
CID2=""
STAGE="(startup)"
SETUP_DONE=0
QUIET=0
STAS_RUNNING=0
RUN_START=""

declare -A PID=()      # cdc dir -> pid recorded from $! at launch
declare -A RUNNING=()  # cdc dir -> 1 while we believe the process is alive

# The manyhosts case's copies by copy number g (h1's first, then h2's): the
# host NQN and host id each started under, as many_start printed them.
MANY_NQN=()
MANY_ID=()
# The manyhosts case's entries by name: shard code, sp id, ss id, nvmet port
# numbers in tr-conf order, the copy numbers allowed, and whether the entry
# is in etcd now. ME_NAMES keeps the order the entries were first named in.
declare -A ME_SHARD=() ME_SP=() ME_SS=() ME_TRS=() ME_ALLOW=() ME_LIVE=()
ME_NAMES=()

SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=accept-new
	-o ConnectTimeout=15 -o ServerAliveInterval=15)

# ---------------------------------------------------------------------------
# Logging, assertions, failure handling
# ---------------------------------------------------------------------------

log() { echo "$*" >&2; }

# stage names the step for the failure report and mints the trace id
# `it-<case>-<step>`, which every cdcctl call of the step then stamps on its
# etcd records.
stage() {
	STAGE="$CASE: $2"
	TRACE="it-$CASE-$1"
	log ""
	log "=== $CASE: $2   [trace_id $TRACE]"
}
TRACE=it-setup

die() {
	log ""
	log "FAILED at stage '$STAGE' (trace_id $TRACE)"
	log "  $*"
	exit 1
}

assert_eq() { [ "$1" = "$2" ] || die "$3: got '$1', want '$2'"; }
assert_ne() { [ "$1" != "$2" ] || die "$3: got '$1', want anything else"; }
assert_ge() { [ "$1" -ge "$2" ] || die "$3: got $1, want >= $2"; }
assert_gt() { [ "$1" -gt "$2" ] || die "$3: got $1, want > $2"; }

jq_of() { printf '%s' "$1" | "$JQ" -r "$2"; }

on_exit() {
	local rc=$?
	trap - EXIT
	# The run's signal contract (e2e_integtest.md, E2E6): a run that
	# SIGTERM, SIGINT or SIGHUP stops before this handler exits non-zero and
	# logs no PASS; the removals below are best effort, as a signal while
	# they run, a dead terminal or tee or a full disk can end them early;
	# after a stopped or failed run, run the suite's --cleanup-only, as every
	# lab chain does. The lines below take the handler as far as they can: a
	# SIGTERM ends it at once, a Ctrl-C does nothing to this shell itself, a
	# SIGHUP and a SIGPIPE are ignored, output already gone goes to
	# /dev/null, and log loses a line it cannot write rather than end the
	# handler under set -e. rc keeps the code the run was
	# ending with, and the run exits with it but on a SIGTERM.
	trap - TERM
	trap : INT
	trap '' HUP
	trap '' PIPE
	printf '\n' >&2 2>/dev/null || exec >/dev/null 2>&1
	log() { echo "$*" >&2 || :; }
	if [ "$rc" -eq 0 ]; then
		if [ "$CLEANUP_ONLY" -eq 0 ] && [ "$SETUP_DONE" -eq 1 ]; then
			log ""
			log "=== end-of-run cleanup (success)"
			cleanup 1
		fi
		log ""
		log "PASS"
	else
		log ""
		log "########## diagnostics (Integration test plan, Cleanup) ##########"
		diagnostics || true
		log ""
		log "debris left in place on all four servers; failing stage '$STAGE'"
	fi
	[ -n "$TMPDIR_LOCAL" ] && rm -rf "$TMPDIR_LOCAL"
	exit "$rc"
}

# ---------------------------------------------------------------------------
# Remote execution (Integration test plan, Topology)
# ---------------------------------------------------------------------------

# ssh_to runs a command on one server. QUIET is raised while wait_until
# polls, so a twenty second poll does not bury the transcript.
ssh_to() { # <target> <cmd…>
	local target=$1
	shift
	[ "$QUIET" -eq 1 ] || log "[${target##*@}] $*"
	ssh "${SSH_OPTS[@]}" "$target" "$*"
}

s1() { ssh_to "$S1" "$@"; }
s2() { ssh_to "$S2" "sudo -n bash -c $(printf '%q' "$*")"; }
h() { # <h1|h2> <cmd…>
	local which=$1
	shift
	ssh_to "$(host_target "$which")" "sudo -n bash -c $(printf '%q' "$*")"
}
# hu is h without sudo, for reads that do not need it.
hu() { # <h1|h2> <cmd…>
	local which=$1
	shift
	ssh_to "$(host_target "$which")" "$*"
}

host_target() { # <h1|h2>
	case "$1" in
	h1) printf '%s' "$H1" ;;
	h2) printf '%s' "$H2" ;;
	*) die "unknown host $1" ;;
	esac
}

ok_or_true() { "$@" || true; }

# ctl is the driver wrapper (Integration test plan, The driver, `cdcctl`):
# every call carries the endpoint, the case's cluster and the stage's trace
# id. Each argument is quoted for the REMOTE shell with printf %q, because an
# etcd key and an NQN both contain characters the remote shell would otherwise
# re-split.
ctl() {
	local quoted
	quoted=$(printf '%q ' "$@")
	s1 "$WORK/bin/cdcctl --etcd 127.0.0.1:$ETCD_CLIENT_PORT" \
		"--cluster $CID --trace-id $TRACE $quoted"
}

# ctl2 is ctl against the second cluster id (the cross-cluster entry;
# Integration test plan, Cases).
ctl2() {
	local quoted
	quoted=$(printf '%q ' "$@")
	s1 "$WORK/bin/cdcctl --etcd 127.0.0.1:$ETCD_CLIENT_PORT" \
		"--cluster $CID2 --trace-id $TRACE $quoted"
}

# rlog reads one remote file, treating "not there yet" as empty and any OTHER
# failure as a failure: every count-based negative assertion below would
# silently pass on a broken ssh otherwise.
rlog() { # <target> <path>
	ssh "${SSH_OPTS[@]}" "$1" \
		"if [ -e $(printf '%q' "$2") ]; then cat -- $(printf '%q' "$2"); fi"
}

cpath() { printf '%s/%s/cdc.log' "$WORK" "$1"; }

# recs/recsr stream one cdc log through a jq filter. `-R` plus `fromjson?`
# makes a torn last line disappear instead of failing the whole read.
recs() { # <cdc dir> <filter> [jq args…]
	local dir=$1 filter=$2
	shift 2
	rlog "$S1" "$(cpath "$dir")" |
		"$JQ" -cR "$@" "fromjson? // empty | $filter"
}

recsr() { # <cdc dir> <filter> [jq args…]
	local dir=$1 filter=$2
	shift 2
	rlog "$S1" "$(cpath "$dir")" |
		"$JQ" -rR "$@" "fromjson? // empty | $filter"
}

# count_recs is deliberately not a bare pipeline: `recs | wc -l` prints "0"
# when the READ failed, and every `assert_eq "$(count_recs …)" 0` below would
# then pass on a broken ssh. The assignment carries the pipeline's status
# (pipefail), so a failed read dies here instead.
count_recs() { # <cdc dir> <filter> [jq args…]
	local out
	out=$(recs "$@" | wc -l | tr -d ' \n') ||
		die "reading $1's cdc log failed"
	printf '%s' "$out"
}

# ---------------------------------------------------------------------------
# The crash scan (cdc.md, Integration test plan, What a pass means)
# ---------------------------------------------------------------------------

# PANIC_PAT matches the first line of the report Go's runtime writes to a
# program's stderr, which is its log here, when the program dies of a panic or
# a fatal error. A JSON record starts with a brace, so a record that holds
# either word inside a field never matches.
PANIC_PAT='^(panic: |fatal error: )'

# panic_lines prints, as <log>:<line>:<text>, every line of each *.log under
# <dir> on the first server that PANIC_PAT matches, and fails when grep could not
# read them all: a log that was not read is not a log without a crash. The
# lines it found are printed either way.
panic_lines() { # <dir>
	s1 "grep -rnHaE --include='*.log' '$PANIC_PAT' $1 || [ \$? -eq 1 ]"
}

# panic_fmt prints hits, each on its own indented line after a line break,
# or nothing for none.
panic_fmt() { # <hits>
	[ -z "$1" ] || printf '\n    %s' "${1//$'\n'/$'\n'    }"
}

# panic_scan fails the case when a log of the work directory holds a crash
# line, naming the log and the line. The case loop calls it as each case ends,
# under a stage of its own, and the per-case reset calls it with in-reset,
# under the reset's stage, from truncate_logs right before it truncates the
# logs, so that a crash in the reset's stop of a program, or before the first
# case, is read too.
panic_scan() { # [in-reset]
	local hits
	[ "${1:-}" = in-reset ] || stage crash "the crash scan of every log"
	hits=$(panic_lines "$WORK") ||
		die "the crash scan could not read the logs under $WORK on $S1${hits:+; the lines it read:}$(panic_fmt "$hits")"
	[ -z "$hits" ] ||
		die "a program crashed; its log on $S1 holds:$(panic_fmt "$hits")"
}

# panic_dump prints, on the failure path, every crash line the logs of the
# work directory hold, so that a crash that failed a case through another
# check is named. It never fails.
panic_dump() {
	local hits
	hits=$(panic_lines "$WORK" 2>/dev/null) ||
		hits+=$'\n'"(the logs under $WORK could not all be read)"
	log "--- crash lines in the logs under $WORK on $S1"
	log "${hits:-(none)}"
	return 0
}

# panic_plant proves panic_lines at preflight, on a sample log in a scratch
# directory of the first server: a record that holds both prefixes inside a field
# must not match, the two crash lines planted after it must, and nothing else
# may.
panic_plant() {
	local d hits want
	d=$(s1 "mktemp -d /var/tmp/dnv-panic-plant-cdc.XXXXXX") ||
		die "making the crash scan's scratch directory on $S1 failed"
	case "$d" in
	/var/tmp/dnv-panic-plant-cdc.?*) ;;
	*) die "mktemp on $S1 printed '$d', not a scratch directory" ;;
	esac
	printf '%s\n' \
		'{"level":"ERROR","msg":"os command failed","stderr":"panic: in a field\nfatal error: in a field"}' \
		'panic: planted by the preflight' 'goroutine 1 [running]:' \
		'fatal error: planted by the preflight' |
		s1 "mkdir $d/sub && cat > $d/sub/plant.log" || {
			s1 "rm -rf $d" || true
			die "writing the crash scan's sample log on $S1 failed"
		}
	hits=$(panic_lines "$d") || hits="(the read failed)"
	s1 "rm -rf $d" || true
	want="$d/sub/plant.log:2:panic: planted by the preflight"
	want+=$'\n'"$d/sub/plant.log:4:fatal error: planted by the preflight"
	assert_eq "$hits" "$want" "the crash scan on its planted sample log"
}

# ---------------------------------------------------------------------------
# Polling (Integration test plan, What a pass means)
# ---------------------------------------------------------------------------

# wait_until polls once a second until the command exits 0, else dies.
wait_until() { # <secs> <label> <cmd…>
	local secs=$1 label=$2
	shift 2
	local deadline=$((SECONDS + secs)) saved=$QUIET
	QUIET=1
	while :; do
		if "$@"; then
			QUIET=$saved
			return 0
		fi
		if [ "$SECONDS" -ge "$deadline" ]; then
			QUIET=$saved
			die "timed out after ${secs}s waiting for: $label"
		fi
		sleep 1
	done
}

# ---------------------------------------------------------------------------
# The cdc fleet (Integration test plan, Topology)
# ---------------------------------------------------------------------------

cdc_port() { printf '%d' $((CDC_PORT_BASE + $1)); }

cdc_range() { # <instance index 0..3>
	if [ "$1" -lt 2 ]; then printf '%s' "$CDC_RANGE_LOW"; else
		printf '%s' "$CDC_RANGE_HIGH"
	fi
}

# start_cdc launches one instance with >> so an external truncation resets the
# write offset, records the pid from $! and signals by that pid afterwards.
start_cdc() { # <instance index 0..3>
	local dir="cdc$1" pid
	pid=$(s1 "nohup $WORK/bin/dnv-cdc" \
		"--etcd-endpoints 127.0.0.1:$ETCD_CLIENT_PORT" \
		"--range $(cdc_range "$1")" \
		"--tr-type tcp --adr-fam ipv4 --tr-addr $IP1" \
		"--tr-svc-id $(cdc_port "$1")" \
		"--log-level debug" \
		">> $WORK/$dir/cdc.log 2>&1 < /dev/null &" \
		"echo \$! > $WORK/$dir/pid; cat $WORK/$dir/pid")
	[ -n "$pid" ] || die "starting $dir produced no pid"
	PID[$dir]=$pid
	RUNNING[$dir]=1
	log "  $dir started, pid $pid, range $(cdc_range "$1"), port $(cdc_port "$1")"
}

sig_cdc() { # <dir> <signal>
	s1 "kill -$2 \$(cat $WORK/$1/pid)"
}

cdc_gone() { ! s1 "kill -0 \$(cat $WORK/$1/pid) 2>/dev/null"; }

# scans_at counts the `cdc scan complete` records one instance's log holds; a
# relaunch appends to a log the per-case reset truncated, so counting past a
# baseline is what proves THIS launch scanned.
scans_at() { # <dir>
	count_recs "$1" 'select(.msg == "cdc scan complete")'
}

scanned_since() { # <dir> <baseline>
	[ "$(scans_at "$1")" -gt "$2" ]
}

wait_scan() { # <dir> <baseline>
	wait_until "$WAIT_SHORT" "$1: cdc scan complete" scanned_since "$1" "$2"
}

# start_fleet launches all four instances and waits for one fresh scan each.
start_fleet() {
	local i dir
	declare -A base=()
	for i in 0 1 2 3; do
		dir="cdc$i"
		base[$dir]=$(scans_at "$dir")
	done
	for i in 0 1 2 3; do start_cdc "$i"; done
	for i in 0 1 2 3; do
		dir="cdc$i"
		wait_scan "$dir" "${base[$dir]}"
	done
}

stop_fleet() {
	local dir
	for dir in "${CDC_DIRS[@]}"; do
		[ "${RUNNING[$dir]-}" = 1 ] || continue
		ok_or_true sig_cdc "$dir" KILL
		unset "RUNNING[$dir]"
	done
	# Not wait_until: it dies on timeout, and `|| true` cannot catch an
	# exit. A fleet member that will not die is reported, not fatal — the
	# per-case reset that follows relaunches everything anyway.
	local deadline
	for dir in "${CDC_DIRS[@]}"; do
		deadline=$((SECONDS + WAIT_SHORT))
		while [ "$SECONDS" -lt "$deadline" ]; do
			if cdc_gone "$dir"; then break; fi
			sleep 1
		done
		cdc_gone "$dir" || log "  warning: $dir is still alive after ${WAIT_SHORT}s"
	done
}

# ---------------------------------------------------------------------------
# Driving etcd (Integration test plan, The driver, `cdcctl`)
# ---------------------------------------------------------------------------

# tr_arg renders one --tr value for a nvmet port number.
tr_arg() { printf 'tcp,ipv4,%s,%d' "$IP2" $((NVMET_PORT_BASE + $1 - 1)); }

# put_entry writes one CdcEntry of the entry set. Ports is a space-separated
# list of nvmet port numbers, in the order they must appear (it is the DS5
# tr-conf index). Every remaining argument is an allowed hostnqn; none means
# an entry that names no host, visible to no host (DS4).
put_entry() { # <ss> <"ports"> [allowed…]
	local ss=$1 ports=$2
	shift 2
	local args=(put --shard "${E_SHARD[$ss]}" --sp "${E_SP[$ss]}"
		--ss "${E_SS[$ss]}" --nqn "$NQN_PREFIX:$ss")
	local p a
	for p in $ports; do args+=(--tr "$(tr_arg "$p")"); done
	for a in "$@"; do args+=(--allowed "$a"); done
	ctl "${args[@]}" >/dev/null
}

# put_entry2 is put_entry against the second cluster id: the cross-cluster
# entry that proves DS1's all-clusters watch.
put_entry2() { # <ss> <"ports"> [allowed…]
	local ss=$1 ports=$2
	shift 2
	local args=(put --shard "${E_SHARD[$ss]}" --sp "${E_SP[$ss]}"
		--ss "${E_SS[$ss]}" --nqn "$NQN_PREFIX:$ss")
	local p a
	for p in $ports; do args+=(--tr "$(tr_arg "$p")"); done
	for a in "$@"; do args+=(--allowed "$a"); done
	ctl2 "${args[@]}" >/dev/null
}

del_entry() { # <ss>
	ctl del --shard "${E_SHARD[$1]}" --sp "${E_SP[$1]}" \
		--ss "${E_SS[$1]}" >/dev/null
}

wipe_entries() { ctl wipe >/dev/null; }

# put_matrix writes the whole entry set for the current case. ssA names no
# host: it is DS4's empty list, held by the low half and shown to no identity.
put_matrix() {
	put_entry ssa "1"
	put_entry ssb "2" "$H1NQN"
	put_entry ssc "3" "$H2NQN"
	put_entry ssd "1 2" "$H1NQN" "$H2NQN"
	put_entry sse "3" "$H1NQN"
	put_entry2 ssf "4" "$H2NQN"
}

# ---------------------------------------------------------------------------
# Discovery assertions (Integration test plan, What a pass means)
# ---------------------------------------------------------------------------

# disc_raw runs one `nvme discover` and PROPAGATES its exit status. identity
# "ghost" adds the ghost's -q/-I pair, which the kernel's 1:1 hostnqn rule
# makes mandatory together (Integration test plan, Topology).
#
# The status matters: a log with no subsystem record still answers, with
# status 0 and the record of the cdc itself alone (cdc.md DS12), while an
# instance that is down, a refused connection or a broken ssh are all
# non-zero. Swallowing the difference would make every "serves nothing"
# assertion below pass on a dead fleet.
disc_raw() { # <h1|h2> <instance> [ghost]
	local hostsel=$1 inst=$2 ident=${3-}
	local extra=""
	if [ "$ident" = ghost ]; then
		extra="-q $GHOST_NQN -I $GHOST_ID"
	fi
	h "$hostsel" "nvme discover -t tcp -a $IP1 -s $(cdc_port "$inst")" \
		"$extra -o json"
}

# json_or_empty passes JSON through and swallows anything else. It is applied
# only to output that already came back with status 0.
json_or_empty() {
	local out
	out=$(cat)
	case "$out" in
	'{'* | '['*) printf '%s' "$out" ;;
	*) : ;;
	esac
}

# disc_try echoes one discover's JSON, or returns non-zero when the command
# failed or printed something that is not JSON. It is the form the polling
# predicates use, where a transient failure must retry rather than abort.
disc_try() { # <h1|h2> <instance> [ghost]
	local out
	out=$(disc_raw "$@" 2>/dev/null) || return 1
	case "$out" in
	'{'*) printf '%s' "$out" ;;
	*) return 1 ;;
	esac
}

# disc_json is disc_try for a one-shot assertion: a failure is the run's
# failure, not a log with no subsystem record.
disc_json() { # <h1|h2> <instance> [ghost]
	local out rc=0
	# stdout only: stderr carries ssh_to's own transcript line as well as
	# nvme-cli's, and folding it in would make every answer "not JSON".
	out=$(disc_raw "$@" 2>/dev/null) || rc=$?
	if [ "$rc" != 0 ]; then
		die "$1: nvme discover against cdc$2 failed (rc $rc)"
	fi
	case "$out" in
	'{'*) printf '%s' "$out" ;;
	*) die "$1: nvme discover against cdc$2 printed no JSON: $out" ;;
	esac
}

# recs_of turns one discover's JSON into the set of (subnqn, traddr, trsvcid)
# triples of its subsystem records, one per line and sorted — the comparison
# unit of Integration test plan, What a pass means. The record of the cdc
# itself (cdc.md DS12) is left out by its SUBNQN, which every nvme-cli prints
# the same, rather than by its subtype's words; self_recs_of and the matrix
# case's self stage assert it apart.
recs_of() {
	"$JQ" -r --arg d "$DISC_NQN" '[.records[]? | select(.subnqn != $d) |
		"\(.subnqn)|\(.traddr)|\(.trsvcid)"] | sort | .[]'
}

# self_recs_of prints, for one discover's JSON, the record of the cdc itself
# (cdc.md DS12) as "<index>|<subtype>|<traddr>|<trsvcid>|<eflags>", one line
# per record of the discovery NQN, in log order.
self_recs_of() {
	"$JQ" -r --arg d "$DISC_NQN" '.records // [] | to_entries[] |
		select(.value.subnqn == $d) |
		"\(.key)|\(.value.subtype)|\(.value.traddr)|\(.value.trsvcid)|\(.value.eflags)"'
}

# assert_self is the matrix case's self stage (Integration test plan,
# Cases): instance <instance> answers identity <identity> with exactly one
# record of the cdc itself, first in the log, naming the address and port
# the host reached, of subtype "current discovery subsystem" and with the
# explicit persistent connection flag (cdc.md DS12; the words are libnvme's).
assert_self() { # <h1|h2> <instance> <identity|""> <label>
	local got want
	got=$(disc_json "$1" "$2" "$3" | self_recs_of)
	want="0|current discovery subsystem|$IP1|$(cdc_port "$2")|explicit discovery connections"
	if [ "$got" != "$want" ]; then
		die "$4: the record of the cdc itself
    got:  [$(printf '%s' "$got" | tr '\n' ' ')]
    want: [$want]"
	fi
	log "  ok: $4"
}

# disc_set is the assertion form: it dies if the discover did not answer.
disc_set() { # <h1|h2> <instance> [ghost]
	disc_json "$@" | recs_of
}

# rec renders one expected triple: a subsystem seen through one nvmet port.
rec() { # <ss> <nvmet port number>
	printf '%s:%s|%s|%d\n' "$NQN_PREFIX" "$1" "$IP2" \
		$((NVMET_PORT_BASE + $2 - 1))
}

# want_set renders an expected discovery result from "<ss>:<port>" pairs.
want_set() {
	local pair
	for pair in "$@"; do
		rec "${pair%%:*}" "${pair##*:}"
	done | sort
}

assert_disc() { # <h1|h2> <instance> <identity|""> <label> <ss:port…>
	local hostsel=$1 inst=$2 ident=$3 label=$4
	shift 4
	local got want
	got=$(disc_json "$hostsel" "$inst" "$ident" | recs_of)
	want=$(want_set "$@")
	if [ "$got" != "$want" ]; then
		die "$label: discovery log mismatch
    got:  [$(printf '%s' "$got" | tr '\n' ' ')]
    want: [$(printf '%s' "$want" | tr '\n' ' ')]"
	fi
	log "  ok: $label"
}

# disc_matches / wait_disc are assert_disc's polling twins. They exist for
# case H, whose one-shot discovers share their endpoint with a stafd that is
# reconnecting to the very instance the case just restarted: the kernel refuses
# a second controller with the same base options while stas's own is still
# coming up, so a single-shot assertion there is racing a daemon, not the
# service under test.
disc_matches() { # <h1|h2> <instance> <identity|""> <ss:port…>
	local hostsel=$1 inst=$2 ident=$3 out
	shift 3
	out=$(disc_try "$hostsel" "$inst" "$ident") || return 1
	[ "$(printf '%s' "$out" | recs_of)" = "$(want_set "$@")" ]
}

wait_disc() { # <secs> <h1|h2> <instance> <identity|""> <label> <ss:port…>
	local secs=$1 hostsel=$2 inst=$3 ident=$4 label=$5
	shift 5
	wait_until "$secs" "$label" disc_matches "$hostsel" "$inst" "$ident" "$@"
	log "  ok: $label"
}

# twins_agree is the ha case's twin assertion (Integration test plan, Cases;
# DS2): two instances of one range serve the same, NON-EMPTY set of
# subsystem records; the record of the cdc itself names each instance's own
# port, so it differs by design (DS12) and recs_of leaves it out. Emptiness
# is excluded on purpose — two failed discovers also "agree".
twins_agree() { # <h1|h2> <instance a> <instance b>
	local ja jb a b
	ja=$(disc_try "$1" "$2") || return 1
	jb=$(disc_try "$1" "$3") || return 1
	a=$(printf '%s' "$ja" | recs_of)
	b=$(printf '%s' "$jb" | recs_of)
	[ -n "$a" ] && [ "$a" = "$b" ]
}

# disc_dev_set / disc_dev_genctr re-read the log through an EXISTING
# persistent controller: GENCTR is only meaningful on one (DS7; Integration
# test plan, What a pass means).
disc_dev_json() { # <h1|h2> <nvmeN>
	local out rc=0
	# nvme-cli prints an "ignoring non matching command-line options" note
	# on stderr for a --device re-read; stdout is the JSON.
	out=$(h "$1" "nvme discover --device $2 -o json 2>/dev/null") || rc=$?
	if [ "$rc" != 0 ]; then
		die "$1: nvme discover --device $2 failed (rc $rc)"
	fi
	case "$out" in
	'{'*) printf '%s' "$out" ;;
	*) die "$1: nvme discover --device $2 printed no JSON: $out" ;;
	esac
}

disc_dev_set() { # <h1|h2> <nvmeN>
	disc_dev_json "$@" | recs_of
}

disc_dev_genctr() { # <h1|h2> <nvmeN>
	disc_dev_json "$@" | "$JQ" -r '.genctr // empty'
}

assert_dev_disc() { # <h1|h2> <nvmeN> <label> <ss:port…>
	local hostsel=$1 dev=$2 label=$3
	shift 3
	local got want
	got=$(disc_dev_set "$hostsel" "$dev")
	want=$(want_set "$@")
	if [ "$got" != "$want" ]; then
		die "$label: discovery log mismatch on $dev
    got:  [$(printf '%s' "$got" | tr '\n' ' ')]
    want: [$(printf '%s' "$want" | tr '\n' ' ')]"
	fi
	log "  ok: $label"
}

# ---------------------------------------------------------------------------
# Host state (Integration test plan, What a pass means)
# ---------------------------------------------------------------------------

uuid_path() { printf '/dev/disk/by-id/nvme-uuid.%s' "${SS_UUID[$1]}"; }

# have_dev answers a three-valued question with two values, so it has to say
# which: a bare `test -e` over ssh returns non-zero for BOTH "the node is not
# there" and "the ssh failed", and every assert_no_dev below would then pass on
# a broken connection.
have_dev() { # <h1|h2> <ss>
	local out
	out=$(hu "$1" "if [ -e $(uuid_path "$2") ]; then echo YES; else echo NO; fi")
	case "$out" in
	YES) return 0 ;;
	NO) return 1 ;;
	*) die "$1: probing $2 answered '$out', want YES or NO" ;;
	esac
}

wait_dev() { # <h1|h2> <ss>
	wait_until "$WAIT_CONN" "$1: $2 device node" have_dev "$1" "$2"
	log "  ok: $1 has $2 ($(uuid_path "$2"))"
}

wait_dev_gone() { # <h1|h2> <ss>
	wait_until "$WAIT_CONN" "$1: $2 device node to go away" \
		not_have_dev "$1" "$2"
	log "  ok: $1 no longer has $2"
}

not_have_dev() { ! have_dev "$1" "$2"; }

assert_dev() { # <h1|h2> <label> <ss…>
	local hostsel=$1 label=$2
	shift 2
	local ss
	for ss in "$@"; do
		have_dev "$hostsel" "$ss" ||
			die "$label: $hostsel is missing $ss ($(uuid_path "$ss"))"
	done
	log "  ok: $label ($hostsel has $*)"
}

assert_no_dev() { # <h1|h2> <label> <ss…>
	local hostsel=$1 label=$2
	shift 2
	local ss
	for ss in "$@"; do
		if have_dev "$hostsel" "$ss"; then
			die "$label: $hostsel has $ss, want absent"
		fi
	done
	log "  ok: $label ($hostsel does not have $*)"
}

# subsys_json is the bare, no-argument `nvme list-subsys -o json`. It is
# always the bare form: with a device argument the output shape changes and
# becomes ambiguous.
subsys_json() { # <h1|h2>
	local out rc=0
	out=$(h "$1" "nvme list-subsys -o json 2>/dev/null") || rc=$?
	if [ "$rc" != 0 ]; then
		die "$1: nvme list-subsys failed (rc $rc)"
	fi
	# An empty listing is a valid answer ('[]'); anything that is not JSON
	# is not, and reading it as "no subsystems" would make every teardown
	# assertion pass on a broken host.
	case "$out" in
	'['* | '{'*) printf '%s' "$out" ;;
	'') die "$1: nvme list-subsys printed nothing" ;;
	*) die "$1: nvme list-subsys printed no JSON: $out" ;;
	esac
}

# test_subsystems lists the live dnv-it subsystem NQNs on one host, sorted.
test_subsystems() { # <h1|h2>
	subsys_json "$1" | "$JQ" -r '[.[]?.Subsystems[]? |
		select(.NQN | startswith("nqn.2024-01.io.dnv-it:")) | .NQN] |
		sort | unique | .[]'
}

# subsys_trsvcids lists the transport service ids of one subsystem's live
# paths, sorted — the "two paths, one subsystem" assertion of the matrix case
# (Integration test plan, Cases).
subsys_trsvcids() { # <h1|h2> <ss>
	subsys_json "$1" | "$JQ" -r --arg n "$NQN_PREFIX:$2" \
		'[.[]?.Subsystems[]? | select(.NQN == $n) | .Paths[]? |
		 .Address | capture("trsvcid=(?<p>[0-9]+)").p] | sort | .[]'
}

# disc_ctrl_count is how many LIVE discovery controllers point at the cdc
# fleet — four per host once stas has converged (the stas case), three while
# one instance is down (the ha case; both in Integration test plan, Cases).
# The state matters: a controller whose instance died stays listed, in
# `connecting`, until stas's ctrl_loss_tmo.
disc_ctrl_count() { # <h1|h2>
	subsys_json "$1" | "$JQ" -r --arg ip "$IP1" \
		'[.[]?.Subsystems[]? |
		 select(.NQN == "nqn.2014-08.org.nvmexpress.discovery") | .Paths[]? |
		 select(.Address | contains("traddr=" + $ip)) |
		 select(.State == "live")] | length'
}

# disc_ctrl_states lists the state of every discovery controller of a host
# that points at the cdc fleet, live or not, one per line, sorted: the
# outage case logs how the kernel holds them while every cdc is down.
disc_ctrl_states() { # <h1|h2>
	subsys_json "$1" | "$JQ" -r --arg ip "$IP1" \
		'[.[]?.Subsystems[]? |
		 select(.NQN == "nqn.2014-08.org.nvmexpress.discovery") | .Paths[]? |
		 select(.Address | contains("traddr=" + $ip)) | .State] | sort | .[]'
}

connect_all() { # <h1|h2> <instance>
	h "$1" "nvme connect-all -t tcp -a $IP1 -s $(cdc_port "$2") 2>&1 || true"
}

host_wipe() { # <h1|h2>
	h "$1" "$WORK/cdc_host.sh wipe $IP1"
}

# host_wipe_data leaves the discovery controllers alone — see the wipe_data
# verb in cdc_host.sh.
host_wipe_data() { # <h1|h2>
	h "$1" "$WORK/cdc_host.sh wipe_data"
}

# ---------------------------------------------------------------------------
# Uevent capture (Integration test plan, The host helper, `cdc_host.sh`)
# ---------------------------------------------------------------------------

uevents_start() { # <h1|h2>
	h "$1" "$WORK/cdc_host.sh uev_start $WORK"
}

uevents_stop() { # <h1|h2>
	ok_or_true h "$1" "$WORK/cdc_host.sh uev_stop"
}

# aen_count is how many discovery-log-change AENs one host's capture holds for
# one controller. `udevadm monitor --property` prints one blank-line-separated
# block per event, so the count is the number of blocks whose DEVPATH ends in
# that controller AND that carry the AEN property (header item 1).
aen_count() { # <h1|h2> <nvmeN>
	# Same guard as count_recs: awk prints 0 on empty input, so a capture
	# that could not be READ would otherwise read as "no AEN arrived" — the
	# exact answer every DS6 negative below is looking for.
	local out
	out=$(rlog "$(host_target "$1")" "$WORK/uevents.log" |
		awk -v dev="$2" -v prop="$AEN_PROP" '
			BEGIN { RS = ""; n = 0 }
			$0 ~ ("DEVPATH=[^\n]*/" dev "\n") && index($0, prop) > 0 { n++ }
			END { printf "%d", n }') ||
		die "reading $1's uevent capture failed"
	printf '%s' "$out"
}

aen_ge() { # <h1|h2> <nvmeN> <n>
	[ "$(aen_count "$1" "$2")" -ge "$3" ]
}

wait_aen() { # <h1|h2> <nvmeN> <n>
	wait_until "$WAIT_AEN" "$1: $3 discovery AEN(s) on $2" \
		aen_ge "$1" "$2" "$3"
	log "  ok: $1 got $3 discovery AEN(s) on $2"
}

assert_aen_count() { # <h1|h2> <nvmeN> <want> <label>
	assert_eq "$(aen_count "$1" "$2")" "$3" "$4"
}

# ---------------------------------------------------------------------------
# nvme-stas (Integration test plan, The host helper, `cdc_host.sh`)
# ---------------------------------------------------------------------------

stas_start() { # <h1|h2>
	h "$1" "$WORK/cdc_host.sh stas_start $IP1 $WORK" \
		"$(cdc_port 0) $(cdc_port 1) $(cdc_port 2) $(cdc_port 3)"
}

stas_start_both() {
	local hostsel
	for hostsel in h1 h2; do stas_start "$hostsel"; done
	STAS_RUNNING=1
}

disc_ctrls_ge() { # <h1|h2> <n>
	[ "$(disc_ctrl_count "$1")" -ge "$2" ]
}

wait_stas_converged() { # <h1|h2>
	wait_until "$WAIT_STAS" "$1: four discovery connections to the fleet" \
		disc_ctrls_ge "$1" 4
	log "  ok: $1 holds four discovery connections to $IP1"
}

# no_test_subsystems is the stas case's mass-disconnect assertion (cdc.md,
# Integration test plan; DS6): stacd disconnected everything whose DLPE
# vanished. It is deliberately not a bare
# `[ -z "$(test_subsystems …)" ]`: subsys_json's die runs inside that
# substitution and ends only the subshell, so a listing that failed would come
# back empty, read as "no subsystems" and pass the wipe stage's waits at their
# first poll on a broken ssh. The assignment carries the pipeline's status
# (pipefail), so a failed read dies here instead, and so does a listing jq
# cannot parse.
no_test_subsystems() { # <h1|h2>
	local out
	out=$(test_subsystems "$1") ||
		die "$1: listing the dnv-it subsystems failed"
	[ -z "$out" ]
}

# ---------------------------------------------------------------------------
# The two remote helper scripts (Integration test plan, The target helper,
# `cdc_target.sh`, and The host helper, `cdc_host.sh`)
# ---------------------------------------------------------------------------
#
# They are generated here and scp'd rather than kept as files of their own, so
# integtest/ still holds exactly the suite's two artifacts, the script and the
# driver (Integration test plan, The host helper, `cdc_host.sh`). Everything
# they do needs root on the server they run on, so both are invoked through
# sudo.

TMPDIR_LOCAL=""

write_target_helper() { # <path>
	cat > "$1" <<'TARGET_EOF'
#!/usr/bin/env bash
#
# cdc_target.sh — the nvmet side of the dnv-cdc integration suite (cdc.md,
# Integration test plan, The target helper, `cdc_target.sh`). Runs on server 2
# under sudo. Verbs: setup <ip>, link <ss> <port>, unlink <ss> <port>,
# teardown.
#
# `setup` is rerun-tolerant, with the nvmet configfs rules baked in: every
# mkdir is create-guarded and every attribute is written ONLY when the object
# is first created. Re-reading an attribute and comparing is wrong by
# construction here — attr_serial reads back space-padded and device_uuid
# reads back reformatted — so existence, never equality, is the guard.
set -uo pipefail

NVMET=/sys/kernel/config/nvmet
NQN_PREFIX="nqn.2024-01.io.dnv-it:cdc"
PORT_BASE=14420
DM_PREFIX=dnv-cdc-it-
DM_SECTORS=131072 # 64 MiB
SS_NAMES="ssa ssb ssc ssd sse ssf ssx"

die() { echo "cdc_target.sh: $*" >&2; exit 1; }

uuid_of() {
	case "$1" in
	ssa) echo 0000cdc0-0000-4000-8000-000000000001 ;;
	ssb) echo 0000cdc0-0000-4000-8000-000000000002 ;;
	ssc) echo 0000cdc0-0000-4000-8000-000000000003 ;;
	ssd) echo 0000cdc0-0000-4000-8000-000000000004 ;;
	sse) echo 0000cdc0-0000-4000-8000-000000000005 ;;
	ssf) echo 0000cdc0-0000-4000-8000-000000000006 ;;
	ssx) echo 0000cdc0-0000-4000-8000-000000000007 ;;
	*) die "unknown subsystem $1" ;;
	esac
}

# ports_of is the setup shape (Integration test plan, Topology): which nvmet
# ports a subsystem is linked to when nothing has moved. ssD deliberately sits
# on two, which is what gives one subsystem two paths on the host.
ports_of() {
	case "$1" in
	ssa) echo 1 ;;
	ssb) echo 2 ;;
	ssc) echo 3 ;;
	ssd) echo "1 2" ;;
	sse) echo 3 ;;
	ssf) echo 4 ;;
	ssx) echo 4 ;;
	*) die "unknown subsystem $1" ;;
	esac
}

subsys_dir() { echo "$NVMET/subsystems/$NQN_PREFIX:$1"; }
link_path() { echo "$NVMET/ports/$2/subsystems/$NQN_PREFIX:$1"; }

do_link() {
	local target link
	target=$(subsys_dir "$1")
	link=$(link_path "$1" "$2")
	[ -d "$target" ] || die "subsystem $1 does not exist"
	# Never re-create a link that is already there: removing and re-adding a
	# live port link stalls every host that is using it.
	if [ ! -e "$link" ]; then
		ln -s "$target" "$link" || die "linking $1 to port $2 failed"
	fi
}

do_unlink() {
	local link
	link=$(link_path "$1" "$2")
	if [ -e "$link" ]; then
		rm -f "$link" || die "unlinking $1 from port $2 failed"
	fi
}

setup() {
	local ip=$1 n ss dir ns want got
	[ -n "$ip" ] || die "setup needs the server's ip"
	modprobe nvmet || die "modprobe nvmet failed"
	modprobe nvmet-tcp || die "modprobe nvmet-tcp failed"
	modprobe dm-zero 2>/dev/null || true
	[ -d "$NVMET" ] || die "no $NVMET after modprobe"
	dmsetup targets | grep -q '^zero ' || die "no dm-zero target"

	for ss in $SS_NAMES; do
		if ! dmsetup info "$DM_PREFIX$ss" >/dev/null 2>&1; then
			dmsetup create "$DM_PREFIX$ss" \
				--table "0 $DM_SECTORS zero" ||
				die "dmsetup create $DM_PREFIX$ss failed"
		fi
	done

	for n in 1 2 3 4; do
		dir="$NVMET/ports/$n"
		want=$((PORT_BASE + n - 1))
		if [ -d "$dir" ]; then
			# Never ADOPT a port this suite did not create: teardown
			# deletes what setup claimed, links and all, and silently
			# taking over an operator's port 1 would delete their
			# subsystem links with it.
			got=$(cat "$dir/addr_trsvcid" 2>/dev/null | tr -d ' ')
			[ "$got" = "$want" ] || die \
				"nvmet port $n already exists with trsvcid '$got'," \
				"not this suite's $want — refusing to touch it"
			continue
		fi
		mkdir "$dir" || die "creating port $n failed"
		echo tcp > "$dir/addr_trtype" || die "port $n trtype"
		echo ipv4 > "$dir/addr_adrfam" || die "port $n adrfam"
		echo "$ip" > "$dir/addr_traddr" || die "port $n traddr"
		echo "$want" > "$dir/addr_trsvcid" || die "port $n trsvcid"
	done

	for ss in $SS_NAMES; do
		dir=$(subsys_dir "$ss")
		if [ ! -d "$dir" ]; then
			mkdir "$dir" || die "creating subsystem $ss failed"
			# Deliberately allow any host: if dnv-cdc ever leaks an entry
			# to the wrong host the resulting connect SUCCEEDS and the
			# wrong-device assertion catches it, instead of nvmet's own ACL
			# masking the leak (Integration test plan, The target helper,
			# `cdc_target.sh`).
			echo 1 > "$dir/attr_allow_any_host" || die "$ss allow_any_host"
			echo dnv-it > "$dir/attr_model" 2>/dev/null || true
		fi
		ns="$dir/namespaces/1"
		if [ ! -d "$ns" ]; then
			mkdir "$ns" || die "creating $ss namespace failed"
			echo "/dev/mapper/$DM_PREFIX$ss" > "$ns/device_path" ||
				die "$ss device_path"
			echo "$(uuid_of "$ss")" > "$ns/device_uuid" || die "$ss uuid"
			echo 1 > "$ns/enable" || die "enabling $ss namespace failed"
		fi
	done

	for ss in $SS_NAMES; do
		for n in $(ports_of "$ss"); do do_link "$ss" "$n"; done
	done
	echo "cdc_target.sh: setup ok"
}

# ours_port reports whether nvmet port n is one this suite created, judged by
# its transport service id. Teardown removes only those.
ours_port() {
	local got
	[ -d "$NVMET/ports/$1" ] || return 1
	got=$(cat "$NVMET/ports/$1/addr_trsvcid" 2>/dev/null | tr -d ' ')
	[ "$got" = "$((PORT_BASE + $1 - 1))" ]
}

teardown() {
	local n ss dir ns link
	# Links FIRST. Hosts are already disconnected by the caller's ordering:
	# an unlink under a live connection kills the controller with DNR and the
	# host never reconnects by itself.
	for n in 1 2 3 4; do
		ours_port "$n" || continue
		[ -d "$NVMET/ports/$n/subsystems" ] || continue
		for link in "$NVMET/ports/$n/subsystems"/*; do
			[ -e "$link" ] || continue
			rm -f "$link" 2>/dev/null || true
		done
	done
	for dir in "$NVMET/subsystems/$NQN_PREFIX":*; do
		[ -d "$dir" ] || continue
		for ns in "$dir/namespaces"/*; do
			[ -d "$ns" ] || continue
			echo 0 > "$ns/enable" 2>/dev/null || true
			rmdir "$ns" 2>/dev/null || true
		done
		rmdir "$dir" 2>/dev/null || true
	done
	for n in 1 2 3 4; do
		ours_port "$n" || continue
		rmdir "$NVMET/ports/$n" 2>/dev/null || true
	done
	for ss in $SS_NAMES; do
		dmsetup remove "$DM_PREFIX$ss" 2>/dev/null || true
	done
	echo "cdc_target.sh: teardown ok"
}

case "${1-}" in
setup) setup "${2-}" ;;
link) do_link "${2-}" "${3-}" && echo "linked ${2-} to port ${3-}" ;;
unlink) do_unlink "${2-}" "${3-}" && echo "unlinked ${2-} from port ${3-}" ;;
teardown) teardown ;;
*) die "usage: cdc_target.sh setup <ip> | link <ss> <port> | unlink <ss> <port> | teardown" ;;
esac
TARGET_EOF
	chmod 0755 "$1"
}

write_host_helper() { # <path>
	cat > "$1" <<'HOST_EOF'
#!/usr/bin/env bash
#
# cdc_host.sh — the host side of the dnv-cdc integration suite (cdc.md,
# Integration test plan, The host helper, `cdc_host.sh`, and Cleanup). Runs on
# h1/h2 under sudo. Verbs:
#
#   wipe <cdc-ip>          disconnect every dnv-it subsystem and every
#                          discovery controller pointing at the cdc fleet,
#                          and close a flood left over
#   wipe_data              disconnect every dnv-it subsystem only, leaving
#                          the discovery controllers to stafd, and close a
#                          flood left over
#   mask / unmask          neutralise nvme-cli's nvmf autoconnect
#   stas_start <ip> <work> <p0> <p1> <p2> <p3>
#   stas_stop <work>
#   uev_start <work> / uev_stop
#   flood_start <ip> <port> <n> <work>
#                          open n idle TCP connections to one cdc instance,
#                          held by one process, and print n once all are open
#   flood_stop             close them
#   writer_start <device> <limit secs>
#                          the outage case's write loop on one device
#   writer_stat            its "<writes that worked> <writes that failed>"
#   writer_stop            stop it
#
# The uevent capture, the flood and the writer are stopped by the pid files
# they write in
# the directory this helper is shipped to, the suite's work directory, so a
# stop never signals a process of another suite or of the host itself.
#   flood_count <work> <tcp state>
#                          how many of the flood's sockets are in that state
#   many_start <work> <nqn base> <n> <ip> <p0> <p1> <p2> <p3>
#                          start the manyhosts case's n stafd copies, each a
#                          host of its own, and print "<NN> <hostnqn>
#                          <hostid>" per copy once each owns its bus name
#   many_dump <work>       every copy's discovery controllers and cached log
#                          records, read over its own bus
#   many_ctrls <ip>        "<hostnqn> <hostid> <trsvcid> <state>" of every
#                          kernel discovery controller pointing at the fleet
#   many_stop <work>       stop the copies, disconnect their controllers and
#                          put the shared udev override back
#   many_state <work>      the host state record the case compares before and
#                          after
#
# It never uses `nvme disconnect-all`: that would take down subsystems this
# suite has nothing to do with.
set -uo pipefail

DISC_NQN=nqn.2014-08.org.nvmexpress.discovery
TEST_NQN_PREFIX="nqn.2024-01.io.dnv-it:"
# HERE is the directory the suite shipped this helper to, its work directory,
# where the uevent capture's and the flood's pid files live.
HERE=${0%/*}

# kill_recorded sends <signal> to the process a pid file names while the
# first word of its command line is still <name>, and removes the file: a
# pid the kernel has given to another process since is left alone.
kill_recorded() { # <pid file> <name> <signal>
	local pid="" argv0=""
	[ -f "$1" ] || return 0
	read -r pid < "$1" || true
	IFS= read -r -d '' argv0 2>/dev/null < "/proc/$pid/cmdline" || true
	if [ -n "$pid" ] && [ "$argv0" = "$2" ]; then
		kill "-$3" "$pid" 2>/dev/null || true
	fi
	rm -f "$1"
}

disconnect_test_subsystems() {
	local sysfs nqn
	for sysfs in /sys/class/nvme-subsystem/*/subsysnqn; do
		[ -e "$sysfs" ] || continue
		nqn=$(cat "$sysfs" 2>/dev/null) || continue
		case "$nqn" in
		"$TEST_NQN_PREFIX"*)
			nvme disconnect -n "$nqn" >/dev/null 2>&1 || true
			;;
		esac
	done
}

disconnect_discovery() {
	local ip=$1 ctrl name nqn addr
	for ctrl in /sys/class/nvme/nvme*; do
		[ -e "$ctrl/subsysnqn" ] || continue
		nqn=$(cat "$ctrl/subsysnqn" 2>/dev/null) || continue
		[ "$nqn" = "$DISC_NQN" ] || continue
		addr=$(cat "$ctrl/address" 2>/dev/null) || addr=""
		case "$addr" in
		*"traddr=$ip"*)
			name=$(basename "$ctrl")
			nvme disconnect -d "$name" >/dev/null 2>&1 || true
			;;
		esac
	done
}

uev_stop() {
	kill_recorded "$HERE/uev.pid" udevadm TERM
}

# The outage case's write loop (cdc.md, Integration test plan): a bash named
# dnv-cdc-writer under its own pid, as the flood is, that writes 4 KiB with
# fsync to a device every second and keeps "<writes that worked> <writes that
# failed>" in writer.stat, until writer_stop or its own time limit, so a run
# that dies leaves no writer for long. dd runs without oflag=, which the
# lab's uutils dd mishandles, and with nocreat, so a write after the device
# went fails instead of making a plain file at the device's path.
writer_start() { # <device> <limit secs>
	writer_stop
	rm -f "$HERE/writer.stat" "$HERE/writer.stat.tmp"
	(
		trap '' HUP
		exec -a dnv-cdc-writer bash -c '
			ok=0
			fail=0
			end=$((SECONDS + $2))
			while [ "$SECONDS" -lt "$end" ]; do
				if dd if=/dev/zero of="$1" bs=4096 count=1 conv=fsync,nocreat 2>/dev/null; then
					ok=$((ok + 1))
				else
					fail=$((fail + 1))
				fi
				echo "$ok $fail" > "$3/writer.stat.tmp" &&
					mv "$3/writer.stat.tmp" "$3/writer.stat"
				sleep 1
			done' writer "$1" "$2" "$HERE"
	) > /dev/null 2>&1 < /dev/null &
	echo "$!" > "$HERE/writer.pid"
}

writer_stop() {
	kill_recorded "$HERE/writer.pid" dnv-cdc-writer TERM
}

# The flood case's idle connections (cdc.md, Integration test plan). One
# process holds every socket through bash's /dev/tcp, so the flood needs no
# netcat of any flavour. The subshell ignores HUP like nohup, then execs a
# bash named dnv-cdc-flood under its own pid. That bash opens the sockets and
# then waits, for ten minutes at most, in a read on a FIFO it holds both ends
# of, so no other process ever shares a socket. It never execs sleep under its
# name: uutils coreutils can be one binary that picks the utility by the name
# it is run under. The flood never reads a socket and never closes one, so a
# socket the instance has closed stays in CLOSE-WAIT, which is how the suite
# counts the connections the instance ended.
flood_start() { # <ip> <port> <n> <work>
	local ip=$1 port=$2 n=$3 work=$4 i pid
	flood_stop
	mkdir -p "$work"
	rm -f "$work/flood.pid" "$work/flood.opened" "$work/flood.fifo"
	mkfifo "$work/flood.fifo" || {
		echo "cdc_host.sh: mkfifo $work/flood.fifo failed" >&2
		exit 1
	}
	(
		trap '' HUP
		exec -a dnv-cdc-flood bash -c '
			ulimit -n $(($3 + 64)) 2>/dev/null || true
			for ((i = 0; i < $3; i++)); do
				exec {fd}<>"/dev/tcp/$1/$2" || exit 1
			done
			exec {hold}<>"$4/flood.fifo" || exit 1
			echo "$3" > "$4/flood.opened"
			read -r -t 600 -u "$hold" _ || true' flood "$ip" "$port" "$n" "$work"
	) > /dev/null 2>&1 < /dev/null &
	pid=$!
	echo "$pid" > "$work/flood.pid"
	for i in $(seq 1 100); do
		if [ -s "$work/flood.opened" ]; then
			cat "$work/flood.opened"
			return 0
		fi
		kill -0 "$pid" 2>/dev/null || break
		sleep 0.1
	done
	flood_stop
	echo "cdc_host.sh: the flood did not open its $n connections" >&2
	exit 1
}

# flood_stop kills the flood by the pid flood_start recorded, in the work
# directory the suite passes it, which is this helper's.
flood_stop() {
	kill_recorded "$HERE/flood.pid" dnv-cdc-flood KILL
}

# flood_count counts the flood's sockets in one TCP state, by the flood's pid
# (ss shows the process by its comm, bash, not by the name it runs under). No
# flood started is a count of 0; a failed ss is an error, never a count.
flood_count() { # <work> <tcp state>
	local pid out
	pid=$(cat "$1/flood.pid" 2>/dev/null) || {
		echo 0
		return 0
	}
	out=$(ss -tnpH state "$2") || {
		echo "cdc_host.sh: ss -tnpH state $2 failed" >&2
		exit 1
	}
	printf '%s\n' "$out" | grep -c "pid=$pid," || true
}

# nvme-cli installs /usr/lib/udev/rules.d/70-nvmf-autoconnect.rules, which
# starts nvmf-connect@.service on the very AEN this suite measures. Masking the
# unit leaves exactly one connector active: the operator (cases S, M, L) or
# stacd (cases T, H). nvme-stas 2.4.1 offers no knob of its own for this.
#
# do_mask reads the result back instead of announcing it. Both mask calls
# carry `|| true` (a mask can fail, on a read-only /etc for one), so an
# unconditional `echo masked` would pass setup with nvme-cli's autoconnect
# still live for the whole run. `systemctl is-enabled` prints `masked` for a
# masked unit and exits 1, hence its own `|| true`: the word is the evidence,
# not the status. Anything else comes back as the two states it read
# (`unreadable` for a read that printed nothing), and setup's comparison
# prints them.
do_mask() {
	local svc tgt
	systemctl mask nvmf-connect@.service >/dev/null 2>&1 || true
	systemctl mask nvmf-connect.target >/dev/null 2>&1 || true
	svc=$(systemctl is-enabled nvmf-connect@.service 2>/dev/null) || true
	tgt=$(systemctl is-enabled nvmf-connect.target 2>/dev/null) || true
	if [ "$svc" = masked ] && [ "$tgt" = masked ]; then
		echo masked
	else
		printf 'service=%s target=%s\n' "${svc:-unreadable}" \
			"${tgt:-unreadable}"
	fi
}

do_unmask() {
	systemctl unmask nvmf-connect@.service >/dev/null 2>&1 || true
	systemctl unmask nvmf-connect.target >/dev/null 2>&1 || true
	echo unmasked
}

backup_stas() { # <work>
	local work=$1 f
	mkdir -p "$work/stas-backup"
	for f in stafd.conf stacd.conf; do
		if [ -f "/etc/stas/$f" ] && [ ! -f "$work/stas-backup/$f" ]; then
			cp -p "/etc/stas/$f" "$work/stas-backup/$f"
		fi
	done
	# A marker distinguishes "there was nothing to back up" from "the backup
	# is missing", so restore never invents a file the host never had.
	touch "$work/stas-backup/.taken"
}

restore_stas() { # <work>
	local work=$1 f
	[ -f "$work/stas-backup/.taken" ] || return 0
	for f in stafd.conf stacd.conf; do
		if [ -f "$work/stas-backup/$f" ]; then
			cp -p "$work/stas-backup/$f" "/etc/stas/$f"
		else
			rm -f "/etc/stas/$f"
		fi
	done
}

stas_start() { # <ip> <work> <p0> <p1> <p2> <p3>
	local ip=$1 work=$2
	shift 2
	command -v stafd >/dev/null 2>&1 || {
		echo "cdc_host.sh: stafd is not installed" >&2
		exit 1
	}
	backup_stas "$work"
	mkdir -p /etc/stas
	{
		echo '[Global]'
		echo 'tron=false'
		echo 'hdr-digest=false'
		echo 'data-digest=false'
		echo 'kato=10'
		echo 'ignore-iface=false'
		echo 'ip-family=ipv4'
		# dnv-cdc advertises no PLEOS, so stafd would not use PLEO anyway;
		# saying so explicitly keeps the request shape pinned across stas
		# versions.
		echo 'pleo=disabled'
		echo
		echo '[Service Discovery]'
		# No mDNS: the suite's endpoints are static (cdc.md, Scope and
		# placement, out of scope).
		echo 'zeroconf=disabled'
		echo
		echo '[Discovery controller connection management]'
		echo 'persistent-connections=true'
		echo
		echo '[Controllers]'
		local port
		for port in "$@"; do
			echo "controller = transport=tcp;traddr=$ip;trsvcid=$port"
		done
	} > /etc/stas/stafd.conf
	{
		echo '[Global]'
		echo 'tron=false'
		echo 'hdr-digest=false'
		echo 'data-digest=false'
		echo 'ip-family=ipv4'
		echo
		echo '[I/O controller connection management]'
		# Connect every DLPE, and disconnect the connections stacd itself
		# made once their DLPE vanishes. Scoping to stas's own connections
		# is deliberate: a wider scope would audit connections this suite
		# does not own.
		echo 'disconnect-scope=only-stas-connections'
		echo 'disconnect-trtypes=tcp'
		echo 'connect-attempts-on-ncc=0'
		echo
		echo '[Controllers]'
	} > /etc/stas/stacd.conf
	systemctl restart stafd stacd || {
		echo "cdc_host.sh: restarting stafd/stacd failed" >&2
		exit 1
	}
	systemctl is-active --quiet stafd || {
		echo "cdc_host.sh: stafd is not active" >&2
		exit 1
	}
	systemctl is-active --quiet stacd || {
		echo "cdc_host.sh: stacd is not active" >&2
		exit 1
	}
	echo "cdc_host.sh: stas started"
}

stas_stop() { # <work>
	systemctl stop stafd stacd >/dev/null 2>&1 || true
	restore_stas "$1"
	echo "cdc_host.sh: stas stopped"
}

# The manyhosts case's stafd copies (cdc.md, Integration test plan, The host
# helper, `cdc_host.sh`). Each copy is a host of its own and shares nothing
# with the others or with the host's own nvme-stas:
#
#  - its identity: stafd reads the host NQN and host id from the fixed path
#    /etc/stas/sys.conf, so each copy runs in a transient service whose
#    private mount puts the copy's own directory over /etc/stas. The
#    directory, not the file, is mounted: a host with no sys.conf of its own
#    would otherwise get an empty one created as the mount point;
#  - its bus: stafd takes a fixed well-known name on the system bus, and a
#    second owner dies at start, so each copy has a dbus-daemon of its own,
#    found through DBUS_SYSTEM_BUS_ADDRESS by the copy and by stafctl alike;
#  - its runtime directory: stafd keeps its last known controllers there,
#    and a shared one makes one copy adopt another's controller and delete
#    it.
#
# The copies share two things they cannot help sharing. Every copy sees
# every nvme uevent, and runs `systemctl restart nvmf-connect@…` for each
# discovery-change AEN of a controller it does not own; the unit is masked
# for the whole run (do_mask), so that costs a process start and does
# nothing. And every copy writes the same override of nvme-cli's
# autoconnect udev rule at start, which the first clean stop removes for
# all; many_start saves what was there and many_stop puts it back.
MANY_UNIT=dnv-cdc-many
MANY_UDEV=/run/udev/rules.d/70-nvmf-autoconnect.rules
MANY_BUS_NAME=org.nvmexpress.staf

# MANY_PARSE turns one `stafctl adlp -d` answer into many_dump's lines.
# stafctl prints a Python value, so it is parsed as one, never read as text:
# only the keys are relied on, not the layout of the printout.
MANY_PARSE='
import ast, sys
nn = sys.argv[1]
for dc in ast.literal_eval(sys.stdin.read()):
    ctrl = dc["discovery-controller"]
    port = ctrl["trsvcid"]
    print("dc", nn, ctrl["traddr"], port, ctrl["connected"])
    for rec in dc["log-pages"]:
        print("rec", nn, port, rec["subnqn"], rec["traddr"], rec["trsvcid"])
'

# many_units lists the case's loaded units, one name per line.
many_units() {
	systemctl list-units --all --plain --no-legend --type=service \
		"$MANY_UNIT-*" 2>/dev/null | awk '{ print $1 }'
}

many_owns_name() { # <copy dir>
	busctl --address="unix:path=$1/bus.sock" call org.freedesktop.DBus \
		/org/freedesktop/DBus org.freedesktop.DBus NameHasOwner s \
		"$MANY_BUS_NAME" 2>/dev/null | grep -qx 'b true'
}

many_start() { # <work> <nqn base> <n> <ip> <p0> <p1> <p2> <p3>
	local work=$1 base=$2 n=$3 ip=$4
	shift 4
	local root="$work/many" tool i nn dir id port deadline stafd_bin
	for tool in stafd stafctl dbus-daemon busctl systemd-run uuidgen python3; do
		command -v "$tool" >/dev/null 2>&1 || {
			echo "cdc_host.sh: $tool is not installed" >&2
			exit 1
		}
	done
	stafd_bin=$(command -v stafd)
	# A failed run's copies go first: the unit names and the directory are
	# reused.
	many_stop "$work" >/dev/null
	mkdir -p "$root" || exit 1
	if [ -e "$MANY_UDEV" ]; then
		cp -p "$MANY_UDEV" "$root/udev.saved" || exit 1
	else
		touch "$root/udev.absent" || exit 1
	fi
	for ((i = 0; i < n; i++)); do
		nn=$(printf '%02d' "$i")
		dir="$root/i$nn"
		mkdir -p "$dir/etc" || exit 1
		id=$(uuidgen) || exit 1
		{
			echo '[Host]'
			echo "nqn = $base-$nn"
			echo "id = $id"
			echo "symname = $MANY_UNIT-$nn"
		} > "$dir/etc/sys.conf"
		# stas_start's stafd.conf, the controllers being the four cdc
		# instances.
		{
			echo '[Global]'
			echo 'tron=false'
			echo 'hdr-digest=false'
			echo 'data-digest=false'
			echo 'kato=10'
			echo 'ignore-iface=false'
			echo 'ip-family=ipv4'
			echo 'pleo=disabled'
			echo
			echo '[Service Discovery]'
			echo 'zeroconf=disabled'
			echo
			echo '[Discovery controller connection management]'
			echo 'persistent-connections=true'
			echo
			echo '[Controllers]'
			for port in "$@"; do
				echo "controller = transport=tcp;traddr=$ip;trsvcid=$port"
			done
		} > "$dir/etc/stafd.conf"
		cat > "$dir/dbus.conf" <<DBUS_EOF
<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <type>system</type>
  <listen>unix:path=$dir/bus.sock</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow user="*"/>
    <allow own="*"/>
    <allow send_destination="*"/>
    <allow receive_sender="*"/>
  </policy>
</busconfig>
DBUS_EOF
		systemd-run --quiet --unit "$MANY_UNIT-bus$nn" --collect \
			-p TimeoutStopSec=5 \
			/usr/bin/dbus-daemon --config-file="$dir/dbus.conf" --nofork || {
			echo "cdc_host.sh: starting the bus of copy $nn failed" >&2
			exit 1
		}
	done
	deadline=$((SECONDS + 30))
	for dir in "$root"/i[0-9][0-9]; do
		until [ -S "$dir/bus.sock" ]; do
			[ "$SECONDS" -lt "$deadline" ] || {
				echo "cdc_host.sh: no bus socket in $dir" >&2
				exit 1
			}
			sleep 0.2
		done
	done
	for dir in "$root"/i[0-9][0-9]; do
		nn=${dir##*/i}
		systemd-run --quiet --unit "$MANY_UNIT-stafd$nn" --collect \
			-p TimeoutStopSec=10 \
			-p RuntimeDirectory="$MANY_UNIT-stafd$nn" \
			-p BindPaths="$dir/etc:/etc/stas" \
			--setenv=DBUS_SYSTEM_BUS_ADDRESS="unix:path=$dir/bus.sock" \
			/usr/bin/python3 -u "$stafd_bin" -f "$dir/etc/stafd.conf" || {
			echo "cdc_host.sh: starting stafd copy $nn failed" >&2
			exit 1
		}
	done
	# Ready is each copy owning its name on its own bus: a copy that died at
	# start never does.
	deadline=$((SECONDS + 60))
	for dir in "$root"/i[0-9][0-9]; do
		until many_owns_name "$dir"; do
			[ "$SECONDS" -lt "$deadline" ] || {
				echo "cdc_host.sh: stafd copy ${dir##*/i} never took" \
					"$MANY_BUS_NAME on its bus" >&2
				exit 1
			}
			sleep 0.5
		done
	done
	for dir in "$root"/i[0-9][0-9]; do
		printf '%s %s %s\n' "${dir##*/i}" \
			"$(sed -n 's/^nqn = //p' "$dir/etc/sys.conf")" \
			"$(sed -n 's/^id = //p' "$dir/etc/sys.conf")"
	done
}

# many_dump_one reads one copy's controllers and log over its own bus. It
# leaves dump.ok beside the answer only when both the read and the parse
# worked, so many_dump can tell a copy that failed to answer from one whose
# log is empty.
many_dump_one() { # <copy dir>
	local dir=$1
	rm -f "$dir/dump.ok" "$dir/dump.out" "$dir/dump.err"
	DBUS_SYSTEM_BUS_ADDRESS="unix:path=$dir/bus.sock" timeout 30 \
		stafctl adlp -d > "$dir/adlp.txt" 2> "$dir/dump.err" || return 0
	python3 -c "$MANY_PARSE" "${dir##*/i}" < "$dir/adlp.txt" \
		> "$dir/dump.out" 2>> "$dir/dump.err" || return 0
	touch "$dir/dump.ok"
}

# many_dump reads the copies four at a time: each stafctl is a Python start,
# and the server has two CPUs and the copies' memory to share.
many_dump() { # <work>
	local root="$1/many" dir rc=0
	ls -d "$root"/i[0-9][0-9] >/dev/null 2>&1 || {
		echo "cdc_host.sh: no stafd copies under $root" >&2
		exit 1
	}
	printf '%s\n' "$root"/i[0-9][0-9] | xargs -P 4 -n 1 "$0" many_dump_one
	for dir in "$root"/i[0-9][0-9]; do
		if [ -e "$dir/dump.ok" ]; then
			cat "$dir/dump.out"
		else
			echo "cdc_host.sh: copy ${dir##*/i} did not answer:" \
				"$(head -c 300 "$dir/dump.err" 2>/dev/null)" >&2
			rc=1
		fi
	done
	return "$rc"
}

# many_ctrls lists the kernel's discovery controllers that point at the
# fleet, by the identity each connected under. A controller that goes away
# while it is read is left out.
many_ctrls() { # <cdc ip>
	local ctrl nqn addr svc hostnqn hostid state
	for ctrl in /sys/class/nvme/nvme*; do
		[ -e "$ctrl/subsysnqn" ] || continue
		nqn=$(cat "$ctrl/subsysnqn" 2>/dev/null) || continue
		[ "$nqn" = "$DISC_NQN" ] || continue
		addr=$(cat "$ctrl/address" 2>/dev/null) || continue
		case "$addr" in
		*"traddr=$1,"*) ;;
		*) continue ;;
		esac
		svc=${addr#*trsvcid=}
		svc=${svc%%,*}
		hostnqn=$(cat "$ctrl/hostnqn" 2>/dev/null) || continue
		hostid=$(cat "$ctrl/hostid" 2>/dev/null) || continue
		state=$(cat "$ctrl/state" 2>/dev/null) || continue
		echo "$hostnqn $hostid $svc $state"
	done
}

# many_stop stops the copies before their buses, so that each copy's own
# stop is clean, and only then disconnects the kernel discovery controllers
# whose host NQN is one of the copies' identities, and only those: with
# persistent connections on they outlive their copy, and a copy still
# running would connect again. Every step tolerates absence, so it is also
# the cleanup of a failed run.
many_stop() { # <work>
	local root="$1/many" units u stafds="" buses="" nqns ctrl hostnqn
	units=$(many_units)
	for u in $units; do
		case "$u" in
		"$MANY_UNIT"-stafd*) stafds="$stafds $u" ;;
		*) buses="$buses $u" ;;
		esac
	done
	# shellcheck disable=SC2086 # one unit name per word
	[ -z "$stafds" ] || systemctl stop $stafds >/dev/null 2>&1 || true
	nqns=$(sed -n 's/^nqn = //p' "$root"/i[0-9][0-9]/etc/sys.conf 2>/dev/null)
	if [ -n "$nqns" ]; then
		for ctrl in /sys/class/nvme/nvme*; do
			hostnqn=$(cat "$ctrl/hostnqn" 2>/dev/null) || continue
			if printf '%s\n' "$nqns" | grep -qxF -- "$hostnqn"; then
				nvme disconnect -d "${ctrl##*/}" >/dev/null 2>&1 || true
			fi
		done
	fi
	# shellcheck disable=SC2086 # one unit name per word
	[ -z "$buses" ] || systemctl stop $buses >/dev/null 2>&1 || true
	systemctl reset-failed "$MANY_UNIT-*" >/dev/null 2>&1 || true
	if [ -e "$root/udev.saved" ]; then
		cp -p "$root/udev.saved" "$MANY_UDEV"
	elif [ -e "$root/udev.absent" ]; then
		rm -f "$MANY_UDEV"
	fi
	rm -rf "$root"
	echo "cdc_host.sh: stafd copies stopped"
}

# many_state is the record the manyhosts case compares before and after
# itself, each line sorted within its kind: the host's own nvme-stas and the
# autoconnect mask, the case's units, runtime directories, processes,
# /etc/stas mounts and work directory, every nvme controller by what it is
# rather than by its number, and the files the copies could touch, by
# checksum.
many_state() { # <work>
	local ctrl f
	echo "stas: stafd=$(systemctl is-active stafd 2>/dev/null)" \
		"stacd=$(systemctl is-active stacd 2>/dev/null)"
	echo "autoconnect: $(systemctl is-enabled nvmf-connect@.service 2>/dev/null)" \
		"$(systemctl is-enabled nvmf-connect.target 2>/dev/null)"
	many_units | sed 's/^/unit: /'
	for ctrl in /sys/class/nvme/nvme*; do
		[ -e "$ctrl/subsysnqn" ] || continue
		echo "ctrl: $(cat "$ctrl/subsysnqn" 2>/dev/null)" \
			"$(cat "$ctrl/hostnqn" 2>/dev/null)" \
			"$(cat "$ctrl/address" 2>/dev/null)" \
			"$(cat "$ctrl/state" 2>/dev/null)"
	done | sort
	for f in /run/udev/rules.d/* /etc/stas/* /etc/nvme/*; do
		[ -e "$f" ] || continue
		echo "file: $(sha256sum "$f")"
	done
	for f in /run/"$MANY_UNIT"-*; do
		[ -e "$f" ] && echo "rundir: $f"
	done
	# shellcheck disable=SC2009 # the command lines, without the pids pgrep -a adds
	ps -eo args= | grep -E '[s]tafd|[s]tacd|[d]bus-daemon --config-file' |
		sort | sed 's/^/proc: /'
	findmnt -rn -o TARGET | grep '^/etc/stas' | sed 's/^/mount: /'
	[ -e "$1/many" ] && echo "workdir: $1/many"
	return 0
}

case "${1-}" in
wipe)
	uev_stop
	flood_stop
	writer_stop
	disconnect_test_subsystems
	disconnect_discovery "${2-}"
	echo "cdc_host.sh: wiped"
	;;
wipe_data)
	# Data connections only. Never touch the discovery controllers while
	# stafd owns them: it connects one disconnected behind its back again
	# only at its next retry, most often a minute later
	# (Controller._on_ctrl_removed in nvme-stas 2.4.1), so the host
	# silently misses that cdc's AENs until then.
	uev_stop
	flood_stop
	writer_stop
	disconnect_test_subsystems
	echo "cdc_host.sh: data connections wiped"
	;;
mask) do_mask ;;
unmask) do_unmask ;;
uev_start)
	uev_stop
	rm -f "${2-}/uevents.log"
	mkdir -p "${2-}"
	nohup udevadm monitor --kernel --property --subsystem-match=nvme \
		> "${2-}/uevents.log" 2>&1 < /dev/null &
	echo "$!" > "$HERE/uev.pid"
	sleep 1
	echo "cdc_host.sh: uevent capture started"
	;;
uev_stop)
	uev_stop
	echo "cdc_host.sh: uevent capture stopped"
	;;
stas_start)
	shift
	stas_start "$@"
	;;
stas_stop) stas_stop "${2-}" ;;
flood_start) flood_start "${2-}" "${3-}" "${4-}" "${5-}" ;;
flood_stop)
	flood_stop
	echo "cdc_host.sh: flood stopped"
	;;
flood_count) flood_count "${2-}" "${3-}" ;;
writer_start)
	writer_start "${2-}" "${3-}"
	echo "cdc_host.sh: writer started"
	;;
writer_stat) cat "$HERE/writer.stat" 2>/dev/null || true ;;
writer_stop)
	writer_stop
	echo "cdc_host.sh: writer stopped"
	;;
many_start)
	shift
	many_start "$@"
	;;
many_dump) many_dump "${2-}" ;;
many_dump_one) many_dump_one "${2-}" ;;
many_ctrls) many_ctrls "${2-}" ;;
many_stop) many_stop "${2-}" ;;
many_state) many_state "${2-}" ;;
*)
	echo "usage: cdc_host.sh wipe <ip> | wipe_data | mask | unmask |" \
		"uev_start <work> | uev_stop | stas_start <ip> <work> <p…> |" \
		"stas_stop <work> | flood_start <ip> <port> <n> <work> |" \
		"flood_stop | flood_count <work> <tcp state> |" \
		"writer_start <device> <limit> | writer_stat | writer_stop |" \
		"many_start <work> <nqn base> <n> <ip> <p…> | many_dump <work> |" \
		"many_ctrls <ip> | many_stop <work> | many_state <work>" >&2
	exit 2
	;;
esac
HOST_EOF
	chmod 0755 "$1"
}

# ship_helpers pushes the two generated helpers and creates the per-server
# tree. It is idempotent and cheap. The start-of-run cleanup and a
# cleanup-only run call it first, so that even a start-of-run cleanup on a
# machine that has never seen this suite has the tools it needs; a passing
# run's end cleanup uses the copies setup shipped.
ship_helpers() {
	[ -n "$TMPDIR_LOCAL" ] || die "ship_helpers before the temp dir exists"
	write_target_helper "$TMPDIR_LOCAL/cdc_target.sh"
	write_host_helper "$TMPDIR_LOCAL/cdc_host.sh"
	bash -n "$TMPDIR_LOCAL/cdc_target.sh" || die "cdc_target.sh is malformed"
	bash -n "$TMPDIR_LOCAL/cdc_host.sh" || die "cdc_host.sh is malformed"
	local target
	ssh_to "$S2" "mkdir -p $WORK" || die "creating $WORK on s2 failed"
	scp -q "${SSH_OPTS[@]}" "$TMPDIR_LOCAL/cdc_target.sh" \
		"$S2:$WORK/cdc_target.sh" || die "scp of cdc_target.sh failed"
	for target in "$H1" "$H2"; do
		ssh_to "$target" "mkdir -p $WORK" ||
			die "creating $WORK on ${target##*@} failed"
		scp -q "${SSH_OPTS[@]}" "$TMPDIR_LOCAL/cdc_host.sh" \
			"$target:$WORK/cdc_host.sh" ||
			die "scp of cdc_host.sh to ${target##*@} failed"
	done
}

# ---------------------------------------------------------------------------
# Cleanup (Integration test plan, Cleanup)
# ---------------------------------------------------------------------------

s1_cleanup_script() {
	cat <<EOF
set -u
pids=""
for f in $WORK/*/pid; do
	[ -f "\$f" ] || continue
	pids="\$pids \$(cat "\$f" 2>/dev/null)"
done
for p in \$pids; do kill -TERM "\$p" 2>/dev/null || true; done
for i in \$(seq 1 20); do
	alive=0
	for p in \$pids; do
		if kill -0 "\$p" 2>/dev/null; then alive=1; fi
	done
	[ "\$alive" = 0 ] && break
	sleep 0.25
done
for p in \$pids; do kill -KILL "\$p" 2>/dev/null || true; done
pkill -f '$WORK/bin/dnv-cdc' 2>/dev/null || true
pkill -f '$WORK/bin/etcd --name dnv-cdc-it' 2>/dev/null || true
sleep 0.5
rm -rf /var/tmp/dnv-panic-plant-cdc.*
echo cleaned
EOF
}

# cleanup is Integration test plan, Cleanup, in order: hosts first (their
# reconnect loops must die before their targets vanish), then the nvmet target,
# then s1. end removes $WORK everywhere and puts the hosts' autoconnect back.
cleanup() { # <end 0|1>
	local end=$1
	log "[cleanup] hosts: stop the stafd copies and stas, stop captures," \
		"disconnect everything ours"
	# A passing run's end cleanup uses the helpers setup shipped, which no
	# case removes; the start cleanup and a cleanup-only run ship them first.
	if [ "$end" = 0 ] || [ "$CLEANUP_ONLY" -eq 1 ]; then
		ship_helpers
	fi
	local hostsel
	for hostsel in h1 h2; do
		ok_or_true h "$hostsel" "$WORK/cdc_host.sh many_stop $WORK"
		ok_or_true h "$hostsel" "$WORK/cdc_host.sh stas_stop $WORK"
		ok_or_true h "$hostsel" "$WORK/cdc_host.sh wipe $IP1"
	done
	STAS_RUNNING=0

	log "[cleanup] s2: cdc_target.sh teardown"
	ok_or_true s2 "$WORK/cdc_target.sh teardown"

	log "[cleanup] s1: kill the cdc fleet and etcd"
	s1_cleanup_script | ssh "${SSH_OPTS[@]}" "$S1" "bash -s" >/dev/null ||
		true
	PID=()
	RUNNING=()

	if [ "$end" = 1 ]; then
		log "[cleanup] end of run: unmask nvme-cli's autoconnect, remove $WORK"
		for hostsel in h1 h2; do
			ok_or_true h "$hostsel" "$WORK/cdc_host.sh unmask"
		done
		ok_or_true s1 "rm -rf $WORK"
		ok_or_true s2 "rm -rf $WORK"
		for hostsel in h1 h2; do
			ok_or_true h "$hostsel" "rm -rf $WORK"
		done
	fi
	# nvme-stas stays installed and the kernel modules stay loaded
	# (Integration test plan, Cleanup).
}

# ---------------------------------------------------------------------------
# Diagnostics (Integration test plan, Cleanup)
# ---------------------------------------------------------------------------

banner() {
	log ""
	log "--- $* ---"
}

diagnostics() {
	local saved=$QUIET
	QUIET=1
	panic_dump
	log "failing stage: '$STAGE'   trace_id: $TRACE   cluster: $CID/$CID2"

	local dir
	for dir in "${CDC_DIRS[@]}"; do
		banner "s1 $dir: last 100 records, msg != \"etcd get\""
		recs "$dir" 'select(.msg != "etcd get")' | tail -n 100 >&2 || true
	done

	banner "s1: cdcctl list"
	ok_or_true ctl list >&2

	banner "s1: ss -ltn"
	ok_or_true s1 "ss -ltn | grep -E ':(1337[89]|1800[9]|1801[012])' || true" >&2

	banner "s2: nvmet configfs"
	ok_or_true s2 "find /sys/kernel/config/nvmet -maxdepth 4 | sort" >&2
	banner "s2: dmsetup"
	ok_or_true s2 "dmsetup ls --target zero; dmsetup table" >&2

	local hostsel
	for hostsel in h1 h2; do
		banner "$hostsel: nvme list-subsys"
		ok_or_true h "$hostsel" "nvme list-subsys -o json" >&2
		banner "$hostsel: nvme list"
		ok_or_true h "$hostsel" "nvme list -o json" >&2
		banner "$hostsel: uevent capture (last 120 lines)"
		ok_or_true rlog "$(host_target "$hostsel")" "$WORK/uevents.log" |
			tail -n 120 >&2 || true
		banner "$hostsel: the flood's sockets (established, close-wait)"
		ok_or_true h "$hostsel" \
			"$WORK/cdc_host.sh flood_count $WORK established" >&2
		ok_or_true h "$hostsel" \
			"$WORK/cdc_host.sh flood_count $WORK close-wait" >&2
		banner "$hostsel: journalctl -u stafd -u stacd"
		ok_or_true h "$hostsel" \
			"journalctl -u stafd -u stacd --since '$RUN_START' --no-pager |" \
			"tail -n 80" >&2
		banner "$hostsel: stafctl / stacctl"
		ok_or_true h "$hostsel" "stafctl ls 2>&1; stafctl status 2>&1" >&2
		ok_or_true h "$hostsel" "stacctl ls 2>&1; stacctl status 2>&1" >&2
		banner "$hostsel: the manyhosts case's stafd copies and their journal"
		ok_or_true h "$hostsel" "systemctl list-units --all --plain" \
			"--no-legend 'dnv-cdc-many-*'" >&2
		ok_or_true h "$hostsel" "$WORK/cdc_host.sh many_ctrls $IP1" >&2
		ok_or_true h "$hostsel" \
			"journalctl -u 'dnv-cdc-many-*' --since '$RUN_START' --no-pager |" \
			"tail -n 60" >&2
		banner "$hostsel: dmesg tail"
		ok_or_true h "$hostsel" "dmesg | tail -50" >&2
	done

	log ""
	log "pull the failing stage's records with:"
	for dir in "${CDC_DIRS[@]}"; do
		log "  ssh $S1 cat $(cpath "$dir") | jq 'select(.trace_id==\"$TRACE\")'"
	done
	QUIET=$saved
}

# ---------------------------------------------------------------------------
# Preflight (Integration test plan, Topology)
# ---------------------------------------------------------------------------

need_local() {
	command -v "$1" >/dev/null 2>&1 || die "missing: $1 on the driver"
}

# resolve_jq picks the driver's JSON parser exactly as the other suites do: a
# system jq if there is one, else the gojq drop-in built into the gitignored
# integtest/bin with the Go toolchain the driver already needs.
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

# read_constants is how this shell reads a Go value instead of copying it. It
# runs workerctl LOCALLY, on the binary preflight_driver has just built:
# `constants` opens no etcd client and reads no key, so it wants no server, no
# etcd and no --cluster, and nothing of workerctl but this one subcommand is
# used by the cdc suite. A workerctl too old to carry it exits 2 on `unknown
# subcommand`, which is one thing the die below reports; the other is the
# driver itself, since the binary it runs is cross-built GOOS=linux
# GOARCH=amd64 (see preflight_driver) and will not exec on a driver that is not
# a linux/amd64 host.
read_constants() {
	local json tmo_ms
	json=$("$WORKERCTL_BIN" constants) ||
		die "\`workerctl constants\` failed: this suite reads" \
			"common.EtcdMaxTxnOps, common.EtcdMaxRequestBytes," \
			"common.CdcMaxPendingConnCnt and" \
			"common.DefaultCdcPendingTmoMs from it and must not guess them"
	ETCD_MAX_TXN_OPS=$(constant_of "$json" EtcdMaxTxnOps)
	log "  --max-txn-ops = common.EtcdMaxTxnOps = $ETCD_MAX_TXN_OPS"
	ETCD_MAX_REQUEST_BYTES=$(constant_of "$json" EtcdMaxRequestBytes)
	log "  --max-request-bytes = common.EtcdMaxRequestBytes =" \
		"$ETCD_MAX_REQUEST_BYTES"
	CDC_PENDING_CAP=$(constant_of "$json" CdcMaxPendingConnCnt)
	tmo_ms=$(constant_of "$json" DefaultCdcPendingTmoMs)
	CDC_PENDING_TMO_S=$(((tmo_ms + 999) / 1000))
	log "  flood case: common.CdcMaxPendingConnCnt = $CDC_PENDING_CAP," \
		"common.DefaultCdcPendingTmoMs = $tmo_ms ms (${CDC_PENDING_TMO_S}s)"
}

# constant_of prints one value of `workerctl constants` and dies unless it
# is a number.
constant_of() { # <json> <Go identifier>
	local value
	value=$(jq_of "$1" ".$2")
	case "$value" in
	'' | *[!0-9]*)
		die "workerctl constants: $2 is '$value' in $1"
		;;
	esac
	printf '%s' "$value"
}

preflight_driver() {
	STAGE="preflight (driver)"
	log "=== preflight: driver"
	local tool
	for tool in go ssh scp curl tar sha256sum flock awk sed; do need_local "$tool"; done
	resolve_jq
	fetch_etcd
	log "  make build (CGO_ENABLED=0 GOOS=linux GOARCH=amd64)"
	(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 make build >&2) ||
		die "make build failed"
	[ -x "$CDC_BIN" ] || die "missing: $CDC_BIN after make build"
	log "  building integtest/bin/{cdcctl,workerctl}"
	(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
		go build -o "$CDCCTL_BIN" ./integtest/cdcctl >&2) ||
		die "building cdcctl failed"
	# workerctl is built for `constants` alone and is NOT shipped by this
	# suite. It is built with the same CGO/GOOS/GOARCH as everything else so
	# that the binary left in the shared integtest/bin is the one the worker
	# and gateway suites would have put there and do ship.
	(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
		go build -o "$WORKERCTL_BIN" ./integtest/workerctl >&2) ||
		die "building workerctl failed"
	read_constants
	log "preflight (driver) ok"
}

ports_free() { # <target> <port…>
	local target=$1
	shift
	local listening port
	listening=$(ssh_to "$target" \
		"ss -ltnH | awk '{ print \$4 }' | sed 's/.*://' | sort -u") ||
		die "listing listening ports on ${target##*@} failed"
	for port in "$@"; do
		if [ "$(printf '%s\n' "$listening" | grep -cx "$port" || true)" != 0 ]; then
			die "port $port is already listening on ${target##*@}"
		fi
	done
}

# preflight_servers runs AFTER the start-of-run cleanup: the port checks are
# only meaningful once a crashed prior run's processes are gone.
preflight_servers() {
	STAGE="preflight (servers)"
	log "=== preflight: servers"

	# 1. ssh everywhere; sudo on s2/h1/h2 and deliberately NOT on s1.
	local target
	for target in "$S1" "$S2" "$H1" "$H2"; do
		ssh_to "$target" "true" ||
			die "passwordless ssh to $target failed"
	done
	for target in "$S2" "$H1" "$H2"; do
		ssh_to "$target" "sudo -n true" ||
			die "passwordless sudo on $target failed"
	done

	# 2. s1: the six ports and a writable $WORK.
	ports_free "$S1" "${S1_PORTS[@]}"
	s1 "mkdir -p $WORK && test -w $WORK" || die "$WORK is not writable on s1"
	local free
	free=$(s1 "df -Pk /var/tmp | awk 'NR==2 { print \$4 }'")
	assert_ge "$free" 524288 "/var/tmp free space in KiB on s1"

	# 3. s2: nvmet, configfs, dm-zero and the four nvmet ports.
	s2 "modprobe nvmet && modprobe nvmet-tcp" ||
		die "modprobe nvmet/nvmet-tcp failed on s2"
	s2 "test -d /sys/kernel/config/nvmet" ||
		die "/sys/kernel/config/nvmet is missing on s2"
	s2 "modprobe dm-zero 2>/dev/null; dmsetup targets | grep -q '^zero '" ||
		die "no dm-zero target on s2"
	ports_free "$S2" "${S2_PORTS[@]}"

	# 4. h1/h2: nvme-tcp, nvme-cli, the host identity files, udevadm, and the
	#    ss the flood case counts its sockets with.
	local hostsel version unit state
	for hostsel in h1 h2; do
		h "$hostsel" "modprobe nvme-tcp" ||
			die "modprobe nvme-tcp failed on $hostsel"
		version=$(hu "$hostsel" "nvme version 2>/dev/null | head -1") ||
			die "nvme-cli is missing on $hostsel"
		log "  $hostsel nvme-cli: $version"
		hu "$hostsel" "command -v udevadm >/dev/null" ||
			die "udevadm is missing on $hostsel"
		hu "$hostsel" "command -v ss >/dev/null" ||
			die "ss is missing on $hostsel"
		h "$hostsel" "mkdir -p /etc/nvme;" \
			"test -s /etc/nvme/hostnqn || nvme gen-hostnqn > /etc/nvme/hostnqn;" \
			"test -s /etc/nvme/hostid || uuidgen > /etc/nvme/hostid" ||
			die "creating the host identity on $hostsel failed"
	done
	H1NQN=$(hu h1 "cat /etc/nvme/hostnqn")
	H2NQN=$(hu h2 "cat /etc/nvme/hostnqn")
	[ -n "$H1NQN" ] || die "h1 has an empty /etc/nvme/hostnqn"
	[ -n "$H2NQN" ] || die "h2 has an empty /etc/nvme/hostnqn"
	assert_ne "$H1NQN" "$H2NQN" "the two hosts' hostnqn"
	log "  h1 hostnqn: $H1NQN"
	log "  h2 hostnqn: $H2NQN"

	# 5. h1/h2: nvme-stas, installed if it is not there. It is the ONE step
	#    that needs outbound network, and cleanup leaves the package
	#    installed (Integration test plan, Cleanup).
	for hostsel in h1 h2; do
		if ! hu "$hostsel" "command -v stafd >/dev/null"; then
			log "  installing nvme-stas on $hostsel"
			h "$hostsel" "DEBIAN_FRONTEND=noninteractive apt-get install -y" \
				"nvme-stas" >/dev/null ||
				die "installing nvme-stas on $hostsel failed"
		fi
		version=$(hu "$hostsel" "stafd --version 2>&1 | head -1") ||
			die "stafd is not runnable on $hostsel"
		log "  $hostsel nvme-stas: $version"
		# The stafd.conf/stacd.conf keys cdc_host.sh writes are pinned for
		# the 2.x line; assert the major so a 1.x host fails here rather
		# than silently never connecting.
		case "$version" in
		*" 2."*) ;;
		*) die "$hostsel: nvme-stas $version is not the pinned 2.x line" ;;
		esac
		# "Resolvable" is systemd holding a unit stas_start can restart,
		# read positively as LoadState `loaded` (`not-found` is no unit,
		# `masked` one systemd refuses to start). `systemctl status` cannot
		# be the test: the start-of-run cleanup stops both daemons before
		# this runs, and a stopped unit's status exits non-zero (3) just as
		# a missing one's (4) does.
		for unit in stafd stacd; do
			state=$(hu "$hostsel" "systemctl show -p LoadState" \
				"--value $unit.service") ||
				die "reading the $unit unit's LoadState on $hostsel failed"
			[ "$state" = loaded ] ||
				die "$hostsel: the $unit unit is not resolvable" \
					"(LoadState '$state', want loaded)"
		done
	done
	panic_plant
	log "preflight (servers) ok"
}

# ---------------------------------------------------------------------------
# Setup (Integration test plan, Topology)
# ---------------------------------------------------------------------------

etcd_reachable() {
	s1 "$WORK/bin/cdcctl --etcd 127.0.0.1:$ETCD_CLIENT_PORT ping" >/dev/null
}

setup() {
	CASE=setup

	stage layout "create the work directory tree and ship the binaries"
	s1 "mkdir -p $WORK/bin $WORK/etcd $(printf "$WORK/%s " "${CDC_DIRS[@]}")"
	# A failed run's logs stay on s1 until this run (Integration test plan,
	# Cleanup), and every program here appends to its log: they go before
	# anything starts, so that the crash scan reads only this run's lines.
	s1 "find $WORK -name '*.log' -type f -delete" ||
		die "removing the last run's logs from $WORK on s1 failed"
	SETUP_DONE=1
	log "[s1] scp etcd etcdctl dnv-cdc cdcctl -> $WORK/bin"
	scp -q "${SSH_OPTS[@]}" \
		"$ETCD_CACHE_DIR/$ETCD_DIST/etcd" "$ETCD_CACHE_DIR/$ETCD_DIST/etcdctl" \
		"$CDC_BIN" "$CDCCTL_BIN" "$S1:$WORK/bin/" ||
		die "scp of the s1 binaries failed"
	s1 "chmod 0755 $WORK/bin/*"
	ship_helpers

	stage etcd "start etcd and wait for a cdcctl ping"
	local pid
	pid=$(s1 "nohup $WORK/bin/etcd --name dnv-cdc-it --data-dir $WORK/etcd" \
		"--listen-client-urls http://127.0.0.1:$ETCD_CLIENT_PORT" \
		"--advertise-client-urls http://127.0.0.1:$ETCD_CLIENT_PORT" \
		"--listen-peer-urls http://127.0.0.1:$ETCD_PEER_PORT" \
		"--initial-advertise-peer-urls http://127.0.0.1:$ETCD_PEER_PORT" \
		"--initial-cluster dnv-cdc-it=http://127.0.0.1:$ETCD_PEER_PORT" \
		"--initial-cluster-token dnv-cdc-it" \
		"--max-txn-ops=$ETCD_MAX_TXN_OPS" \
		"--max-request-bytes=$ETCD_MAX_REQUEST_BYTES" \
		">> $WORK/etcd/etcd.log 2>&1 < /dev/null &" \
		"echo \$! > $WORK/etcd/pid; cat $WORK/etcd/pid")
	[ -n "$pid" ] || die "starting etcd produced no pid"
	PID[etcd]=$pid
	RUNNING[etcd]=1
	CID=0x1 # any cluster: ping does not use it
	wait_until "$WAIT_SHORT" "etcd to answer a cdcctl ping" etcd_reachable

	stage target "build the nvmet topology on s2 (Integration test plan, Topology)"
	s2 "$WORK/cdc_target.sh setup $IP2" || die "cdc_target.sh setup failed"

	stage hosts "mask nvme-cli's autoconnect and mint the ghost identity"
	local hostsel out
	for hostsel in h1 h2; do
		# The verb answers `masked` only when both units read back masked;
		# otherwise it prints the two states it found, which fail here.
		out=$(h "$hostsel" "$WORK/cdc_host.sh mask") ||
			die "masking nvmf-connect on $hostsel failed"
		assert_eq "$out" masked \
			"$hostsel: masking nvmf-connect@.service and nvmf-connect.target"
	done
	GHOST_ID=$(hu h1 "uuidgen")
	[ -n "$GHOST_ID" ] || die "minting the ghost hostid failed"
	log "  ghost identity: $GHOST_NQN / $GHOST_ID"

	stage fleet "start cdc0..cdc3 and wait for one scan each"
	start_fleet
}

# ---------------------------------------------------------------------------
# Per-case reset (Integration test plan, Cases)
# ---------------------------------------------------------------------------

# truncate_logs empties the cdc logs for the next case, after the crash scan
# has read them (panic_scan).
truncate_logs() {
	panic_scan in-reset
	s1 "for d in ${CDC_DIRS[*]}; do : > $WORK/\$d/cdc.log; done"
}

# case_reset gives each case a pristine fleet, an empty {p} cdc prefix, its own
# cluster ids and two hosts with no test connections left. The order matters:
# the fleet is stopped BEFORE the wipe, so no instance ever observes a
# half-erased matrix.
case_reset() { # <case>
	CASE=$1
	CID=${CASE_CID[$1]}
	CID2=$(printf '0x1%s' "${CID#0x}")
	stage reset "fleet restart, wipe, host disconnect (cluster $CID/$CID2)"
	stop_fleet
	wipe_entries
	truncate_logs
	start_fleet
	local hostsel
	for hostsel in h1 h2; do
		if [ "$STAS_RUNNING" = 1 ]; then
			# stafd owns the discovery connections here; the fleet restart
			# above already broke and let it re-establish them, and taking
			# them down a second time behind its back would leave the host
			# without them until stafd's next retry, most often a minute
			# later (Controller._on_ctrl_removed in nvme-stas 2.4.1), and
			# the case would miss that cdc's AENs until then.
			host_wipe_data "$hostsel"
		else
			host_wipe "$hostsel"
		fi
	done
}

# ---------------------------------------------------------------------------
# Shared case helpers
# ---------------------------------------------------------------------------

# disc_ctrl_name is the kernel's name (nvmeN) for one host's discovery
# controller to one cdc instance — the handle every GENCTR re-read of case L
# goes through.
disc_ctrl_name() { # <h1|h2> <instance>
	subsys_json "$1" | "$JQ" -r \
		--arg ip "$IP1" --arg port "$(cdc_port "$2")" \
		'[.[]?.Subsystems[]? |
		  select(.NQN == "nqn.2014-08.org.nvmexpress.discovery") | .Paths[]? |
		  select(.Address | contains("traddr=" + $ip)) |
		  select(.Address | contains("trsvcid=" + $port)) | .Name] |
		 first // empty'
}

ctrl_live() { # <h1|h2> <nvmeN>
	hu "$1" "test -e /sys/class/nvme/$2/subsysnqn"
}

# read_zeros is the smoke case's data-path check (Integration test plan,
# Cases): 4 KiB off the namespace must be 4 KiB of zeros, because the nvmet
# backend is a dm-zero device. dd is invoked WITHOUT iflag=: the lab's uutils
# dd mishandles it.
read_zeros() { # <h1|h2> <ss>
	local out
	out=$(h "$1" "dd if=$(uuid_path "$2") bs=4096 count=1 2>/dev/null |" \
		"cmp -s - <(head -c 4096 /dev/zero) && echo ZEROS_OK || echo MISMATCH")
	assert_eq "$out" ZEROS_OK "$1: 4 KiB read of $2 against zeros"
	log "  ok: $1 read 4 KiB of zeros from $2"
}

# cdc_msg_count counts one record of cdc.md, Log records, across one
# instance's log, with optional jq bindings.
cdc_msg_count() { # <dir> <msg> [jq args…]
	local dir=$1 msg=$2
	shift 2
	count_recs "$dir" "select(.msg == \"$msg\")" "$@"
}

# cdc_connects_of counts one instance's `host connected` records of one host
# NQN (cdc.md, Log records).
cdc_connects_of() { # <dir> <hostnqn>
	count_recs "$1" 'select(.msg == "host connected" and .hostnqn == $h)' \
		--arg h "$2"
}

connected_hosts() { # <dir> -> the hostnqns that connected, sorted unique
	recsr "$1" 'select(.msg == "host connected") | .hostnqn' | sort -u
}

# ---------------------------------------------------------------------------
# Case S — smoke (Integration test plan, Cases)
# ---------------------------------------------------------------------------

case_smoke() {
	stage put "put ssA: cluster $CID, shard ${E_SHARD[ssa]}, H1 only, port1"
	put_entry ssa "1" "$H1NQN"
	wait_until "$WAIT_SHORT" "cdc0 to apply the put" \
		cdc_applied_ge cdc0 1

	stage discover "cdc0 serves exactly {ssA}, cdc2 (high half) no subsystem"
	assert_disc h1 0 "" "cdc0 (range $CDC_RANGE_LOW) serves ssA" ssa:1
	assert_disc h1 2 "" "cdc2 (range $CDC_RANGE_HIGH) serves no subsystem"

	stage noview "no host was active at the put, so no view changed record"
	# The discovers above created and dropped host states, but they happened
	# AFTER the put: DS7 is explicit that a host without a connection is
	# never notified, so the put itself produced no view movement.
	local views
	views=$(recsr cdc0 'select(.msg == "view changed") | .genctr')
	[ -z "$views" ] ||
		die "cdc0 logged a view change with no active host: [$views]"
	log "  ok: cdc0 has no 'view changed' record"

	stage connect "h1 connect-all through cdc0, then read the dm-zero backend"
	# The log connect-all reads opens with the record of the cdc itself
	# (cdc.md DS12), which it must not follow: exactly one more connection
	# of h1 reaches cdc0, connect-all's own discovery connection. A host
	# that followed the record would connect cdc0 a second time, and the
	# kernel state cannot show it, since connect-all drops every discovery
	# controller it made (Integration test plan, Cases).
	local before after
	before=$(cdc_connects_of cdc0 "$H1NQN")
	connect_all h1 0 >/dev/null
	wait_dev h1 ssa
	after=$(cdc_connects_of cdc0 "$H1NQN")
	assert_eq "$((after - before))" 1 \
		"cdc0 host connected records of h1 across one connect-all"
	local ids
	ids=$(subsys_trsvcids h1 ssa)
	assert_eq "$ids" "$((NVMET_PORT_BASE))" "h1: ssA path trsvcid"
	read_zeros h1 ssa

	stage records "cdc0 logged the connect and the disconnect"
	local n
	n=$(recsr cdc0 'select(.msg == "host connected") | .hostnqn' |
		grep -cx "$H1NQN" || true)
	assert_ge "$n" 1 "cdc0 host connected records for h1"
	n=$(count_recs cdc0 \
		'select(.msg == "host disconnected" and .reason == "closed")')
	assert_ge "$n" 1 "cdc0 host disconnected reason=closed records"

	stage disconnect "disconnect ssA on h1"
	host_wipe h1
	wait_dev_gone h1 ssa

	stage del "delete ssA; cdc0 serves no subsystem"
	del_entry ssa
	wait_until "$WAIT_SHORT" "cdc0 to serve a log with no subsystem" \
		disc_empty h1 0
	assert_disc h1 0 "" "cdc0 after the delete"
}

cdc_applied_ge() { # <dir> <n>
	[ "$(count_recs "$1" \
		'select(.msg == "cdc entry applied" and .op == "put")')" -ge "$2" ]
}

# cdc_deletes_at counts the deletes one instance has applied, and
# cdc_deletes_gt is the polling form against a baseline: the anchor of a
# delete that must impact no host, where no AEN arrives to wait for.
cdc_deletes_at() { # <dir>
	count_recs "$1" 'select(.msg == "cdc entry applied" and .op == "delete")'
}

cdc_deletes_gt() { # <dir> <baseline>
	[ "$(cdc_deletes_at "$1")" -gt "$2" ]
}

# disc_empty needs the instance to ANSWER with a log that holds no subsystem
# record, which is not the same thing as failing to answer: the log is the
# record of the cdc itself alone (cdc.md DS12).
disc_empty() { # <h1|h2> <instance> [ghost]
	local out
	out=$(disc_try "$@") || return 1
	[ "$(printf '%s' "$out" | "$JQ" -r --arg d "$DISC_NQN" \
		'[(.records // [])[] | select(.subnqn == $d)] | length')" = 1 ] &&
		[ "$(printf '%s' "$out" | "$JQ" -r '(.records // []) | length')" = 1 ]
}

# ---------------------------------------------------------------------------
# Case M — matrix (Integration test plan, Cases)
# ---------------------------------------------------------------------------

case_matrix() {
	stage put "put the whole entry set (ssF in cluster $CID2)"
	put_matrix
	# Each half owns exactly three of the six entries, so three put events
	# per instance is the whole matrix having landed. All FOUR instances are
	# waited for: the grid below asserts against the twins too, and a twin
	# that has not caught up yet would read as a filtering bug.
	local dir
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_SHORT" "$dir to apply its three entries" \
			cdc_applied_ge "$dir" 3
	done

	stage grid "the 4 instances x 3 identities discover grid"
	# ssA names no host, so no identity sees it in any cell, although the
	# low half holds it (DS4's empty list). H1 sees B and E in the low half
	# and D in the high half.
	assert_disc h1 0 "" "cdc0 / H1" ssb:2 sse:3
	assert_disc h1 1 "" "cdc1 / H1" ssb:2 sse:3
	assert_disc h1 2 "" "cdc2 / H1" ssd:1 ssd:2
	assert_disc h1 3 "" "cdc3 / H1" ssd:1 ssd:2
	# H2 gets a log with no subsystem record in the low half, and C, D and
	# the cross-cluster F in the high half.
	assert_disc h2 0 "" "cdc0 / H2"
	assert_disc h2 1 "" "cdc1 / H2"
	assert_disc h2 2 "" "cdc2 / H2" ssc:3 ssd:1 ssd:2 ssf:4
	assert_disc h2 3 "" "cdc3 / H2" ssc:3 ssd:1 ssd:2 ssf:4
	# The ghost is named nowhere, so it gets a log with no subsystem record
	# from every instance.
	assert_disc h1 0 ghost "cdc0 / ghost"
	assert_disc h1 1 ghost "cdc1 / ghost"
	assert_disc h1 2 ghost "cdc2 / ghost"
	assert_disc h1 3 ghost "cdc3 / ghost"

	stage self "every log of the grid opens with the record of the cdc itself"
	# cdc.md DS12: one record of the discovery NQN, first, naming the address
	# and port the host reached, for every identity alike, the ghost
	# included — the grid above compared the subsystem records only.
	local i
	for i in 0 1 2 3; do
		assert_self h1 "$i" "" "cdc$i / H1: its own record"
		assert_self h2 "$i" "" "cdc$i / H2: its own record"
		assert_self h1 "$i" ghost "cdc$i / ghost: its own record"
	done
	# And for the ghost that record is the whole log.
	for i in 0 1 2 3; do
		disc_empty h1 "$i" ghost ||
			die "cdc$i / ghost: the log is not the record of the cdc itself alone"
	done
	log "  ok: the ghost's log is the record of the cdc itself alone, at every instance"

	stage twins "the twins of a range serve the same subsystem records"
	local a b
	a=$(disc_set h1 0)
	b=$(disc_set h1 1)
	assert_eq "$a" "$b" "cdc0 and cdc1 disagree for H1"
	a=$(disc_set h2 2)
	b=$(disc_set h2 3)
	assert_eq "$a" "$b" "cdc2 and cdc3 disagree for H2"

	stage twopaths "ssD renders TWO records, one per nvmet port"
	local svcids
	svcids=$(disc_raw h2 2 | json_or_empty | "$JQ" -r \
		--arg n "$NQN_PREFIX:ssd" \
		'[.records[]? | select(.subnqn == $n) | .trsvcid] | sort | .[]')
	assert_eq "$svcids" "$(printf '%d\n%d' $((NVMET_PORT_BASE)) \
		$((NVMET_PORT_BASE + 1)))" "ssD trsvcids at cdc2"

	stage connect "both hosts connect-all against all four instances"
	local i ss
	for i in 0 1 2 3; do
		connect_all h1 "$i" >/dev/null
		connect_all h2 "$i" >/dev/null
	done
	# Await every expected node (Integration test plan, What a pass means)
	# rather than sampling once: connect-all returns before udev has
	# published the by-id links.
	for ss in ssb ssd sse; do wait_dev h1 "$ss"; done
	for ss in ssc ssd ssf; do wait_dev h2 "$ss"; done
	# The absences are checked only after the presences AND a settle, so a
	# device that was merely slow cannot read as a device that was filtered.
	# ssA names no host, so no discovery log offers it and neither host
	# connects it.
	sleep "$SETTLE"
	assert_no_dev h1 "h1 has neither of H2's, nor ssA" ssa ssc ssf
	assert_no_dev h2 "h2 has neither of H1's, nor ssA" ssa ssb sse

	stage multipath "ssD shows two live paths on h2: one subsystem, two CNs"
	svcids=$(subsys_trsvcids h2 ssd)
	assert_eq "$svcids" "$(printf '%d\n%d' $((NVMET_PORT_BASE)) \
		$((NVMET_PORT_BASE + 1)))" "h2: ssD path trsvcids"

	stage disconnect "disconnect every dnv-it subsystem on both hosts"
	host_wipe h1
	host_wipe h2
	wait_dev_gone h1 ssd
	wait_dev_gone h2 ssd
}

# ---------------------------------------------------------------------------
# Case L — lowlevel (Integration test plan, Cases), stas stopped
# ---------------------------------------------------------------------------

case_lowlevel() {
	[ "$STAS_RUNNING" = 0 ] ||
		die "case lowlevel needs the stas daemons stopped"

	stage put "put ssA (no host, port1) and ssB (H1, port2)"
	put_entry ssa "1"
	put_entry ssb "2" "$H1NQN"
	wait_until "$WAIT_SHORT" "cdc0 to apply both entries" cdc_applied_ge cdc0 2

	stage persist "open one persistent discovery connection per host to cdc0"
	h h1 "nvme discover -t tcp -a $IP1 -s $(cdc_port 0)" \
		"--persistent --keep-alive-tmo 5 -o json" >/dev/null ||
		die "h1: persistent discover failed"
	h h2 "nvme discover -t tcp -a $IP1 -s $(cdc_port 0)" \
		"--persistent --keep-alive-tmo 5 -o json" >/dev/null ||
		die "h2: persistent discover failed"
	local devx devy
	devx=$(disc_ctrl_name h1 0)
	devy=$(disc_ctrl_name h2 0)
	[ -n "$devx" ] || die "h1 has no persistent discovery controller to cdc0"
	[ -n "$devy" ] || die "h2 has no persistent discovery controller to cdc0"
	log "  h1 -> $devx, h2 -> $devy"

	local g1 g2
	g1=$(disc_dev_genctr h1 "$devx")
	g2=$(disc_dev_genctr h2 "$devy")
	# cdc0 holds ssA, which names no host, so neither baseline lists it
	# (DS4), and h2's holds no subsystem record.
	assert_dev_disc h1 "$devx" "h1 baseline" ssb:2
	assert_dev_disc h2 "$devy" "h2 baseline"
	log "  baseline genctr: h1 $g1, h2 $g2"

	stage capture "start the udev captures on both hosts"
	uevents_start h1 >/dev/null
	uevents_start h2 >/dev/null

	stage gain "put ssE (H1 only): h1 is impacted, h2 must see nothing"
	put_entry sse "3" "$H1NQN"
	wait_aen h1 "$devx" 1
	local g1b g2b
	g1b=$(disc_dev_genctr h1 "$devx")
	assert_gt "$g1b" "$g1" "h1 genctr after gaining ssE"
	assert_dev_disc h1 "$devx" "h1 after gaining ssE" ssb:2 sse:3
	# The DS6 negative: a change invisible to h2 before AND after is not an
	# AEN and not even a GENCTR move for it.
	sleep "$SETTLE"
	assert_aen_count h2 "$devy" 0 "h2 AENs after an h1-only change"
	g2b=$(disc_dev_genctr h2 "$devy")
	assert_eq "$g2b" "$g2" "h2 genctr after an h1-only change"
	assert_dev_disc h2 "$devy" "h2 unchanged"

	stage widen "widen ssB to [H1, H2]: h2 gains it, h1's BYTES do not move"
	put_entry ssb "2" "$H1NQN" "$H2NQN"
	wait_aen h2 "$devy" 1
	local g2c
	g2c=$(disc_dev_genctr h2 "$devy")
	assert_gt "$g2c" "$g2b" "h2 genctr after gaining ssB"
	assert_dev_disc h2 "$devy" "h2 after gaining ssB" ssb:2
	# DS6 is defined on RENDERED CONTENT: allowed_hosts is not log-page
	# content, so an edit that keeps h1's membership moves nothing for h1.
	# This is the only place the rule is observable.
	sleep "$SETTLE"
	assert_aen_count h1 "$devx" 1 "h1 AENs after a membership-preserving edit"
	assert_eq "$(disc_dev_genctr h1 "$devx")" "$g1b" \
		"h1 genctr after a membership-preserving edit"

	stage move "hand ssE from H1 to H2: h1 loses it, h2 gains it"
	put_entry sse "3" "$H2NQN"
	wait_aen h1 "$devx" 2
	wait_aen h2 "$devy" 2
	assert_dev_disc h1 "$devx" "h1 after losing ssE" ssb:2
	assert_dev_disc h2 "$devy" "h2 after gaining ssE" ssb:2 sse:3
	local g1d g2d
	g1d=$(disc_dev_genctr h1 "$devx")
	g2d=$(disc_dev_genctr h2 "$devy")
	assert_gt "$g1d" "$g1b" "h1 genctr after the move"
	assert_gt "$g2d" "$g2c" "h2 genctr after the move"

	stage nohost "delete ssA, which names no host: neither host is impacted"
	# The DS6 negative of DS4's empty list: ssA was in neither host's view,
	# so its delete is not an AEN, not a GENCTR move and not a `view
	# changed` record for either. No AEN comes to wait for, so cdc0's own
	# record of the delete is the anchor, and the settle after it covers
	# anything the delete would still have on its way to a host.
	local dels views
	dels=$(cdc_deletes_at cdc0)
	views=$(cdc_msg_count cdc0 "view changed")
	del_entry ssa
	wait_until "$WAIT_SHORT" "cdc0 to apply the delete of ssA" \
		cdc_deletes_gt cdc0 "$dels"
	sleep "$SETTLE"
	assert_eq "$(cdc_msg_count cdc0 "view changed")" "$views" \
		"cdc0 view changed records after deleting ssA"
	assert_aen_count h1 "$devx" 2 "h1 AENs after deleting ssA"
	assert_aen_count h2 "$devy" 2 "h2 AENs after deleting ssA"
	assert_eq "$(disc_dev_genctr h1 "$devx")" "$g1d" \
		"h1 genctr after deleting ssA"
	assert_eq "$(disc_dev_genctr h2 "$devy")" "$g2d" \
		"h2 genctr after deleting ssA"
	assert_dev_disc h1 "$devx" "h1 after deleting ssA" ssb:2
	assert_dev_disc h2 "$devy" "h2 after deleting ssA" ssb:2 sse:3

	stage delete "delete ssB, which names both hosts: both lose it"
	# A loss by delete on both hosts at once, which also proves both
	# captures were live through the negative above.
	del_entry ssb
	wait_aen h1 "$devx" 3
	wait_aen h2 "$devy" 3
	assert_dev_disc h1 "$devx" "h1 after deleting ssB"
	assert_dev_disc h2 "$devy" "h2 after deleting ssB" sse:3
	assert_gt "$(disc_dev_genctr h1 "$devx")" "$g1d" \
		"h1 genctr after deleting ssB"
	assert_gt "$(disc_dev_genctr h2 "$devy")" "$g2d" \
		"h2 genctr after deleting ssB"

	stage keepalive "3 x the 5 s KATO: both controllers stay live"
	sleep 16
	ctrl_live h1 "$devx" || die "h1: $devx died during the keep-alive window"
	ctrl_live h2 "$devy" || die "h2: $devy died during the keep-alive window"
	assert_eq "$(count_recs cdc0 \
		'select(.msg == "host disconnected" and .reason == "keep_alive")')" \
		0 "cdc0 keep-alive expiries"
	log "  ok: both persistent controllers survived 3 x KATO"

	stage teardown "stop the captures and drop both persistent controllers"
	uevents_stop h1
	uevents_stop h2
	local closed_before
	closed_before=$(count_recs cdc0 \
		'select(.msg == "host disconnected" and .reason == "closed")')
	h h1 "nvme disconnect -d $devx" >/dev/null || true
	h h2 "nvme disconnect -d $devy" >/dev/null || true
	wait_until "$WAIT_SHORT" "cdc0 to log two more closed disconnects" \
		closed_ge cdc0 $((closed_before + 2))
}

closed_ge() { # <dir> <n>
	[ "$(count_recs "$1" \
		'select(.msg == "host disconnected" and .reason == "closed")')" \
		-ge "$2" ]
}

# ---------------------------------------------------------------------------
# Case F — flood (Integration test plan, Cases), stas stopped
# ---------------------------------------------------------------------------

# flood_start opens the flood's idle connections from one host to one
# instance, and dies unless the host helper reports every one of them open.
flood_start() { # <h1|h2> <instance> <n>
	local out
	out=$(h "$1" "$WORK/cdc_host.sh flood_start $IP1 $(cdc_port "$2") $3" \
		"$WORK") || die "$1: opening $3 idle connections to cdc$2 failed"
	assert_eq "$out" "$3" "$1: idle connections the flood opened to cdc$2"
	log "  ok: $1 holds $3 idle connections to cdc$2"
}

flood_stop() { # <h1|h2>
	ok_or_true h "$1" "$WORK/cdc_host.sh flood_stop" >/dev/null
}

# flood_count is how many of one host's flood sockets are in one TCP state:
# `established` while the instance has not closed them, accepted or still in
# its accept queue, and `close-wait` once it has. A read that fails or prints
# no number dies, because 0 is an answer this case asserts.
flood_count() { # <h1|h2> <tcp state>
	local out
	out=$(h "$1" "$WORK/cdc_host.sh flood_count $WORK $2") ||
		die "$1: counting the flood's $2 sockets failed"
	case "$out" in
	'' | *[!0-9]*) die "$1: the flood's $2 count reads '$out'" ;;
	esac
	printf '%s' "$out"
}

flood_count_is() { # <h1|h2> <tcp state> <n>
	local got
	got=$(flood_count "$1" "$2") ||
		die "$1: counting the flood's $2 sockets failed"
	[ "$got" = "$3" ]
}

# listen_queue prints one instance's listening socket on s1 as "<queued>
# <backlog>". For a LISTEN socket, ss's Recv-Q is the accept queue — the
# connections the kernel has completed and the instance has not accepted —
# and its Send-Q is the backlog that queue may grow to. Both are read from the
# end of the line, which works with a State column and without one. A read
# that fails, or finds no listener, dies.
listen_queue() { # <instance>
	local out
	out=$(s1 "ss -ltnH 'sport = :$(cdc_port "$1")'" |
		awk '{ print $(NF-3), $(NF-2) }') ||
		die "reading cdc$1's listening socket on s1 failed"
	[[ "$out" =~ ^[0-9]+\ [0-9]+$ ]] ||
		die "cdc$1's listening socket reads '$out', want '<queued> <backlog>'"
	printf '%s' "$out"
}

accept_queue_is() { # <instance> <n>
	local q
	q=$(listen_queue "$1") || die "reading cdc$1's accept queue failed"
	[ "${q%% *}" = "$2" ]
}

disconnected_ge() { # <dir> <hostnqn> <n>
	local n
	n=$(count_recs "$1" \
		'select(.msg == "host disconnected" and .hostnqn == $h)' \
		--arg h "$2") || die "reading $1's cdc log failed"
	[ "$n" -ge "$3" ]
}

# case_flood is the pending cap and the pre-Connect deadline of cdc.md NP1
# and NP10 against real kernels. h2 opens twice the cap and FLOOD_EXTRA more
# idle connections to cdc0, which never send a byte, while h1 holds a
# persistent discovery connection made before them. The case judges accepting
# by kernel socket state — cdc0's accept queue on s1 and the flood's sockets
# that cdc0 has closed, in CLOSE-WAIT on h2 — never by a cdc record, since a
# pending connection logs none (NP13), and never by a timing window. It does
# not discover during the flood: such a discover waits behind the flood in
# the accept queue, and whether it fails is the host kernel's own ICResp
# timeout, not the service.
case_flood() {
	[ "$STAS_RUNNING" = 0 ] ||
		die "case flood needs the stas daemons stopped"
	local total=$((2 * CDC_PENDING_CAP + FLOOD_EXTRA))
	local queued=$((total - CDC_PENDING_CAP))

	stage put "put ssB (H1, port2) and ssX (H2, port4)"
	put_entry ssb "2" "$H1NQN"
	put_entry ssx "4" "$H2NQN"
	wait_until "$WAIT_SHORT" "cdc0 to apply both entries" cdc_applied_ge cdc0 2

	stage persist "open h1's persistent discovery connection to cdc0"
	h h1 "nvme discover -t tcp -a $IP1 -s $(cdc_port 0)" \
		"--persistent --keep-alive-tmo 5 -o json" >/dev/null ||
		die "h1: persistent discover failed"
	local devx
	devx=$(disc_ctrl_name h1 0)
	[ -n "$devx" ] || die "h1 has no persistent discovery controller to cdc0"
	log "  h1 -> $devx"
	assert_dev_disc h1 "$devx" "h1 before the flood" ssb:2
	uevents_start h1 >/dev/null

	stage flood "h2 opens $total idle connections to cdc0"
	local q
	q=$(listen_queue 0)
	[ "${q##* }" -ge "$queued" ] ||
		die "cdc0's listen backlog is ${q##* }, below the $queued" \
			"connections the flood leaves in it (net.core.somaxconn on s1)"
	flood_start h2 0 "$total"
	# Exactly total - cap: the cap's value, and the connections past it
	# waiting in the kernel rather than refused or accepted.
	wait_until "$WAIT_SHORT" "cdc0's accept queue to hold exactly $queued" \
		accept_queue_is 0 "$queued"
	assert_eq "$(flood_count h2 established)" "$total" \
		"h2: flood sockets open once cdc0 reached the cap"
	assert_eq "$(flood_count h2 close-wait)" 0 \
		"h2: flood sockets cdc0 closed before any deadline"
	log "  ok: cdc0 holds $CDC_PENDING_CAP pending connections, $queued wait" \
		"in its accept queue"

	stage served "at the cap, h1's persistent connection reads and gets its AEN"
	assert_dev_disc h1 "$devx" "h1 re-reads the log during the flood" ssb:2
	put_entry sse "3" "$H1NQN"
	wait_aen h1 "$devx" 1
	assert_dev_disc h1 "$devx" "h1 after gaining ssE during the flood" \
		ssb:2 sse:3
	# The cap was held for the whole stage only if connections still wait.
	q=$(listen_queue 0)
	[ "${q%% *}" -gt 0 ] ||
		die "cdc0's accept queue emptied before the served stage ended," \
			"so the stage did not run at the cap"

	stage deadline "the first wave ends at its deadline, the second takes the cap"
	wait_until "$((CDC_PENDING_TMO_S + WAIT_SHORT))" \
		"cdc0's accept queue down to $FLOOD_EXTRA" \
		accept_queue_is 0 "$FLOOD_EXTRA"
	wait_until "$WAIT_SHORT" "$CDC_PENDING_CAP flood sockets closed by cdc0" \
		flood_count_is h2 close-wait "$CDC_PENDING_CAP"
	# Still FLOOD_EXTRA queued: the count above is the first wave alone, the
	# second still holding the cap.
	accept_queue_is 0 "$FLOOD_EXTRA" ||
		die "cdc0's accept queue left $FLOOD_EXTRA before the second wave's" \
			"deadline"
	log "  ok: the first $CDC_PENDING_CAP ended and cdc0 accepted the next" \
		"$CDC_PENDING_CAP"

	stage drained "every flood connection ends at its deadline, h1 still live"
	wait_until "$((2 * CDC_PENDING_TMO_S + WAIT_SHORT))" \
		"all $total flood sockets closed by cdc0" \
		flood_count_is h2 close-wait "$total"
	accept_queue_is 0 0 ||
		die "cdc0's accept queue is not empty with every flood socket closed"
	ctrl_live h1 "$devx" || die "h1: $devx died during the flood"
	log "  ok: all $total ended; $devx is live"

	stage discover "a new discover from h2 is answered once the flood is gone"
	assert_disc h2 0 "" "cdc0 / H2 after the flood" ssx:4

	stage records "h1 never reconnected; no keep-alive expiry, no pdu error"
	assert_eq "$(count_recs cdc0 \
		'select(.msg == "host connected" and .hostnqn == $h)' \
		--arg h "$H1NQN")" 1 "cdc0 host connected records for h1"
	assert_eq "$(count_recs cdc0 \
		'select(.msg == "host disconnected" and .reason == "keep_alive")')" \
		0 "cdc0 keep-alive expiries"
	assert_eq "$(cdc_msg_count cdc0 "pdu error")" 0 "cdc0 pdu error records"

	stage teardown "close the flood and drop h1's persistent controller"
	flood_stop h2
	uevents_stop h1
	h h1 "nvme disconnect -d $devx" >/dev/null || true
	# Waited by h1's hostnqn, not by a count of `closed` records: the record
	# of h2's one-shot discover above may still be on its way.
	wait_until "$WAIT_SHORT" "cdc0 to log h1's disconnect" \
		disconnected_ge cdc0 "$H1NQN" 1
}

# ---------------------------------------------------------------------------
# Case N — manyhosts (Integration test plan, Cases), stas stopped
# ---------------------------------------------------------------------------

# many_copies is the number of stafd copies on both hosts together. A copy is
# numbered g: h1's are 0 to MANY_PER_HOST - 1, h2's the next MANY_PER_HOST.
many_copies() { printf '%d' $((2 * MANY_PER_HOST)); }

# many_range prints the copy numbers from <from> up to <to> - 1, every
# <step>-th one.
many_range() { # <from> <to> [step]
	local g out=""
	for ((g = $1; g < $2; g += ${3-1})); do out+="$g "; done
	printf '%s' "${out% }"
}

# many_entry names an entry the first time, which fixes its sp and ss ids
# and so its key, and sets its shard code, its nvmet ports in tr-conf order
# and the copy numbers it allows.
many_entry() { # <name> <shard> <"ports"> <"copy numbers">
	local name=$1
	if [ -z "${ME_SP[$name]-}" ]; then
		ME_NAMES+=("$name")
		ME_SP[$name]=$(printf '0x%x' $((0x100 + ${#ME_NAMES[@]})))
		ME_SS[$name]=$(printf '0x%x' "${#ME_NAMES[@]}")
	fi
	ME_SHARD[$name]=$2
	ME_TRS[$name]=$3
	ME_ALLOW[$name]=$4
}

# many_put_line and many_del_line render one line of a `cdcctl batch`.
many_put_line() { # <name>
	local name=$1 line p g
	line="put --shard ${ME_SHARD[$name]} --sp ${ME_SP[$name]}"
	line+=" --ss ${ME_SS[$name]} --nqn $NQN_PREFIX:many-$name"
	for p in ${ME_TRS[$name]}; do line+=" --tr $(tr_arg "$p")"; done
	for g in ${ME_ALLOW[$name]}; do line+=" --allowed ${MANY_NQN[$g]}"; done
	printf '%s\n' "$line"
}

many_del_line() { # <name>
	printf 'del --shard %s --sp %s --ss %s\n' \
		"${ME_SHARD[$1]}" "${ME_SP[$1]}" "${ME_SS[$1]}"
}

# many_batch applies one batch file as one transaction (Integration test
# plan, The driver, `cdcctl`) and checks what it says it wrote. The driver's
# etcd records, one per key, go to a log on s1 rather than into this
# transcript.
many_batch() { # <file> <puts> <deletes>
	local out
	out=$(s1 "$WORK/bin/cdcctl --etcd 127.0.0.1:$ETCD_CLIENT_PORT" \
		"--cluster $CID --trace-id $TRACE batch" \
		"2>> $WORK/cdcctl-batch.log" < "$1") ||
		die "cdcctl batch failed; its records are in" \
			"$WORK/cdcctl-batch.log on s1"
	assert_eq "$(jq_of "$out" .put)" "$2" "entries the batch put"
	assert_eq "$(jq_of "$out" .deleted)" "$3" "entries the batch deleted"
	log "  ok: one transaction put $2 and deleted $3 entries"
}

# many_want_dump prints what many_dump must print on one host with the
# entries of ME_LIVE in etcd: each copy's four discovery controllers,
# connected, and on each controller the record of the cdc itself, naming that
# instance's address and port (DS12), and one record per transport (DS3) of
# every live entry in that instance's range (DS2) that names the copy (DS4).
many_want_dump() { # <1|2>
	local v=$1 k g nn c port name p digit
	local -a range=()
	for c in 0 1 2 3; do range[c]=",$(cdc_range "$c"),"; done
	for ((k = 0; k < MANY_PER_HOST; k++)); do
		g=$(((v - 1) * MANY_PER_HOST + k))
		nn=$(printf '%02d' "$k")
		for c in 0 1 2 3; do
			port=$(cdc_port "$c")
			echo "dc $nn $IP1 $port True"
			echo "rec $nn $port $DISC_NQN $IP1 $port"
			for name in "${!ME_LIVE[@]}"; do
				[[ " ${ME_ALLOW[$name]} " == *" $g "* ]] || continue
				digit=${ME_SHARD[$name]:0:1}
				[[ "${range[c]}" == *",$digit,"* ]] || continue
				for p in ${ME_TRS[$name]}; do
					echo "rec $nn $port $NQN_PREFIX:many-$name $IP2" \
						"$((NVMET_PORT_BASE + p - 1))"
				done
			done
		done
	done | LC_ALL=C sort
}

# many_want_ctrls prints what many_ctrls must print on one host: four live
# discovery controllers per copy, one to each instance, each under the
# copy's own host NQN and host id.
many_want_ctrls() { # <1|2>
	local v=$1 k g c
	for ((k = 0; k < MANY_PER_HOST; k++)); do
		g=$(((v - 1) * MANY_PER_HOST + k))
		for c in 0 1 2 3; do
			echo "${MANY_NQN[$g]} ${MANY_ID[$g]} $(cdc_port "$c") live"
		done
	done | LC_ALL=C sort
}

# many_read runs one read of the host helper on one host and sorts its
# answer into a file, the helper's complaints beside it. Its status is the
# read's: a host whose copies did not all answer is a failed read, never a
# log with no subsystem record.
many_read() { # <h1|h2> <helper verb and arguments> <out file>
	h "$1" "$WORK/cdc_host.sh $2" 2> "$3.err" | LC_ALL=C sort > "$3"
}

# many_poll reads both hosts at once and answers whether both match.
many_poll() { # <helper verb and arguments> <want h1> <want h2>
	local rc1=0 rc2=0 p1 p2
	many_read h1 "$1" "$TMPDIR_LOCAL/many.got.h1" &
	p1=$!
	many_read h2 "$1" "$TMPDIR_LOCAL/many.got.h2" &
	p2=$!
	wait "$p1" || rc1=$?
	wait "$p2" || rc2=$?
	[ "$rc1" = 0 ] && [ "$rc2" = 0 ] || return 1
	cmp -s "$2" "$TMPDIR_LOCAL/many.got.h1" &&
		cmp -s "$3" "$TMPDIR_LOCAL/many.got.h2"
}

# wait_many is wait_until for many_poll, which on a timeout shows how the
# last answers differ from the wanted ones.
wait_many() { # <helper verb and arguments> <label> <want h1> <want h2>
	local deadline=$((SECONDS + WAIT_MANY)) saved=$QUIET hostsel want
	QUIET=1
	until many_poll "$1" "$3" "$4"; do
		if [ "$SECONDS" -ge "$deadline" ]; then
			QUIET=$saved
			for hostsel in h1 h2; do
				want=$3
				[ "$hostsel" = h1 ] || want=$4
				log "  $hostsel: wanted vs got, the first 40 lines of the diff:"
				diff "$want" "$TMPDIR_LOCAL/many.got.$hostsel" |
					head -n 40 >&2 || true
				head -n 10 "$TMPDIR_LOCAL/many.got.$hostsel.err" >&2 || true
			done
			die "timed out after ${WAIT_MANY}s waiting for: $2"
		fi
		sleep 1
	done
	QUIET=$saved
	log "  ok: $2"
}

# wait_many_logs waits until every copy's log on both hosts is what ME_LIVE
# makes it.
wait_many_logs() { # <label>
	many_want_dump 1 > "$TMPDIR_LOCAL/many.want.h1"
	many_want_dump 2 > "$TMPDIR_LOCAL/many.want.h2"
	wait_many "many_dump $WORK" "$1" \
		"$TMPDIR_LOCAL/many.want.h1" "$TMPDIR_LOCAL/many.want.h2"
}

# many_take_ids reads many_start's answer for one host: each copy's number,
# the host NQN it was told to use, and the host id it was given.
many_take_ids() { # <1|2> <many_start's answer>
	local v=$1 nn nqn id k=0 g
	while read -r nn nqn id; do
		assert_eq "$nn" "$(printf '%02d' "$k")" \
			"h$v: copy number in many_start's answer"
		g=$(((v - 1) * MANY_PER_HOST + k))
		assert_eq "$nqn" "${MANY_NQN[$g]}" "h$v: copy $nn's host NQN"
		[[ "$id" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] ||
			die "h$v: copy $nn's host id '$id' is not a uuid"
		MANY_ID[g]=$id
		k=$((k + 1))
	done < "$2"
	assert_eq "$k" "$MANY_PER_HOST" "h$v: copies many_start answered for"
}

# many_cdc_saw_exactly answers whether one instance's `host connected`
# records name exactly the case's copies. One name more is a copy that
# connected under its host's own identity.
many_cdc_saw_exactly() { # <dir>
	local got
	got=$(connected_hosts "$1") || return 1
	[ "$got" = "$(printf '%s\n' "${MANY_NQN[@]}" | sort -u)" ]
}

# case_manyhosts runs many real nvme-stas hosts against the fleet: on each
# host, MANY_PER_HOST stafd copies, each its own host with its own host NQN,
# host id, bus and runtime directory, all listing the four instances. Every
# change of the entries is one `cdcctl batch`, one transaction, and after
# each one every copy's own log, read over its own bus, must be the records
# of the entries in its instance's range that name it. Only stafd runs: the
# entries need no subsystem behind them, and the stas case covers stacd.
# The case leaves both hosts as it found them, which it proves by a state
# record taken before and after.
case_manyhosts() {
	[ "$STAS_RUNNING" = 0 ] ||
		die "case manyhosts needs the stas daemons stopped"
	local copies hostsel avail need g v k j name lo hi ports_j batch dir
	local ports p1 p2 rc1=0 rc2=0 left=0
	copies=$(many_copies)
	batch="$TMPDIR_LOCAL/many.batch"
	MANY_NQN=()
	MANY_ID=()
	ME_SHARD=() ME_SP=() ME_SS=() ME_TRS=() ME_ALLOW=() ME_LIVE=()
	ME_NAMES=()

	stage room "both hosts have the memory for $MANY_PER_HOST copies each"
	need=$((MANY_PER_HOST * MANY_COPY_MIB + MANY_SPARE_MIB))
	for hostsel in h1 h2; do
		avail=$(hu "$hostsel" \
			"awk '/^MemAvailable:/ { print int(\$2 / 1024) }' /proc/meminfo") ||
			die "$hostsel: reading MemAvailable failed"
		assert_ge "$avail" "$need" "$hostsel: MemAvailable in MiB"
	done

	stage before "record each host's state before the case"
	for hostsel in h1 h2; do
		h "$hostsel" "$WORK/cdc_host.sh many_state $WORK" \
			> "$TMPDIR_LOCAL/many.before.$hostsel" ||
			die "$hostsel: recording the state failed"
	done

	stage base "one batch puts the two entries every copy sees, one per range"
	for ((g = 0; g < copies; g++)); do
		v=$((g / MANY_PER_HOST + 1))
		k=$((g % MANY_PER_HOST))
		MANY_NQN[g]=$(printf '%s:many-h%d-%02d' "$NQN_PREFIX" "$v" "$k")
	done
	many_entry base-lo 7f "1" "$(many_range 0 "$copies")"
	many_entry base-hi 80 "2" "$(many_range 0 "$copies")"
	: > "$batch"
	for name in base-lo base-hi; do
		many_put_line "$name" >> "$batch"
		ME_LIVE[$name]=1
	done
	many_batch "$batch" 2 0
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_SHORT" "$dir to apply the entry of its range" \
			cdc_applied_ge "$dir" 1
	done

	stage start "start $MANY_PER_HOST stafd copies on each host"
	ports="$(cdc_port 0) $(cdc_port 1) $(cdc_port 2) $(cdc_port 3)"
	h h1 "$WORK/cdc_host.sh many_start $WORK $NQN_PREFIX:many-h1" \
		"$MANY_PER_HOST $IP1 $ports" > "$TMPDIR_LOCAL/many.start.h1" &
	p1=$!
	h h2 "$WORK/cdc_host.sh many_start $WORK $NQN_PREFIX:many-h2" \
		"$MANY_PER_HOST $IP1 $ports" > "$TMPDIR_LOCAL/many.start.h2" &
	p2=$!
	wait "$p1" || rc1=$?
	wait "$p2" || rc2=$?
	[ "$rc1" = 0 ] || die "h1: starting the stafd copies failed (rc $rc1)"
	[ "$rc2" = 0 ] || die "h2: starting the stafd copies failed (rc $rc2)"
	many_take_ids 1 "$TMPDIR_LOCAL/many.start.h1"
	many_take_ids 2 "$TMPDIR_LOCAL/many.start.h2"
	assert_eq "$(printf '%s\n' "${MANY_ID[@]}" | sort -u | wc -l | tr -d ' ')" \
		"$copies" "distinct host ids of the copies"
	log "  ok: $copies copies own their bus names, each under its own identity"

	stage converge "four live discovery connections per copy, then the base log"
	many_want_ctrls 1 > "$TMPDIR_LOCAL/many.ctrls.h1"
	many_want_ctrls 2 > "$TMPDIR_LOCAL/many.ctrls.h2"
	wait_many "many_ctrls $IP1" \
		"every copy's four discovery controllers live under its own identity" \
		"$TMPDIR_LOCAL/many.ctrls.h1" "$TMPDIR_LOCAL/many.ctrls.h2"
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_MANY" "$dir: connections from exactly the $copies copies" \
			many_cdc_saw_exactly "$dir"
	done
	log "  ok: every instance saw exactly the $copies copies"
	wait_many_logs "every copy reads the two base entries"

	stage add "one batch adds each copy's own entries and one entry per host"
	# Per copy, MANY_OWN entries in each range, the first of each on two
	# nvmet ports, so that it renders two records (DS3); one entry for every
	# copy of h1 in the high range and one for every copy of h2 in the low
	# range. Shard codes 7f and 80 stay the base entries' own.
	: > "$batch"
	for ((g = 0; g < copies; g++)); do
		for ((j = 0; j < MANY_OWN; j++)); do
			ports_j="$((1 + (g + j) % 4))"
			[ "$j" != 0 ] || ports_j="1 2"
			lo=$(printf '%02x' $(((g * MANY_OWN + j) % 0x7f)))
			hi=$(printf '%02x' $((0x81 + (g * MANY_OWN + j) % 0x7f)))
			name=$(printf 'own-%02d-lo-%d' "$g" "$j")
			many_entry "$name" "$lo" "$ports_j" "$g"
			many_put_line "$name" >> "$batch"
			ME_LIVE[$name]=1
			name=$(printf 'own-%02d-hi-%d' "$g" "$j")
			many_entry "$name" "$hi" "$ports_j" "$g"
			many_put_line "$name" >> "$batch"
			ME_LIVE[$name]=1
		done
	done
	many_entry h1-hi c0 "3" "$(many_range 0 "$MANY_PER_HOST")"
	many_entry h2-lo 40 "4" "$(many_range "$MANY_PER_HOST" "$copies")"
	for name in h1-hi h2-lo; do
		many_put_line "$name" >> "$batch"
		ME_LIVE[$name]=1
	done
	many_batch "$batch" $((copies * MANY_OWN * 2 + 2)) 0
	wait_many_logs "every copy reads its own entries and its host's"

	stage remove "one batch removes, moves and narrows entries"
	# Every copy loses its last high entry and hands its second low entry to
	# the next copy, the last of h1's to h2's first and the last of h2's to
	# h1's first; h1's entry narrows to every other copy of h1; the low base
	# entry goes. Every copy's view moves in both ranges.
	: > "$batch"
	for ((g = 0; g < copies; g++)); do
		name=$(printf 'own-%02d-hi-%d' "$g" $((MANY_OWN - 1)))
		many_del_line "$name" >> "$batch"
		unset "ME_LIVE[$name]"
		name=$(printf 'own-%02d-lo-1' "$g")
		ME_ALLOW[$name]=$(((g + 1) % copies))
		many_put_line "$name" >> "$batch"
	done
	ME_ALLOW[h1-hi]=$(many_range 0 "$MANY_PER_HOST" 2)
	many_put_line h1-hi >> "$batch"
	many_del_line base-lo >> "$batch"
	unset "ME_LIVE[base-lo]"
	many_batch "$batch" $((copies + 1)) $((copies + 1))
	wait_many_logs "every copy reads its log after the removals and moves"

	stage empty "one batch deletes every entry left: no copy's log holds a subsystem"
	: > "$batch"
	for name in "${ME_NAMES[@]}"; do
		[ "${ME_LIVE[$name]-}" = 1 ] || continue
		many_del_line "$name" >> "$batch"
		unset "ME_LIVE[$name]"
		left=$((left + 1))
	done
	many_batch "$batch" 0 "$left"
	wait_many_logs "every copy reads the cdcs' records of themselves alone"

	stage persist "the copies' discovery connections lasted the whole case"
	# No instance ever saw a copy disconnect, so every log change above
	# reached its copies as an AEN on a persistent connection (DS6, NP11),
	# not by a reconnect that read the log afresh.
	wait_many "many_ctrls $IP1" \
		"every copy's four discovery controllers are still live" \
		"$TMPDIR_LOCAL/many.ctrls.h1" "$TMPDIR_LOCAL/many.ctrls.h2"
	for dir in "${CDC_DIRS[@]}"; do
		assert_eq "$(cdc_msg_count "$dir" "host disconnected")" 0 \
			"$dir: host disconnected records while the copies ran"
	done
	log "  ok: no instance logged a disconnect"

	stage stop "stop every copy: none of their discovery controllers is left"
	for hostsel in h1 h2; do
		h "$hostsel" "$WORK/cdc_host.sh many_stop $WORK" >/dev/null ||
			die "$hostsel: stopping the stafd copies failed"
	done
	for hostsel in h1 h2; do
		many_read "$hostsel" "many_ctrls $IP1" \
			"$TMPDIR_LOCAL/many.got.$hostsel" ||
			die "$hostsel: listing the discovery controllers failed"
		[ ! -s "$TMPDIR_LOCAL/many.got.$hostsel" ] ||
			die "$hostsel: discovery controllers left after the stop:" \
				"$(head -n 5 "$TMPDIR_LOCAL/many.got.$hostsel")"
	done
	log "  ok: no discovery controller to the fleet is left on either host"

	stage after "each host is as the case found it"
	for hostsel in h1 h2; do
		h "$hostsel" "$WORK/cdc_host.sh many_state $WORK" \
			> "$TMPDIR_LOCAL/many.after.$hostsel" ||
			die "$hostsel: recording the state failed"
		if ! cmp -s "$TMPDIR_LOCAL/many.before.$hostsel" \
			"$TMPDIR_LOCAL/many.after.$hostsel"; then
			die "$hostsel: the state differs from the one before the case:
$(diff "$TMPDIR_LOCAL/many.before.$hostsel" \
				"$TMPDIR_LOCAL/many.after.$hostsel" | head -n 40)"
		fi
		log "  ok: $hostsel's state record is the one before the case"
	done
}

# ---------------------------------------------------------------------------
# Case T — stas (Integration test plan, Cases)
# ---------------------------------------------------------------------------

case_stas() {
	stage put "put ssA (no host), ssB, ssC, ssD, ssE and the cross-cluster ssF"
	put_matrix
	wait_until "$WAIT_SHORT" "cdc0 to apply its three entries" \
		cdc_applied_ge cdc0 3

	stage start "start stafd and stacd on both hosts"
	stas_start_both

	stage converge "each host holds four persistent discovery connections"
	wait_stas_converged h1
	wait_stas_converged h2
	# Exactly four, after a settle: each log opens with the record of the
	# cdc itself (cdc.md DS12), and a stacd that connected it would hold a
	# fifth live discovery controller to the fleet. A stafd that followed it
	# would add none, so the count cannot show that: stafd keeps its
	# controllers as a set keyed by transport, address, port, NQN and host
	# fields, and the record's key is that of the controller it is
	# configured with.
	sleep "$SETTLE"
	local hostsel
	for hostsel in h1 h2; do
		assert_eq "$(disc_ctrl_count "$hostsel")" 4 \
			"$hostsel: live discovery controllers to the fleet"
	done
	local dir
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_STAS" "$dir: both hostnqns connected" \
			both_hosts_connected "$dir"
	done
	log "  ok: all four instances saw both hosts"

	stage autoconnect "the data connections appear with no nvme command at all"
	local ss
	for ss in ssb ssd sse; do wait_dev h1 "$ss"; done
	for ss in ssc ssd ssf; do wait_dev h2 "$ss"; done
	# The absences after a settle, as in the matrix case: ssA names no host,
	# so it is in no discovery log stacd reads and neither host connects it.
	sleep "$SETTLE"
	assert_no_dev h1 "h1 got nothing of H2's, nor ssA" ssa ssc ssf
	assert_no_dev h2 "h2 got nothing of H1's, nor ssA" ssa ssb sse
	local svcids
	svcids=$(subsys_trsvcids h1 ssd)
	assert_eq "$svcids" "$(printf '%d\n%d' $((NVMET_PORT_BASE)) \
		$((NVMET_PORT_BASE + 1)))" "h1: ssD path trsvcids"
	svcids=$(subsys_trsvcids h2 ssd)
	assert_eq "$svcids" "$(printf '%d\n%d' $((NVMET_PORT_BASE)) \
		$((NVMET_PORT_BASE + 1)))" "h2: ssD path trsvcids"

	stage gain "put ssX (H2 only): h2 auto-connects it, h1 stays put"
	put_entry ssx "4" "$H2NQN"
	wait_dev h2 ssx
	sleep "$SETTLE"
	assert_no_dev h1 "h1 after ssX appeared for H2" ssx

	stage repoint "move ssE from nvmet port3 to port4 the ReplaceCntlr way"
	# New path first, old path last: the graceful order an unlink under a
	# live connection would otherwise punish with a DNR-refused controller.
	s2 "$WORK/cdc_target.sh link sse 4" >/dev/null ||
		die "linking sse to port 4 failed"
	put_entry sse "4" "$H1NQN"
	# The predicate checks the device on every poll, so a node that vanishes
	# for even one second during the move never satisfies it: "the uuid-5
	# device survives throughout" is measured, not assumed.
	wait_until "$WAIT_STAS" "h1: ssE re-pointed to $((NVMET_PORT_BASE + 3))" \
		ss_repointed h1 sse "$((NVMET_PORT_BASE + 3))"
	log "  ok: h1's ssE moved to $((NVMET_PORT_BASE + 3)) and the device survived"
	s2 "$WORK/cdc_target.sh unlink sse 3" >/dev/null ||
		die "unlinking sse from port 3 failed"

	stage autodisconnect "delete ssB: h1's connection to it goes away"
	del_entry ssb
	wait_dev_gone h1 ssb

	stage wipe "wipe the prefix: both hosts converge to zero dnv-it subsystems"
	wipe_entries
	wait_until "$WAIT_STAS" "h1 to hold no dnv-it subsystem" \
		no_test_subsystems h1
	wait_until "$WAIT_STAS" "h2 to hold no dnv-it subsystem" \
		no_test_subsystems h2

	stage restore "put s2 back into the setup shape (Integration test plan, Cases)"
	s2 "$WORK/cdc_target.sh link sse 3" >/dev/null ||
		die "restoring the sse port-3 link failed"
	s2 "$WORK/cdc_target.sh unlink sse 4" >/dev/null ||
		die "removing the sse port-4 link failed"
}

both_hosts_connected() { # <dir>
	local got
	got=$(connected_hosts "$1")
	printf '%s\n' "$got" | grep -qx "$H1NQN" || return 1
	printf '%s\n' "$got" | grep -qx "$H2NQN" || return 1
	return 0
}

ss_paths_are() { # <h1|h2> <ss> <trsvcid…>
	local hostsel=$1 ss=$2
	shift 2
	local want got
	want=$(printf '%s\n' "$@" | sort)
	got=$(subsys_trsvcids "$hostsel" "$ss")
	[ "$got" = "$want" ]
}

# ss_repointed is ss_paths_are plus the survival half: the device node must be
# there on EVERY poll, so a subsystem that was disconnected and reconnected
# rather than re-pointed is caught.
ss_repointed() { # <h1|h2> <ss> <trsvcid…>
	local hostsel=$1 ss=$2
	have_dev "$hostsel" "$ss" ||
		die "$hostsel lost the $ss device during the re-point"
	ss_paths_are "$@"
}

# ---------------------------------------------------------------------------
# Case O — outage (Integration test plan, Cases)
# ---------------------------------------------------------------------------

# outage_writer_start starts h1's write loop on one subsystem's device
# (cdc_host.sh writer_start); outage_writer_stop stops it.
outage_writer_start() { # <ss> <limit secs>
	h h1 "$WORK/cdc_host.sh writer_start $(uuid_path "$1") $2" >/dev/null ||
		die "h1: starting the write loop failed"
}

outage_writer_stop() {
	h h1 "$WORK/cdc_host.sh writer_stop" >/dev/null ||
		die "h1: stopping the write loop failed"
}

# outage_writer_stat prints the loop's "<writes that worked> <failed>", and
# dies when the counts cannot be read, so that a failed read is never taken
# for failed writes.
outage_writer_stat() {
	local out ok fail
	out=$(QUIET=1 h h1 "$WORK/cdc_host.sh writer_stat") ||
		die "h1: reading the write loop's counts failed"
	read -r ok fail <<<"$out"
	case "$ok$fail" in
	'' | *[!0-9]*) die "h1: the write loop's counts read '$out'" ;;
	esac
	printf '%s %s\n' "$ok" "$fail"
}

# writes_grow answers whether h1's loop has written more than <n> times; a
# count not there yet, before the loop's first write, is no answer.
writes_grow() { # <n>
	local out ok fail
	out=$(QUIET=1 h h1 "$WORK/cdc_host.sh writer_stat") || return 1
	read -r ok fail <<<"$out"
	case "$ok" in '' | *[!0-9]*) return 1 ;; esac
	[ "$ok" -gt "$1" ]
}

# case_outage: every cdc down for OUTAGE_SECS under a host's writes, by
# default past the kernel's default 600 seconds after which a host gives up
# its lost discovery connections, which the case then checks the kernel
# did. nvme-stas must keep the data connection the whole time, and the
# host's writes must go on without one failure; once the fleet is back, the
# hosts reconnect, at stafd's next retry when the kernel gave them up and at
# the kernel's own retry when it did not, and the data connection still
# stands. The case uses
# ssX on port4 for H1, a path no earlier case gave h1, so that stacd holds
# no record of it from an earlier case.
case_outage() {
	if [ "$STAS_RUNNING" != 1 ]; then
		stage start "start stafd and stacd on both hosts"
		stas_start_both
	fi

	stage put "put ssX (H1, port4): h1 connects it through nvme-stas"
	wait_until "$WAIT_STAS" "h1 to hold no dnv-it subsystem" no_test_subsystems h1
	put_entry ssx "4" "$H1NQN"
	wait_stas_converged h1
	wait_dev h1 ssx

	stage writer "h1 writes 4 KiB with fsync to ssX every second"
	outage_writer_start ssx $((OUTAGE_SECS + 600))
	wait_until "$WAIT_SHORT" "h1's write loop to write" writes_grow 0
	local ok fail
	read -r ok fail <<<"$(outage_writer_stat)"
	assert_eq "$fail" 0 "h1's failed writes to ssX before the outage"

	stage fleet "SIGKILL every cdc and keep the fleet down for ${OUTAGE_SECS}s"
	declare -A conn_base=() scan_base=()
	local dir i end probe at states hostsel last=0 gaveup=0
	for dir in "${CDC_DIRS[@]}"; do
		conn_base[$dir]=$(connects_at "$dir")
		scan_base[$dir]=$(scans_at "$dir")
	done
	for dir in "${CDC_DIRS[@]}"; do
		ok_or_true sig_cdc "$dir" KILL
		unset "RUNNING[$dir]"
	done
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_SHORT" "$dir to exit" cdc_gone "$dir"
	done
	end=$((SECONDS + OUTAGE_SECS))
	while [ "$SECONDS" -lt "$end" ]; do
		probe=$((SECONDS + OUTAGE_PROBE))
		[ "$probe" -le "$end" ] || probe=$end
		wait_until "$((OUTAGE_PROBE + WAIT_SHORT))" "the next probe" \
			seconds_past "$probe"
		at=$((OUTAGE_SECS - end + SECONDS))
		have_dev h1 ssx ||
			die "h1 lost its ssX data connection ${at}s into the outage"
		read -r ok fail <<<"$(outage_writer_stat)"
		states=$(disc_ctrl_states h1) || die "h1: listing its discovery controllers failed"
		log "  +${at}s: writes $ok, failed $fail;" \
			"h1's discovery controllers: $(printf '%s' "$states" | tr '\n' ' ')"
		[ "$fail" = 0 ] ||
			die "h1's writes to ssX failed during the outage: $ok worked, $fail failed"
		[ "$ok" -gt "$last" ] ||
			die "h1's writes to ssX stopped during the outage at $ok"
		last=$ok
		if [ "$at" -ge "$OUTAGE_GIVEUP" ]; then
			# The kernel gave every discovery controller up, and stafd's
			# refused retries make none.
			for hostsel in h1 h2; do
				states=$(disc_ctrl_states "$hostsel") ||
					die "$hostsel: listing its discovery controllers failed"
				[ -z "$states" ] ||
					die "$hostsel still holds discovery controllers to the fleet" \
						"${at}s into the outage: $(printf '%s' "$states" | tr '\n' ' ')"
			done
			gaveup=1
		fi
	done
	if [ "$OUTAGE_SECS" -ge "$OUTAGE_GIVEUP" ]; then
		[ "$gaveup" = 1 ] || die "no probe came ${OUTAGE_GIVEUP}s or more into the outage"
		log "  ok: h1 kept ssX and wrote $last times through ${OUTAGE_SECS}s of no cdc," \
			"after the kernel gave up its discovery controllers"
	else
		log "  ok: h1 kept ssX and wrote $last times through ${OUTAGE_SECS}s of no cdc;" \
			"the outage was shorter than ${OUTAGE_GIVEUP}s, so the kernel's give-up" \
			"of the discovery controllers was not checked"
	fi

	stage restart "relaunch the fleet: the hosts reconnect, and ssX still stands"
	for i in 0 1 2 3; do start_cdc "$i"; done
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_SHORT" "$dir: cdc scan complete" \
			scanned_since "$dir" "${scan_base[$dir]}"
	done
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$OUTAGE_RECONNECT" "$dir: both hosts reconnected after the outage" \
			both_hosts_connected_since "$dir" "${conn_base[$dir]}"
	done
	wait_until "$OUTAGE_RECONNECT" "h1: four discovery connections to the fleet" \
		disc_ctrls_ge h1 4
	sleep "$SETTLE"
	assert_dev h1 "h1 keeps ssX once the fleet is back" ssx
	outage_writer_stop
	read -r ok fail <<<"$(outage_writer_stat)"
	assert_eq "$fail" 0 "h1's failed writes to ssX over the whole case"
	log "  ok: h1 wrote $ok times in all, none failed"
}

# ---------------------------------------------------------------------------
# Case H — ha (Integration test plan, Cases)
# ---------------------------------------------------------------------------

connected_hosts_since() { # <dir> <baseline record count>
	recsr "$1" 'select(.msg == "host connected") | .hostnqn' |
		tail -n +$(($2 + 1)) | sort -u
}

both_hosts_connected_since() { # <dir> <baseline>
	local got
	got=$(connected_hosts_since "$1" "$2")
	printf '%s\n' "$got" | grep -qx "$H1NQN" || return 1
	printf '%s\n' "$got" | grep -qx "$H2NQN" || return 1
	return 0
}

connects_at() { # <dir>
	count_recs "$1" 'select(.msg == "host connected")'
}

disc_ctrls_are() { # <h1|h2> <n>
	[ "$(disc_ctrl_count "$1")" = "$2" ]
}

# data_undisturbed is "undisturbed throughout" (Integration test plan, What a
# pass means), the ss_repointed pattern applied to the full-fleet restart: it
# probes case H's four data device nodes (h1 ssA ssB, h2 ssA ssC), dies on the
# first one missing, then answers as the wrapped predicate. Every wait of the
# fleet stage polls through it, so a data connection that is gone at any poll
# fails the case — two point samples would pass one that dropped and came back
# between them.
data_undisturbed() { # <cmd…>
	local pair
	for pair in h1:ssa h1:ssb h2:ssa h2:ssc; do
		have_dev "${pair%%:*}" "${pair#*:}" ||
			die "${pair%%:*} lost its ${pair#*:} data connection during" \
				"the full-fleet restart"
	done
	"$@"
}

# seconds_past turns a fixed hold into a wait_until predicate.
seconds_past() { # <deadline in SECONDS>
	[ "$SECONDS" -ge "$1" ]
}

case_ha() {
	if [ "$STAS_RUNNING" != 1 ]; then
		stage start "start stafd and stacd on both hosts"
		stas_start_both
	fi

	stage put "put ssA (H1 and H2, port1) and ssC (H2, port3)"
	put_entry ssa "1" "$H1NQN" "$H2NQN"
	put_entry ssc "3" "$H2NQN"
	wait_stas_converged h1
	wait_stas_converged h2
	wait_dev h1 ssa
	wait_dev h2 ssa
	wait_dev h2 ssc
	assert_no_dev h1 "h1 was never allowed ssC" ssc

	stage kill "SIGKILL cdc0: each host keeps three live discovery paths"
	sig_cdc cdc0 KILL
	unset "RUNNING[cdc0]"
	wait_until "$WAIT_SHORT" "cdc0 to exit" cdc_gone cdc0
	wait_until "$WAIT_STAS" "h1 down to three live discovery paths" \
		disc_ctrls_are h1 3
	wait_until "$WAIT_STAS" "h2 down to three live discovery paths" \
		disc_ctrls_are h2 3

	stage twin "the surviving twin alone serves the low half"
	put_entry ssb "2" "$H1NQN"
	wait_dev h1 ssb
	wait_disc "$WAIT_STAS" h1 1 "" "cdc1 alone while cdc0 is down" ssa:1 ssb:2

	stage restart "restart cdc0: the twins re-converge from etcd alone"
	local base
	base=$(scans_at cdc0)
	start_cdc 0
	wait_scan cdc0 "$base"
	# Let stafd finish reclaiming its fourth connection before asking the
	# kernel for a one-shot controller to the same endpoint.
	wait_stas_converged h1
	wait_until "$WAIT_STAS" "cdc0 and cdc1 to agree after cdc0's restart" \
		twins_agree h1 0 1
	wait_disc "$WAIT_STAS" h1 0 "" "the restarted cdc0 serves the whole range" \
		ssa:1 ssb:2

	stage fleet "SIGKILL the whole fleet under live hosts and relaunch it"
	declare -A conn_base=() scan_base=()
	local dir i held
	for dir in "${CDC_DIRS[@]}"; do
		conn_base[$dir]=$(connects_at "$dir")
		scan_base[$dir]=$(scans_at "$dir")
	done
	for dir in "${CDC_DIRS[@]}"; do
		ok_or_true sig_cdc "$dir" KILL
		unset "RUNNING[$dir]"
	done
	# The data connections are to s2's nvmet, not to the cdc fleet, so they
	# must be untouched by the fleet dying, by its relaunch and by the hosts
	# reading its logs again (Integration test plan, What a pass means: data
	# connections are undisturbed throughout the full-fleet restart). Every
	# wait of this stage from here on polls through data_undisturbed, which
	# probes all four device nodes each time.
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_SHORT" "$dir to exit" \
			data_undisturbed cdc_gone "$dir"
	done
	assert_dev h1 "h1 kept its data connections across the fleet outage" ssa ssb
	assert_dev h2 "h2 kept its data connections across the fleet outage" ssa ssc
	for i in 0 1 2 3; do start_cdc "$i"; done
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_SHORT" "$dir: cdc scan complete" \
			data_undisturbed scanned_since "$dir" "${scan_base[$dir]}"
	done
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_STAS" "$dir: both hosts reconnected after the restart" \
			data_undisturbed both_hosts_connected_since \
			"$dir" "${conn_base[$dir]}"
	done
	log "  ok: stas re-established 4 x 2 discovery connections"
	# A reconnected host reads the log afresh, and stacd acts on what it read
	# only after the `host connected` records counted above: hold the probe
	# for at least SETTLE more seconds so that reaction is inside the window
	# too. SECONDS ticks on the wall clock's whole seconds, so SECONDS + SETTLE
	# can come due just over SETTLE - 1 seconds from now; the + 1 is what makes
	# the hold at least SETTLE.
	held=$((SECONDS + SETTLE + 1))
	wait_until "$((SETTLE + WAIT_SHORT))" "the ${SETTLE}s post-restart hold" \
		data_undisturbed seconds_past "$held"
	assert_dev h1 "h1's data connections are still up" ssa ssb
	assert_dev h2 "h2's data connections are still up" ssa ssc

	stage aen "the AEN path works again after the restart"
	put_entry sse "3" "$H1NQN"
	wait_dev h1 sse
	sleep "$SETTLE"
	assert_no_dev h2 "h2 was never allowed ssE" sse
}

# ---------------------------------------------------------------------------
# Entry point
# ---------------------------------------------------------------------------

usage() {
	cat >&2 <<EOF
usage: bash integtest/cdc_test.sh [--only <case>] [--outage-secs N] \\
           [--cleanup-only] user@<s1> user@<s2> user@<h1> user@<h2>

  s1  etcd + the dnv-cdc fleet   (plain user, NO sudo needed)
  s2  the nvmet target server    (passwordless sudo)
  h1  host 1                     (passwordless sudo)
  h2  host 2                     (passwordless sudo)

cases: ${CASES[*]}

--outage-secs N keeps the fleet down N seconds in the outage case (default
$OUTAGE_SECS); only --only outage takes it.
EOF
	exit 2
}

parse_args() {
	local positional=()
	while [ $# -gt 0 ]; do
		case "$1" in
		--only)
			ONLY=$2
			shift 2
			;;
		--only=*)
			ONLY=${1#*=}
			shift
			;;
		--cleanup-only)
			CLEANUP_ONLY=1
			shift
			;;
		--outage-secs)
			[ $# -ge 2 ] || usage
			OUTAGE_SECS_OPT=$2
			shift 2
			;;
		--outage-secs=*)
			OUTAGE_SECS_OPT=${1#*=}
			shift
			;;
		-h | --help) usage ;;
		-*) usage ;;
		*)
			positional+=("$1")
			shift
			;;
		esac
	done
	[ "${#positional[@]}" -eq 4 ] || usage
	S1=${positional[0]}
	S2=${positional[1]}
	H1=${positional[2]}
	H2=${positional[3]}
	IP1=${S1##*@}
	IP2=${S2##*@}
	IPH1=${H1##*@}
	IPH2=${H2##*@}
	[ -n "$IP1" ] && [ -n "$IP2" ] && [ -n "$IPH1" ] && [ -n "$IPH2" ] || usage
	if [ -n "$ONLY" ]; then
		local known=0 name
		for name in "${CASES[@]}"; do
			[ "$name" = "$ONLY" ] && known=1
		done
		[ "$known" -eq 1 ] || usage
	fi
	# The outage case's length: only a run of that case alone takes another,
	# so a default run stays as it is.
	if [ -n "$OUTAGE_SECS_OPT" ]; then
		[ "$ONLY" = outage ] || usage
		case "$OUTAGE_SECS_OPT" in
		'' | *[!0-9]* | 0*) usage ;;
		esac
		OUTAGE_SECS=$OUTAGE_SECS_OPT
	fi
}

main() {
	parse_args "$@"
	TMPDIR_LOCAL=$(mktemp -d)
	trap on_exit EXIT
	# A SIGTERM, SIGINT or SIGHUP that stops the run before its exit handler
	# makes it exit non-zero and never with a PASS: each trap exits with the
	# shell's code for its signal, which on_exit reads as the failure it is
	# (e2e_integtest.md, E2E6). The HUP trap ignores every later SIGHUP
	# first, as a terminal that closes sends a second right after the first.
	trap 'exit 143' TERM
	trap 'exit 130' INT
	trap 'trap "" HUP; exit 129' HUP
	RUN_START=$(date -u +'%Y-%m-%d %H:%M:%S')
	log "driver: $(hostname)"
	log "  s1 (etcd + cdc fleet): $S1   ip $IP1"
	log "  s2 (nvmet target):     $S2   ip $IP2"
	log "  h1:                    $H1   ip $IPH1"
	log "  h2:                    $H2   ip $IPH2"
	log "NOTE: this suite occupies all four lab VMs; no other dnv suite may"
	log "      run anywhere in the lab while it does (Integration test plan, Topology)."

	if [ "$CLEANUP_ONLY" -eq 1 ]; then
		STAGE="cleanup-only"
		log ""
		log "=== cleanup only"
		local target
		for target in "$S1" "$S2" "$H1" "$H2"; do
			ssh_to "$target" "true" || die "passwordless ssh to $target failed"
		done
		cleanup 1
		return 0
	fi

	preflight_driver
	STAGE="start cleanup"
	log ""
	log "=== start-of-run cleanup (unconditional)"
	cleanup 0
	preflight_servers
	setup

	local name
	for name in "${CASES[@]}"; do
		if [ -n "$ONLY" ] && [ "$ONLY" != "$name" ]; then continue; fi
		case_reset "$name"
		"case_$name"
		panic_scan
	done
}

main "$@"
