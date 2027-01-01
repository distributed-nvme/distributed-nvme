/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_gate: the bdev module, the gate registry, create, attach and its
 * checks, the states (suspend and drain, hold on error, resume and replay,
 * deadlines, release, base removal), delete, destruct, set_mode, set_lease,
 * set_options and shutdown (gate/design/DESIGN.md 1, 3, 5, 6).
 *
 * Everything here runs on the gate thread, the app thread (DESIGN 3): RPC
 * handlers call it there, bases are opened there so their events come
 * there, the gate poller runs there, walks end there and channels send
 * their messages there. So a gate's control fields need no lock; what the
 * channels read is published under the gate's spinlock.
 */

#include "spdk/stdinc.h"
#include "spdk/bdev.h"
#include "spdk/bdev_module.h"
#include "spdk/env.h"
#include "spdk/likely.h"
#include "spdk/log.h"
#include "spdk/string.h"
#include "spdk/thread.h"
#include "spdk/util.h"
#include "spdk/uuid.h"

#include "dnv_mirror.h"
#include "dnv_gate_internal.h"

/* Weak: a dnv_tgt without the mirror links; set_lease then answers
 * -ENOTSUP (DESIGN 14). */
#pragma weak dnv_mirror_lease_flag
#pragma weak dnv_mirror_lease_valid_until

/* The flag's values are the mirror's (dnv_gate_internal.h): 0 serves, 2 is
 * not serving, anything else (the mirror's 1) is lost. */
SPDK_STATIC_ASSERT(DNV_MIRROR_LEASE_SERVING == 0 &&
		   DNV_GATE_LEASE_NOT_SERVING == DNV_MIRROR_LEASE_NOT_SERVING &&
		   DNV_MIRROR_LEASE_LOST != 0 && DNV_MIRROR_LEASE_LOST != DNV_MIRROR_LEASE_NOT_SERVING,
		   "the gate must read the lease flag's values as the mirror writes them");

SPDK_LOG_REGISTER_COMPONENT(dnv_gate)

static TAILQ_HEAD(, dnv_gate) g_gates = TAILQ_HEAD_INITIALIZER(g_gates);
static bool g_gate_shutdown;
static char g_product_name[] = "dnv_gate";
static const struct spdk_bdev_fn_table g_dnv_gate_fn_table;

static void gate_fmt(char *msg, size_t len, const char *fmt, ...) __attribute__((format(printf, 3, 4)));

static void
gate_fmt(char *msg, size_t len, const char *fmt, ...)
{
	va_list ap;

	if (msg == NULL || len == 0) {
		return;
	}
	va_start(ap, fmt);
	vsnprintf(msg, len, fmt, ap);
	va_end(ap);
}

static void
gate_answer(dnv_gate_cb cb, void *cb_arg, int rc, const char *msg, const struct dnv_gate_answer *ans)
{
	if (cb != NULL) {
		cb(cb_arg, rc, rc != 0 && msg != NULL && msg[0] != '\0' ? msg : NULL, rc == 0 ? ans : NULL);
	}
}

static uint64_t
gate_ms_to_ticks(uint64_t ms)
{
	return ms * spdk_get_ticks_hz() / 1000;
}

static uint64_t
gate_ticks_to_ms(uint64_t ticks)
{
	return ticks * 1000 / spdk_get_ticks_hz();
}

/* ------------------------------------------------------------------ */
/* Registry and strings                                                */
/* ------------------------------------------------------------------ */

struct dnv_gate *
dnv_gate_find(const char *name)
{
	struct dnv_gate *g;

	DNV_GATE_ASSERT_APP();
	if (name == NULL) {
		return NULL;
	}
	TAILQ_FOREACH(g, &g_gates, link) {
		if (strcmp(g->name, name) == 0) {
			return g;
		}
	}
	return NULL;
}

struct dnv_gate *
dnv_gate_first(void)
{
	return TAILQ_FIRST(&g_gates);
}

struct dnv_gate *
dnv_gate_next(struct dnv_gate *g)
{
	return TAILQ_NEXT(g, link);
}

bool
dnv_gate_shutting_down(void)
{
	return g_gate_shutdown;
}

const char *
dnv_gate_state_str(const struct dnv_gate *g)
{
	if (g->deleting) {
		return "deleting";
	}
	switch (g->state) {
	case DNV_GATE_NO_BASE:
		return "no_base";
	case DNV_GATE_ACTIVE:
		return "active";
	case DNV_GATE_HELD:
		return "held";
	case DNV_GATE_SUSPENDING:
		return "suspending";
	case DNV_GATE_SUSPENDED:
		return "suspended";
	case DNV_GATE_RESUMING:
		return "resuming";
	case DNV_GATE_RELEASING:
		return "releasing";
	default:
		return "unknown";
	}
}

const char *
dnv_gate_mode_str(uint32_t mode)
{
	switch (mode) {
	case DNV_GATE_MODE_PASS:
		return "pass";
	case DNV_GATE_MODE_FAIL_ALL:
		return "fail_all";
	case DNV_GATE_MODE_FAIL_WRITES:
		return "fail_writes";
	default:
		return "unknown";
	}
}

const char *
dnv_gate_reason_str(enum dnv_gate_reason reason)
{
	switch (reason) {
	case DNV_GATE_REASON_ERROR:
		return "error";
	case DNV_GATE_REASON_BASE_REMOVED:
		return "base_removed";
	case DNV_GATE_REASON_NO_SPACE:
		return "no_space";
	default:
		return "suspend";
	}
}

/* ------------------------------------------------------------------ */
/* The published record (DESIGN 3)                                      */
/* ------------------------------------------------------------------ */

static void
gate_pub_base(struct dnv_gate *g, const struct dnv_gate_base *b)
{
	spdk_spin_lock(&g->lock);
	g->pub.desc = b != NULL ? b->desc : NULL;
	g->pub.bdev = b != NULL ? b->bdev : NULL;
	spdk_spin_unlock(&g->lock);
}

static void
gate_pub_admit(struct dnv_gate *g, enum dnv_gate_admit admit)
{
	spdk_spin_lock(&g->lock);
	g->pub.admit = admit;
	spdk_spin_unlock(&g->lock);
}

static void
gate_pub_hold_ok(struct dnv_gate *g, bool ok, uint16_t end_st)
{
	spdk_spin_lock(&g->lock);
	g->pub.hold_ok = ok;
	g->pub.end_st = end_st;
	spdk_spin_unlock(&g->lock);
}

static void
gate_pub_over(struct dnv_gate *g, uint16_t st)
{
	spdk_spin_lock(&g->lock);
	g->pub.over_st = st;
	spdk_spin_unlock(&g->lock);
}

/* Mode, options and lease: from the gate's own fields. */
void
dnv_gate_publish(struct dnv_gate *g)
{
	spdk_spin_lock(&g->lock);
	g->pub.mode = g->mode;
	g->pub.mode_st = g->mode_st;
	g->pub.hold_on_error = g->hold_on_error;
	g->pub.hold_on_no_space = g->hold_on_no_space;
	g->pub.queue_limit = g->queue_limit;
	g->pub.lease = g->lease;
	g->pub.lease_until = g->lease_until;
	spdk_spin_unlock(&g->lock);
}

static uint16_t
gate_hold_st(const struct dnv_gate *g)
{
	return DNV_GATE_ST(SPDK_NVME_SCT_PATH, g->hold_sc);
}

/* ------------------------------------------------------------------ */
/* Walk helpers                                                        */
/* ------------------------------------------------------------------ */

static void gate_maybe_gone(struct dnv_gate *g);

void
dnv_gate_walk_finished(struct dnv_gate *g)
{
	gate_maybe_gone(g);
}

/* Start a walk with no follow-up beyond done; false without memory. */
static bool
gate_walk(struct dnv_gate *g, enum dnv_gate_walk_kind kind, dnv_gate_walk_done done, dnv_gate_cb cb,
	  void *cb_arg)
{
	struct dnv_gate_walk *w = dnv_gate_walk_new(g, kind, done);

	if (w == NULL) {
		SPDK_ERRLOG("gate %s: no memory for a walk of kind %d\n", g->name, kind);
		return false;
	}
	w->cb = cb;
	w->cb_arg = cb_arg;
	dnv_gate_walk_start(w);
	return true;
}

/*
 * The walk of a drain or of a release (DESIGN 3): the gate's own object
 * obj. A drain ends only with its walk's own count, a release reaches
 * no_base only after its walk's end, and a drain that was called off is
 * followed by the call-off's walk before the gate is active or held again;
 * the walks of one gate visit the threads in one order, a message for each
 * hop, so a walk started later ends later. Only a channel destroyed under
 * an earlier walk's message lets a later walk pass that thread first, and
 * obj can then still be busy: the walk is allocated instead (NULL without
 * memory).
 */
static struct dnv_gate_walk *
gate_walk_obj(struct dnv_gate *g, struct dnv_gate_walk *obj, enum dnv_gate_walk_kind kind,
	      dnv_gate_walk_done done)
{
	if (!obj->busy) {
		dnv_gate_walk_init(obj, g, kind, done);
		return obj;
	}
	return dnv_gate_walk_new(g, kind, done);
}

/* A walk whose end answers its caller with success. */
static void
gate_walk_answer_ok(struct dnv_gate_walk *w)
{
	struct dnv_gate_answer ans = {};

	gate_answer(w->cb, w->cb_arg, 0, NULL, &ans);
}

/* ------------------------------------------------------------------ */
/* Bases: open, check, claim, close (DESIGN 6)                          */
/* ------------------------------------------------------------------ */

static void gate_base_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx);

static bool
gate_native(const struct spdk_bdev *bdev, enum spdk_bdev_io_type type)
{
	return (bdev->io_type_supported & (1u << (uint32_t)type)) != 0;
}

static void
gate_base_free(struct dnv_gate_base *b)
{
	free(b->name);
	free(b);
}

/* Close a base, which releases its claim; remember it for a reopen when
 * remember is set (DESIGN 5.3). */
static void
gate_close_base(struct dnv_gate *g, struct dnv_gate_base *b, bool remember)
{
	if (b == NULL) {
		return;
	}
	if (remember) {
		free(g->last_name);
		g->last_name = strdup(b->name);
		spdk_uuid_copy(&g->last_uuid, &b->uuid);
		g->last_read_only = b->read_only;
	}
	SPDK_NOTICELOG("gate %s: base %s closed\n", g->name, b->name);
	spdk_bdev_close(b->desc);
	gate_base_free(b);
}

/*
 * Open, check and claim a base by name (DESIGN 6). want_uuid: the base must
 * have it (a reopen of the old base). from_resume: the mutant
 * DNV_MUTANT_GATE_NO_GEOMETRY skips the geometry checks there.
 */
