/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_mirror_fill.c: the owner-thread loops that move data between legs.
 *
 *  - equalize(R) makes region R equal on every healthy leg (DESIGN 8.1). It
 *    is used by the resync, by reads of unverified regions (8.3), by fills
 *    that reach an unverified region (DESIGN_ISSUES.md 1) and by scrub
 *    repair (12).
 *  - The resync engine walks the unverified regions in address order (8.2)
 *    and serves on-demand equalize requests first (8.3); the walk is rate
 *    limited, the requests are not.
 *  - Fills bring a leg in: catch-up, compare or copy (9.2, 9.3, 9.4), then
 *    promotion (9.3). Replace (9.6) is an add plus a remove, with a deadline
 *    and a rollback.
 *  - Membership requests from the agent: add, re-add, replace, remove (9.5),
 *    fail (9.1); the data bitmap (8.2, 9.2 step 3); scrub (12).
 *  - The rate limiter (R16): one token bucket per mirror shared by the resync
 *    walk and the fills, and one for the scrub.
 *
 * Every loop is a callback-driven state machine on the owner thread; nothing
 * blocks. A loop holds at most one bucket barrier at a time and never waits
 * for another barrier while it holds one, except promotion, which raises
 * every bucket one by one; promotions are serialized per mirror, so the
 * barriers cannot deadlock (ARCHITECTURE.md "Buckets").
 *
 * Lifetime: every asynchronous call whose callback touches this file's state
 * is counted in fs->npending. dnv_fill_stop_all() completes once every loop
 * is idle and nothing is pending; superblock requests that may never complete
 * (a stuck writer) are not counted: they carry a heap "ticket" that is
 * orphaned at stop, and an orphaned ticket touches nothing but itself and its
 * API op. Entry points nest (fs->depth); only the outermost one may finish a
 * stop, and it does so as its very last action, because a stop waiter may
 * free this state (dnv_fill_fini).
 */

#include "dnv_mirror_internal.h"

#include "spdk/string.h"
#include "spdk/util.h"

#define DNV_FILL_POLL_US	1000	/* this file's owner poller: timers, retries, deadlines */
#define DNV_FILL_BATCH		1024	/* synchronous steps of one loop before it yields */
#define DNV_FILL_RETRY_MS	1	/* a barrier or the promotion slot was taken */
#define DNV_FILL_NOMEM_MS	10	/* a buffer or bitmap allocation failed */
#define DNV_FILL_WAIT_MS	10	/* waiting for another party (exclusion, close) */
#define DNV_FILL_RATE_MAX_WAIT_MS 1000	/* re-check the rate at least once a second */
#define DNV_NO_BUCKET		UINT32_MAX
#define DNV_NO_REGION		UINT64_MAX
#define DNV_MAX_STOP_WAITERS	8
#define DNV_BUF_ALIGN		0x1000

/* ------------------------------------------------------------------ */
/* Types                                                               */
/* ------------------------------------------------------------------ */

enum dnv_loop_kind {
	DNV_LK_RESYNC = 0,	/* resync walk + on-demand equalize requests */
	DNV_LK_FILL,		/* one per slot */
	DNV_LK_SCRUB,		/* scrub start or repair */
};

enum dnv_loop_state {
	LS_IDLE = 0,		/* not running */
	LS_TIMER,		/* waiting until wake_tick, then wait_state */
	LS_WAIT,		/* waiting for an asynchronous callback */
	LS_PICK,		/* choose the next region (or finish) */
	LS_RAISE,		/* raise the barrier of l->region's bucket */
	LS_REGION,		/* barrier held and drained: start the region's work */
	LS_PIECE,		/* start the next piece of the region operation */
	LS_PIECE_DONE,		/* every IO of the piece ended */
	LS_REGION_DONE,		/* the region operation finished or was aborted */
	LS_FINISH,		/* the loop ends; leg states are left as they are */
	/* fills only */
	LS_F_EPOCH_DONE,	/* 9.2 step 2 done */
	LS_F_WAIT_BITMAP,	/* 9.2 step 3: waiting for the agent's data bitmap */
	LS_F_PROMOTE,
	LS_F_PROMOTE_RAISE,
	LS_F_PROMOTE_DRAIN,
	LS_F_PROMOTE_CHECK,
	LS_F_PROMOTE_RESULT,	/* the add superblock's request completed */
	LS_F_UNDO_DONE,		/* the superblock after a failed promotion is durable */
	LS_F_FAILED,		/* the fill failed: leg out (or replace rollback) */
	LS_F_RB_BEGIN,		/* replace rollback / add abort: drop the new leg */
	LS_F_RB_DRAINED,
	LS_F_RB_DETACHED,
	LS_F_RB_WAIT_CLOSE,
	LS_F_RB_FINAL,
};

enum dnv_rop_kind {
	ROP_EQUALIZE = 0,	/* 8.1: read every healthy leg, write the source's data where it differs */
	ROP_COPY,		/* 9.3: read a healthy leg, write the filling leg */
	ROP_COMPARE,		/* 9.3: read both, write the filling leg where it differs */
	ROP_SCRUB,		/* 12: read every healthy leg, compare, change nothing */
};

enum dnv_rop_abort {
	ROP_OK = 0,
	ROP_ABORT_FORBIDDEN,	/* frozen or deleting: nothing more is written (11.3) */
	ROP_ABORT_FAILED,	/* the fill was failed meanwhile */
	ROP_ABORT_TARGET,	/* IO on the filling leg failed */
	ROP_ABORT_NOSRC,	/* no healthy leg could be read */
	ROP_ABORT_STOP,		/* stopping and no buffer could be had: leave the region as it is */
};

enum dnv_rop_phase {
	PH_READ = 0,
	PH_WRITE,
};

/* One region operation: the region's pieces, one piece at a time. */
struct dnv_rop {
	int		kind;		/* enum dnv_rop_kind */
	uint64_t	region;
	uint8_t		target;		/* COPY/COMPARE: the filling leg */
	uint64_t	off;		/* next piece, blocks from the region start */
	uint64_t	nblocks;	/* current piece */
	int		phase;
	uint8_t		bad;		/* slots left out for the rest of this region */
	uint8_t		issued;		/* slots with an IO in the current phase */
	uint8_t		ok;
	uint8_t		fail;
	uint8_t		nochan;
	int		sct[DNV_MIRROR_MAX_SLOTS];
	int		sc[DNV_MIRROR_MAX_SLOTS];
	int		src;		/* source slot of the current piece */
	int		outstanding;
	bool		mismatch;	/* SCRUB */
	int		abort;		/* enum dnv_rop_abort */
};

struct dnv_fill_state;
struct dnv_fill_ticket;

struct dnv_loop {
	struct dnv_mirror	*m;
	struct dnv_fill_state	*fs;
	int			kind;		/* enum dnv_loop_kind */
	uint8_t			slot;		/* fill: the filling leg */
	bool			active;
	int			state;		/* enum dnv_loop_state */
	int			wait_state;	/* LS_TIMER: state to enter at wake_tick */
	uint64_t		wake_tick;	/* 0: yield (continue as soon as possible) */
	bool			in_run;
	bool			again;

	void			*buf[DNV_MIRROR_MAX_SLOTS];	/* one piece buffer per slot, lazily */
	struct dnv_legio	lio[DNV_MIRROR_MAX_SLOTS];

	uint64_t		pos;		/* next region to look at */
	uint64_t		region;		/* region being worked on */
	int			want;		/* barrier type to raise */
	uint32_t		bucket;		/* barrier held, DNV_NO_BUCKET if none */
	int			btype;		/* type of the barrier held */
	struct dnv_rop		rop;

	/* fill */
	enum dnv_fill_mode	mode;
	bool			bitmap_applied;	/* COMPARE/COPY: the data bitmap is in the todo */
	bool			failed;		/* the leg is unreachable (or the replace deadline passed) */
	enum dnv_fail_reason	fail_reason;
	int			fail_sct;
	int			fail_sc;
	uint32_t		promo_next;	/* buckets [0, promo_next) are raised by this promotion */
	uint32_t		promo_drain;	/* buckets [0, promo_drain) are drained */
	struct dnv_fill_ticket	*ticket;	/* promotion superblock request in flight */
	int			promo_rc;
	struct dnv_bitmap	*rb_todo;	/* rollback: todo to free after the epoch drain */
	struct dnv_api_op	*rb_op;		/* add abort: the op answered when the slot is empty */
	int			rb_rc;
	char			rb_msg[192];

	/* scrub */
	bool			stop_req;	/* scrub stop asked */
};

struct dnv_rate {
	double		tokens;		/* bytes; may go negative (debt) */
	uint64_t	last_tick;
};

enum dnv_ticket_kind {
	TK_PROMOTE = 0,		/* the add superblock of a promotion (9.3 step 3) */
	TK_UNDO,		/* the superblock after a failed promotion */
	TK_REMOVE,		/* the remove superblock (9.5) */
	TK_FAIL,		/* the exclusion superblock of a fail_leg request (9.1) */
};

enum dnv_remove_purpose {
	RM_API = 0,
	RM_REPLACE,		/* 9.6 step 2: remove the old leg */
	RM_ROLLBACK,		/* 9.6: drop the new leg once it is a member */
};

/* A superblock request made by this file (see the lifetime note above). */
struct dnv_fill_ticket {
	struct dnv_mirror		*m;
	struct dnv_fill_state		*fs;
	int				kind;		/* enum dnv_ticket_kind */
	int				purpose;	/* TK_REMOVE: enum dnv_remove_purpose */
	uint8_t				slot;
	struct dnv_api_op		*op;		/* answered when the request completes */
	struct dnv_bitmap		*todo;		/* TK_REMOVE: freed after the epoch drain */
	bool				orphan;
	TAILQ_ENTRY(dnv_fill_ticket)	link;
};

enum dnv_mop_kind {
	MOP_ADD = 0,
	MOP_READD,
	MOP_REPLACE,
};

/* The setup of an add, re-add or replace, up to the fill's start. */
struct dnv_fill_mop {
	struct dnv_mirror	*m;
	struct dnv_fill_state	*fs;
	struct dnv_api_op	*op;
	int			kind;		/* enum dnv_mop_kind */
	char			bdev[DNV_MAX_NAME];
	bool			wipe;
	int			slot;		/* -1 until known */
	int			old_slot;	/* replace: X */
	uint32_t		deadline_s;	/* replace; 0: none */
	bool			need_zero;	/* add with wipe: clear the old superblock slots */
	void			*zbuf;
	struct dnv_legio	lio;
};

enum dnv_replace_state {
	RP_FILL = 0,		/* Y is being filled */
	RP_REMOVE,		/* Y is healthy; X is being removed */
};

struct dnv_replace {
	uint8_t		x;
	uint8_t		y;
	int		state;		/* enum dnv_replace_state */
	uint64_t	deadline_tick;	/* 0 = none */
	/* RP_REMOVE: the remove of X has started; until then it is retried
	 * from the poller at retry_tick while X is not yet removable (FAILING,
	 * FILLING, busy). */
	bool		remove_started;
	uint64_t	retry_tick;
};

struct dnv_stop_waiter {
	dnv_owner_cb	cb;
	void		*arg;
};

struct dnv_fill_state {
	struct dnv_mirror	*m;
	struct spdk_poller	*poller;
	uint32_t		depth;		/* nesting of entry points */
	uint64_t		npending;	/* counted asynchronous callbacks outstanding */
	bool			stopping;	/* dnv_fill_stop_all was called (permanent) */
	bool			stop_done;
	struct dnv_stop_waiter	waiters[DNV_MAX_STOP_WAITERS];
	int			nwaiters;

	struct dnv_rate		mrate;		/* resync walk + fills (R16) */
	struct dnv_rate		srate;		/* scrub (12) */
	bool			scrub_has_rate;
	uint64_t		scrub_rate_mib_s;
	bool			scrub_repair;
	uint64_t		*repair_list;
	uint32_t		repair_n;
	uint32_t		repair_i;
	struct dnv_api_op	*scrub_stop_op;

	/* On-demand equalize requests (8.3): set by any thread, cleared by the owner. */
	struct dnv_bitmap	*eq_req;
	int64_t			eq_count;	/* atomic: bits set and not yet taken */
	uint32_t		eq_kick;	/* atomic: a message to the owner is due/pending */
	uint64_t		eq_cursor;

	struct dnv_loop		resync;
	struct dnv_loop		fill[DNV_MIRROR_MAX_SLOTS];
	struct dnv_loop		scrub;

	bool			slot_busy[DNV_MIRROR_MAX_SLOTS];	/* a setup/remove owns the slot */
	bool			has_saved_pos[DNV_MIRROR_MAX_SLOTS];
	uint64_t		saved_pos[DNV_MIRROR_MAX_SLOTS];
	int			promoter;	/* slot whose promotion raises/holds every bucket, -1 */

	struct dnv_replace	*replace;
	TAILQ_HEAD(, dnv_fill_ticket) tickets;
	uint64_t		token_seq;
};

static void loop_run(struct dnv_loop *l);
static void ticket_cb(struct dnv_mirror *m, int rc, void *arg);
static void replace_finish(struct dnv_fill_state *fs, bool ok, const char *why);
static void replace_remove_old(struct dnv_fill_state *fs);
static void replace_try_remove(struct dnv_fill_state *fs);
static bool eq_restart_agrees(const struct dnv_mirror *m, uint8_t healthy);
static int remove_begin(struct dnv_fill_state *fs, uint8_t slot, struct dnv_api_op *op,
			int purpose, char *err, size_t errlen);

/* ------------------------------------------------------------------ */
/* Small helpers                                                       */
/* ------------------------------------------------------------------ */

#define STEP(l, s) do { (l)->state = (s); (l)->again = true; } while (0)

static inline struct dnv_fill_state *
fill_state(struct dnv_mirror *m)
{
	return m->fill_priv;
}

static inline uint64_t
legset_load(const struct dnv_mirror *m)
{
	return __atomic_load_n(&m->legset, __ATOMIC_ACQUIRE);
}

static inline uint8_t
healthy_mask(const struct dnv_mirror *m)
{
	return DNV_LS_HEALTHY(legset_load(m));
}

static inline int
lowest_slot(uint8_t mask)
{
	return mask != 0 ? __builtin_ctz(mask) : -1;
}

static inline uint64_t
region_bytes(const struct dnv_mirror *m)
{
	return m->region_blocks * m->block_size;
}

static uint64_t
piece_blocks(const struct dnv_mirror *m)
{
	uint64_t pb = DNV_COPY_PIECE_BYTES / m->block_size;

	if (pb == 0) {
		pb = 1;
	}
	if (pb > m->region_blocks) {
		pb = m->region_blocks;
	}
	return pb;
}

static uint64_t
fill_wall_ms(void)
{
	struct timespec ts;

	clock_gettime(CLOCK_REALTIME, &ts);
	return (uint64_t)ts.tv_sec * 1000u + (uint64_t)ts.tv_nsec / 1000000u;
}

static void
cnt_add(uint64_t *c, uint64_t n)
{
	__atomic_fetch_add(c, n, __ATOMIC_RELAXED);
}

/* A region "is unverified" when its bit is set in either map (ARCHITECTURE.md). */
static bool
region_unverified(const struct dnv_mirror *m, uint64_t r)
{
	return (m->unverified != NULL && dnv_bitmap_test(m->unverified, r)) ||
	       (m->failmark != NULL && dnv_bitmap_test(m->failmark, r));
}

/* First region >= from set in unverified | failmark, or region_count. */
static uint64_t
next_unverified(const struct dnv_mirror *m, uint64_t from)
{
	uint64_t a = m->region_count, b = m->region_count;

	if (m->unverified != NULL) {
		a = dnv_bitmap_find_next(m->unverified, from);
	}
	if (m->failmark != NULL) {
		b = dnv_bitmap_find_next(m->failmark, from);
	}
	return spdk_min(a, b);
}

static const char *
fill_mode_str(enum dnv_fill_mode mode)
{
	switch (mode) {
	case DNV_FILL_CATCHUP:
		return "catch-up";
	case DNV_FILL_COMPARE:
		return "compare";
	case DNV_FILL_COPY:
		return "copy";
	default:
		return "none";
	}
}

static const char *
leg_state_str(enum dnv_leg_state s)
{
	switch (s) {
	case DNV_LEG_EMPTY:
		return "empty";
	case DNV_LEG_HEALTHY:
		return "healthy";
	case DNV_LEG_FAILING:
		return "failing";
	case DNV_LEG_OUT:
		return "out";
	case DNV_LEG_FILLING:
		return "filling";
	case DNV_LEG_REMOVED:
		return "removed";
	default:
		return "?";
	}
}

static const char *
rop_kind_str(int kind)
{
	switch (kind) {
	case ROP_EQUALIZE:
		return "equalize";
	case ROP_COPY:
		return "copy";
	case ROP_COMPARE:
		return "compare";
	case ROP_SCRUB:
		return "scrub";
	default:
		return "?";
	}
}

/* Loops stop for good: dnv_fill_stop_all, the core's stop flag, a frozen or
 * deleting mirror, or a finished stop. On-demand equalize requests are still
 * served while only the run state says STOPPING (reads already admitted may
 * wait for them). */
static bool
fs_quit(const struct dnv_fill_state *fs)
{
	int s = dnv_run_state(fs->m);

	return fs->stopping || fs->m->stop_requested || s == DNV_RUN_FROZEN ||
	       s == DNV_RUN_DELETING || s == DNV_RUN_STOPPED;
}

/* The resync walk, fills and scrub also stop when an orderly stop begins (10 step 1). */
static bool
fs_loops_stop(const struct dnv_fill_state *fs)
{
	return fs_quit(fs) || dnv_run_state(fs->m) == DNV_RUN_STOPPING;
}

/* Drop slot's bit from the filling mask (the healthy mask is unchanged, so the
 * decided generation is kept: the leg was never healthy). */
static void
drop_filling_bit(struct dnv_mirror *m, uint8_t slot)
{
	uint64_t ls = legset_load(m);
	uint8_t f = DNV_LS_FILLING(ls);

	if (f & (1u << slot)) {
		dnv_owner_publish_legset(m, DNV_LS_HEALTHY(ls), (uint8_t)(f & ~(1u << slot)));
	}
}

/* Owner: slot whose attached bdev is named name, or -1. */
static int
find_attached_by_name(struct dnv_mirror *m, const char *name)
{
	int s;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		struct dnv_mirror_leg *leg = &m->legs[s];

		if (leg->desc != NULL && leg->bdev_name != NULL && strcmp(leg->bdev_name, name) == 0) {
			return s;
		}
	}
	return -1;
}

/* Owner: member slot (not empty) whose leg uuid is uuid, or -1. */
static int
find_member_slot(struct dnv_mirror *m, const struct spdk_uuid *uuid)
{
	int s;

	if (spdk_uuid_is_null(uuid)) {
		return -1;
	}
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		struct dnv_mirror_leg *leg = &m->legs[s];

		if (leg->state != DNV_LEG_EMPTY && spdk_uuid_compare(&leg->uuid, uuid) == 0) {
			return s;
		}
	}
	return -1;
}

