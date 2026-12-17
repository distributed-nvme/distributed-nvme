/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of dnv_blk4k under SPDK's real bdev layer (blk4k/design/DESIGN.md
 * 10, rows 15-21; sections 3.3 and 4.5): module/dnv_blk4k.c and module/dnv_blk4k_io.c
 * #included together with SPDK's lib/bdev/bdev.c, as SPDK's own
 * test/unit/lib/bdev/part.c/part_ut.c does, on one simulated thread (the app
 * thread).
 *
 * The base is a bdev of a module written here: a RAM disk of 512-byte blocks
 * whose limits and types each test sets before registering it. Its
 * submit_request does the IO at once in RAM and records it, and completes it
 * (test 21 holds it and completes it later); it leaves bytes of 1 in its
 * driver_ctx, which covers the adapter's. The adapter is
 * made with dnv_blk4k_create (real open and claim); its function table is
 * then swapped for a copy whose submit_request records the IO the layer hands
 * the adapter and calls the module's. So the log of each test reads, IO by
 * IO: what the adapter got from the layer ("A"), and what the base got ("B").
 * The 1:1 rule of DESIGN 3.3 is that the log alternates A, B, A, B, ... with
 * every B the A before it at 8 x the offset and 8 x the count, and that every
 * B starts on a multiple of 8, is a multiple of 8 long and is within the
 * base's limits; the data is checked byte for byte in RAM (an adapter byte x
 * is base byte x).
 *
 * Run with "make unit-run" or "make UT=blk4k_layer_ut unit-run".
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

#include "dnv_blk4k.c"
#include "dnv_blk4k_io.c"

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

/* The status JSON lives in dnv_blk4k_rpc.c, which this test does not take:
 * blk4k_ctl_ut checks it. */
void
dnv_blk4k_write_status_fields(struct spdk_json_write_ctx *w, const struct dnv_blk4k *b)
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
/* The log of IO                                                       */
/* ------------------------------------------------------------------ */

#define UT_LOG_MAX	65536
#define UT_IOV_MAX	64

struct ut_ev {
	char		who;		/* 'A' the adapter got it, 'B' the base got it */
	int		type;
	uint64_t	off;
	uint64_t	num;
	int		iovcnt;
	size_t		max_iov;	/* longest iovec, bytes */
};
static struct ut_ev g_log[UT_LOG_MAX];
static int g_nlog;
static int g_checked;		/* events already checked by ut_check_log */

static void
ut_log(char who, struct spdk_bdev_io *bio)
{
	struct ut_ev *e;
	int i;

	SPDK_CU_ASSERT_FATAL(g_nlog < UT_LOG_MAX);
	e = &g_log[g_nlog++];
	memset(e, 0, sizeof(*e));
	e->who = who;
	e->type = bio->type;
	if (bio->type != SPDK_BDEV_IO_TYPE_RESET) {
		e->off = bio->u.bdev.offset_blocks;
		e->num = bio->u.bdev.num_blocks;
	}
	if (bio->type == SPDK_BDEV_IO_TYPE_READ || bio->type == SPDK_BDEV_IO_TYPE_WRITE) {
		e->iovcnt = bio->u.bdev.iovcnt;
		for (i = 0; i < bio->u.bdev.iovcnt; i++) {
			e->max_iov = spdk_max(e->max_iov, bio->u.bdev.iovs[i].iov_len);
		}
	}
}

/* ------------------------------------------------------------------ */
/* The base: a RAM disk of 512-byte blocks                              */
/* ------------------------------------------------------------------ */

#define UT_BS		512u

#define UT_HELD_MAX	1024

static int g_base_dev;
static struct spdk_bdev g_base;
static uint8_t *g_ram;
static uint32_t g_base_types;
static int g_base_destructed;
static struct spdk_bdev_module g_base_if;
static bool g_base_hold;		/* keep base IO pending in g_held (test 21) */
static struct spdk_bdev_io *g_held[UT_HELD_MAX];
static int g_nheld;

/* The base's driver_ctx covers the adapter's, so that what the base leaves
 * there is what an adapter IO finds when it gets the same spdk_bdev_io. */
static int
base_get_ctx_size(void)
{
	return (int)sizeof(struct dnv_blk4k_io);
}

static int
base_ch_create(void *io_device, void *ctx)
{
	return 0;
}

static void
base_ch_destroy(void *io_device, void *ctx)
{
}

static int
base_destruct(void *ctx)
{
	g_base_destructed++;
	return 0;
}

static bool
base_io_type_supported(void *ctx, enum spdk_bdev_io_type type)
{
	return (g_base_types & (1u << (uint32_t)type)) != 0;
}

static struct spdk_io_channel *
base_get_io_channel(void *ctx)
{
	return spdk_get_io_channel(&g_base_dev);
}