static struct dnv_gate_base *
gate_open_base(struct dnv_gate *g, const char *name, bool read_only,
	       const struct spdk_uuid *want_uuid, bool from_resume, int *rc_out, char *msg,
	       size_t len)
{
	struct spdk_bdev_claim_opts opts;
	struct dnv_gate_base *b;
	struct spdk_bdev *bdev;
	bool geometry = true;
	int rc;

#ifdef DNV_MUTANT_GATE_NO_GEOMETRY
	/* Mutant (DESIGN 12): resume without the geometry check. */
	geometry = !from_resume;
#else
	(void)from_resume;
#endif
	*rc_out = 0;
	if (name == NULL || name[0] == '\0') {
		gate_fmt(msg, len, "no base bdev name");
		*rc_out = -EINVAL;
		return NULL;
	}
	bdev = spdk_bdev_get_by_name(name);
	if (bdev == NULL) {
		gate_fmt(msg, len, "no bdev named %s", name);
		*rc_out = -ENODEV;
		return NULL;
	}
	if (bdev == &g->bdev || bdev->module == &dnv_gate_if) {
		gate_fmt(msg, len, "%s is a dnv_gate; a gate cannot be the base of a gate", name);
		*rc_out = -EINVAL;
		return NULL;
	}
	b = calloc(1, sizeof(*b));
	if (b != NULL) {
		b->name = strdup(name);
	}
	if (b == NULL || b->name == NULL) {
		free(b);
		gate_fmt(msg, len, "out of memory");
		*rc_out = -ENOMEM;
		return NULL;
	}
	b->g = g;
	b->read_only = read_only;
	/* Read-only always: a read-write base is made writable by the shared
	 * claim below, which a write open of a claimed bdev would not reach
	 * (DESIGN 6). Nothing reaches the base before this function returns. */
	rc = spdk_bdev_open_ext(name, false, gate_base_event, b, &b->desc);
	if (rc != 0) {
		gate_fmt(msg, len, "cannot open %s: %s", name, spdk_strerror(-rc));
		gate_base_free(b);
		*rc_out = rc;
		return NULL;
	}
	bdev = spdk_bdev_desc_get_bdev(b->desc);
	b->bdev = bdev;
	spdk_uuid_copy(&b->uuid, spdk_bdev_get_uuid(bdev));

	rc = -EINVAL;
	if (want_uuid != NULL && spdk_uuid_compare(want_uuid, &b->uuid) != 0) {
		gate_fmt(msg, len, "%s is not the base the gate had (another UUID)", name);
		goto fail;
	}
	if (geometry && spdk_bdev_get_block_size(bdev) != g->block_size) {
		gate_fmt(msg, len, "%s has %u-byte blocks, the gate %u", name,
			 spdk_bdev_get_block_size(bdev), g->block_size);
		goto fail;
	}
	if (geometry && (spdk_bdev_get_md_size(bdev) != 0 ||
			 spdk_bdev_get_dif_type(bdev) != SPDK_DIF_DISABLE)) {
		gate_fmt(msg, len, "%s has per-block metadata or DIF, which a gate does not carry", name);
		goto fail;
	}
	if (geometry && spdk_bdev_get_num_blocks(bdev) < g->num_blocks) {
		gate_fmt(msg, len, "%s has %" PRIu64 " blocks, fewer than the gate's %" PRIu64, name,
			 spdk_bdev_get_num_blocks(bdev), g->num_blocks);
		goto fail;
	}
	if (spdk_bdev_has_write_cache(bdev)) {
		/* DESIGN 15 point 11. */
		gate_fmt(msg, len, "%s has a volatile write cache, and a gate reports none", name);
		goto fail;
	}
	if (!gate_native(bdev, SPDK_BDEV_IO_TYPE_READ) ||
	    (!read_only && (!gate_native(bdev, SPDK_BDEV_IO_TYPE_WRITE) ||
			    !gate_native(bdev, SPDK_BDEV_IO_TYPE_UNMAP) ||
			    !gate_native(bdev, SPDK_BDEV_IO_TYPE_WRITE_ZEROES)))) {
		gate_fmt(msg, len, "%s lacks native read%s", name,
			 read_only ? "" : ", write, Unmap or Write Zeroes");
		rc = -ENOTSUP;
		goto fail;
	}
	if (!read_only) {
		/* The shared claim promotes the descriptor to read-write. Other
		 * gates may share the base; any other claim, a shared one with
		 * another key, or a writer without a claim refuses it (-EPERM). */
		spdk_bdev_claim_opts_init(&opts, sizeof(opts));
		snprintf(opts.name, sizeof(opts.name), "dnv_gate");
		opts.shared_claim_key = DNV_GATE_SHARED_CLAIM_KEY;
		rc = spdk_bdev_module_claim_bdev_desc(b->desc, SPDK_BDEV_CLAIM_READ_MANY_WRITE_SHARED,
						      &opts, &dnv_gate_if);
		if (rc != 0) {
			gate_fmt(msg, len, "cannot claim %s: %s", name, spdk_strerror(-rc));
			goto fail;
		}
	}
	SPDK_NOTICELOG("gate %s: base %s opened%s\n", g->name, name, read_only ? " read-only" : "");
	return b;

fail:
	spdk_bdev_close(b->desc);
	gate_base_free(b);
	*rc_out = rc;
	return NULL;
}

/* ------------------------------------------------------------------ */
/* Holds and the gate poller (DESIGN 5.2, 5.4)                          */
/* ------------------------------------------------------------------ */

static int gate_poll(void *arg);

static void
gate_hold_start(struct dnv_gate *g, enum dnv_gate_reason reason, uint32_t deadline_ms,
		enum dnv_gate_action action, uint16_t fail_st)
{
	uint64_t now = spdk_get_ticks();

	if (!g->hold.active) {
		memset(&g->hold, 0, sizeof(g->hold));
		g->hold.active = true;
		g->hold.since = now;
	}
	g->hold.reason = reason;
	g->hold.deadline = now + gate_ms_to_ticks(deadline_ms);
	g->hold.action = action;
	g->hold.fail_st = fail_st;
	g->hold.fired = false;
	if (g->poller == NULL) {
		g->poller = SPDK_POLLER_REGISTER(gate_poll, g, DNV_GATE_POLL_US);
		if (g->poller == NULL) {
			SPDK_ERRLOG("gate %s: cannot start the gate poller\n", g->name);
		}
	}
}

static void
gate_hold_end(struct dnv_gate *g)
{
	g->hold.active = false;
	spdk_poller_unregister(&g->poller);
}

static void
gate_record_error(struct dnv_gate_error *dst, const struct dnv_gate_error *e)
{
	if (!dst->valid) {
		*dst = *e;
		dst->count = 0;
	}
	dst->count++;
}

/* ------------------------------------------------------------------ */
/* The drain (DESIGN 5.1)                                               */
/* ------------------------------------------------------------------ */

static void
gate_drain_begin(struct dnv_gate *g, void (*done)(struct dnv_gate *g))
{
	g->drain_id++;
	__atomic_store_n(&g->drain_word, (uint64_t)g->drain_id << 32, __ATOMIC_RELEASE);
	g->drain_running = true;
	g->drain_done = done;
}

/* The drain is called off (DESIGN 5.4): its count no longer matters, and
 * a late "drained" is ignored. */
static void
gate_drain_abandon(struct dnv_gate *g)
{
	g->drain_running = false;
	g->drain_done = NULL;
	g->drain_id++;
	__atomic_store_n(&g->drain_word, (uint64_t)g->drain_id << 32, __ATOMIC_RELEASE);
}

static void
gate_drain_check(struct dnv_gate *g)
{
	uint64_t w = __atomic_load_n(&g->drain_word, __ATOMIC_ACQUIRE);
	void (*done)(struct dnv_gate *g);

	if (!g->drain_running || (uint32_t)(w >> 32) != g->drain_id || (w & 0xffffffffu) != 0) {
		return;
	}
	g->drain_running = false;
	done = g->drain_done;
	g->drain_done = NULL;
	if (done != NULL) {
		done(g);
	}
}

void
dnv_gate_drain_msg(void *arg)
{
	gate_drain_check(arg);
}

static void gate_release_walked(struct dnv_gate *g);

static void
gate_drain_walked(struct dnv_gate_walk *w)
{
	struct dnv_gate *g = w->g;
	uint32_t id = (uint32_t)w->drain_id;

	if (w->kind == DNV_GATE_WALK_RELEASE) {
		gate_release_walked(g);
	}
	/* The walk's own count (DESIGN 5.1: the count starts at 1 for it). */
	if (dnv_gate_drain_unref(g, id)) {
		gate_drain_check(g);
	}
}

/* A drain walk (DRAIN, or RELEASE with its queue failure), on the gate's
 * own object of its kind (gate_walk_obj). */
static bool
gate_drain_walk(struct dnv_gate *g, enum dnv_gate_walk_kind kind, uint16_t st, uint64_t *counter)
{
	struct dnv_gate_walk *w;

	w = gate_walk_obj(g, kind == DNV_GATE_WALK_RELEASE ? &g->release_walk : &g->drain_walk, kind,
			  gate_drain_walked);
	if (w == NULL) {
		SPDK_ERRLOG("gate %s: no memory for a drain walk\n", g->name);
		assert(false);
		return false;
	}
	w->drain_id = g->drain_id;
	w->drain = true;
	w->st = st;
	w->counter = counter;
	if (!dnv_gate_drain_ref(g, g->drain_id)) {
		assert(false);
	}
	dnv_gate_walk_start(w);
	return true;
}

/* ------------------------------------------------------------------ */
/* Release (DESIGN 5.5)                                                 */
/* ------------------------------------------------------------------ */

static void gate_unregister(struct dnv_gate *g);
static bool gate_try_delete(struct dnv_gate *g);

static void
gate_answer_suspend(struct dnv_gate *g, int rc, const char *msg)
{
	dnv_gate_cb cb = g->suspend_cb;
	void *arg = g->suspend_arg;
	struct dnv_gate_answer ans = {};

	if (cb == NULL) {
		return;
	}
	g->suspend_cb = NULL;
	g->suspend_arg = NULL;
	ans.queued = dnv_gate_queued(g);
	ans.drain_ms = gate_ticks_to_ms(spdk_get_ticks() - g->suspend_start);
	gate_answer(cb, arg, rc, msg, &ans);
}

/* After the release's drain: the base is closed; no_base. */
static void
gate_release_drained(struct dnv_gate *g)
{
	gate_close_base(g, g->base, false);
	g->base = NULL;
	free(g->last_name);
	g->last_name = NULL;
	g->state = DNV_GATE_NO_BASE;
	SPDK_NOTICELOG("gate %s: released; no base\n", g->name);
	if (g->deleting) {
		gate_try_delete(g);
	}
	gate_maybe_gone(g);
}

/* The queue of every channel is failed (the release walk ended). */
static void
gate_release_walked(struct dnv_gate *g)
{
	void (*f)(struct dnv_gate *g) = g->release_walked;

	g->release_walked = NULL;
	if (f != NULL) {
		f(g);
	}
}

