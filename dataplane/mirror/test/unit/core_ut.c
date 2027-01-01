/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of dnv_mirror's create on SPDK's real bdev layer
 * (mirror/design/TEST_PLAN.md 3; DESIGN.md 7.1): module/dnv_mirror_core.c
 * #included together with SPDK's lib/bdev/bdev.c, as SPDK's own
 * test/unit/lib/bdev/part.c/part_ut.c does, the module's other sources
 * linked (core_ut.mk), on SPDK's simulated threads: the app thread of
 * ut_multithread.c and the module's own owner threads, which the module makes
 * at its init and which this test polls with the app thread (ut_poll).
 *
 * The legs are bdevs of a module written here: RAM disks of 4096-byte blocks,
 * with or without Write Zeroes of their own, filled with a pattern. Their
 * submit_request does the IO at once in RAM, records it in an IO log (leg,
 * type, offset, blocks) and completes it, or fails a write or Write Zeroes
 * when the test arms that. A create runs through dnv_api_create as the RPC
 * calls it; the tests read the legs' RAM and the log:
 *   - the create zeroes the first 1 MiB of each leg's data area before it
 *     writes a superblock, natively and through the bdev layer's emulation;
 *   - a leg that fails the zeroing fails the create with -EIO and its text,
 *     before any superblock write, and no bdev is registered;
 *   - a create refused before its writes (a leg with a superblock, no wipe)
 *     writes nothing.
 *
 * Run with "make unit-run" or "make UT=core_ut unit-run".
 */
#include "spdk_internal/cunit.h"

#include "common/lib/ut_multithread.c"
#include "unit/lib/json_mock.c"

#include "spdk/config.h"
/* As SPDK's part_ut: no VTune headers and libraries for a unit test. */
#undef SPDK_CONFIG_VTUNE

/* SPDK's own bdev.c, built at -O2 for the release variant, makes gcc see a
 * buffer of _bdev_io_get_accel_buf as maybe unset: the accel stub of
 * common_stubs.h does not set it. The warning is about SPDK's code and the
 * stub, not the module; it is turned off for bdev.c alone. */
#pragma GCC diagnostic push
#pragma GCC diagnostic ignored "-Wmaybe-uninitialized"
#include "bdev/bdev.c"
#pragma GCC diagnostic pop

#include "common/lib/bdev/common_stubs.h"

#include "dnv_mirror_core.c"

/* ------------------------------------------------------------------ */
/* What bdev.c needs besides its own libraries (as SPDK's part_ut)      */
/* ------------------------------------------------------------------ */

static int g_accel_io_device;

DEFINE_RETURN_MOCK(spdk_memory_domain_pull_data, int);
int
spdk_memory_domain_pull_data(struct spdk_memory_domain *src_domain, void *src_domain_ctx,
			     struct iovec *src_iov, uint32_t src_iov_cnt, struct iovec *dst_iov,
			     uint32_t dst_iov_cnt, spdk_memory_domain_data_cpl_cb cpl_cb,
			     void *cpl_cb_arg)
{
	HANDLE_RETURN_MOCK(spdk_memory_domain_pull_data);
	cpl_cb(cpl_cb_arg, 0);
	return 0;
}

DEFINE_RETURN_MOCK(spdk_memory_domain_push_data, int);
int
spdk_memory_domain_push_data(struct spdk_memory_domain *dst_domain, void *dst_domain_ctx,
			     struct iovec *dst_iov, uint32_t dst_iovcnt, struct iovec *src_iov,
			     uint32_t src_iovcnt, spdk_memory_domain_data_cpl_cb cpl_cb,
			     void *cpl_cb_arg)
{
	HANDLE_RETURN_MOCK(spdk_memory_domain_push_data);
	cpl_cb(cpl_cb_arg, 0);
	return 0;
}

struct spdk_io_channel *
spdk_accel_get_io_channel(void)
{
	return spdk_get_io_channel(&g_accel_io_device);
}

