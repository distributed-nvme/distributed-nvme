/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_concat: the bdev module, the concat registry, create, the control
 * queue (append, the detach after a REMOVE, delete), member events and
 * destruct (concat/design/DESIGN.md 1, 2, 3.5, 5, 6, 7).
 *
 * Everything here runs on the app thread (DESIGN 3.5): the RPC handlers
 * call it there, members are opened there so their events come there, and
 * the bdev layer calls destruct there. So the registry and each concat's
 * control fields need no lock; what the IO path reads is published with
 * atomics (dnv_concat_internal.h).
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

#include "dnv_concat_internal.h"

SPDK_LOG_REGISTER_COMPONENT(dnv_concat)

static TAILQ_HEAD(, dnv_concat) g_concats = TAILQ_HEAD_INITIALIZER(g_concats);
static char g_product_name[] = "dnv_concat";
static const struct spdk_bdev_fn_table g_dnv_concat_fn_table;

static void dnv_concat_kick(struct dnv_concat *c);

static void dnv_concat_fmt(char *msg, size_t len, const char *fmt, ...)
__attribute__((format(printf, 3, 4)));

static void
dnv_concat_fmt(char *msg, size_t len, const char *fmt, ...)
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

struct dnv_concat *
dnv_concat_find(const char *name)
{
	struct dnv_concat *c;

	DNV_CONCAT_ASSERT_APP();
	if (name == NULL) {
		return NULL;
	}
	TAILQ_FOREACH(c, &g_concats, link) {
		if (strcmp(c->name, name) == 0) {
			return c;
		}
	}
	return NULL;
}

struct dnv_concat *
dnv_concat_first(void)
{
	DNV_CONCAT_ASSERT_APP();
	return TAILQ_FIRST(&g_concats);
}

struct dnv_concat *
dnv_concat_next(struct dnv_concat *c)
{
	return TAILQ_NEXT(c, link);
}

const char *
dnv_concat_state_str(const struct dnv_concat *c)
{
	return c->deleting ? "deleting" : "online";
}

const char *
dnv_concat_mstate_str(uint32_t state)
{
	switch (state) {
	case DNV_CONCAT_ATTACHING:
		return "attaching";
	case DNV_CONCAT_PRESENT:
		return "present";
	case DNV_CONCAT_REMOVED:
		return "removed";
	case DNV_CONCAT_CLOSED:
		return "closed";
	default:
		return "unknown";
	}
}

bool
dnv_concat_operation_str(const struct dnv_concat *c, char *buf, size_t len)
{
	const struct dnv_concat_op *op = c->running;

	if (op == NULL) {
		if (c->deleting) {
			snprintf(buf, len, "delete");
			return true;
		}
		return false;
	}
	switch (op->kind) {
	case DNV_CONCAT_OP_APPEND:
		snprintf(buf, len, "append %s", op->member);
		break;
	case DNV_CONCAT_OP_DETACH:
		snprintf(buf, len, "detach %u", op->slot);
		break;
	default:
		snprintf(buf, len, "delete");
		break;
	}
	return true;
}

/* ------------------------------------------------------------------ */
/* Members: open, check, close (DESIGN 5.1-5.3, 7)                      */
/* ------------------------------------------------------------------ */

static void dnv_concat_member_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev,
				    void *event_ctx);

/* A slot as it is before an append fills it (DESIGN 3.1: never inside the
 * published count while it changes). */
static void
dnv_concat_member_init(struct dnv_concat *c, uint32_t s)
{
	struct dnv_concat_member *m = &c->members[s];

	m->c = c;
	m->index = s;
	m->desc = NULL;
	m->bdev = NULL;
	free(m->name);
	m->name = NULL;
	m->offset_blocks = 0;
	m->num_blocks = 0;
	dnv_concat_set_mstate(m, DNV_CONCAT_ATTACHING);
	__atomic_store_n(&m->errors, 0, __ATOMIC_RELAXED);
	__atomic_store_n(&m->refused, 0, __ATOMIC_RELAXED);
	__atomic_store_n(&m->unmaps, 0, __ATOMIC_RELAXED);
	__atomic_store_n(&m->write_zeroes, 0, __ATOMIC_RELAXED);
	__atomic_store_n(&m->last_error, 0, __ATOMIC_RELAXED);
	memset(&m->detach_op, 0, sizeof(m->detach_op));
	m->detach_op.kind = DNV_CONCAT_OP_DETACH;
	m->detach_op.c = c;
	m->detach_op.slot = s;
	m->detach_op.embedded = true;
}