/* Owner: an EMPTY slot that no setup has reserved, or -1. */
static int
find_free_slot(struct dnv_fill_state *fs)
{
	int s;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (fs->m->legs[s].state == DNV_LEG_EMPTY && !fs->slot_busy[s] && !fs->fill[s].active) {
			return s;
		}
	}
	return -1;
}

/* Owner: slots in use or reserved (R1 counts configured legs). */
static int
count_used_slots(struct dnv_fill_state *fs)
{
	int s, n = 0;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (fs->m->legs[s].state != DNV_LEG_EMPTY || fs->slot_busy[s] || fs->fill[s].active) {
			n++;
		}
	}
	return n;
}

/* Owner: make slot empty (its descriptor is closed and its todo freed already). */
static void
slot_reset_empty(struct dnv_mirror *m, uint8_t slot)
{
	struct dnv_mirror_leg *leg = &m->legs[slot];

	assert(leg->desc == NULL);
	assert(leg->todo == NULL);
	leg->state = DNV_LEG_EMPTY;
	memset(&leg->uuid, 0, sizeof(leg->uuid));
	leg->in_sb = false;
	leg->todo_known = false;
	leg->map_bound.set = false;	/* the saved map's bound belonged to the old leg */
	leg->fill_mode = DNV_FILL_NONE;
	leg->fill_pos = 0;
	leg->fill_done = 0;
	leg->fill_total = 0;
	leg->promoting = false;
	memset(&leg->failure, 0, sizeof(leg->failure));
}

static void
record_failure(struct dnv_mirror_leg *leg, enum dnv_fail_reason reason, int sct, int sc)
{
	leg->failure.reason = reason;
	leg->failure.sct = sct;
	leg->failure.sc = sc;
	leg->failure.wall_ms = fill_wall_ms();
}

/* ------------------------------------------------------------------ */
/* Rate limiter (R16)                                                  */
/* ------------------------------------------------------------------ */

/*
 * Token bucket in bytes per second. A loop takes the bytes of one region
 * before it works on it; the bucket may go into debt by one region, so the
 * average rate is right for any region size. Returns false and the ticks to
 * wait when the bucket is empty. rate_mib_s 0 = unlimited. The rate is read
 * at every call, so dnv_mirror_set_options takes effect at once.
 */
static bool
rate_take(struct dnv_rate *r, uint64_t rate_mib_s, uint64_t bytes, uint64_t *wait_ticks)
{
	uint64_t now = spdk_get_ticks();
	uint64_t hz = spdk_get_ticks_hz();
	double bps, burst, wait;

	if (rate_mib_s == 0) {
		r->tokens = 0;
		r->last_tick = now;
		return true;
	}
	bps = (double)rate_mib_s * 1048576.0;
	burst = bps / 10.0;	/* at most 100 ms of credit */
	if (r->last_tick == 0) {
		r->tokens = burst;
	} else {
		r->tokens += (double)(now - r->last_tick) * bps / (double)hz;
		if (r->tokens > burst) {
			r->tokens = burst;
		}
	}
	r->last_tick = now;
	if (r->tokens > 0) {
		r->tokens -= (double)bytes;
		return true;
	}
	wait = (-r->tokens) * (double)hz / bps + 1.0;
	if (wait > (double)dnv_ms_to_ticks(DNV_FILL_RATE_MAX_WAIT_MS)) {
		wait = (double)dnv_ms_to_ticks(DNV_FILL_RATE_MAX_WAIT_MS);
	}
	*wait_ticks = (uint64_t)wait;
	return false;
}

/* ------------------------------------------------------------------ */
/* Entry points, stop completion                                       */
/* ------------------------------------------------------------------ */

static void
orphan_all_tickets(struct dnv_fill_state *fs)
{
	struct dnv_fill_ticket *t, *tmp;
	int s;

	TAILQ_FOREACH_SAFE(t, &fs->tickets, link, tmp) {
		TAILQ_REMOVE(&fs->tickets, t, link);
		t->orphan = true;
	}
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		fs->fill[s].ticket = NULL;
	}
}

static void
check_stop_done(struct dnv_fill_state *fs)
{
	struct dnv_stop_waiter w[DNV_MAX_STOP_WAITERS];
	struct dnv_mirror *m = fs->m;
	int i, n;

	if (!fs->stopping || fs->stop_done || fs->npending != 0) {
		return;
	}
	if (fs->resync.active || fs->scrub.active) {
		return;
	}
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (fs->fill[i].active) {
			return;
		}
	}
	fs->stop_done = true;
	orphan_all_tickets(fs);
	n = fs->nwaiters;
	memcpy(w, fs->waiters, sizeof(w[0]) * (size_t)n);
	fs->nwaiters = 0;
	SPDK_DEBUGLOG(dnv_mirror, "mirror %s: every fill/resync/scrub loop stopped\n", m->name);
	/* Last: a waiter may free fs (dnv_fill_fini). */
	for (i = 0; i < n; i++) {
		w[i].cb(m, w[i].arg);
	}
}

static inline void
fs_enter(struct dnv_fill_state *fs)
{
	fs->depth++;
}

/* Must be the caller's last statement: it may free fs. */
static inline void
fs_leave(struct dnv_fill_state *fs)
{
	assert(fs->depth > 0);
	if (--fs->depth == 0) {
		check_stop_done(fs);
	}
}

/* ------------------------------------------------------------------ */
/* Loop infrastructure                                                 */
/* ------------------------------------------------------------------ */

static void
loop_init(struct dnv_loop *l, struct dnv_fill_state *fs, int kind, uint8_t slot)
{
	memset(l, 0, sizeof(*l));
	l->m = fs->m;
	l->fs = fs;
	l->kind = kind;
	l->slot = slot;
	l->state = LS_IDLE;
	l->bucket = DNV_NO_BUCKET;
}

/* Reset a fill loop's per-run fields before it is used again. */
static void
loop_reset(struct dnv_loop *l)
{
	int s;

	assert(!l->active);
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		assert(l->buf[s] == NULL);
	}
	memset(&l->rop, 0, sizeof(l->rop));
	l->state = LS_IDLE;
	l->wait_state = LS_IDLE;
	l->wake_tick = 0;
	l->again = false;
	l->pos = 0;
	l->region = 0;
	l->want = DNV_BARRIER_NONE;
	l->bucket = DNV_NO_BUCKET;
	l->btype = DNV_BARRIER_NONE;
	l->mode = DNV_FILL_NONE;
	l->bitmap_applied = false;
	l->failed = false;
	l->fail_reason = DNV_FAIL_NONE;
	l->fail_sct = 0;
	l->fail_sc = 0;
	l->promo_next = 0;
	l->promo_drain = 0;
	l->ticket = NULL;
	l->promo_rc = 0;
	l->rb_todo = NULL;
	l->rb_op = NULL;
	l->rb_rc = 0;
	l->rb_msg[0] = '\0';
	l->stop_req = false;
}

static void
loop_timer(struct dnv_loop *l, uint64_t ticks, int next)
{
	l->wait_state = next;
	l->wake_tick = spdk_get_ticks() + ticks;
	l->state = LS_TIMER;
}

static bool
loop_bufs(struct dnv_loop *l, uint8_t mask)
{
	size_t len = (size_t)(piece_blocks(l->m) * l->m->block_size);
	int s;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if ((mask & (1u << s)) && l->buf[s] == NULL) {
			l->buf[s] = spdk_dma_malloc(len, DNV_BUF_ALIGN, NULL);
			if (l->buf[s] == NULL) {
				return false;
			}
		}
	}
	return true;
}

static void
loop_free_bufs(struct dnv_loop *l)
{
	int s;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (l->buf[s] != NULL) {
			spdk_dma_free(l->buf[s]);
			l->buf[s] = NULL;
		}
	}
}

static void
barrier_drop(struct dnv_loop *l)
{
	if (l->bucket != DNV_NO_BUCKET) {
		dnv_barrier_lower(l->m, l->bucket);
		l->bucket = DNV_NO_BUCKET;
		l->btype = DNV_BARRIER_NONE;
	}
}

static void
promo_lower_all(struct dnv_loop *l)
{
	uint32_t b;

	for (b = 0; b < l->promo_next; b++) {
		dnv_barrier_lower(l->m, b);
	}
	l->promo_next = 0;
	l->promo_drain = 0;
	if (l->fs->promoter == (int)l->slot) {
		l->fs->promoter = -1;
	}
}

static void
fill_update_data_wanted(struct dnv_fill_state *fs)
{
	bool any = false;
	int s;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (fs->fill[s].active && fs->fill[s].state == LS_F_WAIT_BITMAP) {
			any = true;
		}
	}
	fs->m->data_wanted = any;
}

static bool
is_replace_y(const struct dnv_loop *l)
{
	const struct dnv_replace *rp = l->fs->replace;

	return l->kind == DNV_LK_FILL && rp != NULL && rp->state == RP_FILL && rp->y == l->slot;
}

/* The loop ends. Fill loops leave their leg's state as it is (core decides
 * at a stop). */
static void
loop_finish(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_mirror *m = l->m;

	barrier_drop(l);
	if (l->kind == DNV_LK_FILL) {
		promo_lower_all(l);
	}
	loop_free_bufs(l);
	l->active = false;
	l->state = LS_IDLE;
	switch (l->kind) {
	case DNV_LK_FILL:
		fill_update_data_wanted(fs);
		break;
	case DNV_LK_SCRUB:
		m->scrub_active = false;
		free(fs->repair_list);
		fs->repair_list = NULL;
		fs->repair_n = 0;
		fs->repair_i = 0;
		fs->scrub_repair = false;
		l->stop_req = false;
		if (fs->scrub_stop_op != NULL) {
			dnv_api_done(fs->scrub_stop_op, 0, "scrub stopped");
			fs->scrub_stop_op = NULL;
		}
		break;
	default:
		break;
	}
}

static void loop_step(struct dnv_loop *l);

static void
loop_resume_msg(void *arg)
{
	struct dnv_loop *l = arg;
	struct dnv_fill_state *fs = l->fs;

	fs_enter(fs);
	assert(fs->npending > 0);
	fs->npending--;
	if (l->active && l->state == LS_TIMER && l->wake_tick == 0) {
		l->state = l->wait_state;
		loop_run(l);
	}
	fs_leave(fs);
}

/*
 * Run a loop's state machine. Re-entrant: a callback that completes
 * synchronously inside a step only marks the loop to go on (trampoline), so
 * the stack stays flat. After DNV_FILL_BATCH steps the loop yields to the
 * thread and goes on from a message (or from the poller).
 */
static void
loop_run(struct dnv_loop *l)
{
	int budget = DNV_FILL_BATCH;

	if (l->in_run) {
		l->again = true;
		return;
	}
	l->in_run = true;
	do {
		l->again = false;
		loop_step(l);
	} while (l->again && --budget > 0);
	l->in_run = false;
	if (l->again) {
		l->again = false;
		l->wait_state = l->state;
		l->wake_tick = 0;
		l->state = LS_TIMER;
		l->fs->npending++;
		if (spdk_thread_send_msg(spdk_get_thread(), loop_resume_msg, l) != 0) {
			l->fs->npending--;	/* the poller picks it up */
		}
	}
}

/* Wake a loop that waits passively, so that it sees a stop or a failure. */
static void
loop_wake(struct dnv_loop *l)
{
	if (!l->active) {
		return;
	}
	if (l->state == LS_TIMER) {
		l->state = l->wait_state;
		loop_run(l);
	} else if (l->state == LS_F_WAIT_BITMAP) {
		if (l->failed || fs_loops_stop(l->fs)) {
			l->state = l->failed ? LS_F_FAILED : LS_FINISH;
			loop_run(l);
		}
	}
}

/* State to go to when the loop must not go on, or -1. */
static int
loop_quit_state(const struct dnv_loop *l)
{
	if (l->kind == DNV_LK_FILL && l->failed) {
		return LS_F_FAILED;
	}
	if (fs_loops_stop(l->fs)) {
		return LS_FINISH;
	}
	if (l->kind == DNV_LK_SCRUB && l->stop_req) {
		return LS_FINISH;
	}
	return -1;
}

/* The loop must stop waiting (the rule loop_raise applies: the resync engine
 * keeps serving on-demand requests while only the run state says STOPPING). */
static bool
loop_must_quit(const struct dnv_loop *l)
{
	return loop_quit_state(l) >= 0 && (l->kind != DNV_LK_RESYNC || fs_quit(l->fs));
}

static void
loop_lio_cb(struct dnv_legio *lio, bool success)
{
	struct dnv_loop *l = lio->cb_arg;
	struct dnv_fill_state *fs = l->fs;
	struct dnv_rop *r = &l->rop;
	uint8_t s = lio->slot;

	fs_enter(fs);
	assert(fs->npending > 0);
	fs->npending--;
	if (success) {
		r->ok |= (uint8_t)(1u << s);
	} else {
		r->fail |= (uint8_t)(1u << s);
		r->sct[s] = lio->sct;
		r->sc[s] = lio->sc;
		if (lio->nochannel) {
			r->nochan |= (uint8_t)(1u << s);
		}
	}
	assert(r->outstanding > 0);
	if (--r->outstanding == 0) {
		l->state = LS_PIECE_DONE;
		loop_run(l);
	}
	fs_leave(fs);
}

/* Leg-absolute block = data offset + mirror block (DESIGN 3.1). */
static void
loop_submit_one(struct dnv_loop *l, uint8_t slot, int op, void *buf)
{
	struct dnv_mirror *m = l->m;
	struct dnv_rop *r = &l->rop;
	struct dnv_legio *lio = &l->lio[slot];

	memset(lio, 0, sizeof(*lio));
	lio->slot = slot;
	lio->op = (uint8_t)op;
	lio->iov.iov_base = buf;
	lio->iov.iov_len = (size_t)(r->nblocks * m->block_size);
	lio->iovs = &lio->iov;
	lio->iovcnt = 1;
	lio->offset_blocks = m->data_offset_blocks + r->region * m->region_blocks + r->off;
	lio->num_blocks = r->nblocks;
	lio->cb = loop_lio_cb;
	lio->cb_arg = l;
	if (m->owner_ch == NULL) {
		lio->nochannel = true;
		loop_lio_cb(lio, false);
		return;
	}
	dnv_legio_submit(m->owner_ch, lio);
}

/* Issue op on every slot of mask (non-empty); writes send buf[wsrc]. */
static void
loop_submit_mask(struct dnv_loop *l, uint8_t mask, int op, int wsrc)
{
	struct dnv_rop *r = &l->rop;
	int n = __builtin_popcount(mask);
	uint8_t s;

	assert(n > 0);
	r->issued = mask;
	r->ok = 0;
	r->fail = 0;
	r->nochan = 0;
	r->outstanding = n;
	l->fs->npending += (uint64_t)n;
	l->state = LS_WAIT;
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (mask & (1u << s)) {
			loop_submit_one(l, s, op, op == DNV_LEGIO_READ ? l->buf[s] : l->buf[wsrc]);
		}
	}
}

static void
loop_drained_cb(struct dnv_mirror *m, void *arg)
{
	struct dnv_loop *l = arg;
	struct dnv_fill_state *fs = l->fs;

	fs_enter(fs);
	assert(fs->npending > 0);
	fs->npending--;
	l->state = LS_REGION;
	loop_run(l);
	fs_leave(fs);
}

/* DESIGN 8.1 step 1 / 9.3 step 1 / 12: wait until the held bucket drained. */
static void
loop_wait_drained(struct dnv_loop *l)
{
	l->state = LS_WAIT;
	l->fs->npending++;
	dnv_barrier_wait_drained(l->m, l->bucket, loop_drained_cb, l);
}

static void
loop_raise(struct dnv_loop *l)
{
	struct dnv_mirror *m = l->m;
	uint32_t b;
	int q;

	/* The resync engine keeps serving on-demand requests while only the run
	 * state says STOPPING (see fs_quit); other loops stop at once. */
	q = loop_quit_state(l);
	if (q >= 0 && (l->kind != DNV_LK_RESYNC || fs_quit(l->fs))) {
		STEP(l, q);
		return;
	}
	/* Do not start an equalize while an exclusion, removal or source
	 * change is not yet durable (see eq_restart_agrees); wait without
	 * holding a barrier. The reads of the region stay parked meanwhile. */
	if (l->want == DNV_BARRIER_EQUALIZE && !eq_restart_agrees(m, healthy_mask(m))) {
		loop_timer(l, dnv_ms_to_ticks(DNV_FILL_WAIT_MS), LS_RAISE);
		return;
	}
	b = dnv_bucket_of(m->nbuckets, l->region);
	if (!dnv_barrier_try_raise(m, b, (enum dnv_barrier)l->want)) {
		/* Taken by another loop (or the promotion): try again shortly. */
		loop_timer(l, dnv_ms_to_ticks(DNV_FILL_RETRY_MS), LS_RAISE);
		return;
	}
	l->bucket = b;
	l->btype = l->want;
	loop_wait_drained(l);
}

/* ------------------------------------------------------------------ */
/* Region operations                                                   */
/* ------------------------------------------------------------------ */

static void
rop_init(struct dnv_loop *l, int kind)
{
	struct dnv_rop *r = &l->rop;

	memset(r, 0, sizeof(*r));
	r->kind = kind;
	r->region = l->region;
	r->target = l->slot;
	r->src = -1;
	STEP(l, LS_PIECE);
}

static int
rop_abort_reason(const struct dnv_loop *l)
{
	if (dnv_writes_forbidden(l->m)) {
		return ROP_ABORT_FORBIDDEN;
	}
	if (l->kind == DNV_LK_FILL && l->failed) {
		return ROP_ABORT_FAILED;
	}
	return ROP_OK;
}

/* Equalize source: the resync source if it is healthy, else the lowest
 * healthy slot (8.1, 8.4, 12). */
static int
eq_source(const struct dnv_mirror *m, uint8_t healthy)
{
	int s = m->resync_source;

	if (s >= 0 && s < DNV_MIRROR_MAX_SLOTS && (healthy & (1u << s))) {
		return s;
	}
	return lowest_slot(healthy);
}

/*
 * DESIGN 8.1 step 4, 8.3, 8.4, 6.3; REQUIREMENTS F2; DESIGN_ISSUES.md 14. An
 * equalize may clear a region's unverified/failmark bit, or take the
 * one-healthy-leg shortcut, only when a restart would agree with it: a restart
 * takes the lowest healthy slot of the newest superblock as its source (7.2
 * step 6) and equalizes every region again, so the region must already be equal
 * on that leg. Clearing the bit releases the parked reads, which then see the
 * equalized version.
 *
 *  - Every exclusion or removal seen in the leg-set word must be durable.
 *    The decided generation is raised whenever a leg leaves the healthy set
 *    (dnv_owner_fail_leg, remove_begin), so durable_gen >= LS_GEN means the
 *    durable superblock names healthy the legs this equalize makes equal.
 *  - While a resync runs, the source the equalize uses (eq_source over
 *    healthy) must be the recorded one (sbw.durable.resync_source) or the
 *    lowest healthy slot of the durable superblock.
 *
 * Otherwise the caller waits and asks again (DNV_FILL_WAIT_MS); the pending
 * superblock is written by owner.c, or the mirror freezes. Owner thread.
 */
