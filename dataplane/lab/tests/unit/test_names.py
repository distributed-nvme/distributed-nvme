# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.names (pure; python3 -m unittest discover -s lab/tests/unit)."""

import hashlib
import os
import re
import struct
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import names as n  # noqa: E402

C = n.cluster_id('lab', 1765000000)
UUID_RE = re.compile(r'^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')


def fnv64a_ref(data):
    h = 14695981039346656037
    for b in data:
        h = ((h ^ b) * 1099511628211) % (1 << 64)
    return h


class Ids(unittest.TestCase):
    def test_hex16(self):
        self.assertEqual(n.hex16(0), '0' * 16)
        self.assertEqual(n.hex16(0xabc), '0000000000000abc')
        self.assertEqual(n.hex16(n.UINT64_MAX), 'f' * 16)
        for bad in (-1, 1 << 64, '1', 1.0, True, None):
            with self.assertRaises(ValueError):
                n.hex16(bad)

    def test_parse_hex16_strict(self):
        self.assertEqual(n.parse_hex16('0000000000000abc'), 0xabc)
        for bad in ('000000000000ABC', '0000000000000ABC', '0x00000000000abc', '+000000000000abc',
                    '00000000000000abc', '000000000000abg', '', None, 12):
            self.assertIsNone(n.parse_hex16(bad), bad)

    def test_id_of(self):
        self.assertEqual(n.id_of(7), 7)
        self.assertEqual(n.id_of('0000000000000007'), 7)
        with self.assertRaises(ValueError):
            n.id_of('7')

    def test_fnv64a(self):
        self.assertEqual(n.fnv64a(b''), 0xcbf29ce484222325)
        self.assertEqual(n.fnv64a(b'a'), 0xaf63dc4c8601ec8c)
        self.assertEqual(n.fnv64a(b'foobar'), 0x85944171f73967e8)
        for data in (b'lab', bytes(range(256))):
            self.assertEqual(n.fnv64a(data), fnv64a_ref(data))

    def test_cluster_id(self):
        # dnv's ClusterId (model/keys.go): the name's bytes then the epoch as a big-endian uint64
        self.assertEqual(n.cluster_id('lab', 1765000000),
                         fnv64a_ref(b'lab' + struct.pack('>Q', 1765000000)))
        self.assertNotEqual(n.cluster_id('lab', 1), n.cluster_id('lab', 2))
        self.assertNotEqual(n.cluster_id('lab', 1), n.cluster_id('lab2', 1))


class Identities(unittest.TestCase):
    def test_dn_ns_identity(self):
        u, g = n.dn_ns_identity(C, 1, 6)
        d = hashlib.sha256(('dnv-ns:%016x:%016x:%016x' % (C, 1, 6)).encode()).digest()[:16]
        self.assertEqual(g, d.hex())
        self.assertEqual(u.replace('-', ''), g)
        self.assertTrue(UUID_RE.match(u))
        self.assertEqual(n.dn_ns_identity('%016x' % C, '%016x' % 1, 6), (u, g))
        self.assertNotEqual(n.dn_ns_identity(C, 1, 7), (u, g))

    def test_xfer_ns_identity(self):
        u, g = n.xfer_ns_identity(C, 1, 9)
        d = hashlib.sha256(('dnv-xfer-ns:%016x:%016x:%016x' % (C, 1, 9)).encode()).digest()[:16]
        self.assertEqual(g, d.hex())
        self.assertNotEqual(g, n.dn_ns_identity(C, 1, 9)[1])

    def test_nvme_host_id(self):
        h = n.nvme_host_id(n.KERNEL_HOST_NQN)
        d = hashlib.sha256(b'dnv-hostid:' + n.KERNEL_HOST_NQN.encode()).digest()[:16]
        self.assertEqual(h.replace('-', ''), d.hex())
        self.assertTrue(UUID_RE.match(h))

    def test_dnv_uuid(self):
        u = n.group_uuid(C, 1, 5)
        self.assertTrue(UUID_RE.match(u))
        self.assertEqual(u[14], '4')                 # version 4
        self.assertIn(u[19], '89ab')                 # RFC 4122 variant
        self.assertEqual(u, n.dnv_uuid('dnv-grp', C, 1, 5))
        self.assertNotEqual(u, n.group_uuid(C, 1, 6))
        self.assertNotEqual(u, n.dnv_uuid('dnv-other', C, 1, 5))
        raw = bytearray(hashlib.sha256(('dnv-grp:%016x:%016x:%016x' % (C, 1, 5)).encode())
                        .digest()[:16])
        raw[6] = (raw[6] & 0x0f) | 0x40
        raw[8] = (raw[8] & 0x3f) | 0x80
        self.assertEqual(u.replace('-', ''), raw.hex())

    def test_random_ns_identity(self):
        u, g = n.random_ns_identity()
        self.assertTrue(UUID_RE.match(u))
        self.assertTrue(re.match(r'^[0-9a-f]{32}$', g))
        self.assertNotEqual(n.random_ns_identity(), (u, g))

    def test_serial_cntlid(self):
        self.assertEqual(n.serial(0x13), '0000000000000013')
        self.assertLessEqual(len(n.serial(n.UINT64_MAX)), n.SERIAL_MAX)
        self.assertLessEqual(len(n.MODEL), n.MODEL_MAX)
        self.assertEqual(n.cntlid_range(0), (10000, 14999))
        self.assertEqual(n.cntlid_range(1), (15000, 19999))
        self.assertLessEqual(n.cntlid_range(7)[1], 0xffef)
        for bad in (-1, 8):
            with self.assertRaises(ValueError):
                n.cntlid_range(bad)


