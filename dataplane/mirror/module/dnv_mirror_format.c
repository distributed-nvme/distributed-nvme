/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_mirror on-disk format and the pure decisions built on it: superblock
 * encode/decode (DESIGN 3.2), slot choice, key order, the layout
 * (DESIGN 3.1, 3.4, 7.1), the start rule (DESIGN 7.2 steps 2-6, 7.4,
 * DESIGN_ISSUES.md 2 and 3) and the saved-map area (DESIGN 3.4).
 *
 * Pure code: no IO, no threads, no allocation. The only SPDK calls are
 * spdk_crc32c_update() and the spdk_uuid helpers.
 *
 * Byte order: every multi-byte field is little-endian and packed byte by
 * byte; no C struct is ever copied to or from a buffer.
 *
 * CRC convention (superblock and saved-map blocks alike): CRC32C
 * (Castagnoli) of the whole 4096-byte block with its CRC field read as
 * zero, seeded with 0xFFFFFFFF and finally XORed with 0xFFFFFFFF:
 *
 *	crc = spdk_crc32c_update(block_with_crc_zero, 4096, ~0u) ^ ~0u;
 *
 * (the standard CRC32C, the same convention as SPDK's blobstore). Decode
 * computes it without touching the caller's buffer, by chaining
 * spdk_crc32c_update() over the bytes before the field, four zero bytes,
 * and the bytes after it, exactly as spdk_crc32c_iov_update() chains.
 */

#include "dnv_mirror_format.h"

#include "spdk/crc32.h"
#include "spdk/uuid.h"

#define DNV_CRC_SEED		0xFFFFFFFFu
#define DNV_CRC_XOR		0xFFFFFFFFu

/* Superblock field offsets (DESIGN 3.2). */
#define SB_OFF_MAGIC		0
#define SB_OFF_MAJOR		8
#define SB_OFF_MINOR		10
#define SB_OFF_CRC		12
#define SB_OFF_ARRAY_UUID	16
#define SB_OFF_LEG_UUID		32
#define SB_OFF_TERM		48
#define SB_OFF_INSTANCE		56
#define SB_OFF_GENERATION	72
#define SB_OFF_FLAGS		80
#define SB_OFF_BLOCK_SIZE	84
#define SB_OFF_REGION_BLOCKS	88
#define SB_OFF_DATA_OFFSET	96
#define SB_OFF_DATA_BLOCKS	104
#define SB_OFF_MAP_AREA_BYTES	112
#define SB_OFF_RESYNC_SOURCE	120
#define SB_OFF_MEMBERS		128
#define SB_MEMBER_SIZE		32
#define SB_MEMBER_OFF_UUID	0
#define SB_MEMBER_OFF_STATE	16
#define SB_OFF_FORCED_TERM	256
#define SB_OFF_FORCED_GEN	264
#define SB_OFF_FORCED_MASK	272
#define SB_OFF_SAVED_TERM	288
#define SB_OFF_SAVED_INSTANCE	296
#define SB_OFF_SAVED_GEN	312
#define SB_OFF_SAVED_MAPS	320

/* Saved-map block header offsets (dnv_mirror_format.h). */
#define MAP_OFF_MAGIC		0
#define MAP_OFF_TERM		8
#define MAP_OFF_INSTANCE	16
#define MAP_OFF_GENERATION	32
#define MAP_OFF_MAP		40
#define MAP_OFF_BLOCK		44
#define MAP_OFF_NREGIONS	48
#define MAP_OFF_CRC		52
#define MAP_OFF_BITS		DNV_MIRROR_MAP_HDR_SIZE

/* Positions block payload offsets. */
#define POS_OFF_FILL_POS	64
#define POS_OFF_FILL_MODE	96
#define POS_OFF_RESYNC_ACTIVE	100
#define POS_OFF_RESYNC_SOURCE	101
#define POS_OFF_RESYNC_POS	104
#define POS_OFF_MAPS_PRESENT	112
#define POS_FILL_MODE_MAX	3	/* 0 none, 1 catch-up, 2 compare, 3 copy */

#define DNV_MAPS_ALL_MASK	((1u << DNV_MIRROR_MAP_COUNT) - 1)

/* 64-bit words of bitmap in one map block (32256 / 64 = 504). Since 32256
 * is a multiple of 64, every block starts on a word boundary. */
#define DNV_MAP_WORDS_PER_BLOCK	(DNV_MIRROR_MAP_BITS_PER_BLOCK / 64u)

/* Blocks of 4096 before the saved-map area (the two superblock slots), and
 * the data alignment in blocks. */
#define DNV_SB_AREA_BLOCKS	(DNV_MIRROR_MAP_AREA_OFFSET / DNV_MIRROR_BLOCK_SIZE)
#define DNV_DATA_ALIGN_BLOCKS	(DNV_MIRROR_DATA_ALIGN / DNV_MIRROR_BLOCK_SIZE)

/*
 * Largest region count the format can describe: a map block number is
 * 32 bits wide (header offset 44), so a map has at most 2^32 - 1 blocks.
 */
#define DNV_MAX_REGIONS		((uint64_t)UINT32_MAX * DNV_MIRROR_MAP_BITS_PER_BLOCK)

SPDK_STATIC_ASSERT(DNV_MIRROR_MAP_BITS_PER_BLOCK % 64 == 0, "map block not word aligned");
SPDK_STATIC_ASSERT(SB_OFF_SAVED_MAPS + 16 == 336, "superblock layout drifted");
SPDK_STATIC_ASSERT(SB_OFF_MEMBERS + DNV_MIRROR_MAX_SLOTS * SB_MEMBER_SIZE == SB_OFF_FORCED_TERM,
		   "member table layout drifted");

/* ------------------------------------------------------------------ */
/* Byte packing                                                        */
/* ------------------------------------------------------------------ */

static inline void
put_le16(uint8_t *p, uint16_t v)
{
	p[0] = (uint8_t)v;
	p[1] = (uint8_t)(v >> 8);
}

static inline void
put_le32(uint8_t *p, uint32_t v)
{
	int i;

	for (i = 0; i < 4; i++) {
		p[i] = (uint8_t)(v >> (8 * i));
	}
}

static inline void
put_le64(uint8_t *p, uint64_t v)
{
	int i;

	for (i = 0; i < 8; i++) {
		p[i] = (uint8_t)(v >> (8 * i));
	}
}

static inline uint16_t
get_le16(const uint8_t *p)
{
	return (uint16_t)(p[0] | ((uint16_t)p[1] << 8));
}

static inline uint32_t
get_le32(const uint8_t *p)
{
	uint32_t v = 0;
	int i;

	for (i = 0; i < 4; i++) {
		v |= (uint32_t)p[i] << (8 * i);
	}
	return v;
}

static inline uint64_t
get_le64(const uint8_t *p)
{
	uint64_t v = 0;
	int i;

	for (i = 0; i < 8; i++) {
		v |= (uint64_t)p[i] << (8 * i);
	}
	return v;
}

/* A UUID is 16 raw bytes on disk, in the order spdk_uuid keeps them. */
static inline void
put_uuid(uint8_t *p, const struct spdk_uuid *u)
{
	memcpy(p, u->u.raw, sizeof(u->u.raw));
}

static inline void
get_uuid(const uint8_t *p, struct spdk_uuid *u)
{
	memcpy(u->u.raw, p, sizeof(u->u.raw));
}

static inline bool
uuid_eq(const struct spdk_uuid *a, const struct spdk_uuid *b)
{
	return spdk_uuid_compare(a, b) == 0;
}

/* CRC of a 4096-byte block whose 4-byte CRC field at crc_off reads as 0. */
static uint32_t
dnv_block_crc(const uint8_t *blk, size_t crc_off)
{
	static const uint8_t zero[4];
	uint32_t crc = DNV_CRC_SEED;

	crc = spdk_crc32c_update(blk, crc_off, crc);
	crc = spdk_crc32c_update(zero, sizeof(zero), crc);
	crc = spdk_crc32c_update(blk + crc_off + 4, DNV_MIRROR_SB_SIZE - crc_off - 4, crc);
	return crc ^ DNV_CRC_XOR;
}

/* ------------------------------------------------------------------ */
/* Superblock                                                          */
/* ------------------------------------------------------------------ */

int
dnv_sb_key_cmp(const struct dnv_sb *a, const struct dnv_sb *b)
{
	/* DESIGN 3.2: keys are compared by term, then generation. */
	if (a->term != b->term) {
		return a->term < b->term ? -1 : 1;
	}
	if (a->generation != b->generation) {
		return a->generation < b->generation ? -1 : 1;
	}
	return 0;
}

uint8_t
dnv_sb_healthy_mask(const struct dnv_sb *sb)
{
	uint8_t mask = 0;
	int i;

	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (sb->members[i].state == DNV_SB_MEMBER_HEALTHY) {
			mask |= (uint8_t)(1u << i);
		}
	}
	return mask;
}