static bool
eq_restart_agrees(const struct dnv_mirror *m, uint8_t healthy)
{
	uint64_t ls = legset_load(m);
	int src;

	if (__atomic_load_n(&m->durable_gen, __ATOMIC_ACQUIRE) < DNV_LS_GEN(ls)) {
		return false;
	}
	if (!m->resync_active) {
		return true;
	}
	src = eq_source(m, healthy);
	if (src < 0) {
		return true;	/* no leg to equalize from: nothing is kept */
	}
	return m->sbw.durable.resync_source == (uint8_t)src ||
	       lowest_slot(dnv_sb_healthy_mask(&m->sbw.durable)) == src;
}

/* Copy source: a healthy leg, preferably one the owner thread has a channel
 * for (5.9). */
static int
copy_source(const struct dnv_mirror *m, uint8_t healthy)
{
	int s;

	if (m->owner_ch != NULL) {
		for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
			if ((healthy & (1u << s)) && m->owner_ch->legs[s].ch != NULL) {
				return s;
			}
		}
	}
	return lowest_slot(healthy);
}

static void
rop_piece_begin(struct dnv_loop *l)
{
	struct dnv_mirror *m = l->m;
	struct dnv_rop *r = &l->rop;
	uint8_t healthy, mask = 0;
	int abort;

	abort = rop_abort_reason(l);
	if (abort != ROP_OK) {
		r->abort = abort;
		STEP(l, LS_REGION_DONE);
		return;
	}
	if (r->off >= m->region_blocks) {
		STEP(l, LS_REGION_DONE);
		return;
	}
	r->nblocks = spdk_min(piece_blocks(m), m->region_blocks - r->off);
	r->phase = PH_READ;
	/* The healthy legs from the current leg-set word. */
	healthy = (uint8_t)(healthy_mask(m) & ~r->bad);

	/*
	 * No piece of an equalize (and not the one-healthy-leg shortcut below)
	 * while a leg's exclusion or removal, or a source change, is not yet
	 * durable (see eq_restart_agrees). Wait with the barrier held: the
	 * region cannot change meanwhile. A stop does not wait: the region
	 * keeps its bits.
	 */
	if (r->kind == ROP_EQUALIZE && !eq_restart_agrees(m, healthy)) {
		if (loop_must_quit(l)) {
			r->abort = ROP_ABORT_STOP;
			STEP(l, LS_REGION_DONE);
			return;
		}
		loop_timer(l, dnv_ms_to_ticks(DNV_FILL_WAIT_MS), LS_PIECE);
		return;
	}

	switch (r->kind) {
	case ROP_EQUALIZE:
	case ROP_SCRUB:
		if (__builtin_popcount(healthy) <= 1) {
			/* One copy left: nothing to compare with; the region is equal
			 * on the healthy legs by definition, no IO needed. */
			r->off = m->region_blocks;
			STEP(l, LS_REGION_DONE);
			return;
		}
		r->src = eq_source(m, healthy);
		mask = healthy;
		break;
	case ROP_COPY:
	case ROP_COMPARE:
		r->src = copy_source(m, (uint8_t)(healthy & ~(1u << r->target)));
		if (r->src < 0) {
			r->abort = ROP_ABORT_NOSRC;
			STEP(l, LS_REGION_DONE);
			return;
		}
		mask = (uint8_t)(1u << r->src);
		if (r->kind == ROP_COMPARE) {
			mask |= (uint8_t)(1u << r->target);
		}
		break;
	default:
		assert(false);
		return;
	}
	if (!loop_bufs(l, mask)) {
		if (fs_quit(l->fs)) {
			/* Do not hold a stop up on memory: the region keeps its bits
			 * (todo / unverified) and is redone later. */
			r->abort = ROP_ABORT_STOP;
			STEP(l, LS_REGION_DONE);
			return;
		}
		loop_timer(l, dnv_ms_to_ticks(DNV_FILL_NOMEM_MS), LS_PIECE);
		return;
	}
	loop_submit_mask(l, mask, DNV_LEGIO_READ, -1);
}

/*
 * IO on a healthy leg failed during a loop: fail that leg (9.1); its missed
 * map gets the region (DESIGN 12: "marks the region in its missed map").
 * The slot is left out for the rest of this region in any case; a slot that
 * stays healthy (the last healthy leg is never failed) is simply not used.
 */
static void
rop_fail_healthy(struct dnv_loop *l, uint8_t mask)
{
	struct dnv_mirror *m = l->m;
	struct dnv_rop *r = &l->rop;
	uint8_t s, bit;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		bit = (uint8_t)(1u << s);
		if (!(mask & bit)) {
			continue;
		}
		r->bad |= bit;
		if (!(healthy_mask(m) & bit)) {
			continue;	/* already failed by someone else */
		}
		SPDK_WARNLOG("mirror %s: %s %s of slot %u failed in region %" PRIu64
			     " (sct %d sc %d%s): failing the leg\n", m->name, rop_kind_str(r->kind),
			     r->phase == PH_READ ? "read" : "write", s, r->region, r->sct[s], r->sc[s],
			     (r->nochan & bit) ? ", no channel" : "");
		dnv_owner_fail_leg(m, s, (r->nochan & bit) ? DNV_FAIL_NO_CHANNEL : DNV_FAIL_FILL_IO,
				   r->sct[s], r->sc[s], r->region, NULL);
		/* DESIGN 8.4 (owner.c normally does this; it is idempotent). */
		if (m->resync_active && m->resync_source == (int)s && !(healthy_mask(m) & bit)) {
			dnv_resync_source_lost(m, s);
		}
	}
}

static void fill_leg_down(struct dnv_fill_state *fs, uint8_t slot, enum dnv_fail_reason reason,
			  int sct, int sc, bool record);

/* IO on the filling leg failed: the fill stops (9.3: "If the leg becomes
 * unreachable, the fill stops"); the region stays in its todo. */
static void
rop_target_failed(struct dnv_loop *l)
{
	struct dnv_mirror *m = l->m;
	struct dnv_rop *r = &l->rop;
	uint8_t t = r->target;
	bool nochan = (r->nochan & (1u << t)) != 0;

	r->abort = ROP_ABORT_TARGET;
	if (!l->failed) {
		SPDK_ERRLOG("mirror %s: %s of slot %u failed in region %" PRIu64
			    " (sct %d sc %d%s): stopping its fill\n", m->name,
			    r->phase == PH_READ ? "read" : "write", t, r->region, r->sct[t], r->sc[t],
			    nochan ? ", no channel" : "");
		fill_leg_down(l->fs, t, nochan ? DNV_FAIL_NO_CHANNEL : DNV_FAIL_FILL_IO,
			      r->sct[t], r->sc[t], true);
	}
	STEP(l, LS_REGION_DONE);
}

static void
rop_next_piece(struct dnv_loop *l)
{
	l->rop.off += l->rop.nblocks;
	STEP(l, LS_PIECE);
}

static void
rop_piece_done(struct dnv_loop *l)
{
	struct dnv_mirror *m = l->m;
	struct dnv_rop *r = &l->rop;
	size_t len = (size_t)(r->nblocks * m->block_size);
	uint8_t s, bit, healthy, diff, ok;
	int ref, abort;

	abort = rop_abort_reason(l);
	if (abort != ROP_OK) {
		/* Frozen: the results do not matter and no leg is failed for them. */
		r->abort = abort;
		STEP(l, LS_REGION_DONE);
		return;
	}

	switch (r->kind) {
	case ROP_EQUALIZE:
		if (r->phase == PH_READ) {
			if (r->fail != 0) {
				/* DESIGN 8.1 with a read error: fail the leg (if it was
				 * the source, a new source is picked and recorded, 8.4)
				 * and redo this piece with the remaining legs. Earlier
				 * pieces are already equal on every remaining leg. */
				rop_fail_healthy(l, r->fail);
				STEP(l, LS_PIECE);
				return;
			}
			/* DESIGN 8.1 step 3: compare with the source; write only the
			 * legs that differ, only this piece. */
			healthy = healthy_mask(m);
			diff = 0;
			for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
				bit = (uint8_t)(1u << s);
				if ((int)s == r->src || !(r->issued & bit) || !(healthy & bit)) {
					continue;
				}
				if (memcmp(l->buf[s], l->buf[r->src], len) != 0) {
					diff |= bit;
				}
			}
			if (diff == 0) {
				rop_next_piece(l);
				return;
			}
			SPDK_DEBUGLOG(dnv_mirror, "mirror %s: region %" PRIu64 " differs at block %" PRIu64
				      " (legs 0x%x vs source %d)\n", m->name, r->region, r->off, diff, r->src);
			r->phase = PH_WRITE;
			cnt_add(&m->cnt.equalize_writes, (uint64_t)__builtin_popcount(diff));
			loop_submit_mask(l, diff, DNV_LEGIO_WRITE, r->src);
			return;
		}
		/* A write error on a healthy leg fails it (its missed map gets R). */
		if (r->fail != 0) {
			rop_fail_healthy(l, r->fail);
		}
		rop_next_piece(l);
		return;

	case ROP_SCRUB:
		/* DESIGN 12: a read error fails that leg and marks its missed map. */
		if (r->fail != 0) {
			rop_fail_healthy(l, r->fail);
		}
		ok = r->ok;
		ref = (r->src >= 0 && (ok & (1u << r->src))) ? r->src : lowest_slot(ok);
		if (ref >= 0) {
			for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
				if ((int)s != ref && (ok & (1u << s)) &&
				    memcmp(l->buf[s], l->buf[ref], len) != 0) {
					r->mismatch = true;
				}
			}
		}
		rop_next_piece(l);
		return;

	case ROP_COPY:
		if (r->phase == PH_READ) {
			if (r->fail & (1u << r->src)) {
				/* Failed read on the healthy source: fail it and go on
				 * from another healthy leg. */
				rop_fail_healthy(l, (uint8_t)(1u << r->src));
				STEP(l, LS_PIECE);
				return;
			}
			r->phase = PH_WRITE;
			loop_submit_mask(l, (uint8_t)(1u << r->target), DNV_LEGIO_WRITE, r->src);
			return;
		}
		if (r->fail & (1u << r->target)) {
			rop_target_failed(l);
			return;
		}
		rop_next_piece(l);
		return;

	case ROP_COMPARE:
		if (r->phase == PH_READ) {
			if (r->fail & (1u << r->target)) {
				rop_target_failed(l);
				return;
			}
			if (r->fail & (1u << r->src)) {
				rop_fail_healthy(l, (uint8_t)(1u << r->src));
				STEP(l, LS_PIECE);
				return;
			}
			if (memcmp(l->buf[r->src], l->buf[r->target], len) != 0) {
				r->phase = PH_WRITE;
				loop_submit_mask(l, (uint8_t)(1u << r->target), DNV_LEGIO_WRITE, r->src);
				return;
			}
			rop_next_piece(l);
			return;
		}
		if (r->fail & (1u << r->target)) {
			rop_target_failed(l);
			return;
		}
		rop_next_piece(l);
		return;

	default:
		assert(false);
		return;
	}
}

/*
 * The region is equal on every healthy leg. Under the equalize barrier:
 *  - set R in the todo of every leg that is not healthy and has one: filling
 *    legs (DESIGN_ISSUES.md 1(a): a copy made before the region became equal
 *    may hold another version) and also out/failing legs with a missed map
 *    (a leg excluded while R was unverified may hold a version that the
 *    equalize did not keep; its catch-up must copy R);
 *  - then clear R in the unverified and failmark maps (8.1 step 4, 14 rule 5).
 */
static void
equalize_finish(struct dnv_loop *l)
{
	struct dnv_mirror *m = l->m;
	uint64_t r = l->rop.region;
	uint8_t healthy = healthy_mask(m);
	int s;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		struct dnv_mirror_leg *leg = &m->legs[s];
		struct dnv_bitmap *todo;

#ifdef DNV_MUTANT_EQUALIZE_NO_TODO
		/* MUTANT EQUALIZE_NO_TODO (breaks DESIGN_ISSUES.md 1(a) and 13): no
		 * leg's todo is marked when a region is equalized. */
		continue;
#endif
		if (healthy & (1u << s)) {
			continue;
		}
		if (leg->state != DNV_LEG_FILLING && leg->state != DNV_LEG_OUT &&
		    leg->state != DNV_LEG_FAILING) {
			continue;
		}
		todo = __atomic_load_n(&leg->todo, __ATOMIC_ACQUIRE);
		if (todo != NULL) {
			dnv_bitmap_set_atomic(todo, r);
		}
	}
	if (m->unverified != NULL) {
		dnv_bitmap_clear_atomic(m->unverified, r);
	}
	if (m->failmark != NULL) {
		dnv_bitmap_clear_atomic(m->failmark, r);
	}
	cnt_add(&m->cnt.equalized_regions, 1);
	SPDK_DEBUGLOG(dnv_mirror, "mirror %s: region %" PRIu64 " equalized\n", m->name, r);
}

static void resync_region_done(struct dnv_loop *l);
static void fill_region_done(struct dnv_loop *l);
static void scrub_region_done(struct dnv_loop *l);

static void
region_done(struct dnv_loop *l)
{
	struct dnv_rop *r = &l->rop;

	if (r->kind == ROP_EQUALIZE && r->abort == ROP_OK) {
		/*
		 * A leg may have been excluded (or removed, or the source
		 * changed) while the region was being equalized. Clear its bits
		 * only once a restart would agree (eq_restart_agrees); until
		 * then keep the barrier, so the region stays as it is, and
		 * check again. The region is equal on every leg still healthy
		 * (none joins: the barrier blocks a promotion), so the equalize
		 * need not be redone.
		 */
		if (!eq_restart_agrees(l->m, (uint8_t)(healthy_mask(l->m) & ~r->bad))) {
			if (dnv_writes_forbidden(l->m)) {
				r->abort = ROP_ABORT_FORBIDDEN;
			} else if (loop_must_quit(l)) {
				r->abort = ROP_ABORT_STOP;
			} else {
				loop_timer(l, dnv_ms_to_ticks(DNV_FILL_WAIT_MS), LS_REGION_DONE);
				return;
			}
		} else {
			equalize_finish(l);
		}
	}
	switch (l->kind) {
	case DNV_LK_RESYNC:
		resync_region_done(l);
		break;
	case DNV_LK_FILL:
		fill_region_done(l);
		break;
	case DNV_LK_SCRUB:
		scrub_region_done(l);
		break;
	default:
		assert(false);
	}
}

/* ------------------------------------------------------------------ */
/* Resync engine and on-demand equalize requests (DESIGN 8)            */
/* ------------------------------------------------------------------ */

/* Owner: take the next requested region (address order from a cursor), or
 * DNV_NO_REGION. The request bit is cleared when it is taken, so a read that
 * finds the region unverified afterwards asks again. */
static uint64_t
eq_next_request(struct dnv_fill_state *fs)
{
	uint64_t r;

	if (__atomic_load_n(&fs->eq_count, __ATOMIC_SEQ_CST) <= 0) {
		return DNV_NO_REGION;
	}
	r = dnv_bitmap_find_next(fs->eq_req, fs->eq_cursor);
	if (r >= fs->eq_req->nbits) {
		r = dnv_bitmap_find_next(fs->eq_req, 0);
	}
	if (r >= fs->eq_req->nbits) {
		return DNV_NO_REGION;
	}
	dnv_bitmap_clear_atomic(fs->eq_req, r);
	__atomic_fetch_sub(&fs->eq_count, 1, __ATOMIC_SEQ_CST);
	fs->eq_cursor = r + 1;
	return r;
}

/* Owner: make the engine look at its work (requests jump the queue, 8.2). */
static void
engine_kick(struct dnv_fill_state *fs)
{
	struct dnv_loop *l = &fs->resync;

	if (fs_quit(fs)) {
		return;
	}
	if (!l->active) {
		l->active = true;
		l->state = LS_PICK;
		loop_run(l);
	} else if (l->state == LS_TIMER && l->wait_state == LS_PICK) {
		/* Waiting for the rate: a request is not rate limited. */
		l->state = LS_PICK;
		loop_run(l);
	}
}

static void
eq_kick_msg(void *arg)
{
	struct dnv_mirror *m = arg;
	struct dnv_fill_state *fs = fill_state(m);

	if (fs == NULL) {
		return;
	}
	fs_enter(fs);
	__atomic_store_n(&fs->eq_kick, 0, __ATOMIC_SEQ_CST);
	engine_kick(fs);
	fs_leave(fs);
}

/* Owner: the source must be healthy and recorded (R6, 8.4). */
static void
resync_check_source(struct dnv_fill_state *fs)
{
	struct dnv_mirror *m = fs->m;
	uint8_t healthy = healthy_mask(m);
	int s = m->resync_source;

	if (s < 0 || s >= DNV_MIRROR_MAX_SLOTS || !(healthy & (1u << s))) {
		s = lowest_slot(healthy);
		m->resync_source = s;
	}
	/* Record it if the durable superblock names another source. Only once
	 * the writer is set up (dnv_sbw_init sets last_gen >= 1). */
	if (s >= 0 && m->sbw.last_gen != 0 && m->sbw.durable.resync_source != (uint8_t)s &&
	    !dnv_writes_forbidden(m)) {
		dnv_sbw_request(m, NULL, NULL);
	}
}

static void
resync_pick(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_mirror *m = l->m;
	uint64_t r, wait = 0;

	if (fs_quit(fs)) {
		STEP(l, LS_FINISH);
		return;
	}
	/* DESIGN 8.2/8.3: reads that wait on a region jump the queue, without
	 * the rate limit. */
	for (;;) {
		r = eq_next_request(fs);
		if (r == DNV_NO_REGION) {
			break;
		}
		if (r < m->region_count && region_unverified(m, r)) {
			l->region = r;
			l->want = DNV_BARRIER_EQUALIZE;
			STEP(l, LS_RAISE);
			return;
		}
	}
	if (!m->resync_active || fs_loops_stop(fs)) {
		/* Nothing to do: the engine goes idle until the next request. */
		STEP(l, LS_FINISH);
		return;
	}
	/* DESIGN 8.2: address order from the current position, wrapping, until
	 * neither map has a bit left. */
	r = next_unverified(m, l->pos);
	if (r >= m->region_count && l->pos != 0) {
		l->pos = 0;
		r = next_unverified(m, 0);
	}
	if (r >= m->region_count) {
		/* DESIGN 8.5. The superblock's source field becomes 255 with the
		 * next superblock written for any reason (DESIGN_ISSUES.md 10). */
		m->resync_active = false;
		m->resync_source = -1;
		m->resync_pos = 0;
		l->pos = 0;
		SPDK_NOTICELOG("mirror %s: resync done\n", m->name);
		STEP(l, LS_PICK);
		return;
	}
	if (!rate_take(&fs->mrate, m->rate_mib_s, region_bytes(m), &wait)) {
		loop_timer(l, wait, LS_PICK);
		return;
	}
	l->region = r;
	l->pos = r + 1;
	m->resync_pos = r;
	l->want = DNV_BARRIER_EQUALIZE;
	STEP(l, LS_RAISE);
}

static void
resync_region(struct dnv_loop *l)
{
	if (fs_quit(l->fs)) {
		barrier_drop(l);
		STEP(l, LS_FINISH);
		return;
	}
	if (!region_unverified(l->m, l->region)) {
		/* Equalized meanwhile (by a fill), or narrowed by the data bitmap. */
		barrier_drop(l);
		STEP(l, LS_PICK);
		return;
	}
	rop_init(l, ROP_EQUALIZE);
}

