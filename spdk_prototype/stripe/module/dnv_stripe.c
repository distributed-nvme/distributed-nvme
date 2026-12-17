/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_stripe: the bdev module, the registry of stripes and member views,
 * create of both kinds, the control queue (the detach after a REMOVE,
 * delete), member events and destruct (stripe/design/DESIGN.md 1, 2.1, 3,
 * 4, 6, 7, 8).
 *
 * Everything here runs on the app thread (DESIGN 4, rule 4): the RPC
 * handlers call it there, members and sources are opened there so their
 * events come there, and the bdev layer calls destruct there. So the
 * registry and each object's control fields need no lock; the IO path reads
 * the slot table, which is fixed before registration, and each slot's state
 * word (dnv_stripe_internal.h).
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

#include "dnv_stripe_internal.h"

SPDK_LOG_REGISTER_COMPONENT(dnv_stripe)

static TAILQ_HEAD(, dnv_stripe) g_stripes = TAILQ_HEAD_INITIALIZER(g_stripes);
static char g_product_stripe[] = "dnv_stripe";
static char g_product_view[] = "dnv_stripe_view";
static const struct spdk_bdev_fn_table g_dnv_stripe_fn_table;

static void dnv_stripe_kick(struct dnv_stripe *s);

static void dnv_stripe_fmt(char *msg, size_t len, const char *fmt, ...)
__attribute__((format(printf, 3, 4)));

static void
dnv_stripe_fmt(char *msg, size_t len, const char *fmt, ...)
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

static struct dnv_stripe *
dnv_stripe_find_any(const char *name)
{
	struct dnv_stripe *s;

	TAILQ_FOREACH(s, &g_stripes, link) {
		if (strcmp(s->name, name) == 0) {
			return s;
		}
	}
	return NULL;
}

struct dnv_stripe *
dnv_stripe_find(const char *name, enum dnv_stripe_kind kind)
{
	struct dnv_stripe *s;

	DNV_STRIPE_ASSERT_APP();
	if (name == NULL) {
		return NULL;
	}
	s = dnv_stripe_find_any(name);
	return s != NULL && s->kind == kind ? s : NULL;
}

static struct dnv_stripe *
dnv_stripe_from(struct dnv_stripe *s, enum dnv_stripe_kind kind)
{
	while (s != NULL && s->kind != kind) {
		s = TAILQ_NEXT(s, link);
	}
	return s;
}

struct dnv_stripe *
dnv_stripe_first(enum dnv_stripe_kind kind)
{
	DNV_STRIPE_ASSERT_APP();
	return dnv_stripe_from(TAILQ_FIRST(&g_stripes), kind);
}

struct dnv_stripe *
dnv_stripe_next(struct dnv_stripe *s)
{
	return dnv_stripe_from(TAILQ_NEXT(s, link), s->kind);
}

const char *
dnv_stripe_kind_str(enum dnv_stripe_kind kind)
{
	return kind == DNV_STRIPE_KIND_STRIPE ? "stripe" : "view";
}

const char *
dnv_stripe_state_str(const struct dnv_stripe *s)
{
	return s->deleting ? "deleting" : "online";
}

const char *
dnv_stripe_mstate_str(uint32_t state)
{
	switch (state) {
	case DNV_STRIPE_PRESENT:
		return "present";
	case DNV_STRIPE_REMOVED:
		return "removed";
	case DNV_STRIPE_CLOSED:
		return "closed";
	default:
		return "unknown";
	}
}

bool
dnv_stripe_operation_str(const struct dnv_stripe *s, char *buf, size_t len)
{
	const struct dnv_stripe_op *op = s->running;

	if (op == NULL) {
		if (s->deleting) {
			snprintf(buf, len, "delete");
			return true;
		}
		return false;
	}
	if (op->kind == DNV_STRIPE_OP_DETACH) {
		snprintf(buf, len, "detach %u", op->slot);
	} else {
		snprintf(buf, len, "delete");
	}
	return true;
}

/* ------------------------------------------------------------------ */
/* Geometry (DESIGN 2.1)                                                */
/* ------------------------------------------------------------------ */

/* N (a stripe's members, a view's count) and U, before anything is opened.
 * The block size is checked against U once the first member is open. */
