/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_stripe internal interfaces shared by the module's source files.
 *
 *   dnv_stripe.c      bdev module, the registry of stripes and views, create
 *                     of both kinds, the control queue (detach after a
 *                     REMOVE, delete), member open, claim and close, destruct
 *   dnv_stripe_io.c   IO channels, the IO path of both kinds (read, write,
 *                     Unmap, Write Zeroes, reset), the channel visits of a
 *                     detach
 *   dnv_stripe_rpc.c  JSON-RPC decoders and handlers, the status JSON
 *   dnv_stripe_map.h  the block, range and view maps (no SPDK dependency)
 *
 * Section references ("DESIGN 5.2") are to stripe/design/DESIGN.md.
 *
 * One object serves both kinds (DESIGN 3): a stripe has N member slots, a
 * view one, its source (slot 0). The channels, the removal and the delete
 * are the same code.
 *
 * Threads:
 *  - "app thread": SPDK's app thread. RPC handlers, member events (members
 *    are opened there), every control operation, destruct and the status
 *    JSON run there (DESIGN 4, rule 4).
 *  - "channel thread": any thread with a channel of a stripe or view. It
 *    reads the slot table without locks (DESIGN 4, rules 1 and 2) and
 *    changes only its own channel.
 */
#ifndef DNV_STRIPE_INTERNAL_H
#define DNV_STRIPE_INTERNAL_H

#include "spdk/stdinc.h"
#include "spdk/bdev.h"
#include "spdk/bdev_module.h"
#include "spdk/thread.h"
#include "spdk/queue.h"
#include "spdk/uuid.h"
#include "spdk/json.h"
#include "spdk/log.h"

#include "dnv_stripe_map.h"

