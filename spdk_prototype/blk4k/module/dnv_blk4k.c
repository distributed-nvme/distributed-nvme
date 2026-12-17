/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_blk4k: the bdev module, the adapter registry, the geometry and its
 * refusals, create, the base's events, delete and destruct
 * (blk4k/design/DESIGN.md 1, 2, 3, 5, 6).
 *
 * Everything here runs on the app thread (DESIGN 2): the RPC handlers call
 * it there, the base is opened there so its events come there, and the bdev
 * layer calls destruct there. So the registry and each adapter's control
 * fields need no lock; what the IO path reads is written before the bdev is
 * registered and stays until destruct's callback.
 */

#include "spdk/stdinc.h"
#include "spdk/bdev.h"
#include "spdk/bdev_module.h"
#include "spdk/likely.h"
#include "spdk/log.h"
#include "spdk/string.h"
#include "spdk/thread.h"
#include "spdk/util.h"
#include "spdk/uuid.h"

#include "dnv_blk4k_internal.h"

SPDK_LOG_REGISTER_COMPONENT(dnv_blk4k)

static TAILQ_HEAD(, dnv_blk4k) g_blk4ks = TAILQ_HEAD_INITIALIZER(g_blk4ks);
static char g_product_name[] = "dnv_blk4k";
static const struct spdk_bdev_fn_table g_dnv_blk4k_fn_table;

static void dnv_blk4k_fmt(char *msg, size_t len, const char *fmt, ...)
__attribute__((format(printf, 3, 4)));

static void
dnv_blk4k_fmt(char *msg, size_t len, const char *fmt, ...)
{
	va_list ap;

	if (msg == NULL || len == 0) {
		return;
	}
	va_start(ap, fmt);
	vsnprintf(msg, len, fmt, ap);
	va_end(ap);
}

/* ------------------------------------------------------------------ */
/* Registry and strings                                                */
/* ------------------------------------------------------------------ */

struct dnv_blk4k *
dnv_blk4k_find(const char *name)
{
	struct dnv_blk4k *b;

	DNV_BLK4K_ASSERT_APP();
	if (name == NULL) {
		return NULL;
	}
	TAILQ_FOREACH(b, &g_blk4ks, link) {
		if (strcmp(b->name, name) == 0) {
			return b;
		}
	}
	return NULL;
}

struct dnv_blk4k *
dnv_blk4k_first(void)
{
	DNV_BLK4K_ASSERT_APP();
	return TAILQ_FIRST(&g_blk4ks);
}

struct dnv_blk4k *
dnv_blk4k_next(struct dnv_blk4k *b)
{
	return TAILQ_NEXT(b, link);
}

const char *
dnv_blk4k_state_str(const struct dnv_blk4k *b)
{
	return b->deleting ? "deleting" : "online";
}

/* ------------------------------------------------------------------ */
/* Geometry (DESIGN 3.1, 3.2)                                           */
/* ------------------------------------------------------------------ */

/* A preferred size or alignment of v base blocks, in adapter blocks: v / F
 * when F divides it, 1 when v divides F (every adapter block meets it), else
 * no hint (DESIGN 3.2, last row). */
static uint32_t
dnv_blk4k_scale_hint(uint32_t v, uint32_t f)
{
	if (v == 0) {
		return 0;
	}
	if (v % f == 0) {
		return v / f;
	}
	return f % v == 0 ? 1 : 0;
}

