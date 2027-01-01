# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The stripe flow (dnv_stripe; stripe/design/DESIGN.md 13.4): the lane case
lab.stripe_no_space (lab/tests/run_lab.py runs it after the snapshot cases, flows_m7.M7_FLOWS),
and the suite's plumbing at several slices.

Two things hold: the cases pass at one slice and at four, and Capacity Exceeded from one full
slice reaches the host. The first is the cases of flows.M4_FLOWS, flows_m5.M5_FLOWS and
flows_m7.M7_FLOWS run again with --slices 4 (their flows, flows.py, flows_m5.py and
flows_m7.py, are written for 1, 2 or 4 slices: flows.FLOW_SLICES); the second is this case.

  stripe_no_space   a pool of four slices (always, whatever --slices says:
                    its world_needs), data groups of 64 MiB; slice 2 filled alone, one block
                    into each volume cluster the stripe's map puts on member 2 until its store
                    has no free cluster (the other slices' stores unchanged); then a write into
                    a new cluster of member 2 answers 0/0x81 Capacity Exceeded at once through
                    the SPDK host and ENOSPC at the kernel host; writes into new clusters of the
                    other members, and an overwrite on member 2, succeed; a 128 KiB write across
                    the unit end from member 2 into member 3 answers 0/0x81 (the layer's split:
                    member 3's piece succeeds, member 2's status passes up); the stripe counts
                    the errors on member 2 alone, its last_error 0/0x81, and fails nothing
                    itself; the gate stays active with no new hold; the kernel log shows no path
                    or I/O error line; after a growth of slice 2 the same writes succeed and the
                    other slices are as they were.

The leg-operation cases (flows_m6.M6_FLOWS) are recorded at one slice only (the cases of
flows.M4_FLOWS, flows_m5.M5_FLOWS and flows_m7.M7_FLOWS run at four): ONE_SLICE_FLOWS, the first
part of flows_m11.ONE_SLICE_FLOWS. run_lab.py refuses those at --slices above 1 (the case fails
at once, before any process starts); scripts/vm-run.sh leaves them out of a lab run's expected
cases at --slices above 1, gives a run without --only the --only of the others, and refuses a
run that names one (its LAB_ONE_SLICE, which a unit test keeps equal to
flows_m11.ONE_SLICE_FLOWS).
"""

import os
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import flows, loads
from . import flows_m6 as f6
from . import flows_m7 as f7
from . import sizes as sz
import checker  # noqa: E402  (mirror/test/harness)
from common import check, log  # noqa: E402

MiB = sz.MiB
BLOCK = sz.BLOCK_SIZE
Result = flows.Result

NO_SPACE_SLICES = 4         # stripe_no_space's pool, whatever --slices says
NO_SPACE_DATA_MIB = 64      # its data groups: a small store fills fast
NO_GROW_MARK_PCT = 101      # its growth mark: above 100, no auto-grow
FULL_SLICE = 2              # the slice filled (member 2 of the stripe)
CROSS_BLOCKS = 32           # the 128 KiB write across a unit end, half on each member


def cross_write(p, row, full=FULL_SLICE, blocks=CROSS_BLOCKS):
    """(lba, blocks) of the write across the end of member `full`'s unit in stripe row `row`
    into member full + 1's unit of the same row (the pool's unit one cluster): half the blocks
    on each side."""
    flows.check_unit(p)
    n = len(p.slices)
    check(full + 1 < n, 'no member after %d in %d slices' % (full, n))
    end = (flows.volume_cluster(p, full, row) + 1) * (p.cluster_size // BLOCK)
    return end - blocks // 2, blocks


def member_errors(st):
    """{member index: (errors, refused, last_error)} of a dnv_stripe_get object."""
    return {int(m.get('index', -1)): (int(m.get('errors') or 0), int(m.get('refused') or 0),
                                      m.get('last_error'))
            for m in (st or {}).get('members') or ()}


def error_problems(before, after, full=FULL_SLICE):
    """Texts if member `full` counted no new error or its last_error is not NVMe 0/0x81, or
    another member counted an error, or the stripe failed a piece itself (refused)."""
    out = []
    for i, (e1, r1, last) in sorted(after.items()):
        e0, r0, _l = before.get(i, (0, 0, None))
        if r1 != r0:
            out.append('member %d: refused %d -> %d (the stripe failed a piece itself)'
                       % (i, r0, r1))
        if i == full:
            if e1 <= e0:
                out.append('member %d (the full slice): errors %d -> %d, want more' % (i, e0, e1))
            if not (isinstance(last, dict) and last.get('nvme_sct') == 0
                    and last.get('nvme_sc') == 0x81):
                out.append('member %d: last_error %s, want NVMe 0/0x81' % (i, last))
        elif e1 != e0:
            out.append('member %d: errors %d -> %d (only the full slice fails)' % (i, e0, e1))
    return out


def stripe_no_space(w, name=flows.DEFAULT_POOL, data_mib=NO_SPACE_DATA_MIB):
    """A full slice of four (stripe/design/DESIGN.md 13.4: Capacity Exceeded from one full slice
    reaches the host), in a pool whose auto-grow is off (no slice can grow, so the gate's hold on
    no-space is off): slice 2 full, the others not; a new cluster on it
    fails with 0/0x81 at the SPDK host and ENOSPC at the kernel host at once, writes elsewhere
    and an overwrite succeed, a write across the unit end into member 3 fails with 0/0x81, the
    gate holds nothing; after a growth of slice 2 (the scripted worker's) the same writes
    succeed."""
    flows.start_world(w)
    r = w.record
    flows.create_pool(w, name, data_mib=data_mib, slices=NO_SPACE_SLICES,
                      low_water_mark_pct=NO_GROW_MARK_PCT)
    p = r.pool(name)
    nsl = len(p.slices)
    check(nsl == NO_SPACE_SLICES, 'pool %s has %d slices, want %d' % (name, nsl,
                                                                     NO_SPACE_SLICES))
    flows.check_unit(p)
    pc = flows.prim_name(w, p)
    cl = flows.clients(w)(pc)
    cpb = p.cluster_size // BLOCK
    exp = flows.export_volume(w, p, 'v1', 4 * data_mib * nsl)
    sname = exp.stripes[pc]
    kh = flows.kernel_host(w)
    sh = flows.spdk_host(w)
    flows.attach_spdk(w, sh, exp)
    if kh is not None:
        flows.connect_kernel(w, kh, exp)
    sio = flows.HostIo(exp, sh=sh)
    st0 = flows.store_states(w, p)
    free2 = st0[FULL_SLICE].free
    t0 = time.monotonic()
    for vc in flows.slice_clusters(p, FULL_SLICE, free2):
        res = sio.write(vc * cpb, 1)
        check(res['ok'], 'filling write at volume cluster %d failed: %s' % (vc, res))
    fill_s = round(time.monotonic() - t0, 3)
    full = flows.store_states(w, p)
    check(full[FULL_SLICE].free == 0, 'slice %d\'s store has %d free clusters after the fill'
          % (FULL_SLICE, full[FULL_SLICE].free))
    for i in range(nsl):
        if i != FULL_SLICE:
            check(full[i].free == st0[i].free and full[i].used == st0[i].used,
                  'the fill of slice %d changed slice %d: free %d -> %d, used %d -> %d'
                  % (FULL_SLICE, i, st0[i].free, full[i].free, st0[i].used, full[i].used))
    gname = exp.gates[pc]
    g0 = cl.get_gate(gname)
    check(g0.get('hold_on_no_space') is False, 'gate %s of a pool whose auto-grow is off: its '
          'hold on no-space is on' % gname)
    e0 = member_errors(cl.get_stripe(sname))
    det = loads.NoSpaceDetector(kernel_host=kh, spdk_host=sh,
                                journal=os.path.join(w.dir, 'nospace.journal'))
    det.mark('stripe no space: slice %d full' % FULL_SLICE)
    # rows of member clusters: a (the SPDK host's probe, and the other members' new clusters),
    # b (the kernel host's probe), c (the write across the unit end)
    row_a, row_b, row_c = free2, free2 + 1, free2 + 2
    new2 = flows.volume_cluster(p, FULL_SLICE, row_a)
    k2 = flows.volume_cluster(p, FULL_SLICE, row_b)
    x_lba, x_n = cross_write(p, row_c)
    others = [flows.volume_cluster(p, i, row_a) for i in range(nsl) if i != FULL_SLICE]
    sp_res = det.spdk_write(exp.spdk_bdev, new2 * cpb)
    check(sp_res['no_space'], 'a write into a new cluster of the full slice %d: %s, want '
          'Capacity Exceeded (0/0x81)' % (FULL_SLICE, checker.describe_io(sp_res)))
    check(sp_res['ms'] < flows.NO_QUEUE_MS, 'the Capacity Exceeded answer took %.0f ms: it was '
          'held' % sp_res['ms'])
    k_res = None
    if kh is not None:
        k_res = det.kernel_write(kh.device(exp.nqn, exp.nsid), k2 * cpb)
        check(k_res['no_space'], 'the kernel host\'s write into a new cluster of the full slice: '
              '%s, want ENOSPC' % k_res.get('error'))
    x_res = det.spdk_write(exp.spdk_bdev, x_lba, x_n)
    check(x_res['no_space'], 'a %d KiB write across the unit end from member %d into member %d '
          '(lba %d): %s, want Capacity Exceeded (0/0x81)'
          % (x_n * BLOCK // 1024, FULL_SLICE, FULL_SLICE + 1, x_lba,
             checker.describe_io(x_res)))
    check(x_res['ms'] < flows.NO_QUEUE_MS, 'the write across the unit end took %.0f ms: it was '
          'held' % x_res['ms'])
    n_fail = len(det.probes)
    oks = {}
    for vc in others:
        res = det.spdk_write(exp.spdk_bdev, vc * cpb)
        check(res['ok'], 'a write into a new cluster of slice %d (volume cluster %d) failed: %s'
              % (flows.locate_cluster(p, vc)[0], vc, checker.describe_io(res)))
        oks[vc] = res.get('ms')
    over_vc = flows.volume_cluster(p, FULL_SLICE, 0)
    over = det.spdk_write(exp.spdk_bdev, over_vc * cpb + 1)
    check(over['ok'], 'an overwrite of an allocated cluster of the full slice failed: %s'
          % checker.describe_io(over))
    det.assert_writes_ok(since=n_fail)
    g1 = cl.get_gate(gname)
    check(g1.get('state') == 'active' and not g1.get('hold'),
          'gate %s after Capacity Exceeded: state %s, hold %s' % (gname, g1.get('state'),
                                                                 g1.get('hold')))
    holds0 = int((g0.get('counters') or {}).get('holds') or 0)
    holds1 = int((g1.get('counters') or {}).get('holds') or 0)
    check(holds1 == holds0, 'gate %s holds %d -> %d' % (gname, holds0, holds1))
    e1 = member_errors(cl.get_stripe(sname))
    probs = error_problems(e0, e1)
    check(not probs, 'stripe %s: %s' % (sname, '; '.join(probs)))
    report = det.assert_no_space()
    n = len(det.probes)
    before = flows.other_slices(w, p, FULL_SLICE)
    g = flows.grow_slice(w, p, slc=FULL_SLICE)
    after = flows.other_slices(w, p, FULL_SLICE)
    check(after == before, 'the growth of slice %d changed the other slices: %s, before %s'
          % (FULL_SLICE, after, before))
    ok1 = det.spdk_write(exp.spdk_bdev, new2 * cpb)
    check(ok1['ok'], 'after the growth a write into a new cluster of slice %d failed: %s'
          % (FULL_SLICE, checker.describe_io(ok1)))
    ok2 = det.spdk_write(exp.spdk_bdev, x_lba, x_n)
    check(ok2['ok'], 'after the growth the write across the unit end failed: %s'
          % checker.describe_io(ok2))
    if kh is not None:
        det.kernel_write(kh.device(exp.nqn, exp.nsid), k2 * cpb)
    det.assert_writes_ok(since=n)
    out = Result(slices=nsl, full_slice=FULL_SLICE, filled=free2, fill_s=fill_s,
                 free={'before': [x.free for x in st0], 'full': [x.free for x in full]},
                 rows={'a': row_a, 'b': row_b, 'c': row_c},
                 capacity_exceeded={
                     'spdk': {k: sp_res.get(k) for k in ('nvme_sct', 'nvme_sc', 'ms')},
                     'cross': {k: x_res.get(k) for k in ('nvme_sct', 'nvme_sc', 'ms', 'lba',
                                                         'count')},
                     'kernel': None if k_res is None else {k: k_res.get(k) for k in (
                         'errno', 'error', 'ms')}},
                 other_members_ms=oks, overwrite_ms=over.get('ms'),
                 kernel_no_space_lines=report.get('kernel_no_space'),
                 gate={'state': g1.get('state'), 'hold': g1.get('hold'), 'holds': holds1},
                 stripe_members={i: {'errors': x[0], 'refused': x[1], 'last_error': x[2]}
                                 for i, x in e1.items()},
                 growth={k: g[k] for k in ('slice', 'mirror', 'total_data_clusters', 'cn_s')},
                 host='kernel' if kh is not None else 'spdk')
    log('stripe_no_space: slice %d full after %d writes; 0/0x81 at once, the other members '
        'and the overwrite fine; grown, the writes go through', FULL_SLICE, free2)
    w.save_flow(stripe_no_space=out)
    flows.finish(w, kh, sh)
    return out


# Always four slices, whatever the run's --slices (the World's needs, over the run's options)
stripe_no_space.world_needs = {'slices': NO_SPACE_SLICES}


# The flows recorded at one slice only: the leg operations (the cases of flows.M4_FLOWS,
# flows_m5.M5_FLOWS and flows_m7.M7_FLOWS run again at four slices)
ONE_SLICE_FLOWS = f6.M6_FLOWS

# The stripe flow in the suite's order, after the snapshot flows (lab/tests/run_lab.py,
# scripts/vm-run.sh LANE_CASES[lab]; lab/README.md "Recorded cases")
M8_FLOWS = ('stripe_no_space',)
LAB_FLOWS = f7.LAB_FLOWS + M8_FLOWS


def sliced_flows():
    """The cases a lab run at several slices runs: every case but ONE_SLICE_FLOWS, in the
    suite's order."""
    return tuple(n for n in LAB_FLOWS if n not in ONE_SLICE_FLOWS)
