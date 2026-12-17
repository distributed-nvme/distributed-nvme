/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of the maps and the IO path of dnv_stripe
 * (stripe/design/DESIGN.md 12, rows 1-11): module/dnv_stripe_map.h, and
 * module/dnv_stripe.c, module/dnv_stripe_io.c and module/dnv_stripe_rpc.c,
 * #included, on SPDK's simulated threads: thread 0 is the app thread,
 * threads 1 to 3 hold channels of the stripe or view and submit IO. Stripes
 * and views are made by the module's own create; their members and sources
 * are fake bdevs whose IO the test completes with chosen statuses
 * (stripe_ut_fakes.h). Run with "make unit-run" or
 * "make UT=stripe_io_ut unit-run".
 *
 * Sizes: blocks of 4 KiB; a unit of 8 blocks is 32 KiB.
 */
#include "spdk_internal/cunit.h"
#include "spdk_internal/mock.h"
#include "spdk_internal/thread.h"
#include "common/lib/ut_multithread.c"

#include "dnv_stripe.c"
#include "dnv_stripe_io.c"
#include "dnv_stripe_rpc.c"

#include "stripe_ut_fakes.h"

#define U8	(8u * UT_BS)	/* a unit of 8 blocks, in bytes */

static struct fake_member *g_m[DNV_STRIPE_MAX_MEMBERS];

/* A stripe "s0" of n members "m0".. of the given size, unit in bytes; it is
 * g_ss. */
static void
io_setup(uint32_t n, uint64_t blocks, uint64_t unit)
{
	char name[16];
	uint32_t i;

	ut_setup();
	for (i = 0; i < n; i++) {
		snprintf(name, sizeof(name), "m%u", i);
		g_m[i] = fm_new(name, blocks);
	}
	g_ss = ut_create("s0", n, g_m, unit);
}

static void
io_teardown(void)
{
	if (g_ss != NULL) {
		ut_delete(g_ss);
	}
	ut_teardown();
}

static void
check_inflight_zero(void)
{
	uint32_t i;
	int t;

	for (t = 0; t < UT_NTHREADS; t++) {
		if (g_sch[t] == NULL) {
			continue;
		}
		for (i = 0; i < g_ss->nslots; i++) {
			CU_ASSERT(sch(t)->m[i].inflight == 0);
		}
	}
}

static void
ch_put(struct spdk_io_channel *ch, int t)
{
	set_thread(t);
	spdk_put_io_channel(ch);
	poll_threads();
}

static struct spdk_bdev_io *
io_on(struct dnv_stripe *s, struct spdk_io_channel *ch, int t, int type, uint64_t off,
      uint64_t num)
{
	struct spdk_bdev_io *b = host_io(&s->bdev, type, off, num);

	host_submit(t, ch, b);
	return b;
}

/* ------------------------------------------------------------------ */
/* 1. block map                                                        */
/* ------------------------------------------------------------------ */

static void
test_block_map(void)
{
	static const uint32_t ns[] = { 2, 3, 4, 5, 8, 32 };
	static const uint32_t shifts[] = { 0, 1, 3, 8 };	/* u = 1, 2, 8, 256 */
	static uint8_t hit[32][3 * 256];
	uint64_t u, rows, x, m, s, m_bf, big;
	uint32_t a, k, n, shift, i, i_bf, bad;

	for (a = 0; a < SPDK_COUNTOF(ns); a++) {
		for (k = 0; k < SPDK_COUNTOF(shifts); k++) {
			n = ns[a];
			shift = shifts[k];
			u = UINT64_C(1) << shift;
			rows = 3 * n * u;
			memset(hit, 0, sizeof(hit));
			bad = 0;
			for (x = 0; x < rows; x++) {
				/* The brute force of DESIGN 2.2. */
				s = x / u;
				i_bf = (uint32_t)(s % n);
				m_bf = (s / n) * u + x % u;
				i = dnv_stripe_map_member(x, n, shift, &m);
				bad += i != i_bf || m != m_bf;
				bad += dnv_stripe_map_stripe(i, m, n, shift) != x;
				bad += dnv_stripe_map_unit_left(x, shift) != u - x % u;
				if (i < n && m < 3 * u) {
					bad += hit[i][m] != 0;
					hit[i][m] = 1;
				} else {
					bad++;
				}
			}
			/* Every member block of the three rows is hit once. */
			for (i = 0; i < n; i++) {
				for (m = 0; m < 3 * u; m++) {
					bad += hit[i][m] != 1;
				}
			}
			CU_ASSERT(bad == 0);

			/* Far from 0: the map and its inverse still agree. */
			big = (UINT64_C(1) << 46) + 12345;
			i = dnv_stripe_map_member(big, n, shift, &m);
			CU_ASSERT(i == (big >> shift) % n);
			CU_ASSERT(dnv_stripe_map_stripe(i, m, n, shift) == big);
		}
	}
}

/* ------------------------------------------------------------------ */
/* 2. range map                                                        */
/* ------------------------------------------------------------------ */

/* Member i's share of [a, b) for n members and a unit 2^shift, through the
 * map, checked against the brute force; returns its size. */
static uint64_t
range_check(uint64_t a, uint64_t b, uint32_t i, uint32_t n, uint32_t shift, uint32_t *bad)
{
	uint64_t u = UINT64_C(1) << shift;
	uint64_t first, num, x, s, m, cnt = 0, lo = UINT64_MAX, hi = 0;

	num = dnv_stripe_map_share(a, b, i, n, shift, &first);
	for (x = a; x < b; x++) {
		s = x / u;
		if (s % n != i) {
			continue;
		}
		m = (s / n) * u + x % u;
		cnt++;
		lo = spdk_min(lo, m);
		hi = spdk_max(hi, m);
	}
	*bad += num != cnt;
	if (cnt > 0) {
		/* One contiguous range equal to the brute-force set. */
		*bad += first != lo || hi - lo + 1 != cnt;
	}
	return num;
}

