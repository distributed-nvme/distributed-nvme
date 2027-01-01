/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of the IO side of dnv_gate (gate/design/DESIGN.md 11, rows 1 to
 * 10, 5a, 5b, 5c, 24 and 27): module/dnv_gate.c, dnv_gate_io.c and
 * dnv_gate_rpc.c, #included, on SPDK's simulated threads:
 *
 *   thread 0      the app thread (the gate thread): the module's calls, the
 *                 gate poller, walk ends;
 *   threads 1-3   hold gate channels (standing in for the bdev layer's) and
 *                 submit IO.
 *
 * The bdev layer is faked (gate_ut_fakes.h): bases are fake bdevs whose IO
 * the test completes with chosen statuses; time moves with spdk_delay_us.
 *
 * Run with "make unit-run" or "make UT=gate_io_ut unit-run".
 */
#include "spdk_internal/cunit.h"
#include "spdk_internal/mock.h"
#include "spdk_internal/thread.h"
#include "common/lib/ut_multithread.c"

#include "dnv_gate.c"
#include "dnv_gate_io.c"
#include "dnv_gate_rpc.c"

#include "gate_ut_fakes.h"

#define NB	1024	/* blocks of the gate and of b0 */

static struct fake_base *g_b0;

/* A gate g0 over a base b0 of NB blocks, hold on error as given, with
 * channels on threads 1 to 3. */
static void
io_setup(bool hold_on_error)
{
	int rc;

	g_b0 = fb_new("b0", NB);
	g_g = ut_gate_new("g0", NB, "b0", hold_on_error, &rc);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_g != NULL);
	ut_get_ch(1);
	ut_get_ch(2);
	ut_get_ch(3);
	poll_threads();
}

static void
io_teardown(void)
{
	poll_threads();
	fio_ok_all();
	poll_threads();
	if (g_g != NULL) {
		ut_delete(g_g);
	}
	ut_teardown();
}


/* Row 1: the five IO types; no write cache; no base: 3/0x02 whatever the
 * mode, also while a release drains. */
static void
test_types(void)
{
	struct spdk_bdev_io *b[2];
	struct dnv_gate *g;
	int rc, t;

	CU_ASSERT(dnv_gate_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_READ));
	CU_ASSERT(dnv_gate_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_WRITE));
	CU_ASSERT(dnv_gate_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_UNMAP));
	CU_ASSERT(dnv_gate_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_WRITE_ZEROES));
	CU_ASSERT(dnv_gate_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_RESET));
	CU_ASSERT(!dnv_gate_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_FLUSH));
	CU_ASSERT(!dnv_gate_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_ABORT));
	CU_ASSERT(!dnv_gate_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_COMPARE));
	CU_ASSERT(!dnv_gate_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_NVME_IO));
	CU_ASSERT(!dnv_gate_io_type_supported(NULL, SPDK_BDEV_IO_TYPE_ZCOPY));
	/* The per-IO context stays small (README section 9). */
	CU_ASSERT(dnv_gate_get_ctx_size() <= 64);

	g = ut_gate_new("g0", NB, NULL, true, &rc);
	SPDK_CU_ASSERT_FATAL(g != NULL);
	g_g = g;
	CU_ASSERT(g->bdev.write_cache == 0);
	CU_ASSERT(g->bdev.blocklen == 4096);
	CU_ASSERT(g->bdev.blockcnt == NB);
	CU_ASSERT(g->bdev.reset_io_drain_timeout == 0);
	CU_ASSERT(g->state == DNV_GATE_NO_BASE);
	for (t = 1; t <= 2; t++) {
		ut_get_ch(t);
	}
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 8);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 8, 8);
	poll_threads();
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(host_st(b[1]) == ST_ANA);
	CU_ASSERT(host_of(b[1])->thread == 2);
	CU_ASSERT(g_nlog == 0);
	free_ios(b, 2);
	/* ... whatever the mode (DESIGN 1.7): fail_writes and fail_all(0/0x0b). */
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_WRITES, 0) == 0);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 8);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 8, 8);
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(host_st(b[1]) == ST_ANA);
	free_ios(b, 2);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_ALL, DNV_GATE_ST(0, 0x0b)) == 0);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 8);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 8, 8);
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(host_st(b[1]) == ST_ANA);
	CU_ASSERT(g_nlog == 0);
	free_ios(b, 2);
	io_teardown();

	/* ... and while a release drains the base (a delete here). */
	io_setup(true);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_WRITES, 0) == 0);
	set_thread(0);
	dnv_gate_delete("g0", NULL, NULL);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_RELEASING);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	CU_ASSERT(host_st(b[1]) == ST_ANA);
	fio_ok(fio_of(b[0]));
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_NO_BASE);
	ut_put_all_ch();
	set_thread(0);
	CU_ASSERT(g_g->bdev.fn_table->destruct(g_g->bdev.ctxt) == 1);
	poll_threads();
	g_g = NULL;
	free_ios(b, 2);
	io_teardown();
}

/* Row 2: forwarded unchanged; base statuses copied with hold-on-error off;
 * no-space passes without a hold with it on, also while held. */
static void
test_pass(void)
{
	static const int types[4] = { SPDK_BDEV_IO_TYPE_READ, SPDK_BDEV_IO_TYPE_WRITE,
				      SPDK_BDEV_IO_TYPE_UNMAP, SPDK_BDEV_IO_TYPE_WRITE_ZEROES
				    };
	static const int fops[4] = { FOP_READ, FOP_WRITE, FOP_UNMAP, FOP_WZ };
	struct spdk_bdev_io *b[8];
	struct fake_io *f;
	int i;

	io_setup(false);
	for (i = 0; i < 4; i++) {
		b[i] = ut_io(1 + i % 3, types[i], 16 * i, 4 + i);
		f = fio_of(b[i]);
		SPDK_CU_ASSERT_FATAL(f != NULL);
		CU_ASSERT(f->op == fops[i]);
		CU_ASSERT(f->off == (uint64_t)(16 * i));
		CU_ASSERT(f->num == (uint64_t)(4 + i));
		CU_ASSERT(f->thread == 1 + i % 3);
		CU_ASSERT(gch(1 + i % 3)->inflight == 1 || i == 3);
		fio_ok(f);
		CU_ASSERT(host_done(b[i]) && host_of(b[i])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	}
	free_ios(b, 4);

	/* Hold-on-error off: the base's status, unchanged. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	b[2] = ut_io(3, SPDK_BDEV_IO_TYPE_READ, 2, 1);
	b[3] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 3, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	fio_complete(fio_of(b[2]), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_PATH, 0x03);
	fio_complete(fio_of(b[3]), SPDK_BDEV_IO_STATUS_AIO_ERROR, -EIO, 0);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(host_st(b[0]) == ST_IDE);
	CU_ASSERT(host_st(b[1]) == ST_CAP);
	CU_ASSERT(host_st(b[2]) == DNV_GATE_ST(SPDK_NVME_SCT_PATH, 0x03));
	CU_ASSERT(host_of(b[3])->status == SPDK_BDEV_IO_STATUS_AIO_ERROR);
	CU_ASSERT(b[3]->internal.error.aio_result == -EIO);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 0);
	free_ios(b, 4);
	io_teardown();

	/* Hold-on-error on: no-space passes without a hold. */
	io_setup(true);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_AIO_ERROR, -ENOSPC, 0);
	CU_ASSERT(host_st(b[0]) == ST_CAP);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_AIO_ERROR);
	CU_ASSERT(b[1]->internal.error.aio_result == -ENOSPC);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	CU_ASSERT(dnv_gate_queued(g_g) == 0);
	free_ios(b, 2);

	/* ... also while held: a hold, then an IO still in flight ends with
	 * no-space. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	CU_ASSERT(!host_done(b[0]));
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(host_st(b[1]) == ST_CAP);
	CU_ASSERT(dnv_gate_queued(g_g) == 1);
	free_ios(&b[1], 1);
	CU_ASSERT(ut_resume("g0", NULL, -1, &(struct ut_res) {}) == 0);
	fio_ok(fio_of(b[0]));
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 1);
	io_teardown();
}

/* Row 3: -ENOMEM: retry through the wait entry; later IO of the channel
 * behind it; the retried IO checks the lease and the mode again. */
