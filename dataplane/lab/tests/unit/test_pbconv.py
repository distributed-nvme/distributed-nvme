# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.pbconv: the record's conversion to the schema's requests (the classes
make -C dataplane pb generates into build/pb), the relay's fences and releases, the leg
changes as repairs and migrations, transfers and clones, and the clone bitmaps through the
stripes."""

import dataclasses
import os
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import model, names, pbconv  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402

S = pbconv.schema()
MiB = sz.MiB


def record(dns=4, cns=2):
    r = model.Record(None, creation_epoch=1765000000)
    for i in range(dns):
        r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.%d' % (i + 2), '/img/dn%d' % i, 4 * sz.GiB)
    for i in range(cns):
        r.add_cn('cn_%s' % 'abcd'[i], 4430 + i, '127.0.1.%d' % (i + 1))
    return r


def lv(name):
    return pbconv.enum_value('SpLevel', name)


class Names(unittest.TestCase):

    def test_host_nqn_carries_the_term(self):
        self.assertEqual(pbconv.cntlr_host_nqn(0x1a, 2, 3, 4),
                         'nqn.2024-01.io.dnv:6:000000000000001a:0000000000000002:'
                         '0000000000000003:0000000000000004')

    def test_clone_source_host_has_no_term(self):
        self.assertEqual(pbconv.clone_src_host_nqn(0x1a, 2, 3),
                         'nqn.2024-01.io.dnv:7:000000000000001a:0000000000000002:'
                         '0000000000000003')

    def test_lease_group(self):
        self.assertEqual(pbconv.lease_group(1, 2), 'dnv-0000000000000001-0000000000000002')

    def test_levels(self):
        self.assertEqual([pbconv.level_value(x) for x in model.LEVELS],
                         [0, 16, 32, 48, 64, 80, 96, 112])
        with self.assertRaises(pbconv.ConvError):
            pbconv.level_value('none')

    def test_release(self):
        self.assertEqual(pbconv.release_value(None), 0)
        self.assertEqual(pbconv.release_value('hold'), 1)
        self.assertEqual(pbconv.release_value('flip'), 2)
        with self.assertRaises(pbconv.ConvError):
            pbconv.release_value('drop')

    def test_ext_cnt_rounds_up(self):
        self.assertEqual(pbconv.ext_cnt(64 * MiB), 1)
        self.assertEqual(pbconv.ext_cnt(64 * MiB + 1), 2)
        self.assertEqual(pbconv.ext_cnt(1), 1)


class DnRequests(unittest.TestCase):

    def setUp(self):
        self.r = record()
        self.p = self.r.create_pool('p1', ['cn_a', 'cn_b'], legs=2, data_size=128 * MiB)
        self.relay = pbconv.Relay()

    def test_syncup_dn(self):
        q = pbconv.syncup_dn(self.r, 'dn1', self.relay)
        d = self.r.dn('dn1')
        self.assertEqual((q.cluster_id, q.dn_id, q.revision), (self.r.cluster, d.id, d.revision))
        self.assertEqual(q.extent_size, pbconv.EXTENT_SIZE)
        self.assertFalse(q.formatted)
        self.assertEqual((q.nvme_tr_conf.tr_type, q.nvme_tr_conf.adr_fam,
                          q.nvme_tr_conf.tr_addr, q.nvme_tr_conf.tr_svc_id),
                         ('tcp', 'ipv4', d.addr, str(d.port)))
        mine = sorted((lg.id, lg.side.id) for _, _, _, lg in self.r.sides_on('dn1'))
        self.assertEqual(sorted((x.leg_id, x.side_id) for x in q.side_pointer_list), mine)
        self.assertTrue(all(x.sp_id == self.p.id for x in q.side_pointer_list))
        self.r.set_formatted('dn1')
        self.assertTrue(pbconv.syncup_dn(self.r, 'dn1', self.relay).formatted)

    def test_extent_from_the_relay(self):
        self.relay.extent_size = 128 * MiB
        self.assertEqual(pbconv.syncup_dn(self.r, 'dn1', self.relay).extent_size, 128 * MiB)

    def test_syncup_side_with_fence(self):
        _s, g, lg = self.r.legs(self.p)[0]
        q = pbconv.syncup_side(self.r, self.p, lg, self.relay)
        self.assertEqual(q.revision, self.p.revision)
        self.assertEqual((q.side_pointer.sp_id, q.side_pointer.leg_id, q.side_pointer.side_id),
                         (self.p.id, lg.id, lg.side.id))
        self.assertEqual(q.dn_id, lg.side.dn)
        self.assertEqual(q.side_conf.grp_id, g.id)
        self.assertEqual(q.side_conf.ext_cnt, pbconv.ext_cnt(lg.side.size))
        self.assertEqual(q.side_conf.sp_level, lv('SP_LEVEL_READWRITE'))
        self.assertFalse(q.side_conf.provisioned)
        pr = self.r.primary(self.p)
        self.assertEqual(q.side_conf.fence.term, self.p.term)
        self.assertEqual(q.side_conf.fence.host_nqn,
                         pbconv.cntlr_host_nqn(self.r.cluster, self.p.id, pr.id, self.p.term))

    def test_fence_follows_the_term(self):
        _s, _g, lg = self.r.legs(self.p)[0]
        b = self.r.cntlr(self.p, 'cn_b')
        self.r.promote(self.p, b)
        q = pbconv.syncup_side(self.r, self.p, lg, self.relay)
        self.assertEqual(q.side_conf.fence.term, 2)
        self.assertTrue(q.side_conf.fence.host_nqn.endswith(':%016x:%016x' % (b.id, 2)))

    def test_no_fence_without_primary(self):
        _s, _g, lg = self.r.legs(self.p)[0]
        self.r.demote_all(self.p)
        q = pbconv.syncup_side(self.r, self.p, lg, self.relay)
        self.assertFalse(q.side_conf.HasField('fence'))

    def test_level_and_provisioned(self):
        _s, _g, lg = self.r.legs(self.p)[0]
        self.r.set_level(self.p, 'no_side')
        self.r.set_provisioned(self.p, lg.side)
        q = pbconv.syncup_side(self.r, self.p, lg, self.relay)
        self.assertEqual(q.side_conf.sp_level, lv('SP_LEVEL_NO_SIDE'))
        self.assertTrue(q.side_conf.provisioned)

    def test_syncup_sides(self):
        got = pbconv.syncup_sides(self.r, 'dn2', self.relay)
        self.assertEqual(len(got), len(self.r.sides_on('dn2')))
        self.assertTrue(all(q.dn_id == self.r.dn('dn2').id for _p, _lg, q in got))

    def test_other_dn_requests(self):
        d = self.r.dn('dn1')
        self.assertEqual(pbconv.get_dn_info(self.r, 'dn1').dn_id, d.id)
        self.assertEqual(pbconv.get_dn_size(self.r, 'dn1').dn_id, d.id)
        q = pbconv.check_dn(self.r, 'dn1', 't')
        self.assertEqual((q.revision, q.show_info, q.trace_id), (d.revision, True, 't'))
        _s, _g, lg = self.r.legs(self.p)[0]
        self.assertEqual(pbconv.get_side_info(self.r, self.p, lg).side_pointer.leg_id, lg.id)
        self.assertEqual(pbconv.check_side(self.r, self.p, lg).revision, self.p.revision)


class CntlrRequests(unittest.TestCase):

    def setUp(self):
        self.r = record()
        self.p = self.r.create_pool('p1', ['cn_a', 'cn_b'], legs=2, data_size=128 * MiB)
        self.relay = pbconv.Relay()
        self.a = self.r.cntlr(self.p, 'cn_a')
        self.b = self.r.cntlr(self.p, 'cn_b')

    def req(self, ct=None):
        return pbconv.syncup_cntlr(self.r, self.p, ct or self.a, self.relay)

    def group(self, q, gid):
        for k in q.id_to_slice:
            s = q.id_to_slice[k]
            for g in list(s.meta_grp_list) + list(s.data_grp_list):
                if g.grp_id == gid:
                    return g
        self.fail('no group %x' % gid)

    def test_primary_request(self):
        q = self.req()
        p = self.p
        self.assertEqual((q.cluster_id, q.cn_id, q.revision, q.term),
                         (self.r.cluster, self.r.cn('cn_a').id, p.revision, p.term))
        self.assertEqual((q.cntlr_pointer.sp_id, q.cntlr_pointer.cntlr_id), (p.id, self.a.id))
        self.assertTrue(q.cntlr.primary)
        self.assertEqual(q.cntlr.primary_revision, p.term)
        self.assertEqual(q.cntlr.cntlid_slot, self.a.slot)
        self.assertEqual(q.cntlr.nvme_tr_conf.tr_svc_id, str(self.r.cn('cn_a').port))
        bc = q.bdev_conf
        self.assertEqual((bc.redund_conf.redund_mirror.leg_cnt,
                          bc.redund_conf.redund_mirror.region_size), (2, p.region_size))
        self.assertEqual((bc.store_conf.cluster_size, bc.store_conf.md_ratio,
                          bc.store_conf.max_data_groups, bc.store_conf.low_water_mark_pct),
                         (p.cluster_size, p.ratio, p.max_data_groups, 50))
        self.assertEqual(bc.stripe_conf.unit, p.stripe_unit)
        self.assertEqual((bc.lease_conf.lease_ms, bc.lease_conf.deadline_ms,
                          bc.lease_conf.margin_ms, bc.lease_conf.hold_ms),
                         (4000, 2000, 3000, 10000))
        self.assertEqual(q.sp_level, 0)
        self.assertEqual(q.release, 0)
        self.assertEqual(len(q.leg_id_to_fence), 0)

    def test_a_pools_own_mark_and_hold(self):
        # a pool of its own growth mark and gate hold carries them; the record keeps them
        p2 = self.r.create_pool('p2', ['cn_a'], legs=2, data_size=128 * MiB,
                                low_water_mark_pct=101, hold_ms=3000)
        q = pbconv.syncup_cntlr(self.r, p2, self.r.cntlr(p2, 'cn_a'), self.relay)
        self.assertEqual((q.bdev_conf.store_conf.low_water_mark_pct,
                          q.bdev_conf.lease_conf.hold_ms), (101, 3000))
        self.assertEqual(self.req().bdev_conf.store_conf.low_water_mark_pct, 50)
        self.assertEqual(model.Pool(**dataclasses.asdict(p2)).low_water_mark_pct, 101)

    def test_every_zero_the_agent_refuses_is_set(self):
        # agent.ValidateBdevConf refuses a zero in any of these
        bc = self.req().bdev_conf
        for v in (bc.store_conf.cluster_size, bc.store_conf.md_ratio,
                  bc.store_conf.low_water_mark_pct, bc.store_conf.max_data_groups,
                  bc.stripe_conf.unit, bc.redund_conf.redund_mirror.leg_cnt,
                  bc.redund_conf.redund_mirror.region_size, bc.lease_conf.lease_ms,
                  bc.lease_conf.deadline_ms, bc.lease_conf.margin_ms, bc.lease_conf.hold_ms):
            self.assertNotEqual(v, 0)

    def test_slices_groups_legs(self):
        q = self.req()
        self.assertEqual(sorted(q.id_to_slice), [names.hex16(s.id) for s in self.p.slices])
        s = self.p.slices[0]
        x = q.id_to_slice[names.hex16(s.id)]
        self.assertEqual(x.slice_idx, 0)
        self.assertEqual(x.max_growable_size, self.p.max_growable_size)
        self.assertEqual([g.grp_id for g in x.meta_grp_list], [s.md_group.id])
        self.assertEqual([g.grp_id for g in x.data_grp_list], [g.id for g in s.data_groups])
        md = x.meta_grp_list[0]
        self.assertEqual(md.data_size, self.p.md_size)
        self.assertEqual([lg.leg_id for lg in md.leg_list], [lg.id for lg in s.md_group.legs])
        self.assertEqual([lg.leg_idx for lg in md.leg_list], [0, 1])
        leg = md.leg_list[0]
        rl = s.md_group.legs[0]
        d = self.r.dn(rl.side.dn)
        self.assertEqual(leg.side_list[0].side_id, rl.side.id)
        self.assertEqual(leg.side_list[0].dn_id, d.id)
        self.assertEqual(leg.side_list[0].nvme_tr_conf.tr_addr, d.addr)
        self.assertEqual(md.ext_cnt, pbconv.ext_cnt(rl.side.size))
        self.assertFalse(md.created)
        self.r.set_group_created(self.p, s.md_group.id)
        self.r.set_store_created(self.p, s.id)
        q = self.req()
        x = q.id_to_slice[names.hex16(s.id)]
        self.assertTrue(x.meta_grp_list[0].created)
        self.assertTrue(x.store_created)

    def test_several_slices(self):
        p = self.r.create_pool('p4', ['cn_a'], legs=1, data_size=64 * MiB, slices=4)
        q = pbconv.syncup_cntlr(self.r, p, 'cn_a', self.relay)
        self.assertEqual(sorted(x.slice_idx for x in q.id_to_slice.values()), [0, 1, 2, 3])
        self.assertEqual(q.bdev_conf.stripe_conf.unit, p.stripe_unit)

    def test_md_inline_has_no_form(self):
        p = self.r.create_pool('pi', ['cn_a'], legs=1, data_size=64 * MiB, md_inline=True)
        with self.assertRaises(pbconv.ConvError):
            pbconv.syncup_cntlr(self.r, p, 'cn_a', self.relay)

    def test_standby_request(self):
        q = self.req(self.b)
        self.assertFalse(q.cntlr.primary)
        self.assertEqual(q.cntlr.primary_revision, 0)
        self.assertEqual(q.term, self.p.term)
        self.relay.set_release(self.p.id, self.b.id, 'hold')
        self.assertEqual(self.req(self.b).release, 1)
        self.relay.set_release(self.p.id, self.b.id, 'flip')
        self.assertEqual(self.req(self.b).release, 2)
        self.relay.set_release(self.p.id, self.b.id, None)
        self.assertEqual(self.req(self.b).release, 0)

    def test_leg_fences_are_relayed_at_the_term_and_host(self):
        host = pbconv.primary_host_nqn(self.r, self.p)
        legs = [lg for _, _, lg in self.r.legs(self.p)]
        self.relay.note_fence(self.p.id, legs[0].id, self.p.term, host, True)
        self.relay.note_fence(self.p.id, legs[1].id, self.p.term, host, False)
        self.relay.note_fence(self.p.id, legs[2].id, self.p.term - 1, host, True)
        self.relay.note_fence(self.p.id, legs[3].id, self.p.term, host + 'x', True)
        q = self.req()
        self.assertEqual(sorted(q.leg_id_to_fence), [legs[0].id])
        f = q.leg_id_to_fence[legs[0].id]
        self.assertEqual((f.term, f.host_nqn), (self.p.term, host))
        # a standby carries none
        self.assertEqual(len(self.req(self.b).leg_id_to_fence), 0)
        # a new term drops every older confirmation
        self.r.promote(self.p, self.a)
        self.assertEqual(len(self.req().leg_id_to_fence), 0)

    def test_note_fence_tells_a_change(self):
        rl = self.relay
        self.assertTrue(rl.note_fence(1, 2, 3, 'h', True))
        self.assertFalse(rl.note_fence(1, 2, 3, 'h', True))
        self.assertTrue(rl.note_fence(1, 2, 3, 'h', False))
        self.assertFalse(rl.note_fence(1, 2, 4, 'h', False))
        self.assertTrue(rl.note_fence(1, 2, 4, 'h', True))
        rl.forget_fence(1)
        self.assertFalse(rl.confirmed_fence(1, 2, 4, 'h'))

    def test_scrub_and_rate(self):
        g = self.p.slices[0].data_groups[0]
        self.relay.set_scrub(self.p.id, g.id, 1765000123)
        self.r.set_rate(self.p, 40)
        q = self.req()
        self.assertEqual(self.group(q, g.id).scrub.request_epoch, 1765000123)
        self.assertEqual(q.bdev_conf.fill_rate_mib_s, 40)
        self.relay.set_scrub(self.p.id, g.id, 0)
        self.assertEqual(self.group(self.req(), g.id).scrub.request_epoch, 0)

    def test_forced_start(self):
        g = self.p.slices[0].data_groups[0]
        a1, b1 = g.legs
        term = self.r.confirm_forced_start(self.p, g, [a1.id, b1.id])
        self.relay.set_force_overrides(self.p.id, g.id, ['older_leg'])
        fs = self.group(self.req(), g.id).forced_start
        self.assertEqual((fs.leg_id, list(fs.extra_leg_id_list), fs.revision),
                         (a1.id, [b1.id], term))
        self.assertEqual(list(fs.override_list), [1])
        self.assertEqual(self.req().term, term)
        # a mark of another term is not handed on
        self.r.promote(self.p, self.a)
        self.assertFalse(self.group(self.req(), g.id).HasField('forced_start'))

    def test_forced_term(self):
        """Group.forced_term carries the record's forced term of the group, mark or not."""
        g = self.p.slices[0].data_groups[0]
        self.assertEqual(self.group(self.req(), g.id).forced_term, 0)
        self.r.report(self.p, 'forced_term', g.id, term=4)
        self.assertEqual(self.group(self.req(), g.id).forced_term, 4)
        md = self.p.slices[0].md_group
        self.assertEqual(self.group(self.req(), md.id).forced_term, 0)

    def test_lineage_ok(self):
        g = self.p.slices[0].data_groups[0]
        self.r.confirm_lineage_wipe(self.p, g, [(g.legs[1].id, 3, 7)])
        x = list(self.group(self.req(), g.id).lineage_ok_list)
        self.assertEqual([(e.leg_id, e.forced_term, e.forced_generation, e.revision) for e in x],
                         [(g.legs[1].id, 3, 7, self.p.term)])

    def test_hold_and_uuid(self):
        g = self.p.slices[0].data_groups[0]
        self.r.hold_leg(self.p, g.legs[0])
        self.r.report(self.p, 'leg', g.legs[1].id, uuid='u-1')
        legs = self.group(self.req(), g.id).leg_list
        self.assertEqual([(x.hold, x.uuid) for x in legs], [(True, ''), (False, 'u-1')])


