# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.bitmap, the checks' map of used clusters to mirror regions (pure: the
reads' RPCs are answered by a stub, no socket is opened)."""

import os
import random
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import bitmap as bm  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402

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

    def test_concat_layout_order(self):
        st = layout(8 * MiB, 8 * MiB, 3)
        st['members'].reverse()
        self.assertEqual([m.index for m in bm.concat_layout(st)], [0, 1, 2, 3])


class StubClient:
    """Answers the two paged reads from a table of pages {start: (ranges, more, next)}."""

    def __init__(self, pages, extra=None):
        self.pages = pages
        self.extra = extra or {}
        self.calls = []

    def call(self, method, params=None):
        self.calls.append((method, params))
        ranges, more, nxt = self.pages[params.get('start_cluster', 0)]
        out = {'cluster_size': CS, 'num_clusters': 1000, 'ranges': ranges, 'more': more,
               'next_cluster': nxt}
        if method == 'bdev_lvol_get_lvstore_used_clusters':
            out.update(name=params['lvs_name'], used_clusters=0)
        elif method == 'bdev_lvol_get_allocated_clusters':
            out.update(uuid='u-1', alias='lvs/v', allocated_clusters=3)
        else:
            raise AssertionError('unexpected %s' % method)
        out.update(self.extra)
        return out


class Reads(unittest.TestCase):
    def test_used_clusters_paging(self):
        c = StubClient({0: ([[0, 8], [10, 2]], True, 12), 12: ([[12, 1], [20, 1]], False, 0)})
        u = bm.used_clusters(c, 'lvs')
        self.assertEqual(u.ranges, [[0, 8], [10, 3], [20, 1]])
        self.assertEqual((u.name, u.cluster_size, u.pages), ('lvs', CS, 2))
        self.assertEqual([p['start_cluster'] for m, p in c.calls], [0, 12])

    def test_allocated_clusters(self):
        c = StubClient({0: ([[4, 2]], True, 6), 6: ([[9, 1]], False, 0)},
                       extra={'external_snapshot': None})
        a = bm.allocated_clusters(c, 'lvs/v')
        self.assertEqual((a.name, a.alias, a.ranges, a.pages, a.external),
                         ('u-1', 'lvs/v', [[4, 2], [9, 1]], 2, None))
        self.assertEqual({m for m, _ in c.calls}, {'bdev_lvol_get_allocated_clusters'})


if __name__ == '__main__':
    unittest.main()
