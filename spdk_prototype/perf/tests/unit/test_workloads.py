# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of perf/dnvperf/workloads.py: the volume's regions, fio's and spdk_nvme_perf's
arguments for each kind of point. Pure."""

import os
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvperf import PERF_HOST_NQN  # noqa: E402
from dnvperf import workloads as W  # noqa: E402

MiB = W.MiB
GiB = W.GiB
TIMING = {'ramp_s': 1, 'runtime_s': 3}


def opts(args):
    """{--name: value} of an argv (flags map to True)."""
    out = {}
    for a in args[1:]:
        if a.startswith('--'):
            k, _, v = a.partition('=')
            out[k] = v if _ else True
    return out


class Regions(unittest.TestCase):

    def test_split(self):
        r = W.regions(1 * GiB, MiB)
        self.assertEqual(r['fill'], (0, 512 * MiB))
        self.assertEqual(r['fw1'], (512 * MiB, 256 * MiB))
        self.assertEqual(r['fw32'], (768 * MiB, 256 * MiB))
        self.assertEqual(r['volume'], (0, GiB))

    def test_whole_clusters(self):
        r = W.regions(100 * MiB, 4 * MiB)
        self.assertEqual(r['fw1'][1] % (4 * MiB), 0)
        self.assertEqual(r['fw32'][0] % (4 * MiB), 0)
        with self.assertRaises(ValueError):
            W.regions(8 * MiB, 4 * MiB)

    def test_the_rest_after_the_fill(self):
        r = W.regions(1 * GiB, MiB)
        self.assertEqual(r['rest'], (512 * MiB, 512 * MiB))
        self.assertEqual(sum(r['fill']), r['rest'][0])
        self.assertEqual(sum(r['rest']), GiB)

    def test_repetitions_take_parts_of_the_region(self):
        """Each repetition of a sized point has its own clusters; together they cover the
        region."""
        span = (512 * MiB, 256 * MiB)
        parts = [W.rep_span(span, i, 3, MiB) for i in (1, 2, 3)]
        self.assertEqual(parts[0], (512 * MiB, 85 * MiB))
        self.assertEqual(parts[1], (597 * MiB, 85 * MiB))
        self.assertEqual(parts[2], (682 * MiB, 86 * MiB))
        self.assertEqual(W.rep_span(span, 1, 1, MiB), span)
        with self.assertRaises(ValueError):
            W.rep_span((0, 2 * MiB), 1, 3, MiB)


class Fio(unittest.TestCase):

    def test_first_write_one_io_per_cluster(self):
        a = W.fio_args(W.FIRST_WRITE[0], '/dev/nvme3n1', '/r/fw.json', GiB, MiB, TIMING, [1, 3])
        o = opts(a)
        self.assertEqual(a[0], 'fio')
        self.assertEqual(o['--rw'], 'write:%d' % (MiB - 4096))
        self.assertEqual(o['--bs'], '4096')
        self.assertEqual(o['--number_ios'], '256')
        self.assertEqual(o['--io_size'], str(256 * 4096))
        self.assertEqual((o['--offset'], o['--size']), (str(512 * MiB), str(256 * MiB)))
        self.assertNotIn('--time_based', o)
        self.assertEqual((o['--iodepth'], o['--numjobs']), ('1', '1'))
        b = opts(W.fio_args(W.FIRST_WRITE[1], '/dev/x', '/r/y', GiB, 4 * MiB, TIMING, [1]))
        self.assertEqual(b['--rw'], 'write:%d' % (4 * MiB - 4096))
        self.assertEqual(b['--number_ios'], '64')
        self.assertEqual(b['--iodepth'], '32')

    def test_overwrite_is_the_same_job(self):
        a = W.fio_args(W.FIRST_WRITE[0], '/dev/x', '/r/y', GiB, MiB, TIMING, [1])
        b = W.fio_args(W.OVERWRITE[0], '/dev/x', '/r/y', GiB, MiB, TIMING, [1])
        self.assertEqual(a[2:], b[2:])

    def test_timed_random(self):
        p = [x for x in W.RANDOM if x.qd == 128 and x.rw == 'randread'][0]
        o = opts(W.fio_args(p, '/dev/nvme3n1', '/r/x.json', GiB, MiB, TIMING, [1, 3],
                            'io_uring'))
        self.assertEqual((o['--numjobs'], o['--iodepth']), ('4', '32'))
        self.assertTrue(o['--time_based'])
        self.assertEqual((o['--runtime'], o['--ramp_time']), ('3s', '1s'))
        self.assertEqual(o['--cpus_allowed'], '1,3')
        self.assertEqual(o['--cpus_allowed_policy'], 'split')
        self.assertEqual(o['--ioengine'], 'io_uring')
        self.assertEqual(o['--percentile_list'], '50:99:99.9')
        self.assertEqual(o['--output-format'], 'json')
        self.assertEqual(o['--output'], '/r/x.json')
        for k in ('--direct', '--norandommap', '--randrepeat', '--group_reporting'):
            self.assertIn(k, o)

    def test_the_cpus_of_a_points_jobs(self):
        """A point runs on the first of the CPUs given, one per job (fio's split policy takes
        a set: the order of --cpus_allowed does not matter, which CPUs it holds does); all of
        them when it has more jobs."""
        cpus = [44, 15, 16, 49, 50, 51, 52, 53]
        self.assertEqual(W.job_cpus(1, cpus), [44])
        self.assertEqual(W.job_cpus(32, cpus), [44])
        self.assertEqual(W.job_cpus(128, cpus), [44, 15, 16, 49])
        self.assertEqual(W.job_cpus(256, cpus), cpus)
        self.assertEqual(W.job_cpus(128, [3, 7]), [3, 7])
        self.assertEqual(W.job_cpus(None, [3, 7]), [3, 7])
        qd32 = [x for x in W.RANDOM if x.qd == 32][0]
        o = opts(W.fio_args(qd32, '/dev/x', '/r/y', GiB, MiB, TIMING, [7, 3]))
        self.assertEqual((o['--cpus_allowed'], o['--numjobs']), ('7', '1'))
        qd128 = [x for x in W.RANDOM if x.qd == 128][0]
        o = opts(W.fio_args(qd128, '/dev/x', '/r/y', GiB, MiB, TIMING, cpus))
        self.assertEqual((o['--cpus_allowed'], o['--numjobs']), ('44,15,16,49', '4'))

    def test_event_run_and_logs(self):
        p = W.AFTER_SNAPSHOT[0]
        o = opts(W.fio_args(p, '/dev/x', '/r/y', GiB, MiB, TIMING, [1], runtime_s=20,
                            iops_log='/r/snap'))
        self.assertEqual(o['--runtime'], '20s')
        self.assertNotIn('--ramp_time', o)
        self.assertEqual((o['--write_iops_log'], o['--log_avg_msec']), ('/r/snap', '1000'))
        o = opts(W.fio_args(p, '/dev/x', '/r/y', GiB, MiB, TIMING, [1], runtime_s=20,
                            lat_log='/r/lat', span=(0, 64 * MiB)))
        self.assertEqual((o['--write_lat_log'], o['--log_avg_msec']), ('/r/lat', '0'))
        self.assertEqual((o['--offset'], o['--size']), ('0', str(64 * MiB)))

    def test_verify(self):
        o = opts(W.fio_verify_args('/dev/x', '/r/v.json', 64 * MiB, [1, 3]))
        self.assertEqual(o['--verify'], 'crc32c')
        self.assertEqual(o['--do_verify'], '1')
        self.assertEqual(o['--size'], str(64 * MiB))
        self.assertNotIn('--verify_only', o)
        self.assertIn('--verify_only', opts(W.fio_verify_args('/dev/x', '/r/v', MiB, [1],
                                                             verify_only=True)))


class NvmePerf(unittest.TestCase):

    def test_trids(self):
        t = W.tcp_trid('127.0.0.1', 4420, 'nqn.2026-12.io.dnvperf:raw:1', PERF_HOST_NQN)
        self.assertEqual(t, 'trtype:TCP adrfam:IPv4 traddr:127.0.0.1 trsvcid:4420 '
                            'subnqn:nqn.2026-12.io.dnvperf:raw:1 ns:1 '
                            'hostnqn:nqn.2026-12.io.dnvperf:host.nvmeperf')
        self.assertEqual(W.pcie_trid('0000:81:00.0'), 'trtype:PCIe traddr:0000:81:00.0')

    def test_cores(self):
        self.assertEqual(W.nvmeperf_cores(32, [7]), ([7], 32))
        self.assertEqual(W.nvmeperf_cores(128, [7]), ([7], 128))
        self.assertEqual(W.nvmeperf_cores(128, [8, 9]), ([8, 9], 64))
        self.assertEqual(W.nvmeperf_cores(128, [8, 9, 10, 11, 12]), ([8, 9, 10, 11], 32))
        self.assertEqual(W.nvmeperf_cores(1, [8, 9, 10, 11]), ([8], 1))

    def test_args(self):
        p = [x for x in W.SPDK_RANDOM if x.qd == 128 and x.rw == 'randwrite'][0]
        a = W.nvmeperf_args('/s/spdk_nvme_perf', 'trtype:TCP x', p, TIMING, [8, 9, 10, 11], 512)
        self.assertEqual(a[:3], ['/s/spdk_nvme_perf', '-r', 'trtype:TCP x'])
        self.assertEqual(a[a.index('-q') + 1], '32')
        self.assertEqual(a[a.index('-o') + 1], '4096')
        self.assertEqual(a[a.index('-w') + 1], 'randwrite')
        self.assertEqual(a[a.index('-t') + 1], '3')
        self.assertEqual(a[a.index('-a') + 1], '1')
        self.assertEqual(a[a.index('-c') + 1], hex((1 << 8) | (1 << 9) | (1 << 10) | (1 << 11)))
        self.assertEqual(a[a.index('-P') + 1], '1')
        self.assertEqual(a[a.index('-s') + 1], '512')
        self.assertIn('-L', a)
        b = W.nvmeperf_args('/s/p', 't', p, {'ramp_s': 0, 'runtime_s': 5}, [7], 256)
        self.assertNotIn('-a', b)

    def test_fill_args(self):
        a = W.nvmeperf_fill_args('/s/p', 'trtype:PCIe traddr:0000:81:00.0', [8, 9], 2048, 14400)
        self.assertEqual(a[a.index('-w') + 1], 'write')
        self.assertEqual(a[a.index('-d') + 1], '100%')
        self.assertEqual(a[a.index('-o') + 1], str(128 * 1024))
        self.assertEqual(a[a.index('-t') + 1], '14400')
        self.assertNotIn('-a', a)               # a warm-up and -d do not go together


class Cores(unittest.TestCase):

    def test_four_and_eight_host_jobs(self):
        """The per-core sweep at 4 and 8 fio jobs of 32."""
        self.assertEqual(sorted({p.qd for p in W.CORES}), [128, 256])
        for p in W.CORES:
            o = opts(W.fio_args(p, '/dev/x', '/r/y', GiB, MiB, TIMING, list(range(8))))
            self.assertEqual((o['--numjobs'], o['--iodepth']),
                             (str(p.qd // 32), '32'))


if __name__ == '__main__':
    unittest.main()
