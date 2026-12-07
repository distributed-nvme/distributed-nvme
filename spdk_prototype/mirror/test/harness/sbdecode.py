#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Decode dnv_mirror superblocks read straight from a leg (DESIGN.md 3.2).

A leg starts with two 4 KiB superblock slots: slot A at leg block 0 (even
generations) and slot B at leg block 1 (odd generations). This module
decodes one slot, picks a leg's superblock from its 8 KiB (the valid slot
with the larger key, DESIGN 3.2), and reads a leg's slots through dnv_tgt's
test RPC

    dnvtest_read_raw {bdev, offset_blocks, num_blocks <= 16}
        -> {"status": "success"|..., "data": <base64 of the blocks>}

so that a test can check what the mirror actually wrote to each leg
(DESIGN 6.3, "written to"), not only what its status says.

Format (little-endian):
    0  magic "DNVMIRSB"        8  major (2)       10 minor (2)
   12  CRC32C (4) of the 4096 bytes with this field read as 0
   16  array UUID (16)         32 this leg's UUID (16)
   48  term (8)                56 instance (16)   72 generation (8)
   80  flags (4): bit 0 ORDERLY_STOP, bit 1 SAVED_MAPS, bit 2 FORCED
   84  block size (4)          88 region size in blocks (8)
   96  data offset in blocks (8)                  104 data size in blocks (8)
  112  saved-map area bytes (8)                   120 resync source slot (1, 255 none)
  128  member table, 4 x 32: UUID (16), state (1: 0 empty, 1 healthy, 2 out,
       3 removed), reserved (15)
  256  forced record: term (8), generation (8), left-out mask (1)
  288  saved-map record: term (8), instance (16), generation (8), maps mask (1)
A UUID is the 16 raw bytes spdk_uuid keeps, which SPDK prints in byte order
(spdk_uuid_fmt_lower), the same text as Python's uuid.UUID(bytes=...).

CRC32C is the standard one (Castagnoli, reflected polynomial 0x82F63B78):
crc = crc32c(data, init ~0) ^ ~0, computed here in pure Python with a table.

Run as a script to decode dump files, or to run the self-test:
    python3 -B sbdecode.py FILE [FILE ...]   # 4096 bytes: one slot; >= 8192: a leg's two slots
    python3 -B sbdecode.py --selftest
