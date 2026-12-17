# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The CN agent's snapshots (decision row 26): step 11b of a primary's converge, the GC of hidden
snapshots, and the pure rules they rest on.

Objects. A snapshot volume v of an origin o is, per slice, a hidden read-only lvol cb-{v} (the lvol
snapshot) and a thin clone c3-{v} of it (the volume itself, a c3- lvol as any volume). After
bdev_lvol_snapshot the origin's lvol c3-{o} is a clone of cb-{v} too: both visible volumes are
clones of one hidden parent, so either can be deleted first. The agent's files: the torn file
torn-{c}-{cn}-{sp}-{v}.json (node.CnStore.put_torn; a record for people, read by no decision) and
the made file's "snapshots" map {v: term} (node.CnStore.add_snapshot_made). The record's
Volume.snapshot_of, created flags and torn count (model.Record).

Step 11b of a primary's converge (cn.CnAgent._primary calls converge_pool after step 11, before
step 12; at levels whose layers hold no store, not_at_level gives every snapshot volume not yet
created a pending row), per pool:

  1 classify    snapshot_action() of every snapshot volume of the syncup, from the record's
                created flags, the pieces each slice's store lists and the made note:
                  created in every slice, c3-{v} everywhere      ok (a base for step 12)
                  created, c3-{v} missing somewhere              error (never made again)
                  not created, noted made under this term, c3    adopt (report the snapshot)
                  not created, any piece in any slice            torn
                  not created, no piece                          take
  2 torn        torn file {state torn, found}, then per slice bdev_lvol_delete c3-{v} (a
                plain delete), then cb-{v} (merged into the origin's lvol, its one clone),
                report torn (Volume.torn + 1); taken again in the same pass if every delete
                answered (the barrier then gives it a new instant). Never finished, never kept.
  3 GC          gc_store(): every cb- lvol with at most one clone is deleted (zero: its
                clusters are freed; one: the clone takes them), to a fixed point; by name,
                never by is_snapshot (a hidden snapshot with no clone reads is_snapshot false
                after a reload). Skipped: cb-{x} of a snapshot volume x of the syncup not
                created (steps 2 and 4 own it), and of a created x whose c3-{x} is missing (an
                error row: it may be the only copy). The sweep (step 15) runs it again after it
                deletes lvols (gc_after_sweep), so a volume delete gives its space back in the
                same pass.
  4 takes       take(), one at a time, each with its own window:
                  1 torn file {state taking}          (synced, before the barrier)
                  2 dnv_gate_suspend {deadline_ms D, action resume} per active gate of o on this
                    CN, then dnv_gate_get: s0 = counters.suspends (CnAgent.barriers holds it, so
                    that a converge in the meantime leaves the gate suspended)
                  3 per slice bdev_lvol_snapshot {lvol_name <lvs>/c3-{o}, snapshot_name cb-{v}},
                    none later than D - 2 s after the first suspend
                  4 dnv_gate_get per gate: suspended, hold.reason suspend, the same counter
                    (the window held through every snapshot)
                  5 dnv_gate_resume per gate (the origin keeps its lvol, name and UUID)
                  6 per slice bdev_lvol_clone {snapshot_name <lvs>/cb-{v}, clone_name c3-{v}}
                  7 made note {v: term} (synced, one write), report snapshot (every slice),
                    torn file dropped
                5' abort (suspend refused or timed out, a snapshot error, a broken window, the
                   deadline near): resume the gates still in this barrier, delete what step 3
                   made (no torn report), no take of v for retry_s; a clone error (step 6):
                   delete, retry later.
                Preconditions (a pending row naming the one that fails, no RPC): o in the
                syncup and created, c3-{o} in every slice; o not a clone's destination, not an
                esnap clone, its chain not ending in an external snapshot (F4); every store's
                free metadata pages >= md_pages_needed(); no store suspect; no failed try within
                retry_s; every gate of o on this CN active (the barrier) or no_base (no IO path:
                a takeover's take, before step 12 attaches the gates); any other gate state
                waits (a suspended gate's own deadline could resume it in the window). The
                gates of o: those of the syncup's namespaces that export o, and any other gate
                of the target on c3-{o} (a namespace the record dropped, until the sweep removes
                it: _origin_gates).

Several slices (stripe/design/DESIGN.md 11 and 13.4). The origin's gate sits on its dnv_stripe: one
barrier (the gates' suspend) covers every slice, and a snapshot of each slice's c3-{o} is taken
inside it, slice by slice, the stripe keeping its claims on the origin's lvols (the fork's snapshot
checks no claim; the suspend drained every IO). A created snapshot volume is a stripe over its
clones c3-{v} in slice order, with the origin's N and U (stripes.volume_stripe, the same rule as a
volume's). A take cut between two slices leaves a slice with pieces of v and one without: not
created, a piece in some slice, so torn (step 2), whose delete takes a stripe over v's clones first
if one is listed. _origin_gates counts a gate on o's stripe.

Suspect stores. A bdev_lvol_snapshot, bdev_lvol_clone or bdev_lvol_delete that fails with anything
but a refusal that writes nothing (-ENODEV, -EEXIST, -EINVAL, -EPERM, -EBUSY) marks the slice's
store suspect in the agent's memory: no snapshot, clone or lvol delete runs on it until it is loaded
again (the agent's next "store_loaded" event for it: a takeover back, a handover, a re-stack, a
restart): neither this module's nor the sweep's (step 15, store_suspect()). It only stops the damage
from spreading (the fork's seven recorded failure-path bugs of snapshot and clone, decision row 18);
the consistency campaign (campaign.py) injects those errors. The errno comes from lvol_errno():
bdev_lvol_delete answers its refusals as -32603 with the errno's text, the snapshot and clone RPCs
as -32602.

Hooks and events (tests only, not ported): every stage is a CnAgent timeline event, and a test's
CnAgent.hooks[event](entry) runs at it, in the agent's thread: EV maps the take's stages
(suspended, snapshot, checked, resumed, clone, made) and the torn file's write (torn), a GC
delete (gc) and an abort (abort) to the events. A hook may raise AgentStop to stop the agent
where it stands (an agent crash with its process alive): a BaseException, so the converge's
per-pool error handling does not catch it.

Options: state(agent).deadline_ms (D, 10000: --snapshot-deadline-ms) and .retry_s (30:
--snapshot-retry-s); configure() sets them.

The pure functions (snapshot_action, gc_plan, gc_run, md_pages_needed, md_room_problem,
window_problems, clones_of, tree_problems, lvol_errno) are tested in
lab/tests/unit/test_snapshots.py, and the agent's steps against test_cn's pretend target there
too (its stores answer bdev_lvol_delete's refusals as SPDK does: -32603 with the errno's text).
"""

import errno
import math
import os
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import names, status, stripes
from . import rpc as lrpc
import dnv_rpc  # noqa: E402

RpcError = dnv_rpc.RpcError

DEADLINE_MS = 10000             # the barrier's suspend deadline (D)
RETRY_S = 30.0                  # no take of a volume for this long after a failed try
WINDOW_GUARD_MS = 2000          # no bdev_lvol_snapshot this close to the suspend deadline
                                # (half the deadline when that is shorter)
EXTENTS_PER_PAGE = 512          # SPDK_EXTENTS_PER_EP (lib/blob/blobstore.h)
MD_ROOT_PAGES = 2               # a take writes two root pages: the hidden snapshot, the clone
MD_RESERVE_PAGES = 8            # a merge's transient pages
GC_MAX_ROUNDS = 64
REFUSALS = (errno.ENODEV, errno.EEXIST, errno.EINVAL, errno.EPERM, errno.EBUSY)
HIDDEN = names.LVOL_SNAPSHOT    # 'cb'
VOLUME = names.LVOL_VOLUME      # 'c3'

EV = {'suspended': 'snapshot_suspended', 'snapshot': 'snapshot_taken',
      'checked': 'snapshot_checked', 'resumed': 'snapshot_resumed', 'clone': 'snapshot_clone',
      'made': 'snapshot_made', 'torn': 'snapshot_torn', 'gc': 'snapshot_gc',
      'abort': 'snapshot_abort'}


class AgentStop(BaseException):
    """Raised by a test hook to stop the agent where it stands (an agent crash, its process
    alive). Not an Exception: CnAgent.converge's per-pool handling lets it through."""


# -- the agent's memory ---------------------------------------------------------------------------

class SnapState:
    """What the agent keeps in memory for snapshots (lost with the agent object, as on main):
    the options, suspect stores, failed tries, takes in progress, the last take's numbers."""

    def __init__(self):
        self.deadline_ms = DEADLINE_MS
        self.retry_s = RETRY_S
        self.suspect = {}           # lvs -> {'call', 'errno', 'text', 'loads'}
        self.retry_at = {}          # (sp, td) -> time.monotonic() before which no take
        self.taking = set()         # (sp, td) of a take in progress
        self.last = {}              # (sp, td) -> the last take's measurements


def state(agent):
    """The agent's SnapState (made on first use)."""
    st = getattr(agent, 'snap', None)
    if st is None:
        st = SnapState()
        agent.snap = st
    return st


def configure(agent, deadline_ms=None, retry_s=None):
    st = state(agent)
    if deadline_ms is not None:
        if not 1 <= int(deadline_ms) <= 20000:
            raise ValueError('snapshot deadline %r ms outside 1..20000' % (deadline_ms,))
        st.deadline_ms = int(deadline_ms)
    if retry_s is not None:
        st.retry_s = float(retry_s)
    return st


# -- pure rules -----------------------------------------------------------------------------------

def lvol_of(alias_or_name):
    """(kind, td as 16 hex digits) of a c3- or cb- lvol name or "<store>/<lvol>" alias, or
    None."""
    name = alias_or_name.split('/', 1)[1] if '/' in alias_or_name else alias_or_name
    lv = names.parse_lvol(name)
    if lv is None or lv.kind not in (HIDDEN, VOLUME):
        return None
    return lv.kind, names.hex16(lv.ids[0])


def created_everywhere(v, slice_ids):
    """True if the syncup volume v is created in every slice of slice_ids."""
    cr = v.get('created') or {}
    return bool(slice_ids) and all(cr.get(s) for s in slice_ids)


def snapshot_action(v, slice_ids, pieces, made, term):
    """Step 1, classify (the module's docstring): (action, detail) for snapshot volume v (a syncup
    volume) given pieces {slice id: set of 'cb', 'c3' its store lists}, made (the made note's {td:
    term}) and the cntlr's term. action: 'ok', 'missing' (detail: the slices without c3), 'adopt',
    'torn' (detail: {slice: sorted kinds found}) or 'take'. A partial created set is "not
    created"."""
    pcs = {s: set(pieces.get(s) or ()) for s in slice_ids}
    if created_everywhere(v, slice_ids):
        missing = [s for s in slice_ids if VOLUME not in pcs[s]]
        return ('missing', missing) if missing else ('ok', None)
    noted = (made or {}).get(v['id'])
    if noted is not None and int(noted) == int(term) and slice_ids and \
            all(VOLUME in pcs[s] for s in slice_ids):
        return 'adopt', None
    found = {s: sorted(pcs[s]) for s in slice_ids if pcs[s]}
    if found:
        return 'torn', found
    return 'take', None


def md_pages_needed(clusters):
    """Free metadata pages a take needs in a store, for a volume of `clusters` clusters per slice:
    two root pages now, up to one extent page per 512 clusters later for each of the origin and the
    clone, and a reserve for a merge's transient pages (a metadata -ENOSPC inside a snapshot or
    clone create is a trigger of the fork's recorded bugs, and the metadata does not grow)."""
    return (MD_ROOT_PAGES + 2 * int(math.ceil(int(clusters) / float(EXTENTS_PER_PAGE)))
            + MD_RESERVE_PAGES)


def md_room_problem(store, clusters):
    """A text if store (a bdev_lvol_get_lvstores entry) has fewer free metadata pages than a
    take needs, else None."""
    total = int(store.get('total_md_pages') or 0)
    used = int(store.get('used_md_pages') or 0)
    need = md_pages_needed(clusters)
    if total - used < need:
        return 'metadata pages: %d free of %d, a take needs %d' % (total - used, total, need)
    return None


def window_problems(answers, s0):
    """Step 4 of a take (the module's docstring): [] if every gate of s0 ({gate: counters.suspends
    read after its suspend}) is, in answers ({gate: dnv_gate_get object or None}), still suspended
    for the same RPC suspend: state suspended, hold.reason "suspend", the counter unchanged (a
    deadline resume leaves the state active, and only the agent suspends)."""
    out = []
    for g in sorted(s0):
        a = answers.get(g)
        if a is None:
            out.append('%s: gone' % g)
            continue
        if a.get('state') != 'suspended':
            out.append('%s: state %s' % (g, a.get('state')))
        reason = (a.get('hold') or {}).get('reason')
        if reason != 'suspend':
            out.append('%s: hold reason %s' % (g, reason))
        n = (a.get('counters') or {}).get('suspends')
        if n != s0[g]:
            out.append('%s: suspends %s, was %s' % (g, n, s0[g]))
    return out


def clones_of(bdev):
    """The lvol names a bdev_get_bdevs entry's driver_specific.lvol.clones lists ([] when the
    key is absent: no clone)."""
    d = ((bdev or {}).get('driver_specific') or {}).get('lvol') or {}
    return list(d.get('clones') or ())


def lvol_info(bdev):
    """driver_specific.lvol of a bdev_get_bdevs entry ({} if none)."""
    return ((bdev or {}).get('driver_specific') or {}).get('lvol') or {}


def gc_plan(hidden, c3s, vols):
    """One round of the GC in one store (step 3 of the module's docstring). hidden: {td: clones} of
    its cb- lvols; c3s: the tds with a c3- lvol in it; vols: {td: {'snapshot': bool, 'created':
    bool}} of the syncup's volumes. Returns (delete [td], kept {td: reason}, errors {td: text}):
    delete every cb- with at most one clone, but keep cb-{x} of a snapshot volume x not created (the
    take or the torn rule owns it) and of a created x whose c3-{x} is missing (an error: it may be
    the only copy, left for an operator)."""
    delete, kept, errors = [], {}, {}
    for x in sorted(hidden):
        n = int(hidden[x])
        vol = vols.get(x)
        if vol is not None and vol.get('snapshot') and not vol.get('created'):
            kept[x] = 'its snapshot volume is not created'
            continue
        if vol is not None and vol.get('created') and x not in c3s:
            errors[x] = ('the volume is created, but c3-%s is not in the store: left for an '
                         'operator (%d clones)' % (x, n))
            continue
        if n <= 1:
            delete.append(x)
        else:
            kept[x] = '%d clones' % n
    return delete, kept, errors


def gc_run(read, delete, refresh, vols, max_rounds=GC_MAX_ROUNDS):
    """The GC to a fixed point: read() -> (hidden, c3s) as gc_plan takes them; delete(td) ->
    'deleted', 'retry' (-EPERM: a clone appeared; the next round sees it), 'busy' (-EBUSY:
    a later pass) or an error text (the store is suspect); refresh() after a round's deletes.
    Stops when a round deletes nothing. {'deleted', 'kept', 'errors', 'busy', 'rounds'}."""
    out = {'deleted': [], 'kept': {}, 'errors': {}, 'busy': [], 'rounds': 0}
    given_up = set()
    for _ in range(max_rounds):
        hidden, c3s = read()
        dele, kept, errors = gc_plan(hidden, c3s, vols)
        out['rounds'] += 1
        out['kept'] = kept
        out['errors'].update(errors)
        dele = [x for x in dele if x not in given_up]
        if not dele:
            break
        n = 0
        for x in dele:
            r = delete(x)
            if r == 'deleted':
                out['deleted'].append(x)
                n += 1
            elif r == 'retry':
                continue
            elif r == 'busy':
                out['busy'].append(x)
                given_up.add(x)
            else:
                out['errors'][x] = r
                given_up.add(x)
        refresh()
        if not n:
            break
    return out


def tree_problems(tree):
    """The snapshot tree's rule over snapshot_tree(): [] if every cb- lvol has at least two clones
    (the GC ran) and every clone among the c3- lvols has a cb- base_snapshot."""
    out = []
    for name in sorted(tree):
        e = tree[name]
        if e['kind'] == HIDDEN and len(e['clones']) <= 1:
            out.append('%s has %d clones (the GC leaves none with one or less)'
                       % (name, len(e['clones'])))
        if e['kind'] == VOLUME and e['clone']:
            base = e.get('base_snapshot')
            if not base or (lvol_of(base) or (None,))[0] != HIDDEN:
                out.append('%s is a clone of %r, not of a hidden snapshot' % (name, base))
    return out


def torn_note(state_, origin, term, **kw):
    """The torn file's content: {state: taking|torn, origin, term, started, ...}."""
    d = {'state': state_, 'origin': origin, 'term': int(term),
         'started': round(time.time(), 3)}
    d.update(kw)
    return d


# -- reads ----------------------------------------------------------------------------------------

def snapshot_tree(client, lvs):
    """{lvol name: {kind ('c3', 'cb' or None), td, alias, uuid, num_allocated_clusters,
    snapshot, clone, base_snapshot, clones, esnap_clone}} of store lvs: bdev_lvol_get_lvols,
    then bdev_get_bdevs of each lvol for driver_specific.lvol (reads only)."""
    out = {}
    for alias, lv in sorted(status.lvols(client, lvs).items()):
        name = alias.split('/', 1)[1] if '/' in alias else alias
        b = client.get_bdev(alias)
        d = lvol_info(b)
        k = lvol_of(name)
        out[name] = {'kind': k[0] if k else None, 'td': k[1] if k else None, 'alias': alias,
                     'uuid': lv.get('uuid'),
                     'num_allocated_clusters': int(lv.get('num_allocated_clusters') or 0),
                     'snapshot': bool(d.get('snapshot')), 'clone': bool(d.get('clone')),
                     'base_snapshot': d.get('base_snapshot'), 'clones': list(d.get('clones')
                                                                             or ()),
                     'esnap_clone': bool(d.get('esnap_clone'))}
    return out


def _reread_bdevs(P):
    """The probe's bdev listing read again (after deletes: a deleted lvol's alias must not
    linger in P.aliases)."""
    P.bdevs = status.bdevs(P.c)
    P.aliases = {}
    for b in P.bdevs.values():
        for a in b.get('aliases') or ():
            P.aliases[a] = b


def _loads(agent, lvs):
    """How many times this agent loaded store lvs (its "store_loaded" events)."""
    return sum(1 for e in agent.timeline if e.get('event') == 'store_loaded'
               and e.get('store') == lvs)


_STRERROR = {}
for _n in sorted(errno.errorcode):
    _STRERROR.setdefault(os.strerror(_n), _n)


def lvol_errno(exc):
    """The positive errno an lvol RPC's error carries, or None. rpc.errno_of reads the
    negative errno codes and -32602 with the errno's text (bdev_lvol_snapshot and
    bdev_lvol_clone answer so); bdev_lvol_delete answers every failure of the delete itself
    (-EPERM: two or more clones; -EBUSY: an operation in progress, an open blob) as -32603 with
    the errno's text (rpc_bdev_lvol_delete_cb: SPDK_JSONRPC_ERROR_INTERNAL_ERROR,
    spdk_strerror(-lvolerrno)), read here; any other -32603 text gives None."""
    e = lrpc.errno_of(exc)
    if e is not None or not isinstance(exc, RpcError):
        return e
    if exc.code == lrpc.JSONRPC_INTERNAL_ERROR and exc.message:
        return _STRERROR.get(exc.message.strip())
    return None


def _note_suspect(agent, lvs, call, exc):
    """Mark lvs suspect unless exc is a refusal that writes nothing; True if marked."""
    e = lvol_errno(exc)
    if e in REFUSALS:
        return False
    state(agent).suspect[lvs] = {'call': call, 'errno': e, 'text': lrpc.err_text(exc),
                                 'loads': _loads(agent, lvs)}
    agent.log('%s: store %s is suspect after %s: %s (no snapshot, clone or delete on it until '
              'it is loaded again)', agent.name, lvs, call, lrpc.err_text(exc))
    return True


def _clear_suspects(agent, lvss):
    st = state(agent)
    for lvs in lvss:
        m = st.suspect.get(lvs)
        if m is not None and _loads(agent, lvs) > m['loads']:
            st.suspect.pop(lvs, None)


def _suspect_text(agent, lvs):
    m = state(agent).suspect.get(lvs)
    if m is None:
        return None
    return 'store %s is suspect after %s: %s (until it is loaded again)' % (lvs, m['call'],
                                                                          m['text'])


def store_suspect(agent, lvs):
    """Why no lvol delete may run on store lvs (it is suspect and not loaded again since), or
    None. For the sweep (cn.CnAgent._remove): a suspect store stops every lvol delete on it, not
    only this module's (freeing an origin's clusters is what turns the leftover of a failed
    snapshot, an unfinished snapshot blob that still names the origin's extent pages, into a
    failing dirty load)."""
    _clear_suspects(agent, [lvs])
    return _suspect_text(agent, lvs)


def _obj(td):
    return 'snapshot %s' % td


def _pieces(P, stores, slices, td):
    """{slice id: set of 'cb', 'c3'} of v's lvols each slice's store lists."""
    out = {}
    for slc in slices:
        lvs = stores[slc['id']]
        lv = P.lvols(lvs)
        have = set()
        if '%s/%s' % (lvs, names.volume_lvol(td)) in lv:
            have.add(VOLUME)
        if '%s/%s' % (lvs, names.snapshot_lvol(td)) in lv:
            have.add(HIDDEN)
        out[slc['id']] = have
    return out


def _origin_gates(agent, s, P, o, stores, slices):
    """[gate name] of every gate of volume o on this CN: the gate of each namespace of the syncup
    that exports o (main lets two namespaces export one volume), then every other gate of the
    target whose base (or closed base) is c3-{o} of a slice. Such a gate belongs to a namespace the
    record no longer names, which the sweep (step 15, after step 11b, and after the grace when the
    agent did not see the syncup drop it) releases and removes from its subsystem: until then a
    host may still write to o through it, so it is a gate of o for the barrier and the take's
    preconditions (every host write to o passes a gate in the barrier). Over several slices a
    gate's base is o's dnv_stripe: a gate on it (by its name, or the UUID it lists or the record's)
    is a gate of o too, as one on any slice's c3-{o}."""
    out = [names.ns_gate(agent.cluster, agent.cn, s['sp'], ns['id'])
           for ss in s.get('subsystems') or () for ns in ss.get('namespaces') or ()
           if ns.get('td') == o and ss.get('transfer') is None]   # a transfer only reads
    lvols = []
    for x in slices:
        lvs = stores[x['id']]
        alias = names.volume_alias(agent.cluster, s['sp'], x['id'], o)
        lvols.append((alias, P.lvols(lvs).get(alias)))
    if len(slices) > 1:
        sname = names.stripe(agent.cluster, agent.cn, s['sp'], o)
        sst = P.stripe(sname) or {}
        lvols.append((sname, {'uuid': sst.get('uuid')
                              or names.stripe_uuid(agent.cluster, s['sp'], o)}))
    for g in sorted(P.gates):
        if g in out:
            continue
        st = P.gates.get(g) or {}
        if any(base_of_gate(st, alias, lv) for alias, lv in lvols):
            out.append(g)
    return out


def _hex(x):
    return str(x).replace('-', '').lower() if x else None


def base_of_gate(gate, alias, lvol):
    """True if a dnv_gate_get object's base or closed_base is the lvol of alias: by the alias,
    or by the lvol's UUID (its bdev name; cn.base_matches reads a gate's base so, but for the
    lvol's bare name, which another pool's store may hold too)."""
    want = _hex((lvol or {}).get('uuid'))
    for key in ('base', 'closed_base'):
        b = gate.get(key)
        if not b:
            continue
        name = b.get('name') if isinstance(b, dict) else b
        uuid = b.get('uuid') if isinstance(b, dict) else None
        if name == alias or (want and want in (_hex(name), _hex(uuid))):
            return True
    return False


# -- step 11b -------------------------------------------------------------------------------------

def not_at_level(agent, s, rows):
    """At a level whose layers hold no store: a pending row per snapshot volume not created."""
    ids = [x['id'] for x in s.get('slices') or ()]
    for v in s.get('volumes') or ():
        if v.get('snapshot_of') and not created_everywhere(v, ids):
            rows.pending(_obj(v['id']), 'level %s holds no store: no take' % s.get('level'))


def converge_pool(agent, s, P, rows, ups):
    """Step 11b of a primary's converge for the pool of syncup s (ups: step 7-10's {slice id:
    {'store': lvs or None}}). Returns {td: base} of the snapshot volumes ready for their gate."""
    sp, t = s['sp'], int(s['term'])
    st = state(agent)
    slices = list(s.get('slices') or ())
    ids = [x['id'] for x in slices]
    snaps = [v for v in s.get('volumes') or () if v.get('snapshot_of')]
    stores = {x['id']: (ups.get(x['id']) or {}).get('store') for x in slices}
    if not slices or not all(stores.values()):
        for v in snaps:
            if not created_everywhere(v, ids):
                rows.pending(_obj(v['id']), 'the store of a slice is not up')
        return {}
    _clear_suspects(agent, stores.values())
    made = agent.store.snapshots_made(sp)
    plan = []
    for v in snaps:
        if (sp, v['id']) in st.taking:
            rows.pending(_obj(v['id']), 'a take of it is in progress')
            continue
        pcs = _pieces(P, stores, slices, v['id'])
        action, detail = snapshot_action(v, ids, pcs, made, t)
        plan.append((v, action, detail, pcs))

    retake, blocked = set(), set()
    for v, action, detail, pcs in plan:
        if action == 'torn':
            res = torn_delete(agent, s, P, rows, v, pcs, stores, slices, report=True)
            if res == 'done':
                retake.add(v['id'])
            elif res == 'blocked':
                blocked.update((v['id'], v['snapshot_of']))

    for x in slices:
        gc_store(agent, s, P, rows, stores[x['id']])

    out = {}
    created_now = set()
    for v, action, detail, pcs in plan:
        td = v['id']
        ok = False
        if action == 'ok':
            ok = True
            if agent.store.torn(sp, td) is not None:
                agent.store.drop_torn(sp, td)       # a stale record of an earlier primary
            rows.ok(_obj(td), 'present in every slice')
        elif action == 'missing':
            rows.error(_obj(td), 'created, but c3-%s is not in the store of slices %s: never '
                       'made again' % (td, ', '.join(detail)))
        elif action == 'adopt':
            agent._report(sp, 'snapshot', td)
            agent.store.drop_torn(sp, td)
            rows.ok(_obj(td), 'adopted: noted made under term %d, its report lost' % t)
            ok = True
        elif td in blocked or v['snapshot_of'] in blocked:
            rows.pending(_obj(td), 'no take in this pass: a delete of its origin\'s hidden '
                         'snapshots was refused')
        elif action == 'take' or (action == 'torn' and td in retake):
            ok = take(agent, s, P, rows, v, stores, slices, created_now)
        if ok:
            created_now.add(td)
            if len(slices) != 1:
                # the snapshot volume's dnv_stripe over its clones, with the origin's N and U
                # (stripe/design/DESIGN.md 11)
                base = stripes.volume_stripe(agent, s, P, rows, v, slices)
                if base is not None:
                    out[td] = base
            else:
                out[td] = names.volume_alias(agent.cluster, sp, slices[0]['id'], td)
    return out


def take_blockers(agent, s, P, v, stores, slices, created_now=()):
    """Why a take of v cannot start now (a text), or None; also the gates of its barrier:
    (text, [active gate])."""
    sp, td, o = s['sp'], v['id'], v['snapshot_of']
    st = state(agent)
    ids = [x['id'] for x in slices]
    vols = {x['id']: x for x in s.get('volumes') or ()}
    ov = vols.get(o)
    if ov is None:
        return 'its origin %s is not in the syncup' % o, []
    if not (created_everywhere(ov, ids) or o in created_now):
        return 'its origin %s is not created in every slice' % o, []
    if ov.get('clone') and not ov['clone'].get('detached'):
        # between two hydrate calls a snapshot would make the clone unfinishable; the take
        # waits for the detach
        return 'its origin is a clone that hydrates still: the take waits for its detach ' \
            '(P-71)', []
    left = st.retry_at.get((sp, td), 0.0) - time.monotonic()
    if left > 0:
        return 'a try failed: the next in %.0f s' % left, []
    for x in slices:
        lvs = stores[x['id']]
        why = _suspect_text(agent, lvs)
        if why:
            return why, []
        alias = names.volume_alias(agent.cluster, sp, x['id'], o)
        if alias not in P.lvols(lvs):
            return 'c3-%s is not in the store of slice %d' % (o, x['idx']), []
        info = lvol_info(P.bdev(alias))
        if info.get('esnap_clone'):
            return 'its origin is an esnap clone in slice %d (a clone not detached, P-71)' \
                % x['idx'], []
        try:
            f4 = agent.c.bdev_lvol_get_allocated_clusters(alias, max_ranges=1) or {}
        except RpcError as e:
            return 'allocated clusters of %s: %s' % (alias, lrpc.err_text(e)), []
        if f4.get('external_snapshot'):
            return 'its origin\'s chain ends in the external snapshot %s in slice %d (P-71)' \
                % (f4.get('external_snapshot'), x['idx']), []
        stl = agent.c.get_lvstore(lvs) or {}
        clusters = int(v['size']) // len(slices) // int(s.get('cluster_size') or 1048576)
        why = md_room_problem(stl, clusters)
        if why:
            return 'store of slice %d: %s' % (x['idx'], why), []
    active = []
    for g in _origin_gates(agent, s, P, o, stores, slices):
        gst = P.gate(g, refresh=True)
        state_ = (gst or {}).get('state')
        if state_ == 'active':
            active.append(g)
        elif state_ not in (None, 'no_base'):
            return 'gate %s of the origin is %s (a take waits for active or no_base)' \
                % (g, state_), []
    return None, active


def _failed_try(agent, sp, td):
    st = state(agent)
    st.retry_at[(sp, td)] = time.monotonic() + st.retry_s


def take(agent, s, P, rows, v, stores, slices, created_now=()):
    """Take snapshot volume v of its origin (no piece of v exists). True once it is made and
    reported."""
    sp, t, td, o = s['sp'], int(s['term']), v['id'], v['snapshot_of']
    st = state(agent)
    why, gates = take_blockers(agent, s, P, v, stores, slices, created_now)
    if why:
        rows.pending(_obj(td), 'no take: %s' % why)
        return False
    key = (sp, td)
    D = st.deadline_ms
    c = agent.c
    note = torn_note('taking', o, t, slices=[], gates=list(gates))
    agent.store.put_torn(sp, td, note)
    st.taking.add(key)
    suspended, s0, drain, made = [], {}, {}, []
    m = {'gates': list(gates), 'drain_ms': drain, 'snapshot_ms': {}, 'clone_ms': {}}
    t_first = None
    try:
        # 2 the barrier
        for g in gates:
            t_call = time.monotonic()
            if t_first is None:
                t_first = t_call
            try:
                res = c.dnv_gate_suspend(g, D, 'resume')
            except RpcError as e:
                P.gate(g, refresh=True)
                return _abort(agent, s, P, rows, v, stores, slices, suspended, s0,
                              'the suspend of %s: %s' % (g, lrpc.err_text(e)))
            suspended.append(g)
            gst = c.get_gate(g) or {}
            s0[g] = (gst.get('counters') or {}).get('suspends')
            agent.barriers[g] = {'until': t_call + D / 1000.0, 'suspends': s0[g], 'td': td}
            drain[g] = res.get('drain_ms') if isinstance(res, dict) else None
        t_open = time.monotonic()
        if t_first is None:
            t_first = t_open
        agent._event(sp, EV['suspended'], v=td, origin=o, gates=list(gates), drain_ms=dict(drain))
        # 3 a snapshot per slice
        for x in slices:
            lvs = stores[x['id']]
            guard = min(WINDOW_GUARD_MS, D // 2)
            if gates and (time.monotonic() - t_first) * 1000.0 > D - guard:
                return _abort(agent, s, P, rows, v, stores, slices, suspended, s0,
                              'the window came within %d ms of the suspend deadline before '
                              'slice %d' % (guard, x['idx']))
            t0 = time.monotonic()
            try:
                uuid = c.bdev_lvol_snapshot(names.volume_alias(agent.cluster, sp, x['id'], o),
                                            names.snapshot_lvol(td))
            except RpcError as e:
                _note_suspect(agent, lvs, 'bdev_lvol_snapshot', e)
                return _abort(agent, s, P, rows, v, stores, slices, suspended, s0,
                              'bdev_lvol_snapshot in slice %d: %s' % (x['idx'],
                                                                      lrpc.err_text(e)))
            m['snapshot_ms'][x['id']] = round((time.monotonic() - t0) * 1000.0, 3)
            made.append(x['id'])
            note['slices'] = list(made)
            agent.store.put_torn(sp, td, note)
            agent._event(sp, EV['snapshot'], v=td, slice=x['id'], idx=x['idx'], uuid=uuid)
        t_last = time.monotonic()
        # 4 the window held through every snapshot
        if gates:
            answers = {g: c.get_gate(g) for g in gates}
            probs = window_problems(answers, s0)
            if probs:
                return _abort(agent, s, P, rows, v, stores, slices, suspended, s0,
                              'the window broke: %s' % '; '.join(probs))
        m['window_ms'] = round((t_last - t_open) * 1000.0, 3)
        agent._event(sp, EV['checked'], v=td, window_ms=m['window_ms'])
        # 5 resume (the origin's lvol keeps its name and UUID)
        for g in gates:
            try:
                res = c.dnv_gate_resume(g)
                m.setdefault('replayed', {})[g] = res.get('replayed') if isinstance(res, dict) \
                    else None
            except RpcError as e:
                rows.error(g, 'resume after the snapshot of %s: %s (its deadline resumes it)'
                           % (td, lrpc.err_text(e)))
            agent.barriers.pop(g, None)
            P.gate(g, refresh=True)
        m['pause_ms'] = round((time.monotonic() - t_first) * 1000.0, 3) if gates else 0.0
        agent._event(sp, EV['resumed'], v=td, pause_ms=m['pause_ms'])
        # 6 a clone per slice
        for x in slices:
            lvs = stores[x['id']]
            t0 = time.monotonic()
            try:
                c.bdev_lvol_clone(names.snapshot_alias(agent.cluster, sp, x['id'], td),
                                  names.volume_lvol(td))
            except RpcError as e:
                _note_suspect(agent, lvs, 'bdev_lvol_clone', e)
                _refresh(P, stores)
                res = torn_delete(agent, s, P, rows, v, _pieces(P, stores, slices, td), stores,
                                  slices, report=False)
                if res == 'done':
                    agent.store.drop_torn(sp, td)
                _failed_try(agent, sp, td)
                agent._event(sp, EV['abort'], v=td, reason='clone')
                rows.pending(_obj(td), 'bdev_lvol_clone in slice %d: %s; what was made is %s, '
                             'the next try in %.0f s' % (x['idx'], lrpc.err_text(e),
                                                         'deleted' if res == 'done' else
                                                         'left to the torn rule', st.retry_s))
                return False
            m['clone_ms'][x['id']] = round((time.monotonic() - t0) * 1000.0, 3)
            agent._event(sp, EV['clone'], v=td, slice=x['id'], idx=x['idx'])
        _refresh(P, stores)
        # 7 noted, reported
        agent.store.add_snapshot_made(sp, td, t)
        agent._event(sp, EV['made'], v=td, term=t, **{k: m[k] for k in (
            'gates', 'drain_ms', 'window_ms', 'pause_ms', 'snapshot_ms', 'clone_ms')})
        agent._report(sp, 'snapshot', td)
        agent.store.drop_torn(sp, td)
        st.last[key] = m
        st.retry_at.pop(key, None)
        rows.ok(_obj(td), 'taken: %s, window %.1f ms, pause %.1f ms (drain %s)'
                % ('a barrier on %s' % ', '.join(gates) if gates else 'no gate active (no '
                   'barrier needed)', m['window_ms'], m['pause_ms'],
                   ', '.join('%s ms' % drain[g] for g in gates) or '-'))
        return True
    except Exception:
        # an answer the take did not expect (a dead socket, a status call refused): the gates
        # of this barrier are resumed if they still can be; what was made is left to the torn
        # rule of a later pass
        for g in suspended:
            try:
                gst = c.get_gate(g) or {}
                if gst.get('state') == 'suspended' and \
                        (gst.get('counters') or {}).get('suspends') == s0.get(g):
                    c.dnv_gate_resume(g)
            except Exception:  # noqa: BLE001 - best effort; its deadline resumes it
                pass
        _failed_try(agent, sp, td)
        raise
    finally:
        st.taking.discard(key)
        for g in gates:
            agent.barriers.pop(g, None)


def _refresh(P, stores):
    for lvs in set(stores.values()):
        P.lvols(lvs, refresh=True)
    _reread_bdevs(P)


def _abort(agent, s, P, rows, v, stores, slices, suspended, s0, reason):
    """Step 5' of a take (the module's docstring): resume every gate of the barrier still in it,
    delete what step 3 made (no torn report), no take of v for retry_s, a pending row naming the
    reason."""
    sp, td = s['sp'], v['id']
    st = state(agent)
    c = agent.c
    for g in suspended:
        gst = c.get_gate(g) or {}
        if gst.get('state') == 'suspended' and \
                (gst.get('counters') or {}).get('suspends') == s0.get(g):
            try:
                c.dnv_gate_resume(g)
            except RpcError as e:
                rows.error(g, 'resume after a take called off: %s (its deadline resumes it)'
                           % lrpc.err_text(e))
        agent.barriers.pop(g, None)
        P.gate(g, refresh=True)
    agent._event(sp, EV['abort'], v=td, reason=reason)
    _refresh(P, stores)
    pcs = _pieces(P, stores, slices, td)
    res = 'done'
    if any(pcs.values()):
        res = torn_delete(agent, s, P, rows, v, pcs, stores, slices, report=False)
    if res == 'done':
        agent.store.drop_torn(sp, td)
    _failed_try(agent, sp, td)
    rows.pending(_obj(td), 'take called off: %s; %s; the next try in %.0f s'
                 % (reason, 'nothing of it is left' if res == 'done' else
                    'what was made is left to the torn rule', st.retry_s))
    return False


def torn_delete(agent, s, P, rows, v, pieces, stores, slices, report=True):
    """Delete the pieces of snapshot volume v, c3-{v} in every slice first (a clone: a plain
    delete), then cb-{v} (its one clone is the origin's lvol: a merge, nothing copied; or none);
    over several slices a stripe over v's clones first ('pending' while it cannot go). report: the
    torn rule (torn file {state torn, found} first, then the report 'torn' once every delete
    answered); else an abort's cleanup. Returns 'done', 'pending' (a delete to try again: -EBUSY, a
    suspect store, an error) or 'blocked' (-EPERM on cb-{v}: something unknown hangs below it;
    nothing more for v or its origin in this pass)."""
    sp, td = s['sp'], v['id']
    found = {sid: sorted(p) for sid, p in pieces.items() if p}
    if report:
        agent.store.put_torn(sp, td, torn_note('torn', v['snapshot_of'], s['term'],
                                               found=found))
        agent._event(sp, EV['torn'], v=td, found=found)
    if len(slices) > 1:
        # a stripe over v's clones goes first (the fork would delete a stripe's member)
        sname = names.stripe(agent.cluster, agent.cn, sp, td)
        if P.stripe(sname) is not None and not stripes.delete(agent, sname, P, rows):
            return 'pending'
    res = 'done'
    failed = set()
    for kind in (VOLUME, HIDDEN):
        for x in slices:
            sid = x['id']
            if kind not in pieces.get(sid, ()) or sid in failed:
                continue
            lvs = stores[sid]
            alias = '%s/%s' % (lvs, names.volume_lvol(td) if kind == VOLUME
                               else names.snapshot_lvol(td))
            why = _suspect_text(agent, lvs)
            if why:
                rows.pending(alias, 'not deleted: %s' % why)
                failed.add(sid)
                res = 'pending' if res == 'done' else res
                continue
            try:
                agent.c.bdev_lvol_delete(alias)
                rows.ok(alias, 'deleted (%s of snapshot %s)'
                        % ('its clone' if kind == VOLUME else 'its hidden snapshot', td))
            except RpcError as e:
                if lrpc.is_not_found(e):
                    continue
                failed.add(sid)
                if kind == HIDDEN and lvol_errno(e) == errno.EPERM:
                    _reread_bdevs(P)
                    rows.error(alias, 'not deleted: it has the clones %s'
                               % (', '.join(clones_of(P.bdev(alias))) or '?'))
                    res = 'blocked'
                elif lvol_errno(e) == errno.EBUSY:
                    rows.pending(alias, 'busy: deleted in a later pass')
                    res = 'pending' if res == 'done' else res
                else:
                    _note_suspect(agent, lvs, 'bdev_lvol_delete', e)
                    rows.error(alias, 'delete: %s' % lrpc.err_text(e))
                    res = 'pending' if res == 'done' else res
        _refresh(P, stores)
    if report and res == 'done':
        agent._report(sp, 'torn', td)
        rows.ok(_obj(td), 'torn: its pieces deleted in slices %s; taken again'
                % ', '.join(sorted(found)))
    return res


# -- the GC of hidden snapshots -------------------------------------------------------------------

def gc_store(agent, s, P, rows, lvs):
    """The GC of hidden snapshots (step 3 of the module's docstring) in store lvs of the pool of
    syncup s; the gc_run result (None when the store holds no hidden snapshot, or is suspect)."""
    sp = s['sp']
    slice_ids = [x['id'] for x in s.get('slices') or ()]
    st = state(agent)
    why = _suspect_text(agent, lvs)
    vols = {}
    for v in s.get('volumes') or ():
        vols[v['id']] = {'snapshot': bool(v.get('snapshot_of')),
                         'created': created_everywhere(v, slice_ids)
                         and (sp, v['id']) not in st.taking}

    def read():
        hidden, c3s = {}, set()
        for alias in P.lvols(lvs):
            k = lvol_of(alias)
            if k is None:
                continue
            if k[0] == HIDDEN:
                hidden[k[1]] = len(clones_of(P.bdev(alias)))
            else:
                c3s.add(k[1])
        return hidden, c3s

    if not any((lvol_of(a) or (None,))[0] == HIDDEN for a in P.lvols(lvs)):
        return None                     # nothing to collect (reads only, from the probe)
    if why:
        rows.pending(lvs + ' hidden snapshots', 'no GC: %s' % why)
        return None
    _reread_bdevs(P)                    # the clones counts as they are now

    def delete(x):
        alias = '%s/%s' % (lvs, names.snapshot_lvol(x))
        n = len(clones_of(P.bdev(alias)))
        try:
            agent.c.bdev_lvol_delete(alias)
        except RpcError as e:
            if lrpc.is_not_found(e):
                return 'deleted'
            if lvol_errno(e) == errno.EPERM:
                return 'retry'
            if lvol_errno(e) == errno.EBUSY:
                return 'busy'
            _note_suspect(agent, lvs, 'bdev_lvol_delete', e)
            return 'delete: %s' % lrpc.err_text(e)
        agent._event(sp, EV['gc'], store=lvs, hidden=x, clones=n)
        return 'deleted'

    def refresh():
        P.lvols(lvs, refresh=True)
        _reread_bdevs(P)

    res = gc_run(read, delete, refresh, vols)
    for x in res['deleted']:
        rows.ok('%s/%s' % (lvs, names.snapshot_lvol(x)), 'deleted by the GC (at most one '
                'clone left)')
    for x, text in sorted(res['errors'].items()):
        rows.error('%s/%s' % (lvs, names.snapshot_lvol(x)), text)
    for x in res['busy']:
        rows.pending('%s/%s' % (lvs, names.snapshot_lvol(x)), 'busy: the GC tries again in a '
                     'later pass')
    for x, text in sorted(res['kept'].items()):
        rows.ok('%s/%s' % (lvs, names.snapshot_lvol(x)), 'kept: %s' % text)
    return res


def gc_after_sweep(agent, syncups, deleted, P, rows):
    """The GC again in every store where the sweep (step 15) deleted lvols (deleted: their
    aliases), on the pools this CN serves as primary."""
    by_sp = {names.id_of(s['sp']): s for s in syncups if s.get('role') == 'primary'}
    done = set()
    for alias in deleted:
        a = names.parse_alias(alias)
        if a is None or a.store.kind != 'slice':
            continue
        lvs = alias.split('/', 1)[0]
        s = by_sp.get(a.store.ids[0])
        if s is None or lvs in done or lvs not in P.stores:
            continue
        done.add(lvs)
        gc_store(agent, s, P, rows, lvs)


def forget_torn(agent, syncups):
    """Drop the torn files of volumes that no syncup of this CN names."""
    named = {s['sp']: {v['id'] for v in s.get('volumes') or ()} for s in syncups}
    prefix = 'torn-%s-%s-' % (names.hex16(agent.cluster), names.hex16(agent.cn))
    for fname in agent.store.files(prefix):
        rest = fname[len(prefix):]
        if rest.endswith('.json'):
            rest = rest[:-len('.json')]
        parts = rest.split('-')
        if len(parts) != 2 or any(names.parse_hex16(x) is None for x in parts):
            continue
        sp, td = parts
        if sp not in named or td not in named[sp]:
            agent.store.drop_torn(sp, td)
