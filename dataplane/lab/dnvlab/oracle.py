# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The leg-operation cases' oracle: the legs are equal after each operation (a raw compare), and a
copy skips the regions the bitmap marks empty. Test tools, run only on the lane; the pure parts
(the cluster classes, the judgement of digests, the superblock and fill checks) are tested in
lab/tests/unit/test_oracle.py.

Legs equal: the raw compare (compare_legs). After every operation, with the pool quiet
(quiesce: every mirror of the pool with no filling slot, resync.active and scrub.active false,
counters writes, write_zeroes and unmaps unchanged over two reads 500 ms apart): every member
leg's side is read on its DN, dnvtest_read_raw {bdev: <side alias>, offset_blocks: data_offset +
x, num_blocks: 16} over the whole data area, eight threads per DN, the DNs in parallel, and
dnvtest_close at the end. Read on the DN, not through the CN: the bytes where they live, also
for a leg the CN no longer holds. Per 1 MiB cluster of the mirror's data area a sha256 per leg,
judged by class:

  class        cluster                                                 required
  must-equal   a metadata mirror: every cluster                        every leg byte-equal
  must-equal   a data mirror: a cluster F3 lists as used, read after   every leg byte-equal
               the quiesce, mapped through the concat (member_clusters)
  must-equal   a data mirror: a cluster of a region the operation      every leg byte-equal
               copied, compared or repaired with a known set (a fill's
               answered regions; a scrub repair's regions)
  control      a region outside every answer, with no used cluster at  the new leg's first 16
               the end, on a new leg that was prefilled                blocks decode its
                                                                       prefill seed; the old
                                                                       legs' do not
  may-differ   everything else                                         counted per leg and
                                                                       recorded, never a
                                                                       failure

A must-equal mismatch fails the case naming the region, the cluster, the first differing byte
and the legs. "Legs equal" is the must-equal class: the only bytes the store can read (CONTRACTS
1: it reads a cluster only after zeroing it; a cluster freed and not taken again is never read).
A whole-area byte equality would fail on exactly the skip the check proves.

Superblocks (check_superblocks, at the same quiet point): every member's newest slot
(sbdecode.pick) has the mirror's uuid as array, the term and generation of its
durable_generation, the same member table as the others, and marks exactly the member legs
healthy; a removed leg still on its DN has a newest slot marking its own slot removed (mirror
DESIGN 9.5) or an older key (a crash between the two writes).

The copy skips empty regions (fill_problems), for a fill that takes a data bitmap (add, replace,
compare re-add). The CN agent's responder answers the mirror's request from F3 as it reads it
then; its log records the answer's token and how many regions it marks (answer_count; the bitmap
itself is not logged). The lab's FillWatch reads F3 itself right before the fill's start and
after the fill: the answer holds at least the regions F3 mapped before and at most those it maps
after; when both reads agree, the answer is that set (answered), which must hold as many regions as
the agent counted. copied (or compared) = the answer's regions when no fault hit the fill; fewer
than the region count with an interior hole for a copy or a compare of a data mirror (a set-up
check); the control class holds; and, a cross-check, the new leg's DN-side bytes_written over the
fill minus copied x 8 MiB (for a compare: at most compared x 8 MiB more) lies within 2 MiB of a
survivor's bytes_written from the fill's start (the host writes both legs got): the start is
bracketed by the watch's two samples around it (100 ms apart), the end by the survivor's readings
around the new leg's last one, so the bound widens by what the survivor got inside those brackets
(recorded) and nothing else. A metadata fill copies every region. A catch-up copies the regions
it missed: at least the missed_regions its slot showed in the sample before the re-add, at most
one more (a region a write first touched between that sample and the RPC), and its fill's total
exactly ("the returning leg gets only what it missed"); the same bytes cross-check. A fill
the agent started again (its fill failed; a later pass started it again) is judged from its last
start: the counts, the catch-up's bounds and the bytes above are those since that start, and each
later start found the leg as its RPC expects (RESTART_STATES); for a fill no fault was declared to
hit, also each earlier start copied at most what it missed right before it (one region more) or
what an answer marked, and the worker made a fault on the new leg's DN earlier in the case
(legflows.last_start, dn_fault_before). What the leg missed when watched and the passes' bound
take the watch's whole count.
"""

import collections
import hashlib
import itertools
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, model, names
from . import rpc as lrpc
from . import sizes as sz
import sbdecode  # noqa: E402  (mirror/test/harness)

BLOCK = sz.BLOCK_SIZE
MiB = sz.MiB
RAW_MAX = sbdecode.MAX_RAW_BLOCKS          # dnvtest_read_raw: 16 blocks per call
READ_THREADS = 8                            # per DN
EDGE_SLACK = 2 * MiB                        # the bytes cross-check's slack
# the slot a later start of a fill may find (legflows.last_start): a re-add finds the leg out, a
# replace finds no slot (the CN agent's leg step); an add finds no slot, or the slot the agent's
# remove in that pass left removed (or empty) before the mirror closed it (its remove and add of a
# leg whose re-add the mirror refused). The table also lets a re-add find no slot and a replace
# find the leg out, which the agent's step does not make: a tolerance (a stale uuid in the
# record), not a state the check expects.
RESTART_STATES = {'leg_readd': ('out', None), 'leg_replace': ('out', None),
                  'leg_add': ('out', None, 'removed', 'empty'),
                  'lineage_wiped': ('out', None, 'removed', 'empty')}
FILL_RACE_REGIONS = 1                       # a catch-up's regions beyond its missed count (a
                                            # write between the reading and the re-add)
CONTROL_BLOCKS = 16                         # the prefill's blocks at the head of each region
QUIET_GAP_S = 0.5
QUIET_TIMEOUT_S = 180.0
COUNTER_KEYS = ('writes', 'write_zeroes', 'unmaps')

MUST = 'must'
MAY = 'may'


# -- pure: classes and the judgement -------------------------------------------------------------

def member_clusters(ranges, offset, size, cluster_size=sz.CLUSTER_SIZE):
    """The clusters (indexes from the member's start: cluster k is the mirror's data bytes [k x
    cluster_size, (k + 1) x cluster_size)) of the concat member at [offset, offset + size) that
    ranges (clusters of the concat, F3) hold. The cluster-grain twin of bitmap.member_regions."""
    if offset % cluster_size or size % cluster_size:
        raise ValueError('member (%d, %d) is not aligned to the cluster %d'
                         % (offset, size, cluster_size))
    lo, hi = offset // cluster_size, (offset + size) // cluster_size
    out = set()
    for first, count in ranges or ():
        a, b = max(int(first), lo), min(int(first) + int(count), hi)
        if a < b:
            out.update(range(a - lo, b - lo))
    return out


def classify(kind, n_clusters, used=(), known_regions=(), clusters_per_region=8):
    """[MUST or MAY] per cluster of a mirror's data area: a metadata mirror every cluster MUST;
    a data mirror a used cluster or one of a known region MUST, the rest MAY."""
    if kind == model.META:
        return [MUST] * n_clusters
    used = set(used)
    known = set(known_regions)
    return [MUST if (k in used or k // clusters_per_region in known) else MAY
            for k in range(n_clusters)]


def judge(digests, classes):
    """digests {leg: [digest per cluster]} against classes: (mismatches, may_differ,
    may_by_leg). mismatches: [(cluster, {leg: digest})] of MUST clusters whose legs differ;
    may_differ: how many MAY clusters differ; may_by_leg {leg: clusters where it differs from
    the most common digest}."""
    legs = sorted(digests)
    mism, may = [], 0
    by_leg = {x: 0 for x in legs}
    for k, cls in enumerate(classes):
        ds = {x: digests[x][k] for x in legs}
        if len(set(ds.values())) <= 1:
            continue
        if cls == MUST:
            mism.append((k, ds))
            continue
        may += 1
        common = collections.Counter(ds.values()).most_common(1)[0][0]
        for x in legs:
            if ds[x] != common:
                by_leg[x] += 1
    return mism, may, by_leg


def first_diff(blobs):
    """(byte offset, {leg: byte}) of the first byte where blobs {leg: bytes} differ, or None."""
    legs = sorted(blobs)
    n = min(len(blobs[x]) for x in legs)
    for i in range(n):
        vals = {x: blobs[x][i] for x in legs}
        if len(set(vals.values())) > 1:
            return i, vals
    if len({len(blobs[x]) for x in legs}) > 1:
        return n, {x: len(blobs[x]) for x in legs}
    return None


def control_problems(region, seed, new_values, old_values):
    """A control region: new_values, the decoded first blocks of the region on the new (prefilled)
    leg, must all be the prefill seed; old_values {leg: decoded values} of the old legs must not.
    Texts."""
    out = []
    bad = [v for v in new_values if v != seed]
    if bad or not new_values:
        out.append('control region %d: the new leg decodes %s, want its prefill seed %d in '
                   'all %d blocks' % (region, sorted(set(new_values))[:4], seed,
                                      len(new_values)))
    for leg, vals in sorted(old_values.items()):
        if vals and all(v == seed for v in vals):
            out.append('control region %d: old leg %s holds the new leg\'s prefill seed %d'
                       % (region, leg, seed))
    return out


def interior_hole(answered, region_count):
    """True if some region below the largest answered one is not answered, and the answer
    holds fewer regions than the mirror (the copy has something to skip)."""
    a = set(answered or ())
    if not a or len(a) >= region_count:
        return False
    return any(k not in a for k in range(max(a)))


def interior_hole_between(f3_before, f3_after, n, region_count):
    """True if an answer of n regions that holds every region of f3_before and none outside
    f3_after has an interior hole: some region below the largest of f3_before lies outside
    f3_after, and n is below the region count. False when F3 was not read."""
    if f3_before is None or f3_after is None or not f3_before or n >= region_count:
        return False
    a = set(f3_after)
    return any(k not in a for k in range(max(f3_before)))


def bytes_window(surv_lo, surv_hi, slack=EDGE_SLACK):
    """(lo, hi) for new - copy_bytes: a survivor's bytes_written from the fill's start to the new
    leg's last reading lies in [surv_lo, surv_hi] (legflows.survivor_window: the start bracketed by
    the readings around the agent's RPC, the end by the readings around the new leg's); the new leg
    gets the host's writes only from the fill's start, so new - copy_bytes lies in [surv_lo - slack,
    surv_hi + slack] (slack: the writes in flight at both edges, the superblock and wipe writes)."""
    return surv_lo - slack, surv_hi + slack


def answers_count(sizes, nlegs):
    """The region counts nlegs fills of one mirror can make together over the answers of sizes
    (their regions each): one answer serves every fill waiting then (dnv_mirror_fill.c
    fill_epoch_done), and the mirror asks again only for a fill whose drain ended after it, so
    each answer served at least one fill: the sum of the sizes, plus one size per fill beyond
    the answers. A set (empty for more answers than fills)."""
    k = len(sizes)
    if k == 0 or k > nlegs:
        return set()
    return {sum(sizes) + sum(extra)
            for extra in itertools.combinations_with_replacement(sizes, nlegs - k)}


def _sub(a, b):
    return sorted(set(a) - set(b))


def _restart_problems(fr, restarts, exact):
    """fill_problems' texts of a fill started restarts + 1 times (its docstring)."""
    out = []
    n = restarts + 1
    starts = list(fr.get('starts') or ())
    if len(starts) != n:
        out.append('fill started %d times: %d starts recorded' % (n, len(starts)))
    for k, s in enumerate(starts[1:], 2):
        want = RESTART_STATES.get(s.get('event'), ('out', None))
        if s.get('state_pre') not in want:
            out.append('fill start %d of %d (%s) found the slot %s, want %s (started again only '
                       'after its fill failed)' % (k, n, s.get('event'), s.get('state_pre'),
                                                   ' or '.join(str(x) for x in want)))
    if not exact:
        return out
    if not fr.get('restart_fault'):
        out.append('fill started %d times with no fault the worker made on the new leg\'s DN '
                   'before its last start' % n)
    sizes = [int(x) for x in fr.get('answer_sizes') or ()]
    top = max(sizes) if sizes else 0
    for k, s in enumerate(starts[:-1], 1):
        c, m = s.get('copied'), s.get('compared')
        if c is None or m is None:
            out.append('fill start %d of %d: no counters read around it' % (k, n))
            continue
        mp = s.get('missed_pre')
        cap = max(top, mp + FILL_RACE_REGIONS if isinstance(mp, int) else 0)
        if c > cap or m > top:
            out.append('fill start %d of %d (it failed) copied %d and compared %d regions, at '
                       'most %d and %d (it missed %s right before it; the largest answer %d)'
                       % (k, n, c, m, cap, top, mp, top))
    return out


