/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * The answer of dnv_mirror_read_superblock (DESIGN 13): a bdev's two
 * superblock slots, each decoded by dnv_sb_check (DESIGN 3.2), as JSON.
 *
 * Pure code: no IO, no threads, no allocation; it writes into the JSON
 * writer it is given and calls only the format code and SPDK's JSON writer.
 * The field names are those of the decoder of the mirror harness
 * (mirror/test/harness/sbdecode.py, whose answer_of builds the same
 * object from the same bytes) and of dnv_mirror_get.
 */

#include "dnv_mirror_format.h"

#include "spdk/json.h"
#include "spdk/uuid.h"

/* The reason text of dnv_sb_check, with room. */
#define DNV_SB_WHY_LEN	96

static void
dnv_sbjson_uuid_or_null(struct spdk_json_write_ctx *w, const char *name,
			const struct spdk_uuid *u)
{
	if (spdk_uuid_is_null(u)) {
		spdk_json_write_named_null(w, name);
	} else {
		spdk_json_write_named_uuid(w, name, u);
	}
}

static void
dnv_sbjson_members(struct spdk_json_write_ctx *w, const struct dnv_sb *sb)
{
	int i;

	spdk_json_write_named_array_begin(w, "members");
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		spdk_json_write_object_begin(w);
		spdk_json_write_named_int32(w, "slot", i);
		/* An empty slot carries the null UUID: null, as in dnv_mirror_get. */
		dnv_sbjson_uuid_or_null(w, "uuid", &sb->members[i].uuid);
		spdk_json_write_named_string(w, "state",
					     dnv_sb_member_state_str(sb->members[i].state));
		spdk_json_write_object_end(w);
	}
	spdk_json_write_array_end(w);
}

/* One slot: index, validity, and the decoded fields or the reason. */
static void
dnv_sbjson_slot(struct spdk_json_write_ctx *w, int index, const void *buf, bool unread)
{
	char why[DNV_SB_WHY_LEN];
	struct dnv_sb sb;
	int rc, own;

	spdk_json_write_object_begin(w);
	spdk_json_write_named_int32(w, "slot", index);
	if (unread) {
		/* DESIGN 13, DESIGN_ISSUES.md 25: the read of this slot failed; it
		 * may hold the leg's newest superblock. */
		spdk_json_write_named_bool(w, "valid", false);
		spdk_json_write_named_string(w, "reason", "read error");
		spdk_json_write_named_bool(w, "unsupported", false);
		spdk_json_write_named_bool(w, "unread", true);
		spdk_json_write_object_end(w);
		return;
	}
	rc = dnv_sb_check(buf, &sb, why, sizeof(why));
	spdk_json_write_named_bool(w, "valid", rc == 0);
	if (rc != 0) {
		spdk_json_write_named_string(w, "reason", why);
		/* The magic and the CRC are right but the major version is
		 * larger: the slot may hold the leg's newest superblock, which
		 * this version cannot read (dnv_sb_pick refuses the leg). */
		spdk_json_write_named_bool(w, "unsupported", rc == -ENOTSUP);
		spdk_json_write_named_bool(w, "unread", false);
		spdk_json_write_object_end(w);
		return;
	}

	spdk_json_write_named_uint32(w, "major", sb.major);
	spdk_json_write_named_uint32(w, "minor", sb.minor);
	spdk_json_write_named_uuid(w, "array_uuid", &sb.array_uuid);
	spdk_json_write_named_uuid(w, "leg_uuid", &sb.leg_uuid);
	/* The leg's own slot in its member table and its state there. */
	own = dnv_sb_find_slot(&sb, &sb.leg_uuid);
	if (own < 0) {
		spdk_json_write_named_null(w, "own_slot");
		spdk_json_write_named_null(w, "own_state");
	} else {
		spdk_json_write_named_int32(w, "own_slot", own);
		spdk_json_write_named_string(w, "own_state",
					     dnv_sb_member_state_str(sb.members[own].state));
	}
	spdk_json_write_named_uint64(w, "term", sb.term);
	spdk_json_write_named_uuid(w, "instance", &sb.instance);
	spdk_json_write_named_uint64(w, "generation", sb.generation);
	spdk_json_write_named_uint32(w, "flags", sb.flags);
	spdk_json_write_named_bool(w, "orderly_stop", (sb.flags & DNV_SB_FLAG_ORDERLY_STOP) != 0);
	spdk_json_write_named_bool(w, "saved_maps", (sb.flags & DNV_SB_FLAG_SAVED_MAPS) != 0);
	spdk_json_write_named_bool(w, "forced", (sb.flags & DNV_SB_FLAG_FORCED) != 0);
	spdk_json_write_named_uint32(w, "block_size", sb.block_size);
	spdk_json_write_named_uint64(w, "region_blocks", sb.region_blocks);
	spdk_json_write_named_uint64(w, "data_offset_blocks", sb.data_offset_blocks);
	spdk_json_write_named_uint64(w, "data_blocks", sb.data_blocks);
	spdk_json_write_named_uint64(w, "map_area_bytes", sb.map_area_bytes);
	if (sb.resync_source == DNV_MIRROR_NO_SOURCE) {
		spdk_json_write_named_null(w, "resync_source");
	} else {
		spdk_json_write_named_uint32(w, "resync_source", sb.resync_source);
	}
	dnv_sbjson_members(w, &sb);

	/* DESIGN 7.4: all zero when no forced start is in the lineage. */
	spdk_json_write_named_object_begin(w, "forced_start");
	spdk_json_write_named_uint64(w, "term", sb.forced.term);
	spdk_json_write_named_uint64(w, "generation", sb.forced.generation);
	spdk_json_write_named_uint32(w, "left_out_mask", sb.forced.left_out_mask);
	spdk_json_write_object_end(w);

	/* DESIGN 3.4: the orderly stop that wrote the saved maps. */
	spdk_json_write_named_object_begin(w, "saved");
	spdk_json_write_named_uint64(w, "term", sb.saved.term);
	spdk_json_write_named_uuid(w, "instance", &sb.saved.instance);
	spdk_json_write_named_uint64(w, "generation", sb.saved.generation);
	spdk_json_write_named_uint32(w, "maps_present", sb.saved.maps_present);
	spdk_json_write_object_end(w);

	spdk_json_write_named_bool(w, "unread", false);
	spdk_json_write_object_end(w);
}

void
dnv_sb_write_answer(struct spdk_json_write_ctx *w, const char *bdev, const void *buf8k,
		    uint8_t unread_mask)
{
	const uint8_t *p = buf8k;
	int i;

	spdk_json_write_object_begin(w);
	spdk_json_write_named_string(w, "bdev", bdev);
	/* Always both slots, A then B (DESIGN 3.1). */
	spdk_json_write_named_array_begin(w, "slots");
	for (i = 0; i < 2; i++) {
		dnv_sbjson_slot(w, i, p + (size_t)i * DNV_MIRROR_SB_SIZE,
				(unread_mask & (1u << i)) != 0);
	}
	spdk_json_write_array_end(w);
	spdk_json_write_object_end(w);
}