class Formats(unittest.TestCase):
    def test_exact_formats(self):
        c = '%016x' % C
        h = lambda i: '%016x' % i  # noqa: E731
        self.assertEqual(n.disk_bdev(C, 1), 'dnv-%s-%s-dk' % (c, h(1)))
        self.assertEqual(n.disk_adapter(C, 1), 'dnv-%s-%s-da' % (c, h(1)))
        self.assertEqual(n.dn_store(C, 1), 'dnv-%s-%s' % (c, h(1)))
        self.assertEqual(n.side_lvol(1, 7), 'd4-%s-%s' % (h(1), h(7)))
        self.assertEqual(n.side_alias(C, 2, 1, 7), 'dnv-%s-%s/d4-%s-%s' % (c, h(2), h(1), h(7)))
        self.assertEqual(n.leg_nqn(C, 1, 6), 'nqn.2024-01.io.dnv:5:%s:%s:%s' % (c, h(1), h(6)))
        self.assertEqual(n.cntlr_host_nqn(C, 1, 2),
                         'nqn.2024-01.io.dnv:6:%s:%s:%s' % (c, h(1), h(2)))
        self.assertEqual(n.cn_host_nqn(C, 3), 'nqn.2024-01.io.dnv:1:%s:%s' % (c, h(3)))
        self.assertEqual(n.dn_host_nqn(C, 3), 'nqn.2024-01.io.dnv:0:%s:%s' % (c, h(3)))
        self.assertEqual(n.xfer_nqn(C, 1, 9), 'nqn.2024-01.io.dnv:4:%s:%s:%s' % (c, h(1), h(9)))
        self.assertEqual(n.leg_ctrlr(C, 2, 1, 6), 'dnv-%s-%s-c9-%s-%s' % (c, h(2), h(1), h(6)))
        self.assertEqual(n.leg_bdev(C, 2, 1, 6), n.leg_ctrlr(C, 2, 1, 6) + 'n1')
        self.assertEqual(n.group_mirror(C, 2, 1, 5), 'dnv-%s-%s-ca-%s-%s' % (c, h(2), h(1), h(5)))
        self.assertEqual(n.slice_concat(C, 2, 1, 4), 'dnv-%s-%s-c1-%s-%s' % (c, h(2), h(1), h(4)))
        self.assertEqual(n.slice_store(C, 1, 4), 'dnv-%s-%s-%s' % (c, h(1), h(4)))
        self.assertEqual(n.volume_lvol(0x12), 'c3-%s' % h(0x12))
        self.assertEqual(n.volume_alias(C, 1, 4, 0x12), n.slice_store(C, 1, 4) + '/c3-' + h(0x12))
        self.assertEqual(n.snapshot_lvol(0x15), 'cb-%s' % h(0x15))
        self.assertEqual(n.stripe(C, 2, 1, 0x12), 'dnv-%s-%s-c4-%s-%s' % (c, h(2), h(1), h(0x12)))
        self.assertEqual(n.ns_gate(C, 2, 1, 0x14), 'dnv-%s-%s-c6-%s-%s' % (c, h(2), h(1), h(0x14)))
        self.assertEqual(n.lease_group(C, 1), 'dnv-%s-%s' % (c, h(1)))
        self.assertEqual(n.spdk_host_bdev(1, 0x13, 2), 'h%s%sn2' % (h(1), h(0x13)))
        # ss ids are per pool: two pools' subsystems with the same id get two controllers
        self.assertNotEqual(n.spdk_host_ctrlr(1, 0x12), n.spdk_host_ctrlr(2, 0x12))

    def test_lengths(self):
        big = n.UINT64_MAX
        self.assertEqual(len(n.dn_store(big, big)), 37)
        self.assertEqual(len(n.slice_store(big, big, big)), 54)
        self.assertEqual(len(n.side_lvol(big, big)), 36)
        self.assertEqual(len(n.volume_lvol(big)), 19)
        self.assertEqual(len(n.snapshot_lvol(big)), 19)
        for s in (n.dn_store(big, big), n.slice_store(big, big, big), n.side_lvol(big, big),
                  n.volume_lvol(big)):
            self.assertLessEqual(len(s), n.LVOL_NAME_MAX)
        self.assertEqual(len(n.group_mirror(big, big, big, big)), 74)
        self.assertLessEqual(len(n.group_mirror(big, big, big, big)), n.MIRROR_NAME_MAX)
        self.assertLessEqual(len(n.leg_nqn(big, big, big)), n.NQN_MAX)

    def test_user_nqn(self):
        self.assertEqual(n.user_nqn('p1'), 'nqn.2026-12.io.dnvlab:p1')
        self.assertEqual(n.user_nqn('p1', '1'), 'nqn.2026-12.io.dnvlab:p1.1')
        self.assertFalse(n.is_dnv_nqn(n.user_nqn('p1')))
        for bad in ('', 'a b', 'x' * 65, 'p1!'):
            with self.assertRaises(ValueError):
                n.user_nqn(bad)

    def test_valid_user_name(self):
        self.assertTrue(n.valid_user_name('a-b_c/d.e:f'))
        self.assertTrue(n.valid_user_name('x' * 64))
        self.assertFalse(n.valid_user_name('x' * 65))
        self.assertFalse(n.valid_user_name('a b'))

    def test_wrong_arity_refused(self):
        with self.assertRaises(ValueError):
            n._dm(C, 1, n.KIND_GROUP, 1)
        with self.assertRaises(ValueError):
            n._nqn(n.NQN_LEG, C, 1)
        with self.assertRaises(ValueError):
            n._lvol(n.LVOL_VOLUME, 1, 2)