static void
base_copy(struct spdk_bdev_io *bio, bool to_ram)
{
	uint8_t *p = g_ram + bio->u.bdev.offset_blocks * UT_BS;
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
base_submit(struct spdk_io_channel *ch, struct spdk_bdev_io *bio)
{
	ut_log('B', bio);
	/* Bytes of 1 stay in driver_ctx: the layer does not clear it between
	 * uses of an spdk_bdev_io, so the next adapter IO on this one starts
	 * with every bool of its context true. */
	memset(bio->driver_ctx, 1, (size_t)base_get_ctx_size());
	if (bio->type != SPDK_BDEV_IO_TYPE_RESET) {
		CU_ASSERT(bio->u.bdev.offset_blocks + bio->u.bdev.num_blocks <= g_base.blockcnt);
	}
	switch (bio->type) {
	case SPDK_BDEV_IO_TYPE_READ:
		base_copy(bio, false);
		break;
	case SPDK_BDEV_IO_TYPE_WRITE:
		base_copy(bio, true);
		break;
	case SPDK_BDEV_IO_TYPE_UNMAP:
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		memset(g_ram + bio->u.bdev.offset_blocks * UT_BS, 0, bio->u.bdev.num_blocks * UT_BS);
		break;
	default:
		break;
	}
	if (g_base_hold) {
		/* Done in RAM; the test completes it later. */
		SPDK_CU_ASSERT_FATAL(g_nheld < UT_HELD_MAX);
		g_held[g_nheld++] = bio;
		return;
	}
	/* The layer defers a completion made inside submit_request. */
	spdk_bdev_io_complete(bio, SPDK_BDEV_IO_STATUS_SUCCESS);
}

static const struct spdk_bdev_fn_table g_base_fn_table = {
	.destruct		= base_destruct,
	.submit_request		= base_submit,
	.io_type_supported	= base_io_type_supported,
	.get_io_channel		= base_get_io_channel,
};

static int
base_module_init(void)
{
	return 0;
}

static void
base_module_fini(void)
{
}

static struct spdk_bdev_module g_base_if = {
	.name		= "ut_base",
	.module_init	= base_module_init,
	.module_fini	= base_module_fini,
	.get_ctx_size	= base_get_ctx_size,
};

SPDK_BDEV_MODULE_REGISTER(ut_base, &g_base_if)

#define UT_TYPES_ALL	((1u << SPDK_BDEV_IO_TYPE_READ) | (1u << SPDK_BDEV_IO_TYPE_WRITE) | \
			 (1u << SPDK_BDEV_IO_TYPE_UNMAP) | (1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES) | \
			 (1u << SPDK_BDEV_IO_TYPE_FLUSH) | (1u << SPDK_BDEV_IO_TYPE_RESET))

/* A fresh base of that many blocks, filled with 0x5a; the caller sets its
 * limits in g_base before ut_base_register. */
static void
ut_base_init(uint64_t blocks, uint32_t types)
{
	memset(&g_base, 0, sizeof(g_base));
	g_base.name = "base";
	g_base.product_name = "ut ram";
	g_base.blocklen = UT_BS;
	g_base.blockcnt = blocks;
	g_base.fn_table = &g_base_fn_table;
	g_base.module = &g_base_if;
	g_base_types = types;
	g_ram = malloc(blocks * UT_BS);
	SPDK_CU_ASSERT_FATAL(g_ram != NULL);
	memset(g_ram, 0x5a, blocks * UT_BS);
	g_base_destructed = 0;
}

static void
ut_base_register(void)
{
	set_thread(0);
	spdk_io_device_register(&g_base_dev, base_ch_create, base_ch_destroy, 8, "ut_base");
	CU_ASSERT(spdk_bdev_register(&g_base) == 0);
	poll_threads();
}

/* ------------------------------------------------------------------ */
/* The adapter, through the real layer                                  */
/* ------------------------------------------------------------------ */

static struct dnv_blk4k *g_ab;
static struct spdk_bdev_fn_table g_counting_table;
static struct spdk_bdev_desc *g_desc;
static struct spdk_io_channel *g_ch;
static bool g_removed_event;

static void
ut_counting_submit(struct spdk_io_channel *ch, struct spdk_bdev_io *bio)
{
	ut_log('A', bio);
	dnv_blk4k_submit_request(ch, bio);
}

static void
ut_adapter_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
	if (type == SPDK_BDEV_EVENT_REMOVE) {
		g_removed_event = true;
	}
}

/* Create the adapter over the registered base, count what the layer hands
 * it, and open it with a channel on thread 0. */
static void
ut_adapter_open(void)
{
	struct dnv_blk4k_create_args a = { .name = "a0", .base = "base" };
	char msg[DNV_BLK4K_MSG_LEN] = "";
	int rc;

	set_thread(0);
	g_ab = NULL;
	rc = dnv_blk4k_create(&a, &g_ab, msg, sizeof(msg));
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_ab != NULL);
	g_counting_table = *g_ab->bdev.fn_table;
	g_counting_table.submit_request = ut_counting_submit;
	g_ab->bdev.fn_table = &g_counting_table;
	g_removed_event = false;
	CU_ASSERT(spdk_bdev_open_ext("a0", true, ut_adapter_event, NULL, &g_desc) == 0);
	g_ch = spdk_bdev_get_io_channel(g_desc);
	SPDK_CU_ASSERT_FATAL(g_ch != NULL);
	g_nlog = 0;
	g_checked = 0;
}