static int
dnv_stripe_check_geometry(uint32_t n, uint64_t unit, char *msg, size_t len)
{
	if (n < DNV_STRIPE_MIN_MEMBERS) {
		/* DESIGN 15, point 2: at one slice the gate sits on the lvol. */
		dnv_stripe_fmt(msg, len, "a stripe needs %u to %u members (got %u); with one slice the "
			       "gate's base is the lvol", DNV_STRIPE_MIN_MEMBERS, DNV_STRIPE_MAX_MEMBERS, n);
		return -EINVAL;
	}
	if (n > DNV_STRIPE_MAX_MEMBERS) {
		dnv_stripe_fmt(msg, len, "a stripe takes at most %u members (got %u)",
			       DNV_STRIPE_MAX_MEMBERS, n);
		return -E2BIG;
	}
	if (unit < DNV_STRIPE_MIN_UNIT || unit > DNV_STRIPE_MAX_UNIT || (unit & (unit - 1)) != 0) {
		dnv_stripe_fmt(msg, len, "the unit %" PRIu64 " is not a power of two from %u to %u bytes",
			       unit, DNV_STRIPE_MIN_UNIT, DNV_STRIPE_MAX_UNIT);
		return -EINVAL;
	}
	if (unit * n > DNV_STRIPE_MAX_ROW) {
		/* DESIGN 15, point 1: refused, never narrowed here. */
		dnv_stripe_fmt(msg, len, "unit %" PRIu64 " x %u members is above %u bytes; narrow the unit",
			       unit, n, DNV_STRIPE_MAX_ROW);
		return -EINVAL;
	}
	return 0;
}

/* ------------------------------------------------------------------ */
/* Members and sources: open, check, close (DESIGN 6, 8)                */
/* ------------------------------------------------------------------ */

static void dnv_stripe_member_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev,
				    void *event_ctx);

static struct dnv_stripe *
dnv_stripe_alloc(const char *name, enum dnv_stripe_kind kind, uint32_t nslots)
{
	struct dnv_stripe *s;
	struct dnv_stripe_member *m;
	uint32_t i;

	s = calloc(1, sizeof(*s) + (size_t)nslots * sizeof(struct dnv_stripe_member));
	if (s == NULL) {
		return NULL;
	}
	s->name = strdup(name);
	if (s->name == NULL) {
		free(s);
		return NULL;
	}
	s->kind = kind;
	s->nslots = nslots;
	TAILQ_INIT(&s->ops);
	TAILQ_INIT(&s->delete_waiters);
	for (i = 0; i < nslots; i++) {
		m = &s->members[i];
		m->s = s;
		m->index = i;
		dnv_stripe_set_mstate(m, DNV_STRIPE_PRESENT);
		m->detach_op.kind = DNV_STRIPE_OP_DETACH;
		m->detach_op.s = s;
		m->detach_op.slot = i;
		m->detach_op.embedded = true;
	}
	return s;
}

static void
dnv_stripe_free(struct dnv_stripe *s)
{
	uint32_t i;

	for (i = 0; i < s->nslots; i++) {
		free(s->members[i].name);
	}
	free(s->name);
	free(s);
}

/* Close a slot's descriptor, which drops the claim (DESIGN 7, step 4). The
 * name stays for the status. */
static void
dnv_stripe_member_close(struct dnv_stripe_member *m)
{
	if (m->desc != NULL) {
		spdk_bdev_close(m->desc);
		m->desc = NULL;
	}
}

/* A type in the registered bitmap: the bdev module's own answer (DESIGN
 * 5.3, 6). */
static bool
dnv_stripe_native(const struct spdk_bdev *bdev, enum spdk_bdev_io_type type)
{
	return (bdev->io_type_supported & (1u << (uint32_t)type)) != 0;
}

/*
 * Open, claim and check the bdev of that name for slot i of s. A stripe's
 * member is opened for writing and claimed READ_MANY_WRITE_ONE (DESIGN 8); a
 * view's source read-only and READ_MANY_WRITE_NONE, so that N views share it
 * (DESIGN 6). Slot 0 sets the block size and the unit in blocks. On success
 * the slot holds the descriptor, bdev, name and size; else everything opened
 * is closed.
 */
