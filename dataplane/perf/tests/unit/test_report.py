# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the table (perf/dnvperf/report.py), of what PASS means (sanity.py), of the CPU
arithmetic (cpu.py) and of the adapter to the lab's flows (extended.py). Pure: the report's
files go to a temporary folder."""

import json
import os
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

import dnvperf  # noqa: E402
from dnvperf import cpu, extended, report, sanity  # noqa: E402
from dnvperf import matrix as M  # noqa: E402


def point(metric='rand-read-4k', host='fio', qd=32, iops=100.0, variant='', **kw):
    p = {'metric': metric, 'host': host, 'qd': qd, 'variant': variant, 'iops': iops,
         'mib_s': iops * 4096 / 1048576.0, 'p50_us': 10.0, 'p99_us': 20.0, 'p999_us': 30.0,
         'seconds': None, 'cpu': {'cn_busy': 0.5, 'iops_per_cn_core': iops / 0.5,
                                  'box_us_per_io': 40.0, 'dn_bound': False},
         'problems': [], 'note': ''}
    p.update(kw)
    return p


def doc(case='dnv_base', points=(), na=(), **kw):
    d = {'case': case, 'stack': M.BY_NAME[case].stack, 'points': list(points), 'na': list(na),
         'problems': [], 'up_problems': [], 'leftovers': [], 'verify': {'ok': True},
         'complete': True, 'skipped': None}
    d.update(kw)
    return d


class Table(unittest.TestCase):

    def expected(self, *names):
        return [(n, M.BY_NAME[n].stack, M.expected_rows(M.BY_NAME[n], 'lane', (1, 2)))
                for n in names]

    def test_repetitions_fold_to_the_median(self):
        docs = [doc(points=[point(iops=100.0), point(iops=300.0)]),
                doc(points=[point(iops=200.0, cpu={'cn_busy': 0.9, 'dn_bound': True})])]
        rows = report.build_rows(docs, self.expected('dnv_base'))
        r = [x for x in rows if x['metric'] == 'rand-read-4k' and x['QD'] == 32
             and x['host'] == 'fio'][0]
        self.assertEqual((r['IOPS'], r['n']), (200.0, 3))
        self.assertIn('IOPS 100.0-300.0', r['note'])
        self.assertIn('DN-bound', r['note'])
        self.assertEqual(r['stack'], 'dnv')

    def test_missing_rows_say_why(self):
        docs = [doc(na=[{'metric': 'after-snapshot-4k', 'host': 'fio', 'qd': 32, 'variant': '',
                         'reason': 'n/a: needs M7'}])]
        rows = report.build_rows(docs, self.expected('dnv_base', 'stock'))
        snap = [x for x in rows if x['metric'] == 'after-snapshot-4k' and x['config'] ==
                'dnv_base'][0]
        self.assertEqual(snap['note'], 'n/a: needs M7')
        self.assertIsNone(snap['IOPS'])
        other = [x for x in rows if x['metric'] == 'rand-read-4k' and x['config'] ==
                 'dnv_base'][0]
        self.assertIn('not run', other['note'])
        stock = [x for x in rows if x['config'] == 'stock']
        self.assertTrue(all('no result of the case' in x['note'] for x in stock))
        # every expected row is in the table, in matrix order
        self.assertEqual(len(rows), sum(len(e[2]) for e in self.expected('dnv_base', 'stock')))
        self.assertEqual(rows[0]['metric'], 'bring-up')

    def test_a_failover_rows_lease_phase(self):
        """A failover row's note says whether the new primary skipped the lease wait (its
        summary's lease, or lease_skipped among its timing's steps) or waited, over its
        repetitions; a row with no failover point says nothing of it."""
        def fp(kind, lease=None, steps=None):
            fo = {'kind': kind, 'timing': {'steps': steps or {}}}
            if lease:
                fo['lease'] = lease
            return point('failover-' + kind, qd=1, iops=900.0, seconds=1.0, failover=fo)
        docs = [doc('x_failover', points=[fp('handover', 'skipped'), fp('takeover', 'waited')]),
                doc('x_failover', points=[fp('handover', steps={'lease_skipped': 1.0}),
                                          fp('takeover', steps={'lease_waited': 7.6})]),
                doc('x_failover', points=[fp('handover', 'skipped'), fp('takeover', 'skipped')])]
        rows = report.build_rows(docs, self.expected('x_failover'))
        by = {x['metric']: x for x in rows if x['metric'].startswith('failover-')}
        self.assertIn('lease wait skipped', by['failover-handover']['note'])
        self.assertIn('lease wait: skipped 1, waited 2 of 3', by['failover-takeover']['note'])
        self.assertEqual(report.lease_note([fp('takeover', 'waited')] * 2), 'lease waited')
        self.assertEqual(report.lease_note([fp('takeover'), fp('takeover', 'waited')]),
                         'lease wait: waited 1, neither 1 of 2')
        self.assertIsNone(report.lease_note([point()]))
        self.assertIsNone(report.lease_phase(point()))

    def test_variant_rows(self):
        docs = [doc('x_cores_dnv', points=[point('cores-rand-read-4k', qd=128,
                                                 variant='CN cores 2')])]
        rows = report.build_rows(docs, self.expected('x_cores_dnv'))
        r = [x for x in rows if x['variant'] == 'CN cores 2'
             and x['metric'] == 'cores-rand-read-4k'][0]
        self.assertEqual(r['n'], 1)
        self.assertTrue(r['note'].startswith('CN cores 2'))

    def test_files_and_banner(self):
        docs = [doc(points=[point()])]
        meta = {'layout_name': 'lane', 'numbers': 'discard', 'matrix': 'lane',
                'cpu_model': 'x', 'cpus': 8, 'kernel': 'k', 'drives': [], 'source': 's',
                'date': 'd'}
        with tempfile.TemporaryDirectory() as d:
            rows, paths = report.write(d, docs, self.expected('dnv_base'), meta,
                                       dnvperf.DISCARD_BANNER)
            with open(paths['perf_table.md']) as f:
                md = f.read()
            self.assertTrue(md.startswith(dnvperf.DISCARD_BANNER))
            self.assertIn('| ' + ' | '.join(report.COLUMNS) + ' |', md)
            with open(paths['perf_table.tsv']) as f:
                tsv = f.read().splitlines()
            self.assertEqual(tsv[0], '# ' + dnvperf.DISCARD_BANNER)
            self.assertEqual(tsv[len(report.header(meta, 'B'))].split('\t'),
                             list(report.COLUMNS))
            with open(paths['perf.json']) as f:
                pj = json.load(f)
            self.assertEqual(pj['banner'], dnvperf.DISCARD_BANNER)
            self.assertEqual(len(pj['rows']), len(rows))
            os.makedirs(os.path.join(d, 'dnv_base'))
            with open(os.path.join(d, 'dnv_base', 'samples.json'), 'w') as f:
                json.dump(docs[0], f)
            self.assertEqual(report.read_docs(d), docs)

    def test_fio_cpus_in_the_header(self):
        """The header names the CPUs fio ran on per connection (samples.json "head"/"heads":
        "fio"), the layout's, the queue groups and the cases; a choice whose CPUs shared a queue
        says so."""
        ok = {'cpus': [1, 7], 'layout_cpus': [1, 3], 'groups': {'1': '4-7', '0': '0-3'},
              'unit': 'CPU', 'problem': None}
        bad = dict(ok, cpus=[1, 3], problem='fio\'s CPUs 1,3 share hardware queues: ...')
        docs = [doc(head={'fio': ok}), doc('x_cores_dnv', heads={'cores1': {'fio': ok},
                                                                  'cores2': {'fio': bad}}),
                doc('stock', head={'mq': {}}), doc('kernel')]
        lines = report.header({}, None, json.loads(json.dumps(docs)))
        self.assertIn('fio CPUs 1,7 (the layout\'s 1,3; by CPU) one per hardware queue of the '
                      'head (queue 0: 0-3; queue 1: 4-7): dnv_base, x_cores_dnv', lines)
        self.assertIn('fio CPUs 1,3 (the layout\'s 1,3; by CPU) SHARE a hardware queue of the '
                      'head (queue 0: 0-3; queue 1: 4-7): x_cores_dnv', lines)
        self.assertEqual(len(report.header({}, None, docs)), len(report.header({}, None)) + 2)

    def test_fio_cpus_refused_or_not_known(self):
        """A refused connection says so (no point on it, and why); queue groups that were not
        read say fio's CPUs may share a queue, not that they did."""
        refused = {'cpus': [3, 1], 'layout_cpus': [1, 3], 'groups': {'0': '0-3', '1': '4-7'},
                   'unit': 'physical core', 'problem': 'fio\'s CPUs 1,3 share ...',
                   'kind': 'share', 'refused': True}
        unknown = {'cpus': [1, 3], 'layout_cpus': [1, 3], 'groups': {}, 'unit': 'CPU',
                   'problem': 'nvme0n1 shows no hardware queue; ...', 'kind': 'groups',
                   'refused': False}
        lines = report.header({}, None, [doc('stock', head={'fio': refused}),
                                         doc('raw', head={'fio': unknown})])
        self.assertIn('fio CPUs 3,1 (the layout\'s 1,3; by physical core) REFUSED, no point on '
                      'this connection: fio\'s CPUs would share a hardware queue of the kernel '
                      'host (queue 0: 0-3; queue 1: 4-7): stock', lines)
        self.assertIn('fio CPUs 1,3 (the layout\'s 1,3; by CPU) may share a hardware queue of '
                      'the head (its queue groups are not known) (queues not read): raw', lines)

    def test_no_banner_when_reported(self):
        self.assertNotIn(dnvperf.DISCARD_BANNER, report.header({}, None))

    def test_the_governor_in_the_header(self):
        """The CPU frequency record of the run's start (meta "cpufreq", cpufreq.lines) after the
        CPU line: none, read only, before and after, refused; from perf.json too (string CPU
        keys); a meta without it gives the header without those lines."""
        st = {'driver': 'intel_pstate', 'governor': 'powersave', 'available': ['performance',
                                                                               'powersave'],
              'epp': 'balance_performance'}
        on = dict(st, governor='performance', epp='performance')
        recs = {
            'none': {'want': 'performance', 'control': False, 'before': {0: None}, 'after': None,
                     'errors': {}},
            'read': {'want': None, 'control': True, 'before': {0: st, 1: st}, 'after': None,
                     'errors': {}},
            'set': {'want': 'performance', 'control': True, 'before': {0: st, 1: st},
                    'after': {0: on, 1: on}, 'errors': {}},
            'refused': {'want': 'performance', 'control': True, 'before': {0: st, 1: st},
                        'after': {0: on, 1: st}, 'errors': {1: 'OSError: Permission denied'}},
        }
        base = len(report.header({}))
        for name, rec in recs.items():
            lines = report.header({'cpufreq': rec, 'cpu_model': 'x'})
            back = report.header({'cpufreq': json.loads(json.dumps(rec)), 'cpu_model': 'x'})
            self.assertEqual(lines, back, name)
            self.assertTrue(lines[1].startswith('CPU x;'), name)
            self.assertTrue(lines[2].startswith('CPU frequency'), name)
        self.assertEqual(len(report.header({'cpufreq': recs['set']})), base + 2)
        self.assertIn('CPU frequency after: governor performance (EPP performance) on CPUs 0-1 '
                      '(the layout asks for performance)', report.header({'cpufreq':
                                                                          recs['set']}))
        self.assertIn('CPU frequency: REFUSED: CPU(s) 1 did not take',
                      report.header({'cpufreq': recs['refused']})[4])
        self.assertIn('no frequency control', report.header({'cpufreq': recs['none']})[2])
        self.assertIn('not changed (the layout does not ask)',
                      report.header({'cpufreq': recs['read']})[2])

    def test_the_checks_in_the_header(self):
        """The layout line names the numbers and the checks the run made (meta "checks"); a
        meta without the key gives the line without the checks."""
        meta = {'layout_name': 'aws-rehearsal', 'numbers': 'discard', 'checks': 'full',
                'matrix': 'aws-reduced'}
        banner = dnvperf.discard_banner({'name': 'aws-rehearsal', 'numbers': 'discard'})
        lines = report.header(meta, banner)
        self.assertEqual(lines[0], 'NUMBERS DISCARDED: aws-rehearsal run, not a measurement')
        self.assertEqual(lines[1], 'layout aws-rehearsal (numbers: discard; checks: full), '
                                   'matrix aws-reduced')
        del meta['checks']
        self.assertEqual(report.header(meta)[0],
                         'layout aws-rehearsal (numbers: discard), matrix aws-reduced')


