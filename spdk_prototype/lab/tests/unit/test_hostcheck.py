# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.hostcheck's pure parts: the kernel log's verdict over classified lines,
the path changes of a sampler, the SPDK host's io_paths, the write-cache check, the host's NVMe
parameters from a sysfs folder, the fresh-cluster writer's plan, journal and verdict, the
default ranges of a namespace. No device, no kernel."""

import os
import sys
import tempfile
import threading
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import host as lhost, hostcheck as hc  # noqa: E402


class KernelLog(unittest.TestCase):
    LINES = [
        'nvme nvme3: failed to connect socket: -111',
        'nvme nvme3: Reconnecting in 1 seconds...',
        'nvme nvme2: ANA group 1: optimized.',
        'nvme nvme4: new ctrl: NQN "nqn.2026-12.io.dnvlab:p1", addr 127.0.0.1:4430',
        'nvme nvme3: removing ctrl: NQN "nqn.2026-12.io.dnvlab:p1"',
        'dnvlab mark dnvlab-abc hc takeover',
    ]

    def test_a_failover_is_clean(self):
        f = lhost.kernel_findings(self.LINES)
        v = hc.klog_verdict(f)
        self.assertEqual(v['problems'], [])
        self.assertEqual(v['counts'][lhost.KLOG_PATH], 2)
        self.assertEqual(v['counts'][lhost.KLOG_ANA], 1)
        self.assertEqual(v['counts'][lhost.KLOG_REMOVED], 1)
        self.assertIn(lhost.KLOG_PATH, v['first'])

    def test_io_errors_and_others(self):
        lines = self.LINES + ['I/O error, dev nvme2n1, sector 8 op 0x1:(WRITE) flags 0x8800',
                              'nvme nvme2: something odd failed in a new way']
        f = lhost.kernel_findings(lines)
        self.assertTrue(f[lhost.KLOG_IO_ERROR])
        v = hc.klog_verdict(f)
        self.assertEqual(len(v['problems']), 2)
        self.assertTrue(v['problems'][0].startswith('I/O error: '))
        v = hc.klog_verdict(f, allow=[r'odd failed'], allow_io_errors=True)
        self.assertEqual(v['problems'], [])
        v = hc.klog_verdict(f, allow_io_errors=True)
        self.assertEqual([p.split(':')[0] for p in v['problems']], ['unexplained'])

    def test_io_timeouts_and_no_space(self):
        """A command an IO queue's target held for io_timeout is judged even where I/O error
        lines are allowed; the admin queue's keep-alive timeout stays a path line; a no-space
        line is judged unless the case allows it."""
        lines = self.LINES + [
            'nvme nvme4: I/O tag 12 (100c) type 4 opcode 0x1 (Write) QID 2 timeout',
            'nvme nvme1: I/O tag 0 (0000) type 4 opcode 0x18 (Admin Cmd) QID 0 timeout',
            'nvme3n1: I/O Cmd(0x1) @ LBA 9, 8 blocks, Capacity Exceeded (sct 0x0 / sc 0x81)']
        f = lhost.kernel_findings(lines)
        self.assertEqual(len(f[lhost.KLOG_IO_TIMEOUT]), 1)
        self.assertEqual(len(f[lhost.KLOG_PATH]), 3)
        self.assertEqual(len(f[lhost.KLOG_NO_SPACE]), 1)
        v = hc.klog_verdict(f, allow_io_errors=True)
        self.assertEqual([p.split(':')[0] for p in v['problems']],
                         ['IO command timed out at a target', 'no space'])
        v = hc.klog_verdict(f, allow_io_errors=True, allow_no_space=True)
        self.assertEqual(len(v['problems']), 1)
        self.assertIn('QID 2 timeout', v['problems'][0])


class Paths(unittest.TestCase):
    def test_path_changes(self):
        s = [(1.0, {4420: 'optimized', 4430: 'inaccessible'}),
             (2.0, {'4420': 'optimized', '4430': 'inaccessible'}),
             (3.0, {'4430': 'inaccessible'}),
             (4.0, {'4420': 'inaccessible', '4430': 'optimized'})]
        ch = hc.path_changes(s)
        self.assertEqual(ch[:2], [{'t': 1.0, 'port': '4420', 'from': None, 'to': 'optimized'},
                                  {'t': 1.0, 'port': '4430', 'from': None,
                                   'to': 'inaccessible'}])
        self.assertIn({'t': 3.0, 'port': '4420', 'from': 'optimized', 'to': None}, ch)
        self.assertEqual(hc.first_change_to(ch, 4430, 'optimized'), 4.0)
        self.assertIsNone(hc.first_change_to(ch, 4430, 'optimized', after=5.0))
        self.assertEqual(hc.path_changes([]), [])

    def test_spdk_paths(self):
        ans = {'poll_groups': [
            {'thread': 'a', 'io_paths': [
                {'bdev_name': 'h1n1', 'current': True, 'connected': True, 'accessible': True,
                 'transport': {'trsvcid': '4420'}},
                {'bdev_name': 'h1n1', 'current': False, 'connected': True, 'accessible': False,
                 'transport': {'trsvcid': '4430'}}]},
            {'thread': 'b', 'io_paths': [
                {'bdev_name': 'h1n1', 'current': False, 'connected': True, 'accessible': True,
                 'transport': {'trsvcid': '4420'}},
                {'bdev_name': 'h2n1', 'current': True, 'connected': False,
                 'transport': {'trsvcid': '4440'}}]}]}
        self.assertEqual(hc.spdk_paths(ans, 'h1n1'), {'4420': 'current', '4430': 'inaccessible'})
        self.assertEqual(hc.spdk_paths(ans)['4440'], 'disconnected')
        self.assertEqual(hc.spdk_paths(None), {})

    def test_write_cache(self):
        head = {'dev': '/dev/nvme1n1', 'queue': {'write_cache': 'write through'},
                'paths': [{'name': 'nvme1c1n1', 'queue': {'write_cache': 'write through'}},
                          {'name': 'nvme1c2n1', 'queue': {'write_cache': 'write back'}}]}
        self.assertEqual(hc.write_cache_problems(head),
                         ["path nvme1c2n1: write_cache 'write back'"])
        self.assertEqual(hc.write_cache_problems(None), ['no head device'])
        self.assertEqual(hc.write_cache_problems({'queue': {}, 'paths': [{'queue': {}}]}), [])


class Anatt(unittest.TestCase):
    """The SPDK host's failures at a planned handover, with the lane's timing: A's path goes
    inaccessible at 20.4 s (B's is already), the first failure 10.6 s later, the last 3.2 s
    after that, just before B's path becomes current."""

    SAMPLES = [(20.0, {'4420': 'current', '4430': 'inaccessible'}),
               (21.0, {'4420': 'inaccessible', '4430': 'inaccessible'}),
               (34.4, {'4420': 'inaccessible', '4430': 'current'})]

    def stats(self, first=31.6, last=34.2, w=2714, r=1158, sampled=None):
        return {'write_failures': w, 'read_failures': r, 'first_failure_mono': first,
                'last_failure_mono': last,
                'sampled_failures': w + r if sampled is None else sampled}

    def test_explained(self):
        why, info = hc.anatt_explains(self.stats(), self.SAMPLES,
                                      {'asymmetric_access_inaccessible': 40})
        self.assertEqual(why, [])
        self.assertEqual(info['all_inaccessible_to_first_failure_s'], 10.6)
        self.assertEqual(info['failures'], 3872)

    def test_disconnected_is_not_anatt(self):
        """A cut or dead CN's path is disconnected: bdev_nvme's ANATT never fails IO for it, so
        failures while a path is disconnected are not explained, whatever their timing."""
        cut = [(20.0, {'4420': 'current', '4430': 'inaccessible'}),
               (21.0, {'4420': 'disconnected', '4430': 'inaccessible'}),
               (34.4, {'4420': 'disconnected', '4430': 'current'})]
        why, _ = hc.anatt_explains(self.stats(), cut, {'asymmetric_access_inaccessible': 40})
        self.assertTrue(any('not inaccessible' in x for x in why), why)
        # inaccessible for 10.6 s only once the disconnected path came back inaccessible at 29:
        # 2.6 s before the first failure, too early
        back = [(20.0, {'4420': 'current', '4430': 'inaccessible'}),
                (21.0, {'4420': 'disconnected', '4430': 'inaccessible'}),
                (29.0, {'4420': 'inaccessible', '4430': 'inaccessible'}),
                (34.4, {'4420': 'inaccessible', '4430': 'current'})]
        why, _ = hc.anatt_explains(self.stats(), back, {'asymmetric_access_inaccessible': 40})
        self.assertTrue(any('below ANATT' in x for x in why), why)

    def test_codes_not_read(self):
        why, _ = hc.anatt_explains(self.stats(), self.SAMPLES, None)
        self.assertTrue(any('could not be read' in x for x in why), why)

    def test_too_early(self):
        why, _ = hc.anatt_explains(self.stats(first=25.0), self.SAMPLES, {})
        self.assertTrue(any('below ANATT' in x for x in why), why)

    def test_after_the_path_came_back(self):
        why, _ = hc.anatt_explains(self.stats(last=36.0), self.SAMPLES, {})
        self.assertTrue(any('usable again' in x for x in why), why)

    def test_other_status(self):
        why, _ = hc.anatt_explains(self.stats(), self.SAMPLES,
                                   {'asymmetric_access_inaccessible': 3,
                                    'internal_device_error': 1})
        self.assertTrue(any('other than ANA' in x for x in why), why)

    def test_unsampled_failures(self):
        why, _ = hc.anatt_explains(self.stats(sampled=100), self.SAMPLES, {})
        self.assertTrue(any('after the last status sample' in x for x in why), why)
        why, _ = hc.anatt_explains(self.stats(first=None, last=None), self.SAMPLES, {})
        self.assertTrue(why)

    def test_never_usable_or_never_back(self):
        none = [(t, {k: 'inaccessible' for k in st}) for t, st in self.SAMPLES]
        why, _ = hc.anatt_explains(self.stats(), none, {})
        self.assertTrue(any('every sample before it was all inaccessible' in x for x in why), why)
        why, _ = hc.anatt_explains(self.stats(), self.SAMPLES[:2], {})
        self.assertTrue(any('no path came back' in x for x in why), why)

    def test_codes_delta(self):
        self.assertEqual(hc.codes_delta({'asymmetric_access_inaccessible': 3},
                                        {'asymmetric_access_inaccessible': 43,
                                         'internal_device_error': 0}),
                         {'asymmetric_access_inaccessible': 40})
        self.assertIsNone(hc.codes_delta(None, {}))
        self.assertIsNone(hc.codes_delta({}, None))

    def test_spdk_failure_problems(self):
        """A load outside a HostCheck (a leg-operation case's phase across a takeover): its
        failures are the ANATT and nothing else, and every other check of the load still
        holds."""
        st = dict(self.stats(), ios=90000, violations=0, journal_errors=0, submit_failures=0)
        codes = {'asymmetric_access_inaccessible': 40}
        why, info = hc.spdk_failure_problems(st, self.SAMPLES, codes)
        self.assertEqual(why, [])
        self.assertEqual(info['failures'], 3872)
        why, _ = hc.spdk_failure_problems(dict(st, violations=2), self.SAMPLES, codes)
        self.assertTrue(any('read violations' in x for x in why), why)
        why, _ = hc.spdk_failure_problems(dict(st, submit_failures=5), self.SAMPLES, codes)
        self.assertTrue(any('submission failures' in x for x in why), why)
        why, _ = hc.spdk_failure_problems(st, self.SAMPLES, None)
        self.assertTrue(any('could not be read' in x for x in why), why)
        # a CN killed in the phase: its qpairs' IOs aborted by SQ deletion, retried by bdev_nvme
        # as path errors; accepted here, not by the failover cases' rule (anatt_explains alone)
        codes2 = dict(codes, aborted_sq_deletion=16)
        why, info = hc.spdk_failure_problems(st, self.SAMPLES, codes2)
        self.assertEqual(why, [])
        self.assertEqual(info['path_errors'], {'aborted_sq_deletion': 16})
        why, _ = hc.anatt_explains(st, self.SAMPLES, codes2)
        self.assertTrue(any('other than ANA' in x for x in why), why)
        why, _ = hc.spdk_failure_problems(st, self.SAMPLES, dict(codes2, internal_device_error=1))
        self.assertTrue(any('other than ANA' in x for x in why), why)


class _Sampler:
    def __init__(self, spdk=(), running=True):
        self.spdk = list(spdk)
        self._running = running

    def running(self):
        return self._running


class _Meter:
    def __init__(self, first_failure):
        self.first_failure = first_failure


class _Load:
    def __init__(self, first_failure=None, w=0, r=0):
        self.meter = _Meter(first_failure)
        self.last_status = {'write_failures': w, 'read_failures': r}


class PathBack(unittest.TestCase):
    """A phase's end waits, its loads running, until the path samples show the SPDK host's path
    back after the load's first failure (the rule needs that sample, and the sampler could
    otherwise be stopped before it reads the paths again)."""

    INACC = {'4420': 'inaccessible', '4430': 'inaccessible'}
    BACK = {'4420': 'inaccessible', '4430': 'current'}

    def test_path_back_after(self):
        s = Anatt.SAMPLES
        self.assertEqual(hc.path_back_after(s, 31.6), 34.4)
        self.assertEqual(hc.path_back_after(s, 10.0), 20.0)
        self.assertIsNone(hc.path_back_after(s, 34.4))
        self.assertIsNone(hc.path_back_after(s[:2], 31.6))
        self.assertIsNone(hc.path_back_after([], 0.0))

    def test_nothing_to_wait_for(self):
        back = _Sampler([(1.0, self.INACC)])
        # no failure, failures allowed, no sampler or a stopped one: no wait
        self.assertEqual(hc.wait_spdk_path_back(back, _Load(), timeout=5.0), 0.0)
        self.assertEqual(hc.wait_spdk_path_back(back, _Load(2.0, w=10), True, timeout=5.0), 0.0)
        self.assertEqual(hc.wait_spdk_path_back(back, _Load(2.0, r=10), False, True,
                                                timeout=5.0), 0.0)
        self.assertEqual(hc.wait_spdk_path_back(back, _Load(2.0, w=10, r=1), True, True,
                                                timeout=5.0), 0.0)
        self.assertEqual(hc.wait_spdk_path_back(None, _Load(2.0, w=10), timeout=5.0), 0.0)
        self.assertEqual(hc.wait_spdk_path_back(_Sampler(running=False), _Load(2.0, w=10),
                                                timeout=5.0), 0.0)

    def test_already_back(self):
        s = _Sampler([(1.0, self.INACC), (3.0, self.BACK)])
        self.assertLess(hc.wait_spdk_path_back(s, _Load(2.0, w=10), timeout=5.0), 1.0)
        # a read failure judged although the writes are allowed
        self.assertLess(hc.wait_spdk_path_back(s, _Load(2.0, w=10, r=1), True, timeout=5.0),
                        1.0)

    def test_back_before_the_first_failure_does_not_count(self):
        s = _Sampler([(1.0, self.BACK), (1.5, self.INACC)])
        waited = hc.wait_spdk_path_back(s, _Load(2.0, w=10), timeout=0.3, poll_s=0.05)
        self.assertGreaterEqual(waited, 0.3)

    def test_waits_for_the_sample(self):
        s = _Sampler([(1.0, self.INACC)])
        t = threading.Timer(0.3, lambda: s.spdk.append((3.0, self.BACK)))
        t.start()
        try:
            waited = hc.wait_spdk_path_back(s, _Load(2.0, w=10), timeout=5.0, poll_s=0.02)
        finally:
            t.cancel()
        self.assertGreaterEqual(waited, 0.25)
        self.assertLess(waited, 2.0)

    def test_gives_up(self):
        s = _Sampler([(1.0, self.INACC)])
        waited = hc.wait_spdk_path_back(s, _Load(2.0, w=10), timeout=0.3, poll_s=0.05)
        self.assertGreaterEqual(waited, 0.3)
        self.assertLess(waited, 2.0)


class HostParams(unittest.TestCase):
    def test_from_a_sysfs_folder(self):
        with tempfile.TemporaryDirectory() as d:
            def put(rel, text):
                p = os.path.join(d, rel)
                os.makedirs(os.path.dirname(p), exist_ok=True)
                with open(p, 'w') as f:
                    f.write(text + '\n')
            put('module/nvme_core/parameters/io_timeout', '30')
            put('module/nvme_core/parameters/max_retries', '5')
            put('module/nvme_core/parameters/multipath', 'Y')
            put('class/nvme-subsystem/nvme-subsys1/subsysnqn', 'nqn.x:p1')
            put('class/nvme-subsystem/nvme-subsys1/iopolicy', 'numa')
            put('class/nvme-subsystem/nvme-subsys2/subsysnqn', 'nqn.x:p2')
            put('class/nvme/nvme3/subsysnqn', 'nqn.x:p1')
            put('class/nvme/nvme3/kato', '5')
            put('class/nvme/nvme3/state', 'live')
            put('class/nvme/nvme4/subsysnqn', 'nqn.x:p2')
            p = hc.host_params(d, nqn='nqn.x:p1')
            self.assertEqual((p['io_timeout_s'], p['io_timeout_ms'], p['max_retries'],
                              p['multipath']), (30, 30000, 5, 'Y'))
            self.assertEqual(p['subsystems'], {'nvme-subsys1': {'nqn': 'nqn.x:p1',
                                                                'iopolicy': 'numa'}})
            self.assertEqual(sorted(p['ctrls']), ['nvme3'])
            self.assertEqual((p['ctrls']['nvme3']['kato'], p['ctrls']['nvme3']['state'],
                              p['ctrls']['nvme3']['fast_io_fail_tmo']), (5, 'live', None))
            self.assertEqual(len(hc.host_params(d)['ctrls']), 2)
            empty = hc.host_params(os.path.join(d, 'none'))
            self.assertEqual((empty['io_timeout_ms'], empty['ctrls']), (None, {}))


class Fresh(unittest.TestCase):
    def test_plan(self):
        plan = hc.fresh_plan(144, 6, jobs=4)
        self.assertEqual(plan, [[144 * 256 + 5, 148 * 256 + 5], [145 * 256 + 5, 149 * 256 + 5],
                                [146 * 256 + 5], [147 * 256 + 5]])

    def test_expect(self):
        lines = ['I 37 1 100\n', 'W 37 1 100\n', 'I 293 1 101\n', 'I 549 1 102\n',
                 'F 549 1 102\n', 'R 1 1 0\n', 'garbage\n']
        self.assertEqual(hc.fresh_expect(lines), {37: ('W', 100), 293: ('I', 101),
                                                  549: ('F', 102)})

    def test_problems(self):
        expect = {5: ('W', 100), 261: ('I', 101), 517: ('F', 102), 773: ('W', 103)}
        blocks = list(range(0, 1024))
        values = {lba: 0 for lba in blocks}
        values.update({5: 100, 261: 0, 517: 102, 773: 103})
        self.assertEqual(hc.fresh_problems(expect, values, blocks), [])
        bad = dict(values)
        bad[5] = 0              # an acknowledged write lost
        bad[261] = 99           # an older seed
        bad[6] = 7              # a block never written
        bad[774] = -1           # garbage
        del bad[1000]
        probs = hc.fresh_problems(expect, bad, blocks)
        self.assertEqual(len(probs), 5)
        self.assertTrue(any('acknowledged seed 100 lost' in p for p in probs))

    def test_failed_writes(self):
        """A write the writer saw fail fails the case, though its block reads zeros (accepted by
        fresh_problems): the host may not fail IO; not when the case allows write failures."""
        ok = {'failed': 0, 'violations': 0}
        self.assertEqual(hc.fresh_failure_problems(ok, 0, []), [])
        probs = hc.fresh_failure_problems({'failed': 2, 'violations': 0}, 2, [])
        self.assertEqual(probs, ['fresh writer (P-58): 2 writes failed'])
        probs = hc.fresh_failure_problems(ok, 1, ['lba 37: [Errno 5] Input/output error'])
        self.assertEqual(len(probs), 2)
        self.assertIn('Input/output error', probs[1])
        self.assertEqual(hc.fresh_failure_problems({'failed': 2}, 2, ['x'], allowed=True), [])

    def test_one_descriptor_per_job(self):
        """Each job writes through one descriptor it opened once (a device closed after each
        write would be probed by udev again during the fault: the lane's readahead line)."""
        from unittest import mock
        opened, used, closed = [], [], []

        def fake_open(dev, write=True, direct=True):
            opened.append((dev, write, direct))
            return 100 + len(opened)

        def fake_write(dev, lba, count, journal=None, fd=None, **kw):
            used.append(fd)
            return {'ok': True}
        with tempfile.TemporaryDirectory() as d, \
                mock.patch.object(hc.lhost, 'open_dev', fake_open), \
                mock.patch.object(hc.loads, 'journaled_write', fake_write), \
                mock.patch.object(hc.os, 'close', closed.append):
            fw = hc.FreshWriter(os.path.join(d, 'j'), 10, 6, dev='/dev/nvme9n1', jobs=2,
                                pace_s=0.0)
            fw.start()
            self.assertEqual(fw.join(10.0), [])
        self.assertEqual(len(opened), 2)
        self.assertEqual(sorted(set(used)), [101, 102])
        self.assertEqual(len(used), 6)
        self.assertEqual(sorted(closed), [101, 102])

    def test_verify_over_a_journal(self):
        with tempfile.TemporaryDirectory() as d:
            j = os.path.join(d, 'fresh.journal')
            fw = hc.FreshWriter(j, 10, 2, dev='/dev/null', jobs=2)
            with open(j, 'w') as f:
                f.write('I %d 1 50\nW %d 1 50\nI %d 1 51\n' % (10 * 256 + 5, 10 * 256 + 5,
                                                              11 * 256 + 5))

            def read(lba, n):
                return [50 if lba + k == 10 * 256 + 5 else 0 for k in range(n)]
            res = fw.verify(read)
            self.assertEqual((res['acknowledged'], res['in_flight'], res['violations']),
                             (1, 1, 0))

            def read_lost(lba, n):
                return [0] * n
            self.assertEqual(fw.verify(read_lost)['violations'], 1)

    def test_default_ranges(self):
        s, k, f = hc.default_ranges(49152)          # a 192 MiB namespace
        self.assertEqual((s, k, f), ((0, 24576), (24576, 12288), (144, 48)))


if __name__ == '__main__':
    unittest.main()
