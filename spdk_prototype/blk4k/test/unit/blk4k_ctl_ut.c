/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of the control side of dnv_blk4k (blk4k/design/DESIGN.md 10,
 * rows 9-14): module/dnv_blk4k.c, module/dnv_blk4k_io.c and
 * module/dnv_blk4k_rpc.c, #included, on SPDK's simulated threads:
 *
 *   thread 0      the app thread: create, the base's events, delete,
 *                 destruct and the RPC handlers run there;
 *   threads 1-3   hold adapter channels (standing in for the bdev layer's)
 *                 and submit IO.
 *
 * The bdev layer is faked (blk4k_ut_fakes.h and below): bases are fake bdevs
 * whose IO the test completes; an adapter is "registered" in a small table;
 * spdk_bdev_unregister only records the call, and the test plays the layer's
 * part afterwards (ut_layer_destruct: put the channels, call destruct;
 * ut_layer_destruct_held: call destruct while one channel is still there, as
 * a deferred put on another thread allows). The base's close checks that no
 * base channel is left (DESIGN 6) and runs on thread 0. JSON-RPC requests are
 * faked; the answers are written with SPDK's JSON library and parsed back.
 *
 * Run with "make unit-run" or "make UT=blk4k_ctl_ut unit-run".
 */
#include "spdk_internal/cunit.h"
#include "spdk_internal/mock.h"
#include "common/lib/ut_multithread.c"

#include "dnv_blk4k.c"
#include "dnv_blk4k_io.c"
#include "dnv_blk4k_rpc.c"

#include "blk4k_ut_fakes.h"

/* ------------------------------------------------------------------ */
/* The bdev layer above the adapter (fakes)                             */
/* ------------------------------------------------------------------ */

static int g_register_rc;
static bool g_register_then_unregister;	/* registered, then unregistered by the layer */
static int g_unregister_calls;
static int g_destruct_done;

/* Test-held adapter channels, one per thread, all of the adapter g_ab. */
static struct dnv_blk4k *g_ab;
static struct spdk_io_channel *g_ach[UT_NTHREADS];

void
spdk_bdev_module_list_add(struct spdk_bdev_module *bdev_module)
{
}

int
spdk_bdev_register(struct spdk_bdev *bdev)
{
	int i;

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	if (g_register_rc != 0 && !g_register_then_unregister) {
		return g_register_rc;
	}
	if (spdk_bdev_get_by_name(bdev->name) != NULL) {
		return -EEXIST;
	}
	for (i = 0; i < OBDEV_MAX; i++) {
		if (g_obdev[i].bdev == NULL) {
			break;
		}
	}
	SPDK_CU_ASSERT_FATAL(i < OBDEV_MAX);
	memset(&g_obdev[i], 0, sizeof(g_obdev[i]));
	g_obdev[i].bdev = bdev;
	if (spdk_uuid_is_null(&bdev->uuid)) {
		spdk_uuid_generate(&bdev->uuid);
	}
	if (g_register_then_unregister) {
		g_obdev[i].unregistering = true;
		return g_register_rc;
	}
	return 0;
}

void
spdk_bdev_unregister(struct spdk_bdev *bdev, spdk_bdev_unregister_cb cb_fn, void *cb_arg)
{
	struct obdev *o = obdev_by_bdev(bdev);

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	SPDK_CU_ASSERT_FATAL(o != NULL);
	CU_ASSERT(!o->unregistering);
	/* The adapter needs no callback: it answers its deletes itself. */
	CU_ASSERT(cb_fn == NULL);
	o->unregistering = true;
	g_unregister_calls++;
}

void
spdk_bdev_destruct_done(struct spdk_bdev *bdev, int bdeverrno)
{
	struct obdev *o = obdev_by_bdev(bdev);

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	CU_ASSERT(bdeverrno == 0);
	SPDK_CU_ASSERT_FATAL(o != NULL);
	o->bdev = NULL;
	g_destruct_done++;
}

/* ------------------------------------------------------------------ */
/* JSON-RPC (fakes)                                                    */
/* ------------------------------------------------------------------ */

struct spdk_jsonrpc_request {
	bool				answered;
	int				code;		/* 0 for a result */
	char				msg[256];
	bool				is_bool;
	bool				bool_val;
	char				out[16384];
	size_t				len;
	struct spdk_json_write_ctx	*w;
};

#define UT_MAX_RPCS 8
static const char *g_rpc_names[UT_MAX_RPCS];
static spdk_rpc_method_handler g_rpc_fns[UT_MAX_RPCS];
static uint32_t g_rpc_masks[UT_MAX_RPCS];
static int g_nrpcs;

/* Runs before main (SPDK_RPC_REGISTER constructors): no CU_ASSERT here. */
void
spdk_rpc_register_method(const char *method, spdk_rpc_method_handler func, uint32_t state_mask)
{
	if (g_nrpcs < UT_MAX_RPCS) {
		g_rpc_names[g_nrpcs] = method;
		g_rpc_fns[g_nrpcs] = func;
		g_rpc_masks[g_nrpcs] = state_mask;
		g_nrpcs++;
	}
}

static int
ut_rpc_write(void *cb_ctx, const void *data, size_t size)
{
	struct spdk_jsonrpc_request *r = cb_ctx;

	SPDK_CU_ASSERT_FATAL(r->len + size < sizeof(r->out));
	memcpy(r->out + r->len, data, size);
	r->len += size;
	r->out[r->len] = '\0';
	return 0;
}

struct spdk_json_write_ctx *
spdk_jsonrpc_begin_result(struct spdk_jsonrpc_request *r)
{
	CU_ASSERT(!r->answered);
	r->w = spdk_json_write_begin(ut_rpc_write, r, 0);
	return r->w;
}

void
spdk_jsonrpc_end_result(struct spdk_jsonrpc_request *r, struct spdk_json_write_ctx *w)
{
	CU_ASSERT(w == r->w);
	CU_ASSERT(spdk_json_write_end(w) == 0);
	r->answered = true;
	r->code = 0;
}

void
spdk_jsonrpc_send_error_response(struct spdk_jsonrpc_request *r, int code, const char *msg)
{
	CU_ASSERT(!r->answered);
	r->answered = true;
	r->code = code;
	snprintf(r->msg, sizeof(r->msg), "%s", msg);
}

void
spdk_jsonrpc_send_bool_response(struct spdk_jsonrpc_request *r, bool value)
{
	CU_ASSERT(!r->answered);
	r->answered = true;
	r->code = 0;
	r->is_bool = true;
	r->bool_val = value;
}

/* Call an RPC handler on thread 0 with params (JSON text or NULL). The
 * request lives until the test frees it. */
static struct spdk_jsonrpc_request *
ut_rpc(const char *method, const char *params)
{
	static struct spdk_json_val vals[256];
	static char buf[4096];
	struct spdk_jsonrpc_request *r;
	void *end = NULL;
	ssize_t n;
	int i;

	r = calloc(1, sizeof(*r));
	SPDK_CU_ASSERT_FATAL(r != NULL);
	for (i = 0; i < g_nrpcs; i++) {
		if (strcmp(g_rpc_names[i], method) == 0) {
			break;
		}
	}
	SPDK_CU_ASSERT_FATAL(i < g_nrpcs);
	set_thread(0);
	if (params == NULL) {
		g_rpc_fns[i](r, NULL);
		return r;
	}
	SPDK_CU_ASSERT_FATAL(strlen(params) < sizeof(buf));
	snprintf(buf, sizeof(buf), "%s", params);
	n = spdk_json_parse(buf, strlen(buf), vals, SPDK_COUNTOF(vals), &end,
			    SPDK_JSON_PARSE_FLAG_DECODE_IN_PLACE);
	SPDK_CU_ASSERT_FATAL(n > 0);
	g_rpc_fns[i](r, vals);
	return r;
}

/* The answer parses as JSON. */
static bool
ut_json_ok(struct spdk_jsonrpc_request *r)
{
	static struct spdk_json_val vals[512];
	static char buf[16384];
	void *end = NULL;

	snprintf(buf, sizeof(buf), "%s", r->out);
	return spdk_json_parse(buf, strlen(buf), vals, SPDK_COUNTOF(vals), &end, 0) > 0;
}

static bool
has(const struct spdk_jsonrpc_request *r, const char *s)
{
	return strstr(r->out, s) != NULL;
}

/* ------------------------------------------------------------------ */
/* Helpers                                                             */
/* ------------------------------------------------------------------ */

struct ut_result {
	int	done;
	int	rc;
	char	msg[DNV_BLK4K_MSG_LEN];
	int	closes_then;	/* closes of g_rbase when the answer came */
};

static struct fake_base *g_rbase;

static void
ut_done(void *cb_arg, int rc, const char *msg)
{
	struct ut_result *r = cb_arg;

	CU_ASSERT(ut_thread() == 0);
	r->done++;
	r->rc = rc;
	r->closes_then = g_rbase != NULL ? g_rbase->closes : -1;
	snprintf(r->msg, sizeof(r->msg), "%s", msg != NULL ? msg : "");
	/* A refusal always says why; a success has no message. */
	CU_ASSERT((rc != 0) == (msg != NULL) || rc == -ENOMEM);
}

static char g_msg[DNV_BLK4K_MSG_LEN];

static struct dnv_blk4k *
ut_create_rc(const char *name, const char *base, int *rc)
{
	struct dnv_blk4k_create_args a = { .name = name, .base = base };
	struct dnv_blk4k *b = NULL;

	set_thread(0);
	g_msg[0] = '\0';
	*rc = dnv_blk4k_create(&a, &b, g_msg, sizeof(g_msg));
	return *rc == 0 ? b : NULL;
}

static struct dnv_blk4k *
ut_create(const char *name, const char *base)
{
	struct dnv_blk4k *b;
	int rc;

	b = ut_create_rc(name, base, &rc);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(b != NULL);
	return b;
}

static void
ut_get_ch(int t)
{
	set_thread(t);
	g_ach[t] = spdk_get_io_channel(g_ab);
	SPDK_CU_ASSERT_FATAL(g_ach[t] != NULL);
}

/* The bdev layer lets go of its channels. */
static void
ut_put_all_ch(void)
{
	int t;

	for (t = 0; t < UT_NTHREADS; t++) {
		if (g_ach[t] != NULL) {
			set_thread(t);
			spdk_put_io_channel(g_ach[t]);
			g_ach[t] = NULL;
		}
	}
}

/* The bdev layer's part after an unregister (or at shutdown): its channels
 * go, then it calls destruct on the app thread. */
static void
ut_layer_destruct(struct dnv_blk4k *b)
{
	if (b == g_ab) {
		ut_put_all_ch();
	}
	poll_threads();
	set_thread(0);
	CU_ASSERT(b->bdev.fn_table->destruct(b->bdev.ctxt) == 1);
	poll_threads();
	if (b == g_ab) {
		g_ab = NULL;
	}
}

/*
 * The same, but the adapter channel of thread t is still alive when the layer
 * calls destruct: a channel's put is deferred to its own thread, so in the
 * real layer destruct can run first. Nothing is closed, answered or freed
 * until that channel goes (ut_put_held).
 */
static void
ut_layer_destruct_held(struct dnv_blk4k *b, int t)
{
	int i;

	SPDK_CU_ASSERT_FATAL(b == g_ab && g_ach[t] != NULL);
	for (i = 0; i < UT_NTHREADS; i++) {
		if (i != t && g_ach[i] != NULL) {
			set_thread(i);
			spdk_put_io_channel(g_ach[i]);
			g_ach[i] = NULL;
		}
	}
	poll_threads();
	set_thread(0);
	CU_ASSERT(b->bdev.fn_table->destruct(b->bdev.ctxt) == 1);
	poll_threads();
}

/* The channel held through ut_layer_destruct_held goes; the adapter with it. */
static void
ut_put_held(int t)
{
	SPDK_CU_ASSERT_FATAL(g_ach[t] != NULL);
	set_thread(t);
	spdk_put_io_channel(g_ach[t]);
	g_ach[t] = NULL;
	poll_threads();
	set_thread(0);
	g_ab = NULL;
}

static struct spdk_bdev_io *
ut_io(int t, int type, uint64_t off, uint64_t num)
{
	struct spdk_bdev_io *b = host_io(&g_ab->bdev, type, off, num);

	host_submit(t, g_ach[t], b);
	return b;
}

static bool
ut_nothing_open(void)
{
	int i;

	for (i = 0; i < g_nfb; i++) {
		if (g_fb[i].opens != 0 || g_fb[i].claim != NULL) {
			return false;
		}
	}
	return true;
}

static void
ut_setup(void)
{
	g_register_rc = 0;
	g_register_then_unregister = false;
	g_unregister_calls = 0;
	g_destruct_done = 0;
	g_ab = NULL;
	g_rbase = NULL;
	memset(g_ach, 0, sizeof(g_ach));
	set_thread(0);
}

static void
ut_teardown(void)
{
	ut_put_all_ch();
	poll_threads();
	CU_ASSERT(TAILQ_EMPTY(&g_blk4ks));
	CU_ASSERT(TAILQ_EMPTY(&g_fios));
	CU_ASSERT(g_nwaits == 0);
	fb_free_all();
	memset(g_obdev, 0, sizeof(g_obdev));
	g_ab = NULL;
}

/* Delete through the API and play the layer; the adapter is gone after. */
static void
ut_delete(struct dnv_blk4k *b)
{
	struct ut_result r = {};

	set_thread(0);
	dnv_blk4k_delete(b->name, ut_done, &r);
	CU_ASSERT(r.done == 0);
	ut_layer_destruct(b);
	CU_ASSERT(r.done == 1 && r.rc == 0);
}

/* ------------------------------------------------------------------ */
/* 9. geometry                                                         */
/* ------------------------------------------------------------------ */

static void
test_geometry(void)
{
	struct fake_base *fb, *fb2;
	struct dnv_blk4k *b, *b2;
	struct dnv_blk4k_create_args a = {};
	struct spdk_uuid uuid, first;
	int t;

	ut_setup();
	/* 16 adapter blocks and a tail of 7 base blocks, every limit set. */
	fb = fb_new("b0", 16 * 8 + 7);
	fb->bdev.write_cache = 1;
	fb->bdev.required_alignment = 9;
	fb->bdev.numa.id_valid = 1;
	fb->bdev.numa.id = 1;
	fb->bdev.max_rw_size = 263;
	fb->bdev.max_unmap = 100;
	fb->bdev.max_unmap_segments = 2;
	fb->bdev.max_write_zeroes = 2047;
	fb->bdev.optimal_io_boundary = 64;
	fb->bdev.split_on_optimal_io_boundary = 1;
	fb->bdev.write_unit_size = 16;
	fb->bdev.split_on_write_unit = 1;
	fb->bdev.max_segment_size = 131072;
	fb->bdev.max_num_segments = 16;
	fb->bdev.preferred_write_granularity = 8;
	fb->bdev.optimal_write_size = 32;
	fb->bdev.preferred_write_alignment = 4;
	fb->bdev.preferred_unmap_granularity = 3;
	fb->bdev.preferred_unmap_alignment = 0;
	fb->bdev.phys_blocklen = 512;
	fb->bdev.max_copy = 64;
	fb->bdev.acwu = 1;
	fb->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_COPY;

	b = ut_create("a0", "b0");
	CU_ASSERT(strcmp(b->bdev.name, "a0") == 0 && strcmp(b->base_name, "b0") == 0);
	CU_ASSERT(b->base == &fb->bdev);
	CU_ASSERT(b->factor == 8);
	CU_ASSERT(b->base_block_size == 512 && b->base_num_blocks == 135);
	CU_ASSERT(b->bdev.blocklen == 4096);
	CU_ASSERT(b->bdev.blockcnt == 16);
	CU_ASSERT(b->bdev.phys_blocklen == 4096);
	CU_ASSERT(b->bdev.write_cache == 1);
	CU_ASSERT(b->bdev.required_alignment == 9);
	CU_ASSERT(b->bdev.numa.id_valid == 1 && b->bdev.numa.id == 1);
	CU_ASSERT(b->bdev.max_rw_size == 32);
	CU_ASSERT(b->bdev.max_unmap == 12 && b->bdev.max_unmap_segments == 2);
	CU_ASSERT(b->bdev.max_write_zeroes == 255);
	CU_ASSERT(b->bdev.optimal_io_boundary == 8 && b->bdev.split_on_optimal_io_boundary == 1);
	CU_ASSERT(b->bdev.write_unit_size == 2 && b->bdev.split_on_write_unit == 1);
	CU_ASSERT(b->bdev.max_segment_size == 131072 && b->bdev.max_num_segments == 16);
	CU_ASSERT(b->bdev.preferred_write_granularity == 1);
	CU_ASSERT(b->bdev.optimal_write_size == 4);
	CU_ASSERT(b->bdev.preferred_write_alignment == 1);
	CU_ASSERT(b->bdev.preferred_unmap_granularity == 0);
	CU_ASSERT(b->bdev.preferred_unmap_alignment == 0);
	CU_ASSERT(b->bdev.max_copy == 0 && b->bdev.acwu == 0);
	CU_ASSERT(b->bdev.reset_io_drain_timeout == 0);
	CU_ASSERT(b->bdev.md_len == 0 && b->bdev.zoned == 0);
	CU_ASSERT(b->bdev.module == &dnv_blk4k_if && b->bdev.ctxt == b);
	CU_ASSERT(strcmp(b->bdev.product_name, "dnv_blk4k") == 0);
	CU_ASSERT(b->bdev.fn_table->io_type_supported(b, SPDK_BDEV_IO_TYPE_WRITE_ZEROES));
	CU_ASSERT(b->bdev.fn_table->io_type_supported(b, SPDK_BDEV_IO_TYPE_FLUSH));
	CU_ASSERT(!b->bdev.fn_table->io_type_supported(b, SPDK_BDEV_IO_TYPE_COPY));
	/* Claimed READ_MANY_WRITE_ONE, opened and claimed on thread 0. */
	CU_ASSERT(fb->claim != NULL && fb->claim_thread == 0 && fb->open_thread == 0);
	CU_ASSERT(fb->writers == 1 && fb->opens == 1);
	CU_ASSERT(dnv_blk4k_find("a0") == b && spdk_bdev_get_by_name("a0") == &b->bdev);
	CU_ASSERT(!spdk_uuid_is_null(&b->bdev.uuid));
	first = b->bdev.uuid;
	/* Channels take base channels; ut_delete puts them before destruct, and
	 * the base is closed on thread 0 (tests 11 and 12 call destruct with a
	 * channel still there). */
	g_ab = b;
	for (t = 1; t < UT_NTHREADS; t++) {
		ut_get_ch(t);
	}
	CU_ASSERT(fb->nch == 3);
	ut_delete(b);
	CU_ASSERT(fb->closes == 1 && fb->close_thread == 0 && fb->nch_at_close == 0);
	CU_ASSERT(ut_nothing_open());

	/* The derived UUID is the same over the same base, another over another
	 * base; a given UUID is taken as it is. */
	b = ut_create("a0", "b0");
	CU_ASSERT(spdk_uuid_compare(&b->bdev.uuid, &first) == 0);
	fb2 = fb_new("b1", 8 * 16);
	b2 = ut_create("a1", "b1");
	CU_ASSERT(spdk_uuid_compare(&b2->bdev.uuid, &first) != 0);
	/* No tail; base limits left 0; a base without native Write Zeroes. */
	CU_ASSERT(b2->bdev.blockcnt == 16 && b2->base_num_blocks == 128);
	CU_ASSERT(b2->bdev.max_rw_size == 0 && b2->bdev.max_unmap == 0);
	CU_ASSERT(b2->bdev.optimal_io_boundary == 0 && b2->bdev.split_on_optimal_io_boundary == 0);
	CU_ASSERT(b2->bdev.write_unit_size == 1 && b2->bdev.split_on_write_unit == 0);
	CU_ASSERT(b2->bdev.write_cache == 0 && b2->bdev.required_alignment == 0);
	ut_delete(b2);
	ut_delete(b);
	spdk_uuid_generate(&uuid);
	a.name = "a2";
	a.base = "b1";
	a.has_uuid = true;
	a.uuid = uuid;
	fb2->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES);
	fb2->bdev.max_write_zeroes = 2047;
	fb2->bdev.write_unit_size = 8;		/* advisory: 1 adapter block */
	fb2->bdev.optimal_io_boundary = 24;	/* advisory: 3 adapter blocks */
	b = NULL;
	CU_ASSERT(dnv_blk4k_create(&a, &b, g_msg, sizeof(g_msg)) == 0);
	SPDK_CU_ASSERT_FATAL(b != NULL);
	CU_ASSERT(spdk_uuid_compare(&b->bdev.uuid, &uuid) == 0);
	CU_ASSERT(b->bdev.max_write_zeroes == 0);
	CU_ASSERT(!b->bdev.fn_table->io_type_supported(b, SPDK_BDEV_IO_TYPE_WRITE_ZEROES));
	CU_ASSERT(b->bdev.write_unit_size == 1 && b->bdev.split_on_write_unit == 0);
	CU_ASSERT(b->bdev.optimal_io_boundary == 3 && b->bdev.split_on_optimal_io_boundary == 0);
	ut_delete(b);
	fb2->bdev.write_unit_size = 4;		/* advisory, not a multiple of 8: 1 */
	b = ut_create("a3", "b1");
	CU_ASSERT(b->bdev.write_unit_size == 1 && b->bdev.split_on_write_unit == 0);
	ut_delete(b);
	CU_ASSERT(g_destruct_done == 5);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 10. refusals                                                         */
/* ------------------------------------------------------------------ */

/* A refused create: the code, a message with needle in it, nothing new
 * registered; with nothing else open, nothing open or claimed at all. */
static void
ut_refuse_open(int want, const char *name, const char *base, const char *needle, bool alone)
{
	struct dnv_blk4k *b;
	int rc;

	b = ut_create_rc(name, base, &rc);
	CU_ASSERT(rc == want);
	CU_ASSERT(b == NULL);
	CU_ASSERT(g_msg[0] != '\0');
	if (needle != NULL) {
		CU_ASSERT(strstr(g_msg, needle) != NULL);
	}
	poll_threads();
	if (alone) {
		CU_ASSERT(ut_nothing_open());
		CU_ASSERT(dnv_blk4k_find(name) == NULL);
	}
}

static void
ut_refuse(int want, const char *name, const char *base, const char *needle)
{
	ut_refuse_open(want, name, base, needle, true);
}

static void
test_refusals(void)
{
	static struct fake_desc other;
	struct fake_base *fb;
	struct dnv_blk4k *b;
	int rc;

	ut_setup();
	fb = fb_new("b0", 64);

	ut_refuse(-EINVAL, "", "b0", "name");				/* no name */
	ut_refuse(-EINVAL, "a0", "", "base");				/* no base */
	ut_refuse(-ENODEV, "a0", "nope", "nope");			/* missing */
	ut_refuse(-EEXIST, "b0", "b0", "exists");			/* a bdev of that name */

	fb->bdev.blocklen = 4096;					/* block sizes */
	ut_refuse(-EINVAL, "a0", "b0", "4096-byte blocks");
	fb->bdev.blocklen = 520;
	ut_refuse(-EINVAL, "a0", "b0", "520-byte blocks");
	fb->bdev.blocklen = 1024;
	ut_refuse(-EINVAL, "a0", "b0", "512-byte");
	fb->bdev.blocklen = 512;
	fb->bdev.md_len = 8;						/* metadata */
	ut_refuse(-EINVAL, "a0", "b0", "metadata");
	fb->bdev.md_len = 0;
	fb->bdev.dif_type = SPDK_DIF_TYPE1;				/* DIF */
	ut_refuse(-EINVAL, "a0", "b0", "DIF");
	fb->bdev.dif_type = SPDK_DIF_DISABLE;
	fb->bdev.zoned = 1;						/* zoned */
	ut_refuse(-EINVAL, "a0", "b0", "zoned");
	fb->bdev.zoned = 0;
	fb->bdev.blockcnt = 7;						/* too small */
	ut_refuse(-EINVAL, "a0", "b0", "less than one block");
	fb->bdev.blockcnt = 64;
	fb->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_WRITE);	/* no native write */
	ut_refuse(-ENOTSUP, "a0", "b0", "write");
	fb->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_WRITE;
	fb->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_READ);	/* no native read */
	ut_refuse(-ENOTSUP, "a0", "b0", "read");
	fb->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_READ;

	/* Limits that cannot be divided by 8 (DESIGN 3.2). */
	fb->bdev.max_rw_size = 7;
	ut_refuse(-EINVAL, "a0", "b0", "per read or write");
	fb->bdev.max_rw_size = 0;
	fb->bdev.optimal_io_boundary = 12;				/* advisory */
	ut_refuse(-EINVAL, "a0", "b0", "boundary of 12");
	fb->bdev.split_on_optimal_io_boundary = 1;			/* and mandatory */
	ut_refuse(-EINVAL, "a0", "b0", "boundary of 12");
	fb->bdev.optimal_io_boundary = 0;
	fb->bdev.split_on_optimal_io_boundary = 0;
	fb->bdev.split_on_write_unit = 1;
	fb->bdev.write_unit_size = 1;
	ut_refuse(-EINVAL, "a0", "b0", "write unit of 1");
	fb->bdev.write_unit_size = 4;
	ut_refuse(-EINVAL, "a0", "b0", "write unit of 4");
	fb->bdev.write_unit_size = 12;
	ut_refuse(-EINVAL, "a0", "b0", "write unit of 12");
	fb->bdev.split_on_write_unit = 0;
	fb->bdev.write_unit_size = 1;
	fb->bdev.max_unmap = 4;
	fb->bdev.max_unmap_segments = 1;
	ut_refuse(-EINVAL, "a0", "b0", "unmaps");
	fb->bdev.max_unmap_segments = 0;				/* no split: taken */
	b = ut_create("a0", "b0");
	CU_ASSERT(b->bdev.max_unmap == 0 && b->bdev.max_unmap_segments == 0);
	ut_delete(b);
	/* Not native (bdev_nvme reports a drive's Unmap limits even without
	 * Dataset Management): taken, and the adapter declares none. */
	fb->bdev.max_unmap_segments = 1;
	fb->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_UNMAP);
	b = ut_create("a0", "b0");
	CU_ASSERT(b->bdev.max_unmap == 0 && b->bdev.max_unmap_segments == 0);
	CU_ASSERT(!b->bdev.fn_table->io_type_supported(b, SPDK_BDEV_IO_TYPE_UNMAP));
	ut_delete(b);
	fb->bdev.max_unmap = 16;					/* not native, divisible: none */
	b = ut_create("a0", "b0");
	CU_ASSERT(b->bdev.max_unmap == 0 && b->bdev.max_unmap_segments == 0);
	ut_delete(b);
	fb->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_UNMAP;
	b = ut_create("a0", "b0");					/* native: scaled */
	CU_ASSERT(b->bdev.max_unmap == 2 && b->bdev.max_unmap_segments == 1);
	ut_delete(b);
	fb->bdev.max_unmap_segments = 0;
	fb->bdev.max_unmap = 0;
	fb->bdev.max_write_zeroes = 3;					/* native */
	ut_refuse(-EINVAL, "a0", "b0", "zeroes");
	fb->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES);	/* not native: taken */
	b = ut_create("a0", "b0");
	CU_ASSERT(b->bdev.max_write_zeroes == 0);
	ut_delete(b);
	fb->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES;
	fb->bdev.max_write_zeroes = 0;
	/* The message names the count that applies and the segment size. */
	fb->bdev.max_segment_size = 100;
	fb->bdev.max_num_segments = 8;
	ut_refuse(-EINVAL, "a0", "b0", "b0 takes at most 8 segments of at most 100 bytes per IO, "
		  "800 bytes: less than one 4096-byte block");
	fb->bdev.max_num_segments = 0;					/* 32 x 100 bytes */
	ut_refuse(-EINVAL, "a0", "b0", "b0 takes at most 32 segments (the bdev layer's limit per "
		  "split IO) of at most 100 bytes per IO, 3200 bytes: less than one 4096-byte block");
	fb->bdev.max_num_segments = 64;					/* the layer's 32 again */
	ut_refuse(-EINVAL, "a0", "b0", "b0 takes at most 32 segments (the bdev layer's limit per "
		  "split IO) of at most 100 bytes per IO, 3200 bytes");
	fb->bdev.max_num_segments = 0;
	fb->bdev.max_segment_size = 128;				/* 32 x 128 = 4096: taken */
	b = ut_create("a0", "b0");
	ut_delete(b);
	fb->bdev.max_segment_size = 0;
	fb->bdev.max_num_segments = 7;					/* 7 iovecs of 512 bytes */
	ut_refuse(-EINVAL, "a0", "b0", "b0 takes at most 7 segments per IO: a 4096-byte block of "
		  "512-byte iovecs needs 8");
	fb->bdev.max_segment_size = 131072;
	ut_refuse(-EINVAL, "a0", "b0", "b0 takes at most 7 segments of at most 131072 bytes per IO: "
		  "a 4096-byte block of 512-byte iovecs needs 8");
	fb->bdev.max_num_segments = 8;					/* taken */
	b = ut_create("a0", "b0");
	CU_ASSERT(b->bdev.max_num_segments == 8 && b->bdev.max_segment_size == 131072);
	ut_delete(b);
	fb->bdev.max_segment_size = 0;
	fb->bdev.max_num_segments = 0;

	/* Claimed elsewhere, or open for writing elsewhere: SPDK's -EPERM. */
	fb->claim = &other;
	b = ut_create_rc("a0", "b0", &rc);
	CU_ASSERT(rc == -EPERM && b == NULL);
	fb->claim = NULL;
	CU_ASSERT(ut_nothing_open());
	fb->writers = 1;
	ut_refuse(-EPERM, "a0", "b0", "claim");
	fb->writers = 0;

	/* An adapter as the base: claimed by the new one, refused for its
	 * 4096-byte blocks, released. */
	b = ut_create("a0", "b0");
	ut_refuse_open(-EINVAL, "a1", "a0", "4096-byte blocks", false);
	CU_ASSERT(obdev_by_bdev(&b->bdev)->claim == NULL && obdev_by_bdev(&b->bdev)->opens == 0);
	CU_ASSERT(dnv_blk4k_find("a1") == NULL);
	/* A second adapter over the same base: the claim refuses it. */
	ut_refuse_open(-EPERM, "a1", "b0", NULL, false);
	CU_ASSERT(fb->claim != NULL && fb->opens == 1 && dnv_blk4k_find("a1") == NULL);
	/* The name of an adapter is taken too. */
	ut_refuse_open(-EEXIST, "a0", "b0", "exists", false);
	CU_ASSERT(dnv_blk4k_find("a0") == b);
	ut_delete(b);
	CU_ASSERT(ut_nothing_open());

	/* Registration refused: everything closed. */
	g_register_rc = -ENOMEM;
	ut_refuse(-ENOMEM, "a0", "b0", "register");
	/* Registered, then unregistered by the layer: its destruct tears down. */
	g_register_then_unregister = true;
	b = ut_create_rc("a0", "b0", &rc);
	CU_ASSERT(rc == -ENOMEM && b == NULL);
	b = dnv_blk4k_find("a0");
	SPDK_CU_ASSERT_FATAL(b != NULL);
	CU_ASSERT(b->deleting);
	g_register_rc = 0;
	g_register_then_unregister = false;
	ut_layer_destruct(b);
	CU_ASSERT(dnv_blk4k_find("a0") == NULL);
	CU_ASSERT(ut_nothing_open());
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 11. remove                                                          */
/* ------------------------------------------------------------------ */

