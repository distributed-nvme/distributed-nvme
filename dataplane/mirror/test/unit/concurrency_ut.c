/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Concurrency unit test (TEST_PLAN.md 3, DESIGN.md 6 and 14) of the REAL
 * module/dnv_mirror_io.c and module/dnv_mirror_owner.c together (plus the
 * format code), on SPDK's simulated threads:
 *
 *   thread 0  the mirror's owner thread; it also holds the owner's own
 *             mirror channel, through which every superblock is written;
 *   thread 1  a channel thread submitting host IO;
 *   thread 2  another channel thread submitting host IO.
 *
 * The leg bdevs are mocked: every leg IO is queued, and the test decides
 * when it completes and with which status. core.c and fill.c are replaced
 * by small stubs; where a fill.c step matters (a leg starting to fill, its
 * promotion, a remove), the test does that step on the owner thread the
 * way fill.c does it (DESIGN 9.2, 9.3, 9.5).
 *
 * Simulated threads run one at a time, so a race is tested at the points
 * where one side can be stopped: between whole steps of either side, and
 * between a host IO's leg-set read and its leg IO (a hook in the leg
 * submit mock runs owner code there, "inside the write's window").
 *
 * Every acknowledged write is checked against two invariants
 * (check_ack): every leg the durable superblock calls healthy has it
 * (DESIGN 5.2), and every leg that is out with a missed map has its region
 * in that map (DESIGN 5.2 step 4, 14 rule 3). Every superblock copy is
 * decoded and checked when it is sent (sb_record) and per generation at the
 * end of each test (check_sb_log: 6.3 targets, the anchor rule 6.4, one
 * write at a time 14 rule 6, the same contents on every leg 3.2).
 *
 * Run with "make unit-run" (ASan + UBSan); CONCURRENCY_UT_LOG=1 prints the
 * module's log.
 */
#include "spdk_internal/cunit.h"
#include "spdk_internal/mock.h"
#include "common/lib/ut_multithread.c"

#include "dnv_mirror_internal.h"

SPDK_LOG_REGISTER_COMPONENT(dnv_mirror)

#define T_OWNER		0
#define T_CH1		1
#define T_CH2		2
#define NTHREADS	3

#define NLEG		DNV_MIRROR_MAX_SLOTS
#define REGION_BLOCKS	16
#define REGION_COUNT	8
#define DATA_OFFSET	256	/* leg blocks before the data; superblock slots are blocks 0 and 1 */
#define NBUCKETS	4	/* region r uses bucket r % 4 */
#define START_GEN	5	/* generation of the superblock each mirror starts from */
#define TERM		7
#define MAX_SB		256
#define MAX_HOSTS	128

#define BIT(s)		((uint8_t)(1u << (s)))

/* ------------------------------------------------------------------ */
/* Fake legs and their IO                                              */
/* ------------------------------------------------------------------ */

struct fake_leg {
	int		devtag;		/* io_device of the leg's channels */
	struct spdk_bdev bdev;
};
static struct fake_leg g_leg[NLEG];
static struct spdk_bdev_desc *g_desc[NLEG];

enum { K_ANY = -1, K_SB = 0, K_WRITE = 1, K_READ = 2 };

struct host;

/* One leg IO waiting for the test to complete it. */
struct fio {
	struct spdk_bdev_io	bio;		/* first: io.c frees it with spdk_bdev_free_io */
	uintptr_t		thread;		/* submitting thread; completed there */
	int			leg;
	int			kind;		/* K_SB, K_WRITE (data write), K_READ */
	uint64_t		off;
	uint64_t		region;		/* data IO */
	uint64_t		gen;		/* K_SB: generation of the copy */
	int			sbidx;		/* K_SB: index in g_sb, else -1 */
	struct host		*host;		/* data IO: the host IO it belongs to */
	spdk_bdev_io_completion_cb cb;
	void			*cb_arg;
	int			sct, sc;
	TAILQ_ENTRY(fio)	link;
};
static TAILQ_HEAD(, fio) g_fios = TAILQ_HEAD_INITIALIZER(g_fios);

/* Every superblock copy sent to a leg. */
struct sbrec {
	int		leg;
	uint64_t	off;
	struct dnv_sb	sb;
	uint8_t		durable_healthy;	/* healthy set of the durable superblock when sent */
	uint64_t	durable_gen;		/* durable generation when sent */
	bool		tomb;			/* a removed leg's own copy (9.5) */
	int		result;			/* 0 pending, 1 written, -1 failed */
};
static struct sbrec g_sb[MAX_SB];
static int g_nsb;

/* A host IO (one region, one block). */
struct host {
	struct spdk_bdev_io	*bio;
	uintptr_t		thread;
	int			type;
	uint64_t		region;
	uint8_t			leg_sent;	/* legs it was sent to */
	uint8_t			leg_ok;		/* legs whose leg IO for it succeeded */
	int			status;		/* 0 pending, 1 success, -1 failed */
	int			ncompl;
	uint64_t		seq;		/* event order of its completion */
	uint64_t		durable_at_ack;
	struct iovec		iov;
	char			buf[4096];
};
static struct host *g_hosts[MAX_HOSTS];
static int g_nhosts;

/* A callback record: owner callbacks, drains, superblock requests. */
struct cbrec {
	int		ran;
	int		rc;
	uint64_t	seq;
	uint32_t	bucket;		/* drained_cb: the bucket */
	struct host	*watch[4];	/* epoch_cb: writes that read the old leg set */
	int		nwatch;
};

static struct dnv_mirror g_m;
static struct spdk_io_channel *g_ch[NTHREADS];	/* mirror channels of T_CH1 and T_CH2 */
static struct spdk_bdev g_mbdev = { .blocklen = 4096 };
static struct spdk_uuid g_uuid[NLEG], g_array_uuid, g_instance;
static uint64_t g_seq;		/* order of events (acks, callbacks) */
static uint8_t g_copied;	/* legs a simulated fill gave every region (check_ack) */
static int g_violations;	/* check_ack failures */

/* Owner code run inside the next data leg submit (of kind g_hook_kind). */
static void (*g_hook)(void);
static int g_hook_kind;

/* Calls into the stubs. */
static int g_nclose[NLEG];
static int g_nfill_failed, g_nsource_lost, g_nequalize, g_nfreeze, g_nlease_lost, g_nreset;

static int
leg_of_desc(struct spdk_bdev_desc *desc)
{
	int i;

	for (i = 0; i < NLEG; i++) {
		if (g_desc[i] == desc) {
			return i;
		}
	}
	return -1;
}

/*
 * The simulated thread running now. ut_multithread.c's poll_thread() sets
 * g_ut_thread_id to INVALID_THREAD while it polls, so code reached from a
 * poller or a message must be identified by spdk_get_thread().
 */
static uintptr_t
cur_tid(void)
{
	struct spdk_thread *t = spdk_get_thread();
	uint32_t i;

	for (i = 0; i < g_ut_num_threads; i++) {
		if (g_ut_threads[i].thread == t) {
			return i;
		}
	}
	return INVALID_THREAD;
}

/* Run code as another simulated thread and come back, also from inside a
 * poller or a message of the current thread. */
struct thread_save {
	struct spdk_thread	*thread;
	uint64_t		id;
};

static struct thread_save
thread_switch(uintptr_t tid)
{
	struct thread_save sv = { .thread = spdk_get_thread(), .id = g_ut_thread_id };

	set_thread(tid);
	return sv;
}

static void
thread_restore(struct thread_save sv)
{
	g_ut_thread_id = sv.id;
	spdk_set_thread(sv.thread);
}

static struct host *
host_by_iovs(const struct iovec *iov)
{
	int i;

	for (i = 0; i < g_nhosts; i++) {
		if (&g_hosts[i]->iov == iov) {
			return g_hosts[i];
		}
	}
	return NULL;
}

static struct host *
host_by_bio(const struct spdk_bdev_io *b)
{
	int i;

	for (i = 0; i < g_nhosts; i++) {
		if (g_hosts[i]->bio == b) {
			return g_hosts[i];
		}
	}
	return NULL;
}

static int fake_ch_create(void *dev, void *buf) { return 0; }
static void fake_ch_destroy(void *dev, void *buf) { }

/* Record and check one superblock copy as it is sent. */
static int
sb_record(int leg, uint64_t off, const void *buf)
{
	struct sbrec *r;
	struct fio *f;

	SPDK_CU_ASSERT_FATAL(g_nsb < MAX_SB);
	r = &g_sb[g_nsb];
	memset(r, 0, sizeof(*r));
	r->leg = leg;
	r->off = off;
	CU_ASSERT(buf != NULL);
	if (buf != NULL) {
		CU_ASSERT(dnv_sb_decode(buf, &r->sb) == 0);
	}
	r->durable_healthy = dnv_sb_healthy_mask(&g_m.sbw.durable);
	r->durable_gen = __atomic_load_n(&g_m.durable_gen, __ATOMIC_ACQUIRE);
	/* DESIGN 6.1, 6.2 step 3: written by the owner, through its own channel. */
	CU_ASSERT(cur_tid() == T_OWNER);
	/* DESIGN 3.2: generation g goes to slot g mod 2. */
	CU_ASSERT(off == dnv_sb_slot_of_gen(r->sb.generation));
	CU_ASSERT(spdk_uuid_compare(&r->sb.leg_uuid, &g_uuid[leg]) == 0);
	CU_ASSERT(spdk_uuid_compare(&r->sb.array_uuid, &g_array_uuid) == 0);
	CU_ASSERT(spdk_uuid_compare(&r->sb.instance, &g_instance) == 0);
	CU_ASSERT(r->sb.term == TERM);
	/* DESIGN 6.2 step 2: never an older generation than the durable one. */
	CU_ASSERT(r->sb.generation >= r->durable_gen);
	/* DESIGN 11.3: nothing is written while writes are forbidden. */
	CU_ASSERT(!dnv_writes_forbidden(&g_m));
	/*
	 * DESIGN 14 rule 6: one superblock write at a time: every copy in
	 * flight is of the same generation, and never two copies in flight to
	 * one leg. A removed leg's own copy (DESIGN_ISSUES.md 11) is a one-shot
	 * write to a leg that no generation targets any more, so it may overlap
	 * the next generation (it never shares a leg with it).
	 */
	r->tomb = r->sb.members[leg].state == DNV_SB_MEMBER_REMOVED;
	TAILQ_FOREACH(f, &g_fios, link) {
		if (f->kind != K_SB) {
			continue;
		}
		CU_ASSERT(f->leg != leg);
		if (!r->tomb && !g_sb[f->sbidx].tomb) {
			CU_ASSERT(f->gen == r->sb.generation);
		}
	}
	return g_nsb++;
}

static int
fake_submit(struct spdk_bdev_desc *desc, bool is_write, struct iovec *iov, uint64_t off,
	    spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	int leg = leg_of_desc(desc);
	int kind = off < DATA_OFFSET ? K_SB : (is_write ? K_WRITE : K_READ);
	struct fio *f;

	SPDK_CU_ASSERT_FATAL(leg >= 0);
	if (g_hook != NULL && kind != K_SB && (g_hook_kind == K_ANY || g_hook_kind == kind)) {
		/* The owner runs now: after the IO read the leg-set word and
		 * passed the barrier, before its leg IO is sent. */
		void (*hook)(void) = g_hook;
		struct thread_save sv;

		g_hook = NULL;
		sv = thread_switch(T_OWNER);
		hook();
		thread_restore(sv);
	}
	f = calloc(1, sizeof(*f));
	SPDK_CU_ASSERT_FATAL(f != NULL);
	f->thread = cur_tid();
	CU_ASSERT(f->thread != INVALID_THREAD);
	f->leg = leg;
	f->kind = kind;
	f->off = off;
	f->cb = cb;
	f->cb_arg = cb_arg;
	f->sbidx = -1;
	if (kind == K_SB) {
		/* Only superblock writes reach the superblock area here (lease
		 * probes and start reads are core.c's). */
		CU_ASSERT(is_write);
		f->sbidx = sb_record(leg, off, iov != NULL ? iov->iov_base : NULL);
		f->gen = g_sb[f->sbidx].sb.generation;
	} else {
		f->region = (off - DATA_OFFSET) / REGION_BLOCKS;
		f->host = iov != NULL ? host_by_iovs(iov) : NULL;
		CU_ASSERT(f->host != NULL);
		if (f->host != NULL) {
			f->host->leg_sent |= BIT(leg);
		}
	}
	TAILQ_INSERT_TAIL(&g_fios, f, link);
	return 0;
}