int
dnv_sb_find_slot(const struct dnv_sb *sb, const struct spdk_uuid *uuid)
{
	int i;

	/* A null UUID names no leg; empty slots never match. */
	if (spdk_uuid_is_null(uuid)) {
		return -1;
	}
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (sb->members[i].state != DNV_SB_MEMBER_EMPTY &&
		    uuid_eq(&sb->members[i].uuid, uuid)) {
			return i;
		}
	}
	return -1;
}

static bool
dnv_member_eq(const struct dnv_sb_member *a, const struct dnv_sb_member *b)
{
	return a->state == b->state && uuid_eq(&a->uuid, &b->uuid);
}

/*
 * DESIGN 3.2 / 9.5: in x's own copy, slot i is x's own leg and reads
 * REMOVED, and the other copy y holds what the healthy legs' copies hold
 * for that slot: an empty entry (all-zero UUID, or x's UUID left in it).
 */
static bool
dnv_member_own_removed(const struct dnv_sb *x, const struct dnv_sb *y, int i)
{
	const struct dnv_sb_member *mx = &x->members[i];
	const struct dnv_sb_member *my = &y->members[i];

	if (mx->state != DNV_SB_MEMBER_REMOVED || spdk_uuid_is_null(&x->leg_uuid) ||
	    !uuid_eq(&mx->uuid, &x->leg_uuid)) {
		return false;
	}
	return my->state == DNV_SB_MEMBER_EMPTY &&
	       (spdk_uuid_is_null(&my->uuid) || uuid_eq(&my->uuid, &x->leg_uuid));
}

bool
dnv_sb_same(const struct dnv_sb *a, const struct dnv_sb *b)
{
	int i;

	if (a->major != b->major || a->minor != b->minor ||
	    !uuid_eq(&a->array_uuid, &b->array_uuid) ||
	    a->term != b->term ||
	    !uuid_eq(&a->instance, &b->instance) ||
	    a->generation != b->generation ||
	    a->flags != b->flags ||
	    a->block_size != b->block_size ||
	    a->region_blocks != b->region_blocks ||
	    a->data_offset_blocks != b->data_offset_blocks ||
	    a->data_blocks != b->data_blocks ||
	    a->map_area_bytes != b->map_area_bytes ||
	    a->resync_source != b->resync_source ||
	    a->forced.term != b->forced.term ||
	    a->forced.generation != b->forced.generation ||
	    a->forced.left_out_mask != b->forced.left_out_mask ||
	    a->saved.term != b->saved.term ||
	    !uuid_eq(&a->saved.instance, &b->saved.instance) ||
	    a->saved.generation != b->saved.generation ||
	    a->saved.maps_present != b->saved.maps_present) {
		return false;
	}

	/* leg_uuid is not compared: it is the one per-leg field (DESIGN 3.2). */
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (dnv_member_eq(&a->members[i], &b->members[i])) {
			continue;
		}
		if (dnv_member_own_removed(a, b, i) || dnv_member_own_removed(b, a, i)) {
			continue;
		}
		return false;
	}
	return true;
}

void
dnv_sb_encode(const struct dnv_sb *sb, void *buf)
{
	uint8_t *p = buf;
	int i;

	/* DESIGN 3.2: every reserved byte is zero. */
	memset(p, 0, DNV_MIRROR_SB_SIZE);

	memcpy(p + SB_OFF_MAGIC, DNV_MIRROR_SB_MAGIC, 8);
	put_le16(p + SB_OFF_MAJOR, sb->major);
	put_le16(p + SB_OFF_MINOR, sb->minor);
	put_uuid(p + SB_OFF_ARRAY_UUID, &sb->array_uuid);
	put_uuid(p + SB_OFF_LEG_UUID, &sb->leg_uuid);
	put_le64(p + SB_OFF_TERM, sb->term);
	put_uuid(p + SB_OFF_INSTANCE, &sb->instance);
	put_le64(p + SB_OFF_GENERATION, sb->generation);
	put_le32(p + SB_OFF_FLAGS, sb->flags);
	put_le32(p + SB_OFF_BLOCK_SIZE, sb->block_size);
	put_le64(p + SB_OFF_REGION_BLOCKS, sb->region_blocks);
	put_le64(p + SB_OFF_DATA_OFFSET, sb->data_offset_blocks);
	put_le64(p + SB_OFF_DATA_BLOCKS, sb->data_blocks);
	put_le64(p + SB_OFF_MAP_AREA_BYTES, sb->map_area_bytes);
	p[SB_OFF_RESYNC_SOURCE] = sb->resync_source;

	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		uint8_t *m = p + SB_OFF_MEMBERS + i * SB_MEMBER_SIZE;

		put_uuid(m + SB_MEMBER_OFF_UUID, &sb->members[i].uuid);
		m[SB_MEMBER_OFF_STATE] = sb->members[i].state;
	}

	put_le64(p + SB_OFF_FORCED_TERM, sb->forced.term);
	put_le64(p + SB_OFF_FORCED_GEN, sb->forced.generation);
	p[SB_OFF_FORCED_MASK] = sb->forced.left_out_mask;

	put_le64(p + SB_OFF_SAVED_TERM, sb->saved.term);
	put_uuid(p + SB_OFF_SAVED_INSTANCE, &sb->saved.instance);
	put_le64(p + SB_OFF_SAVED_GEN, sb->saved.generation);
	p[SB_OFF_SAVED_MAPS] = sb->saved.maps_present;

	/* The CRC field is still zero here. */
	put_le32(p + SB_OFF_CRC, dnv_block_crc(p, SB_OFF_CRC));
}