static void
test_range_map(void)
{
	static const uint32_t ns[] = { 2, 3, 4, 5 };
	static const uint32_t shifts[] = { 0, 1, 2 };
	uint64_t a, b, end, sum, first, num, row;
	uint32_t k, j, n, shift, i, bad = 0;

	for (k = 0; k < SPDK_COUNTOF(ns); k++) {
		for (j = 0; j < SPDK_COUNTOF(shifts); j++) {
			n = ns[k];
			shift = shifts[j];
			end = 3 * ((uint64_t)n << shift);
			for (a = 0; a <= end; a++) {
				for (b = a; b <= end; b++) {
					sum = 0;
					for (i = 0; i < n; i++) {
						sum += range_check(a, b, i, n, shift, &bad);
					}
					bad += sum != b - a;
				}
			}
		}
	}
	CU_ASSERT(bad == 0);

	/* The examples of DESIGN 2.3: N = 4, U = 1 MiB (256 blocks). */
#define MIB(x)	((uint64_t)((x) * 256))
	for (i = 0; i < 4; i++) {
		num = dnv_stripe_map_share(0, MIB(4), i, 4, 8, &first);
		CU_ASSERT(first == 0 && num == MIB(1));
		num = dnv_stripe_map_share(0, MIB(3), i, 4, 8, &first);
		CU_ASSERT(num == (i < 3 ? MIB(1) : 0));
		CU_ASSERT(i == 3 || first == 0);
		num = dnv_stripe_map_share(MIB(5), MIB(6), i, 4, 8, &first);
		CU_ASSERT(num == (i == 1 ? MIB(1) : 0));
		CU_ASSERT(i != 1 || first == MIB(1));
		num = dnv_stripe_map_share(MIB(3.5), MIB(4.5), i, 4, 8, &first);
		if (i == 3) {
			CU_ASSERT(first == MIB(0.5) && num == MIB(0.5));
		} else if (i == 0) {
			CU_ASSERT(first == MIB(1) && num == MIB(0.5));
		} else {
			CU_ASSERT(num == 0);
		}
	}
#undef MIB

	/* Whole rows far from 0: u per member each. */
	row = (uint64_t)5 << 3;
	for (i = 0; i < 5; i++) {
		num = dnv_stripe_map_share(row * 1000000007ull, row * 1000000009ull, i, 5, 3, &first);
		CU_ASSERT(first == 8 * 1000000007ull && num == 16);
	}
}

/* ------------------------------------------------------------------ */
/* 3. rw route and status                                              */
/* ------------------------------------------------------------------ */

static void
test_rw_status(void)
{
	static const struct {
		int status, a, b;
	} cases[] = {
		{ SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC, SPDK_NVME_SC_CAPACITY_EXCEEDED },
		{ SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC, SPDK_NVME_SC_INTERNAL_DEVICE_ERROR },
		{ SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_MEDIA_ERROR, SPDK_NVME_SC_UNRECOVERED_READ_ERROR },
		{ SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_PATH, SPDK_NVME_SC_ASYMMETRIC_ACCESS_INACCESSIBLE },
		{ SPDK_BDEV_IO_STATUS_ABORTED, 0, 0 },
		{ SPDK_BDEV_IO_STATUS_AIO_ERROR, -ENOSPC, 0 },
		{ SPDK_BDEV_IO_STATUS_SCSI_ERROR, SPDK_SCSI_STATUS_CHECK_CONDITION, SPDK_SCSI_SENSE_MEDIUM_ERROR },
		{ SPDK_BDEV_IO_STATUS_FAILED, 0, 0 },
	};
	struct dnv_stripe_member *m2;
	struct spdk_bdev_io *b, *b2;
	struct fake_io *f;
	uint64_t x, le;
	uint32_t k;

	/* Three members of 32 blocks, a unit of 8: 96 blocks. */
	io_setup(3, 32, U8);
	ut_get_ch(1);
	ut_get_ch(2);
	m2 = &g_ss->members[2];

	/* Every block goes to the member and offset of DESIGN 2.2. */
	for (x = 0; x < 96; x++) {
		b = ut_io(1 + x % 2, x % 3 ? SPDK_BDEV_IO_TYPE_WRITE : SPDK_BDEV_IO_TYPE_READ, x, 1);
		f = fio_find(NULL, -1);
		SPDK_CU_ASSERT_FATAL(f != NULL && g_nfios == 1);
		CU_ASSERT(f->fm == g_m[(x / 8) % 3]);
		CU_ASSERT(f->off == (x / 24) * 8 + x % 8 && f->num == 1);
		CU_ASSERT(f->op == (x % 3 ? FOP_WRITE : FOP_READ));
		CU_ASSERT(f->thread == (int)(1 + x % 2));
		fio_ok(f);
		CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
		CU_ASSERT(host_of(b)->thread == (int)(1 + x % 2));
		host_free(b);
	}

	/* Stripe block 11 is block 3 of member 1; block 50 is block 18 of
	 * member 0. Both at once, on two threads. */
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 11, 2);
	f = fio_find(NULL, -1);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->fm == g_m[1] && f->op == FOP_WRITE && f->off == 3 && f->num == 2 && f->thread == 1);
	CU_ASSERT(sch(1)->m[1].inflight == 1);
	CU_ASSERT(!host_done(b));
	b2 = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 50, 6);
	f = fio_find(g_m[0], FOP_READ);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 18 && f->num == 6 && f->thread == 2);
	fio_ok(fio_find(g_m[1], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS && host_of(b)->thread == 1);
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(host_of(b2)->status == SPDK_BDEV_IO_STATUS_SUCCESS && host_of(b2)->thread == 2);
	check_inflight_zero();
	host_free(b);
	host_free(b2);

	/* Every status passes up as it is, with its detail (DESIGN 5.4). */
	for (k = 0; k < SPDK_COUNTOF(cases); k++) {
		b = ut_io(1, k % 2 ? SPDK_BDEV_IO_TYPE_READ : SPDK_BDEV_IO_TYPE_WRITE, 20, 1);
		f = fio_find(g_m[2], -1);
		SPDK_CU_ASSERT_FATAL(f != NULL);
		CU_ASSERT(f->off == 4 && f->num == 1);
		fio_complete(f, cases[k].status, cases[k].a, cases[k].b);
		CU_ASSERT(host_of(b)->ncompl == 1);
		CU_ASSERT(host_of(b)->status == cases[k].status);
		le = dnv_stripe_stat_get(&m2->last_error);
		CU_ASSERT(dnv_stripe_err_status(le) == cases[k].status);
		switch (cases[k].status) {
		case SPDK_BDEV_IO_STATUS_NVME_ERROR:
			CU_ASSERT(b->internal.error.nvme.sct == (uint32_t)cases[k].a);
			CU_ASSERT(b->internal.error.nvme.sc == (uint32_t)cases[k].b);
			CU_ASSERT(b->internal.error.nvme.cdw0 == UT_CDW0);
			CU_ASSERT(dnv_stripe_err_byte(le, 1) == (uint32_t)cases[k].a);
			CU_ASSERT(dnv_stripe_err_byte(le, 2) == (uint32_t)cases[k].b);
			CU_ASSERT(dnv_stripe_err_high(le) == UT_CDW0);
			break;
		case SPDK_BDEV_IO_STATUS_AIO_ERROR:
			CU_ASSERT(b->internal.error.aio_result == cases[k].a);
			CU_ASSERT((int32_t)dnv_stripe_err_high(le) == cases[k].a);
			break;
		case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
			CU_ASSERT(b->internal.error.scsi.sc == (uint8_t)cases[k].a);
			CU_ASSERT(b->internal.error.scsi.sk == (uint8_t)cases[k].b);
			CU_ASSERT(b->internal.error.scsi.asc == 0x11 && b->internal.error.scsi.ascq == 0x22);
			CU_ASSERT(dnv_stripe_err_byte(le, 4) == 0x22);
			break;
		default:
			break;
		}
		CU_ASSERT(dnv_stripe_stat_get(&m2->errors) == k + 1);
		/* The member stays present (DESIGN 9). */
		CU_ASSERT(dnv_stripe_mstate(m2) == DNV_STRIPE_PRESENT);
		host_free(b);
	}
	CU_ASSERT(dnv_stripe_stat_get(&m2->refused) == 0);
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[1].errors) == 0);

	/* A read without a buffer gets one first. */
	b = host_io(&g_ss->bdev, SPDK_BDEV_IO_TYPE_READ, 17, 2);
	host_of(b)->iov.iov_base = NULL;
	host_submit(1, g_sch[1], b);
	CU_ASSERT(host_of(b)->got_buf);
	f = fio_find(g_m[2], FOP_READ);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 1 && f->num == 2);
	fio_ok(f);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(b);
	check_inflight_zero();
	io_teardown();
}