def fill_problems(fr, kind, region_count, region_size=sz.REGION_SIZE, exact=True,
                  bytes_check=True, hole=True):
    """Texts of what fill result fr (a dict: mode, answered, answer_count, record, f3_before,
    f3_after, copied, compared, bytes_new, bytes_surv_lo, bytes_surv_hi, missed_pre, total0,
    missed_before, legs) breaks of "the copy skips empty regions" (the module's docstring) for a
    mirror of kind with region_count regions. answered: the answer's regions (None: not known,
    the agent's answer_count then bounded by F3's two reads); record: the answer's record (a
    record with ranges, a read of F3 by the answerer, must map to answered). exact: no fault hit
    the fill (the counts and the catch-up's bounds are exact; else they are recorded only); hole:
    the layout was made to leave an interior hole, which a copy or a compare of a data mirror must
    then skip. legs: how many legs filled together in the
    mirror (the counters are the mirror's: each fill counts its regions; the bytes and the catch-up
    bounds are checked for one leg only); answer_sizes: the regions of every answer in the watch,
    when the legs' fills took more than one (answers_count; the answer checked against F3 is the
    last). f3_before, f3_after: the data mirror's regions F3 mapped right before the fill's start
    and after the fill (the lab's own reads; None: not read). A data mirror's copy or compare
    needs an interior hole: its absence is named "set-up". restarts, starts, last, restart_fault
    (legflows.last_start, one leg): a fill the agent started again after its fill failed. The fill's
    own checks (a copy's or compare's count, the catch-up's bounds, the bytes) take last, the counts
    since its last start, as bytes_new, missed_pre, total0, f3_before and the survivor's window
    already are; with exact, each earlier start copied at most its missed_pre plus FILL_RACE_REGIONS
    or the largest answer, and compared at most the largest answer; every later start found the slot
    its event expects (RESTART_STATES); with exact, restart_fault (the worker's last fault on the
    new leg's DN before the last start) must exist. copied stays the watch's for what the leg missed
    when watched and for the passes' bound."""
    out = []
    mode = fr.get('mode')
    answered = fr.get('answered')
    nlegs = max(1, int(fr.get('legs') or 1))
    copied = copied_all = int(fr.get('copied') or 0)
    compared = int(fr.get('compared') or 0)
    restarts = int(fr.get('restarts') or 0)
    if restarts and nlegs == 1:
        out += _restart_problems(fr, restarts, exact)
        last = fr.get('last') or {}
        if last.get('copied') is None or last.get('compared') is None:
            out.append('fill started %d times: no counters read right before its last start'
                       % (restarts + 1))
        else:
            copied, compared = int(last['copied']), int(last['compared'])
    nb = fr.get('bytes_new')
    lo_s, hi_s = fr.get('bytes_surv_lo'), fr.get('bytes_surv_hi')
    want_bytes = bytes_check and nlegs == 1
    have_bytes = want_bytes and None not in (nb, lo_s, hi_s)
    if want_bytes and not have_bytes:
        out.append('%s fill: no bytes of the new leg and the survivor around its start (new %s, '
                   'survivor %s to %s)' % (mode, nb, lo_s, hi_s))
    if mode in ('copy', 'compare'):
        n_ans = fr.get('answer_count')
        if answered is None and n_ans is None:
            out.append('%s fill: no answer of the data bitmap was recorded' % mode)
            return out
        rec = fr.get('record') or {}
        f3b, f3a = fr.get('f3_before'), fr.get('f3_after')
        if kind == model.META:
            got = len(answered) if answered is not None else int(n_ans)
            if (answered is not None and sorted(answered) != list(range(region_count))) or \
                    got != region_count:
                out.append('metadata %s: answered %d of %d regions, want every one'
                           % (mode, got, region_count))
        else:
            if answered is not None and rec.get('ranges') is not None:
                want = sorted(bitmap.member_regions(rec['ranges'], rec['member_offset'],
                                                    rec['member_size'], sz.CLUSTER_SIZE,
                                                    region_size))
                if want != sorted(answered):
                    out.append('%s: answered %s, the responder\'s own read of F3 maps to %s'
                               % (mode, sorted(answered), want))
            if answered is not None:
                if f3b is not None and _sub(f3b, answered):
                    out.append('%s: the answer lacks regions %s that F3 mapped before the request'
                               % (mode, _sub(f3b, answered)))
                if f3a is not None and _sub(answered, f3a):
                    out.append('%s: the answer holds regions %s that F3 does not map after the '
                               'fill' % (mode, _sub(answered, f3a)))
                if n_ans is not None and int(n_ans) != len(answered):
                    out.append('%s: the agent answered %d regions, the answer\'s set holds %d'
                               % (mode, int(n_ans), len(answered)))
            else:
                # the answer's count alone (F3 moved during the fill): between the two reads
                if f3b is not None and int(n_ans) < len(f3b):
                    out.append('%s: the agent answered %d regions, fewer than the %d F3 mapped '
                               'before the request' % (mode, int(n_ans), len(f3b)))
                if f3a is not None and int(n_ans) > len(f3a):
                    out.append('%s: the agent answered %d regions, more than the %d F3 maps '
                               'after the fill' % (mode, int(n_ans), len(f3a)))
        n = len(answered) if answered is not None else int(n_ans)
        count = copied if mode == 'copy' else compared
        sizes = [int(x or 0) for x in fr.get('answer_sizes') or ()]
        if nlegs > 1 and 1 < len(sizes) <= nlegs:
            want = answers_count(sizes, nlegs)
            if exact and count not in want:
                out.append('%s fill of %d leg(s) over %d answers of %s regions: %d regions %s, '
                           'want one of %s' % (mode, nlegs, len(sizes), sizes, count,
                                               'copied' if mode == 'copy' else 'compared',
                                               sorted(want)))
        elif exact and count != n * nlegs:
            out.append('%s fill of %d leg(s): %d regions %s, the answer marks %d' % (
                mode, nlegs, count, 'copied' if mode == 'copy' else 'compared', n))
        if hole and kind != model.META:
            has_hole = interior_hole(answered, region_count) if answered is not None else \
                interior_hole_between(f3b, f3a, n, region_count)
            if not has_hole:
                out.append('set-up: the answer %s has no interior hole (of %d regions)'
                           % (sorted(answered) if answered is not None else
                              '%s regions (F3 %s to %s)' % (n, f3b, f3a), region_count))
        if have_bytes:
            if mode == 'copy':
                lo, hi = bytes_window(int(lo_s), int(hi_s))
                d = int(nb) - copied * region_size
                if not lo <= d <= hi:
                    out.append('copy: new leg bytes %d - copied %d x %d = %d, outside [%d, %d] '
                               '(the survivor wrote %d to %d from the fill\'s start)'
                               % (nb, copied, region_size, d, lo, hi, lo_s, hi_s))
            else:
                lo = int(lo_s) - EDGE_SLACK
                hi = compared * region_size + int(hi_s) + EDGE_SLACK
                if not lo <= int(nb) <= hi:
                    out.append('compare: new leg bytes %d outside [%d, %d] (the survivor wrote %d '
                               'to %d from the fill\'s start)' % (nb, lo, hi, lo_s, hi_s))
    elif mode == 'catchup':
        missed = fr.get('missed_before')
        if exact and isinstance(missed, int) and copied_all < missed:
            out.append('catch-up copied %d regions, it missed %d when watched'
                       % (copied_all, missed))
        if copied_all > region_count * nlegs * max(1, int(fr.get('passes') or 1)):
            out.append('catch-up copied %d regions of %d' % (copied_all, region_count))
        if exact and nlegs == 1:
            mp, t0 = fr.get('missed_pre'), fr.get('total0')
            if not isinstance(mp, int):
                out.append('catch-up: no missed_regions read right before the re-add (%r)' % (mp,))
            elif not mp <= copied <= mp + FILL_RACE_REGIONS:
                out.append('catch-up copied %d regions, it missed %d right before its re-add '
                           '(want that many, at most %d more)' % (copied, mp, FILL_RACE_REGIONS))
            if isinstance(t0, int) and copied != t0:
                out.append('catch-up copied %d regions, its fill\'s total was %d' % (copied, t0))
        if have_bytes:
            lo, hi = bytes_window(int(lo_s), int(hi_s))
            d = int(nb) - copied * region_size
            if not lo <= d <= hi:
                out.append('catch-up: new leg bytes %d - copied %d x %d = %d, outside [%d, %d] '
                           '(the survivor wrote %d to %d from the fill\'s start)'
                           % (nb, copied, region_size, d, lo, hi, lo_s, hi_s))
    else:
        out.append('fill mode %r (want copy, compare or catchup)' % (mode,))
    return out


