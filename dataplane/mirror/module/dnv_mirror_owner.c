/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_mirror owner-side control (DESIGN.md 6, 9.1, 14):
 *  - leg failure reports from channel threads, failing a leg, the leg-set
 *    word (DESIGN 4, 9.1, 14 rules 2 and 3);
 *  - the superblock writer (DESIGN 6.2 to 6.5, 9.5, 10 step 4): one write at
 *    a time, derived from the in-memory leg states when it starts, so that
 *    requests merge; durable only once it is on every leg it names healthy;
 *    the anchor rule (6.4);
 *  - bucket barriers and epoch drains (DESIGN 14 rules 1 and 2);
 *  - leg resets on a deadline (DESIGN 5.7), REMOVE events (DESIGN 2, 9.1);
 *  - the owner poller: drain waits, epoch drains, timers, stuck-writer
 *    retries, deferred callbacks.
 *
 * Everything here runs on the mirror's owner thread except the two entry
 * points documented as "any thread" (dnv_owner_report_failure,
 * dnv_owner_report_deadline) and dnv_fail_report_alloc. Nothing blocks the
 * owner thread: every wait is a callback or a poller check.
 */

#include "spdk/stdinc.h"
#include "spdk/bdev.h"
#include "spdk/bdev_module.h"
#include "spdk/thread.h"
#include "spdk/queue.h"
#include "spdk/util.h"
#include "spdk/string.h"
#include "spdk/log.h"
#include "spdk/env.h"

#include "dnv_mirror_internal.h"

/* ------------------------------------------------------------------ */
/* Private types                                                       */
/* ------------------------------------------------------------------ */

/* Node kinds. One node type serves every list of this file. */
enum owner_node_kind {
	OWNER_NODE_SBW_REQ = 0,		/* dnv_sbw_request / orderly callback */
	OWNER_NODE_OWNER_CB,		/* barrier wait, epoch waiter, timer */
	OWNER_NODE_REPLY,		/* fail report whose reply could not be sent yet */
};

/*
 * The header names this type for m->sbw.reqs / inflight_reqs; it is private
 * to this file. Nodes come from a per-mirror pool (preallocated at init,
 * grown with calloc) so that waiting never depends on a small allocation.
 */
struct dnv_sbw_req {
	TAILQ_ENTRY(dnv_sbw_req)	link;
	SLIST_ENTRY(dnv_sbw_req)	alloc_link;	/* heap nodes only */
	bool				heap;
	uint8_t				kind;		/* enum owner_node_kind */
	uint8_t				promote_mask;	/* SBW_REQ: promotions this request carries */
	int				rc;		/* SBW_REQ: result when delivered */
	dnv_sbw_cb			sbw_cb;
	dnv_owner_cb			owner_cb;
	void				*arg;
	uint64_t			tick;		/* timers: due tick */
	uint32_t			bucket;		/* barrier waits */
};

TAILQ_HEAD(owner_list, dnv_sbw_req);

/* Move every node of src to the tail of dst (works for any TAILQ heads of
 * struct dnv_sbw_req, including the header's anonymous ones). */
#define OWNER_LIST_MOVE(dst, src) do {					\
		struct dnv_sbw_req *_r;					\
		while ((_r = TAILQ_FIRST(src)) != NULL) {		\
			TAILQ_REMOVE(src, _r, link);			\
			TAILQ_INSERT_TAIL(dst, _r, link);		\
		}							\
	} while (0)

/* The superblock write in flight (DESIGN 6.2). */
struct owner_sbw_write {
	bool		active;		/* IO in flight, or result waiting for the poller */
	bool		result_deferred; /* nothing was submitted: the poller handles the result */
	bool		invalid;	/* derived superblock failed its sanity check: not written */
	bool		orderly;	/* DESIGN 10 step 4 attempt */
	dnv_sbw_cb	orderly_cb;
	void		*orderly_arg;
	uint64_t	gen;
	struct dnv_sb	sb;		/* the copy on the healthy legs (leg_uuid zero) */
	uint8_t		healthy;	/* N: slots the superblock names healthy */
	uint8_t		promote;	/* promoting slots in N (9.3 step 3) */
	uint8_t		failing;	/* FAILING slots, written OUT */
	uint8_t		removed;	/* REMOVED slots, written EMPTY on the healthy legs (9.5) */
	uint8_t		targets;	/* N only: a REMOVED leg's own copy is a separate write
					 * after this one is durable (DESIGN_ISSUES.md 11) */
	uint8_t		failed;		/* targets whose write failed or could not be sent */
	uint8_t		inflight;	/* targets with IO still in flight */
	uint32_t	outstanding;
	int		sct[DNV_MIRROR_MAX_SLOTS];
	int		sc[DNV_MIRROR_MAX_SLOTS];
};

/* One leg reset (DESIGN 5.7); one at a time per leg. */
struct owner_reset {
	struct owner_priv	*priv;
	uint8_t			slot;
	struct spdk_io_channel	*ch;
};

struct owner_priv {
	struct dnv_mirror	*m;		/* NULL once fini ran */
	struct spdk_poller	*poller;
	bool			dead;		/* fini ran; free when refs and depth are 0 */
	uint32_t		refs;		/* async ops holding priv: sb IO, resets, detaches */
	uint32_t		depth;		/* entry points on the stack that may run callbacks */

	/* Node pool. */
	struct dnv_sbw_req	*node_array;
	struct owner_list	free_nodes;
	SLIST_HEAD(, dnv_sbw_req) heap_nodes;

	/* Waits and timers (owner poller). */
	struct owner_list	waits;		/* barrier drain waits */
	struct owner_list	timers;
	struct owner_list	epoch_waiters;	/* covered by the flip in progress */
	struct owner_list	epoch_queue;	/* wait for the next flip */
	bool			epoch_active;
	uint64_t		epoch_old;
	struct owner_list	done;		/* superblock callbacks to deliver from the poller */
	struct owner_list	replies;	/* fail-report replies to resend */

	/* Deadlines and resets (DESIGN 5.7). */
	uint32_t		deadline_pending;	/* atomic: slots reported by channels */
	uint8_t			reset_retry;
	uint64_t		reset_retry_tick[DNV_MIRROR_MAX_SLOTS];
	struct owner_reset	resets[DNV_MIRROR_MAX_SLOTS];

	/* REMOVE events seen before the writer was set up. */
	uint8_t			removed_pending;

	/* Superblock writer. */
	bool			sbw_ready;	/* dnv_sbw_init done */
	uint8_t			promote_claimed; /* promoting slots owned by a live request */
	struct owner_sbw_write	w;
	struct dnv_legio	sb_lio[DNV_MIRROR_MAX_SLOTS];

	/*
	 * Removed legs' own "removed" copies (DESIGN_ISSUES.md 11): one-shot
	 * writes made only after the remove superblock is durable on the
	 * remaining healthy legs; the leg is detached and closed after it.
	 */
	uint8_t			tomb_inflight;	/* slots whose own copy is being written */
	struct dnv_legio	tomb_lio[DNV_MIRROR_MAX_SLOTS];

	/* Leg closes done by this file (REMOVE events, removed legs). */
	uint8_t			closing;	/* our detach in progress */
	uint8_t			close_ready;	/* detached; close once sb IO / reset ended */
	uint8_t			empty_after;	/* REMOVED leg: state EMPTY once closed */
	uint8_t			foreign_close;	/* somebody else detaches it; wait for desc NULL */
};

#define OWNER_RESET_RETRY_MS	100	/* no channel for a reset: try again */
#define OWNER_POOL_EXTRA	64	/* pool nodes beyond one wait per bucket */

static int owner_poll(void *arg);
static bool sbw_maybe_start(struct dnv_mirror *m);
static void owner_close_progress(struct owner_priv *priv);

/* ------------------------------------------------------------------ */
/* Small helpers                                                       */
/* ------------------------------------------------------------------ */

static inline struct owner_priv *
owner_priv(struct dnv_mirror *m)
{
	/* Written only by the owner thread (init/fini); channel threads read
	 * it with an atomic load (dnv_owner_report_deadline). */
	return m->owner_priv;
}

static inline uint8_t
slot_bit(int slot)
{
	return (uint8_t)(1u << slot);
}

static const char *
owner_reason_str(uint8_t r)
{
	switch (r) {
	case DNV_FAIL_NONE:
		return "none";
	case DNV_FAIL_WRITE_ERROR:
		return "write_error";
	case DNV_FAIL_READ_ERROR:
		return "read_error";
	case DNV_FAIL_DEADLINE:
		return "deadline";
	case DNV_FAIL_REMOVE_EVENT:
		return "remove_event";
	case DNV_FAIL_NO_CHANNEL:
		return "no_channel";
	case DNV_FAIL_RPC:
		return "rpc";
	case DNV_FAIL_SB_WRITE:
		return "sb_write";
	case DNV_FAIL_PROBE:
		return "probe";
	case DNV_FAIL_FILL_IO:
		return "fill_io";
	case DNV_FAIL_LEASE:
		return "lease";
	case DNV_FAIL_FORCED_OUT:
		return "forced_out";
	case DNV_FAIL_ABSENT_AT_START:
		return "absent_at_start";
	default:
		return "unknown";
	}
}

static const char *
owner_leg_name(const struct dnv_mirror_leg *leg)
{
	return leg->bdev_name != NULL ? leg->bdev_name : "(detached)";
}

static uint64_t
owner_wall_ms(void)
{
	struct timespec ts;

	clock_gettime(CLOCK_REALTIME, &ts);
	return (uint64_t)ts.tv_sec * 1000u + (uint64_t)ts.tv_nsec / 1000000u;
}

static void
owner_record_failure(struct dnv_mirror_leg *leg, enum dnv_fail_reason reason, int sct, int sc)
{
	leg->failure.reason = reason;
	leg->failure.sct = sct;
	leg->failure.sc = sc;
	leg->failure.wall_ms = owner_wall_ms();
}

static void
owner_mark_dirty(struct dnv_mirror *m)
{
	/* DESIGN 11.3, 10 step 5: a frozen, deleting or stopped mirror writes
	 * nothing (dnv_writes_forbidden includes STOPPED; DESIGN_ISSUES.md 18). */
	if (!dnv_writes_forbidden(m)) {
		m->sbw.dirty = true;
	}
}

static bool
owner_leg_attached(const struct dnv_mirror_leg *leg)
{
	return leg->desc != NULL && leg->sb_buf != NULL &&
	       !__atomic_load_n(&leg->ch_detaching, __ATOMIC_ACQUIRE);
}

/* ------------------------------------------------------------------ */
/* Node pool                                                           */
/* ------------------------------------------------------------------ */

static struct dnv_sbw_req *
node_get(struct owner_priv *priv)
{
	struct dnv_sbw_req *r = TAILQ_FIRST(&priv->free_nodes);
	bool heap;

	if (r != NULL) {
		TAILQ_REMOVE(&priv->free_nodes, r, link);
	} else {
		r = calloc(1, sizeof(*r));
		if (r == NULL) {
			/* Dropping a wait would leave a barrier up forever and
			 * calling it early would break DESIGN 14 rule 1; there is
			 * no safe way on. The pool makes this practically
			 * unreachable. */
			SPDK_ERRLOG("dnv_mirror: out of memory for an owner node\n");
			abort();
		}
		r->heap = true;
		SLIST_INSERT_HEAD(&priv->heap_nodes, r, alloc_link);
	}
	heap = r->heap;
	r->kind = OWNER_NODE_SBW_REQ;
	r->promote_mask = 0;
	r->rc = 0;
	r->sbw_cb = NULL;
	r->owner_cb = NULL;
	r->arg = NULL;
	r->tick = 0;
	r->bucket = 0;
	r->heap = heap;
	return r;
}

