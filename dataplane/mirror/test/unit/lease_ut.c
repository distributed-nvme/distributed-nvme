/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit tests of the dnv_mirror lease objects (module/dnv_mirror_lease.c;
 * DESIGN 11.1, 11.2): one object per lease group and term, created on first
 * use and never freed; its flag, which the gate reads on every host IO,
 * with its three values (include/dnv_mirror.h: 0 held and serving, 1 lost,
 * 2 held but not serving); the running count of the object's RUNNING
 * mirrors, which moves the flag 2 -> 0 -> 2; a lost lease that never
 * clears, whatever the count does; the status's held and serving, from
 * one read of the flag, also while a loss lands; the lease's expiry, which
 * the gate also reads (0 in a new object, forward only, also when several
 * threads move it at once); a leg's contact, the submit tick of its newest
 * successful IO, which completions processed out of order never move back.
 *
 * The test #includes the unit, so that it can see the object list and its
 * mutex. Threads are real pthreads: the objects are reached from the app
 * thread and from the mirrors' owner threads (two of them, so two threads
 * move one object's count).
 *
 * Run with "make unit-run" or "make UT=lease_ut unit-run".
 */

#include "spdk/stdinc.h"

#include "spdk_internal/mock.h"
#include "CUnit/Basic.h"

#include "dnv_mirror_lease.c"

#define NTHREADS	4
#define NROUNDS		2000
#define NMOVES		20000	/* enter/leave rounds of each owner thread */
#define NLOSSES		16000	/* losses the status looks across (test_status_vs_loss) */
#define NEXTENDS	20000	/* extensions of each thread (test_extend_threads) */

#define SERVING		DNV_MIRROR_LEASE_SERVING
#define LOST		DNV_MIRROR_LEASE_LOST
#define NOT_SERVING	DNV_MIRROR_LEASE_NOT_SERVING

/* Objects of (group, term) in the list. */
static int
nobjects(const char *group, uint64_t term)
{
	struct dnv_lease *l;
	int n = 0;

	pthread_mutex_lock(&g_lease_mutex);
	TAILQ_FOREACH(l, &g_leases, link) {
		if (l->term == term && strcmp(l->group, group) == 0) {
			n++;
		}
	}
	pthread_mutex_unlock(&g_lease_mutex);
	return n;
}

static int
flag_of(const struct dnv_lease *l)
{
	return __atomic_load_n(&l->flag, __ATOMIC_SEQ_CST);
}

/* An object the test needs; without one the test cannot go on (abort, so
 * that the compiler knows it is never NULL afterwards). */
static struct dnv_lease *
must_get(const char *group, uint64_t term)
{
	struct dnv_lease *l = dnv_lease_get(group, term);

	if (l == NULL) {
		fprintf(stderr, "no lease object for %s term %" PRIu64 "\n", group, term);
		abort();
	}
	return l;
}

static uint32_t
running_of(const struct dnv_lease *l)
{
	uint32_t n;

	pthread_mutex_lock(&g_lease_mutex);
	n = l->running;
	pthread_mutex_unlock(&g_lease_mutex);
	return n;
}

/* The status's pair for l (dnv_lease_status) is (held, serving); each
 * output is set to the other answer first, so that one left unwritten
 * shows. */
static bool
status_is(const struct dnv_lease *l, bool held, bool serving)
{
	bool h = !held, s = !serving;

	dnv_lease_status(l, &h, &s);
	return h == held && s == serving;
}

/* One object per group and term; the gate's flag is the object's; the group
 * name is copied. */
