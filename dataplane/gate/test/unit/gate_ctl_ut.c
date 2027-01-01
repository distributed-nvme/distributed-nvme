/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of the control side of dnv_gate (gate/design/DESIGN.md 11, rows
 * 11 to 23, 25 and 26): module/dnv_gate.c, dnv_gate_io.c and dnv_gate_rpc.c,
 * #included, on SPDK's simulated threads:
 *
 *   thread 0      the app thread (the gate thread): create, attach, suspend,
 *                 resume, the deadlines, removal, delete, destruct, the RPC
 *                 handlers;
 *   threads 1-3   hold gate channels (standing in for the bdev layer's) and
 *                 submit IO.
 *
 * The bdev layer is faked (gate_ut_fakes.h): bases are fake bdevs whose IO
 * the test completes; a gate is "registered" in a small table;
 * spdk_bdev_unregister only records the call, and the test plays the
 * layer's part afterwards (its channels go, then destruct). The close fake
 * checks that no gate channel still holds the base it closes. JSON-RPC
 * requests are faked; the answers are written with SPDK's JSON library and
 * parsed back. The shutdown test runs last: it leaves the module refusing.
 *
 * Run with "make unit-run" or "make UT=gate_ctl_ut unit-run".
 */
#include "spdk_internal/cunit.h"
#include "spdk_internal/mock.h"
#include "spdk_internal/thread.h"
#include "common/lib/ut_multithread.c"

#include "dnv_gate.c"
#include "dnv_gate_io.c"
#include "dnv_gate_rpc.c"

#include "gate_ut_fakes.h"

#define NB	1024

static struct fake_base *g_b0;

/* DESIGN 5.1: a base is closed on the gate thread, only once no gate
 * channel holds a channel of it. Every gate channel alive on any thread is
 * checked. */
static void
ut_close_hook(struct fake_desc *d)
{
	struct dnv_gate_base *b = d->ctx;
	struct dnv_gate_channel *gc;
	struct spdk_io_channel *ch;
	uint32_t t;

	CU_ASSERT(ut_thread() == 0);
	if (b == NULL) {
		return;
	}
	for (t = 0; t < g_ut_num_threads; t++) {
		for (ch = spdk_thread_get_first_io_channel(g_ut_threads[t].thread); ch != NULL;
		     ch = spdk_thread_get_next_io_channel(ch)) {
			if (spdk_io_channel_get_io_device(ch) != b->g) {
				continue;
			}
			gc = spdk_io_channel_get_ctx(ch);
			CU_ASSERT(gc->base_desc != b->desc);
		}
	}
}

static void
ut_ev(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
}

static void
ctl_setup(bool hold_on_error)
{
	int rc;

	g_close_hook = ut_close_hook;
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
ctl_teardown(void)
{
	poll_threads();
	fio_ok_all();
	poll_threads();
	if (g_g != NULL) {
		ut_delete(g_g);
	}
	ut_teardown();
}


static void
ut_set_opts(const char *name, struct dnv_gate_opts *o)
{
	struct ut_res r = {};

	set_thread(0);
	dnv_gate_set_options(name, o, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
}

/* Row 11: create. */
static void
test_create(void)
{
	struct dnv_gate_create_args a = {};
	struct fake_base *fb;
	struct spdk_uuid u;
	struct dnv_gate *g;
	int rc, unregs, dones;

	/* Geometry and defaults. */
	g = ut_gate_new("g0", NB, NULL, true, &rc);
	SPDK_CU_ASSERT_FATAL(g != NULL);
	CU_ASSERT(g->bdev.blocklen == 4096 && g->bdev.blockcnt == NB);
	CU_ASSERT(!spdk_uuid_is_null(&g->bdev.uuid));
	CU_ASSERT(g->state == DNV_GATE_NO_BASE && g->base == NULL);
	CU_ASSERT(g->hold_on_error && g->hold_deadline_ms == 10000 && g->hold_sc == 2);
	CU_ASSERT(!g->hold_on_no_space && !g->pub.hold_on_no_space);
	CU_ASSERT(g->queue_limit == 1024);
	CU_ASSERT(g->mode == DNV_GATE_MODE_PASS);
	CU_ASSERT(strcmp(g->bdev.product_name, "dnv_gate") == 0);
	/* The name is taken. */
	CU_ASSERT(ut_gate_new("g0", NB, NULL, true, &rc) == NULL && rc == -EEXIST);
	g_g = g;
	ut_delete(g);

	/* A given UUID and block size, options and a lease. */
	spdk_uuid_generate(&u);
	a.name = "g1";
	a.num_blocks = 64;
	a.block_size = 512;
	a.has_uuid = true;
	spdk_uuid_copy(&a.uuid, &u);
	a.hold_deadline_ms = 19000;
	a.has_hold_sc = true;
	a.hold_sc = 3;
	a.queue_limit = 65535;
	a.has_hold_on_no_space = true;
	a.hold_on_no_space = true;
	a.lease_group = "pool9";
	a.lease_term = 4;
	set_thread(0);
	g = NULL;
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == 0);
	SPDK_CU_ASSERT_FATAL(g != NULL);
	CU_ASSERT(spdk_uuid_compare(&g->bdev.uuid, &u) == 0);
	CU_ASSERT(g->bdev.blocklen == 512 && g->bdev.blockcnt == 64);
	CU_ASSERT(g->hold_deadline_ms == 19000 && g->hold_sc == 3 && g->queue_limit == 65535);
	CU_ASSERT(g->hold_on_no_space && g->pub.hold_on_no_space);
	CU_ASSERT(g->lease == &g_lease_flag && strcmp(g_lease_group, "pool9") == 0 &&
		  g_lease_term == 4);
	ut_delete(g);

	/* Refusals: nothing registered, nothing open. */
	memset(&a, 0, sizeof(a));
	a.num_blocks = NB;
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == -EINVAL);
	a.name = "g2";
	a.num_blocks = 0;
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == -EINVAL);
	a.num_blocks = NB;
	a.block_size = 1000;
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == -EINVAL);
	a.block_size = 0;
	a.hold_deadline_ms = 19001;
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == -EINVAL);
	a.hold_deadline_ms = 0;
	a.queue_limit = 65536;
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == -EINVAL);
	a.queue_limit = 0;
	a.has_hold_sc = true;
	a.hold_sc = 256;
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == -EINVAL);
	a.has_hold_sc = false;
	a.lease_group = "";
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == -EINVAL);
	a.lease_group = NULL;
	/* A base that is refused (smaller) refuses the create. */
	fb_new("small", NB - 8);
	a.base = "small";
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == -EINVAL);
	CU_ASSERT(strstr(g_msg, "fewer") != NULL);
	a.base = "nosuch";
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == -ENODEV);
	/* A failed register leaves nothing. */
	a.base = NULL;
	g_register_rc = -ENOMEM;
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == -ENOMEM);
	g_register_rc = 0;
	poll_threads();
	CU_ASSERT(dnv_gate_first() == NULL);
	CU_ASSERT(obdev_by_name("g2") == NULL);
	/* A register that fails after the bdev was registered (the layer then
	 * unregisters it and destructs it): the base is released at once, no
	 * second unregister, and the destruct frees the gate. */
	fb = fb_new("b9", NB);
	a.name = "g3";
	a.base = "b9";
	unregs = g_unregister_calls;
	dones = g_destruct_done;
	g_register_late_rc = -ENOMEM;
	CU_ASSERT(dnv_gate_create(&a, &g, g_msg, sizeof(g_msg)) == -ENOMEM);
	g_register_late_rc = 0;
	g = dnv_gate_find("g3");
	SPDK_CU_ASSERT_FATAL(g != NULL);
	CU_ASSERT(g->deleting);
	poll_threads();
	CU_ASSERT(fb->opens == 0 && fb->claim == NULL);
	CU_ASSERT(g->state == DNV_GATE_NO_BASE);
	set_thread(0);
	CU_ASSERT(g->bdev.fn_table->destruct(g->bdev.ctxt) == 1);
	poll_threads();
	CU_ASSERT(dnv_gate_first() == NULL);
	CU_ASSERT(g_unregister_calls == unregs && g_destruct_done == dones + 1);

	/* With a base: active at once. */
	ctl_setup(true);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	CU_ASSERT(g_b0->claim != NULL && g_b0->opens == 1);
	CU_ASSERT(gch(1)->base_ch != NULL);
	ctl_teardown();
}