static void
test_nomem(void)
{
	struct spdk_bdev_io *b[4];
	struct ut_res r;

	io_setup(true);
	g_b0->enomem = 1;
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(g_nwaits == 1);
	CU_ASSERT(g_nlog == 0);
	CU_ASSERT(gch(1)->inflight == 1);
	b[1] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	/* Behind it, though the base has memory again. */
	CU_ASSERT(g_nlog == 0);
	CU_ASSERT(gch(1)->inflight == 2);
	/* Another channel is not held up. */
	b[2] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 2, 1);
	CU_ASSERT(g_nlog == 1 && g_log[0] == b[2]);
	wait_fire();
	CU_ASSERT(g_nlog == 3);
	CU_ASSERT(g_log[1] == b[0] && g_log[2] == b[1]);
	CU_ASSERT(fio_ok_all() == 3);
	CU_ASSERT(gch(1)->inflight == 0);
	free_ios(b, 3);

	/* The lease is checked again when the IO leaves the wait. */
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_set_lease("g0", "pool1", 7, false, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0 && !r.ans.lost);
	g_b0->enomem = 1;
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	g_lease_flag = 1;
	wait_fire();
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(gch(1)->inflight == 0);
	g_lease_flag = 0;
	free_ios(b, 1);

	/* ... and the mode. */
	g_b0->enomem = 1;
	b[0] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_WRITES, 0) == 0);
	wait_fire();
	CU_ASSERT(host_st(b[0]) == ST_IDE);
	CU_ASSERT(gch(2)->inflight == 0);
	free_ios(b, 1);
	g_nlog = 0;
	io_teardown();
}

/* Row 4: the modes. */
static void
test_modes(void)
{
	static const int types[4] = { SPDK_BDEV_IO_TYPE_READ, SPDK_BDEV_IO_TYPE_WRITE,
				      SPDK_BDEV_IO_TYPE_UNMAP, SPDK_BDEV_IO_TYPE_WRITE_ZEROES
				    };
	const uint16_t st = DNV_GATE_ST(SPDK_NVME_SCT_GENERIC, 0x0b);
	struct spdk_bdev_io *b[8];
	struct ut_res r, rs;
	struct dnv_gate *g2;
	int i, t, rc;

	io_setup(true);
	/* fail_all, exact. */
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_ALL, ST_IDE) == 0);
	for (i = 0; i < 4; i++) {
		b[i] = ut_io(1 + i % 3, types[i], i, 1);
		CU_ASSERT(host_st(b[i]) == ST_IDE);
	}
	CU_ASSERT(g_nlog == 0);
	free_ios(b, 4);

	/* fail_writes: reads pass; write, Unmap, Write Zeroes fail with 0/0x06
	 * by default. */
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_WRITES, 0) == 0);
	for (i = 0; i < 4; i++) {
		b[i] = ut_io(1 + i % 3, types[i], i, 1);
		if (i == 0) {
			CU_ASSERT(!host_done(b[i]));
			CU_ASSERT(fio_of(b[i]) != NULL);
			fio_ok(fio_of(b[i]));
			CU_ASSERT(host_of(b[i])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
		} else {
			CU_ASSERT(host_st(b[i]) == ST_IDE);
			CU_ASSERT(fio_of(b[i]) == NULL);
		}
	}
	free_ios(b, 4);
	/* ... or with the given status. */
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_WRITES, st) == 0);
	for (i = 1; i < 4; i++) {
		b[i] = ut_io(1 + i % 3, types[i], i, 1);
		CU_ASSERT(host_st(b[i]) == st);
	}
	CU_ASSERT(g_nlog == 1);
	free_ios(&b[1], 3);

	/* set_mode answers only after every channel has it. */
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_set_mode("g0", DNV_GATE_MODE_PASS, false, 0, 0, ut_cb, &r);
	CU_ASSERT(r.done == 0);
	CU_ASSERT(gch(1)->pub.mode == DNV_GATE_MODE_FAIL_WRITES);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	for (t = 1; t <= 3; t++) {
		CU_ASSERT(gch(t)->pub.mode == DNV_GATE_MODE_PASS);
	}

	/* Held IO the new mode fails complete in its walk; the others stay. */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &rs) == 0);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED);
	for (i = 0; i < 6; i++) {
		b[i] = ut_io(1 + i % 3, i % 2 == 0 ? SPDK_BDEV_IO_TYPE_READ : SPDK_BDEV_IO_TYPE_WRITE,
			     i, 1);
		CU_ASSERT(!host_done(b[i]));
	}
	CU_ASSERT(dnv_gate_queued(g_g) == 6);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_WRITES, 0) == 0);
	CU_ASSERT(dnv_gate_queued(g_g) == 3);
	for (i = 0; i < 6; i++) {
		if (i % 2 == 0) {
			CU_ASSERT(!host_done(b[i]));
		} else {
			CU_ASSERT(host_st(b[i]) == ST_IDE);
		}
	}
	CU_ASSERT(ut_resume("g0", NULL, -1, &rs) == 0);
	CU_ASSERT(rs.ans.replayed == 3);
	CU_ASSERT(fio_ok_all() == 3);
	for (i = 0; i < 6; i += 2) {
		CU_ASSERT(host_of(b[i])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	}
	free_ios(b, 6);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_PASS, 0) == 0);

	/* set_mode pass refused on a read-only base. */
	g2 = ut_gate_new("g2", NB, NULL, true, &rc);
	SPDK_CU_ASSERT_FATAL(g2 != NULL);
	fb_new("b2", NB);
	CU_ASSERT(ut_attach("g2", "b2", true) == -EINVAL);
	CU_ASSERT(ut_set_mode("g2", DNV_GATE_MODE_FAIL_WRITES, 0) == 0);
	CU_ASSERT(ut_attach("g2", "b2", true) == 0);
	CU_ASSERT(g2->base != NULL && g2->base->read_only);
	CU_ASSERT(fb_by_name("b2")->claim == NULL);
	CU_ASSERT(ut_set_mode("g2", DNV_GATE_MODE_PASS, 0) == -EINVAL);
	CU_ASSERT(g2->mode == DNV_GATE_MODE_FAIL_WRITES);
	ut_delete(g2);
	io_teardown();
}