class LegChanges(unittest.TestCase):

    def setUp(self):
        self.r = record(dns=5)
        self.p = self.r.create_pool('p1', ['cn_a'], legs=2, data_size=128 * MiB)
        self.relay = pbconv.Relay()
        self.g = self.p.slices[0].data_groups[0]
        self.a1, self.b1 = self.g.legs

    def req(self):
        return pbconv.syncup_cntlr(self.r, self.p, 'cn_a', self.relay)

    def grp(self, q):
        for s in q.id_to_slice.values():
            for g in list(s.meta_grp_list) + list(s.data_grp_list):
                if g.grp_id == self.g.id:
                    return g

    def roles(self, q):
        return {(x.leg_id, x.role, x.replaces) for x in pbconv.request_legs(q)
                if x.grp_id == self.g.id}

    def test_replace_is_a_repair(self):
        c = self.r.add_leg(self.p, self.g, 'dn3', replaces=self.b1.id)
        q = self.req()
        g = self.grp(q)
        self.assertEqual([x.leg_id for x in g.leg_list], [self.a1.id, self.b1.id])
        self.assertEqual(g.rep_name, pbconv.repair_name(c.id))
        rep = q.name_to_repair[g.rep_name]
        self.assertEqual((rep.rep_id, rep.grp_id, rep.slice_id), (c.id, self.g.id,
                                                                 self.p.slices[0].id))
        self.assertEqual([x.leg_id for x in rep.new_leg_list], [c.id])
        self.assertEqual(list(rep.bad_leg_id_list), [self.b1.id])
        self.assertFalse(rep.try_to_abort)
        self.assertEqual(rep.new_leg_list[0].leg_idx, 2)
        self.assertEqual(self.roles(q), {(self.a1.id, 'member', 0), (self.b1.id, 'member', 0),
                                         (c.id, 'joining', self.b1.id)})

    def test_replace_as_migration(self):
        c = self.r.add_leg(self.p, self.g, 'dn3', replaces=self.b1.id)
        self.relay.as_migration(c.id)
        q = self.req()
        self.assertEqual(self.grp(q).rep_name, '')
        m = q.name_to_migration[pbconv.migration_name(c.id)]
        self.assertEqual((m.migr_id, m.src_side_id, m.dst_side_id, m.new_leg.leg_id),
                         (c.id, self.b1.side.id, c.side.id, c.id))
        self.assertFalse(m.try_to_abort)
        self.assertIn((c.id, 'joining', self.b1.id), self.roles(q))

    def test_add_then_remove_pairs(self):
        c = self.r.add_leg(self.p, self.g, 'dn3')
        self.r.leave_leg(self.p, self.b1)
        q = self.req()
        g = self.grp(q)
        self.assertEqual([x.leg_id for x in g.leg_list], [self.a1.id, self.b1.id])
        rep = q.name_to_repair[g.rep_name]
        self.assertEqual(([x.leg_id for x in rep.new_leg_list], list(rep.bad_leg_id_list)),
                         ([c.id], [self.b1.id]))

    def test_pure_add(self):
        c = self.r.add_leg(self.p, self.g, 'dn3')
        q = self.req()
        rep = q.name_to_repair[self.grp(q).rep_name]
        self.assertEqual(([x.leg_id for x in rep.new_leg_list], list(rep.bad_leg_id_list)),
                         ([c.id], []))
        self.assertIn((c.id, 'joining', 0), self.roles(q))

    def test_cancel_keeps_the_replaced_leg(self):
        c = self.r.add_leg(self.p, self.g, 'dn3', replaces=self.b1.id)
        self.req()                              # the relay notes the joining leg
        self.r.leave_leg(self.p, c)             # the record forgets what it replaced
        q = self.req()
        rep = q.name_to_repair[self.grp(q).rep_name]
        self.assertTrue(rep.try_to_abort)
        self.assertEqual(list(rep.bad_leg_id_list), [self.b1.id])
        self.assertIn((c.id, 'leaving', self.b1.id), self.roles(q))
        self.assertEqual([x.leg_id for x in self.grp(q).leg_list], [self.a1.id, self.b1.id])

    def test_cancel_of_a_migration(self):
        c = self.r.add_leg(self.p, self.g, 'dn3', replaces=self.b1.id)
        self.relay.as_migration(c.id)
        self.req()
        self.r.leave_leg(self.p, c)
        m = self.req().name_to_migration[pbconv.migration_name(c.id)]
        self.assertTrue(m.try_to_abort)
        self.assertEqual(m.src_side_id, self.b1.side.id)

    def test_leaving_member_alone(self):
        self.r.leave_leg(self.p, self.b1)
        q = self.req()
        g = self.grp(q)
        self.assertEqual([x.leg_id for x in g.leg_list], [self.a1.id])
        rep = q.name_to_repair[g.rep_name]
        self.assertTrue(rep.try_to_abort)
        self.assertEqual(list(rep.bad_leg_id_list), [])
        self.assertIn((self.b1.id, 'leaving', 0), self.roles(q))

    def test_second_change_with_a_member_is_a_migration(self):
        p = self.r.create_pool('p3', ['cn_b'], legs=3, data_size=128 * MiB)
        g = p.slices[0].data_groups[0]
        x1, x2, x3 = g.legs
        n1 = self.r.add_leg(p, g, 'dn4', replaces=x2.id)
        n2 = self.r.add_leg(p, g, 'dn5', replaces=x3.id)
        q = pbconv.syncup_cntlr(self.r, p, 'cn_b', self.relay)
        self.assertEqual(sorted(q.name_to_repair), [pbconv.repair_name(n1.id)])
        self.assertEqual(sorted(q.name_to_migration), [pbconv.migration_name(n2.id)])

    def test_two_changes_with_no_member_refused(self):
        self.r.add_leg(self.p, self.g, 'dn3')
        self.r.add_leg(self.p, self.g, 'dn4')
        with self.assertRaises(pbconv.ConvError):
            self.req()


