#!/usr/bin/env bash
#
# cdc_test.sh — the `dnv-cdc` integration test of cdc.md, Integration test
# plan, run on the lane in the lane mode of the system suites
# (integtest/lanesuite.sh; dataplane.md, The lane harness): a real
# single-node etcd, a real four-instance dnv-cdc fleet, a test-build dnv_tgt
# as the stand-in target and two host identities of the lane's kernel
# NVMe/TCP host, every one of them processes on the lane, driven from this
# machine over ssh, with integtest/cdcctl (the gateway's and the worker's
# write path for CdcEntry keys) run there too.
#
#   bash integtest/cdc_test.sh --lane [--only <case>] [--outage-secs N] \
#       [--cleanup-only] <lane> <lane> <lane> <lane>
#
# The four destinations are the suite's roles, in this order: the control
# plane (etcd, the fleet, cdcctl), the target, and the hosts h1 and h2. Every
# role runs on the lane, so each names the lane, the one ssh destination (a
# host of the ssh configuration, or user@host); the suite refuses a run
# without --lane, and one whose destinations differ. Each role has a loopback
# address of its own (lanesuite.sh), which its processes bind and its records
# name:
#
#   cp0    127.0.0.10  etcd and cdc0..cdc3, as the ssh user; cdcctl
#   cn0    127.0.0.11  the stand-in target: one test-build dnv_tgt with the
#                      controller node's start-up config, seven test
#                      subsystems, each one bdev_null namespace, on four
#                      listeners
#   host0  127.0.0.31  h1: the lane's kernel host under the host NQN
#                      <suite prefix>host0 (lanesuite.sh's ls_host_nqn),
#                      every connection made from this address
#   host1  127.0.0.32  h2: the same kernel under the host NQN
#                      <suite prefix>host1, from this address
#
# Cases (Integration test plan, Cases), in order, each in its own cluster ids
# and each after a fleet restart and a `cdcctl wipe`: smoke, matrix, lowlevel,
# flood, manyhosts, stas, ha, outage. The ending then takes the hosts down,
# empties the target, stops every program and checks that nothing of the
# suite is left: no kernel controller of its host NQNs, no object in the
# target's dnv_tgt, no process, no crash line in any log. Whatever the
# outcome, the exit handler leaves the lane as the suite found it: a failing
# run prints its diagnostics first, while everything still runs; then the
# hosts go down, the rest of the suite is stopped (lanesuite.sh), and every
# log of the run is fetched into integtest/bin/lane/ (the LANE_LOGS=<folder>
# line names it).
#
# Two host identities on one kernel. The kernel tells h1's controllers from
# h2's by host NQN alone, so every host state the suite judges is read from
# sysfs, per identity: a controller of the identity's host NQN to a subsystem,
# its state and its address. A subsystem both identities connect is one
# subsystem and one namespace head of the kernel, so its device node cannot
# tell them apart, and the suite never asks it to: the node serves only the
# data path's IO. Every nvme-cli command names its identity (-q, -I) and its
# source address (-w). Each identity's nvme-stas is a stafd and a stacd of its
# own, on a private bus, each in a mount namespace whose /etc/stas holds the
# identity (both daemons read the host NQN and host id from the fixed path
# /etc/stas/sys.conf), and each a process of the identity's role; the lane's
# own nvme-stas units are left as they run.
#
# Log reading: every cdc log is one JSON object per line, and a log being
# appended to while we read it can end in a torn line, so every read goes
# through `jq -R 'fromjson? // empty'` (recs below) — a partial last line is
# dropped, never fails an assertion; so are the lines the role's launcher
# adds to a program's log when it starts and when it ends.
#
# Three facts of the host stack (nvme-cli 2.x, nvme-stas 2.4.1) that shape
# several assertions below:
#
#  1. The discovery AEN reaches a host as the udev property
#     NVME_AEN=0x70f002 (the AER completion's dword 0 verbatim), NOT as
#     `NVME_EVENT=discovery` — no kernel emits that. It is also exactly what
#     /usr/lib/udev/rules.d/70-nvmf-autoconnect.rules matches on.
#  2. That autoconnect rule fires nvmf-connect@.service, so setup MASKS that
#     unit and the cleanup unmasks it (nvme-stas 2.x has no knob of its own).
#     It is masked for EVERY case: it would otherwise connect behind case L's
#     back the instant an AEN landed, which is what case L measures.
#  3. nvme-stas sends the TP-8010 DIM command (opcode 21h) WITH in-capsule
#     data to every discovery controller. Terminating the connection over that
#     puts stas in a permanent connect/reset loop; refusing the command with
#     invalid opcode is what it expects (cdc.md NP2). Case T guards this.
#
# Single quotes hold what another program reads, never this shell: the jq
# programs, and the scripts the lane's shells run.
# shellcheck disable=SC2016
# shellcheck source-path=SCRIPTDIR
set -euo pipefail

# ---------------------------------------------------------------------------
# Constants (Integration test plan, Topology, Cases and What a pass means)
# ---------------------------------------------------------------------------

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
BIN_DIR="$REPO_ROOT/integtest/bin"
# workerctl is the worker suite's etcd driver and is never shipped anywhere by
# THIS suite. It is built here for one subcommand, `constants`, which prints
# the common package's constants as JSON on the driver (see read_constants).
WORKERCTL_BIN="$BIN_DIR/workerctl"

# The pinned etcd release, its place in integtest/bin/cache (ETCD_DIST under
# ETCD_CACHE_DIR) and its download-and-verify path come from one file, which
# every suite that starts an etcd shares with `make fetch-etcd`:
# fetch_etcd (integtest/fetch_etcd.sh).
# shellcheck source=fetch_etcd.sh
. "$REPO_ROOT/integtest/fetch_etcd.sh"
# common.EtcdMaxTxnOps — a DEPLOYMENT requirement of every etcd serving dnv,
# not a knob of this suite. The value is NOT typed here: read_constants() fills
# it at preflight from `workerctl constants`, which prints the Go constants as
# JSON.
#
# Several transactions in dnv are above etcd's default cap of 128 with a size
# that named constants bound. The one that SIZES the requirement is
# CreateStoragePool at its widest shape (architecture.md, Storage pools); the
# sp drain's D2 batch (dnv-worker.md SPD10) and a created-flip transaction of
# MaxFlipCreatedPerTxn tds (dnv-worker.md RW19) are two more, and their
# compare counts are asserted from the named constants in
# gateway/txnbudget_test.go, not restated here. The cdc suite creates no
# storage pool, so none of these three runs and the flag changes nothing it
# observes; it is passed anyway so that every etcd this tree starts — in the
# shell suites that start one and in the Go test launchers of etcdutil,
# model, worker, gateway, cdc and integtest/plant — gets the flag from the
# same constant.
ETCD_MAX_TXN_OPS=
# common.EtcdMaxRequestBytes — the --max-request-bytes every etcd serving dnv
# MUST run with (dnv-worker.md, Constants this document owns), read by
# read_constants() like ETCD_MAX_TXN_OPS. The request that SIZES it, the
# write of the flag that a group's mirror was created over every slice of a
# pool at the widest shape, as wide as the provisioned flip over every slice,
# never happens here, so this flag too changes nothing the suite observes and
# is passed for the same reason.
ETCD_MAX_REQUEST_BYTES=
# common.CdcMaxPendingConnCnt and common.DefaultCdcPendingTmoMs, the pending
# cap and the pre-Connect deadline of cdc.md NP1 and NP10, read the same way:
# the flood case sizes its flood by the cap and its waits by the deadline,
# rounded up to whole seconds here.
CDC_PENDING_CAP=
CDC_PENDING_TMO_S=

# The roles (header): the control plane, the target, and each host
# identity's role.
CP_ROLE=cp0
TGT_ROLE=cn0
declare -A HROLE=([h1]=host0 [h2]=host1)

# The ports (Integration test plan, Topology), each on its role's own
# address: none shared with another suite's, none the build host, which
# shares the lane's network, holds on every address.
ETCD_CLIENT_PORT=13379
ETCD_PEER_PORT=13380
CDC_PORT_BASE=18009               # cdc0..cdc3 -> 18009..18012
TGT_PORT_BASE=14420               # the target's listeners 1..4 -> 14420..14423
CP_PORTS=(13379 13380 18009 18010 18011 18012)
TGT_PORTS=(14420 14421 14422 14423)

# A test namespace: a bdev_null of 64 MiB in 4096-byte blocks, the product's
# logical block size.
TGT_BLOCK_SIZE=4096
TGT_NS_BLOCKS=16384

CDC_DIRS=(cdc0 cdc1 cdc2 cdc3)
# The range split (Integration test plan, Topology): two twins of the low
# half, two of the high half.
CDC_RANGE_LOW=0,1,2,3,4,5,6,7
CDC_RANGE_HIGH=8,9,a,b,c,d,e,f

# Polling budgets (Integration test plan, What a pass means). Every wait for a
# state the suite judges is a bounded poll that ends as soon as the state
# holds; the bounds are generous, as every read is an ssh round trip and the
# lane shares its CPUs with the build host.
WAIT_SHORT=30
WAIT_AEN=60
WAIT_CONN=60
WAIT_STAS=120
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
# 60 s from then, so each wait for the hosts' reconnects gets
# OUTAGE_RECONNECT seconds.
OUTAGE_GIVEUP=690
OUTAGE_RECONNECT=300
# The flood case opens twice the pending cap and FLOOD_EXTRA more: the
# connections past the first wave wait in cdc0's listen backlog from the
# start, and FLOOD_EXTRA of them still wait there once the second wave holds
# the cap.
FLOOD_EXTRA=16
# The manyhosts case: the stafd copies each identity's role runs, each a host
# of its own; the entries of its own each copy gets in each half; the memory
# one copy needs, its stafd and its bus, rounded up from what the lab
# measures, and the memory the lane must keep beyond the copies; and the
# bound of a wait for every copy. The copies of both roles run on the lane's
# one kernel, and each sees every nvme uevent of the others.
MANY_PER_HOST=16
MANY_OWN=3
MANY_COPY_MIB=48
MANY_SPARE_MIB=256
WAIT_MANY=300

NQN_PREFIX=nqn.2024-01.io.dnv-it:cdc
# DISC_NQN is the well-known discovery NQN: the SUBNQN of the record of the
# cdc itself that opens every discovery log (cdc.md DS12).
DISC_NQN=nqn.2014-08.org.nvmexpress.discovery

# The test subsystems (Integration test plan, Topology), seven in this suite,
# created once at setup. SS_UUID is the namespace uuid by which the lane
# finds a subsystem's block device; SS_PORTS is the setup-shape listener list.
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

# flood and manyhosts run before stas: like lowlevel, they need the
# identities' nvme-stas stopped.
CASES=(smoke matrix lowlevel flood manyhosts stas ha outage)

# The uevent property the discovery-log-change AEN reaches a host as (header
# item 1).
AEN_PROP='NVME_AEN=0x70f002'

# ---------------------------------------------------------------------------
# Mutable state
# ---------------------------------------------------------------------------

LANE_DEST=""
LANE_FLAG=0
# IP1 is the fleet's address (the control-plane role's), IP2 the target's.
IP1="" IP2=""
# Per identity: its host NQN, its host id, the address its connections come
# from, and its role's folder on the lane.
declare -A HNQN=() HID=() HADDR=() HDIR=()
H1NQN="" H2NQN=""
# The ghost identity (Integration test plan, Topology), named in no entry,
# used only through an explicit -q/-I pair from h1.
GHOST_NQN="" GHOST_ID=""
CP_DIR=""
# The suite's lane-side helper (cdc_lane.sh, generated below) in the run
# folder, once it is there.
HELPER=""
HELPER_ON_LANE=0
# Where the helper keeps nvme-cli's autoconnect rule override as the suite
# found it, from before the first stafd of a run starts until the suite puts
# it back: outside the run folder, so that a run that was stopped leaves it
# to the next run's start, or to --cleanup-only.
STATE_DIR=""
STAFD_BIN="" STACD_BIN=""
# A scratch folder of this machine, in the run's local log folder.
WORK_LOCAL=""
JQ=jq
ONLY=""
CLEANUP_ONLY=0
# --outage-secs as the command line gives it, empty when absent (parse_args).
OUTAGE_SECS_OPT=""
CASE=setup
CID=""
CID2=""
STAGE="(startup)"
QUIET=0
STAS_RUNNING=0

# The uevent capture each identity's role runs, by identity: its process name.
declare -A UEV_NAME=()

# The manyhosts case's copies by copy number g (h1's first, then h2's): the
# host NQN and host id each runs under.
MANY_NQN=()
MANY_ID=()
# The manyhosts case's entries by name: shard code, sp id, ss id, listener
# numbers in tr-conf order, the copy numbers allowed, and whether the entry
# is in etcd now. ME_NAMES keeps the order the entries were first named in.
declare -A ME_SHARD=() ME_SP=() ME_SS=() ME_TRS=() ME_ALLOW=() ME_LIVE=()
ME_NAMES=()

# The lane mode (integtest/lanesuite.sh and integtest/lanelib.sh, which it
# sources): the suite's name leads its run folder, its log folder, its
# nftables table and its host NQNs.
LANE_PROG=cdc_test.sh
LANE_SUITE=cdc
# shellcheck source=lanesuite.sh
. "$REPO_ROOT/integtest/lanesuite.sh"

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

# fail ends the run at the stage it names (dataplane/scripts/lib/common.sh,
# which lanelib.sh sources, has a die of its own).
fail() {
	log ""
	log "FAILED at stage '$STAGE' (trace_id $TRACE)"
	log "  $*"
	exit 1
}

assert_eq() { [ "$1" = "$2" ] || fail "$3: got '$1', want '$2'"; }
assert_ne() { [ "$1" != "$2" ] || fail "$3: got '$1', want anything else"; }
assert_ge() { [ "$1" -ge "$2" ] || fail "$3: got $1, want >= $2"; }
assert_gt() { [ "$1" -gt "$2" ] || fail "$3: got $1, want > $2"; }

jq_of() { printf '%s' "$1" | "$JQ" -r "$2"; }

ok_or_true() { "$@" || true; }

# ---------------------------------------------------------------------------
# Running on the lane (header)
# ---------------------------------------------------------------------------

# lx runs a command on the lane as the ssh user, lxs as root, hx a verb of
# the suite's lane-side helper (cdc_lane.sh) as root. Each quotes every
# argument for the lane's shell (lanelib.sh) and logs the command first,
# unless a poll (wait_until) has raised QUIET, so that a twenty second poll
# does not bury the transcript.
lx() {
	[ "$QUIET" -eq 1 ] || log "[lane] $*"
	lane_run "$@"
}

lxs() {
	[ "$QUIET" -eq 1 ] || log "[lane] sudo $*"
	lane_sudo "$@"
}

hx() {
	[ "$QUIET" -eq 1 ] || log "[lane] cdc_lane.sh $*"
	lane_sudo bash "$HELPER" "$@"
}

# lane_read prints one file of the lane, treating "not there yet" as empty
# and any OTHER failure as a failure: every count-based negative assertion
# below would silently pass on a broken ssh otherwise.
lane_read() { # <path>
	lane_sudo bash -c 'if [ -e "$1" ]; then cat -- "$1"; fi' lane_read "$1"
}