static void
ut_delete_done(void *cb_arg, int rc, const char *msg)
{
	int *done = cb_arg;

	CU_ASSERT(rc == 0);
	(*done)++;
}

static void
ut_unregister_done(void *cb_arg, int rc)
{
	int *done = cb_arg;

	CU_ASSERT(rc == 0);
	(*done)++;
}

/* Close the adapter, delete it through the module, unregister the base. */
static void
ut_teardown(void)
{
	int deleted = 0, unregistered = 0;

	set_thread(0);
	if (g_ch != NULL) {
		spdk_put_io_channel(g_ch);
		g_ch = NULL;
	}
	if (g_desc != NULL) {
		spdk_bdev_close(g_desc);
		g_desc = NULL;
	}
	poll_threads();
	if (dnv_blk4k_find("a0") != NULL) {
		dnv_blk4k_delete("a0", ut_delete_done, &deleted);
		poll_threads();
		CU_ASSERT(deleted == 1);
	}
	CU_ASSERT(dnv_blk4k_find("a0") == NULL);
	CU_ASSERT(spdk_bdev_get_by_name("a0") == NULL);
	if (spdk_bdev_get_by_name("base") != NULL) {
		spdk_bdev_unregister(&g_base, ut_unregister_done, &unregistered);
		poll_threads();
		CU_ASSERT(unregistered == 1);
	}
	CU_ASSERT(g_base_destructed == 1);
	spdk_io_device_unregister(&g_base_dev, NULL);
	poll_threads();
	free(g_ram);
	g_ram = NULL;
	g_ab = NULL;
}

static int g_io_done;
static bool g_io_ok;

static void
ut_io_done(struct spdk_bdev_io *bio, bool success, void *cb_arg)
{
	g_io_done++;
	g_io_ok = success;
	spdk_bdev_free_io(bio);
}

/* Wait for the IO just submitted; true if it succeeded. */
static bool
ut_wait(int rc)
{
	CU_ASSERT(rc == 0);
	if (rc != 0) {
		return false;
	}
	poll_threads();
	CU_ASSERT(g_io_done == 1);
	g_io_done = 0;
	return g_io_ok;
}

/*
 * DESIGN 3.3 on the log since the last check: A and B alternate; every B is
 * the A before it times 8; every B starts on a multiple of 8, is a multiple
 * of 8 long and at most max_b blocks (0: no limit); no B crosses a multiple
 * of the boundary bnd (0: none); a read or write B has at most max_iovs
 * iovecs (0: no limit), none longer than max_seg bytes (0: no limit); the
 * types A of the log are in types. Returns the number of pairs.
 */
static int
ut_check_log(uint64_t max_b, uint64_t bnd, int max_iovs, size_t max_seg, uint32_t types)
{
	struct ut_ev *a, *b;
	int pairs = 0;

	CU_ASSERT((g_nlog - g_checked) % 2 == 0);
	for (; g_checked + 1 < g_nlog; g_checked += 2) {
		a = &g_log[g_checked];
		b = &g_log[g_checked + 1];
		CU_ASSERT(a->who == 'A' && b->who == 'B');
		CU_ASSERT(a->type == b->type);
		CU_ASSERT(((1u << a->type) & types) != 0);
		if (a->type != SPDK_BDEV_IO_TYPE_RESET) {
			CU_ASSERT(b->off == a->off * 8 && b->num == a->num * 8);
			CU_ASSERT(b->off % 8 == 0 && b->num % 8 == 0 && b->num > 0);
			if (max_b != 0) {
				CU_ASSERT(b->num <= max_b);
			}
			if (bnd != 0) {
				CU_ASSERT(b->off / bnd == (b->off + b->num - 1) / bnd);
			}
		}
		if (max_iovs != 0 && b->iovcnt != 0) {
			CU_ASSERT(b->iovcnt <= max_iovs);
		}
		if (max_seg != 0) {
			CU_ASSERT(b->max_iov <= max_seg);
		}
		CU_ASSERT(a->iovcnt == b->iovcnt);
		pairs++;
	}
	g_checked = g_nlog;
	return pairs;
}

/* ------------------------------------------------------------------ */
/* Data                                                                */
/* ------------------------------------------------------------------ */

#define UT_ABS		4096u
#define UT_ADAPTER_BLOCKS	2048u
#define UT_MAX_IO	600u

static uint8_t *g_shadow;	/* what the adapter's blocks must hold */
static uint8_t *g_buf;
static struct iovec g_iov[UT_IOV_MAX];
static uint64_t g_rng = 0x2545f4914f6cdd1dull;

static uint64_t
ut_rand(void)
{
	/* xorshift64: a fixed sequence, so a failure repeats. */
	g_rng ^= g_rng << 13;
	g_rng ^= g_rng >> 7;
	g_rng ^= g_rng << 17;
	return g_rng;
}

