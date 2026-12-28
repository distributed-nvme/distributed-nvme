/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of module/dnv_mirror_io.c on SPDK's simulated threads (#includes it),
 * with assertions for the contracts between the module's files
 * (INTEGRATION_NOTES.md). Run with "make unit-run".
 */
#include "spdk_internal/cunit.h"
#include "spdk_internal/mock.h"
#include "common/lib/ut_multithread.c"

#include "dnv_mirror_io.c"

SPDK_LOG_REGISTER_COMPONENT(dnv_mirror)

/* ---------------- fake legs ---------------- */
#define NLEG 4
struct fake_leg {
	int devtag;			/* io_device address */
	struct spdk_bdev bdev;
	bool fail_get_ch;
	bool no_unmap;
};
static struct fake_leg g_leg[NLEG];
static struct spdk_bdev_desc *g_desc[NLEG];

struct fake_io {
	struct spdk_bdev_io bio;	/* first */
	int leg;
	int op;
	uint64_t off, num;
	spdk_bdev_io_completion_cb cb;
	void *cb_arg;
	int sct, sc;
	TAILQ_ENTRY(fake_io) link;
};
static TAILQ_HEAD(, fake_io) g_ios = TAILQ_HEAD_INITIALIZER(g_ios);
static int g_nios;
static int g_enomem_next;
static struct spdk_bdev_io_wait_entry *g_wait;

static int
leg_of_desc(struct spdk_bdev_desc *d)
{
	for (int i = 0; i < NLEG; i++) if (g_desc[i] == d) return i;
	return -1;
}

static int fake_ch_create(void *dev, void *buf) { return 0; }
static void fake_ch_destroy(void *dev, void *buf) { }

struct spdk_io_channel *
spdk_bdev_get_io_channel(struct spdk_bdev_desc *desc)
{
	int l = leg_of_desc(desc);
	CU_ASSERT(l >= 0);
	if (g_leg[l].fail_get_ch) return NULL;
	return spdk_get_io_channel(&g_leg[l].devtag);
}

struct spdk_bdev *
spdk_bdev_desc_get_bdev(struct spdk_bdev_desc *desc)
{
	return &g_leg[leg_of_desc(desc)].bdev;
}

bool
spdk_bdev_io_type_supported(struct spdk_bdev *bdev, enum spdk_bdev_io_type t)
{
	for (int i = 0; i < NLEG; i++) {
		if (&g_leg[i].bdev == bdev && t == SPDK_BDEV_IO_TYPE_UNMAP) return !g_leg[i].no_unmap;
	}
	return true;
}

static int
fake_submit(struct spdk_bdev_desc *desc, int op, uint64_t off, uint64_t num,
	    spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	struct fake_io *f;
	if (g_enomem_next > 0) { g_enomem_next--; return -ENOMEM; }
	f = calloc(1, sizeof(*f));
	f->leg = leg_of_desc(desc); f->op = op; f->off = off; f->num = num; f->cb = cb; f->cb_arg = cb_arg;
	TAILQ_INSERT_TAIL(&g_ios, f, link);
	g_nios++;
	return 0;
}

int spdk_bdev_readv_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, struct iovec *iov,
			   int iovcnt, uint64_t o, uint64_t n, spdk_bdev_io_completion_cb cb, void *a)
{ return fake_submit(desc, DNV_LEGIO_READ, o, n, cb, a); }
int spdk_bdev_writev_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, struct iovec *iov,
			    int iovcnt, uint64_t o, uint64_t n, spdk_bdev_io_completion_cb cb, void *a)
{ return fake_submit(desc, DNV_LEGIO_WRITE, o, n, cb, a); }
int spdk_bdev_write_zeroes_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch,
				  uint64_t o, uint64_t n, spdk_bdev_io_completion_cb cb, void *a)
{ return fake_submit(desc, DNV_LEGIO_WRITE_ZEROES, o, n, cb, a); }
int spdk_bdev_unmap_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch,
			   uint64_t o, uint64_t n, spdk_bdev_io_completion_cb cb, void *a)
{ return fake_submit(desc, DNV_LEGIO_UNMAP, o, n, cb, a); }

void spdk_bdev_free_io(struct spdk_bdev_io *b) { free(b); }

void spdk_bdev_io_get_nvme_status(const struct spdk_bdev_io *b, uint32_t *cdw0, int *sct, int *sc)
{
	const struct fake_io *f = (const struct fake_io *)b;
	*cdw0 = 0; *sct = f->sct; *sc = f->sc;
}

int spdk_bdev_queue_io_wait(struct spdk_bdev *bdev, struct spdk_io_channel *ch,
			    struct spdk_bdev_io_wait_entry *e)
{
	CU_ASSERT(e->bdev == bdev);
	CU_ASSERT(g_wait == NULL);
	g_wait = e;
	return 0;
}

/* complete the oldest fake leg IO of leg l (or any if l < 0) */
static bool
complete_io(int l, bool ok)
{
	struct fake_io *f;
	TAILQ_FOREACH(f, &g_ios, link) {
		if (l < 0 || f->leg == l) break;
	}
	if (!f) return false;
	TAILQ_REMOVE(&g_ios, f, link);
	g_nios--;
	if (!ok) { f->sct = 0; f->sc = 6; }
	f->cb(&f->bio, ok, f->cb_arg);
	return true;
}

/* ---------------- host bdev_io ---------------- */
struct host {
	int status;	/* 0 pending, 1 success, -1 failed */
	int ncompl;
};
static struct spdk_bdev g_mbdev = { .blocklen = 4096 };