static void
test_get(void)
{
	struct dnv_lease *l1, *l2, *l3, *l4;
	char name[8] = "p9";

	l1 = dnv_lease_get("p1", 3);
	CU_ASSERT_FATAL(l1 != NULL);
	CU_ASSERT(strcmp(l1->group, "p1") == 0 && l1->term == 3);
	/* A new object: held, not serving, no mirror counted. */
	CU_ASSERT(flag_of(l1) == NOT_SERVING);
	CU_ASSERT(l1->running == 0);
	CU_ASSERT(!dnv_lease_lost(l1));
	CU_ASSERT(status_is(l1, true, false));
	CU_ASSERT(dnv_lease_get("p1", 3) == l1);
	CU_ASSERT(dnv_mirror_lease_flag("p1", 3) == &l1->flag);
	/* Another term, another group: other objects. */
	l2 = dnv_lease_get("p1", 4);
	l3 = dnv_lease_get("p2", 3);
	CU_ASSERT_FATAL(l2 != NULL && l3 != NULL);
	CU_ASSERT(l2 != l1 && l3 != l1 && l3 != l2);
	CU_ASSERT(nobjects("p1", 3) == 1 && nobjects("p1", 4) == 1 && nobjects("p2", 3) == 1);
	/* The gate may ask first: the first create or start finds its object. */
	CU_ASSERT(dnv_mirror_lease_flag("p5", 1) != NULL);
	CU_ASSERT(&dnv_lease_get("p5", 1)->flag == dnv_mirror_lease_flag("p5", 1));
	/* The caller's buffer may change afterwards. */
	l4 = dnv_lease_get(name, 1);
	CU_ASSERT_FATAL(l4 != NULL);
	name[1] = '8';
	CU_ASSERT(strcmp(l4->group, "p9") == 0);
	CU_ASSERT(dnv_lease_get("p9", 1) == l4);
	/* No group: no object. */
	CU_ASSERT(dnv_lease_get(NULL, 1) == NULL);
	CU_ASSERT(dnv_mirror_lease_flag(NULL, 1) == NULL);
	CU_ASSERT(!dnv_lease_lost(NULL));
	CU_ASSERT(status_is(NULL, false, false));
	CU_ASSERT(!dnv_lease_set_lost(NULL));
}

/* No memory: no object, and nothing half made. */
static void
test_no_memory(void)
{
	MOCK_SET(calloc, NULL);
	CU_ASSERT(dnv_lease_get("nomem", 1) == NULL);
	CU_ASSERT(dnv_mirror_lease_flag("nomem", 1) == NULL);
	MOCK_CLEAR(calloc);
	CU_ASSERT(nobjects("nomem", 1) == 0);
	CU_ASSERT(dnv_lease_get("nomem", 1) != NULL);
	CU_ASSERT(nobjects("nomem", 1) == 1);
}

/* Lost: once, for ever; the gate sees it through the same flag. */
static void
test_lose(void)
{
	struct dnv_lease *l = must_get("lose", 1);
	const volatile int *flag = dnv_mirror_lease_flag("lose", 1);

	CU_ASSERT_FATAL(flag == &l->flag);
	CU_ASSERT(dnv_lease_set_lost(l));
	CU_ASSERT(dnv_lease_lost(l));
	CU_ASSERT(status_is(l, false, false));
	CU_ASSERT(*flag == LOST);
	/* Only the first call loses it (it logs); the flag stays. */
	CU_ASSERT(!dnv_lease_set_lost(l));
	CU_ASSERT(dnv_lease_lost(l) && *flag == LOST);
	/* The next term is another object, not lost. */
	CU_ASSERT(!dnv_lease_lost(dnv_lease_get("lose", 2)));
	CU_ASSERT(dnv_lease_get("lose", 1) == l && dnv_lease_lost(l));
}

/* Threads that ask for one group and term at once get one object. */
struct get_arg {
	uint64_t		term;
	struct dnv_lease	*got[NROUNDS];
};

static void *
get_thread(void *arg)
{
	struct get_arg *a = arg;
	int i;

	for (i = 0; i < NROUNDS; i++) {
		a->got[i] = dnv_lease_get("race", a->term + (uint64_t)(i % 8));
	}
	return NULL;
}

static void
test_threads(void)
{
	static struct get_arg args[NTHREADS];
	pthread_t th[NTHREADS];
	struct dnv_lease *want[8];
	int t, i, ok = 1;

	for (t = 0; t < NTHREADS; t++) {
		args[t].term = 100;
		CU_ASSERT(pthread_create(&th[t], NULL, get_thread, &args[t]) == 0);
	}
	for (t = 0; t < NTHREADS; t++) {
		pthread_join(th[t], NULL);
	}
	for (i = 0; i < 8; i++) {
		CU_ASSERT(nobjects("race", 100 + (uint64_t)i) == 1);
		want[i] = dnv_lease_get("race", 100 + (uint64_t)i);
	}
	for (t = 0; t < NTHREADS; t++) {
		for (i = 0; i < NROUNDS; i++) {
			ok &= args[t].got[i] == want[i % 8];
		}
	}
	CU_ASSERT(ok);
}

/* 2 -> 0 when a mirror enters RUNNING, 0 -> 2 when it leaves; each mirror
 * counted once, whatever is called twice. */
