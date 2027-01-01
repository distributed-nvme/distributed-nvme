# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the record's rules (model.Record): transfers and clones, snapshot volumes, a
cntlr added and removed, a parked namespace. What the requests carry of them is
test_pbconv's. Files in a temporary folder."""

import os
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import model, names, pbconv  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402


class Transfers(unittest.TestCase):
    """Transfers, clones and a pool's subsystem made the same as another pool's."""

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.r = model.Record(os.path.join(self.dir.name, 'etcd.json'), creation_epoch=1)
        for i in range(3):
            self.r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.1',
                          os.path.join(self.dir.name, 'd%d.img' % i), 4 << 30)
        self.r.add_cn('cn_a', 4420, '127.0.0.1')
        self.r.add_cn('cn_b', 4430, '127.0.0.1')
        self.src = self.r.create_pool('p1', ['cn_a', 'cn_b'], data_size=64 * sz.MiB)
        self.dst = self.r.create_pool('p2', ['cn_b', 'cn_a'], data_size=64 * sz.MiB)

    def tearDown(self):
        self.dir.cleanup()

    def made(self, pool, name, mib=16):
        v = self.r.add_volume(pool, name, mib * sz.MiB)
        for k in v.created:
            v.created[k] = True
        return v

    def test_transfer(self):
        v = self.made(self.src, 'v1')
        hosts = [pbconv.clone_src_host_nqn(self.r.cluster, self.dst.id, ct.id)
                 for ct in self.dst.cntlrs]
        x = self.r.add_transfer(self.src, v.id, hosts)
        self.assertEqual(x.transfer, v.id)
        self.assertEqual(x.nqn, names.xfer_nqn(self.r.cluster, self.src.id, x.id))
        self.assertEqual(x.serial, names.serial(x.id))
        self.assertEqual(x.hosts, hosts)
        (n,) = x.namespaces
        self.assertEqual((n.idx, n.td), (1, v.id))
        self.assertEqual((n.uuid, n.nguid), names.xfer_ns_identity(self.r.cluster, self.src.id,
                                                                    x.id))
        # the pool's host-facing subsystem is still "the" subsystem
        ss = self.r.add_subsystem(self.src)
        self.assertIs(self.r.subsystem(self.src), ss)
        self.assertEqual(self.r.transfers(self.src), [x])
        # a round trip keeps it
        r2 = model.Record.load(self.r.path)
        self.assertEqual(r2.subsystem('p1', x.id).transfer, v.id)
        with self.assertRaises(model.RecordError):
            self.r.remove_volume(self.src, v.id)        # a namespace of the transfer
        self.r.remove_transfer(self.src, x.id)
        self.assertEqual(self.r.transfers(self.src), [])

    def test_a_transfer_with_a_clone_in_progress(self):
        """The transfer of a clone not detached stays (its source would go under it), and its
        parked origin stays parked while the transfer exists."""
        v = self.made(self.src, 'v1')
        ss = self.r.add_subsystem(self.src)
        ns = self.r.add_namespace(self.src, ss, v.id)
        self.r.set_parked(self.src, ns.id)
        x = self.r.add_transfer(self.src, v.id, [])
        c = self.r.add_clone(self.dst, 'c1', 'p1', x.id, {'0': [[0, 4]]})
        self.assertEqual(self.r.clones_of_transfer(self.src, x.id), [(self.dst, c)])
        with self.assertRaises(model.RecordError):
            self.r.remove_transfer(self.src, x.id)
        with self.assertRaises(model.RecordError):
            self.r.set_parked(self.src, ns.id, False)
        self.r.set_clone_detached(self.dst, c.id)
        self.r.remove_transfer(self.src, x.id)
        self.r.set_parked(self.src, ns.id, False)
        self.assertFalse(ns.parked)

    def test_transfer_refusals(self):
        v = self.r.add_volume(self.src, 'v0', 16 * sz.MiB)
        with self.assertRaises(model.RecordError):
            self.r.add_transfer(self.src, v.id)         # not created
        with self.assertRaises(model.RecordError):
            self.r.remove_transfer(self.src, self.r.add_subsystem(self.src).id)

    def test_clone(self):
        v = self.made(self.src, 'v1')
        x = self.r.add_transfer(self.src, v.id)
        d = self.r.add_clone(self.dst, 'c1', self.src, x.id, {0: [[0, 3], [8, 2]]})
        self.assertEqual(d.size, v.size)
        cl = d.clone
        self.assertEqual((cl['nqn'], cl['nsid'], cl['detached']), (x.nqn, 1, False))
        self.assertEqual(cl['paths'], [{'addr': '127.0.0.1', 'port': 4420},
                                       {'addr': '127.0.0.1', 'port': 4430}])
        self.assertEqual(cl['has_data'], {'0': [[0, 3], [8, 2]]})
        self.assertTrue(self.r.is_clone_destination(self.dst, d.id))
        # a snapshot of it is recorded, its take waits for the detach (the CN agent's
        # snapTakeBlockers)
        for k in d.created:
            d.created[k] = True
        self.r.add_volume(self.dst, 's1', 0, snapshot_of=d.id)
        # no transfer of a volume that hydrates still
        with self.assertRaises(model.RecordError):
            self.r.add_transfer(self.dst, d.id)
        self.r.report(self.dst, 'clone_detached', d.id)
        self.assertFalse(self.r.is_clone_destination(self.dst, d.id))
        self.assertTrue(model.Record.load(self.r.path).volume('p2', d.id).clone['detached'])
        self.r.add_transfer(self.dst, d.id)

    def test_clone_parented(self):
        """parented (dnv's SetCloneParented): written once, kept across a round trip, never
        written for a clone latched for deletion; each write one revision."""
        v = self.made(self.src, 'v1')
        x = self.r.add_transfer(self.src, v.id)
        d = self.r.add_clone(self.dst, 'c1', self.src, x.id, {0: [[0, 1]]})
        self.assertEqual((d.clone['parented'], d.clone['deleting']), (False, False))
        rev = self.dst.revision
        self.assertTrue(self.r.set_clone_parented(self.dst, d.id))
        self.assertEqual(self.dst.revision, rev + 1)
        self.assertFalse(self.r.set_clone_parented(self.dst, d.id))
        self.assertEqual(self.dst.revision, rev + 1)
        self.assertTrue(model.Record.load(self.r.path).volume('p2', d.id).clone['parented'])
        e = self.r.add_clone(self.dst, 'c2', self.src, x.id, {0: [[0, 1]]})
        self.r.latch_clone(self.dst, e.id)
        self.assertFalse(self.r.set_clone_parented(self.dst, e.id))
        self.assertFalse(e.clone['parented'])
        with self.assertRaises(model.RecordError):
            self.r.set_clone_parented(self.dst, self.made(self.dst, 'plain').id)

    def test_clone_latched_for_deletion(self):
        """latch_clone (dnv's DeleteClone with force): one way, the clone a destination and its
        transfer kept until the agent reports the detach; then the transfer goes."""
        v = self.made(self.src, 'v1')
        x = self.r.add_transfer(self.src, v.id)
        d = self.r.add_clone(self.dst, 'c1', self.src, x.id, {0: [[0, 1]]})
        rev = self.dst.revision
        self.assertTrue(self.r.latch_clone(self.dst, d.id))
        self.assertFalse(self.r.latch_clone(self.dst, d.id))
        self.assertEqual(self.dst.revision, rev + 1)
        self.assertTrue(model.Record.load(self.r.path).volume('p2', d.id).clone['deleting'])
        self.assertTrue(self.r.is_clone_destination(self.dst, d.id))
        self.assertEqual(self.r.clones_of_transfer(self.src, x.id), [(self.dst, d)])
        with self.assertRaises(model.RecordError):
            self.r.remove_transfer(self.src, x.id)
        self.r.report(self.dst, 'clone_detached', d.id)
        self.assertTrue(d.clone['deleting'])
        self.r.remove_transfer(self.src, x.id)
        with self.assertRaises(model.RecordError):
            self.r.latch_clone(self.dst, self.made(self.dst, 'plain').id)

    def test_clone_forgotten(self):
        """forget_clone: the clone goes from the record with no detach (a record changed by
        hand); the volume stays a plain created volume and the transfer can go."""
        v = self.made(self.src, 'v1')
        x = self.r.add_transfer(self.src, v.id)
        d = self.r.add_clone(self.dst, 'c1', self.src, x.id, {0: [[0, 1]]})
        rev = self.dst.revision
        cl = self.r.forget_clone(self.dst, d.id)
        self.assertEqual(cl['nqn'], x.nqn)
        self.assertEqual(self.dst.revision, rev + 1)
        self.assertIsNone(self.r.volume(self.dst, d.id).clone)
        self.assertIsNone(model.Record.load(self.r.path).volume('p2', d.id).clone)
        self.assertFalse(self.r.is_clone_destination(self.dst, d.id))
        self.assertEqual(self.r.clones_of_transfer(self.src, x.id), [])
        self.r.remove_transfer(self.src, x.id)
        with self.assertRaises(model.RecordError):
            self.r.forget_clone(self.dst, d.id)

    def test_clone_refusals(self):
        v = self.made(self.src, 'v1')
        x = self.r.add_transfer(self.src, v.id)
        with self.assertRaises(model.RecordError):
            self.r.add_clone(self.src, 'c1', self.src, x.id, {})
        with self.assertRaises(model.RecordError):
            self.r.add_clone(self.dst, 'c1', self.src, x.id, {3: [[0, 1]]})
        with self.assertRaises(model.RecordError):
            self.r.add_clone(self.dst, 'c1', self.src, self.r.add_subsystem(self.src).id, {})

    def test_same_nqn_and_slots(self):
        r = self.r
        p3 = r.create_pool('p3', ['cn_a'], data_size=64 * sz.MiB)
        p4 = r.create_pool('p4', ['cn_b'], data_size=64 * sz.MiB, slot_base=1)
        self.assertEqual([c.slot for c in p4.cntlrs], [1])
        with self.assertRaises(model.RecordError):
            r.create_pool('p5', ['cn_a', 'cn_b'], data_size=64 * sz.MiB, slot_base=7)
        src = r.add_subsystem(p3)
        v = self.made(p3, 'v1')
        n = r.add_namespace(p3, src, v.id)
        dst = r.add_subsystem(p4, same_as=(p3, src.id))
        self.assertEqual((dst.nqn, dst.serial), (src.nqn, src.serial))
        dv = self.made(p4, 'v1')
        dn = r.add_namespace(p4, dst, dv.id, idx=n.idx, identity=(n.uuid, n.nguid), parked=True)
        self.assertEqual((dn.uuid, dn.nguid, dn.parked), (n.uuid, n.nguid, True))
        # the same slots: refused
        p5 = r.create_pool('p5', ['cn_b'], data_size=64 * sz.MiB)
        with self.assertRaises(model.RecordError):
            r.add_subsystem(p5, same_as=(p3, src.id))
        # without same_as the NQN of another pool is still refused
        with self.assertRaises(model.RecordError):
            r.add_subsystem(p5, nqn=src.nqn)


