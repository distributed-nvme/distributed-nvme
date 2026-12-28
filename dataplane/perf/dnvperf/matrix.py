# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The cases and the matrices of the kit, the rows each case owes the table, and the plan with
its time estimate. Pure.

A case is one configuration: a stack (raw, stock, dnv, kernel) with its switches, the core
points it runs (workloads.py), and the extended metrics it carries. A matrix is a list of cases
with the points each runs:

  lane         every case once (stack 4 lane-skipped by the layout), the layout's tiny sizes and
               1 s + 3 s points: the kit end to end, numbers discarded
  smoke        raw, stock, dnv_base, kernel with the fill and one point each: a check after
               changes
  aws-full     every case, every point
  aws-reduced  the headline cases with every point; the variants with the first writes and the
               random points only; the extended cases as in aws-full; one repetition of every
               point (timing.reps_variants for every case: with the headline cases' three, the
               kit's estimate puts it within half an hour of aws-full; perf/README.md, working
               choice 25)
  failover     the failover cases only, x_failover and x_unclean (FAILOVER_CASES), then the
               cases that run in this matrix alone (FAILOVER_ONLY: every other matrix leaves
               them out, so that their recorded case lists stay as they are): x_stale_read, the
               hazard case. A functional run on a small machine (perf/layouts/tiny-2cpu.json),
               numbers discarded

Every case of a matrix owes the table a row for each metric that applies to its stack
(expected_rows): the run fills it, or says why not ("n/a: lane ...", "n/a: needs M<k>",
"n/a: <the stack cannot>"). The raw case's extended metric "blk4k" (decision row 51: the raw
rows stay on the bare drive, one short set through the adapter shows what it costs) owes the
random points of fio and of spdk_nvme_perf once more, variant BLK4K_VARIANT, through dnv_blk4k
over the same range of the drive; on a disk without the option blk4k they are n/a. The headline
cases (raw, stock, dnv_base, dnv_floor) also run spdk_nvme_perf and take timing.reps repetitions
of each point; the others timing.reps_variants. The hazard case's extended metric
"stale_read" owes one row per part (STALE_READ_PARTS, the lab's hazard.PARTS), variant
"part <part>": its seconds the write through the new primary's completion after the fault, its
problems the part's verdict (perf.json: the part's record).
core_steps() is a case's core points in run order with each repetition's span and the unmeasured
fill of the volume's rest before anything reads it (workloads.py).

