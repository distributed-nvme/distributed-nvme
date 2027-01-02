#!/usr/bin/env bash
#
# e2e_test.sh — the end-to-end integration test that e2e_integtest.md
# describes. It runs in the lane mode of the system suites
# (integtest/lanesuite.sh): every role is a
# set of processes on the one test machine, the lane, which every role flag
# names as its ssh destination. No fakes anywhere: a real single-node etcd,
# a real dnv-gateway, a real dnv-worker and a real dnv-cdc as the control
# plane; three controller nodes, each its controller-node dnv_tgt and one
# `dnv-agent cn`; two to four disk-node machines (two in the lane's runs,
# four in the legs3 case's), each one disk-node dnv_tgt shared
# by DNS_PER_VM `dnv-agent dn` on image files; host0, the lane's kernel
# NVMe/TCP host, which reaches its namespaces through the cdc; and host1, an
# SPDK host process (a test-build dnv_tgt with the host's start-up config),
# driven by its JSON-RPC calls. Every control-plane call is the SHIPPED
# dnvctl, run on the lane against the gateway on the control plane's
# address (E2E2).
#
#   bash integtest/e2e_test.sh --lane \
#     --cp L --cn L --cn L --cn L --dn L --dn L --host L --host L
#
# (the legs3 case: four --dn). L is the lane's ssh destination (a host of
# the ssh configuration, or user@host); every role flag names it. The ssh
# destination is never an address a process binds or a record names: each
# role has its own loopback address on the lane (cp0 127.0.0.10, cn0-cn2
# .11-.13, dn0-dn3 .21-.24, host0 .31, host1 .32; lanesuite.sh), its own
# ports, work folder and process group.
#
#   optional: [--only <case>] [--cleanup-only] [--slice-cnt N] [--legs N]
#             [--dns-per-vm N] [--keep-logs DIR] [--pool-cnt N]
#             [--soak-hours H] [--fsync-writer W]
#
# Cases, in order, each from an EMPTY etcd and freshly started nodes on
# fresh image files (E2E11): smoke, ops, copy, react, cutoff. `--only` picks
# one, or one of the opt-in cases of OPTIN_CASES, which only `--only` runs.
# The smoke case's nodes run the product builds of dnv_tgt and dnv-agent;
# every other case's run the test builds, whose dnvtest RPCs setup's raw
# reads of a node take. A run sweeps what an earlier run of the suite left at its start,
# and leaves the lane clean at its end, whether it passed or failed: the
# diagnostics of a failure are taken first, then every process of the suite
# is stopped, its kernel controllers disconnected, its nftables table
# deleted and the hugepage pool given back (lanesuite.sh's exit handler).
#
# The default shape is the widest storage pool this tree can build: 32 slices
# (common.MaxSliceCntPerSp) of two-leg mirrors. The lane runs 1, 4 and 32
# slices, the last with mirrors of one leg (--legs 1); the react case builds
# at most REACT_SLICE_CAP slices.
#
# ---------------------------------------------------------------------------
# ABSOLUTE RULES. Every one of these guards a failure mode of the lane; none
# of them is a style preference.
# ---------------------------------------------------------------------------
#
#  1. NEVER pass iflag= or oflag= to dd, here or in any shipped helper. The
#     lane ships uutils dd, whose direct flags produce both false failures
#     and SILENT ZERO WRITES. Writes use conv=fsync; a read that must hit the
#     media is preceded by a cache drop (E2E7).
#  2. `nvme connect`/`connect-all`/`discover`: --fast_io_fail_tmo has
#     UNDERSCORES, --hostnqn and --hostid are always passed explicitly (a
#     host NQN of this suite, lanesuite.sh's ls_host_nqn, never the lane's
#     own /etc/nvme/hostnqn), and --host-traddr is host0's address.
#  3. Every process of the suite is started by its role's launcher
#     (lanesuite.sh's ls_start, or the helper's lane_detach), so that it
#     carries the suite's mark and its role's process group; it is stopped
#     by its pid file and start time, never by a pkill pattern. The lane is
#     the build host's machine too: a pattern may match a process of
#     another suite or of a person.
#  4. Never `nvme disconnect-all`, never an unload of nvme_tcp or any other
#     module, never tc on the loopback: the lane's kernel and its loopback
#     are the build host's too. host0's controllers are those of this
#     suite's host NQNs alone (ls_kh_ours).
#  5. An ANA-inaccessible namespace has NO /dev node of its own, and a read
#     of a namespace whose paths all wait queues until a path comes back.
#     `timeout` does not bound such a read — it waits for the unkillable
#     child — so a read that may block runs detached, reporting through
#     files, and every other dd read on host0, and every write host0 makes
#     into a device but those of the detached writers (E2E7), runs under a
#     watchdog on the DRIVER (ssh_host_watched).
#  6. nvme-cli's autoconnector (`nvmf-connect@.service`, which udev starts
#     on a discovery AEN) is masked for the whole run and unmasked at its
#     end (E2E10): every connect here is the suite's own act, but inside the
#     cutoff case, where host0's connects are nvme-stas's on purpose.
#  7. NEVER run this suite while another suite holds the lane: the lane's
#     lock (lanelib.sh) refuses a second run, and the runner runs one suite
#     at a time.
#  8. NEVER edit this file while it is running: bash re-seeks the script by
#     byte offset, so a length-changing edit kills the run with a bogus syntax
#     error at an unrelated line.
#
# Spec: e2e_integtest.md (rules E2E1..).

set -euo pipefail

# ---------------------------------------------------------------------------
# Constants: binaries and the pinned etcd (E2E2; e2e_integtest.md, Preflight)
# ---------------------------------------------------------------------------

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
BIN_DIR="$REPO_ROOT/integtest/bin"

# workerctl is built for ONE subcommand, `constants`, which prints the Go
# constants as JSON on the driver; it never goes to the lane.
WORKERCTL_BIN="$BIN_DIR/workerctl"

# The pinned etcd release, its place in integtest/bin/cache (ETCD_DIST under
# ETCD_CACHE_DIR) and its download-and-verify path come from one file, which
# every suite that starts an etcd shares with `make fetch-etcd`:
# fetch_etcd (integtest/fetch_etcd.sh).
# shellcheck source=fetch_etcd.sh
. "$REPO_ROOT/integtest/fetch_etcd.sh"