class Parsers(unittest.TestCase):
    def test_dm_round_trip(self):
        cases = [(n.leg_ctrlr(C, 2, 1, 6), 'c9', (1, 6)),
                 (n.group_mirror(C, 2, 1, 5), 'ca', (1, 5)),
                 (n.slice_concat(C, 2, 1, 4), 'c1', (1, 4)), (n.ns_gate(C, 2, 1, 9), 'c6', (1, 9)),
                 (n.stripe(C, 2, 1, 9), 'c4', (1, 9)), (n.disk_bdev(C, 3), 'dk', ()),
                 (n.disk_adapter(C, 3), 'da', ())]
        for name, kind, ids in cases:
            d = n.parse_dm(name)
            self.assertIsNotNone(d, name)
            self.assertEqual((d.cluster, d.kind, d.ids), (C, kind, ids))
        self.assertEqual(n.parse_dm(n.group_mirror(C, 2, 1, 5)).node, 2)
        self.assertEqual(n.parse_dm(n.disk_bdev(C, 3)).node, 3)
        self.assertEqual(n.parse_dm(n.disk_adapter(C, 3)).node, 3)
        # both are a DN's, never a CN's (a CN's sweep takes only its own kinds)
        self.assertEqual(n.DN_KINDS, frozenset(['dk', 'da']))
        self.assertTrue(n.DN_KINDS.isdisjoint(n.CN_KINDS))
        self.assertIsNone(n.parse_dm(n.disk_adapter(C, 3) + '-' + '0' * 16))

    def test_dm_strict(self):
        good = n.group_mirror(C, 2, 1, 5)
        bad = [good + '-' + '0' * 16,                       # extra id
               good.rsplit('-', 1)[0],                       # missing id
               good.replace('-ca-', '-zz-'),                 # unknown kind
               good.upper(),                                 # upper-case
               'dmv' + good[3:],                             # prefix
               good[:-1],                                    # 15 digits
               'dnv-%016x' % C, 'malloc0', '', None]
        for b in bad:
            self.assertIsNone(n.parse_dm(b), b)

    def test_parse_bdev(self):
        b = n.parse_bdev(n.leg_bdev(C, 2, 1, 6))
        self.assertEqual((b.cluster, b.node, b.kind, b.ids, b.nsid), (C, 2, 'c9', (1, 6), 1))
        b = n.parse_bdev(n.leg_bdev(C, 2, 1, 6, nsid=12))
        self.assertEqual(b.nsid, 12)
        b = n.parse_bdev(n.ns_gate(C, 2, 1, 9))
        self.assertEqual((b.kind, b.nsid), ('c6', None))
        self.assertIsNone(n.parse_bdev(n.group_mirror(C, 2, 1, 5) + 'n1'))   # only c9 has n<nsid>
        self.assertIsNone(n.parse_bdev(n.leg_ctrlr(C, 2, 1, 6) + 'n0'))
        self.assertIsNone(n.parse_bdev(n.leg_ctrlr(C, 2, 1, 6) + 'nx'))
        self.assertIsNone(n.parse_bdev('Nvme0n1'))
        self.assertIsNone(n.parse_bdev('3fa85f64-5717-4562-b3fc-2c963f66afa6'))

    def test_parse_nqn(self):
        for kind, nqn, ids in ((5, n.leg_nqn(C, 1, 6), (C, 1, 6)),
                               (6, n.cntlr_host_nqn(C, 1, 2), (C, 1, 2)),
                               (1, n.cn_host_nqn(C, 3), (C, 3)),
                               (0, n.dn_host_nqn(C, 3), (C, 3)),
                               (4, n.xfer_nqn(C, 1, 9), (C, 1, 9))):
            q = n.parse_nqn(nqn)
            self.assertEqual((q.kind, q.ids), (kind, ids), nqn)
            self.assertTrue(n.is_dnv_nqn(nqn))
        leg = n.leg_nqn(C, 1, 6)
        for bad in (leg + ':' + '0' * 16, leg.rsplit(':', 1)[0], leg.replace(':5:', ':7:'),
                    leg.replace(':5:', ':05:'), leg.upper(), n.user_nqn('p1'),
                    'nqn.2014-08.org.nvmexpress.discovery', None):
            self.assertIsNone(n.parse_nqn(bad), bad)
        self.assertTrue(n.is_dnv_nqn(leg.replace(':5:', ':7:')))    # in the namespace, undecodable

    def test_parse_store_lvol_alias(self):
        s = n.parse_store(n.dn_store(C, 3))
        self.assertEqual((s.kind, s.cluster, s.ids), ('dn', C, (3,)))
        s = n.parse_store(n.slice_store(C, 1, 4))
        self.assertEqual((s.kind, s.cluster, s.ids), ('slice', C, (1, 4)))
        self.assertIsNone(n.parse_store('lvs0'))
        self.assertIsNone(n.parse_store(n.group_mirror(C, 2, 1, 5)))
        lv = n.parse_lvol(n.side_lvol(1, 7))
        self.assertEqual((lv.kind, lv.ids), ('d4', (1, 7)))
        self.assertEqual(n.parse_lvol(n.volume_lvol(9)), n.LvolName('c3', (9,)))
        self.assertEqual(n.parse_lvol(n.snapshot_lvol(9)), n.LvolName('cb', (9,)))
        self.assertIsNone(n.parse_lvol('c3-9'))
        self.assertIsNone(n.parse_lvol(n.volume_lvol(9) + '-' + '0' * 16))
        a = n.parse_alias(n.side_alias(C, 3, 1, 7))
        self.assertEqual((a.store.kind, a.lvol.kind), ('dn', 'd4'))
        a = n.parse_alias(n.volume_alias(C, 1, 4, 9))
        self.assertEqual((a.store.ids, a.lvol.ids), ((1, 4), (9,)))
        # a side in a slice store, a volume in a DN store: not ours
        self.assertIsNone(n.parse_alias(n.slice_store(C, 1, 4) + '/' + n.side_lvol(1, 7)))
        self.assertIsNone(n.parse_alias(n.dn_store(C, 3) + '/' + n.volume_lvol(9)))
        self.assertIsNone(n.parse_alias('lvs0/lvol0'))
        self.assertEqual(n.lvol_alias_of({'aliases': ['x', 'a/b']}), 'a/b')
        self.assertIsNone(n.lvol_alias_of({'aliases': []}))


