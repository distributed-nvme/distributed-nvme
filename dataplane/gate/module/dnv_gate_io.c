/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_gate: IO channels, the IO path, the walks over the channels, the
 * channel side of a replay, the age cap and reset (gate/design/DESIGN.md
 * 3, 4, 5.1, 5.3, 5.4, 5.6, 5.7).
 *
 * Every function here but dnv_gate_walk_*, dnv_gate_run_send, the reset
 * message and dnv_gate_zalloc (any thread) runs on a channel thread and
 * touches only its own channel. A channel reads the gate's published record
 * only under the gate's spinlock, at its create and at each walk visit
 * (DESIGN 3); the gate is otherwise reached through atomics (the sequence,
 * the held count, the drain word, the counters) and messages to the gate
 * thread.
 */

#include "spdk/stdinc.h"
#include "spdk/likely.h"
#include "spdk/string.h"
#include "spdk/util.h"
#include "spdk/env.h"

#include "dnv_gate_internal.h"

#ifdef SPDK_UNIT_TEST
int g_dnv_gate_ut_alloc_fail;
#endif

void *
dnv_gate_zalloc(size_t size)
{
#ifdef SPDK_UNIT_TEST
	if (g_dnv_gate_ut_alloc_fail > 0) {
		g_dnv_gate_ut_alloc_fail--;
		return NULL;
	}
#endif
	return calloc(1, size);
}

static inline struct dnv_gate_io *
gate_io(struct spdk_bdev_io *bdev_io)
{
	return (struct dnv_gate_io *)bdev_io->driver_ctx;
}

static inline struct spdk_bdev_io *
gate_bio(struct dnv_gate_io *io)
{
	return spdk_bdev_io_from_ctx(io);
}

/* ------------------------------------------------------------------ */
/* Rules shared with the gate thread                                    */
/* ------------------------------------------------------------------ */

bool
dnv_gate_mode_fails(uint32_t mode, enum spdk_bdev_io_type type)
{
	switch (mode) {
	case DNV_GATE_MODE_FAIL_ALL:
		return true;
	case DNV_GATE_MODE_FAIL_WRITES:
		switch (type) {
		case SPDK_BDEV_IO_TYPE_WRITE:
#ifdef DNV_MUTANT_GATE_WRITE_LEAK
			/* Mutant (DESIGN 12): fail-writes lets a write through. */
			return false;
#else
			return true;
#endif
		case SPDK_BDEV_IO_TYPE_UNMAP:
		case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
			return true;
		default:
			return false;
		}
	default:
		return false;
	}
}

int
dnv_gate_lease_read(const volatile int *flag)
{
#ifdef DNV_MUTANT_GATE_NO_LEASE
	/* Mutant (DESIGN 12): no lease check (neither lost nor not serving). */
	(void)flag;
	return 0;
#else
	return flag != NULL ? __atomic_load_n(flag, __ATOMIC_ACQUIRE) : 0;
#endif
}

bool
dnv_gate_lease_lost(const volatile int *flag)
{
	return dnv_gate_flag_lost(dnv_gate_lease_read(flag));
}

bool
dnv_gate_lease_expired(const volatile uint64_t *until)
{
#ifdef DNV_MUTANT_GATE_NO_LEASE
	/* Mutant (DESIGN 12): no lease check (the expiry neither). */
	(void)until;
	return false;
#else
	return until != NULL && spdk_get_ticks() >= __atomic_load_n(until, __ATOMIC_ACQUIRE);
#endif
}

static void
gate_complete_st(struct spdk_bdev_io *bdev_io, uint16_t st)
{
	spdk_bdev_io_complete_nvme_status(bdev_io, 0, DNV_GATE_SCT(st), DNV_GATE_SC(st));
}

static void
gate_to_app(spdk_msg_fn fn, void *arg)
{
	int rc = spdk_thread_send_msg(spdk_thread_get_app_thread(), fn, arg);

	if (rc != 0) {
		/* Only an exiting app thread refuses a message. */
		SPDK_ERRLOG("gate: cannot send a message to the app thread: %s\n", spdk_strerror(-rc));
		assert(false);
	}
}

/* ------------------------------------------------------------------ */
/* Held IO: the queue, the replay list, the age cap (DESIGN 3, 5.4, 5.7) */
/* ------------------------------------------------------------------ */

static int gate_age_poll(void *arg);

static void
gate_age_start(struct dnv_gate_channel *ch)
{
	if (ch->age_poller == NULL) {
		ch->age_poller = SPDK_POLLER_REGISTER(gate_age_poll, ch, DNV_GATE_AGE_POLL_US);
		if (ch->age_poller == NULL) {
			SPDK_ERRLOG("gate %s: cannot start the age poller\n", ch->g->name);
		}
	}
}

/* Queue an IO (DESIGN 4 step 4, completion step 5), or fail it at once
 * over the queue limit (5.7). Its arrival tick stays. True if it queued. */
static bool
gate_enqueue(struct dnv_gate_channel *ch, struct dnv_gate_io *io)
{
	struct dnv_gate *g = ch->g;
	uint32_t n = __atomic_fetch_add(&g->queued, 1, __ATOMIC_RELAXED);

	if (spdk_unlikely(n >= ch->pub.queue_limit)) {
		__atomic_fetch_sub(&g->queued, 1, __ATOMIC_RELAXED);
		dnv_gate_cnt_inc(&g->cnt.overflowed);
		io->where = DNV_GATE_IO_NONE;
		gate_complete_st(gate_bio(io), ch->pub.over_st);
		return false;
	}
	io->seq = __atomic_fetch_add(&g->next_seq, 1, __ATOMIC_RELAXED);
	io->where = DNV_GATE_IO_QUEUE;
	TAILQ_INSERT_TAIL(&ch->queue, io, link);
	ch->nheld++;
	gate_age_start(ch);
	return true;
}

