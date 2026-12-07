/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_mirror IO path: the bdev entry points, the mirror IO channels, leg IO
 * submission and tracking, the deadline poller and parked host IO
 * (DESIGN 5.1-5.10 and 14; ARCHITECTURE.md "Leg IO", "Leg-set word, epochs,
 * buckets", "Unverified regions", "Writes", "Reads", "Reset from above").
 *
 * Host IO
 *  - Every host bdev_io carries a struct dnv_host_io in its driver context.
 *    READ and WRITE arrive split at region boundaries by the bdev layer
 *    (core.c sets optimal_io_boundary = region_blocks and
 *    split_on_optimal_io_boundary, DESIGN 5.1); each is one piece, the one
 *    embedded in the context. WRITE_ZEROES and UNMAP are cut here at region
 *    boundaries (DESIGN 5.1, 5.4): the first piece is the embedded one, more
 *    come from calloc, at most DNV_MULTI_MAX_INFLIGHT in flight; the parent
 *    completes when every piece ended and fails if any piece failed.
 *  - m->pieces_inflight counts every admitted host IO (a READ or WRITE
 *    piece, or a WRITE_ZEROES/UNMAP parent with all its pieces) until it
 *    completed upward. It is counted BEFORE the run state is read (both
 *    SEQ_CST), the handshake of DESIGN 14 rule 1: stop/delete store the run
 *    state, then wait for the count, so no IO slips past the check unseen.
 *
 * Write pieces (DESIGN 5.2), one region R:
 *    admit -> epoch count -> bucket write count -> barrier? (undo both,
 *    park_barrier) -> leg-set word -> mark R in the todo of every out leg
 *    that has one -> leg IO to every healthy and filling leg -> every leg
 *    IO ended -> decide (ARCHITECTURE.md "Writes").
 * Read pieces (DESIGN 5.3):
 *    admit -> bucket read count -> EQUALIZE barrier? (undo, park_barrier)
 *    -> unverified? (undo, park_equalize, equalize request) -> leg IO to
 *    the least busy healthy leg with a channel -> on failure report and
 *    retry on an untried healthy leg.
 *
 * Every list and counter of a struct dnv_mirror_channel is touched only on
 * the channel's thread. Cross-thread state is in struct dnv_mirror and is
 * accessed with __atomic builtins only (DESIGN 14).
 */

#include "dnv_mirror_internal.h"

#include "spdk/likely.h"
#include "spdk/string.h"

/* WRITE_ZEROES / UNMAP pieces of one parent in flight at once (DESIGN 5.1). */
#define DNV_MULTI_MAX_INFLIGHT	8
/* Poll period of a RESET waiting for the IO in flight (DESIGN 5.5). */
#define DNV_RESET_POLL_US	1000
/* A read parked on an unverified region asks again after this long. */
#define DNV_EQ_REREQUEST_MS	100
/* Iteration contexts kept aside for when calloc fails. */
#define DNV_ITER_POOL		16

#define DNV_SLOT_BIT(s)		((uint8_t)(1u << (s)))

#define DNV_CNT_INC(m, field)	__atomic_fetch_add(&(m)->cnt.field, 1, __ATOMIC_RELAXED)

enum dnv_piece_kind {
	DNV_PK_READ = 0,
	DNV_PK_WRITE,
	DNV_PK_WRITE_ZEROES,
	DNV_PK_UNMAP,
};

/* Which list of the channel a piece is parked on. */
enum dnv_piece_park {
	DNV_PARK_NONE = 0,
	DNV_PARK_BARRIER,	/* ch->park_barrier: a bucket barrier stopped it */
	DNV_PARK_DURABLE,	/* ch->park_durable: owner replies / durable generation */
	DNV_PARK_EQUALIZE,	/* ch->park_equalize: read of an unverified region */
};

/*
 * Per target leg of a piece. The leg IO and the failure report of a slot
 * never live at the same time: a report is built only after that slot's leg
 * IO has completed (its callback has run and io.c no longer references the
 * legio), so they share the memory and keep the bdev_io context small.
 */
union dnv_piece_leg {
	struct dnv_legio	lio;
	struct dnv_fail_report	rep;
};

struct dnv_host_io;

struct dnv_piece {
	struct dnv_host_io		*hio;
	struct dnv_mirror_channel	*ch;
	uint8_t				kind;		/* enum dnv_piece_kind */
	uint8_t				park;		/* enum dnv_piece_park */
	bool				wcounted;	/* holds its epoch count and bucket write count */
	bool				rcounted;	/* holds its bucket read count */
	bool				cancel;		/* freeze/delete: fail once the replies are in */
	bool				refused;	/* an owner reply said REFUSED */
	uint8_t				healthy_t;	/* healthy targets (from the leg-set word) */
	uint8_t				filling_t;	/* filling targets */
	uint8_t				failed_h;	/* healthy targets whose leg IO failed */
	uint8_t				pending;	/* leg IOs not yet ended */
	uint8_t				nreplies;	/* owner replies still expected */
	uint8_t				tried;		/* reads: legs already tried */
	uint8_t				epoch_parity;	/* epoch_count[] slot it is counted in */
	uint32_t			bucket;
	uint64_t			region;
	uint64_t			offset_blocks;	/* mirror block */
	uint64_t			num_blocks;
	uint64_t			decided_gen;	/* decided generation it saw (5.2 step 3) */
	uint64_t			need_gen;	/* generation that must be durable */
	uint64_t			park_tick;	/* equalize park: last request */
	TAILQ_ENTRY(dnv_piece)		link;
	union dnv_piece_leg		leg[DNV_MIRROR_MAX_SLOTS];
};

/* The bdev_io driver context (dnv_io_get_ctx_size). */
struct dnv_host_io {
	struct spdk_bdev_io		*bdev_io;
	struct dnv_mirror_channel	*ch;
	bool				failed;		/* multi: a piece failed */
	bool				in_pump;	/* multi: dnv_multi_pump is on the stack */
	bool				embedded_busy;	/* multi: the embedded piece is in use */
	uint32_t			pieces_out;	/* multi: pieces admitted, not ended */
	uint64_t			next_block;	/* multi: next mirror block to cut */
	uint64_t			end_block;	/* multi: end of the range */
	struct spdk_poller		*reset_poller;	/* RESET */
	struct dnv_piece		piece;
};

/* Context of one spdk_for_each_channel() over the mirror's channels. */
struct dnv_ch_iter {
	struct dnv_mirror		*m;
	uint8_t				slot;
	bool				from_pool;
	dnv_ch_leg_cb			leg_cb;
	void				(*m_cb)(struct dnv_mirror *m, void *arg);
	void				*arg;
	/* detach only: this iteration's iterator while it waits on a channel,
	 * and other detaches of the same slot waiting on that same channel. */
	struct spdk_io_channel_iter	*cur;
	struct dnv_ch_iter		*chain;
};

/* A deferred call, when the message pool is exhausted. */
struct dnv_deferred {
	spdk_msg_fn			fn;
	void				*arg;
	struct spdk_poller		*poller;
};

static struct dnv_ch_iter g_dnv_iter_pool[DNV_ITER_POOL];
static int g_dnv_iter_pool_used[DNV_ITER_POOL];

static void dnv_legio_done(struct spdk_bdev_io *bdev_io, bool success, void *cb_arg);
static void dnv_legio_io_wait_cb(void *arg);
static void dnv_ch_leg_detach_check(struct dnv_mirror_channel *ch, uint8_t slot);
static void dnv_wpiece_try(struct dnv_piece *p);
static void dnv_rpiece_try(struct dnv_piece *p);
static void dnv_rpiece_issue(struct dnv_piece *p);
static void dnv_piece_finish(struct dnv_piece *p, bool success);
static void dnv_multi_pump(struct dnv_host_io *hio);

/* ------------------------------------------------------------------ */
/* Small helpers                                                       */
/* ------------------------------------------------------------------ */

static inline const char *
dnv_mname(const struct dnv_mirror *m)
{
	return m->name != NULL ? m->name : "?";
}

static int
dnv_deferred_poll(void *ctx)
{
	struct dnv_deferred *d = ctx;
	spdk_msg_fn fn = d->fn;
	void *arg = d->arg;

	spdk_poller_unregister(&d->poller);
	free(d);
	fn(arg);
	return SPDK_POLLER_BUSY;
}

/*
 * Run fn(arg) later on the current thread. A message is the normal way; if
 * the message pool is exhausted, a one-shot poller; if even that cannot be
 * allocated, fn runs now (logged: the process is out of memory and a lost
 * completion would hang IO forever).
 */
static void
dnv_defer(spdk_msg_fn fn, void *arg)
{
	struct dnv_deferred *d;
	int rc;

	rc = spdk_thread_send_msg(spdk_get_thread(), fn, arg);
	if (spdk_likely(rc == 0)) {
		return;
	}
	d = calloc(1, sizeof(*d));
	if (d != NULL) {
		d->fn = fn;
		d->arg = arg;
		d->poller = SPDK_POLLER_REGISTER(dnv_deferred_poll, d, 0);
		if (d->poller != NULL) {
			return;
		}
		free(d);
	}
	SPDK_ERRLOG("cannot defer a call (%s); running it now\n", spdk_strerror(-rc));
	fn(arg);
}

static uint8_t
dnv_popcount8(uint8_t v)
{
	return (uint8_t)__builtin_popcount(v);
}

/*
 * A leg's descriptor as a channel thread sees it. The owner opens it and
 * stores leg->desc on its own thread; channel threads load it with ACQUIRE
 * so that they see what spdk_bdev_open_ext initialized, also for a slot
 * whose ch_detaching was never set (review finding
 * leg-desc-published-without-release; pairs with the RELEASE store of the
 * pointer in core.c's dnv_leg_install). Leg IO uses it only while this
 * channel holds a channel of the leg, so the descriptor cannot be closed
 * meanwhile (dnv_leg_close comes only after dnv_ch_detach_leg).
 */
static inline struct spdk_bdev_desc *
dnv_leg_desc(struct dnv_mirror *m, uint8_t slot)
{
	return __atomic_load_n(&m->legs[slot].desc, __ATOMIC_ACQUIRE);
}

/* A region "is unverified" when it is set in either map (ARCHITECTURE.md
 * "Unverified regions"). Channels only read m->unverified. */
static bool
dnv_region_unverified(struct dnv_mirror *m, uint64_t region)
{
	struct dnv_bitmap *u = __atomic_load_n(&m->unverified, __ATOMIC_ACQUIRE);
	struct dnv_bitmap *f = __atomic_load_n(&m->failmark, __ATOMIC_ACQUIRE);

	if (u != NULL && region < u->nbits && dnv_bitmap_test(u, region)) {
		return true;
	}
	if (f != NULL && region < f->nbits && dnv_bitmap_test(f, region)) {
		return true;
	}
	return false;
}

/* Set bit R in a leg's todo bitmap if it has one (14 rules 3 and 5: the
 * pointer is loaded with ACQUIRE after the ACQUIRE load of the leg-set
 * word; channels only ever set bits). The caller holds its epoch and
 * bucket counts, so the owner cannot free the bitmap meanwhile. */
static void
dnv_todo_mark(struct dnv_mirror *m, uint8_t slot, uint64_t region)
{
	struct dnv_bitmap *todo = __atomic_load_n(&m->legs[slot].todo, __ATOMIC_ACQUIRE);

	if (todo != NULL && region < todo->nbits) {
		dnv_bitmap_set_atomic(todo, region);
	}
}

/* A fire-and-forget failure report. no_exclude: status only, the owner must
 * not fail the leg (DESIGN 5.2 step 8). */
static void
dnv_report_ff(struct dnv_mirror *m, uint8_t slot, enum dnv_fail_reason reason, int sct, int sc,
	      uint64_t region, bool no_exclude)
{
	struct dnv_fail_report *rep;

	rep = dnv_fail_report_alloc(m, slot, reason, sct, sc, region);
	if (rep == NULL) {
		SPDK_ERRLOG("mirror %s: no memory for a failure report (slot %u, %s, region %" PRIu64 ")\n",
			    dnv_mname(m), slot, dnv_fail_reason_str(reason), region);
		return;
	}
	rep->no_exclude = no_exclude;
	dnv_owner_report_failure(rep);
}

/* ------------------------------------------------------------------ */
/* Leg IO (DESIGN 5.7, 5.8, 5.10; ARCHITECTURE.md "Leg IO")            */
/* ------------------------------------------------------------------ */

static void
dnv_legio_fail_msg(void *arg)
{
	struct dnv_legio *lio = arg;

	lio->cb(lio, false);
}

/* Never call cb synchronously from dnv_legio_submit (header contract). */
static void
dnv_legio_fail_async(struct dnv_legio *lio)
{
	dnv_defer(dnv_legio_fail_msg, lio);
}

static void
dnv_legio_track(struct dnv_ch_leg *cl, struct dnv_legio *lio)
{
	/* Submit order, head = oldest: the deadline poller looks at the head. */
	lio->submit_tick = spdk_get_ticks();
	lio->tracked = true;
	TAILQ_INSERT_TAIL(&cl->inflight, lio, link);
}

static void
dnv_legio_untrack(struct dnv_ch_leg *cl, struct dnv_legio *lio)
{
	if (lio->tracked) {
		TAILQ_REMOVE(&cl->inflight, lio, link);
		lio->tracked = false;
	}
}

static int
dnv_legio_issue(struct dnv_mirror *m, struct dnv_ch_leg *cl, struct dnv_legio *lio)
{
	/* The descriptor stays open while this channel holds a channel of the
	 * leg: it is closed only after dnv_ch_detach_leg put every one. */
	struct spdk_bdev_desc *desc = dnv_leg_desc(m, lio->slot);
	struct iovec *iovs = lio->iovs != NULL ? lio->iovs : &lio->iov;
	int iovcnt = lio->iovs != NULL ? lio->iovcnt : 1;

	switch (lio->op) {
	case DNV_LEGIO_READ:
		return spdk_bdev_readv_blocks(desc, cl->ch, iovs, iovcnt, lio->offset_blocks,
					      lio->num_blocks, dnv_legio_done, lio);
	case DNV_LEGIO_WRITE:
		return spdk_bdev_writev_blocks(desc, cl->ch, iovs, iovcnt, lio->offset_blocks,
					       lio->num_blocks, dnv_legio_done, lio);
	case DNV_LEGIO_WRITE_ZEROES:
		return spdk_bdev_write_zeroes_blocks(desc, cl->ch, lio->offset_blocks, lio->num_blocks,
						     dnv_legio_done, lio);
	case DNV_LEGIO_UNMAP:
		return spdk_bdev_unmap_blocks(desc, cl->ch, lio->offset_blocks, lio->num_blocks,
					      dnv_legio_done, lio);
	default:
		return -EINVAL;
	}
}

static void
dnv_legio_retry_msg(void *arg)
{
	dnv_legio_io_wait_cb(arg);
}

/*
 * Submit lio through cl; lio is already counted in cl->n_inflight (so a
 * detach of the leg waits for it, also while it waits for a bdev_io).
 */
static void
dnv_legio_start(struct dnv_mirror_channel *ch, struct dnv_ch_leg *cl, struct dnv_legio *lio)
{
	struct dnv_mirror *m = ch->m;
	int rc;

	/* Tracked before the submit, in case a completion ever runs inside it. */
	dnv_legio_track(cl, lio);
	rc = dnv_legio_issue(m, cl, lio);
	if (spdk_likely(rc == 0)) {
		return;
	}
	dnv_legio_untrack(cl, lio);

	if (rc == -ENOMEM) {
		/* DESIGN 5.8: spdk_bdev_queue_io_wait right after the -ENOMEM
		 * (bdev.h: it must be called immediately after the failure). */
		lio->wait.bdev = spdk_bdev_desc_get_bdev(dnv_leg_desc(m, lio->slot));
		lio->wait.cb_fn = dnv_legio_io_wait_cb;
		lio->wait.cb_arg = lio;
		lio->wait.dep_unblock = false;
		rc = spdk_bdev_queue_io_wait(lio->wait.bdev, cl->ch, &lio->wait);
		if (rc == 0) {
			return;
		}
		/* Only when a bdev_io is cached on this thread after all (e.g. this
		 * runs from an io_wait callback): try again from a message. */
		SPDK_DEBUGLOG(dnv_mirror, "mirror %s: slot %u: io_wait refused (%d), retrying later\n",
			      dnv_mname(m), lio->slot, rc);
		dnv_defer(dnv_legio_retry_msg, lio);
		return;
	}

	SPDK_ERRLOG("mirror %s: slot %u: leg IO submit failed: %s\n", dnv_mname(m), lio->slot,
		    spdk_strerror(-rc));
	__atomic_fetch_add(&m->legs[lio->slot].errors, 1, __ATOMIC_RELAXED);
	assert(cl->n_inflight > 0);
	cl->n_inflight--;
	dnv_ch_leg_detach_check(ch, lio->slot);
	dnv_legio_fail_async(lio);
}

/* A bdev_io became available (or a deferred retry): submit again. Runs
 * from spdk_bdev_free_io() of some other IO of this thread, so failures
 * are delivered through a message, never from here. */
static void
dnv_legio_io_wait_cb(void *arg)
{
	struct dnv_legio *lio = arg;
	struct dnv_mirror_channel *ch = lio->ch;
	struct dnv_ch_leg *cl = &ch->legs[lio->slot];

#ifdef DNV_MUTANT_NO_FREEZE_GUARD
	/* MUTANT NO_FREEZE_GUARD (breaks DESIGN 11.3): the write guard of the
	 * io_wait retry is gone too; only a leg going away fails the IO. */
	if (cl->ch == NULL || cl->detaching) {
#else
	if (cl->ch == NULL || cl->detaching ||
	    (lio->op != DNV_LEGIO_READ && dnv_writes_forbidden(ch->m))) {
#endif
		/* The leg is going away, or the mirror froze (or is deleting or
		 * stopped) while this IO waited (11.3: nothing more is written). */
		assert(cl->n_inflight > 0);
		cl->n_inflight--;
		dnv_ch_leg_detach_check(ch, lio->slot);
		dnv_legio_fail_async(lio);
		return;
	}
	dnv_legio_start(ch, cl, lio);
}

void
dnv_legio_submit(struct dnv_mirror_channel *ch, struct dnv_legio *lio)
{
	struct dnv_mirror *m = ch->m;
	struct dnv_ch_leg *cl;

	lio->ch = ch;
	lio->sct = 0;
	lio->sc = 0;
	lio->nochannel = false;
	lio->tracked = false;

	if (spdk_unlikely(lio->slot >= DNV_MIRROR_MAX_SLOTS || lio->op > DNV_LEGIO_UNMAP ||
			  lio->cb == NULL)) {
		SPDK_ERRLOG("mirror %s: bad leg IO (slot %u, op %u)\n", dnv_mname(m), lio->slot, lio->op);
		assert(false);
		if (lio->cb != NULL) {
			if (lio->slot >= DNV_MIRROR_MAX_SLOTS) {
				/* Keep a callback that indexes by slot in bounds. */
				lio->slot = 0;
			}
			dnv_legio_fail_async(lio);
		}
		return;
	}

	/* DESIGN 11.3, 10 step 5: a frozen, deleting or stopped mirror writes
	 * nothing, not even a superblock. This is the module's single write
	 * guard (dnv_writes_forbidden includes STOPPED). */
#ifdef DNV_MUTANT_NO_FREEZE_GUARD
	/* MUTANT NO_FREEZE_GUARD (breaks DESIGN 11.3): no write guard here; a
	 * frozen, deleting or stopped mirror's leg writes are submitted. */
#else
	if (lio->op != DNV_LEGIO_READ && dnv_writes_forbidden(m)) {
		dnv_legio_fail_async(lio);
		return;
	}
#endif

	cl = &ch->legs[lio->slot];
	if (cl->ch == NULL) {
		/* DESIGN 5.9: no channel for this leg on this thread. */
		lio->nochannel = true;
		dnv_legio_fail_async(lio);
		return;
	}
	if (cl->detaching) {
		/* dnv_ch_detach_leg: new leg IO to the slot fails at once. */
		dnv_legio_fail_async(lio);
		return;
	}

	cl->n_inflight++;
	dnv_legio_start(ch, cl, lio);
}

static void
dnv_legio_done(struct spdk_bdev_io *bdev_io, bool success, void *cb_arg)
{
	struct dnv_legio *lio = cb_arg;
	struct dnv_mirror_channel *ch = lio->ch;
	struct dnv_mirror *m = ch->m;
	struct dnv_mirror_leg *leg = &m->legs[lio->slot];
	struct dnv_ch_leg *cl = &ch->legs[lio->slot];

	__atomic_fetch_add(&leg->ios, 1, __ATOMIC_RELAXED);
	if (spdk_likely(success)) {
		/* DESIGN 11.1, 14 rule 7: plain atomic store of the tick count. */
		__atomic_store_n(&leg->last_contact, spdk_get_ticks(), __ATOMIC_RELAXED);
	} else {
		uint32_t cdw0 = 0;
		int sct = 0, sc = 0;

		/* DESIGN 5.10: the status is for the report only. */
		spdk_bdev_io_get_nvme_status(bdev_io, &cdw0, &sct, &sc);
		lio->sct = sct;
		lio->sc = sc;
		__atomic_fetch_add(&leg->errors, 1, __ATOMIC_RELAXED);
		SPDK_DEBUGLOG(dnv_mirror, "mirror %s: slot %u: leg IO op %u failed (sct %d sc %d)\n",
			      dnv_mname(m), lio->slot, lio->op, sct, sc);
	}

	/* Bookkeeping first: spdk_bdev_free_io() may run io_wait callbacks of
	 * this thread, which submit (and track) other leg IOs. */
	dnv_legio_untrack(cl, lio);
	assert(cl->n_inflight > 0);
	cl->n_inflight--;
	spdk_bdev_free_io(bdev_io);
	dnv_ch_leg_detach_check(ch, lio->slot);
	lio->cb(lio, success);
}

/* ------------------------------------------------------------------ */
/* Channel leg helpers                                                 */
/* ------------------------------------------------------------------ */

static void
dnv_ch_leg_finish_detach(struct dnv_mirror_channel *ch, uint8_t slot)
{
	struct dnv_ch_leg *cl = &ch->legs[slot];
	struct spdk_io_channel_iter *i = cl->detach_iter;
	struct dnv_ch_iter *it, *w, *next;

	if (cl->ch != NULL) {
		spdk_put_io_channel(cl->ch);
		cl->ch = NULL;
	}
	cl->detaching = false;
	cl->detach_iter = NULL;
	/*
	 * n_reads is NOT reset here (review finding
	 * detach-zeroes-n_reads-assert-abort). It is balanced by itself: each
	 * increment (dnv_rpiece_issue) is followed by one dnv_legio_submit,
	 * which calls back exactly once, and that callback
	 * (dnv_rpiece_leg_done) decrements it. A detach finishes as soon as
	 * n_inflight reaches 0, which can be BEFORE the callback of the last
	 * read ran (dnv_legio_done calls detach_check first; the io_wait and
	 * submit-error paths deliver the callback by message): zeroing here
	 * made that callback's decrement underflow (an assert abort in a debug
	 * build) or, after a re-attach, eat a new read's count.
	 */
	if (i == NULL) {
		return;
	}
	it = spdk_io_channel_iter_get_ctx(i);
	/* Other detaches of this slot that reached this channel meanwhile. */
	w = it->chain;
	it->chain = NULL;
	while (w != NULL) {
		next = w->chain;
		w->chain = NULL;
		spdk_for_each_channel_continue(w->cur, 0);
		w = next;
	}
	spdk_for_each_channel_continue(i, 0);
}

/* After a leg IO of slot ended: finish a pending detach once the last one
 * has ended (dnv_ch_detach_leg). */
static void
dnv_ch_leg_detach_check(struct dnv_mirror_channel *ch, uint8_t slot)
{
	struct dnv_ch_leg *cl = &ch->legs[slot];

	if (spdk_likely(!cl->detaching) || cl->n_inflight > 0) {
		return;
	}
	dnv_ch_leg_finish_detach(ch, slot);
}

/*
 * Take a channel of leg slot if the leg is attached and not detaching.
 * The descriptor is published by its own RELEASE store (dnv_leg_install)
 * and loaded here with ACQUIRE (dnv_leg_desc), which is what makes it safe
 * to use, also for a slot whose ch_detaching was never set (review finding
 * leg-desc-published-without-release). The ch_detaching check (ACQUIRE,
 * before desc) only keeps channels from taking a leg that is being
 * detached: the owner sets it before it starts a detach, whose visit of
 * this channel then puts what was taken here.
 */
static bool
dnv_ch_leg_take(struct dnv_mirror_channel *ch, uint8_t slot, uint64_t now)
{
	struct dnv_mirror *m = ch->m;
	struct dnv_ch_leg *cl = &ch->legs[slot];
	struct spdk_bdev_desc *desc;

	if (__atomic_load_n(&m->legs[slot].ch_detaching, __ATOMIC_ACQUIRE)) {
		return false;
	}
	desc = dnv_leg_desc(m, slot);
	if (desc == NULL) {
		return false;
	}
	cl->ch = spdk_bdev_get_io_channel(desc);
	if (cl->ch == NULL) {
		/* DESIGN 5.9: retry at most once per DNV_CH_RETRY_MS. */
		cl->retry_tick = now + dnv_ms_to_ticks(DNV_CH_RETRY_MS);
		SPDK_DEBUGLOG(dnv_mirror, "mirror %s: slot %u: no leg channel on thread %s\n",
			      dnv_mname(m), slot, spdk_thread_get_name(spdk_get_thread()));
		return false;
	}
	cl->retry_tick = 0;
	return true;
}

/* Park poller: give missing leg channels another try (DESIGN 5.9). */
static int
dnv_ch_converge_legs(struct dnv_mirror_channel *ch, uint64_t now)
{
	struct dnv_ch_leg *cl;
	uint8_t s;
	int n = 0;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		cl = &ch->legs[s];
		if (cl->ch != NULL || cl->detaching || now < cl->retry_tick) {
			continue;
		}
		if (dnv_ch_leg_take(ch, s, now)) {
			SPDK_NOTICELOG("mirror %s: slot %u: leg channel obtained on thread %s\n",
				       dnv_mname(ch->m), s, spdk_thread_get_name(spdk_get_thread()));
			n++;
		} else if (cl->retry_tick <= now) {
			/* Not attached (or detaching): look again later. */
			cl->retry_tick = now + dnv_ms_to_ticks(DNV_CH_RETRY_MS);
		}
	}
	return n;
}

/* ------------------------------------------------------------------ */
/* Pieces: parking, counts, completion                                 */
/* ------------------------------------------------------------------ */

static void
dnv_piece_park(struct dnv_piece *p, uint8_t where)
{
	struct dnv_mirror_channel *ch = p->ch;

	assert(p->park == DNV_PARK_NONE);
	switch (where) {
	case DNV_PARK_BARRIER:
		TAILQ_INSERT_TAIL(&ch->park_barrier, p, link);
		break;
	case DNV_PARK_DURABLE:
		TAILQ_INSERT_TAIL(&ch->park_durable, p, link);
		break;
	case DNV_PARK_EQUALIZE:
		TAILQ_INSERT_TAIL(&ch->park_equalize, p, link);
		break;
	default:
		assert(false);
		return;
	}
	p->park = where;
}

static void
dnv_piece_unpark(struct dnv_piece *p)
{
	struct dnv_mirror_channel *ch = p->ch;

	switch (p->park) {
	case DNV_PARK_BARRIER:
		TAILQ_REMOVE(&ch->park_barrier, p, link);
		break;
	case DNV_PARK_DURABLE:
		TAILQ_REMOVE(&ch->park_durable, p, link);
		break;
	case DNV_PARK_EQUALIZE:
		TAILQ_REMOVE(&ch->park_equalize, p, link);
		break;
	default:
		break;
	}
	p->park = DNV_PARK_NONE;
}

/* Drop the bucket (and, for writes, epoch) counts a piece holds (DESIGN
 * 5.2 step 7). SEQ_CST, so everything the piece did before (leg IO, bits
 * set in todo/failmark) is visible to an owner that sees the count drop. */
static void
dnv_piece_drop_counts(struct dnv_piece *p)
{
	struct dnv_mirror *m = p->ch->m;
	struct dnv_bucket *b = &m->buckets[p->bucket];

	if (p->wcounted) {
		__atomic_fetch_sub(&b->writes, 1, __ATOMIC_SEQ_CST);
		__atomic_fetch_sub(&m->epoch_count[p->epoch_parity], 1, __ATOMIC_SEQ_CST);
		p->wcounted = false;
	}
	if (p->rcounted) {
		__atomic_fetch_sub(&b->reads, 1, __ATOMIC_SEQ_CST);
		p->rcounted = false;
	}
}

static bool
dnv_piece_durable_ok(struct dnv_piece *p)
{
	/* DESIGN 14 rule 4: ACQUIRE, pairs with the owner's RELEASE store. */
	return __atomic_load_n(&p->ch->m->durable_gen, __ATOMIC_ACQUIRE) >= p->need_gen;
}

/* Complete a host IO upward and drop its pieces_inflight count. */
static void
dnv_hio_complete(struct dnv_host_io *hio, bool success)
{
	struct spdk_bdev_io *bdev_io = hio->bdev_io;
	struct dnv_mirror *m = hio->ch->m;

	/* DESIGN 11.3: in a frozen (or deleting, or stopped) mirror, the result
	 * of leg IO that was already in flight is ignored. */
	if (success && dnv_writes_forbidden(m)) {
		success = false;
	}
	if (!success) {
		DNV_CNT_INC(m, failed_up);
	}
	spdk_bdev_io_complete(bdev_io, success ? SPDK_BDEV_IO_STATUS_SUCCESS :
			      SPDK_BDEV_IO_STATUS_FAILED);
	/* After the completion: the context may be reused now, m may not. */
	__atomic_fetch_sub(&m->pieces_inflight, 1, __ATOMIC_SEQ_CST);
}

/* A piece ended (counts dropped, no leg IO, no reply outstanding). The
 * caller must not touch p afterwards. */
static void
dnv_piece_finish(struct dnv_piece *p, bool success)
{
	struct dnv_host_io *hio = p->hio;

	dnv_piece_unpark(p);
	assert(!p->wcounted && !p->rcounted);
	assert(p->pending == 0 && p->nreplies == 0);

	if (p->kind == DNV_PK_READ || p->kind == DNV_PK_WRITE) {
		dnv_hio_complete(hio, success);
		return;
	}

	/* WRITE_ZEROES / UNMAP piece. */
	if (!success) {
		hio->failed = true;
	}
	assert(hio->pieces_out > 0);
	hio->pieces_out--;
	if (p == &hio->piece) {
		hio->embedded_busy = false;
	} else {
		free(p);
	}
	if (!hio->in_pump) {
		dnv_multi_pump(hio);
	}
}

static void
dnv_piece_init(struct dnv_piece *p, struct dnv_host_io *hio, uint8_t kind, uint64_t offset_blocks,
	       uint64_t num_blocks)
{
	struct dnv_mirror *m = hio->ch->m;

	p->hio = hio;
	p->ch = hio->ch;
	p->kind = kind;
	p->park = DNV_PARK_NONE;
	p->wcounted = false;
	p->rcounted = false;
	p->cancel = false;
	p->refused = false;
	p->healthy_t = 0;
	p->filling_t = 0;
	p->failed_h = 0;
	p->pending = 0;
	p->nreplies = 0;
	p->tried = 0;
	p->epoch_parity = 0;
	p->region = offset_blocks / m->region_blocks;
	p->bucket = dnv_bucket_of(m->nbuckets, p->region);
	p->offset_blocks = offset_blocks;
	p->num_blocks = num_blocks;
	p->decided_gen = 0;
	p->need_gen = 0;
	p->park_tick = 0;
}

/* ------------------------------------------------------------------ */
/* Write pieces (DESIGN 5.2, 5.4; ARCHITECTURE.md "Writes")            */
/* ------------------------------------------------------------------ */

static uint8_t
dnv_piece_legio_op(uint8_t kind)
{
	switch (kind) {
	case DNV_PK_READ:
		return DNV_LEGIO_READ;
	case DNV_PK_WRITE:
		return DNV_LEGIO_WRITE;
	case DNV_PK_WRITE_ZEROES:
		return DNV_LEGIO_WRITE_ZEROES;
	default:
		return DNV_LEGIO_UNMAP;
	}
}

static void
dnv_piece_legio_setup(struct dnv_piece *p, struct dnv_legio *lio, uint8_t slot, dnv_legio_cb cb)
{
	struct spdk_bdev_io *bdev_io = p->hio->bdev_io;
	struct dnv_mirror *m = p->ch->m;

	lio->slot = slot;
	lio->op = dnv_piece_legio_op(p->kind);
	if (p->kind == DNV_PK_READ || p->kind == DNV_PK_WRITE) {
		/* The parent's buffers; leg writes only read them. */
		lio->iovs = bdev_io->u.bdev.iovs;
		lio->iovcnt = bdev_io->u.bdev.iovcnt;
	} else {
		lio->iovs = NULL;
		lio->iovcnt = 0;
	}
	lio->iov.iov_base = NULL;
	lio->iov.iov_len = 0;
	/* Leg block = data offset + mirror block (DESIGN 3.1). */
	lio->offset_blocks = m->data_offset_blocks + p->offset_blocks;
	lio->num_blocks = p->num_blocks;
	lio->cb = cb;
	lio->cb_arg = p;
}

/* DESIGN 5.2 step 8 (and step 7, third case, on REFUSED): R may now differ
 * across the healthy legs. Called while the piece still holds its bucket
 * count, so an equalize of R (which raises its barrier and drains the
 * bucket first) cannot have passed its drain: it will see the mark and
 * clear it only after making R equal (14 rule 5). */
static void
dnv_wpiece_mark_unverified(struct dnv_piece *p)
{
	struct dnv_mirror *m = p->ch->m;
	struct dnv_bitmap *f = __atomic_load_n(&m->failmark, __ATOMIC_ACQUIRE);
	uint8_t s;

	if (f != NULL && p->region < f->nbits) {
		dnv_bitmap_set_atomic(f, p->region);
	} else {
		SPDK_ERRLOG("mirror %s: no failmark bitmap for region %" PRIu64 "\n", dnv_mname(m),
			    p->region);
	}
	/* A filling target may now hold a version of R that the equalize of R
	 * will not keep: copy R to it again afterwards (DESIGN_ISSUES.md 1; the
	 * equalize marks filling legs too, this does not depend on it). */
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (p->filling_t & DNV_SLOT_BIT(s)) {
			dnv_todo_mark(m, s, p->region);
		}
	}
	/* This instance never writes the orderly-stop flag (DESIGN 5.2 step 8). */
	__atomic_store_n(&m->no_orderly, true, __ATOMIC_SEQ_CST);
}

