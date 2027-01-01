# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The leg-operation flows: each case of the lane suite "lab" (lab/tests/run_lab.py runs
flows_m6.<case> as lab.<case>). The cases show: after every operation
the legs are equal by a raw compare of every leg's data area, and every fill that takes a data
bitmap copied exactly the regions it marks, with a region outside it still holding the new leg's old
pattern (oracle.py).

Common set-up "S3" (every case but the forced-start ones; setup()): a World with dn4 (World(ctx,
dn4=True): 3-leg mirrors on dn1 to dn3, dn4 holding no leg until a replace or a repair moves one
there), the failover cases' start (failover.start_world: the timer rule, CNs with
restrict_per_listener), pool p1 with max_data_groups 31 at metadata ratio 100 whatever the lab's
default (a 256 MiB data mirror of 32 regions, a 32 MiB metadata mirror of 4), the case's test
wrappers asked for in create_pool's prefill hook, and the "hole layout" through the host process: v1
(64 MiB) written by the SPDK host's journaled load until its 64 clusters are allocated (data regions
0-7), v2 (64 MiB) one write per cluster on the CN (regions 8-15), v3 (32 MiB) one write per cluster,
seeds kept (regions 16-19), v2 deleted (an interior hole), v4 (64 MiB) the AllocWriter's (its
clusters land in the hole). The journaled load on v1 then runs in every phase; the AllocWriter only
where a phase needs metadata writes (a fault on a metadata leg that waits for the next one, a
metadata leg that must miss regions while out, a metadata fill), each time for a bounded number of
clusters (md_writes) out of the case's budget (AW_MAX; data_leg_replace AW_MAX_REPLACE, so that
region 15 stays empty), paused again before the phase's check. Every phase ends with op_check (the
loads checked, the pool quiet, the raw compare and the superblocks of both mirrors, the fills
(oracle.fill_problems), the gates held nothing, the record follows the mirrors). Leg names: md1 ..
md3 the metadata mirror's legs on dn1 .. dn3, d01 .. d03 the data mirror's.

  md_leg_fail_readd    (a) a write error injected under md2: catch-up
                       from the missed map; (b) md2's export listener removed longer than
                       ctrlr_loss_timeout_sec: the controller deleted, the slot closed, md2's
                       row missing in a fresh read of the primary, which names md2 when a TCP
                       connect to its disk node's listener succeeds (the port stays open for
                       the node's other exports) and is clean otherwise, the
                       listener back, re-attached, catch-up by the probe path; (c) md2 out and
                       held across an unclean restart of the primary: a compare re-add
  data_leg_fail_readd  (a) dn1 killed and back within 5 s under a
                       kernel synced writer: both its legs caught up; (b) a write error under
                       d02; (c) foreign bytes written into a volume; (d) an unclean
                       restart with dn1 down (served without it), then dn1
                       back: compare re-adds over the data bitmap
  leg_deadline         (a) a slow leg (1 s writes) stays; (b) a stuck leg
                       (5 s) goes at the deadline; (c) every leg cut for 1 s: none fails;
                       (d) an idle cut leg goes by the lease probe; (e) a silent DN under a
                       kernel synced writer
  md_leg_replace       (a) a replace cancelled at its first
                       region (a remove of the filling leg -EBUSY; the agent fails it); (b) a
                       replace to dn4 whose copy source goes silent at its first region;
                       (c) the new leg alone serves across an unclean restart
  data_leg_replace     (a) F3 during an allocation held
                       on the metadata legs, answered to a replace; (b) the destination DN
                       killed mid-copy, the replace again; (c) discards during the copy; (d) the
                       skip of empty regions in full; (e) a replacement side holding a valid
                       superblock of another array: the replace with wipe overwrites it, fills
                       the leg and d02 goes; (f) the new leg alone serves
  leg_repair           dn3 dead, both mirrors repaired onto dn4 at once in
                       the order remove, then add (an add first is -ENOSPC)
  leg_repair_restart   md3 and d03 out on a live dn3, the repair onto dn4 stopped
                       between its remove and its add, the old legs still the record's bad
                       legs; a takeover: each start refuses the old leg (ENOENT, removed),
                       starts again without it, no error row; then the adds and the fills
  scrub                (a) clean scrubs over the data bitmap; (b) a corrupted data
                       copy found and repaired; (c) a corrupted metadata copy; (d) a read error
                       during a scrub
  md_forced_start, data_forced_start
                       one flow (forced_start_case) for the
                       metadata and the data mirror T: 2-leg pools on dn1 (A) and dn2 (B), dn3
                       the repair target, no dn4. (a) the start rule; (b) the in-sync
                       leg dies during a repair copy: the lease lost, the lab's and the mirror's
                       refusals of a forced start, then the forced start with a fresh term and
                       the repair finished "add, then remove"; (c) a leg of another lineage
                       refused -ESTALE, its superblock holding a forced-start record: held
                       until a person's confirmation, then removed and added again
                       with wipe

data_bitmap_add_leg(w, pool, group, dn) is part (c) of flows.data_bitmap: the agent adds the leg
(role joining), and the legs are compared byte-exact over the bitmap's regions with a control
region.
"""

import errno
import json
import os
import re
import socket
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import faults, faults_m6, flows, flows_m5, goagents, legflows, loads, model, names
from . import oracle
from . import failover as fo
from . import host as lhost
from . import inspect as lin
from . import rpc as lrpc
from . import sizes as sz
from . import status as lstatus
import checker  # noqa: E402  (mirror/test/harness)
import common  # noqa: E402
from common import TestFail, check, log  # noqa: E402

MiB = sz.MiB
BLOCK = sz.BLOCK_SIZE
CPB = sz.CLUSTER_SIZE // BLOCK          # blocks per cluster
POOL = 'p1'
MAX_DG = 31                             # a 32 MiB metadata mirror, 4 regions,
M6_RATIO = 100                          # at this metadata ratio, whatever the lab's default
DNS3 = ('dn1', 'dn2', 'dn3')
DNS2 = ('dn1', 'dn2')
V1_MIB, V2_MIB, V3_MIB, V4_MIB, VK_MIB = 64, 64, 32, 64, 16
V3_BLOCK = 9                            # the block written in each v3 cluster
AW_MAX = 64                             # the AllocWriter's budget per case (clusters)
AW_MAX_REPLACE = 48                     # data_leg_replace: region 15 stays empty
AW_FAULT = 16                           # 8 s of metadata writes: a fault's next write, then
                                        # missed regions (md_leg_fail_readd (a): 5 s more)
AW_FILL = 8                             # 4 s of metadata writes into a metadata fill
SETUP_ALLOC_S = 120.0
MD_RATE = 4                             # MiB/s: a metadata region every 2 s
DATA_RATE = 8                           # a data region every second
DN_BACK_S = 5.0                         # a DN started again within 5 s (below ctrlr_loss 30 s)
LISTENER_GONE_S = 40.0                  # past ctrlr_loss_timeout_sec 30 + 1 s reconnects
SLOW_US = 1000000
STUCK_US = 5000000
P40_BELOW_US = 500000                   # the held write of data_leg_replace (a): this far below the leg deadline
CUT_S = 1.0
SILENT_S = 10.0
P25_GROUP = 'dnvlab-p25'
P26_TERM = faults_m6.ROGUE_TERM
KERNEL_MAX_WRITE_MS = 2000              # data_leg_fail_readd (a): a kill is seen at once
SILENT_MAX_WRITE_MS = 8000              # a silent DN: the kernel writer's longest write
STUCK_MAX_WRITE_MS = 8000               # a stuck leg: the host's longest write
POLL_SLACK_S = 1.0                      # polls and RPCs on the lane on top of a bound
REMOVED_SLOT_S = 10.0                   # leg_repair_restart: a removed leg's slot empties once
                                        # its own copy is written
# the start rule's verdict for a leg the array removed (dnv_start_verdict_str), and the start of a
# refusal before any superblock write (tgt.MirrorNothingWritten)
VERDICT_REMOVED = 'leg was removed from the array'
MIRROR_NOTHING_WRITTEN = 'nothing written: '


# -- bounds by the pool's own lease and leg deadline (a stuck or idle leg's: legflows) ---------

def p40_hold_us(p):
    """data_leg_replace (a): the delay of every metadata write, half a second below the
    pool's leg deadline so that no metadata leg fails (2.5 s at a deadline of 3 s, 1.5 s at
    2 s)."""
    return p.deadline_ms * 1000 - P40_BELOW_US


def lease_loss_bound_s(p):
    """The forced starts' (b): the fence watch's bound from the in-sync leg's DN killed to the
    primary's stack gone (its lease lost, the deposed teardown): one lease of the pool, its leg
    deadline, then 3 s and 30 s more (46 s at 10 s and 3 s; 39 s at 4 s and 2 s)."""
    return p.lease_ms / 1000.0 + p.deadline_ms / 1000.0 + 3.0 + 30.0


Result = flows.Result


# -- the case and its set-up -----------------------------------------------------------------------

class Case:
    """A case's World, record, pool, legs by name, hosts, volumes, loads and results."""

    def __init__(self, w, kh, t):
        self.w = w
        self.r = w.record
        self.kh = kh
        self.t = t
        self.sh = None
        self.p = None
        self.L = {}
        self.out = Result()
        self.ld = None
        self.aw = None
        self.gates0 = None
        self.seeds3 = {}
        self.e1 = self.e3 = self.e4 = self.ek = None

    def name_legs(self):
        """md1.., d01.. in the order of the pool's DNs (the create's order: slot 0 = the first)."""
        s = self.p.slices[0]
        self.md, self.d0 = s.md_group, s.data_groups[0]
        for i, lg in enumerate(self.md.legs):
            self.L['md%d' % (i + 1)] = lg
        for i, lg in enumerate(self.d0.legs):
            self.L['d0%d' % (i + 1)] = lg

    def leg(self, name):
        return self.L[name]

    def mirror(self, group):
        return oracle.mirror_of(self.w, self.p, group)[0]

    @property
    def pc(self):
        return flows.prim_name(self.w, self.p)

    def save(self, name):
        self.w.save_flow(**{name: self.out})


def _write_v2(c, v2):
    """One block in each of v2's clusters, written on the primary itself (v2 has no
    namespace): the clusters right after v1's."""
    w, r, p = c.w, c.r, c.p
    alias = names.volume_alias(r.cluster, p.id, p.slices[0].id, v2.id)
    cl = flows.clients(w)(c.pc)
    for k in range(V2_MIB):
        checker.write_blocks(cl, alias, k * CPB + V3_BLOCK, 1, checker.SEEDS.one())
    flows.close_bdev(cl, alias)


def _alloc_of(c, exp):
    """bdev_lvol_get_lvols num_allocated_clusters of exp's volume on the primary."""
    r, p = c.r, c.p
    lvs = flows.store_name(c.w, p)
    lv = lstatus.lvols(flows.clients(c.w)(c.pc), lvs).get(exp.alias) or {}
    return int(lv.get('num_allocated_clusters') or 0)


def setup(w, legs_=3, dns=DNS3, wraps=None, kernel=False, aw_max=AW_MAX):
    """S3 (module's docstring): a Case with the SPDK load running; the AllocWriter made with a
    budget of aw_max clusters, paused (each phase that needs metadata writes resumes it)."""
    kh = flows.kernel_host(w) if kernel else None
    t = fo.start_world(w, kh)
    c = Case(w, kh, t)

    def prefill(w_, p):
        c.p = p
        c.name_legs()
        for name, kind in sorted((wraps or {}).items()):
            faults_m6.wrap_sides(w, p, [c.leg(name)], kind)
        return None
    res = flows.create_pool(w, POOL, legs=legs_, dns=list(dns), max_data_groups=MAX_DG,
                            ratio=M6_RATIO, prefill=prefill)
    c.p = w.record.pool(POOL)
    c.out['pool'] = {'sp': names.hex16(c.p.id), 'dns': res.dns, 'sizes': str(w.record.sizes(c.p))}
    c.sh = flows.spdk_host(w)
    c.e1 = flows.export_volume(w, c.p, 'v1', V1_MIB)
    v2 = flows.create_volume(w, c.p, 'v2', V2_MIB)
    c.e3 = flows.export_volume(w, c.p, 'v3', V3_MIB)
    c.e4 = flows.export_volume(w, c.p, 'v4', V4_MIB)
    exps = [c.e1, c.e3, c.e4]
    if kh is not None:
        c.ek = flows.export_volume(w, c.p, 'vk', VK_MIB)
        exps.append(c.ek)
    for e in exps:
        flows.attach_spdk(w, c.sh, e)
    if kh is not None:
        flows.connect_kernel(w, kh, c.ek)
    # the hole layout: v1 by its journaled load, v2 on the CN, v3 with seeds, v2 deleted
    c.ld = legflows.Loads(w, c.e1, kernel=(kh, c.ek) if kh is not None else None)
    c.ld.start('set-up', alloc=False)
    common.wait_until(lambda: _alloc_of(c, c.e1) >= V1_MIB, SETUP_ALLOC_S, 0.5,
                      'v1\'s %d clusters allocated by its load' % V1_MIB)
    _write_v2(c, v2)
    c.io3 = flows.HostIo(c.e3, sh=c.sh, journal=os.path.join(w.dir, 'v3.journal'))
    for k in range(V3_MIB):
        res3 = c.io3.write(k * CPB + V3_BLOCK, 1)
        check(res3['ok'], 'v3 cluster %d: write failed: %s' % (k, res3))
        c.seeds3[k] = res3['seed']
    flows.delete_volume(w, c.p, v2)
    c.aw = legflows.AllocWriter(w, c.e4, max_clusters=aw_max)
    c.ld.aw = c.aw
    st = flows.store_state(w, c.p)
    c.out['layout'] = {'used': st.used, 'ranges': st.ranges, 'v1_alloc': _alloc_of(c, c.e1),
                       'v3_alloc': _alloc_of(c, c.e3)}
    c.gates0 = legflows.gate_counters(w, c.p)
    log('M6 set-up: pool %s, %d used clusters %s', c.p.name, st.used, st.ranges)
    return c


