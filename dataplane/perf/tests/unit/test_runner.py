# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of perf/dnvperf/runner.py on a fake machine (no fio, SPDK or kernel object runs):
the CPU window of a timed point, the checks of a sized point (every IO of its region, the drives'
counters), the verify pass's byte counts, the device floors and the drive's preconditioning, the
sequential point after a snapshot without a ramp, the dirty load's recovery line, and the
layout resolved once and saved, with the LBA formats of its drives checked. Pure."""

import json
import os
import sys
import tempfile
import threading
import types
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvperf import cpu  # noqa: E402
from dnvperf import layout as L  # noqa: E402
from dnvperf import matrix as M  # noqa: E402
from dnvperf import queues  # noqa: E402
from dnvperf import runner as R  # noqa: E402
from dnvperf import sanity  # noqa: E402
from dnvperf import workloads as W  # noqa: E402
from dnvperf.stacks import common as SC  # noqa: E402

MiB = W.MiB
GiB = W.GiB
PERF_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
# lscpu -p=CPU,CORE,SOCKET,NODE of the lane's 8 vCPUs (two threads per core)
LANE_LSCPU = '# CPU,Core,Socket,Node\n0,0,0,0\n1,0,0,0\n2,1,0,0\n3,1,0,0\n4,2,0,0\n5,2,0,0\n' \
             '6,3,0,0\n7,3,0,0\n'


def fio_res(direction='write', ios=0, nbytes=0, iops=1000.0, err=0):
    part = {'iops': iops, 'bw_bytes': 0.0, 'io_bytes': nbytes, 'total_ios': ios,
            'short_ios': 0, 'drop_ios': 0}
    zero = {'iops': 0.0, 'bw_bytes': 0.0, 'io_bytes': 0, 'total_ios': 0, 'short_ios': 0,
            'drop_ios': 0}
    res = {'error': err, 'total_err': 0, 'read': dict(zero), 'write': dict(zero),
           'trim': dict(zero), 'direction': direction, 'iops': iops, 'mib_s': 1.0,
           'p50_us': 1.0, 'p99_us': 2.0, 'p999_us': 3.0, 'ios': ios, 'rc': 0, 'seconds': 1.0}
    res[direction] = part
    return res


class Proc:
    def poll(self):
        return 0


class FakeStack:
    """Drive counters that move by what the test says the drives did."""

    stack = 'dnv'

    def __init__(self, moved=None):
        self.n = 0
        self.moved = moved or {}

    def drive_counters(self):
        self.n += 1
        if self.n % 2:
            return {'read_ops': 0, 'read_bytes': 0, 'write_ops': 0, 'write_bytes': 0}
        out = {'read_ops': 0, 'read_bytes': 0, 'write_ops': 0, 'write_bytes': 0}
        out.update(self.moved)
        return out


class Base(unittest.TestCase):

    def setUp(self):
        self.d = tempfile.TemporaryDirectory()
        self.saved = {}
        # an empty sysfs: no test reads or writes the build host's /sys (Run.resolve's governor;
        # the tests of head_info patch SYSFS again with a tree of their own)
        self.empty_sys = os.path.join(self.d.name, 'empty-sys')
        os.makedirs(self.empty_sys)
        for mod, name, value in ((R, 'log', lambda *a, **k: None), (R, 'FIO_START_S', 0.0),
                                 (R, 'SYSFS', self.empty_sys)):
            self.saved[(mod, name)] = getattr(mod, name)
            setattr(mod, name, value)
        self.fio = types.SimpleNamespace()

    def tearDown(self):
        for (mod, name), v in self.saved.items():
            setattr(mod, name, v)
        self.d.cleanup()

    def patch(self, mod, name, value):
        self.saved.setdefault((mod, name), getattr(mod, name))
        setattr(mod, name, value)

    def rc(self, timing=None):
        fio_dir = os.path.join(self.d.name, 'fio')
        os.makedirs(fio_dir, exist_ok=True)
        return types.SimpleNamespace(
            tdir=self.d.name, fio_dir=fio_dir, sizes={'volume_gib': 1, 'verify_mib': 64},
            timing=timing or {'ramp_s': 0, 'runtime_s': 1, 'reps': 3, 'reps_variants': 1},
            fio={'ioengine': 'io_uring'}, fio_cpus=[1, 3], nvp_cores=[7], nvp_mem=512,
            case=types.SimpleNamespace(name='dnv_base'), banner=None,
            layout={'devices': {'precondition': 'none'}})

    def bench(self, stack=None, fio_cpus=None):
        rc = self.rc()
        doc = {'points': [], 'na': []}
        exp = types.SimpleNamespace(size=GiB, cluster=MiB, addr='127.0.0.1', port=4420,
                                    nqn='n', nsid=1)
        st = stack or FakeStack()
        st.sampled = []

        def sampler(host_cpus):
            st.sampled.append(list(host_cpus))
            return cpu.Sampler({}, {}, None, host_cpus, stat_path=self.stat_path())
        st.sampler = sampler
        return R.Bench(rc, doc, st, '/dev/nvme9n1', exp, fio_cpus), doc

    def stat_path(self):
        p = os.path.join(self.d.name, 'stat')
        with open(p, 'w') as f:
            f.write('cpu0 1 0 1 100 0 0 0 0 0 0\ncpu1 1 0 1 100 0 0 0 0 0 0\n')
        return p


class Window(unittest.TestCase):

    def test_inside_the_runtime(self):
        """The CPU window starts after the start-up allowance and the ramp and ends
        before the runtime does."""
        w0, w1 = R.window_marks(100.0, 0.5, 10, 60)
        self.assertEqual((w0, w1), (110.5, 170.0))
        for start in (0.0, 0.5, 10.4):          # any real start-up up to the allowance + ramp
            self.assertGreaterEqual(w1, w0)
            self.assertLessEqual(w1, 100.0 + start + 10 + 60)
        w0, w1 = R.window_marks(0.0, 2.0, 1, 3)  # the lane's spdk_nvme_perf
        self.assertEqual((w0, w1), (3.0, 4.5))


class SizedPoints(Base):

    def test_a_first_write_that_did_fewer_ios_than_its_clusters(self):
        """A first write's repetition owes one IO per cluster of its part."""
        b, doc = self.bench(FakeStack({'write_bytes': 1 << 40}))
        steps = M.core_steps(M.BY_NAME['dnv_base'], 'aws-full', 3, GiB, MiB)
        st = steps[0]
        want = W.first_write_ios(st.span[1], MiB)
        self.patch(R.fio, 'run', lambda *a, **k: fio_res('write', want - 1, (want - 1) * 4096))
        pt = b.fio_point(st.point, st.rep, span=st.span)
        self.assertTrue(any('the region asks %d' % want in x for x in pt['problems']),
                        pt['problems'])
        self.patch(R.fio, 'run', lambda *a, **k: fio_res('write', want, want * 4096))
        self.assertEqual(b.fio_point(st.point, st.rep, span=st.span)['problems'], [])

    def test_a_fill_that_wrote_less_than_its_part(self):
        b, doc = self.bench(FakeStack({'write_bytes': 1 << 40}))
        fill = [s for s in M.core_steps(M.BY_NAME['dnv_base'], 'aws-full', 3, GiB, MiB)
                if s.kind == 'point' and s.point.metric == 'fill-128k'][1]
        self.patch(R.fio, 'run', lambda *a, **k: fio_res('write', 10, fill.span[1] - MiB))
        pt = b.fio_point(fill.point, fill.rep, span=fill.span)
        self.assertTrue(any('the region is %d' % fill.span[1] in x for x in pt['problems']))
        self.assertEqual(pt['span'], list(fill.span))


class Drives(Base):

    def test_reads_that_never_reached_the_drives(self):
        """A read point whose drives read nothing fails its sanity check."""
        b, doc = self.bench(FakeStack({'read_bytes': 0}))
        p = [x for x in W.RANDOM if x.rw == 'randread' and x.qd == 32][0]
        self.patch(R.fio, 'start', lambda args, log: Proc())
        self.patch(R.fio, 'finish', lambda *a: fio_res('read', 1000, 1000 * 4096))
        pt = b.fio_point(p, 1)
        self.assertTrue(any('did not reach the drives' in x for x in pt['problems']))
        self.assertTrue(sanity.problems({'points': [pt], 'complete': True}, []))
        b2, _ = self.bench(FakeStack({'read_bytes': 1000 * 4096}))
        self.assertEqual(b2.fio_point(p, 1)['problems'], [])

    def test_the_timed_point_has_its_cpu_window(self):
        b, doc = self.bench(FakeStack({'write_bytes': 1 << 30}))
        p = [x for x in W.RANDOM if x.rw == 'randwrite' and x.qd == 32][0]
        self.patch(R.fio, 'start', lambda args, log: Proc())
        self.patch(R.fio, 'finish', lambda *a: fio_res('write', 1000, 1000 * 4096, iops=500.0))
        pt = b.fio_point(p, 1)
        self.assertIn('window_s', pt['cpu'])
        self.assertEqual(pt['cpu']['ios'], int(500.0 * pt['cpu']['window_s']))