static void
gate_release_nodrain_walked(struct dnv_gate_walk *w)
{
	struct dnv_gate *g = w->g;

	gate_release_walked(g);
	gate_release_drained(g);
}

/*
 * Release(s) (DESIGN 5.5): publish no base, PASS, hold_ok clear and
 * end_status s; one walk fails each channel's held IO with s and starts the
 * drain (or lets a running one go on); when it ends, the base is closed and
 * the gate has no base. walked: called once the queue is failed.
 */
static void
gate_release(struct dnv_gate *g, uint16_t st, uint64_t *counter, void (*walked)(struct dnv_gate *g))
{
	struct dnv_gate_walk *w;

	assert(g->state != DNV_GATE_RESUMING && !g->attaching);
	gate_hold_end(g);
	gate_answer_suspend(g, -ECANCELED, "the suspend was cancelled by a release of the base");
	g->state = DNV_GATE_RELEASING;
	g->release_walked = walked;
	gate_pub_base(g, NULL);
	gate_pub_hold_ok(g, false, st);
	gate_pub_admit(g, DNV_GATE_ADMIT_PASS);
	SPDK_NOTICELOG("gate %s: releasing the base with status %d/0x%02x\n", g->name,
		       DNV_GATE_SCT(st), DNV_GATE_SC(st));
	if (g->base != NULL) {
		if (!g->drain_running) {
			gate_drain_begin(g, gate_release_drained);
		} else {
			/* Take over the running drain (DESIGN 5.5). */
			g->drain_done = gate_release_drained;
		}
		gate_drain_walk(g, DNV_GATE_WALK_RELEASE, st, counter);
		return;
	}
	if (g->drain_running) {
		gate_drain_abandon(g);
	}
	w = gate_walk_obj(g, &g->release_walk, DNV_GATE_WALK_RELEASE, gate_release_nodrain_walked);
	if (w == NULL) {
		SPDK_ERRLOG("gate %s: no memory for the release walk\n", g->name);
		assert(false);
		return;
	}
	w->st = st;
	w->counter = counter;
	dnv_gate_walk_start(w);
}

/* ------------------------------------------------------------------ */
/* Suspend (DESIGN 5.1)                                                 */
/* ------------------------------------------------------------------ */

static void
gate_suspend_drained(struct dnv_gate *g)
{
	gate_close_base(g, g->base, true);
	g->base = NULL;
	g->state = DNV_GATE_SUSPENDED;
	SPDK_NOTICELOG("gate %s: suspended; %u IO held\n", g->name, dnv_gate_queued(g));
	gate_answer_suspend(g, 0, NULL);
	if (g->deleting) {
		gate_try_delete(g);
	}
}

static void
gate_suspend_start(struct dnv_gate *g, enum dnv_gate_reason reason, uint32_t deadline_ms,
		   enum dnv_gate_action action, uint16_t fail_st, dnv_gate_cb cb, void *cb_arg)
{
	gate_hold_start(g, reason, deadline_ms, action, fail_st);
	dnv_gate_cnt_inc(&g->cnt.suspends);
	g->suspend_cb = cb;
	g->suspend_arg = cb_arg;
	g->suspend_start = spdk_get_ticks();
	g->state = DNV_GATE_SUSPENDING;
	SPDK_NOTICELOG("gate %s: suspending (%s), deadline %u ms, action %s\n", g->name,
		       dnv_gate_reason_str(reason), deadline_ms,
		       action == DNV_GATE_ACTION_RESUME ? "resume" : "fail");
	gate_pub_base(g, NULL);
	gate_pub_admit(g, DNV_GATE_ADMIT_QUEUE);
	gate_pub_over(g, action == DNV_GATE_ACTION_FAIL ? fail_st : gate_hold_st(g));
	gate_drain_begin(g, gate_suspend_drained);
	gate_drain_walk(g, DNV_GATE_WALK_DRAIN, 0, NULL);
}

static bool
gate_status_ok(uint32_t sct, uint32_t sc)
{
	return sct <= 7 && sc <= 255 && !(sct == SPDK_NVME_SCT_GENERIC && sc == SPDK_NVME_SC_SUCCESS);
}

static struct dnv_gate *
gate_lookup(const char *name, dnv_gate_cb cb, void *cb_arg)
{
	struct dnv_gate *g = dnv_gate_find(name);
	char msg[DNV_GATE_MSG_LEN];

	if (g == NULL || g->deleting) {
		snprintf(msg, sizeof(msg), "no gate named %s", name != NULL ? name : "(none)");
		gate_answer(cb, cb_arg, -ENODEV, msg, NULL);
		return NULL;
	}
	if (g_gate_shutdown) {
		/* Every gate was released (DESIGN 5.5): nothing new starts. */
		gate_answer(cb, cb_arg, -ESHUTDOWN, "the application is shutting down", NULL);
		return NULL;
	}
	return g;
}

/* One transition at a time (DESIGN 5). */
static bool
gate_busy(const struct dnv_gate *g)
{
	return g->attaching || g->state == DNV_GATE_SUSPENDING || g->state == DNV_GATE_RESUMING ||
	       g->state == DNV_GATE_RELEASING;
}

void
dnv_gate_suspend(const char *name, uint32_t deadline_ms, bool has_action,
		 enum dnv_gate_action action, bool has_status, uint32_t sct, uint32_t sc,
		 dnv_gate_cb cb, void *cb_arg)
{
	struct dnv_gate *g;
	char msg[DNV_GATE_MSG_LEN];

	DNV_GATE_ASSERT_APP();
	g = gate_lookup(name, cb, cb_arg);
	if (g == NULL) {
		return;
	}
	if (!has_action) {
		gate_answer(cb, cb_arg, -EINVAL, "a suspend needs an action: resume or fail", NULL);
		return;
	}
	if (deadline_ms == 0 || deadline_ms > DNV_GATE_SUSPEND_MAX_MS) {
		snprintf(msg, sizeof(msg), "deadline_ms must be 1 to %u", DNV_GATE_SUSPEND_MAX_MS);
		gate_answer(cb, cb_arg, -EINVAL, msg, NULL);
		return;
	}
	if (action == DNV_GATE_ACTION_FAIL && (!has_status || !gate_status_ok(sct, sc))) {
		gate_answer(cb, cb_arg, -EINVAL, "the fail action needs an NVMe status other than "
			    "success (nvme_sct 0-7, nvme_sc 0-255)", NULL);
		return;
	}
	if (gate_busy(g)) {
		snprintf(msg, sizeof(msg), "gate %s is %s", g->name,
			 g->attaching ? "attaching" : dnv_gate_state_str(g));
		gate_answer(cb, cb_arg, -EBUSY, msg, NULL);
		return;
	}
	if (g->state != DNV_GATE_ACTIVE && g->state != DNV_GATE_HELD) {
		snprintf(msg, sizeof(msg), "gate %s is %s: a suspend needs a base", g->name,
			 dnv_gate_state_str(g));
		gate_answer(cb, cb_arg, -EINVAL, msg, NULL);
		return;
	}
	/* A suspend in held replaces the hold's deadline and action (DESIGN 5). */
	gate_suspend_start(g, DNV_GATE_REASON_SUSPEND, deadline_ms, action,
			   action == DNV_GATE_ACTION_FAIL ? DNV_GATE_ST(sct, sc) : 0, cb, cb_arg);
}

/* ------------------------------------------------------------------ */
/* Hold on error (DESIGN 5.2)                                           */
/* ------------------------------------------------------------------ */

static void
gate_hold_begin(struct dnv_gate *g, const struct dnv_gate_error *err)
{
	gate_hold_start(g, DNV_GATE_REASON_ERROR, g->hold_deadline_ms, DNV_GATE_ACTION_FAIL,
			gate_hold_st(g));
	memset(&g->hold.error, 0, sizeof(g->hold.error));
	gate_record_error(&g->hold.error, err);
	dnv_gate_cnt_inc(&g->cnt.holds);
	g->state = DNV_GATE_HELD;
	SPDK_NOTICELOG("gate %s: held on a base error %d/0x%02x (IO type %u at block %" PRIu64
		       "), deadline %u ms\n", g->name, err->sct, err->sc, err->io_type,
		       err->offset_blocks, g->hold_deadline_ms);
	gate_pub_admit(g, DNV_GATE_ADMIT_QUEUE);
	gate_pub_over(g, gate_hold_st(g));
	gate_walk(g, DNV_GATE_WALK_SYNC, NULL, NULL, NULL);
}

/* The hold on no-space (DESIGN 5.2): the gate's hold deadline, the queue
 * failed with Capacity Exceeded at it. It does not read hold_on_no_space: a
 * channel that queued a no-space IO gets its hold even if the option went
 * off meanwhile, or its IO would wait for the age cap. */
static void
gate_hold_begin_no_space(struct dnv_gate *g, const struct dnv_gate_error *err)
{
	gate_hold_start(g, DNV_GATE_REASON_NO_SPACE, g->hold_deadline_ms, DNV_GATE_ACTION_FAIL,
			DNV_GATE_ST_CAPACITY_EXCEEDED);
	memset(&g->hold.error, 0, sizeof(g->hold.error));
	gate_record_error(&g->hold.error, err);
	dnv_gate_cnt_inc(&g->cnt.holds_no_space);
	g->state = DNV_GATE_HELD;
	SPDK_NOTICELOG("gate %s: held on no-space %d/0x%02x (IO type %u at block %" PRIu64
		       "), deadline %u ms\n", g->name, err->sct, err->sc, err->io_type,
		       err->offset_blocks, g->hold_deadline_ms);
	gate_pub_admit(g, DNV_GATE_ADMIT_QUEUE);
	gate_pub_over(g, DNV_GATE_ST_CAPACITY_EXCEEDED);
	gate_walk(g, DNV_GATE_WALK_SYNC, NULL, NULL, NULL);
}

/* An error other than no-space during a hold on no-space turns it into a
 * hold on error (DESIGN 5.2): the hold's status and the over-limit status
 * become 3/hold_sc, its first error the one that turned it; its deadline
 * and its start stay. */
static void
gate_hold_turn_error(struct dnv_gate *g)
{
	g->hold.reason = DNV_GATE_REASON_ERROR;
	g->hold.fail_st = gate_hold_st(g);
	memset(&g->hold.error, 0, sizeof(g->hold.error));
	dnv_gate_cnt_inc(&g->cnt.holds);
	SPDK_NOTICELOG("gate %s: a base error during a hold on no-space: held on error\n",
		       g->name);
	gate_pub_over(g, gate_hold_st(g));
	gate_walk(g, DNV_GATE_WALK_SYNC, NULL, NULL, NULL);
}