static int
dnv_stripe_member_open(struct dnv_stripe *s, uint32_t i, const char *name, uint64_t unit,
		       char *msg, size_t len)
{
	struct dnv_stripe_member *m = &s->members[i];
	bool stripe = s->kind == DNV_STRIPE_KIND_STRIPE;
	struct spdk_bdev_claim_opts opts;
	struct spdk_bdev *bdev;
	uint64_t num, u, row;
	uint32_t bs;
	int rc;

	m->name = strdup(name);
	if (m->name == NULL) {
		dnv_stripe_fmt(msg, len, "out of memory");
		return -ENOMEM;
	}
	rc = spdk_bdev_open_ext(name, stripe, dnv_stripe_member_event, m, &m->desc);
	if (rc != 0) {
		m->desc = NULL;
		dnv_stripe_fmt(msg, len, "cannot open %s %s: %s", name,
			       stripe ? "for writing" : "read-only", spdk_strerror(-rc));
		return rc;
	}
	bdev = spdk_bdev_desc_get_bdev(m->desc);

	/* Dropped when the descriptor closes (DESIGN 8). A writer elsewhere
	 * makes either claim fail with -EPERM. */
	spdk_bdev_claim_opts_init(&opts, sizeof(opts));
	snprintf(opts.name, sizeof(opts.name), "%s %s", stripe ? g_product_stripe : g_product_view,
		 s->name);
	rc = spdk_bdev_module_claim_bdev_desc(m->desc, stripe ? SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE :
					      SPDK_BDEV_CLAIM_READ_MANY_WRITE_NONE, &opts, &dnv_stripe_if);
	if (rc != 0) {
		dnv_stripe_fmt(msg, len, "cannot claim %s: %s", name, spdk_strerror(-rc));
		goto fail;
	}

	/* DESIGN 2.1. */
	bs = spdk_bdev_get_block_size(bdev);
	num = spdk_bdev_get_num_blocks(bdev);
	if (i == 0) {
		u = bs != 0 ? unit / bs : 0;
		if (bs == 0 || unit % bs != 0 || u == 0 || (u & (u - 1)) != 0) {
			dnv_stripe_fmt(msg, len, "the unit %" PRIu64 " is not a power-of-two multiple of "
				       "the block size of %s (%u)", unit, name, bs);
			rc = -EINVAL;
			goto fail;
		}
		s->block_size = bs;
		s->shift = (uint32_t)__builtin_ctzll(u);
	}
	u = dnv_stripe_unit_blocks(s);
	if (bs != s->block_size) {
		dnv_stripe_fmt(msg, len, "%s has %u-byte blocks, member 0 %u", name, bs, s->block_size);
		rc = -EINVAL;
		goto fail;
	}
	if (spdk_bdev_get_md_size(bdev) != 0 || spdk_bdev_get_dif_type(bdev) != SPDK_DIF_DISABLE) {
		dnv_stripe_fmt(msg, len, "%s has per-block metadata or DIF, which a %s does not carry",
			       name, dnv_stripe_kind_str(s->kind));
		rc = -EINVAL;
		goto fail;
	}
	if (stripe) {
		if (spdk_bdev_has_write_cache(bdev)) {
			/* DESIGN 1 point 7: the stripe reports no write cache and
			 * offers no flush. */
			dnv_stripe_fmt(msg, len, "%s has a volatile write cache, and a stripe offers no "
				       "flush", name);
			rc = -EINVAL;
			goto fail;
		}
		if (i == 0 && (num < u || num % u != 0 || num > UINT64_MAX / s->n)) {
			/* DESIGN 15, point 10: never cut to whole units. */
			dnv_stripe_fmt(msg, len, "the size of %s (%" PRIu64 " blocks) is not a non-zero "
				       "multiple of the unit (%" PRIu64 " blocks)", name, num, u);
			rc = -EINVAL;
			goto fail;
		}
		if (i > 0 && num != s->members[0].num_blocks) {
			dnv_stripe_fmt(msg, len, "the size of %s (%" PRIu64 " blocks) differs from member "
				       "0's (%" PRIu64 " blocks)", name, num, s->members[0].num_blocks);
			rc = -EINVAL;
			goto fail;
		}
		if (!dnv_stripe_native(bdev, SPDK_BDEV_IO_TYPE_READ) ||
		    !dnv_stripe_native(bdev, SPDK_BDEV_IO_TYPE_WRITE) ||
		    !dnv_stripe_native(bdev, SPDK_BDEV_IO_TYPE_UNMAP) ||
		    !dnv_stripe_native(bdev, SPDK_BDEV_IO_TYPE_WRITE_ZEROES)) {
			dnv_stripe_fmt(msg, len, "%s lacks native read, write, Unmap or Write Zeroes", name);
			rc = -ENOTSUP;
			goto fail;
		}
	} else {
		if (!dnv_stripe_native(bdev, SPDK_BDEV_IO_TYPE_READ)) {
			dnv_stripe_fmt(msg, len, "%s lacks native read", name);
			rc = -ENOTSUP;
			goto fail;
		}
		row = (uint64_t)s->n << s->shift;
		if (num < row || num % row != 0) {
			dnv_stripe_fmt(msg, len, "the size of %s (%" PRIu64 " blocks) is not a non-zero "
				       "multiple of a row (%u x %" PRIu64 " blocks)", name, num, s->n, u);
			rc = -EINVAL;
			goto fail;
		}
	}
	m->bdev = bdev;
	m->num_blocks = num;
	return 0;

fail:
	dnv_stripe_member_close(m);
	return rc;
}

