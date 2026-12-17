/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of module/dnv_concat_io.c (concat/design/DESIGN.md 10, rows 1,
 * 3-8 and 16) on SPDK's simulated threads: thread 0 is the app thread,
 * threads 1 to 3 hold concat channels. The concat is built by hand (the
 * module's dnv_concat.c is not linked); its members are fake bdevs whose IO
 * the test completes with chosen statuses (concat_ut_fakes.h). Run with
 * "make unit-run" or "make UT=concat_io_ut unit-run".
 */
#include "spdk_internal/cunit.h"
#include "spdk_internal/mock.h"
#include "common/lib/ut_multithread.c"

#include "dnv_concat_io.c"

SPDK_LOG_REGISTER_COMPONENT(dnv_concat)

#include "concat_ut_fakes.h"

static struct dnv_concat *g_c;
static struct fake_member *g_m[8];
static struct spdk_io_channel *g_ch[UT_NTHREADS];

static void
ut_event_cb(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
}

/* A concat of n members of the given sizes (blocks), alignment 8 blocks,
 * every member present and open for writing on thread 0. */
static void
io_setup(uint32_t n, const uint64_t *blocks)
{
	struct dnv_concat_member *m;
	struct spdk_bdev_desc *desc;
	uint64_t off = 0;
	char name[16];
	uint32_t i;

	g_c = calloc(1, sizeof(*g_c));
	SPDK_CU_ASSERT_FATAL(g_c != NULL);
	g_c->name = strdup("c0");
	g_c->block_size = UT_BS;
	g_c->align_blocks = 8;
	TAILQ_INIT(&g_c->ops);
	TAILQ_INIT(&g_c->delete_waiters);
	for (i = 0; i < n; i++) {
		snprintf(name, sizeof(name), "m%u", i);
		g_m[i] = fm_new(name, blocks[i]);
		set_thread(0);
		SPDK_CU_ASSERT_FATAL(spdk_bdev_open_ext(name, true, ut_event_cb, NULL, &desc) == 0);
		m = &g_c->members[i];
		m->c = g_c;
		m->index = i;
		m->desc = desc;
		m->bdev = &g_m[i]->bdev;
		m->name = strdup(name);
		m->offset_blocks = off;
		m->num_blocks = blocks[i];
		off += blocks[i];
		dnv_concat_set_mstate(m, DNV_CONCAT_PRESENT);
	}
	g_c->size_blocks = off;
	__atomic_store_n(&g_c->count, n, __ATOMIC_RELEASE);
	g_c->bdev.name = g_c->name;
	g_c->bdev.blocklen = UT_BS;
	g_c->bdev.blockcnt = off;
	g_c->bdev.ctxt = g_c;
	set_thread(0);
	spdk_io_device_register(g_c, dnv_concat_ch_create, dnv_concat_ch_destroy,
				sizeof(struct dnv_concat_channel), "c0");
}

static struct spdk_io_channel *
io_get_ch(int t)
{
	set_thread(t);
	g_ch[t] = spdk_get_io_channel(g_c);
	SPDK_CU_ASSERT_FATAL(g_ch[t] != NULL);
	return g_ch[t];
}

static struct dnv_concat_channel *
cch(int t)
{
	return spdk_io_channel_get_ctx(g_ch[t]);
}

static void
io_teardown(void)
{
	uint32_t i;
	int t;

	for (t = 0; t < UT_NTHREADS; t++) {
		if (g_ch[t] != NULL) {
			set_thread(t);
			spdk_put_io_channel(g_ch[t]);
			g_ch[t] = NULL;
		}
	}
	poll_threads();
	set_thread(0);
	spdk_io_device_unregister(g_c, NULL);
	poll_threads();
	for (i = 0; i < DNV_CONCAT_MAX_MEMBERS; i++) {
		if (g_c->members[i].desc != NULL) {
			spdk_bdev_close(g_c->members[i].desc);
		}
		free(g_c->members[i].name);
	}
	CU_ASSERT(TAILQ_EMPTY(&g_fios));
	CU_ASSERT(g_nwaits == 0);
	free(g_c->name);
	free(g_c);
	g_c = NULL;
	fm_free_all();
}

/* Submit on thread t a host IO of the concat. */
static struct spdk_bdev_io *
io_submit(int t, int type, uint64_t off, uint64_t num)
{
	struct spdk_bdev_io *b = host_io(&g_c->bdev, type, off, num);

	host_submit(t, g_ch[t], b);
	return b;
}

static void
check_inflight_zero(void)
{
	uint32_t s;
	int t;

	for (t = 0; t < UT_NTHREADS; t++) {
		if (g_ch[t] == NULL) {
			continue;
		}
		for (s = 0; s < DNV_CONCAT_MAX_MEMBERS; s++) {
			CU_ASSERT(cch(t)->m[s].inflight == 0);
		}
	}
}

/* ------------------------------------------------------------------ */
/* 1. lookup                                                           */
/* ------------------------------------------------------------------ */

static void
test_lookup(void)
{
	static const uint32_t counts[] = { 1, 2, 7, 256 };
	struct dnv_concat *c = calloc(1, sizeof(*c));
	uint64_t off, num;
	uint32_t k, i, n;

	SPDK_CU_ASSERT_FATAL(c != NULL);
	CU_ASSERT(dnv_concat_lookup(c, 0, 0) == 0);
	for (k = 0; k < SPDK_COUNTOF(counts); k++) {
		n = counts[k];
		off = 0;
		for (i = 0; i < n; i++) {
			/* Mixed sizes: 8 to 40 blocks. */
			num = 8 * (1 + (i * 7) % 5);
			c->members[i].offset_blocks = off;
			c->members[i].num_blocks = num;
			off += num;
		}
		for (i = 0; i < n; i++) {
			CU_ASSERT(dnv_concat_lookup(c, n, c->members[i].offset_blocks) == i);
			CU_ASSERT(dnv_concat_lookup(c, n, c->members[i].offset_blocks +
						    c->members[i].num_blocks - 1) == i);
		}
		CU_ASSERT(dnv_concat_lookup(c, n, off) == n);
		CU_ASSERT(dnv_concat_lookup(c, n, UINT64_MAX) == n);
		/* Fewer published slots than filled ones: only the first n count. */
		if (n > 1) {
			CU_ASSERT(dnv_concat_lookup(c, n - 1, c->members[n - 1].offset_blocks) == n - 1);
		}
	}
	free(c);
}

/* ------------------------------------------------------------------ */
/* 3. rw status                                                        */
/* ------------------------------------------------------------------ */

static void
test_rw_status(void)
{
	static const uint64_t sizes[] = { 8, 16, 8 };
	static const struct {
		int status, a, b;
	} cases[] = {
		{ SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC, SPDK_NVME_SC_CAPACITY_EXCEEDED },
		{ SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_MEDIA_ERROR, SPDK_NVME_SC_UNRECOVERED_READ_ERROR },
		{ SPDK_BDEV_IO_STATUS_ABORTED, 0, 0 },
		{ SPDK_BDEV_IO_STATUS_AIO_ERROR, -ENOSPC, 0 },
		{ SPDK_BDEV_IO_STATUS_SCSI_ERROR, SPDK_SCSI_STATUS_CHECK_CONDITION, SPDK_SCSI_SENSE_MEDIUM_ERROR },
		{ SPDK_BDEV_IO_STATUS_FAILED, 0, 0 },
	};
	struct dnv_concat_member *m2;
	struct spdk_bdev_io *b, *b2;
	struct fake_io *f;
	uint64_t le;
	uint32_t k;

	io_setup(3, sizes);
	io_get_ch(1);
	io_get_ch(2);
	m2 = &g_c->members[2];

	/* Concat block 11 is block 3 of member 1. */
	b = io_submit(1, SPDK_BDEV_IO_TYPE_WRITE, 11, 2);
	f = fio_find(NULL, -1);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->fm == g_m[1] && f->op == FOP_WRITE && f->off == 3 && f->num == 2 && f->thread == 1);
	CU_ASSERT(cch(1)->m[1].inflight == 1);
	CU_ASSERT(host_of(b)->ncompl == 0);
	/* The same on another thread at the same time. */
	b2 = io_submit(2, SPDK_BDEV_IO_TYPE_READ, 0, 8);
	f = fio_find(g_m[0], FOP_READ);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 0 && f->num == 8 && f->thread == 2);
	fio_ok(fio_find(g_m[1], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS && host_of(b)->thread == 1);
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(host_of(b2)->status == SPDK_BDEV_IO_STATUS_SUCCESS && host_of(b2)->thread == 2);
	check_inflight_zero();
	free(b);
	free(b2);

	/* Every failure passes up as it is, with its detail (DESIGN 1.6, 4.2). */
	for (k = 0; k < SPDK_COUNTOF(cases); k++) {
		b = io_submit(1, k % 2 ? SPDK_BDEV_IO_TYPE_READ : SPDK_BDEV_IO_TYPE_WRITE, 24, 1);
		f = fio_find(g_m[2], -1);
		SPDK_CU_ASSERT_FATAL(f != NULL);
		CU_ASSERT(f->off == 0 && f->num == 1);
		fio_complete(f, cases[k].status, cases[k].a, cases[k].b);
		CU_ASSERT(host_of(b)->ncompl == 1);
		CU_ASSERT(host_of(b)->status == cases[k].status);
		le = dnv_concat_stat_get(&m2->last_error);
		CU_ASSERT(dnv_concat_err_status(le) == cases[k].status);
		switch (cases[k].status) {
		case SPDK_BDEV_IO_STATUS_NVME_ERROR:
			CU_ASSERT(b->internal.error.nvme.sct == (uint32_t)cases[k].a);
			CU_ASSERT(b->internal.error.nvme.sc == (uint32_t)cases[k].b);
			CU_ASSERT(b->internal.error.nvme.cdw0 == 0x1234);
			CU_ASSERT(dnv_concat_err_byte(le, 1) == (uint32_t)cases[k].a);
			CU_ASSERT(dnv_concat_err_byte(le, 2) == (uint32_t)cases[k].b);
			CU_ASSERT(dnv_concat_err_high(le) == 0x1234);
			break;
		case SPDK_BDEV_IO_STATUS_AIO_ERROR:
			CU_ASSERT(b->internal.error.aio_result == cases[k].a);
			CU_ASSERT((int32_t)dnv_concat_err_high(le) == cases[k].a);
			break;
		case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
			CU_ASSERT(b->internal.error.scsi.sc == (uint8_t)cases[k].a);
			CU_ASSERT(b->internal.error.scsi.sk == (uint8_t)cases[k].b);
			CU_ASSERT(b->internal.error.scsi.asc == 0x11 && b->internal.error.scsi.ascq == 0x22);
			CU_ASSERT(dnv_concat_err_byte(le, 1) == (uint32_t)cases[k].a);
			CU_ASSERT(dnv_concat_err_byte(le, 4) == 0x22);
			break;
		default:
			break;
		}
		CU_ASSERT(dnv_concat_stat_get(&m2->errors) == k + 1);
		/* The member stays present (DESIGN 8). */
		CU_ASSERT(dnv_concat_mstate(m2) == DNV_CONCAT_PRESENT);
		free(b);
	}
	CU_ASSERT(dnv_concat_stat_get(&m2->refused) == 0);
	CU_ASSERT(dnv_concat_stat_get(&g_c->members[1].errors) == 0);

	/* A read without a buffer gets one first. */
	b = host_io(&g_c->bdev, SPDK_BDEV_IO_TYPE_READ, 16, 2);
	host_of(b)->iov.iov_base = NULL;
	host_submit(1, g_ch[1], b);
	CU_ASSERT(host_of(b)->got_buf);
	f = fio_find(g_m[1], FOP_READ);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 8 && f->num == 2);
	fio_ok(f);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);
	check_inflight_zero();
	io_teardown();
}

