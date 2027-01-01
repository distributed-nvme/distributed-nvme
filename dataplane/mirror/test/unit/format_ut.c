/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit tests of the dnv_mirror on-disk format and start rule
 * (module/dnv_mirror_format.c; DESIGN 3, 7.2, 7.4; TEST_PLAN 3).
 *
 * The start-rule table turns the situations of the design's model
 * (mirror/design/model/sbmodel.py: exclusions, partial superblock writes,
 * takeovers, the no-anchor and start-retry traces, replace and remove)
 * into rows, plus the refusals of DESIGN 7.2 step 2 and DESIGN_ISSUES 2, 3.
 * F1, F3, F6 name failure cases of mirror/design/REQUIREMENTS.md; tests of
 * their own cover the expected array UUID, a slot that was not read, the
 * term floor and the layout checks of an accepted start. The last tests
 * cover the answer of dnv_mirror_read_superblock
 * (module/dnv_mirror_sbjson.c, DESIGN 13): each slot's reason, a slot whose
 * read failed, and the whole JSON object, written and parsed with SPDK's
 * JSON library.
 */

#include "spdk/stdinc.h"
#include "spdk/crc32.h"
#include "spdk/json.h"
#include "spdk/util.h"
#include "spdk/uuid.h"

#include "CUnit/Basic.h"

#include "dnv_mirror_format.h"

#define KIB	(1024ULL)
#define MIB	(1024ULL * KIB)
#define TIB	(1024ULL * 1024ULL * MIB)

#define ORD	(DNV_SB_FLAG_ORDERLY_STOP | DNV_SB_FLAG_SAVED_MAPS)

/* ------------------------------------------------------------------ */
/* Helpers                                                             */
/* ------------------------------------------------------------------ */

/* A non-null UUID unique per (tag, idx). */
static void
mk_uuid(struct spdk_uuid *u, uint8_t tag, uint8_t idx)
{
	int i;

	for (i = 0; i < 16; i++) {
		u->u.raw[i] = (uint8_t)(0xA0 + i);
	}
	u->u.raw[0] = tag;
	u->u.raw[1] = idx;
}

static bool
uuid_eq(const struct spdk_uuid *a, const struct spdk_uuid *b)
{
	return spdk_uuid_compare(a, b) == 0;
}

static uint8_t
state_of(char c)
{
	switch (c) {
	case 'H':
		return DNV_SB_MEMBER_HEALTHY;
	case 'O':
		return DNV_SB_MEMBER_OUT;
	case 'R':
		return DNV_SB_MEMBER_REMOVED;
	default:
		return DNV_SB_MEMBER_EMPTY;
	}
}

static char
char_of(uint8_t st)
{
	switch (st) {
	case DNV_SB_MEMBER_HEALTHY:
		return 'H';
	case DNV_SB_MEMBER_OUT:
		return 'O';
	case DNV_SB_MEMBER_REMOVED:
		return 'R';
	case DNV_SB_MEMBER_EMPTY:
		return '.';
	default:
		return '?';
	}
}

/* Default geometry: 1 MiB regions, 1 GiB of data (1024 regions); map area
 * 6 blocks; data offset 1 MiB (256 blocks). */
#define G_REGION_BLOCKS	256u
#define G_REGIONS	1024u

/*
 * A superblock of the default array: slot i holds leg UUID ('L', i) when
 * st[i] is not '.'; states 'H' healthy, 'O' out, 'R' removed, '.' empty.
 */
static void
mk_sb(struct dnv_sb *sb, uint64_t term, uint64_t gen, uint8_t inst, const char *st,
      uint32_t flags)
{
	int i;

	memset(sb, 0, sizeof(*sb));
	sb->major = DNV_MIRROR_MAJOR;
	sb->minor = DNV_MIRROR_MINOR;
	mk_uuid(&sb->array_uuid, 'A', 0);
	sb->term = term;
	mk_uuid(&sb->instance, 'I', inst);
	sb->generation = gen;
	sb->flags = flags;
	sb->block_size = DNV_MIRROR_BLOCK_SIZE;
	sb->region_blocks = G_REGION_BLOCKS;
	sb->data_blocks = (uint64_t)G_REGIONS * G_REGION_BLOCKS;
	sb->map_area_bytes = dnv_map_area_blocks(G_REGIONS) * DNV_MIRROR_BLOCK_SIZE;
	sb->data_offset_blocks = 256;
	sb->resync_source = DNV_MIRROR_NO_SOURCE;
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		sb->members[i].state = state_of(st[i]);
		if (sb->members[i].state != DNV_SB_MEMBER_EMPTY) {
			mk_uuid(&sb->members[i].uuid, 'L', (uint8_t)i);
		}
	}
}

/* Every field set to a distinct non-zero value. */
static void
fill_all_fields(struct dnv_sb *sb)
{
	memset(sb, 0, sizeof(*sb));
	sb->major = 1;
	sb->minor = 0x0203;
	mk_uuid(&sb->array_uuid, 'A', 7);
	mk_uuid(&sb->leg_uuid, 'L', 2);
	sb->term = 0x0102030405060708ULL;
	mk_uuid(&sb->instance, 'I', 9);
	sb->generation = 0x1112131415161718ULL;
	sb->flags = 0x80000007u;
	sb->block_size = 4096;
	sb->region_blocks = 0x2122232425262728ULL;
	sb->data_offset_blocks = 0x3132333435363738ULL;
	sb->data_blocks = 0x4142434445464748ULL;
	sb->map_area_bytes = 0x5152535455565758ULL;
	sb->resync_source = 2;
	mk_uuid(&sb->members[0].uuid, 'L', 0);
	sb->members[0].state = DNV_SB_MEMBER_HEALTHY;
	mk_uuid(&sb->members[1].uuid, 'L', 1);
	sb->members[1].state = DNV_SB_MEMBER_OUT;
	mk_uuid(&sb->members[2].uuid, 'L', 2);
	sb->members[2].state = DNV_SB_MEMBER_REMOVED;
	sb->members[3].state = DNV_SB_MEMBER_EMPTY;
	sb->forced.term = 0x6162636465666768ULL;
	sb->forced.generation = 0x7172737475767778ULL;
	sb->forced.left_out_mask = 0x0a;
	sb->saved.term = 0x8182838485868788ULL;
	mk_uuid(&sb->saved.instance, 'I', 8);
	sb->saved.generation = 0x9192939495969798ULL;
	sb->saved.maps_present = 0x1f;
}

/* Every field, leg_uuid included. */
static bool
sb_equal_all(const struct dnv_sb *a, const struct dnv_sb *b)
{
	int i;

	if (a->major != b->major || a->minor != b->minor ||
	    !uuid_eq(&a->array_uuid, &b->array_uuid) || !uuid_eq(&a->leg_uuid, &b->leg_uuid) ||
	    a->term != b->term || !uuid_eq(&a->instance, &b->instance) ||
	    a->generation != b->generation || a->flags != b->flags ||
	    a->block_size != b->block_size || a->region_blocks != b->region_blocks ||
	    a->data_offset_blocks != b->data_offset_blocks || a->data_blocks != b->data_blocks ||
	    a->map_area_bytes != b->map_area_bytes || a->resync_source != b->resync_source ||
	    a->forced.term != b->forced.term || a->forced.generation != b->forced.generation ||
	    a->forced.left_out_mask != b->forced.left_out_mask ||
	    a->saved.term != b->saved.term || !uuid_eq(&a->saved.instance, &b->saved.instance) ||
	    a->saved.generation != b->saved.generation ||
	    a->saved.maps_present != b->saved.maps_present) {
		return false;
	}
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (a->members[i].state != b->members[i].state ||
		    !uuid_eq(&a->members[i].uuid, &b->members[i].uuid)) {
			return false;
		}
	}
	return true;
}

static uint64_t
rd_le(const uint8_t *p, int n)
{
	uint64_t v = 0;
	int i;

	for (i = 0; i < n; i++) {
		v |= (uint64_t)p[i] << (8 * i);
	}
	return v;
}

static void
wr_le32(uint8_t *p, uint32_t v)
{
	int i;

	for (i = 0; i < 4; i++) {
		p[i] = (uint8_t)(v >> (8 * i));
	}
}

static bool
all_zero(const uint8_t *p, size_t n)
{
	size_t i;

	for (i = 0; i < n; i++) {
		if (p[i] != 0) {
			return false;
		}
	}
	return true;
}

/* The documented CRC convention, computed independently of the library:
 * CRC32C over the 4096 bytes with the CRC field zero, seed ~0, final ~0. */
static uint32_t
ref_crc(const uint8_t *blk, size_t crc_off)
{
	uint8_t tmp[4096];

	memcpy(tmp, blk, sizeof(tmp));
	memset(tmp + crc_off, 0, 4);
	return spdk_crc32c_update(tmp, sizeof(tmp), ~0u) ^ ~0u;
}

static void
fix_crc(uint8_t *blk, size_t crc_off)
{
	wr_le32(blk + crc_off, ref_crc(blk, crc_off));
}

/* ------------------------------------------------------------------ */
/* Superblock encode / decode                                          */
/* ------------------------------------------------------------------ */

static void
test_crc_convention(void)
{
	/* The standard CRC32C check value. */
	CU_ASSERT((spdk_crc32c_update("123456789", 9, ~0u) ^ ~0u) == 0xE3069283u);
}

static void
test_sb_roundtrip(void)
{
	struct dnv_sb sb, out;
	uint8_t buf[4096];

	fill_all_fields(&sb);
	memset(buf, 0xEE, sizeof(buf));
	dnv_sb_encode(&sb, buf);
	memset(&out, 0x55, sizeof(out));
	CU_ASSERT(dnv_sb_decode(buf, &out) == 0);
	CU_ASSERT(sb_equal_all(&sb, &out));
	CU_ASSERT(dnv_sb_same(&sb, &out));

	/* Field by field too, so a failure names the field. */
	CU_ASSERT(out.major == 1);
	CU_ASSERT(out.minor == 0x0203);
	CU_ASSERT(uuid_eq(&out.array_uuid, &sb.array_uuid));
	CU_ASSERT(uuid_eq(&out.leg_uuid, &sb.leg_uuid));
	CU_ASSERT(out.term == 0x0102030405060708ULL);
	CU_ASSERT(uuid_eq(&out.instance, &sb.instance));
	CU_ASSERT(out.generation == 0x1112131415161718ULL);
	CU_ASSERT(out.flags == 0x80000007u);
	CU_ASSERT(out.block_size == 4096);
	CU_ASSERT(out.region_blocks == 0x2122232425262728ULL);
	CU_ASSERT(out.data_offset_blocks == 0x3132333435363738ULL);
	CU_ASSERT(out.data_blocks == 0x4142434445464748ULL);
	CU_ASSERT(out.map_area_bytes == 0x5152535455565758ULL);
	CU_ASSERT(out.resync_source == 2);
	CU_ASSERT(out.members[0].state == DNV_SB_MEMBER_HEALTHY);
	CU_ASSERT(out.members[1].state == DNV_SB_MEMBER_OUT);
	CU_ASSERT(out.members[2].state == DNV_SB_MEMBER_REMOVED);
	CU_ASSERT(out.members[3].state == DNV_SB_MEMBER_EMPTY);
	CU_ASSERT(spdk_uuid_is_null(&out.members[3].uuid));
	CU_ASSERT(out.forced.term == 0x6162636465666768ULL);
	CU_ASSERT(out.forced.generation == 0x7172737475767778ULL);
	CU_ASSERT(out.forced.left_out_mask == 0x0a);
	CU_ASSERT(out.saved.term == 0x8182838485868788ULL);
	CU_ASSERT(uuid_eq(&out.saved.instance, &sb.saved.instance));
	CU_ASSERT(out.saved.generation == 0x9192939495969798ULL);
	CU_ASSERT(out.saved.maps_present == 0x1f);
}

/* The byte layout of DESIGN 3.2, read straight from the buffer. */
static void
test_sb_byte_layout(void)
{
	struct dnv_sb sb;
	uint8_t buf[4096];
	int i;

	fill_all_fields(&sb);
	dnv_sb_encode(&sb, buf);

	CU_ASSERT(memcmp(buf + 0, "DNVMIRSB", 8) == 0);
	CU_ASSERT(rd_le(buf + 8, 2) == 1);
	CU_ASSERT(rd_le(buf + 10, 2) == 0x0203);
	CU_ASSERT(rd_le(buf + 12, 4) == ref_crc(buf, 12));
	CU_ASSERT(memcmp(buf + 16, sb.array_uuid.u.raw, 16) == 0);
	CU_ASSERT(memcmp(buf + 32, sb.leg_uuid.u.raw, 16) == 0);
	CU_ASSERT(rd_le(buf + 48, 8) == sb.term);
	CU_ASSERT(buf[48] == 0x08 && buf[55] == 0x01);	/* little-endian */
	CU_ASSERT(memcmp(buf + 56, sb.instance.u.raw, 16) == 0);
	CU_ASSERT(rd_le(buf + 72, 8) == sb.generation);
	CU_ASSERT(rd_le(buf + 80, 4) == 0x80000007u);
	CU_ASSERT(rd_le(buf + 84, 4) == 4096);
	CU_ASSERT(rd_le(buf + 88, 8) == sb.region_blocks);
	CU_ASSERT(rd_le(buf + 96, 8) == sb.data_offset_blocks);
	CU_ASSERT(rd_le(buf + 104, 8) == sb.data_blocks);
	CU_ASSERT(rd_le(buf + 112, 8) == sb.map_area_bytes);
	CU_ASSERT(buf[120] == 2);
	CU_ASSERT(all_zero(buf + 121, 7));
	for (i = 0; i < 4; i++) {
		const uint8_t *m = buf + 128 + 32 * i;

		CU_ASSERT(memcmp(m, sb.members[i].uuid.u.raw, 16) == 0);
		CU_ASSERT(m[16] == sb.members[i].state);
		CU_ASSERT(all_zero(m + 17, 15));
	}
	CU_ASSERT(rd_le(buf + 256, 8) == sb.forced.term);
	CU_ASSERT(rd_le(buf + 264, 8) == sb.forced.generation);
	CU_ASSERT(buf[272] == 0x0a);
	CU_ASSERT(all_zero(buf + 273, 15));
	CU_ASSERT(rd_le(buf + 288, 8) == sb.saved.term);
	CU_ASSERT(memcmp(buf + 296, sb.saved.instance.u.raw, 16) == 0);
	CU_ASSERT(rd_le(buf + 312, 8) == sb.saved.generation);
	CU_ASSERT(buf[320] == 0x1f);
	CU_ASSERT(all_zero(buf + 321, 15));
	CU_ASSERT(all_zero(buf + 336, 4096 - 336));
}

static void
test_sb_crc_corruption(void)
{
	static const size_t offs[] = { 0, 9, 12, 13, 15, 16, 47, 72, 120, 121, 130, 144,
				       256, 272, 300, 320, 336, 2000, 4095
				     };
	struct dnv_sb sb, out;
	uint8_t good[4096], buf[4096];
	size_t i;

	fill_all_fields(&sb);
	dnv_sb_encode(&sb, good);
	CU_ASSERT(dnv_sb_decode(good, &out) == 0);

	for (i = 0; i < SPDK_COUNTOF(offs); i++) {
		memcpy(buf, good, sizeof(buf));
		buf[offs[i]] ^= 0x10;
		CU_ASSERT(dnv_sb_decode(buf, &out) == -EINVAL);
	}

	/* A zeroed slot (never written) is invalid. */
	memset(buf, 0, sizeof(buf));
	CU_ASSERT(dnv_sb_decode(buf, &out) == -EINVAL);
}

static void
test_sb_magic_and_versions(void)
{
	struct dnv_sb sb, out;
	uint8_t buf[4096];

	/* Bad magic with a right CRC. */
	fill_all_fields(&sb);
	dnv_sb_encode(&sb, buf);
	memcpy(buf, "DNVMIRMP", 8);
	fix_crc(buf, 12);
	CU_ASSERT(dnv_sb_decode(buf, &out) == -EINVAL);

	/* A larger major version, right magic and CRC: refused. */
	sb.major = 2;
	dnv_sb_encode(&sb, buf);
	CU_ASSERT(dnv_sb_decode(buf, &out) == -ENOTSUP);
	sb.major = 0xFFFF;
	dnv_sb_encode(&sb, buf);
	CU_ASSERT(dnv_sb_decode(buf, &out) == -ENOTSUP);

	/* Major 0 was never written: not a valid slot. */
	sb.major = 0;
	dnv_sb_encode(&sb, buf);
	CU_ASSERT(dnv_sb_decode(buf, &out) == -EINVAL);

	/* The minor version is ignored (but reported). */
	sb.major = 1;
	sb.minor = 77;
	dnv_sb_encode(&sb, buf);
	CU_ASSERT(dnv_sb_decode(buf, &out) == 0);
	CU_ASSERT(out.minor == 77);

	/* A newer minor may use reserved bytes: still valid. */
	buf[2000] = 0x5A;
	buf[125] = 0x01;
	fix_crc(buf, 12);
	CU_ASSERT(dnv_sb_decode(buf, &out) == 0);
}