/* ------------------------------------------------------------------ */
/* Removal of a member or of a view's source (DESIGN 7)                 */
/* ------------------------------------------------------------------ */

static void
dnv_stripe_queue(struct dnv_stripe *s, struct dnv_stripe_op *op)
{
	op->s = s;
	TAILQ_INSERT_TAIL(&s->ops, op, link);
	dnv_stripe_kick(s);
}

static void
dnv_stripe_member_removed(struct dnv_stripe_member *m)
{
	struct dnv_stripe *s = m->s;

	if (dnv_stripe_mstate(m) != DNV_STRIPE_PRESENT) {
		return;
	}
	/* DESIGN 7, step 1: at once, one word; size, map and registration
	 * stay. */
	dnv_stripe_set_mstate(m, DNV_STRIPE_REMOVED);
	SPDK_NOTICELOG("%s %s: member %u (%s) removed; its units fail IO from now on\n",
		       dnv_stripe_kind_str(s->kind), s->name, m->index, m->name);
	if (s->destructing) {
		/* Step 2: destruct closes it once every channel is gone. Before
		 * destruct, even while a delete waits for the object's openers to
		 * close, the detach runs, so that the member's own unregister
		 * does not wait for them. */
		return;
	}
	dnv_stripe_queue(s, &m->detach_op);
}

static void
dnv_stripe_member_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *event_ctx)
{
	struct dnv_stripe_member *m = event_ctx;

	DNV_STRIPE_ASSERT_APP();
	switch (type) {
	case SPDK_BDEV_EVENT_REMOVE:
		dnv_stripe_member_removed(m);
		break;
	case SPDK_BDEV_EVENT_RESIZE:
		/* The map is fixed at create (DESIGN 7). */
		SPDK_NOTICELOG("%s %s: member %u (%s) changed size; ignored\n",
			       dnv_stripe_kind_str(m->s->kind), m->s->name, m->index, m->name);
		break;
	default:
		SPDK_NOTICELOG("%s %s: member %u (%s): event %d ignored\n",
			       dnv_stripe_kind_str(m->s->kind), m->s->name, m->index, m->name, type);
		break;
	}
}

/* ------------------------------------------------------------------ */
/* The control queue (DESIGN 4, rule 4)                                 */
/* ------------------------------------------------------------------ */

static void
dnv_stripe_op_free(struct dnv_stripe_op *op)
{
	if (!op->embedded) {
		free(op);
	}
}

/* Answer the running operation and end it; then the next one may run. */
static void
dnv_stripe_op_finish(struct dnv_stripe_op *op, int rc)
{
	struct dnv_stripe *s = op->s;

	assert(s->running == op);
	s->running = NULL;
	if (op->cb != NULL) {
		op->cb(op->cb_arg, rc, rc != 0 && op->msg[0] != '\0' ? op->msg : NULL);
	}
	dnv_stripe_op_free(op);
	dnv_stripe_kick(s);
}

/* End a delete that is answered once the object is gone (DESIGN 8). */
static void
dnv_stripe_op_wait_gone(struct dnv_stripe_op *op)
{
	struct dnv_stripe *s = op->s;

	assert(s->running == op);
	s->running = NULL;
	TAILQ_INSERT_TAIL(&s->delete_waiters, op, link);
	dnv_stripe_kick(s);
}

static void dnv_stripe_detach_run(struct dnv_stripe_op *op);
static void dnv_stripe_delete_run(struct dnv_stripe_op *op);
static void dnv_stripe_destruct_go(struct dnv_stripe *s);