def begin(c, what, alloc=False, kernel=False, outage=False):
    """A phase's loads started again (a new load name, the same journal), the gates' counters
    noted; alloc: the AllocWriter too, for at most that many clusters; outage: a phase whose
    takeover or lease loss keeps every path inaccessible past the ANATT (Loads.start)."""
    c.ld.start(what, alloc=alloc, kernel=kernel, outage=outage)
    c.gates0 = legflows.gate_counters(c.w, c.p)


def takeover(c, **kw):
    """legflows.takeover_same of the case's pool (its promotion checked), and the phase's
    guard on the SPDK host's pause: a takeover's, plus the inspection the takeover held
    (failover.pause_guard_s). Its result."""
    to = legflows.takeover_same(c.w, c.p, **kw)
    c.ld.pause_guard_s = fo.pause_guard_s(c.t, 'takeover', to['inspect_s'])
    return to


def end(c, phase, fills=(), known=None, controls=None, removed=None, loads=True,
        holds_may_rise=False, extra=None):
    """op_check of the phase (legflows.op_check), its result kept in c.out[phase]."""
    res = legflows.op_check(c.w, c.p, phase, c.ld if loads else None, fills, known, controls,
                            c.gates0, removed, holds_may_rise=holds_may_rise, extra=extra)
    c.out[phase] = {k: res.get(k) for k in ('loads', 'fills', 'gates')}
    c.out[phase]['compare'] = {g: {k: v.get(k) for k in ('must_equal', 'may_differ',
                                                         'may_differ_by_leg', 'controls',
                                                         'seconds')}
                               for g, v in res['compare'].items()}
    if extra:
        c.out[phase].update(extra)
    return res


def done(c, case):
    """The case's end: the AllocWriter stopped, its results saved, flows.finish."""
    if c.aw is not None:
        c.aw.stop()
    c.save(case)
    flows.finish(c.w, c.kh, c.sh)
    return c.out


def md_writes(c, n, what):
    """The AllocWriter resumed for at most n clusters (n / 2 s of metadata writes), then it
    pauses by itself; TestFail (set-up) if the case's budget has fewer left."""
    c.aw.resume(n)
    log('%s: the alloc writer resumed for %d clusters (%d of %d left)', what, n, c.aw.left(),
        c.aw.max)


def answered_regions(fr):
    """The regions every answer of a fill's watch held (one answer: its regions; each answer
    served every fill waiting then): copied or compared on every leg that filled. Pure."""
    sets = [set(x) for x in fr.get('answer_sets') or ()] or [set(fr.get('answered') or ())]
    return set.intersection(*sets)


def compared_known(c, frs):
    """{data group id: the regions its fill compared} of the fills frs: a compare reads every
    block of a region on both legs and writes where they differ, so those regions are byte-equal
    on every leg (the raw compare's must-equal class, oracle.py)."""
    out = {}
    for _s, g in c.r.groups(c.p):
        if g.kind != model.DATA:
            continue
        for fr in frs:
            if fr['mirror'] == c.mirror(g) and fr.get('mode') == 'compare':
                out[g.id] = answered_regions(fr)
    return out


def member_of(c, group):
    """The concat member (bitmap.Member) of group's mirror on the primary."""
    w, p = c.w, c.p
    cl = flows.clients(w)(c.pc)
    lay = flows.bitmap.concat_layout(cl.get_concat(flows.concat_name(w, p, c.pc)))
    mname = c.mirror(group)
    return next(m for m in lay if m.bdev == mname)


def pick_controls(n_reg, answered, used, n, prefer=()):
    """Up to n regions of n_reg in neither answered nor used: the preferred ones first, then from
    the highest down (the store takes the lowest free cluster: the highest free regions are the
    last any allocation reaches). Pure."""
    free = [k for k in range(n_reg) if k not in set(answered) and k not in set(used)]
    rest = sorted((k for k in free if k not in prefer), reverse=True)
    return ([k for k in prefer if k in free] + rest)[:n]


def controls_for(c, group, fr, leg, seed, n=2, prefer=()):
    """{group id: {region: (leg id, seed)}}: up to n regions outside the fill's answer holding no
    used cluster (the raw compare's controls: oracle.py wants none at the end), pick_controls'
    order. The AllocWriter is paused first: nothing else allocates in a phase (v1 and v3 are
    allocated whole), so F3 read then is F3 at the compare."""
    w, r, p = c.w, c.r, c.p
    g = r.group(p, getattr(group, 'id', group))
    if c.aw is not None:
        c.aw.pause()
    mem = member_of(c, g)
    f3 = flows.bitmap.used_clusters(flows.clients(w)(c.pc), flows.store_name(w, p))
    used = flows.bitmap.member_regions(f3.ranges, mem.offset, mem.size, p.cluster_size,
                                       p.region_size)
    pick = pick_controls(mem.size // p.region_size, answered_regions(fr), used, n, prefer)
    check(pick, 'controls: every region of %s is answered or used' % mem.bdev)
    return {g.id: {k: (leg.id, seed) for k in pick}}


def fence_errors(*dn_legs):
    """allow(): the rows (error or pending) of the legs on DNs that are down (dn_legs: their
    leg ids, dn_hex()): the worker's fence round reaches no such DN, so no confirmation of
    their legs is relayed and the primary attaches none of them."""
    legs = set()
    for x in dn_legs:
        legs |= set(x)

    def fn(row):
        ids = row.get('ids') or ()
        return row.get('status') in ('error', 'pending') and \
            row.get('field') == 'leg_id_to_leg' and bool(ids) and ids[0] in legs
    return fn


def allow_any(*fns):
    return lambda row: any(f(row) for f in fns)


def dn_hex(c, name):
    """The leg ids of the case's pool on DN name (fence_errors)."""
    return frozenset(lg.id for lg in flows.legs_on(c.w, c.p, name))


MISSING_MARK = 'healthy legs missing:'      # dnv_mirror_start's refusal names the missing legs
_UUID_RE = re.compile(r'[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-'
                      r'[0-9a-fA-F]{12}')


def parse_missing(msg):
    """Leg UUIDs after "healthy legs missing:" in a refused start's message. Pure."""
    if not msg or MISSING_MARK not in msg:
        return []
    return [u.lower() for u in _UUID_RE.findall(msg.split(MISSING_MARK, 1)[1])]


def same_hex(a, b):
    """Two UUIDs equal in their hex digits (case and dashes ignored). Pure."""
    if a is None or b is None:
        return False
    return a.replace('-', '').lower() == b.replace('-', '').lower()


def host_iostat(w, bdev):
    """bdev_get_iostat of bdev on the host process (rpc.RecordingClient's: {names: [bdev]})."""
    c = w.client('host', actor=lrpc.TEST, log_reads=False)
    try:
        return c.bdev_get_iostat(bdev)
    finally:
        c.close()


def host_reset_maxmin(w, bdev):
    """bdev_reset_iostat {name, mode: maxmin} on the host process (the longest write since)."""
    c = w.client('host', actor=lrpc.TEST)
    try:
        c.call('bdev_reset_iostat', {'name': bdev, 'mode': 'maxmin'})
    finally:
        c.close()


def host_max_write_ms(w, bdev):
    """The host process's longest write on bdev since the last maxmin reset, in ms
    (max_write_latency_ticks / tick_rate)."""
    res = host_iostat(w, bdev)
    e = lin.iostat_entry(res, bdev)
    rate = float((res or {}).get('tick_rate') or 0) if isinstance(res, dict) else 0.0
    ticks = float(e.get('max_write_latency_ticks') or 0)
    return round(1000.0 * ticks / rate, 3) if rate else None


def slot_now(c, leg):
    s, _st = legflows.slot_of(c.w, c.p, leg)
    return s or {}


def wait_missed(c, leg, what, timeout=10.0):
    """Wait until the out leg's slot reports missed_regions >= 1 (writes it missed while out:
    a catch-up then has regions to copy); its count."""
    def missed():
        m = slot_now(c, leg).get('missed_regions')
        return m if isinstance(m, int) and m >= 1 else None
    return common.wait_until(missed, timeout, 0.2, '%s leg %s to miss a region while out'
                             % (what, names.hex16(leg.id)))


def rpc_answers(w, node, since, method):
    """The node's agent's calls of method after its log mark since (faults.agent_rpcs: their
    errors with the code; a result only at the debug level), each with its actor and its seq:
    its place among every call the agent logged since the mark (logged_seqs), so that seqs of
    two methods compare as the order of the calls."""
    return [x for x in logged_seqs(faults.agent_rpcs(w, node, since)) if x['method'] == method]


def logged_seqs(records):
    """records (faults.agent_rpcs' list, in the log's order: one call at a time per pass, each
    logged once answered) with seq = the record's place in the list and actor the agent's.
    Pure."""
    for i, x in enumerate(records):
        x['seq'] = i
        x['actor'] = lrpc.AGENT
    return records


def repair_order(records, mirror, new_bdev, old_refs):
    """(adds, removes): the RPC seqs of the agent's successful dnv_mirror_add_leg of new_bdev
    and dnv_mirror_remove_leg of the old leg (old_refs: its uuids and bdev, any case) on
    mirror, among records (rpc_answers'), sorted. Pure."""
    refs = {str(x).lower() for x in old_refs if x}
    adds, rms = [], []
    for x in records:
        prm = x.get('params') or {}
        if prm.get('name') != mirror or x.get('actor') != lrpc.AGENT or x.get('error'):
            continue
        if x.get('method') == 'dnv_mirror_add_leg' and prm.get('bdev') == new_bdev:
            adds.append(int(x['seq']))
        elif x.get('method') == 'dnv_mirror_remove_leg' and \
                str(prm.get('leg') or '').lower() in refs:
            rms.append(int(x['seq']))
    return sorted(adds), sorted(rms)


def term_starts(records, mirror, term):
    """The calls of dnv_mirror_start of mirror at term among records (rpc_answers'), dry runs
    left out, in their order: [(the legs given, the answer's code: 0 for a status, the
    negative errno of a refusal, None for a call that did not answer; the message, without the
    method and code around it and without MIRROR_NOTHING_WRITTEN)]. Pure."""
    out = []
    for x in records:
        prm = flows.rpc_params(x)
        if x.get('method') != 'dnv_mirror_start' or prm.get('name') != mirror or \
                int(prm.get('term') or 0) != int(term) or prm.get('dry_run'):
            continue
        err = x.get('error')
        if not err:
            out.append((list(prm.get('legs') or ()), 0, ''))
            continue
        msg = str(err.get('message') or '')
        msg = re.sub(r' \(code -?\d+\)$', '', msg)
        if msg.startswith('dnv_mirror_start: '):
            msg = msg[len('dnv_mirror_start: '):]
        if msg.startswith(MIRROR_NOTHING_WRITTEN):
            msg = msg[len(MIRROR_NOTHING_WRITTEN):]
        out.append((list(prm.get('legs') or ()), err.get('code'), msg))
    return out


def forced_start_answers(records):
    """The calls of dnv_mirror_start with force true among records (rpc_answers'), dry runs
    (dry_run true: the InspectGrp of a person's confirmation) left out, in their order.
    Pure."""
    out = []
    for x in records:
        prm = flows.rpc_params(x)
        if x.get('method') == 'dnv_mirror_start' and prm.get('force') and \
                not prm.get('dry_run'):
            out.append(x)
    return out


def restart_start_problems(starts, old_bdev):
    """leg_repair_restart's check of one mirror's starts at the takeover's term (term_starts'):
    a start refused with ENOENT as VERDICT_REMOVED naming old_bdev, and the last start given two
    legs, old_bdev not among them, and answered with a status. Texts; [] = as wanted. Pure."""
    out = []
    named = 'start refused: %s: leg %s' % (VERDICT_REMOVED, old_bdev)
    if not any(code == -errno.ENOENT and msg == named for _l, code, msg in starts):
        out.append('no start refused naming %s as removed (ENOENT): %s' % (old_bdev, starts))
    last = starts[-1] if starts else None
    if last is None or last[1] != 0 or len(last[0]) != 2 or old_bdev in last[0]:
        out.append('the last start is %s, want one given two legs, without %s, that answered'
                   % (last, old_bdev))
    return out


# -- md_leg_fail_readd -----------------------------------------------------------------------------

def _mdf_a(c):
    w, p = c.w, c.p
    md1, md2 = c.leg('md1'), c.leg('md2')
    md_writes(c, AW_FAULT, '(a)')           # the injection waits for the next metadata write
    f = legflows.fail_leg(w, p, md2, 'error_write')
    check(f['reason'] == 'write_error', '(a) md2 out for %s, want write_error' % f['reason'])
    check((f['nvme_sct'], f['nvme_sc']) == (0, 6), '(a) md2 failed with %s/%s, want 0/0x06 '
          '(Internal Device Error)' % (f['nvme_sct'], f['nvme_sc']))
    wait_missed(c, md2, '(a)')
    c.aw.pause()
    fw = legflows.FillWatch(w, p, c.md, md2, survivor=md1)
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [md2]), legflows.FILL_UNCAPPED_S,
                            '(a) re-add of md2', poll=fw.poll)
    fr = fw.done()
    check(fr['mode'] == 'catchup', '(a) md2 filled by %s, want catchup' % fr['mode'])
    end(c, 'a', fills=[fr], extra={'fault': f})