/* ------------------------------------------------------------------ */
/* 4. rw crossing                                                      */
/* ------------------------------------------------------------------ */

static void
test_rw_crossing(void)
{
	static const uint64_t sizes[] = { 8, 16, 8 };
	static const struct {
		int type;
		uint64_t off, num;
	} cases[] = {
		{ SPDK_BDEV_IO_TYPE_READ, 6, 4 },	/* member 0 into member 1 */
		{ SPDK_BDEV_IO_TYPE_WRITE, 20, 8 },	/* member 1 into member 2 */
		{ SPDK_BDEV_IO_TYPE_WRITE, 30, 4 },	/* past the end */
		{ SPDK_BDEV_IO_TYPE_READ, 40, 1 },	/* in no member */
	};
	struct spdk_bdev_io *b;
	uint32_t k, s;

	io_setup(3, sizes);
	io_get_ch(1);
	for (k = 0; k < SPDK_COUNTOF(cases); k++) {
		b = io_submit(1, cases[k].type, cases[k].off, cases[k].num);
		CU_ASSERT(host_of(b)->ncompl == 1);
		CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
		CU_ASSERT(g_nfios == 0);
		free(b);
	}
	for (s = 0; s < 3; s++) {
		CU_ASSERT(dnv_concat_stat_get(&g_c->members[s].refused) == 0);
	}
	check_inflight_zero();
	io_teardown();
}