static void
dnv_wpiece_wait_durable(struct dnv_piece *p)
{
	/* DESIGN 5.2 step 7: complete once the durable generation has reached
	 * what the piece needs; else park until the owner announces it. */
	if (dnv_piece_durable_ok(p)) {
		dnv_piece_finish(p, true);
		return;
	}
	if (p->park != DNV_PARK_DURABLE) {
		dnv_piece_park(p, DNV_PARK_DURABLE);
	}
	DNV_CNT_INC(p->ch->m, parked_durable);
}

/* Every owner reply of a partially failed piece is in. */
static void
dnv_wpiece_replies_in(struct dnv_piece *p)
{
	struct dnv_mirror *m = p->ch->m;

	if (p->cancel || dnv_writes_forbidden(m)) {
		/* Freeze or delete failed the parked piece (11.3). */
		dnv_piece_drop_counts(p);
		dnv_piece_finish(p, false);
		return;
	}
	if (p->refused) {
		/* A failed leg was the last healthy leg (5.2 step 7): fail upward
		 * exactly as step 8. */
		SPDK_DEBUGLOG(dnv_mirror, "mirror %s: region %" PRIu64 ": exclusion refused, write fails\n",
			      dnv_mname(m), p->region);
		dnv_wpiece_mark_unverified(p);
		dnv_piece_drop_counts(p);
		dnv_piece_finish(p, false);
		return;
	}
	/*
	 * The owner ran dnv_owner_fail_leg for every failed leg before it
	 * replied: they are out of the leg-set word and R is in their todo.
	 * Only now are the counts dropped, see dnv_wpiece_all_ended.
	 */
	dnv_piece_drop_counts(p);
	dnv_wpiece_wait_durable(p);
}

