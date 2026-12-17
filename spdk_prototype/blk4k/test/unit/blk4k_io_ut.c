/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of the IO path of dnv_blk4k (blk4k/design/DESIGN.md 10, rows
 * 1-8): module/dnv_blk4k_io.c, #included, on SPDK's simulated threads over a
 * fake bdev layer (blk4k_ut_fakes.h). Thread 0 is the app thread; threads
 * 1-3 hold adapter channels (standing in for the bdev layer's) and submit
 * host IO. The adapter is built by hand here (create is blk4k_ctl_ut's).
 *
 * The test that fails for a wrong factor or a wrong offset (DESIGN 10): row 1,
 * test_mapping, first at block 0 for a wrong count and for an offset of
 * 8o + 1, at block 1 for an offset of o (block 0 is 0 either way); row 2,
 * test_one_in_one_out, at the first IO that shows it.
 *
 * Run with "make unit-run" or "make UT=blk4k_io_ut unit-run".
 */
#include "spdk_internal/cunit.h"
#include "spdk_internal/mock.h"
#include "common/lib/ut_multithread.c"

#include "dnv_blk4k_io.c"

SPDK_LOG_REGISTER_COMPONENT(dnv_blk4k)

#include "blk4k_ut_fakes.h"

#define UT_B		64u		/* adapter blocks over the test base */
#define UT_TAIL		5u		/* base blocks past the last adapter block */
#define UT_ALL_TYPES	((1u << SPDK_BDEV_IO_TYPE_READ) | (1u << SPDK_BDEV_IO_TYPE_WRITE) | \
			 (1u << SPDK_BDEV_IO_TYPE_UNMAP) | (1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES) | \
			 (1u << SPDK_BDEV_IO_TYPE_FLUSH) | (1u << SPDK_BDEV_IO_TYPE_RESET))

static struct dnv_blk4k g_b;
static struct fake_base *g_base;
static struct spdk_io_channel *g_ch[UT_NTHREADS];

/* ------------------------------------------------------------------ */
/* Setup                                                               */
/* ------------------------------------------------------------------ */

static void
ut_base_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
}

/* An adapter over a fresh base of UT_B x 8 + UT_TAIL blocks, as create would
 * fill it (DESIGN 3.1), with a channel on threads 1 to 3. */
static void
ut_setup(void)
{
	struct spdk_bdev_desc *desc = NULL;
	int t;

	memset(&g_b, 0, sizeof(g_b));
	g_base = fb_new("base", UT_B * DNV_BLK4K_FACTOR + UT_TAIL);
	set_thread(0);
	CU_ASSERT(spdk_bdev_open_ext("base", true, ut_base_event, &g_b, &desc) == 0);
	g_b.name = "a0";
	g_b.base_name = "base";
	g_b.base_desc = desc;
	g_b.base = &g_base->bdev;
	g_b.base_block_size = UT_BS;
	g_b.base_num_blocks = g_base->bdev.blockcnt;
	g_b.factor = DNV_BLK4K_FACTOR;
	g_b.bdev.name = g_b.name;
	g_b.bdev.blocklen = UT_ABS;
	g_b.bdev.blockcnt = g_base->bdev.blockcnt / DNV_BLK4K_FACTOR;
	g_b.bdev.ctxt = &g_b;
	spdk_io_device_register(&g_b, dnv_blk4k_ch_create, dnv_blk4k_ch_destroy,
				sizeof(struct dnv_blk4k_channel), g_b.name);
	g_ch[0] = NULL;
	for (t = 1; t < UT_NTHREADS; t++) {
		set_thread(t);
		g_ch[t] = spdk_get_io_channel(&g_b);
		SPDK_CU_ASSERT_FATAL(g_ch[t] != NULL);
	}
	g_nsubmits = 0;
	g_ncalls = 0;
	g_wait_runs = 0;
	set_thread(0);
}

static void
ut_teardown(void)
{
	int t;

	CU_ASSERT(TAILQ_EMPTY(&g_fios));
	CU_ASSERT(g_nwaits == 0);
	for (t = 1; t < UT_NTHREADS; t++) {
		if (g_ch[t] != NULL) {
			set_thread(t);
			spdk_put_io_channel(g_ch[t]);
			g_ch[t] = NULL;
		}
	}
	poll_threads();
	set_thread(0);
	spdk_io_device_unregister(&g_b, NULL);
	poll_threads();
	CU_ASSERT(g_base->nch == 0);
	spdk_bdev_close(g_b.base_desc);
	fb_free_all();
}