# stop_names stops processes of a role by name, all at once: SIG to each,
# then up to LS_STOP_S for each to end (lanesuite.sh's lane-side stop, one
# ssh call for them all). A name that does not run is stopped. Exit status 1
# when one is still there.
stop_names() { # <role> <SIG> <name>...
	local role=$1 sig=$2
	shift 2
	[ $# -gt 0 ] || return 0
	lane_sudo bash -c 'h=$1 d=$2 s=$3 t=$4 rc=0; pids=(); shift 4; for n; do bash "$h" stop "$d" "$n" "$s" "$t" > /dev/null & pids+=("$!"); done; for p in "${pids[@]}"; do wait "$p" || rc=1; done; exit "$rc"' \
		stop_names "$LS_HELPER" "$(ls_dir "$role")" "$sig" "$LS_STOP_S" "$@"
}

# ctl is the driver wrapper (Integration test plan, The driver, `cdcctl`):
# every call carries the endpoint, the case's cluster and the stage's trace
# id, and runs on the lane as the ssh user.
ctl() {
	lx "$LS_BIN/cdcctl" --etcd "$IP1:$ETCD_CLIENT_PORT" \
		--cluster "$CID" --trace-id "$TRACE" "$@"
}

# ctl2 is ctl against the second cluster id (the cross-cluster entry;
# Integration test plan, Cases).
ctl2() {
	lx "$LS_BIN/cdcctl" --etcd "$IP1:$ETCD_CLIENT_PORT" \
		--cluster "$CID2" --trace-id "$TRACE" "$@"
}

# cpath is one instance's log: the output its role's launcher appends to.
cpath() { printf '%s/%s.log' "$CP_DIR" "$1"; }

# recs/recsr stream one cdc log through a jq filter. `-R` plus `fromjson?`
# makes a torn last line disappear instead of failing the whole read.
recs() { # <cdc dir> <filter> [jq args…]
	local dir=$1 filter=$2
	shift 2
	lane_read "$(cpath "$dir")" |
		"$JQ" -cR "$@" "fromjson? // empty | $filter"
}

recsr() { # <cdc dir> <filter> [jq args…]
	local dir=$1 filter=$2
	shift 2
	lane_read "$(cpath "$dir")" |
		"$JQ" -rR "$@" "fromjson? // empty | $filter"
}

# count_recs is deliberately not a bare pipeline: `recs | wc -l` prints "0"
# when the READ failed, and every `assert_eq "$(count_recs …)" 0` below would
# then pass on a broken ssh. The assignment carries the pipeline's status
# (pipefail), so a failed read fails here instead.
count_recs() { # <cdc dir> <filter> [jq args…]
	local out
	out=$(recs "$@" | wc -l | tr -d ' \n') ||
		fail "reading $1's cdc log failed"
	printf '%s' "$out"
}

# ---------------------------------------------------------------------------
# The crash scan (cdc.md, Integration test plan, What a pass means)
# ---------------------------------------------------------------------------

# panic_lines prints, as <role>/<log>:<line>:<text>, every line of the run's
# logs that tells of a crash (lanesuite.sh's ls_crash_scan): a sanitizer
# report or a failed assert in the dnv_tgt's log, and in every other log the
# first line of the report Go's runtime writes to a program's stderr, which is
# its log here, when the program dies of a panic or a fatal error, `panic: `
# or `fatal error: ` at a line's start; a JSON record starts with a brace, so
# a record that holds either word inside a field never matches. It fails when
# the logs could not be read: a log that was not read is not a log without a
# crash. The lines it found are printed either way.
panic_lines() {
	local out rc=0
	out=$(ls_crash_scan 2>/dev/null) || rc=$?
	printf '%s' "$out"
	[ "$rc" = 0 ] || { [ "$rc" = 1 ] && [ -n "$out" ]; }
}

# panic_fmt prints hits, each on its own indented line after a line break,
# or nothing for none.
panic_fmt() { # <hits>
	[ -z "$1" ] || printf '\n    %s' "${1//$'\n'/$'\n'    }"
}

# panic_scan fails the case when a log of the run holds a crash line, naming
# the log and the line. The case loop calls it as each case ends, under a
# stage of its own, the ending once every program has stopped, and the
# per-case reset with in-reset, under the reset's stage, from truncate_logs
# right before it truncates the cdc logs, so that a crash in the reset's stop
# of a program, or before the first case, is read too.
panic_scan() { # [in-reset]
	local hits
	[ "${1:-}" = in-reset ] || stage crash "the crash scan of every log"
	hits=$(panic_lines) ||
		fail "the crash scan could not read the logs under $LANE_DIR on the lane${hits:+; the lines it read:}$(panic_fmt "$hits")"
	[ -z "$hits" ] ||
		fail "a program crashed; its log on the lane holds:$(panic_fmt "$hits")"
}

# panic_dump prints, on the failure path, every crash line the logs of the
# run hold, so that a crash that failed a case through another check is
# named. It never fails.
panic_dump() {
	local hits
	hits=$(panic_lines) ||
		hits+=$'\n'"(the logs under $LANE_DIR could not all be read)"
	log "--- crash lines in the logs under $LANE_DIR on the lane"
	log "${hits:-(none)}"
	return 0
}

# panic_plant proves the scan at preflight, on sample logs it plants in a
# folder of the run that is no role's: a Go log whose first record holds both
# prefixes inside a field, before its two crash lines; and a log that a .tgt
# file marks as a dnv_tgt's, which holds a Go crash line, no crash of a
# dnv_tgt, and an SPDK notice before a sanitizer report and a failed assert.
# The scan must find exactly the four planted crash lines; the folder goes
# again before any role starts.
panic_plant() {
	local d="$LANE_DIR/plant" hits want
	hx plant "$d" >/dev/null || fail "planting the crash scan's sample logs on the lane failed"
	hits=$(panic_lines) || hits="(the read failed)"
	lxs rm -rf "$d" || fail "removing the crash scan's sample logs from the lane failed"
	want="plant/go.log:2:panic: planted by the preflight"
	want+=$'\n'"plant/go.log:4:fatal error: planted by the preflight"
	want+=$'\n'"plant/tgt.log:3:==1==ERROR: AddressSanitizer: planted by the preflight"
	want+=$'\n'"plant/tgt.log:4:dnv_tgt: plant.c:1: plant: Assertion \`planted' failed."
	assert_eq "$hits" "$want" "the crash scan on its planted sample logs"
}

# ---------------------------------------------------------------------------
# Polling (Integration test plan, What a pass means)
# ---------------------------------------------------------------------------

# wait_until polls once a second until the command exits 0, else fails.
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
			fail "timed out after ${secs}s waiting for: $label"
		fi
		sleep 1
	done
}

# seconds_past turns a fixed hold into a wait_until predicate.
seconds_past() { # <deadline in SECONDS>
	[ "$SECONDS" -ge "$1" ]
}

# lane_now prints the lane's clock (lanesuite.sh's ls_now), or nothing when
# it cannot be read; log_pause logs the time from FROM to now as a measured
# pause (`pause_s=`). A measured time is logged, never judged: the waits
# above it are the bounds.
lane_now() { ls_now 2>/dev/null || true; }

log_pause() { # <what> <from>
	local to
	to=$(lane_now)
	[ -n "$2" ] && [ -n "$to" ] || return 0
	log "  $(ls_pause "$1" "$2" "$to")"
}

# ---------------------------------------------------------------------------
# The cdc fleet (Integration test plan, Topology)
# ---------------------------------------------------------------------------

cdc_port() { printf '%d' $((CDC_PORT_BASE + $1)); }

# fleet_ports prints the four instances' ports, one word each.
fleet_ports() {
	printf '%s %s %s %s' "$(cdc_port 0)" "$(cdc_port 1)" "$(cdc_port 2)" \
		"$(cdc_port 3)"
}

cdc_range() { # <instance index 0..3>
	if [ "$1" -lt 2 ]; then printf '%s' "$CDC_RANGE_LOW"; else
		printf '%s' "$CDC_RANGE_HIGH"
	fi
}

# start_cdc starts one instance, a process of the control-plane role run as
# the ssh user (lanesuite.sh's ls_start), its output appended to its log;
# every signal reaches it by its pid file and start time.
start_cdc() { # <instance index 0..3>
	local dir="cdc$1" pid
	pid=$(ls_start "$CP_ROLE" "$dir" --user -- "$LS_BIN/dnv-cdc" \
		--etcd-endpoints "$IP1:$ETCD_CLIENT_PORT" \
		--range "$(cdc_range "$1")" \
		--tr-type tcp --adr-fam ipv4 --tr-addr "$IP1" \
		--tr-svc-id "$(cdc_port "$1")" \
		--log-level debug) || fail "starting $dir failed (above)"
	log "  $dir started, pid $pid, range $(cdc_range "$1"), port $(cdc_port "$1")"
}

sig_cdc() { # <dir> <signal>
	ls_signal "$CP_ROLE" "$1" "$2"
}

cdc_gone() { ! ls_alive "$CP_ROLE" "$1"; }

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

# stop_fleet kills every instance (SIGKILL, waited for). An instance that
# will not die is reported, not fatal here: the per-case reset that follows
# starts the fleet again, and a start of an instance that still runs fails.
stop_fleet() {
	local dir
	for dir in "${CDC_DIRS[@]}"; do
		ls_kill "$CP_ROLE" "$dir" >/dev/null ||
			log "  warning: $dir is still alive after SIGKILL"
	done
}

# ---------------------------------------------------------------------------
# Driving etcd (Integration test plan, The driver, `cdcctl`)
# ---------------------------------------------------------------------------

# tr_arg renders one --tr value for a target listener number.
tr_arg() { printf 'tcp,ipv4,%s,%d' "$IP2" $((TGT_PORT_BASE + $1 - 1)); }

# put_entry writes one CdcEntry of the entry set. Ports is a space-separated
# list of target listener numbers, in the order they must appear (it is the
# DS5 tr-conf index). Every remaining argument is an allowed hostnqn; none
# means an entry that names no host, visible to no host (DS4).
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

# disc_raw runs one `nvme discover` of an identity and PROPAGATES its exit
# status: the identity's host NQN and host id (-q/-I, which the kernel's 1:1
# hostnqn rule makes mandatory together) and its source address (-w);
# "ghost" swaps the ghost's pair in, from h1's address.
#
# The status matters: a log with no subsystem record still answers, with
# status 0 and the record of the cdc itself alone (cdc.md DS12), while an
# instance that is down, a refused connection or a broken ssh are all
# non-zero. Swallowing the difference would make every "serves nothing"
# assertion below pass on a dead fleet.
disc_raw() { # <h1|h2> <instance> [ghost]
	local hostsel=$1 inst=$2 nqn id
	nqn=${HNQN[$hostsel]} id=${HID[$hostsel]}
	if [ "${3-}" = ghost ]; then
		nqn=$GHOST_NQN id=$GHOST_ID
	fi
	lxs nvme discover -t tcp -a "$IP1" -s "$(cdc_port "$inst")" \
		-q "$nqn" -I "$id" -w "${HADDR[$hostsel]}" -o json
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
	# stdout only: stderr carries the transcript line as well as nvme-cli's,
	# and folding it in would make every answer "not JSON".
	out=$(disc_raw "$@" 2>/dev/null) || rc=$?
	if [ "$rc" != 0 ]; then
		fail "$1: nvme discover against cdc$2 failed (rc $rc)"
	fi
	case "$out" in
	'{'*) printf '%s' "$out" ;;
	*) fail "$1: nvme discover against cdc$2 printed no JSON: $out" ;;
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
		fail "$4: the record of the cdc itself
    got:  [$(printf '%s' "$got" | tr '\n' ' ')]
    want: [$want]"
	fi
	log "  ok: $4"
}

# disc_set is the assertion form: it fails if the discover did not answer.
disc_set() { # <h1|h2> <instance> [ghost]
	disc_json "$@" | recs_of
}

# rec renders one expected triple: a subsystem seen through one listener.
rec() { # <ss> <listener number>
	printf '%s:%s|%s|%d\n' "$NQN_PREFIX" "$1" "$IP2" \
		$((TGT_PORT_BASE + $2 - 1))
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
		fail "$label: discovery log mismatch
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
	out=$(lxs bash -c 'nvme discover --device "$1" -o json 2>/dev/null' \
		disc_dev "$2") || rc=$?
	if [ "$rc" != 0 ]; then
		fail "$1: nvme discover --device $2 failed (rc $rc)"
	fi
	case "$out" in
	'{'*) printf '%s' "$out" ;;
	*) fail "$1: nvme discover --device $2 printed no JSON: $out" ;;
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
		fail "$label: discovery log mismatch on $dev
    got:  [$(printf '%s' "$got" | tr '\n' ' ')]
    want: [$(printf '%s' "$want" | tr '\n' ' ')]"
	fi
	log "  ok: $label"
}

# ---------------------------------------------------------------------------
# Host state (Integration test plan, What a pass means; header, Two host
# identities on one kernel)
# ---------------------------------------------------------------------------

# host_ctrls lists the kernel's NVMe/TCP controllers of the suite's host
# NQNs, read from sysfs on the lane, one line each:
#   <nvmeN> <state> <host NQN> <host id> <subsystem NQN> <traddr> <trsvcid>
host_ctrls() { lane_sudo bash "$HELPER" ctrls "$LS_NQN_PREFIX"; }

# ctrls_into reads host_ctrls into the variable it names. A read that fails
# fails the run, never reads as "no controller": every assertion of an
# absence below would pass on a broken ssh otherwise.
ctrls_into() { # <variable>
	local -n ctrls_out_=$1
	# shellcheck disable=SC2034 # a name reference: the caller's variable
	ctrls_out_=$(host_ctrls) ||
		fail "listing the kernel's NVMe controllers on the lane failed"
}

# ctrl_select prints the lines of a host_ctrls list whose host NQN, subsystem
# NQN, traddr, trsvcid and state are the ones given, "-" for any.
ctrl_select() { # <list> <host NQN|-> <subsystem NQN|-> <traddr|-> <trsvcid|-> <state|->
	printf '%s' "$1" | awk -v h="$2" -v s="$3" -v a="$4" -v p="$5" -v st="$6" '
		(h == "-" || $3 == h) && (s == "-" || $5 == s) &&
		(a == "-" || $6 == a) && (p == "-" || $7 == p) &&
		(st == "-" || $2 == st)'
}

# have_dev answers whether an identity holds a controller to a subsystem, in
# any state: the probes of "undisturbed throughout", for which a path that
# reconnects still holds the namespace, as its device node does.
# have_live_dev wants the controller live.
have_dev() { # <h1|h2> <ss>
	local all
	ctrls_into all
	[ -n "$(ctrl_select "$all" "${HNQN[$1]}" "$NQN_PREFIX:$2" - - -)" ]
}

have_live_dev() { # <h1|h2> <ss>
	local all
	ctrls_into all
	[ -n "$(ctrl_select "$all" "${HNQN[$1]}" "$NQN_PREFIX:$2" - - live)" ]
}

not_have_dev() { ! have_dev "$1" "$2"; }

wait_dev() { # <h1|h2> <ss>
	wait_until "$WAIT_CONN" "$1: a live controller to $2" have_live_dev "$1" "$2"
	log "  ok: $1 has $2"
}

wait_dev_gone() { # <h1|h2> <ss>
	wait_until "$WAIT_CONN" "$1: its controllers to $2 to go away" \
		not_have_dev "$1" "$2"
	log "  ok: $1 no longer has $2"
}

assert_dev() { # <h1|h2> <label> <ss…>
	local hostsel=$1 label=$2
	shift 2
	local ss
	for ss in "$@"; do
		have_live_dev "$hostsel" "$ss" ||
			fail "$label: $hostsel has no live controller to $ss"
	done
	log "  ok: $label ($hostsel has $*)"
}

assert_no_dev() { # <h1|h2> <label> <ss…>
	local hostsel=$1 label=$2
	shift 2
	local ss
	for ss in "$@"; do
		if have_dev "$hostsel" "$ss"; then
			fail "$label: $hostsel has $ss, want absent"
		fi
	done
	log "  ok: $label ($hostsel does not have $*)"
}

# subsys_trsvcids lists the transport service ids of an identity's paths to
# one subsystem, sorted — the "two paths, one subsystem" assertion of the
# matrix case (Integration test plan, Cases).
subsys_trsvcids() { # <h1|h2> <ss>
	local all
	ctrls_into all
	ctrl_select "$all" "${HNQN[$1]}" "$NQN_PREFIX:$2" - - - |
		awk '{ print $7 }' | sort
}

# test_subsystems lists the test subsystem NQNs an identity holds a
# controller to, sorted.
test_subsystems() { # <h1|h2>
	local all
	ctrls_into all
	ctrl_select "$all" "${HNQN[$1]}" - - - - |
		awk -v p="$NQN_PREFIX:" 'index($5, p) == 1 { print $5 }' | sort -u
}

# disc_ctrl_count is how many LIVE discovery controllers of an identity point
# at the cdc fleet — four once stas has converged (the stas case), three
# while one instance is down (the ha case; both in Integration test plan,
# Cases). The state matters: a controller whose instance died stays listed,
# in `connecting`, until stas's ctrl_loss_tmo.
disc_ctrl_count() { # <h1|h2>
	local all
	ctrls_into all
	ctrl_select "$all" "${HNQN[$1]}" "$DISC_NQN" "$IP1" - live | wc -l |
		tr -d ' '
}

# disc_ctrl_states lists the state of every discovery controller of an
# identity that points at the cdc fleet, live or not, one per line, sorted:
# the outage case logs how the kernel holds them while every cdc is down.
disc_ctrl_states() { # <h1|h2>
	local all
	ctrls_into all
	ctrl_select "$all" "${HNQN[$1]}" "$DISC_NQN" "$IP1" - - |
		awk '{ print $2 }' | sort
}

# disc_ctrl_name is the kernel's name (nvmeN) for an identity's discovery
# controller to one cdc instance — the handle every GENCTR re-read of case L
# goes through.
disc_ctrl_name() { # <h1|h2> <instance>
	local all
	ctrls_into all
	ctrl_select "$all" "${HNQN[$1]}" "$DISC_NQN" "$IP1" "$(cdc_port "$2")" - |
		awk 'NR == 1 { print $1 }'
}

