# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.bitmap (pure: the RPCs are answered by stubs, no socket is opened)."""

import os
import random
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import bitmap as bm  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import dnv_rpc  # noqa: E402  (python/, put on sys.path by dnvlab)

MiB = sz.MiB
CS = sz.CLUSTER_SIZE
RS = sz.REGION_SIZE


def layout(md_size, data_size, groups):
    ms = [{'index': 0, 'bdev': 'md', 'offset': 0, 'size': md_size, 'state': 'present'}]
    for i in range(groups):
        ms.append({'index': i + 1, 'bdev': 'd%d' % i, 'offset': md_size + i * data_size,
                   'size': data_size, 'state': 'present'})
    return {'name': 'cc', 'members': ms}


class Ranges(unittest.TestCase):
    def test_round_trips(self):
        rng = random.Random(7)
        for _ in range(50):
            cl = {rng.randrange(0, 2000) for _ in range(rng.randrange(0, 300))}
            rs = bm.ranges_from_clusters(cl)
            self.assertEqual(bm.clusters_of(rs), cl)
            self.assertEqual(bm.normalize_ranges(rs), rs)
            self.assertEqual(bm.cluster_count(rs), len(cl))

    def test_normalize(self):
        self.assertEqual(bm.normalize_ranges([[10, 5], [0, 3], [3, 2], [12, 10], [40, 0]]),
                         [[0, 5], [10, 12]])
        self.assertEqual(bm.normalize_ranges([]), [])


class Map(unittest.TestCase):
    def test_member_regions_examples(self):
        md, d = 8 * MiB, 256 * MiB
        # the metadata clusters [0, 8) are not in d0
        self.assertEqual(bm.member_regions([[0, 8]], md, d, CS, RS), set())
        # cluster 8 is d0's first cluster: region 0; clusters 16..23: region 1
        self.assertEqual(bm.member_regions([[8, 1]], md, d, CS, RS), {0})
        self.assertEqual(bm.member_regions([[16, 8]], md, d, CS, RS), {1})
        self.assertEqual(bm.member_regions([[15, 2]], md, d, CS, RS), {0, 1})
        # a range across the metadata member and d0, and past d0's end
        self.assertEqual(bm.member_regions([[0, 9]], md, d, CS, RS), {0})
        self.assertEqual(bm.member_regions([[260, 100]], md, d, CS, RS), {31})
        self.assertEqual(bm.member_regions([[264, 1]], md, d, CS, RS), set())
        with self.assertRaises(ValueError):
            bm.member_regions([[0, 1]], 4 * MiB, d, CS, RS)

    def test_member_regions_matches_brute_force(self):
        rng = random.Random(1)
        for _ in range(200):
            md = 8 * MiB * rng.randrange(1, 4)
            d = 8 * MiB * rng.randrange(1, 40)
            groups = rng.randrange(1, 5)
            total = (md + groups * d) // CS
            ranges = []
            for _ in range(rng.randrange(0, 30)):
                f = rng.randrange(0, total)
                ranges.append([f, rng.randrange(1, min(64, total - f) + 1)])
            ranges = bm.normalize_ranges(ranges)
            for m in bm.concat_layout(layout(md, d, groups)):
                self.assertEqual(bm.member_regions(ranges, m.offset, m.size, CS, RS),
                                 bm.member_regions_brute(ranges, m.offset, m.size, CS, RS))

    def test_slice_regions_md_gets_all(self):
        lay = bm.concat_layout(layout(16 * MiB, 64 * MiB, 2))
        r = bm.slice_regions([[16, 1], [80, 9]], lay, CS, RS)
        self.assertEqual(r['md'], {0, 1})
        self.assertEqual(r['d0'], {0})
        self.assertEqual(r['d1'], {0, 1})
        bms = bm.slice_bitmaps([[16, 1], [80, 9]], lay, CS, RS)
        self.assertEqual(bms['md'], (2, b'\x03'))
        self.assertEqual(bms['d0'], (8, b'\x01'))
        self.assertEqual(dnv_rpc.regions_from_bitmap(bms['d1'][1], 8), [0, 1])

    def test_concat_layout_order(self):
        st = layout(8 * MiB, 8 * MiB, 3)
        st['members'].reverse()
        self.assertEqual([m.index for m in bm.concat_layout(st)], [0, 1, 2, 3])

    def test_bitmap_of(self):
        self.assertEqual(bm.bitmap_of(10, range(10)), b'\xff\x03')
        self.assertEqual(bm.bitmap_of(10, {9, 0, 0}), b'\x01\x02')
        with self.assertRaises(ValueError):
            bm.bitmap_of(10, [10])