/* Every leg IO of a write piece has ended (DESIGN 5.2 steps 6 to 8). */
static void
dnv_wpiece_all_ended(struct dnv_piece *p)
{
	struct dnv_mirror *m = p->ch->m;
	struct dnv_fail_report rep;
	struct dnv_legio *lio;
	uint8_t F = p->failed_h;
	uint8_t s;

	if (F == 0) {
		/* Every healthy target has it (filling failures were marked in
		 * their todo already and wait for nothing, step 6). */
		dnv_piece_drop_counts(p);
		dnv_wpiece_wait_durable(p);
		return;
	}

	if (dnv_writes_forbidden(m)) {
		/* Frozen or deleting: nothing more is decided or written (11.3). */
		dnv_piece_drop_counts(p);
		dnv_piece_finish(p, false);
		return;
	}

	/* Step 6, healthy leg: set R in its todo if it has one already (the
	 * owner sets it too when it fails the leg). Still counted. */
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (F & DNV_SLOT_BIT(s)) {
			dnv_todo_mark(m, s, p->region);
		}
	}

	if (F == p->healthy_t) {
		/*
		 * Step 8: failed on every healthy leg at once. The owner does not
		 * fail those legs (the last healthy leg is never failed); the
		 * reports are status only (fire-and-forget, no_exclude).
		 */
		SPDK_DEBUGLOG(dnv_mirror, "mirror %s: region %" PRIu64 ": write failed on every healthy leg\n",
			      dnv_mname(m), p->region);
		dnv_wpiece_mark_unverified(p);
		for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
			if (F & DNV_SLOT_BIT(s)) {
				lio = &p->leg[s].lio;
				dnv_report_ff(m, s, DNV_FAIL_WRITE_ERROR, lio->sct, lio->sc, p->region,
					      true);
			}
		}
		dnv_piece_drop_counts(p);
		dnv_piece_finish(p, false);
		return;
	}