static void
resync_region_done(struct dnv_loop *l)
{
	barrier_drop(l);
	STEP(l, LS_PICK);
}

/* ------------------------------------------------------------------ */
/* Fills (DESIGN 9.2 - 9.4), promotion (9.3), replace rollback (9.6)   */
/* ------------------------------------------------------------------ */

/*
 * A filling leg went down (unreachable, failed by the agent, or the replace
 * deadline passed). Outside a promotion: drop its filling bit at once (it
 * was never healthy, so no superblock is needed), state OUT, the loop stops
 * at its next step. During the add superblock write: only make sure the next
 * superblock does not name it healthy; the request's result decides.
 */
static void
fill_leg_down(struct dnv_fill_state *fs, uint8_t slot, enum dnv_fail_reason reason, int sct, int sc,
	      bool record)
{
	struct dnv_mirror *m = fs->m;
	struct dnv_loop *l = &fs->fill[slot];
	struct dnv_mirror_leg *leg = &m->legs[slot];

	if (leg->state != DNV_LEG_FILLING) {
		return;
	}
	if (record) {
		record_failure(leg, reason, sct, sc);
	}
	if (!l->active) {
		/* A fill stopped by dnv_fill_stop_all: just take the leg out. Its
		 * todo_known says whether the todo is a real missed map. */
		drop_filling_bit(m, slot);
		leg->state = DNV_LEG_OUT;
		leg->fill_mode = DNV_FILL_NONE;
		return;
	}
	if (l->failed) {
		return;
	}
	l->failed = true;
	l->fail_reason = record ? reason : DNV_FAIL_FILL_IO;
	l->fail_sct = sct;
	l->fail_sc = sc;
	if (l->ticket != NULL || l->state == LS_F_PROMOTE_RESULT) {
		leg->promoting = false;
		return;
	}
	drop_filling_bit(m, slot);
	leg->state = DNV_LEG_OUT;
	loop_wake(l);
}

static uint64_t
fill_new_token(struct dnv_fill_state *fs)
{
	uint64_t t;

	do {
		t = ++fs->token_seq;
	} while (t == 0);
	return t;
}

static void
fill_epoch_cb(struct dnv_mirror *m, void *arg)
{
	struct dnv_loop *l = arg;
	struct dnv_fill_state *fs = l->fs;

	fs_enter(fs);
	assert(fs->npending > 0);
	fs->npending--;
	l->state = LS_F_EPOCH_DONE;
	loop_run(l);
	fs_leave(fs);
}

/* DESIGN 9.2 step 2 done: every write issued before the filling bit either
 * reached the leg or marked its todo. */
static void
fill_epoch_done(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_mirror *m = l->m;
	int q;

	q = loop_quit_state(l);
	if (q >= 0) {
		STEP(l, q);
		return;
	}
	if (l->mode == DNV_FILL_CATCHUP || l->bitmap_applied) {
		STEP(l, LS_PICK);
		return;
	}
	/* DESIGN 9.2 step 3: ask for the data bitmap now, after the drain. A new
	 * token makes older answers stale; one answer serves every waiting fill
	 * (it was taken after all their drains). */
	m->data_token = fill_new_token(fs);
	m->data_wanted = true;
	l->state = LS_F_WAIT_BITMAP;
	SPDK_NOTICELOG("mirror %s: slot %u (%s) waits for the data bitmap, token %" PRIu64 "\n",
		       m->name, l->slot, fill_mode_str(l->mode), m->data_token);
}

static void
fill_pick(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_mirror *m = l->m;
	struct dnv_mirror_leg *leg = &m->legs[l->slot];
	uint64_t r, wait = 0;
	int q;

	q = loop_quit_state(l);
	if (q >= 0) {
		STEP(l, q);
		return;
	}
	assert(leg->todo != NULL);
	r = dnv_bitmap_find_next(leg->todo, l->pos);
	if (r >= m->region_count) {
		if (l->pos != 0) {
			/* Next pass: writes that failed on the leg set regions again (9.3). */
			l->pos = 0;
			leg->fill_total = leg->fill_done + dnv_bitmap_count(leg->todo);
			STEP(l, LS_PICK);
			return;
		}
		STEP(l, LS_F_PROMOTE);
		return;
	}
	if (!rate_take(&fs->mrate, m->rate_mib_s, region_bytes(m), &wait)) {
		loop_timer(l, wait, LS_PICK);
		return;
	}
	l->region = r;
	l->pos = r + 1;
	leg->fill_pos = r;
	/* DESIGN_ISSUES.md 1(b): an unverified region is equalized first, under
	 * the equalize barrier, which also covers the copy. */
	l->want = region_unverified(m, r) ? DNV_BARRIER_EQUALIZE : DNV_BARRIER_COPY;
	STEP(l, LS_RAISE);
}

static void
fill_region(struct dnv_loop *l)
{
	struct dnv_mirror *m = l->m;
	struct dnv_mirror_leg *leg = &m->legs[l->slot];
	int q;

	q = loop_quit_state(l);
	if (q >= 0) {
		barrier_drop(l);
		STEP(l, q);
		return;
	}
	if (!dnv_bitmap_test(leg->todo, l->region)) {
		barrier_drop(l);
		STEP(l, LS_PICK);
		return;
	}
	if (region_unverified(m, l->region)) {
		if (l->btype != DNV_BARRIER_EQUALIZE) {
			/* Upgrade COPY -> EQUALIZE: lowered and raised in one step on
			 * the owner thread, so no other loop can take the bucket in
			 * between; then drain reads as well (DESIGN_ISSUES.md 1(b)). */
			dnv_barrier_lower(m, l->bucket);
			if (!dnv_barrier_try_raise(m, l->bucket, DNV_BARRIER_EQUALIZE)) {
				l->bucket = DNV_NO_BUCKET;
				l->btype = DNV_BARRIER_NONE;
				l->want = DNV_BARRIER_EQUALIZE;
				loop_timer(l, dnv_ms_to_ticks(DNV_FILL_RETRY_MS), LS_RAISE);
				return;
			}
			l->btype = DNV_BARRIER_EQUALIZE;
			loop_wait_drained(l);
			return;
		}
		rop_init(l, ROP_EQUALIZE);
		return;
	}
	rop_init(l, l->mode == DNV_FILL_COMPARE ? ROP_COMPARE : ROP_COPY);
}

static void
fill_region_done(struct dnv_loop *l)
{
	struct dnv_mirror *m = l->m;
	struct dnv_mirror_leg *leg = &m->legs[l->slot];
	struct dnv_rop *r = &l->rop;
	int q;

	if (r->abort != ROP_OK) {
		barrier_drop(l);
		if (r->abort == ROP_ABORT_NOSRC && !l->failed) {
			/* The last healthy leg cannot read this region: the fill cannot
			 * finish. Stop it; the agent may try again later. DESIGN 9.3,
			 * 13: the status says which leg, from which source and where
			 * (fill_stop), before the leg goes down. */
			struct dnv_fill_stop *fsp = &m->fill_stop;

			fsp->set = true;
			snprintf(fsp->target, sizeof(fsp->target), "%s",
				 leg->bdev_name != NULL ? leg->bdev_name : "");
			fsp->source_slot = lowest_slot((uint8_t)(r->bad & healthy_mask(m)));
			fsp->region = l->region;
			fsp->wall_ms = fill_wall_ms();
			fsp->count++;
			SPDK_ERRLOG("mirror %s: no healthy leg could be read for region %" PRIu64
				    " (source slot %d): stopping the fill of slot %u (%s), stop %" PRIu64
				    "\n", m->name, l->region, fsp->source_slot, l->slot, fsp->target,
				    fsp->count);
			fill_leg_down(l->fs, l->slot, DNV_FAIL_FILL_IO, 0, 0, true);
		}
		q = loop_quit_state(l);
		STEP(l, q >= 0 ? q : LS_PICK);
		return;
	}
	if (r->kind == ROP_EQUALIZE) {
		/* The region is equal now (and set in this leg's todo): copy or
		 * compare it, still under the same barrier. */
		rop_init(l, l->mode == DNV_FILL_COMPARE ? ROP_COMPARE : ROP_COPY);
		return;
	}
	/* DESIGN 9.3 step 3: clear R in the todo bitmap, then lower the barrier. */
	dnv_bitmap_clear_atomic(leg->todo, l->region);
	if (r->kind == ROP_COMPARE) {
		cnt_add(&m->cnt.compared_regions, 1);
	} else {
		cnt_add(&m->cnt.copied_regions, 1);
	}
	leg->fill_done++;
	barrier_drop(l);
	STEP(l, LS_PICK);
}

/* --- promotion (DESIGN 9.3) --- */

static void
fill_promote(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	int q;

	q = loop_quit_state(l);
	if (q >= 0) {
		STEP(l, q);
		return;
	}
	/* One promotion at a time: two promotions raising buckets in turn could
	 * each hold what the other needs. */
	if (fs->promoter >= 0 && fs->promoter != (int)l->slot) {
		loop_timer(l, dnv_ms_to_ticks(DNV_FILL_RETRY_MS), LS_F_PROMOTE);
		return;
	}
	fs->promoter = l->slot;
	l->promo_next = 0;
	l->promo_drain = 0;
	STEP(l, LS_F_PROMOTE_RAISE);
}

/* Promotion step 1: a copy barrier on every bucket, one by one, retrying the
 * taken ones; the other loops hold one barrier each for a bounded time. */
static void
fill_promote_raise(struct dnv_loop *l)
{
	struct dnv_mirror *m = l->m;
	int q;

	q = loop_quit_state(l);
	if (q >= 0) {
		promo_lower_all(l);
		STEP(l, q);
		return;
	}
	while (l->promo_next < m->nbuckets) {
		if (!dnv_barrier_try_raise(m, l->promo_next, DNV_BARRIER_COPY)) {
			loop_timer(l, dnv_ms_to_ticks(DNV_FILL_RETRY_MS), LS_F_PROMOTE_RAISE);
			return;
		}
		l->promo_next++;
	}
	STEP(l, LS_F_PROMOTE_DRAIN);
}

/* ... and wait until every count is zero, so no write is in flight. A
 * drained bucket stays drained (new writes park), so the scan only moves on. */
static void
fill_promote_drain(struct dnv_loop *l)
{
	struct dnv_mirror *m = l->m;
	int q;

	q = loop_quit_state(l);
	if (q >= 0) {
		promo_lower_all(l);
		STEP(l, q);
		return;
	}
	while (l->promo_drain < m->nbuckets && dnv_barrier_drained(m, l->promo_drain)) {
		l->promo_drain++;
	}
	if (l->promo_drain < m->nbuckets) {
		loop_timer(l, 0, LS_F_PROMOTE_DRAIN);
		return;
	}
	STEP(l, LS_F_PROMOTE_CHECK);
}

static struct dnv_fill_ticket *
ticket_new(struct dnv_fill_state *fs, int kind, uint8_t slot, struct dnv_api_op *op)
{
	struct dnv_fill_ticket *t = calloc(1, sizeof(*t));

	if (t == NULL) {
		return NULL;
	}
	t->m = fs->m;
	t->fs = fs;
	t->kind = kind;
	t->slot = slot;
	t->op = op;
	TAILQ_INSERT_TAIL(&fs->tickets, t, link);
	return t;
}

static void
fill_promote_check(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_mirror *m = l->m;
	struct dnv_mirror_leg *leg = &m->legs[l->slot];
	struct dnv_fill_ticket *t;
	int q;

	q = loop_quit_state(l);
	if (q >= 0) {
		promo_lower_all(l);
		STEP(l, q);
		return;
	}
	/* Promotion step 2: still empty? (no write is in flight now) */
	if (!dnv_bitmap_empty(leg->todo)) {
		promo_lower_all(l);
		l->pos = 0;
		leg->fill_total = leg->fill_done + dnv_bitmap_count(leg->todo);
		STEP(l, LS_PICK);
		return;
	}
	t = ticket_new(fs, TK_PROMOTE, l->slot, NULL);
	if (t == NULL) {
		promo_lower_all(l);
		loop_timer(l, dnv_ms_to_ticks(DNV_FILL_NOMEM_MS), LS_F_PROMOTE);
		return;
	}
	/* Promotion step 3: the add superblock names the leg healthy (6.3). */
	leg->promoting = true;
	l->ticket = t;
	l->state = LS_WAIT;
	SPDK_NOTICELOG("mirror %s: slot %u is complete; writing its add superblock\n",
		       m->name, l->slot);
	dnv_sbw_request(m, ticket_cb, t);
}

/* Promotion step 4: the add superblock is durable. */
static void
fill_promote_success(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_mirror *m = l->m;
	uint8_t slot = l->slot, bit = (uint8_t)(1u << slot);
	struct dnv_mirror_leg *leg = &m->legs[slot];
	struct dnv_bitmap *todo = leg->todo;
	bool failed = l->failed;
	uint64_t ls;

	leg->promoting = false;
	/* No write holds the todo pointer: every bucket is barred and drained,
	 * and a write reads leg->todo only after the leg-set word. Unpublish it
	 * before the leg is published healthy, then free it. */
	__atomic_store_n(&leg->todo, NULL, __ATOMIC_RELEASE);
	leg->state = DNV_LEG_HEALTHY;
	ls = legset_load(m);
	dnv_owner_publish_legset(m, (uint8_t)(DNV_LS_HEALTHY(ls) | bit),
				 (uint8_t)(DNV_LS_FILLING(ls) & ~bit));
	dnv_bitmap_free(todo);
	leg->todo_known = false;
	/* Its saved map is used up: a later missed map is this instance's
	 * own. */
	leg->map_bound.set = false;
	leg->fill_mode = DNV_FILL_NONE;
	leg->fill_pos = 0;
	fs->has_saved_pos[slot] = false;
	SPDK_NOTICELOG("mirror %s: slot %u is healthy\n", m->name, slot);
	if (failed) {
		/* It went down while the superblock that names it healthy was
		 * written; that superblock is durable, so fail it the normal way
		 * (the exclusion is decided before the barriers come down). */
		SPDK_WARNLOG("mirror %s: slot %u went down during its promotion: failing it\n",
			     m->name, slot);
		dnv_owner_fail_leg(m, slot, l->fail_reason != DNV_FAIL_NONE ? l->fail_reason :
				   DNV_FAIL_FILL_IO, l->fail_sct, l->fail_sc, DNV_NO_REGION, NULL);
	}
	promo_lower_all(l);
	l->failed = false;
	if (is_replace_y(l)) {
		if (!failed && leg->state == DNV_LEG_HEALTHY) {
			replace_remove_old(fs);
		} else {
			/*
			 * DESIGN 9.6: Y went down before step 2, so Y is
			 * dropped and X stays. Y is a member now (its add
			 * superblock is durable): the rollback waits until its
			 * exclusion is durable, then removes it
			 * (fill_rb_begin), and the remove's result ends the
			 * replace.
			 */
			SPDK_ERRLOG("mirror %s: replace: new leg in slot %u went down during its "
				    "promotion; dropping it\n", m->name, slot);
			STEP(l, LS_F_RB_BEGIN);
			return;
		}
	}
	STEP(l, LS_FINISH);
}

/* The add superblock was not written with the leg healthy (-EIO: the leg
 * failed its write, owner.c retried without it; -ECANCELED: frozen). */
static void
fill_promote_failed(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_mirror *m = l->m;
	uint8_t slot = l->slot;
	struct dnv_mirror_leg *leg = &m->legs[slot];
	struct dnv_fill_ticket *t;

	leg->promoting = false;
	if (leg->state == DNV_LEG_FILLING) {
		drop_filling_bit(m, slot);
		leg->state = DNV_LEG_OUT;
	}
	/* It holds every region but those marked since: a known missed map. */
	leg->todo_known = true;
	leg->fill_mode = DNV_FILL_NONE;
	l->failed = true;
	SPDK_ERRLOG("mirror %s: the add superblock of slot %u failed (%s): the leg is out\n",
		    m->name, slot, spdk_strerror(-l->promo_rc));
	if (l->promo_rc == -ECANCELED || dnv_writes_forbidden(m)) {
		promo_lower_all(l);
		STEP(l, LS_F_FAILED);
		return;
	}
	/*
	 * The failed attempt may have landed on the old healthy legs, naming
	 * this leg healthy (6.5). Keep every write parked until a superblock
	 * written after the leg went out is durable, so that no write is
	 * acknowledged without it while the newest superblock calls it healthy.
	 */
	t = ticket_new(fs, TK_UNDO, slot, NULL);
	if (t == NULL) {
		loop_timer(l, dnv_ms_to_ticks(DNV_FILL_NOMEM_MS), LS_F_PROMOTE_RESULT);
		return;
	}
	l->ticket = t;
	l->state = LS_WAIT;
	dnv_sbw_request(m, ticket_cb, t);
}

static void
fill_promote_result(struct dnv_loop *l)
{
	if (l->promo_rc == 0) {
		fill_promote_success(l);
	} else {
		fill_promote_failed(l);
	}
}

/* --- failure and rollback --- */

static void
fill_failed(struct dnv_loop *l)
{
	struct dnv_mirror *m = l->m;
	struct dnv_mirror_leg *leg = &m->legs[l->slot];

	barrier_drop(l);
	promo_lower_all(l);
	if (leg->state == DNV_LEG_FILLING) {
		drop_filling_bit(m, l->slot);
		leg->state = DNV_LEG_OUT;
	}
	/* The todo is a real missed map for a catch-up, or once the data bitmap
	 * is in it; before that it is not (unknown history, a full compare
	 * next time). It stays allocated either way (todo_known says which). */
	if (leg->state == DNV_LEG_OUT) {
		leg->todo_known = l->mode == DNV_FILL_CATCHUP || l->bitmap_applied;
	}
	leg->fill_mode = DNV_FILL_NONE;
	if (is_replace_y(l)) {
		SPDK_ERRLOG("mirror %s: replace: new leg in slot %u failed; dropping it\n",
			    m->name, l->slot);
		STEP(l, LS_F_RB_BEGIN);
		return;
	}
	SPDK_ERRLOG("mirror %s: fill of slot %u stopped; the leg is out (%s missed map)\n", m->name,
		    l->slot, leg->todo_known ? "known" : "unknown");
	STEP(l, LS_FINISH);
}

static void
rb_drained_cb(struct dnv_mirror *m, void *arg)
{
	struct dnv_loop *l = arg;
	struct dnv_fill_state *fs = l->fs;

	fs_enter(fs);
	assert(fs->npending > 0);
	fs->npending--;
	l->state = LS_F_RB_DRAINED;
	loop_run(l);
	fs_leave(fs);
}

static void
rb_detached_cb(struct dnv_mirror *m, uint8_t slot, void *arg)
{
	struct dnv_loop *l = arg;
	struct dnv_fill_state *fs = l->fs;

	fs_enter(fs);
	assert(fs->npending > 0);
	fs->npending--;
	l->state = LS_F_RB_DETACHED;
	loop_run(l);
	fs_leave(fs);
}