#ifdef __cplusplus
extern "C" {
#endif

/* Log component, registered in dnv_stripe.c with
 * SPDK_LOG_REGISTER_COMPONENT(dnv_stripe). */
extern struct spdk_log_flag SPDK_LOG_dnv_stripe;

/* DESIGN 2.1: a pool's bounds. */
#define DNV_STRIPE_MIN_MEMBERS		2u
#define DNV_STRIPE_MAX_MEMBERS		32u
#define DNV_STRIPE_MIN_UNIT		4096u
#define DNV_STRIPE_MAX_UNIT		1048576u
#define DNV_STRIPE_DEFAULT_UNIT		1048576u
#define DNV_STRIPE_MAX_ROW		(4u * 1024u * 1024u)	/* unit x N */

#define DNV_STRIPE_MSG_LEN		256

#define DNV_STRIPE_ASSERT_APP()		assert(spdk_thread_is_app_thread(NULL))

/* ------------------------------------------------------------------ */
/* Objects (DESIGN 3)                                                  */
/* ------------------------------------------------------------------ */

enum dnv_stripe_kind {
	DNV_STRIPE_KIND_STRIPE = 0,
	DNV_STRIPE_KIND_VIEW,
};

/* A slot's state, m->state, stored with RELEASE and loaded with ACQUIRE
 * (DESIGN 4, rule 2). Only the app thread stores it; there is no way back. */
enum dnv_stripe_mstate {
	DNV_STRIPE_PRESENT = 0,		/* opened, claimed and checked at create */
	DNV_STRIPE_REMOVED,		/* REMOVE seen: new pieces fail, new channels skip it */
	DNV_STRIPE_CLOSED,		/* no channel holds it; descriptor closed */
};

enum dnv_stripe_op_kind {
	DNV_STRIPE_OP_DETACH,
	DNV_STRIPE_OP_DELETE,
};

struct dnv_stripe;
struct dnv_stripe_op;

/* Result of a delete, on the app thread, exactly once: 0 once the object is
 * gone, else a negative errno and msg (NULL or a text that lives only during
 * the call). */
typedef void (*dnv_stripe_done_cb)(void *cb_arg, int rc, const char *msg);

/* End of a visit of every channel (dnv_stripe_ch_visit), on the app thread. */
typedef void (*dnv_stripe_visit_cb)(struct dnv_stripe_op *op, int status);

/* A control operation (DESIGN 4, rule 4): queued on its object, run one at
 * a time on the app thread. */
struct dnv_stripe_op {
	enum dnv_stripe_op_kind		kind;
	struct dnv_stripe		*s;
	uint32_t			slot;		/* detach: the slot */
	dnv_stripe_done_cb		cb;
	void				*cb_arg;
	dnv_stripe_visit_cb		visit_cb;
	bool				embedded;	/* a slot's detach op: never freed */
	char				msg[DNV_STRIPE_MSG_LEN];
	TAILQ_ENTRY(dnv_stripe_op)	link;
};

/*
 * A member slot (a view's source is its slot 0). Everything but state and
 * the counters is written by the app thread before the io_device and the
 * bdev are registered and does not change afterwards (DESIGN 4, rule 1);
 * desc becomes NULL only when the slot is closed, after every channel has
 * put its channel. The slot's address is the event context of its
 * descriptor.
 */
struct dnv_stripe_member {
	struct dnv_stripe		*s;
	uint32_t			index;
	struct spdk_bdev_desc		*desc;
	struct spdk_bdev		*bdev;
	char				*name;		/* as given at create (an alias, say) */
	uint64_t			num_blocks;
	uint32_t			state;		/* enum dnv_stripe_mstate, atomic */

	/* Status counters (DESIGN 10): relaxed atomics, any thread. */
	uint64_t			errors;		/* member IO that ended in error */
	uint64_t			refused;	/* pieces the module failed itself */
	uint64_t			unmaps;		/* Unmap pieces sent */
	uint64_t			write_zeroes;	/* Write Zeroes pieces sent */
	uint64_t			last_error;	/* packed, dnv_stripe_pack_error() */

	struct dnv_stripe_op		detach_op;	/* queued by its REMOVE (DESIGN 7) */
};

struct dnv_stripe {
	struct spdk_bdev		bdev;		/* ctxt = this; the io_device is this */
	enum dnv_stripe_kind		kind;
	char				*name;
	uint32_t			block_size;
	uint32_t			n;		/* stripe: members; view: the stripe's N */
	uint32_t			nslots;		/* stripe: n; view: 1 */
	uint32_t			index;		/* view: its member index i; stripe: 0 */
	uint32_t			shift;		/* log2 of the unit u in blocks */
	uint64_t			size_blocks;	/* the bdev's block count */
	uint8_t				buf_align;	/* required_alignment (log2) */

	/* App thread only. */
	bool				deleting;	/* delete unregistered it, or destruct ran */
	bool				destructing;	/* the bdev layer called destruct */
	bool				io_device_gone;	/* io_device unregister started */
	bool				kicking;	/* dnv_stripe_kick on the stack */
	struct dnv_stripe_op		*running;
	TAILQ_HEAD(, dnv_stripe_op)	ops;		/* queued control operations */
	TAILQ_HEAD(, dnv_stripe_op)	delete_waiters;	/* deletes answered after destruct */
	TAILQ_ENTRY(dnv_stripe)		link;

	struct dnv_stripe_member	members[];	/* nslots of them */
};

/* Per channel, per slot (DESIGN 3). Only the channel's thread changes it. */
struct dnv_stripe_ch_member {
	struct spdk_io_channel		*ch;
	uint32_t			inflight;	/* pieces sent, or waiting for memory */
	bool				detaching;
	struct spdk_io_channel_iter	*detach_iter;
};

/* The channel context, sized for the object's slots at its io_device
 * registration (DESIGN 3: no fixed member array). */
struct dnv_stripe_channel {
	struct dnv_stripe		*s;
	struct dnv_stripe_ch_member	m[];
};

/* Per IO of a stripe or view (driver_ctx; DESIGN 5.6: at most 128 bytes). */
struct dnv_stripe_io {
	struct dnv_stripe_channel	*ch;
	struct spdk_bdev_io_wait_entry	wait;
	uint64_t			off;		/* read, write: the block in the member or source */
	uint64_t			a;		/* Unmap, Write Zeroes: the stripe range [a, b) */
	uint64_t			b;
	uint64_t			first_error;	/* the first failure, packed (dnv_stripe_pack_error) */
	uint32_t			slot;		/* read, write: the slot; Unmap, Write Zeroes:
							 * the next slot to send; any: the slot whose
							 * piece waits for memory */
	uint32_t			outstanding;	/* pieces sent, until their child is freed */
	int				status;		/* the first failure (enum spdk_bdev_io_status) */
	bool				failed;
	bool				pumping;
	bool				waiting;	/* a piece waits for memory, its count held */
};

/* ------------------------------------------------------------------ */
/* Inline helpers                                                      */
/* ------------------------------------------------------------------ */

static inline uint32_t
dnv_stripe_mstate(const struct dnv_stripe_member *m)
{
	return __atomic_load_n(&m->state, __ATOMIC_ACQUIRE);
}

static inline void
dnv_stripe_set_mstate(struct dnv_stripe_member *m, enum dnv_stripe_mstate st)
{
	__atomic_store_n(&m->state, (uint32_t)st, __ATOMIC_RELEASE);
}

static inline void
dnv_stripe_stat_inc(uint64_t *counter)
{
	__atomic_fetch_add(counter, 1, __ATOMIC_RELAXED);
}

static inline uint64_t
dnv_stripe_stat_get(const uint64_t *counter)
{
	return __atomic_load_n(counter, __ATOMIC_RELAXED);
}

/* The unit u in blocks. */
static inline uint64_t
dnv_stripe_unit_blocks(const struct dnv_stripe *s)
{
	return UINT64_C(1) << s->shift;
}

/* ------------------------------------------------------------------ */
/* dnv_stripe_io.c                                                     */
/* ------------------------------------------------------------------ */

/* The status of a failed member IO packed into one word, for last_error
 * (DESIGN 10) and for the first failure of an Unmap or Write Zeroes: bits
 * 0-7 the status (enum spdk_bdev_io_status, as int8_t); NVMe: bits 8-15
 * sct, 16-23 sc, 32-63 cdw0; SCSI: bits 8-15 sc, 16-23 sk, 24-31 asc,
 * 32-39 ascq; AIO: bits 32-63 the result. 0 means none. base_io may be NULL
 * for a status without detail. */
uint64_t dnv_stripe_pack_error(int status, const struct spdk_bdev_io *base_io);

static inline int
dnv_stripe_err_status(uint64_t w)
{
	return (int8_t)(uint8_t)(w & 0xffu);
}

/* Byte k (1 to 4) of a packed status. */
static inline uint32_t
dnv_stripe_err_byte(uint64_t w, unsigned int k)
{
	return (uint32_t)((w >> (8u * k)) & 0xffu);
}

static inline uint32_t
dnv_stripe_err_high(uint64_t w)
{
	return (uint32_t)(w >> 32);
}

/* The size of the channel context of an object with nslots slots. */
size_t dnv_stripe_ch_ctx_size(uint32_t nslots);

/* io_device callbacks (spdk_io_device_register(s, ...)). */
int dnv_stripe_ch_create(void *io_device, void *ctx_buf);
void dnv_stripe_ch_destroy(void *io_device, void *ctx_buf);

/* bdev function table entries. */
void dnv_stripe_submit_request(struct spdk_io_channel *ch, struct spdk_bdev_io *bdev_io);
bool dnv_stripe_io_type_supported(void *ctx, enum spdk_bdev_io_type type);
struct spdk_io_channel *dnv_stripe_get_io_channel(void *ctx);
int dnv_stripe_get_ctx_size(void);

/* App thread. Visit every channel of op->s for slot op->slot: mark it
 * detaching and put the slot's channel once its in-flight pieces have ended
 * (DESIGN 7, step 3); then cb(op, status) on the app thread. */
void dnv_stripe_ch_visit_detach(struct dnv_stripe_op *op, dnv_stripe_visit_cb cb);

/* ------------------------------------------------------------------ */
/* dnv_stripe.c                                                        */
/* ------------------------------------------------------------------ */

extern struct spdk_bdev_module dnv_stripe_if;

struct dnv_stripe_create_args {
	const char		*name;
	const char *const	*members;
	uint32_t		nmembers;
	uint64_t		unit;		/* bytes */
	bool			has_uuid;
	struct spdk_uuid	uuid;
};

struct dnv_stripe_view_create_args {
	const char		*name;
	const char		*source;
	uint32_t		count;		/* N of the stripe whose member it shows */
	uint32_t		index;		/* i, below N */
	uint64_t		unit;		/* bytes */
	bool			has_uuid;	/* required (DESIGN 6) */
	struct spdk_uuid	uuid;
};

/* App thread. Create and register a stripe (DESIGN 8) or a view (DESIGN
 * 6). On success *out is the object (registered) and 0 is returned; else a
 * negative errno, msg filled, and nothing stays open or claimed. */
int dnv_stripe_create(const struct dnv_stripe_create_args *args, struct dnv_stripe **out,
		      char *msg, size_t msg_len);
int dnv_stripe_view_create(const struct dnv_stripe_view_create_args *args,
			   struct dnv_stripe **out, char *msg, size_t msg_len);

/* App thread. Queue the delete of the stripe or view of that name (DESIGN
 * 8); cb is called exactly once, possibly before this returns. */
void dnv_stripe_delete(const char *name, enum dnv_stripe_kind kind, dnv_stripe_done_cb cb,
		       void *cb_arg);

/* App thread. The object of that name and kind, or NULL; iteration over one
 * kind in create order. */
struct dnv_stripe *dnv_stripe_find(const char *name, enum dnv_stripe_kind kind);
struct dnv_stripe *dnv_stripe_first(enum dnv_stripe_kind kind);
struct dnv_stripe *dnv_stripe_next(struct dnv_stripe *s);

/* App thread. "online" or "deleting"; the running operation as text for the
 * status ("detach 2", "delete"), or false if none. */
const char *dnv_stripe_state_str(const struct dnv_stripe *s);
const char *dnv_stripe_mstate_str(uint32_t state);
bool dnv_stripe_operation_str(const struct dnv_stripe *s, char *buf, size_t len);

/* "stripe" or "view", for messages. */
const char *dnv_stripe_kind_str(enum dnv_stripe_kind kind);

/* ------------------------------------------------------------------ */
/* dnv_stripe_rpc.c                                                    */
/* ------------------------------------------------------------------ */

/* App thread. The fields of the status object of a stripe or a view
 * (DESIGN 10), written into an object the caller opened. */
void dnv_stripe_write_status_fields(struct spdk_json_write_ctx *w, const struct dnv_stripe *s);

#ifdef __cplusplus
}
#endif

#endif /* DNV_STRIPE_INTERNAL_H */