static void
node_put(struct owner_priv *priv, struct dnv_sbw_req *r)
{
	TAILQ_INSERT_HEAD(&priv->free_nodes, r, link);
}

static void
owner_priv_free(struct owner_priv *priv)
{
	struct dnv_sbw_req *r;

	while ((r = SLIST_FIRST(&priv->heap_nodes)) != NULL) {
		SLIST_REMOVE_HEAD(&priv->heap_nodes, alloc_link);
		free(r);
	}
	free(priv->node_array);
	free(priv);
}

static void
owner_priv_try_free(struct owner_priv *priv)
{
	if (priv->dead && priv->depth == 0 && priv->refs == 0) {
		owner_priv_free(priv);
	}
}

/*
 * Entry points that may run callbacks bracket their work with enter/leave,
 * so that a callback that tears the mirror down (dnv_owner_fini) never
 * frees priv under our feet. leave() returns false when priv is gone or
 * dead: the caller must not touch m or priv afterwards.
 */
static inline void
owner_enter(struct owner_priv *priv)
{
	priv->depth++;
}

static bool
owner_leave(struct owner_priv *priv)
{
	assert(priv->depth > 0);
	priv->depth--;
	if (priv->dead) {
		owner_priv_try_free(priv);
		return false;
	}
	return true;
}

/*
 * Deliver the callbacks queued on list, in order. Each node is returned to
 * the pool before its callback runs. Returns false if fini ran in a
 * callback (stop touching m).
 */
static bool
owner_deliver(struct owner_priv *priv, struct owner_list *list)
{
	struct dnv_sbw_req *r;

	while ((r = TAILQ_FIRST(list)) != NULL) {
		struct dnv_mirror *m = priv->m;
		uint8_t kind = r->kind;
		dnv_sbw_cb scb = r->sbw_cb;
		dnv_owner_cb ocb = r->owner_cb;
		void *arg = r->arg;
		int rc = r->rc;

		TAILQ_REMOVE(list, r, link);
		if (kind == OWNER_NODE_SBW_REQ) {
			priv->promote_claimed &= (uint8_t)~r->promote_mask;
		}
		node_put(priv, r);

		if (kind == OWNER_NODE_SBW_REQ) {
			if (scb != NULL) {
				scb(m, rc, arg);
			}
		} else if (ocb != NULL) {
			ocb(m, arg);
		}
		if (priv->dead) {
			return false;
		}
	}
	return true;
}

/* Queue a superblock callback for delivery from the owner poller (never
 * synchronously from the caller's own call). */
static void
owner_done(struct owner_priv *priv, dnv_sbw_cb cb, void *arg, int rc)
{
	struct dnv_sbw_req *r;

	if (cb == NULL) {
		return;
	}
	r = node_get(priv);
	r->kind = OWNER_NODE_SBW_REQ;
	r->sbw_cb = cb;
	r->arg = arg;
	r->rc = rc;
	TAILQ_INSERT_TAIL(&priv->done, r, link);
}

/* ------------------------------------------------------------------ */
/* Leg-set word (DESIGN 4, 9.1 step 2, 14 rules 2 and 3)               */
/* ------------------------------------------------------------------ */

uint64_t
dnv_sbw_planned_gen(struct dnv_mirror *m)
{
	/* ARCHITECTURE.md "Leg-set word": a lower bound of the generation of
	 * the first write that can carry a change made now. Every write that
	 * starts after the change takes a generation at or above it
	 * (dnv_sbw_next_gen), and its users compare with "at least". */
	return m->sbw.last_gen + 1;
}

uint64_t
dnv_sbw_next_gen(struct dnv_mirror *m)
{
	uint64_t gen = m->sbw.last_gen + 1;

	/* DESIGN 3.2, DESIGN_ISSUES.md 26: never the slot of the last durable
	 * superblock. After a failed attempt the next generation would go to
	 * that slot; one is skipped, so a torn retry cannot leave the leg with
	 * an older superblock than the durable one. */
	if (dnv_sb_slot_of_gen(gen) == dnv_sb_slot_of_gen(m->sbw.durable.generation)) {
		gen++;
	}
	return gen;
}

void
dnv_owner_publish_legset(struct dnv_mirror *m, uint8_t healthy, uint8_t filling)
{
	uint64_t old = __atomic_load_n(&m->legset, __ATOMIC_RELAXED);
	uint8_t old_healthy = DNV_LS_HEALTHY(old);
	uint64_t gen = DNV_LS_GEN(old);

	assert(spdk_get_thread() == m->owner_thread);

	healthy &= 0xFu;
	filling &= 0xFu;
	if (old_healthy & (uint8_t)~healthy) {
		/* DESIGN 9.1 step 2: a leg left the healthy set; writes that see
		 * this word wait for the superblock that records it. */
		gen = spdk_max(gen, dnv_sbw_planned_gen(m));
	} else if (healthy & (uint8_t)~old_healthy) {
		gen = spdk_max(gen, __atomic_load_n(&m->durable_gen, __ATOMIC_ACQUIRE));
	}
	/* DESIGN 14 rule 3: RELEASE, after any todo pointer the caller
	 * published; writes read the word with ACQUIRE. */
	__atomic_store_n(&m->legset, DNV_LS_MAKE(healthy, filling, gen), __ATOMIC_RELEASE);
	SPDK_DEBUGLOG(dnv_mirror, "%s: leg-set healthy 0x%x filling 0x%x decided gen %" PRIu64 "\n",
		      m->name, healthy, filling, gen);
}

/*
 * Keep both masks, raise the decided generation to the planned one. Used
 * when a promotion is abandoned: a superblock naming the leg healthy may be
 * in flight or already on some legs, so writes issued from now on must not
 * be acknowledged before a superblock that no longer names it healthy is
 * durable (DESIGN 6.2, 6.4; DESIGN_ISSUES.md 13, "Abandoned promotion").
 */
static void
owner_bump_decided(struct dnv_mirror *m)
{
	uint64_t w = __atomic_load_n(&m->legset, __ATOMIC_RELAXED);
	uint64_t gen = spdk_max(DNV_LS_GEN(w), dnv_sbw_planned_gen(m));

	__atomic_store_n(&m->legset, DNV_LS_MAKE(DNV_LS_HEALTHY(w), DNV_LS_FILLING(w), gen),
			 __ATOMIC_RELEASE);
}

/* ------------------------------------------------------------------ */
/* Promotion bookkeeping (DESIGN 9.3 "Promotion")                      */
/* ------------------------------------------------------------------ */

static uint8_t
owner_promoting_mask(struct dnv_mirror *m)
{
	uint8_t mask = 0;
	int i;

	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (m->legs[i].state == DNV_LEG_FILLING && m->legs[i].promoting) {
			mask |= slot_bit(i);
		}
	}
	return mask;
}

/* Complete with -EIO every live request that carries the promotion of slot
 * (from the poller, never synchronously). */
static void
owner_fail_promotion_reqs(struct owner_priv *priv, uint8_t slot)
{
	struct dnv_mirror *m = priv->m;
	struct dnv_sbw_req *r, *tmp;
	uint8_t bit = slot_bit(slot);

	TAILQ_FOREACH_SAFE(r, &m->sbw.reqs, link, tmp) {
		if (r->promote_mask & bit) {
			TAILQ_REMOVE(&m->sbw.reqs, r, link);
			r->rc = -EIO;
			TAILQ_INSERT_TAIL(&priv->done, r, link);
		}
	}
	TAILQ_FOREACH_SAFE(r, &m->sbw.inflight_reqs, link, tmp) {
		if (r->promote_mask & bit) {
			TAILQ_REMOVE(&m->sbw.inflight_reqs, r, link);
			r->rc = -EIO;
			TAILQ_INSERT_TAIL(&priv->done, r, link);
		}
	}
	TAILQ_FOREACH(r, &priv->done, link) {
		if (r->kind == OWNER_NODE_SBW_REQ && (r->promote_mask & bit) && r->rc == 0) {
			r->rc = -EIO;
		}
	}
}

/*
 * The promotion of a filling leg is dropped (its superblock write failed,
 * or the leg became unreachable). The leg state is left to fill.c, which
 * gets -EIO on its request (DESIGN 6.4: a joining leg is never promoted on
 * its own; 9.3 step 3).
 */
static void
owner_abort_promotion(struct owner_priv *priv, uint8_t slot)
{
	struct dnv_mirror *m = priv->m;
	struct dnv_mirror_leg *leg = &m->legs[slot];

	leg->promoting = false;
	owner_bump_decided(m);
	owner_mark_dirty(m);
	owner_fail_promotion_reqs(priv, slot);
	SPDK_WARNLOG("%s: promotion of leg %u (%s) dropped; writes wait for generation %" PRIu64 "\n",
		     m->name, slot, owner_leg_name(leg), dnv_sbw_planned_gen(m));
}

/* ------------------------------------------------------------------ */
/* Failing a leg (DESIGN 9.1, 5.2 steps 6-8, 5.3 step 4)               */
/* ------------------------------------------------------------------ */