/* Row 12: attach. */
static void
test_attach(void)
{
	struct dnv_gate_opts o = { .has_hold_on_no_space = true, .hold_on_no_space = true };
	struct spdk_bdev_desc *d;
	struct spdk_bdev_io *b, *nb[2];
	struct fake_base *fb;
	struct dnv_gate *g2;
	struct ut_res r;
	int rc, pass;

	g_close_hook = ut_close_hook;
	g_g = ut_gate_new("g0", NB, NULL, true, &rc);
	SPDK_CU_ASSERT_FATAL(g_g != NULL);
	ut_get_ch(1);
	ut_get_ch(2);
	fb_new("small", NB - 1);
	fb = fb_new("bs512", NB * 8);
	fb->bdev.blocklen = 512;
	fb = fb_new("md", NB);
	fb->bdev.md_len = 8;
	fb = fb_new("wc", NB);
	fb->bdev.write_cache = 1;
	fb = fb_new("nowz", NB);
	fb->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES);
	fb = fb_new("claimed", NB);
	g2 = ut_gate_new("g2", NB, NULL, true, &rc);
	SPDK_CU_ASSERT_FATAL(g2 != NULL);

	CU_ASSERT(ut_attach("g0", "small", false) == -EINVAL);
	CU_ASSERT(ut_attach("g0", "bs512", false) == -EINVAL);
	CU_ASSERT(ut_attach("g0", "md", false) == -EINVAL);
	CU_ASSERT(ut_attach("g0", "wc", false) == -EINVAL);
	CU_ASSERT(ut_attach("g0", "nowz", false) == -ENOTSUP);
	CU_ASSERT(ut_attach("g0", "g2", false) == -EINVAL);
	CU_ASSERT(ut_attach("g0", "nosuch", false) == -ENODEV);
	/* A claim conflict: a writer without a claim is open. */
	set_thread(0);
	CU_ASSERT(spdk_bdev_open_ext("claimed", true, ut_ev, NULL, &d) == 0);
	CU_ASSERT(ut_attach("g0", "claimed", false) == -EPERM);
	set_thread(0);
	spdk_bdev_close(d);
	/* Read-only in mode pass. */
	CU_ASSERT(ut_attach("g0", "claimed", true) == -EINVAL);
	/* Each left the gate unchanged. */
	CU_ASSERT(g_g->state == DNV_GATE_NO_BASE && g_g->base == NULL);
	for (rc = 0; rc < g_nfb; rc++) {
		CU_ASSERT(g_fb[rc].opens == 0 && g_fb[rc].writers == 0);
		CU_ASSERT(g_fb[rc].claim == NULL && g_fb[rc].claims == 0);
	}

	/* Success: every channel gets a base channel, also one made later. */
	fb = fb_new("b1", NB + 64);
	CU_ASSERT(ut_attach("g0", "b1", false) == 0);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	CU_ASSERT(fb->claim != NULL && fb->claims == 1 && fb->opens == 1 && fb->writers == 1);
	CU_ASSERT(gch(1)->base_ch != NULL && gch(2)->base_ch != NULL);
	ut_get_ch(3);
	CU_ASSERT(gch(3)->base_ch != NULL);
	CU_ASSERT(fb->nch == 3);
	/* Attach again: the gate has a base. */
	CU_ASSERT(ut_attach("g0", "small", false) == -EINVAL);
	ut_delete(g2);

	/* A base error during the attach's walk, on a channel the walk already
	 * gave a base channel: the gate holds once the attach ends (DESIGN
	 * 5.2), and the channel's own hold has a deadline. */
	ut_delete(g_g);
	g_g = ut_gate_new("g0", NB, NULL, true, &rc);
	SPDK_CU_ASSERT_FATAL(g_g != NULL);
	ut_get_ch(1);
	ut_get_ch(2);
	ut_get_ch(3);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_attach("g0", "b1", false, ut_cb, &r);
	for (rc = 0; rc < 100 && gch(1)->base_ch == NULL; rc++) {
		poll_thread_times(1, 1);
	}
	SPDK_CU_ASSERT_FATAL(gch(1)->base_ch != NULL);
	CU_ASSERT(g_g->attaching && r.done == 0 && gch(2)->base_ch == NULL);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(!host_done(b) && gch(1)->self_hold);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.active);
	CU_ASSERT(g_g->hold.error.valid && g_g->hold.error.count == 1);
	CU_ASSERT(g_g->hold.reason == DNV_GATE_REASON_ERROR && g_g->hold.fail_st == ST_ANA);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 1);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 0);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 1 && !gch(1)->self_hold);
	fio_ok(fio_of(b));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(&b, 1);

	/* The kept hold keeps its kind (DESIGN 5.2). With the hold on no-space
	 * on, a no-space answer during the walk starts a hold on no-space once
	 * the attach ends (pass 0); an error answered after it in the same walk
	 * makes it a hold on error (pass 1). */
	for (pass = 0; pass < 2; pass++) {
		ut_delete(g_g);
		g_g = ut_gate_new("g0", NB, NULL, true, &rc);
		SPDK_CU_ASSERT_FATAL(g_g != NULL);
		ut_set_opts("g0", &o);
		ut_get_ch(1);
		ut_get_ch(2);
		ut_get_ch(3);
		memset(&r, 0, sizeof(r));
		set_thread(0);
		dnv_gate_attach("g0", "b1", false, ut_cb, &r);
		for (rc = 0; rc < 100 && gch(1)->base_ch == NULL; rc++) {
			poll_thread_times(1, 1);
		}
		SPDK_CU_ASSERT_FATAL(gch(1)->base_ch != NULL);
		CU_ASSERT(g_g->attaching && r.done == 0 && gch(2)->base_ch == NULL);
		nb[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
		nb[1] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
		fio_complete(fio_of(nb[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0,
			     SPDK_NVME_SC_CAPACITY_EXCEEDED);
		CU_ASSERT(!host_done(nb[0]) && gch(1)->self_hold);
		if (pass == 1) {
			fio_complete(fio_of(nb[1]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
			CU_ASSERT(!host_done(nb[1]));
		}
		poll_threads();
		CU_ASSERT(r.done == 1 && r.rc == 0);
		CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.active && !g_g->attaching);
		CU_ASSERT(g_g->hold.error.valid && g_g->hold.error.count == 1);
		if (pass == 0) {
			CU_ASSERT(g_g->hold.reason == DNV_GATE_REASON_NO_SPACE);
			CU_ASSERT(g_g->hold.fail_st == ST_CAP && gch(2)->pub.over_st == ST_CAP);
			CU_ASSERT(g_g->hold.error.sct == SPDK_NVME_SCT_GENERIC &&
				  g_g->hold.error.sc == SPDK_NVME_SC_CAPACITY_EXCEEDED);
			CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 1);
			CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 0);
		} else {
			CU_ASSERT(g_g->hold.reason == DNV_GATE_REASON_ERROR);
			CU_ASSERT(g_g->hold.fail_st == ST_ANA && gch(2)->pub.over_st == ST_ANA);
			CU_ASSERT(g_g->hold.error.status == SPDK_BDEV_IO_STATUS_FAILED);
			CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 1);
			CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 0);
		}
		/* The resume replays what the walk's IO left in the gate. */
		CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
		CU_ASSERT(r.ans.replayed == (uint64_t)pass + 1);
		CU_ASSERT(fio_ok_all() == 2);
		CU_ASSERT(host_of(nb[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
		CU_ASSERT(host_of(nb[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
		free_ios(nb, 2);
	}
	ctl_teardown();
}

/* Row 13: suspend and drain over three threads. */
static void
test_suspend_drain(void)
{
	struct spdk_bdev_io *b[6];
	struct ut_res r;
	int n;

	ctl_setup(true);
	ut_put_all_ch();
	ut_get_ch(1);
	ut_get_ch(2);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 1);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDING);
	/* Held IO is not submitted. */
	n = g_nlog;
	b[2] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 2, 1);
	b[3] = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 3, 1);
	CU_ASSERT(g_nlog == n && !host_done(b[2]) && !host_done(b[3]));
	/* A channel created while suspending queues and has no base channel. */
	ut_get_ch(3);
	CU_ASSERT(gch(3)->base_ch == NULL);
	b[4] = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE, 4, 1);
	CU_ASSERT(!host_done(b[4]) && g_nlog == n);
	/* The base stays open until the last IO in flight ends. */
	CU_ASSERT(g_b0->closes == 0);
	fio_ok(fio_of(b[0]));
	poll_threads();
	CU_ASSERT(g_b0->closes == 0 && r.done == 0);
	CU_ASSERT(gch(1)->base_ch == NULL);
	CU_ASSERT(gch(2)->base_ch != NULL && gch(2)->draining);
	fio_ok(fio_of(b[1]));
	poll_threads();
	CU_ASSERT(g_b0->closes == 1);
	CU_ASSERT(g_b0->claim == NULL && g_b0->opens == 0);
	/* The RPC answers after the close. */
	CU_ASSERT(r.done == 1 && r.rc == 0 && r.seq > g_b0->close_seq);
	CU_ASSERT(r.ans.queued == 3);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED);
	/* A channel created while suspended (on thread 0) queues and has no
	 * base channel. */
	ut_get_ch(0);
	CU_ASSERT(gch(0)->base_ch == NULL);
	CU_ASSERT(gch(0)->pub.admit == DNV_GATE_ADMIT_QUEUE);
	b[5] = ut_io(0, SPDK_BDEV_IO_TYPE_WRITE, 5, 1);
	CU_ASSERT(!host_done(b[5]));
	CU_ASSERT(dnv_gate_queued(g_g) == 4);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 4);
	CU_ASSERT(fio_ok_all() == 4);
	free_ios(b, 6);
	ctl_teardown();
}

/* Row 14: the replay order. */
static void
test_replay_order(void)
{
	struct spdk_bdev_io *b[16], *late, *rst;
	struct ut_res r;
	int i;

	ctl_setup(true);
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	/* Interleaved on three threads: t1 t1 t2 t3 t2 t1 t3 t3 t2. */
	{
		static const int th[9] = { 1, 1, 2, 3, 2, 1, 3, 3, 2 };

		for (i = 0; i < 9; i++) {
			b[i] = ut_io(th[i], SPDK_BDEV_IO_TYPE_WRITE, i, 1);
		}
	}
	g_nlog = 0;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 9);
	SPDK_CU_ASSERT_FATAL(g_nlog == 9);
	for (i = 0; i < 9; i++) {
		CU_ASSERT(g_log[i] == b[i]);
	}
	CU_ASSERT(fio_ok_all() == 9);
	free_ios(b, 9);
	for (i = 1; i <= 3; i++) {
		CU_ASSERT(gch(i)->r1_ref == NULL && !gch(i)->replaying);
	}

	/* -ENOMEM inside a run; IO arriving during the replay follow every
	 * held IO of their channel. */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	for (i = 0; i < 6; i++) {
		b[i] = ut_io(1 + (i / 2) % 3, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
	}
	g_b0->enomem = 1;
	g_nlog = 0;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 1);
	/* b0 waits for memory; b1 is behind it; the next run waits for the ack. */
	CU_ASSERT(g_nlog == 0 && g_nwaits == 1);
	late = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 10, 1);
	CU_ASSERT(!host_done(late) && fio_of(late) == NULL);
	wait_fire();
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	SPDK_CU_ASSERT_FATAL(g_nlog == 7);
	for (i = 0; i < 6; i++) {
		CU_ASSERT(g_log[i] == b[i]);
	}
	CU_ASSERT(g_log[6] == late);
	CU_ASSERT(fio_ok_all() == 7);
	free_ios(b, 6);
	free_ios(&late, 1);

	/* A channel whose replay IO a reset failed during R2 is skipped and kept
	 * until R3. */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	b[2] = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE, 2, 1);
	g_b0->enomem = 1;
	g_nlog = 0;
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 1);
	CU_ASSERT(gch(2)->r1_ref != NULL && gch(3)->r1_ref != NULL);
	rst = ut_io(2, SPDK_BDEV_IO_TYPE_RESET, 0, 0);
	poll_threads();
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_ABORTED);
	CU_ASSERT(host_of(b[2])->status == SPDK_BDEV_IO_STATUS_ABORTED);
	/* Kept until R3. */
	CU_ASSERT(gch(2)->r1_ref != NULL && gch(3)->r1_ref != NULL);
	wait_fire();
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0 && r.ans.replayed == 1);
	CU_ASSERT(gch(2)->r1_ref == NULL && gch(3)->r1_ref == NULL);
	CU_ASSERT(g_nlog == 1 && g_log[0] == b[0]);
	fio_ok(fio_of(b[0]));
	free_ios(b, 3);
	free_ios(&rst, 1);
	ctl_teardown();
}