def superblock_problems(picks, st, member_uuids, removed=None):
    """Texts of what the legs' superblocks break (module's docstring). picks {leg: sbdecode
    Pick} of the member legs; st the mirror's status; member_uuids {leg: its slot uuid};
    removed {leg: Pick} of legs removed but still on their DN."""
    out = []
    want_key = (int(st.get('term') or 0), int(st.get('durable_generation') or 0))
    tables = {}
    for leg, pk in sorted(picks.items()):
        if pk is None or pk.sb is None:
            out.append('leg %s: no superblock (%s)' % (leg, getattr(pk, 'error', '?')))
            continue
        sb = pk.sb
        if (sb.array_uuid or '').lower() != (st.get('uuid') or '').lower():
            out.append('leg %s: array %s, the mirror is %s' % (leg, sb.array_uuid, st.get('uuid')))
        if sb.key != want_key:
            out.append('leg %s: newest superblock key %s, the mirror\'s durable %s'
                       % (leg, sb.key, want_key))
        tables[leg] = tuple(sb.members)
        healthy = {sb.member_uuid(i).lower() for i in sb.healthy_slots()}
        want = {(u or '').lower() for u in member_uuids.values() if u}
        if healthy != want:
            out.append('leg %s: healthy slots %s, the member legs are %s'
                       % (leg, sorted(healthy), sorted(want)))
    if len(set(tables.values())) > 1:
        out.append('member tables differ: %s' % {k: v for k, v in tables.items()})
    for leg, pk in sorted((removed or {}).items()):
        if pk is None or pk.sb is None:
            continue
        sb = pk.sb
        own = sb.own_slot()
        if own is not None and sb.state(own) == sbdecode.REMOVED:
            continue
        if sb.key < want_key:
            continue
        out.append('removed leg %s: its newest superblock %s neither marks it removed nor is '
                   'older than the mirror\'s %s' % (leg, sb.key, want_key))
    return out


