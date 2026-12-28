# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The snapshot flows: each case of the lane suite "lab" (lab/tests/run_lab.py runs
flows_m7.<case> as lab.<case>). The cases show:
snapshot content equals the origin at the barrier; origin and snapshot volume diverge
independently; a torn snapshot is detected and deleted; delete order is free.

Every case starts as the failover cases do (flows_m5.setup: the timer rule, the CNs with
dup_host_policy restrict_per_listener, pool p1 of one slice and 3-leg mirrors, CN A primary at
term 1 and CN B standby, the SPDK host and the kernel host on both), checks the snapshot options
against the CN agent's own bounds (tune) and ends with the snapshot checks of the pool
(snapshot_problems: no hidden snapshot with at most one clone, every c3 clone over a hidden
snapshot, no store or snapshot volume row of the primary that is not ok, the space adding up)
before flows.finish (pool sound, the model, everything deleted, nothing left).

The barrier oracle. A Barrier reads the size of each load's journal (the SPDK host's, written by its
dnv_tgt, one write(2) per line in event order; the kernel load's, written by the lab) right before
the converge that takes (T1) and at the agent's "snapshot_suspended" event, after every suspend of
the barrier answered (T2: the agent held there by its hold folder while the sizes are read). cut_journal() copies a journal's first size(T2) bytes: in the cut, every
write acknowledged before the suspend answered has its "W" line or at least its "I" line, a write
issued after it has neither (its seed in the snapshot is "unexpected"), and a write in flight across
the barrier is an "I" without "W" (either value passes); a cut last line has no newline and is never
parsed. dnvtest_verify of the snapshot's c3 and of its hidden snapshot cb against the cut (record: a
later verify of the same cut catches any change), in the primary CN's process (dnvtest opens a bdev
read-only unless it writes). For a take at a takeover the cut is the journal at the kill, read once
the killed process is gone (kill_at): nothing reaches the origin between the kill and the new
primary's take (it takes before it attaches its gates). A kill or a stop inside a take
(held_take) holds the primary's agent at a timeline event (World.hold), kills the machine or the
agent alone there, then lets the hold go; the agents' events are their logs' timeline records
(timeline, take_events).