def _mdf_b(c):
    w, r, p = c.w, c.r, c.p
    md1, md2 = c.leg('md1'), c.leg('md2')
    d2 = r.dn(md2.side.dn).name
    cname = names.leg_ctrlr(r.cluster, r.cn(c.pc).id, p.id, md2.id)
    md_writes(c, AW_FAULT, '(b)')           # md2 fails at the next one and misses regions
    t = faults_m6.remove_listener(w, p, md2)
    s = legflows.wait_slot(w, p, md2, ('out',), 20.0, '(b) export listener removed')
    reason = (s.get('failure') or {}).get('reason')
    check(reason in ('write_error', 'remove_event', 'read_error', 'probe', 'deadline'),
          '(b) md2 out for %s' % reason)
    wait_missed(c, md2, '(b)')
    c.aw.pause()
    cl = legflows.quiet(w, c.pc)
    common.wait_until(lambda: cl.get_nvme_controller(cname) is None, LISTENER_GONE_S, 0.5,
                      'controller %s deleted (ctrlr_loss_timeout_sec)' % cname)
    t_gone = time.monotonic() - t
    s = legflows.wait_slot(w, p, md2, ('out',), 10.0, '(b) md2 closed')
    common.wait_until(lambda: not slot_now(c, md2).get('bdev'), 10.0, 0.2,
                      'md2\'s slot closed by the REMOVE event')
    s = slot_now(c, md2)
    check(isinstance(s.get('missed_regions'), int), '(b) md2 closed with missed_regions %r, want '
          'a number (its todo survives the close)' % s.get('missed_regions'))
    left = t + LISTENER_GONE_S - time.monotonic()
    if left > 0:
        time.sleep(left)
    check(cl.get_nvme_controller(cname) is None, '(b) %s came back before the listener' % cname)
    _gone_leg_read(c, 'md2', '(b)')
    flows.sync_dns(w, [d2], what='(b) %s converge: the listener back' % d2)
    fw = legflows.FillWatch(w, p, c.md, md2, survivor=md1)
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [md2]), legflows.FILL_UNCAPPED_S,
                            '(b) re-attach and re-add of md2', poll=fw.poll)
    fr = fw.done()
    check(fr['mode'] == 'catchup', '(b) md2 filled by %s, want catchup' % fr['mode'])
    end(c, 'b', fills=[fr], extra={'controller_gone_s': round(t_gone, 3), 'reason': reason})


def _tcp_answers(addr, port, timeout=1.5):
    """Whether a TCP connect to addr:port completes within timeout; the connection closes at
    once."""
    try:
        socket.create_connection((addr, int(port)), timeout=timeout).close()
        return True
    except OSError:
        return False


def _gone_leg_read(c, name, tag):
    """The primary's fresh read of leg name, whose controller bdev_nvme gave up: its row reads
    missing; when a TCP connect to its disk node's listener succeeds, the read's verdict is
    the leftover code and names the leg, which a converge attaches again; else it is clean."""
    w, r, p = c.w, c.r, c.p
    leg = c.leg(name)
    d = r.dn(leg.side.dn)
    reply = goagents.fresh_cntlr_reply(w, p, r.primary(p))
    info, verdict = reply.cntlr_info, reply.agent_reply
    row = info.leg_id_to_leg[leg.id] if leg.id in info.leg_id_to_leg else None
    status = goagents.pbconv.enum_name('ResStatus', row.status) if row is not None else None
    check(status == 'RES_STATUS_MISSING', '%s %s\'s row %s with no controller, want '
          'RES_STATUS_MISSING' % (tag, name, row))
    answers = _tcp_answers(d.addr, d.port)
    named = 'leg ' + names.hex16(leg.id) in verdict.details
    if answers:
        check(verdict.code == goagents.CODE_LEFTOVER and named,
              '%s the read with %s:%s answering: code %d (%s), want %d naming %s'
              % (tag, d.addr, d.port, verdict.code, verdict.details, goagents.CODE_LEFTOVER,
                 name))
    else:
        check(verdict.code == 0, '%s the read with %s:%s silent: code %d (%s), want 0'
              % (tag, d.addr, d.port, verdict.code, verdict.details))
    log('%s %s: row %s (%s), listener %s, verdict code %d', tag, name, status, row.details,
        'answers' if answers else 'silent', verdict.code)


def _mdf_c(c):
    w, p = c.w, c.p
    md1, md2 = c.leg('md1'), c.leg('md2')
    md_writes(c, AW_FAULT, '(c)')           # the injection waits for the next metadata write
    legflows.fail_leg(w, p, md2, 'error_write', hold=True)
    c.aw.pause()
    to = takeover(c)
    c.gates0 = legflows.gate_counters(w, p)
    check(slot_now(c, md2).get('state') == 'out', '(c) md2 %s after the start, want out (held)'
          % slot_now(c, md2).get('state'))
    check(slot_now(c, md2).get('missed_regions') == 'unknown', '(c) md2 after an unclean start: '
          'missed_regions %r, want unknown (a full compare)'
          % slot_now(c, md2).get('missed_regions'))
    fw = legflows.FillWatch(w, p, c.md, md2, survivor=md1)
    c.r.hold_leg(p, md2, False)
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [md2]), legflows.FILL_UNCAPPED_S,
                            '(c) compare re-add of md2', poll=fw.poll)
    fr = fw.done()
    check(fr['mode'] == 'compare', '(c) md2 filled by %s, want compare' % fr['mode'])
    end(c, 'c', fills=[fr], extra={'term': to['term'], 'takeover_s': to['s'],
                                    'lease_wait_s': to['lease_wait_s']})


def md_leg_fail_readd(w):
    """A metadata leg failed and re-added."""
    c = setup(w, wraps={'md2': 'error'})
    _mdf_a(c)
    begin(c, 'b')
    _mdf_b(c)
    begin(c, 'c', outage=True)
    _mdf_c(c)
    return done(c, 'md_leg_fail_readd')


# -- data_leg_fail_readd ---------------------------------------------------------------------------

def _dlf_a(c):
    w, p = c.w, c.p
    md1, d01 = c.leg('md1'), c.leg('d01')
    md_writes(c, AW_FAULT, '(a)')           # md1 fails at the next one and misses regions
    t = faults_m6.kill_dn(w, 'dn1')
    for lg in (md1, d01):
        legflows.wait_slot(w, p, lg, ('out',), 20.0, '(a) dn1 killed')
    left = t + DN_BACK_S - time.monotonic()
    if left > 0:
        time.sleep(left)
    rows = faults_m6.restart_dn(w, 'dn1')
    flows.check_rows(rows, '(a) dn1 converge from its local store')
    c.aw.pause()
    fws = [legflows.FillWatch(w, p, c.md, md1, survivor=c.leg('md2')),
           legflows.FillWatch(w, p, c.d0, d01, survivor=c.leg('d02'))]
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [md1, d01]),
                            legflows.FILL_UNCAPPED_S, '(a) catch-up of dn1\'s legs',
                            poll=lambda sts: [x.poll(sts) for x in fws])
    frs = [x.done() for x in fws]
    for fr in frs:
        check(fr['mode'] == 'catchup', '(a) %s filled by %s, want catchup' % (fr['new'],
                                                                             fr['mode']))
    res = end(c, 'a', fills=frs)
    k = (res['loads'].get('kernel') or {})
    if k:
        check((k.get('max_write_ms') or 0) <= KERNEL_MAX_WRITE_MS,
              '(a) the kernel writer\'s longest write %s ms > %d' % (k.get('max_write_ms'),
                                                                   KERNEL_MAX_WRITE_MS))


def _dlf_b(c):
    w, p = c.w, c.p
    f = legflows.fail_leg(w, p, c.leg('d02'), 'error_write')
    check(f['reason'] == 'write_error' and (f['nvme_sct'], f['nvme_sc']) == (0, 6),
          '(b) d02 out for %s %s/%s, want write_error 0/0x06' % (f['reason'], f['nvme_sct'],
                                                                f['nvme_sc']))
    fw = legflows.FillWatch(w, p, c.d0, c.leg('d02'), survivor=c.leg('d01'))
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [c.leg('d02')]),
                            legflows.FILL_UNCAPPED_S, '(b) re-add of d02', poll=fw.poll)
    fr = fw.done()
    check(fr['mode'] == 'catchup', '(b) d02 filled by %s' % fr['mode'])
    end(c, 'b', fills=[fr], extra={'fault': f})


def _dlf_c(c):
    """Foreign bytes (md1's superblock slots, the store's super block) written into v3
    through the kernel host; returned for (d)'s read-back."""
    w, r, p = c.w, c.r, c.p
    md1 = c.leg('md1')
    d = r.dn(md1.side.dn)
    alias = names.side_alias(r.cluster, d.id, p.id, md1.side.id)
    off = oracle.mirror_of(w, p, c.md)
    st = legflows.quiet(w, c.pc).get_mirror(off[0])
    sb8k = oracle.read_side(w, d.name, alias, 0, 2)
    super4k = oracle.read_side(w, d.name, alias, int(st['data_offset']) // BLOCK, 1)
    dev3 = c.kh.device(c.e3.nqn, c.e3.nsid)
    last = (c.e3.blocks - CPB) * BLOCK
    for off_, data in ((0, sb8k), (last, super4k)):
        res = lhost.write_probe(dev3, off_, data)
        check(res['ok'], '(c) foreign bytes at %d of v3: %s' % (off_, res))
    return {'sb': (0, sb8k), 'super': (last, super4k)}


def _dlf_d(c, foreign):
    w, r, p = c.w, c.r, c.p
    md1, d01 = c.leg('md1'), c.leg('d01')
    faults_m6.kill_dn(w, 'dn1')
    # IO to fail both legs (S must mark them out); the takeover's outage
    c.ld.start('d0', alloc=AW_FAULT, outage=True)
    for lg in (md1, d01):
        legflows.wait_slot(w, p, lg, ('out',), 20.0, '(d) dn1 killed')
    c.aw.pause()
    to = takeover(c, allow=fence_errors(dn_hex(c, 'dn1')))
    c.gates0 = legflows.gate_counters(w, p)
    sts = legflows.statuses(w, p)
    for _s, g in r.groups(p):
        st = sts[c.mirror(g)]
        check(st and st.get('state') == 'running' and st.get('term') == to['term']
              and same_hex(st.get('uuid'), g.uuid), '(d) mirror of group %s: %s'
              % (names.hex16(g.id), common.describe_status(st or {})))
    served = [x for x in lstatus.pool_sound(w, p) if 'listener' in x or 'gate' in x]
    check(not served, '(d) not served while dn1 is down: %s' % '; '.join(served))
    p17 = {}
    if c.kh is not None and foreign:
        io3k = flows.HostIo(c.e3, kh=c.kh)
        for k, (off_, data) in foreign.items():
            got = io3k.read_bytes(off_ // BLOCK, len(data) // BLOCK)
            check(got == data, '(d) v3 at %d reads %d other bytes than written'
                  % (off_, sum(1 for a, b in zip(got, data) if a != b)))
        subs = json.dumps(c.kh.list_subsys(), default=str)
        check(names.NQN_PREFIX + ':5:' not in subs, '(d) the kernel host lists a leg '
              'subsystem')
        p17 = {'read_back': sorted(foreign), 'no_leg_subsystem': True}
    faults_m6.restart_dn(w, 'dn1')
    c.ld.start('d')
    fws = [legflows.FillWatch(w, p, c.md, md1, survivor=c.leg('md2')),
           legflows.FillWatch(w, p, c.d0, d01, survivor=c.leg('d02'))]
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [md1, d01]),
                            legflows.FILL_UNCAPPED_S + 60.0, '(d) compare re-adds of dn1\'s legs',
                            poll=lambda sts_: [x.poll(sts_) for x in fws])
    frs = [x.done() for x in fws]
    for fr in frs:
        check(fr['mode'] == 'compare', '(d) %s filled by %s, want compare' % (fr['new'],
                                                                             fr['mode']))
    end(c, 'd', fills=frs, known=compared_known(c, frs),
        extra={'term': to['term'], 'p17': p17, 'lease_wait_s': to['lease_wait_s']})


def data_leg_fail_readd(w):
    """A data leg failed and re-added."""
    c = setup(w, wraps={'d02': 'error'}, kernel=True)
    c.ld.stop()
    begin(c, 'a', kernel=True)
    _dlf_a(c)
    begin(c, 'b')
    _dlf_b(c)
    foreign = None
    if c.kh is not None:
        foreign = _dlf_c(c)
    else:
        log('(c) the foreign bytes need the kernel host: skipped (--no-kernel-host)')
    c.gates0 = legflows.gate_counters(w, c.p)
    _dlf_d(c, foreign)
    return done(c, 'data_leg_fail_readd')


# -- leg_deadline ----------------------------------------------------------------------------------

def _ldl_a(c):
    w, p = c.w, c.p
    d02 = c.leg('d02')
    bdev = c.e1.spdk_bdev
    host_reset_maxmin(w, bdev)
    s0 = slot_now(c, d02)
    faults_m6.set_delay(w, p, d02, write_us=SLOW_US)
    loads_ios = c.ld.sload.ios()
    time.sleep(10.0)
    faults_m6.set_delay(w, p, d02, write_us=0)
    time.sleep(2.0 * SLOW_US / 1e6)
    st = legflows.statuses(w, p)[c.mirror(c.d0)]
    bad = [x for x in st.get('legs') or () if x.get('state') not in ('healthy', 'empty')]
    check(not bad, '(a) a slow leg failed: %s' % common.describe_legs(st))
    s1 = slot_now(c, d02)
    check(s1.get('resets') == s0.get('resets') and s1.get('failure') == s0.get('failure'),
          '(a) d02 resets %s -> %s, failure %s -> %s' % (s0.get('resets'), s1.get('resets'),
                                                        s0.get('failure'), s1.get('failure')))
    check(c.ld.sload.ios() > loads_ios, '(a) the load did not advance under a slow leg')
    ms = host_max_write_ms(w, bdev)
    check(ms is not None and 1000.0 * SLOW_US / 1e6 <= ms < p.deadline_ms,
          '(a) the host\'s longest write %s ms, want in [%d, %d) (the leg deadline)'
          % (ms, 1000.0 * SLOW_US / 1e6, p.deadline_ms))
    end(c, 'a', extra={'max_write_ms': ms})