class Sanity(unittest.TestCase):

    def rows(self):
        return [M.Row('bring-up', '-', None, ''), M.Row('rand-read-4k', 'fio', 32, '')]

    def test_pass(self):
        d = doc(points=[point('bring-up', '-', None, cpu=None), point()])
        self.assertEqual(sanity.problems(d, self.rows()), [])

    def test_each_check(self):
        d = doc(points=[point('bring-up', '-', None, cpu=None),
                        point(problems=['2 IO errors'])],
                up_problems=['raid pr0 state offline'], leftovers=['dn1: lvol x'],
                verify={'ok': False, 'problems': ['crc']})
        text = '\n'.join(sanity.problems(d, self.rows()))
        for needle in ('2 IO errors', 'bring-up: raid', 'teardown: dn1', 'verify: '):
            self.assertIn(needle, text)

    def test_cpu_and_rows_and_end(self):
        d = doc(points=[point(cpu=None)])
        text = '\n'.join(sanity.problems(d, self.rows()))
        self.assertIn('no CPU sample', text)
        self.assertIn('rows without numbers or a reason: bring-up', text)
        d = doc(points=[point('bring-up', '-', None, cpu=None), point()], complete=False)
        self.assertIn('the case did not run to its end', sanity.problems(d, self.rows()))

    def test_expected_failures_and_skips(self):
        d = doc(points=[point('bring-up', '-', None, cpu=None),
                        point(problems=['x'], expect_errors=True)])
        self.assertEqual(sanity.problems(d, self.rows()), [])
        d = doc(skipped='n/a: lane', points=[], na=[], complete=True)
        self.assertEqual(sanity.problems(d, self.rows()), [])