/* Row 5: the lease. */
static void
test_lease(void)
{
	struct spdk_bdev_io *b[6];
	struct ut_res r;
	int i;

	io_setup(true);
	/* None. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(fio_of(b[0]) != NULL);
	fio_ok(fio_of(b[0]));
	free_ios(b, 1);

	/* Held. */
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_set_lease("g0", "pool1", 7, false, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0 && !r.ans.lost);
	CU_ASSERT(strcmp(g_lease_group, "pool1") == 0 && g_lease_term == 7);
	b[0] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(fio_of(b[0]) != NULL);

	/* A base error after the loss: 3/0x02, no hold. */
	g_lease_flag = 1;
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);

	/* Lost at submit: every type, never at the base. */
	for (i = 1; i < 4; i++) {
		b[i] = ut_io(i, i == 1 ? SPDK_BDEV_IO_TYPE_READ : SPDK_BDEV_IO_TYPE_WRITE, i, 1);
		CU_ASSERT(host_st(b[i]) == ST_ANA);
		CU_ASSERT(fio_of(b[i]) == NULL);
	}
	free_ios(b, 4);
	g_lease_flag = 0;

	/* Lost while queued: the gate poller fails the held IO. */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	for (i = 0; i < 3; i++) {
		b[i] = ut_io(1 + i, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
	}
	CU_ASSERT(dnv_gate_queued(g_g) == 3);
	g_lease_flag = 1;
	ut_wait_ms(20);
	for (i = 0; i < 3; i++) {
		CU_ASSERT(host_st(b[i]) == ST_ANA);
	}
	CU_ASSERT(dnv_gate_queued(g_g) == 0);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_lease) == 3);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED);
	free_ios(b, 3);
	g_lease_flag = 0;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);

	/* Lost before a replay (no poller tick in between). */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	for (i = 0; i < 3; i++) {
		b[i] = ut_io(1 + i, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
	}
	g_lease_flag = 1;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	for (i = 0; i < 3; i++) {
		CU_ASSERT(host_st(b[i]) == ST_ANA);
	}
	CU_ASSERT(g_nfios == 0);
	free_ios(b, 3);
	g_lease_flag = 0;
	io_teardown();
}

/* Row 5a: not serving, the flag's 2 (held, but no mirror of the group runs;
 * dnv_gate_internal.h): an IO that would go to the base fails with 3/0x02,
 * one that queues stays queued and is checked again at its replay, a base
 * error is held, the poller does not walk, "lost" stays false. */
static void
test_not_serving(void)
{
	static const int types[4] = { SPDK_BDEV_IO_TYPE_READ, SPDK_BDEV_IO_TYPE_WRITE,
				      SPDK_BDEV_IO_TYPE_UNMAP, SPDK_BDEV_IO_TYPE_WRITE_ZEROES
				    };
	struct spdk_jsonrpc_request *q;
	struct spdk_bdev_io *b[4];
	struct ut_res r;
	int i;

	io_setup(true);
	g_lease_flag = 2;
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_set_lease("g0", "pool1", 7, false, ut_cb, &r);
	poll_threads();
	/* A held lease to set_lease and in the status, not a lost one. */
	CU_ASSERT(r.done == 1 && r.rc == 0 && !r.ans.lost);
	q = ut_rpc("dnv_gate_get", "{\"name\":\"g0\"}");
	poll_threads();
	CU_ASSERT(has(q, "\"lease\":{\"group\":\"pool1\",\"term\":7,\"lost\":false}"));
	free(q);

	/* An IO that does not queue: 3/0x02, every type, never at the base. */
	for (i = 0; i < 4; i++) {
		b[i] = ut_io(1 + i % 3, types[i], i, 1);
		CU_ASSERT(host_st(b[i]) == ST_ANA);
		CU_ASSERT(fio_of(b[i]) == NULL);
	}
	CU_ASSERT(g_nlog == 0);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_lease) == 0);
	free_ios(b, 4);

	/* 0 again: served. */
	g_lease_flag = 0;
	b[0] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(fio_of(b[0]) != NULL);
	fio_ok(fio_of(b[0]));
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 1);

	/* An IO that leaves the wait for memory goes to the base: checked
	 * again (DESIGN 4 step 5). */
	g_nlog = 0;
	g_b0->enomem = 1;
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(g_nwaits == 1);
	g_lease_flag = 2;
	wait_fire();
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(gch(1)->inflight == 0);
	CU_ASSERT(g_nlog == 0);
	free_ios(b, 1);

	/* During a suspend: queued as with 0; the poller leaves them queued. */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	for (i = 0; i < 3; i++) {
		b[i] = ut_io(1 + i, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
		CU_ASSERT(!host_done(b[i]));
	}
	CU_ASSERT(dnv_gate_queued(g_g) == 3);
	ut_wait_ms(50);
	CU_ASSERT(dnv_gate_queued(g_g) == 3);
	CU_ASSERT(!g_g->lease_walked);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_lease) == 0);
	/* The replay checks each again: still 2, so 3/0x02, never at the base. */
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	for (i = 0; i < 3; i++) {
		CU_ASSERT(host_st(b[i]) == ST_ANA);
	}
	CU_ASSERT(g_nfios == 0);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	free_ios(b, 3);

	/* ... and with 0 again by the replay, it passes them in order. */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	for (i = 0; i < 3; i++) {
		b[i] = ut_io(1 + i, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
		CU_ASSERT(!host_done(b[i]));
	}
	g_lease_flag = 0;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 3);
	CU_ASSERT(g_nlog == 3 && g_log[0] == b[0] && g_log[1] == b[1] && g_log[2] == b[2]);
	CU_ASSERT(fio_ok_all() == 3);
	for (i = 0; i < 3; i++) {
		CU_ASSERT(host_of(b[i])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	}
	free_ios(b, 3);

	/* A base error under 2 is held as with 0; later IO queue behind it. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 100, 8);
	CU_ASSERT(fio_of(b[0]) != NULL);
	g_lease_flag = 2;
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(!host_done(b[0]));
	CU_ASSERT(gch(1)->self_hold && dnv_gate_queued(g_g) == 1);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	CU_ASSERT(!host_done(b[1]) && fio_of(b[1]) == NULL);
	/* The poller does not walk on 2. */
	ut_wait_ms(50);
	CU_ASSERT(!host_done(b[0]) && !host_done(b[1]));
	CU_ASSERT(dnv_gate_queued(g_g) == 2);
	CU_ASSERT(!g_g->lease_walked);
	/* Lost now: it walks and fails the held IO. */
	g_lease_flag = 1;
	ut_wait_ms(20);
	CU_ASSERT(host_st(b[0]) == ST_ANA && host_st(b[1]) == ST_ANA);
	CU_ASSERT(g_g->lease_walked);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_lease) == 2);
	free_ios(b, 2);
	g_lease_flag = 0;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	io_teardown();
}

