#!/usr/bin/env bash
#
# worker_test.sh — the `dnv-worker` integration test of dnv-worker.md,
# Integration test plan. One server, a real etcd (one member, or three with
# --etcd-members 3), a real three-process worker fleet and the plan's fake
# dn/cn agents, driven from this machine over ssh by integtest/workerctl (the
# gateway's write path) and integtest/fakeagent.
#
#   bash integtest/worker_test.sh [--etcd-members 1|3] [--only <case>]
#       [--bind-addr <ip>] [--cleanup-only] user@host
#
# user@host is the ssh destination. The fakes listen on, and every record the
# suite writes names, the address --bind-addr gives, by default the host part
# of the destination: an ssh alias that does not resolve on the server itself
# needs --bind-addr, 127.0.0.1 for a server that runs the whole suite alone.
#
# The plan's cases, in order, each in its own cluster `it-<case>` and each
# after a fleet restart: smoke, revision, health, bitmap, reaction, repair,
# failover, hold, drain, vote, handoff; with --etcd-members 3 the run is the
# five etcd cases alone: etcd_leader, etcd_follower, etcd_defaults,
# etcd_compact, etcd_nospace. Cleanup runs unconditionally at the start and,
# on success only, at the end: a failing run leaves etcd's data, every log and
# every behavior file in place and dumps the diagnostics.
#
# NO SUDO anywhere: nothing in this suite needs root. Everything the script
# creates on the server lives under $WORK, and cleanup removes exactly that,
# but for panic_plant's scratch folder in /var/tmp, which the preflight makes
# for the crash scan's sample log and removes before it returns or dies on
# the sample, and which the cleanup also removes by its name, as an ssh that
# fails around the folder's making or removal can leave it
# (/var/tmp/dnv-panic-plant-worker.*).
#
# Log reading: every worker/agent log is one JSON object per line, and a log
# being appended to while we `cat` it can end in a torn line, so every read
# goes through `jq -R 'fromjson? // empty'` (recs/recsr below) — a partial
# last line is dropped, never fails an assertion.
#
# Signals: the three workers share one command line, so every process's pid is
# recorded from `$!` into $WORK/<dir>/pid at launch and every signal goes by
# pid. The `pkill -f` forms appear in cleanup() only, each matching only a
# program under $WORK.

set -euo pipefail

# ---------------------------------------------------------------------------
# Constants
# ---------------------------------------------------------------------------

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
BIN_DIR="$REPO_ROOT/integtest/bin"
WORKER_BIN="$REPO_ROOT/bin/dnv-worker"
WORKERCTL_BIN="$BIN_DIR/workerctl"
FAKEAGENT_BIN="$BIN_DIR/fakeagent"

# The pinned etcd release, its place in integtest/bin/cache (ETCD_DIST under
# ETCD_CACHE_DIR) and its download-and-verify path come from one file, which
# every suite that starts an etcd shares with `make fetch-etcd`:
# fetch_etcd (integtest/fetch_etcd.sh).
. "$REPO_ROOT/integtest/fetch_etcd.sh"
# Every etcd serving dnv MUST run with --max-txn-ops at least
# common.EtcdMaxTxnOps (dnv-worker.md, Integration test plan, Topology). The
# value is NOT typed here — read_constants() fills it at preflight from
# `workerctl constants`, which prints the Go constants as JSON — so the suite
# cannot drift from the deployment requirement it enforces.
#
# Several transactions in dnv are above etcd's default cap of 128 with a size
# that named constants bound. The one that SIZES the requirement is
# CreateStoragePool at its widest shape — MaxSliceCntPerSp slices,
# MaxLegCntPerGrp legs per group and MaxCntlrCntPerSp cntlrs
# (architecture.md, Storage pools); the sp drain's D2 batch (SPD10) and a
# created-flip transaction of MaxFlipCreatedPerTxn tds (RW19) are two more.
# Their compare counts, and the factors that multiply into them, are asserted
# from the named constants in gateway/txnbudget_test.go, not restated here.
# This suite runs no gateway — `wctl put-sp` plants its pools directly — so
# the create never happens here, and case G commits batches of the drain
# family well below the ceiling — its widest slice is 21 groups over two DNs,
# where a maximum batch touches a DN per leg of MaxDelGrpPerTxn groups — and
# clone-drain batches, which fit etcd's default anyway (CLD11).
# Its created flips carry one td each: no pool here holds a second.
ETCD_MAX_TXN_OPS=
# common.EtcdMaxRequestBytes — the --max-request-bytes every etcd serving dnv
# MUST run with (dnv-worker.md, Constants this document owns), read by
# read_constants() like ETCD_MAX_TXN_OPS. The request that SIZES it is the
# write of the flag that a group's mirror was created over every slice of a
# pool at the widest shape, which model's
# TestMarkGroupsCreatedAtTheRequestCeiling commits, as the provisioned flip
# over every slice does. No request of this
# suite comes near etcd's default; the flag is passed so that every etcd this
# tree starts gets it from the same constant.
ETCD_MAX_REQUEST_BYTES=

# The timers case H runs at, read the same way by read_constants(): the
# check interval a cluster created without one stores, the primary threshold
# a pool created without one reads, and the two bounds of the demotion hold,
# a takeover's and, for a demoted cntlr whose request carries release HOLD,
# a planned handover's (dnv-worker.md RW22). Cases H and I size from them
# every wait and every bound that rests on a check round, a threshold or
# the demotion hold.
DEFAULT_HC_INTERVAL=
DEFAULT_PRIMARY_UNHEALTHY=
DEMOTION_HOLD=
HANDOVER_RELEASE=
# The bound, in cntlr_intervals, of RW24's fence round and of a planned
# handover's wait for the primary's term served, read the same way: the
# waits of a promotion that follows either rest on it.
FENCE_ROUND_INTERVALS=

WORK=/var/tmp/dnv-worker-integtest

# Ports: nine in total, thirteen in the three-member mode (below).
ETCD_CLIENT_PORT=12379
# common.DnvPrefix — the first field of every dnv etcd key (architecture.md,
# Key grammar).
DNV_PREFIX=dnv
ETCD_PEER_PORT=12380
DN_PORT_BASE=29600 # dn0..dn3 -> 29600..29603
CN_PORT_BASE=29700 # cn0..cn2 -> 29700..29702
ALL_PORTS=(12379 12380 29600 29601 29602 29603 29700 29701 29702)

# The three-member mode (--etcd-members 3; dnv-worker.md, Integration test
# plan, The three-member etcd mode): members 2 and 3 listen beside member 1,
# on four more loopback ports, every program gets all three endpoints, and
# the run is the five etcd cases alone, at a backend quota small enough for
# the NOSPACE case to fill.
ETCD_MEMBERS=1
ETCD2_CLIENT_PORT=12381
ETCD2_PEER_PORT=12382
ETCD3_CLIENT_PORT=12383
ETCD3_PEER_PORT=12384
ETCD_ENDPOINTS="127.0.0.1:$ETCD_CLIENT_PORT"
ETCD_QUOTA_BYTES=33554432
ETCD_CASES=(etcd_leader etcd_follower etcd_defaults etcd_compact etcd_nospace)
# The leader's stop in case etcd_leader, and the bound on the follower's stop
# in case etcd_follower (dnv-worker.md, Integration test plan, The
# three-member etcd mode, for the measurements they rest on). The leader's
# stop stays under one vote interval of that case's fleet (set_vote_timers).
ETCD_LEADER_STOP=3
ETCD_FOLLOWER_STOP=30
# How long case etcd_defaults keeps the busiest follower stopped: two of the
# default fence thresholds, so that two ticks in a row wait on it.
ETCD_DEFAULTS_STOP=60
# The one key case etcd_nospace overwrites until the store reaches its quota,
# outside the dnv prefix, so no worker reads it.
NOSPACE_KEY=zz-nospace-fill
# A key the case puts before the fill and reads and deletes under the alarm.
NOSPACE_SCRATCH=zz-nospace-scratch
SEEDS0=""

# Test-time constants (dnv-worker.md, Integration test plan, Topology).
VOTE_INTERVAL=2
VOTE_GRACE=6
# The leave grace must exceed the vote interval plus the etcd operation
# timeout, 10 s (dnv-worker.md CM3).
VOTE_LEAVE_GRACE=13
BASE_VOTE_INTERVAL=$VOTE_INTERVAL
BASE_VOTE_GRACE=$VOTE_GRACE
BASE_VOTE_LEAVE_GRACE=$VOTE_LEAVE_GRACE
HEALTH_INTERVAL=1     # every health_check_conf.*_interval
THRESHOLDS=2,4,3,6    # primary, cntlr, side, leg
LWM=50                # low_water_mark_pct
EXTENT_SIZE=67108864  # common.MinDnExtSize
WAIT_SHORT=5
# A killed worker's leave commits up to two vote intervals plus the leave
# grace after the kill (VW3, VW5); the wait keeps eight seconds over that.
WAIT_MEMBERSHIP=$((2 * VOTE_INTERVAL + VOTE_LEAVE_GRACE + 8))
WAIT_SYNCUP=65
# The hold case's cntlr_interval, the bound of RW14's sides-first hold
# (spWorker.tickPeriod). It is long beside HEALTH_INTERVAL, which the case
# keeps for every other interval, so that a hold that runs to its bound and
# one that ends once the sides it waits for have answered lie seconds apart in
# the fakes' records.
HOLD_CNTLR_INTERVAL=10

# The geometry of a slice (architecture.md, Group on-leg layout), filled by
# read_geometry() at preflight from `workerctl geometry`, which calls
# model.SliceGeometryOf — the one implementation of the layout — at this
# suite's EXTENT_SIZE and the bdev_conf every case's cluster is created with,
# for a slice whose first data group has two extents: the shape of every pool
# of this suite but the one-leg pools, whose data group has one, and the wide
# slice of case G, whose metadata group has the same extents.
#
# A slice's metadata group is the smallest whole number of extents that holds
# the mirror's data offset and the store's metadata region; its mirror's data
# size is that region (MD_SIZE). A data group's mirror's data size is what is
# left of its extents past the data offset, rounded down to whole regions and
# clusters (DATA_GRP_DATA_SIZE, at two extents), and the primary's store
# counts it in clusters of CLUSTER_SIZE (DATA_GRP_CLUSTERS). Every pool here
# leaves the metadata group's ext_cnt to put-sp (`meta:0`), which takes the
# same META_EXT_CNT, and FOOTPRINT is the extents a CN reserves for, and a
# DN of each leg holds of, a pool of one metadata and one two-extent data
# group.
META_EXT_CNT=
MD_SIZE=
DATA_GRP_DATA_SIZE=
CLUSTER_SIZE=
DATA_GRP_CLUSTERS=
FOOTPRINT=

# Sub-object ids the script assigns. workerctl advances SpConf.next_id
# past all of them, so a worker reaction allocates ids ABOVE these.
TD_ID=0x10
SS_ID=0x20
NS_ID=0x21
CLONE_ID=0x30

NQN_PREFIX=nqn.2024-01.io.dnv-it

CASES=(smoke revision health bitmap reaction repair failover hold drain vote handoff)

DN_DIRS=(dn0 dn1 dn2 dn3)
CN_DIRS=(cn0 cn1 cn2)
WORKER_DIRS=(w1 w2 w3 w4)

# ---------------------------------------------------------------------------
# Mutable state
# ---------------------------------------------------------------------------

TARGET=""   # the ssh destination, user@host
IP=""       # what the fakes listen on and the records name (--bind-addr)
BIND_ADDR=""
JQ=jq
ONLY=""
CLEANUP_ONLY=0
CASE=setup
CLUSTER=dnv-it-none # never empty: `ctl` interpolates it into --cluster
CID=""
TRACE=it-setup
STAGE="(startup)"
SETUP_DONE=0
QUIET=0

declare -A PID=()      # dir -> pid recorded from $! at launch
declare -A RUNNING=()  # dir -> 1 while we believe the process is alive
declare -A REG_BASE=() # dir -> `worker registered` records held before a launch
SEEN_WORKERS=()        # worker dirs whose current log holds records

OWN_FILE=""        # driver-side snapshot of every shard owned/released record
OWN_BEFORE_FILE="" # a saved ownership table, for case E's stability check
OWN_JOIN_FILE=""   # the raw owned/released snapshot taken before case E's join

SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=accept-new
	-o ConnectTimeout=15 -o ServerAliveInterval=15)

# ---------------------------------------------------------------------------
# Logging, assertions, failure handling
# ---------------------------------------------------------------------------

log() { echo "$*" >&2; }

# stage names the step for the failure report and mints the trace id
# `it-<case>-<step>`, which every workerctl call of the step then stamps on its
# etcd records.
stage() {
	STAGE="$CASE: $2"
	TRACE="it-$CASE-$1"
	log ""
	log "=== $CASE: $2   [trace_id $TRACE]"
}

die() {
	log ""
	log "FAILED at stage '$STAGE' (trace_id $TRACE)"
	log "  $*"
	exit 1
}

assert_eq() { [ "$1" = "$2" ] || die "$3: got '$1', want '$2'"; }
assert_ne() { [ "$1" != "$2" ] || die "$3: got '$1', want anything else"; }

assert_ge() {
	[ "$1" -ge "$2" ] || die "$3: got $1, want >= $2"
}

assert_between() {
	{ [ "$1" -ge "$2" ] && [ "$1" -le "$3" ]; } ||
		die "$4: got $1, want $2..$3"
}

jq_of() { printf '%s' "$1" | "$JQ" -r "$2"; }

# assert_field reads one field out of a workerctl reply. protojson renders
# 64-bit fields as JSON STRINGS and 32-bit ones as numbers, so every numeric
# comparison below goes through `tostring` and compares text.
assert_field() { # <json> <filter> <want> <label>
	assert_eq "$(jq_of "$1" "$2")" "$3" "$4"
}

on_exit() {
	local rc=$?
	trap - EXIT
	# The run's signal contract (e2e_integtest.md, E2E6): a run that
	# SIGTERM, SIGINT or SIGHUP stops before this handler exits non-zero and
	# logs no PASS; the removals below are best effort, as a signal while
	# they run, a dead terminal or tee or a full disk can end them early;
	# after a stopped or failed run, run the suite's --cleanup-only, as the
	# runner does after a failed run. The lines below take the handler as
	# far as they can: a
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
			cleanup
		fi
		log ""
		log "PASS"
	else
		log ""
		log "########## diagnostics ##########"
		diagnostics || true
		log ""
		log "debris left in place on $TARGET; failing stage '$STAGE'"
	fi
	[ -n "$OWN_FILE" ] && rm -f "$OWN_FILE"
	[ -n "$OWN_BEFORE_FILE" ] && rm -f "$OWN_BEFORE_FILE"
	[ -n "$OWN_JOIN_FILE" ] && rm -f "$OWN_JOIN_FILE"
	exit "$rc"
}

# ---------------------------------------------------------------------------
# Remote execution
# ---------------------------------------------------------------------------

# sshw echoes the command and runs it on the server as the plain user. QUIET is
# raised while wait_until/assert_none_for poll, so a 20 s poll does not bury
# the transcript; nothing else changes.
sshw() {
	local cmd="$*"
	[ "$QUIET" -eq 1 ] || log "[server] $cmd"
	ssh "${SSH_OPTS[@]}" "$TARGET" "$cmd"
}

sshw_ok() { sshw "$@" || true; }

# ctl is the driver wrapper: every call carries the endpoints, the
# case's cluster and the stage's trace id.
#
# Each argument is quoted for the REMOTE shell with printf %q before the
# command string is built. Without that, an argument containing a space is
# re-split by the remote shell: an etcd key is space-joined (architecture.md,
# Key grammar), so `ctl get --key "dnv cdc <cid> <shard> <sp> <ss>"`
# reached workerctl as `--key dnv` plus five stray words and died — which,
# under `set -e` inside a command substitution, aborted the whole run.
ctl() {
	local quoted
	quoted=$(printf '%q ' "$@")
	sshw "$WORK/bin/workerctl --endpoints $ETCD_ENDPOINTS" \
		"--cluster $CLUSTER --trace-id $TRACE $quoted"
}

# rlog is the log reader: `ssh … cat <path>`, so every assertion is
# parsed by the driver's jq and the server needs no jq of its own. A missing
# file yields empty output rather than a failure, because `set -o pipefail`
# would otherwise turn "the log does not exist yet" into a script abort inside
# a polling predicate.
# A read that fails for any reason OTHER than "the file does not exist yet"
# must not read as an empty log: every count-based negative assertion
# (`assert_eq "$(reqs cn1 PushCloneBitmap)" 0`, every assert_none_for) would
# then pass on a broken ssh. So probe first and let a real failure propagate.
rlog() {
	ssh "${SSH_OPTS[@]}" "$TARGET" \
		"if [ -e $(printf '%q' "$1") ]; then cat -- $(printf '%q' "$1"); fi"
}

wpath() { printf '%s/%s/worker.log' "$WORK" "$1"; }
apath() { printf '%s/%s/agent.log' "$WORK" "$1"; }

# recs/recsr stream one log through a jq filter. `-R` plus `fromjson?` makes a
# torn last line disappear instead of failing the whole read.
recs() { # <path> <filter> [jq args…]
	local path=$1 filter=$2
	shift 2
	rlog "$path" | "$JQ" -cR "$@" "fromjson? // empty | $filter"
}

recsr() { # <path> <filter> [jq args…]  — raw output
	local path=$1 filter=$2
	shift 2
	rlog "$path" | "$JQ" -rR "$@" "fromjson? // empty | $filter"
}

# count_recs prints how many records of one log match a filter — or NOTHING,
# with a non-zero status, when the read failed (the ssh, the cat or the jq).
# `wc -l` counts an empty stream as 0 either way, so a failure printed as a
# count would read as "no such record" and satisfy every negative built on
# it; pipefail carries rlog's and jq's status through the pipe, and it is
# checked here. A `die` here would end only the caller's `$( )` subshell,
# so the callers check the status instead: every comparison goes through
# count_ge/count_gt below, a count sampled into a variable in a case's body
# stops the run under `set -e`, and one compared in place (`assert_eq
# "$(reqs …)" 0`) fails on its empty output.
count_recs() { # <path> <filter> [jq args…]
	local n
	n=$(recs "$@" | wc -l | tr -d ' \n') || return 1
	printf '%s' "$n"
}

# wcount counts matching records over EVERY worker log that holds records for
# the current case (the logs are truncated by each fleet restart, so this is
# per-case by construction). A failed read of any one log fails the count.
wcount() { # <filter> [jq args…]
	local filter=$1
	shift
	local w total=0 n
	for w in "${SEEN_WORKERS[@]}"; do
		n=$(count_recs "$(wpath "$w")" "$filter" "$@") || return 1
		total=$((total + n))
	done
	printf '%s' "$total"
}

# count_ge / count_gt compare what one of the counters prints with a bound,
# and are where a FAILED read becomes a failure: the counter's status is
# checked in the predicate's own shell, and a failure dies there. Compared as
# it stands, the empty output would merely be "false" — which wait_until polls
# through, but which assert_none_for takes for "nothing happened", passing a
# negative on a dropped ssh. Every predicate that compares such a count is
# built on them.
count_cmp() { # <-ge|-gt> <n> <counter> [args…]
	local op=$1 n=$2 cnt
	shift 2
	cnt=$("$@") ||
		die "a count could not be read ($(printf '%s' "$*" | tr -s ' \t\n' ' ')): a read that failed is not a count of 0"
	[ "$cnt" "$op" "$n" ]
}

count_ge() { count_cmp -ge "$@"; }
count_gt() { count_cmp -gt "$@"; }

wcount_ge() { # <n> <filter> [jq args…]
	local n=$1
	shift
	count_ge "$n" wcount "$@"
}

# ---------------------------------------------------------------------------
# The crash scan (dnv-worker.md, Integration test plan, What a pass means)
# ---------------------------------------------------------------------------

# PANIC_PAT matches the first line of the report Go's runtime writes to a
# program's stderr, which is its log here, when the program dies of a panic or
# a fatal error. A JSON record starts with a brace, so a record that holds
# either word inside a field never matches.
PANIC_PAT='^(panic: |fatal error: )'

# panic_lines prints, as <log>:<line>:<text>, every line of each *.log under
# <dir> on the server that PANIC_PAT matches, and fails when grep could not
# read them all: a log that was not read is not a log without a crash. The
# lines it found are printed either way.
panic_lines() { # <dir>
	sshw "grep -rnHaE --include='*.log' '$PANIC_PAT' $1 || [ \$? -eq 1 ]"
}

# panic_fmt prints hits, each on its own indented line after a line break,
# or nothing for none.
panic_fmt() { # <hits>
	[ -z "$1" ] || printf '\n    %s' "${1//$'\n'/$'\n'    }"
}

# panic_scan fails the case when a log of the work directory holds a crash
# line, naming the log and the line. The case loop calls it as each case ends,
# under a stage of its own, and the restart of the worker fleet calls it with
# in-reset, under the reset's stage, from truncate_logs right before it
# truncates the logs, so that a crash in the reset's stop of a program, or
# before the first case, is read too.
panic_scan() { # [in-reset]
	local hits
	[ "${1:-}" = in-reset ] || stage crash "the crash scan of every log"
	hits=$(panic_lines "$WORK") ||
		die "the crash scan could not read the logs under $WORK on $TARGET${hits:+; the lines it read:}$(panic_fmt "$hits")"
	[ -z "$hits" ] ||
		die "a program crashed; its log on $TARGET holds:$(panic_fmt "$hits")"
}

# panic_dump prints, on the failure path, every crash line the logs of the
# work directory hold, so that a crash that failed a case through another
# check is named. It never fails.
panic_dump() {
	local hits
	hits=$(panic_lines "$WORK" 2>/dev/null) ||
		hits+=$'\n'"(the logs under $WORK could not all be read)"
	log "--- crash lines in the logs under $WORK on $TARGET"
	log "${hits:-(none)}"
	return 0
}

# panic_plant proves panic_lines at preflight, on a sample log in a scratch
# directory of the server: a record that holds both prefixes inside a field
# must not match, the two crash lines planted after it must, and nothing else
# may.
panic_plant() {
	local d hits want
	d=$(sshw "mktemp -d /var/tmp/dnv-panic-plant-worker.XXXXXX") ||
		die "making the crash scan's scratch directory on $TARGET failed"
	case "$d" in
	/var/tmp/dnv-panic-plant-worker.?*) ;;
	*) die "mktemp on $TARGET printed '$d', not a scratch directory" ;;
	esac
	printf '%s\n' \
		'{"level":"ERROR","msg":"os command failed","stderr":"panic: in a field\nfatal error: in a field"}' \
		'panic: planted by the preflight' 'goroutine 1 [running]:' \
		'fatal error: planted by the preflight' |
		sshw "mkdir $d/sub && cat > $d/sub/plant.log" || {
			sshw "rm -rf $d" || true
			die "writing the crash scan's sample log on $TARGET failed"
		}
	hits=$(panic_lines "$d") || hits="(the read failed)"
	sshw "rm -rf $d" || true
	want="$d/sub/plant.log:2:panic: planted by the preflight"
	want+=$'\n'"$d/sub/plant.log:4:fatal error: planted by the preflight"
	assert_eq "$hits" "$want" "the crash scan on its planted sample log"
}

# ---------------------------------------------------------------------------
# Polling (dnv-worker.md, Integration test plan, What a pass means)
# ---------------------------------------------------------------------------

# wait_until polls twice a second until the command exits 0, else dies.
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
		sleep 0.5
	done
}

# assert_none_for is wait_until's negative twin: sleep, then require the
# command to exit NON-zero. It carries a label for the same reason wait_until
# does — a bare "assertion failed" in a suite this size is unusable.
assert_none_for() { # <secs> <label> <cmd…>
	local secs=$1 label=$2
	shift 2
	log "  (nothing must happen for ${secs}s: $label)"
	sleep "$secs"
	local saved=$QUIET
	QUIET=1
	if "$@"; then
		QUIET=$saved
		die "$label: it happened, want nothing"
	fi
	QUIET=$saved
	return 0
}

# ---------------------------------------------------------------------------
# Ownership table
# ---------------------------------------------------------------------------

# running_workers lists the workers this script believes are alive, in w1..w4
# order. A SIGKILLed worker's log still ends in `shard owned` records — it
# never got to release anything — so ownership is always computed over an
# EXPLICIT set of workers, never over every log that happens to exist.
running_workers() {
	local w
	for w in "${WORKER_DIRS[@]}"; do
		if [ "${RUNNING[$w]-}" = 1 ]; then printf '%s\n' "$w"; fi
	done
}

# refresh_owners snapshots every `shard owned` / `shard released` record of the
# named workers' logs into one driver-side file, tagged with the worker.
refresh_owners() { # <worker…>
	: >"$OWN_FILE"
	local w
	for w in "$@"; do
		recsr "$(wpath "$w")" \
			'select(.msg == "shard owned" or .msg == "shard released")
			 | "\(.role) \(.shard) \(if .msg == "shard owned" then "owned" else "released" end)"' |
			sed "s/^/$w /" >>"$OWN_FILE"
	done
}

# owners_from FOLDS the snapshot in log order: a shard can be owned, released
# and owned again inside one case (a fence, a join), so the answer is the final
# state of the fold, never a count of records.
owners_from() { # <role> -> "<shard> <worker>" lines, shard-sorted
	awk -v role="$1" '
		$2 == role && $4 == "owned"    { held[$1 SUBSEP $3] = 1; next }
		$2 == role && $4 == "released" { held[$1 SUBSEP $3] = 0; next }
		END {
			for (k in held) {
				if (held[k]) {
					split(k, a, SUBSEP)
					print a[2], a[1]
				}
			}
		}
	' "$OWN_FILE" | sort
}

# owners is the ownership helper: the shards each LIVE worker currently holds
# for one role, taken fresh.
owners() { # <role>
	local live=()
	mapfile -t live < <(running_workers)
	refresh_owners "${live[@]}"
	owners_from "$1"
}

owner_of() { # <role> <shard>
	owners "$1" | awk -v s="$2" '$1 == s { print $2 }'
}

# assert_owners checks the ownership table: for every role, the 256 shards are
# covered exactly once, by exactly the expected workers, and no worker holds
# fewer than <min>.
assert_owners() { # <min> <worker…>
	local min=$1
	shift
	local want
	want=$(printf '%s\n' "$@" | sort | tr '\n' ' ')
	refresh_owners "$@"
	local role table rows uniq got w cnt
	for role in dn cn sp; do
		table=$(owners_from "$role")
		rows=$(printf '%s\n' "$table" | awk 'NF' | wc -l | tr -d ' ')
		uniq=$(printf '%s\n' "$table" | awk 'NF { print $1 }' | sort -u | wc -l | tr -d ' ')
		assert_eq "$rows" 256 "role $role: owned (role, shard) rows"
		assert_eq "$uniq" 256 "role $role: distinct shards owned (no shard twice)"
		got=$(printf '%s\n' "$table" | awk 'NF { print $2 }' | sort -u | tr '\n' ' ')
		assert_eq "$got" "$want" "role $role: the set of owners"
		for w in "$@"; do
			cnt=$(printf '%s\n' "$table" | awk -v w="$w" 'NF && $2 == w' | wc -l | tr -d ' ')
			assert_ge "$cnt" "$min" "role $role: shards owned by $w"
		done
	done
	log "  ownership table ok (256 shards per role over: $want)"
}

# ---------------------------------------------------------------------------
# Seeds, requests and other log queries (dnv-worker.md, Integration test plan,
# What a pass means)
# ---------------------------------------------------------------------------

# seed_of is the seed of the LATEST `worker registered` record — a fenced
# worker re-registers under a new seed and that is the one that matters.
seed_of() { # <w>
	recsr "$(wpath "$1")" 'select(.msg == "worker registered") | .seed' | tail -n 1
}

seed8() { seed_of "$1" | cut -c1-8; }

# reqs counts the requests one fake received for a method: `grpc server
# request` for the unary calls, `grpc server recv` for the Check* streams. The
# optional filter is applied to `.data`, the logged request message.
reqs() { # <agent> <method> [<filter over .data>] [jq args…]
	local agent=$1 method=$2 filter=${3:-true}
	if [ $# -ge 3 ]; then shift 3; else shift 2; fi
	count_recs "$(apath "$agent")" \
		"select(.msg == \"grpc server request\" or .msg == \"grpc server recv\")
		 | select((.method | split(\"/\") | last) == \"$method\")
		 | select(has(\"data\")) | .data | select($filter)" "$@"
}

# last_req prints the newest matching request's `data`.
last_req() { # <agent> <method> [<filter>] [jq args…]
	local agent=$1 method=$2 filter=${3:-true}
	if [ $# -ge 3 ]; then shift 3; else shift 2; fi
	recs "$(apath "$agent")" \
		"select(.msg == \"grpc server request\" or .msg == \"grpc server recv\")
		 | select((.method | split(\"/\") | last) == \"$method\")
		 | select(has(\"data\")) | .data | select($filter)" "$@" | tail -n 1
}

# replies counts one fake's `grpc server reply` / `grpc server send` records.
replies() { # <agent> <method> [<filter over .data>] [jq args…]
	local agent=$1 method=$2 filter=${3:-true}
	if [ $# -ge 3 ]; then shift 3; else shift 2; fi
	count_recs "$(apath "$agent")" \
		"select(.msg == \"grpc server reply\" or .msg == \"grpc server send\")
		 | select((.method | split(\"/\") | last) == \"$method\")
		 | select(has(\"data\")) | .data | select($filter)" "$@"
}

# side_replies counts one fake's replies to the requests of one method that
# named one side: a reply record carries no side pointer, so it is paired
# with its request by the trace id both carry (a fake that holds two sides
# answers both at the same revision).
side_replies() { # <agent> <method> <side id> [<filter over .data>] [jq args…]
	local agent=$1 method=$2 sid=$3 filter=${4:-true} tids
	if [ $# -ge 4 ]; then shift 4; else shift 3; fi
	tids=$(recsr "$(apath "$agent")" \
		"select(.msg == \"grpc server request\" or .msg == \"grpc server recv\")
		 | select((.method | split(\"/\") | last) == \"$method\")
		 | select((.data.side_pointer.side_id // 0 | tostring) == \"$sid\")
		 | .trace_id // empty" |
		"$JQ" -Rsc 'split("\n") | map(select(. != ""))') || return 1
	count_recs "$(apath "$agent")" \
		"select(.msg == \"grpc server reply\" or .msg == \"grpc server send\")
		 | select((.method | split(\"/\") | last) == \"$method\")
		 | select(.trace_id as \$t | any(\$tids[]; . == \$t))
		 | select(has(\"data\")) | .data | select($filter)" --argjson tids "$tids" "$@"
}

side_reply_ge() { # <n> <agent> <method> <side id> [<filter>] [jq args…]
	local n=$1
	shift
	count_ge "$n" side_replies "$@"
}

req_ge() { # <n> <agent> <method> [<filter>] [jq args…]
	local n=$1
	shift
	count_ge "$n" reqs "$@"
}

reply_ge() { # <n> <agent> <method> [<filter>] [jq args…]
	local n=$1
	shift
	count_ge "$n" replies "$@"
}

reply_gt() { # <n> <agent> <method> [<filter>] [jq args…]
	local n=$1
	shift
	count_gt "$n" replies "$@"
}

# stream_closes counts `grpc server stream close` records for one method.
stream_closes() { # <agent> <method>
	count_recs "$(apath "$1")" \
		"select(.msg == \"grpc server stream close\")
		 | select((.method | split(\"/\") | last) == \"$2\")"
}

# rec_time prints the `time` of the n-th matching record of a log.
rec_time() { # <path> <filter> <index from 1> [jq args…]
	local path=$1 filter=$2 idx=$3
	shift 3
	recsr "$path" "select($filter) | .time" "$@" | sed -n "${idx}p"
}

# ts_epoch turns one slog RFC3339Nano stamp into epoch seconds with the
# fraction, so two stamps can be compared numerically (a string compare would
# order ".05" after ".1").
ts_epoch() { date -u -d "$1" +%s.%N; }

# server_now is one reading of the SERVER's clock — the clock every log
# timestamp comes from. A "within N s of the trigger" assertion anchors on this
# and on the records' own stamps, never on the driver's wall clock and never on
# the moment a POLL happened to observe something (each poll costs a full ssh).
# Take it in a statement of its own (`t=$(server_now)`), never inside another
# command's argument: there a failed read is an empty stamp, which ts_epoch
# turns into midnight today, and nothing stops the run.
server_now() { sshw "date -u +%Y-%m-%dT%H:%M:%S.%NZ"; }

ts_delta() { # <later> <earlier> -> seconds, one decimal
	awk -v a="$(ts_epoch "$1")" -v b="$(ts_epoch "$2")" 'BEGIN { printf "%.3f", a - b }'
}

ts_lt() { awk -v a="$1" -v b="$2" 'BEGIN { exit !(a < b) }'; }
ts_ge() { awk -v a="$1" -v b="$2" 'BEGIN { exit !(a >= b) }'; }

# ---------------------------------------------------------------------------
# Node naming
# ---------------------------------------------------------------------------

dn_dir() { printf 'dn%d' $(($1 - 1)); }
cn_dir() { printf 'cn%d' $(($1 - 1)); }
dn_addr() { printf '%s:%d' "$IP" $((DN_PORT_BASE + $1 - 1)); }
cn_addr() { printf '%s:%d' "$IP" $((CN_PORT_BASE + $1 - 1)); }

# cn_port is a CN's own port, which workerctl uses as the `tr_svc_id` of that
# node's NvmeTrConf — so a CdcEntry's transport list is attributable per CN.
cn_port() { printf '%d' $((CN_PORT_BASE + $1 - 1)); }

# dir_of_addr maps an endpoint the worker allocated back to its fake's dir.
dir_of_addr() { # <addr_port>
	local i
	for i in 1 2 3 4; do
		if [ "$(dn_addr "$i")" = "$1" ]; then
			dn_dir "$i"
			return 0
		fi
	done
	for i in 1 2 3; do
		if [ "$(cn_addr "$i")" = "$1" ]; then
			cn_dir "$i"
			return 0
		fi
	done
	die "no fake agent listens on '$1'"
}

# put_dn plants a DN that has reported its store (DnConf.formatted), as every
# DN a pool is placed on has: put-sp charges no other, and the worker's own
# write of the flag (dnv-worker.md RW13) would raise the DN's revision under
# the cases that count it.
put_dn() { # <id> <free-ext> [extra…]
	local id=$1 free=$2
	shift 2
	ctl put-dn --id "$id" --shard 00 --addr "$(dn_addr "$id")" \
		--location "loc-dn$((id - 1))" --free-ext "$free" --formatted "$@"
}

put_cn() { # <id> <free-ext> [extra…]
	local id=$1 free=$2
	shift 2
	ctl put-cn --id "$id" --shard 00 --addr "$(cn_addr "$id")" \
		--location "loc-cn$((id - 1))" --free-ext "$free" "$@"
}

# ---------------------------------------------------------------------------
# The fakes' behaviour and state files (dnv-worker.md, Integration test plan,
# The fake agent)
# ---------------------------------------------------------------------------

# set_behavior writes one fake's behavior.json from a here-doc on stdin. The
# fake re-reads the file whenever its mtime or size changes, so the write must
# be atomic: a half-written file would be parsed, rejected and IGNORED,
# silently keeping the previous behaviour.
set_behavior() { # <agent>   (JSON on stdin)
	local agent=$1
	[ "$QUIET" -eq 1 ] || log "[server] behavior -> $agent"
	ssh "${SSH_OPTS[@]}" "$TARGET" \
		"cat > $WORK/$agent/behavior.json.tmp &&
		 mv -f $WORK/$agent/behavior.json.tmp $WORK/$agent/behavior.json"
}

clear_behavior() { set_behavior "$1" <<<'{}'; }

# reset_state empties one fake's state.json the same way. The fakes' revision
# gate (dnv-worker.md, Integration test plan, The fake agent) is per object
# ("dn", "cn", "side …", "cntlr …") and is NOT scoped by cluster, so a fake that
# ended case S holding dn revision 2 would reject case A's revision-1 syncup as
# stale. The per-case reset is what keeps every case independent; it runs while
# the fleet is stopped, so no request is in flight.
reset_state() { # <agent>
	ssh "${SSH_OPTS[@]}" "$TARGET" \
		"printf '%s' '{\"objects\":{}}' > $WORK/$1/state.json.tmp &&
		 mv -f $WORK/$1/state.json.tmp $WORK/$1/state.json"
}

# set_state_revision rewrites one stored revision in place, atomically — case A
# step 3's hand edit of a live fake's state.json.
set_state_revision() { # <agent> <object key> <revision>
	local agent=$1 key=$2 rev=$3 cur
	log "[server] state.json of $agent: objects[\"$key\"].revision = $rev"
	cur=$(rlog "$WORK/$agent/state.json")
	printf '%s' "$cur" |
		"$JQ" --arg k "$key" --argjson r "$rev" '.objects[$k].revision = $r' |
		ssh "${SSH_OPTS[@]}" "$TARGET" \
			"cat > $WORK/$agent/state.json.tmp &&
			 mv -f $WORK/$agent/state.json.tmp $WORK/$agent/state.json"
}

state_revision() { # <agent> <object key>
	rlog "$WORK/$1/state.json" | "$JQ" -r --arg k "$2" '.objects[$k].revision // "none"'
}

# ---------------------------------------------------------------------------
# Process control: launch with >> so an external truncation resets the
# write offset, record the pid from $!, and signal by that pid.
# ---------------------------------------------------------------------------

remote_start() { # <dir> <logfile> <command…>
	local dir=$1 logf=$2
	shift 2
	local pid
	pid=$(sshw "nohup $* >> $WORK/$dir/$logf 2>&1 < /dev/null &" \
		"echo \$! > $WORK/$dir/pid; cat $WORK/$dir/pid")
	[ -n "$pid" ] || die "starting $dir produced no pid"
	PID[$dir]=$pid
	RUNNING[$dir]=1
	log "  $dir started, pid $pid"
}

sig_dir() { # <dir> <signal>
	sshw "kill -$2 \$(cat $WORK/$1/pid)"
}

# sig_dir_at signals and returns the SERVER's own clock reading taken
# immediately before the signal, so a latency measured against a log timestamp
# never involves the driver's wall clock (case E step 6).
sig_dir_at() { # <dir> <signal>
	sshw "date -u +%Y-%m-%dT%H:%M:%S.%NZ && kill -$2 \$(cat $WORK/$1/pid)"
}

proc_gone() { ! sshw "kill -0 \$(cat $WORK/$1/pid) 2>/dev/null"; }

wait_gone() { # <dir> <secs>
	wait_until "$2" "$1 to exit" proc_gone "$1"
	unset "RUNNING[$1]"
}

seen_worker() {
	local w
	for w in "${SEEN_WORKERS[@]}"; do
		[ "$w" = "$1" ] && return 0
	done
	SEEN_WORKERS+=("$1")
}

# start_worker records the `worker registered` count the log ALREADY holds
# before the launch. A worker restarted inside a case appends to a log that was
# truncated only by the fleet restart, so it still carries the previous
# launch's three registrations (case S stops w2/w3 in step 0 and starts them
# again in step 9): an unbaselined count is satisfied instantly and proves
# nothing about the process just started.
start_worker() { # <w>
	REG_BASE[$1]=$(count_recs "$(wpath "$1")" \
		'select(.msg == "worker registered")')
	remote_start "$1" worker.log \
		"$WORK/bin/dnv-worker --etcd-endpoints $ETCD_ENDPOINTS" \
		"--roles dn,cn,sp --vote-interval $VOTE_INTERVAL" \
		"--vote-grace-time $VOTE_GRACE" \
		"--vote-leave-grace-time $VOTE_LEAVE_GRACE" \
		"--log-level debug"
	seen_worker "$1"
}

# registered3_since is "three FRESH registrations, one per role": the roles of
# the records past the baseline, never the roles of the whole log.
registered3_since() { # <w> <records held before the launch>
	local n
	n=$(recsr "$(wpath "$1")" 'select(.msg == "worker registered") | .role' |
		tail -n +$(($2 + 1)) | sort -u | wc -l | tr -d ' ')
	[ "$n" -eq 3 ]
}

wait_registered() { # <w>
	wait_until "$WAIT_SHORT" "$1: worker registered for all three roles" \
		registered3_since "$1" "${REG_BASE[$1]-0}"
}

# worker_stopped_since is CM5's `worker stopping`, counted past a baseline
# captured just before the signal — for the same reason wait_registered is
# baseline-relative.
worker_stopped_since() { # <w> <records held before the signal>
	count_gt "$2" count_recs "$(wpath "$1")" 'select(.msg == "worker stopping")'
}

# stop_worker is the CM5 graceful stop: SIGTERM, then wait for BOTH the
# `worker stopping` record and the process's exit before anybody restarts it,
# so the pid/port bookkeeping never drifts.
stop_worker() { # <w>
	[ "${RUNNING[$1]-}" = 1 ] || return 0
	local stops
	stops=$(count_recs "$(wpath "$1")" 'select(.msg == "worker stopping")')
	sig_dir "$1" TERM
	wait_until "$WAIT_MEMBERSHIP" "$1: worker stopping" \
		worker_stopped_since "$1" "$stops"
	wait_gone "$1" "$WAIT_MEMBERSHIP"
}

start_fake() { # <kind dn|cn> <dir> <addr>
	remote_start "$2" agent.log \
		"$WORK/bin/fakeagent $1 --grpc-address $3 --dir $WORK/$2"
}

# ---------------------------------------------------------------------------
# Per-case reset (the fleet restart of dnv-worker.md, Integration test plan,
# Cases)
# ---------------------------------------------------------------------------

truncate_logs() {
	panic_scan in-reset
	sshw "for f in $WORK/w?/worker.log $WORK/dn?/agent.log $WORK/cn?/agent.log; do" \
		"[ -f \"\$f\" ] && : > \"\$f\"; done; true"
	SEEN_WORKERS=()
}

# wipe_etcd removes every dnv key while the fleet is stopped, so each case
# starts against a pristine store.
#
# Without it the previous cases' clusters stay in etcd and stay driven: their
# rev keys still live on the shards this case's workers own, so their objects
# keep emitting `revision worker started`/`stopped`, `syncup result`, `health
# changed` and flip records into the current case's logs. That broke case A
# step 2 outright — the two `revision worker stopped` records it counted for
# the dn role belonged to it-smoke's DNs, released when w1 handed shard 00 over
# during this case's grace window — and every other count-based assertion
# carried the same trap. The plan gives each case its own cluster precisely so
# nothing leaks between them (dnv-worker.md, Integration test plan, Cases);
# deleting the old keys is what makes that true.
#
# Safe because the workers are down: their registrations go with the wipe and
# are re-put on restart.
wipe_etcd() {
	sshw "$WORK/bin/etcdctl --endpoints $ETCD_ENDPOINTS" \
		"del --prefix '$DNV_PREFIX '" >/dev/null
}

reset_fakes() {
	local d
	for d in "${DN_DIRS[@]}" "${CN_DIRS[@]}"; do
		clear_behavior "$d"
		reset_state "$d"
	done
}

# set_vote_timers sets the vote timers the fleet of case <name> starts with:
# the suite's own, but for case etcd_leader, whose fleet runs at the shortest
# whole vote interval whose dead threshold, twice it, exceeds
# common.DefaultEtcdOpTimeout, so that no one heartbeat put a stopped leader
# holds, which that timeout bounds (dnv-worker.md EU5), can reach VW8 (a)'s
# limit; its grace times keep CM3's rules over that interval. Case
# etcd_defaults's fleet runs at the worker's default vote timers, read from
# the build.
set_vote_timers() { # <case name>
	VOTE_INTERVAL=$BASE_VOTE_INTERVAL
	VOTE_GRACE=$BASE_VOTE_GRACE
	VOTE_LEAVE_GRACE=$BASE_VOTE_LEAVE_GRACE
	if [ "$1" = etcd_leader ]; then
		VOTE_INTERVAL=$((ETCD_OP_TIMEOUT / 2 + 1))
		VOTE_GRACE=$((2 * VOTE_INTERVAL + 2))
		VOTE_LEAVE_GRACE=$((VOTE_INTERVAL + ETCD_OP_TIMEOUT + 1))
	fi
	if [ "$1" = etcd_defaults ]; then
		VOTE_INTERVAL=$DEFAULT_VOTE_INTERVAL
		VOTE_GRACE=$DEFAULT_VOTE_GRACE
		VOTE_LEAVE_GRACE=$DEFAULT_VOTE_LEAVE_GRACE
	fi
	WAIT_MEMBERSHIP=$((2 * VOTE_INTERVAL + VOTE_LEAVE_GRACE + 8))
}

# fleet_restart is the fleet restart before every case (dnv-worker.md,
# Integration test plan, Cases): stop every worker, wipe the per-case state the
# fakes and the logs carry, start w1..w3 again, wait one grace window and
# re-assert the ownership table.
fleet_restart() { # <case name>
	CASE=$1
	stage restart "fleet restart before case $1"
	local w
	for w in "${WORKER_DIRS[@]}"; do
		stop_worker "$w"
	done
	reset_fakes
	wipe_etcd
	truncate_logs
	for w in w1 w2 w3; do start_worker "$w"; done
	for w in w1 w2 w3; do wait_registered "$w"; done
	log "  waiting $((VOTE_GRACE + 2))s for the first grace window (VW7)"
	sleep $((VOTE_GRACE + 2))
	assert_owners 50 w1 w2 w3
}

# ---------------------------------------------------------------------------
# Cleanup (dnv-worker.md, Integration test plan, Cleanup)
# ---------------------------------------------------------------------------

cleanup_script() {
	cat <<EOF
set -u
pids=""
for f in $WORK/*/pid; do
	[ -f "\$f" ] || continue
	pids="\$pids \$(cat "\$f" 2>/dev/null)"
done
for p in \$pids; do kill -CONT "\$p" 2>/dev/null || true; done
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
pkill -f '$WORK/bin/dnv-worker' 2>/dev/null || true
pkill -f '$WORK/bin/fakeagent' 2>/dev/null || true
pkill -f '$WORK/bin/etcd --name dnv-it' 2>/dev/null || true
sleep 0.5
rm -rf /var/tmp/dnv-panic-plant-worker.*
rm -rf $WORK
echo cleaned
EOF
}

# cleanup signals every recorded pid (SIGTERM, SIGKILL after 5 s), falls back
# to the three pkill -f forms, each matching only a program under $WORK, and
# removes $WORK and the crash scan's sample folder by its name. Nothing else
# outside $WORK is touched but for a process a stale pid file names: a
# recorded pid is signalled with no check that it still runs the suite's
# program. A SIGSTOPped process (a worker, or an etcd member in the
# three-member mode) is SIGCONTed first, or it would never see the SIGTERM.
cleanup() {
	log "[server] cleanup: signal every recorded pid, then rm -rf $WORK"
	cleanup_script | ssh "${SSH_OPTS[@]}" "$TARGET" "bash -s" || true
	PID=()
	RUNNING=()
	SEEN_WORKERS=()
}

# ---------------------------------------------------------------------------
# Diagnostics (dnv-worker.md, Integration test plan, Cleanup)
# ---------------------------------------------------------------------------

diagnostics() {
	local saved=$QUIET
	QUIET=1
	panic_dump
	log "failing stage: '$STAGE'   trace_id: $TRACE   cluster: $CLUSTER"

	log ""
	log "--- workerctl list-workers (every role) ---"
	ctl list-workers >&2 || true

	log ""
	log "--- ownership table ---"
	refresh_owners "${SEEN_WORKERS[@]}" || true
	local role
	for role in dn cn sp; do
		log "  role $role:"
		owners_from "$role" | awk '{ printf "    %s %s\n", $1, $2 }' >&2 || true
	done

	log ""
	log "--- worker logs: last 40 records, msg != \"etcd get\" ---"
	local w
	for w in "${SEEN_WORKERS[@]}"; do
		log "  ### $w"
		recs "$(wpath "$w")" 'select(.msg != "etcd get")' | tail -n 40 >&2 || true
	done

	log ""
	log "--- fake logs: last 20 \"grpc server *\" records ---"
	local a
	for a in "${DN_DIRS[@]}" "${CN_DIRS[@]}"; do
		log "  ### $a"
		recs "$(apath "$a")" 'select(.msg | startswith("grpc server"))' |
			tail -n 20 >&2 || true
	done

	log ""
	log "--- workerctl list-keys --prefix dnv ---"
	ctl list-keys --prefix dnv >&2 || true

	if [ "$ETCD_MEMBERS" != 1 ]; then
		log ""
		log "--- etcdctl endpoint status and alarm list ---"
		sshw_ok "$WORK/bin/etcdctl --endpoints $ETCD_ENDPOINTS endpoint status" >&2
		sshw_ok "$WORK/bin/etcdctl --endpoints $ETCD_ENDPOINTS alarm list" >&2
	fi

	log ""
	log "--- ss -ltn (the suite's ports) ---"
	sshw_ok "ss -ltn | grep -E ':(${ALL_PORTS[0]}$(printf '|%s' "${ALL_PORTS[@]:1}"))\\b' || true" >&2

	log ""
	log "pull the failing stage's records with:"
	for w in "${SEEN_WORKERS[@]}"; do
		log "  jq 'select(.trace_id==\"$TRACE\")' $(wpath "$w")"
	done
	for a in "${DN_DIRS[@]}" "${CN_DIRS[@]}"; do
		log "  jq 'select(.trace_id==\"$TRACE\")' $(apath "$a")"
	done
	QUIET=$saved
}

# ---------------------------------------------------------------------------
# Preflight
# ---------------------------------------------------------------------------

need_local() {
	command -v "$1" >/dev/null 2>&1 || die "missing: $1 on the driver"
}

# resolve_jq picks the driver's JSON parser exactly as the gateway, dnvctl
# and cdc suites do: a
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

# read_constants and read_geometry are how this shell reads a Go value
# instead of copying it. Both run workerctl LOCALLY, on the binary
# preflight_driver has just built: `constants` and `geometry` open no etcd
# client and read no key, so neither wants a server, an etcd or a
# --cluster. A workerctl too old to carry them exits 2 on `unknown
# subcommand`, which is one thing the dies below report; the other is the
# driver itself, since the binary they run is cross-built GOOS=linux
# GOARCH=amd64 like everything else preflight_driver builds and will not exec
# on a driver that is not the linux/amd64 host the suite assumes.
read_constants() {
	local json
	json=$("$WORKERCTL_BIN" constants) ||
		die "\`workerctl constants\` failed: this suite reads" \
			"common.EtcdMaxTxnOps and common.EtcdMaxRequestBytes from it" \
			"and must not guess them"
	ETCD_MAX_TXN_OPS=$(constant_of "$json" EtcdMaxTxnOps)
	log "  --max-txn-ops = common.EtcdMaxTxnOps = $ETCD_MAX_TXN_OPS"
	ETCD_MAX_REQUEST_BYTES=$(constant_of "$json" EtcdMaxRequestBytes)
	log "  --max-request-bytes = common.EtcdMaxRequestBytes =" \
		"$ETCD_MAX_REQUEST_BYTES"
	ETCD_OP_TIMEOUT=$(constant_of "$json" DefaultEtcdOpTimeout)
	log "  case etcd_leader's vote interval rests on" \
		"common.DefaultEtcdOpTimeout = $ETCD_OP_TIMEOUT s"
	DEFAULT_VOTE_INTERVAL=$(constant_of "$json" DefaultVoteWorkerInterval)
	DEFAULT_VOTE_GRACE=$(constant_of "$json" DefaultVoteWorkerGraceTime)
	DEFAULT_VOTE_LEAVE_GRACE=$(constant_of "$json" \
		DefaultVoteWorkerLeaveGraceTime)
	log "  case etcd_defaults runs at the default vote timers:" \
		"interval $DEFAULT_VOTE_INTERVAL s, grace $DEFAULT_VOTE_GRACE s," \
		"leave grace $DEFAULT_VOTE_LEAVE_GRACE s"
	DEFAULT_HC_INTERVAL=$(constant_of "$json" DefaultHealthCheckInterval)
	DEFAULT_PRIMARY_UNHEALTHY=$(constant_of "$json" DefaultPrimaryUnhealthy)
	DEMOTION_HOLD=$(constant_of "$json" DemotionHoldTimeout)
	HANDOVER_RELEASE=$(constant_of "$json" HandoverReleaseTimeout)
	FENCE_ROUND_INTERVALS=$(constant_of "$json" FenceRoundIntervals)
	log "  case H timers: common.DefaultHealthCheckInterval" \
		"$DEFAULT_HC_INTERVAL s, common.DefaultPrimaryUnhealthy" \
		"$DEFAULT_PRIMARY_UNHEALTHY s, common.DemotionHoldTimeout" \
		"$DEMOTION_HOLD s, common.HandoverReleaseTimeout" \
		"$HANDOVER_RELEASE s, common.FenceRoundIntervals" \
		"$FENCE_ROUND_INTERVALS intervals"
}

# constant_of prints one value of `workerctl constants` and dies unless it
# is a plain non-negative number: an absent key reads as "null", and every
# use of these values is arithmetic.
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

# geometry_json prints `workerctl geometry`'s reply for a slice whose first
# data group has <ext_cnt> extents, at the EXTENT_SIZE every case's cluster
# is created with and the defaults of the rest of the bdev_conf, which every
# case's cluster takes too.
geometry_json() { # <ext_cnt>
	"$WORKERCTL_BIN" geometry --ext-cnt "$1" --extent-size "$EXTENT_SIZE"
}

# geometry_of prints one field of a `workerctl geometry` reply and dies
# unless it is a plain positive number: every use of it is arithmetic.
geometry_of() { # <json> <field>
	local value
	value=$(jq_of "$1" ".$2")
	case "$value" in
	'' | 0 | *[!0-9]*)
		die "workerctl geometry: $2 is '$value' in $1"
		;;
	esac
	printf '%s' "$value"
}

read_geometry() {
	local geo one
	geo=$(geometry_json 2) ||
		die "\`workerctl geometry --ext-cnt 2\` failed: this suite reads the" \
			"slice geometry from it and must not re-derive it"
	one=$(geometry_json 1) ||
		die "\`workerctl geometry --ext-cnt 1\` failed: this suite reads the" \
			"slice geometry from it and must not re-derive it"
	META_EXT_CNT=$(geometry_of "$geo" md_ext_cnt)
	MD_SIZE=$(geometry_of "$geo" md_size)
	DATA_GRP_DATA_SIZE=$(geometry_of "$geo" data_size)
	CLUSTER_SIZE=$(geometry_of "$geo" cluster_size)
	# The one-leg pools' data group has one extent and the wide slice of
	# case G's every data group too: their metadata group must be the same
	# for the counts those cases compare.
	assert_eq "$(geometry_of "$one" md_ext_cnt)" "$META_EXT_CNT" \
		"the metadata group's ext_cnt of a slice of one-extent data groups"
	DATA_GRP_CLUSTERS=$((DATA_GRP_DATA_SIZE / CLUSTER_SIZE))
	FOOTPRINT=$((META_EXT_CNT + 2))
	log "  slice geometry: metadata group $META_EXT_CNT extent(s), md_size" \
		"$MD_SIZE; a two-extent data group's data size $DATA_GRP_DATA_SIZE," \
		"$DATA_GRP_CLUSTERS clusters of $CLUSTER_SIZE; footprint $FOOTPRINT"
}

preflight_driver() {
	STAGE="preflight (driver)"
	log "=== preflight: driver"
	local tool
	for tool in go ssh scp curl tar sha256sum flock date awk sed; do need_local "$tool"; done
	resolve_jq
	fetch_etcd
	log "  make build (CGO_ENABLED=0 GOOS=linux GOARCH=amd64)"
	(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 make build >&2) ||
		die "make build failed"
	[ -x "$WORKER_BIN" ] || die "missing: $WORKER_BIN after make build"
	log "  building integtest/bin/{workerctl,fakeagent}"
	(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
		go build -o "$WORKERCTL_BIN" ./integtest/workerctl >&2) ||
		die "building workerctl failed"
	(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
		go build -o "$FAKEAGENT_BIN" ./integtest/fakeagent >&2) ||
		die "building fakeagent failed"
	read_constants
	read_geometry
	log "preflight (driver) ok"
}

# preflight_server runs AFTER the start-of-run cleanup: the port check is only
# meaningful once a crashed prior run's processes are gone.
preflight_server() {
	STAGE="preflight (server)"
	log "=== preflight: server"
	sshw "true" || die "passwordless ssh to $TARGET failed"
	local missing tools="bash nohup pkill ss tar df sed awk"
	# The three-member mode reads a member's metrics with python3 and makes
	# its filler with base64.
	[ "$ETCD_MEMBERS" = 1 ] || tools+=" python3 base64 head"
	missing=$(sshw "for b in $tools; do" \
		"command -v \$b >/dev/null || echo \$b; done")
	[ -z "$missing" ] || die "missing on $TARGET: $missing"
	local free
	free=$(sshw "df -Pk /var/tmp | awk 'NR==2 { print \$4 }'")
	assert_ge "$free" 1048576 "/var/tmp free space in KiB on $TARGET"
	local listening port
	listening=$(sshw "ss -ltnH | awk '{ print \$4 }' | sed 's/.*://' | sort -u")
	for port in "${ALL_PORTS[@]}"; do
		# grep -c, never grep -q: `set -o pipefail` plus a reader that closes
		# the pipe early turns a SIGPIPE on the writer into a script abort.
		if [ "$(printf '%s\n' "$listening" | grep -cx "$port" || true)" != 0 ]; then
			die "port $port is already listening on $TARGET"
		fi
	done
	panic_plant
	log "preflight (server) ok"
}

# ---------------------------------------------------------------------------
# Setup
# ---------------------------------------------------------------------------

# The members of the run's etcd: member <m> runs in $WORK/<etcd dir> under
# its own name and ports, the dir of member 1 being the one-member run's.
etcd_dir() { # <m>
	if [ "$1" = 1 ]; then echo etcd; else echo "etcd$1"; fi
}
etcd_name() { # <m>
	if [ "$1" = 1 ]; then echo dnv-it; else echo "dnv-it$1"; fi
}
etcd_client_port() { # <m>
	case "$1" in
	1) echo "$ETCD_CLIENT_PORT" ;;
	2) echo "$ETCD2_CLIENT_PORT" ;;
	3) echo "$ETCD3_CLIENT_PORT" ;;
	esac
}
etcd_peer_port() { # <m>
	case "$1" in
	1) echo "$ETCD_PEER_PORT" ;;
	2) echo "$ETCD2_PEER_PORT" ;;
	3) echo "$ETCD3_PEER_PORT" ;;
	esac
}
etcd_endpoint() { echo "127.0.0.1:$(etcd_client_port "$1")"; }

# start_etcd_member starts member <m> on its data dir, a new one at setup and
# the one it left after a stop: a member that finds its data dir rejoins the
# cluster it holds and reads none of the --initial flags. The three-member
# mode runs every member at the case's backend quota.
start_etcd_member() { # <m>
	local m=$1 cluster="" i extra=()
	for i in $(seq 1 "$ETCD_MEMBERS"); do
		cluster+="${cluster:+,}$(etcd_name "$i")=http://127.0.0.1:$(etcd_peer_port "$i")"
	done
	[ "$ETCD_MEMBERS" = 1 ] ||
		extra=("--initial-cluster-token dnv-it-$ETCD_MEMBERS"
			"--quota-backend-bytes=$ETCD_QUOTA_BYTES")
	remote_start "$(etcd_dir "$m")" etcd.log \
		"$WORK/bin/etcd --name $(etcd_name "$m")" \
		"--data-dir $WORK/$(etcd_dir "$m")/data" \
		"--listen-client-urls http://$(etcd_endpoint "$m")" \
		"--advertise-client-urls http://$(etcd_endpoint "$m")" \
		"--listen-peer-urls http://127.0.0.1:$(etcd_peer_port "$m")" \
		"--initial-advertise-peer-urls http://127.0.0.1:$(etcd_peer_port "$m")" \
		"--initial-cluster $cluster" \
		"--max-txn-ops=$ETCD_MAX_TXN_OPS" \
		"--max-request-bytes=$ETCD_MAX_REQUEST_BYTES" "${extra[@]}"
}

etcd_reachable() {
	sshw "$WORK/bin/workerctl --endpoints $ETCD_ENDPOINTS ping" >/dev/null
}

ports_up() { # <port…>
	local listening port
	listening=$(sshw "ss -ltnH | awk '{ print \$4 }' | sed 's/.*://' | sort -u") || return 1
	for port in "$@"; do
		[ "$(printf '%s\n' "$listening" | grep -cx "$port" || true)" != 0 ] || return 1
	done
	return 0
}

setup() {
	CASE=setup

	stage layout "create the work tree and ship the five binaries"
	local dirs=("bin" "${WORKER_DIRS[@]}" "${DN_DIRS[@]}" "${CN_DIRS[@]}") m
	for m in $(seq 1 "$ETCD_MEMBERS"); do dirs+=("$(etcd_dir "$m")"); done
	sshw "mkdir -p $(printf "$WORK/%s " "${dirs[@]}")"
	SETUP_DONE=1
	log "[server] scp etcd etcdctl dnv-worker fakeagent workerctl -> $WORK/bin"
	scp -q "${SSH_OPTS[@]}" \
		"$ETCD_CACHE_DIR/$ETCD_DIST/etcd" "$ETCD_CACHE_DIR/$ETCD_DIST/etcdctl" \
		"$WORKER_BIN" "$FAKEAGENT_BIN" "$WORKERCTL_BIN" \
		"$TARGET:$WORK/bin/" || die "scp of the binaries failed"
	sshw "chmod 0755 $WORK/bin/*"

	stage etcd "start $ETCD_MEMBERS etcd member(s) and wait for a workerctl ping"
	local m
	for m in $(seq 1 "$ETCD_MEMBERS"); do start_etcd_member "$m"; done
	wait_until "$WAIT_SHORT" "etcd to answer a workerctl ping" etcd_reachable

	stage fakes "start four fake DNs and three fake CNs with an empty behavior"
	local i d
	for i in 1 2 3 4; do
		d=$(dn_dir "$i")
		clear_behavior "$d"
		reset_state "$d"
		start_fake dn "$d" "$(dn_addr "$i")"
	done
	for i in 1 2 3; do
		d=$(cn_dir "$i")
		clear_behavior "$d"
		reset_state "$d"
		start_fake cn "$d" "$(cn_addr "$i")"
	done
	wait_until "$WAIT_SHORT" "the seven fake-agent ports" ports_up \
		29600 29601 29602 29603 29700 29701 29702

	stage workers "start w1, w2, w3 and wait one grace window"
	local w
	for w in w1 w2 w3; do start_worker "$w"; done
	for w in w1 w2 w3; do wait_registered "$w"; done
	log "  waiting $((VOTE_GRACE + 2))s for the first grace window (VW7)"
	sleep $((VOTE_GRACE + 2))
	assert_owners 50 w1 w2 w3
}

# ---------------------------------------------------------------------------
# Shared case helpers
# ---------------------------------------------------------------------------

# new_cluster puts the case's cluster: the suite's check intervals and
# extent size, and the defaults of the rest of the bdev_conf, which
# read_geometry() read the slice geometry at. The scrub schedule is off
# (scrub_conf.interval_days 0) unless a case turns it on.
new_cluster() { # <case> [extra put-cluster flags…]
	CLUSTER="it-$1"
	shift
	local out
	out=$(ctl put-cluster --name "$CLUSTER" \
		--dn-interval "$HEALTH_INTERVAL" --cn-interval "$HEALTH_INTERVAL" \
		--side-interval "$HEALTH_INTERVAL" --cntlr-interval "$HEALTH_INTERVAL" \
		--extent-size "$EXTENT_SIZE" --lwm "$LWM" "$@")
	CID=$(jq_of "$out" .cluster_id)
	log "  cluster $CLUSTER, cluster_id $CID"
}

sp_rev() { # <sp id>
	ctl get-rev sp --id "$1" --shard 00 | "$JQ" -r .revision
}

# sp_rev_num is sp_rev for arithmetic: it DIES on a read that failed or is not
# a number, since a count built on an empty baseline means nothing — sp_rev's
# empty output would make $((rev + 2)) a quiet 2.
sp_rev_num() { # <sp id>
	local rev
	rev=$(sp_rev "$1") || die "sp $1: reading its SpRev failed"
	case "$rev" in
	'' | *[!0-9]*) die "sp $1: its SpRev read back as '$rev'" ;;
	esac
	printf '%s' "$rev"
}

dn_rev() { ctl get-rev dn --id "$1" --shard 00 | "$JQ" -r .revision; }
cn_rev() { ctl get-rev cn --id "$1" --shard 00 | "$JQ" -r .revision; }
dn_free() { ctl get-dn --id "$1" | "$JQ" -r .free_ext_cnt; }
cn_free() { ctl get-cn --id "$1" | "$JQ" -r .free_ext_cnt; }
dn_err_epoch() { ctl get-dn --id "$1" | "$JQ" -r .err_epoch; }
cn_err_epoch() { ctl get-cn --id "$1" | "$JQ" -r .err_epoch; }

slice_json() { ctl get-slice --sp "$1" --id "$2"; }

# leg_epoch / side_epoch read one Leg's / Side's err_epoch out of a Slice.
leg_epoch() { # <sp> <slice> <leg id>
	slice_json "$1" "$2" | "$JQ" -r --arg l "$3" '
		[ (.meta_grp_list[]?, .data_grp_list[]?) | .leg_list[]?
		  | select((.leg_id | tostring) == $l) | .err_epoch ] | first // "none"'
}

side_epoch() { # <sp> <slice> <side id>
	slice_json "$1" "$2" | "$JQ" -r --arg s "$3" '
		[ (.meta_grp_list[]?, .data_grp_list[]?) | .leg_list[]? | .side_list[]?
		  | select((.side_id | tostring) == $s) | .err_epoch ] | first // "none"'
}

# nonzero_epochs counts the err_epoch fields of a workerctl reply that are NOT
# 0, at any depth — the "err_epoch 0 everywhere" form of case B step 8, which a
# spot check of three named objects cannot give. protojson renders uint64 as a
# JSON string, so the compare goes through tostring like every numeric one here.
nonzero_epochs() { # <json>
	jq_of "$1" '[.. | objects | select(has("err_epoch")) | .err_epoch]
		| map(select((. | tostring) != "0")) | length'
}

cntlr_field() { # <sp> <cntlr id> <field>
	ctl get-cntlr --sp "$1" --id "$2" | "$JQ" -r ".$3"
}

# sp_primary prints "<cntlr_id in decimal> <addr_port>" of the SP's primary.
# get-cntlr keys its map by common.IdKeyFmt ("%016x"), so the id is converted
# here rather than in awk: strtonum() is a gawk extension and the driver may
# well have mawk.
sp_primary() { # <sp>
	local line key addr
	line=$(ctl get-cntlr --sp "$1" | "$JQ" -r '
		to_entries[] | select(.value.primary) | "\(.key) \(.value.addr_port)"' |
		sed -n 1p)
	[ -n "$line" ] || return 1
	key=${line%% *}
	addr=${line##* }
	printf '%d %s\n' "$((16#$key))" "$addr"
}

# all_provisioned reports whether every side of a slice is provisioned.
all_provisioned() { # <sp> <slice>
	local got
	got=$(slice_json "$1" "$2" | "$JQ" -r '
		[ (.meta_grp_list[]?, .data_grp_list[]?) | .leg_list[]? | .side_list[]?
		  | .provisioned ] | all') || return 1
	[ "$got" = true ]
}

# slice_settled is true once the slice carries every mark the primary's
# report proves (dnv-worker.md AR15): each group's created flag, the slice's
# store_created and each leg's uuid, which the sp worker writes, raising
# SpRev each time, once the primary reports the group's mirror running, the
# slice's store up and the slots' UUIDs. A case that holds SpRev still waits
# for them before it reads its baseline.
SETTLED_JQ='(.store_created == true)
	and ([ (.meta_grp_list[]?, .data_grp_list[]?) | .created == true ] | all)
	and ([ (.meta_grp_list[]?, .data_grp_list[]?) | .leg_list[]?
	       | (.uuid // "") != "" ] | all)'
slice_settled() { # <sp> <slice>
	local got
	got=$(slice_json "$1" "$2" | "$JQ" -r "$SETTLED_JQ") || return 1
	[ "$got" = true ]
}

# sp_settled is slice_settled over every slice of a pool.
sp_settled() { # <sp>
	local got
	got=$(ctl get-sp --sp "$1" | "$JQ" -r "
		[ .slices[] | $SETTLED_JQ ] | (length > 0 and all)") || return 1
	[ "$got" = true ]
}

td_created() { # <sp> <td name>
	local got
	got=$(ctl get-td --sp "$1" --name "$2" | "$JQ" -r .created) || return 1
	[ "$got" = true ]
}

# td_created_or_die is td_created for a NEGATIVE. td_created answers "not
# created" to a failed read, which keeps a wait_until polling but would let
# assert_none_for pass on a dropped ssh; this one dies on it, as count_cmp
# does for the counts.
td_created_or_die() { # <sp> <td name>
	local got
	got=$(ctl get-td --sp "$1" --name "$2" | "$JQ" -r .created) ||
		die "td $2 of sp $1 could not be read: a read that failed is not \"not created\""
	[ "$got" = true ]
}

# first_side_provisioned prints the `provisioned` of the FIRST SyncupSide
# request one fake ever received for a side. It is the race-free evidence that
# etcd held provisioned = false when the side was created (architecture.md,
# Side provisioning protocol): the side itself flips to true within a round
# or two of fakes whose side lvols are ready at once.
first_side_provisioned() { # <agent> <side id>
	recsr "$(apath "$1")" \
		'select(.msg == "grpc server request")
		 | select((.method | split("/") | last) == "SyncupSide")
		 | select(has("data")) | .data
		 | select((.side_pointer.side_id | tostring) == $sid)
		 | (.side_conf.provisioned // false) | tostring' --arg sid "$2" | sed -n 1p
}

reaction_cnt() { # <kind>
	wcount 'select(.msg == "reaction applied") | select(.kind == $k)' --arg k "$1"
}

reaction_skip_cnt() { # <kind> <reason>
	wcount 'select(.msg == "reaction skipped") | select(.kind == $k and .reason == $r)' \
		--arg k "$1" --arg r "$2"
}

reaction_ge() { # <n> <kind>
	count_ge "$1" reaction_cnt "$2"
}

# reaction_epochs prints the server-clock epoch of every `reaction applied`
# record of one kind, over every worker log of the case, ascending. The n-th
# line is the n-th such reaction of the case, so a count baseline indexes
# straight into it. The stamps are CONVERTED before sorting: slog renders
# RFC3339Nano with a variable-length fraction, so ".05" would sort after ".1"
# as text.
reaction_epochs() { # <kind>
	local w t
	for w in "${SEEN_WORKERS[@]}"; do
		recsr "$(wpath "$w")" \
			'select(.msg == "reaction applied") | select(.kind == $k) | .time' \
			--arg k "$1"
	done | while read -r t; do
		if [ -n "$t" ]; then ts_epoch "$t"; fi
	done | sort -n
}

flip_cnt() { # <kind>
	wcount 'select(.msg == "flip applied") | select(.kind == $k)' --arg k "$1"
}

# flip_records prints "<side_id> <revision>" for every `flip applied
# kind=provisioned` record of one SP, over every worker log of the case, in log
# order. RW18 says several sides reported in one round MAY share one STM, and
# the coordinator logs ONE record per side it wrote — all carrying that STM's
# revision (worker/sprole.go) — so these records are what tells "two sides in
# one STM" apart from "one side flipped twice".
flip_records() { # <sp_id>
	local w
	for w in "${SEEN_WORKERS[@]}"; do
		recsr "$(wpath "$w")" \
			'select(.msg == "flip applied") | select(.kind == "provisioned")
			 | select((.sp_id | tostring) == $sp)
			 | "\(.side_id) \(.revision)"' --arg sp "$1" || return 1
	done
}

# flip_record_cnt counts flip_records' lines, and fails when any read did.
flip_record_cnt() { # <sp_id>
	local out
	out=$(flip_records "$1") || return 1
	printf '%s' "$out" | grep -c . || true
}

flip_records_gt() { # <n> <sp_id>
	count_gt "$1" flip_record_cnt "$2"
}

# info_reply_cnt counts one cn fake's SyncupCntlr replies and CheckCntlr
# sends that carry a CntlrInfo matching <filter>, a jq test over the reply. A
# round's send carries the info only when it changed (HL5), so both are
# counted. It fails when either read did.
info_reply_cnt() { # <agent> <filter> [jq args…]
	local agent=$1 filter="has(\"cntlr_info\") and ($2)" syncups checks
	shift 2
	syncups=$(replies "$agent" SyncupCntlr "$filter" "$@") || return 1
	checks=$(replies "$agent" CheckCntlr "$filter" "$@") || return 1
	printf '%s' $((syncups + checks))
}

# clone_source_reply_cnt counts one fake's SyncupCntlr and CheckCntlr replies
# that carry a clone's clone_id_to_source row and match <filter>, a jq test
# over the reply in which $c is the clone id as protojson keys the row.
clone_source_reply_cnt() { # <agent> <clone id> <filter>
	info_reply_cnt "$1" \
		"(.cntlr_info.clone_id_to_source // {} | has(\$c)) and ($3)" \
		--arg c "$2"
}

health_changed_cnt() { # <record> <reason>
	wcount 'select(.msg == "health changed") | select(.record == $rec and .reason == $rea)' \
		--arg rec "$1" --arg rea "$2"
}

# pool_term prints the term of a pool, its primary's primary_revision
# (architecture.md, Failover), or fails when the read did or the pool has no
# primary.
pool_term() { # <sp>
	local term
	term=$(ctl get-cntlr --sp "$1" | "$JQ" -r '
		[ .[] | select(.primary) | .primary_revision | tostring ]
		| first // empty') || return 1
	case "$term" in
	'' | 0 | *[!0-9]*) return 1 ;;
	esac
	printf '%s' "$term"
}

# fence_tail prints the end of a cntlr's host NQN of one term, the ids the
# fence names (architecture.md, Naming): ":<cntlr id>:<term>", each in
# common.IdKeyFmt. A fence filter matches the host NQN's end, so the suite
# spells neither the NQN prefix nor its kind.
fence_tail() { # <cntlr id> <term>
	printf ':%016x:%016x' "$1" "$2"
}

# SIDE_FENCE_JQ is the jq test that a logged SyncupSide request carries the
# fence of term $t of the cntlr whose host NQN ends in $h (fence_tail).
SIDE_FENCE_JQ='(.side_conf.fence.term | tostring) == $t
	and (.side_conf.fence.host_nqn // "" | endswith($h))'

# ---------------------------------------------------------------------------
# Case S — smoke (dnv-worker.md, Integration test plan, Cases)
# ---------------------------------------------------------------------------

w1_owns_everything() {
	refresh_owners w1
	local role table
	for role in dn cn sp; do
		table=$(owners_from "$role")
		[ "$(printf '%s\n' "$table" | awk 'NF' | wc -l | tr -d ' ')" -eq 256 ] || return 1
		[ "$(printf '%s\n' "$table" | awk 'NF { print $2 }' | sort -u)" = "w1" ] || return 1
	done
	return 0
}

case_smoke() {
	CASE=smoke

	# The case is specified for a single worker, so w2/w3 go away first and
	# come back at the end. w1 must own EVERY shard before anything is
	# written, or another (now dead) worker would be the owner of shard 00.
	stage 0 "reduce the fleet to w1 alone"
	stop_worker w2
	stop_worker w3
	wait_until "$WAIT_MEMBERSHIP" "w1 to own all 256 shards of every role" \
		w1_owns_everything

	stage 1 "cluster it-smoke, two DNs and two CNs"
	new_cluster smoke
	put_dn 1 8
	put_dn 2 8
	put_cn 1 64
	put_cn 2 64

	stage 2 "the node syncups and the CheckDn rounds"
	local dn_filter='(.revision | tostring) == "1"
		and ((.side_pointer_list // []) | length) == 0
		and ((.extent_size | tostring) == "67108864")'
	wait_until "$WAIT_SHORT" "dn0: SyncupDn revision 1" \
		req_ge 1 dn0 SyncupDn "$dn_filter"
	wait_until "$WAIT_SHORT" "dn1: SyncupDn revision 1" \
		req_ge 1 dn1 SyncupDn "$dn_filter"
	wait_until "$WAIT_SHORT" "cn0: SyncupCn revision 1" \
		req_ge 1 cn0 SyncupCn '(.revision | tostring) == "1"'
	wait_until "$WAIT_SHORT" "cn1: SyncupCn revision 1" \
		req_ge 1 cn1 SyncupCn '(.revision | tostring) == "1"'

	local before after show_infos tail_true
	before=$(reqs dn0 CheckDn)
	log "  counting CheckDn rounds on dn0 over 5s (now $before)"
	sleep 5
	after=$(reqs dn0 CheckDn)
	assert_ge $((after - before)) 3 "dn0: CheckDn rounds in 5s"
	# Every CheckDn carries show_info false (RW4 step 2); no round asks for
	# the info, a fresh stream's first reply carries it unasked (HL5). The
	# count below skips the first record and asserts every later round.
	# The read is a statement of its own, so a failed read stops the run:
	# piped straight into `grep -c … || true`, it would count 0 and pass
	# this negative on a dropped ssh.
	show_infos=$(recsr "$(apath dn0)" \
		'select(.msg == "grpc server recv")
		 | select((.method | split("/") | last) == "CheckDn")
		 | select(has("data")) | (.data.show_info // false) | tostring')
	tail_true=$(printf '%s\n' "$show_infos" | tail -n +2 | grep -c true || true)
	assert_eq "$tail_true" 0 "dn0: CheckDn rounds after the first with show_info true"

	stage 3 "put-sp sp0 with a metadata and a data group, a td and a subsystem"
	# The primary holds td0's lvol row back from the first report on, so the
	# created flip of stage 6 waits for the lever's release: the fake
	# reports a volume's lvols at once, as the cn agent builds them.
	set_behavior cn0 <<EOF
{"objects": {"cntlr 1:1": {"rows": {"td_id_to_volume.$((TD_ID)).slice_id_to_lvol.1":
  {"status": "PENDING", "details": "the lvol is being made"}}}}}
EOF
	ctl put-sp --name sp0 --id 1 --shard 00 --slots 0,1 --level 0 \
		--thresholds "$THRESHOLDS" --lwm "$LWM" \
		--cntlr 1:1:0:true --cntlr 2:2:1:false \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:2 \
		--leg 1:1:0 --leg 1:2:1 --leg 2:3:0 --leg 2:4:1 \
		--side 1:1:1 --side 2:2:2 --side 3:3:1 --side 4:4:2
	ctl put-td --sp sp0 --name td0 --id "$TD_ID" --size 10737418240
	ctl put-ss --sp sp0 --nqn "$NQN_PREFIX:ss0" --id "$SS_ID" \
		--ns "$NS_ID:1:$TD_ID"

	stage 4 "the SP fans out to both DNs and both CNs"
	wait_until "$WAIT_SYNCUP" "dn0: SyncupDn revision 2 with two side pointers" \
		req_ge 1 dn0 SyncupDn \
		'(.revision | tostring) == "2" and ((.side_pointer_list // []) | length) == 2'
	wait_until "$WAIT_SYNCUP" "dn1: SyncupDn revision 2 with two side pointers" \
		req_ge 1 dn1 SyncupDn \
		'(.revision | tostring) == "2" and ((.side_pointer_list // []) | length) == 2'
	# S1/S3 live on dn 1 (fake dn0), S2/S4 on dn 2 (fake dn1). A side is
	# its group's extents, ext_cnt: the metadata group's the slice geometry
	# gives, read from workerctl geometry at preflight, and the data group's
	# two. Every side carries the pool's fence (RW15): the term of the
	# planted primary, the revision put-sp wrote, and C1's host NQN of that
	# term. `tostring` takes the logged number and a protojson string alike.
	# Earlier replies with code 2 (a side reaching the DN before its SyncupDn
	# listed it) are tolerated by construction: only the final state is
	# asserted.
	local side_filter="(.side_pointer.side_id | tostring) == \$sid
		and ((.side_conf.provisioned // false) == false)
		and (.side_conf.grp_id | tostring) == \$grp
		and (.side_conf.ext_cnt | tostring) == \$ext
		and ((.side_conf.sp_level // \"SP_LEVEL_READWRITE\") == \"SP_LEVEL_READWRITE\")
		and $SIDE_FENCE_JQ"
	local sid grp ext dir
	for sid in 1 2 3 4; do
		grp=$(((sid + 1) / 2))
		ext=$META_EXT_CNT
		[ "$grp" = 1 ] || ext=2
		dir=$(dn_dir $((2 - sid % 2)))
		wait_until "$WAIT_SYNCUP" \
			"$dir: SyncupSide S$sid (group $grp, ext $ext, the fence of term 1)" \
			req_ge 1 "$dir" SyncupSide "$side_filter" --arg sid "$sid" \
			--arg grp "$grp" --arg ext "$ext" --arg t 1 \
			--arg h "$(fence_tail 1 1)"
	done
	# Every cntlr is sent the pool's term and the mirror layout of the
	# slice geometry: the metadata group's mirror is the store's metadata
	# region, the data group's the extents' data size (architecture.md,
	# Group on-leg layout).
	local cntlr_filter='(.id_to_slice | has("0000000000000001"))
		and (.term | tostring) == "1"
		and (.id_to_slice["0000000000000001"].meta_grp_list[0]
		     | (.ext_cnt | tostring) == $mext
		       and (.data_size | tostring) == $msize)
		and (.id_to_slice["0000000000000001"].data_grp_list[0]
		     | (.ext_cnt | tostring) == "2"
		       and (.data_size | tostring) == $dsize)
		and ((.td_list[0].td_id | tostring) == "16")
		and (.nqn_to_subsystem | has($nqn))'
	wait_until "$WAIT_SYNCUP" "cn0: SyncupCntlr, cntlr.primary true" \
		req_ge 1 cn0 SyncupCntlr "(.cntlr.primary == true) and $cntlr_filter" \
		--arg nqn "$NQN_PREFIX:ss0" --arg mext "$META_EXT_CNT" \
		--arg msize "$MD_SIZE" --arg dsize "$DATA_GRP_DATA_SIZE"
	wait_until "$WAIT_SYNCUP" "cn1: SyncupCntlr, cntlr.primary false" \
		req_ge 1 cn1 SyncupCntlr \
		"((.cntlr.primary // false) == false) and $cntlr_filter" \
		--arg nqn "$NQN_PREFIX:ss0" --arg mext "$META_EXT_CNT" \
		--arg msize "$MD_SIZE" --arg dsize "$DATA_GRP_DATA_SIZE"

	stage 5 "the provisioned flip (RW18)"
	wait_until "$WAIT_SHORT" "every side of slice 1 provisioned" \
		all_provisioned sp0 1
	# Once the sides are provisioned and confirm the fence, the primary is
	# relayed the confirmations of the four legs at its term (RW24), builds
	# the mirrors and the store, and the sp worker writes the marks its
	# report proves (AR15).
	wait_until "$WAIT_SHORT" "cn0: a SyncupCntlr relaying the four legs' fences" \
		req_ge 1 cn0 SyncupCntlr '(.cntlr.primary == true)
			and ([(.leg_id_to_fence // {})[]
			      | select((.term | tostring) == "1"
			               and (.host_nqn // "" | endswith($h)))]
			     | length) == 4' --arg h "$(fence_tail 1 1)"
	wait_until "$WAIT_SHORT" "slice 1 settled: groups and store created, leg uuids (AR15)" \
		slice_settled sp0 1
	local rev
	rev=$(sp_rev 1)
	assert_ge "$rev" 2 "SpRev after the provisioned flip"
	assert_ge "$(flip_cnt provisioned)" 1 "flip applied kind=provisioned records"
	wait_until "$WAIT_SHORT" "dn0: SyncupSide with provisioned true" \
		req_ge 1 dn0 SyncupSide '(.side_conf.provisioned // false) == true'
	wait_until "$WAIT_SHORT" "dn1: SyncupSide with provisioned true" \
		req_ge 1 dn1 SyncupSide '(.side_conf.provisioned // false) == true'
	wait_until "$WAIT_SHORT" "cn0: SyncupCntlr at the new revision" \
		req_ge 1 cn0 SyncupCntlr '(.revision | tostring) == $r' --arg r "$rev"
	wait_until "$WAIT_SHORT" "cn1: SyncupCntlr at the new revision" \
		req_ge 1 cn1 SyncupCntlr '(.revision | tostring) == $r' --arg r "$rev"

	stage 6 "the created flip (RW19), negative first"
	# td0's lvol row in slice 1 reads PENDING (stage 3's lever), and RW19
	# flips a volume only once its lvol row of every slice of the SP reads
	# OK, so nothing flips.
	assert_none_for 3 "td0 created while its lvol row reads PENDING" \
		td_created_or_die sp0 td0
	rev=$(sp_rev 1)
	clear_behavior cn0
	wait_until "$WAIT_SHORT" "td0 created true" td_created sp0 td0
	assert_ge "$(flip_cnt created)" 1 "flip applied kind=created records"
	assert_eq "$(sp_rev 1)" "$((rev + 1))" "SpRev bumped exactly once by the created flip"
	rev=$(sp_rev 1)
	assert_none_for 5 "a further SpRev bump (no flip loop)" \
		sp_rev_changed 1 "$rev"

	stage 7 "the Check* rounds of every object keep running"
	local a m b1 a1
	for a in dn0 dn1; do
		b1=$(reqs "$a" CheckSide)
		sleep 3
		a1=$(reqs "$a" CheckSide)
		assert_ge $((a1 - b1)) 1 "$a: CheckSide rounds in 3s"
	done
	for a in cn0 cn1; do
		m=CheckCntlr
		b1=$(reqs "$a" "$m")
		sleep 3
		a1=$(reqs "$a" "$m")
		assert_ge $((a1 - b1)) 1 "$a: $m rounds in 3s"
	done

	stage 8 "clean health and the capacity keys"
	assert_eq "$(dn_err_epoch 1)" 0 "dn 1 err_epoch"
	assert_eq "$(cn_err_epoch 1)" 0 "cn 1 err_epoch"
	assert_eq "$(ctl list-keys --prefix dn_capacity | wc -l | tr -d ' ')" 2 \
		"dn_capacity keys"
	assert_eq "$(ctl list-keys --prefix cn_capacity | wc -l | tr -d ' ')" 2 \
		"cn_capacity keys"

	stage 9 "restart w2 and w3"
	start_worker w2
	start_worker w3
	wait_registered w2
	wait_registered w3
	log "  waiting $((VOTE_GRACE + 2))s for the join to commit"
	sleep $((VOTE_GRACE + 2))
	assert_owners 50 w1 w2 w3
}

sp_rev_changed() { # <sp id> <old revision>
	[ "$(sp_rev "$1")" != "$2" ]
}

# ---------------------------------------------------------------------------
# Case A — revision (dnv-worker.md, Integration test plan, Cases)
# ---------------------------------------------------------------------------

case_revision() {
	CASE=revision

	stage 1 "bump-rev re-syncs the DN in place"
	new_cluster revision
	put_dn 1 8
	wait_until "$WAIT_SHORT" "dn0: SyncupDn revision 1" \
		req_ge 1 dn0 SyncupDn '(.revision | tostring) == "1"'
	ctl bump-rev dn --id 1 --shard 00
	wait_until "$WAIT_SHORT" "dn0: SyncupDn revision 2" \
		req_ge 1 dn0 SyncupDn '(.revision | tostring) == "2"'
	wait_until "$WAIT_SHORT" "dn0: CheckDn carrying revision 2" \
		req_ge 1 dn0 CheckDn '(.revision | tostring) == "2"'

	stage 2 "move-dn: a put, never a delete"
	local closes_before syncups_dn0
	closes_before=$(stream_closes dn0 CheckDn)
	syncups_dn0=$(reqs dn0 SyncupDn)
	ctl move-dn --id 1 --shard 00 --addr "$(dn_addr 2)"
	wait_until "$WAIT_SHORT" "dn1: SyncupDn revision 3 after the move" \
		req_ge 1 dn1 SyncupDn '(.revision | tostring) == "3"'
	wait_until "$WAIT_SHORT" "dn0: the CheckDn stream closed" \
		stream_closed_since dn0 CheckDn "$closes_before"
	assert_eq "$(reqs dn0 SyncupDn)" "$syncups_dn0" \
		"dn0: SyncupDn requests after the move (want none)"
	assert_eq "$(wcount 'select(.msg == "revision worker stopped") | select(.role == "dn")')" 0 \
		"revision worker stopped records for the dn role (a put is not a delete)"

	stage 3 "a stale agent revision is rejected and retried, never health"
	set_state_revision dn1 dn 9
	wait_until "$WAIT_SHORT" "two syncup rejected records at Error" \
		wcount_ge 2 'select(.msg == "syncup rejected")
			| select(.level == "ERROR") | select((.code | tostring) == "1")'
	assert_eq "$(dn_err_epoch 1)" 0 "dn 1 err_epoch while syncups are rejected"
	# The `rejects` baseline is only meaningful once the worker has seen a
	# CLEAN ROUND again. Polling the fake's STORED revision would re-read the
	# value this script itself writes one line below — true on the first poll,
	# with a rejected round possibly still in flight.
	#
	# The evidence is a CheckDn reply, NOT a SyncupDn one. Once the restore
	# puts the fake back at revision 3, the round's reply matches the desired
	# revision and carries code 0, so RW4 step 5's re-sync condition
	# (`code != 0` OR `reply.revision != desired.revision`) is false and the
	# worker correctly issues NO further SyncupDn at all. Waiting for a syncup
	# reply here can therefore never succeed — which is exactly how this
	# assertion first failed.
	local accept_filter clean_before rejects
	accept_filter='((.agent_reply.code // 0) | tostring) == "0"
		and ((.revision // 0) | tostring) == "3"'
	clean_before=$(replies dn1 CheckDn "$accept_filter")
	set_state_revision dn1 dn 3
	wait_until "$WAIT_SHORT" "dn1 to serve a clean CheckDn round at revision 3" \
		reply_gt "$clean_before" dn1 CheckDn "$accept_filter"
	assert_eq "$(state_revision dn1 dn)" 3 \
		"dn1's stored revision after the clean round"
	rejects=$(wcount 'select(.msg == "syncup rejected")')
	assert_none_for 3 "further syncup rejections after the restore" \
		wcount_gt "$rejects" 'select(.msg == "syncup rejected")'

	stage 4 "an unknown-object reply re-issues the syncup for ever"
	put_cn 1 64
	wait_until "$WAIT_SHORT" "cn0: SyncupCn revision 1" \
		req_ge 1 cn0 SyncupCn '(.revision | tostring) == "1"'
	local cn_before
	set_behavior cn0 <<'EOF'
{"objects": {"cn": {"reply_code": 2}}}
EOF
	cn_before=$(reqs cn0 SyncupCn)
	sleep 5
	assert_ge $(($(reqs cn0 SyncupCn) - cn_before)) 3 \
		"cn0: SyncupCn re-issues in 5s while the reply code is 2"
	assert_eq "$(cn_err_epoch 1)" 0 "cn 1 err_epoch while replies carry code 2"
	# "clear ⇒ stops" needs evidence that the worker saw a CLEAN ROUND after
	# the clear. Two things it is NOT:
	#
	#   * the fake's stored revision — already 1 before the code was injected,
	#     and a forced non-zero code SUPPRESSES the apply (agentfake's
	#     gateSyncupLocked), so that predicate is constant for the whole step;
	#   * a SyncupCn reply with code 0 — once the code is cleared, the CheckCn
	#     reply carries code 0 at the desired revision, so RW4 step 5's re-sync
	#     condition is false and the worker correctly issues NO further
	#     SyncupCn. Waiting for one can never succeed (as case A step 3 also
	#     found).
	#
	# The evidence is a clean CheckCn round at the desired revision.
	local clean_filter clean_before
	clean_filter='((.agent_reply.code // 0) | tostring) == "0"
		and ((.revision // 0) | tostring) == "1"'
	clean_before=$(replies cn0 CheckCn "$clean_filter")
	clear_behavior cn0
	wait_until "$WAIT_SHORT" "cn0 to serve a clean CheckCn round" \
		reply_gt "$clean_before" cn0 CheckCn "$clean_filter"
	cn_before=$(reqs cn0 SyncupCn)
	assert_none_for 3 "further SyncupCn after the code is cleared" \
		reqs_gt "$cn_before" cn0 SyncupCn

	stage 5 "del-rev stops the revision worker"
	local dn1_checks
	closes_before=$(stream_closes dn1 CheckDn)
	ctl del-rev dn --id 1 --shard 00
	wait_until "$WAIT_SHORT" "revision worker stopped for the dn role" \
		wcount_ge 1 'select(.msg == "revision worker stopped") | select(.role == "dn")'
	wait_until "$WAIT_SHORT" "dn1: the CheckDn stream closed" \
		stream_closed_since dn1 CheckDn "$closes_before"
	dn1_checks=$(reqs dn1 CheckDn)
	assert_none_for 3 "further CheckDn rounds at dn1 after the delete" \
		reqs_gt "$dn1_checks" dn1 CheckDn

	stage 6 "bump-rev on an SP re-fans every child"
	# dn 1's rev key is gone and its DnConf still owns dn1's endpoint, so the
	# SP's side goes on a THIRD node: dn 3 at the fake dn2, which keeps the
	# suite's dn_id <-> fake mapping intact (a DN 2 would have to go either on
	# dn2, breaking that mapping, or on dn1, whose endpoint dn 1's DnConf owns).
	put_dn 3 8
	ctl put-sp --name sp0 --id 1 --shard 00 --slots 0,1 --level 0 \
		--thresholds "$THRESHOLDS" --lwm "$LWM" \
		--cntlr 1:1:0:true \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:1 \
		--leg 1:1:0 --leg 2:2:0 \
		--side 1:1:3 --side 2:2:3
	wait_until "$WAIT_SYNCUP" "dn2: SyncupSide at revision 1" \
		req_ge 1 dn2 SyncupSide '(.revision | tostring) == "1"'
	# The primary is sent its pool once the fence round holds the sides'
	# confirmations (RW14, RW24), by when the sides' provisioned flips may
	# have raised SpRev past 1: its first syncup carries whichever revision
	# then stands.
	wait_until "$WAIT_SYNCUP" "cn0: a SyncupCntlr of C1" \
		req_ge 1 cn0 SyncupCntlr '(.cntlr_pointer.cntlr_id | tostring) == "1"'
	# The provisioned flips and the marks of AR15 raise SpRev too: the bump
	# comes once they are written, so that it is the revision the children
	# are sent last.
	wait_until "$WAIT_SYNCUP" "every side of slice 1 provisioned" \
		all_provisioned sp0 1
	wait_until "$WAIT_SYNCUP" "slice 1 settled (AR15)" slice_settled sp0 1
	local out newrev
	out=$(ctl bump-rev sp --id 1 --shard 00)
	newrev=$(jq_of "$out" .revision)
	wait_until "$WAIT_SHORT" "dn2: SyncupSide at revision $newrev" \
		req_ge 1 dn2 SyncupSide '(.revision | tostring) == $r' --arg r "$newrev"
	wait_until "$WAIT_SHORT" "cn0: SyncupCntlr at revision $newrev" \
		req_ge 1 cn0 SyncupCntlr '(.revision | tostring) == $r' --arg r "$newrev"
	wait_until "$WAIT_SHORT" "dn2: CheckSide following to revision $newrev" \
		req_ge 1 dn2 CheckSide '(.revision | tostring) == $r' --arg r "$newrev"
}

stream_closed_since() { # <agent> <method> <count before>
	count_gt "$3" stream_closes "$1" "$2"
}

wcount_gt() { # <n> <filter> [jq args…]
	local n=$1
	shift
	count_gt "$n" wcount "$@"
}

reqs_gt() { # <n> <agent> <method> [<filter>] [jq args…]
	local n=$1
	shift
	count_gt "$n" reqs "$@"
}

# ---------------------------------------------------------------------------
# Case B — health (dnv-worker.md, Integration test plan, Cases)
# ---------------------------------------------------------------------------

dn_err_epoch_set() { [ "$(dn_err_epoch "$1")" != 0 ]; }
dn_err_epoch_clear() { [ "$(dn_err_epoch "$1")" = 0 ]; }
leg_epoch_set() { [ "$(leg_epoch "$1" "$2" "$3")" != 0 ]; }
leg_epoch_clear() { [ "$(leg_epoch "$1" "$2" "$3")" = 0 ]; }
side_epoch_set() { [ "$(side_epoch "$1" "$2" "$3")" != 0 ]; }
side_epoch_clear() { [ "$(side_epoch "$1" "$2" "$3")" = 0 ]; }
cntlr_epoch_set() { [ "$(cntlr_field "$1" "$2" err_epoch)" != 0 ]; }
cntlr_epoch_clear() { [ "$(cntlr_field "$1" "$2" err_epoch)" = 0 ]; }

dn_capacity_key() { ctl list-keys --prefix dn_capacity; }

# dn_capacity_gone is MD4's presence rule as HL1 applies it: the capacity key
# is deleted in the STM that sets err_epoch. A `list-keys` that FAILED (a
# dropped ssh, a busy etcd) prints nothing either, and `-z` cannot tell the
# two apart: the exit status is checked first, so a failed read leaves the
# poll running instead of satisfying it.
dn_capacity_gone() {
	local out
	out=$(dn_capacity_key) || return 1
	[ -z "$out" ]
}
dn_capacity_is() { [ "$(dn_capacity_key)" = "$1" ]; }

case_health() {
	CASE=health

	stage 1 "cluster it-health, one DN and one CN"
	new_cluster health
	put_dn 1 8
	put_cn 1 64
	wait_until "$WAIT_SHORT" "dn0: SyncupDn revision 1" \
		req_ge 1 dn0 SyncupDn '(.revision | tostring) == "1"'
	wait_until "$WAIT_SHORT" "cn0: SyncupCn revision 1" \
		req_ge 1 cn0 SyncupCn '(.revision | tostring) == "1"'
	# The DN's first verdict is clean — its first syncup's reply, since a
	# fake that holds nothing answers the first round as unknown — and its
	# monitor has written nothing yet: the record of that write says
	# initial, not recovered (dnv-worker.md, Log records).
	wait_until "$WAIT_SHORT" "health changed record=dn reason=initial" \
		count_ge 1 health_changed_cnt dn initial
	local capkey
	capkey=$(dn_capacity_key)
	[ -n "$capkey" ] || die "the dn_capacity key is missing"
	assert_eq "$(ctl list-keys --prefix cn_capacity | wc -l | tr -d ' ')" 1 \
		"cn_capacity keys"

	stage 2 "an ERROR row sets err_epoch and drops the capacity key"
	set_behavior dn0 <<'EOF'
{"objects": {"dn": {"rows": {"disk_info": {"status": "ERROR", "details": "io"}}}}}
EOF
	wait_until "$WAIT_SHORT" "dn 1 err_epoch set" dn_err_epoch_set 1
	wait_until "$WAIT_SHORT" "the dn_capacity key to disappear" dn_capacity_gone
	assert_ge "$(health_changed_cnt dn error_row)" 1 \
		"health changed record=dn reason=error_row"

	stage 3 "clearing the row restores err_epoch and the capacity key"
	local dn_recov
	dn_recov=$(health_changed_cnt dn recovered)
	clear_behavior dn0
	wait_until "$WAIT_SHORT" "dn 1 err_epoch cleared" dn_err_epoch_clear 1
	wait_until "$WAIT_SHORT" "the dn_capacity key to come back unchanged" \
		dn_capacity_is "$capkey"
	assert_ge "$(health_changed_cnt dn recovered)" $((dn_recov + 1)) \
		"health changed record=dn reason=recovered"

	stage 4 "a hung agent is unreachable, and recovers"
	local closes
	closes=$(stream_closes dn0 CheckDn)
	set_behavior dn0 <<'EOF'
{"objects": {"dn": {"hang": true}}}
EOF
	wait_until "$WAIT_SHORT" "dn 1 err_epoch set by the missed reply" \
		dn_err_epoch_set 1
	assert_ge "$(health_changed_cnt dn unreachable)" 1 \
		"health changed record=dn reason=unreachable"
	sleep 3
	assert_ge $(($(stream_closes dn0 CheckDn) - closes)) 2 \
		"dn0: CheckDn stream closes while hanging"
	clear_behavior dn0
	wait_until "$WAIT_SHORT" "dn 1 err_epoch cleared after the hang" \
		dn_err_epoch_clear 1

	stage 5 "a killed and restarted fake replies with its stored revision"
	sig_dir dn0 KILL
	wait_gone dn0 "$WAIT_SHORT"
	wait_until "$WAIT_SHORT" "dn 1 err_epoch set after the kill" dn_err_epoch_set 1
	local syncups
	syncups=$(reqs dn0 SyncupDn)
	start_fake dn dn0 "$(dn_addr 1)"
	wait_until "$WAIT_SHORT" "dn 1 err_epoch cleared after the restart" \
		dn_err_epoch_clear 1
	assert_none_for 3 "a re-sync of the restarted fake (its revision is intact)" \
		reqs_gt "$syncups" dn0 SyncupDn

	stage 6 "PROVISIONING does not set err_epoch (HL1)"
	set_behavior dn0 <<'EOF'
{"objects": {"dn": {"rows": {"lvstore_info": {"status": "PROVISIONING"}}}}}
EOF
	assert_none_for 3 "err_epoch set by a PROVISIONING row" dn_err_epoch_set 1
	assert_eq "$(dn_capacity_key)" "$capkey" "the dn_capacity key under PROVISIONING"

	stage 7 "a plain ERROR store row sets err_epoch"
	set_behavior dn0 <<'EOF'
{"objects": {"dn": {"rows": {"lvstore_info": {"status": "ERROR",
  "details": "the store does not load"}}}}}
EOF
	wait_until "$WAIT_SHORT" "dn 1 err_epoch set by the store row" dn_err_epoch_set 1
	clear_behavior dn0
	wait_until "$WAIT_SHORT" "dn 1 err_epoch cleared again" dn_err_epoch_clear 1

	stage 8 "the SP object table: cntlr, leg and side err_epochs"
	# The thresholds are deliberately NOT the suite's reaction values here: this
	# case injects the very ERROR rows case D uses as reaction triggers, and
	# an AR5 failover or an AR8 repair would bump SpRev — which step 8 asserts
	# never happens ("health never bumps"). Case D is where the small
	# thresholds belong.
	put_dn 2 8
	put_cn 2 64
	ctl put-sp --name sp0 --id 1 --shard 00 --slots 0,1 --level 0 \
		--thresholds 3600,3600,3600,3600 --lwm "$LWM" \
		--cntlr 1:1:0:true --cntlr 2:2:1:false \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:2 \
		--leg 1:1:0 --leg 1:2:1 --leg 2:3:0 --leg 2:4:1 \
		--side 1:1:1 --side 2:2:2 --side 3:3:1 --side 4:4:2
	wait_until "$WAIT_SYNCUP" "every side of slice 1 provisioned" \
		all_provisioned sp0 1
	# "a clean state" is EVERY err_epoch of the snapshot, at any depth (the
	# slice's groups, legs and sides) plus every cntlr's — not the
	# three objects the injections below happen to touch.
	assert_eq "$(nonzero_epochs "$(slice_json sp0 1)")" 0 \
		"slice 1: non-zero err_epochs before the injections"
	assert_eq "$(nonzero_epochs "$(ctl get-cntlr --sp sp0)")" 0 \
		"cntlrs: non-zero err_epochs before the injections"
	wait_until "$WAIT_SHORT" "slice 1 settled (AR15)" slice_settled sp0 1
	local sprev
	sprev=$(sp_rev 1)

	log "  8a: the PRIMARY's leg row sets Leg.err_epoch"
	set_behavior cn0 <<'EOF'
{"objects": {"cntlr 1:1": {"rows": {"leg_id_to_leg.1":
  {"status": "ERROR", "details": "the leg controller failed"}}}}}
EOF
	wait_until "$WAIT_SHORT" "L1 err_epoch set" leg_epoch_set sp0 1 1
	assert_ge "$(health_changed_cnt leg error_row)" 1 \
		"health changed record=leg reason=error_row"
	clear_behavior cn0
	wait_until "$WAIT_SHORT" "L1 err_epoch cleared" leg_epoch_clear sp0 1 1

	log "  8b: a STANDBY holds no leg: a leg row planted on it sets nothing"
	set_behavior cn1 <<'EOF'
{"objects": {"cntlr 1:2": {"rows": {"leg_id_to_leg.1":
  {"status": "ERROR", "details": "standby leg"}}}}}
EOF
	assert_none_for 3 "L1 err_epoch set by a row planted on a standby" \
		leg_epoch_set sp0 1 1
	clear_behavior cn1

	log "  8c: the side's own rows set Side.err_epoch"
	set_behavior dn0 <<'EOF'
{"objects": {"side 1:1:1": {"rows": {"side_info":
  {"status": "ERROR", "details": "the side lvol is gone"}}}}}
EOF
	wait_until "$WAIT_SHORT" "S1 err_epoch set" side_epoch_set sp0 1 1
	assert_ge "$(health_changed_cnt side error_row)" 1 \
		"health changed record=side reason=error_row"
	clear_behavior dn0
	wait_until "$WAIT_SHORT" "S1 err_epoch cleared" side_epoch_clear sp0 1 1
	set_behavior dn0 <<'EOF'
{"objects": {"side 1:1:1": {"hang": true}}}
EOF
	wait_until "$WAIT_SHORT" "S1 err_epoch set by the hang" side_epoch_set sp0 1 1
	assert_ge "$(health_changed_cnt side unreachable)" 1 \
		"health changed record=side reason=unreachable"
	clear_behavior dn0
	wait_until "$WAIT_SHORT" "S1 err_epoch cleared after the hang" \
		side_epoch_clear sp0 1 1

	log "  8d: a non-leg CntlrInfo row sets Cntlr.err_epoch"
	set_behavior cn0 <<'EOF'
{"objects": {"cntlr 1:1": {"rows": {"slice_id_to_concat.1":
  {"status": "ERROR", "details": "concat gone"}}}}}
EOF
	wait_until "$WAIT_SHORT" "C1 err_epoch set" cntlr_epoch_set sp0 1
	assert_ge "$(health_changed_cnt cntlr error_row)" 1 \
		"health changed record=cntlr reason=error_row"
	clear_behavior cn0
	wait_until "$WAIT_SHORT" "C1 err_epoch cleared" cntlr_epoch_clear sp0 1

	log "  8e: none of it bumped SpRev (HL3)"
	assert_eq "$(sp_rev 1)" "$sprev" "SpRev after every health transition"
}

# ---------------------------------------------------------------------------
# Case C — bitmap (dnv-worker.md, Integration test plan, Cases)
# ---------------------------------------------------------------------------

case_bitmap() {
	CASE=bitmap

	stage 1 "an SP with a metadata and a data group on two DNs, and a td"
	new_cluster bitmap
	put_dn 1 8
	put_dn 2 8
	put_cn 1 64
	put_cn 2 64
	ctl put-sp --name sp0 --id 1 --shard 00 --slots 0,1 --level 0 \
		--thresholds "$THRESHOLDS" --lwm "$LWM" \
		--cntlr 1:1:0:true --cntlr 2:2:1:false \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:2 \
		--leg 1:1:0 --leg 1:2:1 --leg 2:3:0 --leg 2:4:1 \
		--side 1:1:1 --side 2:2:2 --side 3:3:1 --side 4:4:2
	ctl put-td --sp sp0 --name td0 --id "$TD_ID" --size 10737418240
	wait_until "$WAIT_SYNCUP" "every side of slice 1 provisioned" \
		all_provisioned sp0 1
	wait_until "$WAIT_SHORT" "slice 1 settled (AR15)" slice_settled sp0 1
	wait_until "$WAIT_SHORT" "td0 created true" td_created sp0 td0

	stage 2 "a rejected SyncupSide is re-driven by the CheckSide reply's code (RW4 step 5)"
	# S4, leg 4's side on dn 2 (fake dn1), refuses its syncups and answers
	# its rounds with the same code: the round's code re-drives the syncup
	# at the same revision until the side applies it.
	set_behavior dn1 <<'EOF'
{"objects": {"side 1:4:4": {"reply_code": 1}}}
EOF
	ctl bump-rev sp --id 1 --shard 00 >/dev/null
	local rev
	rev=$(sp_rev_num 1)
	wait_until "$WAIT_SHORT" "dn1: two syncup results of S4 at the same revision" \
		wcount_ge 2 'select(.msg == "syncup result")
			| select((.revision | tostring) == $r)
			| select((.side_pointer.side_id // 0 | tostring) == "4")' --arg r "$rev"
	clear_behavior dn1
	# The round's reply, at the code the lever no longer forces and at the
	# revision the side still holds, re-drives the SyncupSide, which the side
	# now applies; a round at the desired revision asks for no further one.
	wait_until "$WAIT_SHORT" "dn1: an accepted SyncupSide reply of S4 at revision $rev" \
		side_reply_ge 1 dn1 SyncupSide 4 \
		'(.revision | tostring) == $r and ((.agent_reply.code // 0) == 0)
		 and (.side_info.side_info.status // "") == "RES_STATUS_OK"' --arg r "$rev"
	local s4_syncups
	s4_syncups=$(reqs dn1 SyncupSide '(.side_pointer.side_id | tostring) == "4"')
	assert_none_for 3 "a further SyncupSide of S4 once it applied revision $rev" \
		reqs_gt "$s4_syncups" dn1 SyncupSide '(.side_pointer.side_id | tostring) == "4"'
}

# ---------------------------------------------------------------------------
# Case D — reaction (dnv-worker.md, Integration test plan, Cases)
# ---------------------------------------------------------------------------

cntlr_is_primary() { [ "$(cntlr_field "$1" "$2" primary)" = true ]; }
cntlr_not_primary() { [ "$(cntlr_field "$1" "$2" primary)" = false ]; }
# cntlr_settled is the stored half of HL2's settle: `settling` false. get-cntlr
# prints protojson with unpopulated fields, so a settled cntlr reads a literal
# false rather than a missing key.
cntlr_settled() { [ "$(cntlr_field "$1" "$2" settling)" = false ]; }

# settled_cnt counts the `cntlr settled` records (dnv-worker.md, Log records)
# of one cntlr — the worker's own statement that it observed the cntlr clean
# as primary, its stack built, at the revision it drives (HL2). The sp_id and
# the pointer's cntlr_id are JSON numbers in the worker log, hence tostring.
settled_cnt() { # <sp id> <cntlr id>
	wcount 'select(.msg == "cntlr settled")
		| select((.sp_id | tostring) == $sp
			and (.cntlr_pointer.cntlr_id | tostring) == $c)' \
		--arg sp "$1" --arg c "$2"
}

settled_ge() { # <sp id> <cntlr id> <n>
	count_ge "$3" settled_cnt "$1" "$2"
}

# cntlr_gone is case D step 3's "C1 gone from cntlr_id_list". It reads the
# LIST rather than probing the Cntlr key: `! ctl get-cntlr …` cannot tell
# "the key is not there" from "the read failed", so a dropped ssh would report
# the cntlr gone and the poll would end on it.
cntlr_gone() { # <sp> <cntlr id>
	local ids
	ids=$(ctl get-sp --sp "$1" | "$JQ" -r '.sp_conf.cntlr_id_list[]?') || return 1
	[ "$(printf '%s\n' "$ids" | grep -cx "$2" || true)" = 0 ]
}

# grp_count / last_grp address the groups of one slice by kind and position.
grp_count() { # <sp> <slice> <meta|data>
	slice_json "$1" "$2" | "$JQ" -r "(.${3}_grp_list // []) | length"
}

grp_count_is() { [ "$(grp_count "$1" "$2" "$3")" = "$4" ]; }

last_grp() { # <sp> <slice> <meta|data>  -> the newest group as JSON
	slice_json "$1" "$2" | "$JQ" -c ".${3}_grp_list | last"
}

# active_legs prints "<leg_id> <side_id> <addr_port>" for a group's leg_list.
active_legs() { # <sp> <slice> <meta|data> <grp id>
	slice_json "$1" "$2" | "$JQ" -r --arg g "$4" "
		.${3}_grp_list[] | select((.grp_id | tostring) == \$g) | .leg_list[]
		| \"\\(.leg_id) \\(.side_list[0].side_id) \\(.side_list[0].addr_port)\""
}

# grp_rep_name prints the rep_name of one group of a slice: the name of its
# repair, empty while it has none (architecture.md, Repairs). A failed read
# fails it, so every caller assigns its answer first, where set -e stops the
# run: inside another command's arguments the failure would be lost and
# read as "no repair".
grp_rep_name() { # <sp> <slice> <meta|data> <grp id>
	local slice
	slice=$(slice_json "$1" "$2") || return 1
	"$JQ" -r --arg g "$4" "
		[ .${3}_grp_list[] | select((.grp_id | tostring) == \$g)
		  | (.rep_name // \"\") ] | first // \"\"" <<<"$slice"
}

# repair_rec_cnt counts the `reaction applied` records of one kind of leg
# repair (dnv-worker.md AR8) that name the repair <rep name> and pass the jq
# test <filter>, over every worker log of the case.
repair_rec_cnt() { # <kind> <rep name> <filter>
	wcount "select(.msg == \"reaction applied\")
		| select(.kind == \$k and .rep_name == \$r) | select($3)" \
		--arg k "$1" --arg r "$2"
}

repair_rec_ge() { # <n> <kind> <rep name> <filter>
	local n=$1
	shift
	count_ge "$n" repair_rec_cnt "$@"
}

repair_waits_cnt() { # <rep name> <waits text>
	wcount 'select(.msg == "repair waits") | select(.rep_name == $r and .waits == $w)' \
		--arg r "$1" --arg w "$2"
}

# primary_levers writes the levers of one cntlr on the fake that hosts it:
# <members>, a list of JSON members of the cntlr's object (dnv-worker.md,
# Integration test plan, The fake agent). A behavior file replaces every
# lever of its fake, so each write names all the cntlr's levers.
primary_levers() { # <cn dir> <sp id> <cntlr id> <members>
	set_behavior "$1" <<EOF
{"objects": {"cntlr $2:$3": {$4}}}
EOF
}

# store_used is the lever member that sets the data clusters in use of slice
# 1's store, which AR6 reads from the primary's typed store fields.
store_used() { # <used clusters>
	printf '"stores": {"1": {"used_clusters": %d}}' "$1"
}

# slot_out is the lever member that holds one leg OUT of its group's mirror
# on the primary, as the mirror does with a leg whose IO failed: the slot's
# state is what HL2 stamps the leg's err_epoch from.
slot_out() { # <grp id> <leg id>
	printf '"mirrors": {"%d": {"slots": {"%d": {"state": "OUT", "fail_reason": "WRITE_ERROR"}}}}' \
		"$1" "$2"
}

# hold_sides makes one disk node's fake report every row PROVISIONING, its
# `default` lever: a side lvol it is asked for is never ready, so the sp
# worker never flips the side provisioned (RW18) and the primary attaches no
# leg of it. Its sides already provisioned stay so, since a flip never goes
# back, and no PROVISIONING row sets a health epoch (HL1, HL2).
hold_sides() { # <dn dir>
	set_behavior "$1" <<'EOF'
{"default": {"status": "PROVISIONING", "details": "the side lvol is being made"}}
EOF
}

# store_total_is succeeds once a primary's fake reports slice 1's store
# counting <clusters> data clusters (StoreInfo.total_data_clusters): the
# data groups whose mirror runs.
store_total_is() { # <cn dir> <clusters>
	count_ge 1 info_reply_cnt "$1" \
		'(.cntlr_info.slice_id_to_store_info["1"].total_data_clusters
		  | tostring) == $n' --arg n "$2"
}

# md_low_cnt counts the `store metadata pages low` records (dnv-worker.md
# AR6) that name slice 1 of the SP <sp id>.
md_low_cnt() { # <sp id>
	wcount 'select(.msg == "store metadata pages low")
		| select((.sp_id | tostring) == $sp)
		| select((.slice_ids // []) | map(tostring) | index("1"))' \
		--arg sp "$1"
}

case_reaction() {
	CASE=reaction

	stage 1 "the reaction fixture: four DNs, three CNs, sp0 with td0 and ss0"
	new_cluster reaction --dn-batch 16 --cn-batch 16
	local i
	for i in 1 2 3 4; do put_dn "$i" 8; done
	for i in 1 2 3; do put_cn "$i" 64; done
	ctl put-sp --name sp0 --id 1 --shard 00 --slots 0,1,2 --level 0 \
		--thresholds "$THRESHOLDS" --lwm "$LWM" \
		--cntlr 1:1:0:true --cntlr 2:2:1:false \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:2 \
		--leg 1:1:0 --leg 1:2:1 --leg 2:3:0 --leg 2:4:1 \
		--side 1:1:1 --side 2:2:2 --side 3:3:1 --side 4:4:2
	ctl put-td --sp sp0 --name td0 --id "$TD_ID" --size 10737418240
	ctl put-ss --sp sp0 --nqn "$NQN_PREFIX:ss0" --id "$SS_ID" --ns "$NS_ID:1:$TD_ID"
	local cdc_key
	cdc_key=$(ctl list-keys --prefix cdc | sed -n 1p)
	[ -n "$cdc_key" ] || die "no CdcEntry key after put-ss"
	wait_until "$WAIT_SYNCUP" "every side of slice 1 provisioned" \
		all_provisioned sp0 1
	wait_until "$WAIT_SHORT" "td0 created true" td_created sp0 td0
	wait_until "$WAIT_SHORT" "slice 1 settled (AR15)" slice_settled sp0 1
	local sprev
	sprev=$(sp_rev 1)
	log "  SpRev after the fixture: $sprev"

	stage 2 "AR5 failover: the primary's own row fails it"
	# Step 3's AR7 replacement hangs off the SAME err_epoch this step stamps:
	# worker/reaction.go's replaceTarget wants only !disabled, err_epoch +
	# cntlr_unhealthy (4 s) reached, !primary and this coordinator's own
	# unhealthy verdict on the cntlr (dnv-worker.md AR10), which C1's ERROR row
	# keeps giving; model.Failover flips Primary
	# and leaves ErrEpoch alone; and cn 3 has had a budget for the pool's
	# footprint since step 1. So the replacement lands ~2 s after the failover
	# — while this step is still polling — and every baseline step 3 compares
	# against has to be sampled HERE, before the ERROR row exists.
	#
	# `set-free cn 1 64` moves up for the same reason: cn 1 has to be healthy
	# and allocatable BEFORE the replacement runs, or what excluded it from the
	# pick was an empty budget and not AR7's black list of the old cntlr's
	# endpoint — which is the whole point of step 3.
	ctl set-free cn --id 1 --free-ext 64
	local failovers next_id replaces
	local cn1_free_before cn3_free_before cn3_rev_before
	failovers=$(reaction_cnt failover)
	next_id=$(ctl get-sp --sp sp0 | "$JQ" -r .sp_conf.next_id)
	replaces=$(reaction_cnt replace_cntlr)
	cn1_free_before=$(cn_free 1)
	cn3_free_before=$(cn_free 3)
	cn3_rev_before=$(cn_rev 3)
	assert_eq "$cn1_free_before" 64 "cn 1 free_ext_cnt before the failing row"
	# put-sp creates C1 settling (HL2) and a settling primary is held to
	# cntlr_unhealthy, not primary_unhealthy (AR5). Its first clean reply as
	# primary settled it during step 1; this step times the SETTLED threshold,
	# so it says so before the row lands. Step 12 is the settling one.
	wait_until "$WAIT_SHORT" "C1 settled (settling false)" cntlr_settled sp0 1
	set_behavior cn0 <<EOF
{"objects": {"cntlr 1:1": {"rows": {"ss_id_to_subsystem.$((SS_ID))":
  {"status": "ERROR", "details": "subsystem gone"}}}}}
EOF
	wait_until "$WAIT_SHORT" "C1 err_epoch set" cntlr_epoch_set sp0 1
	# A failed read meets that wait too (an empty read is not 0), so this
	# read can be the first one that answered, before the worker stamped the
	# epoch. A 0 would put the threshold below in 1970 and pass any failover,
	# so it dies here like a read that is not a number at all.
	local c1_epoch
	c1_epoch=$(cntlr_field sp0 1 err_epoch)
	case "$c1_epoch" in
	'' | 0 | *[!0-9]*) die "C1's err_epoch read back as '$c1_epoch'" ;;
	esac
	wait_until $((2 + WAIT_SHORT)) "reaction applied kind=failover" \
		reaction_ge $((failovers + 1)) failover
	# "Not before the 2s primary threshold" is asserted against the epoch the
	# worker itself stamped, not by a live negative: err_epoch is whole
	# seconds, so a correct failover can land as early as 1s after the row
	# does, while a worker that ignored the threshold would fail over only a
	# round or two after it — no window timed from the row's landing tells
	# the two apart. AR5 fires once now - err_epoch >= primary_unhealthy on
	# the server's clock, the clock the record's own stamp comes from.
	local failover_at
	failover_at=$(reaction_epochs failover | sed -n "$((failovers + 1))p")
	[ -n "$failover_at" ] || die "no failover record to time"
	ts_ge "$failover_at" $((c1_epoch + 2)) ||
		die "the failover ran at $failover_at, before C1's err_epoch $c1_epoch + the 2s primary threshold"
	wait_until "$WAIT_SHORT" "C2 primary true" cntlr_is_primary sp0 2
	# C1 is no longer primary. The replacement above hangs off the same
	# err_epoch, cntlr_unhealthy - primary_unhealthy = 2 s after the
	# failover, so by the time these polls return it may already have
	# deleted C1's record — a C1 that AR7 replaced is as demoted as one that
	# reads primary false, and only a record gone with no replacement is a
	# failure (the settle write that follows a failover can race this read).
	local c1_primary
	c1_primary=$(cntlr_field sp0 1 primary 2>/dev/null || true)
	if [ -z "$c1_primary" ]; then
		reaction_ge $((replaces + 1)) replace_cntlr ||
			die "C1's record is gone and no replace_cntlr reaction was applied"
		log "  C1 already replaced (AR7) when read: demoted"
	else
		assert_eq "$c1_primary" false "C1 primary after the failover"
	fi
	# The pool's term is the failover's revision, C2's primary_revision
	# (architecture.md, Failover): the sides are sent its fence, C2's host
	# NQN of that term, and C2 its promotion at that term.
	local term
	term=$(pool_term sp0) || die "sp0 has no term after the failover"
	wait_until "$WAIT_SHORT" "dn0: SyncupSide with C2's fence of term $term" \
		req_ge 1 dn0 SyncupSide "$SIDE_FENCE_JQ" --arg t "$term" \
		--arg h "$(fence_tail 2 "$term")"
	wait_until "$WAIT_SHORT" "dn1: SyncupSide with C2's fence of term $term" \
		req_ge 1 dn1 SyncupSide "$SIDE_FENCE_JQ" --arg t "$term" \
		--arg h "$(fence_tail 2 "$term")"
	wait_until "$WAIT_SHORT" "cn1: SyncupCntlr with cntlr.primary true at term $term" \
		req_ge 1 cn1 SyncupCntlr \
		'.cntlr.primary == true and (.term | tostring) == $t' --arg t "$term"

	stage 3 "AR7 replacement: the failed cntlr moves to the only other CN"
	# cn 1 is healthy and allocatable — step 2 gave it a 64-extent budget
	# before the ERROR row landed — so AR7's black list of the OLD cntlr's
	# endpoint is the only thing that can keep it out of the pick. Every
	# baseline below was sampled in step 2, before the reaction could fire.
	wait_until $((4 + WAIT_SHORT)) "reaction applied kind=replace_cntlr" \
		reaction_ge $((replaces + 1)) replace_cntlr
	wait_until "$WAIT_SHORT" "C1 gone from cntlr_id_list" cntlr_gone sp0 1
	local new_cntlr
	new_cntlr=$(ctl get-sp --sp sp0 | "$JQ" -r '.sp_conf.cntlr_id_list[]' |
		grep -vx 2 | sed -n 1p)
	assert_eq "$new_cntlr" "$next_id" "the new cntlr id (SpConf.next_id before the pass)"
	assert_eq "$(cntlr_field sp0 "$new_cntlr" addr_port)" "$(cn_addr 3)" \
		"the new cntlr's CN"
	assert_field "$(ctl get-cntlr --sp sp0 --id "$new_cntlr")" .cntlid_slot 0 \
		"the new cntlr keeps C1's cntlid_slot"
	assert_field "$(ctl get-cntlr --sp sp0 --id "$new_cntlr")" .primary false \
		"the new cntlr is not the primary"
	assert_eq "$(ctl get-cn --id 1 | "$JQ" -r '.cntlr_ptr_list | length')" 0 \
		"cn 1 cntlr_ptr_list after the replacement"
	assert_eq "$(cn_free 1)" $((cn1_free_before + FOOTPRINT)) \
		"cn 1 free_ext_cnt restored by the SP footprint"
	assert_eq "$(ctl get-cn --id 3 | "$JQ" -r '.cntlr_ptr_list | length')" 1 \
		"cn 3 cntlr_ptr_list after the replacement"
	assert_eq "$(cn_free 3)" $((cn3_free_before - FOOTPRINT)) "cn 3 budget debited"
	assert_ge "$(cn_rev 3)" $((cn3_rev_before + 1)) "cn 3 CnRev bumped"
	# The CdcEntry follows the listing rule (architecture.md [D18]): step 2's
	# failover took cn 1's transport out in its own STM, C1 being a standby
	# with an err_epoch from then on, and the replacement's own STM listed
	# the new cntlr, a clean standby. Each node's NvmeTrConf carries that
	# node's OWN port as tr_svc_id (workerctl), so the list is attributable
	# per CN and step 3's "lists cn 2 and cn 3, not cn 1" is checkable as a
	# SET. The expectation is also derived from what the SP actually holds —
	# the primary and a clean standby, both listed: the two must agree.
	local cdc cdc_ports want_ports
	cdc=$(ctl get --key "$cdc_key")
	assert_field "$cdc" .nqn "$NQN_PREFIX:ss0" "the CdcEntry's nqn"
	assert_field "$cdc" '.nvme_tr_conf_list | length' 2 \
		"the CdcEntry advertises one transport per surviving cntlr"
	cdc_ports=$(jq_of "$cdc" '[.nvme_tr_conf_list[].tr_svc_id] | sort | join(",")')
	want_ports=$(ctl get-cntlr --sp sp0 |
		"$JQ" -r '[.[] | .addr_port | split(":") | last] | sort | join(",")')
	assert_eq "$cdc_ports" "$(cn_port 2),$(cn_port 3)" \
		"the CdcEntry lists cn 2's and cn 3's transports and not cn 1's"
	assert_eq "$cdc_ports" "$want_ports" \
		"the CdcEntry's transports are exactly the surviving cntlrs' CNs"
	wait_until "$WAIT_SHORT" "cn0: SyncupCn with an empty cntlr_pointer_list" \
		req_ge 1 cn0 SyncupCn '((.cntlr_pointer_list // []) | length) == 0'
	wait_until "$WAIT_SHORT" "cn2: SyncupCn with one cntlr pointer" \
		req_ge 1 cn2 SyncupCn '((.cntlr_pointer_list // []) | length) == 1'
	wait_until "$WAIT_SHORT" "cn2: SyncupCntlr" req_ge 1 cn2 SyncupCntlr

	stage 4 "AR7 sole primary: no failover candidate ⇒ a new PRIMARY"
	ctl set-free cn --id 1 --free-ext 0
	ctl put-sp --name sp1 --id 2 --shard 00 --slots 0,1,2 --level 0 \
		--thresholds "$THRESHOLDS" --lwm "$LWM" \
		--cntlr 1:2:0:true \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:1 \
		--leg 1:1:0 --leg 2:2:0 \
		--side 1:1:3 --side 2:2:3
	ctl put-td --sp sp1 --name td1 --id "$TD_ID" --size 1073741824
	ctl put-ss --sp sp1 --nqn "$NQN_PREFIX:ss1" --id "$SS_ID" --ns "$NS_ID:1:$TD_ID"
	wait_until "$WAIT_SYNCUP" "sp1: the side provisioned" all_provisioned sp1 1
	local sp1_next sp1_replaces sp1_skips
	sp1_next=$(ctl get-sp --sp sp1 | "$JQ" -r .sp_conf.next_id)
	sp1_replaces=$(reaction_cnt replace_cntlr)
	sp1_skips=$(reaction_skip_cnt failover "no candidate")
	# As in step 2: the skip below is timed against the settled primary's
	# primary_unhealthy, and sp1's sole cntlr was created settling.
	wait_until "$WAIT_SHORT" "sp1: its primary settled (settling false)" \
		cntlr_settled sp1 1
	set_behavior cn1 <<EOF
{"objects": {"cntlr 2:1": {"rows": {"ss_id_to_subsystem.$((SS_ID))":
  {"status": "ERROR", "details": "subsystem gone"}}}}}
EOF
	wait_until "$WAIT_SHORT" "sp1: reaction skipped kind=failover reason=no candidate" \
		reaction_skip_ge $((sp1_skips + 1)) failover "no candidate"
	wait_until $((4 + WAIT_SHORT)) "sp1: reaction applied kind=replace_cntlr" \
		reaction_ge $((sp1_replaces + 1)) replace_cntlr
	wait_until "$WAIT_SHORT" "sp1: the old cntlr is gone" cntlr_gone sp1 1
	assert_eq "$(cntlr_field sp1 "$sp1_next" addr_port)" "$(cn_addr 3)" \
		"sp1: the replacement's CN (cn 3 was the only candidate)"
	assert_field "$(ctl get-cntlr --sp sp1 --id "$sp1_next")" .primary true \
		"sp1: the replacement is the new primary"
	assert_field "$(ctl get-cntlr --sp sp1 --id "$sp1_next")" .cntlid_slot 0 \
		"sp1: the replacement keeps the cntlid_slot"

	stage 5 "AR6 data grow, the pending rule and the watermark"
	# sp0's primary is C2 on cn 2 (fake cn1) after step 2's failover.
	local prim prim_id prim_addr prim_dir
	prim=$(sp_primary sp0)
	prim_id=${prim%% *}
	prim_addr=${prim##* }
	prim_dir=$(dir_of_addr "$prim_addr")
	log "  sp0's primary is cntlr $prim_id on $prim_addr ($prim_dir)"
	ctl set-lwm --sp sp0 --pct "$LWM"
	# Exactly two eligible DNs for a two-leg group.
	ctl set-free dn --id 3 --free-ext 8
	ctl set-free dn --id 4 --free-ext 8
	ctl set-free dn --id 1 --free-ext 0
	ctl set-free dn --id 2 --free-ext 0
	local grows dn3_rev dn4_rev cn2_rev cn3_rev cn2_free cn3_free
	grows=$(reaction_cnt grow_data)
	dn3_rev=$(dn_rev 3)
	dn4_rev=$(dn_rev 4)
	cn2_rev=$(cn_rev 2)
	cn3_rev=$(cn_rev 3)
	cn2_free=$(cn_free 2)
	cn3_free=$(cn_free 3)
	assert_eq "$(grp_count sp0 1 data)" 1 "data groups before the grow"
	# The new group's sides wait unprovisioned on dn 3 and dn 4 (fakes dn2
	# and dn3) until the pending rule is seen: while no leg of the group is
	# attached its mirror does not run, and the store counts no cluster of
	# it.
	hold_sides dn2
	hold_sides dn3

	# The store counts one two-extent group, DATA_GRP_CLUSTERS clusters, and
	# two thirds of them are in use: at or above the 50 % mark, the pool
	# breaches (AR6).
	local used=$((2 * DATA_GRP_CLUSTERS / 3))
	primary_levers "$prim_dir" 1 "$prim_id" "$(store_used "$used")"
	wait_until "$WAIT_SHORT" "reaction applied kind=grow_data" \
		reaction_ge $((grows + 1)) grow_data
	wait_until "$WAIT_SHORT" "a second data group" grp_count_is sp0 1 data 2
	local grp
	grp=$(last_grp sp0 1 data)
	assert_field "$grp" .ext_cnt 2 "the new data group's ext_cnt"
	assert_field "$grp" '.data_size | tostring' "$DATA_GRP_DATA_SIZE" \
		"the new data group's data size (the mirror layout of its extents)"
	assert_eq "$(jq_of "$grp" '[.leg_list[].side_list[0].addr_port] | sort | join(",")')" \
		"$(printf '%s,%s' "$(dn_addr 3)" "$(dn_addr 4)")" \
		"the new data group's two sides"
	# The sides are created provisioned = false (architecture.md, Side
	# provisioning protocol); the evidence is the FIRST SyncupSide the
	# worker built for each new side.
	local sid dir
	for sid in $(jq_of "$grp" '.leg_list[].side_list[0].side_id'); do
		dir=$(dir_of_addr "$(jq_of "$grp" \
			"[.leg_list[].side_list[0] | select((.side_id|tostring)==\"$sid\") | .addr_port] | first")")
		wait_until "$WAIT_SHORT" "the first SyncupSide for side $sid at $dir" \
			req_ge 1 "$dir" SyncupSide '(.side_pointer.side_id | tostring) == $s' --arg s "$sid"
		assert_eq "$(first_side_provisioned "$dir" "$sid")" false \
			"side $sid was created with provisioned false"
	done
	assert_eq "$(dn_free 3)" 6 "dn 3 free_ext_cnt after the grow"
	assert_eq "$(dn_free 4)" 6 "dn 4 free_ext_cnt after the grow"
	assert_ge "$(dn_rev 3)" $((dn3_rev + 1)) "dn 3 DnRev bumped"
	assert_ge "$(dn_rev 4)" $((dn4_rev + 1)) "dn 4 DnRev bumped"
	assert_ge "$(cn_rev 2)" $((cn2_rev + 1)) "cn 2 CnRev bumped"
	assert_ge "$(cn_rev 3)" $((cn3_rev + 1)) "cn 3 CnRev bumped"
	assert_eq "$(cn_free 2)" $((cn2_free - 2)) "cn 2 budget debited by the grow"
	assert_eq "$(cn_free 3)" $((cn3_free - 2)) "cn 3 budget debited by the grow"

	# PENDING (AR6, stateless). The store still counts one group's clusters
	# while the slice's data groups but the newest already hold as much, so
	# no second grow may start.
	grows=$(reaction_cnt grow_data)
	local pendings
	pendings=$(reaction_skip_cnt grow_data grow_pending)
	assert_none_for 5 "a second data grow while the first is pending" \
		reaction_ge $((grows + 1)) grow_data
	assert_ge "$(reaction_skip_cnt grow_data grow_pending)" $((pendings + 1)) \
		"reaction skipped kind=grow_data reason=grow_pending"

	# The totals catch up: the sides' lvols are ready, the worker flips them,
	# the primary attaches the new legs and its store counts both groups.
	# Two thirds of one group's clusters are a third of two: below the mark,
	# so nothing grows either.
	clear_behavior dn2
	clear_behavior dn3
	wait_until "$WAIT_SYNCUP" "the primary's store counting two data groups" \
		store_total_is "$prim_dir" $((2 * DATA_GRP_CLUSTERS))
	assert_none_for 5 "a data grow below the watermark" \
		reaction_ge $((grows + 1)) grow_data

	# Two more prepared DNs and a real breach: seven sixths of one group's
	# clusters are above half of two.
	ctl set-free dn --id 1 --free-ext 8
	ctl set-free dn --id 2 --free-ext 8
	ctl set-free dn --id 3 --free-ext 0
	ctl set-free dn --id 4 --free-ext 0
	used=$((7 * DATA_GRP_CLUSTERS / 6))
	primary_levers "$prim_dir" 1 "$prim_id" "$(store_used "$used")"
	wait_until "$WAIT_SHORT" "a third data group" grp_count_is sp0 1 data 3
	assert_ge "$(reaction_cnt grow_data)" $((grows + 1)) \
		"reaction applied kind=grow_data for the third group"
	grp=$(last_grp sp0 1 data)
	assert_eq "$(jq_of "$grp" '[.leg_list[].side_list[0].addr_port] | sort | join(",")')" \
		"$(printf '%s,%s' "$(dn_addr 1)" "$(dn_addr 2)")" \
		"the third data group's two sides"
	wait_until "$WAIT_SYNCUP" "the primary's store counting three data groups" \
		store_total_is "$prim_dir" $((3 * DATA_GRP_CLUSTERS))

	stage 6 "AR6 metadata pages: a store whose pages run low is logged, never grown"
	# A store's metadata region is fixed at its creation, so no grow adds
	# pages (architecture.md, GrowSlice): pages in use at or above
	# common.MdPagesWarnPct of the store's pages give the store row
	# RES_REASON_MD_PAGES_LOW and the worker's record, once per change of the
	# slices it names (AR6). Every page in use is past any mark; the data
	# clusters stay well under theirs.
	local total_data lows
	total_data=$((3 * DATA_GRP_CLUSTERS))
	grows=$(reaction_cnt grow_data)
	lows=$(md_low_cnt 1)
	primary_levers "$prim_dir" 1 "$prim_id" \
		'"stores": {"1": {"used_clusters": 1, "used_md_pages": 1000, "total_md_pages": 1000}}'
	wait_until "$WAIT_SHORT" "a store metadata pages low record naming slice 1" \
		count_gt "$lows" md_low_cnt 1
	wait_until "$WAIT_SHORT" "$prim_dir: the store row with RES_REASON_MD_PAGES_LOW" \
		count_ge 1 info_reply_cnt "$prim_dir" \
		'(.cntlr_info.slice_id_to_store["1"].reason // "") == "RES_REASON_MD_PAGES_LOW"'
	assert_none_for 5 "a second record for the same slices" \
		count_gt $((lows + 1)) md_low_cnt 1
	assert_eq "$(reaction_cnt grow_data)" "$grows" \
		"data grows while the metadata pages run low"
	assert_eq "$(grp_count sp0 1 meta)" 1 "metadata groups (no grow adds pages)"
	# The pages back under the mark: the set empties, which logs nothing.
	primary_levers "$prim_dir" 1 "$prim_id" "$(store_used 1)"
	assert_none_for 3 "a record once the pages are back under the mark" \
		count_gt $((lows + 1)) md_low_cnt 1

	# lwm > 100 switches the automation off at any usage.
	ctl set-lwm --sp sp0 --pct 101
	grows=$(reaction_cnt grow_data)
	primary_levers "$prim_dir" 1 "$prim_id" \
		"$(store_used $((5 * total_data / 6)))"
	assert_none_for 3 "a data grow at lwm 101" reaction_ge $((grows + 1)) grow_data

	stage 7 "AR8 leg repair, case 1 (the long leg threshold): the worker's repair to its finish"
	# From here the primary reports the store well under its mark, so AR6
	# grows nothing and AR8 owns the pass. Exactly one DN outside G2 is
	# eligible for a two-extent new leg: dn 3, whose fake holds the new
	# leg's side unready until the primary's refusal below is in place.
	ctl set-free dn --id 3 --free-ext 8
	ctl set-free dn --id 4 --free-ext 0
	ctl set-free dn --id 1 --free-ext 0
	ctl set-free dn --id 2 --free-ext 0
	hold_sides dn2
	local creates
	creates=$(reaction_cnt repair_create)
	# L3 drops out of G2's mirror on the primary, as the mirror takes out a
	# leg whose IO failed: the slot reads OUT, which stamps the leg (HL2).
	primary_levers "$prim_dir" 1 "$prim_id" "$(slot_out 2 3)"
	wait_until "$WAIT_SHORT" "L3 err_epoch set" leg_epoch_set sp0 1 3
	local l3_epoch
	l3_epoch=$(leg_epoch sp0 1 3)
	# As in step 2: the wait is met by a failed read too, and an unstamped 0
	# would pass the compare below for any repair_create.
	case "$l3_epoch" in
	'' | 0 | *[!0-9]*) die "L3's err_epoch read back as '$l3_epoch'" ;;
	esac
	# The live negative is short BECAUSE it is timed from when this poll saw
	# the epoch, not from when the worker stamped it: every poll costs a full
	# ssh (SSH_OPTS has no ControlMaster), so the observation can lag a second
	# or more and a legitimate create at err_epoch + 6 s would land inside a
	# longer window. "Not before the 6 s leg threshold" is asserted right
	# after, against the epoch the worker itself stamped.
	assert_none_for 3 "a repair before the 6s leg threshold" \
		reaction_ge $((creates + 1)) repair_create
	wait_until $((6 + WAIT_SHORT)) "reaction applied kind=repair_create on G2" \
		reaction_ge $((creates + 1)) repair_create
	local l3_create_at
	l3_create_at=$(reaction_epochs repair_create | sed -n "$((creates + 1))p")
	[ -n "$l3_create_at" ] || die "no repair_create record to time"
	ts_ge "$l3_create_at" $((l3_epoch + 6)) ||
		die "the G2 repair_create ran at $l3_create_at, before L3's err_epoch $l3_epoch + the 6s leg threshold"
	# The worker's repair: a name with the reserved prefix, linked from G2,
	# CREATED, its bad leg L3 and its fresh new leg on dn 3.
	local g2_rep g2_new_leg g2_new_side g2_new_addr g2_new_dir
	g2_rep=$(grp_rep_name sp0 1 data 2)
	case "$g2_rep" in
	__internal__*) ;;
	*) die "G2's repair is named '$g2_rep', want the reserved prefix" ;;
	esac
	assert_field "$(repair_json sp0 "$g2_rep")" .rep_stage REP_STAGE_CREATED \
		"the worker's repair of L3 after its create"
	assert_field "$(repair_json sp0 "$g2_rep")" '.bad_leg_id_list[0] | tostring' 3 \
		"the bad leg of the worker's repair"
	g2_new_leg=$(repair_json sp0 "$g2_rep" | "$JQ" -r '.new_leg_list[0].leg_id')
	g2_new_side=$(repair_json sp0 "$g2_rep" | "$JQ" -r '.new_leg_list[0].side_list[0].side_id')
	g2_new_addr=$(repair_json sp0 "$g2_rep" | "$JQ" -r '.new_leg_list[0].side_list[0].addr_port')
	g2_new_dir=$(dir_of_addr "$g2_new_addr")
	assert_eq "$g2_new_addr" "$(dn_addr 3)" "the new leg's DN (the only eligible one)"
	wait_until "$WAIT_SHORT" "the first SyncupSide for the new leg's side" \
		req_ge 1 "$g2_new_dir" SyncupSide \
		'(.side_pointer.side_id | tostring) == $s' --arg s "$g2_new_side"
	assert_eq "$(first_side_provisioned "$g2_new_dir" "$g2_new_side")" false \
		"the new leg's side was created with provisioned false"
	# The primary refuses the new leg's add: the repair waits, and the
	# worker says why in one `repair waits` record over several passes, not
	# one per pass (AR17). The side's lvol is then ready, and RW18 flips it.
	local g2_waits="the fake primary refuses the new leg"
	primary_levers "$prim_dir" 1 "$prim_id" \
		"$(slot_out 2 3), \"repairs\": {\"$g2_rep\": {\"refusal\": \"$g2_waits\"}}"
	clear_behavior dn2
	wait_until "$WAIT_SYNCUP" "RW18 to flip the new leg's side" \
		repair_side_provisioned sp0 "$g2_rep"
	wait_until "$WAIT_SHORT" "a \`repair waits\` record of the worker's repair" \
		count_ge 1 repair_waits_cnt "$g2_rep" "$g2_waits"
	assert_none_for 3 "a second \`repair waits\` record for the same text" \
		count_ge 2 repair_waits_cnt "$g2_rep" "$g2_waits"
	assert_field "$(repair_json sp0 "$g2_rep")" .rep_stage REP_STAGE_CREATED \
		"the worker's repair while the primary refuses its new leg"
	# The refusal goes: the new leg joins G2's mirror filling, the primary's
	# verdict says the repair started and the stage moves to STARTED (AR11).
	primary_levers "$prim_dir" 1 "$prim_id" "$(slot_out 2 3)"
	wait_until "$WAIT_SYNCUP" "the worker's repair at REP_STAGE_STARTED" \
		repair_stage_is sp0 "$g2_rep" REP_STAGE_STARTED
	assert_eq "$(stage_moved_cnt "$g2_rep" REP_STAGE_STARTED)" 1 \
		"one \`repair stage moved\` record for the worker's repair"
	# The replace ends: the new leg is healthy and L3 is out of the mirror,
	# so the verdict reads whole and the next pass's drive step finishes the
	# repair (AR8): the new leg takes L3's place, and L3's side goes back to
	# dn 1.
	local dn1_free
	dn1_free=$(dn_free 1)
	primary_levers "$prim_dir" 1 "$prim_id" \
		"\"mirrors\": {\"2\": {\"slots\": {\"$g2_new_leg\": {\"state\": \"HEALTHY\"}}}}"
	wait_until "$WAIT_SHORT" "reaction applied kind=repair_finish of the worker's repair" \
		repair_rec_ge 1 repair_finish "$g2_rep" 'true'
	repair_gone sp0 "$g2_rep" || die "the worker's repair outlived its finish"
	! leg_in_list sp0 1 data 2 3 || die "L3 is still a leg of G2 after the finish"
	assert_eq "$(active_legs sp0 1 data 2 | awk 'NR==1 { print $1 }')" "$g2_new_leg" \
		"the new leg sits at L3's POSITION in leg_list (FinishRepair puts it in the bad leg's place)"
	assert_eq "$(dn_free 1)" $((dn1_free + 2)) "dn 1 got L3's side's extents back"
	term=$(pool_term sp0) || die "sp0 has no term"
	wait_until "$WAIT_SHORT" "SyncupSide for the new leg's side carries the pool's fence" \
		req_ge 1 "$g2_new_dir" SyncupSide \
		"(.side_pointer.side_id | tostring) == \$s and $SIDE_FENCE_JQ" \
		--arg s "$g2_new_side" --arg t "$term" --arg h "$(fence_tail "$prim_id" "$term")"
	# L3 left the pool with its side: nothing is left of it to repair.
	primary_levers "$prim_dir" 1 "$prim_id" ''
	creates=$(reaction_cnt repair_create)
	assert_none_for 4 "a further repair once L3 is gone" \
		reaction_ge $((creates + 1)) repair_create

	stage 8 "AR8 leg repair, case 2 (leg AND side, the short threshold)"
	# The only eligible DN is dn 4, whose fake holds the new leg's side
	# unready from here to the end of step 9b: the new leg joins no mirror,
	# so the repair stays CREATED, the stage AR8's abort acts on.
	ctl set-free dn --id 4 --free-ext 8
	ctl set-free dn --id 3 --free-ext 0
	hold_sides dn3
	creates=$(reaction_cnt repair_create)
	# The negative first: a side error alone must never repair anything.
	set_behavior dn0 <<'EOF'
{"objects": {"side 1:1:1": {"rows": {"side_info":
  {"status": "ERROR", "details": "dn is gone"}}}}}
EOF
	wait_until "$WAIT_SHORT" "S1 err_epoch set" side_epoch_set sp0 1 1
	assert_none_for 5 "a repair from a side error with a healthy leg" \
		reaction_ge $((creates + 1)) repair_create
	# Now the leg too: case 2 fires at the 3s side threshold, and the
	# whole point of the case is that it fires BEFORE the 6s leg threshold —
	# which a 3 + WAIT_SHORT = 8 s budget cannot express, since a worker that
	# ignored the combined leg+side rule and waited for the plain leg
	# threshold would fit inside it. So the server clock is stamped before the
	# lever is written and the repair_create record's OWN time has to be less
	# than 6 s after that reading: the leg's err_epoch cannot precede the
	# lever, so the leg-threshold-only worker could not react before it
	# either.
	local leg_row_at
	leg_row_at=$(server_now)
	primary_levers "$prim_dir" 1 "$prim_id" "$(slot_out 1 1)"
	wait_until "$WAIT_SHORT" "L1 err_epoch set" leg_epoch_set sp0 1 1
	wait_until $((3 + WAIT_SHORT)) "reaction applied kind=repair_create on G1" \
		reaction_ge $((creates + 1)) repair_create
	local g1_create_at g1_deadline
	g1_create_at=$(reaction_epochs repair_create | sed -n "$((creates + 1))p")
	[ -n "$g1_create_at" ] || die "no repair_create record to time"
	g1_deadline=$(awk -v t="$(ts_epoch "$leg_row_at")" 'BEGIN { printf "%.3f", t + 6 }')
	ts_lt "$g1_create_at" "$g1_deadline" ||
		die "the G1 repair_create ran at $g1_create_at, not before the 6s leg threshold at $g1_deadline (lever written at $leg_row_at)"
	local g1_rep g1_new_side g1_new_addr g1_left
	g1_rep=$(grp_rep_name sp0 1 meta 1)
	case "$g1_rep" in
	__internal__*) ;;
	*) die "G1's repair is named '$g1_rep', want the reserved prefix" ;;
	esac
	g1_new_side=$(repair_json sp0 "$g1_rep" | "$JQ" -r '.new_leg_list[0].side_list[0].side_id')
	g1_new_addr=$(repair_json sp0 "$g1_rep" | "$JQ" -r '.new_leg_list[0].side_list[0].addr_port')
	assert_eq "$g1_new_addr" "$(dn_addr 4)" "the G1 new leg's DN (the only eligible one)"
	assert_eq "$(dn_free 4)" $((8 - META_EXT_CNT)) "dn 4 charged the G1 new leg's side"
	wait_until "$WAIT_SHORT" "the first SyncupSide for the G1 new leg's side" \
		req_ge 1 dn3 SyncupSide '(.side_pointer.side_id | tostring) == $s' \
		--arg s "$g1_new_side"
	assert_field "$(repair_json sp0 "$g1_rep")" .rep_stage REP_STAGE_CREATED \
		"G1's repair while its new leg's side is not ready"

	stage 9 "AR8 try-to-abort: the bad leg returns before the copy starts"
	# L1 is back in G1's mirror and S1's side row reads OK again while the
	# repair is still CREATED: the next pass sets its abort flag (AR8). The
	# primary's verdict, of a report at the flag's revision, holds the new
	# leg in no slot, so the stage moves to ABORTED (AR11) and the drive step
	# cancels the repair, giving dn 4 its new leg's extents back.
	local aborts
	aborts=$(repair_rec_cnt repair_abort "$g1_rep" '.trigger == "bad_leg_healthy"')
	clear_behavior dn0
	primary_levers "$prim_dir" 1 "$prim_id" ''
	wait_until "$WAIT_SHORT" "L1's err_epoch cleared" leg_epoch_clear sp0 1 1
	wait_until "$WAIT_SHORT" "reaction applied kind=repair_abort trigger=bad_leg_healthy" \
		repair_rec_ge $((aborts + 1)) repair_abort "$g1_rep" '.trigger == "bad_leg_healthy"'
	wait_until "$WAIT_SHORT" "reaction applied kind=repair_cancel of G1's repair" \
		repair_rec_ge 1 repair_cancel "$g1_rep" 'true'
	assert_eq "$(stage_moved_cnt "$g1_rep" REP_STAGE_ABORTED)" 1 \
		"one \`repair stage moved\` record for G1's repair"
	assert_eq "$(stage_moved_cnt "$g1_rep" REP_STAGE_STARTED)" 0 \
		"stage moves of G1's repair to STARTED (its new leg joined no mirror)"
	repair_gone sp0 "$g1_rep" || die "G1's repair outlived its cancel"
	assert_eq "$(dn_free 4)" 8 "dn 4 got the new leg's extents back"
	g1_left=$(grp_rep_name sp0 1 meta 1)
	assert_eq "$g1_left" "" "G1's repair name after the cancel"
	creates=$(reaction_cnt repair_create)
	assert_none_for 4 "a repair of L1 once it reads healthy" \
		reaction_ge $((creates + 1)) repair_create

	stage 9b "AR2: a pool that cannot grow still gets an unhealthy leg repaired"
	# The pool breaches its watermark while one DN alone has room: a data
	# grow, which needs one DN per leg, finds too few and is skipped with no
	# candidate, and the pass goes on to leg repair (AR2), whose new leg
	# needs one DN. A pass that ended at the grow's short scan would never
	# reach the repair. dn 4's fake still holds the new leg's side unready.
	ctl set-free dn --id 4 --free-ext 8
	ctl set-free dn --id 3 --free-ext 0
	ctl set-free dn --id 1 --free-ext 0
	ctl set-free dn --id 2 --free-ext 0
	# The budgets of the CNs that host sp0's cntlrs, so that the grow is
	# skipped at the DN scan and not for `cn free_ext_cnt too low`; cn 1
	# keeps the zero budget step 10 needs.
	ctl set-free cn --id 2 --free-ext 64
	ctl set-free cn --id 3 --free-ext 64
	ctl set-lwm --sp sp0 --pct "$LWM"
	local nocands
	nocands=$(reaction_skip_cnt grow_data "no candidate")
	grows=$(reaction_cnt grow_data)
	creates=$(reaction_cnt repair_create)
	primary_levers "$prim_dir" 1 "$prim_id" \
		"$(store_used $((5 * total_data / 6))), $(slot_out 1 1)"
	wait_until "$WAIT_SHORT" "reaction skipped kind=grow_data reason=no candidate" \
		reaction_skip_ge $((nocands + 1)) grow_data "no candidate"
	wait_until $((6 + WAIT_SHORT)) "reaction applied kind=repair_create on G1 beside the skipped grow" \
		reaction_ge $((creates + 1)) repair_create
	local g1b_rep
	g1b_rep=$(grp_rep_name sp0 1 meta 1)
	case "$g1b_rep" in
	__internal__*) ;;
	*) die "G1's repair is named '$g1b_rep', want the reserved prefix" ;;
	esac
	assert_eq "$(repair_json sp0 "$g1b_rep" | "$JQ" -r '.new_leg_list[0].side_list[0].addr_port')" \
		"$(dn_addr 4)" "the G1 new leg's DN (the only one with room)"
	nocands=$(reaction_skip_cnt grow_data "no candidate")
	wait_until "$WAIT_SHORT" "the grow still skipped with no candidate after the create" \
		reaction_skip_ge $((nocands + 1)) grow_data "no candidate"
	assert_eq "$(reaction_cnt grow_data)" "$grows" "data grows while one DN has room"
	# Clean up as step 9 does: L1 reads healthy, the repair is aborted and
	# cancelled, dn 4 gets its extents back; the store goes back under its
	# mark, the watermark above any usage, and dn 4's sides are released.
	ctl set-lwm --sp sp0 --pct 101
	primary_levers "$prim_dir" 1 "$prim_id" ''
	wait_until "$WAIT_SHORT" "L1's err_epoch cleared" leg_epoch_clear sp0 1 1
	wait_until "$WAIT_SHORT" "reaction applied kind=repair_abort of G1's second repair" \
		repair_rec_ge 1 repair_abort "$g1b_rep" '.trigger == "bad_leg_healthy"'
	wait_until "$WAIT_SHORT" "reaction applied kind=repair_cancel of G1's second repair" \
		repair_rec_ge 1 repair_cancel "$g1b_rep" 'true'
	repair_gone sp0 "$g1b_rep" || die "G1's second repair outlived its cancel"
	assert_eq "$(dn_free 4)" 8 "dn 4 got the new leg's extents back"
	clear_behavior dn3

	stage 10 "AR3 suppression: sp_level and a disabled cntlr"
	prim=$(sp_primary sp0)
	prim_id=${prim%% *}
	prim_dir=$(dir_of_addr "${prim##* }")
	log "  sp0's primary is cntlr $prim_id on $prim_dir"
	ctl set-level --sp sp0 --level 48
	failovers=$(reaction_cnt failover)
	set_behavior "$prim_dir" <<EOF
{"objects": {"cntlr 1:$prim_id": {"rows": {"ss_id_to_subsystem.$((SS_ID))":
  {"status": "ERROR", "details": "subsystem gone"}}}}}
EOF
	wait_until "$WAIT_SHORT" "the primary's err_epoch set under suppression" \
		cntlr_epoch_set sp0 "$prim_id"
	assert_none_for 5 "a failover at sp_level NO_STORE" \
		reaction_ge $((failovers + 1)) failover

	ctl set-level --sp sp0 --level 0
	wait_until "$WAIT_SHORT" "reaction applied kind=failover once suppression lifts" \
		reaction_ge $((failovers + 1)) failover
	wait_until "$WAIT_SHORT" "the failed cntlr to lose the primary role" \
		cntlr_not_primary sp0 "$prim_id"

	# The demoted cntlr is now an unhealthy STANDBY well past the 4 s
	# cntlr threshold, so AR7 would replace it on the very next pass — the
	# only reason it does not is that cn 1, the sole candidate (the old CN is
	# black-listed and the other cntlr's CN is excluded by architecture.md,
	# Finding CN candidates), still has a zero budget from step 4. So the
	# order is load-bearing: disable FIRST, then hand cn 1 a budget. The
	# assertion that follows then really tests AR3's "a disabled cntlr is
	# never replaced" and not an empty candidate set.
	ctl set-cntlr --sp sp0 --id "$prim_id" --disabled=true
	ctl set-free cn --id 1 --free-ext 64
	replaces=$(reaction_cnt replace_cntlr)
	assert_none_for 6 "a replacement of the disabled standby" \
		reaction_ge $((replaces + 1)) replace_cntlr

	stage 11 "AR5 disabled primary: the flag alone is the trigger, a planned handover"
	# Step 10 leaves sp0 with the step-3 replacement as a healthy primary and
	# ONE other cntlr: the cntlr it demoted, now disabled and still unhealthy.
	# AR5's candidate rule is unchanged — a disabled or unhealthy cntlr is
	# never ELECTED — so that standby has to be healthy and enabled again
	# before a disabled primary has anywhere to go.
	#
	# The order is load-bearing for the same reason step 10's is, in reverse:
	# cn 1 has had a budget since then, so a standby that is enabled while
	# still past the 4 s cntlr threshold is replaced by AR7 on the next pass.
	# Clearing its row and waiting err_epoch back to 0 FIRST keeps AR3's
	# hands-off protection on it until there is nothing left to replace.
	local standby_id=$prim_id standby_dir=$prim_dir
	clear_behavior "$standby_dir"
	wait_until "$WAIT_SHORT" "C$standby_id err_epoch cleared" \
		cntlr_epoch_clear sp0 "$standby_id"
	ctl set-cntlr --sp sp0 --id "$standby_id" --disabled=false
	local dis dis_id dis_dir standby_syncups handovers
	dis=$(sp_primary sp0)
	dis_id=${dis%% *}
	dis_dir=$(dir_of_addr "${dis##* }")
	log "  sp0's primary is cntlr $dis_id; C$standby_id is the enabled healthy standby"
	standby_syncups=$(reqs "$standby_dir" SyncupCntlr '.cntlr.primary == true')
	failovers=$(reaction_cnt failover)
	handovers=$(reaction_cnt handover)
	# The disable is workerctl's direct etcd write — what the gateway's
	# UpdateCntlrEnabled writes but its CdcEntry lists: `disabled` plus one
	# SpRev bump, which is what wakes the sp-worker. Nothing here is
	# unhealthy, so the
	# err_epoch trigger cannot fire at ANY threshold and the flag is the only
	# thing the role's move can come from; the two err_epoch assertions below
	# are that proof in the stored state. The primary is healthy and serves
	# its term, so the move is a planned handover (AR5): the pass that reads
	# its term served hands the role over, and a pass runs every
	# cntlr_interval (1 s), so one pass fits inside WAIT_SHORT with no
	# threshold added to it — the 2 s that step 2 had to budget for.
	ctl set-cntlr --sp sp0 --id "$dis_id" --disabled=true
	wait_until "$WAIT_SHORT" "reaction applied kind=handover within one pass" \
		reaction_ge $((handovers + 1)) handover
	wait_until "$WAIT_SHORT" "C$standby_id primary true" \
		cntlr_is_primary sp0 "$standby_id"
	assert_eq "$(cntlr_field sp0 "$dis_id" primary)" false \
		"the disabled cntlr's primary flag after the handover"
	assert_eq "$(cntlr_field sp0 "$dis_id" err_epoch)" 0 \
		"the disabled primary's err_epoch (no threshold was waited out)"
	assert_eq "$(cntlr_field sp0 "$standby_id" err_epoch)" 0 \
		"the new primary's err_epoch"
	assert_eq "$(reaction_cnt failover)" "$failovers" \
		"failovers of a healthy disabled primary (a handover, no takeover)"
	wait_until "$((FENCE_ROUND_INTERVALS * HEALTH_INTERVAL + WAIT_SHORT))" \
		"$standby_dir: SyncupCntlr with cntlr.primary true" \
		req_ge $((standby_syncups + 1)) "$standby_dir" SyncupCntlr \
		'.cntlr.primary == true'
	# The old primary held its hosts' IO and then flipped its listener
	# (RW22): it was sent its standby request with release HOLD, which it
	# answered released, and once the new primary served its term, FLIP.
	wait_until "$WAIT_SHORT" "$dis_dir: C$dis_id's standby request with release HOLD" \
		req_ge 1 "$dis_dir" SyncupCntlr \
		'((.cntlr.primary // false) | not) and .release == "RELEASE_MODE_HOLD"'
	wait_until "$((FENCE_ROUND_INTERVALS * HEALTH_INTERVAL + WAIT_SHORT))" \
		"$dis_dir: C$dis_id's standby request with release FLIP" \
		req_ge 1 "$dis_dir" SyncupCntlr \
		'((.cntlr.primary // false) | not) and .release == "RELEASE_MODE_FLIP"'

	stage 12 "settling: a promoted primary is held to cntlr_unhealthy (HL2, AR5)"
	# A fresh SP on thresholds of its own (primary 2, cntlr 15) so the
	# settling window is wide enough to watch: C1 on cn 1 (fake cn0) primary,
	# C2 on cn 2 (fake cn1) standby, a metadata and a data group of one leg
	# each on dn 4.
	#
	# cn 3 gets a zero budget first, which takes AR7 out of the picture for
	# sp2: cn 1 and cn 2 already host its cntlrs (architecture.md, Finding CN
	# candidates), so cn 3 is its only replacement candidate. Without that, C2
	# — an unhealthy STANDBY already past cntlr_unhealthy the moment the
	# fail-back below demotes it — would race its own err_epoch clear against
	# the next pass's AR7. sp0's cntlr on cn 3 is disabled and sp1's is
	# healthy, so neither needs cn 3's budget.
	ctl set-free cn --id 1 --free-ext 64
	ctl set-free cn --id 2 --free-ext 64
	ctl set-free cn --id 3 --free-ext 0
	ctl set-free dn --id 4 --free-ext 8
	ctl put-sp --name sp2 --id 3 --shard 00 --slots 0,1 --level 0 \
		--thresholds 2,15,3,6 --lwm "$LWM" \
		--cntlr 1:1:0:true --cntlr 2:2:1:false \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:1 \
		--leg 1:1:0 --leg 2:2:0 \
		--side 1:1:4 --side 2:2:4
	# put-sp writes C1 settling, as CreateStoragePool does (dnv-worker.md,
	# Integration test plan, The driver). The worker's first round may already
	# have settled it by the time this read lands, so it is logged, not
	# asserted: the `cntlr settled` record below is the proof, because the
	# worker writes one only for a record it read as settling.
	log "  sp2 C1 settling right after put-sp: $(cntlr_field sp2 1 settling)"
	wait_until "$WAIT_SYNCUP" "sp2: the side provisioned" all_provisioned sp2 1
	wait_until "$WAIT_SYNCUP" "sp2: cntlr settled for C1 (the creation settle)" \
		settled_ge 3 1 1
	assert_eq "$(cntlr_field sp2 1 settling)" false \
		"sp2 C1 settling after its creation settle"
	assert_eq "$(cntlr_field sp2 2 settling)" false \
		"sp2 C2, a standby, is never settling"

	log "  12.2: a store row that bites only as primary, planted on the standby"
	# The fake reports a store row on a primary alone, as the cn agent does
	# (dnv-worker.md, Integration test plan, The fake agent), so the row,
	# set for every role, bites once the failover promotes C2 and leaves C2
	# a failover candidate until then: a fake that reported a standby's
	# store row would set C2's health epoch here.
	set_behavior cn1 <<'EOF'
{"objects": {"cntlr 3:2": {"rows": {"slice_id_to_store.1":
  {"status": "ERROR", "details": "settling test"}}}}}
EOF
	assert_none_for 3 "sp2 C2 err_epoch set by a store row planted on a standby, which reports none" \
		cntlr_epoch_set sp2 2

	log "  12.3: fail the settled C1; C2 is promoted settling and reports ERROR"
	# C1 fails on a row other than C2's: AR5 does not hand the role back to a
	# cntlr while the new primary fails only on rows it failed on (AR5's same
	# error), and 12.5 needs the fail-back.
	local sp2_failovers c2_epoch c1_settles hold back_at
	sp2_failovers=$(reaction_cnt failover)
	set_behavior cn0 <<'EOF'
{"objects": {"cntlr 3:1": {"rows": {"slice_id_to_concat.1":
  {"status": "ERROR", "details": "concat gone"}}}}}
EOF
	wait_until $((2 + WAIT_SHORT)) "sp2: reaction applied kind=failover" \
		reaction_ge $((sp2_failovers + 1)) failover
	wait_until "$WAIT_SHORT" "sp2 C2 primary true" cntlr_is_primary sp2 2
	# Not a race: C2 cannot settle while every primary-shape reply it sends
	# carries the planted ERROR row.
	assert_eq "$(cntlr_field sp2 2 settling)" true \
		"sp2 C2 settling after its promotion (model.Failover sets it)"
	wait_until "$WAIT_SHORT" "sp2 C2 err_epoch set by its first primary-shape reply" \
		cntlr_epoch_set sp2 2
	c2_epoch=$(cntlr_field sp2 2 err_epoch)
	# As in step 2: the wait is met by a failed read too, and an unstamped 0
	# would skip the hold below and pass 12.5's compare for any fail-back.
	case "$c2_epoch" in
	'' | 0 | *[!0-9]*) die "sp2 C2's err_epoch read back as '$c2_epoch'" ;;
	esac
	clear_behavior cn0
	wait_until "$WAIT_SHORT" "sp2 C1 err_epoch cleared" cntlr_epoch_clear sp2 1

	log "  12.4: the hold — no fail-back inside cntlr_unhealthy (15 s)"
	# C1 is a healthy, enabled standby now, so a worker that judged C2 by
	# primary_unhealthy (2 s) would already have failed back. The window runs
	# until 2 s short of C2's err_epoch + 15 s on the SERVER's clock — a fixed
	# length would have to guess how long the polls above took — and the
	# fail-back's own record is checked against the same epoch in 12.5.
	# The clock is read in a statement of its own, so a failed read stops the
	# run. Read inside an argument, a failed read would be an empty stamp,
	# which `date -u -d ""` takes for midnight today, and the hold would sleep
	# for about as many seconds as the day had run.
	local now_at now_epoch
	now_at=$(server_now)
	now_epoch=$(ts_epoch "$now_at")
	hold=$(awk -v e="$c2_epoch" -v n="$now_epoch" \
		'BEGIN { printf "%d", e + 15 - n - 2 }')
	if [ "$hold" -ge 1 ]; then
		assert_none_for "$hold" \
			"a fail-back inside cntlr_unhealthy (15 s) while sp2 C2 is settling" \
			reaction_ge $((sp2_failovers + 2)) failover
	else
		log "  NOTE: the polls above ran past err_epoch + 13 s, so the live" \
			"negative is skipped; the fail-back's record time is still" \
			"checked against err_epoch + 15 s in 12.5."
	fi

	log "  12.5: the release — the fail-back at cntlr_unhealthy, C1 settles again"
	c1_settles=$(settled_cnt 3 1)
	wait_until $((15 + WAIT_SHORT)) "sp2: the fail-back (reaction applied kind=failover)" \
		reaction_ge $((sp2_failovers + 2)) failover
	back_at=$(reaction_epochs failover | sed -n "$((sp2_failovers + 2))p")
	[ -n "$back_at" ] || die "no fail-back record to time"
	ts_ge "$back_at" $((c2_epoch + 15)) ||
		die "the sp2 fail-back ran at $back_at, before C2's err_epoch $c2_epoch + the 15s cntlr_unhealthy a settling primary is held to"
	wait_until "$WAIT_SHORT" "sp2 C1 primary again" cntlr_is_primary sp2 1
	assert_eq "$(cntlr_field sp2 2 settling)" false \
		"sp2 C2 settling after the fail-back (model.Failover clears the demoted one)"
	wait_until "$WAIT_SHORT" "sp2 C2 err_epoch cleared (the planted row is inert on a standby)" \
		cntlr_epoch_clear sp2 2
	wait_until "$WAIT_SHORT" "sp2: cntlr settled for C1 after the fail-back" \
		settled_ge 3 1 $((c1_settles + 1))
	assert_eq "$(cntlr_field sp2 1 settling)" false \
		"sp2 C1 settling after its second settle"
	assert_none_for 3 "a third sp2 failover once both cntlrs are clean" \
		reaction_ge $((sp2_failovers + 3)) failover

	log "  12.6: clean up"
	clear_behavior cn1

	stage 13 "settling: the rows of a wait on a clone's source, with the source-fault reason, do not hold the settle (HL2)"
	# A fresh SP, sp3, on sp2's thresholds, with a td, a subsystem with one
	# namespace over it and a clone of it: C1 on cn 1 (fake cn0) primary, C2
	# on cn 2 (fake cn1) standby, a metadata and a data group of one leg each
	# on dn 4. The fake reports a clone's source row for every clone a
	# primary's request carries, and none on a standby, as the cn agent does
	# (dnv-worker.md, Integration test plan, The fake agent). While a clone's
	# source is not ready the cn agent writes the source row MISSING, the
	# clone's lvol rows and the gate rows over its volume PENDING, each with
	# the source-fault reason; the settle reads every such row as built, and
	# the same status with no reason as a build still to come (HL2).
	#
	# put-sp writes C1 settling, and its first clean round at the driven
	# revision would settle it before the clone exists, so cn0's levers are
	# written first: the store row MISSING with no reason holds the creation
	# settle while the td, the subsystem and the clone are put, and the
	# clone's source row reads MISSING with no reason from the clone's first
	# report on. A behavior file replaces every lever of its fake, and sp3's
	# cntlrs are the only ones a lever of cn0 names in this stage.
	local sp3_clone=$((CLONE_ID)) sp3_td=$((TD_ID)) sp3_ns=$((NS_ID))
	local src_missing='(.cntlr_info.clone_id_to_source[$c].status // "") == "RES_STATUS_MISSING"'
	local src_fault='(.cntlr_info.clone_id_to_source[$c].reason // "") == "RES_REASON_SOURCE_FAULT"'
	local store_ok='(.cntlr_info.slice_id_to_store["1"].status // "") == "RES_STATUS_OK"'
	local lvol_row=".cntlr_info.td_id_to_volume[\"$sp3_td\"].slice_id_to_lvol[\"1\"]"
	local gate_row=".cntlr_info.ns_id_to_gate[\"$sp3_ns\"]"
	local lvol_pending="($lvol_row.status // \"\") == \"RES_STATUS_PENDING\""
	local lvol_none="($lvol_row.reason // \"RES_REASON_NONE\") == \"RES_REASON_NONE\""
	local lvol_fault="($lvol_row.reason // \"\") == \"RES_REASON_SOURCE_FAULT\""
	local gate_fault="($gate_row.status // \"\") == \"RES_STATUS_PENDING\" and ($gate_row.reason // \"\") == \"RES_REASON_SOURCE_FAULT\""
	ctl set-free cn --id 1 --free-ext 64
	ctl set-free cn --id 2 --free-ext 64
	ctl set-free dn --id 4 --free-ext 8
	set_behavior cn0 <<EOF
{"objects": {"cntlr 4:1": {"rows": {
  "slice_id_to_store.1": {"status": "MISSING", "when_primary": true},
  "clone_id_to_source.$sp3_clone": {"status": "MISSING",
    "details": "no namespace 1 on $NQN_PREFIX:src", "when_primary": true}}}}}
EOF
	ctl put-sp --name sp3 --id 4 --shard 00 --slots 0,1 --level 0 \
		--thresholds 2,15,3,6 --lwm "$LWM" \
		--cntlr 1:1:0:true --cntlr 2:2:1:false \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:1 \
		--leg 1:1:0 --leg 2:2:0 \
		--side 1:1:4 --side 2:2:4
	ctl put-td --sp sp3 --name td0 --id "$TD_ID" --size 1073741824
	ctl put-ss --sp sp3 --nqn "$NQN_PREFIX:ss3" --id "$SS_ID" --ns "$NS_ID:1:$TD_ID"
	ctl put-clone --sp sp3 --name c0 --id "$CLONE_ID" --dst-td td0 \
		--src-slice-cnt 1 --src-nqn "$NQN_PREFIX:src" --src-ns-idx 1
	wait_until "$WAIT_SYNCUP" "sp3: the sides provisioned" all_provisioned sp3 1
	wait_until "$WAIT_SHORT" "cn0: a reply of sp3 C1 with c0's source row MISSING" \
		count_ge 1 clone_source_reply_cnt cn0 "$sp3_clone" "$src_missing"
	assert_eq "$(settled_cnt 4 1)" 0 \
		"cntlr settled records of sp3 C1 under its store row MISSING with no reason"
	assert_eq "$(cntlr_field sp3 1 settling)" true \
		"sp3 C1 settling under its store row MISSING with no reason"

	log "  13.2: the store built; the wait's rows with the lvol row's reason left out: the lvol row holds the settle"
	set_behavior cn0 <<EOF
{"objects": {"cntlr 4:1": {"rows": {
  "clone_id_to_source.$sp3_clone": {"status": "MISSING",
    "details": "no source bdev yet; paths not attached",
    "reason": "SOURCE_FAULT", "when_primary": true},
  "td_id_to_volume.$sp3_td.slice_id_to_lvol.1": {"status": "PENDING",
    "details": "its source is not attached", "when_primary": true},
  "ns_id_to_gate.$sp3_ns": {"status": "PENDING",
    "details": "volume not ready: no base",
    "reason": "SOURCE_FAULT", "when_primary": true}}}}}
EOF
	wait_until "$WAIT_SHORT" "cn0: a reply of sp3 C1 with its store OK, c0's source and gate rows with the source-fault reason and its lvol row PENDING with no reason" \
		count_ge 1 clone_source_reply_cnt cn0 "$sp3_clone" \
		"$store_ok and $src_missing and $src_fault and $gate_fault and $lvol_pending and $lvol_none"
	assert_none_for 3 "cntlr settled for sp3 C1 over c0's lvol row PENDING with no reason" \
		settled_ge 4 1 1
	assert_eq "$(cntlr_field sp3 1 settling)" true \
		"sp3 C1 settling over c0's lvol row PENDING with no reason"

	log "  13.3: the same rows, each with the source-fault reason: C1 settles, with no health epoch"
	set_behavior cn0 <<EOF
{"objects": {"cntlr 4:1": {"rows": {
  "clone_id_to_source.$sp3_clone": {"status": "MISSING",
    "details": "no source bdev yet; paths not attached",
    "reason": "SOURCE_FAULT", "when_primary": true},
  "td_id_to_volume.$sp3_td.slice_id_to_lvol.1": {"status": "PENDING",
    "details": "its source is not attached",
    "reason": "SOURCE_FAULT", "when_primary": true},
  "ns_id_to_gate.$sp3_ns": {"status": "PENDING",
    "details": "volume not ready: no base",
    "reason": "SOURCE_FAULT", "when_primary": true}}}}}
EOF
	wait_until "$WAIT_SHORT" "cn0: a reply of sp3 C1 with every row of the wait carrying the source-fault reason" \
		count_ge 1 clone_source_reply_cnt cn0 "$sp3_clone" \
		"$store_ok and $src_missing and $src_fault and $gate_fault and $lvol_pending and $lvol_fault"
	wait_until "$WAIT_SHORT" "sp3: cntlr settled for C1 over the rows of a wait on c0's source" \
		settled_ge 4 1 1
	assert_eq "$(cntlr_field sp3 1 settling)" false \
		"sp3 C1 settling after its settle"
	assert_eq "$(cntlr_field sp3 1 err_epoch)" 0 \
		"sp3 C1 err_epoch under the rows of a wait on c0's source (a waiting row sets no health epoch)"

	log "  13.4: clean up"
	clear_behavior cn0
}

# ---------------------------------------------------------------------------
# Case: an operator's repair, forced start and take-over of a group
# (architecture.md, Repair; Repairs; dnv-worker.md, AR8, AR11, AR13, AR16)
# ---------------------------------------------------------------------------

# repairs_json prints `workerctl list-repairs` for an SP: its repairs by name.
repairs_json() { # <sp>
	ctl list-repairs --sp "$1"
}

repair_json() { # <sp> <rep name>
	repairs_json "$1" | "$JQ" -c --arg r "$2" '.repairs[$r] // empty'
}

repair_stage_is() { # <sp> <rep name> <REP_STAGE_*>
	local got
	got=$(repairs_json "$1" | "$JQ" -r --arg r "$2" '.repairs[$r].rep_stage // "none"') ||
		return 1
	[ "$got" = "$3" ]
}

repair_gone() { # <sp> <rep name>
	repairs_json "$1" | "$JQ" -e --arg r "$2" '.repairs | has($r) | not' >/dev/null
}

repair_side_provisioned() { # <sp> <rep name>
	local got
	got=$(repairs_json "$1" | "$JQ" -r --arg r "$2" \
		'.repairs[$r].new_leg_list[0].side_list[0].provisioned // false') ||
		return 1
	[ "$got" = true ]
}

stage_moved_cnt() { # <rep name> <REP_STAGE_*>
	wcount 'select(.msg == "repair stage moved") | select(.rep_name == $r and .stage == $s)' \
		--arg r "$1" --arg s "$2"
}

# forced_rec_cnt counts the records <msg> of the forced-start clear
# (dnv-worker.md AR13) that name the group and the leg of a mark, and the
# mark's revision when one is given.
forced_rec_cnt() { # <msg> <grp id> <leg id> [mark revision]
	wcount 'select(.msg == $m)
		| select((.grp_id | tostring) == $g and (.leg_id | tostring) == $l)
		| select($rev == "" or (.mark_revision | tostring) == $rev)' \
		--arg m "$1" --arg g "$2" --arg l "$3" --arg rev "${4:-}"
}

forced_rec_ge() { # <n> <msg> <grp id> <leg id> [mark revision]
	local n=$1
	shift
	count_ge "$n" forced_rec_cnt "$@"
}

# grp_mark prints the forced-start mark of one group of a slice as "<leg id>
# <revision>", or "none" while the group carries none (architecture.md,
# Repair).
grp_mark() { # <sp> <slice> <meta|data> <grp id>
	slice_json "$1" "$2" | "$JQ" -r --arg g "$4" "
		[ .${3}_grp_list[] | select((.grp_id | tostring) == \$g)
		  | .forced_start // empty | \"\\(.leg_id) \\(.revision)\" ]
		| first // \"none\""
}

# grp_forced_term prints the forced_term of one group of a slice, the term of
# its last forced start that acted (0 for none), or "none" for a group the
# slice does not hold (dnv-worker.md AR13).
grp_forced_term() { # <sp> <slice> <meta|data> <grp id>
	slice_json "$1" "$2" | "$JQ" -r --arg g "$4" "
		[ .${3}_grp_list[] | select((.grp_id | tostring) == \$g)
		  | .forced_term // 0 | tostring ] | first // \"none\""
}

# grp_in_charge prints the operator_in_charge flag of one group of a slice,
# "true" or "false", or "none" for a group the slice does not hold
# (architecture.md, Repairs). get-slice prints the flag false too, so the
# text never falls through to "none" for a group that is there.
grp_in_charge() { # <sp> <slice> <meta|data> <grp id>
	slice_json "$1" "$2" | "$JQ" -r --arg g "$4" "
		[ .${3}_grp_list[] | select((.grp_id | tostring) == \$g)
		  | .operator_in_charge | tostring ] | first // \"none\""
}

# REQ_MARK is the jq expression that reads, out of a logged SyncupCntlr
# request, the forced-start mark of the group $g as grp_mark prints one: the
# mark rides to every cntlr in its group's slice (dnv-worker.md RW16).
REQ_MARK='[ .id_to_slice[]? | (.meta_grp_list[]?, .data_grp_list[]?)
	| select((.grp_id | tostring) == $g) | .forced_start // empty
	| "\(.leg_id) \(.revision)" ] | first // "none"'

# repair_levers writes the levers of sp0's primary cntlr, C1 on cn 1 (fake
# cn0): row overrides, the verdicts on repairs by rep_name, and the readings
# of the groups' mirrors by grp_id (dnv-worker.md, Integration test plan, The
# fake agent), each a list of JSON members. A behavior file replaces every
# lever of its fake, so each write names all three.
repair_levers() { # <rows> <repairs> <mirrors>
	set_behavior cn0 <<EOF
{"objects": {"cntlr 1:1": {"rows": {$1}, "repairs": {$2}, "mirrors": {$3}}}}
EOF
}

# leg_down is the row override that fails the primary's controller of one
# leg, so the worker stamps the leg's err_epoch (HL2), as CreateRepair wants
# of a bad leg.
leg_down() { # <leg id>
	printf '"leg_id_to_leg.%d": {"status": "ERROR", "details": "the leg controller failed"}' "$1"
}

case_repair() {
	CASE=repair

	stage 1 "the repair fixture: three DNs, two CNs, sp0 on dn 1 and dn 2"
	new_cluster repair
	local i rep
	for i in 1 2 3; do put_dn "$i" 8; done
	for i in 1 2; do put_cn "$i" 64; done
	# leg_unhealthy is long beside the operator's steps, so leg repair (AR8)
	# never races a create below; side_unhealthy sits under it, as the
	# gateway requires of a stored pool (architecture.md, Common validation).
	ctl put-sp --name sp0 --id 1 --shard 00 --slots 0,1,2 --level 0 \
		--thresholds 2,4,20,30 --lwm "$LWM" \
		--cntlr 1:1:0:true --cntlr 2:2:1:false \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:2 \
		--leg 1:1:0 --leg 1:2:1 --leg 2:3:0 --leg 2:4:1 \
		--side 1:1:1 --side 2:2:2 --side 3:3:1 --side 4:4:2
	wait_until "$WAIT_SYNCUP" "every side of slice 1 provisioned" \
		all_provisioned sp0 1
	wait_until "$WAIT_SHORT" "slice 1 settled (AR15)" slice_settled sp0 1
	local dn1_free dn3_free
	dn1_free=$(dn_free 1)
	dn3_free=$(dn_free 3)
	assert_eq "$dn3_free" 8 "dn 3 holds nothing of sp0"

	stage 2 "an operator's repair, from its create to its finish"
	repair_levers "$(leg_down 3)" '' ''
	wait_until "$WAIT_SHORT" "leg 3's err_epoch set" leg_epoch_set sp0 1 3
	# dn 3's fake holds the new leg's side unready until r0's create has
	# been read: once the side is ready and confirms the pool's fence, the
	# primary adds the new leg and the worker moves r0 to STARTED within a
	# fraction of a second, well inside the ssh reads below.
	hold_sides dn2
	local created rep_id new_leg new_side
	created=$(ctl create-repair --sp sp0 --name r0 --grp 2 --bad-leg 3 --dn 3)
	rep_id=$((16#$(jq_of "$created" .rep_id)))
	new_leg=$((16#$(jq_of "$created" .new_leg_id)))
	new_side=$(repair_json sp0 r0 | "$JQ" -r '.new_leg_list[0].side_list[0].side_id')
	log "  r0: rep_id $rep_id, new leg $new_leg, new side $new_side on dn 3"
	assert_field "$(repair_json sp0 r0)" .rep_stage REP_STAGE_CREATED \
		"r0 after its create"
	assert_eq "$(dn_free 3)" $((dn3_free - 2)) "dn 3 charged r0's new side"
	# The new leg's side is driven as a side of the pool: its disk node makes
	# its lvol and the worker's flip marks it provisioned in the repair
	# (RW15, RW18).
	wait_until "$WAIT_SHORT" "dn2: SyncupSide for r0's new side" \
		req_ge 1 dn2 SyncupSide '(.side_pointer.side_id | tostring) == $s' \
		--arg s "$new_side"
	assert_eq "$(first_side_provisioned dn2 "$new_side")" false \
		"r0's new side was created with provisioned false"
	assert_field "$(repair_json sp0 r0)" .rep_stage REP_STAGE_CREATED \
		"r0 while its new side is not ready"
	clear_behavior dn2
	wait_until "$WAIT_SYNCUP" "r0's new side provisioned" \
		repair_side_provisioned sp0 r0
	# Every cntlr is carried the repair (RW16).
	wait_until "$WAIT_SHORT" "cn0: SyncupCntlr carrying r0" \
		req_ge 1 cn0 SyncupCntlr '.name_to_repair.r0 != null'
	wait_until "$WAIT_SHORT" "cn1: SyncupCntlr carrying r0" \
		req_ge 1 cn1 SyncupCntlr '.name_to_repair.r0 != null'
	# The primary attaches the new leg once its side confirms the pool's
	# fence, and it joins the data group's mirror filling: the verdict says
	# the repair started, and the worker moves r0 to STARTED (AR11).
	wait_until "$WAIT_SYNCUP" "r0 at REP_STAGE_STARTED" \
		repair_stage_is sp0 r0 REP_STAGE_STARTED
	assert_eq "$(stage_moved_cnt r0 REP_STAGE_STARTED)" 1 \
		"one \`repair stage moved\` record for r0"
	# Once leg 3 is due, leg repair leaves the group to the operator's
	# repair on every pass, since a group has one repair at a time (AR8):
	# no repair of the worker's, and two skips naming the group's own reason.
	wait_until $((30 + WAIT_SYNCUP)) "two passes skipping the group: grp_has_repair" \
		reaction_skip_ge 2 repair_create grp_has_repair
	assert_eq "$(reaction_cnt repair_create)" 0 \
		"worker's repairs of a group with an operator's repair"
	rep=$(grp_rep_name sp0 1 data 2)
	assert_eq "$rep" r0 "the data group's repair"
	# The replace ends: the new leg is healthy and leg 3 out of the mirror,
	# so the primary's verdict reads whole, and the operator finishes r0: the
	# new leg takes leg 3's place, and leg 3's side goes back to dn 1.
	repair_levers "$(leg_down 3)" '' \
		"\"2\": {\"slots\": {\"$new_leg\": {\"state\": \"HEALTHY\"}}}"
	wait_until "$WAIT_SHORT" "cn0: the primary's verdict on r0 reads whole" \
		count_ge 1 info_reply_cnt cn0 \
		'(.cntlr_info.rep_id_to_repair_info[$r].whole // false)' \
		--arg r "$rep_id"
	local finished rev
	finished=$(ctl finish-repair --sp sp0 --name r0)
	assert_eq "$((16#$(jq_of "$finished" .rep_id)))" "$rep_id" \
		"the repair finish-repair finished"
	clear_behavior cn0
	repair_gone sp0 r0 || die "r0 outlived its finish"
	leg_in_list sp0 1 data 2 "$new_leg" ||
		die "r0's new leg $new_leg is not in the data group's leg_list"
	! leg_in_list sp0 1 data 2 3 || die "leg 3 is still a leg of the data group"
	assert_eq "$(dn_free 1)" $((dn1_free + 2)) "dn 1 got leg 3's side's extents back"
	# dn 1's agent is then sent a side list without leg 3's side
	# (architecture.md, Teardown by sweep), and no cntlr is carried a
	# repair.
	rev=$(dn_rev 1)
	wait_until "$WAIT_SHORT" "dn0: a SyncupDn without side 3" \
		req_ge 1 dn0 SyncupDn '((.revision | tonumber) >= ($r | tonumber))
			and (any(.side_pointer_list[]?; (.side_id | tostring) == "3") | not)' \
		--arg r "$rev"
	rev=$(sp_rev_num 1)
	wait_until "$WAIT_SHORT" "cn0: a SyncupCntlr carrying no repair" \
		req_ge 1 cn0 SyncupCntlr '((.revision | tonumber) >= ($r | tonumber))
			and ((.name_to_repair // {}) | length) == 0' --arg r "$rev"

	stage 3 "an operator's repair, aborted and cancelled"
	repair_levers "$(leg_down 1)" '' ''
	wait_until "$WAIT_SHORT" "leg 1's err_epoch set" leg_epoch_set sp0 1 1
	dn3_free=$(dn_free 3)
	ctl create-repair --sp sp0 --name r1 --grp 1 --bad-leg 1 --dn 3 >/dev/null
	assert_eq "$(dn_free 3)" $((dn3_free - META_EXT_CNT)) "dn 3 charged r1's new side"
	ctl abort-repair --sp sp0 --name r1 >/dev/null
	assert_field "$(repair_json sp0 r1)" .try_to_abort true "r1's abort flag"
	# The flag reaches the primary, which keeps the new leg out of the
	# mirror, or takes it out while it fills: its verdict, of a report that
	# answers the flag's revision, holds the new leg in no slot, and the
	# worker moves r1 to ABORTED (AR11).
	wait_until "$WAIT_SYNCUP" "r1 at REP_STAGE_ABORTED" \
		repair_stage_is sp0 r1 REP_STAGE_ABORTED
	assert_eq "$(stage_moved_cnt r1 REP_STAGE_ABORTED)" 1 \
		"one \`repair stage moved\` record for r1"
	# Leg 1 reads healthy again before the cancel, so no leg repair follows.
	clear_behavior cn0
	wait_until "$WAIT_SHORT" "leg 1's err_epoch cleared" leg_epoch_clear sp0 1 1
	ctl cancel-repair --sp sp0 --name r1 >/dev/null
	repair_gone sp0 r1 || die "r1 outlived its cancel"
	assert_eq "$(dn_free 3)" "$dn3_free" "dn 3 got r1's new side back"

	stage 4 "a forced start: cleared from the primary's report, holding leg repair while it stands"
	# A forced start makes the primary's term the mark's revision
	# (architecture.md, Repair), and its node starts the group's mirror with
	# force at that term, which its report names as the group's forced-start
	# term (grp_id_to_forced_term; the fake cn agent reports it once its
	# reading shows the mirror running started with force): the primary's
	# first report of an observation at the mark's revision or later that
	# names that term clears the mark and records the term as the group's
	# forced_term (AR13), so the primary was carried it before the clear.
	local marked mark_rev clear_rev
	marked=$(ctl force-start --sp sp0 --grp 1 --leg 1)
	mark_rev=$(jq_of "$marked" .revision)
	log "  the mark on leg 1 of the meta group at revision $mark_rev"
	wait_until "$WAIT_SYNCUP" "the mark on leg 1 cleared" \
		forced_rec_ge 1 "forced start cleared" 1 1 "$mark_rev"
	req_ge 1 cn0 SyncupCntlr "($REQ_MARK) == \$m" --arg g 1 \
		--arg m "1 $mark_rev" ||
		die "cn0 was carried no SyncupCntlr with the mark before its clear"
	assert_eq "$(grp_mark sp0 1 meta 1)" none "the meta group's mark after its clear"
	assert_eq "$(grp_forced_term sp0 1 meta 1)" "$mark_rev" \
		"the meta group's forced term after its clear"
	# Leg 1 fails on the primary, and the primary's mirror of the group has
	# not run since its start: the mark stands and rides to every cntlr, and
	# once leg 1 is due leg repair holds the group on every pass and creates
	# no repair (AR8). The hold comes before the gate on the group's mirror
	# and the healthy-leg test, so no pass reaches their skips. The lever
	# goes in before the mark, as the default reading, the mirror running
	# started with force at the mark's term, would have the primary report
	# that term and clear the mark at once (AR13); leg 1 may get
	# its err_epoch before the mark, but it is due only leg_unhealthy after
	# that, long after the mark is in.
	local no_healthy not_running
	no_healthy=$(reaction_skip_cnt repair_create no_healthy_leg)
	not_running=$(reaction_skip_cnt repair_create mirror_not_running)
	repair_levers "$(leg_down 1)" '' '"1": {"state": "STARTING"}'
	marked=$(ctl force-start --sp sp0 --grp 1 --leg 1)
	mark_rev=$(jq_of "$marked" .revision)
	log "  the mark on leg 1 of the meta group at revision $mark_rev"
	wait_until "$WAIT_SHORT" "leg 1's err_epoch set" leg_epoch_set sp0 1 1
	assert_eq "$(grp_mark sp0 1 meta 1)" "1 $mark_rev" "the meta group's mark"
	wait_until "$WAIT_SYNCUP" "cn0: SyncupCntlr carrying the mark" \
		req_ge 1 cn0 SyncupCntlr "($REQ_MARK) == \$m" --arg g 1 \
		--arg m "1 $mark_rev"
	wait_until "$WAIT_SYNCUP" "cn1: SyncupCntlr carrying the mark" \
		req_ge 1 cn1 SyncupCntlr "($REQ_MARK) == \$m" --arg g 1 \
		--arg m "1 $mark_rev"
	wait_until $((30 + WAIT_SYNCUP)) "two passes holding leg 1: grp_forced_start" \
		reaction_skip_ge 2 repair_create grp_forced_start
	assert_eq "$(reaction_cnt repair_create)" 0 \
		"worker's repairs while the mark stands"
	assert_eq "$(reaction_skip_cnt repair_create no_healthy_leg)" \
		"$no_healthy" \
		"passes that reached the healthy-leg test while the mark stands"
	assert_eq "$(reaction_skip_cnt repair_create mirror_not_running)" \
		"$not_running" \
		"passes that reached the gate on the mirror while the mark stands"
	assert_eq "$(forced_rec_cnt "forced start cleared" 1 1 "$mark_rev")" 0 \
		"clears while the primary's mirror of the group does not run"
	assert_eq "$(grp_mark sp0 1 meta 1)" "1 $mark_rev" \
		"the meta group's mark while its start is not done"
	# The primary's mirror of the group runs on leg 2, leg 1 still out of
	# it. While the reading says the mirror was not started with force, the
	# primary reports no forced-start term at the mark's revision and the
	# mark stands (AR13); once it says so, the primary reports that term
	# and the mark is cleared, its bump
	# hands every cntlr the group without it, and leg repair creates its
	# repair of leg 1. Its new leg's side on dn 3 is never ready, its fake
	# holding every row PROVISIONING to the end of the case: the new leg
	# joins no mirror and the repair stays CREATED, as step 6 needs.
	hold_sides dn2
	repair_levers "$(leg_down 1)" '' \
		'"1": {"forced": false, "slots": {"1": {"state": "OUT", "fail_reason": "WRITE_ERROR"}}}'
	assert_none_for 4 "a clear of a mark the primary's mirror never acted on" \
		forced_rec_ge 1 "forced start cleared" 1 1 "$mark_rev"
	assert_eq "$(grp_mark sp0 1 meta 1)" "1 $mark_rev" \
		"the meta group's mark while the primary's mirror was not started with force"
	repair_levers "$(leg_down 1)" '' \
		'"1": {"slots": {"1": {"state": "OUT", "fail_reason": "WRITE_ERROR"}}}'
	wait_until "$WAIT_SHORT" "the mark on leg 1 cleared" \
		forced_rec_ge 1 "forced start cleared" 1 1 "$mark_rev"
	assert_eq "$(grp_mark sp0 1 meta 1)" none "the meta group's mark after its clear"
	clear_rev=$(sp_rev_num 1)
	wait_until "$WAIT_SHORT" "cn0: a SyncupCntlr without the mark" \
		req_ge 1 cn0 SyncupCntlr "((.revision | tonumber) >= (\$r | tonumber))
			and ($REQ_MARK) == \"none\"" --arg g 1 --arg r "$clear_rev"
	wait_until "$WAIT_SHORT" "cn1: a SyncupCntlr without the mark" \
		req_ge 1 cn1 SyncupCntlr "((.revision | tonumber) >= (\$r | tonumber))
			and ($REQ_MARK) == \"none\"" --arg g 1 --arg r "$clear_rev"
	wait_until "$WAIT_SYNCUP" "the worker's repair of leg 1 created" \
		reaction_ge 1 repair_create
	local wrep wside
	wrep=$(grp_rep_name sp0 1 meta 1)
	[ -n "$wrep" ] || die "the meta group names no repair after the worker's create"
	wside=$(repair_json sp0 "$wrep" | "$JQ" -r '.new_leg_list[0].side_list[0].side_id')
	wait_until "$WAIT_SHORT" "dn2: SyncupSide for the worker's new side" \
		req_ge 1 dn2 SyncupSide '(.side_pointer.side_id | tostring) == $s' \
		--arg s "$wside"
	assert_field "$(repair_json sp0 "$wrep")" .rep_stage REP_STAGE_CREATED \
		"the worker's repair while its new side is not ready"

	stage 5 "a forced start at a level where reactions stop: no clear from an older report or a mirror not running, then the clear"
	# At NO_STORE no reaction runs and the clear still does (AR3, AR13).
	# The primary holds its syncups, so its reports stay of an observation
	# older than the mark while they read the group's mirror running: the
	# mark stands. The hold lever goes on only once cn0 has stored the SP's
	# current revision, the level's or a later one: a syncup of the cntlr
	# still in flight when the lever lands would be held in its place, and
	# the worker sends the mark's syncup only after that one ends, at its
	# own deadline.
	ctl set-level --sp sp0 --level 48 >/dev/null
	wait_until "$WAIT_SYNCUP" "cn0 stored the SP's current revision" \
		state_at_sp_rev cn0 "cntlr 1:1" 1
	set_behavior cn0 <<EOF
{"objects": {"cntlr 1:1": {"rows": {$(leg_down 1)}, "hang_syncup": true}}}
EOF
	marked=$(ctl force-start --sp sp0 --grp 1 --leg 2)
	mark_rev=$(jq_of "$marked" .revision)
	log "  the mark on leg 2 of the meta group at revision $mark_rev"
	wait_until "$WAIT_SYNCUP" "cn0: a held SyncupCntlr carrying the mark" \
		req_ge 1 cn0 SyncupCntlr "($REQ_MARK) == \$m" --arg g 1 \
		--arg m "2 $mark_rev"
	assert_none_for 4 "a clear from a report older than the mark" \
		forced_rec_ge 1 "forced start cleared" 1 2 "$mark_rev"
	local held_rev
	held_rev=$(state_revision cn0 "cntlr 1:1") ||
		die "cn0's state.json could not be read"
	want_number "$held_rev" "cn0's stored revision while it holds its syncups"
	[ "$held_rev" -lt "$mark_rev" ] ||
		die "cn0 stored revision $held_rev, the mark's or later, while it held its syncups"
	# The primary applies the mark's syncup and its mirror of the group has
	# not run since: a report of the mark's revision whose mirror does not
	# run names only the earlier forced start's term, and clears nothing
	# either.
	set_behavior cn0 <<EOF
{"objects": {"cntlr 1:1": {"rows": {$(leg_down 1)},
  "mirrors": {"1": {"state": "STARTING"}}}}}
EOF
	wait_until "$WAIT_SYNCUP" "cn0 stored the mark's revision" \
		state_rev_ge cn0 "cntlr 1:1" "$mark_rev"
	assert_none_for 4 "a clear while the group's mirror does not run" \
		forced_rec_ge 1 "forced start cleared" 1 2 "$mark_rev"
	assert_eq "$(grp_mark sp0 1 meta 1)" "2 $mark_rev" \
		"the meta group's mark while its mirror does not run"
	# The mirror runs, started with force at the mark's term, which the
	# primary reports: the clear runs at NO_STORE.
	repair_levers "$(leg_down 1)" '' ''
	wait_until "$WAIT_SHORT" "the mark on leg 2 cleared at NO_STORE" \
		forced_rec_ge 1 "forced start cleared" 1 2 "$mark_rev"
	assert_eq "$(grp_mark sp0 1 meta 1)" none \
		"the meta group's mark after its clear at NO_STORE"

	stage 6 "an operator in charge of a group: no create while the flag stands, the worker's own repair still driven, the create once it is cleared"
	# The operator sets the meta group's flag while the level stops
	# reactions and lowers the level after, which leaves the worker no pass
	# to create a repair in (architecture.md, Repairs). The write raises the
	# pool's revision once, so the flag reaches the cntlrs.
	local rev_before flagged creates holds aborts cancels
	rev_before=$(sp_rev_num 1)
	flagged=$(ctl set-operator-in-charge --sp sp0 --grp 1)
	assert_field "$flagged" .sp_rev "$((rev_before + 1))" \
		"the pool's revision after the flag's write"
	assert_eq "$(grp_in_charge sp0 1 meta 1)" true "the meta group's flag"
	creates=$(reaction_cnt repair_create)
	holds=$(reaction_skip_cnt repair_create grp_operator_in_charge)
	ctl set-level --sp sp0 --level 0 >/dev/null
	# Leg 1 is due and the worker's repair of it, from stage 4, is CREATED:
	# the flag holds the create on every pass, ahead of the group's repair
	# (AR8).
	wait_until "$WAIT_SHORT" "two passes holding leg 1: grp_operator_in_charge" \
		reaction_skip_ge $((holds + 2)) repair_create grp_operator_in_charge
	# Leg 1 reads healthy again: the drive step still runs under the flag,
	# so the worker tries to abort its repair, and once the primary's
	# verdict holds the new leg in no slot at the flag's revision, the
	# stage moves to ABORTED (AR11) and the drive step cancels the repair
	# (AR8).
	aborts=$(repair_rec_cnt repair_abort "$wrep" '.trigger == "bad_leg_healthy"')
	cancels=$(repair_rec_cnt repair_cancel "$wrep" 'true')
	clear_behavior cn0
	wait_until "$WAIT_SHORT" "leg 1's err_epoch cleared" leg_epoch_clear sp0 1 1
	wait_until "$WAIT_SHORT" "the worker's try-to-abort of $wrep under the flag" \
		repair_rec_ge $((aborts + 1)) repair_abort "$wrep" '.trigger == "bad_leg_healthy"'
	wait_until "$WAIT_SYNCUP" "the worker's cancel of $wrep under the flag" \
		repair_rec_ge $((cancels + 1)) repair_cancel "$wrep" 'true'
	repair_gone sp0 "$wrep" || die "$wrep outlived its cancel"
	assert_eq "$(stage_moved_cnt "$wrep" REP_STAGE_ABORTED)" 1 \
		"one \`repair stage moved\` record for $wrep"
	# Leg 1 fails again and the group has no repair: once leg 1 is due the
	# flag alone holds its create, on every pass.
	holds=$(reaction_skip_cnt repair_create grp_operator_in_charge)
	repair_levers "$(leg_down 1)" '' ''
	wait_until "$WAIT_SHORT" "leg 1's err_epoch set" leg_epoch_set sp0 1 1
	wait_until $((30 + WAIT_SYNCUP)) "two more passes holding leg 1: grp_operator_in_charge" \
		reaction_skip_ge $((holds + 2)) repair_create grp_operator_in_charge
	assert_eq "$(reaction_cnt repair_create)" "$creates" \
		"worker's repairs while the flag stands"
	rep=$(grp_rep_name sp0 1 meta 1)
	assert_eq "$rep" "" "the meta group's repair while the flag stands"
	# The operator clears the flag, again raising the revision once, and
	# the worker creates its repair of leg 1.
	rev_before=$(sp_rev_num 1)
	flagged=$(ctl set-operator-in-charge --sp sp0 --grp 1 --operator-in-charge=false)
	assert_field "$flagged" .sp_rev "$((rev_before + 1))" \
		"the pool's revision after the flag's clear"
	assert_eq "$(grp_in_charge sp0 1 meta 1)" false \
		"the meta group's flag after its clear"
	wait_until "$WAIT_SYNCUP" "the worker's repair of leg 1 created" \
		reaction_ge $((creates + 1)) repair_create
	rep=$(grp_rep_name sp0 1 meta 1)
	[ -n "$rep" ] ||
		die "the meta group names no repair after the worker's create"

	stage 7 "the scrub schedule (AR16): every group stamped, a due one asked for, done and ended, its mismatches logged"
	# Every leg serves again, so the data group's mirror runs with both its
	# legs healthy and suits a scrub; the meta group's repair keeps it out of
	# the schedule's request, not out of its stamp.
	repair_levers '' '' ''
	local now next grp due_at mism
	now=$(date +%s)
	ctl set-scrub-days --days 1 >/dev/null
	wait_until "$WAIT_SYNCUP" "every group of slice 1 stamped" \
		all_scrub_stamped sp0 1
	for grp in 1 2; do
		read -r next _ <<<"$(scrub_of sp0 1 "$grp")"
		assert_ge "$next" $((now + 43200)) "group $grp's first scrub time"
		assert_ge $((now + 129600 + 120)) "$next" \
			"one and a half days past group $grp's first scrub time"
	done
	due_at=$(date +%s)
	ctl set-scrub --sp sp0 --grp 2 --next-age 60 >/dev/null
	# The fake primary's mirror reads a request done at once, so the next
	# pass ends it and sets the next scrub one day on.
	wait_until "$WAIT_SYNCUP" "group 2's scrub asked for, done and ended" \
		scrub_ended sp0 1 2 $((due_at + 86400))
	assert_ge "$(scrub_sched_cnt requested_grp_id 2)" 1 \
		"\`scrubs scheduled\` records asking for group 2"
	assert_ge "$(scrub_sched_cnt ended_grp_ids 2)" 1 \
		"\`scrubs scheduled\` records ending group 2's request"
	# A scrub reports the regions its legs differ in and repairs none: the
	# worker logs the count of a running mirror, once per change (AR16).
	mism=$(scrub_mismatch_cnt 2 3)
	repair_levers '' '' \
		'"2": {"scrub_mismatches": 3, "scrub_mismatch_regions": [4, 9, 12]}'
	wait_until "$WAIT_SHORT" "a \`scrub mismatches\` record of group 2 counting 3" \
		count_gt "$mism" scrub_mismatch_cnt 2 3
	assert_none_for 3 "a second \`scrub mismatches\` record for the same count" \
		count_gt $((mism + 1)) scrub_mismatch_cnt 2 3
	repair_levers '' '' ''
	ctl set-scrub-days --days 0 >/dev/null
	clear_behavior dn2
}

# scrub_of prints one group's scrub schedule (Group.scrub) out of a Slice as
# "<next_epoch> <request_epoch>", zeros where unset.
scrub_of() { # <sp> <slice> <grp id>
	slice_json "$1" "$2" | "$JQ" -r --arg g "$3" '
		[ (.meta_grp_list[]?, .data_grp_list[]?)
		  | select((.grp_id | tostring) == $g) | .scrub ] | first
		| "\((.next_epoch // 0) | tonumber) \((.request_epoch // 0) | tonumber)"'
}

# all_scrub_stamped succeeds once every group of a slice has a next scrub
# time.
all_scrub_stamped() { # <sp> <slice>
	slice_json "$1" "$2" | "$JQ" -e '
		[ (.meta_grp_list[]?, .data_grp_list[]?)
		  | ((.scrub.next_epoch // 0) | tonumber) ] | all(. > 0)' \
		>/dev/null
}

# scrub_ended succeeds once a group stands with no request and a next scrub
# time at or past a given one.
scrub_ended() { # <sp> <slice> <grp id> <next at least>
	local next request
	read -r next request <<<"$(scrub_of "$1" "$2" "$3")"
	[ "$request" = 0 ] && [ "$next" -ge "$4" ]
}

# scrub_sched_cnt counts the `scrubs scheduled` records (dnv-worker.md AR16)
# whose field — requested_grp_id or the list ended_grp_ids — names a group.
scrub_sched_cnt() { # <field> <grp id>
	wcount 'select(.msg == "scrubs scheduled")
		| select(([.[$f]] | flatten | map(tostring)) | index($g))' \
		--arg f "$1" --arg g "$2"
}

# scrub_mismatch_cnt counts the `scrub mismatches` records (dnv-worker.md
# AR16) of one group at one count.
scrub_mismatch_cnt() { # <grp id> <mismatches>
	wcount 'select(.msg == "scrub mismatches")
		| select((.grp_id | tostring) == $g
			and (.mismatches | tostring) == $n)' --arg g "$1" --arg n "$2"
}

# state_rev_ge succeeds once a fake stores a request of one object at
# <revision> or later.
state_rev_ge() { # <agent> <object key> <revision>
	local got
	got=$(state_revision "$1" "$2") || return 1
	[ "$got" != none ] && [ "$got" -ge "$3" ]
}

# state_at_sp_rev succeeds once a fake stores a request of one cntlr at the
# SP's SpRev as it reads at that call, or later: no syncup of the cntlr at an
# older revision is in flight then.
state_at_sp_rev() { # <agent> <object key> <sp id>
	local rev
	rev=$(sp_rev "$3") || return 1
	case "$rev" in
	'' | *[!0-9]*) return 1 ;;
	esac
	state_rev_ge "$1" "$2" "$rev"
}

reaction_skip_ge() { # <n> <kind> <reason>
	count_ge "$1" reaction_skip_cnt "$2" "$3"
}

side_provisioned() { # <sp> <slice> <side id>
	local got
	got=$(slice_json "$1" "$2" | "$JQ" -r --arg s "$3" '
		[ (.meta_grp_list[]?, .data_grp_list[]?) | .leg_list[]? | .side_list[]?
		  | select((.side_id | tostring) == $s) | .provisioned ] | first // false') || return 1
	[ "$got" = true ]
}

# sides_provisioned succeeds once every side named of a slice is
# provisioned.
sides_provisioned() { # <sp> <slice> <side id…>
	local sid
	for sid in "${@:3}"; do
		side_provisioned "$1" "$2" "$sid" || return 1
	done
}

leg_in_list() { # <sp> <slice> <meta|data> <grp id> <leg id>
	active_legs "$1" "$2" "$3" "$4" | awk -v l="$5" '$1 == l { found = 1 }
		END { exit !found }'
}

# ---------------------------------------------------------------------------
# Case H — failover (dnv-worker.md, Integration test plan, Cases)
# ---------------------------------------------------------------------------
#
# Failovers at the shipped default timers, watched through the discovery
# records and the fakes' request records. The CdcEntry lists a cntlr while it
# is enabled and either is the primary or has a zero err_epoch
# (architecture.md [D18]); a fan-out that demotes a primary hands that cntlr
# its demotion at once and holds the sides and the other cntlrs until the
# demotion is applied or the hold's bound passes: DemotionHoldTimeout for a
# takeover, HandoverReleaseTimeout when the demoted cntlr's request carries
# release HOLD, a planned handover's (dnv-worker.md RW22); a threshold
# reaction fires only on an object this coordinator itself last judged
# unhealthy (dnv-worker.md AR10).

# cntlr_key and sp_rev_key spell two keys for mod_rev (architecture.md, Key
# grammar): ids in common.IdKeyFmt, which is how $CID is already spelled, and
# every SP of this suite on shard 00.
cntlr_key() { # <sp id> <cntlr id>
	printf '%s cntlr %s %016x %016x' "$DNV_PREFIX" "$CID" "$1" "$2"
}

sp_rev_key() { # <sp id>
	printf '%s sp_rev 00 %s %016x' "$DNV_PREFIX" "$CID" "$1"
}

# mod_rev prints the etcd mod_revision of one key — the revision of the
# transaction that last wrote it, at the store's head or, given one, at an
# earlier store revision — read with the shipped etcdctl, or fails when the
# read did or the key is absent.
mod_rev() { # <key> [store revision]
	local out rev
	out=$(sshw "$WORK/bin/etcdctl --endpoints $ETCD_ENDPOINTS" \
		"get $(printf '%q' "$1") ${2:+--rev=$2} -w json") || return 1
	rev=$(jq_of "$out" '.kvs[0].mod_revision // empty') || return 1
	case "$rev" in
	'' | *[!0-9]*) return 1 ;;
	esac
	printf '%s' "$rev"
}

# same_txn asserts that the transaction that last wrote the second key wrote
# the first one too: read at the second key's mod_revision, the first key
# carries that mod_revision. The read at that revision leaves out a later
# write of the first key alone, such as the SpRev bumps that move a planned
# handover's phase on within a second of its transaction under the fakes
# (dnv-worker.md RW22).
same_txn() { # <key> <key> <label>
	local first second
	second=$(mod_rev "$2") || die "$3: the mod_revision of '$2' could not be read"
	first=$(mod_rev "$1" "$second") ||
		die "$3: the mod_revision of '$1' at revision $second could not be read"
	assert_eq "$first" "$second" \
		"$3: the mod_revision of '$1' at the mod_revision of '$2'"
}

# cdc_ports prints a CdcEntry's transports as its sorted, comma-joined
# tr_svc_id list — each a CN's own port (cn_port) — or fails when the read
# did; cn_ports spells a set of CN ids the same way.
cdc_ports() { # <cdc key>
	local out
	out=$(ctl get --key "$1") || return 1
	jq_of "$out" '[.nvme_tr_conf_list[]?.tr_svc_id] | sort | join(",")'
}

cn_ports() { # <cn id…>
	local id ports=()
	for id in "$@"; do ports+=("$(cn_port "$id")"); done
	printf '%s\n' "${ports[@]}" | sort | tr '\n' ',' | sed 's/,$//'
}

# cdc_is is the wait_until predicate "the CdcEntry lists exactly these CNs";
# a read that failed keeps the poll running.
cdc_is() { # <cdc key> <cn id…>
	local key=$1 got
	shift
	got=$(cdc_ports "$key") || return 1
	[ "$got" = "$(cn_ports "$@")" ]
}

# cdc_lacks_or_die is the predicate of a negative: whether the CdcEntry lacks
# one CN. It dies on a failed read, as td_created_or_die does: read as an
# empty list, a dropped ssh would decide the negative.
cdc_lacks_or_die() { # <cdc key> <cn id>
	local got
	got=$(cdc_ports "$1") ||
		die "the CdcEntry could not be read: a read that failed lists nothing"
	case ",$got," in
	*",$(cn_port "$2"),"*) return 1 ;;
	esac
	return 0
}

# req_first prints "<epoch> <trace_id>" of the FIRST request one fake received
# for a method whose `.data` matches a filter, or fails while there is none.
# The server interceptor logs a unary request on arrival, before the fake's
# handler runs, so a request the fake then holds (hang_syncup) is timed when
# it arrived.
req_first() { # <agent> <method> <filter over .data> [jq args…]
	local agent=$1 method=$2 filter=$3 line
	shift 3
	line=$(recsr "$(apath "$agent")" \
		'select(.msg == "grpc server request")
		 | select((.method | split("/") | last) == $m)
		 | select(has("data")) | select(.data | '"$filter"')
		 | "\(.time) \(.trace_id)"' --arg m "$method" "$@" | sed -n 1p) ||
		return 1
	[ -n "$line" ] || return 1
	printf '%s %s\n' "$(ts_epoch "${line%% *}")" "${line##* }"
}

# reply_for prints "<epoch> <code>" of the reply one fake logged to the
# request of one trace id — a unary request and its reply share it — the
# code being the reply's agent_reply.code, or fails while there is none: a
# held request has no reply yet, and one that ended on its caller's deadline
# logged an error instead of a message.
reply_for() { # <agent> <method> <trace_id>
	local line
	line=$(recsr "$(apath "$1")" \
		'select(.msg == "grpc server reply")
		 | select((.method | split("/") | last) == $m)
		 | select(.trace_id == $t) | select(has("data"))
		 | "\(.time) \(.data.agent_reply.code // 0)"' \
		--arg m "$2" --arg t "$3" | sed -n 1p) || return 1
	[ -n "$line" ] || return 1
	printf '%s %s\n' "$(ts_epoch "${line%% *}")" "${line##* }"
}

# replied_before asserts that one fake answered a request, with code 0, no
# later than a given epoch: the barrier between two requests, read from the
# records of the fakes that received them.
replied_before() { # <agent> <method> <"epoch trace_id" of the request> <epoch> <label>
	local reply
	reply=$(reply_for "$1" "$2" "${3##* }") ||
		die "$5: $1 has no reply to the $2 of trace ${3##* }"
	assert_eq "${reply##* }" 0 "$5: the code of $1's reply"
	ts_ge "$4" "${reply%% *}" ||
		die "$5: $1 replied at ${reply%% *}, after $4"
}

# epoch_delta and epoch_min compute on the epochs req_first and reply_for
# print. printf keeps the fraction, which awk's print would round to six
# significant digits.
epoch_delta() { # <later> <earlier>
	awk -v a="$1" -v b="$2" 'BEGIN { printf "%.3f", a - b }'
}

epoch_min() { # <epoch> <epoch>
	awk -v a="$1" -v b="$2" 'BEGIN { printf "%.6f", (a < b ? a : b) }'
}

# reaction_revision prints the `revision` of the n-th `reaction applied`
# record of one kind, over every worker log of the case in time order: the
# SpRev the coordinator read back right after the reaction's STM. It fails
# when there is no n-th record, and when any one log could not be read, as
# wcount does: a log left out of the merge would move the n-th record.
reaction_revision() { # <kind> <n from 1>
	local w t r out all= line
	for w in "${SEEN_WORKERS[@]}"; do
		out=$(recsr "$(wpath "$w")" \
			'select(.msg == "reaction applied") | select(.kind == $k)
			 | "\(.time) \(.revision)"' --arg k "$1") || return 1
		all+="$out"$'\n'
	done
	line=$(printf '%s' "$all" | while read -r t r; do
		if [ -n "$t" ]; then printf '%s %s\n' "$(ts_epoch "$t")" "$r"; fi
	done | sort -n | sed -n "${2}p") || return 1
	[ -n "$line" ] || return 1
	printf '%s\n' "${line##* }"
}

# want_number dies unless a revision or an err_epoch read back is a plain
# non-zero number: a wait for "set" is met by a failed read too, and a 0
# would put every compare against it in 1970 (case D step 2).
want_number() { # <value> <label>
	case "$1" in
	'' | 0 | *[!0-9]*) die "$2 read back as '$1'" ;;
	esac
}

reaction_any_cnt() { wcount 'select(.msg == "reaction applied")'; }

# cntlr_health_cnt counts the `health changed` records (dnv-worker.md, Log
# records) of one cntlr for one reason, over every worker log of the case
# or, given a worker, over that worker's log alone.
cntlr_health_cnt() { # <sp id> <cntlr id> <reason> [worker]
	local filter='select(.msg == "health changed" and .record == "cntlr")
		| select((.sp_id | tostring) == $sp and (.cntlr_id | tostring) == $c
			and .reason == $rea)'
	if [ $# -ge 4 ]; then
		count_recs "$(wpath "$4")" "$filter" \
			--arg sp "$1" --arg c "$2" --arg rea "$3"
	else
		wcount "$filter" --arg sp "$1" --arg c "$2" --arg rea "$3"
	fi
}

# demotion_unsynced_cnt counts the `sp demotion unsynced` records of one SP
# at one revision (dnv-worker.md RW22: the demotion hold ended by its wait)
# and, given a list, only those whose cntlr_ids — the demoted cntlrs that had
# not reported — are exactly that comma-joined list.
demotion_unsynced_cnt() { # <sp id> <revision> [cntlr ids]
	wcount 'select(.msg == "sp demotion unsynced")
		| select((.sp_id | tostring) == $sp and (.revision | tostring) == $r)
		| select($ids == "*"
			or ((.cntlr_ids // []) | map(tostring) | join(",")) == $ids)' \
		--arg sp "$1" --arg r "$2" --arg ids "${3-*}"
}

demotion_unsynced_all() { wcount 'select(.msg == "sp demotion unsynced")'; }

# stored_interval prints one health_check_conf member of the case's
# ClusterConf as workerctl stored it.
stored_interval() { # <member>
	ctl get --key "$DNV_PREFIX cluster_conf $CLUSTER" |
		"$JQ" -r --arg f "$1" '.health_check_conf[$f]'
}

case_failover() {
	CASE=failover
	local hc=$DEFAULT_HC_INTERVAL pt=$DEFAULT_PRIMARY_UNHEALTHY
	local hold=$DEMOTION_HOLD
	local at_rev='(.revision | tostring) == $r'
	local promotes="$at_rev and (.cntlr.primary // false)"
	local demotes="$at_rev and ((.cntlr.primary // false) | not)"
	local i member

	stage 1 "the fixture at the default timers: sp0 with three cntlrs, td0 and ss0"
	new_cluster failover --dn-interval 0 --cn-interval 0 \
		--side-interval 0 --cntlr-interval 0
	for member in dn_interval cn_interval side_interval cntlr_interval; do
		assert_eq "$(stored_interval "$member")" "$hc" \
			"health_check_conf.$member stored for a 0 (the default)"
	done
	# Stage 6 rests on it: the second missed round, which a failover also
	# needs (dnv-worker.md AR10), comes about two intervals after the first,
	# so a primary that misses every round fails over at its threshold
	# (architecture.md, Common validation).
	assert_ge "$pt" $((2 * hc)) \
		"the default primary threshold against two default check intervals"
	put_dn 1 8
	put_dn 2 8
	for i in 1 2 3; do put_cn "$i" 64; done
	# No --thresholds: the pool reads every default. The cntlr, side and leg
	# ones are minutes long, so nothing replaces a cntlr or repairs a leg
	# inside the case: only failovers move a role.
	ctl put-sp --name sp0 --id 1 --shard 00 --slots 0,1,2 --level 0 \
		--lwm "$LWM" \
		--cntlr 1:1:0:true --cntlr 2:2:1:false --cntlr 3:3:2:false \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:2 \
		--leg 1:1:0 --leg 1:2:1 --leg 2:3:0 --leg 2:4:1 \
		--side 1:1:1 --side 2:2:2 --side 3:3:1 --side 4:4:2
	assert_field "$(ctl get-sp --sp sp0)" \
		'.sp_conf.event_threshold.primary_unhealthy | tostring' 0 \
		"sp0's stored primary threshold (0: the default applies)"
	ctl put-td --sp sp0 --name td0 --id "$TD_ID" --size 10737418240
	local ss_out cdc_key
	ss_out=$(ctl put-ss --sp sp0 --nqn "$NQN_PREFIX:ss0" --id "$SS_ID" \
		--ns "$NS_ID:1:$TD_ID")
	cdc_key=$(jq_of "$ss_out" .cdc_key)
	case "$cdc_key" in
	"$DNV_PREFIX cdc "*) ;;
	*) die "put-ss printed no CdcEntry key: $ss_out" ;;
	esac
	wait_until "$WAIT_SYNCUP" "every side of slice 1 provisioned" \
		all_provisioned sp0 1
	wait_until $((2 * hc + WAIT_SHORT)) "td0 created true" td_created sp0 td0
	# A settling primary is held to the cntlr threshold (AR5); every
	# threshold this case times is a settled primary's.
	wait_until $((2 * hc + WAIT_SHORT)) "C1 settled (settling false)" \
		cntlr_settled sp0 1
	assert_eq "$(cdc_ports "$cdc_key")" "$(cn_ports 1 2 3)" \
		"the CdcEntry lists the primary and both clean standbys"
	mod_rev "$(sp_rev_key 1)" >/dev/null ||
		die "no SpRev key at '$(sp_rev_key 1)': the spelling mod_rev compares by"

	stage 2 "a hung standby leaves the CdcEntry and comes back, with no bump and no reaction"
	# The listing rule rides the health write: the STM that sets or clears
	# a standby's err_epoch rewrites the entry, so the two keys carry one
	# mod_revision, and no health write bumps SpRev (HL3).
	wait_until $((3 * hc + WAIT_SHORT)) "slice 1 settled (AR15)" \
		slice_settled sp0 1
	local sprev reactions c2_unreach c2_recov
	sprev=$(sp_rev 1)
	reactions=$(reaction_any_cnt)
	c2_unreach=$(cntlr_health_cnt 1 2 unreachable)
	c2_recov=$(cntlr_health_cnt 1 2 recovered)
	set_behavior cn1 <<'EOF'
{"objects": {"cntlr 1:2": {"hang": true}}}
EOF
	wait_until $((2 * hc + WAIT_SHORT)) "C2 err_epoch set by its missed round" \
		cntlr_epoch_set sp0 2
	same_txn "$(cntlr_key 1 2)" "$cdc_key" "C2 turned unhealthy"
	assert_eq "$(cdc_ports "$cdc_key")" "$(cn_ports 1 3)" \
		"the CdcEntry while C2 is unhealthy"
	assert_ge "$(cntlr_health_cnt 1 2 unreachable)" $((c2_unreach + 1)) \
		"health changed record=cntlr reason=unreachable for C2"
	clear_behavior cn1
	wait_until $((2 * hc + WAIT_SHORT)) "C2 err_epoch cleared" \
		cntlr_epoch_clear sp0 2
	same_txn "$(cntlr_key 1 2)" "$cdc_key" "C2 clean again"
	assert_eq "$(cdc_ports "$cdc_key")" "$(cn_ports 1 2 3)" \
		"the CdcEntry once C2 is clean again"
	assert_ge "$(cntlr_health_cnt 1 2 recovered)" $((c2_recov + 1)) \
		"health changed record=cntlr reason=recovered for C2"
	assert_eq "$(sp_rev 1)" "$sprev" "SpRev across the standby's round trip"
	assert_eq "$(reaction_any_cnt)" "$reactions" \
		"reactions while a standby was unhealthy"

	stage 3 "an unhealthy primary with no candidate keeps its record (AR5)"
	# Both standbys go first, each its own way. C3 reports its subsystem
	# ERROR, a row every cntlr reports, primary or standby, so every reply of
	# it carries the row — its Check rounds and the syncup the failover of
	# stage 4 sends it alike — and it stays unhealthy and unlisted through
	# that failover; a hung standby would answer the syncup and read clean
	# for a round. A store row would not do: the fake, as the cn agent,
	# reports one on a primary alone (dnv-worker.md, Integration test plan,
	# The fake agent).
	set_behavior cn1 <<'EOF'
{"objects": {"cntlr 1:2": {"hang": true}}}
EOF
	set_behavior cn2 <<EOF
{"objects": {"cntlr 1:3": {"rows": {"ss_id_to_subsystem.$((SS_ID))":
  {"status": "ERROR", "details": "subsystem gone"}}}}}
EOF
	wait_until $((2 * hc + WAIT_SHORT)) "C2 err_epoch set" cntlr_epoch_set sp0 2
	wait_until $((2 * hc + WAIT_SHORT)) "C3 err_epoch set" cntlr_epoch_set sp0 3
	wait_until "$WAIT_SHORT" "the CdcEntry to list the primary alone" \
		cdc_is "$cdc_key" 1
	local skips failovers cdc_rev
	skips=$(reaction_skip_cnt failover "no candidate")
	failovers=$(reaction_cnt failover)
	cdc_rev=$(mod_rev "$cdc_key") ||
		die "the CdcEntry's mod_revision could not be read"
	# C1 stalls the way a stopped cn agent does: neither its Check rounds
	# nor its syncups are answered.
	set_behavior cn0 <<'EOF'
{"objects": {"cntlr 1:1": {"hang": true, "hang_syncup": true}}}
EOF
	wait_until $((2 * hc + WAIT_SHORT)) "C1 err_epoch set by its missed round" \
		cntlr_epoch_set sp0 1
	wait_until $((pt + 2 * hc + WAIT_SHORT)) \
		"reaction skipped kind=failover reason=no candidate" \
		reaction_skip_ge $((skips + 1)) failover "no candidate"
	# A serving primary is never taken away from the hosts: listed while it
	# is the primary, whatever its err_epoch — and the entry was not even
	# rewritten for a moment, since no transaction has touched it.
	assert_none_for $((pt + hc)) "the unhealthy primary leaving the CdcEntry" \
		cdc_lacks_or_die "$cdc_key" 1
	assert_eq "$(mod_rev "$cdc_key")" "$cdc_rev" \
		"the CdcEntry's mod_revision while the primary is unhealthy"
	assert_eq "$(reaction_cnt failover)" "$failovers" \
		"failovers with no candidate"
	assert_eq "$(cntlr_field sp0 1 primary)" true \
		"C1 primary with no candidate"

	stage 4 "a hung primary fails over: its demotion, the sides a DemotionHoldTimeout later, then the promotion"
	# C2 comes back clean, a candidate again, and the next pass fails C1
	# over (AR5): C1's missed rounds are this coordinator's own verdict
	# (dnv-worker.md AR10).
	local unsynced rev
	unsynced=$(demotion_unsynced_all)
	clear_behavior cn1
	wait_until $((2 * hc + WAIT_SHORT)) "C2 err_epoch cleared" \
		cntlr_epoch_clear sp0 2
	wait_until $((2 * hc + WAIT_SHORT)) "reaction applied kind=failover" \
		reaction_ge $((failovers + 1)) failover
	rev=$(reaction_revision failover $((failovers + 1))) ||
		die "failover $((failovers + 1)) of the case has no revision:" \
			"a worker log could not be read, or it holds no such record"
	want_number "$rev" "the failover record's revision"
	log "  the failover's STM bumped SpRev to $rev"
	assert_eq "$(sp_rev 1)" "$rev" "SpRev right after the failover"
	# The failover's own STM took C1 out of the entry (architecture.md
	# [D18]): a demoted cntlr with an err_epoch is a standby the rule does
	# not list, and C1, stalled, has written nothing since its missed round.
	same_txn "$(sp_rev_key 1)" "$cdc_key" "the failover"
	assert_eq "$(cdc_ports "$cdc_key")" "$(cn_ports 2)" \
		"the CdcEntry after the failover (C1 demoted and unhealthy, C3 unhealthy)"
	assert_eq "$(cntlr_field sp0 1 primary)" false \
		"C1 primary after the failover"
	assert_eq "$(cntlr_field sp0 2 primary)" true \
		"C2 primary after the failover"
	# Read, not cntlr_epoch_set: that predicate takes a failed read for "set".
	local stalled_epoch
	stalled_epoch=$(cntlr_field sp0 1 err_epoch)
	want_number "$stalled_epoch" "C1's err_epoch while it stalls"

	log "  4.1: the order, read from the fakes' request records"
	wait_until $((hold + 2 * hc + WAIT_SHORT)) \
		"cn1: the SyncupCntlr promoting C2 at revision $rev" \
		req_ge 1 cn1 SyncupCntlr "$promotes" --arg r "$rev"
	wait_until "$WAIT_SHORT" "cn2: a SyncupCntlr at revision $rev" \
		req_ge 1 cn2 SyncupCntlr "$at_rev" --arg r "$rev"
	local dem pro c3 sid dir first_side gap
	local -A side_req=()
	dem=$(req_first cn0 SyncupCntlr "$demotes" --arg r "$rev") ||
		die "cn0 received no demotion of C1 at revision $rev"
	# The fence of the new term, C2's host NQN of the failover's revision,
	# is what tells the sides of the failover (RW24): S1 and S3 on dn 1
	# (fake dn0), S2 and S4 on dn 2 (fake dn1).
	for sid in 1 2 3 4; do
		dir=$(dn_dir $((2 - sid % 2)))
		side_req[$sid]=$(req_first "$dir" SyncupSide \
			"$at_rev and (.side_pointer.side_id | tostring) == \$s
			 and $SIDE_FENCE_JQ" --arg r "$rev" --arg s "$sid" \
			--arg t "$rev" --arg h "$(fence_tail 2 "$rev")") ||
			die "$dir received no SyncupSide of S$sid with C2's fence of term $rev"
	done
	pro=$(req_first cn1 SyncupCntlr "$promotes" --arg r "$rev") ||
		die "cn1 received no promotion of C2 at revision $rev"
	c3=$(req_first cn2 SyncupCntlr "$at_rev" --arg r "$rev") ||
		die "cn2 received no SyncupCntlr at revision $rev"
	first_side=${side_req[1]%% *}
	for sid in 2 3 4; do
		first_side=$(epoch_min "$first_side" "${side_req[$sid]%% *}")
	done
	gap=$(epoch_delta "$first_side" "${dem%% *}")
	log "  C1's demotion at ${dem%% *}, the first side $gap s later"
	# Nobody answers the demotion, so RW22's demotion hold keeps the sides back
	# for its whole wait: not less — its timer is armed a moment before the
	# demotion leaves, and RW14's interval-long bound is shorter — and not the
	# syncup deadline (RW5) the demotion call itself waits out; the upper bound
	# allows a busy coordinator.
	awk -v g="$gap" -v h="$hold" 'BEGIN { exit !(g >= h - 0.3 && g <= h + 1.5) }' ||
		die "the sides were told the failover $gap s after C1's demotion," \
			"want DemotionHoldTimeout ($hold s)"
	assert_eq "$(demotion_unsynced_cnt 1 "$rev" 1)" 1 \
		"sp demotion unsynced records at revision $rev naming C1"
	assert_eq "$(demotion_unsynced_all)" $((unsynced + 1)) \
		"sp demotion unsynced records of the stage"
	# RW24's fence round then holds the cntlrs until every side answered
	# the revision with the fence confirmed, and the promotion relays the
	# four confirmations at the new term.
	for sid in 1 2 3 4; do
		dir=$(dn_dir $((2 - sid % 2)))
		replied_before "$dir" SyncupSide "${side_req[$sid]}" "${pro%% *}" \
			"S$sid before C2's promotion"
		replied_before "$dir" SyncupSide "${side_req[$sid]}" "${c3%% *}" \
			"S$sid before C3's syncup"
	done
	req_ge 1 cn1 SyncupCntlr "$promotes and ([(.leg_id_to_fence // {})[]
		| select((.term | tostring) == \$r
		         and (.host_nqn // \"\" | endswith(\$h)))] | length) == 4" \
		--arg r "$rev" --arg h "$(fence_tail 2 "$rev")" ||
		die "cn1: no promotion of C2 at revision $rev relays the four legs' fences"
	assert_ge "$(wcount 'select(.msg == "sp fence round ended")
		| select((.sp_id | tostring) == "1" and (.term | tostring) == $t)' \
		--arg t "$rev")" 1 "sp fence round ended records of term $rev"

	log "  4.2: C1 resumes: it applies the held demotion and is listed again as a clean standby"
	local c1_recov reply
	c1_recov=$(cntlr_health_cnt 1 1 recovered)
	clear_behavior cn0
	wait_until $((2 * hc + WAIT_SHORT)) "C1 err_epoch cleared" \
		cntlr_epoch_clear sp0 1
	reply=$(reply_for cn0 SyncupCntlr "${dem##* }") ||
		die "cn0: the held demotion of C1 was never answered"
	assert_eq "${reply##* }" 0 "cn0: the code of the reply to the held demotion"
	assert_ge "$(cntlr_health_cnt 1 1 recovered)" $((c1_recov + 1)) \
		"health changed record=cntlr reason=recovered for C1"
	wait_until "$WAIT_SHORT" "the CdcEntry to list C1 and C2" \
		cdc_is "$cdc_key" 1 2
	clear_behavior cn2
	wait_until $((2 * hc + WAIT_SHORT)) "C3 err_epoch cleared" \
		cntlr_epoch_clear sp0 3
	wait_until "$WAIT_SHORT" "the CdcEntry to list all three cntlrs" \
		cdc_is "$cdc_key" 1 2 3

	stage 5 "a reachable primary's demotion releases its sides at once: the planned handover (dnv-worker.md RW22)"
	# The disabled trigger moves C2's role at the next pass, with no
	# threshold (AR5). C2 is healthy and serves its term, so the role moves
	# by a planned handover: its transaction makes C2 a standby whose
	# request carries release HOLD, which C2 answers released at once,
	# ending the demotion hold; the fence round and the promotion follow,
	# and once C1 serves the new term C2 is sent release FLIP. The disable
	# is workerctl's raw write, which leaves the CdcEntry as it is; the
	# handover's STM unlists the disabled cntlr.
	local dis_rev handovers
	failovers=$(reaction_cnt failover)
	handovers=$(reaction_cnt handover)
	unsynced=$(demotion_unsynced_all)
	dis_rev=$(ctl set-cntlr --sp sp0 --id 2 --disabled=true | "$JQ" -r .sp_rev)
	want_number "$dis_rev" "the disable's SpRev"
	wait_until $((2 * hc + WAIT_SHORT)) \
		"reaction applied kind=handover (C2 disabled)" \
		reaction_ge $((handovers + 1)) handover
	rev=$(reaction_revision handover $((handovers + 1))) ||
		die "handover $((handovers + 1)) of the case has no revision:" \
			"a worker log could not be read, or it holds no such record"
	want_number "$rev" "the handover record's revision"
	[ "$rev" -gt "$dis_rev" ] ||
		die "the handover's revision $rev is not past the disable's $dis_rev"
	assert_eq "$(reaction_cnt failover)" "$failovers" \
		"failovers of a healthy disabled primary (a handover, no takeover)"
	assert_eq "$(cntlr_field sp0 1 primary)" true \
		"C1, the lowest clean standby, primary after the handover"
	same_txn "$(sp_rev_key 1)" "$cdc_key" "the handover of the disabled primary"
	assert_eq "$(cdc_ports "$cdc_key")" "$(cn_ports 1 3)" \
		"the CdcEntry after the handover (C2 disabled)"
	wait_until $((FENCE_ROUND_INTERVALS * hc + WAIT_SHORT)) \
		"cn0: the SyncupCntlr promoting C1 at revision $rev" \
		req_ge 1 cn0 SyncupCntlr "$promotes" --arg r "$rev"
	dem=$(req_first cn1 SyncupCntlr \
		"$demotes and .release == \"RELEASE_MODE_HOLD\"" --arg r "$rev") ||
		die "cn1 received no demotion of C2 with release HOLD at revision $rev"
	for sid in 1 2 3 4; do
		dir=$(dn_dir $((2 - sid % 2)))
		side_req[$sid]=$(req_first "$dir" SyncupSide \
			"$at_rev and (.side_pointer.side_id | tostring) == \$s
			 and $SIDE_FENCE_JQ" --arg r "$rev" --arg s "$sid" \
			--arg t "$rev" --arg h "$(fence_tail 1 "$rev")") ||
			die "$dir received no SyncupSide of S$sid with C1's fence of term $rev"
	done
	pro=$(req_first cn0 SyncupCntlr "$promotes" --arg r "$rev") ||
		die "cn0 received no promotion of C1 at revision $rev"
	first_side=${side_req[1]%% *}
	for sid in 2 3 4; do
		first_side=$(epoch_min "$first_side" "${side_req[$sid]%% *}")
	done
	replied_before cn1 SyncupCntlr "$dem" "$first_side" \
		"C2's release HOLD answered before any side was told"
	assert_ge "$(replies cn1 SyncupCntlr \
		'(.revision | tostring) == $r and (.cntlr_info.released | tostring) == $r' \
		--arg r "$rev")" 1 "cn1: replies reporting C2 released at term $rev"
	gap=$(epoch_delta "$first_side" "${dem%% *}")
	log "  C2's release HOLD at ${dem%% *}, answered, the first side $gap s later"
	awk -v g="$gap" -v h="$hold" 'BEGIN { exit !(g < h / 2) }' ||
		die "the sides waited $gap s for an answered demotion," \
			"want well under DemotionHoldTimeout ($hold s)"
	for sid in 1 2 3 4; do
		dir=$(dn_dir $((2 - sid % 2)))
		replied_before "$dir" SyncupSide "${side_req[$sid]}" "${pro%% *}" \
			"S$sid before C1's promotion"
	done
	assert_eq "$(demotion_unsynced_cnt 1 "$rev")" 0 \
		"sp demotion unsynced records at revision $rev"
	assert_eq "$(demotion_unsynced_all)" "$unsynced" \
		"sp demotion unsynced records of the stage"
	wait_until $((FENCE_ROUND_INTERVALS * hc + WAIT_SHORT)) \
		"cn1: C2's standby request with release FLIP once C1 serves" \
		req_ge 1 cn1 SyncupCntlr \
		'((.cntlr.primary // false) | not) and .release == "RELEASE_MODE_FLIP"'

	stage 6 "the primary threshold is two rounds: one missed round followed by an answer, prompt or late, or by refused replies, never fails over, every round missed does (AR5, AR10)"
	wait_until $((2 * hc + WAIT_SHORT)) "C1 settled after its promotion" \
		cntlr_settled sp0 1
	log "  6.1: one missed round, the next one answered"
	local c1_unreach
	failovers=$(reaction_cnt failover)
	c1_unreach=$(cntlr_health_cnt 1 1 unreachable)
	c1_recov=$(cntlr_health_cnt 1 1 recovered)
	# hang_rounds holds exactly one round until the worker times it out, so
	# the miss does not depend on how fast this script polls.
	set_behavior cn0 <<'EOF'
{"objects": {"cntlr 1:1": {"hang_rounds": 1}}}
EOF
	wait_until $((3 * hc + WAIT_SHORT)) "C1 unreachable for the held round" \
		count_gt "$c1_unreach" cntlr_health_cnt 1 1 unreachable
	wait_until $((2 * hc + WAIT_SHORT)) "C1 recovered at the round after it" \
		count_gt "$c1_recov" cntlr_health_cnt 1 1 recovered
	# The err_epoch is whole seconds, and the next round goes one interval
	# after the missed one timed out (RW8): its prompt clean verdict
	# replaces the unhealthy one in the memo before now - err_epoch can
	# reach the threshold. So the threshold alone keeps the failover back
	# here; the steps after it need the run of two unhealthy rounds
	# (dnv-worker.md AR10).
	assert_none_for $((2 * pt + 2 * hc)) "a failover on one missed round" \
		reaction_ge $((failovers + 1)) failover
	assert_eq "$(cntlr_health_cnt 1 1 unreachable)" $((c1_unreach + 1)) \
		"C1's unreachable records (one round held)"
	assert_eq "$(cntlr_field sp0 1 primary)" true \
		"C1 primary after one missed round"
	assert_eq "$(cntlr_field sp0 1 err_epoch)" 0 \
		"C1's err_epoch after one missed round"

	log "  6.2: one missed round, the next one answered late"
	local late_ms
	c1_unreach=$(cntlr_health_cnt 1 1 unreachable)
	c1_recov=$(cntlr_health_cnt 1 1 recovered)
	# The round after the held one is answered just inside the round
	# timeout, as a busy agent answers. With whole-second epochs the
	# err_epoch can then pass the threshold for part of a second before the
	# clean verdict clears it, and a pass, one per interval, falls in that
	# part only in some runs: this step shows that a late answer fails no
	# primary over, and the refused replies of the next step pin the run of
	# two (dnv-worker.md AR10). Only that one round is late.
	late_ms=$((hc * 1000 - 300))
	set_behavior cn0 <<EOF
{"objects": {"cntlr 1:1": {"hang_rounds": 1, "delay_rounds_ms": $late_ms}}}
EOF
	wait_until $((3 * hc + WAIT_SHORT)) "C1 unreachable for the held round" \
		count_gt "$c1_unreach" cntlr_health_cnt 1 1 unreachable
	wait_until $((2 * hc + WAIT_SHORT)) \
		"C1 recovered at the late round after it" \
		count_gt "$c1_recov" cntlr_health_cnt 1 1 recovered
	clear_behavior cn0
	assert_none_for $((2 * pt + 2 * hc)) \
		"a failover on one missed round and a late answer" \
		reaction_ge $((failovers + 1)) failover
	assert_eq "$(cntlr_health_cnt 1 1 unreachable)" $((c1_unreach + 1)) \
		"C1's unreachable records (one round held, the next late)"
	assert_eq "$(cntlr_field sp0 1 primary)" true \
		"C1 primary after one missed round and a late answer"

	log "  6.3: one missed round, then only refused replies"
	local c1_held
	c1_unreach=$(cntlr_health_cnt 1 1 unreachable)
	c1_recov=$(cntlr_health_cnt 1 1 recovered)
	# A refused reply is no health verdict (HL2): it neither ends the run
	# of one the held round starts nor clears the err_epoch, which passes
	# the threshold while C1 is still judged unhealthy. From then on every
	# pass is held back by the run of two alone (dnv-worker.md AR10).
	set_behavior cn0 <<'EOF'
{"objects": {"cntlr 1:1": {"hang_rounds": 1, "reply_code": 2}}}
EOF
	wait_until $((3 * hc + WAIT_SHORT)) "C1 unreachable for the held round" \
		count_gt "$c1_unreach" cntlr_health_cnt 1 1 unreachable
	assert_none_for $((2 * pt + 2 * hc)) \
		"a failover on one missed round and refused replies" \
		reaction_ge $((failovers + 1)) failover
	c1_held=$(cntlr_field sp0 1 err_epoch)
	want_number "$c1_held" "C1's err_epoch across the refused replies"
	clear_behavior cn0
	wait_until $((2 * hc + WAIT_SHORT)) "C1 recovered once it answers" \
		count_gt "$c1_recov" cntlr_health_cnt 1 1 recovered
	assert_eq "$(cntlr_health_cnt 1 1 unreachable)" $((c1_unreach + 1)) \
		"C1's unreachable records (one round held, the rest refused)"
	assert_eq "$(cntlr_field sp0 1 primary)" true \
		"C1 primary after one missed round and refused replies"

	log "  6.4: every round missed"
	local c1_epoch failover_at
	set_behavior cn0 <<'EOF'
{"objects": {"cntlr 1:1": {"hang": true}}}
EOF
	wait_until $((2 * hc + WAIT_SHORT)) "C1 err_epoch set" cntlr_epoch_set sp0 1
	c1_epoch=$(cntlr_field sp0 1 err_epoch)
	want_number "$c1_epoch" "C1's err_epoch"
	wait_until $((pt + 2 * hc + WAIT_SHORT)) "reaction applied kind=failover" \
		reaction_ge $((failovers + 1)) failover
	# Timed against the epoch the worker stamped, as case D step 2 times
	# its failover. AR5 fires at the first pass after the threshold has run
	# out and the second missed round has been judged (dnv-worker.md AR10).
	# That round times out about two intervals after the first, which can
	# be up to a second past the threshold, because err_epoch drops the
	# fraction of its second. So the failover lands within one interval
	# and a second of the threshold.
	failover_at=$(reaction_epochs failover | sed -n "$((failovers + 1))p")
	[ -n "$failover_at" ] || die "no failover record to time"
	ts_ge "$failover_at" $((c1_epoch + pt)) ||
		die "the failover ran at $failover_at, before C1's err_epoch" \
			"$c1_epoch + the ${pt}s primary threshold"
	ts_lt "$failover_at" $((c1_epoch + pt + hc + 2)) ||
		die "the failover ran at $failover_at, later than one interval" \
			"and two seconds past C1's err_epoch $c1_epoch + the" \
			"${pt}s primary threshold"
	wait_until "$WAIT_SHORT" "C3 primary true" cntlr_is_primary sp0 3
	clear_behavior cn0
	wait_until $((2 * hc + WAIT_SHORT)) "C1 err_epoch cleared" \
		cntlr_epoch_clear sp0 1
	wait_until "$WAIT_SHORT" "the CdcEntry to list C1 and C3" \
		cdc_is "$cdc_key" 1 3

	stage 7 "after a handoff a stale err_epoch fires nothing before the new owner's own verdict (dnv-worker.md AR10)"
	wait_until $((2 * hc + WAIT_SHORT)) "C3 settled after its promotion" \
		cntlr_settled sp0 3
	# The epoch is the current owner's own verdict, written while sp_level
	# suppresses every reaction (AR3).
	ctl set-level --sp sp0 --level 48
	set_behavior cn2 <<EOF
{"objects": {"cntlr 1:3": {"rows": {"ss_id_to_subsystem.$((SS_ID))":
  {"status": "ERROR", "details": "subsystem gone"}}}}}
EOF
	wait_until $((2 * hc + WAIT_SHORT)) "C3 err_epoch set under suppression" \
		cntlr_epoch_set sp0 3
	local c3_epoch refused
	c3_epoch=$(cntlr_field sp0 3 err_epoch)
	want_number "$c3_epoch" "C3's err_epoch"
	# From here on C3 answers nothing anyone can judge: a rejected reply
	# neither sets nor clears (HL2), so the epoch outlives its writer.
	refused=$(replies cn2 SyncupCntlr '(.agent_reply.code // 0) == 2')
	set_behavior cn2 <<'EOF'
{"objects": {"cntlr 1:3": {"reply_code": 2}}}
EOF
	wait_until $((2 * hc + WAIT_SHORT)) "cn2: a SyncupCntlr refused with code 2" \
		reply_gt "$refused" cn2 SyncupCntlr '(.agent_reply.code // 0) == 2'
	local owner new_owner new8 lift level new_init now_at
	reactions=$(reaction_any_cnt)
	owner=$(owner_of sp 00)
	[ -n "$owner" ] || die "no owner for (sp, 00)"
	log "  (sp, 00) is owned by $owner"
	sig_dir "$owner" KILL
	wait_gone "$owner" "$WAIT_SHORT"
	# Lifted while (sp, 00) has no owner: the next owner finds the SP
	# unsuppressed, C3's err_epoch past the threshold, C3 settled and C1 a
	# clean candidate — everything a pass reads but a verdict of its own.
	lift=$(ctl set-level --sp sp0 --level 0)
	level=$(jq_of "$lift" .sp_level)
	wait_until "$WAIT_MEMBERSHIP" "another worker to own (sp, 00)" \
		shard_owner_changed sp 00 "$owner"
	new_owner=$(owner_of sp 00)
	new8=$(seed8 "$new_owner")
	log "  (sp, 00) moved to $new_owner"
	wait_until "$WAIT_MEMBERSHIP" "cn2: CheckCntlr rounds from the new owner" \
		trace_req_ge 1 cn2 CheckCntlr "$new8"
	assert_none_for $((3 * hc + 2)) \
		"a reaction before the new owner judged C3 itself" \
		count_gt "$reactions" reaction_any_cnt
	# Not vacuous: every other input of AR5's threshold arm says fail over.
	assert_eq "$(cntlr_field sp0 3 err_epoch)" "$c3_epoch" \
		"C3's err_epoch across the handoff"
	assert_eq "$(cntlr_field sp0 3 primary)" true "C3 primary across the handoff"
	assert_eq "$(cntlr_field sp0 3 settling)" false "C3 settled across the handoff"
	assert_eq "$(cntlr_field sp0 1 err_epoch)" 0 "C1, the candidate, clean"
	assert_eq "$(cntlr_field sp0 1 disabled)" false "C1, the candidate, enabled"
	assert_field "$(ctl get-sp --sp sp0)" .sp_conf.sp_level "$level" \
		"sp0's sp_level after the lift"
	now_at=$(server_now)
	ts_ge "$(ts_epoch "$now_at")" $((c3_epoch + pt)) ||
		die "C3's err_epoch $c3_epoch is not past the threshold at $now_at"

	log "  7.2: C3 answers again: the new owner's first verdict clears it"
	# A clean verdict of a monitor that has written nothing yet says
	# initial, though it clears the old owner's epoch (dnv-worker.md, Log
	# records): every C3 reply the new owner got before was refused, and a
	# refused reply is no verdict (dnv-worker.md HL2).
	new_init=$(cntlr_health_cnt 1 3 initial "$new_owner")
	clear_behavior cn2
	wait_until $((2 * hc + WAIT_SHORT)) "C3 err_epoch cleared" \
		cntlr_epoch_clear sp0 3
	assert_ge "$(cntlr_health_cnt 1 3 initial "$new_owner")" \
		$((new_init + 1)) \
		"health changed record=cntlr reason=initial for C3 in $new_owner's log"
	assert_eq "$(reaction_any_cnt)" "$reactions" "reactions across the handoff"

	stage 8 "a verdict that writes nothing still counts (dnv-worker.md AR10, HL3)"
	# A planted err_epoch — what another observer would have written — is
	# no verdict of this coordinator's and fires nothing on its own, even
	# right after the coordinator judged C3 unhealthy and then clean: the
	# clean verdict took C3 out of its memo and ended C3's run of unhealthy
	# rounds (dnv-worker.md AR10). Its passes hand the record to C3's
	# monitor (HL3), so C3's next unhealthy rounds are no transition and
	# write nothing, and the failover follows the second of them all the
	# same. The age is past the primary threshold and short of the cntlr one.
	local c3_unreach c3_recov
	c3_unreach=$(cntlr_health_cnt 1 3 unreachable "$new_owner")
	c3_recov=$(cntlr_health_cnt 1 3 recovered "$new_owner")
	set_behavior cn2 <<'EOF'
{"objects": {"cntlr 1:3": {"hang_rounds": 1}}}
EOF
	wait_until $((3 * hc + WAIT_SHORT)) "C3 unreachable for one held round" \
		count_gt "$c3_unreach" cntlr_health_cnt 1 3 unreachable "$new_owner"
	wait_until $((2 * hc + WAIT_SHORT)) "C3 recovered at the round after it" \
		count_gt "$c3_recov" cntlr_health_cnt 1 3 recovered "$new_owner"
	refused=$(replies cn2 SyncupCntlr '(.agent_reply.code // 0) == 2')
	set_behavior cn2 <<'EOF'
{"objects": {"cntlr 1:3": {"reply_code": 2}}}
EOF
	wait_until $((2 * hc + WAIT_SHORT)) "cn2: a SyncupCntlr refused with code 2" \
		reply_gt "$refused" cn2 SyncupCntlr '(.agent_reply.code // 0) == 2'
	local planted c3_rows
	failovers=$(reaction_cnt failover)
	planted=$(ctl set-epoch cntlr --sp sp0 --id 3 --age $((pt + 30)) |
		"$JQ" -r .err_epoch)
	want_number "$planted" "the planted err_epoch"
	assert_eq "$(cntlr_field sp0 3 err_epoch)" "$planted" \
		"C3's err_epoch after the plant"
	assert_none_for $((3 * hc + 1)) \
		"a failover on an err_epoch this coordinator did not judge" \
		reaction_ge $((failovers + 1)) failover
	c3_rows=$(cntlr_health_cnt 1 3 error_row)
	set_behavior cn2 <<EOF
{"objects": {"cntlr 1:3": {"rows": {"ss_id_to_subsystem.$((SS_ID))":
  {"status": "ERROR", "details": "subsystem gone"}}}}}
EOF
	wait_until $((2 * hc + WAIT_SHORT)) \
		"reaction applied kind=failover on C3's own verdicts" \
		reaction_ge $((failovers + 1)) failover
	assert_eq "$(cntlr_health_cnt 1 3 error_row)" "$c3_rows" \
		"C3's error_row records: its verdicts wrote nothing"
	assert_eq "$(cntlr_field sp0 3 err_epoch)" "$planted" \
		"C3's err_epoch is still the planted one"
	wait_until "$WAIT_SHORT" "C1 primary true" cntlr_is_primary sp0 1
	clear_behavior cn2
	wait_until $((2 * hc + WAIT_SHORT)) "C3 err_epoch cleared" \
		cntlr_epoch_clear sp0 3
	wait_until "$WAIT_SHORT" "the CdcEntry to list C1 and C3" \
		cdc_is "$cdc_key" 1 3
	log "  leaving one worker killed; the next fleet restart returns to w1 w2 w3"
}

# ---------------------------------------------------------------------------
# Case I — hold (dnv-worker.md, Integration test plan, Cases): the sides
# RW14's sides-first hold waits for
# ---------------------------------------------------------------------------
#
# Its own cluster, whose cntlr_interval, the hold's bound, is
# HOLD_CNTLR_INTERVAL while every other interval stays at HEALTH_INTERVAL: a
# side's err_epoch is then set and cleared in seconds, and a hold that runs to
# its bound stands seconds apart from one that ends once its sides have
# answered. Every such interval is read off the fakes' request and reply
# records, which carry the server's clock. The thresholds are long enough
# that nothing reacts on health; stage 5's move of the role is a disable's,
# a planned handover, which waits out no threshold (AR5).
#
# Two levers do the work. hang_syncup leaves a side's syncup unanswered while
# its rounds are answered, so its record keeps no err_epoch and the hold waits
# for it; hang beside it leaves the rounds unanswered too, so its record is
# stamped unhealthy before the bump whose load reads it.

# sides_unsynced_cnt counts the `sp sides unsynced` records (dnv-worker.md,
# Log records) of one SP at one revision, RW14's hold released by its bound,
# and, given a count, only those whose side_cnt is that count.
sides_unsynced_cnt() { # <sp id> <revision> [side_cnt]
	wcount 'select(.msg == "sp sides unsynced")
		| select((.sp_id | tostring) == $sp and (.revision | tostring) == $r)
		| select($n == "*" or ((.side_cnt // 0) | tostring) == $n)' \
		--arg sp "$1" --arg r "$2" --arg n "${3-*}"
}

# side_reply_cnt counts one fake's replies to the SyncupSide of one trace id,
# which a unary request and its reply share, and fails on a failed read. A
# negative rests on it, which reply_for, failing while there is no reply,
# cannot carry.
side_reply_cnt() { # <agent> <trace_id>
	count_recs "$(apath "$1")" 'select(.msg == "grpc server reply")
		| select((.method | split("/") | last) == "SyncupSide")
		| select(.trace_id == $t) | select(has("data"))' --arg t "$2"
}

# side_answered succeeds once one fake has answered the first SyncupSide of
# side <side id> at <revision> it received: the reply records name no side,
# so the reply is found by the request's trace id.
side_answered() { # <agent> <side id> <revision>
	local req
	req=$(req_first "$1" SyncupSide \
		'(.revision | tostring) == $r and (.side_pointer.side_id | tostring) == $s' \
		--arg r "$3" --arg s "$2") || return 1
	count_ge 1 side_reply_cnt "$1" "${req##* }"
}

case_hold() {
	CASE=hold
	local ci=$HOLD_CNTLR_INTERVAL hc=$HEALTH_INTERVAL
	local at_rev='(.revision | tostring) == $r'
	local promotes="$at_rev and (.cntlr.primary // false)"
	local demotes="$at_rev and ((.cntlr.primary // false) | not)"
	local member rev epoch s1 s2 c1 c2 first_side first_cntlr gap
	local reva revb sa cb planted bump_at late handovers dis_rev dem pro
	local side_at="$at_rev and (.side_pointer.side_id | tostring) == \$s"

	stage 1 "the fixture: sp0 with a primary and a standby, and two sides on each DN"
	new_cluster hold --cntlr-interval "$ci"
	assert_eq "$(stored_interval cntlr_interval)" "$ci" \
		"health_check_conf.cntlr_interval stored"
	for member in dn_interval cn_interval side_interval; do
		assert_eq "$(stored_interval "$member")" "$hc" \
			"health_check_conf.$member stored"
	done
	put_dn 1 8
	put_dn 2 8
	put_cn 1 64
	put_cn 2 64
	# S1 is leg 1's side on DN 1 (fake dn0) and S2 leg 2's on DN 2 (fake
	# dn1), the metadata group's; S3 and S4, the data group's, sit beside
	# them on the same DNs and answer every request at once. C1 is the
	# primary on CN 1 (fake cn0) and C2 the standby on CN 2 (fake cn1).
	ctl put-sp --name sp0 --id 1 --shard 00 --slots 0,1 --level 0 \
		--thresholds 3600,3600,3600,3600 --lwm "$LWM" \
		--cntlr 1:1:0:true --cntlr 2:2:1:false \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:2 \
		--leg 1:1:0 --leg 1:2:1 --leg 2:3:0 --leg 2:4:1 \
		--side 1:1:1 --side 2:2:2 --side 3:3:1 --side 4:4:2
	wait_until "$WAIT_SYNCUP" "every side of slice 1 provisioned" \
		all_provisioned sp0 1
	# Settled before anything is timed: the fan-out of the last provisioned
	# flip and of the marks' writes has reached both cntlrs, so no hold of
	# the fixture's is pending. The pass that writes the marks runs once a
	# cntlr_interval, which is long here.
	wait_until $((3 * ci + WAIT_SHORT)) "slice 1 settled (AR15)" \
		slice_settled sp0 1
	rev=$(sp_rev 1)
	want_number "$rev" "sp0's SpRev once every side is provisioned"
	wait_until $((ci + WAIT_SHORT)) "cn0: a SyncupCntlr at revision $rev" \
		req_ge 1 cn0 SyncupCntlr "$at_rev" --arg r "$rev"
	wait_until $((ci + WAIT_SHORT)) "cn1: a SyncupCntlr at revision $rev" \
		req_ge 1 cn1 SyncupCntlr "$at_rev" --arg r "$rev"
	assert_eq "$(nonzero_epochs "$(slice_json sp0 1)")" 0 \
		"slice 1: non-zero err_epochs before the stages"

	stage 2 "a side the hold waits for that never answers holds the cntlrs for the whole interval"
	# The positive control of stage 3. S1's fake answers its rounds but takes
	# its syncup and never answers it: the record has no err_epoch in the
	# fan-out's load, so the hold waits for S1, and while its syncup is held
	# its child runs no round that could stamp one.
	set_behavior dn0 <<'EOF'
{"objects": {"side 1:1:1": {"hang_syncup": true}}}
EOF
	assert_eq "$(side_epoch sp0 1 1)" 0 "S1's err_epoch before the bump"
	rev=$(jq_of "$(ctl bump-rev sp --id 1 --shard 00)" .revision)
	want_number "$rev" "the bump's SpRev"
	wait_until $((ci + WAIT_SHORT)) "cn0: a SyncupCntlr at revision $rev" \
		req_ge 1 cn0 SyncupCntlr "$at_rev" --arg r "$rev"
	s1=$(req_first dn0 SyncupSide "$side_at" --arg r "$rev" --arg s 1) ||
		die "dn0 received no SyncupSide of S1 at revision $rev"
	s2=$(req_first dn1 SyncupSide "$side_at" --arg r "$rev" --arg s 2) ||
		die "dn1 received no SyncupSide of S2 at revision $rev"
	c1=$(req_first cn0 SyncupCntlr "$at_rev" --arg r "$rev") ||
		die "cn0 received no SyncupCntlr at revision $rev"
	first_side=$(epoch_min "${s1%% *}" "${s2%% *}")
	gap=$(epoch_delta "${c1%% *}" "$first_side")
	log "  the sides were told revision $rev at $first_side, C1 $gap s later"
	# The bound is armed a moment before the sides are told, and C1's request
	# leaves when it fires; the upper bound allows a busy coordinator.
	awk -v g="$gap" -v h="$ci" 'BEGIN { exit !(g >= h - 1 && g <= h + 3) }' ||
		die "C1 was told revision $rev $gap s after the sides, want the" \
			"hold's bound, one cntlr_interval (${ci}s)"
	assert_eq "$(side_reply_cnt dn0 "${s1##* }")" 0 \
		"dn0's replies to S1's held SyncupSide"
	replied_before dn1 SyncupSide "$s2" "${c1%% *}" \
		"S2 answered before C1 was told"
	assert_eq "$(sides_unsynced_cnt 1 "$rev")" 1 \
		"sp sides unsynced records at revision $rev"
	assert_eq "$(sides_unsynced_cnt 1 "$rev" 1)" 1 \
		"sp sides unsynced records at revision $rev counting one side"
	clear_behavior dn0
	wait_until "$WAIT_SHORT" "dn0 to answer S1's held SyncupSide" \
		count_ge 1 side_reply_cnt dn0 "${s1##* }"

	stage 3 "a side unhealthy in the fan-out's load is not waited for: the cntlrs follow the healthy side"
	wait_until $((2 * hc + WAIT_SHORT)) "S1 err_epoch clear" \
		side_epoch_clear sp0 1 1
	# From here S1's rounds go unanswered as well, so a missed one stamps its
	# record unhealthy before the bump, and its syncup is held as in stage 2.
	set_behavior dn0 <<'EOF'
{"objects": {"side 1:1:1": {"hang": true, "hang_syncup": true}}}
EOF
	wait_until $((2 * hc + WAIT_SHORT)) "S1 err_epoch set by its missed rounds" \
		side_epoch_set sp0 1 1
	# Read, not side_epoch_set: that predicate takes a failed read for "set".
	epoch=$(side_epoch sp0 1 1)
	want_number "$epoch" "S1's err_epoch"
	rev=$(jq_of "$(ctl bump-rev sp --id 1 --shard 00)" .revision)
	want_number "$rev" "the bump's SpRev"
	wait_until $((ci + WAIT_SHORT)) "cn0: a SyncupCntlr at revision $rev" \
		req_ge 1 cn0 SyncupCntlr "$at_rev" --arg r "$rev"
	wait_until "$WAIT_SHORT" "cn1: a SyncupCntlr at revision $rev" \
		req_ge 1 cn1 SyncupCntlr "$at_rev" --arg r "$rev"
	wait_until "$WAIT_SHORT" "dn0: S1's SyncupSide at revision $rev" \
		req_ge 1 dn0 SyncupSide "$side_at" --arg r "$rev" --arg s 1
	s1=$(req_first dn0 SyncupSide "$side_at" --arg r "$rev" --arg s 1) ||
		die "dn0 received no SyncupSide of S1 at revision $rev"
	s2=$(req_first dn1 SyncupSide "$side_at" --arg r "$rev" --arg s 2) ||
		die "dn1 received no SyncupSide of S2 at revision $rev"
	c1=$(req_first cn0 SyncupCntlr "$at_rev" --arg r "$rev") ||
		die "cn0 received no SyncupCntlr at revision $rev"
	c2=$(req_first cn1 SyncupCntlr "$at_rev" --arg r "$rev") ||
		die "cn1 received no SyncupCntlr at revision $rev"
	first_side=$(epoch_min "${s1%% *}" "${s2%% *}")
	first_cntlr=$(epoch_min "${c1%% *}" "${c2%% *}")
	gap=$(epoch_delta "$first_cntlr" "$first_side")
	log "  the sides were told revision $rev at $first_side," \
		"the first cntlr $gap s later"
	awk -v g="$gap" -v h="$ci" 'BEGIN { exit !(g < h / 2) }' ||
		die "the cntlrs were told revision $rev $gap s after the sides, want" \
			"well under the hold's bound (${ci}s): the unhealthy S1 was" \
			"waited for"
	# Still a hold: the cntlrs wait for the side it does wait for.
	replied_before dn1 SyncupSide "$s2" "$first_cntlr" \
		"S2 answered before the first cntlr was told"
	assert_none_for $((ci + 2)) "an sp sides unsynced record at revision $rev" \
		count_gt 0 sides_unsynced_cnt 1 "$rev"
	# Not vacuous: S1 has not answered the revision a whole bound later.
	assert_eq "$(side_reply_cnt dn0 "${s1##* }")" 0 \
		"dn0's replies to S1's held SyncupSide"
	clear_behavior dn0
	wait_until "$WAIT_SHORT" "dn0 to answer S1's held SyncupSide" \
		count_ge 1 side_reply_cnt dn0 "${s1##* }"
	wait_until $((2 * hc + WAIT_SHORT)) "S1 err_epoch cleared" \
		side_epoch_clear sp0 1 1

	stage 4 "a bump during the wait takes the waited sides again, from its own load"
	# The bump reva begins a hold that waits for S1, clean in reva's load,
	# whose syncup is held. S1's record then gains an err_epoch, planted the
	# way another observer's verdict would leave it and raw, so no revision
	# moves; the bump revb replaces the held plans, its load holds the epoch,
	# and the hold lets the cntlrs go once S2 has answered revb, long before
	# the bound reva set.
	set_behavior dn0 <<'EOF'
{"objects": {"side 1:1:1": {"hang_syncup": true}}}
EOF
	reva=$(jq_of "$(ctl bump-rev sp --id 1 --shard 00)" .revision)
	want_number "$reva" "the first bump's SpRev"
	wait_until "$WAIT_SHORT" "dn0: S1's SyncupSide at revision $reva" \
		req_ge 1 dn0 SyncupSide "$side_at" --arg r "$reva" --arg s 1
	sa=$(req_first dn0 SyncupSide "$side_at" --arg r "$reva" --arg s 1) ||
		die "dn0 received no SyncupSide of S1 at revision $reva"
	planted=$(ctl set-epoch side --sp sp0 --slice 1 --id 1 --age 0 |
		"$JQ" -r .err_epoch)
	want_number "$planted" "S1's planted err_epoch"
	# The second bump must land well inside the hold reva began, or that hold
	# reaches its bound first and the stage shows nothing: a slow driver, not
	# a worker fault.
	bump_at=$(server_now)
	late=$(epoch_delta "$(ts_epoch "$bump_at")" "${sa%% *}")
	awk -v l="$late" -v h="$ci" 'BEGIN { exit !(l < h - 3) }' ||
		die "the driver reached the second bump $late s into the hold of" \
			"revision $reva, too near its bound (${ci}s)"
	revb=$(jq_of "$(ctl bump-rev sp --id 1 --shard 00)" .revision)
	want_number "$revb" "the second bump's SpRev"
	wait_until $((ci + WAIT_SHORT)) "cn0: a SyncupCntlr at revision $revb" \
		req_ge 1 cn0 SyncupCntlr "$at_rev" --arg r "$revb"
	cb=$(req_first cn0 SyncupCntlr "$at_rev" --arg r "$revb") ||
		die "cn0 received no SyncupCntlr at revision $revb"
	gap=$(epoch_delta "${cb%% *}" "${sa%% *}")
	log "  S1 was told revision $reva at ${sa%% *}," \
		"C1 revision $revb $gap s later"
	awk -v g="$gap" -v h="$ci" 'BEGIN { exit !(g < h - 1) }' ||
		die "C1 was told revision $revb $gap s after the hold began, want" \
			"well before its bound (${ci}s): revb's load did not take the" \
			"waited sides again"
	assert_eq "$(reqs cn0 SyncupCntlr "$at_rev" --arg r "$reva")" 0 \
		"cn0's SyncupCntlr requests at the superseded revision $reva"
	assert_eq "$(reqs cn1 SyncupCntlr "$at_rev" --arg r "$reva")" 0 \
		"cn1's SyncupCntlr requests at the superseded revision $reva"
	assert_none_for $((ci + 2)) "an sp sides unsynced record at revision $revb" \
		count_gt 0 sides_unsynced_cnt 1 "$revb"
	assert_eq "$(sides_unsynced_cnt 1 "$reva")" 0 \
		"sp sides unsynced records at revision $reva"
	assert_eq "$(side_reply_cnt dn0 "${sa##* }")" 0 \
		"dn0's replies to S1's held SyncupSide"
	clear_behavior dn0
	wait_until "$WAIT_SHORT" "dn0 to answer S1's held SyncupSide" \
		count_ge 1 side_reply_cnt dn0 "${sa##* }"
	ctl set-epoch side --sp sp0 --slice 1 --id 1 --clear >/dev/null
	wait_until $((2 * hc + WAIT_SHORT)) "dn0: S1's reply at revision $revb" \
		side_answered dn0 1 "$revb"
	wait_until $((2 * hc + WAIT_SHORT)) "S1 err_epoch cleared" \
		side_epoch_clear sp0 1 1

	stage 5 "after a demotion hold, the wait leaves out a side unhealthy in its load"
	# S1 is stamped unhealthy as in stage 3, then C1 is disabled: C1 is
	# healthy and serves its term, so the next pass hands its role to C2 by
	# a planned handover (AR5), and the handover's fan-out hands C1 its
	# demotion first, its release in HOLD (RW22). C1 answers released at
	# once; the fence round that follows does not wait for S1, whose rounds
	# go unanswered (RW24), and the wait after it, its sides taken from the
	# plans the demotion hold kept, waits for the healthy sides alone
	# (RW14).
	set_behavior dn0 <<'EOF'
{"objects": {"side 1:1:1": {"hang": true, "hang_syncup": true}}}
EOF
	wait_until $((2 * hc + WAIT_SHORT)) "S1 err_epoch set by its missed rounds" \
		side_epoch_set sp0 1 1
	epoch=$(side_epoch sp0 1 1)
	want_number "$epoch" "S1's err_epoch"
	handovers=$(reaction_cnt handover)
	dis_rev=$(ctl set-cntlr --sp sp0 --id 1 --disabled=true | "$JQ" -r .sp_rev)
	want_number "$dis_rev" "the disable's SpRev"
	wait_until $((2 * ci + WAIT_SHORT)) \
		"reaction applied kind=handover (C1 disabled)" \
		reaction_ge $((handovers + 1)) handover
	rev=$(reaction_revision handover $((handovers + 1))) ||
		die "handover $((handovers + 1)) of the case has no revision:" \
			"a worker log could not be read, or it holds no such record"
	want_number "$rev" "the handover record's revision"
	[ "$rev" -gt "$dis_rev" ] ||
		die "the handover's revision $rev is not past the disable's $dis_rev"
	wait_until $((HANDOVER_RELEASE + ci + WAIT_SHORT)) \
		"cn1: the SyncupCntlr promoting C2 at revision $rev" \
		req_ge 1 cn1 SyncupCntlr "$promotes" --arg r "$rev"
	dem=$(req_first cn0 SyncupCntlr \
		"$demotes and .release == \"RELEASE_MODE_HOLD\"" --arg r "$rev") ||
		die "cn0 received no demotion of C1 with release HOLD at revision $rev"
	s2=$(req_first dn1 SyncupSide "$side_at" --arg r "$rev" --arg s 2) ||
		die "dn1 received no SyncupSide of S2 at revision $rev"
	pro=$(req_first cn1 SyncupCntlr "$promotes" --arg r "$rev") ||
		die "cn1 received no promotion of C2 at revision $rev"
	replied_before cn0 SyncupCntlr "$dem" "${s2%% *}" \
		"C1's demotion answered before S2 was told"
	replied_before dn1 SyncupSide "$s2" "${pro%% *}" \
		"S2 answered before C2's promotion"
	gap=$(epoch_delta "${pro%% *}" "${s2%% *}")
	log "  S2 was told revision $rev at ${s2%% *}, C2 promoted $gap s later"
	awk -v g="$gap" -v h="$ci" 'BEGIN { exit !(g < h / 2) }' ||
		die "C2 was promoted $gap s after S2 was told, want well under the" \
			"hold's bound (${ci}s): the unhealthy S1 was waited for"
	assert_eq "$(demotion_unsynced_cnt 1 "$rev")" 0 \
		"sp demotion unsynced records at revision $rev"
	assert_none_for $((ci + 2)) "an sp sides unsynced record at revision $rev" \
		count_gt 0 sides_unsynced_cnt 1 "$rev"
	clear_behavior dn0
	wait_until $((2 * hc + WAIT_SHORT)) "S1 err_epoch cleared" \
		side_epoch_clear sp0 1 1
}

# ---------------------------------------------------------------------------
# Case E — vote (dnv-worker.md, Integration test plan, Cases)
# ---------------------------------------------------------------------------

membership_committed() { # <w> <seed> <state> [role]
	local role=${4:-dn}
	count_ge 1 count_recs "$(wpath "$1")" \
		'select(.msg == "membership committed")
		 | select(.seed == $s and .state == $st and .role == $r)' \
		--arg s "$2" --arg st "$3" --arg r "$role"
}

membership_committed_all_roles() { # <w> <seed> <state>
	local role
	for role in dn cn sp; do
		membership_committed "$1" "$2" "$3" "$role" || return 1
	done
	return 0
}

membership_observed() { # <w> <seed> <state>
	count_ge 1 count_recs "$(wpath "$1")" \
		'select(.msg == "membership observed")
		 | select(.seed == $s and .state == $st)' \
		--arg s "$2" --arg st "$3"
}

# max_member_cnt_is checks that, for EVERY role, the largest member_cnt this
# worker ever committed equals <cnt> — i.e. its effective set reached that size.
# See the note at the call site on why a per-seed member_cnt is the wrong shape
# for a joiner's own log.
max_member_cnt_is() { # <w> <cnt>
	local role got
	for role in dn cn sp; do
		got=$(recs "$(wpath "$1")" \
			'select(.msg == "membership committed")
			 | select(.role == $r and .state == "member")
			 | .member_cnt' --arg r "$role" | sort -n | tail -1)
		[ "$got" = "$2" ] || return 1
	done
	return 0
}

member_cnt_seen() { # <w> <seed> <cnt>
	count_ge 1 count_recs "$(wpath "$1")" \
		'select(.msg == "membership committed")
		 | select(.seed == $s and .state == "member")
		 | select((.member_cnt | tostring) == $c)' \
		--arg s "$2" --arg c "$3"
}

# worker_seeds prints the seeds `list-workers` reports and FAILS if the read
# itself failed — "no seed is listed" and "the read did not happen" are
# different answers and only the first is evidence.
worker_seeds() { ctl list-workers | "$JQ" -r .seed; }

# worker_not_listed is VW6's delete: the seed's registrations are gone. It runs
# the read itself rather than negating a predicate that also returns
# non-zero when the read fails — that negation would turn every transient ssh
# failure into a pass.
worker_not_listed() { # <seed>
	local seeds
	seeds=$(worker_seeds) || return 1
	[ "$(printf '%s\n' "$seeds" | grep -cx "$1" || true)" = 0 ]
}

# ---------------------------------------------------------------------------
# Case G — drain (dnv-worker.md, Integration test plan, Cases; The sp drain):
# the sp coordinator tears a LATCHED storage pool down in bounded steps
# ---------------------------------------------------------------------------
#
# The gateway suite owns the LATCH — that `delete-sp` writes `deleting = true`,
# bumps once and returns — and stands the drain in with `wctl drain-sp`, because
# it runs no dnv-worker. This case is the other half: the REAL sp coordinator,
# reacting to the flag on its own ticker, running SPD8's derivation to the end.

# key_cnt counts the keys under one prefix, and FAILS LOUDLY when the read
# itself failed. `grep -c .` prints 0 on empty stdin either way, so a swallowed
# failure would make "the drain finished" and every post-drain count assertion
# pass on a dead etcd or a dropped ssh — the exact trap `rlog` and
# `dn_capacity_gone` already carry comments about. The read is therefore done
# first, on its own, and its status is checked before anything is counted.
key_cnt() { # <prefix>
	local out
	out=$(ctl list-keys --prefix "$1") || return 1
	printf '%s' "$out" | grep -c . || true
}

# drain_finished is the `wait_until` predicate for "the SP is gone". A failed
# read returns non-zero from key_cnt and leaves the poll running, rather than
# satisfying it.
drain_finished() {
	local cnt
	cnt=$(key_cnt sp_conf) || return 1
	[ "$cnt" = 0 ]
}

# drained_records counts the `sp drained` records across every worker that
# has run in this case (dnv-worker.md, Log records): the drain may finish
# under a different owner than the one that started it, and either way
# exactly one final STM commits.
drained_records() { wcount 'select(.msg == "sp drained")'; }
drain_step_records() { # <phase>
	wcount 'select(.msg == "sp drain step") | select(.phase == $p)' --arg p "$1"
}
drain_failed_records() { wcount 'select(.msg == "sp drain failed")'; }
clone_drain_step_records() { wcount 'select(.msg == "clone drain step")'; }

# clone_gone is the wait_until predicate of the clone drain, with key_cnt's
# fail-loudly contract: a failed read leaves the poll running.
clone_gone() {
	local cnt
	cnt=$(key_cnt clone) || return 1
	[ "$cnt" = 0 ]
}

# clone_waits_records counts the `clone drain waits` records (dnv-worker.md
# CLD14) of one clone and reason over every worker log of the case.
clone_waits_records() { # <clone name> <reason>
	wcount 'select(.msg == "clone drain waits")
		| select(.clone_name == $c and .reason == $r)' --arg c "$1" --arg r "$2"
}

# clone_drain_moved is assert_none_for's predicate of a clone drain that
# waits with one clone key left: a `clone drain step` record past <steps>,
# or no clone key left. A failed read dies, as count_gt's does.
clone_drain_moved() { # <steps>
	local cnt
	count_gt "$1" clone_drain_step_records && return 0
	cnt=$(key_cnt clone) || die "clone_drain_moved: the clone keys cannot be counted"
	[ "$cnt" != 1 ]
}

# dn_cap_free reads the free extent count a DN's capacity KEY embeds
# (architecture.md, Capacity index keys), in decimal: the copy of the
# record's count that a capacity scan reads. A failed read DIES, and so does
# a DN with no key or with two, which have no one count to read.
dn_cap_free() { # <addr_port>
	local keys cnt hex
	keys=$(ctl list-keys --prefix dn_capacity) ||
		die "dn_cap_free: \`workerctl list-keys --prefix dn_capacity\` failed"
	cnt=$(printf '%s\n' "$keys" | awk -v a="$1" '$NF == a { n++ } END { print n + 0 }')
	[ "$cnt" = 1 ] || die "dn_cap_free: $1 has $cnt dn_capacity keys, want 1"
	hex=$(printf '%s\n' "$keys" | awk -v a="$1" '$NF == a && !seen { print $(NF - 1); seen = 1 }')
	printf '%d' "$((16#$hex))"
}

# clone_latch_revision prints the revision of the first `clone latched`
# record (dnv-worker.md CLD13) naming one clone, over every worker log of the
# case, or fails when there is none or a log could not be read.
clone_latch_revision() { # <clone name>
	local w out all="" first
	for w in "${SEEN_WORKERS[@]}"; do
		out=$(recsr "$(wpath "$w")" \
			'select(.msg == "clone latched") | select(.clone_name == $c)
			 | .revision | tostring' --arg c "$1") || return 1
		all+="$out"$'\n'
	done
	first=$(printf '%s' "$all" | awk 'NF' | sed -n 1p)
	[ -n "$first" ] || return 1
	printf '%s\n' "$first"
}

# drain_assert_dns is the disk nodes' side of a clone's life: a clone holds
# no extent of any disk node (architecture.md, Clones), so its put and its
# drain leave dn 1 and dn 2 as the pool's slices left them, each holding
# <free> extents on its record and in its capacity key alike and <ptrs> side
# pointers, dn 1 at revision <rev 1> and dn 2 at <rev 2>.
# drain_resume_start restarts the stopped fleet's first worker alone, for a
# drain to resume from etcd under one owner; drain_fleet_rejoin starts the
# other two once that drain is over and waits for the vote to split the
# shards three ways. Started together, the fleet's workers commit their
# memberships a grace window after each one's own start, about a quarter of
# a second apart (VW7), so the first owns every shard alone for that long
# and hands the pool's shard on in the drain's first half second: a step
# whose STM landed as the handoff cancelled its context is then logged as a
# failed step and the next owner finds no batch left. That overlap is
# accepted (VW7) and the vote case's; the drain stages assert the resume.
drain_resume_start() {
	start_worker w1
	wait_registered w1
}

drain_fleet_rejoin() {
	local w
	for w in w2 w3; do start_worker "$w"; done
	for w in w2 w3; do wait_registered "$w"; done
	log "  waiting $((VOTE_GRACE + 2))s for the grace window (VW7)"
	sleep $((VOTE_GRACE + 2))
	assert_owners 50 w1 w2 w3
}

drain_assert_dns() { # <free> <ptrs> <rev 1> <rev 2> <label>
	local free=$1 ptrs=$2 label=$5 i dn rev
	local -a revs=("$3" "$4")
	for i in 1 2; do
		dn=$(ctl get-dn --id "$i")
		rev=${revs[$((i - 1))]}
		assert_eq "$(jq_of "$dn" .free_ext_cnt)" "$free" \
			"$label: dn $i free_ext_cnt"
		assert_eq "$(dn_cap_free "$(dn_addr "$i")")" "$free" \
			"$label: dn $i free_ext_cnt in its dn_capacity key"
		assert_eq "$(jq_of "$dn" '(.side_ptr_list // []) | length')" \
			"$ptrs" "$label: dn $i side_ptr_list length"
		assert_eq "$(dn_rev "$i")" "$rev" "$label: dn $i dn_rev"
	done
}

# drain_put_sp plants the case fixture: one SP with TWO slices, each a meta and
# a data group, every leg on one of the two DNs. Two slices is the smallest
# shape that proves a batch never spans slices (SPD10) — the drain must take one
# D2 step per slice. Each DN holds, and each CN reserves, two FOOTPRINTs of it.
drain_put_sp() { # <name> <sp id>
	ctl put-sp --name "$1" --id "$2" --shard 00 --slots 0,1 --level 0 \
		--thresholds "$THRESHOLDS" --lwm "$LWM" \
		--cntlr 1:1:0:true --cntlr 2:2:1:false \
		--slice 1:0 --slice 2:1 \
		--group 1:1:meta:0 --group 1:2:data:2 \
		--group 2:3:meta:0 --group 2:4:data:2 \
		--leg 1:1:0 --leg 1:2:1 --leg 2:3:0 --leg 2:4:1 \
		--leg 3:5:0 --leg 3:6:1 --leg 4:7:0 --leg 4:8:1 \
		--side 1:1:1 --side 2:2:2 --side 3:3:1 --side 4:4:2 \
		--side 5:5:1 --side 6:6:2 --side 7:7:1 --side 8:8:2
}

# drain_assert_restored is the leak check: every extent the SP charged is back,
# every pointer list is empty, every node carries exactly one capacity key at
# its full free count, and the cluster's SpGlobal bucket is empty again while
# next_id never rewinds (GW12). <disk nodes> is how many DNs the case has
# planted, ids 1 up, 2 when it is absent; the CNs are always two.
drain_assert_restored() { # <free-per-dn> <free-per-cn> <next-id> [<disk nodes>]
	local free_dn=$1 free_cn=$2 next=$3 dns=${4:-2} i
	for i in $(seq 1 "$dns"); do
		assert_eq "$(dn_free "$i")" "$free_dn" "dn $i free_ext_cnt restored"
		assert_eq "$(ctl get-dn --id "$i" | "$JQ" -r \
			'(.side_ptr_list // []) | length')" "0" \
			"dn $i side_ptr_list emptied"
	done
	for i in 1 2; do
		assert_eq "$(cn_free "$i")" "$free_cn" "cn $i free_ext_cnt restored"
		assert_eq "$(ctl get-cn --id "$i" | "$JQ" -r \
			'(.cntlr_ptr_list // []) | length')" "0" \
			"cn $i cntlr_ptr_list emptied"
	done
	assert_eq "$(key_cnt dn_capacity)" "$dns" "one dn_capacity key per DN"
	assert_eq "$(key_cnt cn_capacity)" "2" "one cn_capacity key per CN"
	local global
	# $CID is already the %016x form put-cluster emitted (idHex), not a
	# decimal: the gateway suite's CID is the other one, and printf-ing this
	# one is "invalid number".
	global=$(ctl get --key "$DNV_PREFIX sp_global $CID")
	assert_eq "$("$JQ" -r '(.shard_bucket // []) | add // 0' <<<"$global")" "0" \
		"SpGlobal Σ shard_bucket after the drain"
	assert_field "$global" '.next_id' "$next" "SpGlobal next_id never rewinds"
}

case_drain() {
	CASE=drain

	stage 1 "the drain fixture: two DNs, two CNs, sp0 with two slices"
	new_cluster drain
	local i held
	# 64 free extents per node, not the 8 the other cases use: step 4 plants a
	# slice wider than one drain batch, which needs about 21 extents per DN.
	for i in 1 2; do put_dn "$i" 64; done
	for i in 1 2; do put_cn "$i" 64; done
	drain_put_sp sp0 1
	# Each DN carries four sides, a metadata and a data group's of each
	# slice; each CN reserves the SP's whole footprint, as many extents
	# (architecture.md, Per-operation allocation).
	held=$((64 - 2 * FOOTPRINT))
	assert_eq "$(dn_free 1)" "$held" "dn 1 free after the fixture"
	assert_eq "$(cn_free 1)" "$held" "cn 1 free after the fixture"
	wait_until "$WAIT_SYNCUP" "dn0: SyncupSide for side 1" \
		req_ge 1 dn0 SyncupSide '(.side_pointer.side_id | tostring) == "1"'
	wait_until "$WAIT_SYNCUP" "cn0: SyncupCntlr for cntlr 1" \
		req_ge 1 cn0 SyncupCntlr '(.cntlr_pointer.cntlr_id | tostring) == "1"'

	stage 2 "the latch, and the coordinator drains sp0 to nothing"
	local latched
	latched=$(ctl set-deleting --sp sp0)
	assert_field "$latched" '.latched' "true" "set-deleting latched sp0"
	# AR3 splits (SPD6): a latched SP runs a drain step instead of its
	# reactions, and a step whose call succeeds and that moved the SP posts
	# the drain's own wake-up, which runs only the next drain step, behind
	# the cluster-conf gate.
	wait_until "$WAIT_SYNCUP" "sp0 to drain away" drain_finished
	assert_eq "$(key_cnt sp_rev)" "0" "sp_rev keys after the drain"
	assert_eq "$(key_cnt sp_id_to_name)" "0" "sp_id_to_name keys after the drain"
	assert_eq "$(key_cnt cntlr)" "0" "cntlr keys after the drain"
	assert_eq "$(key_cnt slice)" "0" "slice keys after the drain"
	drain_assert_restored 64 64 2
	# The phases the records must show: D1 once for every cntlr at once,
	# one D2 batch per SLICE — never one spanning both — and exactly one
	# final STM.
	assert_eq "$(drain_step_records cntlrs)" "1" "D1 ran exactly once"
	assert_eq "$(drain_step_records slice)" "2" \
		"one D2 batch per slice (a batch never spans slices)"
	assert_eq "$(drained_records)" "1" "exactly one \`sp drained\` record"
	assert_eq "$(drain_failed_records)" "0" "no drain step failed"

	stage 3 "a PARTIALLY drained SP resumes after a worker restart"
	# The window a real restart has to hit is sub-second, so it is built
	# instead of raced: with no worker running, sp1 is latched and advanced by
	# exactly ONE step (D1). What the restarted fleet then finds is the state
	# SPD8 has to resume from — latched, no cntlrs, every slice still there —
	# and nothing but the SpConf tells it where it is.
	local w
	for w in w1 w2 w3; do stop_worker "$w"; done
	drain_put_sp sp1 2
	ctl set-deleting --sp sp1 >/dev/null
	local partial
	partial=$(ctl drain-sp --sp sp1 --max-steps 1)
	assert_field "$partial" '.sp_deleted' "false" \
		"one step must NOT finish a two-slice drain"
	assert_eq "$(jq_of "$partial" '.cntlr_cnt')" "2" "the one step was D1"
	assert_eq "$(key_cnt cntlr)" "0" "cntlr keys after the partial drain"
	assert_eq "$(key_cnt slice)" "2" "slice keys survive the partial drain"
	assert_eq "$(key_cnt sp_conf)" "1" "sp_conf survives the partial drain"
	# D1 credited the CNs and nothing else, which is what makes the resume
	# observable: the DNs are still charged.
	assert_eq "$(cn_free 1)" "64" "cn 1 credited by the partial drain's D1"
	assert_eq "$(dn_free 1)" "$held" "dn 1 still charged after D1"
	drain_resume_start
	wait_until "$WAIT_SYNCUP" "sp1 to finish draining after the restart" \
		drain_finished
	assert_eq "$(key_cnt slice)" "0" "slice keys after the resumed drain"
	drain_assert_restored 64 64 3
	# The restarted fleet re-derived the position from the SpConf alone: it
	# ran no D1 of its own, because D1 had already committed.
	assert_eq "$(drain_step_records cntlrs)" "1" \
		"the resumed drain must not re-run D1"
	assert_eq "$(drained_records)" "2" "sp1 committed its own final STM"
	assert_eq "$(drain_failed_records)" "0" "no drain step failed"
	drain_fleet_rejoin

	stage 4 "a slice WIDER than one batch drains in two, data groups first"
	# SPD10's batch bound and its pop order, against the real coordinator: one
	# slice of 1 meta + 20 data groups, so the first batch spends its whole
	# MaxDelGrpPerTxn budget on the DATA tail and the second takes the meta
	# group and finishes the slice. Every data group is one extent on both
	# DNs and the metadata group the slice geometry's, so the arithmetic is
	# the group COUNT.
	local -a wide=(--group "1:1:meta:0" --leg "1:1:0" --leg "1:2:1"
		--side "1:101:1" --side "2:102:2")
	local g leg1 leg2
	for g in $(seq 2 21); do
		leg1=$((g * 2 - 1))
		leg2=$((g * 2))
		wide+=(--group "1:$g:data:1"
			--leg "$g:$leg1:0" --leg "$g:$leg2:1"
			--side "$leg1:$((100 + leg1)):1"
			--side "$leg2:$((100 + leg2)):2")
	done
	ctl put-sp --name sp2 --id 3 --shard 00 --slots 0,1 --level 0 \
		--thresholds "$THRESHOLDS" --lwm "$LWM" \
		--cntlr 1:1:0:true \
		--slice 1:0 \
		"${wide[@]}" >/dev/null
	assert_eq "$(dn_free 1)" "$((64 - 20 - META_EXT_CNT))" \
		"dn 1 free after the wide fixture"
	local slice_before
	slice_before=$(drain_step_records slice)
	ctl set-deleting --sp sp2 >/dev/null
	wait_until "$WAIT_SYNCUP" "sp2 to drain away" drain_finished
	assert_eq "$((  $(drain_step_records slice) - slice_before ))" "2" \
		"a 21-group slice takes exactly two batches"
	assert_eq "$(wcount 'select(.msg == "sp drain step")
		| select(.phase == "slice") | select(.grp_cnt == 20)')" "1" \
		"the first batch spent the whole MaxDelGrpPerTxn budget"
	assert_eq "$(drained_records)" "3" "sp2 committed its own final STM"
	assert_eq "$(drain_failed_records)" "0" "no drain step failed"
	drain_assert_restored 64 64 4

	stage 4b "a pool that holds a migration drains it with the pool (SPD16)"
	# A latched pool's migration, in any state, is deleted by the drain's
	# migration batch, between the repairs and the slices, and its new leg's
	# side goes back to its disk node in the same transaction. The migration
	# moves sp4's data leg 3 (side 3, on dn 1) to a third DN, its new side
	# planted provisioned so that no flip races the latch; the fakes model a
	# joining leg as filling, so it stays COPYING, the state a mirror that
	# cannot run would keep for ever. sp4 takes id 5, past sp3's 4, which
	# stages 5 and 6 plant by that id; the planter never lowers next_id, so
	# the SpGlobal's next_id is 6 after it.
	put_dn 3 64
	drain_put_sp sp4 5
	assert_eq "$(dn_free 3)" "64" "dn 3 free before the migration"
	ctl put-migr --sp sp4 --migr m0:9:3:10:11 --dst-dn 3 --provisioned \
		>/dev/null
	# The premise: the migration is listed and charges dn 3 the data group's
	# two extents with one side pointer, the new leg's.
	assert_eq "$(key_cnt migration)" "1" "migration keys before the latch"
	assert_eq "$(ctl get-sp --sp sp4 | "$JQ" -r \
		'(.sp_conf.migr_name_list // []) | join(",")')" "m0" \
		"sp4 lists the migration"
	assert_eq "$(dn_free 3)" "62" "dn 3 charged the data group's extents"
	assert_eq "$(dn_cap_free "$(dn_addr 3)")" "62" \
		"dn 3's dn_capacity key moved with its charge"
	assert_eq "$(ctl get-dn --id 3 | "$JQ" -r \
		'[(.side_ptr_list // [])[] | (.side_id | tostring)] | join(",")')" \
		"11" "dn 3 points at the new leg's side alone"
	local migr_before drained_before
	migr_before=$(drain_step_records migrations)
	drained_before=$(drained_records)
	ctl set-deleting --sp sp4 >/dev/null
	wait_until "$WAIT_SYNCUP" "sp4 to drain away" drain_finished
	assert_eq "$(( $(drain_step_records migrations) - migr_before ))" "1" \
		"one migration batch"
	assert_eq "$(wcount 'select(.msg == "sp drain step")
		| select(.phase == "migrations") | select(.migr_cnt == 1)
		| select((.migr_names // []) == ["m0"])')" "1" \
		"the batch deleted m0, the one migration listed"
	assert_eq "$(key_cnt migration)" "0" "migration keys after the drain"
	assert_eq "$(dn_free 3)" "64" "dn 3 back at its free count"
	assert_eq "$(dn_cap_free "$(dn_addr 3)")" "64" \
		"dn 3's dn_capacity key back at its free count"
	assert_eq "$(ctl get-dn --id 3 | "$JQ" -r \
		'(.side_ptr_list // []) | length')" "0" "dn 3 side_ptr_list emptied"
	assert_eq "$(( $(drained_records) - drained_before ))" "1" \
		"sp4 committed its own final STM"
	assert_eq "$(drain_failed_records)" "0" "no drain step failed"
	drain_assert_restored 64 64 6 3

	stage 5 "the CLONE drain: a clone the primary reports detached is latched, leaves the plan and its keys go"
	# The clone drain (CLD1 to CLD12) alongside the sp drain, in the same case
	# because they share the coordinator and the fixture machinery. 65 chunks
	# is one more than MaxDelBmPerTxn, so the drain provably needs TWO batches:
	# the bound is what makes a batch's size independent of the clone's shape,
	# and a single-batch fixture could not tell the two apart. The SpRev count
	# around it is CLD12's revision contract: one bump for the latch, one for
	# the final STM, none for a batch (CLD8). The latch here is the worker's
	# own: the primary reports the clone detached from its source, the copy
	# whole, and the pass latches it (CLD13); the same report makes the drain
	# due at once (CLD14), so the lever stays set until the clone is gone.
	drain_put_sp sp3 4
	ctl put-td --sp sp3 --name td0 --id "$TD_ID" --size 10737418240 >/dev/null
	# sp3 leaves each DN `held` extents and four side pointers (stage 1).
	local dn1_rev dn2_rev
	dn1_rev=$(dn_rev 1)
	dn2_rev=$(dn_rev 2)
	want_number "$dn1_rev" "dn 1's revision before c0"
	want_number "$dn2_rev" "dn 2's revision before c0"
	drain_assert_dns "$held" 4 "$dn1_rev" "$dn2_rev" "before c0"
	ctl put-clone --sp sp3 --name c0 --id "$CLONE_ID" --dst-td td0 \
		--src-slice-cnt 5 >/dev/null
	# The planted clone is charged as CreateClone charges one
	# (architecture.md, Clones): on no node, so no DN moves.
	drain_assert_dns "$held" 4 "$dn1_rev" "$dn2_rev" "after put-clone c0"
	# One ssh for all 65 puts: 65 round trips would dominate the case.
	sshw "set -e; for s in 0 1 2 3 4; do for b in \$(seq 0 12); do" \
		"$WORK/bin/workerctl --endpoints $ETCD_ENDPOINTS" \
		"--cluster $CLUSTER --trace-id $TRACE put-bitmap --sp sp3" \
		"--kind clone --name c0 --src-slice-idx \$s --bm-idx \$b --hex 0102" \
		"> /dev/null; done; done"
	assert_eq "$(key_cnt clone_bitmap)" "65" "the clone's chunk keys"
	wait_until "$WAIT_SYNCUP" "cn0: SyncupCntlr carrying the clone" \
		req_ge 1 cn0 SyncupCntlr '((.clone_list // []) | length) == 1'
	# CLD12's revision contract, counted (dnv-worker.md, CLD8, CLD12). The
	# baseline must be quiet: each provisioned flip of sp3's sides bumps SpRev
	# too (RW18), and so do the marks of AR15 and td0's created flip (RW19),
	# so it is taken once every side is provisioned, every mark written and
	# td0 created, and nothing has moved it for a while. Stage 6 counts the
	# batch again with the fleet stopped, where no other writer exists.
	wait_until "$WAIT_SYNCUP" "sp3: every side of slice 1 provisioned" \
		all_provisioned sp3 1
	wait_until "$WAIT_SYNCUP" "sp3: every side of slice 2 provisioned" \
		all_provisioned sp3 2
	wait_until "$WAIT_SHORT" "sp3 settled (AR15)" sp_settled sp3
	wait_until "$WAIT_SHORT" "sp3's td0 created true" td_created sp3 td0
	local rev_quiet
	rev_quiet=$(sp_rev_num 4)
	assert_none_for 3 "an SpRev bump of sp3 with nothing left to flip" \
		sp_rev_changed 4 "$rev_quiet"
	local clone_steps_before excluded_before latch_rev
	clone_steps_before=$(clone_drain_step_records)
	# BASELINED, because every SyncupCntlr this SP sent BEFORE the clone
	# existed also carried an empty clone_list: without a baseline the
	# exclusion assertion below is satisfied by a request from stage 5's first
	# line and proves nothing at all.
	excluded_before=$(reqs cn0 SyncupCntlr '((.clone_list // []) | length) == 0')
	set_behavior cn0 <<EOF
{"objects": {"cntlr 4:1": {"clones": {"$((CLONE_ID))": {"detached": true}}}}}
EOF
	wait_until "$WAIT_SHORT" "clone latched (CLD13)" \
		count_ge 1 wcount 'select(.msg == "clone latched")
			| select(.clone_name == "c0")'
	latch_rev=$(clone_latch_revision c0) ||
		die "the \`clone latched\` record of c0 could not be read"
	assert_eq "$latch_rev" "$((rev_quiet + 1))" \
		"the latch bumped SpRev once (CLD4, CLD13)"
	assert_eq "$(wcount 'select(.msg == "clone latched")')" "1" \
		"exactly one \`clone latched\` record"
	wait_until "$WAIT_SYNCUP" "c0 to drain away" clone_gone
	assert_eq "$(key_cnt clone_bitmap)" "0" "chunk keys after the clone drain"
	assert_eq "$(key_cnt clone)" "0" "clone keys after the clone drain"
	assert_eq "$(ctl get-sp --sp sp3 | "$JQ" -r \
		'(.sp_conf.clone_name_list // []) | length')" "0" \
		"the name left clone_name_list with the key, in one STM"
	assert_eq "$((  $(clone_drain_step_records) - clone_steps_before ))" "2" \
		"65 chunks take exactly two batches"
	assert_eq "$(sp_rev_num 4)" "$((rev_quiet + 2))" \
		"SpRev after the clone drain: one bump for the latch, one for the final STM, none for its two batches (CLD8, CLD12)"
	assert_eq "$(wcount 'select(.msg == "clone drained")')" "1" \
		"exactly one \`clone drained\` record"
	assert_eq "$(wcount 'select(.msg == "clone drain failed")')" "0" \
		"no clone drain step failed"
	clear_behavior cn0
	# The drain's last step gives no node anything back: the clone held
	# nothing on dn 1 and dn 2, whose revisions did not move.
	drain_assert_dns "$held" 4 "$dn1_rev" "$dn2_rev" "after c0 drained"
	# CLD5, observed from the agent's side: the latched clone stayed in every
	# cntlr's plan, flagged, until the final STM removed its record, and left
	# the plan with it. The cn agent's converge drops the clone's local chunk
	# files once its request stops naming the clone (cnagent.md CN52), so the
	# SP must keep syncing while carrying no clone at all.
	wait_until "$WAIT_SYNCUP" "cn0: a NEW SyncupCntlr with the clone excluded" \
		reqs_gt "$excluded_before" cn0 SyncupCntlr \
		'((.clone_list // []) | length) == 0'
	# And the SP itself is untouched by any of it: each DN holds the
	# slices' four sides and their extents, and the SP outlives the clone.
	assert_eq "$(key_cnt slice)" "2" "sp3's slices are untouched"

	stage 6 "a PARTIALLY drained clone waits for the primary's detach, then resumes after a worker restart"
	# CLD7's "crash, restart and ownership handoff all resume through this same
	# derivation", built rather than raced for stage 3's reason: the window a
	# real restart would have to hit is sub-second. With the fleet stopped, c1
	# is latched as DeleteClone latches it (CLD4) and advanced by exactly ONE
	# batch through the model's op, which takes no report; what the restarted
	# fleet finds is a clone with some chunks gone and some left, and nothing
	# but the surviving keys tells it where it is. Its volume td0 stands, so
	# the restarted fleet takes no step until the primary reports c1 detached
	# (CLD14): cn0's lever names no clone until the wait is seen.
	local w
	dn1_rev=$(dn_rev 1)
	dn2_rev=$(dn_rev 2)
	want_number "$dn1_rev" "dn 1's revision before c1"
	want_number "$dn2_rev" "dn 2's revision before c1"
	ctl put-clone --sp sp3 --name c1 --id "$((CLONE_ID + 1))" --dst-td td0 \
		--src-slice-cnt 5 >/dev/null
	drain_assert_dns "$held" 4 "$dn1_rev" "$dn2_rev" "after put-clone c1"
	sshw "set -e; for s in 0 1 2 3 4; do for b in \$(seq 0 12); do" \
		"$WORK/bin/workerctl --endpoints $ETCD_ENDPOINTS" \
		"--cluster $CLUSTER --trace-id $TRACE put-bitmap --sp sp3" \
		"--kind clone --name c1 --src-slice-idx \$s --bm-idx \$b --hex 0102" \
		"> /dev/null; done; done"
	assert_eq "$(key_cnt clone_bitmap)" "65" "c1's chunk keys"
	# The fleet carries c1 to the primary before it stops, so that no
	# fan-out of the put is left to the restarted fleet.
	wait_until "$WAIT_SYNCUP" "cn0: SyncupCntlr carrying c1" \
		req_ge 1 cn0 SyncupCntlr \
		'[(.clone_list // [])[] | (.clone_id | tostring)] | index($c)' \
		--arg c "$((CLONE_ID + 1))"
	for w in w1 w2 w3; do stop_worker "$w"; done
	local rev_latch
	latched=$(ctl set-clone-deleting --sp sp3 --name c1)
	assert_field "$latched" '.latched' "true" "set-clone-deleting latched c1"
	rev_latch=$(jq_of "$latched" '.sp_rev')
	want_number "$rev_latch" "c1's latch SpRev"
	local partial
	partial=$(ctl drain-clone --sp sp3 --name c1 --max-steps 1)
	assert_field "$partial" '.clone_deleted' "false" \
		"one batch must NOT finish a 65-chunk drain"
	assert_eq "$(jq_of "$partial" '.chunk_cnt')" "64" \
		"the one batch spent the whole MaxDelBmPerTxn budget"
	assert_eq "$(key_cnt clone_bitmap)" "1" "one chunk key survives the batch"
	assert_eq "$(key_cnt clone)" "1" "the clone key survives the batch"
	# No worker runs, so nothing else can move SpRev: this is the batch's own
	# count, and it is none (CLD8).
	assert_eq "$(sp_rev_num 4)" "$rev_latch" \
		"SpRev after one batch with the fleet stopped"
	clone_steps_before=$(clone_drain_step_records)
	drain_resume_start
	# CLD5: the latched clone stays in the primary's request, flagged, while
	# its volume stands. CLD14: cn0 reports c1 but not detached, so the drain
	# waits, logs that once for the reason and keeps the record, its last
	# chunk key and the pool's revision.
	wait_until "$WAIT_SYNCUP" "cn0: SyncupCntlr carrying c1 deleting" \
		req_ge 1 cn0 SyncupCntlr \
		'[(.clone_list // [])[] | select(.deleting == true) | (.clone_id | tostring)] | index($c)' \
		--arg c "$((CLONE_ID + 1))"
	wait_until "$WAIT_SYNCUP" "a \`clone drain waits\` record of c1 (not_detached)" \
		count_ge 1 clone_waits_records c1 not_detached
	assert_none_for 5 "a step of c1's drain while cn0 reports no detach" \
		clone_drain_moved "$clone_steps_before"
	assert_eq "$(key_cnt clone)" "1" "the clone key stays while its drain waits"
	assert_eq "$(key_cnt clone_bitmap)" "1" "the chunk key left stays while the drain waits"
	assert_eq "$(sp_rev_num 4)" "$rev_latch" "SpRev while the drain waits"
	assert_eq "$(clone_waits_records c1 not_detached)" "1" \
		"one \`clone drain waits\` record of c1 for its reason"
	set_behavior cn0 <<EOF
{"objects": {"cntlr 4:1": {"clones": {"$((CLONE_ID + 1))": {"detached": true}}}}}
EOF
	wait_until "$WAIT_SYNCUP" "c1 to finish draining once cn0 reports it detached" \
		clone_gone
	assert_eq "$(key_cnt clone_bitmap)" "0" "chunk keys after the resumed drain"
	# The restarted fleet took exactly ONE more batch — the single surviving
	# chunk — and then the final STM: it re-derived the position from the
	# surviving keys.
	assert_eq "$((  $(clone_drain_step_records) - clone_steps_before ))" "1" \
		"the resumed drain took one batch, for the one chunk that was left"
	assert_eq "$(sp_rev_num 4)" "$((rev_latch + 1))" \
		"SpRev after the resumed drain: its batch bumped nothing, its final STM once (CLD8, CLD12)"
	assert_eq "$(wcount 'select(.msg == "clone drained")')" "2" \
		"c1 committed its own final STM"
	assert_eq "$(wcount 'select(.msg == "clone drain failed")')" "0" \
		"no clone drain step failed"
	clear_behavior cn0
	drain_fleet_rejoin
	drain_assert_dns "$held" 4 "$dn1_rev" "$dn2_rev" "after c1's resumed drain"
}

case_vote() {
	CASE=vote

	stage 1 "cluster it-vote with DNs spread over four shards"
	new_cluster vote
	local shards=(00 55 aa ff) i
	for i in 1 2 3 4; do
		ctl put-dn --id "$i" --shard "${shards[$((i - 1))]}" \
			--addr "$(dn_addr "$i")" --location "loc-dn$((i - 1))" --free-ext 8 \
			--formatted
	done
	for i in 1 2 3 4; do
		wait_until "$WAIT_SHORT" "$(dn_dir "$i"): SyncupDn revision 1" \
			req_ge 1 "$(dn_dir "$i")" SyncupDn '(.revision | tostring) == "1"'
	done

	stage 2 "the three-member ownership table is exact"
	assert_owners 50 w1 w2 w3
	refresh_owners w1 w2 w3
	local role
	: >"$OWN_BEFORE_FILE"
	for role in dn cn sp; do
		owners_from "$role" | sed "s/^/$role /" >>"$OWN_BEFORE_FILE"
	done
	# The RAW owned/released records are kept as well, not only the folded
	# table: the fleet restart at the head of the case ramps up from one
	# worker to three, so many shards ALREADY carry a `shard released` record
	# from that — and step 3's "released by exactly one old owner" is about
	# the join alone.
	cp "$OWN_FILE" "$OWN_JOIN_FILE"

	stage 3 "a join moves about a quarter of the shards and nothing else"
	start_worker w4
	wait_registered w4
	local seed4 w
	seed4=$(seed_of w4)
	log "  w4 seed $seed4"
	for w in w1 w2 w3; do
		wait_until "$WAIT_MEMBERSHIP" "$w: membership committed member for w4" \
			membership_committed_all_roles "$w" "$seed4" member
		wait_until "$WAIT_MEMBERSHIP" "$w: member_cnt 4 for w4's seed" \
			member_cnt_seen "$w" "$seed4" 4
	done
	# "w4 logs the same for the three others and itself" — the same record,
	# w4's own view of the four-member fleet is what its ownership share is
	# computed from, and only w1..w3's views were checked above.
	#
	# member_cnt is the size of the effective set AFTER each commit (VW6), and
	# a joiner commits all four registrations within one grace window, so its
	# records ramp 1,2,3,4 per role in an arbitrary order — only the
	# last-committed seed of a role ever carries 4. Asserting member_cnt 4 for
	# a NAMED seed is therefore wrong in w4's own log (it is right in w1..w3's,
	# where w4's commit is the one that takes the set from 3 to 4). What must
	# hold here is that w4 commits all four as members and that its final view
	# per role is a four-member set.
	for w in w1 w2 w3; do
		wait_until "$WAIT_MEMBERSHIP" "w4: membership committed member for $w" \
			membership_committed_all_roles w4 "$(seed_of "$w")" member
	done
	wait_until "$WAIT_MEMBERSHIP" "w4: membership committed member for itself" \
		membership_committed_all_roles w4 "$seed4" member
	wait_until "$WAIT_MEMBERSHIP" "w4: a four-member effective set in every role" \
		max_member_cnt_is w4 4
	wait_until "$WAIT_MEMBERSHIP" "the four-member ownership table" \
		owners_settled 40 w1 w2 w3 w4
	assert_owners 40 w1 w2 w3 w4
	refresh_owners w1 w2 w3 w4
	local moved=0 stable=0 shard old new
	for role in dn cn sp; do
		local cnt
		cnt=$(owners_from "$role" | awk '$2 == "w4"' | wc -l | tr -d ' ')
		assert_between "$cnt" 40 90 "role $role: shards owned by the joiner w4"
		while read -r shard new; do
			old=$(awk -v r="$role" -v s="$shard" \
				'$1 == r && $2 == s { print $3 }' "$OWN_BEFORE_FILE")
			if [ "$new" = w4 ]; then
				moved=$((moved + 1))
				# EXACTLY ONE worker released the shard since the join, and it
				# is the old owner. Counting the old owner's own records alone
				# would miss a second worker releasing the same shard; counting
				# over the whole log would count the fleet restart's ramp-up,
				# hence the pre-join baseline.
				local rel
				rel=$(awk -v r="$role" -v s="$shard" '
					FNR == NR {
						if ($2 == r && $3 == s && $4 == "released") {
							before[$1]++
						}
						next
					}
					$2 == r && $3 == s && $4 == "released" { after[$1]++ }
					END {
						for (w in after) {
							if (after[w] > before[w] + 0) print w
						}
					}' "$OWN_JOIN_FILE" "$OWN_FILE" | sort -u | tr '\n' ' ')
				assert_eq "$rel" "$old " \
					"role $role shard $shard: released by exactly one worker, the old owner $old"
			else
				assert_eq "$new" "$old" \
					"role $role shard $shard: owner unchanged by the join"
				stable=$((stable + 1))
			fi
		done < <(owners_from "$role")
	done
	log "  $moved shards moved to w4, $stable kept their owner"
	assert_ge "$moved" 1 "shards moved by the join"

	stage 4 "attribution: the fake's trace ids name the owner"
	# `checked` counts the DNs whose shard the join actually moved, and it can
	# legitimately be 0: the four DN shards are fixed (00, 55, aa, ff) while
	# w4's seed is random, so P(none of the four moved) = (3/4)^4 ≈ 32 % and
	# requiring one would fail a third of all runs. So the loop asserts
	# something for EVERY DN, the unmoved ones included: a shard
	# that did not move must never have been driven by anybody but its
	# unchanged owner, and every SyncupDn of every DN carries revision 1. The
	# deterministic form of the moved-shard proof is case F step 1, which
	# kills the owner of (dn, 00) and asserts exactly this handoff.
	local checked=0 dshard downer dseed8 dir
	for i in 1 2 3 4; do
		dshard=${shards[$((i - 1))]}
		dir=$(dn_dir "$i")
		downer=$(awk -v r=dn -v s="$dshard" '$1 == r && $2 == s { print $3 }' "$OWN_BEFORE_FILE")
		new=$(owners_from dn | awk -v s="$dshard" '$1 == s { print $2 }')
		assert_ge "$(reqs "$dir" SyncupDn)" 1 "$dir: SyncupDn requests"
		local old8 new8 seeds
		old8=$(seed_of "$downer" | cut -c1-8)
		new8=$(seed8 "$new")
		if [ "$downer" = "$new" ]; then
			# Unmoved: the DnConf was written after the three-member table had
			# settled, so its owner is the ONLY worker that may ever have
			# driven it — including across the join.
			seeds=$(recsr "$(apath "$dir")" \
				'select(.msg == "grpc server request")
				 | select((.method | split("/") | last) == "SyncupDn")
				 | (.trace_id | split("-")[0])' | sort -u | tr '\n' ',')
			assert_eq "$seeds" "$new8," \
				"$dir (shard $dshard, unmoved): every SyncupDn came from $new alone"
		else
			checked=$((checked + 1))
			log "  dn $i (shard $dshard) moved from $downer to $new"
			# The same revision, from the old owner's seed and then the new.
			assert_ge "$(trace_reqs "$dir" SyncupDn "$old8")" 1 \
				"$dir: a SyncupDn from the old owner $downer"
			# NOT "a SyncupDn from the new owner": RW4 step 5 says the first
			# sync after a shard handoff happens THROUGH THE ROUND — the new
			# owner issues a Syncup* only when the reply's code != 0 or its
			# revision differs from the desired one. Here the agent is already
			# at the desired revision, so a correct worker sends NO SyncupDn
			# and simply advances `synced` from the clean Check reply (RW2).
			# Verified against a real run: the fake's log carried exactly one
			# SyncupDn, from the OLD owner's seed8, and the new owner drove it
			# by Check rounds alone.
			#
			# The handoff evidence is therefore the Check stream, which the
			# per-DN loop below asserts for every DN: after settling, the
			# rounds of the last 3 s must carry the CURRENT owner's seed8 and
			# nobody else's. Here we pin the old owner's syncup and the new
			# owner's rounds, and that none of those rounds led to a SyncupDn.
			# The handover is seconds old by now — step 3 waited for the
			# ownership table to settle — so a re-sync that followed the new
			# owner's first reply would already be in the log.
			wait_until "$WAIT_MEMBERSHIP" "$dir: CheckDn rounds from the new owner $new" \
				trace_req_ge 1 "$dir" CheckDn "$new8"
			assert_eq "$(trace_reqs "$dir" SyncupDn "$new8")" 0 \
				"$dir: SyncupDn requests from the new owner $new (RW4 step 5: none)"
		fi
		local revs
		revs=$(recsr "$(apath "$dir")" \
			'select(.msg == "grpc server request")
			 | select((.method | split("/") | last) == "SyncupDn")
			 | select(has("data")) | (.data.revision // 0 | tostring)' |
			sort -u | tr '\n' ',')
		assert_eq "$revs" "1," "$dir: every SyncupDn carried the same revision"
	done
	# Whether or not a DN's shard moved, every round in the last three seconds
	# must come from the shard's CURRENT owner and nobody else. The clock is
	# read in a statement of its own, as in case D step 12: read inside an
	# argument, a failed read would be an empty stamp, midnight today to
	# `date`, and the check would take in every one of the last 20 rounds
	# recent_seeds reads, not only those of the last three seconds.
	local now_at cutoff
	now_at=$(server_now)
	cutoff=$(ts_epoch "$now_at")
	sleep 3
	for i in 1 2 3 4; do
		dshard=${shards[$((i - 1))]}
		dir=$(dn_dir "$i")
		downer=$(owners_from dn | awk -v s="$dshard" '$1 == s { print $2 }')
		dseed8=$(seed8 "$downer")
		assert_eq "$(recent_seeds "$dir" CheckDn "$cutoff")" "$dseed8," \
			"$dir: the CheckDn rounds of the last 3s come from $downer only"
	done
	log "  $checked of the four DN shards moved and were checked end to end"
	if [ "$checked" -eq 0 ]; then
		log "  (no DN shard moved this run — the moved-shard attribution is"
		log "   proven deterministically by case F step 1)"
	fi

	stage 5 "SIGKILL: dead after 2x the interval, nonmember one leave grace later"
	local seed2 kill_at
	seed2=$(seed_of w2)
	kill_at=$(sig_dir_at w2 KILL)
	wait_gone w2 "$WAIT_SHORT"
	# VW6 is per worker: each survivor observes the death and commits it in
	# its own log, so all three are inspected. w1's record is additionally the
	# one the latency comparison of step 6 uses.
	for w in w1 w3 w4; do
		wait_until $((4 + WAIT_SHORT)) "$w: membership observed dead for w2" \
			membership_observed "$w" "$seed2" dead
		wait_until "$WAIT_MEMBERSHIP" "$w: membership committed nonmember for w2" \
			membership_committed_all_roles "$w" "$seed2" nonmember
	done
	wait_until "$WAIT_MEMBERSHIP" "w2's registrations to be garbage-collected" \
		worker_not_listed "$seed2"
	wait_until "$WAIT_MEMBERSHIP" "the three-member table over w1 w3 w4" \
		owners_settled 50 w1 w3 w4
	assert_owners 50 w1 w3 w4
	local kill_commit kill_latency
	kill_commit=$(rec_time "$(wpath w1)" \
		'.msg == "membership committed" and .seed == $s and .state == "nonmember" and .role == "dn"' \
		1 --arg s "$seed2")
	kill_latency=$(ts_delta "$kill_commit" "$kill_at")
	log "  SIGKILL -> nonmember commit: ${kill_latency}s"

	stage 6 "SIGTERM: the owner deletes its own keys, so the commit is sooner"
	local seed4_now term_at stops4
	seed4_now=$(seed_of w4)
	stops4=$(count_recs "$(wpath w4)" 'select(.msg == "worker stopping")')
	term_at=$(sig_dir_at w4 TERM)
	wait_until "$WAIT_MEMBERSHIP" "w4: worker stopping" \
		worker_stopped_since w4 "$stops4"
	wait_gone w4 "$WAIT_MEMBERSHIP"
	assert_eq "$(recsr "$(wpath w4)" '.msg' | tail -n 1)" "worker stopping" \
		"w4's log ends with worker stopping"
	wait_until "$WAIT_SHORT" "w4's registrations to disappear at once" \
		worker_not_listed "$seed4_now"
	# Both survivors commit it, each inside one leave grace; w1's record is
	# then the one the latency comparison below reads.
	for w in w1 w3; do
		wait_until $((VOTE_LEAVE_GRACE + 2)) "$w: membership committed nonmember for w4" \
			membership_committed_all_roles "$w" "$seed4_now" nonmember
	done
	local term_commit term_latency
	term_commit=$(rec_time "$(wpath w1)" \
		'.msg == "membership committed" and .seed == $s and .state == "nonmember" and .role == "dn"' \
		1 --arg s "$seed4_now")
	term_latency=$(ts_delta "$term_commit" "$term_at")
	log "  SIGTERM -> nonmember commit: ${term_latency}s"
	# The bounds are DERIVED here, from the rules this step tests (CM5, VW3).
	#
	# SIGTERM deletes the registrations at once (CM5), so a peer sees the
	# disappear immediately and commits one leave grace later (VW5):
	#     term_latency ~ VOTE_LEAVE_GRACE, and always < VOTE_LEAVE_GRACE + 2.
	# SIGKILL deletes nothing, so a peer must first watch the registration go
	# stale at lastSeen + 2*VOTE_INTERVAL and only then run the leave grace.
	# Measured from the SIGNAL, that is
	#     2*VOTE_INTERVAL + VOTE_LEAVE_GRACE - (time since the victim's last put)
	# and the victim heartbeats every VOTE_INTERVAL, so the true window is
	#     [VOTE_INTERVAL + VOTE_LEAVE_GRACE, 2*VOTE_INTERVAL + VOTE_LEAVE_GRACE]
	# = [15, 17] s at this suite's timers. Where inside that window a run
	# lands depends on where the kill fell in the victim's heartbeat cycle, so
	# the floor asserted below is VOTE_INTERVAL + VOTE_LEAVE_GRACE and the
	# ceiling carries the same 2 s of slack as SIGTERM's.
	#
	# What the step actually proves is the ORDERING — a graceful stop is
	# committed measurably sooner because it skips the dead-detection window —
	# so that is asserted explicitly alongside the derived bounds.
	local kill_floor
	kill_floor=$((VOTE_INTERVAL + VOTE_LEAVE_GRACE))
	ts_lt "$term_latency" $((VOTE_LEAVE_GRACE + 2)) ||
		die "SIGTERM commit latency ${term_latency}s, want < $((VOTE_LEAVE_GRACE + 2))s"
	ts_ge "$kill_latency" "$kill_floor" ||
		die "SIGKILL commit latency ${kill_latency}s, want >= ${kill_floor}s (VOTE_INTERVAL + VOTE_LEAVE_GRACE)"
	ts_lt "$kill_latency" $((2 * VOTE_INTERVAL + VOTE_LEAVE_GRACE + 2)) ||
		die "SIGKILL commit latency ${kill_latency}s exceeds 2*VOTE_INTERVAL + VOTE_LEAVE_GRACE"
	ts_lt "$term_latency" "$kill_latency" ||
		die "SIGTERM (${term_latency}s) was not committed sooner than SIGKILL (${kill_latency}s): the CM5 key delete bought nothing"
	wait_until "$WAIT_MEMBERSHIP" "the two-member table over w1 w3" \
		owners_settled 50 w1 w3
	assert_owners 50 w1 w3

	stage 7 "SIGSTOP / SIGCONT: the self-fence of VW8 (a)"
	local seed3 held3 rel_before
	seed3=$(seed_of w3)
	# Every shard w3 holds under the old seed, ALL THREE ROLES: VW8 (a) is
	# "w3 logged `shard released` for every shard it held before driving
	# anything under the new seed", so the SET is what has to match — one
	# release record in the dn role proves almost nothing.
	#
	# The releases are counted from HERE: w3 has already released, under this
	# same seed, every shard the join of step 3 moved to w4, and those are
	# neither held now nor part of the fence.
	refresh_owners w1 w3
	held3=$(for role in dn cn sp; do
		owners_from "$role" | awk -v r="$role" '$2 == "w3" { print r, $1 }'
	done | sort)
	[ -n "$held3" ] || die "w3 held no shard before the SIGSTOP"
	rel_before=$(count_recs "$(wpath w3)" \
		'select(.msg == "shard released") | select(.seed == $s)' --arg s "$seed3")
	sig_dir w3 STOP
	wait_until $((4 + WAIT_SHORT)) "w1: membership observed dead for w3" \
		membership_observed w1 "$seed3" dead
	wait_until "$WAIT_MEMBERSHIP" "w1: membership committed nonmember for w3" \
		membership_committed_all_roles w1 "$seed3" nonmember
	wait_until "$WAIT_MEMBERSHIP" "w1 to own all 256 shards of every role" \
		w1_owns_everything
	sig_dir w3 CONT
	wait_until "$WAIT_MEMBERSHIP" "w3: worker fenced reason=heartbeat_stalled" \
		fenced_since w3 "$seed3"
	local seed3_new
	seed3_new=$(seed_of w3)
	assert_ne "$seed3_new" "$seed3" "w3's seed after the fence"
	wait_until "$WAIT_MEMBERSHIP" "w1: membership committed member for w3's new seed" \
		membership_committed_all_roles w1 "$seed3_new" member
	wait_until "$WAIT_MEMBERSHIP" "the two-member table over w1 w3 again" \
		owners_settled 50 w1 w3
	assert_owners 50 w1 w3
	# The read is a statement of its own: `$(ctl … | grep -c …)` would count 0
	# on a FAILED read too and the assertion would pass on a dropped ssh.
	local live_seeds
	live_seeds=$(worker_seeds)
	assert_eq "$(printf '%s\n' "$live_seeds" | grep -cx "$seed3" || true)" 0 \
		"the fenced seed's registrations"
	# VW8: EVERY shard held under the old seed is released, and all of it
	# before anything is driven under the new one.
	local released3 first_new_owned last_old_released
	released3=$(recsr "$(wpath w3)" \
		'select(.msg == "shard released") | select(.seed == $s)
		 | "\(.role) \(.shard)"' --arg s "$seed3" |
		tail -n +$((rel_before + 1)) | sort -u)
	assert_eq "$released3" "$held3" \
		"w3: the shards released under the fenced seed are exactly the ones it held"
	last_old_released=$(recsr "$(wpath w3)" \
		'select(.msg == "shard released") | select(.seed == $s) | .time' --arg s "$seed3" |
		tail -n 1)
	first_new_owned=$(recsr "$(wpath w3)" \
		'select(.msg == "shard owned") | select(.seed == $s) | .time' --arg s "$seed3_new" |
		sed -n 1p)
	[ -n "$last_old_released" ] ||
		die "w3 released no shard under its old seed (it held: $held3)"
	[ -n "$first_new_owned" ] || die "w3 owned no shard under its new seed"
	ts_lt "$(ts_epoch "$last_old_released")" "$(ts_epoch "$first_new_owned")" ||
		die "w3 owned a shard under the new seed before releasing the old ones"

	stage 8 "w2 and w4 stay stopped until the next fleet restart"
	# This step leaves w2 and w4 to the fleet restart of the next case (VW7),
	# and that restart starts w1 w2 w3, the three-worker baseline of
	# dnv-worker.md, Integration test plan, Topology. So w2 comes back and w4
	# deliberately does NOT: w4 is case E's own extra worker, and every later
	# case asserts its ownership tables over the three-worker fleet.
	# fleet_restart's stop loop covers w4 anyway (it is a no-op for a worker
	# this script already knows is down).
	log "  leaving w2 and w4 stopped; the next fleet restart returns to w1 w2 w3"
}

owners_settled() { # <min> <worker…>
	local min=$1
	shift
	local want
	want=$(printf '%s\n' "$@" | sort | tr '\n' ' ')
	refresh_owners "$@"
	local role table
	for role in dn cn sp; do
		table=$(owners_from "$role")
		[ "$(printf '%s\n' "$table" | awk 'NF' | wc -l | tr -d ' ')" -eq 256 ] || return 1
		[ "$(printf '%s\n' "$table" | awk 'NF { print $2 }' | sort -u | tr '\n' ' ')" = "$want" ] ||
			return 1
		local w cnt
		for w in "$@"; do
			cnt=$(printf '%s\n' "$table" | awk -v w="$w" 'NF && $2 == w' | wc -l | tr -d ' ')
			[ "$cnt" -ge "$min" ] || return 1
		done
	done
	return 0
}

fenced_since() { # <w> <old seed>
	count_ge 1 count_recs "$(wpath "$1")" \
		'select(.msg == "worker fenced")
		 | select(.old_seed == $s and .reason == "heartbeat_stalled")' \
		--arg s "$2"
}

trace_reqs() { # <agent> <method> <seed8>
	count_recs "$(apath "$1")" \
		"select(.msg == \"grpc server request\" or .msg == \"grpc server recv\")
		 | select((.method | split(\"/\") | last) == \"$2\")
		 | select((.trace_id | split(\"-\")[0]) == \$s)" --arg s "$3"
}

trace_req_ge() { # <n> <agent> <method> <seed8>
	count_ge "$1" trace_reqs "$2" "$3" "$4"
}

# recent_seeds prints the distinct seed8 prefixes of one method's records that
# are newer than a cutoff. The cutoff is a SERVER clock reading, and each
# record's own timestamp is converted the same way, so "in the last N seconds"
# never depends on the driver's clock. Only the last 20 records are considered:
# a round is one second, so that is far more history than any window asked for.
recent_seeds() { # <agent> <method> <cutoff epoch>
	local pairs t seed out=""
	pairs=$(recsr "$(apath "$1")" \
		'select(.msg == "grpc server recv" or .msg == "grpc server request")
		 | select((.method | split("/") | last) == $m)
		 | "\(.time) \(.trace_id | split("-")[0])"' --arg m "$2" | tail -n 20)
	while read -r t seed; do
		[ -n "$t" ] || continue
		ts_ge "$(ts_epoch "$t")" "$3" || continue
		out="$out$seed"$'\n'
	done <<<"$pairs"
	printf '%s' "$out" | sort -u | tr '\n' ','
}

# ---------------------------------------------------------------------------
# Case F — handoff (dnv-worker.md, Integration test plan, Cases)
# ---------------------------------------------------------------------------

case_handoff() {
	CASE=handoff

	stage 1 "a killed owner's DN shard is re-driven at the same revision"
	new_cluster handoff
	put_dn 1 8
	wait_until "$WAIT_SHORT" "dn0: SyncupDn revision 1" \
		req_ge 1 dn0 SyncupDn '(.revision | tostring) == "1"'
	local owner survivors=() w
	owner=$(owner_of dn 00)
	[ -n "$owner" ] || die "no owner for (dn, 00)"
	log "  (dn, 00) is owned by $owner"
	local old8
	old8=$(seed8 "$owner")
	assert_ge "$(trace_reqs dn0 SyncupDn "$old8")" 1 \
		"dn0: a SyncupDn from the owner before the kill"
	sig_dir "$owner" KILL
	wait_gone "$owner" "$WAIT_SHORT"
	wait_until "$WAIT_MEMBERSHIP" "another worker to own (dn, 00)" \
		shard_owner_changed dn 00 "$owner"
	local new_owner new8
	new_owner=$(owner_of dn 00)
	new8=$(seed8 "$new_owner")
	log "  (dn, 00) moved to $new_owner"
	# The new owner re-drives the DN through its Check stream, not through a
	# SyncupDn: RW4 step 5 issues a Syncup* only when the reply's code != 0 or
	# its revision differs from the desired one, and a SIGKILLed owner leaves
	# the agent AT the desired revision — so a correct worker sends none, and
	# `synced` advances from the clean Check reply (RW2). "Re-driven at the
	# same revision" is therefore proven by the Check rounds below plus the
	# revision check here, which still pins that no syncup ever carried a
	# revision other than 1 — and none of those rounds may lead to a SyncupDn
	# from the new owner. This is the deterministic twin of case E step 4's
	# moved-shard branch; a re-sync issued on the new owner's first reply
	# follows it at once, well before the read below, which costs a full ssh.
	wait_until "$WAIT_MEMBERSHIP" "dn0: CheckDn rounds from the new owner" \
		trace_req_ge 1 dn0 CheckDn "$new8"
	assert_eq "$(trace_reqs dn0 SyncupDn "$new8")" 0 \
		"dn0: SyncupDn requests from the new owner $new_owner (RW4 step 5: none)"
	assert_eq "$(recsr "$(apath dn0)" \
		'select(.msg == "grpc server request")
		 | select((.method | split("/") | last) == "SyncupDn")
		 | select(has("data")) | (.data.revision // 0 | tostring)' |
		sort -u | tr '\n' ',')" "1," \
		"dn0: every SyncupDn carried revision 1 (the same revision, re-driven)"
	# "err_epoch 0 THROUGHOUT", not "0 once the handoff has finished": one
	# read after the fact cannot see an epoch that was set and cleared while
	# the shard was moving. The health bookkeeping can — HL1 writes a `health
	# changed` record on every transition, and neither the killed owner nor
	# the new one may have written one for this DN.
	assert_eq "$(dn_err_epoch 1)" 0 "dn 1 err_epoch across the handoff"
	assert_eq "$(health_changed_cnt dn unreachable)" 0 \
		"health changed record=dn reason=unreachable across the handoff"
	assert_eq "$(health_changed_cnt dn error_row)" 0 \
		"health changed record=dn reason=error_row across the handoff"

	stage 2 "a flip mid-handoff happens once"
	put_dn 2 8
	put_cn 1 64
	# Neither side of the metadata group is ready while the override is in
	# place, so neither is flipped provisioned; the data group's sides are
	# flipped at once. The primary keeps every mirror from running, so no
	# group and no store is marked created (AR15) and the provisioned flips
	# are the only writes that move SpRev.
	set_behavior dn0 <<'EOF'
{"objects": {"side 1:1:1": {"ready": false}}}
EOF
	set_behavior dn1 <<'EOF'
{"objects": {"side 1:2:2": {"ready": false}}}
EOF
	set_behavior cn0 <<'EOF'
{"objects": {"cntlr 1:1": {"mirrors": {"1": {"state": "NONE"}, "2": {"state": "NONE"}}}}}
EOF
	ctl put-sp --name sp0 --id 1 --shard 00 --slots 0,1 --level 0 \
		--thresholds "$THRESHOLDS" --lwm "$LWM" \
		--cntlr 1:1:0:true \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:2 \
		--leg 1:1:0 --leg 1:2:1 --leg 2:3:0 --leg 2:4:1 \
		--side 1:1:1 --side 2:2:2 --side 3:3:1 --side 4:4:2
	wait_until "$WAIT_SYNCUP" "dn0: SyncupSide with provisioned false" \
		req_ge 1 dn0 SyncupSide \
		'(.side_pointer.side_id | tostring) == "1" and ((.side_conf.provisioned // false) == false)'
	wait_until "$WAIT_SYNCUP" "dn1: SyncupSide with provisioned false" \
		req_ge 1 dn1 SyncupSide \
		'(.side_pointer.side_id | tostring) == "2" and ((.side_conf.provisioned // false) == false)'
	local sp_owner
	sp_owner=$(owner_of sp 00)
	[ -n "$sp_owner" ] || die "no owner for (sp, 00)"
	log "  (sp, 00) is owned by $sp_owner"
	wait_until "$WAIT_SYNCUP" "the data group's sides provisioned" \
		sides_provisioned sp0 1 3 4
	local rev
	rev=$(sp_rev 1)
	sig_dir "$sp_owner" KILL
	wait_gone "$sp_owner" "$WAIT_SHORT"
	survivors=()
	for w in w1 w2 w3; do
		if [ "${RUNNING[$w]-}" = 1 ]; then survivors+=("$w"); fi
	done
	wait_until "$WAIT_MEMBERSHIP" "another worker to own (sp, 00)" \
		shard_owner_changed sp 00 "$sp_owner"
	local sp_new
	sp_new=$(owner_of sp 00)
	log "  (sp, 00) moved to $sp_new"
	# As in stage 1: the new owner re-drives the side through its Check
	# stream. RW4 step 5 issues a Syncup* only on a code != 0 or a revision
	# mismatch, and the killed owner left the agent at the desired revision,
	# so a correct worker sends no SyncupSide here. What must hold is that the
	# new owner is driving the side and that the revision did not move.
	wait_until "$WAIT_MEMBERSHIP" "dn0: CheckSide rounds from the new sp owner" \
		trace_req_ge 1 dn0 CheckSide "$(seed8 "$sp_new")"
	assert_eq "$(sp_rev 1)" "$rev" "SpRev across the sp handoff (the same revision)"
	assert_eq "$(last_req dn0 SyncupSide \
		'(.side_pointer.side_id | tostring) == "1"' | "$JQ" -r \
		'"\(.revision) \(.side_conf.provisioned // false)"')" "$rev false" \
		"dn0: the new owner re-drove side 1 at the same revision, still unprovisioned"

	# Released one side at a time, so "exactly one flip and exactly one SpRev
	# bump" is checkable per side rather than depending on whether the
	# coordinator happened to batch both into one STM (RW18's "MAY").
	local flips
	flips=$(flip_cnt provisioned)
	clear_behavior dn0
	wait_until "$WAIT_SHORT" "side 1 provisioned" side_provisioned sp0 1 1
	assert_eq "$(flip_cnt provisioned)" $((flips + 1)) \
		"flip applied kind=provisioned records for side 1 (exactly one)"
	assert_eq "$(sp_rev 1)" $((rev + 1)) "SpRev advanced by exactly one"
	rev=$((rev + 1))
	flips=$(flip_cnt provisioned)
	clear_behavior dn1
	wait_until "$WAIT_SHORT" "side 2 provisioned" side_provisioned sp0 1 2
	assert_eq "$(flip_cnt provisioned)" $((flips + 1)) \
		"flip applied kind=provisioned records for side 2 (exactly one)"
	assert_eq "$(sp_rev 1)" $((rev + 1)) "SpRev advanced by exactly one"
	flips=$(flip_cnt provisioned)
	assert_none_for 5 "a repeated flip after the handoff" \
		flip_gt "$flips" provisioned

	stage 3 "both sides released together: one flip per side, one bump per STM"
	# The handoff case (dnv-worker.md, Integration test plan, Cases) asks of
	# the flip only that one in the middle of a handoff is applied exactly
	# once, and for sides that finish together RW18 says only that several
	# sides reported within one round MAY share one STM — and the coordinator
	# logs one record per side it WROTE, all carrying that STM's revision. So
	# the batched round is run (step 2 releases one side at a time and never
	# exercises it) and the invariants RW18 actually guarantees are asserted:
	# each side flips exactly once, and SpRev advances by exactly the number
	# of distinct revisions those records carry — one if the STM was shared,
	# two if it was not, never more, and never a side twice.
	#
	# A second SP is needed because a provisioned side never goes back.
	set_behavior dn0 <<'EOF'
{"objects": {"side 2:1:1": {"ready": false}}}
EOF
	set_behavior dn1 <<'EOF'
{"objects": {"side 2:2:2": {"ready": false}}}
EOF
	set_behavior cn0 <<'EOF'
{"objects": {
  "cntlr 1:1": {"mirrors": {"1": {"state": "NONE"}, "2": {"state": "NONE"}}},
  "cntlr 2:1": {"mirrors": {"1": {"state": "NONE"}, "2": {"state": "NONE"}}}}}
EOF
	ctl put-sp --name sp1 --id 2 --shard 00 --slots 0,1 --level 0 \
		--thresholds "$THRESHOLDS" --lwm "$LWM" \
		--cntlr 1:1:0:true \
		--slice 1:0 \
		--group 1:1:meta:0 --group 1:2:data:2 \
		--leg 1:1:0 --leg 1:2:1 --leg 2:3:0 --leg 2:4:1 \
		--side 1:1:1 --side 2:2:2 --side 3:3:1 --side 4:4:2
	local unprov='(.side_pointer.sp_id | tostring) == "2"
		and (.side_pointer.side_id | tostring) == $sid
		and ((.side_conf.provisioned // false) == false)'
	wait_until "$WAIT_SYNCUP" "dn0: sp1's side 1, provisioned false" \
		req_ge 1 dn0 SyncupSide "$unprov" --arg sid 1
	wait_until "$WAIT_SYNCUP" "dn1: sp1's side 2, provisioned false" \
		req_ge 1 dn1 SyncupSide "$unprov" --arg sid 2
	wait_until "$WAIT_SYNCUP" "sp1's data group's sides provisioned" \
		sides_provisioned sp1 1 3 4
	local sp1_rev sp1_flips
	sp1_rev=$(sp_rev 2)
	sp1_flips=$(flip_records 2 | awk '$1 == 1 || $1 == 2' | wc -l | tr -d ' ')
	assert_eq "$sp1_flips" 0 "sp1: flips of sides 1 and 2 before the release"
	# Back-to-back writes, so both sides report their lvols ready in the
	# round that follows — whether the coordinator batches them is its
	# choice.
	clear_behavior dn0
	clear_behavior dn1
	wait_until "$WAIT_SHORT" "sp1's side 1 provisioned" side_provisioned sp1 1 1
	wait_until "$WAIT_SHORT" "sp1's side 2 provisioned" side_provisioned sp1 1 2
	local batch sides bumps
	batch=$(flip_records 2 | awk '$1 == 1 || $1 == 2')
	sides=$(printf '%s\n' "$batch" | awk 'NF { print $1 }' | sort | tr '\n' ',')
	assert_eq "$sides" "1,2," "sp1: exactly one flip record per side, neither twice"
	bumps=$(printf '%s\n' "$batch" | awk 'NF { print $2 }' | sort -u | wc -l | tr -d ' ')
	assert_between "$bumps" 1 2 "sp1: distinct revisions across the flip batch"
	assert_eq "$(sp_rev 2)" $((sp1_rev + bumps)) \
		"sp1: SpRev advanced by exactly one per flip STM"
	sp1_flips=$(flip_records 2 | wc -l | tr -d ' ')
	assert_none_for 5 "a repeated flip of sp1's sides" \
		flip_records_gt "$sp1_flips" 2

	stage 4 "the ownership table over the surviving workers"
	assert_owners $((256 / ${#survivors[@]})) "${survivors[@]}"
}

shard_owner_changed() { # <role> <shard> <old owner>
	local now
	now=$(owner_of "$1" "$2")
	[ -n "$now" ] && [ "$now" != "$3" ]
}

flip_gt() { # <n> <kind>
	count_gt "$1" flip_cnt "$2"
}

# ---------------------------------------------------------------------------
# The three-member etcd mode (dnv-worker.md, Integration test plan, The
# three-member etcd mode): five cases over etcd faults, each case's
# expectation the outcome the plan gives for this etcd and these timers
# ---------------------------------------------------------------------------

# etcdctl_at runs the shipped etcdctl against <endpoints>.
etcdctl_at() { # <endpoints> <args…>
	local eps=$1
	shift
	sshw "$WORK/bin/etcdctl --endpoints $eps --command-timeout=5s $*"
}

# etcd_leader prints the member that leads: the one whose own id is the
# leader it names. It reads etcdctl's fields output, so no 64-bit member id
# passes through a JSON number, and it fails when no member answers as the
# leader.
etcd_leader() {
	local m out id lead
	for m in $(seq 1 "$ETCD_MEMBERS"); do
		out=$(etcdctl_at "$(etcd_endpoint "$m")" endpoint status -w fields) ||
			continue
		id=$(printf '%s\n' "$out" | awk -F' : ' '$1 == "\"MemberID\"" { print $2 }')
		lead=$(printf '%s\n' "$out" | awk -F' : ' '$1 == "\"Leader\"" { print $2 }')
		if [ -n "$id" ] && [ "$id" = "$lead" ]; then
			printf '%s' "$m"
			return 0
		fi
	done
	return 1
}

leader_is() { # <member>
	local now
	now=$(etcd_leader) || return 1
	[ "$now" = "$1" ]
}

# move_leader_off moves etcd's leadership from member <m>, when it leads, to
# another member: etcdctl names a member by its id in hex, which the member
# list prints beside the member's name.
move_leader_off() { # <m>
	local lead target m id
	lead=$(etcd_leader) || die "no member answers as the leader"
	[ "$lead" = "$1" ] || return 0
	for m in $(seq 1 "$ETCD_MEMBERS"); do
		[ "$m" = "$1" ] || target=$m
	done
	id=$(etcdctl_at "$ETCD_ENDPOINTS" member list |
		awk -F', ' -v n="$(etcd_name "$target")" '$3 == n { print $1 }')
	[ -n "$id" ] || die "no member id for member $target"
	log "  moving the leadership from member $1 to member $target ($id)"
	etcdctl_at "$(etcd_endpoint "$1")" move-leader "$id" >/dev/null
	wait_until "$WAIT_SHORT" "member $target leads" leader_is "$target"
}

# stop_for stops member <m> for <secs> on the server, in one remote command,
# so that the stop lasts what the case means and no ssh connect more, and
# continues it on the way out whatever ends the command.
stop_for() { # <m> <secs>
	sshw "p=\$(cat $WORK/$(etcd_dir "$1")/pid); trap 'kill -CONT \$p' EXIT;" \
		"kill -STOP \$p; sleep $2"
}

# raft_term prints the raft term member <m> reports: a leader's stop starts an
# election, which raises it, and a follower's stop leaves it as it was.
raft_term() { # <m>
	local out term
	out=$(etcdctl_at "$(etcd_endpoint "$1")" endpoint status -w fields) ||
		return 1
	term=$(printf '%s\n' "$out" |
		awk -F' : ' '$1 == "\"RaftTerm\"" { print $2; exit }')
	want_number "$term" "member $1's raft term"
	printf '%s' "$term"
}

# busiest_member prints the member that serves the most watch streams, and
# dies when none serves one, and on a stream count that does not read: it
# runs inside its callers' $( ), where set -e is off, so the read dies by
# hand, and the caller's assignment stops the run.
busiest_member() {
	local m n most=0 busy=""
	for m in $(seq 1 "$ETCD_MEMBERS"); do
		n=$(watch_streams "$m") ||
			die "member $m's watch streams could not be read"
		log "  member $m serves $n watch streams"
		if [ "$n" -gt "$most" ]; then
			most=$n
			busy=$m
		fi
	done
	[ -n "$busy" ] || die "no member serves a watch stream"
	printf '%s' "$busy"
}

leader_is_not() { # <member>
	local now
	now=$(etcd_leader) || return 1
	[ "$now" != "$1" ]
}

# etcd_head_rev prints the store's revision: the largest the members report,
# as etcdctl's endpoint status reads each member it is given; it fails when a
# member does not answer.
etcd_head_rev() {
	local out rev
	out=$(etcdctl_at "$ETCD_ENDPOINTS" endpoint status -w fields) || return 1
	rev=$(printf '%s\n' "$out" | awk -F' : ' '$1 == "\"Revision\"" { print $2 }' |
		sort -n | tail -n 1)
	want_number "$rev" "the store's revision"
	printf '%s' "$rev"
}

# watch_streams prints how many watch streams member <m> serves, from its
# metrics: a client's watches of one connection share a stream, so the
# member with the most streams is the one whose stop ends the most watches.
watch_streams() { # <m>
	local out n
	out=$(sshw "python3 -c \"import sys, urllib.request; sys.stdout.write(urllib.request.urlopen('http://$(etcd_endpoint "$1")/metrics', timeout=5).read().decode())\"") ||
		return 1
	n=$(printf '%s\n' "$out" |
		awk '$1 == "etcd_debugging_mvcc_watch_stream_total" { print $2 }')
	want_count "$n" "member $1's watch streams"
	printf '%s' "$n"
}

# want_count dies unless a count read back is a plain number, zero included:
# a read that failed prints nothing.
want_count() { # <value> <label>
	case "$1" in
	'' | *[!0-9]*) die "$2 read back as '$1'" ;;
	esac
}

# fences counts the `worker fenced` records of w1..w3 that pass the jq test
# <filter> (`true` for all).
fences() { # <filter>
	wcount "select(.msg == \"worker fenced\") | select($1)"
}

fences_gt() { # <n> <filter>
	count_gt "$1" fences "$2"
}

# failed_reg_puts counts the heartbeat puts of w1..w3 that failed: an `etcd
# put` record of a registration key that carries an error, as a put a
# stopped member held logs when its own bound ends (dnv-worker.md VW2).
failed_reg_puts() {
	wcount 'select(.msg == "etcd put") | select((.key // "") | startswith("dnv worker ")) | select(.error != null)'
}

# every_worker_fenced_since: each of w1..w3 has logged a fence of the seed it
# ran under when the case read SEEDS0.
every_worker_fenced_since() {
	local w seed
	for w in w1 w2 w3; do
		seed=$(printf '%s\n' "$SEEDS0" | awk -v w="$w" '$1 == w { print $2 }')
		count_ge 1 count_recs "$(wpath "$w")" \
			'select(.msg == "worker fenced") | select(.old_seed == $s)' \
			--arg s "$seed" || return 1
	done
}

# read_seeds keeps each worker's seed in SEEDS0, one "w seed" line each.
read_seeds() {
	local w
	SEEDS0=$(for w in w1 w2 w3; do printf '%s %s\n' "$w" "$(seed_of "$w")"; done)
	log "  seeds: $(printf '%s' "$SEEDS0" | tr '\n' ' ')"
}

case_etcd_leader() {
	CASE=etcd_leader

	stage 1 "a leader stop of ${ETCD_LEADER_STOP}s at a vote interval of ${VOTE_INTERVAL}s fences no worker"
	# A leader stopped for less than one vote interval of this case's fleet
	# (set_vote_timers) costs an election and fails at most one tick of each
	# worker, whose puts the timeout of EU5 bounds under the dead threshold,
	# so no worker fences (VW8 (a)), as architecture.md, Running without the
	# control plane, says of a heartbeat that lands again over a leader
	# election. The stop is timed on the server.
	local lead base
	lead=$(etcd_leader) || die "no member answers as the leader"
	base=$(fences true)
	want_count "$base" "the fences before the stop"
	log "  stopping the leader, member $lead, for ${ETCD_LEADER_STOP}s"
	stop_for "$lead" "$ETCD_LEADER_STOP"
	wait_until "$WAIT_SHORT" "a member other than $lead leads" leader_is_not "$lead"
	assert_none_for $((3 * VOTE_INTERVAL + VOTE_GRACE)) \
		"a worker fenced after the leader's stop" fences_gt "$base" true
	assert_owners 50 w1 w2 w3
}

case_etcd_follower() {
	CASE=etcd_follower
	stage 1 "the member that serves the most watch streams, a follower, stopped for ${ETCD_FOLLOWER_STOP}s at the suite's vote interval: the fences it costs, by reason"
	# The member stopped is the one that serves the most watch streams, made
	# a follower first. A heartbeat put it holds ends at the put's own limit
	# and is sent again to another member (dnv-worker.md VW2), but at the
	# suite's vote interval two slow ticks in a row can still reach VW8
	# (a)'s limit, and a watch it served is quiet until the client's
	# keepalive closes the connection (EU1), which can reach VW8 (b)'s:
	# which workers fence, and for what, depends on which streams the member
	# served, so the case logs the fences and asserts the way back. Case
	# etcd_defaults asserts no fence at the default vote timers. The raft
	# term, unchanged over the stop, shows that the stopped member did not
	# lead.
	local follower lead term0 term base hb0 watch0 puts0 w line
	follower=$(busiest_member)
	move_leader_off "$follower"
	lead=$(etcd_leader) || die "no member answers as the leader"
	term0=$(raft_term "$lead")
	base=$(fences true)
	hb0=$(fences '.reason == "heartbeat_stalled"')
	watch0=$(fences '.reason == "watch_stalled"')
	puts0=$(failed_reg_puts)
	want_count "$base" "the fences before the stop"
	log "  stopping member $follower, a follower of member $lead at raft term" \
		"$term0, for ${ETCD_FOLLOWER_STOP}s"
	stop_for "$follower" "$ETCD_FOLLOWER_STOP"
	count_gt "$puts0" failed_reg_puts ||
		die "no heartbeat put met the stopped member: the stop held nothing"
	line=""
	for w in w1 w2 w3; do
		line+=" $w $(count_recs "$(wpath "$w")" 'select(.msg == "worker fenced")')"
	done
	log "  fences over the stop: $(($(fences true) - base)), for a stalled" \
		"heartbeat $(($(fences '.reason == "heartbeat_stalled"') - hb0)), for a" \
		"quiet watch $(($(fences '.reason == "watch_stalled"') - watch0));" \
		"per worker since the fleet restart:$line; heartbeat puts that failed" \
		"over the stop: $(($(failed_reg_puts) - puts0))"
	term=$(raft_term "$lead")
	assert_eq "$term" "$term0" \
		"the raft term over the stop (a moved term means the stopped member led)"
	stage 2 "the member back: the table whole"
	wait_until "$WAIT_MEMBERSHIP" "the three-member table over w1 w2 w3 again" \
		owners_settled 50 w1 w2 w3
	assert_owners 50 w1 w2 w3
}

case_etcd_defaults() {
	CASE=etcd_defaults
	stage 1 "the member that serves the most watch streams, a follower, stopped for ${ETCD_DEFAULTS_STOP}s at the default vote timers: no worker fences"
	# Case etcd_follower's stop at the default vote timers (the worker's own
	# defaults, read from the build), for two fence thresholds. A heartbeat
	# put the stopped member holds ends at its own bound and is sent again,
	# usually to another member (dnv-worker.md VW2), so no tick waits out
	# the etcd operation timeout and no worker fences.
	local follower lead base puts0 w
	follower=$(busiest_member)
	move_leader_off "$follower"
	lead=$(etcd_leader) || die "no member answers as the leader"
	read_seeds
	base=$(fences true)
	puts0=$(failed_reg_puts)
	want_count "$base" "the fences before the stop"
	log "  stopping member $follower, a follower of member $lead, for" \
		"${ETCD_DEFAULTS_STOP}s"
	sig_dir "$(etcd_dir "$follower")" STOP
	assert_none_for "$ETCD_DEFAULTS_STOP" \
		"a worker fenced while member $follower is stopped at the default vote timers" \
		fences_gt "$base" true
	sig_dir "$(etcd_dir "$follower")" CONT
	count_gt "$puts0" failed_reg_puts ||
		die "no heartbeat put met the stopped member: the stop held nothing"
	log "  heartbeat puts that failed over the stop, each tried again:" \
		"$(($(failed_reg_puts) - puts0))"
	stage 2 "the member back: every worker under its old seed, the table whole"
	wait_until "$WAIT_MEMBERSHIP" "the three-member table over w1 w2 w3" \
		owners_settled 50 w1 w2 w3
	assert_owners 50 w1 w2 w3
	for w in w1 w2 w3; do
		assert_eq "$(seed_of "$w")" \
			"$(printf '%s\n' "$SEEDS0" | awk -v w="$w" '$1 == w { print $2 }')" \
			"$w's seed over the stop"
	done
}

case_etcd_compact() {
	CASE=etcd_compact

	stage 1 "a compaction to the store's head ends no watch that is up to date"
	# etcd cancels a watch for a compaction only when the watch asks for a
	# revision the compaction removed, so a compaction alone restarts no
	# watch of a worker (dnv-worker.md SW4, VW3).
	local rev
	rev=$(etcd_head_rev)
	etcdctl_at "$ETCD_ENDPOINTS" compact "$rev" >/dev/null
	assert_none_for 10 "a watch restarting after the compaction alone" \
		count_gt 0 wcount 'select(.msg | endswith("watch restarting"))'

	stage 2 "the member that serves the most watch streams restarts: the quiet watches end compacted"
	# A stream that breaks resumes each of its watches from the revision
	# after the last event it heard, which for a quiet shard's watch lies
	# under the compaction: those watches end compacted and log their
	# restart as such (SW4), the cluster conf watch too (RW21); the rescan's
	# diff is the unit tests' (dnv-worker.md, Integration test plan, Rules
	# exercised). The member is made a follower first, since a kill of the
	# leader can fence every worker, as a stop of the leader of 4 s or
	# more at this case's vote interval does (case etcd_leader runs at timers
	# of its own); a follower's restart is shorter than the dead threshold plus one
	# vote interval (VW8 (a)), so no worker fences.
	local busy
	busy=$(busiest_member)
	move_leader_off "$busy"
	local base
	base=$(fences true)
	want_count "$base" "the fences before the restart"
	sig_dir "$(etcd_dir "$busy")" KILL
	wait_gone "$(etcd_dir "$busy")" "$WAIT_SHORT"
	start_etcd_member "$busy"
	wait_until "$WAIT_SHORT" "member $busy to answer" \
		etcdctl_at "$(etcd_endpoint "$busy")" endpoint health
	wait_until 20 "a rev watch's compacted restart" \
		count_ge 1 wcount 'select(.msg == "rev watch restarting" and .compacted == true)'
	wait_until 20 "a cluster conf watch's compacted restart" \
		count_ge 1 wcount 'select(.msg == "cluster conf watch restarting" and .compacted == true)'
	assert_none_for "$VOTE_GRACE" "a worker fenced over the member's restart" \
		fences_gt "$base" true
	assert_owners 50 w1 w2 w3
}

# nospace_fill overwrites one key outside the dnv prefix with a large value
# until etcd refuses the put for its quota, as the history of a store that no
# compaction trims grows, and prints the count of puts that landed, then the
# count of lines of the last put's error that name the quota.
nospace_fill() {
	sshw "head -c 750000 /dev/urandom | base64 -w0 > $WORK/fill.val &&" \
		"n=0; while [ \$n -lt 400 ]; do" \
		"$WORK/bin/etcdctl --endpoints $ETCD_ENDPOINTS put $NOSPACE_KEY" \
		"< $WORK/fill.val >/dev/null 2>$WORK/fill.err || break;" \
		"n=\$((n + 1)); done; echo \$n;" \
		"grep -c 'database space exceeded' $WORK/fill.err || true"
}

# alarm_nospace reports whether a member's NOSPACE alarm stands; a read that
# fails dies, since a negative rests on it (dnv-worker.md, Integration test
# plan, What a pass means).
alarm_nospace() {
	local out
	out=$(etcdctl_at "$ETCD_ENDPOINTS" alarm list) ||
		die "the etcd alarm list could not be read: a failed read is no empty list"
	case "$out" in
	*alarm:NOSPACE*) return 0 ;;
	esac
	return 1
}

# every_worker_fenced_twice: each of w1..w3 has logged two fences or more.
every_worker_fenced_twice() {
	local w
	for w in w1 w2 w3; do
		count_ge 2 count_recs "$(wpath "$w")" \
			'select(.msg == "worker fenced")' || return 1
	done
}

case_etcd_nospace() {
	CASE=etcd_nospace

	stage 1 "the store at its quota: etcd refuses every put and serves reads and deletes, and every worker fences again and again"
	local out filled refused
	etcdctl_at "$ETCD_ENDPOINTS" put "$NOSPACE_SCRATCH" kept >/dev/null
	read_seeds
	out=$(nospace_fill)
	filled=$(printf '%s\n' "$out" | sed -n 1p)
	refused=$(printf '%s\n' "$out" | sed -n 2p)
	log "  $filled puts of a 1 MB value landed before the quota"
	assert_ge "$refused" 1 "lines of the filler's last put that name the quota"
	alarm_nospace || die "no member raised the NOSPACE alarm"
	out=$(etcdctl_at "$ETCD_ENDPOINTS" get "$NOSPACE_SCRATCH" --print-value-only) ||
		die "a get under the NOSPACE alarm failed"
	assert_eq "$out" kept "the scratch key read under the alarm"
	out=$(etcdctl_at "$ETCD_ENDPOINTS" del "$NOSPACE_SCRATCH") ||
		die "a delete under the NOSPACE alarm failed"
	assert_eq "$out" 1 "the keys a delete under the alarm removed"
	wait_until "$((3 * VOTE_INTERVAL + VOTE_GRACE))" "every worker fenced under the alarm" \
		every_worker_fenced_since
	wait_until "$((2 * 3 * VOTE_INTERVAL + VOTE_GRACE))" \
		"every worker fenced again under the alarm" every_worker_fenced_twice
	assert_eq "$(fences '.reason != "heartbeat_stalled"')" 0 \
		"fences under the alarm for any reason but a stalled heartbeat"
	count_ge 1 wcount 'select(.msg == "etcd put")
		| select((.error // "") | contains("database space exceeded"))' ||
		die "no worker's etcd put record names the quota"

	stage 2 "compact, defragment, disarm: every worker back with no other step"
	# The operations doc's recovery of a store at its quota (operations.md,
	# etcd refuses writes: its store is full): a compaction to the store's
	# head that returns once the member that answers has removed the old
	# values, then a defragmentation of every member, the two under a long
	# command timeout, then the alarm's disarm. The workers need no step.
	local rev
	rev=$(etcd_head_rev)
	sshw "$WORK/bin/etcdctl --endpoints $ETCD_ENDPOINTS --command-timeout=60s" \
		"compact --physical $rev" >/dev/null
	sshw "$WORK/bin/etcdctl --endpoints $ETCD_ENDPOINTS --command-timeout=60s" \
		"defrag --cluster" >/dev/null
	etcdctl_at "$ETCD_ENDPOINTS" alarm disarm >/dev/null
	! alarm_nospace || die "the NOSPACE alarm stands after the disarm"
	wait_until "$WAIT_MEMBERSHIP" "the three-member table over w1 w2 w3 again" \
		owners_settled 50 w1 w2 w3
	assert_owners 50 w1 w2 w3
	local base
	base=$(fences true)
	want_count "$base" "the fences after the recovery"
	assert_none_for $((3 * VOTE_INTERVAL)) "a worker fenced after the recovery" \
		fences_gt "$base" true
	etcdctl_at "$ETCD_ENDPOINTS" del "$NOSPACE_KEY" >/dev/null
}

# ---------------------------------------------------------------------------
# Entry point
# ---------------------------------------------------------------------------

usage() {
	cat >&2 <<EOF
usage: bash integtest/worker_test.sh [--etcd-members 1|3] [--only <case>]
       [--bind-addr <ip>] [--cleanup-only] <user@host>

<user@host> is the ssh destination; --bind-addr is the address the fakes
listen on and the records name, by default the host part of <user@host>.

cases: ${CASES[*]}
with --etcd-members 3: ${ETCD_CASES[*]}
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
		--etcd-members)
			ETCD_MEMBERS=${2-}
			shift 2 || usage
			;;
		--etcd-members=*)
			ETCD_MEMBERS=${1#*=}
			shift
			;;
		--bind-addr)
			BIND_ADDR=${2-}
			shift 2 || usage
			[ -n "$BIND_ADDR" ] || usage
			;;
		--bind-addr=*)
			BIND_ADDR=${1#*=}
			shift
			[ -n "$BIND_ADDR" ] || usage
			;;
		-h | --help) usage ;;
		-*) usage ;;
		*)
			positional+=("$1")
			shift
			;;
		esac
	done
	[ "${#positional[@]}" -eq 1 ] || usage
	TARGET=${positional[0]}
	IP=${BIND_ADDR:-${TARGET##*@}}
	[ -n "$IP" ] || usage
	# The address goes into every fake's listen address and into the
	# records' addr_port, ip:port: an address holds no colon and no blank.
	case "$IP" in
	*[:[:space:]]*) usage ;;
	esac
	case "$ETCD_MEMBERS" in
	1) ;;
	3)
		CASES=("${ETCD_CASES[@]}")
		ETCD_ENDPOINTS="127.0.0.1:$ETCD_CLIENT_PORT,127.0.0.1:$ETCD2_CLIENT_PORT"
		ETCD_ENDPOINTS+=",127.0.0.1:$ETCD3_CLIENT_PORT"
		ALL_PORTS+=("$ETCD2_CLIENT_PORT" "$ETCD2_PEER_PORT" "$ETCD3_CLIENT_PORT"
			"$ETCD3_PEER_PORT")
		;;
	*) usage ;;
	esac
	if [ -n "$ONLY" ]; then
		local known=0 name
		for name in "${CASES[@]}"; do
			[ "$name" = "$ONLY" ] && known=1
		done
		[ "$known" -eq 1 ] || usage
	fi
}

main() {
	parse_args "$@"
	OWN_FILE=$(mktemp)
	OWN_BEFORE_FILE=$(mktemp)
	OWN_JOIN_FILE=$(mktemp)
	trap on_exit EXIT
	# A SIGTERM, SIGINT or SIGHUP that stops the run before its exit handler
	# makes it exit non-zero and never with a PASS: each trap exits with the
	# shell's code for its signal, which on_exit reads as the failure it is
	# (e2e_integtest.md, E2E6). The HUP trap ignores every later SIGHUP
	# first, as a terminal that closes sends a second right after the first.
	trap 'exit 143' TERM
	trap 'exit 130' INT
	trap 'trap "" HUP; exit 129' HUP
	log "driver: $(hostname), server: $TARGET (bind address $IP)"

	if [ "$CLEANUP_ONLY" -eq 1 ]; then
		STAGE="cleanup-only"
		log ""
		log "=== cleanup only"
		sshw "true" || die "passwordless ssh to $TARGET failed"
		cleanup
		return 0
	fi

	preflight_driver
	STAGE="start cleanup"
	log ""
	log "=== start-of-run cleanup (unconditional)"
	cleanup
	preflight_server
	setup

	local name
	for name in "${CASES[@]}"; do
		if [ -n "$ONLY" ] && [ "$ONLY" != "$name" ]; then continue; fi
		set_vote_timers "$name"
		fleet_restart "$name"
		"case_$name"
		panic_scan
	done
}

main "$@"