/* DESIGN 9.6 rollback: drop the new leg Y (its slot becomes empty), X stays. */
static void
fill_rb_begin(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_mirror *m = l->m;
	uint8_t slot = l->slot;
	struct dnv_mirror_leg *leg = &m->legs[slot];
	char err[192];
	int rc;

	switch (leg->state) {
	case DNV_LEG_FAILING:
		if (dnv_writes_forbidden(m)) {
			replace_finish(fs, false, "mirror frozen during the rollback");
			STEP(l, LS_FINISH);
			return;
		}
		/* Wait until its exclusion is durable (owner.c makes it OUT). */
		loop_timer(l, dnv_ms_to_ticks(DNV_FILL_WAIT_MS), LS_F_RB_BEGIN);
		return;
	case DNV_LEG_HEALTHY:
		/* Promoted after all: the replace goes on with step 2. */
		replace_remove_old(fs);
		STEP(l, LS_FINISH);
		return;
	case DNV_LEG_EMPTY:
	case DNV_LEG_REMOVED:
		replace_finish(fs, false, "the new leg is gone; the old leg is kept");
		STEP(l, LS_FINISH);
		return;
	case DNV_LEG_FILLING:
		drop_filling_bit(m, slot);
		leg->state = DNV_LEG_OUT;
		break;
	default:
		break;
	}
	if (leg->in_sb) {
		/* It is a member by now (a superblock named it out): drop it with
		 * a remove superblock (9.5); the slot becomes empty when durable. */
		rc = remove_begin(fs, slot, NULL, RM_ROLLBACK, err, sizeof(err));
		if (rc != 0) {
			SPDK_ERRLOG("mirror %s: replace rollback: %s\n", m->name, err);
			replace_finish(fs, false, "the new leg could not be removed; it is left out");
		}
		STEP(l, LS_FINISH);
		return;
	}
	/* Not a member: its filling bit is gone; wait until no write holds its
	 * todo pointer, then free it, detach and close it, slot empty. */
	l->rb_todo = leg->todo;
	__atomic_store_n(&leg->todo, NULL, __ATOMIC_RELEASE);
	leg->todo_known = false;
	l->state = LS_WAIT;
	fs->npending++;
	dnv_epoch_flip_and_drain(m, rb_drained_cb, l);
}

static void
fill_rb_drained(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_mirror *m = l->m;
	struct dnv_mirror_leg *leg = &m->legs[l->slot];

	dnv_bitmap_free(l->rb_todo);
	l->rb_todo = NULL;
	if (leg->desc == NULL) {
		STEP(l, LS_F_RB_FINAL);
		return;
	}
	if (__atomic_load_n(&leg->ch_detaching, __ATOMIC_SEQ_CST)) {
		/* owner.c is detaching it (REMOVE event): wait for its close. */
		loop_timer(l, dnv_ms_to_ticks(DNV_FILL_WAIT_MS), LS_F_RB_WAIT_CLOSE);
		return;
	}
	l->state = LS_WAIT;
	fs->npending++;
	dnv_ch_detach_leg(m, l->slot, rb_detached_cb, l);
}

static void
fill_rb_final(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_mirror *m = l->m;

	/* Never empty a slot (which an add may then reuse) while a reset of
	 * its old leg is in flight; owner_reset_done clears the flag. */
	if (m->legs[l->slot].resetting) {
		loop_timer(l, dnv_ms_to_ticks(DNV_FILL_WAIT_MS), LS_F_RB_FINAL);
		return;
	}
	slot_reset_empty(m, l->slot);
	fs->slot_busy[l->slot] = false;
	if (l->rb_op != NULL) {
		dnv_api_done(l->rb_op, l->rb_rc, "%s", l->rb_msg);
		l->rb_op = NULL;
	}
	if (is_replace_y(l)) {
		replace_finish(fs, false, "the new leg was dropped; the old leg is kept");
	}
	STEP(l, LS_FINISH);
}

/* Answer every fill waiting for a data bitmap (9.2 step 3). */
static void
fill_answer_bitmap(struct dnv_fill_state *fs, const struct dnv_bitmap *data)
{
	struct dnv_mirror *m = fs->m;
	int s;

	m->data_wanted = false;
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		struct dnv_loop *l = &fs->fill[s];
		struct dnv_mirror_leg *leg = &m->legs[s];

		if (!l->active || l->state != LS_F_WAIT_BITMAP) {
			continue;
		}
		/* 9.3 without a map / 9.4: the todo is the data bitmap (plus the
		 * regions writes marked since the filling bit). */
		dnv_bitmap_or(leg->todo, data);
		l->bitmap_applied = true;
		leg->todo_known = true;
		leg->fill_total = dnv_bitmap_count(leg->todo);
		leg->fill_done = 0;
		l->pos = 0;
		SPDK_NOTICELOG("mirror %s: slot %u: %s of %" PRIu64 " regions\n", m->name, s,
			       fill_mode_str(l->mode), leg->fill_total);
		l->state = LS_PICK;
		loop_run(l);
	}
	fill_update_data_wanted(fs);
}

/* ------------------------------------------------------------------ */
/* Scrub (DESIGN 12)                                                   */
/* ------------------------------------------------------------------ */

static void
scrub_pick(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_mirror *m = l->m;
	uint64_t r, wait = 0, rate;
	int q;

	q = loop_quit_state(l);
	if (q >= 0) {
		STEP(l, q);
		return;
	}
	rate = fs->scrub_has_rate ? fs->scrub_rate_mib_s : m->rate_mib_s;
	if (fs->scrub_repair) {
		if (fs->repair_i >= fs->repair_n) {
			SPDK_NOTICELOG("mirror %s: scrub repair done (%" PRIu64 " regions)\n", m->name,
				       m->scrub_done);
			STEP(l, LS_FINISH);
			return;
		}
		if (!rate_take(&fs->srate, rate, region_bytes(m), &wait)) {
			loop_timer(l, wait, LS_PICK);
			return;
		}
		l->region = fs->repair_list[fs->repair_i++];
		l->want = DNV_BARRIER_EQUALIZE;
		STEP(l, LS_RAISE);
		return;
	}
	/* The regions of the data bitmap, or all regions if there is none. */
	if (m->data_bitmap != NULL && m->data_bitmap->nbits == m->region_count) {
		r = dnv_bitmap_find_next(m->data_bitmap, l->pos);
	} else {
		r = l->pos;
	}
	if (r >= m->region_count) {
		SPDK_NOTICELOG("mirror %s: scrub done: %" PRIu64 " regions, %" PRIu64 " mismatches\n",
			       m->name, m->scrub_done, m->scrub_mismatches);
		STEP(l, LS_FINISH);
		return;
	}
	if (region_unverified(m, r)) {
		/* May differ by definition until the resync reaches it: not a
		 * finding. Counted as done, not compared. */
		l->pos = r + 1;
		m->scrub_done++;
		STEP(l, LS_PICK);
		return;
	}
	if (!rate_take(&fs->srate, rate, region_bytes(m), &wait)) {
		loop_timer(l, wait, LS_PICK);
		return;
	}
	l->region = r;
	l->pos = r + 1;
	l->want = DNV_BARRIER_SCRUB;
	STEP(l, LS_RAISE);
}

static void
scrub_region(struct dnv_loop *l)
{
	int q;

	q = loop_quit_state(l);
	if (q >= 0) {
		barrier_drop(l);
		STEP(l, q);
		return;
	}
	/*
	 * DESIGN 12, 5.2 step 8: check again under the scrub barrier, now
	 * drained. A write that failed on every healthy leg during the drain
	 * set failmark; the region may differ, so it is not a finding (same
	 * rule as scrub_pick). Writes now park, so the mark cannot appear
	 * during the compare. A repair still equalizes it.
	 */
	if (!l->fs->scrub_repair && region_unverified(l->m, l->region)) {
		l->m->scrub_done++;
		barrier_drop(l);
		STEP(l, LS_PICK);
		return;
	}
	/* repair: equalize from the resync source or the lowest healthy slot. */
	rop_init(l, l->fs->scrub_repair ? ROP_EQUALIZE : ROP_SCRUB);
}

static void
scrub_region_done(struct dnv_loop *l)
{
	struct dnv_mirror *m = l->m;
	struct dnv_rop *r = &l->rop;

	if (r->abort == ROP_OK) {
		if (r->kind == ROP_SCRUB && r->mismatch) {
			m->scrub_mismatches++;
			if (m->scrub_nrecorded < DNV_SCRUB_MAX_RECORDED) {
				m->scrub_recorded[m->scrub_nrecorded++] = l->region;
			}
			SPDK_WARNLOG("mirror %s: scrub: region %" PRIu64 " differs across the healthy legs\n",
				     m->name, l->region);
		}
		m->scrub_done++;
	}
	barrier_drop(l);
	STEP(l, LS_PICK);
}

/* ------------------------------------------------------------------ */
/* The state machine                                                   */
/* ------------------------------------------------------------------ */

static void
loop_step(struct dnv_loop *l)
{
	switch (l->state) {
	case LS_IDLE:
	case LS_TIMER:
	case LS_WAIT:
	case LS_F_WAIT_BITMAP:
		return;
	case LS_PICK:
		if (l->kind == DNV_LK_RESYNC) {
			resync_pick(l);
		} else if (l->kind == DNV_LK_FILL) {
			fill_pick(l);
		} else {
			scrub_pick(l);
		}
		return;
	case LS_RAISE:
		loop_raise(l);
		return;
	case LS_REGION:
		if (l->kind == DNV_LK_RESYNC) {
			resync_region(l);
		} else if (l->kind == DNV_LK_FILL) {
			fill_region(l);
		} else {
			scrub_region(l);
		}
		return;
	case LS_PIECE:
		rop_piece_begin(l);
		return;
	case LS_PIECE_DONE:
		rop_piece_done(l);
		return;
	case LS_REGION_DONE:
		region_done(l);
		return;
	case LS_FINISH:
		loop_finish(l);
		return;
	case LS_F_EPOCH_DONE:
		fill_epoch_done(l);
		return;
	case LS_F_PROMOTE:
		fill_promote(l);
		return;
	case LS_F_PROMOTE_RAISE:
		fill_promote_raise(l);
		return;
	case LS_F_PROMOTE_DRAIN:
		fill_promote_drain(l);
		return;
	case LS_F_PROMOTE_CHECK:
		fill_promote_check(l);
		return;
	case LS_F_PROMOTE_RESULT:
		fill_promote_result(l);
		return;
	case LS_F_UNDO_DONE:
		promo_lower_all(l);
		STEP(l, LS_F_FAILED);
		return;
	case LS_F_FAILED:
		fill_failed(l);
		return;
	case LS_F_RB_BEGIN:
		fill_rb_begin(l);
		return;
	case LS_F_RB_DRAINED:
		fill_rb_drained(l);
		return;
	case LS_F_RB_DETACHED:
		/* owner.c's reset of the leg (a deadline) was issued on this
		 * descriptor; close it only once the reset ended, as
		 * owner_close_progress does. */
		if (l->m->legs[l->slot].resetting) {
			loop_timer(l, dnv_ms_to_ticks(DNV_FILL_WAIT_MS), LS_F_RB_DETACHED);
			return;
		}
		if (l->m->legs[l->slot].desc != NULL) {
			dnv_leg_close(l->m, l->slot);
		}
		STEP(l, LS_F_RB_FINAL);
		return;
	case LS_F_RB_WAIT_CLOSE:
		if (l->m->legs[l->slot].desc == NULL) {
			STEP(l, LS_F_RB_FINAL);
		} else {
			loop_timer(l, dnv_ms_to_ticks(DNV_FILL_WAIT_MS), LS_F_RB_WAIT_CLOSE);
		}
		return;
	case LS_F_RB_FINAL:
		fill_rb_final(l);
		return;
	default:
		assert(false);
		return;
	}
}

/* ------------------------------------------------------------------ */
/* Superblock tickets, remove (DESIGN 9.5), replace (9.6)              */
/* ------------------------------------------------------------------ */

static void
ticket_reply(struct dnv_api_op *op, int kind, int rc)
{
	if (op == NULL) {
		return;
	}
	if (rc == 0) {
		dnv_api_done(op, 0, "%s", kind == TK_REMOVE ? "leg removed" : "leg excluded");
	} else {
		dnv_api_done(op, rc, "the superblock was not written: %s", spdk_strerror(-rc));
	}
}

static void
ticket_cb(struct dnv_mirror *m, int rc, void *arg)
{
	struct dnv_fill_ticket *t = arg;
	struct dnv_fill_state *fs;
	struct dnv_loop *l;

	if (t->orphan) {
		ticket_reply(t->op, t->kind, rc);
		free(t);
		return;
	}
	fs = t->fs;
	fs_enter(fs);
	TAILQ_REMOVE(&fs->tickets, t, link);
	switch (t->kind) {
	case TK_PROMOTE:
	case TK_UNDO:
		l = &fs->fill[t->slot];
		assert(l->ticket == t);
		l->ticket = NULL;
		l->promo_rc = rc;
		l->state = t->kind == TK_PROMOTE ? LS_F_PROMOTE_RESULT : LS_F_UNDO_DONE;
		loop_run(l);
		break;
	case TK_REMOVE:
		fs->slot_busy[t->slot] = false;
		ticket_reply(t->op, t->kind, rc);
		if (rc == 0) {
			SPDK_NOTICELOG("mirror %s: slot %u removed\n", m->name, t->slot);
		}
		if (t->purpose == RM_REPLACE) {
			replace_finish(fs, rc == 0, rc == 0 ? "the old leg is removed" :
				       "removing the old leg failed");
		} else if (t->purpose == RM_ROLLBACK) {
			replace_finish(fs, false, "the new leg was removed; the old leg is kept");
		}
		break;
	case TK_FAIL:
		ticket_reply(t->op, t->kind, rc);
		break;
	default:
		assert(false);
	}
	free(t);
	fs_leave(fs);
}

static void
remove_drained_cb(struct dnv_mirror *m, void *arg)
{
	struct dnv_fill_ticket *t = arg;
	struct dnv_fill_state *fs = t->fs;

	fs_enter(fs);
	assert(fs->npending > 0);
	fs->npending--;
	dnv_bitmap_free(t->todo);
	t->todo = NULL;
	if (dnv_writes_forbidden(m)) {
		/* Frozen or deleting meanwhile: the writer was cancelled and writes
		 * nothing more (11.3); answer now. */
		ticket_cb(m, -ECANCELED, t);
	} else {
		/* The remove superblock: written to the remaining healthy legs only;
		 * ticket_cb runs once it is durable there. Only then does owner.c
		 * give the removed leg its own "removed" copy (one attempt, failure
		 * ignored), close it and make the slot empty (DESIGN_ISSUES.md 11),
		 * so the slot may still be REMOVED when ticket_cb runs. */
		dnv_sbw_request(m, ticket_cb, t);
	}
	fs_leave(fs);
}

/*
 * DESIGN 9.5: remove a healthy (never the last) or out leg. Returns 0 when
 * started (the ticket answers op and finishes a replace step), else -errno
 * with err filled.
 */
static int
remove_begin(struct dnv_fill_state *fs, uint8_t slot, struct dnv_api_op *op, int purpose, char *err,
	     size_t errlen)
{
	struct dnv_mirror *m = fs->m;
	struct dnv_mirror_leg *leg = &m->legs[slot];
	uint64_t ls = legset_load(m);
	uint8_t bit = (uint8_t)(1u << slot);
	struct dnv_fill_ticket *t;
	bool was_healthy = false;

	switch (leg->state) {
	case DNV_LEG_HEALTHY:
		if (!(DNV_LS_HEALTHY(ls) & bit) || (DNV_LS_HEALTHY(ls) & ~bit) == 0) {
			snprintf(err, errlen, "slot %u is the last healthy leg; it is never removed", slot);
			return -EBUSY;
		}
		was_healthy = true;
		break;
	case DNV_LEG_OUT:
		break;
	case DNV_LEG_FILLING:
		snprintf(err, errlen, "slot %u is filling; fail it first", slot);
		return -EBUSY;
	case DNV_LEG_FAILING:
		snprintf(err, errlen, "slot %u is being excluded; try again", slot);
		return -EBUSY;
	case DNV_LEG_REMOVED:
		snprintf(err, errlen, "slot %u is already being removed", slot);
		return -EALREADY;
	default:
		snprintf(err, errlen, "slot %u is empty", slot);
		return -ENOENT;
	}
	if (fs->slot_busy[slot] || (purpose != RM_ROLLBACK && fs->fill[slot].active)) {
		snprintf(err, errlen, "a membership change of slot %u is in progress", slot);
		return -EBUSY;
	}
	if (purpose != RM_ROLLBACK && fs->replace != NULL && fs->replace->y == slot) {
		snprintf(err, errlen, "slot %u is the new leg of a replace", slot);
		return -EBUSY;
	}
	t = ticket_new(fs, TK_REMOVE, slot, op);
	if (t == NULL) {
		snprintf(err, errlen, "out of memory");
		return -ENOMEM;
	}
	t->purpose = purpose;
	fs->slot_busy[slot] = true;
	leg->state = DNV_LEG_REMOVED;
	if (was_healthy) {
		/* It must stop receiving writes; the healthy mask shrinks, so writes
		 * acknowledged from now on wait for the remove superblock. */
		dnv_owner_publish_legset(m, (uint8_t)(DNV_LS_HEALTHY(ls) & ~bit), DNV_LS_FILLING(ls));
		if (m->resync_active && m->resync_source == (int)slot) {
			dnv_resync_source_lost(m, slot);
		}
	}
	/* Its missed map goes; no write may hold the pointer when it is freed. */
	t->todo = leg->todo;
	__atomic_store_n(&leg->todo, NULL, __ATOMIC_RELEASE);
	leg->todo_known = false;
	leg->map_bound.set = false;
	leg->fill_mode = DNV_FILL_NONE;
	fs->has_saved_pos[slot] = false;
	SPDK_NOTICELOG("mirror %s: removing slot %u (%s)\n", m->name, slot,
		       was_healthy ? "healthy" : "out");
	fs->npending++;
	dnv_epoch_flip_and_drain(m, remove_drained_cb, t);
	return 0;
}

static void
replace_finish(struct dnv_fill_state *fs, bool ok, const char *why)
{
	struct dnv_replace *rp = fs->replace;

	if (rp == NULL) {
		return;
	}
	if (ok) {
		SPDK_NOTICELOG("mirror %s: replace of slot %u by slot %u done: %s\n", fs->m->name,
			       rp->x, rp->y, why);
	} else {
		SPDK_ERRLOG("mirror %s: replace of slot %u by slot %u failed: %s\n", fs->m->name,
			    rp->x, rp->y, why);
	}
	free(rp);
	fs->replace = NULL;
}

/*
 * DESIGN 9.6 step 2, retried until X can be removed. X may not be removable yet
 * when Y is promoted: FAILING (its exclusion superblock is not yet durable; the
 * promotion's callback runs before owner.c writes it), FILLING (the agent
 * re-added it during the replace: its fill is stopped first), or busy with
 * another membership step. Then wait (fill_poll retries at retry_tick) rather
 * than give the replace up. X is removed only while Y is healthy; the replace
 * ends only on a terminal state, and says how it ended.
 */