/* Row 5b: the lease's expiry (dnv_mirror_lease_valid_until; the flag at 0):
 * an IO bound for the base before it is served; an IO at the base when it
 * comes completes 3/0x02, a success and a base error alike, and the error
 * starts no hold; after it every type fails 3/0x02 and never reaches the
 * base, also an IO leaving the memory wait; it is no loss ("lost" false, the
 * poller walks nothing): IO queued during a suspend stays queued, the replay
 * fails it while the expiry is past and passes it in order once the expiry
 * moved on; a later expiry serves again; a gate without a lease reads none. */
static void
test_lease_expiry(void)
{
	static const int types[4] = { SPDK_BDEV_IO_TYPE_READ, SPDK_BDEV_IO_TYPE_WRITE,
				      SPDK_BDEV_IO_TYPE_UNMAP, SPDK_BDEV_IO_TYPE_WRITE_ZEROES
				    };
	struct spdk_jsonrpc_request *q;
	struct spdk_bdev_io *b[4];
	struct ut_res r;
	int i;

	io_setup(true);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_set_lease("g0", "pool1", 7, false, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0 && !r.ans.lost);
	/* 100 ms ahead (a tick is a microsecond here). */
	g_lease_until = spdk_get_ticks() + 100000;

	/* Before the expiry: served. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(fio_of(b[0]) != NULL);
	fio_ok(fio_of(b[0]));
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 1);

	/* At the base when the expiry comes (now reaches it): the success of
	 * the read and the error of the write both complete 3/0x02; no hold. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);
	CU_ASSERT(fio_of(b[0]) != NULL && fio_of(b[1]) != NULL);
	spdk_delay_us(99999);
	CU_ASSERT(spdk_get_ticks() < g_lease_until);
	spdk_delay_us(1);
	fio_ok(fio_of(b[0]));
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(host_st(b[1]) == ST_ANA);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !gch(2)->self_hold);
	CU_ASSERT(dnv_gate_queued(g_g) == 0 && !g_g->hold.active);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 0);
	free_ios(b, 2);

	/* After it: every type 3/0x02, never at the base. */
	g_nlog = 0;
	for (i = 0; i < 4; i++) {
		b[i] = ut_io(1 + i % 3, types[i], i, 1);
		CU_ASSERT(host_st(b[i]) == ST_ANA);
		CU_ASSERT(fio_of(b[i]) == NULL);
	}
	CU_ASSERT(g_nlog == 0);
	free_ios(b, 4);
	/* No loss: the status says lost false. */
	q = ut_rpc("dnv_gate_get", "{\"name\":\"g0\"}");
	poll_threads();
	CU_ASSERT(has(q, "\"lease\":{\"group\":\"pool1\",\"term\":7,\"lost\":false}"));
	free(q);

	/* The expiry moves on (a newer contact of a mirror): served again. */
	g_lease_until = spdk_get_ticks() + 100000;
	b[0] = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(fio_of(b[0]) != NULL);
	fio_ok(fio_of(b[0]));
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 1);

	/* In the memory wait when the expiry comes: 3/0x02 as it leaves it,
	 * bound for the base (DESIGN 4 step 5). */
	g_nlog = 0;
	g_b0->enomem = 1;
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(g_nwaits == 1);
	g_lease_until = spdk_get_ticks();
	wait_fire();
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(gch(1)->inflight == 0 && g_nlog == 0);
	free_ios(b, 1);

	/* Queued during a suspend, the expiry passing meanwhile: kept, the
	 * poller does not walk; the replay fails them while it is past. */
	g_lease_until = spdk_get_ticks() + 1000000;
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	for (i = 0; i < 3; i++) {
		b[i] = ut_io(1 + i, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
		CU_ASSERT(!host_done(b[i]));
	}
	ut_wait_ms(1500);
	CU_ASSERT(spdk_get_ticks() >= g_lease_until);
	CU_ASSERT(dnv_gate_queued(g_g) == 3);
	CU_ASSERT(!g_g->lease_walked);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_lease) == 0);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	for (i = 0; i < 3; i++) {
		CU_ASSERT(host_st(b[i]) == ST_ANA);
	}
	CU_ASSERT(g_nfios == 0);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	free_ios(b, 3);

	/* ... and passes them in order once it moved on before the replay. */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	for (i = 0; i < 3; i++) {
		b[i] = ut_io(1 + i, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
		CU_ASSERT(!host_done(b[i]));
	}
	g_lease_until = spdk_get_ticks() + 1000000;
	g_nlog = 0;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 3);
	CU_ASSERT(g_nlog == 3 && g_log[0] == b[0] && g_log[1] == b[1] && g_log[2] == b[2]);
	CU_ASSERT(fio_ok_all() == 3);
	for (i = 0; i < 3; i++) {
		CU_ASSERT(host_of(b[i])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	}
	free_ios(b, 3);

	/* A gate without a lease reads no expiry. */
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_set_lease("g0", NULL, 0, true, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	g_lease_until = 0;
	b[0] = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	CU_ASSERT(fio_of(b[0]) != NULL);
	fio_ok(fio_of(b[0]));
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 1);
	io_teardown();
}

/* Row 5c: the flag again at a base completion (DESIGN 4): a success there
 * completes with success only while the flag reads 0. An IO at the base
 * when the flag moves to 1 (lost) or to 2 (no mirror of the group runs)
 * completes 3/0x02, whatever its type, though its expiry is ahead; with 0
 * again the gate serves. */