class HostSide(unittest.TestCase):

    def setUp(self):
        self.r = record()
        r = self.r
        self.src = r.create_pool('p1', ['cn_a', 'cn_b'], legs=1, data_size=128 * MiB)
        self.dst = r.create_pool('p2', ['cn_b', 'cn_a'], legs=1, data_size=128 * MiB)
        self.relay = pbconv.Relay()
        self.v = r.add_volume(self.src, 'v1', 64 * MiB)
        r.set_volume_created(self.src, self.v.id, self.src.slices[0].id)
        self.ss = r.add_subsystem(self.src, hosts=['nqn.2026-12.io.dnvlab:host.kernel'])
        self.ns = r.add_namespace(self.src, self.ss.id, self.v.id)

    def req(self, pool, cn='cn_a'):
        return pbconv.syncup_cntlr(self.r, pool, cn, self.relay)

    def test_volumes_and_subsystems(self):
        snap = self.r.add_volume(self.src, 's1', 0, snapshot_of=self.v.id)
        q = self.req(self.src)
        tds = {t.td_id: t for t in q.td_list}
        self.assertTrue(tds[self.v.id].created)
        self.assertEqual(tds[self.v.id].size, 64 * MiB)
        self.assertEqual((tds[snap.id].created, tds[snap.id].origin_td_id), (False, self.v.id))
        x = q.nqn_to_subsystem[self.ss.nqn]
        self.assertEqual((x.ss_id, x.serial, x.model), (self.ss.id, self.ss.serial, 'dnv'))
        self.assertEqual(list(x.allowed_hosts), self.ss.hosts)
        n = x.ns_list[0]
        self.assertEqual((n.ns_id, n.ns_idx, n.td_id, n.dev_uuid, n.dev_nguid, n.suspended),
                         (self.ns.id, 1, self.v.id, self.ns.uuid, self.ns.nguid, False))
        self.r.set_parked(self.src, self.ns, True)
        self.assertTrue(self.req(self.src).nqn_to_subsystem[self.ss.nqn].ns_list[0].suspended)

    def test_transfer_and_clone(self):
        r = self.r
        x = r.add_transfer(self.src, self.v.id, hosts=[])
        q = self.req(self.src)
        self.assertNotIn(x.nqn, q.nqn_to_subsystem)
        t = q.xfer_list[0]
        self.assertEqual((t.xfer_id, t.ori_nqn, t.ori_ns_idx), (x.id, self.ss.nqn, 1))
        self.assertEqual(len(q.xfer_id_to_clone_hosts), 0)
        c = r.add_clone(self.dst, 'c1', self.src, x.id, {'0': [[0, 4]]})
        q = self.req(self.src)
        self.assertEqual(sorted(q.xfer_id_to_clone_hosts[x.id].host_nqn_list),
                         sorted(pbconv.clone_src_host_nqn(r.cluster, self.dst.id, ct.id)
                                for ct in self.dst.cntlrs))
        q = self.req(self.dst)
        cl = q.clone_list[0]
        self.assertEqual((cl.clone_id, cl.dst_td_id, cl.src_nqn, cl.src_ns_idx),
                         (c.id, c.id, x.nqn, 1))
        self.assertEqual((cl.src_slice_cnt, cl.src_stripe_unit, cl.src_cluster_size),
                         (1, self.src.stripe_unit, self.src.cluster_size))
        self.assertFalse(cl.HasField('hydrate_conf'))
        paths = q.clone_id_to_src_paths[c.id].nvme_tr_conf_list
        self.assertEqual(sorted(p.tr_svc_id for p in paths), ['4430', '4431'])
        # the paths follow the source pool's current cntlrs
        r.remove_cntlr(self.src, 'cn_b')
        paths = self.req(self.dst).clone_id_to_src_paths[c.id].nvme_tr_conf_list
        self.assertEqual([p.tr_svc_id for p in paths], ['4430'])
        self.relay.set_hydrate(self.dst.id, batch=1, pause_ms=300)
        hc = self.req(self.dst).clone_list[0].hydrate_conf
        self.assertEqual((hc.batch, hc.pause_ms), (1, 300))
        # a detached clone is gone from both pools' requests
        r.set_clone_detached(self.dst, c.id)
        self.assertEqual(len(self.req(self.dst).clone_list), 0)
        self.assertEqual(len(self.req(self.src).xfer_id_to_clone_hosts), 0)

    def test_clone_of_an_origin_at_a_second_index(self):
        """The transfer names its origin's index; a clone of the transfer reads the transfer's
        one namespace, nsid 1, whatever that index is."""
        r = self.r
        w = r.add_volume(self.src, 'v2', 64 * MiB)
        r.set_volume_created(self.src, w.id, self.src.slices[0].id)
        n2 = r.add_namespace(self.src, self.ss.id, w.id)
        self.assertEqual(n2.idx, 2)
        x = r.add_transfer(self.src, w.id, hosts=[])
        t = [y for y in self.req(self.src).xfer_list if y.xfer_id == x.id][0]
        self.assertEqual((t.ori_nqn, t.ori_ns_idx), (self.ss.nqn, 2))
        c = r.add_clone(self.dst, 'c2', self.src, x.id, {'0': [[0, 4]]})
        cl = self.req(self.dst).clone_list[0]
        self.assertEqual((cl.clone_id, cl.src_nqn, cl.src_ns_idx), (c.id, x.nqn, 1))

    def test_clone_parented_and_deleting(self):
        """The Clone carries the record's parented (the copy started) and deleting (latched for
        deletion); a deleting clone stays in the destination's request with its source's paths,
        and its hosts in the source's, until its detach; a clone dropped from the record leaves
        both, its volume a plain one."""
        r = self.r
        x = r.add_transfer(self.src, self.v.id, hosts=[])
        c = r.add_clone(self.dst, 'c1', self.src, x.id, {'0': [[0, 4]]})
        cl = self.req(self.dst).clone_list[0]
        self.assertEqual((cl.parented, cl.deleting), (False, False))
        r.set_clone_parented(self.dst, c.id)
        self.assertTrue(self.req(self.dst).clone_list[0].parented)
        r.latch_clone(self.dst, c.id)
        q = self.req(self.dst)
        self.assertEqual([(y.clone_id, y.parented, y.deleting) for y in q.clone_list],
                         [(c.id, True, True)])
        self.assertEqual(len(q.clone_id_to_src_paths[c.id].nvme_tr_conf_list), 2)
        self.assertEqual(len(self.req(self.src).xfer_id_to_clone_hosts[x.id].host_nqn_list),
                         len(self.dst.cntlrs))
        r.set_clone_detached(self.dst, c.id)
        self.assertEqual(len(self.req(self.dst).clone_list), 0)
        d = r.add_clone(self.dst, 'c2', self.src, x.id, {'0': [[0, 4]]})
        r.forget_clone(self.dst, d.id)
        q = self.req(self.dst)
        self.assertEqual((len(q.clone_list), len(q.clone_id_to_src_paths)), (0, 0))
        self.assertIn(d.id, [t.td_id for t in q.td_list])
        self.assertEqual(len(self.req(self.src).xfer_id_to_clone_hosts), 0)

    def test_transfer_of_a_volume_with_no_namespace(self):
        w = self.r.add_volume(self.src, 'v2', 64 * MiB)
        self.r.set_volume_created(self.src, w.id, self.src.slices[0].id)
        self.r.add_transfer(self.src, w.id)
        with self.assertRaises(pbconv.ConvError):
            self.req(self.src)

    def test_cn_requests(self):
        q = pbconv.syncup_cn(self.r, 'cn_a')
        self.assertEqual(sorted((x.sp_id, x.cntlr_id) for x in q.cntlr_pointer_list),
                         sorted((p.id, ct.id) for p, ct in self.r.cntlrs_on('cn_a')))
        got = pbconv.syncup_cntlrs_on(self.r, 'cn_a', self.relay)
        self.assertEqual(got[0][1].role, model.PRIMARY)
        self.assertEqual(len(got), 2)

    def test_other_cntlr_requests(self):
        q = pbconv.thin_device_bm(self.r, self.src, 'cn_a', self.v.id, 0)
        self.assertEqual((q.sp_id, q.td_id, q.slice_idx, q.start_cluster, q.cluster_cnt),
                         (self.src.id, self.v.id, 0, 0, 0))
        g = self.src.slices[0].data_groups[0]
        q = pbconv.inspect_grp(self.r, self.src, 'cn_a', g.id)
        self.assertEqual((q.grp_id, q.leg_id), (g.id, 0))
        q = pbconv.inspect_grp(self.r, self.src, 'cn_a', g.id, leg=g.legs[0], extra=[5],
                               overrides=['copy_target'])
        self.assertEqual((q.leg_id, list(q.extra_leg_id_list), list(q.override_list)),
                         (g.legs[0].id, [5], [4]))
        with self.assertRaises(pbconv.ConvError):
            pbconv.inspect_grp(self.r, self.src, 'cn_a', g.id, leg=1, overrides=['bad'])
        self.assertEqual(pbconv.get_cntlr_info(self.r, self.src, 'cn_a').cntlr_pointer.sp_id,
                         self.src.id)
        self.assertEqual(pbconv.check_cntlr(self.r, self.src, 'cn_a').revision,
                         self.src.revision)
        self.assertEqual(pbconv.get_cn_store(self.r).cn_id, 0)

    def test_requests_serialize(self):
        for q in (self.req(self.src), pbconv.syncup_dn(self.r, 'dn1', self.relay),
                  pbconv.syncup_cn(self.r, 'cn_b')):
            b = q.SerializeToString()
            self.assertEqual(type(q).FromString(b), q)