Cases:

  snapshot               a snapshot under a journaled load through both
                         hosts; its RPCs and status (the origin and the snapshot volume clones of
                         one hidden snapshot, the gate's suspend counter + 1, the order suspend,
                         snapshot, get, resume, clone); both loads' longest pause below the
                         deadline; the snapshot and its hidden snapshot against both cuts, again
                         after 20 s more of copy-on-write; a quiescent snapshot byte-identical to
                         the origin as read right before its take (decoded runs, raw bytes of
                         garbage and of 16 random windows; the origin unchanged too), the
                         origin's clusters moved to the hidden snapshot (F4 of both clones the
                         origin's before), no cluster taken, 2 to 4 metadata pages; the legs
                         equal
  snapshot_diverge       a snapshot taken under the origin's load (its top
                         quarter filled before, alone), exported as a second namespace;
                         single-block writes in the middle of top-quarter clusters still shared
                         by both (one cluster copied per write on each volume), then loads on
                         both (Write Zeroes, unmaps); each verifies against its own journal, also
                         after a handover and a takeover back; every load's longest pause below
                         the deadline; the space adds up; a whole-cluster discard on the origin
                         of a cluster it holds a copy of frees nothing (decision row 25, item
                         (14), asserted so that a change is seen); the cluster owners after
                         a clean unload; then the snapshot volume deleted under a load on the
                         origin (the GC's merge under a live gate: no error, a bounded pause,
                         the origin clean)
  snapshot_torn          kills of the primary after the suspend (K1, no false torn),
                         between snapshot and clone (K2: the snapshot_torn event before the
                         first delete, merged, retaken), after a clone (K4: clone first), after
                         the made note (K5: the agent started again adopts; another primary
                         retakes), and an agent killed inside the window, its dnv_tgt alive
                         (K2'); the origin
                         intact after each, every new snapshot against the cut at the kill; a
                         takeover's take with no barrier (its gates no_base) and the load's
                         longest pause within the takeover pause guard; in K2' the retake
                         under a barrier of its own, after the agent's start-up pass left it
                         pending
  snapshot_delete_order  origin first, snapshot first, a tree in two seeded random orders;
                         the hidden snapshots go once one clone is left (in the same converge as
                         the delete), survivors verify, the space adds up after each delete, the
                         store back to its baseline; the record refuses an origin with a snapshot
                         not created; the cluster owners after a clean unload

Several slices (stripe/design/DESIGN.md 13.4; --slices 2 or 4). The origin is a stripe over
its lvols, and a take is one gate suspend across every slice, a snapshot per slice inside it,
then a clone per slice and the snapshot volume a stripe over its clones (the take's calls: one
suspend and one resume, a snapshot and a clone per slice). Whatever a case read through c3-{x}
it reads through the volume's stripe (flows.volume_bdev); the hidden snapshots, one per slice,
have no single bdev: they are read raw on the primary, every block decoded by the volume LBA the
stripe's map gives it (hidden_image), and that image must equal what the snapshot volume's
stripe reads, its clones holding no cluster of their own (so the stripe's reads came from the
hidden snapshots, which the cut verifies through it). The tree, the space and the stores'
counts are checked in every slice's store; lvol counts (num_allocated_clusters, F4) are summed
over the slices where a case counts a volume. snapshot_torn's K2 kills the primary between
slice 0 and slice 1 (after slice 0's snapshot, the first event a hold stops), K4 after slice 0's
clone.

Options (add_args; run_lab.py adds them): --snapshot-deadline-ms (10000), --snapshot-retry-s
(30): the bounds the checks use, which must be the CN agent's own (snapDeadlineMs, snapRetry);
--snapshot-seed (snapshot_delete_order's orders; the clock's by default, logged).

Working choices (lab/README.md): a torn snapshot is deleted and the snapshot volume
stays in the record to be taken again; a discard on a volume that has a snapshot
frees no space and may keep reading old bytes (decision row 25, item (14), no fork change). The
CN agents' snapshot events (their logs' timeline records) are kept in each case's flow.json as
snapshot_events (Events).
"""

import os
import random
import threading
import types
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, faults, flows, goagents, model, names, owners, world
from . import stripes as lstripes
from . import failover as fo
from . import flows_m5 as f5
from . import flows_m6 as f6
from . import host as lhost
from . import inspect as lin
from . import loads
from . import rpc as lrpc
from . import sizes as sz
from . import status as lstatus
import checker  # noqa: E402  (mirror/test/harness)
import sbdecode  # noqa: E402
from common import TestFail, check, log, wait_until  # noqa: E402

MiB = sz.MiB
BLOCK = sz.BLOCK_SIZE
CLUSTER_BLOCKS = sz.CLUSTER_SIZE // BLOCK
POOL = f5.POOL
ORIGIN = 'v1'                   # flows_m5.setup's volume
SNAP_MIB = 96                   # snapshot: two loads on its halves; at most 96 + 96 MiB used
DIVERGE_MIB = 64                # snapshot_diverge: 64 + 48 + 48 MiB at most
TORN_MIB = 96                   # snapshot_torn: the load on its first half
ORDER_MIB = 96                  # snapshot_delete_order: 64 MiB written, then 16 on each
SERVED_MIB = 16                 # snapshot_delete_order: its served volume, never written
LOAD_S = 10.0                   # a load's time before a take
MORE_S = 20.0                   # snapshot: copy-on-write after the take
COMPARE_WINDOWS = 16            # snapshot: random 64 KiB windows compared raw
WINDOW_BLOCKS = sbdecode.MAX_RAW_BLOCKS     # 16 blocks: one dnvtest_read_raw
GARBAGE_RAW_MAX = 256           # snapshot: garbage blocks compared raw at most
SHARED_WRITES = 4               # snapshot_diverge: single-block writes in shared clusters
MD_PAGES_PER_TAKE = (2, 4)      # snapshot: a quiescent take's used_md_pages rise

Result = flows.Result


DEADLINE_MS = 10000             # the CN agent's barrier deadline (snapDeadlineMs)
RETRY_S = 30.0                  # the CN agent's pause after a failed take (snapRetry)
HIDDEN = names.LVOL_SNAPSHOT    # 'cb': a hidden snapshot
VOLUME = names.LVOL_VOLUME      # 'c3': a volume
EV = {'suspended': 'snapshot_suspended', 'snapshot': 'snapshot_taken',
      'checked': 'snapshot_checked', 'resumed': 'snapshot_resumed', 'clone': 'snapshot_clone',
      'made': 'snapshot_made', 'torn': 'snapshot_torn', 'gc': 'snapshot_gc',
      'abort': 'snapshot_abort'}     # the CN agent's timeline events of a take
HOLD_S = 120.0                  # a hold's wait for its event (the agent's own bound)
TIMELINE = 'cn timeline'        # the CN agent's record of a timeline event


def add_args(ap):
    """The snapshot cases' options (run_lab.py adds them after world's and failover's)."""
    g = ap.add_argument_group('lab M7')
    g.add_argument('--snapshot-deadline-ms', type=int, default=DEADLINE_MS,
                   help='the snapshot barrier\'s suspend deadline the checks use: the CN '
                        'agent\'s (default %(default)s)')
    g.add_argument('--snapshot-retry-s', type=float, default=RETRY_S,
                   help='no take of a volume for this long after a failed try: the CN '
                        'agent\'s (default %(default)s)')
    g.add_argument('--snapshot-seed', type=int,
                   help='snapshot_delete_order: the seed of its delete orders (default: the '
                        'clock\'s, logged)')


def deadline_ms(w):
    return int(fo.opt(w, 'snapshot_deadline_ms', DEADLINE_MS))


def retry_s(w):
    return float(fo.opt(w, 'snapshot_retry_s', RETRY_S))


def tune(w, names_=None):
    """The snapshot options against the CN agents': the barrier's deadline and the retry are
    the agent's constants (snapDeadlineMs, snapRetry), no knob of the protocol, so an option
    that differs fails the case before it starts."""
    check(deadline_ms(w) == DEADLINE_MS and retry_s(w) == RETRY_S,
          'the CN agent takes snapshots with a deadline of %d ms and a retry of %.0f s; '
          '--snapshot-deadline-ms %d and --snapshot-retry-s %s differ'
          % (DEADLINE_MS, RETRY_S, deadline_ms(w), retry_s(w)))


# -- pure helpers ----------------------------------------------------------------------------------

def journal_size(path):
    try:
        return os.path.getsize(path)
    except OSError:
        return 0


def cut_journal(src, size, dst):
    """A copy of the first size bytes of journal src at dst (synced); dst. A line the cut
    splits has no newline: a replay ignores it (dnvtest_verify closes it with "!" when it
    records)."""
    with open(src, 'rb') as f:
        data = f.read(int(size))
    with open(dst, 'wb') as f:
        f.write(data)
        f.flush()
        os.fsync(f.fileno())
    return dst


def in_order(methods, *steps):
    """[] if the steps (method names) occur in methods in that order (each after the one
    before it); else the texts of what is missing or out of order."""
    pos = -1
    for st in steps:
        try:
            pos = methods.index(st, pos + 1)
        except ValueError:
            return ['%s not after the earlier steps in %s' % (st, methods)]
    return []


def timeline(w, cn_name, since=0, prefix=''):
    """The timeline records (TIMELINE: event, sp_id, cntlr_id, term and the event's own fields)
    of CN cn_name's agent log from mark since on whose event starts with prefix."""
    return [x for x in w.agent_records(cn_name, since)
            if x.get('msg') == TIMELINE and str(x.get('event', '')).startswith(prefix)]


def take_events(w, cn_name, td, since=0):
    """CN cn_name's snapshot timeline records of snapshot volume td (16 hex digits) from mark
    since on."""
    return [e for e in timeline(w, cn_name, since, 'snapshot_') if e.get('td_id') == td]


def lvol_deletes(w, cn_name, since=0):
    """The lvol names CN cn_name's agent deleted (bdev_lvol_delete that answered) from mark
    since on, in order."""
    return [str(flows.rpc_params(x).get('name', '')).rsplit('/', 1)[-1]
            for x in flows.agent_rpcs(w, cn_name, since)
            if x.get('method') == 'bdev_lvol_delete' and not x.get('error')]


def torn_count(w, cn_name, td, since=0):
    """The torn deletes of snapshot volume td (16 hex digits) on CN cn_name since mark since:
    its snapshot_torn events (the record keeps no torn count)."""
    return len([e for e in take_events(w, cn_name, td, since) if e['event'] == EV['torn']])


def image_problems(ref, reads, what):
    """Texts of the reads ({name: {'runs': [(stamped lba, seed)] per block (checker.read_blocks),
    'raw': {lba: bytes}}}) that differ from the reference ref (the same form, named what): a
    block whose decoded run differs, a block of ref's raw bytes whose bytes differ."""
    out = []
    n = len(ref['runs'])
    for name in sorted(reads):
        img = reads[name]
        runs = img['runs']
        diff = [i for i in range(n) if i >= len(runs) or runs[i] != ref['runs'][i]]
        if diff or len(runs) != n:
            i = diff[0] if diff else n
            out.append('%s: %d blocks decode differently from %s (first at %d: %s, want %s)'
                       % (name, len(diff) + max(0, len(runs) - n), what, i,
                          runs[i] if i < len(runs) else None,
                          ref['runs'][i] if i < n else None))
        raw = [lba for lba in sorted(ref['raw']) if img['raw'].get(lba) != ref['raw'][lba]]
        if raw:
            out.append('%s: the raw bytes of %d blocks differ from %s (first at %d)'
                       % (name, len(raw), what, raw[0]))
    return out


def take_move_problems(before, after, origin, volume, hidden):
    """A take with no IO moves the origin's map to the new snapshot, and the origin becomes a thin
    clone of it with an empty map: texts if the hidden snapshot (lvol name hidden) does not hold
    what the origin held (num_allocated_clusters), the origin and the snapshot volume (lvol names)
    do not hold nothing, or F4 of either clone (it counts the ancestors' clusters) is not the
    origin's before the take. before: {'own': the origin's num_allocated_clusters, 'f4': its F4
    ranges}; after: {'own': {lvol: n}, 'f4': {lvol: ranges}}."""
    out = []
    want = {origin: 0, volume: 0, hidden: before['own']}
    have = dict(after['own'])
    if have != want:
        out.append('num_allocated_clusters %s, want %s (the origin\'s %d clusters moved to the '
                   'hidden snapshot, both clones holding none)' % (have, want, before['own']))
    for k in (origin, volume):
        if after['f4'].get(k) != before['f4']:
            out.append('F4 of %s %s, the origin\'s before the take %s'
                       % (k, after['f4'].get(k), before['f4']))
    return out


def pause_problem(stats, limit_ms, what):
    """A text if a load's stats (SpdkLoad's or KernelLoad's stop()) show a longest pause
    (max_ok_pause_ms when the load reports it, else max_pause_ms) not below limit_ms, else
    None."""
    st = stats or {}
    pause = st.get('max_ok_pause_ms', st.get('max_pause_ms'))
    if pause is None or not float(pause) < float(limit_ms):
        return '%s: the load paused %s ms, the bound is %.0f ms' % (what, pause, limit_ms)
    return None


def check_pause(stats, limit_ms, what):
    probs = pause_problem(stats, limit_ms, what)
    check(probs is None, probs)


class Events:
    """The CN agents' snapshot events (the take's stages, the torn deletes, the aborts and the GC:
    the agent's timeline records in its log), kept in the case's flow.json as snapshot_events
    {cn: [record]}. keep() reads each CN's agent log from where it read last (the log is
    appended to across the agent's starts); it runs at the case's end (finish) and, best
    effort, when the World closes (a case that failed)."""

    PREFIX = 'snapshot_'

    def __init__(self, w):
        self.w = w
        self.read = {n: w.agent_mark(n) for n in w.cn_names()}     # cn -> log mark read up to
        self.kept = {}          # cn -> [record]
        w.on_close(self._at_close, 'M7: the snapshot events kept in flow.json')

    def keep(self):
        """Read the new snapshot events of every CN's agent, save them; {cn: [record]}."""
        for n in self.w.cn_names():
            since = self.read.get(n, 0)
            end = self.w.agent_mark(n)
            recs = [x for x in timeline(self.w, n, since, self.PREFIX)]
            self.kept.setdefault(n, []).extend(recs)
            self.read[n] = max(end, since)
        self.w.save_flow(snapshot_events=self.kept)
        return self.kept

    def _at_close(self):
        try:
            self.keep()
        except Exception as e:  # noqa: BLE001 - a record of a case that has ended already
            log('M7: the snapshot events were not kept: %s', e)
        return []


# -- the oracle ------------------------------------------------------------------------------------

class Barrier:
    """The journals' sizes before the converge that takes (t1) and at the take's
    snapshot_suspended event on CN cn_name's agent (t2, after every suspend answered): the
    agent is held at that event (its hold folder) and a watcher reads the sizes once it is
    reached, then lets it go (well inside the barrier's deadline). event: the event's timeline
    record. close() ends the watch and the hold."""

    def __init__(self, w, cn_name, journals):
        self.w = w
        self.cn = cn_name
        self.journals = dict(journals)
        self.t1 = {k: journal_size(p) for k, p in self.journals.items()}
        self.t2 = None
        self.event = None
        self.mark = w.agent_mark(cn_name)
        self._stop = threading.Event()
        w.hold(cn_name, EV['suspended'])
        self._th = threading.Thread(target=self._watch, daemon=True,
                                    name='barrier-%s' % cn_name)
        self._th.start()

    def _watch(self):
        while not self._stop.is_set():
            if self.w.reached(self.cn, EV['suspended']):
                self.t2 = {k: journal_size(p) for k, p in self.journals.items()}
                self.w.unhold(self.cn, EV['suspended'])
                return
            time.sleep(0.01)

    def close(self):
        self._stop.set()
        self._th.join(5.0)
        self.w.unhold(self.cn, EV['suspended'])
        evs = timeline(self.w, self.cn, self.mark, EV['suspended'])
        if evs and self.t2 is not None:
            self.event = dict(evs[0])

    def check_gates(self, want, what):
        """The take this barrier read had the gates want (its snapshot_suspended event's
        gates): the agent emits the event for a take with no gate too, whose t2 is then no cut
        at a barrier."""
        got = (self.event or {}).get('gates')
        check(self.event is not None and list(got or ()) == list(want),
              '%s: the take\'s barrier was on %s, want %s' % (what, got if self.event else
                                                             'no snapshot_suspended event', want))

    def cut(self, label, dst, at=None):
        sizes = at if at is not None else self.t2
        check(sizes is not None, 'no snapshot_suspended event: no cut of %s' % label)
        return cut_journal(self.journals[label], sizes[label], dst)


def verify_on_cn(w, cn_name, bdev, offset, num, journal, record=True, clean=True):
    """dnvtest_verify of journal on bdev (an lvol alias) in CN cn_name's process; then
    dnvtest_close, so that no descriptor of dnvtest holds the lvol."""
    vc = w.client(cn_name, actor=lrpc.TEST, timeout=loads.SPDK_VERIFY_TIMEOUT)
    try:
        res = checker.verify_journal(vc, bdev, offset, num, journal, record)
        if clean:
            checker.assert_verify_clean(res)
        return {k: res.get(k) for k in ('checked', 'ok', 'lost', 'back_in_time', 'garbage',
                                        'unexpected', 'journal_lines')}
    finally:
        flows.close_bdev(vc, bdev)
        vc.close()


def verify_on_host(w, exp, journal, record=True):
    """dnvtest_verify of journal over exp's whole namespace through the SPDK host."""
    vc = w.client(world.HOST, actor=lrpc.TEST, timeout=loads.SPDK_VERIFY_TIMEOUT)
    try:
        res = loads.verify_spdk(vc, exp.spdk_bdev, 0, exp.blocks, journal, record)
        checker.assert_verify_clean(res)
        return {k: res.get(k) for k in ('checked', 'ok', 'lost', 'back_in_time', 'garbage',
                                        'unexpected')}
    finally:
        vc.close()


# -- record and status -----------------------------------------------------------------------------

def lvs_of(w, pool, slc=0):
    return flows.store_name(w, pool, slc)


def aliases(w, pool, v, slc=0):
    """(c3 alias, cb alias) of volume v in the pool's slice of index slc (slice 0 by
    default)."""
    r = w.record
    p = r.pool(pool)
    vid = getattr(v, 'id', v)
    s = p.slices[slc]
    return (names.volume_alias(r.cluster, p.id, s.id, vid),
            names.snapshot_alias(r.cluster, p.id, s.id, vid))


def slice_aliases(w, pool, v):
    """[(c3 alias, cb alias)] of volume v in every slice, in slice order."""
    return [aliases(w, pool, v, i) for i in range(len(w.record.pool(pool).slices))]


def lvol_info(bdev):
    """driver_specific.lvol of a bdev_get_bdevs entry ({} if none)."""
    return ((bdev or {}).get('driver_specific') or {}).get('lvol') or {}


def lvol_of(alias_or_name):
    """(kind, td as 16 hex digits) of a c3- or cb- lvol name or "<store>/<lvol>" alias, or
    None."""
    name = alias_or_name.split('/', 1)[1] if '/' in alias_or_name else alias_or_name
    pl = names.parse_lvol(name)
    if pl is None or pl.kind not in (HIDDEN, VOLUME):
        return None
    return pl.kind, names.hex16(pl.ids[0])


def snapshot_tree(client, lvs):
    """{lvol name: {kind ('c3', 'cb' or None), td, alias, uuid, num_allocated_clusters,
    snapshot, clone, base_snapshot, clones, esnap_clone}} of store lvs: bdev_lvol_get_lvols,
    then bdev_get_bdevs of each lvol for driver_specific.lvol (reads only)."""
    out = {}
    for alias, ent in sorted(lstatus.lvols(client, lvs).items()):
        name = alias.split('/', 1)[1] if '/' in alias else alias
        d = lvol_info(client.get_bdev(alias))
        k = lvol_of(name)
        out[name] = {'kind': k[0] if k else None, 'td': k[1] if k else None, 'alias': alias,
                     'uuid': ent.get('uuid'),
                     'num_allocated_clusters': int(ent.get('num_allocated_clusters') or 0),
                     'snapshot': bool(d.get('snapshot')), 'clone': bool(d.get('clone')),
                     'base_snapshot': d.get('base_snapshot'),
                     'clones': list(d.get('clones') or ()),
                     'esnap_clone': bool(d.get('esnap_clone'))}
    return out


def tree_problems(tree_):
    """The snapshot tree's rule over snapshot_tree(): [] if every cb- lvol has at least two
    clones (the GC ran) and every clone among the c3- lvols has a cb- base_snapshot."""
    out = []
    for name in sorted(tree_):
        e = tree_[name]
        if e['kind'] == HIDDEN and len(e['clones']) <= 1:
            out.append('%s has %d clones (the GC leaves none with one or less)'
                       % (name, len(e['clones'])))
        if e['kind'] == VOLUME and e['clone']:
            base = e.get('base_snapshot')
            if not base or (lvol_of(base) or (None,))[0] != HIDDEN:
                out.append('%s is a clone of %r, not of a hidden snapshot' % (name, base))
    return out


def tree(w, pool, cn_name=None, slc=0):
    """snapshot_tree of the pool's store of slice index slc on its primary (or CN
    cn_name)."""
    cl = flows.clients(w)(cn_name or flows.prim_name(w, pool))
    return snapshot_tree(cl, lvs_of(w, pool, slc))


def trees(w, pool, cn_name=None):
    """tree() of every slice, in slice order."""
    return [tree(w, pool, cn_name, i) for i in range(len(w.record.pool(pool).slices))]


def own_clusters(w, pool, lvols):
    """{lvol name: num_allocated_clusters summed over the slices' stores} (-1 where a slice
    does not list it)."""
    ts = trees(w, pool)
    out = {}
    for k in lvols:
        if any(k not in t for t in ts):
            out[k] = -1
        else:
            out[k] = sum(int(t[k]['num_allocated_clusters']) for t in ts)
    return out


def store_listing(w, pool, cn_name=None, slc=0):
    cl = flows.clients(w)(cn_name or flows.prim_name(w, pool))
    st = cl.get_lvstore(lvs_of(w, pool, slc))
    check(st is not None, 'store %s is not listed' % lvs_of(w, pool, slc))
    return st


def free_clusters(w, pool):
    """Every slice's store's free_clusters, in slice order."""
    return [int(store_listing(w, pool, slc=i)['free_clusters'])
            for i in range(len(w.record.pool(pool).slices))]


def space_problems(w, pool):
    """The space adds up: F3's used clusters = the metadata clusters + every lvol's
    num_allocated_clusters (hidden snapshots included; no cluster counted twice), in every
    slice's store."""
    r = w.record
    p = r.pool(pool)
    cl = flows.clients(w)(flows.prim_name(w, p))
    md = p.md_size // p.cluster_size
    out = []
    for i in range(len(p.slices)):
        used = bitmap.used_clusters(cl, lvs_of(w, p, i)).used_clusters
        t = tree(w, p, slc=i)
        total = md + sum(e['num_allocated_clusters'] for e in t.values())
        if used != total:
            out.append('%sF3 used clusters %d, the metadata clusters %d + the lvols\' %d = %d'
                       % ('' if len(p.slices) == 1 else 'slice %d: ' % i, used, md, total - md,
                          total))
    return out


def hidden_image(w, pool, v, n, raw_lbas=()):
    """The hidden snapshots cb-{v} of every slice read raw on the primary and put in
    volume order: {'runs': [(volume lba, seed)] per block, each block decoded by the volume LBA
    the stripe's map gives it (a seed, 0 for zeros, -1 for anything else: dnvtest's decode),
    'raw': {volume lba: bytes} of raw_lbas}. n: the volume's blocks."""
    r = w.record
    p = r.pool(pool)
    nsl = len(p.slices)
    u = p.stripe_unit // BLOCK
    per = n // nsl
    cl = flows.clients(w)(flows.prim_name(w, p))
    runs = [None] * n
    raw = {}
    want = set(raw_lbas)
    for i, (_c3, cb) in enumerate(slice_aliases(w, p, v)):
        try:
            for m0 in range(0, per, WINDOW_BLOCKS):
                k = min(WINDOW_BLOCKS, per - m0)
                data = sbdecode.read_raw(cl, cb, m0, k)
                for j in range(k):
                    x = lstripes.stripe_block(i, m0 + j, nsl, u)
                    b = data[j * BLOCK:(j + 1) * BLOCK]
                    runs[x] = (x, loads.pattern_decode(b, x))
                    if x in want:
                        raw[x] = b
        finally:
            flows.close_bdev(cl, cb)
    check(None not in runs, 'the hidden snapshots of %s do not cover the volume' % v.name)
    return {'runs': runs, 'raw': raw}


def hidden_problems(w, pool, v, what):
    """Over several slices: the hidden snapshots cb-{v} of every slice hold what the snapshot volume
    v reads through its stripe (hidden_image against checker.read_blocks of the stripe), and v's
    clones hold no cluster of their own (so the stripe's reads came from the hidden snapshots).
    {'blocks', 'own_clusters'}."""
    r = w.record
    p = r.pool(pool)
    v = r.volume(p, v.id)
    n = v.size // BLOCK
    cl = flows.clients(w)(flows.prim_name(w, p))
    sv = flows.volume_bdev(w, p, v)
    try:
        ref = {'runs': checker.read_blocks(cl, sv, 0, n), 'raw': {}}
    finally:
        flows.close_bdev(cl, sv)
    probs = image_problems(ref, {'the hidden snapshots': hidden_image(w, p, v, n)},
                           'the snapshot volume\'s stripe %s' % sv)
    own = own_clusters(w, p, [names.volume_lvol(v.id)])[names.volume_lvol(v.id)]
    if own != 0:
        probs.append('the clones of %s hold %d clusters of their own, want none' % (v.name, own))
    check(not probs, '%s: snapshot %s: %s' % (what, v.name, '; '.join(probs)))
    return {'blocks': n, 'own_clusters': own}


def snapshot_problems(w, pool, space=True):
    """The pool's snapshot checks on its primary (what snapshots add to "pool sound" and to the
    model): the tree (no cb- with at most one clone; every c3 clone over a cb-), no store row
    of the primary that is not ok (a store the agent holds suspect: no snapshot, clone or
    delete runs on it), no snapshot volume's row pending or in error, the space adding up
    (space False: not counted, the campaign's md_error before the dirty load that reclaims a
    failed insert's kept claim, fork change 58)."""
    r = w.record
    p = r.pool(pool)
    out = []
    for i, t in enumerate(trees(w, p)):
        out += ['tree%s: %s' % ('' if len(p.slices) == 1 else ' (slice %d)' % i, x)
                for x in tree_problems(t)]
    rep = goagents.get_cntlr_info(w, p, r.primary(p))
    rows = goagents.reply_rows(rep)
    bad = [x for x in rows if x['status'] != 'ok'
           and x.get('field') in ('slice_id_to_store', 'td_id_to_volume.slice_id_to_lvol',
                                  'td_id_to_volume.stripe_info')]
    if bad:
        out.append('%s: %s' % (flows.prim_name(w, p), flows.rows_text(bad)))
    if space:
        out += space_problems(w, p)
    return out


def assert_snapshots_sound(w, pool, what='', space=True):
    probs = snapshot_problems(w, pool, space)
    check(not probs, 'snapshots of pool %s%s: %s' % (w.record.pool(pool).name,
                                                    (' (%s)' % what) if what else '',
                                                    '; '.join(probs)))


def setup(w, size_mib):
    """A snapshot case's start: flows_m5.setup (a volume served to both hosts), the agents' snapshot
    options, the keeper of the agents' snapshot events. (Case, Events)."""
    c = f5.setup(w, size_mib=size_mib)
    tune(w)
    return c, Events(w)


def finish(c, ev):
    for p in list(c.r.pools):
        assert_snapshots_sound(c.w, p, 'at the end')
    ev.keep()
    flows.finish(c.w, c.kh, c.sh)
    ev.keep()                   # the GC's deletes in the end's volume deletes


# -- taking a snapshot -----------------------------------------------------------------------------

def create_snapshot(w, pool, origin, name, sync=True, timeout=None, allow=None):
    """Snapshot volume name of origin (Record.add_volume with snapshot_of), the CNs' syncups
    every second (bounded) until the scripted worker reads it back created (the primary's
    reply: its lvol in every slice); the last pass's rows must be ok (allow()ed). A call the
    test cut (held_take) goes through. The Volume."""
    r = w.record
    p = r.pool(pool)
    o = r.volume(p, getattr(origin, 'id', origin))
    v = r.add_volume(p, name, 0, snapshot_of=o.id)
    log('snapshot %s of %s (td %s)', name, o.name, names.hex16(v.id))
    if not sync:
        return v
    deadline = time.monotonic() + (timeout if timeout is not None else retry_s(w) + 60.0)
    while True:
        out = goagents.sync_cns(w, fo.live_cns(w))
        v = r.volume(p, name)
        if model.Record.volume_created(v):
            break
        if time.monotonic() >= deadline:
            raise TestFail('snapshot %s of %s not created: %s' % (name, o.name, '; '.join(
                '%s: %s' % (n, flows.rows_text(flows.problem_rows(rows)))
                for n, rows in out.items())))
        time.sleep(1.0)
    for n, rows in out.items():
        flows.check_rows(rows, '%s: CN converge (snapshot %s)' % (n, name), allow)
    return v


class Stopped(Exception):
    """A take a test stopped at a timeline event (held_take): the CN killed, or its agent."""


def kill_at(w, cn_name, holder, journals):
    """held_take's stop: kill -9 of CN machine cn_name (faults.kill: its agent, then its
    dnv_tgt), then the journals' sizes (the cut at the kill).

    The sizes are read once the process is gone (faults.kill waits for it): at the clone and
    made events the origin's gate is active again (the take resumed it), so a write issued
    between a read before the kill and the kill could still reach the origin, and the next
    primary's take would hold a seed the cut does not name ("unexpected"). Read after it,
    every write that can have reached the origin has its "I" line in the cut; a write issued
    after the kill waits for the next primary's gates, which attach after its take, so its
    "I" without "W" passes with either value."""
    def fn(e):
        holder['event'] = dict(e or {})
        holder['fault'] = faults.kill(w, cn_name)
        holder['cut'] = {k: journal_size(p) for k, p in journals.items()}
    return fn


def stop_at(w, cn_name, holder):
    """held_take's stop: CN cn_name's agent killed where it stands (World.kill_agent), its
    dnv_tgt alive: an agent crash inside the take."""
    def fn(e):
        holder['event'] = dict(e or {})
        w.kill_agent(cn_name)
    return fn


def held_take(w, cn_name, event, take, stop, what, sp=None):
    """take() (the syncups of a take) with CN cn_name's agent held at timeline event (World.hold,
    its hold folder); once the agent reached it, stop(record of the event) (kill_at, stop_at),
    then the hold let go. take must end with the call the stop cut (goagents.AgentCallError);
    raises Stopped. A take that ends otherwise fails the case."""
    w.hold(cn_name, event)
    mark = w.agent_mark(cn_name)
    box = {}

    def run():
        try:
            box['res'] = take()
        except BaseException as e:  # noqa: BLE001 - handed to the caller's thread
            box['err'] = e
    th = threading.Thread(target=run, daemon=True, name='take-%s' % cn_name)
    th.start()
    try:
        w.wait_reached(cn_name, event, sp=sp, timeout=HOLD_S)
        evs = timeline(w, cn_name, mark, event)
        stop(evs[-1] if evs else None)
    finally:
        w.unhold(cn_name, event)
        th.join(goagents.CALL_TIMEOUT_S + 15.0)
    check(not th.is_alive(), '%s: the take did not end after the stop at %s' % (what, event))
    err = box.get('err')
    if isinstance(err, goagents.AgentCallError):
        raise Stopped('%s: stopped at %s: %s' % (what, event, err))
    if err is not None:
        raise err
    raise TestFail('%s: the take ended without the stop at %s cutting it' % (what, event))


# -- snapshot --------------------------------------------------------------------------------------

def _tree_checks(w, p, o, v):
    """The origin and the snapshot volume clones of cb-{v}, whose clones are exactly both (in
    every slice's store)."""
    co, cv, hv = names.volume_lvol(o.id), names.volume_lvol(v.id), names.snapshot_lvol(v.id)
    probs = []
    ts = trees(w, p)
    for i, t in enumerate(ts):
        pre = '' if len(ts) == 1 else 'slice %d: ' % i
        for n in (co, cv):
            e = t.get(n) or {}
            if not e.get('clone') or e.get('base_snapshot') != hv:
                probs.append('%s%s: clone %s, base_snapshot %s, want a clone of %s'
                             % (pre, n, e.get('clone'), e.get('base_snapshot'), hv))
        if sorted((t.get(hv) or {}).get('clones') or ()) != sorted([co, cv]):
            probs.append('%s%s clones %s, want %s' % (pre, hv, (t.get(hv) or {}).get('clones'),
                                                      sorted([co, cv])))
    check(not probs, 'snapshot %s of %s: %s' % (v.name, o.name, '; '.join(probs)))
    if len(ts) == 1:
        return {k: ts[0][k] for k in (co, cv, hv)}
    return [{k: t[k] for k in (co, cv, hv)} for t in ts]


def _take_rpcs(w, node, mark, gname, td):
    """The take's steps in node's agent log since mark, in order: its calls ('suspend',
    'snapshot', 'resume', 'clone' of this gate and snapshot volume) and its check that every
    gate stayed suspended ('checked': the snapshot_checked event; the gate reads themselves are
    logged only at the debug level)."""
    out = []
    hv = names.snapshot_lvol(names.id_of(td))
    for x in w.agent_records(node, mark):
        if x.get('msg') == TIMELINE:
            if x.get('event') == EV['checked'] and x.get('td_id') == td and out:
                out.append('checked')
            continue
        if x.get('msg') != world.MSG_TGT_RPC or x.get('error'):
            continue
        prm = flows.rpc_params(x)
        m = x.get('method')
        if m in ('dnv_gate_suspend', 'dnv_gate_resume') and prm.get('name') == gname:
            out.append(m[len('dnv_gate_'):])
        elif m == 'bdev_lvol_snapshot' and prm.get('snapshot_name') == hv:
            out.append('snapshot')
        elif m == 'bdev_lvol_clone' and str(prm.get('snapshot_name', '')).endswith('/' + hv):
            out.append('clone')
    return out


def _raw_reads(cl, bdev, n, starts):
    """{lba: bytes} of WINDOW_BLOCKS blocks (fewer at the end) from each lba of starts on bdev
    (dnvtest_read_raw)."""
    out = {}
    for lba in starts:
        k = min(WINDOW_BLOCKS, n - lba)
        data = sbdecode.read_raw(cl, bdev, lba, k)
        for j in range(k):
            out[lba + j] = data[j * BLOCK:(j + 1) * BLOCK]
    return out


def take_count_problems(calls, slices):
    """A take over several slices (stripe/design/DESIGN.md 13.4) is one suspend and one
    resume of the gate, a snapshot and a clone per slice, every snapshot inside the barrier
    (after the suspend, before the resume) and every clone after the resume ([] at one slice,
    whose order in_order checks). in_order alone takes the first of each step: a snapshot of a
    later slice after the resume would pass it."""
    if slices == 1:
        return []
    want = {'suspend': 1, 'resume': 1, 'snapshot': slices, 'clone': slices}
    have = {k: calls.count(k) for k in want}
    if have != want:
        return ['the take\'s calls %s, want %s (one barrier across %d slices)'
                % (have, want, slices)]
    sus, res = calls.index('suspend'), calls.index('resume')
    out = ['snapshot %d of %d at call %d, outside the barrier (suspend at %d, resume at %d)'
           % (k + 1, slices, i, sus, res)
           for k, i in enumerate(i for i, x in enumerate(calls) if x == 'snapshot')
           if not sus < i < res]
    out += ['clone %d of %d at call %d, before the resume at %d' % (k + 1, slices, i, res)
            for k, i in enumerate(i for i, x in enumerate(calls) if x == 'clone') if i < res]
    return out


def _quiescent_take(w, p, o, name):
    """A quiescent take, with no IO: c3-{o} read whole on the primary right before the take
    (decoded runs; the raw bytes of every block that decodes as garbage, up to GARBAGE_RAW_MAX,
    and of COMPARE_WINDOWS random 64 KiB windows), its num_allocated_clusters and F4; the take
    of snapshot volume name; then c3-{o}, c3-{v} and cb-{v} read the same way, each equal to
    that reference (the origin at the barrier: nothing wrote between the read and the take).
    The reference is what makes the compare a check of the take: after it all three read
    through cb-{v} (the origin's map moved there, both clones hold none), so they agree with
    each other whatever the take did to the data. Also free_clusters unchanged and
    used_md_pages up by MD_PAGES_PER_TAKE, and take_move_problems (the origin's clusters moved to
    cb-{v}, F4 of both clones the origin's before). (Volume, measurements)."""
    pc = flows.prim_name(w, p)
    cl = flows.clients(w)(pc)
    nsl = len(p.slices)
    co = flows.volume_bdev(w, p, o)                 # c3-{o}, or the origin's stripe
    cos = [x for x, _y in slice_aliases(w, p, o)]
    lo = names.volume_lvol(o.id)
    n = o.size // BLOCK
    rng = random.Random('%s-%s' % (names.hex16(o.id), name))
    windows = sorted(rng.randrange(0, max(1, n - WINDOW_BLOCKS)) for _ in
                     range(COMPARE_WINDOWS))
    try:
        runs = checker.read_blocks(cl, co, 0, n)
        garbage = [i for i in range(n) if runs[i][1] < 0]
        starts = sorted(set(garbage[:GARBAGE_RAW_MAX]) | set(windows))
        ref = {'runs': runs, 'raw': _raw_reads(cl, co, n, starts)}
    finally:
        flows.close_bdev(cl, co)
    f40 = [bitmap.allocated_clusters(cl, a) for a in cos]
    ts = trees(w, p)
    before = [{'own': int(t[lo]['num_allocated_clusters']), 'f4': f.ranges}
              for t, f in zip(ts, f40)]
    st0 = [store_listing(w, p, slc=i) for i in range(nsl)]
    v = create_snapshot(w, p, o, name)
    st1 = [store_listing(w, p, slc=i) for i in range(nsl)]
    dmds = []
    for i in range(nsl):
        pre = '' if nsl == 1 else ' (slice %d)' % i
        check(st1[i]['free_clusters'] == st0[i]['free_clusters'], 'a quiescent take changed '
              'free_clusters%s %s -> %s' % (pre, st0[i]['free_clusters'],
                                            st1[i]['free_clusters']))
        dmd = int(st1[i]['used_md_pages']) - int(st0[i]['used_md_pages'])
        check(MD_PAGES_PER_TAKE[0] <= dmd <= MD_PAGES_PER_TAKE[1], 'a quiescent take used %d '
              'metadata pages%s, want %d to %d' % (dmd, pre, MD_PAGES_PER_TAKE[0],
                                                  MD_PAGES_PER_TAKE[1]))
        dmds.append(dmd)
    cv = flows.volume_bdev(w, p, v)
    hv = aliases(w, p, v)[1]
    reads = {}
    try:
        for b in (co, cv) + ((hv,) if nsl == 1 else ()):
            reads[b] = {'runs': checker.read_blocks(cl, b, 0, n),
                        'raw': _raw_reads(cl, b, n, starts)}
    finally:
        for b in (co, cv) + ((hv,) if nsl == 1 else ()):
            flows.close_bdev(cl, b)
    if nsl > 1:
        # the hidden snapshots of every slice, decoded in volume order
        reads['the hidden snapshots cb-%s' % names.hex16(v.id)] = hidden_image(
            w, p, v, n, raw_lbas=sorted(ref['raw']))
    probs = image_problems(ref, reads, '%s right before the take' % co)
    check(not probs, 'quiescent snapshot %s of %s: %s' % (name, o.name, '; '.join(probs)))
    lv, lh = names.volume_lvol(v.id), names.snapshot_lvol(v.id)
    afters = []
    for i, t in enumerate(trees(w, p)):
        c3o, c3v = aliases(w, p, o, i)[0], aliases(w, p, v, i)[0]
        after = {'own': {k: int((t.get(k) or {}).get('num_allocated_clusters', -1))
                         for k in (lo, lv, lh)},
                 'f4': {lo: bitmap.allocated_clusters(cl, c3o).ranges,
                        lv: bitmap.allocated_clusters(cl, c3v).ranges}}
        probs = take_move_problems(before[i], after, lo, lv, lh)
        check(not probs, 'quiescent snapshot %s of %s%s: %s'
              % (name, o.name, '' if nsl == 1 else ' (slice %d)' % i, '; '.join(probs)))
        afters.append(after)
    if nsl == 1:
        return v, {'md_pages': dmds[0], 'free_clusters': st1[0]['free_clusters'], 'blocks': n,
                   'garbage_blocks': len(garbage), 'raw_blocks': len(ref['raw']),
                   'origin_clusters_before': before[0]['own'], 'allocated_clusters':
                   f40[0].allocated_clusters, 'own_after': afters[0]['own']}
    return v, {'md_pages': dmds, 'free_clusters': [x['free_clusters'] for x in st1],
               'blocks': n, 'garbage_blocks': len(garbage), 'raw_blocks': len(ref['raw']),
               'origin_clusters_before': [x['own'] for x in before],
               'allocated_clusters': [x.allocated_clusters for x in f40],
               'own_after': [x['own'] for x in afters]}


def _legs_equal(w, p):
    """The legs after a take: the metadata legs byte-equal over the metadata (sha256 on the
    DNs), the data legs equal over every region (checker.compare_legs on the primary)."""
    r = w.record
    pc = flows.prim_name(w, p)
    hs = {}
    for x in p.slices:                          # every slice's
        md = x.md_group
        off = lin.data_offset_of(md.data_size, p.region_size)
        hx = lin.leg_hashes(w, p, {lg.id: [lin.md_range(off, md.data_size)] for lg in md.legs})
        vals = {y['md'] for y in hx.values()}
        check(len(vals) == 1, 'metadata legs differ: %s' % hx)
        hs.update(hx)
    cl = flows.clients(w)(pc)
    regions = 0
    for g in [g for x in p.slices for g in x.data_groups]:
        st = cl.get_mirror(flows.mirror_name(w, p, g, pc))
        rs = list(range(int(st['region_count'])))
        checker.assert_legs_equal(cl, st, rs, what='data mirror %s' % names.hex16(g.id))
        regions += len(rs)
    return {'md_legs': len(hs), 'data_regions': regions, 'groups': len(r.groups(p))}


def snapshot(w):
    """A snapshot under journaled loads through both hosts, against
    the barrier's cuts; a quiescent snapshot byte-identical to its origin."""
    c, ev = setup(w, SNAP_MIB)
    r, p, exp = c.r, c.p, c.exp
    A = c.A
    o = r.volume(p, ORIGIN)
    n = exp.blocks
    half = n // 2
    D = deadline_ms(w)
    sload = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='sload', offset=0,
                                     num=half, assume_zero=True, wz_pct=5, unmap_pct=5)
    kload = None
    if c.kh is not None:
        kload = loads.KernelLoad.for_world(w, c.kh, exp.nqn, exp.nsid, name='kload',
                                           offset=half, num=n - half, assume_zero=True,
                                           wz_pct=5, unmap_pct=5)
    kmark = c.kh.klog.mark('M7 snapshot') if c.kh is not None else None
    sload.start()
    if kload is not None:
        kload.start()
    loads.wait_progress(sload, 100)
    if kload is not None:
        loads.wait_progress(kload, 100)
    time.sleep(LOAD_S)
    gname = fo.gate_name(w, p, exp.ns, A)
    g0 = fo.gate_get(w, A, gname) or {}
    mark = w.agent_mark(A)
    journals = {'spdk': sload.journal}
    if kload is not None:
        journals['kernel'] = kload.journal
    bar = Barrier(w, A, journals)
    try:
        s1 = create_snapshot(w, p, o, 's1')
    finally:
        bar.close()
    td = names.hex16(s1.id)
    out = Result(t1=bar.t1, t2=bar.t2)
    check(bar.t2 is not None, 'snapshot s1: no barrier (no snapshot_suspended event)')
    bar.check_gates([gname], 'snapshot s1')
    out['tree'] = _tree_checks(w, p, o, s1)
    g1 = fo.gate_get(w, A, gname) or {}
    check(g1.get('state') == 'active', 'gate %s is %s after the take' % (gname, g1.get('state')))
    n0 = (g0.get('counters') or {}).get('suspends')
    n1 = (g1.get('counters') or {}).get('suspends')
    check(n0 is not None and n1 == n0 + 1, 'gate %s suspends %s -> %s, want one more'
          % (gname, n0, n1))
    calls = _take_rpcs(w, A, mark, gname, td)
    probs = in_order(calls, 'suspend', 'snapshot', 'checked', 'resume', 'clone')
    probs += take_count_problems(calls, len(p.slices))
    check(not probs, 'snapshot s1: the take\'s calls %s: %s' % (calls, '; '.join(probs)))
    evs = take_events(w, A, td, mark)
    made = [e for e in evs if e['event'] == EV['made']]
    check(made, 'snapshot s1: no snapshot_made event')
    sus = [e for e in evs if e['event'] == EV['suspended']]
    out['take'] = {'drain_ms': (sus[-1] if sus else {}).get('drain_ms'),
                   'window': made[-1].get('window'), 'pause': made[-1].get('pause')}
    out['calls'] = calls
    nsl = len(p.slices)
    cv, hv = aliases(w, p, s1)
    # over several slices the snapshot volume is its stripe; the hidden snapshots have no
    # single bdev
    # (hidden_problems holds them to what the stripe reads, which the cut verifies)
    cv = flows.volume_bdev(w, p, s1)
    kinds = (('c3', cv), ('cb', hv)) if nsl == 1 else (('c3', cv),)
    cuts = {}
    for label in journals:
        cuts[label] = {b: bar.cut(label, os.path.join(w.dir, 's1-%s-%s.cut' % (label, b)))
                       for b, _x in kinds}
    rng_of = {'spdk': (0, half), 'kernel': (half, n - half)}

    def verify_cuts(what):
        res = {}
        for label, files in cuts.items():
            lo, cnt = rng_of[label]
            for b, bdev in kinds:
                res['%s %s' % (label, b)] = verify_on_cn(w, flows.prim_name(w, p), bdev, lo,
                                                         cnt, files[b], record=True)
        if nsl > 1:
            res['cb'] = hidden_problems(w, p, s1, 'snapshot s1, %s' % what)
        out['verify_' + what] = res
    verify_cuts('at_take')
    time.sleep(MORE_S)
    sst = sload.stop()
    sload.assert_clean()
    out['sload'] = {k: sst.get(k) for k in ('ios', 'writes', 'reads', 'max_pause_ms',
                                            'max_ok_pause_ms')}
    check_pause(sst, D, 'the SPDK host, the deadline')
    if kload is not None:
        kst = kload.stop()
        kload.assert_clean()
        out['kload'] = {k: kst.get(k) for k in ('ios', 'writes', 'reads', 'max_pause_ms',
                                               'max_write_ms')}
        check_pause(kst, D, 'the kernel host, the deadline')
        kerr = lhost_errors(c, kmark)
        check(not kerr, 'the kernel log shows errors since the mark: %s' % ' | '.join(kerr[:8]))
    verify_cuts('after_load')
    out['verify_origin'] = {'spdk': {k: v for k, v in sload.verify(record=True).items()
                                     if k in ('checked', 'lost', 'back_in_time', 'unexpected')}}
    if kload is not None:
        out['verify_origin']['kernel'] = {k: v for k, v in kload.verify(record=False).items()
                                          if k in ('checked', 'lost', 'back_in_time',
                                                   'unexpected')}

    # a quiescent take: nothing allocated, two root pages (up to four), byte-identical to the
    # origin as read right before it
    _s2, out['quiescent'] = _quiescent_take(w, p, o, 's2')
    out['legs'] = _legs_equal(w, p)
    w.save_flow(snapshot=out)
    finish(c, ev)
    return out