/* ---------------- SPDK bdev mocks ---------------- */

struct spdk_io_channel *
spdk_bdev_get_io_channel(struct spdk_bdev_desc *desc)
{
	int l = leg_of_desc(desc);

	SPDK_CU_ASSERT_FATAL(l >= 0);
	return spdk_get_io_channel(&g_leg[l].devtag);
}

struct spdk_bdev *
spdk_bdev_desc_get_bdev(struct spdk_bdev_desc *desc)
{
	int l = leg_of_desc(desc);

	SPDK_CU_ASSERT_FATAL(l >= 0);
	return &g_leg[l].bdev;
}

bool
spdk_bdev_io_type_supported(struct spdk_bdev *bdev, enum spdk_bdev_io_type t)
{
	return true;
}

const char *
spdk_bdev_get_name(const struct spdk_bdev *bdev)
{
	return "fakeleg";
}

int
spdk_bdev_readv_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, struct iovec *iov,
		       int iovcnt, uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb, void *arg)
{
	return fake_submit(desc, false, iov, off, cb, arg);
}

int
spdk_bdev_writev_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, struct iovec *iov,
			int iovcnt, uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb, void *arg)
{
	return fake_submit(desc, true, iov, off, cb, arg);
}

int
spdk_bdev_write_zeroes_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch,
			      uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb, void *arg)
{
	CU_FAIL("Write Zeroes is not used by this test");
	return -EINVAL;
}

int
spdk_bdev_unmap_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch,
		       uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb, void *arg)
{
	CU_FAIL("Unmap is not used by this test");
	return -EINVAL;
}

void
spdk_bdev_free_io(struct spdk_bdev_io *b)
{
	free(b);	/* &fio.bio is the start of the fio */
}

void
spdk_bdev_io_get_nvme_status(const struct spdk_bdev_io *b, uint32_t *cdw0, int *sct, int *sc)
{
	const struct fio *f = (const struct fio *)b;

	*cdw0 = 0;
	*sct = f->sct;
	*sc = f->sc;
}

int
spdk_bdev_queue_io_wait(struct spdk_bdev *bdev, struct spdk_io_channel *ch,
			struct spdk_bdev_io_wait_entry *e)
{
	CU_FAIL("no leg submit returns -ENOMEM in this test");
	return -EINVAL;
}

int
spdk_bdev_reset(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch,
		spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	/* The deadline poller is off in this test (deadline_ticks = 0). */
	g_nreset++;
	CU_FAIL("no leg reset expected");
	return -ENOTSUP;
}

void
spdk_bdev_io_get_buf(struct spdk_bdev_io *b, spdk_bdev_io_get_buf_cb cb, uint64_t len)
{
	CU_FAIL("host reads carry their buffer in this test");
	cb(NULL, b, false);
}

/* Invariants of an acknowledged write (see the file comment). */
static void
check_ack(struct host *h)
{
	struct dnv_mirror *m = &g_m;
	uint8_t durable_healthy = dnv_sb_healthy_mask(&m->sbw.durable);
	int s;

	for (s = 0; s < NLEG; s++) {
		struct dnv_mirror_leg *leg = &m->legs[s];
		struct dnv_bitmap *todo = __atomic_load_n(&leg->todo, __ATOMIC_ACQUIRE);
		uint8_t bit = BIT(s);

		if ((h->leg_ok & bit) || (g_copied & bit)) {
			continue;
		}
		/* DESIGN 5.2: acknowledged only when every healthy leg has it, or
		 * a superblock that no longer calls the missing leg healthy is
		 * durable. */
		if (durable_healthy & bit) {
			fprintf(stderr, "write to region %" PRIu64 " acknowledged without leg %d, which the "
				"durable superblock (gen %" PRIu64 ") calls healthy\n", h->region, s,
				m->sbw.durable.generation);
			CU_FAIL("write acknowledged without a leg the durable superblock calls healthy");
			g_violations++;
		}
		/* DESIGN 5.2 step 4, 14 rule 3: a leg out with a missed map has R. */
		if ((leg->state == DNV_LEG_FAILING || leg->state == DNV_LEG_OUT) && todo != NULL &&
		    leg->todo_known && !dnv_bitmap_test(todo, h->region)) {
			fprintf(stderr, "write to region %" PRIu64 " acknowledged; leg %d is out and its "
				"missed map lacks the region\n", h->region, s);
			CU_FAIL("write acknowledged; an out leg's missed map lacks its region");
			g_violations++;
		}
	}
}

void
spdk_bdev_io_complete(struct spdk_bdev_io *b, enum spdk_bdev_io_status st)
{
	struct host *h = host_by_bio(b);

	SPDK_CU_ASSERT_FATAL(h != NULL);
	CU_ASSERT(st != SPDK_BDEV_IO_STATUS_NOMEM);
	CU_ASSERT(h->ncompl == 0);
	/* Completed on the thread that submitted it. */
	CU_ASSERT(cur_tid() == h->thread);
	h->ncompl++;
	h->status = st == SPDK_BDEV_IO_STATUS_SUCCESS ? 1 : -1;
	h->seq = ++g_seq;
	h->durable_at_ack = __atomic_load_n(&g_m.durable_gen, __ATOMIC_ACQUIRE);
	if (h->status == 1 && h->type == SPDK_BDEV_IO_TYPE_WRITE) {
		check_ack(h);
	}
}

/* ---------------- stubs of core.c and fill.c ---------------- */

void
dnv_owner_send(struct dnv_mirror *m, spdk_msg_fn fn, void *arg)
{
	spdk_thread_send_msg(m->owner_thread, fn, arg);
}

uint64_t
dnv_ms_to_ticks(uint64_t ms)
{
	return ms * spdk_get_ticks_hz() / 1000u;
}

const char *
dnv_fail_reason_str(enum dnv_fail_reason r)
{
	return "reason";
}

int
dnv_lowest_healthy(struct dnv_mirror *m)
{
	uint8_t h = DNV_LS_HEALTHY(__atomic_load_n(&m->legset, __ATOMIC_ACQUIRE));
	int s;

	for (s = 0; s < NLEG; s++) {
		if (h & BIT(s)) {
			return s;
		}
	}
	return -1;
}

void
dnv_leg_close(struct dnv_mirror *m, uint8_t slot)
{
	struct dnv_mirror_leg *leg = &m->legs[slot];
	int t;

	CU_ASSERT(spdk_get_thread() == m->owner_thread);
	/* Header: only after every channel put its channel of the leg. */
	CU_ASSERT(__atomic_load_n(&leg->ch_detaching, __ATOMIC_ACQUIRE));
	CU_ASSERT(((struct dnv_mirror_channel *)spdk_io_channel_get_ctx(m->owner_io_ch))->legs[slot].ch ==
		  NULL);
	for (t = T_CH1; t < NTHREADS; t++) {
		if (g_ch[t] != NULL) {
			CU_ASSERT(((struct dnv_mirror_channel *)spdk_io_channel_get_ctx(g_ch[t]))->legs[slot].ch ==
				  NULL);
		}
	}
	g_nclose[slot]++;
	leg->desc = NULL;
	leg->bdev = NULL;
	free(leg->bdev_name);
	leg->bdev_name = NULL;
	free(leg->sb_buf);
	leg->sb_buf = NULL;
}

/* fill.c: a filling leg became unreachable; it goes back to out. */
void
dnv_fill_leg_failed(struct dnv_mirror *m, uint8_t slot)
{
	uint64_t w = __atomic_load_n(&m->legset, __ATOMIC_ACQUIRE);

	g_nfill_failed++;
	m->legs[slot].promoting = false;
	m->legs[slot].state = DNV_LEG_OUT;
	dnv_owner_publish_legset(m, DNV_LS_HEALTHY(w), (uint8_t)(DNV_LS_FILLING(w) & ~BIT(slot)));
}

void
dnv_resync_source_lost(struct dnv_mirror *m, uint8_t slot)
{
	g_nsource_lost++;
}

void
dnv_equalize_request(struct dnv_mirror *m, uint64_t region)
{
	g_nequalize++;
}

/* Not called by io.c or owner.c; defined so that a change that starts
 * calling them still links (they only record the call). */
void
dnv_mirror_freeze_owner(struct dnv_mirror *m, const char *why)
{
	g_nfreeze++;
	__atomic_store_n(&m->run_state, DNV_RUN_FROZEN, __ATOMIC_SEQ_CST);
}

void
dnv_lease_lose(struct dnv_mirror *m, const char *why)
{
	g_nlease_lost++;
}

/* ------------------------------------------------------------------ */
/* Test helpers                                                        */
/* ------------------------------------------------------------------ */

static struct dnv_mirror_channel *
chan(int t)
{
	return spdk_io_channel_get_ctx(t == T_OWNER ? g_m.owner_io_ch : g_ch[t]);
}

static uint8_t
ls_healthy(void)
{
	return DNV_LS_HEALTHY(__atomic_load_n(&g_m.legset, __ATOMIC_ACQUIRE));
}

static uint8_t
ls_filling(void)
{
	return DNV_LS_FILLING(__atomic_load_n(&g_m.legset, __ATOMIC_ACQUIRE));
}

static uint64_t
ls_gen(void)
{
	return DNV_LS_GEN(__atomic_load_n(&g_m.legset, __ATOMIC_ACQUIRE));
}

static uint8_t
durable_healthy(void)
{
	return dnv_sb_healthy_mask(&g_m.sbw.durable);
}

/* Lets pollers run: each round advances the clock past the owner poller's
 * period (DNV_OWNER_POLL_US) and the park poller's. */
static void
settle(void)
{
	int i;

	for (i = 0; i < 20; i++) {
		spdk_delay_us(250);
		poll_threads();
	}
}

static struct fio *
fio_find(int leg, int kind, int64_t region)
{
	struct fio *f;

	TAILQ_FOREACH(f, &g_fios, link) {
		if ((leg < 0 || f->leg == leg) && (kind == K_ANY || f->kind == kind) &&
		    (region < 0 || (f->kind != K_SB && (int64_t)f->region == region))) {
			return f;
		}
	}
	return NULL;
}

static int
fio_count(int leg, int kind, int64_t region)
{
	struct fio *f;
	int n = 0;

	TAILQ_FOREACH(f, &g_fios, link) {
		if ((leg < 0 || f->leg == leg) && (kind == K_ANY || f->kind == kind) &&
		    (region < 0 || (f->kind != K_SB && (int64_t)f->region == region))) {
			n++;
		}
	}
	return n;
}

/* Legs with a pending data IO of kind for region. */
static uint8_t
fio_legs(int kind, int64_t region)
{
	struct fio *f;
	uint8_t mask = 0;

	TAILQ_FOREACH(f, &g_fios, link) {
		if (f->kind == kind && (int64_t)f->region == region) {
			mask |= BIT(f->leg);
		}
	}
	return mask;
}

/* Legs with a pending superblock write of generation gen. */
static uint8_t
sb_pending_legs(uint64_t gen)
{
	struct fio *f;
	uint8_t mask = 0;

	TAILQ_FOREACH(f, &g_fios, link) {
		if (f->kind == K_SB && f->gen == gen) {
			mask |= BIT(f->leg);
		}
	}
	return mask;
}

static int
host_pending_fios(const struct host *h)
{
	struct fio *f;
	int n = 0;

	TAILQ_FOREACH(f, &g_fios, link) {
		if (f->host == h) {
			n++;
		}
	}
	return n;
}