/* Cut len bytes of g_buf into iovecs: one, or up to many of random lengths
 * that are multiples of 512 bytes (the layer cuts them into children of
 * whole 4096-byte blocks). Returns the count. */
static int
ut_iovs(size_t len, int many)
{
	size_t done = 0, n;
	int cnt = 0;

	while (done < len) {
		if (many == 0 || cnt == many - 1) {
			n = len - done;
		} else {
			n = (1 + ut_rand() % 16) * UT_BS;
			n = spdk_min(n, len - done);
		}
		g_iov[cnt].iov_base = g_buf + done;
		g_iov[cnt].iov_len = n;
		done += n;
		cnt++;
	}
	return cnt;
}

static void
ut_fill(size_t len, uint64_t seed)
{
	size_t i;

	for (i = 0; i < len; i++) {
		g_buf[i] = (uint8_t)((seed * 131u + i * 7u + (i >> 9)) & 0xff);
	}
}

/* Write num adapter blocks at off with a pattern, through the layer. */
static void
ut_write(uint64_t off, uint64_t num, int many)
{
	size_t len = num * UT_ABS;
	int cnt;

	ut_fill(len, off ^ num);
	cnt = ut_iovs(len, many);
	CU_ASSERT(ut_wait(spdk_bdev_writev_blocks(g_desc, g_ch, g_iov, cnt, off, num, ut_io_done,
			  NULL)));
	memcpy(g_shadow + off * UT_ABS, g_buf, len);
}

/* Read num adapter blocks at off through the layer; they equal the shadow. */
static void
ut_read_check(uint64_t off, uint64_t num, int many)
{
	size_t len = num * UT_ABS;
	int cnt;

	memset(g_buf, 0xee, len);
	cnt = ut_iovs(len, many);
	CU_ASSERT(ut_wait(spdk_bdev_readv_blocks(g_desc, g_ch, g_iov, cnt, off, num, ut_io_done,
			  NULL)));
	CU_ASSERT(memcmp(g_buf, g_shadow + off * UT_ABS, len) == 0);
}

/* The base's RAM equals the shadow over the adapter's bytes, and its tail
 * still holds the fill (never written). */
static void
ut_ram_check(uint64_t adapter_blocks)
{
	uint64_t tail0 = adapter_blocks * UT_ABS, end = g_base.blockcnt * UT_BS, i;
	bool tail_ok = true;

	CU_ASSERT(memcmp(g_ram, g_shadow, adapter_blocks * UT_ABS) == 0);
	for (i = tail0; i < end; i++) {
		if (g_ram[i] != 0x5a) {
			tail_ok = false;
		}
	}
	CU_ASSERT(tail_ok);
}

static void
ut_data_setup(void)
{
	g_shadow = malloc(UT_ADAPTER_BLOCKS * UT_ABS);
	g_buf = aligned_alloc(UT_ABS, UT_MAX_IO * UT_ABS);
	SPDK_CU_ASSERT_FATAL(g_shadow != NULL && g_buf != NULL);
	memset(g_shadow, 0x5a, UT_ADAPTER_BLOCKS * UT_ABS);
}

static void
ut_data_teardown(void)
{
	free(g_shadow);
	free(g_buf);
	g_shadow = NULL;
	g_buf = NULL;
}

/* ------------------------------------------------------------------ */
/* 15. rw split                                                        */
/* ------------------------------------------------------------------ */

static void
test_rw_split(void)
{
	uint64_t off, num;
	int k, many, pairs = 0;

	ut_data_setup();
	/* An AIO-like base: buffers aligned to 512, so the layer caps its
	 * max_rw_size at one large buffer: (135168 - 511) / 512 = 263. */
	ut_base_init(UT_ADAPTER_BLOCKS * 8 + 5, UT_TYPES_ALL);
	g_base.required_alignment = 9;
	ut_base_register();
	CU_ASSERT(g_base.max_rw_size == 263);
	ut_adapter_open();
	CU_ASSERT(g_ab->bdev.blockcnt == UT_ADAPTER_BLOCKS);
	CU_ASSERT(g_ab->bdev.max_rw_size == 32);
	CU_ASSERT(g_ab->bdev.phys_blocklen == 4096);

	for (k = 0; k < 200; k++) {
		num = 1 + ut_rand() % UT_MAX_IO;
		off = ut_rand() % (UT_ADAPTER_BLOCKS - num + 1);
		many = (k % 3 == 0) ? 0 : (int)(2 + ut_rand() % 40);
		ut_write(off, num, many);
		pairs += ut_check_log(263, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_WRITE);
	}
	/* Every write of more than 32 blocks was split by the layer above the
	 * adapter, so there are more pairs than writes. */
	CU_ASSERT(pairs > 200);
	ut_ram_check(UT_ADAPTER_BLOCKS);
	for (k = 0; k < 100; k++) {
		num = 1 + ut_rand() % UT_MAX_IO;
		off = ut_rand() % (UT_ADAPTER_BLOCKS - num + 1);
		ut_read_check(off, num, (k % 2 == 0) ? 0 : (int)(2 + ut_rand() % 40));
		ut_check_log(263, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_READ);
	}
	ut_teardown();
	ut_data_teardown();
}