/* Write the reason of a refused slot into why (why_len bytes), if given. */
static void dnv_sb_why(char *why, size_t why_len, const char *fmt, ...)
__attribute__((format(printf, 3, 4)));

static void
dnv_sb_why(char *why, size_t why_len, const char *fmt, ...)
{
	va_list ap;

	if (why == NULL || why_len == 0) {
		return;
	}
	va_start(ap, fmt);
	vsnprintf(why, why_len, fmt, ap);
	va_end(ap);
}

int
dnv_sb_check(const void *buf, struct dnv_sb *out, char *why, size_t why_len)
{
	static const uint8_t zero_magic[8];
	const uint8_t *p = buf;
	struct dnv_sb sb;
	uint32_t stored, computed;
	uint16_t major;
	int i;

	dnv_sb_why(why, why_len, "%s", "");
	/* DESIGN 3.2: a slot is valid if its magic, major version and CRC are
	 * right. */
	if (memcmp(p + SB_OFF_MAGIC, DNV_MIRROR_SB_MAGIC, 8) != 0) {
		dnv_sb_why(why, why_len, "%s", memcmp(p + SB_OFF_MAGIC, zero_magic, 8) == 0 ?
			   "no magic" : "bad magic");
		return -EINVAL;
	}
	stored = get_le32(p + SB_OFF_CRC);
	computed = dnv_block_crc(p, SB_OFF_CRC);
	if (stored != computed) {
		dnv_sb_why(why, why_len, "bad CRC (stored 0x%08x, computed 0x%08x)", stored,
			   computed);
		return -EINVAL;
	}
	major = get_le16(p + SB_OFF_MAJOR);
	if (major > DNV_MIRROR_MAJOR) {
		/* "a mirror refuses a larger major version" */
		dnv_sb_why(why, why_len, "major version %u > %u", (unsigned int)major,
			   (unsigned int)DNV_MIRROR_MAJOR);
		return -ENOTSUP;
	}
	if (major == 0) {
		/* No version 0 was ever written. */
		dnv_sb_why(why, why_len, "%s", "major version 0");
		return -EINVAL;
	}

	/* The minor version is reported but never checked: a newer minor only
	 * uses bytes this version reads as reserved. */
	memset(&sb, 0, sizeof(sb));
	sb.major = major;
	sb.minor = get_le16(p + SB_OFF_MINOR);
	get_uuid(p + SB_OFF_ARRAY_UUID, &sb.array_uuid);
	get_uuid(p + SB_OFF_LEG_UUID, &sb.leg_uuid);
	sb.term = get_le64(p + SB_OFF_TERM);
	get_uuid(p + SB_OFF_INSTANCE, &sb.instance);
	sb.generation = get_le64(p + SB_OFF_GENERATION);
	sb.flags = get_le32(p + SB_OFF_FLAGS);
	sb.block_size = get_le32(p + SB_OFF_BLOCK_SIZE);
	sb.region_blocks = get_le64(p + SB_OFF_REGION_BLOCKS);
	sb.data_offset_blocks = get_le64(p + SB_OFF_DATA_OFFSET);
	sb.data_blocks = get_le64(p + SB_OFF_DATA_BLOCKS);
	sb.map_area_bytes = get_le64(p + SB_OFF_MAP_AREA_BYTES);
	sb.resync_source = p[SB_OFF_RESYNC_SOURCE];

	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		const uint8_t *m = p + SB_OFF_MEMBERS + i * SB_MEMBER_SIZE;

		get_uuid(m + SB_MEMBER_OFF_UUID, &sb.members[i].uuid);
		sb.members[i].state = m[SB_MEMBER_OFF_STATE];
	}

	sb.forced.term = get_le64(p + SB_OFF_FORCED_TERM);
	sb.forced.generation = get_le64(p + SB_OFF_FORCED_GEN);
	sb.forced.left_out_mask = p[SB_OFF_FORCED_MASK];

	sb.saved.term = get_le64(p + SB_OFF_SAVED_TERM);
	get_uuid(p + SB_OFF_SAVED_INSTANCE, &sb.saved.instance);
	sb.saved.generation = get_le64(p + SB_OFF_SAVED_GEN);
	sb.saved.maps_present = p[SB_OFF_SAVED_MAPS];

	*out = sb;
	return 0;
}

int
dnv_sb_decode(const void *buf, struct dnv_sb *out)
{
	return dnv_sb_check(buf, out, NULL, 0);
}

const char *
dnv_sb_member_state_str(uint8_t state)
{
	switch (state) {
	case DNV_SB_MEMBER_EMPTY:
		return "empty";
	case DNV_SB_MEMBER_HEALTHY:
		return "healthy";
	case DNV_SB_MEMBER_OUT:
		return "out";
	case DNV_SB_MEMBER_REMOVED:
		return "removed";
	default:
		return "unknown";
	}
}

int
dnv_sb_pick(const void *buf8k, struct dnv_sb *out)
{
	const uint8_t *p = buf8k;
	struct dnv_sb sb[2];
	int rc[2];
	int c;

	rc[0] = dnv_sb_decode(p, &sb[0]);
	rc[1] = dnv_sb_decode(p + DNV_MIRROR_SB_SIZE, &sb[1]);

	/* A slot this version cannot read makes the whole leg unreadable: its
	 * newest superblock may be that one. */
	if (rc[0] == -ENOTSUP || rc[1] == -ENOTSUP) {
		return -ENOTSUP;
	}
	if (rc[0] != 0 && rc[1] != 0) {
		/* DESIGN 3.2: a leg with no valid slot has no superblock. */
		return -ENOENT;
	}
	if (rc[0] != 0) {
		*out = sb[1];
		return 0;
	}
	if (rc[1] != 0) {
		*out = sb[0];
		return 0;
	}

	/* DESIGN 3.2: the leg's superblock is its valid slot with the larger
	 * key. Generations alternate slots, so equal keys mean a fork. */
	c = dnv_sb_key_cmp(&sb[0], &sb[1]);
	if (c == 0) {
		return -EEXIST;
	}
	*out = c > 0 ? sb[0] : sb[1];
	return 0;
}