static void
test_sb_slot_of_gen(void)
{
	CU_ASSERT(dnv_sb_slot_of_gen(0) == 0);
	CU_ASSERT(dnv_sb_slot_of_gen(1) == 1);
	CU_ASSERT(dnv_sb_slot_of_gen(2) == 0);
	CU_ASSERT(dnv_sb_slot_of_gen(3) == 1);
	CU_ASSERT(dnv_sb_slot_of_gen(1000) == 0);
	CU_ASSERT(dnv_sb_slot_of_gen((1ULL << 63) + 1) == 1);
	CU_ASSERT(dnv_sb_slot_of_gen(UINT64_MAX) == 1);
}

static void
put_slot(uint8_t *buf8k, const struct dnv_sb *sb)
{
	dnv_sb_encode(sb, buf8k + 4096 * dnv_sb_slot_of_gen(sb->generation));
}

static void
test_sb_pick(void)
{
	uint8_t buf[8192];
	struct dnv_sb a, b, out;

	/* B (gen 3) newer than A (gen 2). */
	memset(buf, 0, sizeof(buf));
	mk_sb(&a, 1, 2, 1, "HH..", 0);
	mk_sb(&b, 1, 3, 1, "HO..", 0);
	put_slot(buf, &a);
	put_slot(buf, &b);
	CU_ASSERT(dnv_sb_pick(buf, &out) == 0);
	CU_ASSERT(out.generation == 3);

	/* A (gen 4) newer than B (gen 3). */
	mk_sb(&a, 1, 4, 1, "H...", 0);
	put_slot(buf, &a);
	CU_ASSERT(dnv_sb_pick(buf, &out) == 0);
	CU_ASSERT(out.generation == 4);

	/* The term decides before the generation. */
	mk_sb(&a, 2, 2, 2, "HH..", 0);
	mk_sb(&b, 1, 9, 1, "HH..", 0);
	put_slot(buf, &a);
	put_slot(buf, &b);
	CU_ASSERT(dnv_sb_pick(buf, &out) == 0);
	CU_ASSERT(out.term == 2 && out.generation == 2);

	/* The newer slot (A, term 2) corrupt: the older valid one is the
	 * superblock. */
	buf[100] ^= 1;
	CU_ASSERT(dnv_sb_pick(buf, &out) == 0);
	CU_ASSERT(out.term == 1 && out.generation == 9);

	/* Only the older slot (B) corrupt. */
	buf[100] ^= 1;
	buf[4096 + 100] ^= 1;
	CU_ASSERT(dnv_sb_pick(buf, &out) == 0);
	CU_ASSERT(out.term == 2 && out.generation == 2);

	/* Neither valid: no superblock. */
	buf[100] ^= 1;
	CU_ASSERT(dnv_sb_pick(buf, &out) == -ENOENT);
	buf[100] ^= 1;
	buf[4096 + 100] ^= 1;
	CU_ASSERT(dnv_sb_pick(buf, &out) == 0);
	buf[200] ^= 1;
	buf[4096 + 200] ^= 1;
	memset(&out, 0x33, sizeof(out));
	CU_ASSERT(dnv_sb_pick(buf, &out) == -ENOENT);
	memset(buf, 0, sizeof(buf));
	CU_ASSERT(dnv_sb_pick(buf, &out) == -ENOENT);

	/* Only one slot ever written (a fresh create writes gen 1 to B). */
	mk_sb(&b, 1, 1, 1, "HH..", 0);
	put_slot(buf, &b);
	CU_ASSERT(dnv_sb_pick(buf, &out) == 0);
	CU_ASSERT(out.generation == 1);

	/* A slot with a larger major version makes the leg unreadable, even
	 * when the other slot is a valid older one, and even when it is the
	 * older one by key. */
	mk_sb(&a, 1, 2, 1, "HH..", 0);
	a.major = 2;
	put_slot(buf, &a);
	CU_ASSERT(dnv_sb_pick(buf, &out) == -ENOTSUP);
	mk_sb(&a, 0, 0, 1, "HH..", 0);
	a.major = 3;
	put_slot(buf, &a);
	CU_ASSERT(dnv_sb_pick(buf, &out) == -ENOTSUP);

	/* Equal keys in both slots (cannot happen by construction): fork. */
	memset(buf, 0, sizeof(buf));
	mk_sb(&a, 1, 2, 1, "HH..", 0);
	dnv_sb_encode(&a, buf);
	mk_sb(&b, 1, 2, 2, "HH..", 0);
	dnv_sb_encode(&b, buf + 4096);
	CU_ASSERT(dnv_sb_pick(buf, &out) == -EEXIST);
}

/*
 * dnv_sb_pick_slots (DESIGN_ISSUES.md 25): a slot whose read failed counts
 * as a slot with no valid superblock; both failed is -EIO.
 */
static void
test_sb_pick_slots(void)
{
	uint8_t buf[8192], img[8192];
	struct dnv_sb a, b, out;
	int rc_ok[2] = { 0, 0 }, rc_a[2] = { -EIO, 0 }, rc_b[2] = { 0, -EIO };
	int rc_both[2] = { -EIO, -EIO };

	/* Slot A generation 4, slot B generation 5, both valid. */
	mk_sb(&a, 3, 4, 1, "HH..", 0);
	mk_sb(&b, 3, 5, 1, "HO..", 0);
	memset(img, 0, sizeof(img));
	put_slot(img, &a);
	put_slot(img, &b);

	memcpy(buf, img, sizeof(buf));
	CU_ASSERT(dnv_sb_pick_slots(buf, rc_ok, &out) == 0);
	CU_ASSERT(out.generation == 5);

	/* Slot B unread: A decides; B's bytes are zeros now. */
	memcpy(buf, img, sizeof(buf));
	CU_ASSERT(dnv_sb_pick_slots(buf, rc_b, &out) == 0);
	CU_ASSERT(out.generation == 4);
	CU_ASSERT(all_zero(buf + 4096, 4096));
	CU_ASSERT(memcmp(buf, img, 4096) == 0);

	/* Slot A unread: B decides. */
	memcpy(buf, img, sizeof(buf));
	CU_ASSERT(dnv_sb_pick_slots(buf, rc_a, &out) == 0);
	CU_ASSERT(out.generation == 5);
	CU_ASSERT(all_zero(buf, 4096));

	/* Both unread. */
	memcpy(buf, img, sizeof(buf));
	CU_ASSERT(dnv_sb_pick_slots(buf, rc_both, &out) == -EIO);

	/* One unread, the other zero: no superblock. */
	memset(buf, 0, sizeof(buf));
	put_slot(buf, &a);
	CU_ASSERT(dnv_sb_pick_slots(buf, rc_a, &out) == -ENOENT);

	/* One unread, the other of a larger major version. */
	memcpy(buf, img, sizeof(buf));
	b.major = 2;
	put_slot(buf, &b);
	CU_ASSERT(dnv_sb_pick_slots(buf, rc_a, &out) == -ENOTSUP);
	/* The unread slot is the one of the larger major: A decides. */
	memcpy(buf, img, sizeof(buf));
	put_slot(buf, &b);
	CU_ASSERT(dnv_sb_pick_slots(buf, rc_b, &out) == 0);
	CU_ASSERT(out.generation == 4);
}

static void
test_sb_key_order(void)
{
	struct dnv_sb a, b;

	mk_sb(&a, 1, 5, 1, "HH..", 0);
	mk_sb(&b, 2, 1, 1, "HH..", 0);
	CU_ASSERT(dnv_sb_key_cmp(&a, &b) < 0);
	CU_ASSERT(dnv_sb_key_cmp(&b, &a) > 0);
	mk_sb(&a, 2, 1, 1, "HH..", 0);
	mk_sb(&b, 2, 2, 1, "HH..", 0);
	CU_ASSERT(dnv_sb_key_cmp(&a, &b) < 0);
	CU_ASSERT(dnv_sb_key_cmp(&b, &a) > 0);
	/* Same key, different instance: equal keys (a fork if they differ). */
	mk_sb(&a, 2, 2, 7, "HH..", 0);
	CU_ASSERT(dnv_sb_key_cmp(&a, &b) == 0);
	mk_sb(&a, UINT64_MAX, 0, 1, "HH..", 0);
	mk_sb(&b, UINT64_MAX - 1, UINT64_MAX, 1, "HH..", 0);
	CU_ASSERT(dnv_sb_key_cmp(&a, &b) > 0);
}

static void
test_sb_masks_and_slots(void)
{
	struct dnv_sb sb;
	struct spdk_uuid u, nul;

	mk_sb(&sb, 1, 1, 1, "HOHR", 0);
	CU_ASSERT(dnv_sb_healthy_mask(&sb) == 0x5);
	mk_sb(&sb, 1, 1, 1, "....", 0);
	CU_ASSERT(dnv_sb_healthy_mask(&sb) == 0);
	mk_sb(&sb, 1, 1, 1, ".O.H", 0);
	CU_ASSERT(dnv_sb_healthy_mask(&sb) == 0x8);

	mk_uuid(&u, 'L', 3);
	CU_ASSERT(dnv_sb_find_slot(&sb, &u) == 3);
	mk_uuid(&u, 'L', 1);
	CU_ASSERT(dnv_sb_find_slot(&sb, &u) == 1);
	mk_uuid(&u, 'L', 0);
	CU_ASSERT(dnv_sb_find_slot(&sb, &u) == -1);
	/* An empty slot never matches, even when a UUID was left in it. */
	sb.members[0].uuid = u;
	sb.members[0].state = DNV_SB_MEMBER_EMPTY;
	CU_ASSERT(dnv_sb_find_slot(&sb, &u) == -1);
	/* A removed slot matches (so a removed leg can be recognized). */
	sb.members[0].state = DNV_SB_MEMBER_REMOVED;
	CU_ASSERT(dnv_sb_find_slot(&sb, &u) == 0);
	/* A null UUID names no leg. */
	memset(&nul, 0, sizeof(nul));
	CU_ASSERT(dnv_sb_find_slot(&sb, &nul) == -1);
}

static void
test_sb_same(void)
{
	struct dnv_sb a, b;

	mk_sb(&a, 3, 7, 1, "HHO.", 0);
	b = a;
	CU_ASSERT(dnv_sb_same(&a, &b));

	/* The leg UUID is the per-leg field: ignored. */
	mk_uuid(&a.leg_uuid, 'L', 0);
	mk_uuid(&b.leg_uuid, 'L', 1);
	CU_ASSERT(dnv_sb_same(&a, &b));
	CU_ASSERT(dnv_sb_same(&b, &a));

	/* A removed leg's own copy marks its slot removed; the healthy copies
	 * have that slot empty (DESIGN 9.5): the same superblock. */
	mk_sb(&a, 3, 8, 1, "R.H.", 0);
	mk_uuid(&a.leg_uuid, 'L', 0);		/* removed leg L0's own copy */
	mk_sb(&b, 3, 8, 1, "..H.", 0);
	mk_uuid(&b.leg_uuid, 'L', 2);		/* healthy leg L2's copy */
	CU_ASSERT(dnv_sb_same(&a, &b));
	CU_ASSERT(dnv_sb_same(&b, &a));
	/* ... also when the healthy copy left the UUID in the empty slot. */
	mk_uuid(&b.members[0].uuid, 'L', 0);
	CU_ASSERT(dnv_sb_same(&a, &b));
	b.members[0].uuid = (struct spdk_uuid) {};
	/* Two removed legs of one merged superblock compare equal too. */
	mk_sb(&a, 3, 8, 1, "RRH.", 0);
	mk_uuid(&a.leg_uuid, 'L', 0);
	a.members[1].state = DNV_SB_MEMBER_EMPTY;
	a.members[1].uuid = (struct spdk_uuid) {};
	mk_sb(&b, 3, 8, 1, "RRH.", 0);
	mk_uuid(&b.leg_uuid, 'L', 1);
	b.members[0].state = DNV_SB_MEMBER_EMPTY;
	b.members[0].uuid = (struct spdk_uuid) {};
	CU_ASSERT(dnv_sb_same(&a, &b));

	/* A removed entry that is not the copy's own leg: different. */
	mk_sb(&a, 3, 8, 1, "R.H.", 0);
	mk_uuid(&a.leg_uuid, 'L', 2);
	mk_sb(&b, 3, 8, 1, "..H.", 0);
	mk_uuid(&b.leg_uuid, 'L', 2);
	CU_ASSERT(!dnv_sb_same(&a, &b));
	CU_ASSERT(!dnv_sb_same(&b, &a));
	/* Own entry removed, but the other copy calls that leg healthy or out. */
	mk_sb(&a, 3, 8, 1, "R.H.", 0);
	mk_uuid(&a.leg_uuid, 'L', 0);
	mk_sb(&b, 3, 8, 1, "H.H.", 0);
	CU_ASSERT(!dnv_sb_same(&a, &b));
	mk_sb(&b, 3, 8, 1, "O.H.", 0);
	CU_ASSERT(!dnv_sb_same(&a, &b));
	/* Own entry removed, other copy empty but with another leg's UUID. */
	mk_sb(&b, 3, 8, 1, "..H.", 0);
	mk_uuid(&b.members[0].uuid, 'L', 5);
	CU_ASSERT(!dnv_sb_same(&a, &b));

	/* Anything else differs. */
#define DIFFERS(stmt) do {					\
		fill_all_fields(&a);				\
		b = a;						\
		mk_uuid(&b.leg_uuid, 'L', 0);			\
		CU_ASSERT(dnv_sb_same(&a, &b));			\
		stmt;						\
		CU_ASSERT(!dnv_sb_same(&a, &b));		\
		CU_ASSERT(!dnv_sb_same(&b, &a));		\
	} while (0)
	DIFFERS(b.major = 0);
	DIFFERS(b.minor++);
	DIFFERS(mk_uuid(&b.array_uuid, 'A', 8));
	DIFFERS(b.term++);
	DIFFERS(mk_uuid(&b.instance, 'I', 1));
	DIFFERS(b.generation++);
	DIFFERS(b.flags ^= DNV_SB_FLAG_ORDERLY_STOP);
	DIFFERS(b.flags ^= DNV_SB_FLAG_SAVED_MAPS);
	DIFFERS(b.flags ^= DNV_SB_FLAG_FORCED);
	DIFFERS(b.block_size = 512);
	DIFFERS(b.region_blocks++);
	DIFFERS(b.data_offset_blocks++);
	DIFFERS(b.data_blocks++);
	DIFFERS(b.map_area_bytes++);
	DIFFERS(b.resync_source = 0);
	DIFFERS(b.members[0].state = DNV_SB_MEMBER_OUT);
	DIFFERS(b.members[1].state = DNV_SB_MEMBER_HEALTHY);
	DIFFERS(mk_uuid(&b.members[1].uuid, 'L', 6));
	/* fill_all_fields() is the removed leg L2's own copy (slot 2 reads
	 * REMOVED): another copy may have slot 2 empty, nothing else. */
	DIFFERS(b.members[2].state = DNV_SB_MEMBER_OUT);
	DIFFERS(b.members[2].state = DNV_SB_MEMBER_HEALTHY);
	DIFFERS(mk_uuid(&b.leg_uuid, 'L', 2); b.members[2].state = DNV_SB_MEMBER_EMPTY;
		mk_uuid(&b.members[2].uuid, 'L', 4));
	DIFFERS(mk_uuid(&b.members[3].uuid, 'L', 3); b.members[3].state = DNV_SB_MEMBER_OUT);
	fill_all_fields(&a);
	b = a;
	mk_uuid(&b.leg_uuid, 'L', 0);
	b.members[2].state = DNV_SB_MEMBER_EMPTY;
	CU_ASSERT(dnv_sb_same(&a, &b));
	CU_ASSERT(dnv_sb_same(&b, &a));
	b.members[2].uuid = (struct spdk_uuid) {};
	CU_ASSERT(dnv_sb_same(&a, &b));
	CU_ASSERT(dnv_sb_same(&b, &a));
	DIFFERS(b.forced.term++);
	DIFFERS(b.forced.generation++);
	DIFFERS(b.forced.left_out_mask ^= 1);
	DIFFERS(b.saved.term++);
	DIFFERS(mk_uuid(&b.saved.instance, 'I', 2));
	DIFFERS(b.saved.generation++);
	DIFFERS(b.saved.maps_present ^= 1);
#undef DIFFERS
}

/* ------------------------------------------------------------------ */
/* Layout                                                              */
/* ------------------------------------------------------------------ */

static void
test_map_area_blocks(void)
{
	CU_ASSERT(DNV_MIRROR_MAP_BITS_PER_BLOCK == 32256);
	CU_ASSERT(dnv_map_blocks_per_map(0) == 0);
	CU_ASSERT(dnv_map_area_blocks(0) == 1);
	CU_ASSERT(dnv_map_blocks_per_map(1) == 1);
	CU_ASSERT(dnv_map_area_blocks(1) == 6);
	CU_ASSERT(dnv_map_blocks_per_map(32256) == 1);
	CU_ASSERT(dnv_map_area_blocks(32256) == 6);
	CU_ASSERT(dnv_map_blocks_per_map(32257) == 2);
	CU_ASSERT(dnv_map_area_blocks(32257) == 11);
	/* DESIGN 3.4: 4 TiB with 1 MiB regions. */
	CU_ASSERT(dnv_map_blocks_per_map(4194304) == 131);
	CU_ASSERT(dnv_map_area_blocks(4194304) == 656);
	/* 4 TiB with 4 MiB regions. */
	CU_ASSERT(dnv_map_blocks_per_map(1048576) == 33);
	CU_ASSERT(dnv_map_area_blocks(1048576) == 166);
}

/* Independent reference: data offset in blocks for n regions. */
static uint64_t
ref_offset(uint64_t n)
{
	uint64_t bytes = 8192 + (5 * ((n + 32255) / 32256) + 1) * 4096;

	return (bytes + MIB - 1) / MIB * MIB / 4096;
}