ctrl_live() { # <h1|h2> <nvmeN>
	local all
	ctrls_into all
	printf '%s' "$all" | awk -v n="$2" -v h="${HNQN[$1]}" \
		'$1 == n && $3 == h && $2 == "live" { f = 1 } END { exit !f }'
}

# connect_all runs `nvme connect-all` of an identity against one instance;
# what it connects is waited for, not read from its output.
connect_all() { # <h1|h2> <instance>
	lxs nvme connect-all -t tcp -a "$IP1" -s "$(cdc_port "$2")" \
		-q "${HNQN[$1]}" -I "${HID[$1]}" -w "${HADDR[$1]}" 2>&1 || true
}

# disc_persist opens an identity's persistent discovery connection to one
# instance, with a keep-alive of 5 s.
disc_persist() { # <h1|h2> <instance>
	lxs nvme discover -t tcp -a "$IP1" -s "$(cdc_port "$2")" \
		-q "${HNQN[$1]}" -I "${HID[$1]}" -w "${HADDR[$1]}" \
		--persistent --keep-alive-tmo 5 -o json >/dev/null ||
		fail "$1: persistent discover against cdc$2 failed"
}

# host_stop_tools stops what a case started on an identity's role beside
# nvme-stas: the uevent capture, the flood and the outage case's write loop,
# each by its pid file.
host_stop_tools() { # <h1|h2>
	local role=${HROLE[$1]}
	if [ -n "${UEV_NAME[$1]-}" ]; then
		ls_stop "$role" "${UEV_NAME[$1]}" >/dev/null || true
		unset "UEV_NAME[$1]"
	fi
	ls_stop "$role" flood KILL 10 >/dev/null || true
	ls_stop "$role" writer >/dev/null || true
}

# host_wipe disconnects every controller of an identity, its discovery
# controllers with the rest. host_wipe_data leaves the discovery controllers
# to stafd — see the wipe verb of cdc_lane.sh.
host_wipe() { # <h1|h2>
	host_stop_tools "$1"
	hx wipe "$LS_NQN_PREFIX" "${HNQN[$1]}" all >/dev/null ||
		fail "$1: disconnecting its controllers failed"
}

host_wipe_data() { # <h1|h2>
	host_stop_tools "$1"
	hx wipe "$LS_NQN_PREFIX" "${HNQN[$1]}" data >/dev/null ||
		fail "$1: disconnecting its data controllers failed"
}

# ss_dev prints the block device of a subsystem's namespace on the lane
# (/dev/nvmeXnY, found by the namespace's uuid), once the kernel has scanned
# the namespace of a controller that came up, or fails.
ss_dev_there() { # <ss>
	lane_sudo bash "$HELPER" dev "${SS_UUID[$1]}" >/dev/null 2>&1
}

ss_dev() { # <ss>
	wait_until "$WAIT_CONN" "the block device of $1 (namespace uuid ${SS_UUID[$1]})" \
		ss_dev_there "$1"
	hx dev "${SS_UUID[$1]}" ||
		fail "no block device of $1 (namespace uuid ${SS_UUID[$1]}) on the lane"
}

# read_block is the smoke case's data-path check (Integration test plan,
# Cases): a 4 KiB read off the namespace returns 4 KiB. A bdev_null read
# leaves the transport's buffer as it finds it, so the bytes are not
# compared. dd is invoked WITHOUT iflag=: Ubuntu 26.04's uutils dd mishandles
# it.
read_block() { # <h1|h2> <ss>
	local dev n
	dev=$(ss_dev "$2") || fail "$1: no block device of $2"
	n=$(lxs bash -c 'dd if="$1" bs=4096 count=1 2>/dev/null | wc -c' \
		read_block "$dev") || fail "$1: reading 4 KiB of $2 ($dev) failed"
	assert_eq "$n" 4096 "$1: the bytes a 4 KiB read of $2 ($dev) returned"
	log "  ok: $1 read 4 KiB from $2 ($dev)"
}

# ---------------------------------------------------------------------------
# Uevent capture (Integration test plan, The lane helper)
# ---------------------------------------------------------------------------

# uevents_start starts the capture of an identity's role for this case, a
# process of the role of its own (uev-<case>), whose log the AEN counts read:
# every capture of the lane's one kernel sees every nvme uevent, and the
# count keeps an identity's controller's alone.
uevents_start() { # <h1|h2>
	local name="uev-$CASE"
	ls_start "${HROLE[$1]}" "$name" -- \
		udevadm monitor --kernel --property --subsystem-match=nvme \
		>/dev/null || fail "$1: starting the uevent capture failed"
	UEV_NAME[$1]=$name
	sleep 1
}

uevents_stop() { # <h1|h2>
	[ -n "${UEV_NAME[$1]-}" ] || return 0
	ls_stop "${HROLE[$1]}" "${UEV_NAME[$1]}" >/dev/null || true
}

# aen_count is how many discovery-log-change AENs an identity's capture holds
# for one controller. `udevadm monitor --property` prints one
# blank-line-separated block per event, so the count is the number of blocks
# whose DEVPATH ends in that controller AND that carry the AEN property
# (header item 1).
aen_count() { # <h1|h2> <nvmeN>
	# Same guard as count_recs: awk prints 0 on empty input, so a capture
	# that could not be READ would otherwise read as "no AEN arrived" — the
	# exact answer every DS6 negative below is looking for.
	local out
	[ -n "${UEV_NAME[$1]-}" ] || fail "$1 runs no uevent capture"
	out=$(lane_read "$(ls_log "${HROLE[$1]}" "${UEV_NAME[$1]}")" |
		awk -v dev="$2" -v prop="$AEN_PROP" '
			BEGIN { RS = ""; n = 0 }
			$0 ~ ("DEVPATH=[^\n]*/" dev "\n") && index($0, prop) > 0 { n++ }
			END { printf "%d", n }') ||
		fail "reading $1's uevent capture failed"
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
# nvme-stas (Integration test plan, The lane helper; header, Two host
# identities on one kernel)
# ---------------------------------------------------------------------------

# STAS_EXEC runs one nvme-stas daemon: an identity's stafd or stacd, or a
# stafd copy of the manyhosts case. unshare starts it in a mount namespace of
# its own, where the folder's etc/ lies over /etc/stas, so that it reads its
# identity from the fixed path /etc/stas/sys.conf; then the daemon replaces
# the shell, in the process the role's launcher started. $1 is the folder,
# $2 the daemon's program, $3 its name (stafd or stacd).
STAS_EXEC='mount --bind "$1/etc" /etc/stas || exit 1
exec /usr/bin/python3 -u "$2" -f "$1/etc/$3.conf"'

# stas_start starts an identity's nvme-stas: its folder (cdc_lane.sh's
# stas_conf: the identity's sys.conf, a stafd.conf naming every instance, from
# the identity's address, a stacd.conf, a private bus's config), its bus
# (process stas-bus), then stafd and stacd on that bus, each with a runtime
# directory of its own; ready once both own their names there.
stas_start() { # <h1|h2>
	local hs=$1 role=${HROLE[$1]} dir="${HDIR[$1]}/stas" bus
	bus="unix:path=$dir/bus.sock"
	hx stas_conf "$dir" "${HNQN[$hs]}" "${HID[$hs]}" "${HADDR[$hs]}" "$IP1" \
		"$(fleet_ports)" >/dev/null || fail "$hs: writing nvme-stas's configuration failed"
	ls_start "$role" stas-bus -- /usr/bin/dbus-daemon \
		--config-file="$dir/dbus.conf" --nofork >/dev/null ||
		fail "$hs: starting nvme-stas's bus failed"
	hx bus_wait 30 - "$dir" || fail "$hs: nvme-stas's bus did not come up"
	ls_start "$role" stafd --env "DBUS_SYSTEM_BUS_ADDRESS=$bus" \
		--env "RUNTIME_DIRECTORY=$dir/run-stafd" -- \
		unshare --mount --propagation private bash -c "$STAS_EXEC" stafd \
		"$dir" "$STAFD_BIN" stafd >/dev/null || fail "$hs: starting stafd failed"
	ls_start "$role" stacd --env "DBUS_SYSTEM_BUS_ADDRESS=$bus" \
		--env "RUNTIME_DIRECTORY=$dir/run-stacd" -- \
		unshare --mount --propagation private bash -c "$STAS_EXEC" stacd \
		"$dir" "$STACD_BIN" stacd >/dev/null || fail "$hs: starting stacd failed"
	hx bus_wait 60 "org.nvmexpress.staf org.nvmexpress.stac" "$dir" ||
		fail "$hs: stafd and stacd did not take their names on their bus"
	log "  ok: $hs's stafd and stacd run under ${HNQN[$hs]}"
}

# stas_start_both keeps nvme-cli's autoconnect rule override as the suite
# found it (stafd writes its own at its start and removes it at its stop),
# then starts both identities' nvme-stas.
stas_start_both() {
	local hostsel
	hx udev_save "$STATE_DIR" >/dev/null ||
		fail "saving nvme-cli's autoconnect rule override failed"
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
# `[ -z "$(test_subsystems …)" ]`: a fail inside that substitution ends only
# the subshell, so a listing that failed would come back empty, read as "no
# subsystems" and pass the wipe stage's waits at their first poll on a broken
# ssh. The assignment carries the status, so a failed read fails here
# instead.
no_test_subsystems() { # <h1|h2>
	local out
	out=$(test_subsystems "$1") ||
		fail "$1: listing its test subsystems failed"
	[ -z "$out" ]
}

# ---------------------------------------------------------------------------
# The lane-side helper (Integration test plan, The lane helper)
# ---------------------------------------------------------------------------
#
# Generated here and copied into the run folder rather than kept as a file of
# its own, so integtest/ still holds exactly the suite's two artifacts, the
# script and the driver. Everything it does needs root on the lane, so it
# runs under sudo.

write_lane_helper() { # <path>
	cat >"$1" <<'HELPER_EOF'
#!/usr/bin/env bash
#
# cdc_lane.sh — the lane side of the dnv-cdc integration suite (cdc.md,
# Integration test plan, The lane helper), run as root in the suite's run
# folder: bash cdc_lane.sh <verb> <arg>... Verbs:
#
#   ctrls PREFIX           every NVMe/TCP controller whose host NQN starts
#                          with PREFIX, one line each: name, state, host NQN,
#                          host id, subsystem NQN, traddr, trsvcid
#   wipe PREFIX NQN all|data
#                          nvme disconnect of every controller of host NQN
#                          NQN (data: but its discovery controllers)
#   wipe_prefix PREFIX P   of every host NQN that starts with P
#   dev UUID               the block device of the namespace of that uuid
#   mask / unmask          neutralise nvme-cli's nvmf autoconnect, and back
#   udev_save DIR / udev_restore DIR
#                          nvme-cli's autoconnect rule override as found,
#                          kept in DIR / put back from DIR
#   stas_conf DIR NQN ID SRC IP "PORTS"
#                          an identity's nvme-stas folder
#   many_conf ROOT SRC IP "PORTS" NQN ID [NQN ID]...
#                          the manyhosts case's copies' folders ROOT/iNN
#   bus_wait SECS NAMES DIR...
#                          until each DIR/bus.sock is up and, unless NAMES
#                          is "-", each name of NAMES is owned there
#   many_dump ROOT         every copy's discovery controllers and cached log
#                          records, read over its own bus
#   many_state ROOT PREFIX the host state record the manyhosts case compares
#                          before and after
#   flood_prep DIR / flood_wait DIR SECS / flood_count PID STATE
#                          the flood case's bookkeeping
#   plant DIR              the crash scan's sample logs
#
# A host NQN it disconnects must start with PREFIX, the suite's: it never
# uses `nvme disconnect-all`, which would take down controllers this suite
# has nothing to do with (the lane's kernel is the build host's too), and it
# never unloads a module.
set -uo pipefail
export PATH=$PATH:/usr/sbin:/sbin LC_ALL=C
[ -e /etc/dnv-test-vm ] || {
	echo "cdc_lane.sh: no marker /etc/dnv-test-vm: nothing done" >&2
	exit 1
}

DISC_NQN=nqn.2014-08.org.nvmexpress.discovery
# nvme-cli's autoconnect rule override, which every stafd writes at its
# start and removes at its stop.
UDEV_RULE=/run/udev/rules.d/70-nvmf-autoconnect.rules

die() { echo "cdc_lane.sh: $*" >&2; exit 1; }

verb=${1-}
[ $# -gt 0 ] && shift

ctrls() { # PREFIX
	local prefix=$1 c h a f ta sv st id sub fields
	for c in /sys/class/nvme/nvme*; do
		[ -r "$c/hostnqn" ] || continue
		[ "$(cat "$c/transport" 2>/dev/null)" = tcp ] || continue
		h=$(cat "$c/hostnqn" 2>/dev/null) || continue
		case "$h" in "$prefix"*) ;; *) continue ;; esac
		a=$(tr -d ' \n' < "$c/address" 2>/dev/null) || continue
		ta=- sv=-
		IFS=, read -r -a fields <<< "$a"
		for f in "${fields[@]}"; do
			case "$f" in
			traddr=*) ta=${f#traddr=} ;;
			trsvcid=*) sv=${f#trsvcid=} ;;
			esac
		done
		st=$(cat "$c/state" 2>/dev/null) || continue
		id=$(cat "$c/hostid" 2>/dev/null) || id=-
		sub=$(cat "$c/subsysnqn" 2>/dev/null) || continue
		printf '%s %s %s %s %s %s %s\n' "${c##*/}" "$st" "$h" "${id:--}" \
			"$sub" "$ta" "$sv"
	done
	return 0
}

# matching MODE KEY DATA: the names of the NVMe/TCP controllers of host NQN
# KEY (MODE exact) or of every host NQN that starts with KEY (MODE prefix);
# with DATA "data", not the discovery controllers.
matching() {
	local mode=$1 key=$2 data=$3 c h
	for c in /sys/class/nvme/nvme*; do
		h=$(cat "$c/hostnqn" 2>/dev/null) || continue
		[ "$(cat "$c/transport" 2>/dev/null)" = tcp ] || continue
		case "$mode" in
		exact) [ "$h" = "$key" ] || continue ;;
		*) case "$h" in "$key"*) ;; *) continue ;; esac ;;
		esac
		if [ "$data" = data ] &&
			[ "$(cat "$c/subsysnqn" 2>/dev/null)" = "$DISC_NQN" ]; then
			continue
		fi
		echo "${c##*/}"
	done
	return 0
}

# disconnect SUITE MODE KEY DATA: nvme disconnect of each controller
# matching lists, then up to 20 s for them to go. KEY must be one of the
# suite's host NQNs, or a prefix of them: it starts with SUITE.
disconnect() {
	local suite=$1 n end left
	shift
	case "$suite" in *:) ;; *) die "'$suite' is no suite's host NQN prefix" ;; esac
	case "$2" in "$suite"?*) ;; *) die "'$2' is no host NQN of the suite's ($suite)" ;; esac
	for n in $(matching "$@"); do
		nvme disconnect -d "$n" >/dev/null 2>&1 && echo "disconnected $n"
	done
	end=$((SECONDS + 20))
	while left=$(matching "$@") && [ -n "$left" ] && [ "$SECONDS" -lt "$end" ]; do
		sleep 0.2
	done
	[ -z "$left" ] || die "still connected: $(printf '%s' "$left" | tr '\n' ' ')"
}

# dev UUID: /dev/nvmeXnY, the block device of the namespace of that uuid
# (its head, with native multipath); exit status 1 when there is none.
dev() {
	local b n
	for b in /sys/block/nvme*; do
		n=${b##*/}
		[[ $n =~ ^nvme[0-9]+n[0-9]+$ ]] || continue
		[ "$(cat "$b/uuid" 2>/dev/null)" = "$1" ] || continue
		echo "/dev/$n"
		return 0
	done
	return 1
}

# nvme-cli installs /usr/lib/udev/rules.d/70-nvmf-autoconnect.rules, which
# starts nvmf-connect@.service on the very AEN this suite measures. Masking the
# unit leaves exactly one connector active: the operator (cases S, M, L) or
# stacd (cases T, H, O). nvme-stas 2.4.1 offers no knob of its own for this.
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

# state_dir DIR: DIR is the suite's record folder, cdc.host-state, and
# nothing else (udev_restore removes it).
state_dir() {
	case "$1" in /?*/cdc.host-state) ;; *) die "'$1' is no record folder of the suite" ;; esac
}