static struct spdk_bdev_io *
host_io(int type, uint64_t off, uint64_t num)
{
	struct spdk_bdev_io *b = calloc(1, sizeof(*b) + dnv_io_get_ctx_size() + sizeof(struct host));
	static char buf[4096];
	b->type = type;
	b->bdev = &g_mbdev;
	b->u.bdev.offset_blocks = off;
	b->u.bdev.num_blocks = num;
	b->iov.iov_base = buf;
	b->iov.iov_len = sizeof(buf);
	b->u.bdev.iovs = &b->iov;
	b->u.bdev.iovcnt = 1;
	return b;
}

static struct host *
host_of(struct spdk_bdev_io *b)
{
	return (struct host *)(b->driver_ctx + dnv_io_get_ctx_size());
}

void
spdk_bdev_io_complete(struct spdk_bdev_io *b, enum spdk_bdev_io_status st)
{
	struct host *h = host_of(b);
	h->ncompl++;
	h->status = st == SPDK_BDEV_IO_STATUS_SUCCESS ? 1 : -1;
	CU_ASSERT(st != SPDK_BDEV_IO_STATUS_NOMEM);
}

void spdk_bdev_io_get_buf(struct spdk_bdev_io *b, spdk_bdev_io_get_buf_cb cb, uint64_t len)
{
	static char buf[65536];
	b->u.bdev.iovs[0].iov_base = buf;
	cb(NULL, b, true);
}

/* ---------------- module stubs ---------------- */
uint64_t dnv_ms_to_ticks(uint64_t ms) { return ms * spdk_get_ticks_hz() / 1000; }
const char *dnv_fail_reason_str(enum dnv_fail_reason r) { return "x"; }

static struct dnv_fail_report *g_reps[64];
static bool g_rep_ff[64];
static int g_nreps;
static int g_nff;

struct dnv_fail_report *
dnv_fail_report_alloc(struct dnv_mirror *m, uint8_t slot, enum dnv_fail_reason reason, int sct, int sc,
		      uint64_t region)
{
	struct dnv_fail_report *r = calloc(1, sizeof(*r));
	r->m = m; r->slot = slot; r->reason = reason; r->sct = sct; r->sc = sc; r->region = region;
	return r;
}

void
dnv_owner_report_failure(struct dnv_fail_report *rep)
{
	if (rep->piece == NULL) g_nff++;
	g_rep_ff[g_nreps] = rep->piece == NULL;
	g_reps[g_nreps++] = rep;
}

static void
reply(int k, int outcome, uint64_t gen)
{
	struct dnv_fail_report *r = g_reps[k];
	CU_ASSERT(r->piece != NULL);
	r->outcome = outcome; r->gen = gen;
	spdk_thread_send_msg(r->reply_thread, dnv_io_fail_reply, r);
}

static void
reps_reset(void)
{
	for (int i = 0; i < g_nreps; i++) if (g_rep_ff[i]) free(g_reps[i]);
	g_nreps = 0; g_nff = 0;
}

static int g_ndeadline;
void dnv_owner_report_deadline(struct dnv_mirror *m, uint8_t slot) { g_ndeadline++; }
static int g_neq;
void dnv_equalize_request(struct dnv_mirror *m, uint64_t region) { g_neq++; }

/* ---------------- mirror ---------------- */
static struct dnv_mirror g_m;
static struct spdk_io_channel *g_mch;

static void
mirror_setup(uint8_t healthy, uint8_t filling)
{
	struct dnv_mirror *m = &g_m;
	memset(m, 0, sizeof(*m));
	m->name = "m0";
	m->block_size = 4096;
	m->region_blocks = 16;
	m->region_count = 8;
	m->data_blocks = 128;
	m->data_offset_blocks = 256;
	m->nbuckets = 4;
	m->buckets = calloc(4, sizeof(struct dnv_bucket));
	m->unverified = dnv_bitmap_alloc(8);
	m->failmark = dnv_bitmap_alloc(8);
	m->legset = DNV_LS_MAKE(healthy, filling, 5);
	m->durable_gen = 5;
	m->run_state = DNV_RUN_RUNNING;
	m->deadline_ticks = 3000000;
	for (int i = 0; i < NLEG; i++) {
		g_leg[i].fail_get_ch = false;
		g_leg[i].no_unmap = false;
		if ((healthy | filling) & (1 << i)) {
			m->legs[i].desc = g_desc[i];
			m->legs[i].bdev = &g_leg[i].bdev;
		}
	}
	set_thread(0);
	spdk_io_device_register(m, dnv_ch_create, dnv_ch_destroy, sizeof(struct dnv_mirror_channel), "m0");
	g_mch = NULL;
}

static void
mirror_open_ch(void)
{
	set_thread(0);
	g_mch = spdk_get_io_channel(&g_m);
	CU_ASSERT(g_mch != NULL);
}

static void
mirror_teardown(void)
{
	set_thread(0);
	if (g_mch) spdk_put_io_channel(g_mch);
	poll_threads();
	spdk_io_device_unregister(&g_m, NULL);
	poll_threads();
	free(g_m.buckets);
	dnv_bitmap_free(g_m.unverified);
	dnv_bitmap_free(g_m.failmark);
	for (int i = 0; i < NLEG; i++) dnv_bitmap_free(g_m.legs[i].todo);
	CU_ASSERT(TAILQ_EMPTY(&g_ios));
	reps_reset();
	g_ndeadline = 0; g_neq = 0;
}