static void
test_lease_at_completion(void)
{
	struct spdk_bdev_io *b[3];
	struct ut_res r;
	int i;

	io_setup(true);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_set_lease("g0", "pool1", 7, false, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);

	/* Lost while at the base. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);
	b[2] = ut_io(3, SPDK_BDEV_IO_TYPE_UNMAP, 16, 1);
	g_lease_flag = 1;
	for (i = 0; i < 3; i++) {
		CU_ASSERT(fio_of(b[i]) != NULL);
		fio_ok(fio_of(b[i]));
		CU_ASSERT(host_st(b[i]) == ST_ANA);
	}
	poll_threads();
	free_ios(b, 3);
	g_lease_flag = 0;

	/* Not serving while at the base. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 8, 1);
	g_lease_flag = 2;
	for (i = 0; i < 2; i++) {
		CU_ASSERT(fio_of(b[i]) != NULL);
		fio_ok(fio_of(b[i]));
		CU_ASSERT(host_st(b[i]) == ST_ANA);
	}
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && dnv_gate_queued(g_g) == 0);
	free_ios(b, 2);

	/* 0 again: served. */
	g_lease_flag = 0;
	b[0] = ut_io(3, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	CU_ASSERT(fio_of(b[0]) != NULL);
	fio_ok(fio_of(b[0]));
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 1);
	io_teardown();
}

/* Row 6: a base error holds the gate. */
static void
test_hold(void)
{
	struct spdk_bdev_io *b[8];
	struct ut_res r;
	int i, t;

	io_setup(true);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 100, 8);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 200, 8);
	CU_ASSERT(g_nlog == 2);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	/* Queued at once, not passed up. */
	CU_ASSERT(!host_done(b[0]));
	CU_ASSERT(dnv_gate_queued(g_g) == 1);
	CU_ASSERT(gch(1)->self_hold);
	/* Later IO of that channel queue even before the gate knows. */
	b[2] = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	CU_ASSERT(!host_done(b[2]) && fio_of(b[2]) == NULL);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	CU_ASSERT(g_g->hold.active && g_g->hold.reason == DNV_GATE_REASON_ERROR);
	CU_ASSERT(g_g->hold.error.valid);
	CU_ASSERT(g_g->hold.error.sct == 0 && g_g->hold.error.sc == SPDK_NVME_SC_INTERNAL_DEVICE_ERROR);
	CU_ASSERT(g_g->hold.error.io_type == SPDK_BDEV_IO_TYPE_WRITE);
	CU_ASSERT(g_g->hold.error.offset_blocks == 100 && g_g->hold.error.num_blocks == 8);
	CU_ASSERT(g_g->hold.action == DNV_GATE_ACTION_FAIL);
	CU_ASSERT(g_g->hold.fail_st == ST_ANA);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 1);
	/* Later IO on every thread are queued. */
	for (t = 1; t <= 3; t++) {
		CU_ASSERT(gch(t)->pub.admit == DNV_GATE_ADMIT_QUEUE);
		b[2 + t] = ut_io(t, SPDK_BDEV_IO_TYPE_WRITE, 300 + t, 1);
		CU_ASSERT(!host_done(b[2 + t]) && fio_of(b[2 + t]) == NULL);
	}
	CU_ASSERT(dnv_gate_queued(g_g) == 5);
	/* The IO in flight runs on: its success completes. */
	fio_ok(fio_of(b[1]));
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	/* The base stays open. */
	CU_ASSERT(g_b0->opens == 1 && g_b0->claim != NULL);

	/* Resume replays the failed IO first. */
	g_nlog = 0;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 5);
	CU_ASSERT(g_nlog == 5);
	CU_ASSERT(g_log[0] == b[0]);
	CU_ASSERT(g_log[1] == b[2]);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active);
	CU_ASSERT(!gch(1)->self_hold);
	CU_ASSERT(fio_ok_all() == 5);
	for (i = 0; i < 6; i++) {
		CU_ASSERT(host_of(b[i])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	}
	free_ios(b, 6);

	/* A replayed IO that fails again after the replay ended on its channel
	 * (its R3 visit), with the resume still running: the gate holds again. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_resume("g0", NULL, -1, ut_cb, &r);
	/* Step the threads until R3 has visited thread 1. */
	for (i = 0; i < 100 && (gch(1)->replaying || gch(1)->r1_gen == 0 || fio_of(b[0]) == NULL);
	     i++) {
		poll_thread_times(0, 1);
		poll_thread_times(1, 1);
		poll_thread_times(2, 1);
		poll_thread_times(3, 1);
	}
	CU_ASSERT(!gch(1)->replaying && fio_of(b[0]) != NULL);
	CU_ASSERT(r.done == 0 && g_g->state == DNV_GATE_RESUMING);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(!host_done(b[0]));
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 3);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	fio_ok(fio_of(b[0]));
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 1);

	/* A channel created after R1 started (thread 0, while R2 waits for
	 * memory) takes the resume's generation; R3 lets its IO through, which
	 * fails before the resume ends: R1 never collected it, so the gate holds
	 * again (DESIGN 5.2). */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	g_b0->enomem = 1;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 1);
	CU_ASSERT(g_nwaits == 1);
	ut_get_ch(0);
	CU_ASSERT(gch(0)->r1_gen == g_g->resume_gen);
	b[1] = ut_io(0, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	CU_ASSERT(!host_done(b[1]) && fio_of(b[1]) == NULL);
	wait_fire();
	/* One poll at a time, until R3 has let b[1] through (thread 0 first). */
	for (i = 0; i < 100 && fio_of(b[1]) == NULL; i++) {
		poll_thread_times(i % UT_NTHREADS, 1);
	}
	SPDK_CU_ASSERT_FATAL(fio_of(b[1]) != NULL);
	CU_ASSERT(r.done == 0 && g_g->state == DNV_GATE_RESUMING);
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(!host_done(b[1]) && gch(0)->self_hold);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.active);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 5);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 1 && !gch(0)->self_hold);
	CU_ASSERT(fio_ok_all() == 2);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 2);
	io_teardown();
}

/* Row 7: after a release; hold-on-error off; a base error in fail_all. */
static void
test_after_release(void)
{
	const uint16_t s = DNV_GATE_ST(SPDK_NVME_SCT_PATH, 0x00);
	const uint16_t m = DNV_GATE_ST(SPDK_NVME_SCT_GENERIC, 0x0b);
	struct spdk_bdev_io *b[4];
	struct ut_res r;

	/* Hold-on-error off: the base's status. */
	io_setup(false);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_MEDIA_ERROR, 0x81);
	CU_ASSERT(host_st(b[0]) == DNV_GATE_ST(SPDK_NVME_SCT_MEDIA_ERROR, 0x81));
	free_ios(b, 1);
	io_teardown();

	/* An IO that fails at the base after a fail action's release gets the
	 * release's status; its channel stays PASS. */
	io_setup(true);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(ut_suspend("g0", 100, DNV_GATE_ACTION_FAIL, s, &r) == 1);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDING);
	ut_wait_ms(110);
	CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
	CU_ASSERT(g_g->state == DNV_GATE_RELEASING);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(host_st(b[0]) == s);
	CU_ASSERT(gch(1)->pub.admit == DNV_GATE_ADMIT_PASS && !gch(1)->self_hold);
	CU_ASSERT(dnv_gate_queued(g_g) == 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_NO_BASE);
	b[1] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(host_st(b[1]) == ST_ANA);
	free_ios(b, 2);
	io_teardown();

	/* ... the same for a delete (3/0x02). */
	io_setup(true);
	b[0] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_delete("g0", ut_cb, &r);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_RELEASING);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(dnv_gate_queued(g_g) == 0);
	poll_threads();
	ut_put_all_ch();
	set_thread(0);
	CU_ASSERT(g_g->bdev.fn_table->destruct(g_g->bdev.ctxt) == 1);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	g_g = NULL;
	free_ios(b, 1);
	io_teardown();

	/* A base error in mode fail_all gets the mode's status. */
	io_setup(true);
	b[0] = ut_io(3, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_ALL, m) == 0);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(host_st(b[0]) == m);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	free_ios(b, 1);
	io_teardown();
}