/* ------------------------------------------------------------------ */
/* 5. Unmap and Write Zeroes cut per member                            */
/* ------------------------------------------------------------------ */

static void
test_cut(void)
{
	static const uint64_t sizes[] = { 8, 16, 8 };
	static const int types[] = { SPDK_BDEV_IO_TYPE_UNMAP, SPDK_BDEV_IO_TYPE_WRITE_ZEROES };
	struct spdk_bdev_io *b;
	struct fake_io *f0, *f1, *f2;
	uint32_t k, s;
	int op, runs;

	io_setup(3, sizes);
	io_get_ch(1);

	for (k = 0; k < SPDK_COUNTOF(types); k++) {
		op = types[k] == SPDK_BDEV_IO_TYPE_UNMAP ? FOP_UNMAP : FOP_WZ;
		/* Blocks 4..27: 4 of member 0, all 16 of member 1, 4 of member 2. */
		b = io_submit(1, types[k], 4, 24);
		CU_ASSERT(g_nfios == 3);
		CU_ASSERT(fio_count(NULL, op) == 3);
		f0 = fio_find(g_m[0], op);
		f1 = fio_find(g_m[1], op);
		f2 = fio_find(g_m[2], op);
		SPDK_CU_ASSERT_FATAL(f0 != NULL && f1 != NULL && f2 != NULL);
		CU_ASSERT(f0->off == 4 && f0->num == 4);
		CU_ASSERT(f1->off == 0 && f1->num == 16);
		CU_ASSERT(f2->off == 0 && f2->num == 4);
		for (s = 0; s < 3; s++) {
			CU_ASSERT(cch(1)->m[s].inflight == 1);
			CU_ASSERT(dnv_concat_stat_get(op == FOP_UNMAP ? &g_c->members[s].unmaps :
						      &g_c->members[s].write_zeroes) == 1);
		}
		/* It ends after the last piece, in any order. */
		fio_ok(f2);
		fio_ok(f0);
		CU_ASSERT(host_of(b)->ncompl == 0);
		fio_ok(f1);
		CU_ASSERT(host_of(b)->ncompl == 1);
		CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
		check_inflight_zero();
		free(b);
	}

	/* A range inside one member: one piece. */
	b = io_submit(1, SPDK_BDEV_IO_TYPE_UNMAP, 10, 4);
	CU_ASSERT(g_nfios == 1);
	f1 = fio_find(g_m[1], FOP_UNMAP);
	SPDK_CU_ASSERT_FATAL(f1 != NULL);
	CU_ASSERT(f1->off == 2 && f1->num == 4);
	fio_ok(f1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);

	/* The first failure in completion order wins, with its detail; a later
	 * failure does not change it. */
	b = io_submit(1, SPDK_BDEV_IO_TYPE_UNMAP, 4, 24);
	fio_complete(fio_find(g_m[2], -1), SPDK_BDEV_IO_STATUS_AIO_ERROR, -EIO, 0);
	fio_complete(fio_find(g_m[1], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC,
		     SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(host_of(b)->ncompl == 0);
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(host_of(b)->ncompl == 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_AIO_ERROR);
	CU_ASSERT(b->internal.error.aio_result == -EIO);
	CU_ASSERT(dnv_concat_stat_get(&g_c->members[1].errors) == 1);
	CU_ASSERT(dnv_concat_stat_get(&g_c->members[2].errors) == 1);
	CU_ASSERT(dnv_concat_err_status(dnv_concat_stat_get(&g_c->members[1].last_error)) ==
		  SPDK_BDEV_IO_STATUS_NVME_ERROR);
	free(b);

	b = io_submit(1, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 4, 24);
	fio_complete(fio_find(g_m[1], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_MEDIA_ERROR,
		     SPDK_NVME_SC_UNRECOVERED_READ_ERROR);
	fio_complete(fio_find(g_m[0], -1), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	fio_complete(fio_find(g_m[2], -1), SPDK_BDEV_IO_STATUS_AIO_ERROR, -EIO, 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_NVME_ERROR);
	CU_ASSERT(b->internal.error.nvme.sct == SPDK_NVME_SCT_MEDIA_ERROR);
	CU_ASSERT(b->internal.error.nvme.sc == SPDK_NVME_SC_UNRECOVERED_READ_ERROR);
	CU_ASSERT(b->internal.error.nvme.cdw0 == 0x1234);
	free(b);
	check_inflight_zero();

	/* None is sent after a failure: member 1 is short of memory, member 0
	 * fails meanwhile. Freeing member 0's IO runs the retry at once, on
	 * that call stack, as SPDK does (the fake's spdk_bdev_free_io); the
	 * retry sends nothing more, and the parent completes once (the fake
	 * checks), with member 0's status. */
	g_m[1]->enomem = 1;
	b = io_submit(1, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 4, 24);
	CU_ASSERT(g_nfios == 1 && g_nwaits == 1);
	CU_ASSERT(cch(1)->m[1].inflight == 1);
	runs = g_wait_runs;
	fio_complete(fio_find(g_m[0], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_MEDIA_ERROR,
		     SPDK_NVME_SC_UNRECOVERED_READ_ERROR);
	CU_ASSERT(g_wait_runs == runs + 1 && g_nwaits == 0);
	CU_ASSERT(g_nfios == 0);
	CU_ASSERT(host_of(b)->ncompl == 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_NVME_ERROR);
	CU_ASSERT(b->internal.error.nvme.sct == SPDK_NVME_SCT_MEDIA_ERROR);
	check_inflight_zero();
	free(b);

	/* A removed member in the range: the concat fails its piece itself
	 * (the first failure) and sends nothing after it. */
	dnv_concat_set_mstate(&g_c->members[1], DNV_CONCAT_REMOVED);
	b = io_submit(1, SPDK_BDEV_IO_TYPE_UNMAP, 4, 24);
	CU_ASSERT(g_nfios == 1);
	CU_ASSERT(fio_find(g_m[0], FOP_UNMAP) != NULL);
	CU_ASSERT(dnv_concat_stat_get(&g_c->members[1].refused) == 1);
	CU_ASSERT(host_of(b)->ncompl == 0);
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	free(b);
	/* A range in the other members still works. */
	b = io_submit(1, SPDK_BDEV_IO_TYPE_UNMAP, 24, 8);
	fio_ok(fio_find(g_m[2], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);
	check_inflight_zero();
	io_teardown();
}

/* ------------------------------------------------------------------ */
/* 6. nomem                                                            */
/* ------------------------------------------------------------------ */

static void
test_nomem(void)
{
	static const uint64_t sizes[] = { 8, 8 };
	struct spdk_bdev_io *b, *b2;
	struct fake_io *f;
	uint64_t refused;
	uint32_t k;

	io_setup(2, sizes);
	io_get_ch(1);

	/* -ENOMEM: io_wait on that member (checked by the fake), count held. */
	g_m[1]->enomem = 1;
	b = io_submit(1, SPDK_BDEV_IO_TYPE_WRITE, 9, 1);
	CU_ASSERT(g_nfios == 0 && g_nwaits == 1);
	CU_ASSERT(g_waits[0]->bdev == &g_m[1]->bdev);
	CU_ASSERT(cch(1)->m[1].inflight == 1);
	CU_ASSERT(host_of(b)->ncompl == 0);
	wait_fire();
	f = fio_find(g_m[1], FOP_WRITE);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 1 && f->num == 1);
	fio_ok(f);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	check_inflight_zero();
	free(b);

	/* The member went away while the piece waited: refused. */
	g_m[1]->enomem = 1;
	b = io_submit(1, SPDK_BDEV_IO_TYPE_READ, 8, 1);
	CU_ASSERT(g_nwaits == 1);
	dnv_concat_set_mstate(&g_c->members[1], DNV_CONCAT_REMOVED);
	wait_fire();
	CU_ASSERT(g_nfios == 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_concat_stat_get(&g_c->members[1].refused) == 1);
	check_inflight_zero();
	free(b);
	dnv_concat_set_mstate(&g_c->members[1], DNV_CONCAT_PRESENT);

	/* A cut resumes at the refused piece: no piece twice. */
	g_m[1]->enomem = 2;
	b = io_submit(1, SPDK_BDEV_IO_TYPE_UNMAP, 0, 16);
	CU_ASSERT(g_nfios == 1 && g_nwaits == 1);
	wait_fire();
	CU_ASSERT(g_nfios == 1 && g_nwaits == 1);
	wait_fire();
	CU_ASSERT(g_nfios == 2 && g_nwaits == 0);
	CU_ASSERT(fio_count(g_m[0], FOP_UNMAP) == 1 && fio_count(g_m[1], FOP_UNMAP) == 1);
	CU_ASSERT(dnv_concat_stat_get(&g_c->members[1].unmaps) == 1);
	fio_ok(fio_find(g_m[1], -1));
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	check_inflight_zero();
	free(b);

	/* A thread's free runs the io_wait entries of that thread only (as
	 * SPDK's per-thread cache does): a free on thread 2 leaves thread 1's
	 * entry; one on thread 1, of another IO, resumes it there. */
	io_get_ch(2);
	g_m[1]->enomem = 1;
	b = io_submit(1, SPDK_BDEV_IO_TYPE_WRITE, 9, 1);
	CU_ASSERT(g_nfios == 0 && g_nwaits == 1);
	b2 = io_submit(2, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(host_of(b2)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b2);
	CU_ASSERT(g_nwaits == 1 && g_nfios == 0);
	b2 = io_submit(1, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(host_of(b2)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b2);
	CU_ASSERT(g_nwaits == 0);
	f = fio_find(g_m[1], FOP_WRITE);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->thread == 1 && f->off == 1);
	fio_ok(f);
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	check_inflight_zero();
	free(b);

	/* A cut whose second piece waits: the free of the first piece runs the
	 * retry on its own call stack. If the retry finds the member removed,
	 * or its submit refused, it fails the parent, which completes once
	 * (the fake checks), when the first piece has ended. */
	for (k = 0; k < 2; k++) {
		g_m[1]->enomem = 1;
		b = io_submit(1, k == 0 ? SPDK_BDEV_IO_TYPE_UNMAP : SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 0, 16);
		CU_ASSERT(g_nfios == 1 && g_nwaits == 1);
		CU_ASSERT(cch(1)->m[0].inflight == 1 && cch(1)->m[1].inflight == 1);
		if (k == 0) {
			dnv_concat_set_mstate(&g_c->members[1], DNV_CONCAT_REMOVED);
		} else {
			g_m[1]->submit_rc = -EIO;
		}
		refused = dnv_concat_stat_get(&g_c->members[1].refused);
		fio_ok(fio_find(g_m[0], -1));
		CU_ASSERT(g_nwaits == 0 && g_nfios == 0);
		CU_ASSERT(host_of(b)->ncompl == 1);
		CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
		CU_ASSERT(dnv_concat_stat_get(&g_c->members[1].refused) == refused + 1);
		check_inflight_zero();
		free(b);
		dnv_concat_set_mstate(&g_c->members[1], DNV_CONCAT_PRESENT);
		g_m[1]->submit_rc = 0;
	}

	/* Another submit error: refused, FAILED. */
	g_m[0]->submit_rc = -EINVAL;
	b = io_submit(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_concat_stat_get(&g_c->members[0].refused) == 1);
	free(b);
	b = io_submit(1, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 0, 16);
	CU_ASSERT(g_nfios == 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_concat_stat_get(&g_c->members[0].refused) == 2);
	free(b);
	g_m[0]->submit_rc = 0;
	check_inflight_zero();
	io_teardown();
}

/* ------------------------------------------------------------------ */
/* 7. reset                                                            */
/* ------------------------------------------------------------------ */

static void
test_reset(void)
{
	static const uint64_t sizes[] = { 8, 8, 8, 8, 8 };
	struct spdk_bdev_io *b;

	io_setup(5, sizes);
	io_get_ch(1);
	/* Member 2 removed, member 3 closed (no channel), member 4 attaching. */
	dnv_concat_set_mstate(&g_c->members[2], DNV_CONCAT_REMOVED);
	set_thread(1);
	spdk_put_io_channel(cch(1)->m[3].ch);
	cch(1)->m[3].ch = NULL;
	poll_threads();
	dnv_concat_set_mstate(&g_c->members[3], DNV_CONCAT_CLOSED);
	dnv_concat_set_mstate(&g_c->members[4], DNV_CONCAT_ATTACHING);

	/* One per held present member; the first failure wins. */
	b = io_submit(1, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	CU_ASSERT(g_nfios == 2);
	CU_ASSERT(fio_count(g_m[0], FOP_RESET) == 1 && fio_count(g_m[1], FOP_RESET) == 1);
	CU_ASSERT(cch(1)->m[0].inflight == 1 && cch(1)->m[1].inflight == 1);
	fio_complete(fio_find(g_m[1], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC,
		     SPDK_NVME_SC_INTERNAL_DEVICE_ERROR);
	CU_ASSERT(host_of(b)->ncompl == 0);
	fio_complete(fio_find(g_m[0], -1), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_NVME_ERROR);
	CU_ASSERT(b->internal.error.nvme.sc == SPDK_NVME_SC_INTERNAL_DEVICE_ERROR);
	CU_ASSERT(dnv_concat_stat_get(&g_c->members[1].errors) == 1);
	free(b);
	check_inflight_zero();

	b = io_submit(1, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	fio_ok(fio_find(g_m[0], -1));
	fio_ok(fio_find(g_m[1], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);

	/* Short of memory: waits, and resumes when the thread frees a bdev_io
	 * (here member 0's reset, as SPDK runs io_wait entries); never NOMEM
	 * (the fake checks). */
	g_m[1]->enomem = 1;
	b = io_submit(1, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	CU_ASSERT(g_nfios == 1 && g_nwaits == 1);
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(g_nwaits == 0 && host_of(b)->ncompl == 0);
	CU_ASSERT(fio_count(g_m[1], FOP_RESET) == 1 && fio_count(g_m[0], FOP_RESET) == 0);
	fio_ok(fio_find(g_m[1], -1));
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);

	/* ... and if member 0's reset fails, the retry its free runs sends
	 * nothing: the parent completes once, with that status. */
	g_m[1]->enomem = 1;
	b = io_submit(1, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	CU_ASSERT(g_nfios == 1 && g_nwaits == 1);
	fio_complete(fio_find(g_m[0], -1), SPDK_BDEV_IO_STATUS_AIO_ERROR, -EIO, 0);
	CU_ASSERT(g_nwaits == 0 && g_nfios == 0);
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_AIO_ERROR);
	CU_ASSERT(b->internal.error.aio_result == -EIO);
	check_inflight_zero();
	free(b);

	/* Nothing to reset: done at once. */
	dnv_concat_set_mstate(&g_c->members[0], DNV_CONCAT_REMOVED);
	dnv_concat_set_mstate(&g_c->members[1], DNV_CONCAT_REMOVED);
	b = io_submit(1, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	CU_ASSERT(g_nfios == 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);
	check_inflight_zero();
	io_teardown();
}

/* ------------------------------------------------------------------ */
/* 8. types                                                            */
/* ------------------------------------------------------------------ */

static void
test_types(void)
{
	static const uint64_t sizes[] = { 8 };
	struct spdk_bdev_io *b;
	int t;

	for (t = 0; t < SPDK_BDEV_NUM_IO_TYPES; t++) {
		bool want = t == SPDK_BDEV_IO_TYPE_READ || t == SPDK_BDEV_IO_TYPE_WRITE ||
			    t == SPDK_BDEV_IO_TYPE_UNMAP || t == SPDK_BDEV_IO_TYPE_WRITE_ZEROES ||
			    t == SPDK_BDEV_IO_TYPE_RESET;

		CU_ASSERT(dnv_concat_io_type_supported(NULL, (enum spdk_bdev_io_type)t) == want);
	}
	CU_ASSERT(!dnv_concat_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_FLUSH));
	CU_ASSERT(!dnv_concat_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_COPY));
	CU_ASSERT(dnv_concat_get_ctx_size() == (int)sizeof(struct dnv_concat_io));

	/* A type it does not advertise fails, and reaches no member. */
	io_setup(1, sizes);
	io_get_ch(1);
	CU_ASSERT(dnv_concat_get_io_channel(g_c) == g_ch[1]);
	spdk_put_io_channel(g_ch[1]);
	b = io_submit(1, SPDK_BDEV_IO_TYPE_FLUSH, 0, 8);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(g_nfios == 0);
	free(b);
	io_teardown();
}

/* ------------------------------------------------------------------ */
/* 16. channel create                                                  */
/* ------------------------------------------------------------------ */

static void
test_channel_create(void)
{
	static const uint64_t sizes[] = { 8, 8, 8 };
	struct spdk_io_channel *ch;
	struct spdk_bdev_io *b;
	int s;

	io_setup(3, sizes);

	/* Member 1 refuses a channel on thread 2: the create fails and
	 * leaks nothing. */
	g_m[1]->fail_ch_thread = 2;
	set_thread(2);
	ch = spdk_get_io_channel(g_c);
	CU_ASSERT(ch == NULL);
	poll_threads();
	for (s = 0; s < 3; s++) {
		CU_ASSERT(g_m[s]->nch == 0);
	}
	CU_ASSERT(g_m[0]->nch_created == 1);
	g_m[1]->fail_ch_thread = -1;

	/* A channel created after a REMOVE skips that slot and fails IO to
	 * its range; an attaching slot is taken. */
	dnv_concat_set_mstate(&g_c->members[1], DNV_CONCAT_REMOVED);
	io_get_ch(3);
	CU_ASSERT(cch(3)->m[0].ch != NULL);
	CU_ASSERT(cch(3)->m[1].ch == NULL);
	CU_ASSERT(cch(3)->m[2].ch != NULL);
	CU_ASSERT(g_m[1]->nch == 0);
	b = io_submit(3, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);
	CU_ASSERT(g_nfios == 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_concat_stat_get(&g_c->members[1].refused) == 1);
	free(b);
	b = io_submit(3, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	fio_ok(fio_find(g_m[2], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);

	dnv_concat_set_mstate(&g_c->members[2], DNV_CONCAT_ATTACHING);
	io_get_ch(1);
	CU_ASSERT(cch(1)->m[2].ch != NULL);
	CU_ASSERT(cch(1)->m[1].ch == NULL);
	/* Outside the size: the IO path never sends to an attaching slot. */
	b = io_submit(1, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(g_nfios == 0);
	free(b);
	io_teardown();
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;

	CU_initialize_registry();
	suite = CU_add_suite("concat_io", NULL, NULL);
	CU_ADD_TEST(suite, test_lookup);
	CU_ADD_TEST(suite, test_rw_status);
	CU_ADD_TEST(suite, test_rw_crossing);
	CU_ADD_TEST(suite, test_cut);
	CU_ADD_TEST(suite, test_nomem);
	CU_ADD_TEST(suite, test_reset);
	CU_ADD_TEST(suite, test_types);
	CU_ADD_TEST(suite, test_channel_create);

	allocate_threads(UT_NTHREADS);
	set_thread(0);
	nfail = spdk_ut_run_tests(argc, argv, NULL);
	set_thread(0);
	poll_threads();
	free_threads();
	return nfail;
}