static struct dnv_mirror_channel *mch(void) { return spdk_io_channel_get_ctx(g_mch); }

static void
check_counts_zero(void)
{
	for (uint32_t b = 0; b < g_m.nbuckets; b++) {
		CU_ASSERT(g_m.buckets[b].writes == 0);
		CU_ASSERT(g_m.buckets[b].reads == 0);
	}
	CU_ASSERT(g_m.epoch_count[0] == 0 && g_m.epoch_count[1] == 0);
}

static void
submit(struct spdk_bdev_io *b)
{
	set_thread(0);
	dnv_io_submit_request(g_mch, b);
}

/* ---------------- tests ---------------- */
static void
test_write_ok(void)
{
	struct spdk_bdev_io *b;
	struct fake_io *f;
	uint64_t sent;

	mirror_setup(0x3, 0);
	mirror_open_ch();
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 20, 4);
	sent = spdk_get_ticks();
	submit(b);
	CU_ASSERT(g_nios == 2);
	CU_ASSERT(g_m.pieces_inflight == 1);
	CU_ASSERT(g_m.buckets[1].writes == 1);
	CU_ASSERT(g_m.epoch_count[0] == 1);
	poll_threads();
	CU_ASSERT(g_nios == 2);
	f = TAILQ_FIRST(&g_ios);
	CU_ASSERT(f->off == 276 && f->num == 4);
	CU_ASSERT(mch()->legs[0].n_inflight == 1);
	/* The completions are processed 5 ms after the IO was sent: the
	 * contact is the tick of the send (DESIGN 11.1). */
	spdk_delay_us(5000);
	complete_io(0, true);
	CU_ASSERT(host_of(b)->status == 0);
	complete_io(1, true);
	CU_ASSERT(host_of(b)->status == 1);
	CU_ASSERT(g_m.pieces_inflight == 0);
	CU_ASSERT(g_m.legs[0].last_contact == sent && g_m.legs[1].last_contact == sent);
	CU_ASSERT(sent < spdk_get_ticks());
	check_counts_zero();
	free(b);
	mirror_teardown();
}

static void
test_write_partial(void)
{
	struct spdk_bdev_io *b;

	mirror_setup(0x3, 0);
	mirror_open_ch();
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 33, 2);	/* region 2 */
	submit(b);
	complete_io(1, false);
	complete_io(0, true);
	CU_ASSERT(g_nreps == 1 && g_nff == 0);
	CU_ASSERT(!g_reps[0]->no_exclude);
	CU_ASSERT(g_reps[0]->slot == 1 && g_reps[0]->region == 2 && g_reps[0]->reason == DNV_FAIL_WRITE_ERROR);
	CU_ASSERT(g_reps[0]->sc == 6);
	/* counts held until the reply */
	CU_ASSERT(g_m.buckets[2].writes == 1);
	CU_ASSERT(host_of(b)->status == 0);
	reply(0, DNV_FAIL_OUTCOME_EXCLUDING, 7);
	poll_threads();
	check_counts_zero();
	CU_ASSERT(host_of(b)->status == 0);
	CU_ASSERT(!TAILQ_EMPTY(&mch()->park_durable));
	/* durable 6: not enough */
	__atomic_store_n(&g_m.durable_gen, 6, __ATOMIC_RELEASE);
	set_thread(0);
	dnv_ch_release_durable(&g_m, NULL, NULL);
	poll_threads();
	CU_ASSERT(host_of(b)->status == 0);
	__atomic_store_n(&g_m.durable_gen, 7, __ATOMIC_RELEASE);
	dnv_ch_release_durable(&g_m, NULL, NULL);
	poll_threads();
	CU_ASSERT(host_of(b)->status == 1);
	CU_ASSERT(g_m.pieces_inflight == 0);
	CU_ASSERT(!g_m.no_orderly);
	free(b);
	mirror_teardown();
}

static void
test_write_all_fail_and_refused(void)
{
	struct spdk_bdev_io *b;

	mirror_setup(0x3, 0x4);
	g_m.legs[2].todo = dnv_bitmap_alloc(8);
	mirror_open_ch();
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 50, 1);	/* region 3 */
	submit(b);
	poll_threads();
	CU_ASSERT(g_nios == 3);
	complete_io(0, false);
	complete_io(1, false);
	complete_io(2, true);
	CU_ASSERT(host_of(b)->status == -1);
	CU_ASSERT(g_nff == 2);
	/* step 8 reports are status only (no_exclude) */
	CU_ASSERT(g_reps[0]->no_exclude && g_reps[1]->no_exclude);
	CU_ASSERT(dnv_bitmap_test(g_m.failmark, 3));
	CU_ASSERT(dnv_bitmap_test(g_m.legs[2].todo, 3));	/* filling target re-marked */
	CU_ASSERT(g_m.no_orderly);
	check_counts_zero();
	free(b);
	reps_reset();

	/* REFUSED */
	g_m.no_orderly = false;
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 64, 1);	/* region 4 */
	submit(b);
	poll_threads();
	complete_io(0, true);
	complete_io(1, false);
	complete_io(2, true);
	CU_ASSERT(g_nreps == 1);
	reply(0, DNV_FAIL_OUTCOME_REFUSED, 0);
	poll_threads();
	CU_ASSERT(host_of(b)->status == -1);
	CU_ASSERT(dnv_bitmap_test(g_m.failmark, 4));
	CU_ASSERT(g_m.no_orderly);
	check_counts_zero();
	CU_ASSERT(g_m.pieces_inflight == 0);
	free(b);
	mirror_teardown();
}