#ifdef DNV_MUTANT_EARLY_ACK
	/*
	 * MUTANT EARLY_ACK (breaks DESIGN 5.2 step 7, model mutant early-ack):
	 * the failed healthy legs are reported fire-and-forget (the owner still
	 * excludes them) and the piece completes as if every healthy leg had it,
	 * without waiting for the exclusion superblock to be durable.
	 */
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (F & DNV_SLOT_BIT(s)) {
			lio = &p->leg[s].lio;
			dnv_report_ff(m, s, lio->nochannel ? DNV_FAIL_NO_CHANNEL : DNV_FAIL_WRITE_ERROR,
				      lio->sct, lio->sc, p->region, false);
		}
	}
	dnv_piece_drop_counts(p);
	dnv_wpiece_wait_durable(p);
	return;

#endif
	/*
	 * Some healthy legs failed, others have the data: one report per failed
	 * leg, each with a reply (step 7, third case).
	 *
	 * The bucket and epoch counts are kept until every reply is in (the
	 * design drops them when the last leg IO ended). Reason: until the owner
	 * has run dnv_owner_fail_leg, a failed leg F is still healthy in every
	 * view and does not hold this write. If the counts dropped now, a copy,
	 * equalize or scrub barrier on R could drain, and a fill could copy R
	 * from F to a filling leg, or an equalize could take F as the source and
	 * write its old data over the legs that do have this write, which is
	 * then acknowledged once F is excluded: an acknowledged write lost.
	 * Holding the counts makes the barrier wait for the owner's reply, which
	 * never waits on a barrier, so no deadlock is possible.
	 */
	p->nreplies = dnv_popcount8(F);
	dnv_piece_park(p, DNV_PARK_DURABLE);
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (!(F & DNV_SLOT_BIT(s))) {
			continue;
		}
		/* The legio of slot s has ended: build the report over it. */
		lio = &p->leg[s].lio;
		memset(&rep, 0, sizeof(rep));
		rep.m = m;
		rep.slot = s;
		rep.reason = lio->nochannel ? DNV_FAIL_NO_CHANNEL : DNV_FAIL_WRITE_ERROR;
		rep.sct = lio->sct;
		rep.sc = lio->sc;
		rep.region = p->region;
		rep.piece = p;
		rep.reply_thread = spdk_get_thread();
		rep.outcome = 0;
		rep.gen = 0;
		p->leg[s].rep = rep;
	}
	/* All reports built before the first is sent; replies arrive by
	 * message, so none can run before this function returns. */
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (F & DNV_SLOT_BIT(s)) {
			dnv_owner_report_failure(&p->leg[s].rep);
		}
	}
}

static void
dnv_wpiece_leg_done(struct dnv_legio *lio, bool success)
{
	struct dnv_piece *p = lio->cb_arg;
	struct dnv_mirror *m = p->ch->m;
	uint8_t s = lio->slot;

	if (!success) {
		DNV_CNT_INC(m, write_errors);
		if (p->healthy_t & DNV_SLOT_BIT(s)) {
			/* Decided when every leg IO has ended; the legio keeps its
			 * status until then. */
			p->failed_h |= DNV_SLOT_BIT(s);
		} else {
			/* DESIGN 5.2 step 6, filling leg: set R in its todo (it always
			 * has one); the piece waits for nothing more because of it.
			 * Still counted, so the fill cannot have cleared R yet. */
			dnv_todo_mark(m, s, p->region);
			if (lio->nochannel && !dnv_writes_forbidden(m)) {
				/* DESIGN 9.1 / 5.9: a missing channel fails the leg; the
				 * owner stops its fill. */
				dnv_report_ff(m, s, DNV_FAIL_NO_CHANNEL, 0, 0, p->region, false);
			}
		}
	}
	assert(p->pending > 0);
	if (--p->pending == 0) {
		dnv_wpiece_all_ended(p);
	}
}