/* Begin the hold a base error asks for: on error, or on no-space. */
static void
gate_hold_begin_kind(struct dnv_gate *g, bool no_space, const struct dnv_gate_error *err)
{
	if (no_space) {
		gate_hold_begin_no_space(g, err);
	} else {
		gate_hold_begin(g, err);
	}
}

void
dnv_gate_on_hold(void *arg)
{
	struct dnv_gate_hold_msg *m = arg;
	struct dnv_gate *g = m->g;

	DNV_GATE_ASSERT_APP();
	/* The turn applies wherever the hold's deadline does: in held, and in
	 * resuming while a resume onto another base drains the old base, or
	 * calls that drain off at the deadline (the deadline has fired), whose
	 * held row then applies the hold (DESIGN 5.2, 5.4). Not in R0 once the
	 * old base has drained: no deadline applies there, and R1 replays the
	 * IO with the rest. */
	if (!m->no_space && g->hold.active && g->hold.reason == DNV_GATE_REASON_NO_SPACE &&
	    (g->state == DNV_GATE_HELD ||
	     (g->state == DNV_GATE_RESUMING && g->rsm != NULL &&
	      (g->rsm->draining_old || g->hold.fired))) &&
	    !g_gate_shutdown && !g->deleting) {
		gate_hold_turn_error(g);
	}
	if (g->hold.active && g->state != DNV_GATE_ACTIVE) {
		gate_record_error(&g->hold.error, &m->error);
	}
	if (g_gate_shutdown || g->deleting) {
		free(m);
		return;
	}
	switch (g->state) {
	case DNV_GATE_ACTIVE:
		/* A gate whose mode fails every IO has nothing to hold. */
		if (g->mode != DNV_GATE_MODE_FAIL_ALL) {
			gate_hold_begin_kind(g, m->no_space, &m->error);
		}
		break;
	case DNV_GATE_RESUMING:
		/* Kept and acted on when the resume ends (DESIGN 5.2), if the IO
		 * failed after this resume's R1 collected its channel's queue (a
		 * replayed IO fails, mostly, after R3 has visited its channel), or
		 * on a channel created after R1 started, whose queue R1 never
		 * collects. An IO that failed before is in the replay already: so
		 * is one that failed while an old base drained, a drain was called
		 * off or R0 ran, before R1 started. */
		if (g->rsm != NULL && g->rsm->r1_started && m->r1_gen == g->resume_gen) {
			g->rsm->kept_hold = true;
			if (m->no_space) {
				gate_record_error(&g->rsm->kept_no_space_error, &m->error);
			} else {
				g->rsm->kept_error_seen = true;
				gate_record_error(&g->rsm->kept_error, &m->error);
			}
		}
		break;
	case DNV_GATE_NO_BASE:
		/* An IO that the attach's walk let through failed: acted on when
		 * the attach ends (DESIGN 5.2). */
		if (g->attaching) {
			g->attach_kept = true;
			if (m->no_space) {
				gate_record_error(&g->attach_no_space_error, &m->error);
			} else {
				g->attach_kept_error = true;
				gate_record_error(&g->attach_error, &m->error);
			}
		}
		break;
	default:
		break;
	}
	free(m);
}

/* ------------------------------------------------------------------ */
/* Resume and replay (DESIGN 5.3)                                       */
/* ------------------------------------------------------------------ */

static void gate_resume_r1(struct dnv_gate *g);
static void gate_removed(struct dnv_gate *g);
static bool gate_hold_deadline_fail(struct dnv_gate *g);

/* End the mode a hold's deadline set: back to the mode set_mode gave
 * before it (DESIGN 15 point 13). */
static void
gate_end_deadline_mode(struct dnv_gate *g)
{
	if (g->mode_by_deadline) {
		g->mode = g->mode_before;
		g->mode_st = g->mode_st_before;
		g->mode_by_deadline = false;
		dnv_gate_publish(g);
	}
}

/* After a transition: what waited for it (a delete or shutdown, a REMOVE,
 * a hold kept during a replay or an attach's walk). A kept hold begins as a
 * hold on error when an error other than no-space was seen (kept_error, its
 * first in kept), else as a hold on no-space (its first in kept_no_space). */
static void
gate_after_transition(struct dnv_gate *g, bool kept_hold, bool kept_error,
		      const struct dnv_gate_error *kept, const struct dnv_gate_error *kept_no_space)
{
	if (g->release_pending) {
		g->release_pending = false;
		g->remove_pending = false;
		if (g->deleting) {
			gate_try_delete(g);
		} else if (g->state != DNV_GATE_NO_BASE && g->state != DNV_GATE_RELEASING) {
			gate_release(g, DNV_GATE_ST_ANA_INACCESSIBLE, &g->cnt.failed_release, NULL);
		}
		return;
	}
	if (g->remove_pending) {
		g->remove_pending = false;
		gate_removed(g);
		return;
	}
	if (kept_hold && g->state == DNV_GATE_ACTIVE && !g_gate_shutdown &&
	    g->mode != DNV_GATE_MODE_FAIL_ALL) {
		gate_hold_begin_kind(g, !kept_error, kept_error ? kept : kept_no_space);
	}
}

static void
gate_rsm_free(struct dnv_gate_rsm *rsm)
{
	free(rsm->ents);
	free(rsm);
}

static void
gate_resume_end(struct dnv_gate *g)
{
	struct dnv_gate_rsm *rsm = g->rsm;
	struct dnv_gate_answer ans = {};
	struct dnv_gate_error kept, kept_no_space;
	bool kept_hold, kept_error;

	g->rsm = NULL;
	g->state = DNV_GATE_ACTIVE;
	gate_hold_end(g);
	ans.replayed = rsm->replayed;
	__atomic_fetch_add(&g->cnt.replayed, rsm->replayed, __ATOMIC_RELAXED);
	kept_hold = rsm->kept_hold;
	kept_error = rsm->kept_error_seen;
	kept = rsm->kept_error;
	kept_no_space = rsm->kept_no_space_error;
	SPDK_NOTICELOG("gate %s: resumed on %s; %" PRIu64 " IO replayed\n", g->name,
		       g->base != NULL ? g->base->name : "(none)", rsm->replayed);
	gate_answer(rsm->cb, rsm->cb_arg, 0, NULL, &ans);
	gate_rsm_free(rsm);
	gate_after_transition(g, kept_hold, kept_error, &kept, &kept_no_space);
	gate_maybe_gone(g);
}

static void
gate_r3_walked(struct dnv_gate_walk *w)
{
	gate_resume_end(w->g);
}

/* R3 (DESIGN 5.3), on the resume's walk: R1's has ended, or R2's runs
 * follow it. */
static void
gate_resume_r3(struct dnv_gate *g)
{
	gate_pub_admit(g, DNV_GATE_ADMIT_PASS);
	dnv_gate_walk_init(&g->rsm->walk, g, DNV_GATE_WALK_R3, gate_r3_walked);
	dnv_gate_walk_start(&g->rsm->walk);
}

/* R2: the next run, or R3. */
static void
gate_r2_next(struct dnv_gate *g)
{
	struct dnv_gate_rsm *rsm = g->rsm;
	struct spdk_io_channel *ch;
	size_t end;

	if (rsm->alloc_failed || rsm->pos >= rsm->nents) {
		gate_resume_r3(g);
		return;
	}
	ch = rsm->ents[rsm->pos].ch;
	end = rsm->pos + 1;
	while (end < rsm->nents && rsm->ents[end].ch == ch) {
		end++;
	}
	if (dnv_gate_run_send(g, rsm->ents[end - 1].seq, ch) != 0) {
		SPDK_ERRLOG("gate %s: cannot send a replay run; the rest replays per channel\n",
			    g->name);
		rsm->alloc_failed = true;
		gate_resume_r3(g);
		return;
	}
	rsm->pos = end;
}

void
dnv_gate_run_acked(struct dnv_gate *g)
{
	gate_r2_next(g);
}

static int
gate_ent_cmp(const void *a, const void *b)
{
	const struct dnv_gate_run_ent *x = a, *y = b;

	return x->seq < y->seq ? -1 : x->seq > y->seq ? 1 : 0;
}

static void
gate_r1_walked(struct dnv_gate_walk *w)
{
	struct dnv_gate *g = w->g;
	struct dnv_gate_rsm *rsm = g->rsm;

	if (!rsm->alloc_failed && rsm->nents > 1) {
		qsort(rsm->ents, rsm->nents, sizeof(rsm->ents[0]), gate_ent_cmp);
	}
	rsm->pos = 0;
	gate_r2_next(g);
}

/* R1 (DESIGN 5.3), on the resume's walk: first, or after R0's or the
 * call-off's. Every resume ends a mode a hold deadline set. The new
 * generation is published first: a channel created from now on takes it,
 * since R1 does not collect its queue (DESIGN 5.2). */
static void
gate_resume_r1(struct dnv_gate *g)
{
	gate_end_deadline_mode(g);
	g->resume_gen++;
	spdk_spin_lock(&g->lock);
	g->pub.r1_gen = g->resume_gen;
	spdk_spin_unlock(&g->lock);
	g->rsm->r1_started = true;
	dnv_gate_walk_init(&g->rsm->walk, g, DNV_GATE_WALK_R1, gate_r1_walked);
	g->rsm->walk.last_seq = g->resume_gen;
	dnv_gate_walk_start(&g->rsm->walk);
}

static void
gate_r0_walked(struct dnv_gate_walk *w)
{
	gate_resume_r1(w->g);
}

/* R0: publish the base; a walk, the resume's first, gives each channel a
 * base channel. */
static void
gate_resume_r0(struct dnv_gate *g)
{
	gate_pub_base(g, g->base);
	gate_pub_hold_ok(g, true, DNV_GATE_ST_ANA_INACCESSIBLE);
	gate_pub_admit(g, DNV_GATE_ADMIT_QUEUE);
	dnv_gate_walk_init(&g->rsm->walk, g, DNV_GATE_WALK_BASE, gate_r0_walked);
	dnv_gate_walk_start(&g->rsm->walk);
}

static void
gate_resume_old_drained(struct dnv_gate *g)
{
	gate_close_base(g, g->old, false);
	g->old = NULL;
	g->rsm->draining_old = false;
	gate_resume_r0(g);
}

static struct dnv_gate_rsm *
gate_rsm_new(dnv_gate_cb cb, void *cb_arg)
{
	struct dnv_gate_rsm *rsm = dnv_gate_zalloc(sizeof(*rsm));

	if (rsm != NULL) {
		rsm->cb = cb;
		rsm->cb_arg = cb_arg;
	}
	return rsm;
}

static void
gate_resume_mode_walked(struct dnv_gate_walk *w)
{
	struct dnv_gate_answer ans = {};

	gate_answer(w->cb, w->cb_arg, 0, NULL, &ans);
}

/* The mode a resume ends with: R1 ends the fail_all a hold's deadline set
 * and restores the mode before it (DESIGN 15 point 13). A read-only base is
 * checked against this one (DESIGN 6; 15 point 15). */
