/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_concat internal interfaces shared by the module's source files.
 *
 *   dnv_concat.c      bdev module, concat registry, create, the control
 *                     queue (append, detach after a REMOVE, delete),
 *                     member open, claim and close, destruct
 *   dnv_concat_io.c   concat IO channels, the IO path (read, write, Unmap,
 *                     Write Zeroes, reset), the channel visits of the
 *                     control operations
 *   dnv_concat_rpc.c  JSON-RPC decoders and handlers, the status JSON
 *
 * Section references ("DESIGN 3.1") are to concat/design/DESIGN.md.
 *
 * Threads:
 *  - "app thread": SPDK's app thread. RPC handlers, member events (the
 *    members are opened there), every control operation, destruct and the
 *    status JSON run there (DESIGN 3.5).
 *  - "channel thread": any thread with a concat IO channel. It reads the
 *    member table without locks (DESIGN 3.1, 3.3) and changes only its own
 *    channel.
 */
#ifndef DNV_CONCAT_INTERNAL_H
#define DNV_CONCAT_INTERNAL_H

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

/* Log component, registered in dnv_concat.c with
 * SPDK_LOG_REGISTER_COMPONENT(dnv_concat). */
extern struct spdk_log_flag SPDK_LOG_dnv_concat;

/* DESIGN 2, 13 point 2: the per-channel member table is a fixed array. */
#define DNV_CONCAT_MAX_MEMBERS		256

#define DNV_CONCAT_MSG_LEN		256

#define DNV_CONCAT_ASSERT_APP()		assert(spdk_thread_is_app_thread(NULL))

/* ------------------------------------------------------------------ */
/* Objects (DESIGN 2)                                                  */
/* ------------------------------------------------------------------ */

/* A member slot's state, m->state, stored with RELEASE and loaded with
 * ACQUIRE (DESIGN 3.1, 3.3). Only the app thread stores it. */
enum dnv_concat_mstate {
	DNV_CONCAT_ATTACHING = 0,	/* published by an append, outside the size */
	DNV_CONCAT_PRESENT,		/* inside the size, takes IO */
	DNV_CONCAT_REMOVED,		/* REMOVE seen: new pieces fail, new channels skip it */
	DNV_CONCAT_CLOSED,		/* no channel holds it; descriptor closed */
};

enum dnv_concat_op_kind {
	DNV_CONCAT_OP_APPEND,
	DNV_CONCAT_OP_DETACH,
	DNV_CONCAT_OP_DELETE,
};

struct dnv_concat;
struct dnv_concat_op;

/*
 * Result of an append or delete, on the app thread, exactly once. c is the
 * concat while it still exists (an append's answer writes its status from
 * it) and NULL once it is gone (a delete's success). msg is NULL or a text
 * for the error answer; both live only during the call.
 */
typedef void (*dnv_concat_done_cb)(void *cb_arg, struct dnv_concat *c, int rc, const char *msg);

/* End of a visit of every channel (dnv_concat_ch_visit), on the app thread. */
typedef void (*dnv_concat_visit_cb)(struct dnv_concat_op *op, int status);

/* A control operation (DESIGN 3.5): queued on its concat, run one at a time
 * on the app thread. */
struct dnv_concat_op {
	enum dnv_concat_op_kind		kind;
	struct dnv_concat		*c;
	uint32_t			slot;		/* append: the new slot; detach: the slot */
	char				*member;	/* append: the member's name (owned) */
	dnv_concat_done_cb		cb;
	void				*cb_arg;
	dnv_concat_visit_cb		visit_cb;
	int				rc;
	bool				embedded;	/* a member's detach op: never freed */
	char				msg[DNV_CONCAT_MSG_LEN];
	TAILQ_ENTRY(dnv_concat_op)	link;
};

/*
 * A member slot. Everything but state and the counters is written by the
 * app thread before the slot is published (the RELEASE store of c->count)
 * and does not change while it is published (DESIGN 3.1); desc becomes NULL
 * only when the slot is closed, after every channel has put its channel.
 * The slot's address is the event context of its descriptor.
 */
struct dnv_concat_member {
	struct dnv_concat		*c;
	uint32_t			index;
	struct spdk_bdev_desc		*desc;
	struct spdk_bdev		*bdev;
	char				*name;
	uint64_t			offset_blocks;
	uint64_t			num_blocks;
	uint32_t			state;		/* enum dnv_concat_mstate, atomic */