/* Close a member's descriptor, which drops the claim (DESIGN 5.3, 6.4). The
 * name stays for the status. */
static void
dnv_concat_member_close(struct dnv_concat_member *m)
{
	if (m->desc != NULL) {
		spdk_bdev_close(m->desc);
		m->desc = NULL;
	}
}

/* All of a member's IO types must be native (DESIGN 4.3): the registered
 * bitmap is the member module's own answer. */
static bool
dnv_concat_native(const struct spdk_bdev *bdev, enum spdk_bdev_io_type type)
{
	return (bdev->io_type_supported & (1u << (uint32_t)type)) != 0;
}

/*
 * Open, claim and check the member of that name for slot s of c (DESIGN
 * 5.1-5.3). At create, the first member sets the block size and the
 * alignment is checked against it. On success the slot holds the
 * descriptor, bdev, name and size (not yet the offset, not published);
 * else everything opened is closed.
 */
static int
dnv_concat_member_open(struct dnv_concat *c, uint32_t s, const char *name, uint64_t alignment,
		       bool at_create, char *msg, size_t len)
{
	struct dnv_concat_member *m = &c->members[s];
	struct spdk_bdev_claim_opts opts;
	struct spdk_bdev *bdev;
	uint64_t num, align_blocks;
	uint32_t bs, i;
	int rc;

	if (name == NULL || name[0] == '\0') {
		dnv_concat_fmt(msg, len, "member %u has no bdev name", s);
		return -EINVAL;
	}
	/* By bdev, so that an alias counts too, and before the open, which
	 * would fail first for a duplicate (DESIGN 5.1). */
	bdev = spdk_bdev_get_by_name(name);
	if (bdev == NULL) {
		dnv_concat_fmt(msg, len, "no bdev named %s", name);
		return -ENODEV;
	}
	if (bdev == &c->bdev || bdev->module == &dnv_concat_if) {
		dnv_concat_fmt(msg, len, "%s is a dnv_concat; a concat cannot be a member", name);
		return -EINVAL;
	}
	for (i = 0; i < s; i++) {
		if (dnv_concat_mstate(&c->members[i]) != DNV_CONCAT_CLOSED && c->members[i].bdev == bdev) {
			dnv_concat_fmt(msg, len, "%s is already member %u of concat %s", name, i, c->name);
			return -EINVAL;
		}
	}

	m->name = strdup(name);
	if (m->name == NULL) {
		dnv_concat_fmt(msg, len, "out of memory");
		return -ENOMEM;
	}
	rc = spdk_bdev_open_ext(name, true, dnv_concat_member_event, m, &m->desc);
	if (rc != 0) {
		m->desc = NULL;
		dnv_concat_fmt(msg, len, "cannot open %s for writing: %s", name, spdk_strerror(-rc));
		return rc;
	}
	bdev = spdk_bdev_desc_get_bdev(m->desc);

	/* DESIGN 5.2: READ_MANY_WRITE_ONE, dropped when the descriptor closes. */
	spdk_bdev_claim_opts_init(&opts, sizeof(opts));
	snprintf(opts.name, sizeof(opts.name), "dnv_concat %s", c->name);
	rc = spdk_bdev_module_claim_bdev_desc(m->desc, SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE, &opts,
					      &dnv_concat_if);
	if (rc != 0) {
		dnv_concat_fmt(msg, len, "cannot claim %s: %s", name, spdk_strerror(-rc));
		goto fail;
	}

	/* DESIGN 1.4, 1.5, 4.3, 7. */
	bs = spdk_bdev_get_block_size(bdev);
	num = spdk_bdev_get_num_blocks(bdev);
	if (at_create && s == 0) {
		align_blocks = bs != 0 ? alignment / bs : 0;
		if (bs == 0 || alignment % bs != 0 || align_blocks == 0 || align_blocks > UINT32_MAX) {
			dnv_concat_fmt(msg, len, "alignment %" PRIu64 " must be a non-zero multiple of the "
				       "block size %u, at most %u blocks", alignment, bs, UINT32_MAX);
			rc = -EINVAL;
			goto fail;
		}
		c->block_size = bs;
		c->align_blocks = align_blocks;
	}
	if (bs != c->block_size) {
		dnv_concat_fmt(msg, len, "%s has %u-byte blocks, the concat %u", name, bs, c->block_size);
		rc = -EINVAL;
		goto fail;
	}
	if (spdk_bdev_get_md_size(bdev) != 0 || spdk_bdev_get_dif_type(bdev) != SPDK_DIF_DISABLE) {
		dnv_concat_fmt(msg, len, "%s has per-block metadata or DIF, which a concat does not carry",
			       name);
		rc = -EINVAL;
		goto fail;
	}
	if (spdk_bdev_has_write_cache(bdev)) {
		/* DESIGN 1.8, 13 point 6: the concat reports no write cache and
		 * offers no flush, so a member must not hold acknowledged
		 * writes in a volatile cache. */
		dnv_concat_fmt(msg, len, "%s has a volatile write cache, and a concat offers no flush",
			       name);
		rc = -EINVAL;
		goto fail;
	}
	if (num == 0 || num % c->align_blocks != 0) {
		dnv_concat_fmt(msg, len, "the size of %s (%" PRIu64 " blocks) is not a non-zero multiple "
			       "of the alignment (%" PRIu64 " blocks)", name, num, c->align_blocks);
		rc = -EINVAL;
		goto fail;
	}
	if (num > UINT64_MAX - c->size_blocks) {
		dnv_concat_fmt(msg, len, "%s would make the concat too large", name);
		rc = -EINVAL;
		goto fail;
	}
	if (!dnv_concat_native(bdev, SPDK_BDEV_IO_TYPE_READ) ||
	    !dnv_concat_native(bdev, SPDK_BDEV_IO_TYPE_WRITE) ||
	    !dnv_concat_native(bdev, SPDK_BDEV_IO_TYPE_UNMAP) ||
	    !dnv_concat_native(bdev, SPDK_BDEV_IO_TYPE_WRITE_ZEROES)) {
		dnv_concat_fmt(msg, len, "%s lacks native read, write, Unmap or Write Zeroes", name);
		rc = -ENOTSUP;
		goto fail;
	}
	if (!at_create && bdev->required_alignment > c->buf_align) {
		/* DESIGN 7, 13 point 5. */
		dnv_concat_fmt(msg, len, "%s needs a buffer alignment of 2^%u bytes, the concat has 2^%u",
			       name, bdev->required_alignment, c->buf_align);
		rc = -EINVAL;
		goto fail;
	}
	m->bdev = bdev;
	m->num_blocks = num;
	return 0;

fail:
	dnv_concat_member_close(m);
	return rc;
}