class TransfersAndClones(unittest.TestCase):
    def test_names(self):
        c, cn, sp, td = 0x11, 0x22, 0x33, 0x44
        self.assertEqual(n.parse_dm(n.xfer_gate(c, cn, sp, 9)).kind, n.KIND_XFER)
        self.assertEqual(n.parse_dm(n.clone_src_ctrlr(c, cn, sp, td)).kind, n.KIND_CLONE_SRC)
        self.assertTrue(n.clone_src_bdev(c, cn, sp, td, 2).endswith('n2'))
        v = n.parse_dm(n.clone_view(c, cn, sp, td, 3))
        self.assertEqual((v.kind, v.ids), (n.KIND_VIEW, (sp, td, 3)))
        self.assertEqual(n.view_uuid(c, sp, td, 1), n.view_uuid(c, sp, td, 1))
        self.assertNotEqual(n.view_uuid(c, sp, td, 1), n.view_uuid(c, sp, td, 2))
        ss = {'id': n.hex16(9), 'transfer': n.hex16(td)}
        self.assertEqual(n.gate_of(c, cn, sp, ss, {'id': n.hex16(5)}), n.xfer_gate(c, cn, sp, 9))
        self.assertEqual(n.gate_of(c, cn, sp, {'id': n.hex16(9)}, {'id': n.hex16(5)}),
                         n.ns_gate(c, cn, sp, 5))


if __name__ == '__main__':
    unittest.main()