int
dnv_blk4k_geometry(const struct spdk_bdev *base, struct spdk_bdev *out, char *msg, size_t len)
{
	const uint32_t f = DNV_BLK4K_FACTOR;
	const char *name = base->name != NULL ? base->name : "the base";
	uint32_t bs = spdk_bdev_get_block_size(base);
	uint64_t num = spdk_bdev_get_num_blocks(base);
	uint32_t w, segs;
	uint64_t child;

	/* DESIGN 3.1: 512-byte blocks, no metadata, no DIF, not zoned. */
	if (bs != DNV_BLK4K_BASE_BLOCK_SIZE) {
		dnv_blk4k_fmt(msg, len, "%s has %u-byte blocks; dnv_blk4k takes a base of %u-byte "
			      "blocks", name, bs, DNV_BLK4K_BASE_BLOCK_SIZE);
		return -EINVAL;
	}
	if (spdk_bdev_get_md_size(base) != 0 || spdk_bdev_get_dif_type(base) != SPDK_DIF_DISABLE) {
		dnv_blk4k_fmt(msg, len, "%s has per-block metadata or DIF, which dnv_blk4k does not "
			      "carry", name);
		return -EINVAL;
	}
	if (base->zoned) {
		dnv_blk4k_fmt(msg, len, "%s is a zoned bdev; dnv_blk4k takes none", name);
		return -EINVAL;
	}
	if (num < f) {
		dnv_blk4k_fmt(msg, len, "%s has %" PRIu64 " blocks of %u bytes, less than one block of "
			      "%u bytes", name, num, bs, DNV_BLK4K_BLOCK_SIZE);
		return -EINVAL;
	}
	if (!dnv_blk4k_native(base, SPDK_BDEV_IO_TYPE_READ) ||
	    !dnv_blk4k_native(base, SPDK_BDEV_IO_TYPE_WRITE)) {
		dnv_blk4k_fmt(msg, len, "%s lacks native read or write", name);
		return -ENOTSUP;
	}

	/* DESIGN 3.2: every limit divided by F; refused where it cannot be. */
	if (base->max_rw_size != 0 && base->max_rw_size < f) {
		dnv_blk4k_fmt(msg, len, "%s takes at most %u blocks per read or write, less than one "
			      "%u-byte block", name, base->max_rw_size, DNV_BLK4K_BLOCK_SIZE);
		return -EINVAL;
	}
	if (base->optimal_io_boundary % f != 0) {
		dnv_blk4k_fmt(msg, len, "%s has an IO boundary of %u blocks, not a multiple of %u: "
			      "it would cut a %u-byte block", name, base->optimal_io_boundary, f,
			      DNV_BLK4K_BLOCK_SIZE);
		return -EINVAL;
	}
	w = base->write_unit_size != 0 ? base->write_unit_size : 1;
	if (base->split_on_write_unit && w % f != 0) {
		dnv_blk4k_fmt(msg, len, "%s splits writes at a write unit of %u blocks, not a "
			      "multiple of %u", name, w, f);
		return -EINVAL;
	}
	/* Unmap's and Write Zeroes' limits count only when the base has the
	 * type natively (bdev_nvme reports the drive's Unmap limits even
	 * without Dataset Management). */
	if (dnv_blk4k_native(base, SPDK_BDEV_IO_TYPE_UNMAP) && base->max_unmap != 0 &&
	    base->max_unmap_segments != 0 && base->max_unmap < f) {
		dnv_blk4k_fmt(msg, len, "%s unmaps at most %u blocks per range, less than one "
			      "%u-byte block", name, base->max_unmap, DNV_BLK4K_BLOCK_SIZE);
		return -EINVAL;
	}
	if (dnv_blk4k_native(base, SPDK_BDEV_IO_TYPE_WRITE_ZEROES) && base->max_write_zeroes != 0 &&
	    base->max_write_zeroes < f) {
		dnv_blk4k_fmt(msg, len, "%s zeroes at most %u blocks per command, less than one "
			      "%u-byte block", name, base->max_write_zeroes, DNV_BLK4K_BLOCK_SIZE);
		return -EINVAL;
	}
	/* A split child of the adapter must reach 4096 bytes: from iovecs of
	 * 512 bytes, which the bare base takes one by one, that needs 8
	 * segments; from pieces cut at the segment size, 4096 / size of them.
	 * The layer builds a child from at most SPDK_BDEV_IO_NUM_CHILD_IOV (32)
	 * iovecs (DESIGN 3.2). */
	segs = SPDK_BDEV_IO_NUM_CHILD_IOV;
	if (base->max_num_segments != 0) {
		segs = spdk_min(base->max_num_segments, segs);
	}
	child = base->max_segment_size != 0 ? (uint64_t)base->max_segment_size * segs : UINT64_MAX;
	if (segs < f || child < DNV_BLK4K_BLOCK_SIZE) {
		/* The message names the count that applies (the base's, or the
		 * layer's 32 when the base sets none or more) and the size. */
		char size[48] = "";
		char why[96];

		if (base->max_segment_size != 0) {
			snprintf(size, sizeof(size), " of at most %u bytes", base->max_segment_size);
		}
		if (child < DNV_BLK4K_BLOCK_SIZE) {
			snprintf(why, sizeof(why), ", %" PRIu64 " bytes: less than one %u-byte block",
				 child, DNV_BLK4K_BLOCK_SIZE);
		} else {
			snprintf(why, sizeof(why), ": a %u-byte block of %u-byte iovecs needs %u",
				 DNV_BLK4K_BLOCK_SIZE, DNV_BLK4K_BASE_BLOCK_SIZE, f);
		}
		dnv_blk4k_fmt(msg, len, "%s takes at most %u segments%s%s per IO%s", name, segs,
			      segs != base->max_num_segments ? " (the bdev layer's limit per split IO)" :
			      "", size, why);
		return -EINVAL;
	}

	out->blocklen = DNV_BLK4K_BLOCK_SIZE;
	out->blockcnt = num / f;
	out->phys_blocklen = DNV_BLK4K_BLOCK_SIZE;
	out->write_cache = base->write_cache;
	out->required_alignment = base->required_alignment;
	out->numa = base->numa;
	out->max_rw_size = base->max_rw_size / f;
	out->optimal_io_boundary = base->optimal_io_boundary / f;
	out->split_on_optimal_io_boundary = base->optimal_io_boundary != 0 &&
					    base->split_on_optimal_io_boundary;
	if (w % f == 0) {
		out->write_unit_size = w / f;
		out->split_on_write_unit = base->split_on_write_unit;
	} else {
		out->write_unit_size = 1;
		out->split_on_write_unit = 0;
	}
	if (dnv_blk4k_native(base, SPDK_BDEV_IO_TYPE_UNMAP)) {
		out->max_unmap = base->max_unmap / f;
		out->max_unmap_segments = base->max_unmap_segments;
	} else {
		out->max_unmap = 0;
		out->max_unmap_segments = 0;
	}
	out->max_write_zeroes = dnv_blk4k_native(base, SPDK_BDEV_IO_TYPE_WRITE_ZEROES) ?
				base->max_write_zeroes / f : 0;
	out->max_copy = 0;
	out->max_segment_size = base->max_segment_size;
	out->max_num_segments = base->max_num_segments;
	out->preferred_write_alignment = dnv_blk4k_scale_hint(base->preferred_write_alignment, f);
	out->preferred_write_granularity = dnv_blk4k_scale_hint(base->preferred_write_granularity, f);
	out->optimal_write_size = dnv_blk4k_scale_hint(base->optimal_write_size, f);
	out->preferred_unmap_alignment = dnv_blk4k_scale_hint(base->preferred_unmap_alignment, f);
	out->preferred_unmap_granularity = dnv_blk4k_scale_hint(base->preferred_unmap_granularity, f);
	out->acwu = 0;
	out->reset_io_drain_timeout = 0;
	return 0;
}