/* ------------------------------------------------------------------ */
/* Removal of a member (DESIGN 6)                                       */
/* ------------------------------------------------------------------ */

static void
dnv_concat_queue(struct dnv_concat *c, struct dnv_concat_op *op)
{
	op->c = c;
	TAILQ_INSERT_TAIL(&c->ops, op, link);
	dnv_concat_kick(c);
}

static void
dnv_concat_member_removed(struct dnv_concat_member *m)
{
	struct dnv_concat *c = m->c;
	uint32_t st = dnv_concat_mstate(m);

	if (st != DNV_CONCAT_ATTACHING && st != DNV_CONCAT_PRESENT) {
		return;
	}
	/* DESIGN 6.1: at once, one word; size, offsets and registration stay. */
	dnv_concat_set_mstate(m, DNV_CONCAT_REMOVED);
	SPDK_NOTICELOG("concat %s: member %u (%s) removed; its range fails IO from now on\n", c->name,
		       m->index, m->name);
	if (st == DNV_CONCAT_ATTACHING) {
		/* The append rolls back (DESIGN 5.6). */
		return;
	}
	if (c->destructing) {
		/* Destruct closes it once every channel is gone (DESIGN 6.2).
		 * Before destruct, even while a delete waits for the concat's
		 * openers to close, the detach runs, so that the member's own
		 * unregister does not wait for them. */
		return;
	}
	dnv_concat_queue(c, &m->detach_op);
}