# udev_save DIR keeps the override as it is, once: a record already there is
# what the suite found before its first stafd, and stays.
udev_save() {
	state_dir "$1"
	mkdir -p "$1" || exit 1
	if [ -e "$1/udev.saved" ] || [ -e "$1/udev.absent" ]; then
		echo "kept from before: $(ls "$1")"
		return 0
	fi
	if [ -e "$UDEV_RULE" ]; then
		cp -p "$UDEV_RULE" "$1/udev.saved" || exit 1
	else
		touch "$1/udev.absent" || exit 1
	fi
	echo "saved: $(ls "$1")"
}

# udev_restore DIR puts the override back as the record has it, once no
# stafd of the suite runs, and removes the record.
udev_restore() {
	state_dir "$1"
	[ -d "$1" ] || { echo "no record"; return 0; }
	if [ -e "$1/udev.saved" ]; then
		mkdir -p "${UDEV_RULE%/*}" && cp -p "$1/udev.saved" "$UDEV_RULE" || exit 1
	elif [ -e "$1/udev.absent" ]; then
		rm -f "$UDEV_RULE" || exit 1
	fi
	rm -rf "$1" && echo "restored"
}

# sys_conf DIR NQN ID NAME: the host identity stafd and stacd read.
sys_conf() {
	{
		echo '[Host]'
		echo "nqn = $2"
		echo "id = $3"
		echo "symname = $4"
	} > "$1/sys.conf"
}

# stafd_conf FILE SRC IP PORT...: every cdc instance a discovery controller
# of stafd's, connected from SRC.
stafd_conf() {
	local file=$1 src=$2 ip=$3 port
	shift 3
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
		for port in "$@"; do
			echo "controller = transport=tcp;traddr=$ip;trsvcid=$port;host-traddr=$src"
		done
	} > "$file"
}

# stacd_conf FILE: connect every DLPE, and disconnect the connections stacd
# itself made once their DLPE vanishes. Scoping to stas's own connections is
# deliberate: a wider scope would audit connections this suite does not own.
stacd_conf() {
	{
		echo '[Global]'
		echo 'tron=false'
		echo 'hdr-digest=false'
		echo 'data-digest=false'
		echo 'ip-family=ipv4'
		echo
		echo '[I/O controller connection management]'
		echo 'disconnect-scope=only-stas-connections'
		echo 'disconnect-trtypes=tcp'
		echo 'connect-attempts-on-ncc=0'
		echo
		echo '[Controllers]'
	} > "$1"
}

# dbus_conf DIR: a private bus at DIR/bus.sock that admits everything: the
# daemons take fixed well-known names on their bus, and a second owner dies
# at start, so each identity, and each copy, has a bus of its own.
dbus_conf() {
	cat > "$1/dbus.conf" <<DBUS_EOF
<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <type>system</type>
  <listen>unix:path=$1/bus.sock</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow user="*"/>
    <allow own="*"/>
    <allow send_destination="*"/>
    <allow receive_sender="*"/>
  </policy>
</busconfig>
DBUS_EOF
}

stas_conf() { # DIR NQN ID SRC IP "PORTS"
	local dir=$1
	mkdir -p "$dir/etc" "$dir/run-stafd" "$dir/run-stacd" || exit 1
	rm -f "$dir/bus.sock"
	sys_conf "$dir/etc" "$2" "$3" "${2##*:}" || exit 1
	# shellcheck disable=SC2086 # one port per word
	stafd_conf "$dir/etc/stafd.conf" "$4" "$5" $6 || exit 1
	stacd_conf "$dir/etc/stacd.conf" || exit 1
	dbus_conf "$dir" || exit 1
	echo "nvme-stas folder $dir: $2"
}

many_conf() { # ROOT SRC IP "PORTS" NQN ID [NQN ID]...
	local root=$1 src=$2 ip=$3 ports=$4 i=0 nn dir
	shift 4
	case "$root" in /?*/many) ;; *) die "'$root' is no copies' folder" ;; esac
	rm -rf "$root" && mkdir -p "$root" || exit 1
	while [ $# -ge 2 ]; do
		nn=$(printf '%02d' "$i")
		dir=$root/i$nn
		mkdir -p "$dir/etc" "$dir/run" || exit 1
		sys_conf "$dir/etc" "$1" "$2" "${1##*:}" || exit 1
		# shellcheck disable=SC2086 # one port per word
		stafd_conf "$dir/etc/stafd.conf" "$src" "$ip" $ports || exit 1
		dbus_conf "$dir" || exit 1
		echo "$nn $1 $2"
		shift 2
		i=$((i + 1))
	done
}

# owns SOCK NAME: the bus at SOCK has an owner of NAME.
owns() {
	busctl --address="unix:path=$1" call org.freedesktop.DBus \
		/org/freedesktop/DBus org.freedesktop.DBus NameHasOwner s "$2" \
		2>/dev/null | grep -qx 'b true'
}

bus_wait() { # SECS NAMES DIR...
	local secs=$1 names=$2 end dir n
	shift 2
	end=$((SECONDS + secs))
	for dir in "$@"; do
		until [ -S "$dir/bus.sock" ]; do
			[ "$SECONDS" -lt "$end" ] || die "no bus socket in $dir after $secs s"
			sleep 0.2
		done
		[ "$names" = - ] && continue
		for n in $names; do
			until owns "$dir/bus.sock" "$n"; do
				[ "$SECONDS" -lt "$end" ] ||
					die "nothing owns $n on the bus of $dir after $secs s"
				sleep 0.5
			done
		done
	done
}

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

# many_dump_one reads one copy's controllers and log over its own bus. It
# leaves dump.ok beside the answer only when both the read and the parse
# worked, so many_dump can tell a copy that failed to answer from one whose
# log is empty.
many_dump_one() { # DIR
	local dir=$1
	rm -f "$dir/dump.ok" "$dir/dump.out" "$dir/dump.err"
	DBUS_SYSTEM_BUS_ADDRESS="unix:path=$dir/bus.sock" timeout 30 \
		stafctl adlp -d > "$dir/adlp.txt" 2> "$dir/dump.err" || return 0
	python3 -c "$MANY_PARSE" "${dir##*/i}" < "$dir/adlp.txt" \
		> "$dir/dump.out" 2>> "$dir/dump.err" || return 0
	touch "$dir/dump.ok"
}

# many_dump reads the copies four at a time: each stafctl is a Python start.
many_dump() { # ROOT
	local root=$1 dir rc=0
	ls -d "$root"/i[0-9][0-9] >/dev/null 2>&1 || die "no stafd copies under $root"
	printf '%s\n' "$root"/i[0-9][0-9] | xargs -P 4 -n 1 bash "$0" many_dump_one
	for dir in "$root"/i[0-9][0-9]; do
		if [ -e "$dir/dump.ok" ]; then
			cat "$dir/dump.out"
		else
			echo "cdc_lane.sh: copy ${dir##*/i} did not answer:" \
				"$(head -c 300 "$dir/dump.err" 2>/dev/null)" >&2
			rc=1
		fi
	done
	return "$rc"
}

