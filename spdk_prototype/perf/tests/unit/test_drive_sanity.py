# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of perf/aws/drive_sanity.py, the drive-sanity check of an AWS run: the raw
drive's best bare random-read and random-write rows against half of the layout's documented
figures, on a hand-written table (samples/perf_drive_sanity.json) and on one written by the
kit's own report.write, so that a renamed column breaks the check here first. Pure: files go to
temporary folders."""

import contextlib
import copy
import io
import json
import os
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..', 'aws'))
sys.path.insert(0, os.path.join(HERE, '..', '..'))

import drive_sanity as D  # noqa: E402
from dnvperf import matrix as M  # noqa: E402
from dnvperf import report  # noqa: E402

SAMPLE = os.path.join(HERE, 'samples', 'perf_drive_sanity.json')


def sample():
    with open(SAMPLE) as f:
        return json.load(f)


def run(argv):
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        rc = D.main(argv)
    return rc, out.getvalue(), err.getvalue()


def write(folder, doc, name='perf.json'):
    os.makedirs(folder, exist_ok=True)
    p = os.path.join(folder, name)
    with open(p, 'w') as f:
        json.dump(doc, f)
    return p


class Sample(unittest.TestCase):

    def test_pass(self):
        rc, out, err = run([SAMPLE])
        self.assertEqual(rc, 0, err)
        self.assertTrue(out.rstrip().endswith('drive sanity: PASS'))
        self.assertIn('random read: best 251000 IOPS (floor-rand-read-4k, host spdk-pcie, QD 32) '
                      'against the bar 200000 (half of 400000): pass', out)
        self.assertIn('random write: best 121000 IOPS (floor-rand-write-4k, host spdk-pcie, '
                      'QD 32) against the bar 110000 (half of 220000): pass', out)
        self.assertIn('(meta.layout.devices.documented_iops)', out)

    def test_fail_on_read(self):
        rc, out, err = run(['--read', '600000', SAMPLE])
        self.assertEqual(rc, 1)
        self.assertIn('random read: best 251000 IOPS', out)
        self.assertIn('(half of 600000): FAIL', out)
        self.assertIn('(half of 220000): pass', out)
        self.assertTrue(out.rstrip().endswith('drive sanity: FAIL'))

    def test_fail_on_write(self):
        doc = sample()
        doc['meta']['layout']['devices']['documented_iops']['rand_write_4k'] = 300000
        with tempfile.TemporaryDirectory() as d:
            rc, out, err = run([write(d, doc)])
        self.assertEqual(rc, 1)
        self.assertIn('(half of 400000): pass', out)
        self.assertIn('random write: best 121000 IOPS (floor-rand-write-4k, host spdk-pcie, '
                      'QD 32) against the bar 150000 (half of 300000): FAIL', out)
        self.assertTrue(out.rstrip().endswith('drive sanity: FAIL'))

    def test_null_rows_are_skipped(self):
        doc = sample()
        for r in doc['rows']:
            if r['stack'] == 'raw' and r['host'] == 'spdk-pcie':
                r['IOPS'] = None                        # the floors n/a: the fio/spdk rows count
        ok, lines = D.verdict(doc)
        self.assertFalse(ok)
        self.assertIn('random read: best 205000 IOPS (rand-read-4k, host spdk, QD 128) against '
                      'the bar 200000 (half of 400000): pass', lines)
        self.assertTrue(any(ln.startswith('random write: best 89204 IOPS (rand-write-4k, host '
                                          'fio, QD 128)') and ln.endswith('FAIL')
                            for ln in lines), lines)
        for r in doc['rows']:
            if r['stack'] == 'raw' and r['metric'] in D.READ and not r['variant']:
                r['IOPS'] = None
        with self.assertRaises(D.Unusable):            # no read row with a number at all
            D.verdict(doc)

    def test_adapter_and_other_stacks_are_ignored(self):
        """The adapter's rows (variant blk4k) and the stock stack's are far above the bar in the
        sample; with the bare rows below it the check fails, and the adapter's best is printed
        for information."""
        rc, out, err = run(['--read', '1000000', '--write', '1000000', SAMPLE])
        self.assertEqual(rc, 1)
        self.assertIn('through the adapter (information only): random read best 950000 IOPS '
                      '(rand-read-4k, host fio, QD 128)', out)
        self.assertIn('through the adapter (information only): random write best 500000 IOPS',
                      out)
        self.assertNotIn('990000', out)
        self.assertIn('(given)', out)

    def test_another_case_of_the_raw_stack_is_not_the_bare_drive(self):
        """Only case "raw" counts as the bare drive, not every row of stack raw with an empty
        variant: the adapter's rows as a case of their own (case raw_blk4k here, stack raw,
        variant empty) are not the bare drive's."""
        doc = sample()
        extra = [dict(r, config='raw_blk4k', IOPS=777000) for r in doc['rows']
                 if r['config'] == 'raw' and r['metric'] in D.READ + D.WRITE
                 and not r['variant'] and r['IOPS'] is not None]
        self.assertTrue(extra)
        doc['rows'] += extra
        ok, lines = D.verdict(doc, read=1000000, write=1000000)
        self.assertFalse(ok)
        self.assertFalse([ln for ln in lines if '777000' in ln], lines)
        self.assertIn('random read: best 251000 IOPS (floor-rand-read-4k, host spdk-pcie, QD 32) '
                      'against the bar 500000 (half of 1000000): FAIL', lines)
        doc['rows'] = [r for r in doc['rows'] if r['config'] != 'raw' or r['variant']]
        with self.assertRaises(D.Unusable):            # no bare row of case raw at all
            D.verdict(doc)

    def test_missing_figures(self):
        doc = sample()
        del doc['meta']['layout']['devices']['documented_iops']
        with tempfile.TemporaryDirectory() as d:
            p = write(d, doc)
            rc, out, err = run([p])
            self.assertEqual(rc, 2)
            self.assertIn('meta.layout.devices.documented_iops.rand_read_4k', err)
            self.assertIn('drive sanity: unusable input', out)
            rc, out, err = run(['--read', '400000', p])
            self.assertEqual(rc, 2)                    # the write figure is still missing
            self.assertIn('rand_write_4k', err)
            rc, out, err = run(['--read', '400000', '--write', '220000', p])
            self.assertEqual(rc, 0)
        doc['meta'] = None
        self.assertRaises(D.Unusable, D.figures, doc)

    def test_folder_search(self):
        with tempfile.TemporaryDirectory() as d:
            rc, out, err = run([d])
            self.assertEqual(rc, 2)
            self.assertIn('holds 0 perf.json files', err)
            write(os.path.join(d, 'vm', 'harness', 'ts', 'perf'), sample())
            rc, out, err = run([d])
            self.assertEqual(rc, 0, err)
            self.assertIn(os.path.join('vm', 'harness', 'ts', 'perf', 'perf.json'), out)
            write(os.path.join(d, 'vm', 'harness', 'ts2', 'perf'), sample())
            rc, out, err = run([d])
            self.assertEqual(rc, 2)
            self.assertIn('holds 2 perf.json files', err)
            rc, out, err = run([os.path.join(d, 'nothing-here')])
            self.assertEqual(rc, 2)
            self.assertIn('no such file or folder', err)
            bad = write(d, {'rows': 'no'}, 'other.json')
            rc, out, err = run([bad])
            self.assertEqual(rc, 2)
            with open(bad, 'w') as f:
                f.write('{not json')
            rc, out, err = run([bad])
            self.assertEqual(rc, 2)

    def test_the_banner_is_shown(self):
        doc = sample()
        doc['banner'] = 'NUMBERS DISCARDED: rehearsal'
        ok, lines = D.verdict(doc)
        self.assertTrue(ok)
        self.assertEqual(lines[0], 'NUMBERS DISCARDED: rehearsal')


