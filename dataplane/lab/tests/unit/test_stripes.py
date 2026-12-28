# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnv_stripe in the lab: the Python copy of the stripe's maps
(stripe/design/DESIGN.md 2.2, 2.3, 2.5) against brute force over small geometries, with the
properties of the module's unit tests 1, 2 and 11 and the examples of 2.3 and 2.4; the
module's refusals of 2.1; the comparison of a dnv_stripe_get with the record; the record's
rules of 11 (dnv's FitStripe, the volume size, the stripe unit its requests carry). The stripes
the CN agent makes are agent/cnagent's tests'; status.pool_sound's check of them is
test_status.py's. No socket, no SPDK."""

import errno
import os
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import model, names, pbconv, stripes  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402

MiB, KiB = sz.MiB, sz.KiB
NS = (2, 3, 4, 5, 8, 32)
US = (1, 2, 8, 256)


def brute(n, u, rows):
    """{stripe position: (member, member position)} by walking the units in order."""
    out = {}
    nxt = [0] * n
    for s in range(rows * n):
        i = s % n
        for k in range(u):
            out[s * u + k] = (i, nxt[i] + k)
        nxt[i] += u
    return out


class Maps(unittest.TestCase):
    def test_block_map(self):
        """DESIGN 12 test 1: every position of 3 rows maps as the walk does; the inverse gives
        it back; every member position is hit once."""
        for n in NS:
            for u in US:
                if n * u > 2048:
                    continue
                table = brute(n, u, 3)
                hit = set()
                for x, want in table.items():
                    self.assertEqual(stripes.member_of(x, n, u), want, (n, u, x))
                    self.assertEqual(stripes.stripe_block(want[0], want[1], n, u), x)
                    hit.add(want)
                self.assertEqual(len(hit), 3 * n * u)

    def test_range_map(self):
        """DESIGN 12 test 2: each member's share of [a, b) is one contiguous range equal to
        the walk's set; the shares add up to b - a."""
        for n in (2, 3, 4, 5):
            for u in (1, 2, 3, 4):
                table = brute(n, u, 3)
                top = 3 * n * u
                for a in range(top + 1):
                    for b in range(a, top + 1):
                        total = 0
                        for i in range(n):
                            first, count = stripes.share(a, b, i, n, u)
                            want = sorted(m for x, (j, m) in table.items()
                                          if a <= x < b and j == i)
                            self.assertEqual(list(range(first, first + count)) if count
                                             else [], want, (n, u, a, b, i))
                            total += count
                        self.assertEqual(total, b - a)

    def test_design_examples(self):
        """DESIGN 2.3's examples with N = 4 and U = 1 MiB (in bytes)."""
        n, u = 4, MiB

        def shares(a, b):
            return {i: stripes.share(a, b, i, n, u) for i in range(n)
                    if stripes.share(a, b, i, n, u)[1]}
        self.assertEqual(shares(0, 4 * MiB), {i: (0, MiB) for i in range(4)})
        self.assertEqual(shares(0, 3 * MiB), {i: (0, MiB) for i in range(3)})
        self.assertEqual(shares(5 * MiB, 6 * MiB), {1: (MiB, MiB)})
        self.assertEqual(shares(3 * MiB + MiB // 2, 4 * MiB + MiB // 2),
                         {3: (MiB // 2, MiB // 2), 0: (MiB, MiB // 2)})

    def test_view(self):
        """DESIGN 12 test 11: view i's position m is the source's of 2.5, and a stripe of the
        same (N, U) over the N views reads the source unchanged."""
        for n in NS:
            for u in US:
                if n * u > 2048:
                    continue
                for x in range(3 * n * u):
                    i, m = stripes.member_of(x, n, u)
                    self.assertEqual(stripes.view_block(m, i, n, u), x)

    def test_locate_and_clusters(self):
        n, u = 4, MiB
        self.assertEqual(stripes.locate(0, n, u), (0, 0))
        self.assertEqual(stripes.locate(5 * MiB + 7, n, u), (1, MiB + 7))
        self.assertEqual(stripes.locate(4 * MiB - 1, n, u), (3, MiB - 1))
        # a 128 KiB write across the unit end of member 2 into member 3
        self.assertEqual(stripes.touched_clusters(3 * MiB - 64 * KiB, 128 * KiB, n, u),
                         {2: [0], 3: [0]})
        self.assertEqual(stripes.touched_clusters(0, 9 * MiB, n, u),
                         {0: [0, 1, 2], 1: [0, 1], 2: [0, 1], 3: [0, 1]})

    def test_discard_frees(self):
        """The discard at 4 slices, U = 1 MiB (DESIGN 13.4): an aligned discard of 4 x 1 MiB frees one
        cluster per slice; one unit short frees on slices 0 to 2 only; an aligned 1 MiB frees one
        cluster on one slice; 512 KiB frees nothing. DESIGN 2.4: with N = 8 and U = 512 KiB,
        [0, 8 MiB) frees cluster 0 of every member (one piece each), as unit pieces would not."""
        n, u = 4, MiB
        f = stripes.freed_clusters
        self.assertEqual(f(4 * MiB, 4 * MiB, n, u), {i: [1] for i in range(4)})
        self.assertEqual(f(4 * MiB, 3 * MiB, n, u), {0: [1], 1: [1], 2: [1]})
        self.assertEqual(f(6 * MiB, MiB, n, u), {2: [1]})
        self.assertEqual(f(6 * MiB, MiB // 2, n, u), {})
        self.assertEqual(f(0, 8 * MiB, 8, 512 * KiB), {i: [0] for i in range(8)})
        per_unit = [f(x * 512 * KiB, 512 * KiB, 8, 512 * KiB) for x in range(16)]
        self.assertEqual(per_unit, [{}] * 16)


class Geometry(unittest.TestCase):
    def test_refusals(self):
        """DESIGN 2.1 and 9, as dnv_stripe_create answers them."""
        g = stripes.geometry_problem
        self.assertIsNone(g(4, MiB, 16 * MiB))
        self.assertIsNone(g(32, 128 * KiB))
        self.assertEqual(g(1, MiB)[0], errno.EINVAL)
        self.assertEqual(g(0, MiB)[0], errno.EINVAL)
        self.assertEqual(g(33, 4 * KiB)[0], errno.E2BIG)
        self.assertEqual(g(5, MiB)[0], errno.EINVAL)            # 5 MiB: narrow the unit
        self.assertEqual(g(2, 2 * MiB)[0], errno.EINVAL)
        self.assertEqual(g(2, 2048)[0], errno.EINVAL)
        self.assertEqual(g(2, 3 * 4096)[0], errno.EINVAL)
        self.assertEqual(g(4, MiB, 6 * MiB + 4096)[0], errno.EINVAL)
        self.assertEqual(g(4, MiB, 512 * KiB)[0], errno.EINVAL)

    def test_fit_stripe(self):
        """dnv's FitStripe (model/capacity.go) of 1 MiB for every slice count it allows."""
        def main_fit(stripe, n):
            fit = 4 * MiB // max(n, 1)
            if stripe <= fit:
                return stripe
            if fit < 4 * KiB:
                return 4 * KiB
            return 1 << (fit.bit_length() - 1)
        for n in range(1, 33):
            u = sz.fit_stripe(n)
            self.assertEqual(u, main_fit(MiB, n), n)
            if n > 1:
                self.assertIsNone(stripes.geometry_problem(n, u), n)
        self.assertEqual([sz.fit_stripe(n) for n in (1, 4, 5, 8, 9, 16, 17, 32)],
                         [MiB, MiB, 512 * KiB, 512 * KiB, 256 * KiB, 256 * KiB, 128 * KiB,
                          128 * KiB])
        for bad in (0, 33, -1, True, 2.0):
            with self.assertRaises(ValueError):
                sz.fit_stripe(bad)

    def test_volume_size(self):
        self.assertEqual(sz.volume_quantum(1), MiB)
        self.assertEqual(sz.volume_quantum(4, MiB), 4 * MiB)
        self.assertEqual(sz.volume_quantum(8, 512 * KiB), 8 * MiB)
        self.assertEqual(sz.volume_quantum(4, MiB, 4 * MiB), 16 * MiB)
        sz.check_volume_size(64 * MiB, 4, MiB)
        sz.check_volume_size(3 * MiB, 1, MiB)
        for size, n in ((6 * MiB, 4), (12 * MiB, 8), (MiB + 4096, 1), (0, 4)):
            with self.assertRaises(ValueError):
                sz.check_volume_size(size, n, sz.fit_stripe(n))
        # each slice's lvol is then a whole number of units and clusters
        for n in range(2, 33):
            u = sz.fit_stripe(n)
            q = sz.volume_quantum(n, u)
            self.assertIsNone(stripes.geometry_problem(n, u, q // n), n)

    def test_status_problems(self):
        ms = ['s0/c3-x', 's1/c3-x']

        def st(**kw):
            d = {'state': 'online', 'unit': MiB, 'size': 8 * MiB,
                 'members': [{'index': i, 'bdev': b, 'state': 'present'}
                             for i, b in enumerate(ms)]}
            d.update(kw)
            return d
        self.assertEqual(stripes.status_problems(st(), ms, MiB, 8 * MiB), [])
        self.assertEqual(len(stripes.status_problems(st(unit=512 * KiB), ms, MiB, 8 * MiB)), 1)
        self.assertEqual(len(stripes.status_problems(st(size=4 * MiB), ms, MiB, 8 * MiB)), 1)
        rev = st(members=[{'index': 0, 'bdev': ms[1], 'state': 'present'},
                          {'index': 1, 'bdev': ms[0], 'state': 'present'}])
        self.assertIn('members', stripes.status_problems(rev, ms, MiB, 8 * MiB)[0])
        closed = st()
        closed['members'][1]['state'] = 'closed'
        self.assertEqual(stripes.status_problems(closed, ms, MiB, 8 * MiB),
                         ['member 1 (s1/c3-x) closed'])

    def test_stripe_names(self):
        c, cn, sp = 5, 6, 7
        self.assertEqual(names.parse_dm(names.stripe(c, cn, sp, 9)).kind, names.KIND_STRIPE)
        self.assertNotEqual(names.parse_dm(names.ns_gate(c, cn, sp, 9)).kind, names.KIND_STRIPE)
        self.assertEqual(names.parse_dm(names.stripe(c, cn, sp, 9)).ids, (sp, 9))
        self.assertEqual(names.stripe_uuid(c, sp, 9), names.dnv_uuid('dnv-stripe', c, sp, 9))
        self.assertNotEqual(names.stripe_uuid(c, sp, 9), names.stripe_uuid(c, sp, 10))


class Record(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        r = self.r = model.Record(os.path.join(self.tmp.name, 'etcd.json'),
                                  creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2', 'dn3')):
            r.add_dn(n, 4421 + i, '127.0.0.1', '%s.img' % n, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')

    def tearDown(self):
        self.tmp.cleanup()

    def test_unit_and_requests(self):
        p1 = self.r.create_pool('p1', ['cn_a', 'cn_b'])
        p4 = self.r.create_pool('p4', ['cn_a', 'cn_b'], slices=4)
        p8 = self.r.create_pool('p8', ['cn_a'], slices=8)
        self.assertEqual((p1.stripe_unit, p4.stripe_unit, p8.stripe_unit),
                         (MiB, MiB, 512 * KiB))
        def req(p, cn):
            return pbconv.syncup_cntlr(self.r, p, cn)
        self.assertEqual(req(p4, 'cn_b').bdev_conf.stripe_conf.unit, MiB)
        self.assertEqual(req(p8, 'cn_a').bdev_conf.stripe_conf.unit, 512 * KiB)
        q = req(p4, 'cn_a')
        self.assertEqual(sorted(q.id_to_slice[k].slice_idx for k in q.id_to_slice), [0, 1, 2, 3])
        r2 = model.Record.load(self.r.path)
        self.assertEqual(r2.to_dict(), self.r.to_dict())
        self.assertEqual(r2.pool('p8').stripe_unit, 512 * KiB)
        for bad in (0, 33):
            with self.assertRaises(model.RecordError):
                self.r.create_pool('bad%d' % bad, ['cn_a'], slices=bad)

    def test_a_record_without_the_unit(self):
        """A record with no stripe_unit: its pools load with 1 MiB, the unit dnv's FitStripe
        gives any pool of 1 to 4 slices."""
        self.r.create_pool('p1', ['cn_a'])
        d = self.r.to_dict()
        for p in d['pools']:
            del p['stripe_unit']
        model.atomic_write_json(self.r.path, d)
        self.assertEqual(model.Record.load(self.r.path).pool('p1').stripe_unit, MiB)

    def test_volume_sizes(self):
        p1 = self.r.create_pool('p1', ['cn_a'])
        p4 = self.r.create_pool('p4', ['cn_a'], slices=4)
        p8 = self.r.create_pool('p8', ['cn_a'], slices=8)
        self.r.add_volume(p1, 'a', 3 * MiB)
        self.r.add_volume(p4, 'a', 8 * MiB)
        self.r.add_volume(p8, 'a', 16 * MiB)
        for p, size in ((p4, 6 * MiB), (p4, 2 * MiB), (p8, 12 * MiB)):
            with self.assertRaises(model.RecordError):
                self.r.add_volume(p, 'b', size)
        v = self.r.volume(p4, 'a')
        self.assertEqual(sorted(v.created), sorted(names.hex16(s.id) for s in p4.slices))


if __name__ == '__main__':
    unittest.main()