void
spdk_scsi_nvme_translate(const struct spdk_bdev_io *bdev_io, int *sc, int *sk, int *asc,
			 int *ascq)
{
}

static int
ut_accel_ch_create(void *io_device, void *ctx)
{
	return 0;
}

static void
ut_accel_ch_destroy(void *io_device, void *ctx)
{
}

/* ------------------------------------------------------------------ */
/* Polling every thread: the app thread and the module's owner threads */
/* ------------------------------------------------------------------ */

/* The module's owner threads (g_owner_threads of dnv_mirror_core.c, which
 * dnv_module_init makes), kept here so that they are polled, and destroyed
 * once they exited, also after the module's fini forgot them. */
static struct spdk_thread *g_owners[DNV_DEFAULT_OWNER_THREADS];

/* Poll the app thread and the owner threads until none has work, then go
 * back to the app thread. */
static void
ut_poll(void)
{
	bool busy = true;
	int i;

	while (busy) {
		busy = false;
		for (i = 0; i < DNV_DEFAULT_OWNER_THREADS; i++) {
			if (g_owners[i] == NULL) {
				continue;
			}
			if (spdk_thread_is_exited(g_owners[i])) {
				spdk_thread_destroy(g_owners[i]);
				g_owners[i] = NULL;
				continue;
			}
			if (spdk_thread_poll(g_owners[i], 0, 0) > 0) {
				busy = true;
			}
		}
		if (poll_thread(0)) {
			busy = true;
		}
	}
	set_thread(0);
}

/* ------------------------------------------------------------------ */
/* The legs: RAM disks of 4096-byte blocks, and the IO log              */
/* ------------------------------------------------------------------ */

#define UT_BS		4096u
#define UT_LEGS		3
#define UT_LEG_BLOCKS	4096u		/* 16 MiB: a 1 MiB head and 15 regions of 1 MiB */
#define UT_REGION	(1024u * 1024u)
#define UT_DATA_OFF	256u		/* the data offset of such a leg (DESIGN 3.1) */
#define UT_ZERO		256u		/* DNV_MIRROR_CREATE_ZERO_BYTES in blocks */
#define UT_PATTERN	0x5a
#define UT_LOG_MAX	4096

struct ut_ev {
	int		leg;
	int		type;
	uint64_t	off;
	uint64_t	num;
	bool		ok;
};

static struct ut_ev g_log[UT_LOG_MAX];
static int g_nlog;

struct ut_leg {
	struct spdk_bdev	bdev;
	char			name[16];
	uint8_t			*ram;
	uint32_t		types;
	bool			fail_writes;	/* fail every write and Write Zeroes */
	int			destructed;
};

static struct ut_leg g_legs[UT_LEGS];
static struct spdk_bdev_module g_leg_if;

static int
leg_get_ctx_size(void)
{
	return 0;
}

static int
leg_ch_create(void *io_device, void *ctx)
{
	return 0;
}

static void
leg_ch_destroy(void *io_device, void *ctx)
{
}

static int
leg_destruct(void *ctx)
{
	struct ut_leg *l = ctx;

	l->destructed++;
	return 0;
}

static bool
leg_io_type_supported(void *ctx, enum spdk_bdev_io_type type)
{
	struct ut_leg *l = ctx;

	return (l->types & (1u << (uint32_t)type)) != 0;
}

static struct spdk_io_channel *
leg_get_io_channel(void *ctx)
{
	return spdk_get_io_channel(ctx);
}

static void
leg_copy(struct ut_leg *l, struct spdk_bdev_io *bio, bool to_ram)
{
	uint8_t *p = l->ram + bio->u.bdev.offset_blocks * UT_BS;
	size_t left = bio->u.bdev.num_blocks * UT_BS, n;
	int i;

	for (i = 0; i < bio->u.bdev.iovcnt && left > 0; i++) {
		n = spdk_min(left, bio->u.bdev.iovs[i].iov_len);
		if (to_ram) {
			memcpy(p, bio->u.bdev.iovs[i].iov_base, n);
		} else {
			memcpy(bio->u.bdev.iovs[i].iov_base, p, n);
		}
		p += n;
		left -= n;
	}
	CU_ASSERT(left == 0);
}