int
dnv_owner_fail_leg(struct dnv_mirror *m, uint8_t slot, enum dnv_fail_reason reason,
		   int sct, int sc, uint64_t region, uint64_t *gen)
{
	struct owner_priv *priv = owner_priv(m);
	struct dnv_mirror_leg *leg;
	int outcome = DNV_FAIL_OUTCOME_EXCLUDING;
	uint64_t g = 0, w;
	uint8_t bit, healthy, filling;

	assert(spdk_get_thread() == m->owner_thread);

	if (slot >= DNV_MIRROR_MAX_SLOTS) {
		goto out;
	}
	leg = &m->legs[slot];
	bit = slot_bit(slot);
	if (region != UINT64_MAX && region >= m->region_count) {
		SPDK_WARNLOG("%s: leg %u failure names region %" PRIu64 " beyond %" PRIu64 "\n",
			     m->name, slot, region, m->region_count);
		region = UINT64_MAX;
	}

	switch (leg->state) {
	case DNV_LEG_HEALTHY:
		w = __atomic_load_n(&m->legset, __ATOMIC_RELAXED);
		healthy = DNV_LS_HEALTHY(w);
		filling = DNV_LS_FILLING(w);
		if (priv == NULL || !priv->sbw_ready || (healthy & (uint8_t)~bit) == 0) {
			/* DESIGN 5.2 step 8, R3: the last healthy leg is never
			 * failed. (Before the writer is set up, a create or start
			 * is running: its own superblock write decides.) */
			owner_record_failure(leg, reason, sct, sc);
			SPDK_WARNLOG("%s: leg %u (%s) failed (%s, sct %d sc %d) but is the last "
				     "healthy leg: it stays healthy\n", m->name, slot,
				     owner_leg_name(leg), owner_reason_str(reason), sct, sc);
			outcome = DNV_FAIL_OUTCOME_REFUSED;
			break;
		}

		/* DESIGN 9.1 step 1: the missed map, with the regions we were
		 * told about. */
		if (leg->todo == NULL) {
			struct dnv_bitmap *bm = dnv_bitmap_alloc(m->region_count);

			if (bm != NULL) {
				if (region != UINT64_MAX) {
					dnv_bitmap_set_atomic(bm, region);
				}
				leg->todo_known = true;
				/* DESIGN 14 rule 3: bitmap before mask. */
				__atomic_store_n(&leg->todo, bm, __ATOMIC_RELEASE);
			} else {
				/* No map: its history becomes unknown and a re-add
				 * does a full compare (DESIGN 9.3), which is safe. */
				SPDK_ERRLOG("%s: no memory for the missed map of leg %u; it will need "
					    "a full compare\n", m->name, slot);
				leg->todo_known = false;
			}
		} else {
			/* A map left over (e.g. not yet freed after a promotion):
			 * it was published before this word, so it covers every
			 * write the leg misses from now on. */
			if (region != UINT64_MAX) {
				dnv_bitmap_set_atomic(leg->todo, region);
			}
			leg->todo_known = true;
		}

#ifdef DNV_MUTANT_NO_EXCLUDE_SB
		/*
		 * MUTANT NO_EXCLUDE_SB (breaks DESIGN 9.1 step 3, 5.2 step 7): the
		 * leg leaves the leg-set word at once (and reads as out), but no
		 * exclusion superblock is requested and the decided generation is
		 * kept, so the writes that failed on it complete at once.
		 */
		leg->state = DNV_LEG_OUT;
		leg->excl_gen = 0;
		owner_record_failure(leg, reason, sct, sc);
		__atomic_store_n(&m->legset, DNV_LS_MAKE(healthy & (uint8_t)~bit, filling, DNV_LS_GEN(w)),
				 __ATOMIC_RELEASE);
		SPDK_ERRLOG("mutant NO_EXCLUDE_SB: %s: leg %u (%s) failed (%s): out, no exclusion "
			    "superblock\n", m->name, slot, owner_leg_name(leg), owner_reason_str(reason));
		if (m->resync_active && m->resync_source == (int)slot) {
			dnv_resync_source_lost(m, slot);
		}
		g = 0;
		break;
#endif
		leg->state = DNV_LEG_FAILING;
		leg->excl_gen = dnv_sbw_planned_gen(m);
		owner_record_failure(leg, reason, sct, sc);

		/* DESIGN 9.1 step 2: publish the word without the leg, decided
		 * generation = the planned generation. */
		dnv_owner_publish_legset(m, healthy & (uint8_t)~bit, filling);
		SPDK_ERRLOG("%s: leg %u (%s) failed (%s, sct %d sc %d): excluding it at "
			    "generation %" PRIu64 "\n", m->name, slot, owner_leg_name(leg),
			    owner_reason_str(reason), sct, sc, leg->excl_gen);

		/* DESIGN 8.4: the resync source is lost; fill.c picks and records a
		 * new one (merged into the same superblock). */
		if (m->resync_active && m->resync_source == (int)slot) {
			dnv_resync_source_lost(m, slot);
		}

		/* DESIGN 9.1 step 3: the exclusion superblock. */
		dnv_sbw_request(m, NULL, NULL);
		g = leg->excl_gen;
		break;

	case DNV_LEG_FAILING:
	case DNV_LEG_OUT:
		/* Already excluded (or planned): keep the missed map up to date. */
		if (leg->todo != NULL && region != UINT64_MAX) {
			dnv_bitmap_set_atomic(leg->todo, region);
		}
		g = leg->excl_gen;
		break;

	case DNV_LEG_FILLING:
		if (leg->todo != NULL && region != UINT64_MAX) {
			dnv_bitmap_set_atomic(leg->todo, region);
		}
		if (reason != DNV_FAIL_WRITE_ERROR) {
			/* The leg is unreachable: the fill stops and the leg goes back
			 * to out with its todo kept (DESIGN 9.3). */
			owner_record_failure(leg, reason, sct, sc);
			if (priv != NULL && leg->promoting) {
				owner_abort_promotion(priv, slot);
			} else if (m->sbw.durable.members[slot].state == DNV_SB_MEMBER_HEALTHY) {
				/* Durable as healthy but not yet published healthy:
				 * treat it like an exclusion. */
				owner_bump_decided(m);
				owner_mark_dirty(m);
			}
			SPDK_WARNLOG("%s: filling leg %u (%s) failed (%s): fill stops\n", m->name,
				     slot, owner_leg_name(leg), owner_reason_str(reason));
			dnv_fill_leg_failed(m, slot);
		}
		g = 0;
		break;

	case DNV_LEG_REMOVED:
		/*
		 * Being removed (9.5). A write that still counted it healthy and
		 * failed on it may be acknowledged only once a superblock that no
		 * longer names it healthy is durable (5.2 step 7): the removal
		 * raised the leg-set word's decided generation to its planned
		 * generation, and that superblock (the remove superblock, or any
		 * later one) carries the removal.
		 */
		g = spdk_max(leg->excl_gen, DNV_LS_GEN(__atomic_load_n(&m->legset, __ATOMIC_RELAXED)));
		break;

	case DNV_LEG_EMPTY:
	default:
		g = 0;
		break;
	}
out:
	if (gen != NULL) {
		*gen = g;
	}
	return outcome;
}

/* ------------------------------------------------------------------ */
/* Failure reports from channel threads                                */
/* ------------------------------------------------------------------ */

struct dnv_fail_report *
dnv_fail_report_alloc(struct dnv_mirror *m, uint8_t slot, enum dnv_fail_reason reason, int sct,
		      int sc, uint64_t region)
{
	struct dnv_fail_report *rep = calloc(1, sizeof(*rep));

	if (rep == NULL) {
		return NULL;
	}
	rep->m = m;
	rep->slot = slot;
	rep->reason = (uint8_t)reason;
	rep->sct = sct;
	rep->sc = sc;
	rep->region = region;
	rep->piece = NULL;
	rep->reply_thread = spdk_get_thread();
	return rep;
}

/*
 * DESIGN 5.2 step 8: io.c sets no_exclude on the fire-and-forget reports of
 * a write piece that failed on every healthy leg at once; the owner must not
 * fail those legs (it already set failmark and no_orderly). Every other
 * report (read errors, a filling leg without a channel, the with-reply
 * reports of a partial write failure) fails the leg.
 */
static bool
owner_report_status_only(const struct dnv_fail_report *rep)
{
	return rep->piece == NULL && rep->no_exclude;
}

static void
owner_send_reply(struct owner_priv *priv, struct dnv_fail_report *rep)
{
	struct dnv_sbw_req *r;

	if (rep->reply_thread == NULL) {
		SPDK_ERRLOG("dnv_mirror: fail report without a reply thread\n");
		return;
	}
	if (spdk_thread_send_msg(rep->reply_thread, dnv_io_fail_reply, rep) == 0) {
		return;
	}
	if (priv == NULL) {
		SPDK_ERRLOG("dnv_mirror: cannot send a fail report reply\n");
		return;
	}
	/* Exactly one reply per report: try again from the poller. */
	SPDK_WARNLOG("dnv_mirror: fail report reply delayed (no message buffer)\n");
	r = node_get(priv);
	r->kind = OWNER_NODE_REPLY;
	r->arg = rep;
	TAILQ_INSERT_TAIL(&priv->replies, r, link);
}

static void
owner_report_msg(void *arg)
{
	struct dnv_fail_report *rep = arg;
	struct dnv_mirror *m = rep->m;
	struct owner_priv *priv = owner_priv(m);
	int outcome = DNV_FAIL_OUTCOME_EXCLUDING;
	uint64_t gen = 0;

	assert(spdk_get_thread() == m->owner_thread);

	if (rep->slot < DNV_MIRROR_MAX_SLOTS) {
		struct dnv_mirror_leg *leg = &m->legs[rep->slot];

		if (dnv_writes_forbidden(m)) {
			/* DESIGN 11.3, 10 step 5: frozen, deleting or stopped: no
			 * exclusion can be written; the IO fails upward at once. */
			owner_record_failure(leg, rep->reason, rep->sct, rep->sc);
			outcome = DNV_FAIL_OUTCOME_REFUSED;
		} else if (owner_report_status_only(rep)) {
			/* DESIGN 5.2 step 8: the write failed on every healthy leg;
			 * those legs are not failed (io.c set failmark and
			 * no_orderly). Status only. */
			owner_record_failure(leg, (enum dnv_fail_reason)rep->reason, rep->sct, rep->sc);
			if (leg->state != DNV_LEG_HEALTHY && leg->todo != NULL &&
			    rep->region < m->region_count) {
				dnv_bitmap_set_atomic(leg->todo, rep->region);
			}
			outcome = DNV_FAIL_OUTCOME_REFUSED;
		} else {
			outcome = dnv_owner_fail_leg(m, rep->slot, (enum dnv_fail_reason)rep->reason,
						     rep->sct, rep->sc, rep->region, &gen);
		}
	}

	if (rep->piece != NULL) {
		rep->outcome = outcome;
		rep->gen = gen;
		owner_send_reply(priv, rep);
	} else {
		free(rep);
	}
}

void
dnv_owner_report_failure(struct dnv_fail_report *rep)
{
	if (rep == NULL) {
		/* The sender's dnv_fail_report_alloc failed. */
		return;
	}
	dnv_owner_send(rep->m, owner_report_msg, rep);
}

/* ------------------------------------------------------------------ */
/* Superblock writer (DESIGN 6.2 to 6.5, 9.5, 10 step 4)               */
/* ------------------------------------------------------------------ */

void
dnv_sbw_init(struct dnv_mirror *m, const struct dnv_sb *sb)
{
	struct owner_priv *priv = owner_priv(m);
	int i;

	assert(spdk_get_thread() == m->owner_thread);

	m->sbw.durable = *sb;
	memset(&m->sbw.durable.leg_uuid, 0, sizeof(m->sbw.durable.leg_uuid));
	m->sbw.last_gen = sb->generation;
	m->sbw.busy = false;
	m->sbw.stuck = false;
	/* DESIGN 14 rule 4: RELEASE. */
	__atomic_store_n(&m->durable_gen, sb->generation, __ATOMIC_RELEASE);
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		m->legs[i].in_sb = sb->members[i].state != DNV_SB_MEMBER_EMPTY;
	}

	if (priv == NULL) {
		SPDK_ERRLOG("%s: superblock writer set up before the owner state\n", m->name);
		return;
	}
	priv->sbw_ready = true;
	/* REMOVE events that arrived while the create/start ran are handled
	 * now, from the poller (dnv_owner_leg_removed). */
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (m->legs[i].desc != NULL && m->legs[i].failure.reason == DNV_FAIL_REMOVE_EVENT) {
			priv->removed_pending |= slot_bit(i);
		}
	}
	SPDK_DEBUGLOG(dnv_mirror, "%s: superblock writer ready at generation %" PRIu64 "\n",
		      m->name, sb->generation);
}

void
dnv_sbw_request(struct dnv_mirror *m, dnv_sbw_cb cb, void *arg)
{
	struct owner_priv *priv = owner_priv(m);
	struct dnv_sbw_req *r;

	assert(spdk_get_thread() == m->owner_thread);

	if (priv == NULL) {
		SPDK_ERRLOG("%s: superblock request without owner state\n", m->name);
		if (cb != NULL) {
			cb(m, -ENODEV, arg);
		}
		return;
	}
	if (dnv_writes_forbidden(m)) {
		/* DESIGN 11.3, 10 step 5: frozen, deleting or stopped: writes
		 * nothing and never marks the writer dirty. */
		owner_done(priv, cb, arg, -ECANCELED);
		return;
	}
	/* DESIGN 6.2 step 1: changes merge into the next superblock; the
	 * writer derives it from the leg states when it starts. */
	m->sbw.dirty = true;
	if (cb == NULL) {
		return;
	}
	r = node_get(priv);
	r->kind = OWNER_NODE_SBW_REQ;
	r->sbw_cb = cb;
	r->arg = arg;
	/* A promotion request: the first request after fill.c set promoting
	 * carries it, so a dropped promotion fails that request with -EIO. */
	r->promote_mask = owner_promoting_mask(m) & (uint8_t)~priv->promote_claimed;
	priv->promote_claimed |= r->promote_mask;
	TAILQ_INSERT_TAIL(&m->sbw.reqs, r, link);
}