/* Take a held IO out of its list. */
static void
gate_unhold(struct dnv_gate_channel *ch, struct dnv_gate_io *io)
{
	if (io->where == DNV_GATE_IO_QUEUE) {
		TAILQ_REMOVE(&ch->queue, io, link);
	} else {
		assert(io->where == DNV_GATE_IO_REPLAY);
		TAILQ_REMOVE(&ch->replay, io, link);
	}
	io->where = DNV_GATE_IO_NONE;
	assert(ch->nheld > 0);
	ch->nheld--;
	__atomic_fetch_sub(&ch->g->queued, 1, __ATOMIC_RELAXED);
	if (ch->nheld == 0) {
		/* Nothing held is left to keep later IO behind (DESIGN 4), nor
		 * for a kept hold message to hold (DESIGN 3). */
		ch->self_hold = false;
		ch->hold_unsent = false;
	}
}

/* Which held IO a failing pass takes. */
enum gate_pick {
	GATE_PICK_ALL,
	GATE_PICK_MODE,		/* those the channel's mode fails */
	GATE_PICK_OLD,		/* those that reached the gate 20 s ago or more */
};

/*
 * Fail the held IO of the channel that pick selects, with st or, for
 * aborted, ABORTED. Two passes: the IO are taken out first, then completed,
 * so that an IO submitted again from a completion callback is never seen by
 * this pass.
 */
static uint32_t
gate_fail_held(struct dnv_gate_channel *ch, enum gate_pick pick, uint16_t st, bool aborted,
	       uint64_t *counter)
{
	struct dnv_gate_io_list out = TAILQ_HEAD_INITIALIZER(out);
	struct dnv_gate_io_list *lists[2] = { &ch->replay, &ch->queue };
	struct dnv_gate_io *io, *tmp;
	uint64_t now = spdk_get_ticks();
	uint64_t cap = DNV_GATE_AGE_CAP_MS * spdk_get_ticks_hz() / 1000;
	uint32_t n = 0;
	bool take;
	int l;

	for (l = 0; l < 2; l++) {
		TAILQ_FOREACH_SAFE(io, lists[l], link, tmp) {
			switch (pick) {
			case GATE_PICK_MODE:
				take = dnv_gate_mode_fails(ch->pub.mode, gate_bio(io)->type);
				break;
			case GATE_PICK_OLD:
				take = now - io->arrival >= cap;
				break;
			default:
				take = true;
				break;
			}
			if (take) {
				gate_unhold(ch, io);
				TAILQ_INSERT_TAIL(&out, io, link);
			}
		}
	}
	while ((io = TAILQ_FIRST(&out)) != NULL) {
		TAILQ_REMOVE(&out, io, link);
		n++;
		if (counter != NULL) {
			dnv_gate_cnt_inc(counter);
		}
		if (aborted) {
			spdk_bdev_io_complete(gate_bio(io), SPDK_BDEV_IO_STATUS_ABORTED);
		} else if (pick == GATE_PICK_MODE) {
			gate_complete_st(gate_bio(io), ch->pub.mode_st);
		} else {
			gate_complete_st(gate_bio(io), st);
		}
	}
	return n;
}

static bool gate_resend_hold(struct dnv_gate_channel *ch);

/* DESIGN 5.4: every held IO fails with 3/0x02 20 s after it reached the
 * gate, whatever holds followed. A hold message the channel kept for want
 * of memory is sent again first (DESIGN 3). */
static int
gate_age_poll(void *arg)
{
	struct dnv_gate_channel *ch = arg;
	bool sent;
	uint32_t n;

	sent = gate_resend_hold(ch);
	n = gate_fail_held(ch, GATE_PICK_OLD, DNV_GATE_ST_ANA_INACCESSIBLE, false,
			   &ch->g->cnt.failed_age);
	if (n > 0) {
		SPDK_NOTICELOG("gate %s: %u held IO reached the age cap of %u ms\n", ch->g->name, n,
			       DNV_GATE_AGE_CAP_MS);
	}
	if (ch->nheld == 0) {
		spdk_poller_unregister(&ch->age_poller);
	}
	return n > 0 || sent ? SPDK_POLLER_BUSY : SPDK_POLLER_IDLE;
}

/* ------------------------------------------------------------------ */
/* The drain (DESIGN 5.1)                                               */
/* ------------------------------------------------------------------ */

static void
gate_put_base(struct dnv_gate_channel *ch)
{
	if (ch->base_ch != NULL) {
		spdk_put_io_channel(ch->base_ch);
	}
	ch->base_ch = NULL;
	ch->base_desc = NULL;
	ch->base_bdev = NULL;
}

/* The channel's last IO at the base ended during a drain. */
static void
gate_drain_finish(struct dnv_gate_channel *ch)
{
	struct dnv_gate *g = ch->g;

	gate_put_base(ch);
	ch->draining = false;
	if (dnv_gate_drain_unref(g, ch->drain_id)) {
		gate_to_app(dnv_gate_drain_msg, g);
	}
}

static void
gate_inflight_dec(struct dnv_gate_channel *ch)
{
	assert(ch->inflight > 0);
	ch->inflight--;
	if (ch->inflight == 0 && spdk_unlikely(ch->draining)) {
		gate_drain_finish(ch);
	}
}

/* A drain visits the channel (DESIGN 5.1): put the base channel now if
 * nothing is at the base, else count the channel in the drain and put it
 * when its last IO ends. A visit of a drain that was called off does
 * nothing at all: the call-off's own walk may already have given this
 * channel its base channel back (DESIGN 5.4). */