# many_state ROOT PREFIX: the record the manyhosts case compares before and
# after itself: the autoconnect mask, the autoconnect rule override, the
# controllers of the suite's host NQNs by what they are rather than by their
# number, the files the copies could touch by checksum, any mount over
# /etc/stas in the lane's own namespace, and the copies' folder.
many_state() {
	local f
	echo "autoconnect: $(systemctl is-enabled nvmf-connect@.service 2>/dev/null)" \
		"$(systemctl is-enabled nvmf-connect.target 2>/dev/null)"
	if [ -e "$UDEV_RULE" ]; then
		echo "udev: $(sha256sum < "$UDEV_RULE" | cut -c1-64)"
	else
		echo "udev: absent"
	fi
	ctrls "$2" | awk '{ print "ctrl:", $3, $4, $5, $6, $7, $2 }' | sort
	for f in /etc/stas/* /etc/nvme/*; do
		[ -e "$f" ] && echo "file: $(sha256sum "$f")"
	done
	findmnt -rn -o TARGET | grep '^/etc/stas' | sed 's/^/mount: /'
	[ -e "$1" ] && echo "workdir: $1"
	return 0
}

# The flood case's idle connections are held by one process, a process of
# the flooding identity's role (the suite's FLOOD_SH); these are its
# bookkeeping, in the role's folder.
flood_prep() { # DIR
	mkdir -p "$1" || exit 1
	rm -f "$1/flood.opened" "$1/flood.fifo"
	mkfifo "$1/flood.fifo" || die "mkfifo $1/flood.fifo failed"
}

flood_wait() { # DIR SECS: the count the flood wrote once all are open
	local end=$((SECONDS + $2))
	until [ -s "$1/flood.opened" ]; do
		[ "$SECONDS" -lt "$end" ] || die "the flood did not open its connections within $2 s"
		sleep 0.1
	done
	cat "$1/flood.opened"
}

# flood_count PID STATE: how many of the flood's sockets are in that TCP
# state, by the flood's pid; a failed ss is an error, never a count.
flood_count() {
	local out
	out=$(ss -tnpH state "$2") || die "ss -tnpH state $2 failed"
	printf '%s\n' "$out" | grep -c "pid=$1," || true
}

plant() { # DIR
	mkdir -p "$1" || exit 1
	printf '%s\n' \
		'{"level":"ERROR","msg":"os command failed","stderr":"panic: in a field\nfatal error: in a field"}' \
		'panic: planted by the preflight' 'goroutine 1 [running]:' \
		'fatal error: planted by the preflight' > "$1/go.log" || exit 1
	printf '%s\n' 'panic: a line of Go in a dnv_tgt log' \
		'[1970-01-01 00:00:00.000000] app.c: 100:spdk_app_start: *NOTICE*: Total cores available: 1' \
		'==1==ERROR: AddressSanitizer: planted by the preflight' \
		"dnv_tgt: plant.c:1: plant: Assertion \`planted' failed." > "$1/tgt.log" || exit 1
	: > "$1/tgt.tgt"
	echo "planted in $1"
}

case "$verb" in
ctrls) ctrls "${1-}" ;;
wipe)
	[ "${3-}" = all ] || [ "${3-}" = data ] || die "wipe: '${3-}', want all or data"
	disconnect "${1-}" exact "${2-}" "${3-}"
	;;
wipe_prefix) disconnect "${1-}" prefix "${2-}" all ;;
dev) dev "${1-}" ;;
mask) do_mask ;;
unmask) do_unmask ;;
udev_save) udev_save "${1-}" ;;
udev_restore) udev_restore "${1-}" ;;
stas_conf) stas_conf "$@" ;;
many_conf) many_conf "$@" ;;
bus_wait) bus_wait "$@" ;;
many_dump) many_dump "${1-}" ;;
many_dump_one) many_dump_one "${1-}" ;;
many_state) many_state "${1-}" "${2-}" ;;
flood_prep) flood_prep "${1-}" ;;
flood_wait) flood_wait "${1-}" "${2-}" ;;
flood_count) flood_count "${1-}" "${2-}" ;;
plant) plant "${1-}" ;;
*)
	echo "usage: cdc_lane.sh ctrls | wipe | wipe_prefix | dev | mask | unmask |" \
		"udev_save | udev_restore | stas_conf | many_conf | bus_wait |" \
		"many_dump | many_state | flood_prep | flood_wait | flood_count |" \
		"plant ... (its header)" >&2
	exit 2
	;;
esac
HELPER_EOF
	chmod 0755 "$1"
}

# ---------------------------------------------------------------------------
# The stand-in target (Integration test plan, The stand-in target)
# ---------------------------------------------------------------------------

# tgt_rpc is one call to the target's dnv_tgt; a refused call fails the run.
tgt_rpc() { # <method> <params JSON>
	[ "$QUIET" -eq 1 ] || log "[lane] $TGT_ROLE: $1 $2"
	ls_rpc "$TGT_ROLE" "$1" "$2" >/dev/null ||
		fail "the target's dnv_tgt refused $1 $2 (above)"
}

tgt_bdev() { printf 'cdc-%s' "$1"; }

# tgt_listener renders the params of a call on a test subsystem's listener
# number n (1..4).
tgt_listener() { # <ss> <n>
	printf '{"nqn":"%s:%s","listen_address":{"trtype":"TCP","adrfam":"IPv4","traddr":"%s","trsvcid":"%d"}}' \
		"$NQN_PREFIX" "$1" "$IP2" $((TGT_PORT_BASE + $2 - 1))
}

# tgt_link and tgt_unlink add and remove one listener of a test subsystem.
# The stas case's re-point adds the new one first and removes the old one
# last: removing a listener ends its connections, and the host would then
# have no path to fall back on.
tgt_link() { tgt_rpc nvmf_subsystem_add_listener "$(tgt_listener "$1" "$2")"; }
tgt_unlink() { tgt_rpc nvmf_subsystem_remove_listener "$(tgt_listener "$1" "$2")"; }

# setup_target builds the stand-in target: the target role's dnv_tgt (the
# test build, with the controller node's start-up config), and per test
# subsystem a bdev_null namespace — no memory behind it: discovery
# correctness needs connectable targets, not durable data, so reads leave the
# transport's buffer as they find it and writes vanish — under the namespace
# uuid of the subsystem, a subsystem that admits any host, deliberately (if
# dnv-cdc ever leaked an entry to the wrong host, the connect would SUCCEED
# and the wrong-device assertion would catch it, instead of an access list
# masking the leak), and its listeners of the setup shape. ssD sits on two
# listeners, which gives one subsystem two paths on a host.
setup_target() {
	local ss n
	ls_tgt_start "$TGT_ROLE" || fail "the target's dnv_tgt did not start (above)"
	for ss in "${SS_NAMES[@]}"; do
		tgt_rpc bdev_null_create "{\"name\":\"$(tgt_bdev "$ss")\",\"num_blocks\":$TGT_NS_BLOCKS,\"block_size\":$TGT_BLOCK_SIZE,\"uuid\":\"${SS_UUID[$ss]}\"}"
		tgt_rpc nvmf_create_subsystem "{\"nqn\":\"$NQN_PREFIX:$ss\",\"allow_any_host\":true,\"serial_number\":\"DNVIT-$ss\",\"model_number\":\"dnv-it\"}"
		tgt_rpc nvmf_subsystem_add_ns "{\"nqn\":\"$NQN_PREFIX:$ss\",\"namespace\":{\"bdev_name\":\"$(tgt_bdev "$ss")\",\"uuid\":\"${SS_UUID[$ss]}\"}}"
		for n in ${SS_PORTS[$ss]}; do tgt_link "$ss" "$n"; done
	done
	log "  ok: ${#SS_NAMES[@]} test subsystems on $IP2, listeners" \
		"$TGT_PORT_BASE..$((TGT_PORT_BASE + 3))"
}

# ---------------------------------------------------------------------------
# Cleanup (Integration test plan, Cleanup)
# ---------------------------------------------------------------------------

# hosts_down takes the identities down, the first step of every cleanup:
# every nvme-stas daemon and stafd copy of the suite stopped, then everything
# else the host roles run, then every kernel controller of the suite's host
# NQNs disconnected, so that the hosts' reconnect loops die before their
# targets vanish; then nvme-cli's autoconnect rule override and its unit put
# back as the suite found them. Best effort: it goes on past a step that
# fails, and returns 1 then. Every step tolerates absence.
hosts_down() {
	local rc=0 hs names
	for hs in h1 h2; do
		names=$(ls_proc_list 2>/dev/null | awk -v r="${HROLE[$hs]}/" '
			index($2, r) == 1 {
				n = substr($2, length(r) + 1)
				if (n ~ /^(stafd|stacd|many-stafd[0-9]+)$/) print n
			}' | sort -u)
		# shellcheck disable=SC2086 # one name per word
		stop_names "${HROLE[$hs]}" TERM $names || rc=1
	done
	for hs in h1 h2; do
		ls_helper stop_all "${HDIR[$hs]}" tgt "$LS_STOP_S" >/dev/null || rc=1
	done
	UEV_NAME=()
	STAS_RUNNING=0
	ls_kh_disconnect >/dev/null || rc=1
	if [ "$HELPER_ON_LANE" = 1 ]; then
		hx udev_restore "$STATE_DIR" >/dev/null || rc=1
		hx unmask >/dev/null || rc=1
	fi
	return "$rc"
}

# ending is the run's last stage group, the cleanup of a passing run, which
# proves the suite leaves nothing: the hosts first, then the target emptied,
# then every program stopped, the target's dnv_tgt with exit status 0 and no
# sanitizer or failed-assert line in its log, then the crash scan of every
# log once more.
ending() {
	CASE=ending
	local left ss dir

	stage hosts "the hosts: nvme-stas stopped, every controller of the suite disconnected"
	hosts_down || fail "taking the hosts down failed (above)"
	left=$(ls_kh_ours) || fail "listing the suite's kernel controllers failed"
	[ -z "$left" ] || fail "kernel controllers of the suite are left: $left"
	log "  ok: no kernel controller of the suite's host NQNs is left"

	stage target "the test subsystems and their namespaces deleted: the target holds nothing"
	for ss in "${SS_NAMES[@]}"; do
		tgt_rpc nvmf_delete_subsystem "{\"nqn\":\"$NQN_PREFIX:$ss\"}"
		tgt_rpc bdev_null_delete "{\"name\":\"$(tgt_bdev "$ss")\"}"
	done
	ls_tgt_residue "$TGT_ROLE" || fail "the target's dnv_tgt still holds objects (above)"
	log "  ok: the target's dnv_tgt lists no bdev, no store, no subsystem, no controller"

	stage stop "every program stopped: the fleet, etcd, the target's dnv_tgt"
	for dir in "${CDC_DIRS[@]}" etcd; do
		ls_stop "$CP_ROLE" "$dir" >&2 || fail "$dir did not stop"
	done
	ls_tgts_stop || fail "the target's dnv_tgt did not stop cleanly (above)"
	ls_proc_residue '^$' || fail "a process of the suite still runs (above)"
	log "  ok: no process of the suite runs"

	panic_scan
}

# ---------------------------------------------------------------------------
# Diagnostics (Integration test plan, Cleanup)
# ---------------------------------------------------------------------------

banner() {
	log ""
	log "--- $* ---"
}

# diagnostics prints, on the failure path and while everything still runs,
# what the developer reads; the logs themselves are fetched once the exit
# handler has stopped every program. It never fails.
diagnostics() {
	local saved=$QUIET dir hs role ports_re n
	QUIET=1
	panic_dump
	log "failing stage: '$STAGE'   trace_id: $TRACE   cluster: $CID/$CID2"

	for dir in "${CDC_DIRS[@]}"; do
		banner "$dir: last 100 records, msg != \"etcd get\""
		recs "$dir" 'select(.msg != "etcd get")' 2>/dev/null | tail -n 100 >&2
	done

	banner "cdcctl list"
	ctl list >&2

	banner "the lane: sockets listening on the suite's ports"
	ports_re=$(printf '%s|' "${CP_PORTS[@]}" "${TGT_PORTS[@]}")
	lane_run ss -ltnH 2>/dev/null | grep -E ":(${ports_re%|}) " >&2

	banner "the target ($TGT_ROLE's dnv_tgt): its objects, then its subsystems"
	ls_tgt_listing "$TGT_ROLE" >&2
	ls_rpc "$TGT_ROLE" nvmf_get_subsystems >&2

	banner "the kernel's controllers of the suite's host NQNs"
	host_ctrls >&2

	for hs in h1 h2; do
		role=${HROLE[$hs]}
		if [ -n "${UEV_NAME[$hs]-}" ]; then
			banner "$hs: uevent capture ${UEV_NAME[$hs]} (last 120 lines)"
			lane_read "$(ls_log "$role" "${UEV_NAME[$hs]}")" | tail -n 120 >&2
		fi
		banner "$hs: the flood's sockets (established, close-wait)"
		flood_count "$hs" established >&2
		log ""
		flood_count "$hs" close-wait >&2
		log ""
		for n in stafd stacd many-stafd00; do
			banner "$hs: $n's log (last 60 lines)"
			lane_read "$(ls_log "$role" "$n")" | tail -n 60 >&2
		done
	done

	banner "the suite's processes (pid, role/name, folder, executable)"
	ls_proc_list >&2

	banner "the kernel log's nvme lines (last 60)"
	lxs bash -c 'dmesg | grep -i nvme | tail -n 60' >&2

	log ""
	log "the exit handler fetches every log of the run into $LANE_LOCAL;"
	log "the failing stage's records:"
	for dir in "${CDC_DIRS[@]}"; do
		log "  jq -c 'select(.trace_id==\"$TRACE\")' $LANE_LOCAL/$CP_ROLE/$dir.log"
	done
	QUIET=$saved
}

# on_exit is the run's exit handler, also on INT, TERM and HUP (lanelib.sh
# turns those into exits): the diagnostics of a failed run, while everything
# still runs; then the hosts taken down; then lanesuite.sh's handler, which
# stops the rest of the suite, checks that nothing of it is left, gives the
# hugepage pool back and fetches the logs. The run's signal contract
# (e2e_integtest.md, E2E6): a run that SIGTERM, SIGINT or SIGHUP stops before
# this handler exits non-zero and logs no PASS. Inside the handler fail
# reports and goes on, as the cleanup must reach its end.
on_exit() {
	local rc=$?
	set +e
	trap - EXIT
	trap '' INT TERM HUP PIPE
	printf '\n' >&2 2>/dev/null || exec >/dev/null 2>&1
	log() { echo "$*" >&2 || :; }
	fail() {
		log "  (in the exit handler) $*"
		return 1
	}
	if ((LS_ON_LANE && LANE_HELD)); then
		if [ "$rc" -ne 0 ] && [ "$CLEANUP_ONLY" -eq 0 ]; then
			log ""
			log "########## diagnostics (Integration test plan, Cleanup) ##########"
			diagnostics
		fi
		log ""
		log "=== the exit handler: the hosts first, then the rest of the suite"
		if ! hosts_down; then
			log "  the hosts were not all taken down (above)"
			[ "$rc" -ne 0 ] || rc=1
		fi
	fi
	log ""
	if [ "$rc" -eq 0 ]; then
		log "PASS"
	else
		log "the exit handler cleans the lane; failing stage '$STAGE'"
	fi
	(exit "$rc")
	ls_on_exit
}

# ---------------------------------------------------------------------------
# Preflight (Integration test plan, Topology)
# ---------------------------------------------------------------------------

need_local() {
	command -v "$1" >/dev/null 2>&1 || fail "missing: $1 on the driver"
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
		fail "missing: jq on the driver, and building gojq failed"
	log "driver json parser: $JQ (no system jq)"
}

# read_constants is how this shell reads a Go value instead of copying it. It
# runs workerctl LOCALLY, on the binary preflight_driver has just built:
# `constants` opens no etcd client and reads no key, so it wants no server, no
# etcd and no --cluster, and nothing of workerctl but this one subcommand is
# used by the cdc suite. A workerctl too old to carry it exits 2 on `unknown
# subcommand`, which is one thing the fail below reports; the other is the
# driver itself, since the binary it runs is built GOOS=linux GOARCH=amd64
# (see preflight_driver) and will not exec on a driver that is not a
# linux/amd64 host.
read_constants() {
	local json tmo_ms
	json=$("$WORKERCTL_BIN" constants) ||
		fail "\`workerctl constants\` failed: this suite reads" \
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

# constant_of prints one value of `workerctl constants` and fails unless it
# is a number.
constant_of() { # <json> <Go identifier>
	local value
	value=$(jq_of "$1" ".$2")
	case "$value" in
	'' | *[!0-9]*)
		fail "workerctl constants: $2 is '$value' in $1"
		;;
	esac
	printf '%s' "$value"
}

# preflight_driver builds everything the lane runs before the lane is taken
# (no build while a suite holds it): dnv-cdc and cdcctl for the lane
# (lanesuite.sh's ls_build_go: static), workerctl for this machine, the
# pinned etcd, and the lane-side helper.
preflight_driver() {
	STAGE="preflight (driver)"
	log "=== preflight: driver"
	local tool
	for tool in go ssh rsync python3 curl tar sha256sum flock awk sed base64; do
		need_local "$tool"
	done
	resolve_jq
	fetch_etcd
	ls_build_go dnv-cdc ./cmd/dnv-cdc || fail "building dnv-cdc failed"
	ls_build_go cdcctl ./integtest/cdcctl || fail "building cdcctl failed"
	# workerctl is built for `constants` alone and is NOT shipped by this
	# suite. It is built with the same CGO/GOOS/GOARCH as the worker and
	# gateway suites build it, so that the binary left in the shared
	# integtest/bin is the one they would have put there.
	log "  building integtest/bin/workerctl"
	(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
		go build -o "$WORKERCTL_BIN" ./integtest/workerctl >&2) ||
		fail "building workerctl failed"
	read_constants
	ls_add_file "$ETCD_CACHE_DIR/$ETCD_DIST/etcd" etcd ||
		fail "no etcd binary in $ETCD_CACHE_DIR/$ETCD_DIST"
	write_lane_helper "$LANE_LOCAL/cdc_lane.sh"
	bash -n "$LANE_LOCAL/cdc_lane.sh" || fail "cdc_lane.sh is malformed"
	log "preflight (driver) ok"
}

# ports_free fails when a port of the suite already listens on the lane, on
# any address: the build host shares the lane's network.
ports_free() { # <port…>
	local listening port
	listening=$(lane_run ss -ltnH | awk '{ print $4 }' | sed 's/.*://' |
		sort -u) || fail "listing the listening ports on the lane failed"
	for port in "$@"; do
		if printf '%s\n' "$listening" | grep -qx "$port"; then
			fail "port $port is already listening on the lane"
		fi
	done
}

# preflight_lane runs once the lane is the suite's: the tools of the host
# side, nvme-tcp (loaded when it is not; never unloaded, the module is the
# build host's too), nvme-stas (installed when it is not: the ONE step that
# needs outbound network, and the package stays installed), the ports, and
# the crash scan proved on sample logs.
preflight_lane() {
	STAGE="preflight (lane)"
	log "=== preflight: the lane"
	local version

	lxs bash -c 'rc=0; for t in nvme udevadm ss unshare mount findmnt busctl systemctl dd timeout xargs sha256sum mkfifo; do command -v "$t" > /dev/null || { echo "missing on the lane: $t"; rc=1; }; done; for f in /usr/bin/dbus-daemon /usr/bin/python3; do [ -x "$f" ] || { echo "missing on the lane: $f"; rc=1; }; done; exit "$rc"' ||
		fail "a tool is missing on the lane (above)"

	lxs bash -c 'modprobe nvme-tcp 2> /dev/null; [ -e /dev/nvme-fabrics ]' ||
		fail "nvme-tcp is not loaded on the lane (no /dev/nvme-fabrics), and modprobe did not load it"
	version=$(lx nvme version 2>/dev/null | head -n 1) ||
		fail "nvme-cli is missing on the lane"
	log "  nvme-cli: $version; native multipath:" \
		"$(lane_run cat /sys/module/nvme_core/parameters/multipath 2>/dev/null || echo unknown)"

	if ! lxs bash -c 'command -v stafd' >/dev/null 2>&1; then
		log "  installing nvme-stas on the lane"
		lxs env DEBIAN_FRONTEND=noninteractive apt-get install -y nvme-stas >&2 ||
			fail "installing nvme-stas on the lane failed"
	fi
	STAFD_BIN=$(lxs bash -c 'command -v stafd') || fail "stafd is missing on the lane"
	STACD_BIN=$(lxs bash -c 'command -v stacd') || fail "stacd is missing on the lane"
	lxs bash -c 'command -v stafctl' >/dev/null || fail "stafctl is missing on the lane"
	version=$(lxs bash -c 'stafd --version 2>&1 | head -n 1') ||
		fail "stafd is not runnable on the lane"
	log "  nvme-stas: $version ($STAFD_BIN, $STACD_BIN)"
	# The stafd.conf/stacd.conf keys cdc_lane.sh writes are pinned for the 2.x
	# line; assert the major so a 1.x lane fails here rather than silently
	# never connecting.
	case "$version" in
	*" 2."*) ;;
	*) fail "nvme-stas $version is not the pinned 2.x line" ;;
	esac
	lxs test -d /etc/stas || fail "the lane has no /etc/stas to mount an identity over"

	ports_free "${CP_PORTS[@]}" "${TGT_PORTS[@]}"
	panic_plant
	log "preflight (lane) ok"
}

# ---------------------------------------------------------------------------
# Setup (Integration test plan, Topology)
# ---------------------------------------------------------------------------

etcd_reachable() {
	lane_run "$LS_BIN/cdcctl" --etcd "$IP1:$ETCD_CLIENT_PORT" ping \
		>/dev/null 2>&1
}

setup() {
	CASE=setup
	local pid out hostsel

	stage etcd "start etcd on $IP1 and wait for a cdcctl ping"
	ls_mkdir "$CP_ROLE" etcd --user || fail "making etcd's folder failed"
	ls_mkdir "$CP_ROLE" ctl --user || fail "making cdcctl's folder failed"
	pid=$(ls_start "$CP_ROLE" etcd --user -- "$LS_BIN/etcd" --name dnv-cdc-it \
		--data-dir "$CP_DIR/etcd/data" \
		--listen-client-urls "http://$IP1:$ETCD_CLIENT_PORT" \
		--advertise-client-urls "http://$IP1:$ETCD_CLIENT_PORT" \
		--listen-peer-urls "http://$IP1:$ETCD_PEER_PORT" \
		--initial-advertise-peer-urls "http://$IP1:$ETCD_PEER_PORT" \
		--initial-cluster "dnv-cdc-it=http://$IP1:$ETCD_PEER_PORT" \
		--initial-cluster-token dnv-cdc-it \
		--max-txn-ops="$ETCD_MAX_TXN_OPS" \
		--max-request-bytes="$ETCD_MAX_REQUEST_BYTES") ||
		fail "starting etcd failed (above)"
	log "  etcd started, pid $pid"
	CID=0x1 # any cluster: ping does not use it
	wait_until "$WAIT_SHORT" "etcd to answer a cdcctl ping" etcd_reachable

	stage target "the stand-in target: $TGT_ROLE's dnv_tgt with the test subsystems"
	setup_target

	stage hosts "mask nvme-cli's autoconnect; the identities"
	# The verb answers `masked` only when both units read back masked;
	# otherwise it prints the two states it found, which fail here.
	out=$(hx mask) || fail "masking nvmf-connect on the lane failed"
	assert_eq "$out" masked \
		"masking nvmf-connect@.service and nvmf-connect.target"
	for hostsel in h1 h2; do
		log "  $hostsel: ${HNQN[$hostsel]}, host id ${HID[$hostsel]}," \
			"from ${HADDR[$hostsel]}"
	done
	log "  ghost: $GHOST_NQN, host id $GHOST_ID, from ${HADDR[h1]}"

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
	lxs bash -c 'for f; do : > "$f"; done' truncate_logs \
		"$(cpath cdc0)" "$(cpath cdc1)" "$(cpath cdc2)" "$(cpath cdc3)" ||
		fail "emptying the cdc logs failed"
}

# case_reset gives each case a pristine fleet, an empty {p} cdc prefix, its own
# cluster ids and two identities with no test connections left. The order
# matters: the fleet is stopped BEFORE the wipe, so no instance ever observes
# a half-erased matrix.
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
			# them down a second time behind its back would leave the
			# identity without them until stafd's next retry, most often a
			# minute later (Controller._on_ctrl_removed in nvme-stas
			# 2.4.1), and the case would miss that cdc's AENs until then.
			host_wipe_data "$hostsel"
		else
			host_wipe "$hostsel"
		fi
	done
}

# ---------------------------------------------------------------------------
# Shared case helpers
# ---------------------------------------------------------------------------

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
	stage put "put ssA: cluster $CID, shard ${E_SHARD[ssa]}, H1 only, listener 1"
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
		fail "cdc0 logged a view change with no active host: [$views]"
	log "  ok: cdc0 has no 'view changed' record"

	stage connect "h1 connect-all through cdc0, then read the namespace"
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
	assert_eq "$ids" "$TGT_PORT_BASE" "h1: ssA path trsvcid"
	read_block h1 ssa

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
			fail "cdc$i / ghost: the log is not the record of the cdc itself alone"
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

	stage twopaths "ssD renders TWO records, one per listener"
	local svcids
	svcids=$(disc_raw h2 2 2>/dev/null | json_or_empty | "$JQ" -r \
		--arg n "$NQN_PREFIX:ssd" \
		'[.records[]? | select(.subnqn == $n) | .trsvcid] | sort | .[]')
	assert_eq "$svcids" "$(printf '%d\n%d' $((TGT_PORT_BASE)) \
		$((TGT_PORT_BASE + 1)))" "ssD trsvcids at cdc2"

	stage connect "both identities connect-all against all four instances"
	local ss
	for i in 0 1 2 3; do
		connect_all h1 "$i" >/dev/null
		connect_all h2 "$i" >/dev/null
	done
	# Await every expected controller (Integration test plan, What a pass
	# means) rather than sampling once: connect-all may return before the
	# kernel holds every one live.
	for ss in ssb ssd sse; do wait_dev h1 "$ss"; done
	for ss in ssc ssd ssf; do wait_dev h2 "$ss"; done
	# The absences are checked only after the presences AND a settle, so a
	# controller that was merely slow cannot read as one that was filtered.
	# ssA names no host, so no discovery log offers it and neither identity
	# connects it.
	sleep "$SETTLE"
	assert_no_dev h1 "h1 has neither of H2's, nor ssA" ssa ssc ssf
	assert_no_dev h2 "h2 has neither of H1's, nor ssA" ssa ssb sse

	stage multipath "ssD shows two paths of h2: one subsystem, two listeners"
	svcids=$(subsys_trsvcids h2 ssd)
	assert_eq "$svcids" "$(printf '%d\n%d' $((TGT_PORT_BASE)) \
		$((TGT_PORT_BASE + 1)))" "h2: ssD path trsvcids"

	stage disconnect "disconnect every test subsystem of both identities"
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
		fail "case lowlevel needs the identities' nvme-stas stopped"

	stage put "put ssA (no host, listener 1) and ssB (H1, listener 2)"
	put_entry ssa "1"
	put_entry ssb "2" "$H1NQN"
	wait_until "$WAIT_SHORT" "cdc0 to apply both entries" cdc_applied_ge cdc0 2

	stage persist "open one persistent discovery connection per identity to cdc0"
	disc_persist h1 0
	disc_persist h2 0
	local devx devy
	devx=$(disc_ctrl_name h1 0)
	devy=$(disc_ctrl_name h2 0)
	[ -n "$devx" ] || fail "h1 has no persistent discovery controller to cdc0"
	[ -n "$devy" ] || fail "h2 has no persistent discovery controller to cdc0"
	log "  h1 -> $devx, h2 -> $devy"

	local g1 g2
	g1=$(disc_dev_genctr h1 "$devx")
	g2=$(disc_dev_genctr h2 "$devy")
	# cdc0 holds ssA, which names no host, so neither baseline lists it
	# (DS4), and h2's holds no subsystem record.
	assert_dev_disc h1 "$devx" "h1 baseline" ssb:2
	assert_dev_disc h2 "$devy" "h2 baseline"
	log "  baseline genctr: h1 $g1, h2 $g2"

	stage capture "start the uevent captures of both identities"
	uevents_start h1
	uevents_start h2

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

	stage nohost "delete ssA, which names no host: neither identity is impacted"
	# The DS6 negative of DS4's empty list: ssA was in neither identity's
	# view, so its delete is not an AEN, not a GENCTR move and not a `view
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

	stage delete "delete ssB, which names both identities: both lose it"
	# A loss by delete on both identities at once, which also proves both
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
	ctrl_live h1 "$devx" || fail "h1: $devx died during the keep-alive window"
	ctrl_live h2 "$devy" || fail "h2: $devy died during the keep-alive window"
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
	lxs nvme disconnect -d "$devx" >/dev/null || true
	lxs nvme disconnect -d "$devy" >/dev/null || true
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

# FLOOD_SH is the flood's process, a process of the flooding identity's role:
# it opens every socket through bash's /dev/tcp, so the flood needs no
# netcat of any flavour, then waits, for ten minutes at most, in a read on a
# FIFO it holds both ends of, so no other process ever shares a socket. It
# never execs sleep: uutils coreutils can be one binary that picks the
# utility by the name it is run under. The flood never reads a socket and
# never closes one, so a socket the instance has closed stays in CLOSE-WAIT,
# which is how the suite counts the connections the instance ended. $1 and
# $2 are the instance's address and port, $3 the count, $4 the role's folder,
# where cdc_lane.sh's flood_prep made the FIFO.
FLOOD_SH='ulimit -n $(($3 + 64)) 2>/dev/null || true
for ((i = 0; i < $3; i++)); do
	exec {fd}<>"/dev/tcp/$1/$2" || exit 1
done
exec {hold}<>"$4/flood.fifo" || exit 1
echo "$3" > "$4/flood.opened"
read -r -t 600 -u "$hold" _ || true'

# flood_start opens the flood's idle connections from one identity's role to
# one instance, and fails unless the flood reports every one of them open.
flood_start() { # <h1|h2> <instance> <n>
	local out dir=${HDIR[$1]}
	hx flood_prep "$dir" >/dev/null || fail "$1: preparing the flood failed"
	ls_start "${HROLE[$1]}" flood -- bash -c "$FLOOD_SH" flood "$IP1" \
		"$(cdc_port "$2")" "$3" "$dir" >/dev/null ||
		fail "$1: starting the flood failed"
	out=$(hx flood_wait "$dir" 10) ||
		fail "$1: opening $3 idle connections to cdc$2 failed"
	assert_eq "$out" "$3" "$1: idle connections the flood opened to cdc$2"
	log "  ok: $1 holds $3 idle connections to cdc$2"
}

flood_stop() { # <h1|h2>
	ls_stop "${HROLE[$1]}" flood KILL 10 >/dev/null || true
}

# flood_count is how many of an identity's flood sockets are in one TCP
# state: `established` while the instance has not closed them, accepted or
# still in its accept queue, and `close-wait` once it has. No flood that runs
# is a count of 0; a read that fails or prints no number fails, because 0 is
# an answer this case asserts.
flood_count() { # <h1|h2> <tcp state>
	local pid out
	pid=$(ls_pid "${HROLE[$1]}" flood 2>/dev/null) || {
		printf 0
		return 0
	}
	out=$(hx flood_count "$pid" "$2") ||
		fail "$1: counting the flood's $2 sockets failed"
	case "$out" in
	'' | *[!0-9]*) fail "$1: the flood's $2 count reads '$out'" ;;
	esac
	printf '%s' "$out"
}

flood_count_is() { # <h1|h2> <tcp state> <n>
	local got
	got=$(flood_count "$1" "$2") ||
		fail "$1: counting the flood's $2 sockets failed"
	[ "$got" = "$3" ]
}

# listen_queue prints one instance's listening socket as "<queued>
# <backlog>". For a LISTEN socket, ss's Recv-Q is the accept queue — the
# connections the kernel has completed and the instance has not accepted —
# and its Send-Q is the backlog that queue may grow to. Both are read from the
# end of the line, which works with a State column and without one. A read
# that fails, or finds no listener, fails.
listen_queue() { # <instance>
	local out
	out=$(lane_run ss -ltnH "sport = :$(cdc_port "$1")" |
		awk '{ print $(NF-3), $(NF-2) }') ||
		fail "reading cdc$1's listening socket on the lane failed"
	[[ "$out" =~ ^[0-9]+\ [0-9]+$ ]] ||
		fail "cdc$1's listening socket reads '$out', want '<queued> <backlog>'"
	printf '%s' "$out"
}

accept_queue_is() { # <instance> <n>
	local q
	q=$(listen_queue "$1") || fail "reading cdc$1's accept queue failed"
	[ "${q%% *}" = "$2" ]
}

disconnected_ge() { # <dir> <hostnqn> <n>
	local n
	n=$(count_recs "$1" \
		'select(.msg == "host disconnected" and .hostnqn == $h)' \
		--arg h "$2") || fail "reading $1's cdc log failed"
	[ "$n" -ge "$3" ]
}

# case_flood is the pending cap and the pre-Connect deadline of cdc.md NP1
# and NP10 against a real kernel. h2's role opens twice the cap and
# FLOOD_EXTRA more idle connections to cdc0, which never send a byte, while
# h1 holds a persistent discovery connection made before them. The case
# judges accepting by kernel socket state — cdc0's accept queue and the
# flood's sockets that cdc0 has closed, in CLOSE-WAIT — never by a cdc
# record, since a pending connection logs none (NP13), and never by a timing
# window. It does not discover during the flood: such a discover waits behind
# the flood in the accept queue, and whether it fails is the host kernel's
# own ICResp timeout, not the service.
case_flood() {
	[ "$STAS_RUNNING" = 0 ] ||
		fail "case flood needs the identities' nvme-stas stopped"
	local total=$((2 * CDC_PENDING_CAP + FLOOD_EXTRA))
	local queued=$((total - CDC_PENDING_CAP))

	stage put "put ssB (H1, listener 2) and ssX (H2, listener 4)"
	put_entry ssb "2" "$H1NQN"
	put_entry ssx "4" "$H2NQN"
	wait_until "$WAIT_SHORT" "cdc0 to apply both entries" cdc_applied_ge cdc0 2

	stage persist "open h1's persistent discovery connection to cdc0"
	disc_persist h1 0
	local devx
	devx=$(disc_ctrl_name h1 0)
	[ -n "$devx" ] || fail "h1 has no persistent discovery controller to cdc0"
	log "  h1 -> $devx"
	assert_dev_disc h1 "$devx" "h1 before the flood" ssb:2
	uevents_start h1

	stage flood "h2 opens $total idle connections to cdc0"
	local q
	q=$(listen_queue 0)
	[ "${q##* }" -ge "$queued" ] ||
		fail "cdc0's listen backlog is ${q##* }, below the $queued" \
			"connections the flood leaves in it (net.core.somaxconn on the lane)"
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
		fail "cdc0's accept queue emptied before the served stage ended," \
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
		fail "cdc0's accept queue left $FLOOD_EXTRA before the second wave's" \
			"deadline"
	log "  ok: the first $CDC_PENDING_CAP ended and cdc0 accepted the next" \
		"$CDC_PENDING_CAP"

	stage drained "every flood connection ends at its deadline, h1 still live"
	wait_until "$((2 * CDC_PENDING_TMO_S + WAIT_SHORT))" \
		"all $total flood sockets closed by cdc0" \
		flood_count_is h2 close-wait "$total"
	accept_queue_is 0 0 ||
		fail "cdc0's accept queue is not empty with every flood socket closed"
	ctrl_live h1 "$devx" || fail "h1: $devx died during the flood"
	log "  ok: all $total ended; $devx is live"

	stage discover "a new discover of h2 is answered once the flood is gone"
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
	lxs nvme disconnect -d "$devx" >/dev/null || true
	# Waited by h1's hostnqn, not by a count of `closed` records: the record
	# of h2's one-shot discover above may still be on its way.
	wait_until "$WAIT_SHORT" "cdc0 to log h1's disconnect" \
		disconnected_ge cdc0 "$H1NQN" 1
}

# ---------------------------------------------------------------------------
# Case N — manyhosts (Integration test plan, Cases), stas stopped
# ---------------------------------------------------------------------------

# many_copies is the number of stafd copies of both identities' roles
# together. A copy is numbered g: h1's are 0 to MANY_PER_HOST - 1, h2's the
# next MANY_PER_HOST.
many_copies() { printf '%d' $((2 * MANY_PER_HOST)); }

# many_range prints the copy numbers from <from> up to <to> - 1, every
# <step>-th one.
many_range() { # <from> <to> [step]
	local g out=""
	for ((g = $1; g < $2; g += ${3-1})); do out+="$g "; done
	printf '%s' "${out% }"
}

# many_prefix: the host NQNs of an identity's role's copies start with it.
many_prefix() { printf '%s%s.many' "$LS_NQN_PREFIX" "${HROLE[$1]}"; }

# many_names prints the process names of the copies of one kind (bus or
# stafd), one word each; many_dirs the copies' folders of an identity's role.
many_names() { # <bus|stafd>
	local k
	for ((k = 0; k < MANY_PER_HOST; k++)); do printf 'many-%s%02d ' "$1" "$k"; done
}

many_dirs() { # <h1|h2>
	local k
	for ((k = 0; k < MANY_PER_HOST; k++)); do
		printf '%s/many/i%02d ' "${HDIR[$1]}" "$k"
	done
}

# many_start starts the copies of an identity's role, each a host of its own
# and sharing nothing with the others or with the lane's own nvme-stas: copy
# k of h1 is copy number g = k, of h2 g = MANY_PER_HOST + k, under host NQN
# MANY_NQN[g] and host id MANY_ID[g]; its folder holds its sys.conf and its
# stafd.conf, which lists the four instances (cdc_lane.sh's many_conf); its
# bus is a dbus-daemon of its own, process many-busNN of the role, as stafd
# takes a fixed well-known name on its bus and a second owner dies at start;
# the copy, process many-stafdNN, runs in a mount namespace of its own with
# its identity over /etc/stas (STAS_EXEC) and a runtime directory of its own,
# as stafd keeps its last known controllers there and a shared one makes one
# copy adopt another's controller and delete it. Ready is each copy owning
# its name on its own bus: a copy that died at start never does.
many_start() { # <h1|h2>
	local hs=$1 role=${HROLE[$1]} root="${HDIR[$1]}/many" v k g nn dir args=()
	v=${hs#h}
	for ((k = 0; k < MANY_PER_HOST; k++)); do
		g=$(((v - 1) * MANY_PER_HOST + k))
		args+=("${MANY_NQN[g]}" "${MANY_ID[g]}")
	done
	hx many_conf "$root" "${HADDR[$hs]}" "$IP1" "$(fleet_ports)" "${args[@]}" \
		>/dev/null || fail "$hs: writing the stafd copies' folders failed"
	for ((k = 0; k < MANY_PER_HOST; k++)); do
		nn=$(printf '%02d' "$k")
		ls_start "$role" "many-bus$nn" -- /usr/bin/dbus-daemon \
			--config-file="$root/i$nn/dbus.conf" --nofork >/dev/null ||
			fail "$hs: starting the bus of copy $nn failed"
	done
	# shellcheck disable=SC2046 # one folder per word
	hx bus_wait 30 - $(many_dirs "$hs") ||
		fail "$hs: the copies' buses did not come up"
	for ((k = 0; k < MANY_PER_HOST; k++)); do
		nn=$(printf '%02d' "$k")
		dir="$root/i$nn"
		ls_start "$role" "many-stafd$nn" \
			--env "DBUS_SYSTEM_BUS_ADDRESS=unix:path=$dir/bus.sock" \
			--env "RUNTIME_DIRECTORY=$dir/run" -- \
			unshare --mount --propagation private bash -c "$STAS_EXEC" \
			"many-stafd$nn" "$dir" "$STAFD_BIN" stafd >/dev/null ||
			fail "$hs: starting stafd copy $nn failed"
	done
	# shellcheck disable=SC2046 # one folder per word
	hx bus_wait 60 org.nvmexpress.staf $(many_dirs "$hs") ||
		fail "$hs: a stafd copy never took its name on its bus"
}

# many_stop stops the copies of an identity's role before their buses, so
# that each copy's own stop is clean, and only then disconnects the
# discovery controllers under the copies' identities, and only those: with
# persistent connections on they outlive their copy, and a copy still running
# would connect again. Every step tolerates absence.
many_stop() { # <h1|h2>
	local rc=0
	# shellcheck disable=SC2046 # one name per word
	stop_names "${HROLE[$1]}" TERM $(many_names stafd) || rc=1
	hx wipe_prefix "$LS_NQN_PREFIX" "$(many_prefix "$1")" >/dev/null || rc=1
	# shellcheck disable=SC2046 # one name per word
	stop_names "${HROLE[$1]}" TERM $(many_names bus) || rc=1
	lxs rm -rf "${HDIR[$1]}/many" || rc=1
	return "$rc"
}

# many_state is the record the case compares before and after itself, for an
# identity's role: cdc_lane.sh's many_state, and the role's processes of the
# case by name.
many_state() { # <h1|h2>
	local procs
	hx many_state "${HDIR[$1]}/many" "$LS_NQN_PREFIX" || return 1
	procs=$(ls_proc_list) || return 1
	printf '%s\n' "$procs" |
		awk -v r="${HROLE[$1]}/many-" 'index($2, r) == 1 { print "proc: " $2 }' |
		sort
}

# many_entry names an entry the first time, which fixes its sp and ss ids
# and so its key, and sets its shard code, its listeners in tr-conf order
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
# plan, The driver, `cdcctl`) and checks what it says it wrote. The file goes
# to the run folder first, as cdcctl reads it on its stdin there; the
# driver's etcd records, one per key, go to a log of the control-plane role
# rather than into this transcript.
many_batch() { # <file> <puts> <deletes>
	local out
	lane_copy "$LANE_DIR" "$1" || fail "copying the batch to the lane failed"
	out=$(lane_run bash -c 'f=$1 l=$2; shift 2; exec "$@" < "$f" 2>> "$l"' \
		many_batch "$LANE_DIR/${1##*/}" "$CP_DIR/ctl/batch.log" \
		"$LS_BIN/cdcctl" --etcd "$IP1:$ETCD_CLIENT_PORT" --cluster "$CID" \
		--trace-id "$TRACE" batch) ||
		fail "cdcctl batch failed; its records are in $CP_DIR/ctl/batch.log on the lane"
	assert_eq "$(jq_of "$out" .put)" "$2" "entries the batch put"
	assert_eq "$(jq_of "$out" .deleted)" "$3" "entries the batch deleted"
	log "  ok: one transaction put $2 and deleted $3 entries"
}

