# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.host's pure parts: the parsers, the kernel-log classifier, Sysfs over
a fake tree in a temporary folder, the argv of nvme connect, the SPDK host's attach calls with
the transport replaced. No command runs, no device or socket is opened."""

import errno
import os
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import host as h  # noqa: E402
from dnvlab import model, names  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402

NQN = 'nqn.2026-12.io.dnvlab:p1'


def _w(root, rel, text):
    path = os.path.join(root, rel)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, 'w') as f:
        f.write(text + '\n')


class Parsers(unittest.TestCase):
    def test_address(self):
        self.assertEqual(h.parse_address('traddr=127.0.0.1,trsvcid=4420,src_addr=127.0.0.11'),
                         {'traddr': '127.0.0.1', 'trsvcid': '4420', 'src_addr': '127.0.0.11'})
        self.assertEqual(h.parse_address('traddr=127.0.0.21 trsvcid=4430'),
                         {'traddr': '127.0.0.21', 'trsvcid': '4430'})
        self.assertEqual(h.parse_address(''), {})
        self.assertEqual(h.parse_address(None), {})

    def test_names(self):
        self.assertEqual(h.parse_ctrl_name('nvme4'), 4)
        self.assertIsNone(h.parse_ctrl_name('nvme4n1'))
        self.assertEqual(h.parse_head_name('nvme3n12'), (3, 12))
        self.assertIsNone(h.parse_head_name('nvme3c4n1'))
        self.assertEqual(h.parse_path_name('nvme3c4n1'), (3, 4, 1))
        self.assertIsNone(h.parse_path_name('nvme3n1'))
        self.assertIsNone(h.parse_head_name(None))

    def test_norm(self):
        self.assertEqual(h.norm_hex('0A1B2C3D-0000-4000-8000-00000000ABCD'),
                         '0a1b2c3d000040008000' + '00000000abcd')
        self.assertEqual(h.norm_ana('non_optimized'), 'non-optimized')
        self.assertEqual(h.norm_ana(' Optimized\n'), 'optimized')
        self.assertEqual(h.norm_ana(None), '')

    def test_list_subsys_v2(self):
        obj = [{'HostNQN': names.KERNEL_HOST_NQN, 'HostID': 'x', 'Subsystems': [
            {'Name': 'nvme-subsys3', 'NQN': NQN, 'IOPolicy': 'numa', 'Paths': [
                {'Name': 'nvme3', 'Transport': 'tcp', 'State': 'live', 'ANAState': 'optimized',
                 'Address': 'traddr=127.0.0.1,trsvcid=4420,src_addr=127.0.0.1'},
                {'Name': 'nvme4', 'Transport': 'tcp', 'State': 'live',
                 'ANAState': 'inaccessible', 'Address': 'traddr=127.0.0.1,trsvcid=4430'}]}]}]
        out = h.parse_list_subsys(obj)
        self.assertEqual(len(out), 1)
        self.assertEqual(out[0]['nqn'], NQN)
        self.assertEqual(out[0]['hostnqn'], names.KERNEL_HOST_NQN)
        self.assertEqual([(p['name'], p['address']['trsvcid'], p['ana_state'])
                          for p in out[0]['paths']],
                         [('nvme3', '4420', 'optimized'), ('nvme4', '4430', 'inaccessible')])

    def test_list_subsys_v1(self):
        obj = {'Subsystems': [{'Name': 'nvme-subsys0', 'NQN': NQN},
                              {'Paths': [{'Name': 'nvme0', 'Transport': 'tcp', 'State': 'live',
                                          'Address': 'traddr=127.0.0.1 trsvcid=4420'}]}]}
        out = h.parse_list_subsys(obj)
        self.assertEqual([(s['nqn'], [p['name'] for p in s['paths']]) for s in out],
                         [(NQN, ['nvme0'])])
        self.assertIsNone(out[0]['paths'][0]['ana_state'])

    def test_connect_args(self):
        hid = names.nvme_host_id(names.KERNEL_HOST_NQN)
        self.assertEqual(
            h.connect_args(NQN, '127.0.0.1', 4430, names.KERNEL_HOST_NQN, hid),
            ['nvme', 'connect', '-t', 'tcp', '-a', '127.0.0.1', '-s', '4430', '-n', NQN, '-q',
             names.KERNEL_HOST_NQN, '-I', hid, '--reconnect-delay=1', '--ctrl-loss-tmo=600'])
        a = h.connect_args(NQN, '127.0.0.12', 4430, 'q', 'i', host_traddr='127.0.0.1',
                           ctrl_loss_tmo=None, reconnect_delay=None)
        self.assertEqual(a[-2:], ['-w', '127.0.0.1'])

    def test_capacity_exceeded(self):
        self.assertTrue(h.capacity_exceeded({'status': 'failed', 'nvme_sct': 0, 'nvme_sc': 0x81}))
        self.assertFalse(h.capacity_exceeded({'status': 'failed', 'nvme_sct': 3, 'nvme_sc': 2}))
        self.assertFalse(h.capacity_exceeded({'status': 'success', 'nvme_sct': 0, 'nvme_sc': 0}))
        self.assertFalse(h.capacity_exceeded({'status': 'timeout'}))
        self.assertFalse(h.capacity_exceeded(None))

    def test_errno_in_text(self):
        self.assertEqual(h.errno_in_text('blkdiscard: BLKDISCARD: /dev/nvme3n1 ioctl failed: '
                                         'Operation not supported'), errno.EOPNOTSUPP)
        self.assertEqual(h.errno_in_text('write: No space left on device'), errno.ENOSPC)
        self.assertIsNone(h.errno_in_text('all good'))
        r = h.CmdResult(['x'], 1, '', 'could not add new controller: Input/output error', 1.0)
        self.assertEqual(r.errno, errno.EIO)
        self.assertFalse(r.ok)
        self.assertIn('rc 1', r.text())


class KernelLog(unittest.TestCase):
    def test_parse_kmsg(self):
        r = h.parse_kmsg(b'6,1234,5678901,-;nvme nvme3: new ctrl: NQN "x", addr 127.0.0.1:4420\n'
                         b' SUBSYSTEM=nvme\n DEVICE=c242:3\n')
        self.assertEqual((r.level, r.facility, r.seq, r.usec, r.flags), (6, 0, 1234, 5678901, '-'))
        self.assertEqual(r.msg, 'nvme nvme3: new ctrl: NQN "x", addr 127.0.0.1:4420')
        r = h.parse_kmsg(b'12,77,99,c,more;dnvlab mark dnvlab-abc step 1\n')
        self.assertEqual((r.level, r.facility, r.seq), (4, 1, 77))
        self.assertIsNone(h.parse_kmsg(b'garbage without separator'))
        self.assertIsNone(h.parse_kmsg(b'x,y,z;msg'))

    def test_classify(self):
        cases = [
            ('nvme3n1: I/O Cmd(0x1) @ LBA 2048, 8 blocks, Capacity Exceeded '
             '(sct 0x0 / sc 0x81) DNR',
             h.KLOG_NO_SPACE),
            ('nvme3n1: I/O Cmd(0x1) @ LBA 2048, 8 blocks, I/O Error (sct 0x0 / sc 0x81) DNR',
             h.KLOG_NO_SPACE),
            ('critical space allocation error, dev nvme3n1, sector 16384 op 0x1:(WRITE) '
             'flags 0x8800',
             h.KLOG_NO_SPACE),
            ('nvme3n1: I/O Cmd(0x1) @ LBA 0, 8 blocks, ANA Inaccessible (sct 0x3 / sc 0x2)',
             h.KLOG_PATH),
            ('nvme nvme4: starting error recovery', h.KLOG_PATH),
            ('nvme nvme4: Reconnecting in 1 seconds...', h.KLOG_PATH),
            ('nvme nvme4: failed to connect socket: -111', h.KLOG_PATH),
            # a command held at a target for io_timeout on an IO queue: never a path line
            ('nvme nvme4: I/O tag 12 (100c) type 4 opcode 0x1 (Write) QID 2 timeout',
             h.KLOG_IO_TIMEOUT),
            ('nvme nvme4: I/O tag 3 (3003) opcode 0x2 (Read) QID 11 timeout, aborting',
             h.KLOG_IO_TIMEOUT),
            # the admin queue's (the keep-alive seen on the lane): a path line
            ('nvme nvme1: I/O tag 0 (0000) type 4 opcode 0x18 (Admin Cmd) QID 0 timeout',
             h.KLOG_PATH),
            ('block nvme3n1: no usable path - requeuing I/O', h.KLOG_PATH),
            # takeover on the lane: a readahead read (udev's probe) in flight on the killed
            # primary's path; no application saw it fail: a path line
            ('I/O error, dev nvme0c0n1, sector 392320 op 0x0:(READ) flags 0x2080700 phys_seg '
             '16 prio class 2', h.KLOG_PATH),
            # the same without REQ_RAHEAD, or on the head, or a write: I/O errors
            ('I/O error, dev nvme0c0n1, sector 392320 op 0x0:(READ) flags 0x2000700 phys_seg '
             '16 prio class 2', h.KLOG_IO_ERROR),
            ('I/O error, dev nvme0n1, sector 392320 op 0x0:(READ) flags 0x80700 phys_seg 16 '
             'prio class 2', h.KLOG_IO_ERROR),
            ('I/O error, dev nvme0c0n1, sector 8 op 0x1:(WRITE) flags 0x2080700 phys_seg 1 '
             'prio class 2', h.KLOG_IO_ERROR),
            # takeover (d) on the lane: a path's keep-alive got no answer (every packet of its
            # CN dropped); the kernel then recovers the controller
            ('nvme nvme4: failed nvme_keep_alive_end_io error=10', h.KLOG_PATH),
            # host_cut on the lane: fast_io_fail_tmo ran out, then the head fails the IO
            ('nvme nvme0: failfast expired', h.KLOG_PATH),
            ('block nvme0n1: no available path - failing I/O', h.KLOG_IO_ERROR),
            ('I/O error, dev nvme3n1, sector 0 op 0x1:(WRITE) flags 0x8800 phys_seg 1',
             h.KLOG_IO_ERROR),
            ('Buffer I/O error on dev nvme3n1, logical block 5, lost async page write',
             h.KLOG_IO_ERROR),
            ('nvme3n1: I/O Cmd(0x1) @ LBA 0, 8 blocks, Internal Error (sct 0x0 / sc 0x6)',
             h.KLOG_IO_ERROR),
            ('nvme nvme4: Removing ctrl: NQN "%s"' % NQN, h.KLOG_REMOVED),
            ('nvme nvme3: ANA group 1: inaccessible.', h.KLOG_ANA),
            ('nvme nvme3: new ctrl: NQN "%s", addr 127.0.0.1:4420' % NQN, h.KLOG_INFO),
            ('nvme nvme3: creating 8 I/O queues.', h.KLOG_INFO),
            ('nvme nvme3: mapped 8/0/0 default/read/poll queues.', h.KLOG_INFO),
            ('dnvlab mark dnvlab-1 before nvme reset timeout', h.KLOG_INFO),
            ('nvme_fabrics: Connect Invalid Host, hostnqn "x"', h.KLOG_OTHER),
            ('e1000: link up', None),
            ('nvme nvme3: Shutdown timeout set to 10 seconds', h.KLOG_INFO),
            ('nvme nvme3: Connect command failed, error wo/DNR bit: 6', h.KLOG_PATH),
            # printk's rate-limit notice: its count is of an earlier interval's calls
            ('nvme_log_error: 6 callbacks suppressed', h.KLOG_INFO),
            ('nvme_log_error: error 6 callbacks suppressed now', h.KLOG_OTHER),
        ]
        for msg, want in cases:
            self.assertEqual(h.classify_kernel_line(msg), want, msg)

    def test_findings(self):
        f = h.kernel_findings(['nvme nvme3: creating 8 I/O queues.',
                               'critical space allocation error, dev nvme3n1, sector 8',
                               'nvme nvme4: starting error recovery', 'unrelated'])
        self.assertEqual(set(f), set(h.KLOG_CATEGORIES))
        self.assertEqual(len(f[h.KLOG_NO_SPACE]), 1)
        self.assertEqual(h.kernel_errors(f), ['nvme nvme4: starting error recovery'])


class FakeSysfs(unittest.TestCase):
    """Subsystem 3 (NQN) with controllers nvme3 (CN A, optimized) and nvme4 (CN B,
    inaccessible), head nvme3n1 for nsid 2 (the head instance is not the nsid); subsystem 5
    of another NQN; a controller of another host."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        r = self.root = self.tmp.name
        _w(r, 'module/nvme_core/parameters/multipath', 'Y')
        _w(r, 'class/nvme-subsystem/nvme-subsys3/subsysnqn', NQN)
        _w(r, 'class/nvme-subsystem/nvme-subsys3/iopolicy', 'numa')
        os.makedirs(os.path.join(r, 'class/nvme-subsystem/nvme-subsys3/nvme3'))
        os.makedirs(os.path.join(r, 'class/nvme-subsystem/nvme-subsys3/nvme4'))
        _w(r, 'class/nvme-subsystem/nvme-subsys5/subsysnqn', 'nqn.2026-12.io.dnvlab:other')
        for c, port, cntlid, host in ((3, 4420, 10003, names.KERNEL_HOST_NQN),
                                      (4, 4430, 15001, names.KERNEL_HOST_NQN),
                                      (7, 4420, 10004, 'nqn.other:host')):
            d = 'class/nvme/nvme%d/' % c
            _w(r, d + 'subsysnqn', NQN)
            _w(r, d + 'transport', 'tcp')
            _w(r, d + 'address', 'traddr=127.0.0.1,trsvcid=%d,src_addr=127.0.0.1' % port)
            _w(r, d + 'state', 'live')
            _w(r, d + 'cntlid', str(cntlid))
            _w(r, d + 'serial', '0000000000000013')
            _w(r, d + 'model', 'dnv')
            _w(r, d + 'hostnqn', host)
        _w(r, 'block/nvme3n1/nsid', '2')
        _w(r, 'block/nvme3n1/uuid', '0a1b2c3d-0000-4000-8000-00000000abcd')
        _w(r, 'block/nvme3n1/nguid', '11112222-3333-4444-5555-666677778888')
        _w(r, 'block/nvme3n1/size', str(2 * 1024 * 1024))
        _w(r, 'block/nvme3n1/queue/write_cache', 'write through')
        _w(r, 'block/nvme3n1/queue/max_sectors_kb', '4096')
        _w(r, 'block/nvme3n1/queue/logical_block_size', '4096')
        for c, ana in ((3, 'optimized'), (4, 'inaccessible')):
            d = 'block/nvme3c%dn1/' % c
            _w(r, d + 'nsid', '2')
            _w(r, d + 'ana_state', ana)
            _w(r, d + 'ana_grpid', '2')
            _w(r, d + 'queue/write_cache', 'write through')
        _w(r, 'block/nvme5n1/nsid', '2')         # another subsystem's head
        _w(r, 'block/sda/size', '100')
        self.s = h.Sysfs(r)

    def tearDown(self):
        self.tmp.cleanup()

    def test_subsystems_and_ctrls(self):
        self.assertTrue(self.s.multipath())
        sub = self.s.subsystem(NQN)
        self.assertEqual((sub['name'], sub['instance'], sub['ctrls']), ('nvme-subsys3', 3,
                                                                         ['nvme3', 'nvme4']))
        self.assertIsNone(self.s.subsystem('nqn.none'))
        self.assertEqual([c['name'] for c in self.s.ctrls(NQN)], ['nvme3', 'nvme4', 'nvme7'])
        mine = self.s.ctrls(NQN, hostnqn=names.KERNEL_HOST_NQN)
        self.assertEqual([(c['name'], c['trsvcid'], c['cntlid']) for c in mine],
                         [('nvme3', 4420, 10003), ('nvme4', 4430, 15001)])
        self.assertIsNone(self.s.ctrl('nvme9'))

    def test_head_by_nsid(self):
        hd = self.s.head(NQN, 2)
        self.assertEqual((hd['name'], hd['dev'], hd['nsid'], hd['size_bytes']),
                         ('nvme3n1', '/dev/nvme3n1', 2, 1 << 30))
        self.assertEqual(hd['queue']['write_cache'], 'write through')
        self.assertEqual(hd['queue']['max_sectors_kb'], 4096)
        self.assertEqual([(p['name'], p['ctrl'], p['trsvcid'], p['ana_state'], p['ana_grpid'],
                           p['cntlid']) for p in hd['paths']],
                         [('nvme3c3n1', 'nvme3', 4420, 'optimized', 2, 10003),
                          ('nvme3c4n1', 'nvme4', 4430, 'inaccessible', 2, 15001)])
        self.assertIsNone(self.s.head(NQN, 1))
        self.assertEqual(self.s.heads('nqn.none'), [])

    def test_kernel_host_reads(self):
        kh = h.KernelHost(sysfs=self.root, kmsg=os.path.join(self.root, 'kmsg'))
        self.assertEqual(kh.host_id, names.nvme_host_id(names.KERNEL_HOST_NQN))
        self.assertEqual(kh.device(NQN, 2), '/dev/nvme3n1')
        self.assertEqual(kh.ana_by_port(NQN, 2), {4420: 'optimized', 4430: 'inaccessible'})
        self.assertEqual(kh.ana(NQN, 2)[('127.0.0.1', 4430)], 'inaccessible')
        self.assertEqual(kh.ctrl_at(NQN, '127.0.0.1', 4430)['name'], 'nvme4')
        ident = kh.identity(NQN, 2)
        self.assertEqual(h.norm_hex(ident['nguid']), '11112222333344445555666677778888')
        self.assertEqual([p['serial'] for p in ident['paths']], ['0000000000000013'] * 2)
        self.assertEqual(kh.wait_ana(NQN, 2, {'4420': 'optimized'}, timeout=0.1)[4420],
                         'optimized')
        with self.assertRaises(h.HostError):
            kh.device(NQN, 7)
        self.assertEqual(kh.close(), [])        # nothing connected: nothing to disconnect
        # every controller of exactly this host NQN (an earlier case's, at a case's start)
        self.assertEqual([c['name'] for c in kh.leftovers()], ['nvme3', 'nvme4'])
        other = h.KernelHost(nqn='nqn.other:host', sysfs=self.root)
        self.assertEqual([c['name'] for c in other.leftovers()], ['nvme7'])

    def test_multipath_off(self):
        _w(self.root, 'module/nvme_core/parameters/multipath', 'N')
        kh = h.KernelHost(sysfs=self.root)
        with self.assertRaises(h.HostError):
            kh.require_multipath()