static void
gate_drain_start(struct dnv_gate_channel *ch, uint32_t drain_id)
{
	if (ch->base_ch == NULL) {
		return;
	}
	if (ch->draining && ch->drain_id == drain_id) {
		return;
	}
	/* The walk's own count is held, so this cannot reach 0. */
	if (!dnv_gate_drain_ref(ch->g, drain_id)) {
		return;
	}
#ifndef DNV_MUTANT_GATE_EARLY_RELEASE
	if (ch->inflight > 0) {
		ch->draining = true;
		ch->drain_id = drain_id;
		return;
	}
#else
	/* Mutant (DESIGN 12): put the base channel without waiting for the IO
	 * in flight; the gate closes the base as soon as the walk ends. */
#endif
	dnv_gate_drain_unref(ch->g, drain_id);
	ch->draining = false;
	gate_put_base(ch);
}

/* ------------------------------------------------------------------ */
/* The IO path (DESIGN 4)                                               */
/* ------------------------------------------------------------------ */

static void gate_base_done(struct spdk_bdev_io *base_io, bool success, void *cb_arg);
static void gate_retry(void *arg);
static void gate_run_ack_check(struct dnv_gate_channel *ch);

static int
gate_base_send(struct dnv_gate_channel *ch, struct spdk_bdev_io *b)
{
	switch (b->type) {
	case SPDK_BDEV_IO_TYPE_READ:
		return spdk_bdev_readv_blocks(ch->base_desc, ch->base_ch, b->u.bdev.iovs,
					      b->u.bdev.iovcnt, b->u.bdev.offset_blocks,
					      b->u.bdev.num_blocks, gate_base_done, b);
	case SPDK_BDEV_IO_TYPE_WRITE:
		return spdk_bdev_writev_blocks(ch->base_desc, ch->base_ch, b->u.bdev.iovs,
					       b->u.bdev.iovcnt, b->u.bdev.offset_blocks,
					       b->u.bdev.num_blocks, gate_base_done, b);
	case SPDK_BDEV_IO_TYPE_UNMAP:
		return spdk_bdev_unmap_blocks(ch->base_desc, ch->base_ch, b->u.bdev.offset_blocks,
					      b->u.bdev.num_blocks, gate_base_done, b);
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		return spdk_bdev_write_zeroes_blocks(ch->base_desc, ch->base_ch,
						     b->u.bdev.offset_blocks, b->u.bdev.num_blocks,
						     gate_base_done, b);
	default:
		return -ENOTSUP;
	}
}

/* -ENOMEM from the base: one wait entry per channel (DESIGN 3), queued at
 * once as SPDK asks. If the base refuses it (it has memory again by then),
 * the retry runs from a message. */
static void
gate_wait(struct dnv_gate_channel *ch)
{
	int rc;

	if (ch->wait_queued) {
		return;
	}
	ch->wait.bdev = ch->base_bdev;
	ch->wait.cb_fn = gate_retry;
	ch->wait.cb_arg = ch;
	rc = spdk_bdev_queue_io_wait(ch->base_bdev, ch->base_ch, &ch->wait);
	if (rc == 0) {
		ch->wait_queued = true;
		return;
	}
	rc = spdk_thread_send_msg(spdk_get_thread(), gate_retry, ch);
	if (rc == 0) {
		ch->wait_queued = true;
		return;
	}
	SPDK_ERRLOG("gate %s: cannot wait for a base bdev_io: %s\n", ch->g->name, spdk_strerror(-rc));
}

static void gate_base_error(struct dnv_gate_channel *ch, struct dnv_gate_io *io, int status,
			    bool nospace, const struct dnv_gate_error *err);

static void
gate_submit_error(struct dnv_gate_channel *ch, struct dnv_gate_io *io, int rc)
{
	struct spdk_bdev_io *b = gate_bio(io);
	struct dnv_gate_error err = {
		.valid = true,
		.status = SPDK_BDEV_IO_STATUS_FAILED,
		.sct = SPDK_NVME_SCT_GENERIC,
		.sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR,
		.io_type = (uint8_t)b->type,
		.offset_blocks = b->u.bdev.offset_blocks,
		.num_blocks = b->u.bdev.num_blocks,
		.count = 1,
	};

	SPDK_ERRLOG("gate %s: the base refused an IO of type %d: %s\n", ch->g->name, b->type,
		    spdk_strerror(-rc));
	io->where = DNV_GATE_IO_NONE;
	gate_inflight_dec(ch);
	/* DESIGN 4 step 5: handled as a base error. */
	gate_base_error(ch, io, SPDK_BDEV_IO_STATUS_FAILED, false, &err);
}

/* Send an IO whose in-flight count is held; -ENOMEM puts it at the head of
 * the retry list. */
static void
gate_submit_base(struct dnv_gate_channel *ch, struct dnv_gate_io *io)
{
	int rc;

	io->where = DNV_GATE_IO_BASE;
	rc = gate_base_send(ch, gate_bio(io));
	if (spdk_likely(rc == 0)) {
		return;
	}
	if (rc == -ENOMEM) {
		io->where = DNV_GATE_IO_RETRY;
		TAILQ_INSERT_HEAD(&ch->retry, io, link);
		gate_wait(ch);
		return;
	}
	gate_submit_error(ch, io, rc);
}

/* DESIGN 4 step 1: the lease. True if the IO was completed. Lost fails
 * every IO; not serving (dnv_gate_internal.h) fails only an IO bound for
 * the base (to_base), as with no base; so does the lease's expiry, which
 * an IO bound for the base meets with the flag at 0. */