/* The last superblock copy of generation gen sent to leg, or NULL. */
static const struct sbrec *
sb_find(int leg, uint64_t gen)
{
	int i;

	for (i = g_nsb - 1; i >= 0; i--) {
		if (g_sb[i].leg == leg && g_sb[i].sb.generation == gen) {
			return &g_sb[i];
		}
	}
	return NULL;
}

static void
fio_complete(struct fio *f, bool ok)
{
	struct thread_save sv;

	TAILQ_REMOVE(&g_fios, f, link);
	if (!ok) {
		/* Internal Device Error, what most failures read as (DESIGN 5.10). */
		f->sct = 0;
		f->sc = 6;
	}
	if (f->host != NULL && ok) {
		f->host->leg_ok |= BIT(f->leg);
	}
	if (f->sbidx >= 0) {
		g_sb[f->sbidx].result = ok ? 1 : -1;
	}
	/* A bdev completes an IO on the thread that submitted it. io.c frees
	 * the fio (spdk_bdev_free_io) inside the callback. */
	sv = thread_switch(f->thread);
	f->cb(&f->bio, ok, f->cb_arg);
	thread_restore(sv);
}

/* Complete the leg IO of host IO h on leg. */
static void
complete_w(struct host *h, int leg, bool ok)
{
	struct fio *f;

	TAILQ_FOREACH(f, &g_fios, link) {
		if (f->host == h && f->leg == leg) {
			break;
		}
	}
	CU_ASSERT(f != NULL);
	if (f != NULL) {
		fio_complete(f, ok);
	}
}

/* Complete the oldest data IO of kind for region (any leg if leg < 0). */
static void
complete_data(int leg, int kind, int64_t region, bool ok)
{
	struct fio *f = fio_find(leg, kind, region);

	CU_ASSERT(f != NULL);
	if (f != NULL) {
		fio_complete(f, ok);
	}
}

/* Complete the superblock write of generation gen (any if gen < 0) on leg. */
static void
complete_sb(int leg, int64_t gen, bool ok)
{
	struct fio *f;

	TAILQ_FOREACH(f, &g_fios, link) {
		if (f->kind == K_SB && f->leg == leg && (gen < 0 || (int64_t)f->gen == gen)) {
			break;
		}
	}
	CU_ASSERT(f != NULL);
	if (f != NULL) {
		fio_complete(f, ok);
	}
}

static struct host *
host_new(uintptr_t thread, int type, uint64_t region)
{
	struct host *h = calloc(1, sizeof(*h));
	struct spdk_bdev_io *b = calloc(1, sizeof(*b) + (size_t)dnv_io_get_ctx_size());

	SPDK_CU_ASSERT_FATAL(h != NULL && b != NULL);
	SPDK_CU_ASSERT_FATAL(g_nhosts < MAX_HOSTS);
	h->bio = b;
	h->thread = thread;
	h->type = type;
	h->region = region;
	h->iov.iov_base = h->buf;
	h->iov.iov_len = sizeof(h->buf);
	b->type = type;
	b->bdev = &g_mbdev;
	b->u.bdev.offset_blocks = region * REGION_BLOCKS + 3;	/* inside the region */
	b->u.bdev.num_blocks = 1;
	b->u.bdev.iovs = &h->iov;
	b->u.bdev.iovcnt = 1;
	g_hosts[g_nhosts++] = h;
	return h;
}

static struct host *
submit_io(uintptr_t thread, int type, uint64_t region)
{
	struct host *h = host_new(thread, type, region);

	set_thread(thread);
	dnv_io_submit_request(g_ch[thread], h->bio);
	return h;
}

static struct host *
submit_write(uintptr_t thread, uint64_t region)
{
	return submit_io(thread, SPDK_BDEV_IO_TYPE_WRITE, region);
}

static struct host *
submit_read(uintptr_t thread, uint64_t region)
{
	return submit_io(thread, SPDK_BDEV_IO_TYPE_READ, region);
}

/* Owner callback: a barrier drained (dnv_barrier_wait_drained). */
static void
drained_cb(struct dnv_mirror *m, void *arg)
{
	struct cbrec *r = arg;
	uint32_t b = r->bucket;
	bool eq = __atomic_load_n(&m->buckets[b].barrier, __ATOMIC_SEQ_CST) == DNV_BARRIER_EQUALIZE;
	struct fio *f;

	CU_ASSERT(spdk_get_thread() == m->owner_thread);
	/* DESIGN 14 rule 1: when the barrier holder goes on, no write (and
	 * under an equalize barrier no read) of its bucket is in flight: every
	 * one either parked or was waited for. */
	TAILQ_FOREACH(f, &g_fios, link) {
		if (f->kind == K_WRITE || (eq && f->kind == K_READ)) {
			CU_ASSERT(dnv_bucket_of(NBUCKETS, f->region) != b);
		}
	}
	CU_ASSERT(__atomic_load_n(&m->buckets[b].writes, __ATOMIC_SEQ_CST) == 0);
	if (eq) {
		CU_ASSERT(__atomic_load_n(&m->buckets[b].reads, __ATOMIC_SEQ_CST) == 0);
	}
	r->ran++;
	r->seq = ++g_seq;
}

/* Owner callback: an epoch drain finished (dnv_epoch_flip_and_drain). */
static void
epoch_cb(struct dnv_mirror *m, void *arg)
{
	struct cbrec *r = arg;
	int i;

	CU_ASSERT(spdk_get_thread() == m->owner_thread);
	/* DESIGN 14 rule 2, 9.2 step 2: every write that read the old leg set
	 * has ended (no leg IO of it is left). */
	for (i = 0; i < r->nwatch; i++) {
		CU_ASSERT(host_pending_fios(r->watch[i]) == 0);
	}
	r->ran++;
	r->seq = ++g_seq;
}

static void
attach_cb(struct dnv_mirror *m, uint8_t slot, void *arg)
{
	struct cbrec *r = arg;

	r->ran++;
}

static void
check_counts_zero(void)
{
	uint32_t b;

	for (b = 0; b < NBUCKETS; b++) {
		CU_ASSERT(g_m.buckets[b].writes == 0);
		CU_ASSERT(g_m.buckets[b].reads == 0);
	}
	CU_ASSERT(g_m.epoch_count[0] == 0 && g_m.epoch_count[1] == 0);
}

/*
 * Per generation (the removed leg's own "removed" copy is not a generation
 * of its own, DESIGN 9.5): the same superblock on every leg it went to
 * (3.2), sent to every leg it names healthy (6.3), and sharing a leg with
 * the healthy set of the durable superblock it followed (anchor rule 6.4).
 */
static void
check_sb_log(void)
{
	int i, j;

	for (i = 0; i < g_nsb; i++) {
		const struct sbrec *r = &g_sb[i];
		uint8_t targets = 0, named;
		bool seen = false;

		if (r->tomb) {
			continue;
		}
		for (j = 0; j < i; j++) {
			if (g_sb[j].sb.generation == r->sb.generation && !g_sb[j].tomb) {
				seen = true;
			}
		}
		if (seen) {
			continue;
		}
		for (j = i; j < g_nsb; j++) {
			if (g_sb[j].sb.generation != r->sb.generation) {
				continue;
			}
			CU_ASSERT(dnv_sb_same(&r->sb, &g_sb[j].sb));
			if (!g_sb[j].tomb) {
				targets |= BIT(g_sb[j].leg);
			}
		}
		named = dnv_sb_healthy_mask(&r->sb);
		CU_ASSERT((named & (uint8_t)~targets) == 0);
		CU_ASSERT((targets & r->durable_healthy) != 0);
		CU_ASSERT((named & r->durable_healthy) != 0);
	}
}

static void
leg_install_fields(int s)
{
	struct dnv_mirror_leg *leg = &g_m.legs[s];
	char name[32];

	snprintf(name, sizeof(name), "leg%d", s);
	leg->slot = (uint8_t)s;
	leg->uuid = g_uuid[s];
	leg->bdev = &g_leg[s].bdev;
	leg->bdev_name = strdup(name);
	leg->sb_buf = calloc(1, 2 * DNV_MIRROR_SB_SIZE);
	SPDK_CU_ASSERT_FATAL(leg->bdev_name != NULL && leg->sb_buf != NULL);
	__atomic_store_n(&leg->ch_detaching, false, __ATOMIC_RELEASE);
	__atomic_store_n(&leg->desc, g_desc[s], __ATOMIC_RELEASE);
}

/*
 * A running mirror as core.c leaves it after a start (DESIGN 7.2): legs of
 * `healthy` healthy, legs of `out` out members with a known (empty) missed
 * map, the start superblock of generation gen durable on them.
 */
static void
mirror_setup(uint8_t healthy, uint8_t out, uint64_t gen)
{
	struct dnv_mirror *m = &g_m;
	struct dnv_sb sb;
	int s, t;

	CU_ASSERT(TAILQ_EMPTY(&g_fios));
	memset(m, 0, sizeof(*m));
	g_nsb = 0;
	g_nhosts = 0;
	g_copied = 0;
	g_hook = NULL;
	memset(g_nclose, 0, sizeof(g_nclose));
	g_nfill_failed = g_nsource_lost = g_nequalize = g_nfreeze = g_nlease_lost = g_nreset = 0;

	m->name = "cm0";
	m->uuid = g_array_uuid;
	m->block_size = DNV_MIRROR_BLOCK_SIZE;
	m->region_blocks = REGION_BLOCKS;
	m->region_count = REGION_COUNT;
	m->data_blocks = REGION_BLOCKS * REGION_COUNT;
	m->data_offset_blocks = DATA_OFFSET;
	m->map_area_bytes = dnv_map_area_blocks(REGION_COUNT) * DNV_MIRROR_BLOCK_SIZE;
	m->nbuckets = NBUCKETS;
	m->buckets = calloc(NBUCKETS, sizeof(struct dnv_bucket));
	m->unverified = dnv_bitmap_alloc(REGION_COUNT);
	m->failmark = dnv_bitmap_alloc(REGION_COUNT);
	SPDK_CU_ASSERT_FATAL(m->buckets != NULL && m->unverified != NULL && m->failmark != NULL);
	m->term = TERM;
	m->instance = g_instance;
	m->run_state = DNV_RUN_RUNNING;
	m->deadline_ms = DNV_DEFAULT_DEADLINE_MS;
	m->deadline_ticks = 0;		/* the channels' deadline poller is off */
	m->lease_ms = DNV_DEFAULT_LEASE_MS;
	m->resync_source = -1;
	m->owner_thread = g_ut_threads[T_OWNER].thread;

	memset(&sb, 0, sizeof(sb));
	sb.major = DNV_MIRROR_MAJOR;
	sb.minor = DNV_MIRROR_MINOR;
	sb.array_uuid = g_array_uuid;
	sb.term = TERM;
	sb.instance = g_instance;
	sb.generation = gen;
	sb.block_size = m->block_size;
	sb.region_blocks = m->region_blocks;
	sb.data_offset_blocks = m->data_offset_blocks;
	sb.data_blocks = m->data_blocks;
	sb.map_area_bytes = m->map_area_bytes;
	sb.resync_source = DNV_MIRROR_NO_SOURCE;
	for (s = 0; s < NLEG; s++) {
		if (healthy & BIT(s)) {
			leg_install_fields(s);
			m->legs[s].state = DNV_LEG_HEALTHY;
			sb.members[s].uuid = g_uuid[s];
			sb.members[s].state = DNV_SB_MEMBER_HEALTHY;
		} else if (out & BIT(s)) {
			leg_install_fields(s);
			m->legs[s].state = DNV_LEG_OUT;
			m->legs[s].todo = dnv_bitmap_alloc(REGION_COUNT);
			m->legs[s].todo_known = true;
			sb.members[s].uuid = g_uuid[s];
			sb.members[s].state = DNV_SB_MEMBER_OUT;
		}
	}

	set_thread(T_OWNER);
	spdk_io_device_register(m, dnv_ch_create, dnv_ch_destroy, sizeof(struct dnv_mirror_channel),
				"cm0");
	m->owner_io_ch = spdk_get_io_channel(m);
	SPDK_CU_ASSERT_FATAL(m->owner_io_ch != NULL);
	m->owner_ch = spdk_io_channel_get_ctx(m->owner_io_ch);
	CU_ASSERT(dnv_owner_init(m) == 0);
	__atomic_store_n(&m->legset, DNV_LS_MAKE(healthy, 0, gen), __ATOMIC_RELEASE);
	dnv_sbw_init(m, &sb);
	for (t = T_CH1; t < NTHREADS; t++) {
		set_thread(t);
		g_ch[t] = spdk_get_io_channel(m);
		SPDK_CU_ASSERT_FATAL(g_ch[t] != NULL);
	}
	poll_threads();
	CU_ASSERT(m->durable_gen == gen && m->sbw.last_gen == gen);
}