static void
leg_submit(struct spdk_io_channel *ch, struct spdk_bdev_io *bio)
{
	struct ut_leg *l = bio->bdev->ctxt;
	bool write = bio->type == SPDK_BDEV_IO_TYPE_WRITE ||
		     bio->type == SPDK_BDEV_IO_TYPE_WRITE_ZEROES;
	bool ok = !(write && l->fail_writes);
	struct ut_ev *e;

	SPDK_CU_ASSERT_FATAL(g_nlog < UT_LOG_MAX);
	e = &g_log[g_nlog++];
	e->leg = (int)(l - g_legs);
	e->type = bio->type;
	e->off = bio->u.bdev.offset_blocks;
	e->num = bio->u.bdev.num_blocks;
	e->ok = ok;
	if (ok) {
		CU_ASSERT(bio->u.bdev.offset_blocks + bio->u.bdev.num_blocks <= l->bdev.blockcnt);
		switch (bio->type) {
		case SPDK_BDEV_IO_TYPE_READ:
			leg_copy(l, bio, false);
			break;
		case SPDK_BDEV_IO_TYPE_WRITE:
			leg_copy(l, bio, true);
			break;
		case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		case SPDK_BDEV_IO_TYPE_UNMAP:
			memset(l->ram + bio->u.bdev.offset_blocks * UT_BS, 0,
			       bio->u.bdev.num_blocks * UT_BS);
			break;
		default:
			break;
		}
	}
	/* The layer defers a completion made inside submit_request. */
	spdk_bdev_io_complete(bio, ok ? SPDK_BDEV_IO_STATUS_SUCCESS : SPDK_BDEV_IO_STATUS_FAILED);
}

static const struct spdk_bdev_fn_table g_leg_fn_table = {
	.destruct		= leg_destruct,
	.submit_request		= leg_submit,
	.io_type_supported	= leg_io_type_supported,
	.get_io_channel		= leg_get_io_channel,
};

static int
leg_module_init(void)
{
	return 0;
}

static void
leg_module_fini(void)
{
}

static struct spdk_bdev_module g_leg_if = {
	.name		= "ut_leg",
	.module_init	= leg_module_init,
	.module_fini	= leg_module_fini,
	.get_ctx_size	= leg_get_ctx_size,
};

SPDK_BDEV_MODULE_REGISTER(ut_leg, &g_leg_if)

#define UT_TYPES_RW	((1u << SPDK_BDEV_IO_TYPE_READ) | (1u << SPDK_BDEV_IO_TYPE_WRITE) | \
			 (1u << SPDK_BDEV_IO_TYPE_RESET))
#define UT_TYPES_ALL	(UT_TYPES_RW | (1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES) | \
			 (1u << SPDK_BDEV_IO_TYPE_UNMAP))

/* n legs leg0 ... registered, filled with UT_PATTERN, of the given types. */
static void
ut_legs_make(int n, uint32_t types)
{
	struct ut_leg *l;
	int i;

	set_thread(0);
	for (i = 0; i < n; i++) {
		l = &g_legs[i];
		memset(l, 0, sizeof(*l));
		snprintf(l->name, sizeof(l->name), "leg%d", i);
		l->ram = malloc((size_t)UT_LEG_BLOCKS * UT_BS);
		SPDK_CU_ASSERT_FATAL(l->ram != NULL);
		memset(l->ram, UT_PATTERN, (size_t)UT_LEG_BLOCKS * UT_BS);
		l->types = types;
		l->bdev.name = l->name;
		l->bdev.product_name = "ut ram leg";
		l->bdev.blocklen = UT_BS;
		l->bdev.blockcnt = UT_LEG_BLOCKS;
		l->bdev.ctxt = l;
		l->bdev.fn_table = &g_leg_fn_table;
		l->bdev.module = &g_leg_if;
		spdk_io_device_register(l, leg_ch_create, leg_ch_destroy, 8, l->name);
		CU_ASSERT(spdk_bdev_register(&l->bdev) == 0);
	}
	ut_poll();
	g_nlog = 0;
}