# The Go constants this suite reads rather than copies, filled by
# read_constants from `workerctl constants` at preflight (read_constants
# (worker_test.sh)). common.EtcdMaxTxnOps and common.EtcdMaxRequestBytes are
# deployment requirements of every etcd serving dnv: the widest pool's
# create is a transaction of many compares.
ETCD_MAX_TXN_OPS=
ETCD_MAX_REQUEST_BYTES=
# common.MaxLegCntPerGrp and common.DefaultLegCntPerGrp: the legs of a
# group's mirror, 1 to the first; the second is what --legs defaults to.
MAX_LEG_CNT_PER_GRP=
DEFAULT_LEG_CNT_PER_GRP=
# The health timers (dnv-worker.md): common.DefaultHealthCheckInterval, the
# cntlr_interval every cluster of this suite stores, by which read_constants
# sizes the cutoff set; common.DefaultPrimaryUnhealthy, what a pool created
# without --thr-primary reads; common.DemotionHoldTimeout and
# common.FenceRoundIntervals, from which the cutoff case computes its waits;
# common.DefaultStartHoldSeconds, the start hold every cluster stores.
DEFAULT_HC_INTERVAL=
DEFAULT_PRIMARY_UNHEALTHY=
DEMOTION_HOLD_TIMEOUT=
FENCE_ROUND_INTERVALS=
DEFAULT_START_HOLD=
# common.DefaultStripeUnit, the stripe unit a cluster stores when its create
# names none, and common.MaxNvmeTcpCmdBytes, the widest row of a volume's
# stripe (dnv_stripe refuses a wider one), which a pool's stripe times its
# slice count and the IO sizes host0 reads (host_io_sizes_check) are held
# to. DEFAULT_STRIPE_SIZE keeps its name for the cases that read it.
DEFAULT_STRIPE_SIZE=
MAX_NVME_TCP_CMD_BYTES=
# The pool defaults the setup's assertions hold the stored conf to
# (common.DefaultStoreClusterSize, common.DefaultMirrorRegionSize) and the
# mirror's timers (common.DefaultLeaseMs, DefaultDeadlineMs,
# DefaultMarginMs, DefaultHoldMs): these say what a pause is made of; a
# pause is measured and logged, never gated.
DEFAULT_STORE_CLUSTER_SIZE=
DEFAULT_MIRROR_REGION_SIZE=
DEFAULT_LEASE_MS=
DEFAULT_DEADLINE_MS=
DEFAULT_MARGIN_MS=
DEFAULT_HOLD_MS=

# ---------------------------------------------------------------------------
# Constants: the lane (lanesuite.sh)
# ---------------------------------------------------------------------------

# lanesuite.sh's settings, read when it is sourced: the suite's name leads
# its run folder on the lane ($DNV_VM_DIR/go/e2e-<run>), its logs folder
# here (integtest/bin/lane/e2e-<run>), its nftables table (inet
# dnvlane_e2e) and its host NQNs (nqn.2026-12.io.dnv-lane:e2e:<host>).
LANE_PROG=e2e_test.sh
LANE_SUITE=e2e
# The agents' program in LS_BIN: the test build (dnvtest tag) by default,
# the product build for the case that runs on the product builds
# (node_builds).
LS_AGENT_BIN=dnv-agent-test
# A disk node agent's image file, in GiB (sparse; ls_dn_agent_start).
LS_DISK_GIB=2
# The seconds a stopped program gets before SIGKILL (lanesuite's default is
# 30): an agent ends its converge first.
LS_STOP_S=30
# shellcheck source=lanesuite.sh
. "$REPO_ROOT/integtest/lanesuite.sh"

# The lane's destination, the one value every role flag gives.
LANE_DEST=""
# The run folder on the lane (lanesuite.sh's LANE_DIR), set once the lane is
# initialised; each role's own folder is ls_dir <role>.
WORK=""
# host0's role helper on the lane (role_helper host0), for a command line
# that runs one of its verbs under ssh_host_watched.
HELPER=""

# ---------------------------------------------------------------------------
# Constants: ports (E2E9; e2e_integtest.md, Topology and parameters)
# ---------------------------------------------------------------------------
#
# Each role binds its own loopback address, so a port is the role's on that
# address alone; the numbers stay clear of every port the lane's own
# services and the build host use on any address (a wildcard listener there
# would collide), and of the other suites' (one suite at a time holds the
# lane anyway).
ETCD_CLIENT_PORT=16379
ETCD_PEER_PORT=16380
GW_PORT=29850
CDC_PORT=18020

# Disk node machine v, agent k (k = 0..DNS_PER_VM-1): gRPC 29900+k and
# NVMe/TCP listener 4300+k on the machine's address. Each agent needs its
# own listener port: the cut of one disk node's listener is the cut of that
# disk node alone (lanesuite.sh, Faults). MAX_DNS_PER_VM keeps the block
# below CN_GRPC_PORT.
DN_PORT_BASE=29900
DN_TRSVCID_BASE=4300
MAX_DNS_PER_VM=50

# One cn agent per controller node machine: its gRPC port and its
# host-facing listener, on the machine's own address.
CN_GRPC_PORT=29950
CN_TRSVCID=4420

# ---------------------------------------------------------------------------
# Constants: the shape of the run (E2E12)
# ---------------------------------------------------------------------------

# common.MaxSliceCntPerSp — the widest pool the gateway accepts; the default
# here because the point of this suite is to prove every operation at the
# ceiling.
SLICE_CNT_DEFAULT=32

# The most slices the react case builds: its pool has min(--slice-cnt,
# REACT_SLICE_CAP) of them (derive_params, sp_shape), and its strided writes
# need its pool's stripe unit to be REACT_STRIPE_SIZE, the cluster's own,
# which a pool keeps whole only while its product with the slice count is
# within common.MaxNvmeTcpCmdBytes; read_constants checks both.
REACT_SLICE_CAP=4
REACT_STRIPE_SIZE=1048576

# The extent size of the cluster, the disk nodes' unit of space and their
# stores' cluster size: 64 MiB, the smallest the gateway accepts. A side is
# a whole number of extents; the disk node's first extent holds its store's
# metadata and no side.
EXTENT_SIZE=67108864

# The pool's stripe unit, READ BACK from the pool its `sp create` stored
# (setup_create_sp), never sent: the pool takes its cluster's stored unit,
# CLUSTER_STRIPE, narrowed to the largest power of two whose product with
# its slice count is at most common.MaxNvmeTcpCmdBytes (model.FitStripe).
STRIPE_SIZE=0
CLUSTER_STRIPE=0
# The pool's store cluster size, read back the same way: the unit of a
# volume's allocation and of the controller node's zero-on-allocate.
STORE_CLUSTER=0

# The bytes per slice of TD_UNIT (derive_params): every stored stripe unit is
# a power of two at most this, so slice_cnt x TD_SLICE_BYTES is a whole
# number of every pool's slice_cnt x stripe unit, the unit CreateThinDevice
# sizes a volume in.
TD_SLICE_BYTES=1048576

# `sp create --init-ext-cnt`: extents per data group.
INIT_EXT_CNT=1

# `sp create --cntlr-cnt`: one primary and one standby, on two of the three
# controller nodes. The third deliberately carries none, so AR7 has
# somewhere to put a replacement.
CNTLR_CNT=2

# `sp create --slots`.
SLOTS=0,1