static void
test_layout_design_examples(void)
{
	struct dnv_layout l;

	/* DESIGN 3.4: 4 TiB, 1 MiB regions: 4,194,304 regions, 131 blocks per
	 * map, 656 blocks (2.6 MiB), data offset 3 MiB. */
	CU_ASSERT(dnv_layout_compute((4 * TIB + 3 * MIB) / 4096, 1 * MIB, 4 * TIB, &l) == 0);
	CU_ASSERT(l.block_size == 4096);
	CU_ASSERT(l.region_blocks == 256);
	CU_ASSERT(l.region_count == 4194304);
	CU_ASSERT(l.data_blocks == 4 * TIB / 4096);
	CU_ASSERT(l.map_area_bytes == 656 * 4096);
	CU_ASSERT(l.data_offset_blocks == 3 * MIB / 4096);
	/* One block short: does not fit. */
	CU_ASSERT(dnv_layout_compute((4 * TIB + 3 * MIB) / 4096 - 1, 1 * MIB, 4 * TIB,
				     &l) == -ENOSPC);

	/* With 4 MiB regions the data offset is 1 MiB. */
	CU_ASSERT(dnv_layout_compute((4 * TIB + 1 * MIB) / 4096, 4 * MIB, 4 * TIB, &l) == 0);
	CU_ASSERT(l.region_count == 1048576);
	CU_ASSERT(l.region_blocks == 1024);
	CU_ASSERT(l.map_area_bytes == 166 * 4096);
	CU_ASSERT(l.data_offset_blocks == 1 * MIB / 4096);

	/* Largest that fits on a 4 TiB leg (size not given). */
	CU_ASSERT(dnv_layout_compute(4 * TIB / 4096, 1 * MIB, 0, &l) == 0);
	CU_ASSERT(l.region_count == 4194304 - 3);
	CU_ASSERT(l.data_offset_blocks == 768);
	CU_ASSERT(l.data_offset_blocks + l.data_blocks <= 4 * TIB / 4096);
	CU_ASSERT(dnv_layout_compute(4 * TIB / 4096, 4 * MIB, 0, &l) == 0);
	CU_ASSERT(l.region_count == 1048575);
	CU_ASSERT(l.data_offset_blocks == 256);
}

static void
test_layout_edges(void)
{
	struct dnv_layout l;
	uint64_t L, n;

	/* Region not a multiple of 4096, or zero. */
	CU_ASSERT(dnv_layout_compute(1 << 20, 6000, 0, &l) == -EINVAL);
	CU_ASSERT(dnv_layout_compute(1 << 20, 0, 0, &l) == -EINVAL);
	CU_ASSERT(dnv_layout_compute(1 << 20, 512, 0, &l) == -EINVAL);
	/* Size not a whole number of regions. */
	CU_ASSERT(dnv_layout_compute(1 << 20, 1 * MIB, 1 * MIB + 4096, &l) == -EINVAL);
	CU_ASSERT(dnv_layout_compute(1 << 20, 1 * MIB, 512, &l) == -EINVAL);
	CU_ASSERT(dnv_layout_compute(1 << 20, 1 * MIB, MIB / 2, &l) == -EINVAL);
	/* Does not fit. */
	CU_ASSERT(dnv_layout_compute(0, 1 * MIB, 0, &l) == -ENOSPC);
	CU_ASSERT(dnv_layout_compute(256, 1 * MIB, 0, &l) == -ENOSPC);
	CU_ASSERT(dnv_layout_compute(511, 1 * MIB, 0, &l) == -ENOSPC);
	CU_ASSERT(dnv_layout_compute(512 + 500, 1 * MIB, 4 * MIB, &l) == -ENOSPC);
	CU_ASSERT(dnv_layout_compute(256 + 4 * 256, 1 * MIB, 4 * MIB, &l) == 0);
	/* Exactly one region after the 1 MiB head. */
	CU_ASSERT(dnv_layout_compute(512, 1 * MIB, 0, &l) == 0);
	CU_ASSERT(l.region_count == 1 && l.data_offset_blocks == 256 && l.data_blocks == 256);
	CU_ASSERT(l.map_area_bytes == 6 * 4096);
	/* A given size smaller than the leg allows. */
	CU_ASSERT(dnv_layout_compute(1 << 20, 1 * MIB, 8 * MIB, &l) == 0);
	CU_ASSERT(l.region_count == 8 && l.data_blocks == 2048 && l.data_offset_blocks == 256);
	/* A leg that is not a whole number of regions: the tail is unused. */
	CU_ASSERT(dnv_layout_compute(256 + 3 * 256 + 100, 1 * MIB, 0, &l) == 0);
	CU_ASSERT(l.region_count == 3);

	/* Where the map area crosses a 1 MiB step (4 KiB regions): the head
	 * grows from 1 MiB to 2 MiB past 50 map blocks (1,612,800 regions). */
	L = 256 + 1612800;
	CU_ASSERT(dnv_layout_compute(L, 4096, 0, &l) == 0);
	CU_ASSERT(l.region_count == 1612800 && l.data_offset_blocks == 256);
	L = 256 + 1612800 + 300;
	CU_ASSERT(dnv_layout_compute(L, 4096, 0, &l) == 0);
	CU_ASSERT(l.region_count == L - 512 && l.data_offset_blocks == 512);
	/* Sweep: the result is the largest that fits. */
	for (L = 1612800 - 600; L < 1612800 + 900; L += 7) {
		CU_ASSERT(dnv_layout_compute(L, 4096, 0, &l) == 0);
		n = l.region_count;
		CU_ASSERT(l.data_offset_blocks == ref_offset(n));
		CU_ASSERT(ref_offset(n) + n <= L);
		CU_ASSERT(ref_offset(n + 1) + n + 1 > L);
	}
	/* A huge leg does not overflow; the region count stops at the
	 * format's limit (a map block number is 32 bits wide). */
	CU_ASSERT(dnv_layout_compute(UINT64_MAX, 4096, 0, &l) == 0);
	CU_ASSERT(l.region_count == (uint64_t)UINT32_MAX * 32256);
	CU_ASSERT(l.data_offset_blocks <= UINT64_MAX - l.data_blocks);
	CU_ASSERT(l.data_offset_blocks == ref_offset(l.region_count));
	CU_ASSERT(dnv_layout_compute(UINT64_MAX, 1 * MIB, 0, &l) == 0);
	CU_ASSERT(l.region_count == (uint64_t)UINT32_MAX * 32256);
	CU_ASSERT(dnv_layout_compute(UINT64_MAX, 4096, (uint64_t)UINT32_MAX * 32256 * 4096,
				     &l) == 0);
	CU_ASSERT(dnv_layout_compute(UINT64_MAX, 4096, ((uint64_t)UINT32_MAX * 32256 + 1) * 4096,
				     &l) == -EINVAL);
}

/* DESIGN 7.1 step 3: a create zeroes 1 MiB at the start of the data area,
 * or the whole data area when it is smaller. */
static void
test_create_zero_blocks(void)
{
	CU_ASSERT(DNV_MIRROR_CREATE_ZERO_BYTES == 1 * MIB);
	CU_ASSERT(dnv_create_zero_blocks(1) == 1);
	CU_ASSERT(dnv_create_zero_blocks(255) == 255);
	CU_ASSERT(dnv_create_zero_blocks(256) == 256);
	CU_ASSERT(dnv_create_zero_blocks(257) == 256);
	CU_ASSERT(dnv_create_zero_blocks(1u << 20) == 256);
	CU_ASSERT(dnv_create_zero_blocks(UINT64_MAX) == 256);
}

/* ------------------------------------------------------------------ */
/* The start rule, as a table                                          */
/* ------------------------------------------------------------------ */

struct t_sb {
	uint64_t	term;
	uint64_t	gen;
	uint8_t		inst;
	const char	*st;	/* NULL ends the list */
	uint32_t	flags;
};

/* Leg modifiers. */
#define M_FOREIGN	0x01	/* its superblock names another array */
#define M_OWN_REMOVED	0x02	/* its own copy marks its own slot removed */
#define M_READ_ERR	0x04	/* the leg could not be read (read_rc) */
#define M_NO_SB		0x08	/* blank: no valid slot */
#define M_MAJOR2	0x10	/* its newest slot has major version 2 */
#define M_GEOM		0x20	/* its superblock has another region size */
#define M_SAME_KEY	0x40	/* both slots hold the same key (other instance) */
#define M_BAD_BS	0x80	/* block size 512 in its superblock */
#define M_BAD_STATE	0x100	/* member state 7 in slot 3 */

struct t_leg {
	int		uuid;	/* leg UUID ('L', uuid): 0..3 is the member of that slot */
	int		sb;	/* its newest superblock: index into the row's sbs */
	int		older;	/* an older superblock in its other slot, or -1 */
	unsigned	mod;
};

struct t_row {
	const char	*name;
	struct t_sb	sbs[4];
	int		nlegs;
	struct t_leg	legs[4];
	uint64_t	term;
	bool		force;
	/* expected */
	enum dnv_start_verdict verdict;
	int		bad_leg;
	uint8_t		missing;	/* REFUSE_MISSING: missing_mask */
	int		s_leg;		/* OK: index of the leg holding S */
	bool		clean;
	const char	*start_st;	/* OK: member states of the start superblock */
	uint8_t		src;		/* OK: resync source */
};

#define SB(t, g, i, st, fl)	{ (t), (g), (i), (st), (fl) }
#define LEG(u, s)		{ (u), (s), -1, 0 }
#define LEGO(u, s, o)		{ (u), (s), (o), 0 }
#define LEGM(u, s, m)		{ (u), (s), -1, (m) }
#define OK(s_leg, clean, st, src)	DNV_START_OK, -1, 0, (s_leg), (clean), (st), (src)
#define REFUSE(v, bad)		(v), (bad), 0, -1, false, NULL, 0
#define MISSING(mask)		DNV_START_REFUSE_MISSING, -1, (mask), -1, false, NULL, 0
#define NOSRC			DNV_MIRROR_NO_SOURCE