class Verify(Base):

    def test_a_verify_that_read_nothing_back(self):
        """The verify passes owe every byte of their length."""
        b, doc = self.bench()
        rc = b.rc
        n = 64 * MiB

        def run(args, out, *a, **k):
            if '--verify_only' in args:
                return fio_res('read', 0, 0, iops=0.0)
            r = fio_res('write', n // 131072, n)
            r['read']['io_bytes'] = n
            return r
        self.patch(R.fio, 'run', run)
        R.verify(rc, doc, b)
        self.assertFalse(doc['verify']['ok'])
        self.assertTrue(any('verify-only' in x and 'read back' in x
                            for x in doc['verify']['problems']), doc['verify'])


class Floors(Base):

    def stack(self, kind, target, name='raw'):
        return types.SimpleNamespace(stack=name, floor_target=lambda: (kind, target))

    def run_floors(self, stack, pre):
        rc = self.rc()
        rc.layout = {'devices': {'precondition': pre}}
        doc = {'points': [], 'na': []}
        ran = []
        fb = types.SimpleNamespace(
            spdk_point=lambda p, rep, trid=None, host=None: ran.append((p.metric, host)),
            with_dev=lambda dev: types.SimpleNamespace(
                volume=GiB,
                sized_write=lambda span, what=None: ran.append((what, span)),
                fio_point=lambda p, rep, host=None: ran.append((p.metric, host))))
        self.patch(R, 'precondition_pcie', lambda rc_, doc_, bdf: ran.append(('pre', bdf)))
        R.run_floors(rc, doc, stack, fb)
        return ran, {(x['metric'], x['host']): x['reason'] for x in doc['na']}

    def test_a_drive_not_preconditioned_has_no_read_floor(self):
        """A read of blocks nobody wrote measures no media."""
        ran, nas = self.run_floors(self.stack('pcie', '0000:81:00.0'), 'none')
        self.assertEqual(ran, [('floor-rand-write-4k', 'spdk-pcie')])
        self.assertIn('not "full"', nas[('floor-rand-read-4k', 'spdk-pcie')])
        self.assertIn('kernel case', nas[('floor-rand-read-4k', 'fio-dev')])
        ran, nas = self.run_floors(self.stack('pcie', '0000:81:00.0'), 'full')
        self.assertEqual(ran, [('pre', '0000:81:00.0'), ('floor-rand-read-4k', 'spdk-pcie'),
                               ('floor-rand-write-4k', 'spdk-pcie')])

    def test_the_kernel_drivers_floor_writes_its_range_first(self):
        """The kernel case's fio floor on the drive's kernel device."""
        ran, nas = self.run_floors(self.stack('dev', '/dev/nvme1n1', 'kernel'), 'range')
        self.assertEqual(ran, [('precondition', (0, GiB)), ('floor-rand-read-4k', 'fio-dev'),
                               ('floor-rand-write-4k', 'fio-dev')])
        self.assertEqual(nas, {})               # the kernel case has no spdk-pcie rows


class Blk4kRows(Base):
    """The raw case's rows through dnv_blk4k (runner.run_blk4k, decision row 51): n/a without
    the disk option; with it, after the bare points and their verify, the adapter's export, the
    kernel host on it, the random points of fio and spdk_nvme_perf once each with the variant,
    its verify; the stack's down() after. And the pitfalls around them: spdk_nvme_perf's output
    named by the variant, a labelled verify after the unlabelled one, the snapshot target."""

    def test_na_without_the_option(self):
        rc = self.rc()
        doc = {'points': [], 'na': [], 'timings': {}, 'extended': {}}
        st = types.SimpleNamespace(stack='raw', blk4k_reason=lambda: 'n/a: no option blk4k',
                                   blk4k_up=lambda: self.fail('no export without the option'))
        R.run_blk4k(rc, doc, st)
        self.assertEqual(sorted((x['metric'], x['host'], x['qd'], x['variant'])
                                for x in doc['na']),
                         sorted(tuple(r) for r in M.extended_rows('blk4k', 'raw')))
        self.assertTrue(all(x['reason'] == 'n/a: no option blk4k' for x in doc['na']))
        self.assertEqual(doc['points'], [])

    def fake_raw(self, calls):
        """A raw stack whose bring-up, export and teardown are recorded; and a Bench that
        records its points."""
        exp = types.SimpleNamespace(size=GiB, cluster=MiB, addr='127.0.0.1', port=4421,
                                    nqn='bare', nsid=1)
        exp4 = types.SimpleNamespace(**dict(vars(exp), nqn='blk4k'))

        class Bench:
            def __init__(self, export):
                self.export = export
                self.volume = GiB
                self.cluster = MiB

            def fio_point(self, p, rep, variant='', span=None, **kw):
                calls.append(('fio', p.metric, p.qd, rep, variant, self.export.nqn))

            def spdk_point(self, p, rep, variant='', **kw):
                calls.append(('spdk', p.metric, p.qd, rep, variant, self.export.nqn))

            def sized_write(self, span, rep=1, what='prefill'):
                calls.append(('fill', what))

        class Raw:
            stack = 'raw'
            blk4k_info = {'adapter': 'perfraw4k'}

            def floor_target(self):
                return 'na', 'n/a: lane (no drive)'

            def up(self):
                calls.append('up')
                return exp

            def store_ok(self):
                return []

            def dn_disks(self):
                return {}, []

            def blk4k_reason(self):
                return None

            def blk4k_up(self):
                calls.append('blk4k_up')
                return exp4

            def down(self):
                calls.append('down')
                return []

            def close_world(self, passed):
                calls.append(('close', passed))
                return []

        def connect(rc_, doc_, stack, e, key=None):
            calls.append(('connect', e.nqn, key))
            return Bench(e)

        def verify(rc_, doc_, b, label=None):
            calls.append(('verify', b.export.nqn, label))
        return Raw(), connect, verify

    def test_the_order_of_calls_with_the_option(self):
        from dnvperf import stacks
        calls = []
        raw, connect, verify = self.fake_raw(calls)
        self.patch(stacks, 'make', lambda rc_, case, layout=None, sub=None: raw)
        self.patch(R, 'connect_bench', connect)
        self.patch(R, 'verify', verify)
        rc = self.rc()
        rc.case = M.BY_NAME['raw']
        rc.run = types.SimpleNamespace(matrix='lane', counts=lambda: (1, 2))
        rc.timing = {'reps': 1, 'reps_variants': 1, 'ramp_s': 0, 'runtime_s': 1}
        doc = {'points': [], 'na': [], 'timings': {}, 'problems': [], 'leftovers': [],
               'extended': {}}
        R.run_standard(rc, doc)
        v = M.BLK4K_VARIANT
        at = calls.index(('verify', 'bare', None))
        self.assertEqual(calls[:2], ['up', ('connect', 'bare', None)])
        bare = calls[2:at]
        self.assertTrue(bare and all(c[0] in ('fio', 'spdk', 'fill') for c in bare), bare)
        self.assertFalse([c for c in bare if c[0] in ('fio', 'spdk') and c[4]])
        want = ['blk4k_up', ('connect', 'blk4k', v)]
        want += [('fio', p.metric, p.qd, 1, v, 'blk4k') for p in W.RANDOM]
        want += [('spdk', p.metric, p.qd, 1, v, 'blk4k') for p in W.SPDK_RANDOM]
        want += [('verify', 'blk4k', v), 'down', ('close', True)]
        self.assertEqual(calls[at + 1:], want)
        self.assertEqual(doc['extended']['blk4k'], {'adapter': 'perfraw4k'})
        self.assertIn('blk4k_up_s', doc['timings'])

    def test_spdk_perf_output_named_by_the_variant(self):
        b, doc = self.bench(FakeStack())
        outs = []

        def start(args, out):
            outs.append(os.path.basename(out))
            return Proc()
        self.patch(R.nvmeperf, 'start', start)
        self.patch(R.nvmeperf, 'finish', lambda *a: {
            'iops': 1000.0, 'mib_s': 1.0, 'rc': 0, 'p50_us': 1.0, 'p99_us': 2.0,
            'p999_us': 3.0})
        self.patch(R.nvmeperf, 'result_problems', lambda res, rc: [])
        self.patch(R, 'NVP_START_S', 0.0)
        p = [x for x in W.SPDK_RANDOM if x.qd == 32][0]
        b.spdk_point(p, 1)
        b.spdk_point(p, 1, variant=M.BLK4K_VARIANT)
        self.assertEqual(outs, ['%s-qd32-r1.txt' % p.metric, '%s-qd32-blk4k-r1.txt' % p.metric])
        self.assertEqual([x['variant'] for x in doc['points']], ['', 'blk4k'])
        self.assertEqual(doc['points'][1]['raw'], os.path.join('nvmeperf', outs[1]))

    def test_a_labelled_verify_after_the_unlabelled_one(self):
        """The raw case's bare verify (no label), then the adapter export's (label blk4k): one
        doc["verify"], the second under "per", its problems prefixed, both files kept."""
        b, doc = self.bench()
        rc = b.rc
        n = 64 * MiB
        outs = []

        def run(args, out, *a, **k):
            outs.append(os.path.basename(out))
            if '--verify_only' in args:
                if 'blk4k' in out:
                    return fio_res('read', 0, 0, iops=0.0)
                return fio_res('read', n // 131072, n)
            r = fio_res('write', n // 131072, n)
            r['read']['io_bytes'] = n
            return r
        self.patch(R.fio, 'run', run)
        R.verify(rc, doc, b)
        self.assertTrue(doc['verify']['ok'])
        R.verify(rc, doc, b, label='blk4k')
        v = doc['verify']
        self.assertFalse(v['ok'])
        self.assertEqual(sorted(v['per']), ['blk4k'])
        self.assertTrue(v['problems'] and all(x.startswith('blk4k: verify-only')
                                              for x in v['problems']), v)
        self.assertEqual(outs, ['verify.json', 'verify-only.json', 'verify-blk4k.json',
                                'verify-blk4k-only.json'])

    def test_the_snapshot_target_is_no_variants(self):
        pts = [{'metric': 'rand-write-4k', 'host': 'fio', 'qd': 32, 'variant': '', 'iops': 10},
               {'metric': 'rand-write-4k', 'host': 'spdk', 'qd': 32, 'variant': '', 'iops': 20},
               {'metric': 'rand-write-4k', 'host': 'fio', 'qd': 32, 'variant': 'blk4k',
                'iops': 30}]
        self.assertEqual(R.snapshot_target({'points': pts}), 10)
        self.assertIsNone(R.snapshot_target({'points': pts[1:]}))


class Snapshot(Base):

    def test_the_sequential_point_after_a_snapshot_has_no_ramp(self):
        """The seconds right after the snapshot are measured, not ramped over."""
        calls = []
        rc = self.rc({'ramp_s': 10, 'runtime_s': 60, 'reps': 1, 'reps_variants': 1})
        doc = {'points': [{'metric': 'seq-write-128k', 'host': 'fio', 'iops': 800.0}], 'na': []}
        b = types.SimpleNamespace(
            background=lambda p, name, rt, lat=False, iops=False:
                calls.append((p.metric, rt, iops)) or {'prefix': '/x', 'out': '/x/o'},
            finish_bg=lambda bg: dict(fio_res('write', 1, 1), cpu={}),
            record=lambda p, *a, **k: calls.append(('record', p.metric, k.get('seconds'))),
            fio_point=lambda *a, **k: calls.append(('fio_point',)))
        st = types.SimpleNamespace(stack='stock', snapshot=lambda n: None,
                                   delete_snapshot=lambda n: None)
        self.patch(R, 'time', types.SimpleNamespace(sleep=lambda s: None,
                                                    monotonic=R.time.monotonic))
        self.patch(R.fio, 'read_logs', lambda prefix, kind: [(1000, 200, 1), (2000, 800, 1)])
        self.patch(R.fio, 'longest_latency_ms', lambda e: (1.0, 1))
        R.run_snapshot(rc, doc, st, b, 1000.0)
        self.assertIn(('after-snapshot-seq-128k', 60, True), calls)
        self.assertNotIn(('fio_point',), calls)
        self.assertIn(('record', 'after-snapshot-seq-128k', 2.0), calls)


class Background(Base):
    """A load across an event: its CPU window is fio's own run, not the event's (the lane's
    stock case: a 33 s capped copy under a 3 s load would put the load's IOPS over 33 s of
    CPU)."""

    def test_the_cpu_window_ends_when_fio_exits(self):
        clock = {'t': 0.0}
        self.patch(R, 'time', types.SimpleNamespace(monotonic=lambda: clock['t'],
                                                    sleep=lambda s: None))

        class Slow:                 # exits at its third poll, "3 s" after it started
            n = 0

            def poll(self):
                self.n += 1
                clock['t'] += 1.0
                return 0 if self.n >= 3 else None
        b, doc = self.bench()
        samples = []

        def sample():
            samples.append(clock['t'])
            return {'t': clock['t'], 'stat': {}, 'reactors': {}, 'missing': []}
        b.sampler = types.SimpleNamespace(
            before=sample, sample=sample,
            fork=lambda: types.SimpleNamespace(sample=sample, close=lambda: None),
            delta=lambda b0, a, iops, ios, host_cpus=None: {'window_s': a['t'] - b0['t'],
                                                            'ios': ios})
        self.patch(R.fio, 'start', lambda args, log: Slow())
        p = W.REBUILDING[0]
        bg = b.background(p, p.metric, 3)
        bg['watch'].join(5)
        clock['t'] = 40.0           # the event (a capped copy) goes on long after fio's exit
        self.patch(R.fio, 'finish', lambda *a: fio_res('write', 3000, 3000 * 4096, iops=1000.0))
        res = b.finish_bg(bg)
        self.assertEqual(res['cpu']['window_s'], 3.0)
        self.assertEqual(res['wall_s'], 3.0)
        self.assertEqual(samples, [0.0, 3.0])

    def test_a_watcher_whose_sample_failed(self):
        self.patch(R.fio, 'start', lambda args, log: Proc())
        b, doc = self.bench()
        calls = []

        def sample():
            calls.append(1)
            if len(calls) == 2:
                raise OSError('gone')
            return {'t': 0.0, 'stat': {}, 'reactors': {}, 'missing': []}
        b.sampler = types.SimpleNamespace(
            before=sample, sample=sample,
            fork=lambda: types.SimpleNamespace(sample=sample, close=lambda: None),
            delta=lambda b0, a, iops, ios, host_cpus=None: {'ios': ios})
        bg = b.background(W.REBUILDING[0], 'x', 3)
        bg['watch'].join(5)
        self.assertIn('gone', bg['cpu1_error'])
        self.patch(R.fio, 'finish', lambda *a: fio_res('write', 3, 3 * 4096))
        self.assertEqual(b.finish_bg(bg)['cpu'], {'ios': 3})
        self.assertEqual(len(calls), 3)         # finish_bg sampled again

    def test_the_watcher_samples_with_clients_of_its_own(self):
        """The watcher thread's RPC clients are not the Bench's (an RPC client is not
        thread-safe: the main thread keeps the Bench's), and they are closed after its sample."""
        made = []
        busy = {'n': 0}

        class Client:
            def __init__(self, name):
                self.name = name
                self.threads = []
                self.closed = False
                made.append(self)

            def call(self, m):
                self.threads.append(threading.current_thread().name)
                busy['n'] += 10
                return {'pid': 5, 'reactors': [{'lcore': 0, 'busy': busy['n'],
                                                'idle': 9 * busy['n']}]}

            def close(self):
                self.closed = True
        self.patch(R.fio, 'start', lambda args, log: Proc())
        b, doc = self.bench()
        b.sampler = cpu.Sampler({'cn_a': Client('cn_a')}, {'cn_a': 'cn'}, 'cn_a', [1],
                                stat_path=self.stat_path(), factory=Client)
        bg = b.background(W.REBUILDING[0], 'x', 3)
        bg['watch'].join(5)
        mine, its = made
        self.assertIs(b.sampler.clients['cn_a'], mine)
        self.assertEqual(mine.threads, [threading.main_thread().name])  # the opening sample
        self.assertEqual(its.threads, ['perf-bg-x'])                     # the closing one
        self.assertEqual((mine.closed, its.closed), (False, True))
        self.patch(R.fio, 'finish', lambda *a: fio_res('write', 3, 3 * 4096))
        res = b.finish_bg(bg)
        self.assertEqual(len(mine.threads), 1)      # finish_bg took the watcher's sample
        self.assertEqual(res['cpu']['missing'], [])
        self.assertEqual(res['cpu']['by_proc'], {'cn_a': {0: 0.1}})

    def test_a_watcher_still_sampling_leaves_the_point_without_cpu(self):
        """finish_bg does not sample beside a watcher that is still in its closing sample after
        WATCH_JOIN_S; the point has no CPU window of fio's run, and sanity fails it."""
        self.patch(R, 'WATCH_JOIN_S', 0.05)
        self.patch(R.fio, 'start', lambda args, log: Proc())
        b, doc = self.bench()
        gate = threading.Event()
        calls = []

        def stuck():
            gate.wait(10)
            return {'t': 0.0, 'stat': {}, 'reactors': {}, 'missing': []}

        def sample():
            calls.append(1)
            return {'t': 0.0, 'stat': {}, 'reactors': {}, 'missing': []}
        b.sampler = types.SimpleNamespace(
            before=sample, sample=sample,
            fork=lambda: types.SimpleNamespace(sample=stuck, close=lambda: None),
            delta=lambda b0, a, iops, ios, host_cpus=None: {'ios': ios})
        bg = b.background(W.REBUILDING[0], 'x', 3)
        try:
            self.patch(R.fio, 'finish', lambda *a: fio_res('write', 3, 3 * 4096))
            res = b.finish_bg(bg)
            self.assertIsNone(res['cpu'])
            self.assertEqual(len(calls), 1)         # the opening sample only
            pt = {'metric': 'rebuild-rand-write-4k', 'host': 'fio', 'qd': 32,
                  'cpu': res['cpu'], 'problems': []}
            self.assertTrue(any('no CPU sample' in x for x in sanity.problems(
                {'points': [pt], 'complete': True}, [])))
        finally:
            gate.set()
            bg['watch'].join(5)

    def test_a_fork_of_a_sampler(self):
        """A fork has the same processes, roles and CPUs and new clients (the factory's);
        without a factory only a sampler of no SPDK process (the floors') forks."""
        made = []

        def factory(n):
            made.append(n)
            return 'new-' + n
        s = cpu.Sampler({'cn_a': 'old-cn_a', 'dn1': 'old-dn1'}, {'cn_a': 'cn', 'dn1': 'dn'},
                        'cn_a', [1, 3], factory=factory)
        f = s.fork()
        self.assertEqual(f.clients, {'cn_a': 'new-cn_a', 'dn1': 'new-dn1'})
        self.assertEqual((f.roles, f.primary_cn, f.host_cpus), (s.roles, 'cn_a', [1, 3]))
        self.assertEqual(s.clients, {'cn_a': 'old-cn_a', 'dn1': 'old-dn1'})
        with self.assertRaises(ValueError):
            cpu.Sampler({'cn_a': 'old'}, {'cn_a': 'cn'}, 'cn_a', [1]).fork()
        self.assertEqual(cpu.Sampler({}, {}, None, [1]).fork().clients, {})

    def test_a_stacks_sampler_forks(self):
        """A stack's sampler (stacks/common.py) makes its clients and its forks' with the
        World's client(): one per process, reads not logged."""
        from dnvperf.stacks import common
        made = []

        class W:
            def client(self, n, log_reads=True, timeout=60.0):
                made.append((n, log_reads, timeout))
                return object()
        st = object.__new__(common.Stack)
        st.roles = lambda: {'cn_a': 'cn', 'dn1': 'dn', 'dn2': 'dn'}
        st.procs = {'cn_a': types.SimpleNamespace(alive=lambda: True),
                    'dn1': types.SimpleNamespace(alive=lambda: True),
                    'dn2': types.SimpleNamespace(alive=lambda: False)}
        st.w = W()
        st.primary = 'cn_a'
        st.layout = {'fio': {'cpus': [1, 3]}}
        s = st.sampler()
        f = s.fork()
        self.assertEqual(sorted(s.clients), ['cn_a', 'dn1'])
        self.assertEqual(sorted(f.clients), ['cn_a', 'dn1'])
        self.assertFalse(set(map(id, s.clients.values())) & set(map(id, f.clients.values())))
        self.assertEqual(sorted(made), [('cn_a', False, 10.0)] * 2 + [('dn1', False, 10.0)] * 2)

    def test_the_note_after_a_snapshot(self):
        """When the 4 KiB writes after a snapshot do not reach 90 % of the overwrite rate in a
        3 s run (the lane's dnv_base), the note says how many seconds the mean has (not "first
        5 s" of a 3 s series) and that the rate was not reached."""
        rec = {'first_s_iops': 2338.7, 'first_n': 3, 'to_90_s': None, 'run_s': 3.0,
               'mean': 2338.7}
        n = R.recovery_note(rec, 'IOPS', 'the overwrite rate', 19908.36)
        self.assertEqual(n, 'first 3 s 2338.7 IOPS, mean 2338.7; seconds to 90 % of the '
                            'overwrite rate (19908.36): not reached in the 3.0 s run')
        rec.update(to_90_s=2.0, first_n=5)
        n = R.recovery_note(rec, 'MiB/s', 'the sequential overwrite rate', 1000.0,
                            lambda v: round(v / 8.0, 1))
        self.assertEqual(n, 'first 5 s 292.3 MiB/s, mean 292.3; seconds to 90 % of the '
                            'sequential overwrite rate (125.0 MiB/s)')
        self.assertIn('no rate to reach', R.recovery_note(dict(rec, to_90_s=None), 'IOPS',
                                                          'the overwrite rate', None))

    def test_copy_note(self):
        # the copy outlasted the load (the lane's stock case, both rates): no note
        self.assertEqual(R.copy_note(33.0, 140.0, 110.0, 3.5), '')
        self.assertEqual(R.copy_note(3.6, 113.6, 113.5, 3.5), '')
        # the copy was over 2 s before the load ended
        n = R.copy_note(1.5, 111.5, 113.5, 3.5)
        self.assertIn('2.0 s before the load', n)
        self.assertIn('include time after it', n)
        self.assertEqual(R.copy_note(1.0, 5.0, None, 3.0), '')


class QueuesShown(Base):
    """A connect waits until the head's hardware queues show in sysfs (stacks.common.wait_queues):
    the kernel registers a native multipath head disk, with its size, before it links
    <head>/multipath/<path> (a head read at once, as stock_forklvol's, shows none)."""

    def mq(self, sysfs, *parts, cpu_list=True):
        for q, cpus in (('0', '0-3'), ('1', '4-7')):
            d = os.path.join(sysfs, 'block', *parts, 'mq', q)
            os.makedirs(d)
            if cpu_list:
                with open(os.path.join(d, 'cpu_list'), 'w') as f:
                    f.write(cpus + '\n')

    def test_queues_shown(self):
        sysfs = os.path.join(self.d.name, 'sys')
        os.makedirs(os.path.join(sysfs, 'block', 'nvme0n1'))
        self.assertFalse(SC.queues_shown('/dev/nvme0n1', ['nvme0c0n1'], sysfs))
        self.assertFalse(SC.queues_shown('/dev/nvme0n1', [], sysfs))
        # the path's link and queues under multipath/
        self.mq(sysfs, 'nvme0n1', 'multipath', 'nvme0c0n1')
        self.assertTrue(SC.queues_shown('/dev/nvme0n1', ['nvme0c0n1'], sysfs))
        # every path the lab sees must show
        self.assertFalse(SC.queues_shown('/dev/nvme0n1', ['nvme0c0n1', 'nvme0c1n1'], sysfs))
        self.assertFalse(SC.queues_shown('/dev/nvme0n1', [], sysfs))
        # a head with queues of its own (no native multipath)
        self.mq(sysfs, 'nvme1n1')
        self.assertTrue(SC.queues_shown('/dev/nvme1n1', [], sysfs))
        # a queue without its cpu_list yet
        self.mq(sysfs, 'nvme2n1', cpu_list=False)
        self.assertFalse(SC.queues_shown('/dev/nvme2n1', [], sysfs))

    def test_wait_queues(self):
        sysfs = os.path.join(self.d.name, 'sys')
        os.makedirs(os.path.join(sysfs, 'block', 'nvme0n1'))
        head = {'dev': '/dev/nvme0n1', 'paths': [{'name': 'nvme0c0n1'}]}
        t = threading.Timer(0.3, lambda: self.mq(sysfs, 'nvme0n1', 'multipath', 'nvme0c0n1'))
        t.start()
        try:
            waited = SC.wait_queues(head, 5.0, sysfs, poll_s=0.02)
        finally:
            t.cancel()
        self.assertGreaterEqual(waited, 0.25)
        self.assertLess(waited, 2.0)
        self.assertLess(SC.wait_queues(head, 5.0, sysfs), 0.5)       # shown: no wait

    def test_wait_queues_gives_up(self):
        sysfs = os.path.join(self.d.name, 'sys')
        head = {'dev': '/dev/nvme0n1', 'paths': []}
        waited = SC.wait_queues(head, 0.3, sysfs, poll_s=0.05)
        self.assertGreaterEqual(waited, 0.3)
        self.assertLess(waited, 2.0)

    def test_the_stacks_connect(self):
        """Stack.connect: one path, the head waited for with it, then its queues;
        the wait in the stack's timings, and connect_bench puts it in the head."""
        sysfs = os.path.join(self.d.name, 'sys')
        self.mq(sysfs, 'nvme0n1', 'multipath', 'nvme0c0n1')
        self.patch(SC, 'SYSFS', sysfs)
        self.patch(R, 'SYSFS', sysfs)
        calls = []

        class KH:
            def connect(self, nqn, addr, port, extra=()):
                calls.append(('connect', nqn, addr, port, list(extra)))

            def wait_head(self, nqn, nsid, timeout=30.0, size=None, paths=None):
                calls.append(('wait_head', nqn, nsid, size, paths))
                return {'dev': '/dev/nvme0n1', 'paths': [{'name': 'nvme0c0n1'}]}

        rc = types.SimpleNamespace(tdir=self.d.name, ctx=types.SimpleNamespace(procs={}),
                                   layout={})
        st = SC.Stack(rc, types.SimpleNamespace(cfg={}))
        exp = SC.Export('n', '127.0.0.1', 4420, 1, 1 << 30, 1 << 20)
        self.assertEqual(st.connect(KH(), exp, 2), '/dev/nvme0n1')
        self.assertEqual(calls, [('connect', 'n', '127.0.0.1', 4420, ['--nr-io-queues=2']),
                                 ('wait_head', 'n', 1, 1 << 30, 1)])
        self.assertLess(st.timings['queues_wait_s'], 0.5)


class Head(Base):
    """The head's blk-mq queues of fio's CPUs (the lane: 2 queues, fio on CPUs 1 and 3)."""

    def test_cpu_lists(self):
        self.assertEqual(R.parse_cpu_list('0-3'), [0, 1, 2, 3])
        self.assertEqual(R.parse_cpu_list('0-1,4,6-7\n'), [0, 1, 4, 6, 7])
        self.assertEqual(R.parse_cpu_list(''), [])
        with self.assertRaises(ValueError):
            R.parse_cpu_list('x')
        mq = {'0': '0-3', '1': '4-7'}
        self.assertEqual(R.fio_queue_map(mq, [1, 3]), {1: '0', 3: '0'})
        self.assertEqual(R.fio_queue_map(mq, [1, 5]), {1: '0', 5: '1'})
        self.assertEqual(R.fio_queue_map({}, [1]), {1: None})

    def test_head_info_reads_the_queues(self):
        sysfs = os.path.join(self.d.name, 'sys')
        for q, cpus in (('0', '0-3'), ('1', '4-7')):
            os.makedirs(os.path.join(sysfs, 'block', 'nvme0n1', 'mq', q))
            with open(os.path.join(sysfs, 'block', 'nvme0n1', 'mq', q, 'cpu_list'), 'w') as f:
                f.write(cpus + '\n')
        os.makedirs(os.path.join(sysfs, 'block', 'nvme0n1', 'queue'))
        with open(os.path.join(sysfs, 'block', 'nvme0n1', 'queue', 'scheduler'), 'w') as f:
            f.write('[none] mq-deadline\n')
        h = R.head_info('/dev/nvme0n1', [1, 3], sysfs=sysfs)
        self.assertEqual(h['mq'], {'0': '0-3', '1': '4-7'})
        self.assertEqual(h['fio_queues'], {1: '0', 3: '0'})
        self.assertEqual(h['scheduler'], '[none] mq-deadline')
        self.assertIsNone(h['nr_requests'])
        self.assertEqual(R.parse_cpu_list('0, 1, 2, 3'), [0, 1, 2, 3])   # the lane's format
        h = R.head_info('/dev/nvme9n1', [1], sysfs=sysfs)          # no such device
        self.assertEqual((h['mq'], h['fio_queues'], h['paths']), ({}, None, {}))

    def test_a_multipath_head_has_its_paths_queues(self):
        """As on the lane (native NVMe multipath): /sys/block/nvme0n1 has no mq; its path
        nvme0c0n1 has."""
        sysfs = os.path.join(self.d.name, 'sys')
        mp = os.path.join(sysfs, 'block', 'nvme0n1', 'multipath')
        for q, cpus in (('0', '0-3'), ('1', '4-7')):
            os.makedirs(os.path.join(mp, 'nvme0c0n1', 'mq', q))
            with open(os.path.join(mp, 'nvme0c0n1', 'mq', q, 'cpu_list'), 'w') as f:
                f.write(cpus + '\n')
        os.makedirs(os.path.join(mp, 'nvme0c0n1', 'queue'))
        with open(os.path.join(mp, 'nvme0c0n1', 'queue', 'scheduler'), 'w') as f:
            f.write('[none] mq-deadline\n')
        os.makedirs(os.path.join(sysfs, 'block', 'nvme0n1', 'queue'))
        with open(os.path.join(sysfs, 'block', 'nvme0n1', 'queue', 'max_sectors_kb'), 'w') as f:
            f.write('128\n')
        h = R.head_info('/dev/nvme0n1', [1, 3], sysfs=sysfs)
        self.assertEqual(h['paths'], {'nvme0c0n1': {'0': '0-3', '1': '4-7'}})
        self.assertEqual(h['fio_queues'], {1: '0', 3: '0'})
        self.assertEqual((h['scheduler'], h['max_sectors_kb']), ('[none] mq-deadline', '128'))
        os.makedirs(os.path.join(mp, 'nvme0c1n1', 'mq', '0'))         # two paths (failover)
        with open(os.path.join(mp, 'nvme0c1n1', 'mq', '0', 'cpu_list'), 'w') as f:
            f.write('0-7\n')
        h = R.head_info('/dev/nvme0n1', [1, 3], sysfs=sysfs)
        self.assertEqual(sorted(h['paths']), ['nvme0c0n1', 'nvme0c1n1'])
        self.assertEqual((h['mq'], h['fio_queues']), ({}, None))
        # two paths (x_resync): the head has no scheduler and request count of its own; they
        # are the paths' when every path has the same, each path's in path_queue
        self.assertEqual(sorted(h['path_queue']), ['nvme0c0n1', 'nvme0c1n1'])
        self.assertIsNone(h['scheduler'])                   # the second path's is unreadable
        os.makedirs(os.path.join(mp, 'nvme0c1n1', 'queue'))
        for pth in ('nvme0c0n1', 'nvme0c1n1'):
            for attr, v in (('scheduler', '[none] mq-deadline'), ('nr_requests', '127')):
                with open(os.path.join(mp, pth, 'queue', attr), 'w') as f:
                    f.write(v + '\n')
        h = R.head_info('/dev/nvme0n1', [1, 3], sysfs=sysfs)
        self.assertEqual((h['scheduler'], h['nr_requests'], h['max_sectors_kb']),
                         ('[none] mq-deadline', '127', '128'))
        self.assertEqual(h['path_queue']['nvme0c1n1']['nr_requests'], '127')


class FioCpus(Base):
    """fio's CPUs per connection (runner.connect_bench, pick_fio_cpus; queues.py): the lane's
    head (native multipath, one path, queues 0-3 and 4-7)."""

    def sysfs(self, paths=(('nvme0c0n1', (('0', '0, 1, 2, 3'), ('1', '4, 5, 6, 7'))),)):
        sysfs = os.path.join(self.d.name, 'sys')
        mp = os.path.join(sysfs, 'block', 'nvme0n1', 'multipath')
        for pth, mq in paths:
            for q, cpus in mq:
                os.makedirs(os.path.join(mp, pth, 'mq', q))
                with open(os.path.join(mp, pth, 'mq', q, 'cpu_list'), 'w') as f:
                    f.write(cpus + '\n')
        self.patch(R, 'SYSFS', sysfs)

    def lane_rc(self, numbers='discard', topology=None, case='dnv_base'):
        rc = self.rc()
        rc.layout = L.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))
        rc.layout['numbers'] = numbers
        rc.fio_cpus = L.cpus_of(rc.layout, 'fio')
        rc.case = M.BY_NAME[case]
        rc.run = types.SimpleNamespace(
            matrix='lane', topology=lambda: dict(topology or {}),
            expected=lambda case: M.expected_rows(case, 'lane', (1, 2)))
        return rc

    def stack(self, rc, with_host=False):
        calls = []
        st = types.SimpleNamespace(
            layout=rc.layout, procs={}, with_host=with_host, sampled=[],
            kernel_host=lambda: 'kh', dn_disks=lambda: ({}, []),
            connect=lambda kh, exp, k: calls.append(k) or '/dev/nvme0n1')
        st.sampler = lambda host_cpus: st.sampled.append(list(host_cpus)) or \
            cpu.Sampler({}, {}, None, host_cpus, stat_path=self.stat_path())
        st.calls = calls
        return st

    def exp(self):
        return types.SimpleNamespace(size=GiB, cluster=MiB, addr='127.0.0.1', port=4420,
                                     nqn='n', nsid=1)

    def doc(self):
        return {'points': [], 'na': [], 'problems': [], 'timings': {}}

    def test_the_connects_queue_wait_in_the_head(self):
        self.sysfs()
        rc = self.lane_rc()
        st, doc = self.stack(rc), self.doc()
        st.timings = {'queues_wait_s': 0.12}
        R.connect_bench(rc, doc, st, self.exp())
        self.assertEqual(doc['head']['queues_wait_s'], 0.12)
        st, doc = self.stack(rc), self.doc()                 # a stack without timings
        R.connect_bench(rc, doc, st, self.exp())
        self.assertNotIn('queues_wait_s', doc['head'])

    def test_the_lanes_connection(self):
        """Two queues asked for (len(fio.cpus)); fio on 3 and 7, one per queue, in the Bench,
        its sampler and the head (1 is the CN core sweep's); the layout's CPUs' queues kept
        beside."""
        self.sysfs()
        rc = self.lane_rc()
        st, doc = self.stack(rc), self.doc()
        b = R.connect_bench(rc, doc, st, self.exp())
        self.assertEqual(st.calls, [2])
        self.assertEqual(b.fio_cpus, [3, 7])
        self.assertEqual(st.sampled, [[3, 7]])
        self.assertEqual(b.sampler.host_cpus, [3, 7])
        h = doc['head']
        self.assertEqual(h['fio']['cpus'], [3, 7])
        self.assertEqual([x['rule'] for x in h['fio']['slots']], [4, 1])
        self.assertEqual(h['fio_queues'], {3: '0', 7: '1'})
        self.assertEqual(h['layout_fio_queues'], {1: '0', 3: '0'})
        self.assertEqual(doc['problems'], [])
        json.dumps(doc, default=str)                       # samples.json takes it

    def test_the_extended_cases_connections(self):
        """_up_and_connect (x_cores, x_failover, x_resync): the head under doc["heads"]."""
        self.sysfs()
        rc = self.lane_rc()
        st, doc = self.stack(rc), self.doc()
        st.sub = 'cores2'
        st.up = lambda: self.exp()
        b = R._up_and_connect(rc, doc, st)
        self.assertEqual(b.fio_cpus, [3, 7])
        self.assertEqual(doc['heads']['cores2']['fio']['cpus'], [3, 7])
        self.assertNotIn('head', doc)

    def test_the_run_layouts_processes_and_the_stacks(self):
        """x_cores: the choice counts the processes of the run's layout and of the stack's
        sub-layout. The AWS template's sweep has no cores of its own (CN A's): at 1 core CN A's
        sub-layout does not hold 1, which the run's layout (CN A on 0 and 1) gives CN A; a
        sub-layout whose CN runs on 3 makes 3 a CN's."""
        self.sysfs()
        rc = self.lane_rc()
        rc.layout['processes']['cn_a']['cores'] = [0, 1]
        del rc.layout['cn_core_sweep']['cores']
        st, doc = self.stack(rc), self.doc()
        st.layout = L.with_cn_cores(rc.layout, 'cn_a', [0])
        b = R.connect_bench(rc, doc, st, self.exp(), 'cores1')
        self.assertEqual(b.fio_cpus, [3, 7])
        rc = self.lane_rc()
        st, doc = self.stack(rc), self.doc()
        st.layout = L.with_cn_cores(rc.layout, 'cn_a', [0, 3])
        b = R.connect_bench(rc, doc, st, self.exp(), 'cores2')
        self.assertEqual(b.fio_cpus, [7, 3])
        self.assertIn('the layout\'s CPU 3 is a CN\'s or a DN\'s (cn_a)', doc['problems'][0])

    def test_paths_with_the_same_groups(self):
        """x_failover: two paths with the lane's groups each."""
        lane = (('0', '0-3'), ('1', '4-7'))
        self.sysfs((('nvme0c0n1', lane), ('nvme0c1n1', lane)))
        rc = self.lane_rc()
        st, doc = self.stack(rc), self.doc()
        b = R.connect_bench(rc, doc, st, self.exp(), 'x_failover')
        self.assertEqual(b.fio_cpus, [3, 7])
        h = doc['heads']['x_failover']
        self.assertEqual(h['fio']['numbering'], 'nvme0c0n1')
        self.assertEqual(h['layout_fio_queues'], {1: '0', 3: '0'})
        self.assertEqual(h['fio_queues'], {3: '0', 7: '1'})

    def test_a_shared_queue_on_a_discarded_layout(self):
        """The host process running: fio stays on 3 and 1, both on queue 0: the case runs on
        and fails on the problem (named once for several connections)."""
        self.sysfs()
        rc = self.lane_rc()
        st, doc = self.stack(rc, with_host=True), self.doc()
        b = R.connect_bench(rc, doc, st, self.exp())
        R.connect_bench(rc, doc, st, self.exp(), 'cores2')
        self.assertEqual(b.fio_cpus, [3, 1])
        self.assertEqual(len(doc['problems']), 1)
        self.assertIn('fio CPUs: fio\'s CPUs 1,3 share hardware queues', doc['problems'][0])
        self.assertTrue(any('fio CPUs' in x for x in sanity.problems(
            dict(doc, complete=True), [])))

    def test_a_shared_queue_on_a_reported_layout_is_refused(self):
        """No Bench, no point: every row of the case not recorded yet says it was refused,
        and the case stops with the problem (the queue groups, what the owner can change); by
        physical core on the lane's topology neither 1 (CPU 0's core) nor 3 (CN B's) nor any CPU
        of queue 1 (the DNs' cores) may be taken."""
        self.sysfs()
        rc = self.lane_rc('report', topology=queues.topology(L.parse_lscpu(LANE_LSCPU)))
        st, doc = self.stack(rc), self.doc()
        doc['points'].append({'metric': 'bring-up', 'host': '-', 'qd': None, 'variant': ''})
        self.patch(R.extended, 'needs', lambda x, stack: None)
        with self.assertRaises(R.QueueRefusal) as cm:
            R.connect_bench(rc, doc, st, self.exp())
        self.assertIn('queue 0: 0-3; queue 1: 4-7', str(cm.exception))
        self.assertIn('option (a)', str(cm.exception))
        self.assertEqual(st.sampled, [])
        self.assertTrue(doc['head']['fio']['refused'])
        self.assertEqual(doc['head']['fio']['unit'], 'physical core')
        rows = M.expected_rows(rc.case, 'lane', (1, 2))
        self.assertEqual(len(doc['na']), len(rows) - 1)        # all but the bring-up
        self.assertEqual({x['reason'] for x in doc['na']}, {R.refused_text('share')})
        self.assertIn('would share a hardware queue', R.refused_text('share'))

    def test_the_full_checks_on_a_discarded_layout(self):
        """Which checks run is the layout's "checks", not its numbers: the lane's layout with
        checks "full" (as the rehearsal makes them, its numbers discarded) is refused as a
        reported layout is: by physical core, the topology asked for; and with checks "lane"
        left to the default it runs on the CPUs as the lane does."""
        self.sysfs()
        rc = self.lane_rc('discard', topology=queues.topology(L.parse_lscpu(LANE_LSCPU)))
        rc.layout['checks'] = 'full'
        asked = []
        topo = rc.run.topology
        rc.run.topology = lambda: asked.append(1) or topo()
        st, doc = self.stack(rc), self.doc()
        self.patch(R.extended, 'needs', lambda x, stack: None)
        with self.assertRaises(R.QueueRefusal):
            R.connect_bench(rc, doc, st, self.exp())
        self.assertEqual(asked, [1])
        self.assertTrue(doc['head']['fio']['refused'])
        self.assertEqual(doc['head']['fio']['unit'], 'physical core')
        self.assertIn('under the full checks', R.refused_text('share'))
        rc = self.lane_rc('discard')
        doc = self.doc()
        b = R.connect_bench(rc, doc, self.stack(rc), self.exp())
        self.assertEqual((b.fio_cpus, doc['head']['fio']['refused']), ([3, 7], False))

    def test_a_refusal_keeps_the_rows_own_reasons(self):
        """A refused case's rows the stack cannot give, or the build lacks, keep their own
        reason; the others say what the refusal was (here: the queue groups not read)."""
        rc = self.lane_rc('report', case='stock')
        st, doc = self.stack(rc), self.doc()
        with self.assertRaises(R.QueueRefusal):
            R.pick_fio_cpus(rc, doc, st, {'dev': 'nvme0n1', 'mq': {}})
        why = {(x['metric'], x['variant']): x['reason'] for x in doc['na']}
        self.assertEqual(why[('failover-takeover', '')], M.cannot_reason(rc.case,
                                                                         'failover-takeover'))
        self.assertEqual(why[('rand-read-4k', '')], R.refused_text('groups'))
        self.assertIn('may share a hardware queue', why[('rand-read-4k', '')])
        rc = self.lane_rc('report')
        doc = self.doc()
        self.patch(R.extended, 'needs', lambda x, stack: 'n/a: needs M7' if x == 'snapshot'
                   else None)
        with self.assertRaises(R.QueueRefusal):
            R.pick_fio_cpus(rc, doc, self.stack(rc), {'dev': 'nvme0n1', 'mq': {}})
        why = {(x['metric'], x['variant']): x['reason'] for x in doc['na']}
        self.assertEqual(why[('snapshot-pause', '')], 'n/a: needs M7')
        self.assertEqual(why[('degraded-rand-read-4k', '')], R.refused_text('groups'))

    def test_a_runs_first_refusal_stops_its_later_cases(self):
        """A refusal is the machine's and the layout's, so every later case that
        connects the kernel host would be refused too; on the AWS box each would still do its
        bring-up, and raw its device floors (a whole drive's preconditioning), before its
        refusal. The run keeps its first refusal; a later case brings nothing up, every row its
        own reason or the refusal's, and fails at once; x_unclean (no kernel host) still runs."""
        self.sysfs()
        rc = self.lane_rc('report', topology=queues.topology(L.parse_lscpu(LANE_LSCPU)))
        rc.run.refused = None
        self.patch(R.extended, 'needs', lambda x, stack: None)
        with self.assertRaises(R.QueueRefusal):
            R.connect_bench(rc, self.doc(), self.stack(rc), self.exp())
        first = rc.run.refused
        self.assertEqual((first['case'], first['kind']), ('dnv_base', 'share'))
        with self.assertRaises(R.QueueRefusal):                # a second refusal: the first kept
            R.pick_fio_cpus(rc, self.doc(), self.stack(rc), {'dev': 'nvme0n1', 'mq': {}})
        self.assertIs(rc.run.refused, first)
        # the run's later cases
        lay = L.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))
        run = R.Run(lay, 'lane.json', 'lane')
        run.run_dir = self.d.name
        run.refused = first

        def never(rc_, doc_):
            raise AssertionError('a later case brought its stack up')
        for name in ('run_standard', 'run_cores', 'run_failover', 'run_resync'):
            self.patch(R, name, never)
        for case in ('raw', 'stock', 'x_cores_dnv', 'x_failover', 'x_resync'):
            tdir = os.path.join(self.d.name, case)
            os.makedirs(tdir)
            with self.assertRaises(R.QueueRefusal) as cm:
                R.run_case(types.SimpleNamespace(tdir=tdir), M.BY_NAME[case], run)
            self.assertIn('case dnv_base of this run was refused', str(cm.exception))
            with open(os.path.join(tdir, 'samples.json')) as f:
                doc = json.load(f)
            self.assertEqual(doc['refused_after']['case'], 'dnv_base')
            rows = M.expected_rows(M.BY_NAME[case], 'lane', (1, 2))
            self.assertEqual(len(doc['na']), len(rows))
            self.assertEqual(doc['points'], [])
            why = {(x['metric'], x['host'], x['variant']): x['reason'] for x in doc['na']}
            self.assertTrue(any('at case dnv_base of this run' in x for x in why.values()))
            if case == 'stock':
                self.assertEqual(why[('failover-takeover', '-', '')],
                                 M.cannot_reason(M.BY_NAME['stock'], 'failover-takeover'))

        class Ran(Exception):
            pass

        def unclean(rc_, doc_):
            raise Ran()
        self.patch(R, 'run_unclean', unclean)
        tdir = os.path.join(self.d.name, 'x_unclean')
        os.makedirs(tdir)
        with self.assertRaises(Ran):
            R.run_case(types.SimpleNamespace(tdir=tdir), M.BY_NAME['x_unclean'], run)

    def test_a_reported_layout_without_its_topology(self):
        """lscpu not read on a layout whose numbers are reported: refused, though the choice
        by CPU has no problem (fio could be on a sibling thread of a CN's or a DN's core)."""
        self.sysfs()
        rc = self.lane_rc('report')
        rc.layout['processes']['host']['cores'] = [3]
        st, doc = self.stack(rc), self.doc()
        self.patch(R.extended, 'needs', lambda x, stack: None)
        with self.assertRaises(R.QueueRefusal) as cm:
            R.connect_bench(rc, doc, st, self.exp())
        self.assertIn('topology (lscpu) was not read', str(cm.exception))
        self.assertEqual(doc['head']['fio']['kind'], 'topology')
        self.assertEqual(doc['head']['fio']['cpus'], [3, 7])
        self.assertEqual({x['reason'] for x in doc['na']}, {R.refused_text('topology')})
        # on a layout whose numbers are discarded no topology is asked for
        rc = self.lane_rc()
        rc.run.topology = None
        doc = self.doc()
        b = R.connect_bench(rc, doc, self.stack(rc), self.exp())
        self.assertEqual((b.fio_cpus, doc['problems']), ([3, 7], []))

    def test_the_host_process(self):
        self.assertFalse(R.host_runs(types.SimpleNamespace(procs={})))
        self.assertTrue(R.host_runs(types.SimpleNamespace(with_host=True, procs={})))
        alive = types.SimpleNamespace(alive=lambda: True)
        self.assertTrue(R.host_runs(types.SimpleNamespace(procs={'host': alive})))

    def test_fio_runs_on_the_chosen_cpus(self):
        """Every fio run of the Bench (a point, a fill, a load across an event, the verify) and
        its points' records use the connection's CPUs, not the layout's: a point the first of
        them, one per job (QD 128: 4 jobs on both of the lane's; QD 32 and the fill: one job,
        on the first), and the figures of fio's CPUs are those CPUs'."""
        b, doc = self.bench(FakeStack({'write_bytes': 1 << 40, 'read_bytes': 1 << 40}),
                            fio_cpus=[3, 7])
        self.assertEqual(b.stack.sampled, [[3, 7]])
        seen = []

        def run(args, out, *a, **k):
            seen.append([x for x in args if x.startswith('--cpus_allowed=')])
            n = 64 * MiB
            r = fio_res('write', n // 131072, n)
            r['read']['io_bytes'] = n
            return r
        self.patch(R.fio, 'run', run)
        self.patch(R.fio, 'start', lambda args, log: seen.append(
            [x for x in args if x.startswith('--cpus_allowed=')]) or Proc())
        self.patch(R.fio, 'finish', lambda *a: fio_res('write', 1000, 1000 * 4096))
        pt = b.fio_point([x for x in W.RANDOM if x.qd == 128][0], 1)
        self.assertEqual((pt['fio_cpus'], pt['cpu']['host_cpus']), ([3, 7], [3, 7]))
        pt = b.fio_point([x for x in W.RANDOM if x.qd == 32][0], 1)
        self.assertEqual((pt['fio_cpus'], pt['cpu']['host_cpus']), ([3], [3]))
        b.sized_write((0, 64 * MiB))
        bg = b.background(W.REBUILDING[0], 'x', 3)
        bg['watch'].join(5)
        self.assertEqual(b.finish_bg(bg)['cpu']['host_cpus'], [3])
        R.verify(b.rc, doc, b)
        self.assertEqual(seen, [['--cpus_allowed=3,7'], ['--cpus_allowed=3'],
                                ['--cpus_allowed=3'], ['--cpus_allowed=3'],
                                ['--cpus_allowed=3,7'], ['--cpus_allowed=3,7']])

    def test_a_spdk_point_has_no_figures_of_fios_cpus(self):
        """spdk_nvme_perf runs on 7, one of the CPUs picked for fio on the lane: its points
        carry no figures of fio's CPUs (fio does not run then), the box's figures stay."""
        b, doc = self.bench(FakeStack({'write_bytes': 1 << 40, 'read_bytes': 1 << 40}),
                            fio_cpus=[3, 7])
        self.patch(R.nvmeperf, 'start', lambda args, out: Proc())
        self.patch(R.nvmeperf, 'finish', lambda *a: {
            'iops': 1000.0, 'mib_s': 1 << 20, 'rc': 0, 'p50_us': 1.0, 'p99_us': 2.0,
            'p999_us': 3.0})
        self.patch(R.nvmeperf, 'result_problems', lambda res, rc: [])
        self.patch(R, 'NVP_START_S', 0.0)
        pt = b.spdk_point([x for x in W.SPDK_RANDOM if x.qd == 32][0], 1)
        c = pt['cpu']
        self.assertEqual((c['host_cpus'], c['host_share'], c['host_busy_s'],
                          c['host_us_per_io'], c['host_bound']), ([], None, None, None, False))
        self.assertIsNotNone(c['box_busy_s'])
        self.assertNotIn('fio_cpus', pt)

    def test_a_stacks_sampler_takes_the_chosen_cpus(self):
        from dnvperf.stacks import common
        st = object.__new__(common.Stack)
        st.roles = lambda: {}
        st.procs = {}
        st.w = None
        st.primary = None
        st.layout = {'fio': {'cpus': [1, 3]}}
        self.assertEqual(st.sampler([1, 7]).host_cpus, [1, 7])
        self.assertEqual(st.sampler().host_cpus, [1, 3])


class Unclean(Base):

    def test_a_load_without_its_recovery_line(self):
        """The dirty load's row owes one "Performing recovery" line."""
        from dnvperf.stacks import dnv as D
        self.assertEqual(D.RECOVERY_LINE, 'Performing recovery on blobstore')
        rec = {'n': 0}

        class Fake:
            def __init__(self, rc, case):
                self.w = None

            def start_only(self):
                return None

            def unclean_load(self, ratio, data_mib):
                rec['n'] += 1
                return {'load_s': 0.5, 'md_pages': 10, 'us_per_page': 1.0, 'takeover_s': 2.0,
                        'recovery_lines': 0 if ratio == 25 else 1,
                        'problems': ['ratio 100: the stack\'s'] if ratio == 100 else []}

            def dn_disks(self):
                rec.setdefault('checked', []).append(rec['n'])
                return {'dn1': {'on': 'dk'}}, []

            def down(self):
                return []

            def close_world(self, passed):
                return []
        self.patch(D, 'DnvStack', Fake)
        rc = self.rc()
        rc.sizes['slice_gib_unclean'] = 2
        rc.case = M.BY_NAME['x_unclean']
        doc = {'points': [], 'na': [], 'timings': {}, 'leftovers': [], 'problems': []}
        R.run_unclean(rc, doc)
        probs = {p['variant']: p['problems'] for p in doc['points']
                 if p['metric'] == 'unclean-load'}
        self.assertEqual(probs['ratio 10'], [])
        self.assertIn('expected 1', probs['ratio 25'][0])
        # the stack's checks (the batched scan, the metadata pages) are the row's problems
        # too
        self.assertEqual(probs['ratio 100'], ['ratio 100: the stack\'s'])
        # the DNs' disks checked once, after the first pool made their stores
        self.assertEqual(rec['checked'], [1])
        self.assertEqual(doc['dn_disks'], {'dn1': {'on': 'dk'}})


class StaleRead(Base):
    """x_stale_read (the hazard case): block B, its rows, and the case's sequence against a
    stand-in stack: the start with the kernel host and no pool, then per part its pool, the
    DNs' disks after the first, its soundness, the part and its row, the kernel host on the new
    primary and the verify, the host off and the pool deleted; the teardown."""

    def test_block_b(self):
        """The first block of the volume's middle cluster: past the verify region, not the
        volume's first or last cluster."""
        self.assertEqual(R.stale_read_lba(GiB, MiB, 64 * MiB), 131072)
        self.assertEqual(R.stale_read_lba(GiB, 4 * MiB, 64 * MiB), 131072)
        self.assertEqual(R.stale_read_lba(3 * GiB, 4 * MiB, 64 * MiB), 1536 * 256)
        lba = R.stale_read_lba(GiB + 3 * MiB, 2 * MiB, 64 * MiB)
        self.assertEqual(lba * 4096 % (2 * MiB), 0)
        self.assertGreaterEqual(lba * 4096, 64 * MiB)
        with self.assertRaises(ValueError):
            R.stale_read_lba(64 * MiB, MiB, 64 * MiB)
        with self.assertRaises(ValueError):
            R.stale_read_lba(2 * MiB, MiB, 0)

    def rec(self, part, problems=(), violations=0):
        return {'part': part, 'new': 'cn_b', 'holds': not problems, 'problems': list(problems),
                'violations': violations, 'lease': 'waited',
                'times': {'optimized': 18.8, 'write_done': 19.0, 'last_zeros': 15.81}}

    def test_a_parts_row(self):
        pt = R.stale_read_point('1', self.rec('1'))
        self.assertEqual({k: pt[k] for k in ('metric', 'host', 'qd', 'variant', 'rep',
                                             'seconds', 'cpu', 'problems')},
                         {'metric': 'stale-read', 'host': '-', 'qd': None, 'variant': 'part 1',
                          'rep': 1, 'seconds': 19.0, 'cpu': None, 'problems': []})
        self.assertEqual(pt['note'], 'holds; stale reads 0; optimized 18.800, write done '
                                     '19.000, old primary\'s last zeros 15.810 s after the '
                                     'fault; lease waited')
        self.assertEqual(pt['stale_read']['part'], '1')
        self.assertIn(M.Row('stale-read', '-', None, 'part 1'),
                      M.expected_rows(M.BY_NAME['x_stale_read'], 'failover'))
        pt = R.stale_read_point('1n', self.rec('1n', ['no violation'], 0))
        self.assertEqual(pt['problems'], ['no violation'])
        self.assertTrue(pt['note'].startswith('does not hold; stale reads 0 (part 1n: they '
                                              'must show)'), pt['note'])
        # a part that does not hold fails the case
        doc = {'points': [pt], 'complete': True}
        self.assertIn('stale-read qdNone part 1n: no violation', sanity.problems(doc, []))
        # the kit's check of the new primary's dirty loads: its problems are the row's too,
        # beside the part's verdict
        rec = dict(self.rec('3'), loads=[{'recovery_qd': 0}], load_problems=['part 3: serial'])
        pt = R.stale_read_point('3', rec)
        self.assertEqual(pt['problems'], ['part 3: serial'])
        self.assertTrue(pt['note'].startswith('holds; stale reads 0;'), pt['note'])
        self.assertTrue(pt['note'].endswith('; lease waited; dirty loads 1 (the check of '
                                            'the loads fails)'), pt['note'])
        rec = dict(self.rec('1'), loads=[{'recovery_qd': 16}], load_problems=[])
        self.assertTrue(R.stale_read_point('1', rec)['note'].endswith('; dirty loads 1, '
                                                                      'batched'))
        rec = dict(self.rec('2'), loads=[], load_problems=[])
        self.assertTrue(R.stale_read_point('2', rec)['note'].endswith('; lease waited; dirty '
                                                                      'loads 0'))

    def test_the_sequence(self):
        from dnvperf.stacks import dnv as D
        calls = []
        test = self

        class Fake:
            def __init__(self, rc, case):
                self.w = None
                self.parts = []

            def start_host(self):
                calls.append(('start_host',))
                self.start_info = {'start': 'x'}

            def part_pool(self, part):
                calls.append(('part_pool', part))

            def dn_disks(self):
                calls.append(('dn_disks',))
                return {'dn1': {'on': 'dk'}}, []

            def store_ok(self):
                return ['a leg out'] if self.parts == ['1'] else []

            def stale_read(self, part, lba, extra):
                calls.append(('stale_read', part, lba, list(extra)))
                self.parts.append(part)
                return test.rec(part, ['bad'] if part == '2' else [])

            def export_at(self, name):
                calls.append(('export_at', name))
                return 'EXP'

            def part_done(self):
                calls.append(('part_done',))

            def down(self):
                calls.append(('down',))
                return []

            def close_world(self, passed):
                return []
        self.patch(D, 'DnvStack', Fake)
        self.patch(R, 'connect_bench', lambda rc_, doc_, st, exp, key=None: calls.append(
            ('connect_bench', exp, key)) or 'B')
        self.patch(R, 'verify', lambda rc_, doc_, b, label=None: calls.append(
            ('verify', b, label)))
        rc = self.rc()
        rc.case = M.BY_NAME['x_stale_read']
        rc.fio_cpus = [0]
        doc = {'points': [], 'na': [], 'timings': {}, 'leftovers': [], 'problems': [],
               'up_problems': [], 'extended': {}}
        R.run_stale_read(rc, doc)
        names = [c[0] for c in calls]
        self.assertEqual(names[0], 'start_host')
        one = ['part_pool', 'stale_read', 'export_at', 'connect_bench', 'verify', 'part_done']
        self.assertEqual(names[1:], one[:1] + ['dn_disks'] + one[1:] + one * 3 + ['down'])
        self.assertEqual([c[1] for c in calls if c[0] == 'part_pool'], ['1', '1n', '2', '3'])
        self.assertEqual(calls[3], ('stale_read', '1', 131072, ['--nr-io-queues=1']))
        self.assertEqual(calls[4:7], [('export_at', 'cn_b'), ('connect_bench', 'EXP', 'part1'),
                                      ('verify', 'B', 'part1')])
        self.assertEqual([(p['variant'], p['problems']) for p in doc['points']
                          if p['metric'] == 'stale-read'],
                         [('part 1', []), ('part 1n', []), ('part 2', ['bad']), ('part 3', [])])
        self.assertEqual([p['metric'] for p in doc['points']][-2:], ['bring-up', 'teardown'])
        self.assertEqual(doc['up_problems'], ['part 1n: a leg out'])
        self.assertEqual(doc['dn_disks'], {'dn1': {'on': 'dk'}})
        self.assertEqual(doc['extended']['stale_read'], {'lba': 131072,
                                                         'parts': ['1', '1n', '2', '3']})
        self.assertIn('teardown_s', doc['timings'])

    def test_the_case_runs_its_own_sequence(self):
        """run_case sends x_stale_read to run_stale_read; after a run's refusal it is refused
        too (it connects the kernel host)."""
        lay = L.load(os.path.join(PERF_DIR, 'layouts', 'tiny-2cpu.json'))
        run = R.Run(lay, 'tiny-2cpu.json', 'failover')
        run.run_dir = self.d.name
        run.refused = None
        self.patch(R.Run, 'resolve', lambda self_, **kw: self_.layout)

        class Ran(Exception):
            pass

        def stale(rc_, doc_):
            raise Ran()
        self.patch(R, 'run_stale_read', stale)
        self.patch(R, 'skip_reason', lambda rc_: None)
        tdir = os.path.join(self.d.name, 'x_stale_read')
        os.makedirs(tdir)
        with self.assertRaises(Ran):
            R.run_case(types.SimpleNamespace(tdir=tdir), M.BY_NAME['x_stale_read'], run)
        run.refused = {'case': 'x_failover', 'kind': 'share', 'problem': 'p'}
        with self.assertRaises(R.QueueRefusal):
            R.run_case(types.SimpleNamespace(tdir=tdir), M.BY_NAME['x_stale_read'], run)


class Failover(Base):

    def test_the_writers_leave_a_fresh_cluster_for_each_takeover(self):
        """After a handover (a clean load), a QD 1 writer over a volume whose clusters are all
        allocated writes no metadata, so the takeover's new primary would load the store clean
        (0 "Performing recovery" lines, the check wants one): the writers keep to the first
        half; each takeover gets a cluster of the second half nobody wrote."""
        span, fresh = R.failover_spans(GiB, MiB, 1)
        self.assertEqual(span, (0, GiB // 2))
        self.assertEqual(fresh, [(GiB // 2, MiB)])
        span, fresh = R.failover_spans(GiB, 4 * MiB, 3)
        self.assertEqual(len({f[0] for f in fresh}), 3)
        for off, ln in fresh:
            self.assertEqual(ln, 4 * MiB)
            self.assertEqual(off % (4 * MiB), 0)
            self.assertGreaterEqual(off, span[0] + span[1])
            self.assertLessEqual(off + ln, GiB)
        with self.assertRaises(ValueError):
            R.failover_spans(MiB, MiB, 1)

    def test_each_takeover_follows_a_fresh_cluster_write(self):
        from dnvperf.stacks import dnv as D
        calls = []

        class FakeBench:
            volume, cluster = GiB, MiB

            def sized_write(self, span, rep=1, what='prefill'):
                calls.append(('sized_write', tuple(span), what))

            def background(self, p, name, runtime_s, span=None, lat=False, iops=False):
                calls.append(('background', p.metric, tuple(span) if span else None))
                return {'prefix': name, 'out': os.path.join(rc.tdir, name)}

            def finish_bg(self, bg):
                res = fio_res(ios=10, nbytes=40960)
                res['cpu'] = {}
                return res

            def record(self, p, res, rep, cpu_, problems, **kw):
                calls.append(('record', p.metric, list(problems)))

        class Fake:
            def __init__(self, rc, case, both_paths=False):
                self.w = None

            def failover(self, kind):
                calls.append(('failover', kind))
                return {'problems': []}

            def down(self):
                return []

            def close_world(self, passed):
                return []
        rc = self.rc(timing={'ramp_s': 0, 'runtime_s': 1, 'reps': 1, 'reps_variants': 1})
        rc.case = M.BY_NAME['x_failover']
        self.patch(D, 'DnvStack', Fake)
        self.patch(R, '_up_and_connect', lambda rc_, doc_, st: FakeBench())
        self.patch(R, 'time', types.SimpleNamespace(sleep=lambda s: None,
                                                    monotonic=R.time.monotonic))
        self.patch(R.fio, 'read_logs', lambda prefix, kind: [])
        self.patch(R.fio, 'longest_latency_ms', lambda logs: (12.0, 0.0))
        self.patch(R, 'verify', lambda rc_, doc_, b, label=None: calls.append(('verify',)))
        doc = {'points': [], 'na': [], 'timings': {}, 'leftovers': [], 'problems': []}
        R.run_failover(rc, doc)
        kinds = [c[0] for c in calls]
        self.assertEqual(kinds[-1], 'verify')
        self.assertEqual(kinds.count('verify'), 1)
        t = calls.index(('failover', 'takeover'))
        before = [c for c in calls[:t] if c[0] in ('sized_write', 'failover')]
        self.assertEqual(before[-1], ('sized_write', (GiB // 2, MiB), 'takeover-dirty'))
        self.assertEqual(kinds.count('sized_write'), 1)
        for c in calls:
            if c[0] == 'background':
                self.assertEqual(c[2], (0, GiB // 2))


class ExtendedChecks(Base):
    """x_failover, x_resync and x_cores_* make the bring-up's sound check and the verify pass
    that perf/README.md ("Running it") gives every case: a case that connected the kernel host
    owes a verify pass."""

    def test_an_extended_stack_is_checked_sound_after_its_bring_up(self):
        exp = object()
        st = types.SimpleNamespace(up=lambda: exp, store_ok=lambda: ['raid pr0 state offline'],
                                   sub='cores2', start_info=None,
                                   dn_disks=lambda: ({'dn1': {'on': 'dk'}}, []))
        got = []
        self.patch(R, 'connect_bench', lambda rc_, doc_, stack, e, key=None: got.append(
            (e, key)) or 'bench')
        doc = {'timings': {}}
        rc = self.rc()
        self.assertEqual(R._up_and_connect(rc, doc, st), 'bench')
        self.assertEqual(got, [(exp, 'cores2')])
        self.assertEqual(doc['up_problems'], ['cores2: raid pr0 state offline'])
        self.assertEqual(doc['dn_disks'], {'cores2/dn1': {'on': 'dk'}})
        self.assertIn('bring_up_s', doc['timings'])
        st.sub, st.store_ok = None, lambda: []
        doc = {'timings': {}}
        R._up_and_connect(rc, doc, st)
        self.assertEqual(doc['up_problems'], [])
        self.assertEqual(got[-1], (exp, 'dnv_base'))
        self.assertIn('bring-up: cores2: raid pr0 state offline', sanity.problems(
            {'points': [], 'up_problems': ['cores2: raid pr0 state offline'],
             'complete': True}, []))

    def test_a_verify_per_stack_folds_into_one(self):
        b, doc = self.bench()
        rc = b.rc
        n = 64 * MiB
        bad = {'cores2': True}

        def run(args, out, *a, **k):
            if '--verify_only' in args:
                if bad.get(args_label(out)):
                    return fio_res('read', 0, 0, iops=0.0)
                r = fio_res('read', n // 131072, n)
                return r
            r = fio_res('write', n // 131072, n)
            r['read']['io_bytes'] = n
            return r

        def args_label(out):
            return 'cores2' if 'cores2' in os.path.basename(out) else 'cores1'
        self.patch(R.fio, 'run', run)
        R.verify(rc, doc, b, label='cores1')
        self.assertTrue(doc['verify']['ok'], doc['verify'])
        R.verify(rc, doc, b, label='cores2')
        v = doc['verify']
        self.assertFalse(v['ok'])
        self.assertEqual(sorted(v['per']), ['cores1', 'cores2'])
        self.assertTrue(v['per']['cores1']['ok'])
        self.assertTrue(v['problems'] and all(x.startswith('cores2: verify-only')
                                              for x in v['problems']), v)
        self.assertTrue(any(x.startswith('verify: ') for x in sanity.problems(
            {'points': [], 'verify': v, 'complete': True}, [])))

    def test_the_core_sweep_verifies_each_stack(self):
        from dnvperf import stacks
        calls = []

        class FakeBench:
            volume, cluster = GiB, MiB

            def sized_write(self, span, rep=1, what='prefill'):
                calls.append(('sized_write',))

            def fio_point(self, p, rep, variant=''):
                calls.append(('point', variant))

        class Fake:
            def __init__(self, sub):
                self.sub = sub

            def down(self):
                calls.append(('down', self.sub))
                return []

            def close_world(self, passed):
                return []
        rc = self.rc()
        rc.case = M.BY_NAME['x_cores_dnv']
        rc.layout = L.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))
        self.patch(stacks, 'make', lambda rc_, case, layout=None, sub=None: Fake(sub))
        self.patch(R, '_up_and_connect', lambda rc_, doc_, st: FakeBench())
        self.patch(R, 'verify', lambda rc_, doc_, b, label=None: calls.append(('verify', label)))
        doc = {'points': [], 'na': [], 'timings': {}, 'leftovers': [], 'problems': []}
        R.run_cores(rc, doc)
        self.assertEqual([c for c in calls if c[0] in ('verify', 'down')],
                         [('verify', 'cores1'), ('down', 'cores1'),
                          ('verify', 'cores2'), ('down', 'cores2')])

    def test_a_connected_case_owes_its_verify_pass(self):
        pt = {'metric': 'bring-up', 'host': '-', 'qd': None, 'variant': '', 'cpu': None}
        for key in ('head', 'heads'):
            d = {'points': [pt], key: {'dev': 'nvme0n1'}, 'complete': True, 'verify': None}
            self.assertIn('verify: no verify pass, though the case connected the kernel host',
                          sanity.problems(d, []))
        # x_unclean connects no host: no verify owed
        self.assertEqual(sanity.problems({'points': [pt], 'complete': True, 'verify': None},
                                         []), [])


# LBA formats (nvme id-ns -o json) of a drive of 512-byte blocks only (the AWS drives), and of
# one that also offers 4096-byte blocks
ONLY512 = {'nlbaf': 0, 'flbas': 0, 'lbafs': [{'ds': 9, 'ms': 0}]}
BOTH = {'nlbaf': 1, 'flbas': 0, 'lbafs': [{'ds': 9, 'ms': 0}, {'ds': 12, 'ms': 0}]}


class Resolve(Base):
    """aws-stage-a's DN disks and its unclean drive are under dnv_blk4k (the AWS drives have
    512-byte blocks): the fixtures below are drives of 512-byte formats; plain() is the same
    layout without the option, for the cases of a 4096-byte drive."""

    def setUp(self):
        Base.setUp(self)
        # no test reads the build host's IOMMU groups (a test passes read_group to read some)
        self.patch(L, 'read_iommu_group', lambda bdf, sysfs='/sys': None)

    def layout(self):
        lay = L.load(os.path.join(PERF_DIR, 'layouts', 'aws-stage-a.json'))
        return lay

    def plain(self):
        lay = self.layout()
        for n in L.names_of(lay, 'dn'):
            lay['processes'][n]['disk'].pop('blk4k', None)
        lay['devices']['unclean_blk4k'] = False
        return lay

    def cpus(self):
        return [{'cpu': i, 'core': i, 'socket': 0, 'node': 0} for i in range(64)]

    def drives(self):
        return [{'bdf': '0000:%02x:00.0' % (0x81 + i), 'model': 'Amazon EC2 NVMe Instance Storage',
                 'node': 0} for i in range(4)]

    @staticmethod
    def pages():
        return {0: {'total': 9728, 'free': 9728}}

    def two_nodes(self):
        return [{'cpu': i, 'core': i % 64, 'socket': (i % 64) // 32, 'node': (i % 64) // 32}
                for i in range(128)]

    def test_hugepages_per_numa_node(self):
        """The pool reserved for the whole box is spread over its nodes, and DPDK
        (given -m only) takes what the processes' own node lacks from the other, silently. The
        layout's processes take 16384 MB on the drives' node 0 here: with 4864 pages a node
        (9728 reserved for the box) the run stops before anything starts, naming the
        reservation per node; with 9728 on each it goes on; both recorded. (Its drives are of
        512-byte formats under dnv_blk4k: aws-stage-a's disks take the option.)"""
        lba = ONLY512
        half = {0: {'total': 4864, 'free': 4864}, 1: {'total': 4864, 'free': 4864}}
        run = R.Run(self.layout(), 'x', 'aws-full')
        with self.assertRaises(L.LayoutError) as cm:
            run.resolve(lambda: self.drives(), self.two_nodes, lambda: [], lambda bdf: lba,
                        lambda: half)
        self.assertIn('node 0: 16384 MB wanted, 4864 x 2 MiB free (9728 MB)', str(cm.exception))
        self.assertIn('--hugepages 8192 reserves that many on every node', str(cm.exception))
        self.assertEqual(run.hugepages['layout_mb'], {0: 16384, 1: 3072})
        self.assertEqual(sum(run.hugepages['layout_mb'].values()),
                         L.huge_mb(run.layout))
        full = {0: {'total': 9728, 'free': 9728}, 1: {'total': 9728, 'free': 9728}}
        run = R.Run(self.layout(), 'x', 'aws-full')
        run.resolve(lambda: self.drives(), self.two_nodes, lambda: [], lambda bdf: lba,
                    lambda: full)
        self.assertEqual((run.hugepages['nodes'], run.hugepages['problem']), (full, None))
        # a layout under the lane checks (the lane: numbers discarded) records it and goes on
        lane = L.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))
        run = R.Run(lane, 'x', 'lane')
        run.resolve(lambda: [], lambda: L.parse_lscpu(LANE_LSCPU), lambda: [], lambda bdf: None,
                    lambda: {0: {'total': 1000, 'free': 1000}})
        self.assertEqual(run.hugepages['layout_mb'], {0: L.huge_mb(lane)})
        self.assertIn('node 0: 6400 MB wanted', run.hugepages['problem'])
        # the rehearsal discards its numbers and makes the full checks: it stops as the
        # measured layout does
        reh = L.load(os.path.join(PERF_DIR, 'layouts', 'aws-rehearsal.json'))
        run = R.Run(reh, 'x', 'aws-reduced')
        with self.assertRaises(L.LayoutError) as cm:
            run.resolve(lambda: self.drives() + self.drives5(), self.two_nodes, lambda: [],
                        lambda bdf: lba, lambda: half)
        self.assertIn('node 0: 16384 MB wanted', str(cm.exception))
        # the lane's layout with the full checks asked stops too
        lane['checks'] = 'full'
        with self.assertRaises(L.LayoutError):
            R.Run(lane, 'x', 'lane').resolve(
                lambda: [], lambda: L.parse_lscpu(LANE_LSCPU), lambda: [], lambda bdf: None,
                lambda: {0: {'total': 1000, 'free': 1000}})

    def drives5(self):
        return [{'bdf': '0000:85:00.0', 'model': 'Amazon EC2 NVMe Instance Storage', 'node': 0}]

    def test_resolved_once_saved_and_reused(self):
        """The kernel phase saves the layout it resolved; the SPDK phase, whose drives the
        kernel does not list, runs with that file."""
        path = os.path.join(self.d.name, 'saved', 'aws.resolved.json')
        run = R.Run(self.layout(), 'x', 'aws-full', save_resolved=path)
        lay = run.resolve(lambda: self.drives(), lambda: self.cpus(), lambda: [],
                          lambda bdf: ONLY512, self.pages)
        self.assertEqual(lay['processes']['dn1']['disk']['traddr'], '0000:81:00.0')
        self.assertEqual(lay['processes']['dn1']['disk']['lba_ds'], 9)       # under dnv_blk4k
        self.assertIs(lay['processes']['dn1']['disk']['blk4k'], True)
        with open(path) as f:
            saved = json.load(f)
        self.assertEqual(L.problems(saved, M.MATRICES), [])
        self.assertTrue(L.is_resolved(saved))
        later = R.Run(saved, path, 'aws-full')          # drives on vfio-pci: no probe at all
        self.assertEqual(later.resolve(lambda: [], lambda: [], lambda: [], lambda bdf: None,
                                       self.pages), saved)
        with self.assertRaises(L.LayoutError) as cm:     # the same, without the saved file
            R.Run(self.layout(), 'x', 'aws-full').resolve(
                lambda: [], lambda: self.cpus(), lambda: [], lambda bdf: None)
        self.assertIn('--save-resolved', str(cm.exception))

    def test_the_drive_of_measure_uncleans_nvme_base(self):
        """The template names the drive unclean_load.py's nvme base takes
        (instance-store:4, a drive no DN takes); the kit's first run resolves it and checks its
        LBA format with the DNs' drives, while it is on the kernel driver, rather than
        measure-unclean meeting a wrong format at the session's last step, the drive on
        vfio-pci by then."""
        five = [dict(d) for d in self.drives()] + self.drives5()
        lba = ONLY512                   # the drive is under dnv_blk4k (devices.unclean_blk4k)
        run = R.Run(self.layout(), 'x', 'aws-full')
        lay = run.resolve(lambda: five, lambda: self.cpus(), lambda: [], lambda bdf: lba,
                          self.pages)
        self.assertEqual(lay['devices']['unclean_traddr'], '0000:85:00.0')
        self.assertEqual(lay['devices']['unclean_lba_ds'], 9)
        self.assertEqual(L.problems(lay, M.MATRICES), [])
        # it offers a 4096-byte format: the run stops to ask the owner (and names the way out)
        with self.assertRaises(L.LayoutError) as cm:
            R.Run(self.layout(), 'x', 'aws-full').resolve(
                lambda: five, lambda: self.cpus(), lambda: [],
                lambda bdf: BOTH if bdf == '0000:85:00.0' else lba, self.pages)
        text = str(cm.exception)
        self.assertIn('unclean_load.py\'s nvme base (devices.unclean_traddr) 0000:85:00.0', text)
        self.assertIn('stop and ask the owner', text)
        self.assertIn('take devices.unclean_select out of the layout', text)
        # without the option, its 4096-byte format not in use: the run stops, naming the format
        with self.assertRaises(L.LayoutError) as cm:
            R.Run(self.plain(), 'x', 'aws-full').resolve(
                lambda: five, lambda: self.cpus(), lambda: [],
                lambda bdf: BOTH if bdf == '0000:85:00.0' else dict(BOTH, flbas=1), self.pages)
        text = str(cm.exception)
        self.assertIn('unclean_load.py\'s nvme base (devices.unclean_traddr) 0000:85:00.0', text)
        self.assertIn('nvme format --lbaf=1', text)
        self.assertIn('take devices.unclean_select out of the layout', text)
        # a box of four drives (c6id.metal): no drive for it, said, and the run goes on
        lay = R.Run(self.layout(), 'x', 'aws-full').resolve(
            lambda: self.drives(), lambda: self.cpus(), lambda: [], lambda bdf: lba, self.pages)
        self.assertNotIn('unclean_traddr', lay['devices'])
        self.assertIn('no drive for unclean_load.py\'s nvme base', lay['devices']['unclean_note'])
        bad = self.layout()
        bad['devices']['unclean_select'] = 'drive 4'
        self.assertIn('devices: unclean_select', '; '.join(L.problems(bad, M.MATRICES)))

    def test_a_drive_of_512_byte_formats_only_stops_the_run(self):
        """Without the option blk4k on its disk, the layout check on the
        box refuses it, naming the way out (CHOICE_512)."""
        run = R.Run(self.plain(), 'x', 'aws-full')
        with self.assertRaises(L.LayoutError) as cm:
            run.resolve(lambda: self.drives(), lambda: self.cpus(), lambda: [],
                        lambda bdf: ONLY512, self.pages)
        self.assertIn(L.CHOICE_512, str(cm.exception))

    def test_a_blk4k_drive_of_512_byte_formats_runs_and_one_of_4096_asks(self):
        """The measured layout's disks take the option blk4k: its 512-byte drives are taken
        (lba_ds 9, the saved layout passes the checks); a drive that offers a 4096-byte format
        stops the run before anything starts, to ask the owner (decision row 50)."""
        lay = R.Run(self.layout(), 'x', 'aws-reduced').resolve(
            lambda: self.drives(), lambda: self.cpus(), lambda: [], lambda bdf: ONLY512,
            self.pages)
        self.assertEqual([lay['processes']['dn%d' % i]['disk']['lba_ds'] for i in range(1, 5)],
                         [9] * 4)
        self.assertEqual(L.problems(lay, M.MATRICES), [])
        with self.assertRaises(L.LayoutError) as cm:
            R.Run(self.layout(), 'x', 'aws-reduced').resolve(
                lambda: self.drives(), lambda: self.cpus(), lambda: [],
                lambda bdf: BOTH if bdf == '0000:83:00.0' else ONLY512, self.pages)
        self.assertIn('DN dn3: drive 0000:83:00.0', str(cm.exception))
        self.assertIn('stop and ask the owner', str(cm.exception))
        # a 4096-byte drive without the option is still taken (lba_ds 12)
        lay = R.Run(self.plain(), 'x', 'aws-reduced').resolve(
            lambda: self.drives(), lambda: self.cpus(), lambda: [],
            lambda bdf: dict(BOTH, flbas=1), self.pages)
        self.assertEqual(lay['processes']['dn1']['disk']['lba_ds'], 12)

    def group_of(self, mixed=(), per=1):
        """read_iommu_group of a box whose drives are two-function devices on buses 0x81 on,
        per devices to an IOMMU group, both functions of each (1: drive i and its sibling
        function in group i; 2: the devices of buses 0x81 and 0x82 in group 0x81, and so on);
        mixed: drives whose sibling is a network device."""
        def read(bdf):
            first = 0x81 + (int(bdf[5:7], 16) - 0x81) // per * per
            info = []
            for bus in range(first, first + per):
                dev = '0000:%02x:00.' % bus
                info += [{'bdf': dev + f, 'class': '0x010802',
                          'model': 'Amazon EC2 NVMe Instance Storage'} for f in '01']
                if dev + '0' in mixed:
                    info[-1] = {'bdf': dev + '1', 'class': '0x020000', 'model': None}
            return {'group': first, 'devices': info}
        return read

    def box_drives(self, mixed=(), five=True):
        """The drives the box of group_of lists (probe_drives): both functions of each of its
        five devices (four without five), since a real box lists every NVMe function as a
        controller of its own;
        mixed: a device whose second function is a network device, which no NVMe list shows."""
        out = []
        for d in self.drives() + (self.drives5() if five else []):
            out.append(dict(d))
            if d['bdf'] not in mixed:
                out.append(dict(d, bdf=d['bdf'][:-1] + '1'))
        return out

    def named(self):
        """aws-stage-a with its DNs named by traddr on the first function of four devices of
        the box of group_of, and the unclean drive on the second function of dn1's device: one
        DN drive per IOMMU group, as the selection gives them on the box of four devices
        (test_the_iommu_groups_recorded_and_checked checks it), the layout already resolved."""
        lay = self.layout()
        for i, n in enumerate(('dn1', 'dn2', 'dn3', 'dn4')):
            lay['processes'][n]['disk'] = {'kind': 'pcie', 'traddr': '0000:%02x:00.0' % (0x81 + i),
                                           'blk4k': True}
        del lay['devices']['unclean_select']
        lay['devices']['unclean_traddr'] = '0000:81:00.1'
        return lay

    @staticmethod
    def dns(lay):
        return [lay['processes']['dn%d' % i]['disk']['traddr'] for i in range(1, 5)]

    def test_the_iommu_groups_recorded_and_checked(self):
        """The resolution reads each candidate drive's IOMMU group and selects one drive of each
        group before a second of any (decision row 57), logs each DN's drive with its group and
        NUMA node, and records each handed drive's group in the saved layout (read while the
        drives are on the kernel driver); a group SPDK could not take whole stops the run before
        anything starts, and so does a root that cannot be resolved when groups exist. On the
        box of group_of (both functions of a device in one group) PCI address order would put
        dn1 and dn2 on one device; the selection puts dn1 to dn4 on four devices, warns of
        nothing, and the hand-over and the SPDK cases go. On a box of two groups of four (fewer
        groups than DNs) two DNs still share each group: the resolution stands (the kernel
        phase runs), --resolve-only warns, and the hand-over and every SPDK case refuse it
        (VFIO lets one process open a group)."""
        path = os.path.join(self.d.name, 'saved.json')
        box = self.box_drives()
        logged = []
        self.patch(R, 'log', lambda rc, msg, *a: logged.append(msg % a if a else msg))
        run = R.Run(self.layout(), 'x', 'aws-reduced', save_resolved=path)
        lay = run.resolve(lambda: box, lambda: self.cpus(), lambda: [], lambda bdf: ONLY512,
                          self.pages, read_group=self.group_of(), spdk=True)
        self.assertEqual(self.dns(lay), ['0000:81:00.0', '0000:82:00.0', '0000:83:00.0',
                                         '0000:84:00.0'])
        self.assertEqual(lay['devices']['unclean_traddr'], '0000:85:00.0')
        groups = lay['devices']['iommu_groups']
        self.assertEqual(sorted(groups), ['0000:81:00.0', '0000:82:00.0', '0000:83:00.0',
                                          '0000:84:00.0', '0000:85:00.0'])
        with open(path) as f:
            self.assertEqual(json.load(f)['devices']['iommu_groups'], groups)
        ten = sorted(set(b[:-1] + f for b in groups for f in '01'))
        self.assertEqual(len(ten), 10)
        self.assertEqual(L.hand_over(lay, root_bdfs=[]), (ten, None))
        self.assertEqual([x for x in logged if x.startswith('layout aws-stage-a: ')], [
            'layout aws-stage-a: DN dn%d: drive 0000:%02x:00.0 (instance-store:%d), IOMMU group '
            '%d, NUMA node 0' % (i + 1, 0x81 + i, i, 0x81 + i) for i in range(4)] + [
            'layout aws-stage-a: unclean_load.py\'s nvme base: drive 0000:85:00.0, IOMMU group '
            '133'])
        self.assertFalse([x for x in logged if x.startswith('WARNING')])
        text = '\n'.join(R.resolved_lines(lay, {'layout_mb': {0: 16384},
                                                 'nodes': {0: {'free': 9728}}}, path))
        self.assertIn('dn1: drive 0000:81:00.0 (NUMA node 0; IOMMU group 129; 512-byte blocks '
                      'in use; under dnv_blk4k)', text)
        self.assertIn('unclean_load.py\'s nvme base: drive 0000:85:00.0', text)
        self.assertIn('drive 0000:81:00.0: group 129 (0000:81:00.0 0000:81:00.1)', text)
        self.assertIn('\n  hand-over: %s\n' % ' '.join(ten), text)
        self.assertNotIn('WARNING', text)
        self.assertIn('node 0: 16384 MB wanted, 9728 free x 2 MiB', text)
        self.assertIn('saved to %s' % path, text)
        # a box of four devices: the unclean drive (instance-store:4) on dn1's sibling, the
        # layout named() names by traddr
        lay = R.Run(self.layout(), 'x', 'aws-reduced').resolve(
            lambda: self.box_drives(five=False), lambda: self.cpus(), lambda: [],
            lambda bdf: ONLY512, self.pages, read_group=self.group_of(), spdk=True)
        named = self.named()
        self.assertEqual(self.dns(lay) + [lay['devices']['unclean_traddr']],
                         self.dns(named) + [named['devices']['unclean_traddr']])
        # two groups of four (groups 129: buses 81 and 82; 131: 83 and 84): dn3 in dn1's group,
        # dn4 in dn2's
        logged[:] = []
        shared = os.path.join(self.d.name, 'shared.json')
        lay = R.Run(self.layout(), 'x', 'aws-reduced', save_resolved=shared).resolve(
            lambda: self.box_drives(five=False), lambda: self.cpus(), lambda: [],
            lambda bdf: ONLY512, self.pages, read_group=self.group_of(per=2))
        self.assertEqual(self.dns(lay), ['0000:81:00.0', '0000:83:00.0', '0000:81:00.1',
                                         '0000:83:00.1'])
        self.assertEqual(lay['devices']['unclean_traddr'], '0000:82:00.0')
        self.assertEqual(L.hand_over(lay, root_bdfs=[], at_once=False), (ten[:8], None))
        lst, why = L.hand_over(lay, root_bdfs=[])
        self.assertIsNone(lst)
        self.assertTrue(why.startswith(
            'IOMMU group 129 holds the drives of DNs dn1 (0000:81:00.0) and dn3 (0000:81:00.1); '
            'IOMMU group 131 holds the drives of DNs dn2 (0000:83:00.0) and dn4 (0000:83:00.1): '),
            why)
        self.assertIn('EBUSY', why)
        self.assertIn('this machine\'s drives are in fewer IOMMU groups than the layout has pcie '
                      'DNs (4: dn1, dn2, dn3 and dn4)', why)
        self.assertEqual([x for x in logged if x.startswith('WARNING')],
                         ['WARNING: layout aws-stage-a: %s' % why])
        self.assertIn('layout aws-stage-a: DN dn3: drive 0000:81:00.1 (instance-store:2), IOMMU '
                      'group 129, NUMA node 0', logged)
        text = '\n'.join(R.resolved_lines(lay))
        self.assertIn('\n  hand-over: REFUSED: the drives of two DNs share an IOMMU group (the '
                      'WARNING below)\n  WARNING: %s; --hand-over and every SPDK case refuse '
                      'this layout as resolved, and the resolution stands\n' % why, text)
        # the SPDK phase, with the saved layout: every SPDK case refused, a kernel case not
        with open(shared) as f:
            saved = json.load(f)
        later = R.Run(saved, shared, 'aws-reduced')
        for _ in range(2):
            with self.assertRaises(L.LayoutError) as cm:
                later.resolve(lambda: [], lambda: self.cpus(), lambda: [], lambda bdf: None,
                              self.pages, spdk=True)
            self.assertEqual(str(cm.exception), 'layout aws-stage-a: %s' % why)
        self.assertEqual(later.resolve(lambda: [], lambda: self.cpus(), lambda: [],
                                       lambda bdf: None, self.pages), saved)
        # the layout named() (traddr): handed over, no warning
        logged[:] = []
        lay = R.Run(self.named(), 'x', 'aws-reduced').resolve(
            lambda: box, lambda: self.cpus(), lambda: [], lambda bdf: ONLY512, self.pages,
            read_group=self.group_of(), spdk=True)
        self.assertEqual(L.hand_over(lay, root_bdfs=[]), (ten[:8], None))
        text = '\n'.join(R.resolved_lines(lay))
        self.assertIn('hand-over: 0000:81:00.0 0000:81:00.1 0000:82:00.0', text)
        self.assertNotIn('WARNING', text)
        self.assertFalse([x for x in logged if x.startswith('WARNING')])
        with self.assertRaises(L.LayoutError) as cm:
            R.Run(self.layout(), 'x', 'aws-reduced').resolve(
                lambda: self.box_drives(mixed=('0000:83:00.0',)), lambda: self.cpus(),
                lambda: [], lambda bdf: ONLY512, self.pages,
                read_group=self.group_of(mixed=('0000:83:00.0',)))
        self.assertIn('IOMMU group 131 of drive 0000:83:00.0 also holds 0000:83:00.1',
                      str(cm.exception))
        run = R.Run(self.layout(), 'x', 'aws-reduced')
        with self.assertRaises(L.LayoutError) as cm:
            run.resolve(lambda: box, lambda: self.cpus(), lambda: None, lambda bdf: ONLY512,
                        self.pages, read_group=self.group_of())
        self.assertIn('could not be resolved', str(cm.exception))
        self.assertFalse(run.lba_checked)               # every later case refused again

    def test_a_bridge_in_a_drives_group(self):
        """A PCI bridge in a drive's IOMMU group (a root port without ACS above each device):
        such a group is allowed (decision row 58), so the layout resolves and its SPDK cases
        go, the bridge recorded among the group's members and left out of the hand-over line
        (it stays on its own driver)."""
        def read(bdf):
            g = self.group_of()(bdf)
            g['devices'].insert(0, {'bdf': '0000:80:%02x.0' % (int(bdf[5:7], 16) - 0x80),
                                    'class': '0x060400', 'model': None})
            return g
        self.patch(R, 'log', lambda rc, msg, *a: None)
        lay = R.Run(self.layout(), 'x', 'aws-reduced').resolve(
            lambda: self.box_drives(five=False), lambda: self.cpus(), lambda: [],
            lambda bdf: ONLY512, self.pages, read_group=read, spdk=True)
        self.assertEqual(self.dns(lay), ['0000:81:00.0', '0000:82:00.0', '0000:83:00.0',
                                         '0000:84:00.0'])
        eight = ['0000:%02x:00.%d' % (0x81 + i // 2, i % 2) for i in range(8)]
        self.assertEqual(L.hand_over(lay, root_bdfs=[]), (eight, None))
        text = '\n'.join(R.resolved_lines(lay))
        self.assertIn('drive 0000:81:00.0: group 129 (0000:80:01.0 0000:81:00.0 0000:81:00.1)',
                      text)
        self.assertIn('\n  hand-over: %s\n' % ' '.join(eight), text)

    def test_run_case_says_which_cases_are_spdk(self):
        """run_case asks resolve to refuse a layout whose DNs' drives share an IOMMU group for
        every case but the kernel stack's (raw's DN and spdk_nvme_perf are SPDK processes too;
        the kernel cases keep the drives on the kernel driver)."""
        run = R.Run(self.layout(), 'x', 'aws-reduced')
        asked = []

        class Stop(Exception):
            pass

        def resolve(*a, **k):
            asked.append(k.get('spdk'))
            raise Stop()
        run.resolve = resolve
        names = M.case_names('aws-reduced')
        for name in names:
            tdir = os.path.join(self.d.name, 'run', name)
            os.makedirs(tdir)
            with self.assertRaises(Stop):
                R.run_case(types.SimpleNamespace(tdir=tdir), M.BY_NAME[name], run)
        self.assertEqual(asked, [M.BY_NAME[n].stack != 'kernel' for n in names])
        self.assertEqual(sorted(n for n, s in zip(names, asked) if not s),
                         ['kernel', 'kernel_slices4'])

    def test_resolve_only_and_hand_over_from_run_perf(self):
        """run_perf.py --hand-over prints the saved layout's hand-over list on one line (here
        no group shows in sysfs: the saved ones are taken); its refusals exit 2 on stderr, among
        them two DNs' drives in one IOMMU group (the selection on a box whose drives are in
        fewer groups than the layout has DNs: two groups of four). --resolve-only needs root
        and the marker: off a test machine it refuses before resolving anything."""
        import contextlib
        import io
        import run_perf
        self.patch(R, 'log', lambda rc, msg, *a: None)
        self.patch(L, 'root_controllers', lambda sysfs='/sys', mounts=None, st_dev=None: [])
        shared = os.path.join(self.d.name, 'shared.json')
        R.Run(self.layout(), 'x', 'aws-reduced', save_resolved=shared).resolve(
            lambda: self.box_drives(five=False), lambda: self.cpus(), lambda: [],
            lambda bdf: ONLY512, self.pages, read_group=self.group_of(per=2))
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            rc = run_perf.main(['--hand-over', '--layout', shared])
        self.assertEqual((rc, out.getvalue()), (2, ''))
        self.assertIn('run_perf: IOMMU group 129 holds the drives of DNs dn1 (0000:81:00.0) '
                      'and dn3 (0000:81:00.1)', err.getvalue())
        self.assertIn('fewer IOMMU groups than the layout has pcie DNs (4: dn1, dn2, dn3 and '
                      'dn4)', err.getvalue())
        self.assertIn('on a billing box: collect, terminate, ask', err.getvalue())
        # the box of group_of, a group per device: the selection's layout goes
        path = os.path.join(self.d.name, 'selected.json')
        R.Run(self.layout(), 'x', 'aws-reduced', save_resolved=path).resolve(
            lambda: self.box_drives(), lambda: self.cpus(), lambda: [],
            lambda bdf: ONLY512, self.pages, read_group=self.group_of())
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            rc = run_perf.main(['--hand-over', '--layout', path])
        self.assertEqual((rc, err.getvalue()), (0, ''))
        self.assertEqual(out.getvalue(), ' '.join(
            '0000:%02x:00.%d' % (0x81 + i // 2, i % 2) for i in range(10)) + '\n')
        path = os.path.join(self.d.name, 'saved.json')
        R.Run(self.named(), 'x', 'aws-reduced', save_resolved=path).resolve(
            lambda: self.box_drives(), lambda: self.cpus(), lambda: [],
            lambda bdf: ONLY512, self.pages, read_group=self.group_of())
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            rc = run_perf.main(['--hand-over', '--layout', path])
        self.assertEqual(rc, 0, err.getvalue())
        self.assertEqual(len(out.getvalue().splitlines()), 1)
        self.assertEqual(out.getvalue().split()[:3], ['0000:81:00.0', '0000:81:00.1',
                                                      '0000:82:00.0'])
        self.patch(L, 'root_controllers',
                   lambda sysfs='/sys', mounts=None, st_dev=None: ['0000:82:00.1'])
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            rc = run_perf.main(['--hand-over', '--layout', path])
        self.assertEqual((rc, out.getvalue()), (2, ''))
        self.assertIn('run_perf: IOMMU group 130 of drive 0000:82:00.0 also holds 0000:82:00.1',
                      err.getvalue())
        import common
        if common.marker_refusal() is not None:          # the build host: refused, nothing read
            self.patch(L, 'probe_drives', lambda sysfs='/sys': self.fail('probed'))
            with contextlib.redirect_stdout(io.StringIO()), \
                    contextlib.redirect_stderr(io.StringIO()):
                with self.assertRaises(SystemExit):
                    run_perf.main(['--resolve-only', '--layout', os.path.join(
                        PERF_DIR, 'layouts', 'aws-stage-a.json')])

    def test_what_resolve_only_prints(self):
        """--resolve-only's lines (runner.resolved_lines, pure) of a layout without drives:
        its disks, its cores, no IOMMU line, the hugepage problem, not saved; and of a drive
        not on the kernel driver, and of a refused hand-over."""
        lane = L.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))
        lines = R.resolved_lines(lane, {'layout_mb': {0: 6400}, 'nodes': {0: {'free': 1000}},
                                        'problem': 'node 0: 6400 MB wanted'})
        self.assertEqual(lines[0], 'layout lane resolved on this machine (numbers discard, '
                                   'checks lane)')
        self.assertIn('  dn1: disk aio-file', lines)
        self.assertTrue(any(x.startswith('  cores: cn_a 0; cn_b 2; dn1 4;') for x in lines))
        self.assertFalse(any('IOMMU' in x for x in lines))
        self.assertIn('  hugepages: node 0: 6400 MB wanted, 1000 free x 2 MiB; PROBLEM: node 0: '
                      '6400 MB wanted', lines)
        self.assertEqual(lines[-1], '  not saved (no --save-resolved)')
        lay = R.Run(self.layout(), 'x', 'aws-reduced').resolve(
            lambda: self.drives(), lambda: self.cpus(), lambda: [], lambda bdf: None,
            self.pages)
        text = '\n'.join(R.resolved_lines(lay))
        self.assertIn('dn1: drive 0000:81:00.0 (NUMA node 0; LBA format not read (not on the '
                      'kernel NVMe driver); under dnv_blk4k)', text)
        self.assertIn('IOMMU groups: none (no IOMMU group: each drive alone)', text)
        self.assertIn('no drive for unclean_load.py\'s nvme base', text)
        # what the resolution logs of the drives (drive_lines): none on the lane; each DN's
        # drive, without a group here, and its node; a drive named by traddr has no "select"
        self.assertEqual(R.drive_lines(lane), [])
        self.assertEqual(R.drive_lines(lay)[0], 'DN dn1: drive 0000:81:00.0 (instance-store:0), '
                                                'no IOMMU group, NUMA node 0')
        self.assertEqual(len(R.drive_lines(lay)), 4)
        self.assertEqual(R.drive_lines(self.named())[:1] + R.drive_lines(self.named())[4:], [
            'DN dn1: drive 0000:81:00.0, no IOMMU group, NUMA node ?',
            'unclean_load.py\'s nvme base: drive 0000:81:00.1, no IOMMU group'])
        lay['devices']['iommu_groups'] = {'0000:81:00.0': {'group': 3, 'devices': [
            {'bdf': '0000:81:00.0', 'class': '0x010802', 'model': 'm'},
            {'bdf': '0000:81:00.1', 'class': '0x020000', 'model': None}]}}
        self.assertIn('hand-over: REFUSED: IOMMU group 3 of drive 0000:81:00.0 also holds',
                      '\n'.join(R.resolved_lines(lay)))

    def freq_tree(self, cpus=4):
        base = os.path.join(self.d.name, 'freq-sys', 'devices', 'system', 'cpu')
        for c in range(cpus):
            d = os.path.join(base, 'cpu%d' % c, 'cpufreq')
            os.makedirs(d)
            for k, v in (('scaling_driver', 'intel_pstate'), ('scaling_governor', 'powersave'),
                         ('scaling_available_governors', 'performance powersave')):
                with open(os.path.join(d, k), 'w') as f:
                    f.write(v + '\n')
        with open(os.path.join(base, 'online'), 'w') as f:
            f.write('0-%d\n' % (cpus - 1))
        self.patch(R, 'SYSFS', os.path.join(self.d.name, 'freq-sys'))
        return base

    def test_the_governor_is_set_first_and_a_cpu_that_refuses_stops_every_case(self):
        """The run's first step: every CPU set to performance (the measured layout asks),
        before and after recorded (perf.json's meta) before anything is resolved. A CPU that
        refuses stops the first case and every later one, before anything starts; the lane's
        layout, which does not ask, writes nothing."""
        self.freq_tree()

        def write(path, text):
            with open(path, 'w') as f:
                f.write(text + '\n')
        run = R.Run(self.layout(), 'x', 'aws-reduced')
        run.resolve(lambda: self.drives(), lambda: self.cpus(), lambda: [], lambda bdf: ONLY512,
                    self.pages, cpufreq_write=write)
        self.assertEqual(run.cpufreq['before'][0]['governor'], 'powersave')
        self.assertEqual({s['governor'] for s in run.cpufreq['after'].values()}, {'performance'})
        self.assertIsNone(run.cpufreq['problem'])
        import shutil
        shutil.rmtree(os.path.join(self.d.name, 'freq-sys'))     # a fresh box for the refusal
        self.freq_tree()
        probed = []

        def refuse(path, text):
            if 'cpu2' in path:
                raise OSError(13, 'Permission denied')
            write(path, text)
        run = R.Run(self.layout(), 'x', 'aws-reduced')
        for _case in range(2):
            with self.assertRaises(L.LayoutError) as cm:
                run.resolve(lambda: probed.append(1) or self.drives(), lambda: self.cpus(),
                            lambda: [], lambda bdf: ONLY512, self.pages, cpufreq_write=refuse)
            self.assertIn('CPU(s) 2 did not take the "performance" frequency governor',
                          str(cm.exception))
        self.assertEqual(probed, [])                  # refused before the resolution
        self.assertIn('CPU frequency: REFUSED', '\n'.join(R.cpufreq.lines(run.cpufreq)))
        lane = L.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))
        self.assertIsNone(L.section(lane, 'cpufreq')['governor'])
        run = R.Run(lane, 'x', 'lane')
        run.resolve(lambda: [], lambda: L.parse_lscpu(LANE_LSCPU), lambda: [], lambda bdf: None,
                    lambda: {0: {'total': 4096, 'free': 4096}},
                    cpufreq_write=lambda p, t: self.fail('wrote %s' % p))
        self.assertIsNone(run.cpufreq['after'])

    def test_the_hugepage_refusal_stops_every_case(self):
        """Too few hugepages on a node under the full checks: the first case and every later
        one are refused, not only the first."""
        half = {0: {'total': 4864, 'free': 4864}, 1: {'total': 4864, 'free': 4864}}
        run = R.Run(self.layout(), 'x', 'aws-reduced')
        probes = []
        for _case in range(3):
            with self.assertRaises(L.LayoutError) as cm:
                run.resolve(lambda: probes.append(1) or self.drives(), self.two_nodes,
                            lambda: [], lambda bdf: ONLY512, lambda: half)
            self.assertIn('node 0: 16384 MB wanted', str(cm.exception))
        self.assertEqual(probes, [1])                 # resolved once, refused three times

    def test_a_refused_run_still_gets_its_folder(self):
        """run_case sets the run's folder before resolve, so that run_perf.py writes the table
        (the governor and hugepage records in its meta) even when resolve refuses the run."""
        run = R.Run(self.layout(), 'x', 'aws-reduced')

        def refuse(*a, **k):
            raise L.LayoutError('layout aws-stage-a: refused')
        run.resolve = refuse
        tdir = os.path.join(self.d.name, 'run', 'raw')
        os.makedirs(tdir)
        with self.assertRaises(L.LayoutError):
            R.run_case(types.SimpleNamespace(tdir=tdir), M.BY_NAME['raw'], run)
        self.assertEqual(run.run_dir, os.path.join(self.d.name, 'run'))

    def test_the_banner_names_a_discarded_layout(self):
        """The lane's banner names the lane run; another discarded layout's names it; a
        reported layout has none."""
        lane = L.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))
        self.assertEqual(R.Run(lane, 'x', 'lane').banner(),
                         'NUMBERS DISCARDED: lane run, not a measurement')
        reh = L.load(os.path.join(PERF_DIR, 'layouts', 'aws-rehearsal.json'))
        self.assertEqual(R.Run(reh, 'x', 'aws-reduced').banner(),
                         'NUMBERS DISCARDED: aws-rehearsal run, not a measurement')
        self.assertIsNone(R.Run(self.layout(), 'x', 'aws-reduced').banner())


class CpuChecks(unittest.TestCase):

    def test_a_process_that_did_not_answer_fails_the_point(self):
        """framework_get_reactors' failures are kept, not thrown away."""
        class Down:
            def call(self, m):
                raise OSError('connection refused')

        class Up:
            def __init__(self):
                self.n = 0

            def call(self, m):
                self.n += 1
                return {'pid': 5, 'reactors': [{'lcore': 0, 'busy': 100 * self.n,
                                                'idle': 100}]}
        with tempfile.NamedTemporaryFile('w', suffix='.stat', delete=False) as f:
            f.write('cpu0 1 0 1 100 0 0 0 0 0 0\n')
        try:
            s = cpu.Sampler({'cn_a': Down()}, {'cn_a': 'cn'}, 'cn_a', [0], stat_path=f.name)
            c = s.after(s.before(), 1000.0, 1000)
            self.assertTrue(c['missing'])
            pt = {'metric': 'rand-write-4k', 'host': 'fio', 'qd': 32, 'cpu': c, 'problems': []}
            self.assertTrue(any('no reactor sample' in x
                                for x in sanity.problems({'points': [pt], 'complete': True},
                                                         [])))
            s = cpu.Sampler({'cn_a': Up()}, {'cn_a': 'cn'}, 'cn_a', [0], stat_path=f.name)
            c = s.after(s.before(), 1000.0, 1000)
            self.assertEqual((c['missing'], c['expect_cn']), ([], True))
            self.assertIsNotNone(c['cn_busy'])
            c['cn_busy'] = None
            pt['cpu'] = c
            self.assertTrue(any('primary CN' in x for x in sanity.problems(
                {'points': [pt], 'complete': True}, [])))
            pt['failover'] = {'new': 'cn_b'}            # a failover restarts the processes
            self.assertEqual(sanity.problems({'points': [pt], 'complete': True}, []), [])
        finally:
            os.unlink(f.name)

    def test_iops_per_cn_core_of_a_sized_point(self):
        """The lane's 4 KiB overwrite at QD 32: 256 IOs at fio's 25600 IOPS (10 ms of IO) in a
        0.5 s window where the CN was 2 % busy: 25600 IOs per busy CN core-second, not the
        1.28 million that fio's IOPS over the window's busy share would give."""
        def smp(t, busy, idle):
            return {'t': t, 'stat': {0: (0, 0)}, 'missing': [],
                    'reactors': {'cn_a': {'pid': 5, 'reactors': [
                        {'lcore': 0, 'busy': busy, 'idle': idle}]}}}
        s = cpu.Sampler({'cn_a': None}, {'cn_a': 'cn'}, 'cn_a', [1])
        c = s.delta(smp(0.0, 0, 0), smp(0.5, 20, 980), 25600.0, 256)
        self.assertEqual(c['cn_busy'], 0.02)
        self.assertEqual(c['iops_per_cn_core'], 25600.0)
        # a timed point: its IOs are its IOPS times the window, so the rate is its IOPS
        c = s.delta(smp(0.0, 0, 0), smp(2.0, 500, 500), 1000.0, 2000)
        self.assertEqual(c['iops_per_cn_core'], 2000.0)
        self.assertEqual(cpu.window_rate(1000.0, 0, 2.0), 1000.0)
        self.assertEqual(cpu.window_rate(1000.0, 10, 0), 1000.0)

    def test_host_bound(self):
        """fio's CPUs busy above 90 % of the window mark the point host-bound."""
        self.assertEqual(cpu.host_share(1.9, [0, 1], 1.0), 0.95)
        b = {'t': 0.0, 'stat': {0: (0, 0), 1: (0, 0)}, 'reactors': {}, 'missing': []}
        a = {'t': 1.0, 'stat': {0: (95, 100), 1: (95, 100)}, 'reactors': {}, 'missing': []}
        c = cpu.Sampler({}, {}, None, [0, 1]).delta(b, a, 1000.0, 1000)
        self.assertTrue(c['host_bound'])
        from dnvperf import report
        self.assertIn('host-bound', report.fold([{'iops': 1.0, 'cpu': c}])['notes'])


if __name__ == '__main__':
    unittest.main()
