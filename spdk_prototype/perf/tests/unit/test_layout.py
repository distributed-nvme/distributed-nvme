# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of perf/dnvperf/layout.py: the shipped layouts pass (and resolve on a fixture
machine, and --plan's estimate of each stays within its stated bound), every refusal names its
reason (the 4096-byte rule with the way out, the disk option blk4k, the checks), the LBA format
decision with and without blk4k, the resolution of "auto" cores and "select" disks from a
machine's lists, and the layout the lab's World takes. Pure: no process, no device."""

import copy
import os
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
PERF_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
sys.path.insert(0, PERF_DIR)

import dnvperf  # noqa: E402
from dnvperf import layout as L  # noqa: E402
from dnvperf import matrix  # noqa: E402
from dnvperf import queues  # noqa: E402

LANE = os.path.join(PERF_DIR, 'layouts', 'lane.json')
AWS = os.path.join(PERF_DIR, 'layouts', 'aws-stage-a.json')
LAYOUTS = os.path.join(PERF_DIR, 'layouts')
GiB = 1 << 30
MODEL = 'Amazon EC2 NVMe Instance Storage'


def lane():
    return L.load(LANE)


def problems_of(lay):
    return L.problems(lay, matrix.MATRICES)


class Shipped(unittest.TestCase):

    def test_lane_passes_and_is_resolved(self):
        lay = lane()
        self.assertEqual(problems_of(lay), [])
        self.assertTrue(L.is_resolved(lay))
        self.assertTrue(L.discards(lay))
        self.assertEqual(L.section(lay, 'kernel_stack')['mode'], 'skip')

    def test_lane_fits_the_lane(self):
        """4096 hugepages of 2 MiB and 8 vCPUs; fio's CPUs run no reactor."""
        lay = lane()
        self.assertLessEqual(L.huge_mb(lay), 4096 * 2)
        cores = set()
        for n in lay['processes']:
            cores.update(L.cpus_of(lay, n))
        cores.update(L.cpus_of(lay, 'nvme_perf'))
        self.assertLessEqual(max(cores | set(L.cpus_of(lay, 'fio'))), 7)
        self.assertFalse(set(L.cpus_of(lay, 'fio')) & set().union(
            *[L.cpus_of(lay, n) for n in lay['processes']]))
        counts, ids = L.sweep(lay)
        self.assertEqual(counts, [1, 2])
        self.assertEqual(len(ids), 2)

    def test_aws_template_passes_but_is_not_resolved(self):
        """The measured layout: its default matrix is aws-reduced (perf/aws/README.md, section
        10); its four DN disks and the drive of unclean_load.py's nvme base are under dnv_blk4k;
        its numbers are reported, so it makes the full checks."""
        lay = L.load(AWS)
        self.assertEqual(problems_of(lay), [])
        self.assertFalse(L.is_resolved(lay))
        self.assertFalse(L.discards(lay))
        self.assertEqual(L.checks_of(lay), 'full')
        self.assertEqual(lay['matrix'], 'aws-reduced')
        self.assertEqual([L.dn_disk(lay, 'dn%d' % i).get('blk4k') for i in range(1, 5)],
                         [True] * 4)
        self.assertIs(L.section(lay, 'devices')['unclean_blk4k'], True)
        self.assertIsNone(dnvperf.discard_banner(lay))

    def test_find(self):
        with tempfile.TemporaryDirectory() as d:
            os.makedirs(os.path.join(d, 'perf', 'layouts'))
            p = os.path.join(d, 'perf', 'layouts', 'x.json')
            with open(p, 'w') as f:
                f.write('{}')
            self.assertEqual(L.find('perf/layouts/x.json', [d]), p)
            self.assertIsNone(L.find('perf/layouts/y.json', [d]))


def layout(name):
    return L.load(os.path.join(LAYOUTS, name + '.json'))


def minutes(lay, mx=None, only=None, kernel_mode=None):
    """--plan's estimate (run_perf.py: matrix.plan with the layout's timing, volume, sweep,
    kernel stack and precondition) in minutes."""
    from dnvperf import extended
    sz = L.section(lay, 'sizes')
    counts = (lay.get('cn_core_sweep') or {}).get('counts') or (1, 2, 4, 8)
    rows = matrix.plan(mx or lay.get('matrix') or 'lane', L.section(lay, 'timing'),
                       sz['volume_gib'] * GiB, counts,
                       kernel_mode or L.section(lay, 'kernel_stack')['mode'], only, extended.na,
                       L.section(lay, 'devices')['precondition'], L.raw_blk4k(lay))
    return sum(x[5] for x in rows) / 60.0


def small_machine():
    """An i4i.2xlarge as lscpu and sysfs show it (AWS's figures): 8 vCPUs on 4 cores (the
    sibling of CPU i is i + 4), one node; the root on an EBS volume, one instance-store
    drive."""
    cpus = L.parse_lscpu(machine(1, 4, 2))
    drives = [{'name': 'nvme0', 'bdf': '0000:00:04.0', 'model': 'Amazon Elastic Block Store',
               'node': 0},
              {'name': 'nvme1', 'bdf': '0000:00:1f.0', 'model': MODEL, 'node': 0}]
    return cpus, drives


class ShippedAws(unittest.TestCase):
    """The layouts of the AWS runbook's ladder (perf/layouts): the small instance's two, the
    rehearsal's, and the lane's second run over 512-byte image disks; each passes the checks,
    resolves where it has something to resolve, and --plan's estimate stays within its bound."""

    def same_shape(self, lay, other, keys):
        for k in keys:
            self.assertEqual(lay.get(k), other.get(k), k)

    def test_aws_small(self):
        """The small instance's first layout: the lane's processes, cores and sizes (they fit
        8 vCPUs), image disks of 4096-byte blocks without dnv_blk4k, main's kernel stack on
        loop devices (smoke), numbers discarded under the lane checks. The lane matrix with the
        two kernel cases: under 90 minutes (a small-instance session runs it twice)."""
        lay = layout('aws-small')
        self.assertEqual(problems_of(lay), [])
        self.assertTrue(L.is_resolved(lay))
        self.assertTrue(L.discards(lay))
        self.assertEqual(L.checks_of(lay), 'lane')
        self.assertEqual(L.section(lay, 'kernel_stack')['mode'], 'smoke')
        self.assertEqual(lay['matrix'], 'lane')
        self.same_shape(lay, lane(), ('nvme_perf', 'cn_core_sweep', 'sizes', 'timing'))
        # the lane's processes and fio, except two CPUs: dn2 on 4 (beside dn1) and fio on 3, 5
        want = lane()
        want['processes']['dn2']['cores'] = [4]
        want['fio']['cpus'] = [3, 5]
        self.same_shape(lay, want, ('processes', 'fio'))
        # fio gets one CPU in each of the kernel host's 2 queue groups, with none to replace,
        # on the groups the i4i.2xlarge showed (by physical core: CPU n and n+4 one core) and on
        # the lane's, whether or not the host process runs
        for groups in ({'0': '0-1,4-5', '1': '2-3,6-7'}, {'0': '0-3', '1': '4-7'}):
            for host_running in (False, True):
                ch = queues.choose({'nvme0n1': groups}, lay['fio']['cpus'],
                                   queues.layout_procs(lay), lay['nvme_perf']['cores'],
                                   L.checks_of(lay), host_running=host_running)
                self.assertIsNone(ch['problem'], (groups, host_running))
                self.assertEqual(ch['cpus'], [3, 5], (groups, host_running))
                self.assertEqual([s['rule'] for s in ch['slots']], [1, 1])
        for n in L.names_of(lay, 'dn'):
            d = L.dn_disk(lay, n)
            self.assertEqual((d['kind'], d.get('block_size', 4096), d.get('blk4k', False)),
                             ('aio-file', 4096, False))
        self.assertEqual(dnvperf.discard_banner(lay),
                         'NUMBERS DISCARDED: aws-small run, not a measurement')
        self.assertIsNone(matrix.skip_reason(matrix.BY_NAME['kernel'], 'smoke'))
        self.assertLess(minutes(lay), 90)
        self.assertGreater(minutes(lay), minutes(lane()))     # the kernel cases run here

    def test_aws_small_drive(self):
        """The small instance's drive: one DN on the instance-store drive (picked by model,
        the EBS root left out) under dnv_blk4k, one CN, the host process. Its 512-byte drive is
        taken (lba_ds 9); a drive that offers a 4096-byte format stops the run to ask the
        owner. raw and dnv_legs1 need no more than one DN and one CN (stacks/dnv.py takes the
        first `legs` DNs; no second CN is asked for), and take under 20 minutes."""
        from dnvperf import extended, queues
        lay = layout('aws-small-drive')
        self.assertEqual(problems_of(lay), [])
        self.assertFalse(L.is_resolved(lay))
        self.assertEqual((L.names_of(lay, 'dn'), L.names_of(lay, 'cn')), (['dn1'], ['cn_a']))
        self.assertEqual(L.checks_of(lay), 'lane')
        self.assertIsNone(queues.jobs_problem(lay, 'lane', ['raw', 'dnv_legs1']))
        cpus, drives = small_machine()
        out = L.resolve(lay, cpus, drives, root_bdfs=['0000:00:04.0'])
        self.assertEqual(out['processes']['dn1']['disk']['traddr'], '0000:00:1f.0')
        self.assertTrue(L.is_resolved(out))
        self.assertEqual(problems_of(out), [])
        self.assertLessEqual(max(max(L.cpus_of(out, n)) for n in out['processes']), 7)
        only512 = id_ns([(9, 0, 0)], 0)
        ok = L.check_lba(out, lambda bdf: only512)
        self.assertEqual(ok['processes']['dn1']['disk']['lba_ds'], 9)
        self.assertEqual(problems_of(ok), [])
        with self.assertRaises(L.LayoutError) as cm:
            L.check_lba(out, lambda bdf: id_ns([(9, 0, 0), (12, 0, 0)], 0))
        self.assertIn('ask the owner', str(cm.exception))
        legs1 = matrix.BY_NAME['dnv_legs1']
        self.assertEqual(legs1.cfg['legs'], 1)
        self.assertLessEqual(legs1.cfg['legs'], len(L.names_of(lay, 'dn')))
        for case in ('raw', 'dnv_legs1'):
            c = matrix.BY_NAME[case]
            self.assertIsNone(matrix.skip_reason(c, 'skip', extended.na))
            self.assertIsNone(extended.layout_reason(c, lay))
        self.assertLess(minutes(lay, 'lane', ['raw', 'dnv_legs1']), 20)

    def test_aws_rehearsal(self):
        """The rehearsal: the measured layout's processes, drives, kernel stack and checks (the
        full checks on a layout whose numbers are discarded: its banner names it) at small
        sizes and short points. It resolves on the box's fixture (two nodes, eight drives, the
        fifth the unclean drive). By --plan's estimate: the 14 cases of aws-reduced beyond the
        smoke's raw, stock and dnv_base on the measured layout and beyond the kernel phase take
        40 to 50 minutes; pass 2 as the printer runs it, every case of aws-reduced but the
        kernel's (17, raw, stock and dnv_base again among them: the kit's working choice 73;
        "every case once at small sizes", perf/aws/README.md, section 9), 65 to 75; the kernel
        phase under 15."""
        from dnvperf import queues
        lay = layout('aws-rehearsal')
        aws = L.load(AWS)
        self.assertEqual(problems_of(lay), [])
        self.assertTrue(L.discards(lay))
        self.assertEqual(L.checks_of(lay), 'full')
        self.assertEqual(dnvperf.discard_banner(lay),
                         'NUMBERS DISCARDED: aws-rehearsal run, not a measurement')
        self.assertEqual(lay['matrix'], 'aws-reduced')
        self.same_shape(lay, aws, ('processes', 'nvme_perf', 'fio', 'kernel_stack', 'cpufreq'))
        dev, adev = L.section(lay, 'devices'), L.section(aws, 'devices')
        for k in ('select_model', 'unclean_select', 'unclean_blk4k', 'documented_iops'):
            self.assertEqual(dev[k], adev[k], k)
        self.assertEqual(dev['precondition'], 'range')
        self.assertIsNone(queues.jobs_problem(lay, 'aws-reduced'))
        for k in ('volume_gib', 'data_gib', 'slice_gib_unclean'):
            self.assertLess(L.section(lay, 'sizes')[k], L.section(aws, 'sizes')[k], k)
        self.assertLess(L.section(lay, 'timing')['runtime_s'], 10)
        out = L.resolve(lay, L.parse_lscpu(machine()), DRIVES, root_bdfs=['0000:00:04.0'])
        self.assertTrue(L.is_resolved(out))
        self.assertEqual(problems_of(out), [])
        self.assertEqual([out['processes']['dn%d' % i]['disk']['traddr'] for i in range(1, 5)],
                         ['0000:80:00.0', '0000:81:00.0', '0000:82:00.0', '0000:83:00.0'])
        self.assertEqual(out['devices']['unclean_traddr'], '0000:84:00.0')
        done = L.check_lba(out, lambda bdf: id_ns([(9, 0, 0)], 0))
        self.assertEqual(done['devices']['unclean_lba_ds'], 9)
        self.assertEqual(problems_of(done), [])
        kernel = ['kernel', 'kernel_slices4']
        pass1 = ['raw', 'stock', 'dnv_base']
        beyond = [c for c in matrix.case_names('aws-reduced') if c not in kernel + pass1]
        self.assertEqual(len(beyond), 14)
        self.assertGreaterEqual(minutes(lay, only=beyond), 40)
        self.assertLessEqual(minutes(lay, only=beyond), 50)
        pass2 = [c for c in matrix.case_names('aws-reduced') if c not in kernel]
        self.assertEqual(len(pass2), 17)
        self.assertGreaterEqual(minutes(lay, only=pass2), 65)
        self.assertLessEqual(minutes(lay, only=pass2), 75)
        self.assertLess(minutes(lay, only=kernel), 15)

    def test_aws_stage_a_fits_the_measured_run(self):
        """aws-reduced on the measured layout: more than the smoke, under 7 hours of cases by
        --plan's estimate (the measured run's 9 planned hours hold the session's own steps
        too)."""
        lay = L.load(AWS)
        red = minutes(lay)
        self.assertGreater(red, minutes(lay, 'smoke'))
        self.assertLess(red, 7 * 60)

    def test_lane_blk4k(self):
        """The lane's second kit run: lane.json with every DN disk an image file of 512-byte
        blocks under dnv_blk4k; everything else as the lane's (the lane's own layout keeps its
        disks: test_lane_passes_and_is_resolved)."""
        lay = layout('lane-blk4k')
        self.assertEqual(problems_of(lay), [])
        self.assertTrue(L.is_resolved(lay))
        self.assertTrue(L.discards(lay))
        self.assertEqual(L.checks_of(lay), 'lane')
        ref = lane()
        self.same_shape(lay, ref, ('layout', 'numbers', 'nvme_perf', 'fio', 'kernel_stack',
                                   'cn_core_sweep', 'sizes', 'timing', 'matrix'))
        self.assertEqual(lay['name'], 'lane-blk4k')
        for n, p in lay['processes'].items():
            q = dict(ref['processes'][n])
            if p['role'] == 'dn':
                self.assertEqual(p['disk'], {'kind': 'aio-file', 'size_gib': 4,
                                             'block_size': 512, 'blk4k': True})
                q['disk'] = p['disk']
            self.assertEqual(p, q, n)
        self.assertEqual(dnvperf.discard_banner(lay),
                         'NUMBERS DISCARDED: lane-blk4k run, not a measurement')
        self.assertLess(minutes(lay, only=['raw', 'stock', 'dnv_base']), 30)