def stray_problems(raw8k, want_key, expect=None):
    """SPDK v26.09's error bdev, error_type corrupt_data on a write (module/bdev/error/
    vbdev_error.c): the corrupted copy of the write (one byte XORed) goes to byte 0 of the
    bdev it wraps, a leg's side, and the write's own blocks keep their old bytes: a lost write
    plus a stray one over superblock slot A. Texts of what a leg's first 8 KiB (raw8k, read on
    its DN right after such a write) break of that: slot A holds the stray block (expect: its
    bytes, when known) and so no valid superblock, and the leg's newest valid superblock still
    has the mirror's key want_key (term, durable generation): the stray did not take it.
    Pure."""
    out = []
    pk = sbdecode.pick(raw8k)
    a = pk.slots[0]
    if a.valid:
        out.append('slot A still holds a valid superblock %s (no stray write at byte 0)'
                   % (a.sb.key,))
    if expect is not None and bytes(raw8k[:len(expect)]) != bytes(expect):
        d = first_diff({'want': bytes(expect), 'slot A': bytes(raw8k[:len(expect)])})
        out.append('slot A is not the corrupted copy of the write (first difference at byte '
                   '%s: %s)' % (d[0] if d else '?', d[1] if d else '?'))
    if pk.sb is None:
        out.append('no valid superblock left (%s)' % pk.error)
    elif tuple(pk.sb.key) != tuple(want_key):
        out.append('the newest valid superblock is %s, the mirror\'s durable %s'
                   % (tuple(pk.sb.key), tuple(want_key)))
    return out