/*
 * Admit (or retry) a write, Write Zeroes or Unmap piece from the epoch step
 * (DESIGN 5.2 steps 1 to 5). May finish the piece before it returns.
 */
static void
dnv_wpiece_try(struct dnv_piece *p)
{
	struct dnv_mirror_channel *ch = p->ch;
	struct dnv_mirror *m = ch->m;
	struct dnv_bucket *b = &m->buckets[p->bucket];
	struct dnv_ch_leg *cl;
	struct dnv_legio *lio;
	uint64_t e, w;
	uint8_t healthy, filling, targets, submit, s;

	/* Step 1. RUNNING was checked when the host IO was admitted; a piece
	 * retried from a park, or a later piece of an admitted parent, goes on
	 * while the mirror stops (DESIGN 10 step 1 waits for it). A frozen or
	 * deleting mirror fails it at once (11.3). */
	if (dnv_writes_forbidden(m)) {
		dnv_piece_finish(p, false);
		return;
	}

	/*
	 * Step 2, DESIGN 14 rule 2: read the epoch, count in its counter, read
	 * it again. If it moved, the owner flipped it in between and may already
	 * be draining that counter without having seen us: undo and retry. Once
	 * it held still, our count is in the counter the owner drains for every
	 * leg-set word we can read below (it stores the word before the flip).
	 */
	for (;;) {
		e = __atomic_load_n(&m->epoch, __ATOMIC_SEQ_CST);
		__atomic_fetch_add(&m->epoch_count[e & 1], 1, __ATOMIC_SEQ_CST);
		if (__atomic_load_n(&m->epoch, __ATOMIC_SEQ_CST) == e) {
			break;
		}
		__atomic_fetch_sub(&m->epoch_count[e & 1], 1, __ATOMIC_SEQ_CST);
	}
	p->epoch_parity = (uint8_t)(e & 1);

	/*
	 * DESIGN 14 rule 1: count in the bucket (SEQ_CST), only then read its
	 * barrier word (SEQ_CST). The owner stores the barrier, then reads the
	 * count: either it sees this write and waits, or we see its barrier.
	 */
	__atomic_fetch_add(&b->writes, 1, __ATOMIC_SEQ_CST);
	if (__atomic_load_n(&b->barrier, __ATOMIC_SEQ_CST) != DNV_BARRIER_NONE) {
		/* Undo BOTH counts (ARCHITECTURE.md): a parked write must hold up
		 * neither the barrier nor an epoch drain. The park poller retries
		 * it from the epoch step and it reads the leg-set word again. */
		__atomic_fetch_sub(&b->writes, 1, __ATOMIC_SEQ_CST);
		__atomic_fetch_sub(&m->epoch_count[p->epoch_parity], 1, __ATOMIC_SEQ_CST);
		dnv_piece_park(p, DNV_PARK_BARRIER);
		DNV_CNT_INC(m, parked_barrier);
		return;
	}
	p->wcounted = true;

	/* Step 3, DESIGN 14 rule 3: read the leg-set word once, ACQUIRE. */
	w = __atomic_load_n(&m->legset, __ATOMIC_ACQUIRE);
	healthy = DNV_LS_HEALTHY(w);
	filling = (uint8_t)(DNV_LS_FILLING(w) & ~healthy);
	targets = (uint8_t)(healthy | filling);
	p->decided_gen = DNV_LS_GEN(w);
	p->need_gen = p->decided_gen;
	p->healthy_t = healthy;
	p->filling_t = filling;
	p->failed_h = 0;
	p->refused = false;
	p->nreplies = 0;

	if (spdk_unlikely(healthy == 0)) {
		SPDK_ERRLOG("mirror %s: no healthy leg in the leg-set word\n", dnv_mname(m));
		dnv_piece_drop_counts(p);
		dnv_piece_finish(p, false);
		return;
	}

	/*
	 * Step 4: every out leg (in neither mask) that has a todo bitmap gets
	 * bit R before the piece is sent, so before it can complete. Rule 3: a
	 * leg the word shows out already has its bitmap published (RELEASE
	 * before the word), so the ACQUIRE load below finds it.
	 */
#ifdef DNV_MUTANT_NO_TODO_MARK
	/* MUTANT NO_TODO_MARK (breaks DESIGN 5.2 step 4): the todo bitmaps of
	 * the out legs are not marked, so their missed maps lose this write. */
#else
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (!(targets & DNV_SLOT_BIT(s))) {
			dnv_todo_mark(m, s, p->region);
		}
	}
#endif

	/* Step 5: send it to every target. */
	submit = targets;
	if (p->kind == DNV_PK_UNMAP) {
		/* What a leg returns after an Unmap is not defined (5.4) and legs
		 * may differ there, so a leg that does not support Unmap is left
		 * out instead of being failed by it. */
		for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
			cl = &ch->legs[s];
			if ((submit & DNV_SLOT_BIT(s)) && cl->ch != NULL && !cl->detaching &&
			    !spdk_bdev_io_type_supported(spdk_bdev_desc_get_bdev(dnv_leg_desc(m, s)),
							 SPDK_BDEV_IO_TYPE_UNMAP)) {
				submit &= (uint8_t)~DNV_SLOT_BIT(s);
			}
		}
	}
	p->pending = dnv_popcount8(submit);
	if (p->pending == 0) {
		dnv_wpiece_all_ended(p);
		return;
	}
	/* pending is set before the first submit; dnv_legio_submit never calls
	 * back synchronously, so no completion can run inside this loop. */
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (!(submit & DNV_SLOT_BIT(s))) {
			continue;
		}
		lio = &p->leg[s].lio;
		dnv_piece_legio_setup(p, lio, s, dnv_wpiece_leg_done);
		dnv_legio_submit(ch, lio);
	}
}

/* An owner reply to a report with reply (runs on rep->reply_thread, the
 * piece's channel thread). Exactly one per report; the piece is freed only
 * after its last reply, so no reply can reach a freed piece. */
void
dnv_io_fail_reply(void *arg)
{
	struct dnv_fail_report *rep = arg;
	struct dnv_piece *p = rep->piece;

	assert(p != NULL);
	assert(p->nreplies > 0);
	if (rep->outcome == DNV_FAIL_OUTCOME_REFUSED) {
		p->refused = true;
	} else if (rep->gen > p->need_gen) {
		/* EXCLUDING: wait for durable >= max(decided gen, every reply gen). */
		p->need_gen = rep->gen;
	}
	if (--p->nreplies > 0) {
		return;
	}
	dnv_wpiece_replies_in(p);
}

/* ------------------------------------------------------------------ */
/* Read pieces (DESIGN 5.3; ARCHITECTURE.md "Reads")                   */
/* ------------------------------------------------------------------ */

static void
dnv_rpiece_leg_done(struct dnv_legio *lio, bool success)
{
	struct dnv_piece *p = lio->cb_arg;
	struct dnv_mirror_channel *ch = p->ch;
	struct dnv_mirror *m = ch->m;
	struct dnv_ch_leg *cl = &ch->legs[lio->slot];

	assert(cl->n_reads > 0);
	if (cl->n_reads > 0) {
		cl->n_reads--;
	}
	if (spdk_likely(success)) {
		dnv_piece_drop_counts(p);
		dnv_piece_finish(p, true);
		return;
	}

	DNV_CNT_INC(m, read_errors);
	if (dnv_writes_forbidden(m)) {
		/* 11.3: a frozen mirror issues no new IO. */
		dnv_piece_drop_counts(p);
		dnv_piece_finish(p, false);
		return;
	}
	if (!lio->nochannel) {
		/* DESIGN 5.3 step 4: the owner fails the leg (unless it is the last
		 * healthy leg) and sets R in its todo once it has one. */
		dnv_report_ff(m, lio->slot, DNV_FAIL_READ_ERROR, lio->sct, lio->sc, p->region,
			      false);
	}
	/* Then the next healthy leg not yet tried (the leg-set word is read
	 * again). */
	dnv_rpiece_issue(p);
}

/* Send the read to the healthy leg with a channel here and the fewest host
 * reads in flight, among those not tried yet (DESIGN 5.3 steps 3 and 4). */
static void
dnv_rpiece_issue(struct dnv_piece *p)
{
	struct dnv_mirror_channel *ch = p->ch;
	struct dnv_mirror *m = ch->m;
	struct dnv_ch_leg *cl;
	struct dnv_legio *lio;
	uint64_t w;
	uint8_t healthy, i, s;
	int best = -1;

	w = __atomic_load_n(&m->legset, __ATOMIC_ACQUIRE);
	healthy = DNV_LS_HEALTHY(w);
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		/* Start at a slot that depends on the region, so ties spread. */
		s = (uint8_t)((p->region + i) % DNV_MIRROR_MAX_SLOTS);
		if (!(healthy & DNV_SLOT_BIT(s)) || (p->tried & DNV_SLOT_BIT(s))) {
			continue;
		}
		cl = &ch->legs[s];
		/* DESIGN 5.9: a leg without a channel here is never picked. */
		if (cl->ch == NULL || cl->detaching) {
			continue;
		}
		if (best < 0 || cl->n_reads < ch->legs[best].n_reads) {
			best = s;
		}
	}
	if (best < 0) {
		/* No healthy leg left to try: only now does the host see an error. */
		if (p->tried == 0) {
			SPDK_DEBUGLOG(dnv_mirror, "mirror %s: region %" PRIu64 ": no healthy leg with a channel\n",
				      dnv_mname(m), p->region);
		}
		dnv_piece_drop_counts(p);
		dnv_piece_finish(p, false);
		return;
	}
	if (p->tried != 0) {
		DNV_CNT_INC(m, read_retries);
	}
	s = (uint8_t)best;
	p->tried |= DNV_SLOT_BIT(s);
	ch->legs[s].n_reads++;
	lio = &p->leg[s].lio;
	dnv_piece_legio_setup(p, lio, s, dnv_rpiece_leg_done);
	dnv_legio_submit(ch, lio);
}

/* Admit (or retry) a read piece from the bucket step (DESIGN 5.3 steps 1
 * and 2). May finish the piece before it returns. */