static void
dnv_stripe_kick(struct dnv_stripe *s)
{
	struct dnv_stripe_op *op;

	if (s->kicking) {
		/* The loop below, further up the stack, goes on. */
		return;
	}
	s->kicking = true;
	while (s->running == NULL && (op = TAILQ_FIRST(&s->ops)) != NULL) {
		TAILQ_REMOVE(&s->ops, op, link);
		s->running = op;
		if (op->kind == DNV_STRIPE_OP_DETACH) {
			dnv_stripe_detach_run(op);
		} else {
			dnv_stripe_delete_run(op);
		}
	}
	s->kicking = false;
	/* DESIGN 8: a destruct holds back the io_device unregister until the
	 * running operation has ended; with "destructing" set, every queued
	 * one ended at once above. */
	if (s->running == NULL && s->destructing && !s->io_device_gone) {
		assert(TAILQ_EMPTY(&s->ops));
		dnv_stripe_destruct_go(s);
	}
}

/* ------------------------------------------------------------------ */
/* Detach after a REMOVE (DESIGN 7, steps 3 and 4)                      */
/* ------------------------------------------------------------------ */

static void
dnv_stripe_detached(struct dnv_stripe_op *op, int status)
{
	struct dnv_stripe *s = op->s;
	struct dnv_stripe_member *m = &s->members[op->slot];

	/* Every channel has put the slot's channel (DESIGN 4, rule 3). */
	dnv_stripe_member_close(m);
	dnv_stripe_set_mstate(m, DNV_STRIPE_CLOSED);
	SPDK_NOTICELOG("%s %s: member %u (%s) closed\n", dnv_stripe_kind_str(s->kind), s->name,
		       op->slot, m->name);
	dnv_stripe_op_finish(op, 0);
}

static void
dnv_stripe_detach_run(struct dnv_stripe_op *op)
{
	if (op->s->destructing) {
		/* Destruct closes every slot (DESIGN 7, step 2); no visit may
		 * start once it has run (DESIGN 8). */
		dnv_stripe_op_finish(op, 0);
		return;
	}
	dnv_stripe_ch_visit_detach(op, dnv_stripe_detached);
}

/* ------------------------------------------------------------------ */
/* Delete and destruct (DESIGN 8)                                       */
/* ------------------------------------------------------------------ */

static void
dnv_stripe_probe_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
}

static void
dnv_stripe_delete_run(struct dnv_stripe_op *op)
{
	struct dnv_stripe *s = op->s;
	struct spdk_bdev_desc *desc;
	int rc;

	if (s->deleting) {
		dnv_stripe_op_wait_gone(op);
		return;
	}
	/* DESIGN 8, delete step 1: no call reads a claim; a write open of a
	 * claimed bdev fails with -EPERM. Check and unregister in one step. */
	rc = spdk_bdev_open_ext(s->name, true, dnv_stripe_probe_event, NULL, &desc);
	if (rc == -EPERM) {
		if (s->kind == DNV_STRIPE_KIND_STRIPE) {
			dnv_stripe_fmt(op->msg, sizeof(op->msg), "stripe %s is claimed (a gate is on it); "
				       "release the gate first", s->name);
		} else {
			dnv_stripe_fmt(op->msg, sizeof(op->msg), "view %s is claimed (a clone uses it); "
				       "detach or unload the clone first", s->name);
		}
		dnv_stripe_op_finish(op, -EBUSY);
		return;
	}
	if (rc == -ENODEV) {
		/* The bdev layer unregisters it already; destruct follows. */
		s->deleting = true;
		dnv_stripe_op_wait_gone(op);
		return;
	}
	if (rc != 0) {
		dnv_stripe_fmt(op->msg, sizeof(op->msg), "cannot open %s %s: %s",
			       dnv_stripe_kind_str(s->kind), s->name, spdk_strerror(-rc));
		dnv_stripe_op_finish(op, rc);
		return;
	}
	spdk_bdev_close(desc);
	s->deleting = true;
	SPDK_NOTICELOG("%s %s: deleting\n", dnv_stripe_kind_str(s->kind), s->name);
	spdk_bdev_unregister(&s->bdev, NULL, NULL);
	dnv_stripe_op_wait_gone(op);
}