/* ------------------------------------------------------------------ */
/* 16. boundaries and segments                                          */
/* ------------------------------------------------------------------ */

static void
test_boundaries(void)
{
	uint64_t off, num;
	int k;

	ut_data_setup();
	/* A mandatory boundary of 64 base blocks: the adapter's is 8. */
	ut_base_init(UT_ADAPTER_BLOCKS * 8, UT_TYPES_ALL);
	g_base.optimal_io_boundary = 64;
	g_base.split_on_optimal_io_boundary = 1;
	ut_base_register();
	ut_adapter_open();
	CU_ASSERT(g_ab->bdev.optimal_io_boundary == 8 && g_ab->bdev.split_on_optimal_io_boundary);
	CU_ASSERT(g_ab->bdev.max_rw_size == 0);
	for (k = 0; k < 100; k++) {
		num = 1 + ut_rand() % 100;
		off = ut_rand() % (UT_ADAPTER_BLOCKS - num + 1);
		ut_write(off, num, (int)(ut_rand() % 8));
		ut_check_log(0, 64, 0, 0, 1u << SPDK_BDEV_IO_TYPE_WRITE);
		ut_read_check(off, num, 0);
		ut_check_log(0, 64, 0, 0, 1u << SPDK_BDEV_IO_TYPE_READ);
	}
	ut_ram_check(UT_ADAPTER_BLOCKS);
	ut_teardown();

	/* Segment limits: 6000 bytes per iovec, 8 iovecs per IO (copied; fewer
	 * than 8 is refused at create, DESIGN 3.2). */
	memset(g_shadow, 0x5a, UT_ADAPTER_BLOCKS * UT_ABS);
	ut_base_init(UT_ADAPTER_BLOCKS * 8, UT_TYPES_ALL);
	g_base.max_segment_size = 6000;
	g_base.max_num_segments = 8;
	ut_base_register();
	ut_adapter_open();
	CU_ASSERT(g_ab->bdev.max_segment_size == 6000 && g_ab->bdev.max_num_segments == 8);
	for (k = 0; k < 100; k++) {
		num = 1 + ut_rand() % 64;
		off = ut_rand() % (UT_ADAPTER_BLOCKS - num + 1);
		ut_write(off, num, (int)(ut_rand() % 40));
		ut_check_log(0, 0, 8, 6000, 1u << SPDK_BDEV_IO_TYPE_WRITE);
		ut_read_check(off, num, (int)(ut_rand() % 40));
		ut_check_log(0, 0, 8, 6000, 1u << SPDK_BDEV_IO_TYPE_READ);
	}
	ut_ram_check(UT_ADAPTER_BLOCKS);
	ut_teardown();
	ut_data_teardown();
}

/* ------------------------------------------------------------------ */
/* 17. write zeroes                                                    */
/* ------------------------------------------------------------------ */

static void
test_write_zeroes(void)
{
	struct ut_ev *e;
	int i;

	ut_data_setup();
	/* No native Write Zeroes at the base (the AWS drives): the adapter
	 * does not advertise it, so the layer emulates it above the adapter
	 * with zero-buffer writes, which reach the base one for one. */
	ut_base_init(UT_ADAPTER_BLOCKS * 8 + 3, UT_TYPES_ALL & ~(1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES));
	g_base.required_alignment = 9;
	ut_base_register();
	ut_adapter_open();
	/* The public answer is yes for both (emulation), the native bits no. */
	CU_ASSERT(spdk_bdev_io_type_supported(&g_base, SPDK_BDEV_IO_TYPE_WRITE_ZEROES));
	CU_ASSERT(spdk_bdev_io_type_supported(&g_ab->bdev, SPDK_BDEV_IO_TYPE_WRITE_ZEROES));
	CU_ASSERT((g_base.io_type_supported & (1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES)) == 0);
	CU_ASSERT((g_ab->bdev.io_type_supported & (1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES)) == 0);
	/* The layer set the adapter's limit from its zero buffer:
	 * (1048576 - 511) / 4096 = 255. */
	CU_ASSERT(g_ab->bdev.max_write_zeroes == 255);
	ut_write(100, 600, 0);
	ut_check_log(263, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_WRITE);
	CU_ASSERT(ut_wait(spdk_bdev_write_zeroes_blocks(g_desc, g_ch, 150, 500, ut_io_done, NULL)));
	memset(g_shadow + 150 * UT_ABS, 0, 500 * UT_ABS);
	CU_ASSERT(ut_check_log(263, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_WRITE) >= 500 / 32);
	for (i = 0; i < g_nlog; i++) {
		e = &g_log[i];
		CU_ASSERT(e->type != SPDK_BDEV_IO_TYPE_WRITE_ZEROES);
	}
	ut_ram_check(UT_ADAPTER_BLOCKS);
	ut_read_check(100, 600, 0);
	ut_teardown();

	/* Native Write Zeroes at the base, limit 2047 blocks: the adapter
	 * declares 255 and the base gets Write Zeroes of at most 2040. */
	memset(g_shadow, 0x5a, UT_ADAPTER_BLOCKS * UT_ABS);
	ut_base_init(UT_ADAPTER_BLOCKS * 8, UT_TYPES_ALL);
	g_base.max_write_zeroes = 2047;
	ut_base_register();
	ut_adapter_open();
	CU_ASSERT(g_ab->bdev.max_write_zeroes == 255);
	CU_ASSERT(ut_wait(spdk_bdev_write_zeroes_blocks(g_desc, g_ch, 7, 1500, ut_io_done, NULL)));
	memset(g_shadow + 7 * UT_ABS, 0, 1500 * UT_ABS);
	CU_ASSERT(ut_check_log(2047, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES) == 6);
	ut_ram_check(UT_ADAPTER_BLOCKS);
	ut_teardown();
	ut_data_teardown();
}