def _ldl_b(c):
    w, p = c.w, c.p
    d02 = c.leg('d02')
    bdev = c.e1.spdk_bdev
    host_reset_maxmin(w, bdev)
    r0 = slot_now(c, d02).get('resets') or 0
    out_s = legflows.deadline_out_s(p)
    f = legflows.fail_leg(w, p, d02, 'delay', write_us=STUCK_US,
                          bound=out_s + POLL_SLACK_S + 5.0)
    check(f['reason'] == 'deadline', '(b) d02 out for %s, want deadline' % f['reason'])
    check(f['out_s'] <= out_s + POLL_SLACK_S,
          '(b) d02 out %.2f s after the delay, want within %.1f s' % (f['out_s'], out_s))
    r1 = slot_now(c, d02).get('resets') or 0
    check(r1 >= r0 + 1, '(b) d02 resets %s -> %s, want one more' % (r0, r1))
    faults_m6.set_delay(w, p, d02, write_us=0)
    time.sleep(6.0)
    ms = host_max_write_ms(w, bdev)
    check(ms is not None and ms <= STUCK_MAX_WRITE_MS, '(b) the host\'s longest write %s ms > %d'
          % (ms, STUCK_MAX_WRITE_MS))
    fw = legflows.FillWatch(w, p, c.d0, d02, survivor=c.leg('d01'))
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [d02]), legflows.FILL_UNCAPPED_S,
                            '(b) re-add of the stuck leg', poll=fw.poll)
    fr = fw.done()
    check(fr['mode'] == 'catchup', '(b) d02 filled by %s' % fr['mode'])
    end(c, 'b', fills=[fr], extra={'fault': f, 'max_write_ms': ms, 'resets': [r0, r1]})


def _ldl_c(c):
    w, p = c.w, c.p
    sts0 = legflows.statuses(w, p)
    for d in DNS3:
        faults_m6.drop_dn(w, d)
    time.sleep(CUT_S)
    faults_m6.restore(w)
    time.sleep(3.0)
    sts1 = legflows.statuses(w, p)
    for m, st in sts1.items():
        bad = [x for x in st.get('legs') or () if x.get('state') not in ('healthy', 'empty')]
        check(not bad, '(c) a leg failed by a %.1f s cut: %s' % (CUT_S, common.describe_legs(st)))
        f0 = [x.get('failure') for x in sts0[m].get('legs') or ()]
        f1 = [x.get('failure') for x in st.get('legs') or ()]
        check(f0 == f1, '(c) %s: failures %s -> %s' % (m, f0, f1))
    res = end(c, 'c')
    pause = (res['loads'] or {}).get('max_pause_ms') or 0
    # below the leg deadline is what the cut must stay (about 1.4 s expected)
    check(900.0 * CUT_S <= pause < p.deadline_ms, '(c) the longest pause %s ms, want at least '
          'about %d and below the %d ms leg deadline' % (pause, 1000.0 * CUT_S, p.deadline_ms))
    c.out['c']['pause_ms'] = pause


def _ldl_d(c):
    w, r, p = c.w, c.r, c.p
    md2, d02 = c.leg('md2'), c.leg('d02')
    time.sleep(3.0)
    idle_s = legflows.idle_out_s(p)
    t = faults_m6.drop_dn(w, 'dn2')
    outs = {}
    for lg in (md2, d02):
        s = legflows.wait_slot(w, p, lg, ('out',), idle_s + POLL_SLACK_S + 5.0,
                               '(d) dn2 cut while idle')
        outs[names.hex16(lg.id)] = {'s': round(time.monotonic() - t, 3),
                                    'reason': (s.get('failure') or {}).get('reason')}
    for k, v in outs.items():
        check(v['reason'] in ('probe', 'deadline'), '(d) leg %s out for %s' % (k, v['reason']))
        check(v['s'] <= idle_s + POLL_SLACK_S, '(d) leg %s out after %.1f s, want within '
              '%.1f s' % (k, v['s'], idle_s))
    sts = legflows.statuses(w, p)
    for g, out_leg, others in ((c.md, md2, ('md1', 'md3')), (c.d0, d02, ('d01', 'd03'))):
        st = sts[c.mirror(g)]
        u = slot_now(c, out_leg).get('uuid') or out_leg.uuid
        for name in others:
            pk = oracle.side_slots(w, p, c.leg(name))
            check(pk is not None and pk.sb is not None, '(d) %s: no superblock' % name)
            sl = pk.sb.slot_of(u)
            check(sl is not None and pk.sb.state(sl) == oracle.sbdecode.OUT,
                  '(d) %s\'s newest superblock does not mark %s out: %s'
                  % (name, names.hex16(out_leg.id), pk.describe()))
            check(pk.sb.generation == int(st.get('durable_generation') or -1),
                  '(d) %s\'s newest generation %d, the mirror\'s durable %s'
                  % (name, pk.sb.generation, st.get('durable_generation')))
    faults_m6.restore(w)
    fws = [legflows.FillWatch(w, p, c.md, md2, survivor=c.leg('md1')),
           legflows.FillWatch(w, p, c.d0, d02, survivor=c.leg('d01'))]
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [md2, d02]),
                            legflows.FILL_UNCAPPED_S, '(d) re-add after the idle cut',
                            poll=lambda s_: [x.poll(s_) for x in fws])
    frs = [x.done() for x in fws]
    end(c, 'd', fills=frs, loads=False, extra={'out': outs})


def _ldl_e(c):
    w, p = c.w, c.p
    md3, d03 = c.leg('md3'), c.leg('d03')
    md_writes(c, AW_FAULT, '(e)')           # md3 meets the deadline at the next one
    t = faults_m6.drop_dn(w, 'dn3')
    outs = {}
    for lg in (md3, d03):
        s = legflows.wait_slot(w, p, lg, ('out',), SILENT_S, '(e) dn3 silent')
        outs[names.hex16(lg.id)] = (s.get('failure') or {}).get('reason')
    for k, v in outs.items():
        check(v in ('deadline', 'probe'), '(e) leg %s out for %s, want deadline' % (k, v))
    left = t + SILENT_S - time.monotonic()
    if left > 0:
        time.sleep(left)
    faults_m6.restore(w)
    c.aw.pause()
    fws = [legflows.FillWatch(w, p, c.md, md3, survivor=c.leg('md1')),
           legflows.FillWatch(w, p, c.d0, d03, survivor=c.leg('d01'))]
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [md3, d03]),
                            legflows.FILL_UNCAPPED_S, '(e) re-add after the silent DN',
                            poll=lambda s_: [x.poll(s_) for x in fws])
    frs = [x.done() for x in fws]
    res = end(c, 'e', fills=frs, extra={'out': outs})
    k = res['loads'].get('kernel') or {}
    if k:
        check((k.get('max_write_ms') or 0) <= SILENT_MAX_WRITE_MS,
              '(e) the kernel writer\'s longest write %s ms > %d'
              % (k.get('max_write_ms'), SILENT_MAX_WRITE_MS))


def leg_deadline(w):
    """Slow, stuck, cut, idle and silent legs against the leg deadline."""
    c = setup(w, wraps={'d02': 'delay'}, kernel=True)
    c.ld.stop()
    begin(c, 'a')
    _ldl_a(c)
    begin(c, 'b')
    _ldl_b(c)
    begin(c, 'c', alloc=AW_FAULT)           # (c): under the AllocWriter too
    _ldl_c(c)
    _ldl_d(c)
    begin(c, 'e', kernel=True)
    _ldl_e(c)
    return done(c, 'leg_deadline')


# -- md_leg_replace --------------------------------------------------------------------------------

def _mdr_a(c):
    w, r, p = c.w, c.r, c.p
    md3 = c.leg('md3')
    r.set_rate(p, MD_RATE)
    legflows.converge(w, what='(a) rate')
    y1, _seed = legflows.new_leg_side(w, p, c.md, 'dn4', replaces=md3)
    seen = {'md3': set()}
    mname = c.mirror(c.md)

    def poll(sts):
        s3 = legflows.find_slot(sts.get(mname), legflows.leg_bdev(w, p, md3), md3.uuid)
        if sts.get(mname):
            seen['md3'].add((s3 or {}).get('state', 'absent'))
        s, _st = legflows.slot_of(w, p, y1, sts)
        if 'busy' in seen or not s or s.get('state') != 'filling':
            return
        if int((s.get('fill') or {}).get('done') or 0) < 1:
            return
        try:
            flows.clients(w)(c.pc).dnv_mirror_remove_leg(mname, legflows.leg_bdev(w, p, y1))
            seen['busy'] = 'accepted'
        except lrpc.RpcError as e:
            seen['busy'] = e
    legflows.converge_until(w, p, lambda _r, _s: 'busy' in seen,
                            legflows.fill_timeout(4, MD_RATE) + 60.0, '(a) Y1 at its first region',
                            poll=poll)
    e = seen['busy']
    check(isinstance(e, lrpc.RpcError) and lrpc.is_errno(e, errno.EBUSY)
          and 'fail it first' in (e.message or ''), '(a) a remove of the filling Y1: %s, want '
          '-EBUSY "fail it first"' % (lrpc.err_text(e) if isinstance(e, Exception) else e))
    side_y1 = faults_m6.side(w, p, y1)[:2]
    legflows.cancel_leg(w, p, y1)
    sts = legflows.statuses(w, p)
    check(legflows.find_slot(sts[mname], legflows.leg_bdev(w, p, y1)) is None,
          '(a) Y1 still a slot after its cancel')
    check(seen['md3'] <= {'healthy'}, '(a) md3 was %s during the cancelled replace' % seen['md3'])
    check(legflows.side_gone(w, *side_y1), '(a) Y1\'s side %s left on %s' % (side_y1[1],
                                                                            side_y1[0]))
    r.set_rate(p, 0)
    legflows.converge(w, what='(a) rate 0')
    sc = legflows.scrub(w, p, c.md)
    check(sc.get('mismatches') == 0, '(a) scrub after the cancel: %s' % sc)
    end(c, 'a', extra={'remove_refused': lrpc.err_text(e), 'scrub': sc})


def _mdr_b(c):
    w, r, p = c.w, c.r, c.p
    md1, md2, md3 = c.leg('md1'), c.leg('md2'), c.leg('md3')
    d3, side3 = faults_m6.side(w, p, md3)[:2]
    state = {}

    def during(sts):
        # called while the new leg fills: metadata writes into the copy (the AllocWriter's
        # burst), and the copy's source cut at the first region's end
        if 'aw' not in state:
            state['aw'] = True
            md_writes(c, AW_FILL, '(b) the copy')
        if 'drop' in state:
            return
        for x in (sts.get(c.mirror(c.md)) or {}).get('legs') or ():
            if x.get('state') == 'filling' and int((x.get('fill') or {}).get('done') or 0) >= 1:
                state['drop'] = faults_m6.drop_dn(w, 'dn1')
                return
    others = [d for d in w.dn_names() if d != d3]
    y2, fr = legflows.replace_leg(w, p, md3, 'dn4', rate=MD_RATE, during=during, survivor=md2,
                                  dns=others, exact=False)
    c.aw.pause()
    check('drop' in state, '(b) dn1 was not cut during the copy')
    s1 = slot_now(c, md1)
    reason = (s1.get('failure') or {}).get('reason')
    check(reason == 'deadline', '(b) md1 (the copy\'s source) out for %s, want deadline'
          % reason)
    raw = oracle.read_side(w, d3, side3, 0, 2)
    pk = oracle.sbdecode.pick(raw)
    own = pk.sb.own_slot() if pk.sb is not None else None
    check(own is not None and pk.sb.state(own) == oracle.sbdecode.REMOVED,
          '(b) md3\'s own superblock does not mark it removed: %s' % pk.describe())
    faults_m6.restore(w)
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [md1, c.leg('d01')]),
                            legflows.FILL_UNCAPPED_S, '(b) md1 and d01 back after the cut')
    check(legflows.side_gone(w, d3, side3), '(b) md3\'s side left on %s' % d3)
    check(fr['copied'] >= 4, '(b) Y2 copied %d regions, want at least 4' % fr['copied'])
    members = sorted(names.hex16(x.id) for x in model.member_legs(c.md))
    check(members == sorted(names.hex16(x.id) for x in (md1, md2, y2)),
          '(b) metadata members %s' % members)
    c.L['y2'] = y2
    end(c, 'b', fills=[fr], extra={'md1_reason': reason})


