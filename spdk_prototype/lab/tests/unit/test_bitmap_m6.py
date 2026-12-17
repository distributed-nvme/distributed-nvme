# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the data-bitmap responder's request records: the answered region set and what
the provider read (F3's ranges and used clusters, the member's place), so that a check can
compare the answer with F3. Stub clients, no socket."""

import os
import sys
import time
import unittest

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))
sys.path.insert(0, HERE)

import test_bitmap  # noqa: E402  (StubClient, layout)
from dnvlab import bitmap as bm  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402

MiB = sz.MiB


class AskingStub(test_bitmap.StubClient):
    """A mirror that asks once for its data bitmap with token 7."""

    def __init__(self, name, n, *a, **kw):
        test_bitmap.StubClient.__init__(self, *a, **kw)
        self.name = name
        self.n = n
        self.given = []

    def call(self, method, params=None):
        if method == 'dnv_mirror_get':
            wanted = not self.given
            return [{'name': self.name, 'region_count': self.n, 'region_size': sz.REGION_SIZE,
                     'data_bitmap': {'wanted': wanted, 'token': 7, 'given': not wanted},
                     'legs': [{'slot': 0, 'bdev': 'a', 'state': 'healthy', 'fill': None},
                              {'slot': 1, 'bdev': 'b', 'state': 'filling',
                               'fill': {'mode': 'copy'}}]}]
        if method == 'dnv_mirror_set_data_regions':
            self.given.append(params)
            return True
        return test_bitmap.StubClient.call(self, method, params)

    def close(self):
        pass


def run_once(client, mirror, provider):
    r = bm.Responder(lambda: client, mirror, provider, interval=0.01)
    r.start()
    deadline = time.monotonic() + 5.0
    while not r.requests and time.monotonic() < deadline:
        time.sleep(0.01)
    r.stop()
    return r


class Records(unittest.TestCase):
    def test_a_data_member(self):
        lay = test_bitmap.layout(8 * MiB, 64 * MiB, 1)
        c = AskingStub('d0', 8, lay, [(0, [[0, 8], [8, 1], [40, 2]], False, 0)])
        r = run_once(c, 'd0', bm.SliceProvider('lvs', 'cc', md_mirror='md'))
        self.assertEqual(len(r.requests), 1, r.errors)
        q = r.requests[0]
        self.assertEqual((q['token'], q['regions'], q['region_set']), (7, 2, [0, 4]))
        self.assertEqual(q['ranges'], [[0, 9], [40, 2]])
        self.assertEqual((q['member_offset'], q['member_size']), (8 * MiB, 64 * MiB))
        self.assertGreaterEqual(q['answered'], q['time'])
        self.assertEqual(q['legs'][1], (1, 'b', 'filling', 'copy'))
        # the answer is the map of what was read
        self.assertEqual(sorted(bm.member_regions(q['ranges'], q['member_offset'],
                                                  q['member_size'], sz.CLUSTER_SIZE,
                                                  sz.REGION_SIZE)), q['region_set'])

    def test_the_metadata_mirror(self):
        lay = test_bitmap.layout(32 * MiB, 64 * MiB, 1)
        c = AskingStub('md', 4, lay)
        r = run_once(c, 'md', bm.SliceProvider('lvs', 'cc', md_mirror='md'))
        q = r.requests[0]
        self.assertEqual((q['region_set'], q['ranges'], q['used_clusters']),
                         ([0, 1, 2, 3], None, None))


if __name__ == '__main__':
    unittest.main()