/* ------------------------------------------------------------------ */
/* 18. unmap                                                           */
/* ------------------------------------------------------------------ */

static void
test_unmap(void)
{
	ut_data_setup();
	ut_base_init(UT_ADAPTER_BLOCKS * 8 + 7, UT_TYPES_ALL);
	g_base.max_unmap = 100;
	g_base.max_unmap_segments = 2;
	ut_base_register();
	ut_adapter_open();
	CU_ASSERT(g_ab->bdev.max_unmap == 12 && g_ab->bdev.max_unmap_segments == 2);
	ut_write(0, 600, 0);
	ut_check_log(0, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_WRITE);
	/* The layer cuts an Unmap into children of 12 x 2 adapter blocks:
	 * the base gets 192 blocks at most, within its 100 x 2. */
	CU_ASSERT(ut_wait(spdk_bdev_unmap_blocks(g_desc, g_ch, 3, 500, ut_io_done, NULL)));
	memset(g_shadow + 3 * UT_ABS, 0, 500 * UT_ABS);
	CU_ASSERT(ut_check_log(200, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_UNMAP) == 21);
	ut_ram_check(UT_ADAPTER_BLOCKS);
	/* A flush goes down as one flush. */
	CU_ASSERT(ut_wait(spdk_bdev_flush_blocks(g_desc, g_ch, 0, UT_ADAPTER_BLOCKS, ut_io_done,
			  NULL)));
	CU_ASSERT(ut_check_log(0, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_FLUSH) == 1);
	ut_teardown();
	ut_data_teardown();
}

/* ------------------------------------------------------------------ */
/* 19. end                                                             */
/* ------------------------------------------------------------------ */

static void
test_end(void)
{
	uint64_t n = UT_ADAPTER_BLOCKS;

	ut_data_setup();
	ut_base_init(n * 8 + 7, UT_TYPES_ALL);
	g_base.required_alignment = 9;
	ut_base_register();
	ut_adapter_open();
	CU_ASSERT(g_ab->bdev.blockcnt == n);
	/* The last block reads and writes. */
	ut_write(n - 1, 1, 0);
	ut_read_check(n - 1, 1, 0);
	CU_ASSERT(ut_check_log(0, 0, 0, 0, (1u << SPDK_BDEV_IO_TYPE_WRITE) |
			       (1u << SPDK_BDEV_IO_TYPE_READ)) == 2);
	/* Past the end: the layer refuses it, the adapter never sees it. */
	CU_ASSERT(spdk_bdev_writev_blocks(g_desc, g_ch, g_iov, ut_iovs(UT_ABS, 0), n, 1, ut_io_done,
					  NULL) == -EINVAL);
	CU_ASSERT(spdk_bdev_writev_blocks(g_desc, g_ch, g_iov, ut_iovs(2 * UT_ABS, 0), n - 1, 2,
					  ut_io_done, NULL) == -EINVAL);
	CU_ASSERT(spdk_bdev_readv_blocks(g_desc, g_ch, g_iov, ut_iovs(UT_ABS, 0), n, 1, ut_io_done,
					 NULL) == -EINVAL);
	CU_ASSERT(spdk_bdev_write_zeroes_blocks(g_desc, g_ch, n, 1, ut_io_done, NULL) == -EINVAL);
	CU_ASSERT(spdk_bdev_unmap_blocks(g_desc, g_ch, n - 2, 3, ut_io_done, NULL) == -EINVAL);
	poll_threads();
	CU_ASSERT(g_nlog == g_checked && g_io_done == 0);
	/* The whole device written, zeroed and unmapped: the tail stays. */
	ut_write(0, UT_MAX_IO, 0);
	ut_write(UT_MAX_IO, UT_MAX_IO, 0);
	ut_write(2 * UT_MAX_IO, UT_MAX_IO, 0);
	ut_write(3 * UT_MAX_IO, n - 3 * UT_MAX_IO, 0);
	CU_ASSERT(ut_wait(spdk_bdev_write_zeroes_blocks(g_desc, g_ch, 0, n, ut_io_done, NULL)));
	CU_ASSERT(ut_wait(spdk_bdev_unmap_blocks(g_desc, g_ch, 0, n, ut_io_done, NULL)));
	memset(g_shadow, 0, n * UT_ABS);
	ut_check_log(0, 0, 0, 0, UT_TYPES_ALL);
	ut_ram_check(n);
	ut_teardown();
	ut_data_teardown();
}