static void
dnv_concat_member_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *event_ctx)
{
	struct dnv_concat_member *m = event_ctx;

	DNV_CONCAT_ASSERT_APP();
	switch (type) {
	case SPDK_BDEV_EVENT_REMOVE:
		dnv_concat_member_removed(m);
		break;
	case SPDK_BDEV_EVENT_RESIZE:
		/* The layout is fixed at attach (DESIGN 6). */
		SPDK_NOTICELOG("concat %s: member %u (%s) changed size; ignored\n", m->c->name, m->index,
			       m->name);
		break;
	default:
		SPDK_NOTICELOG("concat %s: member %u (%s): event %d ignored\n", m->c->name, m->index,
			       m->name, type);
		break;
	}
}

/* ------------------------------------------------------------------ */
/* The control queue (DESIGN 3.5)                                       */
/* ------------------------------------------------------------------ */

static void
dnv_concat_op_free(struct dnv_concat_op *op)
{
	if (!op->embedded) {
		free(op->member);
		free(op);
	}
}

/* Answer the running operation and end it: the answer sees the concat
 * with no operation running, then the next one may run. */
static void
dnv_concat_op_finish(struct dnv_concat_op *op, int rc)
{
	struct dnv_concat *c = op->c;

	assert(c->running == op);
	c->running = NULL;
	if (op->cb != NULL) {
		op->cb(op->cb_arg, c, rc, rc != 0 && op->msg[0] != '\0' ? op->msg : NULL);
	}
	dnv_concat_op_free(op);
	dnv_concat_kick(c);
}

/* End a delete that is answered once the concat is gone (DESIGN 7). */
static void
dnv_concat_op_wait_gone(struct dnv_concat_op *op)
{
	struct dnv_concat *c = op->c;

	assert(c->running == op);
	c->running = NULL;
	TAILQ_INSERT_TAIL(&c->delete_waiters, op, link);
	dnv_concat_kick(c);
}

static void dnv_concat_append_run(struct dnv_concat_op *op);
static void dnv_concat_detach_run(struct dnv_concat_op *op);
static void dnv_concat_delete_run(struct dnv_concat_op *op);
static void dnv_concat_destruct_go(struct dnv_concat *c);

static void
dnv_concat_kick(struct dnv_concat *c)
{
	struct dnv_concat_op *op;

	if (c->kicking) {
		/* The loop below, further up the stack, goes on. */
		return;
	}
	c->kicking = true;
	while (c->running == NULL && (op = TAILQ_FIRST(&c->ops)) != NULL) {
		TAILQ_REMOVE(&c->ops, op, link);
		c->running = op;
		switch (op->kind) {
		case DNV_CONCAT_OP_APPEND:
			dnv_concat_append_run(op);
			break;
		case DNV_CONCAT_OP_DETACH:
			dnv_concat_detach_run(op);
			break;
		default:
			dnv_concat_delete_run(op);
			break;
		}
	}
	c->kicking = false;
	/* DESIGN 7: a destruct holds back the io_device unregister until the
	 * running operation has ended; with "deleting" set, every queued one
	 * ended at once above. */
	if (c->running == NULL && c->destructing && !c->io_device_gone) {
		assert(TAILQ_EMPTY(&c->ops));
		dnv_concat_destruct_go(c);
	}
}

/* ------------------------------------------------------------------ */
/* Append (DESIGN 5)                                                    */
/* ------------------------------------------------------------------ */

static void
dnv_concat_append_released(struct dnv_concat_op *op, int status)
{
	struct dnv_concat *c = op->c;
	struct dnv_concat_member *m = &c->members[op->slot];

	/* Every channel has put the member's channel: close and clear. */
	dnv_concat_member_close(m);
	dnv_concat_member_init(c, op->slot);
	SPDK_NOTICELOG("concat %s: append of %s rolled back: %s\n", c->name, op->member, op->msg);
	dnv_concat_op_finish(op, op->rc);
}