class Buffers(unittest.TestCase):
    def test_aligned_buffer_on_a_file(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, 'f')
            with open(path, 'wb') as f:
                f.truncate(64 * 1024)
            buf = h.AlignedBuffer(8192)
            self.assertEqual(buf.size % h.PAGE_SIZE, 0)
            buf.put(0, b'\xab' * 8192)
            fd = h.open_dev(path, write=True, direct=False)
            try:
                self.assertEqual(buf.pwrite(fd, 8192, 4096), 8192)
                self.assertEqual(h.dev_block_size(fd), h.BLOCK_SIZE)
                self.assertEqual(h.dev_size(fd), 64 * 1024)
                buf.put(0, bytes(8192))
                self.assertEqual(h.pread_exact(fd, buf, 4096, 8192), b'\xab' * 8192)
                with self.assertRaises(OSError):
                    h.pread_exact(fd, buf, 60 * 1024, 8192)     # past the end: short
            finally:
                os.close(fd)
                buf.close()
            p = h.write_probe(path, 0, b'\x01' * 4096, direct=False)
            self.assertTrue(p['ok'])
            self.assertFalse(p['no_space'])


class Spdk(unittest.TestCase):
    def test_attach_pool(self):
        with tempfile.TemporaryDirectory() as d:
            r = model.Record(os.path.join(d, 'etcd.json'), creation_epoch=1765000000)
            for i in range(3):
                r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.1', '/img/dn%d' % i, 4 * sz.GiB)
            r.add_cn('cn_a', 4420, '127.0.0.11')
            r.add_cn('cn_b', 4430, '127.0.0.12')
            p = r.create_pool('p1', ['cn_a', 'cn_b'])
            ss = r.add_subsystem(p, hosts=[names.SPDK_HOST_NQN])
            client = mock.Mock()
            sh = h.SpdkHost(client)
            name = sh.attach_pool(r, p)
            self.assertEqual(name, 'h' + names.hex16(p.id) + names.hex16(ss.id))
            calls = client.bdev_nvme_attach_controller.call_args_list
            self.assertEqual([c.args for c in calls], [(name, '127.0.0.11', 4420, ss.nqn),
                                                       (name, '127.0.0.12', 4430, ss.nqn)])
            for c in calls:
                self.assertEqual(c.kwargs, {'hostnqn': names.SPDK_HOST_NQN,
                                            'multipath': 'multipath',
                                            'ctrlr_loss_timeout_sec': -1,
                                            'reconnect_delay_sec': 1})
            sh.attach_pool(r, p)                 # paths already there: no new call
            self.assertEqual(client.bdev_nvme_attach_controller.call_count, 2)
            self.assertEqual(sh.bdev_name(p.id, ss.id, 1), name + 'n1')
            # close waits until the detached controller is no longer listed
            client.get_nvme_controller.side_effect = [{'name': name}, {'name': name}, None]
            self.assertEqual(sh.close(), [])
            client.bdev_nvme_detach_controller.assert_called_once_with(name)
            self.assertEqual(client.get_nvme_controller.call_count, 3)

    def test_close_reports_a_controller_that_stays(self):
        client = mock.Mock()
        client.get_nvme_controller.return_value = {'name': 'hx'}
        sh = h.SpdkHost(client)
        sh.attached['hx'] = {'nqn': 'n', 'paths': []}
        probs = sh.close(gone_s=0.2)
        self.assertEqual(len(probs), 1)
        self.assertIn('still listed', probs[0])

    def test_write_no_space(self):
        client = mock.Mock()
        client.call.return_value = {'status': 'failed', 'nvme_sct': 0, 'nvme_sc': 0x81}
        res = h.SpdkHost(client).write('h0000000000000013n1', 2048, 1, 7)
        self.assertTrue(res['no_space'])
        client.call.assert_called_once_with('dnvtest_io', {
            'bdev': 'h0000000000000013n1', 'op': 'write', 'offset_blocks': 2048,
            'num_blocks': 1, 'seed': 7, 'timeout_ms': 30000})


if __name__ == '__main__':
    unittest.main()