/* Row 15: resume onto another base. */
static void
test_other_base(void)
{
	struct spdk_bdev_io *b[4];
	struct fake_base *b1, *b2, *b3, *small;
	struct ut_res r;
	uint64_t holds;

	ctl_setup(true);
	b1 = fb_new("b1", NB);
	b2 = fb_new("b2", NB * 2);
	small = fb_new("small", NB - 8);
	/* From suspended. */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	CU_ASSERT(ut_resume("g0", "small", -1, &r) == -EINVAL);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED && dnv_gate_queued(g_g) == 2);
	CU_ASSERT(small->opens == 0 && small->claim == NULL);
	CU_ASSERT(!host_done(b[0]) && !host_done(b[1]));
	CU_ASSERT(ut_resume("g0", "b1", -1, &r) == 0);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_g->base->bdev == &b1->bdev);
	CU_ASSERT(fio_count(b1) == 2 && b1->claim != NULL);
	CU_ASSERT(g_b0->opens == 0);
	CU_ASSERT(fio_ok_all() == 2);
	free_ios(b, 2);

	/* From held: the new base is opened and checked before the old one
	 * drains; a refusal leaves held, the old base open, the queue intact. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	CU_ASSERT(ut_resume("g0", "small", -1, &r) == -EINVAL);
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->base->bdev == &b1->bdev);
	CU_ASSERT(b1->opens == 1 && dnv_gate_queued(g_g) == 1);
	CU_ASSERT(ut_resume("g0", "b2", -1, &r) == 1);
	/* b2 open and claimed; b1 drains (b[1] in flight). */
	CU_ASSERT(g_g->state == DNV_GATE_RESUMING);
	CU_ASSERT(b2->opens == 1 && b2->claim != NULL);
	CU_ASSERT(b1->opens == 1);
	fio_ok(fio_of(b[1]));
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0 && r.ans.replayed == 1);
	CU_ASSERT(b1->opens == 0 && b1->claim == NULL);
	CU_ASSERT(g_g->base->bdev == &b2->bdev);
	CU_ASSERT(fio_count(b2) == 1 && fio_of(b[0])->fb == b2);
	CU_ASSERT(fio_ok_all() == 1);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 2);

	/* From held, the old base's IO in flight fails during its drain: R1
	 * collects it with the rest, so the resume ends active, with no new hold
	 * (DESIGN 5.2). */
	b3 = fb_new("b3", NB);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	holds = dnv_gate_cnt_get(&g_g->cnt.holds);
	CU_ASSERT(ut_resume("g0", "b3", -1, &r) == 1);
	CU_ASSERT(g_g->state == DNV_GATE_RESUMING && g_g->old != NULL);
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(!host_done(b[1]));
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0 && r.ans.replayed == 2);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == holds);
	CU_ASSERT(g_g->base->bdev == &b3->bdev && b2->opens == 0);
	CU_ASSERT(fio_count(b3) == 2);
	CU_ASSERT(fio_ok_all() == 2);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 2);
	ctl_teardown();
}

/* Row 16: the deadline's resume action. */
static void
test_deadline_resume(void)
{
	struct spdk_bdev_io *b[4];
	struct fake_base *nb;
	struct ut_res r;
	uint64_t holds;

	ctl_setup(true);
	/* From suspending with a stuck drain. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(ut_suspend("g0", 100, DNV_GATE_ACTION_RESUME, 0, &r) == 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	CU_ASSERT(gch(2)->base_ch == NULL && gch(1)->draining);
	ut_wait_ms(50);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDING && r.done == 0);
	ut_wait_ms(60);
	CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	/* Base kept, base channels back, the held IO replayed. */
	CU_ASSERT(g_b0->closes == 0 && g_b0->opens == 1);
	CU_ASSERT(gch(1)->base_ch != NULL && gch(2)->base_ch != NULL && gch(3)->base_ch != NULL);
	CU_ASSERT(!gch(1)->draining);
	CU_ASSERT(fio_of(b[1]) != NULL);
	/* A late "drained" is ignored. */
	fio_ok(fio_of(b[0]));
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_b0->opens == 1 && gch(1)->base_ch != NULL);
	fio_ok(fio_of(b[1]));
	free_ios(b, 2);

	/* The deadline fires while the drain's walk has not reached the
	 * channels yet: the drain is called off for good, and the IO that ends
	 * afterwards closes nothing. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_suspend("g0", 1, true, DNV_GATE_ACTION_RESUME, false, 0, 0, ut_cb, &r);
	spdk_delay_us(10000);
	poll_thread(0);
	CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
	CU_ASSERT(g_g->state == DNV_GATE_RESUMING);
	fio_ok(fio_of(b[0]));
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
	CU_ASSERT(g_b0->closes == 0 && g_b0->opens == 1);
	CU_ASSERT(gch(1)->base_ch != NULL && gch(2)->base_ch != NULL && gch(3)->base_ch != NULL);
	CU_ASSERT(!gch(1)->draining);
	free_ios(b, 1);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(fio_of(b[0]) != NULL);
	fio_ok(fio_of(b[0]));
	free_ios(b, 1);

	/* ... and the IO in flight fails during the call-off, before R1: R1
	 * collects it, so the gate ends active, with no new hold (DESIGN 5.2). */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	holds = dnv_gate_cnt_get(&g_g->cnt.holds);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_suspend("g0", 1, true, DNV_GATE_ACTION_RESUME, false, 0, 0, ut_cb, &r);
	spdk_delay_us(10000);
	poll_thread(0);
	CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
	SPDK_CU_ASSERT_FATAL(g_g->state == DNV_GATE_RESUMING && g_g->rsm != NULL);
	CU_ASSERT(!g_g->rsm->r1_started);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(!host_done(b[0]) && gch(1)->self_hold);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == holds);
	CU_ASSERT(!gch(1)->self_hold && fio_of(b[0]) != NULL);
	fio_ok(fio_of(b[0]));
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 1);

	/* From suspended: reopened, UUID checked. */
	CU_ASSERT(ut_suspend("g0", 100, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	CU_ASSERT(g_b0->opens == 0);
	b[0] = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	ut_wait_ms(110);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_b0->opens == 1 && g_b0->claim != NULL);
	CU_ASSERT(fio_of(b[0]) != NULL && fio_of(b[0])->fb == g_b0);
	fio_ok(fio_of(b[0]));
	free_ios(b, 1);

	/* A mismatch releases with 3/0x02. */
	CU_ASSERT(ut_suspend("g0", 100, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fb_gone(g_b0);
	nb = fb_new("b0", NB);
	ut_wait_ms(110);
	CU_ASSERT(host_st(b[0]) == ST_ANA);
	CU_ASSERT(g_g->state == DNV_GATE_NO_BASE);
	CU_ASSERT(nb->opens == 0);
	free_ios(b, 1);
	ctl_teardown();
}

/* Row 17: the deadline's fail action. */
static void
test_deadline_fail(void)
{
	const uint16_t s = DNV_GATE_ST(SPDK_NVME_SCT_PATH, 0x00);
	const uint16_t s2 = DNV_GATE_ST(SPDK_NVME_SCT_GENERIC, 0x0b);
	struct spdk_bdev_io *b[4];
	struct ut_res r;

	ctl_setup(true);
	/* From suspending. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(ut_suspend("g0", 100, DNV_GATE_ACTION_FAIL, s, &r) == 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	b[2] = ut_io(3, SPDK_BDEV_IO_TYPE_READ, 2, 1);
	ut_wait_ms(110);
	CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
	CU_ASSERT(host_st(b[1]) == s && host_st(b[2]) == s);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_deadline) == 2);
	/* The close only after the last IO in flight. */
	CU_ASSERT(g_b0->closes == 0 && g_g->state == DNV_GATE_RELEASING);
	fio_ok(fio_of(b[0]));
	poll_threads();
	CU_ASSERT(g_b0->closes == 1 && g_g->state == DNV_GATE_NO_BASE);
	free_ios(b, 3);
	CU_ASSERT(ut_attach("g0", "b0", false) == 0);

	/* From suspended: no base; later IO 3/0x02. */
	CU_ASSERT(ut_suspend("g0", 100, DNV_GATE_ACTION_FAIL, s2, &r) == 0);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	ut_wait_ms(110);
	CU_ASSERT(host_st(b[0]) == s2);
	CU_ASSERT(g_g->state == DNV_GATE_NO_BASE);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(host_st(b[1]) == ST_ANA);
	free_ios(b, 2);
	ctl_teardown();
}

/* Row 18: the hold's deadline. */
static void
test_hold_deadline(void)
{
	struct dnv_gate_opts o = { .has_hold_deadline_ms = true, .hold_deadline_ms = 100,
				   .has_hold_sc = true, .hold_sc = 3
				 };
	const uint16_t hs = DNV_GATE_ST(SPDK_NVME_SCT_PATH, 3);
	struct spdk_bdev_io *b[4];
	struct fake_base *b1, *ro1;
	struct ut_res r;
	int pass;

	ctl_setup(true);
	ut_set_opts("g0", &o);
	for (pass = 0; pass < 2; pass++) {
		b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
		fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
		poll_threads();
		CU_ASSERT(g_g->state == DNV_GATE_HELD);
		b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 1, 1);
		CU_ASSERT(fio_of(b[1]) == NULL);
		ut_wait_ms(110);
		CU_ASSERT(host_st(b[0]) == hs && host_st(b[1]) == hs);
		CU_ASSERT(g_g->state == DNV_GATE_ACTIVE);
		CU_ASSERT(g_g->mode == DNV_GATE_MODE_FAIL_ALL && g_g->mode_by_deadline);
		CU_ASSERT(g_g->mode_st == hs);
		/* Base kept. */
		CU_ASSERT(g_b0->opens == 1 && g_b0->claim != NULL);
		b[2] = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE, 2, 1);
		CU_ASSERT(host_st(b[2]) == hs);
		/* resume, then set_mode pass, each end it. */
		if (pass == 0) {
			CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
			CU_ASSERT(r.ans.replayed == 0);
		} else {
			CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_PASS, 0) == 0);
		}
		CU_ASSERT(g_g->mode == DNV_GATE_MODE_PASS && !g_g->mode_by_deadline);
		b[3] = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE, 3, 1);
		CU_ASSERT(fio_of(b[3]) != NULL);
		fio_ok(fio_of(b[3]));
		free_ios(b, 4);
	}

	/* The mode set_mode gave comes back when the deadline's mode ends; a
	 * fail_all the agent set is not replaced. */
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_WRITES, 0) == 0);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	ut_wait_ms(110);
	CU_ASSERT(host_st(b[0]) == hs);
	CU_ASSERT(g_g->mode == DNV_GATE_MODE_FAIL_ALL && g_g->mode_by_deadline);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(g_g->mode == DNV_GATE_MODE_FAIL_WRITES && g_g->mode_st == ST_IDE);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_ALL, ST_ANA) == 0);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_WRITES, 0) == 0);
	free_ios(b, 1);
	b[0] = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_ALL, DNV_GATE_ST(0, 0x0b)) == 0);
	CU_ASSERT(host_st(b[0]) == DNV_GATE_ST(0, 0x0b));
	ut_wait_ms(110);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->mode_by_deadline);
	CU_ASSERT(g_g->mode_st == DNV_GATE_ST(0, 0x0b));
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_PASS, 0) == 0);
	free_ios(b, 1);

	/* A deadline during a resuming that drains the old base. */
	b1 = fb_new("b1", NB);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	CU_ASSERT(ut_resume("g0", "b1", -1, &r) == 1);
	CU_ASSERT(g_g->state == DNV_GATE_RESUMING && b1->opens == 1);
	ut_wait_ms(110);
	CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
	CU_ASSERT(b1->opens == 0 && b1->claim == NULL);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_g->base->bdev == &g_b0->bdev);
	CU_ASSERT(g_g->mode == DNV_GATE_MODE_FAIL_ALL && g_g->mode_by_deadline);
	CU_ASSERT(host_st(b[0]) == hs);
	CU_ASSERT(gch(1)->base_ch != NULL && gch(2)->base_ch != NULL);
	fio_ok(fio_of(b[1]));
	poll_threads();
	CU_ASSERT(g_b0->opens == 1);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 2);

	/* The deadline's fail_all would end in mode pass: a resume onto a
	 * read-only base is refused (DESIGN 6; 15 point 15) until set_mode gives
	 * fail_writes. */
	CU_ASSERT(g_g->mode_by_deadline && g_g->mode_before == DNV_GATE_MODE_PASS);
	ro1 = fb_new("ro1", NB);
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED);
	CU_ASSERT(ut_resume("g0", "ro1", 1, &r) == -EINVAL);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED && ro1->opens == 0);
	CU_ASSERT(g_g->mode == DNV_GATE_MODE_FAIL_ALL && g_g->mode_by_deadline);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_WRITES, 0) == 0);
	CU_ASSERT(ut_resume("g0", "ro1", 1, &r) == 0);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_g->base->read_only);
	CU_ASSERT(g_g->mode == DNV_GATE_MODE_FAIL_WRITES && ro1->claim == NULL);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(host_st(b[0]) == ST_IDE);
	free_ios(b, 1);
	ctl_teardown();

	/* A hold on no-space resumed onto another base keeps its deadline while
	 * the old base drains (DESIGN 5.4). An error of the old base before R1,
	 * during that drain (pass 0) or during the call-off at the deadline
	 * (pass 1), turns it into a hold on error (5.2): the held row fails the
	 * queue with 3/hold_sc and sets fail_all by the deadline. */
	o.has_hold_on_no_space = true;
	o.hold_on_no_space = true;
	for (pass = 0; pass < 2; pass++) {
		ctl_setup(true);
		ut_set_opts("g0", &o);
		b1 = fb_new("b1", NB);
		b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
		b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
		b[2] = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE, 2, 1);
		fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0,
			     SPDK_NVME_SC_CAPACITY_EXCEEDED);
		poll_threads();
		CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.reason == DNV_GATE_REASON_NO_SPACE);
		CU_ASSERT(g_g->hold.fail_st == ST_CAP);
		CU_ASSERT(ut_resume("g0", "b1", -1, &r) == 1);
		SPDK_CU_ASSERT_FATAL(g_g->state == DNV_GATE_RESUMING && g_g->rsm != NULL);
		CU_ASSERT(g_g->rsm->draining_old && !g_g->rsm->r1_started);
		if (pass == 1) {
			/* The deadline fires on the gate thread alone: the resume
			 * answers, and the call-off's walk has not run yet. */
			spdk_delay_us(100 * 1000);
			poll_thread(0);
			CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
			SPDK_CU_ASSERT_FATAL(g_g->state == DNV_GATE_RESUMING && g_g->rsm != NULL);
			CU_ASSERT(!g_g->rsm->draining_old && !g_g->rsm->r1_started);
			CU_ASSERT(g_g->hold.reason == DNV_GATE_REASON_NO_SPACE);
		}
		fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
		CU_ASSERT(!host_done(b[1]));
		poll_threads();
		if (pass == 0) {
			CU_ASSERT(g_g->state == DNV_GATE_RESUMING && g_g->old != NULL);
			CU_ASSERT(g_g->hold.reason == DNV_GATE_REASON_ERROR && g_g->hold.fail_st == hs);
			CU_ASSERT(g_g->hold.error.valid && g_g->hold.error.count == 1 &&
				  g_g->hold.error.status == SPDK_BDEV_IO_STATUS_FAILED);
			CU_ASSERT(gch(1)->pub.over_st == hs);
			ut_wait_ms(110);
			CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
		}
		CU_ASSERT(host_st(b[0]) == hs && host_st(b[1]) == hs);
		CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active);
		CU_ASSERT(g_g->mode == DNV_GATE_MODE_FAIL_ALL && g_g->mode_by_deadline &&
			  g_g->mode_st == hs);
		CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 1);
		CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 1);
		CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_deadline) == 2);
		CU_ASSERT(g_g->base->bdev == &g_b0->bdev && b1->opens == 0 && b1->claim == NULL);
		/* The old base's last IO ends there. */
		fio_ok(fio_of(b[2]));
		CU_ASSERT(host_of(b[2])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
		free_ios(b, 3);
		ctl_teardown();
	}

	/* Once the old base has drained no deadline applies: an error of its
	 * last IO, whose hold message comes after its "drained", reaches the
	 * gate in R0. The hold stays on no-space, and R1 replays the IO with
	 * the rest onto the new base (5.2). */
	ctl_setup(true);
	ut_set_opts("g0", &o);
	b1 = fb_new("b1", NB);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0,
		     SPDK_NVME_SC_CAPACITY_EXCEEDED);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.reason == DNV_GATE_REASON_NO_SPACE);
	CU_ASSERT(ut_resume("g0", "b1", -1, &r) == 1);
	SPDK_CU_ASSERT_FATAL(g_g->state == DNV_GATE_RESUMING && g_g->rsm != NULL);
	CU_ASSERT(g_g->rsm->draining_old && g_g->old != NULL);
	fio_complete(fio_of(b[1]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(!host_done(b[1]));
	/* The gate thread alone: "drained" closes the old base and starts R0,
	 * then the hold message arrives. */
	poll_thread(0);
	SPDK_CU_ASSERT_FATAL(g_g->state == DNV_GATE_RESUMING && g_g->rsm != NULL);
	CU_ASSERT(!g_g->rsm->draining_old && !g_g->rsm->r1_started && g_g->old == NULL);
	CU_ASSERT(g_b0->opens == 0 && r.done == 0);
	CU_ASSERT(g_g->hold.active && g_g->hold.reason == DNV_GATE_REASON_NO_SPACE &&
		  g_g->hold.fail_st == ST_CAP);
	CU_ASSERT(g_g->hold.error.valid && g_g->hold.error.count == 2 &&
		  g_g->hold.error.sc == SPDK_NVME_SC_CAPACITY_EXCEEDED);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 0);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0 && r.ans.replayed == 2);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active);
	CU_ASSERT(g_g->base->bdev == &b1->bdev && g_g->mode == DNV_GATE_MODE_PASS &&
		  !g_g->mode_by_deadline);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds) == 0);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.holds_no_space) == 1);
	CU_ASSERT(dnv_gate_cnt_get(&g_g->cnt.failed_deadline) == 0);
	CU_ASSERT(fio_count(b1) == 2 && fio_ok_all() == 2);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 2);
	ctl_teardown();
}