class StubClient(dnv_rpc.Client):
    """Answers calls from a table; never opens a socket."""

    def __init__(self, concat=None, pages=None, store=True):
        dnv_rpc.Client.__init__(self, '/nonexistent/stub.sock')
        self.concat = concat
        self.pages = pages or []
        self.store = store
        self.calls = []

    def call(self, method, params=None):
        self.calls.append((method, params))
        if method == 'dnv_concat_get':
            if self.concat is None:
                raise dnv_rpc.RpcError(-19, 'No such device', method=method)
            return [self.concat]
        if method == 'bdev_lvol_get_lvstore_used_clusters':
            if not self.store:
                raise dnv_rpc.RpcError(-19, 'No such device', method=method)
            start = params.get('start_cluster', 0)
            for i, (first, ranges, more, nxt) in enumerate(self.pages):
                if first == start:
                    return {'name': params['lvs_name'], 'cluster_size': CS, 'num_clusters': 1000,
                            'used_clusters': 0, 'ranges': ranges, 'more': more,
                            'next_cluster': nxt}
            raise AssertionError('no page at %d' % start)
        if method == 'dnv_mirror_set_data_regions':
            return True
        raise AssertionError('unexpected %s' % method)


def mst(name, n):
    return {'name': name, 'region_count': n, 'region_size': RS}


class Provider(unittest.TestCase):
    def test_paging(self):
        c = StubClient(pages=[(0, [[0, 8], [10, 2]], True, 12), (12, [[20, 1]], False, 0)])
        u = bm.used_clusters(c, 'lvs')
        self.assertEqual(u.ranges, [[0, 8], [10, 2], [20, 1]])
        self.assertEqual(u.pages, 2)
        self.assertEqual([p['start_cluster'] for m, p in c.calls], [0, 12])

    def test_data_member(self):
        lay = layout(8 * MiB, 64 * MiB, 2)
        c = StubClient(lay, [(0, [[0, 8], [8, 1], [80, 1]], False, 0)])
        p = bm.SliceProvider('lvs', 'cc', md_mirror='md')
        self.assertEqual(p(c, mst('d0', 8)), {0})
        self.assertEqual(p(c, mst('d1', 8)), {1})
        # layout read before the used clusters
        self.assertEqual([m for m, _ in c.calls][:2], ['dnv_concat_get',
                                                       'bdev_lvol_get_lvstore_used_clusters'])

    def test_every_region_when_unknown(self):
        lay = layout(8 * MiB, 64 * MiB, 1)
        p = bm.SliceProvider('lvs', 'cc', md_mirror='md')
        self.assertEqual(p(StubClient(lay), mst('md', 1)), range(1))
        self.assertEqual(p(StubClient(None), mst('d0', 8)), range(8))       # no concat
        self.assertEqual(p(StubClient(lay), mst('d9', 8)), range(8))        # not a member
        self.assertEqual(p(StubClient(lay, store=False), mst('d0', 8)), range(8))
        self.assertEqual(p(StubClient(lay), mst('d0', 4)), range(4))        # size differs
        q = bm.SliceProvider('lvs', 'cc')
        self.assertEqual(q(StubClient(lay), mst('md', 1)), range(1))        # member 0

    def test_give(self):
        c = StubClient()
        got = []
        c.dnv_mirror_set_data_regions = lambda name, token, n, b: got.append((name, token, n, b))
        bm.give(c, 'd0', 0, 10, {1, 9})
        self.assertEqual(got, [('d0', 0, 10, b'\x02\x02')])


if __name__ == '__main__':
    unittest.main()