/* ------------------------------------------------------------------ */
/* The base's events (DESIGN 5)                                         */
/* ------------------------------------------------------------------ */

static void
dnv_blk4k_base_removed(struct dnv_blk4k *b)
{
	if (b->base_removed) {
		return;
	}
	b->base_removed = true;
	SPDK_NOTICELOG("adapter %s: base %s removed%s\n", b->name, b->base_name,
		       b->deleting ? "" : "; unregistering the adapter");
	if (!b->deleting) {
		/* As passthru: the adapter goes with its base. */
		b->deleting = true;
		spdk_bdev_unregister(&b->bdev, NULL, NULL);
	}
}

static void
dnv_blk4k_base_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *event_ctx)
{
	struct dnv_blk4k *b = event_ctx;

	DNV_BLK4K_ASSERT_APP();
	switch (type) {
	case SPDK_BDEV_EVENT_REMOVE:
		dnv_blk4k_base_removed(b);
		break;
	case SPDK_BDEV_EVENT_RESIZE:
		/* The size is fixed at create (DESIGN 5). */
		SPDK_NOTICELOG("adapter %s: base %s changed size; ignored\n", b->name, b->base_name);
		break;
	default:
		SPDK_NOTICELOG("adapter %s: base %s: event %d ignored\n", b->name, b->base_name, type);
		break;
	}
}