/* Row 8: reset. */
static void
test_reset(void)
{
	struct spdk_bdev_io *b[8], *rst;
	struct ut_res r;
	int i, n;

	io_setup(true);
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	for (i = 0; i < 3; i++) {
		b[i] = ut_io(1 + i, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
	}
	CU_ASSERT(dnv_gate_queued(g_g) == 3);
	n = g_nlog;
	rst = ut_io(2, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	poll_threads();
	for (i = 0; i < 3; i++) {
		CU_ASSERT(host_of(b[i])->status == SPDK_BDEV_IO_STATUS_ABORTED);
		CU_ASSERT(host_st(b[i]) == ST_ABORTED);
	}
	CU_ASSERT(host_of(rst)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(host_of(rst)->thread == 2);
	/* Never at the base; the state stays. */
	CU_ASSERT(g_nlog == n);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_reset) == 3);
	free_ios(b, 3);
	free_ios(&rst, 1);

	/* A reset during R2: the first run waits for memory; the reset fails
	 * the rest; the runs left find nothing. */
	for (i = 0; i < 6; i++) {
		b[i] = ut_io(1 + i % 3, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
	}
	g_b0->enomem = 1;
	g_nlog = 0;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 1);
	CU_ASSERT(g_g->state == DNV_GATE_RESUMING);
	CU_ASSERT(g_nwaits == 1 && g_nlog == 0);
	rst = ut_io(3, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	poll_threads();
	CU_ASSERT(host_of(rst)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	/* b[0] waits for memory (in flight); the other five are aborted. */
	CU_ASSERT(!host_done(b[0]));
	for (i = 1; i < 6; i++) {
		CU_ASSERT(host_of(b[i])->status == SPDK_BDEV_IO_STATUS_ABORTED);
	}
	wait_fire();
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	CU_ASSERT(g_nlog == 1 && g_log[0] == b[0]);
	fio_ok(fio_of(b[0]));
	free_ios(b, 6);
	free_ios(&rst, 1);

	/* A reset with nothing held and IO at the base: not passed down, the
	 * IO at the base runs on. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	rst = ut_io(1, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	poll_threads();
	CU_ASSERT(host_of(rst)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(!host_done(b[0]));
	fio_ok(fio_of(b[0]));
	free_ios(b, 1);
	free_ios(&rst, 1);
	io_teardown();
}

/* Row 9: the queue limit; a base error over it. */
static void
test_queue_limit(void)
{
	const uint16_t s = DNV_GATE_ST(SPDK_NVME_SCT_PATH, 0x00);
	struct dnv_gate_opts o = { .has_queue_limit = true, .queue_limit = 4 };
	struct dnv_gate_opts o1 = { .has_queue_limit = true, .queue_limit = 1,
				    .has_hold_deadline_ms = true, .hold_deadline_ms = 100
				  };
	struct spdk_bdev_io *b[8];
	struct ut_res r;
	int i;

	io_setup(true);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_set_options("g0", &o, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	/* A suspend with a fail action: its status. */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_FAIL, s, &r) == 0);
	for (i = 0; i < 6; i++) {
		b[i] = ut_io(1 + i % 3, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
	}
	for (i = 0; i < 4; i++) {
		CU_ASSERT(!host_done(b[i]));
	}
	CU_ASSERT(host_st(b[4]) == s);
	CU_ASSERT(host_st(b[5]) == s);
	CU_ASSERT(dnv_gate_queued(g_g) == 4);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.overflowed) == 2);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 4);
	CU_ASSERT(fio_ok_all() == 4);
	free_ios(b, 6);

	/* A hold: 3/hold_sc. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	for (i = 1; i < 6; i++) {
		b[i] = ut_io(1 + i % 3, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
	}
	CU_ASSERT(dnv_gate_queued(g_g) == 4);
	CU_ASSERT(host_st(b[4]) == ST_ANA);
	CU_ASSERT(host_st(b[5]) == ST_ANA);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.overflowed) == 4);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(fio_ok_all() == 4);
	free_ios(b, 6);

	/* A base error over the limit fails at once and leaves its channel no
	 * hold of its own (DESIGN 4): once the hold's deadline and set_mode pass
	 * have ended it, the channel passes IO again. */
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_set_options("g0", &o1, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(!host_done(b[0]) && gch(1)->self_hold);
	CU_ASSERT(host_st(b[1]) == ST_ANA && !gch(2)->self_hold);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	ut_wait_ms(110);
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_g->mode_by_deadline);
	CU_ASSERT(!gch(1)->self_hold && !gch(2)->self_hold);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_PASS, 0) == 0);
	b[2] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 2, 1);
	CU_ASSERT(fio_of(b[2]) != NULL && dnv_gate_queued(g_g) == 0);
	fio_ok(fio_of(b[2]));
	CU_ASSERT(host_of(b[2])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 3);
	io_teardown();
}

/* Row 10: the age cap. */
static void
test_age_cap(void)
{
	struct dnv_gate_opts o = { .has_hold_deadline_ms = true, .hold_deadline_ms = 19000 };
	struct spdk_bdev_io *b[2];
	struct ut_res r;

	io_setup(true);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_set_options("g0", &o, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);

	/* Held, replayed, failing again, held again: 20 s after its arrival
	 * though the second hold's deadline is later. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	ut_wait_ms(15000);
	CU_ASSERT(!host_done(b[0]));
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	CU_ASSERT(!host_done(b[0]));
	ut_wait_ms(4800);
	CU_ASSERT(!host_done(b[0]));
	ut_wait_ms(300);
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_age) == 1);
	/* The second hold goes on (its deadline is at 34 s). */
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 0);
	free_ios(b, 1);

	/* The same across a suspend during a hold. */
	b[0] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	ut_wait_ms(5000);
	CU_ASSERT(ut_suspend("g0", 20000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED);
	ut_wait_ms(14800);
	CU_ASSERT(!host_done(b[0]));
	ut_wait_ms(300);
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	free_ios(b, 1);
	io_teardown();
}