/* Complete whatever the test left in flight (successfully). */
static void
drain_ios(void)
{
	struct fio *f;
	int round;

	for (round = 0; round < 50; round++) {
		settle();
		if (TAILQ_EMPTY(&g_fios)) {
			return;
		}
		while ((f = TAILQ_FIRST(&g_fios)) != NULL) {
			fio_complete(f, true);
		}
	}
	CU_FAIL("leg IO keeps coming");
}

static void
mirror_teardown(void)
{
	struct dnv_mirror *m = &g_m;
	bool pending = false;
	int i, s, t;

	g_hook = NULL;
	drain_ios();
	for (i = 0; i < g_nhosts; i++) {
		pending |= g_hosts[i]->ncompl == 0;
	}
	if (pending) {
		CU_FAIL("host IO still pending at the end of the test");
		/* Freeze-like cleanup (DESIGN 11.3) so that the channels can go. */
		__atomic_store_n(&m->run_state, DNV_RUN_FROZEN, __ATOMIC_SEQ_CST);
		set_thread(T_OWNER);
		dnv_sbw_cancel_all(m);
		dnv_ch_fail_parked(m, NULL, NULL);
		drain_ios();
	}
	settle();
	check_counts_zero();
	check_sb_log();
	CU_ASSERT(m->pieces_inflight == 0);
	CU_ASSERT(g_nreset == 0);

	set_thread(T_OWNER);
	dnv_owner_fini(m);
	poll_threads();
	for (t = T_CH1; t < NTHREADS; t++) {
		set_thread(t);
		spdk_put_io_channel(g_ch[t]);
		g_ch[t] = NULL;
	}
	set_thread(T_OWNER);
	spdk_put_io_channel(m->owner_io_ch);
	m->owner_io_ch = NULL;
	m->owner_ch = NULL;
	poll_threads();
	spdk_io_device_unregister(m, NULL);
	poll_threads();

	for (s = 0; s < NLEG; s++) {
		dnv_bitmap_free(m->legs[s].todo);
		free(m->legs[s].sb_buf);
		free(m->legs[s].bdev_name);
	}
	free(m->buckets);
	dnv_bitmap_free(m->unverified);
	dnv_bitmap_free(m->failmark);
	dnv_bitmap_free(m->data_bitmap);
	for (i = 0; i < g_nhosts; i++) {
		free(g_hosts[i]->bio);
		free(g_hosts[i]);
	}
	g_nhosts = 0;
	CU_ASSERT(TAILQ_EMPTY(&g_fios));
}

/* fill.c, DESIGN 9.4 and 9.2 steps 1-2, for an empty leg: install it in
 * slot, give every channel a channel of it, publish the filling bit, drain
 * the epoch. The copy itself is not simulated: the leg is then taken to
 * hold every region (g_copied). */
static void
start_new_leg(uint8_t slot)
{
	struct dnv_mirror_leg *leg = &g_m.legs[slot];
	struct cbrec a = {0}, e = {0};
	struct dnv_bitmap *todo = dnv_bitmap_alloc(REGION_COUNT);
	int t;

	SPDK_CU_ASSERT_FATAL(todo != NULL);
	set_thread(T_OWNER);
	CU_ASSERT(leg->state == DNV_LEG_EMPTY);
	leg_install_fields(slot);
	leg->in_sb = false;
	leg->fill_mode = DNV_FILL_COPY;
	leg->todo_known = false;
	__atomic_store_n(&leg->todo, todo, __ATOMIC_RELEASE);
	leg->state = DNV_LEG_FILLING;
	dnv_ch_attach_leg(&g_m, slot, attach_cb, &a);
	poll_threads();
	CU_ASSERT(a.ran == 1);
	for (t = T_OWNER; t < NTHREADS; t++) {
		CU_ASSERT(chan(t)->legs[slot].ch != NULL);
	}
	set_thread(T_OWNER);
	dnv_owner_publish_legset(&g_m, ls_healthy(), (uint8_t)(ls_filling() | BIT(slot)));
	dnv_epoch_flip_and_drain(&g_m, epoch_cb, &e);
	settle();
	CU_ASSERT(e.ran == 1);
	g_copied |= BIT(slot);
}

struct promo {
	struct cbrec	rec;
	uint8_t		slot;
};

/* The add superblock's callback, doing what fill.c does with it. */
static void
promo_cb(struct dnv_mirror *m, int rc, void *arg)
{
	struct promo *p = arg;
	struct dnv_mirror_leg *leg = &m->legs[p->slot];
	uint8_t bit = BIT(p->slot);
	uint64_t w = __atomic_load_n(&m->legset, __ATOMIC_ACQUIRE);
	struct dnv_bitmap *todo;

	CU_ASSERT(spdk_get_thread() == m->owner_thread);
	p->rec.ran++;
	p->rec.rc = rc;
	p->rec.seq = ++g_seq;
	if (rc == 0) {
		/* fill_promote_success (9.3 promotion step 4): only once the add
		 * superblock naming the leg healthy is durable. */
		CU_ASSERT(durable_healthy() & bit);
		CU_ASSERT(!leg->promoting);
		todo = leg->todo;
		__atomic_store_n(&leg->todo, NULL, __ATOMIC_RELEASE);
		leg->state = DNV_LEG_HEALTHY;
		dnv_owner_publish_legset(m, (uint8_t)(DNV_LS_HEALTHY(w) | bit),
					 (uint8_t)(DNV_LS_FILLING(w) & ~bit));
		dnv_bitmap_free(todo);
		leg->todo_known = false;
		leg->fill_mode = DNV_FILL_NONE;
	} else {
		/* fill_promote_failed: the leg goes back to out. */
		CU_ASSERT(!(durable_healthy() & bit));
		leg->promoting = false;
		if (leg->state == DNV_LEG_FILLING) {
			dnv_owner_publish_legset(m, DNV_LS_HEALTHY(w), (uint8_t)(DNV_LS_FILLING(w) & ~bit));
			leg->state = DNV_LEG_OUT;
		}
		leg->todo_known = true;
		leg->fill_mode = DNV_FILL_NONE;
	}
}

/* fill.c's promotion (DESIGN 9.3 "Promotion" steps 1 and 3): a copy barrier
 * on every bucket, drained, then the add superblock. */
static void
promote(struct promo *p, uint8_t slot)
{
	uint32_t b;

	memset(p, 0, sizeof(*p));
	p->slot = slot;
	set_thread(T_OWNER);
	for (b = 0; b < NBUCKETS; b++) {
		CU_ASSERT(dnv_barrier_try_raise(&g_m, b, DNV_BARRIER_COPY));
		CU_ASSERT(dnv_barrier_drained(&g_m, b));
	}
	g_m.legs[slot].promoting = true;
	dnv_sbw_request(&g_m, promo_cb, p);
}

static void
lower_all(void)
{
	uint32_t b;

	set_thread(T_OWNER);
	for (b = 0; b < NBUCKETS; b++) {
		dnv_barrier_lower(&g_m, b);
	}
}

/* ------------------------------------------------------------------ */
/* DESIGN 14 rule 1: the barrier handshake                             */
/* ------------------------------------------------------------------ */

static struct cbrec g_hook_rec;

static void
hook_raise_copy_bucket1(void)
{
	/* Inside the write's window: it counted itself and passed the
	 * barrier check; its leg IO has not left. The owner must see it. */
	CU_ASSERT(dnv_barrier_try_raise(&g_m, 1, DNV_BARRIER_COPY));
	CU_ASSERT(!dnv_barrier_drained(&g_m, 1));
	dnv_barrier_wait_drained(&g_m, 1, drained_cb, &g_hook_rec);
	CU_ASSERT(g_hook_rec.ran == 0);
}

static void
hook_raise_equalize_bucket1(void)
{
	CU_ASSERT(dnv_barrier_try_raise(&g_m, 1, DNV_BARRIER_EQUALIZE));
	CU_ASSERT(!dnv_barrier_drained(&g_m, 1));
	dnv_barrier_wait_drained(&g_m, 1, drained_cb, &g_hook_rec);
	CU_ASSERT(g_hook_rec.ran == 0);
}