/* ------------------------------------------------------------------ */
/* Delete and destruct (DESIGN 6)                                       */
/* ------------------------------------------------------------------ */

static void
dnv_blk4k_free(struct dnv_blk4k *b)
{
	free(b->base_name);
	free(b->name);
	free(b);
}

/* The io_device is gone: no channel is left (DESIGN 6). */
static void
dnv_blk4k_io_device_unregistered(void *io_device)
{
	struct dnv_blk4k *b = io_device;
	struct dnv_blk4k_waiter *w;

	DNV_BLK4K_ASSERT_APP();
	/* Close last: every base channel has been put. */
	if (b->base_desc != NULL) {
		spdk_bdev_close(b->base_desc);
		b->base_desc = NULL;
	}
	TAILQ_REMOVE(&g_blk4ks, b, link);
	SPDK_NOTICELOG("adapter %s: deleted\n", b->name);
	while ((w = TAILQ_FIRST(&b->waiters)) != NULL) {
		TAILQ_REMOVE(&b->waiters, w, link);
		w->cb(w->cb_arg, 0, NULL);
		free(w);
	}
	spdk_bdev_destruct_done(&b->bdev, 0);
	dnv_blk4k_free(b);
}

/* After a delete, a REMOVE of the base, or at shutdown: the layer calls it
 * once the last descriptor of the adapter is closed. */
static int
dnv_blk4k_destruct(void *ctx)
{
	struct dnv_blk4k *b = ctx;

	DNV_BLK4K_ASSERT_APP();
	b->deleting = true;
	spdk_io_device_unregister(b, dnv_blk4k_io_device_unregistered);
	return 1;
}

static void
dnv_blk4k_probe_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
}

void
dnv_blk4k_delete(const char *name, dnv_blk4k_done_cb cb, void *cb_arg)
{
	struct dnv_blk4k *b;
	struct dnv_blk4k_waiter *w;
	struct spdk_bdev_desc *desc;
	char msg[DNV_BLK4K_MSG_LEN];
	int rc;

	DNV_BLK4K_ASSERT_APP();
	b = dnv_blk4k_find(name);
	if (b == NULL) {
		snprintf(msg, sizeof(msg), "no adapter named %s", name != NULL ? name : "(none)");
		cb(cb_arg, -ENODEV, msg);
		return;
	}
	w = calloc(1, sizeof(*w));
	if (w == NULL) {
		cb(cb_arg, -ENOMEM, NULL);
		return;
	}
	w->cb = cb;
	w->cb_arg = cb_arg;
	if (!b->deleting) {
		/* DESIGN 6: no call reads a claim; a write open of a claimed bdev
		 * fails with -EPERM. Check and unregister in one step. */
		rc = spdk_bdev_open_ext(b->name, true, dnv_blk4k_probe_event, NULL, &desc);
		if (rc == -EPERM) {
			free(w);
			snprintf(msg, sizeof(msg), "adapter %s is claimed (an lvol store or another "
				 "module is on it); unload that first", b->name);
			cb(cb_arg, -EBUSY, msg);
			return;
		}
		if (rc != 0 && rc != -ENODEV) {
			free(w);
			snprintf(msg, sizeof(msg), "cannot open adapter %s: %s", b->name,
				 spdk_strerror(-rc));
			cb(cb_arg, rc, msg);
			return;
		}
		b->deleting = true;
		if (rc == 0) {
			spdk_bdev_close(desc);
			SPDK_NOTICELOG("adapter %s: deleting\n", b->name);
			spdk_bdev_unregister(&b->bdev, NULL, NULL);
		}
		/* -ENODEV: the bdev layer unregisters it already; destruct
		 * follows. */
	}
	TAILQ_INSERT_TAIL(&b->waiters, w, link);
}