/* Set the gate's hold on no-space, with a hold deadline when ms is not 0
 * and a queue limit when limit is not 0. */
static void
ns_opts(bool on, uint32_t ms, uint32_t limit)
{
	struct dnv_gate_opts o = { .has_hold_on_no_space = true, .hold_on_no_space = on,
		       .has_hold_deadline_ms = ms != 0, .hold_deadline_ms = ms,
		       .has_queue_limit = limit != 0, .queue_limit = limit
	};
	struct ut_res r = {};

	set_thread(0);
	dnv_gate_set_options("g0", &o, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
}

/* Row 24: the hold on no-space. */
static void
test_no_space_hold(void)
{
	struct spdk_bdev_io *b[8];
	struct ut_res r;
	uint64_t deadline;
	int i;

	/* Off (the default): no-space passes up, hold on error on or not. */
	io_setup(true);
	CU_ASSERT(!g_g->hold_on_no_space && !gch(1)->pub.hold_on_no_space);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_AIO_ERROR, -ENOSPC, 0);
	CU_ASSERT(host_st(b[0]) == ST_CAP);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_AIO_ERROR);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 0);
	free_ios(b, 2);

	/* On: a write that answers 0/0x81 holds the gate, reason no_space,
	 * fail status 0/0x81; it and a later read of another thread queue. */
	ns_opts(true, 0, 0);
	CU_ASSERT(g_g->hold_on_no_space && gch(2)->pub.hold_on_no_space);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 10, 2);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(!host_done(b[0]) && gch(1)->self_hold);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.active);
	CU_ASSERT(g_g->hold.reason == DNV_GATE_REASON_NO_SPACE);
	CU_ASSERT(g_g->hold.action == DNV_GATE_ACTION_FAIL && g_g->hold.fail_st == ST_CAP);
	CU_ASSERT(g_g->hold.error.valid && g_g->hold.error.sct == 0 &&
		  g_g->hold.error.sc == SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(g_g->hold.error.offset_blocks == 10 && g_g->hold.error.num_blocks == 2);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 1);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 0);
	CU_ASSERT(gch(2)->pub.admit == DNV_GATE_ADMIT_QUEUE && gch(2)->pub.over_st == ST_CAP);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 20, 1);
	CU_ASSERT(!host_done(b[1]) && fio_of(b[1]) == NULL);
	CU_ASSERT(dnv_gate_queued(g_g) == 2);
	/* The resume sends the write to the base before the read. */
	g_nlog = 0;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 2);
	CU_ASSERT(g_nlog == 2 && g_log[0] == b[0] && g_log[1] == b[1]);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active && !gch(1)->self_hold);
	CU_ASSERT(fio_ok_all() == 2);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 2);

	/* AIO -ENOSPC the same; no resume: at the deadline both fail with
	 * 0/0x81, the gate is active in its mode, set by no deadline, on its
	 * base, and a new write reaches the base. */
	ns_opts(true, 100, 0);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 30, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_AIO_ERROR, -ENOSPC, 0);
	CU_ASSERT(!host_done(b[0]));
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.reason == DNV_GATE_REASON_NO_SPACE);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 2);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 0);
	b[1] = ut_io(3, SPDK_BDEV_IO_TYPE_READ, 40, 1);
	CU_ASSERT(!host_done(b[1]));
	ut_wait_ms(110);
	CU_ASSERT(host_st(b[0]) == ST_CAP && host_st(b[1]) == ST_CAP);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active);
	CU_ASSERT(g_g->mode == DNV_GATE_MODE_PASS && !g_g->mode_by_deadline);
	CU_ASSERT(g_g->base != NULL && g_b0->opens == 1 && g_b0->claim != NULL);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_deadline) == 2);
	CU_ASSERT(!gch(1)->self_hold && gch(1)->pub.admit == DNV_GATE_ADMIT_PASS);
	b[2] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 50, 1);
	SPDK_CU_ASSERT_FATAL(fio_of(b[2]) != NULL);
	fio_ok(fio_of(b[2]));
	CU_ASSERT(host_of(b[2])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 3);

	/* An IO in flight that fails with FAILED during a hold on no-space turns
	 * it into a hold on error, its deadline kept: at it the queue fails with
	 * 3/hold_sc and the mode is fail_all by the deadline. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 60, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 61, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.reason == DNV_GATE_REASON_NO_SPACE);
	deadline = g_g->hold.deadline;
	ut_wait_ms(50);
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(!host_done(b[1]));
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.reason == DNV_GATE_REASON_ERROR);
	CU_ASSERT(g_g->hold.fail_st == ST_ANA && g_g->hold.deadline == deadline);
	CU_ASSERT(g_g->hold.error.valid && g_g->hold.error.count == 1 &&
		  g_g->hold.error.status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 1);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 3);
	CU_ASSERT(gch(3)->pub.over_st == ST_ANA);
	ut_wait_ms(60);
	CU_ASSERT(host_st(b[0]) == ST_ANA && host_st(b[1]) == ST_ANA);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_g->mode == DNV_GATE_MODE_FAIL_ALL &&
		  g_g->mode_by_deadline);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_PASS, 0) == 0);
	free_ios(b, 2);

	/* A 0/0x81 during a hold on error queues; the hold stays one on error. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 70, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 71, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.reason == DNV_GATE_REASON_ERROR);
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(!host_done(b[1]));
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.reason == DNV_GATE_REASON_ERROR);
	CU_ASSERT(g_g->hold.fail_st == ST_ANA && g_g->hold.error.count == 2);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 2);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 3);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 2);
	CU_ASSERT(fio_ok_all() == 2);
	free_ios(b, 2);

	/* set_mode fail_writes while a write is at the base, which then answers
	 * 0/0x81: the mode's status, no hold. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 80, 1);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_WRITES, ST_IDE) == 0);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(host_st(b[0]) == ST_IDE);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 3);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_PASS, 0) == 0);
	free_ios(b, 1);

	/* Off again: 0/0x81 passes up at once. */
	ns_opts(false, 0, 0);
	b[0] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 90, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(host_st(b[0]) == ST_CAP);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 3);
	free_ios(b, 1);
	io_teardown();

	/* After a release (hold_ok clear) a 0/0x81 gets the base's status. */
	io_setup(true);
	ns_opts(true, 0, 0);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(ut_suspend("g0", 100, DNV_GATE_ACTION_FAIL, ST_ANA, &r) == 1);
	ut_wait_ms(110);
	CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
	CU_ASSERT(g_g->state == DNV_GATE_RELEASING);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(host_st(b[0]) == ST_CAP);
	CU_ASSERT(!gch(1)->self_hold && dnv_gate_queued(g_g) == 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_NO_BASE);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 0);
	free_ios(b, 1);
	io_teardown();

	/* Over the queue limit during a hold on no-space: 0/0x81 at once. A
	 * resume whose replayed write answers 0/0x81 again after R3 visited its
	 * channel, the resume still running: held on no-space again. The age
	 * cap still fails that write 3/0x02 20 s after its arrival. */
	io_setup(true);
	ns_opts(true, 19000, 2);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.reason == DNV_GATE_REASON_NO_SPACE);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	b[2] = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE, 2, 1);
	CU_ASSERT(!host_done(b[1]));
	CU_ASSERT(host_st(b[2]) == ST_CAP);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.overflowed) == 1);
	ut_wait_ms(15000);
	CU_ASSERT(!host_done(b[0]) && !host_done(b[1]));
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_resume("g0", NULL, -1, ut_cb, &r);
	for (i = 0; i < 100 && (gch(1)->replaying || gch(1)->r1_gen == 0 || fio_of(b[0]) == NULL);
	     i++) {
		poll_thread_times(0, 1);
		poll_thread_times(1, 1);
		poll_thread_times(2, 1);
		poll_thread_times(3, 1);
	}
	CU_ASSERT(!gch(1)->replaying && fio_of(b[0]) != NULL);
	CU_ASSERT(r.done == 0 && g_g->state == DNV_GATE_RESUMING);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(!host_done(b[0]));
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.reason == DNV_GATE_REASON_NO_SPACE);
	CU_ASSERT(g_g->hold.fail_st == ST_CAP);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 2);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 0);
	SPDK_CU_ASSERT_FATAL(fio_of(b[1]) != NULL);
	fio_ok(fio_of(b[1]));
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	ut_wait_ms(4800);
	CU_ASSERT(!host_done(b[0]));
	ut_wait_ms(300);
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_age) == 1);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 0);
	free_ios(b, 3);
	io_teardown();
}