def corrupted_copy(block, offset, value):
    """block with its byte at offset XORed with value (what vbdev_error writes). Pure."""
    b = bytearray(block)
    b[offset] ^= value
    return bytes(b)


def quiet_problems(a, b):
    """Why two readings {mirror: status} 500 ms apart are not quiet ([] = quiet)."""
    out = []
    for m in sorted(a):
        sa, sb = a[m] or {}, (b.get(m) or {})
        if any(x.get('state') == 'filling' for x in sb.get('legs') or ()):
            out.append('%s: a leg is filling' % m)
        if (sb.get('resync') or {}).get('active'):
            out.append('%s: resync active' % m)
        if (sb.get('scrub') or {}).get('active'):
            out.append('%s: scrub active' % m)
        ca, cb = sa.get('counters') or {}, sb.get('counters') or {}
        for k in COUNTER_KEYS:
            if ca.get(k) != cb.get(k):
                out.append('%s: %s %s -> %s' % (m, k, ca.get(k), cb.get(k)))
    return out


# -- lane: reads on the DNs ---------------------------------------------------------------------

def _close(c, bdev):
    try:
        c.call('dnvtest_close', {'bdev': bdev})
    except lrpc.RpcError:
        pass


def side_digests(w, dname, alias, first_block, n_clusters, cluster_size=sz.CLUSTER_SIZE,
                 threads=READ_THREADS):
    """[sha256 hex per cluster] of n_clusters clusters of side alias on DN dname from side
    block first_block (dnvtest_read_raw, 16 blocks per call, `threads` clients)."""
    cb = cluster_size // BLOCK
    out = [None] * n_clusters
    errors = []

    def work(i):
        c = w.client(dname, actor=lrpc.TEST, log_reads=False, timeout=60.0)
        try:
            for k in range(i, n_clusters, threads):
                h = hashlib.sha256()
                lba = first_block + k * cb
                for off in range(0, cb, RAW_MAX):
                    h.update(sbdecode.read_raw(c, alias, lba + off, min(RAW_MAX, cb - off)))
                out[k] = h.hexdigest()
        except Exception as e:  # noqa: BLE001 - reported below
            errors.append('%s %s: %s' % (dname, alias, lrpc.err_text(e)))
        finally:
            c.close()
    ts = [threading.Thread(target=work, args=(i,), daemon=True) for i in range(threads)]
    for t in ts:
        t.start()
    for t in ts:
        t.join()
    c = w.client(dname, actor=lrpc.TEST, log_reads=False)
    try:
        _close(c, alias)
    finally:
        c.close()
    if errors:
        import common
        raise common.TestFail('raw reads: %s' % '; '.join(errors[:3]))
    return out