class Cpu(unittest.TestCase):

    STAT0 = ('cpu  100 0 100 1000 0 0 0 0 0 0\n'
             'cpu0 10 0 10 100 5 0 0 0 0 0\ncpu1 20 0 20 200 0 0 0 0 0 0\nintr 1 2\n')
    STAT1 = ('cpu  200 0 200 2000 0 0 0 0 0 0\n'
             'cpu0 60 0 20 150 10 0 0 0 0 0\ncpu1 25 0 25 400 0 0 0 0 0 0\n')

    def test_proc_stat(self):
        a, b = cpu.parse_proc_stat(self.STAT0), cpu.parse_proc_stat(self.STAT1)
        self.assertEqual(a[0], (20, 125))
        d = cpu.box_delta(a, b, host_cpus=[1])
        self.assertEqual((d['busy_s'], d['host_busy_s'], d['other_busy_s']), (0.7, 0.1, 0.6))
        self.assertEqual(cpu.us_per_io(0.7, 7000), 100.0)
        self.assertIsNone(cpu.us_per_io(0.7, 0))

    def test_reactors(self):
        r0 = {'pid': 5, 'reactors': [{'lcore': 0, 'busy': 100, 'idle': 900},
                                     {'lcore': 1, 'busy': 0, 'idle': 0}]}
        r1 = {'pid': 5, 'reactors': [{'lcore': 0, 'busy': 400, 'idle': 1600},
                                     {'lcore': 1, 'busy': 0, 'idle': 0}]}
        self.assertEqual(cpu.reactor_delta(r0, r1), {0: 0.3, 1: 0.0})
        self.assertIsNone(cpu.reactor_delta(r0, dict(r1, pid=6)))
        s = cpu.summarize({'cn_a': {0: 0.3, 1: 0.2}, 'dn1': {4: 0.95}},
                          {'cn_a': 'cn', 'dn1': 'dn'}, 'cn_a', 1000.0)
        self.assertEqual((s['cn_busy'], s['iops_per_cn_core'], s['dn_bound']), (0.5, 2000.0,
                                                                                True))
        s = cpu.summarize({'dn1': {4: 0.5}}, {'dn1': 'dn'}, None, 1000.0)
        self.assertIsNone(s['cn_busy'])
        self.assertFalse(s['dn_bound'])


