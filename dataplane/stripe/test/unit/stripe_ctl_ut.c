/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of the control side of dnv_stripe (stripe/design/DESIGN.md 12,
 * rows 12-17, and the RPCs of 10): module/dnv_stripe.c,
 * module/dnv_stripe_io.c and module/dnv_stripe_rpc.c, #included, on SPDK's
 * simulated threads:
 *
 *   thread 0      the app thread: create, removal, delete, destruct and the
 *                 RPC handlers run there;
 *   threads 1-3   hold channels of the stripe or view (standing in for the
 *                 bdev layer's) and submit IO.
 *
 * The bdev layer is faked (stripe_ut_fakes.h): members and sources are fake
 * bdevs whose IO the test completes; spdk_bdev_unregister records the call
 * and sends REMOVE to the object's openers, and the test plays the layer's
 * part afterwards (ut_layer_destruct: put the channels, call destruct). The
 * close fake checks that no channel of the object still alive holds the
 * member, the test's own and those whose destroy is pending alike, and that
 * it runs on thread 0. JSON-RPC requests are faked; the answers are written
 * with SPDK's JSON library and parsed back.
 *
 * Run with "make unit-run" or "make UT=stripe_ctl_ut unit-run".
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
#define MIB	(1024u * 1024u)

static void
ut_event_cb(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
	int *events = ctx;

	if (events != NULL) {
		(*events)++;
	}
}

static int
ut_nobdevs(void)
{
	int i, n = 0;

	for (i = 0; i < OBDEV_MAX; i++) {
		n += g_obdev[i].bdev != NULL;
	}
	return n;
}

/* Three or four members "m0".. of that many blocks; a stripe "s0" over them,
 * unit 8 blocks, is g_ss, with channels on threads 1 and 2. */
static void
ut_new_s0(struct fake_member **fms, uint32_t n, uint64_t blocks)
{
	char name[16];
	uint32_t i;

	ut_setup();
	for (i = 0; i < n; i++) {
		snprintf(name, sizeof(name), "m%u", i);
		fms[i] = fm_new(name, blocks);
	}
	g_ss = ut_create("s0", n, fms, U8);
	ut_get_ch(1);
	ut_get_ch(2);
}

/* ------------------------------------------------------------------ */
/* 12. create refusals                                                 */
/* ------------------------------------------------------------------ */

static void
ut_refuse(int want, const char *name, uint32_t n, const char *const *names, uint64_t unit)
{
	struct dnv_stripe *s;
	int rc, before = ut_nobdevs(), stripes = ut_count(DNV_STRIPE_KIND_STRIPE), holds = ut_holds();

	s = ut_create_names(name, n, names, unit, &rc);
	CU_ASSERT(rc == want);
	CU_ASSERT(s == NULL);
	CU_ASSERT(g_msg[0] != '\0');
	poll_threads();
	CU_ASSERT(ut_holds() == holds);
	CU_ASSERT(ut_nobdevs() == before);
	CU_ASSERT(ut_count(DNV_STRIPE_KIND_STRIPE) == stripes);
}

static void
test_create_refusals(void)
{
	struct fake_member *fms[DNV_STRIPE_MAX_MEMBERS + 1], *bad;
	const char *names[DNV_STRIPE_MAX_MEMBERS + 1];
	struct dnv_stripe_create_args a = {};
	struct spdk_bdev_desc *hold;
	struct dnv_stripe *s, *s2;
	char name[16];
	uint32_t i;
	int rc;

	ut_setup();
	for (i = 0; i < 4; i++) {
		snprintf(name, sizeof(name), "m%u", i);
		fms[i] = fm_new(name, 64);
	}

	/* Created: members in order, each opened for writing and claimed
	 * READ_MANY_WRITE_ONE on thread 0 (DESIGN 8). */
	s = ut_create("s0", 4, fms, U8);
	CU_ASSERT(s->kind == DNV_STRIPE_KIND_STRIPE && s->n == 4 && s->nslots == 4);
	for (i = 0; i < 4; i++) {
		CU_ASSERT(s->members[i].bdev == &fms[i]->bdev);
		CU_ASSERT(strcmp(s->members[i].name, fms[i]->name) == 0);
		CU_ASSERT(s->members[i].num_blocks == 64);
		CU_ASSERT(dnv_stripe_mstate(&s->members[i]) == DNV_STRIPE_PRESENT);
		CU_ASSERT(fms[i]->claim_type == SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE);
		CU_ASSERT(fms[i]->nclaims == 1 && fms[i]->claim_thread == 0);
		CU_ASSERT(fms[i]->open_thread == 0 && fms[i]->writers == 1);
	}
	CU_ASSERT(s->bdev.blockcnt == 256);
	CU_ASSERT(dnv_stripe_find("s0", DNV_STRIPE_KIND_STRIPE) == s);
	CU_ASSERT(dnv_stripe_find("s0", DNV_STRIPE_KIND_VIEW) == NULL);
	CU_ASSERT(spdk_bdev_get_by_name("s0") == &s->bdev);

	/* -EEXIST: the name in use, by a stripe or any bdev; the given UUID in
	 * use (the layer refuses it). */
	fms[4] = fm_new("m4", 64);
	fms[5] = fm_new("m5", 64);
	names[0] = "m4";
	names[1] = "m5";
	ut_refuse(-EEXIST, "s0", 2, names, U8);
	ut_refuse(-EEXIST, "m0", 2, names, U8);
	a.name = "s1";
	a.members = names;
	a.nmembers = 2;
	a.unit = U8;
	a.has_uuid = true;
	a.uuid = s->bdev.uuid;
	s2 = NULL;
	CU_ASSERT(dnv_stripe_create(&a, &s2, g_msg, sizeof(g_msg)) == -EEXIST);
	CU_ASSERT(s2 == NULL && fms[4]->opens == 0 && fms[5]->opens == 0);
	CU_ASSERT(dnv_stripe_find("s1", DNV_STRIPE_KIND_STRIPE) == NULL);
	/* A member claimed by another stripe (as by a gate): -EPERM at the
	 * write open. */
	names[0] = "m4";
	names[1] = "m1";
	CU_ASSERT(ut_create_names("s1", 2, names, U8, &rc) == NULL && rc == -EPERM);
	CU_ASSERT(fms[4]->opens == 0 && fms[4]->nclaims == 0 && fms[1]->nclaims == 1);
	ut_delete(s);
	CU_ASSERT(fms[0]->close_thread == 0 && fms[3]->close_thread == 0);
	CU_ASSERT(ut_nothing_open());

	/* By alias: the status keeps the name given. */
	snprintf(fms[1]->alias, sizeof(fms[1]->alias), "lvs1/c3");
	names[0] = "m0";
	names[1] = "lvs1/c3";
	s = ut_create_names("s1", 2, names, U8, &rc);
	SPDK_CU_ASSERT_FATAL(s != NULL);
	CU_ASSERT(strcmp(s->members[1].name, "lvs1/c3") == 0 && s->members[1].bdev == &fms[1]->bdev);
	ut_delete(s);

	/* Each refusal of DESIGN 9; nothing stays open or claimed. */
	names[0] = "m0";
	names[1] = "m1";
	ut_refuse(-EINVAL, "", 2, names, U8);			/* no name */
	ut_refuse(-EINVAL, NULL, 2, names, U8);
	ut_refuse(-EINVAL, "s1", 1, names, U8);		/* N = 1: no stripe of one slice */
	ut_refuse(-EINVAL, "s1", 0, names, U8);
	ut_refuse(-EINVAL, "s1", 2, names, 0);			/* unit 0 */
	ut_refuse(-EINVAL, "s1", 2, names, 2048);		/* below 4 KiB */
	ut_refuse(-EINVAL, "s1", 2, names, 3 * UT_BS);		/* not a power of two */
	ut_refuse(-EINVAL, "s1", 2, names, 2 * MIB);		/* above 1 MiB */
	for (i = 0; i <= DNV_STRIPE_MAX_MEMBERS; i++) {
		names[i] = "m0";
	}
	ut_refuse(-E2BIG, "s1", DNV_STRIPE_MAX_MEMBERS + 1, names, 4096);	/* N = 33 */
	names[0] = "m0";
	names[1] = "m1";
	names[2] = "m2";
	names[3] = "m3";
	names[4] = "m4";
	ut_refuse(-EINVAL, "s1", 5, names, MIB);		/* 1 MiB x 5 above 4 MiB */
	ut_refuse(-EINVAL, "s1", 2, names, 4 * MIB);		/* 4 MiB x 2 */
	names[1] = "nope";
	ut_refuse(-ENODEV, "s1", 2, names, U8);		/* missing */
	names[1] = "";
	ut_refuse(-EINVAL, "s1", 2, names, U8);		/* no member name */
	names[1] = "m0";
	ut_refuse(-EINVAL, "s1", 2, names, U8);		/* duplicate */
	snprintf(fms[0]->alias, sizeof(fms[0]->alias), "m0alias");
	names[1] = "m0alias";
	ut_refuse(-EINVAL, "s1", 2, names, U8);		/* duplicate by alias */
	fms[0]->alias[0] = '\0';

	bad = fms[2];
	names[1] = "m2";
	bad->claim_type = SPDK_BDEV_CLAIM_READ_MANY_WRITE_SHARED;	/* claimed elsewhere (a gate) */
	CU_ASSERT(ut_create_names("s1", 2, names, U8, &rc) == NULL);
	CU_ASSERT(rc == -EPERM);
	bad->claim_type = SPDK_BDEV_CLAIM_NONE;
	CU_ASSERT(ut_nothing_open() && dnv_stripe_find("s1", DNV_STRIPE_KIND_STRIPE) == NULL);
	/* Open for writing elsewhere (a test's cached write handle): the claim
	 * fails, -EPERM. */
	set_thread(0);
	SPDK_CU_ASSERT_FATAL(spdk_bdev_open_ext("m2", true, ut_event_cb, NULL, &hold) == 0);
	CU_ASSERT(ut_create_names("s1", 2, names, U8, &rc) == NULL && rc == -EPERM);
	CU_ASSERT(bad->opens == 1 && bad->nclaims == 0 && fms[0]->opens == 0);
	spdk_bdev_close(hold);
	CU_ASSERT(ut_nothing_open());

	bad->bdev.blocklen = 512;				/* block size */
	bad->bdev.blockcnt = 512;
	ut_refuse(-EINVAL, "s1", 2, names, U8);
	names[0] = "m2";					/* unit not a multiple of 8 KiB blocks */
	names[1] = "m0";
	bad->bdev.blocklen = 2 * UT_BS;
	bad->bdev.blockcnt = 32;
	ut_refuse(-EINVAL, "s1", 2, names, UT_BS);
	names[0] = "m0";
	names[1] = "m2";
	bad->bdev.blocklen = UT_BS;
	bad->bdev.blockcnt = 72;				/* sizes differ */
	ut_refuse(-EINVAL, "s1", 2, names, U8);
	bad->bdev.blockcnt = 0;					/* size 0 */
	ut_refuse(-EINVAL, "s1", 2, names, U8);
	names[0] = "m2";
	names[1] = "m0";
	ut_refuse(-EINVAL, "s1", 2, names, U8);
	bad->bdev.blockcnt = 60;				/* not whole units */
	ut_refuse(-EINVAL, "s1", 2, names, U8);
	bad->bdev.blockcnt = 4;					/* below one unit */
	ut_refuse(-EINVAL, "s1", 2, names, U8);
	names[0] = "m0";
	names[1] = "m2";
	bad->bdev.blockcnt = 64;
	bad->bdev.md_len = 8;					/* metadata */
	ut_refuse(-EINVAL, "s1", 2, names, U8);
	bad->bdev.md_len = 0;
	bad->bdev.dif_type = SPDK_DIF_TYPE1;			/* DIF */
	ut_refuse(-EINVAL, "s1", 2, names, U8);
	bad->bdev.dif_type = SPDK_DIF_DISABLE;
	bad->bdev.write_cache = 1;				/* volatile write cache */
	ut_refuse(-EINVAL, "s1", 2, names, U8);
	bad->bdev.write_cache = 0;
	bad->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES);
	ut_refuse(-ENOTSUP, "s1", 2, names, U8);		/* Write Zeroes not native */
	bad->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES;
	bad->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_UNMAP);
	ut_refuse(-ENOTSUP, "s1", 2, names, U8);		/* Unmap not native */
	bad->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_UNMAP;
	bad->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_WRITE);
	ut_refuse(-ENOTSUP, "s1", 2, names, U8);		/* write not native */
	bad->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_WRITE;

	/* Registration refused: everything closed. */
	g_register_rc = -ENOMEM;
	ut_refuse(-ENOMEM, "s1", 2, names, U8);
	/* Registered, then unregistered by the layer: its destruct tears the
	 * stripe down. */
	g_register_then_unregister = true;
	CU_ASSERT(ut_create_names("s1", 2, names, U8, &rc) == NULL && rc == -ENOMEM);
	s = dnv_stripe_find("s1", DNV_STRIPE_KIND_STRIPE);
	SPDK_CU_ASSERT_FATAL(s != NULL);
	CU_ASSERT(s->deleting);
	g_register_rc = 0;
	g_register_then_unregister = false;
	ut_layer_destruct(s);
	poll_threads();
	CU_ASSERT(dnv_stripe_find("s1", DNV_STRIPE_KIND_STRIPE) == NULL);
	CU_ASSERT(ut_nothing_open());
	ut_teardown();

	/* The largest N: 32 members at a unit of 128 KiB (4 MiB a row). */
	ut_setup();
	for (i = 0; i < DNV_STRIPE_MAX_MEMBERS; i++) {
		snprintf(name, sizeof(name), "n%u", i);
		fms[i] = fm_new(name, 64);
	}
	s = ut_create("s32", DNV_STRIPE_MAX_MEMBERS, fms, 128 * 1024);
	CU_ASSERT(s->bdev.blockcnt == 64 * DNV_STRIPE_MAX_MEMBERS && s->bdev.optimal_io_boundary == 32);
	ut_delete(s);
	for (i = 0; i < DNV_STRIPE_MAX_MEMBERS; i++) {
		names[i] = fms[i]->name;
	}
	ut_refuse(-EINVAL, "s32", DNV_STRIPE_MAX_MEMBERS, names, 256 * 1024);	/* 8 MiB a row */
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 13. remove                                                          */
/* ------------------------------------------------------------------ */