static void
ut_unregister_done(void *cb_arg, int rc)
{
	int *done = cb_arg;

	CU_ASSERT(rc == 0);
	(*done)++;
}

static void
ut_legs_free(int n)
{
	int i, done;

	for (i = 0; i < n; i++) {
		done = 0;
		spdk_bdev_unregister(&g_legs[i].bdev, ut_unregister_done, &done);
		ut_poll();
		CU_ASSERT(done == 1);
		CU_ASSERT(g_legs[i].destructed == 1);
		spdk_io_device_unregister(&g_legs[i], NULL);
		ut_poll();
		free(g_legs[i].ram);
		g_legs[i].ram = NULL;
	}
}

/* True if blocks [off, off + num) of leg i all hold byte b. */
static bool
ut_leg_holds(int i, uint64_t off, uint64_t num, uint8_t b)
{
	const uint8_t *p = g_legs[i].ram + off * UT_BS;
	size_t k;

	for (k = 0; k < num * UT_BS; k++) {
		if (p[k] != b) {
			return false;
		}
	}
	return true;
}

/* The index of the first event of leg i in the log with type and that range
 * (any range when num is 0), from position from; -1 if none. */
static int
ut_log_find(int i, int type, uint64_t off, uint64_t num, int from)
{
	int k;

	for (k = from; k < g_nlog; k++) {
		if (g_log[k].leg == i && g_log[k].type == type &&
		    (num == 0 || (g_log[k].off == off && g_log[k].num == num))) {
			return k;
		}
	}
	return -1;
}

/* Writes of leg i (writes and Write Zeroes) in the log. */
static int
ut_log_writes(int i)
{
	int k, n = 0;

	for (k = 0; k < g_nlog; k++) {
		if (g_log[k].leg == i && (g_log[k].type == SPDK_BDEV_IO_TYPE_WRITE ||
					  g_log[k].type == SPDK_BDEV_IO_TYPE_WRITE_ZEROES)) {
			n++;
		}
	}
	return n;
}

/* ------------------------------------------------------------------ */
/* The create and the delete, as the RPCs call them                      */
/* ------------------------------------------------------------------ */

struct ut_reply {
	int	done;
	int	rc;
	char	msg[512];
};

static void
ut_api_done(void *cb_arg, int rc, const char *msg)
{
	struct ut_reply *r = cb_arg;

	r->done++;
	r->rc = rc;
	snprintf(r->msg, sizeof(r->msg), "%s", msg != NULL ? msg : "");
}

/* dnv_mirror_create of "m0" over the first n legs; the answer. */
static struct ut_reply
ut_create(int n, bool wipe)
{
	struct dnv_create_req req = {};
	struct ut_reply r = {};
	int i;

	snprintf(req.name, sizeof(req.name), "m0");
	for (i = 0; i < n; i++) {
		snprintf(req.legs[i], sizeof(req.legs[i]), "leg%d", i);
	}
	req.nlegs = n;
	req.region_size = UT_REGION;
	req.term = 1;
	snprintf(req.lease_group, sizeof(req.lease_group), "g1");
	req.wipe = wipe;
	set_thread(0);
	dnv_api_create(&req, ut_api_done, &r);
	ut_poll();
	CU_ASSERT(r.done == 1);
	return r;
}

static void
ut_delete(void)
{
	struct ut_reply r = {};

	set_thread(0);
	dnv_api_delete("m0", ut_api_done, &r);
	ut_poll();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(spdk_bdev_get_by_name("m0") == NULL);
}