/* ------------------------------------------------------------------ */
/* 4. rw crossing                                                      */
/* ------------------------------------------------------------------ */

static void
test_rw_crossing(void)
{
	static const struct {
		int type;
		uint64_t off, num;
	} cases[] = {
		{ SPDK_BDEV_IO_TYPE_READ, 6, 4 },	/* unit 0 into unit 1 */
		{ SPDK_BDEV_IO_TYPE_WRITE, 14, 4 },	/* unit 1 into unit 2 */
		{ SPDK_BDEV_IO_TYPE_WRITE, 0, 9 },	/* longer than a unit */
		{ SPDK_BDEV_IO_TYPE_WRITE, 95, 2 },	/* past the end */
		{ SPDK_BDEV_IO_TYPE_READ, 96, 1 },	/* outside */
	};
	struct spdk_bdev_io *b;
	uint32_t k, i;

	io_setup(3, 32, U8);
	ut_get_ch(1);
	for (k = 0; k < SPDK_COUNTOF(cases); k++) {
		b = ut_io(1, cases[k].type, cases[k].off, cases[k].num);
		CU_ASSERT(host_of(b)->ncompl == 1);
		CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
		CU_ASSERT(g_nfios == 0 && g_nsubmits == 0);
		host_free(b);
	}
	for (i = 0; i < 3; i++) {
		CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[i].refused) == 0);
		CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[i].errors) == 0);
	}
	check_inflight_zero();
	io_teardown();
}

/* ------------------------------------------------------------------ */
/* 5. pieces                                                           */
/* ------------------------------------------------------------------ */

#define UT_CLUSTER	8	/* a fake cluster of 8 blocks */

static uint32_t g_rand = 12345;

static uint32_t
ut_rand(void)
{
	g_rand = g_rand * 1103515245u + 12345u;
	return (g_rand >> 8) & 0xffffffu;
}

/* Submit an Unmap or Write Zeroes over [a, b) on thread 1 and check its
 * pieces: one per member with a non-empty share, of the same type, in member
 * order, each the member's whole share; then complete them in a shuffled
 * order: the parent ends with the last. */
