/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_mirror on-disk format and the pure decision functions built on it:
 * superblock encode/decode (DESIGN.md 3.2), slot choice, key order, the
 * start rule (DESIGN.md 7.2, 7.4), the saved-map area (DESIGN.md 3.4) and
 * the layout computation (DESIGN.md 3.1, 7.1); at its end, the JSON answer
 * of dnv_mirror_read_superblock, which dnv_mirror_sbjson.c writes.
 *
 * Everything in this file is pure: no IO, no threads, no SPDK runtime
 * (only spdk/uuid.h types and spdk_crc32c_update()). It is unit-tested
 * table-driven (TEST_PLAN.md 3).
 */
#ifndef DNV_MIRROR_FORMAT_H
#define DNV_MIRROR_FORMAT_H

#include "spdk/stdinc.h"
#include "spdk/uuid.h"

#ifdef __cplusplus
extern "C" {
#endif

#define DNV_MIRROR_MAX_SLOTS		4	/* member table entries (DESIGN 1, R1) */
#define DNV_MIRROR_MAX_LEGS		3	/* configured legs at create/start */
#define DNV_MIRROR_BLOCK_SIZE		4096u	/* the only leg block size accepted */
#define DNV_MIRROR_SB_SIZE		4096u
#define DNV_MIRROR_SB_MAGIC		"DNVMIRSB"	/* 8 bytes, no NUL on disk */
#define DNV_MIRROR_MAP_MAGIC		"DNVMIRMP"	/* 8 bytes, no NUL on disk */
#define DNV_MIRROR_MAJOR		1
#define DNV_MIRROR_MINOR		0
#define DNV_MIRROR_MAP_AREA_OFFSET	8192u	/* leg byte offset of the saved-map area */
#define DNV_MIRROR_MAP_HDR_SIZE		64u
#define DNV_MIRROR_MAP_BITS_PER_BLOCK	((DNV_MIRROR_SB_SIZE - DNV_MIRROR_MAP_HDR_SIZE) * 8u) /* 32256 */
#define DNV_MIRROR_MAP_COUNT		5	/* maps 0..3 = slots, map 4 = unverified */
#define DNV_MIRROR_MAP_UNVERIFIED	4
#define DNV_MIRROR_DATA_ALIGN		(1024u * 1024u)	/* data offset rounded up to 1 MiB */
/* What a create zeroes at the start of each leg's data area (DESIGN 7.1
 * step 3), before its first superblock. No field of the on-disk format:
 * nothing reads it back. */
#define DNV_MIRROR_CREATE_ZERO_BYTES	(1024u * 1024u)
#define DNV_MIRROR_NO_SOURCE		255

/* superblock flags, offset 80 */
#define DNV_SB_FLAG_ORDERLY_STOP	(1u << 0)
#define DNV_SB_FLAG_SAVED_MAPS		(1u << 1)
#define DNV_SB_FLAG_FORCED		(1u << 2)

/* member state in the on-disk member table (offset 128 + 32*slot + 16) */
enum dnv_sb_member_state {
	DNV_SB_MEMBER_EMPTY = 0,
	DNV_SB_MEMBER_HEALTHY = 1,
	DNV_SB_MEMBER_OUT = 2,
	DNV_SB_MEMBER_REMOVED = 3,
};

struct dnv_sb_member {
	struct spdk_uuid	uuid;	/* all-zero for an empty slot */
	uint8_t			state;	/* enum dnv_sb_member_state */
};

/*
 * Decoded superblock, host byte order. Field order follows DESIGN.md 3.2.
 * Encoding is little-endian; every reserved byte is written as zero.
 */
struct dnv_sb {
	uint16_t		major;
	uint16_t		minor;
	struct spdk_uuid	array_uuid;		/* 16 */
	struct spdk_uuid	leg_uuid;		/* 32: the leg this copy is on */
	uint64_t		term;			/* 48 */
	struct spdk_uuid	instance;		/* 56: random per start */
	uint64_t		generation;		/* 72 */
	uint32_t		flags;			/* 80 */
	uint32_t		block_size;		/* 84 */
	uint64_t		region_blocks;		/* 88 */
	uint64_t		data_offset_blocks;	/* 96 */
	uint64_t		data_blocks;		/* 104 */
	uint64_t		map_area_bytes;		/* 112 */
	uint8_t			resync_source;		/* 120, DNV_MIRROR_NO_SOURCE = none */
	struct dnv_sb_member	members[DNV_MIRROR_MAX_SLOTS];	/* 128 */
	struct {
		uint64_t	term;			/* 256 */
		uint64_t	generation;		/* 264 */
		uint8_t		left_out_mask;		/* 272: healthy slots the force left out */
	} forced;
	struct {
		uint64_t	term;			/* 288 */
		struct spdk_uuid instance;		/* 296 */
		uint64_t	generation;		/* 312 */
		uint8_t		maps_present;		/* 320: bit i = map i written */
	} saved;
};

/* Key order: term, then generation. Returns <0, 0, >0. */
int dnv_sb_key_cmp(const struct dnv_sb *a, const struct dnv_sb *b);

/* Healthy mask (bit i = slot i healthy) of a superblock's member table. */
uint8_t dnv_sb_healthy_mask(const struct dnv_sb *sb);

/* Slot whose member uuid equals uuid (empty slots never match), or -1. */
int dnv_sb_find_slot(const struct dnv_sb *sb, const struct spdk_uuid *uuid);

/*
 * True when a and b are "the same superblock" in the sense of DESIGN 3.2:
 * every field equal except leg_uuid, and except that the member entry of
 * a's own leg (resp. b's) may read REMOVED in its own copy. Used for the
 * fork check (same key, different superblock) and the clean-start check.
 */
bool dnv_sb_same(const struct dnv_sb *a, const struct dnv_sb *b);

/*
 * Encode sb into a 4096-byte buffer (crc computed, reserved bytes zero).
 * sb->major/minor are written as given (callers set DNV_MIRROR_MAJOR/MINOR).
 */
void dnv_sb_encode(const struct dnv_sb *sb, void *buf);

/*
 * Decode one 4096-byte slot.
 * Returns 0 when valid; -EINVAL for bad magic or bad CRC; -ENOTSUP when the
 * magic and CRC are right but the major version is larger than
 * DNV_MIRROR_MAJOR (DESIGN 3.2: "a mirror refuses a larger major version").
 */
int dnv_sb_decode(const void *buf, struct dnv_sb *out);

/*
 * dnv_sb_decode, and the reason of a refusal in why (why_len bytes, may be
 * NULL; set to "" for a valid slot): "no magic" (the eight magic bytes are
 * zero), "bad magic", "bad CRC (stored 0x..., computed 0x...)", "major
 * version <n> > 1" (the -ENOTSUP case) or "major version 0".
 */
int dnv_sb_check(const void *buf, struct dnv_sb *out, char *why, size_t why_len);

/* Name of a member state of the on-disk table: "empty", "healthy", "out",
 * "removed", or "unknown" for any other value. */
const char *dnv_sb_member_state_str(uint8_t state);

/* Slot index (0 = A, 1 = B) and leg block number of generation g. */
static inline uint32_t
dnv_sb_slot_of_gen(uint64_t g)
{
	return (uint32_t)(g % 2);
}

/*
 * Pick a leg's superblock from its two slots (8192 bytes: slot A then B):
 * the valid slot with the larger key (DESIGN 3.2).
 * Returns 0 and fills *out; -ENOENT when neither slot is valid; -ENOTSUP when
 * the chosen (largest-key) valid slot, or any valid-CRC slot, has a larger
 * major version (the leg is then refused as unreadable by this version).
 * Equal keys in both slots of one leg cannot happen by construction
 * (generations g and g+1 alternate slots); if seen, return -EEXIST (fork).
 */
int dnv_sb_pick(const void *buf8k, struct dnv_sb *out);

/*
 * dnv_sb_pick for a leg whose two slots were read one by one: slot_rc[i] is
 * 0 or the error of slot i's read. A slot whose read failed is unread: its
 * 4096 bytes in buf8k are overwritten with zeros, so that it counts as a slot
 * with no valid superblock, and the leg's superblock is the other slot's.
 * Returns -EIO when both reads failed, else dnv_sb_pick's result.
 */
int dnv_sb_pick_slots(void *buf8k, const int slot_rc[2], struct dnv_sb *out);

/* ------------------------------------------------------------------ */
/* Layout (DESIGN 3.1, 3.4, 7.1)                                       */
/* ------------------------------------------------------------------ */

/* Blocks of the saved-map area for n regions: 5 * ceil(n / 32256) + 1. */
uint64_t dnv_map_area_blocks(uint64_t region_count);

struct dnv_layout {
	uint32_t	block_size;		/* 4096 */
	uint64_t	region_blocks;
	uint64_t	region_count;
	uint64_t	data_blocks;		/* region_count * region_blocks */
	uint64_t	map_area_bytes;		/* dnv_map_area_blocks(region_count) * 4096 */
	uint64_t	data_offset_blocks;	/* roundup(8192 + map_area_bytes, 1 MiB) / 4096 */
};

/*
 * Compute the layout for legs whose smallest size is leg_blocks (of 4096 B).
 * region_bytes must be a non-zero multiple of 4096. want_data_bytes 0 means
 * "the largest whole number of regions that fits"; otherwise it must be a
 * whole number of regions and fit, or -EINVAL / -ENOSPC is returned.
 * Returns 0, -EINVAL (bad arguments), -ENOSPC (does not fit, or 0 regions).
 */
int dnv_layout_compute(uint64_t leg_blocks, uint64_t region_bytes,
		       uint64_t want_data_bytes, struct dnv_layout *out);

/*
 * The blocks (of 4096 B) a create zeroes at the start of each leg's data
 * area (DESIGN 7.1 step 3): DNV_MIRROR_CREATE_ZERO_BYTES, or the whole data
 * area when it is smaller (data_blocks).
 */
uint64_t dnv_create_zero_blocks(uint64_t data_blocks);

/* ------------------------------------------------------------------ */
/* The start rule (DESIGN 7.2 steps 2-6, 7.4)                          */
/* ------------------------------------------------------------------ */

/* One leg given to a start, after its two slots were read. */
struct dnv_start_leg {
	const char	*bdev_name;
	int		read_rc;	/* 0, or the error of the reads: both slots failed, or
					 * a read passed its deadline (refuses the start) */
	int		pick_rc;	/* dnv_sb_pick_slots() result */
	bool		slot_unread;	/* exactly one slot's read failed (dnv_sb_pick_slots) */
	struct dnv_sb	sb;		/* valid when pick_rc == 0 */
};

enum dnv_start_verdict {
	DNV_START_OK = 0,
	DNV_START_REFUSE_UNREADABLE,	/* read error, no valid sb, or larger major */
	DNV_START_REFUSE_FOREIGN,	/* a leg has another array's UUID */
	DNV_START_REFUSE_REMOVED,	/* a leg's own sb marks it removed, or it is no member of S */
	DNV_START_REFUSE_DUPLICATE,	/* two given legs carry the same leg UUID */
	DNV_START_REFUSE_TERM,		/* given term < newest term on the legs, or, for a
					 * forced start, not larger than it (a forced start
					 * needs a fresh term; DESIGN_ISSUES.md 15) */
	DNV_START_REFUSE_FORK,		/* same key as S, different superblock */
	DNV_START_REFUSE_MISSING,	/* the rule: a slot S calls healthy is not given */
	DNV_START_REFUSE_NO_HEALTHY,	/* forced start, but no given leg is healthy in S */
	DNV_START_REFUSE_GEOMETRY,	/* block size / region / offsets differ among legs */
	DNV_START_REFUSE_SLOT_UNREAD,	/* a leg the start would keep healthy has a slot that
					 * was not read (DESIGN_ISSUES.md 25) */
	DNV_START_REFUSE_FLOOR,		/* the newest given superblock is below min_term */
};

struct dnv_start_input {
	const struct dnv_start_leg	*legs;
	int				nlegs;		/* 1..DNV_MIRROR_MAX_SLOTS */
	uint64_t			term;		/* the start's term */
	bool				force;
	struct spdk_uuid		new_instance;	/* chosen by the caller (random) */
	bool				has_uuid;	/* the caller names the array: */
	struct spdk_uuid		uuid;		/* every given leg must carry it */
	uint64_t			min_term;	/* the floor of an ordinary start, 0 = none */
};

struct dnv_start_result {
	enum dnv_start_verdict	verdict;
	int			bad_leg;		/* index into legs[] for leg-specific refusals, else -1 */
	uint8_t			missing_mask;		/* REFUSE_MISSING: slots of S healthy but not given */
	struct spdk_uuid	missing_uuids[DNV_MIRROR_MAX_SLOTS];
	int			nmissing;
	int			s_leg;			/* index of the leg holding S */
	struct dnv_sb		S;			/* newest superblock */
	bool			clean;			/* DESIGN 7.2 step 5 (always false when forced) */
	int			leg_slot[DNV_MIRROR_MAX_SLOTS];	/* slot of each given leg in S */
	uint8_t			healthy_mask;		/* healthy set of the start superblock */
	uint8_t			given_out_mask;		/* given legs that are out in the start sb */
	struct dnv_sb		start_sb;		/* the start superblock to write (leg_uuid unset) */
};

/*
 * Apply DESIGN 7.2 steps 2 to 6 (and 7.4 when force). Pure. Fills *res and
 * returns 0 for DNV_START_OK, -EPERM-like negative errno otherwise
 * (-EIO unreadable or a slot not read, -EINVAL foreign/duplicate/geometry,
 * -ENOENT removed, -ESTALE term, -EEXIST fork, -EAGAIN missing, -ENODEV no
 * healthy, -ERANGE below the floor).
 * A forced start is refused with -ESTALE unless in->term is strictly
 * larger than every term on the given legs (DESIGN_ISSUES.md 15).
 *
 * With in->has_uuid the start's array is in->uuid: the first given leg of
 * another array is refused (FOREIGN), whatever the other legs carry. Without
 * it, the array is the one most given legs carry.
 *
 * An ordinary start with in->min_term set is refused (FLOOR, no leg named)
 * when S, the newest given superblock, has a term below it; a forced start
 * ignores the floor. The refusals that name a leg for what its superblock
 * says come first.
 *
 * A given leg with slot_unread whose slot the start would keep healthy is
 * refused (SLOT_UNREAD), unless the start is forced and keeps that leg
 * healthy alone (DESIGN 7.2 step 2, 7.4; DESIGN_ISSUES.md 25).
 *
 * The start superblock: term = in->term, instance = in->new_instance,
 * generation = S.generation + 1, S's member table with every given leg that
 * S does not call healthy set OUT (and, when forced, every healthy slot of S
 * that is not given set OUT and recorded in forced.left_out_mask with
 * forced.term = in->term, forced.generation = the start sb's generation and
 * DNV_SB_FLAG_FORCED set), ORDERLY_STOP and SAVED_MAPS cleared, saved record
 * zeroed, resync_source = lowest healthy slot when not clean, else
 * DNV_MIRROR_NO_SOURCE. Geometry fields copied from S.
 */
int dnv_start_decide(const struct dnv_start_input *in, struct dnv_start_result *res);

/* Human-readable verdict name, for error messages. */
const char *dnv_start_verdict_str(enum dnv_start_verdict v);

/*
 * The checks of an accepted start's layout against its legs (DESIGN 3.1,
 * 3.4), made after dnv_start_decide by the start and by its dry run alike:
 * S's geometry, the room for the saved-map area before the data, and each
 * given leg's slot and size. leg_blocks[i] is the size of given leg i in
 * 4096-byte blocks, leg_names[i] its bdev name. Pure. Returns 0, or -EINVAL
 * with the message of the refusal in msg ("start refused: ...") and the
 * index of the leg it names in *bad_leg (-1 for none).
 */
int dnv_start_layout_check(const struct dnv_start_result *res, const uint64_t *leg_blocks,
			   const char *const *leg_names, int nlegs, int *bad_leg, char *msg,
			   size_t len);

/* ------------------------------------------------------------------ */
/* Saved-map area (DESIGN 3.4)                                         */
/* ------------------------------------------------------------------ */

/*
 * Map block header (64 bytes, little-endian):
 *   0  magic "DNVMIRMP" (8)
 *   8  term (8)
 *  16  instance (16)
 *  32  generation (8)
 *  40  map number (2): 0..4 for maps, 0xFFFF for the positions block
 *  42  reserved (2)
 *  44  block number within the map (4)
 *  48  number of regions covered by this block (4)
 *  52  CRC32C of the whole 4096-byte block with this field zero (4)
 *  56  reserved (8)
 * then 4032 bytes of bitmap: bit j of byte k = region
 * (block_number * 32256 + k*8 + j) of that map.
 *
 * Area layout, in blocks from the start of the area (leg byte 8192):
 *   map m, block b  at  m * blocks_per_map + b    (m = 0..4)
 *   positions block at  5 * blocks_per_map
 * where blocks_per_map = ceil(region_count / 32256).
 *
 * Positions block payload (after the 64-byte header, little-endian):
 *   64  fill position per slot (4 x 8): next region the copy/compare loop would visit
 *   96  fill mode per slot (4 x 1): 0 none, 1 catch-up, 2 compare, 3 copy
 *  100  resync active (1), resync source slot (1), reserved (2)
 *  104  resync position (8)
 *  112  maps present mask (1), reserved, rest zero
 */
#define DNV_MAP_POSITIONS_ID	0xFFFFu

struct dnv_map_key {
	uint64_t		term;
	struct spdk_uuid	instance;
	uint64_t		generation;
};

struct dnv_map_positions {
	uint64_t	fill_pos[DNV_MIRROR_MAX_SLOTS];
	uint8_t		fill_mode[DNV_MIRROR_MAX_SLOTS];
	uint8_t		resync_active;
	uint8_t		resync_source;
	uint64_t	resync_pos;
	uint8_t		maps_present;
};

uint64_t dnv_map_blocks_per_map(uint64_t region_count);

/*
 * Encode block b of map m (0..4) into buf (4096 bytes) from a bitmap given as
 * an array of uint64_t words (bit i of the whole map = region i; words read
 * with plain loads, the caller makes sure nobody changes them meanwhile or
 * accepts a snapshot). A NULL bitmap encodes all zeros.
 */
void dnv_map_encode_block(const struct dnv_map_key *key, uint16_t map, uint32_t block,
			  uint64_t region_count, const uint64_t *words, void *buf);

/*
 * Decode and check block b of map m from buf into the bitmap words (sets the
 * bits of that block's range, clears nothing else). Returns 0 when the magic,
 * key, map number, block number, region count and CRC all match; -EINVAL
 * otherwise (the caller then ignores every saved map, DESIGN 3.4).
 */
int dnv_map_decode_block(const struct dnv_map_key *key, uint16_t map, uint32_t block,
			 uint64_t region_count, const void *buf, uint64_t *words);

void dnv_map_encode_positions(const struct dnv_map_key *key,
			      const struct dnv_map_positions *pos, void *buf);
int dnv_map_decode_positions(const struct dnv_map_key *key, const void *buf,
			     struct dnv_map_positions *pos);

/* Key of a superblock (its term, instance, generation). */
void dnv_map_key_from_sb(const struct dnv_sb *sb, struct dnv_map_key *key);

/* ------------------------------------------------------------------ */
/* The answer of dnv_mirror_read_superblock (DESIGN 13)                */
/* ------------------------------------------------------------------ */

struct spdk_json_write_ctx;

/*
 * Write {"bdev": bdev, "slots": [slot A, slot B]} for the first 8 KiB of a
 * bdev (dnv_mirror_sbjson.c, pure). A slot that dnv_sb_check accepts
 * carries "slot", "valid": true and its decoded fields; any other
 * {"slot", "valid": false, "reason", "unsupported"}, "unsupported" true for
 * the -ENOTSUP case. Bit i of unread_mask marks slot i as one whose read
 * failed: {"slot", "valid": false, "reason": "read error", "unsupported":
 * false, "unread": true}, its bytes not looked at. Every other slot ends
 * with "unread": false.
 */
void dnv_sb_write_answer(struct spdk_json_write_ctx *w, const char *bdev, const void *buf8k,
			 uint8_t unread_mask);

#ifdef __cplusplus
}
#endif

#endif /* DNV_MIRROR_FORMAT_H */