void
dnv_stripe_delete(const char *name, enum dnv_stripe_kind kind, dnv_stripe_done_cb cb, void *cb_arg)
{
	struct dnv_stripe *s;
	struct dnv_stripe_op *op;
	char msg[DNV_STRIPE_MSG_LEN];

	DNV_STRIPE_ASSERT_APP();
	s = dnv_stripe_find(name, kind);
	if (s == NULL) {
		snprintf(msg, sizeof(msg), "no %s named %s", dnv_stripe_kind_str(kind),
			 name != NULL ? name : "(none)");
		cb(cb_arg, -ENODEV, msg);
		return;
	}
	op = calloc(1, sizeof(*op));
	if (op == NULL) {
		cb(cb_arg, -ENOMEM, NULL);
		return;
	}
	op->kind = DNV_STRIPE_OP_DELETE;
	op->cb = cb;
	op->cb_arg = cb_arg;
	dnv_stripe_queue(s, op);
}

/* The io_device is gone: no channel and no visit is left (DESIGN 8). */
static void
dnv_stripe_io_device_unregistered(void *io_device)
{
	struct dnv_stripe *s = io_device;
	struct dnv_stripe_op *op;
	uint32_t i;

	DNV_STRIPE_ASSERT_APP();
	/* Close last (DESIGN 4, rule 3): every member channel has been put. */
	for (i = 0; i < s->nslots; i++) {
		dnv_stripe_member_close(&s->members[i]);
		if (dnv_stripe_mstate(&s->members[i]) != DNV_STRIPE_CLOSED) {
			dnv_stripe_set_mstate(&s->members[i], DNV_STRIPE_CLOSED);
		}
	}
	TAILQ_REMOVE(&g_stripes, s, link);
	SPDK_NOTICELOG("%s %s: deleted\n", dnv_stripe_kind_str(s->kind), s->name);
	while ((op = TAILQ_FIRST(&s->delete_waiters)) != NULL) {
		TAILQ_REMOVE(&s->delete_waiters, op, link);
		if (op->cb != NULL) {
			op->cb(op->cb_arg, 0, NULL);
		}
		dnv_stripe_op_free(op);
	}
	spdk_bdev_destruct_done(&s->bdev, 0);
	dnv_stripe_free(s);
}

static void
dnv_stripe_destruct_go(struct dnv_stripe *s)
{
	s->io_device_gone = true;
	spdk_io_device_unregister(s, dnv_stripe_io_device_unregistered);
}

/* DESIGN 8: after a delete or at shutdown. Never waits for the control
 * queue: it sets "deleting" at once and unregisters the io_device only once
 * the running operation has ended (dnv_stripe_kick). */
static int
dnv_stripe_destruct(void *ctx)
{
	struct dnv_stripe *s = ctx;

	DNV_STRIPE_ASSERT_APP();
	s->deleting = true;
	s->destructing = true;
	dnv_stripe_kick(s);
	return 1;
}

/* ------------------------------------------------------------------ */
/* Create (DESIGN 6, 8)                                                 */
/* ------------------------------------------------------------------ */

static void
dnv_stripe_unregistered_free(void *io_device)
{
	dnv_stripe_free(io_device);
}

/* Fill the bdev (DESIGN 5.1, 5.2, 5.3, 5.5, 6, 8), register the io_device
 * with a channel context sized for the slots, then the bdev. On a failure
 * every slot is closed, unless the layer registered the bdev and then
 * unregistered it itself: its destruct call tears the object down. */
static int
dnv_stripe_register(struct dnv_stripe *s, bool has_uuid, const struct spdk_uuid *uuid, char *msg,
		    size_t len)
{
	struct spdk_bdev *b = &s->bdev;
	uint32_t i;
	int rc;

	b->name = s->name;
	b->product_name = s->kind == DNV_STRIPE_KIND_STRIPE ? g_product_stripe : g_product_view;
	b->write_cache = 0;
	b->blocklen = s->block_size;
	b->blockcnt = s->size_blocks;
	/* Every read or write the layer hands down lies in one unit. */
	b->optimal_io_boundary = (uint32_t)dnv_stripe_unit_blocks(s);
	b->split_on_optimal_io_boundary = true;
	/* Unmap and Write Zeroes arrive whole (DESIGN 5.3). */
	b->max_unmap = 0;
	b->max_write_zeroes = 0;
	b->reset_io_drain_timeout = SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE;
	b->required_alignment = s->buf_align;
	if (has_uuid) {
		spdk_uuid_copy(&b->uuid, uuid);
	}
	b->ctxt = s;
	b->fn_table = &g_dnv_stripe_fn_table;
	b->module = &dnv_stripe_if;

	TAILQ_INSERT_TAIL(&g_stripes, s, link);
	spdk_io_device_register(s, dnv_stripe_ch_create, dnv_stripe_ch_destroy,
				(uint32_t)dnv_stripe_ch_ctx_size(s->nslots), s->name);

	rc = spdk_bdev_register(b);
	if (rc != 0) {
		dnv_stripe_fmt(msg, len, "cannot register bdev %s: %s", s->name, spdk_strerror(-rc));
		SPDK_ERRLOG("%s %s: cannot register: %s\n", dnv_stripe_kind_str(s->kind), s->name,
			    spdk_strerror(-rc));
		if (spdk_bdev_get_by_name(s->name) == b) {
			s->deleting = true;
			return rc;
		}
		TAILQ_REMOVE(&g_stripes, s, link);
		for (i = 0; i < s->nslots; i++) {
			dnv_stripe_member_close(&s->members[i]);
		}
		spdk_io_device_unregister(s, dnv_stripe_unregistered_free);
		return rc;
	}
	return 0;
}