static void
test_remove(void)
{
	struct fake_member *fms[3];
	struct spdk_bdev_io *p1, *p2, *b;
	struct fake_io *f;
	char op[64];

	/* Three members of 32 blocks, unit 8: member 1 holds units 1, 4, 7, ... */
	ut_new_s0(fms, 3, 32);

	/* Pieces in flight to member 1 on threads 1 and 2. */
	p1 = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);
	p2 = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 12, 1);
	CU_ASSERT(fio_count(fms[1], -1) == 2);

	fm_remove(fms[1]);
	poll_threads();
	CU_ASSERT(dnv_stripe_mstate(&g_ss->members[1]) == DNV_STRIPE_REMOVED);
	CU_ASSERT(dnv_stripe_operation_str(g_ss, op, sizeof(op)) && strcmp(op, "detach 1") == 0);
	/* The visit waits on thread 1; the member stays open. */
	CU_ASSERT(sch(1)->m[1].detaching);
	CU_ASSERT(fms[1]->opens == 1);

	/* New IO to the member's units fails; the others work. */
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 32, 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[1].refused) == 1);
	host_free(b);
	b = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 17, 1);
	f = fio_find(fms[2], FOP_WRITE);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 1);
	fio_ok(f);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(b);

	/* The last piece on thread 1 ends: thread 1 puts member 1's channel,
	 * the visit moves to thread 2, which still has one. */
	fio_ok(fio_find(fms[1], FOP_WRITE));
	CU_ASSERT(host_of(p1)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	poll_threads();
	CU_ASSERT(sch(1)->m[1].ch == NULL);
	CU_ASSERT(sch(2)->m[1].detaching);
	CU_ASSERT(fms[1]->opens == 1);

	/* A piece in flight ends with the member's own status. */
	fio_complete(fio_find(fms[1], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_MEDIA_ERROR,
		     SPDK_NVME_SC_UNRECOVERED_READ_ERROR);
	CU_ASSERT(host_of(p2)->status == SPDK_BDEV_IO_STATUS_NVME_ERROR);
	poll_threads();
	/* Closed on thread 0 after the last piece (the close fake checks no
	 * channel holds it); never unregistered. */
	CU_ASSERT(fms[1]->opens == 0 && fms[1]->nclaims == 0 && fms[1]->close_thread == 0);
	CU_ASSERT(fms[1]->nch == 0);
	CU_ASSERT(dnv_stripe_mstate(&g_ss->members[1]) == DNV_STRIPE_CLOSED);
	CU_ASSERT(g_ss->members[1].desc == NULL && strcmp(g_ss->members[1].name, "m1") == 0);
	CU_ASSERT(g_unregister_calls == 0);
	CU_ASSERT(!g_ss->deleting);
	CU_ASSERT(g_ss->bdev.blockcnt == 96);
	CU_ASSERT(!dnv_stripe_operation_str(g_ss, op, sizeof(op)));
	host_free(p1);
	host_free(p2);

	/* A channel created later skips the slot. */
	ut_get_ch(3);
	CU_ASSERT(sch(3)->m[1].ch == NULL && sch(3)->m[0].ch != NULL && sch(3)->m[2].ch != NULL);
	b = ut_io(3, SPDK_BDEV_IO_TYPE_UNMAP, 8, 8);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(g_nfios == 0);
	host_free(b);
	b = ut_io(3, SPDK_BDEV_IO_TYPE_READ, 0, 8);
	fio_ok(fio_find(fms[0], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(b);

	/* Every member removed: the stripe stays and fails every IO until it
	 * is deleted. */
	fm_remove(fms[0]);
	fm_remove(fms[2]);
	poll_threads();
	CU_ASSERT(fms[0]->opens == 0 && fms[2]->opens == 0);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	host_free(b);
	b = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 0, 96);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	host_free(b);
	set_thread(0);
	CU_ASSERT(dnv_stripe_find("s0", DNV_STRIPE_KIND_STRIPE) == g_ss && !g_ss->deleting);
	CU_ASSERT(obdev_by_bdev(&g_ss->bdev) != NULL && g_unregister_calls == 0);
	ut_delete(g_ss);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 14. remove races                                                    */
/* ------------------------------------------------------------------ */

static void
test_remove_races(void)
{
	struct fake_member *fms[4];
	struct spdk_bdev_io *b, *p1, *p3;
	struct spdk_bdev_desc *opener;
	struct ut_result r = {};
	struct dnv_stripe *s;
	int events = 0;
	char op[64];

	/* A piece waiting for memory holds the detach; its retry fails it. */
	ut_new_s0(fms, 3, 32);
	fms[1]->enomem = 1;
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);
	CU_ASSERT(g_nwaits == 1);
	fm_remove(fms[1]);
	poll_threads();
	CU_ASSERT(sch(1)->m[1].detaching && sch(1)->m[1].inflight == 1);
	CU_ASSERT(fms[1]->opens == 1);
	wait_fire();
	CU_ASSERT(host_of(b)->ncompl == 1 && host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_stripe_stat_get(&g_ss->members[1].refused) == 1);
	poll_threads();
	CU_ASSERT(fms[1]->opens == 0);
	CU_ASSERT(dnv_stripe_mstate(&g_ss->members[1]) == DNV_STRIPE_CLOSED);
	host_free(b);
	ut_delete(g_ss);
	ut_teardown();

	/* Two members removed at once: the detaches run in arrival order, the
	 * second only once the first has closed its member. */
	ut_new_s0(fms, 4, 32);
	p1 = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);		/* member 1 */
	p3 = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 24, 1);		/* member 3 */
	fm_remove(fms[1]);
	fm_remove(fms[3]);
	poll_threads();
	CU_ASSERT(dnv_stripe_mstate(&g_ss->members[1]) == DNV_STRIPE_REMOVED);
	CU_ASSERT(dnv_stripe_mstate(&g_ss->members[3]) == DNV_STRIPE_REMOVED);
	CU_ASSERT(dnv_stripe_operation_str(g_ss, op, sizeof(op)) && strcmp(op, "detach 1") == 0);
	CU_ASSERT(TAILQ_FIRST(&g_ss->ops) == &g_ss->members[3].detach_op);
	fio_ok(fio_find(fms[3], -1));
	poll_threads();
	CU_ASSERT(fms[3]->opens == 1 && fms[1]->opens == 1);
	fio_ok(fio_find(fms[1], -1));
	poll_threads();
	CU_ASSERT(fms[1]->opens == 0 && fms[3]->opens == 0);
	CU_ASSERT(fms[1]->close_seq < fms[3]->close_seq);
	CU_ASSERT(dnv_stripe_mstate(&g_ss->members[3]) == DNV_STRIPE_CLOSED);
	CU_ASSERT(!dnv_stripe_operation_str(g_ss, op, sizeof(op)));
	host_free(p1);
	host_free(p3);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	fio_ok(fio_find(fms[2], -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(b);
	ut_delete(g_ss);
	ut_teardown();

	/* A REMOVE while a delete waits for the stripe's openers to close
	 * (unregistered, destruct not called yet): the detach runs and the
	 * member is closed at once, so that the member's own unregister does
	 * not wait for those openers (DESIGN 7, step 2). */
	ut_new_s0(fms, 3, 32);
	set_thread(0);
	SPDK_CU_ASSERT_FATAL(spdk_bdev_open_ext("s0", false, ut_event_cb, &events, &opener) == 0);
	p1 = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);
	set_thread(0);
	dnv_stripe_delete("s0", DNV_STRIPE_KIND_STRIPE, ut_done, &r);
	CU_ASSERT(g_unregister_calls == 1 && g_ss->deleting && !g_ss->destructing);
	poll_threads();
	CU_ASSERT(events == 1 && r.done == 0);
	fm_remove(fms[1]);
	poll_threads();
	CU_ASSERT(dnv_stripe_mstate(&g_ss->members[1]) == DNV_STRIPE_REMOVED);
	CU_ASSERT(dnv_stripe_operation_str(g_ss, op, sizeof(op)) && strcmp(op, "detach 1") == 0);
	CU_ASSERT(sch(1)->m[1].detaching && fms[1]->opens == 1);
	fio_ok(fio_find(fms[1], -1));
	host_free(p1);
	poll_threads();
	CU_ASSERT(fms[1]->opens == 0 && fms[1]->nclaims == 0 && fms[1]->close_thread == 0);
	CU_ASSERT(dnv_stripe_mstate(&g_ss->members[1]) == DNV_STRIPE_CLOSED);
	CU_ASSERT(dnv_stripe_operation_str(g_ss, op, sizeof(op)) && strcmp(op, "delete") == 0);
	CU_ASSERT(fms[0]->opens == 1 && r.done == 0 && g_destruct_done == 0);
	/* The opener lets go; then the layer calls destruct. */
	set_thread(0);
	spdk_bdev_close(opener);
	s = g_ss;
	ut_layer_destruct(s);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0 && fms[0]->opens == 0);
	CU_ASSERT(fms[1]->close_seq < g_destruct_done_seq);
	CU_ASSERT(g_unregister_calls == 1 && g_destruct_done == 1);
	g_ss = NULL;
	ut_teardown();

	/* A REMOVE after destruct started queues nothing: destruct closes the
	 * member once every channel is gone. */
	ut_new_s0(fms, 3, 32);
	s = g_ss;
	set_thread(0);
	CU_ASSERT(s->bdev.fn_table->destruct(s) == 1);
	CU_ASSERT(s->destructing && s->io_device_gone);
	fm_remove(fms[0]);
	poll_threads();
	CU_ASSERT(dnv_stripe_mstate(&s->members[0]) == DNV_STRIPE_REMOVED);
	CU_ASSERT(TAILQ_EMPTY(&s->ops) && s->running == NULL);
	CU_ASSERT(fms[0]->opens == 1 && g_destruct_done == 0);
	ut_put_all_ch();
	poll_threads();
	CU_ASSERT(fms[0]->opens == 0 && g_destruct_done == 1);
	CU_ASSERT(fms[0]->close_seq < g_destruct_done_seq);
	g_ss = NULL;
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 15. delete                                                          */
/* ------------------------------------------------------------------ */

static void
test_delete(void)
{
	struct fake_member *fms[3];
	struct ut_result rd = {}, rd2 = {}, rd3 = {};
	struct spdk_bdev_desc *opener;
	struct spdk_bdev_io *p;
	struct dnv_stripe *s;
	int events = 0;
	char op[64];

	/* Refused while claimed (a gate on it); nothing changes. */
	ut_new_s0(fms, 3, 32);
	obdev_by_bdev(&g_ss->bdev)->claimed = true;
	set_thread(0);
	dnv_stripe_delete("s0", DNV_STRIPE_KIND_STRIPE, ut_done, &rd);
	CU_ASSERT(rd.done == 1 && rd.rc == -EBUSY && strstr(rd.msg, "claimed") != NULL);
	CU_ASSERT(!g_ss->deleting && g_unregister_calls == 0);
	CU_ASSERT(fms[0]->opens == 1 && fms[1]->opens == 1 && fms[2]->opens == 1);
	CU_ASSERT(obdev_by_bdev(&g_ss->bdev)->opens == 0);
	CU_ASSERT(!dnv_stripe_operation_str(g_ss, op, sizeof(op)));
	obdev_by_bdev(&g_ss->bdev)->claimed = false;
	/* A stripe is not deleted as a view, and an unknown name is -ENODEV. */
	memset(&rd, 0, sizeof(rd));
	dnv_stripe_delete("s0", DNV_STRIPE_KIND_VIEW, ut_done, &rd);
	CU_ASSERT(rd.done == 1 && rd.rc == -ENODEV);
	memset(&rd, 0, sizeof(rd));
	dnv_stripe_delete("nosuch", DNV_STRIPE_KIND_STRIPE, ut_done, &rd);
	CU_ASSERT(rd.done == 1 && rd.rc == -ENODEV);

	/* Unclaimed: unregistered at once; an unclaimed opener (a transfer
	 * gate's read-only attach) gets REMOVE; answered after destruct, every
	 * member channel put before any close, closes on thread 0. A second
	 * delete meanwhile is answered with the first. */
	set_thread(2);
	SPDK_CU_ASSERT_FATAL(spdk_bdev_open_ext("s0", false, ut_event_cb, &events, &opener) == 0);
	memset(&rd, 0, sizeof(rd));
	set_thread(0);
	dnv_stripe_delete("s0", DNV_STRIPE_KIND_STRIPE, ut_done, &rd);
	CU_ASSERT(g_unregister_calls == 1 && g_ss->deleting && rd.done == 0);
	CU_ASSERT(strcmp(dnv_stripe_state_str(g_ss), "deleting") == 0);
	CU_ASSERT(dnv_stripe_operation_str(g_ss, op, sizeof(op)) && strcmp(op, "delete") == 0);
	dnv_stripe_delete("s0", DNV_STRIPE_KIND_STRIPE, ut_done, &rd2);
	CU_ASSERT(rd2.done == 0 && g_unregister_calls == 1);
	poll_threads();
	CU_ASSERT(events == 1);
	/* IO goes on until the openers close. */
	p = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_ok(fio_find(fms[0], -1));
	CU_ASSERT(host_of(p)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(p);
	set_thread(2);
	spdk_bdev_close(opener);
	s = g_ss;
	ut_layer_destruct(s);
	poll_threads();
	CU_ASSERT(rd.done == 1 && rd.rc == 0);
	CU_ASSERT(rd2.done == 1 && rd2.rc == 0);
	CU_ASSERT(g_destruct_done == 1);
	CU_ASSERT(fms[0]->opens == 0 && fms[1]->opens == 0 && fms[2]->opens == 0);
	CU_ASSERT(fms[0]->close_thread == 0 && fms[2]->close_thread == 0);
	CU_ASSERT(fms[0]->nch == 0 && fms[2]->nch == 0);
	CU_ASSERT(fms[2]->close_seq < g_destruct_done_seq);
	CU_ASSERT(dnv_stripe_find("s0", DNV_STRIPE_KIND_STRIPE) == NULL);
	g_ss = NULL;
	memset(&rd, 0, sizeof(rd));
	set_thread(0);
	dnv_stripe_delete("s0", DNV_STRIPE_KIND_STRIPE, ut_done, &rd);
	CU_ASSERT(rd.done == 1 && rd.rc == -ENODEV);
	ut_teardown();

	/* A delete queued behind a detach. */
	ut_new_s0(fms, 3, 32);
	memset(&rd, 0, sizeof(rd));
	p = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);
	fm_remove(fms[1]);
	poll_threads();
	set_thread(0);
	dnv_stripe_delete("s0", DNV_STRIPE_KIND_STRIPE, ut_done, &rd);
	CU_ASSERT(g_unregister_calls == 0 && rd.done == 0);
	CU_ASSERT(dnv_stripe_operation_str(g_ss, op, sizeof(op)) && strcmp(op, "detach 1") == 0);
	fio_ok(fio_find(fms[1], -1));
	host_free(p);
	poll_threads();
	CU_ASSERT(fms[1]->opens == 0);
	CU_ASSERT(g_unregister_calls == 1);
	ut_layer_destruct(g_ss);
	poll_threads();
	CU_ASSERT(rd.done == 1 && rd.rc == 0 && fms[1]->close_seq < rd.seq);
	g_ss = NULL;
	ut_teardown();

	/* The layer unregisters the stripe already (at shutdown, with an
	 * unclaimed opener still open) when a delete arrives: the probe open
	 * fails with -ENODEV; the delete unregisters nothing itself and is
	 * answered after destruct. */
	ut_new_s0(fms, 3, 32);
	memset(&rd, 0, sizeof(rd));
	obdev_by_bdev(&g_ss->bdev)->unregistering = true;
	set_thread(0);
	dnv_stripe_delete("s0", DNV_STRIPE_KIND_STRIPE, ut_done, &rd);
	CU_ASSERT(rd.done == 0 && g_ss->deleting && !g_ss->destructing);
	poll_threads();
	CU_ASSERT(rd.done == 0 && g_destruct_done == 0);
	ut_layer_destruct(g_ss);
	poll_threads();
	CU_ASSERT(rd.done == 1 && rd.rc == 0);
	CU_ASSERT(g_unregister_calls == 0 && g_destruct_done == 1);
	g_ss = NULL;
	ut_teardown();

	/* Destruct called by the layer itself (shutdown) during a detach,
	 * with channels still alive and a piece in flight: the io_device
	 * unregister only after the detach ended; nothing is closed before that
	 * piece ends; the other members only once every channel is gone; a
	 * REMOVE meanwhile queues nothing (DESIGN 8). */
	ut_new_s0(fms, 3, 32);
	p = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);
	fm_remove(fms[1]);
	poll_threads();
	CU_ASSERT(sch(1)->m[1].detaching && sch(2)->m[1].ch != NULL);
	s = g_ss;
	set_thread(0);
	CU_ASSERT(s->bdev.fn_table->destruct(s) == 1);
	CU_ASSERT(s->deleting && s->destructing && !s->io_device_gone);
	fm_remove(fms[0]);
	poll_threads();
	CU_ASSERT(dnv_stripe_mstate(&s->members[0]) == DNV_STRIPE_REMOVED);
	CU_ASSERT(TAILQ_EMPTY(&s->ops));
	CU_ASSERT(fms[0]->opens == 1 && fms[1]->opens == 1);
	CU_ASSERT(!s->io_device_gone && g_destruct_done == 0);
	fio_ok(fio_find(fms[1], -1));
	CU_ASSERT(host_of(p)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	host_free(p);
	poll_threads();
	CU_ASSERT(fms[1]->opens == 0 && fms[0]->opens == 1);
	CU_ASSERT(s->io_device_gone && g_destruct_done == 0);
	ut_put_all_ch();
	CU_ASSERT(fms[0]->opens == 1 && g_destruct_done == 0);
	poll_threads();
	CU_ASSERT(fms[0]->opens == 0 && fms[2]->opens == 0 && g_destruct_done == 1);
	CU_ASSERT(fms[1]->close_seq < fms[0]->close_seq);
	CU_ASSERT(fms[0]->close_seq < g_destruct_done_seq);
	CU_ASSERT(fms[0]->nch == 0 && fms[1]->nch == 0);
	g_ss = NULL;
	ut_teardown();

	/* Destruct with operations queued (two deletes behind a detach): they
	 * end at once, the deletes answered after destruct. */
	ut_new_s0(fms, 3, 32);
	memset(&rd, 0, sizeof(rd));
	memset(&rd2, 0, sizeof(rd2));
	memset(&rd3, 0, sizeof(rd3));
	p = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	fm_remove(fms[2]);
	poll_threads();
	set_thread(0);
	dnv_stripe_delete("s0", DNV_STRIPE_KIND_STRIPE, ut_done, &rd);
	dnv_stripe_delete("s0", DNV_STRIPE_KIND_STRIPE, ut_done, &rd2);
	s = g_ss;
	CU_ASSERT(s->bdev.fn_table->destruct(s) == 1);
	poll_threads();
	CU_ASSERT(rd.done == 0 && rd2.done == 0 && !s->io_device_gone);
	fio_ok(fio_find(fms[2], -1));
	host_free(p);
	ut_put_all_ch();
	poll_threads();
	CU_ASSERT(rd.done == 1 && rd.rc == 0 && rd2.done == 1 && rd2.rc == 0);
	CU_ASSERT(g_unregister_calls == 0 && g_destruct_done == 1);
	g_ss = NULL;
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 16. status, and the RPCs                                            */
/* ------------------------------------------------------------------ */

static void
test_status(void)
{
	static const char *const methods[] = {
		"dnv_stripe_create", "dnv_stripe_delete", "dnv_stripe_get",
		"dnv_stripe_view_create", "dnv_stripe_view_delete", "dnv_stripe_view_get",
	};
	struct fake_member *fms[3], *src, *big[2];
	struct spdk_jsonrpc_request *r;
	struct spdk_json_write_ctx *w;
	struct spdk_bdev_io *b, *p;
	struct dnv_stripe *v;
	char text[4096];
	size_t len;
	uint32_t i;
	int k;

	ut_new_s0(fms, 3, 32);

	/* After create. */
	r = ut_rpc("dnv_stripe_get", "{\"name\": \"s0\"}");
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r));
	CU_ASSERT(r->out[0] == '[');
	CU_ASSERT(has(r, "[{\"name\":\"s0\",\"uuid\":\""));
	CU_ASSERT(has(r, "\"state\":\"online\",\"block_size\":4096,\"size\":393216,\"unit\":32768,"
		      "\"operation\":null,\"members\":["));
	CU_ASSERT(has(r, "{\"index\":0,\"bdev\":\"m0\",\"state\":\"present\",\"size\":131072,"
		      "\"errors\":0,\"refused\":0,\"unmaps\":0,\"write_zeroes\":0,\"last_error\":null}"));
	CU_ASSERT(has(r, "{\"index\":2,\"bdev\":\"m2\",\"state\":\"present\",\"size\":131072,"));
	CU_ASSERT(!has(r, "\"count\"") && !has(r, "\"source\""));
	free(r);

	/* Member errors, Unmap and Write Zeroes pieces. */
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 8, 1);
	fio_complete(fio_find(fms[1], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC,
		     SPDK_NVME_SC_CAPACITY_EXCEEDED);
	host_free(b);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 16, 1);
	fio_complete(fio_find(fms[2], -1), SPDK_BDEV_IO_STATUS_AIO_ERROR, -EIO, 0);
	host_free(b);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_UNMAP, 0, 16);
	fio_ok(fio_find(fms[0], -1));
	fio_ok(fio_find(fms[1], -1));
	host_free(b);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 0, 8);
	fio_ok(fio_find(fms[0], -1));
	host_free(b);
	r = ut_rpc("dnv_stripe_get", NULL);
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r));
	CU_ASSERT(has(r, "\"bdev\":\"m0\",\"state\":\"present\",\"size\":131072,\"errors\":0,"
		      "\"refused\":0,\"unmaps\":1,\"write_zeroes\":1,\"last_error\":null}"));
	CU_ASSERT(has(r, "\"bdev\":\"m1\",\"state\":\"present\",\"size\":131072,\"errors\":1,"
		      "\"refused\":0,\"unmaps\":1,\"write_zeroes\":0,"
		      "\"last_error\":{\"status\":\"nvme_error\",\"nvme_sct\":0,\"nvme_sc\":129}}"));
	CU_ASSERT(has(r, "\"last_error\":{\"status\":\"aio_error\",\"aio_result\":-5}}"));
	free(r);

	/* After a REMOVE: removed while a piece is in flight, then closed; the
	 * running detach shows. */
	p = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fm_remove(fms[0]);
	poll_threads();
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	host_free(b);
	r = ut_rpc("dnv_stripe_get", "{\"name\": \"s0\"}");
	CU_ASSERT(has(r, "\"operation\":\"detach 0\""));
	CU_ASSERT(has(r, "{\"index\":0,\"bdev\":\"m0\",\"state\":\"removed\",\"size\":131072,"
		      "\"errors\":0,\"refused\":1,"));
	free(r);
	fio_ok(fio_find(fms[0], -1));
	host_free(p);
	poll_threads();
	r = ut_rpc("dnv_stripe_get", "{\"name\": \"s0\"}");
	CU_ASSERT(has(r, "{\"index\":0,\"bdev\":\"m0\",\"state\":\"closed\","));
	CU_ASSERT(has(r, "\"operation\":null"));
	CU_ASSERT(has(r, "\"state\":\"online\""));
	free(r);

	/* bdev_get_bdevs shows the same object under driver_specific. */
	r = calloc(1, sizeof(*r));
	SPDK_CU_ASSERT_FATAL(r != NULL);
	w = spdk_jsonrpc_begin_result(r);
	spdk_json_write_object_begin(w);
	CU_ASSERT(g_ss->bdev.fn_table->dump_info_json(g_ss, w) == 0);
	spdk_json_write_object_end(w);
	spdk_jsonrpc_end_result(r, w);
	CU_ASSERT(ut_json_ok(r));
	CU_ASSERT(has(r, "{\"dnv_stripe\":{\"name\":\"s0\","));
	CU_ASSERT(has(r, "\"state\":\"closed\""));
	free(r);
	/* Nothing in the saved configuration. */
	r = calloc(1, sizeof(*r));
	SPDK_CU_ASSERT_FATAL(r != NULL);
	w = spdk_jsonrpc_begin_result(r);
	g_ss->bdev.fn_table->write_config_json(&g_ss->bdev, w);
	spdk_jsonrpc_end_result(r, w);
	CU_ASSERT(r->len == 0);
	free(r);

	/* A view: its own status, call and driver_specific name. */
	src = fm_new("src", 3 * 4 * 8);
	r = ut_rpc("dnv_stripe_view_create", "{\"name\": \"v2\", \"source\": \"src\", \"count\": 4, "
		   "\"index\": 2, \"unit\": 32768, \"uuid\": \"7f3c2a1e-5b4d-4c3e-9a2b-000000000002\"}");
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r));
	CU_ASSERT(has(r, "{\"name\":\"v2\",\"uuid\":\"7f3c2a1e-5b4d-4c3e-9a2b-000000000002\","
		      "\"state\":\"online\",\"block_size\":4096,\"size\":98304,\"count\":4,\"index\":2,"
		      "\"unit\":32768,\"operation\":null,\"source\":{\"bdev\":\"src\",\"state\":\"present\","
		      "\"size\":393216,\"errors\":0,\"refused\":0,\"last_error\":null}}"));
	free(r);
	v = dnv_stripe_find("v2", DNV_STRIPE_KIND_VIEW);
	SPDK_CU_ASSERT_FATAL(v != NULL);
	/* Each call lists its own kind. */
	r = ut_rpc("dnv_stripe_view_get", NULL);
	CU_ASSERT(r->code == 0 && has(r, "\"name\":\"v2\"") && !has(r, "\"name\":\"s0\""));
	free(r);
	r = ut_rpc("dnv_stripe_get", NULL);
	CU_ASSERT(r->code == 0 && has(r, "\"name\":\"s0\"") && !has(r, "\"name\":\"v2\""));
	free(r);
	r = ut_rpc("dnv_stripe_get", "{\"name\": \"v2\"}");
	CU_ASSERT(r->answered && r->code == -ENODEV);
	free(r);
	r = ut_rpc("dnv_stripe_view_get", "{\"name\": \"s0\"}");
	CU_ASSERT(r->answered && r->code == -ENODEV);
	free(r);
	r = calloc(1, sizeof(*r));
	SPDK_CU_ASSERT_FATAL(r != NULL);
	w = spdk_jsonrpc_begin_result(r);
	spdk_json_write_object_begin(w);
	CU_ASSERT(v->bdev.fn_table->dump_info_json(v, w) == 0);
	spdk_json_write_object_end(w);
	spdk_jsonrpc_end_result(r, w);
	CU_ASSERT(ut_json_ok(r));
	CU_ASSERT(has(r, "{\"dnv_stripe_view\":{\"name\":\"v2\","));
	free(r);
	/* A source error, then its removal. */
	p = host_io(&v->bdev, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	{
		struct spdk_io_channel *vch = ut_ch_of(v, 3);

		host_submit(3, vch, p);
		fio_complete(fio_find(src, -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_PATH,
			     SPDK_NVME_SC_ASYMMETRIC_ACCESS_INACCESSIBLE);
		host_free(p);
		set_thread(3);
		spdk_put_io_channel(vch);
	}
	fm_remove(src);
	poll_threads();
	r = ut_rpc("dnv_stripe_view_get", "{\"name\": \"v2\"}");
	CU_ASSERT(has(r, "\"source\":{\"bdev\":\"src\",\"state\":\"closed\",\"size\":393216,"
		      "\"errors\":1,\"refused\":0,\"last_error\":{\"status\":\"nvme_error\","
		      "\"nvme_sct\":3,\"nvme_sc\":2}}"));
	free(r);
	r = ut_rpc("dnv_stripe_view_delete", "{\"name\": \"v2\"}");
	CU_ASSERT(!r->answered);
	ut_layer_destruct(v);
	poll_threads();
	CU_ASSERT(r->answered && r->is_bool && r->bool_val);
	free(r);

	/* Delete through the RPC: true once destructed; then gone. */
	r = ut_rpc("dnv_stripe_delete", "{\"name\": \"s0\"}");
	CU_ASSERT(!r->answered);
	ut_layer_destruct(g_ss);
	poll_threads();
	CU_ASSERT(r->answered && r->is_bool && r->bool_val);
	free(r);
	g_ss = NULL;
	r = ut_rpc("dnv_stripe_get", "{\"name\": \"s0\"}");
	CU_ASSERT(r->answered && r->code == -ENODEV);
	free(r);
	r = ut_rpc("dnv_stripe_get", NULL);
	CU_ASSERT(r->answered && r->code == 0 && strcmp(r->out, "[]") == 0);
	free(r);
	r = ut_rpc("dnv_stripe_view_get", NULL);
	CU_ASSERT(r->answered && r->code == 0 && strcmp(r->out, "[]") == 0);
	free(r);
	ut_teardown();

	/* The six RPCs: runtime calls (check-app counts the same). */
	CU_ASSERT(g_nrpcs == 6);
	for (i = 0; i < SPDK_COUNTOF(methods); i++) {
		for (k = 0; k < g_nrpcs; k++) {
			if (strcmp(g_rpc_names[k], methods[i]) == 0) {
				break;
			}
		}
		CU_ASSERT(k < g_nrpcs);
		if (k < g_nrpcs) {
			CU_ASSERT(g_rpc_masks[k] == SPDK_RPC_RUNTIME);
		}
	}

	ut_setup();
	big[0] = fm_new("b0", 512);
	big[1] = fm_new("b1", 512);
	/* The unit defaults to 1 MiB; the UUID given. */
	r = ut_rpc("dnv_stripe_create", "{\"name\": \"s1\", \"members\": [\"b0\", \"b1\"], "
		   "\"uuid\": \"7f3c2a1e-5b4d-4c3e-9a2b-1c0d9e8f7a6b\"}");
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r));
	CU_ASSERT(r->out[0] == '{');
	CU_ASSERT(has(r, "\"uuid\":\"7f3c2a1e-5b4d-4c3e-9a2b-1c0d9e8f7a6b\""));
	CU_ASSERT(has(r, "\"size\":4194304,\"unit\":1048576,"));
	free(r);
	g_ss = dnv_stripe_find("s1", DNV_STRIPE_KIND_STRIPE);
	SPDK_CU_ASSERT_FATAL(g_ss != NULL);
	CU_ASSERT(big[0]->nclaims == 1 && big[1]->nclaims == 1);

	/* Parameters that do not decode. */
	r = ut_rpc("dnv_stripe_create", "{\"name\": \"s2\", \"members\": \"b0\"}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_stripe_create", "{\"name\": \"s2\"}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_stripe_create", "{\"name\": \"s2\", \"members\": [\"x\", \"y\"], "
		   "\"uuid\": \"not-a-uuid\"}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_stripe_create", "{\"name\": \"s2\", \"members\": [\"x\", \"y\"], \"unit\": -1}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_stripe_create", NULL);
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_stripe_view_create", "{\"name\": \"v0\", \"source\": \"b0\", \"index\": 0}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_stripe_view_create", "{\"name\": \"v0\", \"source\": \"b0\", \"count\": 2, "
		   "\"index\": 0, \"uuid\": \"x\"}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_stripe_view_create", NULL);
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_stripe_delete", "{}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_stripe_view_delete", NULL);
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_stripe_get", "{\"name\": 5}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_stripe_view_get", "{\"nome\": \"v0\"}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);

	/* The module's errors, as negative errno codes with a message. */
	r = ut_rpc("dnv_stripe_create", "{\"name\": \"s2\", \"members\": [\"b0\", \"nope\"]}");
	CU_ASSERT(r->answered && r->code == -ENODEV && strstr(r->msg, "nope") != NULL);
	free(r);
	r = ut_rpc("dnv_stripe_create", "{\"name\": \"s2\", \"members\": [\"b0\"]}");
	CU_ASSERT(r->answered && r->code == -EINVAL);
	free(r);
	r = ut_rpc("dnv_stripe_create", "{\"name\": \"s2\", \"members\": [\"b0\", \"b1\", \"b0\", "
		   "\"b1\", \"b0\"]}");
	CU_ASSERT(r->answered && r->code == -EINVAL && strstr(r->msg, "4194304") != NULL);
	free(r);
	len = (size_t)snprintf(text, sizeof(text), "{\"name\": \"s2\", \"unit\": 4096, \"members\": [");
	for (i = 0; i <= DNV_STRIPE_MAX_MEMBERS; i++) {
		len += (size_t)snprintf(text + len, sizeof(text) - len, "%s\"b0\"", i == 0 ? "" : ", ");
	}
	snprintf(text + len, sizeof(text) - len, "]}");
	r = ut_rpc("dnv_stripe_create", text);
	CU_ASSERT(r->answered && r->code == -E2BIG);
	free(r);
	r = ut_rpc("dnv_stripe_view_create", "{\"name\": \"v0\", \"source\": \"b0\", \"count\": 2, "
		   "\"index\": 0}");
	CU_ASSERT(r->answered && r->code == -EINVAL && strstr(r->msg, "UUID") != NULL);
	free(r);
	r = ut_rpc("dnv_stripe_view_delete", "{\"name\": \"s1\"}");
	CU_ASSERT(r->answered && r->code == -ENODEV);
	free(r);
	obdev_by_bdev(&g_ss->bdev)->claimed = true;
	r = ut_rpc("dnv_stripe_delete", "{\"name\": \"s1\"}");
	CU_ASSERT(r->answered && r->code == -EBUSY && strstr(r->msg, "claimed") != NULL);
	free(r);
	obdev_by_bdev(&g_ss->bdev)->claimed = false;
	CU_ASSERT(ut_nothing_open() == false);
	ut_delete(g_ss);
	CU_ASSERT(ut_nothing_open());
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 17. views                                                           */
/* ------------------------------------------------------------------ */

static void
ut_view_refuse(int want, const char *name, const char *source, uint32_t count, uint32_t index,
	       uint64_t unit, uint32_t uuid_k)
{
	int rc, before = ut_nobdevs(), views = ut_count(DNV_STRIPE_KIND_VIEW), holds = ut_holds();

	CU_ASSERT(ut_view_new(name, source, count, index, unit, uuid_k, &rc) == NULL);
	CU_ASSERT(rc == want);
	CU_ASSERT(g_msg[0] != '\0');
	poll_threads();
	CU_ASSERT(ut_nobdevs() == before);
	CU_ASSERT(ut_count(DNV_STRIPE_KIND_VIEW) == views);
	CU_ASSERT(ut_holds() == holds);
	CU_ASSERT(name == NULL || name[0] == '\0' || dnv_stripe_find(name, DNV_STRIPE_KIND_VIEW) == NULL);
}

static void
test_views(void)
{
	struct dnv_stripe_view_create_args a = {};
	struct fake_member *src, *bad;
	struct spdk_bdev_desc *hold;
	struct ut_result r = {};
	struct dnv_stripe *v[4], *s;
	struct spdk_bdev_io *b[3];
	char name[16];
	uint32_t i;
	int rc;

	ut_setup();
	src = fm_new("src", 3 * 4 * 8);		/* 3 rows of (4, 8 blocks) */
	bad = fm_new("bad", 3 * 4 * 8);

	/* Each view refusal of DESIGN 9; nothing stays open or claimed. */
	ut_view_refuse(-EINVAL, "v0", "src", 4, 0, U8, 0);		/* no UUID */
	a.name = "v0";
	a.source = "src";
	a.count = 4;
	a.unit = U8;
	a.has_uuid = true;					/* the null UUID */
	set_thread(0);
	CU_ASSERT(dnv_stripe_view_create(&a, &s, g_msg, sizeof(g_msg)) == -EINVAL);
	ut_view_refuse(-EINVAL, "v0", "src", 4, 4, U8, 1);		/* index not below N */
	ut_view_refuse(-EINVAL, "v0", "src", 1, 0, U8, 1);		/* N = 1 */
	ut_view_refuse(-E2BIG, "v0", "src", 33, 0, 4096, 1);		/* N = 33 */
	ut_view_refuse(-EINVAL, "v0", "src", 4, 0, 2048, 1);		/* unit below 4 KiB */
	ut_view_refuse(-EINVAL, "v0", "src", 4, 0, 5 * UT_BS, 1);	/* unit not a power of two */
	ut_view_refuse(-EINVAL, "v0", "src", 8, 0, MIB, 1);		/* 8 MiB a row */
	ut_view_refuse(-EINVAL, "", "src", 4, 0, U8, 1);		/* no name */
	ut_view_refuse(-EEXIST, "bad", "src", 4, 0, U8, 1);		/* name in use */
	ut_view_refuse(-ENODEV, "v0", "nope", 4, 0, U8, 1);		/* no source */
	ut_view_refuse(-EINVAL, "v0", "", 4, 0, U8, 1);
	bad->bdev.blockcnt = 100;					/* not whole rows */
	ut_view_refuse(-EINVAL, "v0", "bad", 4, 0, U8, 1);
	bad->bdev.blockcnt = 16;					/* below one row */
	ut_view_refuse(-EINVAL, "v0", "bad", 4, 0, U8, 1);
	bad->bdev.blockcnt = 96;
	bad->bdev.blocklen = 2 * UT_BS;					/* unit below the block size */
	ut_view_refuse(-EINVAL, "v0", "bad", 4, 0, UT_BS, 1);
	bad->bdev.blocklen = UT_BS;
	bad->bdev.md_len = 8;						/* metadata */
	ut_view_refuse(-EINVAL, "v0", "bad", 4, 0, U8, 1);
	bad->bdev.md_len = 0;
	bad->bdev.dif_type = SPDK_DIF_TYPE1;				/* DIF */
	ut_view_refuse(-EINVAL, "v0", "bad", 4, 0, U8, 1);
	bad->bdev.dif_type = SPDK_DIF_DISABLE;
	bad->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_READ);	/* no native read */
	ut_view_refuse(-ENOTSUP, "v0", "bad", 4, 0, U8, 1);
	bad->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_READ;
	/* The source open for writing (a test's cached write handle): the
	 * read-many-write-none claim is refused, -EPERM (DESIGN 6). */
	set_thread(0);
	SPDK_CU_ASSERT_FATAL(spdk_bdev_open_ext("src", true, ut_event_cb, NULL, &hold) == 0);
	ut_view_refuse(-EPERM, "v0", "src", 4, 0, U8, 1);
	CU_ASSERT(src->opens == 1 && src->nclaims == 0);
	spdk_bdev_close(hold);
	/* A source claimed for writing (by a stripe): -EPERM. */
	bad->claim_type = SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE;
	ut_view_refuse(-EPERM, "v0", "bad", 4, 0, U8, 1);
	bad->claim_type = SPDK_BDEV_CLAIM_NONE;
	CU_ASSERT(ut_nothing_open());
	/* The registration refused. */
	g_register_rc = -ENOMEM;
	ut_view_refuse(-ENOMEM, "v0", "src", 4, 0, U8, 1);
	g_register_rc = 0;
	CU_ASSERT(ut_nothing_open());

	/* Four views on one source, each opened read-only and claimed
	 * READ_MANY_WRITE_NONE on thread 0. */
	for (i = 0; i < 4; i++) {
		snprintf(name, sizeof(name), "v%u", i);
		v[i] = ut_view_new(name, "src", 4, i, U8, 1 + i, &rc);
		CU_ASSERT(rc == 0);
		SPDK_CU_ASSERT_FATAL(v[i] != NULL);
		CU_ASSERT(v[i]->kind == DNV_STRIPE_KIND_VIEW && v[i]->index == i && v[i]->nslots == 1);
		CU_ASSERT(v[i]->bdev.blockcnt == 24);
	}
	CU_ASSERT(src->claim_type == SPDK_BDEV_CLAIM_READ_MANY_WRITE_NONE && src->nclaims == 4);
	CU_ASSERT(src->opens == 4 && src->writers == 0);
	CU_ASSERT(src->claim_thread == 0 && src->open_thread == 0);
	CU_ASSERT(dnv_stripe_find("v1", DNV_STRIPE_KIND_VIEW) == v[1]);
	CU_ASSERT(dnv_stripe_find("v1", DNV_STRIPE_KIND_STRIPE) == NULL);
	/* A write open of the source then fails; a reader is still welcome. */
	set_thread(0);
	CU_ASSERT(spdk_bdev_open_ext("src", true, ut_event_cb, NULL, &hold) == -EPERM);
	SPDK_CU_ASSERT_FATAL(spdk_bdev_open_ext("src", false, ut_event_cb, NULL, &hold) == 0);
	spdk_bdev_close(hold);
	/* A stripe cannot take the source as a member now. */
	{
		const char *names[2] = { "src", "bad" };

		CU_ASSERT(ut_create_names("s0", 2, names, U8, &rc) == NULL && rc == -EPERM);
		CU_ASSERT(bad->opens == 0);
	}
	/* A view with a UUID in use: -EEXIST from the layer. */
	ut_view_refuse(-EEXIST, "v9", "src", 4, 0, U8, 3);
	CU_ASSERT(src->nclaims == 4 && src->opens == 4);

	/* A view's delete is refused while a clone claims it, accepted after. */
	obdev_by_bdev(&v[1]->bdev)->claimed = true;
	set_thread(0);
	dnv_stripe_delete("v1", DNV_STRIPE_KIND_VIEW, ut_done, &r);
	CU_ASSERT(r.done == 1 && r.rc == -EBUSY && strstr(r.msg, "claimed") != NULL);
	CU_ASSERT(!v[1]->deleting && g_unregister_calls == 0 && src->nclaims == 4);
	memset(&r, 0, sizeof(r));
	dnv_stripe_delete("v1", DNV_STRIPE_KIND_STRIPE, ut_done, &r);
	CU_ASSERT(r.done == 1 && r.rc == -ENODEV);
	obdev_by_bdev(&v[1]->bdev)->claimed = false;
	ut_delete(v[1]);
	v[1] = NULL;
	CU_ASSERT(src->nclaims == 3 && src->opens == 3 && src->close_thread == 0);

	/* The source goes away (bdev_nvme gives up): reads in flight end with
	 * the source's status, new reads fail, each view closes the source on
	 * thread 0 after its last read, and stays registered. */
	g_ss = v[0];
	ut_get_ch(1);
	ut_get_ch(2);
	b[0] = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 8);
	b[1] = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 9, 2);
	CU_ASSERT(fio_count(src, FOP_READ) == 2);
	fm_remove(src);
	poll_threads();
	for (i = 0; i < 4; i++) {
		if (v[i] != NULL) {
			CU_ASSERT(dnv_stripe_mstate(&v[i]->members[0]) != DNV_STRIPE_PRESENT);
		}
	}
	CU_ASSERT(dnv_stripe_mstate(&v[0]->members[0]) == DNV_STRIPE_REMOVED);
	CU_ASSERT(dnv_stripe_mstate(&v[2]->members[0]) == DNV_STRIPE_CLOSED);
	CU_ASSERT(src->opens == 1);
	b[2] = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 16, 1);
	CU_ASSERT(host_of(b[2])->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_stripe_stat_get(&v[0]->members[0].refused) == 1);
	fio_ok(fio_find(src, -1));
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	fio_complete(fio_find(src, -1), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(host_of(b[1])->status == SPDK_BDEV_IO_STATUS_FAILED);
	poll_threads();
	CU_ASSERT(src->opens == 0 && src->nclaims == 0 && src->close_thread == 0);
	CU_ASSERT(src->claim_type == SPDK_BDEV_CLAIM_NONE);
	CU_ASSERT(dnv_stripe_mstate(&v[0]->members[0]) == DNV_STRIPE_CLOSED);
	for (i = 0; i < 3; i++) {
		host_free(b[i]);
	}
	for (i = 0; i < 4; i++) {
		if (v[i] != NULL) {
			CU_ASSERT(!v[i]->deleting && obdev_by_bdev(&v[i]->bdev) != NULL);
		}
	}
	CU_ASSERT(g_unregister_calls == 1);	/* v1's delete only */
	b[0] = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	CU_ASSERT(host_of(b[0])->status == SPDK_BDEV_IO_STATUS_FAILED && g_nfios == 0);
	host_free(b[0]);

	ut_delete(v[0]);
	ut_delete(v[2]);
	ut_delete(v[3]);
	ut_teardown();
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;

	CU_initialize_registry();
	suite = CU_add_suite("stripe_ctl", NULL, NULL);
	CU_ADD_TEST(suite, test_create_refusals);
	CU_ADD_TEST(suite, test_remove);
	CU_ADD_TEST(suite, test_remove_races);
	CU_ADD_TEST(suite, test_delete);
	CU_ADD_TEST(suite, test_status);
	CU_ADD_TEST(suite, test_views);

	allocate_threads(UT_NTHREADS);
	set_thread(0);
	nfail = spdk_ut_run_tests(argc, argv, NULL);
	return ut_main_end(nfail);
}