/* After a create that succeeded over n legs: the data head zeroed on every
 * leg, the block after it untouched, and on every leg the zeroing logged
 * before the first superblock write (slot A, block 0; slot B, block 1). */
static void
ut_check_zeroed(int n, bool native)
{
	int i, z, w;

	for (i = 0; i < n; i++) {
		CU_ASSERT(ut_leg_holds(i, UT_DATA_OFF, UT_ZERO, 0));
		CU_ASSERT(ut_leg_holds(i, UT_DATA_OFF + UT_ZERO, 1, UT_PATTERN));
		if (native) {
			z = ut_log_find(i, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, UT_DATA_OFF, UT_ZERO, 0);
		} else {
			/* The bdev layer writes its zero buffer (1 MiB) instead. */
			z = ut_log_find(i, SPDK_BDEV_IO_TYPE_WRITE, UT_DATA_OFF, UT_ZERO, 0);
			CU_ASSERT(ut_log_find(i, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 0, 0, 0) == -1);
		}
		CU_ASSERT(z >= 0);
		w = ut_log_find(i, SPDK_BDEV_IO_TYPE_WRITE, 0, 1, 0);
		CU_ASSERT(w > z);
		CU_ASSERT(ut_log_find(i, SPDK_BDEV_IO_TYPE_WRITE, 1, 1, 0) > z);
	}
}

/* ------------------------------------------------------------------ */
/* The tests                                                           */
/* ------------------------------------------------------------------ */

/* DESIGN 7.1 step 3: three legs filled with a pattern; the create zeroes
 * blocks [data_offset, data_offset + 256) of every leg, keeps the next block,
 * and zeroes before its first superblock write. */
static void
test_create_zeroes_data_head(void)
{
	struct ut_reply r;

	ut_legs_make(UT_LEGS, UT_TYPES_ALL);
	r = ut_create(UT_LEGS, false);
	CU_ASSERT(r.rc == 0);
	CU_ASSERT(spdk_bdev_get_by_name("m0") != NULL);
	ut_check_zeroed(UT_LEGS, true);
	ut_delete();
	ut_legs_free(UT_LEGS);
}

/* Legs without Write Zeroes of their own: the bdev layer writes zeros for
 * the mirror's Write Zeroes, with the same result. */
static void
test_create_zero_emulated(void)
{
	struct ut_reply r;

	ut_legs_make(UT_LEGS, UT_TYPES_RW);
	r = ut_create(UT_LEGS, true);
	CU_ASSERT(r.rc == 0);
	ut_check_zeroed(UT_LEGS, false);
	ut_delete();
	ut_legs_free(UT_LEGS);
}

/* One leg fails the zeroing: -EIO with the text naming it, no superblock
 * write on any leg, no bdev registered. */
static void
test_create_zero_fails(void)
{
	struct ut_reply r;
	int i;

	ut_legs_make(UT_LEGS, UT_TYPES_ALL);
	g_legs[1].fail_writes = true;
	r = ut_create(UT_LEGS, false);
	CU_ASSERT(r.rc == -EIO);
	CU_ASSERT(strstr(r.msg, "zeroing the start of the data area failed on leg leg1") != NULL);
	CU_ASSERT(spdk_bdev_get_by_name("m0") == NULL);
	CU_ASSERT(dnv_mirror_find("m0") == NULL);
	for (i = 0; i < UT_LEGS; i++) {
		CU_ASSERT(ut_log_find(i, SPDK_BDEV_IO_TYPE_WRITE, 0, 0, 0) == -1);
		CU_ASSERT(ut_log_writes(i) == 1);
		CU_ASSERT(ut_leg_holds(i, 0, 2, UT_PATTERN));
	}
	/* The zeroing went to every leg; only the failing one kept its bytes. */
	CU_ASSERT(ut_leg_holds(0, UT_DATA_OFF, UT_ZERO, 0));
	CU_ASSERT(ut_leg_holds(1, UT_DATA_OFF, UT_ZERO, UT_PATTERN));
	CU_ASSERT(ut_leg_holds(2, UT_DATA_OFF, UT_ZERO, 0));
	g_legs[1].fail_writes = false;
	ut_legs_free(UT_LEGS);
}

