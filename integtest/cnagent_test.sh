#!/usr/bin/env bash
#
# cnagent_test.sh — the `dnv-agent cn` integration test of
# cnagent_integtest.md. Two real VMs, real nvme-tcp/md-raid1/dm-thin/
# dm-clone/nvmet, driven over gRPC from this machine by integtest/cnagentctl,
# with real `dnv-agent dn` instances (driven by integtest/dnagentctl) as the
# side backing.
#
#   bash integtest/cnagent_test.sh [--only <case>] [--cleanup-only] \
#       [--wipe] user1@ip1 user2@ip2
#
# Cases (cnagent_integtest.md, Cases): nodecheck, smoke, redund, repair,
# teardown, thinbm, torn, discard, isolation, clone_xfer, restart, pause,
# groupcut, thinrepair; `nodecheck`
# runs the node check, the md replay and the gather on the VMs; `teardown`,
# the teardown-by-sweep
# case, injects the faults (a pinned dm device, an iptables partition of the
# nvme-tcp port, a background writer); case A's `degrade` stage reuses the
# partition, its `dial` stage drops new connections to the port, `clone_xfer` slows its copy with a token bucket on what the clone's node
# sends to its own nvme-tcp port, and `pause` cuts a disk node off both ways
# under a timed writer; PAUSE_MODE=measure makes it the measurement of the
# write pause (cnagent_integtest.md, Cases, pause), and `groupcut` cuts the
# pool's primary off from every leg of the data group both ways under a
# writer, GCUT_MODE=measure making it the 3, 8, 20 and 60 s measurement
# (cnagent_integtest.md, Cases, groupcut). Cleanup
# runs unconditionally at the start and at the end on success and after a
# failed --wipe (wipe_all): any other failing run leaves its dm/md/nvmet
# objects and all four agent logs in place, but for nodecheck's stalled
# array, which on_exit resumes and removes (ncg_teardown), and dumps
# diagnostics (cnagent_integtest.md, Teardown and cleanup).
# cleanup_phase1 releases every fault injector
# unconditionally, so a failed run of any of those cases cannot poison the
# next one.
#
# The uutils dd rule (dnagent_integtest.md, Assumptions and preflight checks)
# is absolute: this script never passes iflag= or
# oflag= to dd. Writes use conv=fsync, reads that must hit the media are
# preceded by a cache drop. Do not "fix" this back to direct IO. The IO that
# must be direct — isolation's writes, groupcut's read back, repair's badstop
# reads of the data array (md_data_chunk) and of the host's MiB 0, and
# thinrepair's superblock reads and writes (tr_sb_flags, tr_sb_damage,
# tr_sb_restore) — goes through GNU dd, `gnudd`, whose direct flags work.
#
# Both roles run from one binary named `dnv-agent`, so `pkill -x dnv-agent`
# would kill both (cnagent_integtest.md, Topology). Every kill here is
# `pkill -f 'dnv-agent dn'` / `pkill -f 'dnv-agent cn'`. Do not "simplify" it.

set -euo pipefail

# ---------------------------------------------------------------------------
# Constants
# ---------------------------------------------------------------------------

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# The udev rules every node that runs a dnv agent carries (layout.md,
# Directory tree): the helper carries their texts as this checkout holds
# them, and install_udev_rules writes them on the VMs.
UDEV_SRC="$REPO_ROOT/deploy/udev"
CTL_DN="$REPO_ROOT/integtest/bin/dnagentctl"
CTL_CN="$REPO_ROOT/integtest/bin/cnagentctl"
AGENT_BIN="$REPO_ROOT/bin/dnv-agent"

# Deliberately not the dn suite's directory, so the two suites never share
# debris. The driver uses it too, for the request files (cnagent_integtest.md,
# The driver: `cnagentctl`).
WORK=/var/tmp/dnv-cn-integtest
HELPER=/var/tmp/dnv-cn-integtest-helper.sh
DN_LOG="$WORK/dn-agent.log"
CN_LOG="$WORK/cn-agent.log"
NVMET=/sys/kernel/config/nvmet

DN_GRPC_PORT=29528
CN_GRPC_PORT=29529
TR_SVC_ID=4200
CLUSTER=0x1
EXTENT_SIZE=67108864 # common.MinDnExtSize; the proto field is raw bytes
# GetDnSize reports the [D13] data area, not the raw device
# (cnagent_integtest.md, Cases, the setup paragraph): 2 GiB
# backing file, 2147483648 - 268435456 = 1879048192.
DATA_SIZE=1879048192
# --capacity: an arbitrary exact value GetCnSize must echo back (CN-CM1;
# cnagent_integtest.md, Cases, the setup paragraph).
CN_CAPACITY=1099511627776
# --nvmet-qid-max of both agents: below the VMs' CPU count, so that the cap,
# not the host's one queue per CPU, sets how many IO queues each path holds,
# which smoke reads back (dnagent.md SH32).
QID_MAX=3

# clone_xfer's slowed copy (cnagent_integtest.md, Cases, clone_xfer): the
# rate at which the clone's node writes to its own sides, the copy's writes
# into the destination among them (throttle_to), about two seconds a region,
# and how long a hydrated count must stay the same to count as held
# (copy_held).
COPY_RATE=4mbit
HOLD_SECS=4
# thinbm's heldwrite stage (cnagent_integtest.md, Cases, thinbm): the rate
# CN1's writes to DN1 are throttled to, so dm-thin's zeroing of a new 1 MiB
# block takes between two and three seconds and the drain's suspend, which
# the agent's 3 s command limit bounds, waits less than that; the least the
# read must then take, in milliseconds, as it waits for the held write.
THINBM_HOLD_RATE=3mbit
THINBM_HOLD_MIN_MS=900
# The clones' hydration threshold, with a batch size of one (req_clone): a
# dm-clone starts a background region's copy only while fewer than this many
# are in flight (do_hydration in the kernel's dm-clone-target.c counts its
# own pass as one), so no more than this many are ever in flight, and that is
# also the bound on the regions a held copy can still count once it reads as
# held (clone_xfer's stages 5c and 5d; cnagent_integtest.md, Lab facts).
CLONE_HYDR_THRESHOLD=1

# redund's dial stage (cnagent.md CN10): the cn agent's dial timeout,
# common.CnConnectDialTimeout, in ms, and the room the stage gives a converge
# that waits for one dial over the time of one that connects nothing.
DIAL_TIMEOUT_MS=1500
DIAL_SLACK_MS=1000

# redund's slow leg stage (cnagent.md CN11, CN23): the delay vm2 adds to
# what it sends to vm1's nvme-tcp port, and how long the stage waits for a
# probe round of DN1's legs made under it (CnLegProbeInterval is 5 s).
SLOW_LEG_DELAY_MS=100
SLOW_LEG_WAIT=30

# Bdev parameters, everywhere.
BLOCK_SIZE=1048576
STRIPE_SIZE=65536
BM_CHUNK_BLOCKS=128
LOW_WATER_PCT=50
TD_SIZE=67108864 # 64 MiB = 64 thin blocks

# The arithmetic of architecture.md,
# Group on-leg layout: meta region, data region, health block, worked for
# these sizes. The request carries these; the agent consumes them and never
# recomputes.
NONE_META_BLOCKS=1
NONE_EXT1_DATA=63
NONE_EXT2_DATA=127
RAID1_META_BLOCKS=3
RAID1_EXT1_DATA=61
RAID1_EXT2_DATA=125

# The length a worker asks each side to zero (side_conf.zero_bytes,
# architecture.md, Side provisioning protocol), from the same geometry and
# the pool's block size (model.SideZeroBytes): a meta group's side its leg
# span, meta and data blocks together, which is the whole one-extent side
# here; a data group's side its meta region and its first data block. Every
# request for one side carries the same length, so dn_side takes it from its
# caller, which knows the kind of group the side serves.
NONE_MGRP_ZERO_BYTES=$(((NONE_META_BLOCKS + NONE_EXT1_DATA) * BLOCK_SIZE))
NONE_DGRP_ZERO_BYTES=$(((NONE_META_BLOCKS + 1) * BLOCK_SIZE))
RAID1_MGRP_ZERO_BYTES=$(((RAID1_META_BLOCKS + RAID1_EXT1_DATA) * BLOCK_SIZE))
RAID1_DGRP_ZERO_BYTES=$(((RAID1_META_BLOCKS + 1) * BLOCK_SIZE))

# Per-RPC deadlines for the converge RPCs (see dnctl/cnctl).
DN_SYNCUP_TIMEOUT=60
CN_SYNCUP_TIMEOUT=180

# Deadline of a fresh check round, a check-* with --fresh (see dnctl/cnctl):
# its rounds wait for two reads of the object that the agent makes after the
# command begins, and for any converge of the object that runs meanwhile
# (dnagent.md SH29, SH30).
FRESH_TIMEOUT=30

# The grace of a host-facing subsystem with no namespace device
# (common.CnSubsysOrphanGrace), in seconds: past it the node-level sweep
# judges such a subsystem's links (cnagent.md CN21).
CN_ORPHAN_GRACE=30

# Polling budget of `dnagentctl wait-zeroed` (architecture.md,
# Side provisioning protocol). On a loop device the kernel maps
# REQ_OP_WRITE_ZEROES onto fallocate, so even a meta group's side, zeroed
# over its whole extent, finishes in well under a second; the budget only
# has to cover a stalled retry loop (DnZeroRetryInterval = 5 s).
ZERO_TIMEOUT=120

NQN_PREFIX=nqn.2024-01.io.dnv
NQN_IT_PREFIX=nqn.2024-01.io.dnv-it
HOST_NQN=nqn.2024-01.io.dnv-it:host:0
# smoke's second host, on the controller node's own VM, for the cut stages
# (cnagent_integtest.md, Cases, smoke): a host NQN of its own with the host id
# derived from it. It is another machine than the first host's, so that the
# host whose IO fails and the host whose IO goes on write through devices of
# their own: the kernel's NVMe host can join two connections of one machine
# to one subsystem into one device, whatever their host NQNs.
HOST2_NQN=nqn.2024-01.io.dnv-it:host:1

# The cut stages' bounds (cnagent.md CN33). CUT_GONE_SECS: how long after the
# converge that cuts a stray connection the stage waits for its directory to
# leave nvmet's debug directory; the converge itself waits a few seconds for
# it, so this only covers a cut that holds just after the reply. CUT_FAIL_SECS:
# how long each wait after the connection went may take, counted from its own
# start: smoke's wait for the cut host's next synced write to fail, and each
# wait for the cut host's controller to go. The host reconnects after its
# kernel's reconnect delay, 10 s, nvmet refuses it by admission with DNR, and
# the host's kernel then deletes the controller and fails the IO it held. The
# end of the failed write and the controller's absence that the stages log
# are counted by the cut host's clock from just before the converge (in
# redund, from just before the first of its two converges); the
# connection's absence is counted from the converge's reply.
# CUT_KEEP_SECS: the longest a write of the host that stays on the list may
# take across the cut, below that reconnect delay, which a write would wait
# out were its connection ended too.
CUT_GONE_SECS=15
CUT_FAIL_SECS=45
CUT_KEEP_SECS=5

# Per-VM state, 1-indexed so "vm1"/"vm2" read directly. Each VM runs both
# agents (cnagent_integtest.md, Topology): dn 0x1/0x2 on :29528, cn 0x11/0x12
# on :29529.
VM=("" "" "")
IP=("" "" "")
DNID=("" 0x1 0x2)
CNID=("" 0x11 0x12)
DNREV=("" 0 0)
CNREV=("" 0 0)
CNSYNC=("" 0 0)
LOOP=("" "" "")

# The S-shaped SP (cnagent_integtest.md, Cases, smoke): one RedundNone meta
# group and one RedundNone data
# group on one DN, one td, one subsystem with one namespace. Cases S, B and
# both halves of C use these sub-ids verbatim — only the sp, the nodes, the
# cntlid slot and the namespace identity differ.
S_SLICE=0x2
S_MGRP=0x3
S_MLEG=0x4
S_MSIDE=0x5
S_DGRP=0x6
S_DLEG=0x7
S_DSIDE=0x8
S_TD=0x9
S_SS=0xa
S_NS=0xb

# The A-shaped SP (cnagent_integtest.md, Cases, redund): md-raid1 meta and
# data groups across both DNs, a
# primary and a standby cntlr. Cases A and D share the sub-ids; leg 1 of every
# group lives on DN1, leg 2 on DN2.
A_SLICE=0x3
A_MGRP=0x4
A_MLEG=("" 0x5 0x7)
A_MSIDE=("" 0x6 0x8)
A_DGRP=0x9
A_DLEG=("" 0xa 0xc)
A_DSIDE=("" 0xb 0xd)
A_TD=0xe
A_SS=0xf
A_NS=0x10

JQ=jq
ONLY=""
CLEANUP_ONLY=0
WIPE=0
CASE="setup"
TRACE="it-setup"
STAGE="(startup)"
# WIPE_CLEANED is 1 once a failed --wipe has run the ordinary cleanup
# (wipe_all), so the exit's last line says so.
WIPE_CLEANED=0
SETUP_DONE=0
DIAG_CNTLRS=()
# The VM that holds clone_xfer's throttle (throttle_to) or redund's slowleg
# delay (delay_to), 0 while none does: on_exit takes either off even when a
# run fails.
THROTTLED=0
# The VM that holds the pause or groupcut case's two-way cut (blackhole_from),
# and the VM that runs its timed writer and sampler, 0 while none does: on_exit
# lifts the cut and stops both loops even when a run fails.
BLACKHOLED=0
PAUSE_VM=0
# The VM that drops new connections to its nvme-tcp port for redund's dial
# stage (syn_drop_from), 0 while none does: on_exit lifts the rule even when
# a run fails, for the two-way cut's reason.
SYNDROPPED=0
# The VM on which repair's badstop stages hold a data array open (the stop
# hold, md_hold_arm), 0 while none does: on_exit ends the holder even when a
# run fails, as another suite's cleanup could not stop the array it holds.
MD_HOLD_VM=0
# The VM that holds the nodecheck case's stalled array or its mdadm wrapper,
# 0 while none does: on_exit removes both even when a run fails.
NCG_VM=0
# The VMs that run a cut stage's host writer (hostw_start), each set while
# its writer may run: on_exit stops them even when a run fails, as the VMs
# are shared: a writer left running writes on and holds its namespace open
# for whatever runs on them before the next run's cleanup
# (cnagent_integtest.md, Teardown and cleanup).
HOSTW_VMS=(0 0 0)
# What cut_converge read of the converge it sent: its time in ms and its
# code.
CUT_MS=0
CUT_CODE=0
# The file whose removal ends the pause case's background rounds
# (pause_rounds), "" while none run: on_exit removes it.
PAUSE_STOP=""
# The reports of the cuts this run of the pause case made, which its
# summaries print; PAUSE_OUT can hold an earlier run's too.
PAUSE_REPORTS=()
# The reports of the cuts this run of the groupcut case made, which its
# summaries print, and the record of the failover its last cut played.
GCUT_REPORTS=()
GCUT_FO=""

CASES=(nodecheck smoke redund repair teardown thinbm torn discard isolation
	clone_xfer restart pause groupcut thinrepair sharednqn ssagain)

# ---------------------------------------------------------------------------
# Logging, assertions, failure handling
# ---------------------------------------------------------------------------

log() { echo "$*" >&2; }

# stage names the step for the failure report and mints the trace id the
# driver sends (cnagent_integtest.md, The driver: `cnagentctl`): one id shared
# by the driver call, the agent handler and
# every os command it runs.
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

# assert_parked pins the park (architecture.md, Namespace suspend semantics)
# of one effectively suspended namespace:
# the ns-dev is **live** and its table is a plain dm-linear over its td's
# `CnErrorName`, offset 0 (CN16 rule 1). `live` alone misses a park onto the
# wrong device and the table alone misses one left suspended, so both halves
# are asserted.
assert_parked() { # vm nsdev tderrdev label
	local vm=$1 nsdev=$2 errdev=$3 label=$4 errno got
	assert_eq "$(helper "$vm" "dm_state $nsdev")" live "$label: ns-dev is live"
	errno=$(helper "$vm" "dm_devno $errdev")
	[ "$errno" != none ] || die "$label: the td's dm-error $errdev is gone"
	got=$(helper "$vm" "dm_table $nsdev")
	case "$got" in
	"0 "*" linear $errno 0") ;;
	*) die "$label: ns-dev table is '$got', want '0 <sectors> linear $errno 0'" ;;
	esac
}

# assert_opens_eio is the observable the park exists for: a local block-device
# walker that opens a parked ns-dev gets an IO error *within the timeout*
# instead of wedging in uninterruptible D state, which is what a held
# suspension does to it ([D12]).
assert_opens_eio() { # vm nsdev label
	local rc
	rc=$(helper "$1" "open_rc $2")
	[ "$rc" != 124 ] || die "$3: reading the parked ns-dev blocked (timed out)"
	[ "$rc" != 0 ] || die "$3: reading the parked ns-dev succeeded"
}

# assert_opens_ok is assert_opens_eio's positive control, and the reason the
# suite can trust it: `open_rc` reports a raw `dd` status, so a helper broken
# end to end — a device name that does not exist, a dd that rejects an
# argument — returns non-zero and would make every assert_opens_eio pass
# vacuously. One call on a device that MUST serve keeps the pair honest.
assert_opens_ok() { # vm dev label
	local rc
	rc=$(helper "$1" "open_rc $2")
	[ "$rc" = 0 ] || die "$3: a serving device did not read back (rc $rc)"
}

# assert_no_suspended_dm is the operator-visible promise of architecture.md,
# Namespace suspend semantics: on a CN, outside
# a DN cutover window, `dmsetup info` shows no suspended dnv device at all.
# Before the park a transfer origin's ns-dev sat here for the whole hydration.
assert_no_suspended_dm() { # vm label
	local got seen
	# An empty answer only means something once we know the listing produced
	# rows at all: the helper swallows dmsetup's stderr, so a broken pipeline
	# and a clean node look identical from here.
	seen=$(helper "$1" "dnv_dm_cnt")
	[ "${seen:-0}" -gt 0 ] ||
		die "$2: vm$1's dm listing shows no dnv device at all — the sweep " \
			"cannot be trusted"
	got=$(helper "$1" "suspended_agent_dms")
	[ -z "$got" ] || die "$2: vm$1 holds suspended dnv devices: $got"
}

jq_of() { printf '%s' "$1" | "$JQ" -r "$2"; }

# assert_ok/assert_not_ok read a ResInfo.status out of a reply. An absent
# message renders as ABSENT — which is exactly what "missing/gated" looks like
# over protojson, where unset fields are omitted.
assert_ok() {
	local got
	got=$(jq_of "$1" "$2 // \"ABSENT\"")
	[ "$got" = "RES_STATUS_OK" ] || die "$3: status is $got, want RES_STATUS_OK"
}

assert_not_ok() {
	local got
	got=$(jq_of "$1" "$2 // \"ABSENT\"")
	[ "$got" != "RES_STATUS_OK" ] || die "$3: status is OK, want not OK"
}

# assert_provisioning_or_ok accepts the two statuses a DN side may legally hold
# at provisioned = false (the converge matrix's zeroing and zeroed rows with a
# record present, dnagent.md DN9):
# PROVISIONING while the background zeroing goroutine still has bytes to go,
# and OK once its zeroed count reaches the length the request asks for.
# Zeroing a few MiB, or a whole 64 MiB extent, on a loop device is a
# `fallocate`, so which of the two a phase-1 reply carries is a genuine race —
# do not pick one.
assert_provisioning_or_ok() { # json path label
	local got
	got=$(jq_of "$1" "$2 // \"ABSENT\"")
	case "$got" in
	RES_STATUS_PROVISIONING | RES_STATUS_OK) ;;
	*) die "$3: status is $got, want PROVISIONING or OK" ;;
	esac
}

# assert_leg_pending reads a primary's leg row in the reply of the SyncupCntlr
# that started the leg's CN11 prober, and pins it exactly: RES_STATUS_PENDING
# "health probe pending", with no race. ensureLegs builds the row one
# wrapper-table check after startLegProber registers the prober, whose first
# round runs one CnLegProbeInterval (5 s) later, and nothing later in the
# converge rewrites the row. OK comes only from a prober an earlier converge
# registered; converge_check asserts it once the round is in.
assert_leg_pending() { # json legid label
	local row
	row=".cntlr_info.leg_id_to_leg[\"$(d16 "$2")\"]"
	assert_eq "$(jq_of "$1" "$row.status // \"ABSENT\"")" \
		RES_STATUS_PENDING "$3 leg_id_to_leg[$2]"
	assert_eq "$(jq_of "$1" "$row.details // \"ABSENT\"")" \
		"health probe pending" "$3 leg_id_to_leg[$2] details"
}

# assert_provisioning is the exact form, for the rows the matrix pins to
# PROVISIONING with no race: the resources a deferred side or leg deliberately
# does not create. RES_STATUS_PROVISIONING is a *healthy* status, so it
# satisfies a bare assert_not_ok and trips every assert_all_ok — naming it
# explicitly is what keeps both honest (cnagent_integtest.md, Conventions,
# Negatives are exact).
assert_provisioning() { # json path label
	local got
	got=$(jq_of "$1" "$2 // \"ABSENT\"")
	[ "$got" = "RES_STATUS_PROVISIONING" ] ||
		die "$3: status is $got, want RES_STATUS_PROVISIONING"
}

# assert_suppressed reads a resource CN19 gated off: not OK, with "sp_level" as
# its details and the level's reason, which the worker's settle reads
# (dnv-worker.md HL2). The details check is what keeps it exact, because
# RES_STATUS_PROVISIONING also satisfies "not OK" — a deferred resource reports
# "provisioning", never "sp_level" (CN19; cnagent_integtest.md, Conventions,
# Negatives are exact).
assert_suppressed() { # json path label
	assert_not_ok "$1" "$2.status" "$3"
	assert_eq "$(jq_of "$1" "$2.details // \"ABSENT\"")" sp_level "$3 details"
	assert_eq "$(jq_of "$1" "$2.reason // \"RES_REASON_NONE\"")" \
		RES_REASON_SP_LEVEL "$3 reason"
}

# assert_source_fault reads the source-fault reason off a clone's rows
# (cnagent.md CN18): on its clone_id_to_target row, which must read MISSING,
# and on its clone_id_to_dm_clone row when that row is MISSING saying the
# source is not connected or unknown beside an OK row of the clone's clone
# meta group; any other dm-clone row carries no reason. No call reads a
# converge that ran a connect of the source and then found a source that
# would pass step 1 but for its head, CN18's head-pending state, where the
# rows may carry no
# reason: in srcgone's fallback the converges' connects are refused and
# leave no controller. protojson leaves an unset reason out.
assert_source_fault() { # json clone-id clone-meta-grp-id label
	local key tgt dm st det grp why
	key=$(d16 "$2")
	tgt=".cntlr_info.clone_id_to_target[\"$key\"]"
	dm=".cntlr_info.clone_id_to_dm_clone[\"$key\"]"
	assert_eq "$(jq_of "$1" "$tgt.status // \"ABSENT\"")" RES_STATUS_MISSING \
		"$4 clone_id_to_target[$2] status"
	assert_eq "$(jq_of "$1" "$tgt.reason // \"RES_REASON_NONE\"")" \
		RES_REASON_SOURCE_FAULT "$4 clone_id_to_target[$2] reason"
	st=$(jq_of "$1" "$dm.status // \"ABSENT\"")
	det=$(jq_of "$1" "$dm.details // \"\"")
	grp=$(jq_of "$1" \
		".cntlr_info.grp_id_to_md_raid[\"$(d16 "$3")\"].status // \"ABSENT\"")
	why=RES_REASON_NONE
	case "$st:$grp:$det" in
	RES_STATUS_MISSING:RES_STATUS_OK:*"source not connected"* | \
		RES_STATUS_MISSING:RES_STATUS_OK:*"source unknown"*)
		why=RES_REASON_SOURCE_FAULT
		;;
	esac
	assert_eq "$(jq_of "$1" "$dm.reason // \"RES_REASON_NONE\"")" "$why" \
		"$4 clone_id_to_dm_clone[$2] reason ($st, '$det', group $grp)"
}

# assert_map_ok checks one entry of a CntlrInfo map<uint64, ResInfo>;
# protojson renders the keys as decimal strings.
assert_map_ok() { # json field id label
	local key
	key=$(d16 "$3")
	assert_ok "$1" ".cntlr_info.$2[\"$key\"].status" "$4 $2[$3]"
}

# assert_map_status is assert_map_ok's exact form for a row that must NOT be
# OK: the status itself, and a substring its details must hold.
assert_map_status() { # json field id status details-substring label
	local key got det
	key=$(d16 "$3")
	got=$(jq_of "$1" ".cntlr_info.$2[\"$key\"].status // \"ABSENT\"")
	det=$(jq_of "$1" ".cntlr_info.$2[\"$key\"].details // \"\"")
	[ "$got" = "$4" ] || die "$6 $2[$3]: status is $got ($det), want $4"
	case "$det" in
	*"$5"*) ;;
	*) die "$6 $2[$3]: details '$det' do not hold '$5'" ;;
	esac
}

# assert_thin_ok checks td_id_to_thin_info[td].slice_id_to_dm_thin[slice].
assert_thin_ok() { # json td slice label
	assert_ok "$1" \
		".cntlr_info.td_id_to_thin_info[\"$(d16 "$2")\"].slice_id_to_dm_thin[\"$(d16 "$3")\"].status" \
		"$4 thin[$2][$3]"
}

# assert_cn_info_ok covers the three rows of CnInfo: the one base-state
# resource, the port (architecture.md, Controller node, common; cnagent.md
# CN5), the local store, and the write cache loop device, which a CN's
# converge asks for (cnagent.md CN15, CN28).
assert_cn_info_ok() { # json label
	assert_ok "$1" ".cn_info.port_info.status" "$2 port_info"
	assert_ok "$1" ".cn_info.store_info.status" "$2 store_info"
	assert_ok "$1" ".cn_info.wcache_info.status" "$2 wcache_info"
}

# assert_all_ok fails on any ResInfo under a reply subtree whose status is not
# OK — the converge-check rule "every expected status == RES_STATUS_OK"
# (cnagent_integtest.md, Conventions, Steady state).
# It also fails on a subtree that holds no status at all: an empty selection
# has no not-OK member, so without the count a reply with code 0, the right
# revision and no cntlr_info whatsoever passed every check round (`..` over
# an absent path selects nothing rather than failing). A not-OK row with no
# res_name is listed as "(unnamed)": protojson omits an empty string, join
# turns the resulting null into "", and so a bare .res_name let such a row
# pass as no failure at all.
assert_all_ok() { # json path label
	local cnt bad
	cnt=$(jq_of "$1" "[$2 | .. | objects | select(has(\"status\"))] | length")
	[ "${cnt:-0}" -gt 0 ] || die "$3: no resource status at all under $2"
	bad=$(jq_of "$1" \
		"[$2 | .. | objects | select(has(\"status\")) | select(.status != \"RES_STATUS_OK\") | (.res_name // \"(unnamed)\")] | join(\",\")")
	[ -z "$bad" ] || die "$3: not-OK resources: $bad"
}

# row_sig prints "<status> <epoch>" of one ResInfo of a reply, ABSENT for a
# row the reply does not carry. A row's epoch moves only when its status does
# (dnagent.md SH14): readings that agree on both, a second or more apart, show
# that the row kept its status between them, but for a change undone within
# one second.
row_sig() { # <json> <jq path of a ResInfo>
	jq_of "$1" "($2) as \$r | \"\(\$r.status // \"ABSENT\") \(\$r.epoch // \"0\")\""
}

# assert_rows_agree holds the rows named to one reading: each reads one status
# with one epoch in every reply given, the first of which must carry it.
assert_rows_agree() { # <label> <newline-separated jq paths> <json>…
	local label=$1 paths=$2 path ref got json n
	shift 2
	while IFS= read -r path; do
		[ -n "$path" ] || continue
		ref=$(row_sig "$1" "$path")
		case "$ref" in
		ABSENT\ *) die "$label: the first reply carries no $path" ;;
		esac
		n=1
		for json in "${@:2}"; do
			n=$((n + 1))
			got=$(row_sig "$json" "$path")
			[ "$got" = "$ref" ] ||
				die "$label: $path reads '$got' in reply $n, '$ref' in reply 1"
		done
	done <<<"$paths"
}

# no_ctrl_shape reports whether a subsys_shape reading holds no controller of
# the subsystem, which the agents read as no connection: no entry at all, or
# the one the kernel keeps while a dm table holds the multipath head open.
no_ctrl_shape() {
	case "$1" in
	absent | "0 "*) return 0 ;;
	esac
	return 1
}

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
	# handler under set -e. The helpers of a cleanup_all that
	# main ran are waited for first (HELPER_PIDS). rc keeps the code the run
	# was ending with, and the run exits with it but on a SIGTERM.
	trap - TERM
	trap : INT
	trap '' HUP
	trap '' PIPE
	printf '\n' >&2 2>/dev/null || exec >/dev/null 2>&1
	log() { echo "$*" >&2 || :; }
	local pid
	for pid in "${HELPER_PIDS[@]}"; do helper_wait "$pid"; done
	if [ "$rc" -eq 0 ]; then
		if [ "$CLEANUP_ONLY" -eq 0 ] && [ "$SETUP_DONE" -eq 1 ]; then
			log ""
			log "=== end-of-run cleanup (success)"
			cleanup_all
		fi
		log ""
		log "PASS"
	else
		log ""
		log "########## diagnostics (cnagent_integtest.md, Teardown and cleanup) ##########"
		diagnostics || true
		# clone_xfer's and thinbm's token buckets and redund's netem delay,
		# which unthrottle removes alike and which a failed run does not
		# leave in place: the next run's cleanup would remove them, but the VMs are
		# shared, and another suite run before that would find its traffic
		# slowed (cnagent_integtest.md, Teardown and cleanup).
		if [ "$THROTTLED" -ne 0 ]; then
			helper_ok "$THROTTLED" unthrottle >&2
		fi
		# The pause or groupcut case's two-way cut and its writer, for the
		# same reason: a cut left in place black-holes another suite's
		# connections, and the writer writes on.
		if [ "$BLACKHOLED" -ne 0 ]; then
			helper_ok "$BLACKHOLED" \
				"unblackhole_from ${IP[$((3 - BLACKHOLED))]}" >&2
		fi
		if [ "$PAUSE_VM" -ne 0 ]; then
			helper_ok "$PAUSE_VM" "pause_stop 0" >&2
		fi
		if [ "$MD_HOLD_VM" -ne 0 ]; then
			helper_ok "$MD_HOLD_VM" md_hold_release >&2
		fi
		if [ "$SYNDROPPED" -ne 0 ]; then
			helper_ok "$SYNDROPPED" \
				"unsyn_drop_from ${IP[$((3 - SYNDROPPED))]}" >&2
		fi
		# The nodecheck case's stalled array and mdadm wrapper: a suspended
		# member wedges another suite's udev and LVM scans, and the wrapper
		# changes what mdadm does.
		if [ "$NCG_VM" -ne 0 ]; then
			helper_ok "$NCG_VM" ncg_teardown >&2
		fi
		# smoke's and thinbm's host writers, for the pause writer's reason: a
		# writer left running writes on and holds its namespace open.
		local hvm
		for hvm in 1 2; do
			if [ "${HOSTW_VMS[$hvm]}" -ne 0 ]; then
				helper_ok "$hvm" hostw_stop >&2
			fi
		done
		[ -z "$PAUSE_STOP" ] || rm -f "$PAUSE_STOP"
		log ""
		if [ "$WIPE_CLEANED" -eq 1 ]; then
			log "the ordinary cleanup ran after the failed wipe; the residue" \
				"printed above may remain on the VM(s)"
		else
			log "debris left in place on both VMs; failing stage '$STAGE'"
		fi
		log "pull records with: jq 'select(.trace_id==\"$TRACE\")' $CN_LOG"
		log "                   jq 'select(.trace_id==\"$TRACE\")' $DN_LOG"
	fi
	exit "$rc"
}

# ---------------------------------------------------------------------------
# Remote execution
# ---------------------------------------------------------------------------

SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=accept-new
	-o ConnectTimeout=15 -o ServerAliveInterval=15)

# sshv runs one command as root on a VM and returns its stdout. Everything the
# agents touch (md, dm, configfs, nvme) needs root, so every remote command
# goes through sudo (cnagent_integtest.md, Topology).
sshv() {
	local idx=$1
	shift
	log "[vm$idx] $*"
	ssh "${SSH_OPTS[@]}" "${VM[$idx]}" "sudo bash -c $(printf '%q' "$*")"
}

sshv_ok() { sshv "$@" || true; }

# helper invokes one function of the shipped VM helper (below).
helper() {
	local idx=$1
	shift
	sshv "$idx" "bash $HELPER $*"
}

helper_ok() {
	local idx=$1
	shift
	sshv_ok "$idx" "bash $HELPER $*"
}

# dnctl drives one dn agent, cnctl one cn agent. Every call carries the current
# stage's trace id, and the reads a check round starts log under it
# (dnagent.md SH29).
#
# The drivers' default --timeout suits the RPCs that answer from memory, but
# one converge pass runs dozens of OS commands, each with its own soft/hard
# budget: a cn primary converge connects four legs, creates two md arrays, a
# pool, thin volumes, a raid0 and the nvmet objects. Syncups therefore get a
# much larger budget, and a fresh check round, which waits for reads and for
# a converge, a budget of its own; a caller's own --timeout still wins, since
# it lands later on the command line.
#
# Both agents answer a check round and an info read from their latest
# observation of the object (dnagent.md SH28), and only a round starts a read
# of the node. No worker runs here, so a stage that must see the node as it
# is now — after a fault, behind a converge, or counting what one read does —
# sends a check-* with --fresh, which sends rounds until one answers from an
# observation read after the command began; a loop that polls the kernel's
# progress samples with plain rounds, each of which starts the next read. A
# plain info read is enough where the last converge or a fresh round just
# stored the observation the stage reads.
dnctl() {
	local idx=$1
	shift
	local sub=$1
	shift
	local extra=()
	case "$sub" in
	syncup-dn | syncup-side) extra=(--timeout "$DN_SYNCUP_TIMEOUT") ;;
	check-dn | check-side)
		case " $* " in
		*" --fresh "*) extra=(--timeout "$FRESH_TIMEOUT") ;;
		esac
		;;
	esac
	log "[dn$idx] dnagentctl $sub $*"
	"$CTL_DN" "$sub" \
		--addr "${IP[$idx]}:$DN_GRPC_PORT" \
		--cluster "$CLUSTER" --dn "${DNID[$idx]}" \
		--trace-id "$TRACE" "${extra[@]}" "$@"
}

cnctl() {
	local idx=$1
	shift
	local sub=$1
	shift
	local extra=()
	case "$sub" in
	syncup-cn | syncup-cntlr) extra=(--timeout "$CN_SYNCUP_TIMEOUT") ;;
	check-cn | check-cntlr)
		case " $* " in
		*" --fresh "*) extra=(--timeout "$FRESH_TIMEOUT") ;;
		esac
		;;
	esac
	log "[cn$idx] cnagentctl $sub $*"
	"$CTL_CN" "$sub" \
		--addr "${IP[$idx]}:$CN_GRPC_PORT" \
		--cluster "$CLUSTER" --cn "${CNID[$idx]}" \
		--trace-id "$TRACE" "${extra[@]}" "$@"
}

# bump_dn_rev/bump_cn_rev advance a node's monotonic revision counter
# (cnagent_integtest.md, Conventions, Revisions).
# They must run in the parent shell — never inside a command substitution or a
# background job, both of which would increment a copy. On a CN the suite's one
# counter feeds both SyncupCn and SyncupCntlr, though the worker labels them
# with CnRev and with the SP's SpRev (architecture.md, dn / cn roles; sp
# role), and each RPC is gated against what it last stored, so bump_cn_sync
# additionally records the revision SyncupCn stored: that, not the counter, is
# what CheckCn echoes back.
bump_dn_rev() { DNREV[$1]=$((DNREV[$1] + 1)); }
bump_cn_rev() { CNREV[$1]=$((CNREV[$1] + 1)); }
bump_cn_sync() {
	bump_cn_rev "$1"
	CNSYNC[$1]=${CNREV[$1]}
}

# ---------------------------------------------------------------------------
# Derived names (architecture.md, Naming) — the bash mirror of
# common/name_fmt.go
# ---------------------------------------------------------------------------

hex16() { printf '%016x' "$(($1))"; }

# d16 is hex16's twin for protojson, which renders 64-bit fields as decimal
# strings (cnagent_integtest.md, The driver: `cnagentctl`).
d16() { printf '%u' "$(($1))"; }

# cn_dm_name mirrors every cn dm formatter: dnv-{cluster}-{cn}-{kind}-{ids…}
# with the kind fields of architecture.md, dm device names — every cn kind is
# the role letter `c` and one hex digit: c0 pool-meta, c1 pool-data,
# c2 pool-final, c3 thin, c4 raid0, c5 error, c6 ns-dev, c7 clone-final,
# c8 xfer-final, c9 leg, ca group.
cn_dm_name() { # kind cnidx id…
	local kind=$1 cn=$2 id
	shift 2
	printf 'dnv-%s-%s-%s' "$(hex16 "$CLUSTER")" "$(hex16 "${CNID[$cn]}")" "$kind"
	for id in "$@"; do printf -- '-%s' "$(hex16 "$id")"; done
	printf '\n'
}

# dn_lin_name mirrors DnLinearName (architecture.md, dm device names): the
# per-CN dm-linear a disk node exports one side to one cn agent through,
# kind d1, named by the disk node, the sp, the side and the cn.
dn_lin_name() { # dnidx sp side cnidx
	printf 'dnv-%s-%s-d1-%s-%s-%s\n' "$(hex16 "$CLUSTER")" \
		"$(hex16 "${DNID[$1]}")" "$(hex16 "$2")" "$(hex16 "$3")" \
		"$(hex16 "${CNID[$4]}")"
}

# dn_side_name mirrors DnSideName (architecture.md, dm device names): the
# side's own data device on its disk node, kind d4, under every per-CN
# dm-linear of the side.
dn_side_name() { # dnidx sp side
	printf 'dnv-%s-%s-d4-%s-%s\n' "$(hex16 "$CLUSTER")" \
		"$(hex16 "${DNID[$1]}")" "$(hex16 "$2")" "$(hex16 "$3")"
}

side_to_cn_nqn() { # cluster sp leg cn
	printf '%s:2:%s:%s:%s:%s' "$NQN_PREFIX" \
		"$(hex16 "$1")" "$(hex16 "$2")" "$(hex16 "$3")" "$(hex16 "$4")"
}

cn_host_nqn() { printf '%s:1:%s:%s' "$NQN_PREFIX" "$(hex16 "$1")" "$(hex16 "$2")"; }

xfer_nqn() { # cluster sp xfer
	printf '%s:4:%s:%s:%s' "$NQN_PREFIX" \
		"$(hex16 "$1")" "$(hex16 "$2")" "$(hex16 "$3")"
}

# host_dev is the host-side multipath node of a namespace. The ns uuids are
# fixed inputs, so no lookup is needed.
host_dev() { printf '/dev/disk/by-id/nvme-uuid.%s' "$1"; }

# ---------------------------------------------------------------------------
# mdadm arguments — the bash mirror of Md.Create and Md.Assemble
# ---------------------------------------------------------------------------

# md_assemble_args prints the arguments Md.Assemble (agent/cnagent/md.go) gives
# mdadm to start one group: the group's node path, the 1.2 superblock format
# (mdFormatArgs) and the array name, then the available members that carry a
# superblock, in ascending leg_idx order (the order the agent sorts leg_list
# into), and nothing else. No --run, --force or
# --scan among them is what leaves a degraded start to mdadm's own gate
# (cnagent.md CN12). redund's md-refusal stage runs commands this rule builds
# over a node path, an array name and members of its own, from one member and
# then from both. They are the agent's because the agent's starts are held to
# the rule in both forms: redund's promote stage holds its assemble records
# from both members to it, and TestLateMemberRefusedStartIsNamedOnceItServes
# (agent/cnagent/cnagent_test.go) its start from one member, the form whose
# refusal the stage pins, and from both.
md_assemble_args() { # devpath arrayname member…
	local dev=$1 name=$2
	shift 2
	printf -- '--assemble %s --metadata=1.2 --name %s' "$dev" "$name"
	printf ' %s' "$@"
	printf '\n'
}

# md_create_args prints the arguments Md.Create (agent/cnagent/md.go) gives
# mdadm for CN12's create case, every leg_list member available and none
# carrying a superblock: the 1.2 superblock format after the node path
# (mdFormatArgs), and the bitmap chunk and the data offset in KiB, as the
# agent computes them from the block size, bitmap_chunk_block_cnt and
# meta_blocks.
md_create_args() { # devpath arrayname chunkKiB offsetKiB member…
	local dev=$1 name=$2 chunk=$3 off=$4
	shift 4
	printf -- '--create %s --metadata=1.2 --name %s --level 1 --raid-devices %s' \
		"$dev" "$name" "$#"
	printf -- ' --bitmap internal --bitmap-chunk %sK --data-offset %sK' \
		"$chunk" "$off"
	printf -- ' --homehost any --run --assume-clean --failfast'
	printf ' %s' "$@"
	printf '\n'
}

# md_forced_args prints the arguments Md.AssembleForced (agent/cnagent/md.go)
# gives mdadm for CN12's forced start: the group's node path, the 1.2
# superblock format (mdFormatArgs) and the array name, --run and --force, one
# superblock update (uuid, or force-no-bbl for the second run), then the
# named leg alone.
md_forced_args() { # devpath arrayname update member
	printf -- '--assemble %s --metadata=1.2 --name %s --run --force --update=%s %s\n' \
		"$1" "$2" "$3" "$4"
}

# md_zero_re prints the extended regular expression of the record of
# Md.ZeroSuperblock's command (agent/cnagent/md.go) over the dm device <dm
# name>: the mode word, the 1.2 superblock format (mdFormatArgs), then the
# member alone, at the line's end.
md_zero_re() { # dm name
	printf '^mdadm --zero-superblock --metadata=1\\.2 /dev/mapper/%s$\n' "$1"
}

# ---------------------------------------------------------------------------
# Host emulation (cnagent_integtest.md, Topology): the host role is plain
# nvme-tcp with one fixed hostnqn, and smoke's second host a second one,
# cross-connected from whichever VM the case names.
# ---------------------------------------------------------------------------

# host_id mirrors common.NvmeHostId — see the dn suite's copy. The host
# identity shares each VM with two agents that connect under their own
# hostnqns, so the node-wide /etc/nvme/hostid must never be left implicit.
host_id() { "$CTL_CN" host-id --hostnqn "$1"; }

# host_connect connects the emulated host, under HOST_NQN or the host NQN
# given, with the host id derived from it.
host_connect() { # hostvm cnidx nqn [hostnqn]
	local hid hnqn=${4:-$HOST_NQN}
	hid=$(host_id "$hnqn")
	sshv "$1" "nvme connect -t tcp -a ${IP[$2]} -s $TR_SVC_ID -n '$3' --hostnqn '$hnqn' --hostid '$hid'"
}

host_disconnect() { # hostvm nqn
	sshv_ok "$1" "nvme disconnect -n '$2' || true"
}

# host_refused connects the emulated host, under HOST_NQN or the host NQN
# given, to a subsystem that must not admit it and asserts the refusal by its
# cause, not by the connect's exit status: nvmet's own kernel-log line naming
# this host and this subsystem, behind a marker written just before the
# attempt, and then no path on the host. A connect that fails for another
# reason — a subsystem off the port, a broken host identity — leaves no such
# line, and nvme-cli's status cannot tell the two apart.
host_refused() { # hostvm cnidx nqn label [hostnqn]
	local mark i got=live hnqn=${5:-$HOST_NQN}
	mark="dnv-cn-it $TRACE $(date +%s%N)"
	helper "$2" "kmsg_mark '$mark'"
	if host_connect "$1" "$2" "$3" "$hnqn"; then
		die "$4: the host connected to $3, which does not admit it"
	fi
	assert_eq "$(helper "$2" "kmsg_refused '$mark' '$hnqn' '$3'")" yes \
		"$4: nvmet refused the host by admission"
	for ((i = 0; i < 10; i++)); do
		got=$(host_state "$1" "$3" "$2")
		if [ "$got" = none ]; then
			break
		fi
		sleep 0.5
	done
	assert_eq "$got" none "$4: the host holds no path to $3"
}

host_state() { # hostvm nqn cnidx
	helper "$1" "path_field '$2' '${IP[$3]}' State"
}

host_ana() { # hostvm nqn cnidx
	helper "$1" "ana_state '$2' '${IP[$3]}'"
}

host_wait_ana() { # hostvm nqn cnidx want secs
	helper "$1" "wait_ana '$2' '${IP[$3]}' '$4' '$5'" ||
		die "the host path to cn$3 never reached ANA state '$4'"
}

# leg_ana is the same probe one hop down: the ANA state a CN sees on its own
# connection to one side of a leg.
leg_ana() { # cnvm sp leg cn dnidx
	local nqn
	nqn=$(side_to_cn_nqn "$CLUSTER" "$2" "$3" "$4")
	helper "$1" "ana_state '$nqn' '${IP[$5]}'"
}

leg_state() { # cnvm sp leg cn dnidx
	local nqn
	nqn=$(side_to_cn_nqn "$CLUSTER" "$2" "$3" "$4")
	helper "$1" "path_field '$nqn' '${IP[$5]}' State"
}

# leg_wait_ana waits for one leg's path on one CN to reach an ANA state. In a
# failover it is the ordering barrier of cnagent_integtest.md, Conventions,
# Sides first: a promote that converges before its legs have optimized paths
# finds them unavailable (cnagent.md CN12) and fails the md
# assembly of its own converge. Once they are optimized, a read names the
# groups' absent arrays and the worker's re-send on that code finishes the
# assembly (cnagent.md CN12, CN30), but case A's promote stage asserts its
# md rows OK on the promote's reply and both --assembles in that one
# converge, which holds only behind the barrier. Case A's lateflip stage
# promotes before any side flips on purpose and calls this afterwards, only
# to wait for the flips to land.
leg_wait_ana() { # cnvm sp leg cn dnidx want secs
	local nqn
	nqn=$(side_to_cn_nqn "$CLUSTER" "$2" "$3" "$4")
	helper "$1" "wait_ana '$nqn' '${IP[$5]}' '$6' '$7'" ||
		die "cn$4's path to dn$5 of leg $3 never reached ANA state '$6'"
}

# leg_wait_not_live is leg_wait_ana's negative twin and the only barrier in the
# suite that waits for a path to DIE. It exists for the partition stages (case
# T's S4, case A's degrade): an ANA probe is the wrong instrument there,
# because a leg is connected with ctrl_loss_tmo = -1 (agent/nvmehost.go) and a
# partitioned DN answers its reconnects with nothing at all — no DNR refusal,
# which is what deletes a controller whatever that timeout says (case T's
# S2) — so its controller never goes away and its per-path ana_state attribute
# keeps reading whatever the last ANA log carried, while `State` moves to
# `connecting` within one keep-alive interval. The polling itself is the
# VM's (one ssh round trip, not one per sample), exactly as wait_ana's is.
leg_wait_not_live() { # cnvm sp leg cn dnidx secs
	local nqn
	nqn=$(side_to_cn_nqn "$CLUSTER" "$2" "$3" "$4")
	helper "$1" "wait_path_not_live '$nqn' '${IP[$5]}' '$6'" ||
		die "cn$4's path to dn$5 of leg $3 never left the 'live' state"
}

# leg_wait_live is leg_wait_not_live's positive twin: the barrier that a
# partitioned path came back (case A's degrade). It reads `State` for the
# same reason — ana_state kept reading `optimized` through the partition, so
# a wait on it passes at its first sample.
leg_wait_live() { # cnvm sp leg cn dnidx secs
	local nqn
	nqn=$(side_to_cn_nqn "$CLUSTER" "$2" "$3" "$4")
	helper "$1" "wait_path_live '$nqn' '${IP[$5]}' '$6'" ||
		die "cn$4's path to dn$5 of leg $3 never came back to 'live'"
}

# ---------------------------------------------------------------------------
# Data IO on the host VM: writes fsync, reads follow a cache drop, never
# iflag=/oflag= with the VM's own dd (dnagent_integtest.md, Assumptions and
# preflight checks); the IO that must be direct, isolation's writes,
# groupcut's read back and repair's badstop read of the host's MiB 0, goes
# through GNU dd, `gnudd`.
# ---------------------------------------------------------------------------

drop_caches() { sshv "$1" "sync; echo 3 > /proc/sys/vm/drop_caches"; }

# sha_range hashes a range of a device or file. The VM's shell runs the
# pipeline under pipefail, so a read that fails fails the call: the VM's dd
# exits non-zero on a read error, after writing what it read before it, and
# a caller that assigns the hash stops there rather than on a mismatch.
sha_range() { # vm path countMiB [skipMiB]
	sshv "$1" "set -o pipefail; dd if=$2 bs=1M count=$3 skip=${4:-0} status=none | sha256sum | cut -d' ' -f1"
}

# write_range's status is dd's: `&& sync`, never `; sync`, whose 0 would
# hide a write that failed (case A's degrade waits on one in the background).
write_range() { # vm src dst countMiB [seekMiB]
	sshv "$1" "dd if=$2 of=$3 bs=1M count=$4 seek=${5:-0} conv=fsync status=none && sync"
}

make_pattern() { # vm path countMiB
	sshv "$1" "dd if=/dev/urandom of=$2 bs=1M count=$3 conv=fsync status=none"
}

# ---------------------------------------------------------------------------
# The --req request files (cnagent_integtest.md, The driver: `cnagentctl`)
# ---------------------------------------------------------------------------
#
# SyncupCntlrRequest is far too deep for flags, so every converge is a
# protojson file under $WORK **on the driver** (cnagentctl runs here, not on
# the VMs). A case writes the file once with req_none/req_raid1 and from then
# on edits only the fields that change with req_set (cnagent_integtest.md,
# The driver: `cnagentctl`): revision, sp_level,
# cntlr.primary, ns_list[].suspended, and the clone and xfer lists.
#
# protojson wants original snake_case names, 64-bit integers as decimal strings
# and enum value names; the id_to_slice key is sprintf("%016x", slice_id) per
# architecture.md, `service ControllerNodeAgent`, and the nqn_to_subsystem
# key is the literal NQN.

req_tr() { # traddr
	printf '{"tr_type": "tcp", "adr_fam": "ipv4", "tr_addr": "%s", "tr_svc_id": "%s"}' \
		"$1" "$TR_SVC_ID"
}

req_cntlr() { # cnidx cntlid_slot primary
	printf '{"addr_port": "%s:%s", "nvme_tr_conf": %s, "cntlid_slot": %s, "primary": %s, "disabled": false}' \
		"${IP[$1]}" "$CN_GRPC_PORT" "$(req_tr "${IP[$1]}")" "$2" "$3"
}

# req_side renders one Side. provisioned is always true here: dn_side has
# already run the two-phase provisioning of architecture.md,
# Side provisioning protocol, before any CN sees the side, so
# the desired state the sp-worker would publish at this point already carries
# its flip. Without the flag every leg would be provisioning-deferred and the
# cases would build the error-backed shape of cnagent.md CN9, CN16 rule 0 and
# CN17 — each td's
# dm-error, the ns-devs on it and any transfer's `CnXferFinalName` as an error
# table — instead of their real stacks.
req_side() { # sideid dnidx
	printf '{"side_id": "%s", "addr_port": "%s:%s", "cntlid_slot": 0, "nvme_tr_conf": %s, "provisioned": true}' \
		"$(d16 "$1")" "${IP[$2]}" "$DN_GRPC_PORT" "$(req_tr "${IP[$2]}")"
}

req_leg() { # legid leg_idx side_json…
	local leg=$1 idx=$2
	shift 2
	printf '{"leg_id": "%s", "leg_idx": %s, "side_list": [%s]}' \
		"$(d16 "$leg")" "$idx" "$(join_json "$@")"
}

req_grp() { # grpid ext_cnt meta_blocks data_blocks leg_json…
	local grp=$1 ext=$2 meta=$3 data=$4
	shift 4
	printf '{"grp_id": "%s", "ext_cnt": "%s", "meta_blocks": "%s", "data_blocks": "%s", "leg_list": [%s]}' \
		"$(d16 "$grp")" "$ext" "$meta" "$data" "$(join_json "$@")"
}

# created defaults to false — the state a td is in between CreateThinDevice
# and the sp-worker's materialization flip (dnv-worker.md RW19). A
# request carrying `created: true` is the one a real worker publishes after
# the flip, and the agent then sends no pool message for that td at all;
# flip_created plays that flip after a primary's build (cnagent_integtest.md,
# Conventions, The created flip).
req_td() { # tdid dev_id ori_id [created]
	printf '{"td_id": "%s", "dev_id": %s, "ori_id": %s, "size": "%s", "created": %s}' \
		"$(d16 "$1")" "$2" "$3" "$TD_SIZE" "${4:-false}"
}

# req_ns renders one Namespace. nguid is always the uuid with the dashes
# removed.
req_ns() { # nsid ns_idx tdid uuid suspended
	printf '{"ns_id": "%s", "ns_idx": %s, "td_id": "%s", "dev_uuid": "%s", "dev_nguid": "%s", "suspended": %s}' \
		"$(d16 "$1")" "$2" "$(d16 "$3")" "$4" "${4//-/}" "$5"
}

# req_subsys renders one Subsystem. serial/model are what the gateway stamps
# per [D2]; the agent consumes them verbatim.
req_subsys() { # ssid allowed_hosts_json ns_json…
	local ss=$1 hosts=$2
	shift 2
	printf '{"ss_id": "%s", "serial": "%s", "model": "dnv", "allowed_hosts": %s, "ns_list": [%s]}' \
		"$(d16 "$ss")" "$(hex16 "$ss")" "$hosts" "$(join_json "$@")"
}

# req_xfer renders one Transfer with own_identity set, as CreateTransfer
# sets it on every new transfer (cnagent.md CN17).
req_xfer() { # xferid ori_nqn ori_ns_idx allowed_hosts_json auto_suspend
	printf '{"xfer_id": "%s", "ori_nqn": "%s", "ori_ns_idx": %s, "allowed_hosts": %s, "auto_suspend": %s, "own_identity": true}' \
		"$(d16 "$1")" "$2" "$3" "$4" "$5"
}

# The Clone record carries no chunk count (architecture.md, Clones): how many
# chunks a clone holds is how many CloneBitmap keys it has. cnagentctl parses
# this request with strict protojson, so a leftover "bm_cnt" key would fail
# the call outright rather than being ignored. meta_grp is the clone's clone
# meta group (architecture.md, Terminology and object model), one req_grp
# whose legs and sides the case provisions as it does a slice's.
req_clone() { # cloneid src_nqn src_vm dst_tdid auto_resume grp_json
	printf '{"clone_id": "%s", "src_tr_conf_list": [%s], "src_nqn": "%s", "src_ns_idx": 1, "src_slice_cnt": 1, "src_stripe_size": "%s", "src_block_size": "%s", "dst_td_id": "%s", "dm_clone_conf": {"hydration_threshold": %s, "hydration_batch_size": 1}, "auto_resume": %s, "meta_grp": %s}' \
		"$(d16 "$1")" "$(req_tr "${IP[$3]}")" "$2" "$STRIPE_SIZE" \
		"$BLOCK_SIZE" "$(d16 "$4")" "$CLONE_HYDR_THRESHOLD" "$5" "$6"
}

join_json() {
	local IFS=,
	printf '%s' "$*"
}

# req_none writes a whole request file (cnagent_integtest.md,
# The driver: `cnagentctl`): the S-shaped RedundNone SP, one
# primary cntlr, one td, one subsystem with one namespace. allowed_hosts is
# the emulated host role's NQN: every case that builds this subsystem connects
# that host to it, and an empty list would admit no host (cnagent.md CN16).
req_none() { # file cnidx dnidx sp cntlr slot ss_nqn uuid suspended
	local file=$1 cn=$2 dn=$3 sp=$4 cntlr=$5 slot=$6 nqn=$7 uuid=$8 susp=$9
	cat >"$file" <<EOF
{
  "cluster_id": "$(d16 "$CLUSTER")", "cn_id": "$(d16 "${CNID[$cn]}")",
  "cntlr_pointer": {"sp_id": "$(d16 "$sp")", "cntlr_id": "$(d16 "$cntlr")"},
  "revision": "0",
  "bdev_conf": {
    "dm_pool_conf": {"data_block_size": "$BLOCK_SIZE",
                     "low_water_mark_pct": $LOW_WATER_PCT},
    "dm_raid0_conf": {"stripe_size": "$STRIPE_SIZE"},
    "redund_conf": {"redund_none": {}}
  },
  "sp_level": "SP_LEVEL_READWRITE",
  "cntlr": $(req_cntlr "$cn" "$slot" true),
  "id_to_slice": {
    "$(hex16 "$S_SLICE")": {
      "slice_idx": 0,
      "meta_grp_list": [$(req_grp "$S_MGRP" 1 "$NONE_META_BLOCKS" "$NONE_EXT1_DATA" \
		"$(req_leg "$S_MLEG" 0 "$(req_side "$S_MSIDE" "$dn")")")],
      "data_grp_list": [$(req_grp "$S_DGRP" 2 "$NONE_META_BLOCKS" "$NONE_EXT2_DATA" \
			"$(req_leg "$S_DLEG" 0 "$(req_side "$S_DSIDE" "$dn")")")]
    }
  },
  "td_list": [$(req_td "$S_TD" 1 0)],
  "nqn_to_subsystem": {
    "$nqn": $(req_subsys "$S_SS" "[\"$HOST_NQN\"]" \
			"$(req_ns "$S_NS" 1 "$S_TD" "$uuid" "$susp")")
  }
}
EOF
}

# req_raid1 writes the A-shaped request: md-raid1 meta and data groups whose
# legs live one per DN, and one cntlr that is either the primary or a standby.
# allowed_hosts is the emulated host role's NQN (cnagent.md CN16).
req_raid1() { # file cnidx sp cntlr slot primary ss_nqn uuid
	local file=$1 cn=$2 sp=$3 cntlr=$4 slot=$5 primary=$6 nqn=$7 uuid=$8
	cat >"$file" <<EOF
{
  "cluster_id": "$(d16 "$CLUSTER")", "cn_id": "$(d16 "${CNID[$cn]}")",
  "cntlr_pointer": {"sp_id": "$(d16 "$sp")", "cntlr_id": "$(d16 "$cntlr")"},
  "revision": "0",
  "bdev_conf": {
    "dm_pool_conf": {"data_block_size": "$BLOCK_SIZE",
                     "low_water_mark_pct": $LOW_WATER_PCT},
    "dm_raid0_conf": {"stripe_size": "$STRIPE_SIZE"},
    "redund_conf": {"redund_md_raid1":
                    {"bitmap_chunk_block_cnt": "$BM_CHUNK_BLOCKS"}}
  },
  "sp_level": "SP_LEVEL_READWRITE",
  "cntlr": $(req_cntlr "$cn" "$slot" "$primary"),
  "id_to_slice": {
    "$(hex16 "$A_SLICE")": {
      "slice_idx": 0,
      "meta_grp_list": [$(req_grp "$A_MGRP" 1 "$RAID1_META_BLOCKS" "$RAID1_EXT1_DATA" \
		"$(req_leg "${A_MLEG[1]}" 0 "$(req_side "${A_MSIDE[1]}" 1)")" \
		"$(req_leg "${A_MLEG[2]}" 1 "$(req_side "${A_MSIDE[2]}" 2)")")],
      "data_grp_list": [$(req_grp "$A_DGRP" 2 "$RAID1_META_BLOCKS" "$RAID1_EXT2_DATA" \
			"$(req_leg "${A_DLEG[1]}" 0 "$(req_side "${A_DSIDE[1]}" 1)")" \
			"$(req_leg "${A_DLEG[2]}" 1 "$(req_side "${A_DSIDE[2]}" 2)")")]
    }
  },
  "td_list": [$(req_td "$A_TD" 1 0)],
  "nqn_to_subsystem": {
    "$nqn": $(req_subsys "$A_SS" "[\"$HOST_NQN\"]" \
			"$(req_ns "$A_NS" 1 "$A_TD" "$uuid" false)")
  }
}
EOF
}

# req_set edits one request file in place. Only the fields a step changes are
# ever touched (cnagent_integtest.md, The driver: `cnagentctl`), which is why
# the edit is a jq assignment and not a
# regenerated file.
req_set() { # file jq-filter
	local tmp="$1.tmp"
	"$JQ" "$2" "$1" >"$tmp" || die "editing $1 failed: $2"
	mv "$tmp" "$1"
}

# flip_created plays the sp worker's created flip (dnv-worker.md RW19;
# cnagent_integtest.md, Conventions, The created flip): every td whose thin
# rows in the primary's reply <json> all read RES_STATUS_OK, one for each
# slice of the first request file, is set `created` in every request file
# given, and the change goes out with each file's next syncup. A td the
# reply does not carry whole and OK is left as it is, and a reply that
# completes no td fails the stage, since each caller follows a build that
# must have completed its td.
flip_created() { # json file…
	local json=$1 n ids f
	shift
	n=$("$JQ" '.id_to_slice | length' "$1") ||
		die "flip_created: the slices of $1 do not read"
	ids=$(printf '%s' "$json" | "$JQ" -c --argjson n "$n" '
		[(.cntlr_info.td_id_to_thin_info // {}) | to_entries[]
		 | select((.value.slice_id_to_dm_thin // {})
			| length == $n and all(.[]; .status == "RES_STATUS_OK"))
		 | .key]') || die "flip_created: the primary's reply does not parse"
	[ "$ids" != "[]" ] ||
		die "flip_created: the primary's reply completes no td"
	for f; do
		req_set "$f" "$ids"' as $ids | .td_list |= map(.td_id as $t
			| if any($ids[]; . == $t) then .created = true else . end)'
	done
}

# cn_syncup_cntlr posts one request file at the CN's current revision. The
# caller bumps the counter first, in the parent shell (cnagent_integtest.md,
# Conventions, Revisions), so this is safe
# inside a command substitution. Extra arguments go to cnagentctl.
cn_syncup_cntlr() { # cnidx file [cnagentctl args...]
	req_set "$2" ".revision = \"${CNREV[$1]}\""
	cnctl "$1" syncup-cntlr --req "$2" "${@:3}"
}

# ---------------------------------------------------------------------------
# The VM helper. Shipped to /var/tmp (outside $WORK, which cleanup removes) so
# the quoting of the probing/teardown loops lives in one readable place.
# ---------------------------------------------------------------------------

# udev_rules_source prints the helper's copy of the udev rules: one
# UDEV_RULES entry per file of $UDEV_SRC, keyed by its name, holding its
# text. It fails when $UDEV_SRC holds no rule file.
udev_rules_source() {
	local f
	printf 'declare -A UDEV_RULES=()\n'
	for f in "$UDEV_SRC"/*.rules; do
		[ -f "$f" ] || {
			echo "udev_rules_source: no rule file in $UDEV_SRC" >&2
			return 1
		}
		printf 'UDEV_RULES[%q]=%q\n' "${f##*/}" "$(cat "$f")"
	done
}

vm_helper_source() {
	cat <<'HELPER_EOF'
#!/usr/bin/env bash
# Shipped by integtest/cnagent_test.sh. Most functions are best-effort by
# design, the cleanup above all, which must survive a crashed prior run.
# Several whose answer a stage asserts on are not, so that a read that did not
# answer never passes for a node with nothing to report: among them the log
# readers, the lost clone source's verbs, the md-refusal stage's reads and
# case T's writer reads, whose comments say what each does when a read fails.
WORK=/var/tmp/dnv-cn-integtest
DN_LOG=$WORK/dn-agent.log
CN_LOG=$WORK/cn-agent.log
NVMET=/sys/kernel/config/nvmet
# nvmet's debug directory, which a kernel built with
# CONFIG_NVME_TARGET_DEBUGFS makes: one directory per subsystem, named by its
# NQN, and in it one ctrl<cntlid> directory per nvmet connection, whose file
# hostnqn names the host (cnagent.md CN33).
DBG_NVMET=/sys/kernel/debug/nvmet
NQN_PREFIX=nqn.2024-01.io.dnv
NQN_IT_PREFIX=nqn.2024-01.io.dnv-it
UDEV_DIR=/etc/udev/rules.d
# TR_SVC_ID mirrors the driver's constant of the same name: the nvme-tcp port
# every agent listens on, and so the only port the partition stages block
# (case T's S4, case A's degrade).
# It is duplicated here because this heredoc is quoted — nothing of the
# driver's expands into it — and a partition aimed at the wrong port would
# black-hole nothing and report success.
TR_SVC_ID=4200
# The case-T fault-injection state files, all under /var/tmp rather than $WORK
# so the end-of-run `rm -rf $WORK` is not what releases them: cleanup_phase1 is
# (see unpin_all / stop_writer).
PIN_PREFIX=/var/tmp/dnv-it-pin
WRITER_FLAG=/var/tmp/dnv-it-writer.run
WRITER_PID=/var/tmp/dnv-it-writer.pid
WRITER_RES=/var/tmp/dnv-it-writer.res

subsys_json() {
	local json
	json=$(nvme list-subsys -o json 2>/dev/null)
	[ -n "${json//[[:space:]]/}" ] || json='[]'
	printf '%s' "$json"
}

# path_field <nqn> <traddr> <field> — one field of the path a host holds to
# one target address, e.g. State (live/connecting) or Name.
path_field() {
	subsys_json | jq -r --arg nqn "$1" --arg a "$2" --arg f "$3" '
	    [ .. | objects | select(has("NQN") and .NQN == $nqn) | .Paths[]?
	      | select([.Address | split(",")[] | select(startswith("traddr="))]
	               == ["traddr=" + $a])
	      | .[$f] ] | first // "none"'
}

# queue_count <nqn> <traddr> — the queues, IO queues plus the admin queue,
# of the controller this host holds to one target address, or "none".
queue_count() {
	local ctrl
	ctrl=$(path_field "$1" "$2" Name)
	[ "$ctrl" != none ] || {
		echo none
		return 0
	}
	cat /sys/class/nvme/"$ctrl"/queue_count 2>/dev/null || echo none
}

# leg_queue_counts — the distinct queue counts of every controller this node
# holds to a disk node's side export (kind 2 NQNs), one per line.
leg_queue_counts() {
	local c nqn
	for c in /sys/class/nvme/nvme*; do
		[ -e "$c/subsysnqn" ] || continue
		nqn=$(cat "$c/subsysnqn" 2>/dev/null) || continue
		case "$nqn" in
		"$NQN_PREFIX":2:*) cat "$c/queue_count" 2>/dev/null ;;
		esac
	done | sort -u
}

# ana_state <nqn> <traddr> — the ANA state of the path this host holds to one
# target address. nvme-cli 2.16's `list-subsys -o json` does not carry it
# (only `show-topology` does, keyed by namespace), so it is read straight off
# the per-path sysfs attribute of the controller list-subsys names.
ana_state() {
	local ctrl attr
	ctrl=$(path_field "$1" "$2" Name)
	[ "$ctrl" != none ] || {
		echo none
		return 0
	}
	for attr in /sys/class/nvme/"$ctrl"/nvme*n*/ana_state; do
		[ -r "$attr" ] || continue
		cat "$attr"
		return 0
	done
	echo none
}

wait_ana() { # <nqn> <traddr> <want> <secs>
	local got=none i
	for ((i = 0; i < $4 * 2; i++)); do
		got=$(ana_state "$1" "$2")
		if [ "$got" = "$3" ]; then
			echo "$got"
			return 0
		fi
		sleep 0.5
	done
	echo "ana state via $2 is '$got', want '$3'" >&2
	return 1
}

# wait_path_not_live <nqn> <traddr> <secs> — polls one path's State until it is
# anything but `live`, and prints what it became. See leg_wait_not_live on the
# driver for why State and not ana_state.
wait_path_not_live() {
	local got=none i
	for ((i = 0; i < $3 * 2; i++)); do
		got=$(path_field "$1" "$2" State)
		if [ "$got" != live ]; then
			echo "$got"
			return 0
		fi
		sleep 0.5
	done
	echo "the path via $2 is still '$got' after $3s" >&2
	return 1
}

# wait_path_live <nqn> <traddr> <secs> — wait_path_not_live's positive twin:
# polls one path's State until it is `live` again, and prints it.
wait_path_live() {
	local got=none i
	for ((i = 0; i < $3 * 2; i++)); do
		got=$(path_field "$1" "$2" State)
		if [ "$got" = live ]; then
			echo "$got"
			return 0
		fi
		sleep 0.5
	done
	echo "the path via $2 is '$got' after $3s" >&2
	return 1
}

# wait_write_blocked <dev> <secs> — polls until the dd writing to <dev> sits
# in uninterruptible sleep (a `D` in ps's stat column), i.e. its IO has not
# come back yet, and prints that stat. Case A's degrade reads it on the host
# VM for the background write the partition is there to catch. It matches the
# dd's own `of=<dev>` argument in D state: the `bash -c` wrapper around it
# carries the same argument but only ever sleeps interruptibly. It screens
# rather than proves: a write to a live array sits in D for milliseconds,
# which a 0.2 s poll rarely lands in, and one caught there passes the stage
# only if its ssh session is still running at the kill -0 that follows.
wait_write_blocked() {
	local st i
	for ((i = 0; i < $2 * 5; i++)); do
		st=$(ps -eo stat=,args= 2>/dev/null |
			awk -v w="of=$1" '$1 ~ /^D/ && index($0, w) { print $1; exit }')
		if [ -n "$st" ]; then
			echo "$st"
			return 0
		fi
		sleep 0.2
	done
	echo "no write to $1 in D state on this VM after $2s" >&2
	return 1
}

wait_dev() { # <path> <secs>
	local i
	for ((i = 0; i < $2 * 2; i++)); do
		if [ -e "$1" ]; then
			echo "$1"
			return 0
		fi
		sleep 0.5
	done
	echo "device $1 did not appear within $2s" >&2
	return 1
}

# write_probe <dev> <seekMiB> — prints ok or eio. The [D11] readonly table
# errors writes; conv=fsync is what turns that into a non-zero dd
# (cnagent_integtest.md, Lab facts).
write_probe() {
	if dd if=/dev/zero of="$1" bs=1M count=1 seek="$2" conv=fsync \
		status=none 2>/dev/null; then
		echo ok
	else
		echo eio
	fi
}

# zero_probe <dev> <skipMiB> <countMiB> — prints zeros or data.
zero_probe() {
	local tmp=/var/tmp/dnv-cn-zero.$$ out=data
	dd if=/dev/zero of="$tmp" bs=1M count="$3" status=none 2>/dev/null
	if dd if="$1" bs=1M skip="$2" count="$3" status=none 2>/dev/null |
		cmp -s - "$tmp"; then
		out=zeros
	fi
	rm -f "$tmp"
	echo "$out"
}

# dm_state <name> — live, suspended or missing.
dm_state() {
	local attr
	attr=$(dmsetup info -c --noheadings -o attr "$1" 2>/dev/null | tr -d ' ')
	case "$attr" in
	"") echo missing ;;
	*s*) echo suspended ;;
	*) echo live ;;
	esac
}

dm_table() { dmsetup table "$1" 2>/dev/null || echo MISSING; }

# dm_devno <name> — the major:minor of one dm device. dm tables reference
# their backing devices this way, so it is what a backing assertion compares.
dm_devno() {
	local mm
	mm=$(dmsetup info -c --noheadings -o major,minor "$1" 2>/dev/null | tr -d ' ')
	if [ -n "$mm" ]; then echo "$mm"; else echo none; fi
}

# dm_backing <name> — the device a single-target linear or flakey table points
# at: `0 <len> linear <major:minor> <offset>` and `0 <len> flakey <major:minor>
# …` both carry it in field 4. A dm-clone's table, `0 <len> clone <metadata
# major:minor> <destination> <source> <region size> …`, carries its metadata
# device there.
dm_backing() { dm_table "$1" | awk '{print $4}'; }

# dm_wsect <name> — the sectors written to one dm device since it was
# created, field 7 of its /sys/block stat. It fails, saying so, when the
# name is no dm device or the count does not read as a number.
dm_wsect() {
	local dmk wsect
	dmk=$(readlink -f "/dev/mapper/$1" 2>/dev/null) || dmk=""
	dmk=${dmk##*/}
	case "$dmk" in
	dm-*) ;;
	*)
		echo "dm_wsect: /dev/mapper/$1 is not a dm device" >&2
		return 1
		;;
	esac
	wsect=$(awk '{print $7}' "/sys/block/$dmk/stat") || return 1
	case "$wsect" in
	'' | *[!0-9]*)
		echo "dm_wsect: $dmk's write sector count reads '$wsect'" >&2
		return 1
		;;
	esac
	echo "$wsect"
}

# dm_wquiet <dm name> — the sectors written to a dm device, read twice a
# second apart with its count of writes in flight beside each read: it
# prints the count when both reads agree and no write was in flight at
# either, and "busy <sectors> <in flight> <sectors> <in flight>" otherwise. A
# dm device counts in flight every write it has started and not ended, so a
# copy write a token bucket holds back shows there (clone_xfer's stage 5d).
dm_wquiet() {
	local dmk w1 f1 w2 f2
	dmk=$(readlink -f "/dev/mapper/$1" 2>/dev/null) || dmk=""
	dmk=${dmk##*/}
	case "$dmk" in
	dm-*) ;;
	*)
		echo "dm_wquiet: /dev/mapper/$1 is not a dm device" >&2
		return 1
		;;
	esac
	w1=$(awk '{print $7}' "/sys/block/$dmk/stat") || return 1
	f1=$(awk '{print $2}' "/sys/block/$dmk/inflight") || return 1
	sleep 1
	w2=$(awk '{print $7}' "/sys/block/$dmk/stat") || return 1
	f2=$(awk '{print $2}' "/sys/block/$dmk/inflight") || return 1
	case "$w1$f1$w2$f2" in
	'' | *[!0-9]*)
		echo "dm_wquiet: $dmk reads '$w1' '$f1' '$w2' '$f2'" >&2
		return 1
		;;
	esac
	if [ "$w1" = "$w2" ] && [ "$f1" = 0 ] && [ "$f2" = 0 ]; then
		echo "$w1"
	else
		echo "busy $w1 $f1 $w2 $f2"
	fi
}

# dm_discards <name> — one dm device's discards since it was created: the
# completed count and the sectors, fields 12 and 14 of its /sys/block stat,
# "<count> <sectors>". It fails as dm_wsect does.
dm_discards() {
	local dmk got
	dmk=$(readlink -f "/dev/mapper/$1" 2>/dev/null) || dmk=""
	dmk=${dmk##*/}
	case "$dmk" in
	dm-*) ;;
	*)
		echo "dm_discards: /dev/mapper/$1 is not a dm device" >&2
		return 1
		;;
	esac
	got=$(awk '{print $12, $14}' "/sys/block/$dmk/stat") || return 1
	if ! [[ "$got" =~ ^[0-9]+\ [0-9]+$ ]]; then
		echo "dm_discards: $dmk's discard counters read '$got'" >&2
		return 1
	fi
	echo "$got"
}

# pool_status <pool> — one thin pool's status line, read with --noflush so
# that the read commits nothing (dnagent.md SH17); MISSING when it does not
# read.
pool_status() { dmsetup status --noflush "$1" 2>/dev/null || echo MISSING; }

# pool_used <pool> — the data blocks one thin pool maps: the used half of
# the data pair its status line carries after the transaction and the
# metadata pair (common.ParseThinPoolStatus). It fails, saying so, when the
# line carries no such pair.
pool_used() {
	local st used
	if ! st=$(dmsetup status --noflush "$1" 2>&1); then
		echo "pool_used: the status of $1 does not read: $st" >&2
		return 1
	fi
	used=$(printf '%s\n' "$st" | awk '{
		for (i = 1; i <= NF; i++)
			if ($i == "thin-pool") { split($(i + 3), p, "/"); print p[1]; exit }
	}')
	case "$used" in
	'' | *[!0-9]*)
		echo "pool_used: the status of $1 reads '$st'" >&2
		return 1
		;;
	esac
	echo "$used"
}

# open_rc <name> — the exit status of a bounded 512-byte read of one dm device,
# after a cache drop so the read has to reach the target. 0 means the device
# served it, **124 means the read BLOCKED** — the uninterruptible D state a
# dm-suspended device puts any opener into — and anything else is an IO error.
# A parked ns-dev (architecture.md, Namespace suspend semantics) must give an
# IO error, promptly; that difference is
# the whole reason the park replaced the suspension. No iflag=/oflag= here:
# the VMs' uutils dd mis-handles direct IO
# (dnagent_integtest.md, Assumptions and preflight checks).
#
# `timeout 5 dd` is NOT enough and must not be "simplified" back to it
# (measured on the lab kernel): against a dm-suspended device `timeout` fires,
# its SIGTERM does nothing to a task in uninterruptible sleep, and `timeout`
# then waits for that child — so the helper blocks until somebody resumes the
# device, and a regression would HANG the suite instead of failing it. The
# reader therefore runs detached and its status arrives through a file; after
# the deadline this returns 124 and leaves the wedged `dd` for
# `resume_suspended` to release at cleanup.
open_rc() {
	local out=/tmp/dnv-open-rc.$$ i
	rm -f "$out"
	# `drop_caches` alone, deliberately: it drops CLEAN pages, which is all a
	# raw dm device this suite only ever reads can hold, and it is what makes
	# the read below reach the target. A `sync` here would be the one call in
	# the function that no deadline covers — `timeout` cannot end a task in
	# uninterruptible sleep, which is the whole finding recorded above — so on
	# the very regression this helper reports it would hang ahead of the
	# bounded reader.
	echo 3 >/proc/sys/vm/drop_caches 2>/dev/null
	# The stdout/stderr redirection on the GROUP is load-bearing, not tidiness:
	# every caller reads this function through `$(…)`, and command substitution
	# waits for EOF on its pipe — which a background child still holding that
	# fd never gives. Redirecting only `dd` leaves the subshell holding it, and
	# the `$(…)` blocks exactly as long as the read does.
	{
		dd if="/dev/mapper/$1" of=/dev/null bs=512 count=1 status=none
		echo $? >"$out"
	} >/dev/null 2>&1 &
	for ((i = 0; i < 50; i++)); do
		[ -s "$out" ] && break
		sleep 0.1
	done
	if [ -s "$out" ]; then
		cat "$out"
	else
		echo 124
	fi
	rm -f "$out"
	return 0
}

ss_attr() { cat "$NVMET/subsystems/$1/$2" 2>/dev/null || echo MISSING; }

ns_attr() { cat "$NVMET/subsystems/$1/namespaces/$2/$3" 2>/dev/null || echo MISSING; }

allowed_hosts() { ls "$NVMET/subsystems/$1/allowed_hosts" 2>/dev/null || true; }

port_linked() {
	if [ -e "$NVMET/ports/1/subsystems/$1" ]; then echo linked; else echo no; fi
}

# foreign_subsys_add <nqn> [device_path] — an nvmet subsystem made by hand,
# as an operator's own export is: its model the kernel's default and, with a
# device path, one namespace over that path, not enabled (nvmet checks the
# path only at the enable). Fails when a step fails.
foreign_subsys_add() {
	mkdir "$NVMET/subsystems/$1" || return 1
	if [ -n "${2:-}" ]; then
		mkdir "$NVMET/subsystems/$1/namespaces/1" || return 1
		echo "$2" >"$NVMET/subsystems/$1/namespaces/1/device_path" ||
			return 1
	fi
	echo added
}

# unset_subsys_add <nqn> — the shape a cn converge cut off between its
# namespace mkdir and its device_path write leaves: dnv's model ("dnv",
# common.NvmeModel) and one namespace whose device was never written, which
# the kernel reads back as "(null)". Fails when a step fails.
unset_subsys_add() {
	mkdir "$NVMET/subsystems/$1" || return 1
	echo dnv >"$NVMET/subsystems/$1/attr_model" || return 1
	mkdir "$NVMET/subsystems/$1/namespaces/1" || return 1
	echo added
}

# host_link_add <nqn> <hostnqn> — admit one host to a subsystem made by hand:
# the host's directory under hosts, made when missing, and the subsystem's
# link to it. The link is made in allowed_hosts, so it leaves the subsystem
# directory's time as it is. Fails when a step fails.
host_link_add() {
	[ -d "$NVMET/hosts/$2" ] || mkdir "$NVMET/hosts/$2" || return 1
	ln -s "$NVMET/hosts/$2" "$NVMET/subsystems/$1/allowed_hosts/$2" ||
		return 1
	echo linked
}

# host_link_drop <hostnqn> — the host directory host_link_add made, once no
# subsystem links it. Best-effort.
host_link_drop() { rmdir "$NVMET/hosts/$1" 2>/dev/null || true; }

# subsys_mtime <nqn> — a subsystem directory's time in whole seconds. stat
# looks up the directory alone, so it leaves that time where it is.
subsys_mtime() { stat -c %Y "$NVMET/subsystems/$1"; }

# subsys_present <nqn> — yes/no.
subsys_present() {
	if [ -d "$NVMET/subsystems/$1" ]; then echo yes; else echo no; fi
}

# subsys_age <nqn> — how many seconds old a subsystem directory is by this
# node's clock, the one the agent judges it by.
subsys_age() {
	local t
	t=$(subsys_mtime "$1") || return 1
	echo $(($(date +%s) - t))
}

# hand_src_add <nqn> — a subsystem made by hand on this node's port 1, as
# another program's export is: a 64 MiB loop device under $WORK as its one
# namespace, any host admitted. Prints the loop device. Fails when a step
# fails.
hand_src_add() {
	local dir="$NVMET/subsystems/$1" img="$WORK/hand-src.img" dev
	truncate -s 64M "$img" || return 1
	dev=$(losetup -f --show "$img") || return 1
	mkdir "$dir" || return 1
	echo 1 >"$dir/attr_allow_any_host" || return 1
	mkdir "$dir/namespaces/1" || return 1
	echo "$dev" >"$dir/namespaces/1/device_path" || return 1
	echo 1 >"$dir/namespaces/1/enable" || return 1
	ln -s "$dir" "$NVMET/ports/1/subsystems/$1" || return 1
	echo "$dev"
}

# hand_src_drop <nqn> — hand_src_add undone: the subsystem, then its loop
# device and file. Best-effort.
hand_src_drop() {
	local dev
	drop_subsys_glob "$1"
	for dev in $(losetup -j "$WORK/hand-src.img" 2>/dev/null | cut -d: -f1); do
		losetup -d "$dev" 2>/dev/null
	done
	rm -f "$WORK/hand-src.img"
	return 0
}

# ctrl_hostnqns <nqn> — the host NQN of each controller this node holds of
# one subsystem, sorted, one per line; nothing when it holds none. Fails when
# a read fails.
ctrl_hostnqns() {
	local d c got
	for d in /sys/class/nvme-subsystem/*; do
		[ -e "$d/subsysnqn" ] || continue
		got=$(cat "$d/subsysnqn") || return 1
		[ "$got" = "$1" ] || continue
		for c in "$d"/nvme*; do
			case "${c##*/}" in nvme*[0-9]n* | nvme*c*) continue ;; esac
			[ -e "/sys/class/nvme/${c##*/}/hostnqn" ] || continue
			cat "/sys/class/nvme/${c##*/}/hostnqn" || return 1
		done
	done | LC_ALL=C sort
}

# dnv_subsys_add <nqn> — what a deletion leaves of a host-facing subsystem
# once its namespaces have gone: dnv's model ("dnv", common.NvmeModel) and no
# namespace; the caller links a host to it. Fails when a step fails.
dnv_subsys_add() {
	mkdir "$NVMET/subsystems/$1" || return 1
	echo dnv >"$NVMET/subsystems/$1/attr_model" || return 1
	echo added
}

# port_unlink <nqn> / port_relink <nqn> — take one exported subsystem's link
# into port 1 away, behind the dn agent's back, and put it back. While the
# link is gone and the port still listens, a host's reconnect to the
# subsystem is refused with DNR, and the host's kernel deletes the
# controller (cnagent.md CN10). Each fails when its step fails.
port_unlink() {
	rm "$NVMET/ports/1/subsystems/$1" || return 1
	echo unlinked
}
port_relink() {
	ln -s "$NVMET/subsystems/$1" "$NVMET/ports/1/subsystems/$1" || return 1
	echo linked
}

# kmsg_mark <text> — one line into the kernel log, so that a later read can
# start behind it.
kmsg_mark() { echo "$1" >/dev/kmsg; }

# kmsg_refused <mark> <hostnqn> <subsysnqn> — "yes" when nvmet has logged,
# behind the last <mark>, that it refused that host's Connect to that
# subsystem because the subsystem does not admit the host. It is the positive
# half of a refused connect: a connect that fails for any other reason — a
# subsystem that is not there or not on the port, a broken host identity —
# leaves no such line.
kmsg_refused() {
	if dmesg | awk -v m="$1" 'index($0, m) { buf = ""; f = 1; next }
		f { buf = buf $0 "\n" } END { printf "%s", buf }' |
		grep -qF "connect by host $2 for subsystem $3 not allowed"; then
		echo yes
	else
		echo no
	fi
}

# nvmet_cut_facts — "ok" when this node's kernel lets a cn agent cut a
# stray connection, else each fact that fails, joined by "; ": debugfs
# mounted at /sys/kernel/debug, nvmet's debug directory there, which the
# kernel option makes once nvmet is loaded, and no lockdown in force, under
# which the kernel refuses to open a connection's state file. A missing
# lockdown file reads as no lockdown, as the agent's start check reads it;
# the file is a securityfs file, so a lockdown on a node without securityfs
# mounted shows only as a refused cut. These are the facts the cn agent's
# start check reads (cnagent.md CN-CM2) save nvmet's configfs tree, which
# preflight checks on its own, read here in shell, as the agent binary
# reaches the VMs only at setup.
nvmet_cut_facts() {
	local why="" mode
	if [ ! -r /proc/mounts ]; then
		why="$why; /proc/mounts not read"
	elif ! awk '$2 == "/sys/kernel/debug" && $3 == "debugfs" { f = 1 }
		END { exit !f }' /proc/mounts; then
		why="$why; debugfs is not mounted at /sys/kernel/debug"
	fi
	[ -d "$DBG_NVMET" ] ||
		why="$why; no $DBG_NVMET: nvmet is built without CONFIG_NVME_TARGET_DEBUGFS or is not loaded"
	if [ -e /sys/kernel/security/lockdown ]; then
		mode=$(sed -n 's/.*\[\([a-z]*\)\].*/\1/p' /sys/kernel/security/lockdown 2>/dev/null)
		[ "$mode" = none ] || why="$why; lockdown is '${mode:-unread}'"
	fi
	if [ -z "$why" ]; then echo ok; else echo "${why#; }"; fi
}

# nvmet_conns <nqn> — the nvmet connections of one subsystem, from its
# directory under nvmet's debug directory: one line "ctrl<cntlid> <hostnqn>"
# each, sorted, nothing when it holds none. A connection whose directory goes
# between the listing and the read of its hostnqn is one that is gone. Fails,
# saying so, when the subsystem has no debug directory or a read fails, so
# that a read that did not answer never passes for no connection.
nvmet_conns() {
	local d="$DBG_NVMET/$1" c h out=""
	if [ ! -d "$d" ]; then
		echo "nvmet_conns: no debug directory $d" >&2
		return 1
	fi
	for c in "$d"/ctrl*; do
		[ -d "$c" ] || continue
		if ! h=$(cat "$c/hostnqn" 2>/dev/null); then
			[ -d "$c" ] || continue
			echo "nvmet_conns: reading $c/hostnqn failed" >&2
			return 1
		fi
		out="$out${c##*/} $h"$'\n'
	done
	printf '%s' "$out" | LC_ALL=C sort
}

# nvmet_conns_diag — every nvmet connection nvmet's debug directory shows,
# for the failure dump: one line "<subsystem> <ctrl dir> <hostnqn>
# state=<state>" each, or "no <dir>" when the kernel has no debug
# directory. Best-effort: a read that fails leaves its field empty.
nvmet_conns_diag() {
	local s c
	if [ ! -d "$DBG_NVMET" ]; then
		echo "no $DBG_NVMET"
		return 0
	fi
	for s in "$DBG_NVMET"/*/; do
		s=${s%/}
		for c in "$s"/ctrl*; do
			[ -d "$c" ] || continue
			echo "${s##*/} ${c##*/} $(cat "$c/hostnqn" 2>/dev/null)" \
				"state=$(cat "$c/state" 2>/dev/null)"
		done
	done
	return 0
}

# wait_nvmet_conn_gone <nqn> <hostnqn> <secs> — polls nvmet_conns until no
# nvmet connection of <hostnqn> is left on the subsystem, and prints how many
# seconds it waited. A listing that fails fails the call at once.
wait_nvmet_conn_gone() {
	local t0=$EPOCHREALTIME end=$((SECONDS + $3)) got
	while :; do
		got=$(nvmet_conns "$1") || return 1
		if ! printf '%s\n' "$got" |
			awk -v h="$2" '$2 == h { f = 1 } END { exit !f }'; then
			awk -v a="$EPOCHREALTIME" -v b="$t0" \
				'BEGIN { printf "%.2f\n", a - b }'
			return 0
		fi
		if [ "$SECONDS" -ge "$end" ]; then
			echo "an nvmet connection of $2 to $1 is still there after" \
				"$3 s: ${got//$'\n'/; }" >&2
			return 1
		fi
		sleep 0.1
	done
}

# wait_path_gone <nqn> <traddr> <secs> — polls the path this host holds to
# one target address until it is gone (path_field reads none), and prints the
# time it read it gone by this VM's clock. path_field also reads none when
# its listing fails, so a caller backs the absence with a positive read.
wait_path_gone() {
	local end=$((SECONDS + $3)) got
	while :; do
		got=$(path_field "$1" "$2" State)
		if [ "$got" = none ]; then
			echo "$EPOCHREALTIME"
			return 0
		fi
		if [ "$SECONDS" -ge "$end" ]; then
			echo "the path via $2 still reads '$got' after $3 s" >&2
			return 1
		fi
		sleep 0.1
	done
}

# now — this VM's clock, in seconds with microseconds.
now() { echo "$EPOCHREALTIME"; }

mdstat() { cat /proc/mdstat 2>/dev/null || true; }

# md_member_of <dm name> — the md array node that holds the dm device <dm
# name> as a member, and the member's kernel name, as "<mdN> <dm-K>": the
# array whose md/ directory holds the member's dev-<dm-K>, which needs no
# udev link. It fails, saying so, when the device or such an array is not
# there, as between the remove and the add of a put-back.
md_member_of() {
	local dmk d node
	dmk=$(readlink -f "/dev/mapper/$1" 2>/dev/null) || dmk=""
	dmk=${dmk##*/}
	case "$dmk" in
	dm-*) ;;
	*)
		echo "md_member_of: /dev/mapper/$1 is not a dm device" >&2
		return 1
		;;
	esac
	for d in /sys/block/md*/md/dev-"$dmk"; do
		[ -d "$d" ] || continue
		node=${d#/sys/block/}
		echo "${node%%/*} $dmk"
		return 0
	done
	echo "md_member_of: no array holds $1 ($dmk)" >&2
	return 1
}

# md_member_read <dm name> — one line "state=<s> slot=<n> wsect=<w>": the
# member's md "state" and "slot" (cnagent.md CN12) and the sectors written
# to the member device so far, field 7 of its /sys/block stat. It fails,
# saying so, on a read that fails.
md_member_read() {
	local where node dmk state slot wsect
	where=$(md_member_of "$1") || return 1
	read -r node dmk <<<"$where"
	state=$(cat "/sys/block/$node/md/dev-$dmk/state") || return 1
	slot=$(cat "/sys/block/$node/md/dev-$dmk/slot") || return 1
	wsect=$(awk '{print $7}' "/sys/block/$dmk/stat") || return 1
	case "$wsect" in
	'' | *[!0-9]*)
		echo "md_member_read: $dmk's write sector count reads '$wsect'" >&2
		return 1
		;;
	esac
	echo "state=$state slot=$slot wsect=$wsect"
}

# md_member_fail <dm name> — fails the member by hand with mdadm --fail, as
# md fails one whose IO errors with md's failfast flag, then prints
# md_member_read's line.
md_member_fail() {
	local where node dmk
	where=$(md_member_of "$1") || return 1
	read -r node dmk <<<"$where"
	mdadm "/dev/$node" --fail "/dev/mapper/$1" >&2 || return 1
	md_member_read "$1"
}

# md_member_add <held dm name> <dm name> — adds the dm device <dm name> by
# hand, with md's failfast flag, to the array that holds <held dm name>,
# then prints md_member_read's line of it. An array whose every place holds
# a member in sync holds it without a place.
md_member_add() {
	local where node dmk
	where=$(md_member_of "$1") || return 1
	read -r node dmk <<<"$where"
	mdadm "/dev/$node" --add --failfast "/dev/mapper/$2" >&2 || return 1
	md_member_read "$2"
}

# md_array_state <dm name> — the array_state of the md array that holds the
# dm device <dm name> as a member, or "none" when no array holds it. It
# fails, saying so, when <dm name> is no dm device of this node or the state
# does not read.
md_array_state() {
	local dmk where node
	dmk=$(readlink -f "/dev/mapper/$1" 2>/dev/null) || dmk=""
	case "${dmk##*/}" in
	dm-*) ;;
	*)
		echo "md_array_state: /dev/mapper/$1 is not a dm device" >&2
		return 1
		;;
	esac
	if ! where=$(md_member_of "$1" 2>/dev/null); then
		echo none
		return 0
	fi
	read -r node dmk <<<"$where"
	cat "/sys/block/$node/md/array_state" || return 1
}

# md_bitmap_dirty <dm name> — the count of dirty chunks in the write-intent
# bitmap on the dm device <dm name>, as mdadm --examine-bitmap reads it from
# the device beside its superblock. md sets a chunk's bit on the device
# before a write to it and clears it, in a write of its own to every member,
# over a few of its daemon's periods after the write ends; 0 means md has no
# bitmap write left to send until the next write to the array. It fails,
# saying so, when the read fails, does not end within its bound, or prints no
# count. The read names no superblock format: mdadm 4.5 aborts on
# `--examine-bitmap --metadata=1.2` (glibc "corrupted size vs. prev_size",
# exit 134; `cnagent_integtest.md`, Lab facts), and the stages that read a
# bitmap run after nofgn has zeroed the foreign tails, so the plain read
# finds the agent's 1.2 superblock.
md_bitmap_dirty() {
	local out n
	out=$(timeout 30 mdadm --examine-bitmap "/dev/mapper/$1" 2>&1) || {
		echo "md_bitmap_dirty: mdadm --examine-bitmap of $1 failed: $out" >&2
		return 1
	}
	n=$(printf '%s\n' "$out" |
		sed -n 's/^ *Bitmap : .*, \([0-9][0-9]*\) dirty .*/\1/p' | head -1)
	case "$n" in
	'' | *[!0-9]*)
		echo "md_bitmap_dirty: no dirty count for $1: $out" >&2
		return 1
		;;
	esac
	echo "$n"
}

# md_examine <dm name> — one line "role=<role> recovery=<sectors|none>
# uuid=<array uuid> bbl=<entries> events=<n>" of the md superblock on the dm
# device <dm name>, from the human-readable mdadm --examine, the one form
# that prints a member's role and its recovery offset (cnagent_integtest.md,
# Lab facts), the role's spaces read as underscores, and the length of its
# bad-block list from mdadm --examine-badblocks; "none" when mdadm finds no
# superblock. It is the suite's own reading, beside the agent's (cnagent.md
# CN12, The superblock read). It fails, saying so, when the device is not
# there, the examine does not end within its bound, a superblock lacks a
# role, an identity or an events count, or the bad-block read fails.
md_examine() {
	local out rc=0 role rec ev uuid bbl
	[ -b "/dev/mapper/$1" ] || {
		echo "md_examine: no /dev/mapper/$1 on this node" >&2
		return 1
	}
	# The 1.2 format, the agent's: mdadm then reads no superblock of another
	# format a host left at the device's end, and answers a device with no
	# 1.2 superblock with exit status 0 and nothing on stdout
	# (cnagent_integtest.md, Lab facts).
	out=$(timeout 30 mdadm --examine --metadata=1.2 "/dev/mapper/$1" \
		2>/dev/null) || rc=$?
	case "$rc" in
	0)
		[ -n "$out" ] || {
			echo none
			return 0
		}
		;;
	124 | 137)
		echo "md_examine: mdadm --examine of $1 did not end" >&2
		return 1
		;;
	*)
		echo none
		return 0
		;;
	esac
	role=$(printf '%s\n' "$out" | awk -F' : ' '
		{ k = $1; sub(/^ +/, "", k) } k == "Device Role" { print $2; exit }')
	rec=$(printf '%s\n' "$out" | awk -F' : ' '
		{ k = $1; sub(/^ +/, "", k) }
		k == "Recovery Offset" { split($2, w, " "); print w[1]; exit }')
	ev=$(printf '%s\n' "$out" | awk -F' : ' '
		{ k = $1; sub(/^ +/, "", k) } k == "Events" { print $2; exit }')
	case "$ev" in
	'' | *[!0-9]*)
		echo "md_examine: $1's superblock reads events '$ev'" >&2
		return 1
		;;
	esac
	[ -n "$role" ] || {
		echo "md_examine: $1's superblock reads no device role" >&2
		return 1
	}
	uuid=$(printf '%s\n' "$out" | awk -F' : ' '
		{ k = $1; sub(/^ +/, "", k) } k == "Array UUID" { print $2; exit }')
	[ -n "$uuid" ] || {
		echo "md_examine: $1's superblock reads no array uuid" >&2
		return 1
	}
	# The bad-block read names no format: mdadm 4.5 crashes on
	# `--examine-badblocks --metadata=1.2` (exit 139; `cnagent_integtest.md`,
	# Lab facts), and no stage reads a list while a host's superblock sits
	# at a leg's end (redund's nofgn zeroes them). A read that fails is an
	# error, never an empty list.
	bbl=$(timeout 30 mdadm --examine-badblocks "/dev/mapper/$1" 2>&1) || {
		echo "md_examine: mdadm --examine-badblocks of $1 failed: $bbl" >&2
		return 1
	}
	bbl=$(printf '%s\n' "$bbl" | grep -c ' for ') || true
	echo "role=${role// /_} recovery=${rec:-none} uuid=$uuid bbl=${bbl:-0} events=$ev"
}

# md_zero <dm name> — zeroes the md superblock on the dm device <dm name>
# with Md.ZeroSuperblock's command, which names the 1.2 format, as a forced
# start zeroes a member it keeps, and prints "zeroed". It fails, saying so,
# when mdadm refuses, as it does on a member a running array holds and on
# one that carries no 1.2 superblock, or does not end within its bound.
md_zero() {
	timeout 30 mdadm --zero-superblock --metadata=1.2 "/dev/mapper/$1" \
		>/dev/null 2>&1 || {
		echo "md_zero: mdadm --zero-superblock of $1 failed" >&2
		return 1
	}
	echo zeroed
}

# md_bad_block_add <dm name> <sector> <sectors> — records a bad block on the
# member <dm name> of a running array through its md/dev-*/bad_blocks, as md
# records one it could not write, and prints the member's in-memory list. md
# writes the list into the member's superblock at its next superblock
# update. It fails, saying so, on a member no array holds or a write md
# refuses.
md_bad_block_add() {
	local where node dmk
	where=$(md_member_of "$1") || return 1
	read -r node dmk <<<"$where"
	echo "$2 $3" >"/sys/block/$node/md/dev-$dmk/bad_blocks" || {
		echo "md_bad_block_add: md refused $2 $3 on $1" >&2
		return 1
	}
	tr '\n' ' ' <"/sys/block/$node/md/dev-$dmk/bad_blocks"
	echo
}

# The thinrepair case's copy of the metadata superblock it damages.
TR_SB_KEEP=$WORK/tr-sb-keep.bin

# tr_sb_damage <dev> keeps the thin-pool metadata superblock of <dev>, its
# first 4 KiB, in TR_SB_KEEP, then writes it back with byte 2048 changed: a
# byte of the superblock's unused tail, which its checksum covers and the
# magic number and the flags word do not, so the needs-check mark still
# reads and thin_check refuses the superblock. Direct IO both ways (gnudd);
# prints "damaged".
tr_sb_damage() {
	local bad=$WORK/tr-sb-bad.bin
	gnudd if="$1" of="$TR_SB_KEEP" bs=4096 count=1 iflag=direct status=none ||
		return 1
	cp "$TR_SB_KEEP" "$bad" || return 1
	printf '\xa5' | gnudd of="$bad" bs=1 seek=2048 count=1 conv=notrunc \
		status=none || return 1
	if cmp -s "$TR_SB_KEEP" "$bad"; then
		rm -f "$bad"
		echo "tr_sb_damage: byte 2048 of $1's superblock already reads 0xa5" >&2
		return 1
	fi
	gnudd if="$bad" of="$1" bs=4096 count=1 oflag=direct conv=fsync \
		status=none || return 1
	rm -f "$bad"
	echo damaged
}

# tr_sb_restore <dev> writes the superblock tr_sb_damage kept back over the
# first 4 KiB of <dev> with direct IO, reads it back to compare and removes
# the copy; prints "restored".
tr_sb_restore() {
	local back=$WORK/tr-sb-back.bin
	gnudd if="$TR_SB_KEEP" of="$1" bs=4096 count=1 oflag=direct conv=fsync \
		status=none || return 1
	gnudd if="$1" of="$back" bs=4096 count=1 iflag=direct status=none ||
		return 1
	if ! cmp -s "$TR_SB_KEEP" "$back"; then
		rm -f "$back"
		echo "tr_sb_restore: $1 does not read back the kept superblock" >&2
		return 1
	fi
	rm -f "$back" "$TR_SB_KEEP"
	echo restored
}

# tr_sb_flags <dev> — the thin-pool metadata superblock of <dev>, read with
# direct IO: "magic=<n> flags=<n>", the magic number at byte 32 (27022010
# for dm-thin's) and the flags word at byte 4, whose bit 0 is needs_check.
tr_sb_flags() {
	local sb=$WORK/tr-sb.bin magic flags
	gnudd if="$1" of="$sb" bs=4096 count=1 iflag=direct status=none || {
		rm -f "$sb"
		echo "tr_sb_flags: reading $1's first 4 KiB failed" >&2
		return 1
	}
	magic=$(od -A n -t u8 -j 32 -N 8 "$sb" | tr -d ' ')
	flags=$(od -A n -t u4 -j 4 -N 4 "$sb" | tr -d ' ')
	rm -f "$sb"
	echo "magic=$magic flags=$flags"
}

# md_data_chunk <dm name> <file> — where the first 64 KiB of <file> lie in
# the array that holds the dm device <dm name> as a member: "<data offset>
# <array sector>", the member's data offset (md/dev-*/offset) and the
# sector of the array's first 64 KiB chunk that holds those bytes, read
# with direct IO; a bad block md is to hold over those bytes is recorded at
# their sum, as md keeps a member's list in the member's own sectors. It
# fails, saying so, when no chunk holds them or a read fails.
md_data_chunk() {
	local where node dmk off size want got i
	where=$(md_member_of "$1") || return 1
	read -r node dmk <<<"$where"
	off=$(cat "/sys/block/$node/md/dev-$dmk/offset") || return 1
	size=$(blockdev --getsize64 "/dev/$node") || return 1
	# The helper runs without pipefail, so each read sets it for its own
	# pipe: a failed dd fails the read, not passes as sha256sum's status.
	want=$(set -o pipefail; gnudd if="$2" bs=64K count=1 status=none | sha256sum) || return 1
	want=${want%% *}
	for ((i = 0; i < size / 65536; i++)); do
		got=$(set -o pipefail; gnudd if="/dev/$node" bs=64K skip="$i" count=1 iflag=direct \
			status=none | sha256sum) || {
			echo "md_data_chunk: reading chunk $i of /dev/$node failed" >&2
			return 1
		}
		[ "${got%% *}" = "$want" ] || continue
		echo "$off $((i * 128))"
		return 0
	done
	echo "md_data_chunk: no 64 KiB chunk of /dev/$node holds the first 64 KiB of $2" >&2
	return 1
}

# md_sync_speed <dm name> <min> <max> — writes md/sync_speed_min and
# md/sync_speed_max of the array that holds the dm device <dm name> as a
# member, each a speed in KiB per second or the word system, and prints the
# two as the array then reads them. md copies no faster than the maximum
# once it copies faster than the minimum, so a slow copy wants both low. It
# fails, saying so, on a device or an array that is not there and on a read
# or a write that fails.
md_sync_speed() {
	local where node dmk dir
	where=$(md_member_of "$1") || return 1
	read -r node dmk <<<"$where"
	dir=/sys/block/$node/md
	echo "$2" >"$dir/sync_speed_min" || {
		echo "md_sync_speed: writing '$2' to $dir/sync_speed_min failed" >&2
		return 1
	}
	echo "$3" >"$dir/sync_speed_max" || {
		echo "md_sync_speed: writing '$3' to $dir/sync_speed_max failed" >&2
		return 1
	}
	echo "min=$(tr -d ' ' <"$dir/sync_speed_min") max=$(tr -d ' ' <"$dir/sync_speed_max")"
}

# md_mismatch <dm name> — md/mismatch_cnt of the array that holds the dm
# device <dm name> as a member: the sectors md's last check or repair found
# different, or could not read on one member.
md_mismatch() {
	local where node dmk
	where=$(md_member_of "$1") || return 1
	read -r node dmk <<<"$where"
	cat "/sys/block/$node/md/mismatch_cnt"
}

# md_sync_action <dm name> <action> — writes md/sync_action of the array that
# holds the dm device <dm name> as a member and prints what it then reads.
# "frozen" stops md's copy and keeps it from starting again, so a broken
# array whose copy md would retry from a dead source holds still. It fails,
# saying so, on a member no array holds or a write md refuses.
md_sync_action() {
	local where node dmk dir
	where=$(md_member_of "$1") || return 1
	read -r node dmk <<<"$where"
	dir=/sys/block/$node/md
	echo "$2" >"$dir/sync_action" || {
		echo "md_sync_action: writing '$2' to $dir/sync_action failed" >&2
		return 1
	}
	cat "$dir/sync_action"
}

# dm_error_load <name> — swaps one dm device's table for an error target of
# the same length (suspend, load, resume) and prints "loaded": from then on
# every IO the device gets fails at once, as one whose disk returns errors
# does. The device's owner puts its own table back at its next converge of
# it. It fails, saying so, on a device that is not there or a step that
# fails, and resumes the device either way.
dm_error_load() {
	local sectors
	sectors=$(blockdev --getsz "/dev/mapper/$1" 2>/dev/null) || {
		echo "dm_error_load: no /dev/mapper/$1 on this node" >&2
		return 1
	}
	if dmsetup suspend "$1" &&
		dmsetup load "$1" --table "0 $sectors error" &&
		dmsetup resume "$1"; then
		echo loaded
		return 0
	fi
	dmsetup resume "$1" >/dev/null 2>&1
	echo "dm_error_load: loading an error table into $1 failed" >&2
	return 1
}

# ctrl_of <nqn> <traddr> — the controller device backing one path, so a dead
# path can be disconnected by device instead of by NQN (cnagent_integtest.md,
# Cases, clone_xfer).
ctrl_of() { path_field "$1" "$2" Name; }

# --- the lost clone source (cnagent_integtest.md, Cases, clone_xfer) --------
#
# drop_namespaces and drop_subsystem take from a clone's source, behind both
# agents' backs, what its destination CN reads from; subsys_shape,
# shape_after and wait_no_ctrl read what the destination's node then holds.
# Unlike the cleanup helpers these are not best-effort: each fails when a
# step or a read it rests on fails, since a stage that waits for one shape
# must not read a tool that did not answer as another shape.

# drop_namespaces <nqn> — disables and removes every namespace of one
# exported subsystem, and nothing else: the subsystem, its allowed hosts and
# its port links stay, so a host's controller of it stays live with nothing
# to read. A namespace is disabled before it is removed.
drop_namespaces() {
	local ns
	[ -d "$NVMET/subsystems/$1" ] || {
		echo "drop_namespaces: this node exports no $1" >&2
		return 1
	}
	for ns in "$NVMET/subsystems/$1"/namespaces/*; do
		[ -d "$ns" ] || continue
		echo 0 >"$ns/enable" || return 1
		rmdir "$ns" || return 1
	done
	echo dropped
}

# drop_subsystem <nqn> — removes one exported subsystem whole: off every
# port first, which costs a host's controller of it its connection, the
# reconnect then refused on a port that keeps listening (cnagent_integtest.md,
# Lab facts), then its namespaces, its allowed hosts and the subsystem
# itself.
drop_subsystem() {
	local subsys=$NVMET/subsystems/$1 link ns host
	[ -d "$subsys" ] || {
		echo "drop_subsystem: this node exports no $1" >&2
		return 1
	}
	for link in "$NVMET"/ports/*/subsystems/"$1"; do
		[ -L "$link" ] || continue
		rm -f "$link" || return 1
	done
	for ns in "$subsys"/namespaces/*; do
		[ -d "$ns" ] || continue
		echo 0 >"$ns/enable" || return 1
		rmdir "$ns" || return 1
	done
	for host in "$subsys"/allowed_hosts/*; do
		[ -L "$host" ] || continue
		rm -f "$host" || return 1
	done
	rmdir "$subsys" || return 1
	echo dropped
}

# subsys_shape <nqn> — "<controllers> <live> <namespace nodes>" of the
# subsystem this host holds under one NQN, read from the sysfs directory the
# agent walks (ListSubsys (agent/nvmehost.go)): a controller counts when its
# state reads anything, as the agent counts one, and is live when it reads
# live. It prints "absent" when the host holds no entry for the NQN, and
# fails when a read it rests on fails, but for a subsystem that goes away
# between the listing and its read.
subsys_shape() {
	local d e nqn state ctrls=0 live=0 ns=0
	for d in /sys/class/nvme-subsystem/nvme-subsys*; do
		[ -e "$d" ] || continue
		nqn=$(cat "$d/subsysnqn" 2>/dev/null) || {
			[ -e "$d" ] && return 1
			continue
		}
		[ "$nqn" = "$1" ] || continue
		for e in "$d"/nvme*; do
			[ -e "$e" ] || continue
			e=${e##*/}
			if [[ $e =~ ^nvme[0-9]+n[0-9]+$ ]]; then
				ns=$((ns + 1))
			elif [[ $e =~ ^nvme[0-9]+$ ]]; then
				state=$(cat "/sys/class/nvme/$e/state" 2>/dev/null) || state=
				[ -n "$state" ] || continue
				ctrls=$((ctrls + 1))
				if [ "$state" = live ]; then live=$((live + 1)); fi
			fi
		done
		echo "$ctrls $live $ns"
		return 0
	done
	echo absent
}

# shape_after <nqn> <shape> <secs> — polls subsys_shape until it reads
# anything but <shape>, or for <secs> at most, and prints the last reading,
# "unread" for one that failed.
shape_after() {
	local got=unread i
	for ((i = 0; i < $3 * 2; i++)); do
		got=$(subsys_shape "$1") || got=unread
		[ "$got" = "$2" ] || break
		sleep 0.5
	done
	echo "$got"
}

# wait_no_ctrl <nqn> <secs> — polls subsys_shape until this host holds no
# controller of the subsystem, which the agent reads as not connected
# (cnagent.md CN10), and prints the shape it found; it fails after <secs>.
wait_no_ctrl() {
	local got=unread i
	for ((i = 0; i < $2 * 2; i++)); do
		got=$(subsys_shape "$1") || got=unread
		case "$got" in
		absent | "0 "*)
			echo "$got"
			return 0
			;;
		esac
		sleep 0.5
	done
	echo "a controller of $1 is still here after $2s (shape $got)" >&2
	return 1
}

# --- the slowed clone copy (cnagent_integtest.md, Cases, clone_xfer) --------
#
# A copy over loop devices ends in well under a second, too soon for a stage
# to take the source away in the middle of it. throttle_to slows what this
# node sends to one nvme-tcp port, and nothing else: a root prio qdisc whose
# map sends every packet to the bands the stock pfifo_fast uses, beside a
# fourth band that only a filter reaches, with a token bucket under it. On
# the clone's node, aimed at its own port, it slows what the node's legs
# send their sides over the loopback device, the copy's writes into the
# destination among them, and none of the reads from the clone's source: a
# new dm-clone is read through its source by udev's probe, and the chunk's
# discard waits for that probe, so a slowed source can leave the discard to
# the soft timeout (cnagent_integtest.md, Lab facts). The bucket's
# queue is bounded in time, so a
# metadata or keep-alive write of a leg waits behind the copy's data for a
# fraction of a second at most, and its burst holds the loopback device's
# largest packet. The qdisc carries a handle of its own, so unthrottle takes
# only this suite's, and the cleanup takes it unconditionally
# (cnagent_integtest.md, Teardown and cleanup): a bucket left behind would
# slow every later suite on the VM.
THROTTLE_HANDLE=4200

# tc_bin resolves the binary, or prints nothing, for iptables_bin's reason.
tc_bin() {
	if command -v tc >/dev/null 2>&1; then
		echo tc
	elif [ -x /usr/sbin/tc ]; then
		echo /usr/sbin/tc
	else
		echo ""
	fi
}

# nic_to <ip> — the interface this node sends to <ip> through.
nic_to() {
	ip route get "$1" 2>/dev/null |
		awk '{for (i = 1; i < NF; i++) if ($i == "dev") {print $(i + 1); exit}}'
}

# throttle_to <ip> <rate> — limits what this node sends to the nvme-tcp port
# of <ip> to <rate> (a tc rate such as 4mbit) and prints "throttled", or
# prints "failed" when a step fails, leaving no qdisc of this suite's behind.
throttle_to() {
	local tc nic
	tc=$(tc_bin)
	nic=$(nic_to "$1")
	if [ -n "$tc" ] && [ -n "$nic" ] &&
		"$tc" qdisc replace dev "$nic" root handle "$THROTTLE_HANDLE": prio \
			bands 4 priomap 1 2 2 2 1 2 0 0 1 1 1 1 1 1 1 1 \
			>/dev/null 2>&1 &&
		"$tc" qdisc add dev "$nic" parent "$THROTTLE_HANDLE":4 tbf \
			rate "$2" burst 128kb latency 100ms >/dev/null 2>&1 &&
		"$tc" filter add dev "$nic" parent "$THROTTLE_HANDLE": protocol ip \
			prio 1 u32 match ip dst "$1"/32 match ip dport "$TR_SVC_ID" 0xffff \
			flowid "$THROTTLE_HANDLE":4 >/dev/null 2>&1; then
		echo throttled
	else
		unthrottle >/dev/null
		echo failed
	fi
}

# delay_to <ip> <delay> — delays what this node sends to the nvme-tcp port of
# <ip> by <delay> (a tc time such as 100ms) and prints "delayed", or prints
# "failed" when a step fails, leaving no qdisc of this suite's behind. It is
# throttle_to with a netem delay in the token bucket's place (redund's slow
# leg stage), under the same handle, so unthrottle takes it off.
delay_to() {
	local tc nic
	tc=$(tc_bin)
	nic=$(nic_to "$1")
	if [ -n "$tc" ] && [ -n "$nic" ] &&
		"$tc" qdisc replace dev "$nic" root handle "$THROTTLE_HANDLE": prio \
			bands 4 priomap 1 2 2 2 1 2 0 0 1 1 1 1 1 1 1 1 \
			>/dev/null 2>&1 &&
		"$tc" qdisc add dev "$nic" parent "$THROTTLE_HANDLE":4 netem \
			delay "$2" >/dev/null 2>&1 &&
		"$tc" filter add dev "$nic" parent "$THROTTLE_HANDLE": protocol ip \
			prio 1 u32 match ip dst "$1"/32 match ip dport "$TR_SVC_ID" 0xffff \
			flowid "$THROTTLE_HANDLE":4 >/dev/null 2>&1; then
		echo delayed
	else
		unthrottle >/dev/null
		echo failed
	fi
}

# throttle_rules — this suite's root qdisc on any interface of the node, one
# line per interface, empty when there is none. Reading it after unthrottle
# is what turns "we ran the delete" into "the qdisc is gone", so a listing
# that fails prints one line saying so, for residue's reason.
throttle_rules() {
	local tc out nl=$'\n'
	tc=$(tc_bin)
	if [ -z "$tc" ]; then
		echo "no tc on this node, the throttle is unknown"
	elif out=$("$tc" qdisc show 2>&1); then
		printf '%s\n' "$out" |
			grep -E "^qdisc prio $THROTTLE_HANDLE: dev [^ ]+ root" || true
	else
		echo "tc qdisc show failed, the throttle is unknown: ${out//$nl/; }"
	fi
}

# unthrottle — removes this suite's root qdisc from every interface that
# carries it, whoever left it there, which gives the interface the kernel's
# default root qdisc, and prints "unthrottled".
unthrottle() {
	local tc nic
	tc=$(tc_bin)
	if [ -n "$tc" ]; then
		for nic in $(throttle_rules | awk '$1 == "qdisc" {print $5}'); do
			"$tc" qdisc del dev "$nic" root >/dev/null 2>&1
		done
	fi
	echo unthrottled
}

# --- redund's md-refusal stage (cnagent_integtest.md, Cases) -----------------
#
# The stage's array lives on two loop devices over files of its own under
# $WORK. No agent stops it: an array with a member that is no dm device is
# never the cn agent's, by arrayOwner (agent/cnagent/sweep.go), and the dn
# agent runs no mdadm. Like the lost clone source's verbs, mdr_legs, mdr_held,
# mdr_md, mdr_examine and mdr_loops fail when a step or a read they rest on
# fails, each as its comment says, so the stage never reads a read that did
# not answer as no array. mdr_run reports mdadm's status and always exits 0,
# the status being the stage's to judge; mdr_teardown and mdr_diag are
# best-effort, for cleanup and the failure dump.
MDR_IMG=$WORK/mdrefuse

# mdr_legs <MiB> — two files of <MiB> MiB, each on a loop device of its own;
# prints the two devices, one per line. Each file is removed first and then
# allocated anew, so it reads zeros: no leg carries a superblock before the
# stage's create. It fails when a file cannot be removed or allocated or a
# loop device cannot be set up over it.
mdr_legs() {
	local i dev
	for i in 0 1; do
		rm -f "$MDR_IMG-$i.img" || return 1
		fallocate -l "$1M" "$MDR_IMG-$i.img" || return 1
		dev=$(losetup --find --show "$MDR_IMG-$i.img") || return 1
		echo "$dev"
	done
}

# mdr_run <mdadm argument>… — runs mdadm once, bounded at 60 s, waits for
# udev to settle, and prints mdadm's output and then "rc=<its status>". It
# always exits 0: the status is the stage's to judge.
mdr_run() {
	local out rc=0
	out=$(timeout 60 mdadm "$@" 2>&1) || rc=$?
	udevadm settle -t 10 >/dev/null 2>&1
	printf '%s\nrc=%s\n' "$out" "$rc"
}

# mdr_held <loop>… — one line per md array that holds any of the loop
# devices: "<mdN> <array_state> <routes> <members>". An array is found by any
# of three routes: a loop's holders/md* link (holder), the array's
# md/dev-<loop> member directory (member) and a /proc/mdstat line naming the
# loop (mdstat). <routes> lists the routes that found it and <members> its
# dev-* entries, each sorted and comma-joined; array_state reads "gone" for an
# array that went between the listing and the read. Empty output means no
# array holds any of the loops, whatever its state. It fails when
# /proc/mdstat cannot be read or a loop is no block device of this node.
mdr_held() {
	local loop k h d line mdstat md st members
	local -A routes=()
	if ! mdstat=$(cat /proc/mdstat); then
		echo "mdr_held: /proc/mdstat cannot be read" >&2
		return 1
	fi
	for loop in "$@"; do
		k=${loop#/dev/}
		if [ -z "$k" ] || [ ! -d "/sys/block/$k" ]; then
			echo "mdr_held: '$loop' is not a block device on this node" >&2
			return 1
		fi
		for h in "/sys/block/$k"/holders/md*; do
			[ -e "$h" ] && routes[${h##*/}]+=" holder"
		done
		for d in /sys/block/md*/md/dev-"$k"; do
			[ -e "$d" ] || continue
			d=${d#/sys/block/}
			routes[${d%%/*}]+=" member"
		done
		while IFS= read -r line; do
			case " $line " in
			*" $k["*) routes[${line%% *}]+=" mdstat" ;;
			esac
		done <<<"$mdstat"
	done
	for md in $(printf '%s\n' "${!routes[@]}" | LC_ALL=C sort); do
		st=$(cat "/sys/block/$md/md/array_state" 2>/dev/null) || st=gone
		members=""
		for d in "/sys/block/$md"/md/dev-*; do
			[ -e "$d" ] && members="$members ${d##*/}"
		done
		members=$(printf '%s\n' $members | LC_ALL=C sort | paste -sd, -)
		echo "$md $st $(printf '%s\n' ${routes[$md]} | LC_ALL=C sort -u |
			paste -sd, -) ${members:-none}"
	done
	return 0
}

# mdr_md <mdN> — "array_state=… degraded=… sync_action=… members=<dev-x:state;…>"
# of one array, read from its md/ directory. It fails when that directory is
# gone, and prints an attribute it cannot read as empty, which no check the
# stage makes of that attribute accepts.
mdr_md() {
	local dir=/sys/block/$1/md d states=""
	[ -d "$dir" ] || {
		echo "mdr_md: no $1" >&2
		return 1
	}
	for d in "$dir"/dev-*; do
		[ -e "$d" ] || continue
		states="$states${states:+;}${d##*/}:$(cat "$d/state" 2>/dev/null)"
	done
	echo "array_state=$(cat "$dir/array_state" 2>/dev/null)" \
		"degraded=$(cat "$dir/degraded" 2>/dev/null)" \
		"sync_action=$(cat "$dir/sync_action" 2>/dev/null)" \
		"members=$states"
}

# mdr_examine <dev> — one leg's version-1.2 superblock, the agent's format,
# twice: `mdadm --examine --export`, then `mdadm --examine`, for the array
# state the export lacks. It fails when the leg carries no 1.2 superblock,
# which mdadm answers with exit status 0 and nothing on stdout
# (cnagent_integtest.md, Lab facts).
mdr_examine() {
	local out
	out=$(mdadm --examine --export --metadata=1.2 "$1") && [ -n "$out" ] ||
		return 1
	printf '%s\n' "$out"
	mdadm --examine --metadata=1.2 "$1" || return 1
}

# mdr_loops — the loop devices whose backing file is one of the stage's,
# sorted. It fails when `losetup -a` fails, so an empty answer means none.
mdr_loops() {
	local all
	if ! all=$(losetup -a); then
		echo "mdr_loops: losetup -a failed" >&2
		return 1
	fi
	printf '%s\n' "$all" | grep -F "$MDR_IMG-" | cut -d: -f1 | LC_ALL=C sort
	return 0
}

# mdr_teardown — for each of the stage's loop devices, stops every md array
# that holds it, found by its holder link whatever its name or state, then
# detaches the loop device; then removes the files.
mdr_teardown() {
	local dev h
	for dev in $(mdr_loops 2>/dev/null); do
		for h in "/sys/block/${dev#/dev/}"/holders/md*; do
			[ -e "$h" ] || continue
			timeout 15 mdadm --stop "/dev/${h##*/}" >/dev/null 2>&1
		done
		timeout 15 losetup -d "$dev" >/dev/null 2>&1
	done
	rm -f "$MDR_IMG"-*.img
	echo mdr_cleaned
}

# mdr_diag — for the failure dump: each of the stage's loop devices, what
# holds it and its superblock.
mdr_diag() {
	local dev
	for dev in $(mdr_loops 2>/dev/null); do
		echo "$dev held by: $(ls "/sys/block/${dev#/dev/}/holders" 2>/dev/null |
			tr '\n' ' ')"
		mdadm --examine "$dev" 2>&1
	done
	return 0
}

# --- foreign signatures (redund's foreign and nofgn stages) -----------------
#
# A host writes whatever it likes into a volume: an md superblock, an LVM
# physical volume, a bcache superblock. Through a thin pool such a write can
# land at the start of a data group's array, and an md superblock of a format
# that sits at a device's end can land at a leg's end. The udev rules of
# deploy/udev/ keep the system's own rules from acting on them
# (architecture.md, Components: invocation reference). These functions make
# such signatures on scratch devices, with the tools a host would use, and
# copy them where a host's write can put them; they read what the system made
# of them; and fgn_sweep removes whatever the system made, should a rule have
# failed, before cleanup stops the arrays such a thing would hold.
#
# FGN_RULE keeps the system's md assembly, LVM and bcache rules off each
# scratch loop device while it carries a signature: a rule of this suite's
# own, in /run, which fgn_sweep and each scratch's own removal take away.
FGN_DIR=/var/tmp/dnv-cn-integtest-fgn
FGN_RULE=/run/udev/rules.d/61-dnv-it-fgn.rules
FGN_VG=dnvitfgnvg
FGN_PVID=DnvItF-ForE-ignP-V000-0000-0000-000001
FGN_FSLABEL=dnvitfgnfs
FGN_FSUUID=d17e0000-0000-4000-8000-00000000f9a5

# fgn_loop <name> <bytes> — a scratch loop device over the sparse file
# $FGN_DIR/<name>.img, which FGN_RULE marks not ready and keeps the "other"
# rules (lvm2's, bcache's) off. Prints the loop device.
fgn_loop() {
	local dev
	mkdir -p "$FGN_DIR" "${FGN_RULE%/*}" || return 1
	rm -f "$FGN_DIR/$1.img"
	truncate -s "$2" "$FGN_DIR/$1.img" || return 1
	dev=$(losetup --find --show "$FGN_DIR/$1.img") || return 1
	printf 'KERNEL=="%s", ENV{SYSTEMD_READY}="0", ENV{DM_UDEV_DISABLE_OTHER_RULES_FLAG}="1"\n' \
		"${dev#/dev/}" >>"$FGN_RULE" || return 1
	udevadm control --reload >/dev/null 2>&1
	echo "$dev"
}

# fgn_unloop — detaches the scratch loop devices, removes their files and
# FGN_RULE. It stops any md array that holds one first.
fgn_unloop() {
	local all dev h
	all=$(losetup -a 2>/dev/null | grep -F "$FGN_DIR/" | cut -d: -f1)
	for dev in $all; do
		for h in "/sys/block/${dev#/dev/}"/holders/md*; do
			[ -e "$h" ] || continue
			timeout 15 mdadm --stop "/dev/${h##*/}" >/dev/null 2>&1
		done
		timeout 15 losetup -d "$dev" >/dev/null 2>&1
	done
	rm -rf "$FGN_DIR"
	rm -f "$FGN_RULE"
	udevadm control --reload >/dev/null 2>&1
}

# fgn_md_make <loop> <metadata> <name> — a two-place md RAID1 array of the
# given superblock format and name on <loop> alone, as a host makes one,
# stopped again: its superblock stays on <loop>.
fgn_md_make() {
	timeout 60 mdadm --create "/dev/md/$3" --metadata="$2" --level=1 \
		--raid-devices=2 --bitmap=none --homehost=any --name="$3" --run \
		"$1" missing >/dev/null 2>&1 || return 1
	timeout 30 mdadm --stop "/dev/md/$3" >/dev/null 2>&1 || return 1
	udevadm settle -t 10 >/dev/null 2>&1
	return 0
}

# fgn_plant_start <md|lvm|bcache|fs> <md dev> — makes one host's signature in
# a scratch place and copies the first MiB of that place over the start of
# the dnv array <md dev>, where a fresh pool's first host write lands: an md
# version-1.2 superblock of an array named fgnmd; an LVM physical volume of
# id FGN_PVID with the volume group FGN_VG and one volume in it; a bcache
# backing superblock; or an ext4 file system labelled FGN_FSLABEL with the
# uuid FGN_FSUUID. The last two are made in a plain file, which udev never
# sees. The scratch goes again. Prints "planted".
fgn_plant_start() {
	local src lvmcfg rc=0
	case "$1" in
	md)
		src=$(fgn_loop md 67108864) || return 1
		fgn_md_make "$src" 1.2 fgnmd || rc=1
		;;
	lvm)
		src=$(fgn_loop lvm 67108864) || return 1
		lvmcfg="devices { use_devicesfile=0 filter=[\"a|^$src\$|\",\"r|.*|\"] }"
		{ pvcreate -q --config "$lvmcfg" --uuid "$FGN_PVID" --norestorefile \
			"$src" && vgcreate -q --config "$lvmcfg" "$FGN_VG" "$src" &&
			lvcreate -q --config "$lvmcfg" -an -Zn -L 8M -n lv "$FGN_VG"; } \
			>/dev/null 2>&1 || rc=1
		;;
	bcache)
		mkdir -p "$FGN_DIR" || return 1
		src=$FGN_DIR/bcache.img
		rm -f "$src"
		{ truncate -s 67108864 "$src" && make-bcache -B "$src"; } \
			>/dev/null 2>&1 || rc=1
		;;
	fs)
		mkdir -p "$FGN_DIR" || return 1
		src=$FGN_DIR/fs.img
		rm -f "$src"
		{ truncate -s 67108864 "$src" && mkfs.ext4 -q -F -L "$FGN_FSLABEL" \
			-U "$FGN_FSUUID" "$src"; } >/dev/null 2>&1 || rc=1
		;;
	*)
		echo "fgn_plant_start: no signature '$1'" >&2
		return 1
		;;
	esac
	[ "$rc" = 0 ] &&
		dd if="$src" of="$2" bs=4096 count=256 conv=fsync >/dev/null 2>&1 ||
		rc=1
	if [ "$1" = lvm ]; then
		{ vgremove -q -f --config "$lvmcfg" "$FGN_VG" &&
			pvremove -q -f --config "$lvmcfg" "$src"; } >/dev/null 2>&1
	fi
	fgn_unloop
	[ "$rc" = 0 ] || {
		echo "fgn_plant_start: making or copying the $1 signature failed" >&2
		return 1
	}
	echo planted
}

# fgn_unplant_start <md dev> — zeroes the first MiB of the dnv array <md
# dev> again, as the side's zeroing and its unwritten extents left it.
fgn_unplant_start() {
	dd if=/dev/zero of="$1" bs=4096 count=256 conv=fsync >/dev/null 2>&1 || {
		echo "fgn_unplant_start: zeroing the start of $1 failed" >&2
		return 1
	}
	echo unplanted
}

# fgn_probe <dev> — the signature a low-level blkid probe reads on <dev>,
# "none" for none.
fgn_probe() {
	local t
	t=$(blkid -p -o value -s TYPE "$1" 2>/dev/null) || true
	echo "${t:-none}"
}

# fgn_change <dev>… — a change event for each device, as an assembly or a
# path's return brings, and waits for udev to handle it.
fgn_change() {
	udevadm trigger --action=change "$@" >/dev/null 2>&1 || return 1
	udevadm settle -t 20 >/dev/null 2>&1
	echo changed
}

# fgn_effects <md dev> — what the system's rules made of a signature at the
# start of the dnv array <md dev>, after its change event: "type=<the file
# system type in udev's record of the array> held=<what holds the array that
# is no dnv dm device> links=<the links under /dev/disk by uuid, label,
# partition uuid or partition label that lead to the array> vg=<dm devices
# of FGN_VG> pv=<whether lvm2 recorded FGN_PVID online> bcache=<whether
# bcache took the array>". It waits 2 s first, as lvm2's activation runs as
# a unit of its own after the event.
fgn_effects() {
	local md node type h l held="" links="" vg pv=no bc=no
	md=$(readlink -f "$1") || return 1
	node=${md#/dev/}
	[ -d "/sys/block/$node" ] || {
		echo "fgn_effects: no block device $1" >&2
		return 1
	}
	sleep 2
	type=$(udevadm info --query=property --name="$md" 2>/dev/null |
		sed -n 's/^ID_FS_TYPE=//p')
	for h in "/sys/block/$node"/holders/*; do
		[ -e "$h" ] || continue
		case "$(cat "$h/dm/name" 2>/dev/null)" in dnv-*) continue ;; esac
		held="$held${held:+,}${h##*/}"
	done
	for l in /dev/disk/by-uuid/* /dev/disk/by-label/* \
		/dev/disk/by-partuuid/* /dev/disk/by-partlabel/*; do
		[ -L "$l" ] && [ "$(readlink -f "$l")" = "$md" ] || continue
		links="$links${links:+,}${l#/dev/disk/}"
	done
	vg=$(dmsetup ls 2>/dev/null |
		awk -v p="$FGN_VG-" 'index($1, p) == 1 {print $1}' | tr '\n' ',')
	[ -e "/run/lvm/pvs_online/${FGN_PVID//-/}" ] && pv=yes
	[ -e "/sys/block/$node/bcache" ] && bc=yes
	vg=${vg%,}
	echo "type=${type:-none} held=${held:-none} links=${links:-none}" \
		"vg=${vg:-none} pv=$pv bcache=$bc"
}

# fgn_plant_tail <wrapper>… — makes a two-place md RAID1 array of format 1.0,
# which sits at a device's end, named fgntail, on a scratch loop device of
# the leg wrappers' common size, now, so that its superblock is newer than
# dnv's, and copies the last 64 KiB of the scratch, which hold that
# superblock, over the end of each wrapper, as a host that makes such an
# array on its volume's end can. Prints "planted".
fgn_plant_tail() {
	local size w s src rc=0 at
	size=$(blockdev --getsize64 "$1") || return 1
	for w in "$@"; do
		s=$(blockdev --getsize64 "$w") || return 1
		[ "$s" = "$size" ] || {
			echo "fgn_plant_tail: $w is $s bytes, $1 is $size" >&2
			return 1
		}
	done
	[ $((size % 4096)) = 0 ] && [ "$size" -ge 1048576 ] || {
		echo "fgn_plant_tail: a wrapper of $size bytes" >&2
		return 1
	}
	src=$(fgn_loop tail "$size") || return 1
	fgn_md_make "$src" 1.0 fgntail || rc=1
	at=$((size / 4096 - 16))
	if [ "$rc" = 0 ]; then
		for w in "$@"; do
			dd if="$src" of="$w" bs=4096 skip="$at" seek="$at" count=16 \
				conv=fsync >/dev/null 2>&1 || rc=1
		done
	fi
	fgn_unloop
	[ "$rc" = 0 ] || {
		echo "fgn_plant_tail: making or copying the 1.0 superblock failed" >&2
		return 1
	}
	echo planted
}

# fgn_tail_clear <wrapper>… — zeroes the last 64 KiB of each wrapper again.
fgn_tail_clear() {
	local w size
	for w in "$@"; do
		size=$(blockdev --getsize64 "$w") || return 1
		dd if=/dev/zero of="$w" bs=4096 seek=$((size / 4096 - 16)) count=16 \
			conv=fsync >/dev/null 2>&1 || {
			echo "fgn_tail_clear: zeroing the end of $w failed" >&2
			return 1
		}
	done
	echo cleared
}

# fgn_names <wrapper> — the array name mdadm's plain examine reads on a leg
# wrapper, then the one it reads naming the 1.2 format, the agent's and the
# md mask's: "plain=<MD_NAME> flagged=<MD_NAME>", "none" for none.
fgn_names() {
	local plain flagged
	plain=$(timeout 30 mdadm --examine --export "$1" 2>/dev/null |
		sed -n 's/^MD_NAME=//p')
	flagged=$(timeout 30 mdadm --examine --export --metadata=1.2 "$1" \
		2>/dev/null | sed -n 's/^MD_NAME=//p')
	echo "plain=${plain:-none} flagged=${flagged:-none}"
}

# fgn_head <wrapper> — the leg's NVMe device under the leg wrapper, the
# device the wrapper maps, by the device number its table names.
fgn_head() {
	local devno p
	devno=$(dmsetup table "${1#/dev/mapper/}" 2>/dev/null |
		awk 'NR == 1 {print $4}')
	p=$(readlink -f "/sys/dev/block/$devno" 2>/dev/null) && [ -n "$devno" ] ||
		return 1
	echo "/dev/${p##*/}"
}

# fgn_head_change <head> — drops the page cache of the leg's NVMe device
# <head>, then sends it a change event. The stage writes a leg through the
# leg device above <head>, past <head>'s page cache, and that cache keeps
# what an earlier read of <head> got while the leg device holds <head> open;
# udev's blkid probe reads through it, so without the drop it reads old
# data. After the drop the probe reads what a fresh connect's would.
fgn_head_change() {
	blockdev --flushbufs "$1" >/dev/null 2>&1 || return 1
	fgn_change "$1"
}

# fgn_head_effects <head> — what the system's rules made of the leg's NVMe
# device <head> after its change event: "ready=<SYSTEMD_READY in udev's
# record> name=<MD_NAME in it> held=<what holds it that is no dnv dm device>".
fgn_head_effects() {
	local node props h held=""
	node=${1#/dev/}
	[ -d "/sys/block/$node" ] || {
		echo "fgn_head_effects: no block device $1" >&2
		return 1
	}
	props=$(udevadm info --query=property --name="$1" 2>/dev/null)
	for h in "/sys/block/$node"/holders/*; do
		[ -e "$h" ] || continue
		case "$(cat "$h/dm/name" 2>/dev/null)" in dnv-*) continue ;; esac
		held="$held${held:+,}${h##*/}"
	done
	echo "ready=$(printf '%s\n' "$props" | sed -n 's/^SYSTEMD_READY=//p')" \
		"name=$(printf '%s\n' "$props" | sed -n 's/^MD_NAME=//p')" \
		"held=${held:-none}"
}

# fgn_none — every trace the system's rules could have left of the stage's
# signatures on this node, one per line, nothing when there is none: an md
# array one of whose members is no dm device of dnv, a dm device of FGN_VG,
# lvm2's online record of FGN_PVID, a bcache device over a device the stage
# can reach (fgn_bcache_ours), so a lab machine's own bcache device is no
# trace.
fgn_none() {
	local d m name foreign b
	for d in /sys/block/md*; do
		[ -d "$d/md" ] || continue
		foreign=""
		for m in "$d"/md/dev-*; do
			[ -e "$m" ] || continue
			name=$(cat "$m/block/dm/name" 2>/dev/null)
			case "$name" in dnv-*) ;; *) foreign="$foreign ${m##*/dev-}" ;; esac
		done
		[ -z "$foreign" ] || echo "array ${d##*/} holds$foreign"
	done
	dmsetup ls 2>/dev/null |
		awk -v p="$FGN_VG-" 'index($1, p) == 1 {print "volume " $1}'
	[ ! -e "/run/lvm/pvs_online/${FGN_PVID//-/}" ] ||
		echo "lvm2 records physical volume $FGN_PVID online"
	for d in /sys/block/bcache*; do
		[ -e "$d" ] || continue
		b=$(fgn_bcache_backing "${d##*/}") || b=""
		fgn_bcache_ours "$b" && echo "bcache device ${d##*/} over $b"
	done
	return 0
}

# fgn_bcache_ours <block device name> — succeeds when a bcache device over
# that backing device can be the stage's: the backing device is an md array
# whose every member is a dm device of dnv, where the stage plants its
# signatures, a dm device of dnv, which shows the array's start (the pool's
# data concat, the thin pool), or a scratch loop device of the stage, over a
# file in FGN_DIR, which carries no bcache superblock but is the stage's.
# Any other bcache device, such as one a lab machine uses for its own
# storage, is not the stage's.
fgn_bcache_ours() {
	local m n=0
	case "$1" in
	loop*)
		case "$(losetup -n -O BACK-FILE "/dev/$1" 2>/dev/null)" in
		"$FGN_DIR"/*) return 0 ;;
		esac
		return 1
		;;
	md*)
		for m in "/sys/block/$1"/md/dev-*; do
			[ -e "$m" ] || continue
			case "$(cat "$m/block/dm/name" 2>/dev/null)" in
			dnv-*) n=$((n + 1)) ;;
			*) return 1 ;;
			esac
		done
		[ "$n" -gt 0 ]
		return
		;;
	dm-*)
		case "$(cat "/sys/block/$1/dm/name" 2>/dev/null)" in
		dnv-*) return 0 ;;
		esac
		return 1
		;;
	esac
	return 1
}

# fgn_bcache_backing <bcache device name> — the name of the backing device a
# bcache device caches, read off its bcache entry, which links to the backing
# device's own.
fgn_bcache_backing() {
	local real
	real=$(readlink -f "/sys/block/$1/bcache") || return 1
	real=${real%/bcache}
	printf '%s' "${real##*/}"
}

# fgn_sweep — removes whatever the system made of the stage's signatures, a
# rule having failed, and the stage's scratch: FGN_VG's dm devices and
# lvm2's online records of it; a bcache device over a device the stage's
# signature can have reached (fgn_bcache_ours), stopped through the device
# it caches, and no other; and every md array that holds an md array or a
# scratch loop device of the stage, or a member whose superblock, as
# mdadm's plain examine reads it, names fgnmd or fgntail. It runs before
# cleanup stops the arrays, which any of these would hold. Best-effort.
fgn_sweep() {
	local name d m stop real backing
	for name in $(dmsetup ls 2>/dev/null |
		awk -v p="$FGN_VG-" 'index($1, p) == 1 {print $1}'); do
		timeout 15 dmsetup remove "$name" >/dev/null 2>&1
	done
	rm -f "/run/lvm/pvs_online/${FGN_PVID//-/}" "/run/lvm/vgs_online/$FGN_VG"
	# A bcache device's own entry links to its backing device's, so the
	# backing device's name is read off the resolved path.
	for d in /sys/block/*/bcache/stop; do
		[ -e "$d" ] || continue
		real=$(readlink -f "$d") || continue
		backing=${real%/bcache/stop}
		backing=${backing##*/}
		fgn_bcache_ours "$backing" && echo 1 >"$real" 2>/dev/null
	done
	for d in /sys/block/md*; do
		[ -d "$d/md" ] || continue
		stop=0
		for m in "$d"/md/dev-*; do
			[ -e "$m" ] || continue
			m=${m##*/dev-}
			case "$m" in md*) stop=1 ;; esac
			case "$(losetup -n -O BACK-FILE "/dev/$m" 2>/dev/null)" in
			"$FGN_DIR"/*) stop=1 ;;
			esac
			name=$(timeout 10 mdadm --examine --export "/dev/$m" 2>/dev/null |
				sed -n 's/^MD_NAME=//p')
			case "$name" in fgnmd | *:fgnmd | fgntail | *:fgntail) stop=1 ;; esac
		done
		[ "$stop" = 1 ] &&
			timeout 15 mdadm --stop "/dev/${d##*/}" >/dev/null 2>&1
	done
	fgn_unloop
	echo fgn_swept
}

# The nodecheck case's verbs (cnagent_integtest.md, Cases, nodecheck). The
# gather stage's stall is an md array over two dm-linears, written once and
# then one member suspended: a bitmap write of md's bitmap daemon sticks on
# that member, and its next pass waits for it holding the bitmap mutex a
# read of /proc/mdstat takes (Lab facts). The dm names stay outside dnv's
# prefix, so no agent's sweep and no md replay's refusal reads them as
# dnv's, and the array's name carries it, so the md assembly mask keeps udev
# off its members; the name has the exact form of the agent's names
# (common.CnMdArrayNameGlob), which the mask matches, with fields no agent
# array has and not the md replay's (cnagent replayArrayName, NCG_REPLAY_MD).
# ncg_build, ncg_stall and ncg_wrap fail when a step they
# rest on fails; ncg_teardown is best-effort, for the stage's end and for
# cleanup_phase1.
NCG_IMG=$WORK/ncgather
NCG_DM=itgather
NCG_NAME=dnv-0000000000000000-fe-fd
NCG_MD=/dev/md/$NCG_NAME
NCG_REPLAY_MD=/dev/md/dnv-0000000000000000-fe-fe
NCG_WRAP=$WORK/mdadm-wrap

# ncg_build <MiB> — two files of <MiB> MiB, a loop device and a dm-linear
# over each, and a clean RAID1 array with an internal bitmap over the two.
ncg_build() {
	local i dev sectors
	for i in a b; do
		rm -f "$NCG_IMG-$i.img" || return 1
		fallocate -l "$1M" "$NCG_IMG-$i.img" || return 1
		dev=$(losetup --find --show "$NCG_IMG-$i.img") || return 1
		sectors=$(blockdev --getsz "$dev") || return 1
		dmsetup create "$NCG_DM-$i" --table "0 $sectors linear $dev 0" ||
			return 1
	done
	timeout 60 mdadm --create "$NCG_MD" --name "$NCG_NAME" --level 1 \
		--raid-devices 2 --bitmap internal --homehost any --assume-clean \
		--run "/dev/mapper/$NCG_DM-a" "/dev/mapper/$NCG_DM-b" \
		>/dev/null 2>&1 || return 1
	udevadm settle -t 10 >/dev/null 2>&1
	echo built
}

# ncg_stall — writes the array once with both members up, waits a second, in
# which md marks the array clean again with a superblock write to both, then
# suspends the second member and prints "stalled". md's bitmap daemon holds
# its mutex through each pass, 5 s apart, and sends its writes without
# waiting; its first pass after the write writes the bitmap superblock's
# count of cleared events, which sticks on the suspended member, and its next
# pass, which clears the written chunk's bit, waits for that write with the
# mutex held. So the suspend must come before that first pass, and the wait
# stays short. A write sent after the suspend would not do: md first writes
# the superblock to mark the array active, which waits before the daemon runs
# and holds no lock a /proc/mdstat read takes (Lab facts). conv=fsync and no
# oflag=, by the uutils dd rule.
ncg_stall() {
	dd if=/dev/urandom of="$NCG_MD" bs=4k count=16 conv=fsync status=none ||
		return 1
	sleep 1
	dmsetup suspend "$NCG_DM-b" || return 1
	echo stalled
}
# ncg_mdstat_blocks <secs> — the stall's positive control: a read of
# /proc/mdstat in a session of its own, its output to a file, that has not
# finished after <secs> seconds prints "blocked", one that has prints
# "read". Nothing waits for the reader, which a read stuck in the kernel
# would make wait too; the teardown's resume frees it.
ncg_mdstat_blocks() {
	local out=$WORK/ncg-mdstat.out
	rm -f "$out" "$out.done"
	setsid bash -c "cat /proc/mdstat >'$out' 2>&1; touch '$out.done'" \
		>/dev/null 2>&1 </dev/null &
	sleep "$1"
	if [ -e "$out.done" ]; then echo read; else echo blocked; fi
}
# ncg_mdstat_wait_blocked <secs> — starts a read of /proc/mdstat as
# ncg_mdstat_blocks does, one every 2 s, until one has not finished after its
# 2 s ("blocked") or <secs> seconds have passed ("read"): the daemon's pass
# that waits with the mutex held comes two passes after the write, about 10 s.
ncg_mdstat_wait_blocked() {
	local end=$((SECONDS + $1))
	while [ "$SECONDS" -lt "$end" ]; do
		[ "$(ncg_mdstat_blocks 2)" = blocked ] && {
			echo blocked
			return 0
		}
	done
	echo read
}

# ncg_wrap — an mdadm, first in a PATH of its own, that adds --run to every
# assembly, so mdadm starts an array from a lone clean leg; prints the
# directory to put first in PATH.
ncg_wrap() {
	mkdir -p "$NCG_WRAP" || return 1
	cat >"$NCG_WRAP/mdadm" <<'NCG_WRAP_EOF' || return 1
#!/bin/sh
case " $* " in
*" --assemble "*) exec /sbin/mdadm "$@" --run ;;
esac
exec /sbin/mdadm "$@"
NCG_WRAP_EOF
	chmod 0755 "$NCG_WRAP/mdadm" || return 1
	echo "$NCG_WRAP"
}

# ncg_replay_left — what an md replay left: a loop device over one of its
# files, its array's node, its directory; empty when it left nothing.
ncg_replay_left() {
	losetup -a 2>/dev/null | grep -F '/var/tmp/dnv-replay.' | cut -d: -f1
	[ -e "$NCG_REPLAY_MD" ] && echo "$NCG_REPLAY_MD"
	ls -d /var/tmp/dnv-replay.* 2>/dev/null
	return 0
}

# ncg_teardown — resumes the suspended member, which frees the bitmap write
# and any /proc/mdstat read stuck behind it, stops the array, removes the
# dm-linears, the loop devices, the files and the wrapper. Best-effort.
ncg_teardown() {
	local i dev
	timeout 10 dmsetup resume "$NCG_DM-b" >/dev/null 2>&1
	if [ -e "$NCG_MD" ]; then
		timeout 15 mdadm --stop "$NCG_MD" >/dev/null 2>&1
	fi
	udevadm settle -t 10 >/dev/null 2>&1
	for i in a b; do
		dm_force_remove "$NCG_DM-$i"
		for dev in $(losetup -j "$NCG_IMG-$i.img" -n -O NAME 2>/dev/null); do
			timeout 15 losetup -d "$dev" >/dev/null 2>&1
		done
		rm -f "$NCG_IMG-$i.img"
	done
	rm -rf "$NCG_WRAP" "$WORK/gather.tar.gz" "$WORK"/ncg-mdstat.out*
	echo ncg_cleaned
}

# --- fault injection (case T; the partition also case A's degrade) -----------
#
# The teardown-by-sweep case needs three things the other cases do not (case
# A's degrade stage reuses the second, the partition): a dm device that cannot
# be removed, a leg whose remote stops answering without ever being taken down
# cleanly, and host IO in flight across a teardown. All three live here rather
# than in the case, because all three are VM-side state that outlives the
# stage that created it — cleanup_phase1 releases every one of
# them unconditionally, on every run, whether this run used them or not.

# pin_dev <dm name> — holds an open fd on one dm device, so `dmsetup remove`
# fails EBUSY. That is the one leftover shape a sweep can produce with no
# remote dead anywhere, which is what makes it the right instrument for
# "a leftover is reported and retried" as opposed to "a teardown survives a
# dead remote".
#
# The open is read-only and NOT exclusive, deliberately: md holds its member
# devices exclusively, and an exclusive open here would also block the
# `mdadm --stop` in the layer above the wrapper, so the stage would be pinning
# the wrong failure. `exec 3<dev; exec sleep 3600` carries the descriptor
# across the exec, so the holder is a bare sleep with no shell behind it and
# with the device still open.
#
# BOTH stdout and stderr go to /dev/null, and not for tidiness: every caller
# reads this function through `$(…)` over ssh, and command substitution waits
# for EOF on its pipe — which a detached child still holding that descriptor
# never gives. This is the same trap open_rc documents at length.
#
# The pid comes from the CHILD and not from `$!`, and it is written AFTER the
# open. `$!` names setsid, which forks instead of execing when it is already a
# process-group leader — in that case the recorded pid would be a process that
# has already exited and unpin_dev would release nothing. Writing it from
# inside, once fd 3 is open and just before the exec that keeps both the pid
# and the descriptor, makes the pidfile's existence the proof that the device
# really is held: a failed open ends that shell and leaves no file, which is
# what turns a mistyped device name into an error here rather than into a
# teardown that mysteriously succeeds two stages later.
pin_dev() {
	local dev="/dev/mapper/$1" file="$PIN_PREFIX.$1.pid" i
	if [ ! -e "$dev" ]; then
		echo "missing $dev" >&2
		return 1
	fi
	rm -f "$file"
	setsid nohup bash -c \
		"exec 3<'$dev'; echo \$\$ >'$file'; exec sleep 3600" \
		</dev/null >/dev/null 2>&1 &
	for ((i = 0; i < 50; i++)); do
		[ -s "$file" ] && break
		sleep 0.1
	done
	if [ ! -s "$file" ]; then
		echo "nothing reported holding $dev" >&2
		return 1
	fi
	echo pinned
}

# unpin_dev <dm name> — releases one pin and waits for the holder to actually
# go. The wait is load-bearing: the caller removes the device on its very next
# round trip, and a process that has been signalled but not yet reaped still
# holds its descriptor, so without it the retry would race the release and the
# stage would fail on its own instrument.
unpin_dev() {
	local file="$PIN_PREFIX.$1.pid" pid i
	pid=$(cat "$file" 2>/dev/null || true)
	if [ -n "$pid" ]; then
		kill "$pid" >/dev/null 2>&1
		for ((i = 0; i < 50; i++)); do
			kill -0 "$pid" >/dev/null 2>&1 || break
			sleep 0.1
		done
		kill -9 "$pid" >/dev/null 2>&1
	fi
	rm -f "$file"
	echo unpinned
}

# The suite's mdadm (repair's four badstop stages, each arming one stop
# through badstop_keep; cnagent_integtest.md, Cases, repair): first in the cn
# agent's PATH (start_cn_agent), it runs the real mdadm with the arguments it
# was given, unless the stop hold's flag file stands (md_hold_arm) and the
# call is a stop: it then first opens the array from a process of its own,
# whose pid it keeps as a pin's, so that unpin_all ends it, and md refuses the
# stop for real, as it refuses the stop of any array that is open. The flag
# goes with the first stop it meets.
MD_WRAP_DIR=$WORK/mdwrap
MD_HOLD_FLAG=/var/tmp/dnv-it-md-hold.armed

# md_wrap_install writes the suite's mdadm into MD_WRAP_DIR, naming the
# node's own mdadm by its path, and prints "installed".
md_wrap_install() {
	local real
	real=$(PATH=/usr/sbin:/usr/bin:/sbin:/bin command -v mdadm) || {
		echo "md_wrap_install: no mdadm on this node" >&2
		return 1
	}
	mkdir -p "$MD_WRAP_DIR" || return 1
	cat >"$MD_WRAP_DIR/mdadm" <<WRAP_EOF || return 1
#!/bin/sh
if [ "\$1" = --stop ] && [ -n "\$2" ] && rm "$MD_HOLD_FLAG" 2>/dev/null; then
	setsid sleep 600 <"\$2" >/dev/null 2>&1 &
	echo \$! >"$PIN_PREFIX.mdhold.pid"
	sleep 0.5
fi
exec $real "\$@"
WRAP_EOF
	chmod 0755 "$MD_WRAP_DIR/mdadm" || return 1
	echo installed
}

# md_hold_arm sets the stop hold's flag; prints "armed".
md_hold_arm() {
	: >"$MD_HOLD_FLAG" || return 1
	echo armed
}

# md_hold_state prints "held" while the hold's process lives and holds an
# md device open, "armed" while the flag still waits for a stop, and
# "none" otherwise.
md_hold_state() {
	local pid fd
	pid=$(cat "$PIN_PREFIX.mdhold.pid" 2>/dev/null)
	if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
		for fd in /proc/"$pid"/fd/*; do
			case "$(readlink "$fd" 2>/dev/null)" in
			/dev/md*)
				echo held
				return 0
				;;
			esac
		done
	fi
	if [ -e "$MD_HOLD_FLAG" ]; then echo armed; else echo none; fi
}

# md_hold_release ends the hold's process and takes the flag away; prints
# "released" once the process is gone, and fails, saying so, when it still
# lives 10 s after its kill.
md_hold_release() {
	local pid i
	rm -f "$MD_HOLD_FLAG"
	pid=$(cat "$PIN_PREFIX.mdhold.pid" 2>/dev/null)
	if [ -n "$pid" ]; then
		kill -9 "$pid" >/dev/null 2>&1
		for ((i = 0; i < 40; i++)); do
			kill -0 "$pid" 2>/dev/null || break
			sleep 0.25
		done
		if kill -0 "$pid" 2>/dev/null; then
			echo "md_hold_release: the holder, pid $pid, lives after its kill" >&2
			return 1
		fi
	fi
	rm -f "$PIN_PREFIX.mdhold.pid"
	echo released
}

# unpin_all releases every pin on this VM, whoever left it behind. A pin that
# survived a failed stage would make the NEXT run's teardown fail on a device
# nothing is testing, and the failure would name the sweep rather than the pin.
unpin_all() {
	local file pid
	for file in "$PIN_PREFIX".*.pid; do
		[ -e "$file" ] || continue
		pid=$(cat "$file" 2>/dev/null || true)
		[ -z "$pid" ] || kill -9 "$pid" >/dev/null 2>&1
		rm -f "$file"
	done
	return 0
}

# iptables_bin resolves the binary, or prints nothing. It exists because the
# binary lives in /usr/sbin and every command here arrives through `sudo bash
# -c`, whose secure_path is not the invoking user's: a partition that silently
# ran nothing would look exactly like a fabric that never noticed the loss,
# which is the one failure a partition stage must not mistake for a pass.
iptables_bin() {
	if command -v iptables >/dev/null 2>&1; then
		echo iptables
	elif [ -x /usr/sbin/iptables ]; then
		echo /usr/sbin/iptables
	else
		echo ""
	fi
}

# have_iptables reports the partition stages' one lab prerequisite (case T's
# S4 on vm2, case A's degrade on vm1). Each stage asks before it partitions
# anything, so a VM without the binary fails with a sentence instead of with
# a path that simply never goes down.
have_iptables() {
	if [ -n "$(iptables_bin)" ]; then echo yes; else echo no; fi
}

# partition_from <ip> — drops every packet this VM receives from <ip> aimed at
# the nvme-tcp port. One direction and one port, deliberately: it takes the
# legs the other VM's cn agent holds into THIS VM's sides, and the gRPC
# control plane both drivers need and this VM's own outbound connections
# (their replies carry the port as the SOURCE, not the destination) keep
# working. The emulated host's paths keep working when the host runs on THIS
# VM (case T's S4); partitioned from the host's VM (case A's degrade), the
# host's path into this VM's cn agent goes as well.
partition_from() {
	local ipt
	ipt=$(iptables_bin)
	if [ -n "$ipt" ] &&
		"$ipt" -I INPUT -s "$1" -p tcp --dport "$TR_SVC_ID" -j DROP \
			>/dev/null 2>&1; then
		echo partitioned
	else
		echo failed
	fi
}

# unpartition_from <ip> — removes the rule, and keeps removing it until there
# is none left: `-I` run twice leaves two identical rules, `-D` takes one, and
# a single rule left behind would black-hole the next case's legs with nothing
# in any log to say why.
unpartition_from() {
	local i ipt
	ipt=$(iptables_bin)
	if [ -n "$ipt" ]; then
		for ((i = 0; i < 16; i++)); do
			"$ipt" -D INPUT -s "$1" -p tcp --dport "$TR_SVC_ID" -j DROP \
				>/dev/null 2>&1 || break
		done
	fi
	echo unpartitioned
}

# bad_sectors <dm name> <sector> <kind> — reloads one single-target
# dm-linear so that eight sectors from <sector> fail (cnagent.md CN12, The md
# check): kind flakey fails their reads and lets writes land (dm-flakey with
# error_reads), as a disk sector its rewrite heals does; kind error fails
# both, as a sector nothing can rewrite. The rest keeps the linear's own
# mapping, and the device stays live across the swap (suspend, reload,
# resume). The table it found goes to <dm name>.table under $WORK, which
# good_sectors puts back. Prints the new table.
bad_sectors() {
	local name=$1 start=$2 kind=$3 table len dev off bad
	table=$(dmsetup table "$name") || return 1
	set -- $table
	[ "$3" = linear ] || { echo "bad_sectors: $name is not one linear: $table" >&2; return 1; }
	len=$2 dev=$4 off=$5
	printf '%s\n' "$table" >"$WORK/$name.table"
	case "$kind" in
	flakey) bad="$start 8 flakey $dev $((off + start)) 0 86400 1 error_reads" ;;
	error) bad="$start 8 error" ;;
	*) echo "bad_sectors: unknown kind $kind" >&2; return 1 ;;
	esac
	printf '0 %s linear %s %s\n%s\n%s %s linear %s %s\n' "$start" "$dev" "$off" \
		"$bad" "$((start + 8))" "$((len - start - 8))" "$dev" "$((off + start + 8))" |
		dmsetup load "$name" || return 1
	dmsetup suspend --nolockfs "$name" && dmsetup resume "$name" || return 1
	dmsetup table "$name"
}

# good_sectors <dm name> — puts back the table bad_sectors found.
good_sectors() {
	local name=$1
	dmsetup load "$name" <"$WORK/$name.table" || return 1
	dmsetup suspend --nolockfs "$name" && dmsetup resume "$name" || return 1
	rm -f "$WORK/$name.table"
	dmsetup table "$name"
}

# ipt_chain <chain> — this node's rules of one iptables chain in `-S` form,
# or one line saying they are unknown when there is no iptables or the
# listing fails, for throttle_rules' reason: the rule readers below print
# what they find, and their callers' empty check would read a listing that
# did not answer as a rule that is gone. It fails in the second case, so a
# reader prints the line and filters nothing.
ipt_chain() {
	local ipt out nl=$'\n'
	ipt=$(iptables_bin)
	if [ -z "$ipt" ]; then
		echo "no iptables on this node, the $1 rules are unknown"
		return 1
	fi
	if out=$("$ipt" -S "$1" 2>&1); then
		printf '%s\n' "$out"
	else
		echo "iptables -S $1 failed, the rules are unknown: ${out//$nl/; }"
		return 1
	fi
}

# partition_rules <ip> — the rules unpartition_from is supposed to have taken.
# Empty output is the assertion, and reading it after the removal is what turns
# "we ran -D" into "the rule is gone"; a listing that did not answer prints
# its line (ipt_chain).
partition_rules() {
	local rules
	rules=$(ipt_chain INPUT) || {
		printf '%s\n' "$rules"
		return 0
	}
	printf '%s\n' "$rules" |
		grep -F -- "-s $1" | grep -F -- "--dport $TR_SVC_ID" || true
}

# writer_loop <dev> — the body start_writer detaches. It writes through the
# suite's own write_probe, which is where the dd rule (dnagent_integtest.md,
# Assumptions and preflight checks) lives: no iflag=, no
# oflag=, and a refused write reported as a word instead of as an exit status.
# Every write here is EXPECTED to fail, or to hang queued at the host's
# multipath head, once the teardown starts, so nothing in the loop may read a
# failure as a reason to stop. Only the flag file and the iteration cap end it
# — the cap because a stage that died between start and stop takes the flag
# file's removal with it, and a writer left running would hold a namespace
# open across the next case — and a hanging write holds it at that write until
# stop_writer kills it. Each word lands in $WRITER_RES, one per line, which is
# what S3 counts (writer_counts).
writer_loop() {
	local i
	# Its own pid, for stop_writer, and for pin_dev's reason: `$!` in the
	# starter names setsid, which forks instead of execing when it is already
	# a process-group leader, and a pidfile naming a process that has already
	# exited would leave the writer running with nothing able to name it.
	echo "$$" >"$WRITER_PID"
	for ((i = 0; i < 900; i++)); do
		[ -e "$WRITER_FLAG" ] || break
		write_probe "$1" 0 >>"$WRITER_RES"
		write_probe "$1" 1 >>"$WRITER_RES"
		write_probe "$1" 2 >>"$WRITER_RES"
		write_probe "$1" 3 >>"$WRITER_RES"
		sleep 0.2
	done
	rm -f "$WRITER_FLAG"
	return 0
}

# start_writer <dev> — writer_loop, detached, with both descriptors redirected
# for pin_dev's reason: the caller reads this through `$(…)` over ssh. The loop
# re-enters this same file by name, which is what keeps the writing itself in
# write_probe rather than in a second copy of a dd command line that the dd
# rule (dnagent_integtest.md, Assumptions and preflight checks) would then
# have to be remembered for twice.
start_writer() {
	local i
	rm -f "$WRITER_PID"
	: >"$WRITER_RES"
	: >"$WRITER_FLAG"
	setsid nohup bash "$0" writer_loop "$1" </dev/null >/dev/null 2>&1 &
	for ((i = 0; i < 50; i++)); do
		[ -s "$WRITER_PID" ] && break
		sleep 0.1
	done
	if [ ! -s "$WRITER_PID" ]; then
		rm -f "$WRITER_FLAG"
		echo "nothing reported writing to $1" >&2
		return 1
	fi
	echo started
}

# stop_writer takes the flag away, which is how the loop ends on its own at its
# next check, and signals the recorded pid as the backstop for a loop sitting
# between two checks — including one whose dd is queued at the multipath head.
# The recorded pid is the loop's shell, which waits for its dd interruptibly,
# so the SIGKILL ends the LOOP at once: no further write starts. It does not
# end that dd. The dd is never signalled, and no signal would end it while it
# sleeps uninterruptibly; it keeps its queued write until host_disconnect
# deletes the host's controllers, which fails the write and lets it exit (S3
# checks that it does, wait_writer_gone). Its standard descriptors are the
# results file and /dev/null, never the ssh pipe, so it does not hold this
# function's `$(…)` open either.
#
# It never WAITS for the writer to die, and it signals by PID and never by
# pattern. Both are deliberate. A write still queued against a namespace whose
# last path has gone is exactly the IO the stage wanted in flight, and a task
# in uninterruptible sleep cannot be ended by any deadline (the finding open_rc
# records) — so waiting here would hang the `$(…)` that reads this function. And
# `pkill -f` matches the whole command line of every process on the node,
# INCLUDING the `sudo bash -c` wrapper the suite's own ssh puts this call
# inside: a pattern that named the loop would be a pattern that can kill the
# shell issuing the kill. The bracket trick does not help, because what appears
# in that wrapper's argv is the plain word, not the bracketed one.
stop_writer() {
	local pid
	rm -f "$WRITER_FLAG"
	pid=$(cat "$WRITER_PID" 2>/dev/null || true)
	[ -z "$pid" ] || kill -9 "$pid" >/dev/null 2>&1
	rm -f "$WRITER_PID" "$WRITER_RES"
	echo stopped
}

# writer_counts — the writer's results so far, as `ok=<n> eio=<m>`. A results
# file that cannot be read FAILS the call instead of reading as zeros: S3
# compares these counts across the teardown, and an `ok=0` from a file that
# is not there would satisfy "no write succeeded since" by seeing nothing.
writer_counts() {
	local res ok eio
	if ! res=$(cat "$WRITER_RES" 2>/dev/null); then
		echo "the writer's results ($WRITER_RES) cannot be read" >&2
		return 1
	fi
	ok=$(printf '%s\n' "$res" | grep -cx ok) || true
	eio=$(printf '%s\n' "$res" | grep -cx eio) || true
	echo "ok=$ok eio=$eio"
}

# wait_writer <ok|eio> <min> <secs> — polls until the writer has reported at
# least <min> writes of that result, then prints writer_counts. S3 reads it
# once, for an `ok` before the sides go, because a writer is only an
# instrument once it is seen to work: one whose every write failed — a node
# that is not the namespace, a dd refusing its arguments — would reduce the
# stage to S1 with a loop beside it. A read that fails ends the wait at once
# (writer_counts). Each read is local to this VM: one ssh round trip.
wait_writer() {
	local got n i
	for ((i = 0; i < $3 * 5; i++)); do
		got=$(writer_counts) || return 1
		n=${got#*"$1="}
		n=${n%% *}
		if [ "$n" -ge "$2" ]; then
			echo "$got"
			return 0
		fi
		sleep 0.2
	done
	echo "the writer reported $got after $3s, want $1 >= $2" >&2
	return 1
}

# writer_in_flight <dev> <okmax> <eio0> <age> <secs> — S3's closing read of
# the writer, taken once both CNs are clean, against the counts S3 read as the
# sides went. It asks two things, polling for up to <secs>:
#
#   * No write SUCCEEDED since: `ok` above <okmax> fails at once, exit 2. S3's
#     comment says why the bound it passes is one above what it read.
#   * One write FAILED since (`eio` above <eio0>) or is still OUTSTANDING: the
#     writer's own current dd to <dev>, in uninterruptible sleep and running
#     for at least <age> seconds. With both CNs clean nothing below the host
#     can complete that write any more — it is queued at the host's multipath
#     head, which keeps IO without a path while any controller of it is
#     still reconnecting, and host_disconnect is what will fail it. The age
#     keeps a dd seen in D for the instant every write spends there from
#     counting: it must have gone unanswered for seconds, which no answered
#     write does.
#
# Prints the evidence it found and exits 0; exits 1 when neither shows within
# <secs>; exits 3 when a read fails — the counts, the writer's pid, the
# process listing — because a read that fails must not pass for "nothing
# happened". The dd is the writer's child (the loop's shell forks each dd of
# write_probe directly, and $WRITER_PID is that shell), named `dd` in its argv
# and carrying its own `of=<dev>`, as wait_write_blocked matches it.
writer_in_flight() {
	local dev=$1 okmax=$2 eio0=$3 age=$4 secs=$5
	local got ok eio wpid procs dd kind n i
	for n in "$okmax" "$eio0" "$age" "$secs"; do
		case "$n" in
		'' | *[!0-9]*)
			echo "writer_in_flight: '$n' is not a count" >&2
			return 3
			;;
		esac
	done
	for ((i = 0; i < secs * 5; i++)); do
		got=$(writer_counts) || return 3
		ok=${got#ok=}
		ok=${ok%% *}
		eio=${got##*eio=}
		if [ "$ok" -gt "$okmax" ]; then
			# What the node is, for the report: dd creates its output, so a
			# write after the host lost the namespace's node goes to a regular
			# file in its place and reports `ok` without reaching any stack.
			kind="NOT a block device"
			[ ! -b "$dev" ] || kind="a block device"
			echo "a write succeeded after the sides went: $got, want ok <=" \
				"$okmax ($dev is $kind)" >&2
			return 2
		fi
		if [ "$eio" -gt "$eio0" ]; then
			echo "failed: $got"
			return 0
		fi
		wpid=$(cat "$WRITER_PID" 2>/dev/null) || wpid=
		case "$wpid" in
		'' | *[!0-9]*)
			echo "the writer's pid ($WRITER_PID) cannot be read: '$wpid'" >&2
			return 3
			;;
		esac
		procs=$(ps -eo pid=,ppid=,stat=,etimes=,wchan:32=,args= 2>/dev/null)
		if [ -z "$procs" ]; then
			echo "the process listing cannot be read" >&2
			return 3
		fi
		dd=$(printf '%s\n' "$procs" |
			awk -v p="$wpid" -v a="$age" -v w="of=$dev" '
			    $2 == p && $3 ~ /^D/ && $4 >= a && $6 == "dd" && index($0, w) {
			        print "pid " $1 ", " $3 " for " $4 "s in " $5; exit }')
		if [ -n "$dd" ]; then
			echo "outstanding: dd $dd; $got"
			return 0
		fi
		sleep 0.2
	done
	echo "no write failed and none is outstanding after ${secs}s: $got;" \
		"writer $wpid $(kill -0 "$wpid" 2>/dev/null && echo running ||
			echo gone), its children:" \
		"$(printf '%s\n' "$procs" | awk -v p="$wpid" '$2 == p' |
			tr '\n' ';')" >&2
	return 1
}

# wait_writer_gone <dev> <secs> — polls until no dd writing to <dev> is left
# on this VM, and prints `gone`. S3 reads it after host_disconnect, because
# stop_writer ends only the loop: a dd whose write is queued at the multipath
# head outlives it, and deleting the host's controllers is what fails that
# write and lets the dd exit. A dd still there after <secs> is a write the
# disconnect did not end, still holding the namespace open, and fails the
# call; so does a process listing that cannot be read. It matches the dd as
# writer_in_flight does — `dd` in its argv, its own `of=<dev>` — but by no
# pid: stop_writer has removed the pid file, and the dd, orphaned, is no
# longer the loop's child anyway.
wait_writer_gone() {
	local procs left i
	for ((i = 0; i < $2 * 5; i++)); do
		procs=$(ps -eo pid=,stat=,etimes=,args= 2>/dev/null)
		if [ -z "$procs" ]; then
			echo "the process listing cannot be read" >&2
			return 1
		fi
		left=$(printf '%s\n' "$procs" | awk -v w="of=$1" \
			'$2 !~ /^Z/ && $4 == "dd" && index($0, w)')
		if [ -z "$left" ]; then
			echo gone
			return 0
		fi
		sleep 0.2
	done
	echo "a write to $1 is still running $2s after the disconnect: $left" >&2
	return 1
}

# --- log readers -------------------------------------------------------------
#
# The agent stamps every record with the trace id of the request that caused
# it, so an ordered event stream of one converge is exactly one trace id. The
# startup reconcile and the CN11 probers mint their own ids, which is why
# clone_xfer's rebuild and the restart case read a freshly rotated log with no
# filter.
#
# Every reader below feeds an assertion on what it prints, most of them that a
# record is absent, so each one FAILS — a line on stderr and a non-zero status
# — when the log is missing or cannot be read: printing nothing instead would
# pass every such assertion on a log nobody read (cnagent_integtest.md,
# Conventions, Negatives are exact). Each filter runs as ONE jq evaluation
# (`-n` and `inputs`), so an error on any record fails the call, where one
# evaluation per record leaves the status to the last record alone; `-R`,
# `fromjson?` and `objects` drop a line the agent is still appending, the one
# record a read may tear, and any line of the log that is not a record.

# log_readable <log> — fails, saying so, unless <log> is a file this helper
# can read.
log_readable() {
	[ -f "$1" ] && [ -r "$1" ] && return 0
	echo "agent log $1 is missing or unreadable" >&2
	return 1
}

# events <log> [trace] — os commands as "cmd args…", configfs attribute
# writes as "write <path> <data>", the directory listings the agent makes
# in its own process (`os read dir` records) as "list <path>" and its
# in-process discards (`os discard ranges`) as one
# "discard --offset <o> --length <l> <dev>" per range the record lists as
# done, and "discard-failed …" for each listed range past the done count,
# the ranges the kernel refused or never reached, in log order.
events() {
	log_readable "$1" || return 1
	jq -rnR --arg t "${2:-}" '
	    inputs | fromjson? // empty | objects
	    | select($t == "" or .trace_id == $t)
	    | if .msg == "os command" then
	        .cmd + " " + ((.args // []) | join(" "))
	      elif .msg == "os discard ranges" then
	        .path as $p | (.done // 0) as $n | (.ranges // []) as $r
	        | ($r[:$n][] | "discard --offset \(.[0]) --length \(.[1]) " + $p),
	          ($r[$n:][] | "discard-failed --offset \(.[0]) --length \(.[1]) " + $p)
	      elif .msg == "os write file direct" then
	        "write " + .path + " " + (.data // "")
	      elif .msg == "os read dir" then
	        "list " + .path
	      elif .msg == "os read block direct" then
	        "readsb " + .path + " off=\(.offset) len=\(.length)"
	      else empty end' "$1" || return 1
}

cn_events() { events "$CN_LOG" "${1:-}"; }

# cn_msg <trace> <msg> — the cn agent's own records of one msg under one
# trace id, one compact JSON object a line, in log order; it fails as
# log_readable does.
cn_msg() {
	log_readable "$CN_LOG" || return 1
	jq -cnR --arg t "$1" --arg m "$2" '
	    inputs | fromjson? // empty | objects
	    | select(.trace_id == $t and .msg == $m)' "$CN_LOG" || return 1
}

# cn_log_lines — the cn log's length in lines, a mark the two readers below
# start after. A stage reads "since" a mark instead of by trace id when the
# records it wants may carry another id than its own: the startup
# reconcile's, which mints its own (cnagent.md CN2), or one the agent would
# make itself for a converge of its own, of which a stage checks there is
# none.
cn_log_lines() {
	local n
	log_readable "$CN_LOG" || return 1
	n=$(wc -l <"$CN_LOG") || return 1
	echo $((n))
}

# cn_log_since <mark> — the cn log's lines after line <mark>, for the two
# readers below; it fails as log_readable does.
cn_log_since() {
	log_readable "$CN_LOG" || return 1
	tail -n "+$(($1 + 1))" "$CN_LOG"
}

# JQ_PROBE_RM defines probe_rm for the log readers below (cn_cmds_since,
# mutations): an "os command" record that is the store test's removal of
# its own probe file, an `rm` whose every absolute argument is a local
# store file named probe-cn- (cnagent.md CN28). It runs
# every DnStoreTestInterval under a trace id of the agent's own and touches
# local state, not the node's, so it is the suite's own exception, as the
# dn suite's mutation reader leaves out the dn agent's (dnagent_test.sh,
# mutations): a stage that reads what the agent ran by itself, or what it
# mutated, would otherwise fail whenever a test's tick falls in its window.
JQ_PROBE_RM='def probe_rm: .cmd == "rm" and
	    ((.args // []) | map(select(startswith("/")))
	      | length > 0 and all(test("/probe-cn-")));
	'

# cn_cmds_since <mark> <prefix> — the os command records after line <mark>,
# and the in-process discards rendered as events renders them, whose
# "cmd args…" starts with <prefix> (empty: every one), each printed as
# "<trace_id> cmd args…", in log order.
cn_cmds_since() {
	local recs
	recs=$(cn_log_since "$1") || return 1
	printf '%s\n' "$recs" | jq -rnR --arg p "$2" "$JQ_PROBE_RM"'
	    inputs | fromjson? // empty | objects
	    | .trace_id as $t
	    | if .msg == "os command" then
	        select(probe_rm | not)
	        | .cmd + " " + ((.args // []) | join(" "))
	      elif .msg == "os discard ranges" then
	        .path as $d | (.done // 0) as $n | (.ranges // []) as $r
	        | ($r[:$n][] | "discard --offset \(.[0]) --length \(.[1]) " + $d),
	          ($r[$n:][] | "discard-failed --offset \(.[0]) --length \(.[1]) " + $d)
	      else empty end
	    | select(startswith($p))
	    | $t + " " + .' || return 1
}

# cn_requests_since <mark> <method> <sp> <cntlr> — how many `grpc server
# request` records of one unary method for one cntlr follow line <mark>. The
# ids are decimal, as the log renders a request's uint64 fields.
cn_requests_since() {
	local recs
	recs=$(cn_log_since "$1") || return 1
	printf '%s\n' "$recs" | jq -rnR --arg m "$2" \
	    --argjson sp "$3" --argjson c "$4" '
	    [inputs | fromjson? // empty | objects
	    | select(.msg == "grpc server request")
	    | select((.method | split("/") | last) == $m)
	    | select(.data.cntlr_pointer.sp_id == $sp
	        and .data.cntlr_pointer.cntlr_id == $c)]
	    | length' || return 1
}

# mutations [trace] [log] — every mutating operation in a cn agent log
# (cnagent_integtest.md, Conventions, Mutation-free, and Cases, restart). An
# empty trace means the whole log; naming one scopes the
# answer to a single converge, which is what lets a stage prove that *its own*
# syncup mutated nothing but dm devices (`cnagent_integtest.md`, Cases,
# thinbm). The CN11 leg health probers do not use the OsClient (osclient.md,
# Exported raw helpers and the probe-IO carve-out):
# they call the raw block-IO syscalls directly and log their own records as
# `probe write block` / `probe read block direct`, which are not in this grep
# list by construction. So no path-based exemption is needed, and
# `os write block` is a mutation without qualification. The OsClient's other
# block records, `os read block` and `os read block direct`, are reads and
# not in the list; the cn agent issues the second alone, its superblock read
# of an md member (cnagent.md CN12), and the probers' `ReadBlockDirectAt`
# logs nothing (osclient.md, Exported raw helpers and the probe-IO
# carve-out). Probe commands (lsblk, dmsetup info|table|status|ls, stat,
# nvme list-subsys, and `losetup -j`, the cn agent's look for its write cache
# loop device, cnagent.md CN15) are expected and deliberately not in the
# list. Every
# directory listing, of configfs, of sysfs or of the local store, is an
# `os read dir` record, a read and never a mutation. The cn agent reads md
# state from sysfs and never runs
# `mdadm --detail`, which is a read too.
mutations() {
	local trace=${1:-} log=${2:-$CN_LOG}
	log_readable "$log" || return 1
	jq -rnR --arg t "$trace" '
	    inputs | fromjson? // empty | objects
	    | select($t == "" or .trace_id == $t)
	    | select(.msg == "os write file direct")
	      | "write file direct " + .path' "$log" || return 1
	# The verb tests bind .args first: a `[…] | index(.cmd)` would evaluate
	# .cmd against the literal array, not the record. The in-process discards
	# (osclient.md, DiscardRanges) come in the same pass, in log order, one
	# "discard --offset <o> --length <l> <dev>" line per range listed as done
	# and one "discard-failed …" line per range past the done count, so a
	# stage can order them against the commands around them.
	jq -rnR --arg t "$trace" "$JQ_PROBE_RM"'
	    inputs | fromjson? // empty | objects
	    | select($t == "" or .trace_id == $t)
	    | if .msg == "os discard ranges" then
	        .path as $p | (.done // 0) as $n | (.ranges // []) as $r
	        | ($r[:$n][] | "discard --offset \(.[0]) --length \(.[1]) " + $p),
	          ($r[$n:][] | "discard-failed --offset \(.[0]) --length \(.[1]) " + $p)
	      elif .msg == "os command" then
	        select(probe_rm | not)
	        | (.args // []) as $a
	        | select(
	            (.cmd == "dmsetup" and ($a[0] | IN("create","reload","remove",
	                  "suspend","resume","message")))
	            or (.cmd == "mdadm" and ($a | any(IN("--create","--assemble",
	                  "--add","--fail","--remove","--stop","--zero-superblock"))))
	            or (.cmd == "nvme" and ($a[0] | IN("connect","disconnect")))
	            or (.cmd == "losetup" and ($a[0] != "-j"))
	            or (.cmd | IN("blkdiscard","mount","umount","truncate",
	                  "mkdir","rmdir","ln","rm"))
	          )
	        | .cmd + " " + ($a | join(" "))
	      else empty end' "$log" || return 1
	jq -rnR --arg t "$trace" '
	    inputs | fromjson? // empty | objects
	    | select($t == "" or .trace_id == $t)
	    | select(.msg == "os write block")
	    | .msg + " " + .path' "$log" || return 1
}

# --- residue -----------------------------------------------------------------

# residue <sp16> — everything either agent still holds for one storage pool: dm
# devices, md arrays and nvmet subsystems. The teardown assertions require empty
# output, so neither `dmsetup ls` nor the `ls` of the nvmet subsystems may
# print nothing when it fails: each prints one line saying so instead, its
# error text folded into it, and that line fails the assertion — a failure
# that printed nothing would read as a clean node nobody had listed. An md
# array is named as well as its members: md_names by the array's own name,
# md_member_names by its members' dm names, which carry the sp id too — the
# one md route that still names an
# `inactive` array whose members neither udev nor mdadm can read. The member
# route adds no detection over the dm line above: while `dmsetup ls` answers,
# every member it reports is an sp dm device that the listing already shows,
# and a `dmsetup ls` that fails already fails the assertion through its own
# line. It says which array holds a member.
residue() {
	local dms subs nl=$'\n'
	if dms=$(dmsetup ls 2>&1); then
		printf '%s\n' "$dms" | awk '{print $1}' |
			grep -E "^dnv-[0-9a-f]{16}-[0-9a-f]{16}-[cd][0-9a-f]-$1-" || true
	else
		echo "dmsetup ls failed, the dm residue is unknown: ${dms//$nl/; }"
	fi
	if subs=$(ls "$NVMET/subsystems" 2>&1); then
		printf '%s\n' "$subs" | grep -E ":$1:" || true
	else
		echo "ls $NVMET/subsystems failed, the nvmet residue is unknown: ${subs//$nl/; }"
	fi
	md_names | grep -E "dnv-$1-[0-9a-f]+-[0-9a-f]+" || true
	md_member_names |
		grep -E " dnv-[0-9a-f]{16}-[0-9a-f]{16}-[cd][0-9a-f]-$1-" || true
}

# cn_residue <cn16> — every dm device of one CN plus the test's host-facing
# subsystems (their NQNs carry no id, so they are matched by prefix;
# cnagent_integtest.md, Cases, smoke). A
# `dmsetup ls` or an `ls` of the nvmet subsystems that fails prints one line
# saying so, for residue's reason.
# agent_dm_names keeps printing nothing on a failed `dmsetup ls`: cleanup
# hands every name it prints to dm_force_remove, which would take the words
# of such a line for device names.
cn_residue() {
	local dms subs nl=$'\n'
	if dms=$(dmsetup ls 2>&1); then
		printf '%s\n' "$dms" | awk '{print $1}' |
			grep -E "^dnv-[0-9a-f]{16}-$1-" || true
	else
		echo "dmsetup ls failed, the dm residue is unknown: ${dms//$nl/; }"
	fi
	if subs=$(ls "$NVMET/subsystems" 2>&1); then
		printf '%s\n' "$subs" | grep -F "$NQN_IT_PREFIX" || true
	else
		echo "ls $NVMET/subsystems failed, the nvmet residue is unknown: ${subs//$nl/; }"
	fi
}

# --- setup / teardown --------------------------------------------------------

# install_udev_rules writes the udev rules every node that runs a dnv agent
# carries, the files of deploy/udev/ whose texts this helper carries
# (UDEV_RULES), into $UDEV_DIR and reloads udev (architecture.md, Components:
# invocation reference): the dm rule keeps the system's rules off dnv's dm
# devices, the md mask leaves the agent the only assembler of a dnv array,
# and the md array rule keeps the stock rules off what a host wrote at a dnv
# array's start. Each file goes in by a rename, so udev never reads half of
# one. Removed again by cleanup — the VMs are shared lab machines.
install_udev_rules() {
	local name
	[ "${#UDEV_RULES[@]}" -gt 0 ] || {
		echo "install_udev_rules: the helper carries no udev rule" >&2
		return 1
	}
	for name in "${!UDEV_RULES[@]}"; do
		if ! printf '%s\n' "${UDEV_RULES[$name]}" >"$UDEV_DIR/.$name.tmp" ||
			! mv -f "$UDEV_DIR/.$name.tmp" "$UDEV_DIR/$name"; then
			rm -f "$UDEV_DIR/.$name.tmp"
			echo "install_udev_rules: writing $UDEV_DIR/$name failed" >&2
			return 1
		fi
	done
	udevadm control --reload >/dev/null 2>&1
	echo installed
}

# remove_udev_rules removes what install_udev_rules writes and reloads udev;
# a file that is not there counts as removed.
remove_udev_rules() {
	local name
	for name in "${!UDEV_RULES[@]}"; do
		rm -f "$UDEV_DIR/$name" "$UDEV_DIR/.$name.tmp"
	done
	udevadm control --reload >/dev/null 2>&1
	echo removed
}

# --- the system's md check timers -------------------------------------------
#
# MD_CHECK_TIMERS are the two systemd timers by which the distribution's
# mdadm package runs md's check on every md array of the machine
# (architecture.md, Components: invocation reference, The system's md
# check). A controller node masks them, so that no check but dnv's own runs
# on a dnv array: md starts no recovery while a check runs, and a check the
# system began can end a request of the worker's as done.
MD_CHECK_TIMERS="mdcheck_start.timer mdcheck_continue.timer"

# mask_md_timers masks the two timers and stops them, then reads them back:
# it prints `masked` when `systemctl is-enabled` reads both masked, and the
# states it read otherwise. The word is the evidence: a mask can fail on a
# read-only /etc or under no running systemd.
mask_md_timers() {
	local unit state out=""
	# A mask in place is left alone: each mask reloads the system manager,
	# and a suite starts its cn agents more than once.
	for unit in $MD_CHECK_TIMERS; do
		state=$(systemctl is-enabled "$unit" 2>/dev/null) || true
		[ "$state" = masked ] || out=again
	done
	if [ -n "$out" ]; then
		# shellcheck disable=SC2086 # two unit names, split on purpose
		systemctl mask --now $MD_CHECK_TIMERS >/dev/null 2>&1 || true
	fi
	out=""
	for unit in $MD_CHECK_TIMERS; do
		state=$(systemctl is-enabled "$unit" 2>/dev/null) || true
		[ "$state" = masked ] || out="$out $unit=${state:-unreadable}"
	done
	if [ -z "$out" ]; then
		echo masked
	else
		echo "${out# }"
	fi
	return 0
}

# unmask_md_timers takes the masks away again, as the cleanup takes the udev
# rules away.
unmask_md_timers() {
	# shellcheck disable=SC2086 # two unit names, split on purpose
	systemctl unmask $MD_CHECK_TIMERS >/dev/null 2>&1 || true
	echo unmasked
	return 0
}

# udev_rules_check prints one line for each fault of the udev rules of
# deploy/udev/ on this node, and nothing when there is none: udevadm verify
# refuses a text the helper carries; a stock file a rule sorts against is
# missing — 55-dm.rules, which sets a dm device's name before
# 58-dnv-dm.rules reads it, 63-md-raid-arrays.rules, which reads an md
# array's name and probes its start before 63-zz-dnv-md-array.rules, and
# 64-md-raid-assembly.rules, which the mask switches off; and, given
# "installed", a rule file that $UDEV_DIR does not hold as the helper
# carries it.
udev_rules_check() {
	local name f dir found tmp out
	if tmp=$(mktemp -d); then
		for name in "${!UDEV_RULES[@]}"; do
			printf '%s\n' "${UDEV_RULES[$name]}" >"$tmp/$name"
		done
		out=$(udevadm verify --no-summary "$tmp"/*.rules 2>&1) ||
			echo "udevadm verify refuses the rules: ${out//$'\n'/; }"
		rm -rf "$tmp"
	else
		echo "mktemp -d failed"
	fi
	for f in 55-dm.rules 63-md-raid-arrays.rules 64-md-raid-assembly.rules; do
		found=0
		for dir in /usr/lib/udev/rules.d /lib/udev/rules.d; do
			[ -r "$dir/$f" ] && found=1
		done
		[ "$found" = 1 ] || echo "no stock $f"
	done
	if [ "${1:-}" = installed ]; then
		for name in "${!UDEV_RULES[@]}"; do
			[ "$(cat "$UDEV_DIR/$name" 2>/dev/null)" = "${UDEV_RULES[$name]}" ] ||
				echo "$UDEV_DIR/$name is not deploy/udev/$name"
		done
	fi
	return 0
}

kill_role() { # <dn|cn>
	local i
	pkill -f "dnv-agent $1" >/dev/null 2>&1
	for ((i = 0; i < 20; i++)); do
		pgrep -f "dnv-agent $1" >/dev/null 2>&1 || break
		sleep 0.25
	done
	pkill -9 -f "dnv-agent $1" >/dev/null 2>&1
	if pgrep -f "dnv-agent $1" >/dev/null 2>&1; then
		echo STILL_RUNNING
	else
		echo stopped
	fi
}

agent_dm_names() {
	dmsetup ls 2>/dev/null | awk '{print $1}' |
		grep -E '^dnv-[0-9a-f]{16}-[0-9a-f]{16}-[cd][0-9a-f]-' || true
}

# suspended_agent_dms — the agent dm devices currently held suspended. The cn
# agent leaves none across a converge pass (architecture.md,
# Namespace suspend semantics: an effectively suspended
# namespace is parked, live), so on a CN VM outside a DN cutover window this
# prints nothing; `resume_suspended` uses the same `attr` column to sweep.
suspended_agent_dms() {
	local row name
	# `:..s` and NOT `:.-s`: attr is L/I/s/r-w, so pinning the second column to
	# `-` would skip a device that also has an INACTIVE TABLE loaded — `LIsw`,
	# exactly what an interrupted `Dm.Reload` (suspend, load, resume) leaves,
	# which is the state this sweep exists for. agent/dm.go reads index 2 alone.
	for row in $(dmsetup info -c --noheadings -o name,attr 2>/dev/null |
		grep -E '^dnv[-a-z0-9]*.*:..s'); do
		name=${row%%:*}
		case "$name" in
		dnv-*) printf '%s\n' "$name" ;;
		esac
	done
	return 0
}

# dnv_dm_cnt — how many dnv dm devices `dmsetup info`'s name,attr listing shows
# at all. suspended_agent_dms answers with the empty string both when nothing
# is suspended and when its pipeline is broken (a failed dmsetup, a changed
# separator, a wrong prefix), so the assertion built on it needs this second
# number to tell those apart.
dnv_dm_cnt() {
	dmsetup info -c --noheadings -o name,attr 2>/dev/null |
		grep -cE '^dnv[-a-z0-9]*.*:' || true
}

# dm_kind_names <kind> [node16] — the dm devices of one kind, optionally of one
# node only. Both roles name their devices dnv-{cluster}-{node}-{kind}-…, and
# the kind carries the role letter (c0…ca, d0…d5), so it never overlaps
# between the roles; the node id scopes a teardown pass to one of the two
# agents sharing this VM.
dm_kind_names() {
	agent_dm_names | awk -F- -v k="$1" -v n="${2:-}" \
		'$4 == k && (n == "" || $3 == n)'
}

# clone_bm_files <cluster16> <cn16> <sp16> <clone16> — the basenames of one
# clone's bitmap chunk files in the cn store, sorted. A clone chunk is
# addressed by the PAIR (src_slice_idx, bm_idx), so LocalCloneBmPath ends in
# TWO %02x segments (cnagent.md, Names and constants in `common`) where the single-index
# format had one.
# The name is only an address — the reconcile decodes the pair from the
# persisted PushCloneBitmapRequest inside the file — which is exactly why it
# needs asserting here: a wrong name would still reload correctly, so no reply
# assertion can catch it. Empty output means no chunk file at all.
clone_bm_files() {
	local f base
	for f in "$WORK"/cn-store/clone-bm-"$1"-"$2"-"$3"-"$4"-*; do
		[ -e "$f" ] || continue
		base=${f##*/}
		# The agent writes through a "{name}.tmp-XXXX" file in the same
		# directory and removes it on every path; skip one a crash left
		# behind rather than reporting it as a chunk.
		case "$base" in *.tmp-*) continue ;; esac
		printf '%s\n' "$base"
	done | sort
}

# resume_suspended sweeps up suspended dm devices before anything reads them.
# A dn cutover window holds linears suspended (DN12's fence, bounded by
# SuspendSeconds), and an interrupted reload can leave anything so. On CN VMs
# it is debris cleanup only: an effectively suspended namespace is *parked*,
# live on the td's dm-error (CN16; architecture.md, Namespace suspend
# semantics), so the only suspended CN device a run can meet is one a killed
# agent or a failed dmsetup command left behind. Anything that
# reads a suspended device (`dmsetup remove`, disabling the nvmet namespace
# above it, and above all a block-device scan) blocks in uninterruptible D
# state and wedges the node until reboot. The pattern is deliberately looser
# than agent_dm_names' so it also sweeps up any `dnv`-named debris on a shared
# lab VM — LVM's doubled-dash nodes (dnv--clone--vg-*) included, which no
# agent produces.
resume_suspended() {
	local row name
	# `:..s`, not `:.-s` — see suspended_agent_dms: `.-` would skip `LIsw`, the
	# device an interrupted reload leaves, which is the one this sweep most
	# needs to release.
	for row in $(dmsetup info -c --noheadings -o name,attr 2>/dev/null |
		grep -E '^dnv[-a-z0-9]*.*:..s'); do
		name=${row%%:*}
		timeout 10 dmsetup resume "$name" >/dev/null 2>&1
	done
	return 0
}

# dm_force_remove removes one device, falling back to --force (which swaps in
# an error table when the device is still open) rather than blocking.
dm_force_remove() {
	timeout 10 dmsetup remove "$1" >/dev/null 2>&1 && return 0
	timeout 10 dmsetup resume "$1" >/dev/null 2>&1
	timeout 15 dmsetup remove --force --retry "$1" >/dev/null 2>&1
	return 0
}

dm_remove_kind() { # <kind> [node16]
	local name
	for name in $(dm_kind_names "$1" "${2:-}"); do
		dm_force_remove "$name"
	done
}

# disconnect_prefix <nqn prefix> — every connection whose subsystem NQN starts
# with the prefix. Whole-NQN disconnects are only ever used here, where every
# path of the NQN is being retired (cnagent_integtest.md, Cases, clone_xfer).
disconnect_prefix() {
	local nqn
	for nqn in $(subsys_json | jq -r --arg p "$1" '
	        [.. | objects | select(has("NQN")) | .NQN] | unique | .[]
	        | select(startswith($p))'); do
		timeout 30 nvme disconnect -n "$nqn" >/dev/null 2>&1
	done
}

# drop_subsys_glob <nqn glob> — unlink from the port, disable and remove the
# namespaces, unlink the allowed hosts, remove the subsystem. Namespaces must
# be disabled before their backing dm devices can go.
drop_subsys_glob() {
	local subsys ns host link
	[ -d "$NVMET" ] || return 0
	for link in "$NVMET"/ports/*/subsystems/$1; do
		[ -e "$link" ] && rm -f "$link"
	done
	for subsys in "$NVMET"/subsystems/$1; do
		[ -d "$subsys" ] || continue
		for ns in "$subsys"/namespaces/*; do
			[ -d "$ns" ] || continue
			echo 0 >"$ns/enable" 2>/dev/null
			rmdir "$ns" 2>/dev/null
		done
		for host in "$subsys"/allowed_hosts/*; do
			[ -e "$host" ] && rm -f "$host"
		done
		rmdir "$subsys" 2>/dev/null
	done
	return 0
}

# md_stop_all stops every array this suite created: /proc/mdstat enumerates
# them and udev holds each one's name, with mdadm asked directly when udev does
# not. The agent's --homehost any means the name may or may not carry a
# homehost prefix, so both forms are matched, each in the exact form of the
# agent's names (common.CnMdArrayNameGlob) — the same pair the md mask of
# deploy/udev/ (install_udev_rules) matches, against the same MD_NAME
# property, so a guest's own array named after a host called dnv-... is
# never stopped.
#
# On these guests (kernel 7.0.0-31, Ubuntu 26.04 mdadm) `mdadm --detail --scan`
# prints `ARRAY /dev/md/<hex MD_DEVNAME> metadata=1.2` and no array name, so
# a filter on it would stop nothing; udev's MD_NAME has the name.
#
# THE TWO READS GO BLIND ON DIFFERENT ARRAYS, which is why both are here.
# udev's MD_NAME is imported from `mdadm --detail --no-devices --export` on the
# array (/usr/lib/udev/rules.d/63-md-raid-arrays.rules), so the udev read is
# that answer cached and the fallback is it live. udev has nothing for an array
# in state `clear` or `inactive`, because the line before that import in the
# same file jumps past it on exactly those states; mdadm has no name for an
# array whose member superblock it cannot read, as after dm_force_remove's
# `--force` puts an error target under a leg. An array that is both
# — inactive over unreadable members — is named by neither and is still
# skipped.
#
# An unreadable name matches neither pattern, so the array is left alone: this
# verb never stops an array that is not a dnv one; a guest without mdadm stops
# nothing, and one without udevadm skips the arrays only udev can name, rather
# than stopping a wrong one — which is why both are in the preflight tool list.
# Note where that list is NOT reached: preflight_vms runs after the
# unconditional start cleanup, and --cleanup-only skips it entirely, so those
# two sweeps each get one unguarded pass.
#
# The /proc/mdstat pattern is `^md[^ :]+`: `^md[0-9]*` also matches the bare
# `md` of a `md_<name> : active` line (mdadm.conf `CREATE names=yes`), and
# /dev/md is the by-name directory, so that token reads nothing and skips an
# array we own. These VMs run the default names=no; this is a trap, not a live
# failure.
md_stop_all() {
	local d name
	for d in $(grep -oE '^md[^ :]+' /proc/mdstat 2>/dev/null); do
		name=$(timeout 10 udevadm info --query=property \
			--name="/dev/$d" 2>/dev/null |
			sed -n 's/^MD_NAME=//p')
		[ -n "$name" ] || name=$(timeout 10 mdadm --detail \
			--no-devices --export "/dev/$d" 2>/dev/null |
			sed -n 's/^MD_NAME=//p')
		case "$name" in
		dnv-????????????????-??-?? | *:dnv-????????????????-??-??) ;;
		*) continue ;;
		esac
		timeout 15 mdadm --stop "/dev/$d" >/dev/null 2>&1
	done
	return 0
}

# md_names prints the MD_NAME of every assembled dnv array, one per line, by
# md_stop_all's route and for md_stop_all's reason: `mdadm --detail --scan`
# prints no `name=` field on these guests, so a `grep -oE "name=…dnv-…"`
# over it would match NOTHING and the teardown's md assertion would pass
# vacuously. Empty output is the pass, and this route makes it empty because
# there is no array, not because the field is never there.
md_names() {
	local d name
	for d in $(grep -oE '^md[^ :]+' /proc/mdstat 2>/dev/null); do
		name=$(timeout 10 udevadm info --query=property \
			--name="/dev/$d" 2>/dev/null |
			sed -n 's/^MD_NAME=//p')
		[ -n "$name" ] || name=$(timeout 10 mdadm --detail \
			--no-devices --export "/dev/$d" 2>/dev/null |
			sed -n 's/^MD_NAME=//p')
		case "$name" in
		dnv-????????????????-??-?? | *:dnv-????????????????-??-??) printf '%s\n' "$name" ;;
		esac
	done
	return 0
}

# md_member_names prints one `mdN <dm name>` line per dm member of every md
# array on the node, read straight out of sysfs
# (/sys/block/mdN/md/dev-*/block/dm/name). It is lab_wipe's member route: no
# superblock read, so it names what md_names cannot — an `inactive` array
# whose members udev holds no MD_NAME for and mdadm can no longer read — and
# a member's dm name carries its sp id, which is how residue attributes the
# array. Empty output means no array has a dm member at all.
md_member_names() {
	local name d
	for name in /sys/block/md*/md/dev-*/block/dm/name; do
		[ -r "$name" ] || continue
		d=${name#/sys/block/}
		printf '%s %s\n' "${d%%/*}" "$(cat "$name" 2>/dev/null)"
	done
	return 0
}

loop_devs() {
	{
		losetup -j "$WORK/backing.img" 2>/dev/null | cut -d: -f1
		losetup -a 2>/dev/null | grep dnv-cn-integtest | cut -d: -f1
	} | sort -u
}

# wipe_cn simulates the CN reboot of clone_xfer's stage 6 (cnagent_integtest.md,
# Cases, clone_xfer): every kernel object of one CN goes, while the dn
# objects — the side of the clone's clone meta group among them —, the
# shared port and $WORK/cn-store stay. The order is that of
# cnagent_integtest.md, Teardown and cleanup, and the dm-clone is removed
# while its :4: source connection and its clone meta group's leg connection
# are still up: a clone flushes through its source on removal and blocks
# without it, and its removal writes its last metadata to its group.
wipe_cn() { # <cn16>
	resume_suspended
	disconnect_prefix "$NQN_IT_PREFIX:hand-"
	hand_src_drop "$NQN_IT_PREFIX:hand-src"
	drop_subsys_glob "$NQN_IT_PREFIX:*"
	drop_subsys_glob "$NQN_PREFIX:9:*"
	host_link_drop "$NQN_IT_PREFIX:operator-host"
	dm_remove_kind c6 "$1"
	dm_remove_kind c7 "$1"
	# A transfer device goes once nvmet has let it go: its :4: export holds
	# it open while the namespace stands (cleanup_phase2).
	disconnect_prefix "$NQN_PREFIX:4:"
	drop_subsys_glob "$NQN_PREFIX:4:*"
	dm_remove_kind c8 "$1"
	disconnect_prefix "$NQN_PREFIX:2:"
	local kind
	for kind in c5 c4 c3 c2 c1 c0 ca c9; do
		dm_remove_kind "$kind" "$1"
	done
	md_stop_all
	echo wiped
}

# cleanup_phase1 and cleanup_phase2 implement cnagent_integtest.md,
# Teardown and cleanup. The split is what makes the
# cross-VM ordering safe: a case C clone on one VM holds an nvme connection to
# a transfer on the other, so every clone is removed (phase 1) before any
# transfer subsystem is (phase 2), and a transfer device goes only after the
# transfer subsystem whose namespace holds it open (phase 2).
cleanup_phase1() { # <cn16> [other vm ip]
	kill_role cn >/dev/null
	kill_role dn >/dev/null

	# The fault injectors (case T's three, the partition case A's degrade
	# stage reuses, clone_xfer's throttle, redund's drop of new
	# connections and its netem delay, the pause and groupcut cases'
	# two-way cut and their writer and sampler, smoke's host writers,
	# repair's stop hold, whose flag goes here and whose holder goes with
	# the pins (unpin_all), and the nodecheck case's stalled array and mdadm
	# wrapper), first and unconditionally.
	# Each of them outlives the stage that installed it and each would be
	# diagnosed as something else entirely: a pin makes the dm passes below
	# fail on a device nothing is testing, a partition rule black-holes the
	# next run's legs, a writer holds a namespace open across the
	# disconnects, and a token bucket slows every later suite's traffic to
	# the port. None of them may be conditional on this run having used
	# them — the run that leaves them behind is by definition the one that
	# failed.
	stop_writer >/dev/null
	pause_stop 0 >/dev/null
	hostw_stop >/dev/null
	ncg_teardown >/dev/null
	rm -f "$MD_HOLD_FLAG"
	rm -f "$TR_SB_KEEP"
	unpin_all
	unthrottle >/dev/null
	if [ -n "${2:-}" ]; then
		unpartition_from "$2" >/dev/null
		unblackhole_from "$2" >/dev/null
		unsyn_drop_from "$2" >/dev/null
	fi

	# Nothing may stay suspended from here on (see resume_suspended).
	resume_suspended

	# nvmet controllers must die before nvmet teardown.
	disconnect_prefix "$NQN_IT_PREFIX:"
	drop_subsys_glob "$NQN_IT_PREFIX:*"

	dm_remove_kind c6 "${1:-}"
	dm_remove_kind c7 "${1:-}"
	echo phase1
}

cleanup_phase2() { # <cn16> <dn16>
	local cn16=${1:-} dn16=${2:-} kind name

	# The transfers the clones of phase 1 were sourced from, then the
	# transfer devices their namespaces held open.
	disconnect_prefix "$NQN_PREFIX:4:"
	drop_subsys_glob "$NQN_PREFIX:4:*"
	dm_remove_kind c8 "$cn16"

	# cn dm pass 2, top-down, then the arrays, then the leg wrappers.
	for kind in c5 c4 c3 c2 c1 c0; do
		dm_remove_kind "$kind" "$cn16"
	done
	# What the system could have made of redund's foreign signatures holds
	# the arrays it was made over, so it goes first.
	fgn_sweep >/dev/null
	md_stop_all
	# redund's md-refusal stage builds its array over loop devices:
	# mdr_teardown finds it by what holds them, so an inactive one that
	# neither udev nor mdadm's export names goes too, and stops it before it
	# detaches them: a `losetup -d` of a held loop device, the loop pass's
	# below included, only defers the detach until the holder lets go.
	mdr_teardown >/dev/null
	dm_remove_kind ca "$cn16"
	dm_remove_kind c9 "$cn16"
	disconnect_prefix "$NQN_PREFIX:2:"

	resume_suspended

	# The dn suite's sequence (dnagent_integtest.md, Teardown and cleanup), now
	# that nothing connects to the sides.
	drop_subsys_glob "$NQN_PREFIX:2:*"
	dm_remove_kind d1 "$dn16"
	dm_remove_kind d3 "$dn16"
	disconnect_prefix "$NQN_PREFIX:3:"
	drop_subsys_glob "$NQN_PREFIX:3:*"
	dm_remove_kind d5 "$dn16"
	dm_remove_kind d2 "$dn16"
	dm_remove_kind d0 "$dn16"
	dm_remove_kind d4 "$dn16"
	for name in $(agent_dm_names); do
		dm_force_remove "$name"
	done

	if [ -d "$NVMET" ]; then
		local host grp
		for host in "$NVMET"/hosts/"$NQN_PREFIX":* "$NVMET"/hosts/"$NQN_IT_PREFIX":*; do
			[ -d "$host" ] && rmdir "$host" 2>/dev/null
		done
		for grp in 3 2; do
			rmdir "$NVMET/ports/1/ana_groups/$grp" 2>/dev/null
		done
		rmdir "$NVMET/ports/1" 2>/dev/null
	fi

	resume_suspended

	# Unformat each dn loop device: zeroing the 4 KiB header is enough,
	# because the volume-table slots are inert without it ([D13],
	# dnagent.md DN5: magic absent ⇒ the disk is blank). No oflag=, per
	# the dd rule (dnagent_integtest.md, Assumptions and preflight checks).
	local dev
	for dev in $(loop_devs); do
		dd if=/dev/zero of="$dev" bs=4096 count=1 conv=fsync >/dev/null 2>&1
		wipefs -a "$dev" >/dev/null 2>&1
		losetup -d "$dev" >/dev/null 2>&1
	done
	rm -rf "$WORK" /var/tmp/dnv-panic-plant-cnagent.*
	remove_udev_rules >/dev/null
	unmask_md_timers >/dev/null
	echo cleaned
	return 0
}

# lab_wipe — the ONE-TIME lab wipe of cnagent_integtest.md,
# Teardown and cleanup. It is
# NOT part of a run: only the driver's --wipe reaches it.
#
# Why it exists at all: every teardown verb above removes dm devices BY KIND,
# and the kind literals they pass are the role-lettered ones (c0…ca, d0…d5).
# Residue on a shared lab VM whose name carries no such kind — a bare-digit
# kind field, or an LVM `dnv--clone--vg-*` node — is walked straight past by
# those verbs and stays there forever, pinning loop devices and nvmet objects
# the next run needs. This one reads no kind at all — everything named `dnv*`
# goes, whatever its spelling.
#
# That is also why it is not wired into cleanup: on a shared VM it would
# destroy a CONCURRENT run's objects, and `nvme disconnect-all` takes every
# fabrics controller on the node, dnv's or not. Run it once, alone.
#
# The order is that of cnagent_integtest.md, Teardown and cleanup, generalized
# away from the kind list: arrays first (an
# array holds its member wrappers open and is the one holder `dmsetup remove
# --force` cannot argue with), then the controllers, then the nvmet objects
# that pin dm devices from above, then the dm devices themselves — enumerated
# out of `dmsetup ls` once per round instead of from a kind order, because
# "reverse dependency order" is exactly "whatever is still there after the
# round that freed it".
lab_wipe() {
	local d dev nm mdname hit i cnt prev names name

	kill_role cn >/dev/null
	kill_role dn >/dev/null

	# Every device pin, whoever left it, for cleanup_phase1's reason (see
	# unpin_all): nothing below can remove a device a pin holds open.
	unpin_all

	# Nothing may stay suspended from here on (see resume_suspended): reading
	# a suspended device goes to D state, where `timeout` cannot reach it.
	resume_suspended

	# THREE PASSES, because one is provably not enough. Stopping the arrays
	# frees their member wrappers, but the members still carry md
	# superblocks, and a dm device that reappears — or that udev re-examines
	# while this is running — is re-assembled into a fresh array that pins
	# the wrapper again (a DN meets the same mechanism: the md superblock a
	# CN writes to a leg travels down the side export into the dm devices
	# that back it on the DN, where udev can auto-assemble an array from that
	# superblock). On a cn guest one pass can leave leg wrappers held open by
	# re-assembled arrays; a second, identical pass removes them. So the
	# sequence runs until the node is clean, not once.
	local pass
	for pass in 1 2 3; do
		if [ "$pass" -gt 1 ] && [ -z "$(dmsetup ls 2>/dev/null |
			awk '$1 ~ /^dnv/ {print $1}')" ]; then
			break
		fi

		# Every md array on this node that is ours, by two independent routes
		# because each is blind to a case the other sees. THE MEMBER ROUTE reads
		# the member's dm name straight out of sysfs (cnagent_integtest.md,
		# Teardown and cleanup), needs no
		# superblock read, and is the only one that works for the `inactive`
		# one-member assemblies udev leaves on a DN — udev has no MD_NAME for
		# those. THE NAME ROUTE is the only one left once the members themselves
		# are already gone. Neither can name an array that is not a dnv one, so
		# this never stops the guest's own.
		for d in /sys/block/md*; do
			[ -d "$d/md" ] || continue
			hit=0
			for dev in "$d"/md/dev-*; do
				[ -e "$dev/block/dm/name" ] || continue
				nm=$(cat "$dev/block/dm/name" 2>/dev/null)
				case "$nm" in dnv*) hit=1 ;; esac
			done
			if [ "$hit" -eq 0 ]; then
				mdname=$(timeout 10 udevadm info --query=property \
					--name="/dev/${d##*/}" 2>/dev/null |
					sed -n 's/^MD_NAME=//p')
				[ -n "$mdname" ] || mdname=$(timeout 10 mdadm --detail \
					--no-devices --export "/dev/${d##*/}" 2>/dev/null |
					sed -n 's/^MD_NAME=//p')
				case "$mdname" in dnv-????????????????-??-?? | *:dnv-????????????????-??-??) hit=1 ;; esac
			fi
			if [ "$hit" -eq 1 ]; then
				timeout 15 mdadm --stop "/dev/${d##*/}" >/dev/null 2>&1
			fi
		done

		# Every fabrics controller this node holds, whoever opened it: a live
		# controller keeps the subsystem below it alive, and that subsystem's
		# namespace keeps its backing dm device open.
		timeout 60 nvme disconnect-all >/dev/null 2>&1

		# nvmet, port links first — a subsystem still linked to a port cannot be
		# removed, and a namespace must be disabled before its backing dm device
		# can go. The glob is the plan's `nqn.2024-01.io.dnv*`, so it takes the
		# suite's own host-facing prefix (that same string plus "-it") too.
		drop_subsys_glob "$NQN_PREFIX*"

		# The dm devices, bottom-up by attrition rather than by a kind order: a
		# device that is still open fails and is listed again next round, by
		# which time whatever held it has gone. A round that frees nothing means
		# a holder outside this set, and --force (an error table swapped in) is
		# the only answer to that; the round cap keeps a wedge from spinning here
		# forever.
		prev=-1
		for ((i = 0; i < 12; i++)); do
			names=$(dmsetup ls 2>/dev/null | awk '$1 ~ /^dnv/ {print $1}')
			[ -n "$names" ] || break
			cnt=$(printf '%s\n' "$names" | wc -l)
			if [ "$cnt" -eq "$prev" ]; then
				for name in $names; do dm_force_remove "$name"; done
			else
				for name in $names; do
					timeout 10 dmsetup remove "$name" >/dev/null 2>&1
				done
			fi
			prev=$cnt
		done

		resume_suspended
	done

	# The residue is the report AND the exit status, although this verb is
	# best-effort like the other cleanup verbs here: the driver runs both VMs
	# concurrently and their output interleaves, so a wipe that only printed
	# its report could leave one VM full of debris behind the other VM's
	# clean report, and the run would say PASS. A cleanup that cannot fail is
	# a cleanup nobody can trust, which is the same rule the sweep this suite
	# tests lives by: what is left is reported, and reporting it is not
	# success. Everything this deliberately does not touch — $WORK, the loop
	# devices, the udev rules, the nvmet port — belongs to the
	# ordinary cleanup that runs after the wipe, failed or not, and is not
	# counted here.
	#
	# A `dmsetup ls` that did not answer is no evidence of a clean node: the
	# dm residue is then reported as unknown, which fails the wipe just as a
	# residue does. The loops above keep their 2>/dev/null reads, since this
	# final read is the verdict; nvmet_left keeps its own, as it takes a
	# missing $NVMET for a node that exports nothing.
	local dms dm_left nvmet_left md_left
	if dms=$(dmsetup ls); then
		dm_left=$(printf '%s\n' "$dms" | awk '$1 ~ /^dnv/ {print $1}' | tr '\n' ' ')
	else
		echo "lab_wipe: dmsetup ls did not answer; the dm residue is unknown" >&2
		dm_left="(unknown: dmsetup ls did not answer)"
	fi
	nvmet_left=$(ls "$NVMET/subsystems" 2>/dev/null | grep -F dnv | tr '\n' ' ')
	md_left=$(grep -oE '^md[^ :]+' /proc/mdstat 2>/dev/null | tr '\n' ' ')
	echo wiped
	printf 'dm left: %s\n' "$dm_left"
	printf 'nvmet left: %s\n' "$nvmet_left"
	printf 'md on this node (ours or not): %s\n' "$md_left"
	[ -z "$dm_left$nvmet_left" ] || return 1
	return 0
}

# diag_cmd <cmd> [args…] — one diag command, bounded at 20 s. The bound has
# two halves because one is not enough (open_rc's finding, measured on the lab
# kernel): `timeout 20` ends a command that sleeps interruptibly, but not one
# in uninterruptible D state — the SIGTERM does nothing there, and `timeout`
# then waits for its child. `dmsetup status` (a pool's metadata commit) and
# `mdadm --detail --scan` (a member's superblock read) enter exactly that over
# a device left suspended, and diag runs from the failure handler, before
# anything has resumed it. So the command runs detached with its output in a
# file, and one still running after the bound is abandoned with a note — left
# for resume_suspended to release at cleanup, as open_rc leaves its reader —
# and the dump goes on instead of hanging the failure handler short of its
# closing report. None of the group's descriptors is the ssh session's pipe
# (open_rc's other finding), and both files are opened once, by the group
# itself, so an abandoned command that finishes later writes into files
# already unlinked rather than leaving new ones behind.
diag_cmd() {
	local out i
	out=$(mktemp /tmp/dnv-diag.XXXXXX) || return 0
	{
		timeout 20 "$@" >&3 2>/dev/null
		echo $?
	} </dev/null >"$out.rc" 3>"$out" 2>/dev/null &
	for ((i = 0; i < 220; i++)); do
		[ -s "$out.rc" ] && break
		sleep 0.1
	done
	cat "$out" 2>/dev/null
	if [ ! -s "$out.rc" ]; then
		echo "(still running after 20 s, abandoned: a read of a suspended device?)"
	elif [ "$(cat "$out.rc")" = 124 ]; then
		echo "(timed out after 20 s)"
	fi
	rm -f "$out" "$out.rc"
	return 0
}

diag() {
	echo "--- dn-agent.log (last 120 lines) ---"
	tail -n 120 "$DN_LOG" 2>/dev/null
	echo "--- cn-agent.log (last 120 lines) ---"
	tail -n 120 "$CN_LOG" 2>/dev/null
	# Everything from here reads kernel device state, which a suspended or
	# dead device can block: each command goes through diag_cmd. A pipeline
	# or helper runs as one `bash -c` or re-enters this file by name
	# (start_writer's idiom), so the bound covers the whole of it.
	echo "--- dmsetup ls ---"
	diag_cmd dmsetup ls
	echo "--- dmsetup table ---"
	diag_cmd dmsetup table
	echo "--- dmsetup status ---"
	diag_cmd dmsetup status
	echo "--- /proc/mdstat ---"
	diag_cmd cat /proc/mdstat
	echo "--- mdadm --detail --scan ---"
	diag_cmd mdadm --detail --scan
	echo "--- losetup -a ---"
	diag_cmd losetup -a
	echo "--- the md-refusal stage's loop devices ---"
	diag_cmd bash "$0" mdr_diag
	echo "--- nvmet configfs ---"
	diag_cmd ls -R "$NVMET/ports" "$NVMET/subsystems"
	echo "--- nvmet connections (nvmet's debug directory) ---"
	diag_cmd bash "$0" nvmet_conns_diag
	echo "--- nvme list-subsys ---"
	diag_cmd bash "$0" subsys_json
	return 0
}

# degrade_diag — what case A's degrade prints when its host write did not
# block: each md member's state, each nvme controller's state and address,
# and, on the VM that partitions, the partition rule's packet counters. They
# tell the stage's two ways to miss apart, which its log could not before: a
# partition that did not take (no packets counted, the path still live) and
# a member md had failed before the write (the member faulty, the path still
# live).
degrade_diag() {
	local f ipt
	for f in /sys/block/md*/md/dev-*/state /sys/block/md*/md/array_state; do
		[ -e "$f" ] && echo "${f#/sys/block/}: $(cat "$f" 2>/dev/null)"
	done
	for f in /sys/class/nvme/nvme*; do
		[ -e "$f/state" ] &&
			echo "${f##*/}: $(cat "$f/state" 2>/dev/null) $(tr '\n' ' ' <"$f/address" 2>/dev/null)"
	done
	ipt=$(iptables_bin)
	[ -n "$ipt" ] && "$ipt" -L INPUT -v -n -x 2>/dev/null | grep -F DROP
	return 0
}

# --- case P, pause (cnagent_integtest.md, Cases, pause) ----------------------
#
# Every time these print is this VM's clock, $EPOCHREALTIME, which costs no
# fork: the case reads the writer, the sampler, the kernel log and the agent's
# stamps of one VM on that VM's one clock, and never subtracts two VMs' times.

# blackhole_from <ip> — the two-way cut: drops every packet this VM receives
# from <ip> aimed at the nvme-tcp port, and every packet it sends to <ip> from
# that port. The disk node and the controller node on this VM then answer
# <ip>'s connections to them with nothing at all, no reply, no FIN and no RST,
# as a dead machine does; partition_from's one-way cut lets this VM's answers
# out. The connections this VM opens to <ip>'s port keep working, as under
# partition_from. Prints "cut <time>".
blackhole_from() {
	local ipt
	ipt=$(iptables_bin)
	if [ -n "$ipt" ] &&
		"$ipt" -I INPUT -s "$1" -p tcp --dport "$TR_SVC_ID" -j DROP \
			>/dev/null 2>&1 &&
		"$ipt" -I OUTPUT -d "$1" -p tcp --sport "$TR_SVC_ID" -j DROP \
			>/dev/null 2>&1; then
		echo "cut $EPOCHREALTIME"
	else
		echo failed
	fi
}

# unblackhole_from <ip> — removes both rules, each until none is left, for
# unpartition_from's reason. Prints "restored <time>".
unblackhole_from() {
	local i ipt
	ipt=$(iptables_bin)
	if [ -n "$ipt" ]; then
		for ((i = 0; i < 16; i++)); do
			"$ipt" -D INPUT -s "$1" -p tcp --dport "$TR_SVC_ID" -j DROP \
				>/dev/null 2>&1 || break
		done
		for ((i = 0; i < 16; i++)); do
			"$ipt" -D OUTPUT -d "$1" -p tcp --sport "$TR_SVC_ID" -j DROP \
				>/dev/null 2>&1 || break
		done
	fi
	echo "restored $EPOCHREALTIME"
}

# blackhole_rules <ip> — the rules unblackhole_from is supposed to have
# taken, partition_rules' twin: empty output is the assertion, and a listing
# that did not answer prints its line (ipt_chain).
blackhole_rules() {
	local rules
	if rules=$(ipt_chain INPUT); then
		printf '%s\n' "$rules" |
			grep -F -- "-s $1" | grep -F -- "--dport $TR_SVC_ID" || true
	else
		printf '%s\n' "$rules"
	fi
	if rules=$(ipt_chain OUTPUT); then
		printf '%s\n' "$rules" |
			grep -F -- "-d $1" | grep -F -- "--sport $TR_SVC_ID" || true
	else
		printf '%s\n' "$rules"
	fi
}

# syn_drop_from <ip> — drops the SYNs this VM receives from <ip> aimed at the
# nvme-tcp port, and nothing else: a new connection from <ip> goes
# unanswered, as one to a machine that is down does, while the connections
# that stand keep working (redund's dial stage). Prints "dropping", or
# "failed" when the rule is not in.
syn_drop_from() {
	local ipt
	ipt=$(iptables_bin)
	if [ -n "$ipt" ] &&
		"$ipt" -I INPUT -s "$1" -p tcp --dport "$TR_SVC_ID" --syn -j DROP \
			>/dev/null 2>&1; then
		echo dropping
	else
		echo failed
	fi
}

# unsyn_drop_from <ip> — removes the rule until none is left, for
# unpartition_from's reason. Prints "restored".
unsyn_drop_from() {
	local i ipt
	ipt=$(iptables_bin)
	if [ -n "$ipt" ]; then
		for ((i = 0; i < 16; i++)); do
			"$ipt" -D INPUT -s "$1" -p tcp --dport "$TR_SVC_ID" --syn \
				-j DROP >/dev/null 2>&1 || break
		done
	fi
	echo restored
}

# syn_drop_rules <ip> — the rules unsyn_drop_from is supposed to have taken:
# empty output is the assertion, and a listing that did not answer prints
# its line (ipt_chain).
syn_drop_rules() {
	local rules
	rules=$(ipt_chain INPUT) || {
		printf '%s\n' "$rules"
		return 0
	}
	printf '%s\n' "$rules" | grep -F -- "-s $1" |
		grep -F -- "--dport $TR_SVC_ID" | grep -F -- "SYN" || true
}

# kmsg_count_since <mark> <text> — how many kernel log lines after the last
# line holding <mark> hold <text>.
kmsg_count_since() {
	dmesg 2>/dev/null | awk -v m="$1" 'index($0, m) { buf = ""; f = 1; next }
		f { buf = buf $0 "\n" } END { printf "%s", buf }' |
		grep -cF -- "$2" || true
}

# The pause case's files, under /var/tmp for the writer's reason:
# cleanup_phase1 stops both loops (pause_stop) whatever the run did.
PAUSE_FLAG=/var/tmp/dnv-it-pause.run
PAUSE_WPID=/var/tmp/dnv-it-pause-writer.pid
PAUSE_SPID=/var/tmp/dnv-it-pause-sampler.pid
PAUSE_WRITES=/var/tmp/dnv-it-pause.writes
PAUSE_SAMPLES=/var/tmp/dnv-it-pause.samples

# The cut stages' host writers (cnagent_integtest.md, Cases, smoke): one per
# VM, its files under /var/tmp for the writer's reason; cleanup_phase1 stops
# it (hostw_stop) whatever the run did.
HOSTW_FLAG=/var/tmp/dnv-it-hostw.run
HOSTW_PID=/var/tmp/dnv-it-hostw.pid
HOSTW_WRITES=/var/tmp/dnv-it-hostw.writes

# hostw_loop <dev> <seekMiB> — a host's timed writer: one synced 4 KiB write
# after another into the MiB of <dev> at <seekMiB>, 0.2 s apart, each logged
# as "<start> <end> <dd status>" by this VM's clock while the flag file
# stands. It ends at its first write that fails, the write a cut stage reads,
# and at a device node that is gone, logged as "<start> <end> nodev": a
# write that found no node never reached a stack, so it is no failed write.
# dd creates a file it is told to write, which in /dev would keep the node's
# name from the next device, so the write takes conv=nocreat (uutils dd keeps
# it) and a dd that could not open the node for that reason reads as nodev,
# as does a node gone before the write. The node is the one the path names
# at the start. The dd rule holds (conv=fsync, no oflag=).
hostw_loop() {
	local dev i s rc err
	echo "$$" >"$HOSTW_PID"
	dev=$(readlink -f "$1")
	for ((i = 0; i < 20000; i++)); do
		[ -e "$HOSTW_FLAG" ] || break
		s=$EPOCHREALTIME
		if [ ! -b "$dev" ]; then
			echo "$s $s nodev" >>"$HOSTW_WRITES"
			break
		fi
		rc=0
		err=$(dd if=/dev/zero of="$dev" bs=4096 count=1 \
			seek=$(($2 * 256 + i % 256)) conv=nocreat,fsync status=none \
			2>&1 >/dev/null) || rc=$?
		case "$rc:$err" in
		0:*) ;;
		*"No such file or directory"*) rc=nodev ;;
		esac
		echo "$s $EPOCHREALTIME $rc" >>"$HOSTW_WRITES"
		[ "$rc" = 0 ] || break
		sleep 0.2
	done
	rm -f "$HOSTW_FLAG"
	return 0
}

# hostw_start <dev> <seekMiB> — hostw_loop, detached as start_writer
# detaches its loop, over a fresh results file.
hostw_start() {
	local i
	[ -b "$(readlink -f "$1")" ] || {
		echo "hostw_start: $1 is no block device" >&2
		return 1
	}
	rm -f "$HOSTW_PID"
	: >"$HOSTW_WRITES"
	: >"$HOSTW_FLAG"
	setsid nohup bash "$0" hostw_loop "$1" "$2" </dev/null >/dev/null 2>&1 &
	for ((i = 0; i < 50; i++)); do
		[ -s "$HOSTW_PID" ] && break
		sleep 0.1
	done
	if [ ! -s "$HOSTW_PID" ]; then
		rm -f "$HOSTW_FLAG"
		echo "the host writer never reported" >&2
		return 1
	fi
	echo started
}

# hostw_counts — the writer's results so far, "ok=<n> failed=<m> nodev=<k>".
# A results file that cannot be read fails the call, for writer_counts'
# reason.
hostw_counts() {
	local res
	if ! res=$(cat "$HOSTW_WRITES" 2>/dev/null); then
		echo "the host writer's results ($HOSTW_WRITES) cannot be read" >&2
		return 1
	fi
	printf '%s\n' "$res" | awk '
	    NF == 3 && $3 == "0" { ok++ }
	    NF == 3 && $3 ~ /^[0-9]+$/ && $3 != "0" { failed++ }
	    NF == 3 && $3 == "nodev" { nodev++ }
	    END { printf "ok=%d failed=%d nodev=%d\n", ok, failed, nodev }'
}

# hostw_longest — the longest write the writer has logged, end less start in
# seconds to the hundredth, and when it started: "<secs> <start>". A results
# file that cannot be read or that holds no write fails the call, so that a
# writer that wrote nothing never passes for one whose writes were all fast.
hostw_longest() {
	local res
	if ! res=$(cat "$HOSTW_WRITES" 2>/dev/null); then
		echo "the host writer's results ($HOSTW_WRITES) cannot be read" >&2
		return 1
	fi
	printf '%s\n' "$res" | awk '
	    NF == 3 { n++; d = $2 - $1; if (n == 1 || d > m) { m = d; s = $1 } }
	    END { if (n == 0) exit 1; printf "%.2f %s\n", m, s }' || {
		echo "the host writer has logged no write" >&2
		return 1
	}
}

# hostw_wait_more <n> <secs> — waits until the writer has logged <n> more
# writes that succeeded than it had at the call, and prints hostw_counts. A
# write that failed or a device node that went fails the call at once.
hostw_wait_more() {
	local got ok0 ok end=$((SECONDS + $2))
	got=$(hostw_counts) || return 1
	ok0=${got#ok=}
	ok0=${ok0%% *}
	while :; do
		got=$(hostw_counts) || return 1
		case "$got" in
		*" failed=0 nodev=0") ;;
		*)
			echo "the host writer logged a write that did not succeed: $got" >&2
			return 1
			;;
		esac
		ok=${got#ok=}
		ok=${ok%% *}
		if [ "$ok" -ge $((ok0 + $1)) ]; then
			echo "$got"
			return 0
		fi
		if [ "$SECONDS" -ge "$end" ]; then
			echo "the host writer logged $got in $2 s, want $1 more good" \
				"writes than ok=$ok0" >&2
			return 1
		fi
		sleep 0.1
	done
}

# hostw_wait_failed <secs> — waits until the writer has logged the write that
# failed, and prints its line "<start> <end> <dd status>". A device node that
# went before any write failed fails the call, as does a writer that logs
# neither within <secs>.
hostw_wait_failed() {
	local line end=$((SECONDS + $1))
	while :; do
		line=$(awk 'NF == 3 && $3 != "0" { print; exit }' "$HOSTW_WRITES" \
			2>/dev/null)
		case "$line" in
		*" nodev")
			echo "the device node went before a write failed: $line" >&2
			return 1
			;;
		?*)
			echo "$line"
			return 0
			;;
		esac
		if [ "$SECONDS" -ge "$end" ]; then
			echo "no write failed in $1 s: $(hostw_counts)" >&2
			return 1
		fi
		sleep 0.1
	done
}

# hostw_stop — takes the flag away and kills the loop by its recorded pid if
# that pid is still the loop's, never a dd, for stop_writer's reason, and
# prints "stopped". A loop that ended by itself leaves its pid behind, which
# another process may hold by now.
hostw_stop() {
	local pid
	rm -f "$HOSTW_FLAG"
	pid=$(cat "$HOSTW_PID" 2>/dev/null || true)
	if [ -n "$pid" ] &&
		tr '\0' ' ' 2>/dev/null <"/proc/$pid/cmdline" | grep -c hostw_loop >/dev/null; then
		kill -9 "$pid" >/dev/null 2>&1
	fi
	rm -f "$HOSTW_PID"
	echo stopped
}

# leg_ctrls [traddr] — this VM's controllers of a disk node's side export
# (kind 2 NQNs), one sysfs directory a line: the leg paths of the controller
# node on this VM, those into <traddr> alone when it is given.
leg_ctrls() {
	local c n a
	for c in /sys/class/nvme/nvme*; do
		[ -r "$c/subsysnqn" ] || continue
		read -r n <"$c/subsysnqn" 2>/dev/null || continue
		case "$n" in
		"$NQN_PREFIX":2:*) ;;
		*) continue ;;
		esac
		if [ -n "${1:-}" ]; then
			a=$(tr '\n' ',' <"$c/address" 2>/dev/null) || continue
			case ",$a," in
			*",traddr=$1,"*) ;;
			*) continue ;;
			esac
		fi
		echo "$c"
	done
}

# leg_fast_io_fail [value] — writes <value> into the fast IO fail timeout of
# every leg controller of this VM when one is given (the attribute is the
# kernel's, writable per controller), then prints each controller's
# "nvmeN=<value>", which reads "off" for a timeout that never fails IO. A
# write the kernel refuses fails the call.
leg_fast_io_fail() {
	local c v out=""
	for c in $(leg_ctrls); do
		if [ -n "${1:-}" ]; then
			echo "$1" >"$c/fast_io_fail_tmo" || return 1
		fi
		v=unread
		read -r v <"$c/fast_io_fail_tmo" 2>/dev/null || v=unread
		out="$out ${c##*/}=$v"
	done
	echo "${out# }"
}

# clock_offset — how far this VM's clock is from NTP time by chrony's own
# reading, in seconds ("System time"), or "unknown". chrony brings a clock
# that is far off back by slewing it, and a slewed clock runs up to about 8 %
# fast or slow, so a pause timed on it is off by as much.
clock_offset() {
	chronyc tracking 2>/dev/null | awk '/^System time/ {
	    printf "%s%s\n", ($6 == "slow" ? "-" : ""), $4; f = 1 }
	    END { if (!f) print "unknown" }'
}

# pause_mark <text> — one line "<text> <time>" into the kernel log; prints
# the time, which kmsg_since's offsets count from.
pause_mark() {
	local t=$EPOCHREALTIME
	echo "$1 $t" >/dev/kmsg || return 1
	echo "$t"
}

# kmsg_since <mark> — the kernel log from the last line holding <mark>, each
# line as "<seconds since the mark> <text>", by the kernel's own stamps.
kmsg_since() {
	dmesg 2>/dev/null | awk -v m="$1" '
	    !/^\[/ { next }
	    { i = index($0, "]"); t = substr($0, 2, i - 2) + 0 }
	    index($0, m) { m0 = t; buf = ""; f = 1 }
	    f { buf = buf sprintf("%.3f %s\n", t - m0, substr($0, i + 2)) }
	    END { printf "%s", buf }'
}

# pause_writer <dev> — the timed writer: one 4 KiB write after another over
# the first 8 MiB of <dev> while the flag file stands, each synced and logged
# as "<start> <end> <dd status>". The dd rule holds (conv=fsync, no oflag=).
pause_writer() {
	local i s rc
	echo "$$" >"$PAUSE_WPID"
	for ((i = 0; i < 200000; i++)); do
		[ -e "$PAUSE_FLAG" ] || break
		s=$EPOCHREALTIME
		rc=0
		dd if=/dev/zero of="$1" bs=4096 count=1 seek=$((i % 2048)) \
			conv=fsync status=none 2>/dev/null || rc=$?
		echo "$s $EPOCHREALTIME $rc" >>"$PAUSE_WRITES"
	done
	return 0
}

# pause_sampler <traddr> — every 0.1 s, the state of each leg path into
# <traddr> and of each md member of this VM, one line "<time> <name>=<state>…"
# whenever one of them changes. Its first lines name each md member's dm
# device. Every read is a sysfs attribute, which takes no md mutex and waits
# on no IO.
pause_sampler() {
	local f v d files=() names=() line last="" i j
	echo "$$" >"$PAUSE_SPID"
	for f in $(leg_ctrls "$1"); do
		files+=("$f/state")
		names+=("${f##*/}")
	done
	for f in /sys/block/md*/md/dev-*/state; do
		[ -e "$f" ] || continue
		v=${f#/sys/block/}
		d=${f%/state}
		d=${d##*/}
		files+=("$f")
		names+=("${v%%/*}:$d")
		echo "# ${v%%/*}:$d $(cat "/sys/block/${d#dev-}/dm/name" 2>/dev/null)" \
			>>"$PAUSE_SAMPLES"
	done
	for ((i = 0; i < 6000; i++)); do
		[ -e "$PAUSE_FLAG" ] || break
		line=""
		for j in "${!files[@]}"; do
			v=gone
			{ read -r v <"${files[$j]}"; } 2>/dev/null || v=gone
			line="$line ${names[$j]}=$v"
		done
		[ "$line" = "$last" ] || echo "$EPOCHREALTIME$line" >>"$PAUSE_SAMPLES"
		last=$line
		sleep 0.1
	done
	return 0
}

# pause_start <dev> <traddr> — the sampler and the timed writer, each
# detached as start_writer detaches its loop, over fresh files.
pause_start() {
	local i
	rm -f "$PAUSE_WPID" "$PAUSE_SPID" "$PAUSE_WRITES" "$PAUSE_SAMPLES"
	: >"$PAUSE_WRITES"
	: >"$PAUSE_SAMPLES"
	: >"$PAUSE_FLAG"
	setsid nohup bash "$0" pause_sampler "$2" </dev/null >/dev/null 2>&1 &
	setsid nohup bash "$0" pause_writer "$1" </dev/null >/dev/null 2>&1 &
	for ((i = 0; i < 50; i++)); do
		[ -s "$PAUSE_WPID" ] && [ -s "$PAUSE_SPID" ] && break
		sleep 0.1
	done
	if [ ! -s "$PAUSE_WPID" ] || [ ! -s "$PAUSE_SPID" ]; then
		rm -f "$PAUSE_FLAG"
		echo "the pause writer or sampler never reported" >&2
		return 1
	fi
	echo started
}

# pause_wait_writes <n> <secs> — waits until the writer has logged <n>
# writes that succeeded, and prints how many it has logged.
pause_wait_writes() {
	local n i
	for ((i = 0; i < $2 * 10; i++)); do
		n=$(awk '$3 == 0' "$PAUSE_WRITES" 2>/dev/null | wc -l)
		if [ "$n" -ge "$1" ]; then
			echo "$n"
			return 0
		fi
		sleep 0.1
	done
	echo "the pause writer logged ${n:-no} good writes in $2 s, want $1" >&2
	return 1
}

# pause_wait_failed <secs> — waits until the writer has logged a write that
# failed, and prints that line.
pause_wait_failed() {
	local line i
	for ((i = 0; i < $1 * 10; i++)); do
		line=$(awk '$3 != 0 { print; exit }' "$PAUSE_WRITES" 2>/dev/null)
		if [ -n "$line" ]; then
			echo "$line"
			return 0
		fi
		sleep 0.1
	done
	echo "no write failed in $1 s" >&2
	return 1
}

# pause_wait_not_live <traddr> <secs> — polls the leg paths into <traddr>
# every 0.05 s until none reads live, and prints "<time> nvmeN=<state>…".
pause_wait_not_live() {
	local c v ctrls=() line="" live i
	mapfile -t ctrls < <(leg_ctrls "$1")
	if [ "${#ctrls[@]}" -eq 0 ]; then
		echo "no leg path into $1 on this VM" >&2
		return 1
	fi
	for ((i = 0; i < $2 * 20; i++)); do
		line=""
		live=0
		for c in "${ctrls[@]}"; do
			v=gone
			{ read -r v <"$c/state"; } 2>/dev/null || v=gone
			[ "$v" != live ] || live=1
			line="$line ${c##*/}=$v"
		done
		if [ "$live" -eq 0 ]; then
			echo "$EPOCHREALTIME$line"
			return 0
		fi
		sleep 0.05
	done
	echo "the leg paths into $1 still read$line after $2 s" >&2
	return 1
}

# pause_stop <secs> — takes the flag away and waits up to <secs> for both
# loops to end, then kills what is left of them (never a dd, for
# stop_writer's reason) and prints "stopped" or "killed <which>".
pause_stop() {
	local i p alive=""
	rm -f "$PAUSE_FLAG"
	for ((i = 0; i <= ${1:-0} * 10; i++)); do
		alive=""
		for p in "$PAUSE_WPID" "$PAUSE_SPID"; do
			[ -s "$p" ] && kill -0 "$(cat "$p")" 2>/dev/null &&
				alive="$alive ${p##*/}"
		done
		[ -n "$alive" ] || break
		[ "$i" -ge $((${1:-0} * 10)) ] || sleep 0.1
	done
	for p in "$PAUSE_WPID" "$PAUSE_SPID"; do
		[ -s "$p" ] && kill -9 "$(cat "$p")" >/dev/null 2>&1
		rm -f "$p"
	done
	if [ -n "$alive" ]; then echo "killed$alive"; else echo stopped; fi
}

# The group cut's writer and sampler (cnagent_integtest.md, Cases, groupcut)
# use the pause case's files, so pause_stop stops them and the cleanup and a
# failing run's exit with them.

# gcut_block <file> <token> <block> — writes the 4 KiB a group cut's writer
# puts into one block: 128 lines of 32 bytes, each naming the cut's token and
# the block, so that a read can tell each block's write from every other's.
gcut_block() {
	local r line
	printf -v line '%-31s' "dnv-gcut $2 $3"
	for ((r = 0; r < 128; r++)); do printf '%s\n' "$line"; done >"$1"
}

# gcut_writer <dev> <blocks> <units> <token> — the timed writer of a group
# cut: while the flag file stands, one 4 KiB write 4 KiB into each of the
# first <blocks> blocks of <dev> in turn, <units> 4 KiB units a block, half
# a second apart, each synced and logged "<start> <end> <dd status>
# <block>". Each lands in a block no write reached before, so each maps a
# block of the thin pool and its sync commits the pool's metadata; each
# carries its block's own content (gcut_block), which gcut_readback reads
# back. The dd rule holds (conv=fsync, no oflag=).
gcut_writer() {
	local i s rc f=/var/tmp/dnv-it-gcut.blk
	echo "$$" >"$PAUSE_WPID"
	for ((i = 0; i < $2; i++)); do
		[ -e "$PAUSE_FLAG" ] || break
		gcut_block "$f" "$4" "$i"
		s=$EPOCHREALTIME
		rc=0
		dd if="$f" of="$1" bs=4096 count=1 seek=$((i * $3 + 1)) \
			conv=fsync status=none 2>/dev/null || rc=$?
		echo "$s $EPOCHREALTIME $rc $i" >>"$PAUSE_WRITES"
		sleep 0.5
	done
	rm -f "$f"
	return 0
}

# gcut_readback <dev> <units> <token> <secs> — reads back, with direct IO
# through GNU dd, every block the writer's log says a write of succeeded,
# and compares each with the content its write carried (gcut_block). The
# reader runs detached, as a read over a path that does not serve would
# wait past any timeout (gcut_probe), and prints "readback=<same>/<acked>
# lost=<blocks or ->", or "readback=hung" when it has not ended after
# <secs>.
gcut_readback() {
	local out=/var/tmp/dnv-it-gcut.readback i
	rm -f "$out" "$out.done"
	setsid nohup bash "$0" gcut_readback_run "$1" "$2" "$3" "$out" \
		</dev/null >/dev/null 2>&1 &
	for ((i = 0; i < $4 * 10; i++)); do
		if [ -e "$out.done" ]; then
			cat "$out"
			rm -f "$out" "$out.done"
			return 0
		fi
		sleep 0.1
	done
	echo "readback=hung"
}

# gcut_readback_run <dev> <units> <token> <out> — gcut_readback's reader.
gcut_readback_run() {
	local k acked=0 same=0 lost="" want=/var/tmp/dnv-it-gcut.want
	local got=/var/tmp/dnv-it-gcut.got
	for k in $(awk '$3 == 0 { print $4 }' "$PAUSE_WRITES"); do
		acked=$((acked + 1))
		gcut_block "$want" "$3" "$k"
		if gnudd if="$1" of="$got" bs=4096 count=1 skip=$((k * $2 + 1)) \
			iflag=direct status=none 2>/dev/null && cmp -s "$want" "$got"; then
			same=$((same + 1))
		else
			lost="$lost${lost:+,}$k"
		fi
	done
	rm -f "$want" "$got"
	echo "readback=$same/$acked lost=${lost:--}" >"$4"
	: >"$4.done"
}

# gcut_sampler <traddr> — pause_sampler with each md array's own state
# beside its members': every 0.1 s, one line "<time> <name>=<state>…"
# whenever one of them changes, the leg paths into <traddr>, each md
# member and each array's "mdN:array". Every read is a sysfs attribute,
# which takes no md mutex and waits on no IO.
gcut_sampler() {
	local f v d files=() names=() line last="" i j
	echo "$$" >"$PAUSE_SPID"
	for f in $(leg_ctrls "$1"); do
		files+=("$f/state")
		names+=("${f##*/}")
	done
	for f in /sys/block/md*/md/array_state; do
		[ -e "$f" ] || continue
		v=${f#/sys/block/}
		files+=("$f")
		names+=("${v%%/*}:array")
	done
	for f in /sys/block/md*/md/dev-*/state; do
		[ -e "$f" ] || continue
		v=${f#/sys/block/}
		d=${f%/state}
		d=${d##*/}
		files+=("$f")
		names+=("${v%%/*}:$d")
		echo "# ${v%%/*}:$d $(cat "/sys/block/${d#dev-}/dm/name" 2>/dev/null)" \
			>>"$PAUSE_SAMPLES"
	done
	for ((i = 0; i < 6000; i++)); do
		[ -e "$PAUSE_FLAG" ] || break
		line=""
		for j in "${!files[@]}"; do
			v=gone
			{ read -r v <"${files[$j]}"; } 2>/dev/null || v=gone
			line="$line ${names[$j]}=$v"
		done
		[ "$line" = "$last" ] || echo "$EPOCHREALTIME$line" >>"$PAUSE_SAMPLES"
		last=$line
		sleep 0.1
	done
	return 0
}

# gcut_start <dev> <traddr> <blocks> <units> <token> — pause_start for the
# group cut: its sampler and its writer, detached, over fresh files.
gcut_start() {
	local i
	rm -f "$PAUSE_WPID" "$PAUSE_SPID" "$PAUSE_WRITES" "$PAUSE_SAMPLES"
	: >"$PAUSE_WRITES"
	: >"$PAUSE_SAMPLES"
	: >"$PAUSE_FLAG"
	setsid nohup bash "$0" gcut_sampler "$2" </dev/null >/dev/null 2>&1 &
	setsid nohup bash "$0" gcut_writer "$1" "$3" "$4" "$5" </dev/null >/dev/null 2>&1 &
	for ((i = 0; i < 50; i++)); do
		[ -s "$PAUSE_WPID" ] && [ -s "$PAUSE_SPID" ] && break
		sleep 0.1
	done
	if [ ! -s "$PAUSE_WPID" ] || [ ! -s "$PAUSE_SPID" ]; then
		rm -f "$PAUSE_FLAG"
		echo "the group cut's writer or sampler never reported" >&2
		return 1
	fi
	echo started
}

# gcut_probe <dev> <block> <units> <secs> — one 4 KiB synced write 4 KiB into
# block <block> of <dev>, <units> 4 KiB units a block, detached, and its dd
# status as "rc=<n>", or "hung" when it has not ended after <secs>: a write
# the multipath head holds for a path that does not serve waits past any
# timeout, and nothing can end it while it sleeps uninterruptibly, so the
# helper does not wait on it (a disconnect of the host's controllers fails
# it).
gcut_probe() {
	local f=/var/tmp/dnv-it-gcut-probe.rc i
	rm -f "$f"
	setsid nohup bash -c "dd if=/dev/urandom of='$1' bs=4096 count=1 \
seek=$(($2 * $3 + 1)) conv=fsync status=none 2>/dev/null; echo \$? >$f" \
		</dev/null >/dev/null 2>&1 &
	for ((i = 0; i < $4 * 10; i++)); do
		if [ -s "$f" ]; then
			echo "rc=$(cat "$f")"
			rm -f "$f"
			return 0
		fi
		sleep 0.1
	done
	echo hung
}

# gcut_wait_back <time> <secs> — waits until the writer has logged a write
# that started after <time>, by this VM's clock, and succeeded, and prints
# that line; fails after <secs>, printing the writer's last line.
gcut_wait_back() {
	local line i
	for ((i = 0; i < $2 * 10; i++)); do
		line=$(awk -v t="$1" '$1 > t && $3 == 0 { print; exit }' \
			"$PAUSE_WRITES" 2>/dev/null)
		if [ -n "$line" ]; then
			echo "$line"
			return 0
		fi
		sleep 0.1
	done
	echo "no write that started after $1 succeeded in $2 s; the last:" \
		"$(tail -n 1 "$PAUSE_WRITES" 2>/dev/null)" >&2
	return 1
}
HELPER_EOF
	udev_rules_source || return 1
	printf '\n"$@"\n'
}

ship_helper() {
	local tmp
	tmp=$(mktemp)
	vm_helper_source >"$tmp" || die "generating the VM helper failed"
	bash -n "$tmp" || die "the generated VM helper is not valid bash"
	local idx
	for idx in 1 2; do
		log "[vm$idx] scp helper -> $HELPER"
		scp -q "${SSH_OPTS[@]}" "$tmp" "${VM[$idx]}:$HELPER"
	done
	rm -f "$tmp"
}

# wipe_all runs the one-time lab wipe (cnagent_integtest.md,
# Teardown and cleanup) on both VMs, concurrently
# for cleanup_all's reason: a subsystem on one VM backs a connection on the
# other, so the shorter the window the better. `--wipe` is its only caller:
# after the wipe it runs the ordinary start-of-run cleanup, which takes what
# the wipe deliberately leaves — $WORK, the loop devices, the udev rules and
# the nvmet port; a wipe that leaves a dnv dm device or nvmet subsystem
# behind, or whose dm listing did not answer, runs that cleanup too and then
# dies. The wipe releases the suite's device pins first (unpin_all), as
# cleanup_phase1 does, so a device that survives it is held by something
# outside the suite.
#
# EACH VM'S STATUS IS READ, because the two VMs' output interleaves and a
# missing report does not stand out.
# A verb whose failure cannot be seen is worse than no verb, which is
# the same rule the sweep this suite tests is built on.
wipe_all() {
	local idx pid rc pids=() bad=()
	for idx in 1 2; do
		helper "$idx" lab_wipe &
		pids+=($!)
	done
	for idx in 1 2; do
		rc=0
		wait "${pids[$((idx - 1))]}" || rc=$?
		[ "$rc" -eq 0 ] || bad+=("vm$idx (${IP[$idx]}) rc=$rc")
	done
	[ ${#bad[@]} -eq 0 ] && return 0
	log ""
	log "=== post-wipe cleanup (the wipe failed)"
	cleanup_all
	WIPE_CLEANED=1
	die "the lab wipe did not leave ${bad[*]} clean — the residue, or the" \
		"listing that did not answer, is printed above; the ordinary cleanup" \
		"ran after it; run --wipe again, and if the same names survive that" \
		"something outside dnv is holding them"
}

# helper_wait waits for the helper job <pid> to end, whatever its status.
# cleanup_all starts each helper as a brace group in the background, which
# bash, with no job control, starts with SIGINT ignored whatever this
# shell's trap, and the group's own trap '' INT keeps it so (a function
# call started alone in the background, as `helper_ok … &`, takes SIGINT
# at its default action instead, whatever this shell's trap); so a Ctrl-C
# ends none of them. The Ctrl-C ends a wait at once instead, so the wait
# is made again while the job runs: the handler goes on, to a next phase or
# to its exit, only once no helper still cleans a VM. A second wait for a
# job already waited for returns its saved status at once.
helper_wait() { # <pid>
	local rc
	while :; do
		rc=0
		wait "$1" 2>/dev/null || rc=$?
		[ "$rc" -gt 128 ] && kill -0 "$1" 2>/dev/null || return 0
	done
}

# HELPER_PIDS holds the helper jobs of the cleanup_all phase in hand. A
# Ctrl-C in main ends cleanup_all's waits through main's INT trap but ends
# no helper, so on_exit waits for them before anything else.
HELPER_PIDS=()

# cleanup_all runs cnagent_integtest.md, Teardown and cleanup, as two cross-VM
# phases: within a phase the two VMs run
# concurrently, but no VM starts phase 2 until both finished phase 1, because
# a clone on one VM flushes through a transfer export on the other.
cleanup_all() {
	local idx pid
	HELPER_PIDS=()
	for idx in 1 2; do
		# The other VM's ip is what a partition rule names (case T's S4 on
		# vm2, case A's degrade on vm1), and only this VM can remove it, so
		# each VM is told which address to clear.
		{
			trap '' INT
			helper_ok "$idx" \
				"cleanup_phase1 $(hex16 "${CNID[$idx]}") ${IP[$((3 - idx))]}"
		} &
		HELPER_PIDS+=($!)
	done
	for pid in "${HELPER_PIDS[@]}"; do helper_wait "$pid"; done
	HELPER_PIDS=()
	for idx in 1 2; do
		{
			trap '' INT
			helper_ok "$idx" \
				"cleanup_phase2 $(hex16 "${CNID[$idx]}") $(hex16 "${DNID[$idx]}")"
		} &
		HELPER_PIDS+=($!)
	done
	for pid in "${HELPER_PIDS[@]}"; do helper_wait "$pid"; done
	HELPER_PIDS=()
}

diagnostics() {
	local idx spec sp cntlr rest
	panic_dump
	for idx in 1 2; do
		log ""
		log "########## vm$idx ##########"
		helper_ok "$idx" diag >&2
	done
	if [ "${#DIAG_CNTLRS[@]}" -gt 0 ]; then
		log ""
		log "########## cntlr infos ##########"
		for spec in "${DIAG_CNTLRS[@]}"; do
			idx=${spec%%:*}
			rest=${spec#*:}
			sp=${rest%%:*}
			cntlr=${rest##*:}
			cnctl "$idx" get-cntlr-info --sp "$sp" --cntlr "$cntlr" >&2 || true
		done
	fi
}

# diag_cntlr registers one cntlr for the failure dump (cnagent_integtest.md,
# Teardown and cleanup). Cases reset the list.
diag_cntlr() { # cnidx sp cntlr
	DIAG_CNTLRS+=("$1:$2:$3")
}

# ---------------------------------------------------------------------------
# The crash scan (cnagent_integtest.md, Conventions)
# ---------------------------------------------------------------------------

# PANIC_PAT matches the first line of the report Go's runtime writes to a
# program's stderr, which is its log here, when the program dies of a panic or
# a fatal error. A JSON record starts with a brace, so a record that holds
# either word inside a field never matches.
PANIC_PAT='^(panic: |fatal error: )'

# panic_lines prints, as <log>:<line>:<text>, every line of each *.log under
# <dir> on one VM that PANIC_PAT matches, and fails when grep could not read
# them all: a log that was not read is not a log without a crash. The lines it
# found are printed either way.
panic_lines() { # <vm index> <dir>
	sshv "$1" "grep -rnHaE --include='*.log' '$PANIC_PAT' $2 || [ \$? -eq 1 ]"
}

# panic_label prints one VM's hits, each on its own line behind the VM's
# name, or nothing for none.
panic_label() { # <vm name> <hits>
	[ -z "$2" ] || printf '\n    %s: %s' "$1" "${2//$'\n'/$'\n'    $1: }"
}

# panic_scan fails the case when a log of the work directory on either VM
# holds a crash line, naming the VM, the log and the line. The case loop
# calls it as each case ends.
panic_scan() {
	local idx hits all=""
	stage crash "the crash scan of every agent log"
	for idx in 1 2; do
		hits=$(panic_lines "$idx" "$WORK") ||
			die "the crash scan could not read the logs under $WORK on vm$idx${hits:+; the lines it read:}$(panic_label "vm$idx" "$hits")"
		all+=$(panic_label "vm$idx" "$hits")
	done
	[ -z "$all" ] || die "a program crashed; its log holds:$all"
}

# panic_dump prints, on the failure path, every crash line the logs of the
# work directory on both VMs hold, so that a crash that failed a case through
# another check is named. It never fails.
panic_dump() {
	local idx hits all=""
	for idx in 1 2; do
		hits=$(panic_lines "$idx" "$WORK" 2>/dev/null) ||
			hits+=$'\n'"(the logs under $WORK could not all be read)"
		all+=$(panic_label "vm$idx" "$hits")
	done
	log "--- crash lines in the logs under $WORK"
	log "${all:-    (none)}"
	return 0
}

# panic_plant proves panic_lines at preflight, on a sample log in a scratch
# directory of vm1: a record that holds both prefixes inside a field must not
# match, the two crash lines planted after it must, and nothing else may.
panic_plant() {
	local d hits want
	d=$(sshv 1 "mktemp -d /var/tmp/dnv-panic-plant-cnagent.XXXXXX") ||
		die "making the crash scan's scratch directory on vm1 failed"
	case "$d" in
	/var/tmp/dnv-panic-plant-cnagent.?*) ;;
	*) die "mktemp on vm1 printed '$d', not a scratch directory" ;;
	esac
	printf '%s\n' \
		'{"level":"ERROR","msg":"os command failed","stderr":"panic: in a field\nfatal error: in a field"}' \
		'panic: planted by the preflight' 'goroutine 1 [running]:' \
		'fatal error: planted by the preflight' |
		sshv 1 "mkdir $d/sub && cat > $d/sub/plant.log" || {
			sshv 1 "rm -rf $d" || true
			die "writing the crash scan's sample log on vm1 failed"
		}
	hits=$(panic_lines 1 "$d") || hits="(the read failed)"
	sshv 1 "rm -rf $d" || true
	want="$d/sub/plant.log:2:panic: planted by the preflight"
	want+=$'\n'"$d/sub/plant.log:4:fatal error: planted by the preflight"
	assert_eq "$hits" "$want" "the crash scan on its planted sample log"
}

# ---------------------------------------------------------------------------
# Preflight (cnagent_integtest.md, Assumptions and preflight checks)
# ---------------------------------------------------------------------------

need_local() {
	command -v "$1" >/dev/null 2>&1 || die "missing: $1 on the driver"
}

# resolve_jq picks the driver's JSON parser. A system jq is used as-is; on a
# box without one, the drop-in gojq is built into the gitignored
# integtest/bin with the Go toolchain the driver already needs, rather than
# installing a package.
resolve_jq() {
	if command -v jq >/dev/null 2>&1; then
		JQ=jq
		return
	fi
	JQ="$REPO_ROOT/integtest/bin/gojq"
	[ -x "$JQ" ] || GOBIN="$REPO_ROOT/integtest/bin" GOFLAGS=-mod=mod \
		go install github.com/itchyny/gojq/cmd/gojq@v0.12.17 >&2 ||
		die "missing: jq on the driver, and building gojq failed"
	log "driver json parser: $JQ (no system jq)"
}

preflight_driver() {
	STAGE="preflight (driver)"
	log "=== preflight: driver"
	local tool
	for tool in go ssh scp sha256sum; do need_local "$tool"; done
	resolve_jq
	mkdir -p "$WORK"
	(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 make build >&2) ||
		die "make build failed"
	[ -x "$AGENT_BIN" ] || die "missing: $AGENT_BIN after make build"
	(cd "$REPO_ROOT" && go build -o "$CTL_DN" ./integtest/dnagentctl >&2) ||
		die "building dnagentctl failed"
	(cd "$REPO_ROOT" && go build -o "$CTL_CN" ./integtest/cnagentctl >&2) ||
		die "building cnagentctl failed"
}

# preflight_vms runs after the start-of-run cleanup: the port check can only
# be meaningful once a crashed prior run's agents are gone
# (cnagent_integtest.md, Assumptions and preflight checks).
preflight_vms() {
	STAGE="preflight (vms)"
	log "=== preflight: vms"
	local idx
	for idx in 1 2; do
		ssh "${SSH_OPTS[@]}" "${VM[$idx]}" "sudo -n true" ||
			die "missing: passwordless sudo on vm$idx (${VM[$idx]})"
		local missing
		# The CN uses no LVM ([D14]): lvm2's commands, bcache-tools'
		# make-bcache and mkfs.ext4, with blkid, blockdev and truncate, are
		# here for
		# redund's foreign stage alone, which makes a host's signatures with
		# them. thin_dump stays — it is the thin-metadata oracle of
		# cnagent_integtest.md, Cases, thinbm, not an LVM command.
		# udevadm: install_udev_rules' and cleanup_phase2's `udevadm control
		# --reload`, and md_stop_all's MD_NAME read — the first of its two
		# name sources, and the only one that answers for an array whose
		# members mdadm can no longer read. mdadm is the other source and is
		# also what does the stopping, so a VM without it makes that verb a
		# silent no-op. Note this list is reached
		# AFTER the start-of-run cleanup_all and not at all under
		# --cleanup-only, so those sweeps run unchecked.
		missing=$(sshv "$idx" "for b in dmsetup nvme losetup blkdiscard lsblk dd gnudd fallocate sha256sum cmp od pkill jq timeout mdadm udevadm stat thin_dump blkid blockdev truncate pvcreate vgcreate lvcreate vgremove pvremove make-bcache mkfs.ext4; do command -v \$b >/dev/null || echo \$b; done")
		[ -z "$missing" ] || die "missing: $missing on vm$idx"
		# smoke's queue counts prove the cap only on a VM with more CPUs than
		# QID_MAX: with no more, a host asks for no more queues than the
		# cap anyway (dnagent.md SH32).
		local cpus
		cpus=$(sshv "$idx" nproc) || die "nproc on vm$idx did not answer"
		[ "$cpus" -gt "$QID_MAX" ] ||
			die "vm$idx has $cpus CPUs; smoke's queue check needs more than" \
				"QID_MAX=$QID_MAX"
		# The agents hardcode the configfs path and neither mount nor
		# modprobe; the harness does both here and nothing else.
		sshv "$idx" "for m in nvmet nvmet-tcp nvme-tcp nvme-fabrics loop dm-clone dm-thin-pool dm-flakey raid1; do modprobe \$m 2>/dev/null || true; done; grep -q ' /sys/kernel/config ' /proc/mounts || mount -t configfs none /sys/kernel/config; true"
		# Then verified, module by module: the loop above ignores every modprobe
		# error and the checks below see only nvmet and md, so a dm-clone or a
		# dm-flakey that never loaded would surface stages later as a missing
		# dm target. Loaded means a /sys/module entry; built in means a line in
		# modules.builtin, since a built-in module can lack a /sys/module entry
		# (one without parameters has none).
		missing=$(sshv "$idx" "for m in nvmet nvmet_tcp nvme_tcp nvme_fabrics loop dm_clone dm_thin_pool dm_flakey raid1; do [ -d /sys/module/\$m ] || tr - _ 2>/dev/null </lib/modules/\$(uname -r)/modules.builtin | grep -qF /\$m.ko || echo \$m; done")
		[ -z "$missing" ] || die "missing: kernel module(s) $missing on vm$idx"
		local got
		got=$(sshv "$idx" "ls -d $NVMET 2>/dev/null || echo MISSING")
		assert_eq "$got" "$NVMET" "nvmet configfs on vm$idx"
		# The kernel option the cn agent's cut of a stray connection needs
		# (cnagent.md CN33), read once nvmet is loaded: without it the agent
		# refuses to start (cnagent.md CN-CM2), as no start line here takes
		# --ignore-host-disconnection, and the lab's controller node VMs
		# hold nvmet modules built with it (cnagent_integtest.md,
		# Assumptions and preflight checks).
		got=$(helper "$idx" nvmet_cut_facts) ||
			die "vm$idx: reading the facts of the cut did not answer"
		[ "$got" = ok ] ||
			die "vm$idx: the cn agent cannot cut a stray connection here:" \
				"$got. The lab tool integtest/nvmet_debugfs.sh builds and" \
				"installs nvmet modules with CONFIG_NVME_TARGET_DEBUGFS" \
				"(install) and reads these facts again (check ${VM[$idx]})"
		got=$(sshv "$idx" "ls /proc/mdstat 2>/dev/null || echo MISSING")
		assert_eq "$got" /proc/mdstat "md support on vm$idx"
		got=$(sshv "$idx" "cat /sys/module/nvme_core/parameters/multipath")
		assert_eq "$got" "Y" "nvme_core.multipath on vm$idx"
		# The udev mask works by setting SYSTEMD_READY, which only helps
		# if the stock incremental-assembly rule honors it (cnagent_integtest.md,
		# Lab facts).
		got=$(sshv "$idx" "for d in /usr/lib/udev/rules.d /lib/udev/rules.d; do f=\$d/64-md-raid-assembly.rules; if [ -r \$f ] && grep -q SYSTEMD_READY \$f; then echo FOUND; break; fi; done; true")
		assert_eq "$got" FOUND \
			"vm$idx: 64-md-raid-assembly.rules honoring SYSTEMD_READY"
		# The udev rules of deploy/udev/, which setup installs
		# (cnagent_integtest.md, Assumptions and preflight checks): udevadm
		# accepts their texts, and the stock files they sort against are
		# there.
		got=$(helper "$idx" udev_rules_check) ||
			die "vm$idx: the udev rules check did not answer"
		[ -z "$got" ] || die "vm$idx: the udev rules: ${got//$'\n'/; }"
		got=$(sshv "$idx" "df -Pk /var/tmp | awk 'NR==2 {print \$4}'")
		[ "$got" -ge 3145728 ] ||
			die "vm$idx: /var/tmp has ${got}K free, want >= 3 GiB"
		got=$(sshv "$idx" "awk '/MemAvailable/ {print \$2}' /proc/meminfo")
		[ "$got" -ge 1572864 ] ||
			die "vm$idx: MemAvailable is ${got}K, want >= 1.5 GiB"
		got=$(sshv "$idx" "f=/var/tmp/dnv-punch-probe.\$\$; fallocate -l 8M \$f && fallocate -p -o 0 -l 4M \$f && echo PUNCH_OK || echo PUNCH_NO; rm -f \$f")
		assert_eq "$got" "PUNCH_OK" "vm$idx: /var/tmp punch-hole support"
		got=$(sshv "$idx" "ss -ltnH | awk '{print \$4}' | sed 's/.*://' | grep -cE '^($DN_GRPC_PORT|$CN_GRPC_PORT|$TR_SVC_ID)\$' || true")
		assert_eq "$got" "0" \
			"vm$idx: ports $DN_GRPC_PORT/$CN_GRPC_PORT/$TR_SVC_ID must be free"
	done
	panic_plant
	log "preflight ok"
}

# ---------------------------------------------------------------------------
# Setup (cnagent_integtest.md, Cases, the setup paragraph)
# ---------------------------------------------------------------------------

# Both agents run at --log-level debug, as the suites run their dnv daemons,
# save one dn agent in one case of the dn suite, the tutorial suite's daemons
# and the e2e upgrade case's v0.1.0 programs: the cases read the agents' reads
# (cnagent_integtest.md, Conventions).
start_dn_agent() { # <idx>
	local idx=$1
	sshv "$idx" "setsid nohup $WORK/dnv-agent dn \
--grpc-network tcp --grpc-address ${IP[$idx]}:$DN_GRPC_PORT \
--tr-type tcp --adr-fam ipv4 --tr-addr ${IP[$idx]} --tr-svc-id $TR_SVC_ID \
--local-store $WORK/dn-store --disk ${LOOP[$idx]} --nvmet-qid-max $QID_MAX \
--log-level debug >> $DN_LOG 2>&1 < /dev/null & echo launched"
}

# The cn agent takes the same --tr-* flags as the dn one: both converge the
# same ports/1 with the same attributes, and EnsurePort is probe-first, so
# whichever runs first creates it and the other issues zero writes
# (cnagent_integtest.md, Topology).
#
# A half second after the start the agent must still run, as the e2e suite's
# cn_up checks: one that refused to start, as on a kernel that cannot cut a
# stray connection (cnagent.md CN-CM2), fails here with its log's last lines,
# not at the next size wait with none. The background job of a shell without
# job control leads no process group, so setsid execs the agent in place and
# `$!` names the agent.
start_cn_agent() { # <idx>
	local idx=$1
	sshv "$idx" "PATH=$WORK/mdwrap:\$PATH setsid nohup $WORK/dnv-agent cn \
--grpc-network tcp --grpc-address ${IP[$idx]}:$CN_GRPC_PORT \
--tr-type tcp --adr-fam ipv4 --tr-addr ${IP[$idx]} --tr-svc-id $TR_SVC_ID \
--local-store $WORK/cn-store --capacity $CN_CAPACITY --nvmet-qid-max $QID_MAX \
--log-level debug >> $CN_LOG 2>&1 < /dev/null & pid=\$!; sleep 0.5; \
if kill -0 \$pid 2>/dev/null; then echo launched; else \
echo 'the cn agent exited at its start; the last 20 lines of $CN_LOG:' >&2; \
tail -n 20 $CN_LOG >&2; exit 1; fi" ||
		die "vm$idx: the cn agent did not run a half second after its start" \
			"(its log's last lines are above)"
}

setup() {
	CASE=setup
	stage vms "backing store, the udev rules of deploy/udev, both agents on both VMs"
	local idx out got host
	for idx in 1 2; do
		# Both --local-store dirs must pre-exist: startup reconcile fails
		# without them.
		sshv "$idx" "mkdir -p $WORK/dn-store $WORK/cn-store && chmod 0777 $WORK && chmod 0755 $WORK/dn-store $WORK/cn-store"
		helper "$idx" install_udev_rules
		got=$(helper "$idx" "udev_rules_check installed") ||
			die "vm$idx: the udev rules check did not answer"
		[ -z "$got" ] || die "vm$idx: the udev rules: ${got//$'\n'/; }"
		assert_eq "$(helper "$idx" mask_md_timers)" masked \
			"vm$idx: the system's md check timers masked"
		sshv "$idx" "fallocate -l 2G $WORK/backing.img"
		LOOP[idx]=$(sshv "$idx" "losetup --find --show $WORK/backing.img")
		log "[vm$idx] loop device ${LOOP[idx]}"
		log "[vm$idx] scp dnv-agent"
		scp -q "${SSH_OPTS[@]}" "$AGENT_BIN" "${VM[$idx]}:$WORK/dnv-agent"
		sshv "$idx" "chmod 0755 $WORK/dnv-agent"
		assert_eq "$(helper "$idx" md_wrap_install)" installed \
			"vm$idx: the suite's mdadm for the cn agent"
		start_dn_agent "$idx"
		start_cn_agent "$idx"
	done
	SETUP_DONE=1

	stage dnbase "the dn backing is healthy before any cn assertion runs"
	for idx in 1 2; do
		out=$(dnctl "$idx" get-dn-size --wait 15)
		assert_eq "$(jq_of "$out" .size)" "$DATA_SIZE" "vm$idx GetDnSize"
		bump_dn_rev "$idx"
		out=$(dnctl "$idx" syncup-dn \
			--revision "${DNREV[$idx]}" --extent-size "$EXTENT_SIZE")
		local field
		for field in disk_info meta_info port_info store_info; do
			assert_ok "$out" ".dn_info.$field.status" "dn$idx baseline"
		done
	done

	stage cnbase "GetCnSize is lock-free, so it doubles as the liveness probe"
	for idx in 1 2; do
		out=$(cnctl "$idx" get-cn-size --wait 15)
		assert_eq "$(jq_of "$out" .size)" "$CN_CAPACITY" "vm$idx GetCnSize"
		# The machine's host name, read at the call (dnagent.md SH34): the
		# location a controller node created with none takes.
		host=$(sshv "$idx" "cat /proc/sys/kernel/hostname")
		assert_eq "$(jq_of "$out" .host_name)" "$host" \
			"vm$idx GetCnSize host_name"
		bump_cn_sync "$idx"
		out=$(cnctl "$idx" syncup-cn --revision "${CNREV[$idx]}")
		assert_cn_info_ok "$out" "cn$idx baseline"
	done
}

# ---------------------------------------------------------------------------
# Shared case helpers
# ---------------------------------------------------------------------------

# dn_pointers introduces a DN's full side list (dnagent.md DN8: a side pointer
# exists before its first SyncupSide).
dn_pointers() { # dnidx sp:leg:side…
	local idx=$1 spec args=() out field
	shift
	for spec in "$@"; do args+=(--side "$spec"); done
	bump_dn_rev "$idx"
	out=$(dnctl "$idx" syncup-dn --revision "${DNREV[$idx]}" \
		--extent-size "$EXTENT_SIZE" "${args[@]}")
	for field in disk_info meta_info port_info store_info; do
		assert_ok "$out" ".dn_info.$field.status" "dn$idx pointers"
	done
}

# SIDE_PROVISIONED remembers which sides have already been through the
# two-phase provisioning (architecture.md, Side provisioning protocol), keyed
# dnidx:sp:leg:side. The redund case calls dn_side again at its failover
# flips to move the primary, and the memo takes those calls straight to
# phase 2, because the worker's flag is monotone, false to true only
# (dnagent.md DN9). A re-send at provisioned = false would close the
# provisioned gate, which skips the per-CN stacks and tears nothing down
# (dnagent.md DN10).
# Phase 1 therefore runs exactly once per side. Each case resets the map.
declare -A SIDE_PROVISIONED=()

# dn_side converges one side: the DN-side backing every CN leg connects to.
#
# The first converge of a side is two-phase, this script playing the sp-worker's
# flip rule (architecture.md, sp role, Provisioning gate): sync it
# unprovisioned — which allocates the
# extent runs, builds DnSideName and starts the background zeroing goroutine,
# and exports nothing — wait until it has zeroed the length its request asks
# for, then re-sync it provisioned at a fresh revision. Every later converge of
# the same side goes straight to phase 2. zero_bytes is the length for the
# kind of group the side serves, one of the *_ZERO_BYTES constants, the same
# on every call for one side: one that disagrees with the length the side's
# record holds is an error row (dnagent.md DN9).
dn_side() { # dnidx sp leg side ext_cnt zero_bytes primary_cn [standby_cn]
	local idx=$1 out extra=() key="$1:$2:$3:$4" cn field zeroed total
	[ -z "${8:-}" ] || extra=(--standby-cn "$8")
	if [ -z "${SIDE_PROVISIONED[$key]:-}" ]; then
		bump_dn_rev "$idx"
		out=$(dnctl "$idx" syncup-side --revision "${DNREV[$idx]}" \
			--sp "$2" --leg "$3" --side "$4" --ext-cnt "$5" \
			--zero-bytes "$6" --cntlid-slot 0 \
			--primary-cn "$7" --sp-level readwrite --provisioned=false \
			"${extra[@]}")
		assert_provisioning_or_ok "$out" ".side_info.side_dev_info.status" \
			"dn$idx sp $2 leg $3 phase 1"
		# The whole point of the gate: nothing above the side device exists
		# before the bytes are zeroed — all three per-CN maps, for the primary
		# *and* the standby (cnagent_integtest.md, Conventions, Sides first).
		# Cases A and D give the
		# sides of the failover pair a standby, so checking one map of one CN
		# would leave one of the two per-CN export stacks unexamined exactly
		# while it is supposed to be gated.
		for cn in "$7" ${8:+"$8"}; do
			for field in cn_id_to_dm_error cn_id_to_dm_linear cn_id_to_nvmeof; do
				assert_provisioning "$out" \
					".side_info.$field[\"$(d16 "$cn")\"].status" \
					"dn$idx sp $2 leg $3 must not export at provisioned=false: $field[$cn]"
			done
		done
		# The provisioning window, observed and never asserted
		# (cnagent_integtest.md, Cases, What a pass means; the dn suite's twin is
		# dnagent_integtest.md, Conventions, "Observed, never asserted"): phase 1
		# only *starts* the background zeroing goroutine, so a sample taken
		# here can catch the side mid-flight. On a loop device the kernel maps
		# Write Zeroes onto fallocate, so a side's zeroing usually finishes
		# before this line runs: a miss is timing, not a fault, and the hard
		# proof stays the wait-zeroed below plus the phase-2 OK statuses. A
		# failed call degrades to a miss for the same reason — under
		# `set -euo pipefail` an unguarded one-shot RPC would turn a transient
		# dial error into a suite abort, and this helper runs on every first
		# converge of every side. The sample is a fresh round, since the zeroing loop stores no
		# observation and only a read shows its progress; check-side prints
		# the reply it takes before it checks the reply code, so only a call
		# that never reached the agent or found no fresh reply leaves nothing
		# to read. The reply is protojson, which prints a uint64 as a decimal
		# string and omits a zero.
		out=$(dnctl "$idx" check-side --fresh --show-info \
			--sp "$2" --leg "$3" --side "$4" || true)
		[ -n "$out" ] || out="{}"
		zeroed=$(jq_of "$out" '.side_info.zeroed_bytes // "0"')
		total=$(jq_of "$out" '.side_info.zero_bytes // "0"')
		if [ "$total" -gt 0 ] && [ "$zeroed" -lt "$total" ]; then
			log "dn$idx sp $2 leg $3: provisioning window HIT ($zeroed/$total bytes zeroed)"
		else
			log "dn$idx sp $2 leg $3: WARNING provisioning window missed ($zeroed/$total bytes zeroed)"
		fi
		dnctl "$idx" wait-zeroed --sp "$2" --leg "$3" --side "$4" \
			--interval 0.5 --timeout "$ZERO_TIMEOUT" >/dev/null
		SIDE_PROVISIONED[$key]=1
	fi
	bump_dn_rev "$idx"
	out=$(dnctl "$idx" syncup-side --revision "${DNREV[$idx]}" \
		--sp "$2" --leg "$3" --side "$4" --ext-cnt "$5" \
		--zero-bytes "$6" --cntlid-slot 0 \
		--primary-cn "$7" --sp-level readwrite --provisioned=true \
		"${extra[@]}")
	assert_ok "$out" ".side_info.side_dev_info.status" \
		"dn$idx sp $2 leg $3 side_dev"
	# The gate open: every per-CN row of all three maps is OK, for the
	# primary and any standby alike — phase 1's loop with the status turned
	# round. Reading the primary's export alone left the standby's stack, the
	# one a failover promotes onto, unexamined.
	for cn in "$7" ${8:+"$8"}; do
		for field in cn_id_to_dm_error cn_id_to_dm_linear cn_id_to_nvmeof; do
			assert_ok "$out" ".side_info.$field[\"$(d16 "$cn")\"].status" \
				"dn$idx sp $2 leg $3 export to cn $cn: $field[$cn]"
		done
	done
}

# dn_drop empties a DN's side list, which tears its sides down declaratively.
dn_drop() { # dnidx
	local out field
	bump_dn_rev "$1"
	out=$(dnctl "$1" syncup-dn --revision "${DNREV[$1]}" \
		--extent-size "$EXTENT_SIZE")
	for field in disk_info meta_info port_info store_info; do
		assert_ok "$out" ".dn_info.$field.status" "dn$1 teardown"
	done
}

# dn_drop_until_clean is dn_drop's retrying twin, for the case-T stages where
# the DN's own sweep may legally need more than one pass. It re-sends the SAME
# empty side list at the SAME revision until the reply carries code 0, which is
# exactly what the worker does every round while the code is non-zero (RW12):
# the agent keeps no record of a leftover to work from — every syncup
# enumerates the node again, and the observation its converge stores is only
# what that enumeration found — so the retry carries no new information and
# needs none.
#
# Unlike dn_drop it does NOT bump the revision. The revision is the desired
# state's, not the attempt's, and an equal-revision re-send is a legal full
# re-apply (cnagent_integtest.md, Conventions, Revisions); bumping per attempt
# would mean the suite could no longer tell
# a sweep that re-ran from one that only ran because something looked new.
#
# Only ReplyCodeLeftover (4) is tolerated in between. Every other non-zero code
# is a REFUSAL — the request never applied at all — and must fail the stage
# rather than be retried into a timeout that names the wrong thing.
dn_drop_until_clean() { # dnidx secs
	local idx=$1 secs=$2 out code details deadline first=1 field
	deadline=$((SECONDS + secs))
	while :; do
		# No --expect-code: the code is what is being read, not asserted, and
		# dnagentctl prints the reply before it checks it, so a code-4 exit
		# still leaves the details on stdout.
		out=$(dnctl "$idx" syncup-dn --revision "${DNREV[$idx]}" \
			--extent-size "$EXTENT_SIZE" || true)
		[ -n "$out" ] ||
			die "dn$idx syncup-dn printed no reply — the call never reached the agent"
		code=$(jq_of "$out" '.agent_reply.code // 0')
		details=$(jq_of "$out" '.agent_reply.details // ""')
		# The FIRST reply is the evidence this helper exists to produce: a
		# sweep that REPORTS its leftover is told apart from a teardown that
		# drops the failure, deletes the object's state file anyway and
		# replies OK only by this reply, and it is gone by the time the loop
		# ends.
		if [ "$first" -eq 1 ]; then
			log "[$STAGE] dn$idx first drop reply: code $code, details '$details'"
			first=0
		fi
		if [ "$code" = 0 ]; then
			for field in disk_info meta_info port_info store_info; do
				assert_ok "$out" ".dn_info.$field.status" "dn$idx teardown"
			done
			return 0
		fi
		[ "$code" = 4 ] ||
			die "dn$idx syncup-dn replied code $code ($details), want 0 or 4"
		[ "$SECONDS" -lt "$deadline" ] ||
			die "dn$idx still reports leftovers after ${secs}s: $details"
		sleep 2
	done
}

# cn_drop empties a CN's cntlr pointer list, which is the declarative cntlr
# teardown of CN7/CN21. The sweep sets its leg disconnects going off its locks
# (CN10), so the pass that does replies ReplyCodeLeftover naming the
# connections, and the same request is clean once they have returned: the
# worker's re-send, which is cn_drop_until_clean at the new revision.
cn_drop() { # cnidx
	bump_cn_sync "$1"
	cn_drop_until_clean "$1" 30
}

# cn_drop_until_clean is the retrying half of cn_drop — see
# dn_drop_until_clean for why it re-sends rather than bumps, why only code 4 is
# tolerated in between, and why the first reply is logged.
#
# The request it sends is cn_drop's, an empty cntlr pointer list, at ${CNSYNC},
# the revision SyncupCn last stored on that node. Called directly (case T's CN1
# drops), that is the revision the shape's own SyncupCn used, so the first call
# is an equal-revision re-apply whose body happens to have lost the cntlr
# pointer — legal, and precisely the shape the sp-worker produces when it
# deletes a cntlr record without waiting for anybody (cnagent_integtest.md,
# Cases, teardown). Called from
# cn_drop, CNSYNC has just been bumped: the first call is the new revision and
# the rest are the worker's re-sends of it.
cn_drop_until_clean() { # cnidx secs
	local idx=$1 secs=$2 out code details deadline first=1
	deadline=$((SECONDS + secs))
	while :; do
		out=$(cnctl "$idx" syncup-cn --revision "${CNSYNC[$idx]}" || true)
		[ -n "$out" ] ||
			die "cn$idx syncup-cn printed no reply — the call never reached the agent"
		code=$(jq_of "$out" '.agent_reply.code // 0')
		details=$(jq_of "$out" '.agent_reply.details // ""')
		if [ "$first" -eq 1 ]; then
			log "[$STAGE] cn$idx first drop reply: code $code, details '$details'"
			first=0
		fi
		if [ "$code" = 0 ]; then
			assert_cn_info_ok "$out" "cn$idx teardown"
			return 0
		fi
		[ "$code" = 4 ] ||
			die "cn$idx syncup-cn replied code $code ($details), want 0 or 4"
		[ "$SECONDS" -lt "$deadline" ] ||
			die "cn$idx still reports leftovers after ${secs}s: $details"
		sleep 2
	done
}

# cn_resync_until_clean re-sends a CN's SyncupCn, with the given cntlr
# pointers, at ${CNSYNC} until it replies clean, as the worker re-sends one a
# CheckCn round's verdict names a leftover in: a pass that sets a disconnect
# going replies leftover naming it, and a later pass's probe finds it gone
# (cnagent.md CN10). It dies on any code but 0 and 4 and once <secs> pass.
cn_resync_until_clean() { # cnidx secs [--cntlr sp:cntlr]...
	local idx=$1 secs=$2 out code details deadline
	shift 2
	deadline=$((SECONDS + secs))
	while :; do
		out=$(cnctl "$idx" syncup-cn --revision "${CNSYNC[$idx]}" "$@" ||
			true)
		[ -n "$out" ] ||
			die "cn$idx syncup-cn printed no reply — the call never reached the agent"
		code=$(jq_of "$out" '.agent_reply.code // 0')
		details=$(jq_of "$out" '.agent_reply.details // ""')
		if [ "$code" = 0 ]; then
			assert_cn_info_ok "$out" "cn$idx re-sent syncup-cn"
			return 0
		fi
		[ "$code" = 4 ] ||
			die "cn$idx syncup-cn replied code $code ($details), want 0 or 4"
		[ "$SECONDS" -lt "$deadline" ] ||
			die "cn$idx still reports leftovers after ${secs}s: $details"
		sleep 2
	done
}

# wait_legs_probed polls a cntlr with check rounds until no leg row reads
# RES_STATUS_PENDING — CN11's "the prober has not completed a round", which a
# primary reports for every leg whose prober has just started (a build, a
# promotion, an agent restart) until the first CnLegProbeInterval tick plus the
# probe itself. A standby never reports it, so there the first poll returns.
# The prober's results reach the observation only through a read, so the
# poll's rounds start the reads it samples (dnagent.md SH29); a reply with no
# observation yet, which carries no info, is no sample. The poll reads the
# leg rows whatever the round's code: a read may name what a converge would
# do next, such as the absent array of a promotion whose legs serve only now
# (cnagent.md CN30), and the stage, playing the worker, re-sends on that
# name later (cnagentctl prints the reply before it checks the code).
wait_legs_probed() { # cnidx sp cntlr secs label
	local deadline=$((SECONDS + $4)) out pending
	while :; do
		out=$(cnctl "$1" check-cntlr --show-info --sp "$2" --cntlr "$3" \
			--expect-code 4 2>/dev/null || true)
		pending=$(jq_of "$out" \
			'if .obs_stamp.obs_time == null then "no observation" else
			 [(.cntlr_info.leg_id_to_leg // {})[] | select(.status == "RES_STATUS_PENDING")] | length end')
		[ "$pending" = 0 ] && return 0
		[ "$SECONDS" -lt "$deadline" ] ||
			die "$5: after $4s cn$1's leg rows read RES_STATUS_PENDING:" \
				"$pending"
		sleep 1
	done
}

# leg_wait_not_error polls a cntlr with check rounds until one leg's row
# reads anything but RES_STATUS_ERROR: the primary's prober has read the leg
# again since its export came back, or, for a leg dead for less than a probe
# interval, has not yet read it since it died, so a later round can still
# turn the row ERROR (cnagent.md CN11). A converge takes a leg
# whose row reads ERROR as no copy source (cnagent.md CN12), so a stage that
# brings a leg back and wants it to feed a copy in its next converge waits
# for this first. The rounds start the reads they sample, and the poll reads
# the leg row whatever the round's code, as wait_legs_probed's do.
leg_wait_not_error() { # cnidx sp cntlr leg secs label
	local deadline=$((SECONDS + $5)) out st
	while :; do
		out=$(cnctl "$1" check-cntlr --show-info --sp "$2" --cntlr "$3" \
			--expect-code 4 2>/dev/null || true)
		st=$(jq_of "$out" \
			"if .obs_stamp.obs_time == null then \"no observation\" else
			 (.cntlr_info.leg_id_to_leg[\"$(d16 "$4")\"].status // \"ABSENT\") end")
		case "$st" in
		RES_STATUS_OK | RES_STATUS_PENDING) return 0 ;;
		esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "$6: after $5s cn$1's row of leg $4 reads $st"
		sleep 1
	done
}

# converge_check runs the check-cn/check-cntlr round pair
# (cnagent_integtest.md, Conventions, Steady state) and asserts that
# each reply echoes the revision the agent actually stored. A primary's steady
# state includes a completed probe round on every leg, so the cntlr round waits
# out CN11's PENDING window first (wait_legs_probed) — a stage that built or
# promoted a primary a few seconds earlier would otherwise race it. Both
# rounds are fresh, so the pair judges reads made after the stage's converges.
converge_check() { # cnidx sp cntlr cntlrrev
	local idx=$1 out
	out=$(cnctl "$idx" check-cn --fresh --revision "${CNSYNC[$idx]}" --show-info)
	assert_cn_info_ok "$out" "cn$idx check-cn"
	assert_eq "$(jq_of "$out" '.revision // "0"')" "${CNSYNC[$idx]}" \
		"cn$idx check-cn revision"
	wait_legs_probed "$idx" "$2" "$3" 20 "cn$idx check-cntlr"
	out=$(cnctl "$idx" check-cntlr --fresh --revision "$4" --show-info \
		--sp "$2" --cntlr "$3")
	assert_eq "$(jq_of "$out" '.revision // "0"')" "$4" \
		"cn$idx check-cntlr revision"
	assert_all_ok "$out" .cntlr_info "cn$idx check-cntlr"
}

# check_verdict prints the verdict of one fresh CheckCntlr round as
# "<code> <details>", whatever the code: the code is what the caller reads,
# not what the call asserts (cnagentctl prints the reply before it exits on
# another code). The round is fresh, so the verdict is that of a read made
# after the call began, which a fault injected just before it cannot
# predate. A round that did not answer prints nothing.
check_verdict() { # cnidx sp cntlr rev
	local out
	out=$(cnctl "$1" check-cntlr --fresh --revision "$4" --sp "$2" \
		--cntlr "$3" --expect-code 4 2>/dev/null || true)
	[ -n "$out" ] || return 0
	printf '%s %s\n' "$(jq_of "$out" '.agent_reply.code // 0')" \
		"$(jq_of "$out" '.agent_reply.details // ""')"
}

# verdict_names_only dies unless a check_verdict line is clean ("0 …") or the
# leftover code whose every entry is one of the given entries.
verdict_names_only() { # verdict label entry…
	local vd=$1 label=$2 details entry want ok
	shift 2
	case "$vd" in
	"0 "*) return 0 ;;
	"4 leftover("*"): "*) ;;
	*) die "$label: the check round reads '$vd'" ;;
	esac
	details=${vd#4 leftover(*): }
	while IFS= read -r entry; do
		ok=""
		for want in "$@"; do
			[ "$entry" = "$want" ] && ok=1
		done
		[ -n "$ok" ] || die "$label: the verdict names '$entry': $vd"
	done < <(printf '%s\n' "$details" | sed 's/, /\n/g')
}

# cntlr_resend re-sends a cntlr's SyncupCntlr at the stored revision, as
# the worker re-sends one a check round names a leftover in (dnv-worker.md
# RW4), and accepts what such a re-send may answer: code 0, or the leftover
# code 4 when its own pass leaves a row not as wanted, a leg's disconnect
# still running or a member not yet back among them (cnagent.md CN10,
# CN30), which the next round and re-send take up. It dies with the label on
# no reply or on any other code, as cn_resync_until_clean does.
cntlr_resend() { # cnidx req label
	local out code
	out=$(cn_syncup_cntlr "$1" "$2" || true)
	[ -n "$out" ] ||
		die "$3: cn$1's re-sent syncup-cntlr printed no reply — the call" \
			"never reached the agent"
	code=$(jq_of "$out" '.agent_reply.code // 0')
	case "$code" in
	0) ;;
	4) log "  $3: cn$1's re-send replied leftover:" \
		"$(jq_of "$out" '.agent_reply.details // ""')" ;;
	*) die "$3: cn$1's re-sent syncup-cntlr replied code $code" \
		"($(jq_of "$out" '.agent_reply.details // ""')), want 0 or 4" ;;
	esac
}

# resync_until_clean plays the worker's re-sync on a cntlr's verdict
# (dnv-worker.md RW4): a check round, and while it answers the leftover code,
# the SyncupCntlr re-sent at the stored revision (cntlr_resend), until a round
# reads clean.
resync_until_clean() { # cnidx sp cntlr rev req secs label
	local deadline=$((SECONDS + $6)) got
	while :; do
		got=$(check_verdict "$1" "$2" "$3" "$4")
		case "$got" in
		"0 "*) return 0 ;;
		"4 "*) cntlr_resend "$1" "$5" "$7" ;;
		esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "$7: after $6 s cn$1's check round reads '$got'"
		sleep 1
	done
}

# pool_row_wait <cnidx> <sp> <cntlr> <req> <want> <secs> <label> plays the
# worker on a cntlr (dnv-worker.md RW4) until the pool row of the slice
# A_SLICE reads <want>, "<status> <reason>", which it leaves in POOL_ROW: a
# fresh check round, and while it answers the leftover code, the
# SyncupCntlr re-sent (cntlr_resend); it dies after <secs> s. The check of a
# thin pool's metadata names no row while it runs, so a clean round does not
# end the wait: the round names the pool when a check may run again, and the
# absent pool once a check has passed (cnagent.md CN13, The needs-check
# mark).
pool_row_wait() {
	local idx=$1 sp=$2 c=$3 req=$4 want=$5 secs=$6 label=$7 out code row
	local deadline=$((SECONDS + secs))
	while :; do
		out=$(cnctl "$idx" check-cntlr --fresh --show-info \
			--revision "${CNREV[$idx]}" --sp "$sp" --cntlr "$c" \
			--expect-code 4 2>/dev/null || true)
		code=$(jq_of "$out" '.agent_reply.code // 0')
		row=$(jq_of "$out" ".cntlr_info.slice_id_to_dm_pool[\"$(d16 "$A_SLICE")\"] | \"\(.status) \(.reason // \"RES_REASON_NONE\")\"")
		if [ "$row" = "$want" ]; then
			POOL_ROW=$row
			return 0
		fi
		[ "$SECONDS" -lt "$deadline" ] ||
			die "$label: after $secs s cn$idx's pool row reads '$row' (code $code), want '$want'"
		[ "$code" != 4 ] || cntlr_resend "$idx" "$req" "$label"
		sleep 2
	done
}

# md_wait_clean polls a cntlr with check rounds until each md row it names
# reads OK with none of the state words a missing, failed or rebuilding
# member brings (cnagent.md CN28): the array whole again. md's state moves in
# the kernel with no converge, so the poll's rounds start the reads it
# samples (dnagent.md SH29).
md_wait_clean() { # cnidx sp cntlr secs label grpid…
	local idx=$1 sp=$2 c=$3 secs=$4 label=$5 out bad
	local deadline=$((SECONDS + secs))
	shift 5
	while :; do
		out=$(cnctl "$idx" check-cntlr --show-info --sp "$sp" --cntlr "$c" \
			--expect-code 4 2>/dev/null || true)
		bad=$(md_rows_bad "$out" "$@")
		[ -z "$bad" ] && return 0
		[ "$SECONDS" -lt "$deadline" ] ||
			die "$label: after $secs s cn$idx's md rows read:$bad"
		sleep 1
	done
}

# md_rows_bad prints, for each md row of a CheckCntlr reply it names that is
# not the array whole again, " <grpid>=<status>[<details>]", and nothing
# when every one is (md_wait_clean).
md_rows_bad() { # json grpid…
	local out=$1 key st det bad=""
	shift
	for key in "$@"; do
		key=$(d16 "$key")
		st=$(jq_of "$out" \
			".cntlr_info.grp_id_to_md_raid[\"$key\"].status // \"ABSENT\"")
		det=$(jq_of "$out" \
			".cntlr_info.grp_id_to_md_raid[\"$key\"].details // \"\"")
		case "$st:$det" in
		RES_STATUS_OK:*degraded* | RES_STATUS_OK:*recovering* | \
			RES_STATUS_OK:*resyncing* | RES_STATUS_OK:) bad="$bad $key=[$det]" ;;
		RES_STATUS_OK:*) ;;
		*) bad="$bad $key=$st[$det]" ;;
		esac
	done
	printf '%s' "$bad"
}

# md_resync_until_clean is md_wait_clean that also plays the worker's
# re-sync (dnv-worker.md RW4): while a round answers the leftover code, as
# when md fails a member some seconds after a reconnect and the round names
# it, the SyncupCntlr is re-sent at the stored revision, whose converge puts
# the member back.
md_resync_until_clean() { # cnidx sp cntlr rev req secs label grpid…
	local idx=$1 sp=$2 c=$3 rev=$4 req=$5 secs=$6 label=$7 out bad
	local deadline=$((SECONDS + secs))
	shift 7
	while :; do
		out=$(cnctl "$idx" check-cntlr --fresh --show-info --revision "$rev" \
			--sp "$sp" --cntlr "$c" --expect-code 4 2>/dev/null || true)
		bad=$(md_rows_bad "$out" "$@")
		[ -z "$bad" ] && return 0
		if [ "$(jq_of "$out" '.agent_reply.code // 0')" = 4 ]; then
			cntlr_resend "$idx" "$req" "$label"
		fi
		[ "$SECONDS" -lt "$deadline" ] ||
			die "$label: after $secs s cn$idx's md rows read:$bad"
		sleep 1
	done
}

# member_field <md_member_read line> <key> — one field of the line.
member_field() {
	printf '%s\n' "$1" | tr ' ' '\n' | sed -n "s/^$2=//p"
}

# member_in_sync is true when an md_member_read line's state carries both
# in_sync and failfast: a member in sync that kept md's failfast flag.
member_in_sync() { # <md_member_read line>
	local state
	state=",$(member_field "$1" state),"
	case "$state" in *,in_sync,*) ;; *) return 1 ;; esac
	case "$state" in *,failfast,*) ;; *) return 1 ;; esac
}

# bitmap_hex runs one of the bitmap RPCs and returns just the hex line; the
# second line of the reply is the bit count
# (cnagent_integtest.md, The driver: `cnagentctl`). Taking it here rather than
# through `| head -1` keeps the ctl from ever writing into a closed pipe.
bitmap_hex() { # cnidx subcommand args…
	local out
	out=$(cnctl "$@")
	printf '%s' "${out%%$'\n'*}"
}

# assert_td_bm_refused runs GetThinDeviceBm, which the agent must refuse
# while the named ns-dev maps the volume (cnagent.md CN26): a
# FailedPrecondition that names the device.
assert_td_bm_refused() { # cnidx nsdev label get-td-bm-args…
	local cn=$1 nsdev=$2 label=$3 out
	shift 3
	if out=$(cnctl "$cn" get-td-bm "$@" 2>&1); then
		die "$label: the read of the volume's written blocks was answered" \
			"while $nsdev maps the volume: $out"
	fi
	case "$out" in
	*FailedPrecondition*"$nsdev"*) ;;
	*) die "$label: the read was refused for another cause: $out" ;;
	esac
	log "$label: the read was refused: ${out##*desc = }"
}

assert_no_residue() { # sp
	local idx got
	for idx in 1 2; do
		got=$(helper "$idx" "residue $(hex16 "$1")")
		[ -z "$got" ] || die "vm$idx still holds objects of sp $1: $got"
	done
}

# event_line prints the 1-based position of the first event matching a regex,
# or the empty string. The event stream of one trace id is the ordered record
# of one converge, which is how the orderings of CN9 and CN18 are
# asserted.
event_line() { # stream regex
	printf '%s\n' "$1" | grep -nE -- "$2" | head -1 | cut -d: -f1 || true
}

event_cnt() { # stream regex
	printf '%s\n' "$1" | grep -cE -- "$2" || true
}

# event_exact_cnt counts the events equal to one whole line, compared as text.
event_exact_cnt() { # stream line
	printf '%s\n' "$1" | grep -cxF -- "$2" || true
}

assert_before() { # stream regex_first regex_second label
	local first second
	first=$(event_line "$1" "$2")
	second=$(event_line "$1" "$3")
	[ -n "$first" ] || die "$4: no event matching '$2'"
	[ -n "$second" ] || die "$4: no event matching '$3'"
	[ "$first" -lt "$second" ] ||
		die "$4: '$2' is at $first, '$3' at $second — wrong order"
}

# assert_absent is assert_before's negative twin: the event must not occur
# anywhere in the stream. It is how a stage proves an omission — a converge
# that sends *no* pool message (cnagent_integtest.md, Cases, thinbm) leaves
# nothing behind for an ordering assertion to anchor on. An empty stream
# fails: a stream that holds no event of the converge cannot show one absent
# (cnagent_integtest.md, Conventions, Negatives are exact).
assert_absent() { # stream regex label
	local at
	[ -n "$1" ] ||
		die "$3: the event stream is empty, so it cannot show '$2' absent"
	at=$(event_line "$1" "$2")
	[ -z "$at" ] || die "$3: unexpected event matching '$2' at $at"
}

# ---------------------------------------------------------------------------
# Case nodecheck (cnagent_integtest.md, Cases): the node check, the md
# replay and the gather of `dnv-agent` on the lab's kernels and tools
# ---------------------------------------------------------------------------

# NCG_DEADLINE is the gather stage's --deadline, in seconds, and
# NCG_SLACK what collect may take past it: its other reads, ssh, and the
# archive's write.
NCG_DEADLINE=10
NCG_SLACK=20

# check_report_ok asserts a node check's JSON report: exit status 0, no
# result failed; its warnings are logged.
check_report_ok() { # json rc label
	local failed warned
	failed=$(jq_of "$1" '[.results[] | select(.level == "fail") |
		"\(.name): \(.detail)"] | join("; ")') ||
		die "$3: the report is no JSON (exit $2): $1"
	assert_eq "$2/$failed" "0/" "$3: exit status and failed results"
	warned=$(jq_of "$1" '[.results[] | select(.level == "warn") |
		"\(.name): \(.detail)"] | join("; ")')
	[ -z "$warned" ] || log "  $3 warns: $warned"
}

case_nodecheck() {
	CASE=nodecheck
	DIAG_CNTLRS=()
	local idx out rc got left wrap start took

	stage check "dnv-agent check dn and check cn pass on both VMs"
	for idx in 1 2; do
		rc=0
		out=$(sshv "$idx" "$WORK/dnv-agent check dn --disk ${LOOP[$idx]} \
--output json") || rc=$?
		check_report_ok "$out" "$rc" "vm$idx check dn"
		rc=0
		out=$(sshv "$idx" "$WORK/dnv-agent check cn --output json") || rc=$?
		check_report_ok "$out" "$rc" "vm$idx check cn"
	done

	stage replay "the md replay passes on vm1 and leaves nothing"
	rc=0
	out=$(sshv 1 "$WORK/dnv-agent check cn --md-replay --output json") ||
		rc=$?
	check_report_ok "$out" "$rc" "replay"
	got=$(jq_of "$out" '[.results[] |
		select(.name | startswith("md replay: "))] | length')
	assert_eq "$got" 14 "replay: the replay's steps"
	left=$(helper 1 ncg_replay_left)
	assert_eq "$left" "" "replay: what the replay left on vm1"

	stage replaywrap "the md replay fails with an mdadm that starts a lone leg"
	NCG_VM=1
	wrap=$(helper 1 ncg_wrap) || die "replaywrap: the mdadm wrapper"
	rc=0
	out=$(sshv 1 "PATH=$wrap:\$PATH $WORK/dnv-agent check cn --md-replay \
--output json") || rc=$?
	assert_eq "$rc" 1 "replaywrap: the check's exit status"
	got=$(jq_of "$out" '[.results[] |
		select(.name == "md replay: lone leg refused")][0].level')
	assert_eq "$got" fail "replaywrap: the lone leg's step"
	got=$(jq_of "$out" '[.results[] |
		select(.name | startswith("md replay: ")) | .name] | last')
	assert_eq "$got" "md replay: lone leg refused" \
		"replaywrap: the replay stops at the lone leg"
	left=$(helper 1 ncg_replay_left)
	assert_eq "$left" "" "replaywrap: what the replay left on vm1"
	helper 1 ncg_teardown >/dev/null

	stage gather "the gather returns by its deadline over a stalled array"
	helper 1 "ncg_build 64" >/dev/null || die "gather: the array"
	helper 1 ncg_stall >/dev/null || die "gather: the stall"
	# The daemon's second pass after the write, about 10 s later, waits on
	# the member with the bitmap mutex held: seen 12 s after the suspend.
	got=$(helper 1 "ncg_mdstat_wait_blocked 30")
	assert_eq "$got" blocked \
		"gather: the stall holds a read of /proc/mdstat (the premise)"
	start=$(date +%s)
	rc=0
	out=$(sshv 1 "cd $WORK && timeout 120 $WORK/dnv-agent collect \
--deadline ${NCG_DEADLINE}s --out $WORK/gather.tar.gz --log-file $CN_LOG") ||
		rc=$?
	took=$(($(date +%s) - start))
	assert_eq "$rc" 0 "gather: collect's exit status ($out)"
	[ "$took" -le $((NCG_DEADLINE + NCG_SLACK)) ] ||
		die "gather: collect took ${took}s, its deadline ${NCG_DEADLINE}s"
	got=$(sshv 1 "tar -xzf $WORK/gather.tar.gz -O dnv-collect/reads.txt") ||
		die "gather: the archive's read list"
	case "$got" in
	*"cat /proc/mdstat: did not finish by the"*) ;;
	*) die "gather: the read list does not name the /proc/mdstat read as" \
		"not finished: $got" ;;
	esac
	got=$(sshv 1 "tar -xzf $WORK/gather.tar.gz -O dnv-collect/sysfs-md.txt") ||
		die "gather: the archive's md sysfs read"
	case "$got" in
	*"array_state: "*) ;;
	*) die "gather: the in-process md read names no array: $got" ;;
	esac
	helper 1 ncg_teardown >/dev/null
	NCG_VM=0
	got=$(helper 1 "ncg_mdstat_blocks 2")
	assert_eq "$got" read "gather: /proc/mdstat reads again after the teardown"
}

# ---------------------------------------------------------------------------
# Case S — smoke (cnagent_integtest.md, Cases)
# ---------------------------------------------------------------------------

# ---------------------------------------------------------------------------
# The cut of a stray connection (cnagent.md CN33; cnagent_integtest.md,
# Cases, smoke and redund)
# ---------------------------------------------------------------------------

# conn_of <listing> <hostnqn> — the ctrl<cntlid> name of the one nvmet
# connection of <hostnqn> in an nvmet_conns listing, "none" when it lists
# none and "many" when it lists more than one.
conn_of() {
	printf '%s\n' "$1" | awk -v h="$2" '$2 == h { n++; c = $1 }
		END { if (n == 0) print "none"; else if (n > 1) print "many"; else print c }'
}

# secs_between <later> <earlier> — the seconds between two times of one
# clock, to the hundredth.
secs_between() { awk -v a="$1" -v b="$2" 'BEGIN { printf "%.2f", a - b }'; }

# cut_converge sends the converge that cuts the stray connection of
# <hostnqn>: the request file, its list already edited, at a new revision.
# Its code is zero with the subsystem's row OK once the cut held within the
# converge's own wait. A stray still listed after the wait gives the
# leftover code with the row PENDING naming the host (cnagent.md CN33),
# which is no failure: the worker, and the stage in its place, re-sends on
# that code. A cut whose connections could not be read, or that a lockdown
# the lockdown file shows refuses, answers zero with the row ERROR, a name
# only a read gives (cnagent.md CN30), which the zero branch's row check
# fails. With <strict> 1 only zero with the row OK passes: a cut that does
# not hold within the wait moves every namespace of the subsystem
# inaccessible on the node, so a stage whose kept host must write on needs
# the cut held in the converge. Any other reply fails the stage. It sets
# CUT_MS, the converge's time in ms, and CUT_CODE; it bumps the revision,
# so it runs in the parent shell (cnagent_integtest.md, Conventions,
# Revisions).
cut_converge() { # cnidx req ssid hostnqn label [strict]
	local out t0
	bump_cn_rev "$1"
	t0=$(now_ms)
	out=$(cn_syncup_cntlr "$1" "$2" --expect-code 4 2>/dev/null || true)
	CUT_MS=$(($(now_ms) - t0))
	[ -n "$out" ] || die "$5: the converge printed no reply"
	CUT_CODE=$(jq_of "$out" '.agent_reply.code // 0')
	case "$CUT_CODE:${6:-0}" in
	0:*) assert_map_ok "$out" ss_id_to_subsystem "$3" "$5" ;;
	4:1)
		die "$5: the cut did not hold within the converge's wait (code 4:" \
			"$(jq_of "$out" '.agent_reply.details // ""')), so the" \
			"subsystem's namespaces went inaccessible and the host left on" \
			"the list waits"
		;;
	4:*)
		assert_map_status "$out" ss_id_to_subsystem "$3" RES_STATUS_PENDING \
			"host $4 still connected" "$5"
		;;
	*)
		die "$5: the converge replied code $CUT_CODE:" \
			"$(jq_of "$out" '.agent_reply.details // ""')"
		;;
	esac
}

# smoke_cut is the body of smoke's cut and revoke stages
# (cnagent_integtest.md, Cases, smoke): the host <hostnqn> on vm<hv>,
# connected to the subsystem <nqn> of cn<cn> and writing through its host
# writer, is taken off the list, which then holds <list>, a JSON array; the
# host <keepnqn> on vm<kv>, when given, stays on it and writes on through
# its own. In this order: the CN's debug directory lists one nvmet
# connection of each host, and each host's writer writes; the converge,
# clean where a host stays on the list (cut_converge's strict form), and
# with no kept host clean or the leftover code naming the pending row; the
# cut host's connection gone from that directory, and the kept host's the
# same connection still; the cut host's next synced write failed, within
# CUT_FAIL_SECS of the wait's start and after the converge began, then its
# controller gone within CUT_FAIL_SECS more, and nvmet's record that it
# refused the host's reconnect by admission behind a mark made before the
# converge; the kept host's writes going on, none failed and none longer
# than CUT_KEEP_SECS, which a write held across a reconnect of its own would
# pass; then a connect of the cut host refused. It logs the times: the
# converge, the connection gone after it, and, counted by the cut host's
# clock from just before the converge, the end of its failed write and its
# controller gone; and the kept host's writes across the cut and the longest
# of them.
smoke_cut() { # cn ssid req nqn hv hostnqn list label [kv keepnqn]
	local cn=$1 ss=$2 req=$3 nqn=$4 hv=$5 hnqn=$6 list=$7 label=$8
	local kv=${9:-0} knqn=${10:-} conns kconn got mark ta gone line fail ctrl
	local kept0="" kept1="" longest=""
	conns=$(helper "$cn" "nvmet_conns '$nqn'") ||
		die "$label: listing cn$cn's nvmet connections of $nqn failed"
	got=$(conn_of "$conns" "$hnqn")
	case "$got" in
	none | many)
		die "$label: before the cut cn$cn lists $got nvmet connection of" \
			"$hnqn to $nqn: ${conns//$'\n'/; }"
		;;
	esac
	if [ "$kv" -ne 0 ]; then
		kconn=$(conn_of "$conns" "$knqn")
		case "$kconn" in
		none | many)
			die "$label: before the cut cn$cn lists $kconn nvmet connection" \
				"of $knqn to $nqn: ${conns//$'\n'/; }"
			;;
		esac
	fi
	# A writer is an instrument only once it is seen to write
	# (wait_writer's reason).
	helper "$hv" "hostw_wait_more 2 20" >/dev/null ||
		die "$label: the writer of $hnqn on vm$hv does not write"
	if [ "$kv" -ne 0 ]; then
		kept0=$(helper "$kv" "hostw_wait_more 2 20") ||
			die "$label: the writer of $knqn on vm$kv does not write"
	fi
	mark="dnv-cn-it $TRACE $(date +%s%N)"
	helper "$cn" "kmsg_mark '$mark'"
	ta=$(helper "$hv" now)
	req_set "$req" ".nqn_to_subsystem[\"$nqn\"].allowed_hosts = $list"
	cut_converge "$cn" "$req" "$ss" "$hnqn" "$label" "$((kv != 0))"
	gone=$(helper "$cn" "wait_nvmet_conn_gone '$nqn' '$hnqn' $CUT_GONE_SECS") ||
		die "$label: cn$cn's nvmet connection of $hnqn to $nqn did not go"
	if [ "$kv" -ne 0 ]; then
		conns=$(helper "$cn" "nvmet_conns '$nqn'") ||
			die "$label: listing cn$cn's nvmet connections of $nqn failed"
		assert_eq "$(conn_of "$conns" "$knqn")" "$kconn" \
			"$label: the nvmet connection of $knqn, which stays on the list"
	fi
	line=$(helper "$hv" "hostw_wait_failed $CUT_FAIL_SECS") ||
		die "$label: no synced write of $hnqn on vm$hv failed within" \
			"${CUT_FAIL_SECS}s of the cut"
	fail=$(printf '%s\n' "$line" | awk -v t="$ta" '{ printf "%.2f", $2 - t }')
	awk -v f="$fail" 'BEGIN { exit !(f > 0) }' ||
		die "$label: the write of $hnqn that failed ended before the" \
			"converge began: $line"
	ctrl=$(helper "$hv" "wait_path_gone '$nqn' '${IP[$cn]}' $CUT_FAIL_SECS") ||
		die "$label: vm$hv still holds its controller of $nqn"
	ctrl=$(secs_between "$ctrl" "$ta")
	# The positive half of the controller gone, which path_field also reads
	# for a listing that failed: nvmet refused the host's own reconnect.
	assert_eq "$(helper "$cn" "kmsg_refused '$mark' '$hnqn' '$nqn'")" yes \
		"$label: nvmet refused the reconnect of $hnqn by admission"
	if [ "$kv" -ne 0 ]; then
		kept1=$(helper "$kv" "hostw_wait_more 3 20") ||
			die "$label: the writes of $knqn on vm$kv did not go on"
		longest=$(helper "$kv" hostw_longest) ||
			die "$label: reading the writes of $knqn on vm$kv failed"
		awk -v d="${longest%% *}" -v b="$CUT_KEEP_SECS" \
			'BEGIN { exit !(d < b) }' ||
			die "$label: a write of $knqn, which stays on the list, took" \
				"${longest%% *} s (started at ${longest#* } by vm$kv's" \
				"clock), as long as a reconnect of its own would hold it"
		assert_eq "$(host_state "$kv" "$nqn" "$cn")" live \
			"$label: the path of $knqn"
	fi
	log "  $label: the converge took $CUT_MS ms (code $CUT_CODE), and" \
		"$hnqn's nvmet connection was gone ${gone} s after it; from just" \
		"before it, by vm$hv's clock, $hnqn's first failed write ended at" \
		"${fail} s and its controller was gone at ${ctrl} s"
	if [ "$kv" -ne 0 ]; then
		log "  $label: $knqn's writer went from '$kept0' to '$kept1' across" \
			"the cut, its longest write ${longest%% *} s"
	fi
	helper_ok "$hv" hostw_stop >/dev/null
	HOSTW_VMS[hv]=0
	host_refused "$hv" "$cn" "$nqn" "$label" "$hnqn"
}

case_smoke() {
	CASE=smoke
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	# hv2, the second host of the cut stages, is the CN's own VM.
	local sp=0x3a1 cntlr=0x1 cn=1 dn=1 hv=2 hv2=1 slot=0
	local nqn="$NQN_IT_PREFIX:s:vol1"
	local uuid=11111111-1111-4111-8111-111111111111
	local req="$WORK/req-smoke-cn1.json"
	local out dev want want2 got cntlrrev name
	diag_cntlr "$cn" "$sp" "$cntlr"

	stage dn "DN1 exports the meta and data sides of the S-shaped SP"
	dn_pointers "$dn" "$sp:$S_MLEG:$S_MSIDE" "$sp:$S_DLEG:$S_DSIDE"
	dn_side "$dn" "$sp" "$S_MLEG" "$S_MSIDE" 1 "$NONE_MGRP_ZERO_BYTES" \
		"${CNID[$cn]}"
	dn_side "$dn" "$sp" "$S_DLEG" "$S_DSIDE" 2 "$NONE_DGRP_ZERO_BYTES" \
		"${CNID[$cn]}"

	stage cn "SyncupCn introduces the pointer, SyncupCntlr builds the stack"
	bump_cn_sync "$cn"
	out=$(cnctl "$cn" syncup-cn --revision "${CNREV[$cn]}" --cntlr "$sp:$cntlr")
	assert_cn_info_ok "$out" "smoke syncup-cn"
	req_none "$req" "$cn" "$dn" "$sp" "$cntlr" "$slot" "$nqn" "$uuid" false
	# The subsystem is built with an empty allowed_hosts first: it admits no
	# host until the grant stage below (cnagent.md CN16).
	req_set "$req" ".nqn_to_subsystem[\"$nqn\"].allowed_hosts = []"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_leg_pending "$out" "$S_MLEG" smoke
	assert_leg_pending "$out" "$S_DLEG" smoke
	assert_map_ok "$out" grp_id_to_md_raid "$S_MGRP" smoke
	assert_map_ok "$out" grp_id_to_md_raid "$S_DGRP" smoke
	assert_map_ok "$out" slice_id_to_meta "$S_SLICE" smoke
	assert_map_ok "$out" slice_id_to_data "$S_SLICE" smoke
	assert_map_ok "$out" slice_id_to_dm_pool "$S_SLICE" smoke
	assert_map_ok "$out" td_id_to_raid0 "$S_TD" smoke
	assert_map_ok "$out" td_id_to_dm_error "$S_TD" smoke
	assert_thin_ok "$out" "$S_TD" "$S_SLICE" smoke
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" smoke
	assert_map_ok "$out" ns_id_to_dm_linear "$S_NS" smoke
	assert_map_ok "$out" ss_id_to_subsystem "$S_SS" smoke
	# The kind-c9 leg wrappers and the kind-ca RedundNone group devices are the
	# two dm layers the reply names only indirectly.
	for name in "$(cn_dm_name c9 "$cn" "$sp" "$S_MLEG")" \
		"$(cn_dm_name c9 "$cn" "$sp" "$S_DLEG")" \
		"$(cn_dm_name ca "$cn" "$sp" "$S_MGRP")" \
		"$(cn_dm_name ca "$cn" "$sp" "$S_DGRP")"; do
		assert_eq "$(helper "$cn" "dm_state $name")" live "smoke $name"
	done

	stage closed "an empty allowed_hosts admits no host"
	# The host links are the subsystem's only admission gate (cnagent.md
	# CN16): the attribute is 0 and nothing is linked. The attribute read and
	# the port link keep the empty listing honest, since allowed_hosts prints
	# nothing for a subsystem that is not there either.
	assert_eq "$(helper "$cn" "ss_attr '$nqn' attr_allow_any_host")" 0 \
		"smoke closed $nqn attr_allow_any_host"
	assert_eq "$(helper "$cn" "allowed_hosts '$nqn'")" "" \
		"smoke closed $nqn allowed_hosts"
	assert_eq "$(helper "$cn" "port_linked '$nqn'")" linked \
		"smoke closed $nqn is on the port"
	# A read made after the converge reads the subsystem with no host link
	# as converged.
	converge_check "$cn" "$sp" "$cntlr" "$cntlrrev"
	host_refused "$hv" "$cn" "$nqn" "smoke closed"

	stage grant "the emulated host is granted"
	req_set "$req" ".nqn_to_subsystem[\"$nqn\"].allowed_hosts = [\"$HOST_NQN\"]"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_map_ok "$out" ss_id_to_subsystem "$S_SS" "smoke grant"
	assert_eq "$(helper "$cn" "ss_attr '$nqn' attr_allow_any_host")" 0 \
		"smoke $nqn attr_allow_any_host"
	assert_eq "$(helper "$cn" "allowed_hosts '$nqn'")" "$HOST_NQN" \
		"smoke $nqn allowed_hosts"

	stage host "the host connects and the path goes live/optimized"
	host_connect "$hv" "$cn" "$nqn"
	dev=$(host_dev "$uuid")
	helper "$hv" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv"
	assert_eq "$(host_state "$hv" "$nqn" "$cn")" live "smoke path state"
	host_wait_ana "$hv" "$nqn" "$cn" optimized 20
	# Both agents cap each subsystem they link at $QID_MAX IO queues, below
	# the VMs' CPU count, so the host's path and the CN's leg paths each
	# hold that many plus the admin queue (dnagent.md SH32).
	assert_eq "$(helper "$hv" "queue_count '$nqn' '${IP[$cn]}'")" \
		"$((QID_MAX + 1))" "smoke: the host path's queues"
	assert_eq "$(helper "$cn" leg_queue_counts)" "$((QID_MAX + 1))" \
		"smoke: the leg paths' queues"

	stage io "4 MiB round trip: host -> CN thin/raid0 stack -> DN side"
	make_pattern "$hv" "$WORK/pattern-smoke.bin" 4
	want=$(sha_range "$hv" "$WORK/pattern-smoke.bin" 4)
	write_range "$hv" "$WORK/pattern-smoke.bin" "$dev" 4
	drop_caches "$hv"
	got=$(sha_range "$hv" "$dev" 4)
	assert_eq "$got" "$want" "smoke readback sha256"

	stage check "converge check round and the pool status format"
	converge_check "$cn" "$sp" "$cntlr" "$cntlrrev"
	# The info read answers from the observation converge_check's fresh
	# round took, or a later one.
	out=$(cnctl "$cn" get-cntlr-info --sp "$sp" --cntlr "$cntlr")
	got=$(jq_of "$out" \
		".cntlr_info.slice_id_to_dm_pool[\"$(d16 "$S_SLICE")\"].details // \"\"")
	# The thin-pool auto-grow (dnv-worker.md AR6) parses
	# metadata and data used/total out of this raw
	# `dmsetup status` line.
	printf '%s\n' "$got" |
		grep -qE 'thin-pool .*[0-9]+/[0-9]+[[:space:]]+[0-9]+/[0-9]+' ||
		die "smoke pool details is not a thin-pool status line: $got"

	# A read names what differs (cnagent.md CN30): the td's raid0
	# suspended by hand serves no IO, so a check round's read answers the
	# leftover code naming it, and the SyncupCntlr sent again resumes it.
	stage differs "a read names a raid0 suspended by hand, and the syncup sent again resumes it"
	name=$(cn_dm_name c4 "$cn" "$sp" "$S_TD")
	sshv "$cn" "dmsetup suspend $name"
	got=$(check_verdict "$cn" "$sp" "$cntlr" "$cntlrrev")
	case $got in
	"4 "*"$name: differs: suspended"*) ;;
	*) die "differs: the read's verdict does not name $name: $got" ;;
	esac
	resync_until_clean "$cn" "$sp" "$cntlr" "$cntlrrev" "$req" 30 \
		"differs: the syncup sent again"
	assert_eq "$(helper "$cn" "dm_state $name")" live \
		"differs: $name resumed by the syncup sent again"

	stage hostb "a second host, on the CN's own VM under a host NQN of its own, is granted beside the first and writes"
	req_set "$req" ".nqn_to_subsystem[\"$nqn\"].allowed_hosts = [\"$HOST_NQN\", \"$HOST2_NQN\"]"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_map_ok "$out" ss_id_to_subsystem "$S_SS" "smoke hostb"
	got=$(helper "$cn" "allowed_hosts '$nqn'" | paste -sd' ' -)
	assert_eq "$got" "$HOST_NQN $HOST2_NQN" "smoke hostb $nqn allowed_hosts"
	host_connect "$hv2" "$cn" "$nqn" "$HOST2_NQN"
	helper "$hv2" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv2"
	assert_eq "$(host_state "$hv2" "$nqn" "$cn")" live \
		"smoke hostb: the second host's path state"
	host_wait_ana "$hv2" "$nqn" "$cn" optimized 20
	make_pattern "$hv2" "$WORK/pattern-smoke2.bin" 4
	want2=$(sha_range "$hv2" "$WORK/pattern-smoke2.bin" 4)
	write_range "$hv2" "$WORK/pattern-smoke2.bin" "$dev" 4 16
	drop_caches "$hv2"
	assert_eq "$(sha_range "$hv2" "$dev" 4 16)" "$want2" \
		"smoke hostb: the second host's readback"
	converge_check "$cn" "$sp" "$cntlr" "$cntlrrev"

	# nvmet checks the list only at a connect, so a host taken off it keeps
	# its controller until the cn agent cuts its nvmet connection, which
	# makes nvmet end it; the host's reconnect is then refused by admission
	# (cnagent.md CN33). Two hosts on two VMs, as one VM joins its
	# connections to one subsystem into one device: the first host's IO
	# fails while the second's goes on.
	stage cut "the host taken off the list loses its nvmet connection, its writes fail and its reconnect is refused, while the host left on it writes on (CN33)"
	HOSTW_VMS[hv]=1
	assert_eq "$(helper "$hv" "hostw_start '$dev' 24")" started \
		"smoke cut: the first host's writer"
	HOSTW_VMS[hv2]=1
	assert_eq "$(helper "$hv2" "hostw_start '$dev' 32")" started \
		"smoke cut: the second host's writer"
	smoke_cut "$cn" "$S_SS" "$req" "$nqn" "$hv" "$HOST_NQN" \
		"[\"$HOST2_NQN\"]" "smoke cut" "$hv2" "$HOST2_NQN"
	cntlrrev=${CNREV[$cn]}
	assert_eq "$(helper "$cn" "allowed_hosts '$nqn'")" "$HOST2_NQN" \
		"smoke cut $nqn allowed_hosts"
	drop_caches "$hv2"
	assert_eq "$(sha_range "$hv2" "$dev" 4 16)" "$want2" \
		"smoke cut: the second host's data after the cut"
	resync_until_clean "$cn" "$sp" "$cntlr" "$cntlrrev" "$req" 30 \
		"smoke cut: the round after the cut"
	converge_check "$cn" "$sp" "$cntlr" "$cntlrrev"

	stage revoke "the last host taken off the list is cut too, and the emptied list admits no host (CN16, CN33)"
	smoke_cut "$cn" "$S_SS" "$req" "$nqn" "$hv2" "$HOST2_NQN" "[]" \
		"smoke revoke"
	cntlrrev=${CNREV[$cn]}
	assert_eq "$(helper "$cn" "ss_attr '$nqn' attr_allow_any_host")" 0 \
		"smoke revoke $nqn attr_allow_any_host"
	assert_eq "$(helper "$cn" "allowed_hosts '$nqn'")" "" \
		"smoke revoke $nqn allowed_hosts"
	got=$(helper "$cn" "nvmet_conns '$nqn'") ||
		die "smoke revoke: listing cn$cn's nvmet connections of $nqn failed"
	assert_eq "$got" "" "smoke revoke: the nvmet connections of $nqn"
	resync_until_clean "$cn" "$sp" "$cntlr" "$cntlrrev" "$req" 30 \
		"smoke revoke: the round after the cut"
	converge_check "$cn" "$sp" "$cntlr" "$cntlrrev"
	host_refused "$hv" "$cn" "$nqn" "smoke revoke"

	stage orphans "subsystems made by hand: the cntlr's reads through the grace read none of them (CN21)"
	# Four nvmet subsystems made by hand on the CN, as an operator's own
	# exports or a cut-off converge's leftovers are: one with a namespace
	# over a device that is no ns-dev, foreign whatever its age; one with no
	# namespace and the kernel's default model, and one with dnv's model and
	# a namespace whose device was never written, neither with a host or a
	# port link, which the node-level sweep removes once older than the
	# grace; and one with no namespace and the kernel's default model but an
	# allowed host, which it leaves alone. A cntlr's read reads none of them,
	# so the cntlr's reads through the grace leave their directories' times
	# where they were, and the node's own read while they are young names
	# none of them.
	local fdev="$NQN_IT_PREFIX:foreign-dev" fempty="$NQN_IT_PREFIX:foreign-empty"
	local fhost="$NQN_IT_PREFIX:foreign-host" funset="$NQN_IT_PREFIX:unset-dev"
	local ophost="$NQN_IT_PREFIX:operator-host" details t0e t0u age
	assert_eq "$(helper "$cn" "foreign_subsys_add '$fdev' /dev/dnv-it-no-ns-dev")" \
		added "smoke: making $fdev by hand"
	assert_eq "$(helper "$cn" "foreign_subsys_add '$fempty'")" added \
		"smoke: making $fempty by hand"
	assert_eq "$(helper "$cn" "foreign_subsys_add '$fhost'")" added \
		"smoke: making $fhost by hand"
	assert_eq "$(helper "$cn" "host_link_add '$fhost' '$ophost'")" linked \
		"smoke: admitting a host to $fhost"
	assert_eq "$(helper "$cn" "unset_subsys_add '$funset'")" added \
		"smoke: making $funset by hand"
	assert_eq "$(helper "$cn" "ns_attr '$funset' 1 device_path")" '(null)' \
		"smoke: a device_path never written"
	# A second past the last write, so a lookup that moved a directory's time
	# would show in whole seconds.
	sleep 2
	t0e=$(helper "$cn" "subsys_mtime '$fempty'")
	t0u=$(helper "$cn" "subsys_mtime '$funset'")
	out=$(cnctl "$cn" check-cn --fresh --revision "${CNSYNC[$cn]}" --show-info)
	assert_cn_info_ok "$out" "smoke: the node's read while they are young"
	while :; do
		age=$(helper "$cn" "subsys_age '$fempty'") ||
			die "smoke: reading the age of $fempty failed"
		[ "$age" -le $((CN_ORPHAN_GRACE + 1)) ] || break
		out=$(cnctl "$cn" check-cntlr --fresh --revision "$cntlrrev" \
			--sp "$sp" --cntlr "$cntlr")
		sleep 2
	done
	age=$(helper "$cn" "subsys_age '$funset'") ||
		die "smoke: reading the age of $funset failed"
	[ "$age" -gt "$CN_ORPHAN_GRACE" ] ||
		die "smoke: $funset is ${age}s old after the grace of $fempty"
	assert_eq "$(helper "$cn" "subsys_mtime '$fempty'")" "$t0e" \
		"smoke: the time of $fempty after the cntlr's reads"
	assert_eq "$(helper "$cn" "subsys_mtime '$funset'")" "$t0u" \
		"smoke: the time of $funset after the cntlr's reads"

	stage orphans_old "past the grace the node's read names the empty two and a linked one with dnv's model, and the SyncupCn it brings removes them"
	# A fifth subsystem, what a deletion leaves once its namespaces have
	# gone: dnv's model and an allowed host, made just now. A linked one is
	# judged by its model with no age, so it goes at once, although the
	# node's read that names it reads its model and so makes it young again.
	local fdnv="$NQN_IT_PREFIX:deleted-dnv"
	assert_eq "$(helper "$cn" "dnv_subsys_add '$fdnv'")" added \
		"smoke: making $fdnv by hand"
	assert_eq "$(helper "$cn" "host_link_add '$fdnv' '$ophost'")" linked \
		"smoke: admitting a host to $fdnv"
	out=$(cnctl "$cn" check-cn --fresh --revision "${CNSYNC[$cn]}" \
		--expect-code 4)
	details=$(jq_of "$out" '.agent_reply.details // ""')
	for name in "$fempty" "$funset" "$fdnv"; do
		case "$details" in
		*"$name"*) ;;
		*) die "smoke: the node's read past the grace names no $name: $details" ;;
		esac
	done
	for name in "$fdev" "$fhost"; do
		case "$details" in
		*"$name"*) die "smoke: the node's read names $name: $details" ;;
		esac
	done
	cn_resync_until_clean "$cn" 30 --cntlr "$sp:$cntlr"
	assert_eq "$(helper "$cn" "subsys_present '$fempty'")" no \
		"smoke: the node sweep removed $fempty"
	assert_eq "$(helper "$cn" "subsys_present '$funset'")" no \
		"smoke: the node sweep removed $funset"
	assert_eq "$(helper "$cn" "subsys_present '$fdnv'")" no \
		"smoke: the node sweep removed $fdnv"
	assert_eq "$(helper "$cn" "subsys_present '$fhost'")" yes \
		"smoke: the node sweep left $fhost alone"
	assert_eq "$(helper "$cn" "ns_attr '$fdev' 1 device_path")" \
		/dev/dnv-it-no-ns-dev "smoke: the node sweep left $fdev alone"

	stage handconn "a connection made by hand with the CN's host NQN goes, another host NQN's stays (CN21)"
	# A subsystem made by hand on vm$hv, which is no transfer of this
	# cluster, connected from the CN twice: once with the cn agent's own
	# host NQN, as a clone build would, and once with another, as a host
	# stack on the same machine would. No request names it and no dm-clone
	# maps it, so the node's read names it, and the SyncupCn that brings
	# disconnects the CN's controller of it by its device; the other stays.
	local hand="$NQN_IT_PREFIX:hand-src" cnhost otherhost hid
	cnhost=$(cn_host_nqn "$CLUSTER" "${CNID[$cn]}")
	otherhost="$NQN_IT_PREFIX:hand-host"
	helper "$hv" "hand_src_add '$hand'" >/dev/null ||
		die "smoke: making $hand by hand on vm$hv failed"
	hid=$(host_id "$cnhost")
	sshv "$cn" "nvme connect -t tcp -a ${IP[$hv]} -s $TR_SVC_ID -n '$hand' --hostnqn '$cnhost' --hostid '$hid'" ||
		die "smoke: connecting $hand with $cnhost failed"
	hid=$(host_id "$otherhost")
	sshv "$cn" "nvme connect -t tcp -a ${IP[$hv]} -s $TR_SVC_ID -n '$hand' --hostnqn '$otherhost' --hostid '$hid' --duplicate-connect" ||
		die "smoke: connecting $hand with $otherhost failed"
	got=$(helper "$cn" "ctrl_hostnqns '$hand'") ||
		die "smoke: reading the controllers of $hand failed"
	got=$(printf '%s\n' "$got" | paste -sd' ' -)
	want=$(printf '%s\n' "$cnhost" "$otherhost" | LC_ALL=C sort |
		paste -sd' ' -)
	assert_eq "$got" "$want" "smoke: the controllers of $hand"
	out=$(cnctl "$cn" check-cn --fresh --revision "${CNSYNC[$cn]}" \
		--expect-code 4)
	details=$(jq_of "$out" '.agent_reply.details // ""')
	case "$details" in
	*"nvme:$hand"*) ;;
	*) die "smoke: the node's read names no nvme:$hand: $details" ;;
	esac
	cn_resync_until_clean "$cn" 60 --cntlr "$sp:$cntlr"
	got=$(helper "$cn" "ctrl_hostnqns '$hand'") ||
		die "smoke: reading the controllers of $hand failed"
	assert_eq "$got" "$otherhost" \
		"smoke: the controller the other host NQN opened stays"
	sshv_ok "$cn" "nvme disconnect -n '$hand' || true"
	helper_ok "$hv" "hand_src_drop '$hand'"

	stage undecodable "a namespace that left a claimed subsystem whose NQN decodes to nothing goes (CN21)"
	# A subsystem whose NQN carries dnv's prefix and decodes to nothing,
	# which the request names, so it is the pool's: the namespace the
	# request drops from it goes. Once the request no longer names it, the
	# sweep leaves it alone (cnagent.md, Known limits), and the stage removes
	# it by hand.
	local und td2=0x31 ss2=0x32 ns2=0x33
	local uuid2=22222222-2222-4222-8222-222222222222
	und="$NQN_PREFIX:9:$(hex16 1)"
	req_set "$req" ".td_list += [$(req_td "$td2" 2 0)]"
	req_set "$req" ".nqn_to_subsystem[\"$und\"] = $(req_subsys "$ss2" \
		"[\"$HOST_NQN\"]" "$(req_ns "$ns2" 1 "$td2" "$uuid2" false)")"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_map_ok "$out" ns_id_to_namespace "$ns2" "smoke undecodable"
	assert_eq "$(helper "$cn" "ns_attr '$und' 1 device_path")" \
		"/dev/mapper/$(cn_dm_name c6 "$cn" "$sp" "$ns2")" \
		"smoke: the namespace of $und over its ns-dev"
	req_set "$req" ".nqn_to_subsystem[\"$und\"].ns_list = []"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_eq "$(helper "$cn" "ns_attr '$und' 1 device_path")" MISSING \
		"smoke: the sweep removed the namespace that left $und"
	assert_eq "$(helper "$cn" "subsys_present '$und'")" yes \
		"smoke: $und stays while the request names it"
	req_set "$req" "del(.nqn_to_subsystem[\"$und\"])
		| .td_list |= map(select(.td_id != \"$(d16 "$td2")\"))"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_eq "$(helper "$cn" "subsys_present '$und'")" yes \
		"smoke: unclaimed, $und is left alone"
	helper_ok "$cn" "drop_subsys_glob '$und'"
	converge_check "$cn" "$sp" "$cntlr" "$cntlrrev"

	stage teardown "empty cntlr list, then empty side list"
	cn_drop "$cn"
	dn_drop "$dn"
	assert_eq "$(helper "$cn" "ns_attr '$fdev' 1 device_path")" \
		/dev/dnv-it-no-ns-dev "smoke: the node sweep left $fdev alone"
	assert_eq "$(helper "$cn" "ss_attr '$fhost' attr_model")" Linux \
		"smoke: the node sweep left $fhost alone"
	helper_ok "$cn" "drop_subsys_glob '$fdev'"
	helper_ok "$cn" "drop_subsys_glob '$fhost'"
	helper_ok "$cn" "host_link_drop '$ophost'"
	got=$(helper "$cn" "cn_residue $(hex16 "${CNID[$cn]}")")
	[ -z "$got" ] || die "smoke: vm$cn still holds cn objects: $got"
	out=$(cnctl "$cn" check-cn --fresh --revision "${CNSYNC[$cn]}")
	assert_cn_info_ok "$out" "smoke base state after teardown"
	assert_no_residue "$sp"
	sshv_ok "$hv" "rm -f $WORK/pattern-smoke.bin"
	sshv_ok "$hv2" "rm -f $WORK/pattern-smoke2.bin"
}

# ---------------------------------------------------------------------------
# Case A — redund (cnagent_integtest.md, Cases): the md refusal, raid1,
# failover, dead leg, readonly, late flip
# ---------------------------------------------------------------------------

# mdr_members prints the member list mdr_held reports for an array holding
# exactly these loop devices: their dev-* names, sorted, comma-joined.
mdr_members() { printf 'dev-%s\n' "${@#/dev/}" | LC_ALL=C sort | paste -sd, -; }

# mdr_rc reads the status line mdr_run ends its output with.
mdr_rc() { printf '%s\n' "$1" | sed -n 's/^rc=//p' | tail -1; }

# mdr_wait_held polls one VM's mdr_held every half second until its reading
# matches the glob <want> ("" waits for no array at all) or <secs> pass, and
# prints the last reading. It returns 0 on a match, 1 when the time runs out,
# and 2, printing which read it was, when a read does not answer: a read that
# did not answer is never "no array". Its callers read it through $( ), where
# a die would end only that subshell, so it returns a status and mdr_held_ok
# dies in the caller's shell.
mdr_wait_held() { # vm want secs loop…
	local vm=$1 want=$2 deadline=$((SECONDS + $3)) got
	shift 3
	while :; do
		got=$(helper "$vm" "mdr_held $*") || {
			printf 'the md reads of vm%s did not answer for %s\n' "$vm" "$*"
			return 2
		}
		# shellcheck disable=SC2053 # want is a glob on purpose
		if [[ $got == $want ]]; then
			printf '%s\n' "$got"
			return 0
		fi
		if [ "$SECONDS" -ge "$deadline" ]; then
			printf '%s\n' "$got"
			return 1
		fi
		sleep 0.5
	done
}

# mdr_held_ok <status> <output> <label> — dies with <label>, what the stage
# waited for, unless mdr_wait_held returned 0: with the last reading when the
# time ran out, and with the read that did not answer when one did not.
mdr_held_ok() {
	case "$1" in
	0) ;;
	1) die "$3: the reading is still '$2'" ;;
	*) die "$3: $2" ;;
	esac
}

# mdr_field <examine output> <name> — one value of mdr_examine's output:
# MD_NAME, MD_EVENTS or MD_UUID from the export half, or "Array State" or
# "State" from the human-readable half, its first word.
mdr_field() {
	case "$2" in
	MD_*) printf '%s\n' "$1" | sed -n "s/^$2=//p" | head -1 ;;
	*) printf '%s\n' "$1" | awk -F' : ' -v k="$2" '
		{ key = $1; sub(/^ +/, "", key) }
		key == k { split($2, w, " "); print w[1]; exit }' ;;
	esac
}

# redund_md_refusal is redund's md-refusal stage, run before redund builds
# its pool: it pins the refusal the cross-leg half of failover safety rests
# on (architecture.md, [D16]), with no agent and no NVMe-oF path. On vm1 it
# builds a clean two-leg array over two loop devices with the agent's create
# and stop commands, in the geometry of redund's meta group: the bitmap
# chunk, the data offset and one extent per leg. The array takes the array
# name and the node path vm1's cn agent gives the first meta group of pool
# 0x401, a pool no case builds: the name is a dnv one, which the md udev mask
# matches, so udev never assembles the array, and a residue report naming the
# pool names this stage. Started from one leg with the agent's assemble
# command, mdadm must refuse, since that leg's superblock still counts a
# clean full array: in its own words for the gate, with the leg's superblock
# left as it was and no array left holding a leg. Started from both, the
# array must run clean with both members in sync. Each label starts with the
# step it checks: build, lone, both or teardown.
redund_md_refusal() {
	local vm=1 sp=0x401 names dev name legs leg0 leg1 out got rc pre post
	local ex0 ex1 md st running
	local chunk=$((BM_CHUNK_BLOCKS * BLOCK_SIZE / 1024))
	local off=$((RAID1_META_BLOCKS * BLOCK_SIZE / 1024))
	local mib=$((EXTENT_SIZE / 1048576))

	stage mdrefuse "md refuses one clean leg and starts both (architecture.md, [D16])"
	names=$(cnctl "$vm" md-name --sp "$sp" --slice-idx 0 --grp-idx 0 --meta)
	dev=$(jq_of "$names" .dev_path)
	name=$(jq_of "$names" .array_name)
	legs=$(helper "$vm" "mdr_legs $mib") || die "build: the two loop devices"
	leg0=$(printf '%s\n' "$legs" | sed -n 1p)
	leg1=$(printf '%s\n' "$legs" | sed -n 2p)
	case "$leg0 $leg1" in
	/dev/loop*" "/dev/loop*) ;;
	*) die "build: mdr_legs printed '$legs', want two loop devices" ;;
	esac
	# The positive control of the teardown's "no loop device left".
	got=$(helper "$vm" mdr_loops) || die "build: losetup -a did not answer"
	assert_eq "$got" "$(printf '%s\n' "$leg0" "$leg1" | LC_ALL=C sort)" \
		"build: the stage's loop devices"
	out=$(helper "$vm" "mdr_run $(md_create_args "$dev" "$name" "$chunk" \
		"$off" "$leg0" "$leg1")")
	assert_eq "$(mdr_rc "$out")" 0 "build: mdadm --create ($out)"
	helper "$vm" "wait_dev '$dev' 20" >/dev/null ||
		die "build: no md node $dev on vm$vm"
	# The positive control of every "no array" reading below: the same reads
	# see this array while it runs, by its holder links, its member
	# directories and its /proc/mdstat line, its array_state exactly clean.
	running="md* clean holder,mdstat,member $(mdr_members "$leg0" "$leg1")"
	rc=0
	got=$(mdr_wait_held "$vm" "$running" 10 "$leg0" "$leg1") || rc=$?
	mdr_held_ok "$rc" "$got" \
		"build: vm$vm's md reads show the running array by all three routes"
	out=$(helper "$vm" "mdr_run --stop '$dev'")
	assert_eq "$(mdr_rc "$out")" 0 "build: mdadm --stop ($out)"
	rc=0
	got=$(mdr_wait_held "$vm" "" 10 "$leg0" "$leg1") || rc=$?
	mdr_held_ok "$rc" "$got" "build: no array holds a leg after the stop"
	# The premise: each leg's superblock carries the dnv name the md udev
	# mask matches, in either form, and records a clean array of both legs
	# at one event count.
	ex0=$(helper "$vm" "mdr_examine $leg0") || die "build: examine $leg0"
	ex1=$(helper "$vm" "mdr_examine $leg1") || die "build: examine $leg1"
	for got in "$ex0" "$ex1"; do
		case "$(mdr_field "$got" MD_NAME)" in
		"$name" | *":$name") ;;
		*) die "build: a leg's superblock name is" \
			"'$(mdr_field "$got" MD_NAME)', want $name or <homehost>:$name" ;;
		esac
		assert_eq "$(mdr_field "$got" "Array State")" AA \
			"build: a leg's array state"
		assert_eq "$(mdr_field "$got" State)" clean "build: a leg's state"
	done
	assert_eq "$(mdr_field "$ex0" MD_EVENTS)" "$(mdr_field "$ex1" MD_EVENTS)" \
		"build: the two legs' event counts"
	assert_eq "$(mdr_field "$ex0" MD_UUID)" "$(mdr_field "$ex1" MD_UUID)" \
		"build: the two legs' array uuid"

	pre=$ex0
	out=$(helper "$vm" "mdr_run $(md_assemble_args "$dev" "$name" "$leg0")")
	assert_eq "$(mdr_rc "$out")" 1 "lone: mdadm --assemble from one leg ($out)"
	# The refusal by its cause, mdadm's own words for the gate, not by the
	# status alone: a wrong name or a busy leg also exits 1.
	case "$out" in
	*"need all 2 to start it"*"use --run to insist"*) ;;
	*) die "lone: mdadm did not refuse for the gate: $out" ;;
	esac
	rc=0
	got=$(mdr_wait_held "$vm" "" 10 "$leg0" "$leg1") || rc=$?
	mdr_held_ok "$rc" "$got" "lone: no array holds a leg after the refused start"
	post=$(helper "$vm" "mdr_examine $leg0") || die "lone: examine $leg0"
	assert_eq "$post" "$pre" "lone: the refused start changed the leg's superblock"

	out=$(helper "$vm" "mdr_run $(md_assemble_args "$dev" "$name" \
		"$leg0" "$leg1")")
	assert_eq "$(mdr_rc "$out")" 0 "both: mdadm --assemble from both legs ($out)"
	helper "$vm" "wait_dev '$dev' 20" >/dev/null ||
		die "both: no md node $dev on vm$vm"
	rc=0
	got=$(mdr_wait_held "$vm" "$running" 10 "$leg0" "$leg1") || rc=$?
	mdr_held_ok "$rc" "$got" "both: the array runs clean on both legs"
	md=${got%% *}
	st=$(helper "$vm" "mdr_md $md") || die "both: the md attributes of $md"
	case "$st" in
	*" degraded=0 sync_action=idle members=dev-"*":in_sync"*";dev-"*":in_sync"*) ;;
	*) die "both: $md reads '$st', want degraded 0, idle, both members in_sync" ;;
	esac

	# The survivor of a member md has failed starts alone: md writes the
	# death into the members that stay when it fails a member, as the
	# primary's early fail makes it do on an idle array (cnagent.md CN12,
	# The early fail), and the failed member's own superblock, which md no
	# longer writes, still counts both, so it alone is still refused.
	out=$(helper "$vm" "mdr_run '$dev' --fail '$leg1'")
	assert_eq "$(mdr_rc "$out")" 0 "survivor: mdadm --fail of one leg ($out)"
	out=$(helper "$vm" "mdr_run --stop '$dev'")
	assert_eq "$(mdr_rc "$out")" 0 "survivor: mdadm --stop ($out)"
	rc=0
	got=$(mdr_wait_held "$vm" "" 10 "$leg0" "$leg1") || rc=$?
	mdr_held_ok "$rc" "$got" "survivor: no array holds a leg after the stop"
	ex0=$(helper "$vm" "mdr_examine $leg0") || die "survivor: examine $leg0"
	ex1=$(helper "$vm" "mdr_examine $leg1") || die "survivor: examine $leg1"
	assert_eq "$(mdr_field "$ex0" "Array State")" "A." \
		"survivor: the survivor's superblock records the death"
	assert_eq "$(mdr_field "$ex1" "Array State")" AA \
		"survivor: the failed leg's superblock still counts both"
	out=$(helper "$vm" "mdr_run $(md_assemble_args "$dev" "$name" "$leg1")")
	assert_eq "$(mdr_rc "$out")" 1 \
		"survivor: mdadm --assemble from the failed leg alone ($out)"
	rc=0
	got=$(mdr_wait_held "$vm" "" 10 "$leg0" "$leg1") || rc=$?
	mdr_held_ok "$rc" "$got" \
		"survivor: no array holds a leg after the failed leg's refused start"
	out=$(helper "$vm" "mdr_run $(md_assemble_args "$dev" "$name" "$leg0")")
	assert_eq "$(mdr_rc "$out")" 0 \
		"survivor: mdadm --assemble from the survivor alone ($out)"
	helper "$vm" "wait_dev '$dev' 20" >/dev/null ||
		die "survivor: no md node $dev on vm$vm"
	rc=0
	got=$(mdr_wait_held "$vm" "md* clean holder,mdstat,member $(mdr_members \
		"$leg0")" 10 "$leg0" "$leg1") || rc=$?
	mdr_held_ok "$rc" "$got" "survivor: the array runs on the survivor alone"
	md=${got%% *}
	st=$(helper "$vm" "mdr_md $md") || die "survivor: the md attributes of $md"
	case "$st" in
	*" degraded=1 "*"members=dev-"*":in_sync"*) ;;
	*) die "survivor: $md reads '$st', want degraded 1, the survivor in_sync" ;;
	esac

	out=$(helper "$vm" "mdr_run --stop '$dev'")
	assert_eq "$(mdr_rc "$out")" 0 "teardown: mdadm --stop ($out)"
	rc=0
	got=$(mdr_wait_held "$vm" "" 10 "$leg0" "$leg1") || rc=$?
	mdr_held_ok "$rc" "$got" "teardown: no array holds a leg after the stop"
	helper "$vm" mdr_teardown >/dev/null
	got=$(helper "$vm" mdr_loops) || die "teardown: losetup -a did not answer"
	assert_eq "$got" "" "teardown: the stage's loop devices"
	assert_no_residue "$sp"
}

# redund_dial is redund's dial stage (cnagent_integtest.md, Cases, redund;
# cnagent.md CN10), run while CN2 is the standby, which holds its legs and
# builds nothing above them, before the host connects. vm1 drops the SYNs
# vm2 sends to its nvme-tcp port, so a new connection from CN2 into DN1 goes
# unanswered, as one to a machine that is down does, while the connections
# that stand keep working; CN2's two controllers into DN1 are then
# disconnected, so the converge must connect them again. Before each connect
# the agent dials the side's address: the first dial into DN1 goes
# unanswered for the dial timeout and fails its leg, and the second leg
# there fails at once with the same text, with no `nvme connect` into DN1,
# which would hold the kernel's one connect at a time for about three
# seconds a leg; every other row stays OK, and the converge takes no longer
# than one dial timeout over one that connects nothing. With the rule gone,
# the next converge connects both legs, whose dials, held open a moment
# before they close (osclient.md, DialTcp), leave no nvmet-tcp error in
# DN1's kernel log.
redund_dial() { # sp c2 req2 rev2
	local sp=$1 c2=$2 req2=$3 rev2=$4 out leg dnqn t0 base took bad mark seq
	stage dial "a disk node that leaves new connections unanswered: one dial fails its legs, the rest stay OK (CN10)"
	assert_eq "$(helper 1 have_iptables)" yes \
		"dial: vm1 needs iptables to drop the SYNs to its nvme-tcp port"
	t0=$(date +%s%N)
	out=$(cn_syncup_cntlr 2 "$req2")
	base=$((($(date +%s%N) - t0) / 1000000))
	assert_all_ok "$out" .cntlr_info "dial: the converge before the drop"
	SYNDROPPED=1
	assert_eq "$(helper 1 "syn_drop_from ${IP[2]}")" dropping \
		"dial: the SYN drop rule was not installed"
	for leg in "${A_MLEG[1]}" "${A_DLEG[1]}"; do
		dnqn=$(side_to_cn_nqn "$CLUSTER" "$sp" "$leg" "${CNID[2]}")
		sshv 2 "nvme disconnect -n '$dnqn'" >/dev/null ||
			die "dial: disconnecting CN2's controller of $dnqn"
		helper 2 "wait_no_ctrl '$dnqn' 30" >/dev/null ||
			die "dial: CN2 still holds a controller of $dnqn"
	done
	t0=$(date +%s%N)
	out=$(cn_syncup_cntlr 2 "$req2")
	took=$((($(date +%s%N) - t0) / 1000000))
	log "  the converge took $took ms, $base ms with nothing to connect"
	for leg in "${A_MLEG[1]}" "${A_DLEG[1]}"; do
		assert_map_status "$out" leg_id_to_leg "$leg" RES_STATUS_ERROR \
			"dial tcp ${IP[1]}:$TR_SVC_ID: timed out" "dial: DN1's leg"
	done
	assert_map_ok "$out" leg_id_to_leg "${A_MLEG[2]}" "dial: DN2's leg"
	assert_map_ok "$out" leg_id_to_leg "${A_DLEG[2]}" "dial: DN2's leg"
	bad=$(jq_of "$out" '[.cntlr_info | .. | objects | select(has("status"))
		| select(.status != "RES_STATUS_OK") | (.res_name // "(unnamed)")]
		| length')
	assert_eq "$bad" 2 "dial: rows not OK beside DN1's two legs"
	# One dial into DN1, and no `nvme connect` there: the second leg failed
	# on the first one's mark.
	seq=$(helper 2 "cn_msg $TRACE 'os dial'") ||
		die "dial: reading CN2's dial records"
	assert_eq "$(printf '%s\n' "$seq" |
		grep -cF "\"address\":\"${IP[1]}:$TR_SVC_ID\"" || true)" 1 \
		"dial: CN2's dials of DN1's address"
	seq=$(helper 2 "cn_events $TRACE") || die "dial: reading CN2's commands"
	assert_eq "$(event_cnt "$seq" "^nvme connect .*--traddr ${IP[1]} ")" 0 \
		"dial: CN2's nvme connects into DN1"
	[ "$took" -ge "$DIAL_TIMEOUT_MS" ] ||
		die "dial: the converge took $took ms, less than the dial timeout"
	[ "$took" -le $((base + DIAL_TIMEOUT_MS + DIAL_SLACK_MS)) ] ||
		die "dial: the converge took $took ms, more than one dial timeout" \
			"($DIAL_TIMEOUT_MS ms) over the $base ms of one that connects nothing"
	assert_eq "$(helper 1 "unsyn_drop_from ${IP[2]}")" restored \
		"dial: removing the SYN drop rule"
	assert_eq "$(helper 1 "syn_drop_rules ${IP[2]}")" "" \
		"dial: a SYN drop rule is left on vm1"
	SYNDROPPED=0
	mark="dnv-it-dial-$RANDOM$RANDOM"
	sshv 1 "echo '$mark' >/dev/kmsg" || die "dial: marking vm1's kernel log"
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_all_ok "$out" .cntlr_info "dial: the converge after the drop"
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 30 "dial"
	assert_eq "$(helper 1 "kmsg_count_since '$mark' 'failed to allocate queue'")" 0 \
		"dial: nvmet-tcp errors in DN1's kernel log after the dials"
	for leg in "${A_MLEG[1]}" "${A_DLEG[1]}"; do
		assert_eq "$(leg_state 2 "$sp" "$leg" "${CNID[2]}" 1)" live \
			"dial: CN2's leg into DN1 connected again"
	done
}

# leg_write_ms <json> <leg id> — the write half of a leg's last probe round
# in a get-cntlr-info --io-stats reply, in ms, or "none" before the leg's
# first round. A write under a millisecond reads 0: the reply leaves a zero
# write_ms out, as JSON leaves out every zero field.
leg_write_ms() {
	jq_of "$1" ".io_stats.leg_id_to_io[\"$(d16 "$2")\"].probe_times as \$p
		| if \$p == null then \"none\" else (\$p.write_ms // 0) end"
}

# leg_round_age_ms <json> <leg id> — how long before the reply's answer a
# leg's last probe round began, in ms, or "none".
leg_round_age_ms() {
	jq_of "$1" ".io_stats.leg_id_to_io[\"$(d16 "$2")\"].probe_times.round_age_ms
		// \"none\""
}

# leg_write_ios <json> <leg id> — the writes a leg's wrapper has completed,
# from its counters in a get-cntlr-info --io-stats reply, or "none".
leg_write_ios() {
	jq_of "$1" ".io_stats.leg_id_to_io[\"$(d16 "$2")\"].dev.stat.write_ios
		// \"none\""
}

# now_ms — the driver's clock in ms.
now_ms() { echo $(($(date +%s%N) / 1000000)); }

# leg_round_since <json> <leg id> <since> <now> — "yes" when a leg's last
# probe round in a reply the driver took at <now> began after <since> (both
# the driver's ms), a second's slack aside: the round's age counts back from
# the node's answer, which came before <now>.
leg_round_since() {
	local age
	age=$(leg_round_age_ms "$1" "$2")
	if [ "$age" != none ] && [ "$age" -lt $(($4 - $3 - 1000)) ]; then
		echo yes
	else
		echo no
	fi
}

# redund_slow_leg is redund's slow leg stage (cnagent_integtest.md, Cases,
# redund; cnagent.md CN11, CN23), run once CN2 is the primary, whose probers
# time each round. vm2 delays what it sends to vm1's nvme-tcp port (tc netem,
# no device changed), which slows CN2's legs into DN1 and nothing else: the
# inspect read's probe times show the write half of a round of DN1's legs
# made under the delay at no less than the delay, while DN2's stay below it,
# every leg's row stays OK on a fresh round, and the leg's counters, read at
# the call, have moved. With the delay gone, a later round of DN1's legs is
# fast again.
redund_slow_leg() { # sp c2 rev2
	local sp=$1 c2=$2 rev2=$3 out before after leg ms t0 now deadline
	stage slowleg "a slow leg: its probe write time rises while its row stays OK (CN11, CN23)"
	before=$(cnctl 2 get-cntlr-info --sp "$sp" --cntlr "$c2" --io-stats)
	for leg in "${A_MLEG[1]}" "${A_DLEG[1]}" "${A_MLEG[2]}" "${A_DLEG[2]}"; do
		[ "$(leg_write_ios "$before" "$leg")" != none ] ||
			die "slowleg: no counters for leg $leg: $before"
	done
	THROTTLED=2
	assert_eq "$(helper 2 "delay_to '${IP[1]}' ${SLOW_LEG_DELAY_MS}ms")" delayed \
		"slowleg: the netem delay on vm2 toward vm1's port"
	t0=$(now_ms)
	deadline=$((SECONDS + SLOW_LEG_WAIT))
	while :; do
		out=$(cnctl 2 get-cntlr-info --sp "$sp" --cntlr "$c2" --io-stats)
		now=$(now_ms)
		after=0
		for leg in "${A_MLEG[1]}" "${A_DLEG[1]}"; do
			[ "$(leg_round_since "$out" "$leg" "$t0" "$now")" = yes ] &&
				after=$((after + 1))
		done
		# DN2's legs are judged below by their last round's write time, so
		# each must have one: just after the promotion a prober can still
		# be in its first round.
		for leg in "${A_MLEG[2]}" "${A_DLEG[2]}"; do
			[ "$(leg_write_ms "$out" "$leg")" != none ] &&
				after=$((after + 1))
		done
		[ "$after" -eq 4 ] && break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "slowleg: no probe round of DN1's legs after the delay," \
				"or none yet of DN2's, in $SLOW_LEG_WAIT s: $out"
		sleep 1
	done
	for leg in "${A_MLEG[1]}" "${A_DLEG[1]}"; do
		ms=$(leg_write_ms "$out" "$leg")
		log "  DN1's leg $leg: probe write ${ms} ms under the delay"
		[ "$ms" != none ] && [ "$ms" -ge "$SLOW_LEG_DELAY_MS" ] ||
			die "slowleg: DN1's leg $leg wrote in $ms ms, want at least" \
				"$SLOW_LEG_DELAY_MS"
		[ "$(leg_write_ios "$out" "$leg")" -gt "$(leg_write_ios "$before" "$leg")" ] ||
			die "slowleg: the counters of DN1's leg $leg did not move"
	done
	for leg in "${A_MLEG[2]}" "${A_DLEG[2]}"; do
		ms=$(leg_write_ms "$out" "$leg")
		log "  DN2's leg $leg: probe write ${ms} ms"
		[ "$ms" != none ] && [ "$ms" -lt "$SLOW_LEG_DELAY_MS" ] ||
			die "slowleg: DN2's leg $leg wrote in $ms ms, want under" \
				"$SLOW_LEG_DELAY_MS: the delay reached more than DN1's port"
	done
	out=$(cnctl 2 check-cntlr --fresh --revision "$rev2" --sp "$sp" \
		--cntlr "$c2")
	for leg in "${A_MLEG[1]}" "${A_DLEG[1]}" "${A_MLEG[2]}" "${A_DLEG[2]}"; do
		assert_map_ok "$out" leg_id_to_leg "$leg" "slowleg: a fresh round"
	done
	assert_eq "$(helper 2 unthrottle)" unthrottled "slowleg: lifting the delay"
	assert_eq "$(helper 2 throttle_rules)" "" "slowleg: a qdisc is left on vm2"
	THROTTLED=0
	t0=$(now_ms)
	deadline=$((SECONDS + SLOW_LEG_WAIT))
	while :; do
		out=$(cnctl 2 get-cntlr-info --sp "$sp" --cntlr "$c2" --io-stats)
		now=$(now_ms)
		after=0
		for leg in "${A_MLEG[1]}" "${A_DLEG[1]}"; do
			ms=$(leg_write_ms "$out" "$leg")
			[ "$(leg_round_since "$out" "$leg" "$t0" "$now")" = yes ] &&
				[ "$ms" -lt "$SLOW_LEG_DELAY_MS" ] && after=$((after + 1))
		done
		[ "$after" -eq 2 ] && break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "slowleg: DN1's legs did not write fast again in" \
				"$SLOW_LEG_WAIT s once the delay went: $out"
		sleep 1
	done
}

# redund_foreign is redund's foreign stage (cnagent_integtest.md, Cases,
# redund), run once the primary on vm1 has built the pool and before the host
# writes: what a host can write where the udev rules of deploy/udev/ must
# keep the system's own rules off it (architecture.md, Components:
# invocation reference). One at a time, it plants a host's md version-1.2
# superblock, LVM physical volume with a volume group and a volume, bcache
# superblock and ext4 file system at the start of the data group's array on
# vm1, where a fresh pool's first host write lands, and sends the array a
# change event, as its assembly does: blkid must read each signature, the
# positive control, and udev's record of the array must carry the md array
# rule's type, with nothing holding the array but dnv's devices, no link by
# content leading to it, no volume of the planted group active, no physical
# volume recorded online and no bcache device. The array's start is zeroed
# again after each. Then, through vm1's leg devices — the standby's paths end
# in dm-error on the disk nodes, so only the primary's reach the legs — it
# writes the end of an md 1.0 array made now over the end of both data legs,
# as a host can make one at its volume's end, newer than dnv's superblock
# (redund_foreign_legs checks vm1's view of it). The flip stage checks vm2's
# view once vm2's paths serve, and the promote stage then starts the data
# group on vm2 from both legs with the agent's flagged assembly.
redund_foreign() {
	local sp=$1 names mdpath aname kind want got vm i wraps
	stage foreign "a host's md, LVM, bcache and file system signatures at the data array's start and a newer md 1.0 superblock at the data legs' end start nothing (architecture.md, Components: invocation reference)"
	names=$(cnctl 1 md-name --sp "$sp" --slice-idx 0 --grp-idx 0)
	mdpath=$(jq_of "$names" .dev_path)
	aname=$(jq_of "$names" .array_name)
	for kind in md lvm bcache fs; do
		case "$kind" in
		md) want=linux_raid_member ;;
		lvm) want=LVM2_member ;;
		bcache) want=bcache ;;
		fs) want=ext4 ;;
		esac
		got=$(helper 1 "fgn_plant_start $kind '$mdpath'") ||
			die "foreign: planting the $kind signature at the start of" \
				"vm1's $mdpath failed: $got"
		assert_eq "$(helper 1 "fgn_probe '$mdpath'")" "$want" \
			"foreign: blkid's read of the $kind signature at the start of $mdpath"
		helper 1 "fgn_change '$mdpath'" >/dev/null ||
			die "foreign: the change event of vm1's $mdpath failed"
		assert_eq "$(helper 1 "fgn_effects '$mdpath'")" \
			"type=dnv_md_array held=none links=none vg=none pv=no bcache=no" \
			"foreign: what vm1's udev rules made of the $kind signature"
		helper 1 "fgn_unplant_start '$mdpath'" >/dev/null ||
			die "foreign: zeroing the start of vm1's $mdpath again failed"
	done
	wraps=""
	for i in 1 2; do
		wraps="$wraps /dev/mapper/$(cn_dm_name c9 1 "$sp" "${A_DLEG[$i]}")"
	done
	got=$(helper 1 "fgn_plant_tail$wraps") ||
		die "foreign: planting the md 1.0 superblock at the data legs' end" \
			"through vm1 failed: $got"
	redund_foreign_legs "$sp" 1 "$aname" foreign
	for vm in 1 2; do
		got=$(helper "$vm" fgn_none) ||
			die "foreign: vm$vm's read of traces of the planted signatures" \
				"did not answer"
		assert_eq "$got" "" "foreign: vm$vm's traces of the planted signatures"
	done
}

# redund_foreign_legs <sp> <vm> <array name> <label> — one VM's view of the
# md 1.0 superblock redund_foreign wrote at the end of both data legs, read
# through that VM's leg devices, which must serve: mdadm's plain examine of
# each leg reads that newer superblock, which a plain assembly refuses ("has
# wrong name"), and the examine that names the 1.2 format dnv's; and a change
# event for each leg's NVMe device, after its page cache is dropped
# (fgn_head_change), leaves it marked not ready under dnv's name by the md
# mask, held by nothing but dnv's leg device.
redund_foreign_legs() {
	local sp=$1 vm=$2 aname=$3 label=$4 i wrap head got plain flagged
	for i in 1 2; do
		wrap=/dev/mapper/$(cn_dm_name c9 "$vm" "$sp" "${A_DLEG[$i]}")
		got=$(helper "$vm" "fgn_names '$wrap'") ||
			die "$label: vm$vm's examine of data leg $i did not answer"
		plain=${got%% *}
		plain=${plain#plain=}
		flagged=${got#* flagged=}
		case "$plain" in
		fgntail | *:fgntail) ;;
		*) die "$label: vm$vm's plain examine of data leg $i reads" \
			"'$plain', want the newer 1.0 superblock's name fgntail" ;;
		esac
		case "$flagged" in
		"$aname" | *":$aname") ;;
		*) die "$label: vm$vm's examine of data leg $i in the 1.2 format" \
			"reads '$flagged', want $aname" ;;
		esac
		head=$(helper "$vm" "fgn_head '$wrap'") ||
			die "$label: no NVMe device under vm$vm's $wrap"
		helper "$vm" "fgn_head_change '$head'" >/dev/null ||
			die "$label: the change event of vm$vm's $head failed"
		got=$(helper "$vm" "fgn_head_effects '$head'") ||
			die "$label: vm$vm's udev record of $head did not answer"
		case "$got" in
		"ready=0 name=$aname held=none" | "ready=0 name="*":$aname held=none") ;;
		*) die "$label: vm$vm's udev record of data leg $i's $head reads" \
			"'$got', want it not ready, under $aname, held by nothing but" \
			"dnv's devices" ;;
		esac
	done
}

# redund_nofgn is redund's nofgn stage, after the failover: the promote stage
# started the data group from both legs, each with the newer md 1.0
# superblock at its end, and neither VM holds a trace of the planted
# signatures. The ends are zeroed again through the new primary's (vm2) leg
# devices, as vm1's are fenced, so the rest of the case meets the legs as
# the build left them.
redund_nofgn() {
	local sp=$1 vm i got wraps=""
	stage nofgn "after the failover neither CN holds an array, a volume group or a bcache device made from the planted signatures"
	for vm in 1 2; do
		got=$(helper "$vm" fgn_none) ||
			die "nofgn: vm$vm's read of traces of the planted signatures" \
				"did not answer"
		assert_eq "$got" "" "nofgn: vm$vm's traces of the planted signatures"
	done
	for i in 1 2; do
		wraps="$wraps /dev/mapper/$(cn_dm_name c9 2 "$sp" "${A_DLEG[$i]}")"
	done
	helper 2 "fgn_tail_clear$wraps" >/dev/null ||
		die "nofgn: zeroing the data legs' end through vm2 failed"
}

case_redund() {
	CASE=redund
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local sp=0x3b1 c1=0x1 c2=0x2 hv=2
	local nqn="$NQN_IT_PREFIX:a:vol1"
	local uuid=22222222-2222-4222-8222-222222222222
	local req1="$WORK/req-redund-cn1.json" req2="$WORK/req-redund-cn2.json"
	local out dev want got seq rev1 rev2 i nsdev
	local writer deadline mkey dkey lkey mst dst ldet n rules mark cmds name
	local mname vd metadev datadev
	local grp md2 la lb nsdev1 err1 raid01 info1 built
	diag_cntlr 1 "$sp" "$c1"
	diag_cntlr 2 "$sp" "$c2"
	dev=$(host_dev "$uuid")
	nsdev=$(cn_dm_name c6 2 "$sp" "$A_NS")

	redund_md_refusal

	stage dn "4 sides, one per leg, primary CN1 with CN2 as the standby"
	dn_pointers 1 "$sp:${A_MLEG[1]}:${A_MSIDE[1]}" "$sp:${A_DLEG[1]}:${A_DSIDE[1]}"
	dn_pointers 2 "$sp:${A_MLEG[2]}:${A_MSIDE[2]}" "$sp:${A_DLEG[2]}:${A_DSIDE[2]}"
	dn_side 1 "$sp" "${A_MLEG[1]}" "${A_MSIDE[1]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 1 "$sp" "${A_DLEG[1]}" "${A_DSIDE[1]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 2 "$sp" "${A_MLEG[2]}" "${A_MSIDE[2]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 2 "$sp" "${A_DLEG[2]}" "${A_DSIDE[2]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"

	stage cn "the same request to both CNs, primary on CN1"
	local cntrace=$TRACE
	bump_cn_sync 1
	out=$(cnctl 1 syncup-cn --revision "${CNREV[1]}" --cntlr "$sp:$c1")
	assert_cn_info_ok "$out" "redund syncup-cn 1"
	bump_cn_sync 2
	out=$(cnctl 2 syncup-cn --revision "${CNREV[2]}" --cntlr "$sp:$c2")
	assert_cn_info_ok "$out" "redund syncup-cn 2"
	req_raid1 "$req1" 1 "$sp" "$c1" 0 true "$nqn" "$uuid"
	req_raid1 "$req2" 2 "$sp" "$c2" 1 false "$nqn" "$uuid"
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" grp_id_to_md_raid "$A_MGRP" "redund primary"
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "redund primary"
	assert_map_ok "$out" slice_id_to_dm_pool "$A_SLICE" "redund primary"
	assert_map_ok "$out" td_id_to_raid0 "$A_TD" "redund primary"
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "redund primary"
	built=$out
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	for i in 1 2; do
		assert_map_ok "$out" leg_id_to_leg "${A_MLEG[$i]}" "redund standby"
		assert_map_ok "$out" leg_id_to_leg "${A_DLEG[$i]}" "redund standby"
	done
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "redund standby"
	assert_map_ok "$out" ns_id_to_dm_linear "$A_NS" "redund standby"
	# The worker's created flip: both promotions below build the td's thin
	# volume again over the id the host writes into, which a volume that
	# is not created would refuse (cnagent.md CN14).
	flip_created "$built" "$req1" "$req2"

	stage assert "primary md state, standby shape, host isolation"
	# CN12 case 1: neither member carries an md superblock — a fresh side's
	# zeroing covers its leg's meta region, where the superblock sits
	# (architecture.md, Side provisioning protocol), so this is exactly the
	# freshly-provisioned case — and the arrays are created clean, never
	# assembled. A meta group's legs are zeroed over their whole leg span, a
	# data group's over their meta region and first data block; past that
	# block the data legs may differ, but nothing dnv stacks on the array
	# reads a block there before writing it through the array (cnagent.md,
	# CN12; architecture.md, [D15]).
	seq=$(helper 1 "cn_events $cntrace")
	assert_eq "$(event_cnt "$seq" '^mdadm --create .*--run .*--assume-clean')" 2 \
		"redund: mdadm --create --run --assume-clean for both groups"
	assert_eq "$(event_cnt "$seq" '^mdadm --assemble ')" 0 \
		"redund: no --assemble on a fresh create"
	local mdmeta mddata
	mdmeta=$(cnctl 1 md-name --sp "$sp" --slice-idx 0 --grp-idx 0 --meta)
	mddata=$(cnctl 1 md-name --sp "$sp" --slice-idx 0 --grp-idx 0)
	for got in "$(jq_of "$mdmeta" .array_name)" "$(jq_of "$mddata" .array_name)"; do
		[ -n "$(event_line "$seq" "^mdadm --create .*--name $got ")" ] ||
			die "redund: no create of array $got"
	done
	for got in "$(jq_of "$mdmeta" .dev_path)" "$(jq_of "$mddata" .dev_path)"; do
		helper 1 "wait_dev '$got' 20" || die "redund: no md node $got on vm1"
	done
	got=$(helper 1 mdstat | grep -c '\[UU\]' || true)
	assert_eq "$got" 2 "redund: both arrays up ([UU])"
	# The standby holds every leg connected but builds nothing above them.
	for i in 1 2; do
		assert_eq "$(leg_state 2 "$sp" "${A_MLEG[$i]}" "${CNID[2]}" "$i")" live \
			"redund standby meta leg $i state"
		assert_eq "$(leg_ana 2 "$sp" "${A_MLEG[$i]}" "${CNID[2]}" "$i")" \
			non-optimized "redund standby meta leg $i ana"
		assert_eq "$(leg_state 2 "$sp" "${A_DLEG[$i]}" "${CNID[2]}" "$i")" live \
			"redund standby data leg $i state"
		assert_eq "$(leg_ana 2 "$sp" "${A_DLEG[$i]}" "${CNID[2]}" "$i")" \
			non-optimized "redund standby data leg $i ana"
	done
	got=$(helper 2 mdstat | grep -c '\[UU\]' || true)
	assert_eq "$got" 0 "redund: the standby has no md arrays"
	# CN16 rule 2: a standby's ns-dev is a linear over the td's dm-error.
	assert_eq "$(helper 2 "dm_backing $nsdev")" \
		"$(helper 2 "dm_devno $(cn_dm_name c5 2 "$sp" "$A_TD")")" \
		"redund: standby ns-dev is backed by the td's dm-error"
	assert_eq "$(helper 2 "ns_attr '$nqn' 1 ana_grpid")" 3 \
		"redund: standby ns ana_grpid"
	for i in 1 2; do
		assert_eq "$(helper "$i" "allowed_hosts '$nqn'")" "$HOST_NQN" \
			"redund cn$i allowed_hosts"
	done

	redund_dial "$sp" "$c2" "$req2" "$rev2"

	redund_foreign "$sp"

	stage host "one namespace, two paths: CN1 optimized, CN2 inaccessible"
	host_connect "$hv" 1 "$nqn"
	host_connect "$hv" 2 "$nqn"
	helper "$hv" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" 1 optimized 20
	assert_eq "$(host_ana "$hv" "$nqn" 2)" inaccessible \
		"redund standby path before failover"
	make_pattern "$hv" "$WORK/pattern-redund.bin" 8
	want=$(sha_range "$hv" "$WORK/pattern-redund.bin" 8)
	write_range "$hv" "$WORK/pattern-redund.bin" "$dev" 8
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" "redund pre-failover readback"

	stage demote "failover step 1: the old primary hands IO over (CN9 order)"
	# Host IO is quiesced from here until the new primary reports optimized:
	# in between the namespace can have no serving path.
	req_set "$req1" '.cntlr.primary = false'
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" ns_id_to_dm_linear "$A_NS" "redund demoted"
	seq=$(helper 1 "cn_events $TRACE")
	assert_before "$seq" '^write .*/ana_grpid 3$' \
		"^dmsetup reload $(cn_dm_name c6 1 "$sp" "$A_NS") " \
		"redund demote: ANA inaccessible before the ns-dev retires"
	assert_eq "$(event_cnt "$seq" '^mdadm --stop ')" 2 \
		"redund demote: mdadm --stop for both arrays"
	assert_eq "$(event_cnt "$seq" "^nvme disconnect .*$NQN_PREFIX:2:")" 0 \
		"redund demote: a standby keeps its legs connected"

	stage flip "failover step 2: every side moves its primary to CN2"
	dn_side 1 "$sp" "${A_MLEG[1]}" "${A_MSIDE[1]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	dn_side 1 "$sp" "${A_DLEG[1]}" "${A_DSIDE[1]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	dn_side 2 "$sp" "${A_MLEG[2]}" "${A_MSIDE[2]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	dn_side 2 "$sp" "${A_DLEG[2]}" "${A_DSIDE[2]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	# The promote may only run once the legs are optimized on CN2
	# (cnagent_integtest.md, Conventions, Sides first).
	for i in 1 2; do
		leg_wait_ana 2 "$sp" "${A_MLEG[$i]}" "${CNID[2]}" "$i" optimized 20
		leg_wait_ana 2 "$sp" "${A_DLEG[$i]}" "${CNID[2]}" "$i" optimized 20
	done
	# vm2's view of the foreign stage's md 1.0 superblocks, now that its
	# paths serve the legs.
	redund_foreign_legs "$sp" 2 "$(jq_of "$mddata" .array_name)" flip

	stage promote "failover step 3: CN2 assembles what CN1 built"
	req_set "$req2" '.cntlr.primary = true'
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_MGRP" "redund promoted"
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "redund promoted"
	assert_map_ok "$out" td_id_to_raid0 "$A_TD" "redund promoted"
	seq=$(helper 2 "cn_events $TRACE")
	# CN12 case 2: both members carry superblocks now.
	assert_eq "$(event_cnt "$seq" '^mdadm --assemble ')" 2 \
		"redund promote: mdadm --assemble for both groups"
	assert_eq "$(event_cnt "$seq" '^mdadm --create ')" 0 \
		"redund promote: no --create over existing superblocks"
	# Each start is md_assemble_args of its group, once: the group's node path
	# and array name, then both leg wrappers in ascending leg_idx order. The
	# md-refusal stage builds its commands by the same rule over a node path,
	# an array name and loop devices of its own; this check holds the agent's
	# start from both members to the rule, and
	# TestLateMemberRefusedStartIsNamedOnceItServes
	# (agent/cnagent/cnagent_test.go) its start from one member, the form
	# whose refusal that stage pins.
	for grp in meta data; do
		if [ "$grp" = meta ]; then
			md2=$(cnctl 2 md-name --sp "$sp" --slice-idx 0 --grp-idx 0 --meta)
			la=${A_MLEG[1]} lb=${A_MLEG[2]}
		else
			md2=$(cnctl 2 md-name --sp "$sp" --slice-idx 0 --grp-idx 0)
			la=${A_DLEG[1]} lb=${A_DLEG[2]}
		fi
		assert_eq "$(event_exact_cnt "$seq" "mdadm $(md_assemble_args \
			"$(jq_of "$md2" .dev_path)" "$(jq_of "$md2" .array_name)" \
			"/dev/mapper/$(cn_dm_name c9 2 "$sp" "$la")" \
			"/dev/mapper/$(cn_dm_name c9 2 "$sp" "$lb")")")" 1 \
			"redund promote: the $grp array's start is md_assemble_args"
	done

	stage failover "the data crossed the failover through md"
	host_wait_ana "$hv" "$nqn" 2 optimized 30
	assert_eq "$(host_ana "$hv" "$nqn" 1)" inaccessible \
		"redund old primary path after failover"
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" "redund post-failover readback"
	make_pattern "$hv" "$WORK/probe-redund.bin" 1
	got=$(sha_range "$hv" "$WORK/probe-redund.bin" 1)
	write_range "$hv" "$WORK/probe-redund.bin" "$dev" 1 9
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 1 9)" "$got" "redund post-failover write"

	redund_nofgn "$sp"

	redund_slow_leg "$sp" "$c2" "$rev2"

	stage degrade "a dead leg: the md rows stay OK, read from sysfs"
	# CN28: the md row is read from /sys/block/mdN/md,
	# never from `mdadm --detail`, which loads the superblock from a member
	# device and, when that member's DN side has gone, blocks until the
	# path's failfast expires — 11 to 15 s after the side died, by the
	# kernel's timers, well past CmdSoftTimeout. If the kill turned the md row
	# ERROR, the row would count toward cntlr health and fail the primary
	# over. The partition (case T's, on vm1's INPUT from vm2 to the nvme-tcp
	# port) takes CN2's two legs into DN1 away without the DN agent: meta leg
	# 1 and data leg 1 — leg_idx 0, so disk 0 of their arrays, the member
	# `mdadm --detail` would load its superblock from. It also cuts the
	# emulated host's path to CN1, the standby's, inaccessible since the
	# failover; it reconnects once the rule goes, and the lateflip stage
	# waits for it to be live before it reads through it.
	assert_eq "$(helper 1 have_iptables)" yes \
		"degrade: vm1 needs iptables to partition the nvme-tcp port"
	assert_eq "$(helper 1 "partition_from ${IP[2]}")" partitioned \
		"degrade: the partition rule was not installed"
	# md learns that a member is dead only from an IO to it. This write goes
	# to both data legs; the one into DN1 hangs on the black-holed connection
	# until the teardown CN2's controller runs a quarter keep-alive timeout
	# after its keep-alive expiry. md sends member writes failfast, so that
	# teardown fails this one, rather than parking it at the multipath head
	# for the failfast interval as it parks the plain read an `mdadm --detail`
	# makes; md fails that member and the write completes on DN2's. The MiB
	# is a fresh one, so the readback at the end of the stage can tell it
	# from the one stage failover left at 9.
	make_pattern "$hv" "$WORK/probe-redund.bin" 1
	got=$(sha_range "$hv" "$WORK/probe-redund.bin" 1)
	write_range "$hv" "$WORK/probe-redund.bin" "$dev" 1 9 &
	writer=$!
	# The write is seen stuck, not assumed: the host's dd in D state and the
	# writer still running, while CN2's path into DN1 has not yet left
	# `live`. A write that completed instead — a partition that did not
	# take, a member md had failed before it — would leave the stage with
	# no IO on the dead member, and md with no reason to fail it. The pair
	# is a screen, not a proof (wait_write_blocked says how it can miss):
	# past it, a partition that did not take is still stopped where the
	# path must leave `live`, but a member md had failed before it is not.
	if ! helper "$hv" "wait_write_blocked '$dev' 20" >/dev/null; then
		helper_ok "$hv" degrade_diag
		helper_ok 1 degrade_diag
		die "degrade: the background host write never blocked on the dead member"
	fi
	kill -0 "$writer" 2>/dev/null ||
		die "degrade: the background host write completed although DN1's" \
			"member is partitioned away"
	# The rounds begin once that path has left `live` (its State, for
	# leg_wait_not_live's reason), which it does at its keep-alive expiry, a
	# quarter keep-alive timeout before the controller's teardown fails the
	# write above: from there on a plain member read — an `mdadm --detail`
	# probe's — sits at the multipath head until the failfast interval
	# expires, so these rounds are the ones it would fail.
	leg_wait_not_live 2 "$sp" "${A_DLEG[1]}" "${CNID[2]}" 1 60
	mkey=$(d16 "$A_MGRP")
	dkey=$(d16 "$A_DGRP")
	name=$(cn_dm_name c9 2 "$sp" "${A_DLEG[1]}")
	mname=$(cn_dm_name c9 2 "$sp" "${A_MLEG[1]}")
	deadline=$((SECONDS + 90))
	while :; do
		# From the second failed round of a dead leg's probe, the round
		# also names a member of it that md still holds in its place, for
		# the early fail (cnagent.md CN12, CN30), which no converge of this
		# stage runs: the leftover code is taken, naming DN1's members
		# alone.
		out=$(cnctl 2 check-cntlr --fresh --revision "$rev2" --show-info \
			--sp "$sp" --cntlr "$c2" --expect-code 4 2>/dev/null || true)
		[ -n "$out" ] || die "degrade: CN2's check round did not answer"
		vd="$(jq_of "$out" '.agent_reply.code // 0') $(jq_of "$out" \
			'.agent_reply.details // ""')"
		verdict_names_only "$vd" "degrade" "md_member:$name" \
			"md_member:$mname"
		mst=$(jq_of "$out" \
			".cntlr_info.grp_id_to_md_raid[\"$mkey\"].status // \"ABSENT\"")
		dst=$(jq_of "$out" \
			".cntlr_info.grp_id_to_md_raid[\"$dkey\"].status // \"ABSENT\"")
		# Every round, not just the last: the window this stage exists for
		# is the one where the member is dead and md has not failed it yet.
		# Each is fresh, so it answers from a read made inside that window.
		[ "$mst" = RES_STATUS_OK ] && [ "$dst" = RES_STATUS_OK ] ||
			die "degrade: an md row read meta $mst / data $dst with a dead" \
				"member: $(jq_of "$out" '.cntlr_info.grp_id_to_md_raid')"
		ldet=$(jq_of "$out" \
			".cntlr_info.grp_id_to_md_raid[\"$dkey\"].details // \"\"")
		n=0
		for lkey in "$(d16 "${A_MLEG[1]}")" "$(d16 "${A_DLEG[1]}")"; do
			[ "$(jq_of "$out" \
				".cntlr_info.leg_id_to_leg[\"$lkey\"].status // \"\"")" = \
				RES_STATUS_ERROR ] && n=$((n + 1))
		done
		case "$ldet" in
		*degraded*) [ "$n" = 2 ] && break ;;
		esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "degrade: after 90 s the data md row reads '$ldet' and" \
				"$n of the two dead legs read RES_STATUS_ERROR"
		sleep 1
	done
	log "  degraded: data md row '$ldet'"
	deadline=$((SECONDS + 60))
	while kill -0 "$writer" 2>/dev/null; do
		[ "$SECONDS" -lt "$deadline" ] ||
			die "degrade: the host write never completed on the surviving leg"
		sleep 1
	done
	wait "$writer" || die "degrade: the host write through DN2's leg failed"
	# No md probe of this stage ran mdadm — not `--detail`, not anything:
	# the reads the check rounds started read /sys/block, under the trace id
	# of the round that started each (dnagent.md SH29). The listing record of
	# /sys/block is the positive control that those reads are under this
	# trace at all.
	seq=$(helper 2 "cn_events $TRACE")
	[ "$(event_cnt "$seq" '^list /sys/block$')" != 0 ] ||
		die "degrade: no listing of /sys/block by the rounds' reads is" \
			"under this trace"
	assert_eq "$(event_cnt "$seq" '^mdadm ')" 0 \
		"degrade: a read ran mdadm (the md row must come from sysfs)"
	# Restored before the readonly stage, which needs every leg serving.
	assert_eq "$(helper 1 "unpartition_from ${IP[2]}")" unpartitioned \
		"degrade: the partition rule was not removed"
	rules=$(helper 1 "partition_rules ${IP[2]}")
	[ -z "$rules" ] || die "degrade: vm1 still holds partition rules: $rules"
	leg_wait_live 2 "$sp" "${A_MLEG[1]}" "${CNID[2]}" 1 60
	leg_wait_live 2 "$sp" "${A_DLEG[1]}" "${CNID[2]}" 1 60
	# The leg rows clear on their probers' next completed round, which the
	# observation shows once a read after it has ended, so the poll samples
	# with rounds that start the reads. The member md failed stays failed
	# until a converge puts it back (cnagent.md CN12), and no converge of CN2
	# runs before the readd stage, which plays the worker's re-send of the
	# SyncupCntlr that the check round's verdict asks for once those rows
	# read OK. So the reply's code is read there and not here: a read names
	# the member as soon as its leg's row reads OK (CN30).
	deadline=$((SECONDS + 60))
	while :; do
		out=$(cnctl 2 check-cntlr --show-info --sp "$sp" --cntlr "$c2" \
			--expect-code 4 2>/dev/null || true)
		n=0
		for lkey in "$(d16 "${A_MLEG[1]}")" "$(d16 "${A_DLEG[1]}")"; do
			[ "$(jq_of "$out" \
				".cntlr_info.leg_id_to_leg[\"$lkey\"].status // \"\"")" = \
				RES_STATUS_OK ] && n=$((n + 1))
		done
		[ "$n" = 2 ] && break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "degrade: $n of the two restored legs read RES_STATUS_OK" \
				"after 60 s"
		sleep 1
	done
	# $got is the digest of the fresh MiB the background write carried,
	# which could land on DN2's member alone: md had failed DN1's.
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 1 9)" "$got" "redund degraded readback"

	stage readd "the member md failed is named and put back (CN12, CN30)"
	# The degrade stage left the data member of DN1's leg failed on CN2 —
	# and the meta member as well, if md sent it an IO while the partition
	# held — and its leg serves again with its row OK. md moves a failed
	# member out of its slot once no IO to it is pending, and CN2's check
	# round then names it with the leftover code: a drop changes no desired
	# state, so nothing else would bring the converge that puts it back.
	# The round names nothing but DN1's members.
	local details entry mrd
	name=$(cn_dm_name c9 2 "$sp" "${A_DLEG[1]}")
	mname=$(cn_dm_name c9 2 "$sp" "${A_MLEG[1]}")
	deadline=$((SECONDS + 30))
	while :; do
		vd=$(check_verdict 2 "$sp" "$c2" "$rev2")
		case "$vd" in
		"4 "*"md_member:$name"*) break ;;
		esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "readd: after 30 s CN2's check round reads '$vd', want" \
				"the leftover code naming md_member:$name"
		sleep 1
	done
	details=${vd#4 }
	details=${details#leftover(*): }
	case "$details" in
	*";"*) die "readd: the verdict reports more than members: $vd" ;;
	esac
	while IFS= read -r entry; do
		case "$entry" in
		"md_member:$name" | "md_member:$mname") ;;
		*) die "readd: the verdict names '$entry', not a member of DN1's legs: $vd" ;;
		esac
	done < <(printf '%s\n' "$details" | sed 's/, /\n/g')
	log "  CN2's verdict: $vd"
	# The worker re-sends the SyncupCntlr on that code every round until it
	# goes (dnv-worker.md RW4, RW12), at the revision it already sent; its
	# converge removes each member and adds it back (CN12).
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 "readd"
	md_wait_clean 2 "$sp" "$c2" 120 "readd" "$A_MGRP" "$A_DGRP"
	mrd=$(helper 2 "md_member_read $name") ||
		die "readd: DN1's data member is not in CN2's data array: $mrd"
	member_in_sync "$mrd" ||
		die "readd: DN1's data member put back reads $mrd, want in_sync with failfast"
	seq=$(helper 2 "cn_events $TRACE")
	[ "$(event_cnt "$seq" "^mdadm .* --remove /dev/mapper/$name\$")" -ge 1 ] ||
		die "readd: no converge of this stage removed $name"
	[ "$(event_cnt "$seq" "^mdadm .* --add --failfast /dev/mapper/$name\$")" -ge 1 ] ||
		die "readd: no converge of this stage added $name back"

	stage resync "a member put back is resynced from md's bitmap, measured in sectors"
	# The same put-back on a whole array, by hand and with no IO to the
	# array while the member is out, so md's write-intent bitmap marks
	# nothing and a re-add copies nothing: the sectors written to the member
	# tell it from a full copy of the array, which mdadm can make instead
	# when it cannot re-add, where the time a resync takes cannot. md fails a
	# member the same way on an IO error with its failfast flag (cnagent.md
	# CN12).
	local before after delta full
	mrd=$(helper 2 "md_member_fail $name") ||
		die "resync: failing DN1's data member by hand failed: $mrd"
	case ",$(member_field "$mrd" state)," in
	*,faulty,*) ;;
	*) die "resync: DN1's data member reads $mrd after mdadm --fail" ;;
	esac
	deadline=$((SECONDS + 30))
	while [ "$(member_field "$mrd" slot)" != none ]; do
		[ "$SECONDS" -lt "$deadline" ] ||
			die "resync: md has not moved the failed member out of its slot: $mrd"
		sleep 1
		mrd=$(helper 2 "md_member_read $name") ||
			die "resync: reading DN1's data member failed: $mrd"
	done
	before=$(member_field "$mrd" wsect)
	assert_eq "$(check_verdict 2 "$sp" "$c2" "$rev2")" \
		"4 leftover(1): md_member:$name" "resync: CN2's verdict"
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "resync put back"
	# That converge's only mdadm commands: the remove, then the add.
	md2=$(cnctl 2 md-name --sp "$sp" --slice-idx 0 --grp-idx 0)
	seq=$(helper 2 "cn_events $TRACE")
	assert_eq "$(event_cnt "$seq" '^mdadm ')" 2 \
		"resync: the converge's mdadm commands"
	assert_before "$seq" \
		"^mdadm $(jq_of "$md2" .dev_path) --remove /dev/mapper/$name\$" \
		"^mdadm $(jq_of "$md2" .dev_path) --add --failfast /dev/mapper/$name\$" \
		"resync: the remove, then the add"
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 30 "resync"
	md_wait_clean 2 "$sp" "$c2" 60 "resync" "$A_DGRP"
	mrd=$(helper 2 "md_member_read $name") ||
		die "resync: DN1's data member is not in CN2's data array: $mrd"
	member_in_sync "$mrd" ||
		die "resync: DN1's data member put back reads $mrd, want in_sync with failfast"
	[ "$(member_field "$mrd" slot)" != none ] ||
		die "resync: DN1's data member put back holds no slot: $mrd"
	after=$(member_field "$mrd" wsect)
	delta=$((after - before))
	full=$((RAID1_EXT2_DATA * BLOCK_SIZE / 512))
	log "  the put-back wrote $delta sectors to the member; a full copy" \
		"writes $full"
	[ $((delta * 8)) -lt "$full" ] ||
		die "resync: the put-back wrote $delta sectors to the member, not" \
			"under an eighth of the array's $full: a full copy, not a re-add"

	stage early "an idle member whose leg dies is failed, not removed, and put back from the bitmap (CN11, CN12, CN30)"
	# No IO reaches the arrays here, so md learns nothing of the death by
	# itself and goes on counting both members in sync. The degrade stage's
	# partition takes CN2's two legs into DN1 away again. Once a leg's probe
	# has failed twice in a row and the leg does not serve, CN2's check round
	# names its member (cnagent.md CN30), and the SyncupCntlr the worker
	# re-sends on that code fails the member in md and removes nothing
	# (cnagent.md CN12, The early fail): the survivor's superblock then
	# records the death, which lets the survivor start alone, as the
	# mdrefuse stage shows on loop devices. md fails a member itself if an
	# IO reaches it, which the bitmap's own writes can make, so each member
	# is either named or already failed by md, and at least one is named.
	# Nothing of CN2 runs by itself meanwhile: every command it runs from the
	# cut to the end of the stage, the put-back included, is under the
	# stage's own trace id, its converges' or its rounds' reads (cnagent.md
	# CN10, No converge in the background; dnagent.md SH29).
	# got keeps the degrade stage's digest, which the readonly stage reads.
	local cut m named seen sname ex quiet dirty ast loud
	# The stages before end with md's copies onto these members, after which
	# md clears its write-intent bitmap over a few of its 5 s periods, in a
	# write to every member; one that reaches a cut leg makes md fail the
	# member itself (seen in the lab, about 8 s after a cut made at once).
	# So the cut waits for every member's bitmap to read no dirty chunk and
	# both arrays to read clean, from where no IO reaches the arrays.
	deadline=$((SECONDS + 90))
	while :; do
		quiet=1
		for m in "$mname" "$name" "$(cn_dm_name c9 2 "$sp" "${A_MLEG[2]}")" \
			"$(cn_dm_name c9 2 "$sp" "${A_DLEG[2]}")"; do
			dirty=$(helper 2 "md_bitmap_dirty $m") ||
				die "early: reading the bitmap on $m failed"
			ast=$(helper 2 "md_array_state $m") ||
				die "early: reading the array state of $m failed"
			if [ "$dirty" != 0 ] || [ "$ast" != clean ]; then
				quiet=""
				loud="$m reads $dirty dirty chunks, array state $ast"
			fi
		done
		[ -n "$quiet" ] && break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "early: after 90 s an array is not quiet: $loud"
		sleep 1
	done
	mrd=$(helper 2 "md_member_read $name") ||
		die "early: reading DN1's data member failed: $mrd"
	before=$(member_field "$mrd" wsect)
	mark=$(helper 2 cn_log_lines)
	assert_eq "$(helper 1 "partition_from ${IP[2]}")" partitioned \
		"early: the partition rule was not installed"
	cut=$SECONDS
	leg_wait_not_live 2 "$sp" "${A_MLEG[1]}" "${CNID[2]}" 1 60
	leg_wait_not_live 2 "$sp" "${A_DLEG[1]}" "${CNID[2]}" 1 60
	deadline=$((SECONDS + 90))
	while :; do
		vd=$(check_verdict 2 "$sp" "$c2" "$rev2")
		verdict_names_only "$vd" "early" "md_member:$name" \
			"md_member:$mname"
		named=""
		seen=0
		for m in "$mname" "$name"; do
			case "$vd, " in
			"4 "*"md_member:$m, "*)
				named="$named $m"
				seen=$((seen + 1))
				continue
				;;
			esac
			mrd=$(helper 2 "md_member_read $m") ||
				die "early: reading the member $m failed: $mrd"
			case ",$(member_field "$mrd" state)," in
			*,faulty,*) seen=$((seen + 1)) ;;
			esac
		done
		[ "$seen" = 2 ] && [ -n "$named" ] && break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "early: after 90 s CN2's check round reads '$vd', with" \
				"$seen of DN1's two members named or failed by md"
		sleep 1
	done
	log "  named $((SECONDS - cut)) s after the cut:$named"
	# The worker's re-send on that code.
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_MGRP" "early: the meta row"
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "early: the data row"
	seq=$(helper 2 "cn_events $TRACE")
	# md can still fail a named member itself before the converge reads
	# the array, which then leaves it; at least one is the converge's.
	n=0
	for m in $named; do
		case "$(event_cnt "$seq" "^mdadm .* --fail /dev/mapper/$m\$")" in
		0) log "  $m failed by md before the converge" ;;
		1) n=$((n + 1)) ;;
		*) die "early: the converge failed $m more than once" ;;
		esac
		mrd=$(helper 2 "md_member_read $m") ||
			die "early: the failed member $m left the array: $mrd"
		case ",$(member_field "$mrd" state)," in
		*,faulty,*) ;;
		*) die "early: the member $m reads $mrd after the converge" ;;
		esac
	done
	[ "$n" -ge 1 ] || die "early: the converge failed none of$named"
	assert_eq "$(event_cnt "$seq" '^mdadm .* --remove ')" 0 \
		"early: a converge removed a member"
	# The death in the survivor's superblock: DN2's member of the same
	# group counts one member, itself.
	for m in $named; do
		case "$m" in
		"$mname") sname=$(cn_dm_name c9 2 "$sp" "${A_MLEG[2]}") ;;
		*) sname=$(cn_dm_name c9 2 "$sp" "${A_DLEG[2]}") ;;
		esac
		ex=$(helper 2 "mdr_examine /dev/mapper/$sname") ||
			die "early: examining the survivor $sname failed"
		case "$(mdr_field "$ex" "Array State")" in
		A. | .A) ;;
		*) die "early: the survivor $sname reads array state" \
			"'$(mdr_field "$ex" "Array State")', want the death recorded" ;;
		esac
	done
	# The members stay late while the partition holds, and no converge can
	# make them serve, so a read names none of them (cnagent.md CN30) and
	# CN2 runs nothing by itself: the six seconds with no call of the
	# stage's cover three of the worker's default intervals
	# (DefaultHealthCheckInterval), so a re-drive paced anywhere near the
	# worker's rounds would show.
	sleep 6
	cmds=$(helper 2 "cn_cmds_since $mark ''")
	cmds=$(printf '%s\n' "$cmds" | grep -v "^$TRACE " || true)
	[ -z "$cmds" ] ||
		die "early: cn2 ran commands under trace ids of its own during the" \
			"partition: $cmds"
	# The legs back: the put-back takes each failed member back from md's
	# bitmap, as after any fail (the readd stage), by the converge of the
	# SyncupCntlr the stage re-sends, as the worker would, on a round that
	# names the member, under the stage's trace id; the sectors written to
	# the data member tell the bitmap's catch-up from a full copy, as in the
	# resync stage, the probe's own writes included.
	assert_eq "$(helper 1 "unpartition_from ${IP[2]}")" unpartitioned \
		"early: the partition rule was not removed"
	rules=$(helper 1 "partition_rules ${IP[2]}")
	[ -z "$rules" ] || die "early: vm1 still holds partition rules: $rules"
	leg_wait_live 2 "$sp" "${A_MLEG[1]}" "${CNID[2]}" 1 60
	leg_wait_live 2 "$sp" "${A_DLEG[1]}" "${CNID[2]}" 1 60
	md_resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 120 "early" \
		"$A_MGRP" "$A_DGRP"
	seq=$(helper 2 "cn_events $TRACE")
	for m in "$mname" "$name"; do
		mrd=$(helper 2 "md_member_read $m") ||
			die "early: $m is not in CN2's array: $mrd"
		member_in_sync "$mrd" ||
			die "early: $m put back reads $mrd, want in_sync with failfast"
		[ "$(event_cnt "$seq" "^mdadm .* --add --failfast /dev/mapper/$m\$")" -ge 1 ] ||
			die "early: no re-sent converge of this stage put $m back"
	done
	cmds=$(helper 2 "cn_cmds_since $mark ''")
	cmds=$(printf '%s\n' "$cmds" | grep -v "^$TRACE " || true)
	[ -z "$cmds" ] ||
		die "early: cn2 ran commands under trace ids of its own: $cmds"
	mrd=$(helper 2 "md_member_read $name") ||
		die "early: reading DN1's data member failed: $mrd"
	after=$(member_field "$mrd" wsect)
	delta=$((after - before))
	full=$((RAID1_EXT2_DATA * BLOCK_SIZE / 512))
	log "  DN1's data member took $delta sectors back; a full copy writes" \
		"$full"
	[ $((delta * 8)) -lt "$full" ] ||
		die "early: DN1's data member took $delta sectors back, not under" \
			"an eighth of the array's $full: a full copy, not a re-add"

	stage reconnect "a side whose controller the kernel deleted is named and connected again (CN10, CN30)"
	# DN1's export of CN2's data leg 1 loses its port link while the port
	# still listens, so CN2's reconnect is refused with DNR and its kernel
	# deletes the controller. Only a converge connects the side again
	# (cnagent.md CN10): once the link is back, CN2's check round names the
	# side with no controller, and the SyncupCntlr the worker re-sends on
	# that code connects it; a member md failed meanwhile, if IO reached
	# it, is put back.
	local dnqn shape
	dnqn=$(side_to_cn_nqn "$CLUSTER" "$sp" "${A_DLEG[1]}" "${CNID[2]}")
	assert_eq "$(helper 1 "port_unlink '$dnqn'")" unlinked \
		"reconnect: unlinking DN1's export from its port"
	shape=$(helper 2 "wait_no_ctrl '$dnqn' 90") ||
		die "reconnect: CN2 still holds a controller of $dnqn: $shape"
	assert_eq "$(helper 1 "port_relink '$dnqn'")" linked \
		"reconnect: linking DN1's export back"
	deadline=$((SECONDS + 30))
	while :; do
		vd=$(check_verdict 2 "$sp" "$c2" "$rev2")
		case "$vd" in
		"4 "*"$dnqn at ${IP[1]}:$TR_SVC_ID: no controller"*) break ;;
		esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "reconnect: after 30 s CN2's check round reads '$vd', want" \
				"the side of $dnqn named with no controller"
		sleep 1
	done
	log "  CN2's verdict: $vd"
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 90 "reconnect"
	leg_wait_live 2 "$sp" "${A_DLEG[1]}" "${CNID[2]}" 1 60
	# md can fail the member some seconds after the reconnect, when IO
	# reaches it, so a round can read clean before the member's fault shows;
	# the wait re-sends on the leftover code as the worker does.
	md_resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 120 "reconnect" \
		"$A_MGRP" "$A_DGRP"

	stage readonly "SP_LEVEL_READONLY: reads served, writes error ([D11])"
	req_set "$req2" '.sp_level = "SP_LEVEL_READONLY"'
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" ns_id_to_dm_linear "$A_NS" "redund readonly"
	local table
	table=$(helper 2 "dm_table $nsdev")
	printf '%s\n' "$table" | grep -q 'flakey' ||
		die "redund readonly: ns-dev table is not flakey: $table"
	printf '%s\n' "$table" | grep -q 'error_writes' ||
		die "redund readonly: ns-dev table has no error_writes: $table"
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 1 9)" "$got" "redund readonly read"
	assert_eq "$(helper "$hv" "write_probe '$dev' 9")" eio "redund readonly write"
	assert_eq "$(host_ana "$hv" "$nqn" 2)" optimized "redund readonly ana"
	req_set "$req2" '.sp_level = "SP_LEVEL_READWRITE"'
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" ns_id_to_dm_linear "$A_NS" "redund readwrite again"
	# DN1's data member is failed by hand before the write, as md fails one
	# on an IO error, so the write reaches DN2's leg alone and the lateflip
	# stage finds DN1's leg stale (Lab facts). No check round or converge of
	# CN2 runs from here to the lateflip's demote, which stops the array: a
	# converge would put the member back (cnagent.md CN12).
	mrd=$(helper 2 "md_member_fail $(cn_dm_name c9 2 "$sp" "${A_DLEG[1]}")") ||
		die "redund readwrite: failing DN1's data member by hand failed: $mrd"
	case ",$(member_field "$mrd" state)," in
	*,faulty,*) ;;
	*) die "redund readwrite: DN1's data member reads $mrd after mdadm --fail" ;;
	esac
	assert_eq "$(helper "$hv" "write_probe '$dev' 9")" ok \
		"redund write after readwrite"

	stage lateflip "a promotion that outruns the sides' flip waits inaccessible, then completes on the re-send its read brings"
	# Link 1 of the failover ping-pong: a failover's SyncupCntlr waits for
	# the sides' SyncupSide answers, but one cntlr_interval at most ([D16]),
	# so a promoted standby can still read its legs before any side has
	# flipped. Every path is then live but still non-optimized, no leg is
	# available, and both groups report "no available leg". The promotion
	# builds no raid0, so its ns-dev stays parked on the td's dm-error and its
	# row reads an error naming the missing raid0; and since a namespace turns
	# optimized only in a converge that put its ns-dev on its serving device
	# (CN16's ANA rule), the namespace stays inaccessible and the host's IO
	# waits instead of failing. Its namespace row reads OK on the converge and
	# on a read made after it alike, both comparing its group with the
	# inaccessible one a parked ns-dev calls for (CN28).
	# Only a converge assembles the arrays, and the worker sends one on a
	# reply's code or a new revision, never on a row (dnv-worker.md RW4).
	# Before the flips a read names nothing, since no converge can start an
	# array over members that do not serve, and CN1 runs nothing by itself.
	# Once the members serve, a read names each group's absent array, which
	# the assembly would start (cnagent.md CN12, CN30), and the SyncupCntlr
	# the stage re-sends on that code, as the worker would and under the
	# round's trace id, assembles both arrays, puts the ns-dev on the raid0
	# and moves the namespace optimized: CN1 sees exactly two SyncupCntlr,
	# the promotion and that re-send. CN1 assembles from the members'
	# superblocks, where the data array's DN1 leg is the member failed by
	# hand on CN2 in the readonly stage: md kicks that stale member from the
	# assembly. After the MiB-9 check below, which needs the array running
	# from DN2's leg alone, the stage plays the worker until a round answers
	# 0, and asserts that both md rows read whole, that CN12's put-back of
	# the stale member ran under $TRACE and that the member reads in sync.
	# The readonly stage restored READWRITE on req2, and req1 never left it.
	# The host's path to CN1 went down with the degrade stage's partition; it
	# must be live again for the ANA reads and the readback below.
	helper "$hv" "wait_path_live '$nqn' '${IP[1]}' 30" ||
		die "lateflip: the host path to cn1 is not live again"
	nsdev1=$(cn_dm_name c6 1 "$sp" "$A_NS")
	err1=$(cn_dm_name c5 1 "$sp" "$A_TD")
	raid01=$(cn_dm_name c4 1 "$sp" "$A_TD")
	metadev=$(jq_of "$mdmeta" .dev_path)
	datadev=$(jq_of "$mddata" .dev_path)
	mark=$(helper 1 cn_log_lines)
	req_set "$req2" '.cntlr.primary = false'
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" ns_id_to_dm_linear "$A_NS" "redund lateflip demoted"
	req_set "$req1" '.cntlr.primary = true'
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_status "$out" grp_id_to_md_raid "$A_MGRP" RES_STATUS_ERROR \
		"no available leg" "redund lateflip promoted"
	assert_map_status "$out" grp_id_to_md_raid "$A_DGRP" RES_STATUS_ERROR \
		"no available leg" "redund lateflip promoted"
	seq=$(helper 1 "cn_events $TRACE")
	assert_eq "$(event_cnt "$seq" '^mdadm --(assemble|create) ')" 0 \
		"redund lateflip: the promotion assembled nothing"
	# The wait (CN16's ANA rule). The promotion wrote no optimized group:
	# assert_absent fails on a stream with no event at all, and this one holds
	# the promotion's commands. The host's path to CN1 still reads
	# inaccessible, the ns-dev is still parked, its row reads the missing
	# raid0 as an error, and the namespace row reads OK, on the converge and
	# on a read made after it alike (CN28): the fresh round answers from one,
	# and with code zero, as nothing a converge could do is named yet.
	assert_absent "$seq" '^write .*/ana_grpid 1$' \
		"redund lateflip: the promotion moved a namespace optimized"
	assert_eq "$(host_ana "$hv" "$nqn" 1)" inaccessible \
		"redund lateflip: the host path to the promoted cn1"
	assert_parked 1 "$nsdev1" "$err1" "redund lateflip promoted"
	assert_map_status "$out" ns_id_to_dm_linear "$A_NS" RES_STATUS_ERROR \
		"dm device $raid01 is not there" "redund lateflip promoted"
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "redund lateflip promoted"
	info1=$(cnctl 1 check-cntlr --fresh --show-info --sp "$sp" --cntlr "$c1")
	assert_map_status "$info1" ns_id_to_dm_linear "$A_NS" RES_STATUS_ERROR \
		"dm device $raid01 is not there" "redund lateflip fresh round"
	assert_map_ok "$info1" ns_id_to_namespace "$A_NS" \
		"redund lateflip fresh round"
	# Nothing runs by itself while the members are late: for ten seconds,
	# two of the worker's default intervals and more, CN1 runs no command
	# under any trace id but this stage's own, which its fresh rounds' reads
	# carry (cnagent.md CN10, No converge in the background; dnagent.md
	# SH29).
	quiet=$(helper 1 cn_log_lines)
	sleep 10
	cmds=$(helper 1 "cn_cmds_since $quiet ''")
	cmds=$(printf '%s\n' "$cmds" | grep -v "^$TRACE " || true)
	[ -z "$cmds" ] ||
		die "lateflip: cn1 ran commands under trace ids of its own before" \
			"the flips: $cmds"
	dn_side 1 "$sp" "${A_MLEG[1]}" "${A_MSIDE[1]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 1 "$sp" "${A_DLEG[1]}" "${A_DSIDE[1]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 2 "$sp" "${A_MLEG[2]}" "${A_MSIDE[2]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 2 "$sp" "${A_DLEG[2]}" "${A_DSIDE[2]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	for i in 1 2; do
		leg_wait_ana 1 "$sp" "${A_MLEG[$i]}" "${CNID[1]}" "$i" optimized 20
		leg_wait_ana 1 "$sp" "${A_DLEG[$i]}" "${CNID[1]}" "$i" optimized 20
	done
	# Once the members serve, a read names both groups' absent arrays and
	# nothing else; the poll's fresh rounds start the reads.
	deadline=$((SECONDS + 15))
	while :; do
		vd=$(check_verdict 1 "$sp" "$c1" "$rev1")
		verdict_names_only "$vd" "lateflip" "md_absent:$metadev" \
			"md_absent:$datadev"
		named=0
		for m in "$metadev" "$datadev"; do
			case "$vd, " in
			"4 "*"md_absent:$m, "*) named=$((named + 1)) ;;
			esac
		done
		[ "$named" = 2 ] && break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "lateflip: 15 s after the flips CN1's check round reads" \
				"'$vd', want the absent arrays $metadev and $datadev named"
		sleep 1
	done
	log "  CN1's verdict: $vd"
	# The worker's re-send on that code: the request it holds, at the
	# revision it already sent, under the round's trace id.
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" grp_id_to_md_raid "$A_MGRP" "redund lateflip re-sent"
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "redund lateflip re-sent"
	assert_map_ok "$out" td_id_to_raid0 "$A_TD" "redund lateflip re-sent"
	assert_map_ok "$out" ns_id_to_dm_linear "$A_NS" "redund lateflip re-sent"
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "redund lateflip re-sent"
	log "  after the re-send: data md row" \
		"'$(jq_of "$out" ".cntlr_info.grp_id_to_md_raid[\"$(d16 "$A_DGRP")\"].details")'"
	# The stack is built: the re-sent converge put the ns-dev on the raid0
	# it built, and in that same converge moved the namespace optimized.
	assert_eq "$(helper 1 "dm_backing $nsdev1")" \
		"$(helper 1 "dm_devno $raid01")" \
		"redund lateflip: the re-sent converge's ns-dev maps the raid0"
	# Who did it: each array's start and the optimized group ran under the
	# stage's trace id, once, which the promotion did not use for either
	# (above), so they are the re-send's; CN1 saw two SyncupCntlr since the
	# demote, the promotion and the re-send.
	seq=$(helper 1 "cn_events $TRACE")
	for name in "$(jq_of "$mdmeta" .array_name)" \
		"$(jq_of "$mddata" .array_name)"; do
		assert_eq "$(event_cnt "$seq" "^mdadm --assemble .* --name $name ")" \
			1 "redund lateflip: the re-send's start of array $name"
	done
	assert_eq "$(event_cnt "$seq" '^write .*/ana_grpid 1$')" 1 \
		"redund lateflip: the re-send moved the namespace optimized"
	n=$(helper 1 "cn_requests_since $mark SyncupCntlr $(d16 "$sp") $(d16 "$c1")")
	assert_eq "$n" 2 \
		"lateflip: SyncupCntlr requests for cntlr $c1 on cn1 since the demote"
	# No command CN1 runs from the demote on is under a trace id of its own:
	# each is one of the stage's converges' or of its rounds' reads. The six
	# seconds with no call of the stage's cover three of the worker's
	# default intervals (DefaultHealthCheckInterval), so a re-drive paced
	# anywhere near the worker's rounds would show.
	sleep 6
	cmds=$(helper 1 "cn_cmds_since $mark ''")
	cmds=$(printf '%s\n' "$cmds" | grep -v "^$TRACE " || true)
	[ -z "$cmds" ] ||
		die "lateflip: cn1 ran commands under trace ids of its own: $cmds"
	# The wait ends: the host's path to CN1 reads optimized, a move the
	# re-send made (above).
	host_wait_ana "$hv" "$nqn" 1 optimized 30
	assert_eq "$(host_ana "$hv" "$nqn" 2)" inaccessible \
		"redund lateflip demoted primary path"
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" "redund lateflip readback"
	# Once both legs are back, a block only the newer leg holds reads as that
	# leg's ([D16]). For MiB 9 of the device only DN2's data leg holds zeros,
	# from the readonly stage's write, which reached DN2's leg alone because
	# DN1's member had been failed by hand just before it; DN1's stale leg
	# holds the degrade stage's pattern, which the readd stage resynced onto
	# it, and the failover stage's write allocated MiB 9 in
	# the thin pool, so zeros here come from a leg, never from an unwritten
	# block. The re-send's converge started the data array (above), and it
	# must run from DN2's leg, so the block reads as zeros; an array started
	# from the stale leg reads that pattern here. The cache drop before the
	# readback covers this read too: the host has not written MiB 9 since.
	assert_eq "$(helper "$hv" "zero_probe '$dev' 9 1")" zeros \
		"redund lateflip: MiB 9 reads as the newer leg's"
	make_pattern "$hv" "$WORK/probe-redund.bin" 1
	got=$(sha_range "$hv" "$WORK/probe-redund.bin" 1)
	write_range "$hv" "$WORK/probe-redund.bin" "$dev" 1 9
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 1 9)" "$got" "redund lateflip write"
	# The stale member goes back, after the MiB-9 check above, which needs
	# the array running from DN2's leg alone. md left DN1's data leg out of
	# the re-send's assembly, and it goes back in the first converge after
	# the flips whose copy source's leg row no longer reads ERROR (cnagent.md
	# CN12): the probers started at the promotion and their rounds through
	# the standby's dm-error export failed (cnagent.md CN11), so that is the
	# re-send's own converge when a probe round of DN2's data leg made after
	# the flips has passed by then, and otherwise a converge the stage
	# brings once a read names the put-back, after DN1's data leg's row
	# reads OK on such a round (cnagent.md CN30). The stage plays the worker
	# until a round answers 0 with both md rows whole, re-sending req1 at
	# most three times, none if the add went with the assembly (dnv-worker.md
	# RW4), and the put-back's add runs under $TRACE either way.
	stale=$(cn_dm_name c9 1 "$sp" "${A_DLEG[1]}")
	wait_legs_probed 1 "$sp" "$c1" 20 "lateflip: the probes before the put-back"
	resends=0
	deadline=$((SECONDS + 60))
	while :; do
		vd=$(check_verdict 1 "$sp" "$c1" "$rev1")
		out=$(cnctl 1 check-cntlr --show-info --sp "$sp" --cntlr "$c1" \
			--expect-code 4 2>/dev/null || true)
		bad=$(md_rows_bad "$out" "$A_MGRP" "$A_DGRP")
		case "$vd" in
		"0 "*) [ -z "$bad" ] && break ;;
		"4 "*)
			[ "$resends" -lt 3 ] ||
				die "lateflip: after $resends re-sends CN1's round reads '$vd'"
			cntlr_resend 1 "$req1" lateflip
			resends=$((resends + 1))
			;;
		esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "lateflip: after 60 s CN1's round reads '$vd', md rows:$bad"
		sleep 1
	done
	log "  the put-back: $resends re-send(s)"
	seq=$(helper 1 "cn_events $TRACE")
	[ "$(event_cnt "$seq" "^mdadm .* --add --failfast /dev/mapper/$stale\$")" -ge 1 ] ||
		die "lateflip: no put-back of $stale under $TRACE"
	mrd=$(helper 1 "md_member_read $stale") ||
		die "lateflip: reading the put-back member $stale failed: $mrd"
	case "$mrd" in
	*state=*in_sync*) ;;
	*) die "lateflip: the put-back member $stale reads '$mrd', want in_sync" ;;
	esac
	sleep 6
	cmds=$(helper 1 "cn_cmds_since $mark ''")
	cmds=$(printf '%s\n' "$cmds" | grep -v "^$TRACE " || true)
	[ -z "$cmds" ] ||
		die "lateflip: cn1 ran commands under trace ids of its own: $cmds"

	stage check "converge check rounds on both CNs"
	converge_check 1 "$sp" "$c1" "$rev1"
	converge_check 2 "$sp" "$c2" "$rev2"

	redund_host_cut "$sp" "$c1" "$c2" "$req1" "$req2" "$nqn" "$hv"
	rev1=${CNREV[1]}
	rev2=${CNREV[2]}

	stage mdcheck "md's check rewrites a sector that takes a write and records one that does not in the group's reading, the leg's row OK (CN12, The md check)"
	redund_md_check "$sp" "$c1" "$c2" "$req1" "$req2"

	stage teardown "empty cntlr lists, then empty side lists"
	host_disconnect "$hv" "$nqn"
	cn_drop 1
	cn_drop 2
	dn_drop 1
	dn_drop 2
	assert_no_residue "$sp"
	sshv_ok "$hv" "rm -f $WORK/pattern-redund.bin $WORK/probe-redund.bin"
}

# redund_host_cut is redund's hostcut stage (cnagent_integtest.md, Cases,
# redund; cnagent.md CN33): the host, connected to the primary on CN1 and to
# the standby on CN2, is taken off both cntlrs' lists, and both cut it. Each
# CN's debug directory lists the host's nvmet connection before its converge
# and not after it, the host's controllers of both go, and each CN's kernel
# log holds nvmet's refusal of the host's reconnect by admission behind a
# mark made before the converges; then each CN's check round, the
# SyncupCntlr re-sent while it answers the leftover code, is clean. It logs
# each converge's time and when each connection and each controller was
# gone. The revisions it converges at are the CNs' counters, which the
# caller reads after it.
redund_host_cut() { # sp c1 c2 req1 req2 nqn hv
	local sp=$1 nqn=$6 hv=$7 i conns got mark ta gone ctrl
	local -a cntlr=("" "$2" "$3") req=("" "$4" "$5")
	stage hostcut "the host taken off the list is cut on the primary and on the standby (CN33)"
	for i in 1 2; do
		conns=$(helper "$i" "nvmet_conns '$nqn'") ||
			die "hostcut: listing cn$i's nvmet connections of $nqn failed"
		got=$(conn_of "$conns" "$HOST_NQN")
		case "$got" in
		none | many)
			die "hostcut: before the cut cn$i lists $got nvmet connection of" \
				"the host to $nqn: ${conns//$'\n'/; }"
			;;
		esac
		assert_eq "$(host_state "$hv" "$nqn" "$i")" live \
			"hostcut: the host's path to cn$i before the cut"
	done
	mark="dnv-cn-it $TRACE $(date +%s%N)"
	helper 1 "kmsg_mark '$mark'"
	helper 2 "kmsg_mark '$mark'"
	ta=$(helper "$hv" now)
	for i in 1 2; do
		req_set "${req[$i]}" ".nqn_to_subsystem[\"$nqn\"].allowed_hosts = []"
		cut_converge "$i" "${req[$i]}" "$A_SS" "$HOST_NQN" "hostcut cn$i"
		gone=$(helper "$i" \
			"wait_nvmet_conn_gone '$nqn' '$HOST_NQN' $CUT_GONE_SECS") ||
			die "hostcut: cn$i's nvmet connection of the host to $nqn did not go"
		assert_eq "$(helper "$i" "allowed_hosts '$nqn'")" "" \
			"hostcut cn$i $nqn allowed_hosts"
		log "  hostcut: cn$i's converge took $CUT_MS ms (code $CUT_CODE), and" \
			"the host's nvmet connection was gone ${gone} s after it"
	done
	for i in 1 2; do
		ctrl=$(helper "$hv" "wait_path_gone '$nqn' '${IP[$i]}' $CUT_FAIL_SECS") ||
			die "hostcut: vm$hv still holds its controller of $nqn on cn$i"
		log "  hostcut: by vm$hv's clock, the host's controller of cn$i was" \
			"gone $(secs_between "$ctrl" "$ta") s after the first converge" \
			"began"
		assert_eq "$(helper "$i" "kmsg_refused '$mark' '$HOST_NQN' '$nqn'")" \
			yes "hostcut: cn$i refused the host's reconnect by admission"
	done
	for i in 1 2; do
		resync_until_clean "$i" "$sp" "${cntlr[$i]}" "${CNREV[$i]}" \
			"${req[$i]}" 30 "hostcut: cn$i's round after the cut"
		converge_check "$i" "$sp" "${cntlr[$i]}" "${CNREV[$i]}"
	done
}

# redund_md_check is redund's mdcheck stage (cnagent_integtest.md, Cases,
# redund; cnagent.md CN12, The md check). Eight sectors of DN2's data side
# fail in its export to the primary alone, inside the data region; the
# suite plays the worker and asks the primary for md's check of the data
# group (Group.md_check), then reads the cntlr until its reading names the
# request done. First the sectors fail reads and take writes: md's check
# rewrites them from DN1's leg, records no bad-block range (md counts the
# step in mismatch_cnt alone), and the leg's row stays OK.
# Then they fail writes too: the check records a bad-block range on the
# member, which the reading counts, the leg's row still OK. The
# export gets its own table back after; md keeps the range, which the
# teardown takes with the array.
redund_md_check() { # sp c1 c2 req1 req2
	local sp=$1 pidx preq pc lin sector out epoch row bad deadline grp leg2 mm
	if [ "$("$JQ" -r '.cntlr.primary // false' "$4")" = true ]; then
		pidx=1 preq=$4 pc=$2
	else
		pidx=2 preq=$5 pc=$3
	fi
	lin=$(dn_lin_name 2 "$sp" "${A_DSIDE[2]}" "$pidx")
	# The leg's first data block plus 64 KiB: past md's data offset, at a
	# 64 KiB boundary, where md's check reads in such steps.
	sector=$((RAID1_META_BLOCKS * BLOCK_SIZE / 512 + 128))
	grp=".id_to_slice[\"$(hex16 "$A_SLICE")\"].data_grp_list[0]"
	leg2=$(d16 "${A_DLEG[2]}")
	for epoch in 1000 2000; do
		if [ "$epoch" = 1000 ]; then
			helper_ok 2 "bad_sectors '$lin' $sector flakey" >/dev/null ||
				die "mdcheck: the flakey segment on $lin"
		else
			helper_ok 2 "good_sectors '$lin'" >/dev/null &&
				helper_ok 2 "bad_sectors '$lin' $sector error" >/dev/null ||
				die "mdcheck: the error segment on $lin"
		fi
		req_set "$preq" "$grp.md_check = {\"next_epoch\": \"1\", \"request_epoch\": \"$epoch\"}"
		bump_cn_rev "$pidx"
		cn_syncup_cntlr "$pidx" "$preq" >/dev/null
		deadline=$((SECONDS + 60))
		while :; do
			out=$(cnctl "$pidx" check-cntlr --fresh --revision "${CNREV[$pidx]}" \
				--show-info --sp "$sp" --cntlr "$pc")
			[ "$(jq_of "$out" "(.cntlr_info.grp_id_to_grp_info // {})[\"$(d16 "$A_DGRP")\"].md_check_done_epoch // \"0\"")" = "$epoch" ] &&
				break
			[ "$SECONDS" -lt "$deadline" ] ||
				die "mdcheck: no reading named the check of request $epoch done"
			sleep 1
		done
		row=$(jq_of "$out" ".cntlr_info.leg_id_to_leg[\"$leg2\"].status")
		bad=$(jq_of "$out" "(.cntlr_info.grp_id_to_grp_info[\"$(d16 "$A_DGRP")\"].leg_id_to_bad_blocks // {})[\"$leg2\"] // 0")
		if [ "$epoch" = 1000 ]; then
			assert_eq "$bad" 0 "mdcheck: bad-block ranges after a check that rewrote the sectors"
			assert_eq "$row" RES_STATUS_OK "mdcheck: DN2 data leg's row after a check that rewrote the sectors"
			# md counts a step it could not read on one member as a
			# mismatch. The count also takes the regions the pool never
			# wrote, which differ between the legs (cnagent.md CN12), so
			# it is a weak witness; the done reading above, which needs
			# the check run to its end with the array whole, is the proof.
			mm=$(helper "$pidx" "md_mismatch '$(cn_dm_name c9 "$pidx" "$sp" "${A_DLEG[2]}")'") ||
				die "mdcheck: reading the data array's mismatch_cnt"
			[ "$mm" -ge 8 ] ||
				die "mdcheck: mismatch_cnt after the check is '$mm', want 8 or more"
		else
			[ "$bad" -ge 1 ] ||
				die "mdcheck: bad-block ranges after a check whose rewrite failed: got '$bad', want 1 or more"
			# The ranges touch no row: the worker reads the count.
			assert_eq "$row" RES_STATUS_OK "mdcheck: DN2 data leg's row with a bad-block range"
		fi
	done
	helper_ok 2 "good_sectors '$lin'" >/dev/null ||
		die "mdcheck: putting $lin's table back"
}

# ---------------------------------------------------------------------------
# Case R — repair (cnagent_integtest.md, Cases, repair)
# ---------------------------------------------------------------------------

# req_repair renders one Repair of the A-shaped data group whose bad leg is
# badleg (architecture.md, Repair): its stage, its abort flag and its new
# leg, one req_leg.
req_repair() { # repid stage abort newleg_json badleg
	printf '{"rep_id": "%s", "grp_id": "%s", "rep_stage": "%s", "new_leg_list": [%s], "bad_leg_id_list": ["%s"], "try_to_abort": %s, "slice_id": "%s"}' \
		"$(d16 "$1")" "$(d16 "$A_DGRP")" "$2" "$4" "$(d16 "$5")" "$3" \
		"$(d16 "$A_SLICE")"
}

# repair_set puts one repair on the A-shaped data group of a request file,
# named on the group and carried in name_to_repair as a worker's fan-out
# carries it, or, with the file alone, takes the group's repair away, as a
# finish or a cancel does.
repair_set() { # file [name repid stage abort newleg_json badleg]
	local grp
	grp=".id_to_slice[\"$(hex16 "$A_SLICE")\"].data_grp_list[0]"
	if [ $# -eq 1 ]; then
		req_set "$1" "del($grp.rep_name) | del(.name_to_repair)"
		return
	fi
	req_set "$1" "$grp.rep_name = \"$2\" | .name_to_repair = {\"$2\": $(req_repair "$3" "$4" "$5" "$6" "$7")}"
}

# rep_verdict prints a reply's verdict on one repair as "<started>
# <abort_confirmed>", or "none" when the reply carries none (cnagent.md
# CN28). protojson leaves a false field out, which reads false here.
rep_verdict() { # json repid
	jq_of "$1" "(.cntlr_info.rep_id_to_repair_info // {})[\"$(d16 "$2")\"] as \$v | if \$v == null then \"none\" else \"\(\$v.started // false) \(\$v.abort_confirmed // false)\" end"
}

# rep_held prints the new legs a reply's verdict on one repair names as held
# by md in any state, ascending, comma separated, in decimal, "" for none or
# no verdict (cnagent.md CN28).
rep_held() { # json repid
	jq_of "$1" "((.cntlr_info.rep_id_to_repair_info // {})[\"$(d16 "$2")\"].held_new_leg_id_list // []) | join(\",\")"
}

# rep_refusal prints a reply's take-back refusal on one repair, the text of
# its verdict's refusal field, empty when the verdict carries none or there
# is no verdict (cnagent.md CN28).
rep_refusal() { # json repid
	jq_of "$1" "(.cntlr_info.rep_id_to_repair_info // {})[\"$(d16 "$2")\"].refusal // \"\""
}

# repair_taken_back marks the new leg of the repair a request file carries
# under <name> as taken from a retired leg, as the repair's record carries
# that leg's retired time (architecture.md, Repair). The time itself is the
# worker's, for a cancel, and the cn agent reads only that it is there.
repair_taken_back() { # file name leg
	req_set "$1" ".name_to_repair[\"$2\"].new_leg_id_to_retired_epoch = {\"$(d16 "$3")\": \"1\"}"
}

# mark_set puts the forced-start mark naming <leg> on the A-shaped data group
# of a request file, as the fan-out carries it (architecture.md, Repair),
# passing the kinds of refusal the third word names, a comma list of
# dnvctl's words (older-leg, bad-blocks, partial, copy-target), or, with
# the file alone, takes it away, as the worker's clear does (dnv-worker.md AR13). The mark's
# revision is the worker's to compare with a report, which no cn agent
# reads, so the next revision of the file stands in for it.
mark_set() { # file [leg [words]]
	local grp list="" word
	grp=".id_to_slice[\"$(hex16 "$A_SLICE")\"].data_grp_list[0]"
	if [ $# -eq 1 ]; then
		req_set "$1" "del($grp.forced_start)"
		return
	fi
	for word in $(printf '%s' "${3:-}" | tr ',' ' '); do
		case "$word" in
		older-leg | bad-blocks | partial | copy-target) ;;
		*) die "mark_set: '$word' is no override word" ;;
		esac
		list="$list${list:+, }\"FORCED_START_OVERRIDE_$(printf '%s' "$word" |
			tr 'a-z-' 'A-Z_')\""
	done
	req_set "$1" "$grp.forced_start = {\"leg_id\": \"$(d16 "$2")\", \"revision\": \"$(($("$JQ" -r .revision "$1") + 1))\", \"override_list\": [$list]}"
}

# leg_bbl <cnidx> <sp> <cntlr> <leg> — the length of the bad-block list the
# primary reads on one leg of the case's data group (InspectGrp, cnagent.md
# CN31), 0 for none. md writes such a list depending on a run's timing, so
# the stages that write a forced-start mark read it at run time: a named leg
# that carries one is refused unless the mark passes bad-blocks (cnagent.md
# CN12).
leg_bbl() {
	local out
	out=$(cnctl "$1" inspect-grp --sp "$2" --cntlr "$3" --grp "$A_DGRP") ||
		return 1
	jq_of "$out" "[.member_list[]? | select(.leg_id == \"$(d16 "$4")\")
		| (.bad_blocks // 0)][0] // 0"
}

# refused_for_list <json> — whether a reply's data group row reads the
# forced start's refusal of a named leg with a bad-block list (cnagent.md
# CN12).
refused_for_list() {
	local key
	key=$(d16 "$A_DGRP")
	[ "$(jq_of "$1" ".cntlr_info.grp_id_to_md_raid[\"$key\"].status // \"\"")" = \
		RES_STATUS_ERROR ] &&
		case "$(jq_of "$1" ".cntlr_info.grp_id_to_md_raid[\"$key\"].details // \"\"")" in
		*"carries a bad-block list"*) true ;;
		*) false ;;
		esac
}

# grp_acted prints the revision a reply's reading of one group names as the
# forced-start mark the primary acted on, 0 for none or no reading
# (cnagent.md CN28).
grp_acted() { # json grpid
	jq_of "$1" "(.cntlr_info.grp_id_to_grp_info // {})[\"$(d16 "$2")\"].forced_start_revision // \"0\""
}

# grp_reading prints a reply's reading of one group's array as "<whole>
# <leg ids in sync, ascending, comma separated, in decimal>", or "none"
# (cnagent.md CN28).
grp_reading() { # json grpid
	jq_of "$1" "(.cntlr_info.grp_id_to_grp_info // {})[\"$(d16 "$2")\"] as \$r | if \$r == null then \"none\" else \"\(\$r.whole // false) \((\$r.in_sync_leg_id_list // []) | join(\",\"))\" end"
}

# badstop_level <level> <label> — a level step of repair's badstop stage
# (repair_forced_start): both request files at SP_LEVEL_<level>, CN2's next
# revision sent and re-sent until a round reads clean. It works on
# repair_forced_start's request files, pool and rev2, which bash's dynamic
# scope hands it.
badstop_level() {
	local f
	for f in "$req1" "$req2"; do
		req_set "$f" ".sp_level = \"SP_LEVEL_$1\""
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 90 "repair badstop: $2"
}

# badstop_dropped <label> — whether a way back of repair's badstop stage
# dropped the kept list: once md holds the data array whole, neither Z nor
# O carries a bad-block list; logged either way.
badstop_dropped() {
	local exz exo
	md_wait_clean 2 "$sp" "$c2" 120 "repair badstop: $1" "$A_DGRP"
	exz=$(helper 2 "md_examine $zname") ||
		die "repair badstop: $1: examining Z failed"
	exo=$(helper 2 "md_examine $oname") ||
		die "repair badstop: $1: examining O failed"
	log "BADSTOP $1: Z '$exz', O '$exo'"
	case "$exz $exo" in
	*" bbl=0 "*" bbl=0 "*) return 0 ;;
	esac
	return 1
}

# badstop_recs sets BS_REC to how many forced-start records the cn agent
# wrote under the stage's trace (cnagent.md CN12, The forced start).
badstop_recs() {
	local rec
	rec=$(helper 2 "cn_msg $TRACE 'forced start'") ||
		die "repair badstop: reading the cn log failed"
	BS_REC=$(printf '%s\n' "$rec" | grep -c .) || true
}

# badstop_ran <label> — whether the forced start ran again since badstop_keep
# counted the trace's records: a new record, the last one naming the named
# leg and both runs, the start that keeps the list and the one that drops
# it; logged either way.
badstop_ran() {
	local rec n last
	rec=$(helper 2 "cn_msg $TRACE 'forced start'") ||
		die "repair badstop: $1: reading the cn log failed"
	n=$(printf '%s\n' "$rec" | grep -c .) || true
	last=$(printf '%s\n' "$rec" | grep . | tail -n 1 |
		"$JQ" -r '"\(.leg_id) \(.update)"' 2>/dev/null) || last=""
	log "BADSTOP $1: forced-start records $BS_REC before, $n after, the last '$last'"
	[ "$n" -gt "$BS_REC" ] && [ "$last" = "$(d16 "$BS_N") uuid,force-no-bbl" ]
}

# badstop_swap — after a forced start that dropped the named leg's list, the
# named leg and the other trade places: md refuses a new bad block on a
# member whose bad-block log a force-no-bbl start dropped, which it drops
# for good, while the other, zeroed and added again, has a new one.
badstop_swap() {
	local l=$BS_N n=$BS_NN
	BS_N=$BS_A BS_NN=$BS_AN BS_A=$l BS_AN=$n
	log "BADSTOP the named leg is now $(d16 "$BS_N") ($BS_NN)"
}

# badstop_keep <label> — the kept-list state of repair's badstop stages
# (cnagent_integtest.md, Cases, repair), made the same way before each way
# back is tried, over the named leg (BS_N, its dm name BS_NN; O, leg 1, at
# first) and the other (BS_A, BS_AN). When the named leg lists no bad
# block, one is recorded on it inside md's data, over the first bytes of
# the host's MiB 0, at the level that serves the host, whose rewrite of MiB
# 7 then writes the list into the leg's superblock: a write that covers a
# listed block and succeeds takes it off the list (raid1's "made good"), so
# the rewrite is of another MiB. The arrays stop at the level with no group
# array, and a mark naming the leg and passing bad-blocks starts the array
# from it under a new identity, whose stop the suite's mdadm makes fail
# (md_hold_arm): the row reads ERROR, the holder holds the array and the
# leg keeps its list. It works on repair_forced_start's names, which bash's
# dynamic scope hands it, and sets BS_REC to the count of the trace's
# forced-start records once that start has run.
badstop_keep() {
	local exn deadline bb loc sec st
	exn=$(helper 2 "md_examine $BS_NN") ||
		die "repair badstop: $1: examining the named leg failed"
	case "$exn" in
	*" bbl=0 "*)
		if [ "$("$JQ" -r .sp_level "$req2")" != SP_LEVEL_READWRITE ]; then
			badstop_level READWRITE "$1: the level that serves the host"
			host_wait_ana "$hv" "$nqn" 2 optimized 30
		fi
		drop_caches "$hv"
		assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" \
			"repair badstop: $1: the host's data before the bad block"
		loc=$(helper 2 "md_data_chunk $BS_NN $WORK/mib0-repair.bin") ||
			die "repair badstop: $1: finding the host's MiB 0 in the data array failed: $loc"
		sec=$((${loc% *} + ${loc#* }))
		log "BADSTOP $1: the host's MiB 0 starts at sector ${loc#* } of the data array, whose data starts at sector ${loc% *} of the named leg: the bad block goes at its sector $sec"
		sshv "$hv" "dd if=$dev of=$WORK/mib7-repair.bin bs=1M count=1 skip=7 status=none" ||
			die "repair badstop: $1: reading MiB 7 failed"
		bb=$(helper 2 "md_bad_block_add $BS_NN $sec 8") ||
			die "repair badstop: $1: recording a bad block on the named leg failed: $bb"
		write_range "$hv" "$WORK/mib7-repair.bin" "$dev" 1 7 ||
			die "repair badstop: $1: rewriting MiB 7 failed"
		deadline=$((SECONDS + 30))
		while :; do
			exn=$(helper 2 "md_examine $BS_NN") ||
				die "repair badstop: $1: examining the named leg failed"
			case "$exn" in *" bbl=0 "*) ;; *) break ;; esac
			[ "$SECONDS" -lt "$deadline" ] ||
				die "repair badstop: $1: after 30 s the named leg's superblock reads '$exn'"
			sleep 1
		done
		;;
	esac
	badstop_level NO_REDUND "$1: the level with no group array"
	assert_eq "$(helper 2 "md_array_state $BS_NN")" none \
		"repair badstop: $1: the level stops the array"
	MD_HOLD_VM=2
	assert_eq "$(helper 2 md_hold_arm)" armed "repair badstop: $1: the stop's hold"
	for f in "$req1" "$req2"; do
		mark_set "$f" "$BS_N" bad-blocks
		req_set "$f" '.sp_level = "SP_LEVEL_NO_THINPOOL"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2" --expect-code 4 2>/dev/null || true)
	assert_map_status "$out" grp_id_to_md_raid "$A_DGRP" RES_STATUS_ERROR \
		"its stop to drop the list failed" "repair badstop: $1: the start"
	assert_eq "$(helper 2 md_hold_state)" held \
		"repair badstop: $1: the process that held the array open"
	exn=$(helper 2 "md_examine $BS_NN") ||
		die "repair badstop: $1: examining the named leg after the start failed"
	case "$exn" in
	*" bbl=0 "*) die "repair badstop: $1: the named leg lost its list with its stop refused: $exn" ;;
	esac
	st=$(helper 2 "md_array_state $BS_NN")
	log "BADSTOP $1, the start from leg $(d16 "$BS_N"): '$exn', the array '$st'"
	case "$st" in none | broken | inactive) die "repair badstop: $1: the array reads '$st' after the start" ;; esac
	badstop_recs
}

# badstop_added <label> — after the converge that adds the other leg beside
# the named one in the kept-list state: the array whole and clean again,
# each leg's list as the primary reads it logged, the other's checked to
# list at least one bad block (md marks bad on a member it recovers every
# region bad on every in-sync member), and the holder ended.
badstop_added() {
	local al nl
	md_wait_clean 2 "$sp" "$c2" 120 "repair badstop: $1: the other leg added" "$A_DGRP"
	al=$(leg_bbl 2 "$sp" "$c2" "$BS_A") ||
		die "repair badstop: $1: reading the other leg's list failed"
	nl=$(leg_bbl 2 "$sp" "$c2" "$BS_N") ||
		die "repair badstop: $1: reading the named leg's list failed"
	log "BADSTOP $1, the other leg added under the list: its list $al, the named leg's $nl"
	[ "$al" -ge 1 ] ||
		die "repair badstop: $1: the other leg, added under the named leg's list, lists no bad block (the named leg's $nl)"
	assert_eq "$(helper 2 md_hold_release)" released \
		"repair badstop: $1: the holder ended"
	MD_HOLD_VM=0
}

# badstop_mark_check <label> — sets BS_ACTED to the revision of the mark the
# primary's fresh reading names as acted, BS_MARK to the revision of the
# mark the request carries and BS_ROW to the data group's row: the worker
# clears a mark once the first two match and the row reads OK
# (dnv-worker.md AR13).
badstop_mark_check() {
	local out
	out=$(cnctl 2 check-cntlr --fresh --show-info --revision "$rev2" \
		--sp "$sp" --cntlr "$c2" 2>/dev/null) ||
		die "repair badstop: $1: the fresh CheckCntlr failed"
	BS_ACTED=$(grp_acted "$out" "$A_DGRP")
	BS_MARK=$("$JQ" -r ".id_to_slice[\"$(hex16 "$A_SLICE")\"].data_grp_list[0].forced_start.revision // \"0\"" "$req2")
	BS_ROW=$(jq_of "$out" ".cntlr_info.grp_id_to_md_raid[\"$(d16 "$A_DGRP")\"].status // \"none\"")
	log "BADSTOP $1: the reading names mark $BS_ACTED as acted, the request carries mark $BS_MARK, the row reads $BS_ROW"
}

# repair_forced_start is repair's forced-start stages (cnagent_integtest.md,
# Cases, repair; cnagent.md CN12), run after its finish. It works on
# case_repair's pool, request files, host device and pattern, and moves on
# case_repair's revision counters rev1 and rev2, which bash's dynamic scope
# hands it. CN2 is the primary throughout, with leg Y (on DN1) and leg 2 (on
# DN2) in leg_list and leg 1 a retired leg; leg Z and its side are new, on
# DN2, and so are the repairs Z, V and T. Every request edit goes to both
# files, as the fan-out carries it, and CN2 alone converges until the end,
# where CN1, the standby, takes the pool as the stages leave it.
repair_forced_start() {
	local zleg=0x17 zside=0x18 zrep=0x19 vrep=0x1a trep=0x1b
	local out seq f md2dev md2name yname zname oname l2name ylin st exz exy
	local exo uuy uuo rec deadline refusal old0 newx mrd forced held
	local oline exo2 exz2 bb uuz frozen bbl ymark obbl owords ofirst
	md2dev=$(jq_of "$md2" .dev_path)
	md2name=$(jq_of "$md2" .array_name)
	yname=$(cn_dm_name c9 2 "$sp" "$yleg")
	zname=$(cn_dm_name c9 2 "$sp" "$zleg")
	oname=$(cn_dm_name c9 2 "$sp" "${A_DLEG[1]}")
	l2name=$(cn_dm_name c9 2 "$sp" "${A_DLEG[2]}")
	ylin=$(dn_lin_name 1 "$sp" "$yside" 2)
	forced="^mdadm $(md_forced_args "$md2dev" "$md2name" "(uuid|force-no-bbl)" \
		"/dev/mapper/$yname")\$"

	stage copydeath "the in-sync leg dies while md copies onto a repair's new leg"
	# The forced start's case (cnagent.md CN12): CN2's array copies slowly
	# from Y onto the new leg Z of a repair whose bad leg is leg 2, and Y
	# dies for CN2 mid-copy. The level that takes the pools away comes first,
	# so that no pool holds the array the death breaks: md stops a broken
	# array only while nothing holds it open (cnagent_integtest.md, Lab
	# facts).
	dn_pointers 2 "$sp:${A_MLEG[2]}:${A_MSIDE[2]}" \
		"$sp:${A_DLEG[2]}:${A_DSIDE[2]}" "$sp:$zleg:$zside"
	dn_side 2 "$sp" "$zleg" "$zside" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	for f in "$req1" "$req2"; do
		req_set "$f" '.sp_level = "SP_LEVEL_NO_THINPOOL"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "repair copydeath"
	assert_suppressed "$out" \
		".cntlr_info.slice_id_to_dm_pool[\"$(d16 "$A_SLICE")\"]" \
		"repair copydeath: the pool at the level with no pools"
	# Leg 2 stops serving CN2, so the repair's add takes it out (the add
	# stage's way), and serves again once md copies, so that the bad leg is
	# no late member later on (cnagent.md CN12): the forced start reads and
	# compares it but never waits for it or zeroes it.
	dn_side 2 "$sp" "${A_DLEG[2]}" "${A_DSIDE[2]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	leg_wait_ana 2 "$sp" "${A_DLEG[2]}" "${CNID[2]}" 2 non-optimized 20
	# md copies at least a minute: the data region at 1000 KiB a second.
	mrd=$(helper 2 "md_sync_speed $yname 1 1000") ||
		die "repair copydeath: slowing md's copy failed: $mrd"
	log "  md's copy slowed: $mrd"
	for f in "$req1" "$req2"; do
		repair_set "$f" rep-z "$zrep" REP_STAGE_CREATED false \
			"$(req_leg "$zleg" 2 "$(req_side "$zside" 2)")" "${A_DLEG[2]}"
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "repair copydeath: the add"
	seq=$(helper 2 "cn_events $TRACE")
	assert_before "$seq" "^mdadm $md2dev --remove /dev/mapper/$l2name\$" \
		"^mdadm $md2dev --add --failfast /dev/mapper/$zname\$" \
		"repair copydeath: leg 2 out, then the new leg added"
	# md gives the added member its place once its copy starts, which the
	# converge's own reading can come before; the reads after it see it.
	deadline=$((SECONDS + 30))
	while :; do
		out=$(cnctl 2 check-cntlr --show-info --sp "$sp" --cntlr "$c2" \
			--expect-code 4 2>/dev/null || true)
		[ "$(rep_verdict "$out" "$zrep")" = "true false" ] && break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "repair copydeath: after 30 s the verdict reads" \
				"'$(rep_verdict "$out" "$zrep")', want started"
		sleep 1
	done
	# The worker moves the repair to STARTED on that verdict.
	for f in "$req1" "$req2"; do
		repair_set "$f" rep-z "$zrep" REP_STAGE_STARTED false \
			"$(req_leg "$zleg" 2 "$(req_side "$zside" 2)")" "${A_DLEG[2]}"
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_eq "$(rep_verdict "$out" "$zrep")" "true false" \
		"repair copydeath: the verdict of the STARTED repair"
	dn_side 2 "$sp" "${A_DLEG[2]}" "${A_DSIDE[2]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	leg_wait_ana 2 "$sp" "${A_DLEG[2]}" "${CNID[2]}" 2 optimized 20
	mrd=$(helper 2 "md_member_read $zname") ||
		die "repair copydeath: md does not hold the new leg: $mrd"
	case ",$(member_field "$mrd" state)," in
	*,in_sync,*) die "repair copydeath: the copy ended before the death: $mrd" ;;
	esac
	log "  the new leg mid-copy: $mrd"
	# Y dies for CN2 alone: DN1's export of Y to CN2 errors every IO, while
	# CN2's path to it stays live and optimized.
	# md can retry the copy from the dead Y for as long as Z stays in the
	# array, the array reading write-pending and active between its reads of
	# broken, which CN12 counts as running, for minutes on end
	# (cnagent_integtest.md, Lab facts). Once it first reads broken, the
	# stage freezes md's copy (md/sync_action), which keeps it from starting
	# again, and waits until the array reads broken ten seconds in a row: a
	# converge that read a running state would act on no mark and leave it
	# waiting, and the next stages' counts would then read a converge that
	# did nothing. The agent never writes sync_action; the freeze only holds
	# still the state that md's retries keep moving, which a read's name of
	# the forced start handles in production: a read names it, or, while the
	# leg the mark names is dead, the stop of the array it begins with, only
	# once it reads no array of the group running, and the worker's re-send
	# on that code brings a converge that acts on the mark when it too reads
	# the array not running (cnagent.md CN12, CN30).
	assert_eq "$(helper 1 "dm_error_load $ylin")" loaded \
		"repair copydeath: Y's export to cn2 erroring"
	deadline=$((SECONDS + 180))
	held=0
	frozen=""
	while [ "$held" -lt 10 ]; do
		st=$(helper 2 "md_array_state $zname") ||
			die "repair copydeath: reading the array of the new leg failed"
		if [ "$st" = broken ] && [ -z "$frozen" ]; then
			frozen=$(helper 2 "md_sync_action $zname frozen") ||
				die "repair copydeath: freezing md's copy failed: $frozen"
			log "  md's copy frozen: $frozen"
		fi
		if [ "$st" = broken ]; then
			held=$((held + 1))
		else
			held=0
		fi
		[ "$SECONDS" -lt "$deadline" ] ||
			die "repair copydeath: after 180 s the array of the new leg" \
				"reads '$st', want broken ten seconds in a row"
		sleep 1
	done
	exz=$(helper 2 "md_examine $zname") ||
		die "repair copydeath: examining the new leg failed: $exz"
	log "  the new leg's superblock: $exz"
	case "$exz" in
	none | *" recovery=none "*)
		die "repair copydeath: the half-copied new leg's superblock reads" \
			"'$exz', want a recovery offset"
		;;
	esac

	stage refuse "a forced start from the half-copied new leg is refused, nothing zeroed"
	# The mark names Z. The forced start stops the broken array first, which
	# serves nothing and holds its members, then finds Z's superblock no
	# full member's (cnagent.md CN12): the group's row reads ERROR, and no
	# superblock is zeroed and no array assembled.
	for f in "$req1" "$req2"; do mark_set "$f" "$zleg"; done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_status "$out" grp_id_to_md_raid "$A_DGRP" RES_STATUS_ERROR \
		"is not a full member: recovery offset" "repair refuse"
	seq=$(helper 2 "cn_events $TRACE")
	assert_eq "$(event_cnt "$seq" '^mdadm --stop /dev/md')" 1 \
		"repair refuse: the stop of the broken array"
	assert_eq "$(event_cnt "$seq" '^mdadm --zero-superblock ')" 0 \
		"repair refuse: superblocks zeroed"
	assert_eq "$(event_cnt "$seq" '^mdadm --assemble ')" 0 \
		"repair refuse: assemblies"
	assert_eq "$(helper 2 "md_array_state $zname")" none \
		"repair refuse: the broken array stopped"
	exz=$(helper 2 "md_examine $zname") ||
		die "repair refuse: examining the new leg failed: $exz"
	case "$exz" in
	none | *" recovery=none "*)
		die "repair refuse: the new leg's superblock reads '$exz' after the" \
			"stop, want its recovery offset kept"
		;;
	esac

	stage forced "Y back, a forced start from it restores the group"
	# Y comes back: DN1's next converge of its side puts its own table back.
	# The mark names Y now. The forced start reads it, zeroes Z, which the
	# group keeps as the STARTED repair's new leg (leg 2, the bad leg, is
	# read and compared but never zeroed: its change count is below Y's, as
	# the repair's add took it out of the array before Z's copy raised Y's
	# count), and starts the array
	# from Y alone under a new identity,
	# then the repair's add adds the blank Z, which md copies whole
	# (cnagent.md CN12).
	dn_side 1 "$sp" "$yleg" "$yside" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	case "$(helper 1 "dm_table $ylin")" in
	*" linear "*) ;;
	*) die "repair forced: DN1's export of Y to cn2 is not its linear again" ;;
	esac
	exy=$(helper 2 "md_examine $yname") ||
		die "repair forced: examining Y failed: $exy"
	log "  Y's superblock: $exy"
	# Y feeds Z's copy only once its leg row stops reading ERROR, which its
	# prober's next round on the restored export brings (cnagent.md CN11,
	# CN12); a converge before that starts the array and leaves Z's add to a
	# later converge, which a read's name of the add brings once Y's row
	# reads OK (cnagent.md CN30).
	leg_wait_not_error 2 "$sp" "$c2" "$yleg" 30 "repair forced: Y's probe"
	# The inspect and its dry run (cnagent.md CN31) say what the
	# start below does, running no mdadm command: Z zeroed under the uuid
	# update. Y's read matches md's own examine of it. Y written back while
	# still dead carries no bad-block list by the case's design; one that
	# carries a list all the same is refused unless the mark passes
	# bad-blocks (cnagent.md CN12), which the dry run shows first, listing
	# it, and the mark then passes it, the choice read at run time.
	bbl=$(leg_bbl 2 "$sp" "$c2" "$yleg") ||
		die "repair forced: reading Y's bad-block list failed"
	log "  Y's bad-block list: $bbl entries"
	out=$(cnctl 2 inspect-grp --sp "$sp" --cntlr "$c2" --grp "$A_DGRP" \
		--leg "$yleg")
	log "  the inspect: $out"
	ymark=""
	if [ "$bbl" -gt 0 ]; then
		case "$(jq_of "$out" '.dry_run.refusal // ""')" in
		*"carries a bad-block list"*) ;;
		*) die "repair forced: the dry run with no override does not refuse Y's list" ;;
		esac
		assert_eq "$(jq_of "$out" '[.dry_run.refusal_list[]?.override] | join(",")')" \
			FORCED_START_OVERRIDE_BAD_BLOCKS "repair forced: the dry run's list"
		out=$(cnctl 2 inspect-grp --sp "$sp" --cntlr "$c2" --grp "$A_DGRP" \
			--leg "$yleg" --override bad-blocks)
		ymark=bad-blocks
	fi
	assert_eq "$(jq_of "$out" '.dry_run.refusal // ""')" "" \
		"repair forced: the dry run's refusal"
	assert_eq "$(jq_of "$out" '(.dry_run.zero_leg_id_list // []) | join(",")')" \
		"$(d16 "$zleg")" "repair forced: the dry run's zeroed legs"
	if [ "$bbl" -gt 0 ]; then
		assert_eq "$(jq_of "$out" '.dry_run.update // ""')" uuid,force-no-bbl \
			"repair forced: the dry run's update"
	else
		assert_eq "$(jq_of "$out" '.dry_run.update // ""')" uuid \
			"repair forced: the dry run's update"
	fi
	uuy=${exy#* uuid=}
	uuy=${uuy%% *}
	assert_eq "$(jq_of "$out" "[.member_list[] | select(.leg_id == \"$(d16 "$yleg")\")
		| \"\(.uuid) \(.events)\"][0]")" "$uuy ${exy##*events=}" \
		"repair forced: the inspect's read of Y against md's examine"
	seq=$(helper 2 "cn_events $TRACE")
	assert_eq "$(event_cnt "$seq" '^mdadm ')" 0 \
		"repair forced: mdadm commands of the inspect"
	for f in "$req1" "$req2"; do mark_set "$f" "$yleg" $ymark; done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "repair forced"
	seq=$(helper 2 "cn_events $TRACE")
	assert_before "$seq" "^readsb /dev/mapper/$yname off=4096 " \
		"$(md_zero_re "$zname")" \
		"repair forced: Y read, then Z zeroed"
	assert_before "$seq" "$(md_zero_re "$zname")" \
		"$forced" "repair forced: Z zeroed, then the start from Y"
	assert_before "$seq" "$forced" \
		"^mdadm $md2dev --add --failfast /dev/mapper/$zname\$" \
		"repair forced: the start from Y, then Z added"
	assert_eq "$(event_cnt "$seq" '^mdadm --zero-superblock ')" 1 \
		"repair forced: superblocks zeroed"
	rec=$(helper 2 "cn_msg $TRACE 'forced start'") ||
		die "repair forced: reading the cn log failed"
	log "  the forced start record: $rec"
	assert_eq "$(printf '%s\n' "$rec" | "$JQ" -sr \
		'map("\(.leg_id) \(.zeroed | map(tostring) | join(","))") | join(";")')" \
		"$(d16 "$yleg") $(d16 "$zleg")" "repair forced: the forced start record"
	md_wait_clean 2 "$sp" "$c2" 120 "repair forced" "$A_DGRP"
	out=$(cnctl 2 check-cntlr --fresh --revision "$rev2" --show-info \
		--sp "$sp" --cntlr "$c2")
	assert_eq "$(grp_reading "$out" "$A_DGRP")" \
		"true $(d16 "$yleg"),$(d16 "$zleg")" \
		"repair forced: the restored array's reading"
	assert_eq "$(rep_verdict "$out" "$zrep")" "true false" \
		"repair forced: the verdict"
	assert_eq "$(rep_held "$out" "$zrep")" "$(d16 "$zleg")" \
		"repair forced: the new leg md holds"
	# The read names the mark this agent process acted on, which the
	# worker's clear asks for (cnagent.md CN28; dnv-worker.md AR13).
	assert_eq "$(grp_acted "$out" "$A_DGRP")" \
		"$("$JQ" -r "$grp.forced_start.revision" "$req2")" \
		"repair forced: the acted mark on the read"
	# The worker's clear (dnv-worker.md AR13), the row OK with Y in sync;
	# then the pools back and the host's data unchanged.
	for f in "$req1" "$req2"; do
		mark_set "$f"
		req_set "$f" '.sp_level = "SP_LEVEL_READWRITE"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" slice_id_to_dm_pool "$A_SLICE" "repair forced: the pool"
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "repair forced"
	assert_eq "$(grp_acted "$out" "$A_DGRP")" 0 \
		"repair forced: the acted mark after the clear"
	host_wait_ana "$hv" "$nqn" 2 optimized 30
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" "repair forced readback"
	# The finish: Z in leg 2's place, leg 2 a retired leg.
	for f in "$req1" "$req2"; do
		req_set "$f" "$grp.leg_list[1] = $(req_leg "$zleg" 1 "$(req_side "$zside" 2)")"
		repair_set "$f"
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 "repair forced finish"

	stage restore "a forced start from a retired leg restores its older copy"
	# A forced start from an older copy, so that a retired leg holds data
	# newer than the array: new data X over MiB 0 on Y and Z; the level that
	# stops group arrays, then a repair whose bad leg is Y takes leg 1, a
	# retired leg that holds the copy from before X, back as its new leg O,
	# and a forced start from O restores that copy; at the finish Y, holding
	# X, is a retired leg (cnagent.md CN12).
	old0=$(sha_range "$hv" "$WORK/pattern-repair.bin" 1)
	make_pattern "$hv" "$WORK/probe-repair.bin" 1
	newx=$(sha_range "$hv" "$WORK/probe-repair.bin" 1)
	write_range "$hv" "$WORK/probe-repair.bin" "$dev" 1 0
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 1)" "$newx" "repair restore: X readback"
	for f in "$req1" "$req2"; do
		req_set "$f" '.sp_level = "SP_LEVEL_NO_REDUND"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 \
		"repair restore: the level with no group array"
	assert_eq "$(helper 2 "md_array_state $yname")" none \
		"repair restore: the level stops the array"
	dn_side 1 "$sp" "${A_DLEG[1]}" "${A_DSIDE[1]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	for f in "$req1" "$req2"; do
		repair_set "$f" rep-v "$vrep" REP_STAGE_CREATED false \
			"$(req_leg "${A_DLEG[1]}" 2 "$(req_side "${A_DSIDE[1]}" 1)")" \
			"$yleg"
		repair_taken_back "$f" rep-v "${A_DLEG[1]}"
		mark_set "$f" "${A_DLEG[1]}"
		req_set "$f" '.sp_level = "SP_LEVEL_NO_THINPOOL"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	# O may carry a bad-block list from its time in the array; the start
	# then refuses it unless the mark passes bad-blocks and, O being the
	# open repair's new leg, copy-target too, and zeroes nothing, and the
	# mark goes again passing both (cnagent.md CN12), the choice read at
	# run time. Z, the other leg, is of another identity, so no older-leg
	# refusal arises; nor from Y, the repair's bad leg, which the start
	# compares while it serves: it holds newer data, but under the earlier
	# forced start's identity, not O's.
	if refused_for_list "$out"; then
		log "  O carries a bad-block list: the start refused, then passed"
		seq=$(helper 2 "cn_events $TRACE")
		assert_eq "$(event_cnt "$seq" '^mdadm --zero-superblock ')" 0 \
			"repair restore: superblocks zeroed by the refused start"
		for f in "$req1" "$req2"; do
			mark_set "$f" "${A_DLEG[1]}" bad-blocks,copy-target
		done
		bump_cn_rev 2
		rev2=${CNREV[2]}
		out=$(cn_syncup_cntlr 2 "$req2")
	fi
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "repair restore: the start from O"
	seq=$(helper 2 "cn_events $TRACE")
	assert_before "$seq" "$(md_zero_re "$zname")" \
		"^mdadm $(md_forced_args "$md2dev" "$md2name" "(uuid|force-no-bbl)" \
			"/dev/mapper/$oname")\$" \
		"repair restore: Z zeroed, then the start from O"
	assert_eq "$(event_cnt "$seq" '^mdadm --zero-superblock ')" 1 \
		"repair restore: superblocks zeroed, Y's left as it is"
	assert_eq "$(rep_verdict "$out" "$vrep")" "true false" \
		"repair restore: the verdict on the repair from O"
	md_wait_clean 2 "$sp" "$c2" 120 "repair restore: the start from O" "$A_DGRP"
	out=$(cnctl 2 check-cntlr --fresh --revision "$rev2" --show-info \
		--sp "$sp" --cntlr "$c2")
	assert_eq "$(grp_reading "$out" "$A_DGRP")" \
		"true $(d16 "${A_DLEG[1]}"),$(d16 "$zleg")" \
		"repair restore: the array started from O"
	# The worker's clear, its STARTED move and the finish: O in Y's place,
	# Y a retired leg; then the pools back, MiB 0 the copy from before X.
	for f in "$req1" "$req2"; do
		mark_set "$f"
		req_set "$f" "$grp.leg_list[0] = $(req_leg "${A_DLEG[1]}" 0 "$(req_side "${A_DSIDE[1]}" 1)")"
		repair_set "$f"
		req_set "$f" '.sp_level = "SP_LEVEL_READWRITE"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 \
		"repair restore: the finish of the repair from O"
	host_wait_ana "$hv" "$nqn" 2 optimized 30
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 1)" "$old0" \
		"repair restore: MiB 0 restored from O"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" \
		"repair restore: the copy from before X"

	stage takeback "a take-back of the retired leg of another identity is refused"
	# The take-back of Y, with a repair whose bad leg Z stops serving CN2:
	# the add's conditions hold, and the check refuses Y, whose superblock
	# carries the identity the forced start from Y gave the array, while the
	# array runs under the one the restore's forced start from O gave it, so
	# Y may hold data the array lacks. Nothing changes in the array, the
	# refusal is in the verdict, and a read reports it too and names nothing
	# (cnagent.md CN12, CN28, CN30).
	dn_side 2 "$sp" "$zleg" "$zside" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	leg_wait_ana 2 "$sp" "$zleg" "${CNID[2]}" 2 non-optimized 20
	wait_legs_probed 2 "$sp" "$c2" 20 "repair takeback"
	for f in "$req1" "$req2"; do
		repair_set "$f" rep-t "$trep" REP_STAGE_CREATED false \
			"$(req_leg "$yleg" 2 "$(req_side "$yside" 1)")" "$zleg"
		repair_taken_back "$f" rep-t "$yleg"
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "repair takeback: the refusal"
	seq=$(helper 2 "cn_events $TRACE")
	# The check's two superblock reads, Y's and then O's, are the positive
	# control of the count below: the stream holds the refusing converge's
	# records.
	assert_before "$seq" "^readsb /dev/mapper/$yname off=4096 " \
		"^readsb /dev/mapper/$oname off=4096 " \
		"repair takeback: Y read, then O"
	assert_eq "$(event_cnt "$seq" "^mdadm $md2dev ")" 0 \
		"repair takeback: mdadm commands against the data array"
	assert_eq "$(rep_verdict "$out" "$trep")" "false false" \
		"repair takeback: the verdict on the refused repair"
	refusal=$(rep_refusal "$out" "$trep")
	log "  the refusal: $refusal"
	case "$refusal" in
	*"taken from a retired leg carries another array's superblock"*) ;;
	*) die "repair takeback: the verdict's refusal reads '$refusal'" ;;
	esac
	exy=$(helper 2 "md_examine $yname") || die "repair takeback: examining Y failed"
	exo=$(helper 2 "md_examine $oname") || die "repair takeback: examining O failed"
	log "  Y: $exy; O: $exo"
	uuy=${exy#* uuid=}
	uuy=${uuy%% *}
	uuo=${exo#* uuid=}
	uuo=${uuo%% *}
	[ "$uuy" != "$uuo" ] ||
		die "repair takeback: Y and O both carry the identity $uuy"
	# The refusal names Y with its identity, which nothing writes while md
	# does not hold Y, and the leg that keeps the data with the array's, as
	# mdadm's examine reads both (cnagent.md CN28).
	assert_eq "$refusal" "leg $yleg taken from a retired leg carries another array's superblock, $uuy, not the $uuo of leg ${A_DLEG[1]}: it may hold data the array lacks" \
		"repair takeback: the refusal's text"
	# A read tests the add's conditions as a read can, Y's own leg row OK
	# among them (cnagent.md CN30), so it reports the refusal once Y's
	# prober, which the converge started, has read its leg.
	wait_legs_probed 2 "$sp" "$c2" 30 "repair takeback: Y's probe"
	out=$(cnctl 2 check-cntlr --fresh --revision "$rev2" --show-info \
		--sp "$sp" --cntlr "$c2") ||
		die "repair takeback: the read's verdict is not clean: $out"
	# The read reads both superblocks again and reports the converge's
	# refusal word for word, though md may have raised the array's count in
	# between, as when it fails the bad leg Z on an IO.
	assert_eq "$(rep_refusal "$out" "$trep")" "$refusal" \
		"repair takeback: the read's refusal"
	# The converge took Z out of nothing: md still holds it, though md
	# itself may have failed it on an IO since its export to CN2 errors.
	mrd=$(helper 2 "md_member_read $zname") ||
		die "repair takeback: md does not hold the bad leg Z: $mrd"
	log "  the bad leg Z: $mrd"
	if helper 2 "md_member_of $yname" >/dev/null 2>&1; then
		die "repair takeback: md holds Y"
	fi
	# The abort, confirmed since md holds nothing on Y, and the cancel: Y a
	# retired leg again, Z serving again.
	for f in "$req1" "$req2"; do
		repair_set "$f" rep-t "$trep" REP_STAGE_CREATED true \
			"$(req_leg "$yleg" 2 "$(req_side "$yside" 1)")" "$zleg"
		repair_taken_back "$f" rep-t "$yleg"
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_eq "$(rep_verdict "$out" "$trep")" "false true" \
		"repair takeback: the abort's verdict"
	assert_eq "$(rep_refusal "$out" "$trep")" "" \
		"repair takeback: the aborting repair's refusal"
	for f in "$req1" "$req2"; do repair_set "$f"; done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 \
		"repair takeback: the cancel"
	dn_side 2 "$sp" "$zleg" "$zside" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	leg_wait_ana 2 "$sp" "$zleg" "${CNID[2]}" 2 optimized 20
	# A Z that md failed is put back once its leg can take it, its own leg
	# row OK, the read's verdict naming it (cnagent.md CN12, CN30).
	deadline=$((SECONDS + 60))
	while :; do
		out=$(cnctl 2 check-cntlr --show-info --sp "$sp" --cntlr "$c2" \
			--expect-code 4 2>/dev/null || true)
		st=$(jq_of "$out" \
			".cntlr_info.leg_id_to_leg[\"$(d16 "$zleg")\"].status // \"ABSENT\"")
		[ "$st" = RES_STATUS_OK ] && break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "repair takeback: after 60 s Z's leg row reads $st"
		sleep 1
	done
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 \
		"repair takeback: Z put back"
	md_wait_clean 2 "$sp" "$c2" 120 "repair takeback: Z back" "$A_DGRP"
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" \
		"repair takeback: the restored copy after the cancel"
	stage badblocks "a forced start drops the named leg's bad-block list"
	# Z, in sync beside O, gets a bad block of its own through md, which
	# writes it into Z's superblock; with the arrays stopped, a mark naming
	# Z starts the array from it under a new identity, a start that keeps the
	# list, so the forced start stops it and starts it again with the list
	# dropped (cnagent.md CN12, the forced start). O and Z carry the same
	# change count, so only Z's list asks for an override (badstart).
	bb=$(helper 2 "md_bad_block_add $zname 4096 8") ||
		die "repair badblocks: recording a bad block on Z failed: $bb"
	log "  Z's bad blocks in md: $bb"
	# A write after which md writes the superblocks, away from the bad block:
	# MiB 0 again, its own bytes.
	sshv "$hv" "dd if=$dev of=$WORK/mib0-repair.bin bs=1M count=1 status=none" ||
		die "repair badblocks: reading MiB 0 failed"
	write_range "$hv" "$WORK/mib0-repair.bin" "$dev" 1 0 ||
		die "repair badblocks: rewriting MiB 0 failed"
	deadline=$((SECONDS + 30))
	while :; do
		exz=$(helper 2 "md_examine $zname") ||
			die "repair badblocks: examining Z failed"
		case "$exz" in *" bbl=0 "*) ;; *) break ;; esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "repair badblocks: after 30 s Z's superblock reads" \
				"'$exz', want its bad block"
		sleep 1
	done
	log "  Z's superblock: $exz"
	for f in "$req1" "$req2"; do
		req_set "$f" '.sp_level = "SP_LEVEL_NO_REDUND"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 \
		"repair badblocks: the level with no group array"
	assert_eq "$(helper 2 "md_array_state $zname")" none \
		"repair badblocks: the level stops the array"
	exz=$(helper 2 "md_examine $zname") ||
		die "repair badblocks: examining Z after the stop failed"
	case "$exz" in
	*" bbl=0 "*) die "repair badblocks: the stop dropped Z's list: $exz" ;;
	esac

	stage badstart "the forced start from the leg with the list is refused, then passed, and drops it"
	# Under a trace of its own, so that the counts and the order below read
	# the forced start's converges alone, never the stop the level made.
	# With no override the start refuses Z for its list and zeroes nothing,
	# and the dry run says so and lists the list alone; passing bad-blocks
	# it goes on (cnagent.md CN12).
	for f in "$req1" "$req2"; do
		mark_set "$f" "$zleg"
		req_set "$f" '.sp_level = "SP_LEVEL_NO_THINPOOL"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_status "$out" grp_id_to_md_raid "$A_DGRP" RES_STATUS_ERROR \
		"carries a bad-block list" "repair badblocks: the refusal"
	seq=$(helper 2 "cn_events $TRACE")
	assert_eq "$(event_cnt "$seq" '^mdadm --zero-superblock ')" 0 \
		"repair badblocks: superblocks zeroed by the refused start"
	assert_eq "$(event_cnt "$seq" "^mdadm --assemble $md2dev ")" 0 \
		"repair badblocks: assemblies of the data array by the refused start"
	out=$(cnctl 2 inspect-grp --sp "$sp" --cntlr "$c2" --grp "$A_DGRP" \
		--leg "$zleg")
	case "$(jq_of "$out" '.dry_run.refusal // ""')" in
	*"carries a bad-block list"*) ;;
	*) die "repair badblocks: the dry run with no override does not refuse Z" ;;
	esac
	assert_eq "$(jq_of "$out" '[.dry_run.refusal_list[]? | "\(.override) \(.overridden // false)"] | join(",")')" \
		"FORCED_START_OVERRIDE_BAD_BLOCKS false" \
		"repair badblocks: the dry run's list with no override"
	out=$(cnctl 2 inspect-grp --sp "$sp" --cntlr "$c2" --grp "$A_DGRP" \
		--leg "$zleg" --override bad-blocks)
	assert_eq "$(jq_of "$out" '.dry_run.update // ""')" uuid,force-no-bbl \
		"repair badblocks: the dry run passing bad-blocks"
	assert_eq "$(jq_of "$out" '[.dry_run.refusal_list[]? | "\(.override) \(.overridden // false)"] | join(",")')" \
		"FORCED_START_OVERRIDE_BAD_BLOCKS true" \
		"repair badblocks: the dry run's list passing bad-blocks"
	for f in "$req1" "$req2"; do
		mark_set "$f" "$zleg" bad-blocks
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" \
		"repair badblocks: the start from Z"
	seq=$(helper 2 "cn_events $TRACE")
	[ "$(event_cnt "$seq" "^readsb /dev/mapper/$zname ")" -ge 2 ] ||
		die "repair badblocks: Z's superblock and list not both read"
	assert_before "$seq" "$(md_zero_re "$oname")" \
		"^mdadm $(md_forced_args "$md2dev" "$md2name" uuid \
			"/dev/mapper/$zname")\$" \
		"repair badblocks: O zeroed, then the start from Z"
	assert_before "$seq" "^mdadm $(md_forced_args "$md2dev" "$md2name" uuid \
		"/dev/mapper/$zname")\$" "^mdadm --stop /dev/md" \
		"repair badblocks: the start, then its stop"
	assert_before "$seq" "^mdadm --stop /dev/md" \
		"^mdadm $(md_forced_args "$md2dev" "$md2name" force-no-bbl \
			"/dev/mapper/$zname")\$" \
		"repair badblocks: the stop, then the start without the list"
	assert_before "$seq" "^mdadm $(md_forced_args "$md2dev" "$md2name" \
		force-no-bbl "/dev/mapper/$zname")\$" \
		"^mdadm $md2dev --add --failfast /dev/mapper/$oname\$" \
		"repair badblocks: the start without the list, then O added"
	rec=$(helper 2 "cn_msg $TRACE 'forced start'") ||
		die "repair badblocks: reading the cn log failed"
	assert_eq "$(printf '%s\n' "$rec" | "$JQ" -sr \
		'map("\(.leg_id) \(.update)") | join(";")')" \
		"$(d16 "$zleg") uuid,force-no-bbl" \
		"repair badblocks: the forced start record"
	md_wait_clean 2 "$sp" "$c2" 120 "repair badblocks" "$A_DGRP"
	exz=$(helper 2 "md_examine $zname") ||
		die "repair badblocks: examining Z after the start failed"
	log "  Z's superblock after the start: $exz"
	case "$exz" in
	*" bbl=0 "*) ;;
	*) die "repair badblocks: Z keeps its list after the start: $exz" ;;
	esac
	for f in "$req1" "$req2"; do
		mark_set "$f"
		req_set "$f" '.sp_level = "SP_LEVEL_READWRITE"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" slice_id_to_dm_pool "$A_SLICE" \
		"repair badblocks: the pool"
	host_wait_ana "$hv" "$nqn" 2 optimized 30
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" \
		"repair badblocks: the host's data"

	stage badstop "a forced start whose stop is refused keeps the named leg's list, a leg added after it gets a copy and a host read over it fails; way 1, the mark kept"
	# The way back of a stop that fails (cnagent.md, Known limits): the named
	# leg, O at first, the member badstart added, whose superblock still
	# keeps a bad-block log (Z's start dropped Z's), gets a bad block inside
	# md's data, over the host's MiB 0, and a mark naming it and passing
	# bad-blocks starts the array from it under a new identity, the start
	# that keeps the list, whose stop the case makes fail for real
	# (badstop_keep), and the re-send adds the other leg: the suite's mdadm,
	# first in the cn agent's PATH, holds the array open from a process of
	# its own before it runs the stop once its flag stands (md_hold_arm), and
	# md refuses a stop of an array that is open. Then each way back is tried
	# from that same state, one a stage, and what each does is asserted: the
	# mark kept, the level stepped down and up (here); the mark cancelled as
	# the operator cancels it, the level stepped down and up (badclear); a new
	# mark while the row reads ERROR, then the level stepped down and up
	# (badwindow); mdadm's own drop of both lists at the level with no group
	# array (badmdadm). A way that drops the lists by a forced start drops
	# the named leg's log with them, so the other leg is named next
	# (badstop_swap).
	local BS_N=${A_DLEG[1]} BS_NN=$oname BS_A=$zleg BS_AN=$zname
	local BS_REC=0 BS_ACTED BS_MARK BS_ROW rd
	badstop_keep "way 1"
	# The re-send the worker makes on the row's code: the array runs, so the
	# standing mark does not act, and the converge adds Z, which the start
	# zeroed, and md copies onto Z the regions O holds bad as bad. The start
	# whose stop failed is not done, so the reading names no acted mark and
	# the worker keeps the mark (cnagent.md CN12; dnv-worker.md AR13).
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	badstop_added "way 1"
	badstop_mark_check "way 1, the re-send"
	[ "$BS_ROW" = RES_STATUS_OK ] && [ "$BS_ACTED" = 0 ] ||
		die "repair badstop: way 1: the worker would clear the mark of a start whose stop failed (acted $BS_ACTED, mark $BS_MARK, row $BS_ROW)"
	# What a host read meets over the kept lists, at the level that serves
	# the host with the mark still standing.
	badstop_level READWRITE "way 1: the level that serves the host, both lists kept"
	host_wait_ana "$hv" "$nqn" 2 optimized 30
	drop_caches "$hv"
	rd=$(sshv "$hv" "gnudd if=$dev of=/dev/null bs=1M count=1 iflag=direct status=none 2>&1; echo rc=\$?")
	rd=$(printf '%s' "$rd" | tr '\n' ' ')
	log "BADSTOP way 1: a host read of MiB 0 over both lists: $rd"
	case "$rd" in
	*"rc=0 "*) die "repair badstop: a host read of MiB 0 over the region both members list bad succeeded: $rd" ;;
	esac
	badstop_level NO_THINPOOL "way 1: back to the level with no thin pool"
	badstop_level NO_REDUND "way 1, down"
	badstop_level NO_THINPOOL "way 1, up with the mark kept"
	badstop_dropped "way 1, the mark kept" ||
		die "repair badstop: way 1, the mark kept, left a list"
	badstop_ran "way 1, the mark kept" ||
		die "repair badstop: way 1: the standing mark did not start the array again from the named leg"
	badstop_swap

	stage badclear "the mark cancelled by the operator, the level stepped down and up, keeps both lists"
	# Once the re-send has added the other leg the row reads OK and the
	# reading names no acted mark, so the worker keeps the mark; the
	# operator cancels it, and with no mark the level step assembles the
	# array again from both members, whose lists stay, and the row reads
	# OK, over which the gateway takes no new mark (architecture.md,
	# Repairs, ForceStartGroup).
	badstop_keep "way 2 outside the window"
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	badstop_added "way 2 outside the window"
	badstop_mark_check "way 2 outside the window, the re-send"
	[ "$BS_ROW" = RES_STATUS_OK ] && [ "$BS_ACTED" = 0 ] ||
		die "repair badstop: way 2 outside the window: the worker would clear the mark of a start whose stop failed (acted $BS_ACTED, mark $BS_MARK, row $BS_ROW)"
	for f in "$req1" "$req2"; do
		mark_set "$f"
	done
	badstop_level NO_REDUND "way 2 outside the window, down"
	badstop_level NO_THINPOOL "way 2 outside the window, up with no mark"
	! badstop_dropped "way 2 outside the window" ||
		die "repair badstop: way 2 outside the window dropped the lists"
	badstop_mark_check "way 2 outside the window, up"
	assert_eq "$BS_ROW" RES_STATUS_OK \
		"repair badstop: way 2 outside the window: the row over both lists"

	stage badwindow "a new mark while the row reads ERROR, the level stepped down and up, drops both lists"
	# Right after the failed stop the row reads ERROR, the one state of this
	# sequence in which the gateway takes a new mark, as it refuses one over a
	# row that reads OK and at the level with no group array (architecture.md,
	# Repairs, ForceStartGroup). The array runs, so the new mark does not act
	# and the converge adds the other leg; the reading names no mark of the
	# new one's revision as acted, so the worker keeps it, and it acts at
	# the next level step up.
	badstop_keep "way 2 in the window"
	for f in "$req1" "$req2"; do
		mark_set "$f" "$BS_N" bad-blocks
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	badstop_added "way 2 in the window"
	badstop_mark_check "way 2 in the window, the new mark's converge"
	[ "$BS_ACTED" != "$BS_MARK" ] ||
		die "repair badstop: way 2 in the window: the reading names the new mark $BS_MARK as acted, so the worker would clear it"
	badstop_level NO_REDUND "way 2 in the window, down"
	badstop_level NO_THINPOOL "way 2 in the window, up with the new mark"
	badstop_dropped "way 2 in the window" ||
		die "repair badstop: way 2 in the window left a list"
	badstop_ran "way 2 in the window" ||
		die "repair badstop: way 2 in the window: the new mark did not start the array again from the named leg"
	badstop_swap

	stage badmdadm "the mark cancelled, mdadm's own drop of both lists at the level with no group array"
	# The mark cancelled as the operator cancels it, at the level with no group
	# array mdadm assembles the array from both members by hand, passing
	# force-no-bbl, which drops each one's list, and stops it; the level step
	# up then assembles it as the agent does.
	badstop_keep "way 3"
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	badstop_added "way 3"
	for f in "$req1" "$req2"; do
		mark_set "$f"
	done
	badstop_level NO_REDUND "way 3, down"
	out=$(sshv 2 "mdadm --assemble $md2dev --metadata=1.2 --update=force-no-bbl /dev/mapper/$zname /dev/mapper/$oname 2>&1; echo rc=\$?; mdadm --stop $md2dev 2>&1; echo rc=\$?")
	log "BADSTOP way 3, mdadm: $(printf '%s' "$out" | tr '\n' ' ')"
	badstop_level NO_THINPOOL "way 3, up"
	badstop_dropped "way 3, mdadm's drop" ||
		die "repair badstop: way 3, mdadm's drop, left a list"
	for f in "$req1" "$req2"; do
		mark_set "$f"
		req_set "$f" '.sp_level = "SP_LEVEL_READWRITE"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" slice_id_to_dm_pool "$A_SLICE" \
		"repair badstop: the pool"
	host_wait_ana "$hv" "$nqn" 2 optimized 30
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" \
		"repair badstop: the host's data"

	stage older "a forced start from a leg older than a member it zeroes is refused unless passed"
	# O, in sync beside Z, dies for CN2 alone, and the host's write of MiB 0,
	# its own bytes again, fails it in md, so Z's superblock moves on and
	# O's stays behind. With the arrays stopped and O back, a mark naming O
	# is refused, since Z is a full member of the same array with a higher
	# change count, which holds newer data (cnagent.md CN12, the forced
	# start); a mark that passes older-leg lets the start go on, and since
	# the write changed no byte, the host reads its data unchanged.
	oline=$(dn_lin_name 1 "$sp" "${A_DSIDE[1]}" 2)
	assert_eq "$(helper 1 "dm_error_load $oline")" loaded \
		"repair older: O's export to cn2 erroring"
	write_range "$hv" "$WORK/mib0-repair.bin" "$dev" 1 0 ||
		die "repair older: the host's write failed"
	deadline=$((SECONDS + 30))
	while :; do
		mrd=$(helper 2 "md_member_read $oname" 2>/dev/null) || mrd=""
		case ",$(member_field "$mrd" state)," in *,faulty,*) break ;; esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "repair older: after 30 s md holds O as '$mrd', want faulty"
		sleep 1
	done
	for f in "$req1" "$req2"; do
		req_set "$f" '.sp_level = "SP_LEVEL_NO_REDUND"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 \
		"repair older: the level with no group array"
	dn_side 1 "$sp" "${A_DLEG[1]}" "${A_DSIDE[1]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	case "$(helper 1 "dm_table $oline")" in
	*" linear "*) ;;
	*) die "repair older: DN1's export of O to cn2 is not its linear again" ;;
	esac
	leg_wait_not_error 2 "$sp" "$c2" "${A_DLEG[1]}" 30 "repair older: O's probe"
	exo2=$(helper 2 "md_examine $oname") || die "repair older: examining O failed"
	exz2=$(helper 2 "md_examine $zname") || die "repair older: examining Z failed"
	log "  O: $exo2; Z: $exz2"
	[ "${exo2#* uuid=}" != "$exo2" ] && [ "${exz2#* uuid=}" != "$exz2" ] ||
		die "repair older: O or Z carries no superblock"
	uuo=${exo2#* uuid=}
	uuo=${uuo%% *}
	uuz=${exz2#* uuid=}
	uuz=${uuz%% *}
	assert_eq "$uuo" "$uuz" "repair older: O and Z of one array"
	[ "${exz2##*events=}" -gt "${exo2##*events=}" ] ||
		die "repair older: Z's change count is not above O's"

	stage olderstart "a mark naming the older leg is refused, then passed"
	# Under a trace of its own, as badstart is. O dies with no bad-block list
	# by the case's design; one it carries all the same, read at run time,
	# both marks pass, so that the first is refused for the older leg alone,
	# its row naming older-leg and the change count whole within the row
	# text cap, and the second goes on (cnagent.md CN12).
	obbl=$(leg_bbl 2 "$sp" "$c2" "${A_DLEG[1]}") ||
		die "repair older: reading O's bad-block list failed"
	ofirst=""
	owords=older-leg
	if [ "$obbl" -gt 0 ]; then
		log "  O carries a bad-block list of $obbl entries: both marks pass it"
		ofirst=bad-blocks
		owords=older-leg,bad-blocks
	fi
	for f in "$req1" "$req2"; do
		mark_set "$f" "${A_DLEG[1]}" "$ofirst"
		req_set "$f" '.sp_level = "SP_LEVEL_NO_THINPOOL"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_status "$out" grp_id_to_md_raid "$A_DGRP" RES_STATUS_ERROR \
		"forced start refused (older-leg): " "repair older: the refusal's kind"
	assert_map_status "$out" grp_id_to_md_raid "$A_DGRP" RES_STATUS_ERROR \
		"is a full member with md change count" "repair older: the refusal"
	seq=$(helper 2 "cn_events $TRACE")
	assert_before "$seq" "^readsb /dev/mapper/$oname off=4096 " \
		"^readsb /dev/mapper/$zname off=4096 " \
		"repair older: O read, then Z"
	assert_eq "$(event_cnt "$seq" '^mdadm --zero-superblock ')" 0 \
		"repair older: superblocks zeroed by the refused start"
	# The meta group's array, which this level builds again, is assembled
	# beside it; the data group's is not.
	assert_eq "$(event_cnt "$seq" "^mdadm --assemble $md2dev ")" 0 \
		"repair older: assemblies of the data array by the refused start"
	for f in "$req1" "$req2"; do
		mark_set "$f" "${A_DLEG[1]}" "$owords"
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" \
		"repair older: the forced start passing $owords"
	seq=$(helper 2 "cn_events $TRACE")
	assert_before "$seq" "$(md_zero_re "$zname")" \
		"^mdadm $(md_forced_args "$md2dev" "$md2name" "(uuid|force-no-bbl)" \
			"/dev/mapper/$oname")\$" \
		"repair older: Z zeroed, then the start from O"
	# The start adds the zeroed leg only beside a copy source whose row does
	# not read ERROR (cnagent.md CN12); O's row can still read the error a
	# probe round of its short death left, until its next probe (CN11), and
	# the read then names the add (CN30), so the worker's re-send is played.
	md_resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 120 "repair older" \
		"$A_DGRP"
	for f in "$req1" "$req2"; do
		mark_set "$f"
		req_set "$f" '.sp_level = "SP_LEVEL_READWRITE"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" slice_id_to_dm_pool "$A_SLICE" "repair older: the pool"
	host_wait_ana "$hv" "$nqn" 2 optimized 30
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" \
		"repair older: the host's data"

	# CN1, the standby, takes the pool as the stages leave it.
	bump_cn_rev 1
	rev1=${CNREV[1]}
	cn_syncup_cntlr 1 "$req1" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 1 "$sp" "$c1" "$rev1" "$req1" 60 \
		"repair forced: the standby"
}

# repair_reassembly is repair's re-assembly stage (cnagent_integtest.md,
# Cases, repair; cnagent.md CN12, The re-assembly), the operator's way of the
# forced-start guide: under the pool, both legs' exports to CN2 error every
# IO and a host write breaks the data group's array; the exports come back,
# and the pool, whose devices hold the array open, leaves it broken; the
# level that takes the pools away frees it, and the level step's own
# converge stops it and assembles it again, with no mark. Broken once more
# at that level, the array is named by CN2's check round, and the
# SyncupCntlr re-sent as the worker would assembles it again. The pool comes
# back and the host reads its data. It
# works on case_repair's pool, host and request files, and moves on its
# rev2, which bash's dynamic scope hands it.
repair_reassembly() {
	local f out seq grp md2dev legs leg side addr idx member vd st node mrd
	local deadline
	local -a lins=() sides=() dnidxs=() members=()
	grp=".id_to_slice[\"$(hex16 "$A_SLICE")\"].data_grp_list[0]"
	md2dev=$(jq_of "$md2" .dev_path)

	stage reassembly "a broken array whose legs come back is assembled again once the level frees it, with no mark"
	md_wait_clean 2 "$sp" "$c2" 120 "repair reassembly" "$A_DGRP"
	legs=$("$JQ" -r "$grp.leg_list[] | [.leg_id,
		.side_list[0].side_id, .side_list[0].addr_port] | @tsv" "$req2")
	while IFS=$'\t' read -r leg side addr; do
		case "$addr" in
		"${IP[1]}:"*) idx=1 ;;
		"${IP[2]}:"*) idx=2 ;;
		*) die "repair reassembly: leg $leg's side is on no lab DN: $addr" ;;
		esac
		lins+=("$(dn_lin_name "$idx" "$sp" "$side" 2)")
		sides+=("$leg $side")
		dnidxs+=("$idx")
		members+=("$(cn_dm_name c9 2 "$sp" "$leg")")
	done <<<"$legs"
	[ "${#members[@]}" = 2 ] ||
		die "repair reassembly: the data group has ${#members[@]} legs, want 2"
	# Both exports to CN2 error every IO, then a host write fails on both
	# members: md fails the first and marks the array broken at the second,
	# the last one in sync (cnagent.md CN29). The write goes to a region the
	# host wrote already, so the thin pool maps nothing new, and with both
	# exports erroring nothing of it lands.
	for idx in 0 1; do
		assert_eq "$(helper "${dnidxs[$idx]}" "dm_error_load ${lins[$idx]}")" \
			loaded "repair reassembly: ${lins[$idx]} erroring"
	done
	assert_eq "$(helper "$hv" "write_probe '$dev' 0")" eio \
		"repair reassembly: the host's write"
	deadline=$((SECONDS + 60))
	while :; do
		st=$(helper 2 "md_array_state ${members[0]}") ||
			die "repair reassembly: reading the array's state failed"
		[ "$st" = broken ] && break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "repair reassembly: after 60 s the array reads '$st'"
		sleep 1
	done
	# The exports come back: each DN's next converge of its side puts its
	# own table back, and each leg's prober then passes again.
	for idx in 0 1; do
		read -r leg side <<<"${sides[$idx]}"
		dn_side "${dnidxs[$idx]}" "$sp" "$leg" "$side" 2 \
			"$RAID1_DGRP_ZERO_BYTES" "${CNID[2]}" "${CNID[1]}"
		case "$(helper "${dnidxs[$idx]}" "dm_table ${lins[$idx]}")" in
		*" linear "*) ;;
		*) die "repair reassembly: ${lins[$idx]} is not its linear again" ;;
		esac
		leg_wait_not_error 2 "$sp" "$c2" "$leg" 30 \
			"repair reassembly: leg $leg's probe"
	done
	node=$(helper 2 "md_member_of ${members[0]}") ||
		die "repair reassembly: the array's node did not read"
	node=${node%% *}
	# The pool holds the array open: a converge leaves it broken, its row
	# naming the holder, and the read names nothing for it.
	out=$(cn_syncup_cntlr 2 "$req2" --expect-code 4 2>/dev/null || true)
	assert_map_status "$out" grp_id_to_md_raid "$A_DGRP" RES_STATUS_ERROR \
		"held open by" "repair reassembly: the array the pool holds"
	vd=$(check_verdict 2 "$sp" "$c2" "$rev2")
	case "$vd" in
	*md_broken:*) die "repair reassembly: the read names the held array: $vd" ;;
	esac
	# The level that takes the pools away frees the array: the level step's
	# own converge sweeps the pool's devices before it builds the groups
	# (cnagent.md CN9), so it stops the array and assembles it again.
	for f in "$req1" "$req2"; do
		req_set "$f" '.sp_level = "SP_LEVEL_NO_THINPOOL"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 \
		"repair reassembly: the level with no pool"
	md_resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 120 \
		"repair reassembly" "$A_DGRP"
	seq=$(helper 2 "cn_events $TRACE")
	assert_before "$seq" "^mdadm --stop /dev/$node\$" \
		"^mdadm --assemble $md2dev " "repair reassembly: the stop, then the assemble"
	assert_eq "$(event_cnt "$seq" '^mdadm --zero-superblock ')" 0 \
		"repair reassembly: superblocks zeroed"
	assert_eq "$(event_cnt "$seq" '^mdadm --assemble .* --run')" 0 \
		"repair reassembly: assemblies with --run"
	for member in "${members[@]}"; do
		mrd=$(helper 2 "md_member_read $member") ||
			die "repair reassembly: $member is not in the array: $mrd"
		member_in_sync "$mrd" ||
			die "repair reassembly: $member reads $mrd, want in_sync"
	done
	# Once more at this level, with no converge to come: a write through
	# the array itself breaks it, the exports come back, and the read names
	# the array by its node (cnagent.md CN30); the SyncupCntlr the worker
	# re-sends on that code stops it and assembles it again.
	md_wait_clean 2 "$sp" "$c2" 120 "repair reassembly" "$A_DGRP"
	for idx in 0 1; do
		assert_eq "$(helper "${dnidxs[$idx]}" "dm_error_load ${lins[$idx]}")" \
			loaded "repair reassembly: ${lins[$idx]} erroring again"
	done
	assert_eq "$(helper 2 "write_probe '$md2dev' 0")" eio \
		"repair reassembly: the write through the array"
	deadline=$((SECONDS + 60))
	while :; do
		st=$(helper 2 "md_array_state ${members[0]}") ||
			die "repair reassembly: reading the array's state failed"
		[ "$st" = broken ] && break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "repair reassembly: after 60 s the array reads '$st'"
		sleep 1
	done
	# The wait is the verdict's: the read names the array once both legs'
	# probes pass again, which a wait for a clean round would take for a
	# failure.
	for idx in 0 1; do
		read -r leg side <<<"${sides[$idx]}"
		dn_side "${dnidxs[$idx]}" "$sp" "$leg" "$side" 2 \
			"$RAID1_DGRP_ZERO_BYTES" "${CNID[2]}" "${CNID[1]}"
	done
	node=$(helper 2 "md_member_of ${members[0]}") ||
		die "repair reassembly: the array's node did not read"
	node=${node%% *}
	deadline=$((SECONDS + 60))
	while :; do
		vd=$(check_verdict 2 "$sp" "$c2" "$rev2")
		case "$vd" in
		"4 "*"md_broken:/dev/$node"*) break ;;
		esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "repair reassembly: after 60 s CN2's check round reads" \
				"'$vd', want md_broken:/dev/$node"
		sleep 1
	done
	log "  CN2's verdict: $vd"
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 \
		"repair reassembly: the named array"
	md_resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 120 \
		"repair reassembly: the named array" "$A_DGRP"
	seq=$(helper 2 "cn_events $TRACE")
	[ "$(event_cnt "$seq" "^mdadm --stop /dev/$node\$")" -ge 1 ] ||
		die "repair reassembly: the named array was not stopped"
	for member in "${members[@]}"; do
		mrd=$(helper 2 "md_member_read $member") ||
			die "repair reassembly: $member is not in the array: $mrd"
		member_in_sync "$mrd" ||
			die "repair reassembly: $member reads $mrd, want in_sync"
	done
	# The pool back over the array assembled again: the host reads its data.
	for f in "$req1" "$req2"; do
		req_set "$f" '.sp_level = "SP_LEVEL_READWRITE"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2" --expect-code 4 2>/dev/null || true)
	# A commit of the pool over the broken array sets dm-thin's needs-check
	# mark in its metadata, as the lab shows, and the primary then checks the
	# metadata before it loads the pool, the converge answering the pool's
	# row PROVISIONING (cnagent.md CN13, The needs-check mark). The wait plays
	# the worker until the pool's row reads OK.
	log "  repair reassembly: the level back up answers the pool's row" \
		"$(jq_of "$out" ".cntlr_info.slice_id_to_dm_pool[\"$(d16 "$A_SLICE")\"].status")"
	pool_row_wait 2 "$sp" "$c2" "$req2" "RES_STATUS_OK RES_REASON_NONE" 120 \
		"repair reassembly: the pool back"
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 \
		"repair reassembly: the pool back"
	host_wait_ana "$hv" "$nqn" 2 optimized 30
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" \
		"repair reassembly: the host's data"
}

# repair_array_made is repair's last stage before its teardown
# (cnagent_integtest.md, Cases, repair; cnagent.md CN12, case 1): CN2 stops
# the data group's array, every member of its leg_list is zeroed by hand, as
# a forced start cut short after its zeroing leaves them, and the request
# carries the flag that the group's array has run. The primary then creates
# no array over the blank legs, which hold data, and says why. The pool is
# torn down next, so the blank legs are never served. It works on
# case_repair's pool and request files, and moves on its rev2, which bash's
# dynamic scope hands it.
repair_array_made() {
	local f out seq leg name grp md2dev
	grp=".id_to_slice[\"$(hex16 "$A_SLICE")\"].data_grp_list[0]"
	md2dev=$(jq_of "$md2" .dev_path)

	stage made "a group whose array has run gets no new array over blank legs"
	for f in "$req1" "$req2"; do
		req_set "$f" '.sp_level = "SP_LEVEL_NO_REDUND"'
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 \
		"repair made: the level with no group array"
	for leg in $("$JQ" -r "$grp.leg_list[].leg_id" "$req2"); do
		name=$(cn_dm_name c9 2 "$sp" "$leg")
		assert_eq "$(helper 2 "md_zero $name")" zeroed \
			"repair made: leg $leg's superblock zeroed"
		assert_eq "$(helper 2 "md_examine $name")" none \
			"repair made: leg $leg's superblock after the zero"
	done
	for f in "$req1" "$req2"; do
		req_set "$f" "$grp.array_made = true | .sp_level = \"SP_LEVEL_NO_THINPOOL\""
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_status "$out" grp_id_to_md_raid "$A_DGRP" RES_STATUS_ERROR \
		"has run before" "repair made: the refusal"
	seq=$(helper 2 "cn_events $TRACE")
	assert_eq "$(event_cnt "$seq" '^mdadm --create ')" 0 \
		"repair made: arrays created over the blank legs"
	assert_eq "$(event_cnt "$seq" "^mdadm --assemble $md2dev ")" 0 \
		"repair made: assemblies of the data array"
}

case_repair() {
	CASE=repair
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local sp=0x3b2 c1=0x1 c2=0x2 hv=2
	local nqn="$NQN_IT_PREFIX:r:vol1"
	local uuid=88888888-8888-4888-8888-888888888888
	local req1="$WORK/req-repair-cn1.json" req2="$WORK/req-repair-cn2.json"
	# Two new legs on DN1, the bad leg's DN: X for the aborted repair, Y for
	# the one that is finished. Ids are never reused, so the second repair
	# takes a fresh leg.
	local xleg=0x11 xside=0x12 yleg=0x13 yside=0x14 xrep=0x15 yrep=0x16
	local out dev want seq rev1 rev2 f grp md1 md1dev md2 bad xname yname
	local leg2name mrd full wsect outplace want_cmds name vd deadline named
	local built
	diag_cntlr 1 "$sp" "$c1"
	diag_cntlr 2 "$sp" "$c2"
	dev=$(host_dev "$uuid")
	grp=".id_to_slice[\"$(hex16 "$A_SLICE")\"].data_grp_list[0]"

	stage dn "the A-shaped pool's sides and both new legs' sides"
	dn_pointers 1 "$sp:${A_MLEG[1]}:${A_MSIDE[1]}" \
		"$sp:${A_DLEG[1]}:${A_DSIDE[1]}" "$sp:$xleg:$xside" "$sp:$yleg:$yside"
	dn_pointers 2 "$sp:${A_MLEG[2]}:${A_MSIDE[2]}" "$sp:${A_DLEG[2]}:${A_DSIDE[2]}"
	dn_side 1 "$sp" "${A_MLEG[1]}" "${A_MSIDE[1]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 1 "$sp" "${A_DLEG[1]}" "${A_DSIDE[1]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 1 "$sp" "$xleg" "$xside" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 1 "$sp" "$yleg" "$yside" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 2 "$sp" "${A_MLEG[2]}" "${A_MSIDE[2]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 2 "$sp" "${A_DLEG[2]}" "${A_DSIDE[2]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"

	stage cn "the pool with no repair: primary CN1, standby CN2"
	bump_cn_sync 1
	out=$(cnctl 1 syncup-cn --revision "${CNREV[1]}" --cntlr "$sp:$c1")
	assert_cn_info_ok "$out" "repair syncup-cn 1"
	bump_cn_sync 2
	out=$(cnctl 2 syncup-cn --revision "${CNREV[2]}" --cntlr "$sp:$c2")
	assert_cn_info_ok "$out" "repair syncup-cn 2"
	req_raid1 "$req1" 1 "$sp" "$c1" 0 true "$nqn" "$uuid"
	req_raid1 "$req2" 2 "$sp" "$c2" 1 false "$nqn" "$uuid"
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" grp_id_to_md_raid "$A_MGRP" "repair primary"
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "repair primary"
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "repair primary"
	# The primary reports, beside its rows, the whole flag and in-sync
	# list of each group whose row reads OK: the data array created
	# clean, both legs in sync.
	assert_eq "$(grp_reading "$out" "$A_DGRP")" \
		"true $(d16 "${A_DLEG[1]}"),$(d16 "${A_DLEG[2]}")" \
		"repair primary: the data array's reading"
	built=$out
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" ns_id_to_dm_linear "$A_NS" "repair standby"
	assert_eq "$(grp_reading "$out" "$A_DGRP")" none \
		"repair standby: a standby reads no array"
	# The worker's created flip: the failover and the forced starts, whose
	# levels take the thin pool down, build the td's thin volume again over
	# the id the host writes into, which a volume that is not created would
	# refuse (cnagent.md CN14).
	flip_created "$built" "$req1" "$req2"
	md1=$(cnctl 1 md-name --sp "$sp" --slice-idx 0 --grp-idx 0)
	md1dev=$(jq_of "$md1" .dev_path)
	bad=$(cn_dm_name c9 1 "$sp" "${A_DLEG[1]}")
	leg2name=$(cn_dm_name c9 1 "$sp" "${A_DLEG[2]}")
	xname=$(cn_dm_name c9 1 "$sp" "$xleg")
	yname=$(cn_dm_name c9 1 "$sp" "$yleg")
	host_connect "$hv" 1 "$nqn"
	host_connect "$hv" 2 "$nqn"
	helper "$hv" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" 1 optimized 20
	make_pattern "$hv" "$WORK/pattern-repair.bin" 8
	want=$(sha_range "$hv" "$WORK/pattern-repair.bin" 8)
	write_range "$hv" "$WORK/pattern-repair.bin" "$dev" 8
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" "repair readback"
	wait_legs_probed 1 "$sp" "$c1" 20 "repair primary"

	stage wait "a repair whose bad leg serves waits: its new leg connected, no member"
	# CN12, A group's repair: every cntlr connects, wraps and probes the new
	# leg as it does the group's legs; the bad leg serves with an OK row, so
	# the repair waits and the converge runs no mdadm against the data array.
	for f in "$req1" "$req2"; do
		repair_set "$f" rep-x "$xrep" REP_STAGE_CREATED false \
			"$(req_leg "$xleg" 2 "$(req_side "$xside" 1)")" "${A_DLEG[1]}"
	done
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "repair wait"
	assert_leg_pending "$out" "$xleg" "repair wait: the new leg"
	assert_eq "$(rep_verdict "$out" "$xrep")" "false false" \
		"repair wait: the verdict"
	assert_eq "$(helper 1 "dm_state $xname")" live \
		"repair wait: the new leg's wrapper"
	seq=$(helper 1 "cn_events $TRACE")
	[ "$(event_cnt "$seq" "^dmsetup create $xname ")" != 0 ] ||
		die "repair wait: no wrapper create of the new leg under this trace"
	assert_eq "$(event_cnt "$seq" "^mdadm $md1dev ")" 0 \
		"repair wait: mdadm commands against the data array"
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" leg_id_to_leg "$xleg" "repair wait: the standby's new leg"
	assert_eq "$(rep_verdict "$out" "$xrep")" none \
		"repair wait: a standby gives no verdict"
	wait_legs_probed 1 "$sp" "$c1" 20 "repair wait"

	stage abort "the abort: a new leg md holds without a place is removed, the abort confirmed"
	# md holds the new leg without a place: added by hand to the whole
	# array, it has no place to go. A converge whose request carries the
	# abort flag removes a new leg md holds without a place, failed or not,
	# before it confirms the abort (cnagent.md CN12).
	mrd=$(helper 1 "md_member_add $leg2name $xname") ||
		die "repair abort: adding the new leg by hand failed: $mrd"
	assert_eq "$(member_field "$mrd" slot)" none \
		"repair abort: the new leg added to the whole array holds a place: $mrd"
	for f in "$req1" "$req2"; do
		repair_set "$f" rep-x "$xrep" REP_STAGE_CREATED true \
			"$(req_leg "$xleg" 2 "$(req_side "$xside" 1)")" "${A_DLEG[1]}"
	done
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "repair abort"
	assert_eq "$(rep_verdict "$out" "$xrep")" "false true" \
		"repair abort: the verdict"
	seq=$(helper 1 "cn_events $TRACE")
	assert_eq "$(event_cnt "$seq" "^mdadm $md1dev --remove /dev/mapper/$xname\$")" 1 \
		"repair abort: the new leg's removal"
	assert_eq "$(event_cnt "$seq" "^mdadm $md1dev --(add|fail) ")" 0 \
		"repair abort: the abort's converge added or failed a member"
	# Backed by the verdict, which confirms only when md holds nothing on
	# the new leg: a read here that fails passes for "not held".
	if helper 1 "md_member_of $xname" >/dev/null 2>&1; then
		die "repair abort: md still holds the new leg"
	fi
	# The flag first: a converge that finds the new leg no member adds
	# nothing and confirms the abort again.
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_eq "$(rep_verdict "$out" "$xrep")" "false true" \
		"repair abort: the verdict of a converge with the flag"
	seq=$(helper 1 "cn_events $TRACE")
	assert_eq "$(event_cnt "$seq" "^mdadm $md1dev --add ")" 0 \
		"repair abort: a converge with the flag added a member"
	# The cancel takes the repair away: the cntlrs let the new leg go. Its
	# sweep's disconnect runs off the pass (cnagent.md CN10), so the request
	# is re-sent while it replies leftover, as the worker re-sends it.
	for f in "$req1" "$req2"; do repair_set "$f"; done
	bump_cn_rev 1
	rev1=${CNREV[1]}
	cn_syncup_cntlr 1 "$req1" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 1 "$sp" "$c1" "$rev1" "$req1" 60 "repair cancel cn1"
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 "repair cancel cn2"
	assert_eq "$(helper 1 "dm_state $xname")" missing \
		"repair cancel: the new leg's wrapper on cn1"

	stage add "the add: the bad leg that does not serve is failed and removed, then the new leg added and copied onto"
	# The bad leg stops serving CN1: its side's export moves its optimized
	# path to CN2, and CN1's path to it reads non-optimized, so the leg is
	# not available on CN1 (cnagent.md CN12). md learns of it only from an
	# IO to the member, so it usually still holds the bad leg in its place;
	# one md has moved out of its place is removed without a fail.
	dn_side 1 "$sp" "${A_DLEG[1]}" "${A_DSIDE[1]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	leg_wait_ana 1 "$sp" "${A_DLEG[1]}" "${CNID[1]}" 1 non-optimized 20
	mrd=$(helper 1 "md_member_read $bad") ||
		die "repair add: md does not hold the bad leg: $mrd"
	log "  the bad leg before the add: $mrd"
	outplace=0
	want_cmds=3
	if [ "$(member_field "$mrd" slot)" = none ]; then
		outplace=1
		want_cmds=2
	fi
	for f in "$req1" "$req2"; do
		repair_set "$f" rep-y "$yrep" REP_STAGE_CREATED false \
			"$(req_leg "$yleg" 2 "$(req_side "$yside" 1)")" "${A_DLEG[1]}"
	done
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "repair add"
	seq=$(helper 1 "cn_events $TRACE")
	if [ "$outplace" = 0 ]; then
		assert_before "$seq" "^mdadm $md1dev --fail /dev/mapper/$bad\$" \
			"^mdadm $md1dev --remove /dev/mapper/$bad\$" \
			"repair add: the bad leg failed, then removed"
	fi
	assert_before "$seq" "^mdadm $md1dev --remove /dev/mapper/$bad\$" \
		"^mdadm $md1dev --add --failfast /dev/mapper/$yname\$" \
		"repair add: the bad leg removed, then the new leg added"
	assert_eq "$(event_cnt "$seq" "^mdadm $md1dev ")" "$want_cmds" \
		"repair add: the converge's mdadm commands against the data array"
	# And no other mdadm command at all: not on a leg, not on the meta
	# array (cnagent_integtest.md, Cases, repair).
	assert_eq "$(event_cnt "$seq" '^mdadm ')" "$want_cmds" \
		"repair add: the converge's mdadm commands"
	if helper 1 "md_member_of $bad" >/dev/null 2>&1; then
		die "repair add: md still holds the bad leg"
	fi
	# The fan-out carries the repair to the standby too, which connects
	# and wraps the new leg and gives no verdict (cnagent.md CN12), so it
	# holds the new leg before the failover below.
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" leg_id_to_leg "$yleg" "repair add: the standby's new leg"
	assert_eq "$(rep_verdict "$out" "$yrep")" none \
		"repair add: a standby gives no verdict"
	md_wait_clean 1 "$sp" "$c1" 120 "repair add" "$A_DGRP"
	# A fresh new leg is copied whole: the sectors md wrote to it are at
	# least the array's data region.
	mrd=$(helper 1 "md_member_read $yname") ||
		die "repair add: md does not hold the new leg: $mrd"
	member_in_sync "$mrd" ||
		die "repair add: the new leg reads $mrd after the copy, want in sync"
	wsect=$(member_field "$mrd" wsect)
	full=$((RAID1_EXT2_DATA * BLOCK_SIZE / 512))
	log "  the copy wrote $wsect sectors to the new leg; the data region is $full"
	[ "$wsect" -ge "$full" ] ||
		die "repair add: the copy wrote $wsect sectors to the new leg, less" \
			"than the data region's $full"
	out=$(cnctl 1 check-cntlr --fresh --revision "$rev1" --show-info \
		--sp "$sp" --cntlr "$c1")
	assert_eq "$(rep_verdict "$out" "$yrep")" "true false" \
		"repair add: the verdict once the new leg holds a place"
	assert_eq "$(grp_reading "$out" "$A_DGRP")" \
		"true $(d16 "${A_DLEG[2]}"),$(d16 "$yleg")" \
		"repair add: the data array's reading after the copy"

	stage started "the repair STARTED: no mdadm against the data array"
	# The worker moves the repair to STARTED on that verdict. The stage's
	# own trace id keeps the add's commands out of the count.
	for f in "$req1" "$req2"; do
		repair_set "$f" rep-y "$yrep" REP_STAGE_STARTED false \
			"$(req_leg "$yleg" 2 "$(req_side "$yside" 1)")" "${A_DLEG[1]}"
	done
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	seq=$(helper 1 "cn_events $TRACE")
	assert_eq "$(event_cnt "$seq" "^mdadm $md1dev ")" 0 \
		"repair started: mdadm commands against the data array"
	assert_eq "$(rep_verdict "$out" "$yrep")" "true false" \
		"repair started: the verdict"
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" leg_id_to_leg "$yleg" \
		"repair started: the standby's new leg"
	assert_eq "$(rep_verdict "$out" "$yrep")" none \
		"repair started: a standby gives no verdict"

	stage failover "a failover assembles the new leg beside leg 2, the bad leg serving neither cntlr"
	# Host IO is quiesced from here until the new primary reports optimized.
	req_set "$req1" '.cntlr.primary = false'
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" ns_id_to_dm_linear "$A_NS" "repair demoted"
	# Every side moves its primary to CN2 but the bad leg's, which moves
	# back to CN1: CN2's path to it reads non-optimized, so the bad leg is
	# no candidate of CN2's assembly.
	dn_side 1 "$sp" "${A_MLEG[1]}" "${A_MSIDE[1]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	dn_side 1 "$sp" "$yleg" "$yside" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	dn_side 1 "$sp" "${A_DLEG[1]}" "${A_DSIDE[1]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 2 "$sp" "${A_MLEG[2]}" "${A_MSIDE[2]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	dn_side 2 "$sp" "${A_DLEG[2]}" "${A_DSIDE[2]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	leg_wait_ana 2 "$sp" "${A_MLEG[1]}" "${CNID[2]}" 1 optimized 20
	leg_wait_ana 2 "$sp" "${A_MLEG[2]}" "${CNID[2]}" 2 optimized 20
	leg_wait_ana 2 "$sp" "${A_DLEG[2]}" "${CNID[2]}" 2 optimized 20
	leg_wait_ana 2 "$sp" "$yleg" "${CNID[2]}" 1 optimized 20
	leg_wait_ana 2 "$sp" "${A_DLEG[1]}" "${CNID[2]}" 1 non-optimized 20
	req_set "$req2" '.cntlr.primary = true'
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_MGRP" "repair promoted"
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "repair promoted"
	seq=$(helper 2 "cn_events $TRACE")
	md2=$(cnctl 2 md-name --sp "$sp" --slice-idx 0 --grp-idx 0)
	# CN12: the candidates are the available leg_list legs with a
	# superblock, then the open repair's new leg with one.
	assert_eq "$(event_exact_cnt "$seq" "mdadm $(md_assemble_args \
		"$(jq_of "$md2" .dev_path)" "$(jq_of "$md2" .array_name)" \
		"/dev/mapper/$(cn_dm_name c9 2 "$sp" "${A_DLEG[2]}")" \
		"/dev/mapper/$(cn_dm_name c9 2 "$sp" "$yleg")")")" 1 \
		"repair promote: the data array started from leg 2 and the new leg"
	assert_eq "$(event_cnt "$seq" '^mdadm --create ')" 0 \
		"repair promote: no --create over existing superblocks"
	assert_eq "$(rep_verdict "$out" "$yrep")" "true false" \
		"repair promote: the verdict"
	host_wait_ana "$hv" "$nqn" 2 optimized 30
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" "repair post-failover readback"
	# The data is on the new leg: with leg 2 failed by hand the array reads
	# from the new leg alone.
	mrd=$(helper 2 "md_member_fail $(cn_dm_name c9 2 "$sp" "${A_DLEG[2]}")") ||
		die "repair failover: failing leg 2 by hand failed: $mrd"
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" \
		"repair failover: the readback from the new leg alone"
	# The verdict names leg 2 once md has moved it out of its slot and the
	# leg's row reads OK, and the re-sent SyncupCntlr puts it back
	# (cnagent.md CN12, CN30). CN2's probers started at the promotion, and a
	# leg row reads PENDING until a prober's first round (CN11): a round
	# before that names nothing and reads clean, as does any round in which
	# leg 2's row does not read OK. So a clean round proves no put-back, and
	# the wait ends only once md holds leg 2 in a slot again, not faulty:
	# each round that names leg 2 re-sends the SyncupCntlr, as the worker
	# does (dnv-worker.md RW4), and CN2 runs no converge but those re-sends,
	# so the put-back can only come from one of them.
	name=$(cn_dm_name c9 2 "$sp" "${A_DLEG[2]}")
	named=0
	vd=""
	deadline=$((SECONDS + 90))
	while :; do
		mrd=$(helper 2 "md_member_read $name" 2>/dev/null) || mrd="not held"
		case "$mrd" in
		"not held" | *" slot=none "* | *faulty*) ;;
		*) break ;;
		esac
		vd=$(check_verdict 2 "$sp" "$c2" "$rev2")
		case "$vd" in
		"4 "*"md_member:$name"*)
			named=1
			cntlr_resend 2 "$req2" "repair failover"
			;;
		esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "repair failover: after 90 s md holds leg 2 as '$mrd' and" \
				"CN2's last check round reads '$vd'"
		sleep 1
	done
	[ "$named" = 1 ] ||
		die "repair failover: leg 2 is back in a slot ($mrd) with no check" \
			"round naming md_member:$name"
	md_wait_clean 2 "$sp" "$c2" 120 "repair put back" "$A_DGRP"
	vd=$(check_verdict 2 "$sp" "$c2" "$rev2")
	case "$vd" in
	"0 "*) ;;
	*) die "repair put back: CN2's check round reads '$vd' once the array" \
		"is whole, want clean" ;;
	esac

	stage finish "the finish: the new leg in the bad leg's place, the retired leg let go"
	# FinishRepair puts the new leg at the bad leg's leg_idx and keeps the
	# bad leg as a retired leg, which no cntlr connects and whose side stays
	# on DN1 (architecture.md, Repair). md holds nothing on it, so the
	# converges let its connection and wrapper go and leave the array alone.
	for f in "$req1" "$req2"; do
		req_set "$f" "$grp.leg_list[0] = $(req_leg "$yleg" 0 "$(req_side "$yside" 1)")"
		repair_set "$f"
	done
	bump_cn_rev 2
	rev2=${CNREV[2]}
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 60 "repair finish cn2"
	bump_cn_rev 1
	rev1=${CNREV[1]}
	cn_syncup_cntlr 1 "$req1" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 1 "$sp" "$c1" "$rev1" "$req1" 60 "repair finish cn1"
	# Both cntlrs' converges run no mdadm command (cnagent_integtest.md,
	# Cases, repair); each log must hold this trace's converge, or a count
	# of zero proves nothing.
	local idx
	for idx in 2 1; do
		seq=$(helper "$idx" "cn_events $TRACE")
		[ "$(event_cnt "$seq" '^dmsetup ')" != 0 ] ||
			die "repair finish: no dmsetup command of cn$idx under this trace"
		assert_eq "$(event_cnt "$seq" '^mdadm ')" 0 \
			"repair finish: cn$idx's mdadm commands"
	done
	assert_eq "$(helper 2 "dm_state $(cn_dm_name c9 2 "$sp" "${A_DLEG[1]}")")" \
		missing "repair finish: the retired leg's wrapper on cn2"
	out=$(cnctl 2 check-cntlr --fresh --revision "$rev2" --show-info \
		--sp "$sp" --cntlr "$c2")
	assert_eq "$(grp_reading "$out" "$A_DGRP")" \
		"true $(d16 "${A_DLEG[2]}"),$(d16 "$yleg")" \
		"repair finish: the data array's reading"
	assert_eq "$(rep_verdict "$out" "$yrep")" none \
		"repair finish: no verdict once the repair is gone"
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" "repair finish readback"

	repair_forced_start

	stage check "converge check rounds on both CNs"
	converge_check 1 "$sp" "$c1" "$rev1"
	converge_check 2 "$sp" "$c2" "$rev2"

	repair_reassembly
	repair_array_made

	stage teardown "empty cntlr lists, then empty side lists"
	host_disconnect "$hv" "$nqn"
	cn_drop 1
	cn_drop 2
	dn_drop 1
	dn_drop 2
	assert_no_residue "$sp"
	sshv_ok "$hv" "rm -f $WORK/pattern-repair.bin $WORK/probe-repair.bin"
}

# ---------------------------------------------------------------------------
# Case T — teardown (cnagent_integtest.md, Cases, teardown)
# ---------------------------------------------------------------------------
#
# The hazard this case exists for (cnagent_integtest.md, Cases, teardown):
# `dnvctl sp delete` drains an sp by deleting the cntlr records and then the
# slice records, and by design never waits on an agent. So a CN is told to
# tear its stack down while the DN sides under it are already vanishing. In
# that window a read that touches a member blocks in the multipath head's
# requeue list, and a probe can fail to answer. A teardown that read an
# unanswered probe as "the array is absent" would issue no
# `mdadm --stop`; the un-stopped array would pin its two leg wrappers, both
# `dmsetup remove`s would fail EBUSY, and a teardown that discarded the
# failures, deleted the cntlr's state file and memory entry anyway and
# replied OK would never look at those two wrappers again.
#
# The rule (architecture.md, Teardown by sweep; cnagent.md CN21, CN30):
# removal is a SWEEP. Whatever the node
# actually holds, minus what the desired state wants, is removed top-down;
# every removal is verified by a probe that cannot block on a dead remote; and
# "something is left" is recomputed from scratch on every Syncup* and every
# read the agent makes of the node, whose observation the Check* and
# Get*Info replies answer from (dnagent.md SH28), and travels as
# agent_reply.code = ReplyCodeLeftover (4), details `leftover(<n>):
# kind:name, …`. No list of failed work is kept, so the retry is nothing more
# than the same request at the same revision — which is what
# cn_drop_until_clean/dn_drop_until_clean do here and what the worker does in
# production.
#
# Five stages on one shape, case_redund's A-shaped raid1 SP: a primary cntlr on
# CN1, a standby on CN2, four sides across both DNs, one host-facing subsystem
# and the emulated host connected to both CNs. S1-S4 ask the dead-remote
# question — does a teardown FINISH when the objects under it are gone,
# long-gone, under load, or unreachable — and S5 asks the complementary one
# that no amount of dead-remote testing can answer: when a removal genuinely
# cannot be done, is it REPORTED and retried rather than forgotten. S5 runs
# last on purpose, because it is the only stage that pins a dm device open, and
# a pin left behind by an earlier stage's failure could otherwise pass for its
# own.
#
# The bound every stage's patience comes from (cnagent_integtest.md, Cases,
# teardown; dnagent.md SH20): legs are connected
# with fast_io_fail_tmo = 5 (no request of this case sets the pool's
# leg_fast_io_fail_tmo, so the agent connects with the default) and
# ctrl_loss_tmo = -1, so from 5 s after the
# teardown that follows a path loss, a quarter keep-alive timeout after the
# loss is seen, every IO queued at that multipath head fails at once, and a
# controller stuck in `connecting` can always be disconnected. The bound is an
# absolute deadline from the path loss, not a per-command budget, so a pass
# blocks for about one failfast interval plus a few soft timeouts however many
# commands it issues. A partition is the same shape with the host-side
# keep-alive wait and timeout added in front, which is why S4 alone is given
# 90 s and not 60. Those
# seconds are retry windows, not deadlines: cn_drop_until_clean and
# dn_drop_until_clean read the clock only between calls, so one more call
# can start as a window closes, and it carries the syncup's own deadline.

# One sp per stage. The stages run in order and each one ends with its shape
# fully torn down, so a shared sp would work — but a distinct one is what makes
# a residue report name the stage that made the debris instead of the stage
# that found it. The uuids differ for the same reason: host_dev addresses a
# namespace by uuid, so a stale /dev/disk/by-id node from an earlier stage
# would otherwise be indistinguishable from this stage's own.
T_C1=0x1
T_C2=0x2
T_SP=("" 0x3f1 0x3f2 0x3f3 0x3f4 0x3f5)
T_UUID=(""
	77777777-7777-4777-8777-777777777771
	77777777-7777-4777-8777-777777777772
	77777777-7777-4777-8777-777777777773
	77777777-7777-4777-8777-777777777774
	77777777-7777-4777-8777-777777777775)

# teardown_shape builds the case's one shape. It is case_redund's `dn` and `cn`
# stages (cnagent_integtest.md, Cases, redund) with the failover half left off
# — the same builders in the same
# order, not a second shape — because what five teardowns have to be compared
# against is one stack, built identically every time.
teardown_shape() { # sp nqn uuid req1 req2 hostvm
	local sp=$1 nqn=$2 uuid=$3 req1=$4 req2=$5 hv=$6 out dev
	dn_pointers 1 "$sp:${A_MLEG[1]}:${A_MSIDE[1]}" "$sp:${A_DLEG[1]}:${A_DSIDE[1]}"
	dn_pointers 2 "$sp:${A_MLEG[2]}:${A_MSIDE[2]}" "$sp:${A_DLEG[2]}:${A_DSIDE[2]}"
	dn_side 1 "$sp" "${A_MLEG[1]}" "${A_MSIDE[1]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 1 "$sp" "${A_DLEG[1]}" "${A_DSIDE[1]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 2 "$sp" "${A_MLEG[2]}" "${A_MSIDE[2]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 2 "$sp" "${A_DLEG[2]}" "${A_DSIDE[2]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	bump_cn_sync 1
	out=$(cnctl 1 syncup-cn --revision "${CNREV[1]}" --cntlr "$sp:$T_C1")
	assert_cn_info_ok "$out" "$STAGE syncup-cn 1"
	bump_cn_sync 2
	out=$(cnctl 2 syncup-cn --revision "${CNREV[2]}" --cntlr "$sp:$T_C2")
	assert_cn_info_ok "$out" "$STAGE syncup-cn 2"
	req_raid1 "$req1" 1 "$sp" "$T_C1" 0 true "$nqn" "$uuid"
	req_raid1 "$req2" 2 "$sp" "$T_C2" 1 false "$nqn" "$uuid"
	bump_cn_rev 1
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" grp_id_to_md_raid "$A_MGRP" "$STAGE primary"
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "$STAGE primary"
	assert_map_ok "$out" slice_id_to_dm_pool "$A_SLICE" "$STAGE primary"
	assert_map_ok "$out" td_id_to_raid0 "$A_TD" "$STAGE primary"
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "$STAGE primary"
	bump_cn_rev 2
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" leg_id_to_leg "${A_DLEG[1]}" "$STAGE standby"
	assert_map_ok "$out" ns_id_to_dm_linear "$A_NS" "$STAGE standby"
	# Both md arrays really are assembled before anything is torn down: a
	# stage that tore down a stack that had never come up would pass every
	# residue assertion below and prove nothing at all.
	out=$(helper 1 mdstat | grep -c '\[UU\]' || true)
	assert_eq "$out" 2 "$STAGE: both arrays up ([UU]) before the teardown"
	# The host is connected because a real teardown has a host on it: its
	# controller is what the nvmet removals in L1 have to kill, and in S3 it
	# is what carries the in-flight IO.
	host_connect "$hv" 1 "$nqn"
	host_connect "$hv" 2 "$nqn"
	dev=$(host_dev "$uuid")
	helper "$hv" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" 1 optimized 20
}

# teardown_assert_clean is the closing assertion every stage of this case
# shares. It is the union of the checks the suite already ends its teardowns
# with, in one place because five copies of it would drift: nothing of the sp
# may be left on either VM in dm, nvmet or md — which covers the DN's side
# devices and :2: exports as well as the CN's stack — neither CN may hold a dm
# device or a host-facing subsystem of its own, and both CNs must still serve
# their base state, the port (architecture.md, Controller node, common). That
# last one is not redundant: a teardown that took the port with it would
# satisfy every residue check above and still leave the CN unable to build
# the next SP.
#
# A fresh check-cn answers from a read the agent made after the call began,
# whose verdict is the node-level one (cnagent.md CN30), and cnagentctl
# defaults to --expect-code 0, so each of these two calls additionally asserts
# that the CN's own read-only sweep finds nothing — the same property seen
# from the agent's side.
teardown_assert_clean() { # sp label
	local idx got out
	assert_no_residue "$1"
	for idx in 1 2; do
		got=$(helper "$idx" "cn_residue $(hex16 "${CNID[$idx]}")")
		[ -z "$got" ] || die "$2: vm$idx still holds cn objects: $got"
		out=$(cnctl "$idx" check-cn --fresh --revision "${CNSYNC[$idx]}")
		assert_cn_info_ok "$out" "$2 cn$idx base state"
	done
}

# s1_sides_gone is the issue's own shape: the DN sides go and the CN is told to
# tear down while they are still vanishing, with nothing in between. The host
# is disconnected first so that no host IO is in flight — that is what makes
# the first command to touch a dead leg the array's own member read rather than
# a flush, and it is why this stage is the teardown-by-sweep plan's mutation
# check (cnagent_integtest.md, Cases, teardown): a teardown that is not a
# sweep fails at its residue assertion, with the two kind-c9 wrappers of a
# group pinned by an array that is never stopped.
s1_sides_gone() {
	local sp=${T_SP[1]} uuid=${T_UUID[1]} hv=2
	local nqn="$NQN_IT_PREFIX:t:s1"
	local req1="$WORK/req-teardown-s1-cn1.json"
	local req2="$WORK/req-teardown-s1-cn2.json"
	DIAG_CNTLRS=()
	diag_cntlr 1 "$sp" "$T_C1"
	diag_cntlr 2 "$sp" "$T_C2"

	stage s1build "S1: the raid1 shape, primary on CN1, standby on CN2"
	teardown_shape "$sp" "$nqn" "$uuid" "$req1" "$req2" "$hv"

	stage s1 "S1: both DNs drop their sides, then CN1 tears down at once"
	host_disconnect "$hv" "$nqn"
	# The DN teardown runs while CN1 still holds every leg connected, and
	# dn_drop's own expect-code 0 is the assertion that it finishes in one
	# pass: everything the DN has to remove is local to the DN, so a live
	# remote above it is not supposed to hold anything back.
	dn_drop 1
	dn_drop 2
	cn_drop_until_clean 1 60
	cn_drop 2
	teardown_assert_clean "$sp" "s1_sides_gone"
}

# s2_paths_long_dead is S1 with the window moved. S1 catches the sweep inside
# the failfast interval, where the first command that touches a dead leg is the
# one that waits; this stage catches it after the interval has expired and
# after the host's own reconnect attempt, which the DN refused with DNR — so
# the leg controllers are deleted and each leg's namespace head with them: IO
# through a leg wrapper fails at once, and a probe for the leg's controller
# finds none. The two are different code paths through every probe in the
# sweep — one returns late, the other at once, failing or finding nothing —
# and only running both says the verdict is the same either way.
s2_paths_long_dead() {
	local sp=${T_SP[2]} uuid=${T_UUID[2]} hv=2 i st stuck
	local nqn="$NQN_IT_PREFIX:t:s2"
	local req1="$WORK/req-teardown-s2-cn1.json"
	local req2="$WORK/req-teardown-s2-cn2.json"
	DIAG_CNTLRS=()
	diag_cntlr 1 "$sp" "$T_C1"
	diag_cntlr 2 "$sp" "$T_C2"

	stage s2build "S2: the same shape again, on its own sp"
	teardown_shape "$sp" "$nqn" "$uuid" "$req1" "$req2" "$hv"

	stage s2 "S2: the legs have been dead for 20 s before the CN is told"
	# The instrument first: path_field answers `none` for a path it cannot
	# find, a listing that failed included, so the `none` asserted after the
	# drop means something only once these same four reads have seen the
	# paths `live`.
	for i in 1 2; do
		assert_eq "$(leg_state 1 "$sp" "${A_MLEG[$i]}" "${CNID[1]}" "$i")" live \
			"s2: cn1 meta leg $i -> dn$i before the sides go"
		assert_eq "$(leg_state 1 "$sp" "${A_DLEG[$i]}" "${CNID[1]}" "$i")" live \
			"s2: cn1 data leg $i -> dn$i before the sides go"
	done
	host_disconnect "$hv" "$nqn"
	dn_drop 1
	dn_drop 2
	# 20 s: past the legs' fast_io_fail_tmo of 5 s (the request sets none,
	# so common.DefaultNvmeFastIoFailTmo, cnagent.md CN10), so every IO
	# queued at those multipath heads has already been failed, and past the
	# controllers' own reconnect attempt — which a removed subsystem refuses
	# with DNR, so by now the paths are not merely failing, they are gone.
	sleep 20
	# Logged, then asserted `none`. ctrl_loss_tmo = -1 does not keep a leg's
	# controller here: each DN's port still listens, because it also carries
	# the host-facing subsystem of the CN on the same VM, so the reconnect to a
	# removed subsystem is refused with DNR and the kernel deletes the
	# controller at that first refusal, whatever ctrl_loss_tmo says
	# (cnagent_integtest.md, Lab facts). A path still `connecting` would mean a
	# reconnect that was
	# not refused with DNR — a port that stopped listening, say, whose refused
	# TCP connect retries for ever at -1 — and a sweep that meets a leg
	# controller still there to disconnect, over a namespace head that still
	# exists, instead of neither: S4's path, not this stage's. The
	# states are logged before they are judged, because what the four paths
	# looked like at this instant is the one thing a failure report needs and
	# cannot reconstruct afterwards — by the time the run fails, the CN has
	# disconnected them all.
	stuck=()
	for i in 1 2; do
		st=$(leg_state 1 "$sp" "${A_MLEG[$i]}" "${CNID[1]}" "$i")
		log "s2: cn1 meta leg $i -> dn$i: state $st"
		[ "$st" = none ] || stuck+=("meta leg $i -> dn$i: $st")
		st=$(leg_state 1 "$sp" "${A_DLEG[$i]}" "${CNID[1]}" "$i")
		log "s2: cn1 data leg $i -> dn$i: state $st"
		[ "$st" = none ] || stuck+=("data leg $i -> dn$i: $st")
	done
	log "s2: cn1 list-subsys: $(helper 1 subsys_json)"
	[ "${#stuck[@]}" -eq 0 ] ||
		die "s2: 20 s after the sides went, cn1 still holds leg paths no DNR" \
			"refusal deleted: ${stuck[*]}"
	cn_drop_until_clean 1 60
	cn_drop 2
	teardown_assert_clean "$sp" "s2_paths_long_dead"
}

# s3_io_in_flight is S1 with host writes running across the whole teardown. It
# is the stage that exercises the waits (cnagent_integtest.md, Cases, teardown;
# dnagent.md SH20) for real: the park of an
# ns-dev is a flushing suspend, the nvmet `enable = 0` above it is an
# uncancellable configfs write, and the thin-pool's postsuspend commit is a
# metadata write — each of them has in-flight host IO through thin -> md -> leg
# to complete against, and each of them is on the removal path. What the stage
# pins is that they complete anyway.
s3_io_in_flight() {
	local sp=${T_SP[3]} uuid=${T_UUID[3]} hv=2 dev got ok eio snap rc
	local nqn="$NQN_IT_PREFIX:t:s3"
	local atdrop="$WORK/s3-writer-at-drop"
	local req1="$WORK/req-teardown-s3-cn1.json"
	local req2="$WORK/req-teardown-s3-cn2.json"
	DIAG_CNTLRS=()
	diag_cntlr 1 "$sp" "$T_C1"
	diag_cntlr 2 "$sp" "$T_C2"

	stage s3build "S3: the same shape again, on its own sp"
	teardown_shape "$sp" "$nqn" "$uuid" "$req1" "$req2" "$hv"

	stage s3 "S3: the sides go and the CN tears down under live host writes"
	dev=$(host_dev "$uuid")
	# The writer is detached on the host VM and runs from before the sides go
	# until after the CN is clean. From the moment the sides are dropped its
	# writes are EXPECTED to fail or to hang, and neither stops it: write_probe
	# reports a refused write as a word and never as an exit status, so nothing
	# a failing write does can end the loop, and a hanging one holds it only
	# until stop_writer. It writes the first 4 MiB in a
	# cycle, which is enough to keep the pool allocating and the arrays
	# writing without turning the stage into a throughput test.
	assert_eq "$(helper "$hv" "start_writer '$dev'")" started \
		"s3: the background writer did not start"
	# Counted, not assumed: a write lands before the sides go (wait_writer
	# says why), and the closing read below finds one that met the dying
	# stack after they went.
	got=$(helper "$hv" "wait_writer ok 1 20") ||
		die "s3: no write of the background writer succeeded before the sides went"
	log "s3: the writer before the sides go: $got"
	dn_drop 1
	dn_drop 2
	# The counts as the sides went, which the closing read is judged against.
	# The read runs in the background so that the CN is still told at once,
	# as in S1: an ssh round trip in between would move the CN teardown later
	# in the legs' failfast window than the stage has always put it.
	helper "$hv" writer_counts >"$atdrop" &
	snap=$!
	cn_drop_until_clean 1 60
	cn_drop 2
	wait "$snap" ||
		die "s3: the background writer's counts could not be read as the sides went"
	got=$(cat "$atdrop")
	[[ $got =~ ^ok=([0-9]+)\ eio=([0-9]+)$ ]] ||
		die "s3: unreadable writer counts '$got'"
	ok=${BASH_REMATCH[1]}
	eio=${BASH_REMATCH[2]}
	log "s3: the writer as the sides went: $got"
	# The closing read (writer_in_flight), with both CNs clean. It asks two
	# things.
	#
	# No write succeeds after the sides went, and the bound is ONE above the
	# `ok` read as they went. From dn_drop 2's return no side is left to
	# complete a write. The writer runs one dd at a time and appends a write's
	# word after its dd exits and before the next one starts, so when that count
	# was read at most one write was still to report — and that one may have
	# been issued before the second side went and been completed by it. Every dd
	# after it started with both sides gone. The count itself lands an ssh round
	# trip after the drop, so a success inside that round trip would go unseen;
	# no read from here can be taken closer.
	#
	# And one write met the dying stack: it FAILED since that read, or it is
	# still OUTSTANDING — the writer's dd, running for 5 s or more and in
	# uninterruptible sleep with both CNs already clean, which leaves it queued
	# on the host. Both are legitimate, and which one a run sees is a race
	# inside the CN teardown. The write in flight as the sides went sits on the
	# legs until their 5 s failfast expires, and the park's flushing suspend
	# waits for it. If it fails while the subsystem is still on the host-facing
	# port, the host gets EIO. If the park is killed at its command timeout
	# first, the teardown unlinks the subsystem from the port with the write
	# still in flight, the host loses its path, and it queues the write: a
	# multipath head keeps IO while any controller of it is still reconnecting,
	# and host_connect leaves their loss timeout at the default 600 s. So
	# writer_in_flight accepts either outcome; only neither showing, or a
	# write that succeeded, fails the stage.
	rc=0
	got=$(helper "$hv" "writer_in_flight '$dev' $((ok + 1)) $eio 5 20") ||
		rc=$?
	case "$rc" in
	0) ;;
	1) die "s3: no write of the background writer failed after the sides" \
		"went and none is outstanding — nothing was in flight across the" \
		"teardown" ;;
	2) die "s3: a write of the background writer succeeded after the sides went" ;;
	*) die "s3: the background writer's state could not be read (rc $rc)" ;;
	esac
	log "s3: the writer after the teardown: $got"
	assert_eq "$(helper "$hv" stop_writer)" stopped \
		"s3: the background writer did not stop"
	# Only now, and in this order. The writer needs the host connected, and
	# host_disconnect is what takes its device node away: a loop still
	# running then would open a path that no longer names the namespace, and
	# dd creates its output, so it would write a regular file into /dev and
	# report `ok`. stop_writer ends the loop, not a write queued at the
	# multipath head; deleting the host's controllers is what fails that one,
	# and wait_writer_gone checks that its dd did exit — a write the
	# disconnect left running would hold the namespace open into S4.
	host_disconnect "$hv" "$nqn"
	helper "$hv" "wait_writer_gone '$dev' 20" >/dev/null ||
		die "s3: a write of the background writer outlived the host's disconnect"
	teardown_assert_clean "$sp" "s3_io_in_flight"
}

# s4_partitioned_dn is the one stage where the remote is not removed but
# unreachable. That is a different window from S1's — the sides, their exports
# and their extents all still exist, and the loss has to be discovered by a
# keep-alive rather than announced by a subsystem going away — and it is the
# window the case header's bound says is the longest, which is why this stage
# alone gets 90 s
# of patience. It also pins the other half: once the partition is lifted, the
# DN sweeps its own side away cleanly with the CN above it already gone.
s4_partitioned_dn() {
	local sp=${T_SP[4]} uuid=${T_UUID[4]} hv=2 got
	local nqn="$NQN_IT_PREFIX:t:s4"
	local req1="$WORK/req-teardown-s4-cn1.json"
	local req2="$WORK/req-teardown-s4-cn2.json"
	DIAG_CNTLRS=()
	diag_cntlr 1 "$sp" "$T_C1"
	diag_cntlr 2 "$sp" "$T_C2"

	stage s4build "S4: the same shape again, on its own sp"
	teardown_shape "$sp" "$nqn" "$uuid" "$req1" "$req2" "$hv"

	stage s4 "S4: DN2 is partitioned away from CN1, then CN1 tears down"
	# The lab prerequisite, asked here rather than in preflight_vms so that a
	# VM without the binary names the stage that needs it instead of failing a
	# run that was never going to reach this case.
	assert_eq "$(helper 2 have_iptables)" yes \
		"s4: vm2 needs iptables to partition the nvme-tcp port"
	host_disconnect "$hv" "$nqn"
	# The rule is vm2's INPUT, from vm1, to the nvme-tcp port: it takes CN1's
	# two paths into DN2's sides and nothing else. The emulated host runs on
	# vm2 and reaches CN1 outbound (the replies carry the port as their SOURCE,
	# which --dport does not match), and CN2's own legs into DN1 are vm1's
	# INPUT, so neither is touched.
	assert_eq "$(helper 2 "partition_from ${IP[1]}")" partitioned \
		"s4: the partition rule was not installed"
	# Both of CN1's paths into DN2, not just one: the meta group's leg is what
	# the array's superblock writes go through and the data group's is what
	# the pool's commit goes through, and the stage wants the sweep to meet
	# both of them dead.
	leg_wait_not_live 1 "$sp" "${A_MLEG[2]}" "${CNID[1]}" 2 60
	leg_wait_not_live 1 "$sp" "${A_DLEG[2]}" "${CNID[1]}" 2 60
	cn_drop_until_clean 1 90
	cn_drop 2
	assert_eq "$(helper 2 "unpartition_from ${IP[1]}")" unpartitioned \
		"s4: the partition rule was not removed"
	# Asserted, not assumed: a rule left behind would black-hole the next
	# case's legs, and the next case would report the wrong cause.
	got=$(helper 2 "partition_rules ${IP[1]}")
	[ -z "$got" ] || die "s4: vm2 still holds partition rules: $got"
	# DN2's sides come down with their CN already gone and their exports still
	# holding a controller record for it, which is the DN-side half of the same
	# question; DN1 was never partitioned and needs no loop.
	dn_drop_until_clean 2 60
	dn_drop 1
	teardown_assert_clean "$sp" "s4_partitioned_dn"
}

# s5_pinned_wrapper is the complementary stage, and the only one that does not
# need a dead remote: everything here is alive and one dm device simply cannot
# be removed. It pins the three properties the reply code exists for — the
# leftover is NAMED, the verdict is REACHED AGAIN by the agent's own read,
# which issued no syncup, and the retry is the same request at the same
# revision — plus the stop rule of cnagent.md CN21 that makes the residue
# readable at all.
#
# It runs last because it is the only stage that pins a dm device open. A pin
# left behind by an earlier stage's failure would be released by cleanup before
# the next run, but within one run it would sit under whatever came after it,
# so nothing may come after it.
s5_pinned_wrapper() {
	local sp=${T_SP[5]} uuid=${T_UUID[5]} hv=2 pinned out details got
	local nqn="$NQN_IT_PREFIX:t:s5"
	local req1="$WORK/req-teardown-s5-cn1.json"
	local req2="$WORK/req-teardown-s5-cn2.json"
	DIAG_CNTLRS=()
	diag_cntlr 1 "$sp" "$T_C1"
	diag_cntlr 2 "$sp" "$T_C2"

	stage s5build "S5: the same shape again, on its own sp"
	teardown_shape "$sp" "$nqn" "$uuid" "$req1" "$req2" "$hv"

	stage s5 "S5: a pinned leg wrapper is reported, then retried away"
	host_disconnect "$hv" "$nqn"
	pinned=$(cn_dm_name c9 1 "$sp" "${A_DLEG[1]}")
	assert_eq "$(helper 1 "pin_dev $pinned")" pinned "s5: the pin did not take"
	# cn_drop's request, sent by hand because this one must NOT reply 0. The
	# bump is on its own line and in the parent shell for the reason of
	# cnagent_integtest.md, Conventions, Revisions: inside
	# the command substitution it would increment a copy.
	bump_cn_sync 1
	out=$(cnctl 1 syncup-cn --revision "${CNREV[1]}" --expect-code 4)
	# The request was ACCEPTED — the desired state is stored and every wanted
	# object converged — and it still reports the one object that would not go.
	# That is what ReplyCodeLeftover is for: a leftover can have no *Info row,
	# because the rows are keyed by the ids of WANTED objects and nothing
	# wanted names this wrapper any more.
	details=$(jq_of "$out" '.agent_reply.details // ""')
	case "$details" in
	*"$pinned"*) ;;
	*) die "s5: the reply does not name the pinned wrapper: '$details'" ;;
	esac
	assert_cn_info_ok "$out" "s5 cn1 base state while pinned"
	# Reached again, not carried over (cnagent.md CN30): a read that issued no
	# syncup at all reaches the same verdict, because the verdict IS an
	# enumeration of the node and not a flag the syncup left behind; the fresh
	# round answers from a read made after the syncup's reply. The reply
	# still carries CnInfo, because code 4 is not a refusal.
	out=$(cnctl 1 check-cn --fresh --revision "${CNSYNC[1]}" --expect-code 4)
	assert_eq "$(jq_of "$out" '.agent_reply.code // 0')" 4 \
		"s5: a fresh check-cn must report the leftover too"
	assert_cn_info_ok "$out" "s5 cn1 check-cn while pinned"
	# The stop rule of cnagent.md CN21 on hardware: a layer that leaves
	# something behind stops the
	# descent, and the leg wrappers are the LAST layer — so everything above
	# this wrapper is already gone and the wrapper is all that is left. Its own
	# leg's disconnect was set going in that same layer: the connection and
	# the wrapper are two different objects, and only one of them is stuck. An
	# assert_eq and not a grep, because "exactly this and nothing else" is the
	# assertion.
	got=$(helper 1 "cn_residue $(hex16 "${CNID[1]}")")
	assert_eq "$got" "$pinned" \
		"s5: the residue while pinned must be exactly the pinned wrapper"
	assert_eq "$(helper 1 "unpin_dev $pinned")" unpinned "s5: the unpin failed"
	# The retry is the same request at the same revision — the agent kept no
	# note of the failure, so there is nothing else it could be, and this is
	# exactly what the worker sends every round while the code is non-zero.
	cn_drop_until_clean 1 30
	cn_drop 2
	dn_drop 1
	dn_drop 2
	teardown_assert_clean "$sp" "s5_pinned_wrapper"
}

case_teardown() {
	CASE=teardown
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	s1_sides_gone
	s2_paths_long_dead
	s3_io_in_flight
	s4_partitioned_dn
	s5_pinned_wrapper
}

# ---------------------------------------------------------------------------
# Case B — thinbm (cnagent_integtest.md, Cases): snapshots and bitmap reads
# ---------------------------------------------------------------------------
#
# The td is 64 MiB of 1 MiB blocks, so every bitmap is exactly 64 bits, and the
# wire inversion of architecture.md, raid0 bitmap math, makes a written block a
# 0 bit. Blocks {0,5,6,7} written
# ⇒ byte 0 = 0x1e, bytes 1-7 = 0xff.

B_TD2=0xc
B_SS2=0xd
B_NS2=0xe

# hex_zero_bits <hex> — how many bits of a bitmap in hex read 0: the
# written blocks of a leg's or a volume's bitmap (architecture.md, raid0
# bitmap math), and a pad bit past the region's end, which reads 0 too,
# counted per hex digit.
hex_zero_bits() {
	local h=$1 n=0 i zeros=4332322132212110
	for ((i = 0; i < ${#h}; i++)); do
		n=$((n + ${zeros:$((16#${h:i:1})):1}))
	done
	echo "$n"
}

case_thinbm() {
	CASE=thinbm
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local sp=0x3c1 cntlr=0x1 cn=1 dn=1 hv=2 slot=0
	local nqn="$NQN_IT_PREFIX:b:vol1" snapnqn="$NQN_IT_PREFIX:b:snap1"
	local uuid=44444444-4444-4444-8444-444444444444
	local snapuuid=55555555-5555-4555-8555-555555555555
	local req="$WORK/req-thinbm-cn1.json"
	local out dev snapdev cntlrrev got seq blk muts
	diag_cntlr "$cn" "$sp" "$cntlr"
	dev=$(host_dev "$uuid")
	snapdev=$(host_dev "$snapuuid")

	stage dn "the S-shaped SP again, on DN1"
	dn_pointers "$dn" "$sp:$S_MLEG:$S_MSIDE" "$sp:$S_DLEG:$S_DSIDE"
	dn_side "$dn" "$sp" "$S_MLEG" "$S_MSIDE" 1 "$NONE_MGRP_ZERO_BYTES" \
		"${CNID[$cn]}"
	dn_side "$dn" "$sp" "$S_DLEG" "$S_DSIDE" 2 "$NONE_DGRP_ZERO_BYTES" \
		"${CNID[$cn]}"

	stage cn "CN1 builds the primary stack"
	bump_cn_sync "$cn"
	out=$(cnctl "$cn" syncup-cn --revision "${CNREV[$cn]}" --cntlr "$sp:$cntlr")
	assert_cn_info_ok "$out" "thinbm syncup-cn"
	req_none "$req" "$cn" "$dn" "$sp" "$cntlr" "$slot" "$nqn" "$uuid" false
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_map_ok "$out" slice_id_to_dm_pool "$S_SLICE" thinbm
	assert_thin_ok "$out" "$S_TD" "$S_SLICE" thinbm
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" thinbm

	stage write "the host writes td blocks 0, 5, 6 and 7"
	host_connect "$hv" "$cn" "$nqn"
	helper "$hv" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" "$cn" optimized 20
	for blk in 0 5 6 7; do
		make_pattern "$hv" "$WORK/pattern-b-$blk.bin" 1
		write_range "$hv" "$WORK/pattern-b-$blk.bin" "$dev" 1 "$blk"
	done

	stage tdbm "GetThinDeviceBm: refused while the namespace serves (CN26); once it is parked, 1 = unmapped, LSB-first (architecture.md, raid0 bitmap math)"
	local orinsdev snapnsdev
	orinsdev=$(cn_dm_name c6 "$cn" "$sp" "$S_NS")
	snapnsdev=$(cn_dm_name c6 "$cn" "$sp" "$B_NS2")
	assert_td_bm_refused "$cn" "$orinsdev" "thinbm" --sp "$sp" \
		--cntlr "$cntlr" --td "$S_TD" --slice-idx 0 --start-block 0 \
		--block-cnt 0
	req_set "$req" ".nqn_to_subsystem[\"$nqn\"].ns_list[0].suspended = true"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "thinbm park"
	assert_parked "$cn" "$orinsdev" "$(cn_dm_name c5 "$cn" "$sp" "$S_TD")" \
		"thinbm: the origin parked for the read"
	got=$(bitmap_hex "$cn" get-td-bm --sp "$sp" --cntlr "$cntlr" --td "$S_TD" \
		--slice-idx 0 --start-block 0 --block-cnt 0)
	assert_eq "$got" 1effffffffffffff "thinbm td bitmap"

	stage legbm "GetLegBm: the data group's span, the meta group's zero rule"
	got=$(bitmap_hex "$cn" get-leg-bm --sp "$sp" --cntlr "$cntlr" --leg "$S_DLEG" \
		--start-block 0 --block-cnt 0)
	# 127 data-region bits: pool-data blocks 0..3 are mapped, bit 127 is pad.
	# A fresh dm-thin pool allocates data blocks sequentially from 0; if a
	# kernel ever breaks that, relax to "exactly four 0-bits" — the count, not
	# the position, is the contract.
	assert_eq "$got" f0ffffffffffffffffffffffffffff7f "thinbm data leg bitmap"
	got=$(bitmap_hex "$cn" get-leg-bm --sp "$sp" --cntlr "$cntlr" --leg "$S_MLEG" \
		--start-block 0 --block-cnt 0)
	assert_eq "$got" 0000000000000000 "thinbm meta leg bitmap (CN27)"

	stage paging "one-byte window proves the window math end to end"
	got=$(bitmap_hex "$cn" get-td-bm --sp "$sp" --cntlr "$cntlr" --td "$S_TD" \
		--slice-idx 0 --start-block 4 --block-cnt 8)
	assert_eq "$got" f1 "thinbm paged td bitmap"
	req_set "$req" ".nqn_to_subsystem[\"$nqn\"].ns_list[0].suspended = false"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "thinbm unpark"
	host_wait_ana "$hv" "$nqn" "$cn" optimized 20

	stage snapshot "create_snap needs a quiesced origin (CN14)"
	# The origin is re-sent with created = true: the gateway refuses a
	# snapshot of a td it has not seen materialized in every slice pool
	# (architecture.md, Thin devices), so this is the only td_list a real worker
	# could publish here. The snapshot itself is uncreated, which is what
	# still puts its create_snap inside the origin's quiesce below. Its
	# subsystem admits the emulated host, which reads it in snapio.
	req_set "$req" ".td_list = [$(req_td "$S_TD" 1 0 true),
		$(req_td "$B_TD2" 2 1)]
		| .nqn_to_subsystem[\"$snapnqn\"] = $(req_subsys "$B_SS2" \
		"[\"$HOST_NQN\"]" \
		"$(req_ns "$B_NS2" 1 "$B_TD2" "$snapuuid" false)")"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_thin_ok "$out" "$B_TD2" "$S_SLICE" thinbm
	assert_map_ok "$out" ns_id_to_namespace "$B_NS2" thinbm
	assert_map_ok "$out" ss_id_to_subsystem "$B_SS2" thinbm
	seq=$(helper "$cn" "cn_events $TRACE")
	local orithin pool oriraid0 snapthin
	orithin=$(cn_dm_name c3 "$cn" "$sp" "$S_TD" "$S_SLICE")
	pool=$(cn_dm_name c2 "$cn" "$sp" "$S_SLICE")
	assert_before "$seq" "^dmsetup suspend $orithin\$" \
		"^dmsetup message $pool 0 create_snap 2 1\$" \
		"thinbm: the origin is suspended across create_snap"
	assert_before "$seq" "^dmsetup message $pool 0 create_snap 2 1\$" \
		"^dmsetup resume $orithin\$" \
		"thinbm: the origin resumes right after create_snap"
	# CN14's quiesce: the per-slice suspend above stays, nested inside one
	# quiesce of the origin td's raid0 that spans every slice's message. This
	# SP has one slice, so the log is the only on-hardware evidence of the
	# bracket; the cross-slice property (cnagent.md CN14) is left to a unit test.
	oriraid0=$(cn_dm_name c4 "$cn" "$sp" "$S_TD")
	snapthin=$(cn_dm_name c3 "$cn" "$sp" "$B_TD2" "$S_SLICE")
	assert_before "$seq" "^dmsetup suspend $oriraid0\$" \
		"^dmsetup message $pool 0 create_snap 2 1\$" \
		"thinbm: the origin raid0 is quiesced across create_snap (CN14)"
	assert_before "$seq" "^dmsetup message $pool 0 create_snap 2 1\$" \
		"^dmsetup resume $oriraid0\$" \
		"thinbm: the origin raid0 resumes after the messages (CN14)"
	assert_before "$seq" "^dmsetup resume $oriraid0\$" \
		"^dmsetup create $snapthin( |\$)" \
		"thinbm: the snapshot thin device is created after the resume (CN14)"

	stage snapio "the snapshot carries the origin's blocks and nothing else"
	host_connect "$hv" "$cn" "$snapnqn"
	helper "$hv" "wait_dev '$snapdev' 20" ||
		die "no snapshot node $snapdev on vm$hv"
	host_wait_ana "$hv" "$snapnqn" "$cn" optimized 20
	drop_caches "$hv"
	for blk in 0 5 6 7; do
		got=$(sha_range "$hv" "$WORK/pattern-b-$blk.bin" 1)
		assert_eq "$(sha_range "$hv" "$snapdev" 1 "$blk")" "$got" \
			"thinbm snapshot block $blk"
	done
	assert_eq "$(helper "$hv" "zero_probe '$snapdev' 3 1")" zeros \
		"thinbm snapshot block 3"

	stage isolation "a write to the origin never reaches the snapshot"
	make_pattern "$hv" "$WORK/pattern-b-9.bin" 1
	write_range "$hv" "$WORK/pattern-b-9.bin" "$dev" 1 9
	drop_caches "$hv"
	assert_eq "$(helper "$hv" "zero_probe '$snapdev' 9 1")" zeros \
		"thinbm snapshot block 9 after the origin write"
	# The reads of both volumes' written blocks need both namespaces
	# parked (cnagent.md CN26); the snapshot's stays parked from here, and
	# the origin's serves again for the held write below.
	assert_td_bm_refused "$cn" "$snapnsdev" "thinbm snapshot" --sp "$sp" \
		--cntlr "$cntlr" --td "$B_TD2" --slice-idx 0 --start-block 0 \
		--block-cnt 0
	req_set "$req" ".nqn_to_subsystem[\"$nqn\"].ns_list[0].suspended = true
		| .nqn_to_subsystem[\"$snapnqn\"].ns_list[0].suspended = true"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_parked "$cn" "$orinsdev" "$(cn_dm_name c5 "$cn" "$sp" "$S_TD")" \
		"thinbm: the origin parked for the reads"
	assert_parked "$cn" "$snapnsdev" "$(cn_dm_name c5 "$cn" "$sp" "$B_TD2")" \
		"thinbm: the snapshot parked for the reads"
	got=$(bitmap_hex "$cn" get-td-bm --sp "$sp" --cntlr "$cntlr" --td "$B_TD2" \
		--slice-idx 0 --start-block 0 --block-cnt 0)
	assert_eq "$got" 1effffffffffffff "thinbm snapshot bitmap unchanged"
	got=$(bitmap_hex "$cn" get-td-bm --sp "$sp" --cntlr "$cntlr" --td "$S_TD" \
		--slice-idx 0 --start-block 0 --block-cnt 0)
	assert_eq "$got" 1efdffffffffffff "thinbm origin bitmap gained block 9"
	req_set "$req" ".nqn_to_subsystem[\"$nqn\"].ns_list[0].suspended = false"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "thinbm unpark"
	host_wait_ana "$hv" "$nqn" "$cn" optimized 20

	stage heldwrite "a write dm-thin holds while it zeroes a new block: the leg's read waits for it (CN27)"
	# The slice's one data leg is on DN1. With CN1's writes to DN1
	# throttled to THINBM_HOLD_RATE, dm-thin's zeroing of a new 1 MiB block
	# before the 4 KiB write that needs it takes seconds, and the kernel
	# counts that write in flight only once dm-thin sends it down
	# (cnagent.md CN27): the thin device's inflight file reads no write
	# while dm-thin holds it. The read of the leg's written blocks must wait
	# for it and then name its block: one more zero bit than just before.
	local before after took inflight longest
	before=$(bitmap_hex "$cn" get-leg-bm --sp "$sp" --cntlr "$cntlr" \
		--leg "$S_DLEG" --start-block 0 --block-cnt 0 --timeout 60)
	THROTTLED=$cn
	assert_eq "$(helper "$cn" "throttle_to ${IP[$dn]} $THINBM_HOLD_RATE")" \
		throttled "thinbm: CN1's writes to DN1 throttled"
	HOSTW_VMS[hv]=1
	helper "$hv" "hostw_start '$dev' 11" >/dev/null ||
		die "thinbm: the host's writer into td block 11 did not start"
	sleep 1
	inflight=$(sshv "$cn" "cat /sys/block/\$(basename \$(readlink -f /dev/mapper/$orithin))/inflight")
	took=$(now_ms)
	after=$(bitmap_hex "$cn" get-leg-bm --sp "$sp" --cntlr "$cntlr" \
		--leg "$S_DLEG" --start-block 0 --block-cnt 0 --timeout 60)
	took=$(($(now_ms) - took))
	assert_eq "$(helper "$cn" unthrottle)" unthrottled \
		"thinbm: lifting the throttle"
	assert_eq "$(helper "$cn" throttle_rules)" "" \
		"thinbm: a qdisc is left on vm$cn"
	THROTTLED=0
	longest=$(helper "$hv" hostw_longest) || longest="none"
	helper_ok "$hv" hostw_stop >/dev/null
	HOSTW_VMS[hv]=0
	log "THINBM heldwrite: the thin device's inflight during the hold" \
		"'${inflight//  / }'; the host's longest write ${longest%% *} s; the" \
		"read took $took ms; zero bits before $(hex_zero_bits "$before")," \
		"during the held write $(hex_zero_bits "$after")"
	read -r _ inflight <<<"$inflight"
	assert_eq "$inflight" 0 \
		"thinbm: the kernel counts no write in flight on $orithin while dm-thin holds one"
	assert_eq "$(hex_zero_bits "$after")" "$(($(hex_zero_bits "$before") + 1))" \
		"thinbm: the read during the held write names its new block"
	[ "$took" -ge "$THINBM_HOLD_MIN_MS" ] ||
		die "thinbm: the read took $took ms, so it did not wait for the write dm-thin held"

	stage drop "CN21 tears the cntlr down; the pool metadata keeps both ids"
	# The rebuild's first half (cnagent_integtest.md, Cases, thinbm;
	# cnagent.md CN14, CN21). The teardown removes every dm
	# device and sends no `delete`, so both thin ids stay in the pool
	# metadata on DN1's legs, and SH7 deletes the cntlr's local file — the
	# next SyncupCntlr is a fresh cntlr at a higher revision. Its own stage,
	# because parking the ns-devs onto dm-error is a `dmsetup reload` (=
	# suspend + load + resume) and the rebuild stage below asserts that *it*
	# suspends nothing.
	host_disconnect "$hv" "$snapnqn"
	host_disconnect "$hv" "$nqn"
	cn_drop "$cn"
	bump_cn_sync "$cn"
	out=$(cnctl "$cn" syncup-cn --revision "${CNREV[$cn]}" --cntlr "$sp:$cntlr")
	assert_cn_info_ok "$out" "thinbm rebuild syncup-cn"

	stage rebuild "a created td is re-attached with no device-set message"
	# The rebuild's second half (cnagent_integtest.md, Cases, thinbm;
	# cnagent.md CN14, CN21): the desired state the
	# sp-worker publishes once both tds have flipped. The rebuilt cntlr must
	# re-attach the existing volumes with a bare `dmsetup create` — no
	# create_thin, no create_snap, nothing to quiesce — and the mappings must
	# come back intact. This is the only place a real dm-thin pool proves
	# that a bare create on an existing id works. Both namespaces come back
	# parked, as the reads of the volumes' written blocks below need
	# (cnagent.md CN26).
	req_set "$req" '.td_list |= map(.created = true)
		| .nqn_to_subsystem[].ns_list[].suspended = true'
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_thin_ok "$out" "$S_TD" "$S_SLICE" "thinbm rebuild"
	assert_thin_ok "$out" "$B_TD2" "$S_SLICE" "thinbm rebuild"
	assert_map_ok "$out" slice_id_to_dm_pool "$S_SLICE" "thinbm rebuild"
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "thinbm rebuild"
	assert_map_ok "$out" ns_id_to_namespace "$B_NS2" "thinbm rebuild"
	seq=$(helper "$cn" "cn_events $TRACE")
	assert_absent "$seq" "^dmsetup message .* create_thin" \
		"thinbm rebuild: a created td was re-created by message"
	assert_absent "$seq" "^dmsetup message .* create_snap" \
		"thinbm rebuild: a created snapshot was re-created by message"
	assert_absent "$seq" "^dmsetup suspend" \
		"thinbm rebuild: nothing needed quiescing"
	# cnagent_integtest.md, Cases, thinbm, and cnagent.md CN14 (the activation
	# sweep): the rebuild re-creates the pool
	# device, so the activation sweep runs — its reserve/release pair is
	# the only `dmsetup message` traffic, and nothing changes the device
	# set (no create_thin, no create_snap, no delete; the bitmap proof
	# below is what shows the bare creates attached the existing ids).
	muts=$(helper "$cn" "mutations $TRACE")
	[ -n "$(event_line "$muts" '^dmsetup create ')" ] ||
		die "thinbm rebuild: the converge activated no dm device"
	assert_absent "$muts" "^dmsetup message .* delete" \
		"thinbm rebuild: the sweep deleted a live id"
	assert_eq "$(event_cnt "$muts" '^dmsetup message .* reserve_metadata_snap$')" 1 \
		"thinbm rebuild: one sweep reservation"
	assert_eq "$(event_cnt "$muts" '^dmsetup message .* release_metadata_snap$')" 1 \
		"thinbm rebuild: one sweep release"
	# The mapping proof: both bitmaps read exactly what they read before the
	# teardown, so the bare `dmsetup create` attached the *existing* ids —
	# not a fresh, empty volume under the same dev_id.
	got=$(bitmap_hex "$cn" get-td-bm --sp "$sp" --cntlr "$cntlr" --td "$B_TD2" \
		--slice-idx 0 --start-block 0 --block-cnt 0)
	assert_eq "$got" 1effffffffffffff "thinbm rebuilt snapshot bitmap"
	got=$(bitmap_hex "$cn" get-td-bm --sp "$sp" --cntlr "$cntlr" --td "$S_TD" \
		--slice-idx 0 --start-block 0 --block-cnt 0)
	assert_eq "$got" 1ef5ffffffffffff "thinbm rebuilt origin bitmap"

	stage check "converge check round"
	converge_check "$cn" "$sp" "$cntlr" "$cntlrrev"

	stage teardown "empty cntlr list, then empty side list"
	# No host_disconnect here: the host left both subsystems at the drop
	# stage, and nothing in this stage depends on it.
	cn_drop "$cn"
	dn_drop "$dn"
	assert_no_residue "$sp"
	sshv_ok "$hv" "rm -f $WORK/pattern-b-*.bin"
}

# ---------------------------------------------------------------------------
# Case W — torn (cnagent_integtest.md, Cases): a torn snapshot's saved mark,
# and a new volume over a thin id that holds data
# ---------------------------------------------------------------------------
#
# The W-shaped SP is the S shape twice over: two slices, each with one
# RedundNone meta group and one RedundNone data group on DN1, so a td stripes
# over two thin volumes and a snapshot has two slices to be torn between
# (cnagent.md CN14). Slice 1 takes the S shape's sub-ids; slice 2 takes them
# plus 0x10.

W_SLICE=("" 0x2 0x12)
W_MGRP=("" 0x3 0x13)
W_MLEG=("" 0x4 0x14)
W_MSIDE=("" 0x5 0x15)
W_DGRP=("" 0x6 0x16)
W_DLEG=("" 0x7 0x17)
W_DSIDE=("" 0x8 0x18)
W_TD=0x9
W_SNAP=0x19
W_TD3=0x1a
W_SS=0xa
W_NS=0xb

# req_wide writes the W-shaped request: one primary cntlr, the origin td
# with one namespace, and the two slices.
req_wide() { # file cnidx dnidx sp cntlr slot ss_nqn uuid
	local file=$1 cn=$2 dn=$3 sp=$4 cntlr=$5 slot=$6 nqn=$7 uuid=$8 i slices=()
	for i in 1 2; do
		slices+=("$(printf '"%s": {"slice_idx": %s, "meta_grp_list": [%s], "data_grp_list": [%s]}' \
			"$(hex16 "${W_SLICE[$i]}")" $((i - 1)) \
			"$(req_grp "${W_MGRP[$i]}" 1 "$NONE_META_BLOCKS" "$NONE_EXT1_DATA" \
				"$(req_leg "${W_MLEG[$i]}" 0 "$(req_side "${W_MSIDE[$i]}" "$dn")")")" \
			"$(req_grp "${W_DGRP[$i]}" 2 "$NONE_META_BLOCKS" "$NONE_EXT2_DATA" \
				"$(req_leg "${W_DLEG[$i]}" 0 "$(req_side "${W_DSIDE[$i]}" "$dn")")")")")
	done
	cat >"$file" <<EOF
{
  "cluster_id": "$(d16 "$CLUSTER")", "cn_id": "$(d16 "${CNID[$cn]}")",
  "cntlr_pointer": {"sp_id": "$(d16 "$sp")", "cntlr_id": "$(d16 "$cntlr")"},
  "revision": "0",
  "bdev_conf": {
    "dm_pool_conf": {"data_block_size": "$BLOCK_SIZE",
                     "low_water_mark_pct": $LOW_WATER_PCT},
    "dm_raid0_conf": {"stripe_size": "$STRIPE_SIZE"},
    "redund_conf": {"redund_none": {}}
  },
  "sp_level": "SP_LEVEL_READWRITE",
  "cntlr": $(req_cntlr "$cn" "$slot" true),
  "id_to_slice": {$(join_json "${slices[@]}")},
  "td_list": [$(req_td "$W_TD" 1 0)],
  "nqn_to_subsystem": {
    "$nqn": $(req_subsys "$W_SS" "[\"$HOST_NQN\"]" \
			"$(req_ns "$W_NS" 1 "$W_TD" "$uuid" false)")
  }
}
EOF
}

# thin_row_of <json> <td> <slice> <field> — one field of a thin row of a
# reply, "" for one it does not carry.
thin_row_of() {
	jq_of "$1" ".cntlr_info.td_id_to_thin_info[\"$(d16 "$2")\"].slice_id_to_dm_thin[\"$(d16 "$3")\"].$4 // \"\""
}

# torn_of <json> <td> — the torn mark a reply carries for a td, true or
# false (protojson omits a false bool).
torn_of() {
	jq_of "$1" ".cntlr_info.td_id_to_thin_info[\"$(d16 "$2")\"].torn // false"
}

# restart_cn <cnidx> <label> — stops the cn agent and starts it again over
# the same local store and the same kernel state, as the restart case does,
# and waits for its startup pass to end (dnagent.md SH33).
restart_cn() {
	local out
	assert_eq "$(helper "$1" "kill_role cn")" stopped "$2: cn$1 stopped"
	sshv "$1" "mv $CN_LOG $WORK/cn-agent.$CASE-$(date +%s).log"
	start_cn_agent "$1"
	out=$(cnctl "$1" get-cn-size --wait 60)
	assert_eq "$(jq_of "$out" .size)" "$CN_CAPACITY" "$2: cn$1 size"
}

case_torn() {
	CASE=torn
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local sp=0x3f1 cntlr=0x1 cn=1 dn=1 slot=0 i
	local nqn="$NQN_IT_PREFIX:w:vol1"
	local uuid=77777777-7777-4777-8777-777777777777
	local req="$WORK/req-torn-cn1.json"
	local out cntlrrev pool pool1 orithin2 devno got
	local plant=dnv-it-plant
	diag_cntlr "$cn" "$sp" "$cntlr"

	stage dn "the W-shaped SP, two slices on DN1"
	dn_pointers "$dn" "$sp:${W_MLEG[1]}:${W_MSIDE[1]}" \
		"$sp:${W_DLEG[1]}:${W_DSIDE[1]}" "$sp:${W_MLEG[2]}:${W_MSIDE[2]}" \
		"$sp:${W_DLEG[2]}:${W_DSIDE[2]}"
	for i in 1 2; do
		dn_side "$dn" "$sp" "${W_MLEG[$i]}" "${W_MSIDE[$i]}" 1 \
			"$NONE_MGRP_ZERO_BYTES" "${CNID[$cn]}"
		dn_side "$dn" "$sp" "${W_DLEG[$i]}" "${W_DSIDE[$i]}" 2 \
			"$NONE_DGRP_ZERO_BYTES" "${CNID[$cn]}"
	done

	stage cn "CN1 builds the origin over both slices"
	bump_cn_sync "$cn"
	out=$(cnctl "$cn" syncup-cn --revision "${CNREV[$cn]}" --cntlr "$sp:$cntlr")
	assert_cn_info_ok "$out" "torn syncup-cn"
	req_wide "$req" "$cn" "$dn" "$sp" "$cntlr" "$slot" "$nqn" "$uuid"
	bump_cn_rev "$cn"
	out=$(cn_syncup_cntlr "$cn" "$req")
	for i in 1 2; do
		assert_thin_ok "$out" "$W_TD" "${W_SLICE[$i]}" torn
	done
	assert_map_ok "$out" td_id_to_raid0 "$W_TD" torn

	stage plant "a planted thin id that holds data (CN14)"
	# What an etcd restore leaves: slice 1's pool holds id 3 with one block
	# mapped, and no device. The device made by hand goes before the
	# syncup, so the agent meets the id alone.
	pool1=$(cn_dm_name c2 "$cn" "$sp" "${W_SLICE[1]}")
	devno=$(sshv "$cn" "dmsetup info -c --noheadings -o major,minor $pool1" |
		tr -d ' ')
	sshv "$cn" "dmsetup message $pool1 0 create_thin 3"
	sshv "$cn" "dmsetup create $plant --table '0 $((TD_SIZE / 2 / 512)) thin $devno 3'"
	make_pattern "$cn" "$WORK/pattern-w-plant.bin" 1
	write_range "$cn" "$WORK/pattern-w-plant.bin" "/dev/mapper/$plant" 1
	sshv "$cn" "dmsetup remove $plant"

	stage refuse "a new volume over the id is refused, unnamed (CN14, CN30)"
	req_set "$req" ".td_list = [$(req_td "$W_TD" 1 0 true), $(req_td "$W_TD3" 3 0)]"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_eq "$(thin_row_of "$out" "$W_TD3" "${W_SLICE[1]}" status)" \
		RES_STATUS_ERROR "torn: the refused slice's row"
	assert_eq "$(thin_row_of "$out" "$W_TD3" "${W_SLICE[1]}" reason)" \
		RES_REASON_THIN_ID_NOT_ADOPTED "torn: the refused slice's reason"
	case "$(thin_row_of "$out" "$W_TD3" "${W_SLICE[1]}" details)" in
	*"maps 1 blocks"*) ;;
	*) die "torn: the refusal's details do not name the one mapped block" ;;
	esac
	assert_thin_ok "$out" "$W_TD3" "${W_SLICE[2]}" "torn: the other slice"
	got=$(helper "$cn" "cn_events $TRACE")
	assert_absent "$got" "^dmsetup create $(cn_dm_name c3 "$cn" "$sp" "$W_TD3" \
		"${W_SLICE[1]}")( |\$)" "torn: a thin volume was built over the id"
	assert_eq "$(event_cnt "$got" "^thin_dump --metadata-snap --skip-mappings ")" 1 \
		"torn: one header read, of slice 1's pool"
	# The read finds the volume absent and names it (CN30).
	cnctl "$cn" check-cntlr --fresh --sp "$sp" --cntlr "$cntlr" \
		--revision "$cntlrrev" --expect-code 4 >/dev/null

	stage remove "the id removed by hand, the volume builds"
	# The operator's step for an id an etcd restore handed out again
	# (operations.md, A new volume refused for a thin id that holds data).
	sshv "$cn" "dmsetup message $pool1 0 delete 3"
	out=$(cn_syncup_cntlr "$cn" "$req")
	for i in 1 2; do
		assert_thin_ok "$out" "$W_TD3" "${W_SLICE[$i]}" "torn: after the remove"
	done
	assert_map_ok "$out" td_id_to_raid0 "$W_TD3" "torn: after the remove"
	req_set "$req" ".td_list = [$(req_td "$W_TD" 1 0 true)]"
	bump_cn_rev "$cn"
	out=$(cn_syncup_cntlr "$cn" "$req")

	stage halfsnap "slice 2 holds the snapshot's id; the agent restarts"
	# What a primary leaves that made slice 2's snapshot id and stopped
	# before slice 1's: the id is made by hand, inside the per-slice quiesce
	# of the origin's thin volume that dm-thin asks for, and the agent then
	# restarts between the two slices' steps.
	pool=$(cn_dm_name c2 "$cn" "$sp" "${W_SLICE[2]}")
	orithin2=$(cn_dm_name c3 "$cn" "$sp" "$W_TD" "${W_SLICE[2]}")
	sshv "$cn" "dmsetup suspend $orithin2 && dmsetup message $pool 0 create_snap 2 1; rc=\$?; dmsetup resume $orithin2; exit \$rc"
	restart_cn "$cn" "torn halfsnap"

	stage tear "slice 1's step tears the snapshot; the mark is saved (CN14)"
	req_set "$req" ".td_list = [$(req_td "$W_TD" 1 0 true), $(req_td "$W_SNAP" 2 1)]"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	for i in 1 2; do
		assert_thin_ok "$out" "$W_SNAP" "${W_SLICE[$i]}" "torn: the snapshot"
	done
	assert_eq "$(torn_of "$out" "$W_SNAP")" true "torn: the converge's mark"
	assert_eq "$(torn_of "$out" "$W_TD")" false "torn: the origin's mark"
	sshv "$cn" "test -s $WORK/cn-store/torn-$(hex16 "$CLUSTER")-$(hex16 "${CNID[$cn]}")-$(hex16 "$sp")-$(hex16 "$cntlr")" ||
		die "torn: no torn marks file in the local store"

	stage saved "the mark outlives a restart (CN2, CN14)"
	restart_cn "$cn" "torn saved"
	out=$(cnctl "$cn" check-cntlr --fresh --show-info --sp "$sp" \
		--cntlr "$cntlr" --revision "$cntlrrev")
	assert_eq "$(torn_of "$out" "$W_SNAP")" true "torn: the mark after a restart"

	stage recorded "a request that lists the td torn clears the mark"
	# The worker's record of the mark (dnv-worker.md RW19), with the flip.
	req_set "$req" ".td_list |= map(.created = true) | .td_list[1].torn = true"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_eq "$(torn_of "$out" "$W_SNAP")" false "torn: the mark once recorded"
	! sshv "$cn" "ls $WORK/cn-store/torn-* 2>/dev/null" >/dev/null ||
		die "torn: the torn marks file outlives the recorded mark"

	stage check "converge check round"
	converge_check "$cn" "$sp" "$cntlr" "$cntlrrev"

	stage teardown "empty cntlr list, then empty side list"
	cn_drop "$cn"
	dn_drop "$dn"
	assert_no_residue "$sp"
	sshv_ok "$cn" "rm -f $WORK/pattern-w-*.bin"
}

# ---------------------------------------------------------------------------
# Case K — discard (cnagent_integtest.md, Cases): host discards through the
# stack, and the primary's discard of a deleted volume (cnagent.md CN14)
# ---------------------------------------------------------------------------
#
# The S shape on DN1, its data group DISCARD_EXT extents long and its volume
# DISCARD_TD_SIZE, so that DISCARD_MODE=measure can time the discard of a
# written gibibyte; the default run writes a few MiB of it. A thin volume maps
# nothing it was not written, so the size costs the default run nothing.

DISCARD_EXT=20
DISCARD_DATA=$((DISCARD_EXT * EXTENT_SIZE / BLOCK_SIZE - NONE_META_BLOCKS))
DISCARD_TD_SIZE=1073741824
# DISCARD_MODE picks what the delete stage discards (cnagent_integtest.md,
# Cases, discard): "check", the default, the four blocks the host's writes
# and discards leave mapped; "measure", the whole volume, written first, so
# that the agent's record times the discard of a written gibibyte.
DISCARD_MODE=${DISCARD_MODE:-check}

# pool_wait_used polls one thin pool's used data blocks until they read want,
# for a bounded time: a host write or discard that has returned has changed
# the pool's count in memory, which the --noflush status reads, but the poll
# keeps a slow read from failing the stage.
pool_wait_used() { # cnidx pool want secs label
	local deadline=$((SECONDS + $4)) got
	while :; do
		got=$(helper "$1" "pool_used '$2'") ||
			die "$5: the used blocks of $2 do not read"
		[ "$got" = "$3" ] && return 0
		[ "$SECONDS" -lt "$deadline" ] ||
			die "$5: $2 maps $got data blocks after $4 s, want $3"
		sleep 0.5
	done
}

# The discard case's pools of more than one slice (cnagent_integtest.md,
# Cases, discard): "<sp> <slices> <stripe>" each, a RedundNone pool on DN1
# whose every slice has a one-extent meta group and a one-extent data group.
# Eight slices take the suite's stripe, which keeps the stripe times the
# slices within the gateway's bound; two take it and a stripe of the block.
DISCARD_WIDE=("0x422 2 $STRIPE_SIZE" "0x423 2 $BLOCK_SIZE" "0x424 8 $STRIPE_SIZE")
# What the host writes per slice before the discards, in blocks.
DISCARD_WIDE_BLOCKS=8

# req_nwide <file> <cnidx> <dnidx> <sp> <cntlr> <nqn> <uuid> <slices>
# <stripe> — req_wide for any slice count: slice i (from 1) takes the ids
# 0x10*i plus 2 to 8, in req_wide's order (slice, meta group, its leg and
# side, data group, its leg and side), and the origin td and its subsystem
# and namespace W's.
req_nwide() {
	local file=$1 cn=$2 dn=$3 sp=$4 cntlr=$5 nqn=$6 uuid=$7 n=$8 stripe=$9
	local i b slices=()
	for ((i = 1; i <= n; i++)); do
		b=$((0x10 * i))
		slices+=("$(printf '"%s": {"slice_idx": %s, "meta_grp_list": [%s], "data_grp_list": [%s]}' \
			"$(hex16 $((b + 2)))" $((i - 1)) \
			"$(req_grp $((b + 3)) 1 "$NONE_META_BLOCKS" "$NONE_EXT1_DATA" \
				"$(req_leg $((b + 4)) 0 "$(req_side $((b + 5)) "$dn")")")" \
			"$(req_grp $((b + 6)) 1 "$NONE_META_BLOCKS" "$NONE_EXT1_DATA" \
				"$(req_leg $((b + 7)) 0 "$(req_side $((b + 8)) "$dn")")")")")
	done
	cat >"$file" <<EOF2
{
  "cluster_id": "$(d16 "$CLUSTER")", "cn_id": "$(d16 "${CNID[$cn]}")",
  "cntlr_pointer": {"sp_id": "$(d16 "$sp")", "cntlr_id": "$(d16 "$cntlr")"},
  "revision": "0",
  "bdev_conf": {
    "dm_pool_conf": {"data_block_size": "$BLOCK_SIZE",
                     "low_water_mark_pct": $LOW_WATER_PCT},
    "dm_raid0_conf": {"stripe_size": "$stripe"},
    "redund_conf": {"redund_none": {}}
  },
  "sp_level": "SP_LEVEL_READWRITE",
  "cntlr": $(req_cntlr "$cn" 0 true),
  "id_to_slice": {$(join_json "${slices[@]}")},
  "td_list": [$(req_td "$W_TD" 1 0)],
  "nqn_to_subsystem": {
    "$nqn": $(req_subsys "$W_SS" "[\"$HOST_NQN\"]" \
			"$(req_ns "$W_NS" 1 "$W_TD" "$uuid" false)")
  }
}
EOF2
}

# discard_freed <slices> <stripe> <offset> <length> — the pool blocks a host
# discard of <length> bytes at <offset> frees on each slice, one count a
# slice in slice order, by dm-stripe's split and dm-thin's rule that a
# discard frees only the blocks it covers whole on the slice
# (architecture.md, Known limits, the entry on a host discard), within the
# blocks the case's write mapped.
discard_freed() {
	awk -v n="$1" -v s="$2" -v off="$3" -v len="$4" -v bs="$BLOCK_SIZE" \
		-v mapped="$DISCARD_WIDE_BLOCKS" 'BEGIN {
	    for (c = off / s; c < (off + len) / s; c++) {
	        sl = c % n; so = int(c / n) * s; cov[sl, int(so / bs)] += s }
	    for (sl = 0; sl < n; sl++) { f = 0
	        for (b = 0; b < mapped; b++) if (cov[sl, b] >= bs) f++
	        printf "%s%d", (sl ? " " : ""), f }
	    printf "\n" }'
}

# discard_wide <sp> <slices> <stripe> — one pool of more than one slice:
# the host writes DISCARD_WIDE_BLOCKS blocks a slice from the volume's
# start, then three discards that blkdiscard sends whole: one aligned on
# the slices times the block, which frees blocks on every slice; one a
# stripe short of the slices times the block, which leaves the last slice's
# block; and one of a block, which frees a block only where the stripe is
# the block. After each, every slice's pool maps what discard_freed says.
discard_wide() {
	local sp=$1 n=$2 stripe=$3 cntlr=0x1 cn=1 dn=1 hv=2 i b
	local nqn="$NQN_IT_PREFIX:k:wide$n-$stripe"
	local uuid=99999999-9999-4999-8999-99999999$(printf '%04x' $((sp & 0xffff)))
	local req="$WORK/req-discard-$sp.json" out dev pools=() base=() freed
	local want=() d off len label got
	dev=$(host_dev "$uuid")
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	diag_cntlr "$cn" "$sp" "$cntlr"
	stage "wide$sp" "a $n-slice pool, stripe $stripe: a host discard frees only the blocks it covers whole on each slice"
	local ptrs=()
	for ((i = 1; i <= n; i++)); do
		b=$((0x10 * i))
		ptrs+=("$sp:$((b + 4)):$((b + 5))" "$sp:$((b + 7)):$((b + 8))")
	done
	dn_pointers "$dn" "${ptrs[@]}"
	for ((i = 1; i <= n; i++)); do
		b=$((0x10 * i))
		dn_side "$dn" "$sp" $((b + 4)) $((b + 5)) 1 "$NONE_MGRP_ZERO_BYTES" \
			"${CNID[$cn]}"
		dn_side "$dn" "$sp" $((b + 7)) $((b + 8)) 1 "$NONE_DGRP_ZERO_BYTES" \
			"${CNID[$cn]}"
	done
	bump_cn_sync "$cn"
	out=$(cnctl "$cn" syncup-cn --revision "${CNREV[$cn]}" --cntlr "$sp:$cntlr")
	assert_cn_info_ok "$out" "discard wide syncup-cn"
	req_nwide "$req" "$cn" "$dn" "$sp" "$cntlr" "$nqn" "$uuid" "$n" "$stripe"
	bump_cn_rev "$cn"
	out=$(cn_syncup_cntlr "$cn" "$req")
	for ((i = 1; i <= n; i++)); do
		b=$((0x10 * i))
		assert_map_ok "$out" slice_id_to_dm_pool $((b + 2)) "discard wide"
		assert_thin_ok "$out" "$W_TD" $((b + 2)) "discard wide"
		pools+=("$(cn_dm_name c2 "$cn" "$sp" $((b + 2)))")
	done
	assert_map_ok "$out" ns_id_to_namespace "$W_NS" "discard wide"
	host_connect "$hv" "$cn" "$nqn"
	helper "$hv" "wait_dev '$dev' 20" >/dev/null || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" "$cn" optimized 20
	for ((i = 0; i < n; i++)); do
		got=$(helper "$cn" "pool_used '${pools[$i]}'") ||
			die "discard wide: the used blocks of ${pools[$i]} do not read"
		base+=("$got")
		want+=($((got + DISCARD_WIDE_BLOCKS)))
	done
	sshv "$hv" "dd if=/dev/urandom of=$dev bs=1M count=$((n * DISCARD_WIDE_BLOCKS)) conv=fsync status=none && sync"
	for ((i = 0; i < n; i++)); do
		pool_wait_used "$cn" "${pools[$i]}" "${want[$i]}" 10 \
			"discard wide $n x $stripe: the write, slice $i"
	done
	for d in aligned short block; do
		case "$d" in
		aligned) off=0 len=$((n * 4 * BLOCK_SIZE)) ;;
		short) off=$((n * 4 * BLOCK_SIZE)) len=$((n * BLOCK_SIZE - stripe)) ;;
		block) off=$((n * 6 * BLOCK_SIZE)) len=$BLOCK_SIZE ;;
		esac
		sshv "$hv" "blkdiscard --offset $off --length $len $dev"
		freed=($(discard_freed "$n" "$stripe" "$off" "$len"))
		label="discard wide $n x $stripe: the $d discard of $len bytes at $off"
		for ((i = 0; i < n; i++)); do
			want[i]=$((want[i] - freed[i]))
			pool_wait_used "$cn" "${pools[$i]}" "${want[$i]}" 10 \
				"$label, slice $i"
		done
		log "  $label frees ${freed[*]} block(s) on the slices"
	done
	sleep 1
	for ((i = 0; i < n; i++)); do
		assert_eq "$(helper "$cn" "pool_used '${pools[$i]}'")" "${want[$i]}" \
			"discard wide $n x $stripe: slice $i maps no more and no less a second on"
	done
	host_disconnect "$hv" "$nqn"
	cn_drop "$cn"
	dn_drop "$dn"
	assert_no_residue "$sp"
}

case_discard() {
	CASE=discard
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local sp=0x421 cntlr=0x1 cn=1 dn=1 hv=2 slot=0
	local nqn="$NQN_IT_PREFIX:k:vol1"
	local uuid=99999999-9999-4999-8999-999999999999
	local req="$WORK/req-discard-cn1.json"
	local out dev pool thin side lin base cntlrrev vd seq rec status
	local mapped want_len sd0 sd1 ln0 ln1 al0 al1
	diag_cntlr "$cn" "$sp" "$cntlr"
	dev=$(host_dev "$uuid")
	pool=$(cn_dm_name c2 "$cn" "$sp" "$S_SLICE")
	thin=$(cn_dm_name c3 "$cn" "$sp" "$S_TD" "$S_SLICE")
	side=$(dn_side_name "$dn" "$sp" "$S_DSIDE")
	lin=$(dn_lin_name "$dn" "$sp" "$S_DSIDE" "$cn")

	stage dn "the S-shaped SP on DN1, its data side $DISCARD_EXT extents"
	dn_pointers "$dn" "$sp:$S_MLEG:$S_MSIDE" "$sp:$S_DLEG:$S_DSIDE"
	dn_side "$dn" "$sp" "$S_MLEG" "$S_MSIDE" 1 "$NONE_MGRP_ZERO_BYTES" \
		"${CNID[$cn]}"
	dn_side "$dn" "$sp" "$S_DLEG" "$S_DSIDE" "$DISCARD_EXT" \
		"$NONE_DGRP_ZERO_BYTES" "${CNID[$cn]}"

	stage cn "CN1 builds the primary stack over one slice"
	bump_cn_sync "$cn"
	out=$(cnctl "$cn" syncup-cn --revision "${CNREV[$cn]}" --cntlr "$sp:$cntlr")
	assert_cn_info_ok "$out" "discard syncup-cn"
	req_none "$req" "$cn" "$dn" "$sp" "$cntlr" "$slot" "$nqn" "$uuid" false
	req_set "$req" "(.id_to_slice[].data_grp_list[0] |=
		(.ext_cnt = \"$DISCARD_EXT\" | .data_blocks = \"$DISCARD_DATA\"))
		| .td_list[0].size = \"$DISCARD_TD_SIZE\""
	bump_cn_rev "$cn"
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_map_ok "$out" slice_id_to_dm_pool "$S_SLICE" discard
	assert_thin_ok "$out" "$S_TD" "$S_SLICE" discard
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" discard

	stage write "an 8 MiB host write maps 8 pool blocks"
	host_connect "$hv" "$cn" "$nqn"
	helper "$hv" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" "$cn" optimized 20
	base=$(helper "$cn" "pool_used '$pool'") ||
		die "discard: the used blocks of $pool do not read"
	make_pattern "$hv" "$WORK/pattern-k.bin" 8
	write_range "$hv" "$WORK/pattern-k.bin" "$dev" 8
	pool_wait_used "$cn" "$pool" $((base + 8)) 10 "discard: the 8 MiB write"

	stage hostdiscard "an aligned 4 MiB discard frees 4 blocks, a 512 KiB one none"
	# One slice, so the raid0 hands the thin volume each discard whole, and
	# a block is BLOCK_SIZE (architecture.md, Known limits, the entry on a
	# host discard).
	sshv "$hv" "blkdiscard --offset 0 --length $((4 * 1048576)) $dev"
	pool_wait_used "$cn" "$pool" $((base + 4)) 10 \
		"discard: the aligned 4 MiB discard"
	sshv "$hv" "blkdiscard --offset $((4 * 1048576)) --length $((512 * 1024)) $dev"
	sleep 1
	assert_eq "$(helper "$cn" "pool_used '$pool'")" $((base + 4)) \
		"discard: the 512 KiB discard frees no block"
	mapped=4
	want_len=$((8 * 1048576))
	if [ "$DISCARD_MODE" = measure ]; then
		# The whole volume, so that the delete's discard covers a written
		# gibibyte; zeros map a thin block as data does.
		sshv "$hv" "dd if=/dev/zero of=$dev bs=1M count=$((DISCARD_TD_SIZE / 1048576)) conv=fsync status=none && sync"
		mapped=$((DISCARD_TD_SIZE / BLOCK_SIZE))
		want_len=$DISCARD_TD_SIZE
		pool_wait_used "$cn" "$pool" $((base + mapped)) 30 \
			"discard: the whole volume written"
	fi

	stage delete "the td's delete discards its volume first; the pool goes back to its baseline"
	host_disconnect "$hv" "$nqn"
	status=$(helper "$cn" "pool_status '$pool'")
	log "discard: $pool before the delete: $status"
	case " $status " in
	*" discard_passdown "*) ;;
	*) die "discard: $pool does not pass discards down: $status" ;;
	esac
	sd0=$(helper "$dn" "dm_discards '$side'") ||
		die "discard: the discard counters of $side do not read"
	ln0=$(helper "$dn" "dm_discards '$lin'") ||
		die "discard: the discard counters of $lin do not read"
	al0=$(sshv_ok "$dn" "stat -c %b $WORK/backing.img")
	req_set "$req" ".td_list = [] | .nqn_to_subsystem[\"$nqn\"].ns_list = []"
	bump_cn_rev "$cn"
	cntlrrev=${CNREV[$cn]}
	# The worker's re-send (dnv-worker.md RW4): a removal that fails busy
	# leaves the volume to the next pass (cnagent.md CN14), so the first pass
	# may leave it, named alone. The dm rule of deploy/udev/ keeps udev's
	# probe off the volume after the discard's close, so the first pass
	# removes it unless something else holds it.
	out=$(cn_syncup_cntlr "$cn" "$req" --expect-code 4 2>/dev/null || true)
	[ -n "$out" ] || die "discard: the delete's syncup-cntlr printed no reply"
	vd="$(jq_of "$out" '.agent_reply.code // 0') $(jq_of "$out" \
		'.agent_reply.details // ""')"
	log "discard: the delete's first pass answers '$vd'"
	verdict_names_only "$vd" "discard: the delete's first pass" "dm:$thin"
	resync_until_clean "$cn" "$sp" "$cntlr" "$cntlrrev" "$req" 30 \
		"discard: the delete"
	assert_eq "$(helper "$cn" "dm_state '$thin'")" missing \
		"discard: the thin volume is gone"
	pool_wait_used "$cn" "$pool" "$base" 10 "discard: the delete"
	seq=$(helper "$cn" "cn_events $TRACE")
	assert_before "$seq" \
		"^discard --offset 0 --length $want_len /dev/mapper/$thin\$" \
		"^dmsetup remove $thin\$" \
		"discard: the volume is discarded before its removal (CN14)"
	assert_before "$seq" "^dmsetup remove $thin\$" \
		"^dmsetup message $pool 0 delete 1\$" \
		"discard: the volume is removed before its id's delete (CN14)"
	assert_eq "$(event_cnt "$seq" "^discard-failed .* /dev/mapper/$thin\$")" 0 \
		"discard: no chunk of the volume's discard failed"
	sd1=$(helper "$dn" "dm_discards '$side'") ||
		die "discard: the discard counters of $side do not read"
	ln1=$(helper "$dn" "dm_discards '$lin'") ||
		die "discard: the discard counters of $lin do not read"
	al1=$(sshv_ok "$dn" "stat -c %b $WORK/backing.img")
	rec=$(helper "$cn" "cn_msg $TRACE 'thin volume discarded'") ||
		die "discard: the cn log does not read"
	[ -n "$rec" ] || die "discard: the cn log holds no record of the discard"
	# What reaches the disk node, and how long the agent's discard takes:
	# the numbers the discard's bounds answer to (CnThinDiscardChunkBytes,
	# CnThinDiscardPassChunks in common/constants.go).
	log "discard: the agent's record: $rec"
	log "discard: $side discards (count sectors) $sd0 -> $sd1"
	log "discard: $lin discards (count sectors) $ln0 -> $ln1"
	log "discard: DN1's backing file, 512-byte blocks allocated: $al0 -> $al1"
	[ "${sd1#* }" -ge $((${sd0#* } + mapped * BLOCK_SIZE / 512)) ] ||
		die "discard: $side took $((${sd1#* } - ${sd0#* })) discarded sectors, want at least $((mapped * BLOCK_SIZE / 512)): the delete's discard did not reach the disk node"

	stage check "converge check round"
	converge_check "$cn" "$sp" "$cntlr" "$cntlrrev"

	stage teardown "empty cntlr list, then empty side list"
	cn_drop "$cn"
	dn_drop "$dn"
	assert_no_residue "$sp"
	sshv_ok "$hv" "rm -f $WORK/pattern-k.bin"

	local wide
	for wide in "${DISCARD_WIDE[@]}"; do
		discard_wide $wide
	done
}

# ---------------------------------------------------------------------------
# Case I — isolation (cnagent_integtest.md, Cases)
# ---------------------------------------------------------------------------

# The isolation case's pool: the A shape, primary on CN2. ISO_WRITES thin
# blocks each take one 4 KiB write at a 4 KiB offset of its own within the
# block, over legs whose data sides hold a byte pattern of each disk node's
# own past their first data block (ISO_BYTE); ISO_CONTROL is a pool block
# no write reaches.
ISO_SP=0x431
ISO_UUID=66666666-6666-4666-8666-666666666661
ISO_WRITES=16
ISO_CONTROL=40
ISO_BYTE=("" 241 262)

# iso_expect <file> <chunk> <offset> — on a VM, the sha256 of one pool block
# as a host must read it after the write: zeros, but for the 4 KiB chunk
# <chunk> of <file> at <offset> bytes.
iso_expect() { # vm file chunk offset
	sshv "$1" "set -o pipefail; { head -c $4 /dev/zero; dd if=$2 bs=4096 skip=$3 count=1 status=none; head -c $((BLOCK_SIZE - $4 - 4096)) /dev/zero; } | sha256sum | cut -d' ' -f1"
}

case_isolation() {
	CASE=isolation
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local sp=$ISO_SP c2=0x2 hv=2 nqn="$NQN_IT_PREFIX:i:vol1"
	local req2="$WORK/req-isolation-cn2.json" out dev l j off want got
	local side plant=$((64 * 1048576)) leg1 leg2 lead
	dev=$(host_dev "$ISO_UUID")
	diag_cntlr 2 "$sp" "$c2"

	stage dn "the A-shaped pool's four sides, each data side past its first data block holding an old pattern of its own"
	dn_pointers 1 "$sp:${A_MLEG[1]}:${A_MSIDE[1]}" "$sp:${A_DLEG[1]}:${A_DSIDE[1]}"
	dn_pointers 2 "$sp:${A_MLEG[2]}:${A_MSIDE[2]}" "$sp:${A_DLEG[2]}:${A_DSIDE[2]}"
	lead=$((RAID1_DGRP_ZERO_BYTES / 1048576))
	for l in 1 2; do
		dn_side "$l" "$sp" "${A_MLEG[$l]}" "${A_MSIDE[$l]}" 1 \
			"$RAID1_MGRP_ZERO_BYTES" "${CNID[2]}"
		dn_side "$l" "$sp" "${A_DLEG[$l]}" "${A_DSIDE[$l]}" 2 \
			"$RAID1_DGRP_ZERO_BYTES" "${CNID[2]}"
		# The old bytes go in through the side device on the disk node,
		# before any controller node reads the side: a different byte on
		# each leg, from the end of what provisioning zeroes.
		side=/dev/mapper/$(dn_side_name "$l" "$sp" "${A_DSIDE[$l]}")
		sshv "$l" "head -c $plant /dev/zero | tr '\\000' '\\${ISO_BYTE[$l]}' >$WORK/iso-old.bin && dd if=$WORK/iso-old.bin of=$side bs=1M seek=$lead conv=fsync status=none && rm -f $WORK/iso-old.bin"
	done

	stage build "CN2 builds the primary stack: both arrays made over the legs as they are"
	bump_cn_sync 2
	out=$(cnctl 2 syncup-cn --revision "${CNREV[2]}" --cntlr "$sp:$c2")
	assert_cn_info_ok "$out" "isolation syncup-cn"
	req_raid1 "$req2" 2 "$sp" "$c2" 0 true "$nqn" "$ISO_UUID"
	bump_cn_rev 2
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_MGRP" isolation
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" isolation
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" isolation
	host_connect "$hv" 2 "$nqn"
	helper "$hv" "wait_dev '$dev' 20" >/dev/null || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" 2 optimized 20

	stage write "4 KiB written at an offset of its own into each of $ISO_WRITES unmapped thin blocks, with direct IO"
	# GNU dd, for its direct IO: the VM's dd is uutils, whose direct flags
	# give false failures (dnagent_integtest.md, Assumptions and preflight
	# checks).
	sshv "$hv" "dd if=/dev/urandom of=$WORK/iso-new.bin bs=4096 count=$ISO_WRITES conv=fsync status=none"
	for ((j = 0; j < ISO_WRITES; j++)); do
		sshv "$hv" "gnudd if=$WORK/iso-new.bin of=$dev bs=4096 count=1 skip=$j seek=$((j * BLOCK_SIZE / 4096 + j + 1)) oflag=direct status=none"
	done

	stage read "each whole block reads zeros and the write, on the host and on both legs, which agree"
	# A fresh pool maps its data blocks in order from the start (Lab facts),
	# so thin block j is pool block j, which md puts at its data offset plus
	# j blocks on each leg; the data offset is the group's meta region
	# (architecture.md, Group on-leg layout: meta region, data region, health
	# block). Pool block 0 is a leg's first
	# data block, which provisioning zeroed; the rest lie over the old
	# patterns.
	drop_caches "$hv"
	for l in 1 2; do drop_caches "$l"; done
	for ((j = 0; j < ISO_WRITES; j++)); do
		off=$(((j + 1) * 4096))
		want=$(iso_expect "$hv" "$WORK/iso-new.bin" "$j" "$off")
		got=$(sha_range "$hv" "$dev" 1 "$j")
		[ "$got" = "$want" ] ||
			die "isolation: the host reads block $j as another content than" \
				"zeros and its write at $off ($got, want $want)"
		leg1=$(sha_range 1 "/dev/mapper/$(dn_side_name 1 "$sp" "${A_DSIDE[1]}")" 1 \
			$((RAID1_META_BLOCKS + j)))
		leg2=$(sha_range 2 "/dev/mapper/$(dn_side_name 2 "$sp" "${A_DSIDE[2]}")" 1 \
			$((RAID1_META_BLOCKS + j)))
		[ "$leg1" = "$want" ] && [ "$leg2" = "$want" ] ||
			die "isolation: pool block $j reads $leg1 on leg 1 and $leg2 on" \
				"leg 2, want both $want"
	done
	# The positive control: a pool block no write reached still holds each
	# leg's own old pattern, so the plant reached the legs and the build
	# copied neither over the other.
	for l in 1 2; do
		want=$(sshv "$l" "set -o pipefail; head -c $BLOCK_SIZE /dev/zero | tr '\\000' '\\${ISO_BYTE[$l]}' | sha256sum | cut -d' ' -f1")
		got=$(sha_range "$l" "/dev/mapper/$(dn_side_name "$l" "$sp" "${A_DSIDE[$l]}")" 1 \
			$((RAID1_META_BLOCKS + ISO_CONTROL)))
		assert_eq "$got" "$want" \
			"isolation: leg $l's pool block $ISO_CONTROL, which no write reached, holds its old pattern"
	done
	log "isolation: $ISO_WRITES blocks read zeros and their write on the host and on both legs"

	stage teardown "empty cntlr list, then empty side lists"
	host_disconnect "$hv" "$nqn"
	cn_drop 2
	dn_drop 1
	dn_drop 2
	assert_no_residue "$sp"
	sshv_ok "$hv" "rm -f $WORK/iso-new.bin"
}

# ---------------------------------------------------------------------------
# Case C — clone_xfer (cnagent_integtest.md, Cases): the live move
# (architecture.md, Transfer + clone = cross-SP live migration) and the
# metadata kept across an agent restart over a held copy and across a wipe
# (architecture.md, Clone metadata durability)
# ---------------------------------------------------------------------------
#
# 32 of the td's 64 MiB are written, so the pushed bitmap is 00000000ffffffff:
# bits 32..63 = 1 = skippable ⇒ exactly one 32 MiB discard at offset 32 MiB
# **on the clone device**, the only discard a cn agent issues in this case
# (ApplySkipRanges (agent/bitmap.go)): its other one, a deleted volume's
# (cnagent.md CN14), needs a td that leaves td_list, which no stage here
# drops.
#
# The clone's clone meta group (architecture.md, Terminology and object
# model) has sp2's own shape of group: sp2 has no redundancy, so the group is
# one leg with one side of one extent on DN2, and its group device is a
# CnGrpName dm-linear over the leg's wrapper, the device the dm-clone keeps
# its metadata on (cnagent.md CN18). The suite plays the worker for the group
# as for a slice's: the side's pointer and its two-phase provisioning, zeroed
# over a data group's side's length (architecture.md, Side provisioning
# protocol), come before any request that names the clone
# (cnagent_integtest.md, Conventions, Sides first).

C_XFER=0xc
C_CLONE=0xc
# The clone meta group's ids, free in sp2 beside the S shape's 0x2..0xb and
# the clone's 0xc.
C_MGRP=0xd
C_MLEG=0xe
C_MSIDE=0xf

# clone_sample <sp> <cntlr> — one hydration sample of the case's clone on
# cn2, "<hydrated>/<total>", from a fresh round (cnagent_integtest.md, The
# driver: `cnagentctl`). It fails, with the driver's words, when no dm-clone
# answers or its metadata is not in read-write mode.
clone_sample() {
	cnctl 2 wait-hydrated --sp "$1" --cntlr "$2" --clone "$C_CLONE" \
		--sample-only
}

# clone_sample_checked <sp> <cntlr> — clone_sample for the two loops below,
# which run inside a command substitution, where bash turns errexit off: it
# fails the stage itself when the sample fails or does not read as
# "<hydrated>/<total>", so no loop takes a failed sample for a count.
clone_sample_checked() {
	local got
	got=$(clone_sample "$1" "$2") ||
		die "clone_xfer: the hydration sample failed"
	[[ $got =~ ^[0-9]+/[0-9]+$ ]] ||
		die "clone_xfer: the hydration sample reads '$got'"
	echo "$got"
}

# copied_past <sp> <cntlr> <hydrated> <secs> — samples until the clone counts
# more than <hydrated> regions, and prints that sample; it fails the stage
# after <secs>, or on a sample that fails.
copied_past() {
	local deadline=$((SECONDS + $4)) got
	while :; do
		got=$(clone_sample_checked "$1" "$2") || exit 1
		[ "${got%%/*}" -le "$3" ] || break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "clone_xfer: after $4 s the copy counts $got, not more" \
				"than $3 regions"
		sleep 0.5
	done
	echo "$got"
}

# copy_held <sp> <cntlr> <secs> — samples until the clone has shown one count
# for HOLD_SECS, and prints it; it fails the stage after <secs>, or on a
# sample that fails. Once its source fails, a slowed copy finishes at most
# the one region it was writing (cnagent_integtest.md, Lab facts), which
# takes a few seconds at most and can end after the hold, so the count read
# later can be the held one plus that region (stages 5c and 5d).
copy_held() {
	local deadline=$((SECONDS + $3)) got last="" since=$SECONDS
	while :; do
		got=$(clone_sample_checked "$1" "$2") || exit 1
		if [ "$got" != "$last" ]; then
			last=$got
			since=$SECONDS
		elif [ $((SECONDS - since)) -ge "$HOLD_SECS" ]; then
			break
		fi
		[ "$SECONDS" -lt "$deadline" ] ||
			die "clone_xfer: after $3 s the copy still moves: $got"
		sleep 0.5
	done
	echo "$last"
}

case_clone_xfer() {
	CASE=clone_xfer
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local sp1=0x3d1 sp2=0x3d2 cntlr=0x1 hv=1
	local nqn="$NQN_IT_PREFIX:c:vol1"
	local uuid=33333333-3333-4333-8333-333333333333
	local req1="$WORK/req-clone_xfer-cn1.json"
	local req2="$WORK/req-clone_xfer-cn2.json"
	local sample_err="$WORK/clone_xfer-sample.err"
	local out dev want got seq rev1 rev2 xnqn clonedm nsdev1 ctrl sample
	local idx bmargs bmfiles nsdev2 err1 err2 hyd tot post deadline
	local code details shape now tgt rows c1 k g c2 legdm grpdm legnqn raid0dm
	local srcpass wsect bound w0 w1 held dm before i muts mark src0 src1 cmds
	local ids again wbase json vd wcode held0
	diag_cntlr 1 "$sp1" "$cntlr"
	diag_cntlr 2 "$sp2" "$cntlr"
	dev=$(host_dev "$uuid")
	xnqn=$(xfer_nqn "$CLUSTER" "$sp1" "$C_XFER")
	clonedm=$(cn_dm_name c7 2 "$sp2" "$C_CLONE")
	# The clone meta group on CN2: the leg's wrapper (kind c9) and its
	# connection to DN2's export of the side, and the group device (kind ca);
	# and the destination td's raid0, the dm-clone's destination device.
	legdm=$(cn_dm_name c9 2 "$sp2" "$C_MLEG")
	grpdm=$(cn_dm_name ca 2 "$sp2" "$C_MGRP")
	legnqn=$(side_to_cn_nqn "$CLUSTER" "$sp2" "$C_MLEG" "${CNID[2]}")
	raid0dm=$(cn_dm_name c4 2 "$sp2" "$S_TD")
	nsdev1=$(cn_dm_name c6 1 "$sp1" "$S_NS")
	nsdev2=$(cn_dm_name c6 2 "$sp2" "$S_NS")
	# The two tds' permanent dm-errors (kind c5): what an effectively suspended
	# namespace's ns-dev is parked on (CN16 rule 1; architecture.md,
	# Namespace suspend semantics).
	err1=$(cn_dm_name c5 1 "$sp1" "$S_TD")
	err2=$(cn_dm_name c5 2 "$sp2" "$S_TD")
	# The two chunk files this case creates, as clone_bm_files sorts them:
	# LocalCloneBmPath ends in {src_slice_idx:%02x}-{bm_idx:%02x}, so the
	# pair (0, 0) and the pair (0, 1) differ only in the last segment.
	bmargs="$(hex16 "$CLUSTER") $(hex16 "${CNID[2]}") $(hex16 "$sp2") $(hex16 "$C_CLONE")"
	bmfiles=$(printf 'clone-bm-%s-00-00\nclone-bm-%s-00-01' \
		"${bmargs// /-}" "${bmargs// /-}")

	stage sp1 "stage 0: sp1 comes up on DN1/CN1 and takes the data"
	dn_pointers 1 "$sp1:$S_MLEG:$S_MSIDE" "$sp1:$S_DLEG:$S_DSIDE"
	dn_side 1 "$sp1" "$S_MLEG" "$S_MSIDE" 1 "$NONE_MGRP_ZERO_BYTES" \
		"${CNID[1]}"
	dn_side 1 "$sp1" "$S_DLEG" "$S_DSIDE" 2 "$NONE_DGRP_ZERO_BYTES" \
		"${CNID[1]}"
	bump_cn_sync 1
	out=$(cnctl 1 syncup-cn --revision "${CNREV[1]}" --cntlr "$sp1:$cntlr")
	assert_cn_info_ok "$out" "clone_xfer syncup-cn 1"
	req_none "$req1" 1 1 "$sp1" "$cntlr" 0 "$nqn" "$uuid" false
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "clone_xfer sp1"
	# The worker's created flip, as for sp2 below.
	flip_created "$out" "$req1"
	host_connect "$hv" 1 "$nqn"
	helper "$hv" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" 1 optimized 20
	make_pattern "$hv" "$WORK/pattern-c.bin" 32
	want=$(sha_range "$hv" "$WORK/pattern-c.bin" 32)
	write_range "$hv" "$WORK/pattern-c.bin" "$dev" 32
	# The destination's machine is one of the volume's hosts too: vm2 holds
	# the origin's namespace, its uuid and its nguid, before CN2's clone
	# connects to the transfer. A Linux host refuses a namespace whose uuid
	# or nguid another subsystem of the machine holds, so the clone finds
	# its source only because the transfer exports an identity of its own
	# (cnagent.md CN17).
	host_connect 2 1 "$nqn"
	helper 2 "wait_dev '$dev' 20" || die "no device node $dev on vm2"

	stage sp2 "stage 1: sp2 comes up with the identical namespace, suspended"
	dn_pointers 2 "$sp2:$S_MLEG:$S_MSIDE" "$sp2:$S_DLEG:$S_DSIDE"
	dn_side 2 "$sp2" "$S_MLEG" "$S_MSIDE" 1 "$NONE_MGRP_ZERO_BYTES" \
		"${CNID[2]}"
	dn_side 2 "$sp2" "$S_DLEG" "$S_DSIDE" 2 "$NONE_DGRP_ZERO_BYTES" \
		"${CNID[2]}"
	bump_cn_sync 2
	out=$(cnctl 2 syncup-cn --revision "${CNREV[2]}" --cntlr "$sp2:$cntlr")
	assert_cn_info_ok "$out" "clone_xfer syncup-cn 2"
	req_none "$req2" 2 2 "$sp2" "$cntlr" 2 "$nqn" "$uuid" true
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "clone_xfer sp2"
	# The worker's created flip: stage 6's rebuild after the wipe builds the
	# destination td's thin volume again over the id the copy writes into,
	# which a volume that is not created would refuse (cnagent.md CN14).
	flip_created "$out" "$req2"
	host_connect "$hv" 2 "$nqn"
	assert_eq "$(host_state "$hv" "$nqn" 2)" live "clone_xfer sp2 path state"
	assert_eq "$(host_ana "$hv" "$nqn" 2)" inaccessible \
		"clone_xfer sp2 path before the flip"
	# The positive control first, on the still-serving sp1 ns-dev: without it a
	# globally broken `open_rc` would make every assert_opens_eio below pass
	# vacuously, since its whole test is "non-zero and not a timeout".
	assert_opens_ok 1 "$nsdev1" "clone_xfer: the serving origin reads"
	# `suspended = true` on sp2's namespace means **parked**, not
	# dm-suspended: the ns-dev is live over the td's dm-error and the host
	# queues against the ANA state above (architecture.md,
	# Namespace suspend semantics, [D12]).
	assert_parked 2 "$nsdev2" "$err2" "clone_xfer sp2 stored-suspended ns-dev"
	assert_opens_eio 2 "$nsdev2" "clone_xfer sp2 stored-suspended ns-dev"

	stage xfer "stage 2: the transfer retires the origin (host IO quiesced)"
	req_set "$req1" ".xfer_list = [$(req_xfer "$C_XFER" "$nqn" 1 \
		"[\"$(cn_host_nqn "$CLUSTER" "${CNID[2]}")\"]" true)]"
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" xfer_id_to_dm_linear "$C_XFER" clone_xfer
	assert_map_ok "$out" xfer_id_to_subsystem "$C_XFER" clone_xfer
	assert_map_ok "$out" xfer_id_to_namespace "$C_XFER" clone_xfer
	# The origin is effectively suspended (CN16), which is a **park**: the
	# ns-dev is live on the td's dm-error, and a block-device walker that
	# opens it gets EIO at once instead of wedging in D state ([D12]).
	assert_parked 1 "$nsdev1" "$err1" "clone_xfer: the transfer origin"
	assert_opens_eio 1 "$nsdev1" "clone_xfer: the transfer origin"
	# The production bitmap source (architecture.md, Bitmap reads), read
	# once the origin is parked, as the read needs (cnagent.md CN26): the
	# suite pushes exactly what it read. The second 32 MiB was never
	# written, so the skip range is real.
	got=$(bitmap_hex 1 get-td-bm --sp "$sp1" --cntlr "$cntlr" --td "$S_TD" \
		--slice-idx 0 --start-block 0 --block-cnt 0)
	assert_eq "$got" 00000000ffffffff "clone_xfer sp1 td bitmap"
	# The ordering rule of architecture.md, [D12], on
	# hardware: the ANA move to `inaccessible` is
	# written before the ns-dev is touched, which is why the park needs no
	# cutover window — nvmet refuses IO to an inaccessible namespace at the
	# target, so nothing of the host's is in flight when the reload lands.
	seq=$(helper 1 "cn_events $TRACE")
	# The path is anchored on the ORIGIN's namespace: this same converge also
	# creates the transfer's own nvmet namespace, which is born inaccessible and
	# writes `ana_grpid 3` too, so an unanchored regex would be satisfied by the
	# wrong write and the ordering rule would go unpinned.
	assert_before "$seq" \
		"^write .*/subsystems/$nqn/namespaces/1/ana_grpid 3\$" \
		"^dmsetup reload $nsdev1 " \
		"clone_xfer: ANA inaccessible before the origin is parked"
	# And the whole point, node-wide: the transfer is running and NOTHING on
	# either CN is dm-suspended. This is the state a block-device scanner used
	# to wedge on for the length of the hydration.
	assert_no_suspended_dm 1 "clone_xfer: mid-transfer"
	assert_no_suspended_dm 2 "clone_xfer: mid-transfer"
	host_wait_ana "$hv" "$nqn" 1 inaccessible 30
	assert_eq "$(helper 1 "port_linked '$xnqn'")" linked \
		"clone_xfer: the xfer subsystem is on the port"
	assert_eq "$(helper 1 "allowed_hosts '$xnqn'")" \
		"$(cn_host_nqn "$CLUSTER" "${CNID[2]}")" \
		"clone_xfer: the xfer allows exactly CN2"
	# And a host the list does not name is refused: the emulated host is not
	# CN2 (cnagent.md CN17).
	host_refused "$hv" 1 "$xnqn" "clone_xfer: the xfer"

	stage gate "stage 3: the clone's group is provisioned, the clone is declared gated, then the chunk is pushed"
	# As for a slice's sides (cnagent_integtest.md, Conventions, Sides
	# first), the suite gives the clone meta group's side its pointer on DN2
	# and provisions it before any request names the clone, so the clone is
	# never provisioning-deferred (cnagent.md CN9, CN18) and stage 4's one
	# converge builds it. dn_pointers sends DN2's whole side list.
	dn_pointers 2 "$sp2:$S_MLEG:$S_MSIDE" "$sp2:$S_DLEG:$S_DSIDE" \
		"$sp2:$C_MLEG:$C_MSIDE"
	dn_side 2 "$sp2" "$C_MLEG" "$C_MSIDE" 1 "$NONE_DGRP_ZERO_BYTES" \
		"${CNID[2]}"
	req_set "$req2" ".sp_level = \"SP_LEVEL_NO_CLONE\"
		| .clone_list = [$(req_clone "$C_CLONE" "$xnqn" 1 "$S_TD" true \
			"$(req_grp "$C_MGRP" 1 "$NONE_META_BLOCKS" "$NONE_EXT1_DATA" \
				"$(req_leg "$C_MLEG" 0 "$(req_side "$C_MSIDE" 2)")")")]"
	bump_cn_rev 2
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_suppressed "$out" \
		".cntlr_info.clone_id_to_dm_clone[\"$(d16 "$C_CLONE")\"]" \
		"clone_xfer gated clone"
	assert_suppressed "$out" \
		".cntlr_info.clone_id_to_target[\"$(d16 "$C_CLONE")\"]" \
		"clone_xfer gated clone's source"
	# The level gates the dm-clone, not the clone meta group, which is a
	# group like any other under the group and leg gates (cnagent.md CN19):
	# the leg is connected and wrapped, its prober just started (CN11), and
	# the group device is a dm-linear over the leg's wrapper (CN12), while no
	# dm-clone exists.
	assert_leg_pending "$out" "$C_MLEG" "clone_xfer gated clone's group"
	assert_map_ok "$out" grp_id_to_md_raid "$C_MGRP" \
		"clone_xfer gated clone's group"
	assert_eq "$(helper 2 "dm_state $legdm")" live \
		"clone_xfer: the clone meta group's leg wrapper"
	assert_eq "$(helper 2 "dm_state $grpdm")" live \
		"clone_xfer: the clone meta group's device"
	assert_eq "$(helper 2 "dm_backing $grpdm")" \
		"$(helper 2 "dm_devno $legdm")" \
		"clone_xfer: the group device maps the leg's wrapper"
	assert_eq "$(helper 2 "dm_state $clonedm")" missing \
		"clone_xfer: the gate builds no dm-clone"
	seq=$(helper 2 "cn_events $TRACE")
	assert_before "$seq" "^dmsetup create $legdm( |\$)" \
		"^dmsetup create $grpdm( |\$)" \
		"clone_xfer: the leg's wrapper before the group device over it"
	assert_eq "$(event_cnt "$seq" "^nvme connect .*$NQN_PREFIX:4:")" 0 \
		"clone_xfer: the gate holds the source connection back (CN19)"
	cnctl 2 push-clone-bm --sp "$sp2" --cntlr "$cntlr" \
		--clone "$C_CLONE" --src-slice-idx 0 --bm-idx 0 \
		--bitmap-hex 00000000ffffffff >/dev/null
	# A second chunk of the SAME source slice at a non-zero bm_idx. It is the
	# suite's proof that bm_idx addresses a chunk within one slice's bitmap
	# and not the slice itself: src_slice_cnt is 1 here, so a gate that read
	# bm_idx as a slice index would refuse this push as an unknown source
	# slice (code 2, a hard failure of the call below). Chunk (0, 1) covers
	# bits 8*CloneBmChunkBytes upward — far past this clone's 64 regions — so
	# it is stored, reported and reloaded, and changes no discard anywhere
	# in the case; the stage 4 arithmetic below is unaffected by it.
	cnctl 2 push-clone-bm --sp "$sp2" --cntlr "$cntlr" \
		--clone "$C_CLONE" --src-slice-idx 0 --bm-idx 1 \
		--bitmap-hex ff >/dev/null
	# An equal-revision re-send is a legal full re-apply; here it is only a
	# way to read the applied set back out of the reply (cnagent_integtest.md,
	# Conventions, Revisions).
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_eq "$(jq_of "$out" '(.bm_info_list // []) | length')" 1 \
		"clone_xfer bm_info_list length"
	assert_eq "$(jq_of "$out" '.bm_info_list[0].res_id')" "$(d16 "$C_CLONE")" \
		"clone_xfer bm_info_list res_id"
	# A clone reports its applied set as chunk_id_list, ascending by the pair.
	# protojson omits a field at its zero value, so the entry for (0, 0) is
	# the empty object {} — hence the // 0 defaults
	# (cnagent_integtest.md, The driver: `cnagentctl`).
	assert_eq "$(jq_of "$out" \
		'[.bm_info_list[0].chunk_id_list[]?
		  | "\(.src_slice_idx // 0):\(.bm_idx // 0)"] | join(",")')" \
		'0:0,0:1' "clone_xfer bm_info_list chunk_id_list"
	# bm_idx_list is the migration applied set; a clone never fills it.
	assert_eq "$(jq_of "$out" '.bm_info_list[0].bm_idx_list // "unset"')" \
		unset "clone_xfer bm_info_list bm_idx_list is unset for a clone"
	# The chunk file names carry the pair as two %02x segments
	# (cnagent_integtest.md, Cases, clone_xfer; architecture.md,
	# Agent local-store paths).
	assert_eq "$(helper 2 "clone_bm_files $bmargs")" "$bmfiles" \
		"clone_xfer: both chunk files are pair-named"

	stage enable "stage 4: the copy slowed, one converge builds the dm-clone over its group and flips the host"
	# A copy over loop devices ends in well under a second, so cn2's writes
	# to its own sides, the copy's into the destination among them, are
	# slowed first, to a rate at which the copy takes about a minute
	# (throttle_to): stage 5b takes the source away in its middle, and the
	# throttle stays until stage 7, after the rebuild of stage 6.
	# Nothing the converge does waits on it but a few small metadata writes.
	THROTTLED=2
	assert_eq "$(helper 2 "throttle_to '${IP[2]}' $COPY_RATE")" throttled \
		"clone_xfer: cn2's writes to its sides slowed"
	req_set "$req2" '.sp_level = "SP_LEVEL_READWRITE"'
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" clone_id_to_target "$C_CLONE" clone_xfer
	assert_map_ok "$out" clone_id_to_dm_clone "$C_CLONE" clone_xfer
	assert_map_ok "$out" grp_id_to_md_raid "$C_MGRP" clone_xfer
	seq=$(helper 2 "cn_events $TRACE")
	# The group the gated stage built is kept as it is: lowering the level
	# adds the dm-clone and its source connection to what the converge
	# wants, and nothing of the group (cnagent.md CN18, CN19).
	assert_absent "$seq" "^dmsetup create $grpdm( |\$)" \
		"clone_xfer: the clone meta group is not built again"
	# The dm-clone's metadata device is the clone meta group's device (CN18
	# steps 2 and 3), which field 4 of its table names.
	assert_eq "$(helper 2 "dm_backing $clonedm")" \
		"$(helper 2 "dm_devno $grpdm")" \
		"clone_xfer: the dm-clone's metadata device is its group's"
	# The log-arithmetic proof that geometry and inversion are right: skip
	# bits 32..63 coalesce into one 32 MiB range at 32 MiB, the converge's
	# one discard.
	assert_eq "$(event_cnt "$seq" '^discard ')" 1 \
		"clone_xfer: exactly one discard in the converge"
	assert_eq "$(event_line "$seq" \
		"^discard --offset 33554432 --length 33554432 /dev/mapper/$clonedm\$")" \
		"$(event_line "$seq" '^discard ')" \
		"clone_xfer: the discard range, on the clone"
	assert_before "$seq" "^dmsetup create $clonedm( |\$)" \
		"^discard .*/dev/mapper/$clonedm\$" \
		"clone_xfer: the chunk lands after the clone is created"
	assert_before "$seq" "^discard .*/dev/mapper/$clonedm\$" \
		"^dmsetup message $clonedm 0 enable_hydration\$" \
		"clone_xfer: hydration is enabled after the chunk (CN18 step 5)"
	# CN18 step 3: every dnv dm-clone carries no_discard_passdown, without exception —
	# it is what keeps the hydration discard above metadata-only instead of
	# also erasing the destination.
	#
	# The whole feature list is pinned, not just the one word: the exact
	# `2 no_hydration no_discard_passdown` CloneTable (agent/dm.go) emits
	# from its derived feature count, the same string CN18 step 3
	# and architecture.md, [D7], name. The
	# `dmsetup message $clonedm 0 enable_hydration`
	# asserted a few lines above does NOT weaken it — dm-clone's
	# STATUSTYPE_TABLE reprints the constructor args saved by copy_ctr_args
	# verbatim (drivers/md/dm-clone-target.c), and only `dmsetup status`
	# (STATUSTYPE_INFO) recomputes the live flags. The grep is scoped to this
	# clone's device by name, so nothing else on the node can satisfy it. A
	# substring test for no_discard_passdown alone accepts
	# `1 no_discard_passdown`, i.e. a clone created with hydration already
	# enabled, which would copy the very regions the pushed chunk
	# (architecture.md, Bitmap push protocol) asked to skip.
	got=$(helper 2 "dm_table $clonedm")
	printf '%s\n' "$got" |
		grep -qE ' 2 no_hydration no_discard_passdown( |$)' ||
		die "clone_xfer: dm-clone table is not '2 no_hydration no_discard_passdown': $got"
	host_wait_ana "$hv" "$nqn" 2 optimized 30
	assert_eq "$(host_ana "$hv" "$nqn" 1)" inaccessible \
		"clone_xfer: the source stays retired"

	stage sample "stage 5: the bitmap jump, then a read-through probe"
	sample=$(cnctl 2 wait-hydrated --sp "$sp2" --cntlr "$cntlr" \
		--clone "$C_CLONE" --min-first 32 --sample-only)
	if [ "${sample%%/*}" -lt "${sample##*/}" ]; then
		log "clone_xfer: read-through window HIT ($sample hydrated)"
	else
		log "clone_xfer: WARNING read-through window missed ($sample)"
	fi
	drop_caches "$hv"
	want=$(sha_range "$hv" "$WORK/pattern-c.bin" 1 31)
	assert_eq "$(sha_range "$hv" "$dev" 1 31)" "$want" \
		"clone_xfer read-through of MiB 31"

	stage late "stage 5a: a grown chunk onto the dm-clone that serves, its namespace device paused around the apply"
	# Chunk (0, 0) grown by one byte past this clone's 64 regions
	# (architecture.md, [D8]): a payload that differs from the stored one,
	# so cn2 stores it and applies it while the namespace device maps the
	# dm-clone (cnagent.md CN22). Its discard is the stored chunk's, over
	# regions the build marked already, so the count of regions held as
	# copied keeps its value; what the stage reads is the apply on a
	# dm-clone that serves: the copy stopped and waited out, the namespace
	# device suspended, the discard landed, the device resumed and the copy
	# started again, in that order (architecture.md, Bitmap push protocol,
	# The apply pauses the writers). The copy is still slowed, so the wait
	# for the copy in flight is a real one. The dn suite's late push proves
	# the count of a chunk applied while its dm-clone serves.
	cnctl 2 push-clone-bm --sp "$sp2" --cntlr "$cntlr" \
		--clone "$C_CLONE" --src-slice-idx 0 --bm-idx 0 \
		--bitmap-hex 00000000ffffffff00 >/dev/null
	seq=$(helper 2 "cn_events $TRACE")
	assert_before "$seq" "^dmsetup message $clonedm 0 disable_hydration\$" \
		"^dmsetup suspend $nsdev2\$" \
		"clone_xfer: the copy stopped before the namespace device's pause"
	assert_before "$seq" "^dmsetup suspend $nsdev2\$" \
		"^discard --offset 33554432 --length 33554432 /dev/mapper/$clonedm\$" \
		"clone_xfer: the late discard lands inside the pause"
	assert_before "$seq" \
		"^discard --offset 33554432 --length 33554432 /dev/mapper/$clonedm\$" \
		"^dmsetup resume $nsdev2\$" \
		"clone_xfer: the namespace device resumed after the discard"
	assert_before "$seq" "^dmsetup resume $nsdev2\$" \
		"^dmsetup message $clonedm 0 enable_hydration\$" \
		"clone_xfer: the copy started again after the pause"
	json=$(helper 2 "cn_msg $TRACE 'os command'")
	log "clone_xfer: the namespace device paused for $(printf '%s\n' "$json" |
		"$JQ" -rs --arg d "$nsdev2" '
		    [.[] | select(.cmd == "dmsetup" and (.args | index($d)) != null)]
		    | ((map(select(.args[0] == "resume"))[-1].time // "") + " " +
		       (map(select(.args[0] == "suspend"))[0].time // ""))' |
		{ read -r resumed suspended
		  echo $(( ($(date -d "$resumed" +%s%N) -
		      $(date -d "$suspended" +%s%N)) / 1000000 )); }) ms"
	assert_eq "$(helper 2 "dm_state $nsdev2")" live \
		"clone_xfer: the namespace device serves after the late push"
	assert_eq "$(host_ana "$hv" "$nqn" 2)" optimized \
		"clone_xfer: the host's path to cn2 stays optimized"

	stage hold "stage 5b: the source loses its namespace in the middle of the copy, which then holds"
	# The copy runs slowed (stage 4). Once it has copied a region past the
	# chunk's 32, a count that kept metadata shows and freshly formatted
	# metadata does not, CN1's export of the transfer loses its namespace
	# behind both agents' backs, as in stage 7b, and the copy stops at a
	# count that holds while the dm-clone stays in read-write mode
	# (cnagent_integtest.md, Lab facts). The namespace node goes from cn2
	# with it, though the dm-clone holds it open: the source's namespace
	# then comes back under a new device number (stage 5d), which the stage
	# measures rather than assumes. The rest of the case reads the held count
	# against what the clone does next.
	sample=$(copied_past "$sp2" "$cntlr" 32 60)
	log "clone_xfer: the copy has reached $sample when the source goes"
	assert_eq "$(helper 2 "subsys_shape '$xnqn'")" "1 1 1" \
		"clone_xfer: controllers, live ones and namespace nodes of the source on cn2"
	assert_eq "$(helper 1 "drop_namespaces '$xnqn'")" dropped \
		"clone_xfer: the transfer's namespace dropped"
	assert_eq "$(helper 2 "shape_after '$xnqn' '1 1 1' 10")" "1 1 0" \
		"clone_xfer: the source's shape on cn2 once its namespace is gone"
	held=$(copy_held "$sp2" "$cntlr" 60)
	hyd=${held%%/*}
	tot=${held##*/}
	log "clone_xfer: the copy holds at $held"
	[ "$hyd" -gt 32 ] && [ "$hyd" -lt "$tot" ] ||
		die "clone_xfer: the copy holds at $held, want more than the" \
			"chunk's 32 regions and fewer than all $tot"

	stage restart "stage 5c: cn2's agent restarts over the held copy and leaves it as it is"
	# The kernel keeps the stack while the agent is down, and the startup
	# reconcile converges it as it is (cnagent.md CN2): the source has no
	# namespace, so CN18 step 1 ends the clone's pass before the dm-clone is
	# touched, and the dm-clone that serves serves on (CN16 rule 5). With
	# the copy held, the count it shows after the restart is the held count,
	# or more by at most the regions the dm-clone can have in flight
	# (CLONE_HYDR_THRESHOLD): the region in flight when the source went
	# writes into a destination the token bucket slows, and it can end after
	# the hold's samples, its count stepping once its write has ended
	# (cnagent_integtest.md, Lab facts). That count is the held one from here
	# on, for stage 5d's and stage 6's counts. The dm-clone, its clone meta
	# group's device and that group's leg wrapper keep their device numbers
	# and their tables; and the fresh log holds no mutation at all. Each pass reads the
	# dm-clone for its rows (CN18): the reconcile under its own trace id
	# (CN2), and the reads the samples' rounds start under the stage's. No
	# read starts before the startup pass has ended (dnagent.md SH33), so a
	# read of the dm-clone under the stage's id means the log holds the
	# whole reconcile; that read and the reconcile's are the positive
	# control. Nothing else runs: no converge follows the reconcile but the
	# one a re-send brings, and a read of the restarted agent names nothing
	# here (CN30), so the dm-clone is read under no third trace id, six
	# seconds after the first sample as at once.
	before=()
	for dm in "$clonedm" "$grpdm" "$legdm"; do
		before+=("$(helper 2 "dm_devno $dm") $(helper 2 "dm_table $dm")")
	done
	assert_eq "$(helper 2 "kill_role cn")" stopped "clone_xfer: cn2 stopped"
	sshv 2 "mv $CN_LOG $WORK/cn-agent.pre-held-restart.log"
	start_cn_agent 2
	out=$(cnctl 2 get-cn-size --wait 60)
	assert_eq "$(jq_of "$out" .size)" "$CN_CAPACITY" \
		"clone_xfer cn2 size after the restart"
	held0=$held
	sample=$(clone_sample_checked "$sp2" "$cntlr") || exit 1
	[ "${sample##*/}" = "$tot" ] && [ "${sample%%/*}" -ge "$hyd" ] &&
		[ "${sample%%/*}" -le $((${held0%%/*} + CLONE_HYDR_THRESHOLD)) ] ||
		die "clone_xfer: the hydrated count after the restart reads $sample," \
			"want the held $held or at most $CLONE_HYDR_THRESHOLD more"
	if [ "$sample" = "$held" ]; then
		log "clone_xfer: the count after the restart is the held $held"
	else
		log "clone_xfer: the count after the restart is $sample, the region" \
			"in flight at the hold's $held having ended since"
		held=$sample
		hyd=${held%%/*}
	fi
	i=0
	for dm in "$clonedm" "$grpdm" "$legdm"; do
		assert_eq "$(helper 2 "dm_devno $dm") $(helper 2 "dm_table $dm")" \
			"${before[$i]}" \
			"clone_xfer: $dm's device number and table across the restart"
		i=$((i + 1))
	done
	cmds=$(helper 2 "cn_cmds_since 0 'dmsetup '")
	ids=$(printf '%s\n' "$cmds" | awk -v t="$TRACE" -v dm="$clonedm" \
		'$1 != t && ($3 == "status" || $3 == "table") && $NF == dm &&
			!seen[$1]++ {n++} END {print n + 0}')
	again=$(printf '%s\n' "$cmds" | awk -v t="$TRACE" -v dm="$clonedm" \
		'$1 == t && ($3 == "status" || $3 == "table") && $NF == dm {n++}
			END {print n + 0}')
	assert_eq "$ids" 1 \
		"clone_xfer: trace ids besides $TRACE the restarted agent read the dm-clone under"
	[ "$again" -ge 1 ] ||
		die "clone_xfer: no read of the stage's rounds read the dm-clone" \
			"after the restart: $cmds"
	sleep 6
	ids=$(helper 2 "cn_cmds_since 0 'dmsetup '" | awk -v t="$TRACE" \
		-v dm="$clonedm" '$1 != t && ($3 == "status" || $3 == "table") &&
			$NF == dm && !seen[$1]++ {n++} END {print n + 0}')
	assert_eq "$ids" 1 \
		"clone_xfer: trace ids besides $TRACE the restarted agent read the dm-clone under, six seconds on"
	log "clone_xfer: the restarted agent's log reads the dm-clone under the" \
		"reconcile's trace id and $TRACE alone"
	muts=$(helper 2 mutations)
	[ -z "$muts" ] ||
		die "clone_xfer: cn2 mutated after the restart:"$'\n'"$muts"
	# The rows of a source with no namespace (CN18, CN28): the source's
	# MISSING, which sets no health epoch, and the dm-clone's and its
	# group's OK, as the dm-clone serves. The info read answers from the
	# sample's fresh round or a later one.
	out=$(cnctl 2 get-cntlr-info --sp "$sp2" --cntlr "$cntlr")
	assert_map_status "$out" clone_id_to_target "$C_CLONE" \
		RES_STATUS_MISSING "no namespace" "clone_xfer after the restart"
	assert_source_fault "$out" "$C_CLONE" "$C_MGRP" \
		"clone_xfer after the restart"
	assert_map_ok "$out" clone_id_to_dm_clone "$C_CLONE" \
		"clone_xfer after the restart"
	assert_map_ok "$out" grp_id_to_md_raid "$C_MGRP" \
		"clone_xfer after the restart"
	assert_eq "$(host_ana "$hv" "$nqn" 2)" optimized \
		"clone_xfer: the host's path to cn2 across the restart"

	stage giveback "stage 5d: the source gets its namespace back; cn2's read names the dm-clone, and the re-send reloads it onto the source and the copy goes on"
	# CN1 gets its request again at the revision it stored, as the worker
	# re-sends one, and the transfer's converge builds the namespace it lost
	# (cnagent.md CN17). On cn2 the namespace comes back under a new
	# multipath head (stage 5b), so the dm-clone still names the source's
	# old device number and reads nothing from it. Nothing of cn2 changes
	# by itself: a read of cn2 finds the source ready again and the
	# dm-clone's table naming another source number, and names the dm-clone
	# (cnagent.md CN18, CN30). The SyncupCntlr the stage re-sends on that
	# code, as the worker would, at the revision cn2 holds and under the
	# round's trace id, reloads the dm-clone onto the source's new number,
	# the one positional argument that differs, with hydration off, tries
	# the chunk again with the ns-devs paused, which marks nothing new since
	# the first build marked the chunk's regions (architecture.md, Bitmap
	# push protocol, The apply pauses the writers), and enables hydration
	# (CN18 steps 1, 3, 4 and 5). The reload suspends the
	# dm-clone first, which commits its metadata to the group, so the
	# reloaded dm-clone loads the held count. One over metadata formatted
	# anew would count the chunk's 32 and climb from there, copying the
	# regions copied before the hold once more, so a first sample taken a
	# few seconds after the re-send's enable could read the held count on
	# such a dm-clone too: the check here is a quick one, and stage 6's
	# write count is what tells the two apart whatever the timing. The copy
	# then goes on, slowed still, and stage 6 wipes cn2 in the middle of it.
	#
	# Stage 6 counts what the copy writes into the destination raid0 from
	# here on, so the write count is read first, while the copy still
	# holds, at a moment no write of the copy is in flight: every copy the
	# dm-clone starts while its source fails every read writes nothing, and
	# a region whose copy failed as the source went has left in it whatever
	# part of its block it wrote (cnagent_integtest.md, Lab facts), but the
	# region in flight when the source went may still be writing, slowed,
	# part of its block in the count and its region not counted yet. So the
	# count is read once the raid0 has no write in flight and its count
	# stands for a second (dm_wquiet), with the same hydrated count on both
	# sides of that read, and a hydrated count past the held one, by at most
	# the regions in flight since stage 5b's hold, is the held one from here
	# on.
	deadline=$((SECONDS + 30))
	while :; do
		sample=$(clone_sample_checked "$sp2" "$cntlr") || exit 1
		wbase=$(helper 2 "dm_wquiet $raid0dm") ||
			die "clone_xfer: the destination raid0's write count could not" \
				"be read before the source came back"
		again=$(clone_sample_checked "$sp2" "$cntlr") || exit 1
		[ "$again" != "$sample" ] || [ "${wbase%% *}" = busy ] || break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "clone_xfer: for 30 s the destination raid0 was never quiet" \
				"between two equal hydrated counts: $sample, '$wbase', $again"
	done
	[ "${sample%%/*}" -ge "$hyd" ] &&
		[ "${sample%%/*}" -le $((${held0%%/*} + CLONE_HYDR_THRESHOLD)) ] ||
		die "clone_xfer: the held copy counts $sample before the source comes" \
			"back, want the held $held, or at most $CLONE_HYDR_THRESHOLD more" \
			"than stage 5b's $held0"
	if [ "$sample" != "$held" ]; then
		log "clone_xfer: the held copy counts $sample before the source" \
			"comes back, past $held: the region in flight has ended since"
		held=$sample
		hyd=${held%%/*}
	fi
	log "clone_xfer: the destination raid0 holds $wbase sectors written" \
		"when the source comes back, the copy holding at $held"
	mark=$(helper 2 cn_log_lines)
	src0=$(helper 2 "dm_table $clonedm" | awk '{print $6}')
	[ -n "$src0" ] || die "clone_xfer: the dm-clone's table could not be read"
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" xfer_id_to_namespace "$C_XFER" \
		"clone_xfer: the transfer's namespace back"
	# The worker's round on cn2: its read names the dm-clone once the
	# source's new head is there; the poll's fresh rounds start the reads.
	deadline=$((SECONDS + 30))
	while :; do
		vd=$(check_verdict 2 "$sp2" "$cntlr" "$rev2")
		case "$vd" in
		"4 "*"enumeration failed: $clonedm: "*) break ;;
		esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "clone_xfer: 30 s after the source's namespace came back" \
				"cn2's check round reads '$vd', want the dm-clone named"
		sleep 0.5
	done
	log "clone_xfer: cn2's verdict: $vd"
	assert_eq "$(helper 2 "dm_table $clonedm" | awk '{print $6}')" "$src0" \
		"clone_xfer: the dm-clone's source before the re-send"
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" clone_id_to_dm_clone "$C_CLONE" \
		"clone_xfer: the dm-clone after the re-send"
	src1=$(helper 2 "dm_table $clonedm" | awk '{print $6}')
	[ -n "$src1" ] && [ "$src1" != "$src0" ] ||
		die "clone_xfer: after the re-send the dm-clone still names its" \
			"old device $src0"
	log "clone_xfer: the dm-clone's source moved from $src0 to $src1"
	sample=$(clone_sample "$sp2" "$cntlr")
	[ "${sample##*/}" = "$tot" ] && [ "${sample%%/*}" -ge "$hyd" ] ||
		die "clone_xfer: the reloaded dm-clone counts $sample, fewer than" \
			"the held $held: it did not load the metadata its group holds"
	sample=$(copied_past "$sp2" "$cntlr" "$hyd" 60)
	log "clone_xfer: the copy goes on: $sample"
	assert_eq "$(helper 2 "dm_devno $clonedm")" "${before[0]%% *}" \
		"clone_xfer: the dm-clone's device number across the reload"
	assert_eq "$(helper 2 "dm_backing $clonedm")" \
		"$(helper 2 "dm_devno $grpdm")" \
		"clone_xfer: the reloaded dm-clone's metadata device is its group's"
	# Who did it: every command cn2 ran since the mark, each with its trace
	# id. The reload, the chunk and the enable are the re-send's, under the
	# stage's trace id, and cn2 saw that one SyncupCntlr; nothing ran under
	# an id of cn2's own. The chunk lands after the reload with the
	# namespace device paused around it (architecture.md, Bitmap push
	# protocol, The apply pauses the writers), before hydration is enabled.
	cmds=$(helper 2 "cn_cmds_since $mark ''")
	seq=$(printf '%s\n' "$cmds" | cut -d' ' -f2-)
	assert_absent "$seq" "^dmsetup create $clonedm( |\$)" \
		"clone_xfer giveback: no new dm-clone"
	assert_before "$seq" "^dmsetup reload $clonedm .* $src1 " \
		"^dmsetup suspend $nsdev2\$" \
		"clone_xfer giveback: the namespace device paused after the reload"
	assert_before "$seq" "^dmsetup suspend $nsdev2\$" \
		"^discard --offset 33554432 --length 33554432 /dev/mapper/$clonedm\$" \
		"clone_xfer giveback: the chunk lands inside the pause"
	assert_before "$seq" \
		"^discard --offset 33554432 --length 33554432 /dev/mapper/$clonedm\$" \
		"^dmsetup resume $nsdev2\$" \
		"clone_xfer giveback: the namespace device resumed after the chunk"
	assert_before "$seq" \
		"^discard --offset 33554432 --length 33554432 /dev/mapper/$clonedm\$" \
		"^dmsetup message $clonedm 0 enable_hydration\$" \
		"clone_xfer giveback: the chunk lands before hydration"
	assert_absent "$seq" "^discard-failed .*/dev/mapper/$clonedm\$" \
		"clone_xfer giveback: no discard of the chunk fails"
	[ "$(printf '%s\n' "$cmds" | grep -cE "^$TRACE dmsetup reload $clonedm ")" = 1 ] ||
		die "clone_xfer giveback: the re-send did not reload the dm-clone" \
			"once under the stage's trace $TRACE: $cmds"
	[ -z "$(printf '%s\n' "$cmds" | grep -v "^$TRACE " || true)" ] ||
		die "clone_xfer giveback: cn2 ran commands under trace ids of its" \
			"own: $cmds"
	assert_eq "$(helper 2 "cn_requests_since $mark SyncupCntlr $(d16 "$sp2") $(d16 "$cntlr")")" \
		1 "clone_xfer giveback: SyncupCntlr requests on cn2 since the source came back"

	stage wipe "stage 6: CN2 loses its kernel state in the middle of the copy; the rebuilt clone keeps its copied regions (architecture.md, Clone metadata durability)"
	# The clone's metadata is on its clone meta group, a side on DN2 that the
	# wipe leaves, so the agent rebuilds the clone from the request it
	# stored: the startup reconcile connects the group's leg, builds the
	# group device and creates the dm-clone over the metadata the group
	# holds (cnagent.md CN2, CN18), and where one of its steps fails, a
	# read names what a converge would still do and the stage, playing the
	# worker, re-sends the stored request on that code (CN30): the copy goes
	# on from where it was.
	#
	# The wipe-time sample (cnagent_integtest.md, Cases, clone_xfer) is what
	# the rebuilt clone is held to. The copy is still slowed, so the wipe
	# falls in its middle: the sample, taken immediately before the kill,
	# counts more than the held count and fewer than every region, which the
	# stage asserts. wipe_cn removes the dm-clone while its group is still
	# connected, and the removal commits its metadata to the group, so the
	# count the rebuilt dm-clone loads is at least the sample's.
	#
	# The sample comes with the write count of the destination raid0 that
	# stage 1 built, which only the copy has written into: the host has only
	# read, and the chunk's discards do not pass down (CN18 step 3). What the
	# copy wrote there since the source came back is that count less the
	# one stage 5d read while the copy held: until 5d's reload the dm-clone
	# reads its old source, which fails every read, so a copy that fails in
	# between writes nothing. A region's copy writes one block, one region
	# in flight at most, so between two samples that read the same count,
	# no region having ended in between, what it wrote holds exactly one
	# whole block for each region the count has copied past the held count,
	# beside at most part of the one in flight (cnagent_integtest.md, Lab
	# facts). A dm-clone that stage 5d reloaded over metadata formatted anew
	# would have copied the regions copied before the hold once more, one at
	# least as the held count is past the chunk's 32, and shows more whole
	# blocks, whatever the timing of 5d's first sample; fewer would mean the
	# write count does not see the copy, which makes the check its own
	# control, as the sample counts more than the held count.
	deadline=$((SECONDS + 60))
	while :; do
		sample=$(clone_sample "$sp2" "$cntlr")
		wsect=$(helper 2 "dm_wsect $raid0dm") ||
			die "clone_xfer: the destination raid0's write count could not" \
				"be read before the wipe"
		again=$(clone_sample "$sp2" "$cntlr")
		[ "$again" != "$sample" ] || break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "clone_xfer: for 60 s no two samples around the write count" \
				"read the same count, the last $sample and $again"
	done
	hyd=${sample%%/*}
	[ "${sample##*/}" = "$tot" ] && [ "$hyd" -gt "${held%%/*}" ] &&
		[ "$hyd" -lt "$tot" ] ||
		die "clone_xfer: the wipe-time sample is $sample, want more than" \
			"the held $held and fewer than all $tot regions"
	log "clone_xfer: the copy is at $sample when cn2 is wiped, its" \
		"destination written $wsect sectors, $((wsect - wbase)) of them" \
		"since the source came back"
	[ "$(((wsect - wbase) / (BLOCK_SIZE / 512)))" -eq \
		"$((hyd - ${held%%/*}))" ] ||
		die "clone_xfer: the copy wrote $((wsect - wbase)) sectors into" \
			"the destination since the source came back," \
			"$(((wsect - wbase) / (BLOCK_SIZE / 512))) whole regions," \
			"while the count $sample has copied $((hyd - ${held%%/*}))" \
			"past the held $held: more is a region copied twice, so stage" \
			"5d's reload did not load the metadata its group holds; fewer" \
			"is a write count that does not see the copy"
	assert_eq "$(helper 2 "kill_role cn")" stopped "clone_xfer: cn2 stopped"
	sshv 2 "mv $CN_LOG $WORK/cn-agent.pre-wipe.log"
	helper 2 "wipe_cn $(hex16 "${CNID[2]}")"
	start_cn_agent 2
	# get-cn-size --wait waits for the startup pass to end, not only for the
	# gRPC listener, which opens first (dnagent.md SH33), so the wait-up
	# budget is the rebuild's: the legs and the source connect again, and
	# the groups, the pool and the dm-clone are built and the chunk is
	# applied again before it answers, unless a step fails and the pass
	# leaves the rest to a later converge (cnagent.md CN18).
	out=$(cnctl 2 get-cn-size --wait 120)
	assert_eq "$(jq_of "$out" .size)" "$CN_CAPACITY" "clone_xfer cn2 size"
	# The worker's rounds before the sample: while a read names what the
	# reconcile left undone, the stored request is re-sent at the revision
	# cn2 holds, until a round reads clean (dnv-worker.md RW4).
	resync_until_clean 2 "$sp2" "$cntlr" "$rev2" "$req2" 60 \
		"clone_xfer rebuild"
	# The rebuilt clone's first sample, taken as soon as a dm-clone answers:
	# a dm-clone over a freshly formatted metadata device would count only
	# what the chunk marks, and climb from there, slowed. A sample that finds
	# no dm-clone status is taken again; any other failure of the sample
	# ends the case with the driver's words.
	deadline=$((SECONDS + 30))
	until post=$(clone_sample "$sp2" "$cntlr" 2>"$sample_err"); do
		grep -q "no dm-clone status" "$sample_err" ||
			die "clone_xfer: the rebuilt clone's sample failed:" \
				"$(cat "$sample_err")"
		[ "$SECONDS" -lt "$deadline" ] ||
			die "clone_xfer: no dm-clone answered within 30 s of the" \
				"rebuild: $(cat "$sample_err")"
		sleep 0.5
	done
	case "$post" in
	[0-9]*/[1-9]*) ;;
	*) die "clone_xfer: no hydration sample after the rebuild: '$post'" ;;
	esac
	log "clone_xfer: the rebuilt clone's first sample is $post"
	assert_eq "${post##*/}" "$tot" \
		"clone_xfer: the rebuilt clone's region count"
	[ "${post%%/*}" -ge "$hyd" ] ||
		die "clone_xfer: the rebuilt clone counts ${post%%/*} regions" \
			"hydrated, fewer than the $hyd it counted before the wipe:" \
			"it did not load the metadata its group holds"
	# The restarted agent's probers start over, and cn2 is sp2's primary. The
	# info read answers from the observation the poll saw clear, or a later
	# one.
	wait_legs_probed 2 "$sp2" "$cntlr" 20 "clone_xfer post-wipe"
	out=$(cnctl 2 get-cntlr-info --sp "$sp2" --cntlr "$cntlr")
	assert_all_ok "$out" .cntlr_info "clone_xfer post-wipe cntlr"
	# The reconcile mints its own trace id, so the freshly rotated log is the
	# filter: it holds the rebuild, the reconcile's and that of any re-send
	# above, and the reads, and nothing else. The group's leg wrapper,
	# then its device, then the dm-clone over it, then the source chunk
	# again, before hydration is enabled (CN18 steps 2 to 5). dm-clone drops
	# the discard of a region its metadata already counts as copied, so the
	# chunk changes nothing here, and the agent applies it all the same.
	seq=$(helper 2 cn_events)
	assert_before "$seq" "^dmsetup create $legdm( |\$)" \
		"^dmsetup create $grpdm( |\$)" \
		"clone_xfer rebuild: the leg's wrapper before the group device"
	assert_before "$seq" "^dmsetup create $grpdm( |\$)" \
		"^dmsetup create $clonedm( |\$)" \
		"clone_xfer rebuild: the group device before the dm-clone"
	assert_before "$seq" "^dmsetup create $clonedm( |\$)" \
		"^discard .*/dev/mapper/$clonedm\$" \
		"clone_xfer rebuild: the chunk lands after the dm-clone is created"
	assert_before "$seq" "^discard .*/dev/mapper/$clonedm\$" \
		"^dmsetup message $clonedm 0 enable_hydration\$" \
		"clone_xfer rebuild: the chunk lands before hydration"
	assert_eq "$(helper 2 "dm_backing $clonedm")" \
		"$(helper 2 "dm_devno $grpdm")" \
		"clone_xfer rebuild: the dm-clone's metadata device is its group's"
	out=$(cn_syncup_cntlr 2 "$req2")
	# The store was untouched by the wipe, so the reconcile rebuilt the
	# applied set from the files — both pairs, decoded out of the persisted
	# requests rather than parsed out of the names.
	assert_eq "$(jq_of "$out" \
		'[.bm_info_list[0].chunk_id_list[]?
		  | "\(.src_slice_idx // 0):\(.bm_idx // 0)"] | join(",")')" \
		'0:0,0:1' "clone_xfer: the chunk files survived the wipe"
	assert_eq "$(helper 2 "clone_bm_files $bmargs")" "$bmfiles" \
		"clone_xfer: both pair-named chunk files survived the wipe"
	# The wipe killed the host's sp2 controller with DNR; it never reconnects
	# on its own, and -n would take the live sp1 path with it
	# (cnagent_integtest.md, Cases, clone_xfer).
	ctrl=$(helper "$hv" "ctrl_of '$nqn' '${IP[2]}'")
	if [ "$ctrl" = none ]; then
		log "clone_xfer: the dead sp2 controller is already gone"
	else
		sshv "$hv" "nvme disconnect -d /dev/$ctrl"
	fi
	host_connect "$hv" 2 "$nqn"
	host_wait_ana "$hv" "$nqn" 2 optimized 30

	stage hydrate "stage 7: hydration runs to completion, copying no region copied before the wipe"
	# The copy runs at full speed from here: the throttle goes, and the
	# reading after its removal is what shows it gone.
	assert_eq "$(helper 2 unthrottle)" unthrottled \
		"clone_xfer: cn2's writes to its sides at full speed again"
	assert_eq "$(helper 2 throttle_rules)" "" \
		"clone_xfer: no throttle left on cn2"
	THROTTLED=0
	cnctl 2 wait-hydrated --sp "$sp2" --cntlr "$cntlr" --clone "$C_CLONE" \
		--interval 0.5 --timeout 120 >/dev/null
	# What the rebuilt dm-clone copied it wrote into its destination, the
	# destination td's raid0, which the rebuild created after the wipe and
	# nothing else has written since: the host has not written, and the
	# chunk's discard does not pass down (CN18 step 3). So that device's write
	# count is the rebuilt clone's copy. With its metadata kept it copies at
	# most the regions, one block each, that the wipe-time sample had left,
	# fewer than the chunk's 32 as the sample counts more than the held
	# count; a dm-clone over freshly formatted metadata would copy the
	# source's written half again, all 32. The verify stage's write through
	# the same device is the count's positive control.
	wsect=$(helper 2 "dm_wsect $raid0dm") ||
		die "clone_xfer: the destination raid0's write count could not be read"
	bound=$(((tot - hyd) * BLOCK_SIZE / 512))
	log "clone_xfer: the rebuilt clone wrote $wsect sectors into its" \
		"destination, at most $bound allowed"
	[ "$wsect" -le "$bound" ] ||
		die "clone_xfer: the rebuilt clone wrote $wsect sectors into its" \
			"destination, more than the $((tot - hyd)) regions the" \
			"wipe-time sample left to copy ($bound sectors): it copied" \
			"regions again"

	stage srcgone "stage 7b: the source loses its namespace; the clone's rows read one status on every channel"
	# CN1's export of the transfer loses its namespace behind both agents'
	# backs, the export and CN2's controller of it staying, and one rule
	# judges the clone in a converge and in the agent's read (cnagent.md
	# CN18, CN28): its two rows, its clone meta group's row and its
	# destination namespace's two read one status, with one epoch, on a
	# converge, a fresh CheckCntlr round — a read made after that converge —,
	# a GetCntlrInfo answering from the same observation or a later one, and a
	# second converge. The source's row reads MISSING, which sets no health
	# epoch, and the other four OK. What
	# serves is not the rows' to decide (CN16): the namespace keeps serving
	# through the hydrated dm-clone, and the agent's read still proves the
	# hydration the gateway's checks read.
	#
	# The state compared is measured, never assumed, as the dn suite's lost
	# source is (dnagent_integtest.md, Cases, migr_full): CN2's node must read
	# the source with a live controller and no namespace node. Should the
	# namespace node the dm-clone holds open outlive its namespace instead,
	# both agents would read a source that serves, so the stage drops the
	# whole export and compares the rows once CN2's controller of it is gone;
	# the log says which of the two it compared, and the finalize below then
	# finds no controller to disconnect. Any other reading fails the stage,
	# and so does a reading that moved by the end of the comparison.
	#
	# Every channel answers one code. Over a live controller with no
	# namespace the code is zero: a converge connects nowhere beside a
	# controller, so nothing of the clone is named (cnagent.md CN18, CN30).
	# With no controller a read names the source's endpoint, which only a
	# converge connects, and the converges, which name no such endpoint
	# themselves, answer zero (CN30). Either way cn2 runs nothing by itself
	# between the stage's calls: every command it runs is under the stage's
	# trace id (cnagent.md CN10, No converge in the background).
	mark=$(helper 2 cn_log_lines)
	assert_eq "$(helper 2 "subsys_shape '$xnqn'")" "1 1 1" \
		"clone_xfer: controllers, live ones and namespace nodes of the source on cn2"
	assert_eq "$(helper 1 "drop_namespaces '$xnqn'")" dropped \
		"clone_xfer: the transfer's namespace dropped"
	assert_eq "$(helper 1 "port_linked '$xnqn'")" linked \
		"clone_xfer: the transfer's export once its namespace is gone"
	shape=$(helper 2 "shape_after '$xnqn' '1 1 1' 10")
	case "$shape" in
	"1 1 0")
		log "clone_xfer: cn2 holds a live controller of the source and no" \
			"namespace node"
		;;
	"1 1 1")
		log "clone_xfer: WARNING the source's namespace node outlived its" \
			"namespace while the dm-clone held it; dropping the whole export"
		assert_eq "$(helper 1 "drop_subsystem '$xnqn'")" dropped \
			"clone_xfer: the transfer's export dropped"
		shape=$(helper 2 "wait_no_ctrl '$xnqn' 30") ||
			die "clone_xfer: cn2 still holds a controller of the source" \
				"30 s after the export was dropped"
		log "clone_xfer: cn2 holds no controller of the source (shape" \
			"'$shape')"
		;;
	*)
		die "clone_xfer: cn2 reads the source subsystem as '$shape' after" \
			"the namespace drop, want '1 1 0' (controllers, live ones," \
			"namespace nodes)"
		;;
	esac
	# The stored request again, at its own revision.
	if [ "$shape" = "1 1 0" ]; then wcode=0; else wcode=4; fi
	c1=$(cn_syncup_cntlr 2 "$req2")
	assert_eq "$(helper 2 "dm_backing $nsdev2")" \
		"$(helper 2 "dm_devno $clonedm")" \
		"clone_xfer: the ns-dev still serves through the dm-clone"
	assert_eq "$(host_ana "$hv" "$nqn" 2)" optimized \
		"clone_xfer: the host's path to cn2 stays optimized"
	sleep 1.1
	k=$(cnctl 2 check-cntlr --fresh --revision "$rev2" --show-info \
		--sp "$sp2" --cntlr "$cntlr" --expect-code "$wcode")
	assert_eq "$(jq_of "$k" '.revision // "0"')" "$rev2" \
		"clone_xfer srcgone check-cntlr revision"
	if [ "$wcode" = 4 ]; then
		case "$(jq_of "$k" '.agent_reply.details // ""')" in
		*"$xnqn at ${IP[1]}:$TR_SVC_ID: no controller"*) ;;
		*) die "clone_xfer: with no source controller the fresh round" \
			"reads '$(jq_of "$k" '.agent_reply.details // ""')', want" \
			"the source's endpoint named with no controller" ;;
		esac
	fi
	g=$(cnctl 2 get-cntlr-info --sp "$sp2" --cntlr "$cntlr" \
		--expect-code "$wcode")
	sleep 1.1
	c2=$(cn_syncup_cntlr 2 "$req2")
	# The reading compared held through all four replies.
	now=$(helper 2 "subsys_shape '$xnqn'")
	if [ "$shape" = "1 1 0" ]; then
		assert_eq "$now" "1 1 0" \
			"clone_xfer: the source subsystem on cn2 after the comparison"
	else
		no_ctrl_shape "$now" ||
			die "clone_xfer: cn2 reads the source subsystem as '$now' after" \
				"the comparison, want no controller"
	fi
	# The converge's statuses (cnagent.md CN18, CN28). The source's row
	# follows what the walk read, the same thing subsys_shape read, and reads
	# MISSING for each reading here: naming the missing namespace, for a
	# subsystem entry the kernel keeps with no controller, and for no entry
	# at all. The dm-clone's, its group's and the namespace's rows read OK.
	case "$shape" in
	"1 1 0")
		assert_map_status "$c1" clone_id_to_target "$C_CLONE" \
			RES_STATUS_MISSING "no namespace" "clone_xfer with no source namespace"
		;;
	absent)
		assert_map_status "$c1" clone_id_to_target "$C_CLONE" \
			RES_STATUS_MISSING "" "clone_xfer with no source subsystem"
		;;
	*)
		tgt=$(jq_of "$c1" \
			".cntlr_info.clone_id_to_target[\"$(d16 "$C_CLONE")\"].status // \"ABSENT\"")
		assert_eq "$tgt" RES_STATUS_MISSING \
			"clone_xfer with no source controller clone_id_to_target[$C_CLONE]"
		;;
	esac
	assert_map_ok "$c1" clone_id_to_dm_clone "$C_CLONE" \
		"clone_xfer with no source namespace"
	assert_map_ok "$c1" grp_id_to_md_raid "$C_MGRP" \
		"clone_xfer with no source namespace"
	assert_map_ok "$c1" ns_id_to_dm_linear "$S_NS" \
		"clone_xfer with no source namespace"
	assert_map_ok "$c1" ns_id_to_namespace "$S_NS" \
		"clone_xfer with no source namespace"
	rows=$(printf '%s\n' \
		".cntlr_info.clone_id_to_target[\"$(d16 "$C_CLONE")\"]" \
		".cntlr_info.clone_id_to_dm_clone[\"$(d16 "$C_CLONE")\"]" \
		".cntlr_info.grp_id_to_md_raid[\"$(d16 "$C_MGRP")\"]" \
		".cntlr_info.ns_id_to_dm_linear[\"$(d16 "$S_NS")\"]" \
		".cntlr_info.ns_id_to_namespace[\"$(d16 "$S_NS")\"]")
	assert_rows_agree "clone_xfer with no source namespace" "$rows" \
		"$c1" "$k" "$g" "$c2"
	# And one reason: the source's on the target row in each of the four, and
	# none on the dm-clone's row, which serves (cnagent.md CN18, CN29).
	i=0
	for json in "$c1" "$k" "$g" "$c2"; do
		i=$((i + 1))
		assert_source_fault "$json" "$C_CLONE" "$C_MGRP" \
			"clone_xfer with no source namespace, reply $i"
	done
	# The dm-clone's row carries its status line whenever the device is
	# there, so the agent's read still proves the hydration checkCloneHydrated
	# (gateway/clone.go) reads; the sample is a fresh round's. The driver
	# samples only a round that answers code zero, so the source with no
	# controller, whose endpoint a read names, is not sampled.
	if [ "$wcode" = 0 ]; then
		sample=$(cnctl 2 wait-hydrated --sp "$sp2" --cntlr "$cntlr" \
			--clone "$C_CLONE" --sample-only)
		case "$sample" in
		[0-9]*/[1-9]*) ;;
		*) die "clone_xfer: no hydration sample with no source namespace: '$sample'" ;;
		esac
		assert_eq "${sample%%/*}" "${sample##*/}" \
			"clone_xfer: hydrated regions with no source namespace"
	else
		log "clone_xfer: no hydration sample with no source controller: a" \
			"read names the source's endpoint"
	fi
	# Nothing of cn2 ran between the stage's calls: the six seconds with
	# no call of the stage's cover three of the worker's default intervals
	# (DefaultHealthCheckInterval), so a re-drive paced anywhere near the
	# worker's rounds would show.
	sleep 6
	cmds=$(helper 2 "cn_cmds_since $mark ''")
	cmds=$(printf '%s\n' "$cmds" | grep -v "^$TRACE " || true)
	[ -z "$cmds" ] ||
		die "clone_xfer srcgone: cn2 ran commands under trace ids of its" \
			"own: $cmds"

	stage finalize "stage 8: DeleteTransfer, then DeleteClone (CN18 order)"
	req_set "$req1" ".xfer_list = []
		| .nqn_to_subsystem[\"$nqn\"].ns_list[0].suspended = true"
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" ns_id_to_dm_linear "$S_NS" "clone_xfer source retired"
	# A retired source is a parked device, not a suspended one: the
	# transfer is gone and the stored `suspended` flag carries the state on
	# (architecture.md, Namespace suspend semantics).
	assert_parked 1 "$nsdev1" "$err1" "clone_xfer: the retired source"
	assert_opens_eio 1 "$nsdev1" "clone_xfer: the retired source"
	req_set "$req2" ".clone_list = []
		| .nqn_to_subsystem[\"$nqn\"].ns_list[0].suspended = false"
	bump_cn_rev 2
	rev2=${CNREV[2]}
	# The clone has left clone_list, so the sweep takes it down in layer
	# order (cnagent.md CN18, CN21): the dm-clone (L3), its source connection
	# (L5), then its clone meta group's device (L9) and its leg, whose
	# connection is disconnected and whose wrapper goes (L10). Disconnects run
	# off the sweep's locks (CN10), so a connection that still has a
	# controller is a leftover (code 4) of the pass that sets its disconnect
	# going, and the layers under L5 wait for a pass that finds the source's
	# connection gone; the worker's re-send of the same request is clean once
	# every disconnect has returned. The leg is connected, so the first pass
	# always leaves something behind. It may find no source connection:
	# CN1's pass above unlinked the :4: subsystem from a port that keeps
	# listening — it still carries sp1's subsystem — so cn2's controller lost
	# its connection there, and its first reconnect, after the kernel's
	# default 10 s reconnect delay, is refused with DNR and deletes the
	# controller (cnagent_integtest.md, Lab facts), about 11 s after that
	# unlink; and every pass after stage 7b dropped the whole export finds
	# none. That pass issues no disconnect of the source and goes on down to
	# the group and its leg. Both are CN21's, and the stage takes whichever
	# the timing gives it, telling them apart by whether the first reply names
	# the source's connection. The layers under L5 come down in the first
	# pass when the source's controller was already gone, and otherwise in
	# a pass of the stage's re-sends, and the disconnects run off the pass
	# under its trace id (CN10), so every command cn2 runs after a mark
	# taken here is under the stage's trace id: cn2 runs nothing by itself
	# (cnagent.md CN10, No converge in the background). The order is read
	# from every command after the mark.
	mark=$(helper 2 cn_log_lines)
	out=$(cn_syncup_cntlr 2 "$req2" --expect-code 4 || true)
	[ -n "$out" ] ||
		die "clone_xfer: the finalize printed no reply — the call never reached the agent"
	code=$(jq_of "$out" '.agent_reply.code // 0')
	details=$(jq_of "$out" '.agent_reply.details // ""')
	assert_map_ok "$out" td_id_to_raid0 "$S_TD" "clone_xfer finalized"
	assert_map_ok "$out" ns_id_to_dm_linear "$S_NS" "clone_xfer finalized"
	[ "$code" = 4 ] ||
		die "clone_xfer: the finalize's first pass replied code $code" \
			"($details), want 4: the clone meta group's leg was connected"
	case "$details" in
	*"$NQN_PREFIX:4:"*)
		srcpass=1
		log "clone_xfer: the finalize's first pass set the source's" \
			"disconnect going"
		# The layers under L5 wait for a pass that finds the source's
		# connection gone, and report what they hold (CN21's stop rule): the
		# first pass leaves the clone meta group's device in place.
		case "$details" in
		*"dm:$grpdm"*) ;;
		*) die "clone_xfer: the finalize's first pass set the source's" \
			"disconnect going and does not name the clone meta group's" \
			"device as left: $details" ;;
		esac
		;;
	*"$legnqn"* | *"$legdm"* | *"$grpdm"*)
		srcpass=0
		log "clone_xfer: cn2's :4: controller was already gone — the export" \
			"left CN1's port, by CN1's unlink or stage 7b's drop, and the" \
			"reconnect was refused with DNR — so the finalize had no" \
			"disconnect of the source to issue"
		;;
	*) die "clone_xfer: the finalize leftover is none of the clone's: $details" ;;
	esac
	# The worker's re-sends of that request until one answers 0: each may
	# answer the leftover code while a removal waits, and any other code, or
	# no reply, fails the stage.
	deadline=$((SECONDS + 60))
	while :; do
		out=$(cn_syncup_cntlr 2 "$req2" || true)
		[ -n "$out" ] ||
			die "clone_xfer: the finalize's re-send printed no reply"
		code=$(jq_of "$out" '.agent_reply.code // 0')
		log "clone_xfer: the finalize's re-send answers code $code"
		case "$code" in
		0) break ;;
		4) ;;
		*) die "clone_xfer: the finalize's re-send replied code $code" \
			"($(jq_of "$out" '.agent_reply.details // ""')), want 0 or 4" ;;
		esac
		[ "$SECONDS" -lt "$deadline" ] ||
			die "clone_xfer: the clone's connections outlived 60 s"
		sleep 2
	done
	assert_eq "$(helper 2 "ctrl_of '$xnqn' '${IP[1]}'")" none \
		"clone_xfer: cn2 holds no controller of the source connection"
	assert_eq "$(helper 2 "ctrl_of '$legnqn' '${IP[2]}'")" none \
		"clone_xfer: cn2 holds no controller of the clone meta group's leg"
	cmds=$(helper 2 "cn_cmds_since $mark ''")
	[ -z "$(printf '%s\n' "$cmds" | grep -v "^$TRACE " || true)" ] ||
		die "clone_xfer finalize: cn2 ran commands under trace ids of its" \
			"own: $cmds"
	seq=$(printf '%s\n' "$cmds" | cut -d' ' -f2-)
	assert_before "$seq" "^dmsetup reload $nsdev2 " "^dmsetup remove $clonedm\$" \
		"clone_xfer: the ns-dev leaves the clone before the clone goes"
	# The dm-clone goes before its clone meta group, which its removal writes
	# its last metadata to (L3 before L9), the group device before its leg
	# (L9 before L10), and the source connection, when one was left to
	# disconnect, after the dm-clone (L5). A disconnect's record is written
	# when the command returns, so the source's is not ordered against the
	# group's removal here: the first reply's details above are what show
	# the group waiting for it.
	assert_before "$seq" "^dmsetup remove $clonedm\$" \
		"^dmsetup remove $grpdm\$" \
		"clone_xfer: the clone meta group's device goes after the dm-clone"
	assert_before "$seq" "^dmsetup remove $grpdm\$" \
		"^nvme disconnect .*$legnqn" \
		"clone_xfer: the leg's connection goes after the group device"
	assert_before "$seq" "^dmsetup remove $grpdm\$" \
		"^dmsetup remove $legdm\$" \
		"clone_xfer: the leg's wrapper goes after the group device"
	if [ "$srcpass" = 1 ]; then
		assert_before "$seq" "^dmsetup remove $clonedm\$" \
			"^nvme disconnect .*$NQN_PREFIX:4:" \
			"clone_xfer: the source connection goes after the dm-clone"
	else
		assert_absent "$seq" "^nvme disconnect .*$NQN_PREFIX:4:" \
			"clone_xfer: no disconnect of a source connection that was already gone"
	fi
	# CN16 rule 6: with the clone gone the ns-dev sits on the raid0 again.
	assert_eq "$(helper 2 "dm_backing $nsdev2")" \
		"$(helper 2 "dm_devno $raid0dm")" \
		"clone_xfer: the ns-dev is back on the raid0"
	assert_eq "$(helper 2 "dm_state $clonedm")" missing "clone_xfer dm-clone gone"
	assert_eq "$(helper 2 "dm_state $grpdm")" missing \
		"clone_xfer: the clone meta group's device gone"
	assert_eq "$(helper 2 "dm_state $legdm")" missing \
		"clone_xfer: the clone meta group's leg wrapper gone"

	stage verify "stage 9: the moved volume, read through the sp2 path"
	drop_caches "$hv"
	want=$(sha_range "$hv" "$WORK/pattern-c.bin" 32)
	assert_eq "$(sha_range "$hv" "$dev" 32)" "$want" "clone_xfer first 32 MiB"
	assert_eq "$(helper "$hv" "zero_probe '$dev' 32 32")" zeros \
		"clone_xfer second 32 MiB"
	# The differential proof: dm-clone copies regions unconditionally, so only
	# the skip leaves the second half unmapped. The read needs the
	# namespace parked (cnagent.md CN26), which it is around the read.
	req_set "$req2" ".nqn_to_subsystem[\"$nqn\"].ns_list[0].suspended = true"
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_parked 2 "$nsdev2" "$err2" "clone_xfer: sp2 parked for the read"
	got=$(bitmap_hex 2 get-td-bm --sp "$sp2" --cntlr "$cntlr" --td "$S_TD" \
		--slice-idx 0 --start-block 0 --block-cnt 0)
	assert_eq "$got" 00000000ffffffff "clone_xfer: blocks 32..63 never copied"
	req_set "$req2" ".nqn_to_subsystem[\"$nqn\"].ns_list[0].suspended = false"
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "clone_xfer sp2 unpark"
	host_wait_ana "$hv" "$nqn" 2 optimized 20
	make_pattern "$hv" "$WORK/probe-c.bin" 1
	want=$(sha_range "$hv" "$WORK/probe-c.bin" 1)
	# The positive control of stage 7's bound: the probe's MiB, written
	# through the ns-dev that sits on the destination raid0 again, moves that
	# device's write count by at least as many sectors.
	w0=$(helper 2 "dm_wsect $raid0dm") ||
		die "clone_xfer: the destination raid0's write count could not be read"
	write_range "$hv" "$WORK/probe-c.bin" "$dev" 1 40
	w1=$(helper 2 "dm_wsect $raid0dm") ||
		die "clone_xfer: the destination raid0's write count could not be read"
	[ "$((w1 - w0))" -ge "$((1048576 / 512))" ] ||
		die "clone_xfer: a 1 MiB write moved the destination raid0's write" \
			"count by $((w1 - w0)) sectors, so stage 7's bound read a count" \
			"that does not count writes"
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 1 40)" "$want" "clone_xfer write probe"

	stage check "converge check rounds on both CNs"
	converge_check 1 "$sp1" "$cntlr" "$rev1"
	converge_check 2 "$sp2" "$cntlr" "$rev2"

	stage teardown "empty cntlr lists, then empty side lists"
	host_disconnect "$hv" "$nqn"
	host_disconnect 2 "$nqn"
	cn_drop 1
	cn_drop 2
	dn_drop 1
	dn_drop 2
	# The closing base-state probe (cnagent_integtest.md, Cases, clone_xfer),
	# case S's teardown probe run on both CNs: with its cntlr gone each CN
	# must hold no dm device and no host-facing subsystem of its own, and the
	# base state, the port (architecture.md, Controller node, common), must
	# still probe OK afterwards, because a teardown that took the port with
	# it would satisfy every residue check above and still leave the CN
	# unable to serve the next SP. dn_drop 2 took the
	# clone meta group's side with the pool's, and the residue checks cover
	# both.
	for idx in 1 2; do
		got=$(helper "$idx" "cn_residue $(hex16 "${CNID[$idx]}")")
		[ -z "$got" ] || die "clone_xfer: vm$idx still holds cn objects: $got"
		out=$(cnctl "$idx" check-cn --fresh --revision "${CNSYNC[$idx]}")
		assert_cn_info_ok "$out" "clone_xfer cn$idx base state after teardown"
	done
	assert_no_residue "$sp1"
	assert_no_residue "$sp2"
	sshv_ok "$hv" "rm -f $WORK/pattern-c.bin $WORK/probe-c.bin"
}

# ---------------------------------------------------------------------------
# Case D — restart (cnagent_integtest.md, Cases)
# ---------------------------------------------------------------------------

# snapshot_infos <dir> <pre|post> <sp> <cntlr1> <cntlr2> writes the restart
# case's four snapshots, each a fresh round with the info: cn1, cn2 and each
# CN's cntlr.
snapshot_infos() {
	local dir=$1 when=$2 sp=$3 idx c
	for idx in 1 2; do
		cnctl "$idx" check-cn --fresh --revision "${CNSYNC[$idx]}" \
			>"$dir/cn$idx.$when.raw"
	done
	for idx in 1 2; do
		c=$4
		[ "$idx" = 1 ] || c=$5
		cnctl "$idx" check-cntlr --fresh --sp "$sp" --cntlr "$c" \
			>"$dir/cntlr$idx.$when.raw"
	done
}

case_restart() {
	CASE=restart
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local sp=0x3e1 c1=0x1 c2=0x2 hv=2
	local nqn="$NQN_IT_PREFIX:d:vol1"
	local uuid=66666666-6666-4666-8666-666666666666
	local req1="$WORK/req-restart-cn1.json" req2="$WORK/req-restart-cn2.json"
	local out dev want got rev1 rev2 snap idx name when muts seq
	diag_cntlr 1 "$sp" "$c1"
	diag_cntlr 2 "$sp" "$c2"
	dev=$(host_dev "$uuid")
	snap=$(mktemp -d)

	stage build "the A-shaped SP with a primary on CN1 and a standby on CN2"
	dn_pointers 1 "$sp:${A_MLEG[1]}:${A_MSIDE[1]}" "$sp:${A_DLEG[1]}:${A_DSIDE[1]}"
	dn_pointers 2 "$sp:${A_MLEG[2]}:${A_MSIDE[2]}" "$sp:${A_DLEG[2]}:${A_DSIDE[2]}"
	dn_side 1 "$sp" "${A_MLEG[1]}" "${A_MSIDE[1]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 1 "$sp" "${A_DLEG[1]}" "${A_DSIDE[1]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 2 "$sp" "${A_MLEG[2]}" "${A_MSIDE[2]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	dn_side 2 "$sp" "${A_DLEG[2]}" "${A_DSIDE[2]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[1]}" "${CNID[2]}"
	bump_cn_sync 1
	out=$(cnctl 1 syncup-cn --revision "${CNREV[1]}" --cntlr "$sp:$c1")
	assert_cn_info_ok "$out" "restart syncup-cn 1"
	bump_cn_sync 2
	out=$(cnctl 2 syncup-cn --revision "${CNREV[2]}" --cntlr "$sp:$c2")
	assert_cn_info_ok "$out" "restart syncup-cn 2"
	req_raid1 "$req1" 1 "$sp" "$c1" 0 true "$nqn" "$uuid"
	req_raid1 "$req2" 2 "$sp" "$c2" 1 false "$nqn" "$uuid"
	bump_cn_rev 1
	rev1=${CNREV[1]}
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" td_id_to_raid0 "$A_TD" "restart primary"
	bump_cn_rev 2
	rev2=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" ns_id_to_dm_linear "$A_NS" "restart standby"

	stage data "the host connects both paths and writes its test data"
	host_connect "$hv" 1 "$nqn"
	host_connect "$hv" 2 "$nqn"
	helper "$hv" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" 1 optimized 20
	make_pattern "$hv" "$WORK/pattern-restart.bin" 4
	want=$(sha_range "$hv" "$WORK/pattern-restart.bin" 4)
	write_range "$hv" "$WORK/pattern-restart.bin" "$dev" 4
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 4)" "$want" "restart pre-restart readback"

	stage snapshot "record the pre-restart infos"
	# The post-restart snapshot is taken once cn1's legs have been probed
	# again, so this one must be too: a leg reads RES_STATUS_PENDING until
	# its prober's first round (CN11), and the build was seconds ago.
	# Every snapshot, on both sides of the restart, is a fresh round: it
	# compares the nodes as the agents read them.
	wait_legs_probed 1 "$sp" "$c1" 20 "restart pre-snapshot"
	snapshot_infos "$snap" pre "$sp" "$c1" "$c2"

	stage restart "kill both cn agents; the kernel-side state is untouched"
	for idx in 1 2; do
		assert_eq "$(helper "$idx" "kill_role cn")" stopped \
			"restart: cn$idx stopped"
	done
	# The data path does not depend on the agent process; the dn agents never
	# stop.
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 4)" "$want" \
		"restart readback while the cn agents are down"
	for idx in 1 2; do
		sshv "$idx" "mv $CN_LOG $WORK/cn-agent.pre-restart.log"
		start_cn_agent "$idx"
	done
	for idx in 1 2; do
		# --wait waits for the startup pass to end, not only for the gRPC
		# listener, which opens first (dnagent.md SH33).
		out=$(cnctl "$idx" get-cn-size --wait 60)
		assert_eq "$(jq_of "$out" .size)" "$CN_CAPACITY" "restart cn$idx size"
	done
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 4)" "$want" \
		"restart readback after the cn agents are back"

	stage reconcile "the reloaded state deep-equals the pre-restart snapshot"
	# ResInfo.epoch is the time of the last observed status change and the
	# trackers are in-memory, so it is the one field of the info left out;
	# the reply's stamp names an observation, its times and its trace id,
	# which differ by nature. The leg rows
	# are compared whole, status and details, which is the stage's point: the
	# restarted primary's probers start over and read RES_STATUS_PENDING
	# "health probe pending" until their first post-restart round, so the
	# snapshot waits that out first; after it a primary's OK row reads "" and
	# a standby's the sysfs transport report of kernel state the restart
	# leaves alone.
	wait_legs_probed 1 "$sp" "$c1" 20 "restart post-snapshot"
	local norm='del(.obs_stamp) | walk(if type == "object" and has("epoch") then del(.epoch) else . end)'
	snapshot_infos "$snap" post "$sp" "$c1" "$c2"
	for name in cn1 cn2 cntlr1 cntlr2; do
		for when in pre post; do
			"$JQ" "$norm" "$snap/$name.$when.raw" >"$snap/$name.$when.json"
		done
		diff -u "$snap/$name.pre.json" "$snap/$name.post.json" >&2 ||
			die "restart: $name differs across the restart"
	done
	# An active array is recognized, not re-assembled. It is read from
	# /sys/block (CN12), so a `--detail` here is as wrong as a
	# mutation and is not excluded. The start record's `mdadm --version`
	# (log.md, Agent start) reads no member and changes nothing, so it is
	# left out with the examines.
	for idx in 1 2; do
		seq=$(helper "$idx" cn_events)
		got=$(printf '%s\n' "$seq" | grep -E '^mdadm ' |
			grep -Ev -e '--examine' -e '^mdadm --version$' || true)
		[ -z "$got" ] ||
			die "restart: cn$idx ran an mdadm other than --examine:"$'\n'"$got"
	done

	stage idempotent "same-revision re-applies must mutate nothing"
	# SyncupCn and SyncupCntlr share one counter but store their revisions
	# separately (cnagent_integtest.md, Conventions, Revisions), so the
	# equal-revision re-send of each is the revision
	# that call stored: CNSYNC for the node, the case's own rev for the cntlr.
	out=$(cnctl 1 syncup-cn --revision "${CNSYNC[1]}" --cntlr "$sp:$c1")
	assert_cn_info_ok "$out" "restart re-apply cn1"
	out=$(cnctl 2 syncup-cn --revision "${CNSYNC[2]}" --cntlr "$sp:$c2")
	assert_cn_info_ok "$out" "restart re-apply cn2"
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" td_id_to_raid0 "$A_TD" "restart re-apply cntlr1"
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" ns_id_to_dm_linear "$A_NS" "restart re-apply cntlr2"
	# The post-restart log covers the startup reconcile and these re-applies.
	for idx in 1 2; do
		muts=$(helper "$idx" mutations)
		[ -z "$muts" ] ||
			die "restart: cn$idx mutated after the restart:"$'\n'"$muts"
	done

	stage stale "a stale SyncupCn is refused after the restart"
	cnctl 1 syncup-cn --revision "$((CNSYNC[1] - 1))" --cntlr "$sp:$c1" \
		--expect-code 1 >/dev/null

	stage check "converge check rounds on both CNs"
	converge_check 1 "$sp" "$c1" "$rev1"
	converge_check 2 "$sp" "$c2" "$rev2"

	stage teardown "empty cntlr lists, then empty side lists"
	host_disconnect "$hv" "$nqn"
	cn_drop 1
	cn_drop 2
	dn_drop 1
	dn_drop 2
	assert_no_residue "$sp"
	sshv_ok "$hv" "rm -f $WORK/pattern-restart.bin"
	rm -rf "$snap"
}

# ---------------------------------------------------------------------------
# Case P — pause (cnagent_integtest.md, Cases)
# ---------------------------------------------------------------------------

# PAUSE_MODE picks what the pause case runs (cnagent_integtest.md, Cases,
# pause): "gate", the default, one cut of a RAID1 pool whose request sets
# the legs' fast IO fail timeout to P_GATE_TMO; "measure", the measurement of
# the write pause a dead disk node brings, whose numbers the docs carry.
# PAUSE_OUT is where each cut keeps its raw files on the driver.
PAUSE_MODE=${PAUSE_MODE:-gate}
PAUSE_OUT=${PAUSE_OUT:-$WORK/pause}
P_GATE_TMO=3

# The A-shaped pool, its primary on CN2, and one S-shaped RedundNone pool on
# DN1 per no-RAID run, each torn down before the next is built.
P_SP=0x411
P_NONE_SP=("" 0x412 0x413)
P_UUID=44444444-4444-4444-8444-444444444441
P_NONE_UUID=(""
	44444444-4444-4444-8444-444444444442
	44444444-4444-4444-8444-444444444443)

# How long after DN1 dies CN2 may take to tear its leg connections into it
# down, in whole seconds: the keep-alive timeout every controller keeps (the
# kernel's default, 5 s, as no connect passes one), half of it again for the
# keep-alive the host sends only when no completion came in a quarter of it,
# 1 s of timer rounding, the quarter the lab's kernel waits before the
# teardown, and 1 s of margin; the measurement saw 6.4 to 10.2 s. A cut is
# held this long, plus the leg connections' fast IO fail timeout, plus 5 s,
# and the gate holds the longest write under it plus the timeout plus 3 s.
P_TEARDOWN=11
# The interval at which the worker sends a cntlr's rounds by default
# (common.DefaultHealthCheckInterval), at which pause_rounds sends them.
P_INTERVAL=2

# The jq of one reply of a round or a syncup: the code, then the stamp's
# observation, answer and converge-start times as seconds ("-" for unset),
# then the leg rows that do not read OK, "<leg id>=<status>" joined by ",".
P_STAMP_JQ='def ts: if . == null then "-" else
	(capture("^(?<s>[0-9T:-]+)(?<f>\\.[0-9]+)?Z$") as $c
	 | (($c.s + "Z") | fromdateiso8601) + (($c.f // ".0") | ("0" + .) | tonumber)
	 | tostring) end;
	[(.agent_reply.code // 0 | tostring), (.obs_stamp.obs_time | ts),
	 (.obs_stamp.answer_time | ts), (.obs_stamp.converge_start | ts),
	 ([(.cntlr_info.leg_id_to_leg // {}) | to_entries[]
	   | select(.value.status != "RES_STATUS_OK")
	   | "\(.key)=\(.value.status | sub("RES_STATUS_"; ""))"] | join(",")
	  | if . == "" then "-" else . end)] | join(" ")'

# pause_rounds <sp> <cntlr> <rev> <req> <file> <go> <stop> — the worker's
# loop on CN2's cntlr through a cut (dnv-worker.md RW4): a CheckCntlr round,
# the next an interval from its reply; once the file <go> stands, the
# SyncupCntlr re-sent at once at the stored revision, as after a round whose
# leg row reads error, and the next round an interval from its reply. One
# line a call into <file>: R (a round) or S (the syncup), the driver's send
# and reply times, then P_STAMP_JQ's fields. It runs in the background until
# <stop> is gone, for 600 rounds at most, and fails on nothing: a call that
# did not answer is a line with code -1.
pause_rounds() {
	local sp=$1 c=$2 rev=$3 req=$4 file=$5 go=$6 stop=$7
	local t0 t1 out sent=0 i n=0
	while [ -e "$stop" ] && [ "$n" -lt 600 ]; do
		n=$((n + 1))
		t0=$(date +%s.%N)
		out=$(cnctl 2 check-cntlr --revision "$rev" --show-info --sp "$sp" \
			--cntlr "$c" --expect-code 4 2>/dev/null) || true
		t1=$(date +%s.%N)
		[ -n "$out" ] || out='{"agent_reply":{"code":-1}}'
		echo "R $t0 $t1 $(jq_of "$out" "$P_STAMP_JQ" 2>/dev/null || echo bad)" \
			>>"$file"
		for ((i = 0; i < P_INTERVAL * 20; i++)); do
			[ -e "$stop" ] || break
			if [ "$sent" -eq 0 ] && [ -e "$go" ]; then
				sent=1
				t0=$(date +%s.%N)
				out=$(cn_syncup_cntlr 2 "$req" --expect-code 4 2>/dev/null) ||
					true
				t1=$(date +%s.%N)
				[ -n "$out" ] || out='{"agent_reply":{"code":-1}}'
				echo "S $t0 $t1 $(jq_of "$out" "$P_STAMP_JQ" 2>/dev/null ||
					echo bad)" >>"$file"
				i=-1
				continue
			fi
			sleep 0.05
		done
	done
}

# pause_report <out> <kind> <tmo> — one run's numbers from its raw files:
# the writes, the samples and both kernel logs, by vm2's clock from the
# start of the first write that lasted over half a second, the run's zero,
# with vm1's kernel log by vm1's clock from the cut; the rounds by the
# driver's clock from the cut, their observations' ages by the agent's. The
# last line is the summary, "PAUSE …".
pause_report() {
	local out=$1 kind=$2 tmo=$3 z
	z=$(awk '$2 - $1 > 0.5 { print $1; exit }' "$out.writes")
	if [ -z "$z" ]; then
		log "  no write lasted over 0.5 s; the zero is the not-live time"
		z=$(awk '{ print $1; exit }' "$out.notlive")
	fi
	log "  writes (by vm2's clock, from the first long write's start):"
	awk -v z="$z" '
	    { d = $2 - $1; n++ }
	    d > 0.2 { printf "    write +%.3f s took %.3f s, status %s\n", $1 - z, d, $3 }
	    $3 != 0 { nf++; if (!ff) ff = sprintf("+%.3f s after %.3f s", $1 - z, d) }
	    d > max { max = d; at = $1 - z }
	    END { printf "    %d writes, longest %.3f s at +%.3f s, %d failed%s\n",
	          n, max, at, nf, ff ? ", the first " ff : "" }' "$out.writes" >&2
	log "  samples (state changes, from the zero):"
	awk -v z="$z" '/^#/ { print "    " $0; next }
	    $1 > z - 1 { $1 = sprintf("+%.3f", $1 - z); print "    " $0 }' \
		"$out.samples" | head -n 60 >&2
	log "  vm2 kernel log (from the zero):"
	awk -v z="$z" -v m="$(cat "$out.mark2")" '
	    /nvme|md|raid1|dnv-cn-it/ { t = $1; $1 = ""
	        printf "    %+.3f%s\n", m + t - z, $0 }' "$out.kmsg2" |
		head -n 80 >&2
	log "  vm1 kernel log (by vm1's clock, from the cut):"
	awk -v c="$(cat "$out.cut1")" -v m="$(cat "$out.mark1")" '
	    /nvme|dnv-cn-it/ { t = $1; $1 = ""
	        printf "    %+.3f%s\n", m + t - c, $0 }' "$out.kmsg1" |
		head -n 40 >&2
	if [ -s "$out.rounds" ]; then
		log "  rounds and the syncup (sent, from the cut by the driver's clock):"
		awk -v c="$(cat "$out.cutd")" '
		    { age = ($5 == "-" || $6 == "-") ? "-" : sprintf("%.3f", $6 - $5)
		      conv = ($7 == "-") ? "" : sprintf(" converging for %.3f s", $6 - $7)
		      printf "    %s %+.3f s took %.3f s: code %s age %s%s legs %s\n",
		          $1, $2 - c, $3 - $2, $4, age, conv, $8 }' "$out.rounds" >&2
	fi
	# The summary: per leg path into DN1 (the sampler's nvmeN names), its
	# keep-alive timeout, the teardown that ends the keep-alive with an
	# error, its first state that is not live and its failfast expiry; per
	# md member that turned faulty, when, and the leg its dm device wraps;
	# the oldest observation a round after the cut answered from, and how
	# many were older than ObsMaxAgeIntervals of the interval.
	awk -v z="$z" -v kind="$kind" -v tmo="$tmo" \
		-v m2="$(cat "$out.mark2")" -v c1="$(cat "$out.cut1")" \
		-v cd="$(cat "$out.cutd")" -v old=$((3 * P_INTERVAL)) '
	    function ev(c, k, t) { if (!((c, k) in e)) e[c, k] = sprintf("%.3f", t) }
	    FILENAME ~ /writes$/ { d = $2 - $1
	        if (d > max) { max = d; at = $1 - z }
	        if ($3 != 0) { nf++; if (fe == "") fe = sprintf("+%.3f", $2 - z) } }
	    FILENAME ~ /samples$/ && /^#/ { n = split($3, p, "-")
	        leg[$2] = p[n]; sub(/^0+/, "", leg[$2]); next }
	    FILENAME ~ /samples$/ && $1 > z - 1 {
	        for (i = 2; i <= NF; i++) { split($i, kv, "=")
	            if (kv[1] ~ /^nvme/) { legc[kv[1]] = 1
	                if (kv[2] != "live") ev(kv[1], "notlive", $1 - z) }
	            else if (kv[2] ~ /faulty/ && !(kv[1] in mdf)) {
	                mdf[kv[1]] = sprintf("%.3f", $1 - z); mdo[++nm] = kv[1] } } }
	    FILENAME ~ /kmsg2$/ && $2 == "nvme" { c = $3; sub(/:$/, "", c)
	        t = m2 + $1 - z
	        if (/opcode 0x18 / && /QID 0 timeout/) ev(c, "ka", t)
	        if (/failed nvme_keep_alive_end_io/) ev(c, "down", t)
	        if (/failfast expired/) ev(c, "ff", t) }
	    FILENAME ~ /rounds$/ && $1 == "R" && $5 != "-" && $6 != "-" &&
	        $2 >= cd { a = $6 - $5; nr++; if (a > amax) amax = a
	        if (a > old) nold++ }
	    FILENAME ~ /rounds$/ && $1 == "S" {
	        ss = sprintf("+%.3f/%.3fs/code%s", $2 - cd, $3 - $2, $4) }
	    END {
	        for (c in legc) { l = l sep c ":"; sep = ";"; s2 = ""
	            split("ka down notlive ff", ks, " ")
	            for (k = 1; k <= 4; k++) { l = l s2 ks[k] "+" \
	                (((c, ks[k]) in e) ? e[c, ks[k]] : "-"); s2 = "," } }
	        for (i = 1; i <= nm; i++) {
	            m = m (i > 1 ? ";" : "") mdo[i] "/leg" leg[mdo[i]] ":+" mdf[mdo[i]] }
	        printf "PAUSE kind=%s tmo=%s longest=%.3f at=+%.3f failed=%d " \
	            "first_error_end=%s legs=%s md_faulty=%s rounds=%d " \
	            "age_max=%s over_%ds=%d syncup=%s clock_vm1_minus_vm2=%.3f\n",
	            kind, tmo, max, at, nf, fe == "" ? "-" : fe, l,
	            m == "" ? "-" : m, nr, amax == "" ? "-" : sprintf("%.3f", amax),
	            old, nold, ss == "" ? "-" : ss, c1 - z }' \
		"$out.writes" "$out.samples" "$out.kmsg2" \
		$([ -s "$out.rounds" ] && echo "$out.rounds") >&2
}

# pause_cut <n> <kind> <tmo> <set> <sp> <cntlr> <rev> <req> <dev> — one run
# of the measurement, cntlr <cntlr> of pool <sp> being CN2's primary at
# <rev> over request <req>, <dev> the host's node of its namespace. <tmo> is
# the leg connections' fast IO fail timeout the run expects; with <set> 1
# the run first writes it into each of CN2's leg controllers, with 0 it
# reads the agent's own. Kind raid1 plays the worker's rounds and its
# re-send through the cut, and after it puts the failed members back; kind
# none waits for the write that fails. The writer, the sampler and the
# kernel-log marks run from before the cut until after it is lifted.
pause_cut() {
	local n=$1 kind=$2 tmo=$3 set=$4 sp=$5 c=$6 rev=$7 req=$8 dev=$9
	local out="$PAUSE_OUT/run$n" mark got hold cut0 rpid st rules
	local go="$PAUSE_OUT/run$n.go" stop="$PAUSE_OUT/run$n.stop"
	hold=$((P_TEARDOWN + tmo + 5))
	stage "run$n" "run $n, $kind: DN1 cut two ways for ${hold} s, legs at $tmo s"
	if [ "$set" -eq 1 ]; then
		got=$(helper 2 "leg_fast_io_fail $tmo") ||
			die "pause: the kernel refused fast_io_fail_tmo $tmo"
	else
		got=$(helper 2 leg_fast_io_fail)
	fi
	log "  leg controllers' fast_io_fail_tmo: $got"
	case " $got " in
	*"=$tmo "*) ;;
	*) die "pause: no leg controller reads fast_io_fail_tmo $tmo: $got" ;;
	esac
	[ -z "$(printf '%s\n' "$got" | tr ' ' '\n' | grep -v "=$tmo\$")" ] ||
		die "pause: a leg controller reads another fast_io_fail_tmo: $got"
	rm -f "$out".* "$go"
	mark="dnv-cn-it pause $TRACE start"
	helper 2 "pause_mark '$mark'" >"$out.mark2"
	helper 1 "pause_mark '$mark'" >"$out.mark1"
	PAUSE_VM=2
	assert_eq "$(helper 2 "pause_start '$dev' '${IP[1]}'")" started \
		"pause: the writer and the sampler"
	helper 2 "pause_wait_writes 50 30" >/dev/null ||
		die "pause: the timed writer does not write"
	: >"$out.rounds"
	if [ "$kind" = raid1 ]; then
		: >"$stop"
		PAUSE_STOP=$stop
		pause_rounds "$sp" "$c" "$rev" "$req" "$out.rounds" "$go" "$stop" \
			2>/dev/null &
		rpid=$!
		sleep $((2 * P_INTERVAL))
	fi
	# Set before the rule goes in, so that a failing run's exit lifts a cut
	# even one whose install did not answer.
	BLACKHOLED=1
	got=$(helper 1 "blackhole_from ${IP[2]}")
	date +%s.%N >"$out.cutd"
	cut0=$SECONDS
	case "$got" in
	"cut "*) ;;
	*) die "pause: the two-way cut was not installed on vm1: $got" ;;
	esac
	printf '%s\n' "${got#cut }" >"$out.cut1"
	helper 2 "pause_wait_not_live '${IP[1]}' $((P_TEARDOWN + 10))" \
		>"$out.notlive" ||
		die "pause: CN2's leg paths into DN1 never left live"
	: >"$go"
	if [ "$kind" = none ]; then
		helper 2 "pause_wait_failed $hold" >/dev/null ||
			die "pause: no write failed on the RedundNone pool"
	fi
	while [ $((SECONDS - cut0)) -lt "$hold" ]; do sleep 0.2; done
	got=$(helper 1 "unblackhole_from ${IP[2]}")
	rules=$(helper 1 "blackhole_rules ${IP[2]}")
	[ -z "$rules" ] || die "pause: vm1 still holds cut rules: $rules"
	BLACKHOLED=0
	if [ "$kind" = raid1 ]; then
		rm -f "$stop"
		PAUSE_STOP=""
		wait "$rpid" || true
	fi
	st=$(helper 2 "pause_stop 30")
	PAUSE_VM=0
	# A write still in flight 30 s past the hold was never logged, so the
	# longest write the gate reads would leave it out: the worst case the
	# gate exists for fails the case instead.
	if [ "$st" != stopped ]; then
		[ "$PAUSE_MODE" != gate ] ||
			die "pause: a write was still in flight $((hold + 30)) s after" \
				"the cut: $st"
		log "  WARNING the writer or sampler had to be killed: $st"
	fi
	helper 2 "cat /var/tmp/dnv-it-pause.writes" >"$out.writes"
	helper 2 "cat /var/tmp/dnv-it-pause.samples" >"$out.samples"
	helper 2 "kmsg_since '$mark'" >"$out.kmsg2"
	helper 1 "kmsg_since '$mark'" >"$out.kmsg1"
	PAUSE_REPORTS+=("$out.report")
	pause_report "$out" "$kind" "$tmo" 2>&1 | tee "$out.report" >&2 ||
		log "  WARNING the report of run $n failed"
}

# pause_raid1_build <req1> <req2> <nqn> <dev> <tmo> — the A-shaped pool
# with its primary on CN2 and its standby on CN1, both requests carrying
# leg_fast_io_fail_tmo <tmo> when it is not 0, and the host on vm2
# connected to both. In measurement mode it first asks whether nvme-cli
# passes a fast IO fail timeout of 0 to the kernel.
pause_raid1_build() {
	local req1=$1 req2=$2 nqn=$3 dev=$4 tmo=$5 sp=$P_SP c1=0x1 c2=0x2 out
	stage dn "4 sides, one per leg, primary CN2 with CN1 as the standby"
	dn_pointers 1 "$sp:${A_MLEG[1]}:${A_MSIDE[1]}" "$sp:${A_DLEG[1]}:${A_DSIDE[1]}"
	dn_pointers 2 "$sp:${A_MLEG[2]}:${A_MSIDE[2]}" "$sp:${A_DLEG[2]}:${A_DSIDE[2]}"
	dn_side 1 "$sp" "${A_MLEG[1]}" "${A_MSIDE[1]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	dn_side 1 "$sp" "${A_DLEG[1]}" "${A_DSIDE[1]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	dn_side 2 "$sp" "${A_MLEG[2]}" "${A_MSIDE[2]}" 1 "$RAID1_MGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"
	dn_side 2 "$sp" "${A_DLEG[2]}" "${A_DSIDE[2]}" 2 "$RAID1_DGRP_ZERO_BYTES" \
		"${CNID[2]}" "${CNID[1]}"

	stage cn "the primary on CN2, the standby on CN1"
	bump_cn_sync 2
	out=$(cnctl 2 syncup-cn --revision "${CNREV[2]}" --cntlr "$sp:$c2")
	assert_cn_info_ok "$out" "pause syncup-cn 2"
	bump_cn_sync 1
	out=$(cnctl 1 syncup-cn --revision "${CNREV[1]}" --cntlr "$sp:$c1")
	assert_cn_info_ok "$out" "pause syncup-cn 1"
	req_raid1 "$req2" 2 "$sp" "$c2" 0 true "$nqn" "$P_UUID"
	req_raid1 "$req1" 1 "$sp" "$c1" 1 false "$nqn" "$P_UUID"
	if [ "$tmo" -ne 0 ]; then
		req_set "$req2" ".leg_fast_io_fail_tmo = $tmo"
		req_set "$req1" ".leg_fast_io_fail_tmo = $tmo"
	fi
	bump_cn_rev 2
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_MGRP" "pause primary"
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "pause primary"
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "pause primary"
	bump_cn_rev 1
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "pause standby"
	wait_legs_probed 2 "$sp" "$c2" 20 "pause primary legs"

	if [ "$PAUSE_MODE" = measure ]; then
		stage zero "does nvme-cli pass --fast_io_fail_tmo 0 to the kernel?"
		pause_zero_probe "$nqn"
	fi

	stage host "one namespace, two paths: CN2 optimized, CN1 inaccessible"
	host_connect 2 2 "$nqn"
	host_connect 2 1 "$nqn"
	helper 2 "wait_dev '$dev' 20" >/dev/null || die "no device node $dev on vm2"
	host_wait_ana 2 "$nqn" 2 optimized 20
	# The timed writer's window, written first: its writes then map no new
	# thin block.
	sshv 2 "dd if=/dev/urandom of=$dev bs=1M count=8 conv=fsync status=none && sync"
}

# pause_zero_probe <nqn> — connects the host to CN1's subsystem with
# --fast_io_fail_tmo 0, logs what the controller's attribute reads, and
# disconnects it by its device.
pause_zero_probe() {
	local nqn=$1 hid got ctrl i
	hid=$(host_id "$HOST_NQN")
	got=$(sshv 2 "nvme connect -t tcp -a ${IP[1]} -s $TR_SVC_ID -n '$nqn' --hostnqn '$HOST_NQN' --hostid '$hid' --fast_io_fail_tmo 0 2>&1; echo rc=\$?")
	log "  nvme connect --fast_io_fail_tmo 0: $(printf '%s' "$got" | tr '\n' ' ')"
	ctrl=$(helper 2 "path_field '$nqn' '${IP[1]}' Name")
	if [ "$ctrl" = none ]; then
		log "  FACT the connect with --fast_io_fail_tmo 0 made no controller"
	else
		got=$(sshv 2 "cat /sys/class/nvme/$ctrl/fast_io_fail_tmo")
		log "  FACT the controller connected with --fast_io_fail_tmo 0 reads" \
			"fast_io_fail_tmo '$got'"
		sshv 2 "nvme disconnect -d $ctrl" >/dev/null
	fi
	for ((i = 0; i < 20; i++)); do
		[ "$(helper 2 "path_field '$nqn' '${IP[1]}' Name")" = none ] && break
		sleep 0.5
	done
}

# pause_none_run <i> <tmo> — one no-RAID run: an S-shaped RedundNone pool
# on DN1, primary on CN2, the host on vm2, cut with the leg connections at
# <tmo>, then torn down.
pause_none_run() {
	local i=$1 tmo=$2 sp=${P_NONE_SP[$1]} uuid=${P_NONE_UUID[$1]} c=0x1
	local nqn="$NQN_IT_PREFIX:p:none$1" req="$WORK/req-pause-none$1.json"
	local out dev rev
	dev=$(host_dev "$uuid")
	SIDE_PROVISIONED=()
	DIAG_CNTLRS=()
	diag_cntlr 2 "$sp" "$c"
	stage "none$i" "no-RAID pool $i on DN1, primary CN2"
	dn_pointers 1 "$sp:$S_MLEG:$S_MSIDE" "$sp:$S_DLEG:$S_DSIDE"
	dn_side 1 "$sp" "$S_MLEG" "$S_MSIDE" 1 "$NONE_MGRP_ZERO_BYTES" "${CNID[2]}"
	dn_side 1 "$sp" "$S_DLEG" "$S_DSIDE" 2 "$NONE_DGRP_ZERO_BYTES" "${CNID[2]}"
	bump_cn_sync 2
	out=$(cnctl 2 syncup-cn --revision "${CNREV[2]}" --cntlr "$sp:$c")
	assert_cn_info_ok "$out" "pause none syncup-cn"
	req_none "$req" 2 1 "$sp" "$c" 0 "$nqn" "$uuid" false
	bump_cn_rev 2
	rev=${CNREV[2]}
	out=$(cn_syncup_cntlr 2 "$req")
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "pause none"
	host_connect 2 2 "$nqn"
	helper 2 "wait_dev '$dev' 20" >/dev/null || die "no device node $dev on vm2"
	host_wait_ana 2 "$nqn" 2 optimized 20
	sshv 2 "dd if=/dev/urandom of=$dev bs=1M count=8 conv=fsync status=none && sync"
	pause_cut "none$i" none "$tmo" 1 "$sp" "$c" "$rev" "$req" "$dev"
	leg_wait_live 2 "$sp" "$S_MLEG" "${CNID[2]}" 1 60
	leg_wait_live 2 "$sp" "$S_DLEG" "${CNID[2]}" 1 60

	stage "none${i}down" "the no-RAID pool torn down"
	host_disconnect 2 "$nqn"
	cn_drop 2
	dn_drop 1
	assert_no_residue "$sp"
}

# pause_gate_check <n> <tmo> — the gate's verdict on cut <n>: no write
# failed, and the longest write is under the teardown's bound plus the
# timeout plus 3 s.
pause_gate_check() {
	local out="$PAUSE_OUT/run$1" tmo=$2 got bound
	bound=$((P_TEARDOWN + tmo + 3))
	got=$(awk '{ d = $2 - $1; if (d > max) max = d; if ($3 != 0) nf++ }
	    END { printf "%.3f %d %d\n", max, nf, NR }' "$out.writes")
	set -- $got
	log "  gate: $3 writes, the longest $1 s, $2 failed"
	[ "$3" -gt 0 ] || die "pause: the writer logged no write"
	[ "$2" = 0 ] || die "pause: $2 writes failed on a RAID1 pool with a" \
		"live leg"
	awk -v d="$1" -v b="$bound" 'BEGIN { exit !(d < b) }' ||
		die "pause: the longest write took $1 s, not under $bound s"
}

case_pause() {
	CASE=pause
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local sp=$P_SP c1=0x1 c2=0x2 nqn="$NQN_IT_PREFIX:p:vol1"
	local req1="$WORK/req-pause-cn1.json" req2="$WORK/req-pause-cn2.json"
	local dev rev2 n tmo
	dev=$(host_dev "$P_UUID")
	diag_cntlr 2 "$sp" "$c2"
	diag_cntlr 1 "$sp" "$c1"
	PAUSE_REPORTS=()
	mkdir -p "$PAUSE_OUT"
	case "$PAUSE_MODE" in
	gate | measure) ;;
	*) die "pause: PAUSE_MODE is '$PAUSE_MODE', want gate or measure" ;;
	esac
	assert_eq "$(helper 1 have_iptables)" yes \
		"pause: vm1 needs iptables to cut the nvme-tcp port"
	# Every time of a cut is vm2's but the cut's (clock_offset says why the
	# clock must not be off), and vm1's is printed beside it.
	for n in 1 2; do
		tmo=$(helper "$n" clock_offset)
		log "  vm$n's clock is $tmo s from NTP time"
		case "$tmo" in
		unknown) ;;
		*) awk -v o="$tmo" 'BEGIN { exit !(o < 0.05 && o > -0.05) }' ||
			die "pause: vm$n's clock is $tmo s off and chrony slews it;" \
				"run 'sudo chronyc makestep' there first" ;;
		esac
	done

	if [ "$PAUSE_MODE" = gate ]; then
		# The request's setting reaches every leg controller of CN2 (the
		# cut reads them), and a write in flight at the cut ends on DN2's
		# leg in time.
		pause_raid1_build "$req1" "$req2" "$nqn" "$dev" "$P_GATE_TMO"
		rev2=${CNREV[2]}
		pause_cut 1 raid1 "$P_GATE_TMO" 0 "$sp" "$c2" "$rev2" "$req2" "$dev"
		pause_gate_check 1 "$P_GATE_TMO"
		leg_wait_live 2 "$sp" "${A_MLEG[1]}" "${CNID[2]}" 1 60
		leg_wait_live 2 "$sp" "${A_DLEG[1]}" "${CNID[2]}" 1 60
		md_resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 180 \
			"pause put back" "$A_MGRP" "$A_DGRP"
	else
		pause_raid1_build "$req1" "$req2" "$nqn" "$dev" 0
		rev2=${CNREV[2]}
		n=0
		for tmo in 5 5 5 5 5 1 1 1 15 15 15; do
			n=$((n + 1))
			if [ "$tmo" = 5 ]; then
				pause_cut "$n" raid1 5 0 "$sp" "$c2" "$rev2" "$req2" "$dev"
			else
				pause_cut "$n" raid1 "$tmo" 1 "$sp" "$c2" "$rev2" "$req2" \
					"$dev"
			fi
			leg_wait_live 2 "$sp" "${A_MLEG[1]}" "${CNID[2]}" 1 60
			leg_wait_live 2 "$sp" "${A_DLEG[1]}" "${CNID[2]}" 1 60
			md_resync_until_clean 2 "$sp" "$c2" "$rev2" "$req2" 180 \
				"pause run $n" "$A_MGRP" "$A_DGRP"
		done
		helper 2 "leg_fast_io_fail 5" >/dev/null
	fi

	stage down "the RAID1 pool torn down"
	host_disconnect 2 "$nqn"
	cn_drop 2
	cn_drop 1
	dn_drop 1
	dn_drop 2
	assert_no_residue "$sp"

	if [ "$PAUSE_MODE" = measure ]; then
		pause_none_run 1 5
		pause_none_run 2 15
	fi

	log ""
	log "pause: the summaries"
	[ "${#PAUSE_REPORTS[@]}" -eq 0 ] ||
		cat "${PAUSE_REPORTS[@]}" 2>/dev/null | grep '^PAUSE' >&2 || true
}

# ---------------------------------------------------------------------------
# Case G — groupcut (cnagent_integtest.md, Cases)
# ---------------------------------------------------------------------------

# GCUT_MODE picks what the groupcut case runs (cnagent_integtest.md, Cases,
# groupcut): "gate", the default, one cut of GCUT_GATE_SECS and one of
# GCUT_CHECK_SECS, whose outcomes the case asserts; "measure", one cut of
# each length of GCUT_MEASURE_SECS,
# each over a fresh pool, whose numbers the docs carry. GCUT_OUT is where
# each cut keeps its raw files on the driver. GCUT_GATE_SECS and
# GCUT_BACK_SECS may be set, as the gate is shown failing with a cut that
# breaks md (its failed-write, write-back and pool checks) and with a wait
# for writes back too short (its write-back check).
GCUT_MODE=${GCUT_MODE:-gate}
GCUT_OUT=${GCUT_OUT:-$WORK/groupcut}
GCUT_GATE_SECS=${GCUT_GATE_SECS:-3}
# The second gate cut, long enough that the pool's commit fails over the
# broken data array and dm-thin sets its needs-check mark: the failover's
# new primary checks the metadata, clears the mark and loads the pool
# writable (cnagent.md CN13, The needs-check mark). GCUT_CHECK_WAIT bounds
# the wait for CN1's pool row to read OK after the promote.
GCUT_CHECK_SECS=${GCUT_CHECK_SECS:-8}
GCUT_CHECK_WAIT=120
# The details of a pool row while the primary checks the metadata
# (detailsThinCheck in agent/cnagent/thincheck.go).
GCUT_CHECK_DETAILS="checking the thin pool's metadata"
GCUT_MEASURE_SECS="3 8 20 60"
# One pool a cut, its thin device GCUT_BLOCKS of the pool's blocks long, the
# writer's whole range at a write every half second.
GCUT_SP=("" 0x441 0x442 0x443 0x444)
GCUT_UUID=55555555-5555-4555-8555-55555555555
GCUT_BLOCKS=120
# How long after the cut is lifted a write must succeed for the primary to
# count as back, and how long a read or a write the case makes itself may
# take.
GCUT_BACK_SECS=${GCUT_BACK_SECS:-30}
GCUT_IO_SECS=30

# gcut_build <i> <req1> <req2> <nqn> <dev> — pool <i>: the A-shaped pool
# with both legs of its meta group on DN2 and both legs of its data group on
# DN1, a shape the gateway never builds, so that one rule on vm1 cuts every
# leg of the data group from the primary on CN2 and none of the meta
# group's; the standby on CN1, whose paths into DN1 are local and stay up;
# the host on vm2 with both paths, the thin device GCUT_BLOCKS long.
gcut_build() {
	local i=$1 req1=$2 req2=$3 nqn=$4 dev=$5 sp=${GCUT_SP[$1]} c1=0x1 c2=0x2
	local out l f
	stage "cut${i}build" "pool $i: the meta group's legs on DN2, the data group's on DN1; primary CN2, standby CN1"
	SIDE_PROVISIONED=()
	dn_pointers 1 "$sp:${A_DLEG[1]}:${A_DSIDE[1]}" "$sp:${A_DLEG[2]}:${A_DSIDE[2]}"
	dn_pointers 2 "$sp:${A_MLEG[1]}:${A_MSIDE[1]}" "$sp:${A_MLEG[2]}:${A_MSIDE[2]}"
	for l in 1 2; do
		dn_side 2 "$sp" "${A_MLEG[$l]}" "${A_MSIDE[$l]}" 1 \
			"$RAID1_MGRP_ZERO_BYTES" "${CNID[2]}" "${CNID[1]}"
		dn_side 1 "$sp" "${A_DLEG[$l]}" "${A_DSIDE[$l]}" 2 \
			"$RAID1_DGRP_ZERO_BYTES" "${CNID[2]}" "${CNID[1]}"
	done
	bump_cn_sync 2
	out=$(cnctl 2 syncup-cn --revision "${CNREV[2]}" --cntlr "$sp:$c2")
	assert_cn_info_ok "$out" "groupcut $i syncup-cn 2"
	bump_cn_sync 1
	out=$(cnctl 1 syncup-cn --revision "${CNREV[1]}" --cntlr "$sp:$c1")
	assert_cn_info_ok "$out" "groupcut $i syncup-cn 1"
	req_raid1 "$req2" 2 "$sp" "$c2" 0 true "$nqn" "$GCUT_UUID$i"
	req_raid1 "$req1" 1 "$sp" "$c1" 1 false "$nqn" "$GCUT_UUID$i"
	for f in "$req1" "$req2"; do
		req_set "$f" "(.id_to_slice[].meta_grp_list[0].leg_list[0].side_list[0] =
			$(req_side "${A_MSIDE[1]}" 2))
			| (.id_to_slice[].data_grp_list[0].leg_list[1].side_list[0] =
			$(req_side "${A_DSIDE[2]}" 1))
			| .td_list[0].size = \"$((GCUT_BLOCKS * BLOCK_SIZE))\""
	done
	bump_cn_rev 2
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" grp_id_to_md_raid "$A_MGRP" "groupcut $i primary"
	assert_map_ok "$out" grp_id_to_md_raid "$A_DGRP" "groupcut $i primary"
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "groupcut $i primary"
	flip_created "$out" "$req2" "$req1"
	bump_cn_rev 1
	out=$(cn_syncup_cntlr 1 "$req1")
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "groupcut $i standby"
	wait_legs_probed 2 "$sp" "$c2" 20 "groupcut $i primary legs"
	host_connect 2 2 "$nqn"
	host_connect 2 1 "$nqn"
	helper 2 "wait_dev '$dev' 20" >/dev/null || die "no device node $dev on vm2"
	host_wait_ana 2 "$nqn" 2 optimized 20
}

# gcut_rows <cnidx> <sp> <cntlr> <rev> — a fresh round's md rows and pool
# row of a cntlr, "md_data=<status>[/<reason>][<details>] md_meta=… pool=…
# code=<code>", whatever the round's code.
gcut_rows() {
	local out
	out=$(cnctl "$1" check-cntlr --fresh --show-info --revision "$4" \
		--sp "$2" --cntlr "$3" --expect-code 4 2>/dev/null || true)
	if [ -z "$out" ]; then
		echo no-reply
		return 0
	fi
	printf '%s' "$out" | "$JQ" -r --arg d "$(d16 "$A_DGRP")" \
		--arg m "$(d16 "$A_MGRP")" --arg s "$(d16 "$A_SLICE")" '
	    def row: (. // {}) | ((.status // "ABSENT") | sub("RES_STATUS_"; "")) +
	        (if (.reason // "") == "" then ""
	         else "/" + (.reason | sub("RES_REASON_"; "")) end) +
	        "[" + (.details // "") + "]";
	    "md_data=" + (.cntlr_info.grp_id_to_md_raid[$d] | row) +
	    " md_meta=" + (.cntlr_info.grp_id_to_md_raid[$m] | row) +
	    " pool=" + (.cntlr_info.slice_id_to_dm_pool[$s] | row) +
	    " code=" + ((.agent_reply.code // 0) | tostring)'
}

# gcut_pool_flags <cnidx> <pool> — the thin pool's status line's mode and
# flags ("rw", "ro needs_check", "Fail", …), read bounded (diag_cmd), as a
# pool's status waits while a commit does.
gcut_pool_flags() {
	helper "$1" "diag_cmd dmsetup status --noflush '$2'" | awk '
	    / thin-pool / { for (i = 1; i <= NF; i++) if ($i == "thin-pool") p = i
	        # A failed pool carries Fail or Error in place of its numbers;
	        # else the transaction, meta used/total, data used/total, the held
	        # root, then the mode and its flags.
	        if ($(p + 1) == "Fail" || $(p + 1) == "Error") {
	            print $(p + 1); f = 1; exit }
	        s = ""; for (j = p + 5; j <= NF; j++) s = s (s == "" ? "" : " ") $j
	        print (s == "" ? "unread" : s); f = 1; exit }
	    END { if (!f) print "unread" }'
}

# gcut_failover <i> <sp> <req1> <req2> <nqn> <dev> — the failover as redund
# plays it, onto CN1, none of whose leg paths the cut reached: CN2 demoted, every
# side's primary moved to CN1, then CN1 promoted. It records what CN1's
# build brings back, its rows, its pool's status line, the host's path to
# it and, where the pool takes writes and the path serves, one write the
# case makes into the thin device's last block, which the writer reaches too
# once it has run through its whole range, as in a 60 s cut; it asserts
# nothing, as no rule promises what a new primary makes of a data group the
# old one saw broken.
# Its record goes to GCUT_FO, one "failover=[…]" field.
gcut_failover() {
	local i=$1 sp=$2 req1=$3 req2=$4 nqn=$5 dev=$6 c1=0x1 c2=0x2 l n out
	local rows flags ana probe=- code
	stage "cut${i}failover" "pool $i: the failover onto CN1, none of whose leg paths the cut reached"
	req_set "$req2" '.cntlr.primary = false'
	bump_cn_rev 2
	for n in 1 2 3 4; do
		out=$(cn_syncup_cntlr 2 "$req2" --expect-code 4 2>/dev/null || true)
		code=no-reply
		[ -z "$out" ] || code=$(jq_of "$out" '.agent_reply.code // 0')
		[ "$code" = 4 ] || break
		sleep 2
	done
	log "  groupcut $i: the demote answers code $code after $n send(s)"
	for l in 1 2; do
		dn_side 2 "$sp" "${A_MLEG[$l]}" "${A_MSIDE[$l]}" 1 \
			"$RAID1_MGRP_ZERO_BYTES" "${CNID[1]}" "${CNID[2]}"
		dn_side 1 "$sp" "${A_DLEG[$l]}" "${A_DSIDE[$l]}" 2 \
			"$RAID1_DGRP_ZERO_BYTES" "${CNID[1]}" "${CNID[2]}"
	done
	for l in 1 2; do
		leg_wait_ana 1 "$sp" "${A_MLEG[$l]}" "${CNID[1]}" 2 optimized 30
		leg_wait_ana 1 "$sp" "${A_DLEG[$l]}" "${CNID[1]}" 1 optimized 30
	done
	req_set "$req1" '.cntlr.primary = true'
	bump_cn_rev 1
	out=$(cn_syncup_cntlr 1 "$req1" --expect-code 4 2>/dev/null || true)
	code=no-reply
	[ -z "$out" ] || code=$(jq_of "$out" '.agent_reply.code // 0')
	log "  groupcut $i: the promote answers code $code"
	# A pool whose metadata carries dm-thin's needs-check mark is not loaded:
	# the converge that reads the mark starts the check and answers the
	# pool's row PROVISIONING with the check's details (cnagent.md CN13, The
	# needs-check mark). The check of the suite's small metadata can end
	# before the case's next read, so the promote's own reply counts, and so
	# does any read of the loop. The loop plays the worker: it re-sends CN1's
	# request only when the read answers the leftover code, as once the check
	# has passed the read names the absent pool, until the pool's row reads
	# OK, for up to GCUT_CHECK_WAIT s.
	local checked=no deadline=$((SECONDS + GCUT_CHECK_WAIT)) s16
	s16=$(d16 "$A_SLICE")
	[ -z "$out" ] ||
		[ "$(jq_of "$out" ".cntlr_info.slice_id_to_dm_pool[\"$s16\"] | \"\(.status) \(.details // \"\")\"")" != \
			"RES_STATUS_PROVISIONING $GCUT_CHECK_DETAILS" ] || checked=yes
	while :; do
		rows=$(gcut_rows 1 "$sp" "$c1" "${CNREV[1]}")
		case "$rows" in
		*" pool=OK"*) break ;;
		*" pool=PROVISIONING[$GCUT_CHECK_DETAILS]"*) checked=yes ;;
		esac
		[ "$SECONDS" -lt "$deadline" ] || break
		sleep 2
		case "$rows" in
		*" code=4")
			cn_syncup_cntlr 1 "$req1" --expect-code 4 >/dev/null 2>&1 || true ;;
		esac
	done
	flags=$(gcut_pool_flags 1 "$(cn_dm_name c2 1 "$sp" "$A_SLICE")")
	if helper 2 "wait_ana '$nqn' '${IP[1]}' optimized 30" >/dev/null 2>&1; then
		ana=optimized
	else
		ana=$(helper 2 "ana_state '$nqn' '${IP[1]}'" 2>/dev/null || echo unread)
	fi
	case " $flags " in
	*" rw "*)
		if [ "$ana" = optimized ]; then
			probe=$(helper 2 "gcut_probe '$dev' $((GCUT_BLOCKS - 1)) $((BLOCK_SIZE / 4096)) $GCUT_IO_SECS")
		fi
		;;
	esac
	log "  groupcut $i: after the failover CN1 reads $rows; its pool '$flags';" \
		"the metadata checked: $checked; the host's path to it $ana; a new" \
		"write $probe"
	GCUT_FO="failover=[pool=$flags checked=$checked path=$ana write=$probe $rows]"
}

# gcut_run <i> <secs> <req1> <req2> <nqn> <dev> — one cut over pool <i>:
# the writer of new blocks and the sampler start on vm2, the primary's VM;
# once the writer has written, vm1 drops every packet between vm2 and its
# nvme-tcp port both ways (blackhole_from), which takes CN2's two data legs
# and the host's path to the standby, inaccessible anyway, and none of the
# meta group's legs or the standby's, which run the other way or stay on
# one VM, for <secs>; then the rule goes, and the case waits GCUT_BACK_SECS
# for a write that succeeds. The cut is timed on vm2's clock, the writer's
# and the sampler's, by a mark just before the rule goes in and one just
# after it comes out, none while it stands. Every time of the summary counts
# from the mark before the cut, but back=, which counts from the mark after
# the lift (lifta2), and its two lengths: cut=, vm1's, from the rule's
# install to its removal, and longest=, a write's own, from its start to its
# end. The kernel logs count from $mark, taken as the writer starts.
# What the host saw, md's array state, the pool's status line and CN2's rows
# are recorded; where no write came back, the failover is played
# (gcut_failover); then every block whose write the host was told was done is
# read back and compared (gcut_readback). The last line of the report is the
# summary, "GROUPCUT …".
gcut_run() {
	local i=$1 secs=$2 req1=$3 req2=$4 nqn=$5 dev=$6 sp=${GCUT_SP[$1]}
	local out="$GCUT_OUT/cut$i" mark got rules st data rows flags fo=-
	local c2=0x2 sum rb back
	stage "cut$i" "pool $i: every leg of the data group cut from the primary for $secs s under a writer that maps new blocks"
	rm -f "$out".*
	mark="dnv-cn-it groupcut $TRACE cut $i"
	helper 2 "pause_mark '$mark'" >"$out.mark2"
	helper 1 "pause_mark '$mark'" >"$out.mark1"
	PAUSE_VM=2
	assert_eq "$(helper 2 "gcut_start '$dev' '${IP[1]}' $GCUT_BLOCKS $((BLOCK_SIZE / 4096)) cut$i")" \
		started "groupcut $i: the writer and the sampler"
	helper 2 "pause_wait_writes 6 30" >/dev/null ||
		die "groupcut $i: the timed writer does not write"
	helper 2 "pause_mark 'dnv-cn-it groupcut $TRACE before cut $i'" >"$out.cutb2"
	# Set before the rule goes in, so that a failing run's exit lifts a cut
	# even one whose install did not answer (unblackhole_from removes
	# nothing where there is no rule).
	BLACKHOLED=1
	got=$(helper 1 "blackhole_from ${IP[2]}")
	case "$got" in
	"cut "*) printf '%s\n' "${got#cut }" >"$out.cut1" ;;
	*) die "groupcut $i: the two-way cut was not installed on vm1: $got" ;;
	esac
	# No call waits between the rule's install and its removal but the
	# sleep, so the cut on vm1 is the length asked for and the time of the
	# lift's own call: a mark on vm2 taken while the rule stands would
	# lengthen it.
	sleep "$secs"
	got=$(helper 1 "unblackhole_from ${IP[2]}")
	helper 2 "pause_mark 'dnv-cn-it groupcut $TRACE after lift $i'" >"$out.lifta2"
	printf '%s\n' "${got#restored }" >"$out.lift1"
	rules=$(helper 1 "blackhole_rules ${IP[2]}")
	[ -z "$rules" ] || die "groupcut $i: vm1 still holds cut rules: $rules"
	BLACKHOLED=0
	if got=$(helper 2 "gcut_wait_back $(cat "$out.lifta2") $GCUT_BACK_SECS" 2>/dev/null); then
		back=$(awk -v l="$(cat "$out.lifta2")" '{ printf "+%.3f", $2 - l }' <<<"$got")
	else
		back=none
	fi
	st=$(helper 2 "pause_stop 30")
	PAUSE_VM=0
	[ "$st" = stopped ] || log "  WARNING the writer or sampler had to be killed: $st"
	helper 2 "cat /var/tmp/dnv-it-pause.writes" >"$out.writes"
	helper 2 "cat /var/tmp/dnv-it-pause.samples" >"$out.samples"
	helper 2 "kmsg_since '$mark'" >"$out.kmsg2"
	helper 1 "kmsg_since '$mark'" >"$out.kmsg1"
	data=$(helper 2 "md_array_state '$(cn_dm_name c9 2 "$sp" "${A_DLEG[1]}")'" ||
		echo unread)
	rows=$(gcut_rows 2 "$sp" "$c2" "${CNREV[2]}")
	flags=$(gcut_pool_flags 2 "$(cn_dm_name c2 2 "$sp" "$A_SLICE")")
	log "  groupcut $i: after the lift CN2's data array reads '$data', its" \
		"pool '$flags', its rows $rows; the first write back $back"
	if [ "$back" = none ]; then
		gcut_failover "$i" "$sp" "$req1" "$req2" "$nqn" "$dev"
		fo=$GCUT_FO
	fi
	# Every block a write of which the host was told was done, read back
	# through the primary that serves now, CN2's or, after the failover,
	# CN1's.
	drop_caches 2
	rb=$(helper 2 "gcut_readback '$dev' $((BLOCK_SIZE / 4096)) cut$i $GCUT_IO_SECS")
	sum=$(gcut_summary "$out" "$secs")
	printf 'GROUPCUT %s back=%s %s md_data=%s pool=[%s] rows=[%s] %s\n' "$sum" \
		"$back" "$rb" "$data" "$flags" "$rows" "$fo" | tee "$out.report" >&2
	GCUT_REPORTS+=("$out.report")
	case "$rb" in
	readback=*/*" lost=-") ;;
	*) log "  groupcut $i: WARNING a write the host was told was done is lost or unread: $rb" ;;
	esac
	if [ "$GCUT_MODE" = gate ] && [ "$i" = 2 ]; then
		gcut_check_gate "$i" "$secs" "$sum" "$back" "$fo" "$rb"
	elif [ "$GCUT_MODE" = gate ]; then
		gcut_gate_check "$i" "$secs" "$sum" "$back" "$flags" "$rb"
	fi

	stage "cut${i}down" "pool $i torn down"
	host_disconnect 2 "$nqn"
	cn_drop 2
	cn_drop 1
	dn_drop 1
	dn_drop 2
	assert_no_residue "$sp"
}

# gcut_summary <out> <secs> — one cut's numbers from its raw files, by
# vm2's clock, every time counted from the mark taken just before the cut
# went in, but for two lengths, the cut's on vm1's clock, from the rule's
# install to its removal, and the longest write's, from its start to its end:
# the writes, the longest, the failed ones and when the first
# failed write ended, when md first held a data member faulty, and when the
# data array, found by its members' dm names, last left its clean state
# before it broke (a write in flight takes it out of clean), and when it
# first read broken.
gcut_summary() {
	local out=$1 secs=$2 dleg
	dleg=$(cn_dm_name c9 2 "${GCUT_SP[${out##*cut}]}" "${A_DLEG[1]}")
	awk -v z="$(cat "$out.cutb2")" -v c1="$(cat "$out.cut1")" \
		-v l1="$(cat "$out.lift1")" -v secs="$secs" -v dleg="$dleg" '
	    FILENAME ~ /samples$/ && /^#/ { if ($3 == dleg) { split($2, a, ":"); md = a[1] } next }
	    FILENAME ~ /writes$/ { n++; d = $2 - $1; if (d > max) max = d
	        if ($3 != 0) { nf++; if (fe == "") fe = sprintf("+%.3f", $2 - z) } }
	    FILENAME ~ /samples$/ && md != "" {
	        for (k = 2; k <= NF; k++) { split($k, kv, "=")
	            if (kv[1] == md ":array" && br == "") {
	                if (kv[2] == "clean") left = ""
	                else if (left == "") left = $1
	                if (kv[2] ~ /^(broken|inactive)$/) br = $1 }
	            if (kv[1] ~ ("^" md ":dev-") && kv[2] ~ /faulty/ && mf == "")
	                mf = sprintf("+%.3f", $1 - z) } }
	    END { printf "secs=%s cut=%.3f writes=%d longest=%.3f failed=%d " \
	        "first_fail=%s md_faulty=%s array_left=%s array_broken=%s",
	        secs, l1 - c1, n, max, nf, fe == "" ? "-" : fe,
	        mf == "" ? "-" : mf,
	        (br == "" || left == "") ? "-" : sprintf("%+.3f", left - z),
	        br == "" ? "-" : sprintf("+%.3f", br - z) }' \
		"$out.samples" "$out.writes"
}

# gcut_gate_check <i> <secs> <summary> <back> <pool flags> <readback> —
# what a rule promises of a cut this short (cnagent_integtest.md, Cases,
# groupcut): a write paused for about the cut's length, so the rule held a
# leg path the writes need; no write failed; writes came back on CN2; every
# acknowledged block reads back; the pool takes writes, with no
# needs_check. Every check but the pause is read, and the pause only where
# no write failed, as a failed write shows the rule held a leg path too;
# every check read that fails is named, then the stage fails.
gcut_gate_check() {
	local i=$1 secs=$2 sum=$3 back=$4 flags=$5 rb=$6 bad=()
	# A write that failed shows the rule held a leg path too, so the pause
	# is read only where none failed.
	case " $sum " in
	*" failed=0 "*)
		awk -v s="$secs" '{ for (k = 1; k <= NF; k++) if ($k ~ /^longest=/) {
		        split($k, a, "="); exit !(a[2] >= s - 1) } exit 1 }' <<<"$sum" ||
			bad+=("no write paused across the $secs s cut, so the rule did not hold a leg path the writes need")
		;;
	*) bad+=("writes failed across the $secs s cut") ;;
	esac
	[ "$back" != none ] ||
		bad+=("no write came back on CN2 within $GCUT_BACK_SECS s")
	case "$rb" in
	readback=*/*" lost=-") ;;
	*) bad+=("a block the host was told was written does not read back: $rb") ;;
	esac
	case " $flags " in
	*" needs_check "* | *" ro "* | *Fail* | *Error*)
		bad+=("CN2's pool reads '$flags' after the $secs s cut") ;;
	*" rw "*) ;;
	*) bad+=("CN2's pool reads '$flags', want rw") ;;
	esac
	[ "${#bad[@]}" -eq 0 ] && return 0
	local b
	for b in "${bad[@]}"; do log "  groupcut $i: GATE $b"; done
	die "groupcut $i: the gate failed ${#bad[@]} check(s): $sum"
}

# gcut_check_gate <i> <secs> <summary> <back> <failover> <readback> — what
# the rule promises of a cut long enough to fail the pool's commit
# (cnagent_integtest.md, Cases, groupcut; cnagent.md CN13, The needs-check
# mark): no write came back on CN2, so the failover ran; CN1 checked the
# metadata, its pool row reading PROVISIONING meanwhile, and then loaded the
# pool writable with no needs_check; the host's path to CN1 is optimized and
# a new write there succeeds; and every acknowledged block reads back. Every
# check that fails is named, then the stage fails.
gcut_check_gate() {
	local i=$1 secs=$2 sum=$3 back=$4 fo=$5 rb=$6 bad=()
	[ "$back" = none ] ||
		bad+=("a write came back on CN2 after the $secs s cut, so the pool's commit did not fail")
	case "$fo" in
	"failover=["*) ;;
	*) bad+=("no failover was played") ;;
	esac
	case "$fo" in
	*" checked=yes "*) ;;
	*) bad+=("CN1's pool row never read PROVISIONING, so no check of the metadata was seen") ;;
	esac
	case "$fo" in
	*needs_check* | *"pool=Fail"* | *"pool=Error"*)
		bad+=("CN1's pool reads needs_check or failed after the failover") ;;
	*"pool=rw "* | *"pool=rw]"*) ;;
	*) bad+=("CN1's pool does not read rw after the failover") ;;
	esac
	case "$fo" in
	*" path=optimized write=rc=0 "*) ;;
	*) bad+=("the host's new write through CN1 did not succeed") ;;
	esac
	case "$rb" in
	readback=*/*" lost=-") ;;
	*) bad+=("a block the host was told was written does not read back: $rb") ;;
	esac
	[ "${#bad[@]}" -eq 0 ] && return 0
	local b
	for b in "${bad[@]}"; do log "  groupcut $i: GATE $b"; done
	die "groupcut $i: the check gate failed ${#bad[@]} check(s): $sum $fo"
}

case_groupcut() {
	CASE=groupcut
	local i=0 secs list nqn req1 req2 dev
	case "$GCUT_MODE" in
	gate) list="$GCUT_GATE_SECS $GCUT_CHECK_SECS" ;;
	measure) list=$GCUT_MEASURE_SECS ;;
	*) die "groupcut: GCUT_MODE is '$GCUT_MODE', want gate or measure" ;;
	esac
	assert_eq "$(helper 1 have_iptables)" yes \
		"groupcut: vm1 needs iptables to cut the nvme-tcp port"
	GCUT_REPORTS=()
	mkdir -p "$GCUT_OUT"
	for secs in $list; do
		i=$((i + 1))
		DIAG_CNTLRS=()
		diag_cntlr 2 "${GCUT_SP[$i]}" 0x2
		diag_cntlr 1 "${GCUT_SP[$i]}" 0x1
		nqn="$NQN_IT_PREFIX:g:vol$i"
		req1="$WORK/req-groupcut$i-cn1.json"
		req2="$WORK/req-groupcut$i-cn2.json"
		dev=$(host_dev "$GCUT_UUID$i")
		gcut_build "$i" "$req1" "$req2" "$nqn" "$dev"
		gcut_run "$i" "$secs" "$req1" "$req2" "$nqn" "$dev"
	done
	log ""
	log "groupcut: the summaries"
	cat "${GCUT_REPORTS[@]}" >&2
}

# ---------------------------------------------------------------------------
# Case R — thinrepair (cnagent_integtest.md, Cases)
# ---------------------------------------------------------------------------

# The thinrepair case's pool: the A shape, primary on CN2 alone, its one meta
# group the slice's whole thin-pool metadata; TR_TD2 is the new volume whose
# creation commits the pool while its data group is broken.
TR_SP=0x451
TR_UUID=aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaa0451
TR_TD2=0x1e

# TR_DAMAGE_WAIT bounds the wait for CN2's pool row to read the metadata
# damaged, three refusals 30 s apart; TR_CHECK_WAIT the wait for it to read
# OK after a check that passes.
TR_DAMAGE_WAIT=150
TR_CHECK_WAIT=120

# case_sharednqn proves cnagent.md CN16, A shared NQN, on one node: pool A,
# on DN1, and pool B, on DN2, each have a cntlr on CN1, and both name one
# NQN and one namespace identity, as the two pools of a move do. Pool A
# builds the subsystem and the host writes a pattern through it; pool B's
# cntlr then writes nothing under that kernel subsystem and its subsystem
# row reads an error naming pool A; pool A's next converge writes nothing
# either and its row reads pending naming pool B; through both, the host
# reads pool A's pattern, never pool B's empty volume, and the namespace's
# device stays pool A's. Once pool B's cntlr leaves the node, pool A builds
# its subsystem again. Pool B's cntlr then comes back, and this time pool
# A's cntlr leaves first: the node's sweep takes pool A's namespace out of
# the subsystem, and pool B's converge builds its own, over its own
# namespace device.
case_sharednqn() {
	CASE=sharednqn
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local spa=0x461 spb=0x462 cntlr=0x1 cn=1 hv=2
	local nqn="$NQN_IT_PREFIX:sh:vol1"
	local uuid=66666666-6666-4666-8666-666666666666
	local reqa="$WORK/req-sharednqn-a.json" reqb="$WORK/req-sharednqn-b.json"
	local out dev want devpath nsdeva rev
	diag_cntlr "$cn" "$spa" "$cntlr"
	diag_cntlr "$cn" "$spb" "$cntlr"
	dev=$(host_dev "$uuid")
	nsdeva=/dev/mapper/$(cn_dm_name c6 "$cn" "$spa" "$S_NS")
	devpath="/sys/kernel/config/nvmet/subsystems/$nqn/namespaces/1/device_path"

	stage dn "pool A's S shape on DN1, pool B's on DN2, both for CN1"
	dn_pointers 1 "$spa:$S_MLEG:$S_MSIDE" "$spa:$S_DLEG:$S_DSIDE"
	dn_side 1 "$spa" "$S_MLEG" "$S_MSIDE" 1 "$NONE_MGRP_ZERO_BYTES" \
		"${CNID[$cn]}"
	dn_side 1 "$spa" "$S_DLEG" "$S_DSIDE" 2 "$NONE_DGRP_ZERO_BYTES" \
		"${CNID[$cn]}"
	dn_pointers 2 "$spb:$S_MLEG:$S_MSIDE" "$spb:$S_DLEG:$S_DSIDE"
	dn_side 2 "$spb" "$S_MLEG" "$S_MSIDE" 1 "$NONE_MGRP_ZERO_BYTES" \
		"${CNID[$cn]}"
	dn_side 2 "$spb" "$S_DLEG" "$S_DSIDE" 2 "$NONE_DGRP_ZERO_BYTES" \
		"${CNID[$cn]}"

	stage a "pool A builds the subsystem on CN1 and the host writes through it"
	bump_cn_sync "$cn"
	out=$(cnctl "$cn" syncup-cn --revision "${CNREV[$cn]}" --cntlr "$spa:$cntlr")
	assert_cn_info_ok "$out" "sharednqn syncup-cn A"
	req_none "$reqa" "$cn" 1 "$spa" "$cntlr" 0 "$nqn" "$uuid" false
	bump_cn_rev "$cn"
	out=$(cn_syncup_cntlr "$cn" "$reqa")
	assert_map_ok "$out" ss_id_to_subsystem "$S_SS" "sharednqn A"
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "sharednqn A"
	host_connect "$hv" "$cn" "$nqn"
	helper "$hv" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" "$cn" optimized 20
	make_pattern "$hv" "$WORK/pattern-sh.bin" 4
	want=$(sha_range "$hv" "$WORK/pattern-sh.bin" 4)
	write_range "$hv" "$WORK/pattern-sh.bin" "$dev" 4
	assert_eq "$(sshv "$cn" "cat $devpath" | tr -d ' ')" "$nsdeva" \
		"sharednqn: the namespace's device is pool A's"

	stage b "pool B's cntlr on CN1 names the same NQN: it builds nothing of it, and names pool A"
	bump_cn_sync "$cn"
	out=$(cnctl "$cn" syncup-cn --revision "${CNREV[$cn]}" \
		--cntlr "$spa:$cntlr" --cntlr "$spb:$cntlr")
	assert_cn_info_ok "$out" "sharednqn syncup-cn A and B"
	req_none "$reqb" "$cn" 2 "$spb" "$cntlr" 1 "$nqn" "$uuid" false
	bump_cn_rev "$cn"
	out=$(cn_syncup_cntlr "$cn" "$reqb")
	assert_map_status "$out" ss_id_to_subsystem "$S_SS" RES_STATUS_ERROR \
		"pool $((spa)) (cntlr $((cntlr)))" "sharednqn B"
	assert_map_ok "$out" slice_id_to_dm_pool "$S_SLICE" "sharednqn B"
	assert_eq "$(sshv "$cn" "cat $devpath" | tr -d ' ')" "$nsdeva" \
		"sharednqn: the namespace's device is pool A's beside pool B"
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 4 0)" "$want" \
		"sharednqn: the host reads pool A's pattern beside pool B"

	stage again "pool A's next converge writes nothing under the NQN, keeps it as built and names pool B"
	bump_cn_rev "$cn"
	out=$(cn_syncup_cntlr "$cn" "$reqa")
	assert_map_status "$out" ss_id_to_subsystem "$S_SS" RES_STATUS_PENDING \
		"pool $((spb)) (cntlr $((cntlr)))" "sharednqn A beside B"
	assert_eq "$(sshv "$cn" "cat $devpath" | tr -d ' ')" "$nsdeva" \
		"sharednqn: the namespace's device is still pool A's"
	host_wait_ana "$hv" "$nqn" "$cn" optimized 20
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 4 0)" "$want" \
		"sharednqn: the host still reads pool A's pattern"

	stage leave "pool B's cntlr leaves CN1; pool A builds its subsystem again"
	# The drop of pool B's cntlr disconnects its legs off the sweep's locks,
	# so its first reply names them leftover, and the re-send is clean
	# (cnagent.md CN10, CN21).
	bump_cn_sync "$cn"
	cn_resync_until_clean "$cn" 30 --cntlr "$spa:$cntlr"
	bump_cn_rev "$cn"
	rev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$reqa")
	assert_map_ok "$out" ss_id_to_subsystem "$S_SS" "sharednqn A alone"
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "sharednqn A alone"
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 4 0)" "$want" \
		"sharednqn: the host reads pool A's pattern once pool B left"

	stage check "converge check round"
	converge_check "$cn" "$spa" "$cntlr" "$rev"

	stage rejoin "pool B's cntlr comes back to CN1: it builds nothing, and names pool A"
	bump_cn_sync "$cn"
	out=$(cnctl "$cn" syncup-cn --revision "${CNREV[$cn]}" \
		--cntlr "$spa:$cntlr" --cntlr "$spb:$cntlr")
	assert_cn_info_ok "$out" "sharednqn syncup-cn A and B again"
	bump_cn_rev "$cn"
	out=$(cn_syncup_cntlr "$cn" "$reqb")
	assert_map_status "$out" ss_id_to_subsystem "$S_SS" RES_STATUS_ERROR \
		"pool $((spa)) (cntlr $((cntlr)))" "sharednqn B again"
	assert_eq "$(sshv "$cn" "cat $devpath" | tr -d ' ')" "$nsdeva" \
		"sharednqn: the namespace's device is pool A's beside pool B again"

	stage builder "pool A's cntlr leaves CN1 first: its namespace goes, and pool B builds its own"
	# The node's sweep moves pool A's namespace inaccessible before it parks
	# pool A's namespace device, takes the namespace out of the subsystem and
	# removes the device (cnagent.md CN16, A shared NQN; CN21).
	bump_cn_sync "$cn"
	cn_resync_until_clean "$cn" 30 --cntlr "$spb:$cntlr"
	assert_eq "$(sshv "$cn" "ls /sys/kernel/config/nvmet/subsystems/$nqn/namespaces" | tr -d ' \n')" "" \
		"sharednqn: the namespaces under the subsystem once pool A left"
	bump_cn_rev "$cn"
	rev=${CNREV[$cn]}
	out=$(cn_syncup_cntlr "$cn" "$reqb")
	assert_map_ok "$out" ss_id_to_subsystem "$S_SS" "sharednqn B alone"
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "sharednqn B alone"
	assert_eq "$(sshv "$cn" "cat $devpath" | tr -d ' ')" \
		"/dev/mapper/$(cn_dm_name c6 "$cn" "$spb" "$S_NS")" \
		"sharednqn: the namespace's device is pool B's once pool A left"
	converge_check "$cn" "$spb" "$cntlr" "$rev"

	stage teardown "empty cntlr lists, then empty side lists"
	host_disconnect "$hv" "$nqn"
	cn_drop "$cn"
	dn_drop 1
	dn_drop 2
}

# case_ssagain proves cnagent.md CN16, A subsystem made again, on one node:
# pool A, its S shape on DN1, builds a subsystem on CN1, and the host
# connects and writes a pattern through it, so nvmet takes no new serial for
# it. The subsystem is then deleted and created again under its NQN, both
# reaching the cntlr as one change: a new ss_id and serial, and a new
# namespace at the same index over the same volume. The converge replaces
# the kernel subsystem (its record names the NQN), the new serial and the
# new namespace device are live, and the host, once connected again, reads
# its pattern.
case_ssagain() {
	CASE=ssagain
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local sp=0x463 cntlr=0x1 cn=1 hv=2 ss2=0x2a ns2=0x2b
	local nqn="$NQN_IT_PREFIX:ag:vol1"
	local uuid=77777777-7777-4777-8777-777777777777
	local req="$WORK/req-ssagain.json" out dev want rev rec
	local subsys="/sys/kernel/config/nvmet/subsystems/$nqn"
	diag_cntlr "$cn" "$sp" "$cntlr"
	dev=$(host_dev "$uuid")

	stage dn "the S shape on DN1 for CN1"
	dn_pointers 1 "$sp:$S_MLEG:$S_MSIDE" "$sp:$S_DLEG:$S_DSIDE"
	dn_side 1 "$sp" "$S_MLEG" "$S_MSIDE" 1 "$NONE_MGRP_ZERO_BYTES" \
		"${CNID[$cn]}"
	dn_side 1 "$sp" "$S_DLEG" "$S_DSIDE" 2 "$NONE_DGRP_ZERO_BYTES" \
		"${CNID[$cn]}"

	stage build "the subsystem on CN1; the host connects and writes through it"
	bump_cn_sync "$cn"
	out=$(cnctl "$cn" syncup-cn --revision "${CNREV[$cn]}" --cntlr "$sp:$cntlr")
	assert_cn_info_ok "$out" "ssagain syncup-cn"
	req_none "$req" "$cn" 1 "$sp" "$cntlr" 0 "$nqn" "$uuid" false
	bump_cn_rev "$cn"
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_map_ok "$out" ss_id_to_subsystem "$S_SS" "ssagain build"
	assert_map_ok "$out" ns_id_to_namespace "$S_NS" "ssagain build"
	host_connect "$hv" "$cn" "$nqn"
	helper "$hv" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" "$cn" optimized 20
	make_pattern "$hv" "$WORK/pattern-ag.bin" 4
	want=$(sha_range "$hv" "$WORK/pattern-ag.bin" 4)
	write_range "$hv" "$WORK/pattern-ag.bin" "$dev" 4
	assert_eq "$(sshv "$cn" "cat $subsys/attr_serial" | tr -d ' ')" \
		"$(hex16 "$S_SS")" "ssagain: the first serial"

	stage again "the subsystem deleted and created again under its NQN: the converge replaces the kernel subsystem"
	req_set "$req" ".nqn_to_subsystem[\"$nqn\"].ss_id = \"$(d16 "$ss2")\"
		| .nqn_to_subsystem[\"$nqn\"].serial = \"$(hex16 "$ss2")\"
		| .nqn_to_subsystem[\"$nqn\"].ns_list[0].ns_id = \"$(d16 "$ns2")\""
	bump_cn_rev "$cn"
	rev=${CNREV[$cn]}
	# The sweep may name the old namespace device leftover until its
	# removal holds (cnagent.md CN21), so the request is re-sent until a
	# check round is clean.
	cn_syncup_cntlr "$cn" "$req" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean "$cn" "$sp" "$cntlr" "$rev" "$req" 30 "ssagain resync"
	out=$(cn_syncup_cntlr "$cn" "$req")
	assert_map_ok "$out" ss_id_to_subsystem "$ss2" "ssagain again"
	assert_map_ok "$out" ns_id_to_namespace "$ns2" "ssagain again"
	assert_eq "$(sshv "$cn" "cat $subsys/attr_serial" | tr -d ' ')" \
		"$(hex16 "$ss2")" "ssagain: the serial of the subsystem made again"
	assert_eq "$(sshv "$cn" "cat $subsys/namespaces/1/device_path" | tr -d ' ')" \
		"/dev/mapper/$(cn_dm_name c6 "$cn" "$sp" "$ns2")" \
		"ssagain: the namespace's device is the new namespace's"
	rec=$(helper "$cn" "cn_msg it-ssagain-again 'nvmet subsystem replaced'") ||
		die "ssagain: reading the cn agent's log failed"
	case "$rec" in
	*"\"nqn\":\"$nqn\""*) ;;
	*) die "ssagain: no record 'nvmet subsystem replaced' for $nqn: '$rec'" ;;
	esac

	stage host "the host connects again and reads its pattern"
	host_disconnect "$hv" "$nqn"
	host_connect "$hv" "$cn" "$nqn"
	helper "$hv" "wait_dev '$dev' 20" || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" "$cn" optimized 20
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 4 0)" "$want" \
		"ssagain: the host reads its pattern through the subsystem made again"

	stage check "converge check round"
	converge_check "$cn" "$sp" "$cntlr" "$rev"

	stage teardown "empty cntlr lists, then empty side lists"
	host_disconnect "$hv" "$nqn"
	cn_drop "$cn"
	dn_drop 1
}

case_thinrepair() {
	CASE=thinrepair
	DIAG_CNTLRS=()
	SIDE_PROVISIONED=()
	local sp=$TR_SP c2=0x2 hv=2 nqn="$NQN_IT_PREFIX:tr:vol1"
	local req2="$WORK/req-thinrepair-cn2.json" out dev want l st flags pool
	local lin meta md2 mdmeta deadline grp size sb t0
	dev=$(host_dev "$TR_UUID")
	pool=$(cn_dm_name c2 2 "$sp" "$A_SLICE")
	diag_cntlr 2 "$sp" "$c2"
	[ -n "$(sshv 2 "command -v thin_check || true")" ] ||
		die "thinrepair: vm2 has no thin_check (thin-provisioning-tools)"

	stage build "the A-shaped pool, primary CN2; 8 MiB written and committed"
	dn_pointers 1 "$sp:${A_MLEG[1]}:${A_MSIDE[1]}" "$sp:${A_DLEG[1]}:${A_DSIDE[1]}"
	dn_pointers 2 "$sp:${A_MLEG[2]}:${A_MSIDE[2]}" "$sp:${A_DLEG[2]}:${A_DSIDE[2]}"
	for l in 1 2; do
		dn_side "$l" "$sp" "${A_MLEG[$l]}" "${A_MSIDE[$l]}" 1 \
			"$RAID1_MGRP_ZERO_BYTES" "${CNID[2]}"
		dn_side "$l" "$sp" "${A_DLEG[$l]}" "${A_DSIDE[$l]}" 2 \
			"$RAID1_DGRP_ZERO_BYTES" "${CNID[2]}"
	done
	bump_cn_sync 2
	out=$(cnctl 2 syncup-cn --revision "${CNREV[2]}" --cntlr "$sp:$c2")
	assert_cn_info_ok "$out" "thinrepair syncup-cn"
	req_raid1 "$req2" 2 "$sp" "$c2" 0 true "$nqn" "$TR_UUID"
	bump_cn_rev 2
	out=$(cn_syncup_cntlr 2 "$req2")
	assert_map_ok "$out" slice_id_to_dm_pool "$A_SLICE" "thinrepair build"
	assert_map_ok "$out" ns_id_to_namespace "$A_NS" "thinrepair build"
	flip_created "$out" "$req2"
	host_connect "$hv" 2 "$nqn"
	helper "$hv" "wait_dev '$dev' 20" >/dev/null || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" 2 optimized 20
	make_pattern "$hv" "$WORK/pattern-tr.bin" 8
	want=$(sha_range "$hv" "$WORK/pattern-tr.bin" 8)
	write_range "$hv" "$WORK/pattern-tr.bin" "$dev" 8

	stage fault "the data group's every leg errors, md breaks the array, and a new volume's creation leaves the pool read-only with needs_check"
	# Both data legs' exports to CN2 error every IO, as repair's reassembly
	# stage does it, and a host write breaks the array (cnagent.md CN29).
	# A broken array refuses every write, empty flushes included, and every
	# pool message the agent sends commits the pool, whose commit flushes
	# the data device first: the new volume's creation (cnagent.md CN14)
	# fails that commit, and dm-thin writes needs_check into the metadata on
	# the meta group, which still takes writes.
	for l in 1 2; do
		lin=$(dn_lin_name "$l" "$sp" "${A_DSIDE[$l]}" 2)
		assert_eq "$(helper "$l" "dm_error_load $lin")" loaded \
			"thinrepair: $lin erroring"
	done
	assert_eq "$(helper "$hv" "write_probe '$dev' 0")" eio \
		"thinrepair: the host's write over the erroring legs"
	deadline=$((SECONDS + 60))
	while :; do
		st=$(helper 2 "md_array_state $(cn_dm_name c9 2 "$sp" "${A_DLEG[1]}")") ||
			die "thinrepair: reading the data array's state failed"
		[ "$st" = broken ] && break
		[ "$SECONDS" -lt "$deadline" ] ||
			die "thinrepair: after 60 s the data array reads '$st'"
		sleep 1
	done
	req_set "$req2" ".td_list += [$(req_td "$TR_TD2" 2 0)]"
	bump_cn_rev 2
	out=$(cn_syncup_cntlr 2 "$req2" --expect-code 4 2>/dev/null || true)
	flags=$(gcut_pool_flags 2 "$pool")
	log "THINREPAIR fault: the pool's status after the new volume: $flags"
	case " $flags " in
	*" needs_check "*) ;;
	*) die "thinrepair: the pool reads '$flags' after a commit over the broken data array, want needs_check" ;;
	esac
	out=$(cnctl 2 check-cntlr --fresh --show-info --revision "${CNREV[2]}" \
		--sp "$sp" --cntlr "$c2" --expect-code 4 2>/dev/null || true)
	assert_eq "$(jq_of "$out" ".cntlr_info.slice_id_to_dm_pool[\"$(d16 "$A_SLICE")\"] | \"\(.status) \(.reason)\"")" \
		"RES_STATUS_ERROR RES_REASON_POOL_NEEDS_CHECK" \
		"thinrepair: CN2's pool row"

	stage nopool "the legs back, then the level with no thin pool: the data array assembled again, the meta group's array the metadata's device"
	host_disconnect "$hv" "$nqn"
	for l in 1 2; do
		dn_side "$l" "$sp" "${A_DLEG[$l]}" "${A_DSIDE[$l]}" 2 \
			"$RAID1_DGRP_ZERO_BYTES" "${CNID[2]}"
		leg_wait_not_error 2 "$sp" "$c2" "${A_DLEG[$l]}" 30 \
			"thinrepair: data leg $l's probe"
	done
	req_set "$req2" '.sp_level = "SP_LEVEL_NO_THINPOOL"'
	bump_cn_rev 2
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "${CNREV[2]}" "$req2" 60 \
		"thinrepair: the level with no thin pool"
	md_resync_until_clean 2 "$sp" "$c2" "${CNREV[2]}" "$req2" 120 \
		"thinrepair: the data array" "$A_DGRP"
	assert_eq "$(helper 2 "dm_state '$pool'")" missing \
		"thinrepair: no thin pool at the level"
	mdmeta=$(cnctl 2 md-name --sp "$sp" --slice-idx 0 --grp-idx 0 --meta)
	meta=$(jq_of "$mdmeta" .dev_path)
	assert_eq "$(sshv 2 "test -b $meta && echo yes || echo no")" yes \
		"thinrepair: the meta group's array $meta"
	size=$(sshv 2 "blockdev --getsize64 $meta")
	log "THINREPAIR nopool: the metadata's device is $meta, $size bytes"
	# The flag on the metadata itself, as the pool's removal left it: the
	# superblock's flags word, bit 0.
	sb=$(helper 2 "tr_sb_flags $meta") ||
		die "thinrepair: reading $meta's superblock failed: $sb"
	log "THINREPAIR nopool: $meta's superblock: $sb"
	case "$sb" in
	"magic=27022010 flags="*) ;;
	*) die "thinrepair: $meta holds no thin-pool superblock: $sb" ;;
	esac
	(((${sb##*flags=} & 1) == 1)) ||
		die "thinrepair: $meta's superblock carries no needs_check flag: $sb"

	stage damaged "the superblock damaged at the level with no thin pool, then the level back up: thin_check refuses the metadata, and the pool stays unbuilt, its row naming damaged metadata"
	# One byte of the superblock's unused tail changed (tr_sb_damage): CN2
	# still reads the mark, and thin_check refuses the superblock's
	# checksum. CN2 reads the metadata damaged after three refusals in a
	# row, 30 s apart (cnagent.md CN13, The needs-check mark), each next run
	# started by the re-send that the read's name of the pool brings.
	assert_eq "$(helper 2 "tr_sb_damage $meta")" damaged \
		"thinrepair: the superblock of $meta damaged"
	req_set "$req2" '.sp_level = "SP_LEVEL_READWRITE"'
	bump_cn_rev 2
	t0=$SECONDS
	cntlr_resend 2 "$req2" "thinrepair: the level up over damaged metadata"
	pool_row_wait 2 "$sp" "$c2" "$req2" \
		"RES_STATUS_ERROR RES_REASON_POOL_META_DAMAGED" "$TR_DAMAGE_WAIT" \
		"thinrepair: the level up over damaged metadata"
	log "THINREPAIR damaged: CN2's pool row reads $POOL_ROW after $((SECONDS - t0)) s"
	assert_eq "$(helper 2 "dm_state '$pool'")" missing \
		"thinrepair: no thin pool over damaged metadata"
	sb=$(helper 2 "tr_sb_flags $meta") ||
		die "thinrepair: reading $meta's superblock failed: $sb"
	(((${sb##*flags=} & 1) == 1)) ||
		die "thinrepair: a refused check cleared the mark on $meta: $sb"

	stage restored "the level with no thin pool again, and the superblock put back"
	req_set "$req2" '.sp_level = "SP_LEVEL_NO_THINPOOL"'
	bump_cn_rev 2
	cn_syncup_cntlr 2 "$req2" --expect-code 4 >/dev/null 2>&1 || true
	resync_until_clean 2 "$sp" "$c2" "${CNREV[2]}" "$req2" 60 \
		"thinrepair: the level with no thin pool again"
	assert_eq "$(helper 2 "tr_sb_restore $meta")" restored \
		"thinrepair: the superblock of $meta put back"
	sb=$(helper 2 "tr_sb_flags $meta") ||
		die "thinrepair: reading $meta's superblock failed: $sb"
	log "THINREPAIR restored: $meta's superblock: $sb"
	(((${sb##*flags=} & 1) == 1)) ||
		die "thinrepair: $meta's superblock lost the mark when put back: $sb"

	stage back "the level back up: CN2 checks the metadata, clears the mark and loads the pool writable, and the host reads its data"
	# The converge that finds the pool absent reads the mark, starts the
	# check and answers the pool's row PROVISIONING; the read names the
	# absent pool once the check has passed, and the re-send loads it.
	req_set "$req2" '.sp_level = "SP_LEVEL_READWRITE"'
	bump_cn_rev 2
	out=$(cn_syncup_cntlr 2 "$req2" --expect-code 4 2>/dev/null || true)
	assert_eq "$(jq_of "$out" ".cntlr_info.slice_id_to_dm_pool[\"$(d16 "$A_SLICE")\"].status")" \
		RES_STATUS_PROVISIONING \
		"thinrepair: CN2's pool row at the converge that starts the check"
	pool_row_wait 2 "$sp" "$c2" "$req2" "RES_STATUS_OK RES_REASON_NONE" \
		"$TR_CHECK_WAIT" "thinrepair: the level back up"
	resync_until_clean 2 "$sp" "$c2" "${CNREV[2]}" "$req2" 60 \
		"thinrepair: the level back up"
	flags=$(gcut_pool_flags 2 "$pool")
	log "THINREPAIR back: the pool's status: $flags"
	case " $flags " in
	*" needs_check "* | *" ro "* | *Fail*)
		die "thinrepair: the pool reads '$flags' after the check" ;;
	*" rw "*) ;;
	*) die "thinrepair: the pool reads '$flags', want rw" ;;
	esac
	sb=$(helper 2 "tr_sb_flags $meta") ||
		die "thinrepair: reading $meta's superblock failed: $sb"
	log "THINREPAIR back: $meta's superblock: $sb"
	(((${sb##*flags=} & 1) == 0)) ||
		die "thinrepair: $meta's superblock still carries the mark after the check: $sb"
	host_connect "$hv" 2 "$nqn"
	helper "$hv" "wait_dev '$dev' 20" >/dev/null || die "no device node $dev on vm$hv"
	host_wait_ana "$hv" "$nqn" 2 optimized 20
	drop_caches "$hv"
	assert_eq "$(sha_range "$hv" "$dev" 8)" "$want" \
		"thinrepair: the data written before the fault"
	assert_eq "$(helper "$hv" "write_probe '$dev' 16")" ok \
		"thinrepair: a new write after the check"

	stage teardown "empty cntlr list, then empty side lists"
	host_disconnect "$hv" "$nqn"
	cn_drop 2
	dn_drop 1
	dn_drop 2
	assert_no_residue "$sp"
	sshv_ok "$hv" "rm -f $WORK/pattern-tr.bin"
}

# ---------------------------------------------------------------------------
# Entry point
# ---------------------------------------------------------------------------

usage() {
	cat >&2 <<EOF
usage: bash integtest/cnagent_test.sh [--only <case>] [--cleanup-only] \\
           [--wipe] <user@vm1> <user@vm2>

cases: ${CASES[*]}

--wipe is the ONE-TIME lab wipe: it releases the suite's device pins and
removes EVERY dnv object on both VMs, whatever dm kind spelling its name
carries, then runs the ordinary cleanup, and fails when a dnv dm device or
nvmet subsystem was left or the dm listing did not answer. It runs no case.
Never run it while another suite is using these VMs.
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
		--wipe)
			WIPE=1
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
	[ "${#positional[@]}" -eq 2 ] || usage
	VM[1]=${positional[0]}
	VM[2]=${positional[1]}
	IP[1]=${VM[1]##*@}
	IP[2]=${VM[2]##*@}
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
	log "driver: $(hostname), vm1=${VM[1]} (${IP[1]}), vm2=${VM[2]} (${IP[2]})"

	if [ "$WIPE" -eq 1 ]; then
		ship_helper
		STAGE="lab wipe"
		log ""
		log "=== one-time lab wipe: EVERY dnv object on both VMs"
		wipe_all
		log ""
		log "=== post-wipe cleanup"
		cleanup_all
		return 0
	fi

	if [ "$CLEANUP_ONLY" -eq 1 ]; then
		ship_helper
		STAGE="cleanup-only"
		log "=== cleanup only"
		cleanup_all
		return 0
	fi

	preflight_driver
	ship_helper
	STAGE="start cleanup"
	log ""
	log "=== start-of-run cleanup (unconditional)"
	cleanup_all
	preflight_vms
	setup

	local name
	for name in "${CASES[@]}"; do
		if [ -n "$ONLY" ] && [ "$ONLY" != "$name" ]; then continue; fi
		"case_$name"
		panic_scan
	done
}

main "$@"