"""

import sys
sys.dont_write_bytecode = True

import base64
import struct
import uuid as uuidlib

SB_SIZE = 4096
LEG_BLOCK_SIZE = 4096
MAGIC = b'DNVMIRSB'
MAJOR = 1
MAX_SLOTS = 4
NO_SOURCE = 255
MAX_RAW_BLOCKS = 16          # dnvtest_read_raw limit

FLAG_ORDERLY_STOP = 1 << 0
FLAG_SAVED_MAPS = 1 << 1
FLAG_FORCED = 1 << 2
_FLAG_NAMES = ((FLAG_ORDERLY_STOP, 'ORDERLY_STOP'), (FLAG_SAVED_MAPS, 'SAVED_MAPS'),
               (FLAG_FORCED, 'FORCED'))

EMPTY, HEALTHY, OUT, REMOVED = 0, 1, 2, 3
STATE_NAMES = {EMPTY: 'empty', HEALTHY: 'healthy', OUT: 'out', REMOVED: 'removed'}

_OFF_CRC = 12
_OFF_MEMBERS = 128
_MEMBER_SIZE = 32
NULL_UUID = str(uuidlib.UUID(bytes=bytes(16)))


# ---------------------------------------------------------------------------
# CRC32C
# ---------------------------------------------------------------------------

def _crc32c_table():
    table = []
    for i in range(256):
        c = i
        for _ in range(8):
            c = (c >> 1) ^ 0x82F63B78 if c & 1 else c >> 1
        table.append(c)
    return tuple(table)


_CRC_TABLE = _crc32c_table()


def crc32c(data, crc=0):
    """Standard CRC32C of data (crc32c(b'123456789') == 0xE3069283).

    crc continues an earlier result (the value this function returned).
    """
    t = _CRC_TABLE
    c = crc ^ 0xFFFFFFFF
    for b in data:
        c = t[(c ^ b) & 0xFF] ^ (c >> 8)
    return c ^ 0xFFFFFFFF


def block_crc(buf):
    """CRC of a 4096-byte superblock with its CRC field (bytes 12-15) read as 0."""
    b = bytes(buf[:SB_SIZE])
    return crc32c(b[:_OFF_CRC] + b'\0\0\0\0' + b[_OFF_CRC + 4:])


# ---------------------------------------------------------------------------
# Decoding
# ---------------------------------------------------------------------------

def _uuid(raw):
    return str(uuidlib.UUID(bytes=bytes(raw)))


class Superblock:
    """One decoded, valid superblock slot. UUIDs are lower-case strings."""

    def __init__(self):
        self.major = self.minor = 0
        self.crc = 0
        self.array_uuid = self.leg_uuid = self.instance = NULL_UUID
        self.term = self.generation = 0
        self.flags = 0
        self.block_size = 0
        self.region_blocks = self.data_offset_blocks = self.data_blocks = 0
        self.map_area_bytes = 0
        self.resync_source = NO_SOURCE
        self.members = []                # [(uuid, state)] per slot
        self.forced_term = self.forced_generation = 0
        self.forced_left_out_mask = 0
        self.saved_term = self.saved_generation = 0
        self.saved_instance = NULL_UUID
        self.saved_maps_present = 0
        self.slot_index = None           # 0 (A) or 1 (B) when read from a leg

    # -- views ---------------------------------------------------------------

    @property
    def key(self):
        """(term, generation): a larger key is newer (DESIGN 3.2)."""
        return (self.term, self.generation)

    def state(self, slot):
        return self.members[slot][1]

    def state_name(self, slot):
        return STATE_NAMES.get(self.state(slot), 'state%d' % self.state(slot))

    def member_uuid(self, slot):
        return self.members[slot][0]

    def healthy_slots(self):
        return set(i for i, (_u, s) in enumerate(self.members) if s == HEALTHY)

    def slots_in(self, state):
        return set(i for i, (_u, s) in enumerate(self.members) if s == state)

    def slot_of(self, leg_uuid):
        """Slot whose member UUID is leg_uuid (empty slots never match), or None."""
        want = (leg_uuid or '').lower()
        if not want or want == NULL_UUID:
            return None
        for i, (u, s) in enumerate(self.members):
            if s != EMPTY and u == want:
                return i
        return None

    def own_slot(self):
        """Slot of this copy's own leg in its member table, or None."""
        return self.slot_of(self.leg_uuid)

    def has_flag(self, flag):
        return bool(self.flags & flag)

    def flag_names(self):
        names = [n for (f, n) in _FLAG_NAMES if self.flags & f]
        rest = self.flags & ~(FLAG_ORDERLY_STOP | FLAG_SAVED_MAPS | FLAG_FORCED)
        if rest:
            names.append('0x%x' % rest)
        return names

    def shared_fields(self):
        """Every field that is the same in every copy of one superblock (DESIGN 3.2).

        The leg UUID and the slot index are left out; a removed leg's own copy
        marks its own slot removed (DESIGN 9.5), so own_removed_as_empty()
        is what to compare with the other legs' copies.
        """
        return {
            'major': self.major, 'minor': self.minor, 'array_uuid': self.array_uuid,
            'term': self.term, 'instance': self.instance, 'generation': self.generation,
            'flags': self.flags, 'block_size': self.block_size,
            'region_blocks': self.region_blocks, 'data_offset_blocks': self.data_offset_blocks,
            'data_blocks': self.data_blocks, 'map_area_bytes': self.map_area_bytes,
            'resync_source': self.resync_source, 'members': list(self.members),
            'forced': (self.forced_term, self.forced_generation, self.forced_left_out_mask),
            'saved': (self.saved_term, self.saved_instance, self.saved_generation,
                      self.saved_maps_present),
        }

    def own_removed_as_empty(self):
        """shared_fields() with this copy's own slot shown as the healthy legs' copies show a
        removed leg: empty, zero UUID (dnv_mirror writes removed slots that way)."""
        f = self.shared_fields()
        own = self.own_slot()
        if own is not None and self.state(own) == REMOVED:
            f['members'][own] = (NULL_UUID, EMPTY)
        return f

    def describe(self):
        mem = []
        for i, (u, s) in enumerate(self.members):
            if s == EMPTY and u == NULL_UUID:
                mem.append('%d:empty' % i)
            else:
                mem.append('%d:%s(%s)' % (i, STATE_NAMES.get(s, s), u[:8]))
        txt = ('term %d gen %d%s instance %s leg %s flags [%s] source %s members [%s]'
               % (self.term, self.generation,
                  ' (slot %s)' % 'AB'[self.slot_index] if self.slot_index in (0, 1) else '',
                  self.instance[:8], self.leg_uuid[:8], ','.join(self.flag_names()),
                  'none' if self.resync_source == NO_SOURCE else self.resync_source,
                  ' '.join(mem)))
        if self.forced_term or self.forced_generation:
            txt += ' forced (term %d gen %d left out 0x%x)' % (
                self.forced_term, self.forced_generation, self.forced_left_out_mask)
        if self.saved_term or self.saved_generation:
            txt += ' saved (term %d gen %d instance %s maps 0x%x)' % (
                self.saved_term, self.saved_generation, self.saved_instance[:8],
                self.saved_maps_present)
        return txt

    def __repr__(self):
        return 'Superblock(%s)' % self.describe()