def _new_alone(c, phase, specs):
    """md_leg_replace (c), data_leg_replace (f): per (group, the legs to fail, the new leg) of
    specs, the group's other legs failed and held, so that the new leg is its only healthy one; an
    unclean restart of the primary (the new leg the resync source, the store's dirty load reading
    the metadata from it alone; its metadata image checked by bsinspect between the kill and the
    promotion); then the failed legs re-added by compare. The AllocWriter does not run (no fault
    here waits for a metadata write)."""
    w, r, p = c.w, c.r, c.p
    md_new = None
    for group, fail_names, new in specs:
        for n in fail_names:
            legflows.fail_leg(w, p, c.leg(n), 'rpc', hold=True)
        if group.kind == model.META:
            md_new = new
    c.aw.pause()                            # kept paused: no write across the takeover
    path = os.path.join(w.dir, 'md-%s.img' % phase)

    def inspect():
        lin.md_image(w, p, md_new, path)
        return lin.bsinspect(path, [names.volume_lvol(v.id) for v in p.volumes])
    to = takeover(c, inspect_fn=inspect if md_new is not None else None)
    c.gates0 = legflows.gate_counters(w, p)
    extra = {'term': to['term'], 'takeover_s': to['s'], 'inspect_s': to['inspect_s'],
             'lease_wait_s': to['lease_wait_s']}
    if md_new is not None:
        res = to['inspect']
        probs = lin.bsinspect_problems(res)
        check(not probs, '(%s) bsinspect of the new leg\'s metadata: %s' % (phase,
                                                                           '; '.join(probs)))
        extra['bsinspect'] = {k: (v.get('rc') if isinstance(v, dict) else v)
                              for k, v in res.items() if k in ('super', 'md0')}
    fws = []
    for group, fail_names, new in specs:
        fws.append(legflows.FillWatch(w, p, group, [c.leg(n) for n in fail_names],
                                      survivor=new))
    lgs = [c.leg(n) for _g, names_, _n in specs for n in names_]
    for lg in lgs:
        r.hold_leg(p, lg, False)
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, lgs),
                            legflows.FILL_UNCAPPED_S + 60.0, '(%s) compare re-adds' % phase,
                            poll=lambda sts: [x.poll(sts) for x in fws])
    frs = [x.done() for x in fws]
    for fr in frs:
        check(fr['mode'] == 'compare', '(%s) %s filled by %s' % (phase, fr['new'], fr['mode']))
    end(c, phase, fills=frs, known=compared_known(c, frs), extra=extra)


def md_leg_replace(w):
    """A metadata leg replaced."""
    c = setup(w)
    _mdr_a(c)
    begin(c, 'b')
    _mdr_b(c)
    begin(c, 'c', outage=True)
    _new_alone(c, 'c', [(c.md, ('md1', 'md2'), c.leg('y2')),
                        (c.d0, ('d01', 'd02'), c.leg('d03'))])
    return done(c, 'md_leg_replace')


# -- data_leg_replace ------------------------------------------------------------------------------

def _dlr_abcd(c):
    w, r, p = c.w, c.r, c.p
    d01, d03 = c.leg('d01'), c.leg('d03')
    mname = c.mirror(c.d0)
    pc = c.pc
    # (a) Y held, attached; an add at 3 legs refused
    y, seed = legflows.new_leg_side(w, p, c.d0, 'dn4', replaces=d03, hold=True)
    legflows.converge(w, what='(a) Y attached, held')
    try:
        flows.clients(w)(pc).dnv_mirror_add_leg(mname, legflows.leg_bdev(w, p, y), wipe=True)
        raise TestFail('(a) an add of a 4th leg was accepted')
    except lrpc.RpcError as e:
        check(lrpc.is_errno(e, errno.ENOSPC), '(a) an add at 3 legs: %s, want -ENOSPC'
              % lrpc.err_text(e))
        enospc = lrpc.err_text(e)
    r.set_rate(p, DATA_RATE)
    legflows.converge(w, what='(a) rate')
    for n in ('md1', 'md2', 'md3'):
        faults_m6.set_delay(w, p, c.leg(n), write_us=p40_hold_us(p))
    mem = member_of(c, c.d0)                # read before the held write: no RPC delays it
    f3_0 = flows.store_state(w, p)
    hc = w.client('host', actor=lrpc.TEST)
    # a cluster of v4 past the AllocWriter's (it writes clusters 0 to 47), which its verify
    # then checks as written by another: the allocation takes the store's lowest free
    # cluster, the first of the hole
    vc40, seed40 = c.e4.blocks // CPB - 1, checker.SEEDS.one()
    io_id = checker.io_async(hc, c.e4.spdk_bdev, 'write', vc40 * CPB, 1, seed40)
    c.aw.other(vc40, 0, seed40)
    t_write = time.monotonic()
    time.sleep(0.5)
    pending = checker.io_poll(hc, io_id) is None
    f3_1 = flows.store_state(w, p)
    t_f3_1 = time.monotonic()
    new = flows.new_clusters(f3_0.ranges, f3_1.ranges)
    check(pending, '(a) the held write completed within 0.5 s (no hold)')
    check(len(new) == 1, '(a) F3 lists %s new clusters during the held allocation, want '
          'one (c*)' % new)
    c_star = new[0]
    # (a): no other used cluster in c*'s region before the write, else the answer holds that region
    # without c* and the check below proves nothing
    k_star, held = region_held(f3_0.ranges, mem.offset, mem.size, c_star, p.cluster_size,
                               p.region_size)
    check(k_star is not None and not held, 'set-up: (a) c* (cluster %d) lies in region %s '
          'of %s, which held a used cluster before the write (F3 %s)'
          % (c_star, k_star, mem.bdev, f3_0.ranges))
    st = {'t_answer': None, 't_write_done': None, 'killed': None, 'token1': None}
    fw1 = legflows.FillWatch(w, p, c.d0, y, survivor=d01)
    mark_a = w.agent_mark(pc)

    def poll1(sts):
        fw1.poll(sts)
        if st['t_write_done'] is None and checker.io_poll(hc, io_id) is not None:
            st['t_write_done'] = time.monotonic()
        if st['t_answer'] is None:
            # the primary's agent's data-bitmap answers to the replace (its log)
            ans = legflows.answers_of(w.agent_records(pc, mark_a), mname)
            if ans:
                st['t_answer'] = ans[0]['mono']
                st['token1'] = ans[0]['token']
                st['answer1'] = ans[0]
        if (st['t_answer'] is not None or st['t_write_done'] is not None) and \
                not st.get('undelayed'):
            for n in ('md1', 'md2', 'md3'):
                faults_m6.set_delay(w, p, c.leg(n), write_us=0)
            st['undelayed'] = time.monotonic()
        s, _st = legflows.slot_of(w, p, y, sts)
        if st['killed'] is None and s and s.get('state') == 'filling' and \
                int((s.get('fill') or {}).get('done') or 0) >= 2:
            st['killed'] = faults_m6.kill_dn(w, 'dn4')
            r.hold_leg(p, y)        # no replace again while dn4 is down
    r.hold_leg(p, y, False)
    allow4 = fence_errors(dn_hex(c, 'dn4'))
    legflows.converge_until(
        w, p, lambda _r, sts: st['killed'] is not None and
        legflows.slot_of(w, p, y, sts)[0] is None,
        legflows.fill_timeout(32, DATA_RATE) + 60.0, '(a, b) the first replace, dn4 killed at '
        'its 2nd region', allow=allow4, poll=poll1)
    fw1.close()                             # its fill failed: no result, no more readings
    hc.close()
    a1 = st.get('answer1') or {}
    check(c_star_region_in(c, c_star, a1, t_f3_1), '(a) c* (cluster %d) not in the '
          'answer %s (the answer before F3 listed it at %s)' % (c_star, a1, round(t_f3_1, 3)))
    check(slot_now(c, d03).get('state') == 'healthy', '(b) d03 %s after Y failed'
          % slot_now(c, d03).get('state'))
    sharp = st['t_answer'] is not None and (st['t_write_done'] is None
                                           or st['t_answer'] < st['t_write_done'])
    out_a = {'enospc': enospc, 'c_star': c_star, 'c_star_region': k_star,
             'pending_at_0_5s': pending, 'sharp': sharp,
             'answer': {k: a1.get(k) for k in ('token', 'regions', 'region_count', 'how')},
             'held_s': round((st['t_write_done'] or 0) - t_write, 3)}
    # (b) dn4 back after 5 s; the replace again with a new token; (c) discards meanwhile
    left = st['killed'] + DN_BACK_S - time.monotonic()
    if left > 0:
        time.sleep(left)
    faults_m6.restart_dn(w, 'dn4')
    md_writes(c, c.aw.left(), '(d) the skip')   # the rest of its budget: region 15 stays empty
    fw2 = legflows.FillWatch(w, p, c.d0, y, survivor=d01)
    r.hold_leg(p, y, False)
    io3 = c.io3
    disc = {}

    def poll2(sts):
        fw2.poll(sts)
        s, _st = legflows.slot_of(w, p, y, sts)
        if 'done' in disc or not s or s.get('state') != 'filling':
            return
        f = s.get('fill') or {}
        if int(f.get('done') or 0) >= 1 and int(f.get('done') or 0) < int(f.get('total') or 0) - 2:
            disc['alloc0'] = _alloc_of(c, c.e3)
            res = io3.discard(24 * CPB, 4 * CPB)
            check(res['ok'], '(c) discard of v3 clusters 24-27: %s' % res)
            disc['alloc1'] = _alloc_of(c, c.e3)
            for k in (24, 25):
                wr = io3.write(k * CPB + V3_BLOCK, 1)
                check(wr['ok'], '(c) v3 cluster %d rewritten: %s' % (k, wr))
                c.seeds3[k] = wr['seed']
            disc['alloc2'] = _alloc_of(c, c.e3)
            disc['done'] = time.monotonic()
    u0 = (legflows.quiet(w, pc).get_mirror(mname).get('counters') or {}).get('unmaps') or 0
    legflows.converge_until(w, p, legflows.group_settled(w, p, c.d0),
                            legflows.fill_timeout(32, DATA_RATE) + 90.0, '(b, c, d) the replace '
                            'again', poll=poll2)
    fr2 = fw2.done()
    r.set_rate(p, 0)
    legflows.converge(w, what='rate 0')
    check('done' in disc, '(c) no discard during the copy')
    check((disc['alloc0'], disc['alloc1'], disc['alloc2']) == (V3_MIB, V3_MIB - 4, V3_MIB - 2),
          '(c) v3 allocated clusters %s, want 32 -> 28 -> 30' % (
              (disc['alloc0'], disc['alloc1'], disc['alloc2']),))
    u1 = (legflows.quiet(w, pc).get_mirror(mname).get('counters') or {}).get('unmaps') or 0
    check(u1 > u0, '(c) the data mirror\'s unmaps %s -> %s' % (u0, u1))
    for k in (26, 27):
        z = io3.zeros(k * CPB, CPB)
        check(z is None, '(c) v3 cluster %d (discarded) reads data at block %s' % (k, z))
    for k in (24, 25):
        got = flows.read_back(io3, k * CPB + V3_BLOCK, 1)
        check(got == [c.seeds3[k]], '(c) v3 cluster %d reads %s, want %d' % (k, got, c.seeds3[k]))
    check(fr2['token'] is not None and fr2['token'] != st['token1'],
          '(b) the second replace\'s token %s, the first\'s %s' % (fr2['token'], st['token1']))
    check(fr2['mode'] == 'copy', '(b) the second fill: %s' % fr2['mode'])
    ctl = controls_for(c, c.d0, fr2, y, seed, prefer=(15, 20))
    c.L['y'] = y
    end(c, 'abcd', fills=[fr2], known={c.d0.id: answered_regions(fr2)}, controls=ctl,
        extra={'a': out_a, 'c': {k: v for k, v in disc.items() if k != 'done'},
               'unmaps': [u0, u1]})


def region_held(ranges, offset, size, cluster, cluster_size, region_size):
    """(the region of the concat member at [offset, offset + size) that holds store cluster
    `cluster`, or None; True if F3's ranges held a used cluster in that region). Pure."""
    b = int(cluster) * cluster_size
    if not offset <= b < offset + size:
        return None, False
    k = (b - offset) // region_size
    return k, k in flows.bitmap.member_regions(ranges, offset, size, cluster_size, region_size)


def c_star_region_in(c, c_star, answer, t_listed):
    """True if store cluster c_star's region of the data mirror is in the answer: the CN agent's
    responder answers from the store's used clusters (F3) read at the answer, and F3 listed
    c_star from t_listed on (nothing frees a cluster in the phase), so an answer from then on
    holds its region (its region count, from the agent's record, is not empty)."""
    return bool(answer) and answer.get('mono') is not None and \
        answer['mono'] >= t_listed and int(answer.get('regions') or 0) > 0


def _dlr_e(c):
    """(e) a replacement side holding another array's valid superblock (the head of a side
    reused from an earlier mirror): the agent's replace passes wipe (mirror DESIGN_ISSUES 22),
    so the mirror zeroes both superblock slots, the copy fills the leg and d02 goes; the side's
    superblock then names this mirror's array."""
    w, r, p = c.w, c.r, c.p
    d01, d02 = c.leg('d01'), c.leg('d02')
    mname = c.mirror(c.d0)
    array = str((legflows.quiet(w, c.pc).get_mirror(mname) or {}).get('uuid') or '').lower()
    mark_e = w.agent_mark(c.pc)
    y3, seed = legflows.new_leg_side(w, p, c.d0, 'dn4', replaces=d02, stale=True)
    pk0 = oracle.side_slots(w, p, y3)
    check(pk0 is not None and pk0.sb is not None, 'set-up: (e) no superblock planted on Y3\'s '
          'side: %s' % (pk0.describe() if pk0 is not None else None))
    check(array and pk0.sb.array_uuid != array, 'set-up: (e) the planted superblock names %s, '
          'the mirror\'s array %s' % (pk0.sb.array_uuid, array))
    fw = legflows.FillWatch(w, p, c.d0, y3, survivor=d01)
    legflows.converge_until(w, p, legflows.group_settled(w, p, c.d0),
                            legflows.FILL_UNCAPPED_S + 90.0, '(e) the replace onto a side '
                            'holding a superblock', poll=fw.poll)
    fr = fw.done()
    check(fr['mode'] == 'copy', '(e) the fill: %s' % fr['mode'])
    check(d02 not in r.group(p, c.d0.id).legs, '(e) d02 still in the record after the replace')
    # the reading that settled the group dropped d02 from the record: one converge more, whose
    # request no longer names d02, so that the primary detaches d02's controller (and its DN
    # drops its side) before the phase's check of the nodes against the record
    legflows.converge(w, what='(e) d02 left the record')
    st = legflows.quiet(w, c.pc).get_mirror(mname) or {}
    left = legflows.find_slot(st, None, d02.uuid) if d02.uuid else None
    check(left is None, '(e) d02 still a slot of %s after the replace: %s' % (mname, left))
    check(slot_now(c, y3).get('state') == 'healthy', '(e) Y3 %s' % slot_now(c, y3).get('state'))
    pk1 = oracle.side_slots(w, p, y3)
    check(pk1 is not None and pk1.sb is not None and pk1.sb.array_uuid == array,
          '(e) Y3\'s superblock after the replace: %s, want array %s'
          % (pk1.describe() if pk1 is not None else None, array))
    evs = [e for e in faults.agent_events(w, c.pc, mark_e, sp=p.id)
           if e['event'] == 'leg_replace' and e.get('leg') == names.hex16(y3.id)]
    check(evs and all(e.get('wipe') is True for e in evs), '(e) the agent\'s replace events of '
          'Y3: %s, want one or more with wipe' % evs)
    c.L['y3'] = y3
    ctl = controls_for(c, c.d0, fr, y3, seed)
    end(c, 'e', fills=[fr], controls=ctl,
        extra={'stale_array': pk0.sb.array_uuid, 'stale_term': pk0.sb.term,
               'array_after': pk1.sb.array_uuid, 'replace_events': len(evs)})