/* Row 19: limits and refusals. */
static void
test_limits(void)
{
	const uint16_t s = DNV_GATE_ST(SPDK_NVME_SCT_PATH, 0x02);
	struct dnv_gate_opts o;
	struct ut_res r;

	ctl_setup(true);
	CU_ASSERT(ut_suspend("g0", 1000, -1, 0, &r) == -EINVAL);
	CU_ASSERT(ut_suspend("g0", 0, DNV_GATE_ACTION_RESUME, 0, &r) == -EINVAL);
	CU_ASSERT(ut_suspend("g0", 20001, DNV_GATE_ACTION_RESUME, 0, &r) == -EINVAL);
	CU_ASSERT(ut_suspend("g0", 1000, DNV_GATE_ACTION_FAIL, 0, &r) == -EINVAL);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_suspend("g0", 1000, true, DNV_GATE_ACTION_FAIL, true, 0, 0, ut_cb, &r);
	CU_ASSERT(r.done == 1 && r.rc == -EINVAL);
	dnv_gate_suspend("g0", 1000, true, DNV_GATE_ACTION_FAIL, true, 8, 2, ut_cb, &r);
	CU_ASSERT(r.done == 2 && r.rc == -EINVAL);
	CU_ASSERT(ut_suspend("nosuch", 1000, DNV_GATE_ACTION_RESUME, 0, &r) == -ENODEV);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active);

	memset(&o, 0, sizeof(o));
	o.has_hold_deadline_ms = true;
	set_thread(0);
	memset(&r, 0, sizeof(r));
	o.hold_deadline_ms = 0;
	dnv_gate_set_options("g0", &o, ut_cb, &r);
	CU_ASSERT(r.rc == -EINVAL);
	o.hold_deadline_ms = 19001;
	dnv_gate_set_options("g0", &o, ut_cb, &r);
	CU_ASSERT(r.rc == -EINVAL);
	memset(&o, 0, sizeof(o));
	o.has_queue_limit = true;
	o.queue_limit = 0;
	dnv_gate_set_options("g0", &o, ut_cb, &r);
	CU_ASSERT(r.rc == -EINVAL);
	o.queue_limit = 65536;
	dnv_gate_set_options("g0", &o, ut_cb, &r);
	CU_ASSERT(r.rc == -EINVAL);
	CU_ASSERT(r.done == 4);
	CU_ASSERT(g_g->hold_deadline_ms == 10000 && g_g->queue_limit == 1024);
	/* The hold on no-space: a bool, set and cleared alone; a refused set
	 * changes it not. */
	memset(&o, 0, sizeof(o));
	o.has_hold_on_no_space = true;
	o.hold_on_no_space = true;
	dnv_gate_set_options("g0", &o, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 5 && r.rc == 0);
	CU_ASSERT(g_g->hold_on_no_space && gch(1)->pub.hold_on_no_space && g_g->hold_on_error);
	o.has_queue_limit = true;
	o.queue_limit = 0;
	o.hold_on_no_space = false;
	dnv_gate_set_options("g0", &o, ut_cb, &r);
	CU_ASSERT(r.done == 6 && r.rc == -EINVAL && g_g->hold_on_no_space);
	o.has_queue_limit = false;
	dnv_gate_set_options("g0", &o, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 7 && r.rc == 0);
	CU_ASSERT(!g_g->hold_on_no_space && !gch(2)->pub.hold_on_no_space);

	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_FAIL_ALL, 0) == -EINVAL);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_PASS, 0) == 0);

	/* One transition at a time; the state's own refusals. */
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == -EINVAL);
	CU_ASSERT(ut_attach("g0", "b0", false) == -EINVAL);
	CU_ASSERT(ut_suspend("g0", 1000, DNV_GATE_ACTION_FAIL, s, &r) == 0);
	CU_ASSERT(ut_suspend("g0", 1000, DNV_GATE_ACTION_FAIL, s, &r) == -EINVAL);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	{
		struct spdk_bdev_io *b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);

		CU_ASSERT(ut_suspend("g0", 1000, DNV_GATE_ACTION_RESUME, 0, &r) == 1);
		CU_ASSERT(ut_suspend("g0", 1000, DNV_GATE_ACTION_RESUME, 0, &(struct ut_res) {}) == -EBUSY);
		CU_ASSERT(ut_resume("g0", NULL, -1, &(struct ut_res) {}) == -EBUSY);
		fio_ok(fio_of(b));
		poll_threads();
		CU_ASSERT(r.done == 1 && r.rc == 0);
		free_ios(&b, 1);
	}
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	ctl_teardown();
}