static void
test_barrier_handshake(void)
{
	struct cbrec d1 = { .bucket = 1 }, d2 = { .bucket = 1 }, d3 = { .bucket = 1 };
	struct host *w1, *w2, *w3, *r1, *r2;

	mirror_setup(0x3, 0, START_GEN);

	/* Order 1: the write is counted first, the barrier comes second: the
	 * owner waits for it. */
	w1 = submit_write(T_CH1, 1);
	CU_ASSERT(fio_legs(K_WRITE, 1) == 0x3);
	CU_ASSERT(g_m.buckets[1].writes == 1);
	set_thread(T_OWNER);
	CU_ASSERT(dnv_barrier_try_raise(&g_m, 1, DNV_BARRIER_COPY));
	CU_ASSERT(!dnv_barrier_try_raise(&g_m, 1, DNV_BARRIER_EQUALIZE));	/* one holder */
	CU_ASSERT(!dnv_barrier_drained(&g_m, 1));
	dnv_barrier_wait_drained(&g_m, 1, drained_cb, &d1);
	settle();
	CU_ASSERT(d1.ran == 0);
	complete_w(w1, 0, true);
	settle();
	CU_ASSERT(d1.ran == 0 && w1->status == 0);
	complete_w(w1, 1, true);
	CU_ASSERT(w1->status == 1);
	settle();
	CU_ASSERT(d1.ran == 1 && d1.seq > w1->seq);

	/* Order 2: the barrier is up first, the write comes second: it parks,
	 * sends nothing and holds neither its bucket nor its epoch count. */
	w2 = submit_write(T_CH1, 5);		/* region 5: bucket 1 too */
	CU_ASSERT(fio_count(-1, K_ANY, 5) == 0);
	CU_ASSERT(g_m.buckets[1].writes == 0);
	CU_ASSERT(g_m.epoch_count[0] == 0 && g_m.epoch_count[1] == 0);
	CU_ASSERT(!TAILQ_EMPTY(&chan(T_CH1)->park_barrier));
	settle();
	CU_ASSERT(fio_count(-1, K_ANY, 5) == 0 && w2->status == 0);

	/* Lowered and raised again before the park poller retried it: it
	 * parks again; the new holder finds the bucket drained at once. */
	set_thread(T_OWNER);
	dnv_barrier_lower(&g_m, 1);
	CU_ASSERT(dnv_barrier_try_raise(&g_m, 1, DNV_BARRIER_EQUALIZE));
	dnv_barrier_wait_drained(&g_m, 1, drained_cb, &d2);
	CU_ASSERT(d2.ran == 1);
	/* A read parks under an equalize barrier too (DESIGN 5.3 step 2). */
	r1 = submit_read(T_CH1, 1);
	settle();
	CU_ASSERT(fio_count(-1, K_ANY, 5) == 0 && fio_count(-1, K_READ, 1) == 0);
	CU_ASSERT(w2->status == 0 && r1->status == 0);

	/* Lowered: both go. */
	set_thread(T_OWNER);
	dnv_barrier_lower(&g_m, 1);
	settle();
	CU_ASSERT(fio_legs(K_WRITE, 5) == 0x3);
	CU_ASSERT(fio_count(-1, K_READ, 1) == 1);
	complete_w(w2, 0, true);
	complete_w(w2, 1, true);
	CU_ASSERT(w2->status == 1);

	/* A copy barrier does not wait for reads (DESIGN 9.3, ARCHITECTURE.md
	 * "Buckets"); an equalize barrier does. */
	set_thread(T_OWNER);
	CU_ASSERT(dnv_barrier_try_raise(&g_m, 1, DNV_BARRIER_COPY));
	CU_ASSERT(dnv_barrier_drained(&g_m, 1));
	dnv_barrier_lower(&g_m, 1);
	CU_ASSERT(dnv_barrier_try_raise(&g_m, 1, DNV_BARRIER_EQUALIZE));
	CU_ASSERT(!dnv_barrier_drained(&g_m, 1));
	dnv_barrier_wait_drained(&g_m, 1, drained_cb, &d3);
	settle();
	CU_ASSERT(d3.ran == 0);
	complete_data(-1, K_READ, 1, true);
	CU_ASSERT(r1->status == 1);
	settle();
	CU_ASSERT(d3.ran == 1 && d3.seq > r1->seq);
	set_thread(T_OWNER);
	dnv_barrier_lower(&g_m, 1);

	/* The owner raises the barrier inside the write's window (counted, past
	 * the barrier check, leg IO not sent): the write goes on, the owner
	 * waits for it. */
	memset(&g_hook_rec, 0, sizeof(g_hook_rec));
	g_hook_rec.bucket = 1;
	g_hook = hook_raise_copy_bucket1;
	g_hook_kind = K_WRITE;
	w3 = submit_write(T_CH2, 1);
	CU_ASSERT(g_hook == NULL);
	CU_ASSERT(fio_legs(K_WRITE, 1) == 0x3);
	settle();
	CU_ASSERT(g_hook_rec.ran == 0);
	complete_w(w3, 0, true);
	complete_w(w3, 1, true);
	CU_ASSERT(w3->status == 1);
	settle();
	CU_ASSERT(g_hook_rec.ran == 1 && g_hook_rec.seq > w3->seq);
	set_thread(T_OWNER);
	dnv_barrier_lower(&g_m, 1);

	/* The same for a read and an equalize barrier. */
	memset(&g_hook_rec, 0, sizeof(g_hook_rec));
	g_hook_rec.bucket = 1;
	g_hook = hook_raise_equalize_bucket1;
	g_hook_kind = K_READ;
	r2 = submit_read(T_CH2, 5);
	CU_ASSERT(g_hook == NULL);
	CU_ASSERT(fio_count(-1, K_READ, 5) == 1);
	settle();
	CU_ASSERT(g_hook_rec.ran == 0);
	complete_data(-1, K_READ, 5, true);
	CU_ASSERT(r2->status == 1);
	settle();
	CU_ASSERT(g_hook_rec.ran == 1 && g_hook_rec.seq > r2->seq);
	set_thread(T_OWNER);
	dnv_barrier_lower(&g_m, 1);

	mirror_teardown();
}

/* ------------------------------------------------------------------ */
/* DESIGN 14 rule 2: the epoch drain                                   */
/* ------------------------------------------------------------------ */

static struct cbrec g_epoch_rec;

static void
hook_start_filling_leg2(void)
{
	/* DESIGN 9.2 steps 1 and 2, as fill.c does: the leg is filling, the
	 * new word is published, then the epoch is flipped and drained. */
	g_m.legs[2].state = DNV_LEG_FILLING;
	g_m.legs[2].fill_mode = DNV_FILL_CATCHUP;
	dnv_owner_publish_legset(&g_m, ls_healthy(), (uint8_t)(ls_filling() | BIT(2)));
	dnv_epoch_flip_and_drain(&g_m, epoch_cb, &g_epoch_rec);
}

static void
test_epoch_drain(void)
{
	struct cbrec e2 = {0};
	struct host *w1, *w2, *w3, *w4;
	uint64_t old;

	/* Leg 2: an out member with a known missed map (a catch-up). */
	mirror_setup(0x3, 0x4, START_GEN);

	/* W3 is parked on a barrier across the change: it holds no count. */
	set_thread(T_OWNER);
	CU_ASSERT(dnv_barrier_try_raise(&g_m, 0, DNV_BARRIER_COPY));
	w3 = submit_write(T_CH1, 4);		/* bucket 0 */
	CU_ASSERT(fio_count(-1, K_ANY, 4) == 0);

	/* W1 reads the old word; the owner starts the fill of leg 2 inside its
	 * window, after its leg-set read and before its leg IO. */
	old = g_m.epoch;
	memset(&g_epoch_rec, 0, sizeof(g_epoch_rec));
	g_hook = hook_start_filling_leg2;
	g_hook_kind = K_WRITE;
	w1 = submit_write(T_CH1, 2);
	g_epoch_rec.watch[g_epoch_rec.nwatch++] = w1;
	CU_ASSERT(g_hook == NULL);
	CU_ASSERT(g_m.epoch == old + 1);
	CU_ASSERT(ls_filling() == 0x4);
	/* It used the old word: legs 0 and 1, and region 2 went into leg 2's
	 * missed map before it was sent (DESIGN 5.2 step 4). */
	CU_ASSERT(fio_legs(K_WRITE, 2) == 0x3);
	CU_ASSERT(dnv_bitmap_test(g_m.legs[2].todo, 2));
	CU_ASSERT(g_m.epoch_count[old & 1] == 1);

	/* W2 reads the new word: it also goes to the filling leg, and it is
	 * counted in the new epoch. */
	w2 = submit_write(T_CH2, 3);
	CU_ASSERT(fio_legs(K_WRITE, 3) == 0x7);
	CU_ASSERT(g_m.epoch_count[(old + 1) & 1] == 1);
	settle();
	CU_ASSERT(g_epoch_rec.ran == 0);
	complete_w(w2, 0, true);
	complete_w(w2, 1, true);
	complete_w(w2, 2, true);
	CU_ASSERT(w2->status == 1);
	settle();
	CU_ASSERT(g_epoch_rec.ran == 0);	/* W2 does not hold the drain; W1 does */
	complete_w(w1, 0, true);
	settle();
	CU_ASSERT(g_epoch_rec.ran == 0);
	complete_w(w1, 1, true);
	CU_ASSERT(w1->status == 1);
	settle();
	CU_ASSERT(g_epoch_rec.ran == 1 && g_epoch_rec.seq > w1->seq);
	/* W3 is still parked: it did not hold the drain. */
	CU_ASSERT(w3->status == 0 && fio_count(-1, K_ANY, 4) == 0);

	/* Retried after the barrier, W3 reads the new word. */
	set_thread(T_OWNER);
	dnv_barrier_lower(&g_m, 0);
	settle();
	CU_ASSERT(fio_legs(K_WRITE, 4) == 0x7);
	complete_w(w3, 0, true);
	complete_w(w3, 1, true);
	complete_w(w3, 2, true);
	CU_ASSERT(w3->status == 1);

	/* A partly failed write of the old epoch keeps its count until the
	 * owner's reply is in (ARCHITECTURE.md "Writes"). */
	w4 = submit_write(T_CH1, 5);
	CU_ASSERT(fio_legs(K_WRITE, 5) == 0x7);
	old = g_m.epoch;
	e2.watch[e2.nwatch++] = w4;
	set_thread(T_OWNER);
	dnv_epoch_flip_and_drain(&g_m, epoch_cb, &e2);
	complete_w(w4, 2, true);
	complete_w(w4, 0, true);
	complete_w(w4, 1, false);
	CU_ASSERT(g_m.epoch_count[old & 1] == 1);
	CU_ASSERT(g_m.buckets[1].writes == 1);
	poll_threads();		/* the owner's reply, no poller round */
	CU_ASSERT(g_m.epoch_count[old & 1] == 0);
	CU_ASSERT(g_m.legs[1].state == DNV_LEG_FAILING);
	settle();
	CU_ASSERT(e2.ran == 1);
	CU_ASSERT(w4->status == 0);
	/* The exclusion: on leg 0 only (leg 2 is filling, no target). */
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x1);
	complete_sb(0, START_GEN + 1, true);
	settle();
	CU_ASSERT(w4->status == 1 && w4->durable_at_ack == START_GEN + 1);

	mirror_teardown();
}

/* ------------------------------------------------------------------ */
/* DESIGN 14 rule 3: bitmap before mask                                */
/* ------------------------------------------------------------------ */

static void
hook_fail_leg2(void)
{
	uint64_t gen = 0;

	CU_ASSERT(dnv_owner_fail_leg(&g_m, 2, DNV_FAIL_RPC, 0, 0, UINT64_MAX, &gen) ==
		  DNV_FAIL_OUTCOME_EXCLUDING);
	CU_ASSERT(gen == START_GEN + 1);
}

static void
test_bitmap_before_mask(void)
{
	struct host *wa, *wb, *wc;

	mirror_setup(0x7, 0, START_GEN);

	wa = submit_write(T_CH1, 1);
	CU_ASSERT(fio_legs(K_WRITE, 1) == 0x7);

	/* The owner fails leg 2 inside Wb's window: Wb read the word with leg
	 * 2 healthy, so it is still sent to leg 2. */
	g_hook = hook_fail_leg2;
	g_hook_kind = K_WRITE;
	wb = submit_write(T_CH1, 2);
	CU_ASSERT(g_hook == NULL);
	CU_ASSERT(fio_legs(K_WRITE, 2) == 0x7);
	CU_ASSERT(g_m.legs[2].state == DNV_LEG_FAILING);
	CU_ASSERT(g_m.legs[2].todo != NULL && g_m.legs[2].todo_known);
	CU_ASSERT(ls_healthy() == 0x3 && ls_gen() == START_GEN + 1);

	/* Wc sees leg 2 out: region 4 is in leg 2's missed map before Wc is
	 * sent, so before it can complete (5.2 step 4, 14 rule 3). */
	wc = submit_write(T_CH2, 4);
	CU_ASSERT(fio_legs(K_WRITE, 4) == 0x3);
	SPDK_CU_ASSERT_FATAL(g_m.legs[2].todo != NULL);
	CU_ASSERT(dnv_bitmap_test(g_m.legs[2].todo, 4));

	/* Wa saw leg 2 healthy and leg 2 took it: acknowledged at its own
	 * decided generation; leg 2 needs no mark for it. */
	complete_w(wa, 0, true);
	complete_w(wa, 1, true);
	complete_w(wa, 2, true);
	CU_ASSERT(wa->status == 1 && wa->durable_at_ack == START_GEN);
	CU_ASSERT(!dnv_bitmap_test(g_m.legs[2].todo, 1));

	/* Wb fails on leg 2: the owner marks region 2 and Wb waits for the
	 * exclusion. */
	complete_w(wb, 0, true);
	complete_w(wb, 1, true);
	complete_w(wb, 2, false);
	settle();
	CU_ASSERT(wb->status == 0);
	CU_ASSERT(dnv_bitmap_test(g_m.legs[2].todo, 2));
	complete_w(wc, 0, true);
	complete_w(wc, 1, true);
	settle();
	CU_ASSERT(wc->status == 0);

	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x3);
	complete_sb(0, START_GEN + 1, true);
	complete_sb(1, START_GEN + 1, true);
	settle();
	CU_ASSERT(wb->status == 1 && wb->durable_at_ack == START_GEN + 1);
	CU_ASSERT(wc->status == 1 && wc->durable_at_ack == START_GEN + 1);
	CU_ASSERT(g_m.legs[2].state == DNV_LEG_OUT);

	mirror_teardown();
}

/* ------------------------------------------------------------------ */
/* DESIGN 14 rule 4: durable before release                            */
/* ------------------------------------------------------------------ */

