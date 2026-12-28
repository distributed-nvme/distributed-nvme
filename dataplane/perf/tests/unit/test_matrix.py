# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of perf/dnvperf/matrix.py and of the places that record its cases: the matrices'
expansion, the rows each case owes the table (the kit's metrics), the skip reasons, the lane's
time estimate (about an hour), and the case lists of scripts/vm-run.sh and README.md. Pure."""

import os
import re
import sys
import unittest

sys.dont_write_bytecode = True
PERF_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
ROOT = os.path.dirname(os.path.abspath(PERF_DIR))
sys.path.insert(0, PERF_DIR)

from dnvperf import layout as L  # noqa: E402
from dnvperf import matrix as M  # noqa: E402
from dnvperf import workloads as W  # noqa: E402

GiB = 1 << 30
# the kit's metrics, as the table's metric names
PLAN_METRICS = {
    'rand-read-4k', 'rand-write-4k', 'seq-write-128k', 'seq-read-128k', 'first-write-4k',
    'overwrite-4k', 'fill-128k', 'after-snapshot-4k', 'cores-rand-read-4k',
    'cores-rand-write-4k', 'degraded-rand-read-4k', 'degraded-rand-write-4k',
    'rebuild-rand-write-4k', 'rebuild-copy', 'unclean-load', 'resync', 'replace-leg',
    'failover-handover', 'failover-takeover'}


def vm_run_text():
    with open(os.path.join(ROOT, 'scripts', 'vm-run.sh')) as f:
        return f.read()


class Cases(unittest.TestCase):

    def test_names(self):
        names = [c.name for c in M.CASES]
        self.assertEqual(len(names), len(set(names)))
        for n in names:          # python/dnv_lane.py's rule for a case name
            self.assertTrue(n == n.lower() and n.replace('_', '').isalnum(), n)
        for n in M.HEADLINE + M.VARIANTS + M.SMOKE_CASES:
            self.assertIn(n, names)

    def test_matrices(self):
        self.assertEqual(M.case_names('lane'), [c.name for c in M.CASES
                                                if c.name not in M.FAILOVER_ONLY])
        self.assertEqual(M.case_names('aws-full'), M.case_names('lane'))
        self.assertEqual(M.case_names('smoke'), list(M.SMOKE_CASES))
        with self.assertRaises(ValueError):
            M.cases('big')

    def test_the_failover_matrix(self):
        """The matrix failover: x_failover and x_unclean, then the cases of this matrix alone
        (the hazard case, x_stale_read); the other matrices with their case counts (19, 4, 19,
        19), the hazard case in none of them."""
        self.assertEqual(M.MATRICES, ('lane', 'smoke', 'aws-full', 'aws-reduced', 'failover'))
        self.assertEqual(M.case_names('failover'), ['x_failover', 'x_unclean', 'x_stale_read'])
        self.assertEqual(M.FAILOVER_ONLY, ('x_stale_read',))
        for mx in M.MATRICES[:4]:
            self.assertNotIn('x_stale_read', M.case_names(mx), mx)
        self.assertEqual([len(M.case_names(mx)) for mx in M.MATRICES[:4]], [19, 4, 19, 19])
        for c in M.cases('failover'):
            self.assertEqual(M.core_points(c, 'failover'), [])
            self.assertEqual(M.spdk_points(c, 'failover'), [])
            self.assertEqual(M.extended(c, 'failover'), c.extended)
            self.assertEqual(M.expected_rows(c, 'failover'), M.expected_rows(c, 'lane'))
        self.assertEqual(M.BY_NAME['x_failover'].cfg['legs'], 2)
        self.assertEqual(M.BY_NAME['x_unclean'].cfg['legs'], 1)
        self.assertEqual(M.BY_NAME['x_stale_read'].cfg, M.BY_NAME['x_failover'].cfg)

    def test_the_hazard_case(self):
        """x_stale_read: the dnv baseline's configuration (two legs, the gate), one row per part
        of the lab's hazard step (metric stale-read, variant "part <part>"), the bookends; it
        needs the failover and hazard capabilities; its estimate counts each part."""
        c = M.BY_NAME['x_stale_read']
        self.assertEqual((c.stack, c.extended), ('dnv', ('stale_read',)))
        self.assertEqual(M.STALE_READ_PARTS, ('1', '1n', '2', '3'))
        self.assertEqual(M.expected_rows(c, 'failover'),
                         [M.Row('bring-up', '-', None, ''), M.Row('teardown', '-', None, '')]
                         + [M.Row('stale-read', '-', None, 'part %s' % x)
                            for x in ('1', '1n', '2', '3')])
        self.assertEqual(M.NEEDS['stale_read'], 'hazard')
        self.assertIsNone(M.skip_reason(c, 'skip'))
        self.assertEqual(M.skip_reason(c, 'skip', lambda cap: 'n/a: needs F8'
                                       if cap == 'hazard' else None), 'n/a: needs F8')
        self.assertEqual(M.skip_reason(c, 'skip', lambda cap: 'n/a: needs M5'
                                       if cap == 'failover' else None), 'n/a: needs M5')
        t = {'ramp_s': 1, 'runtime_s': 3, 'reps': 3, 'reps_variants': 1}
        s = M.extended_seconds('stale_read', 'dnv', t, GiB, ())
        self.assertGreaterEqual(s, 4 * M.STALE_READ_PART_S)
        self.assertEqual(M.estimate(c, 'failover', t, GiB, na=lambda cap: 'n/a: needs F8'), 2)

    def test_a_case_of_the_failover_matrix_alone(self):
        """A case named in FAILOVER_ONLY runs in the matrix failover, after its two cases, and
        in no other matrix: adding one is a line there (and its list in scripts/vm-run.sh)."""
        saved = M.FAILOVER_ONLY
        M.FAILOVER_ONLY = saved + ('x_resync',)
        try:
            self.assertEqual(M.case_names('failover'), ['x_failover', 'x_unclean',
                                                        'x_stale_read', 'x_resync'])
            for mx in ('lane', 'aws-full', 'aws-reduced'):
                names = M.case_names(mx)
                self.assertNotIn('x_resync', names, mx)
                self.assertEqual(len(names), 18, mx)
            self.assertEqual(M.case_names('smoke'), list(M.SMOKE_CASES))
        finally:
            M.FAILOVER_ONLY = saved
        self.assertIn('x_resync', M.case_names('lane'))
        self.assertNotIn('x_stale_read', M.case_names('lane'))

    def test_points(self):
        raw, stock = M.BY_NAME['raw'], M.BY_NAME['stock']
        self.assertNotIn('first-write-4k', [p.metric for p in M.core_points(raw, 'lane')])
        pts = M.core_points(stock, 'lane')
        self.assertEqual([p.metric for p in pts[:4]], ['first-write-4k'] * 2 + ['overwrite-4k'] * 2)
        self.assertEqual(pts[4].metric, 'fill-128k')
        self.assertEqual({(p.metric, p.qd) for p in pts if p.metric.startswith('rand')},
                         {(m, q) for m in ('rand-read-4k', 'rand-write-4k') for q in (1, 32, 128)})
        self.assertEqual(M.core_points(stock, 'smoke'), W.SMOKE)
        red = M.core_points(M.BY_NAME['dnv_legs3'], 'aws-reduced')
        self.assertNotIn('seq-read-128k', [p.metric for p in red])
        self.assertIn('seq-read-128k', [p.metric for p in M.core_points(stock, 'aws-reduced')])
        self.assertEqual(M.core_points(M.BY_NAME['x_failover'], 'lane'), [])

    def test_spdk_points_on_headline_only(self):
        for c in M.CASES:
            sp = M.spdk_points(c, 'lane')
            self.assertEqual(bool(sp), c.name in M.HEADLINE, c.name)
            self.assertTrue(all(p.host == 'spdk' for p in sp))
        self.assertEqual(M.spdk_points(M.BY_NAME['raw'], 'smoke'), [])

    def test_reps(self):
        t = {'reps': 3, 'reps_variants': 1}
        self.assertEqual(M.reps(M.BY_NAME['dnv_base'], t, 'aws-full'), 3)
        self.assertEqual(M.reps(M.BY_NAME['dnv_legs3'], t, 'aws-full'), 1)
        self.assertEqual(M.reps(M.BY_NAME['dnv_base'], t, 'smoke'), 1)
        self.assertEqual(M.reps(M.BY_NAME['dnv_base'], t, 'aws-reduced'), 1)


def spans_overlap(a, b):
    return a[0] < b[0] + b[1] and b[0] < a[0] + a[1]


class Steps(unittest.TestCase):
    """matrix.core_steps, for every case of every matrix, with the layouts'
    sizes and repetitions."""

    LAYOUTS = (('lane.json', 'lane'), ('aws-stage-a.json', 'aws-full'),
               ('aws-stage-a.json', 'aws-reduced'), ('aws-stage-a.json', 'smoke'))

    def each(self):
        for f, mx in self.LAYOUTS:
            lay = L.load(os.path.join(PERF_DIR, 'layouts', f))
            t = L.section(lay, 'timing')
            vol = L.section(lay, 'sizes')['volume_gib'] * GiB
            for c in M.cases(mx):
                n = M.reps(c, t, mx)
                cl = c.cfg.get('cluster', W.MiB)
                yield mx, c, n, vol, M.core_steps(c, mx, n, vol, cl)

    def test_a_fresh_cluster_is_never_written_twice_in_a_bring_up(self):
        """The first write and the fill of every repetition meet only clusters nobody wrote:
        their spans never overlap one another, and the overwrite's repetition i writes the
        first write's repetition i."""
        seen = 0
        for mx, c, n, vol, steps in self.each():
            fresh = [(st.point.metric, st.point.qd, st.span) for st in steps
                     if st.kind == 'point' and st.point.metric in ('first-write-4k', 'fill-128k')]
            for i, a in enumerate(fresh):
                for b in fresh[i + 1:]:
                    self.assertFalse(spans_overlap(a[2], b[2]), (mx, c.name, a, b))
            fw = [(st.point.qd, st.rep, st.span) for st in steps
                  if st.kind == 'point' and st.point.metric == 'first-write-4k']
            ow = [(st.point.qd, st.rep, st.span) for st in steps
                  if st.kind == 'point' and st.point.metric == 'overwrite-4k']
            self.assertEqual(fw, ow, (mx, c.name))
            seen += n > 1 and bool(fresh)
        self.assertTrue(seen)                   # the AWS headline cases repeat

    def test_the_whole_volume_holds_data_before_a_read(self):
        for mx, c, n, vol, steps in self.each():
            written = []
            for st in steps:
                if st.kind == 'fill':
                    written.append(st.span)
                elif st.point.timed and st.point.rw in W.READS:
                    cover = sorted(written)
                    end = 0
                    for off, length in cover:
                        self.assertLessEqual(off, end, (mx, c.name, cover))
                        end = max(end, off + length)
                    self.assertGreaterEqual(end, vol, (mx, c.name))
                    break
                elif not st.point.timed:
                    written.append(st.span)

    def test_replace_legs_fill_levels_are_what_they_say(self):
        """Each level is the share of the volume's clusters written before it: the first writes
        put data into every cluster of the volume's second half, so a replace at "fill 50 %"
        placed right after the fill of the first half would find 100 % of the volume holding
        data, and copy the same 128 regions as at "fill 100 %"."""
        seen = 0
        for mx, c, n, vol, steps in self.each():
            if 'replace_leg' not in M.extended(c, mx):
                continue
            cl = c.cfg.get('cluster', W.MiB)
            levels = M.replace_steps(steps)
            self.assertEqual([lv for _i, lv in levels], [0, 50, 100], (mx, c.name))
            self.assertEqual([i for i, _lv in levels], sorted(i for i, _lv in levels))
            for at, level in levels:
                written = set()
                for st in steps[:at]:
                    if st.kind == 'fill' or not st.point.timed and st.point.rw != 'read':
                        off, length = st.span
                        written.update(range(off // cl, (off + length) // cl))
                    elif st.point.timed and st.point.rw in ('write', 'randwrite'):
                        written.update(range(vol // cl))
                self.assertEqual(len(written) * 100 // (vol // cl), level,
                                 (mx, c.name, level, at))
            seen += 1
        self.assertTrue(seen)

    def test_the_rest_is_filled_once_after_the_fill(self):
        stock = M.core_steps(M.BY_NAME['stock'], 'aws-full', 3, 64 * GiB, W.MiB)
        kinds = [(st.kind, st.point.metric if st.point else None) for st in stock]
        i = kinds.index(('fill', None))
        self.assertEqual(kinds[i - 1], ('point', 'fill-128k'))
        self.assertEqual(kinds.count(('fill', None)), 1)
        self.assertEqual(stock[i].span, (32 * GiB, 32 * GiB))
        smoke = M.core_steps(M.BY_NAME['stock'], 'smoke', 1, 64 * GiB, W.MiB)
        self.assertNotIn('fill', [st.kind for st in smoke])     # nothing reads in the smoke

    def test_the_kernel_case_measures_the_kernel_drivers_floor(self):
        """The fio floor of a pcie drive runs in the kernel case (its phase has the
        drive on the kernel driver); the raw case keeps both kinds of row."""
        k = M.expected_rows(M.BY_NAME['kernel'], 'aws-full')
        self.assertIn(M.Row('floor-rand-read-4k', 'fio-dev', 32, ''), k)
        self.assertNotIn('spdk-pcie', [r.host for r in k])
        raw = M.expected_rows(M.BY_NAME['raw'], 'aws-full')
        self.assertEqual(len([r for r in raw if r.metric.startswith('floor-')]), 4)


class Rows(unittest.TestCase):

    def test_every_plan_metric_has_rows_in_the_lane_matrix(self):
        have = set()
        for c in M.cases('lane'):
            have.update(r.metric for r in M.expected_rows(c, 'lane', (1, 2)))
        self.assertEqual(PLAN_METRICS - have, set())

    def test_every_case_has_bookends(self):
        for c in M.cases('lane'):
            rows = M.expected_rows(c, 'lane')
            self.assertEqual(rows[:2], [M.Row('bring-up', '-', None, ''),
                                        M.Row('teardown', '-', None, '')])
            self.assertEqual(len(rows), len(set(rows)), c.name)

    def test_what_a_stack_cannot_give_stands_under_its_main_case(self):
        st = [r.metric for r in M.expected_rows(M.BY_NAME['stock'], 'lane')]
        for m in ('resync', 'replace-leg', 'failover-handover', 'failover-takeover'):
            self.assertIn(m, st)
            self.assertTrue(M.cannot_reason(M.BY_NAME['stock'], m).startswith('n/a:'))
        k = [r.metric for r in M.expected_rows(M.BY_NAME['kernel'], 'lane')]
        self.assertIn('failover-takeover', k)
        self.assertIn('no failover of its own', M.cannot_reason(M.BY_NAME['kernel'],
                                                                'failover-handover'))
        self.assertIsNone(M.cannot_reason(M.BY_NAME['stock_forklvol'], 'resync'))
        self.assertNotIn('resync', [r.metric for r in M.expected_rows(M.BY_NAME['x_cores_stock'],
                                                                      'lane')])

    def test_extended_rows(self):
        rows = M.expected_rows(M.BY_NAME['x_cores_dnv'], 'lane', (1, 2))
        self.assertIn(M.Row('cores-rand-write-4k', 'fio', 128, 'CN cores 2'), rows)
        self.assertIn(M.Row('cores-rand-read-4k', 'fio', 256, 'CN cores 1'), rows)
        self.assertEqual(len([r for r in rows if r.metric == 'replace-leg']), 0)
        base = M.expected_rows(M.BY_NAME['dnv_base'], 'lane')
        self.assertEqual([r.variant for r in base if r.metric == 'replace-leg'],
                         ['fill 0 %', 'fill 50 %', 'fill 100 %'])
        self.assertEqual(len([r for r in M.expected_rows(M.BY_NAME['x_resync'], 'lane')
                              if r.metric == 'resync']), 4)

    def test_the_adapter_rows_variant(self):
        """The raw case's rows through dnv_blk4k are the variant drive_sanity.py leaves out of
        the drive's figures (its ADAPTER): the matrix names it once (BLK4K_VARIANT)."""
        sys.path.insert(0, os.path.join(PERF_DIR, 'aws'))
        try:
            import drive_sanity
        finally:
            sys.path.remove(os.path.join(PERF_DIR, 'aws'))
        self.assertEqual(M.BLK4K_VARIANT, 'blk4k')
        self.assertEqual(drive_sanity.ADAPTER, M.BLK4K_VARIANT)

    def test_the_raw_cases_adapter_rows(self):
        """Decision row 51: the raw case owes 12 rows through dnv_blk4k (random read and write,
        QD 1, 32, 128, fio and spdk_nvme_perf, variant blk4k) in every matrix but the smoke; no
        other case owes them; the bare rows stay, the same points without the variant."""
        want = [M.Row(m, h, q, 'blk4k') for h in ('fio', 'spdk')
                for m in ('rand-read-4k', 'rand-write-4k') for q in (1, 32, 128)]
        self.assertEqual(sorted(M.extended_rows('blk4k', 'raw')), sorted(want))
        raw = M.BY_NAME['raw']
        for mx in ('lane', 'aws-full', 'aws-reduced'):
            rows = M.expected_rows(raw, mx)
            got = [r for r in rows if r.variant == M.BLK4K_VARIANT]
            self.assertEqual(sorted(got), sorted(want), mx)
            # the bare rows: the same points without the variant
            bare = [r._replace(variant='') for r in want]
            self.assertTrue(set(bare) <= set(rows), mx)
            self.assertEqual(len([r for r in rows if r.metric.startswith('floor-')]), 4)
            for c in M.cases(mx):
                if c.name != 'raw':
                    self.assertFalse([r for r in M.expected_rows(c, mx)
                                      if r.variant == M.BLK4K_VARIANT], (mx, c.name))
        self.assertFalse([r for c in M.cases('smoke') for r in M.expected_rows(c, 'smoke')
                          if r.variant == M.BLK4K_VARIANT])
        self.assertEqual(M.extended(raw, 'smoke'), ())


class Skips(unittest.TestCase):

    def test_kernel_on_the_lane(self):
        self.assertIn('n/a: lane', M.skip_reason(M.BY_NAME['kernel'], 'skip'))
        self.assertIsNone(M.skip_reason(M.BY_NAME['kernel'], 'full'))

    def test_milestones(self):
        def na(cap):
            return {'slices': 'n/a: needs M8', 'failover': 'n/a: needs M5',
                    'legs': 'n/a: needs M6'}.get(cap)
        self.assertEqual(M.skip_reason(M.BY_NAME['dnv_slices4'], 'skip', na), 'n/a: needs M8')
        self.assertEqual(M.skip_reason(M.BY_NAME['x_failover'], 'skip', na), 'n/a: needs M5')
        # x_resync's takeover is the failover capability's (by the standby): it needs that
        # one ("needs M5"), not the legs one ("needs M6")
        self.assertEqual(M.skip_reason(M.BY_NAME['x_resync'], 'skip', na), 'n/a: needs M5')
        self.assertIsNone(M.skip_reason(M.BY_NAME['x_resync'], 'skip',
                                        lambda cap: 'n/a: needs M6' if cap == 'legs' else None))
        self.assertIsNone(M.skip_reason(M.BY_NAME['dnv_base'], 'skip', na))
        self.assertIsNone(M.skip_reason(M.BY_NAME['x_unclean'], 'skip', na))


class Estimate(unittest.TestCase):

    def test_the_lane_matrix_takes_about_an_hour(self):
        lay = L.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))
        t = L.section(lay, 'timing')
        full = sum(x[5] for x in M.plan('lane', t, 1 * GiB, (1, 2), 'skip'))
        self.assertGreater(full, 40 * 60)
        self.assertLess(full, 75 * 60)
        text = M.plan_text('lane', 'lane', t, 1 * GiB, (1, 2), 'skip', banner='BANNER')
        self.assertEqual(text[0], 'BANNER')
        self.assertTrue(text[-1].startswith('estimated total'))

    def test_the_adapter_rows_take_their_time(self):
        """extended_seconds counts the 12 adapter rows (one repetition each), the adapter's
        bring-up and its verify (about 15 minutes on the AWS layout); without the option on the
        raw case's disk (blk4k False) they take none."""
        lay = L.load(os.path.join(PERF_DIR, 'layouts', 'aws-stage-a.json'))
        t = L.section(lay, 'timing')
        s = M.extended_seconds('blk4k', 'raw', t, 64 * GiB, (1, 2, 4, 8))
        point = t['ramp_s'] + t['runtime_s'] + M.POINT_OVERHEAD_S
        self.assertGreaterEqual(s, 12 * point + M.BLK4K_UP_S)
        self.assertGreater(s, 14 * 60)
        self.assertLess(s, 17 * 60)
        raw = M.BY_NAME['raw']
        pre = L.section(lay, 'devices')['precondition']
        with_ = M.estimate(raw, 'aws-reduced', t, 64 * GiB, precondition=pre)
        without = M.estimate(raw, 'aws-reduced', t, 64 * GiB, precondition=pre, blk4k=False)
        self.assertAlmostEqual(with_ - without, s)
        self.assertEqual(M.estimate(raw, 'smoke', t, 64 * GiB),
                         M.estimate(raw, 'smoke', t, 64 * GiB, blk4k=False))
        self.assertTrue(L.raw_blk4k(lay))
        self.assertFalse(L.raw_blk4k(L.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))))
        text = M.plan_text('lane', 'lane', t, GiB, (1, 2), 'skip', only=['raw'], blk4k=False)
        self.assertIn('blk4k: n/a: the disk has no option blk4k', '\n'.join(text))

    def test_the_aws_matrices_are_longer_and_smoke_is_short(self):
        lay = L.load(os.path.join(PERF_DIR, 'layouts', 'aws-stage-a.json'))
        t = L.section(lay, 'timing')
        pre = L.section(lay, 'devices')['precondition']
        full = sum(x[5] for x in M.plan('aws-full', t, 64 * GiB, (1, 2, 4, 8), 'full',
                                        precondition=pre))
        red = sum(x[5] for x in M.plan('aws-reduced', t, 64 * GiB, (1, 2, 4, 8), 'full',
                                       precondition=pre))
        smoke = sum(x[5] for x in M.plan('smoke', t, 64 * GiB, (1, 2, 4, 8), 'full'))
        self.assertGreater(red, smoke)
        self.assertLess(full, 14 * 3600)        # under 14 hours
        # the reduced option is worth offering (hours below aws-full's by a quarter)
        self.assertLess(red, 0.75 * full)


class Recorded(unittest.TestCase):
    """scripts/vm-run.sh records the cases of every matrix; README.md's suite table names the
    suite."""

    def test_lane_cases(self):
        self.assertRegex(vm_run_text(), r'(?m)^LANE_CASES\[perf\]=\$\{PERF_CASES\[lane\]\}$')

    def test_every_matrix(self):
        text = vm_run_text()
        text = text[text.index('declare -A PERF_CASES=('):]
        text = text[:text.index('\n)\n')]
        for mx in M.MATRICES:
            m = re.search(r'\[%s\]="([^"]*)"' % re.escape(mx), text)
            self.assertIsNotNone(m, 'PERF_CASES[%s] in scripts/vm-run.sh' % mx)
            self.assertEqual(m.group(1).split(), M.case_names(mx), mx)

    def test_readme_row(self):
        with open(os.path.join(ROOT, 'README.md')) as f:
            text = f.read()
        self.assertIn('scripts/vm-run.sh --variant release perf', text)


if __name__ == '__main__':
    unittest.main()