static struct spdk_bdev_io *
ut_io(int t, int type, uint64_t off, uint64_t num)
{
	struct spdk_bdev_io *b = host_io(&g_b.bdev, type, off, num);

	host_submit(t, g_ch[t], b);
	return b;
}

static int
ut_fop(int type)
{
	switch (type) {
	case SPDK_BDEV_IO_TYPE_READ:
		return FOP_READ;
	case SPDK_BDEV_IO_TYPE_WRITE:
		return FOP_WRITE;
	case SPDK_BDEV_IO_TYPE_UNMAP:
		return FOP_UNMAP;
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		return FOP_WZ;
	case SPDK_BDEV_IO_TYPE_FLUSH:
		return FOP_FLUSH;
	default:
		return FOP_RESET;
	}
}

static const int g_types[] = {
	SPDK_BDEV_IO_TYPE_READ, SPDK_BDEV_IO_TYPE_WRITE, SPDK_BDEV_IO_TYPE_UNMAP,
	SPDK_BDEV_IO_TYPE_WRITE_ZEROES, SPDK_BDEV_IO_TYPE_FLUSH,
};

/*
 * Submit one IO on thread t and check that exactly one base IO came out, at
 * 8 x off for 8 x num base blocks, of the same type, with the same iovecs
 * (read, write), on thread t; complete it with success and check the host
 * IO completed once, with success, on thread t.
 */
static void
ut_one(int t, int type, uint64_t off, uint64_t num)
{
	struct spdk_bdev_io *b;
	struct fake_io *f;
	int before = g_nsubmits;

	b = ut_io(t, type, off, num);
	CU_ASSERT(g_nsubmits == before + 1);
	CU_ASSERT(g_nfios == 1);
	f = fio_find(g_base, -1);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->op == ut_fop(type));
	CU_ASSERT(f->off == off * 8);
	CU_ASSERT(f->num == num * 8);
	CU_ASSERT(f->thread == t);
	if (type == SPDK_BDEV_IO_TYPE_READ || type == SPDK_BDEV_IO_TYPE_WRITE) {
		CU_ASSERT(f->iovs == b->u.bdev.iovs);
		CU_ASSERT(f->iovcnt == b->u.bdev.iovcnt);
	}
	CU_ASSERT(host_of(b)->ncompl == 0);
	fio_ok(f);
	CU_ASSERT(host_of(b)->ncompl == 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(host_of(b)->thread == t);
	free(b);
}

/* ------------------------------------------------------------------ */
/* 1. mapping                                                          */
/* ------------------------------------------------------------------ */