/* Row 27: a base error whose hold message cannot be allocated. The IO
 * queues and its channel holds; the channel keeps the message and its age
 * poller sends it again once memory is back, while the channel holds IO. */
static void
test_hold_message_retry(void)
{
	struct spdk_bdev_io *b[4];
	struct ut_res r;
	int i;

	io_setup(true);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 100, 8);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 200, 8);
	g_dnv_gate_ut_alloc_fail = INT_MAX;
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(!host_done(b[0]) && gch(1)->self_hold && dnv_gate_queued(g_g) == 1);
	CU_ASSERT(gch(1)->hold_unsent);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active);
	/* Later IO of that channel queue behind it; another channel passes. */
	b[2] = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	CU_ASSERT(!host_done(b[2]) && fio_of(b[2]) == NULL);
	/* Still no memory: the age poller's tries fail, the message stays. */
	ut_wait_ms(200);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && gch(1)->hold_unsent);
	CU_ASSERT(!host_done(b[0]) && !host_done(b[2]));
	/* Memory back: within one period of the age poller the gate holds,
	 * with the error the channel kept. */
	g_dnv_gate_ut_alloc_fail = 0;
	ut_wait_ms(100);
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.reason == DNV_GATE_REASON_ERROR);
	CU_ASSERT(!gch(1)->hold_unsent);
	CU_ASSERT(g_g->hold.error.valid && g_g->hold.error.offset_blocks == 100 &&
		  g_g->hold.error.num_blocks == 8 && g_g->hold.error.count == 1);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 1);
	fio_ok(fio_of(b[1]));
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	/* The resume replays the failed IO, then the later one. */
	g_nlog = 0;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 2);
	CU_ASSERT(g_nlog == 2 && g_log[0] == b[0] && g_log[1] == b[2]);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !gch(1)->self_hold);
	CU_ASSERT(fio_ok_all() == 2);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(host_of(b[2])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 3);

	/* A no-space answer the same: a hold on no-space once memory is back. */
	ns_opts(true, 0, 0);
	b[0] = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE, 10, 1);
	g_dnv_gate_ut_alloc_fail = INT_MAX;
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(!host_done(b[0]) && gch(3)->hold_unsent && gch(3)->unsent_no_space);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	g_dnv_gate_ut_alloc_fail = 0;
	ut_wait_ms(100);
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.reason == DNV_GATE_REASON_NO_SPACE);
	CU_ASSERT(g_g->hold.fail_st == ST_CAP && dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 1);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 1);
	CU_ASSERT(fio_ok_all() == 1);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	ns_opts(false, 0, 0);
	free_ios(b, 1);

	/* A message still unsent when a resume's R1 collects its channel's
	 * queue is dropped there, while the IO it was for waits in the replay:
	 * the replay sends that IO, and no hold follows the resume. */
	b[0] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD && !gch(2)->hold_unsent);
	g_dnv_gate_ut_alloc_fail = INT_MAX;
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(!host_done(b[1]) && gch(1)->hold_unsent);
	g_dnv_gate_ut_alloc_fail = 0;
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_resume("g0", NULL, -1, ut_cb, &r);
	g_dnv_gate_ut_alloc_fail = INT_MAX;
	/* Step the threads until R1 has visited thread 1. */
	for (i = 0; i < 100 && !gch(1)->replaying; i++) {
		poll_thread_times(0, 1);
		poll_thread_times(1, 1);
		poll_thread_times(2, 1);
		poll_thread_times(3, 1);
	}
	CU_ASSERT(gch(1)->replaying && gch(1)->nheld == 1 && !gch(1)->hold_unsent);
	CU_ASSERT(r.done == 0 && g_g->state == DNV_GATE_RESUMING);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !gch(1)->hold_unsent);
	g_dnv_gate_ut_alloc_fail = 0;
	ut_wait_ms(200);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 2);
	CU_ASSERT(fio_ok_all() == 2);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 2);
	io_teardown();
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;

	CU_initialize_registry();
	suite = CU_add_suite("gate_io", NULL, NULL);
	CU_ADD_TEST(suite, test_types);
	CU_ADD_TEST(suite, test_pass);
	CU_ADD_TEST(suite, test_nomem);
	CU_ADD_TEST(suite, test_modes);
	CU_ADD_TEST(suite, test_lease);
	CU_ADD_TEST(suite, test_not_serving);
	CU_ADD_TEST(suite, test_lease_expiry);
	CU_ADD_TEST(suite, test_lease_at_completion);
	CU_ADD_TEST(suite, test_hold);
	CU_ADD_TEST(suite, test_after_release);
	CU_ADD_TEST(suite, test_reset);
	CU_ADD_TEST(suite, test_queue_limit);
	CU_ADD_TEST(suite, test_age_cap);
	CU_ADD_TEST(suite, test_no_space_hold);
	CU_ADD_TEST(suite, test_hold_message_retry);

	allocate_threads(UT_NTHREADS);
	set_thread(0);
	nfail = spdk_ut_run_tests(argc, argv, NULL);
	return ut_main_end(nfail);
}