static void
pieces_check(int type, uint64_t a, uint64_t b)
{
	struct fake_io *f, *list[DNV_STRIPE_MAX_MEMBERS];
	struct spdk_bdev_io *h;
	uint64_t first[DNV_STRIPE_MAX_MEMBERS], num[DNV_STRIPE_MAX_MEMBERS];
	uint64_t before[DNV_STRIPE_MAX_MEMBERS], prev_seq = 0;
	int op = type == SPDK_BDEV_IO_TYPE_UNMAP ? FOP_UNMAP : FOP_WZ;
	uint32_t n = g_ss->n, i, want = 0, got = 0, j;
	uint64_t *ctr;

	for (i = 0; i < n; i++) {
		num[i] = dnv_stripe_map_share(a, b, i, n, g_ss->shift, &first[i]);
		want += num[i] != 0;
		ctr = op == FOP_UNMAP ? &g_ss->members[i].unmaps : &g_ss->members[i].write_zeroes;
		before[i] = dnv_stripe_stat_get(ctr);
	}
	h = ut_io(1, type, a, b - a);
	CU_ASSERT(g_nfios == (int)want);
	TAILQ_FOREACH(f, &g_fios, link) {
		/* In member order: submit order follows the member index. */
		for (i = 0; i < n && f->fm != g_m[i]; i++) {
		}
		SPDK_CU_ASSERT_FATAL(i < n);
		CU_ASSERT(f->op == op);
		CU_ASSERT(num[i] != 0 && f->off == first[i] && f->num == num[i]);
		CU_ASSERT(f->seq > prev_seq);
		CU_ASSERT(got == 0 || list[got - 1]->fm < f->fm);
		prev_seq = f->seq;
		SPDK_CU_ASSERT_FATAL(got < DNV_STRIPE_MAX_MEMBERS);
		list[got++] = f;
	}
	for (i = 0; i < n; i++) {
		ctr = op == FOP_UNMAP ? &g_ss->members[i].unmaps : &g_ss->members[i].write_zeroes;
		CU_ASSERT(dnv_stripe_stat_get(ctr) == before[i] + (num[i] != 0));
	}
	/* Shuffle, then complete: the parent ends after the last piece. */
	for (i = got; i > 1; i--) {
		j = ut_rand() % i;
		f = list[i - 1];
		list[i - 1] = list[j];
		list[j] = f;
	}
	for (i = 0; i < got; i++) {
		CU_ASSERT(!host_done(h));
		fio_ok(list[i]);
	}
	CU_ASSERT(host_of(h)->ncompl == 1 && host_of(h)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	check_inflight_zero();
	host_free(h);
}

static void
test_pieces(void)
{
	static const uint32_t ns[] = { 3, 4 };
	static const uint32_t units[] = { 2, UT_CLUSTER };	/* u below and equal to a cluster */
	struct spdk_bdev_io *b;
	uint64_t a, len, size, first, num;
	uint32_t k, j, r, i;
	int runs, before;

	for (k = 0; k < SPDK_COUNTOF(ns); k++) {
		for (j = 0; j < SPDK_COUNTOF(units); j++) {
			/* Members of 6 fake clusters. */
			io_setup(ns[k], 6 * UT_CLUSTER, (uint64_t)units[j] * UT_BS);
			ut_get_ch(1);
			size = g_ss->size_blocks;
			for (r = 0; r < 64; r++) {
				a = ut_rand() % size;
				len = 1 + ut_rand() % (size - a);
				pieces_check(r % 2 ? SPDK_BDEV_IO_TYPE_UNMAP : SPDK_BDEV_IO_TYPE_WRITE_ZEROES,
					     a, a + len);
			}
			pieces_check(SPDK_BDEV_IO_TYPE_UNMAP, 0, size);
			pieces_check(SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 1, 2);

			/* DESIGN 2.4: a discard aligned to N x C gives every member
			 * whole clusters, whatever u is. */
			for (i = 0; i < ns[k]; i++) {
				num = dnv_stripe_map_share(ns[k] * UT_CLUSTER, 3 * ns[k] * UT_CLUSTER, i,
							   ns[k], g_ss->shift, &first);
				CU_ASSERT(first == UT_CLUSTER && num == 2 * UT_CLUSTER);
			}
			io_teardown();
		}
	}

	/* The first failure in completion order wins, with its detail; a later
	 * failure does not change it (DESIGN 5.3). Three members of 32 blocks,
	 * unit 8: blocks 4 to 35 touch all three. */
	io_setup(3, 32, U8);
	ut_get_ch(1);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_UNMAP, 4, 32);
	CU_ASSERT(g_nfios == 3);
	fio_complete(fio_find(g_m[2], -1), SPDK_BDEV_IO_STATUS_AIO_ERROR, -EIO, 0);
	fio_complete(fio_find(g_m[1], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC,
		     SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(!host_done(b));
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(host_of(b)->ncompl == 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_AIO_ERROR);
	CU_ASSERT(b->internal.error.aio_result == -EIO);
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[1].errors) == 1);
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[2].errors) == 1);
	CU_ASSERT(dnv_stripe_err_status(dnv_stripe_stat_get(&g_ss->members[1].last_error)) ==
		  SPDK_BDEV_IO_STATUS_NVME_ERROR);
	host_free(b);

	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 4, 32);
	fio_complete(fio_find(g_m[1], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_MEDIA_ERROR,
		     SPDK_NVME_SC_UNRECOVERED_READ_ERROR);
	fio_complete(fio_find(g_m[0], -1), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	fio_complete(fio_find(g_m[2], -1), SPDK_BDEV_IO_STATUS_AIO_ERROR, -EIO, 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_NVME_ERROR);
	CU_ASSERT(b->internal.error.nvme.sct == SPDK_NVME_SCT_MEDIA_ERROR);
	CU_ASSERT(b->internal.error.nvme.sc == SPDK_NVME_SC_UNRECOVERED_READ_ERROR);
	CU_ASSERT(b->internal.error.nvme.cdw0 == UT_CDW0);
	host_free(b);
	check_inflight_zero();

	/* Nothing is sent after a failure: member 1 is short of memory and
	 * member 0 fails meanwhile. Freeing member 0's piece runs the retry at
	 * once, on that call stack, as SPDK does; the retry sends nothing, not
	 * even member 2's piece, and the parent completes once (the fake
	 * checks), with member 0's status. */
	g_m[1]->enomem = 1;
	before = g_m[2]->nsubmits;
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 4, 32);
	CU_ASSERT(g_nfios == 1 && g_nwaits == 1);
	CU_ASSERT(sch(1)->m[1].inflight == 1);
	runs = g_wait_runs;
	fio_complete(fio_find(g_m[0], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_MEDIA_ERROR,
		     SPDK_NVME_SC_UNRECOVERED_READ_ERROR);
	CU_ASSERT(g_wait_runs == runs + 1 && g_nwaits == 0);
	CU_ASSERT(g_nfios == 0);
	CU_ASSERT(g_m[2]->nsubmits == before);
	CU_ASSERT(host_of(b)->ncompl == 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_NVME_ERROR);
	CU_ASSERT(b->internal.error.nvme.sct == SPDK_NVME_SCT_MEDIA_ERROR);
	check_inflight_zero();
	host_free(b);

	/* A removed member in the range: its piece is failed by the stripe
	 * (the first failure); nothing is sent after it. */
	dnv_stripe_set_mstate(&g_ss->members[1], DNV_STRIPE_REMOVED);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_UNMAP, 4, 32);
	CU_ASSERT(g_nfios == 1);
	CU_ASSERT(fio_find(g_m[0], FOP_UNMAP) != NULL);
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[1].refused) == 1);
	CU_ASSERT(!host_done(b));
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	host_free(b);
	/* A range in the other members still works. */
	b = ut_io(1, SPDK_BDEV_IO_TYPE_UNMAP, 16, 8);
	fio_ok(fio_find(g_m[2], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(b);
	/* An empty range is no piece and succeeds. */
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 8, 0);
	CU_ASSERT(g_nfios == 0 && host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(b);
	dnv_stripe_set_mstate(&g_ss->members[1], DNV_STRIPE_PRESENT);
	check_inflight_zero();
	io_teardown();
}

/* ------------------------------------------------------------------ */
/* 6. capacity exceeded                                                */
/* ------------------------------------------------------------------ */

static void
check_capacity_exceeded(struct spdk_bdev_io *b)
{
	CU_ASSERT(host_of(b)->ncompl == 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_NVME_ERROR);
	CU_ASSERT(b->internal.error.nvme.sct == SPDK_NVME_SCT_GENERIC);
	CU_ASSERT(b->internal.error.nvme.sc == SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(b->internal.error.nvme.cdw0 == UT_CDW0);
}

static void
test_capacity_exceeded(void)
{
	struct spdk_bdev_io *w[4], *b;
	struct fake_io *f;
	uint32_t i, order;

	/* Four members of 32 blocks, unit 8; member 2 is a full slice. */
	io_setup(4, 32, U8);
	ut_get_ch(1);
	ut_get_ch(2);

	/* A write to each member; member 2 answers 0/0x81, the others work. */
	for (i = 0; i < 4; i++) {
		w[i] = ut_io(1 + i % 2, SPDK_BDEV_IO_TYPE_WRITE, 8 * i + 3, 2);
	}
	CU_ASSERT(g_nfios == 4);
	for (i = 0; i < 4; i++) {
		f = fio_find(g_m[i], FOP_WRITE);
		SPDK_CU_ASSERT_FATAL(f != NULL);
		CU_ASSERT(f->off == 3 && f->num == 2);
		if (i == 2) {
			fio_complete(f, SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC,
				     SPDK_NVME_SC_CAPACITY_EXCEEDED);
		} else {
			fio_ok(f);
		}
	}
	for (i = 0; i < 4; i++) {
		if (i == 2) {
			check_capacity_exceeded(w[i]);
		} else {
			CU_ASSERT(host_of(w[i])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
		}
		host_free(w[i]);
	}

	/* Another IO's Write Zeroes over all four members: member 2's piece
	 * answers 0/0x81, first and then last in completion order. */
	for (order = 0; order < 2; order++) {
		b = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 0, 64);
		CU_ASSERT(g_nfios == 4);
		if (order == 0) {
			fio_complete(fio_find(g_m[2], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR,
				     SPDK_NVME_SCT_GENERIC, SPDK_NVME_SC_CAPACITY_EXCEEDED);
		}
		for (i = 0; i < 4; i++) {
			if (i != 2) {
				fio_ok(fio_find(g_m[i], -1));
			}
		}
		if (order == 1) {
			CU_ASSERT(!host_done(b));
			fio_complete(fio_find(g_m[2], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR,
				     SPDK_NVME_SCT_GENERIC, SPDK_NVME_SC_CAPACITY_EXCEEDED);
		}
		check_capacity_exceeded(b);
		host_free(b);
	}
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[2].errors) == 3);
	CU_ASSERT(dnv_stripe_err_byte(dnv_stripe_stat_get(&g_ss->members[2].last_error), 2) ==
		  SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[0].errors) == 0);
	CU_ASSERT(dnv_stripe_mstate(&g_ss->members[2]) == DNV_STRIPE_PRESENT);

	/* An overwrite on member 2 still works. */
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	fio_ok(fio_find(g_m[2], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(b);
	check_inflight_zero();
	io_teardown();
}

/* ------------------------------------------------------------------ */
/* 7. nomem                                                            */
/* ------------------------------------------------------------------ */

static void
test_nomem(void)
{
	struct spdk_bdev_io *b, *b2;
	struct fake_io *f;
	uint64_t refused;
	uint32_t k;
	int runs;

	io_setup(4, 32, U8);
	ut_get_ch(1);
	ut_get_ch(2);

	/* -ENOMEM on a read and on a write: io_wait on that member (the fake
	 * checks bdev and channel), the count held; then resumed. */
	for (k = 0; k < 2; k++) {
		g_m[1]->enomem = 1;
		b = ut_io(1, k ? SPDK_BDEV_IO_TYPE_WRITE : SPDK_BDEV_IO_TYPE_READ, 9, 2);
		CU_ASSERT(g_nfios == 0 && g_nwaits == 1);
		CU_ASSERT(g_waits[0]->bdev == &g_m[1]->bdev);
		CU_ASSERT(sch(1)->m[1].inflight == 1);
		CU_ASSERT(!host_done(b));
		wait_fire();
		f = fio_find(g_m[1], k ? FOP_WRITE : FOP_READ);
		SPDK_CU_ASSERT_FATAL(f != NULL);
		CU_ASSERT(f->off == 1 && f->num == 2);
		fio_ok(f);
		CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
		check_inflight_zero();
		host_free(b);
	}

	/* The member removed while the piece waits: FAILED, once. */
	g_m[1]->enomem = 1;
	b = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 8, 1);
	CU_ASSERT(g_nwaits == 1);
	dnv_stripe_set_mstate(&g_ss->members[1], DNV_STRIPE_REMOVED);
	wait_fire();
	CU_ASSERT(g_nfios == 0);
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[1].refused) == 1);
	check_inflight_zero();
	host_free(b);
	dnv_stripe_set_mstate(&g_ss->members[1], DNV_STRIPE_PRESENT);

	/* The k-th of N pieces: members 0 and 1 are sent, member 2 waits,
	 * member 3 follows once it has memory; no piece twice. */
	g_m[2]->enomem = 1;
	b = ut_io(1, SPDK_BDEV_IO_TYPE_UNMAP, 0, 128);
	CU_ASSERT(g_nfios == 2 && g_nwaits == 1);
	CU_ASSERT(sch(1)->m[2].inflight == 1 && sch(1)->m[3].inflight == 0);
	wait_fire();
	CU_ASSERT(g_nfios == 4 && g_nwaits == 0);
	for (k = 0; k < 4; k++) {
		CU_ASSERT(fio_count(g_m[k], FOP_UNMAP) == 1);
		CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[k].unmaps) == 1);
	}
	while ((f = fio_find(NULL, -1)) != NULL) {
		CU_ASSERT(!host_done(b));
		fio_ok(f);
	}
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	check_inflight_zero();
	host_free(b);

	/* The retry runs inside the free of another piece (member 0's): it
	 * sends members 2 and 3 there; the parent completes once, after the
	 * last. */
	g_m[2]->enomem = 1;
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 0, 128);
	CU_ASSERT(g_nfios == 2 && g_nwaits == 1);
	runs = g_wait_runs;
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(g_wait_runs == runs + 1 && g_nwaits == 0);
	CU_ASSERT(g_nfios == 3 && !host_done(b));
	CU_ASSERT(fio_count(g_m[2], FOP_WZ) == 1 && fio_count(g_m[3], FOP_WZ) == 1);
	while ((f = fio_find(NULL, -1)) != NULL) {
		CU_ASSERT(!host_done(b));
		fio_ok(f);
	}
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	check_inflight_zero();
	host_free(b);

	/* The member removed while its piece waits, and its retry run inside
	 * the free of member 0's piece: the stripe fails it there, sends
	 * nothing more, and the parent completes FAILED once, after member 1's
	 * piece. Then the same with a refused submit. */
	for (k = 0; k < 2; k++) {
		g_m[2]->enomem = 1;
		b = ut_io(1, k ? SPDK_BDEV_IO_TYPE_WRITE_ZEROES : SPDK_BDEV_IO_TYPE_UNMAP, 0, 128);
		CU_ASSERT(g_nfios == 2 && g_nwaits == 1);
		if (k == 0) {
			dnv_stripe_set_mstate(&g_ss->members[2], DNV_STRIPE_REMOVED);
		} else {
			g_m[2]->submit_rc = -EIO;
		}
		refused = dnv_stripe_stat_get(&g_ss->members[2].refused);
		fio_ok(fio_find(g_m[0], -1));
		CU_ASSERT(g_nwaits == 0 && g_nfios == 1 && !host_done(b));
		fio_ok(fio_find(g_m[1], -1));
		CU_ASSERT(g_nfios == 0);
		CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
		CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[2].refused) == refused + 1);
		/* Member 3 had one Unmap and one Write Zeroes piece above. */
		CU_ASSERT(g_m[3]->nsubmits == 2);
		check_inflight_zero();
		host_free(b);
		dnv_stripe_set_mstate(&g_ss->members[2], DNV_STRIPE_PRESENT);
		g_m[2]->submit_rc = 0;
	}

	/* A thread's free runs the io_wait entries of that thread only: a free
	 * on thread 2 leaves thread 1's entry; one on thread 1, of another IO,
	 * resumes it there. */
	g_m[1]->enomem = 1;
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 9, 1);
	CU_ASSERT(g_nfios == 0 && g_nwaits == 1);
	b2 = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_ok(fio_find(g_m[0], -1));
	host_free(b2);
	CU_ASSERT(g_nwaits == 1 && g_nfios == 0);
	b2 = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	fio_ok(fio_find(g_m[0], -1));
	host_free(b2);
	CU_ASSERT(g_nwaits == 0);
	f = fio_find(g_m[1], FOP_WRITE);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->thread == 1 && f->off == 1);
	fio_ok(f);
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(b);

	/* Another submit error: refused, FAILED, nothing sent after it. */
	g_m[0]->submit_rc = -EINVAL;
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[0].refused) == 1);
	host_free(b);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 0, 128);
	CU_ASSERT(g_nfios == 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[0].refused) == 2);
	host_free(b);
	g_m[0]->submit_rc = 0;
	check_inflight_zero();
	io_teardown();
}