class Extended(unittest.TestCase):
    """The adapter to the lab's flows: n/a while a capability's flows are missing; a call that
    does not bind to a present flow is an error (checked here, on the build host)."""

    def test_no_capability_is_a_misfit(self):
        for cap in extended.CAPS:
            state, text = extended.status(cap)
            self.assertIn(state, ('ok', 'na'), text)
            if state == 'na':
                self.assertEqual(text, 'n/a: needs %s' % extended.CAPS[cap][0])

    def test_needs(self):
        self.assertIsNone(extended.needs('snapshot', 'stock'))
        self.assertIsNone(extended.needs('degraded', 'kernel'))
        self.assertIsNone(extended.needs('cores', 'dnv'))
        for m, cap in M.NEEDS.items():
            self.assertEqual(extended.needs(m, 'dnv'), extended.na(cap))

    def test_fit(self):
        def f(w, pool, leg, how, hold=False):
            return None
        self.assertEqual(extended.fit_problem(f, (1, 2, 3, 'rpc'), {}), '')
        self.assertIn('missing', extended.fit_problem(f, (1, 2), {}))
        self.assertIn('unexpected', extended.fit_problem(f, (1, 2, 3, 4), {'rate': 1}))

    def test_misfit_raises(self):
        saved = dict(extended._CACHE)
        try:
            extended._CACHE['legs'] = ('misfit', 'dnvlab.legflows.fail_leg does not take it')
            with self.assertRaises(extended.Misfit):
                extended.na('legs')
        finally:
            extended._CACHE.clear()
            extended._CACHE.update(saved)

    def test_all_status(self):
        st = extended.all_status()
        self.assertEqual(sorted(st), sorted(extended.CAPS))


if __name__ == '__main__':
    unittest.main()