/*
 * Build the next superblock from the in-memory leg states (ARCHITECTURE.md
 * "Owner: failing legs and the superblock writer").
 */
static void
sbw_derive(struct dnv_mirror *m, struct owner_sbw_write *w, uint8_t maps_present)
{
	struct dnv_sb *sb = &w->sb;
	int i;

	/* DESIGN 6.2 step 2: the last durable one with the change applied,
	 * this instance's term and instance, the next generation. */
	*sb = m->sbw.durable;
	sb->major = DNV_MIRROR_MAJOR;
	sb->minor = DNV_MIRROR_MINOR;
	sb->array_uuid = m->uuid;
	memset(&sb->leg_uuid, 0, sizeof(sb->leg_uuid));
	sb->term = m->term;
	sb->instance = m->instance;
	sb->generation = w->gen;
	sb->block_size = m->block_size;
	sb->region_blocks = m->region_blocks;
	sb->data_offset_blocks = m->data_offset_blocks;
	sb->data_blocks = m->data_blocks;
	sb->map_area_bytes = m->map_area_bytes;
	/* Flags: none but the force marker, which stays with the forced-start
	 * record carried from the durable superblock (DESIGN 7.4). */
	sb->flags = m->sbw.durable.flags & DNV_SB_FLAG_FORCED;
	memset(&sb->saved, 0, sizeof(sb->saved));
	if (w->orderly) {
		/* DESIGN 10 step 4: ORDERLY_STOP, SAVED_MAPS and the saved-map
		 * record with this superblock's own key. */
		sb->flags |= DNV_SB_FLAG_ORDERLY_STOP | DNV_SB_FLAG_SAVED_MAPS;
		sb->saved.term = m->term;
		sb->saved.instance = m->instance;
		sb->saved.generation = w->gen;
		sb->saved.maps_present = maps_present;
	}
	/* DESIGN 8.4, DESIGN_ISSUES.md 10: the current source while a resync
	 * runs, none after. */
	if (m->resync_active && m->resync_source >= 0 && m->resync_source < DNV_MIRROR_MAX_SLOTS) {
		sb->resync_source = (uint8_t)m->resync_source;
	} else {
		sb->resync_source = DNV_MIRROR_NO_SOURCE;
	}

	w->healthy = w->promote = w->failing = w->removed = w->targets = 0;
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		struct dnv_mirror_leg *leg = &m->legs[i];
		struct dnv_sb_member *mem = &sb->members[i];
		uint8_t bit = slot_bit(i);

		memset(mem, 0, sizeof(*mem));
		switch (leg->state) {
		case DNV_LEG_HEALTHY:
			mem->uuid = leg->uuid;
			mem->state = DNV_SB_MEMBER_HEALTHY;
			w->healthy |= bit;
			break;
		case DNV_LEG_FAILING:
			w->failing |= bit;
		/* fallthrough */
		case DNV_LEG_OUT:
			if (leg->in_sb) {
				mem->uuid = leg->uuid;
				mem->state = DNV_SB_MEMBER_OUT;
			}
			break;
		case DNV_LEG_FILLING:
			if (leg->promoting) {
				/* DESIGN 9.3 step 3 / 9.4: the add superblock. */
				mem->uuid = leg->uuid;
				mem->state = DNV_SB_MEMBER_HEALTHY;
				w->healthy |= bit;
				w->promote |= bit;
			} else if (leg->in_sb) {
				mem->uuid = leg->uuid;
				mem->state = DNV_SB_MEMBER_OUT;
			}
			/* A new leg is no member until its add superblock (9.4). */
			break;
		case DNV_LEG_REMOVED:
			/*
			 * DESIGN 9.5: empty in the copies on the healthy legs. The
			 * removed leg is NOT a target of this write
			 * (DESIGN_ISSUES.md 11): its own "removed" copy is written
			 * only after this superblock is durable on the remaining
			 * healthy legs (owner_write_tombstone), so a crash can never
			 * leave X marked removed while H - X still name it healthy.
			 */
			w->removed |= bit;
			break;
		case DNV_LEG_EMPTY:
		default:
			break;
		}
	}
	/* DESIGN 6.3: every superblock goes to every leg it names healthy (and,
	 * for a remove, to those only: DESIGN_ISSUES.md 11). */
#ifdef DNV_MUTANT_TOMBSTONE_FIRST
	/* MUTANT TOMBSTONE_FIRST (breaks DESIGN_ISSUES.md 11): the removed leg
	 * is a target of the remove superblock itself and gets its own
	 * "removed" copy together with it (sbw_start), before it is durable. */
	w->targets = w->healthy | w->removed;
#else
	w->targets = w->healthy;
#endif
}

/* Never write a superblock that could not be read back as valid. */
static bool
sbw_sane(struct dnv_mirror *m, const struct owner_sbw_write *w)
{
	int i;

	if (w->healthy == 0) {
		SPDK_ERRLOG("%s: superblock generation %" PRIu64 " would name no healthy leg\n",
			    m->name, w->gen);
		return false;
	}
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (w->sb.members[i].state != DNV_SB_MEMBER_EMPTY &&
		    spdk_uuid_is_null(&w->sb.members[i].uuid)) {
			SPDK_ERRLOG("%s: superblock generation %" PRIu64 ": slot %d has no uuid\n",
				    m->name, w->gen, i);
			return false;
		}
	}
	return true;
}

static void sbw_io_done(struct dnv_legio *lio, bool success);

/* Start one superblock write (DESIGN 6.2 steps 2-3, 14 rule 6). */
static void
sbw_start(struct dnv_mirror *m, bool orderly, uint8_t maps_present, dnv_sbw_cb cb, void *arg)
{
	struct owner_priv *priv = owner_priv(m);
	struct owner_sbw_write *w = &priv->w;
	uint32_t sb_slot;
	int i;

	assert(!w->active);
	/* Both callers (sbw_maybe_start, dnv_sbw_write_orderly) refuse when the
	 * mirror is frozen, deleting or stopped (DESIGN 11.3, 10 step 5). */
	assert(!dnv_writes_forbidden(m));
	memset(w, 0, sizeof(*w));
	w->active = true;
	w->orderly = orderly;
	w->orderly_cb = cb;
	w->orderly_arg = arg;
	m->sbw.busy = true;
	/* Start tick of the write in flight: the lease check loses the lease
	 * when one write lasts longer than a lease plus a deadline
	 * (DESIGN_ISSUES.md 17). */
	m->sbw.busy_since = spdk_get_ticks();
	m->sbw.dirty = false;
	/* Requests made before this write started are covered by it. */
	OWNER_LIST_MOVE(&m->sbw.inflight_reqs, &m->sbw.reqs);

	/* DESIGN 6.2 step 2: the next generation, never reused (6.5), never
	 * in the slot of the last durable superblock (3.2). */
	w->gen = dnv_sbw_next_gen(m);
	m->sbw.last_gen = w->gen;
	m->sbw.writes++;
	sbw_derive(m, w, maps_present);

	if (!sbw_sane(m, w)) {
		w->invalid = true;
		w->failed = w->targets;
		w->result_deferred = true;
		return;
	}

	/* DESIGN 3.2: generation g goes to slot g mod 2 (leg block 0 or 1). */
	sb_slot = dnv_sb_slot_of_gen(w->gen);
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		struct dnv_mirror_leg *leg = &m->legs[i];
		struct dnv_legio *lio = &priv->sb_lio[i];
		struct dnv_sb copy;
		uint8_t bit = slot_bit(i);
		uint8_t *buf;

		if (!(w->targets & bit)) {
			continue;
		}
		if (!owner_leg_attached(leg) || m->owner_ch == NULL) {
			/* No descriptor or no channel: a failed write. */
			w->failed |= bit;
			continue;
		}

		copy = w->sb;
		copy.leg_uuid = leg->uuid;
#ifdef DNV_MUTANT_TOMBSTONE_FIRST
		/* MUTANT TOMBSTONE_FIRST: the removed leg's copy marks its own slot
		 * removed (its failure is ignored: failed & healthy below). */
		if (w->removed & bit) {
			copy.members[i].uuid = leg->uuid;
			copy.members[i].state = DNV_SB_MEMBER_REMOVED;
		}
#endif
		buf = (uint8_t *)leg->sb_buf + (size_t)sb_slot * DNV_MIRROR_SB_SIZE;
		dnv_sb_encode(&copy, buf);

		memset(lio, 0, sizeof(*lio));
		lio->slot = (uint8_t)i;
		lio->op = DNV_LEGIO_WRITE;
		lio->iovs = NULL;
		lio->iov.iov_base = buf;
		lio->iov.iov_len = DNV_MIRROR_SB_SIZE;
		lio->iovcnt = 1;
		lio->offset_blocks = sb_slot;	/* leg-absolute, 4096-byte blocks */
		lio->num_blocks = DNV_MIRROR_SB_SIZE / DNV_MIRROR_BLOCK_SIZE;
		lio->cb = sbw_io_done;
		lio->cb_arg = priv;

		w->inflight |= bit;
		w->outstanding++;
		priv->refs++;
		/* DESIGN 6.2 step 3: from the owner's own channel, with the leg
		 * deadline (io.c tracks it). cb is never called synchronously. */
		dnv_legio_submit(m->owner_ch, lio);
	}

	SPDK_DEBUGLOG(dnv_mirror, "%s: superblock generation %" PRIu64 "%s: healthy 0x%x targets 0x%x "
		      "(promote 0x%x removed 0x%x) not sent 0x%x\n", m->name, w->gen,
		      orderly ? " (orderly)" : "", w->healthy, w->targets, w->promote, w->removed,
		      w->failed);
	if (w->outstanding == 0) {
		/* Nothing reached a leg: the poller handles the result, so no
		 * callback runs inside the caller's call. */
		w->result_deferred = true;
	}
}

/* Release a removed leg's todo once no write can hold it (header: freed
 * only after an epoch drain). */
static void
owner_free_bitmap_cb(struct dnv_mirror *m, void *arg)
{
	dnv_bitmap_free(arg);
}

static void
owner_release_todo(struct dnv_mirror *m, uint8_t slot)
{
	struct dnv_mirror_leg *leg = &m->legs[slot];
	struct dnv_bitmap *bm = leg->todo;

	leg->todo_known = false;
	if (bm == NULL) {
		return;
	}
	__atomic_store_n(&leg->todo, NULL, __ATOMIC_RELEASE);
	dnv_epoch_flip_and_drain(m, owner_free_bitmap_cb, bm);
}

static void owner_close_leg(struct owner_priv *priv, uint8_t slot, bool empty_after);

/* The removed leg's own copy ended (DESIGN_ISSUES.md 11). Its result is
 * ignored (DESIGN 6.3: "a failure on X is ignored"); then the leg is
 * detached and closed, and its slot becomes empty (9.5). */
static void
owner_tombstone_done(struct dnv_legio *lio, bool success)
{
	struct owner_priv *priv = lio->cb_arg;
	uint8_t slot = lio->slot;

	owner_enter(priv);
	assert(priv->refs > 0);
	priv->refs--;
	priv->tomb_inflight &= (uint8_t)~slot_bit(slot);
	if (priv->dead) {
		goto out;
	}
	if (success) {
		SPDK_NOTICELOG("%s: leg %u (%s): its own copy now marks it removed\n", priv->m->name,
			       slot, owner_leg_name(&priv->m->legs[slot]));
	} else {
		SPDK_WARNLOG("%s: leg %u (%s): writing its own \"removed\" copy failed (sct %d sc %d); "
			     "ignored\n", priv->m->name, slot, owner_leg_name(&priv->m->legs[slot]),
			     lio->sct, lio->sc);
	}
	owner_close_leg(priv, slot, true);
	owner_close_progress(priv);
out:
	owner_leave(priv);
}

