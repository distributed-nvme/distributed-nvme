#!/usr/bin/env bash
#
# gateway_test.sh — the `dnv-gateway` integration test (gateway.md,
# Integration test plan).
# One server, a real single-node etcd, THREE real dnv-gateway instances and the
# fake dn/cn agents of dnv-worker.md
# (Integration test plan, The fake agent, `fakeagent`), driven from this
# machine over ssh by integtest/gatewayctl (the gRPC driver) with etcd ground
# truth read back through integtest/workerctl (read-only, plus the
# worker-role writes — the dn role's format mark set-formatted, the flips
# set-created/set-provisioned, a migration's state set-migr-state, a leg's
# health epoch set-epoch, the repair stage moves set-repair-stage and the
# drains drain-sp/drain-clone — and the one lost record the status read is
# shown, a pool's revision key deleted by del-rev, of gateway.md, Integration
# test plan, The etcd verification, `workerctl`).
#
#   bash integtest/gateway_test.sh [--only <case>] [--bind-addr <ip>]
#       [--cleanup-only] user@host
#
# user@host is the ssh destination. Every process the suite starts on the
# server listens on the address --bind-addr gives, and every node the suite
# creates is registered at it: by default the server's loopback, 127.0.0.1,
# since the drivers run on the server too, so the destination's host part,
# an ssh alias that need not resolve on the server itself, names nothing
# the suite dials.
#
# Cases (Integration test plan, Cases), in order, each against a WIPED store:
# smoke, parallel, contention, faults, restart. Cleanup runs
# unconditionally at the start and, on success only, at the end: a failing run
# leaves etcd's data, every log and every behavior file in place and dumps the
# diagnostics (Integration test plan, Cleanup).
#
# NO SUDO anywhere: nothing in this suite needs root. Everything the script
# creates on the server lives under $WORK, and cleanup removes exactly that,
# but for panic_plant's scratch folder in /var/tmp, which the preflight makes
# for the crash scan's sample log and removes before it returns or dies on
# the sample, and which the cleanup also removes by its name, as an ssh that
# fails around the folder's making or removal can leave it
# (/var/tmp/dnv-panic-plant-gateway.*).
#
# What it proves (Integration test plan, What the suite proves): (a) every one
# of the RPCs of service Gateway maintains exactly the etcd schema
# (architecture.md, etcd data model), verified against ground truth that never
# goes through the code under test; (b) parallel gRPCs across instances are
# correct — disjoint
# work all succeeds, contended work has exactly one winner and no partial
# writes; (c) refusals of every class write nothing, provably, via before/after
# store-revision brackets; (d) instances are stateless — one can be killed
# mid-load and restarted with no cleanup and no corruption. Correctness only:
# nothing here asserts latency or throughput.
#
# Log reading: every gateway/agent log is one JSON object per line, and a log
# being appended to while we `cat` it can end in a torn line, so every read
# goes through `jq -R 'fromjson? // empty'` (recs below) — a partial last
# line is dropped, never fails an assertion.
#
# Signals: the three gateways share one command line apart from their port, so
# every process remote_start launches (etcd, the gateways, the fake agents)
# has its pid recorded from `$!` into $WORK/<dir>/pid, and every signal goes
# by pid. The restart case's killer.sh is the one background process without
# one: it exits by itself within seconds. The `pkill -f` forms appear in
# cleanup() only, each matching only a program under $WORK.

set -euo pipefail

# ---------------------------------------------------------------------------
# Constants
# ---------------------------------------------------------------------------

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
BIN_DIR="$REPO_ROOT/integtest/bin"
GATEWAY_BIN="$REPO_ROOT/bin/dnv-gateway"
GATEWAYCTL_BIN="$BIN_DIR/gatewayctl"
WORKERCTL_BIN="$BIN_DIR/workerctl"
FAKEAGENT_BIN="$BIN_DIR/fakeagent"

# The pinned etcd release, its place in integtest/bin/cache (ETCD_DIST under
# ETCD_CACHE_DIR) and its download-and-verify path come from one file, which
# every suite that starts an etcd shares with `make fetch-etcd`:
# fetch_etcd (integtest/fetch_etcd.sh).
. "$REPO_ROOT/integtest/fetch_etcd.sh"
# common.EtcdMaxTxnOps — a DEPLOYMENT requirement, not a tuning knob
# (Integration test plan, Topology).
# The value is NOT typed here: read_constants() fills it at preflight from
# `workerctl constants`, which prints the Go constants as JSON, so this suite
# launches etcd with whatever common/constants.go says.
#
# Several transactions in dnv are above etcd's default cap of 128 with a size
# that named constants bound. The one that SIZES the requirement is
# CreateStoragePool at its widest shape — MaxSliceCntPerSp slices,
# MaxLegCntPerGrp legs per group and MaxCntlrCntPerSp cntlrs
# (architecture.md, Storage pools); the sp drain's D2 batch
# (dnv-worker.md SPD13) and a
# created-flip transaction of MaxFlipCreatedPerTxn tds (dnv-worker.md RW19)
# are two more. Their compare counts, and the factors that multiply into them,
# are asserted from the named constants in gateway/txnbudget_test.go, not
# restated here. This suite's own creates and drains stay far under the
# ceiling: it creates SP_SLICE_CNT-slice pools, and `wctl drain-sp` is
# asserted to take 3 + SP_SLICE_CNT steps (D1, the migration batch, one D2
# batch per slice and D3), so a whole slice's groups fit inside a single
# batch, and its
# `wctl drain-clone` removes three chunk keys where CLD11 allows
# MaxDelBmPerTxn and fits etcd's default anyway. So do its created flips:
# `wctl set-created` flips one td per call.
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

WORK=/var/tmp/dnv-gateway-integtest

# Ports (Integration test plan, Topology): a fresh block, outside every range
# another suite or production uses (the port inventory beside ETCD_CLIENT_PORT
# (e2e_test.sh)).
ETCD_CLIENT_PORT=15379
ETCD_PEER_PORT=15380
GW_PORT_BASE=29810  # gw0..gw2 -> 29810..29812
DN_PORT_BASE=29820  # dn0..dn3 -> 29820..29823
CN_PORT_BASE=29830  # cn0..cn2 -> 29830..29832
ALL_PORTS=(15379 15380 29810 29811 29812 29820 29821 29822 29823 29830 29831 29832)

# common.DnvPrefix — the first field of every dnv etcd key (architecture.md,
# Key grammar).
DNV_PREFIX=dnv

# common.MaxLegCntPerGrp — the most legs a group takes, which the faults
# case's validation battery passes by one. read_constants() fills it from
# `workerctl constants`.
MAX_LEG_CNT=

# common.MaxSliceCntPerSp — CreateClone's `src_slice_cnt` ceiling (gateway.md,
# Clones; validateCloneGeometry), and stage 13 creates a clone AT it. Like
# ETCD_MAX_TXN_OPS it is NOT typed here: read_constants() fills it at preflight
# from `workerctl constants`. A typed copy would drift silently one way: a
# ceiling RAISED above it would leave stage 13 green and testing an interior
# geometry instead of the boundary it is named for.
MAX_SLICE_CNT=

# common.MaxNvmeTcpCmdBytes — the widest stripe row, a stripe unit times its
# slice count, which a pool's stripe and a clone's source stripe are held to
# (architecture.md, Common validation; validateCloneGeometry). Stage 13's
# clone at MAX_SLICE_CNT source slices takes the widest source stripe unit
# whose row stays within it, CLONE_SRC_STRIPE, and a clone of twice that unit
# at that slice count is refused first. read_constants() fills both at
# preflight.
MAX_NVME_TCP_CMD_BYTES=
CLONE_SRC_STRIPE=

# common.DefaultHealthCheckInterval — what every health_check_conf member of a
# cluster created without one is stored as (GW11), and case S stage 1 pins the
# stored conf to it. It is NOT typed here either: read_constants() fills it
# at preflight from `workerctl constants`, so the pin states the rule — the
# stored interval is the default — and not a copy of the number.
DEFAULT_HEALTH_INTERVAL=

# The defaults of a pool's bdev_conf a cluster created without one is stored
# with (architecture.md, Common validation): the store's cluster size, its
# metadata ratio and data group bound, the mirror's region, the legs of each
# group, the stripe unit and the four lease timers, each common's Default*
# constant. Case S pins the stored cluster and pool confs to them, and every
# pool of the suite takes them, so the slice geometry below is read for them.
# read_constants() fills each from `workerctl constants`.
DEFAULT_CLUSTER=
DEFAULT_REGION=
DEFAULT_MD_RATIO=
DEFAULT_MAX_DATA_GROUPS=
DEFAULT_LEGS=
DEFAULT_STRIPE=
DEFAULT_LEASE_MS=
DEFAULT_DEADLINE_MS=
DEFAULT_MARGIN_MS=
DEFAULT_HOLD_MS=

# The geometry of a slice of the suite's pools (model.SliceGeometryOf),
# read by read_constants() from `workerctl geometry` for a
# first data group of SP_INIT_EXT extents at EXTENT_SIZE and the default
# bdev_conf: the metadata group's extents MD_EXT_CNT and its mirror's data
# size MD_SIZE, a data group's mirror's data size DATA_SIZE, and the size
# the slice's store is created to grow to, MAX_GROWABLE_SIZE. A pool's
# footprint, SP_FOOTPRINT, is the extents of one copy of its groups, which
# each cntlr's controller node reserves; a pool charges the disk nodes
# SP_EXT_COST, its footprint once per leg (architecture.md, Per-operation
# allocation). None of them is typed here: model computes them.
MD_EXT_CNT=
MD_SIZE=
DATA_SIZE=
MAX_GROWABLE_SIZE=
SP_FOOTPRINT=
SP_EXT_COST=

# common.MdPageSize — a store's metadata page, the unit of the store's
# metadata fields the space read turns into bytes (case S stage 16). It is
# NOT typed here either: read_constants() fills it from `workerctl
# constants`.
MD_PAGE_SIZE=

# The id step's stride (architecture.md, Clusters): ID_STEP_STRIDE is
# common.IdStepStride, how far AdvanceClusterIds moves each next_id. The
# smoke case's id-step stage checks every counter the step moves against
# it, and its teardown's "never rewinds" checks count it in, so it is NOT
# typed here either: read_constants() fills it from `workerctl constants`.
ID_STEP_STRIDE=

# The extents of every CN: the fake cn agents run --size 0, so GetCnSize
# replies 0 and the gateway gives each the budget of a CN that states none,
# common.DefaultCnCap (architecture.md, Size → extents), at EXTENT_SIZE. It
# is NOT typed here: read_constants() fills it from `workerctl constants`.
CN_EXTENTS=

# Identity plan.
CLUSTER=itgw
GW_DIRS=(gw0 gw1 gw2)
DN_DIRS=(dn0 dn1 dn2 dn3)
CN_DIRS=(cn0 cn1 cn2)
NQN_PREFIX=nqn.2025-01.io.dnv

# Test-time constants. EXTENT_SIZE is the extent a cluster created without
# a dn_bin_conf is stored with, the default that case S stage 1 pins; every
# case's cluster takes it. A fake DN of DN_SIZE bytes holds DN_SIZE /
# EXTENT_SIZE whole extents, its first one its store's metadata and the
# others DN_EXTENTS extents a side may take (architecture.md, Size →
# extents).
EXTENT_SIZE=1073741824
DN_SIZE=68719476736 # 64 GiB
DN_EXTENTS=$((DN_SIZE / EXTENT_SIZE - 1))
SP_CNTLR_CNT=2
SP_SLICE_CNT=1
SP_INIT_EXT=2
TD_SIZE=67108864
PAR_CLIENTS=10
RACE_N=8
WAIT_SHORT=5
RETRY_BUDGET=20

CASES=(smoke parallel contention faults restart)

# ---------------------------------------------------------------------------
# Mutable state
# ---------------------------------------------------------------------------

TARGET=""    # the ssh destination, user@host
IP=""        # what every process listens on and every node is registered at
BIND_ADDR="" # --bind-addr
JQ=jq
ONLY=""
CLEANUP_ONLY=0
CASE=setup
CID=""
TRACE=it-setup
STAGE="(startup)"
SETUP_DONE=0
QUIET=0
# GATEWAY is the instance the plain `gw` wrapper talks to, gw0, set once the
# arguments name the address; cases that need a specific instance use gw_at.
GATEWAY=""
# SP_REV caches the current SpRev of the SP the case is working on, the token
# the script refreshes after every pool mutation that moves its revision, but
# where no checked token is sent next (Integration test plan, What a pass
# means). Every sp_rev-consuming stage
# runs in the PARENT shell, never in a subshell, or the refreshed token is
# lost with the subshell that fetched it.
SP_REV=0

declare -A PID=()     # dir -> pid recorded from $! at launch
declare -A RUNNING=() # dir -> 1 while we believe the process is alive

SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=accept-new
	-o ConnectTimeout=15 -o ServerAliveInterval=15)

# ---------------------------------------------------------------------------
# Logging, assertions, failure handling (verbatim from worker_test.sh)
# ---------------------------------------------------------------------------

log() { echo "$*" >&2; }

# stage names the step for the failure report and mints the stage's trace id
# `it-<case>-<step>` (Integration test plan, Topology), which every gatewayctl
# and workerctl call of the step then stamps on its records — the thread that
# ties a script stage to the gateway's, the agents' and etcd's log lines.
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
assert_ge() { [ "$1" -ge "$2" ] || die "$3: got $1, want >= $2"; }

assert_between() {
	{ [ "$1" -ge "$2" ] && [ "$1" -le "$3" ]; } ||
		die "$4: got $1, want $2..$3"
}

jq_of() { printf '%s' "$1" | "$JQ" -r "$2"; }

# assert_field reads one field out of a driver reply. protojson renders 64-bit
# fields as JSON STRINGS and 32-bit ones as numbers, so every numeric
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
	exit "$rc"
}

# ---------------------------------------------------------------------------
# Remote execution (Integration test plan, The driver, `gatewayctl`, and
# The etcd verification, `workerctl`)
# ---------------------------------------------------------------------------

# sshw echoes the command and runs it on the server as the plain user. QUIET is
# raised while wait_until polls, so a poll does not bury the transcript.
sshw() {
	local cmd="$*"
	[ "$QUIET" -eq 1 ] || log "[server] $cmd"
	ssh "${SSH_OPTS[@]}" "$TARGET" "$cmd"
}

sshw_ok() { sshw "$@" || true; }

# gw is the driver wrapper: every call carries the gateway endpoint, the
# cluster and the stage's trace id. Each argument is quoted for the REMOTE
# shell with printf %q before the command string is built — without that an
# argument containing a space (an etcd key is space-joined; architecture.md,
# Key grammar) is re-split by the remote shell.
gw() { gw_at "$GATEWAY" "$@"; }

# gw_at is gw against one named instance: case A round-robins waves over the
# three gateways and case D drives a specific survivor.
gw_at() { # <host:port> <args…>
	local endpoint=$1
	shift
	local quoted
	quoted=$(printf '%q ' "$@")
	sshw "$WORK/bin/gatewayctl --gateway $endpoint --cluster $CLUSTER" \
		"--trace-id $TRACE $quoted"
}

# gwx asserts a REFUSAL: the call must come back with exactly that gRPC code.
# gatewayctl exits 0 on the expected code and 1 on any other outcome, so `set
# -e` catches a wrong success and a wrong failure alike.
gwx() { # <UPPER_SNAKE code> <args…>
	local code=$1
	shift
	gw --expect "$code" "$@"
}

# wctl is the ground-truth reader
# (Integration test plan, The etcd verification, `workerctl`): the raw decoded
# etcd state, read back by a binary that is NOT the code under test. Its only
# writes in this suite are the worker-role stand-ins named there —
# set-formatted, set-created, set-provisioned, set-migr-state, set-epoch of
# a leg, set-repair-stage, drain-sp and drain-clone — and del-rev, the lost
# record the faults case's status read lists; the format mark lets a
# disk node take sides (format_dn), a migration's state lets `finish-migr`
# and the second `cancel-migr` past their state refusals
# (play_migr_state), a leg's health epoch lets `create-repair` past its
# refusal of a healthy leg and moves no revision, the stage moves let
# `finish-repair` and `cancel-repair` past their stage refusals and bump
# SpRev, and the drains finish the teardowns the latching `delete-sp` and
# `delete-clone` start. Every sp drain
# step but the last, which deletes the SpRev key, bumps SpRev, and so does a
# clone drain's final step, its batches bumping nothing (dnv-worker.md, CLD8,
# CLD12); a case that holds a token must `refresh_rev` after a drain, exactly
# as after a mutator.
wctl() {
	local quoted
	quoted=$(printf '%q ' "$@")
	sshw "$WORK/bin/workerctl --endpoints $IP:$ETCD_CLIENT_PORT" \
		"--cluster $CLUSTER --trace-id $TRACE $quoted"
}

# etcdctl_raw runs the server's etcdctl; the wipe and the store-revision probe
# are its only users.
etcdctl_raw() {
	sshw "$WORK/bin/etcdctl --endpoints $IP:$ETCD_CLIENT_PORT $*"
}

# rlog is the log reader of the failure diagnostics (Integration test plan,
# Cleanup): `ssh … cat <path>`, so every assertion is
# parsed by the driver's jq and the server needs no jq of its own. A missing
# file yields empty output rather than a failure, because `set -o pipefail`
# would otherwise turn "the log does not exist yet" into a script abort inside
# a polling predicate. A read that fails for any reason OTHER than "the file
# does not exist yet" must NOT read as an empty log, or every count-based
# negative assertion would pass on a broken ssh — so probe first and let a real
# failure propagate.
rlog() {
	ssh "${SSH_OPTS[@]}" "$TARGET" \
		"if [ -e $(printf '%q' "$1") ]; then cat -- $(printf '%q' "$1"); fi"
}

gpath() { printf '%s/%s/gateway.log' "$WORK" "$1"; }
apath() { printf '%s/%s/agent.log' "$WORK" "$1"; }

recs() { # <path> <filter> [jq args…]
	local path=$1 filter=$2
	shift 2
	rlog "$path" | "$JQ" -cR "$@" "fromjson? // empty | $filter"
}

count_recs() { recs "$@" | wc -l | tr -d ' \n'; }

# ---------------------------------------------------------------------------
# The crash scan (gateway.md, Integration test plan, What a pass means)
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
# under a stage of its own, and the per-case reset calls it with in-reset,
# under the reset's stage, from truncate_logs right before it truncates the
# logs, so that a crash in the reset's stop of a program, or before the first
# case, is read too.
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
	d=$(sshw "mktemp -d /var/tmp/dnv-panic-plant-gateway.XXXXXX") ||
		die "making the crash scan's scratch directory on $TARGET failed"
	case "$d" in
	/var/tmp/dnv-panic-plant-gateway.?*) ;;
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
# Polling (Integration test plan, What a pass means: only for process
# readiness — the gateway is synchronous, so no stage ever sleeps waiting for
# etcd content)
# ---------------------------------------------------------------------------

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

# ---------------------------------------------------------------------------
# Identity helpers
# ---------------------------------------------------------------------------

dn_dir() { printf 'dn%d' "$1"; }   # 0-based
cn_dir() { printf 'cn%d' "$1"; }   # 0-based
gw_dir() { printf 'gw%d' "$1"; }   # 0-based
dn_addr() { printf '%s:%d' "$IP" $((DN_PORT_BASE + $1)); }
cn_addr() { printf '%s:%d' "$IP" $((CN_PORT_BASE + $1)); }
gw_addr() { printf '%s:%d' "$IP" $((GW_PORT_BASE + $1)); }
cn_port() { printf '%d' $((CN_PORT_BASE + $1)); }
# Fake transport service ids: tcp/ipv4/127.0.0.1/44<n>.
dn_svcid() { printf '442%d' "$1"; }
cn_svcid() { printf '443%d' "$1"; }
dn_loc() { printf 'rack%d' "$1"; }
# CN locations are distinct too: the CN scan location-dedupes
# (architecture.md, Finding CN candidates), so three CNs sharing a location
# would make a two-cntlr SP unallocatable. CN i shares rack<i> with DN i, so
# a pool's first primary always shares its location with one DN, which is
# what lets smoke stage 6 see the DN scans' first preference
# (architecture.md, Per-operation allocation).
cn_loc() { printf 'rack%d' "$1"; }

# ---------------------------------------------------------------------------
# Ground-truth readers
# (Integration test plan, The etcd verification, `workerctl`)
# ---------------------------------------------------------------------------

# store_rev is the etcd store revision — the exact "was anything written?"
# probe the refusal brackets need (Integration test plan, What a pass means).
# etcd advances it only for a transaction that actually mutates the store, so
# an RPC that refuses (or an idempotent Update* that writes nothing, GW6)
# leaves it untouched. A read that fails or holds no revision DIES: two such
# reads would compare equal.
store_rev() {
	local saved=$QUIET out rev
	QUIET=1
	out=$(etcdctl_raw "endpoint status -w json") ||
		die "store_rev: \`etcdctl endpoint status\` failed; no revision to compare"
	QUIET=$saved
	rev=$(jq_of "$out" '.[0].Status.header.revision')
	case $rev in '' | *[!0-9]*) die "store_rev: no revision in '$out'" ;; esac
	printf '%s' "$rev"
}

# assert_no_write brackets a refusal: it captures the store revision, runs the
# command, and requires the revision to be unchanged. This is what makes
# "refusals write nothing" provable rather than asserted
# (Integration test plan, What a pass means).
assert_no_write() { # <label> <cmd…>
	local label=$1 before after
	shift
	before=$(store_rev)
	"$@"
	after=$(store_rev)
	assert_eq "$after" "$before" "$label: store revision must not move"
}

# key_count counts the keys under a prefix — the non-SP-scoped form of the
# refusal bracket, and the "nothing left" audit of case S stage 19. A bare
# kind of architecture.md, Key table, is scoped to $CLUSTER by workerctl (all
# but cluster_conf, worker and the three *_rev kinds, which are never scoped),
# so a scoped read FAILS once the cluster is gone (`cluster "itgw" does not
# exist`); "dnv" scans the WHOLE store and is the form to use then. A failed
# read DIES: `grep -c .` counts a read that did not answer as 0 keys, which
# passes every "keys gone" audit.
key_count() { # <prefix>
	local saved=$QUIET out
	QUIET=1
	out=$(wctl list-keys --prefix "$1") ||
		die "key_count: \`workerctl list-keys --prefix $1\` failed;" \
			"a read that did not answer is not zero keys"
	QUIET=$saved
	printf '%s' "$out" | grep -c . || true
}

sp_json() { wctl get-sp --sp "$1"; }
dn_json() { wctl get-dn --addr "$1"; }
cn_json() { wctl get-cn --addr "$1"; }

sp_shard() { jq_of "$(sp_json "$1")" '.sp_conf.shard_code'; }
sp_id_of() { jq_of "$(sp_json "$1")" '.sp_conf.sp_id'; }
dn_free() { jq_of "$(dn_json "$1")" '.free_ext_cnt'; }
cn_free() { jq_of "$(cn_json "$1")" '.free_ext_cnt'; }
dn_id_of() { jq_of "$(dn_json "$1")" '.dn_id'; }
cn_id_of() { jq_of "$(cn_json "$1")" '.cn_id'; }

# is_num dies unless its value is a decimal number: a reader that did not
# answer prints nothing, and a failed gateway call's reply reads as null.
is_num() { # <value> <what>
	case "$1" in
	'' | *[!0-9]*) die "$2 is '$1', not a number" ;;
	esac
}

# rev_key_of prints one revision key's revision straight out of etcd, through
# `workerctl get-rev` (Integration test plan, The etcd verification,
# `workerctl`), addressed by the id and the shard code of the conf <json>
# holds at <id field> and <shard field>. It is the evidence every revision
# count of the suite is checked against, but for the contention case's first
# DnRev of the disk node its creates race for, which the gateway's reply alone
# checks: the token the gateway hands back is
# part of what is under test, so it cannot also be the evidence that a
# revision moved exactly once; refresh_rev checks the cached token against it,
# so a count against the token rests on it too, and the gateway's reply is the
# second check. A failed read, and a value that is no number,
# DIE; a caller assigns its answer first wherever a number it computes from
# it, or a token it passes, would otherwise hide the failure.
rev_key_of() { # <dn|cn|sp> <conf json> <id field> <shard field>
	local id shard out rev
	id=$(jq_of "$2" "$3")
	shard=$(jq_of "$2" "$4")
	is_num "$id" "rev_key_of: $1 $3"
	is_num "$shard" "rev_key_of: $1 $4"
	out=$(wctl get-rev "$1" --id "$id" --shard "$(printf '%02x' "$shard")") ||
		die "rev_key_of: \`workerctl get-rev $1 --id $id\` failed"
	rev=$(jq_of "$out" '.revision')
	is_num "$rev" "rev_key_of: the revision of $1 $id"
	printf '%s' "$rev"
}

# sp_rev_of, dn_rev_of and cn_rev_of read the revision key of one pool, disk
# node or controller node through rev_key_of.
sp_rev_of() { # <sp name>
	local conf
	conf=$(sp_json "$1") ||
		die "sp_rev_of: \`workerctl get-sp --sp $1\` failed"
	rev_key_of sp "$conf" '.sp_conf.sp_id' '.sp_conf.shard_code'
}
dn_rev_of() { # <addr_port>
	local conf
	conf=$(dn_json "$1") ||
		die "dn_rev_of: \`workerctl get-dn --addr $1\` failed"
	rev_key_of dn "$conf" '.dn_id' '.shard_code'
}
cn_rev_of() { # <addr_port>
	local conf
	conf=$(cn_json "$1") ||
		die "cn_rev_of: \`workerctl get-cn --addr $1\` failed"
	rev_key_of cn "$conf" '.cn_id' '.shard_code'
}

# gw_sp_rev reads an SP's revision through the GATEWAY's own read path,
# GetStoragePool, which is where the script refreshes its cached token from
# (Integration test plan, What a pass means), and where a stage checks the
# gateway's own reply; a reply that is no number DIES.
gw_sp_rev() { # <sp name>
	local rev
	rev=$(jq_of "$(gw get-sp --sp "$1")" '.sp_rev.revision')
	is_num "$rev" "gw_sp_rev: get-sp --sp $1's sp_rev"
	printf '%s' "$rev"
}

# refresh_rev updates the cached SP token from GetStoragePool, and checks it
# against the revision key in etcd, so that every count the suite makes
# against the token rests on etcd, the gateway's reply being the second
# check. It MUST run in the parent shell, and never while a write runs.
refresh_rev() {
	local stored
	SP_REV=$(gw_sp_rev "$1")
	stored=$(sp_rev_of "$1")
	assert_eq "$SP_REV" "$stored" \
		"$1: GetStoragePool's token against the stored SpRev"
}

# raw_key prints one etcd value as protojson, for the assertions that name a
# key literally (case S stage 1).
raw_key() { wctl get --key "$1"; }

cluster_key() { printf '%s cluster_conf %s' "$DNV_PREFIX" "$CLUSTER"; }

# ---------------------------------------------------------------------------
# Fake-agent behaviour and state, reused from dnv-worker.md
# (Integration test plan, The fake agent, `fakeagent`)
# ---------------------------------------------------------------------------

# set_behavior writes one fake's behavior.json from a here-doc on stdin. The
# fake re-reads the file whenever its mtime or size changes, so the write
# must be atomic: a half-written file would be parsed, rejected and IGNORED,
# silently keeping the previous behaviour.
set_behavior() { # <agent>   (JSON on stdin)
	local agent=$1
	[ "$QUIET" -eq 1 ] || log "[server] behavior -> $agent"
	ssh "${SSH_OPTS[@]}" "$TARGET" \
		"cat > $WORK/$agent/behavior.json.tmp &&
		 mv -f $WORK/$agent/behavior.json.tmp $WORK/$agent/behavior.json"
}

clear_behavior() { set_behavior "$1" <<<'{}'; }

reset_state() { # <agent>
	ssh "${SSH_OPTS[@]}" "$TARGET" \
		"printf '%s' '{\"objects\":{}}' > $WORK/$1/state.json.tmp &&
		 mv -f $WORK/$1/state.json.tmp $WORK/$1/state.json"
}

# set_state writes one fake's whole state.json from stdin.
#
# It exists because the gateway's agent reads — the inspects, the bitmap
# read, the space read, the proofs of DeleteClone, FinishRepair,
# FinishMigration and the node deletes, the forced start's loss guard, the
# wipe confirmation and the status read — read an *Info the
# fake derives from the LAST Syncup* request it accepted, and this suite runs
# no dnv-worker, so no Syncup* ever arrives. Hand-writing the state is the
# fake's documented operator-edit path (integtest/fakeagent: state.json is
# protojson so it stays human-editable), and it is what lets the suite
# present a cntlr or a side that already knows about a clone or a repair.
set_state() { # <agent>   (JSON on stdin)
	local agent=$1
	[ "$QUIET" -eq 1 ] || log "[server] state -> $agent"
	ssh "${SSH_OPTS[@]}" "$TARGET" \
		"cat > $WORK/$agent/state.json.tmp &&
		 mv -f $WORK/$agent/state.json.tmp $WORK/$agent/state.json"
}

# plant_clean_node plants one fake's stored request of the node at
# <revision>, with no pointer, as a syncup at that revision would leave it,
# and on a disk node the counts of an empty store of <total> extents.
# At the node's stored revision the fake answers a node delete's proof
# without force clean (architecture.md, Disk nodes, Controller nodes); below
# it, the fake is an agent behind the node. This suite runs no worker, so no
# syncup stores a request in a fake, and an unplanted fake holds no request,
# so it refuses the node as unknown at revision 0, as an agent that holds
# nothing does.
plant_clean_node() { # <dir> <dn|cn> <node id> <revision> [<total>]
	set_state "$1" <<EOF
{"objects":{"$2":{"revision":$4,"request":{"cluster_id":"$CID",
  "$2_id":"$3","revision":"$4"}}}}
EOF
	if [ "$2" = dn ]; then
		set_behavior "$1" <<EOF
{"objects":{"dn":{"disk_counts":{"total_ext_cnt":$5,"free_ext_cnt":$5}}}}
EOF
	else
		clear_behavior "$1"
	fi
}

# reset_cn_fakes gives every fake controller node an empty state and no
# lever again, as after the per-case reset.
reset_cn_fakes() {
	local d
	for d in "${CN_DIRS[@]}"; do
		clear_behavior "$d"
		reset_state "$d"
	done
}

reset_fakes() {
	local d
	for d in "${DN_DIRS[@]}" "${CN_DIRS[@]}"; do
		clear_behavior "$d"
		reset_state "$d"
	done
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

proc_gone() { ! sshw "kill -0 \$(cat $WORK/$1/pid) 2>/dev/null"; }

wait_gone() { # <dir> <secs>
	wait_until "$2" "$1 to exit" proc_gone "$1"
	unset "RUNNING[$1]"
}

start_fake() { # <kind dn|cn> <dir> <addr> [extra…]
	local kind=$1 dir=$2 addr=$3
	shift 3
	remote_start "$dir" agent.log \
		"$WORK/bin/fakeagent $kind --grpc-address $addr --dir $WORK/$dir" "$@"
}

# gw_ready is the readiness probe of one gateway instance: a `ping`,
# which is a ListClusters of count 1 and therefore proves the instance serves
# without needing any state to exist.
gw_ready() { # <index>
	local saved=$QUIET
	QUIET=1
	if gw_at "$(gw_addr "$1")" ping >/dev/null 2>&1; then
		QUIET=$saved
		return 0
	fi
	QUIET=$saved
	return 1
}

start_gw() { # <index>
	local dir
	dir=$(gw_dir "$1")
	remote_start "$dir" gateway.log \
		"$WORK/bin/dnv-gateway --grpc-network tcp" \
		"--grpc-address $(gw_addr "$1")" \
		"--etcd-endpoints $IP:$ETCD_CLIENT_PORT" \
		"--log-level debug"
}

stop_gw() { # <index>
	local dir
	dir=$(gw_dir "$1")
	[ "${RUNNING[$dir]-}" = 1 ] || return 0
	sig_dir "$dir" TERM
	wait_gone "$dir" "$WAIT_SHORT"
}

truncate_logs() {
	panic_scan in-reset
	sshw "for f in $WORK/gw?/gateway.log $WORK/dn?/agent.log $WORK/cn?/agent.log; do" \
		"[ -f \"\$f\" ] && : > \"\$f\"; done; true"
}

# wipe_etcd removes every dnv key while the gateways are stopped, so each case
# starts against a pristine store (the per-case reset; Integration test plan,
# Cases). It is the only non-workerctl write this suite performs.
wipe_etcd() {
	etcdctl_raw "del --prefix '$DNV_PREFIX '" >/dev/null
}

# case_reset is the per-case reset of Integration test plan, Cases: stop
# gw0..2 by their recorded pids, wipe the store, reset every fake, truncate the
# logs, start gw0..2 again and ping all three.
#
# The gateways are stateless (GW1), so this is only about isolating the
# CASES from each other — there is nothing in a gateway to reset.
case_reset() { # <case name>
	CASE=$1
	stage reset "per-case reset before case $1"
	local i
	for i in 0 1 2; do stop_gw "$i"; done
	wipe_etcd
	reset_fakes
	truncate_logs
	SP_REV=0
	CID=""
	for i in 0 1 2; do start_gw "$i"; done
	for i in 0 1 2; do
		wait_until "$WAIT_SHORT" "gw$i to answer a ping" gw_ready "$i"
	done
}

# ---------------------------------------------------------------------------
# Shared case helpers
# ---------------------------------------------------------------------------

# new_cluster creates the suite's cluster THROUGH THE GATEWAY, never through
# workerctl put-cluster (Integration test plan, Cases), and caches its
# cluster_id.
new_cluster() {
	local out
	out=$(gw create-cluster)
	CID=$(jq_of "$out" '.cluster_id')
	assert_ne "$CID" "0" "create-cluster cluster_id"
	log "  cluster $CLUSTER, cluster_id $CID"
}

# format_dn plays the dn role's format mark on one disk node (Integration
# test plan, The etcd verification, `workerctl`): the dn worker writes it
# once the node's agent reports its store, and a disk node takes no side and
# has no capacity key before it (architecture.md, Disk nodes). The write puts
# the node's capacity key and bumps its DnRev once.
format_dn() { # <addr_port>
	local id out
	id=$(dn_id_of "$1")
	is_num "$id" "format_dn: the dn_id of $1"
	out=$(wctl set-formatted --id "$id")
	assert_field "$out" '.flipped' "true" "$1: set-formatted wrote the mark"
}

# make_nodes creates the four DNs, each with its format mark, and the three
# CNs (Integration test plan, Topology) sequentially and asserts nothing
# beyond the reply; the cases that care assert the write set themselves.
make_nodes() {
	local i
	for i in 0 1 2 3; do
		gw create-dn --addr "$(dn_addr "$i")" --location "$(dn_loc "$i")" \
			--tr-svc-id "$(dn_svcid "$i")" >/dev/null
		format_dn "$(dn_addr "$i")"
	done
	for i in 0 1 2; do
		gw create-cn --addr "$(cn_addr "$i")" --location "$(cn_loc "$i")" \
			--tr-svc-id "$(cn_svcid "$i")" >/dev/null
	done
}

# make_sp creates one SP with the test-time shape and refreshes the cached
# token. The shape names no bdev_conf, so the pool takes the cluster's, the
# defaults read_constants() reads.
make_sp() { # <sp name>
	gw create-sp --sp "$1" --cntlr-cnt "$SP_CNTLR_CNT" \
		--slice-cnt "$SP_SLICE_CNT" --init-ext-cnt "$SP_INIT_EXT"
	refresh_rev "$1"
	assert_eq "$SP_REV" 1 "$1: SpRev after create-sp"
}

# sp_first_slice / sp_grp_id / sp_leg_id / sp_side_id / sp_side_addr
# pull one id, or a side's address, out of the SP's stored slices. They
# exist because every id below
# the SP is minted by the gateway, so the script can only learn them by reading
# them back.
sp_first_slice() { # <sp>
	jq_of "$(sp_json "$1")" '.sp_conf.slice_id_list[0]'
}

sp_grp_id() { # <sp> <meta|data> <index>
	jq_of "$(sp_json "$1")" \
		".slices | to_entries[0].value.${2}_grp_list[$3].grp_id"
}

sp_leg_id() { # <sp> <meta|data> <grp index> <leg index>
	jq_of "$(sp_json "$1")" \
		".slices | to_entries[0].value.${2}_grp_list[$3].leg_list[$4].leg_id"
}

sp_side_id() { # <sp> <meta|data> <grp index> <leg index>
	jq_of "$(sp_json "$1")" \
		".slices | to_entries[0].value.${2}_grp_list[$3].leg_list[$4].side_list[0].side_id"
}

sp_side_addr() { # <sp> <meta|data> <grp index> <leg index>
	jq_of "$(sp_json "$1")" \
		".slices | to_entries[0].value.${2}_grp_list[$3].leg_list[$4].side_list[0].addr_port"
}

# sp_primary_cntlr prints "<cntlr_id decimal> <addr_port>" of the SP's primary.
sp_primary_cntlr() { # <sp>
	local out
	out=$(gw get-sp --sp "$1")
	jq_of "$out" '
		[ .sp_conf.cntlr_id_list, .cntlr_list ]
		| transpose[]
		| select(.[1].primary)
		| "\(.[0]) \(.[1].addr_port)"'
}

# cntlr_host_nqn prints the host NQN of cntlr <cntlr_id> of pool <sp_id> at
# <term>, the host the disk nodes admit to the pool's legs once they have
# fenced the pool at that term (architecture.md, Failover; common's
# NameFmt.CntlrHostNqn, typed out here because the nodes admit it by name).
cntlr_host_nqn() { # <sp_id> <cntlr_id> <term>
	printf 'nqn.2024-01.io.dnv:6:%016x:%016x:%016x:%016x' \
		"$CID" "$1" "$2" "$3"
}

# cn_dir_of / dn_dir_of map an addr_port back to the fake's $WORK directory,
# which is what set_behavior / set_state / sig_dir address. The gateway picks
# which node a pool lands on, so a stage that seeds the fake behind a side or
# a cntlr can only learn the directory from the port (cn<i> listens on
# CN_PORT_BASE + i, dn<i> on DN_PORT_BASE + i).
cn_dir_of() { printf 'cn%d' $((${1##*:} - CN_PORT_BASE)); }
dn_dir_of() { printf 'dn%d' $((${1##*:} - DN_PORT_BASE)); }

# SENT_CLONES is a jq filter of a `workerctl get-sp` read: the clones the
# worker sends every cntlr of the pool (dnv-worker.md CLD5, RW16) — each one
# not latched, and a latched one, flagged `deleting`, while the pool holds its
# destination thin device or the read lacks a thin device td_name_list names.
SENT_CLONES='[.tds[] | .td_id] as $tdIds
	| (($tdIds | length) != (.sp_conf.td_name_list | length)) as $tdsShort
	| [.clones[] | select((.deleting | not) or $tdsShort
		or (.dst_td_id as $d | any($tdIds[]; . == $d)))]'

# plant_cntlrs writes the state of the fake behind every cntlr of <sp>: the
# request a worker sends the cntlr at <revision> (dnv-worker.md, Integration
# test plan, The fake agent, `fakeagent`), since no worker runs here — the
# pool's stored layout, volumes, subsystems, the clones the worker sends
# (SENT_CLONES), transfers, repairs and migrations, the cntlr's own record and
# the pool's term, the primary's primary_revision. Every request carries
# every side provisioned, and the primary's also every leg — each group's
# and each repair's and migration's new leg — confirmed at the term for the
# primary's
# host NQN, as the fence round leaves them (architecture.md, Failover), so
# that its fake reports the stack built: every leg attached, every mirror
# running at the term with each new leg filling, each slice's store up with
# its typed fields, the term served. A standby's request carries no
# confirmation, and its fake reports no leg and no mirror. <filter>, a jq
# filter, rewrites the primary's request last. Each controller node's state
# holds the one cntlr of the pool it carries, and nothing else.
plant_cntlrs() { # <sp> <revision> [<jq filter of the primary's request>]
	local sp=$1 rev=$2 filter=${3:-.} json reps spId term entry key addr
	local cntlrId cnId req
	local -a entries=()
	json=$(sp_json "$sp") ||
		die "plant_cntlrs: \`workerctl get-sp --sp $sp\` failed"
	reps=$(wctl list-repairs --sp "$sp") ||
		die "plant_cntlrs: \`workerctl list-repairs --sp $sp\` failed"
	spId=$(jq_of "$json" '.sp_conf.sp_id')
	term=$(jq_of "$json" \
		'[.cntlrs[] | select(.primary) | .primary_revision][0] // "0"')
	is_num "$term" "plant_cntlrs: the term of $sp"
	# An array, not a `while read` loop: every read below runs ssh, which
	# would eat the loop's input.
	mapfile -t entries < <(jq_of "$json" \
		'.cntlrs | to_entries[] | "\(.key) \(.value.addr_port) \(.value.primary)"')
	[ "${#entries[@]}" -gt 0 ] || die "plant_cntlrs: $sp lists no cntlr"
	for entry in "${entries[@]}"; do
		read -r key addr _ <<<"$entry"
		cntlrId=$((16#$key))
		cnId=$(cn_id_of "$addr")
		is_num "$cnId" "plant_cntlrs: the cn_id of $addr"
		req=$(printf '%s' "$json" | "$JQ" -c \
			--arg cid "$CID" --arg cn "$cnId" --arg key "$key" \
			--arg cntlr "$cntlrId" --arg rev "$rev" --arg term "$term" \
			--arg host "$(cntlr_host_nqn "$spId" "$cntlrId" "$term")" \
			--argjson reps "$(jq_of "$reps" '.repairs')" '
			def prov: .side_list |= map(.provisioned = true);
			def provgrp: map(.leg_list |= map(prov));
			.cntlrs[$key].primary as $primary
			| (.slices | map_values(.meta_grp_list |= provgrp
				| .data_grp_list |= provgrp)) as $slices
			| ($reps | map_values(.new_leg_list |= map(prov))) as $repairs
			| (.migrs | map_values(.new_leg |= prov)) as $migrs
			| {cluster_id: $cid, cn_id: $cn,
			   cntlr_pointer: {sp_id: .sp_conf.sp_id, cntlr_id: $cntlr},
			   revision: $rev, bdev_conf: .sp_conf.bdev_conf,
			   sp_level: .sp_conf.sp_level, cntlr: .cntlrs[$key],
			   id_to_slice: $slices, td_list: [.tds[]],
			   nqn_to_subsystem: .subsystems,
			   clone_list: ('"$SENT_CLONES"'),
			   xfer_list: [.xfers[]],
			   name_to_repair: $repairs, name_to_migration: $migrs,
			   term: $term,
			   leg_id_to_fence: (if $primary then
				[ ($slices[] | (.meta_grp_list[], .data_grp_list[])
				   | .leg_list[]),
				  ($repairs[] | .new_leg_list[]), ($migrs[] | .new_leg) ]
				| map({key: .leg_id,
				       value: {term: $term, host_nqn: $host}})
				| from_entries
			   else {} end)}
			| if $primary then '"$filter"' else . end') ||
			die "plant_cntlrs: building the request of cntlr $cntlrId failed"
		set_state "$(cn_dir_of "$addr")" <<EOF
{"objects":{
  "cn":{"revision":$rev,"request":{"cluster_id":"$CID","cn_id":"$cnId",
        "revision":"$rev","cntlr_pointer_list":[
          {"sp_id":"$spId","cntlr_id":"$cntlrId"}]}},
  "cntlr $spId:$cntlrId":{"revision":$rev,"request":$req}}}
EOF
	done
}

# play_migr_state plays the two worker writes that stand between a created
# migration and its finish, or the second step of its cancel (Integration
# test plan, The etcd verification, `workerctl`), in the worker's order: the
# provisioned flip of the new leg's side, which the sp worker writes once the
# dn agent reports the side ready, then the migration's state, WHOLE or
# ABORTED, which it writes from the primary's report of the group's mirror
# (architecture.md, Migrations). FinishMigration takes a WHOLE migration
# alone, and the second CancelMigration an ABORTED one, and no worker runs
# here to write either. Both writes go through the model op the worker calls
# and each bumps SpRev, so the token is refreshed after them.
play_migr_state() { # <sp> <migr name> <whole|aborted>
	local out want
	out=$(wctl set-provisioned --sp "$1" --migr "$2")
	assert_field "$out" '.flipped' "true" \
		"$2: set-provisioned flipped the new leg's side"
	out=$(wctl set-migr-state --sp "$1" --name "$2" --state "$3")
	want=MIGR_STATE_$(printf '%s' "$3" | tr '[:lower:]' '[:upper:]')
	assert_field "$out" '.state' "$want" "$2: set-migr-state"
	refresh_rev "$1"
	assert_field "$out" '.sp_rev' "$SP_REV" \
		"$2: set-migr-state reports the SpRev the refresh read back"
	assert_field "$(gw get-migr --sp "$1" --name "$2")" '.migr.state' \
		"$want" "$2: get-migr after the state move"
}

# verify_sp is the write-set verifier (gateway.md, Storage pools and GrowSlice)
# of a freshly created standard SP (the test-time shape). Case S step 6 asserts
# it in full, and cases A and D reuse it for every SP they create, which is
# what makes "either the complete write set or no key at all" (case D stage 3)
# a mechanical check.
verify_sp() { # <sp name>
	local sp=$1 out shard spId
	out=$(sp_json "$sp")
	assert_eq "$(jq_of "$out" '.missing | length')" "0" \
		"$sp: no listed key may be missing"
	spId=$(jq_of "$out" '.sp_conf.sp_id')
	assert_ne "$spId" "0" "$sp: sp_id"
	shard=$(jq_of "$out" '.sp_conf.shard_code')

	assert_eq "$(jq_of "$out" '.sp_conf.cntlr_id_list | length')" \
		"$SP_CNTLR_CNT" "$sp: cntlr count"
	assert_eq "$(jq_of "$out" '.sp_conf.slice_id_list | length')" \
		"$SP_SLICE_CNT" "$sp: slice count"
	assert_field "$out" '.sp_conf.deleting' "false" "$sp: deleting"
	assert_eq "$(jq_of "$out" '.sp_conf.td_name_list | length')" "0" \
		"$sp: td_name_list"

	# sp_id_to_name and sp_rev exist and agree with the SpConf.
	assert_field "$(wctl get --key \
		"$DNV_PREFIX sp_id_to_name $(printf '%016x' "$CID") $(printf '%016x' "$spId")")" \
		'.sp_name' "$sp" "$sp: sp_id_to_name"
	assert_field "$(wctl get-rev sp --id "$spId" --shard \
		"$(printf '%02x' "$shard")")" '.sp_name' "$sp" "$sp: sp_rev.sp_name"

	# Exactly one primary among the cntlrs, all slots distinct. The first
	# primary's term is the pool's first revision, the create's, and a
	# standby has none (architecture.md, Storage pools).
	assert_eq "$(jq_of "$out" '[.cntlrs[] | select(.primary)] | length')" "1" \
		"$sp: exactly one primary cntlr"
	assert_eq "$(jq_of "$out" '[.cntlrs[].cntlid_slot] | unique | length')" \
		"$SP_CNTLR_CNT" "$sp: distinct cntlid slots"
	assert_eq "$(jq_of "$out" \
		'[.cntlrs[] | select(.primary) | .primary_revision] | @json')" \
		'["1"]' "$sp: the first primary's term is the pool's first revision"
	assert_eq "$(jq_of "$out" \
		'[.cntlrs[] | select(.primary | not) | .primary_revision] | unique | @json')" \
		'["0"]' "$sp: a standby holds no term"
	assert_eq "$(jq_of "$out" \
		'[.cntlrs[].release_phase] | unique | @json')" \
		'["RELEASE_PHASE_NONE"]' "$sp: no cntlr hands a role over"

	# One slice: a metadata group and a data group of init_ext_cnt, as the
	# slice geometry gives them, each of the default leg count, every group
	# and the store not created yet, every side unprovisioned and naming its
	# disk node's dn_id, and the sides on as many distinct DNs as four allow.
	local slice want side addr dnId
	local -a sides=()
	slice=$(jq_of "$out" '.slices | to_entries[0].value | @json')
	assert_eq "$(jq_of "$slice" '.meta_grp_list | length')" "1" \
		"$sp: meta group count"
	assert_eq "$(jq_of "$slice" '.data_grp_list | length')" "1" \
		"$sp: data group count"
	assert_field "$slice" '.meta_grp_list[0].ext_cnt' "$MD_EXT_CNT" \
		"$sp: meta ext_cnt"
	assert_field "$slice" '.meta_grp_list[0].data_size' "$MD_SIZE" \
		"$sp: the meta group's data size is the store's metadata region"
	assert_field "$slice" '.data_grp_list[0].ext_cnt' "$SP_INIT_EXT" \
		"$sp: data ext_cnt"
	assert_field "$slice" '.data_grp_list[0].data_size' "$DATA_SIZE" \
		"$sp: the data group's data size"
	assert_field "$slice" '.max_growable_size' "$MAX_GROWABLE_SIZE" \
		"$sp: the slice's max_growable_size"
	assert_field "$slice" '.store_created' "false" "$sp: store_created"
	assert_eq "$(jq_of "$slice" \
		'[ (.meta_grp_list[], .data_grp_list[]) | .created ] | unique | @json')" \
		'[false]' "$sp: no group's mirror created yet"
	assert_eq "$(jq_of "$slice" \
		'[ (.meta_grp_list[], .data_grp_list[]) | .leg_list | length ] | unique | @json')" \
		"[$DEFAULT_LEGS]" "$sp: the default leg count per group"
	assert_eq "$(jq_of "$slice" \
		'[ (.meta_grp_list[], .data_grp_list[]) | .leg_list[] | .side_list[] | .provisioned ] | unique | @json')" \
		'[false]' "$sp: every side unprovisioned"
	want=$((2 * DEFAULT_LEGS))
	[ "$want" -le "${#DN_DIRS[@]}" ] || want=${#DN_DIRS[@]}
	assert_eq "$(jq_of "$slice" \
		'[ (.meta_grp_list[], .data_grp_list[]) | .leg_list[] | .side_list[] | .addr_port ] | unique | length')" \
		"$want" "$sp: the sides on $want distinct DNs"
	# An array, not a `while read` loop: every read below runs ssh, which
	# would eat the loop's input.
	mapfile -t sides < <(jq_of "$slice" '(.meta_grp_list[], .data_grp_list[])
		| .leg_list[] | .side_list[] | "\(.side_id) \(.addr_port) \(.dn_id)"')
	[ "${#sides[@]}" -gt 0 ] || die "$sp: the slice lists no side"
	for side in "${sides[@]}"; do
		read -r side addr dnId <<<"$side"
		assert_eq "$dnId" "$(dn_id_of "$addr")" \
			"$sp: side $side names the dn_id of its disk node $addr"
	done
}

# ---------------------------------------------------------------------------
# Cleanup (Integration test plan, Cleanup)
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
pkill -f '$WORK/bin/dnv-gateway' 2>/dev/null || true
pkill -f '$WORK/bin/fakeagent' 2>/dev/null || true
pkill -f '$WORK/bin/etcd --name dnv-gw-it' 2>/dev/null || true
sleep 0.5
rm -rf /var/tmp/dnv-panic-plant-gateway.*
rm -rf $WORK
echo cleaned
EOF
}

cleanup() {
	log "[server] cleanup: signal every recorded pid, then rm -rf $WORK"
	cleanup_script | ssh "${SSH_OPTS[@]}" "$TARGET" "bash -s" || true
	PID=()
	RUNNING=()
}

# ---------------------------------------------------------------------------
# Diagnostics (Integration test plan, Cleanup)
# ---------------------------------------------------------------------------

diagnostics() {
	local saved=$QUIET
	QUIET=1
	panic_dump
	log "failing stage: '$STAGE'   trace_id: $TRACE   cluster: $CLUSTER  cid: $CID"

	log ""
	log "--- last 50 log lines per process ---"
	local d
	log "  ### etcd"
	rlog "$WORK/etcd/etcd.log" | tail -n 50 >&2 || true
	for d in "${GW_DIRS[@]}"; do
		log "  ### $d"
		recs "$(gpath "$d")" 'select(.msg != "etcd get")' | tail -n 50 >&2 || true
	done
	for d in "${DN_DIRS[@]}" "${CN_DIRS[@]}"; do
		log "  ### $d"
		recs "$(apath "$d")" 'select(.msg | startswith("grpc server"))' |
			tail -n 50 >&2 || true
	done

	log ""
	log "--- workerctl list-keys --prefix dnv ---"
	wctl list-keys --prefix dnv >&2 || true

	log ""
	log "--- workerctl get --key \"$(cluster_key)\" ---"
	wctl get --key "$(cluster_key)" >&2 || true

	log ""
	log "--- ss -ltn (the twelve ports) ---"
	sshw_ok "ss -ltn | grep -E ':(${ALL_PORTS[0]}$(printf '|%s' "${ALL_PORTS[@]:1}"))\\b' || true" >&2

	log ""
	log "--- ps -ef | grep \$WORK ---"
	sshw_ok "ps -ef | grep -F '$WORK' | grep -v grep || true" >&2

	log ""
	log "pull the failing stage's records with:"
	for d in "${GW_DIRS[@]}"; do
		log "  jq 'select(.trace_id==\"$TRACE\")' $(gpath "$d")"
	done
	for d in "${DN_DIRS[@]}" "${CN_DIRS[@]}"; do
		log "  jq 'select(.trace_id==\"$TRACE\")' $(apath "$d")"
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
# `constants` and `geometry` open no etcd client and read no key, so they
# want no server, no etcd and no --cluster. A workerctl too old to carry them
# exits 2 on `unknown subcommand`, which is one thing the dies below report;
# the other is the driver itself, since the binary it runs is cross-built
# GOOS=linux GOARCH=amd64 like everything else preflight_driver builds and
# will not exec on a driver that is not a linux/amd64 host.
read_constants() {
	local json geo
	json=$("$WORKERCTL_BIN" constants) ||
		die "\`workerctl constants\` failed: this suite reads" \
			"common.EtcdMaxTxnOps, common.EtcdMaxRequestBytes," \
			"common.MaxSliceCntPerSp, common.MaxNvmeTcpCmdBytes," \
			"common.DefaultHealthCheckInterval, the defaults of a pool's" \
			"bdev_conf, the id step's common.IdStepStride and a CN's" \
			"default budget, common.DefaultCnCap, from it and must not" \
			"guess them"
	ETCD_MAX_TXN_OPS=$(constant_of "$json" EtcdMaxTxnOps)
	log "  --max-txn-ops = common.EtcdMaxTxnOps = $ETCD_MAX_TXN_OPS"
	ETCD_MAX_REQUEST_BYTES=$(constant_of "$json" EtcdMaxRequestBytes)
	log "  --max-request-bytes = common.EtcdMaxRequestBytes =" \
		"$ETCD_MAX_REQUEST_BYTES"
	MAX_SLICE_CNT=$(constant_of "$json" MaxSliceCntPerSp)
	MAX_LEG_CNT=$(constant_of "$json" MaxLegCntPerGrp)
	log "  stage 13's --src-slices = common.MaxSliceCntPerSp = $MAX_SLICE_CNT"
	MAX_NVME_TCP_CMD_BYTES=$(constant_of "$json" MaxNvmeTcpCmdBytes)
	CLONE_SRC_STRIPE=$((MAX_NVME_TCP_CMD_BYTES / MAX_SLICE_CNT))
	log "  stage 13's --src-stripe = common.MaxNvmeTcpCmdBytes /" \
		"$MAX_SLICE_CNT = $CLONE_SRC_STRIPE"
	DEFAULT_HEALTH_INTERVAL=$(constant_of "$json" DefaultHealthCheckInterval)
	log "  case S's stored health intervals =" \
		"common.DefaultHealthCheckInterval = $DEFAULT_HEALTH_INTERVAL"
	DEFAULT_CLUSTER=$(constant_of "$json" DefaultStoreClusterSize)
	DEFAULT_REGION=$(constant_of "$json" DefaultMirrorRegionSize)
	DEFAULT_MD_RATIO=$(constant_of "$json" DefaultMdRatio)
	DEFAULT_MAX_DATA_GROUPS=$(constant_of "$json" DefaultMaxDataGroups)
	DEFAULT_LEGS=$(constant_of "$json" DefaultLegCntPerGrp)
	DEFAULT_STRIPE=$(constant_of "$json" DefaultStripeUnit)
	DEFAULT_LEASE_MS=$(constant_of "$json" DefaultLeaseMs)
	DEFAULT_DEADLINE_MS=$(constant_of "$json" DefaultDeadlineMs)
	DEFAULT_MARGIN_MS=$(constant_of "$json" DefaultMarginMs)
	DEFAULT_HOLD_MS=$(constant_of "$json" DefaultHoldMs)
	log "  the default bdev_conf: store cluster $DEFAULT_CLUSTER, region" \
		"$DEFAULT_REGION, md ratio $DEFAULT_MD_RATIO, data groups" \
		"$DEFAULT_MAX_DATA_GROUPS, legs $DEFAULT_LEGS, stripe unit" \
		"$DEFAULT_STRIPE, lease timers (lease, deadline, margin, hold)" \
		"$DEFAULT_LEASE_MS $DEFAULT_DEADLINE_MS $DEFAULT_MARGIN_MS" \
		"$DEFAULT_HOLD_MS ms"
	MD_PAGE_SIZE=$(constant_of "$json" MdPageSize)
	ID_STEP_STRIDE=$(constant_of "$json" IdStepStride)
	log "  the id step's stride: common.IdStepStride = $ID_STEP_STRIDE"
	CN_EXTENTS=$(constant_of "$json" DefaultCnCap)
	CN_EXTENTS=$((CN_EXTENTS / EXTENT_SIZE))
	log "  every CN's extents: common.DefaultCnCap / $EXTENT_SIZE = $CN_EXTENTS"
	# The slice geometry of the suite's pools: the default bdev_conf, which
	# `workerctl geometry` takes for every flag it is not given.
	geo=$("$WORKERCTL_BIN" geometry --ext-cnt "$SP_INIT_EXT" \
		--extent-size "$EXTENT_SIZE") ||
		die "\`workerctl geometry --ext-cnt $SP_INIT_EXT\` failed: this" \
			"suite reads its pools' groups from it and must not guess them"
	MD_EXT_CNT=$(constant_of "$geo" md_ext_cnt)
	MD_SIZE=$(constant_of "$geo" md_size)
	DATA_SIZE=$(constant_of "$geo" data_size)
	MAX_GROWABLE_SIZE=$(constant_of "$geo" max_growable_size)
	SP_FOOTPRINT=$((MD_EXT_CNT + SP_INIT_EXT))
	SP_EXT_COST=$((SP_FOOTPRINT * DEFAULT_LEGS))
	log "  a slice: a metadata group of $MD_EXT_CNT extents and" \
		"$MD_SIZE bytes, a data group of $SP_INIT_EXT extents and $DATA_SIZE" \
		"bytes, a store of up to $MAX_GROWABLE_SIZE bytes; a pool's" \
		"footprint $SP_FOOTPRINT extents, its disk nodes' $SP_EXT_COST"
}

# constant_of prints one value of a `workerctl constants` or `geometry`
# reply and dies unless it is a decimal number above zero: a value that did
# not read, and a zero, size nothing the suite asserts.
constant_of() { # <json> <key>
	local value
	value=$(jq_of "$1" ".$2")
	case "$value" in
	'' | 0 | *[!0-9]*) die "workerctl: $2 is '$value' in $1" ;;
	esac
	printf '%s' "$value"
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
	[ -x "$GATEWAY_BIN" ] || die "missing: $GATEWAY_BIN after make build"
	log "  building integtest/bin/{gatewayctl,workerctl,fakeagent}"
	local drv
	for drv in gatewayctl workerctl fakeagent; do
		(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
			go build -o "$BIN_DIR/$drv" "./integtest/$drv" >&2) ||
			die "building $drv failed"
	done
	read_constants
	log "preflight (driver) ok"
}

# preflight_server runs AFTER the start-of-run cleanup: the port check is only
# meaningful once a crashed prior run's processes are gone
# (Integration test plan, Cleanup).
preflight_server() {
	STAGE="preflight (server)"
	log "=== preflight: server"
	sshw "true" || die "passwordless ssh to $TARGET failed"
	local missing
	missing=$(sshw "for b in bash nohup pkill ss tar df sed awk; do" \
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

etcd_reachable() {
	sshw "$WORK/bin/workerctl --endpoints $IP:$ETCD_CLIENT_PORT ping" >/dev/null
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

	stage layout "create the work tree and ship the six binaries"
	local dirs=("bin" "etcd" "${GW_DIRS[@]}" "${DN_DIRS[@]}" "${CN_DIRS[@]}")
	sshw "mkdir -p $(printf "$WORK/%s " "${dirs[@]}")"
	SETUP_DONE=1
	log "[server] scp etcd etcdctl dnv-gateway gatewayctl workerctl fakeagent -> $WORK/bin"
	scp -q "${SSH_OPTS[@]}" \
		"$ETCD_CACHE_DIR/$ETCD_DIST/etcd" "$ETCD_CACHE_DIR/$ETCD_DIST/etcdctl" \
		"$GATEWAY_BIN" "$GATEWAYCTL_BIN" "$WORKERCTL_BIN" "$FAKEAGENT_BIN" \
		"$TARGET:$WORK/bin/" || die "scp of the binaries failed"
	sshw "chmod 0755 $WORK/bin/*"

	stage etcd "start etcd and wait for a workerctl ping"
	remote_start etcd etcd.log \
		"$WORK/bin/etcd --name dnv-gw-it --data-dir $WORK/etcd" \
		"--listen-client-urls http://$IP:$ETCD_CLIENT_PORT" \
		"--advertise-client-urls http://$IP:$ETCD_CLIENT_PORT" \
		"--listen-peer-urls http://$IP:$ETCD_PEER_PORT" \
		"--initial-advertise-peer-urls http://$IP:$ETCD_PEER_PORT" \
		"--initial-cluster dnv-gw-it=http://$IP:$ETCD_PEER_PORT" \
		"--max-txn-ops=$ETCD_MAX_TXN_OPS" \
		"--max-request-bytes=$ETCD_MAX_REQUEST_BYTES"
	wait_until "$WAIT_SHORT" "etcd to answer a workerctl ping" etcd_reachable

	stage fakes "start four fake DNs and three fake CNs with an empty behavior"
	local i d
	for i in 0 1 2 3; do
		d=$(dn_dir "$i")
		clear_behavior "$d"
		reset_state "$d"
		start_fake dn "$d" "$(dn_addr "$i")" "--size $DN_SIZE"
	done
	for i in 0 1 2; do
		d=$(cn_dir "$i")
		clear_behavior "$d"
		reset_state "$d"
		# --size 0 is deliberate: GetCnSize then replies 0, which is what
		# makes the gateway apply "0 => DefaultCnCap" (architecture.md,
		# Size → extents) and give every CN CN_EXTENTS extents. The
		# fakeagent's own default is 1 TiB, which would silently test a
		# different mapping.
		start_fake cn "$d" "$(cn_addr "$i")" "--size 0"
	done
	wait_until "$WAIT_SHORT" "the seven fake-agent ports" ports_up \
		29820 29821 29822 29823 29830 29831 29832

	stage gateways "start gw0, gw1, gw2 and ping each one"
	for i in 0 1 2; do start_gw "$i"; done
	for i in 0 1 2; do
		wait_until "$WAIT_SHORT" "gw$i to answer a ping" gw_ready "$i"
	done
}

# ---------------------------------------------------------------------------
# CASES — the case functions are spliced in below this marker
# ---------------------------------------------------------------------------

# ---------------------------------------------------------------------------
# Case S — smoke (Integration test plan, Cases): the full-lifecycle sweep,
# sequential, gw0 only
# ---------------------------------------------------------------------------
#
# One stage per step of the lifecycle, numbered in order. Every mutating stage
# does the three things Integration test plan, What a pass means, asks for:
# the gatewayctl call with its expected code, `wctl` ground-truth assertions on
# exact fields, and the gateway's own read RPC as the secondary check. Every
# refusal is bracketed with assert_no_write, which is what makes "refusals
# write nothing" provable rather than asserted.
#
# The local helpers below are all `smoke_`-prefixed so they cannot collide with
# the other cases spliced into this same script.

# smoke_jq is jq_of with jq arguments — the harness's jq_of takes exactly two
# arguments, and half the accounting below has to pass an addr_port or an id
# into the filter. Interpolating those into the filter text instead would put
# a value that contains ':' and '.' inside a jq program.
smoke_jq() { # <json> <filter> [jq args…]
	local json=$1 filter=$2
	shift 2
	printf '%s' "$json" | "$JQ" -r "$@" "$filter"
}

# smoke_gwx_out is gwx with the reply kept in SMOKE_OUT, for the refusals
# whose message is part of the assertion; faults_gwx_out explains why it is a
# global.
smoke_gwx_out() { # <UPPER_SNAKE code> <args…>
	SMOKE_OUT=$(gwx "$@")
}

# smoke_sp_footprint is Σ ext_cnt over every group of the SP's slices —
# what architecture.md, Per-operation allocation, says ONE cntlr's CN
# reserves: every group of every slice, a standby's CN as much as the
# primary's, though only the primary stacks them. It is
# recomputed from the stored slices rather than tracked in a variable so
# that it stays right across the GrowSlice of step 7.
smoke_sp_footprint() { # <sp>
	smoke_jq "$(sp_json "$1")" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | (.ext_cnt | tonumber) ] | add // 0'
}

# smoke_dn_charge is what one DN owes this SP: the ext_cnt of the GROUP each
# of its sides belongs to, summed over its sides
# (architecture.md, Per-operation allocation — a side is charged its
# group's size).
smoke_dn_charge() { # <sp> <addr_port>
	smoke_jq "$(sp_json "$1")" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | . as $grp | .leg_list[]? | .side_list[]?
		  | select(.addr_port == $a) | ($grp.ext_cnt | tonumber) ]
		| add // 0' --arg a "$2"
}

# smoke_dn_sides counts this SP's sides on one DN — the length DnConf's
# side_ptr_list must have, since CreateStoragePool charges one pointer per
# side (architecture.md, Disk nodes).
smoke_dn_sides() { # <sp> <addr_port>
	smoke_jq "$(sp_json "$1")" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | .leg_list[]? | .side_list[]?
		  | select(.addr_port == $a) ] | length' --arg a "$2"
}

# smoke_cn_cntlrs counts this SP's cntlrs on one CN, which is the multiplier on
# the footprint that CN reserves (architecture.md, Per-operation allocation)
# and the length of its cntlr_ptr_list.
smoke_cn_cntlrs() { # <sp> <addr_port>
	smoke_jq "$(sp_json "$1")" \
		'[ .cntlrs[] | select(.addr_port == $a) ] | length' --arg a "$2"
}

# smoke_cap_cnt counts a node's capacity keys. The presence rule
# (architecture.md, Capacity index keys) says a node has EXACTLY
# one while it is allocatable and none while it is not, so this is both the
# "the index exists" and the "the index was not duplicated" assertion. A
# failed read DIES, as key_count's does: awk prints 0 on empty input, so a
# read that did not answer would otherwise pass stage 5's "key gone while
# disabled".
smoke_cap_cnt() { # <dn_capacity|cn_capacity> <addr_port>
	local keys
	keys=$(wctl list-keys --prefix "$1") ||
		die "smoke_cap_cnt: \`workerctl list-keys --prefix $1\` failed;" \
			"a read that did not answer is not zero keys"
	printf '%s\n' "$keys" |
		awk -v a="$2" '$NF == a { n++ } END { print n + 0 }'
}

# smoke_cap_free reads free_ext_cnt out of the capacity KEY (the key embeds it
# so a descending range returns largest-free first;
# architecture.md, Capacity index keys), in decimal, or
# "none" when the node has no key. Reading the key rather than the DnConf is
# the whole point: it proves the allocator's index agrees with the record.
smoke_cap_free() { # <dn_capacity|cn_capacity> <addr_port>
	local hex
	# awk keeps only the FIRST match itself: `| head -n 1` would close the
	# pipe early, and pipefail turns that SIGPIPE into a script abort.
	hex=$(wctl list-keys --prefix "$1" |
		awk -v a="$2" '$NF == a && !seen { print $(NF - 1); seen = 1 }')
	if [ -z "$hex" ]; then
		printf 'none'
		return 0
	fi
	printf '%d' "$((16#$hex))"
}

# smoke_check_dn is the per-DN half of the write-set audit (gateway.md, Storage
# pools and GrowSlice; architecture.md, Capacity index keys), in one place
# because the smoke case's create-sp, grow-slice and migration stages all owe
# exactly these four facts: free = total − what the SP's groups charge, one
# pointer per side, a capacity key that agrees with the record, and the DnRev
# the ledger's flush left, in etcd and in GetDiskNode's reply.
smoke_check_dn() { # <sp> <addr_port> <want dn_rev>
	local sp=$1 addr=$2 wantRev=$3 charge sides free
	charge=$(smoke_dn_charge "$sp" "$addr")
	sides=$(smoke_dn_sides "$sp" "$addr")
	free=$((DN_EXTENTS - charge))
	assert_eq "$(dn_free "$addr")" "$free" "$addr: free_ext_cnt"
	assert_eq "$(smoke_jq "$(dn_json "$addr")" '.total_ext_cnt')" \
		"$DN_EXTENTS" "$addr: total_ext_cnt"
	assert_eq "$(smoke_jq "$(dn_json "$addr")" '.side_ptr_list | length')" \
		"$sides" "$addr: side_ptr_list length"
	assert_eq "$(smoke_cap_cnt dn_capacity "$addr")" 1 \
		"$addr: dn_capacity key count"
	assert_eq "$(smoke_cap_free dn_capacity "$addr")" "$free" \
		"$addr: free_ext_cnt embedded in the dn_capacity key"
	assert_eq "$(dn_rev_of "$addr")" "$wantRev" "$addr: dn_rev"
	# The gateway's own reply of the node's revision, the second check.
	assert_field "$(gw get-dn --addr "$addr")" '.dn_rev.revision' "$wantRev" \
		"$addr: get-dn dn_rev"
}

# smoke_check_cn is smoke_check_dn's CN mirror: every cntlr on the node
# reserves the SP's WHOLE footprint (architecture.md, Per-operation allocation),
# so the charge is footprint × the number of this SP's cntlrs the node carries.
smoke_check_cn() { # <sp> <addr_port> <want cn_rev>
	local sp=$1 addr=$2 wantRev=$3 cntlrs footprint free
	cntlrs=$(smoke_cn_cntlrs "$sp" "$addr")
	footprint=$(smoke_sp_footprint "$sp")
	free=$((CN_EXTENTS - cntlrs * footprint))
	assert_eq "$(cn_free "$addr")" "$free" "$addr: free_ext_cnt"
	assert_eq "$(smoke_jq "$(cn_json "$addr")" '.total_ext_cnt')" \
		"$CN_EXTENTS" "$addr: total_ext_cnt"
	assert_eq "$(smoke_jq "$(cn_json "$addr")" '.cntlr_ptr_list | length')" \
		"$cntlrs" "$addr: cntlr_ptr_list length"
	assert_eq "$(smoke_cap_cnt cn_capacity "$addr")" 1 \
		"$addr: cn_capacity key count"
	assert_eq "$(smoke_cap_free cn_capacity "$addr")" "$free" \
		"$addr: free_ext_cnt embedded in the cn_capacity key"
	assert_eq "$(cn_rev_of "$addr")" "$wantRev" "$addr: cn_rev"
	# The gateway's own reply of the node's revision, the second check.
	assert_field "$(gw get-cn --addr "$addr")" '.cn_rev.revision' "$wantRev" \
		"$addr: get-cn cn_rev"
}

# smoke_check_cn_untouched is the CN audit around a clone's create, latch
# and drain: a clone takes no extent of any node (architecture.md,
# Per-operation allocation), so every CN holds what <sp>'s cntlrs alone
# charge it, as smoke_check_cn reads it, at the CnRev the caller read before
# the clone. <label> names the moment in the log, since smoke_check_cn's
# messages name only the node. The CnRevs come in CN index order.
smoke_check_cn_untouched() { # <sp> <label> <cn0 rev> <cn1 rev> <cn2 rev>
	local sp=$1 i
	log "  $2: every CN as $sp's cntlrs alone charge it, its CnRev unmoved"
	shift 2
	for i in 0 1 2; do
		smoke_check_cn "$sp" "$(cn_addr "$i")" "$1"
		shift
	done
}

# smoke_dn_ledgers prints one line per DN, dn0 to dn3: its free_ext_cnt, the
# length of its side_ptr_list and its DnRev — the before of
# smoke_check_dn_moves. A failed read DIES: a ledger that did not answer
# would turn every later comparison into one against nothing.
smoke_dn_ledgers() {
	local i addr json rev free sides
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		json=$(dn_json "$addr") ||
			die "smoke_dn_ledgers: \`workerctl get-dn --addr $addr\` failed"
		rev=$(dn_rev_of "$addr") ||
			die "smoke_dn_ledgers: the dn_rev of $addr did not read"
		free=$(smoke_jq "$json" '.free_ext_cnt') ||
			die "smoke_dn_ledgers: the free_ext_cnt of $addr did not read"
		sides=$(smoke_jq "$json" '(.side_ptr_list // []) | length') ||
			die "smoke_dn_ledgers: the side pointers of $addr did not read"
		printf '%s %s %s\n' "$free" "$sides" "$rev"
	done
}

# smoke_check_dn_moves is the DN audit of the clone, migration and repair
# stages, whose new legs' sides live in their own records and not in the
# slices, so smoke_check_dn, which walks the slices, cannot count them:
# against <before>, the smoke_dn_ledgers lines read before the call, the DN
# <addr> moved by <free> free extents, <sides> side pointers and <revs> DnRev
# bumps, each signed, in etcd and in GetDiskNode's reply, with its capacity
# key agreeing with its record, and every other DN is exactly as <before>
# says. An empty <addr> asserts that no DN moved at all.
smoke_check_dn_moves() { # <before> <addr> <free> <sides> <revs> <label>
	local before=$1 dn=$2 dFree=$3 dSides=$4 dRevs=$5 label=$6
	local i addr free sides rev on
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		read -r free sides rev <<<"$(sed -n "$((i + 1))p" <<<"$before")"
		on=0
		if [ "$addr" = "$dn" ]; then on=1; fi
		assert_eq "$(dn_free "$addr")" "$((free + on * dFree))" \
			"$label: $addr free_ext_cnt"
		assert_eq "$(smoke_cap_free dn_capacity "$addr")" \
			"$((free + on * dFree))" \
			"$label: $addr free_ext_cnt embedded in the dn_capacity key"
		assert_eq "$(smoke_jq "$(dn_json "$addr")" \
			'(.side_ptr_list // []) | length')" "$((sides + on * dSides))" \
			"$label: $addr side_ptr_list length"
		assert_eq "$(dn_rev_of "$addr")" "$((rev + on * dRevs))" \
			"$label: $addr dn_rev"
		assert_field "$(gw get-dn --addr "$addr")" '.dn_rev.revision' \
			"$((rev + on * dRevs))" "$label: $addr get-dn dn_rev"
	done
}

# smoke_dn_holds counts one side's pointer on one DN: 1 while the DN hosts the
# side, 0 once it gave it back.
smoke_dn_holds() { # <addr_port> <side_id>
	smoke_jq "$(dn_json "$1")" \
		'[ (.side_ptr_list // [])[] | select(.side_id == $s) ] | length' \
		--arg s "$2"
}

# smoke_grp_addrs lists the distinct DN addr_ports the legs of one group occupy
# — the set whose DnRev a group-touching op bumps, and the set a placement must
# stay out of (the black list of architecture.md, Per-operation allocation).
#
# A failed read DIES, as key_count's does: jq on empty input prints nothing
# and exits 0, so a read that did not answer would otherwise come back as an
# empty set, and stages 14 and 15's "landed on a DN the group did not already
# occupy" would pass. Inside an assertion's own `$(…)` the die ends only that
# subshell, not the run, so a negative captures the set first, in a
# main-shell assignment (`grpBlack=$(smoke_grp_addrs …)`) that set -e stops.
smoke_grp_addrs() { # <sp> <grp_id>
	local json
	json=$(sp_json "$1") ||
		die "smoke_grp_addrs: \`workerctl get-sp --sp $1\` failed;" \
			"a read that did not answer is not an empty DN set"
	smoke_jq "$json" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | select(.grp_id == $g)
		  | .leg_list[]? | .side_list[]?.addr_port ]
		| unique[]' --arg g "$2"
}

# smoke_grp_field reads one field of one group by grp_id; the group can be a
# meta or a data one and the caller never has to know which list it is in.
smoke_grp_field() { # <sp> <grp_id> <field>
	smoke_jq "$(sp_json "$1")" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | select(.grp_id == $g) ][0] | .[$f]' --arg g "$2" --arg f "$3"
}

# smoke_side_field reads one field of one side by side_id, wherever in the SP
# it lives. A side_id is unique inside an SP but carries no hint of its slice
# or leg (architecture.md, Globals: id allocation + shard buckets), so every
# side assertion goes through this
# scan. A failed read DIES, for smoke_grp_addrs' reason and with its caveat:
# an empty field would pass a comparison with another empty read.
smoke_side_field() { # <sp> <side_id> <field>
	local json
	json=$(sp_json "$1") ||
		die "smoke_side_field: \`workerctl get-sp --sp $1\` failed;" \
			"a read that did not answer is not an empty field"
	smoke_jq "$json" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | .leg_list[]? | .side_list[]?
		  | select(.side_id == $s) ][0] | .[$f]' --arg s "$2" --arg f "$3"
}

# smoke_leg_side_ids lists one leg's side ids in stored order: a leg of a
# group holds exactly one side, through a migration of it too, whose new leg
# lives in the migration's record (architecture.md, Migrations), so this is
# how stage 14's create, cancel and finish are checked against the leg
# itself.
smoke_leg_side_ids() { # <sp> <leg_id>
	smoke_jq "$(sp_json "$1")" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | .leg_list[]? | select(.leg_id == $l)
		  | .side_list[]?.side_id ] | .[]' --arg l "$2"
}

# smoke_grp_leg_ids lists a group's leg ids in position order, which is how
# stages 14 and 15 assert that a finish put the new leg in the old leg's
# place.
smoke_grp_leg_ids() { # <sp> <grp_id>
	smoke_jq "$(sp_json "$1")" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | select(.grp_id == $g) | .leg_list[]?.leg_id ] | .[]' --arg g "$2"
}

# smoke_ns prints one stored namespace as JSON. A namespace is a field of its
# Subsystem value and has no key of its own
# (architecture.md, Subsystems, namespaces), so every namespace
# assertion digs it out of the subsystem the ground-truth reader returned.
#
# A failed read DIES, as key_count's does: stage 12's "the abort path leaves
# the origin namespace untouched" compares two of these reads, and two that
# did not answer would both be empty and compare equal.
smoke_ns() { # <sp> <nqn> <ns_idx>
	local json
	json=$(sp_json "$1") ||
		die "smoke_ns: \`workerctl get-sp --sp $1\` failed;" \
			"a read that did not answer is not an unchanged namespace"
	smoke_jq "$json" '
		.subsystems[$n].ns_list[] | select(.ns_idx == ($i | tonumber))
		| @json' --arg n "$2" --arg i "$3"
}

# smoke_td_field reads one field of one stored thin device.
smoke_td_field() { # <sp> <td_name> <field>
	smoke_jq "$(sp_json "$1")" '.tds[$t] | .[$f]' --arg t "$2" --arg f "$3"
}

# smoke_listed_svcids prints, as one sorted JSON array, the tr_svc_id of every
# stored cntlr of the SP that the listing rule lists: enabled, and the primary
# or with a zero err_epoch (architecture.md [D18]). That is the transport set
# every CdcEntry of the SP must carry, whichever writer set its list last, so
# stage 10 compares each read-back of the entry against it.
smoke_listed_svcids() { # <sp>
	local json
	json=$(sp_json "$1") ||
		die "smoke_listed_svcids: \`workerctl get-sp --sp $1\` failed"
	smoke_jq "$json" '
		[.cntlrs[]
		 | select((.disabled | not)
		     and (.primary or (.err_epoch | tostring) == "0"))
		 | .nvme_tr_conf.tr_svc_id]
		| sort | @json'
}

# smoke_dn_free_sum is Σ free_ext_cnt over the four DNs — the aggregate the
# teardown of stage 19 must restore exactly, and the cross-check that no
# per-DN assertion above quietly agreed with a wrong topology.
smoke_dn_free_sum() {
	local i total=0
	for i in 0 1 2 3; do
		total=$((total + $(dn_free "$(dn_addr "$i")")))
	done
	printf '%d' "$total"
}

case_smoke() {
	local i out addr rev want
	# The identity plan: one subsystem NQN of this SP, four host NQNs
	# and the out-of-cluster NQN a clone names as its source.
	local nqn="$NQN_PREFIX:$CLUSTER:sp0:ss0"
	local host0="$NQN_PREFIX:host:h0"
	local host1="$NQN_PREFIX:host:h1"
	local host2="$NQN_PREFIX:host:h2"
	local host3="$NQN_PREFIX:host:h3"
	local srcNqn="$NQN_PREFIX:src:ss0"

	# -------------------------------------------------------------------
	stage 1 "create-cluster itgw: ClusterConf, the three globals, read-back"
	# -------------------------------------------------------------------
	new_cluster
	local cidHex
	cidHex=$(printf '%016x' "$CID")
	local cc
	cc=$(raw_key "$(cluster_key)")
	# cluster_id is derived from name ‖ creation_epoch (architecture.md,
	# cluster_id derivation), so an epoch of 0 would make every cluster of
	# this name share one key prefix.
	assert_ne "$(jq_of "$cc" '.creation_epoch')" "0" "ClusterConf creation_epoch"
	# "confs resolved" (gateway.md, Clusters): the request carried no
	# sub-message, and GW11 resolves every defaultable member at WRITE
	# time, so what is in the store is CONCRETE — this is the assertion that
	# catches a conf stored with a zero geometry. Only
	# qos_ratio, which is not defaultable, is still absent. Each default but
	# the typed low water mark, fill rate, bin shifts and batch sizes is
	# the common constant preflight reads from the binary; the scrub and the
	# start hold are left to the Go cases (Integration test plan, Cases).
	assert_eq "$(jq_of "$cc" '.qos_ratio')" "null" \
		"ClusterConf.qos_ratio is not defaultable and stays absent"
	local probe field want
	for probe in \
		".bdev_conf.store_conf.cluster_size|$DEFAULT_CLUSTER" \
		'.bdev_conf.store_conf.low_water_mark_pct|50' \
		".bdev_conf.store_conf.md_ratio|$DEFAULT_MD_RATIO" \
		".bdev_conf.store_conf.max_data_groups|$DEFAULT_MAX_DATA_GROUPS" \
		".bdev_conf.stripe_conf.unit|$DEFAULT_STRIPE" \
		".bdev_conf.redund_conf.redund_mirror.leg_cnt|$DEFAULT_LEGS" \
		".bdev_conf.redund_conf.redund_mirror.region_size|$DEFAULT_REGION" \
		".bdev_conf.lease_conf.lease_ms|$DEFAULT_LEASE_MS" \
		".bdev_conf.lease_conf.deadline_ms|$DEFAULT_DEADLINE_MS" \
		".bdev_conf.lease_conf.margin_ms|$DEFAULT_MARGIN_MS" \
		".bdev_conf.lease_conf.hold_ms|$DEFAULT_HOLD_MS" \
		'.bdev_conf.fill_rate_mib_s|0' \
		".dn_bin_conf.extent_size|$EXTENT_SIZE" \
		'.dn_bin_conf.bin1_shift|4' \
		'.dn_bin_conf.bin2_shift|8' \
		'.dn_bin_conf.bin3_shift|12' \
		'.alloc_conf.dn_batch_size|16' \
		'.alloc_conf.cn_batch_size|16' \
		".health_check_conf.dn_interval|$DEFAULT_HEALTH_INTERVAL" \
		".health_check_conf.cn_interval|$DEFAULT_HEALTH_INTERVAL" \
		".health_check_conf.side_interval|$DEFAULT_HEALTH_INTERVAL" \
		".health_check_conf.cntlr_interval|$DEFAULT_HEALTH_INTERVAL" ; do
		field=${probe%%|*}
		want=${probe##*|}
		assert_eq "$(jq_of "$cc" "$field")" "$want" \
			"ClusterConf$field is stored resolved (GW11: write-time defaults)"
	done
	# bin0_shift's default IS zero, so protojson omits it; the ladder above is
	# what proves the other three were written rather than left unset.
	assert_eq "$(jq_of "$cc" '.dn_bin_conf.bin0_shift // 0')" "0" \
		"ClusterConf.dn_bin_conf.bin0_shift is the ladder's bottom rung"
	# Each global starts at next_id 1 with ShardBucketSize zeros
	# (architecture.md, Globals: id allocation + shard buckets), and the
	# three buckets are separate slices — they are independent counters and
	# must never alias.
	local kind global
	for kind in dn_global cn_global sp_global; do
		global=$(raw_key "$DNV_PREFIX $kind $cidHex")
		assert_field "$global" '.next_id' "1" "$kind next_id"
		assert_eq "$(jq_of "$global" '.shard_bucket | length')" "256" \
			"$kind shard_bucket length"
		assert_eq "$(jq_of "$global" '.shard_bucket | unique | @json')" "[0]" \
			"$kind shard_bucket all zero"
	done
	# The gateway's own read path must agree with the store it wrote.
	out=$(gw get-cluster)
	assert_field "$out" '.cluster_name' "$CLUSTER" "get-cluster cluster_name"
	assert_field "$out" '.cluster_id' "$CID" "get-cluster cluster_id"
	assert_field "$out" '.dn_global.next_id' "1" "get-cluster dn_global next_id"
	assert_field "$out" '.cn_global.next_id' "1" "get-cluster cn_global next_id"
	assert_field "$out" '.sp_global.next_id' "1" "get-cluster sp_global next_id"
	assert_eq "$(jq_of "$out" '.dn_global.shard_bucket | unique | @json')" "[0]" \
		"get-cluster dn_global bucket all zero"
	assert_field "$out" '.cluster_conf.creation_epoch' \
		"$(jq_of "$cc" '.creation_epoch')" "get-cluster echoes the stored epoch"
	# The capacity read (architecture.md, Clusters) agrees with the store
	# too: the resolved name, the stored extent size, and no node yet.
	out=$(gw get-cluster-capacity)
	assert_field "$out" '.cluster_name' "$CLUSTER" "get-cluster-capacity cluster_name"
	assert_field "$out" '.extent_size' \
		"$(jq_of "$cc" '.dn_bin_conf.extent_size')" "get-cluster-capacity extent_size"
	assert_eq "$(jq_of "$out" '.addr_port_to_dn | length')" "0" \
		"get-cluster-capacity: no disk node yet"
	assert_eq "$(jq_of "$out" '.addr_port_to_cn | length')" "0" \
		"get-cluster-capacity: no controller node yet"
	# The registry read (architecture.md, Worker registry), the one read
	# beside the cluster's that names no cluster: the suite runs no worker
	# and the case started from a wiped store, so every role shows, each with
	# no registration, and the read writes nothing.
	local regRev
	regRev=$(store_rev)
	out=$(gw list-workers)
	assert_eq "$(store_rev)" "$regRev" "list-workers: store revision must not move"
	assert_eq "$(jq_of "$out" '.role_to_workers | keys | @json')" \
		'["cn","dn","sp"]' "list-workers shows every role"
	assert_eq "$(jq_of "$out" '[.role_to_workers[].seed_to_reg | length] | add')" \
		"0" "list-workers: no worker registered"
	# The name is the key (architecture.md, Clusters), so a second create is
	# ALREADY_EXISTS and must not stamp a second epoch over the first.
	assert_no_write "duplicate create-cluster" \
		gwx ALREADY_EXISTS create-cluster

	# -------------------------------------------------------------------
	stage 2 "list-clusters pagination over pg0..pg4, a bad token, and cleanup"
	# -------------------------------------------------------------------
	local -a pgCid=()
	for i in 0 1 2 3 4; do
		out=$(gw create-cluster --name "pg$i")
		pgCid[i]=$(jq_of "$out" '.cluster_id')
		assert_ne "${pgCid[i]}" "0" "pg$i cluster_id"
	done
	# ClusterConf is the only name-keyed message (architecture.md, cluster_id derivation)
	# and RangeKeys sorts ascending, so the six names page in lexical order:
	# itgw pg0 pg1 … pg4.
	local page token
	page=$(gw list-clusters --count 2)
	assert_eq "$(jq_of "$page" '.cluster_name | @json')" '["itgw","pg0"]' \
		"list-clusters page 1"
	token=$(jq_of "$page" '.page_token')
	assert_ne "$token" "" "list-clusters page 1 token"
	page=$(gw list-clusters --count 2 --page-token "$token")
	assert_eq "$(jq_of "$page" '.cluster_name | @json')" '["pg1","pg2"]' \
		"list-clusters page 2"
	token=$(jq_of "$page" '.page_token')
	assert_ne "$token" "" "list-clusters page 2 token"
	page=$(gw list-clusters --count 2 --page-token "$token")
	assert_eq "$(jq_of "$page" '.cluster_name | @json')" '["pg3","pg4"]' \
		"list-clusters page 3"
	token=$(jq_of "$page" '.page_token')
	# The token is empty exactly when the page was NOT full (architecture.md,
	# page_token), and page 3 was full — so the end of the listing costs one
	# more, empty, call.
	assert_ne "$token" "" "list-clusters page 3 token (a full page always continues)"
	page=$(gw list-clusters --count 2 --page-token "$token")
	assert_eq "$(jq_of "$page" '.cluster_name | length')" "0" \
		"list-clusters page 4 is empty"
	assert_eq "$(jq_of "$page" '.page_token')" "" \
		"list-clusters page 4 token"
	# A page_token that is not base64 is INVALID_ARGUMENT, and a list writes
	# nothing whether it succeeds or not.
	assert_no_write "list-clusters with a malformed page_token" \
		gwx INVALID_ARGUMENT list-clusters --page-token '!!'
	for i in 0 1 2 3 4; do
		out=$(gw delete-cluster --name "pg$i")
		# cluster_id is derived, not stored (architecture.md, Clusters), so the
		# delete reply is the only proof the RPC acted on the cluster the
		# create made.
		assert_field "$out" '.cluster_id' "${pgCid[i]}" \
			"delete-cluster pg$i echoes its cluster_id"
	done
	page=$(gw list-clusters)
	assert_eq "$(jq_of "$page" '.cluster_name | @json')" "[\"$CLUSTER\"]" \
		"only $CLUSTER is left after the pg0..pg4 teardown"

	# -------------------------------------------------------------------
	stage 3 "create-dn x4, the format mark, create-cn x3: confs, revs, capacity keys, T3"
	# -------------------------------------------------------------------
	local shard
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		out=$(gw create-dn --addr "$addr" --location "$(dn_loc "$i")" \
			--tr-svc-id "$(dn_svcid "$i")")
		assert_field "$out" '.dn_id' "$((i + 1))" "create-dn $addr dn_id"
		local dn
		dn=$(dn_json "$addr")
		# DN_SIZE / the default extent_size, rounded down, less the extent
		# of the node's store's metadata (architecture.md, Size → extents),
		# and a fresh node is entirely free with no side on it yet.
		assert_field "$dn" '.total_ext_cnt' "$DN_EXTENTS" "$addr total_ext_cnt"
		assert_field "$dn" '.free_ext_cnt' "$DN_EXTENTS" "$addr free_ext_cnt"
		assert_field "$dn" '.disabled' "false" "$addr disabled"
		assert_field "$dn" '.err_epoch' "0" "$addr err_epoch"
		assert_field "$dn" '.location' "$(dn_loc "$i")" "$addr location"
		assert_eq "$(jq_of "$dn" '.side_ptr_list | length')" "0" \
			"$addr side_ptr_list"
		# The listener the suite names is gatewayctl's default transport, the
		# fakes serving no NVMe/TCP at all.
		assert_field "$dn" '.nvme_tr_conf.tr_type' "tcp" "$addr tr_type"
		assert_field "$dn" '.nvme_tr_conf.adr_fam' "ipv4" "$addr adr_fam"
		assert_field "$dn" '.nvme_tr_conf.tr_addr' "127.0.0.1" "$addr tr_addr"
		assert_field "$dn" '.nvme_tr_conf.tr_svc_id' "$(dn_svcid "$i")" \
			"$addr tr_svc_id"
		# The DnRev key is what makes a dn-worker start syncing the node
		# (architecture.md, Revision keys and the sync fan-out); it is created
		# at revision 1, never bumped by this RPC.
		shard=$(jq_of "$dn" '.shard_code')
		assert_field "$(wctl get-rev dn --id "$((i + 1))" \
			--shard "$(printf '%02x' "$shard")")" '.addr_port' "$addr" \
			"$addr dn_rev.addr_port"
		assert_eq "$(dn_rev_of "$addr")" "1" "$addr dn_rev revision"
		# A disk node takes no side before its agent has reported its store,
		# the format mark the dn worker writes (architecture.md, Disk
		# nodes), so the create writes no capacity key: the allocator does
		# not see the node yet.
		assert_field "$dn" '.formatted' "false" "$addr formatted at its create"
		assert_eq "$(smoke_cap_cnt dn_capacity "$addr")" 0 \
			"$addr dn_capacity key count before the format mark"
		# The suite plays the mark (format_dn): it writes exactly one
		# capacity key, embedding the free count (architecture.md, Capacity
		# index keys), and bumps the node's DnRev once, in etcd and in the
		# gateway's GetDiskNode reply.
		format_dn "$addr"
		assert_field "$(dn_json "$addr")" '.formatted' "true" \
			"$addr formatted after the mark"
		assert_eq "$(smoke_cap_cnt dn_capacity "$addr")" 1 \
			"$addr dn_capacity key count"
		assert_eq "$(smoke_cap_free dn_capacity "$addr")" "$DN_EXTENTS" \
			"$addr dn_capacity key free_ext_cnt"
		assert_eq "$(dn_rev_of "$addr")" "2" "$addr dn_rev after the mark"
		assert_field "$(gw get-dn --addr "$addr")" '.dn_rev.revision' "2" \
			"$addr get-dn dn_rev after the mark"
	done
	# The T3 chain proof (Integration test plan, Topology): CreateDiskNode
	# leaves etcd to ask the node its size (AG1), and the trace id this stage
	# minted must appear on the fake's own record of that call — the thread
	# that ties a script stage to the gateway's log, the agent's log and etcd's.
	assert_ge "$(count_recs "$(apath dn0)" \
		'select(.msg == "grpc server request"
			and .trace_id == "'"$TRACE"'"
			and (.method // "" | endswith("GetDnSize")))')" 1 \
		"dn0 agent.log: a GetDnSize request carrying trace_id $TRACE"
	assert_eq "$(key_count dn_capacity)" "4" "one dn_capacity key per DN"
	# next_id counts every id ever drawn, Σbucket the live objects
	# (architecture.md, Globals: id allocation + shard buckets).
	global=$(raw_key "$DNV_PREFIX dn_global $cidHex")
	assert_field "$global" '.next_id' "5" "DnGlobal next_id after four DNs"
	assert_eq "$(jq_of "$global" '.shard_bucket | add')" "4" \
		"DnGlobal Σbucket after four DNs"
	# The paged list agrees with the four get-dns: 4 names at count 2 is two
	# FULL pages plus the empty page that ends the listing (architecture.md,
	# page_token).
	page=$(gw list-dns --count 2)
	assert_eq "$(jq_of "$page" '.addr_port | @json')" \
		"[\"$(dn_addr 0)\",\"$(dn_addr 1)\"]" "list-dns page 1"
	token=$(jq_of "$page" '.page_token')
	page=$(gw list-dns --count 2 --page-token "$token")
	assert_eq "$(jq_of "$page" '.addr_port | @json')" \
		"[\"$(dn_addr 2)\",\"$(dn_addr 3)\"]" "list-dns page 2"
	token=$(jq_of "$page" '.page_token')
	page=$(gw list-dns --count 2 --page-token "$token")
	assert_eq "$(jq_of "$page" '.addr_port | length')" "0" "list-dns page 3"
	assert_eq "$(jq_of "$page" '.page_token')" "" "list-dns page 3 token"
	# The CNs are the same six RPCs with one difference that matters here:
	# the fakes run --size 0, so "0 ⇒ DefaultCnCap" (architecture.md,
	# Size → extents) gives CN_EXTENTS.
	for i in 0 1 2; do
		addr=$(cn_addr "$i")
		out=$(gw create-cn --addr "$addr" --location "$(cn_loc "$i")" \
			--tr-svc-id "$(cn_svcid "$i")")
		assert_field "$out" '.cn_id' "$((i + 1))" "create-cn $addr cn_id"
		local cn
		cn=$(cn_json "$addr")
		assert_field "$cn" '.total_ext_cnt' "$CN_EXTENTS" "$addr total_ext_cnt"
		assert_field "$cn" '.free_ext_cnt' "$CN_EXTENTS" "$addr free_ext_cnt"
		assert_field "$cn" '.disabled' "false" "$addr disabled"
		assert_field "$cn" '.location' "$(cn_loc "$i")" "$addr location"
		assert_eq "$(jq_of "$cn" '.cntlr_ptr_list | length')" "0" \
			"$addr cntlr_ptr_list"
		assert_field "$cn" '.nvme_tr_conf.tr_svc_id' "$(cn_svcid "$i")" \
			"$addr tr_svc_id"
		assert_eq "$(cn_rev_of "$addr")" "1" "$addr cn_rev revision"
		assert_eq "$(smoke_cap_cnt cn_capacity "$addr")" 1 \
			"$addr cn_capacity key count"
		assert_eq "$(smoke_cap_free cn_capacity "$addr")" "$CN_EXTENTS" \
			"$addr cn_capacity key free_ext_cnt"
	done
	assert_eq "$(key_count cn_capacity)" "3" "one cn_capacity key per CN"
	global=$(raw_key "$DNV_PREFIX cn_global $cidHex")
	assert_field "$global" '.next_id' "4" "CnGlobal next_id after three CNs"
	assert_eq "$(jq_of "$global" '.shard_bucket | add')" "3" \
		"CnGlobal Σbucket after three CNs"
	# 3 names at count 2 ends on a SHORT page, so its token is empty and no
	# fourth call is needed — the other half of the rule (architecture.md,
	# page_token).
	page=$(gw list-cns --count 2)
	assert_eq "$(jq_of "$page" '.addr_port | @json')" \
		"[\"$(cn_addr 0)\",\"$(cn_addr 1)\"]" "list-cns page 1"
	token=$(jq_of "$page" '.page_token')
	page=$(gw list-cns --count 2 --page-token "$token")
	assert_eq "$(jq_of "$page" '.addr_port | @json')" "[\"$(cn_addr 2)\"]" \
		"list-cns page 2"
	assert_eq "$(jq_of "$page" '.page_token')" "" \
		"list-cns page 2 token (a short page ends the listing)"

	# -------------------------------------------------------------------
	stage 4 "inspect-dn / inspect-cn: the agent's revision and live info"
	# -------------------------------------------------------------------
	# The suite runs NO dnv-worker, so no Syncup* has ever reached a fake and
	# every *Info it derives from "the last accepted request" is absent. That
	# is the truthful state the agent holds, not a failure of the call (AG3),
	# and the reply's applied_revision is the agent's — the revision of its
	# latest observation of the node, 0 for a fake that has accepted
	# nothing and so refuses the node as unknown, a code the inspect does
	# not pass on (architecture.md, Disk nodes and Controller nodes), never
	# the stored rev key.
	out=$(gw inspect-dn --addr "$(dn_addr 0)")
	assert_field "$out" '.applied_revision' "0" \
		"inspect-dn applied_revision of an unsynced fake"
	assert_eq "$(jq_of "$out" '.dn_info')" "null" \
		"inspect-dn dn_info of a fake no worker ever synced"
	out=$(gw inspect-cn --addr "$(cn_addr 0)")
	assert_field "$out" '.applied_revision' "0" \
		"inspect-cn applied_revision of an unsynced fake"
	assert_eq "$(jq_of "$out" '.cn_info')" "null" \
		"inspect-cn cn_info of a fake no worker ever synced"
	# Seeding state.json is the fake's documented operator-edit path
	# (integtest/fakeagent), and it is what lets this stage also prove the
	# PASS-THROUGH half of the RPC: whatever the agent reports arrives at the
	# caller untouched. The seeded revision is a distinctive 7 — the
	# stored rev keys are 2 and 1, so the two cannot be confused.
	set_state dn0 <<EOF
{"objects":{"dn":{"revision":7,"request":{
  "cluster_id":"$CID","dn_id":"1","revision":"7","side_pointer_list":[]}}}}
EOF
	out=$(gw inspect-dn --addr "$(dn_addr 0)")
	assert_field "$out" '.applied_revision' "7" \
		"inspect-dn applied_revision is the seeded agent revision"
	assert_field "$out" '.dn_info.disk_info.res_name' "disk_info" \
		"inspect-dn disk_info res_name"
	assert_field "$out" '.dn_info.disk_info.status' "RES_STATUS_OK" \
		"inspect-dn disk_info status"
	assert_field "$out" '.dn_info.listener_info.status' "RES_STATUS_OK" \
		"inspect-dn listener_info status"
	assert_field "$out" '.dn_info.lvstore_info.status' "RES_STATUS_OK" \
		"inspect-dn lvstore_info status"
	set_state cn0 <<EOF
{"objects":{"cn":{"revision":7,"request":{
  "cluster_id":"$CID","cn_id":"1","revision":"7","cntlr_pointer_list":[]}}}}
EOF
	out=$(gw inspect-cn --addr "$(cn_addr 0)")
	assert_field "$out" '.applied_revision' "7" \
		"inspect-cn applied_revision is the seeded agent revision"
	assert_field "$out" '.cn_info.listener_info.status' "RES_STATUS_OK" \
		"inspect-cn listener_info status"
	assert_field "$out" '.cn_info.listener_info.res_name' "listener_info" \
		"inspect-cn listener_info res_name"

	# -------------------------------------------------------------------
	stage 5 "set-dn-disabled / set-cn-disabled: capacity key, no rev, no-op"
	# -------------------------------------------------------------------
	addr=$(dn_addr 3)
	out=$(gw set-dn-disabled --addr "$addr" --rev 2 --disabled)
	assert_field "$out" '.dn_id' "4" "set-dn-disabled reply dn_id"
	# `disabled` gates CP scheduling only (architecture.md, Disk nodes) — the
	# allocator's index goes away, the record says so, and NO revision is
	# bumped, because no agent has to be told and the sides the node hosts
	# keep running.
	assert_field "$(dn_json "$addr")" '.disabled' "true" "$addr disabled true"
	assert_eq "$(smoke_cap_cnt dn_capacity "$addr")" 0 \
		"$addr dn_capacity key gone while disabled"
	assert_eq "$(key_count dn_capacity)" "3" "dn_capacity keys while dn3 is disabled"
	assert_eq "$(dn_rev_of "$addr")" "2" "$addr dn_rev unchanged by the disable"
	# GW6: re-sending the state the node already has writes NOTHING and
	# bumps nothing, but the token is still checked first — hence OK, and
	# hence a store revision that must not move.
	assert_no_write "idempotent set-dn-disabled" \
		gw set-dn-disabled --addr "$addr" --rev 2 --disabled
	assert_eq "$(dn_rev_of "$addr")" "2" "$addr dn_rev after the idempotent repeat"
	# Go's flag package never consumes the next argument for a bool, so
	# re-enabling is the `=` form and never `--disabled false`.
	out=$(gw set-dn-disabled --addr "$addr" --rev 2 --disabled=false)
	assert_field "$out" '.dn_id' "4" "re-enable reply dn_id"
	assert_field "$(dn_json "$addr")" '.disabled' "false" "$addr disabled false"
	assert_eq "$(smoke_cap_cnt dn_capacity "$addr")" 1 \
		"$addr dn_capacity key back after re-enabling"
	assert_eq "$(smoke_cap_free dn_capacity "$addr")" "$DN_EXTENTS" \
		"$addr dn_capacity free after re-enabling"
	assert_eq "$(key_count dn_capacity)" "4" "dn_capacity keys after re-enabling"
	assert_eq "$(dn_rev_of "$addr")" "2" "$addr dn_rev after the whole flip"
	# The CN mirror, once, on cn2 — reverted in full below, so which node
	# carries it constrains nothing later (stage 10 derives the cntlr-free CN).
	addr=$(cn_addr 2)
	out=$(gw set-cn-disabled --addr "$addr" --rev 1 --disabled)
	assert_field "$out" '.cn_id' "3" "set-cn-disabled reply cn_id"
	assert_field "$(cn_json "$addr")" '.disabled' "true" "$addr disabled true"
	assert_eq "$(smoke_cap_cnt cn_capacity "$addr")" 0 \
		"$addr cn_capacity key gone while disabled"
	assert_eq "$(cn_rev_of "$addr")" "1" "$addr cn_rev unchanged by the disable"
	assert_no_write "idempotent set-cn-disabled" \
		gw set-cn-disabled --addr "$addr" --rev 1 --disabled
	out=$(gw set-cn-disabled --addr "$addr" --rev 1 --disabled=false)
	assert_field "$(cn_json "$addr")" '.disabled' "false" "$addr disabled false"
	assert_eq "$(smoke_cap_cnt cn_capacity "$addr")" 1 \
		"$addr cn_capacity key back after re-enabling"
	assert_eq "$(key_count cn_capacity)" "3" "cn_capacity keys after re-enabling"
	assert_eq "$(cn_rev_of "$addr")" "1" "$addr cn_rev after the whole flip"

	# -------------------------------------------------------------------
	stage 6 "create-sp sp0: the whole write set and its accounting"
	# -------------------------------------------------------------------
	make_sp sp0
	verify_sp sp0
	local spOut spId
	spOut=$(sp_json sp0)
	spId=$(sp_id_of sp0)
	# The first SP of a fresh cluster draws id 1 (next_id starts at 1:
	# architecture.md, Globals: id allocation + shard buckets).
	assert_eq "$spId" "1" "sp0 sp_id"
	assert_eq "$SP_REV" "1" "sp0 SpRev starts at 1: it is created, not bumped"
	# The SP half of stage 1's conf probe (GW11): make_sp sends no bdev_conf
	# at all, so every member below was resolved at WRITE time, member-wise
	# from the ClusterConf stage 1 probed (architecture.md, Common
	# validation); the pool's one slice keeps the cluster's stripe unit
	# whole. A zero in any of them is what create-td (stage 9) and
	# grow-slice (stage 7) would refuse as an invalid stored conf instead of
	# re-defaulting.
	local spProbe spField spWant
	for spProbe in \
		".store_conf.cluster_size|$DEFAULT_CLUSTER" \
		'.store_conf.low_water_mark_pct|50' \
		".store_conf.md_ratio|$DEFAULT_MD_RATIO" \
		".store_conf.max_data_groups|$DEFAULT_MAX_DATA_GROUPS" \
		".stripe_conf.unit|$DEFAULT_STRIPE" \
		".redund_conf.redund_mirror.leg_cnt|$DEFAULT_LEGS" \
		".redund_conf.redund_mirror.region_size|$DEFAULT_REGION" \
		".lease_conf.lease_ms|$DEFAULT_LEASE_MS" \
		".lease_conf.deadline_ms|$DEFAULT_DEADLINE_MS" \
		".lease_conf.margin_ms|$DEFAULT_MARGIN_MS" \
		".lease_conf.hold_ms|$DEFAULT_HOLD_MS" \
		'.fill_rate_mib_s|0' ; do
		spField=${spProbe%%|*}
		spWant=${spProbe##*|}
		assert_eq "$(jq_of "$spOut" ".sp_conf.bdev_conf$spField")" "$spWant" \
			"sp0 SpConf.bdev_conf$spField is stored resolved (GW11)"
	done
	global=$(raw_key "$DNV_PREFIX sp_global $cidHex")
	assert_field "$global" '.next_id' "2" "SpGlobal next_id after one SP"
	assert_eq "$(jq_of "$global" '.shard_bucket | add')" "1" \
		"SpGlobal Σbucket after one SP"
	# The gateway's own read of the SP must deep-equal the ground truth. Both
	# drivers re-encode protojson through encoding/json, which sorts map keys,
	# so the two documents are comparable as text once ordered by a field.
	out=$(gw get-sp --sp sp0)
	assert_field "$out" '.sp_rev.revision' "1" "get-sp sp_rev"
	assert_eq "$(smoke_jq "$out" '.sp_conf | @json')" \
		"$(smoke_jq "$spOut" '.sp_conf | @json')" "get-sp SpConf deep-equals the store"
	assert_eq "$(smoke_jq "$out" '[.cntlr_list[]] | sort_by(.cntlid_slot) | @json')" \
		"$(smoke_jq "$spOut" '[.cntlrs[]] | sort_by(.cntlid_slot) | @json')" \
		"get-sp cntlr_list deep-equals the stored cntlrs"
	assert_eq "$(smoke_jq "$out" '[.slice_list[]] | sort_by(.slice_idx) | @json')" \
		"$(smoke_jq "$spOut" '[.slices[]] | sort_by(.slice_idx) | @json')" \
		"get-sp slice_list deep-equals the stored slices"
	# The metadata group's extents and the data group's make the footprint
	# (architecture.md, Per-operation allocation), mirrored over the legs of
	# each group, SP_EXT_COST DN extents on four distinct DNs.
	assert_eq "$(smoke_sp_footprint sp0)" "$SP_FOOTPRINT" "sp0 footprint"
	assert_eq "$(smoke_dn_free_sum)" "$((4 * DN_EXTENTS - SP_EXT_COST))" \
		"Σ DN free after create-sp"
	for i in 0 1 2 3; do
		# Every DN carries exactly one side of this SP and is charged that
		# side's group; the ledger bumped each DnRev once, 2 -> 3
		# (architecture.md, Revision keys and the sync fan-out).
		addr=$(dn_addr "$i")
		assert_eq "$(smoke_dn_sides sp0 "$addr")" "1" "$addr hosts one side of sp0"
		smoke_check_dn sp0 "$addr" 3
	done
	assert_eq "$(key_count dn_capacity)" "4" "dn_capacity keys after create-sp"
	for i in 0 1 2; do
		# Two CNs took a cntlr and reserved the whole footprint (CN_EXTENTS
		# less SP_FOOTPRINT, CnRev 1 -> 2); the third was never touched, so
		# it stays at 1.
		addr=$(cn_addr "$i")
		want=1
		[ "$(smoke_cn_cntlrs sp0 "$addr")" = 0 ] || want=2
		smoke_check_cn sp0 "$addr" "$want"
	done
	assert_eq "$(smoke_jq "$spOut" '[.cntlrs[] | .addr_port] | unique | length')" \
		"$SP_CNTLR_CNT" "sp0 cntlrs are on distinct CNs"
	# The first preference of architecture.md, Per-operation allocation,
	# CreateStoragePool — DNs: the CN scan runs first, and every group's DN
	# scan keeps the first primary's location out at tier 1. CN i and DN i
	# share rack<i>, and sp0's one slice needs all four DNs, so the
	# primary's rack holds exactly one leg of sp0: the meta group, scanned
	# first, finds two other racks with room, and the data group, which
	# tier 1 then leaves one short, takes the primary's rack at tier 2.
	# Without the preference the meta group takes that rack half the time.
	local primAddr primRack primDn
	primAddr=$(sp_primary_cntlr sp0)
	primAddr=${primAddr##* }
	primRack=""
	for i in 0 1 2; do
		if [ "$(cn_addr "$i")" = "$primAddr" ]; then
			primRack=$i
		fi
	done
	[ -n "$primRack" ] ||
		die "stage 6: the primary's CN $primAddr is none of the three CNs"
	primDn=$(dn_addr "$primRack")
	assert_eq "$(smoke_jq "$spOut" '
		[ .slices[] | .meta_grp_list[]? | .leg_list[]? | .side_list[]?
		  | select(.addr_port == $a) ] | length' --arg a "$primDn")" "0" \
		"sp0: no meta group leg in the primary's $(cn_loc "$primRack")"
	assert_eq "$(smoke_jq "$spOut" '
		[ .slices[] | .data_grp_list[]? | .leg_list[]? | .side_list[]?
		  | select(.addr_port == $a) ] | length' --arg a "$primDn")" "1" \
		"sp0: one data group leg in the primary's $(cn_loc "$primRack")"
	# The reverse lookup of architecture.md, Storage pools: an id with no
	# sp_id_to_name key is simply left out of the map, so absence IS the answer
	# "no such sp_id".
	out=$(gw find-sp-names --ids 1,99)
	assert_eq "$(jq_of "$out" '.sp_id_to_name | length')" "1" \
		"find-sp-names returns only the live id"
	assert_field "$out" '.sp_id_to_name["1"]' "sp0" "find-sp-names maps 1 to sp0"

	# -------------------------------------------------------------------
	stage 7 "grow-slice: a data group of the slice's first data group's sizes"
	# -------------------------------------------------------------------
	# A slice's metadata region never grows; a grow appends a data group of
	# the slice's first data group's extents and data size, whatever
	# ext_cnt the request states, as the store was created to grow by
	# (architecture.md, GrowSlice).
	local slice grpId spRevBefore grpAddrs poolCost
	slice=$(sp_first_slice sp0)
	local -a beforeRev=()
	spRevBefore=$SP_REV
	for i in 0 1 2 3; do beforeRev[i]=$(dn_rev_of "$(dn_addr "$i")"); done
	out=$(gw grow-slice --sp sp0 --rev "$SP_REV" --slice "$slice" --ext 1)
	refresh_rev sp0
	assert_field "$out" '.slice_id' "$slice" "grow-slice echoes the slice"
	grpId=$(jq_of "$out" '.grp_id')
	assert_ne "$grpId" "0" "grow-slice grp_id"
	# model.GrowSlice bumps SpRev itself, once, in the same transaction as the
	# write; the handler adds none of its own.
	assert_eq "$SP_REV" "$((spRevBefore + 1))" \
		"the data grow bumps SpRev exactly once"
	assert_eq "$(smoke_jq "$(sp_json sp0)" \
		'[.slices[] | .data_grp_list[]] | length')" "2" "sp0 data group count"
	assert_eq "$(smoke_jq "$(sp_json sp0)" \
		'[.slices[] | .meta_grp_list[]] | length')" "1" \
		"sp0 keeps its one metadata group"
	assert_eq "$(smoke_grp_field sp0 "$grpId" ext_cnt)" "$SP_INIT_EXT" \
		"the new data group takes the first data group's extents"
	assert_eq "$(smoke_grp_field sp0 "$grpId" data_size)" "$DATA_SIZE" \
		"the new data group takes the first data group's data size"
	assert_eq "$(smoke_grp_field sp0 "$grpId" created)" "false" \
		"the new data group's mirror is not created yet"
	assert_ne "$(smoke_grp_field sp0 "$grpId" grow_epoch)" "0" \
		"the grow stamps the group's grow_epoch"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '[ .slices[] | .data_grp_list[]
		| select(.grp_id == $g) | .leg_list[] ] | length' --arg g "$grpId")" \
		"$DEFAULT_LEGS" "the new data group has the pool's leg count"
	grpAddrs=$(smoke_grp_addrs sp0 "$grpId")
	assert_eq "$(printf '%s\n' "$grpAddrs" | wc -l | tr -d ' ')" \
		"$DEFAULT_LEGS" "the new data group's legs are on distinct DNs"
	# architecture.md, Per-operation allocation: only the DNs the NEW group
	# landed on were charged, so only their DnRev moved — the ledger bumps once
	# per node it touched (architecture.md, Revision keys and the sync fan-out).
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		want=${beforeRev[i]}
		if printf '%s\n' "$grpAddrs" | grep -qx "$addr"; then
			want=$((want + 1))
		fi
		smoke_check_dn sp0 "$addr" "$want"
	done
	# What sp0's groups charge the DNs from here on, until the drain.
	poolCost=$((SP_EXT_COST + SP_INIT_EXT * DEFAULT_LEGS))
	assert_eq "$(smoke_dn_free_sum)" "$((4 * DN_EXTENTS - poolCost))" \
		"Σ DN free after the grow"
	# Every cntlr's CN is charged the new group too (architecture.md,
	# GrowSlice), so the footprint the CN reserves tracks the current
	# geometry.
	assert_eq "$(smoke_sp_footprint sp0)" "$((SP_FOOTPRINT + SP_INIT_EXT))" \
		"sp0 footprint after the grow"
	for i in 0 1 2; do
		addr=$(cn_addr "$i")
		want=1
		[ "$(smoke_cn_cntlrs sp0 "$addr")" = 0 ] || want=3
		smoke_check_cn sp0 "$addr" "$want"
	done

	# -------------------------------------------------------------------
	stage 8 "set-sp-level there and back, set-cntlid-slots: one bump each"
	# -------------------------------------------------------------------
	spRevBefore=$SP_REV
	out=$(gw set-sp-level --sp sp0 --rev "$SP_REV" --level READONLY)
	refresh_rev sp0
	assert_field "$out" '.sp_id' "$spId" "set-sp-level reply sp_id"
	assert_field "$(sp_json sp0)" '.sp_conf.sp_level' "SP_LEVEL_READONLY" \
		"sp0 sp_level READONLY"
	# The level is not applied here in any sense (architecture.md, SpLevel) —
	# the bump IS the mechanism, so exactly one is owed per call.
	assert_eq "$SP_REV" "$((spRevBefore + 1))" \
		"set-sp-level READONLY bumps SpRev exactly once"
	out=$(gw set-sp-level --sp sp0 --rev "$SP_REV" --level READWRITE)
	refresh_rev sp0
	assert_field "$(sp_json sp0)" '.sp_conf.sp_level' "SP_LEVEL_READWRITE" \
		"sp0 sp_level back to READWRITE"
	assert_eq "$SP_REV" "$((spRevBefore + 2))" \
		"set-sp-level READWRITE bumps SpRev exactly once"
	# Slot 2 is added because step 10 creates a third cntlr on it; slots 0 and
	# 1 stay because sp0's two cntlrs name them (architecture.md, cntlid
	# slots).
	out=$(gw set-cntlid-slots --sp sp0 --rev "$SP_REV" --slots 0,1,2)
	refresh_rev sp0
	assert_field "$out" '.sp_id' "$spId" "set-cntlid-slots reply sp_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.cntlid_slot_list | @json')" \
		"[0,1,2]" "sp0 cntlid_slot_list"
	assert_eq "$SP_REV" "$((spRevBefore + 3))" \
		"set-cntlid-slots bumps SpRev exactly once"

	# -------------------------------------------------------------------
	stage 9 "create-td t0, the snapshot gate, the worker flip, then t1"
	# -------------------------------------------------------------------
	spRevBefore=$SP_REV
	out=$(gw create-td --sp sp0 --rev "$SP_REV" --name t0 --size "$TD_SIZE")
	refresh_rev sp0
	assert_eq "$SP_REV" "$((spRevBefore + 1))" \
		"create-td bumps SpRev exactly once"
	local t0Id
	t0Id=$(jq_of "$out" '.td_id')
	assert_ne "$t0Id" "0" "create-td t0 td_id"
	assert_eq "$(smoke_td_field sp0 t0 td_id)" "$t0Id" "t0 td_id in the store"
	assert_eq "$(smoke_td_field sp0 t0 origin_td_id)" "0" \
		"t0 origin_td_id (no origin)"
	assert_eq "$(smoke_td_field sp0 t0 size)" "$TD_SIZE" "t0 size"
	# The gateway always writes created false (architecture.md, Thin devices);
	# only the sp-worker flips it, once the primary has reported its volume's
	# lvol OK in every slice.
	assert_eq "$(smoke_td_field sp0 t0 created)" "false" "t0 created"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.td_name_list | @json')" \
		'["t0"]' "sp0 td_name_list"
	# The snapshot gate. architecture.md, Thin devices, requires it to write
	# LITERALLY nothing — no key, no next_id consumed, no bump — because ids
	# are never reused and a consumed one would be visible for ever.
	local beforeNextId
	beforeNextId=$(smoke_jq "$(sp_json sp0)" '.sp_conf.next_id')
	assert_no_write "snapshot of an origin that is not created yet" \
		gwx FAILED_PRECONDITION create-td --sp sp0 --rev "$SP_REV" \
		--name t1 --ori t0
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.next_id')" \
		"$beforeNextId" "next_id after the refused snapshot"
	assert_eq "$(sp_rev_of sp0)" "$SP_REV" "SpRev after the refused snapshot"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.tds | keys | @json')" '["t0"]' \
		"no t1 key after the refused snapshot"
	# Playing the worker, at exactly the step the precondition demands it
	# (Integration test plan, The etcd verification, `workerctl`). The flip
	# goes through model.FlipCreated, so it also bumps SpRev — which the
	# cached token has to be refreshed from.
	spRevBefore=$SP_REV
	out=$(wctl set-created --sp sp0 --name t0)
	assert_field "$out" '.flipped' "true" "set-created flipped t0"
	refresh_rev sp0
	assert_eq "$(smoke_td_field sp0 t0 created)" "true" "t0 created after the flip"
	assert_eq "$SP_REV" "$((spRevBefore + 1))" \
		"the created flip bumps SpRev exactly once"
	# The flip's own reply carries the new SpRev, so the token the script now
	# caches and the one the flip left behind must be the same number.
	assert_field "$out" '.sp_rev' "$SP_REV" \
		"set-created reports the SpRev the refresh read back"
	out=$(gw create-td --sp sp0 --rev "$SP_REV" --name t1 --ori t0)
	refresh_rev sp0
	local t1Id
	t1Id=$(jq_of "$out" '.td_id')
	# GW17: a snapshot names its origin by td_id and inherits its size.
	assert_eq "$(smoke_td_field sp0 t1 origin_td_id)" "$t0Id" \
		"t1 origin_td_id is t0's td_id"
	assert_eq "$(smoke_td_field sp0 t1 size)" "$TD_SIZE" "t1 inherits t0's size"
	assert_eq "$(smoke_td_field sp0 t1 created)" "false" "t1 created"
	out=$(gw list-tds --sp sp0)
	assert_eq "$(jq_of "$out" '.name_to_td | keys | @json')" '["t0","t1"]' \
		"list-tds names"
	assert_field "$out" '.name_to_td.t0.created' "true" "list-tds t0 created"
	assert_field "$out" '.name_to_td.t1.created' "false" "list-tds t1 created"
	assert_field "$out" '.name_to_td.t1.td_id' "$t1Id" "list-tds t1 td_id"

	# -------------------------------------------------------------------
	stage 10 "create-ss, its CdcEntry, and the cntlr lifecycle behind it"
	# -------------------------------------------------------------------
	out=$(gw create-ss --sp sp0 --rev "$SP_REV" --nqn "$nqn" --hosts "$host0")
	refresh_rev sp0
	local ssId
	ssId=$(jq_of "$out" '.ss_id')
	assert_ne "$ssId" "0" "create-ss ss_id"
	local ss
	ss=$(smoke_jq "$(sp_json sp0)" '.subsystems[$n] | @json' --arg n "$nqn")
	# [D2]: (serial, model) is what a host identifies the device by, so the
	# serial is derived from the ss_id that outlives every cntlr.
	assert_field "$ss" '.serial' "$(printf '%016x' "$ssId")" \
		"subsystem serial is %016x(ss_id)"
	# The model is common.NvmeModel, typed out because a host sees it: a
	# build that changes the constant fails here.
	assert_field "$ss" '.model' "dnv" "subsystem model"
	assert_eq "$(smoke_jq "$ss" '.ns_list | length')" "0" "subsystem ns_list"
	assert_eq "$(smoke_jq "$ss" '.allowed_hosts | @json')" "[\"$host0\"]" \
		"subsystem allowed_hosts"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.nqn_list | @json')" \
		"[\"$nqn\"]" "sp0 nqn_list"
	# The CdcEntry IS desired state (architecture.md, Subsystems, namespaces) —
	# it lists the transports of the cntlrs the listing rule lists, every
	# enabled cntlr that is the primary or has a zero err_epoch
	# (architecture.md [D18]), and dnv-cdc serves the discovery log from it.
	# No worker runs in this suite and the suite writes no err_epoch itself
	# (Integration test plan, The etcd verification, `workerctl`), so every
	# err_epoch stays zero and the rule lists exactly the enabled cntlrs;
	# smoke_listed_svcids spells the whole rule all the same.
	local cdcKey cdc
	cdcKey="$DNV_PREFIX cdc $cidHex $(printf '%02x' "$(sp_shard sp0)")"
	cdcKey="$cdcKey $(printf '%016x' "$spId") $(printf '%016x' "$ssId")"
	cdc=$(raw_key "$cdcKey")
	assert_field "$cdc" '.nqn' "$nqn" "CdcEntry nqn"
	assert_eq "$(jq_of "$cdc" '.allowed_hosts | @json')" "[\"$host0\"]" \
		"CdcEntry allowed_hosts"
	assert_eq "$(jq_of "$cdc" '[.nvme_tr_conf_list[].tr_svc_id] | sort | @json')" \
		"$(smoke_listed_svcids sp0)" \
		"CdcEntry carries the transports of both listed cntlrs"
	assert_eq "$(key_count cdc)" "1" "one cdc key per subsystem"
	# The host list is stored TWICE on purpose and both copies move together:
	# the subsystem's admitted hosts come from the Subsystem, the discovery
	# filter from the CdcEntry.
	out=$(gw set-ss-hosts --sp sp0 --rev "$SP_REV" --nqn "$nqn" \
		--hosts "$host0,$host1")
	refresh_rev sp0
	assert_field "$out" '.ss_id' "$ssId" "set-ss-hosts reply ss_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" \
		'.subsystems[$n].allowed_hosts | @json' --arg n "$nqn")" \
		"[\"$host0\",\"$host1\"]" "subsystem allowed_hosts after set-ss-hosts"
	cdc=$(raw_key "$cdcKey")
	assert_eq "$(jq_of "$cdc" '.allowed_hosts | @json')" \
		"[\"$host0\",\"$host1\"]" "CdcEntry allowed_hosts after set-ss-hosts"
	# UpdateSubsystemHosts also sets the entry's transport list, by the
	# listing rule (architecture.md [D18]), so the list is read back here as
	# well: the create-cntlr below sets every entry's list again and would
	# hide a wrong one. The count is fixed here, apart from
	# smoke_listed_svcids, so a wrong selector cannot agree with a wrong list.
	assert_eq "$(jq_of "$cdc" '.nvme_tr_conf_list | length')" "2" \
		"CdcEntry transport count after set-ss-hosts"
	assert_eq "$(jq_of "$cdc" '[.nvme_tr_conf_list[].tr_svc_id] | sort | @json')" \
		"$(smoke_listed_svcids sp0)" "CdcEntry transports after set-ss-hosts"
	# A third cntlr on the one CN that carries none, in the slot step 8 added.
	#
	# Which CN that is cannot be hardcoded: the allocator picks the SP's two
	# original cntlrs at RANDOM out of the three (architecture.md,
	# Per-operation allocation), so the free one is whichever the
	# allocator did not take. It is computed here from the SP's own stored
	# cntlrs — which is also what makes the assertion below meaningful, since
	# architecture.md, Finding CN candidates, is exactly the rule that two
	# cntlrs of one SP never share a CN.
	local freeCn used
	used=$(smoke_jq "$(sp_json sp0)" '[.cntlrs[].addr_port] | @json')
	freeCn=""
	for i in 0 1 2; do
		if ! printf '%s' "$used" | grep -Fq "\"$(cn_addr "$i")\""; then
			freeCn=$(cn_addr "$i")
		fi
	done
	assert_ne "$freeCn" "" "one of the three CNs carries no cntlr of sp0"
	out=$(gw create-cntlr --sp sp0 --rev "$SP_REV" --slot 2)
	refresh_rev sp0
	local newCntlr
	newCntlr=$(jq_of "$out" '.cntlr_id')
	assert_ne "$newCntlr" "0" "create-cntlr cntlr_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.cntlr_id_list | length')" \
		"3" "sp0 cntlr count after create-cntlr"
	local newCntlrJson
	newCntlrJson=$(smoke_jq "$(sp_json sp0)" '.cntlrs[$c] | @json' \
		--arg c "$(printf '%016x' "$newCntlr")")
	# A new cntlr is a standby, enabled from birth (architecture.md, Cntlrs),
	# and its err_epoch is zero — which is what lists its CN in the CdcEntry
	# below (architecture.md [D18]).
	assert_field "$newCntlrJson" '.primary' "false" "the new cntlr is a standby"
	assert_field "$newCntlrJson" '.disabled' "false" "the new cntlr is enabled"
	assert_field "$newCntlrJson" '.err_epoch' "0" \
		"the new cntlr starts with a zero err_epoch"
	assert_field "$newCntlrJson" '.cntlid_slot' "2" "the new cntlr's cntlid_slot"
	assert_field "$newCntlrJson" '.addr_port' "$freeCn" \
		"the new cntlr landed on the CN carrying none"
	assert_eq "$(jq_of "$(raw_key "$cdcKey")" '.nvme_tr_conf_list | length')" \
		"3" "CdcEntry gained the new cntlr's transport"
	smoke_check_cn sp0 "$freeCn" 2
	# A disabled cntlr leaves primary eligibility, so a disable takes its
	# CN out of the discovery records at once (architecture.md [D18]).
	out=$(gw set-cntlr-enabled --sp sp0 --rev "$SP_REV" --id "$newCntlr" \
		--enabled=false)
	refresh_rev sp0
	assert_field "$out" '.enabled' "false" "set-cntlr-enabled reply"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.cntlrs[$c].disabled' \
		--arg c "$(printf '%016x' "$newCntlr")")" "true" "the cntlr is disabled"
	assert_eq "$(jq_of "$(raw_key "$cdcKey")" '.nvme_tr_conf_list | length')" \
		"2" "CdcEntry dropped the disabled cntlr's transport"
	# A host-list write while a cntlr is disabled is what tells the listing
	# rule apart from a list of every cntlr: UpdateSubsystemHosts must leave
	# the disabled one out (architecture.md [D18]). The hosts are sent
	# unchanged, so only the transport list is under test.
	out=$(gw set-ss-hosts --sp sp0 --rev "$SP_REV" --nqn "$nqn" \
		--hosts "$host0,$host1")
	refresh_rev sp0
	assert_field "$out" '.ss_id' "$ssId" \
		"set-ss-hosts reply ss_id, with a cntlr disabled"
	cdc=$(raw_key "$cdcKey")
	assert_eq "$(jq_of "$cdc" '.nvme_tr_conf_list | length')" "2" \
		"set-ss-hosts with a cntlr disabled: CdcEntry transport count"
	assert_eq "$(jq_of "$cdc" '[.nvme_tr_conf_list[].tr_svc_id] | sort | @json')" \
		"$(smoke_listed_svcids sp0)" \
		"set-ss-hosts with a cntlr disabled leaves its transport out"
	# An enable lists a standby again at once only when its err_epoch is zero
	# (architecture.md [D18]); this one's is, as no worker runs here and the
	# suite writes no err_epoch.
	out=$(gw set-cntlr-enabled --sp sp0 --rev "$SP_REV" --id "$newCntlr" --enabled)
	refresh_rev sp0
	assert_eq "$(jq_of "$(raw_key "$cdcKey")" '.nvme_tr_conf_list | length')" \
		"3" "CdcEntry regained the transport on re-enabling"
	# DeleteCntlr refuses an enabled cntlr (disable first, so the failover has
	# already happened by the time the record disappears), so the delete needs
	# one more disable.
	gw set-cntlr-enabled --sp sp0 --rev "$SP_REV" --id "$newCntlr" --enabled=false
	refresh_rev sp0
	out=$(gw delete-cntlr --sp sp0 --rev "$SP_REV" --id "$newCntlr")
	refresh_rev sp0
	assert_field "$out" '.cntlr_id' "$newCntlr" "delete-cntlr reply cntlr_id"
	# "Clean reversal": every item CreateCntlr wrote is gone again — the id,
	# the key, the CN's pointer and footprint, the CdcEntry transport.
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.cntlr_id_list | length')" \
		"2" "sp0 cntlr count after delete-cntlr"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.cntlrs | keys | length')" "2" \
		"sp0 cntlr keys after delete-cntlr"
	assert_eq "$(jq_of "$(raw_key "$cdcKey")" '.nvme_tr_conf_list | length')" \
		"2" "CdcEntry after delete-cntlr"
	smoke_check_cn sp0 "$freeCn" 3
	out=$(gw list-sss --sp sp0)
	assert_eq "$(jq_of "$out" '.nqn_to_subsystem | keys | @json')" "[\"$nqn\"]" \
		"list-sss names"
	assert_field "$out" ".nqn_to_subsystem[\"$nqn\"].serial" \
		"$(printf '%016x' "$ssId")" "list-sss serial"

	# -------------------------------------------------------------------
	stage 11 "create-ns: minted identities, the duplicate idx, dev and suspend"
	# -------------------------------------------------------------------
	out=$(gw create-ns --sp sp0 --rev "$SP_REV" --nqn "$nqn" --idx 1 --td t0)
	refresh_rev sp0
	local nsId ns
	nsId=$(jq_of "$out" '.ns_id')
	assert_ne "$nsId" "0" "create-ns ns_id"
	ns=$(smoke_ns sp0 "$nqn" 1)
	assert_field "$ns" '.ns_id' "$nsId" "namespace ns_id"
	assert_field "$ns" '.ns_idx' "1" "namespace ns_idx"
	assert_field "$ns" '.td_id' "$t0Id" "namespace td_id is t0's"
	assert_field "$ns" '.suspended' "false" "namespace suspended"
	# CreateNamespace's Defaults (architecture.md, Subsystems, namespaces): an
	# empty dev_uuid/dev_nguid asks the gateway to mint one, and only the
	# canonical forms validateDevIdentity accepts may be stored — a generated
	# identity must be indistinguishable from a supplied one.
	assert_eq "$(smoke_jq "$ns" \
		'.dev_uuid | test("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")')" \
		"true" "the minted dev_uuid is a canonical RFC 4122 v4 uuid"
	assert_eq "$(smoke_jq "$ns" '.dev_nguid | test("^[0-9a-f]{32}$")')" "true" \
		"the minted dev_nguid is 32 lower-case hex characters"
	# A namespace is a FIELD of its subsystem, not a key (architecture.md,
	# Subsystems, namespaces), so a reused ns_idx is INVALID_ARGUMENT and never
	# ALREADY_EXISTS.
	assert_no_write "create-ns with an ns_idx the subsystem already uses" \
		gwx INVALID_ARGUMENT create-ns --sp sp0 --rev "$SP_REV" \
		--nqn "$nqn" --idx 1 --td t0
	out=$(gw set-ns-dev --sp sp0 --rev "$SP_REV" --nqn "$nqn" --idx 1 --td t1)
	refresh_rev sp0
	assert_field "$out" '.ns_id' "$nsId" "set-ns-dev reply ns_id"
	assert_field "$(smoke_ns sp0 "$nqn" 1)" '.td_id' "$t1Id" \
		"the namespace now exports t1"
	out=$(gw set-ns-suspended --sp sp0 --rev "$SP_REV" --nqn "$nqn" --idx 1 \
		--suspended)
	refresh_rev sp0
	assert_field "$out" '.ns_id' "$nsId" "set-ns-suspended reply ns_id"
	assert_field "$(smoke_ns sp0 "$nqn" 1)" '.suspended' "true" \
		"the namespace is retired"
	out=$(gw list-sss --sp sp0)
	assert_field "$out" ".nqn_to_subsystem[\"$nqn\"].ns_list[0].suspended" "true" \
		"list-sss shows the retired namespace"
	assert_field "$out" ".nqn_to_subsystem[\"$nqn\"].ns_list[0].td_id" "$t1Id" \
		"list-sss shows the repointed td"

	# -------------------------------------------------------------------
	stage 12 "create-xfer x0, its hosts, the abort path and the finalize path"
	# -------------------------------------------------------------------
	out=$(gw create-xfer --sp sp0 --rev "$SP_REV" --name x0 \
		--ori-nqn "$nqn" --ori-idx 1 --hosts "$host2")
	refresh_rev sp0
	local xferId xfer
	xferId=$(jq_of "$out" '.xfer_id')
	assert_ne "$xferId" "0" "create-xfer xfer_id"
	xfer=$(smoke_jq "$(sp_json sp0)" '.xfers.x0 | @json')
	assert_field "$xfer" '.xfer_id' "$xferId" "transfer xfer_id"
	assert_field "$xfer" '.ori_nqn' "$nqn" "transfer ori_nqn"
	assert_field "$xfer" '.ori_ns_idx' "1" "transfer ori_ns_idx"
	assert_field "$xfer" '.auto_suspend' "false" "transfer auto_suspend"
	assert_eq "$(smoke_jq "$xfer" '.allowed_hosts | @json')" "[\"$host2\"]" \
		"transfer allowed_hosts"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.xfer_name_list | @json')" \
		'["x0"]' "sp0 xfer_name_list"
	# The xfer subsystem is reached out of band, never advertised (gateway.md,
	# Transfers), so no CdcEntry appears for it.
	assert_eq "$(key_count cdc)" "1" "no CdcEntry is written for a transfer"
	out=$(gw get-xfer --sp sp0 --name x0)
	assert_field "$out" '.xfer.xfer_id' "$xferId" "get-xfer xfer_id"
	assert_eq "$(jq_of "$out" '.xfer.allowed_hosts | @json')" "[\"$host2\"]" \
		"get-xfer allowed_hosts"
	out=$(gw set-xfer-hosts --sp sp0 --rev "$SP_REV" --name x0 \
		--hosts "$host2,$host3")
	refresh_rev sp0
	assert_field "$out" '.xfer_id' "$xferId" "set-xfer-hosts reply xfer_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.xfers.x0.allowed_hosts | @json')" \
		"[\"$host2\",\"$host3\"]" "transfer allowed_hosts after the update"
	# While the transfer lives its origin is the transfer's (architecture.md,
	# Transfers): every cntlr builds its xfer stack from it, so the origin's
	# delete and its repoint are refused, with no write.
	assert_no_write "delete-ns of a live transfer's origin" \
		gwx FAILED_PRECONDITION delete-ns --sp sp0 --rev "$SP_REV" \
		--nqn "$nqn" --idx 1
	assert_no_write "set-ns-dev of a live transfer's origin" \
		gwx FAILED_PRECONDITION set-ns-dev --sp sp0 --rev "$SP_REV" \
		--nqn "$nqn" --idx 1 --td t0
	# The abort path leaves the origin EXACTLY as it is, so the next syncup
	# resumes it (architecture.md, Transfer + clone = cross-SP live migration):
	# the whole namespace record must be byte-identical.
	# An empty record would make that comparison vacuous.
	local nsBefore
	nsBefore=$(smoke_ns sp0 "$nqn" 1)
	[ -n "$nsBefore" ] || die "sp0 lists no namespace 1 of $nqn to compare"
	out=$(gw delete-xfer --sp sp0 --rev "$SP_REV" --name x0 --force)
	refresh_rev sp0
	assert_field "$out" '.xfer_id' "$xferId" "delete-xfer --force reply xfer_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.xfers | keys | length')" "0" \
		"the transfer is gone after the abort"
	assert_eq "$(smoke_ns sp0 "$nqn" 1)" "$nsBefore" \
		"the abort path leaves the origin namespace untouched"
	out=$(gw create-xfer --sp sp0 --rev "$SP_REV" --name x0 \
		--ori-nqn "$nqn" --ori-idx 1 --hosts "$host2")
	refresh_rev sp0
	xferId=$(jq_of "$out" '.xfer_id')
	# Step 11 already retired the namespace, so the finalize below could only
	# be asserted as a tautology. Resuming it first is what makes the flip the
	# finalize owes OBSERVABLE — and resuming a namespace is exactly what the
	# abort path above would have left the operator to do.
	gw set-ns-suspended --sp sp0 --rev "$SP_REV" --nqn "$nqn" --idx 1 \
		--suspended=false
	refresh_rev sp0
	assert_field "$(smoke_ns sp0 "$nqn" 1)" '.suspended' "false" \
		"the origin namespace is live again before the finalize"
	# While x0 exports t1, no clone may fill t1 under that export
	# (architecture.md, Clones).
	assert_no_write "create-clone into the volume a live transfer exports" \
		gwx FAILED_PRECONDITION create-clone --sp sp0 --rev "$SP_REV" \
		--name clx --dst-td t1 --src-nqn "$srcNqn" --src-idx 1 \
		--src-slices 1 --src-stripe "$DEFAULT_STRIPE" \
		--src-cluster "$DEFAULT_CLUSTER"
	out=$(gw delete-xfer --sp sp0 --rev "$SP_REV" --name x0)
	refresh_rev sp0
	assert_field "$out" '.xfer_id' "$xferId" "delete-xfer reply xfer_id"
	# The finalize suspends the origin in the SAME transaction that removes
	# the record (architecture.md, Transfers), which is what closes the window
	# in which a syncup would resume a source the destination is already
	# serving.
	assert_field "$(smoke_ns sp0 "$nqn" 1)" '.suspended' "true" \
		"the finalize path retired the origin namespace"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.xfer_name_list | length')" \
		"0" "sp0 xfer_name_list after the finalize"

	# -------------------------------------------------------------------
	stage 13 "create-clone cl0 at the geometry bounds, its bitmap, its delete"
	# -------------------------------------------------------------------
	# The source geometry at its bounds (validateCloneGeometry):
	# MaxSliceCntPerSp slices, whose stripe row, the unit times the slice
	# count, may reach MaxNvmeTcpCmdBytes and no further (architecture.md,
	# Common validation). The slice bound is the source's own, independent
	# of sp0's SP_SLICE_CNT, and the store cluster is the default. The
	# widest unit whose row fits is CLONE_SRC_STRIPE; twice it at this
	# slice count is refused first, before any read, and writes nothing.
	assert_no_write "create-clone of a source stripe row over the bound" \
		gwx INVALID_ARGUMENT create-clone --sp sp0 --rev "$SP_REV" \
		--name cl0 --dst-td t1 --src-nqn "$srcNqn" --src-idx 1 \
		--src-slices "$MAX_SLICE_CNT" \
		--src-stripe "$((CLONE_SRC_STRIPE * 2))" \
		--src-cluster "$DEFAULT_CLUSTER"

	# Every CN's CnRev and every DN's ledger first: a clone takes no extent
	# anywhere, its copy landing in its destination volume's clusters
	# (architecture.md, Clones; Per-operation allocation), so no node moves.
	local -a cnRevBefore=()
	for i in 0 1 2; do cnRevBefore[i]=$(cn_rev_of "$(cn_addr "$i")"); done
	local dnBefore
	dnBefore=$(smoke_dn_ledgers)
	out=$(gw create-clone --sp sp0 --rev "$SP_REV" --name cl0 --dst-td t1 \
		--src-nqn "$srcNqn" --src-idx 1 --src-slices "$MAX_SLICE_CNT" \
		--src-stripe "$CLONE_SRC_STRIPE" --src-cluster "$DEFAULT_CLUSTER")
	refresh_rev sp0
	local cloneId clone
	cloneId=$(jq_of "$out" '.clone_id')
	assert_ne "$cloneId" "0" "create-clone clone_id"
	clone=$(smoke_jq "$(sp_json sp0)" '.clones.cl0 | @json')
	assert_field "$clone" '.clone_id' "$cloneId" "clone clone_id"
	smoke_check_dn_moves "$dnBefore" "" 0 0 0 "after create-clone"
	smoke_check_cn_untouched sp0 "after create-clone" "${cnRevBefore[@]}"
	assert_field "$clone" '.dst_td_id' "$t1Id" "clone dst_td_id is t1's"
	assert_field "$clone" '.src_nqn' "$srcNqn" "clone src_nqn"
	assert_field "$clone" '.src_ns_idx' "1" "clone src_ns_idx"
	# While cl0 fills t1, no transfer may export t1's namespace: it would
	# export the clusters the clone has not copied yet (architecture.md,
	# Transfers).
	assert_no_write "create-xfer of a volume a clone fills" \
		gwx FAILED_PRECONDITION create-xfer --sp sp0 --rev "$SP_REV" \
		--name xc --ori-nqn "$nqn" --ori-idx 1 --hosts "$host2"
	assert_field "$clone" '.src_slice_cnt' "$MAX_SLICE_CNT" \
		"clone src_slice_cnt"
	assert_field "$clone" '.src_stripe_unit' "$CLONE_SRC_STRIPE" \
		"clone src_stripe_unit"
	assert_field "$clone" '.src_cluster_size' "$DEFAULT_CLUSTER" \
		"clone src_cluster_size"
	# The request named no hydrate_conf, and the record holds it resolved
	# on the write path (GW11).
	assert_field "$clone" '.hydrate_conf.batch > 0 and .hydrate_conf.pause_ms > 0' \
		"true" "clone hydrate_conf is stored resolved"
	assert_eq "$(smoke_jq "$clone" '.src_tr_conf_list | length')" "1" \
		"clone src_tr_conf_list"
	# A clone starts with no source bitmap at all (architecture.md, Clones);
	# the chunks are a pure optimization that may arrive at any time, and the
	# record carries no count of them.
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.clone_bm_idx.cl0 | @json')" \
		'[]' "the clone holds no chunk at creation"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.clone_name_list | @json')" \
		'["cl0"]' "sp0 clone_name_list"
	out=$(gw get-clone --sp sp0 --name cl0)
	assert_field "$out" '.clone.clone_id' "$cloneId" "get-clone clone_id"
	# A chunk is addressed by the PAIR (src_slice_idx, bm_idx): src_slice_idx
	# picks the source slice, bm_idx fixes the chunk's byte offset WITHIN that
	# one slice's bitmap and says nothing about any other slice (gateway.md,
	# Clones).
	#
	# The three appends below DISCRIMINATE that addressing rather than merely
	# exercising it. A second chunk of the SAME slice must make a SECOND key
	# — a key built from src_slice_idx alone would overwrite the first — and
	# the first chunk of a SECOND slice must make a THIRD, which a key built
	# from bm_idx alone would not. Three calls, three keys, none overwritten.
	out=$(gw append-clone-bm --sp sp0 --rev "$SP_REV" --name cl0 \
		--src-slice-idx 0 --bm-idx 0 --bm-hex ff00)
	refresh_rev sp0
	assert_field "$out" '.clone_id' "$cloneId" "append-clone-bm reply clone_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.clone_bm_idx.cl0 | @json')" \
		'["0:0"]' "the clone's stored chunk pairs after chunk (0, 0)"
	assert_eq "$(key_count clone_bitmap)" "1" "clone_bitmap keys"
	out=$(gw append-clone-bm --sp sp0 --rev "$SP_REV" --name cl0 \
		--src-slice-idx 0 --bm-idx 1 --bm-hex 0f)
	refresh_rev sp0
	assert_field "$out" '.clone_id' "$cloneId" \
		"append-clone-bm (0, 1) reply clone_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.clone_bm_idx.cl0 | @json')" \
		'["0:0","0:1"]' "a second chunk of the SAME slice is a second key"
	assert_eq "$(key_count clone_bitmap)" "2" "clone_bitmap keys, both slice 0"
	out=$(gw append-clone-bm --sp sp0 --rev "$SP_REV" --name cl0 \
		--src-slice-idx 2 --bm-idx 0 --bm-hex a5)
	refresh_rev sp0
	assert_field "$out" '.clone_id' "$cloneId" \
		"append-clone-bm (2, 0) reply clone_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.clone_bm_idx.cl0 | @json')" \
		'["0:0","0:1","2:0"]' \
		"the FIRST chunk of a SECOND slice is a third key"
	assert_eq "$(key_count clone_bitmap)" "3" "clone_bitmap keys, two slices"
	# A page that names its offset is placed (architecture.md, Clones): at the
	# chunk's length it appends, sent again after a lost answer it writes
	# nothing, and at any other offset it is refused, writing nothing.
	out=$(gw append-clone-bm --sp sp0 --rev "$SP_REV" --name cl0 \
		--src-slice-idx 2 --bm-idx 0 --offset 1 --bm-hex 5a)
	refresh_rev sp0
	assert_field "$out" '.clone_id' "$cloneId" \
		"append-clone-bm at offset 1 reply clone_id"
	assert_no_write "append-clone-bm of a page already stored" \
		gw append-clone-bm --sp sp0 --rev "$SP_REV" --name cl0 \
		--src-slice-idx 2 --bm-idx 0 --offset 1 --bm-hex 5a
	assert_no_write "append-clone-bm at an offset past the chunk's end" \
		gwx FAILED_PRECONDITION append-clone-bm --sp sp0 --rev "$SP_REV" \
		--name cl0 --src-slice-idx 2 --bm-idx 0 --offset 3 --bm-hex 5a
	assert_no_write "append-clone-bm of other bytes at a stored offset" \
		gwx FAILED_PRECONDITION append-clone-bm --sp sp0 --rev "$SP_REV" \
		--name cl0 --src-slice-idx 2 --bm-idx 0 --offset 1 --bm-hex 00
	assert_eq "$(key_count clone_bitmap)" "3" \
		"clone_bitmap keys after the placed pages"
	# The transport list is a REPLACEMENT, never a merge: a later pass must not
	# connect an address that is gone again (gateway/clone.go UpdateCloneTrConf).
	out=$(gw set-clone-tr --sp sp0 --rev "$SP_REV" --name cl0 \
		--src-tr-addr 127.0.0.2 --src-tr-svc-id 4421)
	refresh_rev sp0
	assert_field "$out" '.clone_id' "$cloneId" "set-clone-tr reply clone_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" \
		'.clones.cl0.src_tr_conf_list | length')" "1" \
		"clone src_tr_conf_list after the update"
	assert_eq "$(smoke_jq "$(sp_json sp0)" \
		'.clones.cl0.src_tr_conf_list[0].tr_addr')" "127.0.0.2" \
		"clone src_tr_conf tr_addr after the update"
	# --force skips the hydration proof (AG3; gateway.md, Clones), which is
	# how a clone whose source never existed is abandoned. The deciding STM
	# LATCHES instead of sweeping (gateway.md, Clones): it sets `deleting`,
	# RESUMES every namespace backed by the destination td (DeleteClone's
	# Action, architecture.md, Clones) — here the one step
	# 12's finalize retired — and returns. The resume rides the latch and not
	# the drain on purpose: deferred, the destination namespace would go dark
	# for the whole teardown.
	local latchRev
	out=$(gw delete-clone --sp sp0 --rev "$SP_REV" --name cl0 --force)
	refresh_rev sp0
	latchRev=$SP_REV
	assert_field "$out" '.clone_id' "$cloneId" "delete-clone reply clone_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.clones.cl0.deleting')" "true" \
		"cl0 deleting after delete-clone"
	assert_field "$(smoke_ns sp0 "$nqn" 1)" '.suspended' "false" \
		"the destination td's namespace was resumed by the LATCH"
	assert_eq "$(key_count clone)" "1" "the clone key survives the latch"
	assert_eq "$(key_count clone_bitmap)" "3" \
		"every chunk key survives the latch"
	# The latch moves no node either.
	smoke_check_cn_untouched sp0 "after the latch" "${cnRevBefore[@]}"
	smoke_check_dn_moves "$dnBefore" "" 0 0 0 "after the latch"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.clone_name_list | length')" \
		"1" "the name survives the latch (LoadSp iterates the list)"
	# CLD3: a repeat delete is an OK no-op — no bump AND no write at all,
	# forced or not. The store-revision bracket is the second witness: an
	# unchanged SpRev would also hold for a delete that rewrote the Clone key
	# with the same flag.
	assert_no_write "repeat delete-clone, unforced" \
		gw delete-clone --sp sp0 --rev "$SP_REV" --name cl0
	assert_no_write "repeat delete-clone, forced" \
		gw delete-clone --sp sp0 --rev "$SP_REV" --name cl0 --force
	refresh_rev sp0
	assert_eq "$SP_REV" "$latchRev" \
		"a repeat delete-clone must not bump SpRev"
	# CLD1: every other clone mutator refuses while it drains, and the name is
	# not reusable until the final STM.
	assert_no_write "append-clone-bm on a latched clone" \
		gwx FAILED_PRECONDITION append-clone-bm --sp sp0 --rev "$SP_REV" \
		--name cl0 --src-slice-idx 0 --bm-idx 3 --bm-hex ff
	assert_no_write "set-clone-tr on a latched clone" \
		gwx FAILED_PRECONDITION set-clone-tr --sp sp0 --rev "$SP_REV" \
		--name cl0 --src-tr-addr 127.0.0.3
	assert_no_write "create-clone of a latched name" \
		gwx ALREADY_EXISTS create-clone --sp sp0 --rev "$SP_REV" --name cl0 \
		--dst-td t1 --src-nqn "$srcNqn" --src-idx 1 \
		--src-slices "$MAX_SLICE_CNT" \
		--src-stripe "$CLONE_SRC_STRIPE" --src-cluster "$DEFAULT_CLUSTER"
	# The drain is the sp coordinator's, and this suite runs no worker: the
	# worker-role stand-in finishes it, exactly as `wctl drain-sp` does for the
	# sp drain. The REAL coordinator draining a real clone is the drain case
	# (dnv-worker.md, Integration test plan, Cases).
	out=$(wctl drain-clone --sp sp0 --name cl0)
	assert_eq "$(jq_of "$out" '.clone_deleted')" "true" \
		"the drain reached its final STM"
	assert_eq "$(jq_of "$out" '.chunk_cnt')" "3" \
		"the drain removed all three chunk keys"
	refresh_rev sp0
	# Exact, because this suite runs no worker: nothing but the drain moved
	# the revision since the latch.
	assert_eq "$SP_REV" "$((latchRev + 1))" \
		"SpRev after the drain: its final STM's one bump; its one batch bumped none (dnv-worker.md, CLD8, CLD12)"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.clones | keys | length')" "0" \
		"the clone record is gone"
	assert_eq "$(key_count clone)" "0" "clone keys after the drain"
	# The three keys — two of slice 0 and one of slice 2 — are ALL gone: a
	# drain that walked bm_idx alone would leave "2:0" orphaned behind.
	assert_eq "$(key_count clone_bitmap)" "0" \
		"the chunk keys of BOTH slices are gone after the drain"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.clone_name_list | length')" \
		"0" "sp0 clone_name_list after the drain"
	assert_field "$(smoke_ns sp0 "$nqn" 1)" '.suspended' "false" \
		"the destination td's namespace stays resumed"
	# The drain gives no node anything back, as the clone took nothing
	# (dnv-worker.md CLD9).
	smoke_check_cn_untouched sp0 "after the clone drain" "${cnRevBefore[@]}"
	smoke_check_dn_moves "$dnBefore" "" 0 0 0 "after the clone drain"

	# -------------------------------------------------------------------
	stage 14 "migration on the first data group: create, cancel, finish"
	# -------------------------------------------------------------------
	# A migration moves one leg to another disk node: a new leg on the
	# destination, which the primary's mirror takes in the old leg's place by
	# its replace (architecture.md, Migrations). The new leg lives in the
	# migration's record until the finish, outside the slices, so the DN
	# audit while it runs is smoke_check_dn_moves.
	local dataGrp srcSide srcLeg srcAddr srcIdx dstSide dstAddr newLeg grpExt
	local migrId migr
	dataGrp=$(sp_grp_id sp0 data 0)
	srcLeg=$(sp_leg_id sp0 data 0 0)
	srcSide=$(sp_side_id sp0 data 0 0)
	srcAddr=$(sp_side_addr sp0 data 0 0)
	grpExt=$(smoke_grp_field sp0 "$dataGrp" ext_cnt)
	srcIdx=$(smoke_jq "$(sp_json sp0)" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | .leg_list[]? | select(.leg_id == $l) | .leg_idx ][0]' \
		--arg l "$srcLeg")
	# CreateMigration's placement (architecture.md, Per-operation allocation)
	# seeds the destination scan's black list with every DN the group already
	# occupies, which is what keeps the migration out of the failure domain it
	# is meant to leave.
	local grpBlack
	grpBlack=$(smoke_grp_addrs sp0 "$dataGrp")
	# An empty set would make the black-list negative below vacuous.
	[ -n "$grpBlack" ] || die "sp0's data group $dataGrp lists no DN"
	dnBefore=$(smoke_dn_ledgers)
	out=$(gw create-migr --sp sp0 --rev "$SP_REV" --name m0 --src-side "$srcSide")
	refresh_rev sp0
	migrId=$(jq_of "$out" '.migr_id')
	newLeg=$(jq_of "$out" '.new_leg_id')
	assert_ne "$migrId" "0" "create-migr migr_id"
	migr=$(smoke_jq "$(sp_json sp0)" '.migrs.m0 | @json')
	assert_field "$migr" '.migr_id' "$migrId" "migration migr_id"
	assert_field "$migr" '.src_side_id' "$srcSide" "migration src_side_id"
	assert_field "$migr" '.state' "MIGR_STATE_COPYING" \
		"a migration starts copying"
	assert_field "$migr" '.try_to_abort' "false" "migration try_to_abort"
	assert_field "$migr" '.new_leg.leg_id' "$newLeg" \
		"the migration's new leg is the reply's new_leg_id"
	assert_field "$migr" '.new_leg.side_list | length' "1" \
		"the new leg has one side"
	dstSide=$(jq_of "$migr" '.new_leg.side_list[0].side_id')
	dstAddr=$(jq_of "$migr" '.new_leg.side_list[0].addr_port')
	assert_field "$migr" '.dst_side_id' "$dstSide" \
		"the migration's dst_side_id is its new leg's side"
	assert_ne "$dstSide" "$srcSide" "migration dst_side_id differs from the source"
	# [D15]: only the sp-worker flips provisioned, once the dn agent reports
	# the side ready — so a new side is always false.
	assert_field "$migr" '.new_leg.side_list[0].provisioned' "false" \
		"the new leg's side is unprovisioned"
	assert_field "$migr" '.new_leg.side_list[0].dn_id' "$(dn_id_of "$dstAddr")" \
		"the new leg's side names its disk node's dn_id"
	assert_eq "$(printf '%s\n' "$grpBlack" | grep -cx "$dstAddr")" "0" \
		"the new leg landed on a DN the group did not already occupy"
	# The moved leg stays in its group, on its one side, until the finish.
	assert_eq "$(smoke_leg_side_ids sp0 "$srcLeg")" "$srcSide" \
		"the moved leg keeps its one side while the migration copies"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.migr_name_list | @json')" \
		'["m0"]' "sp0 migr_name_list"
	# The new leg's DN alone is charged the group's extents and a pointer,
	# with one DnRev bump.
	smoke_check_dn_moves "$dnBefore" "$dstAddr" "-$grpExt" 1 1 \
		"after create-migr m0"
	assert_eq "$(smoke_dn_free_sum)" "$((4 * DN_EXTENTS - poolCost - grpExt))" \
		"Σ DN free after the new leg's side was charged"
	out=$(gw get-migr --sp sp0 --name m0)
	assert_field "$out" '.migr.migr_id' "$migrId" "get-migr migr_id"
	assert_field "$out" '.migr.src_side_id' "$srcSide" "get-migr src_side_id"
	assert_field "$out" '.migr.dst_side_id' "$dstSide" "get-migr dst_side_id"
	assert_field "$out" '.migr.state' "MIGR_STATE_COPYING" "get-migr state"
	# A finish takes a WHOLE migration alone (architecture.md, Migrations).
	assert_no_write "finish-migr of m0 while it copies" \
		smoke_gwx_out FAILED_PRECONDITION finish-migr --sp sp0 \
		--rev "$SP_REV" --name m0
	assert_field "$SMOKE_OUT" '.message | test("is not whole yet")' \
		"true" "m0: the refusal is the copy's"
	# The cancel is two steps: on a copying migration it sets the abort flag
	# alone, one bump and no node moved, and a repeat writes nothing.
	dnBefore=$(smoke_dn_ledgers)
	spRevBefore=$SP_REV
	out=$(gw cancel-migr --sp sp0 --rev "$SP_REV" --name m0)
	refresh_rev sp0
	assert_field "$out" '.migr_id' "$migrId" "cancel-migr reply migr_id"
	assert_eq "$SP_REV" "$((spRevBefore + 1))" \
		"the abort flag bumps SpRev exactly once"
	assert_field "$(smoke_jq "$(sp_json sp0)" '.migrs.m0 | @json')" \
		'.try_to_abort' "true" "m0 try_to_abort after the first cancel"
	assert_field "$(smoke_jq "$(sp_json sp0)" '.migrs.m0 | @json')" \
		'.state' "MIGR_STATE_COPYING" "m0 still copies until the verdict"
	smoke_check_dn_moves "$dnBefore" "" 0 0 0 "after the first cancel-migr"
	assert_no_write "a repeated cancel-migr of a flagged migration" \
		gw cancel-migr --sp sp0 --rev "$SP_REV" --name m0
	# The sp worker's move to ABORTED, played, then the second cancel gives
	# the new leg's side back, in one bump of its DN.
	play_migr_state sp0 m0 aborted
	dnBefore=$(smoke_dn_ledgers)
	out=$(gw cancel-migr --sp sp0 --rev "$SP_REV" --name m0)
	refresh_rev sp0
	assert_field "$out" '.migr_id' "$migrId" "the second cancel-migr reply migr_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.migrs | keys | length')" "0" \
		"the migration record is gone"
	assert_eq "$(key_count migration)" "0" "migration keys after the cancel"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.migr_name_list | length')" \
		"0" "sp0 migr_name_list after the cancel"
	assert_eq "$(smoke_leg_side_ids sp0 "$srcLeg")" "$srcSide" \
		"the moved leg keeps its side after the cancel"
	smoke_check_dn_moves "$dnBefore" "$dstAddr" "$grpExt" -1 1 \
		"after the second cancel-migr"
	assert_eq "$(smoke_dn_holds "$dstAddr" "$dstSide")" "0" \
		"$dstAddr gave m0's new side back"
	assert_eq "$(smoke_dn_free_sum)" "$((4 * DN_EXTENTS - poolCost))" \
		"Σ DN free restored by the cancel"
	# The finish path, on a fresh migration the suite plays WHOLE: the new
	# leg takes the old leg's place in leg_list and its leg_idx, and the old
	# side goes back to its DN.
	dnBefore=$(smoke_dn_ledgers)
	out=$(gw create-migr --sp sp0 --rev "$SP_REV" --name m1 --src-side "$srcSide")
	refresh_rev sp0
	migrId=$(jq_of "$out" '.migr_id')
	newLeg=$(jq_of "$out" '.new_leg_id')
	migr=$(smoke_jq "$(sp_json sp0)" '.migrs.m1 | @json')
	dstSide=$(jq_of "$migr" '.new_leg.side_list[0].side_id')
	dstAddr=$(jq_of "$migr" '.new_leg.side_list[0].addr_port')
	smoke_check_dn_moves "$dnBefore" "$dstAddr" "-$grpExt" 1 1 \
		"after create-migr m1"
	play_migr_state sp0 m1 whole
	# A WHOLE migration is the finish's alone: its old leg has left the
	# mirror.
	assert_no_write "cancel-migr of a whole migration" \
		smoke_gwx_out FAILED_PRECONDITION cancel-migr --sp sp0 \
		--rev "$SP_REV" --name m1
	assert_field "$SMOKE_OUT" '.message | test("is whole")' "true" \
		"m1: the refused cancel says the migration is whole"
	# The finish frees the old leg's side, so with a primary it is taken
	# only on the primary's report of the group's mirror at the pool's
	# revision: when the mirror runs, the new leg healthy and no slot of the
	# old leg (architecture.md, Migrations). The primary's fake, planted
	# with the request of the pool's revision, reports the mirror running
	# with m1's new leg filling, and the finish is refused with nothing
	# written; a slot lever then makes the new leg healthy, which ends the
	# replace: the old leg leaves the mirror, and the finish is taken.
	local mPrimary mPrimaryId mPrimaryDir
	mPrimary=$(sp_primary_cntlr sp0)
	mPrimaryId=${mPrimary%% *}
	mPrimaryDir=$(cn_dir_of "${mPrimary##* }")
	plant_cntlrs sp0 "$SP_REV"
	assert_no_write "finish-migr of a move the primary's mirror does not show whole" \
		smoke_gwx_out FAILED_PRECONDITION finish-migr --sp sp0 \
		--rev "$SP_REV" --name m1
	assert_field "$SMOKE_OUT" \
		'.message | test("the finish would free a leg the mirror uses")' "true" \
		"m1: the refused finish names the leg the mirror uses"
	set_behavior "$mPrimaryDir" <<EOF
{"objects":{"cntlr $spId:$mPrimaryId":{"mirrors":{"$dataGrp":{"slots":{
  "$newLeg":{"state":"HEALTHY"}}}}}}}
EOF
	dnBefore=$(smoke_dn_ledgers)
	out=$(gw finish-migr --sp sp0 --rev "$SP_REV" --name m1)
	refresh_rev sp0
	assert_field "$out" '.migr_id' "$migrId" "finish-migr reply migr_id"
	reset_cn_fakes
	assert_eq "$(smoke_grp_leg_ids sp0 "$dataGrp" | sed -n 1p)" "$newLeg" \
		"the new leg took the moved leg's position in leg_list"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | .leg_list[]? | select(.leg_id == $l) | .leg_idx ][0]' \
		--arg l "$newLeg")" "$srcIdx" "the new leg took the moved leg's leg_idx"
	assert_eq "$(smoke_leg_side_ids sp0 "$newLeg")" "$dstSide" \
		"the new leg keeps its side in the group"
	assert_eq "$(smoke_grp_leg_ids sp0 "$dataGrp" | grep -cx "$srcLeg")" "0" \
		"the moved leg left its group"
	assert_eq "$(key_count migration)" "0" "migration keys after the finish"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.migr_name_list | length')" \
		"0" "sp0 migr_name_list after the finish"
	smoke_check_dn_moves "$dnBefore" "$srcAddr" "$grpExt" -1 1 \
		"after finish-migr m1"
	assert_eq "$(smoke_dn_holds "$srcAddr" "$srcSide")" "0" \
		"the source DN's side pointer went with the released side"
	# Every side is a slice's again, so smoke_check_dn's count holds on every
	# DN.
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		smoke_check_dn sp0 "$addr" "$(dn_rev_of "$addr")"
	done
	assert_eq "$(smoke_dn_free_sum)" "$((4 * DN_EXTENTS - poolCost))" \
		"Σ DN free is unchanged by a completed migration"
	# The forced cancel (architecture.md, Migrations, CancelMigration): a
	# migration that copies while its group's mirror does not run is ended
	# at once, its new leg's side freed with no word from the mirror. The
	# cntlrs are planted again at the pool's revision, since m1's finish
	# reset the fakes: the primary's fake reports the group's mirror
	# running, and the forced cancel is refused with nothing written; a
	# mirrors lever then has it report no mirror of the group, and the
	# forced cancel ends m2, giving its new side back in one bump of its
	# disk node, with the loss in its reply.
	local m2Side m2Id m2Dst
	m2Side=$(sp_side_id sp0 data 0 1)
	dnBefore=$(smoke_dn_ledgers)
	out=$(gw create-migr --sp sp0 --rev "$SP_REV" --name m2 --src-side "$m2Side")
	refresh_rev sp0
	m2Id=$(jq_of "$out" '.migr_id')
	m2Dst=$(jq_of "$(smoke_jq "$(sp_json sp0)" '.migrs.m2 | @json')" \
		'.new_leg.side_list[0].addr_port')
	smoke_check_dn_moves "$dnBefore" "$m2Dst" "-$grpExt" 1 1 \
		"after create-migr m2"
	plant_cntlrs sp0 "$SP_REV"
	assert_field "$(gw get-migr --sp sp0 --name m2)" '.mirror.state' \
		"MIRROR_STATE_RUNNING" "m2: the primary's fake reports the group's mirror running"
	assert_no_write "the forced cancel of m2 while the group's mirror runs" \
		smoke_gwx_out FAILED_PRECONDITION cancel-migr --sp sp0 \
		--rev "$SP_REV" --name m2 --force
	assert_field "$SMOKE_OUT" '.message | test("cancel without force")' \
		"true" "m2: the refused forced cancel names the cancel without force"
	set_behavior "$mPrimaryDir" <<EOF
{"objects":{"cntlr $spId:$mPrimaryId":{"mirrors":{"$dataGrp":{"state":"NONE"}}}}}
EOF
	assert_field "$(gw get-migr --sp sp0 --name m2)" '.mirror == null' \
		"true" "m2: the primary's fake reports no mirror of the group"
	dnBefore=$(smoke_dn_ledgers)
	spRevBefore=$SP_REV
	out=$(gw cancel-migr --sp sp0 --rev "$SP_REV" --name m2 --force)
	refresh_rev sp0
	assert_field "$out" '.migr_id' "$m2Id" "the forced cancel's reply migr_id"
	assert_field "$out" \
		'.loss | startswith("the new leg may hold the only whole copy of the group: the primary reports the mirror of group ")' \
		"true" "m2: the forced cancel's loss states the risk and the reading"
	assert_eq "$SP_REV" "$((spRevBefore + 1))" \
		"the forced cancel bumps SpRev exactly once"
	assert_eq "$(key_count migration)" "0" "migration keys after the forced cancel"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.migr_name_list | length')" \
		"0" "sp0 migr_name_list after the forced cancel"
	smoke_check_dn_moves "$dnBefore" "$m2Dst" "$grpExt" -1 1 \
		"after the forced cancel of m2"
	reset_cn_fakes

	# -------------------------------------------------------------------
	stage 15 "repairs: create, abort and cancel; create, start and finish"
	# -------------------------------------------------------------------
	# A repair replaces a bad leg of the group by a new leg (architecture.md,
	# Repairs). No worker runs, so the suite plays the two worker writes a
	# repair waits on (Integration test plan, The etcd verification,
	# `workerctl`): the bad leg's health epoch, which only the sp worker's
	# monitor sets and which bumps no revision, and the stage moves the sp
	# worker makes from the primary's verdict (architecture.md, Repair),
	# which bump SpRev. A repair's new side lives in its record, outside the
	# slices, until the finish, so the DN audit here is
	# smoke_check_dn_moves; smoke_check_dn holds again once no repair is
	# left. The finish needs the primary's report of the replace whole, which
	# its fake gives from the request the suite plants on it (plant_cntlrs).
	local spIdHex badLeg badSide badAddr badIdx repKey rep repId
	local repLeg repSide repAddr storeBefore primary primaryId primaryDir
	spIdHex=$(printf '%016x' "$spId")
	badLeg=$(smoke_grp_leg_ids sp0 "$dataGrp" | sed -n 1p)
	[ -n "$badLeg" ] || die "sp0's data group $dataGrp lists no leg"
	badSide=$(smoke_leg_side_ids sp0 "$badLeg")
	badAddr=$(smoke_side_field sp0 "$badSide" addr_port)
	badIdx=$(smoke_jq "$(sp_json sp0)" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | .leg_list[]? | select(.leg_id == $l) | .leg_idx ][0]' \
		--arg l "$badLeg")
	grpBlack=$(smoke_grp_addrs sp0 "$dataGrp")
	[ -n "$grpBlack" ] || die "sp0's data group $dataGrp lists no DN"
	# A healthy leg is moved with a migration, not repaired, so the create
	# is refused while the bad leg carries no health epoch.
	assert_no_write "create-repair of a healthy leg" \
		smoke_gwx_out FAILED_PRECONDITION create-repair --sp sp0 \
		--rev "$SP_REV" --name r0 --grp "$dataGrp" --bad-legs "$badLeg"
	assert_field "$SMOKE_OUT" '.message | test("use a migration")' "true" \
		"the refusal of a healthy leg says to use a migration"
	wctl set-epoch leg --sp sp0 --slice "$slice" --id "$badLeg" --age 60 \
		>/dev/null
	assert_eq "$(sp_rev_of sp0)" "$SP_REV" "a health epoch bumps no SpRev"
	# The first repair: created with a fresh new leg, aborted, cancelled.
	dnBefore=$(smoke_dn_ledgers)
	out=$(gw create-repair --sp sp0 --rev "$SP_REV" --name r0 \
		--grp "$dataGrp" --bad-legs "$badLeg")
	refresh_rev sp0
	repId=$(jq_of "$out" '.rep_id')
	repLeg=$(jq_of "$out" '.new_leg_id')
	assert_ne "$repId" "0" "create-repair r0 rep_id"
	repKey="$DNV_PREFIX repair $cidHex $spIdHex r0"
	rep=$(raw_key "$repKey")
	assert_field "$rep" '.rep_id' "$repId" "r0 rep_id"
	assert_field "$rep" '.grp_id' "$dataGrp" "r0 grp_id"
	assert_field "$rep" '.slice_id' "$slice" "r0 records its slice"
	assert_field "$rep" '.rep_stage' "REP_STAGE_CREATED" "r0 rep_stage"
	assert_field "$rep" '.try_to_abort' "false" "r0 try_to_abort"
	assert_field "$rep" '.bad_leg_id_list | @json' "[\"$badLeg\"]" \
		"r0 bad_leg_id_list"
	assert_field "$rep" '.new_leg_list | length' "1" "r0 holds one new leg"
	assert_field "$rep" '.new_leg_list[0].leg_id' "$repLeg" \
		"r0's new leg is the reply's new_leg_id"
	assert_field "$rep" '.new_leg_list[0].side_list | length' "1" \
		"r0's new leg has one side"
	repSide=$(jq_of "$rep" '.new_leg_list[0].side_list[0].side_id')
	repAddr=$(jq_of "$rep" '.new_leg_list[0].side_list[0].addr_port')
	# [D15]: a new side is written unprovisioned.
	assert_field "$rep" '.new_leg_list[0].side_list[0].provisioned' \
		"false" "r0's new side is unprovisioned"
	assert_field "$rep" '.new_leg_list[0].side_list[0].dn_id' \
		"$(dn_id_of "$repAddr")" "r0's new side names its disk node's dn_id"
	# Placed by architecture.md, Per-operation allocation, CreateRepair: off
	# every DN the group occupies.
	assert_eq "$(printf '%s\n' "$grpBlack" | grep -cx "$repAddr")" "0" \
		"r0's new leg landed on a DN the group did not already occupy"
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" rep_name)" "r0" \
		"the group names its repair"
	assert_eq "$(smoke_jq "$(sp_json sp0)" \
		'.sp_conf.repair_name_list | @json')" '["r0"]' \
		"sp0 repair_name_list"
	assert_eq "$(key_count repair)" "1" "repair keys after the create"
	smoke_check_dn_moves "$dnBefore" "$repAddr" "-$grpExt" 1 1 \
		"after create-repair r0"
	assert_eq "$(smoke_dn_holds "$repAddr" "$repSide")" "1" \
		"$repAddr holds r0's new side"
	out=$(gw get-repair --sp sp0 --name r0)
	assert_field "$out" '.rep_name' "r0" "get-repair rep_name"
	assert_field "$out" '.repair.rep_id' "$repId" "get-repair rep_id"
	assert_field "$out" '.repair.new_leg_list[0].side_list[0].side_id' \
		"$repSide" "get-repair new side"
	out=$(gw list-repairs --sp sp0)
	assert_field "$out" '.name_to_repair | keys | @json' '["r0"]' \
		"list-repairs names r0 alone"
	assert_field "$out" '.name_to_repair.r0.rep_id' "$repId" \
		"list-repairs r0 rep_id"
	# The abort sets the flag; the primary's verdict, played below, moves
	# the repair (architecture.md, Repair).
	out=$(gw abort-repair --sp sp0 --rev "$SP_REV" --name r0)
	refresh_rev sp0
	assert_field "$out" '.rep_id' "$repId" "abort-repair reply rep_id"
	rep=$(raw_key "$repKey")
	assert_field "$rep" '.try_to_abort' "true" "r0 try_to_abort after abort"
	assert_field "$rep" '.rep_stage' "REP_STAGE_CREATED" \
		"r0 stays CREATED until the verdict"
	# A repeated abort of a flagged repair writes nothing and bumps nothing
	# (architecture.md, Repairs).
	storeBefore=$(store_rev)
	out=$(gw abort-repair --sp sp0 --rev "$SP_REV" --name r0)
	assert_field "$out" '.rep_id' "$repId" "repeated abort-repair rep_id"
	assert_eq "$(store_rev)" "$storeBefore" \
		"a repeated abort-repair writes nothing"
	assert_eq "$(sp_rev_of sp0)" "$SP_REV" \
		"a repeated abort-repair bumps no SpRev"
	out=$(wctl set-repair-stage --sp sp0 --name r0 --stage aborted)
	refresh_rev sp0
	assert_field "$out" '.rep_name' "r0" "set-repair-stage rep_name"
	assert_field "$out" '.rep_id' "$(printf '%016x' "$repId")" \
		"set-repair-stage rep_id"
	assert_field "$out" '.rep_stage' "REP_STAGE_ABORTED" \
		"set-repair-stage rep_stage"
	assert_field "$out" '.sp_rev' "$SP_REV" \
		"set-repair-stage sp_rev is the pool's revision after the move"
	assert_field "$(raw_key "$repKey")" '.rep_stage' "REP_STAGE_ABORTED" \
		"r0 rep_stage after the verdict"
	# A finish takes a STARTED repair alone (architecture.md, Repair).
	assert_no_write "finish-repair of an aborted repair" \
		smoke_gwx_out FAILED_PRECONDITION finish-repair --sp sp0 \
		--rev "$SP_REV" --name r0
	assert_field "$SMOKE_OUT" '.message | test("REP_STAGE_ABORTED")' \
		"true" "the refused finish names the stage"
	dnBefore=$(smoke_dn_ledgers)
	out=$(gw cancel-repair --sp sp0 --rev "$SP_REV" --name r0)
	refresh_rev sp0
	assert_field "$out" '.rep_id' "$repId" "cancel-repair reply rep_id"
	assert_eq "$(key_count repair)" "0" "repair keys after the cancel"
	assert_eq "$(smoke_jq "$(sp_json sp0)" \
		'.sp_conf.repair_name_list | length')" "0" \
		"sp0 repair_name_list after the cancel"
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" rep_name)" "" \
		"the group names no repair after the cancel"
	smoke_check_dn_moves "$dnBefore" "$repAddr" "$grpExt" -1 1 \
		"after cancel-repair r0"
	assert_eq "$(smoke_dn_holds "$repAddr" "$repSide")" "0" \
		"$repAddr gave r0's new side back"
	# The second repair: created, started by the verdict, finished.
	dnBefore=$(smoke_dn_ledgers)
	out=$(gw create-repair --sp sp0 --rev "$SP_REV" --name r1 \
		--grp "$dataGrp" --bad-legs "$badLeg")
	refresh_rev sp0
	repId=$(jq_of "$out" '.rep_id')
	repLeg=$(jq_of "$out" '.new_leg_id')
	repKey="$DNV_PREFIX repair $cidHex $spIdHex r1"
	rep=$(raw_key "$repKey")
	repSide=$(jq_of "$rep" '.new_leg_list[0].side_list[0].side_id')
	repAddr=$(jq_of "$rep" '.new_leg_list[0].side_list[0].addr_port')
	assert_eq "$(printf '%s\n' "$grpBlack" | grep -cx "$repAddr")" "0" \
		"r1's new leg landed on a DN the group did not already occupy"
	smoke_check_dn_moves "$dnBefore" "$repAddr" "-$grpExt" 1 1 \
		"after create-repair r1"
	out=$(wctl set-repair-stage --sp sp0 --name r1 --stage started)
	refresh_rev sp0
	assert_field "$out" '.rep_stage' "REP_STAGE_STARTED" \
		"set-repair-stage r1 rep_stage"
	# The finish frees the bad leg's side, so it is taken only on the
	# primary's report of the replace whole: the new leg healthy and the bad
	# leg gone from the mirror (architecture.md, Repairs). The primary's
	# fake, planted with the request of the pool's revision, reports the
	# mirror running with r1's new leg filling, and the finish is refused
	# with nothing written.
	primary=$(sp_primary_cntlr sp0)
	primaryId=${primary%% *}
	primaryDir=$(cn_dir_of "${primary##* }")
	plant_cntlrs sp0 "$SP_REV"
	out=$(gw inspect-cntlr --sp sp0 --id "$primaryId")
	assert_field "$out" ".cntlr_info.rep_id_to_repair_info[\"$repId\"].started" \
		"true" "the primary reports r1's new leg in the mirror"
	assert_field "$out" ".cntlr_info.rep_id_to_repair_info[\"$repId\"].whole" \
		"false" "the primary reports r1's replace not whole"
	assert_no_write "finish-repair of a replace the primary does not show whole" \
		smoke_gwx_out FAILED_PRECONDITION finish-repair --sp sp0 \
		--rev "$SP_REV" --name r1
	assert_field "$SMOKE_OUT" '.message | test("does not show the replace whole")' \
		"true" "the refused finish names the replace"
	# A report of an older revision may describe the mirror from before the
	# pool's last change, so it proves nothing at the pool's revision: the
	# finish is refused naming both revisions (architecture.md, Repairs),
	# and taken again once the primary reports the pool's revision.
	plant_cntlrs sp0 "$((SP_REV - 1))"
	assert_no_write "finish-repair on a report older than the pool" \
		smoke_gwx_out FAILED_PRECONDITION finish-repair --sp sp0 \
		--rev "$SP_REV" --name r1
	assert_field "$SMOKE_OUT" \
		".message | test(\"is of revision $((SP_REV - 1)), below the pool's $SP_REV\")" \
		"true" "the refused finish names the report's and the pool's revisions"
	plant_cntlrs sp0 "$SP_REV"
	# A slot lever makes the new leg healthy, which ends the replace: the
	# bad leg leaves the mirror, and the finish is taken.
	set_behavior "$primaryDir" <<EOF
{"objects":{"cntlr $spId:$primaryId":{"mirrors":{"$dataGrp":{"slots":{
  "$repLeg":{"state":"HEALTHY"}}}}}}}
EOF
	dnBefore=$(smoke_dn_ledgers)
	out=$(gw finish-repair --sp sp0 --rev "$SP_REV" --name r1)
	refresh_rev sp0
	assert_field "$out" '.rep_id' "$repId" "finish-repair reply rep_id"
	reset_cn_fakes
	# The new leg takes the bad leg's position in leg_list and its leg_idx
	# (architecture.md, Repairs).
	assert_eq "$(smoke_grp_leg_ids sp0 "$dataGrp" | sed -n 1p)" "$repLeg" \
		"the new leg took the bad leg's position in leg_list"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '
		[ .slices[] | (.meta_grp_list[]?, .data_grp_list[]?)
		  | .leg_list[]? | select(.leg_id == $l) | .leg_idx ][0]' \
		--arg l "$repLeg")" "$badIdx" "the new leg took the bad leg's leg_idx"
	assert_eq "$(smoke_side_field sp0 "$repSide" addr_port)" "$repAddr" \
		"the new leg's side is a side of the group now"
	assert_eq "$(smoke_grp_leg_ids sp0 "$dataGrp" | grep -cx "$badLeg")" "0" \
		"the bad leg left its group"
	assert_eq "$(key_count repair)" "0" "repair keys after the finish"
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" rep_name)" "" \
		"the group names no repair after the finish"
	# The finish gives the bad leg's side back to its DN, with one DnRev
	# bump (architecture.md, Repairs).
	smoke_check_dn_moves "$dnBefore" "$badAddr" "$grpExt" -1 1 \
		"after finish-repair r1"
	assert_eq "$(smoke_dn_holds "$badAddr" "$badSide")" "0" \
		"$badAddr gave the bad leg's side back"
	# No repair is left, so every side is a slice's again and
	# smoke_check_dn's count holds on every DN.
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		rev=$(dn_rev_of "$addr")
		smoke_check_dn sp0 "$addr" "$rev"
	done
	assert_eq "$(smoke_dn_free_sum)" "$((4 * DN_EXTENTS - poolCost))" \
		"Σ DN free after the repairs (the new leg took the bad leg's extents)"

	# -------------------------------------------------------------------
	stage 16 "the bitmap read, the inspects, the space read, a forced start, a wipe confirmation"
	# -------------------------------------------------------------------
	# Every call here reads an agent's report between its phases (AG1),
	# and no worker runs to send the fakes a request, so the stage plants
	# the requests a worker would send (plant_cntlrs) and turns the fakes'
	# levers, the operator-edit path of integtest/fakeagent.
	local primary primaryId primaryDir term host metaLeg metaSide metaAddr
	local sideDir sideDnId window
	primary=$(sp_primary_cntlr sp0)
	primaryId=${primary%% *}
	primaryDir=$(cn_dir_of "${primary##* }")
	term=$(smoke_jq "$(sp_json sp0)" '.cntlrs[$c].primary_revision' \
		--arg c "$(printf '%016x' "$primaryId")")
	is_num "$term" "stage 16: the primary's term"
	plant_cntlrs sp0 "$SP_REV"
	# The bitmap read (architecture.md, Bitmap reads; GW14): t0 carries no
	# namespace since stage 11 moved it to t1, so it needs no park, and the
	# read passes through the window's bitmap the primary's fake derives,
	# one bit per store cluster of the slice's part of the volume, the
	# clusters the thin_bms lever names allocated: none at first, then two.
	window=$((TD_SIZE / SP_SLICE_CNT / DEFAULT_CLUSTER))
	out=$(gw get-td-bm --sp sp0 --td t0 --slice-idx 0)
	assert_field "$out" '.byte_cnt' "$((window / 8))" \
		"get-td-bm of the whole slice: one bit per cluster"
	assert_field "$out" '.bitmap_hex' "$(printf 'ff%.0s' $(seq "$((window / 8))"))" \
		"get-td-bm passes the derived bitmap through, no cluster allocated"
	set_behavior "$primaryDir" <<EOF
{"objects":{"cntlr $spId:$primaryId":{"thin_bms":{"$t0Id":{
  "allocated":[0,9]}}}}}
EOF
	out=$(gw get-td-bm --sp sp0 --td t0 --slice-idx 0 --start 8 --cnt 8)
	assert_field "$out" '.bitmap_hex' "fd" \
		"get-td-bm of a window passes its byte through, cluster 9 allocated"
	clear_behavior "$primaryDir"
	# t1 carries the namespace, which cl0's latch resumed and nothing has
	# suspended since, so the read is refused because the desired state
	# does not keep it suspended, with nothing written; that refusal comes
	# before the park check, which stage 16b reaches. A window that does not
	# start at a multiple of 8 clusters is refused before both.
	assert_no_write "get-td-bm of a volume whose namespace is not parked" \
		gwx FAILED_PRECONDITION get-td-bm --sp sp0 --td t1 --slice-idx 0
	assert_no_write "get-td-bm of a window off a multiple of 8 clusters" \
		gwx INVALID_ARGUMENT get-td-bm --sp sp0 --td t0 --slice-idx 0 \
		--start 4 --cnt 8
	# The inspects pass the agent's report and revision through verbatim
	# (architecture.md, Cntlrs): the fakes are planted at a distinctive
	# revision 7, which the pool's rev key has passed, so a handler that
	# answered from the store cannot pass.
	plant_cntlrs sp0 7
	out=$(gw inspect-cntlr --sp sp0 --id "$primaryId")
	assert_field "$out" '.applied_revision' "7" \
		"inspect-cntlr applied_revision is the seeded agent revision"
	assert_field "$out" ".cntlr_info.grp_id_to_mirror[\"$dataGrp\"].status" \
		"RES_STATUS_OK" "inspect-cntlr: the data group's mirror row"
	assert_field "$out" ".cntlr_info.grp_id_to_mirror_info[\"$dataGrp\"].state" \
		"MIRROR_STATE_RUNNING" "inspect-cntlr: the data group's mirror runs"
	assert_field "$out" ".cntlr_info.grp_id_to_mirror_info[\"$dataGrp\"].term" \
		"$term" "inspect-cntlr: the mirror runs at the pool's term"
	assert_field "$out" \
		".cntlr_info.td_id_to_volume[\"$t0Id\"].slice_id_to_lvol[\"$slice\"].status" \
		"RES_STATUS_OK" "inspect-cntlr: t0's lvol in the slice's store"
	assert_field "$out" ".cntlr_info.slice_id_to_store_info[\"$slice\"].md_size" \
		"$MD_SIZE" "inspect-cntlr: the store's metadata region"
	assert_field "$out" '.cntlr_info.term_served' "$term" \
		"inspect-cntlr: the primary serves the pool's term"
	# The group's inspect (architecture.md, Repairs): the primary's mirror
	# of the group and a member per leg, then with a leg the forced start's
	# dry run, which the primary refuses while its mirror of the group runs.
	out=$(gw inspect-grp --sp sp0 --grp "$dataGrp")
	assert_field "$out" '.cntlr_id' "$primaryId" "inspect-grp names the primary"
	assert_field "$out" '.applied_revision' "7" \
		"inspect-grp applied_revision is the seeded agent revision"
	assert_field "$out" '.sp_revision' "$SP_REV" \
		"inspect-grp sp_revision is the pool's"
	assert_field "$out" '.mirror.state' "MIRROR_STATE_RUNNING" \
		"inspect-grp: the group's mirror on the primary"
	assert_field "$out" '.leg_list | length' "$DEFAULT_LEGS" \
		"inspect-grp: one member per leg"
	assert_field "$out" '[.leg_list[].member.has_superblock] | unique | @json' \
		'[true]' "inspect-grp: every leg's superblock read"
	assert_field "$out" '.dry_run' "null" "inspect-grp: no dry run without a leg"
	metaLeg=$(sp_leg_id sp0 meta 0 0)
	metaSide=$(sp_side_id sp0 meta 0 0)
	metaAddr=$(sp_side_addr sp0 meta 0 0)
	sideDir=$(dn_dir_of "$metaAddr")
	sideDnId=$(dn_id_of "$metaAddr")
	host=$(cntlr_host_nqn "$spId" "$primaryId" "$term")
	# The side's request as the sp worker sends it (architecture.md, Side
	# provisioning protocol), with the pool's fence of the term, and the
	# node's record of that fence confirmed, as the dn agent keeps it.
	set_state "$sideDir" <<EOF
{"objects":{
  "dn":{"revision":7,"request":{"cluster_id":"$CID","dn_id":"$sideDnId",
        "revision":"7","extent_size":"$EXTENT_SIZE","formatted":true,
        "side_pointer_list":[
          {"sp_id":"$spId","leg_id":"$metaLeg","side_id":"$metaSide"}]}},
  "side $spId:$metaLeg:$metaSide":{"revision":7,"request":{
        "cluster_id":"$CID","dn_id":"$sideDnId",
        "side_pointer":{"sp_id":"$spId","leg_id":"$metaLeg",
                        "side_id":"$metaSide"},
        "revision":"7",
        "side_conf":{"ext_cnt":"$MD_EXT_CNT","provisioned":true,
                     "grp_id":"$(sp_grp_id sp0 meta 0)",
                     "fence":{"term":"$term","host_nqn":"$host"}}}}},
 "fences":{"$spId":{"term":$term,"host_nqn":"$host","confirmed":true}}}
EOF
	out=$(gw inspect-side --sp sp0 --id "$metaSide")
	assert_field "$out" '.applied_revision' "7" \
		"inspect-side applied_revision is the seeded agent revision"
	assert_field "$out" '.side_info.side_info.status' "RES_STATUS_OK" \
		"inspect-side: the side's lvol row"
	assert_field "$out" '.side_info.export_info.status' "RES_STATUS_OK" \
		"inspect-side: the side's leg subsystem row"
	assert_field "$out" '.side_info.ready' "true" "inspect-side: the side is ready"
	assert_field "$out" '.side_info.fence.term' "$term" \
		"inspect-side: the pool's fence at the term"
	assert_field "$out" '.side_info.fence.host_nqn' "$host" \
		"inspect-side: the fence admits the primary's host of the term"
	assert_field "$out" '.side_info.fence.confirmed' "true" \
		"inspect-side: the fence is confirmed"
	reset_state "$sideDir"
	# The space read (architecture.md, Storage pools, InspectStoragePool):
	# the records' half from the store, and the primary's typed store fields,
	# a stores lever giving the slice's store 5 clusters in use and 3
	# metadata pages, turned into bytes of the store's cluster and page.
	local spaceTds spaceData spaceClusters
	spaceTds=$(gw list-tds --sp sp0)
	spaceData=$(jq_of "$(sp_json sp0)" \
		'[.slices[] | .data_grp_list[] | .data_size | tonumber] | add')
	spaceClusters=$((spaceData / DEFAULT_CLUSTER))
	set_behavior "$primaryDir" <<EOF
{"objects":{"cntlr $spId:$primaryId":{"stores":{"$slice":{
  "used_clusters":5,"used_md_pages":3}}}}}
EOF
	out=$(gw inspect-sp --sp sp0)
	assert_field "$out" '.primary_cntlr_id' "$primaryId" \
		"inspect-sp names the primary"
	assert_field "$out" '.applied_revision' "7" \
		"inspect-sp applied_revision is the seeded agent revision"
	assert_field "$out" '.space.slice_list[0].read' "true" \
		"inspect-sp read the primary's store fields"
	assert_field "$out" '.space.slice_list[0].data_grp_cnt' "2" \
		"inspect-sp: the slice's data groups"
	assert_field "$out" '.space.slice_list[0].store_data_bytes' \
		"$((spaceClusters * DEFAULT_CLUSTER))" "inspect-sp: the store's data"
	assert_field "$out" '.space.slice_list[0].used_data_bytes' \
		"$((5 * DEFAULT_CLUSTER))" "inspect-sp: the store's data in use"
	assert_field "$out" '.space.slice_list[0].store_meta_bytes' \
		"$((MD_SIZE / MD_PAGE_SIZE * MD_PAGE_SIZE))" \
		"inspect-sp: the store's metadata pages"
	assert_field "$out" '.space.slice_list[0].used_meta_bytes' \
		"$((3 * MD_PAGE_SIZE))" \
		"inspect-sp: the store's metadata pages in use"
	assert_field "$out" '.space.data_bytes' "$spaceData" \
		"inspect-sp: the data groups' data space"
	assert_field "$out" '.space.used_data_bytes' "$((5 * DEFAULT_CLUSTER))" \
		"inspect-sp: the pool's data in use"
	assert_field "$out" '.space.td_cnt' \
		"$(jq_of "$spaceTds" '.name_to_td | length')" "inspect-sp: the thin devices"
	assert_field "$out" '.space.virtual_bytes' \
		"$(jq_of "$spaceTds" '[.name_to_td[] | .size | tonumber] | add')" \
		"inspect-sp: the thin devices' summed size"
	assert_field "$out" '.space.footprint_ext_cnt' "$(smoke_sp_footprint sp0)" \
		"inspect-sp: the footprint is every group's extents"
	clear_behavior "$primaryDir"
	# The forced start of a group (architecture.md, Repairs; Repair). The
	# refusals first, each writing nothing: a leg with the cancel flag, an
	# unknown group, a leg the mark may not name and the level that builds
	# no mirror, which the handler makes before it reads a report, then the
	# primary's dry run, which refuses while the group's mirror runs on it.
	local fsLegA fsLegB fsMark fsTerm
	fsLegA=$(smoke_grp_leg_ids sp0 "$dataGrp" | sed -n 1p)
	fsLegB=$(smoke_grp_leg_ids sp0 "$dataGrp" | sed -n 2p)
	[ -n "$fsLegB" ] || die "sp0's data group $dataGrp lists fewer than two legs"
	assert_no_write "force-start-grp with a leg and --cancel" \
		gwx INVALID_ARGUMENT force-start-grp --sp sp0 --rev "$SP_REV" \
		--grp "$dataGrp" --leg "$fsLegA" --cancel
	assert_no_write "force-start-grp of an unknown group" \
		gwx NOT_FOUND force-start-grp --sp sp0 --rev "$SP_REV" \
		--grp 0xdead --leg "$fsLegA"
	assert_no_write "force-start-grp from a leg of another group" \
		gwx NOT_FOUND force-start-grp --sp sp0 --rev "$SP_REV" \
		--grp "$dataGrp" --leg "$metaLeg"
	gw set-sp-level --sp sp0 --rev "$SP_REV" --level NO_MIRROR >/dev/null
	refresh_rev sp0
	assert_no_write "force-start-grp at SP_LEVEL_NO_MIRROR" \
		smoke_gwx_out FAILED_PRECONDITION force-start-grp --sp sp0 \
		--rev "$SP_REV" --grp "$dataGrp" --leg "$fsLegA"
	assert_field "$SMOKE_OUT" \
		'.message | test("where no mirror is built")' "true" \
		"the refusal at the level says no mirror is built"
	gw set-sp-level --sp sp0 --rev "$SP_REV" --level READWRITE >/dev/null
	refresh_rev sp0
	plant_cntlrs sp0 "$SP_REV"
	assert_no_write "force-start-grp of a group whose mirror runs" \
		smoke_gwx_out FAILED_PRECONDITION force-start-grp --sp sp0 \
		--rev "$SP_REV" --grp "$dataGrp" --leg "$fsLegA"
	assert_field "$SMOKE_OUT" '.message | test("runs on the primary")' \
		"true" "the refusal of a running mirror is the primary's dry run"
	# With the primary's fake reporting no mirror of the group, and the
	# standby's report, planted at the pool's revision, proving it holds
	# none, the write puts the mark with the revision its own transaction
	# commits, in one bump, and that revision becomes the primary's term.
	set_behavior "$primaryDir" <<EOF
{"objects":{"cntlr $spId:$primaryId":{"mirrors":{"$dataGrp":{
  "state":"NONE"}}}}}
EOF
	spRevBefore=$SP_REV
	out=$(gw force-start-grp --sp sp0 --rev "$SP_REV" --grp "$dataGrp" \
		--leg "$fsLegA")
	refresh_rev sp0
	assert_eq "$SP_REV" "$((spRevBefore + 1))" \
		"force-start-grp bumps SpRev exactly once"
	assert_field "$out" '.grp_id' "$dataGrp" "force-start-grp reply grp_id"
	assert_field "$out" '.revision' "$SP_REV" \
		"force-start-grp reply revision is the one its write committed"
	fsMark=$(smoke_grp_field sp0 "$dataGrp" forced_start)
	assert_field "$fsMark" '.leg_id' "$fsLegA" "the mark names leg A"
	assert_field "$fsMark" '.revision' "$SP_REV" \
		"the mark carries the revision its write committed"
	assert_field "$fsMark" '(.extra_leg_id_list // []) | length' "0" \
		"the mark gives the start no further leg"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.cntlrs[$c].primary_revision' \
		--arg c "$(printf '%016x' "$primaryId")")" "$SP_REV" \
		"the forced start's revision is the primary's new term"
	fsTerm=$SP_REV
	# A second call replaces the mark, at SP_LEVEL_NO_STORE, the level where
	# reactions stop and an operator writes one: the level gate refuses
	# only from SP_LEVEL_NO_MIRROR up. The term moved with the first mark,
	# so the fakes are planted again at the pool's revision, which the loss
	# guard reads every other cntlr's report at or above.
	gw set-sp-level --sp sp0 --rev "$SP_REV" --level NO_STORE >/dev/null
	refresh_rev sp0
	plant_cntlrs sp0 "$SP_REV"
	spRevBefore=$SP_REV
	out=$(gw force-start-grp --sp sp0 --rev "$SP_REV" --grp "$dataGrp" \
		--leg "$fsLegB")
	refresh_rev sp0
	assert_eq "$SP_REV" "$((spRevBefore + 1))" \
		"the replace at SP_LEVEL_NO_STORE bumps SpRev exactly once"
	fsMark=$(smoke_grp_field sp0 "$dataGrp" forced_start)
	assert_field "$fsMark" '.leg_id' "$fsLegB" "the replaced mark names leg B"
	assert_field "$fsMark" '.revision' "$SP_REV" \
		"the replaced mark carries its own revision"
	assert_field "$fsMark" '(.override_list // []) | length' "0" \
		"the replaced mark passes no refusal"
	# Replaced again from leg B with leg A beside it, the two kinds of
	# refusal named, which the mark stores as named. A value that names no
	# refusal, a kind named twice and an override beside a cancel are
	# INVALID_ARGUMENT with nothing written, before any read.
	plant_cntlrs sp0 "$SP_REV"
	spRevBefore=$SP_REV
	gw force-start-grp --sp sp0 --rev "$SP_REV" --grp "$dataGrp" \
		--leg "$fsLegB" --extra-legs "$fsLegA" \
		--override older-leg,copy-target >/dev/null
	refresh_rev sp0
	assert_eq "$SP_REV" "$((spRevBefore + 1))" \
		"the mark with a further leg and two overrides bumps SpRev exactly once"
	fsMark=$(smoke_grp_field sp0 "$dataGrp" forced_start)
	assert_field "$fsMark" '.extra_leg_id_list | @json' "[\"$fsLegA\"]" \
		"the mark gives the start leg A beside leg B"
	assert_field "$fsMark" '.override_list | join(",")' \
		"FORCED_START_OVERRIDE_OLDER_LEG,FORCED_START_OVERRIDE_COPY_TARGET" \
		"the mark passes the two kinds named"
	assert_no_write "force-start-grp with an override of no refusal" \
		gwx INVALID_ARGUMENT force-start-grp --sp sp0 --rev "$SP_REV" \
		--grp "$dataGrp" --leg "$fsLegB" --override older-leg,0
	assert_no_write "force-start-grp with a kind named twice" \
		gwx INVALID_ARGUMENT force-start-grp --sp sp0 --rev "$SP_REV" \
		--grp "$dataGrp" --leg "$fsLegB" --override older-leg,older-leg
	assert_no_write "force-start-grp --cancel with an override" \
		gwx INVALID_ARGUMENT force-start-grp --sp sp0 --rev "$SP_REV" \
		--grp "$dataGrp" --cancel --override older-leg
	gw set-sp-level --sp sp0 --rev "$SP_REV" --level READWRITE >/dev/null
	refresh_rev sp0
	# The cancel withdraws it, and a cancel with no mark writes nothing.
	spRevBefore=$SP_REV
	out=$(gw force-start-grp --sp sp0 --rev "$SP_REV" --grp "$dataGrp" \
		--cancel)
	refresh_rev sp0
	assert_eq "$SP_REV" "$((spRevBefore + 1))" \
		"the cancel bumps SpRev exactly once"
	assert_field "$out" '.revision' "0" "the cancel's reply revision"
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" forced_start)" "null" \
		"the cancel withdrew the mark"
	assert_no_write "a cancel of a group with no mark" \
		gw force-start-grp --sp sp0 --rev "$SP_REV" --grp "$dataGrp" \
		--cancel
	assert_eq "$(sp_rev_of sp0)" "$SP_REV" \
		"a cancel of a group with no mark bumps no SpRev"
	# A leg's wipe confirmation (architecture.md, Repairs): a person's
	# answer to a leg the primary reports held by the lineage rule under a
	# forced start's record. It is refused, with nothing written, while the
	# primary's report holds the leg by no such record, and written once
	# the held_legs lever holds it so: one bump, the confirmation on the
	# group's record with the revision its write committed.
	plant_cntlrs sp0 "$SP_REV"
	assert_no_write "confirm-leg-wipe of a leg the primary does not hold" \
		smoke_gwx_out FAILED_PRECONDITION confirm-leg-wipe --sp sp0 \
		--rev "$SP_REV" --grp "$dataGrp" --leg "$fsLegA" \
		--forced-term "$fsTerm" --forced-generation 2
	assert_field "$SMOKE_OUT" '.message | test("does not hold leg")' "true" \
		"the refused confirmation names the primary's report"
	set_behavior "$primaryDir" <<EOF
{"objects":{"cntlr $spId:$primaryId":{"held_legs":[{"leg_id":$fsLegA,
  "grp_id":$dataGrp,"forced_term":$fsTerm,"forced_generation":2}]}}}
EOF
	spRevBefore=$SP_REV
	out=$(gw confirm-leg-wipe --sp sp0 --rev "$SP_REV" --grp "$dataGrp" \
		--leg "$fsLegA" --forced-term "$fsTerm" --forced-generation 2)
	refresh_rev sp0
	assert_eq "$SP_REV" "$((spRevBefore + 1))" \
		"confirm-leg-wipe bumps SpRev exactly once"
	assert_field "$out" '.grp_id' "$dataGrp" "confirm-leg-wipe reply grp_id"
	assert_field "$out" '.revision' "$SP_REV" \
		"confirm-leg-wipe reply revision is the one its write committed"
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" lineage_ok_list | "$JQ" -c \
		'[.[] | "\(.leg_id) \(.forced_term) \(.forced_generation) \(.revision)"]')" \
		"[\"$fsLegA $fsTerm 2 $SP_REV\"]" \
		"the group records the confirmation as the request named it"
	reset_cn_fakes

	# -------------------------------------------------------------------
	stage 16b "get-td-bm: the primary's report of a park"
	# -------------------------------------------------------------------
	# The bitmap read of a volume with a namespace needs the desired state
	# to keep each namespace suspended and the primary to report each one
	# parked and drained at the pool's revision (architecture.md, Bitmap
	# reads): with t1's namespace suspended the read reaches the park check.
	# The primary's fake, planted with a request that still carries the
	# namespace serving, reports its gate active and not parked, so the read
	# is refused with nothing written and a message that names the park; the
	# request that carries the park then gives the gate parked and drained,
	# and the read passes the derived bitmap through. The namespace is
	# resumed after, so the later stages see it as before.
	gw set-ns-suspended --sp sp0 --rev "$SP_REV" --nqn "$nqn" --idx 1 \
		--suspended >/dev/null
	refresh_rev sp0
	plant_cntlrs sp0 "$SP_REV" \
		'.nqn_to_subsystem[].ns_list[].suspended = false'
	assert_no_write "get-td-bm of a volume the primary does not report parked" \
		smoke_gwx_out FAILED_PRECONDITION get-td-bm --sp sp0 --td t1 \
		--slice-idx 0
	assert_field "$SMOKE_OUT" \
		'.message | test("is not parked and drained on the primary")' "true" \
		"the refusal of a suspended namespace that serves names the park"
	plant_cntlrs sp0 "$SP_REV"
	out=$(gw get-td-bm --sp sp0 --td t1 --slice-idx 0)
	assert_field "$out" '.byte_cnt' "$((window / 8))" \
		"get-td-bm of a volume reported parked"
	assert_field "$out" '.bitmap_hex' "$(printf 'ff%.0s' $(seq "$((window / 8))"))" \
		"get-td-bm of a volume reported parked passes the bitmap through"
	reset_cn_fakes
	gw set-ns-suspended --sp sp0 --rev "$SP_REV" --nqn "$nqn" --idx 1 \
		--suspended=false >/dev/null
	refresh_rev sp0

	# -------------------------------------------------------------------
	stage 17 "set-grp-operator-in-charge: set, read back, repeat, clear"
	# -------------------------------------------------------------------
	# The operator-in-charge flag of a group (architecture.md, Repairs): one
	# write of the group's record that bumps SpRev, since the primary reads
	# the flag, so the stage takes the
	# token each write leaves; a write of the value the group already holds
	# writes nothing; and the call takes the pool at every level, the one
	# where no mirror is built among them.
	local oicMetaGrp oicStore oicGet
	oicMetaGrp=$(sp_grp_id sp0 meta 0)
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" operator_in_charge)" "false" \
		"the data group's flag starts clear"
	oicStore=$(store_rev)
	out=$(gw set-grp-operator-in-charge --sp sp0 --rev "$SP_REV" \
		--grp "$dataGrp")
	assert_field "$out" '.grp_id' "$dataGrp" \
		"set-grp-operator-in-charge reply grp_id"
	assert_eq "$(store_rev)" "$((oicStore + 1))" \
		"the set is one transaction"
	assert_eq "$(sp_rev_of sp0)" "$((SP_REV + 1))" "the set bumps SpRev once"
	refresh_rev sp0
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" operator_in_charge)" "true" \
		"the set put the data group's flag"
	assert_eq "$(smoke_grp_field sp0 "$oicMetaGrp" operator_in_charge)" \
		"false" "the set left the meta group's flag clear"
	# The gateway's own read of the pool shows the flag as stored.
	oicGet=$(gw get-sp --sp sp0)
	assert_eq "$(smoke_jq "$oicGet" '[ .slice_list[]
		| (.meta_grp_list[]?, .data_grp_list[]?)
		| select(.grp_id == $g) ][0].operator_in_charge' \
		--arg g "$dataGrp")" "true" "get-sp shows the data group's flag"
	assert_no_write "a repeated set" \
		gw set-grp-operator-in-charge --sp sp0 --rev "$SP_REV" \
		--grp "$dataGrp"
	# The refusals, each writing nothing: an unknown group, an unknown pool,
	# a stale token and a present zero one, which is what an omitted --rev
	# sends.
	assert_no_write "set-grp-operator-in-charge of an unknown group" \
		gwx NOT_FOUND set-grp-operator-in-charge --sp sp0 --rev "$SP_REV" \
		--grp 0xdead
	assert_no_write "set-grp-operator-in-charge on an unknown pool" \
		gwx NOT_FOUND set-grp-operator-in-charge --sp nosuch \
		--rev "$SP_REV" --grp "$dataGrp" --operator-in-charge=false
	assert_no_write "set-grp-operator-in-charge with a stale token" \
		smoke_gwx_out ABORTED set-grp-operator-in-charge --sp sp0 \
		--rev "$((SP_REV + 9))" --grp "$dataGrp" --operator-in-charge=false
	assert_field "$SMOKE_OUT" '.message' "stale revision" \
		"the stale token's refusal"
	assert_no_write "set-grp-operator-in-charge with no --rev" \
		gwx ABORTED set-grp-operator-in-charge --sp sp0 --grp "$dataGrp" \
		--operator-in-charge=false
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" operator_in_charge)" "true" \
		"the refusals left the flag set"
	# At SP_LEVEL_NO_MIRROR, where no mirror is built and the forced
	# start is refused, the clear and a second set are taken, and a repeated
	# clear writes nothing.
	gw set-sp-level --sp sp0 --rev "$SP_REV" --level NO_MIRROR >/dev/null
	refresh_rev sp0
	out=$(gw set-grp-operator-in-charge --sp sp0 --rev "$SP_REV" \
		--grp "$dataGrp" --operator-in-charge=false)
	assert_field "$out" '.grp_id' "$dataGrp" "the clear's reply grp_id"
	assert_eq "$(sp_rev_of sp0)" "$((SP_REV + 1))" \
		"the clear at SP_LEVEL_NO_MIRROR bumps SpRev once"
	refresh_rev sp0
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" operator_in_charge)" \
		"false" "the clear at SP_LEVEL_NO_MIRROR cleared the flag"
	assert_no_write "a repeated clear" \
		gw set-grp-operator-in-charge --sp sp0 --rev "$SP_REV" \
		--grp "$dataGrp" --operator-in-charge=false
	gw set-grp-operator-in-charge --sp sp0 --rev "$SP_REV" \
		--grp "$dataGrp" >/dev/null
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" operator_in_charge)" "true" \
		"the set at SP_LEVEL_NO_MIRROR put the flag"
	assert_eq "$(sp_rev_of sp0)" "$((SP_REV + 1))" \
		"the set at SP_LEVEL_NO_MIRROR bumps SpRev once"
	refresh_rev sp0
	# The level's write leaves the group's record, and so the flag, as it
	# was; then the flag is cleared under the token that write moved.
	gw set-sp-level --sp sp0 --rev "$SP_REV" --level READWRITE >/dev/null
	refresh_rev sp0
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" operator_in_charge)" "true" \
		"the level's write left the flag as it was"
	gw set-grp-operator-in-charge --sp sp0 --rev "$SP_REV" \
		--grp "$dataGrp" --operator-in-charge=false >/dev/null
	assert_eq "$(smoke_grp_field sp0 "$dataGrp" operator_in_charge)" \
		"false" "the data group's flag ends clear"
	assert_eq "$(sp_rev_of sp0)" "$((SP_REV + 1))" \
		"the last clear bumps SpRev once"
	refresh_rev sp0

	# -------------------------------------------------------------------
	stage 18 "advance-ids: every counter moves, no revision, new ids above"
	# -------------------------------------------------------------------
	# The id step (architecture.md, Clusters; gateway.md GW19): one
	# transaction moves the three globals' next_id by IdStepStride, then one
	# per pool moves its next_id by IdStepStride, and no revision moves. sp0
	# is the cluster's one pool, so the step is exactly two store revisions.
	local dnNext cnNext spNext poolNext storeBefore revIdx
	local -a nodeRevs=()
	dnNext=$(jq_of "$(raw_key "$DNV_PREFIX dn_global $cidHex")" '.next_id')
	cnNext=$(jq_of "$(raw_key "$DNV_PREFIX cn_global $cidHex")" '.next_id')
	spNext=$(jq_of "$(raw_key "$DNV_PREFIX sp_global $cidHex")" '.next_id')
	poolNext=$(smoke_jq "$(sp_json sp0)" '.sp_conf.next_id')
	for i in 0 1 2 3; do nodeRevs+=("$(dn_rev_of "$(dn_addr "$i")")"); done
	for i in 0 1 2; do nodeRevs+=("$(cn_rev_of "$(cn_addr "$i")")"); done
	storeBefore=$(store_rev)
	out=$(gw advance-cluster-ids)
	assert_field "$out" '.cluster_id' "$CID" "advance-cluster-ids cluster_id"
	assert_field "$out" '.sp_cnt' "1" "advance-cluster-ids moved sp0 alone"
	assert_eq "$(store_rev)" "$((storeBefore + 2))" \
		"one store revision for the globals and one for sp0 (GW19)"
	assert_field "$(raw_key "$DNV_PREFIX dn_global $cidHex")" '.next_id' \
		"$((dnNext + ID_STEP_STRIDE))" "DnGlobal next_id moved by the stride"
	assert_field "$(raw_key "$DNV_PREFIX cn_global $cidHex")" '.next_id' \
		"$((cnNext + ID_STEP_STRIDE))" "CnGlobal next_id moved by the stride"
	assert_field "$(raw_key "$DNV_PREFIX sp_global $cidHex")" '.next_id' \
		"$((spNext + ID_STEP_STRIDE))" "SpGlobal next_id moved by the stride"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.next_id')" \
		"$((poolNext + ID_STEP_STRIDE))" "sp0 next_id moved by the stride"
	assert_eq "$(sp_rev_of sp0)" "$SP_REV" "advance-cluster-ids bumps no SpRev"
	revIdx=0
	for i in 0 1 2 3; do
		assert_eq "$(dn_rev_of "$(dn_addr "$i")")" "${nodeRevs[$revIdx]}" \
			"advance-cluster-ids bumps no DnRev of dn$i"
		revIdx=$((revIdx + 1))
	done
	for i in 0 1 2; do
		assert_eq "$(cn_rev_of "$(cn_addr "$i")")" "${nodeRevs[$revIdx]}" \
			"advance-cluster-ids bumps no CnRev of cn$i"
		revIdx=$((revIdx + 1))
	done
	# A thin device created after the step draws its id from the moved
	# counter, above every id the pool handed out, and goes again before the
	# teardown counts the pool's thin devices.
	out=$(gw create-td --sp sp0 --rev "$SP_REV" --name t9 --size "$TD_SIZE")
	refresh_rev sp0
	assert_field "$out" '.td_id' "$((poolNext + ID_STEP_STRIDE))" \
		"create-td t9 td_id is the moved next_id"
	out=$(gw delete-td --sp sp0 --rev "$SP_REV" --name t9)
	refresh_rev sp0
	assert_field "$out" '.td_id' "$((poolNext + ID_STEP_STRIDE))" \
		"delete-td t9 reply td_id"

	# -------------------------------------------------------------------
	stage restore "check-restore: what an agent holds, against the store"
	# -------------------------------------------------------------------
	smoke_restore_check "$spId" "$t0Id" "$t1Id"

	# -------------------------------------------------------------------
	stage 19 "reverse teardown down to an empty store"
	# -------------------------------------------------------------------
	out=$(gw delete-ns --sp sp0 --rev "$SP_REV" --nqn "$nqn" --idx 1)
	refresh_rev sp0
	assert_field "$out" '.ns_id' "$nsId" "delete-ns reply ns_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" \
		'.subsystems[$n].ns_list | length' --arg n "$nqn")" "0" \
		"the subsystem has no namespace left"
	out=$(gw delete-ss --sp sp0 --rev "$SP_REV" --nqn "$nqn")
	refresh_rev sp0
	assert_field "$out" '.ss_id' "$ssId" "delete-ss reply ss_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.nqn_list | length')" "0" \
		"sp0 nqn_list after delete-ss"
	assert_eq "$(key_count subsystem)" "0" "subsystem keys after delete-ss"
	# The CdcEntry goes in the SAME transaction: leaving it would keep dnv-cdc
	# advertising a subsystem no cntlr serves, and nvme-stas hosts would keep
	# reconnecting to it (architecture.md, Subsystems, namespaces).
	assert_eq "$(key_count cdc)" "0" "cdc keys after delete-ss"
	# The snapshot-child gate, observed: t1 is an uncreated snapshot of t0,
	# so t0 cannot go first (architecture.md, Thin devices): the primary
	# takes a snapshot from its origin's lvols, which a delete of the origin
	# would take away before the snapshot is made.
	assert_no_write "delete-td of an origin with an uncreated snapshot" \
		gwx FAILED_PRECONDITION delete-td --sp sp0 --rev "$SP_REV" --name t0
	out=$(gw delete-td --sp sp0 --rev "$SP_REV" --name t1)
	refresh_rev sp0
	assert_field "$out" '.td_id' "$t1Id" "delete-td t1 reply td_id"
	out=$(gw delete-td --sp sp0 --rev "$SP_REV" --name t0)
	refresh_rev sp0
	assert_field "$out" '.td_id' "$t0Id" "delete-td t0 reply td_id"
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.td_name_list | length')" \
		"0" "sp0 td_name_list after both deletes"
	assert_eq "$(key_count thin_device)" "0" "thin_device keys"
	local sliceId latchRev drainOut m3Side m3Addr
	sliceId=$(sp_first_slice sp0)
	# A migration is no list of the delete's precondition: the drain deletes
	# it with the pool and gives its new leg's side back (dnv-worker.md
	# SPD16). m3 is left COPYING, the state a migration whose group's mirror
	# cannot run keeps for ever.
	m3Side=$(sp_side_id sp0 data 0 0)
	dnBefore=$(smoke_dn_ledgers)
	out=$(gw create-migr --sp sp0 --rev "$SP_REV" --name m3 --src-side "$m3Side")
	refresh_rev sp0
	m3Addr=$(jq_of "$(smoke_jq "$(sp_json sp0)" '.migrs.m3 | @json')" \
		'.new_leg.side_list[0].addr_port')
	smoke_check_dn_moves "$dnBefore" "$m3Addr" \
		"-$(smoke_grp_field sp0 "$(sp_grp_id sp0 data 0)" ext_cnt)" 1 1 \
		"after create-migr m3"
	assert_eq "$(key_count migration)" "1" "migration keys before the latch"
	assert_field "$(smoke_jq "$(sp_json sp0)" '.migrs.m3 | @json')" '.state' \
		"MIGR_STATE_COPYING" "m3 copies at the latch"
	out=$(gw delete-sp --sp sp0 --rev "$SP_REV")
	assert_field "$out" '.sp_id' "$spId" "delete-sp reply sp_id"
	# gateway.md, Storage pools and GrowSlice (SPD4): delete-sp LATCHES and
	# returns. The SP is still there, flagged, with every key it implies
	# intact — that inventory shrinking is what an operator watches as
	# progress.
	refresh_rev sp0
	latchRev=$SP_REV
	assert_eq "$(smoke_jq "$(sp_json sp0)" '.sp_conf.deleting')" "true" \
		"sp0 deleting after delete-sp"
	assert_eq "$(key_count sp_conf)" "1" "sp_conf survives the latch"
	assert_eq "$(key_count cntlr)" "$SP_CNTLR_CNT" "cntlr keys survive the latch"
	assert_eq "$(key_count slice)" "$SP_SLICE_CNT" "slice keys survive the latch"
	# SPD3: a repeat delete is an OK no-op that must NOT bump — the drain is
	# already running and a bump would only invalidate every client's token.
	out=$(gw delete-sp --sp sp0 --rev "$SP_REV")
	assert_field "$out" '.sp_id' "$spId" "repeat delete-sp reply sp_id"
	refresh_rev sp0
	assert_eq "$SP_REV" "$latchRev" "a repeat delete-sp must not bump SpRev"
	# Every other mutator keeps refusing while the drain runs, and the name is
	# not reusable until the final STM removes sp_conf.
	assert_no_write "create-sp of a latched name" \
		gwx ALREADY_EXISTS create-sp --sp sp0 --cntlr-cnt "$SP_CNTLR_CNT" \
		--slice-cnt "$SP_SLICE_CNT" --init-ext-cnt "$SP_INIT_EXT"
	assert_no_write "set-sp-level on a latched SP" \
		gwx FAILED_PRECONDITION set-sp-level --sp sp0 --rev "$SP_REV" \
		--level READONLY
	assert_no_write "grow-slice on a latched SP" \
		gwx FAILED_PRECONDITION grow-slice --sp sp0 --rev "$SP_REV" \
		--slice "$sliceId" --ext "$SP_INIT_EXT"
	# The drain itself is the sp coordinator's, and this suite runs no
	# dnv-worker: `wctl drain-sp` is the worker-role stand-in, the same kind of
	# write as `wctl set-provisioned` and `wctl set-created` above. The REAL
	# coordinator driving a real drain — restart included — is
	# the drain case of dnv-worker.md, Integration test plan, Cases.
	drainOut=$(wctl drain-sp --sp sp0)
	assert_field "$drainOut" '.sp_id' "$(printf '%016x' "$spId")" \
		"drain-sp echoes the sp_id"
	assert_eq "$(jq_of "$drainOut" '.steps')" "$((3 + SP_SLICE_CNT))" \
		"the drain took D1 + the migration batch + one batch per slice + D3"
	assert_eq "$(jq_of "$drainOut" '.migr_cnt')" "1" \
		"the drain deleted m3"
	assert_eq "$(jq_of "$drainOut" '.slice_cnt')" "$SP_SLICE_CNT" \
		"the drain emptied every slice"
	assert_eq "$(jq_of "$drainOut" '.sp_deleted')" "true" \
		"the drain reached its final STM"
	# gateway.md, Storage pools and GrowSlice: every key the SP implied is
	# gone, and the whole footprint returns to the nodes — one write, one
	# capacity key and one revision bump per node per transaction that
	# touched it.
	assert_eq "$(key_count sp_conf)" "0" "sp_conf keys after the drain"
	assert_eq "$(key_count sp_rev)" "0" "sp_rev keys after the drain"
	assert_eq "$(key_count sp_id_to_name)" "0" "sp_id_to_name keys"
	assert_eq "$(key_count cntlr)" "0" "cntlr keys after the drain"
	assert_eq "$(key_count slice)" "0" "slice keys after the drain"
	assert_eq "$(key_count migration)" "0" "migration keys after the drain"
	global=$(raw_key "$DNV_PREFIX sp_global $cidHex")
	assert_eq "$(jq_of "$global" '.shard_bucket | add')" "0" \
		"SpGlobal Σbucket after the drain"
	# GW12: the bucket shrinks, next_id never rewinds — a deleted sp_id must
	# never come back. It stands where stage 18's id step moved it.
	assert_field "$global" '.next_id' "$((2 + ID_STEP_STRIDE))" \
		"SpGlobal next_id never rewinds"
	assert_eq "$(smoke_dn_free_sum)" "$((4 * DN_EXTENTS))" \
		"Σ DN free fully restored"
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		assert_eq "$(dn_free "$addr")" "$DN_EXTENTS" "$addr free after delete-sp"
		assert_eq "$(smoke_jq "$(dn_json "$addr")" '.side_ptr_list | length')" \
			"0" "$addr side_ptr_list after delete-sp"
		assert_eq "$(smoke_cap_free dn_capacity "$addr")" "$DN_EXTENTS" \
			"$addr dn_capacity key after delete-sp"
	done
	for i in 0 1 2; do
		addr=$(cn_addr "$i")
		assert_eq "$(cn_free "$addr")" "$CN_EXTENTS" "$addr free after delete-sp"
		assert_eq "$(smoke_jq "$(cn_json "$addr")" '.cntlr_ptr_list | length')" \
			"0" "$addr cntlr_ptr_list after delete-sp"
		assert_eq "$(smoke_cap_free cn_capacity "$addr")" "$CN_EXTENTS" \
			"$addr cn_capacity key after delete-sp"
	done
	# A node delete asks the node's agent, which must prove the node clean
	# (architecture.md, Disk nodes): each fake is planted with the answer of
	# an agent that has applied the node's emptied state and swept it.
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		rev=$(dn_rev_of "$addr")
		plant_clean_node "$(dn_dir "$i")" dn "$((i + 1))" "$rev" \
			"$DN_EXTENTS"
		out=$(gw delete-dn --addr "$addr" --rev "$rev")
		assert_field "$out" '.dn_id' "$((i + 1))" "delete-dn $addr reply dn_id"
	done
	assert_eq "$(key_count dn_conf)" "0" "dn_conf keys after the DN teardown"
	assert_eq "$(key_count dn_capacity)" "0" "dn_capacity keys after the teardown"
	assert_eq "$(key_count dn_rev)" "0" "dn_rev keys after the teardown"
	global=$(raw_key "$DNV_PREFIX dn_global $cidHex")
	assert_eq "$(jq_of "$global" '.shard_bucket | add')" "0" "DnGlobal Σbucket"
	assert_field "$global" '.next_id' "$((5 + ID_STEP_STRIDE))" \
		"DnGlobal next_id never rewinds"
	for i in 0 1 2; do
		addr=$(cn_addr "$i")
		rev=$(cn_rev_of "$addr")
		plant_clean_node "$(cn_dir "$i")" cn "$((i + 1))" "$rev"
		out=$(gw delete-cn --addr "$addr" --rev "$rev")
		assert_field "$out" '.cn_id' "$((i + 1))" "delete-cn $addr reply cn_id"
	done
	assert_eq "$(key_count cn_conf)" "0" "cn_conf keys after the CN teardown"
	assert_eq "$(key_count cn_capacity)" "0" "cn_capacity keys after the teardown"
	assert_eq "$(key_count cn_rev)" "0" "cn_rev keys after the teardown"
	global=$(raw_key "$DNV_PREFIX cn_global $cidHex")
	assert_eq "$(jq_of "$global" '.shard_bucket | add')" "0" "CnGlobal Σbucket"
	assert_field "$global" '.next_id' "$((4 + ID_STEP_STRIDE))" \
		"CnGlobal next_id never rewinds"
	# The emptiness gate is Σbucket == 0 on all three globals (architecture.md,
	# Clusters), and the four keys the cluster is made of go together.
	out=$(gw delete-cluster)
	assert_field "$out" '.cluster_id' "$CID" "delete-cluster echoes the cluster_id"
	assert_eq "$(key_count dnv)" "0" "the whole dnv prefix is empty"
}

# smoke_restore_check is the restore check of architecture.md, Controller
# nodes, CheckControllerNodeRestore, on the store as the id step of stage 18
# leaves it, which is where an operator runs it after an etcd restore: the
# primary's controller node fake is planted with the desired state an agent
# would hold, since no worker runs to send it one, and the check is read
# back. First the agent holds sp0 at its stored revision: the pool is the
# same. Then it holds sp0 one revision ahead, over the stored layout (its
# slices and the clones the worker sends, SENT_CLONES; sp0 has no open
# repair and no migration by then),
# with t0, a thin device the store lacks and not t1, and a cntlr of a pool
# the store does not have: sp0 is older, its lost thin device listed, and
# t1 listed as coming back; the other pool is new, its subsystem's NQN
# passed on. The check writes nothing.
smoke_restore_check() { # <sp0 id> <t0 td_id> <t1 td_id>
	local spId=$1 t0Id=$2 t1Id=$3
	local primary cntlrId cnAddr cnDir cnId sp out row sss
	primary=$(sp_primary_cntlr sp0)
	cntlrId=${primary%% *}
	cnAddr=${primary##* }
	cnDir=$(cn_dir_of "$cnAddr")
	cnId=$(cn_id_of "$cnAddr")
	sp=$(sp_json sp0)
	# The held request one revision ahead carries the stored subsystems as
	# they are, so each namespace the store serves is one the agent holds,
	# serving or parked as stored: a namespace it lacked would read as
	# deleted since the backup, and one it held parked as parked, each a
	# reason the pool may break (architecture.md, Controller nodes,
	# CheckControllerNodeRestore).
	sss=$(jq_of "$(gw list-sss --sp sp0)" '.nqn_to_subsystem // {}')
	# The held layout planted below is the stored slices and clones alone:
	# the check counts the new legs of open repairs and migrations too, and
	# sp0 has none left by now.
	assert_eq "$(smoke_jq "$sp" '.sp_conf.repair_name_list | length')" "0" \
		"check-restore: sp0 holds no open repair"
	assert_eq "$(smoke_jq "$sp" '.sp_conf.migr_name_list | length')" \
		"0" "check-restore: sp0 holds no migration"
	set_state "$cnDir" <<EOF
{"objects":{
  "cn":{"revision":1,"request":{"cluster_id":"$CID","cn_id":"$cnId",
        "revision":"1",
        "cntlr_pointer_list":[{"sp_id":"$spId","cntlr_id":"$cntlrId"}]}},
  "cntlr $spId:$cntlrId":{"revision":$SP_REV,"request":{
        "cluster_id":"$CID","cn_id":"$cnId",
        "cntlr_pointer":{"sp_id":"$spId","cntlr_id":"$cntlrId"},
        "revision":"$SP_REV","cntlr":{"primary":true}}}}}
EOF
	assert_no_write "check-restore of a node whose agent holds the store" \
		faults_gwx_out OK check-restore --addr "$cnAddr"
	out=$FAULTS_OUT
	assert_field "$out" '.restored_cn_id' "$cnId" "check-restore restored node"
	assert_field "$out" '.pool_list | length' "1" "check-restore: one pool"
	assert_field "$out" '.pool_list[0].verdict' "RESTORE_VERDICT_SAME" \
		"check-restore: sp0 at its stored revision is the same"
	assert_field "$out" '.pool_list[0].sp_name' "sp0" "check-restore sp_name"

	set_state "$cnDir" <<EOF
{"objects":{
  "cn":{"revision":2,"request":{"cluster_id":"$CID","cn_id":"$cnId",
        "revision":"2",
        "cntlr_pointer_list":[{"sp_id":"$spId","cntlr_id":"$cntlrId"},
                              {"sp_id":"4242","cntlr_id":"1"}]}},
  "cntlr $spId:$cntlrId":{"revision":$((SP_REV + 1)),"request":{
        "cluster_id":"$CID","cn_id":"$cnId",
        "cntlr_pointer":{"sp_id":"$spId","cntlr_id":"$cntlrId"},
        "revision":"$((SP_REV + 1))","cntlr":{"primary":true},
        "id_to_slice":$(smoke_jq "$sp" '.slices'),
        "clone_list":$(smoke_jq "$sp" "$SENT_CLONES"),
        "td_list":[{"td_id":"$t0Id","size":"$TD_SIZE"},
                   {"td_id":"999999","size":"$TD_SIZE"}],
        "nqn_to_subsystem":$sss}},
  "cntlr 4242:1":{"revision":3,"request":{
        "cluster_id":"$CID","cn_id":"$cnId",
        "cntlr_pointer":{"sp_id":"4242","cntlr_id":"1"},"revision":"3",
        "td_list":[{"td_id":"1","size":"$TD_SIZE"}],
        "nqn_to_subsystem":{"$NQN_PREFIX:pvc-gone":{}}}}}}
EOF
	assert_no_write "check-restore of a node whose agent holds more" \
		faults_gwx_out OK check-restore --addr "$cnAddr"
	out=$FAULTS_OUT
	assert_field "$out" '.pool_list | length' "2" "check-restore: two pools"
	row=$(jq_of "$out" ".pool_list[] | select(.sp_id == \"$spId\") | @json")
	assert_field "$row" '.verdict' "RESTORE_VERDICT_OLDER" \
		"check-restore: sp0 one revision ahead is older (reasons: $(jq_of "$row" '.break_reason_list // [] | @json'))"
	assert_field "$row" '.break_reason_list // [] | length' "0" \
		"check-restore: sp0 one revision ahead gives no reason it may break"
	assert_field "$row" '.held_side_cnt == .restored_side_cnt and
		(.held_side_cnt | tonumber) > 0' "true" \
		"check-restore: sp0's held layout counts the stored sides"
	assert_field "$row" '[.lost_td_list[] | "\(.td_id) \(.size) \(.created)"] | @json' \
		"[\"999999 $TD_SIZE false\"]" \
		"check-restore: the lost thin device, as the agent holds it"
	assert_field "$row" '[.returning_td_list[] | .td_id] | @json' \
		"[\"$t1Id\"]" "check-restore: t1 comes back"
	row=$(jq_of "$out" '.pool_list[] | select(.sp_id == "4242") | @json')
	assert_field "$row" '.verdict' "RESTORE_VERDICT_NEW" \
		"check-restore: a pool the store lacks is new"
	assert_field "$row" '.nqn_list | @json' "[\"$NQN_PREFIX:pvc-gone\"]" \
		"check-restore: the new pool's NQN"
	assert_field "$row" '.lost_td_list | length' "1" \
		"check-restore: the new pool's thin device is lost"
	reset_state "$cnDir"
}

# ---------------------------------------------------------------------------
# Case A — `parallel` (Integration test plan, Cases): 3 gateways, disjoint
# resources
# ---------------------------------------------------------------------------
#
# Every wave below is ONE `race` invocation whose --targets names all three
# instances, so the jobs round-robin across gw0/gw1/gw2 and are released
# together against race's barrier (Integration test plan,
# The driver, `gatewayctl`). That is the disjoint half of claim (b)
# (Integration test plan, What the suite proves):
# work that shares no object must ALL succeed, and the state the jobs DO share
# — the three *Global counters, the per-DN and per-CN ledgers, the capacity
# index (architecture.md, Capacity index keys) — must land exactly where a
# sequential run would have left it.
# The gateways are stateless (GW1): correctness here rests entirely on
# RunSTM's serializable-snapshot isolation plus the tokens of architecture.md,
# Revision keys and the sync fan-out.
#
# Token discipline (Integration test plan, What a pass means): every SP-scoped
# wave fetches one token PER SP through the gateway's own read path, in the
# PARENT shell, and bakes it into that job's line before the wave is released.
# The harness's cached $SP_REV is deliberately never used in this case — it
# holds ONE SP's token and this case drives ten of them at once — so
# `refresh_rev` has nothing to refresh here.

# parallel_race releases one wave. Jobs arrive as JSON lines on stdin and the
# result array comes back on stdout; ssh forwards our stdin to gatewayctl on
# the server, so the wave never touches a temporary file.
#
# --timeout 30 rather than gatewayctl's default: ten allocating RPCs contend
# on the same four DN and three CN keys, and GW9 re-runs a whole candidate unit
# (scan + STM) after every "candidate changed", so a job's WALL time is a
# retry queue, not one round trip. The timeout must not be the thing that
# decides a wave (Integration test plan, What the suite proves: this suite
# asserts correctness, never latency). Nor must GW9's round cap
# (common.MaxCandidateRoundCnt), and it cannot: a job loses a round only to
# another job's commit, and a wave holds PAR_CLIENTS jobs, fewer than the cap.
parallel_race() { # jobs on stdin -> the race result array on stdout
	sshw "$WORK/bin/gatewayctl --cluster $CLUSTER --trace-id $TRACE" \
		"--timeout 30 race --targets" \
		"$(gw_addr 0),$(gw_addr 1),$(gw_addr 2)"
}

# parallel_race_codes is the histogram of a wave's outcome codes. It goes into
# the LABEL of the OK-count assertion, so a failing wave names what the other
# jobs actually returned instead of just "got 9, want 10".
parallel_race_codes() { # <race array>
	jq_of "$1" '[.[] | .code] | group_by(.) | map({(.[0]): length}) | add | @json'
}

parallel_ok_cnt() { # <race array>
	jq_of "$1" '[.[] | select(.code == "OK")] | length'
}

# The identity plan for this case: spA0..spA9, one td `t0`, one
# subsystem `<prefix>:<cluster>:<sp>:ss0` and one namespace at ns_idx 1 per SP.
parallel_sp() { printf 'spA%d' "$1"; }
parallel_nqn() { printf '%s:%s:%s:ss0' "$NQN_PREFIX" "$CLUSTER" "$(parallel_sp "$1")"; }

# parallel_global reads one of the three cluster-wide counters as ground truth.
parallel_global() { # <dn|cn|sp>
	wctl get --key "$DNV_PREFIX ${1}_global $(printf '%016x' "$CID")"
}

# parallel_bucket_sum is Σ shard_bucket of one global: the number of live
# objects of that kind, spread over the 256 shards. `// 0` because an
# all-consumed bucket is still 256 entries but `add` on an empty list is null.
parallel_bucket_sum() { # <global json>
	jq_of "$1" '((.shard_bucket // []) | add) // 0'
}

# parallel_node_rev reads a node's *Rev key — the token (architecture.md,
# Revision keys and the sync fan-out) — straight from
# etcd. The key is addressed by id + shard, both of which live in the conf the
# caller already fetched, so this stays one extra read per node.
parallel_node_rev() { # <dn|cn> <DnConf|CnConf json>
	wctl get-rev "$1" --id "$(jq_of "$2" ".${1}_id")" \
		--shard "$(printf '%02x' "$(jq_of "$2" '.shard_code')")"
}

# parallel_sp_rev reads an SP's SpRev key as ground truth. (`wctl get-sp`'s
# `store_rev` is etcd's own revision, NOT the token (architecture.md,
# Revision keys and the sync fan-out), so it can never
# stand in for this.)
parallel_sp_rev() { # <sp name>
	local conf
	conf=$(sp_json "$1")
	wctl get-rev sp --id "$(jq_of "$conf" '.sp_conf.sp_id')" \
		--shard "$(printf '%02x' "$(jq_of "$conf" '.sp_conf.shard_code')")"
}

# parallel_cap_key_cnt counts the capacity keys that name exactly this node at
# exactly this free count. The capacity index puts free_ext_cnt INTO the key
# (as %016x; architecture.md, Capacity index keys) so the DN and CN scans
# (architecture.md, Finding DN candidates and Finding CN candidates) need no
# point reads, which means a stale key is a silent
# allocator bug that no *Conf assertion would ever catch — hence rebuilding the
# key's tail from the conf and demanding exactly one match. The bin field of a
# dn_capacity key is not rebuilt: matching the " <free> <addr>" tail pins the
# whole distinguishing part of the key without duplicating the binning of
# architecture.md, DN bins.
parallel_cap_key_cnt() { # <list-keys output> <free_ext_cnt> <addr_port>
	printf '%s\n' "$1" | grep -c -F -- "$(printf ' %016x %s' "$2" "$3")" || true
}

case_parallel() {
	CASE=parallel

	local out wave i sp nqn rev addr conf keys used
	local sp_ids="" td_ids=""

	# -------------------------------------------------------------------
	stage 1 "create-cluster itgw on gw0"
	# -------------------------------------------------------------------
	# The one sequential step: every later wave needs the cluster's four keys
	# to exist, and case S stage 1 already proves the RPC's full write set, so
	# here only the preconditions the waves depend on are re-asserted.
	new_cluster

	conf=$(wctl get --key "$(cluster_key)")
	assert_ne "$(jq_of "$conf" '.creation_epoch')" "0" "cluster_conf creation_epoch"
	for i in dn cn sp; do
		out=$(parallel_global "$i")
		assert_field "$out" '.next_id' "1" "${i}_global next_id at cluster creation"
		assert_eq "$(jq_of "$out" '.shard_bucket | length')" "256" \
			"${i}_global shard_bucket length"
		assert_eq "$(parallel_bucket_sum "$out")" "0" \
			"${i}_global Σ shard_bucket at cluster creation"
	done
	# ③ the gateway's own read path agrees with etcd.
	out=$(gw get-cluster)
	assert_field "$out" '.cluster_id' "$CID" "get-cluster cluster_id"
	assert_field "$out" '.dn_global.next_id' "1" "get-cluster dn_global next_id"

	# -------------------------------------------------------------------
	stage 2 "one wave: 4 create-dn + 3 create-cn across gw0-2"
	# -------------------------------------------------------------------
	# Seven jobs on seven disjoint addr_ports, but all four DN jobs mint their
	# dn_id out of the SAME dn_global key and all three CN jobs out of the same
	# cn_global — so this wave is exactly the "disjoint work, shared counter"
	# shape. Ids are asserted as a SET, never per job: which instance served
	# which addr_port is not defined, and a test that pinned it would be
	# asserting the round-robin rather than the invariant.
	wave=""
	for i in 0 1 2 3; do
		wave+=$(printf '{"op":"create-dn","params":{"addr":"%s","location":"%s","tr-svc-id":"%s"}}' \
			"$(dn_addr "$i")" "$(dn_loc "$i")" "$(dn_svcid "$i")")$'\n'
	done
	for i in 0 1 2; do
		wave+=$(printf '{"op":"create-cn","params":{"addr":"%s","location":"%s","tr-svc-id":"%s"}}' \
			"$(cn_addr "$i")" "$(cn_loc "$i")" "$(cn_svcid "$i")")$'\n'
	done
	out=$(printf '%s' "$wave" | parallel_race)

	assert_eq "$(parallel_ok_cnt "$out")" "7" \
		"node wave: OK jobs (codes $(parallel_race_codes "$out"))"
	# The id sets: four DNs got 1..4 and three CNs got 1..3, in some order.
	# A duplicate or a gap here is the classic lost-update of a counter read
	# and written by three instances at once.
	assert_eq "$(jq_of "$out" \
		'[.[] | select(.op == "create-dn") | .reply.dn_id | tonumber] | sort | @json')" \
		'[1,2,3,4]' "node wave: the dn_id set"
	assert_eq "$(jq_of "$out" \
		'[.[] | select(.op == "create-cn") | .reply.cn_id | tonumber] | sort | @json')" \
		'[1,2,3]' "node wave: the cn_id set"

	# ② ground truth per node: the conf and the rev key, the keys
	# CreateDiskNode writes beside its global, and no capacity key until the
	# suite plays each DN's format mark (architecture.md, Disk nodes), one
	# DN at a time: the mark is the dn worker's write, not the gateway's
	# under test. A CN's three keys come with its create (architecture.md,
	# Controller nodes).
	keys=$(wctl list-keys --prefix dn_capacity)
	assert_eq "$(printf '%s' "$keys" | grep -c . || true)" "0" \
		"node wave: no dn_capacity key before the format marks"
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		conf=$(dn_json "$addr")
		assert_field "$conf" '.formatted' "false" "$addr: formatted at its create"
		out=$(parallel_node_rev dn "$conf")
		assert_field "$out" '.revision' "1" "$addr: dn_rev at its create"
		format_dn "$addr"
	done
	keys=$(wctl list-keys --prefix dn_capacity)
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		conf=$(dn_json "$addr")
		assert_ne "$(jq_of "$conf" '.dn_id')" "0" "$addr: dn_id"
		assert_field "$conf" '.total_ext_cnt' "$DN_EXTENTS" "$addr: total_ext_cnt"
		assert_field "$conf" '.free_ext_cnt' "$DN_EXTENTS" "$addr: free_ext_cnt"
		assert_field "$conf" '.location' "$(dn_loc "$i")" "$addr: location"
		assert_field "$conf" '.nvme_tr_conf.tr_svc_id' "$(dn_svcid "$i")" \
			"$addr: tr_svc_id"
		assert_field "$conf" '.disabled' "false" "$addr: disabled"
		assert_eq "$(jq_of "$conf" '.side_ptr_list | length')" "0" \
			"$addr: side_ptr_list on a fresh DN"
		assert_eq "$(parallel_cap_key_cnt "$keys" "$DN_EXTENTS" "$addr")" "1" \
			"$addr: its dn_capacity key at free $DN_EXTENTS"
		# Every rev starts at 1, and the format mark bumps it once
		# (architecture.md, Revision keys and the sync fan-out); it is the
		# token the SP waves will consume, and a node created twice would show
		# up here as a 3.
		out=$(parallel_node_rev dn "$conf")
		assert_field "$out" '.revision' "2" "$addr: dn_rev revision"
		assert_field "$out" '.addr_port' "$addr" "$addr: dn_rev addr_port"
		# ③ read-back through the gateway.
		out=$(gw get-dn --addr "$addr")
		assert_field "$out" '.dn_conf.free_ext_cnt' "$DN_EXTENTS" \
			"$addr: get-dn free_ext_cnt"
		assert_field "$out" '.dn_rev.revision' "2" "$addr: get-dn dn_rev"
	done
	keys=$(wctl list-keys --prefix cn_capacity)
	for i in 0 1 2; do
		addr=$(cn_addr "$i")
		conf=$(cn_json "$addr")
		assert_ne "$(jq_of "$conf" '.cn_id')" "0" "$addr: cn_id"
		# The fakes answer GetCnSize with 0, which is what makes the gateway
		# apply DefaultCnCap (CN_EXTENTS at EXTENT_SIZE; architecture.md,
		# Size → extents).
		assert_field "$conf" '.total_ext_cnt' "$CN_EXTENTS" "$addr: total_ext_cnt"
		assert_field "$conf" '.free_ext_cnt' "$CN_EXTENTS" "$addr: free_ext_cnt"
		assert_field "$conf" '.location' "$(cn_loc "$i")" "$addr: location"
		assert_eq "$(jq_of "$conf" '.cntlr_ptr_list | length')" "0" \
			"$addr: cntlr_ptr_list on a fresh CN"
		assert_eq "$(parallel_cap_key_cnt "$keys" "$CN_EXTENTS" "$addr")" "1" \
			"$addr: its cn_capacity key at free $CN_EXTENTS"
		out=$(parallel_node_rev cn "$conf")
		assert_field "$out" '.revision' "1" "$addr: cn_rev revision"
		assert_field "$out" '.addr_port' "$addr" "$addr: cn_rev addr_port"
		out=$(gw get-cn --addr "$addr")
		assert_field "$out" '.cn_conf.free_ext_cnt' "$CN_EXTENTS" \
			"$addr: get-cn free_ext_cnt"
		assert_field "$out" '.cn_rev.revision' "1" "$addr: get-cn cn_rev"
	done
	assert_eq "$(key_count dn_capacity)" "4" "dn_capacity keys after the wave"
	assert_eq "$(key_count cn_capacity)" "3" "cn_capacity keys after the wave"

	# The shared counters, which is where a concurrency bug would actually
	# show: next_id 5/4 means each of the seven jobs advanced it exactly once,
	# Σbucket 4/3 that each also claimed exactly one shard slot (GW12).
	out=$(parallel_global dn)
	assert_field "$out" '.next_id' "5" "dn_global next_id after 4 create-dn"
	assert_eq "$(parallel_bucket_sum "$out")" "4" "dn_global Σ shard_bucket"
	out=$(parallel_global cn)
	assert_field "$out" '.next_id' "4" "cn_global next_id after 3 create-cn"
	assert_eq "$(parallel_bucket_sum "$out")" "3" "cn_global Σ shard_bucket"

	# ③ the gateway lists exactly the seven nodes.
	assert_eq "$(jq_of "$(gw list-dns)" '.addr_port | length')" "4" "list-dns"
	assert_eq "$(jq_of "$(gw list-cns)" '.addr_port | length')" "3" "list-cns"

	# The whole-store baseline step 6 must come back to: 1 cluster_conf + 3
	# globals + 4×(dn_conf, dn_capacity, dn_rev) + 3×(cn_conf, cn_capacity,
	# cn_rev) = 25 keys. Captured here so the final audit compares against
	# what this case actually built, not against a number in a comment.
	local base_keys
	base_keys=$(key_count dnv)
	assert_eq "$base_keys" "25" "keys in the store after the node wave"

	# -------------------------------------------------------------------
	stage 3 "one wave: 10 create-sp spA0..spA9"
	# -------------------------------------------------------------------
	# Ten allocating RPCs against four DNs and three CNs at once. Each one
	# scans the capacity index outside its STM and commits inside it, so most
	# of them WILL lose a candidate unit to a neighbour; GW9 re-runs
	# the unit and never surfaces "candidate changed", so the only correct
	# outcome is ten OKs and an exact ledger.
	wave=""
	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		wave+=$(printf '{"op":"create-sp","params":{"sp":"%s","cntlr-cnt":%s,"slice-cnt":%s,"init-ext-cnt":%s}}' \
			"$(parallel_sp "$i")" "$SP_CNTLR_CNT" "$SP_SLICE_CNT" \
			"$SP_INIT_EXT")$'\n'
	done
	out=$(printf '%s' "$wave" | parallel_race)

	assert_eq "$(parallel_ok_cnt "$out")" "$PAR_CLIENTS" \
		"sp wave: OK jobs (codes $(parallel_race_codes "$out"))"
	sp_ids=$(jq_of "$out" '[.[] | .reply.sp_id | tonumber] | sort | @json')
	assert_eq "$(jq_of "$out" '[.[] | .reply.sp_id] | unique | length')" \
		"$PAR_CLIENTS" "sp wave: sp_ids are a $PAR_CLIENTS-set"
	out=$(parallel_global sp)
	assert_field "$out" '.next_id' "$((PAR_CLIENTS + 1))" \
		"sp_global next_id after $PAR_CLIENTS create-sp"
	assert_eq "$(parallel_bucket_sum "$out")" "$PAR_CLIENTS" \
		"sp_global Σ shard_bucket"

	# AGGREGATE accounting. Which DN carries which leg is the allocator's
	# choice (the scan of architecture.md, Finding DN candidates, walks the
	# bins, and ten concurrent scans see ten different
	# stores), so the per-node numbers are NOT predictable — but the total is:
	# every SP charges SP_EXT_COST extents, its footprint once per leg, and
	# nothing else may have moved.
	used=0
	for i in 0 1 2 3; do
		used=$((used + DN_EXTENTS - $(dn_free "$(dn_addr "$i")")))
	done
	assert_eq "$used" "$((PAR_CLIENTS * SP_EXT_COST))" \
		"Σ over the DNs of (total − free) after $PAR_CLIENTS SPs"
	# The CN side of the same identity: every cntlr is charged the SP's WHOLE
	# footprint, SP_FOOTPRINT (architecture.md, Per-operation allocation), and
	# each SP has SP_CNTLR_CNT of them, so the CNs carry cntlr_cnt × footprint
	# per SP.
	used=0
	for i in 0 1 2; do
		used=$((used + CN_EXTENTS - $(cn_free "$(cn_addr "$i")")))
	done
	assert_eq "$used" "$((PAR_CLIENTS * SP_CNTLR_CNT * SP_FOOTPRINT))" \
		"Σ over the CNs of (total − free) after $PAR_CLIENTS SPs"

	# The capacity key must have been rewritten to the node's new free count
	# by every single one of the ten commits that touched it (architecture.md,
	# Capacity index keys).
	keys=$(wctl list-keys --prefix dn_capacity)
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		assert_eq "$(parallel_cap_key_cnt "$keys" "$(dn_free "$addr")" "$addr")" \
			"1" "$addr: dn_capacity key matches its DnConf free count"
	done
	assert_eq "$(key_count dn_capacity)" "4" "dn_capacity keys after the sp wave"
	keys=$(wctl list-keys --prefix cn_capacity)
	for i in 0 1 2; do
		addr=$(cn_addr "$i")
		assert_eq "$(parallel_cap_key_cnt "$keys" "$(cn_free "$addr")" "$addr")" \
			"1" "$addr: cn_capacity key matches its CnConf free count"
	done
	assert_eq "$(key_count cn_capacity)" "3" "cn_capacity keys after the sp wave"

	# Per SP: the complete write set (gateway.md, Storage pools and GrowSlice;
	# verify_sp is the mechanical form of case D stage 3's "either the whole
	# write set or no key at all"), plus the token, which must be 1 — a second
	# bump would mean something wrote this SP twice.
	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		verify_sp "$sp"
		assert_field "$(parallel_sp_rev "$sp")" '.revision' "1" \
			"$sp: sp_rev revision after creation"
		assert_eq "$(gw_sp_rev "$sp")" "1" "$sp: get-sp sp_rev read-back"
	done
	assert_eq "$(jq_of "$(gw list-sps)" '.sp_name | length')" "$PAR_CLIENTS" \
		"list-sps after the sp wave"

	# -------------------------------------------------------------------
	stage 4 "one wave: 10 create-td, one per SP"
	# -------------------------------------------------------------------
	# The first token-carrying wave. Each job gets ITS OWN SP's token, read
	# here in the parent shell one `get-sp` at a time and baked into the job
	# line — GW6: a wrong token can never match, so a wave built
	# from one shared token would be nine ABORTEDs. The tokens are sent as
	# JSON strings, not numbers: race's params decode through float64 and a
	# uint64 token has no business going near a float.
	local tdId
	wave=""
	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		rev=$(gw_sp_rev "$sp")
		wave+=$(printf '{"op":"create-td","params":{"sp":"%s","rev":"%s","name":"t0","size":%s}}' \
			"$sp" "$rev" "$TD_SIZE")$'\n'
	done
	out=$(printf '%s' "$wave" | parallel_race)

	assert_eq "$(parallel_ok_cnt "$out")" "$PAR_CLIENTS" \
		"td wave: OK jobs (codes $(parallel_race_codes "$out"))"
	# td_id comes from the SP's OWN next_id counter
	# (architecture.md, Globals: id allocation + shard buckets), not from a
	# cluster-wide one, so ten SPs of identical shape mint the SAME td_id —
	# and that is the assertion: one distinct value, not ten. Only the
	# cluster-scoped ids of step 2 (dn_id, cn_id, sp_id) are a set.
	assert_eq "$(jq_of "$out" '[.[] | .reply.td_id] | unique | length')" \
		"1" "td wave: every SP mints the same td_id from its own counter"
	tdId=$(jq_of "$out" '[.[] | .reply.td_id] | unique | .[0]')
	assert_ne "$tdId" "0" "td wave: td_id is never the reserved 0"
	assert_eq "$(key_count thin_device)" "$PAR_CLIENTS" "thin_device keys"

	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		conf=$(sp_json "$sp")
		assert_eq "$(jq_of "$conf" '.tds | keys | @json')" '["t0"]' \
			"$sp: the stored td set"
		assert_field "$conf" '.tds.t0.size' "$TD_SIZE" "$sp: t0 size"
		# created is the sp-worker's flip (Integration test plan,
		# The etcd verification, `workerctl`) and no worker runs in this suite,
		# so it must still be false.
		assert_field "$conf" '.tds.t0.created' "false" "$sp: t0 created"
		assert_eq "$(jq_of "$conf" '.sp_conf.td_name_list | @json')" '["t0"]' \
			"$sp: td_name_list"
		# One mutation, one bump: the token must be exactly 2
		# (architecture.md, Revision keys and the sync fan-out).
		assert_eq "$(sp_rev_of "$sp")" "2" "$sp: sp_rev after create-td"
		# ③ the gateway's list agrees with the etcd row.
		assert_field "$(gw list-tds --sp "$sp")" '.name_to_td.t0.td_id' \
			"$(jq_of "$conf" '.tds.t0.td_id')" "$sp: list-tds td_id"
	done

	# -------------------------------------------------------------------
	stage 5 "two waves: 10 create-ss, then 10 create-ns"
	# -------------------------------------------------------------------
	# Two waves, not one: both mutate the same ten SPs, so the second needs
	# tokens minted by the first. Refetching them between the waves is the
	# documented client protocol (Integration test plan, What a pass means)
	# and the reason this stage cannot be collapsed.
	wave=""
	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		rev=$(gw_sp_rev "$sp")
		wave+=$(printf '{"op":"create-ss","params":{"sp":"%s","rev":"%s","nqn":"%s"}}' \
			"$sp" "$rev" "$(parallel_nqn "$i")")$'\n'
	done
	out=$(printf '%s' "$wave" | parallel_race)

	assert_eq "$(parallel_ok_cnt "$out")" "$PAR_CLIENTS" \
		"ss wave: OK jobs (codes $(parallel_race_codes "$out"))"
	assert_eq "$(key_count subsystem)" "$PAR_CLIENTS" "subsystem keys"
	# The CdcEntry is written by CreateSubsystem itself, because the entry IS
	# the desired discovery state, not a projection dnv-cdc computes later.
	assert_eq "$(key_count cdc)" "$PAR_CLIENTS" "CdcEntry keys after the ss wave"

	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		nqn=$(parallel_nqn "$i")
		conf=$(sp_json "$sp")
		assert_eq "$(jq_of "$conf" '.subsystems | keys | length')" "1" \
			"$sp: one subsystem"
		# [D2]: serial = %016x(ss_id), model = "dnv" — the host-visible
		# identity is derived from the id that outlives every cntlr. The
		# result array is ordered by input index, so job i IS spA<i>.
		assert_field "$conf" ".subsystems[\"$nqn\"].serial" \
			"$(printf '%016x' "$(jq_of "$out" ".[$i].reply.ss_id")")" \
			"$sp: subsystem serial"
		assert_field "$conf" ".subsystems[\"$nqn\"].model" "dnv" \
			"$sp: subsystem model"
		assert_eq "$(jq_of "$conf" '.sp_conf.nqn_list | length')" "1" \
			"$sp: nqn_list"
		assert_eq "$(sp_rev_of "$sp")" "3" "$sp: sp_rev after create-ss"
	done

	wave=""
	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		rev=$(gw_sp_rev "$sp")
		wave+=$(printf '{"op":"create-ns","params":{"sp":"%s","rev":"%s","nqn":"%s","idx":1,"td":"t0"}}' \
			"$sp" "$rev" "$(parallel_nqn "$i")")$'\n'
	done
	out=$(printf '%s' "$wave" | parallel_race)

	assert_eq "$(parallel_ok_cnt "$out")" "$PAR_CLIENTS" \
		"ns wave: OK jobs (codes $(parallel_race_codes "$out"))"
	# A namespace changes no transport and no host list, so the discovery log
	# is untouched: still exactly one CdcEntry per subsystem.
	assert_eq "$(key_count cdc)" "$PAR_CLIENTS" "CdcEntry keys after the ns wave"

	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		nqn=$(parallel_nqn "$i")
		conf=$(sp_json "$sp")
		assert_eq "$(jq_of "$conf" ".subsystems[\"$nqn\"].ns_list | length")" "1" \
			"$sp: one namespace"
		# ns_idx is uint32 => a JSON number; td_id is uint64 => a string. The
		# namespace stores the td's ID, never its name, so a recreated td can
		# never silently repoint it (architecture.md, Subsystems, namespaces).
		assert_field "$conf" ".subsystems[\"$nqn\"].ns_list[0].ns_idx" "1" \
			"$sp: ns_idx"
		assert_field "$conf" ".subsystems[\"$nqn\"].ns_list[0].td_id" \
			"$(jq_of "$conf" '.tds.t0.td_id')" "$sp: the ns points at t0"
		assert_field "$conf" ".subsystems[\"$nqn\"].ns_list[0].suspended" \
			"false" "$sp: ns suspended default"
		assert_eq "$(sp_rev_of "$sp")" "4" "$sp: sp_rev after create-ns"
		# ③ read-back: the gateway's own view of the subsystem.
		assert_field "$(gw list-sss --sp "$sp")" \
			".nqn_to_subsystem[\"$nqn\"].ns_list[0].ns_idx" "1" \
			"$sp: list-sss ns_idx"
	done

	# -------------------------------------------------------------------
	stage 6 "four reverse waves: delete-ns, -ss, -td, -sp"
	# -------------------------------------------------------------------
	# Teardown in reverse dependency order, each wave with tokens refetched
	# after the previous one. The order is forced by the RPCs themselves:
	# DeleteSubsystem refuses while a namespace is left, DeleteThinDevice
	# while it backs a namespace, and DeleteStoragePool while ANY of the four
	# name lists is non-empty — which is what makes ten OK delete-sp at the
	# end a proof that all thirty earlier deletes landed, on all ten SPs.
	wave=""
	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		rev=$(gw_sp_rev "$sp")
		wave+=$(printf '{"op":"delete-ns","params":{"sp":"%s","rev":"%s","nqn":"%s","idx":1}}' \
			"$sp" "$rev" "$(parallel_nqn "$i")")$'\n'
	done
	out=$(printf '%s' "$wave" | parallel_race)
	assert_eq "$(parallel_ok_cnt "$out")" "$PAR_CLIENTS" \
		"delete-ns wave: OK jobs (codes $(parallel_race_codes "$out"))"
	# The subsystems (and their CdcEntries) outlive their namespaces.
	assert_eq "$(key_count subsystem)" "$PAR_CLIENTS" \
		"subsystem keys after the delete-ns wave"
	assert_eq "$(key_count cdc)" "$PAR_CLIENTS" \
		"CdcEntry keys after the delete-ns wave"

	wave=""
	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		rev=$(gw_sp_rev "$sp")
		wave+=$(printf '{"op":"delete-ss","params":{"sp":"%s","rev":"%s","nqn":"%s"}}' \
			"$sp" "$rev" "$(parallel_nqn "$i")")$'\n'
	done
	out=$(printf '%s' "$wave" | parallel_race)
	assert_eq "$(parallel_ok_cnt "$out")" "$PAR_CLIENTS" \
		"delete-ss wave: OK jobs (codes $(parallel_race_codes "$out"))"
	assert_eq "$(key_count subsystem)" "0" "subsystem keys after the delete-ss wave"
	assert_eq "$(key_count cdc)" "0" "CdcEntry keys after the delete-ss wave"

	wave=""
	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		rev=$(gw_sp_rev "$sp")
		wave+=$(printf '{"op":"delete-td","params":{"sp":"%s","rev":"%s","name":"t0"}}' \
			"$sp" "$rev")$'\n'
	done
	out=$(printf '%s' "$wave" | parallel_race)
	assert_eq "$(parallel_ok_cnt "$out")" "$PAR_CLIENTS" \
		"delete-td wave: OK jobs (codes $(parallel_race_codes "$out"))"
	# The reply echoes the td_id that was deleted, which step 4 already
	# pinned: every SP mints from its own next_id
	# (architecture.md, Globals: id allocation + shard buckets), so ten SPs of
	# one shape produce one value — and it is the one the SPs still hold.
	assert_eq "$(jq_of "$out" '[.[] | .reply.td_id] | unique | length')" "1" \
		"delete-td wave: one td_id across the ten SPs"
	assert_eq "$(jq_of "$out" '[.[] | .reply.td_id] | unique | .[0]')" \
		"$tdId" "delete-td wave: the td_id step 4 minted"
	assert_eq "$(key_count thin_device)" "0" "thin_device keys after the wave"

	wave=""
	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		rev=$(gw_sp_rev "$sp")
		wave+=$(printf '{"op":"delete-sp","params":{"sp":"%s","rev":"%s"}}' \
			"$sp" "$rev")$'\n'
	done
	out=$(printf '%s' "$wave" | parallel_race)
	assert_eq "$(parallel_ok_cnt "$out")" "$PAR_CLIENTS" \
		"delete-sp wave: OK jobs (codes $(parallel_race_codes "$out"))"
	assert_eq "$(jq_of "$out" '[.[] | .reply.sp_id | tonumber] | sort | @json')" \
		"$sp_ids" "delete-sp wave: the sp_id set matches step 3's"
	# Every job LATCHED its SP (gateway.md, Storage pools and GrowSlice); the
	# teardown is the sp coordinator's, and
	# this suite runs none, so the worker-role stand-in finishes each one. The
	# ten drains are sequential on purpose: what the wave was racing is the
	# gateway's ten concurrent latches, and the drains would only add a race
	# model/drain_test.go's TestDrainConcurrentDriversConverge already owns.
	assert_eq "$(key_count sp_conf)" "$PAR_CLIENTS" \
		"delete-sp wave: every SP is latched, none removed"
	for i in $(seq 0 $((PAR_CLIENTS - 1))); do
		sp=$(parallel_sp "$i")
		assert_eq "$(jq_of "$(sp_json "$sp")" '.sp_conf.deleting')" "true" \
			"$sp: deleting after the wave"
		wctl drain-sp --sp "$sp" >/dev/null
	done

	# The final audit: state identical to the end of step 2.
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		conf=$(dn_json "$addr")
		assert_field "$conf" '.free_ext_cnt' "$DN_EXTENTS" \
			"$addr: free_ext_cnt fully restored"
		assert_eq "$(jq_of "$conf" '.side_ptr_list | length')" "0" \
			"$addr: side_ptr_list emptied"
	done
	for i in 0 1 2; do
		addr=$(cn_addr "$i")
		conf=$(cn_json "$addr")
		assert_field "$conf" '.free_ext_cnt' "$CN_EXTENTS" \
			"$addr: free_ext_cnt fully restored"
		assert_eq "$(jq_of "$conf" '.cntlr_ptr_list | length')" "0" \
			"$addr: cntlr_ptr_list emptied"
	done
	keys=$(wctl list-keys --prefix dn_capacity)
	for i in 0 1 2 3; do
		addr=$(dn_addr "$i")
		assert_eq "$(parallel_cap_key_cnt "$keys" "$DN_EXTENTS" "$addr")" "1" \
			"$addr: dn_capacity key back at free $DN_EXTENTS"
	done
	keys=$(wctl list-keys --prefix cn_capacity)
	for i in 0 1 2; do
		addr=$(cn_addr "$i")
		assert_eq "$(parallel_cap_key_cnt "$keys" "$CN_EXTENTS" "$addr")" "1" \
			"$addr: cn_capacity key back at free $CN_EXTENTS"
	done
	assert_eq "$(key_count dn_capacity)" "4" "dn_capacity keys at the end"
	assert_eq "$(key_count cn_capacity)" "3" "cn_capacity keys at the end"

	# Nothing SP-shaped may be left: the confs, the ids, the tokens, the
	# per-SP sub-objects.
	assert_eq "$(key_count sp_conf)" "0" "sp_conf keys at the end"
	assert_eq "$(key_count sp_id_to_name)" "0" "sp_id_to_name keys at the end"
	assert_eq "$(key_count sp_rev)" "0" "sp_rev keys at the end"
	assert_eq "$(key_count cntlr)" "0" "cntlr keys at the end"
	assert_eq "$(key_count slice)" "0" "slice keys at the end"

	# GW12: the bucket shrinks back to zero, next_id never rewinds — a
	# deleted sp_id must never be handed out again. The node globals are
	# untouched by any of this.
	out=$(parallel_global sp)
	assert_field "$out" '.next_id' "$((PAR_CLIENTS + 1))" \
		"sp_global next_id does not rewind"
	assert_eq "$(parallel_bucket_sum "$out")" "0" "sp_global Σ shard_bucket"
	out=$(parallel_global dn)
	assert_field "$out" '.next_id' "5" "dn_global next_id at the end"
	assert_eq "$(parallel_bucket_sum "$out")" "4" "dn_global Σ shard_bucket"
	out=$(parallel_global cn)
	assert_field "$out" '.next_id' "4" "cn_global next_id at the end"
	assert_eq "$(parallel_bucket_sum "$out")" "3" "cn_global Σ shard_bucket"

	# The whole store, counted: exactly the keys step 2 left behind, so
	# nothing this case created survived and nothing it deleted took a
	# neighbour with it.
	assert_eq "$(key_count dnv)" "$base_keys" \
		"keys in the store at the end (want step 2's $base_keys)"

	# ③ and the gateway's own listings agree with that store.
	assert_eq "$(jq_of "$(gw list-sps)" '.sp_name | length')" "0" \
		"list-sps at the end"
	assert_eq "$(jq_of "$(gw list-dns)" '.addr_port | length')" "4" \
		"list-dns at the end"
	assert_eq "$(jq_of "$(gw list-cns)" '.addr_port | length')" "3" \
		"list-cns at the end"
}

# ---------------------------------------------------------------------------
# Case B — contention (Integration test plan, Cases): three gateways, barrier
# races
# ---------------------------------------------------------------------------
#
# The (b) half of Integration test plan, What the suite proves: contended work
# has exactly one winner and no partial writes. Every wave here is ONE `race`
# invocation whose jobs are round-robined over gw0/gw1/gw2 and released
# together (Integration test plan, The driver, `gatewayctl`), so the
# contention is between gateway INSTANCES and not between goroutines of one
# process.
#
# Two distinct serializers are under test and the case keeps them apart:
#
#   * the etcd key itself, for a create whose name is the identity —
#     `create-cluster` and `create-dn` answer the losers `ALREADY_EXISTS`
#     (GW7's "create finds the name key present" row) and, crucially, mint no
#     id for them (GW12);
#   * the SpRev token, for every SP-scoped mutator whose write bumps it — GW6
#     checks it before any other state check, so the losers get `ABORTED`
#     "stale revision" and nothing of theirs reaches etcd.
#
# Steps 3-5 use the token as a FENCE (one winner per token) and step 6 uses it
# as a LIVENESS LOOP (the documented client retry protocol, driven by
# gatewayctl's own `retry_stale`), which together are what the contention case
# sets out to prove (Integration test plan, Cases).

# contention_race runs one barrier wave, reading its jobs from stdin.
#
# --targets names all three instances, so every job that carries no gateway of
# its own is round-robined across them: without it a wave would run
# eight times against gw0 and prove nothing about instances. --retry-budget is
# passed explicitly so step 6's "within RETRY_BUDGET" is the test-time constant
# this script declares rather than whatever gatewayctl happens to default to.
contention_race() { # <job lines on stdin> -> the race array on stdout
	gw race --targets "$(gw_addr 0),$(gw_addr 1),$(gw_addr 2)" \
		--retry-budget "$RETRY_BUDGET"
}

# contention_code_cnt counts one gRPC code in a `race` array. The codes are the
# measurement `race` reports (it exits 0 whatever they are); the etcd
# outcome is always asserted separately, right below.
contention_code_cnt() { # <race array> <UPPER_SNAKE code>
	jq_of "$1" "[ .[] | select(.code == \"$2\") ] | length"
}

# contention_stale_cnt counts the losers the GW6 TOKEN CHECK refused.
#
# Counting bare ABORTED would not do: GW7 maps the whole family of
# architecture.md, UNEXPECTED_ERROR → `ABORTED` — STM
# conflict-budget exhaustion, an etcd error, a failed agent call — onto ABORTED
# as well, so a wave that lost its races for an entirely different reason would
# still satisfy a bare count. The message is what pins it to the token.
contention_stale_cnt() { # <race array>
	jq_of "$1" '[ .[] | select(.code == "ABORTED")
		| select(.message | contains("stale revision")) ] | length'
}

case_contention() {
	CASE=contention

	local wave line out conf got glob kind i
	local cidhex addr nqn nsPath winner staleRev winnerIdx
	local nextIdBefore nextIdNow tdsBefore rev

	# -----------------------------------------------------------------------
	stage 1 "eight create-cluster itgw at once: one winner, seven losers"
	# -----------------------------------------------------------------------
	# The plain create-cluster subcommand acts on the global --cluster, which
	# gw() already passes to every job of the wave, so a racing job needs no
	# params at all: all eight requests are byte-identical and contend on
	# nothing but the cluster_conf key.
	wave=""
	line='{"op":"create-cluster","params":{}}'
	for ((i = 0; i < RACE_N; i++)); do
		wave+="$line"$'\n'
	done
	out=$(printf '%s' "$wave" | contention_race)

	assert_eq "$(jq_of "$out" 'length')" "$RACE_N" "step 1: jobs that executed"
	assert_eq "$(contention_code_cnt "$out" OK)" "1" \
		"step 1: create-cluster winners"
	assert_eq "$(contention_code_cnt "$out" ALREADY_EXISTS)" \
		"$((RACE_N - 1))" "step 1: create-cluster losers"

	# The winner's cid is the one the rest of the case (and the three global
	# keys) must be addressed by, so it comes out of the OK job's reply, not
	# out of a read that could have picked up a loser's leftovers.
	CID=$(jq_of "$out" '[ .[] | select(.code == "OK") ][0].reply.cluster_id')
	assert_ne "$CID" "0" "step 1: the winner's cluster_id"
	cidhex=$(printf '%016x' "$CID")
	log "  cluster $CLUSTER, cluster_id $CID"

	# Ground truth (Integration test plan, The etcd verification, `workerctl`):
	# one cluster, stamped with a real creation_epoch — the epoch is half of
	# ClusterId's input (architecture.md, cluster_id derivation), so a zero
	# there would mean the cid the reply carried was never derivable from what
	# etcd holds.
	assert_eq "$(key_count cluster_conf)" "1" "step 1: cluster_conf keys"
	conf=$(raw_key "$(cluster_key)")
	assert_ne "$(jq_of "$conf" '.creation_epoch')" "0" \
		"step 1: ClusterConf.creation_epoch"

	# The three globals are addressed BY THE WINNER'S CID, and `wctl get` exits
	# non-zero on a missing key, so the read succeeding is itself the "the
	# globals belong to the winner" assertion. Each is virgin: next_id 1 and
	# 256 empty shard buckets, i.e. not one loser got as far as minting.
	for kind in dn_global cn_global sp_global; do
		conf=$(raw_key "$DNV_PREFIX $kind $cidhex")
		assert_field "$conf" '.next_id' "1" "step 1: $kind next_id"
		assert_eq "$(jq_of "$conf" '.shard_bucket | length')" "256" \
			"step 1: $kind shard_bucket size"
		assert_eq "$(jq_of "$conf" '[ .shard_bucket[] ] | add')" "0" \
			"step 1: $kind shard_bucket sum"
	done

	# Gateway read-back: GetCluster resolves the cid from the stored epoch, so
	# it agreeing with the reply is the end-to-end form of the same check.
	got=$(gw get-cluster)
	assert_field "$got" '.cluster_id' "$CID" "step 1: get-cluster cluster_id"
	assert_field "$got" '.cluster_name' "$CLUSTER" \
		"step 1: get-cluster cluster_name"
	assert_field "$got" '.dn_global.next_id' "1" \
		"step 1: get-cluster dn_global.next_id"

	# -----------------------------------------------------------------------
	stage 2 "eight create-dn on one addr: GW12 mints exactly one id"
	# -----------------------------------------------------------------------
	addr=$(dn_addr 0)
	wave=""
	for ((i = 0; i < RACE_N; i++)); do
		printf -v line \
			'{"op":"create-dn","params":{"addr":"%s","location":"%s","tr-svc-id":"%s"}}' \
			"$addr" "$(dn_loc 0)" "$(dn_svcid 0)"
		wave+="$line"$'\n'
	done
	out=$(printf '%s' "$wave" | contention_race)

	assert_eq "$(contention_code_cnt "$out" OK)" "1" "step 2: create-dn winners"
	assert_eq "$(contention_code_cnt "$out" ALREADY_EXISTS)" \
		"$((RACE_N - 1))" "step 2: create-dn losers"
	# next_id starts at 1, so the single winner is dn_id 1 — and no loser can
	# have taken 1 for itself and then failed.
	assert_eq "$(jq_of "$out" '[ .[] | select(.code == "OK") ][0].reply.dn_id')" \
		"1" "step 2: the winner's dn_id"

	conf=$(dn_json "$addr")
	assert_field "$conf" '.dn_id' "1" "step 2: stored dn_id"
	assert_field "$conf" '.total_ext_cnt' "$DN_EXTENTS" "step 2: total_ext_cnt"
	assert_field "$conf" '.free_ext_cnt' "$DN_EXTENTS" "step 2: free_ext_cnt"
	assert_field "$conf" '.disabled' "false" "step 2: disabled"
	# One DN's worth of keys, not eight: the losers wrote no conf and no
	# revision record, and the winner wrote no capacity index entry, which
	# waits for the node's format mark (architecture.md, Disk nodes).
	assert_eq "$(key_count dn_conf)" "1" "step 2: dn_conf keys"
	assert_eq "$(key_count dn_capacity)" "0" "step 2: dn_capacity keys"
	assert_eq "$(key_count dn_rev)" "1" "step 2: dn_rev keys"

	# THE GW12 ASSERTION. Minting is "id = next_id; next_id += 1;
	# bucket[shard]++" inside the STM, so a loser that had got as far as the
	# mint before losing would leave next_id at 9 or the bucket sum above 1
	# even though only one DnConf exists. next_id 2 with Σbucket 1 is the proof
	# that the seven losers burned no id at all.
	glob=$(raw_key "$DNV_PREFIX dn_global $cidhex")
	assert_field "$glob" '.next_id' "2" "step 2 (GW12): DnGlobal.next_id"
	assert_eq "$(jq_of "$glob" '[ .shard_bucket[] ] | add')" "1" \
		"step 2 (GW12): DnGlobal shard_bucket sum"

	got=$(gw get-dn --addr "$addr")
	assert_field "$got" '.dn_conf.dn_id' "1" "step 2: get-dn dn_id"
	assert_field "$got" '.dn_rev.revision' "1" "step 2: get-dn dn_rev"
	assert_field "$(gw get-cluster)" '.dn_global.next_id' "2" \
		"step 2: get-cluster dn_global.next_id"

	# -----------------------------------------------------------------------
	stage 3 "eight create-td on ONE token: exactly one winner (GW6)"
	# -----------------------------------------------------------------------
	# The test-time SP shape needs four DNs (one per leg, all distinct), each
	# with its format mark, and three CNs, and step 2 raced only dn0 into
	# existence, so top the fleet up first. make_nodes cannot be reused: it
	# would re-create dn0 and be refused.
	for i in 1 2 3; do
		gw create-dn --addr "$(dn_addr "$i")" --location "$(dn_loc "$i")" \
			--tr-svc-id "$(dn_svcid "$i")" >/dev/null
	done
	for i in 0 1 2 3; do format_dn "$(dn_addr "$i")"; done
	for i in 0 1 2; do
		gw create-cn --addr "$(cn_addr "$i")" --location "$(cn_loc "$i")" \
			--tr-svc-id "$(cn_svcid "$i")" >/dev/null
	done
	make_sp sp0

	conf=$(sp_json sp0)
	nextIdBefore=$(jq_of "$conf" '.sp_conf.next_id')
	tdsBefore=$(jq_of "$conf" '.tds | length')
	rev=$(sp_rev_of sp0)
	assert_eq "$tdsBefore" "0" "step 3: tds on a fresh SP"
	# make_sp refreshed the cached token from the gateway; etcd must hold the
	# same number, or every delta counted below would be counted against the
	# wrong baseline.
	assert_eq "$SP_REV" "$rev" "step 3: cached token vs the stored SpRev"
	# Step 4 needs a token that is provably one behind, and this is it: the
	# race consumes it, so from step 4 on it is stale by construction rather
	# than by a guess about arithmetic.
	staleRev=$SP_REV

	# Eight DISTINCT names, so nothing here can be refused for existing; the
	# only thing the eight jobs share is the token, which is therefore the only
	# thing that can pick the winner.
	wave=""
	for ((i = 0; i < RACE_N; i++)); do
		printf -v line \
			'{"op":"create-td","params":{"sp":"sp0","rev":"%s","name":"t%d","size":"%s"}}' \
			"$SP_REV" "$i" "$TD_SIZE"
		wave+="$line"$'\n'
	done
	out=$(printf '%s' "$wave" | contention_race)

	assert_eq "$(contention_code_cnt "$out" OK)" "1" "step 3: create-td winners"
	assert_eq "$(contention_code_cnt "$out" ABORTED)" "$((RACE_N - 1))" \
		"step 3: create-td losers"
	assert_eq "$(contention_stale_cnt "$out")" "$((RACE_N - 1))" \
		"step 3 (GW6): losers refused by the token check specifically"

	# Job idx i asked for name t<i>, so the OK job's index names the td that
	# must exist — the reply and etcd have to agree on WHICH job won, not just
	# on how many did.
	winner=t$(jq_of "$out" '[ .[] | select(.code == "OK") ][0].idx')
	assert_eq "$(jq_of "$out" '[ .[] | select(.code == "OK") ][0].reply.td_id')" \
		"$nextIdBefore" "step 3: the winner's td_id is the pool's next id"

	conf=$(sp_json sp0)
	assert_eq "$(jq_of "$conf" '.tds | length')" "1" "step 3: stored tds"
	assert_eq "$(jq_of "$conf" '.tds | keys | @json')" "[\"$winner\"]" \
		"step 3: the stored td is the job that replied OK"
	assert_eq "$(jq_of "$conf" '.sp_conf.td_name_list | @json')" \
		"[\"$winner\"]" "step 3: td_name_list"
	# CreateThinDevice mints td_id from SpNextId (gateway.md, Thin devices) —
	# one, for the one td. A loser that reached the mint before its STM lost
	# would show up here as a gap.
	assert_eq "$(jq_of "$conf" '.sp_conf.next_id')" "$((nextIdBefore + 1))" \
		"step 3: SpConf.next_id advanced by exactly 1"
	# GW6: every mutation that changes agent-visible state bumps SpRev exactly
	# once in the same STM, so seven refusals plus one write is +1.
	assert_eq "$(sp_rev_of sp0)" "$((rev + 1))" \
		"step 3: SpRev advanced by exactly 1"

	got=$(gw list-tds --sp sp0)
	assert_eq "$(jq_of "$got" '.name_to_td | length')" "1" \
		"step 3: list-tds entries"
	assert_field "$got" ".name_to_td[\"$winner\"].created" "false" \
		"step 3: the new td is not created yet (no worker runs here)"
	refresh_rev sp0
	assert_eq "$SP_REV" "$((rev + 1))" "step 3: the refreshed token"

	# -----------------------------------------------------------------------
	stage 4 "the sequential stale probes: refusals write nothing"
	# -----------------------------------------------------------------------
	# (a) The pre-step-3 token. GW6 checks the token BEFORE any other state
	# check, so this is ABORTED even though READONLY is a perfectly legal
	# level — and the bracket proves the refusal cost the store nothing.
	assert_no_write "step 4: set-sp-level with the pre-step-3 token" \
		gwx ABORTED set-sp-level --sp sp0 --rev "$staleRev" --level READONLY

	# (b) The same call with the fresh token. This is what makes (a) evidence
	# about the TOKEN rather than about set-sp-level: same gateway, same SP,
	# same level, one number different.
	rev=$(sp_rev_of sp0)
	gw set-sp-level --sp sp0 --rev "$SP_REV" --level READONLY
	assert_field "$(sp_json sp0)" '.sp_conf.sp_level' "SP_LEVEL_READONLY" \
		"step 4: stored sp_level"
	assert_eq "$(sp_rev_of sp0)" "$((rev + 1))" \
		"step 4: SpRev after set-sp-level"
	assert_field "$(gw get-sp --sp sp0)" '.sp_conf.sp_level' \
		"SP_LEVEL_READONLY" "step 4: get-sp read-back of sp_level"
	refresh_rev sp0
	# Put the level back before steps 5-6 create namespaces and thin devices on
	# this SP. Nothing in gateway.md, Handlers by resource group, gates a
	# gateway mutator on READONLY (READONLY is
	# enforced on the CN, [D11]; the level refuses only grows, migrations,
	# repairs and forced starts, and only from SP_LEVEL_NO_STORE or
	# SP_LEVEL_NO_MIRROR up), so this is not needed for the assertions to
	# pass — it keeps the SP the case goes on to exercise in the state a reader
	# of the trace would expect it to be in.
	rev=$(sp_rev_of sp0)
	gw set-sp-level --sp sp0 --rev "$SP_REV" --level READWRITE
	assert_field "$(sp_json sp0)" '.sp_conf.sp_level' "SP_LEVEL_READWRITE" \
		"step 4: sp_level restored"
	assert_eq "$(sp_rev_of sp0)" "$((rev + 1))" \
		"step 4: SpRev after the restore"
	refresh_rev sp0

	# (c) A duplicate name with a VALID token: CreateThinDevice refuses on the
	# name before minting anything (gateway.md, Thin devices), so next_id
	# must not move. The store-revision bracket proves nothing at all was
	# written; next_id is the readable statement of the same fact
	# (Integration test plan, What a pass means).
	nextIdNow=$(jq_of "$(sp_json sp0)" '.sp_conf.next_id')
	assert_no_write "step 4: create-td with a duplicate name" \
		gwx ALREADY_EXISTS create-td --sp sp0 --rev "$SP_REV" \
		--name "$winner" --size "$TD_SIZE"
	assert_field "$(sp_json sp0)" '.sp_conf.next_id' "$nextIdNow" \
		"step 4: next_id after the duplicate refusal"

	# (d) The zero token. gatewayctl sends --rev 0 as a real zero rather than
	# as "no token" on purpose (Integration test plan,
	# The driver, `gatewayctl`), and that is what makes this probe a refusal:
	# GW6 is presence-based, so a PRESENT zero is compared and can never match
	# a stored revision that starts at 1 — ABORTED, not INVALID_ARGUMENT —
	# while an ABSENT message would be waved through unchecked. This driver
	# cannot send an absent one.
	assert_no_write "step 4: create-td with the zero token" \
		gwx ABORTED create-td --sp sp0 --rev 0 --name tnil --size "$TD_SIZE"
	assert_eq "$(jq_of "$(sp_json sp0)" '.tds | keys | @json')" \
		"[\"$winner\"]" "step 4: tds after both refusals"
	# The two refusals bumped nothing, so the token cached before them is still
	# the live one — steps 5 and 6 spend it without re-reading.
	assert_eq "$(sp_rev_of sp0)" "$SP_REV" \
		"step 4: the cached token survives the refusals"

	# -----------------------------------------------------------------------
	stage 5 "two different mutators, one token: etcd matches the winner"
	# -----------------------------------------------------------------------
	nqn="$NQN_PREFIX:$CLUSTER:sp0:ss0"
	gw create-ss --sp sp0 --rev "$SP_REV" --nqn "$nqn"
	refresh_rev sp0
	gw create-ns --sp sp0 --rev "$SP_REV" --nqn "$nqn" --idx 1 --td "$winner"
	refresh_rev sp0

	nsPath=".subsystems[\"$nqn\"].ns_list"
	conf=$(sp_json sp0)
	assert_eq "$(jq_of "$conf" "$nsPath | length")" "1" \
		"step 5: the namespace exists before the race"
	assert_eq "$(jq_of "$conf" "${nsPath}[0].suspended")" "false" \
		"step 5: create-ns default suspended"
	rev=$(sp_rev_of sp0)

	# Two jobs, one token, and — unlike step 3 — two DIFFERENT mutators whose
	# outcomes are mutually exclusive: a suspended namespace and a deleted one
	# cannot both be true. Job 0 suspends, job 1 deletes; the index of the OK
	# job therefore says exactly what etcd is now required to hold.
	wave=""
	printf -v line \
		'{"op":"set-ns-suspended","params":{"sp":"sp0","rev":"%s","nqn":"%s","idx":"1","suspended":true}}' \
		"$SP_REV" "$nqn"
	wave+="$line"$'\n'
	printf -v line \
		'{"op":"delete-ns","params":{"sp":"sp0","rev":"%s","nqn":"%s","idx":"1"}}' \
		"$SP_REV" "$nqn"
	wave+="$line"$'\n'
	out=$(printf '%s' "$wave" | contention_race)

	assert_eq "$(jq_of "$out" 'length')" "2" "step 5: jobs that executed"
	assert_eq "$(contention_code_cnt "$out" OK)" "1" "step 5: winners"
	assert_eq "$(contention_code_cnt "$out" ABORTED)" "1" "step 5: losers"
	assert_eq "$(contention_stale_cnt "$out")" "1" \
		"step 5 (GW6): the loser was refused by the token check"

	winnerIdx=$(jq_of "$out" '[ .[] | select(.code == "OK") ][0].idx')
	conf=$(sp_json sp0)
	got=$(gw list-sss --sp sp0)
	case "$winnerIdx" in
	0)
		log "  set-ns-suspended won; the namespace must still be there"
		assert_eq "$(jq_of "$conf" "$nsPath | length")" "1" \
			"step 5: ns_list after set-ns-suspended won"
		assert_eq "$(jq_of "$conf" "${nsPath}[0].ns_idx")" "1" \
			"step 5: the surviving ns_idx (uint32, a JSON number)"
		assert_eq "$(jq_of "$conf" "${nsPath}[0].suspended")" "true" \
			"step 5: the surviving namespace is suspended"
		assert_eq \
			"$(jq_of "$got" ".nqn_to_subsystem[\"$nqn\"].ns_list[0].suspended")" \
			"true" "step 5: list-sss read-back of suspended"
		;;
	1)
		log "  delete-ns won; the namespace must be gone"
		assert_eq "$(jq_of "$conf" "$nsPath | length")" "0" \
			"step 5: ns_list after delete-ns won"
		assert_eq \
			"$(jq_of "$got" ".nqn_to_subsystem[\"$nqn\"].ns_list | length")" \
			"0" "step 5: list-sss read-back of the empty ns_list"
		;;
	*)
		die "step 5: no job replied OK (winner idx '$winnerIdx')"
		;;
	esac
	# Whichever won, the subsystem itself is untouched and exactly one write
	# happened — the loser did not half-apply on its way to ABORTED.
	assert_eq "$(jq_of "$conf" ".subsystems | keys | @json")" "[\"$nqn\"]" \
		"step 5: the subsystem survives either outcome"
	assert_eq "$(sp_rev_of sp0)" "$((rev + 1))" \
		"step 5: SpRev advanced by exactly 1"
	refresh_rev sp0

	# -----------------------------------------------------------------------
	stage 6 "eight retry_stale create-td from one token: the loop converges"
	# -----------------------------------------------------------------------
	# The same shape as step 3 — eight distinct names, one shared token — with
	# the documented client protocol switched on: a job refused ABORTED "stale
	# revision" re-reads the SP's token through GetStoragePool and retries
	# (Integration test plan, The driver, `gatewayctl`). Every job therefore
	# carries "sp":"sp0" in its params, which is
	# the only place gatewayctl's refreshToken can learn WHICH SP to re-read;
	# without it the retry fails immediately and the wave looks like step 3.
	conf=$(sp_json sp0)
	nextIdBefore=$(jq_of "$conf" '.sp_conf.next_id')
	tdsBefore=$(jq_of "$conf" '.tds | length')
	rev=$(sp_rev_of sp0)

	wave=""
	for ((i = 0; i < RACE_N; i++)); do
		printf -v line \
			'{"op":"create-td","params":{"sp":"sp0","rev":"%s","name":"t%d","size":"%s"},"retry_stale":true}' \
			"$SP_REV" "$((RACE_N + i))" "$TD_SIZE"
		wave+="$line"$'\n'
	done
	out=$(printf '%s' "$wave" | contention_race)

	assert_eq "$(jq_of "$out" 'length')" "$RACE_N" "step 6: jobs that executed"
	assert_eq "$(contention_code_cnt "$out" OK)" "$RACE_N" \
		"step 6: every job ends OK"
	assert_eq "$(jq_of "$out" '[ .[].reply.td_id ] | unique | length')" \
		"$RACE_N" "step 6: distinct td_ids in the replies"
	# A job only ever retries because some OTHER job's create-td committed and
	# moved the token, and each of the other seven commits exactly once, so no
	# job can lose more than RACE_N-1 times: attempts are bounded by RACE_N,
	# well inside the RETRY_BUDGET contention_race hands the runner. A loop
	# that did NOT converge — a job re-fetching a token that is stale again by
	# the time it lands — shows up here as a max at the budget, which is a far
	# more legible failure than the timeout it would otherwise become.
	assert_between "$(jq_of "$out" '[ .[].tries ] | max')" 1 "$RACE_N" \
		"step 6: attempts of the slowest job"

	conf=$(sp_json sp0)
	for ((i = 0; i < RACE_N; i++)); do
		assert_eq "$(jq_of "$conf" "(.tds | has(\"t$((RACE_N + i))\"))")" \
			"true" "step 6: t$((RACE_N + i)) stored"
	done
	# The counts are of the eight this step created; step 3's single winner is
	# still there too, so every total below is a DELTA against tdsBefore.
	assert_eq "$(jq_of "$conf" '.tds | length')" "$((tdsBefore + RACE_N))" \
		"step 6: stored tds"
	assert_eq "$(jq_of "$conf" '.sp_conf.td_name_list | length')" \
		"$((tdsBefore + RACE_N))" "step 6: td_name_list length"
	assert_eq "$(jq_of "$conf" '.sp_conf.next_id')" \
		"$((nextIdBefore + RACE_N))" "step 6: SpConf.next_id advanced by 8"
	# Retries make a job re-run CreateThinDevice from scratch, so this is where
	# a td_id minted by an attempt that then lost would become visible.
	assert_eq "$(jq_of "$conf" '[ .tds[].td_id ] | unique | length')" \
		"$((tdsBefore + RACE_N))" "step 6: distinct td_ids"
	# Eight successful mutations, eight bumps: the retries themselves cost the
	# SP nothing (GW6 refuses before any write).
	assert_eq "$(sp_rev_of sp0)" "$((rev + RACE_N))" \
		"step 6: SpRev advanced by exactly 8"

	got=$(gw list-tds --sp sp0)
	assert_eq "$(jq_of "$got" '.name_to_td | length')" \
		"$((tdsBefore + RACE_N))" "step 6: list-tds entries"
	refresh_rev sp0
	assert_eq "$SP_REV" "$((rev + RACE_N))" "step 6: the refreshed token"
}

# ---------------------------------------------------------------------------
# Case C — faults (Integration test plan, Cases): gw0 only, refusals and agent
# failures
# ---------------------------------------------------------------------------
#
# This case is the settled (c) (Integration test plan, What the suite proves):
# "refusals of every class write nothing", made provable rather than asserted.
# Every battery below runs inside an assert_no_write bracket, because etcd
# advances its store revision only for a transaction that actually mutates the
# store (Integration test plan, What a pass means) — an RPC that returns before
# its first Put therefore leaves the revision exactly where it was. The
# batteries additionally compare sp0's whole decoded state before and after, so
# a refusal that somehow rewrote a field in place — leaving the key count
# alone — would still be caught. Step 1 also proves the primary threshold's
# floor from its accepted side: a pool created exactly at the floor, outside
# the bracket because it writes, then drained again.
#
# Steps 4 and 5 are the agent half. AG2 bounds every gateway->agent call at
# common.DefaultGatewayAgentTimeout, which is what makes a hung agent
# bound an RPC exactly as a hung etcd does; and both proofs of the primary's
# report (DeleteClone's without force and FinishRepair's; architecture.md,
# Clones and Repairs) treat an unreachable agent as "unproven" rather than as
# permission to proceed — silence is not proof.
#
# Everything runs against gw0 (the default $GATEWAY): nothing here is about
# concurrency, so a second instance would only add noise.

# faults_sp_snapshot prints sp0's decoded ground truth with `store_rev`
# removed. store_rev is the etcd header revision the read was served at, not
# a property of the SP, so leaving it in would make the "content is
# identical" halves of the refusal brackets assert the same thing the
# store_rev bracket already asserts — and nothing else.
#
# A failed read DIES, as key_count's does: the two snapshots of a step are
# compared with each other, and two reads that did not answer would both be
# empty and compare equal. Every caller captures the snapshot in a main-shell
# assignment (`before=$(faults_sp_snapshot sp0)`), which set -e stops.
faults_sp_snapshot() { # <sp name>
	local json
	json=$(sp_json "$1") ||
		die "faults_sp_snapshot: \`workerctl get-sp --sp $1\` failed;" \
			"a read that did not answer is not an unchanged SP"
	jq_of "$json" 'del(.store_rev) | @json'
}

# faults_node_snapshot prints every DnConf and CnConf of the case, one line
# each, then the dn_capacity and cn_capacity keys: the node accounting a
# pool's create charges and its drain gives back (gateway.md, Storage pools
# and GrowSlice), for stage 1's proof that the pool it creates at the primary
# threshold's floor, once drained, leaves that accounting as it found it. A
# failed read DIES, as faults_sp_snapshot's does, and every caller captures
# the snapshot in a main-shell assignment for the same reason.
faults_node_snapshot() {
	local i json
	for i in "${!DN_DIRS[@]}"; do
		json=$(dn_json "$(dn_addr "$i")") ||
			die "faults_node_snapshot: \`workerctl get-dn\` of dn$i failed"
		jq_of "$json" '@json'
	done
	for i in "${!CN_DIRS[@]}"; do
		json=$(cn_json "$(cn_addr "$i")") ||
			die "faults_node_snapshot: \`workerctl get-cn\` of cn$i failed"
		jq_of "$json" '@json'
	done
	json=$(wctl list-keys --prefix dn_capacity) ||
		die "faults_node_snapshot: listing the dn_capacity keys failed"
	printf '%s\n' "$json"
	json=$(wctl list-keys --prefix cn_capacity) ||
		die "faults_node_snapshot: listing the cn_capacity keys failed"
	printf '%s\n' "$json"
}

# faults_nonprimary_cntlr prints the cntlr_id of one cntlr of the SP that is
# NOT the primary — the mirror of the harness's sp_primary_cntlr, over the
# same index-aligned cntlr_id_list / cntlr_list pair.
#
# The pick is made INSIDE jq rather than with `head -n 1`: `set -o pipefail`
# plus a reader that closes the pipe early turns a SIGPIPE on jq into a
# script abort, which is the same trap the harness's own grep -c comment
# names.
faults_nonprimary_cntlr() { # <sp name>
	jq_of "$(gw get-sp --sp "$1")" '
		[ [ .sp_conf.cntlr_id_list, .cntlr_list ]
		  | transpose[]
		  | select(.[1].primary | not)
		  | .[0] ][0]'
}

# faults_gwx_out is gwx with the reply captured into a global, for the
# refusals whose MESSAGE is part of the assertion. assert_no_write runs its
# command in the CURRENT shell, so a global set here survives the bracket —
# a `$( )` around the bracket would lose it, the same subshell hazard the
# SP token's comment (SP_REV) calls out.
faults_gwx_out() { # <UPPER_SNAKE code> <args…>
	FAULTS_OUT=$(gwx "$@")
}

# ---------------------------------------------------------------------------
# The batteries. Each is one function so the whole batch can sit inside a
# single assert_no_write bracket where the case asks for one.
# ---------------------------------------------------------------------------

# faults_validation_battery is stage 1 of case C (GW4): every rule of
# architecture.md, Common validation, that is checkable without stored state,
# plus three that are not: the td size unit and the cntlid slots, which the
# handlers evaluate inside their STM and which therefore still return before
# the first Put, and the primary threshold's floor against the cluster's
# cntlr_interval, which CreateStoragePool judges on its plain pre-read,
# before any scan, and again in its STM.
faults_validation_battery() { # <the cluster's stored cntlr_interval>
	local interval=$1 long65 slice low
	# MaxStrSize is 64 bytes, so 65 'a's is the shortest over-long name.
	long65=$(printf 'a%.0s' {1..65})
	slice=$(sp_first_slice sp0)

	# ValidStrPattern is ^[a-zA-Z0-9\-_/.:]+$ — '/' and '.' are IN the set, so
	# "sp/../x" is a perfectly legal dnv name and proves nothing. '!' is not.
	gwx INVALID_ARGUMENT create-sp --sp 'sp!0'
	gwx INVALID_ARGUMENT create-sp --sp "$long65"

	# ValidNqnPattern demands a ':' after the domain part, which is exactly
	# why the well-known discovery NQN can never validate — architecture.md,
	# Common validation, needs no separate rejection for it, and this asserts
	# that claim rather than assuming it.
	gwx INVALID_ARGUMENT create-ss --sp sp0 --rev "$SP_REV" --nqn bad-nqn
	gwx INVALID_ARGUMENT create-ss --sp sp0 --rev "$SP_REV" \
		--nqn nqn.2014-08.org.nvmexpress.discovery

	# A size must be a positive multiple of slice_cnt x max(stripe unit,
	# store cluster) (architecture.md, Thin devices), so that every slice's
	# lvol holds whole clusters and the stripe takes whole units — here 1 x
	# the default unit. The check is state-dependent, so it runs inside the
	# transaction; the refusal still lands before the id minter is ever
	# created.
	gwx INVALID_ARGUMENT create-td --sp sp0 --rev "$SP_REV" \
		--name tbad --size 1000

	# A volume with no origin is at most what its pool can ever hold:
	# slice_cnt x max_data_groups x the data size of the first slice's first
	# data group (architecture.md, Thin devices), which for the suite's pools
	# is SP_SLICE_CNT x (MAX_GROWABLE_SIZE - MD_SIZE), model's geometry. The
	# premise is read from sp0's records first. One volume quantum above the
	# ceiling, the store cluster over the suite's one slice, is a whole
	# number of quanta, so only the ceiling can refuse it, and its message
	# says so; the check runs in the transaction, before the id minter.
	[ "$SP_SLICE_CNT" -eq 1 ] ||
		die "the ceiling's probe takes one slice's store cluster as the" \
			"volume quantum, and SP_SLICE_CNT is $SP_SLICE_CNT"
	local spOut groups dataSize ceiling
	spOut=$(sp_json sp0)
	groups=$(jq_of "$spOut" '.sp_conf.bdev_conf.store_conf.max_data_groups')
	dataSize=$(jq_of "$spOut" \
		'.slices | to_entries[0].value.data_grp_list[0].data_size')
	is_num "$groups" "sp0's max_data_groups"
	is_num "$dataSize" "sp0's first data group's data_size"
	assert_eq "$(jq_of "$spOut" '.sp_conf.bdev_conf.store_conf.cluster_size')" \
		"$DEFAULT_CLUSTER" "sp0's store cluster, the one-slice volume quantum"
	ceiling=$((SP_SLICE_CNT * (MAX_GROWABLE_SIZE - MD_SIZE)))
	assert_eq "$((SP_SLICE_CNT * groups * dataSize))" "$ceiling" \
		"sp0's volume ceiling: slice_cnt x max_data_groups x data_size"
	faults_gwx_out INVALID_ARGUMENT create-td --sp sp0 --rev "$SP_REV" \
		--name tbig --size "$((ceiling + DEFAULT_CLUSTER))"
	assert_field "$FAULTS_OUT" '.message | test("can ever hold")' "true" \
		"create-td one volume quantum above sp0's ceiling: the ceiling refuses it"

	# A grow names the extents of the data group it appends, never none
	# (architecture.md, GrowSlice).
	gwx INVALID_ARGUMENT grow-slice --sp sp0 --rev "$SP_REV" \
		--slice "$slice" --ext 0

	# Cntlid slots are distinct and below CnCntlidSlotCnt (8; architecture.md,
	# cntlid slots).
	gwx INVALID_ARGUMENT set-cntlid-slots --sp sp0 --rev "$SP_REV" \
		--slots 0,0,1
	gwx INVALID_ARGUMENT set-cntlid-slots --sp sp0 --rev "$SP_REV" --slots 8

	# The bdev rules of architecture.md, Common validation, at a cluster's
	# create and at a pool's, each refused before any read, so neither the
	# cluster nor the pool is created: an extent size off a power of two and
	# one below its bound; a store cluster off a power of two and one past
	# its bound; at a pool's create a mirror region off a power of two and one
	# past its bound, a store cluster not below the mirror region, a stripe
	# unit off a power of two and one past its bound, a stripe unit whose row
	# over the pool's slices passes MaxNvmeTcpCmdBytes, a leg count past its
	# bound, and lease timers that break the timer rule (the leg deadline
	# not below the lease; a lease below its floor and a margin above its
	# ceiling, each with all four timers named, so that the request itself
	# is judged before any read, and every relation kept). The pool requests
	# are the test-time shape otherwise, as the bdev rules run after the
	# cntlr, slice and init_ext_cnt bounds.
	gwx INVALID_ARGUMENT create-cluster --name itgwext \
		--extent-size 100000000
	gwx INVALID_ARGUMENT create-cluster --name itgwext \
		--extent-size "$((EXTENT_SIZE / 32))"
	gwx INVALID_ARGUMENT create-cluster --name itgwcl \
		--store-cluster-size "$((DEFAULT_CLUSTER * 3))"
	gwx INVALID_ARGUMENT create-cluster --name itgwcl \
		--store-cluster-size "$((DEFAULT_CLUSTER * 128))"
	local bad
	for bad in \
		"--store-cluster-size $((DEFAULT_CLUSTER * 3))" \
		"--region-size $((DEFAULT_REGION * 3 / 2))" \
		"--region-size $((DEFAULT_REGION * 16))" \
		"--store-cluster-size $DEFAULT_REGION --region-size $DEFAULT_REGION" \
		"--stripe-size $((DEFAULT_STRIPE * 3 / 4))" \
		"--stripe-size $((DEFAULT_STRIPE * 2))" \
		"--legs $((MAX_LEG_CNT + 1))" \
		"--lease-ms $DEFAULT_DEADLINE_MS --deadline-ms $DEFAULT_LEASE_MS"; do
		# Word-split on purpose: each entry is a flag list.
		# shellcheck disable=SC2086
		gwx INVALID_ARGUMENT create-sp --sp spbdev --cntlr-cnt "$SP_CNTLR_CNT" \
			--slice-cnt "$SP_SLICE_CNT" --init-ext-cnt "$SP_INIT_EXT" $bad
	done
	local timers want
	for timers in \
		"--lease-ms 999 --deadline-ms 500 --margin-ms 1000 --hold-ms 10000|the lease 999 ms is outside" \
		"--lease-ms 4000 --deadline-ms 2000 --margin-ms 60001 --hold-ms 10000|the margin 60001 ms is above"; do
		want=${timers#*|}
		timers=${timers%%|*}
		# Word-split on purpose: the entry's first part is a flag list.
		# shellcheck disable=SC2086
		faults_gwx_out INVALID_ARGUMENT create-sp --sp spbdev \
			--cntlr-cnt "$SP_CNTLR_CNT" --slice-cnt "$SP_SLICE_CNT" \
			--init-ext-cnt "$SP_INIT_EXT" $timers
		assert_field "$FAULTS_OUT" \
			".message | contains(\"breaks the timer rule: $want\")" "true" \
			"create-sp $timers: refused by its own end, the one problem named"
	done
	gwx INVALID_ARGUMENT create-sp --sp spbdev --cntlr-cnt "$SP_CNTLR_CNT" \
		--slice-cnt "$((MAX_NVME_TCP_CMD_BYTES / DEFAULT_STRIPE * 2))" \
		--init-ext-cnt "$SP_INIT_EXT" --stripe-size "$DEFAULT_STRIPE"

	# NVMe reserves NSID 0xFFFFFFFF, which names every namespace, and a
	# clone source's namespace id of 0 names none in particular
	# (architecture.md, Subsystems, namespaces and Clones). Both are refused
	# before any read, so a thin device that does not exist is never looked
	# up.
	gwx INVALID_ARGUMENT create-ns --sp sp0 --rev "$SP_REV" \
		--nqn "$NQN_PREFIX:ss0" --idx 4294967295 --td tnone
	gwx INVALID_ARGUMENT create-clone --sp sp0 --rev "$SP_REV" --name clbad \
		--dst-td tnone --src-nqn "$NQN_PREFIX:src0" --src-idx 0 \
		--src-slices 1 --src-stripe 65536 --src-cluster "$DEFAULT_CLUSTER"

	# dnv serves NVMe/TCP only: a node's tr_type is "tcp" in lower case and
	# its adr_fam "ipv4" or "ipv6" (architecture.md, Common validation),
	# judged before the gateway asks the agent its size, so an address no
	# agent listens on hears the rule and not the agent's silence.
	gwx INVALID_ARGUMENT create-cn --addr "$IP":29998 --tr-type TCP
	gwx INVALID_ARGUMENT create-dn --addr "$IP":29998 --adr-fam IPv4

	# GW10 pagination: a count above MaxListCnt is REFUSED, never
	# silently capped, and a page token that is not base64 is malformed
	# input, not an empty page.
	gwx INVALID_ARGUMENT list-clusters --count 2000
	gwx INVALID_ARGUMENT list-clusters --page-token '!!'

	# The other half of the bound: 0 is proto3's "unset" and selects
	# DefaultListCnt (64), so it is ACCEPTED. With itgw the only cluster of
	# this case the page cannot be full, which is why the token comes back
	# empty (a non-full page ends the listing: architecture.md, page_token).
	FAULTS_OUT=$(gw list-clusters --count 0)
	assert_field "$FAULTS_OUT" '.cluster_name | @json' '["itgw"]' \
		"count 0 is accepted and lists the one cluster"
	assert_field "$FAULTS_OUT" '.page_token' "" \
		"count 0: a non-full page ends the listing"

	# The primary threshold's floor (architecture.md, Common validation):
	# primary_unhealthy, after its default, must be at least twice the
	# cluster's cntlr_interval, so one second less is refused. The request is
	# otherwise exactly the one stage 1 then sees accepted at the floor, and
	# the message must carry both numbers judged, each matched whole (the
	# threshold up to the space after it, the interval up to the end of the
	# message), so the refusal is provably this rule's and not some other
	# INVALID_ARGUMENT.
	low=$((2 * interval - 1))
	faults_gwx_out INVALID_ARGUMENT create-sp --sp spthr \
		--cntlr-cnt "$SP_CNTLR_CNT" --slice-cnt "$SP_SLICE_CNT" \
		--init-ext-cnt "$SP_INIT_EXT" --thr-primary "$low"
	assert_eq "$(smoke_jq "$FAULTS_OUT" \
		'.message | contains($p) and endswith($i)' \
		--arg p "event_threshold.primary_unhealthy $low " \
		--arg i "health_check_conf.cntlr_interval $interval")" "true" \
		"the refusal names primary_unhealthy $low and cntlr_interval $interval"
}

# faults_notfound_battery is stage 2 of case C (GW7): one probe per missing id
# — cluster / sp / dn / cn / td / nqn / ns_idx / clone / xfer / migr / cntlr /
# side — plus a repair's name on each call that takes one, a repair's group
# and its bad leg. Every other id a probe names exists, so its
# NOT_FOUND can only be the missing id's own — the cluster probe never reaches
# an SP, the sp probe never reaches a td — which is what makes the battery a
# statement about GW5's resolution order.
faults_notfound_battery() { # <ss nqn> <data grp id> <data leg id>
	local ssNqn=$1 grp=$2 leg=$3

	# GW5: ClusterConf is the first read of every RPC this battery probes, so
	# a missing cluster is refused before the SP is even looked for. The `gw`
	# wrapper puts --cluster BEFORE the subcommand and gatewayctl binds its
	# global flags on the subcommand's flag set as well, so this later
	# --cluster wins.
	gwx NOT_FOUND get-sp --cluster nosuch --sp sp0

	gwx NOT_FOUND get-sp --sp nosuchsp
	gwx NOT_FOUND get-dn --addr "$IP":29999
	gwx NOT_FOUND get-cn --addr "$IP":29999

	# The SP-scoped groups. Each carries the CURRENT token, so the NOT_FOUND
	# is the object's own and never GW6's ABORTED "stale revision" — the
	# token check runs first, so a wrong token would mask every one of these.
	gwx NOT_FOUND delete-td --sp sp0 --rev "$SP_REV" --name nosuchtd
	gwx NOT_FOUND delete-ss --sp sp0 --rev "$SP_REV" \
		--nqn "$NQN_PREFIX:nosuchss"
	gwx NOT_FOUND delete-ns --sp sp0 --rev "$SP_REV" --nqn "$ssNqn" --idx 99
	gwx NOT_FOUND get-clone --sp sp0 --name nosuchclone
	gwx NOT_FOUND get-xfer --sp sp0 --name nosuchxfer
	gwx NOT_FOUND get-migr --sp sp0 --name nosuchmigr

	# A cntlr id the SP does not list, and a side id that is in no leg of the
	# SP (the id-addressed reads of gateway.md, Cntlrs and inspects). Both are
	# refused inside the snapshot, before any agent is dialed.
	gwx NOT_FOUND inspect-cntlr --sp sp0 --id 0xdead
	gwx NOT_FOUND inspect-side --sp sp0 --id 0xdead

	# The repair ids (architecture.md, Repairs). A name the pool does not
	# list is the model op's own exported reason on the three calls that run
	# one, which the gateway answers NOT_FOUND (GW7); a group in no slice,
	# and a bad leg the group's leg_list does not hold, are the create's
	# planning read's, which checks the bad leg's membership in its own read
	# so that an unknown id is NOT_FOUND rather than the FAILED_PRECONDITION
	# model.CreateRepair would raise for it.
	gwx NOT_FOUND get-repair --sp sp0 --name nosuchrep
	gwx NOT_FOUND finish-repair --sp sp0 --rev "$SP_REV" --name nosuchrep
	gwx NOT_FOUND cancel-repair --sp sp0 --rev "$SP_REV" --name nosuchrep
	gwx NOT_FOUND abort-repair --sp sp0 --rev "$SP_REV" --name nosuchrep
	gwx NOT_FOUND create-repair --sp sp0 --rev "$SP_REV" --name r0 \
		--grp 0xdead --bad-legs "$leg"
	gwx NOT_FOUND create-repair --sp sp0 --rev "$SP_REV" --name r0 \
		--grp "$grp" --bad-legs 0xdead
}

# faults_agent_battery is stage 4 of case C (AG2, AG3). It is one batch
# because none of it can write: create-dn calls GetDnSize BEFORE its STM
# (architecture.md, Disk nodes), so an agent that never answers means the
# transaction is never opened at all.
#
# FAULTS_HUNG_SECS / FAULTS_FAST_SECS carry the two wall-clock measurements
# out to the stage, which asserts the AG2 bound on them.
faults_agent_battery() {
	local start out dn0Addr cn2Addr
	dn0Addr=$(dn_addr 0)
	cn2Addr=$(cn_addr 2)

	# A hung LISTENING agent — the interesting case, because the connection
	# succeeds and only the call stalls. The addr must differ from dn0's own
	# or the STM would refuse it as ALREADY_EXISTS; dn0's port spelled with a
	# leading zero reaches the same listener under a name the DnConf key
	# does not hold yet.
	# gatewayctl's own deadline default equals the gateway's agent budget
	# (DefaultGatewayAgentTimeout), so --timeout 30 keeps the driver from
	# firing first and turning the gateway's ABORTED into a client-side
	# DEADLINE_EXCEEDED.
	set_behavior dn0 <<<'{"objects":{"dn":{"hang":true}}}'
	start=$SECONDS
	gw --timeout 30 --expect ABORTED create-dn --addr "$IP:0$DN_PORT_BASE" \
		--location rack9 --tr-svc-id 4429
	FAULTS_HUNG_SECS=$((SECONDS - start))

	# The same hang seen through a read: InspectDiskNode's GetDnInfo is an
	# agent call like any other and gets the same budget (AG3 maps the
	# transport failure to ABORTED).
	gw --timeout 30 --expect ABORTED inspect-dn --addr "$dn0Addr"

	clear_behavior dn0
	# clear_behavior restores: the same read now succeeds. dn_info is null
	# because the fake has accepted no SyncupDn — this suite runs no worker —
	# and applied_revision is 0 for the same reason.
	out=$(gw inspect-dn --addr "$dn0Addr")
	assert_field "$out" '.dn_info' "null" "dn0: DnInfo of an unsynced fake"
	assert_field "$out" '.applied_revision' "0" \
		"dn0: the restored fake has still accepted nothing"

	# A closed port: grpc.NewClient does not block, so the failure surfaces on
	# the call and is refused immediately — nowhere near the agent budget.
	start=$SECONDS
	gwx ABORTED create-dn --addr "$IP":29999 --location rack9 \
		--tr-svc-id 4429
	FAULTS_FAST_SECS=$((SECONDS - start))

	# A STOPPED fake is the third shape: the process is gone, so the CN's
	# port refuses the connection exactly as a closed one does.
	sig_dir cn2 TERM
	wait_gone cn2 "$WAIT_SHORT"
	gwx ABORTED inspect-cn --addr "$cn2Addr"
	start_fake cn cn2 "$cn2Addr" "--size 0"
	wait_until "$WAIT_SHORT" "cn2's port to listen again" ports_up \
		"$(cn_port 2)"
	# And it is well again afterwards, so nothing later in the case inherits
	# a dead node.
	out=$(gw inspect-cn --addr "$cn2Addr")
	assert_field "$out" '.cn_info' "null" "cn2: CnInfo after the restart"
}

# faults_status_rows prints the rows of one reply of a kind, of one pool or,
# with an empty pool, of the cluster, as a JSON list.
faults_status_rows() { # <reply> <kind suffix> <sp name or "">
	jq_of "$1" "[ .row_list[]
		| select(.kind == \"STATUS_KIND_$2\" and .sp_name == \"$3\") ]"
}

# faults_status_stage is stage 7 of the faults case: the status read of
# architecture.md, Clusters, GetClusterStatus, against planted faults. No
# dnv-worker runs in this suite, so every first page carries one row per
# worker role; sp0, clean, its fakes planted with the requests of its
# revision (plant_cntlrs), carries none until a fault is planted. The fault
# levers are the fake's rows, stores and hang levers on the primary's cntlr,
# a leg's health epoch (workerctl set-epoch) and, last, the pool's revision
# key deleted (workerctl del-rev), the lost record that leaves sp0 undriven.
faults_status_stage() { # <primary cn dir> <sp_id> <cntlr_id> <slice> <leg>
	local dir=$1 spId=$2 cntlrId=$3 slice=$4 leg=$5
	local out rows start secs shard token
	reset_cn_fakes
	plant_cntlrs sp0 "$SP_REV"
	out=$(gw get-cluster-status)
	assert_eq "$(jq_of "$(faults_status_rows "$out" WORKER "")" 'length')" \
		"3" "no worker runs: one worker row per role"
	assert_eq "$(jq_of "$out" '[.row_list[] | select(.sp_name == "sp0")]
		| length')" "0" "sp0, clean, lists nothing"
	assert_field "$out" '.sp_cnt' "1" "the page read one pool"
	assert_field "$out" '.page_token' "" "one pool is the last page"

	# A leg the worker found unhealthy whose row the primary reads ERROR:
	# one row of the leg, the epoch and the row merged.
	wctl set-epoch leg --sp sp0 --slice "$slice" --id "$leg" --age 60 \
		>/dev/null
	set_behavior "$dir" <<EOF
{"objects":{"cntlr $spId:$cntlrId":{"rows":{
  "leg_id_to_leg.$leg":{"status":"ERROR","details":"io error"}}}}}
EOF
	rows=$(faults_status_rows "$(gw get-cluster-status)" ROW sp0)
	assert_eq "$(jq_of "$rows" 'length')" "1" "the leg gives one row"
	assert_field "$rows" '.[0].leg_id' "$leg" "the row names the leg"
	assert_field "$rows" '.[0].status' "RES_STATUS_ERROR" \
		"the row carries the leg row's status"
	assert_field "$rows" '.[0].text | test("io error")' "true" \
		"the row carries the leg row's details"
	wctl set-epoch leg --sp sp0 --slice "$slice" --id "$leg" --clear \
		>/dev/null

	# A slice store whose base holds no valid store (or holds a store of
	# another name), which the primary reports as an ERROR row with its
	# reason: one row of the store.
	set_behavior "$dir" <<EOF
{"objects":{"cntlr $spId:$cntlrId":{"rows":{
  "slice_id_to_store.$slice":{"status":"ERROR","reason":"STORE_LOAD_FAILED",
  "details":"load failed"}}}}}
EOF
	rows=$(faults_status_rows "$(gw get-cluster-status)" ROW sp0)
	assert_eq "$(jq_of "$rows" 'length')" "1" \
		"a store that does not load gives one row"
	assert_field "$rows" '.[0].reason' "RES_REASON_STORE_LOAD_FAILED" \
		"the row carries the store row's reason"
	assert_field "$rows" '.[0].slice_id' "$slice" "the row names the slice"
	# A slice store with no free cluster, whose writes that need one wait for
	# a grow for the pool's gate hold, then fail with Capacity Exceeded: a
	# stores lever uses every cluster.
	set_behavior "$dir" <<EOF
{"objects":{"cntlr $spId:$cntlrId":{"stores":{"$slice":{
  "used_clusters":$((DN_EXTENTS * EXTENT_SIZE / DEFAULT_CLUSTER))}}}}}
EOF
	rows=$(faults_status_rows "$(gw get-cluster-status)" SPACE sp0)
	assert_eq "$(jq_of "$rows" 'length')" "1" "a full store gives one row"
	assert_field "$rows" '.[0].slice_id' "$slice" "the row names the slice"
	assert_field "$rows" '.[0].text | test("Capacity Exceeded")' "true" \
		"the row says a write that needs a cluster waits for a grow, then fails"

	# The primary's agent hangs: one UNKNOWN row, and the read ends within
	# the status read's agent budget (StatusAgentTimeout), well inside the
	# gateway's default one (DefaultGatewayAgentTimeout).
	set_behavior "$dir" <<EOF
{"objects":{"cntlr $spId:$cntlrId":{"hang":true}}}
EOF
	start=$SECONDS
	rows=$(faults_status_rows "$(gw get-cluster-status)" REPORT sp0)
	secs=$((SECONDS - start))
	clear_behavior "$dir"
	assert_eq "$(jq_of "$rows" 'length')" "1" "a hung primary gives one row"
	assert_field "$rows" '.[0].status' "RES_STATUS_UNKNOWN" \
		"a hung primary's row reads unknown"
	assert_between "$secs" 2 8 \
		"the hung primary bounds the read at the status read's budget"

	# Pages of one pool each over two pools: the cluster rows on the
	# first page alone, and the token to the second.
	gw create-sp --sp sp1 --cntlr-cnt "$SP_CNTLR_CNT" \
		--slice-cnt "$SP_SLICE_CNT" --init-ext-cnt "$SP_INIT_EXT" >/dev/null
	out=$(gw get-cluster-status --count 1)
	assert_field "$out" '.sp_cnt' "1" "page 1 reads one pool"
	token=$(jq_of "$out" '.page_token')
	assert_ne "$token" "" "page 1 of two carries a token"
	assert_eq "$(jq_of "$(faults_status_rows "$out" WORKER "")" 'length')" \
		"3" "page 1 carries the cluster rows"
	out=$(gw get-cluster-status --count 1 --page-token "$token")
	assert_field "$out" '.sp_cnt' "1" "page 2 reads the other pool"
	assert_eq "$(jq_of "$(faults_status_rows "$out" WORKER "")" 'length')" \
		"0" "page 2 carries no cluster row"
	token=$(jq_of "$out" '.page_token')
	out=$(gw get-cluster-status --count 1 --page-token "$token")
	assert_field "$out" '.sp_cnt' "0" "the empty last page reads no pool"
	assert_field "$out" '.page_token' "" "the empty last page ends it"

	# A lost record: sp0's revision key deleted, which leaves the pool
	# undriven; its row names the key. Last in the case, whose next case's
	# wipe takes the pools away.
	shard=$(printf '%02x' "$(sp_shard sp0)")
	wctl del-rev sp --id "$spId" --shard "$shard" >/dev/null
	rows=$(faults_status_rows "$(gw get-cluster-status)" LOST_RECORD sp0)
	assert_eq "$(jq_of "$rows" 'length')" "1" \
		"the lost revision key gives one row"
	assert_field "$rows" '.[0].object | test(" sp_rev ")' "true" \
		"the row names the pool's revision key"
}

# faults_node_deletes is the node deletes' battery (architecture.md, Disk
# nodes, Controller nodes): without force, a delete is refused unless the
# node's agent proves the node clean, and with force it asks no agent. Its
# subjects are a disk node and a controller node made for it, with no side
# and no cntlr, served by dn0's and cn2's fakes under a second address
# (each port spelled with a leading zero, as the agent battery reaches dn0),
# so the
# battery runs late in the case, when nothing allocates any more, and
# the case's own nodes keep their pool, before the status read, whose last
# step leaves the pool undriven. The fake answers about its one node
# object whatever node id a call names, so the planted state is the new
# node's.
faults_node_deletes() {
	local dnAddr="$IP:0$DN_PORT_BASE" cnAddr="$IP:0$(cn_port 2)"
	local dnId cnId rev out
	gw create-dn --addr "$dnAddr" --location rack9 --tr-svc-id 4429 \
		>/dev/null
	gw create-cn --addr "$cnAddr" --location rack9 --tr-svc-id 4439 \
		>/dev/null
	dnId=$(dn_id_of "$dnAddr")
	cnId=$(cn_id_of "$cnAddr")

	# An agent that holds nothing of the node refuses it as unknown, and
	# the code is passed on.
	reset_state dn0
	clear_behavior dn0
	rev=$(dn_rev_of "$dnAddr")
	assert_no_write "delete-dn of a node its agent does not hold" \
		faults_gwx_out FAILED_PRECONDITION delete-dn --addr "$dnAddr" \
		--rev "$rev"
	assert_field "$FAULTS_OUT" '.message | test("answers code 2")' "true" \
		"delete-dn: an agent that holds no node is refused for it"
	# An agent that has not applied the node's latest state: the fake holds
	# the node's request one revision below the node's.
	plant_clean_node dn0 dn "$dnId" "$((rev - 1))" "$DN_EXTENTS"
	assert_no_write "delete-dn of a node its agent has not applied" \
		faults_gwx_out FAILED_PRECONDITION delete-dn --addr "$dnAddr" \
		--rev "$rev"
	assert_field "$FAULTS_OUT" '.message | test("has not applied")' "true" \
		"delete-dn: an agent behind the node is refused for it"
	# An agent whose latest observation names a leftover: the code is
	# passed on, and force is named as the way on.
	plant_clean_node dn0 dn "$dnId" "$rev" "$DN_EXTENTS"
	set_behavior dn0 <<EOF
{"objects":{"dn":{"reply_code":4,"disk_counts":{"total_ext_cnt":$DN_EXTENTS,
  "free_ext_cnt":$DN_EXTENTS}}}}
EOF
	assert_no_write "delete-dn of a node whose agent names a leftover" \
		faults_gwx_out FAILED_PRECONDITION delete-dn --addr "$dnAddr" \
		--rev "$rev"
	assert_field "$FAULTS_OUT" \
		'.message | test("answers code 4") and test("force")' "true" \
		"delete-dn: a leftover is refused, and force named"
	# A clean code over a store that still holds a side, one extent not
	# free: the disk node's half of the proof.
	set_behavior dn0 <<EOF
{"objects":{"dn":{"disk_counts":{"total_ext_cnt":$DN_EXTENTS,
  "free_ext_cnt":$((DN_EXTENTS - 1))}}}}
EOF
	assert_no_write "delete-dn of a node whose store holds a side" \
		faults_gwx_out FAILED_PRECONDITION delete-dn --addr "$dnAddr" \
		--rev "$rev"
	assert_eq "$(smoke_jq "$FAULTS_OUT" \
		'.message | test("\($f) of the disk.s \($t) extents are free")' \
		--arg f "$((DN_EXTENTS - 1))" --arg t "$DN_EXTENTS")" "true" \
		"delete-dn: a store that holds a side is refused"
	# A stopped agent proves nothing; force deletes the node with no agent
	# call at all.
	sig_dir dn0 TERM
	wait_gone dn0 "$WAIT_SHORT"
	assert_no_write "delete-dn of a node whose agent is stopped" \
		faults_gwx_out FAILED_PRECONDITION delete-dn --addr "$dnAddr" \
		--rev "$rev"
	assert_field "$FAULTS_OUT" '.message | test("did not answer")' "true" \
		"delete-dn: a stopped agent is refused"
	out=$(gw delete-dn --addr "$dnAddr" --rev "$rev" --force)
	assert_field "$out" '.dn_id' "$dnId" "delete-dn --force reply dn_id"
	gwx NOT_FOUND get-dn --addr "$dnAddr" >/dev/null
	start_fake dn dn0 "$(dn_addr 0)" "--size $DN_SIZE"
	wait_until "$WAIT_SHORT" "dn0's port to listen again" ports_up \
		"$DN_PORT_BASE"

	# The controller node's mirror, with no counts to read.
	rev=$(cn_rev_of "$cnAddr")
	plant_clean_node cn2 cn "$cnId" "$rev"
	set_behavior cn2 <<<'{"objects":{"cn":{"reply_code":4}}}'
	assert_no_write "delete-cn of a node whose agent names a leftover" \
		faults_gwx_out FAILED_PRECONDITION delete-cn --addr "$cnAddr" \
		--rev "$rev"
	assert_field "$FAULTS_OUT" \
		'.message | test("answers code 4") and test("force")' "true" \
		"delete-cn: a leftover is refused, and force named"
	sig_dir cn2 TERM
	wait_gone cn2 "$WAIT_SHORT"
	assert_no_write "delete-cn of a node whose agent is stopped" \
		faults_gwx_out FAILED_PRECONDITION delete-cn --addr "$cnAddr" \
		--rev "$rev"
	assert_field "$FAULTS_OUT" '.message | test("did not answer")' "true" \
		"delete-cn: a stopped agent is refused"
	out=$(gw delete-cn --addr "$cnAddr" --rev "$rev" --force)
	assert_field "$out" '.cn_id' "$cnId" "delete-cn --force reply cn_id"
	gwx NOT_FOUND get-cn --addr "$cnAddr" >/dev/null
	start_fake cn cn2 "$(cn_addr 2)" "--size 0"
	wait_until "$WAIT_SHORT" "cn2's port to listen again" ports_up \
		"$(cn_port 2)"
	# The status read runs next over these two fakes' nodes: leave them
	# with no lever and no planted state.
	clear_behavior dn0
	reset_state dn0
	clear_behavior cn2
	reset_state cn2
}

# ---------------------------------------------------------------------------
# The case
# ---------------------------------------------------------------------------

case_faults() {
	CASE=faults

	local ssNqn="$NQN_PREFIX:ss0"
	local out spId slice dataGrp dataLeg metaGrp metaLeg srcSide dstSide
	local primary cntlrId cnAddr cnDir cnId cloneId migrId repLeg
	local dnAddr dnRev nonPrimary forceCloneId

	# -----------------------------------------------------------------
	stage 0 "fixture: the cluster, the nodes and a live sp0 with objects"
	# -----------------------------------------------------------------
	# The faults case of Integration test plan, Cases, runs its batteries on
	# "a live pool": the td-size rule, the ns_idx probe and every precondition
	# need stored state to be checked against, so the whole fixture is arranged
	# first, with the capacity read's space answer before and after sp0's
	# create; the first five numbered steps below are then the refusal,
	# agent and hydration batteries that case describes, a sixth the node
	# deletes' battery and a seventh the status read over planted faults.
	new_cluster
	make_nodes
	# The capacity read (architecture.md, Clusters) sees every node as
	# created: four disk nodes and three controller nodes, nothing charged.
	out=$(gw get-cluster-capacity)
	assert_eq "$(jq_of "$out" '.addr_port_to_dn | length')" "4" \
		"capacity: four disk nodes"
	assert_eq "$(jq_of "$out" '.addr_port_to_cn | length')" "3" \
		"capacity: three controller nodes"
	assert_eq "$(jq_of "$out" \
		'[.addr_port_to_dn[] | select(.free_ext_cnt == .total_ext_cnt and .side_cnt == 0)] | length')" \
		"4" "capacity: every disk node whole and without a side"
	# The space answer for sp0's shape (architecture.md, Clusters,
	# GetClusterCapacity): four disk nodes in four racks, DN_EXTENTS free
	# each, so a group space, one copy, of the disk nodes' extents over the
	# legs of a group, the disk side the smaller beside three controller
	# nodes of CN_EXTENTS; the first data group is sure of DN_EXTENTS, the
	# fourth fullest disk node.
	local ext space
	ext=$(jq_of "$out" '.extent_size')
	out=$(gw get-cluster-capacity --leg-cnt "$DEFAULT_LEGS" \
		--cntlr-cnt "$SP_CNTLR_CNT" --slice-cnt "$SP_SLICE_CNT")
	space=$(jq_of "$out" '.space')
	assert_field "$space" '.limit' "CAPACITY_LIMIT_DN_SPACE" "space: the limit"
	assert_field "$space" '.placeable_bytes' \
		"$((4 * DN_EXTENTS / DEFAULT_LEGS * ext))" "space: placeable"
	assert_field "$space" '.largest_init_ext_cnt' "$DN_EXTENTS" \
		"space: the largest first data group"
	assert_field "$space" '.dn_free_bytes' "$((4 * DN_EXTENTS * ext))" \
		"space: the disk nodes' free bytes"
	assert_field "$space" '.cn_free_bytes' "$((3 * CN_EXTENTS * ext))" \
		"space: the controller nodes' free bytes"
	assert_field "$space" '.dn_charged_bytes' "0" "space: no disk byte charged"
	assert_field "$space" '.pool_cnt' "0" "space: no pool"
	# The read with no --max-data-groups sizes the metadata group for the
	# cluster's stored max_data_groups and echoes it; one for pools of 16
	# data groups echoes 16, and its metadata group, never smaller, leaves
	# the largest first data group no larger, while the placeable bytes,
	# which no max_data_groups enters while a first data group fits, stay.
	local storedGroups space16
	storedGroups=$(jq_of "$(raw_key "$(cluster_key)")" \
		'.bdev_conf.store_conf.max_data_groups')
	is_num "$storedGroups" "the cluster's stored max_data_groups"
	assert_field "$space" '.max_data_groups' "$storedGroups" \
		"space: the cluster's max_data_groups echoed"
	out=$(gw get-cluster-capacity --leg-cnt "$DEFAULT_LEGS" \
		--cntlr-cnt "$SP_CNTLR_CNT" --slice-cnt "$SP_SLICE_CNT" \
		--max-data-groups 16)
	space16=$(jq_of "$out" '.space')
	assert_field "$space16" '.max_data_groups' "16" \
		"space at 16 data groups: max_data_groups echoed"
	assert_eq "$(jq_of "$space16" \
		".largest_init_ext_cnt | tonumber <= $(jq_of "$space" \
			'.largest_init_ext_cnt')")" "true" \
		"space at 16 data groups: the largest first data group is at most the default read's"
	assert_field "$space16" '.placeable_bytes' \
		"$(jq_of "$space" '.placeable_bytes')" \
		"space at 16 data groups: the placeable bytes stay"
	make_sp sp0
	verify_sp sp0
	assert_eq "$SP_REV" "1" "sp0: SpRev is 1 after create-sp"
	# After the create the records show the charge: one metadata and one data
	# group per slice, each of the default leg count, and the pool's cntlrs
	# on their controller nodes.
	out=$(gw get-cluster-capacity)
	assert_eq "$(jq_of "$out" '[.addr_port_to_dn[] | .side_cnt] | add')" \
		"$((2 * DEFAULT_LEGS * SP_SLICE_CNT))" \
		"capacity: the sides of sp0 are charged"
	assert_eq "$(jq_of "$out" '[.addr_port_to_cn[] | .cntlr_cnt] | add')" \
		"$SP_CNTLR_CNT" "capacity: the cntlrs of sp0 are charged"
	# And the space answer charges them: the pool's legs on the disk nodes,
	# its footprint on each cntlr's controller node, and the disk side's
	# share of what is left, whichever disk nodes took the larger legs.
	out=$(gw get-cluster-capacity --leg-cnt "$DEFAULT_LEGS" \
		--cntlr-cnt "$SP_CNTLR_CNT" --slice-cnt "$SP_SLICE_CNT")
	space=$(jq_of "$out" '.space')
	assert_field "$space" '.dn_charged_bytes' "$((SP_EXT_COST * ext))" \
		"space: sp0's legs charged"
	assert_field "$space" '.cn_charged_bytes' \
		"$((SP_CNTLR_CNT * SP_SLICE_CNT * SP_FOOTPRINT * ext))" \
		"space: sp0's footprint charged on each cntlr's controller node"
	assert_field "$space" '.placeable_bytes' \
		"$(((4 * DN_EXTENTS - SP_EXT_COST) / DEFAULT_LEGS * ext))" \
		"space: placeable after sp0"
	assert_field "$space" '.pool_cnt' "1" "space: one pool"

	# Five thin devices with four different roles. t0 is never flipped, so
	# it is both the namespace's backing device and step 3's uncreated
	# snapshot origin; tp IS flipped and carries the uncreated snapshot ts;
	# t2 is twice t0's size, which step 3 refuses to move the namespace to.
	gw create-td --sp sp0 --rev "$SP_REV" --name t0 --size "$TD_SIZE" \
		>/dev/null
	refresh_rev sp0
	gw create-td --sp sp0 --rev "$SP_REV" --name t1 --size "$TD_SIZE" \
		>/dev/null
	refresh_rev sp0
	gw create-td --sp sp0 --rev "$SP_REV" --name t2 \
		--size "$((2 * TD_SIZE))" >/dev/null
	refresh_rev sp0
	gw create-td --sp sp0 --rev "$SP_REV" --name tp --size "$TD_SIZE" \
		>/dev/null
	refresh_rev sp0
	# The first worker-role flip (Integration test plan,
	# The etcd verification, `workerctl`), the one write workerctl is allowed
	# to make here: the sp-worker's created flip of tp, without which
	# architecture.md, Thin devices, refuses to snapshot it. It goes through
	# model.FlipCreated, so it bumps SpRev exactly as the worker's would.
	wctl set-created --sp sp0 --name tp >/dev/null
	refresh_rev sp0
	# A snapshot inherits its origin's size, which is the one case
	# architecture.md, Thin devices, lets size be 0 (GW17).
	gw create-td --sp sp0 --rev "$SP_REV" --name ts --ori tp >/dev/null
	refresh_rev sp0

	out=$(sp_json sp0)
	assert_field "$out" '.tds | keys | @json' '["t0","t1","t2","tp","ts"]' \
		"sp0: the five thin devices"
	assert_field "$out" '.tds.tp.created' "true" "tp: created after the flip"
	assert_field "$out" '.tds.t0.created' "false" "t0: still uncreated"
	assert_field "$out" '.tds.ts.created' "false" "ts: still uncreated"
	assert_field "$out" '.tds.ts.origin_td_id == .tds.tp.td_id' "true" \
		"ts: origin_td_id is tp's td_id"
	assert_field "$(gw list-tds --sp sp0)" '.name_to_td | keys | @json' \
		'["t0","t1","t2","tp","ts"]' "list-tds read-back agrees"

	# One subsystem with one namespace on t0: step 2 needs a live nqn to
	# probe a missing ns_idx in, and step 3 needs both the "subsystem still
	# holds namespaces" and the "td backs a namespace" refusals.
	gw create-ss --sp sp0 --rev "$SP_REV" --nqn "$ssNqn" >/dev/null
	refresh_rev sp0
	gw create-ns --sp sp0 --rev "$SP_REV" --nqn "$ssNqn" --idx 1 --td t0 \
		>/dev/null
	refresh_rev sp0
	out=$(sp_json sp0)
	assert_field "$out" ".subsystems[\"$ssNqn\"].ns_list | length" "1" \
		"ss0: one namespace"
	assert_field "$out" ".subsystems[\"$ssNqn\"].ns_list[0].ns_idx" "1" \
		"ss0: ns_idx 1 (a uint32, so a JSON number)"
	assert_field "$(gw list-sss --sp sp0)" \
		".nqn_to_subsystem[\"$ssNqn\"].model" "dnv" \
		"list-sss read-back: model"

	# One clone whose destination is t1 — step 3's "td is a clone
	# destination" refusal and step 5's DeleteClone subject.
	gw create-clone --sp sp0 --rev "$SP_REV" --name cl0 --dst-td t1 \
		--src-nqn "$NQN_PREFIX:src0" --src-idx 1 --src-slices 1 \
		--src-stripe 65536 --src-cluster "$DEFAULT_CLUSTER" >/dev/null
	refresh_rev sp0
	out=$(sp_json sp0)
	assert_field "$out" '.clones.cl0.dst_td_id == .tds.t1.td_id' "true" \
		"cl0: destination is t1"
	assert_eq "$(smoke_jq "$out" '.clone_bm_idx.cl0 | @json')" '[]' \
		"cl0: no source bitmap chunks yet"

	# One migration on the METADATA group's first leg: step 3's create-migr
	# and create-repair in a group whose legs a migration already changes
	# name it, and the data group stays whole for the repair probes of step
	# 2 and the repair of step 5.
	metaGrp=$(sp_grp_id sp0 meta 0)
	metaLeg=$(sp_leg_id sp0 meta 0 0)
	srcSide=$(sp_side_id sp0 meta 0 0)
	gw create-migr --sp sp0 --rev "$SP_REV" --name m0 \
		--src-side "$srcSide" >/dev/null
	refresh_rev sp0
	out=$(sp_json sp0)
	assert_field "$out" \
		'.slices | to_entries[0].value.meta_grp_list[0].leg_list[0].side_list | length' \
		"1" "m0: the moved leg keeps its one side while the migration copies"
	assert_field "$out" '.migrs.m0.new_leg.side_list[0].provisioned' \
		"false" "m0: the new leg's side starts unprovisioned ([D15])"
	out=$(gw get-migr --sp sp0 --name m0)
	migrId=$(jq_of "$out" '.migr.migr_id')
	dstSide=$(jq_of "$out" '.migr.dst_side_id')
	assert_field "$out" '.migr.src_side_id' "$srcSide" \
		"get-migr read-back: src_side_id"
	assert_field "$out" '.migr.state' "MIGR_STATE_COPYING" \
		"get-migr read-back: state"
	assert_ne "$dstSide" "$srcSide" "m0: the new leg's side is a new side"

	# The data group and its first leg, which step 2's repair probes name.
	dataGrp=$(sp_grp_id sp0 data 0)
	dataLeg=$(sp_leg_id sp0 data 0 0)

	spId=$(sp_id_of sp0)
	slice=$(sp_first_slice sp0)
	assert_ne "$spId" "0" "sp0: sp_id"
	assert_ne "$slice" "0" "sp0: slice_id"

	# -----------------------------------------------------------------
	stage 1 "validation battery, then a pool at the primary threshold's floor"
	# -----------------------------------------------------------------
	# The primary threshold's floor is twice the cluster's cntlr_interval, read
	# from the stored conf rather than typed: the cluster took the gateway's
	# default, and the floor moves with it.
	local interval floor
	interval=$(jq_of "$(raw_key "$(cluster_key)")" \
		'.health_check_conf.cntlr_interval')
	case "$interval" in
	'' | 0 | *[!0-9]*)
		die "no usable health_check_conf.cntlr_interval in the stored" \
			"ClusterConf: '$interval'"
		;;
	esac
	floor=$((2 * interval))
	# ONE shared bracket around the whole batch: the claim
	# being proved is about the batch ("none of these wrote"), and a
	# per-call bracket would only re-assert it more slowly.
	local before after
	before=$(faults_sp_snapshot sp0)
	assert_no_write "step 1: the validation battery" \
		faults_validation_battery "$interval"
	after=$(faults_sp_snapshot sp0)
	assert_eq "$after" "$before" "step 1: sp0's content must not change"

	# The floor's other side, outside the bracket because it writes: the
	# battery's refused request with primary_unhealthy exactly at the floor
	# is accepted, and the threshold is stored exactly as sent — the three
	# members the request left at zero stay zero, resolved only when read
	# (architecture.md, Common validation). The extra pool is then latched
	# and drained, the way case S stage 19 tears sp0 down, and must give
	# every node back exactly what its create took, so no later count of the
	# case moves.
	local nodesBefore nodesAfter thrRev
	nodesBefore=$(faults_node_snapshot)
	gw create-sp --sp spthr --cntlr-cnt "$SP_CNTLR_CNT" \
		--slice-cnt "$SP_SLICE_CNT" --init-ext-cnt "$SP_INIT_EXT" \
		--thr-primary "$floor" >/dev/null
	verify_sp spthr
	assert_field "$(sp_json spthr)" \
		'.sp_conf.event_threshold
		 | [ .primary_unhealthy, .cntlr_unhealthy, .side_unhealthy,
		     .leg_unhealthy ] | @json' \
		"[$floor,0,0,0]" "spthr: event_threshold is stored exactly as sent"
	assert_field "$(gw get-sp --sp spthr)" \
		'.sp_conf.event_threshold.primary_unhealthy' "$floor" \
		"get-sp read-back agrees on primary_unhealthy"
	thrRev=$(gw_sp_rev spthr)
	gw delete-sp --sp spthr --rev "$thrRev" >/dev/null
	out=$(wctl drain-sp --sp spthr)
	assert_field "$out" '.sp_deleted' "true" \
		"spthr: the drain reached its final STM"
	gwx NOT_FOUND get-sp --sp spthr
	nodesAfter=$(faults_node_snapshot)
	assert_eq "$nodesAfter" "$nodesBefore" \
		"spthr: every node is back to where its create found it"
	# sp0 is another pool: its token is untouched by spthr's whole life.
	assert_eq "$(sp_rev_of sp0)" "$SP_REV" "sp0's SpRev after spthr"

	# -----------------------------------------------------------------
	stage 2 "NOT_FOUND battery: one probe per missing id"
	# -----------------------------------------------------------------
	before=$(faults_sp_snapshot sp0)
	assert_no_write "step 2: the NOT_FOUND battery" \
		faults_notfound_battery "$ssNqn" "$dataGrp" "$dataLeg"
	after=$(faults_sp_snapshot sp0)
	assert_eq "$after" "$before" "step 2: sp0's content must not change"

	# -----------------------------------------------------------------
	stage 3 "precondition battery on the live sp0"
	# -----------------------------------------------------------------
	# Each of these is bracketed on its own: unlike steps 1 and 2
	# every one of them reaches deep into a transaction that WOULD have
	# written had the guard not fired, so which one of them wrote is the
	# question worth being able to answer.
	before=$(faults_sp_snapshot sp0)

	# A cluster whose three globals still count objects cannot go
	# (architecture.md, Clusters).
	assert_no_write "delete-cluster while the cluster is not empty" \
		gwx FAILED_PRECONDITION delete-cluster

	# A DN that still hosts sides (architecture.md, Disk nodes). The token
	# must be right, or GW6's ABORTED would fire before the guard is reached.
	dnAddr=$(sp_side_addr sp0 data 0 0)
	dnRev=$(dn_rev_of "$dnAddr")
	assert_no_write "delete-dn while it still hosts sides" \
		gwx FAILED_PRECONDITION delete-dn --addr "$dnAddr" --rev "$dnRev"
	# Force skips the agent's proof alone, never this refusal.
	assert_no_write "delete-dn --force while it still hosts sides" \
		gwx FAILED_PRECONDITION delete-dn --addr "$dnAddr" --rev "$dnRev" \
		--force

	# An SP that still holds tds, nqns, clones or xfers, the four name lists
	# (gateway.md, Storage pools and GrowSlice); a migration is no list of
	# the precondition, since the drain deletes it with the pool.
	assert_no_write "delete-sp while it still holds objects" \
		gwx FAILED_PRECONDITION delete-sp --sp sp0 --rev "$SP_REV"

	# A subsystem that still holds namespaces
	# (architecture.md, Subsystems, namespaces).
	assert_no_write "delete-ss while it still holds a namespace" \
		gwx FAILED_PRECONDITION delete-ss --sp sp0 --rev "$SP_REV" \
		--nqn "$ssNqn"

	# architecture.md, Cntlrs, both rows: the primary is never deletable, and
	# a non-primary must be disabled first. Both cntlrs of a fresh SP are
	# enabled, so the two ids cover the two guards exactly.
	primary=$(sp_primary_cntlr sp0)
	cntlrId=${primary%% *}
	cnAddr=${primary##* }
	nonPrimary=$(faults_nonprimary_cntlr sp0)
	assert_ne "$nonPrimary" "$cntlrId" "the non-primary cntlr is a different one"
	assert_no_write "delete-cntlr of the primary" \
		gwx FAILED_PRECONDITION delete-cntlr --sp sp0 --rev "$SP_REV" \
		--id "$cntlrId"
	assert_no_write "delete-cntlr of an enabled non-primary" \
		gwx FAILED_PRECONDITION delete-cntlr --sp sp0 --rev "$SP_REV" \
		--id "$nonPrimary"

	# architecture.md, Thin devices: the primary takes a snapshot from its
	# origin's lvols, which every slice's store must already hold, so a
	# snapshot of an uncreated origin is refused — and refused BEFORE the id
	# minter exists, which is what makes this bracket meaningful (an id
	# consumed here would be visible for ever, since ids are never reused).
	assert_no_write "snapshot of an uncreated origin" \
		gwx FAILED_PRECONDITION create-td --sp sp0 --rev "$SP_REV" \
		--name tsnap --ori t0

	# The three delete guards of architecture.md, Thin devices, one probe
	# each. All three are decided INSIDE the deleting transaction — the third
	# on the snapshots its plan found, verified by the pool's identity and
	# revision — which is what makes them race-proof rather than merely
	# correct.
	assert_no_write "delete-td backing a namespace" \
		gwx FAILED_PRECONDITION delete-td --sp sp0 --rev "$SP_REV" --name t0
	assert_no_write "delete-td that is a clone destination" \
		gwx FAILED_PRECONDITION delete-td --sp sp0 --rev "$SP_REV" --name t1
	assert_no_write "delete-td with an uncreated snapshot child" \
		gwx FAILED_PRECONDITION delete-td --sp sp0 --rev "$SP_REV" --name tp

	# A group's legs change one at a time (architecture.md, Migrations): a
	# second migration in the group m0 moves a leg of is refused.
	assert_no_write "create-migr in a group a migration already changes" \
		gwx FAILED_PRECONDITION create-migr --sp sp0 --rev "$SP_REV" \
		--name m1 --src-side "$srcSide"
	# A re-send of m0 hears its name taken, which the planning read answers
	# ahead of its source side and of the scan (architecture.md,
	# Migrations).
	assert_no_write "create-migr re-sent under m0's name" \
		gwx ALREADY_EXISTS create-migr --sp sp0 --rev "$SP_REV" \
		--name m0 --src-side "$srcSide"

	# A namespace moves only to a thin device of its own size
	# (architecture.md, Subsystems, namespaces): its hosts keep the size
	# they read. t2 is twice t0's, and the refusal names both sizes.
	assert_no_write "set-ns-dev onto a thin device of another size" \
		faults_gwx_out FAILED_PRECONDITION set-ns-dev --sp sp0 \
		--rev "$SP_REV" --nqn "$ssNqn" --idx 1 --td t2
	assert_field "$FAULTS_OUT" \
		"(.message | contains(\"$TD_SIZE\")) and (.message | contains(\"$((2 * TD_SIZE))\"))" \
		"true" "the size refusal names both sizes"

	# A migration that is not whole cannot finish (architecture.md,
	# Migrations): m0 copies until step 5 plays it whole, and the refusal is
	# decided from the record.
	assert_no_write "finish-migr while m0 copies" \
		faults_gwx_out FAILED_PRECONDITION finish-migr --sp sp0 \
		--rev "$SP_REV" --name m0
	assert_field "$FAULTS_OUT" \
		'.message | test("is not whole yet")' "true" \
		"m0: the refusal is the copy's"

	# A repair of the group m0 changes is refused in the create's planning
	# read, before the leg's health is judged (architecture.md, Repairs),
	# naming the migration.
	assert_no_write "create-repair in a group a migration changes" \
		faults_gwx_out FAILED_PRECONDITION create-repair --sp sp0 \
		--rev "$SP_REV" --name r0 --grp "$metaGrp" --bad-legs "$metaLeg"
	assert_field "$FAULTS_OUT" \
		'.message | test("has the migration \"m0\"")' "true" \
		"the refused repair names the running migration"

	# The seventeenth guard of this stage — an SP-level mutator refused
	# because the SP is `deleting` — has no probe HERE on purpose: `delete-sp`
	# sets the flag
	# (gateway.md, Storage pools and GrowSlice), and stage 19 of case S drives
	# the gate for real. It cannot be driven here, because this stage's sp0
	# must stay live for the rest of the battery and the latch is one-way.

	after=$(faults_sp_snapshot sp0)
	assert_eq "$after" "$before" "step 3: sp0's content must not change"
	# The token is still the one the stage started with: a refusal consumes
	# nothing, so every call above was made with a token that was still
	# current when the next one went out.
	assert_eq "$(sp_rev_of sp0)" "$SP_REV" \
		"step 3: SpRev is untouched by the refusals"

	# -----------------------------------------------------------------
	stage 4 "agent faults: hung, closed and stopped agents are ABORTED"
	# -----------------------------------------------------------------
	# One bracket for the batch: CreateDiskNode calls GetDnSize before it
	# opens its STM (architecture.md, Disk nodes), so a hung agent means no
	# transaction is ever started — and InspectDiskNode/InspectControllerNode
	# are read-only to begin with.
	before=$(faults_sp_snapshot sp0)
	FAULTS_HUNG_SECS=0
	FAULTS_FAST_SECS=0
	assert_no_write "step 4: the agent-fault battery" faults_agent_battery
	after=$(faults_sp_snapshot sp0)
	assert_eq "$after" "$before" "step 4: sp0's content must not change"

	# The AG2 bound: DefaultGatewayAgentTimeout bounds the hang, and this
	# asserts a generous upper fence rather than a tight one, because the
	# window also contains one ssh round trip and the gateway's own dial.
	assert_between "$FAULTS_HUNG_SECS" 10 15 \
		"a hung listening agent bounds the RPC at the AG2 budget"
	# The other half of the same claim: a refusal that needs no timeout does
	# not spend one.
	assert_between "$FAULTS_FAST_SECS" 0 5 \
		"a closed port is refused without waiting for the budget"

	# -----------------------------------------------------------------
	stage 5 "the primary's report: a copy and a replace must be PROVEN"
	# -----------------------------------------------------------------
	# architecture.md, Clones and Repairs, make both of these a proof the
	# primary's report gives. A clone deleted before its copy is detached
	# from its source loses every cluster never copied, and a repair
	# finished before its replace is whole frees the only copy of what the
	# bad leg held, so a report that does not show it and an unreachable
	# agent are both "not proven" — the same FAILED_PRECONDITION,
	# deliberately. force is the other half of the clone's rule and is
	# proved here too (Integration test plan, Cases, the faults case): an
	# operator whose agent is never coming back must still be able to delete
	# the clone, so DeleteClone is driven twice against a STOPPED agent —
	# refused unforced, committed forced. A repair has no force: its finish
	# frees a side, and a cancel ends a repair whose replace cannot be
	# proven. The fakes are planted with the requests of the pool's
	# revision (plant_cntlrs), from which they report.

	# --- DeleteClone, on the PRIMARY cntlr's CN: the clone copies, not
	# detached, in the primary's report.
	cnDir=$(cn_dir_of "$cnAddr")
	cnId=$(cn_id_of "$cnAddr")
	cloneId=$(jq_of "$(gw get-clone --sp sp0 --name cl0)" '.clone.clone_id')
	plant_cntlrs sp0 "$SP_REV"
	assert_no_write "delete-clone of a copy the primary does not show detached" \
		faults_gwx_out FAILED_PRECONDITION delete-clone --sp sp0 \
		--rev "$SP_REV" --name cl0
	assert_field "$FAULTS_OUT" \
		'.message | test("has not finished hydrating")' "true" \
		"cl0: the refusal is the copy's, not some other precondition"

	# The agent gone. architecture.md, Clones, is explicit that silence is
	# not proof, so this must be the SAME refusal and never a pass.
	sig_dir "$cnDir" TERM
	wait_gone "$cnDir" "$WAIT_SHORT"
	assert_no_write "delete-clone while the primary's CN agent is stopped" \
		faults_gwx_out FAILED_PRECONDITION delete-clone --sp sp0 \
		--rev "$SP_REV" --name cl0
	assert_field "$FAULTS_OUT" '.message | test("hydration is unproven")' \
		"true" "cl0: an unreachable CN is unproven, not proven-not-done"
	start_fake cn "$cnDir" "$cnAddr" "--size 0"
	wait_until "$WAIT_SHORT" "$cnDir's port to listen again" ports_up \
		"${cnAddr##*:}"

	# A clones lever reports the clone detached: the whole proof.
	set_behavior "$cnDir" <<EOF
{"objects":{"cntlr $spId:$cntlrId":{"clones":{"$cloneId":{"detached":true}}}}}
EOF
	out=$(gw delete-clone --sp sp0 --rev "$SP_REV" --name cl0)
	assert_field "$out" '.clone_id' "$cloneId" "delete-clone returns cl0's id"
	refresh_rev sp0
	clear_behavior "$cnDir"
	# The proof let the LATCH through, which is all the RPC does
	# (gateway.md, Clones); the drain that finishes it is the coordinator's,
	# stood in for here.
	assert_field "$(sp_json sp0)" '.clones.cl0.deleting' "true" \
		"cl0: the proven delete latched it"
	wctl drain-clone --sp sp0 --name cl0 >/dev/null
	# cl0 has no chunk keys, so its drain is the final STM alone, which bumps
	# SpRev once (dnv-worker.md, CLD12): the cached token has to follow it
	# exactly as it follows a mutator's.
	refresh_rev sp0
	out=$(sp_json sp0)
	assert_field "$out" '.clones | length' "0" "cl0: the Clone key is gone"
	assert_field "$out" '.sp_conf.clone_name_list | length' "0" \
		"cl0: it left clone_name_list too"
	assert_field "$(gw get-sp --sp sp0)" '.sp_conf.clone_name_list | length' \
		"0" "get-sp read-back agrees the clone is gone"

	# --- DeleteClone with force = true, against the SAME stopped CN.
	# The other half of architecture.md, Clones: force is not a shortcut past
	# a proof that could be waited for, it is the only exit when the proof can
	# never arrive — a clone whose primary's CN is gone for good. cl0 was spent
	# on the refusals above, so the override needs a clone of its own; t1 is a
	# free destination again now that cl0 is deleted.
	out=$(gw create-clone --sp sp0 --rev "$SP_REV" --name cl-force \
		--dst-td t1 --src-nqn "$NQN_PREFIX:src0" --src-idx 1 \
		--src-slices 1 --src-stripe 65536 --src-cluster "$DEFAULT_CLUSTER")
	refresh_rev sp0
	forceCloneId=$(jq_of "$out" '.clone_id')
	assert_ne "$forceCloneId" "0" "cl-force: create-clone returned an id"
	sig_dir "$cnDir" TERM
	wait_gone "$cnDir" "$WAIT_SHORT"
	# The pairing is what the faults case asks for (Integration test plan,
	# Cases): in the very same stopped state, force = false still refuses…
	assert_no_write "delete-clone of cl-force unforced, the CN stopped" \
		faults_gwx_out FAILED_PRECONDITION delete-clone --sp sp0 \
		--rev "$SP_REV" --name cl-force
	assert_field "$FAULTS_OUT" '.message | test("hydration is unproven")' \
		"true" "cl-force: unforced, the stopped CN is still unproven"
	# … and force = true commits anyway, because AG1's GetCntlrInfo is
	# SKIPPED rather than attempted and forgiven — phase 1 does not even
	# resolve the primary, so an unreachable CN cannot fail the call.
	out=$(gw delete-clone --sp sp0 --rev "$SP_REV" --name cl-force --force)
	assert_field "$out" '.clone_id' "$forceCloneId" \
		"delete-clone --force returns cl-force's id"
	refresh_rev sp0
	# Ground truth, not the reply code: the override must COMMIT its latch with
	# the CN unreachable. The drain that follows is run by `wctl drain-clone`,
	# which links no agent client at all — so what it shows is that the etcd
	# side finishes with the CN down, NOT that the coordinator would make no
	# agent call (CLD10). That property is only observable where the real
	# coordinator runs: the drain case (dnv-worker.md, Integration test plan,
	# Cases).
	# Bracketed, not dotted: jq reads `.clones.cl-force` as a subtraction.
	assert_field "$(sp_json sp0)" '.clones["cl-force"].deleting' "true" \
		"cl-force: --force latched it with the CN unreachable"
	wctl drain-clone --sp sp0 --name cl-force >/dev/null
	refresh_rev sp0
	out=$(sp_json sp0)
	assert_field "$out" '.clones | length' "0" \
		"cl-force: the drain removed the Clone key"
	assert_field "$out" '.sp_conf.clone_name_list | length' "0" \
		"cl-force: it left clone_name_list too"
	start_fake cn "$cnDir" "$cnAddr" "--size 0"
	wait_until "$WAIT_SHORT" "$cnDir's port to listen again" ports_up \
		"${cnAddr##*:}"

	# --- FinishRepair, on the PRIMARY cntlr's CN: a repair of the data
	# group's first leg, created once the suite plays the leg's health epoch
	# and moved to STARTED as the sp worker's verdict would.
	wctl set-epoch leg --sp sp0 --slice "$slice" --id "$dataLeg" --age 60 \
		>/dev/null
	out=$(gw create-repair --sp sp0 --rev "$SP_REV" --name r0 \
		--grp "$dataGrp" --bad-legs "$dataLeg")
	refresh_rev sp0
	repLeg=$(jq_of "$out" '.new_leg_id')
	wctl set-repair-stage --sp sp0 --name r0 --stage started >/dev/null
	refresh_rev sp0
	# The primary's report shows the new leg filling, the replace not whole.
	plant_cntlrs sp0 "$SP_REV"
	assert_no_write "finish-repair of a replace the primary does not show whole" \
		faults_gwx_out FAILED_PRECONDITION finish-repair --sp sp0 \
		--rev "$SP_REV" --name r0
	assert_field "$FAULTS_OUT" \
		'.message | test("does not show the replace whole")' "true" \
		"r0: the refusal is the replace's"
	# The agent gone: the same refusal, never a pass.
	sig_dir "$cnDir" TERM
	wait_gone "$cnDir" "$WAIT_SHORT"
	assert_no_write "finish-repair while the primary's CN agent is stopped" \
		faults_gwx_out FAILED_PRECONDITION finish-repair --sp sp0 \
		--rev "$SP_REV" --name r0
	assert_field "$FAULTS_OUT" '.message | test("not proven whole")' \
		"true" "r0: an unreachable CN is unproven"
	start_fake cn "$cnDir" "$cnAddr" "--size 0"
	wait_until "$WAIT_SHORT" "$cnDir's port to listen again" ports_up \
		"${cnAddr##*:}"
	# A slot lever makes the new leg healthy, which ends the replace: the
	# whole proof, and the finish frees the bad leg's side.
	set_behavior "$cnDir" <<EOF
{"objects":{"cntlr $spId:$cntlrId":{"mirrors":{"$dataGrp":{"slots":{
  "$repLeg":{"state":"HEALTHY"}}}}}}}
EOF
	gw finish-repair --sp sp0 --rev "$SP_REV" --name r0 >/dev/null
	refresh_rev sp0
	clear_behavior "$cnDir"
	out=$(sp_json sp0)
	assert_field "$out" '.sp_conf.repair_name_list | length' "0" \
		"r0: the Repair key is gone"
	assert_eq "$(smoke_grp_leg_ids sp0 "$dataGrp" | grep -cx "$repLeg")" "1" \
		"r0: the new leg is in its group"
	dataLeg=$repLeg

	# --- FinishMigration reads the primary's report too: the sp worker
	# writes the migration's WHOLE state from the primary's report of the
	# replace, and the finish, which frees the moved side, takes it only
	# while the primary's report at the pool's revision shows the group's
	# mirror running with the new leg healthy and no slot of the old leg
	# (architecture.md, Migrations). The suite plays WHOLE; the primary's
	# fake, planted with the request of the pool's revision, reports the
	# new leg filling, and the finish is refused with nothing written; a
	# slot lever then makes the new leg healthy, which ends the replace,
	# and the finish puts m0's new leg in the moved leg's place and frees
	# the moved side.
	play_migr_state sp0 m0 whole
	local migrLeg
	migrLeg=$(jq_of "$(gw get-migr --sp sp0 --name m0)" '.migr.new_leg.leg_id')
	plant_cntlrs sp0 "$SP_REV"
	assert_no_write "finish-migr of a move the primary's mirror does not show whole" \
		faults_gwx_out FAILED_PRECONDITION finish-migr --sp sp0 \
		--rev "$SP_REV" --name m0
	assert_field "$FAULTS_OUT" \
		'.message | test("the finish would free a leg the mirror uses")' "true" \
		"m0: the refused finish names the leg the mirror uses"
	set_behavior "$cnDir" <<EOF
{"objects":{"cntlr $spId:$cntlrId":{"mirrors":{"$metaGrp":{"slots":{
  "$migrLeg":{"state":"HEALTHY"}}}}}}}
EOF
	out=$(gw finish-migr --sp sp0 --rev "$SP_REV" --name m0)
	assert_field "$out" '.migr_id' "$migrId" "finish-migr returns m0's id"
	refresh_rev sp0
	out=$(sp_json sp0)
	assert_field "$out" \
		'.slices | to_entries[0].value.meta_grp_list[0].leg_list[0].side_list[0].side_id' \
		"$dstSide" "m0: the new leg's side is the leg's side"
	assert_field "$out" '.migrs | length' "0" "m0: the Migration key is gone"
	assert_field "$out" '.sp_conf.migr_name_list | length' "0" \
		"m0: it left migr_name_list too"
	reset_cn_fakes

	# -----------------------------------------------------------------
	stage 6 "the node deletes: unproven nodes refused, force deletes"
	# -----------------------------------------------------------------
	faults_node_deletes

	# -----------------------------------------------------------------
	stage 7 "the status read: the rows of planted faults, its pages"
	# -----------------------------------------------------------------
	# The status read (architecture.md, Clusters, GetClusterStatus) lists
	# what is wrong, from etcd and the primary's latest report; its rows
	# for each planted fault, and its pages.
	faults_status_stage "$cnDir" "$spId" "$cntlrId" "$slice" "$dataLeg"

	# Leave every fake this case touched exactly as case_reset would: the
	# next case wipes etcd but a stale behavior file would outlive it.
	clear_behavior dn0
	reset_cn_fakes
}

# ---------------------------------------------------------------------------
# Case D — restart (Integration test plan, Cases): kill -9 one instance under
# load
# ---------------------------------------------------------------------------
#
# The case that proves (d) of Integration test plan, What the suite proves.
# Two claims, and nothing else:
#
#   crash atomicity — a gateway SIGKILLed with no drain in the middle of a
#   wave of CreateStoragePool calls leaves every SP of that wave either
#   COMPLETE (the whole write set) or ABSENT (not one key of it). gateway.md,
#   Storage pools and GrowSlice, puts the entire write set — SpConf, SpName,
#   every Cntlr, every Slice, the per-DN and per-CN bookkeeping and SpRev —
#   into ONE STM, and etcd commits a transaction or it does not, so a third
#   state cannot exist. If one shows up here the case must fail loudly: that
#   is the whole point of the case.
#
#   statelessness — the killed instance restarts on the identical command
#   line with no cleanup step of any kind, because a gateway writes nothing to
#   etcd that describes itself (GW1: no leader election, no registration
#   key, no lease, no shard split). Step 5 proves that by enumerating the
#   kinds present in the store and requiring every one of them to be a kind
#   (architecture.md, Key table) owned by the DATA.
#
# Every helper below carries the `restart_` prefix so it cannot collide with a
# helper of the other case files spliced into the same script.

# restart_sp_conf_cnt counts the `sp_conf` keys of one SP NAME inside a full
# key dump. architecture.md, Key grammar, joins key fields with a single space
# and forbids a space in any field, so awk's fields ARE the key fields — here
# `dnv sp_conf {cluster_id} {sp_name}` — and $4 is an exact name match rather
# than a substring one (spD1 must never match spD10).
restart_sp_conf_cnt() { # <key dump> <sp name>
	printf '%s\n' "$1" |
		awk -v want="$2" '$2 == "sp_conf" && $4 == want' |
		wc -l | tr -d ' \n'
}

# restart_key_field prints one field of every key of one kind in a dump,
# sorted — the raw material of the "no third state" audit.
#
# It exists because a half-written SP cannot be chased by NAME: only SpConf
# carries the name in its key, while SpName, SpRev, Cntlr and Slice
# are addressed by the minted sp_id, and an SP with no SpConf has no id the
# script can look up. Comparing ID SETS closes that hole from the other side —
# an id nothing owns is an orphan by construction.
restart_key_field() { # <key dump> <kind> <1-based field index>
	printf '%s\n' "$1" |
		awk -v kind="$2" -v idx="$3" '$2 == kind { print $idx }' | sort
}

# restart_bucket_sum is Σ shard_bucket of one cluster-scoped global.
# architecture.md, Globals: id allocation + shard buckets, keeps that sum
# equal to the number of live objects of the role — it is the very quantity
# DeleteCluster uses as its emptiness test instead of a range read
# (gateway.md, Clusters) — so it is an independent count of the SPs that
# exist, taken from a key no SP-scoped STM path touches except through the
# mint/decrement.
restart_bucket_sum() { # <dn_global|cn_global|sp_global>
	jq_of "$(raw_key "$DNV_PREFIX $1 $(printf '%016x' "$CID")")" \
		'[.shard_bucket[]] | add'
}

# restart_sp_dn_use prints "<dn addr_port> <extents>" once per stored Side of
# one SP. A side occupies its GROUP's ext_cnt on the DN it names — that is the
# quantity gateway.md, Storage pools and GrowSlice, debits per leg — so the
# group has to be carried into the side iteration.
restart_sp_dn_use() { # <sp name>
	jq_of "$(sp_json "$1")" '
		.slices[]
		| (.meta_grp_list[]?, .data_grp_list[]?)
		| . as $grp
		| $grp.leg_list[]?
		| .side_list[]?
		| "\(.addr_port) \($grp.ext_cnt)"'
}

# restart_sp_cn_use prints "<cn addr_port> <extents>" once per stored Cntlr of
# one SP. The CN candidate unit of gateway.md, Storage pools and GrowSlice,
# reserves `candExt = Σ ext_cnt` over ALL groups on every CN it picks, so
# the reservation is the same number for every cntlr of the SP; it is derived
# from the slice records here rather than restated as a literal 3.
restart_sp_cn_use() { # <sp name>
	jq_of "$(sp_json "$1")" '
		([ .slices[]
		   | (.meta_grp_list[]?, .data_grp_list[]?)
		   | (.ext_cnt | tostring | tonumber) ] | add) as $cost
		| .cntlrs[]
		| "\(.addr_port) \($cost)"'
}

# restart_assert_accounting recomputes the whole cluster's node bookkeeping
# from the named SPs' own Slice and Cntlr records, then asserts that every
# DnConf, CnConf and capacity index key matches it exactly.
#
# This is a cross-check, not a restatement of what was just read: the extents
# a side occupies live in the Slice VALUE, while free_ext_cnt, side_ptr_list
# and the dn_capacity/cn_capacity index KEYS are separate keys that the same
# STM (gateway.md, Storage pools and GrowSlice) maintains beside it. A
# partially applied write set shows up here as a node debited for an SP that
# does not exist, or an SP whose DN was never debited — which is exactly the
# "no third state" claim of stage 3, seen from the accounting side.
#
# Called with NO arguments it asserts the pristine state: every DN back to
# DN_EXTENTS free with an empty side_ptr_list, every CN back to CN_EXTENTS.
restart_assert_accounting() { # <sp name…>
	local sp_cnt=$#
	local -A dn_ext dn_sides cn_ext cn_cntlrs
	local sp addr ext i out dump free freehex
	local total_dn=0 total_cn=0

	for sp in "$@"; do
		local sp_dn=0 sp_cn=0
		while read -r addr ext; do
			[ -n "$addr" ] || continue
			dn_ext[$addr]=$((${dn_ext[$addr]:-0} + ext))
			dn_sides[$addr]=$((${dn_sides[$addr]:-0} + 1))
			sp_dn=$((sp_dn + ext))
		done < <(restart_sp_dn_use "$sp")
		# The per-SP totals are the guard that makes a TRUNCATED read fail
		# loudly: a process substitution that produced nothing would
		# otherwise quietly under-charge the cluster and turn a real
		# accounting bug into a passing stage.
		assert_eq "$sp_dn" "$SP_EXT_COST" \
			"$sp: DN extents charged by its own slice records"
		while read -r addr ext; do
			[ -n "$addr" ] || continue
			cn_ext[$addr]=$((${cn_ext[$addr]:-0} + ext))
			cn_cntlrs[$addr]=$((${cn_cntlrs[$addr]:-0} + 1))
			sp_cn=$((sp_cn + 1))
		done < <(restart_sp_cn_use "$sp")
		assert_eq "$sp_cn" "$SP_CNTLR_CNT" \
			"$sp: cntlrs charged by its own cntlr records"
	done

	dump=$(wctl list-keys --prefix "$DNV_PREFIX")

	for i in "${!DN_DIRS[@]}"; do
		addr=$(dn_addr "$i")
		out=$(dn_json "$addr")
		free=$((DN_EXTENTS - ${dn_ext[$addr]:-0}))
		freehex=$(printf '%016x' "$free")
		assert_field "$out" '.total_ext_cnt' "$DN_EXTENTS" \
			"dn$i: total_ext_cnt"
		assert_field "$out" '.free_ext_cnt' "$free" "dn$i: free_ext_cnt"
		assert_eq "$(jq_of "$out" '.side_ptr_list | length')" \
			"${dn_sides[$addr]:-0}" "dn$i: side_ptr_list length"
		# The allocator index key SPELLS the free count (zero-padded so lexical
		# key order is numeric order: architecture.md, Capacity index keys), so
		# a stale index is visible as a dn_capacity key whose {free_ext_cnt}
		# field disagrees with the DnConf, and a dropped one as no key at all.
		assert_eq "$(printf '%s\n' "$dump" |
			awk -v a="$addr" -v f="$freehex" \
				'$2 == "dn_capacity" && $5 == f && $6 == a' |
			wc -l | tr -d ' \n')" "1" \
			"dn$i: exactly one dn_capacity key at free $free"
		total_dn=$((total_dn + free))
	done

	for i in "${!CN_DIRS[@]}"; do
		addr=$(cn_addr "$i")
		out=$(cn_json "$addr")
		free=$((CN_EXTENTS - ${cn_ext[$addr]:-0}))
		freehex=$(printf '%016x' "$free")
		assert_field "$out" '.total_ext_cnt' "$CN_EXTENTS" \
			"cn$i: total_ext_cnt"
		assert_field "$out" '.free_ext_cnt' "$free" "cn$i: free_ext_cnt"
		assert_eq "$(jq_of "$out" '.cntlr_ptr_list | length')" \
			"${cn_cntlrs[$addr]:-0}" "cn$i: cntlr_ptr_list length"
		assert_eq "$(printf '%s\n' "$dump" |
			awk -v a="$addr" -v f="$freehex" \
				'$2 == "cn_capacity" && $4 == f && $5 == a' |
			wc -l | tr -d ' \n')" "1" \
			"cn$i: exactly one cn_capacity key at free $free"
		total_cn=$((total_cn + free))
	done

	assert_eq "$(printf '%s\n' "$dump" | awk '$2 == "dn_capacity"' |
		wc -l | tr -d ' \n')" "${#DN_DIRS[@]}" "dn_capacity key count"
	assert_eq "$(printf '%s\n' "$dump" | awk '$2 == "cn_capacity"' |
		wc -l | tr -d ' \n')" "${#CN_DIRS[@]}" "cn_capacity key count"

	# And the closed form, straight from the test-time constants: the standard
	# SP costs SP_EXT_COST DN extents (its footprint once per leg) and
	# reserves SP_FOOTPRINT on each of cntlr_cnt CNs. Recomputing
	# the totals from the CONSTANTS as well as from the records is what makes
	# "the survivor set explains the accounting exactly" (stage 3) a
	# closed statement instead of a tautology over the same read.
	assert_eq "$total_dn" \
		"$((${#DN_DIRS[@]} * DN_EXTENTS - sp_cnt * SP_EXT_COST))" \
		"Σ DN free_ext_cnt with $sp_cnt storage pools alive"
	assert_eq "$total_cn" \
		"$((${#CN_DIRS[@]} * CN_EXTENTS -
			sp_cnt * SP_CNTLR_CNT * SP_FOOTPRINT))" \
		"Σ CN free_ext_cnt with $sp_cnt storage pools alive"
}

# restart_killer_script prints the server half of step 2's SIGKILL, for
# `bash` on the server. It polls gw1's log, sleeping 10 ms between reads, for
# a create-sp request carrying this stage's trace id and SIGKILLs gw1 by its
# recorded pid the moment one is there; after WAIT_SHORT x 100 polls (at least
# WAIT_SHORT seconds) it gives up without killing anything. Such a record can
# only exist once the race's barrier has released the jobs, so the kill can
# never land before the barrier. The match is two fixed strings on one line —
# the log is one JSON object per line, the trace id its last field — because
# the server has no jq; the driver re-reads the same log with jq afterwards
# (restart_assert_in_window).
restart_killer_script() {
	cat <<EOF
log=$(gpath gw1)
n=0
until [ "\$(grep -F '"trace_id":"$TRACE"' "\$log" 2>/dev/null |
	grep -c -F '"method":"/Gateway/CreateStoragePool"')" -gt 0 ]; do
	n=\$((n + 1))
	if [ "\$n" -gt $((WAIT_SHORT * 100)) ]; then
		echo "no create-sp request of $TRACE reached gw1"
		exit 1
	fi
	sleep 0.01
done
kill -KILL "\$(cat $WORK/gw1/pid)" && echo killed
EOF
}

# restart_assert_in_window is step 2's proof that the SIGKILL landed INSIDE
# the race: gw1's log must hold more create-sp requests of this stage than
# replies. The gateway logs a request when its handler starts and the reply
# when it returns, and a SIGKILLed process logs nothing more, so a request
# with no reply is a create-sp gw1 died holding. Equal counts mean gw1 had
# answered everything before the signal: step 3's audit would then pass with
# nothing crashed at all.
restart_assert_in_window() {
	local filter reqs reps
	filter='select(.msg == $m and .trace_id == $t
		and (.method // "" | endswith("/CreateStoragePool")))'
	reqs=$(count_recs "$(gpath gw1)" "$filter" \
		--arg m "grpc server request" --arg t "$TRACE") ||
		die "reading gw1's log for the in-window proof failed"
	reps=$(count_recs "$(gpath gw1)" "$filter" \
		--arg m "grpc server reply" --arg t "$TRACE") ||
		die "reading gw1's log for the in-window proof failed"
	[ "$reqs" -gt 0 ] ||
		die "gw1's log holds no create-sp request of $TRACE at all"
	[ "$reqs" -gt "$reps" ] ||
		die "the SIGKILL landed outside the race: gw1 had answered all" \
			"$reqs create-sp requests of $TRACE before it died"
	log "  in the window: gw1 died holding $((reqs - reps)) of the $reqs" \
		"create-sp requests it had received"
}

case_restart() {
	CASE=restart

	# The identity plan fixes case D's pool names as spD0..spD9, which is
	# PAR_CLIENTS wide — the same parallel width case A uses.
	local names=() i
	for ((i = 0; i < PAR_CLIENTS; i++)); do names+=("spD$i"); done
	local survivors=() missing=()
	local name sp idx out result=""

	# -----------------------------------------------------------------------
	stage 1 "create the cluster and the seven nodes, sequentially"
	# -----------------------------------------------------------------------
	# The sequential path is allowed here: the crash is the subject of the
	# case, the node creation is only its fixture.
	new_cluster
	make_nodes

	# ② ground truth. The globals are the interesting part: `next_id` counts
	# what has been MINTED and Σ shard_bucket what is ALIVE, and step 3 leans
	# on the sp_global pair being trustworthy after a crash, so both are
	# established here while nothing has crashed yet. The ClusterConf is read
	# in the main shell before it is asserted on, so a read that did not
	# answer stops the run; nested inside assert_ne's own `$(…)` it would
	# hand assert_ne an empty string, which is "not 0".
	local cluster_conf dn_global cn_global sp_global
	cluster_conf=$(raw_key "$(cluster_key)")
	assert_ne "$(jq_of "$cluster_conf" '.creation_epoch')" "0" \
		"cluster_conf creation_epoch"
	dn_global=$(raw_key "$DNV_PREFIX dn_global $(printf '%016x' "$CID")")
	cn_global=$(raw_key "$DNV_PREFIX cn_global $(printf '%016x' "$CID")")
	sp_global=$(raw_key "$DNV_PREFIX sp_global $(printf '%016x' "$CID")")
	assert_field "$dn_global" '.next_id' "$((${#DN_DIRS[@]} + 1))" \
		"DnGlobal next_id after ${#DN_DIRS[@]} DNs"
	assert_field "$cn_global" '.next_id' "$((${#CN_DIRS[@]} + 1))" \
		"CnGlobal next_id after ${#CN_DIRS[@]} CNs"
	assert_field "$sp_global" '.next_id' "1" "SpGlobal next_id, nothing minted"
	assert_eq "$(restart_bucket_sum dn_global)" "${#DN_DIRS[@]}" \
		"Σ DnGlobal shard_bucket"
	assert_eq "$(restart_bucket_sum cn_global)" "${#CN_DIRS[@]}" \
		"Σ CnGlobal shard_bucket"
	assert_eq "$(restart_bucket_sum sp_global)" "0" "Σ SpGlobal shard_bucket"
	assert_eq "$(key_count dn_conf)" "${#DN_DIRS[@]}" "dn_conf key count"
	assert_eq "$(key_count cn_conf)" "${#CN_DIRS[@]}" "cn_conf key count"
	assert_eq "$(key_count dn_rev)" "${#DN_DIRS[@]}" "dn_rev key count"
	assert_eq "$(key_count cn_rev)" "${#CN_DIRS[@]}" "cn_rev key count"
	# No SP yet, so this is the pristine baseline every later step is measured
	# against: DN_EXTENTS free on each DN, CN_EXTENTS on each CN, one capacity
	# key each, the DNs' written by their format marks.
	restart_assert_accounting

	# ③ gateway read-back.
	assert_eq "$(jq_of "$(gw list-dns)" '.addr_port | length')" \
		"${#DN_DIRS[@]}" "list-dns read-back"
	assert_eq "$(jq_of "$(gw list-cns)" '.addr_port | length')" \
		"${#CN_DIRS[@]}" "list-cns read-back"

	# -----------------------------------------------------------------------
	stage 2 "race ${#names[@]} create-sp over gw0-2 and SIGKILL gw1 mid-flight"
	# -----------------------------------------------------------------------
	# ① the calls. `race` reads one JSON object per line on stdin and turns
	# each params object into the very argv the create-sp flag set parses, so
	# this is the test-time SP shape spelled as JSON.
	local shape jobs=()
	shape=$(printf '"cntlr-cnt":%d,"slice-cnt":%d,"init-ext-cnt":%d' \
		"$SP_CNTLR_CNT" "$SP_SLICE_CNT" "$SP_INIT_EXT")
	for i in "${!names[@]}"; do
		jobs+=("{\"op\":\"create-sp\",\"params\":{\"sp\":\"${names[$i]}\",$shape}}")
	done

	# The kill has to land INSIDE the race: after the barrier has released
	# the jobs, and while gw1 still holds one of its create-sp. That window
	# closes as soon as gw1 has answered its last create-sp. The ten do
	# commit one after another (each rewrites the cluster's SpGlobal and
	# charges all four DNs), which stretches it, yet gw1 answers all of its
	# creates in less time than a whole ssh connection takes to open, and a
	# kill sent from the driver would have to open one. So the kill is ARMED
	# ON THE SERVER:
	# restart_killer_script is shipped into gw1's dir and started in the
	# race's own ssh session, just before gatewayctl, and it SIGKILLs gw1 by
	# recorded pid the moment gw1's log holds a create-sp request of this
	# stage. The job lines travel down ssh's stdin to gatewayctl; the killer
	# reads /dev/null and writes a file, so it holds no part of the ssh
	# session. --timeout 30 is case A's, for case A's reason: ten allocating
	# RPCs contend on the same keys, so a job's wall time is a retry queue,
	# not one round trip.
	restart_killer_script | sshw "cat > $WORK/gw1/killer.sh"
	# The race's own exit status is deliberately ignored: it exits non-zero
	# only on a HARNESS failure, and a job that came back UNAVAILABLE because
	# we shot its gateway is the measurement, not an error.
	result=$(printf '%s\n' "${jobs[@]}" |
		sshw "bash $WORK/gw1/killer.sh > $WORK/gw1/killer.out 2>&1" \
			"< /dev/null &" \
			"$WORK/bin/gatewayctl --cluster $CLUSTER --trace-id $TRACE" \
			"--timeout 30 race --targets" \
			"$(gw_addr 0),$(gw_addr 1),$(gw_addr 2)") || true

	[ -n "$result" ] || die "the race produced no output at all"
	assert_eq "$(jq_of "$result" 'length')" "${#names[@]}" \
		"race results, one per job"
	local killed
	killed=$(sshw "cat $WORK/gw1/killer.out") ||
		die "reading $WORK/gw1/killer.out failed"
	[ "$killed" = killed ] ||
		die "the SIGKILL armed on the server never fired: '$killed'"
	wait_gone gw1 "$WAIT_SHORT"
	# wait_gone has waited for the recorded pid to be gone; this is the
	# other half of "the instance is gone" — it is not serving either.
	if gw_ready 1; then
		die "gw1 still answers a ping after kill -9"
	fi
	restart_assert_in_window
	# ② and ③ for this stage are step 3 below: the case splits the load from its
	# audit, and the audit is the part that has to run against a settled
	# store, after the last in-flight STM has either committed or died.

	# -----------------------------------------------------------------------
	stage 3 "partition the results and prove every SP is complete or absent"
	# -----------------------------------------------------------------------
	local dump code gw1_jobs=0
	dump=$(wctl list-keys --prefix "$DNV_PREFIX")

	for idx in "${!names[@]}"; do
		name=${names[$idx]}
		# race's output array is ordered by INPUT index, and the jobs
		# were emitted in name order, so idx addresses both.
		code=$(jq_of "$result" "[.[] | select(.idx == $idx)][0].code")
		if [ "$((idx % 3))" -eq 1 ]; then
			gw1_jobs=$((gw1_jobs + 1))
			# --targets round-robins a job with no explicit gateway as
			# targets[idx % len(targets)], so idx ≡ 1 (mod 3) is exactly the
			# set of jobs that were pointed at the instance we SIGKILLed.
			# Either the STM committed before the signal landed (OK) or the
			# transport died under the client (UNAVAILABLE, or ABORTED when
			# the gateway had already mapped the failure itself).
			case "$code" in
			OK | UNAVAILABLE | ABORTED) ;;
			*)
				die "job $idx ($name) on gw1: code $code, want one of" \
					"OK/UNAVAILABLE/ABORTED:" \
					"$(jq_of "$result" \
						"[.[] | select(.idx == $idx)][0].message")"
				;;
			esac
		else
			# A surviving instance has no excuse: killing a PEER must not
			# disturb it (GW1 — they share nothing but etcd).
			assert_eq "$code" "OK" \
				"job $idx ($name) on gw$((idx % 3)), an untouched instance"
		fi

		if [ "$(restart_sp_conf_cnt "$dump" "$name")" = "1" ]; then
			# COMPLETE is not "an sp_conf exists": verify_sp is case S stage
			# 6's full write-set check (gateway.md, Storage pools and GrowSlice)
			# — SpConf lists, SpName, SpRev,
			# both cntlrs with exactly one primary and distinct slots, the
			# slice with its meta and data groups on four distinct DNs, and
			# `missing` empty, which is workerctl reporting that no key the
			# SpConf LISTS is absent.
			verify_sp "$name"
			survivors+=("$name")
		else
			assert_eq "$(restart_sp_conf_cnt "$dump" "$name")" "0" \
				"$name: sp_conf keys (want the complete set or none)"
			# The converse direction: an OK reply is a committed transaction,
			# so an OK job whose write set is gone would be a lost commit.
			assert_ne "$code" "OK" \
				"$name: create-sp replied OK but left no sp_conf key"
			missing+=("$name")
		fi
	done

	# A summary tripwire on what the per-job asserts above already imply:
	# every non-gw1 job was OK and every missing SP's job was not, so an SP
	# can only be missing if it was one of gw1's. It also pins the survivor
	# list as non-empty, which is what makes the unguarded array expansions
	# below safe.
	assert_ge "$gw1_jobs" "${#missing[@]}" \
		"missing SPs must all come from the killed instance's jobs"
	assert_ge "${#survivors[@]}" "$((${#names[@]} - gw1_jobs))" \
		"surviving SPs (only gw1's jobs may fail)"

	# The orphan audit. A name with no sp_conf key has no id to chase, so the
	# check runs over ID SETS instead: every sp_id_to_name, sp_rev, cntlr and
	# slice key in the store must belong to a SURVIVING SP. A write set
	# applied halfway would show as an id no SpConf owns; one truncated the
	# other way as a survivor missing from a set. Field indexes are the key
	# layouts (architecture.md, Key table): sp_id_to_name {cid} {sp_id},
	# sp_rev {shard} {cid} {sp_id}, cntlr/slice {cid} {sp_id} {sub id}.
	local surv_ids
	surv_ids=$(for sp in "${survivors[@]}"; do
		printf '%016x\n' "$(sp_id_of "$sp")"
	done | sort)
	assert_eq "$(restart_key_field "$dump" sp_id_to_name 4)" "$surv_ids" \
		"sp_id_to_name keys must belong exactly to the surviving SPs"
	assert_eq "$(restart_key_field "$dump" sp_rev 5)" "$surv_ids" \
		"sp_rev keys must belong exactly to the surviving SPs"
	assert_eq "$(restart_key_field "$dump" cntlr 4 | uniq)" "$surv_ids" \
		"cntlr keys must belong exactly to the surviving SPs"
	assert_eq "$(restart_key_field "$dump" slice 4)" "$surv_ids" \
		"slice keys must belong exactly to the surviving SPs"
	assert_eq "$(key_count sp_conf)" "${#survivors[@]}" "sp_conf key count"
	assert_eq "$(key_count cntlr)" \
		"$((${#survivors[@]} * SP_CNTLR_CNT))" "cntlr key count"
	assert_eq "$(key_count slice)" \
		"$((${#survivors[@]} * SP_SLICE_CNT))" "slice key count"
	assert_eq "$(restart_bucket_sum sp_global)" "${#survivors[@]}" \
		"Σ SpGlobal shard_bucket must count exactly the survivors"

	# The accounting, recomputed from the survivor set alone.
	restart_assert_accounting "${survivors[@]}"

	# ③ gateway read-back, through a gateway that never died.
	assert_eq "$(jq_of "$(gw list-sps)" '.sp_name[]' | sort)" \
		"$(printf '%s\n' "${survivors[@]}" | sort)" \
		"list-sps read-back must name exactly the surviving SPs"
	log "  ${#survivors[@]} SPs survived the kill, ${#missing[@]} to re-drive"
	if [ "${#missing[@]}" -eq 0 ]; then
		# Not a failure: the either-or audit above is the assertion and it
		# ran in full, and stage 2 has already proved gw1 died holding a
		# create-sp. No SP missing means every create-sp routed to gw1 had
		# reached it and committed, before the signal or from a transaction
		# already in etcd when gw1 died: lost replies, not lost writes. That
		# is worth saying out loud, because the split is timing-dependent.
		log "  NOTE: every create-sp gw1 died holding committed all the same"
	fi

	# -----------------------------------------------------------------------
	stage 4 "re-drive the lost SPs against gw0, sequentially"
	# -----------------------------------------------------------------------
	# ① Only the SPs whose write set is genuinely absent are re-driven. A job
	# can report a transport failure and still commit, before the signal or
	# from a transaction already in etcd when gw1 died. That is a LOST REPLY,
	# not a lost write, and re-driving it would (correctly) come back
	# ALREADY_EXISTS — so the missing list, not the failed list, is what a
	# client would retry, and step 3 has already proved the two coincide
	# except for that one case.
	if [ "${#missing[@]}" -gt 0 ]; then
		for name in "${missing[@]}"; do
			# make_sp drives gw0 (the harness default GATEWAY) and refreshes
			# the cached token in the PARENT shell, as SP_REV's comment asks.
			make_sp "$name"
		done
	fi

	# ② every one of the ten is now a complete write set
	# (gateway.md, Storage pools and GrowSlice).
	for name in "${names[@]}"; do verify_sp "$name"; done
	assert_eq "$(key_count sp_conf)" "${#names[@]}" "sp_conf key count"
	assert_eq "$(key_count sp_id_to_name)" "${#names[@]}" \
		"sp_id_to_name key count"
	assert_eq "$(key_count sp_rev)" "${#names[@]}" "sp_rev key count"
	assert_eq "$(restart_bucket_sum sp_global)" "${#names[@]}" \
		"Σ SpGlobal shard_bucket"
	restart_assert_accounting "${names[@]}"

	# ③ read-back.
	assert_eq "$(jq_of "$(gw list-sps)" '.sp_name[]' | sort)" \
		"$(printf '%s\n' "${names[@]}" | sort)" "list-sps read-back"

	# -----------------------------------------------------------------------
	stage 5 "restart gw1 unchanged, drive it, and prove nothing describes it"
	# -----------------------------------------------------------------------
	# start_gw is the same launch line setup() and case_reset() use — there is
	# no recovery flag, no fencing step and no cleanup between the kill and
	# this call, which is the operational half of GW1.
	start_gw 1
	wait_until "$WAIT_SHORT" "gw1 to answer a ping after the restart" \
		gw_ready 1

	# ① one full create/delete round trip THROUGH the restarted instance. The
	# token is minted by a read on gw0 and spent on gw1 on purpose: the SpRev
	# token is state in ETCD, not in the instance that issued it
	# (architecture.md, Revision keys and the sync fan-out), so a rejoining
	# gateway must honour a peer's token immediately.
	local gw1_addr
	gw1_addr=$(gw_addr 1)
	refresh_rev "${names[0]}"
	out=$(gw_at "$gw1_addr" create-td --sp "${names[0]}" --rev "$SP_REV" \
		--name t0 --size "$TD_SIZE")
	refresh_rev "${names[0]}"
	assert_ne "$(jq_of "$out" '.td_id')" "0" "create-td through gw1: td_id"
	# ② ground truth, ③ read-back through gw1 itself.
	assert_eq "$(jq_of "$(sp_json "${names[0]}")" '.tds | keys | join(",")')" \
		"t0" "${names[0]}: stored thin devices"
	assert_eq "$(jq_of "$(gw_at "$gw1_addr" list-tds --sp "${names[0]}")" \
		'.name_to_td | keys | join(",")')" "t0" \
		"list-tds read-back through gw1"
	gw_at "$gw1_addr" delete-td --sp "${names[0]}" --rev "$SP_REV" --name t0 \
		>/dev/null
	refresh_rev "${names[0]}"
	assert_eq "$(key_count thin_device)" "0" \
		"thin_device keys after the round trip"
	assert_eq "$(jq_of "$(sp_json "${names[0]}")" \
		'.sp_conf.td_name_list | length')" "0" \
		"${names[0]}: td_name_list after the round trip"

	# The statelessness assertion (GW1). Every key's SECOND field is its
	# kind (architecture.md, Key table), so the set of kinds present IS the
	# set of things the
	# store describes. All three instances are serving and one of them has
	# just (re)started, so a gateway that registered itself, took a lease or
	# claimed a shard would be visible right now — and `worker`, the one
	# registration kind the schema does define, is named explicitly below so
	# the negative reads as the negative it is.
	local observed allowed unexpected
	dump=$(wctl list-keys --prefix "$DNV_PREFIX")
	observed=$(printf '%s\n' "$dump" | awk '{ print $2 }' | sort -u)
	allowed=$(printf '%s\n' cluster_conf dn_global cn_global sp_global \
		dn_rev cn_rev sp_rev dn_conf cn_conf dn_capacity cn_capacity \
		sp_conf sp_id_to_name cntlr slice thin_device subsystem cdc \
		clone clone_bitmap transfer migration | sort)
	unexpected=$(printf '%s\n' "$observed" |
		grep -Fxv -f <(printf '%s\n' "$allowed") || true)
	[ -z "$unexpected" ] || die "key kinds the DATA does not own:" \
		"$(printf '%s' "$unexpected" | tr '\n' ' ')"
	assert_eq "$(printf '%s\n' "$observed" | grep -cx worker || true)" "0" \
		"worker-style registration keys (kind \"worker\")"
	log "  key kinds in the store: $(printf '%s' "$observed" | tr '\n' ' ')"

	# -----------------------------------------------------------------------
	stage 6 "delete the ten SPs round-robin over gw0-2 and check the reversal"
	# -----------------------------------------------------------------------
	local want_id
	for idx in "${!names[@]}"; do
		name=${names[$idx]}
		want_id=$(sp_id_of "$name")
		# ① a fresh token per SP, read in the parent shell, then spent on a
		# different instance than the one that read it — the same peer-token
		# point as step 5, now across all three.
		refresh_rev "$name"
		out=$(gw_at "$(gw_addr "$((idx % 3))")" delete-sp --sp "$name" \
			--rev "$SP_REV")
		# sp_id is a uint64, so protojson renders it as a STRING.
		assert_field "$out" '.sp_id' "$want_id" "$name: delete-sp reply sp_id"
		# No refresh_rev here: the latch bumps SpRev and the drain below
		# removes the key along with the rest of the SP, so there is no token
		# left worth caching.
		# The drain is the sp coordinator's and this suite runs no worker;
		# `wctl drain-sp` stands in for it exactly as `wctl set-provisioned`
		# stands in for the RW18 flip.
		wctl drain-sp --sp "$name" >/dev/null
	done

	# ② the latch plus its drain reverse everything the create did, so every
	# kind the SPs owned must be gone, not merely thinned out.
	assert_eq "$(key_count sp_conf)" "0" "sp_conf keys after the teardown"
	assert_eq "$(key_count sp_id_to_name)" "0" "sp_id_to_name keys"
	assert_eq "$(key_count sp_rev)" "0" "sp_rev keys"
	assert_eq "$(key_count cntlr)" "0" "cntlr keys"
	assert_eq "$(key_count slice)" "0" "slice keys"
	assert_eq "$(restart_bucket_sum sp_global)" "0" \
		"Σ SpGlobal shard_bucket after the teardown"
	# SpGlobal.next_id never rewinds — ids are minted, not recycled — so the
	# ten SPs must still be accounted for in the mint counter even though none
	# of them exists any more.
	assert_field "$(raw_key "$DNV_PREFIX sp_global $(printf '%016x' "$CID")")" \
		'.next_id' "$((${#names[@]} + 1))" "SpGlobal next_id after ten mints"
	# No arguments: every DN back to DN_EXTENTS free with an empty
	# side_ptr_list, every CN back to CN_EXTENTS, every capacity key
	# rewritten to match.
	restart_assert_accounting

	# ③ read-back.
	assert_eq "$(jq_of "$(gw list-sps)" '.sp_name | length')" "0" \
		"list-sps read-back after the teardown"
}

# ---------------------------------------------------------------------------
# Entry point
# ---------------------------------------------------------------------------

usage() {
	cat >&2 <<EOF
usage: bash integtest/gateway_test.sh [--only <case>] [--bind-addr <ip>]
           [--cleanup-only] user@host

  --only <case>      run one of: ${CASES[*]}
  --bind-addr <ip>   the address every process listens on and every node is
                     registered at (default: 127.0.0.1)
  --cleanup-only     run the cleanup on the server and exit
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
		--bind-addr)
			[ $# -ge 2 ] || usage
			BIND_ADDR=$2
			shift 2
			;;
		--bind-addr=*)
			BIND_ADDR=${1#*=}
			shift
			;;
		--cleanup-only)
			CLEANUP_ONLY=1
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
	[ "${#positional[@]}" -eq 1 ] || usage
	TARGET=${positional[0]}
	[ -n "${TARGET##*@}" ] || usage
	IP=${BIND_ADDR:-127.0.0.1}
	GATEWAY=$(gw_addr 0)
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
		case_reset "$name"
		"case_$name"
		panic_scan
	done
}

main "$@"