static void
test_remove(void)
{
	struct spdk_bdev_io *w1, *w2, *r;
	struct fake_base *fb;
	struct fake_io *f;

	ut_setup();
	fb = fb_new("b0", 8 * 32);
	g_ab = ut_create("a0", "b0");
	ut_get_ch(1);
	ut_get_ch(2);
	w1 = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	w2 = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 31, 1);
	CU_ASSERT(g_nfios == 2);

	/* REMOVE comes by message on thread 0: one unregister. */
	fb_remove(fb);
	CU_ASSERT(g_unregister_calls == 0);
	poll_threads();
	CU_ASSERT(g_unregister_calls == 1);
	CU_ASSERT(g_ab->base_removed && g_ab->deleting);
	CU_ASSERT(strcmp(dnv_blk4k_state_str(g_ab), "deleting") == 0);
	CU_ASSERT(fb->closes == 0);
	/* A second REMOVE changes nothing. */
	fb->removing = false;
	fb_remove(fb);
	poll_threads();
	CU_ASSERT(g_unregister_calls == 1);
	/* RESIZE is ignored. */
	fb_event(fb, SPDK_BDEV_EVENT_RESIZE);
	set_thread(0);
	CU_ASSERT(g_unregister_calls == 1);

	/* IO already sent ends with the base's own status. */
	fio_complete(fio_find(fb, -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC,
		     SPDK_NVME_SC_INTERNAL_DEVICE_ERROR);
	CU_ASSERT(host_of(w1)->status == SPDK_BDEV_IO_STATUS_NVME_ERROR);
	CU_ASSERT(w1->internal.error.nvme.sc == SPDK_NVME_SC_INTERNAL_DEVICE_ERROR);
	/* New IO is still passed down until the openers close (DESIGN 5). */
	r = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 3, 1);
	f = fio_find(fb, FOP_READ);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 24 && f->num == 8);
	fio_ok(fio_find(fb, FOP_WRITE));
	CU_ASSERT(host_of(w2)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	fio_complete(f, SPDK_BDEV_IO_STATUS_AIO_ERROR, -ENXIO, 0);
	CU_ASSERT(host_of(r)->status == SPDK_BDEV_IO_STATUS_AIO_ERROR);
	CU_ASSERT(r->internal.error.aio_result == -ENXIO);
	CU_ASSERT(dnv_blk4k_stat_get(&g_ab->errors) == 2);
	free(w1);
	free(w2);
	free(r);

	/* The layer calls destruct while the channel of thread 2 is still
	 * there: the base stays open, the adapter stays, until it goes. Then
	 * the base is closed on thread 0 with no base channel left, never
	 * unregistered by the adapter. */
	CU_ASSERT(fb->closes == 0 && fb->nch == 2);
	ut_layer_destruct_held(g_ab, 2);
	CU_ASSERT(fb->closes == 0 && fb->nch == 1 && fb->opens == 1);
	CU_ASSERT(g_destruct_done == 0 && dnv_blk4k_find("a0") == g_ab);
	ut_put_held(2);
	CU_ASSERT(fb->closes == 1 && fb->close_thread == 0 && fb->nch_at_close == 0);
	CU_ASSERT(g_destruct_done == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_blk4ks));
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 12. delete                                                          */
/* ------------------------------------------------------------------ */