static void
dnv_concat_append_attached(struct dnv_concat_op *op, int status)
{
	struct dnv_concat *c = op->c;
	struct dnv_concat_member *m = &c->members[op->slot];
	int rc;

	if (status != 0) {
		op->rc = -ENOMEM;
		dnv_concat_fmt(op->msg, sizeof(op->msg), "a thread got no IO channel of %s", op->member);
	} else if (dnv_concat_mstate(m) == DNV_CONCAT_REMOVED) {
		op->rc = -ENODEV;
		dnv_concat_fmt(op->msg, sizeof(op->msg), "%s was removed during the append", op->member);
	} else if (c->deleting) {
		/* DESIGN 5.7: no notify after a destruct. */
		op->rc = -ENODEV;
		dnv_concat_fmt(op->msg, sizeof(op->msg), "concat %s is being deleted", c->name);
	} else {
		/* DESIGN 3.2, 5.7: every channel holds the member; the size last. */
		dnv_concat_set_mstate(m, DNV_CONCAT_PRESENT);
		c->size_blocks += m->num_blocks;
		rc = spdk_bdev_notify_blockcnt_change(&c->bdev, c->size_blocks);
		if (rc != 0) {
			/* It refuses only a shrink (DESIGN 5.7): cannot happen. */
			SPDK_ERRLOG("concat %s: the bdev layer refused the new size %" PRIu64 ": %s\n",
				    c->name, c->size_blocks, spdk_strerror(-rc));
		}
		SPDK_NOTICELOG("concat %s: member %u (%s) appended at block %" PRIu64 ", %" PRIu64
			       " blocks; %" PRIu64 " blocks now\n", c->name, op->slot, m->name,
			       m->offset_blocks, m->num_blocks, c->size_blocks);
		dnv_concat_op_finish(op, rc);
		return;
	}
	/* DESIGN 5.6: unpublish, then every channel puts the member's channel;
	 * the size never changed. */
	__atomic_store_n(&c->count, op->slot, __ATOMIC_RELEASE);
	dnv_concat_ch_visit(op, DNV_CONCAT_VISIT_RELEASE, dnv_concat_append_released);
}

static void
dnv_concat_append_run(struct dnv_concat_op *op)
{
	struct dnv_concat *c = op->c;
	uint32_t n = c->count;
	struct dnv_concat_member *m;
	int rc;

	if (c->deleting) {
		dnv_concat_fmt(op->msg, sizeof(op->msg), "concat %s is being deleted", c->name);
		dnv_concat_op_finish(op, -ENODEV);
		return;
	}
	if (n >= DNV_CONCAT_MAX_MEMBERS) {
		dnv_concat_fmt(op->msg, sizeof(op->msg), "concat %s has %u members, the most it takes",
			       c->name, n);
		dnv_concat_op_finish(op, -E2BIG);
		return;
	}
	dnv_concat_member_init(c, n);
	rc = dnv_concat_member_open(c, n, op->member, 0, false, op->msg, sizeof(op->msg));
	if (rc != 0) {
		dnv_concat_member_init(c, n);
		dnv_concat_op_finish(op, rc);
		return;
	}
	m = &c->members[n];
	m->offset_blocks = c->size_blocks;
	op->slot = n;
	/* DESIGN 3.1, 5.4: the slot is complete; publish the count. */
	__atomic_store_n(&c->count, n + 1, __ATOMIC_RELEASE);
	dnv_concat_ch_visit(op, DNV_CONCAT_VISIT_ATTACH, dnv_concat_append_attached);
}

void
dnv_concat_append(const char *name, const char *member, dnv_concat_done_cb cb, void *cb_arg)
{
	struct dnv_concat *c;
	struct dnv_concat_op *op;
	char msg[DNV_CONCAT_MSG_LEN];

	DNV_CONCAT_ASSERT_APP();
	c = dnv_concat_find(name);
	if (c == NULL) {
		snprintf(msg, sizeof(msg), "no concat named %s", name != NULL ? name : "(none)");
		cb(cb_arg, NULL, -ENODEV, msg);
		return;
	}
	if (member == NULL || member[0] == '\0') {
		cb(cb_arg, c, -EINVAL, "the member has no bdev name");
		return;
	}
	op = calloc(1, sizeof(*op));
	if (op != NULL) {
		op->member = strdup(member);
	}
	if (op == NULL || op->member == NULL) {
		free(op);
		cb(cb_arg, c, -ENOMEM, NULL);
		return;
	}
	op->kind = DNV_CONCAT_OP_APPEND;
	op->cb = cb;
	op->cb_arg = cb_arg;
	dnv_concat_queue(c, op);
}