class ThroughTheKitsTable(unittest.TestCase):
    """A perf.json as report.write writes it, from the raw case's samples: its row keys are the
    ones the check reads."""

    def point(self, metric, host, qd, iops, variant=''):
        return {'metric': metric, 'host': host, 'qd': qd, 'variant': variant, 'rep': 1,
                'iops': iops, 'mib_s': iops * 4096 / 1048576.0, 'p50_us': 10.0, 'p99_us': 20.0,
                'p999_us': 30.0, 'seconds': None,
                'cpu': {'cn_busy': 0.5, 'iops_per_cn_core': iops / 0.5, 'box_us_per_io': 4.0,
                        'dn_bound': False}, 'problems': [], 'note': ''}

    def test_report_write(self):
        raw = M.BY_NAME['raw']
        pts = [self.point('rand-read-4k', 'fio', 128, 180000.0),
               self.point('rand-write-4k', 'fio', 128, 100000.0),
               self.point('floor-rand-read-4k', 'spdk-pcie', 32, 230000.0),
               self.point('floor-rand-write-4k', 'spdk-pcie', 32, 115000.0)]
        doc = {'case': 'raw', 'stack': raw.stack, 'points': pts, 'na': [], 'problems': [],
               'up_problems': [], 'leftovers': [], 'verify': {'ok': True}, 'complete': True,
               'skipped': None}
        expected = [('raw', raw.stack, M.expected_rows(raw, 'aws-reduced', (1, 2, 4, 8)))]
        meta = {'layout_name': 'aws-stage-a', 'numbers': 'report', 'matrix': 'aws-reduced',
                'cpu_model': 'x', 'cpus': 128, 'kernel': 'k', 'drives': [], 'source': 's',
                'date': 'd', 'layout': {'name': 'aws-stage-a', 'devices': {
                    'documented_iops': {'rand_read_4k': 400000, 'rand_write_4k': 220000}}}}
        with tempfile.TemporaryDirectory() as d:
            report.write(d, [copy.deepcopy(doc)], expected, meta, None)
            rc, out, err = run([d])
            self.assertEqual(rc, 0, out + err)
            self.assertIn('random read: best 230000 IOPS (floor-rand-read-4k, host spdk-pcie, '
                          'QD 32)', out)
            self.assertIn('random write: best 115000 IOPS (floor-rand-write-4k, host '
                          'spdk-pcie, QD 32)', out)
            doc['points'][2]['iops'] = 190000.0     # below the bar of 200000; fio's 180000 too
            report.write(d, [doc], expected, meta, None)
            rc, out, err = run([os.path.join(d, 'perf.json')])
            self.assertEqual(rc, 1, out + err)
            self.assertIn('random read: best 190000 IOPS', out)


if __name__ == '__main__':
    unittest.main()