static void
test_durable_before_release(void)
{
	const struct sbrec *r;
	struct host *w1, *w2, *w3;

	mirror_setup(0x7, 0, START_GEN);

	/* W1 (thread 1) fails on leg 2 only. */
	w1 = submit_write(T_CH1, 1);
	complete_w(w1, 0, true);
	complete_w(w1, 1, true);
	complete_w(w1, 2, false);
	/* Its counts are held until the owner's reply is in. */
	CU_ASSERT(w1->status == 0);
	CU_ASSERT(g_m.buckets[1].writes == 1);
	poll_threads();
	CU_ASSERT(g_m.legs[2].state == DNV_LEG_FAILING && g_m.legs[2].excl_gen == START_GEN + 1);
	CU_ASSERT(dnv_bitmap_test(g_m.legs[2].todo, 1));
	CU_ASSERT(g_m.buckets[1].writes == 0);
	CU_ASSERT(w1->status == 0);
	CU_ASSERT(!TAILQ_EMPTY(&chan(T_CH1)->park_durable));

	/* W2 (thread 2) sees leg 2 out, succeeds on legs 0 and 1, and waits
	 * for the same generation (5.2 step 7, second case). */
	w2 = submit_write(T_CH2, 2);
	CU_ASSERT(fio_legs(K_WRITE, 2) == 0x3);
	complete_w(w2, 0, true);
	complete_w(w2, 1, true);
	CU_ASSERT(w2->status == 0);

	/* The exclusion superblock goes to H - F = {0, 1}, never to leg 2. */
	settle();
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x3);
	CU_ASSERT(fio_count(2, K_SB, -1) == 0);
	r = sb_find(0, START_GEN + 1);
	CU_ASSERT(r != NULL);
	if (r != NULL) {
		CU_ASSERT(r->off == 0);
		CU_ASSERT(r->sb.members[0].state == DNV_SB_MEMBER_HEALTHY);
		CU_ASSERT(r->sb.members[1].state == DNV_SB_MEMBER_HEALTHY);
		CU_ASSERT(r->sb.members[2].state == DNV_SB_MEMBER_OUT);
		CU_ASSERT(spdk_uuid_compare(&r->sb.members[2].uuid, &g_uuid[2]) == 0);
	}

	/* On one of its two legs: not durable, nothing released. */
	complete_sb(0, START_GEN + 1, true);
	settle();
	CU_ASSERT(g_m.durable_gen == START_GEN);
	CU_ASSERT(w1->status == 0 && w2->status == 0);

	/* On both: durable; the generation is stored before the channels are
	 * visited, and the parked writes of both threads complete. */
	complete_sb(1, START_GEN + 1, true);
	CU_ASSERT(g_m.durable_gen == START_GEN + 1);
	settle();
	CU_ASSERT(w1->status == 1 && w1->durable_at_ack == START_GEN + 1);
	CU_ASSERT(w2->status == 1 && w2->durable_at_ack == START_GEN + 1);
	CU_ASSERT(g_m.legs[2].state == DNV_LEG_OUT);

	/* Later writes need no wait. */
	w3 = submit_write(T_CH1, 3);
	complete_w(w3, 0, true);
	complete_w(w3, 1, true);
	CU_ASSERT(w3->status == 1);

	mirror_teardown();
}

/* ------------------------------------------------------------------ */
/* Partial failures (DESIGN 5.2 steps 6-8)                             */
/* ------------------------------------------------------------------ */

static void
test_partial_failure(void)
{
	struct host *w1, *w2;

	/* Two healthy legs, the write fails on one: acknowledged only after
	 * the exclusion superblock is durable on the other. */
	mirror_setup(0x3, 0, START_GEN);
	w1 = submit_write(T_CH1, 1);
	complete_w(w1, 1, false);
	complete_w(w1, 0, true);
	settle();
	CU_ASSERT(g_m.legs[1].state == DNV_LEG_FAILING);
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x1);
	CU_ASSERT(w1->status == 0);
	complete_sb(0, START_GEN + 1, true);
	CU_ASSERT(w1->status == 0);
	settle();
	CU_ASSERT(w1->status == 1 && w1->durable_at_ack == START_GEN + 1);
	CU_ASSERT(g_m.legs[1].state == DNV_LEG_OUT);

	/* The last healthy leg fails the write: it fails upward, the region is
	 * unverified, no_orderly is set, the leg stays healthy and nothing is
	 * written (5.2 step 8, R3). */
	w2 = submit_write(T_CH1, 3);
	CU_ASSERT(fio_legs(K_WRITE, 3) == 0x1);
	CU_ASSERT(dnv_bitmap_test(g_m.legs[1].todo, 3));
	complete_w(w2, 0, false);
	CU_ASSERT(w2->status == -1);
	CU_ASSERT(dnv_bitmap_test(g_m.failmark, 3));
	CU_ASSERT(g_m.no_orderly);
	settle();
	CU_ASSERT(g_m.legs[0].state == DNV_LEG_HEALTHY);
	CU_ASSERT(g_m.legs[0].failure.reason == DNV_FAIL_WRITE_ERROR);
	CU_ASSERT(ls_healthy() == 0x1);
	CU_ASSERT(fio_count(-1, K_SB, -1) == 0);
	CU_ASSERT(g_m.sbw.last_gen == START_GEN + 1);
	mirror_teardown();

	/* Both healthy legs fail it at once: it fails upward, neither leg is
	 * failed (5.2 step 8). */
	mirror_setup(0x3, 0, START_GEN);
	w1 = submit_write(T_CH2, 2);
	complete_w(w1, 0, false);
	complete_w(w1, 1, false);
	CU_ASSERT(w1->status == -1);
	CU_ASSERT(dnv_bitmap_test(g_m.failmark, 2));
	CU_ASSERT(g_m.no_orderly);
	settle();
	CU_ASSERT(g_m.legs[0].state == DNV_LEG_HEALTHY && g_m.legs[1].state == DNV_LEG_HEALTHY);
	CU_ASSERT(ls_healthy() == 0x3);
	CU_ASSERT(fio_count(-1, K_SB, -1) == 0 && g_m.sbw.last_gen == START_GEN);
	mirror_teardown();

	/* Two channel threads race: W1 fails on leg 0, W2 on leg 1. The owner
	 * excludes leg 0 for W1, and then leg 1 is the last healthy leg: W2
	 * fails upward (REFUSED); W1 is acknowledged once the exclusion is
	 * durable on leg 1. */
	mirror_setup(0x3, 0, START_GEN);
	w1 = submit_write(T_CH1, 1);
	w2 = submit_write(T_CH2, 2);
	complete_w(w1, 0, false);
	complete_w(w1, 1, true);
	complete_w(w2, 0, true);
	complete_w(w2, 1, false);
	poll_threads();
	CU_ASSERT(g_m.legs[0].state == DNV_LEG_FAILING);
	CU_ASSERT(g_m.legs[1].state == DNV_LEG_HEALTHY);
	CU_ASSERT(w2->status == -1);
	CU_ASSERT(dnv_bitmap_test(g_m.failmark, 2));
	CU_ASSERT(!dnv_bitmap_test(g_m.failmark, 1));
	CU_ASSERT(g_m.no_orderly);
	CU_ASSERT(w1->status == 0);
	settle();
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x2);
	complete_sb(1, START_GEN + 1, true);
	settle();
	CU_ASSERT(w1->status == 1 && w1->durable_at_ack == START_GEN + 1);
	mirror_teardown();
}

/* ------------------------------------------------------------------ */
/* Superblock changes and their targets (DESIGN 6.3 to 6.5)            */
/* ------------------------------------------------------------------ */

/* Exclusions merge into one superblock, to H - F; the last healthy leg is
 * never failed (6.2 step 1, 6.3, 9.1). */
static void
test_sb_exclusion_merge(void)
{
	const struct sbrec *r;
	struct host *w;
	uint64_t g1 = 0, g2 = 0, g0 = 0;

	mirror_setup(0x7, 0, START_GEN);
	set_thread(T_OWNER);
	CU_ASSERT(dnv_owner_fail_leg(&g_m, 1, DNV_FAIL_RPC, 0, 0, UINT64_MAX, &g1) ==
		  DNV_FAIL_OUTCOME_EXCLUDING);
	CU_ASSERT(dnv_owner_fail_leg(&g_m, 2, DNV_FAIL_RPC, 0, 0, UINT64_MAX, &g2) ==
		  DNV_FAIL_OUTCOME_EXCLUDING);
	CU_ASSERT(dnv_owner_fail_leg(&g_m, 0, DNV_FAIL_RPC, 0, 0, UINT64_MAX, &g0) ==
		  DNV_FAIL_OUTCOME_REFUSED);
	CU_ASSERT(g1 == START_GEN + 1 && g2 == START_GEN + 1);
	CU_ASSERT(ls_healthy() == 0x1 && ls_gen() == START_GEN + 1);
	settle();
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x1);
	CU_ASSERT(fio_count(-1, K_SB, -1) == 1);
	r = sb_find(0, START_GEN + 1);
	CU_ASSERT(r != NULL);
	if (r != NULL) {
		CU_ASSERT(dnv_sb_healthy_mask(&r->sb) == 0x1);
		CU_ASSERT(r->sb.members[1].state == DNV_SB_MEMBER_OUT);
		CU_ASSERT(r->sb.members[2].state == DNV_SB_MEMBER_OUT);
	}
	w = submit_write(T_CH1, 3);
	CU_ASSERT(fio_legs(K_WRITE, 3) == 0x1);
	CU_ASSERT(dnv_bitmap_test(g_m.legs[1].todo, 3) && dnv_bitmap_test(g_m.legs[2].todo, 3));
	complete_w(w, 0, true);
	CU_ASSERT(w->status == 0);
	complete_sb(0, START_GEN + 1, true);
	settle();
	CU_ASSERT(w->status == 1);
	CU_ASSERT(g_m.legs[1].state == DNV_LEG_OUT && g_m.legs[2].state == DNV_LEG_OUT);
	CU_ASSERT(g_m.legs[0].state == DNV_LEG_HEALTHY);
	mirror_teardown();
}

/* Add / promotion: the add superblock goes to H + X (6.3), and the leg is
 * published healthy only once it is durable on all of them (9.3). */
static void
test_sb_add_promotion(void)
{
	const struct sbrec *r;
	struct promo p;
	struct host *w1, *w2;

	mirror_setup(0x3, 0, START_GEN);
	start_new_leg(2);

	/* A write during the fill reaches the filling leg too (9.2 step 1). */
	w1 = submit_write(T_CH1, 1);
	CU_ASSERT(fio_legs(K_WRITE, 1) == 0x7);
	complete_w(w1, 0, true);
	complete_w(w1, 1, true);
	complete_w(w1, 2, true);
	CU_ASSERT(w1->status == 1);

	promote(&p, 2);
	w2 = submit_write(T_CH2, 2);		/* parks on the promotion's barrier */
	settle();
	CU_ASSERT(fio_count(-1, K_ANY, 2) == 0);
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x7);
	r = sb_find(2, START_GEN + 1);
	CU_ASSERT(r != NULL);
	if (r != NULL) {
		CU_ASSERT(dnv_sb_healthy_mask(&r->sb) == 0x7);
		CU_ASSERT(spdk_uuid_compare(&r->sb.members[2].uuid, &g_uuid[2]) == 0);
	}
	complete_sb(0, START_GEN + 1, true);
	complete_sb(1, START_GEN + 1, true);
	settle();
	CU_ASSERT(p.rec.ran == 0);
	CU_ASSERT(g_m.durable_gen == START_GEN);
	CU_ASSERT(g_m.legs[2].state == DNV_LEG_FILLING);
	complete_sb(2, START_GEN + 1, true);
	settle();
	CU_ASSERT(p.rec.ran == 1 && p.rec.rc == 0);
	CU_ASSERT(g_m.durable_gen == START_GEN + 1 && durable_healthy() == 0x7);
	CU_ASSERT(g_m.legs[2].state == DNV_LEG_HEALTHY && g_m.legs[2].in_sb);
	CU_ASSERT(ls_healthy() == 0x7 && ls_filling() == 0);

	lower_all();
	settle();
	CU_ASSERT(fio_legs(K_WRITE, 2) == 0x7);
	complete_w(w2, 0, true);
	complete_w(w2, 1, true);
	complete_w(w2, 2, true);
	CU_ASSERT(w2->status == 1);
	mirror_teardown();
}