class SlotResult:
    """Result of decoding one slot: sb (valid) or reason (why not)."""

    def __init__(self, sb=None, reason='', unsupported=False):
        self.sb = sb
        self.reason = reason
        self.unsupported = unsupported   # magic and CRC right, major too large

    @property
    def valid(self):
        return self.sb is not None

    def __repr__(self):
        return 'SlotResult(%s)' % (self.sb.describe() if self.sb else self.reason)


def decode_slot(buf):
    """Decode one 4096-byte slot (DESIGN 3.2: valid if magic, major and CRC are right)."""
    b = bytes(buf[:SB_SIZE])
    if len(b) < SB_SIZE:
        return SlotResult(reason='short slot (%d bytes)' % len(b))
    if b[0:8] != MAGIC:
        return SlotResult(reason='no magic' if not any(b[0:8]) else 'bad magic %r' % b[0:8])
    stored = struct.unpack_from('<I', b, _OFF_CRC)[0]
    computed = block_crc(b)
    if stored != computed:
        return SlotResult(reason='bad CRC (stored 0x%08x, computed 0x%08x)' % (stored, computed))
    major, minor = struct.unpack_from('<HH', b, 8)
    if major > MAJOR:
        return SlotResult(reason='major version %d > %d' % (major, MAJOR), unsupported=True)
    if major == 0:
        return SlotResult(reason='major version 0')
    sb = Superblock()
    sb.major, sb.minor, sb.crc = major, minor, stored
    sb.array_uuid = _uuid(b[16:32])
    sb.leg_uuid = _uuid(b[32:48])
    sb.term = struct.unpack_from('<Q', b, 48)[0]
    sb.instance = _uuid(b[56:72])
    sb.generation = struct.unpack_from('<Q', b, 72)[0]
    sb.flags, sb.block_size = struct.unpack_from('<II', b, 80)
    (sb.region_blocks, sb.data_offset_blocks, sb.data_blocks,
     sb.map_area_bytes) = struct.unpack_from('<QQQQ', b, 88)
    sb.resync_source = b[120]
    sb.members = []
    for i in range(MAX_SLOTS):
        off = _OFF_MEMBERS + i * _MEMBER_SIZE
        sb.members.append((_uuid(b[off:off + 16]), b[off + 16]))
    sb.forced_term, sb.forced_generation = struct.unpack_from('<QQ', b, 256)
    sb.forced_left_out_mask = b[272]
    sb.saved_term = struct.unpack_from('<Q', b, 288)[0]
    sb.saved_instance = _uuid(b[296:312])
    sb.saved_generation = struct.unpack_from('<Q', b, 312)[0]
    sb.saved_maps_present = b[320]
    return SlotResult(sb=sb)


class Pick:
    """A leg's superblock from its two slots (dnv_sb_pick, DESIGN 3.2).

    sb is the valid slot with the larger key, or None; error says why there
    is none ('no valid slot', 'unsupported major version', 'fork: ...').
    slots holds both SlotResults (A, B).
    """

    def __init__(self, slots):
        self.slots = slots
        self.sb = None
        self.error = ''
        a, b = slots
        if a.unsupported or b.unsupported:
            # A slot this version cannot read makes the leg unreadable.
            self.error = 'unsupported major version (%s | %s)' % (a.reason, b.reason)
        elif not a.valid and not b.valid:
            self.error = 'no valid slot (A: %s; B: %s)' % (a.reason, b.reason)
        elif not b.valid:
            self.sb = a.sb
        elif not a.valid:
            self.sb = b.sb
        elif a.sb.key == b.sb.key:
            self.error = 'fork: both slots have key %s' % (a.sb.key,)
        else:
            self.sb = a.sb if a.sb.key > b.sb.key else b.sb

    def valid_sbs(self):
        return [s.sb for s in self.slots if s.valid]

    def describe(self):
        if self.sb is not None:
            return self.sb.describe()
        return 'no superblock: %s' % self.error

    def __repr__(self):
        return 'Pick(%s)' % self.describe()