static void
replace_try_remove(struct dnv_fill_state *fs)
{
	struct dnv_replace *rp = fs->replace;
	struct dnv_mirror *m = fs->m;
	enum dnv_leg_state xs;
	char err[192];
	int rc;

	if (rp == NULL || rp->state != RP_REMOVE || rp->remove_started) {
		return;
	}
	xs = m->legs[rp->x].state;
	if (xs == DNV_LEG_EMPTY || xs == DNV_LEG_REMOVED) {
		replace_finish(fs, true, "the old leg was already gone");
		return;
	}
	if (dnv_writes_forbidden(m) || fs_loops_stop(fs)) {
		replace_finish(fs, false, "the mirror stopped before the old leg was removed; both "
			       "legs stay members (remove the old one with dnv_mirror_remove_leg)");
		return;
	}
	if (m->legs[rp->y].state != DNV_LEG_HEALTHY) {
		replace_finish(fs, false, "the new leg went down before the old leg could be "
			       "removed; both legs stay members");
		return;
	}
	if (xs == DNV_LEG_FILLING) {
		/* Stop its fill; the leg goes out (or its promotion's result
		 * decides), then it is removed. */
		SPDK_NOTICELOG("mirror %s: replace: stopping the fill of the old leg (slot %u) to "
			       "remove it\n", m->name, rp->x);
		fill_leg_down(fs, rp->x, DNV_FAIL_RPC, 0, 0, true);
		goto wait;
	}
	if (xs == DNV_LEG_FAILING || fs->slot_busy[rp->x] || fs->fill[rp->x].active) {
		goto wait;
	}
	rc = remove_begin(fs, rp->x, NULL, RM_REPLACE, err, sizeof(err));
	if (rc == 0) {
		/* The remove ticket ends the replace with the remove's result. */
		rp->remove_started = true;
		return;
	}
	if (rc == -ENOMEM) {
		goto wait;
	}
	replace_finish(fs, false, err);
	return;
wait:
	rp->retry_tick = spdk_get_ticks() + dnv_ms_to_ticks(DNV_FILL_WAIT_MS);
}

/* DESIGN 9.6 step 2: Y is healthy (the add superblock names X and Y). */
static void
replace_remove_old(struct dnv_fill_state *fs)
{
	struct dnv_replace *rp = fs->replace;

	if (rp == NULL) {
		return;
	}
	rp->state = RP_REMOVE;
	rp->remove_started = false;
	rp->retry_tick = 0;
	replace_try_remove(fs);
}

static void
replace_check_remove(struct dnv_fill_state *fs, uint64_t now)
{
	struct dnv_replace *rp = fs->replace;

	if (rp == NULL || rp->state != RP_REMOVE || rp->remove_started || now < rp->retry_tick) {
		return;
	}
	replace_try_remove(fs);
}

static void
replace_check_deadline(struct dnv_fill_state *fs, uint64_t now)
{
	struct dnv_replace *rp = fs->replace;
	struct dnv_loop *l;

	if (rp == NULL || rp->state != RP_FILL || rp->deadline_tick == 0 || now < rp->deadline_tick) {
		return;
	}
	l = &fs->fill[rp->y];
	if (!l->active || l->failed) {
		return;
	}
	/* Once the add superblock is requested, its result decides. */
	if (l->ticket != NULL || l->state == LS_F_PROMOTE_RESULT || l->state == LS_F_UNDO_DONE) {
		return;
	}
	rp->deadline_tick = 0;
	SPDK_WARNLOG("mirror %s: replace deadline passed before slot %u was healthy: dropping it\n",
		     fs->m->name, rp->y);
	fill_leg_down(fs, rp->y, DNV_FAIL_NONE, 0, 0, false);
}

/* ------------------------------------------------------------------ */
/* Add / re-add / replace setup (DESIGN 9.2 - 9.4, 9.6)                */
/* ------------------------------------------------------------------ */

static struct dnv_fill_mop *
mop_new(struct dnv_fill_state *fs, struct dnv_api_op *op, int kind, const char *bdev)
{
	struct dnv_fill_mop *mop = calloc(1, sizeof(*mop));

	if (mop == NULL) {
		return NULL;
	}
	mop->m = fs->m;
	mop->fs = fs;
	mop->op = op;
	mop->kind = kind;
	snprintf(mop->bdev, sizeof(mop->bdev), "%s", bdev);
	mop->slot = -1;
	mop->old_slot = -1;
	return mop;
}

static void
mop_free(struct dnv_fill_mop *mop)
{
	if (mop->zbuf != NULL) {
		spdk_dma_free(mop->zbuf);
	}
	free(mop);
}

static void
mop_reply(struct dnv_fill_mop *mop, int rc, const char *fmt, ...) __attribute__((format(printf, 3, 4)));

static void
mop_reply(struct dnv_fill_mop *mop, int rc, const char *fmt, ...)
{
	char msg[384];
	va_list ap;

	va_start(ap, fmt);
	vsnprintf(msg, sizeof(msg), fmt, ap);
	va_end(ap);
	if (rc != 0) {
		SPDK_ERRLOG("mirror %s: %s\n", mop->m->name, msg);
	}
	if (mop->op != NULL) {
		dnv_api_done(mop->op, rc, "%s", msg);
		mop->op = NULL;
	}
}

/* Before anything was installed: release the reserved slot and answer. */
static void
mop_fail_early(struct dnv_fill_mop *mop, int rc, const char *msg)
{
	if (mop->slot >= 0) {
		mop->fs->slot_busy[mop->slot] = false;
	}
	mop_reply(mop, rc, "%s", msg);
	mop_free(mop);
}

/* After the descriptor was installed in the slot. */
static void
mop_abort(struct dnv_fill_mop *mop, int rc, const char *msg)
{
	struct dnv_fill_state *fs = mop->fs;
	uint8_t slot = (uint8_t)mop->slot;
	struct dnv_loop *l = &fs->fill[slot];

	if (mop->kind == MOP_READD) {
		/* The leg stays attached as an out member. */
		fs->slot_busy[slot] = false;
		mop_reply(mop, rc, "%s", msg);
		mop_free(mop);
		return;
	}
	/* A new leg: detach, close and free the slot through its idle fill loop
	 * (its rollback states), then answer. */
	SPDK_ERRLOG("mirror %s: %s\n", mop->m->name, msg);
	loop_reset(l);
	l->active = true;
	l->rb_op = mop->op;
	mop->op = NULL;
	l->rb_rc = rc;
	snprintf(l->rb_msg, sizeof(l->rb_msg), "%s", msg);
	l->rb_todo = NULL;
	l->state = LS_F_RB_DRAINED;
	mop_free(mop);
	loop_run(l);
}

/* DESIGN 9.2: publish the todo, then the filling bit; then the epoch drain. */
static void
mop_begin_fill(struct dnv_fill_mop *mop)
{
	struct dnv_fill_state *fs = mop->fs;
	struct dnv_mirror *m = mop->m;
	uint8_t slot = (uint8_t)mop->slot;
	struct dnv_mirror_leg *leg = &m->legs[slot];
	struct dnv_loop *l = &fs->fill[slot];
	struct dnv_replace *rp = NULL;
	struct dnv_bitmap *todo;
	enum dnv_fill_mode mode;
	uint64_t ls;
	char msg[192];

	if (fs_quit(fs) || dnv_run_state(m) != DNV_RUN_RUNNING) {
		mop_abort(mop, -ECANCELED, "the mirror is stopping");
		return;
	}
	if (mop->kind == MOP_REPLACE) {
		enum dnv_leg_state xs = m->legs[mop->old_slot].state;

		if ((xs != DNV_LEG_HEALTHY && xs != DNV_LEG_OUT) || fs->replace != NULL) {
			snprintf(msg, sizeof(msg), "replace: the old leg (slot %d) is now %s", mop->old_slot,
				 leg_state_str(xs));
			mop_abort(mop, -EBUSY, msg);
			return;
		}
		rp = calloc(1, sizeof(*rp));
		if (rp == NULL) {
			mop_abort(mop, -ENOMEM, "out of memory");
			return;
		}
	}
	/* 9.3: with a missed map it is a catch-up, without one a compare; 9.4:
	 * a new leg is copied. */
	if (mop->kind == MOP_READD) {
		mode = (leg->todo_known && leg->todo != NULL) ? DNV_FILL_CATCHUP : DNV_FILL_COMPARE;
	} else {
		mode = DNV_FILL_COPY;
	}
	todo = leg->todo;
	if (todo == NULL) {
		todo = dnv_bitmap_alloc(m->region_count);
		if (todo == NULL) {
			free(rp);
			mop_abort(mop, -ENOMEM, "out of memory for the todo bitmap");
			return;
		}
	}
	assert(!l->active);
	loop_reset(l);
	l->active = true;
	l->mode = mode;
	l->bitmap_applied = mode == DNV_FILL_CATCHUP;
	if (mode == DNV_FILL_CATCHUP && fs->has_saved_pos[slot]) {
		l->pos = fs->saved_pos[slot];	/* resume an orderly stop's position (10) */
	}
	fs->has_saved_pos[slot] = false;

	leg->todo_known = mode == DNV_FILL_CATCHUP;
	/* DESIGN 14 rule 3: the bitmap is published before the leg-set word
	 * that makes writes use it. */
	__atomic_store_n(&leg->todo, todo, __ATOMIC_RELEASE);
	leg->fill_mode = mode;
	leg->fill_done = 0;
	leg->fill_total = dnv_bitmap_count(todo);
	leg->fill_pos = l->pos;
	leg->promoting = false;
	leg->state = DNV_LEG_FILLING;
	/* DESIGN 9.2 step 1: from now on every write goes to the leg too. */
	ls = legset_load(m);
	dnv_owner_publish_legset(m, DNV_LS_HEALTHY(ls), (uint8_t)(DNV_LS_FILLING(ls) | (1u << slot)));
	if (rp != NULL) {
		rp->x = (uint8_t)mop->old_slot;
		rp->y = slot;
		rp->state = RP_FILL;
		rp->deadline_tick = mop->deadline_s != 0 ?
				    spdk_get_ticks() + (uint64_t)mop->deadline_s * spdk_get_ticks_hz() : 0;
		fs->replace = rp;
	}
	fs->slot_busy[slot] = false;	/* the fill loop owns the slot now */
	SPDK_NOTICELOG("mirror %s: slot %u (%s) is filling: %s\n", m->name, slot, mop->bdev,
		       fill_mode_str(mode));
	if (mop->kind == MOP_REPLACE) {
		mop_reply(mop, 0, "slot %u (%s) is filling (copy); slot %u is removed when it is healthy",
			  slot, mop->bdev, rp->x);
	} else {
		mop_reply(mop, 0, "slot %u (%s) is filling (%s)", slot, mop->bdev, fill_mode_str(mode));
	}
	mop_free(mop);
	/* DESIGN 9.2 step 2. */
	l->state = LS_WAIT;
	fs->npending++;
#ifdef DNV_MUTANT_NO_EPOCH_DRAIN
	/* MUTANT NO_EPOCH_DRAIN (breaks DESIGN 9.2 step 2): the fill goes on
	 * (data bitmap request, copy) from the next owner poll, without waiting
	 * for the writes issued before the filling bit to end. */
	dnv_owner_after_ms(m, 0, fill_epoch_cb, l);
#else
	dnv_epoch_flip_and_drain(m, fill_epoch_cb, l);
#endif
}

static void
mop_zero_cb(struct dnv_legio *lio, bool success)
{
	struct dnv_fill_mop *mop = lio->cb_arg;
	struct dnv_fill_state *fs = mop->fs;

	fs_enter(fs);
	assert(fs->npending > 0);
	fs->npending--;
	spdk_dma_free(mop->zbuf);
	mop->zbuf = NULL;
	if (!success) {
		mop_abort(mop, -EIO, "cannot clear the old superblock slots of the new leg");
	} else {
		mop_begin_fill(mop);
	}
	fs_leave(fs);
}

static void
mop_attached(struct dnv_fill_mop *mop)
{
	struct dnv_fill_state *fs = mop->fs;
	struct dnv_mirror *m = mop->m;
	struct dnv_mirror_leg *leg = &m->legs[mop->slot];
	struct dnv_legio *lio = &mop->lio;

	if (leg->desc == NULL) {
		mop_abort(mop, -ENODEV, "the bdev went away while it was attached");
		return;
	}
	if (fs_quit(fs) || dnv_run_state(m) != DNV_RUN_RUNNING) {
		mop_abort(mop, -ECANCELED, "the mirror is stopping");
		return;
	}
	if (mop->need_zero) {
		/*
		 * wipe: clear both superblock slots before the leg can become a
		 * member, so that an old superblock with a larger key can never be
		 * taken for this leg's (as create does, DESIGN_ISSUES.md 5).
		 */
		mop->zbuf = spdk_dma_zmalloc(2u * DNV_MIRROR_SB_SIZE, DNV_BUF_ALIGN, NULL);
		if (mop->zbuf == NULL) {
			mop_abort(mop, -ENOMEM, "out of memory");
			return;
		}
		memset(lio, 0, sizeof(*lio));
		lio->slot = (uint8_t)mop->slot;
		lio->op = DNV_LEGIO_WRITE;
		lio->iov.iov_base = mop->zbuf;
		lio->iov.iov_len = 2u * DNV_MIRROR_SB_SIZE;
		lio->iovs = &lio->iov;
		lio->iovcnt = 1;
		lio->offset_blocks = 0;
		lio->num_blocks = 2u * DNV_MIRROR_SB_SIZE / m->block_size;
		lio->cb = mop_zero_cb;
		lio->cb_arg = mop;
		fs->npending++;
		if (m->owner_ch == NULL) {
			mop_zero_cb(lio, false);
			return;
		}
		dnv_legio_submit(m->owner_ch, lio);
		return;
	}
	mop_begin_fill(mop);
}

static void
mop_attach_cb(struct dnv_mirror *m, uint8_t slot, void *arg)
{
	struct dnv_fill_mop *mop = arg;
	struct dnv_fill_state *fs = mop->fs;

	fs_enter(fs);
	assert(fs->npending > 0);
	fs->npending--;
	mop_attached(mop);
	fs_leave(fs);
}

static void
mop_install_and_attach(struct dnv_fill_mop *mop, struct dnv_leg_probe *p)
{
	struct dnv_fill_state *fs = mop->fs;
	struct dnv_mirror *m = mop->m;
	struct dnv_mirror_leg *leg = &m->legs[mop->slot];

	dnv_leg_install(m, (uint8_t)mop->slot, p);
	if (mop->kind != MOP_READD) {
		/* DESIGN 9.4: a new random leg uuid; it is in no member table
		 * until its add superblock. */
		spdk_uuid_generate(&leg->uuid);
		leg->in_sb = false;
		leg->map_bound.set = false;
	}
	__atomic_store_n(&leg->ch_detaching, false, __ATOMIC_SEQ_CST);
	fs->npending++;
	dnv_ch_attach_leg(m, (uint8_t)mop->slot, mop_attach_cb, mop);
}

static void
mop_probed(struct dnv_fill_mop *mop, struct dnv_leg_probe *p, int rc)
{
	struct dnv_fill_state *fs = mop->fs;
	struct dnv_mirror *m = mop->m;
	char msg[384];
	int slot, own;

	if (rc < 0 || p == NULL) {
		snprintf(msg, sizeof(msg), "cannot open bdev %s: %s", mop->bdev,
			 spdk_strerror(rc < 0 ? -rc : EIO));
		mop_fail_early(mop, rc < 0 ? rc : -EIO, msg);
		return;
	}
	if (fs_quit(fs) || dnv_run_state(m) != DNV_RUN_RUNNING) {
		rc = -ECANCELED;
		snprintf(msg, sizeof(msg), "the mirror is stopping");
		goto discard;
	}
	if (p->removed) {
		rc = -ENODEV;
		snprintf(msg, sizeof(msg), "bdev %s went away", mop->bdev);
		goto discard;
	}
	if (p->read_rc != 0) {
		rc = -EIO;
		snprintf(msg, sizeof(msg), "cannot read the superblock area of %s: %s", mop->bdev,
			 spdk_strerror(-p->read_rc));
		goto discard;
	}
	if (p->slot_unread) {
		/* DESIGN 9.3, 9.4, 9.6, DESIGN_ISSUES.md 25: the slot that was not
		 * read may hold the leg's newest superblock. */
		rc = -EIO;
		snprintf(msg, sizeof(msg), "cannot read the superblock area of %s: a superblock "
			 "slot could not be read", mop->bdev);
		goto discard;
	}
	if (p->block_size != m->block_size) {
		rc = -EINVAL;
		snprintf(msg, sizeof(msg), "bdev %s has block size %u, the mirror %u", mop->bdev,
			 p->block_size, m->block_size);
		goto discard;
	}
	if (p->num_blocks < m->data_offset_blocks + m->data_blocks) {
		rc = -ENOSPC;
		snprintf(msg, sizeof(msg), "bdev %s is too small: %" PRIu64 " blocks, %" PRIu64 " needed",
			 mop->bdev, p->num_blocks, m->data_offset_blocks + m->data_blocks);
		goto discard;
	}

	if (mop->kind != MOP_READD) {
		/* DESIGN 9.4: no valid superblock, unless wipe. */
		if (p->pick_rc != -ENOENT && !mop->wipe) {
			rc = -EEXIST;
			snprintf(msg, sizeof(msg), "bdev %s holds a dnv_mirror superblock; pass wipe to "
				 "overwrite it", mop->bdev);
			goto discard;
		}
		mop->need_zero = p->pick_rc != -ENOENT;
		assert(m->legs[mop->slot].state == DNV_LEG_EMPTY);
		mop_install_and_attach(mop, p);
		return;
	}

	/* Re-add (9.3): a valid superblock of this array whose leg uuid names an
	 * out member slot, and whose own copy does not say removed (9.5). */
	if (p->pick_rc != 0) {
		rc = p->pick_rc == -ENOTSUP ? -ENOTSUP : -EINVAL;
		snprintf(msg, sizeof(msg), "bdev %s has no usable superblock (%s); add it as a new leg",
			 mop->bdev, spdk_strerror(-p->pick_rc));
		goto discard;
	}
	if (spdk_uuid_compare(&p->sb.array_uuid, &m->uuid) != 0) {
		rc = -EINVAL;
		snprintf(msg, sizeof(msg), "bdev %s belongs to another array", mop->bdev);
		goto discard;
	}
	if (p->sb.term > m->term) {
		rc = -ESTALE;
		snprintf(msg, sizeof(msg), "bdev %s was written by a newer term (%" PRIu64 " > %" PRIu64 ")",
			 mop->bdev, p->sb.term, m->term);
		goto discard;
	}
	/*
	 * DESIGN 3.2, 6.4, 7.4, DESIGN_ISSUES.md 15: a leg whose own superblock
	 * key is not older than this mirror's durable one was written by
	 * another lineage (for example a forced start in the same term).
	 * Re-added, it would keep that larger-key superblock in its other slot,
	 * and a later start could take it as S.
	 */
	if (dnv_sb_key_cmp(&p->sb, &m->sbw.durable) >= 0) {
		rc = -ESTALE;
		snprintf(msg, sizeof(msg), "bdev %s holds a superblock (term %" PRIu64 ", generation %"
			 PRIu64 ") not older than the mirror's (term %" PRIu64 ", generation %" PRIu64
			 "); another start wrote it", mop->bdev, p->sb.term, p->sb.generation,
			 m->sbw.durable.term, m->sbw.durable.generation);
		goto discard;
	}
	if (p->sb.block_size != m->block_size || p->sb.region_blocks != m->region_blocks ||
	    p->sb.data_offset_blocks != m->data_offset_blocks || p->sb.data_blocks != m->data_blocks) {
		rc = -EINVAL;
		snprintf(msg, sizeof(msg), "bdev %s has another geometry", mop->bdev);
		goto discard;
	}
	own = dnv_sb_find_slot(&p->sb, &p->sb.leg_uuid);
	if (own >= 0 && p->sb.members[own].state == DNV_SB_MEMBER_REMOVED) {
		rc = -EPERM;
		snprintf(msg, sizeof(msg), "bdev %s was removed from this mirror (its superblock says so)",
			 mop->bdev);
		goto discard;
	}
	slot = find_member_slot(m, &p->sb.leg_uuid);
	if (slot < 0) {
		rc = -ENOENT;
		snprintf(msg, sizeof(msg), "bdev %s is not a member of mirror %s", mop->bdev, m->name);
		goto discard;
	}
	if (fs->slot_busy[slot] || fs->fill[slot].active) {
		rc = -EBUSY;
		snprintf(msg, sizeof(msg), "a membership change of slot %d is in progress", slot);
		goto discard;
	}
	if (m->legs[slot].state != DNV_LEG_OUT) {
		rc = m->legs[slot].state == DNV_LEG_HEALTHY || m->legs[slot].state == DNV_LEG_FILLING ?
		     -EALREADY : -EBUSY;
		snprintf(msg, sizeof(msg), "slot %d of bdev %s is %s, not out", slot, mop->bdev,
			 leg_state_str(m->legs[slot].state));
		goto discard;
	}
	if (m->legs[slot].desc != NULL) {
		rc = -EBUSY;
		snprintf(msg, sizeof(msg), "slot %d already has bdev %s attached", slot,
			 m->legs[slot].bdev_name != NULL ? m->legs[slot].bdev_name : "?");
		goto discard;
	}
	if (fs->replace != NULL && fs->replace->state == RP_REMOVE && fs->replace->x == slot) {
		/* A replace's step 2: X is being removed. */
		rc = -EBUSY;
		snprintf(msg, sizeof(msg), "slot %d is being removed by a replace", slot);
		goto discard;
	}
	/*
	 * DESIGN 3.4, 7.4, 9.3, DESIGN_ISSUES.md 16: a missed map loaded from
	 * the saved maps is valid only if nothing wrote the leg after the
	 * orderly stop. A leg whose own superblock key is not below the
	 * saved-map record's key (set by core.c in map_bound) was written by
	 * another lineage, so its history is unknown: compare (the data bitmap
	 * is asked for) instead of a catch-up. The map's regions stay in the
	 * todo; the data bitmap is ORed in (fill_answer_bitmap).
	 */
	{
		struct dnv_mirror_leg *leg = &m->legs[slot];

		if (leg->todo_known && leg->todo != NULL && leg->map_bound.set &&
		    (p->sb.term > leg->map_bound.term ||
		     (p->sb.term == leg->map_bound.term &&
		      p->sb.generation >= leg->map_bound.generation))) {
			SPDK_WARNLOG("mirror %s: bdev %s (slot %d) holds a superblock (term %" PRIu64
				     ", generation %" PRIu64 ") written after its saved map (term %"
				     PRIu64 ", generation %" PRIu64 "): the map is not used; full "
				     "compare\n", m->name, mop->bdev, slot, p->sb.term,
				     p->sb.generation, leg->map_bound.term, leg->map_bound.generation);
			leg->todo_known = false;
		}
	}
	mop->slot = slot;
	fs->slot_busy[slot] = true;
	mop_install_and_attach(mop, p);
	return;

discard:
	dnv_leg_probe_discard(m, p);
	mop_fail_early(mop, rc, msg);
}