/* Add, and the joining leg fails its write: retried without it, the leg is
 * not promoted, and writes wait for a superblock that does not name it
 * (6.3, 6.5, DESIGN_ISSUES.md 13 "Abandoned promotion"). */
static void
test_sb_add_fails_on_new_leg(void)
{
	const struct sbrec *r;
	struct promo p;
	struct host *w;

	mirror_setup(0x3, 0, START_GEN);
	start_new_leg(2);
	promote(&p, 2);
	settle();
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x7);
	complete_sb(0, START_GEN + 1, true);
	complete_sb(1, START_GEN + 1, true);
	complete_sb(2, START_GEN + 1, false);
	CU_ASSERT(!g_m.sbw.stuck);
	CU_ASSERT(g_m.durable_gen == START_GEN);
	CU_ASSERT(ls_gen() >= START_GEN + 2);
	/* The retry, on H only: START_GEN + 2 would go to the slot of the
	 * durable START_GEN (DESIGN 3.2), so one generation is skipped. */
	CU_ASSERT(sb_pending_legs(START_GEN + 3) == 0x3);
	r = sb_find(0, START_GEN + 3);
	CU_ASSERT(r != NULL);
	if (r != NULL) {
		CU_ASSERT(r->off == dnv_sb_slot_of_gen(START_GEN + 3));
		CU_ASSERT(r->off != dnv_sb_slot_of_gen(START_GEN));
		CU_ASSERT(dnv_sb_healthy_mask(&r->sb) == 0x3);
		CU_ASSERT(r->sb.members[2].state == DNV_SB_MEMBER_EMPTY);
	}
	settle();
	CU_ASSERT(p.rec.ran == 1 && p.rec.rc == -EIO);
	CU_ASSERT(g_m.legs[2].state == DNV_LEG_OUT);
	lower_all();

	w = submit_write(T_CH1, 3);
	CU_ASSERT(fio_legs(K_WRITE, 3) == 0x3);
	complete_w(w, 0, true);
	complete_w(w, 1, true);
	settle();
	CU_ASSERT(w->status == 0);
	complete_sb(0, START_GEN + 3, true);
	complete_sb(1, START_GEN + 3, true);
	settle();
	CU_ASSERT(w->status == 1 && w->durable_at_ack == START_GEN + 3);
	CU_ASSERT(durable_healthy() == 0x3);
	CU_ASSERT(g_m.sbw.durable.members[2].state == DNV_SB_MEMBER_EMPTY);
	mirror_teardown();
}

/* The anchor rule (6.4): the add superblock fails on every leg of H. The
 * new leg is never promoted, nothing is dropped, the writer is stuck and
 * writes are held; the stuck writer retries every DNV_SB_RETRY_MS with a
 * new generation, never in the slot of the durable superblock (3.2), never
 * with the new leg alone. */
static void
test_sb_anchor_rule(void)
{
	const struct sbrec *r;
	struct promo p;
	struct host *w1;
	uint64_t gen = 0;

	mirror_setup(0x3, 0, START_GEN);
	start_new_leg(2);
	promote(&p, 2);
	w1 = submit_write(T_CH1, 1);		/* held by the promotion's barrier */
	settle();
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x7);
	complete_sb(0, START_GEN + 1, false);
	complete_sb(1, START_GEN + 1, false);
	complete_sb(2, START_GEN + 1, true);
	CU_ASSERT(g_m.sbw.stuck);
	CU_ASSERT(g_m.durable_gen == START_GEN && durable_healthy() == 0x3);
	CU_ASSERT(g_m.legs[0].state == DNV_LEG_HEALTHY && g_m.legs[1].state == DNV_LEG_HEALTHY);
	CU_ASSERT(g_m.legs[2].state == DNV_LEG_FILLING);
	CU_ASSERT(ls_healthy() == 0x3);
	settle();
	CU_ASSERT(p.rec.ran == 0);
	CU_ASSERT(fio_count(-1, K_SB, -1) == 0);	/* no retry before DNV_SB_RETRY_MS */
	CU_ASSERT(w1->status == 0 && fio_count(-1, K_ANY, 1) == 0);

	/* The agent fails leg 0 meanwhile: it waits for a superblock too. */
	set_thread(T_OWNER);
	CU_ASSERT(dnv_owner_fail_leg(&g_m, 0, DNV_FAIL_RPC, 0, 0, UINT64_MAX, &gen) ==
		  DNV_FAIL_OUTCOME_EXCLUDING);
	CU_ASSERT(gen == START_GEN + 2);
	settle();
	CU_ASSERT(fio_count(-1, K_SB, -1) == 0);

	/* The retry: a new generation, not in the slot of the durable
	 * START_GEN (START_GEN + 2 would be), to the healthy leg left and the
	 * joining leg (never the joining leg alone). Leg 0's exclusion waits
	 * for START_GEN + 2, a lower bound the retry meets. */
	spdk_delay_us(DNV_SB_RETRY_MS * 1000);
	settle();
	CU_ASSERT(sb_pending_legs(START_GEN + 3) == 0x6);
	r = sb_find(1, START_GEN + 3);
	CU_ASSERT(r != NULL);
	if (r != NULL) {
		CU_ASSERT(r->off == dnv_sb_slot_of_gen(START_GEN + 3));
		CU_ASSERT(r->off != dnv_sb_slot_of_gen(START_GEN));
		CU_ASSERT(r->sb.members[0].state == DNV_SB_MEMBER_OUT);
		CU_ASSERT(dnv_sb_healthy_mask(&r->sb) == 0x6);
	}
	/* Again on no leg of H: still stuck, still not promoted. */
	complete_sb(1, START_GEN + 3, false);
	complete_sb(2, START_GEN + 3, true);
	CU_ASSERT(g_m.sbw.stuck);
	settle();
	CU_ASSERT(p.rec.ran == 0 && g_m.legs[2].state == DNV_LEG_FILLING);
	CU_ASSERT(g_m.durable_gen == START_GEN && w1->status == 0);

	/* It lands (START_GEN + 4 skipped as well): the leg is promoted, leg
	 * 0's exclusion is durable too. */
	spdk_delay_us(DNV_SB_RETRY_MS * 1000);
	settle();
	CU_ASSERT(sb_pending_legs(START_GEN + 5) == 0x6);
	complete_sb(1, START_GEN + 5, true);
	complete_sb(2, START_GEN + 5, true);
	CU_ASSERT(!g_m.sbw.stuck);
	settle();
	CU_ASSERT(p.rec.ran == 1 && p.rec.rc == 0);
	CU_ASSERT(g_m.durable_gen == START_GEN + 5 && durable_healthy() == 0x6);
	CU_ASSERT(g_m.legs[0].state == DNV_LEG_OUT && g_m.legs[2].state == DNV_LEG_HEALTHY);
	CU_ASSERT(ls_healthy() == 0x6);

	lower_all();
	settle();
	CU_ASSERT(fio_legs(K_WRITE, 1) == 0x6);
	CU_ASSERT(dnv_bitmap_test(g_m.legs[0].todo, 1));
	complete_w(w1, 1, true);
	complete_w(w1, 2, true);
	CU_ASSERT(w1->status == 1);
	mirror_teardown();
}

/* A partial failure of a superblock write: the failed leg is dropped and
 * the change is written again with a new generation (6.5), never in the
 * slot of the durable superblock (3.2): START_GEN + 2 would be, so the retry
 * is START_GEN + 3; the writes parked on the first generation wait for the
 * retry. */
static void
test_sb_retry_partial(void)
{
	const struct sbrec *r;
	struct host *w1;

	mirror_setup(0x7, 0, START_GEN);
	w1 = submit_write(T_CH1, 1);
	complete_w(w1, 0, true);
	complete_w(w1, 1, true);
	complete_w(w1, 2, false);
	settle();
	CU_ASSERT(g_m.legs[2].state == DNV_LEG_FAILING);
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x3);
	CU_ASSERT(sb_find(0, START_GEN + 1) != NULL && sb_find(0, START_GEN + 1)->off == 0);

	complete_sb(0, START_GEN + 1, true);
	complete_sb(1, START_GEN + 1, false);
	CU_ASSERT(g_m.durable_gen == START_GEN);
	CU_ASSERT(g_m.legs[1].state == DNV_LEG_FAILING);
	CU_ASSERT(g_m.legs[1].failure.reason == DNV_FAIL_SB_WRITE);
	CU_ASSERT(!g_m.sbw.stuck);
	CU_ASSERT(sb_pending_legs(START_GEN + 3) == 0x1);
	r = sb_find(0, START_GEN + 3);
	CU_ASSERT(r != NULL);
	if (r != NULL) {
		CU_ASSERT(r->off == 0 && r->off != dnv_sb_slot_of_gen(START_GEN));
		CU_ASSERT(dnv_sb_healthy_mask(&r->sb) == 0x1);
		CU_ASSERT(r->sb.members[1].state == DNV_SB_MEMBER_OUT);
		CU_ASSERT(r->sb.members[2].state == DNV_SB_MEMBER_OUT);
	}
	settle();
	CU_ASSERT(w1->status == 0);
	complete_sb(0, START_GEN + 3, true);
	settle();
	CU_ASSERT(w1->status == 1 && w1->durable_at_ack == START_GEN + 3);
	CU_ASSERT(g_m.legs[1].state == DNV_LEG_OUT && g_m.legs[2].state == DNV_LEG_OUT);
	mirror_teardown();
}

/* An exclusion decided while another superblock write is in flight waits
 * for the NEXT generation: the one in flight still names the leg healthy
 * (ARCHITECTURE.md "Leg-set word", DESIGN 9.1 step 2). */
static void
test_sb_exclusion_during_write(void)
{
	const struct sbrec *r;
	struct host *w;
	uint64_t gen = 0;

	mirror_setup(0x7, 0, START_GEN);
	set_thread(T_OWNER);
	CU_ASSERT(dnv_owner_fail_leg(&g_m, 1, DNV_FAIL_RPC, 0, 0, UINT64_MAX, &gen) ==
		  DNV_FAIL_OUTCOME_EXCLUDING);
	CU_ASSERT(gen == START_GEN + 1);
	settle();
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x5);

	/* While generation 6 is in flight, a write fails on leg 2. */
	w = submit_write(T_CH1, 2);
	CU_ASSERT(fio_legs(K_WRITE, 2) == 0x5);
	complete_w(w, 0, true);
	complete_w(w, 2, false);
	poll_threads();
	CU_ASSERT(g_m.legs[2].state == DNV_LEG_FAILING);
	CU_ASSERT(g_m.legs[2].excl_gen == START_GEN + 2);
	CU_ASSERT(ls_healthy() == 0x1 && ls_gen() == START_GEN + 2);

	/* Generation 6 lands; it names leg 2 healthy: the write stays parked. */
	complete_sb(0, START_GEN + 1, true);
	complete_sb(2, START_GEN + 1, true);
	CU_ASSERT(g_m.durable_gen == START_GEN + 1);
	settle();
	CU_ASSERT(w->status == 0);

	/* Generation 7, to leg 0 only, releases it. */
	CU_ASSERT(sb_pending_legs(START_GEN + 2) == 0x1);
	r = sb_find(0, START_GEN + 2);
	CU_ASSERT(r != NULL && r->sb.members[2].state == DNV_SB_MEMBER_OUT);
	complete_sb(0, START_GEN + 2, true);
	settle();
	CU_ASSERT(w->status == 1 && w->durable_at_ack == START_GEN + 2);
	CU_ASSERT(g_m.legs[1].state == DNV_LEG_OUT && g_m.legs[2].state == DNV_LEG_OUT);
	mirror_teardown();
}