# event_threshold, in seconds: THREE SETS, ONE PER KIND OF CASE, and
# sp_thresholds picks between them before each pool is built (no RPC
# changes a threshold after CreateStoragePool).
#
# THE QUIET SET — smoke, ops and copy: no reaction of the worker's may fire
# during their builds and operations. leg exceeds side, as the gateway
# demands.
THR_QUIET_PRIMARY=1800
THR_QUIET_CNTLR=1800
THR_QUIET_SIDE=1800
THR_QUIET_LEG=3600
# THE REACTING SET — react (and the legs3 case): AR5, AR7 and AR8 must fire
# inside the case's bounds.
THR_REACT_PRIMARY=5
THR_REACT_CNTLR=20
THR_REACT_SIDE=20
THR_REACT_LEG=30
# THE CUTOFF SET — cutoff (and the many-pools case): the failover lands
# within seconds (the primary threshold is two of the cluster's
# cntlr_interval, read_constants'), nothing else reacts.
THR_CUT_PRIMARY=""
THR_CUT_CNTLR=1800
THR_CUT_SIDE=1800
THR_CUT_LEG=3600
# THE REBOOT SET — reboot alone: the primary threshold outlasts the restart
# of a killed controller node's processes, and nothing else reacts.
THR_REBOOT_PRIMARY=10
THR_REBOOT_CNTLR=1800
THR_REBOOT_SIDE=1800
THR_REBOOT_LEG=3600

# The argv strings, composed once (the cutoff set's by read_constants).
THR_QUIET="--thr-primary $THR_QUIET_PRIMARY --thr-cntlr $THR_QUIET_CNTLR"
THR_QUIET="$THR_QUIET --thr-side $THR_QUIET_SIDE --thr-leg $THR_QUIET_LEG"
THR_REACT="--thr-primary $THR_REACT_PRIMARY --thr-cntlr $THR_REACT_CNTLR"
THR_REACT="$THR_REACT --thr-side $THR_REACT_SIDE --thr-leg $THR_REACT_LEG"
THR_REBOOT="--thr-primary $THR_REBOOT_PRIMARY --thr-cntlr $THR_REBOOT_CNTLR"
THR_REBOOT="$THR_REBOOT --thr-side $THR_REBOOT_SIDE --thr-leg $THR_REBOOT_LEG"
THR_CUT=""
THR_CUT_SHOW="--thr-primary <2 x common.DefaultHealthCheckInterval>"
THR_CUT_SHOW="$THR_CUT_SHOW --thr-cntlr $THR_CUT_CNTLR"
THR_CUT_SHOW="$THR_CUT_SHOW --thr-side $THR_CUT_SIDE --thr-leg $THR_CUT_LEG"

# The ACTIVE set: what the pool being built carries (sp_thresholds is the
# only writer; the quiet set until main chooses).
THR_SET=quiet
THR_PRIMARY=$THR_QUIET_PRIMARY
THR_CNTLR=$THR_QUIET_CNTLR
THR_SIDE=$THR_QUIET_SIDE
THR_LEG=$THR_QUIET_LEG
THR=$THR_QUIET

# dnv-worker's vote loop.
VOTE_INTERVAL=2
VOTE_GRACE=6
# The leave grace must exceed the vote interval plus the etcd operation
# timeout, 10 s (dnv-worker.md CM3).
VOTE_LEAVE_GRACE=13

# The roles the one worker carries (start_worker).
WORKER_ROLES="dn cn sp"

# A disk node agent's image file (E2E5): sparse, its size LS_DISK_GIB GiB.
# The disk node's store takes it whole: its first extent holds the store's
# metadata, the rest are its extents, and a fresh store hands out its
# extents from the second on, so the first side a disk node gets lies at
# byte EXTENT_SIZE of its image file.
BACKING_SIZE="${LS_DISK_GIB}G"

# The planted pattern (setup step 11; E2E5): DN_PAT_BYTES of random bytes
# that preflight_driver makes once per run and setup writes into every fresh
# image file before its agent starts, at the head and at the tail of the
# extent where the disk node's first side will lie. Step 11 reads both back
# through the side lvols (dnvtest_read_raw): the head no longer holds it (the
# mirror's superblock area is written), a data side's tail still does (no
# side is zeroed: only the store's metadata region, the mirror's superblock
# area and the first MiB of the mirror's data area, which the mirror's create
# zeroes, are). 16 blocks, one dnvtest_read_raw.
DN_PAT_LOCAL="$BIN_DIR/e2e-dn-pattern"
DN_PAT_BYTES=65536
DN_PAT_SHA=""
DN_PAT_HEAD_OFF=$EXTENT_SIZE
DN_PAT_TAIL_OFF=$((2 * EXTENT_SIZE - DN_PAT_BYTES))

# Space guard (E2E5), asserted after every case: allocated bytes of one
# image file, and allocated bytes of everything the run holds on the lane.
# RUN_CAP_BYTES is derived in derive_params.
DN_CAP_BYTES=$((256 << 20))
RUN_CAP_BYTES=0

# The cluster and pool every case works in.
CLUSTER=e2e
SP=sp0

# common.NqnPrefix — the prefix of every NQN the tree mints (a leg
# subsystem `:5:`, a cntlr host `:6:`, a clone source host `:7:`, a
# transfer `:4:`; derived names in lib.sh).
NQN_PREFIX=nqn.2024-01.io.dnv

# The prefix of every subsystem THIS SUITE creates with `ss create --nqn`:
# a suite choice outside the dnv namespace, which CreateSubsystem refuses.
NQN_IT=nqn.2024-01.io.dnv-it:e2e

# Fixed v4 uuids for the namespaces the suite creates (`ns create --uuid`):
# host0 resolves its device as /dev/disk/by-id/nvme-uuid.<uuid>.
UUID1=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c01
UUID2=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c02

# Polling budgets, in seconds; every one bounds a wait_until, none is a
# sleep, and every bound on a failover or a copy is an "eventually" bound
# (a pause is measured and logged as pause_s, never gated).
WAIT_SHORT=15          # a process to answer at all
WAIT_CP_READY=60       # the four control-plane daemons to serve
WAIT_AGENT=60          # `dn create`/`cn create` to stop failing while an
                       # agent starts
WAIT_BUILD=900         # a pool's whole stack from nothing on one controller
                       # node, and its sides from nothing on the disk nodes:
                       # one lane's reactors share 8 vCPUs with the build host
WAIT_PROVISION=600     # an incremental convergence on what already exists
WAIT_DELETE=900        # `sp delete` to drain to NOT_FOUND
WAIT_REACT=120         # an automatic reaction to land after its threshold
WAIT_HOST=60           # a host's device or ANA state to appear, and the
                       # per-command watchdog of ssh_host_watched

# How many complete builds setup's stage 07 waits out before it calls the
# pool non-convergent (a COUNT, not a budget).
SETUP_STACK_ROUNDS=3

CASES=(smoke ops copy react cutoff)

# The opt-in cases: each runs only when --only names it.
OPTIN_CASES=(many upgrade soak reboot legs3)