/* ------------------------------------------------------------------ */
/* Create (DESIGN 6)                                                    */
/* ------------------------------------------------------------------ */

static void
dnv_blk4k_unregistered_free(void *io_device)
{
	dnv_blk4k_free(io_device);
}

/* DESIGN 3.1: the UUID given, else one derived from the base's. */
static void
dnv_blk4k_set_uuid(struct dnv_blk4k *b, const struct dnv_blk4k_create_args *a)
{
	struct spdk_uuid ns;
	int rc;

	if (a->has_uuid) {
		spdk_uuid_copy(&b->bdev.uuid, &a->uuid);
		return;
	}
	rc = spdk_uuid_parse(&ns, DNV_BLK4K_NS_UUID);
	if (rc == 0) {
		rc = spdk_uuid_generate_sha1(&b->bdev.uuid, &ns, (const char *)&b->base->uuid,
					     sizeof(struct spdk_uuid));
	}
	if (rc != 0) {
		/* The layer generates a random one at registration. */
		SPDK_WARNLOG("adapter %s: no UUID derived from base %s: %s\n", b->name, b->base_name,
			     spdk_strerror(-rc));
		memset(&b->bdev.uuid, 0, sizeof(b->bdev.uuid));
	}
}

int
dnv_blk4k_create(const struct dnv_blk4k_create_args *a, struct dnv_blk4k **out, char *msg,
		 size_t msg_len)
{
	struct spdk_bdev_claim_opts opts;
	struct dnv_blk4k *b;
	int rc;

	DNV_BLK4K_ASSERT_APP();
	if (a->name == NULL || a->name[0] == '\0') {
		dnv_blk4k_fmt(msg, msg_len, "an adapter needs a name");
		return -EINVAL;
	}
	if (a->base == NULL || a->base[0] == '\0') {
		dnv_blk4k_fmt(msg, msg_len, "an adapter needs a base bdev");
		return -EINVAL;
	}
	if (dnv_blk4k_find(a->name) != NULL || spdk_bdev_get_by_name(a->name) != NULL) {
		dnv_blk4k_fmt(msg, msg_len, "a bdev named %s exists", a->name);
		return -EEXIST;
	}
	if (spdk_bdev_get_by_name(a->base) == NULL) {
		dnv_blk4k_fmt(msg, msg_len, "no bdev named %s", a->base);
		return -ENODEV;
	}

	b = calloc(1, sizeof(*b));
	if (b == NULL) {
		dnv_blk4k_fmt(msg, msg_len, "out of memory");
		return -ENOMEM;
	}
	b->name = strdup(a->name);
	b->base_name = strdup(a->base);
	if (b->name == NULL || b->base_name == NULL) {
		dnv_blk4k_free(b);
		dnv_blk4k_fmt(msg, msg_len, "out of memory");
		return -ENOMEM;
	}
	TAILQ_INIT(&b->waiters);
	b->factor = DNV_BLK4K_FACTOR;

	rc = spdk_bdev_open_ext(a->base, true, dnv_blk4k_base_event, b, &b->base_desc);
	if (rc != 0) {
		b->base_desc = NULL;
		dnv_blk4k_fmt(msg, msg_len, "cannot open %s for writing: %s", a->base,
			      spdk_strerror(-rc));
		dnv_blk4k_free(b);
		return rc;
	}
	b->base = spdk_bdev_desc_get_bdev(b->base_desc);

	/* DESIGN 6: READ_MANY_WRITE_ONE, dropped when the descriptor closes. */
	spdk_bdev_claim_opts_init(&opts, sizeof(opts));
	snprintf(opts.name, sizeof(opts.name), "dnv_blk4k %s", b->name);
	rc = spdk_bdev_module_claim_bdev_desc(b->base_desc, SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE, &opts,
					      &dnv_blk4k_if);
	if (rc != 0) {
		dnv_blk4k_fmt(msg, msg_len, "cannot claim %s: %s", a->base, spdk_strerror(-rc));
		goto fail;
	}

	rc = dnv_blk4k_geometry(b->base, &b->bdev, msg, msg_len);
	if (rc != 0) {
		goto fail;
	}
	b->base_block_size = spdk_bdev_get_block_size(b->base);
	b->base_num_blocks = spdk_bdev_get_num_blocks(b->base);

	b->bdev.name = b->name;
	b->bdev.product_name = g_product_name;
	dnv_blk4k_set_uuid(b, a);
	b->bdev.ctxt = b;
	b->bdev.fn_table = &g_dnv_blk4k_fn_table;
	b->bdev.module = &dnv_blk4k_if;

	TAILQ_INSERT_TAIL(&g_blk4ks, b, link);
	/* Before the bdev: an examine of the new bdev could send IO during its
	 * registration (DESIGN 6). */
	spdk_io_device_register(b, dnv_blk4k_ch_create, dnv_blk4k_ch_destroy,
				sizeof(struct dnv_blk4k_channel), b->name);

	rc = spdk_bdev_register(&b->bdev);
	if (rc != 0) {
		dnv_blk4k_fmt(msg, msg_len, "cannot register bdev %s: %s", b->name, spdk_strerror(-rc));
		SPDK_ERRLOG("adapter %s: %s\n", b->name, msg != NULL ? msg : "");
		if (spdk_bdev_get_by_name(b->name) == &b->bdev) {
			/* Registered, then unregistered by the bdev layer itself:
			 * its destruct call tears the adapter down. */
			b->deleting = true;
			return rc;
		}
		TAILQ_REMOVE(&g_blk4ks, b, link);
		spdk_bdev_close(b->base_desc);
		b->base_desc = NULL;
		spdk_io_device_unregister(b, dnv_blk4k_unregistered_free);
		return rc;
	}
	SPDK_NOTICELOG("adapter %s: created over %s, %" PRIu64 " blocks of %u bytes over %" PRIu64
		       " blocks of %u bytes (%" PRIu64 " bytes unused)\n", b->name, b->base_name,
		       b->bdev.blockcnt, b->bdev.blocklen, b->base_num_blocks, b->base_block_size,
		       b->base_num_blocks * b->base_block_size - b->bdev.blockcnt * b->bdev.blocklen);
	if (out != NULL) {
		*out = b;
	}
	return 0;

fail:
	spdk_bdev_close(b->base_desc);
	b->base_desc = NULL;
	dnv_blk4k_free(b);
	return rc;
}