def lhost_errors(c, kmark):
    """The kernel log's error lines since kmark (none without a kernel host)."""
    if c.kh is None or kmark is None:
        return []
    return lhost.kernel_errors(c.kh.klog.findings(kmark))


# -- snapshot_diverge ------------------------------------------------------------------------------

def _shared_clusters(w, p, v, lo_cluster, n):
    """n volume clusters at or above lo_cluster that the snapshot volume v shares with its
    hidden snapshot (F4 of its c3: held by it or an ancestor; over several slices F4 of
    each slice's c3 mapped back to volume clusters by the stripe's map)."""
    cl = flows.clients(w)(flows.prim_name(w, p))
    have = set()
    for i, (cv, _hv) in enumerate(slice_aliases(w, p, v)):
        have |= {flows.volume_cluster(p, i, m) for m in
                 bitmap.clusters_of(bitmap.allocated_clusters(cl, cv).ranges)}
    return sorted(x for x in have if x >= lo_cluster)[:n]


def _discard_frees_nothing(w, p, o, exp, journal, sh, cluster):
    """Decision row 25, item (14) (an unmap on a clone frees no cluster): a whole-cluster unmap
    on the origin (a clone) of cluster, one it holds a copy of (a shared cluster its single-block
    write copied, which no later write of the case touches), frees no cluster: free_clusters and the
    origin's own num_allocated_clusters unchanged (asserted, so that a change is noticed). F4 is
    recorded only: it counts the hidden snapshot's clusters too, so it cannot show the origin's
    own."""
    cl = flows.clients(w)(flows.prim_name(w, p))
    cos = [x for x, _y in slice_aliases(w, p, o)]
    lo = names.volume_lvol(o.id)

    def f4():
        return sum(bitmap.allocated_clusters(cl, x).allocated_clusters for x in cos)
    own0 = own_clusters(w, p, [lo])[lo]
    f40 = f4()
    st0 = free_clusters(w, p)
    io = flows.HostIo(exp, sh=sh, journal=journal)
    res = io.discard(cluster * CLUSTER_BLOCKS, CLUSTER_BLOCKS)
    check(res['ok'], 'the discard of cluster %d of %s failed: %s' % (cluster, o.name, res))
    own1 = own_clusters(w, p, [lo])[lo]
    f41 = f4()
    st1 = free_clusters(w, p)
    one = len(st0) == 1
    check(st1 == st0 and own1 == own0,
          'a whole-cluster discard of cluster %d of %s (its own copy), which has a snapshot, '
          'changed free_clusters %s -> %s or its num_allocated_clusters %d -> %d: the candidate '
          'difference of plan 5.2 (M7_DESIGN 10 item 3) no longer holds; record the change'
          % (cluster, o.name, st0[0] if one else st0, st1[0] if one else st1, own0, own1))
    return {'cluster': cluster, 'free_clusters': st1[0] if one else st1, 'own_clusters': own1,
            'f4_before': f40, 'f4_after': f41}


