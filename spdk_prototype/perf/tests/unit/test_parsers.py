# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the hosts' parsers on recorded sample outputs (samples/, written from the tools'
documented formats: fio's JSON report and logs, spdk_nvme_perf's report from
spdk-26.09/app/spdk_nvme_perf/perf.c): perf/dnvperf/hosts/fio.py and nvmeperf.py. Pure."""

import os
import sys
import unittest

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))

from dnvperf import drives  # noqa: E402
from dnvperf.hosts import fio, nvmeperf  # noqa: E402

SAMPLES = os.path.join(HERE, 'samples')


def sample(name):
    with open(os.path.join(SAMPLES, name)) as f:
        return f.read()


class FioJson(unittest.TestCase):

    def test_randread(self):
        r = fio.parse(sample('fio_randread_qd32.json'))
        self.assertEqual(r['version'], 'fio-3.36')
        self.assertEqual(r['direction'], 'read')
        self.assertEqual(r['iops'], 40000.12)
        self.assertEqual(r['mib_s'], 156.25)
        self.assertEqual((r['p50_us'], r['p99_us'], r['p999_us']), (765.952, 1597.44, 4227.072))
        self.assertEqual(r['ios'], 120000)
        self.assertEqual(r['read']['max_us'], 9800.0)
        self.assertEqual(fio.result_problems(r), [])

    def test_errors(self):
        r = fio.parse(sample('fio_randwrite_qd128_errors.json'))
        self.assertEqual(r['direction'], 'write')
        self.assertEqual(r['iops'], 80000.0)
        self.assertEqual(r['p99_us'], 3489.792)
        probs = fio.result_problems(r)
        self.assertTrue(any('fio error 5' in p for p in probs))
        self.assertTrue(any('3 IO errors' in p for p in probs))

    def test_no_report(self):
        with self.assertRaises(fio.FioError):
            fio.parse('fio: failed to open /dev/x\n')
        with self.assertRaises(fio.FioError):
            fio.parse('{"jobs": [}')
        with self.assertRaises(fio.FioError):
            fio.parse('{"jobs": []}')

    def test_no_io(self):
        r = fio.parse('{"jobs": [{"error": 0, "read": {}, "write": {}, "trim": {}}]}')
        self.assertIn('no IO (IOPS 0)', fio.result_problems(r))
        self.assertEqual(fio.result_problems(r, expect_io=False), [])

    def test_several_jobs_are_summed(self):
        one = ('{"error": 0, "read": {"iops": 10.0, "total_ios": 30, "bw_bytes": 40960}, '
               '"write": {}, "trim": {}}')
        r = fio.parse('{"jobs": [%s, %s]}' % (one, one))
        self.assertEqual((r['iops'], r['ios']), (20.0, 60))


class FioLogs(unittest.TestCase):

    def test_latency(self):
        e = fio.parse_log(sample('fio_lat.1.log')) + fio.parse_log(sample('fio_lat.2.log'))
        self.assertEqual(len(e), 6)
        ms, at = fio.longest_latency_ms(sorted(e))
        self.assertEqual((ms, at), (1834.0, 2400))
        self.assertEqual(fio.longest_latency_ms([]), (None, None))

    def test_read_logs_merges_jobs(self):
        e = fio.read_logs(os.path.join(SAMPLES, 'fio'), 'lat')
        self.assertEqual(len(e), 6)
        self.assertEqual(e[0][0], 5)

    def test_iops_and_recovery(self):
        s = fio.iops_series(fio.parse_log(sample('fio_iops.1.log')))
        self.assertEqual(s[0], (1000, 2000))
        rec = fio.recovery(s, 10000)
        self.assertEqual(rec['first_s_iops'], (2000 + 6000 + 9100 + 10000 + 10100) / 5.0)
        self.assertEqual(rec['to_90_s'], 3.0)
        self.assertEqual(rec['mean'], round(sum(v for _, v in s) / 6.0, 1))
        self.assertIsNone(fio.recovery(s, 50000)['to_90_s'])
        self.assertEqual(fio.recovery([], 1)['mean'], None)
        # how many windows the first mean has, and the run's length (a 3 s run: 3, not 5)
        self.assertEqual((rec['first_n'], rec['run_s']), (5, 6.0))
        short = fio.recovery(s[:3], 50000)
        self.assertEqual((short['first_n'], short['run_s'], short['to_90_s']), (3, 3.0, None))

    def test_series_sums_equal_times(self):
        self.assertEqual(fio.iops_series([(1000, 5, 1), (1000, 7, 1), (2000, 1, 1)]),
                         [(1000, 12), (2000, 1)])


class NvmePerfReport(unittest.TestCase):

    def test_one_core(self):
        r = nvmeperf.parse(sample('nvmeperf_qd32_one_core.txt'))
        self.assertEqual(r['iops'], 52345.67)
        self.assertEqual(r['mib_s'], 204.48)
        self.assertEqual(r['avg_us'], 611.21)
        self.assertEqual(sorted(r['cores']), [7])
        self.assertIn('subnqn:nqn.2026-12.io.dnvperf:raw:1', r['cores'][7]['device'])
        self.assertEqual((r['p50_us'], r['p99_us'], r['p999_us']), (592.896, 1146.88, 2015.232))
        self.assertEqual(r['errors'], [])
        self.assertEqual(nvmeperf.result_problems(r, 0), [])

    def test_four_cores_take_the_largest_percentile(self):
        r = nvmeperf.parse(sample('nvmeperf_qd128_four_cores.txt'))
        self.assertEqual(r['iops'], 80500.0)
        self.assertEqual(sorted(r['cores']), [1, 2, 3, 4])
        self.assertEqual((r['p50_us'], r['p99_us'], r['p999_us']), (1600.0, 3200.0, 7000.0))

    def test_failed_run(self):
        with self.assertRaises(nvmeperf.NvmePerfError):
            nvmeperf.parse(sample('nvmeperf_failed.txt'))

    def test_no_total_line_with_one_namespace(self):
        text = '\n'.join(ln for ln in sample('nvmeperf_qd32_one_core.txt').splitlines()
                         if not ln.startswith('Total'))
        self.assertEqual(nvmeperf.parse(text)['iops'], 52345.67)

    def test_problems(self):
        self.assertIn('spdk_nvme_perf rc 1', nvmeperf.result_problems({'iops': 5.0}, 1))
        self.assertIn('no IO (IOPS 0)', nvmeperf.result_problems({'iops': 0}, 0))
        self.assertTrue(nvmeperf.result_problems({'iops': 1.0, 'errors': ['x failed']}, 0))

    def test_qpair_teardown_line_of_a_sound_run(self):
        # a raw case's run (QD 32, exit status 0): SPDK v26.09 logs the free of each TCP IO
        # qpair after the run as a "CQ transport error -6"
        text = sample('nvmeperf_qd32_teardown_line.txt')
        args = text.splitlines()[2][2:].split(' ')
        r = nvmeperf.parse(text)
        self.assertEqual(r['errors'], [])
        self.assertEqual(len(r['teardown']), 1)
        self.assertIn('DISCONNECTED] CQ transport error -6', r['teardown'][0])
        r['args'] = args
        self.assertEqual(nvmeperf.io_qpairs(args), 1)
        self.assertEqual(nvmeperf.result_problems(r, 0), [])
        # after a failed run the line counts
        self.assertTrue(any('qpair teardown' in p for p in nvmeperf.result_problems(r, 1)))
        # more lines than the run had IO qpairs: one was lost during the run
        r2 = dict(r, teardown=r['teardown'] * 2)
        self.assertTrue(any('qpair teardown' in p for p in nvmeperf.result_problems(r2, 0)))

    def test_other_disconnect_errors_still_count(self):
        text = sample('nvmeperf_qd32_teardown_line.txt')
        for other in ('CQ transport error -6 (No such device or address)'.replace('-6', '-5'),
                      'NVMe io qpair process completion error',
                      'Read completed with error (sct=0, sc=6)'):
            bad = text.replace('CQ transport error -6 (No such device or address)', other) \
                if 'CQ' in other else text + other + '\n'
            r = nvmeperf.parse(bad)
            self.assertTrue(r['errors'], other)
            self.assertTrue(nvmeperf.result_problems(r, 0), other)
        # the same line on a qpair that is not DISCONNECTED is an error
        r = nvmeperf.parse(text.replace(',DISCONNECTED]', ',ENABLED]'))
        self.assertTrue(r['errors'])

    def test_io_qpairs(self):
        self.assertEqual(nvmeperf.io_qpairs(['x', '-c', '0x1e', '-P', '1']), 4)
        self.assertEqual(nvmeperf.io_qpairs(['x', '-c', '0x80', '-P', '2']), 2)
        self.assertEqual(nvmeperf.io_qpairs(['x', '-q', '1']), 1)
        self.assertIsNone(nvmeperf.io_qpairs(None))


class Checks(unittest.TestCase):

    def test_sized_runs_owe_their_region(self):
        r = fio.parse(sample('fio_randread_qd32.json'))
        n = r['read']['total_ios']
        self.assertEqual(fio.result_problems(r, expect_ios=n), [])
        self.assertTrue(fio.result_problems(r, expect_ios=n + 1))
        self.assertTrue(fio.result_problems(r, expect_bytes=r['read']['io_bytes'] + 4096))

    def test_verify_owes_every_byte(self):
        res = {'error': 0, 'total_err': 0, 'direction': 'write', 'iops': 10.0,
               'read': {'io_bytes': 64 << 20}, 'write': {'io_bytes': 64 << 20}}
        self.assertEqual(fio.verify_problems(res, 64 << 20), [])
        res['read']['io_bytes'] = 0
        self.assertIn('read back', fio.verify_problems(res, 64 << 20)[0])
        res['write']['io_bytes'] = 0
        self.assertEqual(len(fio.verify_problems(res, 64 << 20, verify_only=True)), 1)


class Drives(unittest.TestCase):

    def test_iostat(self):
        res = {'tick_rate': 1, 'bdevs': [
            {'name': 'dk', 'num_read_ops': 3, 'bytes_read': 12288, 'num_write_ops': 2,
             'bytes_written': 8192},
            {'name': 'other', 'num_read_ops': 9, 'bytes_read': 9, 'num_write_ops': 9,
             'bytes_written': 9}]}
        self.assertEqual(drives.iostat_counts(res, ['dk']),
                         {'read_ops': 3, 'read_bytes': 12288, 'write_ops': 2,
                          'write_bytes': 8192})

    def test_diskstats(self):
        text = (' 259       0 nvme1n1 10 0 80 5 20 0 160 7 0 9 12 0 0 0 0\n'
                ' 259       1 nvme2n1 1 0 8 1 2 0 16 1 0 1 2 0 0 0 0\n'
                '   7       3 loop3 4 0 32 0 0 0 0 0 0 0 0\n')
        self.assertEqual(drives.diskstats_counts(text, ['nvme1n1', 'loop3']),
                         {'read_ops': 14, 'read_bytes': 112 * 512, 'write_ops': 20,
                          'write_bytes': 160 * 512})

    def test_problems(self):
        d = drives.delta(drives.zero(), {'read_ops': 1, 'read_bytes': 4096, 'write_ops': 0,
                                         'write_bytes': 0})
        self.assertTrue(drives.problems(d, 'randread', 1 << 20))
        self.assertEqual(drives.problems(d, 'randread', 4096), [])
        self.assertTrue(drives.problems(d, 'randwrite', 4096))
        self.assertEqual(drives.problems(None, 'randwrite', 4096), [])


if __name__ == '__main__':
    unittest.main()