/*
 * DESIGN_ISSUES.md 11 (refines DESIGN 6.3 "Remove" and 9.5): the remove
 * superblock S (slot EMPTY) is durable on the remaining healthy legs; only
 * now is the removed leg X given its own copy: the same generation and
 * contents as S (m->sbw.durable), X's own slot marked REMOVED, X's leg uuid,
 * at S's slot (generation mod 2). One attempt, its failure ignored. A crash
 * before it lands leaves X with an older superblock while S no longer names
 * X a member, so a start given X refuses it as removed (DESIGN_ISSUES.md 3)
 * and a start without X works; X is never marked removed while some leg of
 * H - X could still be the only record of X being healthy.
 * Returns true when the write was submitted (owner_tombstone_done closes X),
 * false when there is nothing to write (the caller closes X at once).
 */
static bool
owner_write_tombstone(struct owner_priv *priv, uint8_t slot, const struct spdk_uuid *uuid)
{
	struct dnv_mirror *m = priv->m;
	struct dnv_mirror_leg *leg = &m->legs[slot];
	struct dnv_legio *lio = &priv->tomb_lio[slot];
	struct dnv_sb copy;
	uint32_t sb_slot;
	uint8_t *buf;

	if (!owner_leg_attached(leg) || m->owner_ch == NULL || spdk_uuid_is_null(uuid)) {
		/* Detached (or never had a uuid): the agent's own record knows
		 * (9.5); nothing to write. */
		return false;
	}
	copy = m->sbw.durable;
	copy.leg_uuid = *uuid;
	copy.members[slot].uuid = *uuid;
	copy.members[slot].state = DNV_SB_MEMBER_REMOVED;
	sb_slot = dnv_sb_slot_of_gen(copy.generation);
	/* X is no target of the writer any more (sbw_derive), so its sb_buf
	 * is free for this write. */
	buf = (uint8_t *)leg->sb_buf + (size_t)sb_slot * DNV_MIRROR_SB_SIZE;
	dnv_sb_encode(&copy, buf);

	memset(lio, 0, sizeof(*lio));
	lio->slot = slot;
	lio->op = DNV_LEGIO_WRITE;
	lio->iovs = NULL;
	lio->iov.iov_base = buf;
	lio->iov.iov_len = DNV_MIRROR_SB_SIZE;
	lio->iovcnt = 1;
	lio->offset_blocks = sb_slot;	/* leg-absolute, 4096-byte blocks */
	lio->num_blocks = DNV_MIRROR_SB_SIZE / DNV_MIRROR_BLOCK_SIZE;
	lio->cb = owner_tombstone_done;
	lio->cb_arg = priv;

	priv->tomb_inflight |= slot_bit(slot);
	priv->refs++;
	SPDK_DEBUGLOG(dnv_mirror, "%s: leg %u: writing its own \"removed\" copy (generation %" PRIu64
		      ")\n", m->name, slot, copy.generation);
	/* Through the owner channel with the leg deadline; never calls back
	 * synchronously, and refuses it if writes became forbidden. */
	dnv_legio_submit(m->owner_ch, lio);
	return true;
}

/* DESIGN 9.5: the remove superblock is durable; the slot becomes empty
 * once the leg's own copy was attempted and the leg is closed. */
static void
owner_finish_removed(struct owner_priv *priv, uint8_t slot)
{
	struct dnv_mirror *m = priv->m;
	struct dnv_mirror_leg *leg = &m->legs[slot];
	struct spdk_uuid uuid;

	if (priv->tomb_inflight & slot_bit(slot)) {
		/* A later superblock became durable while the leg's own copy is
		 * still being written: its callback closes the leg. */
		return;
	}
	SPDK_NOTICELOG("%s: leg %u (%s) removed at generation %" PRIu64 "; slot is empty\n",
		       m->name, slot, owner_leg_name(leg), m->sbw.durable.generation);
	uuid = leg->uuid;
	leg->in_sb = false;
	memset(&leg->uuid, 0, sizeof(leg->uuid));
	leg->promoting = false;
	leg->excl_gen = 0;
	leg->fill_mode = DNV_FILL_NONE;
	leg->fill_pos = 0;
	leg->fill_done = 0;
	leg->fill_total = 0;
	memset(&leg->failure, 0, sizeof(leg->failure));
	/* The todo goes after an epoch drain (header). fill.c's remove_begin
	 * already took it away; the leg's own copy below does not use it. */
	owner_release_todo(m, slot);
	/* The state stays REMOVED until the descriptor is closed, so that no
	 * add reuses the slot meanwhile; then EMPTY. DESIGN_ISSUES.md 11: the
	 * leg's own "removed" copy first, then the close. */
	if (!owner_write_tombstone(priv, slot, &uuid)) {
		owner_close_leg(priv, slot, true);
	}
}

/* All IO of the write in flight ended (or none was sent). */
static void
sbw_write_done(struct owner_priv *priv)
{
	struct dnv_mirror *m = priv->m;
	struct owner_sbw_write *w = &priv->w;
	struct owner_list list;
	struct dnv_sbw_req *r;
	uint8_t failed, remaining, promoted = 0;
	uint64_t now;
	int i;

	TAILQ_INIT(&list);
	assert(w->active && w->outstanding == 0);
	w->active = false;
	w->result_deferred = false;
	m->sbw.busy = false;

	if (dnv_writes_forbidden(m)) {
		/* DESIGN 11.3, 10 step 5: IO in flight at the freeze, delete or
		 * stop is let finish and its result ignored (nothing is decided,
		 * retried or written). */
		SPDK_DEBUGLOG(dnv_mirror, "%s: superblock generation %" PRIu64 " ended after the "
			      "freeze; result ignored\n", m->name, w->gen);
		m->sbw.dirty = false;
		OWNER_LIST_MOVE(&list, &m->sbw.inflight_reqs);
		OWNER_LIST_MOVE(&list, &m->sbw.reqs);
		TAILQ_FOREACH(r, &list, link) {
			r->rc = -ECANCELED;
		}
		owner_done(priv, w->orderly_cb, w->orderly_arg, -ECANCELED);
		OWNER_LIST_MOVE(&priv->done, &list);
		return;
	}

	/* Targets are the legs it names healthy (a removed leg's own copy is a
	 * separate write, made only once this one is durable, whose failure is
	 * ignored: 6.3, DESIGN_ISSUES.md 11). */
	failed = w->failed & w->healthy;

	if (!w->invalid && failed == 0) {
		/* DESIGN 6.2 step 4: on every leg it names healthy: durable. */
		m->sbw.durable = w->sb;
		/* DESIGN 14 rule 4: durable generation (RELEASE) before the
		 * channels are visited. */
		__atomic_store_n(&m->durable_gen, w->gen, __ATOMIC_RELEASE);
		if (m->sbw.stuck) {
			SPDK_NOTICELOG("%s: superblock generation %" PRIu64 " durable; writer no longer "
				       "stuck\n", m->name, w->gen);
		}
		m->sbw.stuck = false;

		for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
			struct dnv_mirror_leg *leg = &m->legs[i];
			uint8_t bit = slot_bit(i);

			if ((w->failing & bit) && leg->state == DNV_LEG_FAILING) {
				/* DESIGN 9.1 step 3: the exclusion is durable. */
				leg->state = DNV_LEG_OUT;
			}
			if ((w->promote & bit) && leg->state == DNV_LEG_FILLING && leg->promoting) {
				/* DESIGN 9.3 step 3: fill.c publishes it healthy in its
				 * callback (step 4). */
				leg->promoting = false;
				promoted |= bit;
			}
			leg->in_sb = w->sb.members[i].state != DNV_SB_MEMBER_EMPTY;
			if ((w->removed & bit) && leg->state == DNV_LEG_REMOVED) {
				/* 9.5 / DESIGN_ISSUES.md 11: durable on H - X; now X's
				 * own "removed" copy, then its close. */
				owner_finish_removed(priv, (uint8_t)i);
			}
		}

		while ((r = TAILQ_FIRST(&m->sbw.inflight_reqs)) != NULL) {
			TAILQ_REMOVE(&m->sbw.inflight_reqs, r, link);
			r->rc = (r->promote_mask & (uint8_t)~promoted) ? -EIO : 0;
			TAILQ_INSERT_TAIL(&list, r, link);
		}
		if (w->orderly && w->orderly_cb != NULL) {
			r = node_get(priv);
			r->kind = OWNER_NODE_SBW_REQ;
			r->sbw_cb = w->orderly_cb;
			r->arg = w->orderly_arg;
			r->rc = 0;
			TAILQ_INSERT_TAIL(&list, r, link);
		}
		SPDK_DEBUGLOG(dnv_mirror, "%s: superblock generation %" PRIu64 " durable (healthy 0x%x)\n",
			      m->name, w->gen, w->healthy);

		/* Callbacks before the next superblock is derived: a promotion's
		 * callback publishes the leg healthy (9.3 step 4) first. */
		if (!owner_deliver(priv, &list)) {
			return;
		}
		/* DESIGN 6.2 step 4, 5.2 step 7: release the parked writes. */
		dnv_ch_release_durable(m, NULL, NULL);
		sbw_maybe_start(m);
		owner_close_progress(priv);
		return;
	}

	m->sbw.failures++;
	remaining = w->healthy & (uint8_t)~failed;
	now = spdk_get_ticks();

#ifdef DNV_MUTANT_NO_ANCHOR
	/*
	 * MUTANT NO_ANCHOR (breaks DESIGN 6.4, model mutant no-anchor): the add
	 * superblock failed on every leg of the durable healthy set but landed
	 * on the joining leg: the old healthy legs it failed on are dropped
	 * (even the last one) and the write is retried without them, so the
	 * joining leg becomes the only healthy leg.
	 */
	if (!w->invalid && (remaining & dnv_sb_healthy_mask(&m->sbw.durable)) == 0 &&
	    (remaining & w->promote) != 0) {
		uint64_t lw = __atomic_load_n(&m->legset, __ATOMIC_RELAXED);

		for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
			struct dnv_mirror_leg *leg = &m->legs[i];

			if ((failed & slot_bit(i)) && leg->state == DNV_LEG_HEALTHY) {
				/* As dnv_owner_fail_leg (9.1 step 1, 14 rule 3): the
				 * missed map is published before the leg-set word. */
				if (leg->todo == NULL) {
					struct dnv_bitmap *bm = dnv_bitmap_alloc(m->region_count);

					leg->todo_known = bm != NULL;
					__atomic_store_n(&leg->todo, bm, __ATOMIC_RELEASE);
				}
				leg->state = DNV_LEG_FAILING;
				leg->excl_gen = dnv_sbw_planned_gen(m);
				owner_record_failure(leg, DNV_FAIL_SB_WRITE, w->sct[i], w->sc[i]);
			}
		}
		dnv_owner_publish_legset(m, (uint8_t)(DNV_LS_HEALTHY(lw) & ~failed), DNV_LS_FILLING(lw));
		SPDK_ERRLOG("mutant NO_ANCHOR: %s: add superblock generation %" PRIu64 " failed on legs "
			    "0x%x (the whole durable healthy set); retrying with legs 0x%x only\n",
			    m->name, w->gen, failed, remaining);
		m->sbw.stuck = false;
		owner_mark_dirty(m);
		sbw_maybe_start(m);
		owner_close_progress(priv);
		return;
	}