The dnv stack runs on the Go agents, which run no configuration with zero-on-allocate off (the
CN agent refuses such a dnv_tgt) or with the metadata inline (the schema gives every slice its
own metadata group): dnv_zoa_off, dnv_md_inline and dnv_floor owe their rows as n/a
(extended.agent_reason), the headline case dnv_floor among them.
"""

import collections

from . import workloads as wl

Case = collections.namedtuple('Case', 'name stack cfg extended doc')

MiB = wl.MiB
DNV_BASE = {'zoa': True, 'legs': 2, 'gate': True, 'slices': 1, 'md_inline': False,
            'cluster': 1 * MiB}


def _dnv(**kw):
    c = dict(DNV_BASE)
    c.update(kw)
    return c


CASES = [
    Case('raw', 'raw', {'cluster': 1 * MiB}, ('floors', 'blk4k'),
         'stack 1: the raw disk bdev of a DN process exported over NVMe/TCP (the floor every '
         'NVMe/TCP stack sits on); on a machine with drives also the device floors; on a disk '
         'under the option blk4k the random points again through dnv_blk4k (one repetition)'),
    Case('stock', 'stock', {'binary': 'stock', 'legs': 2, 'cluster': 1 * MiB, 'zoa': None},
         ('snapshot', 'degraded', 'rebuilding'),
         'stack 2: stock SPDK v26.09 (perf/bin/spdk_tgt_stock), a thin lvol on stock raid1 over '
         'the DNs\' legs, metadata inline; snapshot, degraded, rebuilding'),
    Case('stock_forklvol', 'stock', {'binary': 'dnv', 'legs': 2, 'cluster': 1 * MiB,
                                     'zoa': False}, (),
         'stack 2b: the same stock raid1 inside dnv_tgt under the fork\'s lvol, zero-on-allocate '
         'off (against stock: the fork\'s lvol; against dnv_floor: dnv_mirror and dnv_concat '
         'against stock raid1)'),
    Case('dnv_base', 'dnv', _dnv(), ('snapshot', 'degraded', 'rebuilding', 'replace_leg'),
         'stack 3, the baseline: zero-on-allocate on, 2 legs, the gate, 1 slice, metadata on its '
         'own mirror, 1 MiB clusters; snapshot, degraded, rebuilding, replace_leg at 3 fills'),
    Case('dnv_zoa_off', 'dnv', _dnv(zoa=False), (),
         'stack 3, zero-on-allocate off (a measuring configuration: a thin volume shows old '
         'bytes); n/a on the Go agents'),
    Case('dnv_legs1', 'dnv', _dnv(legs=1), (), 'stack 3, 1 leg'),
    Case('dnv_legs3', 'dnv', _dnv(legs=3), (), 'stack 3, 3 legs'),
    Case('dnv_nogate', 'dnv', _dnv(gate=False), (),
         'stack 3, no gate: the volume\'s lvol exported in a subsystem of the kit'),
    Case('dnv_slices4', 'dnv', _dnv(slices=4), (), 'stack 3, 4 slices (dnv_stripe, M8)'),
    Case('dnv_md_inline', 'dnv', _dnv(md_inline=True), (),
         'stack 3, metadata inline (data group 0 holds the store\'s metadata region); n/a on '
         'the Go agents'),
    Case('dnv_cluster4m', 'dnv', _dnv(cluster=4 * MiB), ('snapshot',),
         'stack 3, 4 MiB clusters; snapshot'),
    Case('dnv_floor', 'dnv', _dnv(zoa=False, legs=1, gate=False, md_inline=True), (),
         'stack 3 with every cost off: zero-on-allocate off, 1 leg, no gate, metadata inline; '
         'n/a on the Go agents'),
    Case('kernel', 'kernel', {'legs': 2, 'slices': 1, 'cluster': 1 * MiB},
         ('floors', 'snapshot', 'degraded', 'rebuilding', 'check'),
         'stack 4: a kernel stack built by hand as a baseline (dm-thin on md RAID1 over nvme-tcp '
         'legs, nvmet export); with drives also the kernel driver\'s device floor (fio on the '
         'drive); skipped on the lane'),
    Case('kernel_slices4', 'kernel', {'legs': 2, 'slices': 4, 'cluster': 1 * MiB}, (),
         'stack 4 at 4 slices (dm-striped over 4 thin pools); skipped on the lane'),
    Case('x_cores_stock', 'stock', {'binary': 'stock', 'legs': 2, 'cluster': 1 * MiB,
                                    'zoa': None}, ('cores',),
         'IOPS per CN core, stock: the CN on 1, 2, 4, 8 cores (the layout\'s sweep)'),
    Case('x_cores_dnv', 'dnv', _dnv(), ('cores',),
         'IOPS per CN core, dnv_base: the CN on 1, 2, 4, 8 cores (the layout\'s sweep)'),
    Case('x_failover', 'dnv', _dnv(), ('failover',),
         'the pause a host sees at a planned handover and at a takeover (M5\'s handover and '
         'takeover; needs a second CN)'),
    Case('x_resync', 'dnv', _dnv(), ('resync',),
         'resync time after an unclean start, from the mirrors\' start to in sync, at fill 10 % '
         'and 100 % (M5\'s takeover by the standby under writes; needs a second CN)'),
    Case('x_unclean', 'dnv', _dnv(legs=1), ('unclean',),
         'the store\'s dirty load inside a takeover of the same cntlr at metadata ratios 10, 25, '
         '100'),
    Case('x_stale_read', 'dnv', _dnv(), ('stale_read',),
         'the hazard case: no read through a deposed primary returns the old zeros once a write '
         'through the new one completed, in four parts on fresh pools (an unclean takeover with '
         'the old primary alive; the negative run, a new primary that opens at once, whose '
         'violation must show; a clean handover; the mirrors stopped under a live gate); the '
         'failover matrix only; needs a second CN'),
]
BY_NAME = {c.name: c for c in CASES}
HEADLINE = ('raw', 'stock', 'dnv_base', 'dnv_floor')
VARIANTS = ('stock_forklvol', 'dnv_zoa_off', 'dnv_legs1', 'dnv_legs3', 'dnv_nogate',
            'dnv_slices4', 'dnv_md_inline', 'dnv_cluster4m', 'kernel_slices4')
MATRICES = ('lane', 'smoke', 'aws-full', 'aws-reduced', 'failover')
SMOKE_CASES = ('raw', 'stock', 'dnv_base', 'kernel')
# The matrix failover: these cases, then FAILOVER_ONLY's
FAILOVER_CASES = ('x_failover', 'x_unclean')
# Cases of the matrix failover alone (cases() leaves them out of every other matrix)
FAILOVER_ONLY = ('x_stale_read',)
# The hazard case's parts (the lab's hazard.PARTS; a unit test ties them): a row each
STALE_READ_PARTS = ('1', '1n', '2', '3')
STALE_READ_METRIC = 'stale-read'
STACK_NAMES = {'raw': 'raw', 'stock': 'stock', 'dnv': 'dnv', 'kernel': 'kernel'}
# The variant of the raw case's rows through dnv_blk4k on a disk under the option blk4k
# (decision row 51: the raw rows stay on the bare drive, one short set of random reads and
# writes through the adapter shows what it costs): its extended metric "blk4k" (extended_rows,
# runner.run_blk4k); perf/aws/drive_sanity.py tells them by this name (its ADAPTER).
BLK4K_VARIANT = 'blk4k'

# Rows a stack cannot give, each with its reason: they stand in the table under the stack's main
# case, so that every metric has a row for every stack.
CANNOT = {
    'stock': [('resync', 'n/a: stock raid1 does not resync after an unclean stop'),
              ('replace-leg', 'n/a: stock raid1 has no replace; its rebuild is in rebuild-copy'),
              ('failover-handover', 'n/a: stock SPDK has no failover of its own'),
              ('failover-takeover', 'n/a: stock SPDK has no failover of its own'),
              ('unclean-load', 'n/a: measured on the dnv stack (x_unclean, unclean_load.py)')],
    'kernel': [('failover-handover', 'n/a: the kernel stack has no failover of its own (no '
                                     'agents drive it)'),
               ('failover-takeover', 'n/a: the kernel stack has no failover of its own (no '
                                     'agents drive it)'),
               ('replace-leg', 'n/a: the kernel stack has no replace of its own; mdadm --replace '
                               'is its rebuild'),
               ('unclean-load', 'n/a: no lvol store in the kernel stack'),
               ('resync', 'n/a: md\'s bitmap resync needs a crash of the box (the AWS power cut); '
                          'its full-scan rate is check-rate')],
    'raw': [],
    'dnv': [],
}
CANNOT_UNDER = {'stock': 'stock', 'kernel': 'kernel'}


def cases(matrix):
    """The cases of a matrix, in run order."""
    if matrix not in MATRICES:
        raise ValueError('matrix %r (%s)' % (matrix, ', '.join(MATRICES)))
    if matrix == 'smoke':
        return [BY_NAME[n] for n in SMOKE_CASES]
    if matrix == 'failover':
        return [BY_NAME[n] for n in FAILOVER_CASES + FAILOVER_ONLY]
    return [c for c in CASES if c.name not in FAILOVER_ONLY]


def case_names(matrix):
    return [c.name for c in cases(matrix)]


def is_headline(case):
    return case.name in HEADLINE or case.name == 'kernel'


def core_points(case, matrix):
    """The core points (workloads.py) of a case in a matrix, in run order."""
    if case.name.startswith('x_'):
        return []
    if matrix == 'smoke':
        return list(wl.SMOKE)
    first = [] if case.stack == 'raw' else wl.FIRST_WRITE + wl.OVERWRITE
    if matrix == 'aws-reduced' and case.name in VARIANTS:
        return first + wl.FILL + wl.RANDOM
    return first + wl.FILL + wl.SEQ + wl.RANDOM


def spdk_points(case, matrix):
    """The spdk_nvme_perf points: the headline SPDK cases, every matrix but smoke."""
    if matrix == 'smoke' or case.name not in HEADLINE:
        return []
    return list(wl.SPDK_RANDOM)


def extended(case, matrix):
    """The extended metrics a case runs in a matrix (smoke: none)."""
    return () if matrix == 'smoke' else case.extended


Step = collections.namedtuple('Step', 'kind point rep span')
"""One step of a case's core points: kind "point" (a measured point, rep of reps; span the
(offset, length) of a sized point's repetition, None for a timed point: its region) or "fill"
(an unmeasured sequential write of span: the volume's rest)."""


def core_steps(case, matrix, n, volume_size, cluster):
    """The core points of a case in run order (workloads.py): each point's n repetitions back to
    back, a sized point's repetitions each on its own part of its region (workloads.rep_span);
    after the fill, when a later point reads, a "fill" step over the volume's rest, so that
    every cluster holds data before the first read."""
    pts = core_points(case, matrix)
    if not pts:
        return []
    reg = wl.regions(volume_size, cluster)
    out = []
    for i, p in enumerate(pts):
        for rep in range(1, n + 1):
            span = None if p.timed else wl.rep_span(reg[p.region], rep, n, cluster)
            out.append(Step('point', p, rep, span))
        if p.metric == 'fill-128k' and any(q.rw in wl.READS for q in pts[i + 1:]):
            out.append(Step('fill', None, 1, reg['rest']))
    return out


def replace_steps(steps):
    """Where replace_leg's fill levels run among a case's core steps (dnv_base; perf/README.md
    working choice 14): [(index, level)] in order, the replace at `level` % of the volume
    running before steps[index] (len(steps): after the last step). 0 before the first step,
    when nothing is written; 50 when half of the volume's clusters hold data: before the first
    fill-128k step if first-write points come before it (each puts a write into every cluster
    of its quarter, so the two quarters, the volume's second half, are what holds data then),
    else after the fill's last repetition (its first half); 100 after the last step that reads
    the volume sequentially (the fill and the rest have written every cluster by then), else
    after the last step. Pure."""
    out = [(0, 0)]
    fill = [i for i, st in enumerate(steps) if st.kind == 'point'
            and st.point.metric == 'fill-128k']
    if fill:
        first_writes = any(st.kind == 'point' and st.point.rw == 'first-write'
                           and st.point.metric == 'first-write-4k' for st in steps[:fill[0]])
        out.append((fill[0] if first_writes else fill[-1] + 1, 50))
    reads = [i for i, st in enumerate(steps) if st.kind == 'point'
             and st.point.metric == 'seq-read-128k']
    out.append(((reads[-1] if reads else len(steps) - 1) + 1, 100))
    return out


def reps(case, layout_timing, matrix):
    """Repetitions of each point: the layout's reps for a headline case, reps_variants for the
    others and for every case of aws-reduced; 1 in the smoke."""
    if matrix == 'smoke':
        return 1
    if matrix == 'aws-reduced' or not is_headline(case):
        return int(layout_timing['reps_variants'])
    return int(layout_timing['reps'])


Row = collections.namedtuple('Row', 'metric host qd variant')


def _rows_of_points(points):
    out = []
    for p in points:
        r = Row(p.metric, p.host, p.qd, '')
        if r not in out:
            out.append(r)
    return out


def extended_rows(name, stack, counts=(1, 2, 4, 8)):
    """The rows of one extended metric."""
    if name == 'snapshot':
        return (_rows_of_points(wl.AFTER_SNAPSHOT)
                + [Row('snapshot-pause', 'fio', 1, '')])
    if name == 'degraded':
        return _rows_of_points(wl.DEGRADED)
    if name == 'rebuilding':
        return (_rows_of_points(wl.REBUILDING)
                + [Row('rebuild-copy', '-', None, 'rate unlimited'),
                   Row('rebuild-copy', '-', None, 'rate capped')])
    if name == 'replace_leg':
        return [Row('replace-leg', '-', None, 'fill %d %%' % f) for f in (0, 50, 100)]
    if name == 'check':
        return [Row('check-rate', '-', None, 'md check, full scan')]
    if name == 'cores':
        return [Row(p.metric, p.host, p.qd, 'CN cores %d' % n) for n in counts for p in wl.CORES]
    if name == 'failover':
        return [Row('failover-handover', 'fio', 1, ''), Row('failover-takeover', 'fio', 1, '')]
    if name == 'resync':
        return [Row('resync', '-', None, '%s, fill %d %%' % (b, f))
                for b in ('token 0', 'all ones') for f in (10, 100)]
    if name == 'unclean':
        return [Row('unclean-load', '-', None, 'ratio %d' % r) for r in (10, 25, 100)]
    if name == 'stale_read':
        return [Row(STALE_READ_METRIC, '-', None, 'part %s' % x) for x in STALE_READ_PARTS]
    if name == 'blk4k':
        # the raw case through dnv_blk4k: the random points of fio and of spdk_nvme_perf
        return [Row(p.metric, p.host, p.qd, BLK4K_VARIANT) for p in wl.RANDOM + wl.SPDK_RANDOM]
    if name == 'floors':
        dev = [Row('floor-rand-read-4k', 'fio-dev', 32, ''),
               Row('floor-rand-write-4k', 'fio-dev', 32, '')]
        if stack == 'kernel':           # the kernel phase: the drive on the kernel driver
            return dev
        return [Row('floor-rand-read-4k', 'spdk-pcie', 32, ''),
                Row('floor-rand-write-4k', 'spdk-pcie', 32, '')] + dev
    raise ValueError('extended metric %r' % (name,))


def expected_rows(case, matrix, counts=(1, 2, 4, 8)):
    """Every row the table owes for a case in a matrix: bring-up and teardown, its points, its
    extended metrics, and (under the stack's main case) the rows the stack cannot give."""
    rows = [Row('bring-up', '-', None, ''), Row('teardown', '-', None, '')]
    rows += _rows_of_points(core_points(case, matrix) + spdk_points(case, matrix))
    for x in extended(case, matrix):
        rows += extended_rows(x, case.stack, counts)
    if matrix != 'smoke' and CANNOT_UNDER.get(case.stack) == case.name:
        rows += [Row(m, '-', None, '') for m, _ in CANNOT[case.stack]]
    return rows


def cannot_reason(case, metric):
    for m, why in CANNOT.get(case.stack, ()):
        if m == metric and CANNOT_UNDER.get(case.stack) == case.name:
            return why
    return None


# -- the plan and its estimate ---------------------------------------------------------------------

BRING_UP_S = {'raw': 20, 'stock': 45, 'dnv': 60, 'kernel': 60}
TEARDOWN_S = {'raw': 10, 'stock': 20, 'dnv': 30, 'kernel': 30}
POINT_OVERHEAD_S = 3            # a fio or spdk_nvme_perf start, the CPU samples
SIZED_MIB_S = 150.0             # an assumed rate for the sized points (fill, verify): the
                                # layout's timing.est_mib_s overrides it
FIRST_WRITE_IOPS = 1500.0       # an assumed rate for the first writes at QD 1
BLK4K_UP_S = 30                 # the raw case's adapter rows: the bare export down, the adapter
                                # and its split made, exported, the kernel host connected
PRECONDITION_FULL_S = 1800      # devices.precondition "full": one write of a whole drive (an
                                # instance-store drive of about 3.75 TB at about 2 GB/s: to be
                                # checked)
STALE_READ_PART_S = 150         # one part of the hazard case: its pool made (about 40 s; a
                                # first bring-up waits one lease and the margin, 18 s at part
                                # 1's 15 s lease), the part (part 1 about 45 s: its takeover
                                # waits 18 s, the reads go on 18 s after the write; the others
                                # 25 to 35 s), the old primary back, the verify, the pool
                                # deleted (about 25 s)


def point_seconds(p, timing, volume_size, cluster, span=None):
    """Estimated seconds of one point (span: a sized point's part of its region)."""
    if p.timed:
        return timing['ramp_s'] + timing['runtime_s'] + POINT_OVERHEAD_S
    off, length = span if span is not None else wl.regions(volume_size, cluster)[p.region]
    if p.rw == 'first-write':
        n = wl.first_write_ios(length, cluster)
        return n / (FIRST_WRITE_IOPS * (1 if p.qd == 1 else 4)) + POINT_OVERHEAD_S
    return length / MiB / timing.get('est_mib_s', SIZED_MIB_S) + POINT_OVERHEAD_S


def extended_seconds(name, stack, timing, volume_size, counts, precondition='none'):
    t = timing['ramp_s'] + timing['runtime_s'] + POINT_OVERHEAD_S
    fill = volume_size / MiB / timing.get('est_mib_s', SIZED_MIB_S)
    if name == 'snapshot':
        return 3 * t + 20
    if name == 'degraded':
        return 4 * t + 15
    if name == 'rebuilding':
        return 2 * t + 2 * (fill + 30)
    if name == 'replace_leg':
        # three fill levels, each a replace and the move back (untimed: stacks/dnv.py)
        return 2 * 3 * (fill + 40)
    if name == 'check':
        return fill + 20
    if name == 'cores':
        return len(counts) * (BRING_UP_S[stack] + TEARDOWN_S[stack] + fill + len(wl.CORES) * t)
    if name == 'failover':
        return 2 * (2 * t + 60)
    if name == 'resync':
        return 2 * (fill + 90)
    if name == 'unclean':
        return 3 * 45
    if name == 'stale_read':
        return len(STALE_READ_PARTS) * STALE_READ_PART_S + fill / 4
    if name == 'blk4k':
        # one repetition of each point; the adapter's export made and connected; its verify
        return len(extended_rows('blk4k', stack)) * t + BLK4K_UP_S + fill / 4 \
            + 2 * POINT_OVERHEAD_S
    if name == 'floors':
        # the preconditioning: the kernel case's fio floor writes its range; the raw case's
        # spdk_nvme_perf floor, which takes no range, the whole drive ("full")
        pre = 0 if precondition == 'none' else fill
        if stack != 'kernel' and precondition == 'full':
            pre = PRECONDITION_FULL_S
        return len(extended_rows('floors', stack)) * t + pre
    return 0


KERNEL_SKIP = ('n/a: lane (shared kernel: the kernel stack is skipped where the kernel is the '
               'build host\'s; perf/README.md, working choice 3)')
# the capability (extended.py) an extended metric needs on the dnv stack
NEEDS = {'failover': 'failover', 'degraded': 'legs', 'rebuilding': 'legs', 'replace_leg': 'legs',
         'resync': 'failover', 'snapshot': 'snapshots', 'stale_read': 'hazard'}


def skip_reason(case, kernel_mode, na=lambda cap: None):
    """Why a case brings nothing up (every row n/a), or None. na(capability): its "n/a: needs
    M<k>" text or None (extended.na)."""
    if case.stack == 'kernel' and kernel_mode == 'skip':
        return KERNEL_SKIP
    if case.stack == 'dnv' and int(case.cfg.get('slices', 1)) > 1:
        return na('slices')
    if 'failover' in case.extended:
        return na('failover')
    if 'resync' in case.extended:
        return na('failover')
    if 'stale_read' in case.extended:
        # the lab's hazard step runs the failover steps: the capability needs both
        return na('failover') or na('hazard')
    return None


def estimate(case, matrix, layout_timing, volume_size, counts=(1, 2, 4, 8), kernel_mode='skip',
             na=lambda cap: None, precondition='none', blk4k=True):
    """Estimated seconds of a case; a case or an extended metric that is n/a here (the lane's
    kernel cases, a lab capability that is missing; blk4k False: the raw case's adapter rows, on
    a disk without the option) takes seconds."""
    if skip_reason(case, kernel_mode, na):
        return 2
    n = reps(case, layout_timing, matrix)
    cl = case.cfg.get('cluster', MiB)
    s = 0.0
    if not case.name.startswith('x_') or 'cores' not in case.extended:
        s += BRING_UP_S[case.stack] + TEARDOWN_S[case.stack]
    for st in core_steps(case, matrix, n, volume_size, cl):
        if st.kind == 'fill':
            s += st.span[1] / MiB / layout_timing.get('est_mib_s', SIZED_MIB_S) \
                + POINT_OVERHEAD_S
        else:
            s += point_seconds(st.point, layout_timing, volume_size, cl, st.span)
    for p in spdk_points(case, matrix):
        s += n * point_seconds(p, layout_timing, volume_size, cl)
    for x in extended(case, matrix):
        if case.stack == 'dnv' and x in NEEDS and na(NEEDS[x]):
            continue
        if x == 'blk4k' and not blk4k:
            continue
        s += extended_seconds(x, case.stack, layout_timing, volume_size, counts, precondition)
    if core_points(case, matrix):
        s += volume_size / MiB / layout_timing.get('est_mib_s', SIZED_MIB_S) / 4 \
            + 2 * POINT_OVERHEAD_S                                          # the verify
    return s


def plan(matrix, layout_timing, volume_size, counts=(1, 2, 4, 8), kernel_mode='skip',
         only=None, na=lambda cap: None, precondition='none', blk4k=True):
    """[(case, points, spdk points, extended, reps, seconds, skip reason)] of a matrix (only:
    case names; blk4k: the raw case's disk has the option blk4k, layout.raw_blk4k)."""
    out = []
    for c in cases(matrix):
        if only and c.name not in only:
            continue
        out.append((c, core_points(c, matrix), spdk_points(c, matrix), extended(c, matrix),
                    reps(c, layout_timing, matrix),
                    estimate(c, matrix, layout_timing, volume_size, counts, kernel_mode, na,
                             precondition, blk4k),
                    skip_reason(c, kernel_mode, na)))
    return out


def plan_text(matrix, layout_name, layout_timing, volume_size, counts=(1, 2, 4, 8),
              kernel_mode='skip', only=None, banner=None, na=lambda cap: None,
              precondition='none', blk4k=True):
    """The plan as lines of text (run_perf.py --plan); with na (extended.na) the cases and
    metrics a missing lab capability leaves out are marked and not timed."""
    lines = []
    if banner:
        lines.append(banner)
    lines.append('perf plan: matrix %s, layout %s, volume %d MiB, points of %s s ramp + %s s'
                 % (matrix, layout_name, volume_size // MiB, layout_timing['ramp_s'],
                    layout_timing['runtime_s']))
    total = 0.0
    full = 0.0
    for c, pts, sp, ext, n, secs, why in plan(matrix, layout_timing, volume_size, counts,
                                              kernel_mode, only, na, precondition, blk4k):
        full += estimate(c, matrix, layout_timing, volume_size, counts, kernel_mode,
                         precondition=precondition, blk4k=blk4k)
        total += secs
        what = ', '.join('%s qd%d' % (p.metric, p.qd) for p in pts) or '-'
        lines.append('%-15s %-6s reps %d  ~%5.1f min  %s' % (c.name, c.stack, n, secs / 60.0,
                                                            c.doc))
        lines.append('%15s fio: %s' % ('', what))
        if sp:
            lines.append('%15s spdk_nvme_perf: %s' % ('', ', '.join(
                '%s qd%d' % (p.metric, p.qd) for p in sp)))
        if ext:
            lines.append('%15s extended: %s' % ('', ', '.join(ext)))
        if why:
            lines.append('%15s every row %s' % ('', why))
        else:
            for x in ext:
                if c.stack == 'dnv' and x in NEEDS and na(NEEDS[x]):
                    lines.append('%15s %s: %s' % ('', x, na(NEEDS[x])))
                if x == 'blk4k':
                    lines.append('%15s blk4k: %s' % ('', 'through dnv_blk4k: %s' % ', '.join(
                        '%s %s qd%d' % (r.metric, r.host, r.qd)
                        for r in extended_rows('blk4k', c.stack)) if blk4k else
                        'n/a: the disk has no option blk4k'))
    lines.append('estimated total: %.0f min here, %.0f min with every milestone joined (an '
                 'estimate: bring-up, points, extended metrics, verify and teardown at assumed '
                 'rates)' % (total / 60.0, full / 60.0))
    return lines