# The most pools the many-pools case builds on the lane: 8 of a lane's
# controller node, with every reactor of the lane busy-polling (more pools
# are a lane limit of the suite's test plan).
LANE_POOL_CNT_MAX=8

# The builds the nodes of the case now running start with (node_builds):
# product for the smoke case (the suite's run on the product dnv_tgt and the
# product dnv-agent), test for every other.
NODE_BUILD="test"

# The cases this run will actually execute, in CASES order with --only applied.
RUN_CASES=()

# ---------------------------------------------------------------------------
# Mutable state
# ---------------------------------------------------------------------------

# Roles, from argv (E2E1). In lane mode every one of them is the lane's
# destination; CP_IP, CN_IP[v], DN_IP[v] and HOST_IP[h] are the roles'
# addresses on it, which the processes bind and the records name. Index v is
# the role cn<v>/dn<v>/host<v>.
CP=""
CP_IP=""
CN=()
CN_IP=()
DN=()
DN_IP=()
HOST=()
HOST_IP=()

# Parsed parameters and the numbers derived from them (derive_params).
# GRP_CNT is not called GROUPS: bash's own GROUPS ignores assignments.
LANE_MODE=0
SLICE_CNT=$SLICE_CNT_DEFAULT
LEGS_OPT=""
LEGS=0
DNS_PER_VM_OPT=""
GRP_CNT=0
DNS_PER_VM=0
DNS_PER_VM_BOUND=0
DN_TOTAL=0
TD_UNIT=0
CN_CNT=0
DN_VM_CNT=0
SP_ZERO_BYTES=0
RUN_SLACK_BYTES=0
DN_LOG_BYTES=0

# The two shape sets derive_params works out: the run's, at --slice-cnt, and
# react's, at min(--slice-cnt, REACT_SLICE_CAP); sp_shape copies one into
# SLICE_CNT, GRP_CNT, SP_ZERO_BYTES, RUN_CAP_BYTES and TD_UNIT.
RUN_SLICE_CNT=0
RUN_GRP_CNT=0
RUN_SP_ZERO_BYTES=0
RUN_SHAPE_CAP_BYTES=0
RUN_TD_UNIT=0
REACT_SLICE_CNT=0
REACT_GRP_CNT=0
REACT_SP_ZERO_BYTES=0
REACT_RUN_CAP_BYTES=0
REACT_TD_UNIT=0
MANY_RUN_CAP_BYTES=0
MANY_DNS_PER_VM=0
SOAK_RUN_CAP_BYTES=0
SOAK_DNS_PER_VM=0

JQ=jq
# DISC_NQN is the well-known discovery NQN, the SUBNQN of the cdc's record of
# itself that opens every discovery log (cdc.md DS12).
DISC_NQN=nqn.2014-08.org.nvmexpress.discovery
ONLY=""
CLEANUP_ONLY=0
SLICE_CNT_SET=0
# --keep-logs DIR, a directory on the driver (keep_logs). LOGS_CASE names the
# case whose logs the roles hold now.
KEEP_LOGS=""
FSYNC_WRITER_OPT=""
LOGS_CASE=setup
CASE=setup
TRACE=it-setup
STAGE="(startup)"
SETUP_DONE=0
QUIET=0

# Raised by the cleanup between cases when a node did not stop cleanly
# (cleanup_all), read by the exit handler.
CLEANUP_DIRTY=0

# --timeout on every dnvctl call (dnvctl's own default is 10 s, too short
# for the widest create); a single call that needs more gets it from
# ctl_timeout.
CTL_TIMEOUT_DEFAULT=30
CTL_TIMEOUT=$CTL_TIMEOUT_DEFAULT

# The three results of the last dnvctl call (ctl_exec), globals so that
# ctl_ok/ctl_fail run in the PARENT shell.
CTL_RC=""
CTL_OUT=""
CTL_ERR=""

# Cluster identity, read back from `cluster get` at setup: every name the
# suite computes is formatted from it.
CLUSTER_ID=""

# The control-plane processes this suite started, by name (etcd, gateway,
# worker, cdc): 1 while it runs (start_cp_daemons, stop_cp_daemons).
declare -A RUNNING=()

# FRAME separates the sections ctl_exec brings back in one ssh.
FRAME=@@e2e-frame@@

# ---------------------------------------------------------------------------
# The parts (integtest/e2e/)
# ---------------------------------------------------------------------------
#
# This driver holds the header's rules, the constants and the state above,
# the command line, the case order (run_case and the space guard's run
# summary) and main. The rest of the suite is in the parts it sources here,
# in this order, before main runs:
#
#   lib.sh     the helpers more than one part calls: logging and failure,
#              running commands on the lane's roles, polling, the dnvctl
#              driver, derived names, host0's paths and IO, host1's calls,
#              and the readers, predicates and waits on the pool, its stack
#              and the hosts' paths
#   setup.sh   the role helpers, the programs, the control plane and the
#              nodes, preflight, cleanup, the crash scan, diagnostics,
#              setup steps 1-12 and the ending every case shares
#   smoke.sh, ops.sh, copy.sh, react.sh, cutoff.sh, many.sh, upgrade.sh,
#   reboot.sh, soak.sh, legs3.sh
#              one case each: its state, its steps and the functions only
#              that case calls
#
# A part defines functions and sets the globals of its sections, and runs
# nothing else. "Above" and "below" in the parts' comments follow the order
# of this list.
# shellcheck source=e2e/lib.sh
. "$REPO_ROOT/integtest/e2e/lib.sh"
# shellcheck source=e2e/setup.sh
. "$REPO_ROOT/integtest/e2e/setup.sh"
# shellcheck source=e2e/smoke.sh
. "$REPO_ROOT/integtest/e2e/smoke.sh"
# shellcheck source=e2e/ops.sh
. "$REPO_ROOT/integtest/e2e/ops.sh"
# shellcheck source=e2e/copy.sh
. "$REPO_ROOT/integtest/e2e/copy.sh"
# shellcheck source=e2e/react.sh
. "$REPO_ROOT/integtest/e2e/react.sh"
# shellcheck source=e2e/cutoff.sh
. "$REPO_ROOT/integtest/e2e/cutoff.sh"
# shellcheck source=e2e/many.sh
. "$REPO_ROOT/integtest/e2e/many.sh"
# shellcheck source=e2e/upgrade.sh
. "$REPO_ROOT/integtest/e2e/upgrade.sh"
# shellcheck source=e2e/reboot.sh
. "$REPO_ROOT/integtest/e2e/reboot.sh"
# shellcheck source=e2e/soak.sh
. "$REPO_ROOT/integtest/e2e/soak.sh"
# shellcheck source=e2e/legs3.sh
. "$REPO_ROOT/integtest/e2e/legs3.sh"

# ---------------------------------------------------------------------------
# Command line (E2E1; e2e_integtest.md, Topology and parameters)
# ---------------------------------------------------------------------------