static bool
gate_lease_fails(struct dnv_gate_channel *ch, struct dnv_gate_io *io, bool to_base)
{
	int v = dnv_gate_lease_read(ch->pub.lease);

	if (spdk_unlikely(v != 0)) {
		if (to_base || v != DNV_GATE_LEASE_NOT_SERVING) {
			gate_complete_st(gate_bio(io), DNV_GATE_ST_ANA_INACCESSIBLE);
			return true;
		}
		return false;
	}
	if (to_base && spdk_unlikely(dnv_gate_lease_expired(ch->pub.lease_until))) {
		gate_complete_st(gate_bio(io), DNV_GATE_ST_ANA_INACCESSIBLE);
		return true;
	}
	return false;
}

/* DESIGN 4, base completion: the lease again, for an IO that comes back
 * from the base. A success completes with success only while the flag
 * reads 0 and the lease's expiry is ahead; a base error under a lost flag
 * or after the expiry gets 3/0x02 (not serving holds it as usual: its
 * replay checks it again). True if the IO was completed. */
static bool
gate_lease_ends(struct dnv_gate_channel *ch, struct dnv_gate_io *io, bool success)
{
	int v = dnv_gate_lease_read(ch->pub.lease);

	if (spdk_likely(v == 0)) {
		if (spdk_likely(!dnv_gate_lease_expired(ch->pub.lease_until))) {
			return false;
		}
	} else if (!success && v == DNV_GATE_LEASE_NOT_SERVING) {
		return false;
	}
	gate_complete_st(gate_bio(io), DNV_GATE_ST_ANA_INACCESSIBLE);
	return true;
}

/* DESIGN 4 step 3: the mode. True if the IO was completed. */
static bool
gate_mode_fails_io(struct dnv_gate_channel *ch, struct dnv_gate_io *io)
{
	struct spdk_bdev_io *b = gate_bio(io);

	if (spdk_unlikely(dnv_gate_mode_fails(ch->pub.mode, b->type))) {
		gate_complete_st(b, ch->pub.mode_st);
		return true;
	}
	return false;
}

/* The lease, then the mode (a base error, DESIGN 4 base completion steps 1
 * and 2). True if the IO was completed. Not serving holds a base error as
 * usual: only a lost lease or its expiry fails it here. */
static bool
gate_lease_mode(struct dnv_gate_channel *ch, struct dnv_gate_io *io)
{
	return gate_lease_ends(ch, io, false) || gate_mode_fails_io(ch, io);
}

/*
 * Admit an IO (DESIGN 4): the lease (not serving: 3/0x02 when the IO does
 * not queue, as with no base); no base (when the IO does not queue): 3/0x02
 * whatever the mode (DESIGN 1.7); the mode; the queue (not for a replayed
 * IO, which is admitted again with steps 1, 2, 3 and 5); the base.
 */
static void
gate_admit(struct dnv_gate_channel *ch, struct dnv_gate_io *io, bool replayed)
{
	bool queue = !replayed && (ch->pub.admit == DNV_GATE_ADMIT_QUEUE || ch->self_hold);

	if (gate_lease_fails(ch, io, !queue)) {
		return;
	}
	if (!queue && spdk_unlikely(ch->base_ch == NULL || ch->draining)) {
		gate_complete_st(gate_bio(io), DNV_GATE_ST_ANA_INACCESSIBLE);
		return;
	}
	if (gate_mode_fails_io(ch, io)) {
		return;
	}
	if (queue) {
		gate_enqueue(ch, io);
		return;
	}
	ch->inflight++;
	if (spdk_unlikely(!TAILQ_EMPTY(&ch->retry))) {
		/* Behind the IO that waits for memory (DESIGN 3). */
		io->where = DNV_GATE_IO_RETRY;
		TAILQ_INSERT_TAIL(&ch->retry, io, link);
		return;
	}
	gate_submit_base(ch, io);
}

/* The base has a bdev_io again: send the waiting IO in order; each checks
 * the lease, the base and the mode again (DESIGN 4 step 5). */
static void
gate_retry(void *arg)
{
	struct dnv_gate_channel *ch = arg;
	struct dnv_gate_io *io;
	int rc;

	ch->wait_queued = false;
	while ((io = TAILQ_FIRST(&ch->retry)) != NULL) {
		TAILQ_REMOVE(&ch->retry, io, link);
		io->where = DNV_GATE_IO_NONE;
		if (gate_lease_fails(ch, io, true)) {
			gate_inflight_dec(ch);
			continue;
		}
		if (spdk_unlikely(ch->base_ch == NULL)) {
			gate_inflight_dec(ch);
			gate_complete_st(gate_bio(io), DNV_GATE_ST_ANA_INACCESSIBLE);
			continue;
		}
		if (gate_mode_fails_io(ch, io)) {
			gate_inflight_dec(ch);
			continue;
		}
		io->where = DNV_GATE_IO_BASE;
		rc = gate_base_send(ch, gate_bio(io));
		if (rc == -ENOMEM) {
			io->where = DNV_GATE_IO_RETRY;
			TAILQ_INSERT_HEAD(&ch->retry, io, link);
			gate_wait(ch);
			return;
		}
		if (rc != 0) {
			gate_submit_error(ch, io, rc);
		}
	}
	gate_run_ack_check(ch);
}

/* A hold message to the gate thread; false without memory. */
static bool
gate_hold_msg(struct dnv_gate_channel *ch, const struct dnv_gate_error *err, uint64_t r1_gen,
	      bool no_space)
{
	struct dnv_gate_hold_msg *m = dnv_gate_zalloc(sizeof(*m));

	if (m == NULL) {
		return false;
	}
	m->g = ch->g;
	m->error = *err;
	m->r1_gen = r1_gen;
	m->no_space = no_space;
	gate_to_app(dnv_gate_on_hold, m);
	return true;
}