static void
dnv_rpiece_try(struct dnv_piece *p)
{
	struct dnv_mirror *m = p->ch->m;
	struct dnv_bucket *b = &m->buckets[p->bucket];

	/* 11.3: a frozen mirror fails new and parked IO at once. */
	if (dnv_writes_forbidden(m)) {
		dnv_piece_finish(p, false);
		return;
	}

	/* DESIGN 14 rule 1 for reads: count (SEQ_CST), then read the barrier. */
	__atomic_fetch_add(&b->reads, 1, __ATOMIC_SEQ_CST);
	if (__atomic_load_n(&b->barrier, __ATOMIC_SEQ_CST) == DNV_BARRIER_EQUALIZE) {
		/* Only EQUALIZE stops reads; copy and scrub barriers do not (5.3). */
		__atomic_fetch_sub(&b->reads, 1, __ATOMIC_SEQ_CST);
		dnv_piece_park(p, DNV_PARK_BARRIER);
		DNV_CNT_INC(m, parked_barrier);
		return;
	}
#ifdef DNV_MUTANT_NO_EQUALIZE
	/* MUTANT NO_EQUALIZE (breaks DESIGN 8.3, model mutant no-equalize): a
	 * read of an unverified region is served at once from any healthy leg;
	 * it never parks and never asks for an equalize. */
#else
	if (dnv_region_unverified(m, p->region)) {
		/*
		 * DESIGN 8.3: make R equal before this read completes. Undo the count
		 * first, so the equalize barrier can drain; the park poller retries
		 * the read from the bucket step once both bits are clear. Only the
		 * owner clears them, under the equalize barrier, after which the
		 * region is equal on every healthy leg.
		 */
		__atomic_fetch_sub(&b->reads, 1, __ATOMIC_SEQ_CST);
		p->park_tick = spdk_get_ticks();
		dnv_piece_park(p, DNV_PARK_EQUALIZE);
		dnv_equalize_request(m, p->region);
		return;
	}
#endif
	p->rcounted = true;
	p->tried = 0;
	dnv_rpiece_issue(p);
}

static void
dnv_read_get_buf_cb(struct spdk_io_channel *_ch, struct spdk_bdev_io *bdev_io, bool success)
{
	struct dnv_host_io *hio = (struct dnv_host_io *)bdev_io->driver_ctx;

	if (!success) {
		SPDK_ERRLOG("mirror %s: no read buffer\n", dnv_mname(hio->ch->m));
		dnv_hio_complete(hio, false);
		return;
	}
	dnv_rpiece_try(&hio->piece);
}

/* ------------------------------------------------------------------ */
/* Write Zeroes and Unmap: cut at region boundaries (DESIGN 5.1, 5.4)  */
/* ------------------------------------------------------------------ */

static void
dnv_multi_pump(struct dnv_host_io *hio)
{
	struct dnv_mirror *m = hio->ch->m;
	struct dnv_piece *p;
	uint8_t kind;
	uint64_t region, end;

	kind = hio->bdev_io->type == SPDK_BDEV_IO_TYPE_UNMAP ? DNV_PK_UNMAP : DNV_PK_WRITE_ZEROES;
	/* A piece may finish inside dnv_wpiece_try; in_pump makes its finish
	 * return to this loop instead of pumping (or completing) recursively. */
	hio->in_pump = true;
	while (!hio->failed && hio->next_block < hio->end_block &&
	       hio->pieces_out < DNV_MULTI_MAX_INFLIGHT) {
		if (!hio->embedded_busy) {
			p = &hio->piece;
			hio->embedded_busy = true;
		} else {
			p = calloc(1, sizeof(*p));
			if (p == NULL) {
				/* The embedded piece is busy, so a piece is out; its end
				 * pumps again. */
				assert(hio->pieces_out > 0);
				break;
			}
		}
		region = hio->next_block / m->region_blocks;
		end = spdk_min(hio->end_block, (region + 1) * m->region_blocks);
		dnv_piece_init(p, hio, kind, hio->next_block, end - hio->next_block);
		hio->next_block = end;
		hio->pieces_out++;
		dnv_wpiece_try(p);
	}
	hio->in_pump = false;

	if (hio->pieces_out == 0 && (hio->failed || hio->next_block >= hio->end_block)) {
		dnv_hio_complete(hio, !hio->failed);
	}
}

/* ------------------------------------------------------------------ */
/* Reset from above (DESIGN 5.5)                                       */
/* ------------------------------------------------------------------ */

static bool
dnv_reset_can_complete(struct dnv_mirror *m)
{
	/*
	 * DESIGN 5.5: wait until the mirror's IO in flight has ended, in every
	 * run state (review finding
	 * reset-from-above-completes-with-io-in-flight-when-frozen). The wait
	 * is bounded: each leg IO is bounded by the deadline and the leg reset
	 * (which keep running while frozen); in FROZEN and DELETING parked
	 * pieces fail at once (dnv_park_poll, dnv_ch_fail_parked) and owner
	 * replies come back REFUSED; a STOPPED mirror has no host IO. The bdev
	 * layer holds a channel reference until the reset completes, so m and
	 * the channel stay valid, and the teardown itself waits for
	 * pieces_inflight == 0, so the two cannot wait on each other. Formerly
	 * a frozen or deleting mirror completed the reset at once, while leg IO
	 * of its pieces was still in flight.
	 */
	return __atomic_load_n(&m->pieces_inflight, __ATOMIC_SEQ_CST) == 0;
}

static int
dnv_reset_poll(void *arg)
{
	struct dnv_host_io *hio = arg;

	if (!dnv_reset_can_complete(hio->ch->m)) {
		return SPDK_POLLER_IDLE;
	}
	spdk_poller_unregister(&hio->reset_poller);
	/* Never NOMEM for a reset (5.8); no leg is reset (5.5). */
	spdk_bdev_io_complete(hio->bdev_io, SPDK_BDEV_IO_STATUS_SUCCESS);
	return SPDK_POLLER_BUSY;
}

static void
dnv_reset_msg(void *arg)
{
	struct dnv_host_io *hio = arg;

	if (dnv_reset_can_complete(hio->ch->m)) {
		spdk_bdev_io_complete(hio->bdev_io, SPDK_BDEV_IO_STATUS_SUCCESS);
		return;
	}
	dnv_defer(dnv_reset_msg, hio);
}

static void
dnv_reset_submit(struct dnv_mirror_channel *ch, struct spdk_bdev_io *bdev_io)
{
	struct dnv_host_io *hio = (struct dnv_host_io *)bdev_io->driver_ctx;

	hio->bdev_io = bdev_io;
	hio->ch = ch;
	hio->reset_poller = NULL;
	if (dnv_reset_can_complete(ch->m)) {
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_SUCCESS);
		return;
	}
	hio->reset_poller = SPDK_POLLER_REGISTER(dnv_reset_poll, hio, DNV_RESET_POLL_US);
	if (hio->reset_poller == NULL) {
		/* Cannot complete it with NOMEM (bdev_module.h); poll by message. */
		SPDK_WARNLOG("mirror %s: no poller for a reset, polling by message\n", dnv_mname(ch->m));
		dnv_defer(dnv_reset_msg, hio);
	}
}

/* ------------------------------------------------------------------ */
/* bdev fn_table entry points                                          */
/* ------------------------------------------------------------------ */

void
dnv_io_submit_request(struct spdk_io_channel *_ch, struct spdk_bdev_io *bdev_io)
{
	struct dnv_mirror_channel *ch = spdk_io_channel_get_ctx(_ch);
	struct dnv_mirror *m = ch->m;
	struct dnv_host_io *hio = (struct dnv_host_io *)bdev_io->driver_ctx;
	uint64_t offset, num;
	uint8_t kind;

	switch (bdev_io->type) {
	case SPDK_BDEV_IO_TYPE_READ:
		kind = DNV_PK_READ;
		break;
	case SPDK_BDEV_IO_TYPE_WRITE:
		kind = DNV_PK_WRITE;
		break;
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		kind = DNV_PK_WRITE_ZEROES;
		break;
	case SPDK_BDEV_IO_TYPE_UNMAP:
		kind = DNV_PK_UNMAP;
		break;
	case SPDK_BDEV_IO_TYPE_RESET:
		dnv_reset_submit(ch, bdev_io);
		return;
	default:
		/* No FLUSH (5.6) or anything else: dnv_io_type_supported says so. */
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}

	offset = bdev_io->u.bdev.offset_blocks;
	num = bdev_io->u.bdev.num_blocks;
	hio->bdev_io = bdev_io;
	hio->ch = ch;
	hio->failed = false;
	hio->in_pump = false;
	hio->embedded_busy = false;
	hio->pieces_out = 0;
	hio->next_block = offset;
	hio->end_block = offset + num;
	hio->reset_poller = NULL;

	/* Count, then look at the run state (both SEQ_CST): stop and delete
	 * store the run state, then wait for pieces_inflight to reach 0. */
	__atomic_fetch_add(&m->pieces_inflight, 1, __ATOMIC_SEQ_CST);
	if (__atomic_load_n(&m->run_state, __ATOMIC_SEQ_CST) != DNV_RUN_RUNNING) {
		/* DESIGN 5.2 step 1, 5.3 step 1: not running, fail at once. */
		dnv_hio_complete(hio, false);
		return;
	}

	switch (kind) {
	case DNV_PK_READ:
		DNV_CNT_INC(m, reads);
		break;
	case DNV_PK_WRITE:
		DNV_CNT_INC(m, writes);
		break;
	case DNV_PK_WRITE_ZEROES:
		DNV_CNT_INC(m, write_zeroes);
		break;
	default:
		DNV_CNT_INC(m, unmaps);
		break;
	}

	if (spdk_unlikely(offset > m->data_blocks || num > m->data_blocks - offset)) {
		SPDK_ERRLOG("mirror %s: IO beyond the end (offset %" PRIu64 ", %" PRIu64 " blocks)\n",
			    dnv_mname(m), offset, num);
		dnv_hio_complete(hio, false);
		return;
	}
	if (spdk_unlikely(num == 0)) {
		dnv_hio_complete(hio, true);
		return;
	}

	if (kind == DNV_PK_WRITE_ZEROES || kind == DNV_PK_UNMAP) {
		dnv_multi_pump(hio);
		return;
	}

	/* DESIGN 5.1: the bdev layer has split reads and writes at region
	 * boundaries; one that still crosses one must not happen. */
	if (spdk_unlikely(offset / m->region_blocks != (offset + num - 1) / m->region_blocks)) {
		SPDK_ERRLOG("mirror %s: %s crosses a region boundary (offset %" PRIu64 ", %" PRIu64
			    " blocks, region %" PRIu64 " blocks)\n", dnv_mname(m),
			    kind == DNV_PK_READ ? "read" : "write", offset, num, m->region_blocks);
		dnv_hio_complete(hio, false);
		return;
	}

	dnv_piece_init(&hio->piece, hio, kind, offset, num);
	if (kind == DNV_PK_WRITE) {
		dnv_wpiece_try(&hio->piece);
		return;
	}
	if (bdev_io->u.bdev.iovs == NULL || bdev_io->u.bdev.iovs[0].iov_base == NULL) {
		spdk_bdev_io_get_buf(bdev_io, dnv_read_get_buf_cb,
				     num * (uint64_t)bdev_io->bdev->blocklen);
		return;
	}
	dnv_rpiece_try(&hio->piece);
}

