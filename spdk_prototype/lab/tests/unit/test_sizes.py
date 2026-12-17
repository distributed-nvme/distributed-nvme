# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.sizes (pure). The expected numbers are the lab's lane defaults (metadata
ratio 10), the metadata pages of the kit's data group sizes at ratios 100, 25 and 10, and the
fork's F2 examples (a store created with md_size), computed independently of the code under
test where a closed form exists."""

import os
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import sizes as s  # noqa: E402

MiB = s.MiB
GiB = s.GiB


class Mirror(unittest.TestCase):
    def test_data_offset(self):
        # roundup(8192 + 4096 * (5 * ceil(n / 32256) + 1), 1 MiB)
        for n in (1, 32, 32256, 32257, 1612800):
            self.assertEqual(s.mirror_data_offset(n), MiB, n)
        self.assertEqual(s.mirror_data_offset(1612801), 2 * MiB)
        self.assertEqual(s.mirror_map_area_blocks(1), 6)
        self.assertEqual(s.mirror_map_area_blocks(32257), 11)

    def test_side_size(self):
        self.assertEqual(s.side_size(256 * MiB), 257 * MiB)
        self.assertEqual(s.side_size_mib(256 * MiB), 257)
        self.assertEqual(s.side_size(8 * MiB), 9 * MiB)
        for bad in (0, 4 * MiB, 12 * MiB):
            with self.assertRaises(ValueError):
                s.side_size(bad)

    def test_layout_of_a_side(self):
        # the mirror computes exactly D on a side of data offset + D, given D or not
        for d in (8 * MiB, 64 * MiB, 256 * MiB, 4 * GiB):
            leg = s.side_size(d)
            self.assertEqual(s.mirror_layout(leg, want_data_size=d), (d // s.REGION_SIZE, MiB, d))
            self.assertEqual(s.mirror_layout(leg), (d // s.REGION_SIZE, MiB, d))
        # one block less does not fit D any more
        with self.assertRaises(ValueError):
            s.mirror_layout(s.side_size(256 * MiB) - 4096, want_data_size=256 * MiB)
        self.assertEqual(s.mirror_layout(s.side_size(256 * MiB) - 4096)[0], 31)
        with self.assertRaises(ValueError):
            s.mirror_layout(9 * MiB, want_data_size=12 * MiB)
        with self.assertRaises(ValueError):
            s.mirror_layout(MiB)


class MdRegion(unittest.TestCase):
    def test_mask_pages(self):
        self.assertEqual(s.md_mask_pages(0), 1)
        self.assertEqual(s.md_mask_pages((4096 - 5) * 8), 1)
        self.assertEqual(s.md_mask_pages((4096 - 5) * 8 + 1), 2)

    def test_f2_ut_device(self):
        # 64 MiB device, 1 MiB clusters, no reserve: md_start 4, md_len K * 256 - 4
        for k, want in ((1, 252), (2, 508), (3, 764), (8, 2044), (63, 16124), (64, 16380)):
            self.assertEqual(s.md_len_for(k * MiB, 64, 0), want, k)
            self.assertEqual(s.md_start_for(k * MiB, 64, 0), 4)
        # 16 KiB pages: K * 64 - 4
        for k, want in ((1, 60), (2, 124), (8, 508), (64, 4092)):
            self.assertEqual(s.md_len_for(k * MiB, 64, 0, page=16384), want, k)
        # a reserve whose mask takes 2 pages: md_start 5
        self.assertEqual(s.md_len_for(8 * MiB, 64, 40000), 8 * 256 - 5)
        self.assertEqual(s.md_start_for(8 * MiB, 64, 40000), 5)

    def test_f2_dnv_like(self):
        self.assertEqual(s.md_len_for(8 * MiB, 10240, 0), 2044)
        self.assertEqual(s.md_len_for(8 * MiB, 10240, 1 << 20), 2012)
        self.assertEqual(s.md_start_for(8 * MiB, 10240, 1 << 20), 36)
        self.assertEqual(s.md_len_for(GiB, 1 << 20, 1 << 20), 262094)
        self.assertEqual(s.md_start_for(GiB, 1 << 20, 1 << 20), 50)

    def test_f2_refusals(self):
        # the reserve boundary at one cluster: md_len 1, then refused
        self.assertEqual(s.md_len_for(MiB, 1, 8257496), 1)
        with self.assertRaises(ValueError):
            s.md_len_for(MiB, 1, 8257497)
        # 4 md pages per cluster: K=1 refused, K=2 -> 4, K=3 -> 8
        with self.assertRaises(ValueError):
            s.md_len_for(16384, 1, 0, cluster_size=16384)
        self.assertEqual(s.md_len_for(2 * 16384, 2, 0, cluster_size=16384), 4)
        self.assertEqual(s.md_len_for(3 * 16384, 3, 0, cluster_size=16384), 8)
        # one md page per cluster: the area skips the last cluster at an f boundary
        for k, want in ((32733, 32728), (32734, None), (32735, None), (32736, 32729)):
            if want is None:
                with self.assertRaises(ValueError):
                    s.md_len_for(k * 4096, k, 0, cluster_size=4096)
            else:
                self.assertEqual(s.md_len_for(k * 4096, k, 0, cluster_size=4096), want, k)
        # two md pages per cluster
        self.assertEqual(s.md_len_for(16366 * 8192, 16366, 0, cluster_size=8192), 32728)
        with self.assertRaises(ValueError):
            s.md_len_for(16367 * 8192, 16367, 0, cluster_size=8192)
        self.assertEqual(s.md_len_for(16368 * 8192, 16368, 0, cluster_size=8192), 32729)
        # not whole clusters
        for bad in (0, MiB + 4096):
            with self.assertRaises(ValueError):
                s.md_len_for(bad, 64, 0)

    def test_reported_max_growable(self):
        # one mask page: (4096 - 5) * 8 clusters
        self.assertEqual(s.reported_max_growable_size(8 * MiB, 264, 1032), 32728 * MiB)
        self.assertEqual(s.reported_max_growable_size(8 * MiB, 10240, 1 << 20),
                         ((33 * 4096 - 5) * 8) * MiB)


class Slice(unittest.TestCase):
    def test_lane_defaults(self):
        z = s.SliceSizes(256 * MiB, 4)
        self.assertEqual(z.ratio, 10)
        self.assertEqual(z.alignment, 8 * MiB)
        self.assertEqual(z.md_size, 8 * MiB)
        self.assertEqual(z.max_growable_size, 1032 * MiB)
        self.assertEqual(z.max_growable_size, 1082130432)
        self.assertEqual(z.reserve_clusters, 1032)
        self.assertEqual(z.creation_clusters, 264)
        # ceil(10 x 1032 / 100); the 8 MiB alignment holds 2044 pages, more than wanted
        self.assertEqual(z.md_pages_wanted, 104)
        self.assertEqual(z.md_len, 2044)
        self.assertEqual(z.md_start, 4)
        self.assertEqual(z.reported_max_growable_size, 34317795328)
        self.assertEqual((z.md_side_mib, z.data_side_mib), (9, 257))
        self.assertEqual((z.md_regions, z.data_regions), (1, 32))
        self.assertEqual(z.total_data_clusters(1), 256)
        self.assertEqual(z.total_data_clusters(2), 512)
        self.assertEqual(z.store_size(1), 264 * MiB)
        self.assertEqual(z.md_clusters(), 8)
        self.assertEqual(z.member_offsets(2), [(0, 8 * MiB), (8 * MiB, 256 * MiB),
                                               (264 * MiB, 256 * MiB)])
        self.assertTrue(z.may_grow(3))
        self.assertFalse(z.may_grow(4))
        self.assertEqual(z.side_sizes(), 266 * MiB)
        # at ratio 100 the store is the same: only the pages wanted differ
        z100 = s.SliceSizes(256 * MiB, 4, 100)
        self.assertEqual(z100.md_pages_wanted, 1032)
        same = dict(z.as_dict(), ratio=100, md_pages_wanted=1032)
        self.assertEqual(z100.as_dict(), same)

    def test_default_ratio(self):
        self.assertEqual(s.MD_RATIO, 10)
        self.assertEqual(s.SliceSizes(GiB, 4).ratio, s.MD_RATIO)
        self.assertEqual(s.md_size_for(GiB, 4), s.md_size_for(GiB, 4, 10))

    def test_md_pages_by_ratio(self):
        # the module docstring's table: md_len (total_md_pages) and md_size at 4 data groups;
        # the area fills md_size, so md_len = md_size / 4096 - md_start, and md_start is the
        # super block and the three masks: 1 + 2 f(md_len) + max(f(md_len), f(C0), f(R))
        def f(bits):
            return -(-(5 + -(-bits // 8)) // 4096)

        table = {
            # data group: {ratio: (md_size MiB, md_len, md_start)}
            256 * MiB: {100: (8, 2044, 4), 25: (8, 2044, 4), 10: (8, 2044, 4)},
            GiB: {100: (24, 6140, 4), 25: (8, 2044, 4), 10: (8, 2044, 4)},
            2 * GiB: {100: (40, 10236, 4), 25: (16, 4092, 4), 10: (8, 2044, 4)},
            128 * GiB: {100: (2064, 528332, 52), 25: (520, 133092, 28), 10: (208, 53226, 22)},
        }
        for d, by_ratio in table.items():
            for ratio, (md_mib, md_len, md_start) in by_ratio.items():
                z = s.SliceSizes(d, 4, ratio)
                got = (z.md_size // MiB, z.md_len, z.md_start)
                self.assertEqual(got, (md_mib, md_len, md_start), (d // MiB, ratio))
                self.assertEqual(md_len + md_start, md_mib * MiB // 4096)
                c0, r = md_mib + d // MiB, md_mib + 4 * d // MiB
                self.assertEqual(md_start, 1 + 2 * f(md_len) + max(f(md_len), f(c0), f(r)))
                self.assertGreaterEqual(md_len, -(-(ratio * z.reserve_clusters) // 100))
        # 1 GiB data groups at the default ratio: 2044 pages (6140 at ratio 100)
        self.assertEqual(s.SliceSizes(GiB, 4).md_len, 2044)

    def test_md_size_is_the_least_fixed_point(self):
        a = 8 * MiB
        for d_mib, groups, ratio in ((64, 4, 100), (256, 4, 100), (256, 64, 100),
                                     (1024, 4, 100), (1024, 1024, 100), (256, 4, 10),
                                     (256, 4, 25), (8, 1, 100), (2048, 32, 400),
                                     (1024, 4, 10), (2048, 4, 10), (131072, 4, 10)):
            d = d_mib * MiB
            md = s.md_size_for(d, groups, ratio)
            self.assertEqual(md % a, 0)

            def need(m):
                r = -(-(m + groups * d) // MiB)
                want = -(-(ratio * r) // 100)
                return s.roundup(s.md_area_pages(want, (m + d) // MiB, r) * 4096, a)

            self.assertLessEqual(need(md), md, (d_mib, groups, ratio))
            if md > a:
                self.assertGreater(need(md - a), md - a, (d_mib, groups, ratio))
            z = s.SliceSizes(d, groups, ratio)
            self.assertGreaterEqual(z.md_len, z.md_pages_wanted)
            self.assertGreaterEqual(z.reported_max_growable_size, z.max_growable_size)
            self.assertEqual(z.md_side_size % MiB, 0)
            self.assertEqual(z.data_side_size % MiB, 0)

    def test_refusals(self):
        for d in (0, 4 * MiB, 12 * MiB):
            with self.assertRaises(ValueError):
                s.SliceSizes(d, 4)
        with self.assertRaises(ValueError):
            s.md_size_for(256 * MiB, 4, initial_data_groups=5)
        with self.assertRaises(ValueError):
            s.md_size_for(256 * MiB, 4, ratio=0)

    def test_members_and_volumes(self):
        self.assertEqual(s.check_member(16 * MiB), 16 * MiB)
        for bad in (0, MiB, 12 * MiB):
            with self.assertRaises(ValueError):
                s.check_member(bad)
        self.assertEqual(s.volume_size_mib(GiB), 1024)
        self.assertEqual(s.volume_blocks(GiB), GiB // 4096)
        with self.assertRaises(ValueError):
            s.volume_size_mib(GiB + 4096)

    def test_leg_offset_of_cluster(self):
        z = s.SliceSizes(256 * MiB, 4)
        # store cluster 8 is the first of d0 (member at md_size): mirror byte 0, leg byte 1 MiB
        self.assertEqual(s.leg_offset_of_cluster(8, z.md_size, z.data_size, z.data_data_offset),
                         MiB)
        self.assertEqual(s.leg_offset_of_cluster(9, z.md_size, z.data_size, z.data_data_offset),
                         2 * MiB)
        # cluster 3 is in the metadata mirror
        self.assertEqual(s.leg_offset_of_cluster(3, 0, z.md_size, z.md_data_offset), 4 * MiB)
        with self.assertRaises(ValueError):
            s.leg_offset_of_cluster(3, z.md_size, z.data_size, z.data_data_offset)
        with self.assertRaises(ValueError):
            s.leg_offset_of_cluster(264, z.md_size, z.data_size, z.data_data_offset)
        self.assertEqual(s.store_cluster_of(8 * MiB + 5), 8)


if __name__ == '__main__':
    unittest.main()