def _merge_under_io(c, p, o, v, exp, expv, journal):
    """A merge under a live gate: the snapshot volume deleted (its namespace, then the volume)
    while a journaled load runs on the origin through its gate, so that the GC merges cb-{v}
    into c3-{o} in the converge of the delete under that IO. The load sees no error and a
    longest pause below the suspend deadline; cb-{v} is gone and c3-{o} is no clone; the
    origin verifies clean against its journal; the space adds up."""
    w = c.w
    D = deadline_ms(w)
    ld = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='lmerge', offset=0,
                                  num=exp.blocks, journal=journal, append=True, wz_pct=5,
                                  unmap_pct=5)
    ld.start()
    loads.wait_progress(ld, 100)
    flows.delete_namespace(w, p, expv.ns)
    if c.kh is not None:
        c.kh.wait_no_head(expv.nqn, expv.nsid)
    wait_until(lambda: c.sh.client.get_bdev(expv.spdk_bdev) is None, flows.HOST_WAIT_S, 0.2,
               'bdev %s to go from the host process' % expv.spdk_bdev)
    pc = flows.prim_name(w, p)
    m = w.agent_mark(pc)
    hv = names.snapshot_lvol(v.id)
    flows.delete_volume(w, p, v)
    _gc_in_same_converge(w, p, v, hv, m)
    merge_ms = [x.get('duration_ms') for x in flows.agent_rpcs(w, pc, m)
                if x.get('method') == 'bdev_lvol_delete'
                and str(flows.rpc_params(x).get('name', '')).endswith('/' + hv)]
    time.sleep(LOAD_S / 2)
    st = ld.stop()
    ld.assert_clean()
    pause = float(st.get('max_pause_ms') or 0)
    check(pause < D, 'a merge under the live gate of %s: the SPDK host paused %.0f ms, the '
          'deadline is %d ms' % (o.name, pause, D))
    for t in trees(w, p):
        e = t.get(names.volume_lvol(o.id)) or {}
        check(hv not in t and not e.get('clone') and not e.get('base_snapshot'),
              'after the merge under IO: %s %s, %s %s' % (hv, 'left' if hv in t else 'gone',
                                                         names.volume_lvol(o.id),
                                                         {k: e.get(k) for k in (
                                                             'clone', 'base_snapshot')}))
    ver = verify_on_host(w, exp, journal)
    probs = space_problems(w, p)
    check(not probs, 'after the merge under IO: %s' % '; '.join(probs))
    return {'load': {k: st.get(k) for k in ('ios', 'writes', 'max_pause_ms')},
            'merge_ms': merge_ms[-1] if merge_ms else None, 'verify': ver}