int
dnv_sb_pick_slots(void *buf8k, const int slot_rc[2], struct dnv_sb *out)
{
	uint8_t *p = buf8k;
	int i;

	if (slot_rc[0] != 0 && slot_rc[1] != 0) {
		return -EIO;
	}
	/* DESIGN 3.2, DESIGN_ISSUES.md 25: a slot that was not read counts as a
	 * slot with no valid superblock; whatever the failed read left in the
	 * buffer is not looked at. */
	for (i = 0; i < 2; i++) {
		if (slot_rc[i] != 0) {
			memset(p + (size_t)i * DNV_MIRROR_SB_SIZE, 0, DNV_MIRROR_SB_SIZE);
		}
	}
	return dnv_sb_pick(buf8k, out);
}

/* ------------------------------------------------------------------ */
/* Layout (DESIGN 3.1, 3.4, 7.1)                                       */
/* ------------------------------------------------------------------ */

uint64_t
dnv_map_blocks_per_map(uint64_t region_count)
{
	return region_count / DNV_MIRROR_MAP_BITS_PER_BLOCK +
	       (region_count % DNV_MIRROR_MAP_BITS_PER_BLOCK != 0 ? 1 : 0);
}

uint64_t
dnv_map_area_blocks(uint64_t region_count)
{
	/* DESIGN 3.4: 5 x ceil(N / 32256) + 1 blocks (maps 0-4, positions). */
	return DNV_MIRROR_MAP_COUNT * dnv_map_blocks_per_map(region_count) + 1;
}

/* DESIGN 3.1: the data offset is the end of the saved-map area rounded up
 * to 1 MiB, in 4096-byte blocks. */
static uint64_t
dnv_data_offset_for(uint64_t region_count)
{
	uint64_t end = DNV_SB_AREA_BLOCKS + dnv_map_area_blocks(region_count);

	return (end + DNV_DATA_ALIGN_BLOCKS - 1) / DNV_DATA_ALIGN_BLOCKS * DNV_DATA_ALIGN_BLOCKS;
}

/* True when the data offset for n regions plus n regions fit in the leg. */
static bool
dnv_layout_fits(uint64_t leg_blocks, uint64_t region_blocks, uint64_t n)
{
	uint64_t off = dnv_data_offset_for(n);

	if (off > leg_blocks) {
		return false;
	}
	/* n * region_blocks <= leg_blocks - off, without overflow. */
	return n <= (leg_blocks - off) / region_blocks;
}

int
dnv_layout_compute(uint64_t leg_blocks, uint64_t region_bytes,
		   uint64_t want_data_bytes, struct dnv_layout *out)
{
	uint64_t region_blocks, n, lo, hi, mid;

	if (out == NULL || region_bytes == 0 || region_bytes % DNV_MIRROR_BLOCK_SIZE != 0) {
		return -EINVAL;
	}
	region_blocks = region_bytes / DNV_MIRROR_BLOCK_SIZE;

	if (want_data_bytes != 0) {
		/* DESIGN 3.1: the data size is a whole number of regions. */
		if (want_data_bytes % region_bytes != 0) {
			return -EINVAL;
		}
		n = want_data_bytes / region_bytes;
		if (n > DNV_MAX_REGIONS) {
			return -EINVAL;
		}
		/* DESIGN 7.1 step 2: "or the size given if it fits". */
		if (!dnv_layout_fits(leg_blocks, region_blocks, n)) {
			return -ENOSPC;
		}
	} else {
		/*
		 * DESIGN 7.1 step 2: the largest whole number of regions that
		 * fits on the smallest leg. The data offset grows with n (the
		 * map area does), so offset(n) + n * region is increasing in n:
		 * binary search for the largest n that fits.
		 */
		hi = leg_blocks / region_blocks;
		if (hi > DNV_MAX_REGIONS) {
			hi = DNV_MAX_REGIONS;
		}
		if (hi == 0 || !dnv_layout_fits(leg_blocks, region_blocks, 1)) {
			return -ENOSPC;
		}
		lo = 1;
		while (lo < hi) {
			mid = lo + (hi - lo + 1) / 2;
			if (dnv_layout_fits(leg_blocks, region_blocks, mid)) {
				lo = mid;
			} else {
				hi = mid - 1;
			}
		}
		n = lo;
	}
	if (n == 0) {
		return -ENOSPC;
	}

	out->block_size = DNV_MIRROR_BLOCK_SIZE;
	out->region_blocks = region_blocks;
	out->region_count = n;
	out->data_blocks = n * region_blocks;
	out->map_area_bytes = dnv_map_area_blocks(n) * DNV_MIRROR_BLOCK_SIZE;
	out->data_offset_blocks = dnv_data_offset_for(n);
	return 0;
}

uint64_t
dnv_create_zero_blocks(uint64_t data_blocks)
{
	/* DESIGN 7.1 step 3: the store's super block and the first pages after
	 * it, never past the data area. */
	uint64_t head = DNV_MIRROR_CREATE_ZERO_BYTES / DNV_MIRROR_BLOCK_SIZE;

	return data_blocks < head ? data_blocks : head;
}

/* ------------------------------------------------------------------ */
/* The start rule (DESIGN 7.2 steps 2-6, 7.4)                          */
/* ------------------------------------------------------------------ */

const char *
dnv_start_verdict_str(enum dnv_start_verdict v)
{
	switch (v) {
	case DNV_START_OK:
		return "ok";
	case DNV_START_REFUSE_UNREADABLE:
		return "leg unreadable (read error, no valid superblock, or newer major version)";
	case DNV_START_REFUSE_FOREIGN:
		return "leg belongs to another array";
	case DNV_START_REFUSE_REMOVED:
		return "leg was removed from the array";
	case DNV_START_REFUSE_DUPLICATE:
		return "two legs carry the same leg UUID";
	case DNV_START_REFUSE_TERM:
		/* DESIGN_ISSUES.md 15: a forced start needs a fresh term. */
		return "term is smaller than the newest term on the legs (a forced start needs a "
		       "fresh term, larger than every term on the legs)";
	case DNV_START_REFUSE_FORK:
		return "fork: two different superblocks with the same key";
	case DNV_START_REFUSE_MISSING:
		return "healthy legs missing";
	case DNV_START_REFUSE_NO_HEALTHY:
		return "no given leg is healthy in the newest superblock";
	case DNV_START_REFUSE_GEOMETRY:
		return "superblock geometry or member table is inconsistent";
	case DNV_START_REFUSE_SLOT_UNREAD:
		return "leg has a superblock slot that could not be read; only a forced start "
		       "from this leg alone may use it";
	case DNV_START_REFUSE_FLOOR:
		return "the newest superblock among the given legs is older than the group's last "
		       "forced start";
	}
	return "unknown verdict";
}