class CloneBitmaps(unittest.TestCase):

    def pools(self, src_slices, dst_slices, size_mib=64):
        r = record(dns=2, cns=2)
        src = r.create_pool('s', ['cn_a'], legs=1, data_size=128 * MiB, slices=src_slices)
        dst = r.create_pool('d', ['cn_b'], legs=1, data_size=128 * MiB, slices=dst_slices)
        v = r.add_volume(src, 'v', size_mib * MiB)
        for s in src.slices:
            r.set_volume_created(src, v.id, s.id)
        ss = r.add_subsystem(src)
        r.add_namespace(src, ss.id, v.id)
        x = r.add_transfer(src, v.id)
        return r, src, dst, x

    def roundtrip(self, src_slices, dst_slices, hd):
        r, src, dst, x = self.pools(src_slices, dst_slices)
        c = r.add_clone(dst, 'c', src, x.id, hd)
        bms = pbconv.source_bitmaps(r, dst, c)
        self.assertEqual(sorted(bms), list(range(src_slices)))
        back = pbconv.has_data_from_bitmaps(r, dst, c, bms)
        self.assertEqual(back, {k: v for k, v in model._has_data(hd).items() if v})
        return r, dst, c, bms

    def test_one_slice_each(self):
        hd = {'0': [[0, 4], [5, 1], [8, 1], [60, 4]]}
        _r, _d, _c, bms = self.roundtrip(1, 1, hd)
        self.assertEqual(pbconv.bitmap_clusters(bms[0]), [0, 1, 2, 3, 5, 8, 60, 61, 62, 63])
        # a set bit is a cluster that holds no data: the has-data clusters' bits are clear
        self.assertEqual(bms[0], bytes([0xd0, 0xfe, 0xff, 0xff, 0xff, 0xff, 0xff, 0x0f]))

    def test_pad_bits_clear(self):
        # a volume of 22 clusters: 22 bits, the last byte's 2 pad bits clear
        r, src, dst, x = self.pools(1, 1, size_mib=22)
        c = r.add_clone(dst, 'c', src, x.id, {'0': [[21, 1]]})
        bm = pbconv.source_bitmaps(r, dst, c)[0]
        self.assertEqual(bm, bytes([0xff, 0xff, 0x1f]))
        self.assertEqual(pbconv.bitmap_clusters(bm, count=22), [21])
        # past count, the pad bits read as holding data
        self.assertEqual(pbconv.bitmap_clusters(bm, start=8), [29, 30, 31])

    def test_four_slices_over_one(self):
        self.roundtrip(1, 4, {'0': [[0, 2]], '2': [[3, 1]], '3': [[15, 1]]})

    def test_one_slice_over_four(self):
        self.roundtrip(4, 1, {'0': [[0, 3], [10, 1], [63, 1]]})

    def test_four_over_four(self):
        self.roundtrip(4, 4, {'1': [[0, 16]], '3': [[7, 2]]})

    def test_a_missing_bitmap_reads_as_data(self):
        r, src, dst, x = self.pools(2, 1)
        c = r.add_clone(dst, 'c', src, x.id, {'0': [[0, 1]]})
        got = pbconv.has_data_from_bitmaps(r, dst, c, {0: bytes([0xff] * 4)})
        # slice 1 of the source has no bitmap: every cluster it holds reads as data
        clusters = [k for a, n in got['0'] for k in range(a, a + n)]
        self.assertEqual(clusters, [k for k in range(64) if k % 2 == 1])

    def test_clear_and_short_bitmaps_read_as_data(self):
        r, src, dst, x = self.pools(1, 1)
        c = r.add_clone(dst, 'c', src, x.id, {'0': [[0, 1]]})
        # clear bits: every cluster holds data
        self.assertEqual(pbconv.has_data_from_bitmaps(r, dst, c, {0: bytes(8)}),
                         {'0': [[0, 64]]})
        # a short bitmap: the clusters past its end hold data
        self.assertEqual(pbconv.has_data_from_bitmaps(r, dst, c, {0: bytes([0xf7, 0xff])}),
                         {'0': [[3, 1], [16, 48]]})

    def test_chunks(self):
        r, src, dst, x = self.pools(1, 1)
        c = r.add_clone(dst, 'c', src, x.id, {'0': [[2, 1]]})
        ch = pbconv.clone_chunks(r, dst, c)
        self.assertEqual(sorted(ch), [(0, 0)])
        self.assertEqual(ch[(0, 0)], bytes([0xfb]) + bytes([0xff] * 7))
        reqs = pbconv.push_clone_bitmaps(r, dst, 'cn_b', c)
        self.assertEqual([(q.clone_id, q.src_slice_idx, q.bm_idx, q.bitmap) for q in reqs],
                         [(c.id, 0, 0, ch[(0, 0)])])
        c2 = r.add_clone(dst, 'c2', src, x.id, None)
        self.assertEqual(pbconv.clone_chunks(r, dst, c2), {})


if __name__ == '__main__':
    unittest.main()