/* The hold message the channel kept for want of memory (DESIGN 3), sent
 * again: by the channel's next base error, and at each period of its age
 * poller. A channel that holds nothing any more drops it: nothing is left
 * for the gate to hold. True if it was sent now. */
static bool
gate_resend_hold(struct dnv_gate_channel *ch)
{
	if (!ch->hold_unsent) {
		return false;
	}
	if (ch->nheld == 0) {
		ch->hold_unsent = false;
		return false;
	}
	if (!gate_hold_msg(ch, &ch->unsent_error, ch->unsent_gen, ch->unsent_no_space)) {
		return false;
	}
	ch->hold_unsent = false;
	SPDK_NOTICELOG("gate %s: a base error kept for want of memory is reported\n", ch->g->name);
	return true;
}

/*
 * Tell the gate thread about a base error that queued (DESIGN 5.2), a
 * no-space answer (no_space) or another error. Without memory a channel
 * that holds IO keeps the message (DESIGN 3), one for all its errors until
 * it is sent: the first error, unless it was a no-space answer and another
 * error followed, which makes it a hold on error; the generation of the
 * newest. A channel that holds nothing (the IO went over the queue limit)
 * has nothing for the gate to hold, and its message is dropped.
 */
static void
gate_send_hold(struct dnv_gate_channel *ch, const struct dnv_gate_error *err, bool no_space)
{
	gate_resend_hold(ch);
	if (!ch->hold_unsent && gate_hold_msg(ch, err, ch->r1_gen, no_space)) {
		return;
	}
	if (ch->nheld == 0) {
		SPDK_ERRLOG("gate %s: no memory to report a base error\n", ch->g->name);
		return;
	}
	if (!ch->hold_unsent) {
		SPDK_ERRLOG("gate %s: no memory to report a base error; the channel sends it again "
			    "while it holds IO\n", ch->g->name);
		ch->unsent_error = *err;
		ch->unsent_no_space = no_space;
	} else if (ch->unsent_no_space && !no_space) {
		ch->unsent_error = *err;
		ch->unsent_no_space = false;
	}
	ch->hold_unsent = true;
	ch->unsent_gen = ch->r1_gen;
}

/* A base IO ended in error (DESIGN 4, base completion). The status and its
 * detail are already in the gate IO. */
static void
gate_base_error(struct dnv_gate_channel *ch, struct dnv_gate_io *io, int status, bool nospace,
		const struct dnv_gate_error *err)
{
	struct spdk_bdev_io *b = gate_bio(io);

	if (nospace && !ch->pub.hold_on_no_space) {
		/* No-space passes through unless its hold is on (DESIGN 1.9). */
		spdk_bdev_io_complete(b, status);
		return;
	}
	if (gate_lease_mode(ch, io)) {
		return;
	}
	if (nospace) {
		/* The hold on no-space (DESIGN 5.2): an IO that fails after a
		 * release never queues (DESIGN 4). */
		if (!ch->pub.hold_ok) {
			spdk_bdev_io_complete(b, status);
			return;
		}
		if (gate_enqueue(ch, io)) {
			ch->self_hold = true;
		}
		gate_send_hold(ch, err, true);
		return;
	}
	if (!ch->pub.hold_on_error) {
		spdk_bdev_io_complete(b, status);
		return;
	}
	if (!ch->pub.hold_ok) {
		gate_complete_st(b, ch->pub.end_st);
		return;
	}
#ifdef DNV_MUTANT_GATE_ERROR_UP
	/* Mutant (DESIGN 12): the error passes up while hold-on-error is on. */
	spdk_bdev_io_complete(b, status);
	return;
#endif
	/* Its own hold, only if the IO queued: one over the limit has completed,
	 * and nothing on this channel would end the hold (DESIGN 4). The gate
	 * is told either way. */
	if (gate_enqueue(ch, io)) {
		ch->self_hold = true;
	}
	gate_send_hold(ch, err, false);
}

static void
gate_base_done(struct spdk_bdev_io *base_io, bool success, void *cb_arg)
{
	struct spdk_bdev_io *b = cb_arg;
	struct dnv_gate_io *io = gate_io(b);
	struct dnv_gate_channel *ch = io->ch;
	struct dnv_gate_error err;
	uint32_t cdw0;
	int status, sct, sc, aio;
	bool nospace;

	io->where = DNV_GATE_IO_NONE;
	if (spdk_likely(success)) {
		/* The free may run this channel's retry (DESIGN 3): the IO stays
		 * counted until it returns. */
		spdk_bdev_free_io(base_io);
		gate_inflight_dec(ch);
		/* DESIGN 4: the lease, checked again as the IO comes back, so
		 * that nothing below the gate completes with success once the
		 * lease ended or the flag left 0. */
		if (spdk_unlikely(gate_lease_ends(ch, io, true))) {
			return;
		}
		spdk_bdev_io_complete(b, SPDK_BDEV_IO_STATUS_SUCCESS);
		return;
	}
	/* The base's status and its detail, into the gate IO (DESIGN 2). */
	status = spdk_bdev_io_set_base_io_status(b, base_io);
	spdk_bdev_io_get_nvme_status(base_io, &cdw0, &sct, &sc);
	spdk_bdev_io_get_aio_status(base_io, &aio);
	nospace = (status == SPDK_BDEV_IO_STATUS_NVME_ERROR && sct == SPDK_NVME_SCT_GENERIC &&
		   sc == SPDK_NVME_SC_CAPACITY_EXCEEDED) ||
		  (status == SPDK_BDEV_IO_STATUS_AIO_ERROR && aio == -ENOSPC);
	memset(&err, 0, sizeof(err));
	err.valid = true;
	err.status = status;
	err.sct = (uint8_t)sct;
	err.sc = (uint8_t)sc;
	err.io_type = (uint8_t)b->type;
	err.offset_blocks = b->u.bdev.offset_blocks;
	err.num_blocks = b->u.bdev.num_blocks;
	err.count = 1;
	spdk_bdev_free_io(base_io);
	gate_inflight_dec(ch);
	gate_base_error(ch, io, status, nospace, &err);
}