def read_side(w, dname, alias, lba, count):
    """count raw blocks of side alias on dname at side block lba."""
    c = w.client(dname, actor=lrpc.TEST, log_reads=False)
    try:
        out = []
        done = 0
        while done < count:
            n = min(RAW_MAX, count - done)
            out.append(sbdecode.read_raw(c, alias, lba + done, n))
            done += n
        _close(c, alias)
        return b''.join(out)
    finally:
        c.close()


def side_slots(w, pool, leg):
    """sbdecode.Pick of leg's side (blocks 0-1 read on its DN), or None if it cannot be read
    (its DN down, its side gone)."""
    r = w.record
    p = r.pool(pool)
    lg = leg if isinstance(leg, model.Leg) else r.leg(p, leg)
    d = r.dn(lg.side.dn)
    alias = names.side_alias(r.cluster, d.id, p.id, lg.side.id)
    if not w.alive(d.name):
        return None
    try:
        return sbdecode.pick(read_side(w, d.name, alias, 0, 2))
    except Exception:  # noqa: BLE001 - unreadable: None
        return None


def _primary(w, pool):
    r = w.record
    pr = r.primary(pool)
    if pr is None:
        raise ValueError('pool %s has no primary' % r.pool(pool).name)
    return r.cn(pr.cn)