static void
test_run(void)
{
	struct dnv_lease *l = must_get("run", 1);
	bool a = false, b = false;

	CU_ASSERT(flag_of(l) == NOT_SERVING);
	dnv_lease_run_enter(l, &a);
	CU_ASSERT(a && l->running == 1);
	CU_ASSERT(flag_of(l) == SERVING && status_is(l, true, true) && !dnv_lease_lost(l));
	/* Counted once. */
	dnv_lease_run_enter(l, &a);
	CU_ASSERT(a && l->running == 1 && flag_of(l) == SERVING);
	/* Leaves RUNNING (a stop: the flag is 2 before the stop writes). */
	dnv_lease_run_leave(l, &a);
	CU_ASSERT(!a && l->running == 0);
	CU_ASSERT(flag_of(l) == NOT_SERVING && status_is(l, true, false) && !dnv_lease_lost(l));
	/* The states after STOPPING (STOPPED, DELETING) leave again: nothing. */
	dnv_lease_run_leave(l, &a);
	CU_ASSERT(!a && l->running == 0 && flag_of(l) == NOT_SERVING);
	/* A mirror that never ran (a failed start's DELETING): nothing. */
	dnv_lease_run_leave(l, &b);
	CU_ASSERT(!b && l->running == 0 && flag_of(l) == NOT_SERVING);
	/* And back: a start again under the same term finds the object. */
	CU_ASSERT(dnv_lease_get("run", 1) == l);
	dnv_lease_run_enter(l, &a);
	CU_ASSERT(flag_of(l) == SERVING && l->running == 1);
	dnv_lease_run_leave(l, &a);
	CU_ASSERT(flag_of(l) == NOT_SERVING && l->running == 0);
	/* No object: nothing, the mark untouched. */
	dnv_lease_run_enter(NULL, &b);
	CU_ASSERT(!b);
	b = true;
	dnv_lease_run_leave(NULL, &b);
	CU_ASSERT(b);
}

/* Lost is final, from 0 and from 2: the count goes on, the flag stays 1. */
static void
test_lost_final(void)
{
	struct dnv_lease *l = must_get("final", 1), *l2 = must_get("final", 2);
	bool a = false, b = false, c = false;

	/* From 0: a running mirror's lease is lost (the lease check, or a
	 * freeze of the group); this call loses it, so it logs. */
	dnv_lease_run_enter(l, &a);
	CU_ASSERT(flag_of(l) == SERVING);
	CU_ASSERT(dnv_lease_set_lost(l));
	CU_ASSERT(flag_of(l) == LOST && dnv_lease_lost(l) && status_is(l, false, false));
	/* Its freeze leaves RUNNING: the count drops, the flag stays 1. */
	dnv_lease_run_leave(l, &a);
	CU_ASSERT(!a && l->running == 0 && flag_of(l) == LOST);
	/* Never 1 -> 0 either. */
	dnv_lease_run_enter(l, &b);
	CU_ASSERT(b && l->running == 1 && flag_of(l) == LOST);
	dnv_lease_run_leave(l, &b);
	CU_ASSERT(l->running == 0 && flag_of(l) == LOST);
	CU_ASSERT(!dnv_lease_set_lost(l));

	/* From 2: no mirror runs (a freeze by group of a stopped pool, or a
	 * stopping mirror's lease check); this call loses it, so it logs. */
	CU_ASSERT(flag_of(l2) == NOT_SERVING);
	CU_ASSERT(dnv_lease_set_lost(l2));
	CU_ASSERT(flag_of(l2) == LOST && dnv_lease_lost(l2));
	dnv_lease_run_enter(l2, &c);
	CU_ASSERT(c && l2->running == 1 && flag_of(l2) == LOST);
	dnv_lease_run_leave(l2, &c);
	CU_ASSERT(l2->running == 0 && flag_of(l2) == LOST);
	CU_ASSERT(!dnv_lease_set_lost(l2));
	/* The gate reads it through its own pointer. */
	CU_ASSERT(*dnv_mirror_lease_flag("final", 2) == LOST);
	/* The next term starts afresh. */
	CU_ASSERT(flag_of(must_get("final", 3)) == NOT_SERVING);
}