static void
test_mapping(void)
{
	size_t i;

	ut_setup();
	CU_ASSERT(g_b.bdev.blockcnt == UT_B);
	for (i = 0; i < SPDK_COUNTOF(g_types); i++) {
		/* Block 0, block 1, the last block, and a run in the middle. */
		ut_one(1, g_types[i], 0, 1);
		ut_one(2, g_types[i], 1, 1);
		ut_one(3, g_types[i], UT_B - 1, 1);
		ut_one(1, g_types[i], 2, 3);
		/* The whole adapter: the base's tail is never reached (the
		 * fake checks every base IO against it). */
		ut_one(2, g_types[i], 0, UT_B);
	}
	CU_ASSERT(dnv_blk4k_stat_get(&g_b.refused) == 0);
	CU_ASSERT(dnv_blk4k_stat_get(&g_b.errors) == 0);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 2. one in, one out                                                   */
/* ------------------------------------------------------------------ */

static uint64_t g_rng = 0x9e3779b97f4a7c15ull;

static uint64_t
ut_rand(void)
{
	/* xorshift64: a fixed sequence, so a failure repeats. */
	g_rng ^= g_rng << 13;
	g_rng ^= g_rng >> 7;
	g_rng ^= g_rng << 17;
	return g_rng;
}

static void
test_one_in_one_out(void)
{
	struct spdk_bdev_io *b;
	struct fake_io *f;
	uint64_t off, num;
	int k, t, type, iovcnt, i, before;

	ut_setup();
	for (k = 0; k < 3000; k++) {
		type = g_types[ut_rand() % SPDK_COUNTOF(g_types)];
		off = ut_rand() % UT_B;
		num = 1 + ut_rand() % (UT_B - off);
		t = 1 + (int)(ut_rand() % 3);
		iovcnt = 1 + (int)(ut_rand() % 4);
		b = host_io(&g_b.bdev, type, off, num);
		for (i = 0; i < iovcnt; i++) {
			host_of(b)->iov[i].iov_base = g_hbuf + i * UT_ABS;
			host_of(b)->iov[i].iov_len = UT_ABS;
		}
		b->u.bdev.iovcnt = iovcnt;
		before = g_nsubmits;
		host_submit(t, g_ch[t], b);
		CU_ASSERT(g_nsubmits == before + 1);
		f = fio_find(g_base, -1);
		SPDK_CU_ASSERT_FATAL(f != NULL);
		CU_ASSERT(g_nfios == 1);
		CU_ASSERT(f->op == ut_fop(type));
		CU_ASSERT(f->off == off * 8);
		CU_ASSERT(f->num == num * 8);
		CU_ASSERT(f->off % 8 == 0 && f->num % 8 == 0);
		CU_ASSERT(f->thread == t);
		if (type == SPDK_BDEV_IO_TYPE_READ || type == SPDK_BDEV_IO_TYPE_WRITE) {
			CU_ASSERT(f->iovs == host_of(b)->iov && f->iovcnt == iovcnt);
		}
		fio_ok(f);
		CU_ASSERT(host_of(b)->ncompl == 1);
		CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
		free(b);
	}
	CU_ASSERT(g_nsubmits == 3000 && g_ncalls == 3000);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 3. end guard                                                         */
/* ------------------------------------------------------------------ */

static void
test_end_guard(void)
{
	struct spdk_bdev_io *b;
	size_t i;

	ut_setup();
	for (i = 0; i < SPDK_COUNTOF(g_types); i++) {
		/* Ends one block past the end; starts at the end; wraps. */
		b = ut_io(1, g_types[i], UT_B - 1, 2);
		CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
		free(b);
		b = ut_io(2, g_types[i], UT_B, 1);
		CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
		free(b);
		b = ut_io(3, g_types[i], 2, UINT64_MAX - 1);
		CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
		free(b);
	}
	CU_ASSERT(g_ncalls == 0);
	CU_ASSERT(dnv_blk4k_stat_get(&g_b.refused) == 3 * SPDK_COUNTOF(g_types));
	/* The last block still works. */
	ut_one(1, SPDK_BDEV_IO_TYPE_WRITE, UT_B - 1, 1);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 4. status                                                           */
/* ------------------------------------------------------------------ */

static void
ut_status(int type, int status, int a, int bb, int want)
{
	struct spdk_bdev_io *b;

	b = ut_io(2, type, 3, 2);
	fio_complete(fio_find(g_base, -1), status, a, bb);
	CU_ASSERT(host_of(b)->ncompl == 1);
	CU_ASSERT(host_of(b)->status == want);
	switch (want) {
	case SPDK_BDEV_IO_STATUS_NVME_ERROR:
		CU_ASSERT(b->internal.error.nvme.sct == (uint32_t)a);
		CU_ASSERT(b->internal.error.nvme.sc == (uint32_t)bb);
		CU_ASSERT(b->internal.error.nvme.cdw0 == 0x1234);
		break;
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		CU_ASSERT(b->internal.error.aio_result == a);
		break;
	case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
		CU_ASSERT(b->internal.error.scsi.sc == a && b->internal.error.scsi.sk == bb);
		CU_ASSERT(b->internal.error.scsi.asc == 0x11 && b->internal.error.scsi.ascq == 0x22);
		break;
	default:
		break;
	}
	free(b);
}

static void
test_status(void)
{
	size_t i;
	uint64_t errs;

	ut_setup();
	for (i = 0; i < SPDK_COUNTOF(g_types); i++) {
		errs = dnv_blk4k_stat_get(&g_b.errors);
		ut_status(g_types[i], SPDK_BDEV_IO_STATUS_SUCCESS, 0, 0, SPDK_BDEV_IO_STATUS_SUCCESS);
		ut_status(g_types[i], SPDK_BDEV_IO_STATUS_FAILED, 0, 0, SPDK_BDEV_IO_STATUS_FAILED);
		ut_status(g_types[i], SPDK_BDEV_IO_STATUS_ABORTED, 0, 0, SPDK_BDEV_IO_STATUS_ABORTED);
		ut_status(g_types[i], SPDK_BDEV_IO_STATUS_MISCOMPARE, 0, 0,
			  SPDK_BDEV_IO_STATUS_MISCOMPARE);
		/* Capacity Exceeded; an unrecovered read error; aborted by
		 * request maps to ABORTED, as SPDK does. */
		ut_status(g_types[i], SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC,
			  SPDK_NVME_SC_CAPACITY_EXCEEDED, SPDK_BDEV_IO_STATUS_NVME_ERROR);
		ut_status(g_types[i], SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_MEDIA_ERROR,
			  SPDK_NVME_SC_UNRECOVERED_READ_ERROR, SPDK_BDEV_IO_STATUS_NVME_ERROR);
		ut_status(g_types[i], SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC,
			  SPDK_NVME_SC_ABORTED_BY_REQUEST, SPDK_BDEV_IO_STATUS_ABORTED);
		ut_status(g_types[i], SPDK_BDEV_IO_STATUS_SCSI_ERROR, 2, 3,
			  SPDK_BDEV_IO_STATUS_SCSI_ERROR);
		ut_status(g_types[i], SPDK_BDEV_IO_STATUS_AIO_ERROR, -EIO, 0,
			  SPDK_BDEV_IO_STATUS_AIO_ERROR);
		ut_status(g_types[i], SPDK_BDEV_IO_STATUS_AIO_ERROR, -ENOSPC, 0,
			  SPDK_BDEV_IO_STATUS_AIO_ERROR);
		CU_ASSERT(dnv_blk4k_stat_get(&g_b.errors) == errs + 9);
	}
	/* A reset's status too. */
	ut_status(SPDK_BDEV_IO_TYPE_RESET, SPDK_BDEV_IO_STATUS_FAILED, 0, 0,
		  SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_blk4k_stat_get(&g_b.refused) == 0);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 5. nomem                                                            */
/* ------------------------------------------------------------------ */

static void
test_nomem(void)
{
	struct spdk_bdev_io *a, *b, *r;
	struct fake_io *f;

	ut_setup();
	/* -ENOMEM: one wait entry on the base, nothing sent, nothing done. */
	g_base->enomem = 1;
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 5, 2);
	CU_ASSERT(g_nwaits == 1 && g_nfios == 0 && g_ncalls == 1);
	CU_ASSERT(g_waits[0]->bdev == &g_base->bdev);
	CU_ASSERT(host_of(b)->ncompl == 0);
	/* The base has memory again: exactly one base IO, the same mapping. */
	wait_fire();
	CU_ASSERT(g_nfios == 1 && g_nsubmits == 1);
	f = fio_find(g_base, FOP_WRITE);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 40 && f->num == 16 && f->thread == 1 && f->iovs == b->u.bdev.iovs);
	fio_ok(f);
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);

	/* A free on the same thread runs the waiting entry (DESIGN 4.5). */
	a = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	g_base->enomem = 1;
	b = ut_io(2, SPDK_BDEV_IO_TYPE_UNMAP, 7, 3);
	CU_ASSERT(g_nwaits == 1 && g_nfios == 1);
	fio_ok(fio_find(g_base, FOP_READ));
	CU_ASSERT(g_wait_runs == 1 && g_nwaits == 0);
	CU_ASSERT(host_of(a)->ncompl == 1);
	f = fio_find(g_base, FOP_UNMAP);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 56 && f->num == 24 && f->thread == 2);
	fio_ok(f);
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(a);
	free(b);

	/* Another submit error: FAILED, refused, no wait. */
	g_base->submit_rc = -EINVAL;
	b = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 1, 1);
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(g_nwaits == 0 && dnv_blk4k_stat_get(&g_b.refused) == 1);
	g_base->submit_rc = 0;
	free(b);

	/* A read without a buffer gets n x 4096 bytes, then one base read. */
	r = host_io(&g_b.bdev, SPDK_BDEV_IO_TYPE_READ, 9, 4);
	host_of(r)->iov[0].iov_base = NULL;
	host_submit(1, g_ch[1], r);
	CU_ASSERT(host_of(r)->got_buf && host_of(r)->buf_len == 4 * UT_ABS);
	f = fio_find(g_base, FOP_READ);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 72 && f->num == 32 && f->iovs[0].iov_base == g_hbuf);
	fio_ok(f);
	CU_ASSERT(host_of(r)->ncompl == 1 && host_of(r)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(r);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 6. reset                                                            */
/* ------------------------------------------------------------------ */

static void
test_reset(void)
{
	struct spdk_bdev_io *b;
	struct fake_io *f;

	ut_setup();
	b = ut_io(1, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	f = fio_find(g_base, FOP_RESET);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(g_nfios == 1 && f->thread == 1);
	fio_ok(f);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);

	/* -ENOMEM: through io_wait, never NOMEM. */
	g_base->enomem = 1;
	b = ut_io(2, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	CU_ASSERT(g_nwaits == 1 && host_of(b)->ncompl == 0);
	wait_fire();
	f = fio_find(g_base, FOP_RESET);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	fio_complete(f, SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	free(b);

	/* Passed even when the base does not advertise reset (DESIGN 4.4). */
	g_base->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_RESET);
	CU_ASSERT(!dnv_blk4k_io_type_supported(&g_b, SPDK_BDEV_IO_TYPE_RESET));
	b = ut_io(3, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	f = fio_find(g_base, FOP_RESET);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	fio_ok(f);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 7. types                                                            */
/* ------------------------------------------------------------------ */

static void
test_types(void)
{
	static const int others[] = {
		SPDK_BDEV_IO_TYPE_NVME_ADMIN, SPDK_BDEV_IO_TYPE_NVME_IO, SPDK_BDEV_IO_TYPE_NVME_IO_MD,
		SPDK_BDEV_IO_TYPE_GET_ZONE_INFO, SPDK_BDEV_IO_TYPE_ZONE_MANAGEMENT,
		SPDK_BDEV_IO_TYPE_ZONE_APPEND, SPDK_BDEV_IO_TYPE_COMPARE,
		SPDK_BDEV_IO_TYPE_COMPARE_AND_WRITE, SPDK_BDEV_IO_TYPE_ABORT,
		SPDK_BDEV_IO_TYPE_SEEK_HOLE, SPDK_BDEV_IO_TYPE_SEEK_DATA, SPDK_BDEV_IO_TYPE_COPY,
		SPDK_BDEV_IO_TYPE_NVME_IOV_MD, SPDK_BDEV_IO_TYPE_NVME_NSSR,
		SPDK_BDEV_IO_TYPE_ZCOPY, SPDK_BDEV_IO_TYPE_WRITE_UNCORRECTABLE,
	};
	static const int lacking[] = {
		SPDK_BDEV_IO_TYPE_UNMAP, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, SPDK_BDEV_IO_TYPE_FLUSH,
	};
	static const int six[] = {
		SPDK_BDEV_IO_TYPE_READ, SPDK_BDEV_IO_TYPE_WRITE, SPDK_BDEV_IO_TYPE_UNMAP,
		SPDK_BDEV_IO_TYPE_WRITE_ZEROES, SPDK_BDEV_IO_TYPE_FLUSH, SPDK_BDEV_IO_TYPE_RESET,
	};
	struct spdk_bdev_io *b;
	uint32_t bits;
	size_t i, j;
	int t, nsix;

	ut_setup();
	/* The six types, named one by one (WRITE_ZEROES is not between READ
	 * and RESET in the enum), follow the base's own bits: each with all
	 * six, without itself, and alone. */
	for (i = 0; i < SPDK_COUNTOF(six); i++) {
		CU_ASSERT(((1u << six[i]) & UT_ALL_TYPES) != 0);
		g_base->bdev.io_type_supported = UT_ALL_TYPES;
		CU_ASSERT(dnv_blk4k_io_type_supported(&g_b, six[i]));
		g_base->bdev.io_type_supported = UT_ALL_TYPES & ~(1u << six[i]);
		CU_ASSERT(!dnv_blk4k_io_type_supported(&g_b, six[i]));
		g_base->bdev.io_type_supported = 1u << six[i];
		CU_ASSERT(dnv_blk4k_io_type_supported(&g_b, six[i]));
		for (j = 0; j < SPDK_COUNTOF(six); j++) {
			if (j != i) {
				CU_ASSERT(!dnv_blk4k_io_type_supported(&g_b, six[j]));
			}
		}
	}
	/* Every other type is false, even if the base has it: those of
	 * others[], and every value of the enum but the six. */
	g_base->bdev.io_type_supported = UINT32_MAX;
	for (i = 0; i < SPDK_COUNTOF(others); i++) {
		CU_ASSERT(!dnv_blk4k_io_type_supported(&g_b, others[i]));
	}
	nsix = 0;
	for (t = 0; t < SPDK_BDEV_NUM_IO_TYPES; t++) {
		for (j = 0; j < SPDK_COUNTOF(six) && six[j] != t; j++) {
		}
		if (j < SPDK_COUNTOF(six)) {
			nsix++;
			CU_ASSERT(dnv_blk4k_io_type_supported(&g_b, t));
		} else {
			CU_ASSERT(!dnv_blk4k_io_type_supported(&g_b, t));
		}
	}
	CU_ASSERT(nsix == 6);
	CU_ASSERT(SPDK_COUNTOF(others) + SPDK_COUNTOF(six) == (size_t)SPDK_BDEV_NUM_IO_TYPES - 1);
	/* One that reaches the module anyway: FAILED, no base IO. */
	for (i = 0; i < SPDK_COUNTOF(others); i++) {
		b = ut_io(1, others[i], 0, 1);
		CU_ASSERT(host_of(b)->ncompl == 1 &&
			  host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
		free(b);
	}
	CU_ASSERT(g_ncalls == 0);
	CU_ASSERT(dnv_blk4k_stat_get(&g_b.refused) == SPDK_COUNTOF(others));

	/* Unmap, Write Zeroes or flush that the base lacks: FAILED, no base
	 * IO (DESIGN 4.3); with them the base gets them. */
	for (i = 0; i < SPDK_COUNTOF(lacking); i++) {
		bits = UT_ALL_TYPES & ~(1u << lacking[i]);
		g_base->bdev.io_type_supported = bits;
		b = ut_io(2, lacking[i], 1, 1);
		CU_ASSERT(host_of(b)->ncompl == 1 &&
			  host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
		free(b);
		CU_ASSERT(g_ncalls == 0);
		g_base->bdev.io_type_supported = UT_ALL_TYPES;
		ut_one(2, lacking[i], 1, 1);
		g_ncalls = 0;
	}
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 8. channel                                                          */
/* ------------------------------------------------------------------ */

static void
test_channel(void)
{
	struct spdk_io_channel *ch;
	struct dnv_blk4k_channel *c;

	ut_setup();
	/* Threads 1 to 3 hold one base channel each. */
	CU_ASSERT(g_base->nch == 3);
	c = spdk_io_channel_get_ctx(g_ch[2]);
	CU_ASSERT(c->b == &g_b && c->base_ch != NULL);
	CU_ASSERT(spdk_io_channel_get_thread(c->base_ch) == g_ut_threads[2].thread);

	/* No base channel on thread 0: the create fails, nothing leaks. */
	g_base->fail_ch_thread = 0;
	set_thread(0);
	ch = spdk_get_io_channel(&g_b);
	CU_ASSERT(ch == NULL);
	CU_ASSERT(g_base->nch == 3);
	g_base->fail_ch_thread = -1;
	ch = spdk_get_io_channel(&g_b);
	SPDK_CU_ASSERT_FATAL(ch != NULL);
	CU_ASSERT(g_base->nch == 4);
	spdk_put_io_channel(ch);
	poll_threads();
	CU_ASSERT(g_base->nch == 3);
	/* Destroy puts it. */
	set_thread(1);
	spdk_put_io_channel(g_ch[1]);
	g_ch[1] = NULL;
	poll_threads();
	CU_ASSERT(g_base->nch == 2);
	/* The function table's get_io_channel hands out the same channels. */
	set_thread(2);
	ch = dnv_blk4k_get_io_channel(&g_b);
	CU_ASSERT(ch == g_ch[2]);
	spdk_put_io_channel(ch);
	poll_threads();
	CU_ASSERT(g_base->nch == 2);
	set_thread(0);
	ut_teardown();
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;

	CU_initialize_registry();
	suite = CU_add_suite("blk4k_io", NULL, NULL);
	CU_ADD_TEST(suite, test_mapping);
	CU_ADD_TEST(suite, test_one_in_one_out);
	CU_ADD_TEST(suite, test_end_guard);
	CU_ADD_TEST(suite, test_status);
	CU_ADD_TEST(suite, test_nomem);
	CU_ADD_TEST(suite, test_reset);
	CU_ADD_TEST(suite, test_types);
	CU_ADD_TEST(suite, test_channel);

	allocate_threads(UT_NTHREADS);
	set_thread(0);
	nfail = spdk_ut_run_tests(argc, argv, NULL);
	set_thread(0);
	poll_threads();
	free_threads();
	return nfail;
}