/* ------------------------------------------------------------------ */
/* Detach after a REMOVE (DESIGN 6.3, 6.4)                              */
/* ------------------------------------------------------------------ */

static void
dnv_concat_detached(struct dnv_concat_op *op, int status)
{
	struct dnv_concat *c = op->c;
	struct dnv_concat_member *m = &c->members[op->slot];

	/* Every channel has put the member's channel (DESIGN 3.4). */
	dnv_concat_member_close(m);
	dnv_concat_set_mstate(m, DNV_CONCAT_CLOSED);
	SPDK_NOTICELOG("concat %s: member %u (%s) closed\n", c->name, op->slot, m->name);
	dnv_concat_op_finish(op, 0);
}

static void
dnv_concat_detach_run(struct dnv_concat_op *op)
{
	if (op->c->destructing) {
		/* Destruct closes every member (DESIGN 6.2); no visit may start
		 * once it has run (DESIGN 7). */
		dnv_concat_op_finish(op, 0);
		return;
	}
	dnv_concat_ch_visit(op, DNV_CONCAT_VISIT_DETACH, dnv_concat_detached);
}

/* ------------------------------------------------------------------ */
/* Delete and destruct (DESIGN 7)                                       */
/* ------------------------------------------------------------------ */

static void
dnv_concat_probe_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
}

static void
dnv_concat_delete_run(struct dnv_concat_op *op)
{
	struct dnv_concat *c = op->c;
	struct spdk_bdev_desc *desc;
	int rc;

	if (c->deleting) {
		dnv_concat_op_wait_gone(op);
		return;
	}
	/* DESIGN 7: no call reads a claim; a write open of a claimed bdev
	 * fails with -EPERM. Check and unregister in one step. */
	rc = spdk_bdev_open_ext(c->name, true, dnv_concat_probe_event, NULL, &desc);
	if (rc == -EPERM) {
		dnv_concat_fmt(op->msg, sizeof(op->msg), "concat %s is claimed (an lvol store is on it); "
			       "unload the store first", c->name);
		dnv_concat_op_finish(op, -EBUSY);
		return;
	}
	if (rc == -ENODEV) {
		/* The bdev layer unregisters it already; destruct follows. */
		c->deleting = true;
		dnv_concat_op_wait_gone(op);
		return;
	}
	if (rc != 0) {
		dnv_concat_fmt(op->msg, sizeof(op->msg), "cannot open concat %s: %s", c->name,
			       spdk_strerror(-rc));
		dnv_concat_op_finish(op, rc);
		return;
	}
	spdk_bdev_close(desc);
	c->deleting = true;
	SPDK_NOTICELOG("concat %s: deleting\n", c->name);
	spdk_bdev_unregister(&c->bdev, NULL, NULL);
	dnv_concat_op_wait_gone(op);
}

void
dnv_concat_delete(const char *name, dnv_concat_done_cb cb, void *cb_arg)
{
	struct dnv_concat *c;
	struct dnv_concat_op *op;
	char msg[DNV_CONCAT_MSG_LEN];

	DNV_CONCAT_ASSERT_APP();
	c = dnv_concat_find(name);
	if (c == NULL) {
		snprintf(msg, sizeof(msg), "no concat named %s", name != NULL ? name : "(none)");
		cb(cb_arg, NULL, -ENODEV, msg);
		return;
	}
	op = calloc(1, sizeof(*op));
	if (op == NULL) {
		cb(cb_arg, c, -ENOMEM, NULL);
		return;
	}
	op->kind = DNV_CONCAT_OP_DELETE;
	op->cb = cb;
	op->cb_arg = cb_arg;
	dnv_concat_queue(c, op);
}

static void
dnv_concat_free(struct dnv_concat *c)
{
	uint32_t s;

	for (s = 0; s < DNV_CONCAT_MAX_MEMBERS; s++) {
		free(c->members[s].name);
	}
	free(c->name);
	free(c);
}