static void
test_delete(void)
{
	struct ut_result r1 = {}, r2 = {}, r3 = {};
	struct fake_base *fb, *fb1;
	struct dnv_blk4k *b;
	struct obdev *o;

	ut_setup();
	fb = fb_new("b0", 64);
	fb1 = fb_new("b1", 64);
	g_rbase = fb;

	/* An unknown name. */
	set_thread(0);
	dnv_blk4k_delete("nosuch", ut_done, &r1);
	CU_ASSERT(r1.done == 1 && r1.rc == -ENODEV && strstr(r1.msg, "nosuch") != NULL);
	memset(&r1, 0, sizeof(r1));

	/* Claimed (a store on it): -EBUSY, nothing changes. */
	g_ab = ut_create("a0", "b0");
	ut_get_ch(1);
	o = obdev_by_bdev(&g_ab->bdev);
	o->claimed = true;
	set_thread(0);
	dnv_blk4k_delete("a0", ut_done, &r1);
	CU_ASSERT(r1.done == 1 && r1.rc == -EBUSY && strstr(r1.msg, "claimed") != NULL);
	CU_ASSERT(g_unregister_calls == 0 && !g_ab->deleting && fb->claim != NULL);
	CU_ASSERT(o->opens == 0);
	o->claimed = false;
	memset(&r1, 0, sizeof(r1));

	/* Delete: unregister; a second delete waits for the same end; both are
	 * answered after the base is closed, by destruct. */
	set_thread(0);
	dnv_blk4k_delete("a0", ut_done, &r1);
	CU_ASSERT(r1.done == 0 && g_unregister_calls == 1 && g_ab->deleting);
	set_thread(0);
	dnv_blk4k_delete("a0", ut_done, &r2);
	CU_ASSERT(r2.done == 0 && g_unregister_calls == 1);
	poll_threads();
	CU_ASSERT(r1.done == 0 && fb->closes == 0);
	/* Destruct while the channel of thread 1 is still there: no answer and
	 * no close until it goes. */
	ut_layer_destruct_held(g_ab, 1);
	CU_ASSERT(r1.done == 0 && r2.done == 0 && fb->closes == 0 && fb->nch == 1);
	ut_put_held(1);
	CU_ASSERT(r1.done == 1 && r1.rc == 0 && r1.closes_then == 1);
	CU_ASSERT(r2.done == 1 && r2.rc == 0);
	CU_ASSERT(fb->close_thread == 0 && fb->nch_at_close == 0);
	CU_ASSERT(dnv_blk4k_find("a0") == NULL);
	memset(&r1, 0, sizeof(r1));
	memset(&r2, 0, sizeof(r2));

	/* A delete after a REMOVE of the base waits too, no second unregister. */
	g_rbase = fb1;
	b = ut_create("a1", "b1");
	fb_remove(fb1);
	poll_threads();
	CU_ASSERT(g_unregister_calls == 2);
	set_thread(0);
	dnv_blk4k_delete("a1", ut_done, &r1);
	CU_ASSERT(r1.done == 0 && g_unregister_calls == 2);
	ut_layer_destruct(b);
	CU_ASSERT(r1.done == 1 && r1.rc == 0 && r1.closes_then == 1);
	fb1->removing = false;

	/* The layer unregisters it already (at shutdown): the delete waits,
	 * no unregister of its own. */
	g_rbase = fb;
	b = ut_create("a2", "b0");
	obdev_by_bdev(&b->bdev)->unregistering = true;
	set_thread(0);
	dnv_blk4k_delete("a2", ut_done, &r2);
	CU_ASSERT(r2.done == 0 && g_unregister_calls == 2 && b->deleting);
	ut_layer_destruct(b);
	CU_ASSERT(r2.done == 1 && r2.rc == 0);

	/* Destruct at shutdown with no delete. */
	b = ut_create("a3", "b0");
	ut_layer_destruct(b);
	CU_ASSERT(dnv_blk4k_find("a3") == NULL && r3.done == 0);
	CU_ASSERT(g_destruct_done == 4);
	CU_ASSERT(ut_nothing_open());
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 13. status                                                          */
/* ------------------------------------------------------------------ */

static void
test_status(void)
{
	struct spdk_jsonrpc_request *r;
	struct spdk_json_write_ctx *w;
	struct spdk_bdev_io *io;
	struct fake_base *fb;
	struct dnv_blk4k *b1;

	ut_setup();
	fb = fb_new("b0", 8 * 1024 + 5);
	fb_new("b1", 8 * 16);
	r = ut_rpc("dnv_blk4k_create", "{\"name\": \"a0\", \"base\": \"b0\", "
		   "\"uuid\": \"7f3c2a1e-5b4d-4c3e-9a2b-1c0d9e8f7a6b\"}");
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r));
	CU_ASSERT(has(r, "{\"name\":\"a0\",\"uuid\":\"7f3c2a1e-5b4d-4c3e-9a2b-1c0d9e8f7a6b\","
		      "\"state\":\"online\",\"base\":\"b0\",\"base_removed\":false,"
		      "\"base_block_size\":512,\"base_num_blocks\":8197,\"factor\":8,"
		      "\"block_size\":4096,\"num_blocks\":1024,\"unused_bytes\":2560,"
		      "\"errors\":0,\"refused\":0}"));
	free(r);
	g_ab = dnv_blk4k_find("a0");
	SPDK_CU_ASSERT_FATAL(g_ab != NULL);
	b1 = ut_create("a1", "b1");

	/* An error from the base and a refused IO are counted. */
	ut_get_ch(1);
	io = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fio_complete(fio_find(fb, -1), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	free(io);
	io = ut_io(1, SPDK_BDEV_IO_TYPE_COPY, 0, 1);
	free(io);

	/* dnv_blk4k_get: every adapter in create order, or the one named. */
	r = ut_rpc("dnv_blk4k_get", NULL);
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r));
	CU_ASSERT(r->out[0] == '[' && strstr(r->out, "\"a0\"") < strstr(r->out, "\"a1\""));
	CU_ASSERT(has(r, "\"errors\":1,\"refused\":1}"));
	CU_ASSERT(has(r, "\"name\":\"a1\""));
	free(r);
	r = ut_rpc("dnv_blk4k_get", "{\"name\": \"a1\"}");
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r));
	CU_ASSERT(!has(r, "\"a0\"") && has(r, "\"num_blocks\":16,\"unused_bytes\":0,"));
	free(r);
	r = ut_rpc("dnv_blk4k_get", "{}");
	CU_ASSERT(r->answered && r->code == 0 && has(r, "\"a0\"") && has(r, "\"a1\""));
	free(r);

	/* bdev_get_bdevs shows the same object under driver_specific. */
	r = calloc(1, sizeof(*r));
	SPDK_CU_ASSERT_FATAL(r != NULL);
	w = spdk_jsonrpc_begin_result(r);
	spdk_json_write_object_begin(w);
	CU_ASSERT(g_ab->bdev.fn_table->dump_info_json(g_ab, w) == 0);
	spdk_json_write_object_end(w);
	spdk_jsonrpc_end_result(r, w);
	CU_ASSERT(ut_json_ok(r));
	CU_ASSERT(has(r, "{\"dnv_blk4k\":{\"name\":\"a0\","));
	CU_ASSERT(has(r, "\"base_block_size\":512,") && has(r, "\"factor\":8,"));
	free(r);
	/* Nothing in the saved configuration. */
	r = calloc(1, sizeof(*r));
	SPDK_CU_ASSERT_FATAL(r != NULL);
	w = spdk_jsonrpc_begin_result(r);
	g_ab->bdev.fn_table->write_config_json(&g_ab->bdev, w);
	spdk_jsonrpc_end_result(r, w);
	CU_ASSERT(r->len == 0);
	free(r);

	/* After a REMOVE of the base: deleting, base_removed. */
	fb_remove(fb);
	poll_threads();
	r = ut_rpc("dnv_blk4k_get", "{\"name\": \"a0\"}");
	CU_ASSERT(has(r, "\"state\":\"deleting\",\"base\":\"b0\",\"base_removed\":true,"));
	free(r);
	ut_layer_destruct(g_ab);
	fb->removing = false;
	ut_delete(b1);
	r = ut_rpc("dnv_blk4k_get", NULL);
	CU_ASSERT(r->answered && r->code == 0 && strcmp(r->out, "[]") == 0);
	free(r);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 14. RPCs: registration, parameters, error codes                      */