/* Two mirrors of one object: 0 while either runs, 2 once both left. */
static void
test_two_mirrors(void)
{
	struct dnv_lease *l = must_get("two", 1), *o = must_get("two", 2);
	bool a = false, b = false, c = false;

	dnv_lease_run_enter(l, &a);
	dnv_lease_run_enter(l, &b);
	CU_ASSERT(l->running == 2 && flag_of(l) == SERVING);
	dnv_lease_run_leave(l, &a);
	CU_ASSERT(l->running == 1 && flag_of(l) == SERVING);
	dnv_lease_run_enter(l, &a);
	CU_ASSERT(l->running == 2 && flag_of(l) == SERVING);
	dnv_lease_run_leave(l, &b);
	CU_ASSERT(l->running == 1 && flag_of(l) == SERVING);
	dnv_lease_run_leave(l, &a);
	CU_ASSERT(l->running == 0 && flag_of(l) == NOT_SERVING);
	/* Another term's object is another count. */
	dnv_lease_run_enter(o, &c);
	CU_ASSERT(flag_of(o) == SERVING && flag_of(l) == NOT_SERVING && l->running == 0);
	dnv_lease_run_leave(o, &c);
	CU_ASSERT(flag_of(o) == NOT_SERVING);
}

/* A move that waits for the mutex while the lease is lost. */
struct move_arg {
	struct dnv_lease	*l;
	bool			*counted;
	bool			enter;
	int			started;
};

static void *
move_thread(void *arg)
{
	struct move_arg *a = arg;

	__atomic_store_n(&a->started, 1, __ATOMIC_SEQ_CST);
	if (a->enter) {
		dnv_lease_run_enter(a->l, a->counted);
	} else {
		dnv_lease_run_leave(a->l, a->counted);
	}
	return NULL;
}

static void
forced_race(struct dnv_lease *l, bool *counted, bool enter)
{
	struct move_arg a = { .l = l, .counted = counted, .enter = enter };
	pthread_t th;

	/* The move cannot reach its compare-and-swap while the test holds the
	 * mutex; the loss, which takes no mutex, comes first. */
	pthread_mutex_lock(&g_lease_mutex);
	CU_ASSERT(pthread_create(&th, NULL, move_thread, &a) == 0);
	while (__atomic_load_n(&a.started, __ATOMIC_SEQ_CST) == 0) {
		sched_yield();
	}
	CU_ASSERT(dnv_lease_set_lost(l));
	pthread_mutex_unlock(&g_lease_mutex);
	pthread_join(th, NULL);
}

/* Under the mutex: the flag agrees with the count, or it is 1. */
static bool
consistent(const struct dnv_lease *l)
{
	int f = flag_of(l);

	return f == LOST || (f == SERVING && l->running > 0) ||
	       (f == NOT_SERVING && l->running == 0);
}

struct owner_arg {
	struct dnv_lease	*l;
	bool			counted;
	int			lose_at;	/* this round loses the lease; -1 never */
};

static void *
owner_thread(void *arg)
{
	struct owner_arg *a = arg;
	int i;

	for (i = 0; i < NMOVES; i++) {
		dnv_lease_run_enter(a->l, &a->counted);
		if (i == a->lose_at) {
			dnv_lease_set_lost(a->l);
		}
		dnv_lease_run_leave(a->l, &a->counted);
	}
	return NULL;
}

struct check_arg {
	struct dnv_lease	*l;
	int			stop;
	int			checks;
	int			bad;		/* count and flag disagree */
	int			back;		/* not 1 after 1 was seen */
};

static void *
check_thread(void *arg)
{
	struct check_arg *a = arg;
	bool lost = false;

	while (!__atomic_load_n(&a->stop, __ATOMIC_SEQ_CST)) {
		pthread_mutex_lock(&g_lease_mutex);
		a->bad += !consistent(a->l);
		if (lost && flag_of(a->l) != LOST) {
			a->back++;
		}
		lost = lost || flag_of(a->l) == LOST;
		pthread_mutex_unlock(&g_lease_mutex);
		a->checks++;
	}
	return NULL;
}

/* Two owner threads move one object's count at once (the first loses the
 * lease in round lose_at, unless it is -1); a checker reads the count and
 * the flag under the mutex meanwhile, its findings in *ck. */
static void
run_owners(struct dnv_lease *l, int lose_at, struct check_arg *ck)
{
	struct owner_arg o[2] = {
		{ .l = l, .lose_at = lose_at },
		{ .l = l, .lose_at = -1 },
	};
	pthread_t th[3];
	int i;

	memset(ck, 0, sizeof(*ck));
	ck->l = l;
	CU_ASSERT(pthread_create(&th[2], NULL, check_thread, ck) == 0);
	for (i = 0; i < 2; i++) {
		CU_ASSERT(pthread_create(&th[i], NULL, owner_thread, &o[i]) == 0);
	}
	for (i = 0; i < 2; i++) {
		pthread_join(th[i], NULL);
	}
	__atomic_store_n(&ck->stop, 1, __ATOMIC_SEQ_CST);
	pthread_join(th[2], NULL);
	CU_ASSERT(!o[0].counted && !o[1].counted);
	CU_ASSERT(running_of(l) == 0);
}