static void
test_write_barrier_and_todo(void)
{
	struct spdk_bdev_io *b;

	mirror_setup(0x1, 0);
	g_m.legs[1].todo = dnv_bitmap_alloc(8);	/* out leg with missed map */
	g_m.legs[1].desc = g_desc[1];
	mirror_open_ch();
	g_m.buckets[1].barrier = DNV_BARRIER_COPY;
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 17, 1);	/* region 1 */
	submit(b);
	CU_ASSERT(!TAILQ_EMPTY(&mch()->park_barrier));
	check_counts_zero();
	CU_ASSERT(!dnv_bitmap_test(g_m.legs[1].todo, 1));
	spdk_delay_us(100);
	poll_threads();
	CU_ASSERT(!TAILQ_EMPTY(&mch()->park_barrier));
	g_m.buckets[1].barrier = DNV_BARRIER_NONE;
	spdk_delay_us(100);
	poll_threads();
	CU_ASSERT(TAILQ_EMPTY(&mch()->park_barrier));
	CU_ASSERT(dnv_bitmap_test(g_m.legs[1].todo, 1));
	CU_ASSERT(g_nios == 1);
	CU_ASSERT(TAILQ_FIRST(&g_ios)->leg == 0);
	complete_io(0, true);
	CU_ASSERT(host_of(b)->status == 1);
	free(b);

	/* a read goes on under a copy barrier, parks under equalize */
	g_m.buckets[1].barrier = DNV_BARRIER_COPY;
	b = host_io(SPDK_BDEV_IO_TYPE_READ, 17, 1);
	submit(b);
	CU_ASSERT(g_nios == 1);
	complete_io(0, true);
	CU_ASSERT(host_of(b)->status == 1);
	free(b);
	g_m.buckets[1].barrier = DNV_BARRIER_EQUALIZE;
	b = host_io(SPDK_BDEV_IO_TYPE_READ, 17, 1);
	submit(b);
	CU_ASSERT(g_nios == 0);
	g_m.buckets[1].barrier = DNV_BARRIER_NONE;
	spdk_delay_us(100);
	poll_threads();
	CU_ASSERT(g_nios == 1);
	complete_io(0, true);
	CU_ASSERT(host_of(b)->status == 1);
	free(b);
	check_counts_zero();
	mirror_teardown();
}

static void
test_filling_fail(void)
{
	struct spdk_bdev_io *b;

	mirror_setup(0x1, 0x2);
	g_m.legs[1].todo = dnv_bitmap_alloc(8);
	mirror_open_ch();
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 100, 1);	/* region 6 */
	submit(b);
	complete_io(1, false);
	CU_ASSERT(dnv_bitmap_test(g_m.legs[1].todo, 6));
	CU_ASSERT(host_of(b)->status == 0);
	complete_io(0, true);
	CU_ASSERT(host_of(b)->status == 1);
	CU_ASSERT(g_nreps == 0);
	free(b);
	check_counts_zero();
	mirror_teardown();
}

static void
test_read_retry(void)
{
	struct spdk_bdev_io *b;

	mirror_setup(0x3, 0);
	mirror_open_ch();
	b = host_io(SPDK_BDEV_IO_TYPE_READ, 1, 1);	/* region 0 */
	b->u.bdev.iovs[0].iov_base = NULL;
	submit(b);
	CU_ASSERT(g_nios == 1);
	CU_ASSERT(g_m.buckets[0].reads == 1);
	complete_io(-1, false);
	CU_ASSERT(g_nff == 1 && g_reps[0]->reason == DNV_FAIL_READ_ERROR && !g_reps[0]->no_exclude);
	CU_ASSERT(g_nios == 1);
	complete_io(-1, false);
	CU_ASSERT(host_of(b)->status == -1);
	CU_ASSERT(g_nff == 2);
	check_counts_zero();
	free(b);
	reps_reset();
	b = host_io(SPDK_BDEV_IO_TYPE_READ, 1, 1);
	submit(b);
	complete_io(-1, false);
	complete_io(-1, true);
	CU_ASSERT(host_of(b)->status == 1);
	CU_ASSERT(g_m.cnt.read_retries == 2);
	free(b);
	/* unverified: parked + request */
	dnv_bitmap_set_atomic(g_m.unverified, 0);
	b = host_io(SPDK_BDEV_IO_TYPE_READ, 1, 1);
	submit(b);
	CU_ASSERT(g_nios == 0 && g_neq == 1);
	check_counts_zero();
	spdk_delay_us(200000);
	poll_threads();
	CU_ASSERT(g_neq == 2);
	dnv_bitmap_clear_atomic(g_m.unverified, 0);
	spdk_delay_us(100);
	poll_threads();
	CU_ASSERT(g_nios == 1);
	complete_io(-1, true);
	CU_ASSERT(host_of(b)->status == 1);
	free(b);
	/* boundary-crossing read fails */
	b = host_io(SPDK_BDEV_IO_TYPE_READ, 15, 2);
	submit(b);
	poll_threads();
	CU_ASSERT(host_of(b)->status == -1);
	free(b);
	check_counts_zero();
	CU_ASSERT(g_m.pieces_inflight == 0);
	mirror_teardown();
}