/* ------------------------------------------------------------------ */

static void
test_rpc(void)
{
	static const char *const methods[] = {
		"dnv_blk4k_create", "dnv_blk4k_delete", "dnv_blk4k_get",
	};
	struct spdk_jsonrpc_request *r;
	struct fake_base *fb, *big;
	uint32_t i;
	int k;

	ut_setup();
	/* Three runtime RPCs (check-app counts the same). */
	CU_ASSERT(g_nrpcs == 3);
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

	fb = fb_new("b0", 64);
	big = fb_new("b4k", 64);
	big->bdev.blocklen = 4096;
	r = ut_rpc("dnv_blk4k_create", "{\"name\": \"a0\", \"base\": \"b0\"}");
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r) && has(r, "\"num_blocks\":8,"));
	free(r);
	g_ab = dnv_blk4k_find("a0");
	SPDK_CU_ASSERT_FATAL(g_ab != NULL);
	CU_ASSERT(fb->claim != NULL);

	/* Parameters that do not decode. */
	r = ut_rpc("dnv_blk4k_create", "{\"name\": \"a1\"}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_blk4k_create", "{\"base\": \"b0\"}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_blk4k_create", "{\"name\": \"a1\", \"base\": 7}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_blk4k_create", "{\"name\": \"a1\", \"base\": \"b0\", \"uuid\": \"x\"}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_blk4k_create", "{\"name\": \"a1\", \"base\": \"b0\", \"extra\": 1}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_blk4k_create", NULL);
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_blk4k_delete", "{}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_blk4k_delete", NULL);
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_blk4k_get", "{\"name\": 5}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);

	/* The module's errors, as negative errno codes with a message. */
	r = ut_rpc("dnv_blk4k_create", "{\"name\": \"a1\", \"base\": \"nope\"}");
	CU_ASSERT(r->answered && r->code == -ENODEV && strstr(r->msg, "nope") != NULL);
	free(r);
	r = ut_rpc("dnv_blk4k_create", "{\"name\": \"a1\", \"base\": \"b4k\"}");
	CU_ASSERT(r->answered && r->code == -EINVAL && strstr(r->msg, "512-byte") != NULL);
	free(r);
	r = ut_rpc("dnv_blk4k_create", "{\"name\": \"a0\", \"base\": \"b4k\"}");
	CU_ASSERT(r->answered && r->code == -EEXIST);
	free(r);
	r = ut_rpc("dnv_blk4k_create", "{\"name\": \"a1\", \"base\": \"b0\"}");
	CU_ASSERT(r->answered && r->code == -EPERM);
	free(r);
	r = ut_rpc("dnv_blk4k_delete", "{\"name\": \"nosuch\"}");
	CU_ASSERT(r->answered && r->code == -ENODEV && strstr(r->msg, "nosuch") != NULL);
	free(r);
	r = ut_rpc("dnv_blk4k_get", "{\"name\": \"nosuch\"}");
	CU_ASSERT(r->answered && r->code == -ENODEV);
	free(r);
	obdev_by_bdev(&g_ab->bdev)->claimed = true;
	r = ut_rpc("dnv_blk4k_delete", "{\"name\": \"a0\"}");
	CU_ASSERT(r->answered && r->code == -EBUSY && strstr(r->msg, "claimed") != NULL);
	free(r);
	obdev_by_bdev(&g_ab->bdev)->claimed = false;

	/* Delete through the RPC: true once destructed; then gone. */
	r = ut_rpc("dnv_blk4k_delete", "{\"name\": \"a0\"}");
	CU_ASSERT(!r->answered);
	ut_layer_destruct(dnv_blk4k_find("a0"));
	CU_ASSERT(r->answered && r->is_bool && r->bool_val);
	free(r);
	r = ut_rpc("dnv_blk4k_get", "{\"name\": \"a0\"}");
	CU_ASSERT(r->answered && r->code == -ENODEV);
	free(r);
	CU_ASSERT(ut_nothing_open());
	ut_teardown();
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;

	CU_initialize_registry();
	suite = CU_add_suite("blk4k_ctl", NULL, NULL);
	CU_ADD_TEST(suite, test_geometry);
	CU_ADD_TEST(suite, test_refusals);
	CU_ADD_TEST(suite, test_remove);
	CU_ADD_TEST(suite, test_delete);
	CU_ADD_TEST(suite, test_status);
	CU_ADD_TEST(suite, test_rpc);

	allocate_threads(UT_NTHREADS);
	set_thread(0);
	nfail = spdk_ut_run_tests(argc, argv, NULL);
	set_thread(0);
	poll_threads();
	free_threads();
	return nfail;
}