class ShippedSmall(unittest.TestCase):
    """The small machine's layout (perf/layouts/tiny-2cpu.json): 2 vCPUs, the two threads of
    one core, and 7.5 GiB, every SPDK process on one CPU and fio alone on the other."""

    def test_tiny_2cpu(self):
        """Two CNs and two DNs, all on CPU 1, fio and spdk_nvme_perf (never started by its
        cases) on CPU 0; image disks, no kernel stack, no host process; the kit's minimum sizes
        (1 GiB data groups); three handovers and three takeovers (timing.reps); numbers
        discarded under the lane checks, with the machine entry the perf preflight takes; its
        default matrix failover, whose cases it can give what they need, in under 20 minutes by
        --plan's estimate."""
        from dnvperf import extended
        from dnvlab import world
        lay = layout('tiny-2cpu')
        self.assertEqual(problems_of(lay), [])
        self.assertTrue(L.is_resolved(lay))
        self.assertTrue(L.discards(lay))
        self.assertEqual(L.checks_of(lay), 'lane')
        self.assertEqual(L.section(lay, 'kernel_stack')['mode'], 'skip')
        self.assertEqual(lay['matrix'], 'failover')
        self.assertEqual(lay['machine'], {'cpus': 2, 'mem_mib': 7000})
        self.assertEqual(dnvperf.discard_banner(lay),
                         'NUMBERS DISCARDED: tiny-2cpu run, not a measurement')
        self.assertEqual((L.names_of(lay, 'cn'), L.names_of(lay, 'dn'), L.names_of(lay, 'host')),
                         (['cn_a', 'cn_b'], ['dn1', 'dn2'], []))
        for n in lay['processes']:
            self.assertEqual(L.cpus_of(lay, n), [1], n)
        self.assertEqual((L.cpus_of(lay, 'fio'), L.cpus_of(lay, 'nvme_perf')), ([0], [0]))
        for n in L.names_of(lay, 'dn'):
            self.assertEqual(L.dn_disk(lay, n), {'kind': 'aio-file', 'size_gib': 4})
        self.assertEqual(L.section(lay, 'sizes'), {'volume_gib': 1, 'data_gib': 1,
                                                   'slice_gib_unclean': 1, 'verify_mib': 64})
        self.assertEqual(L.section(lay, 'timing')['reps'], 3)
        # every process at once: 3648 MB, 1824 pages, within the machine's memory
        self.assertEqual(L.huge_mb(lay), 3648)
        self.assertLess(L.huge_mb(lay), lay['machine']['mem_mib'])
        # the fio-CPU rule on two sibling CPUs: the kernel host's one queue groups CPUs 0-1, and
        # fio takes CPU 0, no reactor's, with or without the lab's host process
        cpus = L.parse_lscpu('0,0,0,0\n1,0,0,0\n')
        self.assertEqual(L.blk_mq_groups(cpus, len(L.cpus_of(lay, 'fio'))), [[0, 1]])
        for host_running in (False, True):
            ch = queues.choose({'nvme0n1': {'0': '0-1'}}, lay['fio']['cpus'],
                               queues.layout_procs(lay), lay['nvme_perf']['cores'],
                               L.checks_of(lay), host_running=host_running)
            self.assertIsNone(ch['problem'], host_running)
            self.assertEqual(ch['cpus'], [0], host_running)
        # the World the lab makes of it: every process on CPU 1 (core mask 0x2)
        specs = world.layout_specs(L.world_layout(lay))
        self.assertEqual({n: s.cores for n, s in specs.items()},
                         {'cn_a': '0x2', 'cn_b': '0x2', 'dn1': '0x2', 'dn2': '0x2'})
        # its matrix's cases: nothing n/a, the legs on its DNs
        self.assertEqual(matrix.case_names(lay['matrix']), ['x_failover', 'x_unclean',
                                                            'x_stale_read'])
        for c in matrix.cases(lay['matrix']):
            self.assertIsNone(matrix.skip_reason(c, 'skip', extended.na), c.name)
            self.assertIsNone(extended.layout_reason(c, lay), c.name)
            self.assertLessEqual(c.cfg['legs'], len(L.names_of(lay, 'dn')), c.name)
        self.assertLess(minutes(lay), 20)

    def test_tiny_2cpu_images_hold_a_pool_at_ratio_100(self):
        """The layout's check before use: each DN's 4 GiB
        image holds its own store and, on it, a pool of 1 GiB data groups at metadata ratio 100
        (x_unclean's last point; also x_failover at the lab's ratio). The DN's store is made with
        no ratio (lab/dnvlab/dn.py), so with the fork's lvol default of 100 (one metadata page
        per 1 MiB cluster): 4096 pages, an area of 4100 with its masks, 17 clusters, 4079 MiB of
        data clusters. A slice whose metadata is sized for the lab's 4 data groups at most
        (world.DEFAULTS) has a metadata side of 25 MiB at ratio 100 (6140 pages; 9 MiB, 2044
        pages, at 10 and 25) and a data side of 1025 MiB: 1050 MiB on each leg's DN at the
        creation, one pool at a time in both cases. Not the 4 data groups a slice may grow to
        (4125 MiB): the kit's cases never grow a pool."""
        from dnvlab import sizes as S
        from dnvlab import world
        lay = layout('tiny-2cpu')
        groups = world.DEFAULTS['max_data_groups']
        self.assertEqual(groups, 4)
        ppc = S.CLUSTER_SIZE // S.MD_PAGE_SIZE
        for n in L.names_of(lay, 'dn'):
            clusters = L.dn_disk(lay, n)['size_gib'] * GiB // S.CLUSTER_SIZE
            md_pages = 100 * clusters // 100          # lvol.c's num_md_pages_per_cluster_ratio
            md_clusters = S.ceil_div(S.md_area_pages(md_pages, clusters, 0), ppc)
            self.assertEqual((md_pages, md_clusters, clusters - md_clusters), (4096, 17, 4079))
            room = (clusters - md_clusters) * S.CLUSTER_SIZE
            sz = L.section(lay, 'sizes')
            for gib in (sz['data_gib'], sz['slice_gib_unclean']):
                for ratio, pages, side in ((10, 2044, 1034), (25, 2044, 1034),
                                           (100, 6140, 1050)):
                    s = S.SliceSizes(gib * GiB, groups, ratio=ratio)
                    self.assertEqual((s.md_len, s.side_sizes(1) // S.MiB), (pages, side), ratio)
                    self.assertLessEqual(s.side_sizes(1), room, (n, gib, ratio))
            self.assertGreater(S.SliceSizes(GiB, groups, ratio=100).side_sizes(groups), room)


class Refusals(unittest.TestCase):

    def refused(self, mutate, needle):
        lay = lane()
        mutate(lay)
        probs = problems_of(lay)
        self.assertTrue(any(needle in p for p in probs), '%r not in %r' % (needle, probs))
        with self.assertRaises(L.LayoutError):
            L.check(lay, matrix.MATRICES)

    def test_basic_keys(self):
        self.refused(lambda x: x.update(layout=2), 'format 1')
        self.refused(lambda x: x.update(name='Build Host'), 'never a host name')
        self.refused(lambda x: x.update(numbers='maybe'), 'numbers')
        self.refused(lambda x: x.update(matrix='huge'), 'matrix')

    def test_processes(self):
        self.refused(lambda x: x['processes'].pop('cn_a') and x['processes'].pop('cn_b'),
                     'at least one CN')
        self.refused(lambda x: x['processes']['dn1'].update(cores='all'), 'cores')
        self.refused(lambda x: x['processes']['dn1'].update(cores=[1, 1]), 'distinct')
        self.refused(lambda x: x['processes']['dn1'].update(mem_mb=0), 'mem_mb')
        self.refused(lambda x: x['processes']['dn2'].update(port=4421), 'same 127.0.0.1:4421')
        self.refused(lambda x: x['processes']['host'].update(role='cn'), 'named "host"')
        self.refused(lambda x: x['processes']['cn_a'].update(addr='300.1.1.1'), 'IPv4')
        self.refused(lambda x: x['processes']['cn_a'].update(disk={'kind': 'aio-file'}),
                     'only a DN has a disk')

    def test_disks(self):
        self.refused(lambda x: x['processes']['dn1'].update(disk={'kind': 'nbd'}), 'disk kind')
        self.refused(lambda x: x['processes']['dn1'].update(disk={'kind': 'aio-dev'}),
                     'block device path')
        self.refused(lambda x: x['processes']['dn1'].update(disk={'kind': 'pcie'}),
                     'traddr')
        self.refused(lambda x: x['processes']['dn1'].update(
            disk={'kind': 'pcie', 'traddr': '00:1f.0'}), 'not a PCI address')
        self.refused(lambda x: x['processes']['dn1'].update(
            disk={'kind': 'pcie', 'select': 'nvme0'}), 'instance-store')

    def test_4096_rule_names_the_way_out(self):
        """An aio-dev disk of other than 4096-byte blocks is refused; a drive whose namespace
        has 512-byte blocks, without the option blk4k, is refused naming the way out (decision
        row 34: the option blk4k, the block-size adapter bdev; AIO over the kernel device is not
        used for reported numbers)."""
        for disk in ({'kind': 'aio-dev', 'path': '/dev/nvme1n1', 'block_size': 512},
                     {'kind': 'pcie', 'traddr': '0000:3b:00.0', 'lba_ds': 9}):
            lay = lane()
            lay['processes']['dn1']['disk'] = disk
            probs = problems_of(lay)
            self.assertTrue(probs)
            if disk['kind'] == 'pcie':
                self.assertIn('512-byte blocks', probs[0])
                self.assertIn('"blk4k": true', probs[0])
                self.assertIn('block-size adapter bdev', probs[0])
                self.assertIn('AIO with 4096-byte blocks over the kernel device (the disk kind '
                              'aio-dev) is not used for reported numbers', probs[0])
            else:
                self.assertIn('4096-byte blocks', probs[0])

    def test_blk4k(self):
        """The disk option blk4k: a pcie or an aio-file disk only; an aio-file disk takes
        block_size 512 or 4096, 512 only with blk4k and blk4k only with 512; a pcie disk's
        recorded LBA format is 512 bytes under blk4k (4096: ask the owner), 4096 without."""
        def disk(**d):
            return lambda x: x['processes']['dn1'].update(disk=d)
        ok = [{'kind': 'aio-file', 'size_gib': 4, 'block_size': 512, 'blk4k': True},
              {'kind': 'aio-file', 'block_size': 4096},
              {'kind': 'aio-file', 'blk4k': False},
              {'kind': 'pcie', 'select': 'instance-store:0', 'blk4k': True},
              {'kind': 'pcie', 'traddr': '0000:3b:00.0', 'blk4k': True, 'lba_ds': 9},
              {'kind': 'pcie', 'traddr': '0000:3b:00.0', 'lba_ds': 12}]
        for d in ok:
            lay = lane()
            lay['processes']['dn1']['disk'] = d
            self.assertEqual(problems_of(lay), [], d)
        self.refused(disk(kind='aio-dev', path='/dev/nvme1n1', blk4k=True),
                     'blk4k on an aio-dev disk')
        self.refused(disk(kind='aio-file', block_size=512), '"blk4k": true')
        self.refused(disk(kind='aio-file', blk4k=True), 'needs block_size 512')
        self.refused(disk(kind='aio-file', block_size=4096, blk4k=True), 'needs block_size 512')
        self.refused(disk(kind='aio-file', block_size=1024), 'aio-file block_size 1024')
        self.refused(disk(kind='aio-file', blk4k='yes'), 'disk blk4k \'yes\'')
        self.refused(disk(kind='pcie', traddr='0000:3b:00.0', blk4k=True, lba_ds=12),
                     'ask the owner')
        self.refused(disk(kind='pcie', traddr='0000:3b:00.0', blk4k=True, lba_ds=13),
                     'takes a namespace of 512-byte blocks')
        self.refused(disk(kind='pcie', traddr='0000:3b:00.0', lba_ds='9'), 'lba_ds \'9\'')

    def test_the_unclean_drive_under_blk4k(self):
        def dev(**d):
            return lambda x: x.setdefault('devices', {}).update(d)
        self.refused(dev(unclean_blk4k=1), 'unclean_blk4k 1')
        self.refused(dev(unclean_blk4k=True, unclean_lba_ds=12), 'ask the owner')
        self.refused(dev(unclean_lba_ds=9), '"blk4k": true')
        for d in ({'unclean_blk4k': True, 'unclean_lba_ds': 9}, {'unclean_lba_ds': 12},
                  {'unclean_blk4k': False}):
            lay = lane()
            lay['devices'] = d
            self.assertEqual(problems_of(lay), [], d)

    def test_documented_iops(self):
        """The drive's documented figures (the drive-sanity check reads them from perf.json's
        meta.layout): two positive whole numbers, rand_read_4k and rand_write_4k, or no key."""
        self.assertEqual(L.section(L.load(AWS), 'devices')['documented_iops'],
                         {'rand_read_4k': 400000, 'rand_write_4k': 220000})
        self.assertIsNone(L.section(lane(), 'devices')['documented_iops'])
        lay = lane()
        lay['devices'] = {'documented_iops': {'rand_read_4k': 1, 'rand_write_4k': 2}}
        self.assertEqual(problems_of(lay), [])
        for bad in ({'rand_read_4k': 400000}, {'rand_read_4k': 0, 'rand_write_4k': 1},
                    {'rand_read_4k': 1.5, 'rand_write_4k': 1},
                    {'rand_read_4k': True, 'rand_write_4k': 1},
                    {'rand_read_4k': 1, 'rand_write_4k': 1, 'seq': 1}, [400000, 220000],
                    {'rand_read_4k': '400000', 'rand_write_4k': 1}):
            self.refused(lambda x: x.update(devices={'documented_iops': bad}),
                         'documented_iops')

    def test_cpufreq(self):
        """The governor key: "performance" or nothing (recorded only); the lane does not ask,
        the rehearsal and the measured layout do."""
        self.assertIsNone(L.section(lane(), 'cpufreq')['governor'])
        self.assertEqual(L.section(L.load(AWS), 'cpufreq')['governor'], 'performance')
        self.assertEqual(L.section(layout('aws-rehearsal'), 'cpufreq')['governor'],
                         'performance')
        for v in ({'governor': 'performance'}, {'governor': None}, {}):
            lay = lane()
            lay['cpufreq'] = v
            self.assertEqual(problems_of(lay), [], v)
        self.refused(lambda x: x.update(cpufreq={'governor': 'ondemand'}), 'cpufreq')
        self.refused(lambda x: x.update(cpufreq='performance'), 'cpufreq')

    def test_checks(self):
        """Which checks a run makes is the layout's "checks", by default full where the
        numbers are reported and lane where they are discarded; a discarded layout may make the
        full checks (the rehearsal), a reported one may not make the lane's."""
        lay = lane()
        self.assertEqual(L.checks_of(lay), 'lane')
        lay['checks'] = 'full'
        self.assertEqual((problems_of(lay), L.checks_of(lay), L.full_checks(lay)),
                         ([], 'full', True))
        rep = L.load(AWS)
        self.assertEqual(L.checks_of(rep), 'full')
        rep['checks'] = 'full'
        self.assertEqual(problems_of(rep), [])
        self.refused(lambda x: x.update(checks='some'), 'checks \'some\'')
        self.refused(lambda x: x.update(numbers='report', checks='lane'),
                     'a number that may be quoted needs the full checks')

    def test_precondition(self):
        self.refused(lambda x: x.setdefault('devices', {}).update(precondition='some'),
                     'precondition')
        for v in ('none', 'range', 'full'):
            lay = lane()
            lay['devices'] = {'precondition': v}
            self.assertEqual(problems_of(lay), [])

    def test_kernel_stack_modes(self):
        """The kernel stack is not tied to reported numbers: a discarded layout may ask for the
        loop devices or the drives (the WSL2 refusal is at run time, test_kernel); an unknown
        mode is refused. The drives mode on image-file disks is refused here, by the check, not
        at the kernel case's bring-up."""
        for mode in ('smoke', 'full'):
            lay = lane()
            lay['kernel_stack']['mode'] = mode
            if mode == 'full':                  # the drives: block devices, not image files
                for i, n in enumerate(L.names_of(lay, 'dn')):
                    lay['processes'][n]['disk'] = {'kind': 'aio-dev',
                                                   'path': '/dev/nvme%dn1' % (i + 1)}
            self.assertTrue(L.discards(lay))
            self.assertEqual(problems_of(lay), [])
        self.refused(lambda x: x['kernel_stack'].update(mode='weird'), 'mode')
        self.refused(lambda x: x['kernel_stack'].update(mode='full'),
                     'kernel_stack: mode full on image-file disks (dn1, dn2, dn3, dn4): the full '
                     'mode builds main\'s kernel stack on the DNs\' drives (pcie or aio-dev '
                     'disks); over image files take mode smoke')

        def one_image(x):
            x['kernel_stack']['mode'] = 'full'
            for i, n in enumerate(L.names_of(x, 'dn')[1:]):
                x['processes'][n]['disk'] = {'kind': 'pcie', 'traddr': '0000:3b:00.%d' % i}
        self.refused(one_image, 'mode full on image-file disks (dn1)')

    def test_sizes_timing_sweep(self):
        self.refused(lambda x: x['sizes'].update(volume_gib=8), 'must fit one data mirror')
        self.refused(lambda x: x['sizes'].update(verify_mib=4096), 'verify_mib')
        self.refused(lambda x: x['timing'].update(runtime_s=0), 'runtime_s')
        self.refused(lambda x: x['timing'].update(reps=0), 'reps')
        self.refused(lambda x: x['cn_core_sweep'].update(counts=[2, 1]), 'ascending')
        self.refused(lambda x: x['cn_core_sweep'].update(counts=[1, 4]), '4 cores wanted')
        self.refused(lambda x: x.pop('nvme_perf'), 'nvme_perf')
        self.refused(lambda x: x['fio'].update(ioengine='sync'), 'ioengine')


def id_ns(lbafs, flbas, nlbaf=None):
    return {'nlbaf': len(lbafs) - 1 if nlbaf is None else nlbaf, 'flbas': flbas,
            'lbafs': [{'ms': ms, 'ds': ds, 'rp': rp} for ds, ms, rp in lbafs]}


class LbaDecision(unittest.TestCase):

    def test_in_use(self):
        d = L.lba_decision(id_ns([(9, 0, 2), (12, 0, 0)], 1), 'nvme1n1')
        self.assertEqual((d['action'], d['index']), ('ok', 1))

    def test_format_needed(self):
        d = L.lba_decision(id_ns([(9, 0, 2), (12, 8, 1), (12, 0, 0)], 0))
        self.assertEqual((d['action'], d['index'], d['in_use']), ('format', 2, 0))
        self.assertIn('--lbaf=2', d['message'])

    def test_512_only_is_refused_with_the_choice(self):
        d = L.lba_decision(id_ns([(9, 0, 0), (9, 8, 1)], 0), 'nvme2n1')
        self.assertEqual(d['action'], 'refuse')
        self.assertIn('nvme2n1', d['message'])
        self.assertIn('512', d['message'])
        self.assertIn('aio-dev', d['message'])
        self.assertIn('adapter', d['message'])
        self.assertIn('"blk4k": true', d['message'])

    def test_blk4k_takes_a_512_byte_format_in_use(self):
        d = L.lba_decision(id_ns([(9, 0, 0)], 0), 'nvme2n1', blk4k=True)
        self.assertEqual((d['action'], d['index'], d['in_use']), ('ok', 0, 0))
        self.assertIn('under dnv_blk4k', d['message'])
        d = L.lba_decision(id_ns([(9, 8, 0), (9, 0, 0)], 1), blk4k=True)
        self.assertEqual((d['action'], d['index']), ('ok', 1))

    def test_blk4k_on_a_drive_that_offers_4096_asks_the_owner(self):
        """Decision row 50: our own reading shows a 4096-byte format after all: stop and ask,
        whether it is in use or not."""
        for lbafs, flbas in (([(9, 0, 0), (12, 0, 0)], 0), ([(9, 0, 0), (12, 0, 0)], 1),
                             ([(12, 0, 0)], 0)):
            d = L.lba_decision(id_ns(lbafs, flbas), 'nvme3n1', blk4k=True)
            self.assertEqual((d['action'], d['index']), ('ask', None))
            self.assertIn('nvme3n1', d['message'])
            self.assertIn('stop and ask the owner', d['message'])

    def test_blk4k_refuses_anything_else(self):
        for lbafs, flbas in (([(9, 8, 0)], 0), ([(9, 8, 0), (9, 0, 1)], 0), ([(13, 0, 0)], 0),
                             ([(12, 8, 0)], 0)):
            d = L.lba_decision(id_ns(lbafs, flbas), blk4k=True)
            self.assertEqual(d['action'], 'refuse', lbafs)
            self.assertIn('512-byte blocks and no metadata', d['message'])

    def test_a_4096_drive_without_blk4k_is_unchanged(self):
        d = L.lba_decision(id_ns([(9, 0, 2), (12, 0, 0)], 1))
        self.assertEqual((d['action'], d['index']), ('ok', 1))
        d = L.lba_decision(id_ns([(9, 0, 2), (12, 0, 0)], 0))
        self.assertEqual((d['action'], d['index']), ('format', 1))

    def test_metadata_formats_do_not_count(self):
        self.assertEqual(L.lba_decision(id_ns([(12, 8, 0)], 0))['action'], 'refuse')

    def test_more_than_16_formats_use_flbas_bits_6_5(self):
        lbafs = [(9, 0, 0)] * 17 + [(12, 0, 0)]
        flbas = (17 & 0xf) | ((17 >> 4) << 5)
        d = L.lba_decision(id_ns(lbafs, flbas))
        self.assertEqual((d['action'], d['in_use']), ('ok', 17))


def machine(sockets=2, cores=32, threads=2):
    """lscpu -p=CPU,CORE,SOCKET,NODE text of a machine (CPU ids socket-major, siblings last)."""
    lines = ['# The following is the parsable format', '# CPU,Core,Socket,Node']
    cpu = 0
    for t in range(threads):
        for s in range(sockets):
            for c in range(cores):
                lines.append('%d,%d,%d,%d' % (cpu, s * cores + c, s, s))
                cpu += 1
    return '\n'.join(lines) + '\n'


DRIVES = ([{'name': 'nvme0', 'bdf': '0000:00:04.0', 'model': 'Amazon Elastic Block Store',
            'node': 0}]
          + [{'name': 'nvme%d' % (i + 1), 'bdf': '0000:%02x:00.0' % (0x80 + i),
              'model': 'Amazon EC2 NVMe Instance Storage', 'node': 1, 'firmware': '0'}
             for i in range(8)])


class Resolve(unittest.TestCase):

    def test_parse_lscpu(self):
        cpus = L.parse_lscpu(machine(1, 4, 2))
        self.assertEqual(len(cpus), 8)
        self.assertEqual(cpus[5], {'cpu': 5, 'core': 1, 'socket': 0, 'node': 0})
        phys = L.physical_cores(cpus)
        self.assertEqual(phys, {0: [1, 2, 3]})        # one thread per core, not CPU 0's core

    def test_aws_template(self):
        lay = L.load(AWS)
        out = L.resolve(lay, L.parse_lscpu(machine()), DRIVES, root_bdfs=['0000:00:04.0'])
        self.assertTrue(L.is_resolved(out))
        self.assertEqual(problems_of(out), [])
        self.assertFalse(L.is_resolved(lay))           # the template is unchanged
        disks = [out['processes']['dn%d' % i]['disk']['traddr'] for i in range(1, 5)]
        self.assertEqual(disks, ['0000:80:00.0', '0000:81:00.0', '0000:82:00.0',
                                 '0000:83:00.0'])
        seen = set()
        for n in out['processes']:
            c = L.cpus_of(out, n)
            self.assertFalse(seen & set(c), n)
            seen.update(c)
        for w in ('nvme_perf', 'fio'):
            self.assertFalse(seen & set(L.cpus_of(out, w)), w)
            seen.update(L.cpus_of(out, w))
        self.assertNotIn(0, seen)
        self.assertNotIn(64, seen)              # CPU 0's core: neither thread
        cpus = {c['cpu']: c for c in L.parse_lscpu(machine())}
        for n in ('dn1', 'dn2', 'dn3', 'dn4', 'cn_a', 'cn_b'):
            self.assertTrue(all(cpus[c]['node'] == 1 for c in L.cpus_of(out, n)), n)
            self.assertTrue(all(c < 64 for c in L.cpus_of(out, n)), 'SMT sibling in %s' % n)
        self.assertEqual(len(L.cpus_of(out, 'cn_a')), 8)
        self.assertEqual(L.sweep(out), ([1, 2, 4, 8], L.cpus_of(out, 'cn_a')))

    def test_too_few_drives_or_cores(self):
        lay = L.load(AWS)
        with self.assertRaises(L.LayoutError):
            L.resolve(lay, L.parse_lscpu(machine()), DRIVES[:3])
        with self.assertRaises(L.LayoutError):
            L.resolve(lay, L.parse_lscpu(machine(1, 8, 2)), DRIVES)

    def test_select_model_and_root(self):
        drives = L.select_drives(DRIVES, 'Amazon EC2 NVMe Instance Storage', ['0000:80:00.0'])
        self.assertEqual(len(drives), 7)
        self.assertEqual(drives[0]['bdf'], '0000:81:00.0')
        self.assertEqual(len(L.select_drives(DRIVES)), 9)

    def test_the_groups_are_read_only_to_select(self):
        """resolve() reads the drives' IOMMU groups only while a drive is still to select: a
        saved layout (its drives named) and the lane (image disks) read none and come out as
        they went in; the small instance's one drive is taken whatever its group."""
        def fail(bdf):
            self.fail('group of %s read' % bdf)
        cpus = L.parse_lscpu(machine())
        out = L.resolve(L.load(AWS), cpus, DRIVES, root_bdfs=['0000:00:04.0'])
        again = L.resolve(out, cpus, DRIVES, root_bdfs=['0000:00:04.0'], groups=fail)
        self.assertEqual(again, out)
        # groups of two drives (80 and 81, 82 and 83, ...; one group for every drive would give
        # PCI address order to any layout) move the DNs of a layout still to select to 80, 82,
        # 84 and 86, and leave a layout whose drives are named as it is
        pairs = {d['bdf']: 40 + (int(d['bdf'][5:7], 16) - 0x80) // 2 for d in DRIVES[1:]}
        fresh = L.resolve(L.load(AWS), cpus, DRIVES, ['0000:00:04.0'], pairs)
        self.assertEqual([fresh['processes']['dn%d' % i]['disk']['traddr'] for i in range(1, 5)],
                         ['0000:80:00.0', '0000:82:00.0', '0000:84:00.0', '0000:86:00.0'])
        self.assertEqual([out['processes']['dn%d' % i]['disk']['traddr'] for i in range(1, 5)],
                         ['0000:80:00.0', '0000:81:00.0', '0000:82:00.0', '0000:83:00.0'])
        self.assertEqual(L.resolve(out, cpus, DRIVES, ['0000:00:04.0'], pairs), out)
        lane_ = L.resolve(lane(), L.parse_lscpu(machine(1, 4, 2)), DRIVES, ['0000:00:04.0'],
                          fail)
        self.assertEqual(lane_['processes'], lane()['processes'])
        cpus, drives = small_machine()
        for groups in (None, {}, {'0000:00:1f.0': 3}, {'0000:00:04.0': 3, '0000:00:1f.0': 3},
                       lambda bdf: {'group': 7, 'devices': []}):
            one = L.resolve(layout('aws-small-drive'), cpus, drives, ['0000:00:04.0'], groups)
            self.assertEqual(one['processes']['dn1']['disk']['traddr'], '0000:00:1f.0', groups)


def drv(*bdfs, model=MODEL, node=0):
    return [{'name': 'nvme%d' % i, 'bdf': b, 'model': model, 'node': node}
            for i, b in enumerate(bdfs)]


class SelectionOrder(unittest.TestCase):
    """The order "instance-store:<i>" indexes (select_drives with the drives' IOMMU groups;
    decision row 57): the candidates grouped by group, the groups by their
    lowest PCI address, each group in PCI address order; the first drive of each group, then
    the second of each, and so on. Without groups, or with one drive per group, PCI address
    order."""

    def order(self, drives, groups, model=None, root=()):
        return [d['bdf'] for d in L.select_drives(drives, model, root, groups)]

    def test_no_groups_is_pci_address_order(self):
        drives = drv('0000:83:00.0', '0000:80:00.1', '0000:80:00.0', '0000:81:00.0')
        want = ['0000:80:00.0', '0000:80:00.1', '0000:81:00.0', '0000:83:00.0']
        for groups in (None, {}, lambda bdf: None, {b: None for b in want}):
            self.assertEqual(self.order(drives, groups), want)

    def test_one_drive_per_group_is_pci_address_order(self):
        """Group ids in another order than the drives' addresses change nothing."""
        drives = drv('0000:80:00.0', '0000:80:00.1', '0000:81:00.0', '0000:82:00.0')
        ids = {'0000:80:00.0': 9, '0000:80:00.1': 3, '0000:81:00.0': 12, '0000:82:00.0': 1}
        self.assertEqual(self.order(drives, ids), sorted(ids))

    def test_pairs(self):
        """Four two-function devices, both functions of each in one group (the i4i.metal's
        expected shape): the first functions, then the second ones."""
        bdfs = ['0000:%02x:00.%d' % (0x80 + i // 2, i % 2) for i in range(8)]
        ids = {b: 40 + bdfs.index(b) // 2 for b in bdfs}
        self.assertEqual(self.order(drv(*reversed(bdfs)), ids),
                         ['0000:80:00.0', '0000:81:00.0', '0000:82:00.0', '0000:83:00.0',
                          '0000:80:00.1', '0000:81:00.1', '0000:82:00.1', '0000:83:00.1'])

    def test_uneven_groups(self):
        """Groups of three, one and two: a group runs out, the others go on."""
        ids = {'0000:10:00.0': 5, '0000:10:00.1': 5, '0000:10:00.2': 5, '0000:20:00.0': 6,
               '0000:30:00.0': 7, '0000:30:00.1': 7}
        self.assertEqual(self.order(drv(*ids), ids),
                         ['0000:10:00.0', '0000:20:00.0', '0000:30:00.0', '0000:10:00.1',
                          '0000:30:00.1', '0000:10:00.2'])

    def test_a_drive_without_a_group_among_grouped_ones(self):
        """A drive without a group is a group of its own, in the place of its address."""
        ids = {'0000:10:00.0': 5, '0000:10:00.1': 5, '0000:30:00.0': 7, '0000:30:00.1': 7}
        drives = drv('0000:10:00.0', '0000:10:00.1', '0000:20:00.0', '0000:30:00.0',
                     '0000:30:00.1')
        self.assertEqual(self.order(drives, ids),
                         ['0000:10:00.0', '0000:20:00.0', '0000:30:00.0', '0000:10:00.1',
                          '0000:30:00.1'])
        # two drives without a group are two groups, not one
        self.assertEqual(self.order(drv('0000:10:00.0', '0000:10:00.1', '0000:20:00.0'),
                                    {'0000:20:00.0': 5}),
                         ['0000:10:00.0', '0000:10:00.1', '0000:20:00.0'])

    def test_group_ids(self):
        """Group ids as read_iommu_group gives them (int, from the sysfs folder's name): group 0
        is a group; the groups go by their lowest address, not by id (9 before 10 as numbers,
        10 before 9 as text); an id given as int or as text is one group; the reader may give
        read_iommu_group's dict, the id alone, or the map an id; addresses in any case."""
        drives = drv('0000:10:00.0', '0000:10:00.1', '0000:20:00.0', '0000:20:00.1')
        want = ['0000:10:00.0', '0000:20:00.0', '0000:10:00.1', '0000:20:00.1']
        for a, b in ((0, 1), (1, 0), (10, 9), (9, 10), ('9', '10')):
            ids = {'0000:10:00.0': a, '0000:10:00.1': a, '0000:20:00.0': b, '0000:20:00.1': b}
            self.assertEqual(self.order(drives, ids), want, (a, b))
            self.assertEqual(self.order(drives, lambda bdf: {'group': ids[bdf], 'devices': []}),
                             want, (a, b))
            self.assertEqual(self.order(drives, lambda bdf: ids[bdf]), want, (a, b))
        mixed = {'0000:10:00.0': 12, '0000:10:00.1': '12', '0000:20:00.0': 3,
                 '0000:20:00.1': '3'}
        self.assertEqual(self.order(drives, mixed), want)
        hexa = drv('0000:af:00.0', '0000:af:00.1', '0000:bf:00.0')
        self.assertEqual(self.order(hexa, {'0000:AF:00.0': 1, '0000:AF:00.1': 1}),
                         ['0000:af:00.0', '0000:bf:00.0', '0000:af:00.1'])

    def test_the_root_drive_and_the_model(self):
        """The root drive's controller and a drive of another model are no candidates: left
        out before the order, their group's other drives keep their places."""
        ids = {'0000:10:00.0': 5, '0000:10:00.1': 5, '0000:20:00.0': 6, '0000:20:00.1': 6}
        drives = drv(*ids) + drv('0000:05:00.0', model='Amazon Elastic Block Store')
        ids['0000:05:00.0'] = 5
        self.assertEqual(self.order(drives, ids, MODEL, ['0000:10:00.0']),
                         ['0000:10:00.1', '0000:20:00.0', '0000:20:00.1'])
        self.assertEqual(self.order(drives, ids, MODEL),
                         ['0000:10:00.0', '0000:20:00.0', '0000:10:00.1', '0000:20:00.1'])
        self.assertEqual(self.order(drives, ids),
                         ['0000:05:00.0', '0000:20:00.0', '0000:10:00.0', '0000:20:00.1',
                          '0000:10:00.1'])

    def test_reads_only_the_candidates(self):
        """The reader is asked for the candidates' groups only (the root drive, a drive of
        another model, a drive without an address: never)."""
        asked = []

        def read(bdf):
            asked.append(bdf)
            return None
        drives = drv('0000:10:00.0', '0000:20:00.0') + drv(
            '0000:05:00.0', model='Amazon Elastic Block Store') + [{'name': 'x', 'bdf': None,
                                                                    'model': MODEL}]
        self.assertEqual(self.order(drives, read, MODEL, ['0000:20:00.0']), ['0000:10:00.0'])
        self.assertEqual(asked, ['0000:10:00.0'])


class Sysfs(unittest.TestCase):
    """The drive's kernel devices from a fake sysfs: its controller (for nvme id-ns), and its
    namespace 1 with and without the kernel's native multipath (the head's number is the
    subsystem's)."""

    def tree(self, d, multipath):
        ctrl = os.path.join(d, 'bus', 'pci', 'devices', '0000:82:00.0', 'nvme', 'nvme3')
        os.makedirs(ctrl)
        if multipath:
            os.makedirs(os.path.join(ctrl, 'nvme5c3n1'))
            sub = os.path.join(d, 'class', 'nvme-subsystem', 'nvme-subsys5')
            os.makedirs(os.path.join(sub, 'nvme5n1'))
            os.makedirs(os.path.join(sub, 'nvme3'))
        else:
            os.makedirs(os.path.join(ctrl, 'nvme3n1'))

    def test_devices(self):
        from dnvperf.stacks import kstack
        for multipath, want in ((False, '/dev/nvme3n1'), (True, '/dev/nvme5n1')):
            with tempfile.TemporaryDirectory() as d:
                self.tree(d, multipath)
                self.assertEqual(L.nvme_controller('0000:82:00.0', d), '/dev/nvme3')
                self.assertEqual(kstack.kernel_device('0000:82:00.0', d), want)
                self.assertIsNone(L.nvme_controller('0000:83:00.0', d))

    def test_check_lba(self):
        """aws-stage-a's DN disks are under dnv_blk4k (the drives have 512-byte blocks): a
        drive of 512-byte formats is taken and recorded with lba_ds 9; one that offers a
        4096-byte format stops the run to ask the owner, with no "nvme format --lbaf=1";
        without blk4k on the disk the same drive gives the format to use, and a 4096-byte drive
        in use is taken (lba_ds 12)."""
        lay = L.load(os.path.join(PERF_DIR, 'layouts', 'aws-stage-a.json'))
        for i, n in enumerate(('dn1', 'dn2', 'dn3', 'dn4')):
            lay['processes'][n]['disk']['traddr'] = '0000:8%d:00.0' % i
        fmt = {'nlbaf': 1, 'flbas': 0, 'lbafs': [{'ds': 9, 'ms': 0}, {'ds': 12, 'ms': 0}]}
        only512 = {'nlbaf': 0, 'flbas': 0, 'lbafs': [{'ds': 9, 'ms': 0}]}
        out = L.check_lba(lay, lambda bdf: only512)
        self.assertEqual([out['processes']['dn%d' % i]['disk']['lba_ds'] for i in range(1, 5)],
                         [9] * 4)
        self.assertEqual(problems_of(out), [])
        with self.assertRaises(L.LayoutError) as cm:          # a 4096-byte format offered
            L.check_lba(lay, lambda bdf: fmt)
        self.assertIn('stop and ask the owner', str(cm.exception))
        self.assertNotIn('nvme format', str(cm.exception))
        plain = copy.deepcopy(lay)
        for n in ('dn1', 'dn2', 'dn3', 'dn4'):
            del plain['processes'][n]['disk']['blk4k']
        with self.assertRaises(L.LayoutError) as cm:          # one exists, not in use
            L.check_lba(plain, lambda bdf: fmt)
        self.assertIn('nvme format --lbaf=1', str(cm.exception))
        in_use = dict(fmt, flbas=1)
        self.assertEqual(L.check_lba(plain, lambda bdf: in_use)['processes']['dn1']['disk']
                         ['lba_ds'], 12)
        out = L.check_lba(lay, lambda bdf: None)               # on vfio-pci: left to the DN
        self.assertNotIn('lba_ds', out['processes']['dn1']['disk'])


class RootDrive(unittest.TestCase):
    """The root file system's drive found through the system (root_controllers): the device
    number of "/" in a fake /sys/dev/block, whatever the mount table calls it (an image whose
    root shows as /dev/root), down through a partition, device-mapper and md, to the NVMe
    controllers' PCI addresses."""

    PCI = 'devices/pci0000:00'

    def setUp(self):
        self.d = tempfile.TemporaryDirectory()
        self.sys = self.d.name
        self.mounts = os.path.join(self.sys, 'mounts')
        self.write(self.mounts, '/dev/root / ext4 rw,relatime 0 0\nproc /proc proc rw 0 0\n')

    def tearDown(self):
        self.d.cleanup()

    def write(self, path, text=''):
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, 'w') as f:
            f.write(text)

    def mk(self, rel, partition=False):
        p = os.path.join(self.sys, rel)
        os.makedirs(p, exist_ok=True)
        if partition:
            self.write(os.path.join(p, 'partition'), '1\n')
        return p

    def link(self, at, target):
        at = os.path.join(self.sys, at)
        os.makedirs(os.path.dirname(at), exist_ok=True)
        os.symlink(os.path.relpath(os.path.join(self.sys, target), os.path.dirname(at)), at)

    def namespace(self, bdf, ctrl, ns, parts=(1,), bridge=None):
        """An NVMe namespace on the kernel driver, with partitions; its folder."""
        base = '%s/%s%s/nvme/%s/%s' % (self.PCI, (bridge + '/') if bridge else '', bdf, ctrl, ns)
        self.mk(base)
        for i in parts:
            self.mk('%s/%sp%d' % (base, ns, i), partition=True)
        return base

    def dev(self, major, minor, target):
        self.link('dev/block/%d:%d' % (major, minor), target)
        return os.makedev(major, minor)

    def roots(self, st_dev):
        return L.root_controllers(self.sys, self.mounts, st_dev)

    def test_dev_root_on_a_partition(self):
        """The mount table says /dev/root (no nvme name to match): the device number of "/"
        still leads to the controller, behind a PCI bridge too."""
        ns = self.namespace('0000:00:04.0', 'nvme0', 'nvme0n1')
        st = self.dev(259, 1, ns + '/nvme0n1p1')
        self.assertEqual(self.roots(st), ['0000:00:04.0'])
        ns = self.namespace('0000:03:00.0', 'nvme1', 'nvme1n1', bridge='0000:00:1c.0')
        self.assertEqual(self.roots(self.dev(259, 5, ns)), ['0000:03:00.0'])

    def test_device_mapper_and_md(self):
        """LVM (a dm device over a partition) and md RAID1 over two drives: every drive below
        the root."""
        a = self.namespace('0000:00:04.0', 'nvme0', 'nvme0n1', parts=(1, 2))
        b = self.namespace('0000:00:05.0', 'nvme1', 'nvme1n1')
        self.mk('devices/virtual/block/dm-0/slaves')
        self.link('devices/virtual/block/dm-0/slaves/nvme0n1p2', a + '/nvme0n1p2')
        self.assertEqual(self.roots(self.dev(252, 0, 'devices/virtual/block/dm-0')),
                         ['0000:00:04.0'])
        self.mk('devices/virtual/block/md0/slaves')
        self.link('devices/virtual/block/md0/slaves/nvme0n1p1', a + '/nvme0n1p1')
        self.link('devices/virtual/block/md0/slaves/nvme1n1p1', b + '/nvme1n1p1')
        self.mk('devices/virtual/block/dm-1/slaves')
        self.link('devices/virtual/block/dm-1/slaves/md0', 'devices/virtual/block/md0')
        self.assertEqual(self.roots(self.dev(252, 1, 'devices/virtual/block/dm-1')),
                         ['0000:00:04.0', '0000:00:05.0'])

    def test_a_native_multipath_head(self):
        """The kernel's native multipath: the head has no PCI address in its path; its paths
        (multipath/), else its subsystem's controllers, have."""
        self.mk('%s/0000:00:04.0/nvme/nvme0/nvme0c0n1' % self.PCI)
        head = 'devices/virtual/nvme-subsystem/nvme-subsys0/nvme0n1'
        self.mk(head + '/nvme0n1p1', partition=True)
        self.link(head + '/multipath/nvme0c0n1', '%s/0000:00:04.0/nvme/nvme0/nvme0c0n1'
                  % self.PCI)
        self.assertEqual(self.roots(self.dev(259, 2, head + '/nvme0n1p1')), ['0000:00:04.0'])
        head2 = 'devices/virtual/nvme-subsystem/nvme-subsys1/nvme1n1'
        self.mk(head2)
        self.mk('devices/virtual/nvme-subsystem/nvme-subsys1/nvme1')
        self.mk('%s/0000:00:06.0/nvme/nvme1' % self.PCI)
        self.link('class/nvme/nvme1/device', '%s/0000:00:06.0' % self.PCI)
        self.assertEqual(self.roots(self.dev(259, 9, head2)), ['0000:00:06.0'])

    def test_the_root_on_no_nvme_drive(self):
        """WSL2's root on a SCSI disk: no NVMe controller holds it."""
        self.mk('devices/LNXSYSTM:00/host0/target0:0:0/0:0:0:3/block/sdd')
        self.assertEqual(self.roots(self.dev(8, 48, 'devices/LNXSYSTM:00/host0/target0:0:0/'
                                                    '0:0:0:3/block/sdd')), [])

    def test_the_mount_source_when_root_has_no_device_number(self):
        """A root without a block device number of its own (btrfs): the mount table's source,
        by its kernel name in /sys/class/block."""
        ns = self.namespace('0000:00:04.0', 'nvme0', 'nvme0n1')
        self.link('class/block/nvme0n1p1', ns + '/nvme0n1p1')
        self.write(self.mounts, '/dev/nvme0n1p1 / btrfs rw 0 0\n')
        self.assertEqual(self.roots(os.makedev(0, 33)), ['0000:00:04.0'])

    def test_unresolved_refuses_selection_on_a_machine_with_nvme(self):
        """Neither the device number nor the mount source (/dev/root, which /sys/class/block
        does not list) resolves: None; resolve() then selects no drive where NVMe controllers
        are listed, and goes on where none is, or where nothing is selected."""
        self.assertIsNone(self.roots(os.makedev(259, 1)))
        lay = L.load(AWS)
        with self.assertRaises(L.LayoutError) as cm:
            L.resolve(lay, L.parse_lscpu(machine()), DRIVES, root_bdfs=None)
        self.assertIn('could not be resolved', str(cm.exception))
        with self.assertRaises(L.LayoutError) as cm:         # no drive at all: 0 drive(s)
            L.resolve(lay, L.parse_lscpu(machine()), [], root_bdfs=None)
        self.assertIn('0 drive(s)', str(cm.exception))
        named = copy.deepcopy(lay)
        for i, n in enumerate(('dn1', 'dn2', 'dn3', 'dn4')):
            named['processes'][n]['disk'] = {'kind': 'pcie', 'traddr': DRIVES[i + 1]['bdf'],
                                             'blk4k': True}
        del named['devices']['unclean_select']
        self.assertFalse(L.selects_drives(named))
        out = L.resolve(named, L.parse_lscpu(machine()), DRIVES, root_bdfs=None)
        self.assertTrue(L.is_resolved(out))

    def test_the_resolved_root_is_never_selected(self):
        """The root's controller (found as /dev/root) is left out of the selection."""
        ns = self.namespace('0000:80:00.0', 'nvme1', 'nvme1n1')
        roots = self.roots(self.dev(259, 3, ns + '/nvme1n1p1'))
        out = L.resolve(L.load(AWS), L.parse_lscpu(machine()), DRIVES, root_bdfs=roots)
        self.assertNotIn('0000:80:00.0', [out['processes']['dn%d' % i]['disk']['traddr']
                                          for i in range(1, 5)])


class FakePci:
    """A fake sysfs of PCI devices and IOMMU groups (no IOMMU: no iommu_group links)."""

    def __init__(self, root):
        self.root = root

    def device(self, bdf, cls='0x010802', model=MODEL, driver='nvme', group=None):
        d = os.path.join(self.root, 'bus', 'pci', 'devices', bdf)
        os.makedirs(d)
        for k, v in (('class', cls), ('vendor', '0x1d0f'), ('device', '0xcd01')):
            with open(os.path.join(d, k), 'w') as f:
                f.write(v + '\n')
        if model is not None:
            c = os.path.join(d, 'nvme', 'nvme%d' % len(os.listdir(os.path.dirname(d))))
            os.makedirs(c)
            with open(os.path.join(c, 'model'), 'w') as f:
                f.write(model + '    \n')              # sysfs pads the model string
        if driver:
            drv = os.path.join(self.root, 'bus', 'pci', 'drivers', driver)
            os.makedirs(drv, exist_ok=True)
            os.symlink(drv, os.path.join(d, 'driver'))
        if group is not None:
            g = os.path.join(self.root, 'kernel', 'iommu_groups', str(group), 'devices')
            os.makedirs(g, exist_ok=True)
            os.symlink(d, os.path.join(g, bdf))
            os.symlink(os.path.dirname(g), os.path.join(d, 'iommu_group'))
        return d


def resolved_one(*bdfs, unclean=None):
    """aws-small-drive resolved with its DNs on bdfs (one DN per drive) and the unclean drive."""
    lay = layout('aws-small-drive')
    tmpl = lay['processes']['dn1']
    for i, b in enumerate(bdfs):
        p = copy.deepcopy(tmpl)
        p['disk'] = {'kind': 'pcie', 'traddr': b, 'blk4k': True}
        p['port'] = 4421 + i
        lay['processes']['dn%d' % (i + 1)] = p
    if unclean:
        lay['devices']['unclean_traddr'] = unclean
    return lay


class IommuGroups(unittest.TestCase):
    """Handing drives to SPDK by whole IOMMU groups: the groups read at resolution and saved,
    the hand-over list (a two-function device's other function goes along; a PCI bridge stays
    out of it, on its own driver), the refusals (the root drive's controller, a device that is
    not an instance-store drive), and a machine without IOMMU groups, where nothing changes."""

    def setUp(self):
        self.d = tempfile.TemporaryDirectory()
        self.pci = FakePci(self.d.name)

    def tearDown(self):
        self.d.cleanup()

    def read(self, bdf):
        return L.read_iommu_group(bdf, self.d.name)

    def test_a_two_function_device(self):
        """i4i.metal's drives as two-function devices (one capture): the DN's drive and its
        sibling function share group 12; both go to SPDK, the group recorded in the saved
        layout."""
        self.pci.device('0000:1f:00.0', group=12)
        self.pci.device('0000:1f:00.1', group=12)
        g = self.read('0000:1f:00.0')
        self.assertEqual(g['group'], 12)
        self.assertEqual([m['bdf'] for m in g['devices']], ['0000:1f:00.0', '0000:1f:00.1'])
        self.assertEqual((g['devices'][1]['model'], g['devices'][1]['driver']), (MODEL, 'nvme'))
        lay = L.record_iommu(resolved_one('0000:1f:00.0'), self.read)
        self.assertEqual(lay['devices']['iommu_groups']['0000:1f:00.0']['group'], 12)
        self.assertEqual(problems_of(lay), [])
        self.assertEqual(L.hand_over(lay, root_bdfs=['0000:00:04.0']),
                         (['0000:1f:00.0', '0000:1f:00.1'], None))
        again = L.record_iommu(lay, lambda bdf: self.fail('read again'))
        self.assertEqual(again['devices']['iommu_groups'], lay['devices']['iommu_groups'])
        # two DNs on both functions, the unclean drive in a group of its own. The DNs run at
        # once, each its own SPDK process, and VFIO lets one process open group 12: the second
        # DN's attach would fail with EBUSY, so the hand-over is refused; the resolution's own
        # check (at_once False) still takes the groups whole, so that the kernel phase runs
        self.pci.device('0000:20:00.0', group=13)
        lay = L.record_iommu(resolved_one('0000:1f:00.0', '0000:1f:00.1',
                                          unclean='0000:20:00.0'), self.read)
        lst, why = L.hand_over(lay, root_bdfs=[])
        self.assertIsNone(lst)
        self.assertIn('IOMMU group 12 holds the drives of DNs dn1 (0000:1f:00.0) and dn2 '
                      '(0000:1f:00.1)', why)
        self.assertEqual(L.hand_over(lay, root_bdfs=[], at_once=False),
                         (['0000:1f:00.0', '0000:1f:00.1', '0000:20:00.0'], None))
        self.assertEqual(problems_of(lay), [])          # the layout itself passes the checks

    def test_a_dn_and_the_unclean_drive_may_share_a_group(self):
        """measure-unclean runs alone, with no DN running: the unclean drive on the other
        function of a DN's drive goes, the group handed over once."""
        self.pci.device('0000:1f:00.0', group=12)
        self.pci.device('0000:1f:00.1', group=12)
        self.pci.device('0000:20:00.0', group=13)
        self.pci.device('0000:20:00.1', group=13)
        lay = L.record_iommu(resolved_one('0000:1f:00.0', '0000:20:00.0',
                                          unclean='0000:1f:00.1'), self.read)
        self.assertEqual(sorted(lay['devices']['iommu_groups']),
                         ['0000:1f:00.0', '0000:1f:00.1', '0000:20:00.0'])
        self.assertEqual(L.shared_groups(lay), [])
        self.assertIsNone(L.shared_group_problem(lay))
        self.assertEqual(L.hand_over(lay, root_bdfs=[]),
                         (['0000:1f:00.0', '0000:1f:00.1', '0000:20:00.0', '0000:20:00.1'],
                          None))

    def test_two_dns_in_distinct_groups(self):
        """Each function in a group of its own (ACS on the device): two DNs on the two
        functions of one device go, each group handed over."""
        self.pci.device('0000:1f:00.0', group=12)
        self.pci.device('0000:1f:00.1', group=13)
        lay = L.record_iommu(resolved_one('0000:1f:00.0', '0000:1f:00.1'), self.read)
        self.assertEqual([lay['devices']['iommu_groups'][b]['group']
                          for b in ('0000:1f:00.0', '0000:1f:00.1')], [12, 13])
        self.assertEqual(L.shared_groups(lay), [])
        self.assertEqual(L.hand_over(lay, root_bdfs=[]),
                         (['0000:1f:00.0', '0000:1f:00.1'], None))

    def test_two_dns_without_iommu_groups(self):
        """No IOMMU (uio_pci_generic, the small instance): no group, no refusal, whatever the
        drives' functions."""
        self.pci.device('0000:1f:00.0')
        self.pci.device('0000:1f:00.1')
        lay = L.record_iommu(resolved_one('0000:1f:00.0', '0000:1f:00.1'), self.read)
        self.assertNotIn('iommu_groups', lay['devices'])
        self.assertEqual(L.shared_groups(lay), [])
        self.assertIsNone(L.shared_group_problem(lay))
        self.assertEqual(L.hand_over(lay, root_bdfs=[]),
                         (['0000:1f:00.0', '0000:1f:00.1'], None))

    def test_the_shared_group_refusal_names_the_group_the_drives_and_the_dns(self):
        """The refusal names each shared group with its DNs and their drives (a group that
        holds three DNs, one recorded only as a member of another's group, too), says why
        (VFIO: one process per group; DPDK opens the group in each primary process; EBUSY),
        what it means (here the DNs' drives are named by traddr, which the kit takes whatever
        its group: name drives in distinct groups or select them, the group-aware selection of
        decision row 57, not a question left to the owner; a selected drive's message is
        I4iMetal.test_fewer_groups_than_dns's), that a billing box is collected, terminated,
        then asked, and leaves the unclean drive out."""
        for b in ('0000:1f:00.0', '0000:1f:00.1', '0000:1f:00.2'):
            self.pci.device(b, group=12)
        self.pci.device('0000:20:00.0', group=13)
        self.pci.device('0000:20:00.1', group=13)
        lay = L.record_iommu(resolved_one('0000:1f:00.0', '0000:1f:00.1', '0000:20:00.0',
                                          '0000:20:00.1', unclean='0000:1f:00.2'), self.read)
        self.assertEqual(L.shared_groups(lay), [
            (12, [('dn1', '0000:1f:00.0'), ('dn2', '0000:1f:00.1')]),
            (13, [('dn3', '0000:20:00.0'), ('dn4', '0000:20:00.1')])])
        why = L.shared_group_problem(lay)
        self.assertTrue(why.startswith(
            'IOMMU group 12 holds the drives of DNs dn1 (0000:1f:00.0) and dn2 (0000:1f:00.1); '
            'IOMMU group 13 holds the drives of DNs dn3 (0000:20:00.0) and dn4 (0000:20:00.1): '
            'the DNs run at the same time, each its own SPDK process'), why)
        for needle in ('VFIO lets one process open an IOMMU group',
                       'DPDK opens /dev/vfio/<group> itself in each primary process',
                       'the second open fails with EBUSY',
                       'would not attach its drive. The drives of DNs dn1, dn2, dn3 and dn4 are '
                       'named by traddr, which the kit takes whatever its IOMMU group: name '
                       'drives in distinct groups, or select them ("instance-store:<i>", one '
                       'drive of each group before a second of any); on a billing box: '
                       'collect, terminate, ask',
                       'The unclean drive may share a DN\'s group'):
            self.assertIn(needle, why)
        self.assertNotIn('0000:1f:00.2', why)
        self.assertNotIn('owner\'s to decide', why)
        self.assertEqual(L.hand_over(lay, root_bdfs=[]), (None, why))
        # dn1's drive selected, dn2's named in its group: the message names dn2 alone
        lay['processes']['dn1']['disk']['select'] = 'instance-store:0'
        lay['processes']['dn3']['disk']['select'] = 'instance-store:1'
        lay['processes']['dn4']['disk']['select'] = 'instance-store:5'
        self.assertIn('The drive of DN dn2 is named by traddr, which',
                      L.shared_group_problem(lay))
        # three DNs in one group, the third's drive recorded only as a member of the group
        lay = resolved_one('0000:1f:00.0', '0000:1f:00.1', '0000:1f:00.2')
        lay['devices']['iommu_groups'] = {'0000:1f:00.0': self.read('0000:1f:00.0')}
        self.assertEqual(L.shared_groups(lay), [(12, [('dn1', '0000:1f:00.0'),
                                                      ('dn2', '0000:1f:00.1'),
                                                      ('dn3', '0000:1f:00.2')])])
        self.assertIn('DNs dn1 (0000:1f:00.0), dn2 (0000:1f:00.1) and dn3 (0000:1f:00.2)',
                      L.shared_group_problem(lay))
        # a mixed group is still refused for what it holds, before the shared group
        self.pci.device('0000:30:00.0', group=20)
        self.pci.device('0000:30:00.1', cls='0x020000', model=None, driver='ena', group=20)
        lay = L.record_iommu(resolved_one('0000:30:00.0', '0000:1f:00.0', '0000:1f:00.1'),
                             self.read)
        self.assertIn('IOMMU group 20 of drive 0000:30:00.0 also holds 0000:30:00.1',
                      L.hand_over(lay, root_bdfs=[])[1])
        self.assertIn('IOMMU group 12 holds the drives of DNs dn2 (0000:1f:00.0) and dn3',
                      L.shared_group_problem(lay))

    def test_a_mixed_group(self):
        """A group that also holds a network device, an NVMe drive of another model, or the
        root drive's controller cannot go to SPDK: refused, naming it."""
        self.pci.device('0000:1f:00.0', group=12)
        self.pci.device('0000:1f:00.1', cls='0x020000', model=None, driver='ena', group=12)
        lay = L.record_iommu(resolved_one('0000:1f:00.0'), self.read)
        lst, why = L.hand_over(lay, root_bdfs=[])
        self.assertIsNone(lst)
        self.assertIn('IOMMU group 12 of drive 0000:1f:00.0 also holds 0000:1f:00.1 (class '
                      '0x020000, model None), not an instance-store drive', why)
        self.pci.device('0000:30:00.0', group=20)
        self.pci.device('0000:30:00.1', model='Amazon Elastic Block Store', group=20)
        lay = L.record_iommu(resolved_one('0000:30:00.0'), self.read)
        self.assertIn('not an instance-store drive', L.hand_over(lay, root_bdfs=[])[1])
        why = L.hand_over(lay, root_bdfs=['0000:30:00.1'])[1]
        self.assertIn('also holds 0000:30:00.1, the root drive\'s controller', why)
        self.assertIn('is the root drive\'s controller',
                      L.hand_over(lay, root_bdfs=['0000:30:00.0'])[1])

    def test_a_group_with_a_bridge(self):
        """A drive below a root port or a switch port without ACS shares its group with that
        bridge. Such a group goes (decision row 58), the bridge not in the list (setup.sh
        binds only the listed addresses, so the bridge stays on its own driver, and vfio-pci
        exempts a bridge from its viability rule). The drive's sibling function still goes
        with it; a bridge is not a DN's drive, so no two DNs share a group through it."""
        self.pci.device('0000:00:02.0', cls='0x060400', model=None, driver='pcieport', group=7)
        self.pci.device('0000:01:00.0', group=7)
        lay = L.record_iommu(resolved_one('0000:01:00.0'), self.read)
        self.assertEqual(lay['devices']['iommu_groups']['0000:01:00.0']['devices'][0]['class'],
                         '0x060400')
        self.assertEqual(L.hand_over(lay, root_bdfs=[]), (['0000:01:00.0'], None))
        self.assertEqual(L.hand_over(lay, root_bdfs=[], at_once=False), (['0000:01:00.0'], None))
        self.assertFalse(L.is_bridge({'class': '0x010802'}))
        self.assertTrue(L.is_bridge({'class': '0x060400'}))
        # a two-function drive below the bridge: both functions, not the bridge
        self.pci.device('0000:00:03.0', cls='0x060400', model=None, driver='pcieport', group=8)
        self.pci.device('0000:02:00.0', group=8)
        self.pci.device('0000:02:00.1', group=8)
        lay = L.record_iommu(resolved_one('0000:01:00.0', '0000:02:00.0',
                                          unclean='0000:02:00.1'), self.read)
        self.assertEqual(L.shared_groups(lay), [])
        self.assertEqual(L.hand_over(lay, root_bdfs=[]),
                         (['0000:01:00.0', '0000:02:00.0', '0000:02:00.1'], None))

    def test_a_group_with_a_bridge_and_another_device(self):
        """The bridge allowed, the rest of the rule stands: a group that also holds a network
        device, a drive of another model or the root drive's controller is refused, naming it,
        whether the bridge comes before or after it in the group."""
        self.pci.device('0000:00:02.0', cls='0x060400', model=None, driver='pcieport', group=7)
        self.pci.device('0000:01:00.0', group=7)
        self.pci.device('0000:01:00.1', cls='0x020000', model=None, driver='ena', group=7)
        lay = L.record_iommu(resolved_one('0000:01:00.0'), self.read)
        lst, why = L.hand_over(lay, root_bdfs=[])
        self.assertIsNone(lst)
        self.assertIn('IOMMU group 7 of drive 0000:01:00.0 also holds 0000:01:00.1 (class '
                      '0x020000, model None), not an instance-store drive', why)
        self.assertNotIn('bridge', why)
        self.assertEqual(L.hand_over(lay, root_bdfs=[], at_once=False), (None, why))
        self.pci.device('0000:10:00.0', group=9)
        self.pci.device('0000:10:00.1', model='Amazon Elastic Block Store', group=9)
        self.pci.device('0000:10:1f.0', cls='0x060400', model=None, driver='pcieport', group=9)
        lay = L.record_iommu(resolved_one('0000:10:00.0'), self.read)
        self.assertIn('also holds 0000:10:00.1 (class 0x010802, model Amazon Elastic Block '
                      'Store), not an instance-store drive', L.hand_over(lay, root_bdfs=[])[1])
        self.assertIn('IOMMU group 9 of drive 0000:10:00.0 also holds 0000:10:00.1, the root '
                      'drive\'s controller', L.hand_over(lay, root_bdfs=['0000:10:00.1'])[1])

    def test_run_perf_hand_over_with_a_bridge(self):
        """--hand-over with a bridge in the drive's group: the group read again from sysfs and
        confirmed (the bridge a member then as at resolution), one line without the bridge,
        exit 0; a group whose bridge was not there at resolution is refused as changed."""
        import run_perf
        self.pci.device('0000:00:02.0', cls='0x060400', model=None, driver='pcieport', group=7)
        self.pci.device('0000:01:00.0', group=7)
        self.pci.device('0000:01:00.1', group=7)
        lay = L.record_iommu(resolved_one('0000:01:00.0'), self.read)
        self.assertEqual(run_perf.hand_over(lay, self.d.name, ['0000:04:00.0']),
                         (0, '0000:01:00.0 0000:01:00.1'))
        before = copy.deepcopy(lay)
        g = before['devices']['iommu_groups']['0000:01:00.0']
        g['devices'] = [m for m in g['devices'] if m['bdf'] != '0000:00:02.0']
        rc, why = run_perf.hand_over(before, self.d.name, [])
        self.assertEqual(rc, 2)
        self.assertIn('not the one recorded at resolution (then group 7: 0000:01:00.0 '
                      '0000:01:00.1; now group 7: 0000:00:02.0 0000:01:00.0 0000:01:00.1)', why)

    def test_no_iommu(self):
        """A virtual instance (no IOMMU: uio_pci_generic): no group is read or saved, and the
        drives go alone."""
        self.pci.device('0000:00:1f.0')
        self.assertIsNone(self.read('0000:00:1f.0'))
        lay = L.record_iommu(resolved_one('0000:00:1f.0'), self.read)
        self.assertNotIn('iommu_groups', lay['devices'])
        self.assertEqual(L.hand_over(lay, root_bdfs=['0000:00:04.0']), (['0000:00:1f.0'], None))
        self.assertEqual(L.handover_drives(layout('lane')), [])

    def test_confirm_groups(self):
        """At the hand-over sysfs is read again: a group as recorded is taken (a member's model
        unreadable now, on vfio-pci already, from the record); a group that changed since the
        resolution is refused; a group sysfs does not show is taken from the record."""
        self.pci.device('0000:1f:00.0', group=12)
        self.pci.device('0000:1f:00.1', group=12)
        saved = {'0000:1f:00.0': self.read('0000:1f:00.0')}
        now = copy.deepcopy(saved)
        now['0000:1f:00.0']['devices'][1]['model'] = None
        got, why = L.confirm_groups(saved, now)
        self.assertIsNone(why)
        self.assertEqual(got['0000:1f:00.0']['devices'][1]['model'], MODEL)
        self.assertEqual(L.confirm_groups(saved, {'0000:1f:00.0': None}), (saved, None))
        moved = copy.deepcopy(saved)
        moved['0000:1f:00.0']['group'] = 14
        got, why = L.confirm_groups(saved, moved)
        self.assertIsNone(got)
        self.assertIn('not the one recorded at resolution (then group 12: 0000:1f:00.0 '
                      '0000:1f:00.1; now group 14', why)
        self.assertEqual(L.confirm_groups({}, {'0000:00:1f.0': None}), ({}, None))

    def test_run_perf_hand_over(self):
        """run_perf.py --hand-over's work (run_perf.hand_over): one line of PCI addresses, or
        exit 2 with the reason (an unresolved layout, a changed group, a mixed group, an
        unresolved root). Reads only."""
        import run_perf
        self.pci.device('0000:1f:00.0', group=12)
        self.pci.device('0000:1f:00.1', group=12)
        lay = L.record_iommu(resolved_one('0000:1f:00.0'), self.read)
        self.assertEqual(run_perf.hand_over(lay, self.d.name, []),
                         (0, '0000:1f:00.0 0000:1f:00.1'))
        rc, why = run_perf.hand_over(layout('aws-small-drive'), self.d.name, [])
        self.assertEqual(rc, 2)
        self.assertIn('not resolved', why)
        # the fake sysfs has no /sys/dev/block nor /sys/class/block: the root is not resolved
        rc, why = run_perf.hand_over(lay, self.d.name)
        self.assertEqual(rc, 2)
        self.assertIn('root file system\'s block device could not be resolved', why)
        changed = copy.deepcopy(lay)
        changed['devices']['iommu_groups']['0000:1f:00.0']['group'] = 9
        rc, why = run_perf.hand_over(changed, self.d.name, [])
        self.assertEqual(rc, 2)
        self.assertIn('not the one recorded at resolution', why)
        rc, why = run_perf.hand_over(lay, self.d.name, ['0000:1f:00.1'])
        self.assertEqual(rc, 2)
        self.assertIn('the root drive\'s controller', why)
        self.assertEqual(run_perf.hand_over(layout('lane'), self.d.name, [])[0], 2)
        # two DNs on the two functions of group 12: exit 2, naming the group and the DNs
        two = L.record_iommu(resolved_one('0000:1f:00.0', '0000:1f:00.1'), self.read)
        rc, why = run_perf.hand_over(two, self.d.name, [])
        self.assertEqual(rc, 2)
        self.assertIn('IOMMU group 12 holds the drives of DNs dn1 (0000:1f:00.0) and dn2 '
                      '(0000:1f:00.1)', why)
        self.assertIn('EBUSY', why)


def i4i_metal(groups='device', node=1):
    """An i4i.metal's expected shape (the kit reads the box's own): lscpu of 2 NUMA nodes x 32
    cores x 2 threads (CPU n's sibling n + 64, machine()); the root on an EBS volume; eight
    instance-store drives as four two-function PCI devices (one capture), all on NUMA node
    node (or node[k] for device k). groups: "device" (both functions of a device in one IOMMU
    group: no ACS between them), "function" (each function a group of its own: eight groups),
    "pair" (two devices to a group: two groups of four, fewer than the layout's four DNs), None
    (no IOMMU). (cpus, drives, read_iommu_group)."""
    cpus = L.parse_lscpu(machine(2, 32, 2))
    bdfs = ['0000:%02x:00.%d' % (0x80 + i // 2, i % 2) for i in range(8)]
    drives = [{'name': 'nvme0', 'bdf': '0000:00:04.0', 'model': 'Amazon Elastic Block Store',
               'node': 0}]
    drives += [{'name': 'nvme%d' % (i + 1), 'bdf': b, 'model': MODEL,
                'node': node[i // 2] if isinstance(node, (list, tuple)) else node}
               for i, b in enumerate(bdfs)]

    def gid(b):
        i = bdfs.index(b)
        return 40 + {'device': i // 2, 'pair': i // 4}.get(groups, i)

    def read(bdf):
        if groups is None or bdf not in bdfs:
            return None
        return {'group': gid(bdf), 'devices': [
            {'bdf': b, 'class': '0x010802', 'vendor': '0x1d0f', 'device': '0xcd01',
             'model': MODEL, 'driver': 'nvme'} for b in bdfs if gid(b) == gid(bdf)]}
    return cpus, drives, read


EIGHT = ['0000:%02x:00.%d' % (0x80 + i // 2, i % 2) for i in range(8)]


class I4iMetal(unittest.TestCase):
    """The group-aware DN drive selection (decision row 57): the measured layout and the
    rehearsal's on an i4i.metal of four two-function drives, the drives' IOMMU groups read at
    the resolution. Where both functions of a device share a group, dn1 to dn4 take the first
    function of each device and the unclean drive dn1's sibling: no group holds two DNs, and
    the hand-over takes the eight drives. With a group per function, or no IOMMU, the order is
    PCI address order.
    With two groups of four (fewer groups than DNs) two DNs share each group: the resolution
    stands (the kernel phase), the hand-over is refused (VFIO: one process per group)."""

    def resolved(self, name, groups, node=1):
        cpus, drives, read = i4i_metal(groups, node)
        out = L.resolve(layout(name), cpus, drives, root_bdfs=['0000:00:04.0'], groups=read)
        out = L.check_lba(out, lambda bdf: id_ns([(9, 0, 0)], 0))
        return L.record_iommu(out, read)

    @staticmethod
    def dns(lay):
        return [lay['processes']['dn%d' % i]['disk']['traddr'] for i in range(1, 5)]

    def test_the_selection_and_the_guard(self):
        """With a group per device, PCI address order would put dn1 and dn2 on the first
        device's two functions and the hand-over would refuse them; the group-aware selection
        takes the first function of each device, so the hand-over goes."""
        root = ['0000:00:04.0']
        for name in ('aws-stage-a', 'aws-rehearsal'):
            for groups in ('device', 'function', None):
                what = (name, groups)
                lay = self.resolved(name, groups)
                self.assertEqual(problems_of(lay), [], what)
                # the resolution's own check (Run.resolve) passes in every case
                self.assertIsNone(L.hand_over(lay, root_bdfs=root, at_once=False)[1], what)
                self.assertEqual(L.shared_groups(lay), [], what)
                self.assertIsNone(L.shared_group_problem(lay), what)
                lst, why = L.hand_over(lay, root_bdfs=root)
                self.assertIsNone(why, what)
                if groups == 'device':
                    self.assertEqual(self.dns(lay), ['0000:80:00.0', '0000:81:00.0',
                                                     '0000:82:00.0', '0000:83:00.0'], what)
                    self.assertEqual(lay['devices']['unclean_traddr'], '0000:80:00.1', what)
                    self.assertEqual([lay['devices']['iommu_groups'][b]['group']
                                      for b in self.dns(lay)], [40, 41, 42, 43], what)
                    self.assertEqual(lst, EIGHT, what)  # every drive, its sibling with it
                else:
                    self.assertEqual(self.dns(lay), ['0000:80:00.0', '0000:80:00.1',
                                                     '0000:81:00.0', '0000:81:00.1'], what)
                    self.assertEqual(lay['devices']['unclean_traddr'], '0000:82:00.0', what)
                    self.assertEqual(lst, EIGHT[:5], what)
                    self.assertEqual('iommu_groups' in lay['devices'], groups is not None, what)

    def test_fewer_groups_than_dns(self):
        """Two groups of four: the order takes one of each group, then a second of each, so
        dn3 shares dn1's group and dn4 dn2's. The resolution stands; the hand-over is refused,
        the message naming the groups, the DNs and their drives and the layout's pcie DNs: the
        machine has fewer IOMMU groups than they are (not an open choice); on a billing box:
        collect, terminate, ask."""
        root = ['0000:00:04.0']
        for name in ('aws-stage-a', 'aws-rehearsal'):
            lay = self.resolved(name, 'pair')
            self.assertEqual(self.dns(lay), ['0000:80:00.0', '0000:82:00.0', '0000:80:00.1',
                                             '0000:82:00.1'], name)
            self.assertEqual(lay['devices']['unclean_traddr'], '0000:81:00.0', name)
            self.assertEqual(problems_of(lay), [], name)
            self.assertEqual(L.hand_over(lay, root_bdfs=root, at_once=False), (EIGHT, None))
            self.assertEqual(L.shared_groups(lay), [
                (40, [('dn1', '0000:80:00.0'), ('dn3', '0000:80:00.1')]),
                (41, [('dn2', '0000:82:00.0'), ('dn4', '0000:82:00.1')])], name)
            lst, why = L.hand_over(lay, root_bdfs=root)
            self.assertIsNone(lst, name)
            self.assertEqual(why, L.shared_group_problem(lay))
            self.assertTrue(why.startswith(
                'IOMMU group 40 holds the drives of DNs dn1 (0000:80:00.0) and dn3 '
                '(0000:80:00.1); IOMMU group 41 holds the drives of DNs dn2 (0000:82:00.0) and '
                'dn4 (0000:82:00.1): the DNs run at the same time'), why)
            self.assertIn('so the second DN of a group would not attach its drive. The kit '
                          'selects one drive of each IOMMU group before a second of any (the '
                          'owner\'s decision of 2026-12-14), so this machine\'s drives are in '
                          'fewer IOMMU groups than the layout has pcie DNs (4: dn1, dn2, dn3 and '
                          'dn4), and the layout\'s SPDK cases cannot run on it; on a billing '
                          'box: collect, terminate, ask. The unclean drive may share', why)
            self.assertNotIn('owner\'s to decide', why)
            self.assertNotIn('traddr', why)

    def test_selects_past_the_groups(self):
        """With the DNs' selects not instance-store:0 to N-1 the machine need not have fewer
        IOMMU groups than the layout's pcie DNs (a box of four groups of two: dn2 selecting
        instance-store:4 takes dn1's sibling): the message names the select that reaches past
        the groups."""
        root = ['0000:00:04.0']
        cpus, drives, read = i4i_metal('device')
        for dns, past in ((4, 'the select of DN dn2 (instance-store:4) does'),
                          (2, 'the select of DN dn2 (instance-store:4) does')):
            lay = layout('aws-stage-a')
            lay['processes']['dn2']['disk']['select'] = 'instance-store:4'
            lay['devices']['unclean_select'] = 'instance-store:5'
            if dns == 2:
                for n in ('dn3', 'dn4'):
                    del lay['processes'][n]
            out = L.resolve(lay, cpus, drives, root_bdfs=root, groups=read)
            out = L.record_iommu(L.check_lba(out, lambda bdf: id_ns([(9, 0, 0)], 0)), read)
            self.assertEqual([out['processes']['dn%d' % i]['disk']['traddr'] for i in (1, 2)],
                             ['0000:80:00.0', '0000:80:00.1'], dns)
            why = L.shared_group_problem(out)
            self.assertTrue(why.startswith('IOMMU group 40 holds the drives of DNs dn1 '
                                           '(0000:80:00.0) and dn2 (0000:80:00.1)'), why)
            self.assertIn('The kit selects one drive of each IOMMU group before a second of any '
                          '(the owner\'s decision of 2026-12-14), so a select takes a second '
                          'drive of a group only past the number of IOMMU groups among this '
                          'machine\'s drives, as %s here, and the layout\'s SPDK cases cannot '
                          'run on it (the selects instance-store:0 to N-1 of N pcie DNs share no '
                          'group on a machine of N groups or more); on a billing box' % past, why)
            self.assertNotIn('fewer IOMMU groups', why)
            self.assertEqual(L.hand_over(out, root_bdfs=root), (None, why))
        # two groups of four, the selects 0, 2, 4 and 6: the four DNs all in the first group
        cpus, drives, read = i4i_metal('pair')
        lay = layout('aws-stage-a')
        for i, k in ((1, 0), (2, 2), (3, 4), (4, 6)):
            lay['processes']['dn%d' % i]['disk']['select'] = 'instance-store:%d' % k
        lay['devices']['unclean_select'] = 'instance-store:1'
        out = L.resolve(lay, cpus, drives, root_bdfs=root, groups=read)
        out = L.record_iommu(L.check_lba(out, lambda bdf: id_ns([(9, 0, 0)], 0)), read)
        why = L.shared_group_problem(out)
        self.assertIn('as the selects of DNs dn2 (instance-store:2), dn3 (instance-store:4) and '
                      'dn4 (instance-store:6) do here', why)

    def test_the_selection_over_sysfs(self):
        """read_iommu_group itself as the reader, over a fake sysfs of the box (a group per
        device, the EBS root alone in a group of its own): dn1 to dn4 on the first functions,
        the unclean drive on dn1's sibling, and run_perf.py --hand-over's line the eight drives
        in PCI address order."""
        import run_perf
        with tempfile.TemporaryDirectory() as d:
            pci = FakePci(d)
            pci.device('0000:00:04.0', model='Amazon Elastic Block Store', group=3)
            for i, b in enumerate(EIGHT):
                pci.device(b, group=40 + i // 2)

            def read(bdf):
                return L.read_iommu_group(bdf, d)
            cpus, drives, _ = i4i_metal('device')
            out = L.resolve(layout('aws-rehearsal'), cpus, drives, root_bdfs=['0000:00:04.0'],
                            groups=read)
            lay = L.record_iommu(L.check_lba(out, lambda bdf: id_ns([(9, 0, 0)], 0)), read)
            self.assertEqual(self.dns(lay), EIGHT[0::2])
            self.assertEqual(lay['devices']['unclean_traddr'], '0000:80:00.1')
            self.assertEqual(run_perf.hand_over(lay, d, ['0000:00:04.0']), (0, ' '.join(EIGHT)))

    def test_the_drives_numa_nodes(self):
        """The DNs' cores follow their drive's node, the CNs go on the node most DNs use
        (placement: decision row 35). With the drives of the first two devices on node 0 and
        the others on node 1, PCI address order would put the four DNs on node 0; one drive per
        group puts two on each node, the CNs on one of them. Recorded, not changed: the selection
        does not prefer a node."""
        cpus = {c['cpu']: c['node'] for c in L.parse_lscpu(machine())}
        for groups, nodes in (('device', [0, 0, 1, 1]), ('function', [0, 0, 0, 0])):
            lay = self.resolved('aws-stage-a', groups, node=[0, 0, 1, 1])
            self.assertEqual([lay['processes']['dn%d' % i]['disk']['numa_node']
                              for i in range(1, 5)], nodes, groups)
            for i in range(1, 5):
                self.assertEqual({cpus[c] for c in L.cpus_of(lay, 'dn%d' % i)}, {nodes[i - 1]},
                                 (groups, i))
            cn = {cpus[c] for n in ('cn_a', 'cn_b') for c in L.cpus_of(lay, n)}
            self.assertEqual(len(cn), 1, groups)
            self.assertIn(cn.pop(), nodes, groups)


class ForTheLab(unittest.TestCase):

    def test_world_layout_is_what_the_lab_takes(self):
        from dnvlab import world
        wl = L.world_layout(lane())
        specs = world.layout_specs(wl)
        self.assertEqual(sorted(specs), ['cn_a', 'cn_b', 'dn1', 'dn2', 'dn3', 'dn4', 'host'])
        self.assertEqual(specs['dn4'].cores, '0x40')
        self.assertEqual(world.layout_disk('dn1', wl['processes']['dn1']['disk'], 1)[0],
                         'aio-file')

    def test_with_cn_cores(self):
        lay = lane()
        two = L.with_cn_cores(lay, 'cn_a', [0, 1])
        self.assertEqual(L.cpus_of(two, 'cn_a'), [0, 1])
        self.assertEqual(L.cpus_of(lay, 'cn_a'), [0])

    def test_world_layout_carries_the_disk_option(self):
        """The disk option reaches the lab as the layout gives it (world_layout copies the
        disk)."""
        wl = L.world_layout(layout('lane-blk4k'))
        self.assertEqual(wl['processes']['dn1']['disk'],
                         {'kind': 'aio-file', 'size_gib': 4, 'block_size': 512, 'blk4k': True})

    def test_constants(self):
        self.assertTrue(dnvperf.DISCARD_BANNER.startswith('NUMBERS DISCARDED'))
        self.assertEqual(dnvperf.DISCARD_BANNER, 'NUMBERS DISCARDED: lane run, not a measurement')
        self.assertEqual(dnvperf.discard_banner(lane()), dnvperf.DISCARD_BANNER)
        self.assertEqual(copy.deepcopy(L.section(lane(), 'timing'))['rebuild_cap_mib_s'], 64)


if __name__ == '__main__':
    unittest.main()