static const struct t_row g_rows[] = {
	/* ---- every leg present ---- */
	{
		"every leg present, unclean",
		{ SB(1, 1, 1, "HH..", 0) }, 2, { LEG(0, 0), LEG(1, 0) }, 2, false,
		OK(0, false, "HH..", 0)
	},
	{
		"every leg present, clean (orderly stop on every leg)",
		{ SB(1, 3, 1, "HH..", ORD) }, 2, { LEG(0, 0), LEG(1, 0) }, 2, false,
		OK(0, true, "HH..", NOSRC)
	},
	{
		"three legs, clean, restart in the same term",
		{ SB(4, 9, 1, "HHH.", ORD) }, 3, { LEG(2, 0), LEG(0, 0), LEG(1, 0) }, 4, false,
		OK(0, true, "HHH.", NOSRC)
	},
	{
		"one-leg mirror",
		{ SB(1, 1, 1, "H...", 0) }, 1, { LEG(0, 0) }, 1, false,
		OK(0, false, "H...", 0)
	},
	{
		"one-leg mirror, clean",
		{ SB(1, 2, 1, "H...", ORD) }, 1, { LEG(0, 0) }, 2, false,
		OK(0, true, "H...", NOSRC)
	},
	{
		"orderly flag without SAVED_MAPS is still clean",
		{ SB(1, 3, 1, "HH..", DNV_SB_FLAG_ORDERLY_STOP) }, 2,
		{ LEG(0, 0), LEG(1, 0) }, 1, false,
		OK(0, true, "HH..", NOSRC)
	},
	{
		"four slots in use (replace running in a three-leg mirror)",
		{ SB(1, 8, 1, "HHHO", 0) }, 4,
		{ LEG(3, 0), LEG(1, 0), LEG(0, 0), LEG(2, 0) }, 1, false,
		OK(0, false, "HHHO", 0)
	},
	{
		"slot 3 healthy, slot 2 empty",
		{ SB(1, 7, 1, "HH.H", 0) }, 3, { LEG(3, 0), LEG(1, 0), LEG(0, 0) }, 1, false,
		OK(0, false, "HH.H", 0)
	},
	/* ---- orderly stop seen by some legs only ---- */
	{
		"orderly superblock on one leg only (F3): unclean",
		{ SB(1, 3, 1, "HH..", ORD), SB(1, 2, 1, "HH..", 0) }, 2,
		{ LEGO(0, 0, 1), LEG(1, 1) }, 2, false,
		OK(0, false, "HH..", 0)
	},
	{
		"orderly superblock on two of three healthy legs: unclean",
		{ SB(1, 4, 1, "HHH.", ORD), SB(1, 3, 1, "HHH.", 0) }, 3,
		{ LEG(0, 0), LEG(1, 0), LEGO(2, 1, -1) }, 2, false,
		OK(0, false, "HHH.", 0)
	},
	{
		"clean with an out leg given: its old copy does not matter",
		{ SB(1, 3, 1, "HO..", ORD), SB(1, 1, 1, "HH..", 0) }, 2,
		{ LEG(0, 0), LEG(1, 1) }, 2, false,
		OK(0, true, "HO..", NOSRC)
	},
	{
		"clean with an out leg given first",
		{ SB(1, 3, 1, "HO..", ORD), SB(1, 1, 1, "HH..", 0) }, 2,
		{ LEG(1, 1), LEG(0, 0) }, 2, false,
		OK(1, true, "HO..", NOSRC)
	},
	/* ---- a healthy leg missing (F1) ---- */
	{
		"healthy leg missing (F1)",
		{ SB(1, 1, 1, "HH..", 0) }, 1, { LEG(0, 0) }, 2, false,
		MISSING(0x2)
	},
	{
		"healthy leg missing, the other one given (F1)",
		{ SB(1, 1, 1, "HH..", 0) }, 1, { LEG(1, 0) }, 2, false,
		MISSING(0x1)
	},
	{
		"two of three healthy legs missing",
		{ SB(1, 1, 1, "HHH.", 0) }, 1, { LEG(1, 0) }, 2, false,
		MISSING(0x5)
	},
	{
		"healthy leg missing even after an orderly stop",
		{ SB(1, 3, 1, "HH..", ORD) }, 1, { LEG(0, 0) }, 2, false,
		MISSING(0x2)
	},
	/* ---- after an exclusion (model: "drops unreachable", "w fails on") ---- */
	{
		"after an exclusion, the survivor alone",
		{ SB(1, 2, 1, "HO..", 0), SB(1, 1, 1, "HH..", 0) }, 1, { LEGO(0, 0, 1) }, 2, false,
		OK(0, false, "HO..", 0)
	},
	{
		"after an exclusion, both given: the stale leg stays out",
		{ SB(1, 2, 1, "HO..", 0), SB(1, 1, 1, "HH..", 0) }, 2,
		{ LEGO(0, 0, 1), LEG(1, 1) }, 2, false,
		OK(0, false, "HO..", 0)
	},
	{
		"after an exclusion, the stale leg alone is refused (F1)",
		{ SB(1, 2, 1, "HO..", 0), SB(1, 1, 1, "HH..", 0) }, 1, { LEG(1, 1) }, 2, false,
		MISSING(0x1)
	},
	{
		"after an exclusion, the stale leg listed first",
		{ SB(1, 2, 1, "HO..", 0), SB(1, 1, 1, "HH..", 0) }, 2,
		{ LEG(1, 1), LEGO(0, 0, 1) }, 2, false,
		OK(1, false, "HO..", 0)
	},
	{
		"a given leg that S marks out stays out (three legs)",
		{ SB(1, 5, 1, "HHO.", 0) }, 3, { LEG(0, 0), LEG(1, 0), LEG(2, 0) }, 1, false,
		OK(0, false, "HHO.", 0)
	},
	{
		"resync source is the lowest healthy slot",
		{ SB(1, 6, 1, "OHH.", 0), SB(1, 4, 1, "HHH.", 0) }, 3,
		{ LEG(2, 0), LEG(1, 0), LEG(0, 1) }, 1, false,
		OK(0, false, "OHH.", 1)
	},
	/* ---- the newest superblock on one leg only (F3) ---- */
	{
		"F3: newest superblock on one leg only; S from that leg",
		{ SB(1, 2, 1, "HHO.", 0), SB(1, 1, 1, "HHH.", 0) }, 2,
		{ LEGO(0, 0, 1), LEG(1, 1) }, 2, false,
		OK(0, false, "HHO.", 0)
	},
	{
		"F3: S on the second leg given",
		{ SB(1, 2, 1, "HHO.", 0), SB(1, 1, 1, "HHH.", 0) }, 2,
		{ LEG(1, 1), LEGO(0, 0, 1) }, 2, false,
		OK(1, false, "HHO.", 0)
	},
	{
		"F3: the legs that lack the newest superblock alone are refused",
		{ SB(1, 2, 1, "HHO.", 0), SB(1, 1, 1, "HHH.", 0) }, 2,
		{ LEG(1, 1), LEG(2, 1) }, 2, false,
		MISSING(0x1)
	},
	{
		"F3: every leg S names is required",
		{ SB(1, 2, 1, "HHO.", 0), SB(1, 1, 1, "HHH.", 0) }, 2,
		{ LEGO(0, 0, 1), LEG(2, 1) }, 2, false,
		MISSING(0x2)
	},
	{
		"F3: all three given, the excluded leg stays out",
		{ SB(1, 2, 1, "HHO.", 0), SB(1, 1, 1, "HHH.", 0) }, 3,
		{ LEGO(0, 0, 1), LEG(1, 1), LEG(2, 1) }, 2, false,
		OK(0, false, "HHO.", 0)
	},
	/* ---- takeovers ---- */
	{
		"a new term's start superblock on one leg only",
		{ SB(2, 2, 2, "HH..", 0), SB(1, 1, 1, "HH..", 0) }, 2,
		{ LEGO(0, 0, 1), LEG(1, 1) }, 3, false,
		OK(0, false, "HH..", 0)
	},
	{
		"a new term's start superblock on one leg only: the other leg alone",
		{ SB(2, 2, 2, "HH..", 0), SB(1, 1, 1, "HH..", 0) }, 1, { LEG(1, 1) }, 3, false,
		MISSING(0x1)
	},
	{
		"a larger term beats a larger generation",
		{ SB(2, 2, 2, "HO..", 0), SB(1, 9, 1, "HH..", 0) }, 2,
		{ LEG(1, 1), LEG(0, 0) }, 2, false,
		OK(1, false, "HO..", 0)
	},
	/* ---- model trace no-anchor: the add superblock landed on the joiner only ---- */
	{
		"add superblock on the joiner only: both given",
		{ SB(1, 3, 1, "HH..", 0), SB(1, 2, 1, "HO..", 0) }, 2,
		{ LEG(0, 1), LEG(1, 0) }, 2, false,
		OK(1, false, "HH..", 0)
	},
	{
		"add superblock on the joiner only: the old leg alone",
		{ SB(1, 3, 1, "HH..", 0), SB(1, 2, 1, "HO..", 0) }, 1, { LEG(0, 1) }, 2, false,
		OK(0, false, "HO..", 0)
	},
	{
		"add superblock on the joiner only: the joiner alone is refused",
		{ SB(1, 3, 1, "HH..", 0), SB(1, 2, 1, "HO..", 0) }, 1, { LEG(1, 0) }, 2, false,
		MISSING(0x1)
	},
	/* ---- model trace start-retry ---- */
	{
		"start-retry: t2's start superblock on one leg; t3 from the other leg alone",
		{ SB(2, 4, 2, "HH..", 0), SB(1, 3, 1, "HH..", 0) }, 1, { LEG(1, 1) }, 3, false,
		MISSING(0x1)
	},
	{
		"start-retry: t3 with both legs starts from t2's superblock",
		{ SB(2, 4, 2, "HH..", 0), SB(1, 3, 1, "HH..", 0) }, 2,
		{ LEG(0, 0), LEG(1, 1) }, 3, false,
		OK(0, false, "HH..", 0)
	},
	/* ---- replace (two-legs-one-replaced): add then remove ---- */
	{
		"replace: add superblock on the joiner only, old legs given",
		{ SB(1, 1, 1, "HH..", 0), SB(1, 2, 1, "HHH.", 0) }, 2,
		{ LEG(0, 0), LEG(1, 0) }, 2, false,
		OK(0, false, "HH..", 0)
	},
	{
		"replace: add superblock on the joiner only, joiner given too",
		{ SB(1, 1, 1, "HH..", 0), SB(1, 2, 1, "HHH.", 0) }, 3,
		{ LEG(0, 0), LEG(1, 0), LEG(2, 1) }, 2, false,
		OK(2, false, "HHH.", 0)
	},
	{
		"replace: add superblock on the joiner only, joiner alone refused",
		{ SB(1, 1, 1, "HH..", 0), SB(1, 2, 1, "HHH.", 0) }, 1, { LEG(2, 1) }, 2, false,
		MISSING(0x3)
	},
	{
		"replace done: the new leg alone",
		{ SB(1, 3, 1, ".H..", 0) }, 1, { LEG(1, 0) }, 2, false,
		OK(0, false, ".H..", 1)
	},
	{
		"replace done: the removed leg given too (its own copy says removed)",
		{ SB(1, 3, 1, ".H..", 0) }, 2, { LEGM(0, 0, M_OWN_REMOVED), LEG(1, 0) }, 2, false,
		REFUSE(DNV_START_REFUSE_REMOVED, 0)
	},
	{
		"replace done: the removed leg given second",
		{ SB(1, 3, 1, ".H..", 0) }, 2, { LEG(1, 0), LEGM(0, 0, M_OWN_REMOVED) }, 2, false,
		REFUSE(DNV_START_REFUSE_REMOVED, 1)
	},
	{
		"replace done: the removed leg alone",
		{ SB(1, 3, 1, ".H..", 0) }, 1, { LEGM(0, 0, M_OWN_REMOVED) }, 2, false,
		REFUSE(DNV_START_REFUSE_REMOVED, 0)
	},
	{
		"remove landed on the new leg only: the old leg is no member of S",
		{ SB(1, 3, 1, ".H..", 0), SB(1, 2, 1, "HH..", 0) }, 2,
		{ LEG(0, 1), LEG(1, 0) }, 2, false,
		REFUSE(DNV_START_REFUSE_REMOVED, 0)
	},
	{
		"remove landed on the new leg only: the old leg alone is refused",
		{ SB(1, 3, 1, ".H..", 0), SB(1, 2, 1, "HH..", 0) }, 1, { LEG(0, 1) }, 2, false,
		MISSING(0x2)
	},
	{
		"remove landed on the removed leg only: refused as removed",
		{ SB(1, 3, 1, ".H..", 0), SB(1, 2, 1, "HH..", 0) }, 2,
		{ LEGM(0, 0, M_OWN_REMOVED), LEG(1, 1) }, 2, false,
		REFUSE(DNV_START_REFUSE_REMOVED, 0)
	},
	{
		"remove landed on the removed leg only: the other leg alone needs it",
		{ SB(1, 3, 1, ".H..", 0), SB(1, 2, 1, "HH..", 0) }, 1, { LEG(1, 1) }, 2, false,
		MISSING(0x1)
	},
	{
		"a leg's own older copy says removed while S still lists it",
		{ SB(1, 5, 1, "HH..", 0), SB(1, 3, 1, ".H..", 0) }, 2,
		{ LEGM(0, 1, M_OWN_REMOVED), LEG(1, 0) }, 2, false,
		REFUSE(DNV_START_REFUSE_REMOVED, 0)
	},
	{
		"S marks a given leg removed",
		{ SB(1, 5, 1, "HR..", 0), SB(1, 4, 1, "HH..", 0) }, 2,
		{ LEG(0, 0), LEG(1, 1) }, 2, false,
		REFUSE(DNV_START_REFUSE_REMOVED, 1)
	},
	{
		"a leg whose UUID no slot of S has",
		{ SB(1, 1, 1, "HH..", 0) }, 3, { LEG(0, 0), LEG(1, 0), LEG(5, 0) }, 2, false,
		REFUSE(DNV_START_REFUSE_REMOVED, 2)
	},
	/* ---- foreign, duplicate, unreadable ---- */
	{
		"a foreign leg",
		{ SB(1, 1, 1, "HH..", 0) }, 2, { LEG(0, 0), LEGM(1, 0, M_FOREIGN) }, 2, false,
		REFUSE(DNV_START_REFUSE_FOREIGN, 1)
	},
	{
		"a foreign leg with the newest key: the majority is the array",
		{ SB(1, 1, 1, "HHH.", 0), SB(9, 9, 2, "HHH.", 0) }, 3,
		{ LEG(0, 0), LEGM(1, 1, M_FOREIGN), LEG(2, 0) }, 9, false,
		REFUSE(DNV_START_REFUSE_FOREIGN, 1)
	},
	{
		"two legs of two arrays: the newer key is taken as the array",
		{ SB(1, 1, 1, "HH..", 0), SB(2, 2, 2, "HH..", 0) }, 2,
		{ LEG(0, 0), LEGM(1, 1, M_FOREIGN) }, 3, false,
		REFUSE(DNV_START_REFUSE_FOREIGN, 0)
	},
	{
		"a duplicate leg",
		{ SB(1, 1, 1, "HH..", 0) }, 2, { LEG(0, 0), LEG(0, 0) }, 2, false,
		REFUSE(DNV_START_REFUSE_DUPLICATE, 1)
	},
	{
		"a duplicate leg among three",
		{ SB(1, 1, 1, "HH..", 0) }, 3, { LEG(0, 0), LEG(1, 0), LEG(1, 0) }, 2, false,
		REFUSE(DNV_START_REFUSE_DUPLICATE, 2)
	},
	{
		"an unreadable leg: read error",
		{ SB(1, 1, 1, "HH..", 0) }, 2, { LEG(0, 0), LEGM(1, 0, M_READ_ERR) }, 2, false,
		REFUSE(DNV_START_REFUSE_UNREADABLE, 1)
	},
	{
		"an unreadable leg: no valid superblock (a blank leg)",
		{ SB(1, 1, 1, "HH..", 0) }, 2, { LEGM(0, 0, M_NO_SB), LEG(1, 0) }, 2, false,
		REFUSE(DNV_START_REFUSE_UNREADABLE, 0)
	},
	{
		"an unreadable leg: a newer major version",
		{ SB(1, 1, 1, "HH..", 0) }, 2, { LEG(0, 0), LEGM(1, 0, M_MAJOR2) }, 2, false,
		REFUSE(DNV_START_REFUSE_UNREADABLE, 1)
	},
	{
		"an unreadable leg, even when not needed by S",
		{ SB(1, 2, 1, "HO..", 0) }, 2, { LEG(0, 0), LEGM(1, 0, M_READ_ERR) }, 2, false,
		REFUSE(DNV_START_REFUSE_UNREADABLE, 1)
	},
	/* ---- term ---- */
	{
		"a smaller term",
		{ SB(5, 7, 1, "HH..", 0) }, 2, { LEG(0, 0), LEG(1, 0) }, 4, false,
		REFUSE(DNV_START_REFUSE_TERM, 0)
	},
	{
		"a smaller term than one leg's",
		{ SB(5, 7, 1, "HO..", 0), SB(3, 6, 1, "HH..", 0) }, 2,
		{ LEG(1, 1), LEG(0, 0) }, 4, false,
		REFUSE(DNV_START_REFUSE_TERM, 1)
	},
	{
		"a smaller term, also when forced",
		{ SB(5, 7, 1, "HH..", 0) }, 1, { LEG(0, 0) }, 4, true,
		REFUSE(DNV_START_REFUSE_TERM, 0)
	},
	{
		"an equal term is allowed",
		{ SB(5, 7, 1, "HH..", 0) }, 2, { LEG(0, 0), LEG(1, 0) }, 5, false,
		OK(0, false, "HH..", 0)
	},
	/* DESIGN 7.4, 3.2, DESIGN_ISSUES.md 15: a forced start needs a fresh
	 * term, larger than every term on the given legs. */
	{
		"forced start with an equal term is refused (it needs a fresh term)",
		{ SB(5, 7, 1, "HH..", 0) }, 1, { LEG(0, 0) }, 5, true,
		REFUSE(DNV_START_REFUSE_TERM, 0)
	},
	{
		"forced start with term + 1 is accepted",
		{ SB(5, 7, 1, "HH..", 0) }, 1, { LEG(0, 0) }, 6, true,
		OK(0, false, "HO..", 0)
	},
	{
		"forced start with every leg given and an equal term is refused",
		{ SB(5, 7, 1, "HH..", 0) }, 2, { LEG(0, 0), LEG(1, 0) }, 5, true,
		REFUSE(DNV_START_REFUSE_TERM, 0)
	},
	{
		"forced start with an equal term: the newest term on the second leg given",
		{ SB(5, 7, 1, "HO..", 0), SB(3, 6, 1, "HH..", 0) }, 2,
		{ LEG(1, 1), LEG(0, 0) }, 5, true,
		REFUSE(DNV_START_REFUSE_TERM, 1)
	},
	{
		"forced start with term + 1 over legs of two terms is accepted",
		{ SB(5, 7, 1, "HO..", 0), SB(3, 6, 1, "HH..", 0) }, 2,
		{ LEG(1, 1), LEG(0, 0) }, 6, true,
		OK(1, false, "HO..", 0)
	},
	/* ---- forks (F6) ---- */
	{
		"fork: same key, different instance (F6)",
		{ SB(3, 5, 1, "HH..", 0), SB(3, 5, 2, "HH..", 0) }, 2,
		{ LEG(0, 0), LEG(1, 1) }, 3, false,
		REFUSE(DNV_START_REFUSE_FORK, 1)
	},
	{
		"fork: same key, same instance, different member table",
		{ SB(3, 5, 1, "HH..", 0), SB(3, 5, 1, "HO..", 0) }, 2,
		{ LEG(0, 0), LEG(1, 1) }, 3, false,
		REFUSE(DNV_START_REFUSE_FORK, 1)
	},
	{
		"fork: same key, different flags",
		{ SB(3, 5, 1, "HH..", ORD), SB(3, 5, 1, "HH..", 0) }, 2,
		{ LEG(0, 0), LEG(1, 1) }, 3, false,
		REFUSE(DNV_START_REFUSE_FORK, 1)
	},
	{
		"fork: S on the second leg",
		{ SB(3, 4, 1, "HH..", 0), SB(3, 5, 2, "HH..", 0), SB(3, 5, 3, "HH..", 0) }, 3,
		{ LEG(0, 0), LEG(1, 1), LEG(2, 2) }, 3, false,
		REFUSE(DNV_START_REFUSE_FORK, 2)
	},
	{
		/* Term 4: a forced start needs a fresh term
		 * (DESIGN_ISSUES.md 15); the fork is still found. */
		"fork, also when forced",
		{ SB(3, 5, 1, "HH..", 0), SB(3, 5, 2, "HH..", 0) }, 2,
		{ LEG(0, 0), LEG(1, 1) }, 4, true,
		REFUSE(DNV_START_REFUSE_FORK, 1)
	},
	{
		"fork inside one leg (both slots with the same key)",
		{ SB(1, 2, 1, "HH..", 0) }, 2, { LEG(0, 0), LEGM(1, 0, M_SAME_KEY) }, 2, false,
		REFUSE(DNV_START_REFUSE_FORK, 1)
	},
	{
		"same key below S is not checked (the design checks S's key only)",
		{ SB(3, 6, 1, "HOO.", 0), SB(3, 5, 2, "HHH.", 0), SB(3, 5, 3, "HHH.", 0) }, 3,
		{ LEG(0, 0), LEG(1, 1), LEG(2, 2) }, 3, false,
		OK(0, false, "HOO.", 0)
	},
	/* ---- forced start (DESIGN 7.4, DESIGN_ISSUES 2) ---- */
	{
		"forced start leaving a healthy leg out",
		{ SB(1, 4, 1, "HH..", 0) }, 1, { LEG(0, 0) }, 2, true,
		OK(0, false, "HO..", 0)
	},
	{
		"forced start leaving two of three healthy legs out",
		{ SB(1, 4, 1, "HHH.", 0) }, 1, { LEG(2, 0) }, 2, true,
		OK(0, false, "OOH.", 2)
	},
	{
		"forced start from the stale leg after an exclusion (may lose writes)",
		{ SB(1, 2, 1, "HO..", 0), SB(1, 1, 1, "HH..", 0) }, 1, { LEG(1, 1) }, 2, true,
		OK(0, false, "OH..", 1)
	},
	{
		"forced start with every healthy leg given: forced and unclean",
		{ SB(1, 3, 1, "HH..", ORD) }, 2, { LEG(0, 0), LEG(1, 0) }, 2, true,
		OK(0, false, "HH..", 0)
	},
	{
		"forced start: a given out leg stays out",
		{ SB(1, 4, 1, "HHO.", 0) }, 2, { LEG(0, 0), LEG(2, 0) }, 2, true,
		OK(0, false, "HOO.", 0)
	},
	{
		"forced start where no given leg is healthy in S",
		{ SB(1, 2, 1, "HO..", 0) }, 1, { LEG(1, 0) }, 2, true,
		REFUSE(DNV_START_REFUSE_NO_HEALTHY, -1)
	},
	{
		"the same legs without force: the rule refuses",
		{ SB(1, 2, 1, "HO..", 0) }, 1, { LEG(1, 0) }, 2, false,
		MISSING(0x1)
	},
	{
		"forced start does not skip the removed check",
		{ SB(1, 3, 1, ".H..", 0) }, 1, { LEGM(0, 0, M_OWN_REMOVED) }, 2, true,
		REFUSE(DNV_START_REFUSE_REMOVED, 0)
	},
	{
		"forced start does not skip the foreign check",
		{ SB(1, 3, 1, "HH..", 0) }, 2, { LEG(0, 0), LEGM(1, 0, M_FOREIGN) }, 2, true,
		REFUSE(DNV_START_REFUSE_FOREIGN, 1)
	},
	/* ---- geometry ---- */
	{
		"geometry differs on one leg",
		{ SB(1, 3, 1, "HH..", 0), SB(1, 2, 1, "HH..", 0) }, 2,
		{ LEG(0, 0), LEGM(1, 1, M_GEOM) }, 2, false,
		REFUSE(DNV_START_REFUSE_GEOMETRY, 1)
	},
	{
		"S has a block size other than 4096",
		{ SB(1, 3, 1, "HH..", 0), SB(1, 2, 1, "HH..", 0) }, 2,
		{ LEGM(0, 0, M_BAD_BS), LEG(1, 1) }, 2, false,
		REFUSE(DNV_START_REFUSE_GEOMETRY, 0)
	},
	{
		"S has an unknown member state",
		{ SB(1, 3, 1, "HH..", 0), SB(1, 2, 1, "HH..", 0) }, 2,
		{ LEG(1, 1), LEGM(0, 0, M_BAD_STATE) }, 2, false,
		REFUSE(DNV_START_REFUSE_GEOMETRY, 1)
	},
	{
		"S with no healthy slot",
		{ SB(1, 3, 1, "OO..", 0) }, 2, { LEG(0, 0), LEG(1, 0) }, 2, false,
		REFUSE(DNV_START_REFUSE_NO_HEALTHY, -1)
	},
};