#endif
	if (!w->invalid && (remaining & dnv_sb_healthy_mask(&m->sbw.durable)) != 0) {
		/* DESIGN 6.5: drop the failed legs it named healthy and write
		 * again with the next generation (dnv_sbw_next_gen: never the
		 * slot of the durable superblock, DESIGN 3.2). The rest shares
		 * a leg with the durable healthy set (6.4). */
		SPDK_WARNLOG("%s: superblock generation %" PRIu64 " failed on legs 0x%x; writing "
			     "again without them\n", m->name, w->gen, failed);
		if (m->sbw.stuck) {
			SPDK_NOTICELOG("%s: superblock writer no longer stuck\n", m->name);
		}
		m->sbw.stuck = false;
		for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
			struct dnv_mirror_leg *leg = &m->legs[i];
			uint8_t bit = slot_bit(i);

			if (!(failed & bit)) {
				continue;
			}
			if (w->promote & bit) {
				/* 6.3 "Add": the joining leg is not promoted; fill.c
				 * puts it back to out on -EIO. */
				if (leg->state == DNV_LEG_FILLING && leg->promoting) {
					owner_abort_promotion(priv, (uint8_t)i);
				}
			} else if (leg->state == DNV_LEG_HEALTHY) {
				dnv_owner_fail_leg(m, (uint8_t)i, DNV_FAIL_SB_WRITE, w->sct[i], w->sc[i],
						   UINT64_MAX, NULL);
			}
		}
		/* Orderly attempt: one try; an ordinary superblock follows. */
		if (w->orderly) {
			owner_done(priv, w->orderly_cb, w->orderly_arg, -EIO);
		}
		owner_mark_dirty(m);
		sbw_maybe_start(m);
	} else {
		/* DESIGN 6.4, 6.5, DESIGN_ISSUES.md 9: no leg of the durable
		 * healthy set took it. Nothing is dropped; parked writes stay
		 * parked; the same set is tried again every DNV_SB_RETRY_MS until
		 * it lands or the lease is lost (11.1). */
		if (!m->sbw.stuck) {
			m->sbw.stuck = true;
			m->sbw.stuck_since = now;
			SPDK_ERRLOG("%s: superblock generation %" PRIu64 " reached no leg of the durable "
				    "healthy set 0x%x (failed 0x%x); writes are held\n", m->name, w->gen,
				    dnv_sb_healthy_mask(&m->sbw.durable), failed);
		}
		m->sbw.retry_tick = now + dnv_ms_to_ticks(DNV_SB_RETRY_MS);
		if (w->orderly) {
			owner_done(priv, w->orderly_cb, w->orderly_arg, -EIO);
			owner_mark_dirty(m);
		}
	}
	owner_close_progress(priv);
}

static void
sbw_io_done(struct dnv_legio *lio, bool success)
{
	struct owner_priv *priv = lio->cb_arg;
	struct owner_sbw_write *w = &priv->w;
	uint8_t slot = lio->slot;

	owner_enter(priv);
	assert(priv->refs > 0);
	priv->refs--;
	if (priv->dead) {
		goto out;
	}
	w->inflight &= (uint8_t)~slot_bit(slot);
	if (!success) {
		w->failed |= slot_bit(slot);
		w->sct[slot] = lio->sct;
		w->sc[slot] = lio->sc;
		SPDK_WARNLOG("%s: superblock generation %" PRIu64 " write to leg %u (%s) failed "
			     "(sct %d sc %d%s)\n", priv->m->name, w->gen, slot,
			     owner_leg_name(&priv->m->legs[slot]), lio->sct, lio->sc,
			     lio->nochannel ? ", no channel" : "");
	}
	assert(w->outstanding > 0);
	if (--w->outstanding == 0) {
		sbw_write_done(priv);
	}
out:
	owner_leave(priv);
}

/* Start the next write if one is due (owner poller and after a result). */
static bool
sbw_maybe_start(struct dnv_mirror *m)
{
	struct owner_priv *priv = owner_priv(m);

	/* Never starts a write in a frozen, deleting or stopped mirror (DESIGN
	 * 11.3, 10 step 5), even if it was dirty or stuck before. */
	if (priv == NULL || !priv->sbw_ready || priv->w.active || dnv_writes_forbidden(m)) {
		return false;
	}
	if (m->sbw.stuck) {
		if (spdk_get_ticks() < m->sbw.retry_tick) {
			return false;
		}
	} else if (!m->sbw.dirty && TAILQ_EMPTY(&m->sbw.reqs)) {
		return false;
	}
	sbw_start(m, false, 0, NULL, NULL);
	return true;
}

void
dnv_sbw_write_orderly(struct dnv_mirror *m, uint64_t expected_gen, uint8_t maps_present,
		      dnv_sbw_cb cb, void *arg)
{
	struct owner_priv *priv = owner_priv(m);

	assert(spdk_get_thread() == m->owner_thread);

	if (priv == NULL) {
		SPDK_ERRLOG("%s: orderly superblock without owner state\n", m->name);
		if (cb != NULL) {
			cb(m, -ENODEV, arg);
		}
		return;
	}
	if (dnv_writes_forbidden(m)) {
		owner_done(priv, cb, arg, -ECANCELED);
		return;
	}
	if (!priv->sbw_ready) {
		owner_done(priv, cb, arg, -EINVAL);
		return;
	}
	if (priv->w.active || m->sbw.stuck || m->sbw.dirty || !TAILQ_EMPTY(&m->sbw.reqs) ||
	    !TAILQ_EMPTY(&m->sbw.inflight_reqs) || dnv_sbw_next_gen(m) != expected_gen) {
		/* The saved maps carry expected_gen as their key (DESIGN 3.4):
		 * the caller rewrites them and tries again. */
		owner_done(priv, cb, arg, -EAGAIN);
		return;
	}
	sbw_start(m, true, maps_present, cb, arg);
}

bool
dnv_sbw_idle(struct dnv_mirror *m)
{
	struct owner_priv *priv = owner_priv(m);

	if (priv == NULL) {
		return true;
	}
	/* Deferred callbacks (priv->done) and fail-report replies count as
	 * pending: dnv_owner_fini completes nothing, so the teardown, which
	 * waits for this, must not free the owner state before they ran. */
	/* A removed leg's own copy in flight counts too (DESIGN_ISSUES.md 11):
	 * its callback closes the leg, which stop and teardown must wait for. */
	return !priv->w.active && !m->sbw.dirty && !m->sbw.stuck &&
	       TAILQ_EMPTY(&m->sbw.reqs) && TAILQ_EMPTY(&m->sbw.inflight_reqs) &&
	       TAILQ_EMPTY(&priv->done) && TAILQ_EMPTY(&priv->replies) &&
	       priv->tomb_inflight == 0 && priv->closing == 0 && priv->foreign_close == 0;
}

void
dnv_sbw_cancel_all(struct dnv_mirror *m)
{
	struct owner_priv *priv = owner_priv(m);
	struct owner_list list;
	struct dnv_sbw_req *r;

	assert(spdk_get_thread() == m->owner_thread);

	if (priv == NULL) {
		return;
	}
	TAILQ_INIT(&list);
	/* DESIGN 11.3: write nothing more. A write in flight is let finish
	 * and its result ignored (sbw_write_done). */
	m->sbw.dirty = false;
	m->sbw.stuck = false;
	OWNER_LIST_MOVE(&list, &priv->done);
	TAILQ_FOREACH(r, &m->sbw.inflight_reqs, link) {
		r->rc = -ECANCELED;
	}
	TAILQ_FOREACH(r, &m->sbw.reqs, link) {
		r->rc = -ECANCELED;
	}
	OWNER_LIST_MOVE(&list, &m->sbw.inflight_reqs);
	OWNER_LIST_MOVE(&list, &m->sbw.reqs);
	SPDK_NOTICELOG("%s: superblock writer cancelled\n", m->name);

	owner_enter(priv);
	owner_deliver(priv, &list);
	owner_leave(priv);
}

/* ------------------------------------------------------------------ */
/* Leg resets on a deadline (DESIGN 5.7, R12)                          */
/* ------------------------------------------------------------------ */

void
dnv_owner_report_deadline(struct dnv_mirror *m, uint8_t slot)
{
	struct owner_priv *priv = __atomic_load_n(&m->owner_priv, __ATOMIC_ACQUIRE);

	if (slot >= DNV_MIRROR_MAX_SLOTS) {
		return;
	}
	if (priv == NULL) {
		SPDK_WARNLOG("%s: deadline on leg %u before the owner state exists\n", m->name, slot);
		return;
	}
	/* Any thread: the owner poller picks it up (no allocation, no message
	 * that could be lost). */
	__atomic_fetch_or(&priv->deadline_pending, (uint32_t)slot_bit(slot), __ATOMIC_SEQ_CST);
}

static void
owner_reset_done(struct spdk_bdev_io *bdev_io, bool success, void *cb_arg)
{
	struct owner_reset *rs = cb_arg;
	struct owner_priv *priv = rs->priv;
	struct spdk_io_channel *ch = rs->ch;
	struct dnv_mirror *m;
	struct dnv_mirror_leg *leg;
	uint8_t slot = rs->slot;

	spdk_bdev_free_io(bdev_io);
	rs->ch = NULL;
	spdk_put_io_channel(ch);

	owner_enter(priv);
	assert(priv->refs > 0);
	priv->refs--;
	if (priv->dead) {
		goto out;
	}
	m = priv->m;
	leg = &m->legs[slot];
	leg->resetting = false;
	__atomic_fetch_add(&leg->resets, 1, __ATOMIC_RELAXED);
	__atomic_fetch_add(&m->cnt.resets, 1, __ATOMIC_RELAXED);
	if (success) {
		SPDK_NOTICELOG("%s: reset of leg %u (%s) done\n", m->name, slot, owner_leg_name(leg));
	} else {
		SPDK_WARNLOG("%s: reset of leg %u (%s) failed\n", m->name, slot, owner_leg_name(leg));
	}
	/* Channels may report this leg's deadline again (another reset if an
	 * IO is still stuck). */
	dnv_ch_leg_reset_done(m, slot);
	/* A leg that waited for this reset to close is closed by the owner
	 * poller, never from here (DESIGN_ISSUES.md 19): SPDK's bdev layer
	 * unregisters a bdev being removed once a reset's callback returns and
	 * no descriptor is left, and a close of the last descriptor in this
	 * callback has unregistered it already. */
out:
	owner_leave(priv);
}

static void
owner_start_reset(struct owner_priv *priv, uint8_t slot)
{
	struct dnv_mirror *m = priv->m;
	struct dnv_mirror_leg *leg = &m->legs[slot];
	struct owner_reset *rs = &priv->resets[slot];
	struct spdk_io_channel *ch;
	uint8_t bit = slot_bit(slot);
	int rc;

	priv->reset_retry &= (uint8_t)~bit;
	/* One reset at a time per leg; nothing to reset once detached. */
	if (leg->resetting || leg->desc == NULL || (priv->close_ready & bit)) {
		return;
	}
	/*
	 * Our own reference on the leg channel of the owner thread: the same
	 * channel as m->owner_ch->legs[slot].ch when that exists (refcounted),
	 * and one that a concurrent detach cannot put while the reset runs.
	 */
	ch = spdk_bdev_get_io_channel(leg->desc);
	if (ch == NULL) {
		SPDK_WARNLOG("%s: no channel to reset leg %u (%s); trying again\n", m->name, slot,
			     owner_leg_name(leg));
		priv->reset_retry |= bit;
		priv->reset_retry_tick[slot] = spdk_get_ticks() + dnv_ms_to_ticks(OWNER_RESET_RETRY_MS);
		return;
	}
	rs->priv = priv;
	rs->slot = slot;
	rs->ch = ch;
	/* DESIGN 5.7: spdk_bdev_reset, never NVMe Abort (R12). */
	rc = spdk_bdev_reset(leg->desc, ch, owner_reset_done, rs);
	if (rc != 0) {
		rs->ch = NULL;
		spdk_put_io_channel(ch);
		if (rc == -ENOMEM) {
			priv->reset_retry |= bit;
			priv->reset_retry_tick[slot] = 0;	/* next poll */
		} else {
			SPDK_ERRLOG("%s: reset of leg %u (%s) not submitted: %s\n", m->name, slot,
				    owner_leg_name(leg), spdk_strerror(-rc));
			/* Let channels report again rather than never. */
			dnv_ch_leg_reset_done(m, slot);
		}
		return;
	}
	leg->resetting = true;
	priv->refs++;
}