/* A read error fails the leg (unless it is the last healthy leg), marks
 * the region in its missed map, and the read is retried on another healthy
 * leg; the host sees an error only when none is left (DESIGN 5.3 step 4). */
static void
test_read_failure(void)
{
	struct host *r1, *r2;
	struct fio *f;
	int bad, good;

	mirror_setup(0x3, 0, START_GEN);
	r1 = submit_read(T_CH1, 1);
	f = fio_find(-1, K_READ, 1);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	bad = f->leg;
	good = 1 - bad;
	complete_data(bad, K_READ, 1, false);
	CU_ASSERT(fio_count(good, K_READ, 1) == 1);	/* retried on the other leg */
	CU_ASSERT(r1->status == 0);
	poll_threads();
	CU_ASSERT(g_m.legs[bad].state == DNV_LEG_FAILING);
	SPDK_CU_ASSERT_FATAL(g_m.legs[bad].todo != NULL);
	CU_ASSERT(dnv_bitmap_test(g_m.legs[bad].todo, 1));
	CU_ASSERT(ls_healthy() == BIT(good));
	complete_data(good, K_READ, 1, true);
	CU_ASSERT(r1->status == 1);
	settle();
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == BIT(good));
	complete_sb(good, START_GEN + 1, true);
	settle();
	CU_ASSERT(g_m.legs[bad].state == DNV_LEG_OUT);

	/* The last healthy leg fails a read: it stays healthy, the read fails. */
	r2 = submit_read(T_CH2, 2);
	CU_ASSERT(fio_count(good, K_READ, 2) == 1);
	complete_data(good, K_READ, 2, false);
	CU_ASSERT(r2->status == -1);
	settle();
	CU_ASSERT(g_m.legs[good].state == DNV_LEG_HEALTHY && ls_healthy() == BIT(good));
	CU_ASSERT(g_m.legs[good].failure.reason == DNV_FAIL_READ_ERROR);
	CU_ASSERT(fio_count(-1, K_SB, -1) == 0);
	mirror_teardown();
}

struct rmctx {
	struct cbrec	drained;
	struct cbrec	done;
	struct dnv_bitmap *todo;
};

static void
rm_done_cb(struct dnv_mirror *m, int rc, void *arg)
{
	struct rmctx *c = arg;

	c->done.ran++;
	c->done.rc = rc;
	c->done.seq = ++g_seq;
}

static void
rm_drained_cb(struct dnv_mirror *m, void *arg)
{
	struct rmctx *c = arg;

	c->drained.ran++;
	c->drained.seq = ++g_seq;
	dnv_bitmap_free(c->todo);
	c->todo = NULL;
	/* fill.c remove_drained_cb: the remove superblock. */
	dnv_sbw_request(m, rm_done_cb, c);
}

/* fill.c remove_begin of a healthy leg (DESIGN 9.5). */
static void
remove_leg(struct rmctx *c, uint8_t slot)
{
	struct dnv_mirror_leg *leg = &g_m.legs[slot];

	memset(c, 0, sizeof(*c));
	set_thread(T_OWNER);
	CU_ASSERT(leg->state == DNV_LEG_HEALTHY);
	leg->state = DNV_LEG_REMOVED;
	dnv_owner_publish_legset(&g_m, (uint8_t)(ls_healthy() & ~BIT(slot)), ls_filling());
	c->todo = leg->todo;
	__atomic_store_n(&leg->todo, NULL, __ATOMIC_RELEASE);
	leg->todo_known = false;
	leg->fill_mode = DNV_FILL_NONE;
	dnv_epoch_flip_and_drain(&g_m, rm_drained_cb, c);
}

/* Remove (6.3, 9.5, DESIGN_ISSUES.md 11): the remove superblock goes to
 * H - X first; only after it is durable does X get its own copy marking
 * it removed, and a failure of that copy is ignored. */
static void
test_sb_remove(void)
{
	const struct sbrec *r;
	struct rmctx rc;
	struct host *w0, *w1, *w2;
	struct fio *f;
	uint64_t gen = 0;

	mirror_setup(0x7, 0, START_GEN);
	w0 = submit_write(T_CH1, 1);
	CU_ASSERT(fio_legs(K_WRITE, 1) == 0x7);
	remove_leg(&rc, 2);
	CU_ASSERT(ls_healthy() == 0x3 && ls_gen() == START_GEN + 1);

	/* W0 still counted leg 2 healthy and fails only on it: it waits for
	 * the remove superblock (DESIGN_ISSUES.md 13). */
	complete_w(w0, 0, true);
	complete_w(w0, 1, true);
	complete_w(w0, 2, false);
	settle();
	CU_ASSERT(rc.drained.ran == 1);
	CU_ASSERT(w0->status == 0);

	/* The remove superblock: H - X = {0, 1} first, nothing to leg 2. */
	CU_ASSERT(sb_pending_legs(START_GEN + 1) == 0x3);
	CU_ASSERT(fio_count(2, K_SB, -1) == 0);
	r = sb_find(0, START_GEN + 1);
	CU_ASSERT(r != NULL);
	if (r != NULL) {
		CU_ASSERT(dnv_sb_healthy_mask(&r->sb) == 0x3);
		CU_ASSERT(r->sb.members[2].state == DNV_SB_MEMBER_EMPTY);
		CU_ASSERT(spdk_uuid_is_null(&r->sb.members[2].uuid));
	}

	/* Writes go on to H - X meanwhile, and wait for that superblock. */
	w1 = submit_write(T_CH2, 2);
	CU_ASSERT(fio_legs(K_WRITE, 2) == 0x3);
	complete_w(w1, 0, true);
	complete_w(w1, 1, true);
	CU_ASSERT(w1->status == 0);

	complete_sb(0, START_GEN + 1, true);
	settle();
	CU_ASSERT(w0->status == 0 && w1->status == 0);
	CU_ASSERT(fio_count(2, K_SB, -1) == 0);	/* nothing on X before it is durable */
	complete_sb(1, START_GEN + 1, true);
	CU_ASSERT(g_m.durable_gen == START_GEN + 1);
	settle();
	CU_ASSERT(w0->status == 1 && w0->durable_at_ack == START_GEN + 1);
	CU_ASSERT(w1->status == 1 && w1->durable_at_ack == START_GEN + 1);

	/* Then X's own copy, marking its own slot removed (9.5). */
	f = fio_find(2, K_SB, -1);
	CU_ASSERT(f != NULL);
	if (f != NULL) {
		r = &g_sb[f->sbidx];
		CU_ASSERT(r->durable_gen >= START_GEN + 1);
		CU_ASSERT(r->sb.generation >= START_GEN + 1);
		CU_ASSERT(r->sb.members[2].state == DNV_SB_MEMBER_REMOVED);
		CU_ASSERT(spdk_uuid_compare(&r->sb.members[2].uuid, &g_uuid[2]) == 0);
		CU_ASSERT(r->sb.members[0].state == DNV_SB_MEMBER_HEALTHY);
		CU_ASSERT(r->sb.members[1].state == DNV_SB_MEMBER_HEALTHY);
		CU_ASSERT(r->sb.members[3].state == DNV_SB_MEMBER_EMPTY);
	}
	CU_ASSERT(g_nclose[2] == 0);	/* closed only after its own copy ended */

	/* Another change while X's own copy is in flight (the agent fails leg
	 * 1): its superblock goes to leg 0 only, never to X. */
	set_thread(T_OWNER);
	CU_ASSERT(dnv_owner_fail_leg(&g_m, 1, DNV_FAIL_RPC, 0, 0, UINT64_MAX, &gen) ==
		  DNV_FAIL_OUTCOME_EXCLUDING);
	CU_ASSERT(gen == START_GEN + 2);
	w2 = submit_write(T_CH1, 3);
	CU_ASSERT(fio_legs(K_WRITE, 3) == 0x1);
	complete_w(w2, 0, true);
	settle();
	CU_ASSERT(w2->status == 0);
	CU_ASSERT((sb_pending_legs(START_GEN + 2) & ~0x1) == 0);

	/* A failure of X's own copy is ignored (6.3). */
	f = fio_find(2, K_SB, -1);
	CU_ASSERT(f != NULL);
	if (f != NULL) {
		fio_complete(f, false);
	}
	settle();
	CU_ASSERT(!g_m.sbw.stuck);
	CU_ASSERT(g_m.legs[2].state == DNV_LEG_EMPTY && g_m.legs[2].desc == NULL);
	CU_ASSERT(g_nclose[2] == 1);
	CU_ASSERT(chan(T_CH1)->legs[2].ch == NULL && chan(T_OWNER)->legs[2].ch == NULL);
	CU_ASSERT(rc.done.ran == 1 && rc.done.rc == 0);
	CU_ASSERT(fio_count(2, K_ANY, -1) == 0);

	CU_ASSERT(sb_pending_legs(START_GEN + 2) == 0x1);
	complete_sb(0, START_GEN + 2, true);
	settle();
	CU_ASSERT(g_m.durable_gen == START_GEN + 2 && durable_healthy() == 0x1);
	CU_ASSERT(g_m.sbw.durable.members[2].state == DNV_SB_MEMBER_EMPTY);
	CU_ASSERT(w2->status == 1 && w2->durable_at_ack == START_GEN + 2);
	CU_ASSERT(fio_count(-1, K_SB, -1) == 0);
	mirror_teardown();
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;
	int i;

	if (getenv("CONCURRENCY_UT_LOG") == NULL) {
		spdk_log_set_print_level(SPDK_LOG_DISABLED);
		spdk_log_set_level(SPDK_LOG_DISABLED);
	}
	for (i = 0; i < NLEG; i++) {
		g_desc[i] = (struct spdk_bdev_desc *)(uintptr_t)(0x1000 + i * 16);
		g_leg[i].bdev.blocklen = DNV_MIRROR_BLOCK_SIZE;
		memset(&g_uuid[i], 0x10 + i, sizeof(g_uuid[i]));
	}
	memset(&g_array_uuid, 0xA5, sizeof(g_array_uuid));
	memset(&g_instance, 0x3C, sizeof(g_instance));

	CU_initialize_registry();
	suite = CU_add_suite("concurrency", NULL, NULL);
	CU_ADD_TEST(suite, test_barrier_handshake);
	CU_ADD_TEST(suite, test_epoch_drain);
	CU_ADD_TEST(suite, test_bitmap_before_mask);
	CU_ADD_TEST(suite, test_durable_before_release);
	CU_ADD_TEST(suite, test_partial_failure);
	CU_ADD_TEST(suite, test_read_failure);
	CU_ADD_TEST(suite, test_sb_exclusion_merge);
	CU_ADD_TEST(suite, test_sb_exclusion_during_write);
	CU_ADD_TEST(suite, test_sb_add_promotion);
	CU_ADD_TEST(suite, test_sb_add_fails_on_new_leg);
	CU_ADD_TEST(suite, test_sb_anchor_rule);
	CU_ADD_TEST(suite, test_sb_retry_partial);
	CU_ADD_TEST(suite, test_sb_remove);

	allocate_threads(NTHREADS);
	set_thread(T_OWNER);
	for (i = 0; i < NLEG; i++) {
		spdk_io_device_register(&g_leg[i].devtag, fake_ch_create, fake_ch_destroy, 8, "leg");
	}
	nfail = spdk_ut_run_tests(argc, argv, NULL);
	set_thread(T_OWNER);
	for (i = 0; i < NLEG; i++) {
		spdk_io_device_unregister(&g_leg[i].devtag, NULL);
	}
	poll_threads();
	free_threads();
	if (g_violations != 0) {
		fprintf(stderr, "concurrency_ut: %d acknowledged-write invariant violations\n", g_violations);
	}
	return (int)nfail;
}
