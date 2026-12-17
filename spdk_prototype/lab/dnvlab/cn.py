# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The CN agent: a CN's converge for each of its cntlrs, by role, its teardowns, its fence watch
and its sweep (lab/README.md).

What it holds. A CnAgent is the agent of one CN process. It keeps nothing of its own in memory
that a restart would need: its desired state and its terms are the node's files (node.CnStore,
<case>/nodes/<cn>/): the SyncupCn, one SyncupCntlr per pool with a cntlr on this CN, a term file
per cntlr, and the "made" file of the objects it made and reported. A new CnAgent over the same
files converges to the same state; a converge with nothing to do sends only read methods
(rpc.READ_METHODS), so a test can check it in the node's RPC log.

The worker (flows) drives it:

    agent.apply_cn(record.syncup_cn(cn))           the CN's syncup (revision gate)
    agent.apply_cntlr(record.syncup_cntlr(p, ct))  a cntlr's syncup (term gate, revision gate)
    agent.drop_cntlr(sp, cntlr)                    the cntlr is gone (pool deleted, cntlr moved)
    rows = agent.converge()                        probe, build bottom-up, sweep; report rows
    rows = agent.check()                           the fence watch (a deposed primary tears down)
    agent.release(sp, cntlr)                       planned handover, old primary

Reports. After each create the agent records the object in its made file (synced) and calls
report(sp, kind, id, slice) (model.Record.report's signature: kind 'group', 'store' or 'volume',
ids as ints) before it builds the next layer on the object. An object whose syncup flag says
"not created" but that the made file names is treated as created (a lost report never makes the
agent overwrite its own object).

Process start (CN, before any store or controller): auto-examine off (framework init),
bdev_lvol_set_options {zero_on_allocate: true}, bdev_nvme_set_options {timeout_us: 0,
action_on_timeout: "none", bdev_retry_count: 0} (mirror/design/CONTRACTS.md 4), the TCP
transport. world.World.start() sends these; start_up() is the same list for a caller that starts
a CN process itself, and start_problems() reads them back (framework_get_config). Zero-on-allocate
off (World option cn_zero_on_allocate, --cn-no-zero-on-allocate) is a measuring configuration of
the perf kit only: a thin volume then shows old bytes.

Primary converge of a pool (term t), in order (rows per object; a failed step stops the layers
above it in that slice, the pass goes on with the others):

   1 term     refuse t below the term file
   2 probe    bdev_get_bdevs, bdev_nvme_get_controllers, dnv_mirror_get, dnv_concat_get,
              bdev_lvol_get_lvstores, dnv_gate_get, nvmf_get_subsystems (and per object later:
              bdev_lvol_get_lvols, nvmf_subsystem_get_listeners, and dnv_stripe_get of a stripe
              the bdev listing holds: none at one slice)
   3 old      a stack of this pool from another term, or with no term file: the deposed
              teardown first (freeze, release the gates, delete the stripes, abandon the
              stores, delete concats and mirrors, detach the legs); then the term file is
              written (before anything is built under t). A stripe whose gate could not be
              released stays: the teardown is not done, nothing is built, and the stripe,
              its members closed, is the old stack of the next pass
   4 host     the standby's objects: the host-facing subsystem (one per pool's subsystem, the
              same NQN on every cntlr, serial = ss id, model dnv, the cntlr's cntlid range, ANA
              reporting, 4 namespaces at most, no host but the listed ones), a gate per
              namespace (dnv_gate_create with the volume's block count, 4096-byte blocks and the
              namespace's UUID; the pool's lease group and term), the namespaces (nsid = index,
              uuid, nguid, anagrpid = nsid: one fixed ANA group per namespace) before any host,
              the listener (inaccessible), the hosts. A transfer's subsystem (its syncup
              carries transfer) the same way, its gate kind c8 with a UUID of its own
              (names.xfer_gate_uuid) and set to fail_writes right after its create
   5 fence    every leg at its DN: fence(dn_node, leg, t, host_nqn, None) (see "The DN's fence");
              over several slices once per DN holding legs of the pool, and with the
              parallel option the DNs' fences at once
   6 legs     bdev_nvme_attach_controller per confirmed leg, with the cntlr's own host NQN
              (kind 6, one per cntlr), ctrlr_loss_timeout_sec 30, reconnect_delay_sec 1,
              fast_io_fail_timeout_sec 0 (the global options were set at process start); over
              several slices with the parallel option the attaches overlap, and so do steps 7
              to 10 of the slices, unless a slice re-stacks (CnAgent._parallel)
  6b sources  (clones.py) per clone not detached: the source's bdev_nvme controller c7, a
              path per source cntlr, and over N > 1 slices the member views cd, before any
              mirror starts and any store loads (a takeover in mid-clone: the esnap clones open)
   7 mirrors  meta group first: dnv_mirror_start (created) or dnv_mirror_create (region 8 MiB,
              size = the group's data size, wipe, the group's UUID, term, lease group, lease and
              leg deadline); a refused start names its missing legs (pending row). The leg
              operations (legs.py): a forced start when the group carries a person's
              confirmation for this term, a start refused for a joining or leaving leg tried
              again without it (7a); for a mirror running at the term, the leg step (re-add,
              add, replace, remove, fail by the legs' roles, reports) and the pool's rate cap
              (7b, 7c)
   8 concat   dnv_concat_create [md, d0, ...] (alignment lcm(cluster, region)), or append the
              missing tail of an existing one (growth)
   9 store    bdev_lvol_load_lvstore (created; waited for store_load_timeout(md_size): a dirty
              load reads the whole metadata region, in chunks: the batched scan of fork changes
              61 and 62) or bdev_lvol_create_lvstore {md_size,
              max_growable_size, cluster 1 MiB, clear method none}; md_size must equal member
              0's size (a slice with md_inline: the syncup's md_size, at the head of member 0,
              data group 0); bdev_lvol_grow_lvstore when the concat is larger than the store
  10 bitmaps  token 0 to every mirror this pass started (the store's used clusters through the
              concat layout; the metadata mirror all ones), and a responder thread per mirror that
              answers its requests with the request's token
  11 volumes  a thin lvol c3-{td} per volume in every slice's store (created: must be listed;
              not created: adopted only if it holds no cluster and is neither a clone nor a
              snapshot, P-32; else made); over N > 1 slices (stripes.py), once the lvol is
              in every slice, the volume's dnv_stripe over them in slice order (the syncup's
              stripe_unit, names.stripe_uuid): made, or adopted only if dnv_stripe_get shows
              the record's members, unit and size, every member present (else an error row,
              nothing deleted). The base of step 12 is the lvol at one slice, the stripe over
              several. Snapshot volumes are step 11b's. A clone's lvol not made is
              bdev_lvol_clone_bdev over its source (or view i); one made and degraded (no
              bdev) is no base
 11b snapshots (snapshots.py) torn deletes, the GC of hidden snapshots, the takes under a
              gate barrier (one across every slice); the created snapshot volumes are bases
              for step 12 (over N > 1 slices, a stripe over their clones, as in step 11)
  12 gates    attach (no base) to the volume's base, resume (suspended or held; not a gate in
              this agent's snapshot barrier, CnAgent.barriers), the level's mode; a parked gate
              drained by a suspend and resume after its fail_all, so that a park reported
              done has no write in flight (P-41); a transfer's gate read-only, in fail_writes
              (fail_all when parked)
 12b clones   (clones.converge) at readwrite and readonly: the pool's hydrator thread over
              the clones whose base is ready; a clone whose slices map its has-data clusters:
              the final check, the detach under its gates' suspend, the report clone_detached,
              the views and the source dropped. At other levels the hydrator is stopped
  13 wait     once per term, in a pass where every slice is up. On evidence, no wait: when the
              pass confirmed the fence of every leg of the pool (none unfenced), every mirror of
              every slice of the pool is read (dnv_mirror_get), and if each one runs under this
              term and reports clean_start true (start_evidence) the term is served at once:
              lease_skipped, with the number of mirrors (decision row 139). A clean start shows
              that the mirror's instance before this term's stopped in order (an orderly stop's
              superblock on every healthy leg; every start clears it) and that nothing started
              it again before this start; with no mirror of the pool running on the old primary
              its gates fail every IO, whatever its agent did (the lease flag reads "not
              serving": decision row 139). The evidence is the mirrors' own status, kept for
              each instance's life, so a later pass and a restarted agent decide alike. A pool's
              first bring-up (its mirrors created), a takeover (the old primary's starts never
              stopped: unclean), a forced start, a leg not fenced in the pass: no evidence.
              Neither is the store's clean flag (cleared only at the first metadata write after
              a load) nor the old primary's report of its release. Otherwise one lease plus a
              margin after the last fence confirmation of a pass where every leg given to a
              start or create of this term confirmed (a DN down at a takeover holds no leg the
              newest superblocks call healthy, or the start is refused; its legs are attached
              and re-added once it is back, so the term need not wait for it): lease_waited,
              with why the evidence did not hold. The wait counts from the pass's latest
              confirmation, of any leg: with every leg confirmed it is the base rule the
              promotion checks hold the agent to (failover.lease_wait_problems; with the
              evidence, failover.lease_skip_problems). Either way the term file then records
              "served". A pool that must wait is opened after the pass has built every pool
              (steps 1 to 12 of each), each at its own deadline, earliest first: a CN that takes
              several pools over in one pass fences and builds them all first, so that each
              waits one lease from its own confirmations, not behind the other pools' waits; a
              pool served on evidence opens in its own turn of the pass
  14 ANA      the listener optimized for each ready namespace's group, right after step 13
              (once the term is served, at every pass)
  15 sweep    (after every pool and every open) what no syncup wants, top-down; then the GC of
              hidden snapshots in the stores it deleted lvols from, and the torn files of volumes
              no syncup names

Standby converge: an old stack of the pool (a primary that missed its demotion) goes first by
the deposed teardown; then step 4 with gates that have no base and no lease, and the listener
inaccessible.

Levels (main's SpLevel): readonly sets the gates to fail_writes; no_clone also stops the
hydrators (step 12b), so that nothing is hydrated or detached, and so does every level without
stores (no_thinpool and below: the stop comes first, before a return at the legs or mirrors,
so a jump straight to a lower level stops them too); no_thinpool releases the gates, deletes the
stripes, unloads the stores (clean), then deletes a clone's views and source and the concats;
no_redund stops the mirrors; no_side detaches the legs; disable removes the namespaces, the
gates and the subsystem. Lower layers are torn down by the sweep, which acts at once on what a
syncup stopped wanting. (flows_m5.teardown_ladder exercises them.)

Park (main's suspended namespace): on the primary a namespace whose syncup says parked has
its ANA group inaccessible first (the target fails new IO), then its gate in mode fail_all with
ANA Inaccessible (3/0x02) before any attach or resume, whatever the level; its group never goes
optimized. Unpark is the reverse, which the converge's order gives: the level's mode, then the
group optimized. A standby changes nothing.

Timeline (self.timeline, for the failover timings): term, fence_confirmed (with last, legs and
all: every leg of the pool confirmed in the pass; none for a pass in which no leg confirmed,
which cannot decide step 13: so the last fence_confirmed before step 13's event is its own
pass, failover.decision_pass), legs_attached, mirrors_started, concat, store_loaded, token0,
stripe_created (per stripe), gates_attached, then step 13's lease_skipped (term,
mirrors: how many started clean, legs: how many confirmed) or lease_waited (term, legs given to
a start, unfenced, evidence: why the wait was not skipped), and ana_optimized; clone_detached,
source_reset and source_slow (clones.py); in a teardown frozen, stripes_deleted,
unloaded, mirrors_stopped or mirrors_deleted, detaching, detached; released, deposed. self.hooks
maps an event to a test's callback, run at the event; 'before_<event>' a callback run right
before the RPC of a leg step's event (leg_readd, leg_add, leg_replace: legs.py), with no
timeline entry: a test's reading taken just before the RPC.

The sweep attributes by name only: gates (and a transfer's, c8), stripes, member views,
mirrors, concats, leg controllers and clones' source controllers (c7) whose name
decodes to this cluster and this CN, slice stores of this cluster, thin lvols c3-{td} in a
store this CN serves, and host-facing subsystems with model "dnv" and a 16-hex-digit serial. What
no syncup wants goes at once if a syncup change of this agent dropped it (a volume, a namespace,
a pool deleted), otherwise once it was first seen more than grace_s ago (seen.json). Order: gates
(released, their namespace removed when the gate holds nothing, deleted), stripes (once no gate
holds them), lvols (not one a stripe still holds), stores (not one with an lvol a stripe still
holds; clean unload when this CN is the pool's primary at its term, abandon otherwise), views
(kept while a clone holds one), concats, mirrors (stop when primary, delete otherwise), leg
controllers and clones' source controllers (a source kept while a view or an esnap clone of its
pool is listed), subsystems. A transfer's gate (c8) is a gate, its subsystem a subsystem.
Anything else is left.

The DN's fence (dn.fence, or dn.fencer(w) bound to a World; the agent's fence hook):

    fence(dn_node, leg, term, new_host_nqn, old_host_nqn)

  - dn_node: what the agent's dn_nodes(dn_id) gives for the DN holding the leg (default: the
    DN id itself, 16 hex digits, which dn.fence finds among its registered DN agents);
  - leg: the leg id; term: the pool's term; new_host_nqn: this cntlr's host NQN (kind 6, which
    names the pool); old_host_nqn: None (the DN removes every host but the new one, and the
    new one too when the same cntlr comes back under a higher term: the self-fence);
  - it returns once no controller of another host (nor an earlier one of this host) can still
    reach the pool's leg subsystems on that DN, with the confirmation time (time.monotonic());
    the pool's other legs on the same DN get the same time. It raises when it refuses (a lower
    term, another host under the same term) or cannot confirm.
  The agent fences after its own teardown of anything older (an old controller of the same
  host NQN would be admitted again once the host is back on the list) and before it attaches;
  it calls the fence for every leg of the pool on every pass (an idempotent fence costs the
  DN reads only); a leg whose fence fails is not attached (P-63); the lease wait needs a pass
  in which every leg given to a start or create of the term confirmed (step 13). Over several
  slices it calls the fence once per DN and pass, for the DN's first provisioned leg of the
  pool, and every leg on that DN takes the DN's answer (its confirmation time, or its
  failure): the DN fences every leg subsystem of the pool it lists in that one call, and a
  call per leg would cost each DN a listing of the pool's leg subsystems and a controller read
  of each, per leg (quadratic in the legs per DN: at four slices, 8 legs per DN and pool, about
  10 s a pass on the lane for a pool with nothing to do). At one slice the calls stay one per
  leg.