static void
mop_probe_cb(struct dnv_mirror *m, struct dnv_leg_probe *p, int rc, void *arg)
{
	struct dnv_fill_mop *mop = arg;
	struct dnv_fill_state *fs = mop->fs;

	fs_enter(fs);
	assert(fs->npending > 0);
	fs->npending--;
	mop_probed(mop, p, rc);
	fs_leave(fs);
}

static void
mop_probe(struct dnv_fill_mop *mop)
{
	mop->fs->npending++;
	dnv_leg_probe(mop->m, mop->bdev, mop_probe_cb, mop);
}

/* ------------------------------------------------------------------ */
/* Owner-thread functions of the header                                */
/* ------------------------------------------------------------------ */

static int
fill_poll(void *arg)
{
	struct dnv_fill_state *fs = arg;
	uint64_t now = spdk_get_ticks();
	int busy = 0, i;
	struct dnv_loop *loops[2 + DNV_MIRROR_MAX_SLOTS];

	fs_enter(fs);
	if (__atomic_load_n(&fs->eq_kick, __ATOMIC_SEQ_CST) != 0) {
		/* Fallback for a lost message (dnv_equalize_request). */
		__atomic_store_n(&fs->eq_kick, 0, __ATOMIC_SEQ_CST);
		engine_kick(fs);
		busy = 1;
	}
	replace_check_deadline(fs, now);
	replace_check_remove(fs, now);
	loops[0] = &fs->resync;
	loops[1] = &fs->scrub;
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		loops[2 + i] = &fs->fill[i];
	}
	for (i = 0; i < 2 + DNV_MIRROR_MAX_SLOTS; i++) {
		struct dnv_loop *l = loops[i];

		if (l->active && l->state == LS_TIMER && now >= l->wake_tick) {
			l->state = l->wait_state;
			loop_run(l);
			busy = 1;
		}
	}
	fs_leave(fs);	/* last: may free fs */
	return busy ? SPDK_POLLER_BUSY : SPDK_POLLER_IDLE;
}

int
dnv_fill_init(struct dnv_mirror *m)
{
	struct dnv_fill_state *fs;
	struct spdk_uuid seed;
	int s;

	fs = calloc(1, sizeof(*fs));
	if (fs == NULL) {
		return -ENOMEM;
	}
	fs->m = m;
	fs->promoter = -1;
	TAILQ_INIT(&fs->tickets);
	fs->eq_req = dnv_bitmap_alloc(m->region_count != 0 ? m->region_count : 1);
	if (fs->eq_req == NULL) {
		free(fs);
		return -ENOMEM;
	}
	loop_init(&fs->resync, fs, DNV_LK_RESYNC, 0);
	loop_init(&fs->scrub, fs, DNV_LK_SCRUB, 0);
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		loop_init(&fs->fill[s], fs, DNV_LK_FILL, (uint8_t)s);
	}
	/* Data bitmap tokens start at a random point, so that an answer meant
	 * for another start or mirror never matches by chance. */
	spdk_uuid_generate(&seed);
	memcpy(&fs->token_seq, &seed, sizeof(fs->token_seq));
	fs->poller = spdk_poller_register(fill_poll, fs, DNV_FILL_POLL_US);
	if (fs->poller == NULL) {
		dnv_bitmap_free(fs->eq_req);
		free(fs);
		return -ENOMEM;
	}
	m->fill_priv = fs;
	return 0;
}

void
dnv_fill_fini(struct dnv_mirror *m)
{
	struct dnv_fill_state *fs = fill_state(m);
	int s;

	if (fs == NULL) {
		return;
	}
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (fs->fill[s].active) {
			break;
		}
	}
	if (fs->npending != 0 || fs->resync.active || fs->scrub.active || s < DNV_MIRROR_MAX_SLOTS) {
		/* The core calls dnv_fill_stop_all first; nothing can run here. */
		SPDK_ERRLOG("mirror %s: fill state torn down with work in flight (%" PRIu64 " pending)\n",
			    m->name, fs->npending);
		assert(false);
	}
	spdk_poller_unregister(&fs->poller);
	orphan_all_tickets(fs);
	loop_free_bufs(&fs->resync);
	loop_free_bufs(&fs->scrub);
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		struct dnv_loop *l = &fs->fill[s];

		loop_free_bufs(l);
		if (l->rb_op != NULL) {
			dnv_api_done(l->rb_op, -ECANCELED, "the mirror is going away");
			l->rb_op = NULL;
		}
		dnv_bitmap_free(l->rb_todo);
		l->rb_todo = NULL;
	}
	if (fs->scrub_stop_op != NULL) {
		dnv_api_done(fs->scrub_stop_op, 0, "scrub stopped");
		fs->scrub_stop_op = NULL;
	}
	free(fs->repair_list);
	free(fs->replace);
	dnv_bitmap_free(fs->eq_req);
	/* fill.c owns the data bitmap; core frees m->data_bitmap only if set. */
	dnv_bitmap_free(m->data_bitmap);
	m->data_bitmap = NULL;
	m->data_wanted = false;
	m->fill_priv = NULL;
	free(fs);
}

void
dnv_resync_start(struct dnv_mirror *m, uint64_t from_region)
{
	struct dnv_fill_state *fs = fill_state(m);

	if (fs == NULL) {
		return;
	}
	fs_enter(fs);
	if (fs_loops_stop(fs)) {
		goto out;
	}
	if (from_region >= m->region_count) {
		from_region = 0;
	}
	if (!m->resync_active) {
		m->resync_active = true;
		fs->resync.pos = from_region;
		m->resync_pos = from_region;
		SPDK_NOTICELOG("mirror %s: resync starts at region %" PRIu64 "\n", m->name, from_region);
	}
	resync_check_source(fs);
	engine_kick(fs);
out:
	fs_leave(fs);
}

/* Any thread. Deduplicated with the request bitmap; at most one message to
 * the owner is outstanding (eq_kick), and the owner poller covers a message
 * that could not be sent. io.c asks again periodically for a read that keeps
 * waiting. */
void
dnv_equalize_request(struct dnv_mirror *m, uint64_t region)
{
	struct dnv_fill_state *fs = m->fill_priv;
	uint64_t bit, old;

	if (fs == NULL || region >= fs->eq_req->nbits) {
		return;
	}
	bit = 1ULL << (region % 64);
	old = __atomic_fetch_or(&fs->eq_req->words[region / 64], bit, __ATOMIC_SEQ_CST);
	if (old & bit) {
		return;		/* already requested and not yet taken */
	}
	__atomic_fetch_add(&fs->eq_count, 1, __ATOMIC_SEQ_CST);
	if (__atomic_exchange_n(&fs->eq_kick, 1, __ATOMIC_SEQ_CST) == 0) {
		dnv_owner_send(m, eq_kick_msg, m);
	}
}

void
dnv_fill_leg_failed(struct dnv_mirror *m, uint8_t slot)
{
	struct dnv_fill_state *fs = fill_state(m);

	if (fs == NULL || slot >= DNV_MIRROR_MAX_SLOTS) {
		return;
	}
	fs_enter(fs);
	if (m->legs[slot].state == DNV_LEG_FILLING) {
		SPDK_WARNLOG("mirror %s: filling slot %u went down\n", m->name, slot);
	}
	fill_leg_down(fs, slot, DNV_FAIL_NONE, 0, 0, false);
	fs_leave(fs);
}

void
dnv_resync_source_lost(struct dnv_mirror *m, uint8_t slot)
{
	uint8_t healthy;
	int ns;

	if (!m->resync_active || m->resync_source != (int)slot) {
		return;
	}
	/* DESIGN 8.4: the lowest healthy slot becomes the source; the resync
	 * goes on from where it was. */
	healthy = (uint8_t)(healthy_mask(m) & ~(1u << slot));
	ns = lowest_slot(healthy);
	if (ns < 0) {
		return;
	}
	m->resync_source = ns;
	SPDK_NOTICELOG("mirror %s: resync source slot %u lost; slot %d is the new source\n",
		       m->name, slot, ns);
	if (!dnv_writes_forbidden(m)) {
		dnv_sbw_request(m, NULL, NULL);
	}
}

static void
fill_stop_kick(struct dnv_loop *l)
{
	struct dnv_fill_state *fs = l->fs;
	struct dnv_fill_ticket *t;

	if (!l->active) {
		return;
	}
	if (l->ticket != NULL && dnv_writes_forbidden(l->m)) {
		/* Frozen or deleting: nothing more is written (11.3). Do not wait
		 * for the superblock writer; its answer goes to an orphan. */
		t = l->ticket;
		TAILQ_REMOVE(&fs->tickets, t, link);
		t->orphan = true;
		l->ticket = NULL;
		l->m->legs[l->slot].promoting = false;
		promo_lower_all(l);
		l->state = LS_FINISH;
		loop_run(l);
		return;
	}
	loop_wake(l);
}

void
dnv_fill_stop_all(struct dnv_mirror *m, dnv_owner_cb cb, void *arg)
{
	struct dnv_fill_state *fs = fill_state(m);
	int s;

	if (fs == NULL) {
		if (cb != NULL) {
			cb(m, arg);
		}
		return;
	}
	if (fs->stop_done) {
		if (cb != NULL) {
			cb(m, arg);
		}
		return;
	}
	fs_enter(fs);
	if (cb != NULL) {
		if (fs->nwaiters < DNV_MAX_STOP_WAITERS) {
			fs->waiters[fs->nwaiters].cb = cb;
			fs->waiters[fs->nwaiters].arg = arg;
			fs->nwaiters++;
		} else {
			SPDK_ERRLOG("mirror %s: too many stop waiters\n", m->name);
			assert(false);
		}
	}
	if (!fs->stopping) {
		SPDK_DEBUGLOG(dnv_mirror, "mirror %s: stopping every loop\n", m->name);
	}
	fs->stopping = true;
	/* A replace still waiting to remove its old leg ends here, and says
	 * so. */
	replace_try_remove(fs);
	loop_wake(&fs->resync);
	loop_wake(&fs->scrub);
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		fill_stop_kick(&fs->fill[s]);
	}
	fill_update_data_wanted(fs);
	fs_leave(fs);	/* last: may complete the stop (and free fs) */
}

/*
 * A clean start loaded the saved maps (10, 3.4). Legs that were filling at
 * the orderly stop are out now with their remaining todo as a missed map
 * (DESIGN_ISSUES.md 10); the mirror never re-adds a leg by itself (9), so
 * their saved positions are kept for the agent's re-add, whose first pass
 * starts there. An unfinished resync resumes from its saved position.
 */
void
dnv_fill_resume_saved(struct dnv_mirror *m, const struct dnv_map_positions *pos)
{
	struct dnv_fill_state *fs = fill_state(m);
	uint8_t healthy;
	int s;

	if (fs == NULL || pos == NULL) {
		return;
	}
	fs_enter(fs);
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		struct dnv_mirror_leg *leg = &m->legs[s];

		if (pos->fill_mode[s] == DNV_FILL_NONE) {
			continue;
		}
		if (leg->state != DNV_LEG_OUT || !leg->todo_known || leg->todo == NULL) {
			continue;
		}
		fs->saved_pos[s] = pos->fill_pos[s] < m->region_count ? pos->fill_pos[s] : 0;
		fs->has_saved_pos[s] = true;
		leg->fill_pos = fs->saved_pos[s];
		SPDK_NOTICELOG("mirror %s: slot %d keeps its saved fill position %" PRIu64
			       " for its re-add\n", m->name, s, fs->saved_pos[s]);
	}
	if (pos->resync_active && !m->resync_active && m->unverified != NULL &&
	    !dnv_bitmap_empty(m->unverified)) {
		healthy = healthy_mask(m);
		if ((m->resync_source < 0 || !(healthy & (1u << m->resync_source))) &&
		    pos->resync_source < DNV_MIRROR_MAX_SLOTS && (healthy & (1u << pos->resync_source))) {
			m->resync_source = pos->resync_source;
		}
		dnv_resync_start(m, pos->resync_pos);
	}
	fs_leave(fs);
}

/* ------------------------------------------------------------------ */
/* API, owner side (run through dnv_api_dispatch)                      */
/* ------------------------------------------------------------------ */

static int
fill_check_accepting(struct dnv_mirror *m, struct dnv_fill_state *fs, char *err, size_t len)
{
	if (fs == NULL) {
		snprintf(err, len, "mirror %s is not set up", m->name);
		return -ENODEV;
	}
	if (dnv_run_state(m) != DNV_RUN_RUNNING || fs_quit(fs)) {
		snprintf(err, len, "mirror %s is not running", m->name);
		return -EBUSY;
	}
	return 0;
}

static void
add_leg_owner(struct dnv_mirror *m, struct dnv_api_op *op)
{
	struct dnv_fill_state *fs = fill_state(m);
	struct dnv_fill_mop *mop;
	char err[256];
	int rc, slot;

	rc = fill_check_accepting(m, fs, err, sizeof(err));
	if (rc != 0) {
		dnv_api_done(op, rc, "%s", err);
		return;
	}
	fs_enter(fs);
	if (find_attached_by_name(m, op->s1) >= 0) {
		dnv_api_done(op, -EEXIST, "bdev %s is already a leg of mirror %s", op->s1, m->name);
		goto out;
	}
	/* R1: 1 to 3 configured legs; the 4th slot is only for a replace. */
	if (count_used_slots(fs) >= DNV_MIRROR_MAX_LEGS) {
		dnv_api_done(op, -ENOSPC, "mirror %s already has %d legs (use replace)", m->name,
			     DNV_MIRROR_MAX_LEGS);
		goto out;
	}
	slot = find_free_slot(fs);
	if (slot < 0) {
		dnv_api_done(op, -ENOSPC, "mirror %s has no empty slot", m->name);
		goto out;
	}
	mop = mop_new(fs, op, MOP_ADD, op->s1);
	if (mop == NULL) {
		dnv_api_done(op, -ENOMEM, "out of memory");
		goto out;
	}
	mop->wipe = op->b1;
	mop->slot = slot;
	fs->slot_busy[slot] = true;
	mop_probe(mop);
out:
	fs_leave(fs);
}

static void
readd_leg_owner(struct dnv_mirror *m, struct dnv_api_op *op)
{
	struct dnv_fill_state *fs = fill_state(m);
	struct dnv_fill_mop *mop;
	struct dnv_mirror_leg *leg;
	char err[256];
	int rc, slot;

	rc = fill_check_accepting(m, fs, err, sizeof(err));
	if (rc != 0) {
		dnv_api_done(op, rc, "%s", err);
		return;
	}
	fs_enter(fs);
	slot = find_attached_by_name(m, op->s1);
	if (slot >= 0) {
		/* The slot already has this bdev attached (it went out on an IO
		 * error and stayed open): no probe needed. */
		leg = &m->legs[slot];
		if (fs->slot_busy[slot] || fs->fill[slot].active) {
			dnv_api_done(op, -EBUSY, "a membership change of slot %d is in progress", slot);
			goto out;
		}
		if (leg->state != DNV_LEG_OUT) {
			dnv_api_done(op, leg->state == DNV_LEG_HEALTHY || leg->state == DNV_LEG_FILLING ?
				     -EALREADY : -EBUSY, "slot %d (%s) is %s, not out", slot, op->s1,
				     leg_state_str(leg->state));
			goto out;
		}
		if (__atomic_load_n(&leg->ch_detaching, __ATOMIC_SEQ_CST)) {
			dnv_api_done(op, -EBUSY, "slot %d (%s) is being detached", slot, op->s1);
			goto out;
		}
		if (fs->replace != NULL && fs->replace->state == RP_REMOVE && fs->replace->x == slot) {
			/* A replace's step 2: X is being removed. */
			dnv_api_done(op, -EBUSY, "slot %d (%s) is being removed by a replace", slot, op->s1);
			goto out;
		}
		mop = mop_new(fs, op, MOP_READD, op->s1);
		if (mop == NULL) {
			dnv_api_done(op, -ENOMEM, "out of memory");
			goto out;
		}
		mop->slot = slot;
		fs->slot_busy[slot] = true;
		mop_begin_fill(mop);
		goto out;
	}
	mop = mop_new(fs, op, MOP_READD, op->s1);
	if (mop == NULL) {
		dnv_api_done(op, -ENOMEM, "out of memory");
		goto out;
	}
	mop_probe(mop);
out:
	fs_leave(fs);
}