usage() {
	cat >&2 <<EOF
usage: bash integtest/e2e_test.sh --lane [--only <case>] [--cleanup-only]
           [--slice-cnt N] [--legs N] [--dns-per-vm N]
           [--keep-logs DIR] [--pool-cnt N] [--soak-hours H]
           [--fsync-writer fsync|dsync]
           --cp L --cn L … --dn L … --host L --host L

The suite runs on the lane alone (--lane): L is the lane's ssh destination,
a host of the ssh configuration or user@host, and every role flag names it.
Each role is a set of processes there, on a loopback address of its own.

roles (repeatable flags; nothing is positional):
  --cp    exactly 1     etcd + dnv-gateway + dnv-worker + dnv-cdc (cp0)
  --cn    3             one controller node each: its dnv_tgt and one
                        \`dnv-agent cn\` (cn0..cn2); $CNTLR_CNT carry the
                        pool's cntlrs and the third none, where AR7 lands
  --dn    2 to 4        one disk node machine each: its dnv_tgt and
                        \$DNS_PER_VM \`dnv-agent dn\` on image files (dn0..)
  --host  exactly 2     host0, the lane's kernel NVMe/TCP host, reached
                        through the cdc; host1, an SPDK host process

parameters:
  --slice-cnt N       slices per pool (default $SLICE_CNT_DEFAULT =
                      common.MaxSliceCntPerSp; 1..$SLICE_CNT_DEFAULT); the
                      react case builds at most $REACT_SLICE_CAP
  --legs N            legs of every group's mirror, 1 to 3 (default
                      common.DefaultLegCntPerGrp)
  --dns-per-vm N      disk node agents per disk node machine; the default is
                      the placement bound floor(min(legs, d) x (2 x
                      slice_cnt + 2) / d) + 1 over the V --dn machines, for
                      d = V - legs + 1, as every leg of a pool takes a disk
                      node of its own (E2E3). Below it warns.
  --only <case>       run one case: ${CASES[*]}; or one opt-in case,
                      which no default run includes: ${OPTIN_CASES[*]};
                      legs3 needs --legs 3, four --dn and --slice-cnt 1
  --pool-cnt N        the many case's pools, setup's included (1..$LANE_POOL_CNT_MAX
                      on the lane); that case alone takes it, at one slice
  --fsync-writer W    that step's writer, fsync or dsync; only --only react
  --soak-hours H      the soak case's length in hours (at least 0.5); that
                      case alone takes it, at one slice
  --cleanup-only      sweep what an earlier run of the suite left on the
                      lane, give the hugepage pool back, and stop
  --keep-logs DIR     copy every role's logs of each case into
                      DIR/<case>/<role>/ on the driver, for
                      integtest/round_counts.sh (off by default)

No other suite may hold the lane while this one runs (the lane's lock).
EOF
	exit 2
}

# parse_args takes `--flag value` and `--flag=value` for every flag; anything
# else, including any positional word, is a usage error.
parse_args() {
	local a v
	while [ $# -gt 0 ]; do
		a=$1
		case "$a" in
		--lane)
			LANE_MODE=1
			shift
			continue
			;;
		--cleanup-only)
			CLEANUP_ONLY=1
			shift
			continue
			;;
		-h | --help) usage ;;
		--*=*)
			v=${a#*=}
			a=${a%%=*}
			shift
			;;
		--*)
			[ $# -ge 2 ] || usage
			v=$2
			shift 2
			;;
		*) usage ;;
		esac
		case "$a" in
		--cp)
			# Exactly one control plane.
			[ -z "$CP" ] || usage
			CP=$v
			;;
		--cn) CN+=("$v") ;;
		--dn) DN+=("$v") ;;
		--host) HOST+=("$v") ;;
		--only) ONLY=$v ;;
		--slice-cnt)
			SLICE_CNT=$v
			SLICE_CNT_SET=1
			;;
		--legs) LEGS_OPT=$v ;;
		--dns-per-vm) DNS_PER_VM_OPT=$v ;;
		--keep-logs) KEEP_LOGS=$v ;;
		--soak-hours) SOAK_HOURS=$v ;;
		--pool-cnt) MANY_POOL_CNT=$v ;;
		--fsync-writer) FSYNC_WRITER_OPT=$v ;;
		*) usage ;;
		esac
	done

	# The lane mode is the suite's only mode: every SPDK program, and every
	# node with it, runs on the lane alone.
	[ "$LANE_MODE" -eq 1 ] || {
		log "e2e_test.sh runs on the lane alone: give --lane, and the lane's" \
			"ssh destination as every role flag"
		usage
	}

	if [ "$ONLY" = many ]; then
		{ [ "$SLICE_CNT_SET" -eq 0 ] || [ "$SLICE_CNT" = 1 ]; } || usage
		SLICE_CNT=1
		[ -n "${MANY_POOL_CNT:-}" ] || MANY_POOL_CNT=$LANE_POOL_CNT_MAX
		case "$MANY_POOL_CNT" in
		'' | *[!0-9]*) usage ;;
		esac
		{ [ "$MANY_POOL_CNT" -ge 1 ] &&
			[ "$MANY_POOL_CNT" -le "$LANE_POOL_CNT_MAX" ]; } || usage
	elif [ -n "${MANY_POOL_CNT:-}" ]; then
		usage
	fi
	if [ "$ONLY" = soak ]; then
		{ [ "$SLICE_CNT_SET" -eq 0 ] || [ "$SLICE_CNT" = 1 ]; } || usage
		SLICE_CNT=1
		[ -n "${SOAK_HOURS:-}" ] || SOAK_HOURS=${SOAK_HOURS_DEFAULT:-6}
		case "$SOAK_HOURS" in
		'' | *[!0-9.]* | .* | *. | *.*.*) usage ;;
		esac
		SOAK_SECS=$(awk -v h="$SOAK_HOURS" 'BEGIN { printf "%d", h * 3600 }')
		[ "$SOAK_SECS" -ge 1800 ] || usage
	elif [ -n "${SOAK_HOURS:-}" ]; then
		usage
	fi
	if [ -n "$FSYNC_WRITER_OPT" ]; then
		[ "$ONLY" = react ] || usage
		case "$FSYNC_WRITER_OPT" in
		fsync | dsync) FSYNC_WRITER=$FSYNC_WRITER_OPT ;;
		*) usage ;;
		esac
	fi

	if [ -n "$LEGS_OPT" ]; then
		case "$LEGS_OPT" in
		1 | 2 | 3) ;;
		*) usage ;;
		esac
	fi

	case "$SLICE_CNT" in
	'' | *[!0-9]*) usage ;;
	esac
	{ [ "$SLICE_CNT" -ge 1 ] && [ "$SLICE_CNT" -le "$SLICE_CNT_DEFAULT" ]; } || usage

	if [ -n "$DNS_PER_VM_OPT" ]; then
		case "$DNS_PER_VM_OPT" in
		'' | *[!0-9]*) usage ;;
		esac
		[ "$DNS_PER_VM_OPT" -ge 1 ] || usage
	fi

	if [ -n "$KEEP_LOGS" ]; then
		if ! mkdir -p -- "$KEEP_LOGS" || ! KEEP_LOGS=$(cd -- "$KEEP_LOGS" && pwd); then
			die "--keep-logs: cannot make the directory '$KEEP_LOGS'"
		fi
	fi

	[ -n "$CP" ] || usage
	CN_CNT=${#CN[@]}
	DN_VM_CNT=${#DN[@]}
	# The lane's roles: three controller nodes, two to four disk node
	# machines (lanesuite.sh's dn0-dn3; dn2 and dn3 take the cores the lane
	# leaves to the agents), two hosts.
	[ "$CN_CNT" -eq 3 ] || usage
	{ [ "$DN_VM_CNT" -ge 2 ] && [ "$DN_VM_CNT" -le 4 ]; } || usage
	[ "${#HOST[@]}" -eq 2 ] || usage

	# Every role flag names the lane: the destination is never an address a
	# process binds, and every role has its own address on the lane.
	LANE_DEST=$CP
	local t
	for t in "${CN[@]}" "${DN[@]}" "${HOST[@]}"; do
		[ "$t" = "$LANE_DEST" ] ||
			die "in lane mode every role flag names the lane: --cp $LANE_DEST," \
				"but a role flag gives '$t'"
	done
	case "$LANE_DEST" in
	'' | -* | *[[:space:]]* | *@) usage ;;
	esac

	if [ -n "$ONLY" ]; then
		local known=0 name
		for name in "${CASES[@]}" "${OPTIN_CASES[@]}"; do
			[ "$name" = "$ONLY" ] && known=1
		done
		[ "$known" -eq 1 ] || usage
	fi
}

# lane_roles fills the roles' addresses from lanesuite.sh's table.
lane_roles() {
	local i
	CP_IP=${LS_ADDR[cp0]}
	CN_IP=()
	for i in "${!CN[@]}"; do CN_IP[i]=${LS_ADDR[cn$i]}; done
	DN_IP=()
	for i in "${!DN[@]}"; do DN_IP[i]=${LS_ADDR[dn$i]}; done
	HOST_IP=()
	for i in "${!HOST[@]}"; do HOST_IP[i]=${LS_ADDR[host$i]}; done
}

# react_dns_per_vm <dn machines> prints the disk node agents per machine
# that react step 10 needs, or 0 in a run that does not hold the react case,
# with one leg, or on no more machines than a group has legs (e2e_integtest.md,
# The cases, react): an enabled side-less disk node on a machine none of the
# group's legs uses, for its migration's destination.
react_dns_per_vm() { # <dn machines>
	local v=$1 occ
	if { [ -n "$ONLY" ] && [ "$ONLY" != react ]; } || [ "$LEGS" -le 1 ] ||
		[ "$v" -le "$LEGS" ]; then
		echo 0
		return 0
	fi
	occ=$((LEGS * (REACT_GRP_CNT + 1) + REACT_GRP_CNT + 1))
	echo $(((occ - LEGS) / (v - LEGS) + 1))
}

# derive_params computes every number the rest of the suite uses from the
# parsed parameters and the Go constants (read_constants runs first, for
# LEGS' default).
derive_params() {
	LEGS=${LEGS_OPT:-$DEFAULT_LEG_CNT_PER_GRP}
	[ "$LEGS" -ge 1 ] && [ "$LEGS" -le "$MAX_LEG_CNT_PER_GRP" ] ||
		die "--legs $LEGS: a group's mirror has 1 to common.MaxLegCntPerGrp" \
			"($MAX_LEG_CNT_PER_GRP) legs"
	# Two groups per slice at the create — the metadata group (concat member
	# 0) and one data group.
	GRP_CNT=$((2 * SLICE_CNT))
	REACT_SLICE_CNT=$((SLICE_CNT < REACT_SLICE_CAP ? SLICE_CNT : REACT_SLICE_CAP))
	REACT_GRP_CNT=$((2 * REACT_SLICE_CNT))

	# Every leg of a pool lands on a DISTINCT disk node: the create's black
	# list grows with every pick (architecture.md, Per-operation allocation),
	# and a scan returns at most one disk node per LOCATION, a machine's role
	# name here (E2E4), so a group's legs come from LEGS different machines.
	# The least N agents per machine that leaves the ops case's step 8 LEGS
	# machines with a side-less disk node after its two grows is
	# floor(CAP x (GRP_CNT + 2) / divisor) + 1, divisor = V - LEGS + 1 and
	# CAP = min(LEGS, divisor): a group's LEGS sides go to LEGS machines, so
	# any m machines receive at most min(LEGS, m) sides of each group, and
	# divisor machines fill only once they hold divisor x N sides.
	local divisor=$((DN_VM_CNT - LEGS + 1))
	local cap=$LEGS react_bound ops_bound
	[ "$divisor" -ge "$LEGS" ] || cap=$divisor
	DNS_PER_VM_BOUND=$((cap * (GRP_CNT + 2) / divisor + 1))
	ops_bound=$DNS_PER_VM_BOUND
	react_bound=$(react_dns_per_vm "$DN_VM_CNT")
	[ "$react_bound" -le "$DNS_PER_VM_BOUND" ] || DNS_PER_VM_BOUND=$react_bound
	if [ -n "$DNS_PER_VM_OPT" ]; then
		DNS_PER_VM=$DNS_PER_VM_OPT
		if [ "$DNS_PER_VM" -lt "$ops_bound" ]; then
			log "WARNING: --dns-per-vm $DNS_PER_VM is below the placement" \
				"bound $ops_bound for $DN_VM_CNT disk node machines, $SLICE_CNT" \
				"slices and $LEGS leg(s): the create may refuse, and the ops," \
				"copy and react cases' steps that need a side-less disk node die"
		elif [ "$DNS_PER_VM" -lt "$DNS_PER_VM_BOUND" ]; then
			log "WARNING: --dns-per-vm $DNS_PER_VM is below react step 10's" \
				"count $DNS_PER_VM_BOUND"
		fi
	else
		DNS_PER_VM=$DNS_PER_VM_BOUND
	fi
	# The many-pools case: each pool takes LEGS disk nodes of each of its two
	# groups, one extent each; a disk node holds many sides of different
	# pools, so the count is what the extents need, a third more than the
	# average, never below the bound.
	if [ "$ONLY" = many ]; then
		local per_dn=$(((LS_DISK_GIB << 30) / EXTENT_SIZE - 1))
		local need=$((LEGS * MANY_POOL_CNT * 2 * 4))
		local per=$((3 * DN_VM_CNT * per_dn))
		MANY_DNS_PER_VM=$(((need + per - 1) / per))
		[ "$MANY_DNS_PER_VM" -ge "$DNS_PER_VM_BOUND" ] ||
			MANY_DNS_PER_VM=$DNS_PER_VM_BOUND
		[ -n "$DNS_PER_VM_OPT" ] || DNS_PER_VM=$MANY_DNS_PER_VM
	fi
	if [ "$ONLY" = soak ]; then
		local wide=$((2 * ${SOAK_WIDE_SLICES:-8} / DN_VM_CNT + 1))
		SOAK_DNS_PER_VM=$DNS_PER_VM_BOUND
		[ "$wide" -le "$SOAK_DNS_PER_VM" ] || SOAK_DNS_PER_VM=$wide
		[ -n "$DNS_PER_VM_OPT" ] || DNS_PER_VM=$SOAK_DNS_PER_VM
	fi
	[ "$DNS_PER_VM" -le "$MAX_DNS_PER_VM" ] ||
		die "$DNS_PER_VM disk node agents per machine exceeds MAX_DNS_PER_VM" \
			"($MAX_DNS_PER_VM): use fewer slices, or more --dn machines (up to 4)"
	DN_TOTAL=$((DN_VM_CNT * DNS_PER_VM))

	# The space guard's run cap. What the create's sides cost the image files
	# however sparse they started: a metadata side as much as its extent
	# (the controller node's store create writes zeros over its metadata
	# region), a data side its mirror's superblock area (a MiB at most) and
	# the first MiB of its mirror's data area, which the mirror's create
	# zeroes: 2 MiB, on every leg; plus the planted pattern of every image
	# file. RUN_SLACK_BYTES is everything else the run holds on the lane: the
	# control plane's etcd and logs, every agent's log and local store, the
	# disk nodes' store metadata, the programs, host0's patterns, the sides a
	# case adds after the create and every byte written into a data region:
	# 4 GiB, and DN_LOG_BYTES for each disk node agent's log. A disk node
	# agent logs every listing of its machine's dnv_tgt with its answer
	# (debug, the suite's level), which names the objects of every agent of
	# the machine, so its log of a case grows with DNS_PER_VM: 4 MiB per
	# agent of its machine, at least 16 MiB (about 87 MB measured in a
	# 15-minute case at 34 a machine).
	SP_ZERO_BYTES=$((LEGS * SLICE_CNT * (EXTENT_SIZE + (2 << 20))))
	DN_LOG_BYTES=$((DNS_PER_VM * (4 << 20)))
	[ "$DN_LOG_BYTES" -ge $((16 << 20)) ] || DN_LOG_BYTES=$((16 << 20))
	RUN_SLACK_BYTES=$(((4 << 30) + DN_TOTAL * DN_LOG_BYTES))
	RUN_CAP_BYTES=$((SP_ZERO_BYTES + DN_TOTAL * 2 * DN_PAT_BYTES + RUN_SLACK_BYTES))
	if [ "$ONLY" = many ]; then
		MANY_RUN_CAP_BYTES=$((MANY_POOL_CNT * (SP_ZERO_BYTES + (512 << 20)) + DN_TOTAL * 2 * DN_PAT_BYTES + RUN_SLACK_BYTES))
	fi
	if [ "$ONLY" = soak ]; then
		SOAK_RUN_CAP_BYTES=$((SP_ZERO_BYTES + ${SOAK_WIDE_SLICES:-8} * (EXTENT_SIZE + (2 << 20)) + (SOAK_SECS / 3600 + 1) * (3 << 30) + DN_TOTAL * 2 * DN_PAT_BYTES + RUN_SLACK_BYTES))
	fi

	# A volume's size must be a positive multiple of slice_cnt x stripe unit;
	# every `td create --size` here is a multiple of TD_UNIT, which is a
	# whole number of it whatever unit the pool stores.
	TD_UNIT=$((SLICE_CNT * TD_SLICE_BYTES))

	RUN_SLICE_CNT=$SLICE_CNT
	RUN_GRP_CNT=$GRP_CNT
	RUN_SP_ZERO_BYTES=$SP_ZERO_BYTES
	RUN_SHAPE_CAP_BYTES=$RUN_CAP_BYTES
	RUN_TD_UNIT=$TD_UNIT
	REACT_SP_ZERO_BYTES=$((LEGS * REACT_SLICE_CNT * (EXTENT_SIZE + (2 << 20))))
	REACT_RUN_CAP_BYTES=$((REACT_SP_ZERO_BYTES + DN_TOTAL * 2 * DN_PAT_BYTES + RUN_SLACK_BYTES))
	REACT_TD_UNIT=$((REACT_SLICE_CNT * TD_SLICE_BYTES))
}

# ---------------------------------------------------------------------------
# The space guard's run summary (E2E5)
# ---------------------------------------------------------------------------
#
# case_space_guard (the ending, setup.sh) asserts the caps; this is a
# separate, read-only reading taken again after each case, for the run
# summary. It asserts nothing.

SPACE_CASE_ROWS=()
SPACE_RUN_MAX_TOTAL=0
SPACE_RUN_MAX_BACKING=0

space_note_case() { # <case name>
	local name=$1 total worst row
	read_lane_space
	total=$SPACE_WORK
	worst=$SPACE_IMG_MAX
	[ "$total" -le "$SPACE_RUN_MAX_TOTAL" ] || SPACE_RUN_MAX_TOTAL=$total
	[ "$worst" -le "$SPACE_RUN_MAX_BACKING" ] || SPACE_RUN_MAX_BACKING=$worst
	row=$(printf '  %-8s allocated %14s bytes on the lane, largest image file %11s bytes, run cap %s' \
		"$name" "$total" "$worst" "$RUN_CAP_BYTES")
	SPACE_CASE_ROWS+=("$row")
	log "  space after $name: $total bytes in the run folder, largest image" \
		"file $worst bytes"
}

space_summary() {
	local row
	log ""
	log "=== space summary (E2E5), measured after each case's teardown"
	if [ "${#SPACE_CASE_ROWS[@]}" -eq 0 ]; then
		log "  (no case completed, so nothing was measured)"
		return 0
	fi
	for row in "${SPACE_CASE_ROWS[@]}"; do
		log "$row"
	done
	log "  peak:    $SPACE_RUN_MAX_TOTAL bytes in the run folder (cap" \
		"$RUN_SHAPE_CAP_BYTES at the run's shape), largest image file" \
		"$SPACE_RUN_MAX_BACKING bytes (cap $DN_CAP_BYTES per file)"
}

# run_case is the case itself, then the space reading of what it left
# behind, then the crash scan of its logs, before the cleanup between cases
# moves them.
run_case() { # <case name>
	LOGS_CASE=$1
	"case_$1"
	space_note_case "$1"
	panic_scan
}

# ---------------------------------------------------------------------------
# main (E2E1, E2E6, E2E11; setup step 1)
# ---------------------------------------------------------------------------
#
# The order:
#
#   parse_args -> [--cleanup-only: ls_cleanup_only, stop]
#     -> preflight_driver (the tools, the programs built for the lane, the
#        Go constants, derive_params) -> log_topology
#     -> the lane taken and prepared (preflight_lane: lanesuite's ls_setup,
#        which sweeps what an earlier run of the suite left: setup step 1)
#     -> the run list -> the lane's preflight (preflight_guests)
#     -> setup, for the first case of the run list, whichever it is
#     -> the case loop, setup_between_cases before every case but the first
#     -> run_summary
#
# The exit handler (e2e_on_exit) takes the diagnostics of a failure, then
# hands over to lanesuite's, which stops every process of the suite,
# disconnects its kernel controllers, deletes its nftables table, gives the
# hugepage pool back, fetches the logs and checks that nothing is left.
# ---------------------------------------------------------------------------

log_topology() {
	local v last
	log ""
	log "=== integtest/e2e_test.sh (lane mode, the lane: $LANE_DEST)"
	log "  shape:     slice_cnt $RUN_SLICE_CNT, legs/group $LEGS," \
		"groups $RUN_GRP_CNT (metadata + data per slice),"
	log "             sides $((RUN_GRP_CNT * LEGS)), cntlrs $CNTLR_CNT," \
		"cntlid slots $SLOTS"
	log "             react: slice_cnt $REACT_SLICE_CNT, at most" \
		"REACT_SLICE_CAP $REACT_SLICE_CAP"
	log "  thresholds: smoke/ops/copy  $THR_QUIET"
	log "              react           $THR_REACT"
	log "              cutoff, many    $THR_CUT_SHOW"
	log "              reboot          $THR_REBOOT"
	log "  placement: $DNS_PER_VM disk node agent(s) per machine (E2E3 bound" \
		"$DNS_PER_VM_BOUND), $DN_TOTAL disk nodes on $DN_VM_CNT machine(s)"
	log "  sizes:     extent $EXTENT_SIZE, stripe the cluster's narrowed to" \
		"the slice count (read back at sp create), td unit $RUN_TD_UNIT," \
		"image file $BACKING_SIZE per disk node; run cap $RUN_SHAPE_CAP_BYTES bytes"
	log "  builds:    the smoke case's nodes the product dnv_tgt and" \
		"dnv-agent, every other case's the test builds; host1 the test" \
		"dnv_tgt"
	log "  cases:     ${ONLY:-${CASES[*]}}"
	if [ "$ONLY" = many ]; then
		log "  many:      $MANY_POOL_CNT one-slice pools, setup's included," \
			"run cap $MANY_RUN_CAP_BYTES bytes"
	fi
	log "  cp0:       $CP_IP  etcd $ETCD_CLIENT_PORT/$ETCD_PEER_PORT," \
		"gateway $GW_PORT, cdc $CDC_PORT (as the ssh user)"
	for v in "${!CN[@]}"; do
		log "  cn$v:       ${CN_IP[$v]}  gRPC $CN_GRPC_PORT, NVMe/TCP" \
			"$CN_TRSVCID, dnv_tgt -m ${LS_MASK[cn$v]} -s ${LS_MEM[cn$v]}"
	done
	last=$((DNS_PER_VM - 1))
	for v in "${!DN[@]}"; do
		log "  dn$v:       ${DN_IP[$v]}  location $(dn_location "$v")," \
			"gRPC $(dn_grpc_port 0)..$(dn_grpc_port "$last"), NVMe/TCP" \
			"$(dn_trsvcid 0)..$(dn_trsvcid "$last"), dnv_tgt -m" \
			"${LS_MASK[dn$v]} -s ${LS_MEM[dn$v]}"
	done
	log "  host0:     ${HOST_IP[0]}  the lane's kernel NVMe/TCP host, as" \
		"$(ls_host_nqn host0)"
	log "  host1:     ${HOST_IP[1]}  an SPDK host process (test dnv_tgt -m" \
		"${LS_MASK[host1]} -s ${LS_MEM[host1]}), as $(ls_host_nqn host1)"
	log "  folders:   $LANE_DIR/<role> on the lane; logs into $LANE_LOCAL"
}

# run_summary prints the space totals and the shape they belong to; it
# asserts nothing.
run_summary() { # <the case names that ran, as one word list>
	STAGE="run summary"
	log ""
	log "=== run summary"
	log "  shape:   slice_cnt $RUN_SLICE_CNT, legs $LEGS, $RUN_GRP_CNT groups," \
		"$((RUN_GRP_CNT * LEGS)) sides on $DN_TOTAL disk nodes, $CNTLR_CNT cntlrs"
	log "  cases:   ${1:-(none)}"
	log "  elapsed: $((SECONDS / 60))m $((SECONDS % 60))s"
	space_summary
}

main() {
	# A usage error exits 2 before anything touches the lane.
	parse_args "$@"
	lane_roles

	if [ "$CLEANUP_ONLY" -eq 1 ]; then
		log ""
		log "=== --cleanup-only: what an earlier run of the suite left on the" \
			"lane, then stop"
		# ls_cleanup_only takes the lane, sweeps the suite's processes, kernel
		# controllers, nftables table and run folders; its exit handler gives
		# the pool back and checks the residue.
		ls_cleanup_only "$LANE_DEST"
		define_die
		e2e_cleanup_only_host
		return 0
	fi

	# The driver: the tools, jq, the Go constants (LEGS' default with them),
	# the programs for the lane and the planted pattern.
	preflight_driver
	derive_params
	ls_init "$LANE_DEST"
	define_die
	# WORK is the run folder on the lane: a case's scratch file under it
	# lives as long as the run and is removed by the release.
	WORK=$LANE_DIR
	HELPER=$(role_helper host0)
	trap e2e_on_exit EXIT
	trap 'exit 143' TERM
	trap 'exit 130' INT
	trap 'trap "" HUP; exit 129' HUP
	log_topology
	build_lane_programs

	local name i ran=""
	RUN_CASES=()
	if [ -n "$ONLY" ]; then
		RUN_CASES=("$ONLY")
	else
		RUN_CASES=("${CASES[@]}")
	fi
	[ "${#RUN_CASES[@]}" -ge 1 ] || die "no case to run"

	# Setup step 1: the lane taken (its lock), the stage deployed, the run
	# folder made, what an earlier run of the suite left swept, the pool
	# raised; then the lane's own preflight.
	preflight_lane
	preflight_guests

	sp_thresholds "${RUN_CASES[0]}"
	sp_shape "${RUN_CASES[0]}"
	node_builds "${RUN_CASES[0]}"
	setup

	# E2E11: every case after the first starts from an empty etcd and fresh
	# nodes on fresh image files (setup_between_cases).
	for i in "${!RUN_CASES[@]}"; do
		name=${RUN_CASES[$i]}
		if [ "$i" -gt 0 ]; then
			sp_thresholds "$name"
			sp_shape "$name"
			node_builds "$name"
			setup_between_cases
		fi
		run_case "$name"
		ran="$ran $name"
	done

	run_summary "${ran# }"
	return 0
}

main "$@"