# many_want_dump prints what many_dump must print for an identity's role
# with the entries of ME_LIVE in etcd: each copy's four discovery
# controllers, connected, and on each controller the record of the cdc
# itself, naming that instance's address and port (DS12), and one record per
# transport (DS3) of every live entry in that instance's range (DS2) that
# names the copy (DS4).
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
						"$((TGT_PORT_BASE + p - 1))"
				done
			done
		done
	done | LC_ALL=C sort
}

# many_want_ctrls prints what many_read's ctrls must print for an
# identity's role: four live discovery controllers per copy, one to each
# instance, each under the copy's own host NQN and host id.
many_want_ctrls() { # <1|2>
	local v=$1 k g c
	for ((k = 0; k < MANY_PER_HOST; k++)); do
		g=$(((v - 1) * MANY_PER_HOST + k))
		for c in 0 1 2 3; do
			echo "${MANY_NQN[$g]} ${MANY_ID[$g]} $(cdc_port "$c") live"
		done
	done | LC_ALL=C sort
}

# many_read runs one read for an identity's role and sorts its answer into a
# file, the complaints beside it: ctrls, the kernel's discovery controllers
# to the fleet under the copies' host NQNs ("<host NQN> <host id> <trsvcid>
# <state>"); dump, cdc_lane.sh's many_dump. Its status is the read's: a role
# whose copies did not all answer is a failed read, never a log with no
# subsystem record.
many_read() { # <h1|h2> <ctrls|dump> <out file>
	local all
	case "$2" in
	ctrls)
		all=$(host_ctrls 2>"$3.err") || return 1
		ctrl_select "$all" - "$DISC_NQN" "$IP1" - - |
			awk -v p="$(many_prefix "$1")" \
				'index($3, p) == 1 { print $3, $4, $7, $2 }' |
			LC_ALL=C sort >"$3"
		;;
	dump)
		hx many_dump "${HDIR[$1]}/many" 2>"$3.err" | LC_ALL=C sort >"$3"
		;;
	*) return 1 ;;
	esac
}

