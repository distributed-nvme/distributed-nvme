# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of owners.py: the cluster owners of a store's metadata image (the pure check, the
extent pages' run-length clusters, and bsinspect.py's synthetic image read through it). No
socket, no SPDK."""

import os
import struct
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))

from dnvlab import owners  # noqa: E402

BSINSPECT = os.path.join(HERE, '..', '..', '..', 'blobstore', 'spdk', 'test', 'lvol', 'dnv',
                         'bsinspect.py')


class Owners(unittest.TestCase):
    """owners.py: the cluster owners of a metadata image."""

    def test_pure(self):
        self.assertEqual(owners.owner_problems({1: [(0, 5), (1, 6)], 2: [(0, 7)]},
                                               {0, 5, 6, 7}, 1), [])
        p = owners.owner_problems({1: [(0, 5)], 2: [(3, 5)]}, {0, 5}, 1)
        self.assertEqual(len(p), 1)
        self.assertIn('cluster 5 mapped 2 times', p[0])
        p = owners.owner_problems({1: [(0, 5)]}, {0, 5, 9}, 1)
        self.assertIn('used but mapped by no blob: [9]', p[0])
        p = owners.owner_problems({1: [(0, 5), (1, 8)]}, {0, 5}, 1)
        self.assertIn('mapped but not marked used: [8]', p[0])
        p = owners.owner_problems({1: [(0, 0)]}, None, 1)
        self.assertIn('metadata cluster', p[0])

    def test_rle(self):
        payload = struct.pack('<IIII', 10, 2, 0, 3) + struct.pack('<II', 20, 1)
        self.assertEqual(owners._rle_clusters(payload), [(0, 10), (1, 11), (5, 20)])

    def test_bsinspect_synthetic_image(self):
        """bsinspect's own synthetic image: blob 1 maps cluster 7 at indexes 0 and 1024 of its
        two extent pages, which the check names; the mask is {0, 7}: one metadata cluster and
        cluster 7."""
        bs = owners.load_bsinspect(BSINSPECT)
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, 'img')
            bs.build_synthetic(path)
            m = owners.read_maps(path, bs)
            res = owners.check_image(path, bs)
        self.assertEqual((m['clean'], m['md_clusters'], m['mask']), (1, 1, {0, 7}))
        self.assertEqual(m['blobs'][bs.BLOBID_HIGH_BIT | 1]['map'], [(0, 7), (1024, 7)])
        self.assertEqual(m['blobs'][bs.BLOBID_HIGH_BIT | 0]['map'], [])
        self.assertEqual(res['problems'], ['cluster 7 mapped 2 times: blob 0x100000001 index 0, '
                                           'blob 0x100000001 index 1024'])
        self.assertEqual((res['blobs'], res['mapped'], res['used']), (2, 2, 2))


if __name__ == '__main__':
    unittest.main()