Worker-side helpers at the end (a World's CN agents): new_agent, agent, start, push, sync,
sync_all, check_rows.

The worker's failover flows are failover.py's and flows_m5.py's; the leg operations are
legs.py's, called from step 7; the snapshots and torn marks are snapshots.py's, called from step
11b and the sweep; the stripes of volumes over several slices are stripes.py's, called from
steps 11 and 11b, the teardowns, the re-stack and the sweep. The clones are clones.py's, called
from steps 6b, 11 and 12b, the teardowns (the hydrator stopped first; the views and sources
after the stores) and the sweep; the transfers' exports are the host side's (steps 4 and 12).
"""

import errno
import functools
import re
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, clones, names, node, snapshots, status, stripes
from . import legs as leg_ops
from . import rpc as lrpc
from . import sizes as sz
import dnv_rpc  # noqa: E402

RpcError = dnv_rpc.RpcError

PRIMARY = 'primary'
PARK_DRAIN_MS = 10000       # a park waits for the writes in flight (the gate's suspend)
STANDBY = 'standby'
# main's SpLevel, top to bottom (model.LEVELS)
LEVELS = ('readwrite', 'readonly', 'no_clone', 'no_thinpool', 'no_redund', 'no_migration',
          'no_side', 'disable')

# mirror/design/CONTRACTS.md 4: process-wide (start-up) and per controller
CN_NVME_OPTS = {'timeout_us': 0, 'action_on_timeout': 'none', 'bdev_retry_count': 0}
NVME_CTRLR_OPTS = {'ctrlr_loss_timeout_sec': 30, 'reconnect_delay_sec': 1,
                   'fast_io_fail_timeout_sec': 0}

GATE_BLOCK_SIZE = sz.BLOCK_SIZE
GATE_QUEUE_LIMIT = 1024
GATE_HOLD_SC = 2                    # hold-on-error deadline status: 3/0x02 ANA Inaccessible
ANA_SCT, ANA_SC = 3, 2              # path status of a release: ANA Inaccessible
RELEASE_DEADLINE_MS = 5000          # a release's suspend deadline (handover, teardown)
GROW_MARK_PCT = 50.0                # main's growth mark: used of a slice's data clusters (P-38)
MD_GROW_MARK_PCT = float(status.MD_MARK_PCT)    # the metadata warning's mark (P-39)
RESTACK_DEADLINE_MS = 20000         # the gates' suspend while a slice is re-stacked in place
# dnv_concat_get members[].state of a member that went away: "removed" until no channel holds
# it, then "closed" (concat/design/DESIGN.md); either way a hole until the concat is deleted
GONE_MEMBER_STATES = ('removed', 'closed')
LEASE_MARGIN_S = 3.0              # after one lease: at least the leg deadline
REMOVE_HOST_TIMEOUT_MS = 15000
REMOVE_HOST_POLL_S = 120.0
GONE_POLL_S = 60.0                  # an unregister (mirror, gate state) to show
# A store's load (step 9) waits at least STORE_LOAD_BASE_S plus STORE_LOAD_PAGE_S per page of the
# store's metadata (store_load_timeout): a dirty load reads the whole region, md_len pages. The
# rule is sized by the serial scan's rates (the blob API's default: one page at a time, each read
# sent when the one before completed): about 0.11 to 0.14 ms a page on the AWS box (0.114 for
# x_unclean's loads, linear in md_len over three points; 0.129 to 0.143 for the takeovers'), so
# about 70 s for the event cases' pools at ratio 100 (528,332 pages) and 120 to 150 s for
# x_unclean at ratio 100 (1,054,620 pages), past the client's 60 s. Seven to nine times those
# rates. Every lvol store load takes the batched scan (fork changes 61 and 62: the region in
# chunks of up to 256 pages, up to 16 reads at a time, then the chains of the blobs it found), so
# those rates are an upper bound, and at the lab's ratio of 10 the event cases' pools on the AWS
# layout have 53,226 pages (x_unclean's ratio-100 point still 1,054,620). The rule is a
# requirement of the product's agent (decision row 64).
STORE_LOAD_BASE_S = 60.0
STORE_LOAD_PAGE_S = 0.001
MD_PAGE_SIZE = 4096
UNLOAD_TRIES = 20                   # -EBUSY / -ENOMEM retries of an unload
PARALLEL_WIDTH = 8                  # helper threads of a parallel step (CnAgent.parallel)
GATE_BUSY_STATES = frozenset(['suspending', 'resuming', 'releasing', 'deleting'])

# Layers a cntlr holds, by role and level
SUBSYSTEM = 'subsystem'     # host-facing subsystem, its listener and hosts
NAMESPACES = 'namespaces'   # gates and their namespaces
LEGS = 'legs'               # leg controllers (primary)
MIRRORS = 'mirrors'
CONCATS = 'concats'
STORES = 'stores'           # stores and their thin lvols
BASES = 'bases'             # gates attached to their volumes
OPTIMIZED = 'optimized'     # listener ANA optimized

_ALL = frozenset([SUBSYSTEM, NAMESPACES, LEGS, MIRRORS, CONCATS, STORES, BASES, OPTIMIZED])
_LEVEL_LAYERS = {
    'readwrite': _ALL,
    'readonly': _ALL,
    'no_clone': _ALL,
    'no_thinpool': frozenset([SUBSYSTEM, NAMESPACES, LEGS, MIRRORS]),
    'no_redund': frozenset([SUBSYSTEM, NAMESPACES, LEGS]),
    'no_migration': frozenset([SUBSYSTEM, NAMESPACES, LEGS]),
    'no_side': frozenset([SUBSYSTEM, NAMESPACES]),
    'disable': frozenset(),
}
_STANDBY_LAYERS = frozenset([SUBSYSTEM, NAMESPACES])

# Object kinds of the sweep, in teardown order: a volume's stripe between its gate and its lvols
# (stripe/design/DESIGN.md 11); a clone's member views after the stores (their clones' lvols go
# first) and before the controllers (a view holds its source's bdev); a transfer's gate (c8) is a
# gate, a clone's source controller (c7) a controller
KINDS = ('gates', 'stripes', 'lvols', 'stores', 'views', 'concats', 'mirrors', 'ctrlrs',
         'subsystems')
_DM_KIND = {'gates': (names.KIND_GATE, names.KIND_XFER), 'stripes': (names.KIND_STRIPE,),
            'mirrors': (names.KIND_GROUP,), 'concats': (names.KIND_CONCAT,),
            'ctrlrs': (names.KIND_LEG, names.KIND_CLONE_SRC), 'views': (names.KIND_VIEW,)}

MISSING_MARK = 'healthy legs missing:'
_UUID_RE = re.compile(r'[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-'
                      r'[0-9a-fA-F]{12}')


# -- pure helpers ------------------------------------------------------------------------------

def store_load_timeout(md_size):
    """Seconds the agent waits for bdev_lvol_load_lvstore of a store of md_size bytes of
    metadata: STORE_LOAD_BASE_S plus STORE_LOAD_PAGE_S per metadata page."""
    return STORE_LOAD_BASE_S + (int(md_size or 0) // MD_PAGE_SIZE) * STORE_LOAD_PAGE_S


def layers_of(role, level):
    """The layers a cntlr of this role holds at this level."""
    if level not in _LEVEL_LAYERS:
        raise ValueError('level %r' % (level,))
    full = _LEVEL_LAYERS[level]
    return full if role == PRIMARY else full & _STANDBY_LAYERS


def gate_mode_of(level):
    """The mode of an attached gate at this level ('pass', 'fail_writes'), or None (no base)."""
    if level == 'readwrite':
        return 'pass'
    if level in ('readonly', 'no_clone'):
        return 'fail_writes'
    return None


def parse_missing(msg):
    """Leg UUIDs after "healthy legs missing:" in a refused start's message (as the
    harness's agent.parse_missing)."""
    if not msg or MISSING_MARK not in msg:
        return []
    return [u.lower() for u in _UUID_RE.findall(msg.split(MISSING_MARK, 1)[1])]


def confirm_time(res, now=None):
    """The fence confirmation time (time.monotonic()) of a fence call's result."""
    if isinstance(res, bool) or res is None:
        return time.monotonic() if now is None else now
    if isinstance(res, (int, float)):
        return float(res)
    for key in ('last_confirm', 'confirm', 'confirmed', 'time'):
        v = res.get(key) if isinstance(res, dict) else getattr(res, key, None)
        if isinstance(v, (int, float)) and not isinstance(v, bool):
            return float(v)
    return time.monotonic() if now is None else now


def _threaded(fns):
    """Run each callable of fns in a thread of its own (calls that share nothing of the agent:
    the fences at different DNs, each over its DN agent's client); their results in order. The
    first exception (WriteRefused before any other) is raised once every call ended."""
    fns = list(fns)
    out = [None] * len(fns)
    errs = [None] * len(fns)

    def run(i):
        try:
            out[i] = fns[i]()
        except BaseException as e:  # noqa: BLE001 - raised below
            errs[i] = e
    threads = [threading.Thread(target=run, args=(i,), daemon=True) for i in range(len(fns))]
    for th in threads:
        th.start()
    for th in threads:
        th.join()
    _raise_first(errs)
    return out


def _raise_first(errs):
    """Raise the first exception of errs (None where a call ended well), a WriteRefused (the
    client's read-only mode) before any other."""
    for e in errs:
        if isinstance(e, lrpc.WriteRefused):
            raise e
    for e in errs:
        if e is not None:
            raise e


def lease_legs_ready(need, confirm):
    """Step 13's rule: (last, missing) of the legs `need` (those given to a
    start or create of this term) against this pass's fence confirmations {leg: time}: last is
    the latest of their confirmation times (None while one is missing, or with nothing
    needed), missing the legs not confirmed in this pass. The wait itself counts from the
    pass's latest confirmation of any leg (FencePass.last_confirm, never earlier than last)."""
    need = set(need or ())
    missing = sorted(x for x in need if x not in confirm)
    if not need or missing:
        return None, missing
    return max(confirm[x] for x in need), []


def start_evidence(mirrors, term):
    """Step 13's evidence for opening a term without the lease wait (decision row 139):
    mirrors, {name: status (dnv_mirror_get) or None} of every group of every slice of the
    pool. (True, []) when each one runs under term and reports clean_start
    true: its start under this term decided clean (mirror/design/DESIGN.md 7.2 step 5: the
    newest superblock carries ORDERLY_STOP and every healthy leg's own superblock has its key),
    and every start writes ORDERLY_STOP cleared or fails, so the instance before it stopped in
    order and nothing started the mirror again before this term's start. Otherwise (False, why):
    each mirror that is not (missing, not running, at another term, created, started unclean or
    forced). A pool with no mirror is no evidence. The store's clean flag is none (it is cleared
    only at the first metadata write after a load), nor is the old primary's own report of its
    release."""
    why = []
    for name in sorted(mirrors):
        st = mirrors[name]
        if not st:
            why.append('mirror %s not running' % name)
        elif st.get('state') != 'running':
            why.append('mirror %s %s' % (name, st.get('state')))
        elif st.get('term') != term:
            why.append('mirror %s at term %s' % (name, st.get('term')))
        elif st.get('forced'):
            why.append('mirror %s: a forced start' % name)
        elif st.get('clean_start') is not True:
            why.append('mirror %s: clean_start %s (created, or an unclean start)'
                       % (name, st.get('clean_start')))
    if not mirrors:
        why.append('no mirror')
    return not why, why


def same_hex(a, b):
    """Two UUIDs or NGUIDs equal in their hex digits (case and dashes ignored)."""
    if a is None or b is None:
        return False
    return a.replace('-', '').lower() == b.replace('-', '').lower()


def gate_idle(st):
    """True if a gate holds no IO, so that its namespace or a host may go (a removal pauses the
    subsystem for the namespace's IO): no queue, no drain running, and a gate that holds
    (held, suspended) only in mode fail_all, which fails new IO before it queues (a released
    gate is suspended, fail_all, until its deadline)."""
    if st is None:
        return True
    if st.get('queued'):
        return False
    state = st.get('state')
    if state in ('suspending', 'resuming', 'releasing'):
        return False
    if state in ('held', 'suspended'):
        return (st.get('mode') or {}).get('mode') == 'fail_all'
    return True


def lvol_size_mib(size, n_slices):
    """A volume's lvol size in each of its n_slices stores (MiB)."""
    mib = sz.volume_size_mib(size)
    if mib % n_slices:
        raise ValueError('volume of %d MiB over %d slices' % (mib, n_slices))
    return mib // n_slices


def base_matches(gate_base, alias, lvol):
    """True if a gate's base (its status's base or closed_base) is the volume's lvol."""
    if not gate_base:
        return False
    if isinstance(gate_base, str):
        gname, guuid = gate_base, None
    else:
        gname, guuid = gate_base.get('name'), gate_base.get('uuid')
    ids = {alias}
    if lvol:
        ids.update(x for x in (lvol.get('uuid'), lvol.get('name')) if x)
        if guuid and lvol.get('uuid') and same_hex(guuid, lvol['uuid']):
            return True
    return gname in ids


def concat_plan(have, running, wanted_all, store_created, created_count):
    """What the slice's concat needs: ('create', members), ('append', tail), ('ok', []),
    ('wait', reason) or ('error', reason).

    have: the existing concat's members (None: no concat); running: the names of the slice's
    mirrors that run, a prefix of wanted_all (every group's mirror, md first); created_count: how
    many leading groups were created (the store spans them)."""
    if have is None:
        # a new store spans every group; a store spans its created groups; and a concat holds
        # at least the metadata mirror and one data mirror
        need = created_count if store_created else len(wanted_all)
        need = max(need, min(2, len(wanted_all)))
        if len(running) < need:
            return 'wait', 'mirrors %s not running' % ', '.join(wanted_all[len(running):need])
        return 'create', list(running)
    have = list(have)
    if have != list(wanted_all[:len(have)]):
        return 'error', 'members %s are not a prefix of %s' % (have, list(wanted_all))
    if len(running) < len(have):
        return 'wait', 'member mirrors %s not running' % ', '.join(have[len(running):])
    tail = list(running[len(have):])
    return ('append', tail) if tail else ('ok', [])


def growth_plan(usages, mark_pct=GROW_MARK_PCT, md_mark_pct=MD_GROW_MARK_PCT):
    """(grow, rows) from store_usage() rows: the (sp, slice) whose used data clusters reached
    mark_pct of the store's data clusters (main's growth mark, P-38), and a warning row per
    store whose metadata pages reached md_mark_pct (P-39: the metadata does not grow, so the
    lab only warns). A store with no data cluster is never past the mark."""
    rows = node.Rows()
    grow = []
    for u in usages:
        if u['total_data_clusters'] and u['used_pct'] >= mark_pct:
            grow.append((u['sp'], u['slice']))
        if u['total_md_pages'] and u['md_used_pct'] >= md_mark_pct:
            rows.pending(u['store'], 'metadata pages %d of %d used (past %.0f%%): the store '
                         'cannot grow its metadata' % (u['used_md_pages'], u['total_md_pages'],
                                                       md_mark_pct))
    return grow, rows


def wanted_objects(c, cn, s):
    """{kind: set of names} that the cntlr syncup s wants on CN cn, by its role and level."""
    out = {k: set() for k in KINDS}
    layers = layers_of(s['role'], s['level'])
    sp = s['sp']
    subs = s.get('subsystems') or ()
    if SUBSYSTEM in layers:
        out['subsystems'].update(ss['nqn'] for ss in subs)
    if NAMESPACES in layers:
        out['gates'].update(names.gate_of(c, cn, sp, ss, ns) for ss in subs
                            for ns in ss.get('namespaces') or ())
    if s['role'] == PRIMARY:
        for slc in s.get('slices') or ():
            for g in slc['groups']:
                if MIRRORS in layers:
                    out['mirrors'].add(names.group_mirror(c, cn, sp, g['id']))
                if LEGS in layers:
                    out['ctrlrs'].update(names.leg_ctrlr(c, cn, sp, lg['id']) for lg in g['legs'])
            if CONCATS in layers:
                out['concats'].add(names.slice_concat(c, cn, sp, slc['id']))
            if STORES in layers:
                out['stores'].add(names.slice_store(c, sp, slc['id']))
                out['lvols'].update(names.volume_alias(c, sp, slc['id'], v['id'])
                                    for v in s.get('volumes') or ())
        if STORES in layers and len(s.get('slices') or ()) > 1:
            # a volume over several slices has its stripe (none at one slice)
            out['stripes'].update(names.stripe(c, cn, sp, v['id']) for v in s.get('volumes') or ())
        if STORES in layers:
            # the sources and views of the clones not detached yet
            for k, v in clones.wanted(_Ids(c, cn), s).items():
                out[k] |= v
    return out


class _Ids:
    """The cluster and CN ids an agent carries, for helpers that take an agent."""

    def __init__(self, cluster, cn):
        self.cluster, self.cn = cluster, cn


def removed_objects(c, cn, old, new):
    """{kind: names} that syncup old wanted and new (None: the cntlr is gone) no longer wants."""
    if old is None:
        return {k: set() for k in KINDS}
    w_old = wanted_objects(c, cn, old)
    w_new = wanted_objects(c, cn, new) if new is not None else {k: set() for k in KINDS}
    return {k: w_old[k] - w_new[k] for k in KINDS}


def owner_of(c, cn, kind, name, obj=None):
    """The pool id (int) an object of kind belongs to if its name decodes to this cluster and
    (for in-memory objects) this CN; None for a host-facing subsystem of ours (no pool in its
    name); False if the object is not ours."""
    c, cn = names.id_of(c), names.id_of(cn)
    if kind in _DM_KIND:
        d = names.parse_dm(name)
        if d is None or d.cluster != c or d.node != cn or d.kind not in _DM_KIND[kind]:
            return False
        return d.ids[0]
    if kind == 'stores':
        st = names.parse_store(name)
        if st is None or st.kind != 'slice' or st.cluster != c:
            return False
        return st.ids[0]
    if kind == 'lvols':
        a = names.parse_alias(name)
        if a is None or a.store.kind != 'slice' or a.store.cluster != c \
                or a.lvol.kind != names.LVOL_VOLUME:
            return False
        return a.store.ids[0]
    if kind == 'subsystems':
        if obj is None or obj.get('model_number') != names.MODEL \
                or names.parse_hex16(obj.get('serial_number')) is None:
            return False
        return None
    raise ValueError('kind %r' % (kind,))


def nqn_owners(syncups, subsystems):
    """{nqn: syncup} of the cntlr that may build each host-facing subsystem named by syncups:
    the one whose subsystem serial the existing subsystem carries, else the first by (sp,
    cntlr). Another pool naming the same NQN builds nothing under it (P-49)."""
    by_nqn = {}
    for s in sorted(syncups, key=lambda x: (x['sp'], x['cntlr'])):
        for ss in s.get('subsystems') or ():
            by_nqn.setdefault(ss['nqn'], []).append((s, ss))
    out = {}
    for nqn, lst in by_nqn.items():
        sub = subsystems.get(nqn)
        owner = None
        if sub is not None:
            for s, ss in lst:
                if ss['serial'] == sub.get('serial_number'):
                    owner = s
                    break
        out[nqn] = owner if owner is not None else lst[0][0]
    return out


# -- process start ------------------------------------------------------------------------------

def start_up(client, zero_on_allocate=True):
    """The CN role's calls after framework init (world.World.start sends the same)."""
    client.bdev_lvol_set_options(zero_on_allocate=bool(zero_on_allocate))
    client.bdev_nvme_set_options(**CN_NVME_OPTS)
    client.nvmf_create_transport('TCP')


def start_problems(client, zero_on_allocate=True):
    """Problems of a CN process's start-up settings, read back with framework_get_config:
    auto-examine on, zero-on-allocate other than wanted (on, unless the World's
    cn_zero_on_allocate says off), bdev_nvme options other than CONTRACTS 4's."""
    cfg = client.call('framework_get_config', {'name': 'bdev'}) or []
    by = {}
    for e in cfg:
        if isinstance(e, dict) and e.get('method'):
            by.setdefault(e['method'], e.get('params') or {})
    out = []
    bo = by.get('bdev_set_options')
    if bo is None:
        out.append('no bdev_set_options in the bdev config')
    elif bo.get('bdev_auto_examine') is not False:
        out.append('bdev_auto_examine %r' % (bo.get('bdev_auto_examine'),))
    lo = by.get('bdev_lvol_set_options')
    if lo is None:
        out.append('no bdev_lvol_set_options in the bdev config')
    elif lo.get('zero_on_allocate') is not bool(zero_on_allocate):
        out.append('zero_on_allocate %r' % (lo.get('zero_on_allocate'),))
    no = by.get('bdev_nvme_set_options')
    if no is None:
        out.append('no bdev_nvme_set_options in the bdev config')
    else:
        for k, v in CN_NVME_OPTS.items():
            if no.get(k) != v:
                out.append('bdev_nvme %s %r, want %r' % (k, no.get(k), v))
    return out


# -- the probe ----------------------------------------------------------------------------------

class Probe:
    """What a target holds, read with read methods only (step 2), refreshed per object as the
    converge changes it."""

    def __init__(self, client):
        self.c = client
        self.refresh()

    def refresh(self):
        c = self.c
        self.bdevs = status.bdevs(c)
        self.aliases = {}
        for b in self.bdevs.values():
            for a in b.get('aliases') or ():
                self.aliases[a] = b
        self.ctrlrs = status.nvme_controllers(c)
        self.mirrors = status.mirrors(c)
        self.concats = status.concats(c)
        self.stores = status.lvstores(c)
        try:
            self.gates = status.gates(c)
            self.gate_module = True
        except RpcError as e:
            if not lrpc.is_method_missing(e):
                raise
            self.gates = {}
            self.gate_module = False
        self.subsystems = status.subsystems(c)
        self._lvols = {}
        self._listeners = {}
        self._stripes = {}
        return self

    def bdev(self, name, refresh=False):
        if refresh:
            b = self.c.get_bdev(name)
            if b is None:
                self.bdevs.pop(name, None)
            else:
                self.bdevs[b['name']] = b
                for a in b.get('aliases') or ():
                    self.aliases[a] = b
            return b
        return self.bdevs.get(name) or self.aliases.get(name)

    def lvols(self, lvs, refresh=False):
        """{alias: lvol} of store lvs ({} if it is not listed)."""
        if refresh or lvs not in self._lvols:
            self._lvols[lvs] = status.lvols(self.c, lvs) if lvs in self.stores or refresh else {}
        return self._lvols[lvs]

    def listeners(self, nqn, refresh=False):
        if refresh or nqn not in self._listeners:
            try:
                self._listeners[nqn] = status.listeners(self.c, nqn)
            except RpcError as e:
                if not lrpc.is_not_found(e):
                    raise
                self._listeners[nqn] = []
        return self._listeners[nqn]

    def mirror(self, name, refresh=False):
        if refresh:
            st = self.c.get_mirror(name)
            if st is None:
                self.mirrors.pop(name, None)
            else:
                self.mirrors[name] = st
        return self.mirrors.get(name)

    def concat(self, name, refresh=False):
        if refresh:
            st = self.c.get_concat(name)
            if st is None:
                self.concats.pop(name, None)
            else:
                self.concats[name] = st
        return self.concats.get(name)

    def store(self, name, refresh=False):
        if refresh:
            st = self.c.get_lvstore(name)
            if st is None:
                self.stores.pop(name, None)
            else:
                self.stores[name] = st
            self._lvols.pop(name, None)
        return self.stores.get(name)

    def gate(self, name, refresh=False):
        if refresh and self.gate_module:
            st = self.c.get_gate(name)
            if st is None:
                self.gates.pop(name, None)
            else:
                self.gates[name] = st
        return self.gates.get(name)

    def subsystem(self, nqn, refresh=False):
        if refresh:
            sub = self.c.get_subsystem(nqn)
            if sub is None:
                self.subsystems.pop(nqn, None)
            else:
                self.subsystems[nqn] = sub
            self._listeners.pop(nqn, None)
        return self.subsystems.get(nqn)

    def ctrlr(self, name, refresh=False):
        if refresh:
            e = self.c.get_nvme_controller(name)
            if e is None:
                self.ctrlrs.pop(name, None)
            else:
                self.ctrlrs[name] = e
        return self.ctrlrs.get(name)

    # stripes are listed by the bdev listing (no call) and read per stripe with
    # dnv_stripe_get, so that a target with no stripe (one slice) costs no call
    def stripe_names(self):
        """The names of the dnv_stripe bdevs the listing holds (stripes.is_stripe_bdev)."""
        return sorted(n for n, b in self.bdevs.items() if stripes.is_stripe_bdev(b))

    def view_names(self):
        """The names of the member views the listing holds (clones.is_view_bdev)."""
        return sorted(n for n, b in self.bdevs.items() if clones.is_view_bdev(b))

    def stripe(self, name, refresh=False):
        """The stripe's dnv_stripe_get object (read once per probe), or None: with no RPC when
        the listing holds no bdev of that name."""
        if refresh or name not in self._stripes:
            if not refresh and name not in self.bdevs:
                return None
            st = self.c.get_stripe(name)
            self._stripes[name] = st
            if st is None:
                self.bdevs.pop(name, None)
        return self._stripes.get(name)

    def note_stripe(self, name, st):
        """A stripe's status object as an RPC answered it (a create); returns it."""
        self._stripes[name] = st
        return st

    def forget_stripe(self, name):
        """A stripe deleted: gone from the listing and the cache."""
        self._stripes.pop(name, None)
        self.bdevs.pop(name, None)


class FencePass:
    """The fences of one pass: confirmation times per leg, failures per leg."""

    def __init__(self, legs):
        self.legs = list(legs)
        self.confirm = {}
        self.failed = {}

    @property
    def last_confirm(self):
        return max(self.confirm.values()) if self.confirm else None

    @property
    def all_confirmed(self):
        return bool(self.legs) and all(lg in self.confirm for lg in self.legs)


def _default_fence(dn_node, leg, term, new_host_nqn, old_host_nqn):
    from . import dn as dn_mod   # imported when first needed (it imports the harness)
    return dn_mod.fence(dn_node, leg, term, new_host_nqn, old_host_nqn)


def _default_log(fmt, *args):
    try:
        import common   # the mirror harness's (sys.path set by the package)
        common.log(fmt, *args)
    except ImportError:
        pass


# -- the agent ----------------------------------------------------------------------------------

class CnAgent:
    """The agent of one CN process.

    name: the CN process ('cn_a'); client: its rpc.RecordingClient (actor AGENT); store: its
    node.CnStore. Options:
      report(sp, kind, obj_id, slice=None)  the worker's report hook (model.Record.report)
      fence(dn_node, leg, term, new_host, old_host)  the DN's fence (default dn.fence)
      dn_nodes             dict or callable: DN id (16 hex digits) -> the fence's dn_node
      responder_factory(mirror, provider)  starts a data-bitmap responder thread
                           (world.World.add_responder bound to this CN); default: a
                           bitmap.Responder over client_factory() if given, else none
      client_factory       makes a client for a responder thread
      hostaddr             'auto' (the CN's address when it is not 127.0.0.1), None or an
                           address: bdev_nvme_attach_controller's hostaddr
      grace_s              the sweep's grace for orphans
      fence_every_pass     call the fence on every pass (the design's rule), or only while a
                           leg needs attaching or the term is not served yet
      conn_reset(addr, port)  abort this CN process's own TCP connections to addr:port (on a
                           CN host: ss -K of its dnv_tgt's sockets); the hydrator's answer to a
                           silent source path (clones.SRC_KATO_S), decision row 73; None: none
      parallel             for a pool of several slices, overlap the calls of the steps
                           that have one per DN, per leg or per slice (the fence at each DN,
                           the leg attaches, steps 7 to 10 of each slice unless one re-stacks;
                           see _parallel); off, everything runs in the converge's thread, as
                           at one slice always. The World's agents have it on (new_agent)
      sleep                time.sleep (tests replace it)
    """

    def __init__(self, name, client, store, report=None, fence=None, dn_nodes=None,
                 responder_factory=None, client_factory=None, hostaddr='auto', grace_s=30.0,
                 lease_margin_s=LEASE_MARGIN_S, release_deadline_ms=RELEASE_DEADLINE_MS,
                 restack_deadline_ms=RESTACK_DEADLINE_MS, fence_every_pass=True,
                 parallel=False, sleep=time.sleep, poll_s=0.2, log=None, conn_reset=None):
        self.name = name
        self.conn_reset = conn_reset
        self.c = client
        self.store = store
        self.cluster = store.cluster
        self.cn = store.cn
        self.report_fn = report
        self.fence_fn = fence or _default_fence
        self.dn_nodes = dn_nodes
        self.responder_factory = responder_factory
        self.client_factory = client_factory
        self.hostaddr = hostaddr
        self.grace_s = grace_s
        self.lease_margin_s = lease_margin_s
        self.release_deadline_ms = release_deadline_ms
        self.restack_deadline_ms = restack_deadline_ms
        self.fence_every_pass = fence_every_pass
        self.parallel = parallel
        self._sleep = sleep
        self.poll_s = poll_s
        self.log = log or _default_log
        self.rows = node.Rows()          # the last converge's rows
        self.reports = []                # every report: (sp, kind, id, slice)
        self.timeline = []               # {'sp', 'event', 'mono', ...} (takeover timings)
        self.hooks = {}                  # event -> fn(entry): a test's callback, run in place
        self.responders = {}             # mirror -> responder thread
        self._prompt = set()             # names a syncup change dropped: no grace
        self.deposed = {}                # sp -> monotonic time of the fence watch's teardown
        self._waits = None               # a converge's opens waiting for their lease (step 13)
        self._given = {}                 # (sp, cntlr, term) -> leg ids given to a start/create
        self.barriers = {}               # gate -> a snapshot barrier this agent holds

    def __repr__(self):
        return 'CnAgent(%s)' % self.name

    # -- syncups --------------------------------------------------------------------------------

    def apply_cn(self, syncup):
        """The SyncupCn (revision gate); returns 'new', 'same' or 'newer'."""
        return self.store.put_cn(syncup)

    def apply_cntlr(self, syncup):
        """A SyncupCntlr (term gate, then revision gate). What it no longer wants compared with
        the held one is removed by the next converge without the sweep's grace."""
        old = self.store.get_cntlr(syncup['sp'], syncup['cntlr'])
        res = self.store.put_cntlr(syncup)
        self._note_removed(old, syncup)
        return res

    def drop_cntlr(self, sp, cntlr):
        """The cntlr is no longer this CN's (its pool deleted, or the cntlr moved): its objects
        go at the next converge, at once."""
        old = self.store.get_cntlr(sp, cntlr)
        self._note_removed(old, None)
        return self.store.drop_cntlr(sp, cntlr)

    def apply(self, syncup_cn, cntlrs):
        """The CN's whole desired state: its SyncupCn and every SyncupCntlr; a held cntlr not
        in cntlrs is dropped. Returns {(sp, cntlr): result}."""
        out = {}
        if syncup_cn is not None:
            out['cn'] = self.apply_cn(syncup_cn)
        keep = set()
        for s in cntlrs:
            out[(s['sp'], s['cntlr'])] = self.apply_cntlr(s)
            keep.add((s['sp'], s['cntlr']))
        for s in self.syncups():
            if (s['sp'], s['cntlr']) not in keep:
                self.drop_cntlr(s['sp'], s['cntlr'])
                out[(s['sp'], s['cntlr'])] = 'dropped'
        return out

    def syncups(self):
        """Every held SyncupCntlr, by (sp, cntlr)."""
        return sorted((s for s in self.store.cntlrs() if s), key=lambda s: (s['sp'], s['cntlr']))

    def _note_removed(self, old, new):
        for ns in removed_objects(self.cluster, self.cn, old, new).values():
            self._prompt.update(ns)

    # -- small tools ----------------------------------------------------------------------------

    def _lab(self, s, what=''):
        return 'pool %s%s' % (s.get('pool') or s['sp'], (' ' + what) if what else '')

    def _event(self, sp, event, **kw):
        """A timeline entry; a test hook of the event (hooks[event](entry)) runs right here, in
        the agent's thread, so that it sees the step's state and holds the agent meanwhile
        (flows_m5 snapshots a deposed node's legs at 'frozen' and 'detaching'; the Go port has
        no hooks)."""
        e = {'sp': sp, 'event': event, 'mono': round(time.monotonic(), 6),
             't': round(time.time(), 6)}
        e.update(kw)
        self.timeline.append(e)
        fn = self.hooks.get(event)
        if fn is not None:
            fn(e)

    def _before(self, sp, event, **kw):
        """A test hook (hooks['before_' + event](entry)) run right before the RPC whose
        success the timeline's event will record, with no timeline entry of its own: a test
        reads its counters on both sides of the RPC (legflows.FillWatch). Nothing without a
        hook."""
        fn = self.hooks.get('before_' + event)
        if fn is not None:
            e = {'sp': sp, 'event': event, 'mono': round(time.monotonic(), 6),
                 't': round(time.time(), 6)}
            e.update(kw)
            fn(e)

    def _report(self, sp, kind, obj_id, slc=None):
        """Report an object made (after the made file has it). The worker's hook gets ints."""
        self.reports.append((sp, kind, obj_id, slc))
        if self.report_fn is not None:
            self.report_fn(names.id_of(sp), kind, names.id_of(obj_id),
                           None if slc is None else names.id_of(slc))

    def _parallel_ok(self, s):
        """Whether pool s's steps with one call per DN, leg or slice overlap them (the parallel
        option, a pool of several slices)."""
        return bool(self.parallel) and len(s.get('slices') or ()) > 1

    def _parallel(self, jobs, width=PARALLEL_WIDTH):
        """Run the callables of jobs on at most width helper threads; their results in jobs'
        order. Each helper runs its jobs under one lock of this step and calls the target over
        a twin of the agent's client (rpc.RecordingClient.twinned) that releases the lock while
        a call waits for its answer: the jobs' own code (rows, the probe's cache, the node's
        files, reports, events and their hooks) runs one at a time, only their RPCs overlap. The
        first exception of a job (WriteRefused before any other) is raised once every job
        ended."""
        jobs = list(jobs)
        if not jobs:
            return []
        results = [None] * len(jobs)
        errors = [None] * len(jobs)
        todo = list(range(len(jobs)))
        mu = threading.Lock()

        def helper():
            with self.c.twinned(unlock=mu):
                with mu:
                    while todo:
                        i = todo.pop(0)
                        try:
                            results[i] = jobs[i]()
                        except BaseException as e:  # noqa: BLE001 - raised below
                            errors[i] = e
        threads = [threading.Thread(target=helper, name='%s-step-%d' % (self.name, k),
                                    daemon=True)
                   for k in range(min(width, len(jobs)))]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        _raise_first(errors)
        return results

    def _poll(self, fn, timeout):
        """fn() until it is true, every poll_s, at most timeout seconds; its last value."""
        n = max(1, int(timeout / self.poll_s) + 1)
        v = fn()
        for _ in range(n):
            if v:
                return v
            self._sleep(self.poll_s)
            v = fn()
        return v

    def _dn_node(self, dn_id):
        if self.dn_nodes is None:
            return dn_id
        if callable(self.dn_nodes):
            return self.dn_nodes(dn_id)
        if dn_id in self.dn_nodes:
            return self.dn_nodes[dn_id]
        return self.dn_nodes.get(names.id_of(dn_id))

    def _hostaddr(self, s):
        if self.hostaddr != 'auto':
            return self.hostaddr
        cn = self.store.get_cn() or {}
        addr = cn.get('addr') or (s.get('listen') or {}).get('addr')
        return addr if addr and addr != '127.0.0.1' else None

    def _served(self, sp, cntlr, term):
        d = self.store.read(self.store.term_file(sp, cntlr)) or {}
        return int(d.get('term', -1)) == int(term) and bool(d.get('served'))

    def _mark_served(self, sp, cntlr, term):
        self.store.write(self.store.term_file(sp, cntlr),
                         {'term': int(term), 'served': True, 'served_at': round(time.time(), 3)})

    def _volumes_by_id(self, s):
        return {v['id']: v for v in s.get('volumes') or ()}

    def _pool_objects(self, sp, P):
        """{kind: [names]} of the in-memory objects and stores of pool sp on this CN."""
        spi = names.id_of(sp)
        out = {k: [] for k in ('gates', 'stripes', 'stores', 'views', 'concats', 'mirrors',
                               'ctrlrs')}
        for kind, src in (('gates', P.gates), ('stripes', P.stripe_names()),
                          ('mirrors', P.mirrors), ('concats', P.concats),
                          ('ctrlrs', P.ctrlrs), ('stores', P.stores),
                          ('views', P.view_names())):
            for name in sorted(src):
                if owner_of(self.cluster, self.cn, kind, name) == spi:
                    out[kind].append(name)
        return out

    # -- responders -----------------------------------------------------------------------------

    def _ensure_responder(self, mirror, provider, rows):
        r = self.responders.get(mirror)
        if r is not None and r.is_alive():
            return r
        if self.responder_factory is not None:
            r = self.responder_factory(mirror, provider)
        elif self.client_factory is not None:
            r = bitmap.Responder(self.client_factory, mirror, provider)
            r.start()
        else:
            rows.pending(mirror + ' responder', 'no responder: the agent has no client factory')
            return None
        self.responders[mirror] = r
        return r

    def stop_responders(self, sp=None, mirrors=None):
        """Stop the responders of the named mirrors, of pool sp, or all of them."""
        spi = None if sp is None else names.id_of(sp)
        for m in list(self.responders):
            if mirrors is not None and m not in mirrors:
                continue
            if spi is not None and owner_of(self.cluster, self.cn, 'mirrors', m) != spi:
                continue
            r = self.responders.pop(m)
            try:
                r.stop()
            except Exception:  # noqa: BLE001 - a dead thread is fine
                pass

    # -- the converge ---------------------------------------------------------------------------

    def converge(self):
        """One pass over every held cntlr syncup, then the sweep. Returns the rows."""
        rows = node.Rows()
        try:
            P = Probe(self.c)
        except lrpc.WriteRefused:
            raise
        except Exception as e:  # noqa: BLE001 - a dead process: one row
            rows.error(self.name, 'probe failed: %s' % lrpc.err_text(e))
            self.rows = rows
            return rows
        syncups = self.syncups()
        owners = nqn_owners(syncups, P.subsystems)
        self._waits = []
        try:
            for s in syncups:
                if not self._guarded(s, P, rows, self._converge_cntlr, s, P, rows, owners):
                    self.rows = rows
                    return rows
            waits = sorted(self._waits, key=lambda x: x[0])
            self._waits = None
            for until, s, attached, info in waits:
                if not self._guarded(s, P, rows, self._serve, s, P, rows, attached, until,
                                     info):
                    self.rows = rows
                    return rows
        finally:
            self._waits = None
        # the hydrators of the pools this CN no longer serves as primary (a pool deleted,
        # a cntlr dropped) stop before the sweep unloads their stores
        clones.stop_others(self, {s['sp'] for s in syncups if s.get('role') == PRIMARY})
        try:
            self._sweep(syncups, P, rows)
        except lrpc.WriteRefused:
            raise
        except Exception as e:  # noqa: BLE001
            rows.error(self.name + ' sweep', 'sweep stopped: %s' % lrpc.err_text(e))
        self.rows = rows
        return rows

    def _guarded(self, s, P, rows, fn, *args):
        """fn(*args) for pool s's syncup: an exception is that pool's error row and the pass
        goes on (True), after a probe that fails it ends (False)."""
        try:
            fn(*args)
        except lrpc.WriteRefused:
            raise
        except Exception as e:  # noqa: BLE001 - the pass goes on with the other pools
            rows.error(self._lab(s), 'converge stopped: %s' % lrpc.err_text(e))
            try:
                P.refresh()
            except lrpc.WriteRefused:
                raise
            except Exception as e2:  # noqa: BLE001
                rows.error(self.name, 'probe failed: %s' % lrpc.err_text(e2))
                return False
        return True

    def _converge_cntlr(self, s, P, rows, owners):
        sp, ct, t = s['sp'], s['cntlr'], int(s['term'])
        held = self.store.term(sp, ct)
        if held is not None and t < held:
            rows.error(self._lab(s, 'term'), 'syncup term %d below the stored term %d: refused'
                       % (t, held))
            return
        reasons = self._old_stack(s, P, held)
        if reasons:
            rows.pending(self._lab(s, 'old stack'), '%s: deposed teardown first'
                         % '; '.join(reasons))
            ok = self._teardown(sp, P, rows, orderly=False, freeze=True, s=s)
            P.refresh()
            if not ok:
                rows.error(self._lab(s, 'old stack'), 'not torn down: nothing built under term %d'
                           % t)
                return
        if held is None or t > held:
            self.store.raise_term(sp, ct, t)
            self._event(sp, 'term', term=t)
        rows.ok(self._lab(s, 'term'), 'term %d' % t)
        if s['role'] == PRIMARY:
            self._primary(s, P, rows, owners)
        else:
            self._standby(s, P, rows, owners)

    def _old_stack(self, s, P, held):
        """Why the pool's stack on this CN is not of the syncup's term ([] if it is, or if there
        is none). The pool's stripes are part of it: a stripe a gate held at a deposed
        teardown outlives the stores, its members closed, and the bring-up never adopts nor
        deletes it (stripe DESIGN 15, point 13), so it alone keeps the stack old until the
        deposed teardown runs again (the gate's release, the stripe's delete)."""
        objs = self._pool_objects(s['sp'], P)
        stack = [n for k in ('ctrlrs', 'mirrors', 'concats', 'stores', 'stripes', 'views')
                 for n in objs[k]]
        if not stack:
            return []
        if s['role'] != PRIMARY:
            return ['a standby holds %d stack objects (%s ...)' % (len(stack), stack[0])]
        t = int(s['term'])
        out = []
        if held is None:
            out.append('no term file')
        elif held < t:
            out.append('built under term %d' % held)
        for m in objs['mirrors']:
            st = P.mirrors[m]
            lease = st.get('lease') or {}
            if st.get('term') != t or (lease.get('term') not in (None, t)):
                out.append('mirror %s at term %s' % (m, st.get('term')))
            elif st.get('state') == 'frozen' or lease.get('held') is False:
                out.append('mirror %s %s, lease held %s' % (m, st.get('state'), lease.get('held')))
        return out

    # -- step 4 and the standby -----------------------------------------------------------------

    def _standby(self, s, P, rows, owners):
        clones.stop(self, s['sp'])      # a former primary's hydrator ends here
        layers = layers_of(STANDBY, s['level'])
        ready = self._host_side(s, P, rows, owners, layers, primary=False)
        for ss, ns in ready:
            gname = names.gate_of(self.cluster, self.cn, s['sp'], ss, ns)
            g = P.gate(gname)
            if g is not None and g.get('state') != 'no_base':
                self._release_gate(gname, P, rows)
        self._set_ana(s, P, rows, ready, 'inaccessible')

    def _host_side(self, s, P, rows, owners, layers, primary):
        """Subsystems, gates, namespaces, listeners, hosts. Returns [(ss, ns)] whose gate and
        namespace are in place."""
        ready = []
        if SUBSYSTEM not in layers:
            return ready
        for ss in s.get('subsystems') or ():
            nqn = ss['nqn']
            owner = owners.get(nqn)
            if owner is not None and owner['sp'] != s['sp']:
                rows.error(nqn, 'NQN %s is pool %s\'s: nothing built under it'
                           % (nqn, owner.get('pool') or owner['sp']))
                continue
            sub = self._subsystem(s, ss, P, rows)
            if sub is None:
                continue
            if NAMESPACES in layers:
                for ns in ss.get('namespaces') or ():
                    if self._namespace(s, ss, ns, P, rows, primary):
                        ready.append((ss, ns))
            self._listener(s, ss, P, rows)
            self._hosts(s, ss, P, rows)
        return ready

    def _subsystem(self, s, ss, P, rows):
        nqn = ss['nqn']
        lo, hi = s['cntlid']
        sub = P.subsystem(nqn)
        if sub is not None:
            if sub.get('model_number') != names.MODEL or sub.get('allow_any_host'):
                rows.error(nqn, 'a foreign subsystem holds the NQN (model %r, allow_any_host %r):'
                           ' not touched' % (sub.get('model_number'), sub.get('allow_any_host')))
                return None
            diff = []
            if sub.get('serial_number') != ss['serial']:
                diff.append('serial %s, want %s' % (sub.get('serial_number'), ss['serial']))
            if (sub.get('min_cntlid'), sub.get('max_cntlid')) != (lo, hi):
                diff.append('cntlid %s-%s, want %d-%d' % (sub.get('min_cntlid'),
                                                         sub.get('max_cntlid'), lo, hi))
            if diff:
                # P-50: the same NQN under a new ss id (or a new cntlid slot): made again; the
                # gates stay. Not while a gate of it holds IO.
                busy = [n.get('bdev_name') for n in sub.get('namespaces') or ()
                        if not gate_idle(P.gate(n.get('bdev_name')))]
                if busy:
                    rows.pending(nqn, 'to be made again (%s); gates %s hold IO'
                                 % ('; '.join(diff), ', '.join(busy)))
                    return None
                self.c.nvmf_delete_subsystem(nqn)
                P.subsystem(nqn, refresh=True)
                rows.ok(nqn, 'deleted to be made again: %s' % '; '.join(diff))
                sub = None
        if sub is None:
            self.c.nvmf_create_subsystem(nqn, serial_number=ss['serial'],
                                         model_number=names.MODEL, allow_any_host=False,
                                         ana_reporting=True, min_cntlid=lo, max_cntlid=hi,
                                         max_namespaces=names.MAX_NAMESPACES)
            sub = P.subsystem(nqn, refresh=True)
            rows.ok(nqn, 'created (serial %s, cntlid %d-%d)' % (ss['serial'], lo, hi))
        else:
            rows.ok(nqn, 'present')
        return sub

    def _namespace(self, s, ss, ns, P, rows, primary):
        sp, t = s['sp'], int(s['term'])
        nqn = ss['nqn']
        gname = names.gate_of(self.cluster, self.cn, sp, ss, ns)
        transfer = ss.get('transfer') is not None
        vol = self._volumes_by_id(s).get(ns['td'])
        if vol is None:
            rows.error(gname, 'namespace %d names volume %s, which the syncup lacks'
                       % (ns['idx'], ns['td']))
            return False
        num_blocks = sz.volume_blocks(vol['size'])
        if not P.gate_module:
            rows.error(gname, 'this dnv_tgt has no dnv_gate module')
            return False
        # a transfer's gate has a bdev UUID of its own (names.xfer_gate_uuid)
        guuid = names.xfer_gate_uuid(self.cluster, sp, ss['id']) if transfer else ns['uuid']
        g = P.gate(gname)
        if g is None:
            self.c.dnv_gate_create(gname, num_blocks, uuid=guuid, block_size=GATE_BLOCK_SIZE,
                                   hold_on_error=True, hold_deadline_ms=s.get('hold_ms'),
                                   hold_sc=GATE_HOLD_SC, queue_limit=GATE_QUEUE_LIMIT,
                                   lease_group=s['lease_group'] if primary else None,
                                   lease_term=t if primary else None)
            g = P.gate(gname, refresh=True)
            rows.ok(gname, 'created (%d blocks, uuid %s)' % (num_blocks, guuid))
            if transfer:
                # R24: a transfer's gate is never in mode pass; a read-only attach
                # refuses pass, so the mode comes first, before any base
                self.c.dnv_gate_set_mode(gname, 'fail_writes')
                g = P.gate(gname, refresh=True)
                rows.ok(gname, 'a transfer\'s export: mode fail_writes')
        else:
            bad = []
            if not same_hex(g.get('uuid'), guuid):
                bad.append('uuid %s, want %s' % (g.get('uuid'), guuid))
            if g.get('num_blocks') != num_blocks:
                bad.append('num_blocks %s, want %d' % (g.get('num_blocks'), num_blocks))
            if g.get('block_size', GATE_BLOCK_SIZE) != GATE_BLOCK_SIZE:
                bad.append('block_size %s' % g.get('block_size'))
            if bad:
                rows.error(gname, 'another identity (%s): not touched' % '; '.join(bad))
                return False
        if primary:
            lease = (g or {}).get('lease') or {}
            if lease.get('group') != s['lease_group'] or lease.get('term') != t:
                res = self.c.dnv_gate_set_lease(gname, lease_group=s['lease_group'], lease_term=t)
                g = P.gate(gname, refresh=True)
                if isinstance(res, dict) and res.get('lost'):
                    rows.error(gname, 'the lease of %s term %d is lost' % (s['lease_group'], t))
                    return False
            elif lease.get('lost'):
                rows.error(gname, 'the lease of %s term %d is lost' % (s['lease_group'], t))
                return False
        sub = P.subsystem(nqn)
        cur = {n.get('nsid'): n for n in sub.get('namespaces') or ()}.get(ns['idx'])
        if cur is not None and cur.get('bdev_name') != gname:
            rows.error(gname, 'nsid %d of %s is %s' % (ns['idx'], nqn, cur.get('bdev_name')))
            return False
        if cur is None:
            self.c.nvmf_subsystem_add_ns(nqn, gname, nsid=ns['idx'], uuid=ns['uuid'],
                                         nguid=ns['nguid'], anagrpid=ns['idx'])
            P.subsystem(nqn, refresh=True)
            rows.ok(gname, 'namespace %d of %s (ANA group %d)' % (ns['idx'], nqn, ns['idx']))
        else:
            bad = []
            if cur.get('uuid') is not None and not same_hex(cur['uuid'], ns['uuid']):
                bad.append('uuid %s' % cur['uuid'])
            if cur.get('nguid') is not None and not same_hex(cur['nguid'], ns['nguid']):
                bad.append('nguid %s' % cur['nguid'])
            if cur.get('anagrpid') not in (None, ns['idx']):
                bad.append('anagrpid %s' % cur['anagrpid'])
            if bad:
                rows.error(gname, 'namespace %d of %s has %s' % (ns['idx'], nqn, '; '.join(bad)))
                return False
            rows.ok(gname, 'namespace %d of %s' % (ns['idx'], nqn))
        return True

    def _listener(self, s, ss, P, rows):
        nqn = ss['nqn']
        addr, port = s['listen']['addr'], s['listen']['port']
        if status.ana_states(P.listeners(nqn), addr, port) is None:
            self.c.nvmf_subsystem_add_listener(nqn, addr, port, ana_state='inaccessible')
            P.listeners(nqn, refresh=True)
            rows.ok(nqn + ' listener', '%s:%s, inaccessible' % (addr, port))

    def _hosts(self, s, ss, P, rows):
        nqn = ss['nqn']
        sub = P.subsystem(nqn)
        have = status.hosts_of(sub)
        want = list(ss.get('hosts') or ())
        changed = False
        for h in want:
            if h not in have:
                self.c.nvmf_subsystem_add_host(nqn, h)
                changed = True
                rows.ok(nqn + ' host', 'added %s' % h)
        extra = [h for h in have if h not in want]
        if extra:
            busy = [n.get('bdev_name') for n in sub.get('namespaces') or ()
                    if not gate_idle(P.gate(n.get('bdev_name')))]
            if busy:
                rows.pending(nqn + ' host', 'removal of %s waits: gates %s hold IO'
                             % (', '.join(extra), ', '.join(busy)))
            else:
                for h in extra:
                    self._remove_host(nqn, h, rows)
                changed = True
        if changed:
            P.subsystem(nqn, refresh=True)

    def _remove_host(self, nqn, host, rows):
        """nvmf_subsystem_remove_host, then a poll until no controller of host is left. SPDK
        answers a timeout_ms that ran out with -32603 "Timeout reached during host removal"
        (polled through, as the DN agent does), and a host already off the list with -32603
        "Internal error": a re-read of the subsystem that no longer lists the host is done
        too; any other answer raises."""
        try:
            self.c.nvmf_subsystem_remove_host(nqn, host, timeout_ms=REMOVE_HOST_TIMEOUT_MS)
        except RpcError as e:
            if lrpc.is_remove_host_timeout(e) or lrpc.is_errno(e, errno.ETIMEDOUT):
                self.log('%s: removal of %s from %s timed out; polling its controllers',
                         self.name, host, nqn)
            else:
                sub = self.c.get_subsystem(nqn)
                if sub is None:
                    rows.ok(nqn + ' host', '%s: the subsystem is gone' % host)
                    return
                if host in status.hosts_of(sub):
                    raise
        gone = self._poll(lambda: not [x for x in status.controllers(self.c, nqn)
                                       if x.get('hostnqn') == host], REMOVE_HOST_POLL_S)
        if gone:
            rows.ok(nqn + ' host', 'removed %s' % host)
        else:
            rows.error(nqn + ' host', '%s removed, but its controllers remain' % host)

    def _set_ana(self, s, P, rows, ready, state):
        """The listener's state for the group of each namespace in ready, where it differs."""
        addr, port = s['listen']['addr'], s['listen']['port']
        done = []
        for ss, ns in ready:
            nqn = ss['nqn']
            states = status.ana_states(P.listeners(nqn), addr, port)
            if states is None:
                continue
            if states.get(ns['idx']) != state:
                self.c.nvmf_subsystem_listener_set_ana_state(nqn, addr, port, state,
                                                             anagrpid=ns['idx'])
                P.listeners(nqn, refresh=True)
                done.append((nqn, ns['idx']))
                rows.ok('%s group %d' % (nqn, ns['idx']), 'ANA %s' % state)
        return done

    # -- the primary ----------------------------------------------------------------------------

    def _primary(self, s, P, rows, owners):
        sp = s['sp']
        layers = layers_of(PRIMARY, s['level'])
        if STORES not in layers:
            snapshots.not_at_level(self, s, rows)       # no take without a store
            # a level without stores (a jump below no_clone, as far as disable): the
            # hydrator stops before any return below, ahead of the unload it would refuse
            clones.stop(self, s['sp'])
        ready = self._host_side(s, P, rows, owners, layers, primary=True)
        parked = [(ss, ns) for ss, ns in ready if ns.get('parked')]
        if OPTIMIZED not in layers:
            self._set_ana(s, P, rows, ready, 'inaccessible')
        elif parked:
            # a parked namespace: its group inaccessible first, so that the target fails new
            # IO, then its gate fail_all (_attach_gates) for what was already past it
            self._set_ana(s, P, rows, parked, 'inaccessible')
        if BASES not in layers:
            for ss, ns in ready:
                self._release_gate(names.gate_of(self.cluster, self.cn, sp, ss, ns), P, rows)
        if LEGS not in layers:
            return
        fence = self._fence(s, P, rows)
        leg_bdevs = self._attach_legs(s, P, rows, fence)
        if MIRRORS not in layers:
            return
        if STORES in layers and clones.clones_of(s):
            # step 6b: a clone's source and views before any store loads (a takeover in
            # mid-clone: its esnap clones open, not degraded)
            clones.sources(self, s, P, rows)
        ups = {}
        slices = list(s.get('slices') or ())
        if self._parallel_ok(s) and not any(self._gone_members(s, slc, P, layers)
                                            for slc in slices):
            # steps 7 to 10 of every slice at once: the slices share nothing below the
            # stripes, which wait for all of them, as the gates do; a re-stack (it suspends the
            # pool's gates and deletes its stripes) keeps the slices one after the other
            done = self._parallel([functools.partial(self._slice, s, slc, P, rows, layers,
                                                     leg_bdevs) for slc in slices])
            for slc, up in zip(slices, done):
                ups[slc['id']] = up
        else:
            for slc in slices:
                ups[slc['id']] = self._slice(s, slc, P, rows, layers, leg_bdevs)
        if STORES not in layers:
            return
        bases = self._volumes(s, P, rows, ups)
        bases.update(snapshots.converge_pool(self, s, P, rows, ups))    # step 11b
        attached = self._attach_gates(s, P, rows, bases, ready, layers)
        if attached:
            self._event(sp, 'gates_attached', count=len(attached))
        if clones.active_level(s['level']):
            clones.converge(self, s, P, rows, bases)        # hydrate, then detach
        else:
            clones.stop(self, sp)
        self._open(s, P, rows, attached, fence, ups)
        for slc in s.get('slices') or ():
            r = (ups.get(slc['id']) or {}).get('restack')
            if r and slc['id'] in ups and not ups[slc['id']].get('store'):
                self._restack_abort(s, slc, P, rows, r)

    # step 5
    def _fence(self, s, P, rows):
        sp, ct, t = s['sp'], s['cntlr'], int(s['term'])
        legs = [lg for slc in s.get('slices') or () for g in slc['groups'] for lg in g['legs']]
        fp = FencePass([lg['id'] for lg in legs])
        if not self.fence_every_pass and self._served(sp, ct, t) and all(
                P.ctrlr(names.leg_ctrlr(self.cluster, self.cn, sp, lg['id'])) for lg in legs):
            return fp

        def one(dn_id, leg_id):
            # (True, the answer) or (False, the error's text: P-63, not attached)
            try:
                return True, self.fence_fn(self._dn_node(dn_id), leg_id, t, s['host_nqn'], None)
            except lrpc.WriteRefused:
                raise
            except Exception as e:  # noqa: BLE001 - P-63: not attached
                return False, lrpc.err_text(e)
        per_dn = None
        if len(s.get('slices') or ()) > 1:
            # one call per DN and pass, for its first provisioned leg; the DN fences every
            # leg subsystem of the pool it lists, and each of its legs takes that answer
            first = {}
            for lg in legs:
                if lg.get('provisioned', True):
                    first.setdefault(lg['dn'], lg['id'])
            dns = list(first)
            if self._parallel_ok(s) and len(dns) > 1:
                done = _threaded([functools.partial(one, d, first[d]) for d in dns])
            else:
                done = [one(d, first[d]) for d in dns]
            per_dn = dict(zip(dns, done))
        for lg in legs:
            label = 'leg %s fence' % lg['id']
            if not lg.get('provisioned', True):
                fp.failed[lg['id']] = 'side not provisioned'
                rows.pending(label, 'side %s on dn %s not provisioned' % (lg.get('side'),
                                                                         lg['dn']))
                continue
            ok, res = one(lg['dn'], lg['id']) if per_dn is None else per_dn[lg['dn']]
            if not ok:
                fp.failed[lg['id']] = res
                rows.error(label, 'dn %s: %s' % (lg['dn'], res))
                continue
            fp.confirm[lg['id']] = confirm_time(res)
            rows.ok(label, 'confirmed by dn %s for term %d' % (lg['dn'], t))
        if fp.confirm:
            self._event(sp, 'fence_confirmed', last=fp.last_confirm, legs=len(fp.confirm),
                        all=fp.all_confirmed)
        return fp

    # step 6
    def _attach_legs(self, s, P, rows, fence):
        """{leg id: leg bdev} of the legs attached (existing or new). Over several slices with
        the parallel option, the legs' calls overlap (_parallel)."""
        sp = s['sp']
        out = {}
        new = []
        hostaddr = self._hostaddr(s)

        def one(lg):
            cname = names.leg_ctrlr(self.cluster, self.cn, sp, lg['id'])
            bname = names.leg_bdev(self.cluster, self.cn, sp, lg['id'])
            nqn = names.leg_nqn(self.cluster, sp, lg['id'])
            e = P.ctrlr(cname)
            if e is not None:
                bad = self._ctrlr_problems(e, nqn, s['host_nqn'])
                if bad:
                    rows.error(cname, 'another controller (%s): not touched' % bad)
                    return
                if P.bdev(bname) is None and P.bdev(bname, refresh=True) is None:
                    states = [x.get('state') for x in e.get('ctrlrs') or ()]
                    rows.pending(cname, 'no namespace bdev %s (controller %s)'
                                 % (bname, states))
                    return
                out[lg['id']] = bname
                return
            if lg['id'] not in fence.confirm:
                rows.pending(cname, 'not attached: no fence confirmation (%s)'
                             % fence.failed.get(lg['id'], 'not fenced this pass'))
                return
            res = self.c.bdev_nvme_attach_controller(
                cname, lg['addr'], lg['port'], nqn, hostnqn=s['host_nqn'],
                hostaddr=hostaddr, **NVME_CTRLR_OPTS)
            P.ctrlr(cname, refresh=True)
            if bname not in (res or ()) and P.bdev(bname, refresh=True) is None:
                rows.error(cname, 'attached, but no bdev %s (got %s)' % (bname, res))
                return
            P.bdev(bname, refresh=True)
            out[lg['id']] = bname
            new.append(lg['id'])
            rows.ok(cname, 'attached %s:%s %s' % (lg['addr'], lg['port'], nqn))
        legs = [lg for slc in s.get('slices') or () for g in slc['groups'] for lg in g['legs']]
        if self._parallel_ok(s):
            self._parallel([functools.partial(one, lg) for lg in legs])
        else:
            for lg in legs:
                one(lg)
        if new:
            self._event(sp, 'legs_attached', count=len(new))
        return out

    @staticmethod
    def _ctrlr_problems(entry, nqn, host_nqn):
        for x in entry.get('ctrlrs') or ():
            trid = x.get('trid') or {}
            if trid.get('subnqn') not in (None, nqn):
                return 'subnqn %s' % trid.get('subnqn')
            h = (x.get('host') or {}).get('nqn')
            if h not in (None, '', host_nqn):
                return 'host %s' % h
        return None

    # steps 7 to 10 for one slice
    def _slice(self, s, slc, P, rows, layers, leg_bdevs):
        """Mirrors, concat, store, token-0 bitmaps, responders of one slice. Returns {'concat',
        'store' (None if the store is not up), 'mirrors', 'restack'}."""
        sp = s['sp']
        c, cn = self.cluster, self.cn
        groups = slc['groups']
        cname = names.slice_concat(c, cn, sp, slc['id'])
        lvs = names.slice_store(c, sp, slc['id'])
        mnames = [names.group_mirror(c, cn, sp, g['id']) for g in groups]
        out = {'concat': None, 'store': None, 'mirrors': [], 'restack': None}
        made = self.store.made(sp)
        created = [bool(g.get('created')) or m in made['groups'] for g, m in zip(groups, mnames)]
        created_count = 0
        for x in created:
            if not x:
                break
            created_count += 1
        store_created = bool(slc.get('store_created')) or lvs in made['stores']

        # a member that went away (a mirror stopped under its concat): re-stack in place
        cst = P.concat(cname)
        gone = self._gone_members(s, slc, P, layers)
        why = None
        if not gone and STORES in layers:
            # a clone lvol that loaded degraded while its source is back: the store loads
            # again under the same re-stack (clones.degraded_back)
            back = clones.degraded_back(self, s, slc, P)
            if back:
                gone = back
                why = 'clone lvols %s degraded with their source back' % ', '.join(back)
        if gone:
            out['restack'] = self._restack_begin(s, slc, P, rows, gone, why=why)
            cst = P.concat(cname)
            if cst is not None:
                # the store or the concat would not go: the gates are released instead
                return out

        started = []
        running = []
        for g, mname, was_created in zip(groups, mnames, created):
            ok = self._mirror(s, g, mname, was_created, P, rows, leg_bdevs, started)
            if not ok:
                break
            running.append(mname)
        out['mirrors'] = running
        if started:
            self._event(sp, 'mirrors_started', mirrors=list(started))
        # every group the loop reached is created now
        created_count = max(created_count, len(running))
        for mname in running:
            prov = bitmap.SliceProvider(lvs, cname, md_mirror=mnames[0])
            self._ensure_responder(mname, prov, rows)
        if CONCATS not in layers:
            return out

        have = None if cst is None else [m.bdev for m in bitmap.concat_layout(cst)]
        what, arg = concat_plan(have, running, mnames, store_created, created_count)
        if what == 'wait':
            rows.pending(cname, arg)
            return out
        if what == 'error':
            rows.error(cname, arg)
            return out
        align = sz.alignment(s['cluster_size'], s['region_size'])
        if what == 'create':
            self.c.dnv_concat_create(cname, arg, align)
            P.concat(cname, refresh=True)
            self._event(sp, 'concat', concat=cname)
            rows.ok(cname, 'created over %s' % ', '.join(arg))
        elif what == 'append':
            for m in arg:
                self.c.dnv_concat_append(cname, m)
                P.concat(cname, refresh=True)
                rows.ok(cname, 'appended %s' % m)
        else:
            rows.ok(cname, 'present')
        out['concat'] = cname
        if STORES not in layers:
            return out
        if not self._store(s, slc, cname, lvs, store_created, P, rows):
            return out
        out['store'] = lvs
        if started:
            self._token0(s, cname, lvs, mnames[0], started, P, rows)
            self._event(sp, 'token0', mirrors=list(started))
        return out

    # step 7, one group
    def _mirror(self, s, g, mname, was_created, P, rows, leg_bdevs, started):
        sp, t = s['sp'], int(s['term'])
        st = P.mirror(mname)
        legs = [leg_bdevs[lg['id']] for lg in g['legs'] if lg['id'] in leg_bdevs]
        if st is not None:
            if not same_hex(st.get('uuid'), g['uuid']):
                rows.error(mname, 'array %s, want %s: not touched' % (st.get('uuid'), g['uuid']))
                return False
            if st.get('state') != 'running' or st.get('term') != t:
                rows.pending(mname, 'state %s, term %s' % (st.get('state'), st.get('term')))
                return False
            if not was_created:
                # made by this process, its report lost: adopt
                self.store.add_made(sp, 'groups', mname)
                self._report(sp, 'group', g['id'])
            rows.ok(mname, 'running, term %d' % t)
            # 7b, 7c: the leg step by the legs' roles, and the rate (legs.py)
            leg_ops.step(self, s, g, mname, st, P, rows, leg_bdevs)
            return True
        opts = {'lease_ms': s.get('lease_ms'), 'deadline_ms': s.get('deadline_ms'),
                'rate_mib_s': s.get('rate_mib_s') or None}
        if was_created:
            if not legs:
                rows.pending(mname, 'no leg attached')
                return False
            # 7a: forced by a confirmation, or again without a refused joining leg
            res, given = leg_ops.start(self, s, g, mname, leg_bdevs, rows, opts)
            if res is None:
                return False
            started.append(mname)
            self._note_given(s, given)
            rows.ok(mname, 'started on %s, term %d' % (', '.join(leg_bdevs[x] for x in given),
                                                       t))
        else:
            if len(legs) != len(g['legs']):
                rows.pending(mname, 'to be created: %d of %d legs attached'
                             % (len(legs), len(g['legs'])))
                return False
            res = self.c.dnv_mirror_create(mname, legs, s['region_size'], t, s['lease_group'],
                                           uuid=g['uuid'], size=g['data_size'], wipe=True,
                                           **opts)
            self._note_given(s, [lg['id'] for lg in g['legs']])
            self.store.add_made(sp, 'groups', mname)
            self._report(sp, 'group', g['id'])
            rows.ok(mname, 'created on %s (%d bytes, term %d)' % (', '.join(legs),
                                                                 g['data_size'], t))
        if isinstance(res, dict) and res.get('name') == mname:
            P.mirrors[mname] = res
        else:
            P.mirror(mname, refresh=True)
        return True

    def _note_given(self, s, leg_ids):
        """Step 13's input: the legs a start or create of the syncup's term was given."""
        k = (s['sp'], s['cntlr'], int(s['term']))
        self._given.setdefault(k, set()).update(leg_ids)
        for x in [x for x in self._given if x[:2] == k[:2] and x[2] < k[2]]:
            del self._given[x]

    def _lease_legs(self, s, P):
        """The legs step 13 waits for: those given to a start or create of this term (this
        agent's memory), or, for an agent that started none itself (a restart while the term
        was not served yet), every leg that is a healthy slot of the pool's mirrors running
        at the term (each was given to their start)."""
        sp, t = s['sp'], int(s['term'])
        given = self._given.get((sp, s['cntlr'], t))
        if given:
            return set(given)
        out = set()
        for slc in s.get('slices') or ():
            for g in slc['groups']:
                st = P.mirror(names.group_mirror(self.cluster, self.cn, sp, g['id']))
                if not st or st.get('term') != t or st.get('state') != 'running':
                    continue
                healthy = {x.get('bdev') for x in st.get('legs') or ()
                           if x.get('state') == 'healthy'}
                for lg in g['legs']:
                    if names.leg_bdev(self.cluster, self.cn, sp, lg['id']) in healthy:
                        out.add(lg['id'])
        return out

    # step 9
    def _store(self, s, slc, cname, lvs, store_created, P, rows):
        sp = s['sp']
        cs = s['cluster_size']
        st = P.store(lvs)
        if st is not None:
            if st.get('base_bdev') not in (None, cname):
                rows.error(lvs, 'loaded on %s, want %s' % (st.get('base_bdev'), cname))
                return False
            if not store_created:
                self.store.add_made(sp, 'stores', lvs)
                self._report(sp, 'store', slc['id'])
        elif store_created:
            try:
                with self.c.timeout_at_least(store_load_timeout(slc['md_size'])):
                    res = self.c.bdev_lvol_load_lvstore(cname)
            except RpcError as e:
                what = ('no valid store (damaged or absent)' if lrpc.is_errno(e, errno.EILSEQ)
                        else 'load refused')
                rows.error(lvs, '%s on %s: %s' % (what, cname, lrpc.err_text(e)))
                return False
            if isinstance(res, dict) and res.get('name') not in (None, lvs):
                rows.error(lvs, '%s holds store %s: not served' % (cname, res.get('name')))
                return False
            self._event(sp, 'store_loaded', store=lvs)
            rows.ok(lvs, 'loaded (%s lvols)' % ((res or {}).get('lvols_opened')
                                               if isinstance(res, dict) else '?'))
        else:
            self.c.bdev_lvol_create_lvstore(cname, lvs, cluster_sz=cs, clear_method='none',
                                            md_size=slc['md_size'],
                                            max_growable_size=slc['max_growable_size'])
            self.store.add_made(sp, 'stores', lvs)
            self._report(sp, 'store', slc['id'])
            rows.ok(lvs, 'created on %s (md_size %d)' % (cname, slc['md_size']))
        st = P.store(lvs, refresh=True)
        if st is None:
            rows.error(lvs, 'not listed after its load or create')
            return False
        cst = P.concat(cname) or P.concat(cname, refresh=True)
        lay = bitmap.concat_layout(cst) if cst else []
        if lay and slc.get('md_inline'):
            # the metadata region is the head of member 0 (data group 0, md_size + D)
            if st.get('md_size') not in (None, slc['md_size']) or lay[0].size <= slc['md_size']:
                rows.error(lvs, 'md_size %s inline, want %d at the head of member 0 (%d bytes)'
                           % (st.get('md_size'), slc['md_size'], lay[0].size))
                return False
        elif lay and st.get('md_size') not in (None, lay[0].size):
            rows.error(lvs, 'md_size %s, but concat member 0 is %d' % (st.get('md_size'),
                                                                        lay[0].size))
            return False
        if cst:
            md = st.get('md_size') or slc['md_size']
            want = (int(cst['size']) - md) // cs
            if int(st.get('total_data_clusters', 0)) < want:
                if int(cst['size']) > slc['max_growable_size']:
                    rows.error(lvs, 'concat of %s bytes is past max_growable_size %d'
                               % (cst['size'], slc['max_growable_size']))
                    return False
                self.c.bdev_lvol_grow_lvstore(lvs_name=lvs)
                st = P.store(lvs, refresh=True)
                rows.ok(lvs, 'grown to %s data clusters (want %d)'
                        % (st.get('total_data_clusters'), want))
                if int(st.get('total_data_clusters', 0)) < want:
                    rows.pending(lvs, 'total_data_clusters %s, want %d'
                                 % (st.get('total_data_clusters'), want))
        return True

    # step 10
    def _token0(self, s, cname, lvs, md_mirror, started, P, rows):
        """Narrow the resync of the mirrors this pass started: the regions holding used
        clusters (the store's, through the concat's layout); the metadata mirror gets every
        region."""
        try:
            cst = P.concat(cname, refresh=True)
            lay = bitmap.concat_layout(cst)
            used = bitmap.used_clusters(self.c, lvs)
            regs = bitmap.slice_regions(used.ranges, lay, used.cluster_size, s['region_size'])
        except RpcError as e:
            rows.error(lvs + ' bitmaps', 'no used clusters: %s' % lrpc.err_text(e))
            return
        for m in started:
            mem = next((x for x in lay if x.bdev == m), None)
            if mem is None:
                continue
            n = bitmap.region_count_of(mem.size, s['region_size'])
            r = regs.get(m, set(range(n)))
            if m == md_mirror:
                r = range(n)
            try:
                bitmap.give(self.c, m, 0, n, r)
            except RpcError as e:
                rows.error(m + ' bitmap', 'token 0 refused: %s' % lrpc.err_text(e))
                continue
            rows.ok(m + ' bitmap', 'token 0: %d of %d regions' % (len(r), n))

    # in-place re-stack of a slice whose concat lost a member (converge_sweep (e))
    def _gone_members(self, s, slc, P, layers):
        """The members of slice slc's concat that went away (a mirror stopped under it: the
        slice re-stacks in place), [] if none or no concat."""
        cst = P.concat(names.slice_concat(self.cluster, self.cn, s['sp'], slc['id']))
        if cst is None or CONCATS not in layers:
            return []
        return [m.bdev for m in bitmap.concat_layout(cst) if m.state in GONE_MEMBER_STATES
                or m.bdev not in P.mirrors]

    def _restack_begin(self, s, slc, P, rows, gone, why=None):
        sp = s['sp']
        cname = names.slice_concat(self.cluster, self.cn, sp, slc['id'])
        lvs = names.slice_store(self.cluster, sp, slc['id'])
        deadline = time.monotonic() + self.restack_deadline_ms / 1000.0
        gates = [names.gate_of(self.cluster, self.cn, sp, ss, ns)
                 for ss in s.get('subsystems') or () for ns in ss.get('namespaces') or ()]
        suspended = []
        for gname in gates:
            g = P.gate(gname)
            if g is not None and g.get('state') in ('active', 'held'):
                try:
                    self.c.dnv_gate_suspend(gname, self.restack_deadline_ms, 'resume')
                    suspended.append(gname)
                except RpcError as e:
                    rows.error(gname, 'suspend for the re-stack: %s' % lrpc.err_text(e))
                P.gate(gname, refresh=True)
        rows.pending(cname, '%s: re-stacking the slice under suspended gates %s'
                     % (why or 'members %s gone' % ', '.join(gone),
                        ', '.join(suspended) or '(none)'))
        # the stripes over the slice's lvols go before its store (their gates are
        # suspended, none claims them); they are made again over the reloaded lvols with the
        # same name and UUID, which the gates' resume reopens. One that stays keeps the store.
        kept = [x for x in stripes.over_store(P, lvs)
                if owner_of(self.cluster, self.cn, 'stripes', x) == names.id_of(sp)
                and not stripes.delete(self, x, P, rows)]
        if kept:
            rows.pending(cname, 'not re-stacked: stripes %s not deleted' % ', '.join(kept))
            return {'deadline': deadline, 'gates': suspended}
        if P.store(lvs) is not None:
            clones.stop(self, sp)       # a hydrate call in flight refuses the unload
            self._unload(lvs, False, P, rows)
        if P.store(lvs) is None and P.concat(cname) is not None:
            self._delete_concat(cname, P, rows)
        return {'deadline': deadline, 'gates': suspended}

    def _restack_abort(self, s, slc, P, rows, r):
        """The re-stack did not come back: release the gates and set the listener inaccessible;
        the worker runs a takeover."""
        sp = s['sp']
        ready = []
        for ss in s.get('subsystems') or ():
            for ns in ss.get('namespaces') or ():
                gname = names.gate_of(self.cluster, self.cn, sp, ss, ns)
                if gname in r['gates']:
                    ready.append((ss, ns))
                    self._release_gate(gname, P, rows)
        self._set_ana(s, P, rows, ready, 'inaccessible')
        rows.error(names.slice_concat(self.cluster, self.cn, sp, slc['id']),
                   're-stack failed: gates released, listener inaccessible; a takeover is needed')

    # step 11
    def _volumes(self, s, P, rows, ups):
        """{td: base bdev} of the volumes ready for their gate."""
        sp = s['sp']
        slices = s.get('slices') or ()
        made = self.store.made(sp)
        out = {}
        for v in s.get('volumes') or ():
            td = v['id']
            if v.get('snapshot_of'):
                continue            # a snapshot volume: step 11b (snapshots.converge_pool)
            try:
                mib = lvol_size_mib(v['size'], len(slices))
            except ValueError as e:
                rows.error('volume %s' % td, str(e))
                continue
            ok = True
            for slc in slices:
                up = ups.get(slc['id']) or {}
                lvs = up.get('store')
                alias = names.volume_alias(self.cluster, sp, slc['id'], td)
                if lvs is None:
                    rows.pending(alias, 'store of slice %d not up' % slc['idx'])
                    ok = False
                    continue
                lv = P.lvols(lvs).get(alias)
                created = bool((v.get('created') or {}).get(slc['id'])) or alias in made['lvols']
                if created:
                    if lv is None:
                        rows.error(alias, 'created, but not in store %s' % lvs)
                        ok = False
                    elif v.get('clone') and not clones.lvol_ok(self, s, P, rows, v, alias):
                        ok = False          # a degraded esnap clone is no base
                    else:
                        rows.ok(alias, 'present')
                    continue
                if v.get('clone') and not v['clone'].get('detached'):
                    # step 11: an esnap clone of the source (or of view i); one that is
                    # there already but not reported is an earlier pass's, adopted if it is an
                    # esnap clone
                    b = P.bdev(alias) or P.bdev(alias, refresh=True)
                    if lv is not None and b is not None and \
                            snapshots.lvol_info(b).get('esnap_clone'):
                        self.store.add_made(sp, 'lvols', alias)
                        self._report(sp, 'volume', td, slc['id'])
                        rows.ok(alias, 'adopted (an esnap clone)')
                        continue
                    if lv is None and clones.make_lvol(self, s, P, rows, v, slc, lvs, alias):
                        self.store.add_made(sp, 'lvols', alias)
                        self._report(sp, 'volume', td, slc['id'])
                        continue
                    if lv is not None:
                        rows.error(alias, 'not adopted: an lvol of this name is not an esnap '
                                   'clone; nothing deleted')
                    ok = False
                    continue
                if lv is not None:
                    n = int(lv.get('num_allocated_clusters') or 0)
                    b = P.bdev(alias)
                    size = None if b is None else int(b['num_blocks']) * int(b['block_size'])
                    # a clone with no cluster of its own still reads its parent's data
                    kin = [k for k in ('clone', 'snapshot') if snapshots.lvol_info(b).get(k)]
                    if n or kin or (size is not None and size != mib * sz.MiB):
                        rows.error(alias, 'not adopted: an lvol of this name holds %d clusters '
                                   '(%s bytes)%s; nothing deleted'
                                   % (n, size, ', is a %s' % ' and a '.join(kin) if kin else ''))
                        ok = False
                        continue
                    self.store.add_made(sp, 'lvols', alias)
                    self._report(sp, 'volume', td, slc['id'])
                    rows.ok(alias, 'adopted (empty)')
                    continue
                self.c.bdev_lvol_create(names.volume_lvol(td), mib, lvs_name=lvs,
                                        thin_provision=True)
                P.lvols(lvs, refresh=True)
                P.bdev(alias, refresh=True)
                self.store.add_made(sp, 'lvols', alias)
                self._report(sp, 'volume', td, slc['id'])
                rows.ok(alias, 'created (%d MiB, thin)' % mib)
            if not ok:
                continue
            if len(slices) != 1:
                # the volume's dnv_stripe over its slices' lvols, in slice order
                base = stripes.volume_stripe(self, s, P, rows, v, slices)
                if base is not None:
                    out[td] = base
                continue
            out[td] = names.volume_alias(self.cluster, sp, slices[0]['id'], td)
        return out

    # step 12
    def _attach_gates(self, s, P, rows, bases, ready, layers):
        """[(ss, ns)] whose gate is attached, in the level's mode."""
        sp = s['sp']
        want_mode = gate_mode_of(s['level'])
        out = []
        if BASES not in layers or want_mode is None:
            return out
        for ss, ns in ready:
            gname = names.gate_of(self.cluster, self.cn, sp, ss, ns)
            parked = bool(ns.get('parked'))
            transfer = ss.get('transfer') is not None
            mode_want = 'fail_all' if parked else want_mode     # parked wins over the level
            if transfer and not parked:
                mode_want = 'fail_writes'       # a transfer's export is read-only
            base = bases.get(ns['td'])
            if base is None:
                rows.pending(gname, 'volume %s not ready: no base' % ns['td'])
                continue
            # an lvol's alias (one slice), or a stripe's name (no lvol of its own)
            lv = P.lvols(base.split('/')[0]).get(base) if '/' in base else None
            g = P.gate(gname, refresh=True)
            if g is None:
                rows.error(gname, 'gone')
                continue
            if parked and (g.get('mode') or {}).get('mode') != 'fail_all':
                # before any attach or resume: a parked gate never passes IO
                self.c.dnv_gate_set_mode(gname, 'fail_all', nvme_sct=ANA_SCT, nvme_sc=ANA_SC)
                g = P.gate(gname, refresh=True)
                drained = ''
                if g.get('state') in ('active', 'held') and g.get('base'):
                    # P-41: the writes in flight end before the park is reported, so the
                    # worker's read of the has-data clusters sees every cluster they allocated;
                    # the mode change alone does not wait for them
                    res = self.c.dnv_gate_suspend(gname, PARK_DRAIN_MS, 'resume')
                    self.c.dnv_gate_resume(gname)
                    g = P.gate(gname, refresh=True)
                    drained = ', drained (%s ms)' % ((res or {}).get('drain_ms')
                                                     if isinstance(res, dict) else '?')
                rows.ok(gname, 'parked: mode fail_all (ANA Inaccessible)%s' % drained)
            state = g.get('state')
            if state == 'suspended' and self.barrier_holds(gname, g):
                # a snapshot barrier of this agent; its take resumes the gate itself
                rows.pending(gname, 'in the snapshot barrier of volume %s'
                             % self.barriers[gname].get('td'))
                continue
            if transfer and (g.get('mode') or {}).get('mode') not in ('fail_writes', 'fail_all'):
                # before a read-only attach, which refuses pass
                self.c.dnv_gate_set_mode(gname, 'fail_writes')
                g = P.gate(gname, refresh=True)
            ro = True if transfer else None
            if state == 'no_base':
                self.c.dnv_gate_attach(gname, base, read_only=ro)
                rows.ok(gname, 'attached %s%s' % (base, ' read-only' if transfer else ''))
            elif state == 'suspended':
                closed = g.get('closed_base')
                again = not base_matches(closed, base, lv)
                res = self.c.dnv_gate_resume(gname, base if again else None,
                                             read_only=ro if again else None)
                rows.ok(gname, 'resumed on %s (replayed %s)'
                        % (base, (res or {}).get('replayed') if isinstance(res, dict) else '?'))
            elif state == 'held':
                if not base_matches(g.get('base'), base, lv):
                    rows.error(gname, 'held on %s, want %s' % (g.get('base'), base))
                    continue
                res = self.c.dnv_gate_resume(gname)
                rows.ok(gname, 'hold resumed (replayed %s)'
                        % ((res or {}).get('replayed') if isinstance(res, dict) else '?'))
            elif state == 'active':
                if not base_matches(g.get('base'), base, lv):
                    rows.error(gname, 'on %s, want %s: not touched' % (g.get('base'), base))
                    continue
            else:
                rows.pending(gname, 'state %s' % state)
                continue
            g = P.gate(gname, refresh=True) if state != 'active' else g
            mode = (g.get('mode') or {}).get('mode')
            if mode != mode_want:
                if mode_want == 'fail_all':
                    self.c.dnv_gate_set_mode(gname, mode_want, nvme_sct=ANA_SCT, nvme_sc=ANA_SC)
                else:
                    self.c.dnv_gate_set_mode(gname, mode_want)
                g = P.gate(gname, refresh=True)
                rows.ok(gname, 'mode %s (was %s)' % (mode_want, mode))
            if g.get('state') != 'active':
                rows.pending(gname, 'state %s after attach' % g.get('state'))
                continue
            rows.ok(gname, 'active on %s, %s%s' % (base, mode_want, ' (parked)' if parked else ''))
            if not parked:
                out.append((ss, ns))        # a parked namespace's group never goes optimized
        return out

    # steps 13 and 14
    def _open(self, s, P, rows, attached, fence, ups):
        sp, ct, t = s['sp'], s['cntlr'], int(s['term'])
        if not self._served(sp, ct, t):
            all_up = bool(ups) and all((u or {}).get('store') for u in ups.values())
            evidence = []
            if all_up and fence.all_confirmed:
                # the evidence (start_evidence): read now, from the mirrors themselves
                mirrors = self._pool_mirrors(s, P)
                clean, evidence = start_evidence(mirrors, t)
                if clean:
                    self._skip(s, P, rows, attached, fence, len(mirrors))
                    return
            elif all_up:
                evidence = ['legs %s not fenced in this pass'
                            % ', '.join(sorted(set(fence.legs) - set(fence.confirm)))]
            need = self._lease_legs(s, P) if all_up else set()
            last, missing = lease_legs_ready(need, fence.confirm)
            if not all_up or last is None:
                why = []
                if not all_up:
                    why.append('a slice is not up')
                elif missing:
                    why.append('legs %s given to a start not fenced in this pass'
                               % ', '.join(missing))
                else:
                    why.append('no leg given to a start of this term')
                rows.pending(self._lab(s, 'lease'), 'term %d not served yet: %s'
                             % (t, '; '.join(why)))
                return
            # from the pass's latest confirmation (>= last, the given legs' latest)
            until = fence.last_confirm + s['lease_ms'] / 1000.0 + self.lease_margin_s
            info = {'legs': len(need),
                    'unfenced': sorted(set(fence.legs) - set(fence.confirm)),
                    'evidence': evidence}
            if self._waits is not None and until > time.monotonic():
                # opened after every pool of the pass is built (step 13), each at its deadline
                self._waits.append((until, s, attached, info))
                return
            self._serve(s, P, rows, attached, until, info)
            return
        self._optimize(s, P, rows, attached)

    def _pool_mirrors(self, s, P):
        """{mirror: its status as dnv_mirror_get answers it now (None: not there)} of every
        group of every slice of pool s: step 13's evidence."""
        out = {}
        for slc in s.get('slices') or ():
            for g in slc['groups']:
                m = names.group_mirror(self.cluster, self.cn, s['sp'], g['id'])
                out[m] = P.mirror(m, refresh=True)
        return out

    def _skip(self, s, P, rows, attached, fence, n):
        """Step 13 on evidence (start_evidence): every mirror of the pool (n) runs under the
        term with a clean start after a pass that confirmed every leg: no wait; the term file
        records "served", the timeline lease_skipped, then step 14."""
        sp, ct, t = s['sp'], s['cntlr'], int(s['term'])
        self.log('%s: pool %s term %d: no lease wait: every mirror (%d) started clean under the '
                 'term, every leg (%d) fenced in this pass', self.name, s.get('pool'), t, n,
                 len(fence.confirm))
        self._mark_served(sp, ct, t)
        self._event(sp, 'lease_skipped', term=t, mirrors=n, legs=len(fence.confirm))
        rows.ok(self._lab(s, 'lease'), 'not waited: every mirror (%d) started clean under term '
                '%d after a pass that confirmed every leg (%d)' % (n, t, len(fence.confirm)))
        self._optimize(s, P, rows, attached)

    def _serve(self, s, P, rows, attached, until, info):
        """Step 13 for a term not served yet, without the evidence: wait until `until` (one
        lease and the margin after the pass's last confirmation), mark the term served, then
        step 14. info: the timeline's lease_waited details (legs: how many legs were given to a
        start of the term; unfenced: the pool's legs not confirmed in the pass; evidence: why
        the wait was not skipped, start_evidence's texts or the legs not fenced)."""
        sp, ct, t = s['sp'], s['cntlr'], int(s['term'])
        wait = until - time.monotonic()
        if wait > 0:
            self.log('%s: pool %s term %d: waiting %.1f s (one lease after the last fence '
                     'confirmation; %d legs given to a start)', self.name, s.get('pool'), t,
                     wait, info['legs'])
            self._sleep(wait)
        self._mark_served(sp, ct, t)
        self._event(sp, 'lease_waited', term=t, **info)
        rows.ok(self._lab(s, 'lease'), 'one lease (%d ms + %.1f s) after the last fence '
                'confirmation; %d legs given to a start%s'
                % (s['lease_ms'], self.lease_margin_s, info['legs'],
                   ', %d not fenced' % len(info['unfenced']) if info['unfenced'] else ''))
        self._optimize(s, P, rows, attached)

    def _optimize(self, s, P, rows, attached):
        """Step 14: the listener optimized for each ready namespace's group."""
        done = self._set_ana(s, P, rows, attached, 'optimized')
        if done:
            self._event(s['sp'], 'ana_optimized', groups=done)
        for ss, ns in attached:
            rows.ok('%s group %d' % (ss['nqn'], ns['idx']), 'optimized')

    # -- teardowns ------------------------------------------------------------------------------

    def _release_gate(self, gname, P, rows, deadline_ms=None):
        """Release a gate's base: mode fail_all (ANA Inaccessible), then a suspend whose action
        fails the queue; the gate ends with no base (or suspended with its base closed).
        Returns True once the base is closed.

        A gate suspended with the action resume (a re-stack, a snapshot barrier, a test's
        suspend) would reopen its closed base at its deadline (gate DESIGN 5.4), and a suspend
        is refused in that state (5.1): mode fail_all fails its queue, dnv_gate_resume reopens
        the closed base with nothing left to replay, and the suspend with the fail action
        closes it again, so that no deadline can reopen it under a store being unloaded. If the
        closed base is gone (a re-stack whose store did not come back), nothing can reopen it:
        the gate stays suspended in fail_all and its deadline releases it."""
        deadline_ms = deadline_ms or self.release_deadline_ms
        g = P.gate(gname, refresh=True)
        if g is None:
            return True
        if g.get('state') in GATE_BUSY_STATES:
            self._poll(lambda: (P.gate(gname, refresh=True) or {}).get('state')
                       not in GATE_BUSY_STATES, GONE_POLL_S)
            g = P.gate(gname)
            if g is None:
                return True
            if g.get('state') in GATE_BUSY_STATES:
                rows.pending(gname, 'release waits: state %s' % g.get('state'))
                return False
        state = g.get('state')
        if state == 'no_base':
            return True
        if (g.get('mode') or {}).get('mode') != 'fail_all':
            self.c.dnv_gate_set_mode(gname, 'fail_all', nvme_sct=ANA_SCT, nvme_sc=ANA_SC)
        if state == 'suspended' and (g.get('hold') or {}).get('action') == 'resume':
            if self._closed_base_gone(g, P):
                return self._released_without_base(gname, g, P, rows)
            try:
                self.c.dnv_gate_resume(gname)
            except RpcError as e:
                g = P.gate(gname, refresh=True)
                if g is None:
                    return True
                if lrpc.is_errno(e, errno.ENODEV) and self._closed_base_gone(g, P):
                    return self._released_without_base(gname, g, P, rows)
                rows.error(gname, 'release of a gate suspended with action resume: resume: %s'
                           % lrpc.err_text(e))
                return False
            g = P.gate(gname, refresh=True)
            if g is None:
                return True
            state = g.get('state')
            if state == 'no_base':
                return True
        if state in ('active', 'held'):
            try:
                res = self.c.dnv_gate_suspend(gname, deadline_ms, 'fail', nvme_sct=ANA_SCT,
                                              nvme_sc=ANA_SC)
                rows.ok(gname, 'released (queued %s, drain %s ms)'
                        % ((res or {}).get('queued'), (res or {}).get('drain_ms'))
                        if isinstance(res, dict) else 'released')
            except RpcError as e:
                if not lrpc.is_errno(e, errno.ETIMEDOUT):
                    rows.error(gname, 'release: %s' % lrpc.err_text(e))
                    return False
                ok = self._poll(lambda: (P.gate(gname, refresh=True) or {}).get('state')
                                in (None, 'no_base'), GONE_POLL_S)
                if not ok:
                    rows.error(gname, 'release timed out and the gate kept its base')
                    return False
                rows.ok(gname, 'released after its deadline (drain outlived %d ms)'
                        % deadline_ms)
        else:
            rows.ok(gname, 'state %s, mode fail_all' % state)
        P.gate(gname, refresh=True)
        return True

    def barrier_holds(self, gname, g):
        """True while gate gname (its dnv_gate_get object g) is in a snapshot barrier this agent
        opened (snapshots.py: self.barriers[gname] = {'until': monotonic deadline,
        'suspends': counters.suspends read after the suspend, 'td': the snapshot volume}):
        suspended for an RPC suspend (hold.reason "suspend") with the counter unchanged, before
        the deadline. A converge that ran during the barrier (another thread, a test hook) would
        otherwise resume the gate in step 12 and end the barrier: the take's window check would
        then call the take off. An entry that no longer holds is dropped. A new agent object
        holds no barrier: the one that opened it is gone, and its gate is resumed as any other."""
        b = self.barriers.get(gname)
        if b is None:
            return False
        hold = g.get('hold') or {}
        suspends = (g.get('counters') or {}).get('suspends')
        if (time.monotonic() < b.get('until', 0.0) and g.get('state') == 'suspended'
                and hold.get('reason', 'suspend') == 'suspend'
                and suspends == b.get('suspends')):
            return True
        self.barriers.pop(gname, None)
        return False

    @staticmethod
    def _closed_base_gone(g, P):
        """True if a suspended gate's closed base is no longer a bdev (a re-stack whose store did
        not come back: _restack_abort)."""
        closed = g.get('closed_base')
        name = closed.get('name') if isinstance(closed, dict) else closed
        return bool(name) and P.bdev(name, refresh=True) is None

    @staticmethod
    def _released_without_base(gname, g, P, rows):
        """A gate suspended with the action resume whose closed base is gone: a resume cannot
        reopen it (-ENODEV), and its deadline's reopen fails the same way and releases it with
        3/0x02 (gate DESIGN 5.4), so nothing can reopen a base under the store: released."""
        closed = g.get('closed_base')
        rows.ok(gname, 'suspended, mode fail_all; its closed base %s is gone: its deadline '
                'releases it' % (closed.get('name') if isinstance(closed, dict) else closed))
        P.gate(gname, refresh=True)
        return True

    def _remove_namespaces_of(self, gname, P, rows):
        """Remove gname's namespace from every subsystem, only while it holds nothing."""
        for nqn, sub in list(P.subsystems.items()):
            for n in sub.get('namespaces') or ():
                if n.get('bdev_name') != gname:
                    continue
                if not gate_idle(P.gate(gname, refresh=True)):
                    rows.pending(gname, 'namespace %s of %s kept: the gate holds IO'
                                 % (n.get('nsid'), nqn))
                    return False
                self.c.nvmf_subsystem_remove_ns(nqn, n['nsid'])
                P.subsystem(nqn, refresh=True)
                rows.ok(gname, 'namespace %s removed from %s' % (n['nsid'], nqn))
        return True

    def _delete_gate(self, gname, P, rows):
        if not self._release_gate(gname, P, rows):
            return False
        if not self._remove_namespaces_of(gname, P, rows):
            return False
        try:
            self.c.dnv_gate_delete(gname)
        except RpcError as e:
            if lrpc.is_not_found(e):
                return True
            rows.error(gname, 'delete: %s' % lrpc.err_text(e))
            return False
        P.gates.pop(gname, None)
        rows.ok(gname, 'deleted')
        return True

    def _unload(self, lvs, abandon, P, rows):
        """Unload a store: clean, or abandoned (writes nothing; repeated until it answers)."""
        for i in range(UNLOAD_TRIES):
            try:
                self.c.bdev_lvol_unload_lvstore(lvs_name=lvs, abandon=True if abandon else None)
                rows.ok(lvs, 'unloaded%s' % (' (abandoned)' if abandon else ' clean'))
                break
            except RpcError as e:
                if lrpc.is_errno(e, errno.ENODEV):
                    rows.ok(lvs, 'not listed')
                    break
                if lrpc.is_errno(e, errno.EIO):
                    rows.ok(lvs, 'unloaded; its clean state was not written (-EIO)')
                    break
                if lrpc.is_errno(e, errno.EBUSY, errno.ENOMEM) and i + 1 < UNLOAD_TRIES:
                    self._sleep(self.poll_s)
                    continue
                rows.error(lvs, 'unload: %s' % lrpc.err_text(e))
                P.store(lvs, refresh=True)
                return False
        P.store(lvs, refresh=True)
        return P.store(lvs) is None

    def _delete_concat(self, cname, P, rows):
        try:
            self.c.dnv_concat_delete(cname)
        except RpcError as e:
            if not lrpc.is_not_found(e):
                rows.error(cname, 'delete: %s' % lrpc.err_text(e))
                return False
        P.concat(cname, refresh=True)
        rows.ok(cname, 'deleted')
        return P.concat(cname) is None

    def _end_mirror(self, mname, orderly, P, rows):
        """dnv_mirror_stop (orderly: saved maps) or dnv_mirror_delete (writes nothing); then
        wait until it is gone."""
        self.stop_responders(mirrors=[mname])
        try:
            if orderly:
                self.c.dnv_mirror_stop(mname)
            else:
                self.c.dnv_mirror_delete(mname)
        except RpcError as e:
            if not lrpc.is_not_found(e):
                rows.error(mname, '%s: %s' % ('stop' if orderly else 'delete', lrpc.err_text(e)))
                return False
        gone = self._poll(lambda: P.mirror(mname, refresh=True) is None, GONE_POLL_S)
        if not gone:
            rows.error(mname, 'still listed after its %s' % ('stop' if orderly else 'delete'))
            return False
        rows.ok(mname, 'stopped' if orderly else 'deleted')
        return True

    def _detach(self, cname, P, rows):
        try:
            self.c.bdev_nvme_detach_controller(cname)
        except RpcError as e:
            if not lrpc.is_not_found(e):
                rows.error(cname, 'detach: %s' % lrpc.err_text(e))
                return False
        P.ctrlr(cname, refresh=True)
        P.bdevs.pop(cname + 'n1', None)
        rows.ok(cname, 'detached')
        return True

    def _teardown(self, sp, P, rows, orderly, freeze=False, s=None):
        """Every stack object of pool sp on this CN, top-down, keeping the host side (subsystem,
        gates without base, namespaces): gates released, stripes deleted, stores, concats,
        mirrors, legs. orderly: listener inaccessible, clean unloads, mirror stops (a planned
        handover); else, with freeze, the deposed teardown: freeze every (lease group, term) of
        the pool's mirrors, abandoned unloads, mirror deletes: nothing written to a leg. A layer
        stays while one above it could not go (in the deposed teardown, a stripe a gate still
        holds does not stop the abandoned unloads, which it lets go; it stays, and the teardown
        is not done: _old_stack counts it, so nothing is built under a new term until a later
        pass releases its gate and deletes it).
        Returns True if nothing of the stack is left."""
        clones.stop(self, sp)        # no hydrate call in flight under an unload
        objs = self._pool_objects(sp, P)
        if freeze:
            pairs = set()
            for m in objs['mirrors']:
                st = P.mirrors.get(m) or {}
                lease = st.get('lease') or {}
                g, t = lease.get('group'), lease.get('term', st.get('term'))
                if g and t is not None:
                    pairs.add((g, int(t)))
            for g, t in sorted(pairs):
                try:
                    self.c.dnv_mirror_freeze(lease_group=g, term=t)
                    rows.ok('freeze %s term %d' % (g, t), 'frozen')
                except RpcError as e:
                    rows.error('freeze %s term %d' % (g, t), lrpc.err_text(e))
            if pairs:
                self._event(sp, 'frozen', pairs=sorted(pairs))
        if s is not None:
            ready = [(ss, ns) for ss in s.get('subsystems') or ()
                     for ns in ss.get('namespaces') or ()]
            self._set_ana(s, P, rows, ready, 'inaccessible')
        released = [self._release_gate(gname, P, rows) for gname in objs['gates']]
        if orderly and not all(released):
            # an orderly unload under a gate that still passes IO would fail the host's IO
            return False
        # the stripes after the gates' release, before the stores (stripe DESIGN 11); a
        # deposed primary's stripe that a gate still holds stays, and its abandoned unload ends
        # anyway (the stripe lets its members go, writing nothing); the teardown is then not
        # done (the stripe, its members closed, is still the old stack's)
        sok = True
        for sname in objs['stripes']:
            sok = stripes.delete(self, sname, P, rows) and sok
        if objs['stripes']:
            self._event(sp, 'stripes_deleted', ok=sok, stripes=list(objs['stripes']))
        if orderly and not sok:
            return False
        ok = True
        for lvs in objs['stores']:
            ok = self._unload(lvs, not orderly, P, rows) and ok
        if objs['stores']:
            self._event(sp, 'unloaded', ok=ok, abandon=not orderly)
        if not ok:
            return False
        if objs['views'] or any(names.parse_dm(x).kind == names.KIND_CLONE_SRC
                                for x in objs['ctrlrs']):
            # after the stores, the clones' views, then their sources' controllers
            ok = clones.teardown(self, sp, P, rows) and ok
            if not ok:
                return False
        for cname in objs['concats']:
            ok = self._delete_concat(cname, P, rows) and ok
        if not ok:
            return False
        for mname in objs['mirrors']:
            ok = self._end_mirror(mname, orderly, P, rows) and ok
        if objs['mirrors']:
            self._event(sp, 'mirrors_stopped' if orderly else 'mirrors_deleted', ok=ok)
        if not ok:
            return False
        if objs['ctrlrs']:
            self._event(sp, 'detaching', ctrlrs=list(objs['ctrlrs']))
        for cname in objs['ctrlrs']:
            ok = self._detach(cname, P, rows) and ok
        if objs['ctrlrs']:
            self._event(sp, 'detached', ok=ok)
        self.stop_responders(sp=sp)
        return ok and sok

    def release(self, sp, cntlr):
        """Planned handover, old primary: listener inaccessible, gates released, stripes
        deleted, clean unloads, concats deleted, mirrors stopped, legs detached. The term
        file is kept; the worker's next syncup makes this cntlr a standby (failover.handover
        runs it)."""
        rows = node.Rows()
        s = self.store.get_cntlr(sp, cntlr)
        P = Probe(self.c)
        ok = self._teardown(sp, P, rows, orderly=True, s=s)
        (rows.ok if ok else rows.error)('pool %s release' % sp, 'released' if ok else 'not done')
        self._event(sp, 'released', ok=ok)
        return rows

    def depose(self, sp, cntlr=None):
        """The deposed teardown of a primary that is alive but fenced: writes nothing to a leg
        (the deposed_primary flow reaches it through check() and the old-stack step)."""
        rows = node.Rows()
        s = self.store.get_cntlr(sp, cntlr) if cntlr is not None else None
        P = Probe(self.c)
        ok = self._teardown(sp, P, rows, orderly=False, freeze=True, s=s)
        (rows.ok if ok else rows.error)('pool %s deposed' % sp, 'torn down' if ok else
                                        'not done')
        self.deposed[sp] = time.monotonic()
        self._event(sp, 'deposed', ok=ok)
        return rows

    def check(self):
        """The fence watch: a pool this CN is primary of whose mirror is frozen or has lost its
        lease is torn down by the deposed teardown, and reported."""
        rows = node.Rows()
        P = Probe(self.c)
        for s in self.syncups():
            if s['role'] != PRIMARY:
                continue
            objs = self._pool_objects(s['sp'], P)
            bad = []
            for m in objs['mirrors']:
                st = P.mirrors[m]
                if st.get('state') == 'frozen' or (st.get('lease') or {}).get('held') is False:
                    bad.append('%s %s' % (m, st.get('state')))
            if not bad:
                continue
            rows.error(self._lab(s, 'deposed'), 'lease lost: %s' % ', '.join(bad))
            self._teardown(s['sp'], P, rows, orderly=False, freeze=True, s=s)
            P.refresh()
            self.deposed[s['sp']] = time.monotonic()
            self._event(s['sp'], 'deposed')
        return rows

    # -- the sweep ------------------------------------------------------------------------------

    def _sweep(self, syncups, P, rows):
        c, cn = self.cluster, self.cn
        wanted = {k: set() for k in KINDS}
        for s in syncups:
            for k, v in wanted_objects(c, cn, s).items():
                wanted[k] |= v
        serving = {}        # sp (int) -> True if this CN is its primary at the held term
        for s in syncups:
            if s['role'] == PRIMARY and self.store.term(s['sp'], s['cntlr']) == int(s['term']):
                serving[names.id_of(s['sp'])] = True
        present = {k: {} for k in KINDS}
        for kind, src in (('gates', P.gates), ('stripes', P.stripe_names()),
                          ('mirrors', P.mirrors), ('concats', P.concats),
                          ('ctrlrs', P.ctrlrs), ('stores', P.stores),
                          ('views', P.view_names())):
            for name in src:
                o = owner_of(c, cn, kind, name)
                if o is not False:
                    present[kind][name] = o
        for lvs in sorted(wanted['stores'] & set(P.stores)):
            for alias in P.lvols(lvs):
                o = owner_of(c, cn, 'lvols', alias)
                if o is not False:
                    present['lvols'][alias] = o
        for nqn, sub in P.subsystems.items():
            if owner_of(c, cn, 'subsystems', nqn, sub) is not False:
                present['subsystems'][nqn] = None
        cands = {k: sorted(n for n in present[k] if n not in wanted[k]) for k in KINDS}
        now = time.time()
        seen = []
        go = {k: [] for k in KINDS}
        for k in KINDS:
            for n in cands[k]:
                seen.append(n)
                if n in self._prompt or self.store.past_grace(n, self.grace_s, now):
                    go[k].append(n)
                else:
                    rows.pending(n, 'not wanted: goes once first seen %.0f s ago'
                                 % self.grace_s)
        self.store.forget(keep=seen)
        if any(go.values()):
            self._remove(go, present, serving, P, rows)
            if go['lvols']:
                snapshots.gc_after_sweep(self, syncups, go['lvols'], P, rows)
        all_present = {n for k in KINDS for n in present[k]}
        self._prompt &= all_present
        self._forget_files(syncups, P)
        snapshots.forget_torn(self, syncups)

    def _remove(self, go, present, serving, P, rows):
        """Remove what the sweep let go, top-down, each only once nothing above it holds it."""
        for gname in go['gates']:
            self._delete_gate(gname, P, rows)
        for sname in go['stripes']:
            # once nothing claims it (a gate that holds it is released or deleted first)
            gs = stripes.holders(P, sname)
            if gs:
                rows.pending(sname, 'kept: gates %s hold it' % ', '.join(gs))
                continue
            stripes.delete(self, sname, P, rows)
        held = stripes.held_lvols(P)        # {} with no stripe listed (no call)
        for alias in go['lvols']:
            if alias in held:
                rows.pending(alias, 'kept: a member of stripe %s' % held[alias])
                continue
            why = snapshots.store_suspect(self, alias.split('/')[0])
            if why:
                rows.pending(alias, 'not deleted: %s' % why)
                continue
            try:
                self.c.bdev_lvol_delete(alias)
                rows.ok(alias, 'deleted')
            except RpcError as e:
                rows.error(alias, 'delete: %s' % lrpc.err_text(e))
            P.lvols(alias.split('/')[0], refresh=True)
        for lvs in go['stores']:
            by = sorted({held[a] for a in held if a.split('/', 1)[0] == lvs})
            if by:
                rows.pending(lvs, 'kept: stripes %s hold its lvols' % ', '.join(by))
                continue
            self._unload(lvs, not serving.get(present['stores'][lvs]), P, rows)
        for vname in go['views']:
            clones.delete_view(self, vname, P, rows)        # -EBUSY while a clone uses it
        loaded_on = {st.get('base_bdev') for st in P.stores.values()}
        for cname in go['concats']:
            if cname in loaded_on:
                rows.pending(cname, 'kept: a store is loaded on it')
                continue
            self._delete_concat(cname, P, rows)
        members = {m.bdev for st in P.concats.values() for m in bitmap.concat_layout(st)}
        for mname in go['mirrors']:
            if mname in members:
                rows.pending(mname, 'kept: a concat member')
                continue
            self._end_mirror(mname, bool(serving.get(present['mirrors'][mname])), P, rows)
        legs = {lg.get('bdev') for st in P.mirrors.values() for lg in st.get('legs') or ()}
        views = set(P.view_names())
        for cname in go['ctrlrs']:
            if any(b and b.startswith(cname + 'n') for b in legs):
                rows.pending(cname, 'kept: a mirror leg')
                continue
            if names.parse_dm(cname).kind == names.KIND_CLONE_SRC:
                # an esnap clone (in a loaded store of its pool) or a view may still hold
                # its bdev: detaching it then would hang its unregister
                o = present['ctrlrs'][cname]
                esnaps = [a for x in P.stores if owner_of(self.cluster, self.cn, 'stores', x) == o
                          for a, lv in P.lvols(x).items() if lv.get('is_esnap_clone')]
                mine = sorted(v for v in views
                              if owner_of(self.cluster, self.cn, 'views', v) == o)
                if mine or esnaps:
                    rows.pending(cname, 'kept: views %s, esnap clones %s'
                                 % (mine[:2], esnaps[:2]))
                    continue
            self._detach(cname, P, rows)
        for nqn in go['subsystems']:
            sub = P.subsystem(nqn, refresh=True)
            if sub is None:
                continue
            busy = []
            for n in sub.get('namespaces') or ():
                b = n.get('bdev_name')
                if owner_of(self.cluster, self.cn, 'gates', b) is not False:
                    self._release_gate(b, P, rows)
                if not gate_idle(P.gate(b)):
                    busy.append(b)
            if busy:
                rows.pending(nqn, 'kept: gates %s hold IO' % ', '.join(busy))
                continue
            try:
                self.c.nvmf_delete_subsystem(nqn)
                rows.ok(nqn, 'deleted')
            except RpcError as e:
                rows.error(nqn, 'delete: %s' % lrpc.err_text(e))
            P.subsystem(nqn, refresh=True)

    def _forget_files(self, syncups, P):
        """Drop the term and made files of pools that no syncup names and that have nothing
        left on this CN."""
        named = {s['sp'] for s in syncups}
        k = '%s-%s' % (names.hex16(self.cluster), names.hex16(self.cn))
        for prefix, kind in (('term-%s-' % k, 'term'), ('made-%s-' % k, 'made')):
            for fname in self.store.files(prefix):
                rest = fname[len(prefix):]
                if rest.endswith('.json'):
                    rest = rest[:-len('.json')]
                parts = rest.split('-')
                sp = parts[0]
                if names.parse_hex16(sp) is None or sp in named:
                    continue
                if any(self._pool_objects(sp, P).values()):
                    continue
                if kind == 'term' and len(parts) == 2:
                    self.store.drop_term(sp, parts[1])
                elif kind == 'made':
                    self.store.drop_made(sp)

    # -- reads for the worker -------------------------------------------------------------------

    def status(self, sp=None):
        """{sp: summary} of the pools this CN holds a cntlr of: role, term (file), level, and
        its objects' states (mirrors, concats, stores per slice, stripes, gates, listeners)."""
        P = Probe(self.c)
        out = {}
        for s in self.syncups():
            if sp is not None and s['sp'] != sp:
                continue
            objs = self._pool_objects(s['sp'], P)
            d = {'pool': s.get('pool'), 'role': s['role'], 'level': s['level'],
                 'term': self.store.term(s['sp'], s['cntlr']), 'syncup_term': s['term'],
                 'served': self._served(s['sp'], s['cntlr'], s['term']),
                 'mirrors': {}, 'concats': {}, 'stores': {}, 'gates': {}, 'listeners': {},
                 'ctrlrs': objs['ctrlrs'], 'stripes': {}}
            for m in objs['mirrors']:
                st = P.mirrors[m]
                d['mirrors'][m] = {
                    'state': st.get('state'), 'term': st.get('term'),
                    'legs': [(lg.get('bdev'), lg.get('state')) for lg in st.get('legs') or ()
                             if lg.get('state') != 'empty'],
                    'resync': (st.get('resync') or {}).get('active'),
                    'lease_held': (st.get('lease') or {}).get('held'),
                    'data_bitmap': st.get('data_bitmap')}
            for cname in objs['concats']:
                st = P.concats[cname]
                d['concats'][cname] = {'state': st.get('state'), 'size': st.get('size'),
                                       'members': [(m.bdev, m.state, m.offset, m.size)
                                                   for m in bitmap.concat_layout(st)]}
            for lvs in objs['stores']:
                st = P.stores[lvs]
                d['stores'][lvs] = {k: st.get(k) for k in (
                    'base_bdev', 'free_clusters', 'total_data_clusters', 'cluster_size',
                    'md_size', 'used_md_pages', 'total_md_pages', 'max_growable_size')}
            for sname in objs['stripes']:
                st = P.stripe(sname) or {}
                d['stripes'][sname] = {'state': st.get('state'), 'size': st.get('size'),
                                       'unit': st.get('unit'),
                                       'members': [(m.get('bdev'), m.get('state'))
                                                   for m in st.get('members') or ()]}
            for gname in objs['gates']:
                st = P.gates[gname]
                d['gates'][gname] = {'state': st.get('state'),
                                     'mode': (st.get('mode') or {}).get('mode'),
                                     'queued': st.get('queued'), 'lease': st.get('lease'),
                                     'base': (st.get('base') or {}).get('name')
                                     if isinstance(st.get('base'), dict) else st.get('base')}
            addr, port = s['listen']['addr'], s['listen']['port']
            for ss in s.get('subsystems') or ():
                d['listeners'][ss['nqn']] = status.ana_states(P.listeners(ss['nqn']), addr, port)
            out[s['sp']] = d
        return out

    def store_usage(self, sp=None):
        """[{sp, slice, store, free_clusters, total_data_clusters, used_clusters, used_pct,
        used_md_pages, total_md_pages, md_used_pct}] of the stores this CN serves."""
        out = []
        stores = status.lvstores(self.c)
        for s in self.syncups():
            if s['role'] != PRIMARY or (sp is not None and s['sp'] != sp):
                continue
            for slc in s.get('slices') or ():
                lvs = names.slice_store(self.cluster, s['sp'], slc['id'])
                st = stores.get(lvs)
                if st is None:
                    continue
                total = int(st.get('total_data_clusters') or 0)
                free = int(st.get('free_clusters') or 0)
                tmd = int(st.get('total_md_pages') or 0)
                umd = int(st.get('used_md_pages') or 0)
                out.append({'sp': s['sp'], 'slice': slc['id'], 'store': lvs,
                            'free_clusters': free, 'total_data_clusters': total,
                            'used_clusters': total - free,
                            'used_pct': 100.0 * (total - free) / total if total else 0.0,
                            'used_md_pages': umd, 'total_md_pages': tmd,
                            'md_used_pct': 100.0 * umd / tmd if tmd else 0.0,
                            'data_groups': len(slc['groups']) - (0 if slc.get('md_inline')
                                                                 else 1)})
        return out

    def growth_wanted(self, mark_pct=GROW_MARK_PCT, md_mark_pct=MD_GROW_MARK_PCT):
        """(grow, rows): the (sp, slice) whose used clusters passed mark_pct of the data
        clusters (P-38), and a warning row per store whose metadata pages passed md_mark_pct
        (P-39: metadata does not grow). Reads bdev_lvol_get_lvstores only (growth_plan)."""
        return growth_plan(self.store_usage(), mark_pct, md_mark_pct)

    def wait_store(self, sp, slc, total_data_clusters, timeout=60.0):
        """Poll bdev_lvol_get_lvstores until the slice's store has at least total_data_clusters
        data clusters (a growth); its last listing."""
        lvs = names.slice_store(self.cluster, sp, slc)
        last = [None]

        def ok():
            last[0] = self.c.get_lvstore(lvs)
            return last[0] is not None and int(last[0].get('total_data_clusters') or 0) \
                >= total_data_clusters
        self._poll(ok, timeout)
        return last[0]

    def io_counters(self, sp):
        """The pool's IO counters on this CN (the discard and Write Zeroes checks record them):
        each mirror's counters, each concat member's unmaps and write_zeroes, each leg bdev's
        bdev_get_iostat; each stripe member's (key 'stripes', only when the pool has stripes)."""
        P = Probe(self.c)
        objs = self._pool_objects(sp, P)
        out = {'mirrors': {}, 'concats': {}, 'legs': {}}
        for m in objs['mirrors']:
            out['mirrors'][m] = dict(P.mirrors[m].get('counters') or {})
        for cname in objs['concats']:
            out['concats'][cname] = [{'bdev': m.get('bdev'), 'unmaps': m.get('unmaps'),
                                      'write_zeroes': m.get('write_zeroes'),
                                      'errors': m.get('errors')}
                                     for m in P.concats[cname].get('members') or ()]
        if objs['stripes']:
            # the pieces each stripe sent its members (one per member's share)
            out['stripes'] = {sname: [{'bdev': m.get('bdev'), 'unmaps': m.get('unmaps'),
                                       'write_zeroes': m.get('write_zeroes'),
                                       'errors': m.get('errors'), 'refused': m.get('refused'),
                                       'last_error': m.get('last_error')}
                                      for m in (P.stripe(sname) or {}).get('members') or ()]
                              for sname in objs['stripes']}
        for cname in objs['ctrlrs']:
            b = cname + 'n1'
            try:
                st = self.c.bdev_get_iostat(b)
            except RpcError:
                continue
            bd = (st or {}).get('bdevs') if isinstance(st, dict) else st
            out['legs'][b] = (bd or [{}])[0]
        return out


# -- the World's CN agents (lane; the worker moves syncups, the agent never reads the record) ---

def new_agent(w, name, **kw):
    """A new CnAgent of CN process name over its node files (an agent restart: it keeps
    nothing but its files), in w.agents: the record's report hook, the DN agents' fence
    (dn.fencer), the World's responder threads, the sweep's grace from the options, the
    parallel steps of a pool of several slices."""
    from . import dn as dn_mod
    from . import faults
    opts = dict(report=w.record.report, fence=dn_mod.fencer(w),
                responder_factory=lambda m, p: w.add_responder(name, m, p),
                client_factory=w.client_factory(name), grace_s=w.args.grace_s,
                parallel=True,
                conn_reset=lambda addr, port: faults.reset_process_conns(w, name, addr, port))
    opts.update(kw)
    old = w.agents.get(name)
    if isinstance(old, CnAgent):
        old.stop_responders()       # one responder per mirror: the new agent starts its own
        clones.stop(old)            # and its own hydrators
    a = CnAgent(name, w.rpc(name), w.store(name), **opts)
    w.agents[name] = a
    return a


def agent(w, name):
    """The World's CnAgent of CN process name (made on first use)."""
    a = w.agents.get(name)
    if not isinstance(a, CnAgent):
        a = new_agent(w, name)
    return a


def start(w, name, pre_init=None, check=True):
    """Start (or restart) CN process name with the CN's start-up (World.start: auto-examine
    off, zero-on-allocate on (the World's cn_zero_on_allocate), CONTRACTS 4's bdev_nvme
    options, the TCP transport; the duplicate-host policy restrict_per_listener, SPDK's
    default with --cn-dup-host allow), check the settings, and return its agent, whose
    responders of the earlier process are stopped."""
    w.start(name, pre_init=pre_init)
    if check:
        import common   # the harness's (on the lane)
        c = w.client(name, actor=lrpc.START)
        try:
            probs = start_problems(c, getattr(w.args, 'cn_zero_on_allocate', True))
        finally:
            c.close()
        common.check(not probs, '%s: start-up settings: %s' % (name, '; '.join(probs)))
    a = agent(w, name)
    a.stop_responders()
    return a


def push(w, name):
    """Hand CN name its SyncupCn and every SyncupCntlr from the record (a held cntlr the
    record no longer names is dropped)."""
    r = w.record
    return agent(w, name).apply(r.syncup_cn(name), r.syncup_cntlrs_on(name))


def sync(w, name, passes=2):
    """push and converge; again while the converge reported objects made (so that the next
    syncup carries the created flags), at most passes times. Returns the last pass's rows."""
    rows = None
    a = agent(w, name)
    for _ in range(max(1, passes)):
        n = len(a.reports)
        push(w, name)
        rows = a.converge()
        if len(a.reports) == n:
            break
    return rows


def sync_all(w, names_=None, passes=2):
    """sync() of every CN of the World that runs (or of names_): the primaries first, so a
    standby's subsystem follows. Returns {name: rows}."""
    out = {}
    order = list(names_ or w.cn_names())
    order.sort(key=lambda n: 0 if any(ct.role == PRIMARY for _, ct in w.record.cntlrs_on(n))
               else 1)
    for n in order:
        if w.alive(n):
            out[n] = sync(w, n, passes=passes)
    return out


def check_rows(rows, what=''):
    """TestFail naming every row that is not ok."""
    import common
    probs = rows.problems()
    common.check(not probs, '%s: %s' % (what or 'CN converge', '; '.join(
        '%s %s: %s' % (r['object'], r['status'], r['text']) for r in probs)))