def data_leg_replace(w):
    """A data leg replaced."""
    c = setup(w, wraps={'md1': 'delay', 'md2': 'delay', 'md3': 'delay'},
              aw_max=AW_MAX_REPLACE)
    _dlr_abcd(c)
    begin(c, 'e')
    _dlr_e(c)
    begin(c, 'f', outage=True)
    _new_alone(c, 'f', [(c.d0, ('d01', 'y3'), c.leg('y'))])
    return done(c, 'data_leg_replace')


# -- leg_repair ------------------------------------------------------------------------------------

def leg_repair(w):
    """A repair at 3 legs, both kinds of mirror: dn3 dead; a new leg of each mirror on
    dn4; the agent removes the dead leg first, then adds (an add at 3 legs is -ENOSPC); both
    fills at once."""
    c = setup(w)
    r, p = c.r, c.p
    md3, d03 = c.leg('md3'), c.leg('d03')
    side_md3 = faults_m6.side(w, p, md3)[:2]
    faults_m6.kill_dn(w, 'dn3')
    for lg in (md3, d03):
        legflows.wait_slot(w, p, lg, ('out',), 20.0, 'dn3 killed')
    ym, sm = legflows.new_leg_side(w, p, c.md, 'dn4', hold=True)
    yd, sd = legflows.new_leg_side(w, p, c.d0, 'dn4', hold=True)
    allow3 = fence_errors(dn_hex(c, 'dn3'))
    legflows.converge(w, allow=allow3, what='new legs attached, held')
    try:
        flows.clients(w)(c.pc).dnv_mirror_add_leg(c.mirror(c.d0), legflows.leg_bdev(w, p, yd),
                                                  wipe=True)
        raise TestFail('an add of a 4th leg was accepted')
    except lrpc.RpcError as e:
        check(lrpc.is_errno(e, errno.ENOSPC), 'an add at 3 legs: %s' % lrpc.err_text(e))
        enospc = lrpc.err_text(e)
    r.set_rate(p, DATA_RATE)                # both fills long enough to be seen together
    legflows.converge(w, allow=allow3, what='rate')
    fws = [legflows.FillWatch(w, p, c.md, ym, survivor=c.leg('md1')),
           legflows.FillWatch(w, p, c.d0, yd, survivor=c.leg('d01'))]
    r.leave_leg(p, md3)
    r.leave_leg(p, d03)
    r.hold_leg(p, ym, False)
    r.hold_leg(p, yd, False)
    both = {'overlap': False}

    def poll(sts):
        for x in fws:
            x.poll(sts)
        f = [legflows.slot_of(w, p, x, sts)[0] for x in (ym, yd)]
        if all(s and s.get('state') == 'filling' for s in f):
            both['overlap'] = True
        if any(s and s.get('state') == 'filling' for s in f) and 'aw' not in both:
            both['aw'] = True               # metadata writes into the metadata fill
            md_writes(c, AW_FILL, 'repair')
    legflows.converge_until(w, p, lambda rec, sts: legflows.group_settled(w, p, c.md)(rec, sts)
                            and legflows.group_settled(w, p, c.d0)(rec, sts),
                            legflows.fill_timeout(32, DATA_RATE) + 60.0,
                            'repair of dn3\'s legs onto dn4', allow=allow3, poll=poll)
    frs = [x.done() for x in fws]
    r.set_rate(p, 0)
    legflows.converge(w, allow=allow3, what='rate 0')
    check(both['overlap'], 'the two fills did not run at the same time')
    for g in (c.md, c.d0):
        m = c.mirror(g)
        rm = [x['seq'] for x in rpc_answers(w, c.pc, 0, 'dnv_mirror_remove_leg')
              if (x.get('params') or {}).get('name') == m and x.get('actor') == lrpc.AGENT
              and not x.get('error')]
        ad = [x['seq'] for x in rpc_answers(w, c.pc, 0, 'dnv_mirror_add_leg')
              if (x.get('params') or {}).get('name') == m and x.get('actor') == lrpc.AGENT
              and not x.get('error')]
        check(rm and ad and max(rm) < min(ad), '%s: the agent did not remove the dead leg '
              'before it added (removes %s, adds %s)' % (m, rm, ad))
    faults_m6.restart_dn(w, 'dn3', converge=False)
    legflows.converge(w, what='dn3 back: its old sides dropped')
    st3 = lstatus.lvstores(legflows.quiet(w, 'dn3'))
    own = names.dn_store(r.cluster, r.dn('dn3').id)
    check(st3[own]['free_clusters'] == st3[own]['total_data_clusters'],
          'dn3\'s store %s of %s clusters free after its sides were dropped'
          % (st3[own]['free_clusters'], st3[own]['total_data_clusters']))
    check(legflows.side_gone(w, *side_md3), 'md3\'s side left on dn3')
    ctl = controls_for(c, c.d0, frs[1], yd, sd)
    end(c, 'repair', fills=frs, known={c.d0.id: answered_regions(frs[1])}, controls=ctl,
        extra={'enospc': enospc})
    return done(c, 'leg_repair')


# -- leg_repair_restart ----------------------------------------------------------------------------

def _removed_first(c, pairs):
    """leg_repair_restart: after the primary's one pass, each old leg in no slot of its mirror
    and its own superblock copy marking it removed (dnv_mirror_get and
    dnv_mirror_read_superblock on the primary), each new leg in no slot, and the record still
    holding the old legs. {old leg (hex): the term and generation of its own copy}."""
    w, r, p = c.w, c.r, c.p
    cl = legflows.quiet(w, c.pc)
    out = {}
    for g, old, new in pairs:
        m = c.mirror(g)
        ob, nb = legflows.leg_bdev(w, p, old), legflows.leg_bdev(w, p, new)

        def held(st, bdev, uuid=None):
            s = legflows.find_slot(st, bdev, uuid)
            return s is not None and s.get('state') != 'empty'

        def gone(m=m, old=old, ob=ob):
            st = cl.get_mirror(m) or {}
            return st if st and not held(st, ob, old.uuid) else None
        st = common.wait_until(gone, REMOVED_SLOT_S, 0.2, '%s: leg %s in no slot after its '
                               'remove' % (m, names.hex16(old.id)))
        check(not held(st, nb), '%s: the new leg %s holds a slot before its add: %s'
              % (m, names.hex16(new.id), legflows.describe(st)))
        ans = oracle.sbdecode.read_superblock(cl, ob)
        sb, why = oracle.sbdecode.pick_answer(ans)
        check(sb is not None and sb.get('own_state') == 'removed', '%s: the old leg %s\'s own '
              'superblock does not mark it removed: %s' % (m, names.hex16(old.id),
                                                          why or {k: sb.get(k) for k in (
                                                              'own_slot', 'own_state', 'term',
                                                              'generation')}))
        check(any(x.id == old.id for x in r.group(p, g.id).legs), '%s: the record no longer '
              'holds the old leg %s' % (m, names.hex16(old.id)))
        out[names.hex16(old.id)] = {'term': sb['term'], 'generation': sb['generation']}
    return out


def leg_repair_restart(w):
    """A takeover between the remove and the add of a repair at 3 legs, both kinds of mirror:
    the old leg out on a live DN, removed from its mirror by the agent's one pass (its own copy
    marks it removed) while the record still names it, a member, the repair's bad leg; the new
    primary's start refused it by name (ENOENT) and started again without it, no error row, the
    term served; then the adds and both fills, and the raw compare."""
    c = setup(w)
    r, p = c.r, c.p
    olds = [(c.md, c.leg('md3')), (c.d0, c.leg('d03'))]
    for _g, old in olds:
        legflows.fail_leg(w, p, old, 'rpc', hold=True)
    news = [legflows.new_leg_side(w, p, g, 'dn4', hold=True) for g, _old in olds]
    for _g, old in olds:
        r.leave_leg(p, old)                 # the record's repair: the bad leg, a member
    legflows.converge(w, what='new legs attached, held')
    # one pass of the primary with the new legs released: at three legs the agent removes
    # each old leg first and leaves the add to its next pass
    for lg, _seed in news:
        r.hold_leg(p, lg, False)
    goagents.sync_cntlr(w, p, r.primary(p))
    for lg, _seed in news:
        r.hold_leg(p, lg)
    pairs = [(g, old, lg) for (g, old), (lg, _seed) in zip(olds, news)]
    removed = _removed_first(c, pairs)
    # the primary's machine killed and the same cntlr promoted: its start is given every
    # attached leg, the old one too
    begin(c, 'restart', outage=True)
    to = takeover(c)
    c.gates0 = legflows.gate_counters(w, p)
    recs = rpc_answers(w, c.pc, 0, 'dnv_mirror_start')
    starts = {}
    for g, old, _new in pairs:
        m = c.mirror(g)
        got = term_starts(recs, m, to['term'])
        probs = restart_start_problems(got, legflows.leg_bdev(w, p, old))
        check(not probs, 'the takeover\'s starts of %s: %s' % (m, '; '.join(probs)))
        starts[m[-24:]] = [(len(legs), code) for legs, code, _msg in got]
    (ym, _sm), (yd, sd) = news
    r.set_rate(p, DATA_RATE)                # both fills long enough to be watched
    legflows.converge(w, what='rate')
    fws = [legflows.FillWatch(w, p, c.md, ym, survivor=c.leg('md1')),
           legflows.FillWatch(w, p, c.d0, yd, survivor=c.leg('d01'))]
    for lg in (ym, yd):
        r.hold_leg(p, lg, False)
    state = {}

    def poll(sts):
        for x in fws:
            x.poll(sts)
        f = [legflows.slot_of(w, p, x, sts)[0] for x in (ym, yd)]
        if any(s and s.get('state') == 'filling' for s in f) and 'aw' not in state:
            state['aw'] = True              # metadata writes into the metadata fill
            md_writes(c, AW_FILL, 'restart')
    legflows.converge_until(w, p, lambda rec, sts: legflows.group_settled(w, p, c.md)(rec, sts)
                            and legflows.group_settled(w, p, c.d0)(rec, sts),
                            legflows.fill_timeout(32, DATA_RATE) + 60.0,
                            'the adds and fills after the takeover', poll=poll)
    frs = [x.done() for x in fws]
    r.set_rate(p, 0)
    legflows.converge(w, what='rate 0')
    ctl = controls_for(c, c.d0, frs[1], yd, sd)
    end(c, 'restart', fills=frs, known={c.d0.id: answered_regions(frs[1])}, controls=ctl,
        extra={'term': to['term'], 'takeover_s': to['s'], 'lease_wait_s': to['lease_wait_s'],
               'removed': removed, 'starts': starts})
    return done(c, 'leg_repair_restart')


# -- scrub -----------------------------------------------------------------------------------------

def _scrub_a(c):
    w, p = c.w, c.p
    sm = legflows.scrub(w, p, c.md)
    sd = legflows.scrub(w, p, c.d0)
    st = flows.store_state(w, p)
    cl = flows.clients(w)(c.pc)
    lay = flows.bitmap.concat_layout(cl.get_concat(flows.concat_name(w, p, c.pc)))
    mem = next(m for m in lay if m.bdev == c.mirror(c.d0))
    regs = flows.bitmap.member_regions(st.ranges, mem.offset, mem.size, p.cluster_size,
                                       p.region_size)
    check(sm.get('mismatches') == 0 and sm.get('total') == 4, '(a) metadata scrub %s' % sm)
    check(sd.get('mismatches') == 0 and sd.get('total') == len(regs) < 32,
          '(a) data scrub %s, the regions of F3 %d' % (sd, len(regs)))
    end(c, 'a', extra={'md': sm, 'd0': sd})


CORRUPT_OFFSET, CORRUPT_VALUE = 100, 255


