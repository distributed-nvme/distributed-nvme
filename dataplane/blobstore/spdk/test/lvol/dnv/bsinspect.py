#!/usr/bin/env python3
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# bsinspect: read SPDK blobstore on-disk structures straight from an image file (dnv tests,
# test/lvol/dnv/). Python 3 standard library only. Reads use O_DIRECT into an mmap-aligned
# buffer, so data written by SPDK with O_DIRECT is never shadowed by stale page cache.
# The store must be unloaded, or its process killed, before its image is read.
#
# Layouts (v26.09, lib/blob/blobstore.h, all packed little-endian):
#   struct spdk_bs_super_block   page 0, 4096 bytes, crc at 4092 over bytes 0..4091
#   struct spdk_bs_md_mask       {u8 type; u32 length_in_bits; u8 mask[]}, 5-byte header
#   struct spdk_blob_md_page     {u64 id; u32 sequence_num; u32 reserved0;
#                                 u8 descriptors[4072]; u32 next; u32 crc}
#   descriptor header            {u8 type; u32 length}, then `length` payload bytes
# md page i is at byte (md_start + i) * md_page_size (md_page_size 0 on disk means 4096);
# the masks are at mask_start * md_page_size. A blob id is 0x1_0000_0000 | root_page_index.
# CRC (blob_md_page_calc_crc): spdk_crc32c_update(page, 4092, ~0) ^ ~0, i.e. standard CRC-32C.
#
# Subcommands (output is key=value lines on stdout; diagnostics on stderr):
#   super     --img F                 every super block field, clean=0|1, crc_ok, derived sizes
#   md0       --img F                 exit 0 if md page 0's id equals super_blob, else 1
#   used-md   --img F [--force] [--list]
#                                     set bits of the used-md-page mask (refused if clean=0);
#                                     --list adds the page and blob id lists and
#                                     used_cluster_list (the used-cluster mask as ranges "a-b,c")
#   scan      --img F --boundary BYTES [--tag PREFIX] [--fill BYTE --fill-end BYTES]
#                                     every 4 KiB block of the image's data (holes skipped):
#                                     blocks that start with PREFIX (tags) below / at or above
#                                     BYTES, md pages (id 0x1_xxxx_xxxx, CRC ok) at or above BYTES,
#                                     non-zero blocks in [md end, BYTES), and the blocks in
#                                     [BYTES, fill-end) that are neither a tag nor all BYTE
#   find      --img F --name NAME     root page (id matches index, seq 0, CRC ok) whose xattr
#                                     "name" (trailing NULs stripped) equals NAME
#   root-free --img F --name NAME     descriptor bytes used/free in that root page
#   chain     --img F --name NAME     the blob's md page chain (and its extent pages)
#   corrupt   --img F --page N --offset K --yes
#                                     XOR one byte of md page N (rewrites the whole page)
#   craft     --img F | --out F [--cluster-size N] [--size N] [--md-start N] [--md-len N]
#             [--used-page-mask-start N] [--used-page-mask-len N] [--used-cluster-mask-start N]
#             [--used-cluster-mask-len N] [--used-blobid-mask-start N] [--used-blobid-mask-len N]
#             [--md-page-size N] [--io-unit-size N]
#                                     a version 3 LVOLSTORE super block with these fields (the
#                                     defaults: a consistent layout of a clean 64 MiB store) and a
#                                     valid CRC: written over page 0 of image F (--img), or alone
#                                     into a new 4096-byte file F (--out); numbers may be hex
# Extra subcommands (diagnostics): page --img F --page N; selftest [--dir D].
# root-free and chain also take --blobid ID instead of --name.
#
# Every subcommand that reads an image checks the super block's signature and CRC (craft reads
# none: it writes a super block over page 0). find, root-free and chain check
# the CRC of every md page they use and fail with exit 3 on a mismatch; --no-crc turns these
# CRC failures into warnings.
#
# Exit codes: 0 ok / yes; 1 no (md0 mismatch, find: not found); 2 usage or refused;
#             3 bad on-disk data (signature, CRC, broken chain) or I/O error.

import argparse
import errno
import mmap
import os
import shutil
import struct
import sys
import tempfile

PAGE = 4096                 # SPDK_BS_PAGE_SIZE: sizeof(super block) == sizeof(md page)
CRC_LEN = PAGE - 4          # blob_md_page_calc_crc covers bytes 0..4091
CRC_OFF = 4092
NEXT_OFF = 4088
DESC_OFF = 16
DESC_AREA = 4072            # sizeof(spdk_blob_md_page.descriptors) == SPDK_BS_MAX_DESC_SIZE
DESC_HDR = 5                # u8 type + u32 length
MASK_HDR = 5                # u8 type + u32 length (bits)
INVALID_MD_PAGE = 0xFFFFFFFF
BLOBID_HIGH_BIT = 1 << 32
SIG = b"SPDKBLOB"
CRC_INIT = 0xFFFFFFFF

MASK_USED_PAGES, MASK_USED_CLUSTERS, MASK_USED_BLOBIDS = 0, 1, 2

DESC_PADDING, DESC_EXTENT_RLE, DESC_XATTR, DESC_FLAGS = 0, 1, 2, 3
DESC_XATTR_INTERNAL, DESC_EXTENT_TABLE, DESC_EXTENT_PAGE = 4, 5, 6
DESC_NAMES = {0: "padding", 1: "extent_rle", 2: "xattr", 3: "flags", 4: "xattr_internal",
              5: "extent_table", 6: "extent_page"}

EXIT_OK, EXIT_NO, EXIT_REFUSED, EXIT_BAD = 0, 1, 2, 3

# struct spdk_bs_super_block up to md_page_size (96 bytes), then reserved[3996], crc
SUPER_FMT = "<8sIIIQ" "IIIIIII" "16s" "II" "Q" "II"
SUPER_FIELDS = ("signature", "version", "length", "clean", "super_blob",
                "cluster_size", "used_page_mask_start", "used_page_mask_len",
                "used_cluster_mask_start", "used_cluster_mask_len", "md_start", "md_len",
                "bstype", "used_blobid_mask_start", "used_blobid_mask_len",
                "size", "io_unit_size", "md_page_size")
assert struct.calcsize(SUPER_FMT) == 96


class BsError(Exception):
    def __init__(self, msg, code=EXIT_BAD):
        Exception.__init__(self, msg)
        self.code = code


def warn(msg):
    sys.stderr.write("bsinspect: WARNING: %s\n" % msg)


# ---------------------------------------------------------------------------
# CRC-32C (Castagnoli), reflected polynomial 0x82F63B78, table driven

def _crc_table():
    table = []
    for i in range(256):
        c = i
        for _ in range(8):
            c = (c >> 1) ^ 0x82F63B78 if c & 1 else c >> 1
        table.append(c)
    return table


_CRC_TABLE = _crc_table()


def crc32c_update(data, crc):
    """spdk_crc32c_update(): no pre/post inversion (same as ISA-L crc32_iscsi, SSE4.2 crc32)."""
    t = _CRC_TABLE
    for b in bytes(data):
        crc = (crc >> 8) ^ t[(crc ^ b) & 0xFF]
    return crc


def crc32c(data):
    return crc32c_update(data, CRC_INIT) ^ CRC_INIT


def md_page_crc(page):
    """blob_md_page_calc_crc(): used for md pages and the super block alike."""
    return crc32c_update(page[:CRC_LEN], CRC_INIT) ^ CRC_INIT


def stored_crc(page):
    return struct.unpack_from("<I", page, CRC_OFF)[0]


# ---------------------------------------------------------------------------
# image access (O_DIRECT, mmap-aligned buffers)