static uint32_t
gate_mode_after_resume(const struct dnv_gate *g)
{
	return g->mode_by_deadline ? g->mode_before : g->mode;
}

void
dnv_gate_resume(const char *name, const char *base, int read_only, dnv_gate_cb cb, void *cb_arg)
{
	struct dnv_gate *g;
	struct dnv_gate_base *b;
	struct dnv_gate_rsm *rsm;
	struct spdk_bdev *bdev;
	char msg[DNV_GATE_MSG_LEN] = "";
	bool ro;
	int rc;

	DNV_GATE_ASSERT_APP();
	g = gate_lookup(name, cb, cb_arg);
	if (g == NULL) {
		return;
	}
	if (gate_busy(g)) {
		snprintf(msg, sizeof(msg), "gate %s is %s", g->name,
			 g->attaching ? "attaching" : dnv_gate_state_str(g));
		gate_answer(cb, cb_arg, -EBUSY, msg, NULL);
		return;
	}
	switch (g->state) {
	case DNV_GATE_ACTIVE:
		if (!g->mode_by_deadline) {
			snprintf(msg, sizeof(msg), "gate %s is active: nothing to resume", g->name);
			gate_answer(cb, cb_arg, -EINVAL, msg, NULL);
			return;
		}
		/* After a hold deadline a resume only ends its mode (DESIGN 5.3). */
		if (base != NULL && (g->base == NULL || strcmp(base, g->base->name) != 0)) {
			snprintf(msg, sizeof(msg), "gate %s is active on %s: a resume takes no other base",
				 g->name, g->base != NULL ? g->base->name : "(none)");
			gate_answer(cb, cb_arg, -EINVAL, msg, NULL);
			return;
		}
		gate_end_deadline_mode(g);
		if (!gate_walk(g, DNV_GATE_WALK_SYNC, gate_resume_mode_walked, cb, cb_arg)) {
			gate_answer(cb, cb_arg, -ENOMEM, NULL, NULL);
		}
		return;
	case DNV_GATE_SUSPENDED:
		ro = read_only >= 0 ? read_only != 0 : (base == NULL ? g->last_read_only : false);
		if (base == NULL && g->last_name == NULL) {
			gate_answer(cb, cb_arg, -EINVAL, "the gate has no old base: name one", NULL);
			return;
		}
		if (ro && gate_mode_after_resume(g) == DNV_GATE_MODE_PASS) {
			gate_answer(cb, cb_arg, -EINVAL, "a read-only base needs mode fail_writes or "
				    "fail_all (a resume ends the fail_all of a hold's deadline)", NULL);
			return;
		}
		rsm = gate_rsm_new(cb, cb_arg);
		if (rsm == NULL) {
			gate_answer(cb, cb_arg, -ENOMEM, NULL, NULL);
			return;
		}
		b = gate_open_base(g, base != NULL ? base : g->last_name, ro,
				   base == NULL ? &g->last_uuid : NULL, true, &rc, msg, sizeof(msg));
		if (b == NULL) {
			/* Refused: the gate stays as it was (DESIGN 5.3). */
			gate_rsm_free(rsm);
			gate_answer(cb, cb_arg, rc, msg, NULL);
			return;
		}
		g->base = b;
		g->rsm = rsm;
		g->state = DNV_GATE_RESUMING;
		gate_resume_r0(g);
		return;
	case DNV_GATE_HELD:
		bdev = base != NULL ? spdk_bdev_get_by_name(base) : NULL;
		if (base != NULL && bdev == NULL) {
			snprintf(msg, sizeof(msg), "no bdev named %s", base);
			gate_answer(cb, cb_arg, -ENODEV, msg, NULL);
			return;
		}
		rsm = gate_rsm_new(cb, cb_arg);
		if (rsm == NULL) {
			gate_answer(cb, cb_arg, -ENOMEM, NULL, NULL);
			return;
		}
		if (bdev == NULL || bdev == g->base->bdev) {
			if (read_only >= 0 && (read_only != 0) != g->base->read_only) {
				gate_rsm_free(rsm);
				gate_answer(cb, cb_arg, -EINVAL, "the base is open in the other mode; "
					    "suspend first", NULL);
				return;
			}
			g->rsm = rsm;
			g->state = DNV_GATE_RESUMING;
			gate_resume_r1(g);
			return;
		}
		ro = read_only > 0;
		if (ro && gate_mode_after_resume(g) == DNV_GATE_MODE_PASS) {
			gate_rsm_free(rsm);
			gate_answer(cb, cb_arg, -EINVAL, "a read-only base needs mode fail_writes or "
				    "fail_all (a resume ends the fail_all of a hold's deadline)", NULL);
			return;
		}
		/* The new base is opened and checked before the old one drains. */
		b = gate_open_base(g, base, ro, NULL, true, &rc, msg, sizeof(msg));
		if (b == NULL) {
			gate_rsm_free(rsm);
			gate_answer(cb, cb_arg, rc, msg, NULL);
			return;
		}
		rsm->draining_old = true;
		g->rsm = rsm;
		g->old = g->base;
		g->base = b;
		g->state = DNV_GATE_RESUMING;
		gate_pub_base(g, NULL);
		gate_drain_begin(g, gate_resume_old_drained);
		gate_drain_walk(g, DNV_GATE_WALK_DRAIN, 0, NULL);
		return;
	default:
		snprintf(msg, sizeof(msg), "gate %s is %s: nothing to resume%s", g->name,
			 dnv_gate_state_str(g), g->state == DNV_GATE_NO_BASE ? " (attach a base)" : "");
		gate_answer(cb, cb_arg, -EINVAL, msg, NULL);
		return;
	}
}

/* ------------------------------------------------------------------ */
/* Deadlines (DESIGN 5.4)                                               */
/* ------------------------------------------------------------------ */

/* What follows a call-off (the walk's sum field). */
enum gate_calloff_then {
	GATE_CALLOFF_REPLAY = 0,	/* a suspend's resume action: R1-R3 */
	GATE_CALLOFF_HELD,		/* a resume's timeout: the held row */
};

static void
gate_calloff_walked(struct dnv_gate_walk *w)
{
	struct dnv_gate *g = w->g;

	if (w->sum == GATE_CALLOFF_HELD) {
		/* The resume ended with -ETIMEDOUT already. */
		gate_rsm_free(g->rsm);
		g->rsm = NULL;
		g->state = DNV_GATE_HELD;
		gate_hold_deadline_fail(g);
		return;
	}
	gate_resume_r1(g);
}

/* Call the drain off (DESIGN 5.4): publish the base again; a walk, the
 * resume's first, clears the drain and gives base channels back where they
 * were put. The drain is abandoned first: a visit of its walk that comes
 * later does nothing, and its end closes nothing. */
static void
gate_calloff(struct dnv_gate *g)
{
	struct dnv_gate_rsm *rsm = g->rsm;
	enum gate_calloff_then then = !rsm->from_suspending ? GATE_CALLOFF_HELD :
				      GATE_CALLOFF_REPLAY;

	gate_drain_abandon(g);
	gate_pub_base(g, g->base);
	gate_pub_admit(g, DNV_GATE_ADMIT_QUEUE);
	dnv_gate_walk_init(&rsm->walk, g, DNV_GATE_WALK_BASE, gate_calloff_walked);
	rsm->walk.sum = then;
	dnv_gate_walk_start(&rsm->walk);
}

static void
gate_hold_deadline_walked(struct dnv_gate_walk *w)
{
	struct dnv_gate *g = w->g;

	gate_after_transition(g, false, false, NULL, NULL);
	gate_maybe_gone(g);
}

/* The held row (DESIGN 5.4; 15 point 3): the queue fails with 3/hold_sc,
 * mode fail_all by the deadline (unless the agent's mode is fail_all
 * already), base kept, active. A hold on no-space fails its queue with
 * Capacity Exceeded and leaves the mode as it is: the next write that
 * needs space starts a new hold. The fail walk is the gate's own object:
 * while the fail walk of an earlier deadline has not ended, nothing changes
 * and the gate stays held with its hold and its poller, which fires the
 * deadline again at its next tick (false). */
static bool
gate_hold_deadline_fail(struct dnv_gate *g)
{
	struct dnv_gate_walk *w = &g->deadline_walk;
	uint16_t st = g->hold.fail_st;
	bool no_space = g->hold.reason == DNV_GATE_REASON_NO_SPACE;

	if (w->busy) {
		g->hold.fired = false;
		return false;
	}
	if (no_space) {
		SPDK_NOTICELOG("gate %s: the hold on no-space's deadline passed; %u held IO fail "
			       "with %d/0x%02x; the mode stays\n", g->name, dnv_gate_queued(g),
			       DNV_GATE_SCT(st), DNV_GATE_SC(st));
	} else {
		SPDK_NOTICELOG("gate %s: the hold's deadline passed; %u held IO fail with "
			       "%d/0x%02x; mode fail_all until a resume or set_mode\n", g->name,
			       dnv_gate_queued(g), DNV_GATE_SCT(st), DNV_GATE_SC(st));
	}
	if (!no_space && g->mode != DNV_GATE_MODE_FAIL_ALL) {
		/* A fail_all the agent set stays as it is (DESIGN 15 point 13). */
		g->mode_before = g->mode;
		g->mode_st_before = g->mode_st;
		g->mode = DNV_GATE_MODE_FAIL_ALL;
		g->mode_st = st;
		g->mode_by_deadline = true;
		dnv_gate_publish(g);
	}
	gate_pub_admit(g, DNV_GATE_ADMIT_PASS);
	g->state = DNV_GATE_ACTIVE;
	gate_hold_end(g);
	dnv_gate_walk_init(w, g, DNV_GATE_WALK_FAIL, gate_hold_deadline_walked);
	w->st = st;
	w->counter = &g->cnt.failed_deadline;
	dnv_gate_walk_start(w);
	return true;
}

/* A suspended gate's resume action: reopen the old base (by name, same
 * UUID, attach's checks); if that fails, release with 3/0x02. */
static void
gate_deadline_reopen(struct dnv_gate *g)
{
	struct dnv_gate_base *b = NULL;
	struct dnv_gate_rsm *rsm;
	char msg[DNV_GATE_MSG_LEN] = "";
	int rc = -ENOMEM;

	rsm = gate_rsm_new(NULL, NULL);
	if (rsm != NULL && g->last_name != NULL) {
		b = gate_open_base(g, g->last_name, g->last_read_only, &g->last_uuid, false, &rc, msg,
				   sizeof(msg));
	}
	if (b == NULL) {
		SPDK_NOTICELOG("gate %s: the deadline's resume cannot reopen %s: %s; releasing\n",
			       g->name, g->last_name != NULL ? g->last_name : "(none)",
			       msg[0] != '\0' ? msg : spdk_strerror(-rc));
		if (rsm != NULL) {
			gate_rsm_free(rsm);
		}
		gate_release(g, DNV_GATE_ST_ANA_INACCESSIBLE, &g->cnt.failed_deadline, NULL);
		return;
	}
	g->base = b;
	g->rsm = rsm;
	g->state = DNV_GATE_RESUMING;
	gate_resume_r0(g);
}