/* DESIGN 7.1 step 1: a leg holding a superblock, and no wipe: the create is
 * refused before its writes and writes nothing on any leg. */
static void
test_create_refused_writes_nothing(void)
{
	struct ut_reply r;
	struct dnv_sb sb = {};
	int i;

	ut_legs_make(UT_LEGS, UT_TYPES_ALL);
	sb.major = DNV_MIRROR_MAJOR;
	sb.minor = DNV_MIRROR_MINOR;
	spdk_uuid_generate(&sb.array_uuid);
	spdk_uuid_generate(&sb.leg_uuid);
	spdk_uuid_generate(&sb.instance);
	sb.term = 1;
	sb.generation = 1;
	sb.block_size = UT_BS;
	sb.region_blocks = UT_REGION / UT_BS;
	sb.data_offset_blocks = UT_DATA_OFF;
	sb.data_blocks = 15 * (UT_REGION / UT_BS);
	sb.map_area_bytes = 6 * UT_BS;
	sb.resync_source = DNV_MIRROR_NO_SOURCE;
	spdk_uuid_copy(&sb.members[0].uuid, &sb.leg_uuid);
	sb.members[0].state = DNV_SB_MEMBER_HEALTHY;
	dnv_sb_encode(&sb, g_legs[2].ram + UT_BS);	/* slot B of leg2 */
	r = ut_create(UT_LEGS, false);
	CU_ASSERT(r.rc == -EEXIST);
	CU_ASSERT(strstr(r.msg, "leg leg2 holds a dnv_mirror superblock") != NULL);
	CU_ASSERT(spdk_bdev_get_by_name("m0") == NULL);
	for (i = 0; i < UT_LEGS; i++) {
		CU_ASSERT(ut_log_writes(i) == 0);
		CU_ASSERT(ut_leg_holds(i, UT_DATA_OFF, UT_ZERO + 1, UT_PATTERN));
	}
	ut_legs_free(UT_LEGS);
}

/* ------------------------------------------------------------------ */
/* Main                                                                */
/* ------------------------------------------------------------------ */

static int g_init_rc = -1;

/* Runs outside a test: no CU_ASSERT here. */
static void
ut_init_done(void *arg, int rc)
{
	g_init_rc = rc;
}

static void
ut_fini_done(void *arg)
{
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;

	CU_initialize_registry();
	suite = CU_add_suite("dnv_mirror_core", NULL, NULL);
	CU_ADD_TEST(suite, test_create_zeroes_data_head);
	CU_ADD_TEST(suite, test_create_zero_emulated);
	CU_ADD_TEST(suite, test_create_zero_fails);
	CU_ADD_TEST(suite, test_create_refused_writes_nothing);

	allocate_threads(1);
	set_thread(0);
	spdk_io_device_register(&g_accel_io_device, ut_accel_ch_create, ut_accel_ch_destroy, 0,
				NULL);
	if (spdk_iobuf_initialize() != 0) {
		fprintf(stderr, "spdk_iobuf_initialize failed\n");
		return 1;
	}
	spdk_bdev_initialize(ut_init_done, NULL);
	memcpy(g_owners, g_owner_threads, sizeof(g_owners));
	ut_poll();
	if (g_init_rc != 0) {
		fprintf(stderr, "spdk_bdev_initialize failed: %d\n", g_init_rc);
		return 1;
	}

	nfail = spdk_ut_run_tests(argc, argv, NULL);

	set_thread(0);
	spdk_bdev_finish(ut_fini_done, NULL);
	spdk_iobuf_finish(ut_fini_done, NULL);
	ut_poll();
	spdk_io_device_unregister(&g_accel_io_device, NULL);
	ut_poll();
	free_threads();
	return nfail;
}