class Image:
    def __init__(self, path, write=False):
        self.path = path
        flags = os.O_RDWR if write else os.O_RDONLY
        self.direct = True
        try:
            self.fd = os.open(path, flags | os.O_DIRECT)
        except OSError as e:
            if e.errno != errno.EINVAL:
                raise BsError("cannot open %s: %s" % (path, e.strerror))
            # a file system without O_DIRECT (e.g. old tmpfs): fine for synthetic images only
            warn("%s: O_DIRECT not supported here, reading through the page cache" % path)
            self.fd = os.open(path, flags)
            self.direct = False
        # lseek, not st_size: st_size is 0 for a block device
        self.size = os.lseek(self.fd, 0, os.SEEK_END)

    def close(self):
        os.close(self.fd)

    def _buf(self, length):
        alloc = max(PAGE, (length + PAGE - 1) // PAGE * PAGE)
        return mmap.mmap(-1, alloc)

    def read(self, offset, length):
        """Read exactly `length` bytes at `offset` (both multiples of 512) into a fresh copy."""
        if offset + length > self.size:
            raise BsError("%s: read of %d bytes at %d is beyond the end of the file (%d bytes)"
                          % (self.path, length, offset, self.size))
        buf = self._buf(length)
        try:
            got = 0
            with memoryview(buf) as mv:
                while got < length:
                    n = os.preadv(self.fd, [mv[got:length]], offset + got)
                    if n <= 0:
                        break
                    got += n
            if got != length:
                raise BsError("%s: short read at %d: %d of %d bytes" % (self.path, offset, got, length))
            return bytes(buf[:length])
        except OSError as e:
            raise BsError("%s: read at %d failed: %s" % (self.path, offset, e.strerror))
        finally:
            buf.close()

    def write(self, offset, data):
        buf = self._buf(len(data))
        try:
            buf[:len(data)] = data
            with memoryview(buf) as mv:
                n = os.pwritev(self.fd, [mv[:len(data)]], offset)
            if n != len(data):
                raise BsError("%s: short write at %d: %d of %d bytes" % (self.path, offset, n, len(data)))
            os.fsync(self.fd)
        except OSError as e:
            raise BsError("%s: write at %d failed: %s" % (self.path, offset, e.strerror))
        finally:
            buf.close()


# ---------------------------------------------------------------------------
# super block

class Super:
    pass


def parse_super(raw):
    sb = Super()
    for k, v in zip(SUPER_FIELDS, struct.unpack_from(SUPER_FMT, raw, 0)):
        setattr(sb, k, v)
    sb.crc = stored_crc(raw)
    sb.crc_calc = md_page_crc(raw)
    sb.crc_ok = sb.crc == sb.crc_calc
    # bs_super_set_defaults_if_unset(): 0 means the size fixed before the field existed
    sb.mps = sb.md_page_size or PAGE
    sb.io_unit = sb.io_unit_size or PAGE
    return sb


def load_super(img, no_crc=False):
    raw = img.read(0, PAGE)
    sb = parse_super(raw)
    if sb.signature != SIG:
        raise BsError("%s: no blobstore super block (signature %r)" % (img.path, sb.signature))
    if sb.mps % PAGE != 0 or sb.mps > (1 << 20):
        raise BsError("%s: implausible md_page_size %d" % (img.path, sb.md_page_size))
    if not sb.crc_ok:
        msg = "super block crc mismatch: stored 0x%08x, computed 0x%08x" % (sb.crc, sb.crc_calc)
        if not no_crc:
            raise BsError(msg)
        warn(msg)
    return sb


def bstype_str(b):
    s = b.rstrip(b"\0")
    try:
        t = s.decode("ascii")
        if t.isprintable():
            return t
    except UnicodeDecodeError:
        pass
    return "hex:" + b.hex()


# ---------------------------------------------------------------------------
# masks

def read_mask(img, sb, start, npages, expect_type):
    """Returns (type, length_in_bits, set_bit_count, set_bits_list)."""
    if npages == 0:
        return None
    raw = img.read(start * sb.mps, npages * sb.mps)
    mtype, nbits = struct.unpack_from("<BI", raw, 0)
    if mtype != expect_type:
        raise BsError("mask at page %d has type %d, expected %d" % (start, mtype, expect_type))
    if nbits > (npages * sb.mps - MASK_HDR) * 8:
        raise BsError("mask at page %d claims %d bits, more than its %d pages hold"
                      % (start, nbits, npages))
    nbytes = (nbits + 7) // 8
    # bit i is bit (i % 8) of byte i // 8 (spdk_bit_array_store_mask); linear in the mask size
    bits = [i * 8 + b for i, byte in enumerate(raw[MASK_HDR:MASK_HDR + nbytes]) if byte
            for b in range(8) if (byte >> b) & 1 and i * 8 + b < nbits]
    return mtype, nbits, len(bits), bits


# ---------------------------------------------------------------------------
# md pages

class MdPage:
    pass


def parse_md_page(idx, raw):
    p = MdPage()
    p.idx = idx
    p.raw = raw[:PAGE]
    p.id, p.seq, p.reserved0 = struct.unpack_from("<QII", raw, 0)
    p.next, p.crc = struct.unpack_from("<II", raw, NEXT_OFF)
    p.crc_calc = md_page_crc(raw)
    p.crc_ok = p.crc == p.crc_calc
    return p


def is_root_candidate(idx, page_id, seq):
    # bs_load_cur_md_page_valid(): a chain's first page has sequence 0 and id == its blob id
    return seq == 0 and page_id == (BLOBID_HIGH_BIT | idx)


def read_md_page(img, sb, idx):
    if idx >= sb.md_len:
        raise BsError("md page %d out of range (md_len %d)" % (idx, sb.md_len))
    return parse_md_page(idx, img.read((sb.md_start + idx) * sb.mps, sb.mps))


def iter_md_pages_raw(img, sb, chunk_pages=256):
    """Yield (idx, raw_first_4096_bytes) for every md page, reading in chunks."""
    idx = 0
    while idx < sb.md_len:
        n = min(chunk_pages, sb.md_len - idx)
        data = img.read((sb.md_start + idx) * sb.mps, n * sb.mps)
        for k in range(n):
            yield idx + k, data[k * sb.mps:k * sb.mps + PAGE]
        idx += n


class Desc:
    pass


def walk_descriptors(raw):
    """Walk the descriptor area like blob_parse_page(). Returns (descs, used_bytes, end_reason)."""
    descs = []
    cur = 0
    reason = "area_end"
    while cur < DESC_AREA:
        dtype, dlen = struct.unpack_from("<BI", raw, DESC_OFF + cur)
        if dtype == DESC_PADDING and dlen == 0:
            reason = "padding"
            break
        if cur + DESC_HDR + dlen > DESC_AREA:
            raise BsError("descriptor type %d at byte %d has length %d, past the descriptor area"
                          % (dtype, DESC_OFF + cur, dlen))
        d = Desc()
        d.off, d.type, d.length = cur, dtype, dlen
        d.payload = raw[DESC_OFF + cur + DESC_HDR:DESC_OFF + cur + DESC_HDR + dlen]
        descs.append(d)
        cur += DESC_HDR + dlen
        if cur + DESC_HDR > DESC_AREA:
            reason = "area_end"
            break
    return descs, min(cur, DESC_AREA), reason


def parse_xattr(payload):
    name_len, value_len = struct.unpack_from("<HH", payload, 0)
    name = payload[4:4 + name_len]
    value = payload[4 + name_len:4 + name_len + value_len]
    return name.decode("utf-8", "replace"), value


def parse_extent_table(payload):
    num_clusters = struct.unpack_from("<Q", payload, 0)[0]
    n = (len(payload) - 8) // 8
    entries = [struct.unpack_from("<II", payload, 8 + 8 * i) for i in range(n)]
    return num_clusters, entries


def xattr_value_str(value):
    # lib/lvol pads names with NULs to SPDK_LVOL_NAME_MAX (lvol.c:1126-1129); strip them
    return value.rstrip(b"\0").decode("utf-8", "replace")


def page_name(page_raw):
    """The value of xattr "name" in this page, or None."""
    try:
        descs, _, _ = walk_descriptors(page_raw)
    except BsError:
        return None
    for d in descs:
        if d.type == DESC_XATTR and d.length >= 4:
            n, v = parse_xattr(d.payload)
            if n == "name":
                return xattr_value_str(v)
    return None


def load_chain(img, sb, root_idx, no_crc):
    """Follow the chain from root page root_idx. Returns a list of MdPage."""
    blobid = BLOBID_HIGH_BIT | root_idx
    pages = []
    seen = set()
    idx = root_idx
    while True:
        if idx in seen:
            raise BsError("chain of blob 0x%x loops at md page %d" % (blobid, idx))
        seen.add(idx)
        p = read_md_page(img, sb, idx)
        if p.id != blobid:
            raise BsError("chain of blob 0x%x: md page %d has id 0x%x" % (blobid, idx, p.id))
        if p.seq != len(pages):
            raise BsError("chain of blob 0x%x: md page %d has sequence %d, expected %d"
                          % (blobid, idx, p.seq, len(pages)))
        check_page_crc(p, no_crc)
        pages.append(p)
        if p.next == INVALID_MD_PAGE:
            return pages
        idx = p.next


def check_page_crc(p, no_crc):
    if p.crc_ok:
        return
    msg = "md page %d crc mismatch: stored 0x%08x, computed 0x%08x" % (p.idx, p.crc, p.crc_calc)
    if no_crc:
        warn(msg)
        return
    raise BsError(msg)


def find_by_name(img, sb, name, no_crc):
    """Returns (matching root page indexes, list of candidate root pages whose CRC failed)."""
    matches = []
    bad = []
    for idx, raw in iter_md_pages_raw(img, sb):
        page_id, seq = struct.unpack_from("<QI", raw, 0)
        if not is_root_candidate(idx, page_id, seq):
            continue
        crc_ok = stored_crc(raw) == md_page_crc(raw)
        if not crc_ok:
            bad.append(idx)
            if not no_crc:
                continue
        n = page_name(raw)
        if n is None:
            nxt = struct.unpack_from("<I", raw, NEXT_OFF)[0]
            if nxt != INVALID_MD_PAGE and crc_ok:
                try:
                    for p in load_chain(img, sb, idx, True)[1:]:
                        n = page_name(p.raw)
                        if n is not None:
                            break
                except BsError:
                    n = None
        if n == name:
            matches.append(idx)
    return matches, bad


def resolve_root(img, sb, args):
    """The root page index named by --name or --blobid."""
    if args.blobid is not None:
        bid = int(args.blobid, 0)
        idx = bid & 0xFFFFFFFF
        if bid != (BLOBID_HIGH_BIT | idx):
            raise BsError("%s is not a blob id (expected 0x1_0000_0000 | page)" % args.blobid,
                          EXIT_REFUSED)
        return idx
    matches, bad = find_by_name(img, sb, args.name, args.no_crc)
    if not matches:
        if bad:
            raise BsError("no root page named %r; %d root page(s) failed their crc: %s"
                          % (args.name, len(bad), ",".join(map(str, bad))))
        raise BsError("no root page named %r" % args.name, EXIT_NO)
    if len(matches) > 1:
        warn("%d root pages named %r (%s); using the first"
             % (len(matches), args.name, ",".join(map(str, matches))))
    return matches[0]


# ---------------------------------------------------------------------------
# output

def out(key, value):
    sys.stdout.write("%s=%s\n" % (key, value))


def hx(v):
    return "0x%x" % v


def ranges_str(bits):
    """Sorted bit indexes as runs "a-b,c" (b inclusive; a single bit is "a"); "" if none."""
    runs = []
    for b in sorted(bits):
        if runs and b == runs[-1][1] + 1:
            runs[-1][1] = b
        else:
            runs.append([b, b])
    return ",".join("%d" % a if a == b else "%d-%d" % (a, b) for a, b in runs)


# ---------------------------------------------------------------------------
# subcommands

def cmd_super(img, args):
    sb = load_super(img, args.no_crc)
    out("signature", sb.signature.decode("ascii", "replace"))
    out("version", sb.version)
    out("length", sb.length)
    out("clean", sb.clean)
    out("super_blob", hx(sb.super_blob))
    out("cluster_size", sb.cluster_size)
    out("used_page_mask_start", sb.used_page_mask_start)
    out("used_page_mask_len", sb.used_page_mask_len)
    out("used_cluster_mask_start", sb.used_cluster_mask_start)
    out("used_cluster_mask_len", sb.used_cluster_mask_len)
    out("md_start", sb.md_start)
    out("md_len", sb.md_len)
    out("bstype", bstype_str(sb.bstype))
    out("used_blobid_mask_start", sb.used_blobid_mask_start)
    out("used_blobid_mask_len", sb.used_blobid_mask_len)
    out("size", sb.size)
    out("io_unit_size", sb.io_unit_size)
    out("md_page_size", sb.md_page_size)
    out("crc", "0x%08x" % sb.crc)
    out("crc_calc", "0x%08x" % sb.crc_calc)
    out("crc_ok", int(sb.crc_ok))
    # derived
    out("md_page_size_effective", sb.mps)
    out("io_unit_size_effective", sb.io_unit)
    total_clusters = sb.size // sb.cluster_size if sb.cluster_size else 0
    out("total_clusters", total_clusters)
    gap = sb.used_blobid_mask_start - sb.used_cluster_mask_start
    out("max_used_cluster_mask_len", gap)
    # clusters the on-disk gap can describe: 8 * (gap * page - 5)
    out("max_clusters_in_gap", max(0, 8 * (gap * sb.mps - MASK_HDR)))
    out("md_end", sb.md_start + sb.md_len)
    out("image_size", img.size)
    return EXIT_OK


def cmd_md0(img, args):
    sb = load_super(img, args.no_crc)
    p = read_md_page(img, sb, 0)
    out("md0_id", hx(p.id))
    out("super_blob", hx(sb.super_blob))
    out("md0_crc_ok", int(p.crc_ok))
    ok = p.id == sb.super_blob
    out("md0_ok", int(ok))
    sys.stdout.write("md page 0 holds blob 0x%x, super blob is 0x%x\n" % (p.id, sb.super_blob))
    return EXIT_OK if ok else EXIT_NO


def cmd_used_md(img, args):
    sb = load_super(img, args.no_crc)
    out("clean", sb.clean)
    if sb.clean != 1:
        if not args.force:
            sys.stderr.write("bsinspect: the store is not clean (clean=%d): the masks on disk are "
                             "stale until a clean unload; refusing (use --force)\n" % sb.clean)
            return EXIT_REFUSED
        warn("clean=%d: the masks on disk are stale" % sb.clean)
    m = read_mask(img, sb, sb.used_page_mask_start, sb.used_page_mask_len, MASK_USED_PAGES)
    _, nbits, count, bits = m
    if nbits != sb.md_len:
        warn("used-md-page mask has %d bits, md_len is %d" % (nbits, sb.md_len))
    out("md_len", sb.md_len)
    out("mask_bits", nbits)
    out("used_md_pages", count)
    out("free_md_pages", sb.md_len - count)
    if args.list:
        out("used_md_page_list", ",".join(map(str, bits)))
    c = read_mask(img, sb, sb.used_cluster_mask_start, sb.used_cluster_mask_len, MASK_USED_CLUSTERS)
    if c:
        out("cluster_mask_bits", c[1])
        out("used_clusters", c[2])
        if args.list:
            out("used_cluster_list", ranges_str(c[3]))
    b = read_mask(img, sb, sb.used_blobid_mask_start, sb.used_blobid_mask_len, MASK_USED_BLOBIDS)
    if b:
        out("used_blobids", b[2])
        if args.list:
            out("used_blobid_list", ",".join(map(str, b[3])))
    return EXIT_OK


def cmd_find(img, args):
    sb = load_super(img, args.no_crc)
    matches, bad = find_by_name(img, sb, args.name, args.no_crc)
    out("name", args.name)
    out("matches", len(matches))
    if bad:
        out("crc_bad_root_pages", ",".join(map(str, bad)))
    if not matches:
        if bad and not args.no_crc:
            sys.stderr.write("bsinspect: ERROR: %r not found, and %d root page(s) failed their crc: "
                             "%s\n" % (args.name, len(bad), ",".join(map(str, bad))))
            return EXIT_BAD
        sys.stderr.write("bsinspect: no root page named %r\n" % args.name)
        return EXIT_NO
    if bad:
        # without --no-crc these pages were skipped, so none of them is a match
        warn("root page(s) %s failed their crc%s" % (",".join(map(str, bad)),
                                                     " (--no-crc: still matched by name)" if args.no_crc else ""))
    if len(matches) > 1:
        warn("%d root pages named %r" % (len(matches), args.name))
        out("match_pages", ",".join(map(str, matches)))
    idx = matches[0]
    out("page", idx)
    out("blobid", hx(BLOBID_HIGH_BIT | idx))
    out("crc_ok", int(idx not in bad))
    return EXIT_OK


def cmd_root_free(img, args):
    sb = load_super(img, args.no_crc)
    idx = resolve_root(img, sb, args)
    p = read_md_page(img, sb, idx)
    check_page_crc(p, args.no_crc)
    descs, used, reason = walk_descriptors(p.raw)
    free = DESC_AREA - used
    et_entries = 0
    et_alloc = 0
    et_descs = 0
    num_clusters = None
    for d in descs:
        if d.type == DESC_EXTENT_TABLE:
            et_descs += 1
            num_clusters, entries = parse_extent_table(d.payload)
            et_entries += len(entries)
            et_alloc += sum(1 for pi, _ in entries if pi != 0)
    out("page", idx)
    out("blobid", hx(BLOBID_HIGH_BIT | idx))
    out("name", page_name(p.raw))
    out("used_bytes", used)
    out("free_bytes", free)
    out("extra_entries", free // 8)
    out("extent_table_entries", et_entries)
    out("extent_table_allocated", et_alloc)
    out("extent_table_descs", et_descs)
    if num_clusters is not None:
        out("num_clusters", num_clusters)
    out("descriptors", ",".join("%s:%d" % (DESC_NAMES.get(d.type, str(d.type)), DESC_HDR + d.length)
                                for d in descs))
    out("desc_end", reason)
    out("next", hx(p.next))
    out("chain_continues", int(p.next != INVALID_MD_PAGE))
    out("crc_ok", int(p.crc_ok))
    return EXIT_OK


def cmd_chain(img, args):
    sb = load_super(img, args.no_crc)
    idx = resolve_root(img, sb, args)
    pages = load_chain(img, sb, idx, args.no_crc)
    out("blobid", hx(BLOBID_HIGH_BIT | idx))
    out("name", page_name(pages[0].raw))
    out("chain", ",".join(str(p.idx) for p in pages))
    out("chain_len", len(pages))
    for k, p in enumerate(pages):
        out("chain_page_%d" % k, p.idx)
    eps = []
    num_clusters = None
    for p in pages:
        descs, _, _ = walk_descriptors(p.raw)
        for d in descs:
            if d.type == DESC_EXTENT_TABLE:
                num_clusters, entries = parse_extent_table(d.payload)
                eps.extend(pi for pi, _ in entries if pi != 0)
    if num_clusters is not None:
        out("num_clusters", num_clusters)
    out("extent_pages", ",".join(map(str, eps)))
    out("extent_pages_count", len(eps))
    bad = []
    for e in eps:
        ep = read_md_page(img, sb, e)
        if not ep.crc_ok:
            bad.append(e)
            check_page_crc(ep, args.no_crc)
        elif ep.id != (BLOBID_HIGH_BIT | idx):
            warn("extent page %d has id 0x%x, not the blob's" % (e, ep.id))
    out("crc_ok", int(not bad))
    return EXIT_OK


def cmd_page(img, args):
    sb = load_super(img, args.no_crc)
    p = read_md_page(img, sb, args.page)
    out("page", p.idx)
    out("byte_offset", (sb.md_start + p.idx) * sb.mps)
    out("id", hx(p.id))
    out("sequence_num", p.seq)
    out("next", hx(p.next))
    out("crc", "0x%08x" % p.crc)
    out("crc_calc", "0x%08x" % p.crc_calc)
    out("crc_ok", int(p.crc_ok))
    if p.raw == bytes(PAGE):
        kind = "zero"
    elif is_root_candidate(p.idx, p.id, p.seq):
        kind = "root"
    elif p.seq == 0 and p.raw[DESC_OFF] == DESC_EXTENT_PAGE:
        kind = "extent"
    elif p.seq > 0:
        kind = "chain"
    else:
        kind = "other"
    out("kind", kind)
    try:
        descs, used, reason = walk_descriptors(p.raw)
        out("used_bytes", used)
        out("desc_end", reason)
        out("descriptors", ",".join("%s:%d" % (DESC_NAMES.get(d.type, str(d.type)), DESC_HDR + d.length)
                                    for d in descs))
        for d in descs:
            if d.type in (DESC_XATTR, DESC_XATTR_INTERNAL) and d.length >= 4:
                n, v = parse_xattr(d.payload)
                out("xattr%s.%s" % ("_internal" if d.type == DESC_XATTR_INTERNAL else "", n),
                    xattr_value_str(v) if n in ("name", "uuid") else v.hex())
            elif d.type == DESC_EXTENT_TABLE:
                nc, entries = parse_extent_table(d.payload)
                out("extent_table", "num_clusters:%d entries:%s" %
                    (nc, ",".join("%d*%d" % (pi, np) for pi, np in entries)))
            elif d.type == DESC_EXTENT_PAGE:
                start = struct.unpack_from("<I", d.payload, 0)[0]
                cl = [struct.unpack_from("<I", d.payload, 4 + 4 * i)[0]
                      for i in range((d.length - 4) // 4)]
                out("extent_page", "start_cluster:%d clusters:%d allocated:%d"
                    % (start, len(cl), sum(1 for c in cl if c)))
    except BsError as e:
        out("descriptors", "unparsable(%s)" % e)
    return EXIT_OK


SCAN_CHUNK = 1 << 20        # bytes read at a time
SCAN_LIST_MAX = 20          # offsets listed per finding
MD_ID_HIGH = struct.pack("<I", 1)   # bytes 4..7 of an md page: the high half of 0x1_xxxx_xxxx


def data_extents(img, start, end):
    """Yield (offset, length) of the parts of [start, end) that hold data, in whole 4 KiB blocks;
    holes are skipped (SEEK_DATA/SEEK_HOLE). Without that support, [start, end) is one part."""
    seek_data = getattr(os, "SEEK_DATA", None)
    seek_hole = getattr(os, "SEEK_HOLE", None)
    if seek_data is None or seek_hole is None:
        if start < end:
            yield start, end - start
        return
    off = start
    while off < end:
        try:
            d = os.lseek(img.fd, off, seek_data)
        except OSError as e:
            if e.errno == errno.ENXIO:          # no data at or after off
                return
            if e.errno in (errno.EINVAL, errno.EOPNOTSUPP):
                yield off, end - off
                return
            raise BsError("%s: SEEK_DATA at %d failed: %s" % (img.path, off, e.strerror))
        if d >= end:
            return
        try:
            h = os.lseek(img.fd, d, seek_hole)
        except OSError:
            h = end
        d = max(off, d // PAGE * PAGE)
        h = min(end, max(d + PAGE, (h + PAGE - 1) // PAGE * PAGE))
        yield d, h - d
        off = h


def iter_blocks(img, off, length):
    """Yield (offset, 4 KiB block) over [off, off + length), read in SCAN_CHUNK pieces."""
    end = off + length
    while off < end:
        n = min(SCAN_CHUNK, end - off)
        data = img.read(off, n)
        for k in range(0, n, PAGE):
            yield off + k, data[k:k + PAGE]
        off += n


def tag_text(block):
    """The text of a tag block: up to the first NUL or newline (at most 128 bytes), no blanks."""
    t = block[:128].split(b"\0", 1)[0].split(b"\n", 1)[0]
    return t.decode("ascii", "replace").replace(" ", "_")


def cmd_scan(img, args):
    sb = load_super(img, args.no_crc)
    end = img.size // PAGE * PAGE
    boundary = args.boundary
    if boundary % PAGE != 0 or not 0 < boundary <= end:
        raise BsError("--boundary %d must be a multiple of %d inside the image (%d bytes)"
                      % (boundary, PAGE, end), EXIT_REFUSED)
    if args.fill is not None:
        if args.fill_end is None or args.fill_end % PAGE != 0 or not boundary <= args.fill_end <= end:
            raise BsError("--fill needs --fill-end, a multiple of %d from --boundary to the image end"
                          % PAGE, EXIT_REFUSED)
    tag = args.tag.encode() if args.tag else None
    md_end = (sb.md_start + sb.md_len) * sb.mps
    out("image_size", img.size)
    out("boundary", boundary)
    out("md_start", sb.md_start)
    out("md_len", sb.md_len)
    out("md_end_bytes", md_end)
    out("md_end_past_boundary", int(md_end > boundary))

    # every data block: tags anywhere, md pages (cheap id test first, then the CRC) at or above
    tags = []
    md_above = []
    scanned = 0
    for off, length in data_extents(img, 0, end):
        scanned += length
        for boff, block in iter_blocks(img, off, length):
            if tag is not None and block.startswith(tag):
                tags.append((boff, tag_text(block)))
            elif (boff >= boundary and block[4:8] == MD_ID_HIGH
                  and stored_crc(block) == md_page_crc(block)):
                md_above.append(boff)
    out("data_bytes_scanned", scanned)
    if tag is not None:
        out("tags_below", sum(1 for o, _ in tags if o < boundary))
        out("tags_at_or_above", sum(1 for o, _ in tags if o >= boundary))
        for o, t in tags:
            out("tag", "%d %s" % (o, t))
    out("md_pages_at_or_above", len(md_above))
    out("md_page_offsets_at_or_above", ",".join(map(str, md_above[:SCAN_LIST_MAX])))

    # [md end, boundary) must read zeros (a hole reads zeros too)
    slack_blocks = 0
    nonzero = []
    zero = bytes(PAGE)
    if md_end < boundary:
        for boff, block in iter_blocks(img, md_end, boundary - md_end):
            slack_blocks += 1
            if block != zero:
                nonzero.append(boff)
    out("slack_blocks", slack_blocks)
    out("nonzero_slack_blocks", len(nonzero))
    out("nonzero_slack_offsets", ",".join(map(str, nonzero[:SCAN_LIST_MAX])))

    # [boundary, fill end): every block that is not a tag still holds the fill byte
    if args.fill is not None:
        pat = bytes([args.fill & 0xFF]) * PAGE
        checked = 0
        changed = []
        for boff, block in iter_blocks(img, boundary, args.fill_end - boundary):
            if tag is not None and block.startswith(tag):
                continue
            checked += 1
            if block != pat:
                changed.append(boff)
        out("fill_blocks_checked", checked)
        out("fill_blocks_changed", len(changed))
        out("fill_changed_offsets", ",".join(map(str, changed[:SCAN_LIST_MAX])))
    return EXIT_OK


def cmd_corrupt(img_path, args):
    if not args.yes:
        sys.stderr.write("bsinspect: corrupt writes to %s; refusing without --yes\n" % img_path)
        return EXIT_REFUSED
    img = Image(img_path, write=True)
    try:
        sb = load_super(img, args.no_crc)
        if args.page >= sb.md_len:
            raise BsError("md page %d out of range (md_len %d)" % (args.page, sb.md_len), EXIT_REFUSED)
        if not 0 <= args.offset < sb.mps:
            raise BsError("offset %d is outside the md page (0..%d)" % (args.offset, sb.mps - 1),
                          EXIT_REFUSED)
        mask = int(args.xor, 0) & 0xFF
        if mask == 0:
            raise BsError("--xor must not be 0", EXIT_REFUSED)
        off = (sb.md_start + args.page) * sb.mps
        raw = bytearray(img.read(off, sb.mps))
        before = parse_md_page(args.page, bytes(raw))
        old = raw[args.offset]
        raw[args.offset] = old ^ mask
        img.write(off, bytes(raw))
        after = parse_md_page(args.page, img.read(off, sb.mps))
        out("page", args.page)
        out("offset", args.offset)
        out("byte_offset", off + args.offset)
        out("old", "0x%02x" % old)
        out("new", "0x%02x" % (old ^ mask))
        out("crc_ok_before", int(before.crc_ok))
        out("crc_ok_after", int(after.crc_ok))
        return EXIT_OK
    finally:
        img.close()


# craft: the fields an option sets, with their defaults. The defaults are the layout
# spdk_bs_init() writes for a clean 64 MiB store of 1 MiB clusters and 64 md pages: the super
# block, then one page each for the used-page, used-cluster and used-blobid masks, then md pages.
CRAFT_FIELDS = (
    ("cluster_size", 1 << 20), ("size", 64 << 20), ("md_start", 4), ("md_len", 64),
    ("used_page_mask_start", 1), ("used_page_mask_len", 1),
    ("used_cluster_mask_start", 2), ("used_cluster_mask_len", 1),
    ("used_blobid_mask_start", 3), ("used_blobid_mask_len", 1),
    ("md_page_size", PAGE), ("io_unit_size", PAGE))
CRAFT_BSTYPE = b"LVOLSTORE"


def craft_super(**fields):
    """A super block page of version 3, bstype LVOLSTORE, clean, super blob at md page 0, with
    the given fields over CRAFT_FIELDS' defaults and a valid CRC. Raises BsError (refused) for a
    value that does not fit its field."""
    f = dict(CRAFT_FIELDS)
    for k, v in fields.items():
        if k not in f:
            raise BsError("craft: unknown field %s" % k, EXIT_REFUSED)
        if v is not None:
            f[k] = v
    raw = bytearray(PAGE)
    try:
        struct.pack_into(SUPER_FMT, raw, 0, SIG, 3, PAGE, 1, BLOBID_HIGH_BIT | 0,
                         f["cluster_size"], f["used_page_mask_start"], f["used_page_mask_len"],
                         f["used_cluster_mask_start"], f["used_cluster_mask_len"],
                         f["md_start"], f["md_len"], CRAFT_BSTYPE.ljust(16, b"\0"),
                         f["used_blobid_mask_start"], f["used_blobid_mask_len"],
                         f["size"], f["io_unit_size"], f["md_page_size"])
    except struct.error as e:
        raise BsError("craft: a value does not fit its field: %s" % e, EXIT_REFUSED)
    struct.pack_into("<I", raw, CRC_OFF, md_page_crc(raw))
    return bytes(raw)


def cmd_craft(args):
    raw = craft_super(**{k: getattr(args, k) for k, _ in CRAFT_FIELDS})
    if args.out is not None:
        try:
            with open(args.out, "wb") as f:
                f.write(raw)
        except OSError as e:
            raise BsError("cannot write %s: %s" % (args.out, e.strerror))
        out("written", args.out)
    else:
        if not os.path.exists(args.img):
            raise BsError("%s does not exist" % args.img, EXIT_REFUSED)
        img = Image(args.img, write=True)
        try:
            if img.size < PAGE:
                raise BsError("%s is smaller than a page" % args.img, EXIT_REFUSED)
            img.write(0, raw)
        finally:
            img.close()
        out("written", args.img)
    sb = parse_super(raw)
    for k, _ in CRAFT_FIELDS:
        out(k, getattr(sb, k))
    out("crc", "0x%08x" % sb.crc)
    return EXIT_OK


# ---------------------------------------------------------------------------
# offline self test (no SPDK): CRC vectors and a synthetic image with md_page_size 0

def _desc(dtype, payload):
    return struct.pack("<BI", dtype, len(payload)) + payload


def _xattr(name, value, internal=False):
    n = name.encode()
    return _desc(DESC_XATTR_INTERNAL if internal else DESC_XATTR,
                 struct.pack("<HH", len(n), len(value)) + n + value)


def _md_page(page_id, seq, descs, nxt=INVALID_MD_PAGE):
    body = b"".join(descs)
    assert len(body) <= DESC_AREA
    raw = bytearray(PAGE)
    struct.pack_into("<QII", raw, 0, page_id, seq, 0)
    raw[DESC_OFF:DESC_OFF + len(body)] = body
    struct.pack_into("<I", raw, NEXT_OFF, nxt)
    struct.pack_into("<I", raw, CRC_OFF, md_page_crc(raw))
    return bytes(raw)


def _mask(mtype, nbits, bits):
    v = 0
    for b in bits:
        v |= 1 << b
    raw = bytearray(PAGE)
    struct.pack_into("<BI", raw, 0, mtype, nbits)
    nb = (nbits + 7) // 8
    raw[MASK_HDR:MASK_HDR + nb] = v.to_bytes(nb, "little")
    return bytes(raw)


def build_synthetic(path):
    """A small blobstore image: md_page_size=0 and io_unit_size=0 on disk (pre-field format)."""
    cluster = 1 << 20
    md_len = 64
    size = 64 * cluster
    md_start = 4                       # super, page mask, cluster mask, blobid mask
    sbraw = bytearray(PAGE)
    struct.pack_into(SUPER_FMT, sbraw, 0, SIG, 3, PAGE, 1, BLOBID_HIGH_BIT | 0,
                     cluster, 1, 1, 2, 1, md_start, md_len, b"LVOLSTORE".ljust(16, b"\0"),
                     3, 1, size, 0, 0)
    struct.pack_into("<I", sbraw, CRC_OFF, md_page_crc(sbraw))
    flags = _desc(DESC_FLAGS, struct.pack("<QQQ", 0x6, 0, 0))
    lvs_root = _md_page(BLOBID_HIGH_BIT | 0, 0, [flags, _xattr("name", b"lvsX\0"),
                                                  _xattr("uuid", b"u" * 36 + b"\0")])
    # lvol "lvX" at root page 1, chain 1 -> 5; extent table split over both pages
    et1 = _desc(DESC_EXTENT_TABLE, struct.pack("<Q", 2048) + struct.pack("<II", 3, 1)
                + struct.pack("<II", 0, 1))
    et2 = _desc(DESC_EXTENT_TABLE, struct.pack("<Q", 2048) + struct.pack("<II", 4, 1)
                + struct.pack("<II", 0, 1))
    lv_root = _md_page(BLOBID_HIGH_BIT | 1, 0, [flags, _xattr("name", b"lvX".ljust(64, b"\0")),
                                                 _xattr("uuid", b"v" * 36 + b"\0"), et1], nxt=5)
    lv_chain = _md_page(BLOBID_HIGH_BIT | 1, 1, [et2])
    ep = []
    for start in (0, 1024):
        ep.append(_md_page(BLOBID_HIGH_BIT | 1, 0, [_desc(
            DESC_EXTENT_PAGE, struct.pack("<I", start) + struct.pack("<512I", *([7] + [0] * 511)))]))
    with open(path, "wb") as f:
        f.truncate(size)
        f.seek(0)
        f.write(bytes(sbraw))
        f.write(_mask(MASK_USED_PAGES, md_len, [0, 1, 3, 4, 5]))
        f.write(_mask(MASK_USED_CLUSTERS, 64, [0, 7]))
        f.write(_mask(MASK_USED_BLOBIDS, md_len, [0, 1]))
        for idx, raw in ((0, lvs_root), (1, lv_root), (3, ep[0]), (4, ep[1]), (5, lv_chain)):
            f.seek((md_start + idx) * PAGE)
            f.write(raw)
    return {"used_md_pages": 5, "lv_page": 1, "chain": "1,5", "extent_pages": "3,4"}


def build_scan_vector(path):
    """build_synthetic(), plus blocks for scan around a 1 MiB boundary. The md end is page 68
    (byte 278528), so [278528, 1 MiB) is the slack; [1 MiB, 3 MiB) is filled with 0xA5."""
    build_synthetic(path)
    mib = 1 << 20

    def tagblock(text):
        return text.encode().ljust(PAGE, b"\0")

    with open(path, "r+b") as f:
        for off, data in ((mib, b"\xa5" * (2 * mib)),
                          (mib, tagblock("SELFTAG|a|0|n")),        # the first block past it
                          (2 * mib, tagblock("SELFTAG|a|1|n")),
                          (mib + 2 * PAGE, bytes(PAGE)),            # one fill block changed
                          (5 * mib, tagblock("SELFTAG|b|0|n")),     # past the filled area
                          (768 * 1024, tagblock("SELFTAG|c|0|n")),  # below it, in the slack
                          (512 * 1024, b"\x01" * PAGE),             # a non-zero slack block
                          (4 * mib, _md_page(BLOBID_HIGH_BIT | 9, 0,   # an md page past it
                                             [_desc(DESC_FLAGS, struct.pack("<QQQ", 0, 0, 0))]))):
            f.seek(off)
            f.write(data)
    return {"boundary": mib, "fill_end": 3 * mib, "md_end_bytes": 68 * PAGE,
            "slack_blocks": (mib - 68 * PAGE) // PAGE, "fill_blocks_checked": 2 * mib // PAGE - 2,
            "tags": ["786432 SELFTAG|c|0|n", "1048576 SELFTAG|a|0|n", "2097152 SELFTAG|a|1|n",
                     "5242880 SELFTAG|b|0|n"]}


def _run(argv):
    """Run main() in-process, capturing stdout. Returns (rc, {key: value}); a key printed more
    than once also has the list of its values under "key[]"."""
    import io
    old = sys.stdout
    sys.stdout = io.StringIO()
    try:
        rc = main(argv)
        text = sys.stdout.getvalue()
    finally:
        sys.stdout = old
    kv = {}
    for line in text.splitlines():
        if "=" in line:
            k, v = line.split("=", 1)
            kv[k] = v
            kv.setdefault(k + "[]", []).append(v)
    return rc, kv


def cmd_selftest(args):
    failures = []

    def check(cond, what):
        out("check", "%s %s" % ("ok" if cond else "FAIL", what))
        if not cond:
            failures.append(what)

    # RFC 3720 B.4 vectors and the usual check value
    check(crc32c(b"123456789") == 0xE3069283, "crc32c('123456789')=0xe3069283")
    check(crc32c(bytes(32)) == 0x8A9136AA, "crc32c(32 x 00)=0x8a9136aa")
    check(crc32c(b"\xff" * 32) == 0x62A8AB43, "crc32c(32 x ff)=0x62a8ab43")
    check(crc32c(bytes(range(32))) == 0x46DD794E, "crc32c(00..1f)=0x46dd794e")

    d = tempfile.mkdtemp(prefix="bsinspect.", dir=args.dir)
    try:
        img = os.path.join(d, "synthetic.img")
        exp = build_synthetic(img)
        rc, kv = _run(["super", "--img", img])
        check(rc == 0 and kv.get("clean") == "1" and kv.get("crc_ok") == "1", "super: clean=1 crc_ok=1")
        check(kv.get("md_page_size") == "0" and kv.get("md_page_size_effective") == "4096",
              "super: md_page_size 0 => 4096")
        check(kv.get("bstype") == "LVOLSTORE" and kv.get("super_blob") == "0x100000000", "super: bstype, super_blob")
        check(kv.get("max_used_cluster_mask_len") == "1" and kv.get("max_clusters_in_gap") == "32728",
              "super: gap of 1 page covers 32728 clusters")
        rc, kv = _run(["md0", "--img", img])
        check(rc == 0 and kv.get("md0_ok") == "1", "md0: ok")
        rc, kv = _run(["used-md", "--img", img])
        check(rc == 0 and kv.get("used_md_pages") == str(exp["used_md_pages"]), "used-md: 5")
        check("used_cluster_list" not in kv, "used-md: no used_cluster_list without --list")
        rc, kv = _run(["used-md", "--img", img, "--list"])
        check(rc == 0 and kv.get("used_md_page_list") == "0,1,3,4,5" and kv.get("used_cluster_list") == "0,7",
              "used-md --list: pages 0,1,3,4,5, used_cluster_list 0,7")
        check(ranges_str([9, 1, 3, 2, 10, 5]) == "1-3,5,9-10" and ranges_str([]) == "",
              "ranges_str: 1-3,5,9-10 and empty")
        # scan: the plain image has nothing past a 1 MiB boundary; the vector has one of each
        rc, kv = _run(["scan", "--img", img, "--boundary", "1048576", "--tag", "SELFTAG|"])
        check(rc == 0 and kv.get("tags_below") == "0" and kv.get("tags_at_or_above") == "0"
              and kv.get("md_pages_at_or_above") == "0" and kv.get("nonzero_slack_blocks") == "0"
              and kv.get("md_end_bytes") == "278528" and kv.get("md_end_past_boundary") == "0",
              "scan of the synthetic image: no tag, no md page past 1 MiB, slack zero")
        rc, kv = _run(["scan", "--img", img, "--boundary", "1000"])
        check(rc == EXIT_REFUSED, "scan --boundary 1000: refused")
        sv = os.path.join(d, "scan.img")
        sexp = build_scan_vector(sv)
        rc, kv = _run(["scan", "--img", sv, "--boundary", str(sexp["boundary"]), "--tag", "SELFTAG|",
                       "--fill", "0xa5", "--fill-end", str(sexp["fill_end"])])
        check(rc == 0 and kv.get("tags_below") == "1" and kv.get("tags_at_or_above") == "3"
              and kv.get("tag[]") == sexp["tags"], "scan vector: tags 1 below, 3 at or above, in order")
        check(kv.get("md_pages_at_or_above") == "1" and kv.get("md_page_offsets_at_or_above") == "4194304",
              "scan vector: one md page at 4 MiB")
        check(kv.get("slack_blocks") == str(sexp["slack_blocks"]) and kv.get("nonzero_slack_blocks") == "2"
              and kv.get("nonzero_slack_offsets") == "524288,786432", "scan vector: 2 non-zero slack blocks")
        check(kv.get("fill_blocks_checked") == str(sexp["fill_blocks_checked"])
              and kv.get("fill_blocks_changed") == "1" and kv.get("fill_changed_offsets") == "1056768",
              "scan vector: one fill block changed, at 1 MiB + 8 KiB")
        rc, kv = _run(["scan", "--img", sv, "--boundary", str(sexp["boundary"]), "--fill", "0xa5"])
        check(rc == EXIT_REFUSED, "scan --fill without --fill-end: refused")
        rc, kv = _run(["find", "--img", img, "--name", "lvX"])
        check(rc == 0 and kv.get("page") == "1" and kv.get("blobid") == "0x100000001", "find lvX: page 1")
        rc, kv = _run(["find", "--img", img, "--name", "lvsX"])
        check(rc == 0 and kv.get("page") == "0", "find lvsX: page 0")
        rc, kv = _run(["find", "--img", img, "--name", "nope"])
        check(rc == EXIT_NO, "find nope: exit 1")
        rc, kv = _run(["root-free", "--img", img, "--name", "lvX"])
        used = 29 + (5 + 4 + 4 + 64) + (5 + 4 + 4 + 37) + (5 + 8 + 16)
        check(rc == 0 and kv.get("used_bytes") == str(used) and kv.get("free_bytes") == str(DESC_AREA - used)
              and kv.get("extra_entries") == str((DESC_AREA - used) // 8), "root-free: used %d" % used)
        check(kv.get("extent_table_entries") == "2" and kv.get("chain_continues") == "1"
              and kv.get("next") == "0x5", "root-free: 2 entries, next=0x5")
        rc, kv = _run(["chain", "--img", img, "--name", "lvX"])
        check(rc == 0 and kv.get("chain") == exp["chain"] and kv.get("extent_pages") == exp["extent_pages"],
              "chain: 1,5 extent pages 3,4")
        rc, kv = _run(["chain", "--img", img, "--blobid", "0x100000001"])
        check(rc == 0 and kv.get("chain") == exp["chain"], "chain --blobid")
        # corrupt a copy
        cp = os.path.join(d, "copy.img")
        shutil.copyfile(img, cp)
        rc, kv = _run(["corrupt", "--img", cp, "--page", "5", "--offset", "100"])
        check(rc == EXIT_REFUSED, "corrupt without --yes: refused")
        rc, kv = _run(["page", "--img", cp, "--page", "5"])
        check(kv.get("crc_ok") == "1", "copy untouched after refusal")
        rc, kv = _run(["corrupt", "--img", cp, "--page", "5", "--offset", "100", "--yes"])
        check(rc == 0 and kv.get("crc_ok_before") == "1" and kv.get("crc_ok_after") == "0", "corrupt --yes")
        rc, kv = _run(["chain", "--img", cp, "--name", "lvX"])
        check(rc == EXIT_BAD, "chain on corrupted copy: exit 3")
        rc, kv = _run(["chain", "--img", cp, "--name", "lvX", "--no-crc"])
        check(rc == 0 and kv.get("chain") == exp["chain"], "chain --no-crc on corrupted copy")
        rc, kv = _run(["page", "--img", cp, "--page", "5"])
        check(kv.get("crc_ok") == "0", "page: crc_ok=0 after corrupt")
        rc, kv = _run(["page", "--img", img, "--page", "5"])
        check(kv.get("crc_ok") == "1", "original image untouched")
        # a bad root page: find fails loudly, --no-crc still finds it by name
        rc, kv = _run(["corrupt", "--img", cp, "--page", "1", "--offset", "4000", "--yes"])
        check(rc == 0 and kv.get("crc_ok_after") == "0", "corrupt root page")
        rc, kv = _run(["find", "--img", cp, "--name", "lvX"])
        check(rc == EXIT_BAD and kv.get("crc_bad_root_pages") == "1", "find with a bad root crc: exit 3")
        rc, kv = _run(["find", "--img", cp, "--name", "lvX", "--no-crc"])
        check(rc == 0 and kv.get("page") == "1" and kv.get("crc_ok") == "0", "find --no-crc: page 1 crc_ok=0")
        rc, kv = _run(["root-free", "--img", cp, "--name", "lvX"])
        check(rc == EXIT_BAD, "root-free with a bad root crc: exit 3")
        rc, kv = _run(["find", "--img", cp, "--name", "lvsX"])
        check(rc == 0 and kv.get("page") == "0", "find of another blob still works")
        # super block crc
        with open(cp, "rb") as f:
            sbraw = bytearray(f.read(PAGE))
        sbraw[100] ^= 1
        with open(cp, "r+b") as f:
            f.write(bytes(sbraw))
        rc, kv = _run(["super", "--img", cp])
        check(rc == EXIT_BAD, "super with a bad crc: exit 3")
        rc, kv = _run(["super", "--img", cp, "--no-crc"])
        check(rc == 0 and kv.get("crc_ok") == "0", "super --no-crc: crc_ok=0")
        # craft: a block alone and over page 0 of an image parses back with its fields and CRC
        blk = os.path.join(d, "crafted.blk")
        rc, kv = _run(["craft", "--out", blk, "--cluster-size", "0", "--md-start", "0xfffffff0",
                       "--md-len", "0x20"])
        check(rc == 0 and os.path.getsize(blk) == PAGE, "craft --out: one page")
        with open(blk, "rb") as f:
            sb = parse_super(f.read())
        check(sb.signature == SIG and sb.version == 3 and sb.clean == 1 and sb.crc_ok
              and bstype_str(sb.bstype) == "LVOLSTORE", "craft: version 3, LVOLSTORE, clean, crc ok")
        check(sb.cluster_size == 0 and sb.md_start == 0xfffffff0 and sb.md_len == 0x20
              and sb.size == 64 << 20 and sb.used_cluster_mask_start == 2, "craft: fields as given")
        shutil.copyfile(img, cp)
        rc, kv = _run(["craft", "--img", cp, "--used-page-mask-len", "0x100001"])
        check(rc == 0, "craft --img")
        rc, kv = _run(["super", "--img", cp])
        check(rc == 0 and kv.get("crc_ok") == "1" and kv.get("used_page_mask_len") == str(0x100001)
              and kv.get("used_cluster_mask_start") == "2" and kv.get("cluster_size") == str(1 << 20),
              "craft --img: super reads the fields back, crc ok")
        rc, kv = _run(["find", "--img", cp, "--name", "lvX"])
        check(rc == 0 and kv.get("page") == "1", "craft --img: only page 0 written")
        rc, kv = _run(["craft", "--out", blk, "--md-len", str(1 << 32)])
        check(rc == EXIT_REFUSED, "craft: a value past 32 bits refused")
        rc, kv = _run(["craft", "--img", os.path.join(d, "nope.img")])
        check(rc == EXIT_REFUSED, "craft --img of a missing file: refused")
    finally:
        shutil.rmtree(d, ignore_errors=True)
    out("selftest_failures", len(failures))
    return EXIT_OK if not failures else EXIT_BAD


# ---------------------------------------------------------------------------

def build_parser():
    ap = argparse.ArgumentParser(prog="bsinspect.py",
                                 description="Read SPDK blobstore on-disk structures from an image file.")
    sub = ap.add_subparsers(dest="cmd")

    def add(name, helptext, need_img=True):
        p = sub.add_parser(name, help=helptext)
        if need_img:
            p.add_argument("--img", required=True, help="image file (store unloaded or process dead)")
            p.add_argument("--no-crc", action="store_true",
                           help="warn instead of failing on CRC mismatches")
        return p

    add("super", "print the super block")
    add("md0", "exit 0 if md page 0 holds the super blob")
    p = add("used-md", "count used md pages (clean stores only)")
    p.add_argument("--force", action="store_true", help="read the masks even if clean=0")
    p.add_argument("--list", action="store_true", help="also list the used page indexes")
    p = add("find", "find a blob's root page by its name xattr")
    p.add_argument("--name", required=True)
    for name, helptext in (("root-free", "free descriptor bytes in a blob's root page"),
                           ("chain", "print a blob's md page chain")):
        p = add(name, helptext)
        g = p.add_mutually_exclusive_group(required=True)
        g.add_argument("--name")
        g.add_argument("--blobid", help="blob id, e.g. 0x100000001")
    p = add("corrupt", "XOR one byte of an md page (F13 only; needs --yes)")
    p.add_argument("--page", type=int, required=True, help="md page index")
    p.add_argument("--offset", type=int, required=True, help="byte offset in the md page")
    p.add_argument("--xor", default="0xff", help="XOR mask (default 0xff)")
    p.add_argument("--yes", action="store_true", help="really write")
    p = add("page", "dump one md page (diagnostic)")
    p.add_argument("--page", type=int, required=True)
    p = add("scan", "find tags and md pages around a boundary in the image's data blocks")
    p.add_argument("--boundary", type=int, required=True,
                   help="byte offset where data starts (the store's md_size), a multiple of 4096")
    p.add_argument("--tag", default=None, help="prefix of a tag block, e.g. 'DNVF14|'")
    p.add_argument("--fill", type=lambda s: int(s, 0), default=None,
                   help="byte the area from --boundary to --fill-end was filled with, e.g. 0xa5")
    p.add_argument("--fill-end", dest="fill_end", type=int, default=None,
                   help="end in bytes of the filled area (with --fill)")
    p = add("selftest", "offline checks: CRC vectors, synthetic image", need_img=False)
    p.add_argument("--dir", default=None, help="directory for the synthetic image")
    p = add("craft", "write a super block with chosen fields and a valid CRC", need_img=False)
    g = p.add_mutually_exclusive_group(required=True)
    g.add_argument("--img", help="image file whose page 0 the block replaces")
    g.add_argument("--out", help="new file that receives the block alone")
    for k, v in CRAFT_FIELDS:
        p.add_argument("--" + k.replace("_", "-"), dest=k, type=lambda s: int(s, 0), default=None,
                       help="default %d" % v)
    return ap


COMMANDS = {"super": cmd_super, "md0": cmd_md0, "used-md": cmd_used_md, "find": cmd_find,
            "root-free": cmd_root_free, "chain": cmd_chain, "page": cmd_page, "scan": cmd_scan}


def main(argv=None):
    ap = build_parser()
    args = ap.parse_args(argv)
    if not args.cmd:
        ap.print_help(sys.stderr)
        return EXIT_REFUSED
    try:
        if args.cmd == "selftest":
            return cmd_selftest(args)
        if args.cmd == "corrupt":
            return cmd_corrupt(args.img, args)
        if args.cmd == "craft":
            return cmd_craft(args)
        img = Image(args.img)
        try:
            return COMMANDS[args.cmd](img, args)
        finally:
            img.close()
    except BsError as e:
        sys.stdout.flush()
        sys.stderr.write("bsinspect: ERROR: %s\n" % e)
        return e.code


if __name__ == "__main__":
    sys.exit(main())
