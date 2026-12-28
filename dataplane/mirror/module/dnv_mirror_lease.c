/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_mirror lease objects (DESIGN 11.1, 11.2): one per lease group (the
 * pool) and term, created on first use, by the gate (dnv_mirror_lease_flag,
 * dnv_mirror_lease_valid_until) or by the first create or start of the
 * group and term, and never freed.
 * The object's flag and its expiry are what the gate reads on every host
 * IO.
 *
 * The flag (include/dnv_mirror.h) has three values: 0 held and serving, a
 * mirror of the object is RUNNING; 1 lost, for ever; 2 held but not serving,
 * no mirror of the object is RUNNING. A new object starts at 2. The running
 * count moves it 2 -> 0 when a mirror enters RUNNING and 0 -> 2 when the last
 * one leaves RUNNING, both by compare-and-swap, so that a lost lease stays
 * lost; the count and those moves change together under g_lease_mutex, since
 * the mirrors of one object sit on two owner threads. Losing the lease is an
 * exchange to 1 from any value, without the mutex: either it comes before a
 * move's compare-and-swap, which then fails, or after it, and the flag ends
 * at 1 either way. So "no mirror runs" makes a gate silent whatever the
 * agent above did, and a deposed primary's gate stays silent for ever.
 *
 * The object also holds the lease's expiry, valid_until (DESIGN 11.2): a
 * tick, the submit tick of the newest successful leg IO of a healthy leg of
 * a RUNNING mirror of the object plus that mirror's lease. The mirrors move
 * it forward only (dnv_lease_extend): before one enters RUNNING, and at each
 * of its lease checks. The gate compares the clock with it when it passes
 * an IO to its base and when the IO comes back, so the lease ends at that
 * tick on every thread at once, whatever its poller does.
 *
 * A unit of its own, with no SPDK thread, bdev or log in it, so that a unit
 * test (mirror/test/unit/lease_ut.c) builds it alone. What a lost lease
 * does to the mirrors of its group (dnv_lease_lose: every one freezes)
 * stays in dnv_mirror_core.c, beside the mirror registry.
 */

#include "dnv_mirror_internal.h"

#include <pthread.h>

/* Lease objects (DESIGN 11.1, 11.2): never freed. The mutex guards the
 * list, every object's running count and the flag's 0 <-> 2 moves. */
static pthread_mutex_t g_lease_mutex = PTHREAD_MUTEX_INITIALIZER;
static TAILQ_HEAD(, dnv_lease) g_leases = TAILQ_HEAD_INITIALIZER(g_leases);

struct dnv_lease *
dnv_lease_get(const char *group, uint64_t term)
{
	struct dnv_lease *l;

	if (group == NULL) {
		return NULL;
	}
	pthread_mutex_lock(&g_lease_mutex);
	TAILQ_FOREACH(l, &g_leases, link) {
		if (l->term == term && strcmp(l->group, group) == 0) {
			pthread_mutex_unlock(&g_lease_mutex);
			return l;
		}
	}
	l = calloc(1, sizeof(*l));
	if (l != NULL) {
		l->group = strdup(group);
		if (l->group == NULL) {
			free(l);
			l = NULL;
		} else {
			l->term = term;
			l->flag = DNV_MIRROR_LEASE_NOT_SERVING;	/* no mirror runs yet */
			l->valid_until = 0;			/* no contact yet */
			l->running = 0;
			TAILQ_INSERT_TAIL(&g_leases, l, link);
		}
	}
	pthread_mutex_unlock(&g_lease_mutex);
	return l;
}

/* DESIGN 11.2: the gate's view of a lease group (created on first use). */
const volatile int *
dnv_mirror_lease_flag(const char *group, uint64_t term)
{
	struct dnv_lease *l = dnv_lease_get(group, term);

	return l != NULL ? &l->flag : NULL;
}

/* DESIGN 11.2: the gate's view of the lease's expiry (created on first use). */
const volatile uint64_t *
dnv_mirror_lease_valid_until(const char *group, uint64_t term)
{
	struct dnv_lease *l = dnv_lease_get(group, term);

	return l != NULL ? &l->valid_until : NULL;
}

bool
dnv_lease_lost(const struct dnv_lease *l)
{
	return l != NULL && __atomic_load_n(&l->flag, __ATOMIC_SEQ_CST) == DNV_MIRROR_LEASE_LOST;
}

void
dnv_lease_status(const struct dnv_lease *l, bool *held, bool *serving)
{
	/* One load for both answers: a loss on the other owner thread between
	 * two loads would show held but not serving, 2, for a flag that went
	 * 0 -> 1 (lease_ut: test_status_vs_loss). */
	int flag = l != NULL ? __atomic_load_n(&l->flag, __ATOMIC_SEQ_CST) : DNV_MIRROR_LEASE_LOST;

	*held = flag != DNV_MIRROR_LEASE_LOST;
	*serving = flag == DNV_MIRROR_LEASE_SERVING;
}

bool
dnv_lease_set_lost(struct dnv_lease *l)
{
	/* DESIGN 11.1: the flag is set and never clears; from 0 or from 2. */
	return l != NULL && __atomic_exchange_n(&l->flag, DNV_MIRROR_LEASE_LOST,
						__ATOMIC_SEQ_CST) != DNV_MIRROR_LEASE_LOST;
}

bool
dnv_lease_extend(struct dnv_lease *l, uint64_t until)
{
	/* DESIGN 11.2: forward only; mirrors on two owner threads may extend
	 * one object at once, and an older tick never lands over a newer one. */
	return l != NULL && dnv_tick_advance(&l->valid_until, until);
}

uint64_t
dnv_lease_valid_until(const struct dnv_lease *l)
{
	return l != NULL ? __atomic_load_n(&l->valid_until, __ATOMIC_SEQ_CST) : 0;
}

/* Under g_lease_mutex: from -> to, unless the flag is something else (1). */
static void
dnv_lease_flag_move(struct dnv_lease *l, int from, int to)
{
	int expect = from;

	__atomic_compare_exchange_n(&l->flag, &expect, to, false, __ATOMIC_SEQ_CST,
				    __ATOMIC_SEQ_CST);
}

void
dnv_lease_run_enter(struct dnv_lease *l, bool *counted)
{
	if (l == NULL || *counted) {
		return;
	}
	pthread_mutex_lock(&g_lease_mutex);
	*counted = true;
	l->running++;
	dnv_lease_flag_move(l, DNV_MIRROR_LEASE_NOT_SERVING, DNV_MIRROR_LEASE_SERVING);
	pthread_mutex_unlock(&g_lease_mutex);
}

void
dnv_lease_run_leave(struct dnv_lease *l, bool *counted)
{
	if (l == NULL || !*counted) {
		return;
	}
	pthread_mutex_lock(&g_lease_mutex);
	*counted = false;
	assert(l->running > 0);
	if (--l->running == 0) {
		dnv_lease_flag_move(l, DNV_MIRROR_LEASE_SERVING, DNV_MIRROR_LEASE_NOT_SERVING);
	}
	pthread_mutex_unlock(&g_lease_mutex);
}