/* ------------------------------------------------------------------ */
/* 8. reset                                                            */
/* ------------------------------------------------------------------ */

static void
test_reset(void)
{
	struct spdk_io_channel *vch;
	struct dnv_stripe *v;
	struct fake_member *src;
	struct spdk_bdev_io *b, *w;
	int rc;

	io_setup(3, 32, U8);
	ut_get_ch(1);
	CU_ASSERT(g_ss->bdev.reset_io_drain_timeout == SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE);

	/* Idle, and with a write in flight: FAILED at once; no member sees a
	 * reset (the fakes have no reset at all), the write goes on. */
	b = ut_io(1, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(g_nsubmits == 0);
	host_free(b);
	w = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(g_nsubmits == 1 && g_nfios == 1 && !host_done(w));
	fio_ok(fio_find(g_m[1], -1));
	CU_ASSERT(host_of(w)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(b);
	host_free(w);
	check_inflight_zero();
	io_teardown();

	/* A view: the same, and the source sees nothing. */
	ut_setup();
	src = fm_new("src", 96);
	v = ut_view_new("v0", "src", 4, 1, U8, 1, &rc);
	SPDK_CU_ASSERT_FATAL(v != NULL);
	CU_ASSERT(v->bdev.reset_io_drain_timeout == SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE);
	vch = ut_ch_of(v, 2);
	b = io_on(v, vch, 2, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(src->nsubmits == 0 && g_nfios == 0);
	host_free(b);
	ch_put(vch, 2);
	ut_delete(v);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 9. types and fields                                                 */
/* ------------------------------------------------------------------ */

static void
test_types_fields(void)
{
	struct fake_member *src;
	struct dnv_stripe *v;
	struct spdk_bdev_io *b;
	struct spdk_bdev *sb;
	bool want;
	int t, rc;

	/* The IO context is the concat's shape and below 128 bytes (DESIGN
	 * 5.6). */
	CU_ASSERT(dnv_stripe_get_ctx_size() == (int)sizeof(struct dnv_stripe_io));
	CU_ASSERT(dnv_stripe_get_ctx_size() <= 128);
	CU_ASSERT(dnv_stripe_if.get_ctx_size == dnv_stripe_get_ctx_size);
	CU_ASSERT(dnv_stripe_if.examine_config == NULL && dnv_stripe_if.examine_disk == NULL);

	ut_setup();
	g_m[0] = fm_new("m0", 64);
	g_m[1] = fm_new("m1", 64);
	g_m[2] = fm_new("m2", 64);
	g_m[1]->bdev.required_alignment = 12;
	g_m[2]->bdev.required_alignment = 9;
	g_ss = ut_create("s0", 3, g_m, U8);
	sb = &g_ss->bdev;
	for (t = 0; t < SPDK_BDEV_NUM_IO_TYPES; t++) {
		want = t == SPDK_BDEV_IO_TYPE_READ || t == SPDK_BDEV_IO_TYPE_WRITE ||
		       t == SPDK_BDEV_IO_TYPE_UNMAP || t == SPDK_BDEV_IO_TYPE_WRITE_ZEROES;
		CU_ASSERT(sb->fn_table->io_type_supported(g_ss, (enum spdk_bdev_io_type)t) == want);
	}
	CU_ASSERT(!sb->fn_table->io_type_supported(g_ss, SPDK_BDEV_IO_TYPE_RESET));
	CU_ASSERT(!sb->fn_table->io_type_supported(g_ss, SPDK_BDEV_IO_TYPE_FLUSH));
	CU_ASSERT(strcmp(sb->name, "s0") == 0 && strcmp(sb->product_name, "dnv_stripe") == 0);
	CU_ASSERT(sb->module == &dnv_stripe_if && sb->ctxt == g_ss);
	CU_ASSERT(sb->blocklen == UT_BS && sb->blockcnt == 3 * 64);
	CU_ASSERT(sb->write_cache == 0);
	CU_ASSERT(sb->optimal_io_boundary == 8 && sb->split_on_optimal_io_boundary);
	CU_ASSERT(sb->max_unmap == 0 && sb->max_write_zeroes == 0);
	CU_ASSERT(sb->required_alignment == 12);
	CU_ASSERT(sb->phys_blocklen == 0);
	CU_ASSERT(sb->md_len == 0 && sb->max_rw_size == 0);
	CU_ASSERT(sb->reset_io_drain_timeout == SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE);
	CU_ASSERT(!spdk_uuid_is_null(&sb->uuid));
	CU_ASSERT(g_ss->n == 3 && g_ss->nslots == 3 && g_ss->shift == 3);

	/* A type it does not advertise fails, and reaches no member. */
	ut_get_ch(1);
	CU_ASSERT(sb->fn_table->get_io_channel(g_ss) == g_sch[1]);
	spdk_put_io_channel(g_sch[1]);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_FLUSH, 0, 8);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	host_free(b);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_COPY, 0, 8);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	host_free(b);
	CU_ASSERT(g_nsubmits == 0);
	ut_delete(g_ss);

	/* A view: READ only; the source's alignment; |S| / N blocks. */
	src = fm_new("src", 4 * 8 * 5);
	src->bdev.required_alignment = 12;
	v = ut_view_new("v0", "src", 4, 3, U8, 7, &rc);
	SPDK_CU_ASSERT_FATAL(v != NULL);
	sb = &v->bdev;
	for (t = 0; t < SPDK_BDEV_NUM_IO_TYPES; t++) {
		CU_ASSERT(sb->fn_table->io_type_supported(v, (enum spdk_bdev_io_type)t) ==
			  (t == SPDK_BDEV_IO_TYPE_READ));
	}
	CU_ASSERT(strcmp(sb->product_name, "dnv_stripe_view") == 0 && sb->module == &dnv_stripe_if);
	CU_ASSERT(sb->blocklen == UT_BS && sb->blockcnt == 8 * 5);
	CU_ASSERT(sb->write_cache == 0);
	CU_ASSERT(sb->optimal_io_boundary == 8 && sb->split_on_optimal_io_boundary);
	CU_ASSERT(sb->max_unmap == 0 && sb->max_write_zeroes == 0);
	CU_ASSERT(sb->required_alignment == 12);
	CU_ASSERT(sb->reset_io_drain_timeout == SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE);
	{
		struct spdk_uuid u7 = ut_uuid(7);

		CU_ASSERT(spdk_uuid_compare(&sb->uuid, &u7) == 0);
	}
	CU_ASSERT(v->n == 4 && v->index == 3 && v->nslots == 1);
	ut_delete(v);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 10. channel create                                                  */
/* ------------------------------------------------------------------ */

static void
test_channel_create(void)
{
	struct spdk_io_channel *ch;
	struct fake_member *src;
	struct spdk_bdev_io *b;
	struct dnv_stripe *v;
	int i, rc;

	io_setup(3, 32, U8);

	/* Member 1 refuses a channel on thread 2: the create fails and leaks
	 * nothing. */
	g_m[1]->fail_ch_thread = 2;
	set_thread(2);
	ch = spdk_get_io_channel(g_ss);
	CU_ASSERT(ch == NULL);
	poll_threads();
	for (i = 0; i < 3; i++) {
		CU_ASSERT(g_m[i]->nch == 0);
	}
	CU_ASSERT(g_m[0]->nch_created == 1 && g_m[2]->nch_created == 0);
	g_m[1]->fail_ch_thread = -1;

	/* A channel created after a REMOVE skips that slot and fails IO to its
	 * units; the others work. */
	dnv_stripe_set_mstate(&g_ss->members[1], DNV_STRIPE_REMOVED);
	ut_get_ch(3);
	CU_ASSERT(sch(3)->m[0].ch != NULL && sch(3)->m[1].ch == NULL && sch(3)->m[2].ch != NULL);
	CU_ASSERT(g_m[1]->nch == 0);
	b = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE, 8 + 24, 1);	/* unit 4: member 1 */
	CU_ASSERT(g_nfios == 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[1].refused) == 1);
	host_free(b);
	b = ut_io(3, SPDK_BDEV_IO_TYPE_READ, 16, 1);		/* unit 2: member 2 */
	fio_ok(fio_find(g_m[2], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(b);
	b = ut_io(3, SPDK_BDEV_IO_TYPE_UNMAP, 0, 24);
	CU_ASSERT(g_nfios == 1 && fio_find(g_m[0], FOP_UNMAP) != NULL);
	fio_ok(fio_find(g_m[0], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(g_m[2]->nsubmits == 1);
	host_free(b);
	check_inflight_zero();
	io_teardown();

	/* A view whose source refuses a channel. */
	ut_setup();
	src = fm_new("src", 96);
	v = ut_view_new("v0", "src", 3, 0, U8, 1, &rc);
	SPDK_CU_ASSERT_FATAL(v != NULL);
	src->fail_ch_thread = UT_ALL_THREADS;
	set_thread(1);
	CU_ASSERT(spdk_get_io_channel(v) == NULL);
	poll_threads();
	CU_ASSERT(src->nch == 0);
	src->fail_ch_thread = -1;
	ut_delete(v);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 11. view                                                            */
/* ------------------------------------------------------------------ */

static void
test_view(void)
{
	static const int wtypes[] = { SPDK_BDEV_IO_TYPE_WRITE, SPDK_BDEV_IO_TYPE_UNMAP,
				      SPDK_BDEV_IO_TYPE_WRITE_ZEROES };
	struct spdk_io_channel *vch[4];
	struct dnv_stripe *v[4];
	struct fake_member *src;
	struct spdk_bdev_io *b;
	struct fake_io *f;
	uint64_t m, x, rows;
	char name[16];
	uint32_t i, k, bad = 0;
	int rc, before;

	/* The stripe map over the N view maps is the identity (DESIGN 2.5),
	 * on every block of 3 rows, for several geometries. */
	for (k = 2; k <= 8; k++) {
		rows = 3 * (uint64_t)k * 8;
		for (x = 0; x < rows; x++) {
			i = dnv_stripe_map_member(x, k, 3, &m);
			bad += dnv_stripe_map_view(m, i, k, 3) != x;
		}
	}
	CU_ASSERT(bad == 0);

	/* Four views of a stripe (4, 8 blocks) over a source of 3 rows. */
	ut_setup();
	src = fm_new("src", 3 * 4 * 8);
	for (i = 0; i < 4; i++) {
		snprintf(name, sizeof(name), "v%u", i);
		v[i] = ut_view_new(name, "src", 4, i, U8, 10 + i, &rc);
		SPDK_CU_ASSERT_FATAL(v[i] != NULL);
		CU_ASSERT(v[i]->bdev.blockcnt == 24);
		vch[i] = ut_ch_of(v[i], 1 + i % 3);
	}

	/* View i's block m is source block ((m / u) N + i) u + m mod u: one
	 * source read each, on the view's thread. */
	for (i = 0; i < 4; i++) {
		for (m = 0; m < 24; m++) {
			b = io_on(v[i], vch[i], 1 + i % 3, SPDK_BDEV_IO_TYPE_READ, m, 1);
			f = fio_find(src, -1);
			SPDK_CU_ASSERT_FATAL(f != NULL && g_nfios == 1);
			CU_ASSERT(f->op == FOP_READ && f->num == 1);
			CU_ASSERT(f->off == ((m / 8) * 4 + i) * 8 + m % 8);
			CU_ASSERT(f->thread == (int)(1 + i % 3));
			fio_ok(f);
			CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
			host_free(b);
		}
	}
	/* Reading the stripe's block x through the view of its member gives
	 * source block x: the stripe over the views reads the source unchanged. */
	for (x = 0; x < 96; x++) {
		i = dnv_stripe_map_member(x, 4, 3, &m);
		b = io_on(v[i], vch[i], 1 + i % 3, SPDK_BDEV_IO_TYPE_READ, m, 1);
		f = fio_find(src, -1);
		SPDK_CU_ASSERT_FATAL(f != NULL);
		CU_ASSERT(f->off == x);
		fio_ok(f);
		host_free(b);
	}

	/* A read inside a unit is one source read. */
	b = io_on(v[2], vch[2], 3, SPDK_BDEV_IO_TYPE_READ, 9, 7);
	CU_ASSERT(g_nfios == 1);
	f = fio_find(src, FOP_READ);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == (1 * 4 + 2) * 8 + 1 && f->num == 7);
	/* The source's status is copied. */
	fio_complete(f, SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_PATH,
		     SPDK_NVME_SC_ASYMMETRIC_ACCESS_INACCESSIBLE);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_NVME_ERROR);
	CU_ASSERT(b->internal.error.nvme.sct == SPDK_NVME_SCT_PATH);
	CU_ASSERT(b->internal.error.nvme.sc == SPDK_NVME_SC_ASYMMETRIC_ACCESS_INACCESSIBLE);
	CU_ASSERT(b->internal.error.nvme.cdw0 == UT_CDW0);
	CU_ASSERT(dnv_stripe_stat_get(&v[2]->members[0].errors) == 1);
	host_free(b);
	b = io_on(v[0], vch[0], 1, SPDK_BDEV_IO_TYPE_READ, 0, 8);
	fio_complete(fio_find(src, -1), SPDK_BDEV_IO_STATUS_AIO_ERROR, -EIO, 0);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_AIO_ERROR);
	CU_ASSERT(b->internal.error.aio_result == -EIO);
	host_free(b);
	/* A read across a unit end fails and sends nothing. */
	b = io_on(v[1], vch[1], 2, SPDK_BDEV_IO_TYPE_READ, 7, 2);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED && g_nfios == 0);
	host_free(b);

	/* A write, Unmap or Write Zeroes reaches nothing. */
	before = src->nsubmits;
	for (k = 0; k < SPDK_COUNTOF(wtypes); k++) {
		b = io_on(v[k], vch[k], 1 + k % 3, wtypes[k], 0, 1);
		CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
		host_free(b);
	}
	CU_ASSERT(src->nsubmits == before && g_nfios == 0);
	for (i = 0; i < 4; i++) {
		CU_ASSERT(dnv_stripe_stat_get(&v[i]->members[0].refused) == 0);
	}

	for (i = 0; i < 4; i++) {
		ch_put(vch[i], 1 + i % 3);
		ut_delete(v[i]);
	}
	ut_teardown();
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;

	CU_initialize_registry();
	suite = CU_add_suite("stripe_io", NULL, NULL);
	CU_ADD_TEST(suite, test_block_map);
	CU_ADD_TEST(suite, test_range_map);
	CU_ADD_TEST(suite, test_rw_status);
	CU_ADD_TEST(suite, test_rw_crossing);
	CU_ADD_TEST(suite, test_pieces);
	CU_ADD_TEST(suite, test_capacity_exceeded);
	CU_ADD_TEST(suite, test_nomem);
	CU_ADD_TEST(suite, test_reset);
	CU_ADD_TEST(suite, test_types_fields);
	CU_ADD_TEST(suite, test_channel_create);
	CU_ADD_TEST(suite, test_view);

	allocate_threads(UT_NTHREADS);
	set_thread(0);
	nfail = spdk_ut_run_tests(argc, argv, NULL);
	return ut_main_end(nfail);
}