# many_poll reads both roles at once and answers whether both match.
many_poll() { # <ctrls|dump> <want h1> <want h2>
	local rc1=0 rc2=0 p1 p2
	many_read h1 "$1" "$WORK_LOCAL/many.got.h1" &
	p1=$!
	many_read h2 "$1" "$WORK_LOCAL/many.got.h2" &
	p2=$!
	wait "$p1" || rc1=$?
	wait "$p2" || rc2=$?
	[ "$rc1" = 0 ] && [ "$rc2" = 0 ] || return 1
	cmp -s "$2" "$WORK_LOCAL/many.got.h1" &&
		cmp -s "$3" "$WORK_LOCAL/many.got.h2"
}

# wait_many is wait_until for many_poll, which on a timeout shows how the
# last answers differ from the wanted ones.
wait_many() { # <ctrls|dump> <label> <want h1> <want h2>
	local deadline=$((SECONDS + WAIT_MANY)) saved=$QUIET hostsel want
	QUIET=1
	until many_poll "$1" "$3" "$4"; do
		if [ "$SECONDS" -ge "$deadline" ]; then
			QUIET=$saved
			for hostsel in h1 h2; do
				want=$3
				[ "$hostsel" = h1 ] || want=$4
				log "  $hostsel: wanted vs got, the first 40 lines of the diff:"
				diff "$want" "$WORK_LOCAL/many.got.$hostsel" |
					head -n 40 >&2 || true
				head -n 10 "$WORK_LOCAL/many.got.$hostsel.err" >&2 || true
			done
			fail "timed out after ${WAIT_MANY}s waiting for: $2"
		fi
		sleep 1
	done
	QUIET=$saved
	log "  ok: $2"
}

# wait_many_logs waits until every copy's log of both roles is what ME_LIVE
# makes it.
wait_many_logs() { # <label>
	many_want_dump 1 >"$WORK_LOCAL/many.want.h1"
	many_want_dump 2 >"$WORK_LOCAL/many.want.h2"
	wait_many dump "$1" \
		"$WORK_LOCAL/many.want.h1" "$WORK_LOCAL/many.want.h2"
}

# many_cdc_saw_exactly answers whether one instance's `host connected`
# records name exactly the case's copies. One name more is a copy that
# connected under another identity.
many_cdc_saw_exactly() { # <dir>
	local got
	got=$(connected_hosts "$1") || return 1
	[ "$got" = "$(printf '%s\n' "${MANY_NQN[@]}" | sort -u)" ]
}

# case_manyhosts runs many real nvme-stas hosts against the fleet: for each
# identity's role, MANY_PER_HOST stafd copies, each its own host with its own
# host NQN, host id, bus and runtime directory, all listing the four
# instances. Every change of the entries is one `cdcctl batch`, one
# transaction, and after each one every copy's own log, read over its own
# bus, must be the records of the entries in its instance's range that name
# it. Only stafd runs: the entries need no subsystem behind them, and the
# stas case covers stacd. The case leaves the lane as it found it, which it
# proves by a state record taken before and after.
case_manyhosts() {
	[ "$STAS_RUNNING" = 0 ] ||
		fail "case manyhosts needs the identities' nvme-stas stopped"
	local copies hostsel avail need g v k j name lo hi ports_j batch dir left=0
	copies=$(many_copies)
	batch="$WORK_LOCAL/many.batch"
	MANY_NQN=()
	MANY_ID=()
	ME_SHARD=() ME_SP=() ME_SS=() ME_TRS=() ME_ALLOW=() ME_LIVE=()
	ME_NAMES=()

	stage room "the lane has the memory for $copies copies"
	need=$((copies * MANY_COPY_MIB + MANY_SPARE_MIB))
	avail=$(lx awk '/^MemAvailable:/ { print int($2 / 1024) }' /proc/meminfo) ||
		fail "reading MemAvailable on the lane failed"
	assert_ge "$avail" "$need" "the lane's MemAvailable in MiB"

	stage before "record each identity's state before the case"
	for hostsel in h1 h2; do
		many_state "$hostsel" >"$WORK_LOCAL/many.before.$hostsel" ||
			fail "$hostsel: recording the state failed"
	done

	stage base "one batch puts the two entries every copy sees, one per range"
	for ((g = 0; g < copies; g++)); do
		v=$((g / MANY_PER_HOST + 1))
		k=$((g % MANY_PER_HOST))
		MANY_NQN[g]=$(ls_host_nqn "${HROLE[h$v]}" "$(printf 'many%02d' "$k")") ||
			fail "naming copy $g's host NQN failed"
		MANY_ID[g]=$(ls_host_id "${MANY_NQN[g]}")
	done
	assert_eq "$(printf '%s\n' "${MANY_ID[@]}" | sort -u | wc -l | tr -d ' ')" \
		"$copies" "distinct host ids of the copies"
	many_entry base-lo 7f "1" "$(many_range 0 "$copies")"
	many_entry base-hi 80 "2" "$(many_range 0 "$copies")"
	: >"$batch"
	for name in base-lo base-hi; do
		many_put_line "$name" >>"$batch"
		ME_LIVE[$name]=1
	done
	many_batch "$batch" 2 0
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_SHORT" "$dir to apply the entry of its range" \
			cdc_applied_ge "$dir" 1
	done

	stage start "start $MANY_PER_HOST stafd copies for each identity's role"
	hx udev_save "$STATE_DIR" >/dev/null ||
		fail "saving nvme-cli's autoconnect rule override failed"
	many_start h1
	many_start h2
	log "  ok: $copies copies own their bus names"

	stage converge "four live discovery connections per copy, then the base log"
	many_want_ctrls 1 >"$WORK_LOCAL/many.ctrls.h1"
	many_want_ctrls 2 >"$WORK_LOCAL/many.ctrls.h2"
	wait_many ctrls \
		"every copy's four discovery controllers live under its own identity" \
		"$WORK_LOCAL/many.ctrls.h1" "$WORK_LOCAL/many.ctrls.h2"
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_MANY" "$dir: connections from exactly the $copies copies" \
			many_cdc_saw_exactly "$dir"
	done
	log "  ok: every instance saw exactly the $copies copies"
	wait_many_logs "every copy reads the two base entries"

	stage add "one batch adds each copy's own entries and one entry per role"
	# Per copy, MANY_OWN entries in each range, the first of each on two
	# listeners, so that it renders two records (DS3); one entry for every
	# copy of h1 in the high range and one for every copy of h2 in the low
	# range. Shard codes 7f and 80 stay the base entries' own.
	: >"$batch"
	for ((g = 0; g < copies; g++)); do
		for ((j = 0; j < MANY_OWN; j++)); do
			ports_j="$((1 + (g + j) % 4))"
			[ "$j" != 0 ] || ports_j="1 2"
			lo=$(printf '%02x' $(((g * MANY_OWN + j) % 0x7f)))
			hi=$(printf '%02x' $((0x81 + (g * MANY_OWN + j) % 0x7f)))
			name=$(printf 'own-%02d-lo-%d' "$g" "$j")
			many_entry "$name" "$lo" "$ports_j" "$g"
			many_put_line "$name" >>"$batch"
			ME_LIVE[$name]=1
			name=$(printf 'own-%02d-hi-%d' "$g" "$j")
			many_entry "$name" "$hi" "$ports_j" "$g"
			many_put_line "$name" >>"$batch"
			ME_LIVE[$name]=1
		done
	done
	many_entry h1-hi c0 "3" "$(many_range 0 "$MANY_PER_HOST")"
	many_entry h2-lo 40 "4" "$(many_range "$MANY_PER_HOST" "$copies")"
	for name in h1-hi h2-lo; do
		many_put_line "$name" >>"$batch"
		ME_LIVE[$name]=1
	done
	many_batch "$batch" $((copies * MANY_OWN * 2 + 2)) 0
	wait_many_logs "every copy reads its own entries and its role's"

	stage remove "one batch removes, moves and narrows entries"
	# Every copy loses its last high entry and hands its second low entry to
	# the next copy, the last of h1's to h2's first and the last of h2's to
	# h1's first; h1's entry narrows to every other copy of h1; the low base
	# entry goes. Every copy's view moves in both ranges.
	: >"$batch"
	for ((g = 0; g < copies; g++)); do
		name=$(printf 'own-%02d-hi-%d' "$g" $((MANY_OWN - 1)))
		many_del_line "$name" >>"$batch"
		unset "ME_LIVE[$name]"
		name=$(printf 'own-%02d-lo-1' "$g")
		ME_ALLOW[$name]=$(((g + 1) % copies))
		many_put_line "$name" >>"$batch"
	done
	ME_ALLOW[h1-hi]=$(many_range 0 "$MANY_PER_HOST" 2)
	many_put_line h1-hi >>"$batch"
	many_del_line base-lo >>"$batch"
	unset "ME_LIVE[base-lo]"
	many_batch "$batch" $((copies + 1)) $((copies + 1))
	wait_many_logs "every copy reads its log after the removals and moves"

	stage empty "one batch deletes every entry left: no copy's log holds a subsystem"
	: >"$batch"
	for name in "${ME_NAMES[@]}"; do
		[ "${ME_LIVE[$name]-}" = 1 ] || continue
		many_del_line "$name" >>"$batch"
		unset "ME_LIVE[$name]"
		left=$((left + 1))
	done
	many_batch "$batch" 0 "$left"
	wait_many_logs "every copy reads the cdcs' records of themselves alone"

	stage persist "the copies' discovery connections lasted the whole case"
	# No instance ever saw a copy disconnect, so every log change above
	# reached its copies as an AEN on a persistent connection (DS6, NP11),
	# not by a reconnect that read the log afresh.
	wait_many ctrls \
		"every copy's four discovery controllers are still live" \
		"$WORK_LOCAL/many.ctrls.h1" "$WORK_LOCAL/many.ctrls.h2"
	for dir in "${CDC_DIRS[@]}"; do
		assert_eq "$(cdc_msg_count "$dir" "host disconnected")" 0 \
			"$dir: host disconnected records while the copies ran"
	done
	log "  ok: no instance logged a disconnect"

	stage stop "stop every copy: none of their discovery controllers is left"
	for hostsel in h1 h2; do
		many_stop "$hostsel" || fail "$hostsel: stopping the stafd copies failed"
	done
	hx udev_restore "$STATE_DIR" >/dev/null ||
		fail "putting nvme-cli's autoconnect rule override back failed"
	for hostsel in h1 h2; do
		many_read "$hostsel" ctrls "$WORK_LOCAL/many.got.$hostsel" ||
			fail "$hostsel: listing the discovery controllers failed"
		[ ! -s "$WORK_LOCAL/many.got.$hostsel" ] ||
			fail "$hostsel: discovery controllers left after the stop:" \
				"$(head -n 5 "$WORK_LOCAL/many.got.$hostsel")"
	done
	log "  ok: no discovery controller of a copy is left"

	stage after "each identity's role is as the case found it"
	for hostsel in h1 h2; do
		many_state "$hostsel" >"$WORK_LOCAL/many.after.$hostsel" ||
			fail "$hostsel: recording the state failed"
		if ! cmp -s "$WORK_LOCAL/many.before.$hostsel" \
			"$WORK_LOCAL/many.after.$hostsel"; then
			fail "$hostsel: the state differs from the one before the case:
$(diff "$WORK_LOCAL/many.before.$hostsel" \
				"$WORK_LOCAL/many.after.$hostsel" | head -n 40)"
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

	stage start "start stafd and stacd of both identities"
	stas_start_both

	stage converge "each identity holds four persistent discovery connections"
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
	log "  ok: all four instances saw both identities"

	stage autoconnect "the data connections appear with no nvme command at all"
	local ss
	for ss in ssb ssd sse; do wait_dev h1 "$ss"; done
	for ss in ssc ssd ssf; do wait_dev h2 "$ss"; done
	# The absences after a settle, as in the matrix case: ssA names no host,
	# so it is in no discovery log stacd reads and neither identity connects
	# it.
	sleep "$SETTLE"
	assert_no_dev h1 "h1 got nothing of H2's, nor ssA" ssa ssc ssf
	assert_no_dev h2 "h2 got nothing of H1's, nor ssA" ssa ssb sse
	local svcids
	svcids=$(subsys_trsvcids h1 ssd)
	assert_eq "$svcids" "$(printf '%d\n%d' $((TGT_PORT_BASE)) \
		$((TGT_PORT_BASE + 1)))" "h1: ssD path trsvcids"
	svcids=$(subsys_trsvcids h2 ssd)
	assert_eq "$svcids" "$(printf '%d\n%d' $((TGT_PORT_BASE)) \
		$((TGT_PORT_BASE + 1)))" "h2: ssD path trsvcids"

	stage gain "put ssX (H2 only): h2 auto-connects it, h1 stays put"
	put_entry ssx "4" "$H2NQN"
	wait_dev h2 ssx
	sleep "$SETTLE"
	assert_no_dev h1 "h1 after ssX appeared for H2" ssx

	stage repoint "move ssE from listener 3 to listener 4 the ReplaceCntlr way"
	# New path first, old path last: removing the old listener under a live
	# connection first would leave the host no path to move to.
	tgt_link sse 4
	put_entry sse "4" "$H1NQN"
	# The predicate checks the controller on every poll, so a subsystem that
	# h1 holds no controller to for even one poll during the move never
	# satisfies it: "the uuid-5 namespace survives throughout" is measured,
	# not assumed.
	wait_until "$WAIT_STAS" "h1: ssE re-pointed to $((TGT_PORT_BASE + 3))" \
		ss_repointed h1 sse "$((TGT_PORT_BASE + 3))"
	log "  ok: h1's ssE moved to $((TGT_PORT_BASE + 3)) and the namespace survived"
	tgt_unlink sse 3

	stage autodisconnect "delete ssB: h1's connection to it goes away"
	del_entry ssb
	wait_dev_gone h1 ssb

	stage wipe "wipe the prefix: both identities converge to zero test subsystems"
	wipe_entries
	wait_until "$WAIT_STAS" "h1 to hold no test subsystem" \
		no_test_subsystems h1
	wait_until "$WAIT_STAS" "h2 to hold no test subsystem" \
		no_test_subsystems h2

	stage restore "put the target back into the setup shape (Integration test plan, Cases)"
	tgt_link sse 3
	tgt_unlink sse 4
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

# ss_repointed is ss_paths_are plus the survival half: the identity must hold
# a controller to the subsystem on EVERY poll, so a subsystem that was
# disconnected and reconnected rather than re-pointed is caught.
ss_repointed() { # <h1|h2> <ss> <trsvcid…>
	local hostsel=$1 ss=$2
	have_dev "$hostsel" "$ss" ||
		fail "$hostsel lost $ss during the re-point"
	ss_paths_are "$@"
}

# ---------------------------------------------------------------------------
# Case O — outage (Integration test plan, Cases)
# ---------------------------------------------------------------------------

# WRITER_SH is the outage case's write loop, a process of h1's role: it
# writes 4 KiB with fsync to a device every second and keeps "<writes that
# worked> <writes that failed>" in writer.stat, until it is stopped or its
# own time limit ends it, so a run that dies leaves no writer for long. dd
# runs without oflag=, which Ubuntu 26.04's uutils dd mishandles, and with
# nocreat, so a write after the device went fails instead of making a plain
# file at the device's path. $1 is the device, $2 the limit in seconds, $3 the
# role's folder.
WRITER_SH='ok=0
failed=0
end=$((SECONDS + $2))
while [ "$SECONDS" -lt "$end" ]; do
	if dd if=/dev/zero of="$1" bs=4096 count=1 conv=fsync,nocreat 2>/dev/null; then
		ok=$((ok + 1))
	else
		failed=$((failed + 1))
	fi
	echo "$ok $failed" > "$3/writer.stat.tmp" &&
		mv "$3/writer.stat.tmp" "$3/writer.stat"
	sleep 1
done'

# outage_writer_start starts h1's write loop on one subsystem's device;
# outage_writer_stop stops it.
outage_writer_start() { # <ss> <limit secs>
	local dev dir=${HDIR[h1]}
	dev=$(ss_dev "$1") || fail "h1: no block device of $1"
	lxs rm -f "$dir/writer.stat" "$dir/writer.stat.tmp" ||
		fail "h1: removing the write loop's last counts failed"
	ls_start "${HROLE[h1]}" writer -- bash -c "$WRITER_SH" writer "$dev" "$2" \
		"$dir" >/dev/null || fail "h1: starting the write loop failed"
}

outage_writer_stop() {
	ls_stop "${HROLE[h1]}" writer >/dev/null ||
		fail "h1: stopping the write loop failed"
}

# outage_writer_stat prints the loop's "<writes that worked> <failed>", and
# fails when the counts cannot be read, so that a failed read is never taken
# for failed writes.
outage_writer_stat() {
	local out ok failed
	out=$(QUIET=1 lane_read "${HDIR[h1]}/writer.stat") ||
		fail "h1: reading the write loop's counts failed"
	read -r ok failed <<<"$out"
	case "$ok$failed" in
	'' | *[!0-9]*) fail "h1: the write loop's counts read '$out'" ;;
	esac
	printf '%s %s\n' "$ok" "$failed"
}

