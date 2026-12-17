/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_blk4k internal interfaces shared by the module's source files.
 *
 *   dnv_blk4k.c      bdev module, adapter registry, the geometry and its
 *                    refusals, create, the base's events, delete, destruct
 *   dnv_blk4k_io.c   adapter IO channels, the IO path (one base IO per IO)
 *   dnv_blk4k_rpc.c  JSON-RPC decoders and handlers, the status JSON
 *
 * Section references ("DESIGN 3.2") are to blk4k/design/DESIGN.md.
 *
 * Threads (DESIGN 2):
 *  - "app thread": SPDK's app thread. RPC handlers, the base's events (the
 *    base is opened there), delete, destruct and the status JSON run there.
 *  - "channel thread": any thread with an adapter IO channel. It reads only
 *    fields that do not change while the adapter is registered, and the
 *    counters (relaxed atomics, touched only on a failure).
 */
#ifndef DNV_BLK4K_INTERNAL_H
#define DNV_BLK4K_INTERNAL_H

#include "spdk/stdinc.h"
#include "spdk/bdev.h"
#include "spdk/bdev_module.h"
#include "spdk/thread.h"
#include "spdk/queue.h"
#include "spdk/uuid.h"
#include "spdk/json.h"
#include "spdk/log.h"

#ifdef __cplusplus
extern "C" {
#endif

/* Log component, registered in dnv_blk4k.c with
 * SPDK_LOG_REGISTER_COMPONENT(dnv_blk4k). */
extern struct spdk_log_flag SPDK_LOG_dnv_blk4k;

/* DESIGN 3.1: the adapter's block size, the one base block size it takes,
 * and the factor between them. */
#define DNV_BLK4K_BLOCK_SIZE		4096u
#define DNV_BLK4K_BASE_BLOCK_SIZE	512u
#define DNV_BLK4K_FACTOR		(DNV_BLK4K_BLOCK_SIZE / DNV_BLK4K_BASE_BLOCK_SIZE)

/* DESIGN 3.1: the namespace of a UUID derived from the base's UUID. */
#define DNV_BLK4K_NS_UUID		"6a0c3e8b-1f5d-4b7a-9e24-d3c1b05f7a92"

#define DNV_BLK4K_MSG_LEN		256

#define DNV_BLK4K_ASSERT_APP()		assert(spdk_thread_is_app_thread(NULL))

/* ------------------------------------------------------------------ */
/* Objects (DESIGN 2)                                                  */
/* ------------------------------------------------------------------ */

/*
 * Result of a delete, on the app thread, exactly once. msg is NULL or a text
 * for the error answer; it lives only during the call.
 */
typedef void (*dnv_blk4k_done_cb)(void *cb_arg, int rc, const char *msg);

/* A delete that waits for destruct (DESIGN 6). */
struct dnv_blk4k_waiter {
	dnv_blk4k_done_cb		cb;
	void				*cb_arg;
	TAILQ_ENTRY(dnv_blk4k_waiter)	link;
};

/*
 * An adapter. Everything the IO path reads (base_desc, base, factor and the
 * bdev's block count) is written on the app thread before the bdev is
 * registered and does not change until destruct's callback, which runs once
 * every channel is gone.
 */
struct dnv_blk4k {
	struct spdk_bdev		bdev;		/* ctxt = this; the io_device is this */
	char				*name;
	char				*base_name;
	struct spdk_bdev_desc		*base_desc;
	struct spdk_bdev		*base;
	uint32_t			base_block_size;
	uint64_t			base_num_blocks;
	uint32_t			factor;		/* base blocks per adapter block */

	/* App thread only. */
	bool				deleting;	/* unregister called, or destruct ran */
	bool				base_removed;	/* REMOVE of the base seen */
	TAILQ_HEAD(, dnv_blk4k_waiter)	waiters;	/* deletes answered after destruct */
	TAILQ_ENTRY(dnv_blk4k)		link;

	/* Status counters (DESIGN 8): relaxed atomics, any thread. */
	uint64_t			errors;		/* base IO that ended in error */
	uint64_t			refused;	/* IO failed by the adapter, no base IO */
};

/* Per thread: the base's channel on that thread (DESIGN 2). */
struct dnv_blk4k_channel {
	struct dnv_blk4k		*b;
	struct spdk_io_channel		*base_ch;
};

/* Per adapter IO (driver_ctx): used only after -ENOMEM (DESIGN 4.5). The bdev
 * layer does not clear it between uses of a pooled spdk_bdev_io: every field
 * is set before it is read. */
struct dnv_blk4k_io {
	struct spdk_bdev_io_wait_entry	wait;
	struct dnv_blk4k_channel	*ch;
};

/* ------------------------------------------------------------------ */
/* Inline helpers                                                      */
/* ------------------------------------------------------------------ */

static inline void
dnv_blk4k_stat_inc(uint64_t *counter)
{
	__atomic_fetch_add(counter, 1, __ATOMIC_RELAXED);
}

static inline uint64_t
dnv_blk4k_stat_get(const uint64_t *counter)
{
	return __atomic_load_n(counter, __ATOMIC_RELAXED);
}

/* The base's own registered answer for a type (DESIGN 4.1). */
static inline bool
dnv_blk4k_native(const struct spdk_bdev *base, enum spdk_bdev_io_type type)
{
	return (base->io_type_supported & (1u << (uint32_t)type)) != 0;
}

/* ------------------------------------------------------------------ */
/* dnv_blk4k_io.c                                                      */
/* ------------------------------------------------------------------ */

/* io_device callbacks (spdk_io_device_register(b, ...)). */
int dnv_blk4k_ch_create(void *io_device, void *ctx_buf);
void dnv_blk4k_ch_destroy(void *io_device, void *ctx_buf);

/* bdev function table entries. */
void dnv_blk4k_submit_request(struct spdk_io_channel *ch, struct spdk_bdev_io *bdev_io);
bool dnv_blk4k_io_type_supported(void *ctx, enum spdk_bdev_io_type type);
struct spdk_io_channel *dnv_blk4k_get_io_channel(void *ctx);
int dnv_blk4k_get_ctx_size(void);

/* ------------------------------------------------------------------ */
/* dnv_blk4k.c                                                         */
/* ------------------------------------------------------------------ */

extern struct spdk_bdev_module dnv_blk4k_if;

struct dnv_blk4k_create_args {
	const char		*name;
	const char		*base;
	bool			has_uuid;
	struct spdk_uuid	uuid;
};

/* App thread. The geometry of an adapter over base (DESIGN 3.1, 3.2) written
 * into out (block size and count, limits, hints; nothing else of out is
 * touched). 0, or a negative errno with msg filled (DESIGN 7). */
int dnv_blk4k_geometry(const struct spdk_bdev *base, struct spdk_bdev *out, char *msg,
		       size_t msg_len);

/* App thread. Creates and registers an adapter (DESIGN 6). On success *out is
 * the adapter (registered) and 0 is returned; else a negative errno, msg
 * filled, and nothing stays open or claimed. */
int dnv_blk4k_create(const struct dnv_blk4k_create_args *args, struct dnv_blk4k **out,
		     char *msg, size_t msg_len);

/* App thread. Delete (DESIGN 6); cb is called exactly once, possibly before
 * this returns: at once on a refusal, else once destruct has finished. */
void dnv_blk4k_delete(const char *name, dnv_blk4k_done_cb cb, void *cb_arg);

/* App thread. The adapter of that name, or NULL; iteration in create order. */
struct dnv_blk4k *dnv_blk4k_find(const char *name);
struct dnv_blk4k *dnv_blk4k_first(void);
struct dnv_blk4k *dnv_blk4k_next(struct dnv_blk4k *b);

/* "online" or "deleting". */
const char *dnv_blk4k_state_str(const struct dnv_blk4k *b);

/* ------------------------------------------------------------------ */
/* dnv_blk4k_rpc.c                                                     */
/* ------------------------------------------------------------------ */

/* App thread. The fields of the status object (DESIGN 8), written into an
 * object the caller opened. */
void dnv_blk4k_write_status_fields(struct spdk_json_write_ctx *w, const struct dnv_blk4k *b);

#ifdef __cplusplus
}
#endif

#endif /* DNV_BLK4K_INTERNAL_H */