/* The io_device is gone: no channel and no visit is left (DESIGN 7). */
static void
dnv_concat_io_device_unregistered(void *io_device)
{
	struct dnv_concat *c = io_device;
	struct dnv_concat_op *op;
	uint32_t n = c->count;
	uint32_t s;

	DNV_CONCAT_ASSERT_APP();
	/* Close last (DESIGN 3.4): every member channel has been put. */
	for (s = 0; s < n; s++) {
		dnv_concat_member_close(&c->members[s]);
		if (dnv_concat_mstate(&c->members[s]) != DNV_CONCAT_CLOSED) {
			dnv_concat_set_mstate(&c->members[s], DNV_CONCAT_CLOSED);
		}
	}
	TAILQ_REMOVE(&g_concats, c, link);
	SPDK_NOTICELOG("concat %s: deleted\n", c->name);
	while ((op = TAILQ_FIRST(&c->delete_waiters)) != NULL) {
		TAILQ_REMOVE(&c->delete_waiters, op, link);
		if (op->cb != NULL) {
			op->cb(op->cb_arg, NULL, 0, NULL);
		}
		dnv_concat_op_free(op);
	}
	spdk_bdev_destruct_done(&c->bdev, 0);
	dnv_concat_free(c);
}

static void
dnv_concat_destruct_go(struct dnv_concat *c)
{
	c->io_device_gone = true;
	spdk_io_device_unregister(c, dnv_concat_io_device_unregistered);
}

/* DESIGN 7: after a delete or at shutdown. Never waits for the control
 * queue: it sets "deleting" at once and unregisters the io_device only
 * once the running operation has ended (dnv_concat_kick). */
static int
dnv_concat_destruct(void *ctx)
{
	struct dnv_concat *c = ctx;

	DNV_CONCAT_ASSERT_APP();
	c->deleting = true;
	c->destructing = true;
	dnv_concat_kick(c);
	return 1;
}

/* ------------------------------------------------------------------ */
/* Create (DESIGN 7)                                                    */
/* ------------------------------------------------------------------ */

static void
dnv_concat_unregistered_free(void *io_device)
{
	dnv_concat_free(io_device);
}