/* ------------------------------------------------------------------ */
/* bdev function table and module                                       */
/* ------------------------------------------------------------------ */

/* bdev_get_bdevs calls this on the app thread. */
static int
dnv_blk4k_dump_info_json(void *ctx, struct spdk_json_write_ctx *w)
{
	spdk_json_write_named_object_begin(w, "dnv_blk4k");
	dnv_blk4k_write_status_fields(w, ctx);
	spdk_json_write_object_end(w);
	return 0;
}

static void
dnv_blk4k_write_config_json(struct spdk_bdev *bdev, struct spdk_json_write_ctx *w)
{
	/* Nothing: the agent creates adapters (DESIGN 6). */
}

static const struct spdk_bdev_fn_table g_dnv_blk4k_fn_table = {
	.destruct		= dnv_blk4k_destruct,
	.submit_request		= dnv_blk4k_submit_request,
	.io_type_supported	= dnv_blk4k_io_type_supported,
	.get_io_channel		= dnv_blk4k_get_io_channel,
	.dump_info_json		= dnv_blk4k_dump_info_json,
	.write_config_json	= dnv_blk4k_write_config_json,
};

static int
dnv_blk4k_module_init(void)
{
	return 0;
}

static void
dnv_blk4k_module_fini(void)
{
	/* The bdev layer has destructed every adapter before this. */
}

/* No examine callbacks: an adapter never assembles itself (DESIGN 6). */
struct spdk_bdev_module dnv_blk4k_if = {
	.name		= "dnv_blk4k",
	.module_init	= dnv_blk4k_module_init,
	.module_fini	= dnv_blk4k_module_fini,
	.get_ctx_size	= dnv_blk4k_get_ctx_size,
};

SPDK_BDEV_MODULE_REGISTER(dnv_blk4k, &dnv_blk4k_if)