static const char *g_leg_names[4] = { "leg0", "leg1", "leg2", "leg3" };

static void
sb_of(const struct t_sb *t, struct dnv_sb *sb)
{
	mk_sb(sb, t->term, t->gen, t->inst, t->st, t->flags);
}

static void
apply_leg_mods(const struct t_leg *tl, struct dnv_sb *sb)
{
	mk_uuid(&sb->leg_uuid, 'L', (uint8_t)tl->uuid);
	if (tl->mod & M_FOREIGN) {
		mk_uuid(&sb->array_uuid, 'A', 1);
	}
	if (tl->mod & M_OWN_REMOVED) {
		mk_uuid(&sb->members[tl->uuid].uuid, 'L', (uint8_t)tl->uuid);
		sb->members[tl->uuid].state = DNV_SB_MEMBER_REMOVED;
	}
	if (tl->mod & M_GEOM) {
		sb->region_blocks *= 2;
	}
	if (tl->mod & M_BAD_BS) {
		sb->block_size = 512;
	}
	if (tl->mod & M_BAD_STATE) {
		sb->members[3].state = 7;
	}
}

/* Writes the leg's slots into an 8 KiB buffer and picks, as core.c does. */
static void
build_leg(const struct t_row *r, int i, struct dnv_start_leg *leg)
{
	const struct t_leg *tl = &r->legs[i];
	uint8_t buf[8192];
	struct dnv_sb own, old;

	memset(leg, 0, sizeof(*leg));
	memset(buf, 0, sizeof(buf));
	leg->bdev_name = g_leg_names[i];
	if (tl->mod & M_READ_ERR) {
		leg->read_rc = -EIO;
		return;
	}
	if (!(tl->mod & M_NO_SB)) {
		if (tl->older >= 0) {
			sb_of(&r->sbs[tl->older], &old);
			apply_leg_mods(tl, &old);
			put_slot(buf, &old);
		}
		sb_of(&r->sbs[tl->sb], &own);
		apply_leg_mods(tl, &own);
		if (tl->mod & M_MAJOR2) {
			own.major = 2;
		}
		put_slot(buf, &own);
		if (tl->mod & M_SAME_KEY) {
			old = own;
			mk_uuid(&old.instance, 'I', 200);
			dnv_sb_encode(&old, buf + 4096 * (1 - dnv_sb_slot_of_gen(own.generation)));
		}
	}
	leg->pick_rc = dnv_sb_pick(buf, &leg->sb);
}

static int
verdict_errno(enum dnv_start_verdict v)
{
	switch (v) {
	case DNV_START_OK:
		return 0;
	case DNV_START_REFUSE_UNREADABLE:
		return -EIO;
	case DNV_START_REFUSE_FOREIGN:
	case DNV_START_REFUSE_DUPLICATE:
	case DNV_START_REFUSE_GEOMETRY:
		return -EINVAL;
	case DNV_START_REFUSE_REMOVED:
		return -ENOENT;
	case DNV_START_REFUSE_TERM:
		return -ESTALE;
	case DNV_START_REFUSE_FORK:
		return -EEXIST;
	case DNV_START_REFUSE_MISSING:
		return -EAGAIN;
	case DNV_START_REFUSE_NO_HEALTHY:
		return -ENODEV;
	case DNV_START_REFUSE_SLOT_UNREAD:
		return -EIO;
	case DNV_START_REFUSE_FLOOR:
		return -ERANGE;
	}
	return 1;
}

static int g_row_failures;

#define ROW_CHECK(row, cond) do {						\
		if (!(cond)) {							\
			printf("\n    start row \"%s\": failed: %s", (row)->name, #cond); \
			g_row_failures++;					\
		}								\
		CU_ASSERT(cond);						\
	} while (0)

static void
check_ok_row(const struct t_row *r, const struct dnv_start_leg *legs,
	     const struct dnv_start_input *in, const struct dnv_start_result *res)
{
	const struct dnv_sb *S = &legs[r->s_leg].sb;
	const struct dnv_sb *n = &res->start_sb;
	uint8_t healthy = 0, given = 0, left_out, s_healthy;
	char got[5];
	int i;

	ROW_CHECK(r, res->s_leg == r->s_leg);
	ROW_CHECK(r, dnv_sb_key_cmp(&res->S, S) == 0 && dnv_sb_same(&res->S, S));
	ROW_CHECK(r, res->clean == r->clean);
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		got[i] = char_of(n->members[i].state);
		if (r->start_st[i] == 'H') {
			healthy |= (uint8_t)(1u << i);
		}
		/* The member UUIDs are S's. */
		ROW_CHECK(r, uuid_eq(&n->members[i].uuid, &S->members[i].uuid));
	}
	got[4] = '\0';
	if (strncmp(got, r->start_st, 4) != 0) {
		printf("\n    start row \"%s\": start superblock members %s, want %s",
		       r->name, got, r->start_st);
	}
	ROW_CHECK(r, strncmp(got, r->start_st, 4) == 0);
	ROW_CHECK(r, res->healthy_mask == healthy);
	ROW_CHECK(r, dnv_sb_healthy_mask(n) == healthy);
	for (i = 0; i < in->nlegs; i++) {
		/* Leg UUID index = its slot in every row that starts. */
		ROW_CHECK(r, res->leg_slot[i] == r->legs[i].uuid);
		given |= (uint8_t)(1u << r->legs[i].uuid);
	}
	for (; i < DNV_MIRROR_MAX_SLOTS; i++) {
		ROW_CHECK(r, res->leg_slot[i] == -1);
	}
	ROW_CHECK(r, res->given_out_mask == (given & (uint8_t)~healthy));

	/* DESIGN 7.2 step 6: the start superblock's fields. */
	ROW_CHECK(r, n->major == DNV_MIRROR_MAJOR && n->minor == DNV_MIRROR_MINOR);
	ROW_CHECK(r, uuid_eq(&n->array_uuid, &S->array_uuid));
	ROW_CHECK(r, spdk_uuid_is_null(&n->leg_uuid));
	ROW_CHECK(r, n->term == r->term);
	ROW_CHECK(r, uuid_eq(&n->instance, &in->new_instance));
	ROW_CHECK(r, n->generation == S->generation + 1);
	ROW_CHECK(r, (n->flags & (DNV_SB_FLAG_ORDERLY_STOP | DNV_SB_FLAG_SAVED_MAPS)) == 0);
	ROW_CHECK(r, n->saved.term == 0 && n->saved.generation == 0 && n->saved.maps_present == 0 &&
		  spdk_uuid_is_null(&n->saved.instance));
	ROW_CHECK(r, n->resync_source == r->src);
	ROW_CHECK(r, n->block_size == S->block_size && n->region_blocks == S->region_blocks &&
		  n->data_offset_blocks == S->data_offset_blocks &&
		  n->data_blocks == S->data_blocks &&
		  n->map_area_bytes == S->map_area_bytes);
	/* DESIGN 7.2 step 5: never clean when forced. */
	if (r->force) {
		ROW_CHECK(r, !res->clean);
	}
	if (res->clean) {
		ROW_CHECK(r, (S->flags & DNV_SB_FLAG_ORDERLY_STOP) != 0);
		ROW_CHECK(r, n->resync_source == DNV_MIRROR_NO_SOURCE);
	} else {
		ROW_CHECK(r, n->resync_source == __builtin_ctz(healthy));
	}

	s_healthy = dnv_sb_healthy_mask(S);
	left_out = s_healthy & (uint8_t)~given;
	if (r->force) {
		/* DESIGN 7.4: the force is recorded. */
		ROW_CHECK(r, (n->flags & DNV_SB_FLAG_FORCED) != 0);
		ROW_CHECK(r, n->forced.term == r->term);
		ROW_CHECK(r, n->forced.generation == n->generation);
		ROW_CHECK(r, n->forced.left_out_mask == left_out);
		ROW_CHECK(r, healthy == (s_healthy & given));
		ROW_CHECK(r, res->missing_mask == left_out);
		ROW_CHECK(r, res->nmissing == __builtin_popcount(left_out));
	} else {
		ROW_CHECK(r, (n->flags & DNV_SB_FLAG_FORCED) == (S->flags & DNV_SB_FLAG_FORCED));
		ROW_CHECK(r, n->forced.term == S->forced.term &&
			  n->forced.generation == S->forced.generation &&
			  n->forced.left_out_mask == S->forced.left_out_mask);
		ROW_CHECK(r, healthy == s_healthy);
		ROW_CHECK(r, res->missing_mask == 0 && res->nmissing == 0);
	}
	/* Encodes and decodes to itself. */
	{
		uint8_t buf[4096];
		struct dnv_sb back;

		dnv_sb_encode(n, buf);
		ROW_CHECK(r, dnv_sb_decode(buf, &back) == 0 && sb_equal_all(&back, n));
	}
}

static void
run_row(const struct t_row *r)
{
	struct dnv_start_leg legs[4];
	struct dnv_start_input in;
	struct dnv_start_result res;
	int i, k, rc;

	for (i = 0; i < r->nlegs; i++) {
		build_leg(r, i, &legs[i]);
	}
	memset(&in, 0, sizeof(in));
	in.legs = legs;
	in.nlegs = r->nlegs;
	in.term = r->term;
	in.force = r->force;
	mk_uuid(&in.new_instance, 'I', 99);

	memset(&res, 0xA5, sizeof(res));
	rc = dnv_start_decide(&in, &res);
	if (res.verdict != r->verdict || rc != verdict_errno(r->verdict)) {
		printf("\n    start row \"%s\": verdict %d (%s) rc %d bad_leg %d, want %d (%s)",
		       r->name, res.verdict, dnv_start_verdict_str(res.verdict), rc, res.bad_leg,
		       r->verdict, dnv_start_verdict_str(r->verdict));
	}
	ROW_CHECK(r, res.verdict == r->verdict);
	ROW_CHECK(r, rc == verdict_errno(r->verdict));
	ROW_CHECK(r, res.bad_leg == r->bad_leg);

	if (r->verdict == DNV_START_REFUSE_MISSING) {
		ROW_CHECK(r, res.missing_mask == r->missing);
		ROW_CHECK(r, res.nmissing == __builtin_popcount(r->missing));
		k = 0;
		for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
			if (r->missing & (1u << i)) {
				struct spdk_uuid u;

				mk_uuid(&u, 'L', (uint8_t)i);
				ROW_CHECK(r, k < res.nmissing &&
					  uuid_eq(&res.missing_uuids[k], &u));
				k++;
			}
		}
	}
	if (r->verdict == DNV_START_OK) {
		check_ok_row(r, legs, &in, &res);
	}
}

static void
test_start_table(void)
{
	size_t i;

	g_row_failures = 0;
	for (i = 0; i < SPDK_COUNTOF(g_rows); i++) {
		run_row(&g_rows[i]);
	}
	if (g_row_failures) {
		printf("\n    %d start-row check(s) failed\n", g_row_failures);
	}
}

/* The start superblock's fields when S carries every record. */
static void
test_start_sb_fields(void)
{
	struct dnv_start_leg legs[2];
	struct dnv_start_input in;
	struct dnv_start_result res;
	struct dnv_sb S;
	int i;

	/* S: orderly stop with saved maps, a resync source, an earlier forced
	 * start's record, a newer minor version. */
	mk_sb(&S, 7, 41, 3, "HHO.", ORD | DNV_SB_FLAG_FORCED);
	S.minor = 3;
	S.resync_source = 1;
	S.forced.term = 5;
	S.forced.generation = 30;
	S.forced.left_out_mask = 0x4;
	S.saved.term = 7;
	S.saved.instance = S.instance;
	S.saved.generation = 41;
	S.saved.maps_present = 0x14;

	memset(legs, 0, sizeof(legs));
	for (i = 0; i < 2; i++) {
		legs[i].bdev_name = g_leg_names[i];
		legs[i].sb = S;
		mk_uuid(&legs[i].sb.leg_uuid, 'L', (uint8_t)i);
	}
	memset(&in, 0, sizeof(in));
	in.legs = legs;
	in.nlegs = 2;
	in.term = 8;
	mk_uuid(&in.new_instance, 'I', 50);

	CU_ASSERT(dnv_start_decide(&in, &res) == 0);
	CU_ASSERT(res.verdict == DNV_START_OK);
	CU_ASSERT(res.clean);
	CU_ASSERT(res.start_sb.major == 1 && res.start_sb.minor == 0);
	CU_ASSERT(res.start_sb.term == 8);
	CU_ASSERT(res.start_sb.generation == 42);
	CU_ASSERT(uuid_eq(&res.start_sb.instance, &in.new_instance));
	CU_ASSERT(spdk_uuid_is_null(&res.start_sb.leg_uuid));
	/* ORDERLY_STOP and SAVED_MAPS cleared; the old FORCED flag and record
	 * stay (only those two flags are cleared, DESIGN 7.2 step 6). */
	CU_ASSERT(res.start_sb.flags == DNV_SB_FLAG_FORCED);
	CU_ASSERT(res.start_sb.forced.term == 5 && res.start_sb.forced.generation == 30 &&
		  res.start_sb.forced.left_out_mask == 0x4);
	CU_ASSERT(res.start_sb.saved.term == 0 && res.start_sb.saved.generation == 0 &&
		  res.start_sb.saved.maps_present == 0 &&
		  spdk_uuid_is_null(&res.start_sb.saved.instance));
	CU_ASSERT(res.start_sb.resync_source == DNV_MIRROR_NO_SOURCE);
	CU_ASSERT(res.healthy_mask == 0x3 && res.given_out_mask == 0);
	CU_ASSERT(res.start_sb.members[2].state == DNV_SB_MEMBER_OUT);

	/* Unclean (one healthy leg's copy is older): source = lowest healthy. */
	mk_sb(&legs[1].sb, 7, 40, 3, "HHO.", 0);
	mk_uuid(&legs[1].sb.leg_uuid, 'L', 1);
	CU_ASSERT(dnv_start_decide(&in, &res) == 0);
	CU_ASSERT(!res.clean);
	CU_ASSERT(res.s_leg == 0);
	CU_ASSERT(res.start_sb.resync_source == 0);
	CU_ASSERT(res.start_sb.generation == 42);

	/* Forced: the record is replaced. */
	legs[1].sb = S;
	mk_uuid(&legs[1].sb.leg_uuid, 'L', 1);
	in.nlegs = 1;
	in.force = true;
	CU_ASSERT(dnv_start_decide(&in, &res) == 0);
	CU_ASSERT(!res.clean);
	CU_ASSERT(res.start_sb.flags == DNV_SB_FLAG_FORCED);
	CU_ASSERT(res.start_sb.forced.term == 8 && res.start_sb.forced.generation == 42 &&
		  res.start_sb.forced.left_out_mask == 0x2);
	CU_ASSERT(res.start_sb.members[1].state == DNV_SB_MEMBER_OUT);
	CU_ASSERT(res.healthy_mask == 0x1);
	CU_ASSERT(res.missing_mask == 0x2 && res.nmissing == 1);
	CU_ASSERT(res.start_sb.resync_source == 0);

	/* Bad input. */
	in.nlegs = 0;
	CU_ASSERT(dnv_start_decide(&in, &res) == -EIO);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_UNREADABLE && res.bad_leg == -1);
	in.nlegs = 5;
	CU_ASSERT(dnv_start_decide(&in, &res) == -EIO);
	in.nlegs = 1;
	in.legs = NULL;
	CU_ASSERT(dnv_start_decide(&in, &res) == -EIO);
}

/*
 * A forced start must not reuse the term (DESIGN 7.4, 3.2,
 * DESIGN_ISSUES.md 15), in this sequence:
 *  1) term 5 on A (slot 0) and B (slot 1). A is excluded at generation 11,
 *     durable on B only; B goes on alone to (5,13). A keeps (5,10) naming
 *     both healthy.
 *  2) a forced start from {A} must not reuse term 5; with term 6 it starts
 *     at (6,11), FORCED, B left out, and the forced instance reaches (6,12).
 *  3) a later start with {A,B} takes A's forced lineage as S (term 6 beats
 *     B's (5,13)), so the forced instance's writes are kept and B stays out.
 */