static int
dnv_stripe_check_name(const char *name, enum dnv_stripe_kind kind, char *msg, size_t len)
{
	if (name == NULL || name[0] == '\0') {
		dnv_stripe_fmt(msg, len, "a %s needs a name", dnv_stripe_kind_str(kind));
		return -EINVAL;
	}
	if (dnv_stripe_find_any(name) != NULL || spdk_bdev_get_by_name(name) != NULL) {
		dnv_stripe_fmt(msg, len, "a bdev named %s exists", name);
		return -EEXIST;
	}
	return 0;
}

int
dnv_stripe_create(const struct dnv_stripe_create_args *a, struct dnv_stripe **out, char *msg,
		  size_t msg_len)
{
	struct spdk_bdev *bdevs[DNV_STRIPE_MAX_MEMBERS];
	struct dnv_stripe *s;
	uint32_t i, j, opened = 0;
	uint8_t align = 0;
	int rc;

	DNV_STRIPE_ASSERT_APP();
	rc = dnv_stripe_check_name(a->name, DNV_STRIPE_KIND_STRIPE, msg, msg_len);
	if (rc == 0) {
		rc = dnv_stripe_check_geometry(a->nmembers, a->unit, msg, msg_len);
	}
	if (rc != 0) {
		return rc;
	}
	/* By bdev, so that an alias counts too, and before any open, which
	 * would fail first for a duplicate (DESIGN 8). */
	for (i = 0; i < a->nmembers; i++) {
		if (a->members[i] == NULL || a->members[i][0] == '\0') {
			dnv_stripe_fmt(msg, msg_len, "member %u has no bdev name", i);
			return -EINVAL;
		}
		bdevs[i] = spdk_bdev_get_by_name(a->members[i]);
		if (bdevs[i] == NULL) {
			dnv_stripe_fmt(msg, msg_len, "no bdev named %s", a->members[i]);
			return -ENODEV;
		}
		for (j = 0; j < i; j++) {
			if (bdevs[j] == bdevs[i]) {
				dnv_stripe_fmt(msg, msg_len, "members %u (%s) and %u (%s) are the same bdev",
					       j, a->members[j], i, a->members[i]);
				return -EINVAL;
			}
		}
	}

	s = dnv_stripe_alloc(a->name, DNV_STRIPE_KIND_STRIPE, a->nmembers);
	if (s == NULL) {
		dnv_stripe_fmt(msg, msg_len, "out of memory");
		return -ENOMEM;
	}
	s->n = a->nmembers;
	for (i = 0; i < a->nmembers; i++) {
		rc = dnv_stripe_member_open(s, i, a->members[i], a->unit, msg, msg_len);
		if (rc != 0) {
			goto fail;
		}
		opened = i + 1;
		align = spdk_max(align, s->members[i].bdev->required_alignment);
	}
	s->buf_align = align;
	s->size_blocks = (uint64_t)s->n * s->members[0].num_blocks;

	rc = dnv_stripe_register(s, a->has_uuid, &a->uuid, msg, msg_len);
	if (rc != 0) {
		return rc;
	}
	SPDK_NOTICELOG("stripe %s: created over %u members, unit %" PRIu64 " blocks, %" PRIu64
		       " blocks of %u bytes\n", s->name, s->n, dnv_stripe_unit_blocks(s), s->size_blocks,
		       s->block_size);
	if (out != NULL) {
		*out = s;
	}
	return 0;

fail:
	for (i = 0; i < opened; i++) {
		dnv_stripe_member_close(&s->members[i]);
	}
	dnv_stripe_free(s);
	return rc;
}