/* A loss against a 0 -> 2 move (and a 2 -> 0 one): forced orders, then two
 * owner threads at once. */
static void
test_lose_vs_moves(void)
{
	struct dnv_lease *l;
	struct check_arg ck;
	bool a = false, b = false;

	/* The loss before the last mirror's 0 -> 2 move: the move fails. */
	l = must_get("race", 1000);
	dnv_lease_run_enter(l, &a);
	CU_ASSERT(flag_of(l) == SERVING);
	forced_race(l, &a, false);
	CU_ASSERT(!a && running_of(l) == 0 && flag_of(l) == LOST);
	/* The loss after it: 2, then 1. */
	l = must_get("race", 1001);
	dnv_lease_run_enter(l, &a);
	dnv_lease_run_leave(l, &a);
	CU_ASSERT(flag_of(l) == NOT_SERVING);
	CU_ASSERT(dnv_lease_set_lost(l));
	CU_ASSERT(flag_of(l) == LOST);
	/* The loss before a first mirror's 2 -> 0 move: the move fails. */
	l = must_get("race", 1002);
	forced_race(l, &b, true);
	CU_ASSERT(b && running_of(l) == 1 && flag_of(l) == LOST);
	dnv_lease_run_leave(l, &b);
	CU_ASSERT(running_of(l) == 0 && flag_of(l) == LOST);

	/* Two owner threads, no loss: the count and the flag agree at every
	 * look, and the flag ends at 2. */
	l = must_get("race", 1003);
	run_owners(l, -1, &ck);
	CU_ASSERT(ck.checks > 0 && ck.bad == 0);
	CU_ASSERT(flag_of(l) == NOT_SERVING);
	/* ... and one of them loses the lease half way: 1 at the end, and
	 * never anything else once 1 was seen. */
	l = must_get("race", 1004);
	run_owners(l, NMOVES / 2, &ck);
	CU_ASSERT(ck.bad == 0 && ck.back == 0);
	CU_ASSERT(flag_of(l) == LOST);
}

/*
 * The pair rule for one look at the status (dnv_lease_status): the pair is
 * one a value of the flag gives, (true, true) for 0, (true, false) for 2,
 * (false, false) for 1, so never (false, true); once the loss was seen,
 * only (false, false), for 1 is final; and while the flag cannot be 2
 * (may_be_2 false: a mirror of the object runs and only a loss moves the
 * flag), never (true, false). A status made of two reads of the flag breaks
 * the last part when a loss lands between them: held from the 0, not
 * serving from the 1.
 */
static bool
pair_ok(bool held, bool serving, bool lost_seen, bool may_be_2)
{
	if (!held && serving) {
		return false;
	}
	if (lost_seen) {
		return !held && !serving;
	}
	return may_be_2 || held == serving;
}

/* Looks at the lease as the status does, one dnv_lease_status per look,
 * without the mutex, while owner threads move the count (the flag may be
 * 2). The stop is read before a look, so that the last look comes after
 * whatever the test did before it stopped the thread. */
struct look_arg {
	struct dnv_lease	*l;
	int			stop;
	int			looks;
	int			bad;		/* a pair the rule refuses */
	bool			saw_lost;	/* a look saw (false, false) */
};

static void *
look_thread(void *arg)
{
	struct look_arg *a = arg;
	bool held, serving, last;

	do {
		last = __atomic_load_n(&a->stop, __ATOMIC_SEQ_CST);
		dnv_lease_status(a->l, &held, &serving);
		a->bad += !pair_ok(held, serving, a->saw_lost, true);
		a->saw_lost = a->saw_lost || !held;
		a->looks++;
	} while (!last);
	return NULL;
}

/* The status's pair from one read of the flag: the pair rule by hand; the
 * pair in each state, (false, false) for no object; and a look on a third
 * thread, while two owner threads move the count and one of them loses the
 * lease half way, sees only pairs the rule allows, and the loss. */