static void
gate_deadline(struct dnv_gate *g)
{
	struct dnv_gate_rsm *rsm;
	uint16_t st = g->hold.fail_st;

	SPDK_NOTICELOG("gate %s: deadline of the hold (%s) in state %s, action %s\n", g->name,
		       dnv_gate_reason_str(g->hold.reason), dnv_gate_state_str(g),
		       g->hold.action == DNV_GATE_ACTION_RESUME ? "resume" : "fail");
	switch (g->state) {
	case DNV_GATE_SUSPENDING:
		gate_answer_suspend(g, -ETIMEDOUT, "the suspend's deadline passed before the IO in "
				    "flight ended");
		if (g->hold.action == DNV_GATE_ACTION_RESUME && !g->base->removed) {
			rsm = gate_rsm_new(NULL, NULL);
			if (rsm == NULL) {
				gate_release(g, DNV_GATE_ST_ANA_INACCESSIBLE, &g->cnt.failed_deadline,
					     NULL);
				return;
			}
			rsm->from_suspending = true;
			g->rsm = rsm;
			g->state = DNV_GATE_RESUMING;
			gate_calloff(g);
			return;
		}
		gate_release(g, g->hold.action == DNV_GATE_ACTION_FAIL ? st : DNV_GATE_ST_ANA_INACCESSIBLE,
			     &g->cnt.failed_deadline, NULL);
		return;
	case DNV_GATE_SUSPENDED:
		if (g->hold.action == DNV_GATE_ACTION_RESUME) {
			gate_deadline_reopen(g);
			return;
		}
		gate_release(g, st, &g->cnt.failed_deadline, NULL);
		return;
	case DNV_GATE_HELD:
		gate_hold_deadline_fail(g);
		return;
	case DNV_GATE_RESUMING:
		rsm = g->rsm;
		if (rsm == NULL || !rsm->draining_old) {
			return;
		}
		/* The resume fails: the new base closes, the old one's drain is
		 * called off, then the held row applies. */
		gate_answer(rsm->cb, rsm->cb_arg, -ETIMEDOUT, "the hold's deadline passed while the old "
			    "base drained", NULL);
		rsm->cb = NULL;
		rsm->draining_old = false;
		gate_close_base(g, g->base, false);
		g->base = g->old;
		g->old = NULL;
		/* A REMOVE of the new base no longer matters. */
		g->remove_pending = g->base->removed;
		gate_calloff(g);
		return;
	default:
		return;
	}
}

/* The gate poller (DESIGN 5.4): every 10 ms while a hold exists. */
static int
gate_poll(void *arg)
{
	struct dnv_gate *g = arg;
	struct dnv_gate_walk *w;
	bool applies;

	if (!g->lease_walked && dnv_gate_lease_lost(g->lease)) {
		/* The lease is lost: every held IO fails with 3/0x02 at once.
		 * Not serving (2) leaves the held IO queued: a replay checks
		 * each again (dnv_gate_internal.h). */
		w = dnv_gate_walk_new(g, DNV_GATE_WALK_FAIL, NULL);
		if (w != NULL) {
			g->lease_walked = true;
			w->st = DNV_GATE_ST_ANA_INACCESSIBLE;
			w->counter = &g->cnt.failed_lease;
			SPDK_NOTICELOG("gate %s: the lease is lost; held IO fail with 3/0x02\n", g->name);
			dnv_gate_walk_start(w);
		}
	}
	applies = g->hold.active && !g->hold.fired &&
		  (g->state == DNV_GATE_HELD || g->state == DNV_GATE_SUSPENDING ||
		   g->state == DNV_GATE_SUSPENDED ||
		   (g->state == DNV_GATE_RESUMING && g->rsm != NULL && g->rsm->draining_old));
#ifdef DNV_MUTANT_GATE_NO_DEADLINE
	/* Mutant (DESIGN 12): a hold with no deadline. */
	applies = false;
#endif
	if (applies && spdk_get_ticks() >= g->hold.deadline) {
		g->hold.fired = true;
		gate_deadline(g);
		return SPDK_POLLER_BUSY;
	}
	return SPDK_POLLER_IDLE;
}

/* ------------------------------------------------------------------ */
/* Base removal (DESIGN 5.5)                                            */
/* ------------------------------------------------------------------ */

static void
gate_removed(struct dnv_gate *g)
{
	switch (g->state) {
	case DNV_GATE_ACTIVE:
	case DNV_GATE_HELD:
		if (g->hold_on_error && !g_gate_shutdown && !g->deleting) {
			gate_suspend_start(g, DNV_GATE_REASON_BASE_REMOVED, g->hold_deadline_ms,
					   DNV_GATE_ACTION_FAIL, gate_hold_st(g), NULL, NULL);
		} else {
			gate_release(g, DNV_GATE_ST_ANA_INACCESSIBLE, &g->cnt.failed_release, NULL);
		}
		return;
	default:
		/* Suspending, releasing: the drain leads to the close. */
		return;
	}
}

static void
gate_base_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
	struct dnv_gate_base *b = ctx;
	struct dnv_gate *g = b->g;

	DNV_GATE_ASSERT_APP();
	if (type != SPDK_BDEV_EVENT_REMOVE) {
		/* A resize does not change the gate's size (DESIGN 1.1). */
		SPDK_NOTICELOG("gate %s: base %s: event %d ignored\n", g->name, b->name, type);
		return;
	}
	SPDK_NOTICELOG("gate %s: base %s is being removed\n", g->name, b->name);
	b->removed = true;
	if (b != g->base) {
		/* The old base of a resume: its drain closes it. */
		return;
	}
	if (g->attaching || g->state == DNV_GATE_RESUMING) {
		g->remove_pending = true;
		return;
	}
	gate_removed(g);
}

/* ------------------------------------------------------------------ */
/* Attach (DESIGN 1.4, 6)                                               */
/* ------------------------------------------------------------------ */

static void
gate_attach_walked(struct dnv_gate_walk *w)
{
	struct dnv_gate *g = w->g;
	struct dnv_gate_answer ans = {};
	struct dnv_gate_error kept = g->attach_error;
	struct dnv_gate_error kept_no_space = g->attach_no_space_error;
	bool kept_hold = g->attach_kept;
	bool kept_error = g->attach_kept_error;

	g->attaching = false;
	g->attach_kept = false;
	g->attach_kept_error = false;
	memset(&g->attach_error, 0, sizeof(g->attach_error));
	memset(&g->attach_no_space_error, 0, sizeof(g->attach_no_space_error));
	g->state = DNV_GATE_ACTIVE;
	gate_answer(w->cb, w->cb_arg, 0, NULL, &ans);
	/* A base error during the walk holds the gate now (DESIGN 5.2). */
	gate_after_transition(g, kept_hold, kept_error, &kept, &kept_no_space);
	gate_maybe_gone(g);
}

void
dnv_gate_attach(const char *name, const char *base, bool read_only, dnv_gate_cb cb, void *cb_arg)
{
	struct dnv_gate *g;
	struct dnv_gate_base *b;
	struct dnv_gate_walk *w;
	char msg[DNV_GATE_MSG_LEN] = "";
	int rc;

	DNV_GATE_ASSERT_APP();
	g = gate_lookup(name, cb, cb_arg);
	if (g == NULL) {
		return;
	}
	if (gate_busy(g)) {
		snprintf(msg, sizeof(msg), "gate %s is %s", g->name,
			 g->attaching ? "attaching" : dnv_gate_state_str(g));
		gate_answer(cb, cb_arg, -EBUSY, msg, NULL);
		return;
	}
	if (g->state != DNV_GATE_NO_BASE) {
		snprintf(msg, sizeof(msg), "gate %s is %s: attach needs a gate with no base (resume "
			 "takes another base)", g->name, dnv_gate_state_str(g));
		gate_answer(cb, cb_arg, -EINVAL, msg, NULL);
		return;
	}
	if (read_only && g->mode == DNV_GATE_MODE_PASS) {
		/* DESIGN 6: set the mode first. */
		gate_answer(cb, cb_arg, -EINVAL, "a read-only base needs mode fail_writes or fail_all",
			    NULL);
		return;
	}
	w = dnv_gate_walk_new(g, DNV_GATE_WALK_BASE, gate_attach_walked);
	if (w == NULL) {
		gate_answer(cb, cb_arg, -ENOMEM, NULL, NULL);
		return;
	}
	b = gate_open_base(g, base, read_only, NULL, false, &rc, msg, sizeof(msg));
	if (b == NULL) {
		free(w);
		gate_answer(cb, cb_arg, rc, msg, NULL);
		return;
	}
	g->base = b;
	g->attaching = true;
	g->attach_kept = false;
	g->attach_kept_error = false;
	memset(&g->attach_error, 0, sizeof(g->attach_error));
	memset(&g->attach_no_space_error, 0, sizeof(g->attach_no_space_error));
	free(g->last_name);
	g->last_name = NULL;
	gate_pub_base(g, b);
	gate_pub_hold_ok(g, true, DNV_GATE_ST_ANA_INACCESSIBLE);
	gate_pub_admit(g, DNV_GATE_ADMIT_PASS);
	w->cb = cb;
	w->cb_arg = cb_arg;
	dnv_gate_walk_start(w);
}

/* ------------------------------------------------------------------ */
/* set_mode, set_lease, set_options (DESIGN 8)                          */
/* ------------------------------------------------------------------ */

static bool
gate_base_read_only(const struct dnv_gate *g)
{
	if (g->base != NULL) {
		return g->base->read_only;
	}
	return g->state == DNV_GATE_SUSPENDED && g->last_name != NULL && g->last_read_only;
}