def _wait_ana(c, expv):
    """The kernel host sees both namespaces' paths as the roles want."""
    f5.wait_ana(c)
    if c.kh is not None:
        c.kh.wait_ana(expv.nqn, expv.nsid, flows.ana_want(c.w, c.p), flows.HOST_WAIT_S)


def snapshot_diverge(w):
    """The origin and a snapshot volume taken under its load diverge
    independently, through both hosts, across a handover and a takeover, partial copy-on-writes
    on both included; the space adds up; a discard on the origin frees nothing; the cluster
    owners after a clean unload; the snapshot volume deleted under the origin's load (a merge
    under a live gate)."""
    c, ev = setup(w, DIVERGE_MIB)
    r, p, exp, sh = c.r, c.p, c.exp, c.sh
    A = c.A
    D = deadline_ms(w)
    o = r.volume(p, ORIGIN)
    n = exp.blocks
    q = n * 3 // 4
    jo = os.path.join(w.dir, 'o.journal')
    jv = os.path.join(w.dir, 'v.journal')
    out = Result()
    # o filled: its top quarter first and alone, then [0, 3/4) under a load that runs across
    # the take, so that nothing writes the top quarter of o after the take (its clusters stay
    # shared with the snapshot for the single-block writes below)
    top = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='fill_top', offset=q,
                                   num=n - q, journal=jo, assume_zero=True, wz_pct=5,
                                   unmap_pct=5)
    top.start()
    loads.wait_progress(top, 100)
    time.sleep(LOAD_S / 2)
    tst = top.stop()
    top.assert_clean()
    out['fill_top'] = {k: tst.get(k) for k in ('ios', 'writes', 'max_pause_ms')}
    check_pause(tst, D, 'fill_top, the deadline')
    fill = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='fill', offset=0, num=q,
                                    journal=jo, assume_zero=True, append=True, wz_pct=5,
                                    unmap_pct=5)
    fill.start()
    loads.wait_progress(fill, 100)
    time.sleep(LOAD_S)
    bar = Barrier(w, A, {'o': jo})
    try:
        v = create_snapshot(w, p, o, 'v')
    finally:
        bar.close()
    check(bar.t2 is not None, 'snapshot v: no barrier')
    bar.check_gates([fo.gate_name(w, p, exp.ns, A)], 'snapshot v')
    time.sleep(2.0)
    fst = fill.stop()
    fill.assert_clean()
    out['fill'] = {k: fst.get(k) for k in ('ios', 'writes', 'max_pause_ms')}
    check_pause(fst, D, 'fill (across the take of v), the deadline')
    bar.cut('o', jv)
    out['cut'] = {'t1': bar.t1['o'], 't2': bar.t2['o']}

    # the snapshot volume as namespace 2 of the subsystem, at both hosts
    ns2 = flows.create_namespace(w, p, exp.ss, v)
    expv = flows.exp_of(w, p, ns2)
    flows.attach_spdk(w, sh, expv)
    if c.kh is not None:
        flows.connect_kernel(w, c.kh, expv)
    out['verify_take'] = {'o': verify_on_host(w, exp, jo), 'v': verify_on_host(w, expv, jv)}

    # partial copy-on-write: single blocks in the middle of clusters above 3/4 that the hidden
    # snapshot holds and neither volume wrote since the take; each copies its cluster on each
    # volume (num_allocated_clusters one more per cluster on both, nothing else writing)
    shared = _shared_clusters(w, p, v, q // CLUSTER_BLOCKS, SHARED_WRITES)
    check(shared, 'no cluster above block %d is shared with the snapshot' % q)
    co, cv = names.volume_lvol(o.id), names.volume_lvol(v.id)
    t0 = own_clusters(w, p, [co, cv])
    io_o = flows.HostIo(exp, sh=sh, journal=jo)
    io_v = flows.HostIo(expv, sh=sh, journal=jv)
    for x in shared:
        for io, off in ((io_o, CLUSTER_BLOCKS // 2), (io_v, CLUSTER_BLOCKS // 2 + 1)):
            res = io.write(x * CLUSTER_BLOCKS + off, 1)
            check(res['ok'], 'a single-block write in shared cluster %d failed: %s' % (x, res))
    t1 = own_clusters(w, p, [co, cv])
    grew = {k: t1[k] - t0[k] for k in (co, cv)}
    check(all(g == len(shared) for g in grew.values()), 'single-block writes in the %d shared '
          'clusters %s: num_allocated_clusters grew by %s, want %d on each volume (one partial '
          'copy-on-write per cluster and volume)' % (len(shared), shared, grew, len(shared)))
    out['shared_clusters'] = shared
    out['shared_copied'] = grew

    # both written: loads on [0, 3/4)
    lo_ = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='lo', offset=0, num=q,
                                   journal=jo, append=True, wz_pct=5, unmap_pct=5)
    lv = loads.SpdkLoad.for_world(w, expv.sp, expv.ss, expv.nsid, name='lv', offset=0, num=q,
                                  journal=jv, append=True, wz_pct=5, unmap_pct=5)
    lo_.start()
    lv.start()
    loads.wait_progress(lo_, 100)
    loads.wait_progress(lv, 100)
    time.sleep(LOAD_S)
    for ld in (lo_, lv):
        st = ld.stop()
        ld.assert_clean()
        out[ld.name] = {k: st.get(k) for k in ('ios', 'writes', 'max_pause_ms')}
        check_pause(st, D, '%s, the deadline' % ld.name)
    out['verify_diverged'] = {'o': verify_on_host(w, exp, jo), 'v': verify_on_host(w, expv, jv)}

    # across a handover (clean load) and a takeover back (dirty load)
    ho = fo.handover(w, p)
    _wait_ana(c, expv)
    out['verify_handover'] = {'o': verify_on_host(w, exp, jo), 'v': verify_on_host(w, expv, jv)}
    to = fo.takeover(w, p, what='takeover (snapshot_diverge)')
    out['takeover'] = {'out_legs': flows.legs_not_healthy(w, p), 'total_s': to.total_s}
    flows.wait_legs_healthy(w, p, what='the legs healthy after the takeover')
    fo.come_back(w, to.old)
    _wait_ana(c, expv)
    out['verify_takeover'] = {'o': verify_on_host(w, exp, jo), 'v': verify_on_host(w, expv, jv)}
    out['handover_s'] = ho.total_s

    # space, the discard, the cluster owners after a clean unload
    probs = space_problems(w, p)
    check(not probs, 'snapshot_diverge: %s' % '; '.join(probs))
    out['discard'] = _discard_frees_nothing(w, p, o, exp, jo, sh, shared[0])
    out['verify_discard'] = {'o': verify_on_host(w, exp, jo)}
    path = os.path.join(w.dir, 'md-owners.img')
    ho2 = fo.handover(w, p, after_release=lambda: owners.check_slices(w, p, path),
                      what='handover (cluster owners)')
    own = ho2.after_release
    check(not own['problems'], 'cluster owners after a clean unload: %s'
          % '; '.join(own['problems'][:8]))
    out['owners'] = {k: own.get(k) for k in ('clean', 'blobs', 'mapped', 'used', 'names')}
    _wait_ana(c, expv)

    # a merge under a live gate: v deleted while a load runs on o
    out['merge_under_io'] = _merge_under_io(c, p, o, v, exp, expv, jo)
    w.save_flow(snapshot_diverge=out)
    finish(c, ev)
    return out


# -- snapshot_torn ---------------------------------------------------------------------------------

class TornCase:
    """snapshot_torn's state: the case, the keeper of the agents' snapshot events, the origin's
    journal and load, the marks of the agents' logs at each step's start, the steps' results."""

    def __init__(self, c, events):
        self.c = c
        self.events = events
        self.w = c.w
        self.p = c.p
        self.o = c.r.volume(c.p, ORIGIN)
        self.half = c.exp.blocks // 2
        self.journal = os.path.join(c.w.dir, 'o.journal')
        self.first = True
        self.ld = None
        self.marks = {}
        self.out = Result()

    def start(self, name):
        c = self.c
        self.marks = flows.marks(self.w, list(self.w.cn_names()))
        self.ld = loads.SpdkLoad.for_world(self.w, c.exp.sp, c.exp.ss, c.exp.nsid, name=name,
                                           offset=0, num=self.half, journal=self.journal,
                                           assume_zero=self.first, append=not self.first,
                                           wz_pct=5, unmap_pct=5)
        self.first = False
        self.ld.start()
        loads.wait_progress(self.ld, 100)
        time.sleep(LOAD_S / 2)

    def journals(self):
        return {'o': self.journal}

    def torn(self, v):
        """The torn deletes of v on every CN since the step's start (snapshot_torn events)."""
        td = names.hex16(v.id)
        return sum(torn_count(self.w, n, td, m) for n, m in self.marks.items())

    def end(self, v, cut_sizes, what):
        """The step's end: the load stopped and clean, the origin verified against its journal
        (intact), the snapshot volume against the cut, then deleted (the GC merges its hidden
        snapshot): the step's measurements."""
        w, p = self.w, self.p
        st = self.ld.stop()
        self.ld.assert_clean()
        res = {'load': {k: st.get(k) for k in ('ios', 'writes', 'max_pause_ms',
                                               'max_ok_pause_ms')}}
        vo = self.ld.verify(record=True)
        res['verify_origin'] = {k: vo.get(k) for k in ('checked', 'lost', 'back_in_time')}
        v = w.record.volume(p, v.id)
        check(model.Record.volume_created(v), '%s: snapshot %s not created' % (what, v.name))
        cut = cut_journal(self.journal, cut_sizes['o'], os.path.join(w.dir, '%s.cut' % v.name))
        _cv, hv = aliases(w, p, v)
        cv = flows.volume_bdev(w, p, v)             # its stripe over several slices
        res['verify_snapshot'] = verify_on_cn(w, flows.prim_name(w, p), cv, 0, self.half, cut)
        assert_snapshots_sound(w, p, what)
        res['torn'] = self.torn(v)
        flows.delete_volume(w, p, v)
        check(all(names.snapshot_lvol(v.id) not in t for t in trees(w, p)),
              '%s: %s left after its volume went' % (what, hv))
        return res


def _expect_stop(fn, what):
    try:
        fn()
    except Stopped as e:
        log('%s: %s', what, e)
        return
    raise TestFail('%s: the stop did not cut the take' % what)


def _held(tc, name, event, stop, what):
    """A take of snapshot volume name of the origin, held at event on the primary and stopped
    there (held_take); the event's record is in the holder stop fills."""
    w, p = tc.w, tc.p
    A = tc.c.A
    _expect_stop(lambda: held_take(w, A, event,
                                   lambda: create_snapshot(w, p, tc.o, name), stop, what,
                                   sp=p.id), what)
    return w.record.volume(p, name)


def _takeover_after(tc, held, what):
    """A takeover by the other CN after the stop killed the primary (the fault is the kill's),
    then the legs healthy again (the new primary's agent re-adds an out leg by itself). The
    takeover, with own_s: the time from the kill to the takeover's start, the case's own (its
    wait at the hold), which the takeover's pause guard (flows_m5.pause_guard) adds as it adds
    a takeover's inspection."""
    w = tc.w
    own_s = max(0.0, time.monotonic() - held['fault'])
    to = fo.takeover(w, tc.p, kill=False, what=what)
    flows.wait_legs_healthy(w, tc.p, what='%s: the legs healthy' % what)
    to['own_s'] = round(own_s, 3)
    return to


def _take_without_barrier(tc, to, v, what):
    """The new primary took v in the takeover's converge with no barrier: its snapshot_made
    event names no gate (the take comes before the gates' attach, which are no_base in it), so
    that the cut at the kill is the oracle of its take (nothing reached the origin between the
    kill and the take)."""
    made = [e for e in take_events(tc.w, to.new, names.hex16(v.id), to.marks[to.new])
            if e['event'] == EV['made']]
    check(made and not made[-1].get('gates'), '%s: %s\'s take of %s had the gates %s; want '
          'none (no barrier before the gates attach)'
          % (what, to.new, v.name, made[-1].get('gates') if made else '? (no snapshot_made '
                                                                      'event)'))
    return made[-1]


def _takeover_pause(tc, res, to, what):
    """The load's longest pause across the takeover within the takeover pause guard
    (flows_m5.pause_guard: T_io, plus the case's own time from the kill to the takeover); the
    guard in seconds."""
    return f5.pause_guard(tc.c, {'spdk': res['load']}, 'takeover', what, own_s=to.own_s)


def _back(tc, to):
    fo.come_back(tc.w, to.old)
    f5.wait_ana(tc.c)


def _k1(tc):
    """K1: the primary killed after the suspend: the next primary takes with no barrier (its
    gate has no base yet), and reports nothing torn."""
    w, p, c = tc.w, tc.p, tc.c
    A = c.A
    tc.start('k1')
    held = {}
    v = _held(tc, 'k1', EV['suspended'], kill_at(w, A, held, tc.journals()), 'K1')
    check(not model.Record.volume_created(v), 'K1: k1 created before the takeover')
    to = _takeover_after(tc, held, 'takeover (K1)')
    torn = torn_count(w, to.new, names.hex16(v.id), to.marks[to.new])
    check(not torn, 'K1: a false torn: %d snapshot_torn events' % torn)
    _take_without_barrier(tc, to, v, 'K1')
    res = tc.end(v, held['cut'], 'K1')
    res['pause_guard_s'] = _takeover_pause(tc, res, to, 'K1: the takeover')
    _back(tc, to)
    res.update(total_s=to.total_s, timing=to.timing, own_s=to.own_s)
    return res


def _k2(tc):
    """K2: the primary killed between snapshot and clone (its gate still suspended), at its
    first snapshot_taken event (the hold stops the first slice's): the next primary records the
    torn rule's snapshot_torn event before its first delete, deletes the hidden snapshot (merged
    into the origin), takes again. Over several slices (stripe/design/DESIGN.md 13.4) the kill
    comes after slice 0's snapshot: the take cut between slices, the torn event names slice 0's
    pieces, whose hidden snapshot goes."""
    w, p, c = tc.w, tc.p, tc.c
    A, B = c.A, c.B
    done = [p.slices[0].id]
    tc.start('k2')
    held = {}
    v = _held(tc, 'k2', EV['snapshot'], kill_at(w, A, held, tc.journals()), 'K2')
    check((held.get('event') or {}).get('slice_idx') in (0, None), 'K2: the kill came at %s, '
          'want slice 0\'s snapshot' % held.get('event'))
    to = _takeover_after(tc, held, 'takeover (K2)')
    td = names.hex16(v.id)
    recs = w.agent_records(B, to.marks[B])
    seq = [('torn' if x.get('event') == EV['torn'] and x.get('td_id') == td else
            x.get('method')) for x in recs
           if (x.get('msg') == TIMELINE and x.get('event') == EV['torn'])
           or (x.get('msg') == world.MSG_TGT_RPC and not world.is_read_method(
               x.get('method') or ''))]
    first_del = seq.index('bdev_lvol_delete') if 'bdev_lvol_delete' in seq else len(seq)
    check('torn' in seq and seq.index('torn') < first_del, 'K2: %s deleted before its '
          'snapshot_torn event: %s' % (B, seq))
    torn_ev = [x for x in recs if x.get('msg') == TIMELINE and x.get('event') == EV['torn']
               and x.get('td_id') == td]
    found = sorted(str(x).split(':', 1)[0] for x in (torn_ev[0].get('found_volume_hidden')
                                                     or ())) if torn_ev else []
    check(found == [names.hex16(x) for x in done], 'K2: the torn event found pieces in slices '
          '%s, want %s' % (found, [names.hex16(x) for x in done]))
    ms = flows.writes(w, B, to.marks[B])
    probs = in_order(ms, 'bdev_lvol_load_lvstore', 'bdev_lvol_delete', 'bdev_lvol_snapshot',
                     'bdev_lvol_clone')
    check(not probs, 'K2: %s\'s calls: %s' % (B, '; '.join(probs)))
    check(torn_count(w, B, td, to.marks[B]) == 1, 'K2: torn %d, want 1'
          % torn_count(w, B, td, to.marks[B]))
    hidden = [x for x in lvol_deletes(w, B, to.marks[B]) if x == names.snapshot_lvol(v.id)]
    if len(p.slices) > 1:
        check(len(hidden) == len(done), 'K2: %s deleted %d hidden snapshots of %s, want %d (the '
              'slices the dead take snapshot)' % (B, len(hidden), v.name, len(done)))
    _take_without_barrier(tc, to, v, 'K2')
    res = tc.end(v, held['cut'], 'K2')
    res['pause_guard_s'] = _takeover_pause(tc, res, to, 'K2: the takeover')
    _back(tc, to)
    res.update(total_s=to.total_s, timing=to.timing, own_s=to.own_s,
               torn_event=torn_ev[0] if torn_ev else None)
    return res


def _k4(tc):
    """K4: the primary killed after a clone, before the made note (at its first
    snapshot_clone event: slice 0's): the next primary finds the pieces and the record not
    created: torn (the clone deleted first, then the hidden snapshot of every slice), taken
    again."""
    w, p, c = tc.w, tc.p, tc.c
    A, B = c.A, c.B
    tc.start('k4')
    held = {}
    v = _held(tc, 'k4', EV['clone'], kill_at(w, A, held, tc.journals()), 'K4')
    to = _takeover_after(tc, held, 'takeover (K4)')
    dels = lvol_deletes(w, B, to.marks[B])
    nsl = len(p.slices)
    want = [names.volume_lvol(v.id)] + [names.snapshot_lvol(v.id)] * nsl
    check(dels[:len(want)] == want, 'K4: %s deleted %s, want %s first' % (B, dels, want))
    torn = torn_count(w, B, names.hex16(v.id), to.marks[B])
    check(torn == 1, 'K4: torn %d, want 1' % torn)
    _take_without_barrier(tc, to, v, 'K4')
    res = tc.end(v, held['cut'], 'K4')
    res['pause_guard_s'] = _takeover_pause(tc, res, to, 'K4: the takeover')
    _back(tc, to)
    res.update(total_s=to.total_s, timing=to.timing, own_s=to.own_s)
    return res


def _k5_same(tc):
    """K5, same machine: the made note written, the agent killed (its dnv_tgt alive) before its
    reply; the agent started again over the same local store and term adopts the snapshot (no
    torn, no lvol call)."""
    w, p, c = tc.w, tc.p, tc.c
    A = c.A
    tc.start('k5a')
    held = {}
    bar = Barrier(w, A, tc.journals())
    try:
        v = _held(tc, 'k5a', EV['made'], stop_at(w, A, held), 'K5 (same machine)')
    finally:
        bar.close()
    check(not model.Record.volume_created(v), 'K5: read back created before the stop')
    bar.check_gates([fo.gate_name(w, p, c.exp.ns, A)], 'K5 (same machine)')
    tc.events.keep()
    m = w.agent_mark(A)
    w.start_agent(A)
    flows.check_rows(goagents.sync_cn(w, A), 'K5: %s, its agent started again' % A)
    lv = [x for x in flows.writes(w, A, m) if x.startswith('bdev_lvol_')]
    check(not lv, 'K5: the agent started again called %s; it should adopt' % lv)
    v = w.record.volume(p, v.id)
    check(model.Record.volume_created(v) and tc.torn(v) == 0, 'K5: created %s, torn %d'
          % (v.created, tc.torn(v)))
    res = tc.end(v, bar.t2, 'K5 (same machine)')
    check_pause(res['load'], deadline_ms(w), 'K5 (same machine), the deadline')
    return res


def _k5_kill(tc):
    """K5 with a kill: the made note written, the primary killed before its reply: another
    primary (another term, another CN's local store) retakes it as torn."""
    w, p, c = tc.w, tc.p, tc.c
    A = c.A
    tc.start('k5b')
    held = {}
    v = _held(tc, 'k5b', EV['made'], kill_at(w, A, held, tc.journals()), 'K5 (kill)')
    to = _takeover_after(tc, held, 'takeover (K5)')
    torn = torn_count(w, to.new, names.hex16(v.id), to.marks[to.new])
    check(torn == 1, 'K5 (kill): torn %d, want 1' % torn)
    _take_without_barrier(tc, to, v, 'K5 (kill)')
    res = tc.end(v, held['cut'], 'K5 (kill)')
    res['pause_guard_s'] = _takeover_pause(tc, res, to, 'K5 (kill): the takeover')
    _back(tc, to)
    res.update(total_s=to.total_s, timing=to.timing, own_s=to.own_s)
    return res


def _k2_alive(tc):
    """K2': the agent killed inside the window (at its snapshot_taken event), its dnv_tgt
    alive: the gate stays suspended; the agent started again deletes the torn snapshot and does
    not take while the gate is suspended (its first pass, the start-up pass over the requests
    it holds (cnagent.md CN2), leaves the snapshot volume's rows pending: its observation,
    read by GetCntlrInfo before any syncup), resumes the gate (it holds no barrier) and takes
    in a later pass under a barrier of its own (its snapshot_made event names the gate, its
    calls resume then suspend the gate); the SPDK load sees no error and a pause below the
    deadline plus the converge's time."""
    w, p, c = tc.w, tc.p, tc.c
    A = c.A
    tc.start('k2p')
    held = {}
    v = _held(tc, 'k2p', EV['snapshot'], stop_at(w, A, held), 'K2\'')
    td = names.hex16(v.id)
    gname = fo.gate_name(w, p, c.exp.ns, A)
    g = fo.gate_get(w, A, gname) or {}
    check(g.get('state') == 'suspended', 'K2\': gate %s is %s after the stop' % (gname,
                                                                                g.get('state')))
    tc.events.keep()
    t0 = time.monotonic()
    m = w.agent_mark(A)
    w.start_agent(A)
    # the start-up pass's rows: the agent's latest observation until a syncup comes
    first = goagents.reply_rows(goagents.get_cntlr_info(w, p, w.record.primary(p)), A)
    bar = Barrier(w, A, tc.journals())
    try:
        rows = goagents.sync_cn(w, A, passes=2)
    finally:
        bar.close()
    conv_ms = (time.monotonic() - t0) * 1000.0
    flows.check_rows(rows, 'K2\': %s, its agent started again' % A)
    v = w.record.volume(p, v.id)
    check(model.Record.volume_created(v) and tc.torn(v) == 1, 'K2\': created %s, torn %d'
          % (v.created, tc.torn(v)))
    pend = [x for x in first if x['status'] == 'pending' and v.id in (x.get('ids') or ())
            and str(x.get('field', '')).startswith('td_id_to_volume')]
    check(pend, 'K2\': the start-up pass of the agent started again did not leave the take '
          'pending while %s was suspended: %s' % (gname, flows.rows_text(
              [x for x in first if v.id in (x.get('ids') or ())]) or 'no row of %s' % td))
    ops = [x.get('method') for x in flows.agent_rpcs(w, A, m)
           if x.get('method') in ('dnv_gate_suspend', 'dnv_gate_resume')
           and flows.rpc_params(x).get('name') == gname]
    probs = in_order(ops, 'dnv_gate_resume', 'dnv_gate_suspend', 'dnv_gate_resume')
    check(not probs, 'K2\': the agent\'s calls on %s %s: %s' % (gname, ops, '; '.join(probs)))
    made = [e for e in take_events(w, A, td, m) if e['event'] == EV['made']]
    check(made and list(made[-1].get('gates') or ()) == [gname], 'K2\': the retake\'s gates '
          '%s, want [%s] (a barrier of its own)' % (made[-1].get('gates') if made else
                                                    '? (no snapshot_made event)', gname))
    bar.check_gates([gname], 'K2\'')
    res = tc.end(v, bar.t2, 'K2\'')
    check_pause(res['load'], deadline_ms(w) + conv_ms, 'K2\': the deadline + the converge')
    res['converge_ms'] = round(conv_ms, 1)
    res['gate_calls'] = ops
    res['first_pending'] = [x['text'] for x in pend]
    return res


TORN_STEPS = (('K1', _k1), ('K2', _k2), ('K4', _k4), ('K5_same', _k5_same),
              ('K5_kill', _k5_kill), ('K2_alive', _k2_alive))


def snapshot_torn(w):
    """A torn snapshot is found and deleted, never finished nor kept; the origin intact
    after every kill; every retaken snapshot against the cut at the kill. The kills and stops
    come at the CN agent's timeline events (its hold folder): over several slices K2 kills after
    slice 0's snapshot, K4 after slice 0's clone (the first event of each a hold stops)."""
    c, ev = setup(w, TORN_MIB)
    tc = TornCase(c, ev)
    ps = fo.parts(w, [k for k, _fn in TORN_STEPS])
    for key, fn in TORN_STEPS:
        if key in ps:
            log('snapshot_torn: %s', key)
            tc.out[key] = fn(tc)
            w.save_flow(snapshot_torn=tc.out)
            ev.keep()
    finish(c, ev)
    return tc.out


# -- snapshot_delete_order -------------------------------------------------------------------------

class CnIo:
    """Journaled single IOs on an lvol through dnvtest in the primary CN's process (a volume
    not exported, so no gate holds it): flows.HostIo with the CN's client in place of the
    host's. Its descriptor is closed after each use. Over several slices the volume's
    stripe in place of its lvol (alias, on the pool's primary at the time of each use: the
    stripe's name holds the CN's id, and the tree round hands the pool over); aliases: its lvol
    in every slice."""

    def __init__(self, w, pool, v, journal):
        self.w = w
        self.pool = pool
        self.v = v
        self.journal = journal
        self.aliases = [x for x, _y in slice_aliases(w, pool, v)]

    @property
    def alias(self):
        return flows.volume_bdev(self.w, self.pool, self.v)

    def io(self):
        cl = flows.clients(self.w)(flows.prim_name(self.w, self.pool))
        return flows.HostIo(Result(spdk_bdev=self.alias), sh=types.SimpleNamespace(client=cl),
                            journal=self.journal), cl

    def fill(self, first_mib, mib):
        io, cl = self.io()
        bdev = self.alias
        try:
            for k in range(mib * MiB // BLOCK // checker.MAX_IO_BLOCKS):
                res = io.write(first_mib * MiB // BLOCK + k * checker.MAX_IO_BLOCKS,
                               checker.MAX_IO_BLOCKS)
                check(res['ok'], 'a write to %s failed: %s' % (bdev, res))
        finally:
            flows.close_bdev(cl, bdev)

    def verify(self):
        return verify_on_cn(self.w, flows.prim_name(self.w, self.pool), self.alias, 0,
                            self.v.size // BLOCK, self.journal)


def _snap_io(w, p, src, v, name):
    """A CnIo of snapshot volume v whose journal is a copy of src's (taken quiescent)."""
    j = os.path.join(w.dir, '%s.journal' % name)
    cut_journal(src.journal, journal_size(src.journal), j)
    return CnIo(w, p, v, j)


def _gc_in_same_converge(w, p, gone, survivor_hidden, mark):
    """The primary's agent deleted the volume's c3 and then the hidden snapshot in the
    converge of the delete (the GC runs in the sweep)."""
    pc = flows.prim_name(w, p)
    dels = lvol_deletes(w, pc, mark)
    n = len(p.slices)                   # every slice's c3, then every slice's hidden one
    want = [names.volume_lvol(gone.id)] * n + [survivor_hidden] * n
    check(dels == want, 'the delete of %s deleted %s, want %s' % (gone.name, dels, want))


def _two(w, p, b0, origin_first):
    """Part 1 or 2: o written, v taken, 16 MiB more on each; one deleted (the GC merges the
    hidden snapshot in the same converge), the survivor verifies; then it too; the baseline."""
    r = w.record
    tag = 'o_first' if origin_first else 'v_first'
    o = flows.create_volume(w, p, 'o_' + tag, ORDER_MIB)
    io_o = CnIo(w, p, o, os.path.join(w.dir, '%s-o.journal' % tag))
    io_o.fill(0, 64)
    if origin_first:
        # the record refuses the origin's delete while a snapshot of it is not created
        s9 = r.add_volume(p, 's9', 0, snapshot_of=o.id)
        try:
            r.remove_volume(p, o.id)
            raise TestFail('the record deleted %s with a snapshot not created' % o.name)
        except model.RecordError as e:
            log('refused as it should be: %s', e)
        r.remove_volume(p, s9.id)
    v = create_snapshot(w, p, o, 'v_' + tag)
    io_v = _snap_io(w, p, io_o, v, '%s-v' % tag)
    io_o.fill(0, 16)
    io_v.fill(16, 16)
    hv = names.snapshot_lvol(v.id)
    gone, keep, kio = (o, v, io_v) if origin_first else (v, o, io_o)
    m = w.agent_mark(flows.prim_name(w, p))
    flows.delete_volume(w, p, gone)
    _gc_in_same_converge(w, p, gone, hv, m)
    ts = trees(w, p)
    for t in ts:
        e = t.get(names.volume_lvol(keep.id)) or {}
        check(hv not in t and not e.get('clone') and not e.get('base_snapshot'),
              '%s after %s went: %s' % (keep.name, gone.name, {k: e.get(k) for k in (
                  'clone', 'base_snapshot')}))
    ver = kio.verify()
    cl = flows.clients(w)(flows.prim_name(w, p))
    allocated = []
    for t, alias in zip(ts, kio.aliases):
        e = t.get(names.volume_lvol(keep.id)) or {}
        f4 = bitmap.allocated_clusters(cl, alias)
        check(f4.allocated_clusters == e['num_allocated_clusters'], 'F4 of %s: %d clusters, it '
              'holds %d' % (alias, f4.allocated_clusters, e['num_allocated_clusters']))
        allocated.append(f4.allocated_clusters)
    probs = space_problems(w, p)
    check(not probs, '%s: %s' % (tag, '; '.join(probs)))
    flows.delete_volume(w, p, keep)
    free = free_clusters(w, p)
    check(free == b0, '%s: free_clusters %s after both deletes, the baseline is %s'
          % (tag, free[0] if len(free) == 1 else free, b0[0] if len(b0) == 1 else b0))
    return {'verify': ver, 'allocated': allocated[0] if len(allocated) == 1 else allocated}


def _tree_round(w, p, b0, rng, k, owners_case=None):
    """Part 3: o; s1 and s2 of o; s3 of s1; a few MiB written to each; the four deleted in a
    seeded random order: after each delete no hidden snapshot with at most one clone, every
    survivor verifies, the space adds up; at the end the baseline. owners_case (the Case):
    after two deletes, the cluster owners on the metadata image after a planned handover's
    clean unload, then the kernel host's paths as the new roles want."""
    o = flows.create_volume(w, p, 'o%d' % k, ORDER_MIB)
    ios = {}
    ios['o'] = CnIo(w, p, o, os.path.join(w.dir, 'tree%d-o.journal' % k))
    ios['o'].fill(0, 8)
    s1 = create_snapshot(w, p, o, 's1_%d' % k)
    ios['s1'] = _snap_io(w, p, ios['o'], s1, 'tree%d-s1' % k)
    s2 = create_snapshot(w, p, o, 's2_%d' % k)
    ios['s2'] = _snap_io(w, p, ios['o'], s2, 'tree%d-s2' % k)
    ios['o'].fill(8, 4)
    ios['s1'].fill(12, 4)
    s3 = create_snapshot(w, p, s1, 's3_%d' % k)
    ios['s3'] = _snap_io(w, p, ios['s1'], s3, 'tree%d-s3' % k)
    ios['s2'].fill(16, 4)
    ios['s3'].fill(20, 4)
    vols = {'o': o, 's1': s1, 's2': s2, 's3': s3}
    order = sorted(vols)
    rng.shuffle(order)
    log('snapshot_delete_order: tree %d deleted in the order %s', k, order)
    out = {'order': order, 'after': []}
    for i, key in enumerate(order):
        flows.delete_volume(w, p, vols[key])
        del ios[key]
        probs = ['tree: %s' % x for t in trees(w, p) for x in tree_problems(t)]
        probs += space_problems(w, p)
        check(not probs, 'tree %d after %s went: %s' % (k, key, '; '.join(probs)))
        out['after'].append({'deleted': key, 'verify': {x: cio.verify()['checked']
                                                        for x, cio in sorted(ios.items())}})
        if owners_case is not None and i == 1:
            path = os.path.join(w.dir, 'md-owners-%d.img' % k)
            ho = fo.handover(w, p, after_release=lambda: owners.check_slices(w, p, path),
                             what='handover (cluster owners)')
            own = ho.after_release
            check(not own['problems'], 'cluster owners after a clean unload: %s'
                  % '; '.join(own['problems'][:8]))
            out['owners'] = {k_: own.get(k_) for k_ in ('clean', 'blobs', 'mapped', 'used',
                                                        'names')}
            f5.wait_ana(owners_case)
    free = free_clusters(w, p)
    check(free == b0, 'tree %d: free_clusters %s at the end, the baseline is %s'
          % (k, free[0] if len(free) == 1 else free, b0[0] if len(b0) == 1 else b0))
    return out


def snapshot_delete_order(w):
    """Snapshot and origin can be deleted in either order; a tree in seeded random
    orders; the record's refusal; the cluster owners after a clean unload.

    Its volumes are written and read on the primary CN (CnIo), but the pool serves a volume to
    both hosts, as in every snapshot case: the cluster owners' planned handover runs
    the promotion checks, which time the lease wait by the listener going optimized
    (failover.promotion_checks), and a pool with no namespace has no listener to optimize."""
    c, ev = setup(w, SERVED_MIB)
    p = c.p
    b0 = free_clusters(w, p)            # every slice's
    seed = fo.opt(w, 'snapshot_seed')
    if seed is None:
        seed = int(time.time())
    log('snapshot_delete_order: seed %d (--snapshot-seed %d repeats the orders)', seed, seed)
    rng = random.Random(seed)
    out = Result(baseline=b0[0] if len(b0) == 1 else b0, seed=seed)
    ps = fo.parts(w, ['origin_first', 'snapshot_first', 'tree'])
    if 'origin_first' in ps:
        out['origin_first'] = _two(w, p, b0, True)
    if 'snapshot_first' in ps:
        out['snapshot_first'] = _two(w, p, b0, False)
    if 'tree' in ps:
        out['tree'] = [_tree_round(w, p, b0, rng, k, owners_case=c if k == 0 else None)
                       for k in range(2)]
    w.save_flow(snapshot_delete_order=out)
    finish(c, ev)
    return out


# The snapshot flows in the suite's order, after the leg-operation flows (lab/tests/run_lab.py,
# scripts/vm-run.sh LANE_CASES[lab]; lab/README.md "Recorded cases")
M7_FLOWS = ('snapshot', 'snapshot_diverge', 'snapshot_torn', 'snapshot_delete_order')
LAB_FLOWS = f6.LAB_FLOWS + M7_FLOWS