static int
dnv_start_verdict_errno(enum dnv_start_verdict v)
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
	return -EINVAL;
}

static int
dnv_start_refuse(struct dnv_start_result *res, enum dnv_start_verdict v, int bad_leg)
{
	res->verdict = v;
	res->bad_leg = bad_leg;
	return dnv_start_verdict_errno(v);
}

/*
 * The superblock a start builds on must describe a layout this version can
 * use (DESIGN 3.1, 3.4) and a member table it can act on. A CRC-valid
 * superblock that fails this only comes from a bug; the start is refused
 * rather than guessing.
 */
static bool
dnv_sb_sane(const struct dnv_sb *sb)
{
	uint64_t n, area_blocks;
	int i, j;

	if (sb->block_size != DNV_MIRROR_BLOCK_SIZE || sb->region_blocks == 0 ||
	    sb->data_blocks == 0 || sb->data_blocks % sb->region_blocks != 0) {
		return false;
	}
	n = sb->data_blocks / sb->region_blocks;
	if (n > DNV_MAX_REGIONS) {
		return false;
	}
	area_blocks = dnv_map_area_blocks(n);
	if (sb->map_area_bytes != area_blocks * DNV_MIRROR_BLOCK_SIZE) {
		return false;
	}
	/* The saved-map area must end at or before the data. */
	if (sb->data_offset_blocks < DNV_SB_AREA_BLOCKS + area_blocks ||
	    sb->data_offset_blocks > UINT64_MAX - sb->data_blocks) {
		return false;
	}
	if (sb->resync_source >= DNV_MIRROR_MAX_SLOTS &&
	    sb->resync_source != DNV_MIRROR_NO_SOURCE) {
		return false;
	}
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		const struct dnv_sb_member *m = &sb->members[i];

		if (m->state > DNV_SB_MEMBER_REMOVED) {
			return false;
		}
		if (m->state == DNV_SB_MEMBER_EMPTY) {
			continue;
		}
		if (spdk_uuid_is_null(&m->uuid)) {
			return false;
		}
		for (j = 0; j < i; j++) {
			if (sb->members[j].state != DNV_SB_MEMBER_EMPTY &&
			    uuid_eq(&sb->members[j].uuid, &m->uuid)) {
				return false;
			}
		}
	}
	return true;
}

/* DESIGN 3.1: create fixes the geometry and it never changes. */
static bool
dnv_sb_same_geometry(const struct dnv_sb *a, const struct dnv_sb *b)
{
	return a->block_size == b->block_size &&
	       a->region_blocks == b->region_blocks &&
	       a->data_offset_blocks == b->data_offset_blocks &&
	       a->data_blocks == b->data_blocks &&
	       a->map_area_bytes == b->map_area_bytes;
}

/*
 * The array the given legs are taken to belong to: the array UUID held by
 * the most legs; on a tie, the one holding the larger key. Returns the
 * index of a leg of that array.
 */
static int
dnv_start_ref_leg(const struct dnv_start_leg *legs, int nlegs)
{
	int count[DNV_MIRROR_MAX_SLOTS];
	int i, j, best = 0;

	for (i = 0; i < nlegs; i++) {
		count[i] = 0;
		for (j = 0; j < nlegs; j++) {
			if (uuid_eq(&legs[i].sb.array_uuid, &legs[j].sb.array_uuid)) {
				count[i]++;
			}
		}
	}
	for (i = 1; i < nlegs; i++) {
		if (count[i] > count[best] ||
		    (count[i] == count[best] && dnv_sb_key_cmp(&legs[i].sb, &legs[best].sb) > 0)) {
			best = i;
		}
	}
	return best;
}

static int
dnv_lowest_slot(uint8_t mask)
{
	int i;

	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (mask & (1u << i)) {
			return i;
		}
	}
	return -1;
}

