# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of main's kernel stack's command generator (perf/dnvperf/stacks/kernel.py): the
order of the steps, every undo, the sizes (sectors, the thin-pool block, the low water mark,
the stripe chunk), the run prefix on every name, the options main uses (md, nvme connect), the
smoke's guards, the operations (snapshot, degraded, rebuild, check), the leftover parsers, and
the executor's registry and placeholders on a fake machine (no command runs). Pure."""

import json
import os
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

import dnvperf  # noqa: E402
from dnvperf.stacks import kernel as K  # noqa: E402

GiB = K.GiB
MiB = K.MiB
HOST = 'nqn.2026-12.io.dnvperf:host.kcn'
HOSTS = ['nqn.2026-12.io.dnvlab:host.kernel', 'nqn.2026-12.io.dnvperf:host.nvmeperf']
DEVS = [{'dev': '/dev/nvme%dn1' % i} for i in range(1, 5)]


def cfg(legs=2, slices=1, mode='full', backing=None, volume=64 * GiB, data=128 * GiB):
    return K.config('r1a2b', mode, legs, slices, volume, data // slices,
                    backing or DEVS, HOST, '0f0f0f0f-0000-0000-0000-000000000001', HOSTS)


def actions(steps):
    return [a for s in steps for a in s['do']]


def cmds(steps, word):
    return [a for a in actions(steps) if a[0] == 'cmd' and a[1] == word]


def index(steps, prefix):
    return next(i for i, s in enumerate(steps) if s['id'].startswith(prefix))


