# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.inspect's pure parts: the write-silence comparison, the leg ranges and
cluster sampling, the range hashes, the resync source of a set of superblocks, bsinspect's
output, the RPC log's lines, the host's error counts. No socket, no SPDK."""

import collections
import hashlib
import json
import os
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import bitmap, inspect as li  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import sbdecode  # noqa: E402  (mirror/test/harness, via dnvlab)

MiB = sz.MiB


class Silence(unittest.TestCase):
    def test_iostat_entry(self):
        res = {'tick_rate': 1, 'bdevs': [{'name': 'a', 'num_write_ops': 3},
                                         {'name': 'b', 'aliases': ['s/b'], 'num_write_ops': 4}]}
        self.assertEqual(li.iostat_entry(res, 'a')['num_write_ops'], 3)
        self.assertEqual(li.iostat_entry(res, 's/b')['num_write_ops'], 4)
        self.assertEqual(li.iostat_entry([{'name': 'x', 'num_write_ops': 1}], 'alias')
                         ['num_write_ops'], 1)
        self.assertEqual(li.iostat_entry({'bdevs': []}, 'a'), {})

    def test_write_counters_and_silence(self):
        e = {'num_write_ops': 5, 'bytes_written': 20480, 'num_read_ops': 9, 'num_unmap_ops': 0}
        self.assertEqual(li.write_counters(e), {'num_write_ops': 5, 'bytes_written': 20480,
                                                'num_unmap_ops': 0})
        s0 = {'s1': li.write_counters(e), 's2': {'num_write_ops': 1}}
        s1 = {'s1': dict(s0['s1']), 's2': {'num_write_ops': 1}}
        self.assertEqual(li.silence_problems(s0, s1), [])
        s1['s1']['bytes_written'] = 24576
        self.assertEqual(li.silence_problems(s0, s1), ['s1: bytes_written 20480 -> 24576'])
        del s1['s2']
        self.assertIn('s2: not read the second time', li.silence_problems(s0, s1))
        # reads move freely; only write-class counters count
        s2 = {'s1': dict(s0['s1'], num_read_ops=100)}
        self.assertEqual(li.silence_problems({'s1': s0['s1']}, s2), [])

    def test_rose(self):
        s0 = {'a': {'num_write_ops': 1}, 'b': {'num_write_ops': 2}}
        s1 = {'a': {'num_write_ops': 3}, 'b': {'num_write_ops': 2}}
        self.assertEqual(li.rose(s0, s1), ['a'])

    def test_nvme_error_counts(self):
        e = {'nvme_error': {'status_type': {'PATH': 4},
                            'status_code': {'ASYMMETRIC ACCESS INACCESSIBLE': 4,
                                            'INTERNAL DEVICE ERROR': 1}}}
        codes, n = li.nvme_error_counts(e)
        self.assertEqual(n, 4)
        self.assertEqual(len(codes), 2)
        self.assertEqual(li.nvme_error_counts({}), ({}, 0))

    def test_nvme_error_counts_driver_specific(self):
        # bdev_get_iostat's shape on the lane: the module's counters under driver_specific,
        # the names as bdev_nvme_format_nvme_status writes them
        e = {'name': 'h1n1', 'num_write_ops': 9, 'driver_specific': {'nvme_error': {
            'status_type': {'path': 7},
            'status_code': {'asymmetric_access_inaccessible': 7}}}}
        codes, n = li.nvme_error_counts(e)
        self.assertEqual(n, 7)
        self.assertEqual(codes, {'asymmetric_access_inaccessible': 7})


class Ranges(unittest.TestCase):
    def test_head_and_md(self):
        off = li.data_offset_of(256 * MiB)
        self.assertEqual(off, MiB)
        self.assertEqual(li.head_range(off), li.LegRange('head', 0, MiB))
        self.assertEqual(li.md_range(off, 8 * MiB), li.LegRange('md', MiB, 8 * MiB))

    def test_sample(self):
        self.assertEqual(li.sample([5, 3, 3, 1]), [1, 3, 5])
        s = li.sample(range(1000), 32)
        self.assertEqual(len(s), 32)
        self.assertEqual((s[0], s[-1]), (0, 999))
        self.assertEqual(li.sample(range(10), 1), [0])

    def test_next_free(self):
        self.assertEqual(li.next_free([[0, 3], [5, 2]], 10, 4), [3, 4, 7, 8])
        self.assertEqual(li.next_free([[0, 3], [5, 2]], 10, 1), [3])
        self.assertEqual(li.next_free([], 4, 8), [0, 1, 2, 3])
        self.assertEqual(li.next_free([[0, 10]], 10, 3), [])
        # unsorted and adjacent ranges
        self.assertEqual(li.next_free([[4, 2], [0, 2], [2, 2]], 9, 2), [6, 7])
        self.assertEqual(li.next_free([[0, 2]], 10, 0), [])

    def test_write_keys(self):
        """SPDK 26.09's iostat has no Write Zeroes counter (bdev_io_update_io_stat): the meter
        lists only counters the answer has."""
        self.assertNotIn('num_write_zeroes_ops', li.WRITE_KEYS)
        self.assertEqual(set(li.WRITE_KEYS), {'num_write_ops', 'bytes_written', 'num_unmap_ops',
                                              'bytes_unmapped', 'num_copy_ops', 'bytes_copied'})

    def test_cluster_ranges(self):
        layout = [bitmap.Member(0, 'md', 0, 8 * MiB, 'present'),
                  bitmap.Member(1, 'd0', 8 * MiB, 256 * MiB, 'present')]
        offs = {'md': MiB, 'd0': MiB}
        out = li.cluster_ranges([0, 8, 10, 9999], layout, offs)
        self.assertEqual(out['md'], [li.LegRange('c0', MiB, MiB)])
        self.assertEqual(out['d0'], [li.LegRange('c8', MiB, MiB),
                                     li.LegRange('c10', MiB + 2 * MiB, MiB)])
        # a member without a known data offset is left out
        self.assertEqual(li.cluster_ranges([8], layout, {'md': MiB}), {})

    def test_hash_range(self):
        data = bytes(range(256)) * (4096 * 40 // 256)
        calls = []

        def read(lba, n):
            calls.append((lba, n))
            return data[lba * 4096:(lba + n) * 4096]
        h = li.hash_range(read, 4096, 4096 * 33)
        self.assertEqual(h, hashlib.sha256(data[4096:4096 * 34]).hexdigest())
        self.assertEqual(calls, [(1, 16), (17, 16), (33, 1)])
        with self.assertRaises(ValueError):
            li.hash_range(read, 100, 4096)
        with self.assertRaises(ValueError):
            li.hash_range(lambda lba, n: b'x', 0, 4096)

    def test_hash_problems(self):
        h0 = {'s1': {'head': 'a', 'c8': 'b'}, 's2': {'head': 'c'}}
        self.assertEqual(li.hash_problems(h0, json.loads(json.dumps(h0))), [])
        h1 = {'s1': {'head': 'a', 'c8': 'x'}}
        self.assertEqual(li.hash_problems(h0, h1), ['s1: bytes of c8 changed',
                                                    's2: not read the second time'])


Pk = collections.namedtuple('Pk', 'sb')
U = ['%08x-0000-4000-8000-000000000000' % i for i in range(1, 5)]


def _sb(own, term, gen, states):
    sb = sbdecode.Superblock()
    sb.term, sb.generation = term, gen
    sb.leg_uuid = U[own]
    sb.members = [(U[i], st) for i, st in enumerate(states)] + [(sbdecode.NULL_UUID,
                                                                  sbdecode.EMPTY)]
    return sb


class Source(unittest.TestCase):
    H, O = sbdecode.HEALTHY, sbdecode.OUT

    def test_lowest_healthy_slot_of_the_newest(self):
        # leg 0 out in the newest superblock (generation 6), which legs 1 and 2 hold
        old = _sb(0, 1, 5, [self.H, self.H, self.H])
        new1 = _sb(1, 1, 6, [self.O, self.H, self.H])
        new2 = _sb(2, 1, 6, [self.O, self.H, self.H])
        lid, s = li.source_slot({10: Pk(old), 11: Pk(new1), 12: Pk(new2)})
        self.assertEqual((lid, s.generation), (11, 6))

    def test_all_healthy_and_none(self):
        sbs = {10 + i: Pk(_sb(i, 2, 1, [self.H, self.H, self.H])) for i in range(3)}
        self.assertEqual(li.source_slot(sbs)[0], 10)
        self.assertEqual(li.source_slot({1: Pk(None), 2: None}), (None, None))

    def test_the_source_leg_not_read(self):
        lid, s = li.source_slot({12: Pk(_sb(2, 1, 6, [self.H, self.O, self.H]))})
        self.assertEqual(s.healthy_slots(), {0, 2})
        self.assertIsNone(lid)          # slot 0's leg was not read: no source to image


class Bsinspect(unittest.TestCase):
    def test_parse_kv(self):
        kv = li.parse_kv('signature=SPDKBLOB\nclean=0\nnot a pair\n x y=1\ncrc_ok=1\n')
        self.assertEqual(kv, {'signature': 'SPDKBLOB', 'clean': '0', 'crc_ok': '1'})

    def test_problems(self):
        good = {'tool': 't', 'super': {'rc': 0, 'kv': {'signature': 'SPDKBLOB', 'crc_ok': '1',
                                                       'clean': '0'}},
                'md0': {'rc': 0}, 'chain': {'c3-1': {'rc': 0}}}
        self.assertEqual(li.bsinspect_problems(good, clean=0), [])
        self.assertEqual(li.bsinspect_problems(good, clean=1), ["super: clean '0', want 1"])
        bad = json.loads(json.dumps(good))
        bad['chain']['c3-1'] = {'rc': 3, 'stderr': 'crc'}
        bad['md0']['rc'] = 1
        self.assertEqual(len(li.bsinspect_problems(bad)), 2)
        self.assertEqual(li.bsinspect_problems({'tool': None, 'error': 'x'}), ['x'])

    def test_crafted_super(self):
        """The tree's bsinspect.py builds the block (pure Python); its own "super" reads it
        back: the signature, a valid CRC, LVOLSTORE and the cluster size asked for."""
        self.assertIsNotNone(li.bsinspect_path(), 'bsinspect.py is not in the tree')
        for cs in (0, 1 << 20):
            block = li.crafted_super(cs)
            self.assertEqual(len(block), sz.BLOCK_SIZE)
            with tempfile.TemporaryDirectory() as d:
                path = os.path.join(d, 'img')
                with open(path, 'wb') as f:
                    f.write(block)
                r = subprocess.run([sys.executable, li.bsinspect_path(), 'super', '--img', path],
                                   stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                                   timeout=60)
            kv = li.parse_kv(r.stdout)
            self.assertEqual(r.returncode, 0, r.stderr)
            self.assertEqual((kv.get('signature'), kv.get('crc_ok'), kv.get('bstype'),
                              kv.get('cluster_size')), ('SPDKBLOB', '1', 'LVOLSTORE', str(cs)))
        with mock.patch.object(li, 'bsinspect_path', return_value=None):
            with self.assertRaises(RuntimeError):
                li.crafted_super(0)


class RpcLines(unittest.TestCase):
    def test_parse(self):
        lines = [json.dumps({'seq': i, 'method': m, 'actor': a, 'result': i})
                 for i, (m, a) in enumerate([('x', 'agent'), ('dnv_mirror_start', 'agent'),
                                             ('dnv_mirror_start', 'test'),
                                             ('bdev_lvol_load_lvstore', 'agent')], 1)]
        lines.insert(2, 'not json')
        self.assertEqual([r['seq'] for r in li.parse_rpc_lines(lines, 1)], [2, 3, 4])
        self.assertEqual([r['seq'] for r in li.parse_rpc_lines(lines, 0, ['dnv_mirror_start'],
                                                               'agent')], [2])

    def test_count_lines(self):
        t = 'a\n[x] Performing recovery on blobstore\nb\n'
        self.assertEqual(li.count_lines(t, li.RECOVERY_TEXT), 1)


if __name__ == '__main__':
    unittest.main()