	/* Status counters (DESIGN 9): relaxed atomics, any thread. */
	uint64_t			errors;		/* member IO that ended in error */
	uint64_t			refused;	/* pieces the concat failed itself */
	uint64_t			unmaps;		/* Unmap pieces sent */
	uint64_t			write_zeroes;	/* Write Zeroes pieces sent */
	uint64_t			last_error;	/* packed, dnv_concat_pack_error() */

	struct dnv_concat_op		detach_op;	/* queued by its REMOVE (DESIGN 6.3) */
};

struct dnv_concat {
	struct spdk_bdev		bdev;		/* ctxt = this; the io_device is this */
	char				*name;
	uint32_t			block_size;
	uint64_t			align_blocks;	/* alignment A in blocks (DESIGN 1.4) */
	uint64_t			size_blocks;	/* app thread: sum of the members inside the size */
	uint8_t				buf_align;	/* required_alignment (log2), fixed at create */

	/* Published member count: RELEASE store by the app thread, ACQUIRE
	 * load everywhere else (DESIGN 3.1). */
	uint32_t			count;

	/* App thread only. */
	bool				deleting;	/* delete unregistered it, or destruct ran */
	bool				destructing;	/* the bdev layer called destruct */
	bool				io_device_gone;	/* io_device unregister started */
	bool				kicking;	/* dnv_concat_kick on the stack */
	struct dnv_concat_op		*running;
	TAILQ_HEAD(, dnv_concat_op)	ops;		/* queued control operations */
	TAILQ_HEAD(, dnv_concat_op)	delete_waiters;	/* deletes answered after destruct */
	TAILQ_ENTRY(dnv_concat)		link;

	struct dnv_concat_member	members[DNV_CONCAT_MAX_MEMBERS];
};

/* Per channel, per member slot (DESIGN 2). Only the channel's thread
 * changes it. */
struct dnv_concat_ch_member {
	struct spdk_io_channel		*ch;
	uint32_t			inflight;	/* pieces sent, or waiting for memory */
	bool				detaching;
	struct spdk_io_channel_iter	*detach_iter;
};

struct dnv_concat_channel {
	struct dnv_concat		*c;
	struct dnv_concat_ch_member	m[DNV_CONCAT_MAX_MEMBERS];
};

/* Per concat IO (driver_ctx). */
struct dnv_concat_io {
	struct dnv_concat_channel	*ch;
	struct spdk_bdev_io_wait_entry	wait;
	uint64_t			next;		/* Unmap, Write Zeroes: next block to send */
	uint64_t			end;		/* ... and the block after the range */
	uint32_t			slot;		/* read, write: the member; reset: next slot;
							 * any: the slot of the piece that waits */
	uint32_t			first_slot;	/* Unmap, Write Zeroes: first member touched */
	uint32_t			outstanding;	/* pieces sent, until their child is freed */
	int				status;		/* the first failure (enum spdk_bdev_io_status) */
	uint64_t			first_error;	/* ... packed (dnv_concat_pack_error) */
	bool				failed;
	bool				pumping;
	bool				waiting;	/* a piece waits for memory, its count held */
};

/* ------------------------------------------------------------------ */
/* Inline helpers                                                      */
/* ------------------------------------------------------------------ */

static inline uint32_t
dnv_concat_count(const struct dnv_concat *c)
{
	return __atomic_load_n(&c->count, __ATOMIC_ACQUIRE);
}

static inline uint32_t
dnv_concat_mstate(const struct dnv_concat_member *m)
{
	return __atomic_load_n(&m->state, __ATOMIC_ACQUIRE);
}

static inline void
dnv_concat_set_mstate(struct dnv_concat_member *m, enum dnv_concat_mstate st)
{
	__atomic_store_n(&m->state, (uint32_t)st, __ATOMIC_RELEASE);
}

static inline void
dnv_concat_stat_inc(uint64_t *counter)
{
	__atomic_fetch_add(counter, 1, __ATOMIC_RELAXED);
}

static inline uint64_t
dnv_concat_stat_get(const uint64_t *counter)
{
	return __atomic_load_n(counter, __ATOMIC_RELAXED);
}

/* ------------------------------------------------------------------ */
/* dnv_concat_io.c                                                     */
/* ------------------------------------------------------------------ */

/* The slot among the first n whose range holds block off, or n if none
 * (DESIGN 2: a binary search over the member offsets). Any thread. */
uint32_t dnv_concat_lookup(const struct dnv_concat *c, uint32_t n, uint64_t off);