static void
test_wz_cut(void)
{
	struct spdk_bdev_io *b;
	int n = 0;

	mirror_setup(0x3, 0);
	g_leg[1].no_unmap = true;
	mirror_open_ch();
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 10, 40);	/* regions 0..3: 6+16+16+2 */
	submit(b);
	CU_ASSERT(g_nios == 8);
	while (complete_io(-1, true)) n++;
	CU_ASSERT(n == 8);
	CU_ASSERT(host_of(b)->status == 1);
	CU_ASSERT(host_of(b)->ncompl == 1);
	free(b);
	/* big one: more pieces than the in-flight limit */
	b = host_io(SPDK_BDEV_IO_TYPE_UNMAP, 0, 128);	/* 8 regions, leg 1 has no unmap */
	submit(b);
	CU_ASSERT(g_nios == 8);
	n = 0;
	while (complete_io(-1, true)) n++;
	CU_ASSERT(n == 8);
	CU_ASSERT(host_of(b)->status == 1);
	free(b);
	/* a failing piece fails the parent */
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 0, 48);
	submit(b);
	complete_io(0, false);
	complete_io(1, false);	/* region 0 fails on both */
	while (complete_io(-1, true)) {
	}
	CU_ASSERT(host_of(b)->status == -1);
	CU_ASSERT(host_of(b)->ncompl == 1);
	free(b);
	check_counts_zero();
	CU_ASSERT(g_m.pieces_inflight == 0);
	mirror_teardown();
}

static int cbn;
static void leg_cb(struct dnv_mirror *m, uint8_t slot, void *arg) { cbn++; }

static void
test_deadline_detach(void)
{
	struct spdk_bdev_io *b;

	mirror_setup(0x3, 0);
	mirror_open_ch();
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	submit(b);
	complete_io(0, true);
	spdk_delay_us(3100000);
	poll_threads();
	CU_ASSERT(g_ndeadline == 1);
	spdk_delay_us(200000);
	poll_threads();
	CU_ASSERT(g_ndeadline == 1);
	set_thread(0);
	dnv_ch_leg_reset_done(&g_m, 1);
	spdk_delay_us(200000);
	poll_threads();
	CU_ASSERT(g_ndeadline == 2);

	/* detach leg 1 while its IO is in flight */
	set_thread(0);
	dnv_ch_detach_leg(&g_m, 1, leg_cb, NULL);
	dnv_ch_detach_leg(&g_m, 1, leg_cb, NULL);	/* a second one */
	poll_threads();
	CU_ASSERT(cbn == 0);
	CU_ASSERT(mch()->legs[1].detaching);
	complete_io(1, false);
	poll_threads();
	CU_ASSERT(cbn == 2);
	CU_ASSERT(mch()->legs[1].ch == NULL);
	CU_ASSERT(g_nreps == 1);
	reply(0, DNV_FAIL_OUTCOME_EXCLUDING, 5);
	poll_threads();
	CU_ASSERT(host_of(b)->status == 1);
	free(b);
	/* converge must not retake a detaching leg */
	spdk_delay_us(2000000);
	poll_threads();
	CU_ASSERT(mch()->legs[1].ch == NULL);
	/* re-attach */
	g_m.legs[1].ch_detaching = false;
	dnv_ch_attach_leg(&g_m, 1, leg_cb, NULL);
	poll_threads();
	CU_ASSERT(cbn == 3);
	CU_ASSERT(mch()->legs[1].ch != NULL);
	mirror_teardown();
}

static void
test_nochannel_enomem(void)
{
	struct spdk_bdev_io *b;

	mirror_setup(0x3, 0);
	g_leg[1].fail_get_ch = true;
	mirror_open_ch();
	CU_ASSERT(mch()->legs[1].ch == NULL);
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	submit(b);
	CU_ASSERT(g_nios == 1);
	poll_threads();
	complete_io(0, true);
	CU_ASSERT(g_nreps == 1 && g_reps[0]->reason == DNV_FAIL_NO_CHANNEL);
	reply(0, DNV_FAIL_OUTCOME_EXCLUDING, 5);
	poll_threads();
	CU_ASSERT(host_of(b)->status == 1);
	free(b);
	/* read never picks it */
	b = host_io(SPDK_BDEV_IO_TYPE_READ, 0, 1);
	submit(b);
	CU_ASSERT(TAILQ_FIRST(&g_ios)->leg == 0);
	complete_io(0, true);
	free(b);
	/* channel retried after 1s */
	g_leg[1].fail_get_ch = false;
	spdk_delay_us(1100000);
	poll_threads();
	CU_ASSERT(mch()->legs[1].ch != NULL);
	/* ENOMEM */
	g_enomem_next = 1;
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	submit(b);
	CU_ASSERT(g_wait != NULL);
	CU_ASSERT(g_nios == 1);
	struct spdk_bdev_io_wait_entry *w = g_wait;
	g_wait = NULL;
	w->cb_fn(w->cb_arg);
	CU_ASSERT(g_nios == 2);
	complete_io(-1, true);
	complete_io(-1, true);
	CU_ASSERT(host_of(b)->status == 1);
	free(b);
	check_counts_zero();
	mirror_teardown();
}