static void
test_forced_fresh_term_outranks(void)
{
	struct dnv_start_leg legs[2];
	struct dnv_start_input in;
	struct dnv_start_result res;
	struct dnv_sb a_own, b_own;

	/* 1) A's own (5,10): A and B healthy. B's own (5,13): A out. */
	mk_sb(&a_own, 5, 10, 1, "HH..", 0);
	mk_uuid(&a_own.leg_uuid, 'L', 0);
	mk_sb(&b_own, 5, 13, 1, "OH..", 0);
	mk_uuid(&b_own.leg_uuid, 'L', 1);

	/* 2) Forced start from {A}. */
	memset(legs, 0, sizeof(legs));
	legs[0].bdev_name = g_leg_names[0];
	legs[0].sb = a_own;
	memset(&in, 0, sizeof(in));
	in.legs = legs;
	in.nlegs = 1;
	in.force = true;
	mk_uuid(&in.new_instance, 'I', 2);

	in.term = 5;	/* the same term: refused, a fresh term is needed */
	CU_ASSERT(dnv_start_decide(&in, &res) == -ESTALE);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_TERM && res.bad_leg == 0);

	in.term = 6;	/* a fresh term: accepted */
	CU_ASSERT(dnv_start_decide(&in, &res) == 0);
	CU_ASSERT(res.verdict == DNV_START_OK);
	CU_ASSERT(res.start_sb.term == 6 && res.start_sb.generation == 11);
	CU_ASSERT((res.start_sb.flags & DNV_SB_FLAG_FORCED) != 0);
	CU_ASSERT(res.start_sb.forced.term == 6 && res.start_sb.forced.left_out_mask == 0x2);
	CU_ASSERT(res.healthy_mask == 0x1);
	CU_ASSERT(res.start_sb.members[1].state == DNV_SB_MEMBER_OUT);

	/* The forced instance goes on to (6,12) on A. */
	a_own = res.start_sb;
	a_own.generation = 12;
	mk_uuid(&a_own.leg_uuid, 'L', 0);

	/* 3) Both legs come back: the forced lineage is S, B stays out. */
	legs[0].sb = a_own;
	legs[1].bdev_name = g_leg_names[1];
	legs[1].sb = b_own;
	in.nlegs = 2;
	in.force = false;
	in.term = 7;
	mk_uuid(&in.new_instance, 'I', 3);
	CU_ASSERT(dnv_start_decide(&in, &res) == 0);
	CU_ASSERT(res.verdict == DNV_START_OK);
	CU_ASSERT(res.s_leg == 0);
	CU_ASSERT(res.S.term == 6 && res.S.generation == 12);
	CU_ASSERT(res.healthy_mask == 0x1 && res.given_out_mask == 0x2);
	CU_ASSERT(res.start_sb.members[0].state == DNV_SB_MEMBER_HEALTHY);
	CU_ASSERT(res.start_sb.members[1].state == DNV_SB_MEMBER_OUT);
	/* The forced record is carried. */
	CU_ASSERT((res.start_sb.flags & DNV_SB_FLAG_FORCED) != 0);
	CU_ASSERT(res.start_sb.forced.term == 6 && res.start_sb.forced.left_out_mask == 0x2);
}

static void
test_verdict_str(void)
{
	int v, w;

	for (v = DNV_START_OK; v <= DNV_START_REFUSE_FLOOR; v++) {
		const char *s = dnv_start_verdict_str((enum dnv_start_verdict)v);

		CU_ASSERT(s != NULL && s[0] != '\0');
		CU_ASSERT(strcmp(s, "unknown verdict") != 0);
		for (w = DNV_START_OK; w < v; w++) {
			CU_ASSERT(strcmp(s, dnv_start_verdict_str((enum dnv_start_verdict)w)) != 0);
		}
	}
	CU_ASSERT(strcmp(dnv_start_verdict_str(DNV_START_OK), "ok") == 0);
	/* The texts the agent reads (it leaves a leg out by them). */
	CU_ASSERT(strcmp(dnv_start_verdict_str(DNV_START_REFUSE_REMOVED),
			 "leg was removed from the array") == 0);
	CU_ASSERT(strcmp(dnv_start_verdict_str(DNV_START_REFUSE_FOREIGN),
			 "leg belongs to another array") == 0);
	CU_ASSERT(strcmp(dnv_start_verdict_str(DNV_START_REFUSE_SLOT_UNREAD),
			 "leg has a superblock slot that could not be read; only a forced start "
			 "from this leg alone may use it") == 0);
	CU_ASSERT(strcmp(dnv_start_verdict_str(DNV_START_REFUSE_FLOOR),
			 "the newest superblock among the given legs is older than the group's "
			 "last forced start") == 0);
	CU_ASSERT(strcmp(dnv_start_verdict_str((enum dnv_start_verdict)99),
			 "unknown verdict") == 0);
}

/* Legs for the tests below: leg i has leg UUID ('L', i) and the default
 * array ('A', 0) unless the test changes it. */
static void
mk_leg(struct dnv_start_leg *leg, int i, const struct dnv_sb *sb)
{
	memset(leg, 0, sizeof(*leg));
	leg->bdev_name = g_leg_names[i];
	leg->sb = *sb;
	mk_uuid(&leg->sb.leg_uuid, 'L', (uint8_t)i);
}

static void
mk_input(struct dnv_start_input *in, const struct dnv_start_leg *legs, int nlegs, uint64_t term,
	 bool force)
{
	memset(in, 0, sizeof(*in));
	in->legs = legs;
	in->nlegs = nlegs;
	in->term = term;
	in->force = force;
	mk_uuid(&in->new_instance, 'I', 77);
}

/* DESIGN 7.2 step 2: with uuid, the array the start expects; the first leg
 * of another array is named whatever the other legs carry. */
static void
test_start_expected_uuid(void)
{
	struct dnv_start_leg legs[3];
	struct dnv_start_input in;
	struct dnv_start_result res;
	struct dnv_sb S;
	struct spdk_uuid x, y;
	int i;

	mk_sb(&S, 2, 5, 1, "HHH.", 0);
	mk_uuid(&x, 'A', 0);
	mk_uuid(&y, 'A', 1);
	for (i = 0; i < 3; i++) {
		mk_leg(&legs[i], i, &S);
	}

	/* Two legs of X, one of Y, uuid X: Y's leg is named. */
	legs[1].sb.array_uuid = y;
	mk_input(&in, legs, 3, 3, false);
	in.has_uuid = true;
	in.uuid = x;
	CU_ASSERT(dnv_start_decide(&in, &res) == -EINVAL);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_FOREIGN && res.bad_leg == 1);

	/* One leg of X, two of Y, uuid X: the first Y leg is named. */
	legs[2].sb.array_uuid = y;
	CU_ASSERT(dnv_start_decide(&in, &res) == -EINVAL);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_FOREIGN && res.bad_leg == 1);
	/* Without uuid the majority decides: the X leg is named. */
	in.has_uuid = false;
	CU_ASSERT(dnv_start_decide(&in, &res) == -EINVAL);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_FOREIGN && res.bad_leg == 0);

	/* Every leg of Y, uuid X: leg 0 is named. */
	legs[0].sb.array_uuid = y;
	in.has_uuid = true;
	CU_ASSERT(dnv_start_decide(&in, &res) == -EINVAL);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_FOREIGN && res.bad_leg == 0);
	/* ... and the same legs start without uuid. */
	in.has_uuid = false;
	CU_ASSERT(dnv_start_decide(&in, &res) == 0);

	/* uuid X, every leg X: the start passes. */
	for (i = 0; i < 3; i++) {
		legs[i].sb.array_uuid = x;
	}
	in.has_uuid = true;
	CU_ASSERT(dnv_start_decide(&in, &res) == 0);
	CU_ASSERT(res.verdict == DNV_START_OK && res.healthy_mask == 0x7);
	CU_ASSERT(uuid_eq(&res.start_sb.array_uuid, &x));
}

/*
 * DESIGN 7.2 step 2, 7.4, DESIGN_ISSUES.md 25: a leg with a slot that was
 * not read is kept healthy only by a forced start that keeps it alone.
 */
static void
test_start_slot_unread(void)
{
	struct dnv_start_leg legs[2];
	struct dnv_start_input in;
	struct dnv_start_result res;
	struct dnv_sb S, older;

	/* Two legs healthy in S, leg 1 with an unread slot: refused, naming
	 * it, with and without force. */
	mk_sb(&S, 4, 9, 1, "HH..", 0);
	mk_leg(&legs[0], 0, &S);
	mk_leg(&legs[1], 1, &S);
	legs[1].slot_unread = true;
	mk_input(&in, legs, 2, 4, false);
	CU_ASSERT(dnv_start_decide(&in, &res) == -EIO);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_SLOT_UNREAD && res.bad_leg == 1);
	mk_input(&in, legs, 2, 5, true);
	CU_ASSERT(dnv_start_decide(&in, &res) == -EIO);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_SLOT_UNREAD && res.bad_leg == 1);

	/* The one healthy leg of S with an unread slot, no force: refused. */
	mk_sb(&S, 4, 9, 1, "HO..", 0);
	mk_leg(&legs[0], 0, &S);
	mk_leg(&legs[1], 1, &S);
	legs[0].slot_unread = true;
	mk_input(&in, legs, 2, 4, false);
	CU_ASSERT(dnv_start_decide(&in, &res) == -EIO);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_SLOT_UNREAD && res.bad_leg == 0);
	mk_input(&in, legs, 1, 4, false);
	CU_ASSERT(dnv_start_decide(&in, &res) == -EIO);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_SLOT_UNREAD && res.bad_leg == 0);

	/* A forced start given only that leg while S calls two legs healthy:
	 * it starts from that leg alone; the other is left out. */
	mk_sb(&S, 4, 9, 1, "HH..", 0);
	mk_leg(&legs[0], 0, &S);
	legs[0].slot_unread = true;
	mk_input(&in, legs, 1, 5, true);
	CU_ASSERT(dnv_start_decide(&in, &res) == 0);
	CU_ASSERT(res.verdict == DNV_START_OK && res.healthy_mask == 0x1);
	CU_ASSERT(res.missing_mask == 0x2 && res.start_sb.forced.left_out_mask == 0x2);
	CU_ASSERT(res.start_sb.members[1].state == DNV_SB_MEMBER_OUT);

	/* S with A healthy and B out, B with an unread slot, no force: B is
	 * marked out and A alone decides, clean as S says. */
	mk_sb(&S, 4, 9, 1, "HO..", ORD);
	mk_sb(&older, 4, 6, 1, "HH..", 0);
	mk_leg(&legs[0], 0, &S);
	mk_leg(&legs[1], 1, &older);
	legs[1].slot_unread = true;
	mk_input(&in, legs, 2, 4, false);
	CU_ASSERT(dnv_start_decide(&in, &res) == 0);
	CU_ASSERT(res.verdict == DNV_START_OK && res.healthy_mask == 0x1);
	CU_ASSERT(res.given_out_mask == 0x2);
	CU_ASSERT(res.clean);
	/* The same with A unread too: A is healthy, refused. */
	legs[0].slot_unread = true;
	CU_ASSERT(dnv_start_decide(&in, &res) == -EIO);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_SLOT_UNREAD && res.bad_leg == 0);
}

/* The layout checks of an accepted start (dnv_start_layout_check), shared by
 * the start and its dry run. */
static void
test_start_layout_check(void)
{
	struct dnv_start_leg legs[2];
	struct dnv_start_input in;
	struct dnv_start_result res;
	struct dnv_sb S;
	uint64_t blocks[2];
	char msg[256];
	int bad;

	mk_sb(&S, 1, 3, 1, "HH..", 0);
	mk_leg(&legs[0], 0, &S);
	mk_leg(&legs[1], 1, &S);
	mk_input(&in, legs, 2, 2, false);
	CU_ASSERT_FATAL(dnv_start_decide(&in, &res) == 0);

	/* A good layout: data offset 256 blocks, 262144 blocks of data. */
	blocks[0] = blocks[1] = 256 + 262144;
	CU_ASSERT(dnv_start_layout_check(&res, blocks, g_leg_names, 2, &bad, msg,
					 sizeof(msg)) == 0);
	CU_ASSERT(bad == -1 && msg[0] == '\0');

	/* A leg smaller than the layout is named. */
	blocks[1] = 256 + 262144 - 1;
	CU_ASSERT(dnv_start_layout_check(&res, blocks, g_leg_names, 2, &bad, msg,
					 sizeof(msg)) == -EINVAL);
	CU_ASSERT(bad == 1);
	CU_ASSERT(strcmp(msg, "start refused: leg leg1 is smaller than the mirror's layout") == 0);
	blocks[1] = blocks[0];

	/* A leg with no slot. */
	res.leg_slot[0] = -1;
	CU_ASSERT(dnv_start_layout_check(&res, blocks, g_leg_names, 2, &bad, msg,
					 sizeof(msg)) == -EINVAL);
	CU_ASSERT(bad == 0 && strcmp(msg, "start refused: leg leg0 has no slot") == 0);
	res.leg_slot[0] = 0;

	/* A data offset that leaves no room for the saved-map area: 1024
	 * regions need one block per map, so the positions block is block 7. */
	res.S.data_offset_blocks = 7;
	CU_ASSERT(dnv_start_layout_check(&res, blocks, g_leg_names, 2, &bad, msg,
					 sizeof(msg)) == -EINVAL);
	CU_ASSERT(bad == -1);
	CU_ASSERT(strcmp(msg, "start refused: the data offset leaves no room for the saved-map "
			 "area") == 0);
	res.S.data_offset_blocks = 8;
	CU_ASSERT(dnv_start_layout_check(&res, blocks, g_leg_names, 2, &bad, msg,
					 sizeof(msg)) == 0);

	/* A geometry the mirror cannot take. */
	res.S.data_offset_blocks = 256;
	res.S.region_blocks = 0;
	CU_ASSERT(dnv_start_layout_check(&res, blocks, g_leg_names, 2, &bad, msg,
					 sizeof(msg)) == -EINVAL);
	CU_ASSERT(strcmp(msg, "start refused: the superblock's geometry is invalid") == 0);
	res.S.region_blocks = 256;
	res.S.block_size = 512;
	CU_ASSERT(dnv_start_layout_check(&res, blocks, g_leg_names, 2, &bad, msg,
					 sizeof(msg)) == -EINVAL);
}

/* DESIGN 7.2 step 3a: the floor of the group's last forced start. */
static void
test_start_min_term(void)
{
	struct dnv_start_leg legs[3];
	struct dnv_start_input in;
	struct dnv_start_result res;
	struct dnv_sb S;

	/* Two legs whose newest superblock is of term 7. */
	mk_sb(&S, 7, 12, 1, "HH..", 0);
	mk_leg(&legs[0], 0, &S);
	mk_leg(&legs[1], 1, &S);
	mk_input(&in, legs, 2, 10, false);
	in.min_term = 9;
	CU_ASSERT(dnv_start_decide(&in, &res) == -ERANGE);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_FLOOR && res.bad_leg == -1);
	CU_ASSERT(res.s_leg == 0 && res.S.term == 7);

	in.min_term = 7;
	CU_ASSERT(dnv_start_decide(&in, &res) == 0);
	in.min_term = 0;
	CU_ASSERT(dnv_start_decide(&in, &res) == 0);

	/* A forced start ignores the floor. */
	mk_input(&in, legs, 2, 10, true);
	in.min_term = 9;
	CU_ASSERT(dnv_start_decide(&in, &res) == 0);
	CU_ASSERT(res.verdict == DNV_START_OK);

	/* A leg the array removed is named first. */
	mk_sb(&S, 7, 12, 1, "HHR.", 0);
	mk_leg(&legs[0], 0, &S);
	mk_leg(&legs[1], 1, &S);
	mk_leg(&legs[2], 2, &S);
	mk_input(&in, legs, 3, 10, false);
	in.min_term = 9;
	CU_ASSERT(dnv_start_decide(&in, &res) == -ENOENT);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_REMOVED && res.bad_leg == 2);

	/* The floor comes before "healthy legs missing". */
	mk_input(&in, legs, 1, 10, false);
	in.min_term = 9;
	CU_ASSERT(dnv_start_decide(&in, &res) == -ERANGE);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_FLOOR);
	in.min_term = 0;
	CU_ASSERT(dnv_start_decide(&in, &res) == -EAGAIN);
	CU_ASSERT(res.verdict == DNV_START_REFUSE_MISSING);
}

/* ------------------------------------------------------------------ */
/* Saved-map area                                                      */
/* ------------------------------------------------------------------ */

#define T_REGIONS	(32256u * 2 + 100)	/* three blocks per map, last one partial */
#define T_WORDS		((T_REGIONS + 63) / 64)

static void
mk_key(struct dnv_map_key *key)
{
	key->term = 12;
	mk_uuid(&key->instance, 'I', 12);
	key->generation = 345;
}

static void
fill_pattern(uint64_t *words, size_t nwords, uint64_t seed)
{
	size_t i;

	for (i = 0; i < nwords; i++) {
		seed = seed * 6364136223846793005ULL + 1442695040888963407ULL;
		words[i] = seed ^ (seed >> 29);
	}
}