def _corrupt(c, phase, group, leg_name, lba, io, stray=True):
    """(b), (c): one write made to differ on one leg by the error bdev's corrupt_data, found by
    the raw compare and the scrub, repaired from the other legs. SPDK v26.09's error bdev
    writes the corrupted copy to byte 0 of the side it wraps (oracle.stray_problems): the leg
    misses that write (its blocks keep their old bytes) and its superblock slot A gets the
    copy; checked right after the write (stray: the copy's bytes are the host's block with one
    byte flipped, known for a host write; a metadata write's are not). After the repair every
    leg holds the other legs' copy of the cluster (not the corrupted leg's)."""
    w, p = c.w, c.p
    leg = c.leg(leg_name)
    faults_m6.inject(w, p, leg, 'write', 'corrupt_data', 1, corrupt_offset=CORRUPT_OFFSET,
                     corrupt_value=CORRUPT_VALUE)
    res = io.write(lba, 1)
    check(res['ok'], '(%s) the write: %s' % (phase, res))
    oracle.quiesce(w, p)
    dname, alias, _lg = faults_m6.side(w, p, leg)
    raw = oracle.read_side(w, dname, alias, 0, 2)
    st = legflows.quiet(w, c.pc).get_mirror(c.mirror(group)) or {}
    want_key = (int(st.get('term') or 0), int(st.get('durable_generation') or 0))
    expect = oracle.corrupted_copy(loads.pattern_block(lba, res['seed']), CORRUPT_OFFSET,
                                   CORRUPT_VALUE) if stray else None
    probs = oracle.stray_problems(raw, want_key, expect)
    check(not probs, '(%s) %s\'s superblock slots after the corrupted write: %s'
          % (phase, leg_name, '; '.join(probs)))
    slots = oracle.sbdecode.pick(raw).describe()
    cmp1 = oracle.compare_legs(w, p, group, mismatches_ok=True)
    mm = cmp1['mismatches']
    check(len(mm) == 1 and mm[0]['differing'] == [names.hex16(leg.id)],
          '(%s) the compare after the corrupted write: %s, want one cluster on %s only'
          % (phase, mm, leg_name))
    R, k = mm[0]['region'], mm[0]['cluster']
    good = {v for x, v in mm[0]['digests'].items() if x != names.hex16(leg.id)}
    check(len(good) == 1, '(%s) the other legs differ in cluster %d: %s' % (phase, k, good))
    sc = legflows.scrub(w, p, group)
    check(sc.get('mismatches') == 1 and sc.get('regions') == [R],
          '(%s) scrub %s, want one mismatch in region %d' % (phase, sc, R))
    cmp2 = oracle.compare_legs(w, p, group, mismatches_ok=True)
    check(cmp2['mismatches'] == mm, '(%s) the scrub changed the legs: %s' % (phase,
                                                                           cmp2['mismatches']))
    rep = legflows.scrub(w, p, group, 'repair', regions=[R])
    cmp3 = oracle.compare_legs(w, p, group, known_regions=[R], keep=[k])
    after = set(cmp3['digests'][k].values())
    check(after == good, '(%s) cluster %d after the repair: %s on the legs, the other legs\' '
          'copy was %s (the repair\'s source must be a leg that missed nothing)'
          % (phase, k, sorted(after), sorted(good)))
    sc2 = legflows.scrub(w, p, group)
    check(sc2.get('mismatches') == 0, '(%s) scrub after the repair: %s' % (phase, sc2))
    out = {k_: v for k_, v in mm[0].items() if k_ != 'digests'}
    return {'region': R, 'mismatch': out, 'scrub': sc, 'repair': rep, 'after': sc2,
            'compare_s': cmp3['seconds'], 'seed': res['seed'], 'slots': slots,
            'stray_checked': expect is not None}


def slot0(c, group, leg_name, what):
    """Set-up: leg_name is group's slot 0, the scrub repair's source (the lowest healthy slot);
    its slots."""
    slots = {x['bdev']: x['slot'] for x in legflows.statuses(c.w, c.p)[c.mirror(group)]['legs']
             if x.get('bdev')}
    check(slots.get(legflows.leg_bdev(c.w, c.p, c.leg(leg_name))) == 0,
          'set-up: %s is not slot 0 of the %s mirror (the repair source): %s'
          % (leg_name, what, slots))
    return slots


def scrub(w):
    """Scrubs: clean, a corrupted data copy, a corrupted metadata copy, a read error."""
    c = setup(w, wraps={'md2': 'error', 'd02': 'error'})
    p = c.p
    slot0(c, c.d0, 'd01', 'data')
    slot0(c, c.md, 'md1', 'metadata')
    c.ld.stop()
    begin(c, 'a')
    _scrub_a(c)
    # (b) loads stopped: the injection hits the targeted write
    b = _corrupt(c, 'b', c.d0, 'd02', 0 * CPB + V3_BLOCK, c.io3)
    for _ in range(5):
        got = flows.read_back(c.io3, V3_BLOCK, 1)
        check(got == [b['seed']], '(b) v3 reads %s after the repair, want %d' % (got, b['seed']))
    c.out['b'] = b
    # (c) a metadata page: one write into a fresh cluster of v4; its allocation's metadata
    # write is the one md2 misses (its bytes are the store's: no stray bytes to expect)
    io4 = flows.HostIo(c.e4, sh=c.sh, journal=os.path.join(w.dir, 'v4-scrub.journal'))
    vc = c.aw.first + c.aw.used() + 1
    c.out['c'] = _corrupt(c, 'c', c.md, 'md2', vc * CPB + 3, io4, stray=False)
    c.aw.other(vc, 3, c.out['c']['seed'])  # its verify checks that cluster as another's
    # (d) a read error during a scrub, under the load; d02 held first: the scrub's request
    # goes in the primary's SyncupCntlr, and the agent's leg step re-adds an out leg in every
    # pass, so that without the hold d02 is back before the poll sees it out
    begin(c, 'd')
    r0 = (legflows.quiet(w, c.pc).get_mirror(c.mirror(c.d0)).get('counters') or {})
    c.r.hold_leg(p, c.leg('d02'))
    t = faults_m6.inject(w, p, c.leg('d02'), 'read', 'failure', 1)
    sd = legflows.scrub(w, p, c.d0)
    s = legflows.wait_slot(w, p, c.leg('d02'), ('out',), 20.0, '(d) the read error')
    reason = (s.get('failure') or {}).get('reason')
    check(reason == 'read_error', '(d) d02 out for %s, want read_error' % reason)
    check(sd.get('done') == sd.get('total') and sd.get('mismatches') == 0,
          '(d) the scrub with a read error: %s' % sd)
    r1 = (legflows.quiet(w, c.pc).get_mirror(c.mirror(c.d0)).get('counters') or {})
    fw = legflows.FillWatch(w, p, c.d0, c.leg('d02'), survivor=c.leg('d01'))
    c.r.hold_leg(p, c.leg('d02'), False)
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [c.leg('d02')]),
                            legflows.FILL_UNCAPPED_S, '(d) re-add of d02', poll=fw.poll)
    fr = fw.done()
    check(fr['mode'] == 'catchup', '(d) d02 filled by %s' % fr['mode'])
    end(c, 'd', fills=[fr], extra={'scrub': sd, 'reason': reason, 'fault_mono': t,
                                    'read_retries': [r0.get('read_retries'),
                                                     r1.get('read_retries')]})
    return done(c, 'scrub')


# -- md_forced_start, data_forced_start ------------------------------------------------------------

def _start_refused(c, T, legs_, term, group_name, force=None):
    """A test call of dnv_mirror_start on the primary (actor test); its error (TestFail if it
    started) and that nothing is registered after it."""
    w, p = c.w, c.p
    mname = c.mirror(T)
    cl = flows.clients(w)(c.pc)
    try:
        cl.dnv_mirror_start(mname, [legflows.leg_bdev(w, p, x) for x in legs_], term,
                            group_name, force=force)
    except lrpc.RpcError as e:
        check(cl.get_mirror(mname) is None, '%s registered after a refused start' % mname)
        return e
    try:
        cl.dnv_mirror_delete(mname)
    finally:
        raise TestFail('a start of %s from %s at term %d was not refused' % (
            mname, [names.hex16(x.id) for x in legs_], term))


def _guard_refuses(c, what, group, legs_):
    """The lab refuses a forced-start confirmation: its text."""
    try:
        legflows.confirm_forced_start(c.w, c.p, group, legs_)
    except model.RecordError as e:
        return str(e)
    raise TestFail('the lab confirmed a forced start (%s)' % what)


def _forced_a(c, T, A1, B1):
    w, r, p = c.w, c.r, c.p
    pool_group = names.lease_group(r.cluster, p.id)
    fo.set_level(w, p, 'no_redund')
    e1 = _start_refused(c, T, [A1], 1, pool_group)
    check(lrpc.is_errno(e1, errno.EAGAIN) and B1.uuid and
          B1.uuid.lower() in parse_missing(e1.message),
          '(a) a start from A1 alone: %s, want -EAGAIN naming B1 (%s)' % (lrpc.err_text(e1),
                                                                         B1.uuid))
    fo.set_level(w, p, 'readwrite')
    for m, st in legflows.statuses(w, p).items():
        check(not (st.get('resync') or {}).get('active'), '(a) %s started unclean after an '
              'orderly stop' % m)
    c.ld.start('a', alloc=AW_FAULT)         # writes into both mirrors while B1 is out
    legflows.fail_leg(w, p, B1, 'rpc', hold=True)
    wait_missed(c, B1, '(a)')               # the catch-up below has regions to copy
    loads_a = c.ld.check()                  # B1 misses what the loads wrote; checked here
    fo.set_level(w, p, 'no_redund')
    e2 = _start_refused(c, T, [B1], 1, pool_group)
    check(lrpc.is_errno(e2, errno.EAGAIN) and A1.uuid and
          A1.uuid.lower() in parse_missing(e2.message),
          '(a) a start from B1 alone: %s, want -EAGAIN naming A1 (%s)' % (lrpc.err_text(e2),
                                                                         A1.uuid))
    fo.set_level(w, p, 'readwrite')
    st = legflows.statuses(w, p)[c.mirror(T)]
    check(not (st.get('resync') or {}).get('active'), '(a) clean start with B1 out: resync')
    s = slot_now(c, B1)
    check(s.get('state') == 'out' and isinstance(s.get('missed_regions'), int),
          '(a) B1 after the clean start: %s (want out with its saved map)' % s)
    fw = legflows.FillWatch(w, p, T, B1, survivor=A1)
    r.hold_leg(p, B1, False)
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [B1]), legflows.FILL_UNCAPPED_S,
                            '(a) catch-up of B1 from its saved map', poll=fw.poll)
    fr = fw.done()
    check(fr['mode'] == 'catchup', '(a) B1 filled by %s, want catchup' % fr['mode'])
    end(c, 'a', fills=[fr], loads=False,
        extra={'refused': [lrpc.err_text(e1), lrpc.err_text(e2)],
               'loads_a': {k: loads_a.get(k) for k in ('spdk_verify', 'max_pause_ms')}})