static void
test_status(void)
{
	struct dnv_lease *l = must_get("status", 1);
	struct look_arg look = { 0 };
	struct check_arg ck;
	pthread_t th;
	bool a = false, b = false;

	/* The rule refuses the torn pair of a 0 -> 1 loss read twice, (true,
	 * false) where the flag cannot be 2; serving without held; and held
	 * after the loss. It allows the three pairs where they can be. */
	CU_ASSERT(!pair_ok(true, false, false, false));
	CU_ASSERT(!pair_ok(false, true, false, true) && !pair_ok(false, true, false, false));
	CU_ASSERT(!pair_ok(true, true, true, true) && !pair_ok(true, false, true, true));
	CU_ASSERT(pair_ok(true, true, false, false) && pair_ok(false, false, false, false));
	CU_ASSERT(pair_ok(true, true, false, true) && pair_ok(true, false, false, true));
	CU_ASSERT(pair_ok(false, false, false, true) && pair_ok(false, false, true, true));

	/* No object: neither held nor serving. */
	CU_ASSERT(status_is(NULL, false, false));
	/* 2, a new object: held, not serving. */
	CU_ASSERT(flag_of(l) == NOT_SERVING && status_is(l, true, false));
	/* 0: held and serving, while either of two mirrors runs. */
	dnv_lease_run_enter(l, &a);
	CU_ASSERT(flag_of(l) == SERVING && status_is(l, true, true));
	dnv_lease_run_enter(l, &b);
	CU_ASSERT(status_is(l, true, true));
	dnv_lease_run_leave(l, &a);
	CU_ASSERT(status_is(l, true, true));
	/* 2 again once both left. */
	dnv_lease_run_leave(l, &b);
	CU_ASSERT(flag_of(l) == NOT_SERVING && status_is(l, true, false));
	/* 1 from 0: neither, and so on after the count drops. */
	dnv_lease_run_enter(l, &a);
	CU_ASSERT(dnv_lease_set_lost(l));
	CU_ASSERT(flag_of(l) == LOST && status_is(l, false, false));
	dnv_lease_run_leave(l, &a);
	CU_ASSERT(status_is(l, false, false));
	/* The gate's pointer reads the flag the status read. */
	CU_ASSERT(*dnv_mirror_lease_flag("status", 1) == LOST);
	/* 1 from 2. */
	l = must_get("status", 2);
	CU_ASSERT(status_is(l, true, false));
	CU_ASSERT(dnv_lease_set_lost(l));
	CU_ASSERT(status_is(l, false, false));

	l = must_get("status", 3);
	look.l = l;
	CU_ASSERT_FATAL(pthread_create(&th, NULL, look_thread, &look) == 0);
	run_owners(l, NMOVES / 2, &ck);
	__atomic_store_n(&look.stop, 1, __ATOMIC_SEQ_CST);
	pthread_join(th, NULL);
	CU_ASSERT(look.looks > 0 && look.bad == 0 && look.saw_lost);
	CU_ASSERT(ck.bad == 0 && ck.back == 0);
	CU_ASSERT(status_is(l, false, false));
}

/* Looks at one object after another as the status does, until it sees the
 * loss that the test thread makes once the first look at the object was
 * published. Every object has a mirror running: its flag goes 0 -> 1, never
 * to 2, while the looks go on. */
struct tear_arg {
	struct dnv_lease	**l;
	int			at;		/* the object looked at, published */
	int			looks;
	int			first_bad;	/* a first look not (true, true) */
	int			bad;		/* a pair the rule refuses */
};

static void *
tear_thread(void *arg)
{
	struct tear_arg *a = arg;
	bool held, serving;
	int i;

	for (i = 0; i < NLOSSES; i++) {
		dnv_lease_status(a->l[i], &held, &serving);
		a->first_bad += !(held && serving);
		a->looks++;
		__atomic_store_n(&a->at, i, __ATOMIC_SEQ_CST);
		do {
			dnv_lease_status(a->l[i], &held, &serving);
			a->bad += !pair_ok(held, serving, false, false);
			/* A host with few CPUs: let the losing thread run. */
			if ((++a->looks & 1023) == 0) {
				sched_yield();
			}
		} while (held);
	}
	return NULL;
}

/* The status while a loss lands: a look on one thread while the test thread
 * loses the lease of a running mirror, NLOSSES times, sees held and serving,
 * then neither, and never held but not serving, the pair two reads of the flag
 * show when the 0 -> 1 comes between them. */