static void
test_map_block_roundtrip(void)
{
	static uint64_t src[T_WORDS], dst[T_WORDS], exp[T_WORDS];
	uint8_t buf[4096];
	struct dnv_map_key key;
	uint64_t i, blocks;
	uint32_t b;

	mk_key(&key);
	blocks = dnv_map_blocks_per_map(T_REGIONS);
	CU_ASSERT(blocks == 3);

	/* Tail bits past the last region are set in src: they must not be
	 * written. */
	fill_pattern(src, T_WORDS, 1);
	memcpy(exp, src, sizeof(exp));
	exp[T_WORDS - 1] &= (1ULL << (T_REGIONS % 64)) - 1;

	memset(dst, 0, sizeof(dst));
	for (b = 0; b < blocks; b++) {
		dnv_map_encode_block(&key, 2, b, T_REGIONS, src, buf);
		CU_ASSERT(memcmp(buf, "DNVMIRMP", 8) == 0);
		CU_ASSERT(rd_le(buf + 8, 8) == 12);
		CU_ASSERT(memcmp(buf + 16, key.instance.u.raw, 16) == 0);
		CU_ASSERT(rd_le(buf + 32, 8) == 345);
		CU_ASSERT(rd_le(buf + 40, 2) == 2);
		CU_ASSERT(rd_le(buf + 44, 4) == b);
		CU_ASSERT(rd_le(buf + 48, 4) == (b < 2 ? 32256 : 100));
		CU_ASSERT(rd_le(buf + 52, 4) == ref_crc(buf, 52));
		CU_ASSERT(all_zero(buf + 42, 2) && all_zero(buf + 56, 8));
		/* Bit j of byte k = region b * 32256 + 8k + j. */
		CU_ASSERT(((buf[64 + 5] >> 3) & 1) ==
			  ((src[(b * 32256 + 43) / 64] >> ((b * 32256 + 43) % 64)) & 1));
		CU_ASSERT(dnv_map_decode_block(&key, 2, b, T_REGIONS, buf, dst) == 0);
	}
	CU_ASSERT(memcmp(dst, exp, sizeof(dst)) == 0);
	/* The last block's bytes past region 100 are zero. */
	dnv_map_encode_block(&key, 2, 2, T_REGIONS, src, buf);
	CU_ASSERT((buf[64 + 12] & 0xF0) == 0);
	CU_ASSERT(all_zero(buf + 64 + 13, 4032 - 13));

	/* Decode sets bits and clears nothing outside (or inside) its range. */
	for (i = 0; i < T_WORDS; i++) {
		dst[i] = 0;
	}
	dst[0] = 0x8000000000000001ULL;		/* in block 0's range */
	dst[504] = 0x2;				/* first word of block 1 */
	memset(src, 0, sizeof(src));
	dnv_map_encode_block(&key, 0, 1, T_REGIONS, src, buf);	/* an all-zero block 1 */
	CU_ASSERT(dnv_map_decode_block(&key, 0, 1, T_REGIONS, buf, dst) == 0);
	CU_ASSERT(dst[0] == 0x8000000000000001ULL && dst[504] == 0x2);
	src[600] = 0x10;
	dnv_map_encode_block(&key, 0, 1, T_REGIONS, src, buf);
	CU_ASSERT(dnv_map_decode_block(&key, 0, 1, T_REGIONS, buf, dst) == 0);
	CU_ASSERT(dst[600] == 0x10 && dst[504] == 0x2 && dst[0] == 0x8000000000000001ULL);

	/* NULL bitmap encodes all zeros; a full single-block map. */
	dnv_map_encode_block(&key, 4, 0, 10, NULL, buf);
	CU_ASSERT(all_zero(buf + 64, 4032));
	CU_ASSERT(rd_le(buf + 48, 4) == 10);
	memset(dst, 0, sizeof(dst));
	CU_ASSERT(dnv_map_decode_block(&key, 4, 0, 10, buf, dst) == 0);
	CU_ASSERT(dst[0] == 0);

	/* A map of exactly one full block. */
	fill_pattern(src, T_WORDS, 7);
	memset(dst, 0, sizeof(dst));
	dnv_map_encode_block(&key, 3, 0, 32256, src, buf);
	CU_ASSERT(rd_le(buf + 48, 4) == 32256);
	CU_ASSERT(dnv_map_decode_block(&key, 3, 0, 32256, buf, dst) == 0);
	CU_ASSERT(memcmp(dst, src, 504 * 8) == 0);
	CU_ASSERT(dst[504] == 0);
}

static void
test_map_block_rejects(void)
{
	static uint64_t src[T_WORDS], dst[T_WORDS];
	uint8_t good[4096], buf[4096];
	struct dnv_map_key key, k2;

	mk_key(&key);
	fill_pattern(src, T_WORDS, 3);
	dnv_map_encode_block(&key, 1, 2, T_REGIONS, src, good);
	CU_ASSERT(dnv_map_decode_block(&key, 1, 2, T_REGIONS, good, dst) == 0);

	/* Wrong key: term, instance, generation. */
	k2 = key;
	k2.term++;
	CU_ASSERT(dnv_map_decode_block(&k2, 1, 2, T_REGIONS, good, dst) == -EINVAL);
	k2 = key;
	mk_uuid(&k2.instance, 'I', 13);
	CU_ASSERT(dnv_map_decode_block(&k2, 1, 2, T_REGIONS, good, dst) == -EINVAL);
	k2 = key;
	k2.generation--;
	CU_ASSERT(dnv_map_decode_block(&k2, 1, 2, T_REGIONS, good, dst) == -EINVAL);
	/* Wrong map number. */
	CU_ASSERT(dnv_map_decode_block(&key, 0, 2, T_REGIONS, good, dst) == -EINVAL);
	CU_ASSERT(dnv_map_decode_block(&key, 4, 2, T_REGIONS, good, dst) == -EINVAL);
	CU_ASSERT(dnv_map_decode_block(&key, 5, 2, T_REGIONS, good, dst) == -EINVAL);
	CU_ASSERT(dnv_map_decode_block(&key, DNV_MAP_POSITIONS_ID, 2, T_REGIONS, good,
				       dst) == -EINVAL);
	/* Wrong block number (within and past the map). */
	CU_ASSERT(dnv_map_decode_block(&key, 1, 1, T_REGIONS, good, dst) == -EINVAL);
	CU_ASSERT(dnv_map_decode_block(&key, 1, 3, T_REGIONS, good, dst) == -EINVAL);
	/* Wrong region count (the last block covers a different number). */
	CU_ASSERT(dnv_map_decode_block(&key, 1, 2, T_REGIONS + 1, good, dst) == -EINVAL);
	CU_ASSERT(dnv_map_decode_block(&key, 1, 2, T_REGIONS - 1, good, dst) == -EINVAL);
	CU_ASSERT(dnv_map_decode_block(&key, 1, 2, 32256 * 3, good, dst) == -EINVAL);
	/* Bad CRC: a bitmap bit, a header byte, the CRC itself. */
	memcpy(buf, good, sizeof(buf));
	buf[64 + 3] ^= 0x01;
	CU_ASSERT(dnv_map_decode_block(&key, 1, 2, T_REGIONS, buf, dst) == -EINVAL);
	memcpy(buf, good, sizeof(buf));
	buf[57] ^= 0x01;
	CU_ASSERT(dnv_map_decode_block(&key, 1, 2, T_REGIONS, buf, dst) == -EINVAL);
	memcpy(buf, good, sizeof(buf));
	buf[53] ^= 0x01;
	CU_ASSERT(dnv_map_decode_block(&key, 1, 2, T_REGIONS, buf, dst) == -EINVAL);
	/* Bad magic with a right CRC. */
	memcpy(buf, good, sizeof(buf));
	memcpy(buf, "DNVMIRSB", 8);
	fix_crc(buf, 52);
	CU_ASSERT(dnv_map_decode_block(&key, 1, 2, T_REGIONS, buf, dst) == -EINVAL);
	/* A bit past the last region, with a right CRC. */
	memcpy(buf, good, sizeof(buf));
	buf[64 + 12] |= 0x80;	/* region 2*32256 + 103 */
	fix_crc(buf, 52);
	CU_ASSERT(dnv_map_decode_block(&key, 1, 2, T_REGIONS, buf, dst) == -EINVAL);
	/* A rejected block changes nothing. */
	memset(dst, 0, sizeof(dst));
	memcpy(buf, good, sizeof(buf));
	buf[64] ^= 0xFF;
	CU_ASSERT(dnv_map_decode_block(&key, 1, 2, T_REGIONS, buf, dst) == -EINVAL);
	CU_ASSERT(all_zero((const uint8_t *)dst, sizeof(dst)));
	/* A positions block is no map block. */
	{
		struct dnv_map_positions pos = {};

		dnv_map_encode_positions(&key, &pos, buf);
		CU_ASSERT(dnv_map_decode_block(&key, 0, 0, T_REGIONS, buf, dst) == -EINVAL);
	}
}

static void
test_map_positions(void)
{
	struct dnv_map_key key, k2;
	struct dnv_map_positions pos, out;
	uint8_t buf[4096], bad[4096];
	static uint64_t words[T_WORDS];
	int i;

	mk_key(&key);
	memset(&pos, 0, sizeof(pos));
	pos.fill_pos[0] = 0x0102030405060708ULL;
	pos.fill_pos[1] = 7;
	pos.fill_pos[2] = 0;
	pos.fill_pos[3] = UINT64_MAX;
	pos.fill_mode[0] = 1;
	pos.fill_mode[1] = 2;
	pos.fill_mode[2] = 0;
	pos.fill_mode[3] = 3;
	pos.resync_active = 1;
	pos.resync_source = 2;
	pos.resync_pos = 0x1122334455667788ULL;
	pos.maps_present = 0x13;

	dnv_map_encode_positions(&key, &pos, buf);
	/* Layout of the positions block. */
	CU_ASSERT(memcmp(buf, "DNVMIRMP", 8) == 0);
	CU_ASSERT(rd_le(buf + 40, 2) == 0xFFFF);
	CU_ASSERT(rd_le(buf + 44, 4) == 0);
	CU_ASSERT(rd_le(buf + 48, 4) == 0);
	CU_ASSERT(rd_le(buf + 52, 4) == ref_crc(buf, 52));
	for (i = 0; i < 4; i++) {
		CU_ASSERT(rd_le(buf + 64 + 8 * i, 8) == pos.fill_pos[i]);
		CU_ASSERT(buf[96 + i] == pos.fill_mode[i]);
	}
	CU_ASSERT(buf[100] == 1 && buf[101] == 2 && buf[102] == 0 && buf[103] == 0);
	CU_ASSERT(rd_le(buf + 104, 8) == pos.resync_pos);
	CU_ASSERT(buf[112] == 0x13);
	CU_ASSERT(all_zero(buf + 113, 4096 - 113));

	memset(&out, 0x77, sizeof(out));
	CU_ASSERT(dnv_map_decode_positions(&key, buf, &out) == 0);
	for (i = 0; i < 4; i++) {
		CU_ASSERT(out.fill_pos[i] == pos.fill_pos[i]);
		CU_ASSERT(out.fill_mode[i] == pos.fill_mode[i]);
	}
	CU_ASSERT(out.resync_active == 1 && out.resync_source == 2);
	CU_ASSERT(out.resync_pos == pos.resync_pos);
	CU_ASSERT(out.maps_present == 0x13);

	/* No resync: source 255. */
	pos.resync_active = 0;
	pos.resync_source = DNV_MIRROR_NO_SOURCE;
	dnv_map_encode_positions(&key, &pos, buf);
	CU_ASSERT(dnv_map_decode_positions(&key, buf, &out) == 0);
	CU_ASSERT(out.resync_source == DNV_MIRROR_NO_SOURCE && out.resync_active == 0);

	/* Wrong key. */
	k2 = key;
	k2.term--;
	CU_ASSERT(dnv_map_decode_positions(&k2, buf, &out) == -EINVAL);
	k2 = key;
	mk_uuid(&k2.instance, 'I', 1);
	CU_ASSERT(dnv_map_decode_positions(&k2, buf, &out) == -EINVAL);
	k2 = key;
	k2.generation++;
	CU_ASSERT(dnv_map_decode_positions(&k2, buf, &out) == -EINVAL);
	/* Bad CRC. */
	memcpy(bad, buf, sizeof(bad));
	bad[70] ^= 0x40;
	CU_ASSERT(dnv_map_decode_positions(&key, bad, &out) == -EINVAL);
	/* Not the positions block (map number, block number). */
	memcpy(bad, buf, sizeof(bad));
	bad[40] = 0x04;
	bad[41] = 0x00;
	fix_crc(bad, 52);
	CU_ASSERT(dnv_map_decode_positions(&key, bad, &out) == -EINVAL);
	memcpy(bad, buf, sizeof(bad));
	bad[44] = 1;
	fix_crc(bad, 52);
	CU_ASSERT(dnv_map_decode_positions(&key, bad, &out) == -EINVAL);
	/* A map block is no positions block. */
	memset(words, 0, sizeof(words));
	dnv_map_encode_block(&key, 0, 0, T_REGIONS, words, bad);
	CU_ASSERT(dnv_map_decode_positions(&key, bad, &out) == -EINVAL);
	/* Values never written, with a right CRC. */
	memcpy(bad, buf, sizeof(bad));
	bad[97] = 4;		/* fill mode */
	fix_crc(bad, 52);
	CU_ASSERT(dnv_map_decode_positions(&key, bad, &out) == -EINVAL);
	memcpy(bad, buf, sizeof(bad));
	bad[100] = 2;		/* resync active */
	fix_crc(bad, 52);
	CU_ASSERT(dnv_map_decode_positions(&key, bad, &out) == -EINVAL);
	memcpy(bad, buf, sizeof(bad));
	bad[101] = 4;		/* resync source */
	fix_crc(bad, 52);
	CU_ASSERT(dnv_map_decode_positions(&key, bad, &out) == -EINVAL);
	memcpy(bad, buf, sizeof(bad));
	bad[112] = 0x20;	/* map 5 */
	fix_crc(bad, 52);
	CU_ASSERT(dnv_map_decode_positions(&key, bad, &out) == -EINVAL);
}

static void
test_map_key_from_sb(void)
{
	struct dnv_sb sb;
	struct dnv_map_key key;

	fill_all_fields(&sb);
	dnv_map_key_from_sb(&sb, &key);
	CU_ASSERT(key.term == sb.term);
	CU_ASSERT(key.generation == sb.generation);
	CU_ASSERT(uuid_eq(&key.instance, &sb.instance));
}

/* A whole saved-map area for a mirror, as stop writes and start reads it:
 * block positions per the header comment. */
static void
test_map_area_roundtrip(void)
{
	const uint64_t n = 70000;	/* 3 blocks per map */
	const uint64_t nwords = (n + 63) / 64;
	uint64_t bpm = dnv_map_blocks_per_map(n);
	uint64_t area = dnv_map_area_blocks(n);
	uint64_t *maps[DNV_MIRROR_MAP_COUNT], *back;
	uint8_t *buf;
	struct dnv_map_key key;
	struct dnv_map_positions pos = {}, pout;
	uint32_t b;
	int m;

	CU_ASSERT(bpm == 3 && area == 16);
	buf = calloc(area, 4096);
	back = calloc(nwords, sizeof(uint64_t));
	CU_ASSERT_FATAL(buf != NULL && back != NULL);
	mk_key(&key);
	for (m = 0; m < DNV_MIRROR_MAP_COUNT; m++) {
		maps[m] = calloc(nwords, sizeof(uint64_t));
		CU_ASSERT_FATAL(maps[m] != NULL);
		fill_pattern(maps[m], nwords, (uint64_t)m + 100);
		maps[m][nwords - 1] &= (1ULL << (n % 64)) - 1;
		for (b = 0; b < bpm; b++) {
			dnv_map_encode_block(&key, (uint16_t)m, b, n, maps[m],
					     buf + (m * bpm + b) * 4096);
		}
	}
	pos.maps_present = 0x1f;
	dnv_map_encode_positions(&key, &pos, buf + 5 * bpm * 4096);

	for (m = 0; m < DNV_MIRROR_MAP_COUNT; m++) {
		memset(back, 0, nwords * sizeof(uint64_t));
		for (b = 0; b < bpm; b++) {
			CU_ASSERT(dnv_map_decode_block(&key, (uint16_t)m, b, n,
						       buf + (m * bpm + b) * 4096, back) == 0);
		}
		CU_ASSERT(memcmp(back, maps[m], nwords * sizeof(uint64_t)) == 0);
		free(maps[m]);
	}
	CU_ASSERT(dnv_map_decode_positions(&key, buf + 5 * bpm * 4096, &pout) == 0);
	CU_ASSERT(pout.maps_present == 0x1f);
	/* A block read from the wrong place is refused. */
	CU_ASSERT(dnv_map_decode_block(&key, 1, 0, n, buf, back) == -EINVAL);
	CU_ASSERT(dnv_map_decode_block(&key, 0, 1, n, buf, back) == -EINVAL);
	free(back);
	free(buf);
}

/* ------------------------------------------------------------------ */
/* The answer of dnv_mirror_read_superblock (dnv_mirror_sbjson.c)      */
/* ------------------------------------------------------------------ */