void
dnv_gate_set_mode(const char *name, enum dnv_gate_mode mode, bool has_status, uint32_t sct,
		  uint32_t sc, dnv_gate_cb cb, void *cb_arg)
{
	struct dnv_gate *g;
	uint16_t st = 0;

	DNV_GATE_ASSERT_APP();
	g = gate_lookup(name, cb, cb_arg);
	if (g == NULL) {
		return;
	}
	switch (mode) {
	case DNV_GATE_MODE_PASS:
		if (gate_base_read_only(g)) {
			gate_answer(cb, cb_arg, -EINVAL, "the base is read-only: mode pass is refused",
				    NULL);
			return;
		}
		break;
	case DNV_GATE_MODE_FAIL_ALL:
		if (!has_status || !gate_status_ok(sct, sc)) {
			gate_answer(cb, cb_arg, -EINVAL, "fail_all needs an NVMe status other than "
				    "success (nvme_sct 0-7, nvme_sc 0-255)", NULL);
			return;
		}
		st = DNV_GATE_ST(sct, sc);
		break;
	case DNV_GATE_MODE_FAIL_WRITES:
		if (has_status && !gate_status_ok(sct, sc)) {
			gate_answer(cb, cb_arg, -EINVAL, "the NVMe status must not be success "
				    "(nvme_sct 0-7, nvme_sc 0-255)", NULL);
			return;
		}
		/* DESIGN 15 point 1. */
		st = has_status ? DNV_GATE_ST(sct, sc) : DNV_GATE_ST_INTERNAL_ERROR;
		break;
	default:
		gate_answer(cb, cb_arg, -EINVAL, "mode must be pass, fail_all or fail_writes", NULL);
		return;
	}
	g->mode = mode;
	g->mode_st = st;
	g->mode_by_deadline = false;
	dnv_gate_publish(g);
	SPDK_NOTICELOG("gate %s: mode %s%s\n", g->name, dnv_gate_mode_str(mode),
		       mode == DNV_GATE_MODE_PASS ? "" : " with a status");
	/* Answered once every channel has it; held IO the mode fails complete
	 * in the walk (DESIGN 5). */
	if (!gate_walk(g, DNV_GATE_WALK_MODE, gate_walk_answer_ok, cb, cb_arg)) {
		gate_answer(cb, cb_arg, -ENOMEM, NULL, NULL);
	}
}

/* The mirror's lease of (group, term): its flag and its expiry (DESIGN 4).
 * -ENOTSUP in a program without the mirror, -ENOMEM without memory. */
static int
gate_lease_find(const char *group, uint64_t term, const volatile int **flag,
		const volatile uint64_t **until)
{
	if (dnv_mirror_lease_flag == NULL || dnv_mirror_lease_valid_until == NULL) {
		return -ENOTSUP;
	}
	*flag = dnv_mirror_lease_flag(group, term);
	*until = dnv_mirror_lease_valid_until(group, term);
	return *flag != NULL && *until != NULL ? 0 : -ENOMEM;
}

static void
gate_lease_walked(struct dnv_gate_walk *w)
{
	struct dnv_gate *g = w->g;
	struct dnv_gate_answer ans = {};

	/* Lost only: not serving (2) is a held lease (dnv_gate_internal.h). */
	ans.lost = g->lease != NULL && dnv_gate_flag_lost(*g->lease);
	gate_answer(w->cb, w->cb_arg, 0, NULL, &ans);
}

void
dnv_gate_set_lease(const char *name, const char *group, uint64_t term, bool clear, dnv_gate_cb cb,
		   void *cb_arg)
{
	struct dnv_gate *g;
	const volatile int *flag = NULL;
	const volatile uint64_t *until = NULL;
	char *copy = NULL;
	int rc;

	DNV_GATE_ASSERT_APP();
	g = gate_lookup(name, cb, cb_arg);
	if (g == NULL) {
		return;
	}
	if (!clear) {
		if (dnv_mirror_lease_flag == NULL || dnv_mirror_lease_valid_until == NULL) {
			gate_answer(cb, cb_arg, -ENOTSUP, "this program has no dnv_mirror: no lease",
				    NULL);
			return;
		}
		if (group == NULL || group[0] == '\0') {
			gate_answer(cb, cb_arg, -EINVAL, "lease_group must not be empty", NULL);
			return;
		}
		copy = strdup(group);
		rc = copy != NULL ? gate_lease_find(group, term, &flag, &until) : -ENOMEM;
		if (rc != 0) {
			free(copy);
			gate_answer(cb, cb_arg, rc, NULL, NULL);
			return;
		}
	}
	free(g->lease_group);
	g->lease_group = copy;
	g->lease_term = clear ? 0 : term;
	g->lease = flag;
	g->lease_until = until;
	g->lease_walked = false;
	dnv_gate_publish(g);
	if (!gate_walk(g, DNV_GATE_WALK_SYNC, gate_lease_walked, cb, cb_arg)) {
		gate_answer(cb, cb_arg, -ENOMEM, NULL, NULL);
	}
}

static int
gate_check_opts(const struct dnv_gate_opts *o, char *msg, size_t len)
{
	if (o->has_hold_deadline_ms &&
	    (o->hold_deadline_ms == 0 || o->hold_deadline_ms > DNV_GATE_HOLD_MAX_MS)) {
		gate_fmt(msg, len, "hold_deadline_ms must be 1 to %u", DNV_GATE_HOLD_MAX_MS);
		return -EINVAL;
	}
	if (o->has_hold_sc && o->hold_sc > 255) {
		gate_fmt(msg, len, "hold_sc must be 0 to 255 (a path status code)");
		return -EINVAL;
	}
	if (o->has_queue_limit && (o->queue_limit == 0 || o->queue_limit > DNV_GATE_QUEUE_LIMIT_MAX)) {
		gate_fmt(msg, len, "queue_limit must be 1 to %u", DNV_GATE_QUEUE_LIMIT_MAX);
		return -EINVAL;
	}
	return 0;
}

static void
gate_apply_opts(struct dnv_gate *g, const struct dnv_gate_opts *o)
{
	if (o->has_hold_on_error) {
		g->hold_on_error = o->hold_on_error;
	}
	if (o->has_hold_on_no_space) {
		g->hold_on_no_space = o->hold_on_no_space;
	}
	if (o->has_hold_deadline_ms) {
		g->hold_deadline_ms = o->hold_deadline_ms;
	}
	if (o->has_hold_sc) {
		g->hold_sc = (uint8_t)o->hold_sc;
	}
	if (o->has_queue_limit) {
		g->queue_limit = o->queue_limit;
	}
}

void
dnv_gate_set_options(const char *name, const struct dnv_gate_opts *o, dnv_gate_cb cb, void *cb_arg)
{
	struct dnv_gate *g;
	char msg[DNV_GATE_MSG_LEN] = "";
	int rc;

	DNV_GATE_ASSERT_APP();
	g = gate_lookup(name, cb, cb_arg);
	if (g == NULL) {
		return;
	}
	rc = gate_check_opts(o, msg, sizeof(msg));
	if (rc != 0) {
		gate_answer(cb, cb_arg, rc, msg, NULL);
		return;
	}
	/* For later holds (DESIGN 8). */
	gate_apply_opts(g, o);
	dnv_gate_publish(g);
	if (!g->hold.active) {
		gate_pub_over(g, gate_hold_st(g));
	}
	if (!gate_walk(g, DNV_GATE_WALK_SYNC, gate_walk_answer_ok, cb, cb_arg)) {
		gate_answer(cb, cb_arg, -ENOMEM, NULL, NULL);
	}
}

static void
gate_count_walked(struct dnv_gate_walk *w)
{
	dnv_gate_count_cb cb = (dnv_gate_count_cb)w->arg;

	cb(w->cb_arg, w->g, w->sum);
}

int
dnv_gate_count_in_flight(struct dnv_gate *g, dnv_gate_count_cb cb, void *cb_arg)
{
	struct dnv_gate_walk *w;

	DNV_GATE_ASSERT_APP();
	if (g->io_device_gone) {
		/* A delete's last step: no channel can be walked any more. */
		return -ENODEV;
	}
	w = dnv_gate_walk_new(g, DNV_GATE_WALK_COUNT, gate_count_walked);
	if (w == NULL) {
		return -ENOMEM;
	}
	w->arg = (void *)cb;
	w->cb_arg = cb_arg;
	dnv_gate_walk_start(w);
	return 0;
}

/* ------------------------------------------------------------------ */
/* Delete, destruct, shutdown (DESIGN 5.5)                              */
/* ------------------------------------------------------------------ */

static void
gate_unregister(struct dnv_gate *g)
{
	if (g->unregistering) {
		return;
	}
	g->unregistering = true;
	SPDK_NOTICELOG("gate %s: unregistering\n", g->name);
	spdk_bdev_unregister(&g->bdev, NULL, NULL);
}

/* A deleting gate goes on: release, then unregister once the queue is
 * failed. Returns true when nothing more is needed now. */
static bool
gate_try_delete(struct dnv_gate *g)
{
	if (g->attaching || g->state == DNV_GATE_RESUMING) {
		g->release_pending = true;
		return false;
	}
	switch (g->state) {
	case DNV_GATE_NO_BASE:
		gate_unregister(g);
		return true;
	case DNV_GATE_RELEASING:
		/* gate_release_drained comes back here. */
		return false;
	default:
		gate_release(g, DNV_GATE_ST_ANA_INACCESSIBLE, &g->cnt.failed_release, gate_unregister);
		return false;
	}
}

static void
gate_probe_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
}

void
dnv_gate_delete(const char *name, dnv_gate_cb cb, void *cb_arg)
{
	struct dnv_gate *g = dnv_gate_find(name);
	struct dnv_gate_waiter *wt;
	struct spdk_bdev_desc *desc;
	char msg[DNV_GATE_MSG_LEN];
	int rc;

	DNV_GATE_ASSERT_APP();
	if (g == NULL) {
		snprintf(msg, sizeof(msg), "no gate named %s", name != NULL ? name : "(none)");
		gate_answer(cb, cb_arg, -ENODEV, msg, NULL);
		return;
	}
	if (!g->deleting) {
		/* DESIGN 15 point 12: no call reads a claim; a write open of a
		 * claimed bdev fails with -EPERM. */
		rc = spdk_bdev_open_ext(g->name, true, gate_probe_event, NULL, &desc);
		if (rc == -EPERM) {
			snprintf(msg, sizeof(msg), "gate %s is claimed (a namespace): remove the "
				 "namespace first", g->name);
			gate_answer(cb, cb_arg, -EBUSY, msg, NULL);
			return;
		}
		if (rc == 0) {
			spdk_bdev_close(desc);
		} else if (rc != -ENODEV) {
			snprintf(msg, sizeof(msg), "cannot open gate %s: %s", g->name, spdk_strerror(-rc));
			gate_answer(cb, cb_arg, rc, msg, NULL);
			return;
		}
	}
	wt = calloc(1, sizeof(*wt));
	if (wt == NULL) {
		gate_answer(cb, cb_arg, -ENOMEM, NULL, NULL);
		return;
	}
	wt->cb = cb;
	wt->cb_arg = cb_arg;
	TAILQ_INSERT_TAIL(&g->delete_waiters, wt, link);
	if (g->deleting) {
		return;
	}
	g->deleting = true;
	SPDK_NOTICELOG("gate %s: deleting\n", g->name);
	gate_try_delete(g);
}

static void
gate_free(struct dnv_gate *g)
{
	spdk_spin_destroy(&g->lock);
	free(g->last_name);
	free(g->lease_group);
	free(g->name);
	free(g);
}