static void
test_status_vs_loss(void)
{
	static struct dnv_lease *l[NLOSSES];
	static bool counted[NLOSSES];
	struct tear_arg t = { .l = l, .at = -1 };
	pthread_t th;
	int i, ok = 1;

	for (i = 0; i < NLOSSES; i++) {
		l[i] = must_get("tear", (uint64_t)i + 1);
		dnv_lease_run_enter(l[i], &counted[i]);
		ok &= flag_of(l[i]) == SERVING;
	}
	CU_ASSERT_FATAL(ok);
	CU_ASSERT_FATAL(pthread_create(&th, NULL, tear_thread, &t) == 0);
	for (i = 0; i < NLOSSES; i++) {
		while (__atomic_load_n(&t.at, __ATOMIC_SEQ_CST) < i) {
			sched_yield();
		}
		ok &= dnv_lease_set_lost(l[i]);
	}
	pthread_join(th, NULL);
	if (t.first_bad != 0 || t.bad != 0) {
		fprintf(stderr, "status vs loss: %d torn pairs, %d bad first looks, in %d looks\n",
			t.bad, t.first_bad, t.looks);
	}
	CU_ASSERT(ok);
	CU_ASSERT(t.looks >= 2 * NLOSSES);
	CU_ASSERT(t.first_bad == 0 && t.bad == 0);
	for (i = 0; i < NLOSSES; i++) {
		dnv_lease_run_leave(l[i], &counted[i]);
		ok &= !counted[i] && running_of(l[i]) == 0 && status_is(l[i], false, false);
	}
	CU_ASSERT(ok);
}

/* The lease's expiry (DESIGN 11.2): 0 in a new object, and the gate's
 * pointer is the object's, beside the flag's; it moves forward only, never
 * back and never to the tick it has; neither the flag's moves nor a loss
 * touch it; another term has its own; no group or no memory: nothing. */
static void
test_valid_until(void)
{
	struct dnv_lease *l = must_get("until", 1), *o = must_get("until", 2);
	struct dnv_lease *g;
	bool a = false;

	CU_ASSERT(dnv_lease_valid_until(l) == 0);
	CU_ASSERT(dnv_mirror_lease_valid_until("until", 1) == &l->valid_until);
	CU_ASSERT(*dnv_mirror_lease_valid_until("until", 1) == 0);
	/* Forward: a mirror's newer contact plus its lease. */
	CU_ASSERT(dnv_lease_extend(l, 5000));
	CU_ASSERT(dnv_lease_valid_until(l) == 5000);
	CU_ASSERT(dnv_lease_extend(l, 7000));
	CU_ASSERT(*dnv_mirror_lease_valid_until("until", 1) == 7000);
	/* Never back: another mirror of the object whose contact is older, or
	 * the same lease check again. */
	CU_ASSERT(!dnv_lease_extend(l, 6000));
	CU_ASSERT(!dnv_lease_extend(l, 7000));
	CU_ASSERT(!dnv_lease_extend(l, 0));
	CU_ASSERT(dnv_lease_valid_until(l) == 7000);
	/* Another term's object has its own. */
	CU_ASSERT(dnv_lease_valid_until(o) == 0);
	/* The flag's moves and a loss leave it as it is: the gate reads both. */
	dnv_lease_run_enter(l, &a);
	CU_ASSERT(flag_of(l) == SERVING && dnv_lease_valid_until(l) == 7000);
	dnv_lease_run_leave(l, &a);
	CU_ASSERT(flag_of(l) == NOT_SERVING && dnv_lease_valid_until(l) == 7000);
	CU_ASSERT(dnv_lease_set_lost(l));
	CU_ASSERT(flag_of(l) == LOST && dnv_lease_valid_until(l) == 7000);
	/* The gate may ask first; both pointers are one object's. */
	g = must_get("until", 9);
	CU_ASSERT(dnv_mirror_lease_valid_until("until", 9) == &g->valid_until);
	CU_ASSERT(dnv_mirror_lease_flag("until", 9) == &g->flag);
	CU_ASSERT(nobjects("until", 9) == 1);
	/* No object. */
	CU_ASSERT(!dnv_lease_extend(NULL, 1));
	CU_ASSERT(dnv_lease_valid_until(NULL) == 0);
	CU_ASSERT(dnv_mirror_lease_valid_until(NULL, 1) == NULL);
	MOCK_SET(calloc, NULL);
	CU_ASSERT(dnv_mirror_lease_valid_until("until_nomem", 1) == NULL);
	MOCK_CLEAR(calloc);
	CU_ASSERT(nobjects("until_nomem", 1) == 0);
}

/* A leg's contact (DESIGN 11.1, 14 rule 7) is the submit tick of its newest
 * successful IO (dnv_legio_done hands dnv_tick_advance the tick at which the
 * IO was sent). IO of one leg completes out of order: an IO sent at 300
 * whose success is processed first sets 300, and one sent at 200 whose
 * success is processed after it leaves 300; a completion never moves the
 * contact to a later tick than a send. */
