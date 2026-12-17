# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the CN agent's lease wait with a DN down: a new term is served once every leg
given to a start or create of the term confirmed its fence, not every leg of the pool. Against
test_cn's pretend CN target (no SPDK, no socket)."""

import errno
import os
import sys
import time
import unittest

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))
sys.path.insert(0, HERE)

import test_cn  # noqa: E402  (FakeTarget, Base)
from dnvlab import cn, names  # noqa: E402


class Pure(unittest.TestCase):
    def test_lease_legs_ready(self):
        self.assertEqual(cn.lease_legs_ready({1, 2}, {1: 5.0, 2: 7.0, 3: 9.0}), (7.0, []))
        self.assertEqual(cn.lease_legs_ready({1, 2}, {1: 5.0}), (None, [2]))
        self.assertEqual(cn.lease_legs_ready(set(), {1: 5.0}), (None, []))
        self.assertEqual(cn.lease_legs_ready(None, {}), (None, []))


class DnDown(test_cn.Base):
    """Pool p1 up on CN A; its superblocks need only the legs on dn1 and dn2 (the dn3 legs out
    in the newest superblock); CN B takes over while dn3 does not answer its fence."""

    def setUp(self):
        test_cn.Base.setUp(self)
        self.dn3 = names.hex16(self.r.dn('dn3').id)
        self.up()
        for sb in self.disks.sb.values():
            sb['nlegs'] = 2

    def fence_without_dn3(self, dn_node, leg, term, new_host, old_host):
        if dn_node == self.dn3:
            raise OSError(errno.ECONNREFUSED, 'dn3 does not answer')
        return self.fence(dn_node, leg, term, new_host, old_host)

    def dn3_legs(self):
        return {names.hex16(lg.id) for _s, _g, lg in self.r.legs(self.p)
                if lg.side.dn == self.r.dn('dn3').id}

    def test_served_without_the_dead_dn(self):
        self.r.promote(self.p, 'cn_b')
        b = self.agent('cn_b', fence=self.fence_without_dn3)
        self.sync(b, 'cn_b')
        rows = b.converge()
        errs = [x['object'] for x in rows.problems() if x['status'] == 'error']
        self.assertEqual(sorted(errs), sorted('leg %s fence' % x for x in self.dn3_legs()))
        lease = rows.of('pool p1 lease')
        self.assertEqual(lease[-1]['status'], 'ok', rows.problems())
        self.assertEqual(len(self.sleeps), 2)           # A's lease wait, then B's
        f = self.fakes['cn_b']
        starts = [p for m, p in f.calls if m == 'dnv_mirror_start']
        self.assertEqual([len(p['legs']) for p in starts], [2, 2])
        ev = [e for e in b.timeline if e['event'] == 'lease_waited']
        self.assertEqual((ev[-1]['legs'], sorted(ev[-1]['unfenced'])),
                         (4, sorted(self.dn3_legs())))
        gname = names.ns_gate(self.r.cluster, self.r.cn('cn_b').id, self.p.id, self.ns.id)
        self.assertEqual(f.gates[gname]['state'], 'active')
        self.assertEqual(f.ana(self.ss.nqn, 4430, 1), 'optimized')

    def test_a_handover_with_a_leg_unfenced_waits(self):
        """Step 13's evidence needs a pass that confirmed every leg of the pool: a planned
        handover whose new primary cannot fence dn3 starts every mirror clean on the other
        legs, and waits one lease all the same."""
        a = self.agent('cn_a')
        ct = self.r.cntlr(self.p, 'cn_a')
        self.assert_ok(a.release(names.hex16(self.p.id), names.hex16(ct.id)))
        self.r.promote(self.p, 'cn_b')
        b = self.agent('cn_b', fence=self.fence_without_dn3)
        self.sync(b, 'cn_b')
        n = len(self.sleeps)
        rows = b.converge()
        self.assertEqual(rows.of('pool p1 lease')[-1]['status'], 'ok', rows.problems())
        f = self.fakes['cn_b']
        self.assertEqual([st['clean_start'] for st in f.mirrors.values()], [True, True])
        self.assertEqual(len(self.sleeps), n + 1)
        self.assertEqual([e for e in b.timeline if e['event'] == 'lease_skipped'], [])
        ev = [e for e in b.timeline if e['event'] == 'lease_waited']
        self.assertEqual(sorted(ev[-1]['unfenced']), sorted(self.dn3_legs()))
        self.assertEqual(len(ev[-1]['evidence']), 1)
        self.assertIn('not fenced in this pass', ev[-1]['evidence'][0])

    def test_a_given_leg_unfenced_later_waits(self):
        self.r.promote(self.p, 'cn_b')
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        f = self.fakes['cn_b']
        f.fail['bdev_lvol_load_lvstore'] = test_cn.E(-errno.EBUSY, 'busy')
        rows = b.converge()                             # every leg given, the store not up
        self.assertEqual(rows.of('pool p1 lease')[-1]['status'], 'pending')
        b.fence_fn = self.fence_without_dn3             # now dn3 stops answering
        rows = b.converge()
        lease = rows.of('pool p1 lease')[-1]
        self.assertEqual(lease['status'], 'pending')
        self.assertIn('not fenced in this pass', lease['text'])
        self.assertEqual(len(self.sleeps), 1)

    def test_a_new_agent_reads_the_running_mirrors(self):
        self.r.promote(self.p, 'cn_b')
        b = self.agent('cn_b', fence=self.fence_without_dn3)
        self.sync(b, 'cn_b')
        f = self.fakes['cn_b']
        f.fail['bdev_lvol_load_lvstore'] = test_cn.E(-errno.EBUSY, 'busy')
        rows = b.converge()
        self.assertEqual(rows.of('pool p1 lease')[-1]['status'], 'pending')
        b2 = self.agent('cn_b', fence=self.fence_without_dn3)   # the agent restarted
        self.sync(b2, 'cn_b')
        rows = b2.converge()
        self.assertEqual(rows.of('pool p1 lease')[-1]['status'], 'ok', rows.problems())
        ev = [e for e in b2.timeline if e['event'] == 'lease_waited']
        self.assertEqual(ev[-1]['legs'], 4)

    def test_the_wait_counts_from_the_pass_latest_confirmation(self):
        """Every leg given confirmed: the wait counts from the pass's latest confirmation of any
        leg, not only the given legs' latest (with every leg confirmed that is the base rule
        failover.lease_wait_problems holds a promotion to): a leg not given (dn3's, out in the
        superblocks the restarted agent finds running) that confirms later moves the wait."""
        self.r.promote(self.p, 'cn_b')
        b = self.agent('cn_b', fence=self.fence_without_dn3)
        self.sync(b, 'cn_b')
        f = self.fakes['cn_b']
        f.fail['bdev_lvol_load_lvstore'] = test_cn.E(-errno.EBUSY, 'busy')
        rows = b.converge()                             # started without dn3, not served
        self.assertEqual(rows.of('pool p1 lease')[-1]['status'], 'pending')
        late = time.monotonic() + 100.0

        def dn3_late(dn_node, leg, term, new_host, old_host):
            if dn_node == self.dn3:
                return late
            return self.fence(dn_node, leg, term, new_host, old_host)

        b2 = self.agent('cn_b', fence=dn3_late)         # restarted: nothing given in memory
        self.sync(b2, 'cn_b')
        n = len(self.sleeps)
        rows = b2.converge()
        self.assertEqual(rows.of('pool p1 lease')[-1]['status'], 'ok', rows.problems())
        ev = [e for e in b2.timeline if e['event'] == 'lease_waited']
        self.assertEqual((ev[-1]['legs'], ev[-1]['unfenced']), (4, []))
        self.assertGreater(self.sleeps[n], 100.0 + self.p.lease_ms / 1000.0 - 1.0)


if __name__ == '__main__':
    unittest.main()