# writes_grow answers whether h1's loop has written more than <n> times; a
# count not there yet, before the loop's first write, is no answer.
writes_grow() { # <n>
	local out ok failed
	out=$(QUIET=1 lane_read "${HDIR[h1]}/writer.stat") || return 1
	read -r ok failed <<<"$out"
	case "$ok" in '' | *[!0-9]*) return 1 ;; esac
	[ "$ok" -gt "$1" ]
}

# case_outage: every cdc down for OUTAGE_SECS under a host's writes, by
# default past the kernel's default 600 seconds after which a host gives up
# its lost discovery connections, which the case then checks the kernel
# did. nvme-stas must keep the data connection the whole time, and the
# host's writes must go on without one failure; once the fleet is back, the
# identities reconnect, at stafd's next retry when the kernel gave them up
# and at the kernel's own retry when it did not, and the data connection
# still stands. The case uses ssX on listener 4 for H1, a path no earlier case
# gave h1, so that stacd holds no record of it from an earlier case.
case_outage() {
	if [ "$STAS_RUNNING" != 1 ]; then
		stage start "start stafd and stacd of both identities"
		stas_start_both
	fi

	stage put "put ssX (H1, listener 4): h1 connects it through nvme-stas"
	wait_until "$WAIT_STAS" "h1 to hold no test subsystem" no_test_subsystems h1
	put_entry ssx "4" "$H1NQN"
	wait_stas_converged h1
	wait_dev h1 ssx

	stage writer "h1 writes 4 KiB with fsync to ssX every second"
	outage_writer_start ssx $((OUTAGE_SECS + 600))
	wait_until "$WAIT_SHORT" "h1's write loop to write" writes_grow 0
	local ok failed
	read -r ok failed <<<"$(outage_writer_stat)"
	assert_eq "$failed" 0 "h1's failed writes to ssX before the outage"

	stage fleet "SIGKILL every cdc and keep the fleet down for ${OUTAGE_SECS}s"
	declare -A conn_base=() scan_base=()
	local dir i end probe at states hostsel last=0 gaveup=0
	for dir in "${CDC_DIRS[@]}"; do
		conn_base[$dir]=$(connects_at "$dir")
		scan_base[$dir]=$(scans_at "$dir")
	done
	for dir in "${CDC_DIRS[@]}"; do
		ok_or_true sig_cdc "$dir" KILL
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
			fail "h1 lost its ssX data connection ${at}s into the outage"
		read -r ok failed <<<"$(outage_writer_stat)"
		states=$(disc_ctrl_states h1) ||
			fail "h1: listing its discovery controllers failed"
		log "  +${at}s: writes $ok, failed $failed;" \
			"h1's discovery controllers: $(printf '%s' "$states" | tr '\n' ' ')"
		[ "$failed" = 0 ] ||
			fail "h1's writes to ssX failed during the outage: $ok worked, $failed failed"
		[ "$ok" -gt "$last" ] ||
			fail "h1's writes to ssX stopped during the outage at $ok"
		last=$ok
		if [ "$at" -ge "$OUTAGE_GIVEUP" ]; then
			# The kernel gave every discovery controller up, and stafd's
			# refused retries make none.
			for hostsel in h1 h2; do
				states=$(disc_ctrl_states "$hostsel") ||
					fail "$hostsel: listing its discovery controllers failed"
				[ -z "$states" ] ||
					fail "$hostsel still holds discovery controllers to the fleet" \
						"${at}s into the outage: $(printf '%s' "$states" | tr '\n' ' ')"
			done
			gaveup=1
		fi
	done
	if [ "$OUTAGE_SECS" -ge "$OUTAGE_GIVEUP" ]; then
		[ "$gaveup" = 1 ] || fail "no probe came ${OUTAGE_GIVEUP}s or more into the outage"
		log "  ok: h1 kept ssX and wrote $last times through ${OUTAGE_SECS}s of no cdc," \
			"after the kernel gave up its discovery controllers"
	else
		log "  ok: h1 kept ssX and wrote $last times through ${OUTAGE_SECS}s of no cdc;" \
			"the outage was shorter than ${OUTAGE_GIVEUP}s, so the kernel's give-up" \
			"of the discovery controllers was not checked"
	fi

	stage restart "relaunch the fleet: the identities reconnect, and ssX still stands"
	local t0
	t0=$(lane_now)
	for i in 0 1 2 3; do start_cdc "$i"; done
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$WAIT_SHORT" "$dir: cdc scan complete" \
			scanned_since "$dir" "${scan_base[$dir]}"
	done
	for dir in "${CDC_DIRS[@]}"; do
		wait_until "$OUTAGE_RECONNECT" "$dir: both identities reconnected after the outage" \
			both_hosts_connected_since "$dir" "${conn_base[$dir]}"
	done
	wait_until "$OUTAGE_RECONNECT" "h1: four discovery connections to the fleet" \
		disc_ctrls_ge h1 4
	log_pause "outage: the fleet relaunched after ${OUTAGE_SECS}s, until both identities reconnected to every instance and h1 holds four discovery connections" "$t0"
	sleep "$SETTLE"
	assert_dev h1 "h1 keeps ssX once the fleet is back" ssx
	outage_writer_stop
	read -r ok failed <<<"$(outage_writer_stat)"
	assert_eq "$failed" 0 "h1's failed writes to ssX over the whole case"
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
# reads the controllers once and checks case H's four data paths (h1 ssA ssB,
# h2 ssA ssC), fails on the first one missing, then answers as the wrapped
# predicate. Every wait of the fleet stage polls through it, so a data
# connection that is gone at any poll fails the case — two point samples
# would pass one that dropped and came back between them.
data_undisturbed() { # <cmd…>
	local all pair
	ctrls_into all
	for pair in h1:ssa h1:ssb h2:ssa h2:ssc; do
		[ -n "$(ctrl_select "$all" "${HNQN[${pair%%:*}]}" \
			"$NQN_PREFIX:${pair#*:}" - - -)" ] ||
			fail "${pair%%:*} lost its ${pair#*:} data connection during" \
				"the full-fleet restart"
	done
	"$@"
}

case_ha() {
	if [ "$STAS_RUNNING" != 1 ]; then
		stage start "start stafd and stacd of both identities"
		stas_start_both
	fi

	stage put "put ssA (H1 and H2, listener 1) and ssC (H2, listener 3)"
	put_entry ssa "1" "$H1NQN" "$H2NQN"
	put_entry ssc "3" "$H2NQN"
	wait_stas_converged h1
	wait_stas_converged h2
	wait_dev h1 ssa
	wait_dev h2 ssa
	wait_dev h2 ssc
	assert_no_dev h1 "h1 was never allowed ssC" ssc

	stage kill "SIGKILL cdc0: each identity keeps three live discovery paths"
	sig_cdc cdc0 KILL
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
	local dir i held t0
	for dir in "${CDC_DIRS[@]}"; do
		conn_base[$dir]=$(connects_at "$dir")
		scan_base[$dir]=$(scans_at "$dir")
	done
	t0=$(lane_now)
	for dir in "${CDC_DIRS[@]}"; do
		ok_or_true sig_cdc "$dir" KILL
	done
	# The data connections are to the target, not to the cdc fleet, so they
	# must be untouched by the fleet dying, by its relaunch and by the hosts
	# reading its logs again (Integration test plan, What a pass means: data
	# connections are undisturbed throughout the full-fleet restart). Every
	# wait of this stage from here on polls through data_undisturbed, which
	# checks all four data paths each time.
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
		wait_until "$WAIT_STAS" "$dir: both identities reconnected after the restart" \
			data_undisturbed both_hosts_connected_since \
			"$dir" "${conn_base[$dir]}"
	done
	log "  ok: stas re-established 4 x 2 discovery connections"
	log_pause "ha: the whole fleet killed and relaunched, until both identities reconnected to every instance" "$t0"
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
	[ $# -eq 0 ] || echo "cdc_test.sh: $*" >&2
	cat >&2 <<EOF
usage: bash integtest/cdc_test.sh --lane [--only <case>] [--outage-secs N] \\
           [--cleanup-only] <lane> <lane> <lane> <lane>

  The suite's roles, each a set of processes on the lane, so each names the
  lane (an ssh destination: a host of the ssh configuration, or user@host):
  the control plane (etcd, the cdc fleet, cdcctl), the target (one dnv_tgt),
  h1 and h2 (two host identities of the lane's kernel host).

cases: ${CASES[*]}

--outage-secs N keeps the fleet down N seconds in the outage case (default
$OUTAGE_SECS); only --only outage takes it.
EOF
	exit 2
}

parse_args() {
	local positional=() dest
	while [ $# -gt 0 ]; do
		case "$1" in
		--lane)
			LANE_FLAG=1
			shift
			;;
		--only)
			[ $# -ge 2 ] || usage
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
		-*) usage "unknown option $1" ;;
		*)
			positional+=("$1")
			shift
			;;
		esac
	done
	[ "${#positional[@]}" -eq 4 ] || usage
	[ "$LANE_FLAG" -eq 1 ] ||
		usage "every role of the suite runs on the lane: give --lane, and the lane four times"
	LANE_DEST=${positional[0]}
	for dest in "${positional[@]}"; do
		[ "$dest" = "$LANE_DEST" ] ||
			usage "in lane mode every destination is the lane: '$dest' is not '$LANE_DEST'"
	done
	case "$LANE_DEST" in
	'' | -* | *[[:space:]]*) usage "'$LANE_DEST' is no ssh destination" ;;
	esac
	if [ -n "$ONLY" ]; then
		local known=0 name
		for name in "${CASES[@]}"; do
			[ "$name" = "$ONLY" ] && known=1
		done
		[ "$known" -eq 1 ] || usage "no case '$ONLY'"
	fi
	# The outage case's length: only a run of that case alone takes another,
	# so a default run stays as it is.
	if [ -n "$OUTAGE_SECS_OPT" ]; then
		[ "$ONLY" = outage ] || usage "--outage-secs goes with --only outage"
		case "$OUTAGE_SECS_OPT" in
		'' | *[!0-9]* | 0*) usage "--outage-secs '$OUTAGE_SECS_OPT'" ;;
		esac
		OUTAGE_SECS=$OUTAGE_SECS_OPT
	fi
}

# lane_roles_init fills in the roles once ls_init has named the run: the
# fleet's and the target's addresses, the identities (host NQN, host id,
# address, folder), the ghost, the helper's place and the record folder.
lane_roles_init() {
	local hs
	IP1=$(ls_addr "$CP_ROLE") || fail "no address for $CP_ROLE"
	IP2=$(ls_addr "$TGT_ROLE") || fail "no address for $TGT_ROLE"
	CP_DIR=$(ls_dir "$CP_ROLE")
	for hs in h1 h2; do
		HNQN[$hs]=$(ls_host_nqn "${HROLE[$hs]}") || fail "no host NQN for $hs"
		HID[$hs]=$(ls_host_id "${HNQN[$hs]}")
		HADDR[$hs]=$(ls_addr "${HROLE[$hs]}") || fail "no address for $hs"
		HDIR[$hs]=$(ls_dir "${HROLE[$hs]}")
	done
	H1NQN=${HNQN[h1]}
	H2NQN=${HNQN[h2]}
	GHOST_NQN=$(ls_host_nqn "${HROLE[h1]}" ghost) || fail "no host NQN for the ghost"
	GHOST_ID=$(ls_host_id "$GHOST_NQN")
	HELPER=$LANE_DIR/cdc_lane.sh
	STATE_DIR=$DNV_VM_DIR/go/cdc.host-state
	WORK_LOCAL=$LANE_LOCAL/work
	mkdir -p "$WORK_LOCAL"
}

# copy_helper puts the lane-side helper into the run folder.
copy_helper() {
	lane_copy "$LANE_DIR" "$LANE_LOCAL/cdc_lane.sh" ||
		fail "copying cdc_lane.sh to the lane failed"
	HELPER_ON_LANE=1
}

# cleanup_only is --cleanup-only (Integration test plan, Cleanup): the lane
# taken, what an earlier run of the suite left swept away (lanesuite.sh: its
# processes, its kernel controllers, its run folders), then the hosts' part:
# nvme-cli's autoconnect rule override and its unit as the suite found them.
cleanup_only() {
	STAGE="cleanup-only"
	log ""
	log "=== cleanup only"
	ls_cleanup_only "$LANE_DEST"
	trap on_exit EXIT
	lane_roles_init
	write_lane_helper "$LANE_LOCAL/cdc_lane.sh"
	copy_helper
	hosts_down || fail "taking the hosts down failed (above)"
}

main() {
	parse_args "$@"
	if [ "$CLEANUP_ONLY" -eq 1 ]; then
		cleanup_only
		return 0
	fi
	ls_init "$LANE_DEST"
	trap on_exit EXIT
	lane_roles_init
	log "driver: $(hostname); the lane: $LANE_DEST"
	log "  $CP_ROLE  $IP1  etcd, cdc0..cdc3, cdcctl"
	log "  $TGT_ROLE  $IP2  the stand-in target (dnv_tgt, test build)"
	log "  ${HROLE[h1]}  ${HADDR[h1]}  h1: ${HNQN[h1]}"
	log "  ${HROLE[h2]}  ${HADDR[h2]}  h2: ${HNQN[h2]}"

	preflight_driver
	STAGE="lane setup"
	ls_setup --tgts "$TGT_ROLE"
	copy_helper
	# What a run that was stopped left of the hosts' state: lanesuite.sh's
	# sweep above has taken its processes and its kernel controllers; the
	# override of nvme-cli's autoconnect rule goes back here.
	STAGE="start cleanup"
	hx udev_restore "$STATE_DIR" >/dev/null ||
		fail "putting nvme-cli's autoconnect rule override back failed"
	preflight_lane
	setup

	local name
	for name in "${CASES[@]}"; do
		if [ -n "$ONLY" ] && [ "$ONLY" != "$name" ]; then continue; fi
		case_reset "$name"
		"case_$name"
		panic_scan
	done
	ending
}

main "$@"