/* The reason of every refusal of dnv_sb_check, and the member names. */
static void
test_sb_check_reasons(void)
{
	struct dnv_sb sb, out, plain;
	uint8_t buf[4096];
	char why[96], want[96];

	fill_all_fields(&sb);
	dnv_sb_encode(&sb, buf);
	memset(why, 'x', sizeof(why));
	CU_ASSERT(dnv_sb_check(buf, &out, why, sizeof(why)) == 0);
	CU_ASSERT(strcmp(why, "") == 0);
	CU_ASSERT(dnv_sb_decode(buf, &plain) == 0);
	CU_ASSERT(sb_equal_all(&out, &plain) && sb_equal_all(&out, &sb));
	/* No reason buffer at all. */
	CU_ASSERT(dnv_sb_check(buf, &out, NULL, 0) == 0);

	/* A zeroed slot (never written). */
	memset(buf, 0, sizeof(buf));
	CU_ASSERT(dnv_sb_check(buf, &out, why, sizeof(why)) == -EINVAL);
	CU_ASSERT(strcmp(why, "no magic") == 0);

	/* Another magic, CRC right. */
	dnv_sb_encode(&sb, buf);
	memcpy(buf, "DNVMIRMP", 8);
	fix_crc(buf, 12);
	CU_ASSERT(dnv_sb_check(buf, &out, why, sizeof(why)) == -EINVAL);
	CU_ASSERT(strcmp(why, "bad magic") == 0);

	/* A changed byte: both CRCs named. */
	dnv_sb_encode(&sb, buf);
	buf[200] ^= 0x10;
	snprintf(want, sizeof(want), "bad CRC (stored 0x%08x, computed 0x%08x)",
		 (uint32_t)rd_le(buf + 12, 4), ref_crc(buf, 12));
	CU_ASSERT(dnv_sb_check(buf, &out, why, sizeof(why)) == -EINVAL);
	CU_ASSERT(strcmp(why, want) == 0);
	/* A short reason buffer is cut, never overrun. */
	memset(why, 'x', sizeof(why));
	CU_ASSERT(dnv_sb_check(buf, &out, why, 8) == -EINVAL);
	CU_ASSERT(strcmp(why, "bad CRC") == 0 && why[8] == 'x');

	/* A larger major version: the -ENOTSUP case. */
	sb.major = 2;
	dnv_sb_encode(&sb, buf);
	CU_ASSERT(dnv_sb_check(buf, &out, why, sizeof(why)) == -ENOTSUP);
	CU_ASSERT(strcmp(why, "major version 2 > 1") == 0);
	sb.major = 0;
	dnv_sb_encode(&sb, buf);
	CU_ASSERT(dnv_sb_check(buf, &out, why, sizeof(why)) == -EINVAL);
	CU_ASSERT(strcmp(why, "major version 0") == 0);

	CU_ASSERT(strcmp(dnv_sb_member_state_str(DNV_SB_MEMBER_EMPTY), "empty") == 0);
	CU_ASSERT(strcmp(dnv_sb_member_state_str(DNV_SB_MEMBER_HEALTHY), "healthy") == 0);
	CU_ASSERT(strcmp(dnv_sb_member_state_str(DNV_SB_MEMBER_OUT), "out") == 0);
	CU_ASSERT(strcmp(dnv_sb_member_state_str(DNV_SB_MEMBER_REMOVED), "removed") == 0);
	CU_ASSERT(strcmp(dnv_sb_member_state_str(4), "unknown") == 0);
	CU_ASSERT(strcmp(dnv_sb_member_state_str(0xFF), "unknown") == 0);
}

/* The answer written into a string. */
struct ut_answer {
	char	text[16384];
	size_t	len;
};

static int
ut_answer_write(void *cb_ctx, const void *data, size_t size)
{
	struct ut_answer *a = cb_ctx;

	if (a->len + size >= sizeof(a->text)) {
		return -1;
	}
	memcpy(a->text + a->len, data, size);
	a->len += size;
	a->text[a->len] = '\0';
	return 0;
}

static void
ut_answer_of_mask(struct ut_answer *a, const char *bdev, const uint8_t *buf8k,
		  uint8_t unread_mask)
{
	struct spdk_json_write_ctx *w;

	memset(a, 0, sizeof(*a));
	w = spdk_json_write_begin(ut_answer_write, a, 0);
	CU_ASSERT_FATAL(w != NULL);
	dnv_sb_write_answer(w, bdev, buf8k, unread_mask);
	CU_ASSERT(spdk_json_write_end(w) == 0);
}

static void
ut_answer_of(struct ut_answer *a, const char *bdev, const uint8_t *buf8k)
{
	ut_answer_of_mask(a, bdev, buf8k, 0);
}

/* The text is one JSON value and nothing else. */
static bool
ut_answer_parses(const struct ut_answer *a)
{
	static struct spdk_json_val vals[1024];
	static char copy[sizeof(((struct ut_answer *)0)->text)];
	void *end = NULL;
	ssize_t n;

	memcpy(copy, a->text, a->len + 1);
	n = spdk_json_parse(copy, a->len, vals, SPDK_COUNTOF(vals), &end, 0);
	return n > 0 && end == copy + a->len && vals[0].type == SPDK_JSON_VAL_OBJECT_BEGIN;
}

static const char *
ut_uuid_str(const struct spdk_uuid *u, char *s)
{
	spdk_uuid_fmt_lower(s, SPDK_UUID_STRING_LEN, u);
	return s;
}

/* A valid slot A and a zeroed slot B: the whole answer, field by field. */
static void
test_sb_answer_valid(void)
{
	static struct ut_answer a;
	static char want[16384];
	char au[SPDK_UUID_STRING_LEN], lu[SPDK_UUID_STRING_LEN], iu[SPDK_UUID_STRING_LEN];
	char m0[SPDK_UUID_STRING_LEN], m1[SPDK_UUID_STRING_LEN], m2[SPDK_UUID_STRING_LEN];
	uint8_t buf[8192];
	struct dnv_sb sb;

	/* Generation 2 (slot A) of term 7, written on the leg of slot 1, which
	 * is out; a forced start in the lineage, an orderly stop with maps. */
	mk_sb(&sb, 7, 2, 1, "HOR.", ORD | DNV_SB_FLAG_FORCED);
	sb.leg_uuid = sb.members[1].uuid;
	sb.resync_source = 0;
	sb.forced.term = 6;
	sb.forced.generation = 3;
	sb.forced.left_out_mask = 0x4;
	sb.saved.term = 7;
	sb.saved.instance = sb.instance;
	sb.saved.generation = 2;
	sb.saved.maps_present = 0x3;
	memset(buf, 0, sizeof(buf));
	put_slot(buf, &sb);
	CU_ASSERT(dnv_sb_slot_of_gen(sb.generation) == 0);

	ut_answer_of(&a, "leg0", buf);
	CU_ASSERT(ut_answer_parses(&a));
	snprintf(want, sizeof(want),
		 "{\"bdev\":\"leg0\",\"slots\":["
		 "{\"slot\":0,\"valid\":true,\"major\":1,\"minor\":0,"
		 "\"array_uuid\":\"%s\",\"leg_uuid\":\"%s\",\"own_slot\":1,\"own_state\":\"out\","
		 "\"term\":7,\"instance\":\"%s\",\"generation\":2,"
		 "\"flags\":7,\"orderly_stop\":true,\"saved_maps\":true,\"forced\":true,"
		 "\"block_size\":4096,\"region_blocks\":256,\"data_offset_blocks\":256,"
		 "\"data_blocks\":262144,\"map_area_bytes\":24576,\"resync_source\":0,"
		 "\"members\":[{\"slot\":0,\"uuid\":\"%s\",\"state\":\"healthy\"},"
		 "{\"slot\":1,\"uuid\":\"%s\",\"state\":\"out\"},"
		 "{\"slot\":2,\"uuid\":\"%s\",\"state\":\"removed\"},"
		 "{\"slot\":3,\"uuid\":null,\"state\":\"empty\"}],"
		 "\"forced_start\":{\"term\":6,\"generation\":3,\"left_out_mask\":4},"
		 "\"saved\":{\"term\":7,\"instance\":\"%s\",\"generation\":2,\"maps_present\":3},"
		 "\"unread\":false},"
		 "{\"slot\":1,\"valid\":false,\"reason\":\"no magic\",\"unsupported\":false,"
		 "\"unread\":false}]}",
		 ut_uuid_str(&sb.array_uuid, au), ut_uuid_str(&sb.leg_uuid, lu),
		 ut_uuid_str(&sb.instance, iu), ut_uuid_str(&sb.members[0].uuid, m0),
		 ut_uuid_str(&sb.members[1].uuid, m1), ut_uuid_str(&sb.members[2].uuid, m2),
		 iu);
	CU_ASSERT(strcmp(a.text, want) == 0);
	if (strcmp(a.text, want) != 0) {
		printf("\n  got:  %s\n  want: %s\n", a.text, want);
	}

	/* The same superblock in slot B (generation 3): slot order stays A, B. */
	sb.generation = 3;
	memset(buf, 0, sizeof(buf));
	put_slot(buf, &sb);
	ut_answer_of(&a, "leg0", buf);
	CU_ASSERT(ut_answer_parses(&a));
	CU_ASSERT(strstr(a.text, "{\"bdev\":\"leg0\",\"slots\":[{\"slot\":0,\"valid\":false,"
			 "\"reason\":\"no magic\",\"unsupported\":false,\"unread\":false},"
			 "{\"slot\":1,\"valid\":true,") == a.text);
	CU_ASSERT(strstr(a.text, "\"generation\":3,") != NULL);

	/* A leg its own table does not name (another array's copy, or a
	 * removed leg's slot shown empty), no resync source, no forced start,
	 * a member state this version does not know. */
	mk_sb(&sb, 4, 1, 2, "H...", 0);
	mk_uuid(&sb.leg_uuid, 'L', 9);
	sb.members[2].state = 9;
	memset(buf, 0, sizeof(buf));
	put_slot(buf, &sb);
	ut_answer_of(&a, "nvme3n1", buf);
	CU_ASSERT(ut_answer_parses(&a));
	CU_ASSERT(strstr(a.text, "{\"bdev\":\"nvme3n1\",\"slots\":[") == a.text);
	CU_ASSERT(strstr(a.text, "\"own_slot\":null,\"own_state\":null,") != NULL);
	CU_ASSERT(strstr(a.text, "\"flags\":0,\"orderly_stop\":false,\"saved_maps\":false,"
			 "\"forced\":false,") != NULL);
	CU_ASSERT(strstr(a.text, "\"resync_source\":null,") != NULL);
	CU_ASSERT(strstr(a.text, "{\"slot\":2,\"uuid\":null,\"state\":\"unknown\"}") != NULL);
	CU_ASSERT(strstr(a.text, "\"forced_start\":{\"term\":0,\"generation\":0,"
			 "\"left_out_mask\":0}") != NULL);
	CU_ASSERT(strstr(a.text, "{\"slot\":0,\"valid\":false,\"reason\":\"no magic\","
			 "\"unsupported\":false,\"unread\":false}") != NULL);
}

/* Slots that do not decode: each with its reason; both always answered. */
static void
test_sb_answer_invalid(void)
{
	static struct ut_answer a;
	static char want[1024];
	uint8_t buf[8192];
	struct dnv_sb sb;

	/* Slot A with a changed byte, slot B of a larger major version. */
	mk_sb(&sb, 5, 2, 1, "HH..", 0);
	memset(buf, 0, sizeof(buf));
	put_slot(buf, &sb);
	buf[300] ^= 0x01;
	sb.generation = 3;
	sb.major = 2;
	put_slot(buf, &sb);
	ut_answer_of(&a, "EE_M1", buf);
	CU_ASSERT(ut_answer_parses(&a));
	snprintf(want, sizeof(want),
		 "{\"bdev\":\"EE_M1\",\"slots\":["
		 "{\"slot\":0,\"valid\":false,"
		 "\"reason\":\"bad CRC (stored 0x%08x, computed 0x%08x)\",\"unsupported\":false,"
		 "\"unread\":false},"
		 "{\"slot\":1,\"valid\":false,\"reason\":\"major version 2 > 1\","
		 "\"unsupported\":true,\"unread\":false}]}",
		 (uint32_t)rd_le(buf + 12, 4), ref_crc(buf, 12));
	CU_ASSERT(strcmp(a.text, want) == 0);
	if (strcmp(a.text, want) != 0) {
		printf("\n  got:  %s\n  want: %s\n", a.text, want);
	}

	/* Another magic in slot A, major version 0 in slot B. */
	sb.major = 1;
	sb.generation = 2;
	put_slot(buf, &sb);
	memcpy(buf, "DNVMIRMP", 8);
	fix_crc(buf, 12);
	sb.generation = 3;
	sb.major = 0;
	put_slot(buf, &sb);
	ut_answer_of(&a, "EE_M1", buf);
	CU_ASSERT(ut_answer_parses(&a));
	CU_ASSERT(strcmp(a.text, "{\"bdev\":\"EE_M1\",\"slots\":["
			 "{\"slot\":0,\"valid\":false,\"reason\":\"bad magic\","
			 "\"unsupported\":false,\"unread\":false},"
			 "{\"slot\":1,\"valid\":false,\"reason\":\"major version 0\","
			 "\"unsupported\":false,\"unread\":false}]}") == 0);

	/* A bdev name is written as a JSON string, escaped. */
	memset(buf, 0, sizeof(buf));
	ut_answer_of(&a, "a\"b", buf);
	CU_ASSERT(ut_answer_parses(&a));
	CU_ASSERT(strstr(a.text, "{\"bdev\":\"a\\\"b\",") == a.text);
}

/* DESIGN 13: a slot whose read failed is answered as unread; every other
 * slot says "unread": false. */
static void
test_sb_answer_unread(void)
{
	static struct ut_answer a;
	uint8_t buf[8192];
	struct dnv_sb sb;
	const char *unread0 = "{\"slot\":0,\"valid\":false,\"reason\":\"read error\","
			      "\"unsupported\":false,\"unread\":true}";
	const char *unread1 = "{\"slot\":1,\"valid\":false,\"reason\":\"read error\","
			      "\"unsupported\":false,\"unread\":true}";

	/* Valid superblocks in both slots. */
	mk_sb(&sb, 3, 4, 1, "HH..", 0);
	memset(buf, 0, sizeof(buf));
	put_slot(buf, &sb);
	sb.generation = 5;
	put_slot(buf, &sb);

	/* Slot A unread: its bytes are not decoded; slot B is. */
	ut_answer_of_mask(&a, "leg0", buf, 0x1);
	CU_ASSERT(ut_answer_parses(&a));
	CU_ASSERT(strstr(a.text, unread0) != NULL);
	CU_ASSERT(strstr(a.text, "{\"slot\":1,\"valid\":true,") != NULL);
	CU_ASSERT(strstr(a.text, "\"generation\":5,") != NULL);
	CU_ASSERT(strstr(a.text, "\"generation\":4,") == NULL);
	CU_ASSERT(strstr(a.text, "\"unread\":false}]}") != NULL);

	/* Slot B unread. */
	ut_answer_of_mask(&a, "leg0", buf, 0x2);
	CU_ASSERT(ut_answer_parses(&a));
	CU_ASSERT(strstr(a.text, "{\"bdev\":\"leg0\",\"slots\":[{\"slot\":0,\"valid\":true,") ==
		  a.text);
	CU_ASSERT(strstr(a.text, "\"unread\":false},") != NULL);
	CU_ASSERT(strstr(a.text, unread1) != NULL);

	/* Both unread (the call itself answers -EIO then; the writer still
	 * writes both). */
	ut_answer_of_mask(&a, "leg0", buf, 0x3);
	CU_ASSERT(ut_answer_parses(&a));
	CU_ASSERT(strstr(a.text, unread0) != NULL && strstr(a.text, unread1) != NULL);

	/* None unread: both valid, each with "unread": false. */
	ut_answer_of_mask(&a, "leg0", buf, 0);
	CU_ASSERT(strstr(a.text, "\"unread\":true") == NULL);
	CU_ASSERT(strstr(a.text, "\"unread\":false},{\"slot\":1,") != NULL);
	CU_ASSERT(strstr(a.text, "\"unread\":false}]}") != NULL);
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int failures;

	if (CU_initialize_registry() != CUE_SUCCESS) {
		return CU_get_error();
	}
	suite = CU_add_suite("dnv_mirror_format", NULL, NULL);
	if (suite == NULL) {
		CU_cleanup_registry();
		return CU_get_error();
	}
	CU_ADD_TEST(suite, test_crc_convention);
	CU_ADD_TEST(suite, test_sb_roundtrip);
	CU_ADD_TEST(suite, test_sb_byte_layout);
	CU_ADD_TEST(suite, test_sb_crc_corruption);
	CU_ADD_TEST(suite, test_sb_magic_and_versions);
	CU_ADD_TEST(suite, test_sb_slot_of_gen);
	CU_ADD_TEST(suite, test_sb_pick);
	CU_ADD_TEST(suite, test_sb_pick_slots);
	CU_ADD_TEST(suite, test_sb_key_order);
	CU_ADD_TEST(suite, test_sb_masks_and_slots);
	CU_ADD_TEST(suite, test_sb_same);
	CU_ADD_TEST(suite, test_map_area_blocks);
	CU_ADD_TEST(suite, test_layout_design_examples);
	CU_ADD_TEST(suite, test_layout_edges);
	CU_ADD_TEST(suite, test_create_zero_blocks);
	CU_ADD_TEST(suite, test_start_table);
	CU_ADD_TEST(suite, test_start_sb_fields);
	CU_ADD_TEST(suite, test_forced_fresh_term_outranks);
	CU_ADD_TEST(suite, test_verdict_str);
	CU_ADD_TEST(suite, test_start_expected_uuid);
	CU_ADD_TEST(suite, test_start_slot_unread);
	CU_ADD_TEST(suite, test_start_layout_check);
	CU_ADD_TEST(suite, test_start_min_term);
	CU_ADD_TEST(suite, test_map_block_roundtrip);
	CU_ADD_TEST(suite, test_map_block_rejects);
	CU_ADD_TEST(suite, test_map_positions);
	CU_ADD_TEST(suite, test_map_key_from_sb);
	CU_ADD_TEST(suite, test_map_area_roundtrip);
	CU_ADD_TEST(suite, test_sb_check_reasons);
	CU_ADD_TEST(suite, test_sb_answer_valid);
	CU_ADD_TEST(suite, test_sb_answer_invalid);
	CU_ADD_TEST(suite, test_sb_answer_unread);

	CU_basic_set_mode(CU_BRM_VERBOSE);
	CU_basic_run_tests();
	failures = CU_get_number_of_failures();
	CU_cleanup_registry();
	return (int)failures;
}