int
dnv_stripe_view_create(const struct dnv_stripe_view_create_args *a, struct dnv_stripe **out,
		       char *msg, size_t msg_len)
{
	struct dnv_stripe *s;
	int rc;

	DNV_STRIPE_ASSERT_APP();
	rc = dnv_stripe_check_name(a->name, DNV_STRIPE_KIND_VIEW, msg, msg_len);
	if (rc == 0) {
		rc = dnv_stripe_check_geometry(a->count, a->unit, msg, msg_len);
	}
	if (rc != 0) {
		return rc;
	}
	if (a->index >= a->count) {
		dnv_stripe_fmt(msg, msg_len, "index %u is not below the count %u", a->index, a->count);
		return -EINVAL;
	}
	if (!a->has_uuid || spdk_uuid_is_null(&a->uuid)) {
		/* DESIGN 6, 15 point 8: the UUID is the clone's link. */
		dnv_stripe_fmt(msg, msg_len, "a view needs a UUID");
		return -EINVAL;
	}
	if (a->source == NULL || a->source[0] == '\0') {
		dnv_stripe_fmt(msg, msg_len, "a view needs a source bdev");
		return -EINVAL;
	}
	if (spdk_bdev_get_by_name(a->source) == NULL) {
		dnv_stripe_fmt(msg, msg_len, "no bdev named %s", a->source);
		return -ENODEV;
	}

	s = dnv_stripe_alloc(a->name, DNV_STRIPE_KIND_VIEW, 1);
	if (s == NULL) {
		dnv_stripe_fmt(msg, msg_len, "out of memory");
		return -ENOMEM;
	}
	s->n = a->count;
	s->index = a->index;
	rc = dnv_stripe_member_open(s, 0, a->source, a->unit, msg, msg_len);
	if (rc != 0) {
		dnv_stripe_free(s);
		return rc;
	}
	s->buf_align = s->members[0].bdev->required_alignment;
	s->size_blocks = s->members[0].num_blocks / s->n;

	rc = dnv_stripe_register(s, true, &a->uuid, msg, msg_len);
	if (rc != 0) {
		return rc;
	}
	SPDK_NOTICELOG("view %s: member %u of %u over %s, unit %" PRIu64 " blocks, %" PRIu64
		       " blocks of %u bytes\n", s->name, s->index, s->n, s->members[0].name,
		       dnv_stripe_unit_blocks(s), s->size_blocks, s->block_size);
	if (out != NULL) {
		*out = s;
	}
	return 0;
}

/* ------------------------------------------------------------------ */
/* bdev function table and module                                       */
/* ------------------------------------------------------------------ */

/* bdev_get_bdevs calls this on the app thread (the status reads names the
 * app thread may free). */
static int
dnv_stripe_dump_info_json(void *ctx, struct spdk_json_write_ctx *w)
{
	struct dnv_stripe *s = ctx;

	spdk_json_write_named_object_begin(w, s->kind == DNV_STRIPE_KIND_STRIPE ? g_product_stripe :
					   g_product_view);
	dnv_stripe_write_status_fields(w, s);
	spdk_json_write_object_end(w);
	return 0;
}

static void
dnv_stripe_write_config_json(struct spdk_bdev *bdev, struct spdk_json_write_ctx *w)
{
	/* Nothing: the lab creates stripes and views (DESIGN 1 point 3). */
}

static const struct spdk_bdev_fn_table g_dnv_stripe_fn_table = {
	.destruct		= dnv_stripe_destruct,
	.submit_request		= dnv_stripe_submit_request,
	.io_type_supported	= dnv_stripe_io_type_supported,
	.get_io_channel		= dnv_stripe_get_io_channel,
	.dump_info_json		= dnv_stripe_dump_info_json,
	.write_config_json	= dnv_stripe_write_config_json,
};

static int
dnv_stripe_module_init(void)
{
	return 0;
}

static void
dnv_stripe_module_fini(void)
{
	/* The bdev layer has destructed every stripe and view before this. */
}

/* One module for both kinds (DESIGN 15, point 7). No examine callbacks: a
 * stripe never assembles itself (DESIGN 8). */
struct spdk_bdev_module dnv_stripe_if = {
	.name		= "dnv_stripe",
	.module_init	= dnv_stripe_module_init,
	.module_fini	= dnv_stripe_module_fini,
	.get_ctx_size	= dnv_stripe_get_ctx_size,
};

SPDK_BDEV_MODULE_REGISTER(dnv_stripe, &dnv_stripe_if)