/* Row 20: removal of the base. */
static void
test_remove(void)
{
	struct dnv_gate_opts o = { .has_hold_deadline_ms = true, .hold_deadline_ms = 100,
				   .has_hold_sc = true, .hold_sc = 3
				 };
	struct spdk_bdev_io *b[4];
	struct fake_base *b1;
	struct ut_res r;

	/* Active, hold on error: a suspend with reason base_removed. */
	ctl_setup(true);
	ut_set_opts("g0", &o);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fb_remove(g_b0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDING);
	CU_ASSERT(g_g->hold.reason == DNV_GATE_REASON_BASE_REMOVED);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	CU_ASSERT(!host_done(b[1]));
	CU_ASSERT(g_b0->closes == 0);
	fio_ok(fio_of(b[0]));
	poll_threads();
	CU_ASSERT(g_b0->closes == 1 && g_g->state == DNV_GATE_SUSPENDED);
	ut_wait_ms(110);
	/* 3/hold_sc, not the 3/0x02 of a release. */
	CU_ASSERT(host_st(b[1]) == DNV_GATE_ST(SPDK_NVME_SCT_PATH, 3));
	CU_ASSERT(g_g->state == DNV_GATE_NO_BASE);
	free_ios(b, 2);
	fb_gone(g_b0);
	ctl_teardown();

	/* Without hold on error: a release with 3/0x02. */
	ctl_setup(false);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fb_remove(g_b0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_RELEASING);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	CU_ASSERT(host_st(b[1]) == ST_ANA);
	fio_ok(fio_of(b[0]));
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_NO_BASE && g_b0->closes == 1);
	free_ios(b, 2);
	fb_gone(g_b0);
	ctl_teardown();

	/* During resuming: acted on after it. */
	ctl_setup(true);
	ut_set_opts("g0", &o);
	b1 = fb_new("b1", NB);
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b1->enomem = 1;
	CU_ASSERT(ut_resume("g0", "b1", -1, &r) == 1);
	fb_remove(b1);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_RESUMING && g_g->remove_pending);
	wait_fire();
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDING);
	CU_ASSERT(g_g->hold.reason == DNV_GATE_REASON_BASE_REMOVED);
	fio_ok(fio_of(b[0]));
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED && b1->opens == 0);
	free_ios(b, 1);
	fb_gone(b1);
	ctl_teardown();
}

/* Row 21: delete. */
static void
test_delete(void)
{
	struct spdk_bdev_io *b[4];
	struct ut_res r, rs;
	int i;

	/* Refused while claimed. */
	ctl_setup(true);
	obdev_by_bdev(&g_g->bdev)->claimed = true;
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_delete("g0", ut_cb, &r);
	CU_ASSERT(r.done == 1 && r.rc == -EBUSY);
	CU_ASSERT(!g_g->deleting && g_unregister_calls == 0);
	obdev_by_bdev(&g_g->bdev)->claimed = false;

	/* During a hold the queue fails 3/0x02 before the unregister. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	for (i = 1; i < 4; i++) {
		b[i] = ut_io(i, SPDK_BDEV_IO_TYPE_WRITE, i, 1);
	}
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_delete("g0", ut_cb, &r);
	poll_threads();
	for (i = 0; i < 4; i++) {
		CU_ASSERT(host_st(b[i]) == ST_ANA);
		CU_ASSERT(host_of(b[i])->order < g_unregister_seq);
	}
	CU_ASSERT(g_unregister_calls == 1);
	CU_ASSERT(strcmp(dnv_gate_state_str(g_g), "deleting") == 0);
	ut_put_all_ch();
	set_thread(0);
	CU_ASSERT(g_g->bdev.fn_table->destruct(g_g->bdev.ctxt) == 1);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0 && g_destruct_done == 1);
	g_g = NULL;
	free_ios(b, 4);
	ctl_teardown();

	/* During suspending it takes over the drain. */
	ctl_setup(true);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &rs) == 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_delete("g0", ut_cb, &r);
	poll_threads();
	CU_ASSERT(rs.done == 1 && rs.rc == -ECANCELED);
	CU_ASSERT(host_st(b[1]) == ST_ANA);
	CU_ASSERT(g_b0->closes == 0 && g_g->state == DNV_GATE_RELEASING);
	fio_ok(fio_of(b[0]));
	poll_threads();
	CU_ASSERT(g_b0->closes == 1);
	ut_put_all_ch();
	set_thread(0);
	CU_ASSERT(g_g->bdev.fn_table->destruct(g_g->bdev.ctxt) == 1);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	g_g = NULL;
	free_ios(b, 2);
	ctl_teardown();

	/* A destruct the layer starts by itself releases first. */
	ctl_setup(true);
	ut_put_all_ch();
	set_thread(0);
	CU_ASSERT(g_g->bdev.fn_table->destruct(g_g->bdev.ctxt) == 1);
	poll_threads();
	CU_ASSERT(g_b0->opens == 0 && g_b0->claim == NULL);
	CU_ASSERT(g_destruct_done == 1);
	g_g = NULL;
	ctl_teardown();
}