class Build(unittest.TestCase):

    def setUp(self):
        self.c = cfg()
        self.steps = K.build_steps(self.c)

    def test_prefix_pinned(self):
        self.assertEqual(K.KIT_NQN_PREFIX, dnvperf.KIT_NQN_PREFIX)

    def test_order(self):
        s = self.steps
        self.assertTrue(all(x['id'].startswith('mod-') for x in s[:len(K.MODULES)]))
        self.assertLess(index(s, 'side-0m0'), index(s, 'leg-0m0'))
        self.assertLess(index(s, 'leg-0m0-link'), index(s, 'connect-0m0'))
        self.assertLess(index(s, 'connect-0d1'), index(s, 'wrap-0d1'))
        self.assertLess(index(s, 'wrap-0d1'), index(s, 'md-0d'))
        self.assertLess(index(s, 'md-0d'), index(s, 'concat-0'))
        self.assertLess(index(s, 'concat-0'), index(s, 'pool-0'))
        self.assertLess(index(s, 'pool-0'), index(s, 'thin-0'))
        self.assertLess(index(s, 'thin-0'), index(s, 'raid0'))
        self.assertLess(index(s, 'raid0'), index(s, 'nsdev'))
        self.assertTrue(s[-1]['id'].startswith('export-'))

    def test_every_object_has_its_undo(self):
        for s in self.steps:
            made = [a for a in s['do'] if a[0] in ('mkdir', 'symlink', 'capture')
                    or (a[0] == 'cmd' and a[1:3] in (['dmsetup', 'create'], ['nvme', 'connect'])
                        or a[1:3] == ['mdadm', '--create'])]
            if made:
                self.assertTrue(s['undo'], s['id'])
        undo = [a for s in self.steps for a in s['undo']]
        creates = [a[3] for a in cmds(self.steps, 'dmsetup') if a[2] == 'create']
        removes = [a[-1] for a in undo if a[:3] == ['cmd', 'dmsetup', 'remove']]
        self.assertEqual(sorted(creates), sorted(removes))
        self.assertTrue(all(a[3] == '--retry' for a in undo
                            if a[:3] == ['cmd', 'dmsetup', 'remove']))
        mds = [a[3] for a in cmds(self.steps, 'mdadm') if a[2] == '--create']
        self.assertEqual(sorted(mds), sorted(a[3] for a in undo
                                             if a[:3] == ['cmd', 'mdadm', '--stop']))
        conns = [a[a.index('-n') + 1] for a in cmds(self.steps, 'nvme')]
        self.assertEqual(sorted(conns), sorted(a[4] for a in undo
                                               if a[:4] == ['cmd', 'nvme', 'disconnect', '-n']))
        # every md member's superblock is zeroed by the md step's undo, after the stop
        # and before its wrapper goes; a wrapper's own undo only removes it (one that never
        # became a member has no superblock)
        for s in self.steps:
            if s['id'].startswith('md-'):
                members = s['do'][0][-2:]
                self.assertEqual(s['undo'][0][:3], ['cmd', 'mdadm', '--stop'])
                self.assertEqual(s['undo'][1:], [['cmd', 'mdadm', '--zero-superblock', w]
                                                 for w in members])
            if s['id'].startswith('wrap-'):
                self.assertEqual(s['undo'], [['cmd', 'dmsetup', 'remove', '--retry',
                                              s['do'][0][3]]])

    def test_names_carry_the_run(self):
        for a in actions(self.steps):
            if a[:3] == ['cmd', 'dmsetup', 'create']:
                self.assertTrue(a[3].startswith('dnvperf-r1a2b-'), a)
            if a[:3] == ['cmd', 'mdadm', '--create']:
                self.assertTrue(a[3].startswith('/dev/md/dnvperfr1a2b'), a)
            if a[0] == 'mkdir' and '/subsystems/' in a[1] and '/namespaces/' not in a[1]:
                self.assertIn('nqn.2026-12.io.dnvperf:r1a2b:', a[1])

    def test_md_as_main_makes_it(self):
        md = [a for a in cmds(self.steps, 'mdadm') if a[2] == '--create'
              and a[3] == '/dev/md/dnvperfr1a2bs0gd'][0]
        for o in ('--metadata=1.2', '--level=1', '--raid-devices=2', '--bitmap=internal',
                  '--bitmap-chunk=128M', '--assume-clean', '--run', '--homehost=any',
                  '--failfast'):
            self.assertIn(o, md)
        self.assertEqual(md[-2:], ['/dev/mapper/dnvperf-r1a2b-w0d0',
                                   '/dev/mapper/dnvperf-r1a2b-w0d1'])

    def test_legs_connect_as_main(self):
        c = cmds(self.steps, 'nvme')[0]
        self.assertIn('--fast_io_fail_tmo=5', c)
        self.assertIn('--ctrl-loss-tmo=-1', c)
        self.assertEqual(c[c.index('-q') + 1], HOST)
        self.assertEqual(c[c.index('-s') + 1], '4521')

    def test_sizes(self):
        tables = {a[3]: a[5] for a in cmds(self.steps, 'dmsetup') if a[2] == 'create'}
        pool = tables['dnvperf-r1a2b-pool0']
        self.assertIn(' thin-pool /dev/mapper/dnvperf-r1a2b-pm0 /dev/mapper/dnvperf-r1a2b-pd0 '
                      '2048 {lwm:/dev/mapper/dnvperf-r1a2b-pd0}', pool)
        self.assertFalse(pool.endswith('error_if_no_space'))
        vol = 64 * GiB // 512
        self.assertEqual(tables['dnvperf-r1a2b-t0'], '0 %d thin /dev/mapper/dnvperf-r1a2b-pool0 0'
                         % vol)
        self.assertEqual(tables['dnvperf-r1a2b-r0'],
                         '0 %d striped 1 2048 /dev/mapper/dnvperf-r1a2b-t0 0' % vol)
        side = tables['dnvperf-r1a2b-s0d1']
        self.assertEqual(side, '0 %d linear /dev/nvme2n1 %d'
                         % ((128 * GiB + K.MD_ROOM) // 512, (256 * MiB + K.MD_ROOM) // 512))
        self.assertEqual(tables['dnvperf-r1a2b-w0d0'], '0 {sectors:{leg0d0}} linear {leg0d0} 0')

    def test_heads_zeroed(self):
        dds = [a for a in cmds(self.steps, 'dd')]
        self.assertTrue(any('of=/dev/mapper/dnvperf-r1a2b-s0m0' in a for a in dds))
        self.assertTrue(any('of=/dev/mapper/dnvperf-r1a2b-pm0' in a and 'count=1' in a
                            for a in dds))

    def test_export(self):
        e = [s for s in self.steps if s['id'].startswith('export-')]
        dev = [a for s in e for a in s['do'] if a[0] == 'write' and a[1].endswith('device_path')]
        self.assertEqual(dev[0][2], '/dev/mapper/dnvperf-r1a2b-ns')
        links = [a for s in e for a in s['do'] if a[0] == 'symlink'
                 and '/allowed_hosts/' in a[2]]
        self.assertEqual(sorted(os.path.basename(a[2]) for a in links), sorted(HOSTS))
        self.assertEqual(K.export_of(self.c),
                         ('nqn.2026-12.io.dnvperf:r1a2b:vol', '127.0.0.1', 4529, 1, 64 * GiB))

    def test_one_leg_is_linear(self):
        steps = K.build_steps(cfg(legs=1))
        self.assertEqual(cmds(steps, 'mdadm'), [])
        self.assertTrue(any(s['id'] == 'grp-0d' for s in steps))
        for s in steps:
            if s['id'].startswith('wrap-'):
                self.assertEqual(s['undo'], [['cmd', 'dmsetup', 'remove', '--retry',
                                              s['do'][0][3]]])

    def test_four_slices(self):
        steps = K.build_steps(cfg(slices=4))
        r0 = [a for a in cmds(steps, 'dmsetup') if a[2] == 'create' and a[3].endswith('-r0')][0]
        self.assertIn(' striped 4 2048 ', r0[5])
        self.assertEqual(len([s for s in steps if s['id'].startswith('pool-')]), 4)
        self.assertEqual(r0[5].split()[1], str(64 * GiB // 512))

    def test_smoke(self):
        files = [{'file': '/var/tmp/dnvtest/perf/r1a2b/dn%d.img' % i} for i in range(1, 5)]
        steps = K.build_steps(cfg(mode='smoke', backing=files, volume=GiB, data=2 * GiB))
        caps = [a for a in actions(steps) if a[0] == 'capture']
        self.assertEqual(len(caps), 2)
        self.assertIn('--direct-io=on', caps[0])
        self.assertTrue(any('error_if_no_space' in a[5] for a in cmds(steps, 'dmsetup')
                            if a[2] == 'create' and '-pool' in a[3]))
        self.assertIn('--ctrl-loss-tmo=30', cmds(steps, 'nvme')[0])
        backs = [s for s in steps if s['id'].startswith('back')]
        self.assertEqual(backs[0]['undo'], [['cmd', 'losetup', '-d', '{loop0}'],
                                            ['rm', files[0]['file']]])

    def test_refusals(self):
        with self.assertRaises(K.KstackError):
            cfg(mode='smoke')                           # a drive in the smoke
        with self.assertRaises(K.KstackError):
            K.config('Bad-Run', 'full', 2, 1, GiB, GiB, DEVS, HOST, 'x', HOSTS)
        with self.assertRaises(K.KstackError):
            cfg(legs=3, backing=DEVS[:2])
        with self.assertRaises(K.KstackError):
            cfg(volume=GiB + 512)
        with self.assertRaises(K.KstackError):
            cfg(volume=200 * GiB)


class Operations(unittest.TestCase):

    def setUp(self):
        self.c = cfg()

    def test_snapshot(self):
        do = K.snapshot_steps(self.c, 2)[0]['do']
        self.assertEqual(do[0], ['cmd', 'dmsetup', 'suspend', 'dnvperf-r1a2b-ns'])
        self.assertIn(['cmd', 'dmsetup', 'message', '/dev/mapper/dnvperf-r1a2b-pool0', '0',
                       'create_snap 2 0'], do)
        self.assertEqual(do[-1], ['cmd', 'dmsetup', 'resume', 'dnvperf-r1a2b-ns'])

    def test_degrade(self):
        do = K.degrade_steps(self.c)[0]['do']
        self.assertEqual(do[0][3:], ['/dev/md/dnvperfr1a2bs0gd', '--fail',
                                     '/dev/mapper/dnvperf-r1a2b-w0d1'])
        with self.assertRaises(K.KstackError):
            K.degrade_steps(cfg(legs=1))

    def test_rebuild(self):
        steps = K.rebuild_steps(self.c, 2, rate_kib_s=65536)
        add = steps[-1]
        sysd = '{mdsys:/dev/md/dnvperfr1a2bs0gd}/'
        # capped: md's own min and max both at the cap (no yield to host IO below it)
        self.assertEqual(add['do'][:2], [['write', sysd + 'sync_speed_max', '65536'],
                                         ['write', sysd + 'sync_speed_min', '65536']])
        self.assertEqual(add['do'][2][3:], ['/dev/md/dnvperfr1a2bs0gd', '--add',
                                            '/dev/mapper/dnvperf-r1a2b-w0dn2r0'])
        self.assertEqual(add['undo'], [['mdout', '/dev/md/dnvperfr1a2bs0gd',
                                        '/dev/mapper/dnvperf-r1a2b-w0dn2r0'],
                                       ['cmd', 'mdadm', '--zero-superblock',
                                        '/dev/mapper/dnvperf-r1a2b-w0dn2r0']])
        # unlimited: neither the system's speed_limit_max nor a yield above speed_limit_min
        free = K.rebuild_steps(self.c, 2)[-1]['do']
        self.assertEqual(free[:2], [['write', sysd + 'sync_speed_max', str(K.MD_UNLIMITED_KIB_S)],
                                    ['write', sysd + 'sync_speed_min',
                                     str(K.MD_UNLIMITED_KIB_S)]])
        self.assertTrue(any(s['id'].startswith('port') for s in steps))
        again = K.rebuild_steps(self.c, 2, n=1)
        self.assertFalse(any(s['id'].startswith('port') for s in again))
        side = [a for s in again for a in s['do'] if a[:3] == ['cmd', 'dmsetup', 'create']][0]
        self.assertTrue(side[5].endswith(' %d' % ((128 * GiB + K.MD_ROOM) // 512)))
        with self.assertRaises(K.KstackError):
            K.rebuild_steps(self.c, 1)          # a DN that holds a leg

    def test_check(self):
        sysd = '{mdsys:/dev/md/dnvperfr1a2bs0gd}/'
        self.assertEqual(K.check_steps(self.c)[0]['do'],
                         [['write', sysd + 'sync_speed_max', 'system'],
                          ['write', sysd + 'sync_speed_min', 'system'],
                          ['write', sysd + 'sync_action', 'check']])


class Leftovers(unittest.TestCase):

    def test_parsers(self):
        ls = 'dnvperf-r1a2b-s0m0\t(253:3)\nother\t(253:1)\ndnvperf-r9-x\t(253:4)\n'
        self.assertEqual(K.dm_left(ls, 'r1a2b'), ['dnvperf-r1a2b-s0m0'])
        self.assertEqual(K.md_left(['dnvperfr1a2bs0gd', 'root'], 'r1a2b'), ['dnvperfr1a2bs0gd'])
        self.assertEqual(K.nvmet_left(['nqn.2026-12.io.dnvperf:r1a2b:vol', 'nqn.x'], [],
                                      'r1a2b'), ['nqn.2026-12.io.dnvperf:r1a2b:vol'])
        self.assertEqual(K.loops_left('/dev/loop3: []: (/var/tmp/a.img)\n', ['/var/tmp/a.img']),
                         ['/dev/loop3: []: (/var/tmp/a.img)'])


class FakeExecutor(K.Executor):
    """The executor on a fake machine: commands are recorded and answered from a table."""

    def __init__(self, registry, answers=None, fail=None):
        K.Executor.__init__(self, registry, log=lambda m: None)
        self.ran = []
        self.answers = answers or {}
        self.fail = fail
        self.retry_s = 0

    @staticmethod
    def guard(changes=False):
        return None

    def _sh(self, argv, timeout=None, capture=False):
        self.ran.append(argv)
        if self.fail and argv[:len(self.fail)] == self.fail:
            raise K.KstackError('%s failed' % argv)
        return self.answers.get(argv[0], '')


class OnceFailing(FakeExecutor):
    """A command that fails the first time it runs."""

    def __init__(self, registry, argv):
        FakeExecutor.__init__(self, registry)
        self.once = argv

    def _sh(self, argv, timeout=None, capture=False):
        self.ran.append(argv)
        if argv == self.once:
            self.once = None
            raise K.KstackError('%s: Device or resource busy' % argv)
        return ''


class MdMachine(FakeExecutor):
    """A fake machine that keeps what mdadm and dmsetup would: the device-mapper devices, the
    arrays with their members, the md superblocks. A command that the kernel would refuse fails
    as mdadm or dmsetup does (non-zero exit): --fail of a device that is not a member (ENODEV),
    --zero-superblock of a device without one ("Unrecognised md component device"), dmsetup
    remove of a device that is not there or is held by an array or another device."""

    def __init__(self, registry, fail_at=None):
        FakeExecutor.__init__(self, registry, answers={'blockdev': '8388608'})
        self.dm = set()
        self.md = {}
        self.sb = set()
        self.fail_at = fail_at

    def held(self, name):
        dev = '/dev/mapper/' + name
        return any(dev in m for m in self.md.values()) or any(
            dev in t for t in self.tables.values())

    def _sh(self, argv, timeout=None, capture=False):
        self.ran.append(argv)
        if self.fail_at and argv[:len(self.fail_at)] == self.fail_at:
            raise K.KstackError('%s failed' % argv)
        if argv[:2] == ['dmsetup', 'create']:
            self.dm.add(argv[2])
            self.tables[argv[2]] = argv[4] if len(argv) > 4 else ''
        elif argv[:2] == ['dmsetup', 'remove']:
            name = argv[-1]
            if name not in self.dm or self.held(name):
                raise K.KstackError('dmsetup remove %s: no such device or busy' % name)
            self.dm.discard(name)
            self.tables.pop(name, None)
        elif argv[:2] == ['mdadm', '--create']:
            ws = [a for a in argv if a.startswith('/dev/mapper/')]
            self.md[argv[2]] = set(ws)
            self.sb.update(ws)
        elif argv[:2] == ['mdadm', '--stop']:
            self.md.pop(argv[2], None)
        elif argv[:2] == ['mdadm', '--zero-superblock']:
            if argv[2] not in self.sb:
                raise K.KstackError('mdadm: Unrecognised md component device - %s' % argv[2])
            self.sb.discard(argv[2])
        elif argv[:2] == ['mdadm', '--manage']:
            md, op, dev = argv[2], argv[3], argv[4]
            members = self.md[md]
            if op in ('--add', '--re-add'):
                members.add(dev)
                self.sb.add(dev)
            elif op in ('--fail', '--remove') and dev not in members:
                raise K.KstackError('mdadm: set device faulty failed for %s: No such device'
                                    % dev)
            elif op == '--remove':
                members.discard(dev)
        elif argv[0] == 'blockdev':
            return '8388608'
        return ''

    def md_member(self, md, dev):
        return dev in self.md.get(md, ())

    def act(self, a):
        if a[0] in ('mkdir', 'rmdir', 'write', 'symlink', 'unlink', 'modprobe', 'truncate',
                    'rm'):
            self.ran.append(list(a))        # configfs and sysfs: recorded only
            return None
        if a[0] == 'ns':
            self.doc['vars'][a[1]] = '/dev/nvme9n%d' % (len(self.doc['vars']) + 1)
            return None
        return K.Executor.act(self, a)


class KernelCase(unittest.TestCase):
    """The kernel case's operations on the fake machine, as kstack.KernelStack runs them: the
    bring-up, the rebuilding metric's two rebuilds, then the teardown."""

    def setUp(self):
        self.d = tempfile.TemporaryDirectory()
        self.reg = os.path.join(self.d.name, 'kstack.json')
        self.c = cfg(backing=DEVS[:3])

    def tearDown(self):
        self.d.cleanup()

    def machine(self, **kw):
        m = MdMachine(self.reg, **kw)
        m.tables = {}
        return m

    def test_two_rebuilds_then_teardown(self):
        m = self.machine()
        m.run(K.build_steps(self.c))
        md = '/dev/md/dnvperfr1a2bs0gd'
        cur = '/dev/mapper/dnvperf-r1a2b-w0d1'
        for n in range(2):                  # kstack.KernelStack.rebuild, twice
            m.run([K._step('fail-%d' % n, '%s failed and removed' % cur,
                           [['cmd', 'mdadm', '--manage', md, '--fail', cur],
                            ['cmd', 'mdadm', '--manage', md, '--remove', cur]])])
            m.run(K.rebuild_steps(self.c, 2, rate_kib_s=None if n == 0 else 512000, n=n))
            cur = '/dev/mapper/dnvperf-r1a2b-w0dn2r%d' % n
        self.assertEqual(m.md[md], {'/dev/mapper/dnvperf-r1a2b-w0d0', cur})
        m.teardown()
        self.assertFalse(os.path.exists(self.reg))
        self.assertEqual((m.dm, m.md, m.sb), (set(), {}, set()))

    def test_a_bring_up_that_fails_before_the_md_create(self):
        m = self.machine(fail_at=['mdadm', '--create'])
        with self.assertRaises(K.KstackError):
            m.run(K.build_steps(self.c))
        down = self.machine()
        down.dm, down.tables = set(m.dm), dict(m.tables)
        down.teardown()
        self.assertFalse(os.path.exists(self.reg))
        self.assertEqual(down.dm, set())


class Executor(unittest.TestCase):

    def test_placeholders(self):
        with tempfile.TemporaryDirectory() as d:
            ex = FakeExecutor(os.path.join(d, 'kstack.json'), {'blockdev': '8388608'})
            ex.doc['vars']['leg0d0'] = '/dev/nvme5n1'
            self.assertEqual(ex.resolve('0 {sectors:{leg0d0}} linear {leg0d0} 0'),
                             '0 8388608 linear /dev/nvme5n1 0')
            self.assertEqual(ex.ran[-1], ['blockdev', '--getsz', '/dev/nvme5n1'])
            self.assertEqual(ex.resolve('{lwm:/dev/x}'), str(8388608 // 2048 // 2))
            with self.assertRaises(K.KstackError):
                ex.resolve('{nothing}')

    def test_registry_up_and_down(self):
        with tempfile.TemporaryDirectory() as d:
            reg = os.path.join(d, 'run', 'kstack.json')
            a, b = os.path.join(d, 'a'), os.path.join(d, 'a', 'b')
            steps = [K._step('one', 'dir a', [['mkdir', a], ['capture', 'v', 'echo']],
                             [['rmdir', a]]),
                     K._step('two', 'dir b', [['mkdir', b], ['write', os.path.join(b, 'x'), '1']],
                             [['cmd', 'true'], ['rm', os.path.join(b, 'x')], ['rmdir', b]])]
            ex = FakeExecutor(reg, {'echo': '/dev/loop7'})
            ex.run(steps)
            with open(reg) as f:
                doc = json.load(f)
            self.assertEqual([s['state'] for s in doc['steps']], ['done', 'done'])
            self.assertEqual(doc['vars'], {'v': '/dev/loop7'})
            again = FakeExecutor(reg)             # kernel.py --clean in a new process
            again.teardown()
            self.assertFalse(os.path.exists(a))
            self.assertFalse(os.path.exists(reg))
            self.assertEqual(again.ran, [['true']])
            self.assertFalse(os.path.exists(b))

    def test_failed_undo_stops_and_names_what_is_left(self):
        with tempfile.TemporaryDirectory() as d:
            reg = os.path.join(d, 'kstack.json')
            steps = [K._step('one', 'x', [['cmd', 'make', '1']], [['cmd', 'unmake', '1']]),
                     K._step('two', 'y', [['cmd', 'make', '2']], [['cmd', 'unmake', '2']])]
            FakeExecutor(reg).run(steps)
            ex = FakeExecutor(reg, fail=['unmake', '1'])
            with self.assertRaises(K.KstackError) as cm:
                ex.teardown()
            self.assertIn('left: one', str(cm.exception))
            # tried UNDO_TRIES times, udevadm settle between
            self.assertEqual(ex.ran.count(['unmake', '1']), K.UNDO_TRIES)
            self.assertEqual(ex.ran.count(['udevadm', 'settle', '--timeout=10']),
                             K.UNDO_TRIES - 1)
            with open(reg) as f:
                self.assertEqual([s['id'] for s in json.load(f)['steps']], ['one'])

    def test_a_pending_step_may_not_have_happened(self):
        with tempfile.TemporaryDirectory() as d:
            reg = os.path.join(d, 'kstack.json')
            ex = FakeExecutor(reg, fail=['make'])
            with self.assertRaises(K.KstackError):
                ex.run([K._step('one', 'x', [['cmd', 'make']], [['cmd', 'make', 'undo']])])
            with open(reg) as f:
                self.assertEqual(json.load(f)['steps'][0]['state'], 'pending')
            FakeExecutor(reg, fail=['make']).teardown()
            self.assertFalse(os.path.exists(reg))

    def test_a_pending_step_tries_every_undo_action(self):
        """pm made, the create of pd failed: the undo's remove of pd fails, the remove of pm
        must still run."""
        with tempfile.TemporaryDirectory() as d:
            reg = os.path.join(d, 'kstack.json')
            ex = FakeExecutor(reg, fail=['dmsetup', 'create', 'pd'])
            st = K._step('concat-0', 'x', [['cmd', 'dmsetup', 'create', 'pm'],
                                           ['cmd', 'dmsetup', 'create', 'pd']],
                         [['cmd', 'dmsetup', 'remove', 'pd'], ['cmd', 'dmsetup', 'remove', 'pm']])
            with self.assertRaises(K.KstackError):
                ex.run([st])
            down = FakeExecutor(reg, fail=['dmsetup', 'remove', 'pd'])
            down.teardown()
            self.assertIn(['dmsetup', 'remove', 'pm'], down.ran)
            self.assertFalse(os.path.exists(reg))

    def test_a_transient_failure_is_tried_again(self):
        """A dmsetup remove that fails once (udev's probe holds the device) is
        tried again after udevadm settle."""
        with tempfile.TemporaryDirectory() as d:
            reg = os.path.join(d, 'kstack.json')
            FakeExecutor(reg).run([K._step('one', 'x', [['cmd', 'dmsetup', 'create', 'a']],
                                           [K._dm_remove('a')])])
            ex = OnceFailing(reg, ['dmsetup', 'remove', '--retry', 'a'])
            ex.teardown()
            self.assertEqual(ex.ran.count(['dmsetup', 'remove', '--retry', 'a']), 2)
            self.assertFalse(os.path.exists(reg))

    def test_a_later_clean_goes_on_from_the_failed_action(self):
        with tempfile.TemporaryDirectory() as d:
            reg = os.path.join(d, 'kstack.json')
            FakeExecutor(reg).run([K._step('md', 'x', [['cmd', 'mdadm', '--create', 'm']],
                                           [['cmd', 'mdadm', '--stop', 'm'],
                                            ['cmd', 'mdadm', '--zero-superblock', 'w0']])])
            with self.assertRaises(K.KstackError):
                FakeExecutor(reg, fail=['mdadm', '--zero-superblock']).teardown()
            again = FakeExecutor(reg)
            again.teardown()
            self.assertEqual(again.ran, [['mdadm', '--zero-superblock', 'w0']])

    def test_change_refusal(self):
        """Kernel objects only with the role perf, never on a WSL2 kernel."""
        ok = 'roles=blobstore,mirror,perf\nhugepages=9728\n'
        self.assertIsNone(K.change_refusal(ok, '6.17.0-1004-aws\n'))
        self.assertIn('WSL2', K.change_refusal(ok, '6.18.58.1-microsoft-standard-WSL2\n'))
        self.assertIn('role perf', K.change_refusal('roles=blobstore,mirror\n', '6.17.0\n'))
        self.assertIn('does not exist', K.change_refusal(None, '6.17.0\n'))

    def test_a_discard_layout_with_the_smoke_only_on_a_kernel_of_its_own(self):
        """A layout whose numbers are discarded asks for the kernel stack on loop devices: the
        layout check lets it pass, and the executor's guard decides on the machine: refused on a
        WSL2 kernel (the lane's, shared with the build host), accepted on a kernel of its own
        with the role perf."""
        from unittest import mock
        from dnvperf import layout as L, matrix as M
        lay = L.load(os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..',
                                  'layouts', 'lane.json'))
        lay['kernel_stack']['mode'] = 'smoke'
        self.assertTrue(L.discards(lay))
        self.assertEqual(L.problems(lay, M.MATRICES), [])
        self.assertIsNone(M.skip_reason(M.BY_NAME['kernel'], 'smoke'))
        with tempfile.TemporaryDirectory() as d:
            mk, rel = os.path.join(d, 'marker'), os.path.join(d, 'osrelease')
            with open(mk, 'w') as f:
                f.write('roles=blobstore,mirror,perf\nhugepages=4096\n')
            saved = (K.MARKER, K.OSRELEASE)
            K.MARKER, K.OSRELEASE = mk, rel
            try:
                with mock.patch('os.geteuid', return_value=0):
                    for release, refused in (('6.18.58.1-microsoft-standard-WSL2\n', True),
                                             ('6.17.0-1004-aws\n', False)):
                        with open(rel, 'w') as f:
                            f.write(release)
                        if refused:
                            with self.assertRaises(K.KstackError) as cm:
                                K.Executor.guard(changes=True)
                            self.assertIn('WSL2', str(cm.exception))
                        else:
                            self.assertIsNone(K.Executor.guard(changes=True))
            finally:
                K.MARKER, K.OSRELEASE = saved

    def test_a_refused_bring_up_leaves_nothing_to_undo(self):
        """The guard refuses (a WSL2 kernel) before the first step: no registry was written,
        so the teardown that follows (kstack.KernelStack.down from the runner's finally) has
        nothing to undo and reports nothing left (no FileNotFoundError taken for a
        leftover)."""
        from unittest import mock
        from dnvperf.stacks import kstack

        class Guarded(K.Executor):        # the real guard; no command may run
            def _sh(self, argv, timeout=None, capture=False):
                raise AssertionError('ran %s' % argv)
        with tempfile.TemporaryDirectory() as d:
            mk, rel = os.path.join(d, 'marker'), os.path.join(d, 'osrelease')
            with open(mk, 'w') as f:
                f.write('roles=blobstore,mirror,perf\n')
            with open(rel, 'w') as f:
                f.write('6.18.58.1-microsoft-standard-WSL2\n')
            reg = os.path.join(d, 'r1c12', 'kstack.json')
            saved = (K.MARKER, K.OSRELEASE)
            K.MARKER, K.OSRELEASE = mk, rel
            try:
                with mock.patch('os.geteuid', return_value=0):
                    ex = Guarded(reg, log=lambda m: None)
                    files = [{'file': os.path.join(d, 'dn%d.img' % i)} for i in range(1, 5)]
                    with self.assertRaises(K.KstackError):
                        ex.run(K.build_steps(cfg(mode='smoke', backing=files, volume=GiB,
                                                 data=2 * GiB)))
                    self.assertFalse(os.path.exists(reg))
                    ex.teardown()                       # nothing made: no error
                    st = kstack.KernelStack.__new__(kstack.KernelStack)
                    st.ex, st.kcfg, st.run_id = ex, {'backing': files}, 'r1c12'
                    st.disconnect = lambda: []
                    with mock.patch('subprocess.run', return_value=mock.Mock(stdout='')):
                        self.assertEqual(st.down(), [])
            finally:
                K.MARKER, K.OSRELEASE = saved

    def test_the_setup_role_checks_every_module_the_stack_loads(self):
        """scripts/vm/setup.sh --roles perf adds the kernel's extra modules package when any
        module the stack loads is missing, not only nvmet_tcp."""
        import re
        root = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..')
        with open(os.path.join(root, 'scripts', 'vm', 'setup.sh')) as f:
            text = f.read()
        m = re.search(r'for m in ([a-z0-9_ ]+); do\n\t\t\[\[ -d /sys/module/\$m \]\]', text)
        self.assertIsNotNone(m)
        self.assertEqual(tuple(m.group(1).split()), K.MODULES)

    def test_main_plan_prints_and_runs_nothing(self):
        import io
        import contextlib
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            self.assertEqual(K.main(['--plan', '--legs', '2', '--slices', '1']), 0)
        self.assertIn('mdadm --create /dev/md/dnvperfplan1s0gd', buf.getvalue())


if __name__ == '__main__':
    unittest.main()