def _forced_b(c, T, U, A1, B1):
    w, r, p = c.w, c.r, c.p
    pa = c.pc
    b1_refs = (slot_now(c, B1).get('uuid'), B1.uuid, legflows.leg_bdev(w, p, B1))
    lease0 = time.monotonic()
    legflows.fail_leg(w, p, B1, 'rpc', hold=True)
    r.set_rate(p, MD_RATE if T.kind == model.META else DATA_RATE)
    legflows.converge(w, what='(b) rate')
    C = legflows.repair_leg(w, p, B1, 'dn3', how='add_remove')
    c.L['C'] = C
    state = {}

    def poll(sts):
        # the AllocWriter does not run in (b): its single writes would time out across the
        # outage
        s, _st = legflows.slot_of(w, p, C, sts)
        if 'kill' not in state and s and s.get('state') == 'filling' and \
                int((s.get('fill') or {}).get('done') or 0) >= 1:
            state['kill'] = faults_m6.kill_dn(w, 'dn1')
    allow1 = fence_errors(dn_hex(c, 'dn1'))
    legflows.converge_until(w, p, lambda _r, _s: 'kill' in state,
                            legflows.fill_timeout(32, DATA_RATE) + 60.0, '(b) C at its first '
                            'region', poll=poll)
    t_kill = state['kill']
    # the primary's own fence watch deposes it once its lease is lost
    fo.watch(w, [pa], fo.no_stack(w, pa, p), bound=lease_loss_bound_s(p))
    t_deposed = time.monotonic()
    term2 = r.promote(p, pa)
    faults.event(w, 'promote', term=term2, node=pa, pool=p.name)
    mark = w.agent_mark(pa)
    mt = c.mirror(T)
    fr2 = goagents.fence_round(w, p)        # dn1 is down: not waited for
    faults.event(w, 'fence_confirmed', term=term2, legs=len(fr2.confirmed))

    def allow2(row):
        return allow1(row) or row['status'] == 'pending' or (
            row['object'] == mt and 'start refused' in row['text'])
    legflows.converge(w, allow=allow2, what='(b) term %d' % term2)
    # term 2 is not served (T cannot start): no listener optimized; every attach of a leg
    # after its DN's confirmation of term 2 (failover.attach_problems)
    recs2 = fo.agent_rpc_records(w, pa, mark)
    check(fo.first_optimized(recs2, [ss.nqn for ss in p.subsystems]) is None,
          '(b) a listener set optimized at term %d without T' % term2)
    ctrlrs = [names.leg_ctrlr(r.cluster, r.cn(pa).id, p.id, lg.id) for _s, _g, lg in r.legs(p)]
    probs = fo.attach_problems(fo.pool_attaches(recs2, ctrlrs), fo.confirms_by_port(w, p))
    check(not probs, '(b) term %d: %s' % (term2, '; '.join(probs)))
    sts = legflows.statuses(w, p)
    check(sts.get(mt) is None, '(b) %s started at term %d without A1' % (mt, term2))
    # the metadata mirror starts first: with T the data mirror, U (metadata) runs at term 2 on
    # its dn2 leg; with T the metadata mirror the converge starts nothing above it
    u_runs = (sts.get(c.mirror(U)) or {}).get('state') == 'running'
    check(u_runs == (U.kind == model.META), '(b) the other mirror %s at term %d'
          % ('runs' if u_runs else 'does not run', term2))
    starts = [x for x in rpc_answers(w, pa, mark, 'dnv_mirror_start')
              if (x.get('params') or {}).get('name') == mt]
    codes = [(x.get('error') or {}).get('code') for x in starts]
    check(len(starts) >= 2 and codes[0] == -errno.EIO and codes[-1] == -errno.EAGAIN,
          '(b) the starts of T at term %d: %s, want -EIO for C, then -EAGAIN naming A1'
          % (term2, codes))
    guards = {}
    tries = [('C joining', (T, [C])), ('B1 behind A1', (T, [B1]))]
    if u_runs:
        tries.insert(0, ('U running', (U, list(U.legs))))
    for what, args in tries:
        guards[what] = _guard_refuses(c, what, *args)
    check(r.pool(p).term == term2, '(b) a refused confirmation changed the term')
    pk = oracle.side_slots(w, p, B1)
    b_term = pk.sb.term if pk is not None and pk.sb is not None else 1
    e1 = _start_refused(c, T, [B1], b_term, P25_GROUP, force=True)
    check(lrpc.is_errno(e1, errno.ESTALE), '(b) a forced start at B1\'s own term %d: %s, '
          'want -ESTALE' % (b_term, lrpc.err_text(e1)))
    e2 = _start_refused(c, T, [C], 9, P25_GROUP, force=True)
    check(lrpc.is_errno(e2, errno.EIO), '(b) a forced start from C: %s, want -EIO'
          % lrpc.err_text(e2))
    faults_m6.restart_dn(w, 'dn1')
    # the guard's dry run (InspectGrp) reads the superblocks of the legs attached on the
    # primary; at readwrite the converge that attaches A1 would start T from it at term 2, so
    # A1 is attached at no_redund (legs, no mirror): the CNs first (dn1's legs pending until
    # it confirms term 2), the DNs (dn1 confirms), then the CNs again (A1 attached)
    fo.set_level(w, p, 'no_redund', allow_cn=allow1)
    fo.sync_cns(w, '(b) dn1 back: its legs attached at term %d, no mirror' % term2)
    mark3 = w.agent_mark(pa)
    term3 = legflows.confirm_forced_start(w, p, T, [A1, B1])
    r.set_level(p, 'readwrite')
    faults.event(w, 'level', level='readwrite', pool=p.name)
    r.hold_leg(p, B1, False)
    fr3 = goagents.fence_round(w, p)
    faults.event(w, 'fence_confirmed', term=term3, legs=len(fr3.confirmed))
    fw = legflows.FillWatch(w, p, T, C, survivor=A1)
    legflows.converge_until(w, p, legflows.group_settled(w, p, T),
                            legflows.fill_timeout(32, DATA_RATE) + 120.0,
                            '(b) forced start, C added, B1 removed', poll=fw.poll)
    fr = fw.done()
    # the fresh term's promotion by the leg operations' rule: the lease wait from the agent's
    # timeline and from the DNs' confirmations, every attach after its DN's confirmation
    lw3 = fo.promotion_checks(w, p, pa, mark3, mark3, term3, complete=False, expect='wait')
    r.set_rate(p, 0)
    legflows.converge(w, what='(b) rate 0')
    legflows.converge_until(w, p, legflows.group_settled(w, p, U), legflows.FILL_UNCAPPED_S,
                            '(b) the other mirror whole again')
    # the forced start answered (its record in the agent's log, the confirmation's dry run left
    # out; the mirror's forced flag and term below, from its status)
    forced = forced_start_answers(rpc_answers(w, pa, mark3, 'dnv_mirror_start'))
    check(forced and not forced[-1].get('error'), '(b) the forced start\'s answer: %s'
          % (forced[-1].get('error') if forced else 'no forced start'))
    st = legflows.statuses(w, p)[mt]
    check(st.get('forced') is True and st.get('term') == term3, '(b) %s: forced %s, term %s'
          % (mt, st.get('forced'), st.get('term')))
    members = sorted(names.hex16(x.id) for x in model.member_legs(T))
    check(members == sorted(names.hex16(x.id) for x in (A1, C)), '(b) members %s, want A1, C'
          % members)
    check(B1 not in T.legs, '(b) B1 still in the record')
    # "add, then remove" at 2 legs: C added (after its stale slot's remove), B1 removed
    # only after every add of C
    adds, rms = repair_order(rpc_answers(w, pa, mark3, 'dnv_mirror_add_leg')
                             + rpc_answers(w, pa, mark3, 'dnv_mirror_remove_leg'), mt,
                             legflows.leg_bdev(w, p, C), b1_refs)
    check(adds and rms and max(adds) < min(rms), '(b) the repair was not "add, then remove": '
          'the agent\'s adds of C at RPC seqs %s, its removes of B1 at %s' % (adds, rms))
    guards['T running'] = _guard_refuses(c, 'T running', T, [A1])     # the guard
    check(r.pool(p).term == term3, '(b) a refused confirmation changed the term')
    ctl = controls_for(c, T, fr, C, C.prefill_seed) if T.kind == model.DATA else None
    end(c, 'b', fills=[fr], known={T.id: answered_regions(fr)} if T.kind == model.DATA else None,
        controls=ctl, holds_may_rise=True,
        extra={'terms': [term2, term3], 'lease_lost_s': round(t_deposed - t_kill, 3),
               'lease_wait_s': lw3,
               'guards': guards, 'refused': [lrpc.err_text(e1), lrpc.err_text(e2)],
               'since_fail_s': round(t_kill - lease0, 3), 'order': {'adds': adds, 'removes': rms}})


def _forced_c(c, T):
    w, r, p = c.w, c.r, c.p
    C = c.leg('C')
    pa = c.pc
    legflows.fail_leg(w, p, C, 'rpc', hold=True)
    cname = names.leg_ctrlr(r.cluster, r.cn(pa).id, p.id, C.id)
    flows.clients(w)(pa).bdev_nvme_detach_controller(cname)
    common.wait_until(lambda: not slot_now(c, C).get('bdev'), 30.0, 0.2,
                      'C\'s slot closed after its controller\'s detach (REMOVE)')
    # a test fault made through the record: C's side unprovisioned, so that its DN deletes its
    # export while the rogue lineage is written into it (no worker of the product does this)
    r.set_provisioned(p, C, False)
    flows.sync_dns(w, ['dn3'], provision=False, what='(c) C\'s export deleted')
    rogue = faults_m6.rogue_lineage(w, p, C)
    # provisioned again from dn3's report (SideInfo.ready), then exported
    flows.sync_dns(w, ['dn3'], what='(c) C exported again')
    check(r.leg(p, C.id).side.provisioned, '(c) C\'s side is not reported ready again')
    mark = w.agent_mark(pa)
    # the rogue lineage's forced start left a forced-start record in C's superblock: the agent
    # holds C (a pending row with the reason LINEAGE_HELD, its typed held_leg_list) until a
    # person confirms its wipe, then removes it and adds it again with wipe
    r.hold_leg(p, C, False)

    def held_row(x):
        ids = x.get('ids') or ()
        return x.get('field') == 'leg_id_to_leg' and bool(ids) and ids[0] == C.id and \
            x.get('reason') == 'RES_REASON_LINEAGE_HELD'
    rows = legflows.converge(w, allow=held_row, what='(c) C held for a person')
    held = [x for x in rows.get(pa) or () if held_row(x)]
    check(held and held[-1]['status'] == 'pending', '(c) C\'s row before the confirmation: '
          '%s, want pending (LINEAGE_HELD: a forced-start record)' % held)
    check(slot_now(c, C).get('state') not in ('healthy', 'filling'),
          '(c) C was taken back before a person\'s confirmation: %s' % slot_now(c, C))
    c.out['c_held'] = held[-1]['text']
    fw = legflows.FillWatch(w, p, T, C, survivor=c.leg('md1' if T.kind == model.META else
                                                         'd01'))
    # the person confirms the record the primary reports held (its typed held_leg_list: the
    # forced term and generation of C's superblock)
    seen = legflows.confirm_lineage_wipe(w, p, T, [C])
    check(seen and seen[0][1], '(c) no held record of C with a forced term: %s' % seen)
    legflows.converge_until(w, p, legflows.group_settled(w, p, T), legflows.FILL_UNCAPPED_S,
                            '(c) C taken back by remove and add with wipe', poll=fw.poll)
    fr = fw.done()
    check(r.group(p, T.id).lineage_ok is None, '(c) the confirmation was not used up: %s'
          % r.group(p, T.id).lineage_ok)
    readds = rpc_answers(w, pa, mark, 'dnv_mirror_readd_leg')
    check(any((x.get('error') or {}).get('code') == -116 for x in readds),
          '(c) no re-add refused -ESTALE (-116): %s' % [x.get('error') for x in readds])
    check(any(e['event'] == 'lineage_wiped' for e in faults.agent_events(w, pa, mark, sp=p.id)),
          '(c) no lineage_wiped event')
    pk = oracle.side_slots(w, p, C)
    terms = [s.sb.term for s in (pk.slots if pk else ()) if s.valid]
    check(P26_TERM not in terms, '(c) C\'s slots still hold term %d: %s' % (P26_TERM, terms))
    ctl = controls_for(c, T, fr, C, C.prefill_seed, n=1) if T.kind == model.DATA else None
    end(c, 'c', fills=[fr], known={T.id: answered_regions(fr)} if T.kind == model.DATA else None,
        controls=ctl, extra={'rogue': {k: rogue.get(k) for k in ('term', 'forced')}
                             if isinstance(rogue, dict) else None, 'slot_terms': terms})


def forced_start_case(w, kind):
    """The forced start for the metadata (kind meta) or the data mirror (the repair
    "add, then remove")."""
    c = setup(w, legs_=2, dns=DNS2)
    T = c.md if kind == model.META else c.d0
    U = c.d0 if kind == model.META else c.md
    A1, B1 = T.legs[0], T.legs[1]
    c.ld.stop()
    _forced_a(c, T, A1, B1)
    begin(c, 'b', outage=True)              # the pool unserved from the lease loss on
    _forced_b(c, T, U, A1, B1)
    begin(c, 'c')
    _forced_c(c, T)
    return done(c, '%s_forced_start' % ('md' if kind == model.META else 'data'))


def md_forced_start(w):
    """The forced start, T the metadata mirror."""
    return forced_start_case(w, model.META)


def data_forced_start(w):
    """The forced start, T the data mirror."""
    return forced_start_case(w, model.DATA)


# -- data_bitmap's leg add -------------------------------------------------------------------------

def data_bitmap_add_leg(w, pool, group, dname):
    """Part (c) of flows.data_bitmap: a joining leg on DN dname, prefilled; the agent adds it (role
    joining), the responder answers the mirror's request with its token, the copy takes exactly the
    answered regions; the legs compared byte-exact over the bitmap's regions and the used clusters
    (oracle.compare_legs), a region outside them holding the new leg's prefill on it alone (a
    control). The add's record (flows.data_bitmap's out['add_leg'])."""
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    lg, seed = legflows.new_leg_side(w, p, g, dname, prefill=True)
    fw = legflows.FillWatch(w, p, g, lg)
    legflows.converge_until(w, p, legflows.group_settled(w, p, g), legflows.FILL_UNCAPPED_S,
                            'the leg add of %s' % names.hex16(lg.id), poll=fw.poll)
    fr = fw.done()
    legflows.fill_check(dict(fr, hole=False))
    check(fr['mode'] == 'copy', 'the leg add filled by %s' % fr['mode'])
    oracle.quiesce(w, p)
    mname, pc = oracle.mirror_of(w, p, g)
    cl = flows.clients(w)(pc)
    si = p.slices.index(r.slice_of(p, g))           # the group's own slice
    lay = flows.bitmap.concat_layout(cl.get_concat(flows.concat_name(w, p, pc, si)))
    mem = next(m for m in lay if m.bdev == mname)
    used = flows.bitmap.member_regions(flows.bitmap.used_clusters(
        cl, flows.store_name(w, p, si)).ranges, mem.offset, mem.size, p.cluster_size,
        p.region_size)
    outside = [k for k in range(mem.size // p.region_size)
               if k not in set(fr['answered']) and k not in used]
    check(outside, 'every region of %s holds data: no control region' % mname)
    k = outside[-1]
    cmp_ = oracle.compare_legs(w, p, g, known_regions=fr['answered'],
                               controls={k: (lg.id, seed)})
    return {'mirror': mname, 'leg': legflows.leg_bdev(w, p, lg), 'token': fr['token'],
            'regions': sorted(fr['answered']), 'copied_regions': fr['copied'],
            'control_region': k, 'how': (fr.get('record') or {}).get('how'),
            'compare': {x: cmp_.get(x) for x in ('must_equal', 'may_differ', 'seconds')}}


# The leg-operation flows in the suite's order, after those of flows.M4_FLOWS and
# flows_m5.M5_FLOWS (lab/tests/run_lab.py, scripts/vm-run.sh LANE_CASES[lab]; lab/README.md
# "Recorded cases"), and each one's World: dn4 for the 3-leg cases, none for the forced starts
# (2-leg pools, dn3 the repair target)
M6_FLOWS = ('md_leg_fail_readd', 'data_leg_fail_readd', 'leg_deadline', 'md_leg_replace',
            'data_leg_replace', 'leg_repair', 'leg_repair_restart', 'scrub', 'md_forced_start',
            'data_forced_start')
M6_WORLD = {n: {'dn4': n not in ('md_forced_start', 'data_forced_start')} for n in M6_FLOWS}
LAB_FLOWS = flows_m5.LAB_FLOWS + M6_FLOWS