int
dnv_start_decide(const struct dnv_start_input *in, struct dnv_start_result *res)
{
	const struct dnv_start_leg *legs;
	const struct dnv_sb *S;
	struct dnv_sb *nsb;
	uint8_t healthy_s, given_mask = 0, healthy, left_out = 0;
	uint64_t max_term;
	int nlegs, i, j, ref, s_leg, slot, own;

	memset(res, 0, sizeof(*res));
	res->verdict = DNV_START_OK;
	res->bad_leg = -1;
	res->s_leg = -1;
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		res->leg_slot[i] = -1;
	}

	if (in == NULL || in->legs == NULL || in->nlegs < 1 || in->nlegs > DNV_MIRROR_MAX_SLOTS) {
		/* Nothing a start could use; leg_slot[] holds at most 4. */
		return dnv_start_refuse(res, DNV_START_REFUSE_UNREADABLE, -1);
	}
	legs = in->legs;
	nlegs = in->nlegs;

	/* DESIGN 7.2 step 2 / DESIGN_ISSUES 3: a leg that cannot be read, or
	 * has no valid superblock (or one of a newer major version), refuses
	 * the whole start. */
	for (i = 0; i < nlegs; i++) {
		if (legs[i].read_rc != 0) {
			return dnv_start_refuse(res, DNV_START_REFUSE_UNREADABLE, i);
		}
		if (legs[i].pick_rc == -EEXIST) {
			/* Both slots of one leg hold the same key. */
			return dnv_start_refuse(res, DNV_START_REFUSE_FORK, i);
		}
		if (legs[i].pick_rc != 0) {
			return dnv_start_refuse(res, DNV_START_REFUSE_UNREADABLE, i);
		}
	}

	/* DESIGN 7.2 step 2: refuse a leg with another array's UUID: the array
	 * the caller names, or else the one most given legs carry. */
	if (in->has_uuid) {
		for (i = 0; i < nlegs; i++) {
			if (!uuid_eq(&legs[i].sb.array_uuid, &in->uuid)) {
				return dnv_start_refuse(res, DNV_START_REFUSE_FOREIGN, i);
			}
		}
	} else {
		ref = dnv_start_ref_leg(legs, nlegs);
		for (i = 0; i < nlegs; i++) {
			if (!uuid_eq(&legs[i].sb.array_uuid, &legs[ref].sb.array_uuid)) {
				return dnv_start_refuse(res, DNV_START_REFUSE_FOREIGN, i);
			}
		}
	}

	/* DESIGN_ISSUES 3: two given legs with the same leg UUID. */
	for (i = 1; i < nlegs; i++) {
		for (j = 0; j < i; j++) {
			if (uuid_eq(&legs[i].sb.leg_uuid, &legs[j].sb.leg_uuid)) {
				return dnv_start_refuse(res, DNV_START_REFUSE_DUPLICATE, i);
			}
		}
	}

	/* DESIGN 7.2 step 2: refuse if the term is smaller than the newest
	 * term on the legs (an equal term may start again: REQUIREMENTS F6,
	 * DESIGN 3.2).
	 *
	 * DESIGN 7.4, 3.2, DESIGN_ISSUES.md 15: a forced start needs a fresh
	 * term, strictly larger than every term on the given legs. Keys compare
	 * term first, so only then does the forced lineage outrank a same-term
	 * superblock with a larger generation that a left-out leg may hold;
	 * with an equal term a later start could take the left-out leg's
	 * superblock as S and lose the writes the forced instance acknowledged,
	 * together with its forced record. (The mirror sees only the given
	 * legs; the agent must take the term its request carries, which the
	 * control plane keeps in etcd and which is larger than any term ever
	 * written.) */
	max_term = 0;
	j = 0;
	for (i = 0; i < nlegs; i++) {
		if (legs[i].sb.term > max_term) {
			max_term = legs[i].sb.term;
			j = i;
		}
	}
	if (in->term < max_term || (in->force && in->term == max_term)) {
		return dnv_start_refuse(res, DNV_START_REFUSE_TERM, j);
	}

	/* DESIGN 7.2 step 3: S is the superblock with the largest key. */
	s_leg = 0;
	for (i = 1; i < nlegs; i++) {
		if (dnv_sb_key_cmp(&legs[i].sb, &legs[s_leg].sb) > 0) {
			s_leg = i;
		}
	}
	res->s_leg = s_leg;
	res->S = legs[s_leg].sb;
	S = &res->S;

	/* DESIGN 7.2 step 3: another leg with a different superblock of the
	 * same key is a fork (REQUIREMENTS F6); an operator must look. */
	for (i = 0; i < nlegs; i++) {
		if (i != s_leg && dnv_sb_key_cmp(&legs[i].sb, S) == 0 &&
		    !dnv_sb_same(&legs[i].sb, S)) {
			return dnv_start_refuse(res, DNV_START_REFUSE_FORK, i);
		}
	}

	/* DESIGN 3.1: one geometry for every leg, fixed at create. */
	if (!dnv_sb_sane(S)) {
		return dnv_start_refuse(res, DNV_START_REFUSE_GEOMETRY, s_leg);
	}
	for (i = 0; i < nlegs; i++) {
		if (!dnv_sb_same_geometry(&legs[i].sb, S)) {
			return dnv_start_refuse(res, DNV_START_REFUSE_GEOMETRY, i);
		}
	}

	/* DESIGN 7.2 step 2: refuse a leg whose own superblock marks it
	 * removed; DESIGN_ISSUES 3: also a leg that is no member of S (its
	 * slot was emptied by a remove whose "removed" copy did not land). */
	for (i = 0; i < nlegs; i++) {
		own = dnv_sb_find_slot(&legs[i].sb, &legs[i].sb.leg_uuid);
		if (own >= 0 && legs[i].sb.members[own].state == DNV_SB_MEMBER_REMOVED) {
			return dnv_start_refuse(res, DNV_START_REFUSE_REMOVED, i);
		}
		slot = dnv_sb_find_slot(S, &legs[i].sb.leg_uuid);
		if (slot < 0 || S->members[slot].state == DNV_SB_MEMBER_REMOVED) {
			return dnv_start_refuse(res, DNV_START_REFUSE_REMOVED, i);
		}
		res->leg_slot[i] = slot;
		given_mask |= (uint8_t)(1u << slot);
	}

	/* DESIGN 7.2 step 3a: the group's last forced start kept legs that each
	 * hold a superblock of its term or newer; an ordinary start whose newest
	 * superblock is older than that was given none of them. Every refusal
	 * that names a leg for its superblock comes before; this one comes
	 * before "healthy legs missing", which it explains better. */
	if (!in->force && in->min_term != 0 && S->term < in->min_term) {
		return dnv_start_refuse(res, DNV_START_REFUSE_FLOOR, -1);
	}

	healthy_s = dnv_sb_healthy_mask(S);
	if (!in->force) {
		if (healthy_s == 0) {
			/* Never written by this design (the healthy set is never
			 * empty); nothing could be started from it. */
			return dnv_start_refuse(res, DNV_START_REFUSE_NO_HEALTHY, -1);
		}
		/* DESIGN 7.2 step 4, the rule (md's rule, REQUIREMENTS F1):
		 * every slot S marks healthy must be one of the given legs. */
		res->missing_mask = healthy_s & (uint8_t)~given_mask;
#ifdef DNV_MUTANT_ANY_START
		/* MUTANT ANY_START (breaks DESIGN 7.2 step 4, model mutant
		 * any-start): no refusal; the healthy slots of S that were not
		 * given are made out (below) and the start goes on with the
		 * given legs that S calls healthy. */
		left_out = res->missing_mask;
		res->missing_mask = 0;
		healthy = healthy_s & given_mask;
		if (healthy == 0) {
			return dnv_start_refuse(res, DNV_START_REFUSE_NO_HEALTHY, -1);
		}
#else
		if (res->missing_mask != 0) {
			for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
				if (res->missing_mask & (1u << i)) {
					res->missing_uuids[res->nmissing++] = S->members[i].uuid;
				}
			}
			return dnv_start_refuse(res, DNV_START_REFUSE_MISSING, -1);
		}
		healthy = healthy_s;
#endif
	} else {
		/* DESIGN 7.4: a forced start skips step 4. DESIGN_ISSUES 2: it
		 * still keeps step 6, so the healthy set is the given legs that
		 * S calls healthy; S's healthy slots not given are left out. */
		healthy = healthy_s & given_mask;
		if (healthy == 0) {
			return dnv_start_refuse(res, DNV_START_REFUSE_NO_HEALTHY, -1);
		}
		left_out = healthy_s & (uint8_t)~given_mask;
		/* Reported for the reply (DESIGN 7.4: "the call's reply says
		 * so"); the verdict is OK. */
		res->missing_mask = left_out;
		for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
			if (left_out & (1u << i)) {
				res->missing_uuids[res->nmissing++] = S->members[i].uuid;
			}
		}
	}

	/* DESIGN 7.2 step 2, 7.4, DESIGN_ISSUES.md 25: a leg kept healthy needs
	 * both its slots read; its unread slot may hold its newest superblock.
	 * Only a forced start that keeps that leg healthy alone may use it. */
	for (i = 0; i < nlegs; i++) {
		slot = res->leg_slot[i];
		if (legs[i].slot_unread && (healthy & (1u << slot)) != 0 &&
		    !(in->force && healthy == (uint8_t)(1u << slot))) {
			return dnv_start_refuse(res, DNV_START_REFUSE_SLOT_UNREAD, i);
		}
	}

	/* DESIGN 7.2 step 5: clean if S has ORDERLY_STOP and every healthy
	 * leg's own superblock is S (same key; a different superblock with
	 * the same key was refused above as a fork). DESIGN_ISSUES 2: a
	 * forced start is never clean. */
	res->clean = false;
	if (!in->force && (S->flags & DNV_SB_FLAG_ORDERLY_STOP)) {
		res->clean = true;
		for (i = 0; i < nlegs; i++) {
			if ((healthy & (1u << res->leg_slot[i])) && !dnv_sb_same(&legs[i].sb, S)) {
				res->clean = false;
			}
		}
	}

	/* DESIGN 7.2 step 6: the start superblock. */
	nsb = &res->start_sb;
	*nsb = *S;
	nsb->major = DNV_MIRROR_MAJOR;
	nsb->minor = DNV_MIRROR_MINOR;
	memset(&nsb->leg_uuid, 0, sizeof(nsb->leg_uuid));	/* set per leg by the writer */
	nsb->term = in->term;
	nsb->instance = in->new_instance;
	nsb->generation = S->generation + 1;
	/* The given legs that S does not call healthy are out (with no map:
	 * DESIGN 7.2 step 10). */
	for (i = 0; i < nlegs; i++) {
		slot = res->leg_slot[i];
		if (!(healthy & (1u << slot))) {
			nsb->members[slot].state = DNV_SB_MEMBER_OUT;
		}
	}