def pick(buf8k):
    """Decode both slots of a leg's first 8 KiB and pick its superblock."""
    b = bytes(buf8k)
    slots = [decode_slot(b[0:SB_SIZE]), decode_slot(b[SB_SIZE:2 * SB_SIZE])]
    for i, s in enumerate(slots):
        if s.sb is not None:
            s.sb.slot_index = i
    return Pick(slots)


# ---------------------------------------------------------------------------
# Reading legs through dnv_tgt (dnvtest_read_raw)
# ---------------------------------------------------------------------------

def read_raw(client, bdev, offset_blocks, num_blocks, block_size=LEG_BLOCK_SIZE):
    """Raw bytes of num_blocks (<= 16) blocks of bdev at offset_blocks."""
    import common   # the harness' helpers (late, so the self-test needs nothing else)
    common.check(0 < num_blocks <= MAX_RAW_BLOCKS,
                 'dnvtest_read_raw reads 1 to %d blocks, asked %d' % (MAX_RAW_BLOCKS, num_blocks))
    res = client.call('dnvtest_read_raw', {'bdev': bdev, 'offset_blocks': int(offset_blocks),
                                           'num_blocks': int(num_blocks)})
    if not isinstance(res, dict) or res.get('status') != 'success':
        raise common.TestFail('dnvtest_read_raw of %d blocks at %d on %s failed: %r'
                              % (num_blocks, offset_blocks, bdev,
                                 {k: v for k, v in (res or {}).items() if k != 'data'}
                                 if isinstance(res, dict) else res))
    data = base64.b64decode(res.get('data') or '')
    common.check(len(data) == num_blocks * block_size,
                 'dnvtest_read_raw on %s returned %d bytes for %d blocks'
                 % (bdev, len(data), num_blocks))
    return data