/* Row 23: the status JSON in each state; the RPCs' parameter errors. */
static void
test_status(void)
{
	struct spdk_jsonrpc_request *q, *q2;
	struct spdk_bdev_io *b[2];
	struct ut_res r;

	ctl_setup(true);
	q = ut_rpc("dnv_gate_get", "{\"name\":\"g0\"}");
	poll_threads();
	CU_ASSERT(q->answered && q->code == 0 && ut_json_ok(q));
	CU_ASSERT(has(q, "\"state\":\"active\""));
	CU_ASSERT(has(q, "\"base\":{\"name\":\"b0\""));
	CU_ASSERT(has(q, "\"mode\":{\"mode\":\"pass\",\"by\":\"rpc\"}"));
	CU_ASSERT(has(q, "\"hold\":null"));
	CU_ASSERT(has(q, "\"in_flight\":0"));
	CU_ASSERT(has(q, "\"hold_on_error\":{\"enabled\":true,\"deadline_ms\":10000,\"sc\":2},"
		      "\"hold_on_no_space\":false,\"lease\":null"));
	CU_ASSERT(has(q, "\"holds\":0,\"holds_no_space\":0,\"replayed\""));
	free(q);

	/* Held, with IO in flight. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 8, 4);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	q = ut_rpc("dnv_gate_get", NULL);
	poll_threads();
	CU_ASSERT(q->answered && ut_json_ok(q));
	CU_ASSERT(has(q, "\"state\":\"held\""));
	CU_ASSERT(has(q, "\"queued\":1"));
	CU_ASSERT(has(q, "\"in_flight\":1"));
	CU_ASSERT(has(q, "\"reason\":\"error\""));
	CU_ASSERT(has(q, "\"action\":\"fail\",\"nvme_sct\":3,\"nvme_sc\":2"));
	CU_ASSERT(has(q, "\"error\":{\"nvme_sct\":0,\"nvme_sc\":6,\"io_type\":\"write\","
		      "\"offset_blocks\":8,\"num_blocks\":4,\"count\":1}"));
	CU_ASSERT(has(q, "\"holds\":1,\"holds_no_space\":0"));
	free(q);
	fio_ok(fio_of(b[1]));
	CU_ASSERT(ut_suspend("g0", 5000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	q = ut_rpc("dnv_gate_get", NULL);
	poll_threads();
	CU_ASSERT(has(q, "\"state\":\"suspended\""));
	CU_ASSERT(has(q, "\"base\":null"));
	CU_ASSERT(has(q, "\"closed_base\":{\"name\":\"b0\""));
	CU_ASSERT(has(q, "\"reason\":\"suspend\""));
	CU_ASSERT(has(q, "\"action\":\"resume\""));
	free(q);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	fio_ok_all();
	free_ios(b, 2);

	/* Through the RPCs: modes, lease, options, and their errors. */
	q = ut_rpc("dnv_gate_set_mode", "{\"name\":\"g0\",\"mode\":\"fail_writes\"}");
	poll_threads();
	CU_ASSERT(q->answered && q->is_bool && q->bool_val);
	free(q);
	q = ut_rpc("dnv_gate_set_lease", "{\"name\":\"g0\",\"lease_group\":\"p1\",\"lease_term\":3}");
	poll_threads();
	CU_ASSERT(q->answered && q->code == 0 && has(q, "\"lost\":false"));
	free(q);
	q = ut_rpc("dnv_gate_get", "{\"name\":\"g0\"}");
	poll_threads();
	CU_ASSERT(has(q, "\"mode\":{\"mode\":\"fail_writes\",\"by\":\"rpc\",\"nvme_sct\":0,\"nvme_sc\":6}"));
	CU_ASSERT(has(q, "\"lease\":{\"group\":\"p1\",\"term\":3,\"lost\":false}"));
	free(q);
	q = ut_rpc("dnv_gate_set_lease", "{\"name\":\"g0\",\"clear\":true}");
	poll_threads();
	CU_ASSERT(q->answered && q->code == 0);
	free(q);
	q = ut_rpc("dnv_gate_set_options", "{\"name\":\"g0\",\"queue_limit\":7,\"hold_on_error\":false}");
	poll_threads();
	CU_ASSERT(q->answered && q->is_bool);
	CU_ASSERT(g_g->queue_limit == 7 && !g_g->hold_on_error && !g_g->hold_on_no_space);
	free(q);
	q = ut_rpc("dnv_gate_set_mode", "{\"name\":\"g0\",\"mode\":\"pass\"}");
	poll_threads();
	CU_ASSERT(q->answered && q->is_bool);
	free(q);
	q = ut_rpc("dnv_gate_set_options", "{\"name\":\"g0\",\"hold_on_no_space\":true}");
	poll_threads();
	CU_ASSERT(q->answered && q->is_bool && q->bool_val);
	CU_ASSERT(g_g->hold_on_no_space && g_g->queue_limit == 7);
	free(q);
	q = ut_rpc("dnv_gate_get", "{\"name\":\"g0\"}");
	poll_threads();
	CU_ASSERT(has(q, "\"hold_on_no_space\":true"));
	free(q);
	/* A hold on no-space in the status: its reason, Capacity Exceeded as
	 * its fail status, its first error, and its counter. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 24, 2);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_NVME_ERROR, 0, SPDK_NVME_SC_CAPACITY_EXCEEDED);
	poll_threads();
	q = ut_rpc("dnv_gate_get", "{\"name\":\"g0\"}");
	poll_threads();
	CU_ASSERT(has(q, "\"state\":\"held\""));
	CU_ASSERT(has(q, "\"reason\":\"no_space\""));
	CU_ASSERT(has(q, "\"action\":\"fail\",\"nvme_sct\":0,\"nvme_sc\":129"));
	CU_ASSERT(has(q, "\"error\":{\"nvme_sct\":0,\"nvme_sc\":129,\"io_type\":\"write\","
		      "\"offset_blocks\":24,\"num_blocks\":2,\"count\":1}"));
	CU_ASSERT(has(q, "\"holds\":1,\"holds_no_space\":1"));
	free(q);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	fio_ok_all();
	free_ios(b, 1);
	q = ut_rpc("dnv_gate_set_options", "{\"name\":\"g0\",\"hold_on_no_space\":false}");
	poll_threads();
	CU_ASSERT(q->answered && q->is_bool && !g_g->hold_on_no_space);
	free(q);

	q = ut_rpc("dnv_gate_get", "{\"name\":\"nosuch\"}");
	CU_ASSERT(q->code == -ENODEV);
	free(q);
	q = ut_rpc("dnv_gate_create", "{\"num_blocks\":8}");
	CU_ASSERT(q->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(q);
	q = ut_rpc("dnv_gate_create", "{\"name\":\"gx\",\"num_blocks\":8,\"uuid\":\"zz\"}");
	CU_ASSERT(q->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(q);
	q = ut_rpc("dnv_gate_create", "{\"name\":\"gx\",\"num_blocks\":8,\"queue_limit\":0}");
	CU_ASSERT(q->code == -EINVAL);
	free(q);
	q = ut_rpc("dnv_gate_create", "{\"name\":\"g0\",\"num_blocks\":8}");
	CU_ASSERT(q->code == -EEXIST);
	free(q);
	/* A lease is a group and a term together, as in set_lease. */
	q = ut_rpc("dnv_gate_create", "{\"name\":\"gx\",\"num_blocks\":8,\"lease_group\":\"p1\"}");
	CU_ASSERT(q->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(q);
	q = ut_rpc("dnv_gate_create", "{\"name\":\"gx\",\"num_blocks\":8,\"lease_term\":3}");
	CU_ASSERT(q->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(q);
	CU_ASSERT(dnv_gate_find("gx") == NULL);
	q = ut_rpc("dnv_gate_suspend", "{\"name\":\"g0\",\"deadline_ms\":100,\"action\":\"pause\"}");
	CU_ASSERT(q->code == -EINVAL);
	free(q);
	q = ut_rpc("dnv_gate_suspend", "{\"name\":\"g0\",\"deadline_ms\":100}");
	CU_ASSERT(q->code == -EINVAL);
	free(q);
	q = ut_rpc("dnv_gate_suspend", "{\"name\":\"g0\",\"action\":\"resume\"}");
	CU_ASSERT(q->code == -EINVAL);
	free(q);
	q = ut_rpc("dnv_gate_set_mode", "{\"name\":\"g0\",\"mode\":\"weird\"}");
	CU_ASSERT(q->code == -EINVAL);
	free(q);
	q = ut_rpc("dnv_gate_set_mode", "{\"name\":\"g0\",\"mode\":\"fail_all\",\"nvme_sct\":3}");
	CU_ASSERT(q->code == -EINVAL);
	free(q);
	q = ut_rpc("dnv_gate_set_lease", "{\"name\":\"g0\",\"lease_group\":\"p1\"}");
	CU_ASSERT(q->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(q);
	q = ut_rpc("dnv_gate_set_options", "{\"name\":\"g0\",\"hold_deadline_ms\":0}");
	CU_ASSERT(q->code == -EINVAL);
	free(q);
	/* A number in place of the hold on no-space's bool: the decode texts. */
	q = ut_rpc("dnv_gate_set_options", "{\"name\":\"g0\",\"hold_on_no_space\":1}");
	CU_ASSERT(q->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	CU_ASSERT(strcmp(q->msg, "expected name, optional hold_on_error, hold_on_no_space, "
			 "hold_deadline_ms, hold_sc and queue_limit") == 0);
	free(q);
	q = ut_rpc("dnv_gate_create", "{\"name\":\"gx\",\"num_blocks\":8,\"hold_on_no_space\":1}");
	CU_ASSERT(q->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	CU_ASSERT(strcmp(q->msg, "expected name (string), num_blocks and optional uuid, block_size, "
			 "base, hold_on_error, hold_on_no_space, hold_deadline_ms, hold_sc, "
			 "queue_limit, lease_group, lease_term") == 0);
	free(q);
	CU_ASSERT(!g_g->hold_on_no_space && dnv_gate_find("gx") == NULL);
	q = ut_rpc("dnv_gate_attach", "{\"name\":\"g0\"}");
	CU_ASSERT(q->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(q);
	q = ut_rpc("dnv_gate_resume", "{\"name\":\"g0\",\"read_only\":3}");
	CU_ASSERT(q->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(q);
	q = ut_rpc("dnv_gate_delete", NULL);
	CU_ASSERT(q->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(q);

	/* Create and delete through the RPCs; no base. */
	q = ut_rpc("dnv_gate_create", "{\"name\":\"gx\",\"num_blocks\":8,\"uuid\":"
		   "\"0d9b8f2e-5a4c-4d36-9d25-0b1e8f3a7c61\",\"hold_on_no_space\":true}");
	CU_ASSERT(q->code == 0 && has(q, "\"gx\""));
	free(q);
	q = ut_rpc("dnv_gate_get", "{\"name\":\"gx\"}");
	poll_threads();
	CU_ASSERT(has(q, "\"state\":\"no_base\""));
	CU_ASSERT(has(q, "\"hold_on_no_space\":true"));
	CU_ASSERT(has(q, "\"uuid\":\"0d9b8f2e-5a4c-4d36-9d25-0b1e8f3a7c61\""));
	CU_ASSERT(has(q, "\"num_blocks\":8"));
	free(q);
	q = ut_rpc("dnv_gate_delete", "{\"name\":\"gx\"}");
	poll_threads();
	CU_ASSERT(!q->answered);
	set_thread(0);
	dnv_gate_find("gx")->bdev.fn_table->destruct(dnv_gate_find("gx"));
	/* Its io_device is unregistered and the gate not yet freed: a get walks
	 * nothing and shows in_flight null. */
	SPDK_CU_ASSERT_FATAL(dnv_gate_find("gx") != NULL);
	CU_ASSERT(dnv_gate_find("gx")->io_device_gone);
	q2 = ut_rpc("dnv_gate_get", "{\"name\":\"gx\"}");
	CU_ASSERT(q2->answered && q2->code == 0 && ut_json_ok(q2));
	CU_ASSERT(has(q2, "\"name\":\"gx\""));
	CU_ASSERT(has(q2, "\"state\":\"deleting\""));
	CU_ASSERT(has(q2, "\"in_flight\":null"));
	free(q2);
	poll_threads();
	CU_ASSERT(q->answered && q->is_bool && q->bool_val);
	CU_ASSERT(dnv_gate_find("gx") == NULL);
	free(q);
	ctl_teardown();
}

/* Row 25: gates share a base (DESIGN 6): each read-write gate takes the
 * shared claim with the module's key on a descriptor of its own; a suspend
 * or a delete of one releases its claim alone. */
static void
test_shared_base(void)
{
	struct spdk_io_channel *c2[UT_NTHREADS] = {};
	struct dnv_gate *g2, *g3, *g4, *g5;
	struct dnv_gate_channel *gc2;
	struct spdk_bdev_io *b[2];
	struct spdk_bdev_desc *d;
	struct fake_base *b1, *b2;
	struct ut_res r;
	int rc, t;

	g_close_hook = ut_close_hook;
	b1 = fb_new("b1", NB);
	b2 = fb_new("b2", NB);
	g_g = ut_gate_new("g0", NB, NULL, true, &rc);
	SPDK_CU_ASSERT_FATAL(g_g != NULL);
	g2 = ut_gate_new("g2", NB, NULL, true, &rc);
	SPDK_CU_ASSERT_FATAL(g2 != NULL);
	for (t = 1; t < UT_NTHREADS; t++) {
		ut_get_ch(t);
		set_thread(t);
		c2[t] = spdk_get_io_channel(g2);
		SPDK_CU_ASSERT_FATAL(c2[t] != NULL);
	}

	/* Both attach read-write: two claims of one key, a descriptor each;
	 * on every thread both gates' channels hold the base's one channel. */
	CU_ASSERT(ut_attach("g0", "b1", false) == 0);
	CU_ASSERT(ut_attach("g2", "b1", false) == 0);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g2->state == DNV_GATE_ACTIVE);
	CU_ASSERT(b1->claims == 2 && b1->claim != NULL && b1->claim_key == DNV_GATE_SHARED_CLAIM_KEY);
	CU_ASSERT(b1->opens == 2 && b1->writers == 2);
	CU_ASSERT(g_g->base->desc != g2->base->desc);
	for (t = 1; t < UT_NTHREADS; t++) {
		gc2 = spdk_io_channel_get_ctx(c2[t]);
		CU_ASSERT(gch(t)->base_ch != NULL && gc2->base_ch == gch(t)->base_ch);
		CU_ASSERT(gc2->base_desc == g2->base->desc && gch(t)->base_desc == g_g->base->desc);
	}
	CU_ASSERT(b1->nch == UT_NTHREADS - 1);

	/* A write through each reaches the base. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = host_io(&g2->bdev, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);
	host_submit(2, c2[2], b[1]);
	SPDK_CU_ASSERT_FATAL(fio_of(b[0]) != NULL && fio_of(b[1]) != NULL);
	CU_ASSERT(fio_of(b[0])->fb == b1 && fio_of(b[0])->op == FOP_WRITE);
	CU_ASSERT(fio_of(b[1])->fb == b1 && fio_of(b[1])->op == FOP_WRITE);
	CU_ASSERT(fio_ok_all() == 2);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 2);

	/* g0's suspend closes its descriptor alone: g2 keeps its claim and
	 * passes IO, g0 queues. */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED && b1->closes == 1);
	CU_ASSERT(b1->claims == 1 && b1->claim != NULL && b1->claim->ctx == g2->base);
	CU_ASSERT(b1->opens == 1 && b1->writers == 1 && b1->nch == UT_NTHREADS - 1);
	CU_ASSERT(g2->state == DNV_GATE_ACTIVE);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	CU_ASSERT(!host_done(b[0]) && fio_of(b[0]) == NULL);
	b[1] = host_io(&g2->bdev, SPDK_BDEV_IO_TYPE_WRITE, 24, 1);
	host_submit(1, c2[1], b[1]);
	SPDK_CU_ASSERT_FATAL(fio_of(b[1]) != NULL);
	CU_ASSERT(fio_of(b[1])->fb == b1);
	fio_ok(fio_of(b[1]));
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	/* A writer without a claim is refused while a gate claims the base. */
	set_thread(0);
	CU_ASSERT(spdk_bdev_open_ext("b1", true, ut_ev, NULL, &d) == -EPERM);
	/* g0's resume claims again and replays its queue on the base. */
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);
	CU_ASSERT(r.ans.replayed == 1 && g_g->state == DNV_GATE_ACTIVE);
	CU_ASSERT(b1->claims == 2 && b1->opens == 2 && b1->writers == 2);
	SPDK_CU_ASSERT_FATAL(fio_of(b[0]) != NULL);
	CU_ASSERT(fio_of(b[0])->fb == b1);
	CU_ASSERT(fio_ok_all() == 1);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 2);
	set_thread(0);
	CU_ASSERT(spdk_bdev_open_ext("b1", true, ut_ev, NULL, &d) == -EPERM);

	/* With a writer without a claim open first, no gate claims. */
	g3 = ut_gate_new("g3", NB, NULL, true, &rc);
	SPDK_CU_ASSERT_FATAL(g3 != NULL);
	g4 = ut_gate_new("g4", NB, NULL, true, &rc);
	SPDK_CU_ASSERT_FATAL(g4 != NULL);
	set_thread(0);
	CU_ASSERT(spdk_bdev_open_ext("b2", true, ut_ev, NULL, &d) == 0);
	CU_ASSERT(ut_attach("g3", "b2", false) == -EPERM);
	CU_ASSERT(ut_attach("g4", "b2", false) == -EPERM);
	CU_ASSERT(g3->state == DNV_GATE_NO_BASE && g4->state == DNV_GATE_NO_BASE);
	CU_ASSERT(b2->claims == 0 && b2->claim == NULL && b2->opens == 1 && b2->writers == 1);
	set_thread(0);
	spdk_bdev_close(d);
	ut_delete(g3);
	ut_delete(g4);

	/* A read-only attach (a transfer's gate) takes no claim. */
	g5 = ut_gate_new("g5", NB, NULL, true, &rc);
	SPDK_CU_ASSERT_FATAL(g5 != NULL);
	CU_ASSERT(ut_set_mode("g5", DNV_GATE_MODE_FAIL_WRITES, 0) == 0);
	CU_ASSERT(ut_attach("g5", "b1", true) == 0);
	CU_ASSERT(g5->state == DNV_GATE_ACTIVE && g5->base != NULL && g5->base->read_only);
	CU_ASSERT(b1->claims == 2 && b1->opens == 3 && b1->writers == 2);
	ut_delete(g5);
	CU_ASSERT(b1->claims == 2 && b1->opens == 2);

	/* g2's delete leaves g0 serving on its own claim. */
	for (t = 1; t < UT_NTHREADS; t++) {
		set_thread(t);
		spdk_put_io_channel(c2[t]);
	}
	poll_threads();
	ut_delete(g2);
	CU_ASSERT(b1->claims == 1 && b1->claim != NULL && b1->claim->ctx == g_g->base);
	CU_ASSERT(b1->opens == 1 && b1->writers == 1);
	b[0] = ut_io(3, SPDK_BDEV_IO_TYPE_WRITE, 32, 1);
	SPDK_CU_ASSERT_FATAL(fio_of(b[0]) != NULL);
	CU_ASSERT(fio_of(b[0])->fb == b1);
	CU_ASSERT(fio_ok_all() == 1);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free_ios(b, 1);
	/* The last claim goes with the last gate. */
	ut_delete(g_g);
	CU_ASSERT(b1->claims == 0 && b1->claim == NULL && b1->claim_key == 0);
	CU_ASSERT(b1->opens == 0 && b1->writers == 0);
	ut_teardown();
}

/* Every allocation of the module's walks, resumes and messages fails from
 * ut_alloc_fail to ut_alloc_ok. SPDK's own allocations (its channel
 * iterator, its messages and pollers) are not the module's and still work. */
static void
ut_alloc_fail(void)
{
	g_dnv_gate_ut_alloc_fail = INT_MAX;
}

static void
ut_alloc_ok(void)
{
	g_dnv_gate_ut_alloc_fail = 0;
}

/* The place of gate IO b among the base submits since g_nlog was cleared. */
static int
ut_log_pos(struct spdk_bdev_io *b)
{
	int i;

	for (i = 0; i < g_nlog; i++) {
		if (g_log[i] == b) {
			return i;
		}
	}
	return -1;
}

/* Five held IO: b[0], b[3] on thread 1, b[1], b[4] on thread 2, b[2] on
 * thread 3, all at the base once the resume ended, each channel's in the
 * order they reached the gate; completed. */
static void
ut_check_replayed(struct spdk_bdev_io **b)
{
	int i;

	CU_ASSERT(g_nlog == 5);
	for (i = 0; i < 5; i++) {
		CU_ASSERT(ut_log_pos(b[i]) >= 0);
	}
	CU_ASSERT(ut_log_pos(b[0]) < ut_log_pos(b[3]));
	CU_ASSERT(ut_log_pos(b[1]) < ut_log_pos(b[4]));
	CU_ASSERT(fio_ok_all() == 5);
	for (i = 0; i < 5; i++) {
		CU_ASSERT(host_of(b[i])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	}
}

static void
ut_hold_five(struct spdk_bdev_io **b, int first)
{
	static const int th[5] = { 1, 2, 3, 1, 2 };
	int i;

	for (i = first; i < 5; i++) {
		b[i] = ut_io(th[i], SPDK_BDEV_IO_TYPE_WRITE, i, 1);
		CU_ASSERT(!host_done(b[i]) && fio_of(b[i]) == NULL);
	}
}

/* Row 26: no transition allocates once it has started (DESIGN 3). With
 * every allocation of the module's walks, resumes and messages failing, a
 * suspend reaches suspended, a release no_base, a resume active with every
 * held IO at the base, a hold's deadline fails its queue, also after it
 * called a resume's drain off; a deadline whose fail walk is still busy
 * fires again at the next tick. */
static void
test_alloc_failure(void)
{
	const uint16_t s = DNV_GATE_ST(SPDK_NVME_SCT_PATH, 0x00);
	const uint16_t hs = DNV_GATE_ST(SPDK_NVME_SCT_PATH, 3);
	struct dnv_gate_opts o = { .has_hold_deadline_ms = true, .hold_deadline_ms = 100,
				   .has_hold_sc = true, .hold_sc = 3
				 };
	struct spdk_bdev_io *b[5];
	struct fake_base *b1;
	struct ut_res r;
	int i;

	ctl_setup(true);

	/* A suspend with IO in flight on two threads: the drain's walk. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	ut_alloc_fail();
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 1);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDING);
	fio_ok(fio_of(b[0]));
	fio_ok(fio_of(b[1]));
	poll_threads();
	ut_alloc_ok();
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED && g_b0->opens == 0 && g_b0->claim == NULL);
	free_ios(b, 2);
	CU_ASSERT(ut_resume("g0", NULL, -1, &r) == 0);

	/* The fail action at the deadline while suspended: the release with no
	 * base. */
	CU_ASSERT(ut_suspend("g0", 100, DNV_GATE_ACTION_FAIL, s, &r) == 0);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDED);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	ut_alloc_fail();
	ut_wait_ms(110);
	ut_alloc_ok();
	CU_ASSERT(host_st(b[0]) == s);
	CU_ASSERT(g_g->state == DNV_GATE_NO_BASE);
	free_ios(b, 1);
	CU_ASSERT(ut_attach("g0", "b0", false) == 0);

	/* ... while suspending with a stuck IO: the release takes the drain over;
	 * the queue fails at once, no_base once the IO ends. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(ut_suspend("g0", 100, DNV_GATE_ACTION_FAIL, s, &r) == 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	b[2] = ut_io(3, SPDK_BDEV_IO_TYPE_READ, 2, 1);
	ut_alloc_fail();
	ut_wait_ms(110);
	CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
	CU_ASSERT(host_st(b[1]) == s && host_st(b[2]) == s);
	CU_ASSERT(g_g->state == DNV_GATE_RELEASING && g_b0->opens == 1);
	fio_ok(fio_of(b[0]));
	poll_threads();
	ut_alloc_ok();
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(g_g->state == DNV_GATE_NO_BASE && g_b0->opens == 0);
	free_ios(b, 3);
	CU_ASSERT(ut_attach("g0", "b0", false) == 0);

	/* Held IO on three threads, a resume started (R1 at once), then every
	 * allocation failing: R2's run cannot be sent, R3 replays per channel. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	ut_hold_five(b, 1);
	g_nlog = 0;
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_resume("g0", NULL, -1, ut_cb, &r);
	ut_alloc_fail();
	poll_threads();
	ut_alloc_ok();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active && g_g->rsm == NULL);
	ut_check_replayed(b);
	free_ios(b, 5);

	/* The same from suspended: R0 starts with the resume, then every
	 * allocation fails for R1 and R3 (R0 with no memory: below). */
	CU_ASSERT(ut_suspend("g0", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
	ut_hold_five(b, 0);
	g_nlog = 0;
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_resume("g0", NULL, -1, ut_cb, &r);
	ut_alloc_fail();
	poll_threads();
	ut_alloc_ok();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_b0->opens == 1 && g_g->rsm == NULL);
	ut_check_replayed(b);
	free_ios(b, 5);

	/* A suspend's resume action at its deadline, its drain stuck: the
	 * resume is allocated and the call-off's walk starts at the deadline,
	 * then every allocation fails for R1 and R3 (the call-off with no
	 * memory: below). */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_suspend("g0", 100, true, DNV_GATE_ACTION_RESUME, false, 0, 0, ut_cb, &r);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDING && gch(1)->draining);
	ut_hold_five(b, 1);
	ut_wait_ms(90);
	CU_ASSERT(g_g->state == DNV_GATE_SUSPENDING && r.done == 0);
	for (i = 0; i < 10 && r.done == 0; i++) {
		spdk_delay_us(10000);
		poll_thread(0);
	}
	CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
	SPDK_CU_ASSERT_FATAL(g_g->state == DNV_GATE_RESUMING && g_g->rsm != NULL);
	g_nlog = 0;
	ut_alloc_fail();
	poll_threads();
	ut_alloc_ok();
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_g->rsm == NULL && g_b0->opens == 1);
	CU_ASSERT(!gch(1)->draining && gch(1)->base_ch != NULL);
	CU_ASSERT(g_nlog == 4);
	CU_ASSERT(ut_log_pos(b[1]) >= 0 && ut_log_pos(b[2]) >= 0 && ut_log_pos(b[3]) >= 0);
	CU_ASSERT(ut_log_pos(b[1]) < ut_log_pos(b[4]));
	CU_ASSERT(fio_ok_all() == 5);
	for (i = 0; i < 5; i++) {
		CU_ASSERT(host_of(b[i])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	}
	free_ios(b, 5);

	/* A hold left to its deadline: the fail walk; 3/hold_sc and fail_all by
	 * the deadline. */
	ut_set_opts("g0", &o);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 1, 1);
	ut_alloc_fail();
	ut_wait_ms(110);
	ut_alloc_ok();
	CU_ASSERT(host_st(b[0]) == hs && host_st(b[1]) == hs);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && !g_g->hold.active);
	CU_ASSERT(g_g->mode == DNV_GATE_MODE_FAIL_ALL && g_g->mode_by_deadline && g_g->mode_st == hs);
	CU_ASSERT(!g_g->deadline_walk.busy);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_PASS, 0) == 0);
	free_ios(b, 2);

	/* The fail walk of an earlier deadline not yet ended at the deadline:
	 * the gate stays held, its hold and its poller kept, and the next tick
	 * fails the queue. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	g_g->deadline_walk.busy = true;
	ut_alloc_fail();
	/* To the deadline, and one tick past it. */
	while (spdk_get_ticks() < g_g->hold.deadline) {
		spdk_delay_us(10000);
		poll_threads();
	}
	ut_wait_ms(10);
	CU_ASSERT(g_g->state == DNV_GATE_HELD && g_g->hold.active && !g_g->hold.fired);
	CU_ASSERT(g_g->poller != NULL && !host_done(b[0]));
	g_g->deadline_walk.busy = false;
	ut_wait_ms(10);
	ut_alloc_ok();
	CU_ASSERT(host_st(b[0]) == hs);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_g->mode_by_deadline);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_PASS, 0) == 0);
	free_ios(b, 1);

	/* A resume onto another base from held, an IO of the old base stuck:
	 * the resume and the old base's drain start, then every allocation
	 * fails; R0 starts once that IO ended, then R1 and R3. */
	b1 = fb_new("b1", NB);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	ut_hold_five(b, 2);
	g_nlog = 0;
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_gate_resume("g0", "b1", -1, ut_cb, &r);
	ut_alloc_fail();
	poll_threads();
	CU_ASSERT(r.done == 0 && g_g->state == DNV_GATE_RESUMING && g_g->old != NULL);
	CU_ASSERT(b1->opens == 1 && fio_count(b1) == 0);
	fio_ok(fio_of(b[1]));
	poll_threads();
	ut_alloc_ok();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_g->rsm == NULL && g_g->old == NULL);
	CU_ASSERT(g_g->base->bdev == &b1->bdev && g_b0->opens == 0 && g_b0->claim == NULL);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(g_nlog == 4 && fio_count(b1) == 4);
	CU_ASSERT(ut_log_pos(b[0]) >= 0 && ut_log_pos(b[2]) >= 0 && ut_log_pos(b[4]) >= 0);
	CU_ASSERT(ut_log_pos(b[0]) < ut_log_pos(b[3]));
	CU_ASSERT(fio_ok_all() == 4);
	for (i = 0; i < 5; i++) {
		CU_ASSERT(host_of(b[i])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	}
	free_ios(b, 5);

	/* The same with the hold's deadline passing while the old base still
	 * drains: the resume fails, and with every allocation failing the
	 * deadline calls the drain off on the resume's walk, then the held
	 * row's fail walk fails the queue. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	fio_complete(fio_of(b[0]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	poll_threads();
	CU_ASSERT(g_g->state == DNV_GATE_HELD);
	b[2] = ut_io(3, SPDK_BDEV_IO_TYPE_READ, 2, 1);
	CU_ASSERT(ut_resume("g0", "b0", -1, &r) == 1);
	CU_ASSERT(g_g->state == DNV_GATE_RESUMING && g_g->old != NULL && g_b0->opens == 1);
	ut_alloc_fail();
	ut_wait_ms(110);
	ut_alloc_ok();
	CU_ASSERT(r.done == 1 && r.rc == -ETIMEDOUT);
	CU_ASSERT(g_b0->opens == 0 && g_b0->claim == NULL);
	CU_ASSERT(g_g->state == DNV_GATE_ACTIVE && g_g->rsm == NULL && !g_g->hold.active);
	CU_ASSERT(g_g->base->bdev == &b1->bdev && b1->opens == 1);
	CU_ASSERT(g_g->mode == DNV_GATE_MODE_FAIL_ALL && g_g->mode_by_deadline && g_g->mode_st == hs);
	CU_ASSERT(host_st(b[0]) == hs && host_st(b[2]) == hs);
	CU_ASSERT(!gch(2)->draining && gch(1)->base_ch != NULL && gch(2)->base_ch != NULL);
	CU_ASSERT(!g_g->deadline_walk.busy);
	fio_ok(fio_of(b[1]));
	poll_threads();
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(ut_set_mode("g0", DNV_GATE_MODE_PASS, 0) == 0);
	free_ios(b, 3);
	ctl_teardown();
}

/* Row 22: shutdown. Last: the module refuses afterwards. */
static void
test_shutdown(void)
{
	struct spdk_jsonrpc_request *qs, *qr, *q;
	struct spdk_bdev_io *b[4];
	struct fake_base *b1;
	struct dnv_gate *g1;
	int rc, n;

	ctl_setup(true);
	b1 = fb_new("b1", NB);
	g1 = ut_gate_new("g1", NB, "b1", true, &rc);
	SPDK_CU_ASSERT_FATAL(g1 != NULL);
	/* A suspend waiting for a stuck drain on g0. */
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	qs = ut_rpc("dnv_gate_suspend", "{\"name\":\"g0\",\"deadline_ms\":10000,\"action\":\"resume\"}");
	poll_threads();
	CU_ASSERT(!qs->answered);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	/* A resume of g1 waiting in R2 (its first run waits for memory). */
	{
		struct spdk_io_channel *c1;
		struct ut_res r;

		set_thread(3);
		c1 = spdk_get_io_channel(g1);
		CU_ASSERT(ut_suspend("g1", 10000, DNV_GATE_ACTION_RESUME, 0, &r) == 0);
		b[2] = host_io(&g1->bdev, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
		host_submit(3, c1, b[2]);
		b[3] = host_io(&g1->bdev, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
		host_submit(3, c1, b[3]);
		b1->enomem = 1;
		qr = ut_rpc("dnv_gate_resume", "{\"name\":\"g1\"}");
		poll_threads();
		CU_ASSERT(!qr->answered && g1->state == DNV_GATE_RESUMING);

		set_thread(0);
		dnv_gate_rpc_shutdown();
		CU_ASSERT(qs->answered && qs->code == -ESHUTDOWN);
		CU_ASSERT(qr->answered && qr->code == -ESHUTDOWN);
		poll_threads();
		/* g0's queue failed 3/0x02; the drain goes on. */
		CU_ASSERT(host_st(b[1]) == ST_ANA);
		CU_ASSERT(g_g->state == DNV_GATE_RELEASING);
		/* g1 is released after its resume. */
		CU_ASSERT(g1->release_pending);
		wait_fire();
		poll_threads();
		CU_ASSERT(g1->state == DNV_GATE_RELEASING || g1->state == DNV_GATE_NO_BASE);
		/* Later RPCs are refused. */
		q = ut_rpc("dnv_gate_set_mode", "{\"name\":\"g0\",\"mode\":\"pass\"}");
		CU_ASSERT(q->code == -ESHUTDOWN);
		free(q);
		q = ut_rpc("dnv_gate_create", "{\"name\":\"g9\",\"num_blocks\":8}");
		CU_ASSERT(q->code == -ESHUTDOWN);
		free(q);
		/* No hold starts afterwards: an IO that fails at a released
		 * base gets 3/0x02. */
		fio_complete(fio_of(b[2]), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
		CU_ASSERT(host_st(b[2]) == ST_ANA);
		n = fio_ok_all();
		CU_ASSERT(n == 2);
		poll_threads();
		CU_ASSERT(g1->state == DNV_GATE_NO_BASE && b1->opens == 0);
		CU_ASSERT(host_of(b[3])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
		set_thread(3);
		spdk_put_io_channel(c1);
		poll_threads();
	}
	CU_ASSERT(g_g->state == DNV_GATE_NO_BASE && g_b0->opens == 0);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	/* The module refuses new transitions. */
	CU_ASSERT(ut_attach("g0", "b0", false) == -ESHUTDOWN);
	free(qs);
	free(qr);
	free_ios(b, 4);
	/* The layer's shutdown destructs every gate. */
	ut_put_all_ch();
	set_thread(0);
	g1->bdev.fn_table->destruct(g1);
	g_g->bdev.fn_table->destruct(g_g);
	poll_threads();
	g_g = NULL;
	ut_teardown();
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;

	CU_initialize_registry();
	suite = CU_add_suite("gate_ctl", NULL, NULL);
	CU_ADD_TEST(suite, test_create);
	CU_ADD_TEST(suite, test_attach);
	CU_ADD_TEST(suite, test_suspend_drain);
	CU_ADD_TEST(suite, test_replay_order);
	CU_ADD_TEST(suite, test_other_base);
	CU_ADD_TEST(suite, test_deadline_resume);
	CU_ADD_TEST(suite, test_deadline_fail);
	CU_ADD_TEST(suite, test_hold_deadline);
	CU_ADD_TEST(suite, test_limits);
	CU_ADD_TEST(suite, test_remove);
	CU_ADD_TEST(suite, test_delete);
	CU_ADD_TEST(suite, test_status);
	CU_ADD_TEST(suite, test_shared_base);
	CU_ADD_TEST(suite, test_alloc_failure);
	CU_ADD_TEST(suite, test_shutdown);

	allocate_threads(UT_NTHREADS);
	set_thread(0);
	nfail = spdk_ut_run_tests(argc, argv, NULL);
	return ut_main_end(nfail);
}