static void
gate_get_buf_cb(struct spdk_io_channel *_ch, struct spdk_bdev_io *b, bool success)
{
	if (!success) {
		spdk_bdev_io_complete(b, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
	gate_admit(spdk_io_channel_get_ctx(_ch), gate_io(b), false);
}

/* ------------------------------------------------------------------ */
/* Reset (DESIGN 5.6)                                                   */
/* ------------------------------------------------------------------ */

static void
gate_reset_complete(void *arg)
{
	struct spdk_bdev_io *b = arg;

	spdk_bdev_io_complete(b, SPDK_BDEV_IO_STATUS_SUCCESS);
}

static void
gate_reset_walked(struct dnv_gate_walk *w)
{
	int rc = spdk_thread_send_msg(w->reset_thread, gate_reset_complete, w->reset_io);

	if (rc != 0) {
		SPDK_ERRLOG("gate %s: cannot complete a reset: %s\n", w->g->name, spdk_strerror(-rc));
	}
}

static void
gate_reset_fail(void *arg)
{
	spdk_bdev_io_complete(arg, SPDK_BDEV_IO_STATUS_FAILED);
}

/* On the gate thread: one walk fails every channel's held IO with ABORTED;
 * then the reset completes on its own thread. Never passed down. */
static void
gate_reset_msg(void *arg)
{
	struct spdk_bdev_io *b = arg;
	struct dnv_gate_io *io = gate_io(b);
	struct dnv_gate *g = io->ch->g;
	struct spdk_thread *t = spdk_io_channel_get_thread(spdk_io_channel_from_ctx(io->ch));
	struct dnv_gate_walk *w;

	w = dnv_gate_walk_new(g, DNV_GATE_WALK_RESET, gate_reset_walked);
	if (w == NULL) {
		SPDK_ERRLOG("gate %s: no memory for a reset\n", g->name);
		if (spdk_thread_send_msg(t, gate_reset_fail, b) != 0) {
			assert(false);
		}
		return;
	}
	w->reset_io = b;
	w->reset_thread = t;
	SPDK_NOTICELOG("gate %s: reset; %u held IO are aborted\n", g->name, dnv_gate_queued(g));
	dnv_gate_walk_start(w);
}

/* ------------------------------------------------------------------ */
/* bdev function table entries                                          */
/* ------------------------------------------------------------------ */

void
dnv_gate_submit_request(struct spdk_io_channel *_ch, struct spdk_bdev_io *b)
{
	struct dnv_gate_channel *ch = spdk_io_channel_get_ctx(_ch);
	struct dnv_gate_io *io = gate_io(b);

	memset(io, 0, sizeof(*io));
	io->ch = ch;
	io->arrival = spdk_get_ticks();

	switch (b->type) {
	case SPDK_BDEV_IO_TYPE_RESET:
		gate_to_app(gate_reset_msg, b);
		return;
	case SPDK_BDEV_IO_TYPE_READ:
		if (b->u.bdev.iovs == NULL || b->u.bdev.iovs[0].iov_base == NULL) {
			spdk_bdev_io_get_buf(b, gate_get_buf_cb,
					     b->u.bdev.num_blocks * (uint64_t)b->bdev->blocklen);
			return;
		}
		gate_admit(ch, io, false);
		return;
	case SPDK_BDEV_IO_TYPE_WRITE:
	case SPDK_BDEV_IO_TYPE_UNMAP:
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		gate_admit(ch, io, false);
		return;
	default:
		/* Not advertised (DESIGN 1.2). */
		spdk_bdev_io_complete(b, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
}

bool
dnv_gate_io_type_supported(void *ctx, enum spdk_bdev_io_type type)
{
	switch (type) {
	case SPDK_BDEV_IO_TYPE_READ:
	case SPDK_BDEV_IO_TYPE_WRITE:
	case SPDK_BDEV_IO_TYPE_UNMAP:
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
	case SPDK_BDEV_IO_TYPE_RESET:
		return true;
	default:
		/* No flush, abort, compare, zcopy or NVMe passthrough: the types
		 * are fixed at registration, whatever the base (DESIGN 1.2). */
		return false;
	}
}

struct spdk_io_channel *
dnv_gate_get_io_channel(void *ctx)
{
	return spdk_get_io_channel(ctx);
}

int
dnv_gate_get_ctx_size(void)
{
	return sizeof(struct dnv_gate_io);
}

/* ------------------------------------------------------------------ */
/* Channels (DESIGN 3)                                                  */
/* ------------------------------------------------------------------ */

static void
gate_copy_pub(struct dnv_gate_channel *ch)
{
	struct dnv_gate *g = ch->g;

	spdk_spin_lock(&g->lock);
	ch->pub = g->pub;
	spdk_spin_unlock(&g->lock);
}

/* A base channel where there is none and the record names a base. */
static void
gate_take_base(struct dnv_gate_channel *ch)
{
	struct spdk_io_channel *bch;

	if (ch->base_ch != NULL || ch->pub.desc == NULL) {
		return;
	}
	bch = spdk_bdev_get_io_channel(ch->pub.desc);
	if (bch == NULL) {
		/* Its IO fails with 3/0x02 (DESIGN 4 step 2). */
		SPDK_ERRLOG("gate %s: no IO channel of the base on thread %s\n", ch->g->name,
			    spdk_thread_get_name(spdk_get_thread()));
		return;
	}
	ch->base_ch = bch;
	ch->base_desc = ch->pub.desc;
	ch->base_bdev = ch->pub.bdev;
}

int
dnv_gate_ch_create(void *io_device, void *ctx_buf)
{
	struct dnv_gate *g = io_device;
	struct dnv_gate_channel *ch = ctx_buf;

	memset(ch, 0, sizeof(*ch));
	ch->g = g;
	TAILQ_INIT(&ch->retry);
	TAILQ_INIT(&ch->queue);
	TAILQ_INIT(&ch->replay);
	/* A channel created later reads the new record (DESIGN 3), and takes
	 * the generation of the last R1 (DESIGN 5.2): R1 never collects its
	 * queue. */
	gate_copy_pub(ch);
	ch->r1_gen = ch->pub.r1_gen;
	if (ch->pub.desc != NULL) {
		gate_take_base(ch);
		if (ch->base_ch == NULL) {
			return -ENOMEM;
		}
	}
	return 0;
}

void
dnv_gate_ch_destroy(void *io_device, void *ctx_buf)
{
	struct dnv_gate_channel *ch = ctx_buf;

	/* The layer destroys a channel only with no IO outstanding (DESIGN 2):
	 * nothing is held, waiting or at the base. */
	if (ch->nheld != 0 || !TAILQ_EMPTY(&ch->retry) || ch->inflight != 0 || ch->r1_ref != NULL) {
		SPDK_ERRLOG("gate %s: channel destroyed with %u held and %" PRIu64 " in flight\n",
			    ch->g->name, ch->nheld, ch->inflight);
		assert(false);
	}
	spdk_poller_unregister(&ch->age_poller);
	gate_put_base(ch);
}

/* ------------------------------------------------------------------ */
/* Replay, the channel side (DESIGN 5.3)                                */
/* ------------------------------------------------------------------ */

/* R1: move the queue to the replay list and copy the seq values into the
 * resume's array; hold one more reference on a channel with IO to replay.
 * A base error from here on belongs to this resume (DESIGN 5.2). */
static void
gate_r1(struct dnv_gate_channel *ch, uint64_t gen)
{
	struct dnv_gate *g = ch->g;
	struct dnv_gate_rsm *rsm = g->rsm;
	struct dnv_gate_run_ent *ents;
	struct dnv_gate_io *io;
	size_t cap;

	ch->replaying = true;
	ch->r1_gen = gen;
	ch->self_hold = false;
	/* A hold message still kept here is for an IO that failed before this
	 * R1, which this replay sends again (DESIGN 5.2). */
	ch->hold_unsent = false;
	while ((io = TAILQ_FIRST(&ch->queue)) != NULL) {
		TAILQ_REMOVE(&ch->queue, io, link);
		io->where = DNV_GATE_IO_REPLAY;
#ifdef DNV_MUTANT_GATE_REPLAY_UNORDERED
		/* Mutant (DESIGN 12): R1 takes the queue last-first. */
		TAILQ_INSERT_HEAD(&ch->replay, io, link);
#else
		TAILQ_INSERT_TAIL(&ch->replay, io, link);
#endif
	}
	if (TAILQ_EMPTY(&ch->replay) || rsm == NULL) {
		return;
	}
	TAILQ_FOREACH(io, &ch->replay, link) {
		if (rsm->nents == rsm->cap) {
			cap = rsm->cap == 0 ? 64 : rsm->cap * 2;
			ents = realloc(rsm->ents, cap * sizeof(*ents));
			if (ents == NULL) {
				/* R3 re-admits per channel instead (order per channel only). */
				rsm->alloc_failed = true;
				break;
			}
			rsm->ents = ents;
			rsm->cap = cap;
		}
		rsm->ents[rsm->nents].seq = io->seq;
		rsm->ents[rsm->nents].ch = spdk_io_channel_from_ctx(ch);
		rsm->nents++;
	}
	if (ch->r1_ref == NULL) {
		/* The same channel, one more reference (DESIGN 5.3). */
		ch->r1_ref = spdk_get_io_channel(g);
		assert(ch->r1_ref == spdk_io_channel_from_ctx(ch));
	}
}

/* R3: re-admit what is left in order and pass again, unless a base error
 * queued here during the replay (then the gate holds again). */
static void
gate_r3(struct dnv_gate_channel *ch)
{
	struct spdk_io_channel *ref = ch->r1_ref;
	struct dnv_gate_io *io;

	ch->replaying = false;
	if (!ch->self_hold) {
		while ((io = TAILQ_FIRST(&ch->replay)) != NULL) {
			gate_unhold(ch, io);
			gate_admit(ch, io, true);
		}
		while (!ch->self_hold && (io = TAILQ_FIRST(&ch->queue)) != NULL) {
			gate_unhold(ch, io);
			gate_admit(ch, io, true);
		}
	}
	ch->r1_ref = NULL;
	if (ref != NULL) {
		spdk_put_io_channel(ref);
	}
}

static void
gate_run_ack_msg(void *arg)
{
	struct dnv_gate_walk *w = arg;
	struct dnv_gate *g = w->g;

	if (g->rsm != NULL) {
		g->rsm->replayed += w->sum;
	}
	free(w);
	dnv_gate_run_acked(g);
}

static void
gate_run_ack_check(struct dnv_gate_channel *ch)
{
	struct dnv_gate_walk *w = ch->run_ack;

	if (w != NULL && TAILQ_EMPTY(&ch->retry)) {
		ch->run_ack = NULL;
		gate_to_app(gate_run_ack_msg, w);
	}
}

/* R2, on the run's channel: re-admit its replay IO up to the run's last seq;
 * ack once each is at the base or completed. */
static void
gate_run_msg(void *arg)
{
	struct dnv_gate_walk *w = arg;
	struct dnv_gate_channel *ch = spdk_io_channel_get_ctx(w->arg);
	struct dnv_gate_io *io;

	while ((io = TAILQ_FIRST(&ch->replay)) != NULL && io->seq <= w->last_seq) {
		gate_unhold(ch, io);
		w->sum++;
		gate_admit(ch, io, true);
	}
	assert(ch->run_ack == NULL);
	ch->run_ack = w;
	gate_run_ack_check(ch);
}

int
dnv_gate_run_send(struct dnv_gate *g, uint64_t last_seq, struct spdk_io_channel *_ch)
{
	struct dnv_gate_walk *w = dnv_gate_zalloc(sizeof(*w));
	int rc;

	if (w == NULL) {
		return -ENOMEM;
	}
	w->g = g;
	w->last_seq = last_seq;
	w->arg = _ch;
	rc = spdk_thread_send_msg(spdk_io_channel_get_thread(_ch), gate_run_msg, w);
	if (rc != 0) {
		free(w);
	}
	return rc;
}

/* ------------------------------------------------------------------ */
/* Walks (DESIGN 3: publish, then walk)                                 */
/* ------------------------------------------------------------------ */

static void
gate_visit(struct spdk_io_channel_iter *i)
{
	struct dnv_gate_walk *w = spdk_io_channel_iter_get_ctx(i);
	struct dnv_gate_channel *ch = spdk_io_channel_get_ctx(spdk_io_channel_iter_get_channel(i));

	gate_copy_pub(ch);
	if (ch->nheld == 0) {
		/* Nothing held here: nothing to keep later IO behind (DESIGN 4),
		 * nor for a kept hold message to hold (DESIGN 3). */
		ch->self_hold = false;
		ch->hold_unsent = false;
	}
	switch (w->kind) {
	case DNV_GATE_WALK_BASE:
		/* Attach, R0 and the call-off of a drain (DESIGN 5.4): the drain,
		 * if any, no longer counts this channel. */
		ch->draining = false;
		gate_take_base(ch);
		break;
	case DNV_GATE_WALK_DRAIN:
		gate_drain_start(ch, (uint32_t)w->drain_id);
		break;
	case DNV_GATE_WALK_R1:
		gate_r1(ch, w->last_seq);
		break;
	case DNV_GATE_WALK_R3:
		gate_r3(ch);
		break;
	case DNV_GATE_WALK_FAIL:
		gate_fail_held(ch, GATE_PICK_ALL, w->st, false, w->counter);
		break;
	case DNV_GATE_WALK_RELEASE:
		gate_fail_held(ch, GATE_PICK_ALL, w->st, false, w->counter);
		ch->self_hold = false;
		if (w->drain) {
			gate_drain_start(ch, (uint32_t)w->drain_id);
		}
		break;
	case DNV_GATE_WALK_RESET:
		gate_fail_held(ch, GATE_PICK_ALL, 0, true, &w->g->cnt.failed_reset);
		break;
	case DNV_GATE_WALK_MODE:
		gate_fail_held(ch, GATE_PICK_MODE, 0, false, NULL);
		break;
	case DNV_GATE_WALK_COUNT:
		w->sum += ch->inflight;
		break;
	default:
		break;
	}
	spdk_for_each_channel_continue(i, 0);
}

/* The walk ends on the gate thread. done may start the same embedded object
 * again, or free the resume that holds it: w is not touched after it. */
static void
gate_walk_end(struct spdk_io_channel_iter *i, int status)
{
	struct dnv_gate_walk *w = spdk_io_channel_iter_get_ctx(i);
	struct dnv_gate *g = w->g;
	dnv_gate_walk_done done = w->done;
	bool embedded = w->embedded;

	DNV_GATE_ASSERT_APP();
	assert(g->walks > 0);
	g->walks--;
	if (embedded) {
		w->busy = false;
	}
	if (done != NULL) {
		done(w);
	}
	if (!embedded) {
		free(w);
	}
	dnv_gate_walk_finished(g);
}

static void
gate_walk_set(struct dnv_gate_walk *w, struct dnv_gate *g, enum dnv_gate_walk_kind kind,
	      dnv_gate_walk_done done, bool embedded)
{
	memset(w, 0, sizeof(*w));
	w->g = g;
	w->kind = kind;
	w->done = done;
	w->embedded = embedded;
	w->busy = true;
}

struct dnv_gate_walk *
dnv_gate_walk_new(struct dnv_gate *g, enum dnv_gate_walk_kind kind, dnv_gate_walk_done done)
{
	struct dnv_gate_walk *w = dnv_gate_zalloc(sizeof(*w));

	if (w != NULL) {
		gate_walk_set(w, g, kind, done, false);
	}
	return w;
}

void
dnv_gate_walk_init(struct dnv_gate_walk *w, struct dnv_gate *g, enum dnv_gate_walk_kind kind,
		   dnv_gate_walk_done done)
{
	DNV_GATE_ASSERT_APP();
	assert(!w->busy);
	gate_walk_set(w, g, kind, done, true);
}

void
dnv_gate_walk_start(struct dnv_gate_walk *w)
{
	DNV_GATE_ASSERT_APP();
	w->g->walks++;
	spdk_for_each_channel(w->g, gate_visit, w, gate_walk_end);
}