bool
dnv_io_type_supported(void *ctx, enum spdk_bdev_io_type type)
{
	switch (type) {
	case SPDK_BDEV_IO_TYPE_READ:
	case SPDK_BDEV_IO_TYPE_WRITE:
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
	case SPDK_BDEV_IO_TYPE_UNMAP:
	case SPDK_BDEV_IO_TYPE_RESET:
		return true;
	default:
		/* No FLUSH (DESIGN 5.6, R14). */
		return false;
	}
}

struct spdk_io_channel *
dnv_io_get_io_channel(void *ctx)
{
	struct dnv_mirror *m = ctx;

	return spdk_get_io_channel(m);
}

int
dnv_io_get_ctx_size(void)
{
	return (int)sizeof(struct dnv_host_io);
}

/* ------------------------------------------------------------------ */
/* Parked pieces                                                       */
/* ------------------------------------------------------------------ */

/* Fail every parked piece of ch upward. A piece still waiting for owner
 * replies is only marked: it fails when its last reply arrives (it must
 * not be freed before). Returns the number of pieces touched. */
static int
dnv_ch_fail_parked_local(struct dnv_mirror_channel *ch)
{
	TAILQ_HEAD(, dnv_piece) done;
	struct dnv_piece *p, *tmp;
	int n = 0;

	TAILQ_INIT(&done);
	while ((p = TAILQ_FIRST(&ch->park_barrier)) != NULL) {
		dnv_piece_unpark(p);
		TAILQ_INSERT_TAIL(&done, p, link);
	}
	while ((p = TAILQ_FIRST(&ch->park_equalize)) != NULL) {
		dnv_piece_unpark(p);
		TAILQ_INSERT_TAIL(&done, p, link);
	}
	TAILQ_FOREACH_SAFE(p, &ch->park_durable, link, tmp) {
		if (p->nreplies > 0) {
			if (!p->cancel) {
				p->cancel = true;
				n++;
			}
			continue;
		}
		dnv_piece_unpark(p);
		TAILQ_INSERT_TAIL(&done, p, link);
	}
	/* Complete outside the walk: a completion may submit new host IO. */
	while ((p = TAILQ_FIRST(&done)) != NULL) {
		TAILQ_REMOVE(&done, p, link);
		dnv_piece_finish(p, false);
		n++;
	}
	return n;
}

/* Complete the writes parked on durability whose generation is durable now
 * (DESIGN 5.2 step 7, 14 rule 4). */
static int
dnv_ch_release_local(struct dnv_mirror_channel *ch)
{
	TAILQ_HEAD(, dnv_piece) done;
	struct dnv_piece *p, *tmp;
	uint64_t durable;
	int n = 0;

	if (TAILQ_EMPTY(&ch->park_durable)) {
		return 0;
	}
	TAILQ_INIT(&done);
	durable = __atomic_load_n(&ch->m->durable_gen, __ATOMIC_ACQUIRE);
	TAILQ_FOREACH_SAFE(p, &ch->park_durable, link, tmp) {
		if (p->nreplies > 0 || p->wcounted) {
			continue;	/* still waiting for owner replies */
		}
		if (durable >= p->need_gen) {
			dnv_piece_unpark(p);
			TAILQ_INSERT_TAIL(&done, p, link);
		}
	}
	while ((p = TAILQ_FIRST(&done)) != NULL) {
		TAILQ_REMOVE(&done, p, link);
		dnv_piece_finish(p, true);
		n++;
	}
	return n;
}

/* Retry the pieces parked on a bucket barrier: writes from the epoch step,
 * reads from the bucket step. A piece that meets a barrier again parks on
 * the (new) list, so this pass ends. */
static int
dnv_ch_retry_barrier(struct dnv_mirror_channel *ch)
{
	TAILQ_HEAD(, dnv_piece) todo;
	struct dnv_piece *p;
	int n = 0;

	if (TAILQ_EMPTY(&ch->park_barrier)) {
		return 0;
	}
	TAILQ_INIT(&todo);
	while ((p = TAILQ_FIRST(&ch->park_barrier)) != NULL) {
		dnv_piece_unpark(p);
		TAILQ_INSERT_TAIL(&todo, p, link);
	}
	while ((p = TAILQ_FIRST(&todo)) != NULL) {
		TAILQ_REMOVE(&todo, p, link);
		n++;
		if (p->kind == DNV_PK_READ) {
			dnv_rpiece_try(p);
		} else {
			dnv_wpiece_try(p);
		}
	}
	return n;
}

/* Resubmit the reads parked on an unverified region once both its bits are
 * clear; ask again for the others now and then (a request may have been
 * served before a failing write marked the region again). */
static int
dnv_ch_retry_equalize(struct dnv_mirror_channel *ch, uint64_t now)
{
	TAILQ_HEAD(, dnv_piece) ready;
	struct dnv_mirror *m = ch->m;
	struct dnv_piece *p, *tmp;
	uint64_t again;
	int n = 0;

	if (TAILQ_EMPTY(&ch->park_equalize)) {
		return 0;
	}
	TAILQ_INIT(&ready);
	again = dnv_ms_to_ticks(DNV_EQ_REREQUEST_MS);
	TAILQ_FOREACH_SAFE(p, &ch->park_equalize, link, tmp) {
		if (!dnv_region_unverified(m, p->region)) {
			dnv_piece_unpark(p);
			TAILQ_INSERT_TAIL(&ready, p, link);
		} else if (now - p->park_tick >= again) {
			p->park_tick = now;
			dnv_equalize_request(m, p->region);
		}
	}
	while ((p = TAILQ_FIRST(&ready)) != NULL) {
		TAILQ_REMOVE(&ready, p, link);
		n++;
		dnv_rpiece_try(p);
	}
	return n;
}

/* Parked-IO poller (DESIGN 5.2 step 2, every DNV_PARK_POLL_US). */
static int
dnv_park_poll(void *arg)
{
	struct dnv_mirror_channel *ch = arg;
	struct dnv_mirror *m = ch->m;
	uint64_t now = spdk_get_ticks();
	int n = 0;

#ifdef DNV_MUTANT_NO_FREEZE_GUARD
	/* MUTANT NO_FREEZE_GUARD (breaks DESIGN 11.3): parked IO of a frozen
	 * mirror is not failed; it is handled as if the mirror were running. */
	if (false && dnv_writes_forbidden(m)) {
#else
	if (dnv_writes_forbidden(m)) {
#endif
		/* 11.3: frozen or deleting fails parked IO at once; so does STOPPED
		 * (none can be parked there: the stop waited for every piece). This
		 * keeps a reset from above bounded in every state where nothing is
		 * written (dnv_reset_can_complete). */
		if (!TAILQ_EMPTY(&ch->park_barrier) || !TAILQ_EMPTY(&ch->park_equalize) ||
		    !TAILQ_EMPTY(&ch->park_durable)) {
			n += dnv_ch_fail_parked_local(ch);
		}
	} else {
		/* RUNNING, and STOPPING too: parked pieces of a stopping mirror
		 * were admitted and finish (DESIGN 10 step 1 waits for them). */
		n += dnv_ch_retry_barrier(ch);
		n += dnv_ch_retry_equalize(ch, now);
		n += dnv_ch_release_local(ch);
	}
	n += dnv_ch_converge_legs(ch, now);
	return n > 0 ? SPDK_POLLER_BUSY : SPDK_POLLER_IDLE;
}

/* Deadline poller (DESIGN 5.7, every DNV_DEADLINE_POLL_US): the oldest leg
 * IO of each leg, past the deadline, is reported to the owner once until a
 * reset of that leg completed (reset_seq changed). */
static int
dnv_deadline_poll(void *arg)
{
	struct dnv_mirror_channel *ch = arg;
	struct dnv_mirror *m = ch->m;
	uint64_t now = spdk_get_ticks();
	uint64_t deadline = __atomic_load_n(&m->deadline_ticks, __ATOMIC_RELAXED);
	uint64_t seq;
	struct dnv_ch_leg *cl;
	struct dnv_legio *lio;
	uint8_t s;
	int n = 0;

	if (deadline == 0) {
		return SPDK_POLLER_IDLE;
	}
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		cl = &ch->legs[s];
		lio = TAILQ_FIRST(&cl->inflight);
		if (lio == NULL || now - lio->submit_tick <= deadline) {
			continue;
		}
		seq = __atomic_load_n(&m->legs[s].reset_seq, __ATOMIC_ACQUIRE);
		if (cl->deadline_reported && cl->reset_seq_seen == seq) {
			continue;
		}
		cl->deadline_reported = true;
		cl->reset_seq_seen = seq;
		SPDK_WARNLOG("mirror %s: slot %u: leg IO in flight for %" PRIu64 " ms, past the deadline\n",
			     dnv_mname(m), s, (now - lio->submit_tick) * 1000 / spdk_get_ticks_hz());
		dnv_owner_report_deadline(m, s);
		n++;
	}
	return n > 0 ? SPDK_POLLER_BUSY : SPDK_POLLER_IDLE;
}

/* ------------------------------------------------------------------ */
/* io_device callbacks                                                 */
/* ------------------------------------------------------------------ */