#ifdef DNV_MUTANT_ANY_START
	/* MUTANT ANY_START: the missing healthy slots of S are out. */
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (left_out & (1u << i)) {
			nsb->members[i].state = DNV_SB_MEMBER_OUT;
		}
	}
#endif
	if (in->force) {
		/* DESIGN 7.4: the healthy slots left out become out, and the
		 * force is recorded (term, generation, slots left out). */
		for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
			if (left_out & (1u << i)) {
				nsb->members[i].state = DNV_SB_MEMBER_OUT;
			}
		}
		nsb->flags |= DNV_SB_FLAG_FORCED;
		nsb->forced.term = in->term;
		nsb->forced.generation = nsb->generation;
		nsb->forced.left_out_mask = left_out;
	}
	nsb->flags &= ~(uint32_t)(DNV_SB_FLAG_ORDERLY_STOP | DNV_SB_FLAG_SAVED_MAPS);
	memset(&nsb->saved, 0, sizeof(nsb->saved));
	/* DESIGN 7.2 step 6: if not clean, the resync source is the lowest
	 * healthy slot. */
	nsb->resync_source = res->clean ? DNV_MIRROR_NO_SOURCE : (uint8_t)dnv_lowest_slot(healthy);

	res->healthy_mask = healthy;
	res->given_out_mask = given_mask & (uint8_t)~healthy;
	res->verdict = DNV_START_OK;
	res->bad_leg = -1;
	return 0;
}

int
dnv_start_layout_check(const struct dnv_start_result *res, const uint64_t *leg_blocks,
		       const char *const *leg_names, int nlegs, int *bad_leg, char *msg, size_t len)
{
	const struct dnv_sb *S = &res->S;
	uint64_t region_count, positions_block, need_blocks;
	int i, s;

	*bad_leg = -1;
	if (len > 0) {
		msg[0] = '\0';
	}
	/* DESIGN 3.1: the geometry the mirror takes from S. */
	if (S->block_size != DNV_MIRROR_BLOCK_SIZE || S->region_blocks == 0 ||
	    S->region_blocks > UINT32_MAX || S->data_blocks == 0 ||
	    S->data_blocks % S->region_blocks != 0) {
		snprintf(msg, len, "start refused: the superblock's geometry is invalid");
		return -EINVAL;
	}
	/* DESIGN 3.4: the saved-map area (five maps, then the positions block)
	 * ends before the data. */
	region_count = S->data_blocks / S->region_blocks;
	positions_block = DNV_SB_AREA_BLOCKS +
			  (uint64_t)DNV_MIRROR_MAP_COUNT * dnv_map_blocks_per_map(region_count);
	if (positions_block >= S->data_offset_blocks) {
		snprintf(msg, len, "start refused: the data offset leaves no room for the saved-map "
			 "area");
		return -EINVAL;
	}
	/* dnv_start_decide refused an S whose data would end past UINT64_MAX. */
	need_blocks = S->data_offset_blocks + S->data_blocks;
	for (i = 0; i < nlegs; i++) {
		s = res->leg_slot[i];
		if (s < 0 || s >= DNV_MIRROR_MAX_SLOTS) {
			*bad_leg = i;
			snprintf(msg, len, "start refused: leg %s has no slot", leg_names[i]);
			return -EINVAL;
		}
		if (leg_blocks[i] < need_blocks) {
			*bad_leg = i;
			snprintf(msg, len, "start refused: leg %s is smaller than the mirror's layout",
				 leg_names[i]);
			return -EINVAL;
		}
	}
	return 0;
}

/* ------------------------------------------------------------------ */
/* Saved-map area (DESIGN 3.4)                                         */
/* ------------------------------------------------------------------ */

void
dnv_map_key_from_sb(const struct dnv_sb *sb, struct dnv_map_key *key)
{
	key->term = sb->term;
	key->instance = sb->instance;
	key->generation = sb->generation;
}

/* Regions covered by block b of a map of region_count regions (0 when the
 * block is past the map's end). */
static uint32_t
dnv_map_block_regions(uint64_t region_count, uint32_t block)
{
	uint64_t base = (uint64_t)block * DNV_MIRROR_MAP_BITS_PER_BLOCK;

	if (base >= region_count) {
		return 0;
	}
	if (region_count - base >= DNV_MIRROR_MAP_BITS_PER_BLOCK) {
		return DNV_MIRROR_MAP_BITS_PER_BLOCK;
	}
	return (uint32_t)(region_count - base);
}

static void
dnv_map_put_header(uint8_t *p, const struct dnv_map_key *key, uint16_t map, uint32_t block,
		   uint32_t nregions)
{
	memcpy(p + MAP_OFF_MAGIC, DNV_MIRROR_MAP_MAGIC, 8);
	put_le64(p + MAP_OFF_TERM, key->term);
	put_uuid(p + MAP_OFF_INSTANCE, &key->instance);
	put_le64(p + MAP_OFF_GENERATION, key->generation);
	put_le16(p + MAP_OFF_MAP, map);
	put_le32(p + MAP_OFF_BLOCK, block);
	put_le32(p + MAP_OFF_NREGIONS, nregions);
}

/* Header check shared by map and positions blocks: magic, key, map number,
 * block number, region count and CRC. */