class Snapshots(unittest.TestCase):
    """model.Record's snapshot rules."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        r = self.r = model.Record(os.path.join(self.tmp.name, 'etcd.json'),
                                  creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2', 'dn3')):
            r.add_dn(n, 4421 + i, '127.0.0.1', '%s.img' % n, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        self.p = r.create_pool('p1', ['cn_a', 'cn_b'])

    def tearDown(self):
        self.tmp.cleanup()

    def made_origin(self, name='o', mib=64):
        v = self.r.add_volume(self.p, name, mib * sz.MiB)
        self.r.report(self.p, 'volume', v.id, self.p.slices[0].id)
        return v

    def test_snapshot_needs_a_created_origin(self):
        o = self.r.add_volume(self.p, 'o', 64 * sz.MiB)
        with self.assertRaises(model.RecordError):
            self.r.add_volume(self.p, 's1', 0, snapshot_of=o.id)
        self.r.report(self.p, 'volume', o.id, self.p.slices[0].id)
        s = self.r.add_volume(self.p, 's1', 0, snapshot_of='o')
        self.assertEqual((s.size, s.snapshot_of, s.torn), (o.size, o.id, 0))
        self.assertFalse(any(s.created.values()))

    def test_snapshot_size_is_the_origins(self):
        o = self.made_origin()
        with self.assertRaises(model.RecordError):
            self.r.add_volume(self.p, 's1', 128 * sz.MiB, snapshot_of=o.id)
        self.assertEqual(self.r.add_volume(self.p, 's1', 64 * sz.MiB, snapshot_of=o.id).size,
                         o.size)

    def test_a_clone_destination_is_recorded(self):
        """Decision row 72: a snapshot of a clone's destination that still hydrates is recorded;
        the agent defers its take until the detach (snapTakeBlockers)."""
        o = self.made_origin()
        with mock.patch.object(model.Record, 'is_clone_destination', return_value=True):
            s = self.r.add_volume(self.p, 's1', 0, snapshot_of=o.id)
        self.assertEqual((s.snapshot_of, s.size), (o.id, o.size))

    def test_snapshot_of_a_snapshot_once_created(self):
        o = self.made_origin()
        s1 = self.r.add_volume(self.p, 's1', 0, snapshot_of=o.id)
        with self.assertRaises(model.RecordError):
            self.r.add_volume(self.p, 's3', 0, snapshot_of=s1.id)
        self.r.report(self.p, 'snapshot', s1.id)
        self.assertEqual(self.r.add_volume(self.p, 's3', 0, snapshot_of=s1.id).snapshot_of,
                         s1.id)

    def test_origin_kept_while_a_snapshot_is_not_created(self):
        """dnv's msgSnapshotNotCreated; a snapshot volume goes at any time; an origin goes once
        its snapshots are created."""
        o = self.made_origin()
        s1 = self.r.add_volume(self.p, 's1', 0, snapshot_of=o.id)
        with self.assertRaises(model.RecordError):
            self.r.remove_volume(self.p, o.id)
        self.r.remove_volume(self.p, s1.id)
        s2 = self.r.add_volume(self.p, 's2', 0, snapshot_of=o.id)
        self.r.report(self.p, 'snapshot', s2.id)
        self.r.remove_volume(self.p, o.id)
        self.assertEqual([v.name for v in self.p.volumes], ['s2'])

    def test_reports(self):
        o = self.made_origin()
        s1 = self.r.add_volume(self.p, 's1', 0, snapshot_of=o.id)
        rev = self.p.revision
        self.r.report(self.p, 'torn', s1.id)
        self.r.report(self.p, 'torn', s1.id)
        self.assertEqual(s1.torn, 2)
        self.r.report(self.p, 'snapshot', s1.id)
        self.assertTrue(model.Record.volume_created(s1))
        self.assertEqual(self.p.revision, rev + 3)
        with self.assertRaises(model.RecordError):
            self.r.report(self.p, 'snapshot', o.id)
        back = model.Record.load(self.r.path)
        bs = back.volume('p1', 's1')
        self.assertEqual((bs.torn, bs.snapshot_of, model.Record.volume_created(bs)),
                         (2, o.id, True))


class Cntlrs(unittest.TestCase):
    """A cntlr added and removed, a parked namespace."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        r = self.r = model.Record(os.path.join(self.tmp.name, 'etcd.json'),
                                  creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2', 'dn3')):
            r.add_dn(n, 4421 + i, '127.0.0.1', '%s.img' % n, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        self.p = r.create_pool('p1', ['cn_a', 'cn_b'])

    def tearDown(self):
        self.tmp.cleanup()

    def test_add_and_remove_cntlr(self):
        r, p = self.r, self.p
        rev = p.revision
        r.add_cn('cn_c', 4440, '127.0.0.1')
        ct = r.add_cntlr(p, 'cn_c')
        self.assertEqual((ct.slot, ct.role), (2, model.STANDBY))
        self.assertGreater(p.revision, rev)
        with self.assertRaises(model.RecordError):
            r.add_cntlr(p, 'cn_c')
        with self.assertRaises(model.RecordError):
            r.remove_cntlr(p, 'cn_a')                     # the primary
        r.remove_cntlr(p, 'cn_b')
        ct2 = r.add_cntlr(p, 'cn_b')                       # the lowest free slot again
        self.assertEqual(ct2.slot, 1)
        self.assertNotEqual(ct2.id, r.cntlr(p, 'cn_c').id)
        self.assertEqual(pbconv.syncup_cntlr(r, p, 'cn_b').cntlr.cntlid_slot, 1)

    def test_parked_round_trip(self):
        r, p = self.r, self.p
        v = r.add_volume(p, 'v1', 64 * sz.MiB)
        r.report(p, 'volume', v.id, p.slices[0].id)
        ss = r.add_subsystem(p, hosts=[names.KERNEL_HOST_NQN])
        ns = r.add_namespace(p, ss, v)
        rev = p.revision
        r.set_parked(p, ns)
        self.assertTrue(ns.parked)
        self.assertGreater(p.revision, rev)
        r2 = model.Record.load(r.path)
        self.assertTrue(r2.namespace(r2.pool('p1'), ns.id).parked)
        r.set_parked(p, ns.id, False)
        self.assertFalse(ns.parked)


if __name__ == '__main__':
    unittest.main()