static void
owner_handle_deadline(struct owner_priv *priv, uint8_t slot)
{
	struct dnv_mirror *m = priv->m;
	struct dnv_mirror_leg *leg = &m->legs[slot];
	int state;

	if (leg->desc == NULL) {
		return;
	}
	SPDK_WARNLOG("%s: leg %u (%s): IO past its deadline (%u ms)%s\n", m->name, slot,
		     owner_leg_name(leg), m->deadline_ms,
		     leg->resetting ? "; reset already running" : "; resetting the leg");
	/*
	 * The leg is failed (excluded with a superblock, DESIGN 5.7, 9.1) only
	 * while the mirror runs or stops in order. Before the writer exists
	 * (create/start writing their first superblock) the aborted IO fails
	 * the create/start. Once frozen, deleting or STOPPED nothing may be
	 * written (DESIGN 11.3, 10 step 5), so a late deadline (for example a
	 * lease probe sent while stopping) must not exclude a leg after the
	 * orderly-stop superblock: the failure is recorded for the status only.
	 * The reset runs in every state: it ends the stuck IO, which the
	 * teardown waits for.
	 */
	state = dnv_run_state(m);
	if (priv->sbw_ready && (state == DNV_RUN_RUNNING || state == DNV_RUN_STOPPING)) {
		dnv_owner_fail_leg(m, slot, DNV_FAIL_DEADLINE, 0, 0, UINT64_MAX, NULL);
	} else if (priv->sbw_ready) {
		owner_record_failure(leg, DNV_FAIL_DEADLINE, 0, 0);
	}
	owner_start_reset(priv, slot);
}

/* ------------------------------------------------------------------ */
/* Barriers (DESIGN 14 rule 1, ARCHITECTURE.md "Buckets")              */
/* ------------------------------------------------------------------ */

bool
dnv_barrier_try_raise(struct dnv_mirror *m, uint32_t b, enum dnv_barrier type)
{
	struct dnv_bucket *bk;

	assert(spdk_get_thread() == m->owner_thread);
	assert(b < m->nbuckets);

	if (b >= m->nbuckets || type == DNV_BARRIER_NONE) {
		return false;
	}
	bk = &m->buckets[b];
	/* One holder per bucket; only the owner writes the word. */
	if (__atomic_load_n(&bk->barrier, __ATOMIC_SEQ_CST) != DNV_BARRIER_NONE) {
		return false;
	}
	/* DESIGN 14 rule 1: set the word (SEQ_CST) before reading counts. */
	__atomic_store_n(&bk->barrier, (uint32_t)type, __ATOMIC_SEQ_CST);
	return true;
}

void
dnv_barrier_lower(struct dnv_mirror *m, uint32_t b)
{
	assert(spdk_get_thread() == m->owner_thread);
	assert(b < m->nbuckets);

	if (b >= m->nbuckets) {
		return;
	}
	__atomic_store_n(&m->buckets[b].barrier, (uint32_t)DNV_BARRIER_NONE, __ATOMIC_SEQ_CST);
}

bool
dnv_barrier_drained(struct dnv_mirror *m, uint32_t b)
{
	struct dnv_bucket *bk;
	uint32_t type;

	assert(b < m->nbuckets);
	if (b >= m->nbuckets) {
		return false;
	}
	bk = &m->buckets[b];
	type = __atomic_load_n(&bk->barrier, __ATOMIC_SEQ_CST);
	/* DESIGN 14 rule 1: SEQ_CST loads of the counts after the raise.
	 * COPY/SCRUB wait for writes, EQUALIZE for writes and reads. */
	if (__atomic_load_n(&bk->writes, __ATOMIC_SEQ_CST) != 0) {
		return false;
	}
	if (type == DNV_BARRIER_EQUALIZE && __atomic_load_n(&bk->reads, __ATOMIC_SEQ_CST) != 0) {
		return false;
	}
	return true;
}

void
dnv_barrier_wait_drained(struct dnv_mirror *m, uint32_t b, dnv_owner_cb cb, void *arg)
{
	struct owner_priv *priv = owner_priv(m);
	struct dnv_sbw_req *r;

	assert(spdk_get_thread() == m->owner_thread);

	/* Checked at once (cb may run before this returns), then by the
	 * owner poller. */
	if (dnv_barrier_drained(m, b)) {
		cb(m, arg);
		return;
	}
	if (priv == NULL) {
		SPDK_ERRLOG("%s: barrier wait without owner state\n", m->name);
		return;
	}
	r = node_get(priv);
	r->kind = OWNER_NODE_OWNER_CB;
	r->owner_cb = cb;
	r->arg = arg;
	r->bucket = b;
	TAILQ_INSERT_TAIL(&priv->waits, r, link);
}

/* ------------------------------------------------------------------ */
/* Epoch drains (DESIGN 9.2 step 2, 14 rule 2)                         */
/* ------------------------------------------------------------------ */

static void
owner_epoch_start(struct owner_priv *priv)
{
	struct dnv_mirror *m = priv->m;
	uint64_t old;

	assert(!priv->epoch_active);
	/* Every request queued so far is covered by this one flip. */
	OWNER_LIST_MOVE(&priv->epoch_waiters, &priv->epoch_queue);
	old = __atomic_load_n(&m->epoch, __ATOMIC_SEQ_CST);
	/* DESIGN 14 rule 2: the caller stored the leg-set word first; then the
	 * next epoch (SEQ_CST); then wait for the old epoch's counter. */
	__atomic_store_n(&m->epoch, old + 1, __ATOMIC_SEQ_CST);
	priv->epoch_old = old;
	priv->epoch_active = true;
}

void
dnv_epoch_flip_and_drain(struct dnv_mirror *m, dnv_owner_cb cb, void *arg)
{
	struct owner_priv *priv = owner_priv(m);
	struct dnv_sbw_req *r;

	assert(spdk_get_thread() == m->owner_thread);

	if (priv == NULL) {
		SPDK_ERRLOG("%s: epoch drain without owner state\n", m->name);
		return;
	}
	r = node_get(priv);
	r->kind = OWNER_NODE_OWNER_CB;
	r->owner_cb = cb;
	r->arg = arg;
	TAILQ_INSERT_TAIL(&priv->epoch_queue, r, link);
	/* Flips are serialized: one requested during a drain starts after
	 * it. cb always runs from the owner poller. */
	if (!priv->epoch_active) {
		owner_epoch_start(priv);
	}
}

/* ------------------------------------------------------------------ */
/* Timers                                                              */
/* ------------------------------------------------------------------ */

void
dnv_owner_after_ms(struct dnv_mirror *m, uint64_t ms, dnv_owner_cb cb, void *arg)
{
	struct owner_priv *priv = owner_priv(m);
	struct dnv_sbw_req *r;

	assert(spdk_get_thread() == m->owner_thread);

	if (priv == NULL) {
		SPDK_ERRLOG("%s: timer without owner state\n", m->name);
		return;
	}
	r = node_get(priv);
	r->kind = OWNER_NODE_OWNER_CB;
	r->owner_cb = cb;
	r->arg = arg;
	r->tick = spdk_get_ticks() + dnv_ms_to_ticks(ms);
	TAILQ_INSERT_TAIL(&priv->timers, r, link);
}

/* ------------------------------------------------------------------ */
/* Closing legs (REMOVE events, removed legs)                          */
/* ------------------------------------------------------------------ */

static void
owner_close_finished(struct owner_priv *priv, uint8_t slot)
{
	struct dnv_mirror *m = priv->m;
	struct dnv_mirror_leg *leg = &m->legs[slot];
	uint8_t bit = slot_bit(slot);

	if (priv->empty_after & bit) {
		priv->empty_after &= (uint8_t)~bit;
		if (leg->state == DNV_LEG_REMOVED) {
			leg->state = DNV_LEG_EMPTY;
		}
	}
}

static void
owner_close_detached(struct dnv_mirror *m, uint8_t slot, void *arg)
{
	struct owner_priv *priv = arg;

	owner_enter(priv);
	assert(priv->refs > 0);
	priv->refs--;
	if (priv->dead) {
		goto out;
	}
	priv->close_ready |= slot_bit(slot);
	owner_close_progress(priv);
out:
	owner_leave(priv);
}

/*
 * Close the descriptors whose channels are detached, once no superblock
 * IO or reset of this file still uses the leg ("if a superblock write is
 * in flight to that leg, let it fail first").
 */
static void
owner_close_progress(struct owner_priv *priv)
{
	struct dnv_mirror *m = priv->m;
	int i;

	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		struct dnv_mirror_leg *leg = &m->legs[i];
		uint8_t bit = slot_bit(i);

		if (priv->close_ready & bit) {
			/* Also wait for the leg's own "removed" copy in flight
			 * (DESIGN_ISSUES.md 11) before closing its descriptor. */
			if (leg->resetting || ((priv->w.inflight | priv->tomb_inflight) & bit)) {
				continue;
			}
			priv->close_ready &= (uint8_t)~bit;
			priv->closing &= (uint8_t)~bit;
			priv->reset_retry &= (uint8_t)~bit;
			if (leg->desc != NULL) {
				dnv_leg_close(m, (uint8_t)i);
			}
			SPDK_NOTICELOG("%s: leg %u closed\n", m->name, i);
			owner_close_finished(priv, (uint8_t)i);
		} else if ((priv->foreign_close & bit) && leg->desc == NULL) {
			priv->foreign_close &= (uint8_t)~bit;
			owner_close_finished(priv, (uint8_t)i);
		}
	}
}

/* Detach every channel from the leg, then close its descriptor. With
 * empty_after, a REMOVED leg becomes EMPTY once closed. */
static void
owner_close_leg(struct owner_priv *priv, uint8_t slot, bool empty_after)
{
	struct dnv_mirror *m = priv->m;
	struct dnv_mirror_leg *leg = &m->legs[slot];
	uint8_t bit = slot_bit(slot);

	if (empty_after) {
		priv->empty_after |= bit;
	}
	if ((priv->closing | priv->foreign_close) & bit) {
		return;
	}
	if (leg->desc == NULL) {
		owner_close_finished(priv, slot);
		return;
	}
	if (__atomic_load_n(&leg->ch_detaching, __ATOMIC_ACQUIRE)) {
		/* Another file is detaching it; wait until it closed it. */
		priv->foreign_close |= bit;
		return;
	}
	priv->closing |= bit;
	priv->refs++;
	dnv_ch_detach_leg(m, slot, owner_close_detached, priv);
}