/* The status of a failed member IO packed into one word, for last_error
 * (DESIGN 9) and for the first failure of an IO cut into pieces: bits 0-7
 * the status (enum spdk_bdev_io_status, as int8_t); NVMe: bits 8-15 sct,
 * 16-23 sc, 32-63 cdw0; SCSI: bits 8-15 sc, 16-23 sk, 24-31 asc, 32-39
 * ascq; AIO: bits 32-63 the result. 0 means none. base_io may be NULL for
 * a status without detail. */
uint64_t dnv_concat_pack_error(int status, const struct spdk_bdev_io *base_io);

static inline int
dnv_concat_err_status(uint64_t w)
{
	return (int8_t)(uint8_t)(w & 0xffu);
}

/* Byte k (1 to 4) of a packed status. */
static inline uint32_t
dnv_concat_err_byte(uint64_t w, unsigned int k)
{
	return (uint32_t)((w >> (8u * k)) & 0xffu);
}

static inline uint32_t
dnv_concat_err_high(uint64_t w)
{
	return (uint32_t)(w >> 32);
}

/* io_device callbacks (spdk_io_device_register(c, ...)). */
int dnv_concat_ch_create(void *io_device, void *ctx_buf);
void dnv_concat_ch_destroy(void *io_device, void *ctx_buf);

/* bdev function table entries. */
void dnv_concat_submit_request(struct spdk_io_channel *ch, struct spdk_bdev_io *bdev_io);
bool dnv_concat_io_type_supported(void *ctx, enum spdk_bdev_io_type type);
struct spdk_io_channel *dnv_concat_get_io_channel(void *ctx);
int dnv_concat_get_ctx_size(void);

/* Channel visits of the control operations (app thread). Each visits
 * every channel of op->c for slot op->slot and then calls cb(op, status)
 * on the app thread:
 *   ATTACH   take the member's channel unless held (DESIGN 5.5); status
 *            -ENOMEM when a channel could not get one (the visits stop)
 *   RELEASE  put it at once (an append's rollback, DESIGN 5.6: nothing is
 *            in flight to an attaching slot)
 *   DETACH   put it once its in-flight pieces have ended (DESIGN 6.3) */
enum dnv_concat_visit {
	DNV_CONCAT_VISIT_ATTACH,
	DNV_CONCAT_VISIT_RELEASE,
	DNV_CONCAT_VISIT_DETACH,
};
void dnv_concat_ch_visit(struct dnv_concat_op *op, enum dnv_concat_visit kind,
			 dnv_concat_visit_cb cb);

/* ------------------------------------------------------------------ */
/* dnv_concat.c                                                        */
/* ------------------------------------------------------------------ */

extern struct spdk_bdev_module dnv_concat_if;

struct dnv_concat_create_args {
	const char		*name;
	const char *const	*members;
	uint32_t		nmembers;
	uint64_t		alignment;	/* bytes */
	bool			has_uuid;
	struct spdk_uuid	uuid;
};

/* App thread. Creates and registers a concat (DESIGN 7). On success *out is
 * the concat (registered) and 0 is returned; else a negative errno, msg
 * filled, and nothing stays open or claimed. */
int dnv_concat_create(const struct dnv_concat_create_args *args, struct dnv_concat **out,
		      char *msg, size_t msg_len);

/* App thread. Queue an append or a delete (DESIGN 5, 7); cb is called
 * exactly once, possibly before this returns. */
void dnv_concat_append(const char *name, const char *member, dnv_concat_done_cb cb, void *cb_arg);
void dnv_concat_delete(const char *name, dnv_concat_done_cb cb, void *cb_arg);

/* App thread. The concat of that name, or NULL; iteration in create order. */
struct dnv_concat *dnv_concat_find(const char *name);
struct dnv_concat *dnv_concat_first(void);
struct dnv_concat *dnv_concat_next(struct dnv_concat *c);

/* App thread. "online" or "deleting"; the running operation as text for the
 * status ("append s0d1", "detach 1", "delete"), or NULL. */
const char *dnv_concat_state_str(const struct dnv_concat *c);
const char *dnv_concat_mstate_str(uint32_t state);
bool dnv_concat_operation_str(const struct dnv_concat *c, char *buf, size_t len);

/* ------------------------------------------------------------------ */
/* dnv_concat_rpc.c                                                    */
/* ------------------------------------------------------------------ */

/* App thread. The fields of the status object (DESIGN 9), written into an
 * object the caller opened. */
void dnv_concat_write_status_fields(struct spdk_json_write_ctx *w, const struct dnv_concat *c);

#ifdef __cplusplus
}
#endif

#endif /* DNV_CONCAT_INTERNAL_H */