def mirror_of(w, pool, group):
    """(mirror name, primary CN name) of a group."""
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    cn = _primary(w, p)
    return names.group_mirror(r.cluster, cn.id, p.id, g.id), cn.name


def mirror_statuses(w, pool):
    """{mirror: status} of every mirror of the pool on its primary (reads, actor test)."""
    r = w.record
    p = r.pool(pool)
    cn = _primary(w, p)
    c = w.client(cn.name, actor=lrpc.TEST, log_reads=False)
    try:
        return {names.group_mirror(r.cluster, cn.id, p.id, g.id):
                c.get_mirror(names.group_mirror(r.cluster, cn.id, p.id, g.id))
                for _s, g in r.groups(p)}
    finally:
        c.close()


def quiesce(w, pool, timeout=QUIET_TIMEOUT_S):
    """Wait until the pool is quiet (module's docstring); its last reading. The host loads and
    the AllocWriter must be stopped first."""
    import common
    deadline = time.monotonic() + timeout
    last = []
    while True:
        a = mirror_statuses(w, pool)
        time.sleep(QUIET_GAP_S)
        b = mirror_statuses(w, pool)
        last = quiet_problems(a, b)
        if not last:
            return b
        common.check(time.monotonic() < deadline, 'pool not quiet after %.0f s: %s'
                     % (timeout, '; '.join(last[:6])))
        time.sleep(QUIET_GAP_S)