void
dnv_owner_leg_removed(struct dnv_mirror *m, uint8_t slot)
{
	struct owner_priv *priv = owner_priv(m);
	struct dnv_mirror_leg *leg;
	int state;

	assert(spdk_get_thread() == m->owner_thread);

	if (slot >= DNV_MIRROR_MAX_SLOTS) {
		return;
	}
	leg = &m->legs[slot];
	if (leg->desc == NULL) {
		SPDK_DEBUGLOG(dnv_mirror, "%s: REMOVE on leg %u, already closed\n", m->name, slot);
		return;
	}
	if (priv == NULL || !priv->sbw_ready) {
		/* A create or start is running: its own IO to the leg fails it.
		 * Remembered here and handled once the writer is set up
		 * (dnv_sbw_init); on a failed start core.c closes every leg. */
		owner_record_failure(leg, DNV_FAIL_REMOVE_EVENT, 0, 0);
		SPDK_WARNLOG("%s: leg %u (%s) is being removed during create/start\n", m->name, slot,
			     owner_leg_name(leg));
		return;
	}
	if ((priv->closing | priv->foreign_close) & slot_bit(slot)) {
		return;
	}
	state = dnv_run_state(m);
	if (state == DNV_RUN_DELETING || state == DNV_RUN_STOPPED) {
		/* The teardown closes every leg itself. */
		owner_record_failure(leg, DNV_FAIL_REMOVE_EVENT, 0, 0);
		SPDK_NOTICELOG("%s: leg %u (%s) removed during teardown\n", m->name, slot,
			       owner_leg_name(leg));
		return;
	}

	SPDK_WARNLOG("%s: leg %u (%s) is being removed (REMOVE event)\n", m->name, slot,
		     owner_leg_name(leg));
	/* DESIGN 2, 9.1: REMOVE is a failure of that leg (the last healthy leg
	 * stays healthy: its IO then fails and the lease runs out). */
	dnv_owner_fail_leg(m, slot, DNV_FAIL_REMOVE_EVENT, 0, 0, UINT64_MAX, NULL);
	if (leg->desc == NULL || __atomic_load_n(&leg->ch_detaching, __ATOMIC_ACQUIRE)) {
		/* fill.c dropped the leg itself (dnv_fill_leg_failed). */
		return;
	}
	/* The descriptor must be closed by its owner (bdev.h REMOVE). */
	owner_close_leg(priv, slot, false);
}

struct owner_event_fwd {
	struct dnv_mirror	*m;
	uint8_t			slot;
};

static void
owner_event_fwd_msg(void *arg)
{
	struct owner_event_fwd *fwd = arg;

	dnv_owner_leg_removed(fwd->m, fwd->slot);
	free(fwd);
}

void
dnv_leg_event_cb(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *event_ctx)
{
	struct dnv_leg_evctx *ev = event_ctx;
	struct owner_event_fwd *fwd;

	if (ev == NULL) {
		return;
	}
	switch (type) {
	case SPDK_BDEV_EVENT_REMOVE:
		if (ev->m != NULL && ev->slot >= 0 && ev->slot < DNV_MIRROR_MAX_SLOTS) {
			if (spdk_get_thread() == ev->m->owner_thread) {
				dnv_owner_leg_removed(ev->m, (uint8_t)ev->slot);
				break;
			}
			/* Descriptors are opened on the owner thread, so events
			 * arrive there; forward if not. */
			fwd = calloc(1, sizeof(*fwd));
			if (fwd == NULL) {
				SPDK_ERRLOG("dnv_mirror: no memory to forward a REMOVE event of %s\n",
					    spdk_bdev_get_name(bdev));
				break;
			}
			fwd->m = ev->m;
			fwd->slot = (uint8_t)ev->slot;
			dnv_owner_send(ev->m, owner_event_fwd_msg, fwd);
		} else if (ev->probe != NULL) {
			/* Probed only: its user discards it. */
			ev->probe->removed = true;
			SPDK_NOTICELOG("dnv_mirror: probed bdev %s is being removed\n",
				       spdk_bdev_get_name(bdev));
		}
		break;
	case SPDK_BDEV_EVENT_RESIZE:
		/* Geometry is fixed at create (DESIGN 3.1). */
		SPDK_NOTICELOG("dnv_mirror: leg bdev %s resized; ignored\n", spdk_bdev_get_name(bdev));
		break;
	case SPDK_BDEV_EVENT_MEDIA_MANAGEMENT:
		SPDK_NOTICELOG("dnv_mirror: media management event on leg bdev %s; ignored\n",
			       spdk_bdev_get_name(bdev));
		break;
	default:
		SPDK_NOTICELOG("dnv_mirror: event %d on leg bdev %s; ignored\n", (int)type,
			       spdk_bdev_get_name(bdev));
		break;
	}
}

/* ------------------------------------------------------------------ */
/* The owner poller                                                    */
/* ------------------------------------------------------------------ */

static int
owner_poll(void *arg)
{
	struct owner_priv *priv = arg;
	struct dnv_mirror *m = priv->m;
	struct owner_list ready;
	struct dnv_sbw_req *r, *tmp;
	uint64_t now = spdk_get_ticks();
	uint32_t pending;
	uint8_t bits;
	bool busy = false;
	int i;

	owner_enter(priv);
	TAILQ_INIT(&ready);

	/* Deadlines reported by channels (DESIGN 5.7). */
	pending = __atomic_exchange_n(&priv->deadline_pending, 0, __ATOMIC_SEQ_CST);
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (pending & slot_bit(i)) {
			owner_handle_deadline(priv, (uint8_t)i);
			busy = true;
		}
	}
	/* Resets that could not be submitted. */
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if ((priv->reset_retry & slot_bit(i)) && now >= priv->reset_retry_tick[i]) {
			owner_start_reset(priv, (uint8_t)i);
			busy = true;
		}
	}
	/* REMOVE events from before the writer was set up. */
	bits = priv->removed_pending;
	priv->removed_pending = 0;
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (bits & slot_bit(i)) {
			dnv_owner_leg_removed(m, (uint8_t)i);
			busy = true;
		}
	}
	/* Fail-report replies to resend. */
	TAILQ_FOREACH_SAFE(r, &priv->replies, link, tmp) {
		struct dnv_fail_report *rep = r->arg;

		if (spdk_thread_send_msg(rep->reply_thread, dnv_io_fail_reply, rep) != 0) {
			break;
		}
		TAILQ_REMOVE(&priv->replies, r, link);
		node_put(priv, r);
		busy = true;
	}

	/* A superblock write that reached no leg. */
	if (priv->w.active && priv->w.result_deferred && priv->w.outstanding == 0) {
		sbw_write_done(priv);
		busy = true;
		if (priv->dead) {
			goto out;
		}
	}
	/* Merged requests, and the stuck writer's retry (DESIGN 6.2 step 1,
	 * 6.5). */
	if (sbw_maybe_start(m)) {
		busy = true;
	}
	owner_close_progress(priv);

	/* Epoch drain (DESIGN 14 rule 2). */
	if (priv->epoch_active &&
	    __atomic_load_n(&m->epoch_count[priv->epoch_old & 1], __ATOMIC_SEQ_CST) == 0) {
		OWNER_LIST_MOVE(&ready, &priv->epoch_waiters);
		priv->epoch_active = false;
		if (!TAILQ_EMPTY(&priv->epoch_queue)) {
			owner_epoch_start(priv);
		}
	}
	/* Barrier drain waits (DESIGN 14 rule 1). */
	TAILQ_FOREACH_SAFE(r, &priv->waits, link, tmp) {
		if (dnv_barrier_drained(m, r->bucket)) {
			TAILQ_REMOVE(&priv->waits, r, link);
			TAILQ_INSERT_TAIL(&ready, r, link);
		}
	}
	/* Timers. */
	TAILQ_FOREACH_SAFE(r, &priv->timers, link, tmp) {
		if (now >= r->tick) {
			TAILQ_REMOVE(&priv->timers, r, link);
			TAILQ_INSERT_TAIL(&ready, r, link);
		}
	}
	/* Deferred superblock callbacks. */
	OWNER_LIST_MOVE(&ready, &priv->done);

	if (!TAILQ_EMPTY(&ready)) {
		busy = true;
		owner_deliver(priv, &ready);
	}
out:
	if (!owner_leave(priv)) {
		return SPDK_POLLER_BUSY;
	}
	return busy ? SPDK_POLLER_BUSY : SPDK_POLLER_IDLE;
}

/* ------------------------------------------------------------------ */
/* Set up / tear down                                                  */
/* ------------------------------------------------------------------ */

int
dnv_owner_init(struct dnv_mirror *m)
{
	struct owner_priv *priv;
	uint32_t n, i;

	assert(spdk_get_thread() == m->owner_thread);

	if (m->owner_priv != NULL) {
		return -EEXIST;
	}
	priv = calloc(1, sizeof(*priv));
	if (priv == NULL) {
		return -ENOMEM;
	}
	priv->m = m;
	TAILQ_INIT(&priv->free_nodes);
	SLIST_INIT(&priv->heap_nodes);
	TAILQ_INIT(&priv->waits);
	TAILQ_INIT(&priv->timers);
	TAILQ_INIT(&priv->epoch_waiters);
	TAILQ_INIT(&priv->epoch_queue);
	TAILQ_INIT(&priv->done);
	TAILQ_INIT(&priv->replies);

	/* One barrier wait per bucket (promotion raises them all) plus a
	 * margin for timers, drains, requests and callbacks. */
	n = (m->nbuckets != 0 ? m->nbuckets : DNV_DEFAULT_BUCKETS) + OWNER_POOL_EXTRA;
	priv->node_array = calloc(n, sizeof(*priv->node_array));
	if (priv->node_array == NULL) {
		free(priv);
		return -ENOMEM;
	}
	for (i = 0; i < n; i++) {
		TAILQ_INSERT_TAIL(&priv->free_nodes, &priv->node_array[i], link);
	}

	TAILQ_INIT(&m->sbw.reqs);
	TAILQ_INIT(&m->sbw.inflight_reqs);

	priv->poller = SPDK_POLLER_REGISTER(owner_poll, priv, DNV_OWNER_POLL_US);
	if (priv->poller == NULL) {
		free(priv->node_array);
		free(priv);
		return -ENOMEM;
	}
	m->sbw.priv = priv;
	__atomic_store_n(&m->owner_priv, (void *)priv, __ATOMIC_RELEASE);
	return 0;
}

static void
owner_free_epoch_bitmaps(struct owner_list *list)
{
	struct dnv_sbw_req *r;

	TAILQ_FOREACH(r, list, link) {
		if (r->owner_cb == owner_free_bitmap_cb) {
			dnv_bitmap_free(r->arg);
			r->owner_cb = NULL;
			r->arg = NULL;
		}
	}
}

void
dnv_owner_fini(struct dnv_mirror *m)
{
	struct owner_priv *priv = owner_priv(m);

	assert(spdk_get_thread() == m->owner_thread);

	if (priv == NULL) {
		return;
	}
	if (priv->w.active || priv->refs != 0) {
		/* Late completions only touch priv, which stays allocated until
		 * they ended. */
		SPDK_WARNLOG("%s: owner state torn down with IO in flight (sb %d, refs %u)\n",
			     m->name, priv->w.active, priv->refs);
	}
	spdk_poller_unregister(&priv->poller);
	/* Cancels timers and waits; completes nothing. Removed legs' todo
	 * bitmaps waiting for a drain are freed now: no write runs any more. */
	owner_free_epoch_bitmaps(&priv->epoch_waiters);
	owner_free_epoch_bitmaps(&priv->epoch_queue);
	TAILQ_INIT(&m->sbw.reqs);
	TAILQ_INIT(&m->sbw.inflight_reqs);
	m->sbw.busy = false;
	m->sbw.priv = NULL;
	__atomic_store_n(&m->owner_priv, NULL, __ATOMIC_RELEASE);
	priv->dead = true;
	priv->m = NULL;
	owner_priv_try_free(priv);
}