def read_leg_slots(client, bdev):
    """The leg's first 8 KiB: superblock slots A and B (DESIGN 3.1)."""
    return read_raw(client, bdev, 0, 2 * SB_SIZE // LEG_BLOCK_SIZE)


def leg_pick(client, bdev):
    """Pick of a leg's two slots, read now."""
    return pick(read_leg_slots(client, bdev))


def leg_superblock(client, bdev):
    """A leg's superblock (the valid slot with the larger key); TestFail if it has none."""
    import common
    p = leg_pick(client, bdev)
    if p.sb is None:
        raise common.TestFail('leg %s has no superblock: %s' % (bdev, p.error))
    return p.sb


# ---------------------------------------------------------------------------
# Encoding (self-test only; the mirror is the only writer of real superblocks)
# ---------------------------------------------------------------------------

def _uuid_bytes(text):
    return uuidlib.UUID(text).bytes


def encode(sb):
    """4096 bytes of sb (a Superblock), CRC computed, reserved bytes zero."""
    b = bytearray(SB_SIZE)
    b[0:8] = MAGIC
    struct.pack_into('<HH', b, 8, sb.major or MAJOR, sb.minor)
    b[16:32] = _uuid_bytes(sb.array_uuid)
    b[32:48] = _uuid_bytes(sb.leg_uuid)
    struct.pack_into('<Q', b, 48, sb.term)
    b[56:72] = _uuid_bytes(sb.instance)
    struct.pack_into('<Q', b, 72, sb.generation)
    struct.pack_into('<II', b, 80, sb.flags, sb.block_size)
    struct.pack_into('<QQQQ', b, 88, sb.region_blocks, sb.data_offset_blocks, sb.data_blocks,
                     sb.map_area_bytes)
    b[120] = sb.resync_source
    for i, (u, s) in enumerate(sb.members):
        off = _OFF_MEMBERS + i * _MEMBER_SIZE
        b[off:off + 16] = _uuid_bytes(u)
        b[off + 16] = s
    struct.pack_into('<QQ', b, 256, sb.forced_term, sb.forced_generation)
    b[272] = sb.forced_left_out_mask
    struct.pack_into('<Q', b, 288, sb.saved_term)
    b[296:312] = _uuid_bytes(sb.saved_instance)
    struct.pack_into('<Q', b, 312, sb.saved_generation)
    b[320] = sb.saved_maps_present
    struct.pack_into('<I', b, _OFF_CRC, block_crc(b))
    return bytes(b)


def _selftest():
    assert crc32c(b'123456789') == 0xE3069283, hex(crc32c(b'123456789'))
    assert crc32c(b'') == 0
    assert crc32c(b'6789', crc32c(b'12345')) == 0xE3069283
    sb = Superblock()
    sb.major = MAJOR
    sb.array_uuid = str(uuidlib.uuid4())
    legs = [str(uuidlib.uuid4()) for _ in range(3)]
    sb.leg_uuid = legs[1]
    sb.instance = str(uuidlib.uuid4())
    sb.term, sb.generation = 7, 41
    sb.flags = FLAG_ORDERLY_STOP | FLAG_SAVED_MAPS
    sb.block_size, sb.region_blocks, sb.data_offset_blocks = 4096, 256, 256
    sb.data_blocks, sb.map_area_bytes = 256 * 62, 6 * 4096
    sb.resync_source = 1
    sb.members = [(legs[0], HEALTHY), (legs[1], HEALTHY), (legs[2], OUT), (NULL_UUID, EMPTY)]
    sb.saved_term, sb.saved_generation, sb.saved_instance = 7, 41, sb.instance
    sb.saved_maps_present = 0x04
    raw = encode(sb)
    r = decode_slot(raw)
    assert r.valid, r.reason
    assert r.sb.shared_fields() == sb.shared_fields(), (r.sb.shared_fields(), sb.shared_fields())
    assert r.sb.leg_uuid == legs[1] and r.sb.own_slot() == 1
    assert r.sb.healthy_slots() == {0, 1} and r.sb.slots_in(OUT) == {2}
    assert r.sb.flag_names() == ['ORDERLY_STOP', 'SAVED_MAPS']
    bad = bytearray(raw)
    bad[200] ^= 1
    assert not decode_slot(bad).valid and 'CRC' in decode_slot(bad).reason
    # Picks: the newer key wins, either slot.
    older = Superblock()
    older.__dict__.update(sb.__dict__)
    older.generation = 40
    older.members = list(sb.members)
    p = pick(encode(older) + raw)              # gen 40 in A, gen 41 in B
    assert p.sb is not None and p.sb.generation == 41 and p.sb.slot_index == 1, p
    newer_term = Superblock()
    newer_term.__dict__.update(older.__dict__)
    newer_term.term, newer_term.generation = 8, 2
    p = pick(encode(newer_term) + raw)
    assert p.sb.key == (8, 2) and p.sb.slot_index == 0, p
    p = pick(bytes(SB_SIZE) + raw)
    assert p.sb.generation == 41, p
    p = pick(bytes(2 * SB_SIZE))
    assert p.sb is None and 'no valid slot' in p.error, p
    p = pick(raw + raw)
    assert p.sb is None and 'fork' in p.error, p
    major2 = bytearray(raw)
    struct.pack_into('<H', major2, 8, 2)
    struct.pack_into('<I', major2, _OFF_CRC, block_crc(major2))
    p = pick(bytes(major2) + encode(older))
    assert p.sb is None and 'unsupported' in p.error, p
    # A removed leg's own copy compares equal to the healthy legs' copy once
    # its own slot is shown as the healthy legs show it.
    rem = Superblock()
    rem.__dict__.update(sb.__dict__)
    rem.leg_uuid = legs[2]
    rem.members = [(legs[0], HEALTHY), (legs[1], HEALTHY), (legs[2], REMOVED), (NULL_UUID, EMPTY)]
    hl = Superblock()
    hl.__dict__.update(sb.__dict__)
    hl.members = [(legs[0], HEALTHY), (legs[1], HEALTHY), (NULL_UUID, EMPTY), (NULL_UUID, EMPTY)]
    assert decode_slot(encode(rem)).sb.own_removed_as_empty() == decode_slot(encode(hl)).sb.shared_fields()
    print('sbdecode self-test passed')


def main(argv):
    if len(argv) == 2 and argv[1] == '--selftest':
        _selftest()
        return 0
    if len(argv) < 2 or argv[1] in ('-h', '--help'):
        print(__doc__)
        return 2
    rc = 0
    for path in argv[1:]:
        with open(path, 'rb') as f:
            data = f.read(2 * SB_SIZE)
        if len(data) >= 2 * SB_SIZE:
            p = pick(data)
            for i, s in enumerate(p.slots):
                print('%s slot %s: %s' % (path, 'AB'[i], s.sb.describe() if s.valid else s.reason))
            print('%s superblock: %s' % (path, p.describe()))
            rc |= 0 if p.sb is not None else 1
        else:
            r = decode_slot(data)
            print('%s: %s' % (path, r.sb.describe() if r.valid else r.reason))
            rc |= 0 if r.valid else 1
    return rc


if __name__ == '__main__':
    sys.exit(main(sys.argv))