static void
replace_leg_owner(struct dnv_mirror *m, struct dnv_api_op *op)
{
	struct dnv_fill_state *fs = fill_state(m);
	struct dnv_fill_mop *mop;
	char err[256];
	int rc, x, slot;

	rc = fill_check_accepting(m, fs, err, sizeof(err));
	if (rc != 0) {
		dnv_api_done(op, rc, "%s", err);
		return;
	}
	fs_enter(fs);
	x = dnv_mirror_find_leg(m, op->s1);
	if (x < 0) {
		dnv_api_done(op, -ENOENT, "mirror %s has no leg %s", m->name, op->s1);
		goto out;
	}
	if (m->legs[x].state != DNV_LEG_HEALTHY && m->legs[x].state != DNV_LEG_OUT) {
		dnv_api_done(op, -EBUSY, "the old leg (slot %d) is %s", x, leg_state_str(m->legs[x].state));
		goto out;
	}
	if (fs->slot_busy[x] || fs->fill[x].active) {
		dnv_api_done(op, -EBUSY, "a membership change of slot %d is in progress", x);
		goto out;
	}
	if (fs->replace != NULL) {
		dnv_api_done(op, -EBUSY, "a replace is already running");
		goto out;
	}
	if (find_attached_by_name(m, op->s2) >= 0) {
		dnv_api_done(op, -EEXIST, "bdev %s is already a leg of mirror %s", op->s2, m->name);
		goto out;
	}
	slot = find_free_slot(fs);
	if (slot < 0) {
		dnv_api_done(op, -ENOSPC, "mirror %s has no empty slot for the new leg", m->name);
		goto out;
	}
	mop = mop_new(fs, op, MOP_REPLACE, op->s2);
	if (mop == NULL) {
		dnv_api_done(op, -ENOMEM, "out of memory");
		goto out;
	}
	mop->slot = slot;
	mop->old_slot = x;
	mop->deadline_s = (uint32_t)op->u1;
	/* DESIGN_ISSUES 22: the new leg's probe, refusal and zeroing are add's (9.4) */
	mop->wipe = op->b1;
	fs->slot_busy[slot] = true;
	/* DESIGN 9.6 step 1: add Y as in 9.4; X stays and receives every write. */
	mop_probe(mop);
out:
	fs_leave(fs);
}

static void
remove_leg_owner(struct dnv_mirror *m, struct dnv_api_op *op)
{
	struct dnv_fill_state *fs = fill_state(m);
	char err[256];
	int rc, slot;

	rc = fill_check_accepting(m, fs, err, sizeof(err));
	if (rc != 0) {
		dnv_api_done(op, rc, "%s", err);
		return;
	}
	fs_enter(fs);
	slot = dnv_mirror_find_leg(m, op->s1);
	if (slot < 0) {
		dnv_api_done(op, -ENOENT, "mirror %s has no leg %s", m->name, op->s1);
		goto out;
	}
	rc = remove_begin(fs, (uint8_t)slot, op, RM_API, err, sizeof(err));
	if (rc != 0) {
		dnv_api_done(op, rc, "%s", err);
	}
out:
	fs_leave(fs);
}

static void
fail_leg_owner(struct dnv_mirror *m, struct dnv_api_op *op)
{
	struct dnv_fill_state *fs = fill_state(m);
	struct dnv_fill_ticket *t;
	struct dnv_mirror_leg *leg;
	char err[256];
	int rc, slot, outcome;

	rc = fill_check_accepting(m, fs, err, sizeof(err));
	if (rc != 0) {
		dnv_api_done(op, rc, "%s", err);
		return;
	}
	fs_enter(fs);
	slot = dnv_mirror_find_leg(m, op->s1);
	if (slot < 0) {
		dnv_api_done(op, -ENOENT, "mirror %s has no leg %s", m->name, op->s1);
		goto out;
	}
	leg = &m->legs[slot];
	switch (leg->state) {
	case DNV_LEG_OUT:
		dnv_api_done(op, 0, "slot %d is already out", slot);
		goto out;
	case DNV_LEG_FILLING:
		/* Stop its fill; it was never healthy, so no superblock is needed. */
		fill_leg_down(fs, (uint8_t)slot, DNV_FAIL_RPC, 0, 0, true);
		dnv_api_done(op, 0, "slot %d: fill stopped, the leg is out", slot);
		goto out;
	case DNV_LEG_FAILING:
		break;
	case DNV_LEG_HEALTHY:
		/* DESIGN 9.1 through the owner's single exclusion path. */
		outcome = dnv_owner_fail_leg(m, (uint8_t)slot, DNV_FAIL_RPC, 0, 0, DNV_NO_REGION, NULL);
		if (outcome == DNV_FAIL_OUTCOME_REFUSED) {
			dnv_api_done(op, -EBUSY, "slot %d is the last healthy leg; it is never failed", slot);
			goto out;
		}
		/* DESIGN 8.4 (owner.c normally does this; it is idempotent). */
		if (m->resync_active && m->resync_source == slot &&
		    !(healthy_mask(m) & (1u << slot))) {
			dnv_resync_source_lost(m, (uint8_t)slot);
		}
		break;
	case DNV_LEG_REMOVED:
		dnv_api_done(op, -EBUSY, "slot %d is being removed", slot);
		goto out;
	default:
		dnv_api_done(op, -ENOENT, "slot %d is empty", slot);
		goto out;
	}
#ifdef DNV_MUTANT_NO_EXCLUDE_SB
	/* MUTANT NO_EXCLUDE_SB (breaks DESIGN 9.1 step 3): answered at once;
	 * no exclusion superblock is requested here either. */
	dnv_api_done(op, 0, "slot %d is out (no exclusion superblock)", slot);
	goto out;
#endif
	/* Answer once the exclusion superblock is durable. */
	t = ticket_new(fs, TK_FAIL, (uint8_t)slot, op);
	if (t == NULL) {
		dnv_api_done(op, 0, "slot %d is being excluded", slot);
		goto out;
	}
	dnv_sbw_request(m, ticket_cb, t);
out:
	fs_leave(fs);
}

static void
set_data_regions_owner(struct dnv_mirror *m, struct dnv_api_op *op)
{
	struct dnv_fill_state *fs = fill_state(m);
	uint64_t token = op->u1, count = op->u2, k, before, after, ndata, need;
	const uint8_t *bytes = op->data;
	struct dnv_bitmap *bm;

	if (fs == NULL) {
		dnv_api_done(op, -ENODEV, "mirror %s is not set up", m->name);
		return;
	}
	if (fs_quit(fs)) {
		dnv_api_done(op, -EBUSY, "mirror %s is not running", m->name);
		return;
	}
	if (count != m->region_count) {
		dnv_api_done(op, -EINVAL, "region_count %" PRIu64 " does not match the mirror's %" PRIu64,
			     count, m->region_count);
		return;
	}
	/* The RPC passes the decoded length, which may be padded past
	 * ceil(region_count / 8); bytes past that are ignored. */
	need = (count + 7) / 8;
	if (bytes == NULL || op->data_len < need) {
		dnv_api_done(op, -EINVAL, "the bitmap has %zu bytes, %" PRIu64 " expected", op->data_len,
			     need);
		return;
	}
	if (token != 0 && (!m->data_wanted || token != m->data_token)) {
		if (m->data_wanted) {
			dnv_api_done(op, -ESTALE, "token %" PRIu64 " is stale; the current request is %" PRIu64,
				     token, m->data_token);
		} else {
			dnv_api_done(op, -ESTALE, "token %" PRIu64 " is stale; no data bitmap is wanted", token);
		}
		return;
	}
	bm = dnv_bitmap_alloc(count);
	if (bm == NULL) {
		dnv_api_done(op, -ENOMEM, "out of memory");
		return;
	}
	/* bit i = byte i/8, bit i%8 (LSB first). */
	for (k = 0; k < need; k++) {
		bm->words[k / 8] |= (uint64_t)bytes[k] << (8 * (k % 8));
	}
	if (count % 64 != 0) {
		bm->words[bm->nwords - 1] &= (1ULL << (count % 64)) - 1;
	}
	ndata = dnv_bitmap_count(bm);
	fs_enter(fs);
	if (token == 0) {
		/* DESIGN 8.2: regions without data leave the unverified map (only
		 * the owner sets that map, so the AND loses no mark;
		 * DESIGN_ISSUES.md 7). failmark is never narrowed. */
		before = m->unverified != NULL ? dnv_bitmap_count(m->unverified) : 0;
		if (m->unverified != NULL) {
			dnv_bitmap_and(m->unverified, bm);
		}
		after = m->unverified != NULL ? dnv_bitmap_count(m->unverified) : 0;
		dnv_bitmap_free(m->data_bitmap);
		m->data_bitmap = bm;
		SPDK_NOTICELOG("mirror %s: data bitmap: %" PRIu64 " of %" PRIu64 " regions hold data; "
			       "unverified %" PRIu64 " -> %" PRIu64 "\n", m->name, ndata, count, before, after);
		dnv_api_done(op, 0, "%" PRIu64 " regions hold data; unverified %" PRIu64 " -> %" PRIu64,
			     ndata, before, after);
	} else {
		/* DESIGN 9.2 step 3: the answer to the current request. */
		fill_answer_bitmap(fs, bm);
		dnv_bitmap_free(m->data_bitmap);
		m->data_bitmap = bm;
		dnv_api_done(op, 0, "token %" PRIu64 ": %" PRIu64 " regions hold data", token, ndata);
	}
	fs_leave(fs);
}

static void
scrub_owner(struct dnv_mirror *m, struct dnv_api_op *op)
{
	struct dnv_fill_state *fs = fill_state(m);
	enum dnv_scrub_action action = (enum dnv_scrub_action)op->u1;
	struct dnv_loop *l;
	uint64_t *list = NULL;
	uint32_t n = 0, i;
	char err[256];
	int rc;

	if (action == DNV_SCRUB_STOP) {
		if (fs == NULL || !fs->scrub.active) {
			dnv_api_done(op, 0, "no scrub is running");
			return;
		}
		if (fs->scrub_stop_op != NULL) {
			dnv_api_done(op, 0, "the scrub is stopping");
			return;
		}
		fs_enter(fs);
		fs->scrub_stop_op = op;		/* answered when the loop ends */
		fs->scrub.stop_req = true;
		loop_wake(&fs->scrub);
		fs_leave(fs);
		return;
	}
	rc = fill_check_accepting(m, fs, err, sizeof(err));
	if (rc != 0) {
		dnv_api_done(op, rc, "%s", err);
		return;
	}
	l = &fs->scrub;
	if (l->active) {
		dnv_api_done(op, -EBUSY, "a scrub is already running");
		return;
	}
	if (action == DNV_SCRUB_REPAIR) {
		const uint64_t *given = op->data;
		uint32_t ngiven = (uint32_t)(op->data_len / sizeof(uint64_t));

		if (ngiven == 0) {
			/* No list: the regions the last scrub recorded. */
			given = m->scrub_recorded;
			ngiven = m->scrub_nrecorded;
		}
		if (ngiven == 0) {
			dnv_api_done(op, 0, "nothing to repair");
			return;
		}
		list = calloc(ngiven, sizeof(*list));
		if (list == NULL) {
			dnv_api_done(op, -ENOMEM, "out of memory");
			return;
		}
		for (i = 0; i < ngiven; i++) {
			if (given[i] >= m->region_count) {
				free(list);
				dnv_api_done(op, -EINVAL, "region %" PRIu64 " is out of range (%" PRIu64 " regions)",
					     given[i], m->region_count);
				return;
			}
			list[n++] = given[i];
		}
	} else if (action != DNV_SCRUB_START) {
		dnv_api_done(op, -EINVAL, "unknown scrub action");
		return;
	}
	fs_enter(fs);
	loop_reset(l);
	fs->scrub_has_rate = op->b1;
	fs->scrub_rate_mib_s = op->u2;
	memset(&fs->srate, 0, sizeof(fs->srate));
	m->scrub_active = true;
	m->scrub_done = 0;
	if (action == DNV_SCRUB_REPAIR) {
		fs->scrub_repair = true;
		fs->repair_list = list;
		fs->repair_n = n;
		fs->repair_i = 0;
		m->scrub_total = n;
		dnv_api_done(op, 0, "repair of %u regions started", n);
	} else {
		fs->scrub_repair = false;
		m->scrub_total = m->data_bitmap != NULL ? dnv_bitmap_count(m->data_bitmap) : m->region_count;
		m->scrub_mismatches = 0;
		m->scrub_nrecorded = 0;
		dnv_api_done(op, 0, "scrub of %" PRIu64 " regions started", m->scrub_total);
	}
	l->active = true;
	l->state = LS_PICK;
	loop_run(l);
	fs_leave(fs);
}

/* ------------------------------------------------------------------ */
/* API, app thread                                                     */
/* ------------------------------------------------------------------ */

struct dnv_fill_api_args {
	const char	*s1;
	const char	*s2;
	uint64_t	u1;
	uint64_t	u2;
	bool		b1;
	bool		b2;
	void		*data;
	size_t		data_len;
	bool		data_taken;
};

static void
api_fill(struct dnv_api_op *op, void *ctx)
{
	struct dnv_fill_api_args *a = ctx;

	if (a->s1 != NULL) {
		snprintf(op->s1, sizeof(op->s1), "%s", a->s1);
	}
	if (a->s2 != NULL) {
		snprintf(op->s2, sizeof(op->s2), "%s", a->s2);
	}
	op->u1 = a->u1;
	op->u2 = a->u2;
	op->b1 = a->b1;
	op->b2 = a->b2;
	op->data = a->data;
	op->data_len = a->data_len;
	a->data_taken = true;
}

static bool
api_str_ok(const char *s)
{
	return s != NULL && s[0] != '\0' && strnlen(s, DNV_MAX_NAME) < DNV_MAX_NAME;
}

static void
api_run(const char *name, dnv_api_owner_fn fn, dnv_api_cb cb, void *cb_arg,
	struct dnv_fill_api_args *a)
{
	if (!api_str_ok(name)) {
		free(a->data);
		cb(cb_arg, -EINVAL, "invalid mirror name");
		return;
	}
	dnv_api_dispatch(name, fn, cb, cb_arg, api_fill, a);
	if (!a->data_taken) {
		free(a->data);
	}
}

void
dnv_api_add_leg(const char *name, const char *bdev, bool wipe, dnv_api_cb cb, void *cb_arg)
{
	struct dnv_fill_api_args a = { .s1 = bdev, .b1 = wipe };

	if (!api_str_ok(bdev)) {
		cb(cb_arg, -EINVAL, "invalid bdev name");
		return;
	}
	api_run(name, add_leg_owner, cb, cb_arg, &a);
}

void
dnv_api_readd_leg(const char *name, const char *bdev, dnv_api_cb cb, void *cb_arg)
{
	struct dnv_fill_api_args a = { .s1 = bdev };

	if (!api_str_ok(bdev)) {
		cb(cb_arg, -EINVAL, "invalid bdev name");
		return;
	}
	api_run(name, readd_leg_owner, cb, cb_arg, &a);
}

void
dnv_api_replace_leg(const char *name, const char *old_leg, const char *new_bdev,
		    uint32_t deadline_s, bool wipe, dnv_api_cb cb, void *cb_arg)
{
	struct dnv_fill_api_args a = { .s1 = old_leg, .s2 = new_bdev, .u1 = deadline_s, .b1 = wipe };

	if (!api_str_ok(old_leg) || !api_str_ok(new_bdev)) {
		cb(cb_arg, -EINVAL, "invalid leg or bdev name");
		return;
	}
	api_run(name, replace_leg_owner, cb, cb_arg, &a);
}

void
dnv_api_remove_leg(const char *name, const char *leg, dnv_api_cb cb, void *cb_arg)
{
	struct dnv_fill_api_args a = { .s1 = leg };

	if (!api_str_ok(leg)) {
		cb(cb_arg, -EINVAL, "invalid leg name");
		return;
	}
	api_run(name, remove_leg_owner, cb, cb_arg, &a);
}

void
dnv_api_fail_leg(const char *name, const char *leg, dnv_api_cb cb, void *cb_arg)
{
	struct dnv_fill_api_args a = { .s1 = leg };

	if (!api_str_ok(leg)) {
		cb(cb_arg, -EINVAL, "invalid leg name");
		return;
	}
	api_run(name, fail_leg_owner, cb, cb_arg, &a);
}

void
dnv_api_set_data_regions(const char *name, uint64_t token, uint64_t region_count,
			 const uint8_t *bitmap, size_t bitmap_len, dnv_api_cb cb, void *cb_arg)
{
	struct dnv_fill_api_args a = { .u1 = token, .u2 = region_count };

	if (bitmap == NULL || bitmap_len == 0) {
		cb(cb_arg, -EINVAL, "empty bitmap");
		return;
	}
	a.data = malloc(bitmap_len);
	if (a.data == NULL) {
		cb(cb_arg, -ENOMEM, "out of memory");
		return;
	}
	memcpy(a.data, bitmap, bitmap_len);
	a.data_len = bitmap_len;
	api_run(name, set_data_regions_owner, cb, cb_arg, &a);
}

void
dnv_api_scrub(const char *name, enum dnv_scrub_action action, bool has_rate,
	      uint64_t rate_mib_s, const uint64_t *regions, uint32_t nregions,
	      dnv_api_cb cb, void *cb_arg)
{
	struct dnv_fill_api_args a = { .u1 = (uint64_t)action, .b1 = has_rate, .u2 = rate_mib_s };

	if (action != DNV_SCRUB_START && action != DNV_SCRUB_STOP && action != DNV_SCRUB_REPAIR) {
		cb(cb_arg, -EINVAL, "unknown scrub action");
		return;
	}
	if (regions != NULL && nregions != 0) {
		a.data = calloc(nregions, sizeof(uint64_t));
		if (a.data == NULL) {
			cb(cb_arg, -ENOMEM, "out of memory");
			return;
		}
		memcpy(a.data, regions, (size_t)nregions * sizeof(uint64_t));
		a.data_len = (size_t)nregions * sizeof(uint64_t);
	}
	api_run(name, scrub_owner, cb, cb_arg, &a);
}