int
dnv_ch_create(void *io_device, void *ctx_buf)
{
	struct dnv_mirror *m = io_device;
	struct dnv_mirror_channel *ch = ctx_buf;
	struct dnv_ch_leg *cl;
	uint64_t now = spdk_get_ticks();
	uint8_t s;

	memset(ch, 0, sizeof(*ch));
	ch->m = m;
	ch->thread = spdk_get_thread();
	TAILQ_INIT(&ch->park_barrier);
	TAILQ_INIT(&ch->park_durable);
	TAILQ_INIT(&ch->park_equalize);
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		cl = &ch->legs[s];
		TAILQ_INIT(&cl->inflight);
		/* DESIGN 5.9: the channel opens even if some legs have none. */
		if (!dnv_ch_leg_take(ch, s, now) && cl->retry_tick != 0) {
			SPDK_WARNLOG("mirror %s: slot %u: no leg channel on thread %s, retrying\n",
				     dnv_mname(m), s, spdk_thread_get_name(ch->thread));
		}
	}

	ch->park_poller = SPDK_POLLER_REGISTER(dnv_park_poll, ch, DNV_PARK_POLL_US);
	ch->deadline_poller = SPDK_POLLER_REGISTER(dnv_deadline_poll, ch, DNV_DEADLINE_POLL_US);
	if (ch->park_poller == NULL || ch->deadline_poller == NULL) {
		SPDK_ERRLOG("mirror %s: cannot register the channel pollers\n", dnv_mname(m));
		spdk_poller_unregister(&ch->park_poller);
		spdk_poller_unregister(&ch->deadline_poller);
		for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
			if (ch->legs[s].ch != NULL) {
				spdk_put_io_channel(ch->legs[s].ch);
				ch->legs[s].ch = NULL;
			}
		}
		return -ENOMEM;
	}
	return 0;
}

void
dnv_ch_destroy(void *io_device, void *ctx_buf)
{
	struct dnv_mirror_channel *ch = ctx_buf;
	struct dnv_mirror *m = ch->m;
	struct dnv_ch_leg *cl;
	uint8_t s;

	spdk_poller_unregister(&ch->park_poller);
	spdk_poller_unregister(&ch->deadline_poller);

	if (!TAILQ_EMPTY(&ch->park_barrier) || !TAILQ_EMPTY(&ch->park_durable) ||
	    !TAILQ_EMPTY(&ch->park_equalize)) {
		/* No host IO can be outstanding on a channel being destroyed. */
		SPDK_ERRLOG("mirror %s: channel destroyed with parked IO\n", dnv_mname(m));
		assert(false);
	}
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		cl = &ch->legs[s];
		if (cl->n_inflight > 0 || !TAILQ_EMPTY(&cl->inflight)) {
			SPDK_ERRLOG("mirror %s: slot %u: channel destroyed with %u leg IOs in flight\n",
				    dnv_mname(m), s, cl->n_inflight);
			assert(false);
		}
		if (cl->detaching) {
			/* A detach waits on this channel: it has no channel of the leg
			 * any more once this one is gone. */
			dnv_ch_leg_finish_detach(ch, s);
		} else if (cl->ch != NULL) {
			spdk_put_io_channel(cl->ch);
			cl->ch = NULL;
		}
	}
}

/* ------------------------------------------------------------------ */
/* Visiting every channel (owner thread)                               */
/* ------------------------------------------------------------------ */

static struct dnv_ch_iter *
dnv_iter_alloc(void)
{
	struct dnv_ch_iter *it;
	int k;

	it = calloc(1, sizeof(*it));
	if (spdk_likely(it != NULL)) {
		return it;
	}
	/* Out of memory: a context kept aside (any owner thread may take one). */
	for (k = 0; k < DNV_ITER_POOL; k++) {
		if (__atomic_exchange_n(&g_dnv_iter_pool_used[k], 1, __ATOMIC_ACQ_REL) == 0) {
			it = &g_dnv_iter_pool[k];
			memset(it, 0, sizeof(*it));
			it->from_pool = true;
			return it;
		}
	}
	/* Dropping the operation could close a descriptor under a channel
	 * (detach) or hang a control step; nothing is left to run with. */
	SPDK_ERRLOG("out of memory for a channel iteration\n");
	abort();
	return NULL;
}

static void
dnv_iter_free(struct dnv_ch_iter *it)
{
	if (it->from_pool) {
		__atomic_store_n(&g_dnv_iter_pool_used[it - g_dnv_iter_pool], 0, __ATOMIC_RELEASE);
	} else {
		free(it);
	}
}

static struct dnv_mirror_channel *
dnv_iter_channel(struct spdk_io_channel_iter *i)
{
	return spdk_io_channel_get_ctx(spdk_io_channel_iter_get_channel(i));
}

static void
dnv_ch_leg_iter_done(struct spdk_io_channel_iter *i, int status)
{
	struct dnv_ch_iter *it = spdk_io_channel_iter_get_ctx(i);
	struct dnv_mirror *m = it->m;
	uint8_t slot = it->slot;
	dnv_ch_leg_cb cb = it->leg_cb;
	void *arg = it->arg;

	if (status != 0) {
		SPDK_ERRLOG("mirror %s: slot %u: channel iteration ended with %d\n", dnv_mname(m), slot,
			    status);
	}
	assert(it->chain == NULL);
	dnv_iter_free(it);
	if (cb != NULL) {
		cb(m, slot, arg);
	}
}

static void
dnv_ch_m_iter_done(struct spdk_io_channel_iter *i, int status)
{
	struct dnv_ch_iter *it = spdk_io_channel_iter_get_ctx(i);
	struct dnv_mirror *m = it->m;
	void (*cb)(struct dnv_mirror *m, void *arg) = it->m_cb;
	void *arg = it->arg;

	if (status != 0) {
		SPDK_ERRLOG("mirror %s: channel iteration ended with %d\n", dnv_mname(m), status);
	}
	dnv_iter_free(it);
	if (cb != NULL) {
		cb(m, arg);
	}
}

static void
dnv_ch_attach_visit(struct spdk_io_channel_iter *i)
{
	struct dnv_ch_iter *it = spdk_io_channel_iter_get_ctx(i);
	struct dnv_mirror_channel *ch = dnv_iter_channel(i);
	struct dnv_ch_leg *cl = &ch->legs[it->slot];

	cl->deadline_reported = false;
	/* A detach of the slot still waiting here puts its channel when done;
	 * the park poller then takes a new one (5.9). */
	if (cl->ch == NULL && !cl->detaching) {
		cl->retry_tick = 0;
		if (!dnv_ch_leg_take(ch, it->slot, spdk_get_ticks()) && cl->retry_tick != 0) {
			SPDK_WARNLOG("mirror %s: slot %u: no leg channel on thread %s, retrying\n",
				     dnv_mname(ch->m), it->slot, spdk_thread_get_name(ch->thread));
		}
	}
	spdk_for_each_channel_continue(i, 0);
}

void
dnv_ch_attach_leg(struct dnv_mirror *m, uint8_t slot, dnv_ch_leg_cb cb, void *arg)
{
	struct dnv_ch_iter *it;

	assert(slot < DNV_MIRROR_MAX_SLOTS);
	it = dnv_iter_alloc();
	it->m = m;
	it->slot = slot;
	it->leg_cb = cb;
	it->arg = arg;
	spdk_for_each_channel(m, dnv_ch_attach_visit, it, dnv_ch_leg_iter_done);
}

static void
dnv_ch_detach_visit(struct spdk_io_channel_iter *i)
{
	struct dnv_ch_iter *it = spdk_io_channel_iter_get_ctx(i);
	struct dnv_mirror_channel *ch = dnv_iter_channel(i);
	struct dnv_ch_leg *cl = &ch->legs[it->slot];
	struct dnv_ch_iter *first;

	it->cur = i;
	it->chain = NULL;
	cl->deadline_reported = false;
	cl->retry_tick = 0;

	if (cl->detaching) {
		/* Another detach of this slot waits on this channel: finish
		 * together with it. */
		assert(cl->detach_iter != NULL);
		first = spdk_io_channel_iter_get_ctx(cl->detach_iter);
		it->chain = first->chain;
		first->chain = it;
		return;
	}
	if (cl->ch == NULL) {
		assert(cl->n_inflight == 0);
		spdk_for_each_channel_continue(i, 0);
		return;
	}
	/* New leg IO to the slot fails at once from now on; the channel is put,
	 * and the iteration goes on, when the last leg IO in flight has ended
	 * (dnv_ch_leg_detach_check), so the owner can close the descriptor. */
	cl->detaching = true;
	cl->detach_iter = i;
	dnv_ch_leg_detach_check(ch, it->slot);
}

void
dnv_ch_detach_leg(struct dnv_mirror *m, uint8_t slot, dnv_ch_leg_cb cb, void *arg)
{
	struct dnv_ch_iter *it;

	assert(slot < DNV_MIRROR_MAX_SLOTS);
	/* Before the visits: from here on neither a new channel nor a poller
	 * retry takes a channel of this leg (5.9, 14). A channel that took one
	 * before it saw the flag is visited afterwards and puts it. */
	__atomic_store_n(&m->legs[slot].ch_detaching, true, __ATOMIC_SEQ_CST);
	it = dnv_iter_alloc();
	it->m = m;
	it->slot = slot;
	it->leg_cb = cb;
	it->arg = arg;
	spdk_for_each_channel(m, dnv_ch_detach_visit, it, dnv_ch_leg_iter_done);
}

static void
dnv_ch_release_visit(struct spdk_io_channel_iter *i)
{
	dnv_ch_release_local(dnv_iter_channel(i));
	spdk_for_each_channel_continue(i, 0);
}

void
dnv_ch_release_durable(struct dnv_mirror *m, void (*cb)(struct dnv_mirror *m, void *arg),
		       void *arg)
{
	struct dnv_ch_iter *it;

	/* DESIGN 14 rule 4: the caller stored durable_gen (RELEASE) before this
	 * call; the visits read it with ACQUIRE. */
	it = dnv_iter_alloc();
	it->m = m;
	it->m_cb = cb;
	it->arg = arg;
	spdk_for_each_channel(m, dnv_ch_release_visit, it, dnv_ch_m_iter_done);
}

static void
dnv_ch_fail_visit(struct spdk_io_channel_iter *i)
{
	dnv_ch_fail_parked_local(dnv_iter_channel(i));
	spdk_for_each_channel_continue(i, 0);
}

void
dnv_ch_fail_parked(struct dnv_mirror *m, void (*cb)(struct dnv_mirror *m, void *arg), void *arg)
{
	struct dnv_ch_iter *it;

	it = dnv_iter_alloc();
	it->m = m;
	it->m_cb = cb;
	it->arg = arg;
	spdk_for_each_channel(m, dnv_ch_fail_visit, it, dnv_ch_m_iter_done);
}

void
dnv_ch_leg_reset_done(struct dnv_mirror *m, uint8_t slot)
{
	assert(slot < DNV_MIRROR_MAX_SLOTS);
	/* Channels report a leg's deadline once per value (dnv_deadline_poll). */
	__atomic_fetch_add(&m->legs[slot].reset_seq, 1, __ATOMIC_SEQ_CST);
}