/* ------------------------------------------------------------------ */
/* 20. reset and removal of the base                                    */
/* ------------------------------------------------------------------ */

static void
test_remove(void)
{
	int unregistered = 0;

	ut_base_init(64 * 8, UT_TYPES_ALL);
	ut_base_register();
	ut_adapter_open();
	/* A reset through the layer reaches the base as one reset. */
	CU_ASSERT(ut_wait(spdk_bdev_reset(g_desc, g_ch, ut_io_done, NULL)));
	CU_ASSERT(ut_check_log(0, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_RESET) == 1);

	/* The base goes: the adapter unregisters itself, its opener gets
	 * REMOVE, and once it closes the adapter goes, closes the base, and
	 * the base's unregister completes. */
	spdk_bdev_unregister(&g_base, ut_unregister_done, &unregistered);
	poll_threads();
	CU_ASSERT(g_removed_event);
	CU_ASSERT(g_ab->base_removed && g_ab->deleting);
	CU_ASSERT(unregistered == 0 && g_base_destructed == 0);
	spdk_put_io_channel(g_ch);
	g_ch = NULL;
	spdk_bdev_close(g_desc);
	g_desc = NULL;
	poll_threads();
	CU_ASSERT(dnv_blk4k_find("a0") == NULL && spdk_bdev_get_by_name("a0") == NULL);
	CU_ASSERT(unregistered == 1 && g_base_destructed == 1);
	CU_ASSERT(spdk_bdev_get_by_name("base") == NULL);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 21. nomem: the thread's io_wait queue under the real layer           */
/* ------------------------------------------------------------------ */

static int g_held_done, g_held_ok;
static int g_t2_runs;
static int g_t2_at;		/* the log's length when T2 ran */
static int g_x1_rc;
static int g_x1_done;
static bool g_x1_ok;
static struct iovec g_x1_iov;

static void
ut_held_done(struct spdk_bdev_io *bio, bool success, void *cb_arg)
{
	g_held_done++;
	g_held_ok += success ? 1 : 0;
	spdk_bdev_free_io(bio);
}

static void
ut_x1_done(struct spdk_bdev_io *bio, bool success, void *cb_arg)
{
	g_x1_done++;
	g_x1_ok = success;
	spdk_bdev_free_io(bio);
}

/* The test's first wait entry: it sends X1, a read of adapter block 5. */
static void
ut_t1(void *arg)
{
	g_x1_iov.iov_base = g_buf + UT_ABS;
	g_x1_iov.iov_len = UT_ABS;
	g_x1_rc = spdk_bdev_readv_blocks(g_desc, g_ch, &g_x1_iov, 1, 5, 1, ut_x1_done, NULL);
}

/* The test's second wait entry: it notes when it ran and sends nothing, so
 * the free that runs it goes on to the next entry. */
static void
ut_t2(void *arg)
{
	g_t2_runs++;
	g_t2_at = g_nlog;
}

static void
test_nomem(void)
{
	struct spdk_bdev_io_wait_entry t1 = {}, t2 = {};
	struct spdk_bdev_mgmt_channel *mch;
	struct iovec iov;
	uint32_t c, k;
	int a1, i;

	ut_data_setup();
	ut_base_init(UT_ADAPTER_BLOCKS * 8, UT_TYPES_ALL);
	ut_base_register();
	ut_adapter_open();
	ut_write(0, 16, 0);
	ut_check_log(0, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_WRITE);
	g_held_done = g_held_ok = g_t2_runs = g_x1_done = 0;
	g_t2_at = -1;
	g_x1_rc = 1;
	g_x1_ok = false;

	/* No spdk_bdev_io from the pool: the thread's cache is all there is.
	 * At rest it holds bdev_io_cache_size of them, an even count. */
	mch = __io_ch_to_bdev_ch(g_ch)->shared_resource->mgmt_ch;
	c = mch->per_thread_cache_count;
	SPDK_CU_ASSERT_FATAL(c > 0 && c % 2 == 0 && c / 2 < UT_HELD_MAX);
	CU_ASSERT(TAILQ_EMPTY(&mch->io_wait_queue));
	MOCK_SET(spdk_mempool_get, NULL);

	/* Reads held at the base, each taking two (the adapter's IO and the
	 * base's), until the cache is empty. */
	g_base_hold = true;
	g_nheld = 0;
	iov.iov_base = g_buf;
	iov.iov_len = UT_ABS;
	for (k = 0; k < c / 2; k++) {
		CU_ASSERT(spdk_bdev_readv_blocks(g_desc, g_ch, &iov, 1, k % 16, 1, ut_held_done,
						 NULL) == 0);
	}
	CU_ASSERT(mch->per_thread_cache_count == 0 && g_nheld == (int)(c / 2));
	CU_ASSERT(ut_check_log(0, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_READ) == (int)(c / 2));
	/* The next read gets -ENOMEM; its caller queues two entries, T1 then
	 * T2, on the thread's io_wait queue. */
	CU_ASSERT(spdk_bdev_readv_blocks(g_desc, g_ch, &iov, 1, 0, 1, ut_held_done,
					 NULL) == -ENOMEM);
	t1.bdev = &g_ab->bdev;
	t1.cb_fn = ut_t1;
	t2.bdev = &g_ab->bdev;
	t2.cb_fn = ut_t2;
	CU_ASSERT(spdk_bdev_queue_io_wait(&g_ab->bdev, g_ch, &t1) == 0);
	CU_ASSERT(spdk_bdev_queue_io_wait(&g_ab->bdev, g_ch, &t2) == 0);

	/*
	 * One held base read completes. Its free runs T1: X1 takes the freed
	 * spdk_bdev_io, which last served the base and holds its bytes of 1,
	 * and reaches the adapter; the adapter's base read finds none (T2
	 * waits), so the adapter queues its entry, which must go behind T2
	 * (DESIGN 4.5, 4.6). The completed read's own free then runs T2, and
	 * after it the adapter's entry, which sends X1's base read once.
	 */
	a1 = g_nlog;
	spdk_bdev_io_complete(g_held[0], SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(g_held_done == 1 && g_held_ok == 1);
	CU_ASSERT(g_x1_rc == 0);
	CU_ASSERT(g_t2_runs == 1);
	CU_ASSERT(g_nlog == a1 + 2);
	CU_ASSERT(g_log[a1].who == 'A' && g_log[a1].off == 5 && g_log[a1].num == 1);
	CU_ASSERT(g_t2_at == a1 + 1);
	CU_ASSERT(g_log[a1 + 1].who == 'B' && g_log[a1 + 1].off == 40 && g_log[a1 + 1].num == 8);
	CU_ASSERT(TAILQ_EMPTY(&mch->io_wait_queue));
	CU_ASSERT(g_nheld == (int)(c / 2) + 1);

	/* Everything completes; every spdk_bdev_io is back in the cache. */
	g_base_hold = false;
	for (i = 1; i < g_nheld; i++) {
		spdk_bdev_io_complete(g_held[i], SPDK_BDEV_IO_STATUS_SUCCESS);
	}
	poll_threads();
	CU_ASSERT(g_held_done == (int)(c / 2) && g_held_ok == (int)(c / 2));
	CU_ASSERT(g_x1_done == 1 && g_x1_ok);
	CU_ASSERT(memcmp(g_buf + UT_ABS, g_shadow + 5 * UT_ABS, UT_ABS) == 0);
	CU_ASSERT(ut_check_log(0, 0, 0, 0, 1u << SPDK_BDEV_IO_TYPE_READ) == 1);
	CU_ASSERT(mch->per_thread_cache_count == c);
	MOCK_CLEAR(spdk_mempool_get);
	CU_ASSERT(dnv_blk4k_stat_get(&g_ab->refused) == 0 && dnv_blk4k_stat_get(&g_ab->errors) == 0);
	g_nheld = 0;
	ut_teardown();
	ut_data_teardown();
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
	suite = CU_add_suite("blk4k_layer", NULL, NULL);
	CU_ADD_TEST(suite, test_rw_split);
	CU_ADD_TEST(suite, test_boundaries);
	CU_ADD_TEST(suite, test_write_zeroes);
	CU_ADD_TEST(suite, test_unmap);
	CU_ADD_TEST(suite, test_end);
	CU_ADD_TEST(suite, test_remove);
	CU_ADD_TEST(suite, test_nomem);

	allocate_threads(1);
	set_thread(0);
	spdk_io_device_register(&g_accel_io_device, ut_accel_ch_create, ut_accel_ch_destroy, 0,
				NULL);
	if (spdk_iobuf_initialize() != 0) {
		fprintf(stderr, "spdk_iobuf_initialize failed\n");
		return 1;
	}
	spdk_bdev_initialize(ut_init_done, NULL);
	poll_threads();
	if (g_init_rc != 0) {
		fprintf(stderr, "spdk_bdev_initialize failed: %d\n", g_init_rc);
		return 1;
	}

	nfail = spdk_ut_run_tests(argc, argv, NULL);

	set_thread(0);
	spdk_bdev_finish(ut_fini_done, NULL);
	spdk_iobuf_finish(ut_fini_done, NULL);
	poll_threads();
	spdk_io_device_unregister(&g_accel_io_device, NULL);
	poll_threads();
	free_threads();
	return nfail;
}