int
dnv_concat_create(const struct dnv_concat_create_args *a, struct dnv_concat **out, char *msg,
		  size_t msg_len)
{
	struct dnv_concat *c;
	struct spdk_bdev *b;
	uint32_t i, s;
	uint8_t align = 0;
	int rc;

	DNV_CONCAT_ASSERT_APP();
	if (a->name == NULL || a->name[0] == '\0') {
		dnv_concat_fmt(msg, msg_len, "a concat needs a name");
		return -EINVAL;
	}
	if (a->nmembers == 0) {
		dnv_concat_fmt(msg, msg_len, "a concat needs at least one member");
		return -EINVAL;
	}
	if (a->nmembers > DNV_CONCAT_MAX_MEMBERS) {
		dnv_concat_fmt(msg, msg_len, "a concat takes at most %u members (got %u)",
			       DNV_CONCAT_MAX_MEMBERS, a->nmembers);
		return -E2BIG;
	}
	if (a->alignment == 0) {
		dnv_concat_fmt(msg, msg_len, "the alignment must not be 0");
		return -EINVAL;
	}
	if (dnv_concat_find(a->name) != NULL || spdk_bdev_get_by_name(a->name) != NULL) {
		dnv_concat_fmt(msg, msg_len, "a bdev named %s exists", a->name);
		return -EEXIST;
	}

	c = calloc(1, sizeof(*c));
	if (c == NULL) {
		dnv_concat_fmt(msg, msg_len, "out of memory");
		return -ENOMEM;
	}
	c->name = strdup(a->name);
	if (c->name == NULL) {
		free(c);
		dnv_concat_fmt(msg, msg_len, "out of memory");
		return -ENOMEM;
	}
	TAILQ_INIT(&c->ops);
	TAILQ_INIT(&c->delete_waiters);
	for (s = 0; s < DNV_CONCAT_MAX_MEMBERS; s++) {
		dnv_concat_member_init(c, s);
	}

	for (i = 0; i < a->nmembers; i++) {
		rc = dnv_concat_member_open(c, i, a->members[i], a->alignment, true, msg, msg_len);
		if (rc != 0) {
			goto fail;
		}
		c->members[i].offset_blocks = c->size_blocks;
		c->size_blocks += c->members[i].num_blocks;
		align = spdk_max(align, c->members[i].bdev->required_alignment);
	}
	c->buf_align = align;

	/* DESIGN 4.2, 4.4, 7. */
	b = &c->bdev;
	b->name = c->name;
	b->product_name = g_product_name;
	b->write_cache = 0;
	b->blocklen = c->block_size;
	b->blockcnt = c->size_blocks;
	b->optimal_io_boundary = (uint32_t)c->align_blocks;
	b->split_on_optimal_io_boundary = true;
	b->reset_io_drain_timeout = SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE;
	b->required_alignment = c->buf_align;
	if (a->has_uuid) {
		spdk_uuid_copy(&b->uuid, &a->uuid);
	}
	b->ctxt = c;
	b->fn_table = &g_dnv_concat_fn_table;
	b->module = &dnv_concat_if;

	for (i = 0; i < a->nmembers; i++) {
		dnv_concat_set_mstate(&c->members[i], DNV_CONCAT_PRESENT);
	}
	__atomic_store_n(&c->count, a->nmembers, __ATOMIC_RELEASE);
	TAILQ_INSERT_TAIL(&g_concats, c, link);
	spdk_io_device_register(c, dnv_concat_ch_create, dnv_concat_ch_destroy,
				sizeof(struct dnv_concat_channel), c->name);

	rc = spdk_bdev_register(b);
	if (rc != 0) {
		dnv_concat_fmt(msg, msg_len, "cannot register bdev %s: %s", c->name, spdk_strerror(-rc));
		SPDK_ERRLOG("concat %s: %s\n", c->name, msg != NULL ? msg : "");
		if (spdk_bdev_get_by_name(c->name) == b) {
			/* Registered, then unregistered by the bdev layer itself:
			 * its destruct call tears the concat down. */
			c->deleting = true;
			return rc;
		}
		TAILQ_REMOVE(&g_concats, c, link);
		for (s = 0; s < a->nmembers; s++) {
			dnv_concat_member_close(&c->members[s]);
		}
		spdk_io_device_unregister(c, dnv_concat_unregistered_free);
		return rc;
	}
	SPDK_NOTICELOG("concat %s: created with %u members, %" PRIu64 " blocks of %u bytes, "
		       "alignment %" PRIu64 " blocks\n", c->name, a->nmembers, c->size_blocks,
		       c->block_size, c->align_blocks);
	if (out != NULL) {
		*out = c;
	}
	return 0;

fail:
	for (s = 0; s <= i && s < a->nmembers; s++) {
		dnv_concat_member_close(&c->members[s]);
	}
	dnv_concat_free(c);
	return rc;
}

/* ------------------------------------------------------------------ */
/* bdev function table and module                                       */
/* ------------------------------------------------------------------ */

/* bdev_get_bdevs calls this on the app thread (the status reads names the
 * app thread may free). */
static int
dnv_concat_dump_info_json(void *ctx, struct spdk_json_write_ctx *w)
{
	spdk_json_write_named_object_begin(w, "dnv_concat");
	dnv_concat_write_status_fields(w, ctx);
	spdk_json_write_object_end(w);
	return 0;
}

static void
dnv_concat_write_config_json(struct spdk_bdev *bdev, struct spdk_json_write_ctx *w)
{
	/* Nothing: the agent creates concats (DESIGN 1.2). */
}

static const struct spdk_bdev_fn_table g_dnv_concat_fn_table = {
	.destruct		= dnv_concat_destruct,
	.submit_request		= dnv_concat_submit_request,
	.io_type_supported	= dnv_concat_io_type_supported,
	.get_io_channel		= dnv_concat_get_io_channel,
	.dump_info_json		= dnv_concat_dump_info_json,
	.write_config_json	= dnv_concat_write_config_json,
};

static int
dnv_concat_module_init(void)
{
	return 0;
}

static void
dnv_concat_module_fini(void)
{
	/* The bdev layer has destructed every concat before this. */
}

/* No examine callbacks: a concat never assembles itself (DESIGN 1.2, 7). */
struct spdk_bdev_module dnv_concat_if = {
	.name		= "dnv_concat",
	.module_init	= dnv_concat_module_init,
	.module_fini	= dnv_concat_module_fini,
	.get_ctx_size	= dnv_concat_get_ctx_size,
};

SPDK_BDEV_MODULE_REGISTER(dnv_concat, &dnv_concat_if)