def compare_legs(w, pool, group, known_regions=(), controls=None, legs=None, what='',
                 mismatches_ok=False, keep=()):
    """The raw compare of the group's member legs (module's docstring), at a quiet point.
    known_regions: regions a fill or a repair wrote with a known set (must-equal); controls
    {region: (new leg id, prefill seed)}; legs: leg ids (default the member legs); keep:
    clusters whose digest per leg the result lists ('digests' {cluster: {leg: sha256}}). A dict
    of counts and times; TestFail on a must-equal mismatch (unless mismatches_ok: a scrub's
    expected corruption, then listed in 'mismatches', each with its digest per leg) or a
    control that does not hold."""
    import common
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    mname, pc = mirror_of(w, p, g)
    c = w.client(pc, actor=lrpc.TEST)
    t0 = time.monotonic()
    try:
        st = c.get_mirror(mname)
        common.check(st is not None, 'compare: no mirror %s on %s' % (mname, pc))
        cs = p.cluster_size
        n_cl = int(st['size']) // cs
        cpr = int(st['region_size']) // cs
        first = int(st['data_offset']) // BLOCK
        used = set()
        if g.kind == model.DATA:
            cst = c.get_concat(names.slice_concat(r.cluster, r.cn(pc).id, p.id,
                                                  r.slice_of(p, g).id))
            lay = bitmap.concat_layout(cst)
            mem = next((m for m in lay if m.bdev == mname), None)
            common.check(mem is not None, 'compare: %s is no member of its concat' % mname)
            f3 = bitmap.used_clusters(c, names.slice_store(r.cluster, p.id, r.slice_of(p, g).id))
            used = member_clusters(f3.ranges, mem.offset, mem.size, cs)
    finally:
        c.close()
    lgs = [r.leg(p, x) for x in legs] if legs is not None else model.member_legs(g)
    classes = classify(g.kind, n_cl, used, known_regions, cpr)
    sides = {}
    for lg in lgs:
        d = r.dn(lg.side.dn)
        sides[names.hex16(lg.id)] = (d.name, names.side_alias(r.cluster, d.id, p.id, lg.side.id))
    digests = {}
    errs = []

    def one(lid, dname, alias):
        try:
            digests[lid] = side_digests(w, dname, alias, first, n_cl, cs)
        except Exception as e:  # noqa: BLE001
            errs.append('%s: %s' % (lid, e))
    ts = [threading.Thread(target=one, args=(k, d_, a), daemon=True)
          for k, (d_, a) in sides.items()]
    for t in ts:
        t.start()
    for t in ts:
        t.join()
    common.check(not errs, 'compare of %s: %s' % (mname, '; '.join(errs)))
    mism, may, by_leg = judge(digests, classes)
    t_read = time.monotonic() - t0
    found = []
    if mism:
        texts = []
        for k, ds in mism[:4]:
            blobs = {lid: read_side(w, sides[lid][0], sides[lid][1], first + k * (cs // BLOCK),
                                    cs // BLOCK) for lid in ds}
            fd = first_diff(blobs)
            common_ = collections.Counter(ds.values()).most_common(1)[0][0]
            found.append({'region': k // cpr, 'cluster': k, 'first_byte': fd[0] if fd else None,
                          'values': fd[1] if fd else None, 'digests': dict(ds),
                          'differing': sorted(x for x, v in ds.items() if v != common_)})
            texts.append('region %d cluster %d: first difference at byte %s of the cluster '
                         '(%s)' % (k // cpr, k, fd[0] if fd else '?', fd[1] if fd else ds))
    if mism and not mismatches_ok:
        raise common.TestFail('legs of %s differ in %d must-equal clusters%s: %s'
                              % (mname, len(mism), (' (%s)' % what) if what else '',
                                 '; '.join(texts)))
    ctl = {}
    for region, (new_leg, seed) in sorted((controls or {}).items()):
        lba0 = first + region * (int(st['region_size']) // BLOCK)
        vals = {}
        for lid, (dname, alias) in sides.items():
            raw = read_side(w, dname, alias, lba0, CONTROL_BLOCKS)
            vals[lid] = [_decode(raw[i * BLOCK:(i + 1) * BLOCK], lba0 + i)
                         for i in range(CONTROL_BLOCKS)]
        nl = names.hex16(names.id_of(new_leg))
        probs = control_problems(region, seed, vals.get(nl, []),
                                 {k: v for k, v in vals.items() if k != nl})
        common.check(not probs, 'compare of %s: %s' % (mname, '; '.join(probs)))
        ctl[region] = {'leg': nl, 'seed': seed}
    out = {'mirror': mname, 'legs': sorted(sides), 'clusters': n_cl,
           'mismatches': found, 'mismatch_count': len(mism),
           'must_equal': classes.count(MUST), 'may_differ': may, 'may_differ_by_leg': by_leg,
           'controls': ctl, 'known_regions': sorted(set(known_regions)),
           'used_clusters': len(used), 'seconds': round(time.monotonic() - t0, 3),
           'read_s': round(t_read, 3),
           'digests': {k: {lid: digests[lid][k] for lid in digests} for k in keep}}
    common.log('compare %s: %d legs, %d clusters, %d must-equal, %d may differ (%s), %d '
               'controls, %.1f s', mname, len(sides), n_cl, out['must_equal'], may, by_leg,
               len(ctl), out['seconds'])
    return out


def _decode(block, lba):
    from . import loads
    return loads.pattern_decode(block, lba)


def check_superblocks(w, pool, group, removed=()):
    """The superblocks of the group's member legs (and of removed legs still on their DN, by
    their Leg objects or (DN name, side alias)) against the mirror's status (module's
    docstring). A dict; TestFail naming every problem."""
    import common
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    mname, pc = mirror_of(w, p, g)
    c = w.client(pc, actor=lrpc.TEST)
    try:
        st = c.get_mirror(mname)
    finally:
        c.close()
    common.check(st is not None, 'superblocks: no mirror %s' % mname)
    slots = {x.get('bdev'): x for x in st.get('legs') or () if x.get('bdev')}
    picks, uuids = {}, {}
    for lg in model.member_legs(g):
        lid = names.hex16(lg.id)
        picks[lid] = side_slots(w, p, lg)
        b = names.leg_bdev(r.cluster, r.cn(pc).id, p.id, lg.id)
        uuids[lid] = (slots.get(b) or {}).get('uuid') or lg.uuid
    rem = {}
    for x in removed:
        if isinstance(x, tuple):
            dname, alias = x
            if w.alive(dname):
                try:
                    rem[alias] = sbdecode.pick(read_side(w, dname, alias, 0, 2))
                except Exception:  # noqa: BLE001 - a side gone: nothing to check
                    pass
        else:
            rem[names.hex16(x.id)] = side_slots(w, p, x)
    probs = superblock_problems(picks, st, uuids, rem)
    common.check(not probs, 'superblocks of %s: %s' % (mname, '; '.join(probs)))
    return {'mirror': mname, 'key': [st.get('term'), st.get('durable_generation')],
            'legs': {k: (v.describe() if v else None) for k, v in picks.items()},
            'removed': {k: (v.describe() if v else None) for k, v in rem.items()}}