static void
test_contact(void)
{
	uint64_t contact = 0;

	/* The first superblock, sent at 150. */
	CU_ASSERT(dnv_tick_advance(&contact, 150));
	CU_ASSERT(contact == 150);
	/* Sent at 200 and at 300; the one sent at 300 is processed first. */
	CU_ASSERT(dnv_tick_advance(&contact, 300));
	CU_ASSERT(contact == 300);
	CU_ASSERT(!dnv_tick_advance(&contact, 200));
	CU_ASSERT(contact == 300);
	CU_ASSERT(!dnv_tick_advance(&contact, 300));
	CU_ASSERT(contact == 300);
	CU_ASSERT(dnv_tick_advance(&contact, UINT64_MAX - 1));
	CU_ASSERT(contact == UINT64_MAX - 1);
	CU_ASSERT(!dnv_tick_advance(&contact, 1));
	CU_ASSERT(contact == UINT64_MAX - 1);
}

/* Threads that extend one lease object at once (two mirrors on two owner
 * threads, DESIGN 11.2), each with rising ticks and, after each, a lagging
 * one: the expiry ends at the largest tick any of them gave, and a reader
 * on another thread never sees it go back. */
struct extend_arg {
	struct dnv_lease	*l;
	uint64_t		base;		/* this thread's ticks: i * NTHREADS + base */
};

static void *
extend_thread(void *arg)
{
	struct extend_arg *a = arg;
	uint64_t i, v;

	for (i = 1; i <= NEXTENDS; i++) {
		v = i * NTHREADS + a->base;
		dnv_lease_extend(a->l, v);
		if (i > 8) {
			/* A mirror whose newest contact is older. */
			dnv_lease_extend(a->l, v - 8 * NTHREADS);
		}
	}
	return NULL;
}

struct watch_arg {
	struct dnv_lease	*l;
	int			stop;
	int			looks;
	int			back;		/* a look below the one before */
};

static void *
watch_thread(void *arg)
{
	struct watch_arg *a = arg;
	uint64_t prev = 0, v;
	int last;

	do {
		last = __atomic_load_n(&a->stop, __ATOMIC_SEQ_CST);
		v = dnv_lease_valid_until(a->l);
		a->back += v < prev;
		prev = v;
		a->looks++;
	} while (!last);
	return NULL;
}

static void
test_extend_threads(void)
{
	static struct extend_arg args[NTHREADS];
	struct watch_arg w = { 0 };
	pthread_t th[NTHREADS], wt;
	int t;

	w.l = must_get("extend", 1);
	CU_ASSERT_FATAL(pthread_create(&wt, NULL, watch_thread, &w) == 0);
	for (t = 0; t < NTHREADS; t++) {
		args[t].l = w.l;
		args[t].base = (uint64_t)t;
		CU_ASSERT(pthread_create(&th[t], NULL, extend_thread, &args[t]) == 0);
	}
	for (t = 0; t < NTHREADS; t++) {
		pthread_join(th[t], NULL);
	}
	__atomic_store_n(&w.stop, 1, __ATOMIC_SEQ_CST);
	pthread_join(wt, NULL);
	CU_ASSERT(w.looks > 0 && w.back == 0);
	CU_ASSERT(dnv_lease_valid_until(w.l) == (uint64_t)NEXTENDS * NTHREADS + NTHREADS - 1);
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int failures;

	if (CU_initialize_registry() != CUE_SUCCESS) {
		return CU_get_error();
	}
	suite = CU_add_suite("dnv_mirror_lease", NULL, NULL);
	if (suite == NULL) {
		CU_cleanup_registry();
		return CU_get_error();
	}
	CU_ADD_TEST(suite, test_get);
	CU_ADD_TEST(suite, test_no_memory);
	CU_ADD_TEST(suite, test_lose);
	CU_ADD_TEST(suite, test_threads);
	CU_ADD_TEST(suite, test_run);
	CU_ADD_TEST(suite, test_lost_final);
	CU_ADD_TEST(suite, test_two_mirrors);
	CU_ADD_TEST(suite, test_lose_vs_moves);
	CU_ADD_TEST(suite, test_status);
	CU_ADD_TEST(suite, test_status_vs_loss);
	CU_ADD_TEST(suite, test_valid_until);
	CU_ADD_TEST(suite, test_contact);
	CU_ADD_TEST(suite, test_extend_threads);

	CU_basic_set_mode(CU_BRM_VERBOSE);
	CU_basic_run_tests();
	failures = CU_get_number_of_failures();
	CU_cleanup_registry();
	return (int)failures;
}