static void
test_reset_freeze(void)
{
	struct spdk_bdev_io *b, *r, *b2;

	mirror_setup(0x3, 0);
	mirror_open_ch();
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	submit(b);
	r = host_io(SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	submit(r);
	poll_threads();
	CU_ASSERT(host_of(r)->status == 0);
	complete_io(-1, true);
	complete_io(-1, true);
	CU_ASSERT(host_of(b)->status == 1);
	spdk_delay_us(2000);
	poll_threads();
	CU_ASSERT(host_of(r)->status == 1);
	free(r);
	free(b);
	/* freeze: parked IO failed, new IO failed, writes refused */
	g_m.buckets[0].barrier = DNV_BARRIER_COPY;
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	submit(b);
	b2 = host_io(SPDK_BDEV_IO_TYPE_WRITE, 20, 1);
	submit(b2);
	poll_threads();
	CU_ASSERT(g_nios == 2);
	g_m.run_state = DNV_RUN_FROZEN;
	spdk_delay_us(100);
	poll_threads();
	CU_ASSERT(host_of(b)->status == -1);
	complete_io(-1, true);
	complete_io(-1, true);
	CU_ASSERT(host_of(b2)->status == -1);	/* result ignored */
	free(b); free(b2);
	b = host_io(SPDK_BDEV_IO_TYPE_READ, 0, 1);
	submit(b);
	poll_threads();
	CU_ASSERT(host_of(b)->status == -1);
	free(b);
	check_counts_zero();
	CU_ASSERT(g_m.pieces_inflight == 0);
	g_m.buckets[0].barrier = 0;
	mirror_teardown();
}

/*
 * A leg detach with a host read in flight. The detach finishes when
 * n_inflight reaches 0, which is before the read's callback runs; that
 * callback must still find its own n_reads count (zeroing it at the detach
 * would make the callback's decrement underflow: an assert abort in a debug
 * build).
 */
static void
test_detach_read_inflight(void)
{
	struct spdk_bdev_io *b;

	mirror_setup(0x3, 0);
	mirror_open_ch();
	cbn = 0;

	/* (a) the read succeeds after the detach started */
	b = host_io(SPDK_BDEV_IO_TYPE_READ, 1, 1);	/* region 0: leg 0 first */
	submit(b);
	CU_ASSERT(g_nios == 1 && TAILQ_FIRST(&g_ios)->leg == 0);
	CU_ASSERT(mch()->legs[0].n_reads == 1 && mch()->legs[0].n_inflight == 1);
	set_thread(0);
	dnv_ch_detach_leg(&g_m, 0, leg_cb, NULL);
	poll_threads();
	CU_ASSERT(cbn == 0);
	CU_ASSERT(mch()->legs[0].detaching);
	set_thread(0);
	complete_io(0, true);
	CU_ASSERT(host_of(b)->status == 1);
	CU_ASSERT(mch()->legs[0].n_reads == 0);
	poll_threads();
	CU_ASSERT(cbn == 1);
	CU_ASSERT(mch()->legs[0].ch == NULL && !mch()->legs[0].detaching);
	CU_ASSERT(mch()->legs[0].n_reads == 0 && mch()->legs[0].n_inflight == 0);
	free(b);
	check_counts_zero();

	/* (b) re-attach; the read fails after the detach started: reported,
	 * retried on the other healthy leg, counts balanced on both */
	g_m.legs[0].ch_detaching = false;
	set_thread(0);
	dnv_ch_attach_leg(&g_m, 0, leg_cb, NULL);
	poll_threads();
	CU_ASSERT(cbn == 2 && mch()->legs[0].ch != NULL);
	b = host_io(SPDK_BDEV_IO_TYPE_READ, 1, 1);
	submit(b);
	CU_ASSERT(g_nios == 1 && TAILQ_FIRST(&g_ios)->leg == 0);
	set_thread(0);
	dnv_ch_detach_leg(&g_m, 0, leg_cb, NULL);
	poll_threads();
	set_thread(0);
	complete_io(0, false);
	CU_ASSERT(g_nff == 1 && g_reps[0]->slot == 0 && g_reps[0]->reason == DNV_FAIL_READ_ERROR);
	CU_ASSERT(g_nios == 1 && TAILQ_FIRST(&g_ios)->leg == 1);
	CU_ASSERT(mch()->legs[0].n_reads == 0 && mch()->legs[1].n_reads == 1);
	poll_threads();
	CU_ASSERT(cbn == 3 && mch()->legs[0].ch == NULL);
	set_thread(0);
	complete_io(1, true);
	CU_ASSERT(host_of(b)->status == 1);
	CU_ASSERT(mch()->legs[0].n_reads == 0 && mch()->legs[1].n_reads == 0);
	free(b);
	check_counts_zero();
	CU_ASSERT(g_m.pieces_inflight == 0);
	mirror_teardown();
}

/*
 * The same, io_wait path: a host read waits for a bdev_io (ENOMEM)
 * while its leg detaches. The wait callback fails it (the leg is detaching),
 * which lets the detach finish at once while the read's callback is only
 * delivered later by message; that callback must still find its count. The
 * read is then retried on the other healthy leg.
 */
static void
test_detach_read_io_wait(void)
{
	struct spdk_bdev_io *b;
	struct spdk_bdev_io_wait_entry *w;

	mirror_setup(0x3, 0);
	mirror_open_ch();
	cbn = 0;
	g_enomem_next = 1;
	b = host_io(SPDK_BDEV_IO_TYPE_READ, 1, 1);	/* region 0: leg 0 first */
	submit(b);
	CU_ASSERT(g_wait != NULL);
	CU_ASSERT(g_nios == 0);
	CU_ASSERT(mch()->legs[0].n_reads == 1 && mch()->legs[0].n_inflight == 1);
	set_thread(0);
	dnv_ch_detach_leg(&g_m, 0, leg_cb, NULL);
	poll_threads();
	/* the waiting read is counted in n_inflight: the detach waits for it */
	CU_ASSERT(cbn == 0 && mch()->legs[0].detaching);
	w = g_wait;
	g_wait = NULL;
	set_thread(0);
	w->cb_fn(w->cb_arg);
	/* the detach can finish now; the read's failure comes by message */
	CU_ASSERT(mch()->legs[0].n_inflight == 0);
	CU_ASSERT(mch()->legs[0].n_reads == 1);
	CU_ASSERT(host_of(b)->status == 0);
	poll_threads();
	CU_ASSERT(cbn == 1 && mch()->legs[0].ch == NULL);
	CU_ASSERT(mch()->legs[0].n_reads == 0);
	CU_ASSERT(g_nios == 1 && TAILQ_FIRST(&g_ios)->leg == 1);
	CU_ASSERT(mch()->legs[1].n_reads == 1);
	set_thread(0);
	complete_io(1, true);
	CU_ASSERT(host_of(b)->status == 1);
	CU_ASSERT(mch()->legs[1].n_reads == 0);
	free(b);
	check_counts_zero();
	CU_ASSERT(g_m.pieces_inflight == 0);
	mirror_teardown();
}

/*
 * DESIGN 5.5: a reset from above waits until the mirror's IO in flight has
 * ended in every run state; it never completes early because the mirror is
 * frozen or deleting. The wait is bounded: in-flight leg IO ends (deadline),
 * parked pieces fail at once.
 */
static void
test_reset_waits_when_frozen(void)
{
	struct spdk_bdev_io *b, *b2, *r;

	/* (a) frozen with a write's leg IO in flight */
	mirror_setup(0x3, 0);
	mirror_open_ch();
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	submit(b);
	poll_threads();
	CU_ASSERT(g_nios == 2);
	g_m.run_state = DNV_RUN_FROZEN;
	r = host_io(SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	submit(r);
	poll_threads();
	CU_ASSERT(host_of(r)->status == 0);	/* not at once */
	set_thread(0);
	complete_io(-1, true);
	spdk_delay_us(2000);
	poll_threads();
	CU_ASSERT(host_of(r)->status == 0);	/* one leg IO still in flight */
	CU_ASSERT(host_of(b)->status == 0);
	set_thread(0);
	complete_io(-1, true);
	CU_ASSERT(host_of(b)->status == -1);	/* frozen: result ignored */
	CU_ASSERT(g_m.pieces_inflight == 0);
	spdk_delay_us(2000);
	poll_threads();
	CU_ASSERT(host_of(r)->status == 1 && host_of(r)->ncompl == 1);
	free(r);
	free(b);
	check_counts_zero();
	mirror_teardown();

	/* (b) deleting, with one parked write and one write in flight: the
	 * parked one fails at once, the reset ends after the leg IO ended */
	mirror_setup(0x3, 0);
	mirror_open_ch();
	g_m.buckets[0].barrier = DNV_BARRIER_COPY;
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 0, 1);	/* region 0: parks */
	submit(b);
	b2 = host_io(SPDK_BDEV_IO_TYPE_WRITE, 20, 1);	/* region 1: in flight */
	submit(b2);
	poll_threads();
	CU_ASSERT(!TAILQ_EMPTY(&mch()->park_barrier));
	CU_ASSERT(g_nios == 2);
	g_m.run_state = DNV_RUN_DELETING;
	r = host_io(SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	submit(r);
	CU_ASSERT(host_of(r)->status == 0);
	spdk_delay_us(2000);
	poll_threads();
	CU_ASSERT(host_of(b)->status == -1);	/* the parked write failed */
	CU_ASSERT(host_of(r)->status == 0);	/* b2's leg IO still in flight */
	set_thread(0);
	complete_io(-1, true);
	complete_io(-1, true);
	CU_ASSERT(host_of(b2)->status == -1);
	spdk_delay_us(2000);
	poll_threads();
	CU_ASSERT(host_of(r)->status == 1 && host_of(r)->ncompl == 1);
	free(r);
	free(b);
	free(b2);
	check_counts_zero();
	CU_ASSERT(g_m.pieces_inflight == 0);
	g_m.buckets[0].barrier = 0;
	mirror_teardown();
}

/* The leg descriptor's RELEASE/ACQUIRE publication (io.c side): a slot whose
 * ch_detaching was never set takes its leg channel once the owner published
 * desc; channels read desc through dnv_leg_desc (ACQUIRE). */
static void
test_leg_take_new_slot(void)
{
	struct spdk_bdev_io *b;

	mirror_setup(0x1, 0);
	mirror_open_ch();
	CU_ASSERT(mch()->legs[2].ch == NULL);
	/* the owner installs a leg in empty slot 2 (ch_detaching never set) */
	__atomic_store_n(&g_m.legs[2].desc, g_desc[2], __ATOMIC_RELEASE);
	g_m.legs[2].bdev = &g_leg[2].bdev;
	spdk_delay_us(1100000);
	poll_threads();
	CU_ASSERT(mch()->legs[2].ch != NULL);	/* taken by the 5.9 retry */
	CU_ASSERT(dnv_leg_desc(&g_m, 2) == g_desc[2]);
	/* a write as a filling target reaches it */
	__atomic_store_n(&g_m.legset, DNV_LS_MAKE(0x1, 0x4, 5), __ATOMIC_RELEASE);
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	submit(b);
	CU_ASSERT(g_nios == 2);
	set_thread(0);
	complete_io(-1, true);
	complete_io(-1, true);
	CU_ASSERT(host_of(b)->status == 1);
	free(b);
	check_counts_zero();
	mirror_teardown();
}

static void
test_epoch_parity(void)
{
	struct spdk_bdev_io *b;

	mirror_setup(0x3, 0);
	mirror_open_ch();
	g_m.epoch = 3;
	b = host_io(SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	submit(b);
	CU_ASSERT(g_m.epoch_count[1] == 1 && g_m.epoch_count[0] == 0);
	g_m.epoch = 4;	/* owner flipped: old parity must drain */
	complete_io(-1, true);
	CU_ASSERT(g_m.epoch_count[1] == 1);
	complete_io(-1, true);
	CU_ASSERT(g_m.epoch_count[1] == 0);
	CU_ASSERT(host_of(b)->status == 1);
	free(b);
	mirror_teardown();
}


static void
test_two_threads(void)
{
	struct spdk_bdev_io *b0, *b1;
	struct spdk_io_channel *ch1;
	struct dnv_mirror_channel *c1;

	mirror_setup(0x3, 0);
	mirror_open_ch();
	set_thread(1);
	ch1 = spdk_get_io_channel(&g_m);
	c1 = spdk_io_channel_get_ctx(ch1);
	/* thread 1: partial failure, waits for durable gen 9 */
	b1 = host_io(SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	set_thread(1);
	dnv_io_submit_request(ch1, b1);
	set_thread(1);
	complete_io(0, true);
	complete_io(1, false);
	CU_ASSERT(g_nreps == 1);
	reply(0, DNV_FAIL_OUTCOME_EXCLUDING, 9);
	poll_threads();
	CU_ASSERT(!TAILQ_EMPTY(&c1->park_durable));
	/* thread 0: a write in flight on leg 1 while leg 1 detaches */
	b0 = host_io(SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	submit(b0);
	set_thread(0);
	dnv_ch_detach_leg(&g_m, 1, leg_cb, NULL);
	cbn = 0;
	poll_threads();
	CU_ASSERT(cbn == 0);
	CU_ASSERT(c1->legs[1].ch != NULL);	/* visited serially: thread 0 first */
	CU_ASSERT(mch()->legs[1].detaching);
	set_thread(0);
	complete_io(1, true);
	poll_threads();
	CU_ASSERT(cbn == 1);
	CU_ASSERT(c1->legs[1].ch == NULL && mch()->legs[1].ch == NULL);
	set_thread(0);
	complete_io(0, true);
	CU_ASSERT(host_of(b0)->status == 1);
	/* durable reaches 9: released by the visit on thread 1 */
	__atomic_store_n(&g_m.durable_gen, 9, __ATOMIC_RELEASE);
	set_thread(0);
	dnv_ch_release_durable(&g_m, NULL, NULL);
	poll_threads();
	CU_ASSERT(host_of(b1)->status == 1);
	free(b0); free(b1);
	reps_reset();

	/* freeze with a piece waiting for its reply: failed only after the reply */
	g_m.legs[1].ch_detaching = false;
	dnv_ch_attach_leg(&g_m, 1, leg_cb, NULL);
	poll_threads();
	b1 = host_io(SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	set_thread(1);
	dnv_io_submit_request(ch1, b1);
	set_thread(1);
	complete_io(0, true);
	complete_io(1, false);
	CU_ASSERT(g_nreps == 1);
	g_m.run_state = DNV_RUN_FROZEN;
	set_thread(0);
	dnv_ch_fail_parked(&g_m, NULL, NULL);
	poll_threads();
	CU_ASSERT(host_of(b1)->status == 0);
	CU_ASSERT(g_m.buckets[0].writes == 1);
	reply(0, DNV_FAIL_OUTCOME_REFUSED, 0);
	poll_threads();
	CU_ASSERT(host_of(b1)->status == -1);
	CU_ASSERT(!dnv_bitmap_test(g_m.failmark, 0));
	check_counts_zero();
	CU_ASSERT(g_m.pieces_inflight == 0);
	free(b1);
	set_thread(1);
	spdk_put_io_channel(ch1);
	poll_threads();
	mirror_teardown();
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;

	for (int i = 0; i < NLEG; i++) g_desc[i] = (struct spdk_bdev_desc *)(uintptr_t)(0x1000 + i * 16);
	CU_initialize_registry();
	suite = CU_add_suite("io", NULL, NULL);
	CU_ADD_TEST(suite, test_write_ok);
	CU_ADD_TEST(suite, test_write_partial);
	CU_ADD_TEST(suite, test_write_all_fail_and_refused);
	CU_ADD_TEST(suite, test_write_barrier_and_todo);
	CU_ADD_TEST(suite, test_filling_fail);
	CU_ADD_TEST(suite, test_read_retry);
	CU_ADD_TEST(suite, test_wz_cut);
	CU_ADD_TEST(suite, test_deadline_detach);
	CU_ADD_TEST(suite, test_nochannel_enomem);
	CU_ADD_TEST(suite, test_reset_freeze);
	CU_ADD_TEST(suite, test_detach_read_inflight);
	CU_ADD_TEST(suite, test_detach_read_io_wait);
	CU_ADD_TEST(suite, test_reset_waits_when_frozen);
	CU_ADD_TEST(suite, test_leg_take_new_slot);
	CU_ADD_TEST(suite, test_epoch_parity);
	CU_ADD_TEST(suite, test_two_threads);

	allocate_threads(2);
	set_thread(0);
	for (int i = 0; i < NLEG; i++) {
		spdk_io_device_register(&g_leg[i].devtag, fake_ch_create, fake_ch_destroy, 8, "leg");
	}
	nfail = spdk_ut_run_tests(argc, argv, NULL);
	set_thread(0);
	for (int i = 0; i < NLEG; i++) spdk_io_device_unregister(&g_leg[i].devtag, NULL);
	poll_threads();
	free_threads();
	return nfail;
}