static void
gate_io_device_unregistered(void *io_device)
{
	struct dnv_gate *g = io_device;
	struct dnv_gate_waiter *wt;
	struct dnv_gate_answer ans = {};

	DNV_GATE_ASSERT_APP();
	TAILQ_REMOVE(&g_gates, g, link);
	SPDK_NOTICELOG("gate %s: deleted\n", g->name);
	while ((wt = TAILQ_FIRST(&g->delete_waiters)) != NULL) {
		TAILQ_REMOVE(&g->delete_waiters, wt, link);
		gate_answer(wt->cb, wt->cb_arg, 0, NULL, &ans);
		free(wt);
	}
	spdk_bdev_destruct_done(&g->bdev, 0);
	gate_free(g);
}

/* After destruct: unregister the io_device once nothing of the gate runs. */
static void
gate_maybe_gone(struct dnv_gate *g)
{
	if (!g->destructing || g->io_device_gone) {
		return;
	}
	if (g->state != DNV_GATE_NO_BASE || g->attaching || g->rsm != NULL || g->walks > 0 ||
	    g->drain_running || g->base != NULL || g->old != NULL) {
		return;
	}
	g->io_device_gone = true;
	spdk_poller_unregister(&g->poller);
	spdk_io_device_unregister(g, gate_io_device_unregistered);
}

/* After a delete or at shutdown. A destruct the bdev layer starts by itself
 * runs the same release first (DESIGN 5.5). */
static int
gate_destruct(void *ctx)
{
	struct dnv_gate *g = ctx;

	DNV_GATE_ASSERT_APP();
	g->destructing = true;
	g->unregistering = true;
	if (!g->deleting) {
		g->deleting = true;
		gate_try_delete(g);
	}
	gate_maybe_gone(g);
	return 1;
}

void
dnv_gate_shutdown_all(void)
{
	struct dnv_gate *g;

	DNV_GATE_ASSERT_APP();
	g_gate_shutdown = true;
	TAILQ_FOREACH(g, &g_gates, link) {
		if (g->deleting) {
			continue;
		}
		if (g->attaching || g->state == DNV_GATE_RESUMING) {
			/* After the running resume (DESIGN 5.5). */
			g->release_pending = true;
			continue;
		}
		if (g->state == DNV_GATE_NO_BASE || g->state == DNV_GATE_RELEASING) {
			continue;
		}
		gate_release(g, DNV_GATE_ST_ANA_INACCESSIBLE, &g->cnt.failed_release, NULL);
	}
}

/* ------------------------------------------------------------------ */
/* Create (DESIGN 1.1, 8)                                               */
/* ------------------------------------------------------------------ */

static void
gate_unregistered_free(void *io_device)
{
	gate_free(io_device);
}

int
dnv_gate_create(const struct dnv_gate_create_args *a, struct dnv_gate **out, char *msg,
		size_t msg_len)
{
	struct dnv_gate_opts o = {};
	struct dnv_gate *g;
	struct spdk_bdev *b;
	uint32_t bs = a->block_size != 0 ? a->block_size : DNV_GATE_BLOCK_SIZE_DEFAULT;
	const volatile int *flag = NULL;
	const volatile uint64_t *until = NULL;
	int rc;

	DNV_GATE_ASSERT_APP();
	if (g_gate_shutdown) {
		gate_fmt(msg, msg_len, "the application is shutting down");
		return -ESHUTDOWN;
	}
	if (a->name == NULL || a->name[0] == '\0') {
		gate_fmt(msg, msg_len, "a gate needs a name");
		return -EINVAL;
	}
	if (a->num_blocks == 0) {
		gate_fmt(msg, msg_len, "num_blocks must not be 0");
		return -EINVAL;
	}
	if (bs < 512 || bs > 65536 || (bs & (bs - 1)) != 0) {
		gate_fmt(msg, msg_len, "block_size must be a power of two from 512 to 65536");
		return -EINVAL;
	}
	if (a->num_blocks > UINT64_MAX / bs) {
		gate_fmt(msg, msg_len, "num_blocks is too large");
		return -EINVAL;
	}
	o.has_hold_on_no_space = a->has_hold_on_no_space;
	o.hold_on_no_space = a->hold_on_no_space;
	o.has_hold_deadline_ms = a->hold_deadline_ms != 0;
	o.hold_deadline_ms = a->hold_deadline_ms;
	o.has_hold_sc = a->has_hold_sc;
	o.hold_sc = a->hold_sc;
	o.has_queue_limit = a->queue_limit != 0;
	o.queue_limit = a->queue_limit;
	rc = gate_check_opts(&o, msg, msg_len);
	if (rc != 0) {
		return rc;
	}
	if (a->lease_group != NULL) {
		if (dnv_mirror_lease_flag == NULL || dnv_mirror_lease_valid_until == NULL) {
			gate_fmt(msg, msg_len, "this program has no dnv_mirror: no lease");
			return -ENOTSUP;
		}
		if (a->lease_group[0] == '\0') {
			gate_fmt(msg, msg_len, "lease_group must not be empty");
			return -EINVAL;
		}
	}
	if (dnv_gate_find(a->name) != NULL || spdk_bdev_get_by_name(a->name) != NULL) {
		gate_fmt(msg, msg_len, "a bdev named %s exists", a->name);
		return -EEXIST;
	}

	g = calloc(1, sizeof(*g));
	if (g == NULL) {
		gate_fmt(msg, msg_len, "out of memory");
		return -ENOMEM;
	}
	g->name = strdup(a->name);
	if (a->lease_group != NULL) {
		g->lease_group = strdup(a->lease_group);
		rc = g->lease_group != NULL ?
		     gate_lease_find(a->lease_group, a->lease_term, &flag, &until) : -ENOMEM;
	}
	if (g->name == NULL || (a->lease_group != NULL && rc != 0)) {
		free(g->lease_group);
		free(g->name);
		free(g);
		gate_fmt(msg, msg_len, "out of memory");
		return -ENOMEM;
	}
	g->block_size = bs;
	g->num_blocks = a->num_blocks;
	g->state = DNV_GATE_NO_BASE;
	g->mode = DNV_GATE_MODE_PASS;
	/* DESIGN 15 point 8: on by default. */
	g->hold_on_error = a->has_hold_on_error ? a->hold_on_error : true;
	g->hold_deadline_ms = DNV_GATE_HOLD_DEFAULT_MS;
	g->hold_sc = SPDK_NVME_SC_ASYMMETRIC_ACCESS_INACCESSIBLE;
	g->queue_limit = DNV_GATE_QUEUE_LIMIT_DEFAULT;
	gate_apply_opts(g, &o);
	g->lease = flag;
	g->lease_until = until;
	g->lease_term = a->lease_term;
	TAILQ_INIT(&g->delete_waiters);
	spdk_spin_init(&g->lock);
	g->pub.admit = DNV_GATE_ADMIT_PASS;
	g->pub.end_st = DNV_GATE_ST_ANA_INACCESSIBLE;
	g->pub.over_st = gate_hold_st(g);
	dnv_gate_publish(g);

	if (a->base != NULL) {
		/* No channel exists yet: publishing is enough (DESIGN 3). */
		g->base = gate_open_base(g, a->base, false, NULL, false, &rc, msg, msg_len);
		if (g->base == NULL) {
			gate_free(g);
			return rc;
		}
		g->state = DNV_GATE_ACTIVE;
		gate_pub_base(g, g->base);
		gate_pub_hold_ok(g, true, DNV_GATE_ST_ANA_INACCESSIBLE);
	}

	b = &g->bdev;
	b->name = g->name;
	b->product_name = g_product_name;
	b->write_cache = 0;
	b->blocklen = bs;
	b->blockcnt = a->num_blocks;
	/* DESIGN 5.6: a reset reaches the gate at once. */
	b->reset_io_drain_timeout = 0;
	b->required_alignment = 0;
	if (a->has_uuid) {
		spdk_uuid_copy(&b->uuid, &a->uuid);
	}
	b->ctxt = g;
	b->fn_table = &g_dnv_gate_fn_table;
	b->module = &dnv_gate_if;

	TAILQ_INSERT_TAIL(&g_gates, g, link);
	spdk_io_device_register(g, dnv_gate_ch_create, dnv_gate_ch_destroy,
				sizeof(struct dnv_gate_channel), g->name);
	rc = spdk_bdev_register(b);
	if (rc != 0) {
		gate_fmt(msg, msg_len, "cannot register bdev %s: %s", g->name, spdk_strerror(-rc));
		SPDK_ERRLOG("gate %s: %s\n", g->name, msg != NULL ? msg : "");
		if (spdk_bdev_get_by_name(g->name) == b) {
			/* Registered, then unregistered by the layer, whose destruct
			 * frees the gate: release the base first, as a delete does
			 * (DESIGN 5.5), without a second unregister. */
			g->deleting = true;
			g->unregistering = true;
			gate_try_delete(g);
			return rc;
		}
		TAILQ_REMOVE(&g_gates, g, link);
		gate_close_base(g, g->base, false);
		g->base = NULL;
		spdk_io_device_unregister(g, gate_unregistered_free);
		return rc;
	}
	SPDK_NOTICELOG("gate %s: created, %" PRIu64 " blocks of %u bytes%s%s\n", g->name,
		       a->num_blocks, bs, g->base != NULL ? ", base " : ", no base",
		       g->base != NULL ? g->base->name : "");
	if (out != NULL) {
		*out = g;
	}
	return 0;
}

/* ------------------------------------------------------------------ */
/* bdev function table and module                                       */
/* ------------------------------------------------------------------ */

static int
gate_dump_info_json(void *ctx, struct spdk_json_write_ctx *w)
{
	spdk_json_write_named_object_begin(w, "dnv_gate");
	dnv_gate_write_status_fields(w, ctx, -1);
	spdk_json_write_object_end(w);
	return 0;
}

static void
gate_write_config_json(struct spdk_bdev *bdev, struct spdk_json_write_ctx *w)
{
	/* Nothing: the agent creates gates (DESIGN 8). */
}

static const struct spdk_bdev_fn_table g_dnv_gate_fn_table = {
	.destruct		= gate_destruct,
	.submit_request		= dnv_gate_submit_request,
	.io_type_supported	= dnv_gate_io_type_supported,
	.get_io_channel		= dnv_gate_get_io_channel,
	.dump_info_json		= gate_dump_info_json,
	.write_config_json	= gate_write_config_json,
};

static int
gate_module_init(void)
{
	return 0;
}

static void
gate_module_fini(void)
{
	/* The bdev layer has destructed every gate before this. */
}

/* No examine callbacks: a gate never assembles itself (README section 9). */
struct spdk_bdev_module dnv_gate_if = {
	.name		= "dnv_gate",
	.module_init	= gate_module_init,
	.module_fini	= gate_module_fini,
	.get_ctx_size	= dnv_gate_get_ctx_size,
};

SPDK_BDEV_MODULE_REGISTER(dnv_gate, &dnv_gate_if)