static bool
dnv_map_check_header(const uint8_t *p, const struct dnv_map_key *key, uint16_t map,
		     uint32_t block, uint32_t nregions)
{
	struct spdk_uuid inst;

	if (memcmp(p + MAP_OFF_MAGIC, DNV_MIRROR_MAP_MAGIC, 8) != 0) {
		return false;
	}
	get_uuid(p + MAP_OFF_INSTANCE, &inst);
	if (get_le64(p + MAP_OFF_TERM) != key->term || !uuid_eq(&inst, &key->instance) ||
	    get_le64(p + MAP_OFF_GENERATION) != key->generation) {
		return false;
	}
	if (get_le16(p + MAP_OFF_MAP) != map || get_le32(p + MAP_OFF_BLOCK) != block ||
	    get_le32(p + MAP_OFF_NREGIONS) != nregions) {
		return false;
	}
	return get_le32(p + MAP_OFF_CRC) == dnv_block_crc(p, MAP_OFF_CRC);
}

/* Mask of the valid bits of the w-th word of a block covering nregions. */
static inline uint64_t
dnv_map_word_mask(uint32_t nregions, uint32_t w)
{
	uint64_t first = (uint64_t)w * 64;

	if (first >= nregions) {
		return 0;
	}
	if (nregions - first >= 64) {
		return ~0ULL;
	}
	return (1ULL << (nregions - first)) - 1;
}

void
dnv_map_encode_block(const struct dnv_map_key *key, uint16_t map, uint32_t block,
		     uint64_t region_count, const uint64_t *words, void *buf)
{
	uint8_t *p = buf;
	uint32_t nregions = dnv_map_block_regions(region_count, block);
	uint64_t base_word = (uint64_t)block * DNV_MAP_WORDS_PER_BLOCK;
	uint32_t w;

	memset(p, 0, DNV_MIRROR_SB_SIZE);
	dnv_map_put_header(p, key, map, block, nregions);

	if (words != NULL) {
		/* Bit j of byte k = region block * 32256 + 8k + j: word w of
		 * the block goes to bytes 8w..8w+7, low byte first. */
		for (w = 0; w < DNV_MAP_WORDS_PER_BLOCK; w++) {
			uint64_t mask = dnv_map_word_mask(nregions, w);
			uint64_t v;

			if (mask == 0) {
				break;
			}
			/* A relaxed atomic load is a plain load that stays well
			 * defined if a channel sets a bit meanwhile. */
			v = __atomic_load_n(&words[base_word + w], __ATOMIC_RELAXED) & mask;
			put_le64(p + MAP_OFF_BITS + 8 * w, v);
		}
	}

	put_le32(p + MAP_OFF_CRC, dnv_block_crc(p, MAP_OFF_CRC));
}

int
dnv_map_decode_block(const struct dnv_map_key *key, uint16_t map, uint32_t block,
		     uint64_t region_count, const void *buf, uint64_t *words)
{
	const uint8_t *p = buf;
	uint32_t nregions;
	uint64_t base_word = (uint64_t)block * DNV_MAP_WORDS_PER_BLOCK;
	uint32_t w;

	if (key == NULL || buf == NULL || words == NULL || map >= DNV_MIRROR_MAP_COUNT) {
		return -EINVAL;
	}
	nregions = dnv_map_block_regions(region_count, block);
	if (nregions == 0) {
		/* Past the end of the map: no such block. */
		return -EINVAL;
	}
	if (!dnv_map_check_header(p, key, map, block, nregions)) {
		return -EINVAL;
	}
	/* Bits past the map's last region were written as zero. */
	for (w = 0; w < DNV_MAP_WORDS_PER_BLOCK; w++) {
		if (get_le64(p + MAP_OFF_BITS + 8 * w) & ~dnv_map_word_mask(nregions, w)) {
			return -EINVAL;
		}
	}

	/* Every check passed: set this block's bits, clear nothing. */
	for (w = 0; w < DNV_MAP_WORDS_PER_BLOCK; w++) {
		uint64_t v;

		if (dnv_map_word_mask(nregions, w) == 0) {
			break;
		}
		v = get_le64(p + MAP_OFF_BITS + 8 * w);
		if (v != 0) {
			__atomic_fetch_or(&words[base_word + w], v, __ATOMIC_RELAXED);
		}
	}
	return 0;
}

void
dnv_map_encode_positions(const struct dnv_map_key *key,
			 const struct dnv_map_positions *pos, void *buf)
{
	uint8_t *p = buf;
	int i;

	memset(p, 0, DNV_MIRROR_SB_SIZE);
	/* The positions block is block 0 of "map" 0xFFFF and covers no
	 * regions. */
	dnv_map_put_header(p, key, DNV_MAP_POSITIONS_ID, 0, 0);

	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		put_le64(p + POS_OFF_FILL_POS + 8 * i, pos->fill_pos[i]);
		p[POS_OFF_FILL_MODE + i] = pos->fill_mode[i];
	}
	p[POS_OFF_RESYNC_ACTIVE] = pos->resync_active;
	p[POS_OFF_RESYNC_SOURCE] = pos->resync_source;
	put_le64(p + POS_OFF_RESYNC_POS, pos->resync_pos);
	p[POS_OFF_MAPS_PRESENT] = pos->maps_present;

	put_le32(p + MAP_OFF_CRC, dnv_block_crc(p, MAP_OFF_CRC));
}

int
dnv_map_decode_positions(const struct dnv_map_key *key, const void *buf,
			 struct dnv_map_positions *pos)
{
	const uint8_t *p = buf;
	struct dnv_map_positions tmp;
	int i;

	if (key == NULL || buf == NULL || pos == NULL) {
		return -EINVAL;
	}
	if (!dnv_map_check_header(p, key, DNV_MAP_POSITIONS_ID, 0, 0)) {
		return -EINVAL;
	}

	memset(&tmp, 0, sizeof(tmp));
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		tmp.fill_pos[i] = get_le64(p + POS_OFF_FILL_POS + 8 * i);
		tmp.fill_mode[i] = p[POS_OFF_FILL_MODE + i];
		if (tmp.fill_mode[i] > POS_FILL_MODE_MAX) {
			return -EINVAL;
		}
	}
	tmp.resync_active = p[POS_OFF_RESYNC_ACTIVE];
	tmp.resync_source = p[POS_OFF_RESYNC_SOURCE];
	tmp.resync_pos = get_le64(p + POS_OFF_RESYNC_POS);
	tmp.maps_present = p[POS_OFF_MAPS_PRESENT];
	/* Values this version never writes: ignore the maps (DESIGN 3.4,
	 * "slower, never wrong"). */
	if (tmp.resync_active > 1 ||
	    (tmp.resync_source >= DNV_MIRROR_MAX_SLOTS &&
	     tmp.resync_source != DNV_MIRROR_NO_SOURCE) ||
	    (tmp.maps_present & ~DNV_MAPS_ALL_MASK) != 0) {
		return -EINVAL;
	}

	*pos = tmp;
	return 0;
}
