/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of the control side of dnv_concat (concat/design/DESIGN.md 10,
 * rows 2 and 9-15, and the RPCs of 9): module/dnv_concat.c,
 * module/dnv_concat_io.c and module/dnv_concat_rpc.c, #included, on SPDK's
 * simulated threads:
 *
 *   thread 0      the app thread: create, append, removal, delete, destruct
 *                 and the RPC handlers run there;
 *   threads 1-3   hold concat channels (standing in for the bdev layer's)
 *                 and submit IO.
 *
 * The bdev layer is faked (concat_ut_fakes.h and below): members are fake
 * bdevs whose IO the test completes; a concat is "registered" in a small
 * table; spdk_bdev_unregister only records the call, and the test plays the
 * layer's part afterwards (ut_layer_destruct: put the channels, call
 * destruct). The notify fake checks that every channel already holds the
 * new member (DESIGN 3.2); the close fake that no concat channel still
 * alive holds the member (3.4), the test's own and those whose destroy is
 * pending alike, and that it runs on thread 0. JSON-RPC requests are faked;
 * the answers are written with SPDK's JSON library and parsed back.
 *
 * Run with "make unit-run" or "make UT=concat_ctl_ut unit-run".
 */
#include "spdk_internal/cunit.h"
#include "spdk_internal/mock.h"
#include "spdk_internal/thread.h"
#include "common/lib/ut_multithread.c"

#include "dnv_concat.c"
#include "dnv_concat_io.c"
#include "dnv_concat_rpc.c"

#include "concat_ut_fakes.h"

#define A8	(8u * UT_BS)	/* alignment of 8 blocks, in bytes */

/* ------------------------------------------------------------------ */
/* The bdev layer above the concat (fakes)                              */
/* ------------------------------------------------------------------ */

static int g_register_rc;
static bool g_register_then_unregister;	/* registered, then unregistered by the layer */
static spdk_bdev_unregister_cb g_unreg_cb;
static void *g_unreg_arg;
static int g_unregister_calls;
static int g_destruct_done;
static uint64_t g_destruct_done_seq;
static int g_notify_calls;

/* Test-held concat channels, one per thread, all of the concat g_cc. */
static struct dnv_concat *g_cc;
static struct spdk_io_channel *g_cch[UT_NTHREADS];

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
	o->unregistering = true;
	g_unreg_cb = cb_fn;
	g_unreg_arg = cb_arg;
	g_unregister_calls++;
}

void
spdk_bdev_destruct_done(struct spdk_bdev *bdev, int bdeverrno)
{
	struct obdev *o = obdev_by_bdev(bdev);
	spdk_bdev_unregister_cb cb = g_unreg_cb;

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	CU_ASSERT(bdeverrno == 0);
	SPDK_CU_ASSERT_FATAL(o != NULL);
	o->bdev = NULL;
	g_destruct_done++;
	g_destruct_done_seq = ++g_seq;
	g_unreg_cb = NULL;
	if (cb != NULL) {
		cb(g_unreg_arg, bdeverrno);
	}
}

static struct dnv_concat_channel *
cch(int t)
{
	return spdk_io_channel_get_ctx(g_cch[t]);
}

int
spdk_bdev_notify_blockcnt_change(struct spdk_bdev *bdev, uint64_t size)
{
	struct dnv_concat *c = bdev->ctxt;
	uint32_t n = dnv_concat_count(c);
	int t;

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	/* DESIGN 5.7: never after a destruct. */
	CU_ASSERT(!c->destructing);
	CU_ASSERT(size > bdev->blockcnt);
	CU_ASSERT(dnv_concat_mstate(&c->members[n - 1]) == DNV_CONCAT_PRESENT);
	/* DESIGN 3.2: every channel already holds the new member. */
	if (c == g_cc) {
		for (t = 0; t < UT_NTHREADS; t++) {
			if (g_cch[t] != NULL) {
				CU_ASSERT(cch(t)->m[n - 1].ch != NULL);
			}
		}
	}
	g_notify_calls++;
	bdev->blockcnt = size;
	return 0;
}

/* DESIGN 3.4: a member is closed on the app thread, only once no channel
 * of its concat holds it. Every concat channel still alive on any thread
 * is checked: those the test holds, and those it has put whose destroy
 * has not run yet (in SPDK the bdev layer's channels may still be going
 * when it calls destruct). */
static void
ut_close_hook(struct fake_desc *d)
{
	struct dnv_concat_member *m = d->ctx;
	struct dnv_concat_channel *cc;
	struct spdk_io_channel *ch;
	uint32_t t;

	CU_ASSERT(ut_thread() == 0);
	if (m == NULL) {
		return;
	}
	for (t = 0; t < g_ut_num_threads; t++) {
		for (ch = spdk_thread_get_first_io_channel(g_ut_threads[t].thread); ch != NULL;
		     ch = spdk_thread_get_next_io_channel(ch)) {
			if (spdk_io_channel_get_io_device(ch) != m->c) {
				continue;
			}
			cc = spdk_io_channel_get_ctx(ch);
			CU_ASSERT(cc->m[m->index].ch == NULL);
			CU_ASSERT(cc->m[m->index].inflight == 0);
		}
	}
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
	char				out[65536];
	size_t				len;
	struct spdk_json_write_ctx	*w;
};

#define UT_MAX_RPCS 16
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
	static struct spdk_json_val vals[2048];
	static char buf[32768];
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
	static struct spdk_json_val vals[4096];
	static char buf[65536];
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
	int			done;
	int			rc;
	struct dnv_concat	*c;
	char			msg[DNV_CONCAT_MSG_LEN];
	uint64_t		seq;
	uint64_t		blockcnt;	/* the concat's size when answered */
};

static void
ut_done(void *cb_arg, struct dnv_concat *c, int rc, const char *msg)
{
	struct ut_result *r = cb_arg;

	CU_ASSERT(ut_thread() == 0);
	r->done++;
	r->rc = rc;
	r->c = c;
	r->seq = ++g_seq;
	r->blockcnt = c != NULL ? c->bdev.blockcnt : 0;
	snprintf(r->msg, sizeof(r->msg), "%s", msg != NULL ? msg : "");
	/* A failure always says why; a success has no message. */
	CU_ASSERT((rc != 0) == (msg != NULL) || rc == -ENOMEM);
}

static char g_msg[DNV_CONCAT_MSG_LEN];

static struct dnv_concat *
ut_create_names(const char *name, uint32_t n, const char *const *names, uint64_t align, int *rc)
{
	struct dnv_concat_create_args a = {
		.name = name,
		.members = names,
		.nmembers = n,
		.alignment = align,
	};
	struct dnv_concat *c = NULL;

	set_thread(0);
	g_msg[0] = '\0';
	*rc = dnv_concat_create(&a, &c, g_msg, sizeof(g_msg));
	return *rc == 0 ? c : NULL;
}

static struct dnv_concat *
ut_create(const char *name, uint32_t n, struct fake_member **fms, uint64_t align)
{
	const char *names[DNV_CONCAT_MAX_MEMBERS + 1];
	struct dnv_concat *c;
	uint32_t i;
	int rc;

	for (i = 0; i < n; i++) {
		names[i] = fms[i]->name;
	}
	c = ut_create_names(name, n, names, align, &rc);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(c != NULL);
	return c;
}

static void
ut_get_ch(int t)
{
	set_thread(t);
	g_cch[t] = spdk_get_io_channel(g_cc);
	SPDK_CU_ASSERT_FATAL(g_cch[t] != NULL);
}

/* The bdev layer lets go of its channels. */
static void
ut_put_all_ch(void)
{
	int t;

	for (t = 0; t < UT_NTHREADS; t++) {
		if (g_cch[t] != NULL) {
			set_thread(t);
			spdk_put_io_channel(g_cch[t]);
			g_cch[t] = NULL;
		}
	}
}

/* The bdev layer's part after an unregister (or at shutdown): its channels
 * go, then it calls destruct on the app thread. */
static void
ut_layer_destruct(struct dnv_concat *c)
{
	if (c == g_cc) {
		ut_put_all_ch();
	}
	poll_threads();
	set_thread(0);
	CU_ASSERT(c->bdev.fn_table->destruct(c->bdev.ctxt) == 1);
}

static struct spdk_bdev_io *
ut_io(int t, int type, uint64_t off, uint64_t num)
{
	struct spdk_bdev_io *b = host_io(&g_cc->bdev, type, off, num);

	host_submit(t, g_cch[t], b);
	return b;
}

/* Delete through the API and play the layer; the concat is gone after. */
static void
ut_delete(struct dnv_concat *c)
{
	struct ut_result r = {};

	set_thread(0);
	dnv_concat_delete(c->name, ut_done, &r);
	CU_ASSERT(r.done == 0);
	ut_layer_destruct(c);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0 && r.c == NULL);
	if (c == g_cc) {
		g_cc = NULL;
	}
}

static bool
ut_nothing_open(void)
{
	int i;

	for (i = 0; i < g_nfm; i++) {
		if (g_fm[i].opens != 0 || g_fm[i].claim != NULL) {
			return false;
		}
	}
	return true;
}

static void
ut_setup(void)
{
	g_close_hook = ut_close_hook;
	g_register_rc = 0;
	g_register_then_unregister = false;
	g_unregister_calls = 0;
	g_destruct_done = 0;
	g_notify_calls = 0;
	g_cc = NULL;
	memset(g_cch, 0, sizeof(g_cch));
	set_thread(0);
}

static void
ut_teardown(void)
{
	ut_put_all_ch();
	poll_threads();
	CU_ASSERT(TAILQ_EMPTY(&g_concats));
	CU_ASSERT(TAILQ_EMPTY(&g_fios));
	CU_ASSERT(g_nwaits == 0);
	fm_free_all();
	memset(g_obdev, 0, sizeof(g_obdev));
	g_cc = NULL;
}

/* ------------------------------------------------------------------ */
/* 2. create, and its refusals                                          */
/* ------------------------------------------------------------------ */

static void
ut_refuse(int want, const char *name, uint32_t n, const char *const *names, uint64_t align)
{
	struct dnv_concat *c;
	int rc;

	c = ut_create_names(name, n, names, align, &rc);
	CU_ASSERT(rc == want);
	CU_ASSERT(c == NULL);
	CU_ASSERT(g_msg[0] != '\0');
	poll_threads();
	CU_ASSERT(ut_nothing_open());
	CU_ASSERT(TAILQ_EMPTY(&g_concats));
}

static void
test_create(void)
{
	static struct fake_desc other;
	struct fake_member *m0, *m1, *bad;
	struct fake_member *fms[2];
	const char *names[DNV_CONCAT_MAX_MEMBERS + 1];
	struct spdk_uuid uuid;
	struct dnv_concat *c, *c2;
	struct dnv_concat_create_args a = {};
	uint32_t i;
	int rc;

	ut_setup();
	m0 = fm_new("m0", 16);
	m1 = fm_new("m1", 32);
	fms[0] = m0;
	fms[1] = m1;

	/* Members in order, offsets the sums, the bdev as DESIGN 4 and 7. */
	c = ut_create("c0", 2, fms, A8);
	CU_ASSERT(c->count == 2);
	CU_ASSERT(c->members[0].offset_blocks == 0 && c->members[0].num_blocks == 16);
	CU_ASSERT(c->members[1].offset_blocks == 16 && c->members[1].num_blocks == 32);
	CU_ASSERT(dnv_concat_mstate(&c->members[0]) == DNV_CONCAT_PRESENT);
	CU_ASSERT(dnv_concat_mstate(&c->members[1]) == DNV_CONCAT_PRESENT);
	CU_ASSERT(strcmp(c->bdev.name, "c0") == 0);
	CU_ASSERT(c->bdev.blocklen == UT_BS);
	CU_ASSERT(c->bdev.blockcnt == 48);
	CU_ASSERT(c->bdev.write_cache == 0);
	CU_ASSERT(c->bdev.optimal_io_boundary == 8);
	CU_ASSERT(c->bdev.split_on_optimal_io_boundary == 1);
	CU_ASSERT(c->bdev.reset_io_drain_timeout == SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE);
	CU_ASSERT(c->bdev.max_unmap == 0 && c->bdev.max_write_zeroes == 0);
	CU_ASSERT(c->bdev.phys_blocklen == 0);
	CU_ASSERT(c->bdev.required_alignment == 0);
	CU_ASSERT(c->bdev.module == &dnv_concat_if);
	CU_ASSERT(c->bdev.ctxt == c);
	CU_ASSERT(c->bdev.fn_table->io_type_supported(c, SPDK_BDEV_IO_TYPE_WRITE_ZEROES));
	CU_ASSERT(!c->bdev.fn_table->io_type_supported(c, SPDK_BDEV_IO_TYPE_FLUSH));
	CU_ASSERT(!spdk_uuid_is_null(&c->bdev.uuid));
	CU_ASSERT(m0->claim != NULL && m0->claim_thread == 0 && m0->open_thread == 0);
	CU_ASSERT(m1->claim != NULL && m1->writers == 1);
	CU_ASSERT(dnv_concat_find("c0") == c);
	CU_ASSERT(spdk_bdev_get_by_name("c0") == &c->bdev);

	/* The name is taken. */
	names[0] = "m0";
	ut_create_names("c0", 1, names, A8, &rc);
	CU_ASSERT(rc == -EEXIST);

	/* A concat cannot be a member. */
	bad = fm_new("m2", 16);
	names[0] = "m2";
	names[1] = "c0";
	CU_ASSERT(ut_create_names("c1", 2, names, A8, &rc) == NULL);
	CU_ASSERT(rc == -EINVAL);
	CU_ASSERT(bad->opens == 0 && bad->claim == NULL && dnv_concat_find("c1") == NULL);
	CU_ASSERT(m0->claim != NULL);
	ut_delete(c);
	CU_ASSERT(m0->close_thread == 0 && m1->close_thread == 0);
	CU_ASSERT(ut_nothing_open());

	/* The UUID given; the largest buffer alignment of the members. */
	spdk_uuid_generate(&uuid);
	m1->bdev.required_alignment = 12;
	names[0] = "m0";
	names[1] = "m1";
	a.name = "c1";
	a.members = names;
	a.nmembers = 2;
	a.alignment = A8;
	a.has_uuid = true;
	a.uuid = uuid;
	c2 = NULL;
	CU_ASSERT(dnv_concat_create(&a, &c2, g_msg, sizeof(g_msg)) == 0);
	SPDK_CU_ASSERT_FATAL(c2 != NULL);
	CU_ASSERT(spdk_uuid_compare(&c2->bdev.uuid, &uuid) == 0);
	CU_ASSERT(c2->bdev.required_alignment == 12);
	ut_delete(c2);
	m1->bdev.required_alignment = 0;

	/* Each refusal of DESIGN 8; nothing stays open or claimed. */
	ut_refuse(-EINVAL, "c1", 0, names, A8);			/* no member */
	ut_refuse(-EINVAL, "", 2, names, A8);			/* no name */
	ut_refuse(-EINVAL, "c1", 2, names, 0);			/* alignment 0 */
	ut_refuse(-EINVAL, "c1", 2, names, A8 + 512);		/* not a multiple of the block size */
	ut_refuse(-EINVAL, "c1", 2, names, ((uint64_t)UINT32_MAX + 1) * UT_BS);
	ut_refuse(-EINVAL, "c1", 2, names, 3 * A8);		/* 16 blocks: not a multiple of 24 */
	names[1] = "nope";
	ut_refuse(-ENODEV, "c1", 2, names, A8);			/* missing */
	names[1] = "m0";
	ut_refuse(-EINVAL, "c1", 2, names, A8);			/* duplicate */
	snprintf(m0->alias, sizeof(m0->alias), "m0alias");
	names[1] = "m0alias";
	ut_refuse(-EINVAL, "c1", 2, names, A8);			/* duplicate by alias */
	m0->alias[0] = '\0';

	names[1] = "m2";
	bad->claim = &other;					/* claimed elsewhere */
	CU_ASSERT(ut_create_names("c1", 2, names, A8, &rc) == NULL);
	CU_ASSERT(rc == -EPERM);
	bad->claim = NULL;
	CU_ASSERT(ut_nothing_open() && dnv_concat_find("c1") == NULL);
	bad->writers = 1;					/* open for writing elsewhere */
	ut_refuse(-EPERM, "c1", 2, names, A8);
	bad->writers = 0;

	bad->bdev.blocklen = 512;				/* block size */
	ut_refuse(-EINVAL, "c1", 2, names, A8);
	bad->bdev.blocklen = UT_BS;
	bad->bdev.blockcnt = 0;					/* size 0 */
	ut_refuse(-EINVAL, "c1", 2, names, A8);
	bad->bdev.blockcnt = 12;				/* not a multiple of A */
	ut_refuse(-EINVAL, "c1", 2, names, A8);
	bad->bdev.blockcnt = 16;
	bad->bdev.md_len = 8;					/* metadata */
	ut_refuse(-EINVAL, "c1", 2, names, A8);
	bad->bdev.md_len = 0;
	bad->bdev.dif_type = SPDK_DIF_TYPE1;			/* DIF */
	ut_refuse(-EINVAL, "c1", 2, names, A8);
	bad->bdev.dif_type = SPDK_DIF_DISABLE;
	bad->bdev.write_cache = 1;				/* volatile write cache */
	ut_refuse(-EINVAL, "c1", 2, names, A8);
	bad->bdev.write_cache = 0;
	bad->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES);
	ut_refuse(-ENOTSUP, "c1", 2, names, A8);		/* Write Zeroes not native */
	bad->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES;
	bad->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_UNMAP);
	ut_refuse(-ENOTSUP, "c1", 2, names, A8);		/* Unmap not native */
	bad->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_UNMAP;

	for (i = 0; i <= DNV_CONCAT_MAX_MEMBERS; i++) {
		names[i] = "m0";
	}
	ut_refuse(-E2BIG, "c1", DNV_CONCAT_MAX_MEMBERS + 1, names, A8);
	CU_ASSERT(m0->opens == 0);

	/* Registration refused: everything closed. */
	names[0] = "m0";
	names[1] = "m2";
	g_register_rc = -ENOMEM;
	ut_refuse(-ENOMEM, "c1", 2, names, A8);
	/* Registered, then unregistered by the layer: its destruct tears down. */
	g_register_then_unregister = true;
	c = ut_create_names("c1", 2, names, A8, &rc);
	CU_ASSERT(rc == -ENOMEM && c == NULL);
	c = dnv_concat_find("c1");
	SPDK_CU_ASSERT_FATAL(c != NULL);
	CU_ASSERT(c->deleting);
	g_register_rc = 0;
	g_register_then_unregister = false;
	ut_layer_destruct(c);
	poll_threads();
	CU_ASSERT(dnv_concat_find("c1") == NULL);
	CU_ASSERT(ut_nothing_open());
	CU_ASSERT(g_destruct_done == 3);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 9. append                                                           */
/* ------------------------------------------------------------------ */

static void
test_append(void)
{
	struct fake_member *fms[2], *m2;
	struct spdk_bdev_io *w1, *w2, *b;
	struct ut_result r = {};
	char op[64];
	int t;

	ut_setup();
	fms[0] = fm_new("m0", 16);
	fms[1] = fm_new("m1", 16);
	m2 = fm_new("m2", 32);
	g_cc = ut_create("c0", 2, fms, A8);
	ut_get_ch(1);
	ut_get_ch(2);

	/* IO in flight on threads 1 and 2 while the append runs. */
	w1 = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	w2 = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 20, 1);
	CU_ASSERT(g_nfios == 2);

	set_thread(0);
	dnv_concat_append("c0", "m2", ut_done, &r);
	CU_ASSERT(r.done == 0);
	/* Published, but the size does not cover it yet. */
	CU_ASSERT(g_cc->count == 3);
	CU_ASSERT(dnv_concat_mstate(&g_cc->members[2]) == DNV_CONCAT_ATTACHING);
	CU_ASSERT(g_cc->members[2].offset_blocks == 32);
	CU_ASSERT(g_cc->bdev.blockcnt == 32);
	CU_ASSERT(m2->claim != NULL && m2->open_thread == 0 && m2->claim_thread == 0);
	CU_ASSERT(dnv_concat_operation_str(g_cc, op, sizeof(op)) && strcmp(op, "append m2") == 0);

	/* The visit reaches thread 1; then a channel is created on thread 3
	 * during the visits: it takes the attaching member itself. */
	poll_thread(1);
	CU_ASSERT(cch(1)->m[2].ch != NULL);
	CU_ASSERT(cch(2)->m[2].ch == NULL);
	ut_get_ch(3);
	CU_ASSERT(cch(3)->m[2].ch != NULL);
	CU_ASSERT(g_cc->bdev.blockcnt == 32);
	CU_ASSERT(g_notify_calls == 0);

	/* The IO in flight is not disturbed. */
	fio_ok(fio_find(fms[0], -1));
	CU_ASSERT(host_of(w1)->status == SPDK_BDEV_IO_STATUS_SUCCESS);

	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0 && r.c == g_cc);
	CU_ASSERT(r.blockcnt == 64);
	CU_ASSERT(g_notify_calls == 1);
	CU_ASSERT(g_cc->bdev.blockcnt == 64 && g_cc->size_blocks == 64);
	CU_ASSERT(dnv_concat_mstate(&g_cc->members[2]) == DNV_CONCAT_PRESENT);
	CU_ASSERT(!dnv_concat_operation_str(g_cc, op, sizeof(op)));
	for (t = 1; t < UT_NTHREADS; t++) {
		CU_ASSERT(cch(t)->m[2].ch != NULL);
	}

	fio_ok(fio_find(fms[1], -1));
	CU_ASSERT(host_of(w2)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(w1);
	free(w2);

	/* The new range works from every thread. */
	for (t = 1; t < UT_NTHREADS; t++) {
		b = ut_io(t, SPDK_BDEV_IO_TYPE_WRITE, 40, 2);
		SPDK_CU_ASSERT_FATAL(fio_find(m2, FOP_WRITE) != NULL);
		CU_ASSERT(fio_find(m2, FOP_WRITE)->off == 8 && fio_find(m2, FOP_WRITE)->thread == t);
		fio_ok(fio_find(m2, -1));
		CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
		free(b);
	}
	/* Unmap and Write Zeroes across the old end are cut there. */
	b = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 24, 16);
	CU_ASSERT(fio_count(fms[1], FOP_WZ) == 1 && fio_count(m2, FOP_WZ) == 1);
	CU_ASSERT(fio_find(m2, FOP_WZ)->off == 0 && fio_find(m2, FOP_WZ)->num == 8);
	fio_ok(fio_find(fms[1], -1));
	fio_ok(fio_find(m2, -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);

	ut_delete(g_cc);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 10. append rollback                                                 */
/* ------------------------------------------------------------------ */

static void
test_append_rollback(void)
{
	struct fake_member *fms[2], *m2;
	struct ut_result r = {};

	ut_setup();
	fms[0] = fm_new("m0", 16);
	fms[1] = fm_new("m1", 16);
	m2 = fm_new("m2", 16);
	g_cc = ut_create("c0", 2, fms, A8);
	ut_get_ch(1);
	ut_get_ch(2);

	/* No channel of m2 on thread 2. */
	m2->fail_ch_thread = 2;
	set_thread(0);
	dnv_concat_append("c0", "m2", ut_done, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == -ENOMEM && r.c == g_cc);
	CU_ASSERT(g_cc->count == 2);
	CU_ASSERT(g_cc->bdev.blockcnt == 32 && g_cc->size_blocks == 32);
	CU_ASSERT(g_notify_calls == 0);
	CU_ASSERT(cch(1)->m[2].ch == NULL && cch(2)->m[2].ch == NULL);
	CU_ASSERT(m2->opens == 0 && m2->claim == NULL && m2->close_thread == 0);
	CU_ASSERT(m2->nch == 0 && m2->nch_created == 1);
	CU_ASSERT(g_cc->members[2].name == NULL && g_cc->members[2].desc == NULL);

	/* A channel created during the ATTACH visits of an append that then
	 * rolls back takes the member, and the RELEASE visits put it. */
	memset(&r, 0, sizeof(r));
	dnv_concat_append("c0", "m2", ut_done, &r);
	ut_get_ch(3);
	CU_ASSERT(cch(3)->m[2].ch != NULL);
	poll_threads();
	CU_ASSERT(r.rc == -ENOMEM);
	CU_ASSERT(cch(3)->m[2].ch == NULL);
	CU_ASSERT(m2->nch == 0 && m2->opens == 0);

	/* A channel created during the rollback's RELEASE visits, on a thread
	 * they have passed (thread 0, before thread 1 where they start), does
	 * not take the member: the count is unpublished before those visits
	 * start (DESIGN 3.1, 5.6). The threads are driven one at a time. */
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_concat_append("c0", "m2", ut_done, &r);
	CU_ASSERT(g_cc->count == 3);
	poll_thread(1);					/* ATTACH on thread 1: takes m2 */
	CU_ASSERT(cch(1)->m[2].ch != NULL);
	poll_thread(2);					/* ATTACH on thread 2 fails */
	CU_ASSERT(cch(2)->m[2].ch == NULL);
	poll_thread(0);					/* unpublish; RELEASE starts */
	CU_ASSERT(g_cc->count == 2 && r.done == 0);
	CU_ASSERT(cch(1)->m[2].ch != NULL);
	ut_get_ch(0);
	CU_ASSERT(cch(0)->m[2].ch == NULL);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == -ENOMEM);
	CU_ASSERT(cch(0)->m[2].ch == NULL && cch(1)->m[2].ch == NULL && cch(3)->m[2].ch == NULL);
	CU_ASSERT(m2->nch == 0 && m2->opens == 0 && m2->claim == NULL);
	CU_ASSERT(g_cc->count == 2 && g_cc->members[2].desc == NULL);

	/* The slot is used again. */
	m2->fail_ch_thread = -1;
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_concat_append("c0", "m2", ut_done, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(g_cc->count == 3 && g_cc->bdev.blockcnt == 48);
	CU_ASSERT(g_cc->members[2].offset_blocks == 32);
	CU_ASSERT(m2->claim != NULL);
	ut_delete(g_cc);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 11. append refusals                                                 */
/* ------------------------------------------------------------------ */

static void
ut_append_refused(const char *concat, const char *member, int want)
{
	struct ut_result r = {};
	struct fake_member *fm;

	set_thread(0);
	dnv_concat_append(concat, member, ut_done, &r);
	poll_threads();
	CU_ASSERT(r.done == 1);
	CU_ASSERT(r.rc == want);
	CU_ASSERT(r.msg[0] != '\0');
	CU_ASSERT(g_cc->count == 2 && g_cc->bdev.blockcnt == 32);
	fm = fm_by_name(member);
	if (fm != NULL && fm->bdev.module == &g_fake_module && strcmp(member, "m1") != 0 &&
	    strcmp(member, "m1a") != 0) {
		CU_ASSERT(fm->opens == 0 && fm->claim == NULL);
	}
}

static void
test_append_refusals(void)
{
	struct fake_member *fms[2], *x, *y, *many[DNV_CONCAT_MAX_MEMBERS + 1];
	struct dnv_concat *c1, *c2;
	struct ut_result r = {};
	char name[16];
	uint32_t i;

	ut_setup();
	fms[0] = fm_new("m0", 16);
	fms[1] = fm_new("m1", 16);
	x = fm_new("x", 16);
	g_cc = ut_create("c0", 2, fms, A8);
	ut_get_ch(1);

	x->bdev.blocklen = 512;
	x->bdev.blockcnt = 128;
	ut_append_refused("c0", "x", -EINVAL);			/* block size */
	x->bdev.blocklen = UT_BS;
	x->bdev.blockcnt = 12;
	ut_append_refused("c0", "x", -EINVAL);			/* alignment */
	x->bdev.blockcnt = 16;
	x->bdev.required_alignment = 9;
	ut_append_refused("c0", "x", -EINVAL);			/* larger buffer alignment */
	x->bdev.required_alignment = 0;
	x->bdev.write_cache = 1;
	ut_append_refused("c0", "x", -EINVAL);			/* volatile write cache */
	x->bdev.write_cache = 0;
	x->bdev.io_type_supported &= ~(1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES);
	ut_append_refused("c0", "x", -ENOTSUP);			/* no native Write Zeroes */
	x->bdev.io_type_supported |= 1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES;
	ut_append_refused("c0", "c0", -EINVAL);			/* the concat itself */
	ut_append_refused("c0", "m1", -EINVAL);			/* a duplicate */
	snprintf(fms[1]->alias, sizeof(fms[1]->alias), "m1a");
	ut_append_refused("c0", "m1a", -EINVAL);		/* ... by alias */
	ut_append_refused("c0", "nope", -ENODEV);		/* missing */
	ut_append_refused("c0", "", -EINVAL);			/* no name */
	set_thread(0);
	dnv_concat_append("nosuch", "x", ut_done, &r);		/* no such concat */
	CU_ASSERT(r.done == 1 && r.rc == -ENODEV && r.c == NULL);

	/* Another concat. */
	y = fm_new("y", 16);
	c1 = ut_create("c1", 1, &y, A8);
	ut_append_refused("c0", "c1", -EINVAL);
	ut_delete(c1);

	/* Member 257. */
	for (i = 0; i <= DNV_CONCAT_MAX_MEMBERS; i++) {
		snprintf(name, sizeof(name), "n%u", i);
		many[i] = fm_new(name, 8);
	}
	c2 = ut_create("c2", DNV_CONCAT_MAX_MEMBERS, many, A8);
	CU_ASSERT(c2->bdev.blockcnt == 8 * DNV_CONCAT_MAX_MEMBERS);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_concat_append("c2", many[DNV_CONCAT_MAX_MEMBERS]->name, ut_done, &r);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == -E2BIG);
	CU_ASSERT(c2->count == DNV_CONCAT_MAX_MEMBERS);
	CU_ASSERT(many[DNV_CONCAT_MAX_MEMBERS]->opens == 0);
	/* The last of 256 works. */
	CU_ASSERT(dnv_concat_lookup(c2, c2->count, 8 * DNV_CONCAT_MAX_MEMBERS - 1) ==
		  DNV_CONCAT_MAX_MEMBERS - 1);
	ut_delete(c2);

	CU_ASSERT(g_notify_calls == 0);
	CU_ASSERT(x->opens == 0 && x->claim == NULL);
	ut_delete(g_cc);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 12. remove                                                          */
/* ------------------------------------------------------------------ */

static void
test_remove(void)
{
	struct fake_member *fms[3];
	struct spdk_bdev_io *p1, *p2, *b;
	struct fake_io *f;
	char op[64];

	ut_setup();
	fms[0] = fm_new("m0", 16);
	fms[1] = fm_new("m1", 16);
	fms[2] = fm_new("m2", 16);
	g_cc = ut_create("c0", 3, fms, A8);
	ut_get_ch(1);
	ut_get_ch(2);

	/* Pieces in flight to m1 on threads 1 and 2. */
	p1 = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	p2 = ut_io(2, SPDK_BDEV_IO_TYPE_READ, 20, 1);
	CU_ASSERT(fio_count(fms[1], -1) == 2);

	fm_remove(fms[1]);
	poll_threads();
	CU_ASSERT(dnv_concat_mstate(&g_cc->members[1]) == DNV_CONCAT_REMOVED);
	CU_ASSERT(dnv_concat_operation_str(g_cc, op, sizeof(op)) && strcmp(op, "detach 1") == 0);
	/* The visit waits on thread 1; the member stays open. */
	CU_ASSERT(cch(1)->m[1].detaching);
	CU_ASSERT(fms[1]->opens == 1);

	/* New IO to the member fails; the others work. */
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 18, 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_concat_stat_get(&g_cc->members[1].refused) == 1);
	free(b);
	b = ut_io(2, SPDK_BDEV_IO_TYPE_WRITE, 33, 1);
	f = fio_find(fms[2], FOP_WRITE);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 1);
	fio_ok(f);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);

	/* The last piece on thread 1 ends: thread 1 puts m1, the visit
	 * moves to thread 2, which still has one. */
	fio_ok(fio_find(fms[1], -1));
	CU_ASSERT(host_of(p1)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	poll_threads();
	CU_ASSERT(cch(1)->m[1].ch == NULL);
	CU_ASSERT(cch(2)->m[1].detaching);
	CU_ASSERT(fms[1]->opens == 1);

	/* A piece in flight ends with the member's own status. */
	fio_complete(fio_find(fms[1], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_MEDIA_ERROR,
		     SPDK_NVME_SC_UNRECOVERED_READ_ERROR);
	CU_ASSERT(host_of(p2)->status == SPDK_BDEV_IO_STATUS_NVME_ERROR);
	poll_threads();
	/* Closed on thread 0 after the last piece (the close fake checks no
	 * channel holds it); never unregistered. */
	CU_ASSERT(fms[1]->opens == 0 && fms[1]->claim == NULL && fms[1]->close_thread == 0);
	CU_ASSERT(fms[1]->nch == 0);
	CU_ASSERT(dnv_concat_mstate(&g_cc->members[1]) == DNV_CONCAT_CLOSED);
	CU_ASSERT(g_unregister_calls == 0);
	CU_ASSERT(!g_cc->deleting);
	CU_ASSERT(g_cc->bdev.blockcnt == 48 && g_cc->count == 3);
	CU_ASSERT(!dnv_concat_operation_str(g_cc, op, sizeof(op)));
	free(p1);
	free(p2);

	/* A channel created later skips the slot. */
	ut_get_ch(3);
	CU_ASSERT(cch(3)->m[1].ch == NULL && cch(3)->m[0].ch != NULL);
	b = ut_io(3, SPDK_BDEV_IO_TYPE_UNMAP, 16, 8);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	free(b);

	/* Every member removed: the concat stays and fails every IO. */
	fm_remove(fms[0]);
	fm_remove(fms[2]);
	poll_threads();
	CU_ASSERT(fms[0]->opens == 0 && fms[2]->opens == 0);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 0, 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	free(b);
	set_thread(0);
	CU_ASSERT(dnv_concat_find("c0") == g_cc && !g_cc->deleting);
	ut_delete(g_cc);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 13. remove races                                                    */
/* ------------------------------------------------------------------ */

static void
test_remove_races(void)
{
	struct fake_member *fms[2], *m2;
	struct spdk_bdev_io *b;
	struct ut_result r = {};
	char op[64];

	ut_setup();
	fms[0] = fm_new("m0", 16);
	fms[1] = fm_new("m1", 16);
	m2 = fm_new("m2", 16);
	g_cc = ut_create("c0", 2, fms, A8);
	ut_get_ch(1);
	ut_get_ch(2);

	/* A piece waiting for memory holds the detach; its retry fails it. */
	fms[1]->enomem = 1;
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	CU_ASSERT(g_nwaits == 1);
	fm_remove(fms[1]);
	poll_threads();
	CU_ASSERT(cch(1)->m[1].detaching && cch(1)->m[1].inflight == 1);
	CU_ASSERT(fms[1]->opens == 1);
	wait_fire();
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	CU_ASSERT(dnv_concat_stat_get(&g_cc->members[1].refused) == 1);
	poll_threads();
	CU_ASSERT(fms[1]->opens == 0);
	CU_ASSERT(dnv_concat_mstate(&g_cc->members[1]) == DNV_CONCAT_CLOSED);
	free(b);

	/* REMOVE of the member being appended: rolled back, -ENODEV. */
	set_thread(0);
	dnv_concat_append("c0", "m2", ut_done, &r);
	fm_remove(m2);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == -ENODEV);
	CU_ASSERT(g_cc->count == 2 && g_cc->bdev.blockcnt == 32);
	CU_ASSERT(m2->opens == 0 && m2->nch == 0);
	CU_ASSERT(g_notify_calls == 0);
	ut_delete(g_cc);
	ut_teardown();

	/* REMOVE of another member during an append: its detach waits for
	 * the append. */
	ut_setup();
	fms[0] = fm_new("m0", 16);
	fms[1] = fm_new("m1", 16);
	m2 = fm_new("m2", 16);
	g_cc = ut_create("c0", 2, fms, A8);
	ut_get_ch(1);
	memset(&r, 0, sizeof(r));
	set_thread(0);
	dnv_concat_append("c0", "m2", ut_done, &r);
	fm_remove(fms[0]);
	poll_thread(0);
	CU_ASSERT(dnv_concat_mstate(&g_cc->members[0]) == DNV_CONCAT_REMOVED);
	CU_ASSERT(dnv_concat_operation_str(g_cc, op, sizeof(op)) && strcmp(op, "append m2") == 0);
	CU_ASSERT(!TAILQ_EMPTY(&g_cc->ops));
	CU_ASSERT(fms[0]->opens == 1);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	CU_ASSERT(fms[0]->opens == 0 && fms[0]->close_seq > r.seq);
	CU_ASSERT(g_cc->bdev.blockcnt == 48);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_FAILED);
	free(b);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 40, 1);
	fio_ok(fio_find(m2, -1));
	CU_ASSERT(host_of(b)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(b);
	ut_delete(g_cc);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 14. delete and destruct                                             */
/* ------------------------------------------------------------------ */

static void
ut_new_c0(struct fake_member **fms, struct fake_member **m2)
{
	ut_setup();
	fms[0] = fm_new("m0", 16);
	fms[1] = fm_new("m1", 16);
	*m2 = fm_new("m2", 16);
	g_cc = ut_create("c0", 2, fms, A8);
	ut_get_ch(1);
	ut_get_ch(2);
}

static void
test_delete(void)
{
	struct fake_member *fms[2], *m2;
	struct ut_result ra = {}, rd = {}, rd2 = {};
	struct spdk_bdev_io *p;
	struct dnv_concat *c;
	char op[64];

	/* Refused while claimed (a store on it); nothing changes. */
	ut_new_c0(fms, &m2);
	obdev_by_bdev(&g_cc->bdev)->claimed = true;
	set_thread(0);
	dnv_concat_delete("c0", ut_done, &rd);
	CU_ASSERT(rd.done == 1 && rd.rc == -EBUSY && rd.c == g_cc);
	CU_ASSERT(!g_cc->deleting && g_unregister_calls == 0);
	CU_ASSERT(fms[0]->opens == 1 && fms[1]->opens == 1);
	CU_ASSERT(obdev_by_bdev(&g_cc->bdev)->opens == 0);
	obdev_by_bdev(&g_cc->bdev)->claimed = false;

	/* Unclaimed: unregistered at once; answered after destruct, every
	 * member channel put before any close, closes on thread 0. A second
	 * delete meanwhile is answered with the first. */
	memset(&rd, 0, sizeof(rd));
	dnv_concat_delete("c0", ut_done, &rd);
	CU_ASSERT(g_unregister_calls == 1 && g_cc->deleting && rd.done == 0);
	CU_ASSERT(dnv_concat_operation_str(g_cc, op, sizeof(op)) && strcmp(op, "delete") == 0);
	dnv_concat_delete("c0", ut_done, &rd2);
	CU_ASSERT(rd2.done == 0 && g_unregister_calls == 1);
	/* An append now is refused. */
	dnv_concat_append("c0", "m2", ut_done, &ra);
	CU_ASSERT(ra.done == 1 && ra.rc == -ENODEV);
	c = g_cc;
	ut_layer_destruct(c);
	poll_threads();
	CU_ASSERT(rd.done == 1 && rd.rc == 0 && rd.c == NULL);
	CU_ASSERT(rd2.done == 1 && rd2.rc == 0);
	CU_ASSERT(g_destruct_done == 1);
	CU_ASSERT(fms[0]->opens == 0 && fms[1]->opens == 0);
	CU_ASSERT(fms[0]->close_thread == 0 && fms[1]->close_thread == 0);
	CU_ASSERT(fms[0]->nch == 0 && fms[1]->nch == 0);
	CU_ASSERT(fms[1]->close_seq < g_destruct_done_seq);
	CU_ASSERT(dnv_concat_find("c0") == NULL);
	g_cc = NULL;
	set_thread(0);
	memset(&rd, 0, sizeof(rd));
	dnv_concat_delete("c0", ut_done, &rd);
	CU_ASSERT(rd.done == 1 && rd.rc == -ENODEV);
	ut_teardown();

	/* A delete queued behind an append. */
	ut_new_c0(fms, &m2);
	memset(&ra, 0, sizeof(ra));
	memset(&rd, 0, sizeof(rd));
	set_thread(0);
	dnv_concat_append("c0", "m2", ut_done, &ra);
	dnv_concat_delete("c0", ut_done, &rd);
	CU_ASSERT(!g_cc->deleting && g_unregister_calls == 0);
	CU_ASSERT(dnv_concat_operation_str(g_cc, op, sizeof(op)) && strcmp(op, "append m2") == 0);
	poll_threads();
	CU_ASSERT(ra.done == 1 && ra.rc == 0);
	CU_ASSERT(g_unregister_calls == 1 && rd.done == 0 && rd.seq == 0);
	ut_layer_destruct(g_cc);
	poll_threads();
	CU_ASSERT(rd.done == 1 && rd.rc == 0 && rd.seq > ra.seq);
	CU_ASSERT(m2->opens == 0);
	ut_teardown();

	/* A delete queued behind a detach. */
	ut_new_c0(fms, &m2);
	memset(&rd, 0, sizeof(rd));
	p = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	fm_remove(fms[1]);
	poll_threads();
	set_thread(0);
	dnv_concat_delete("c0", ut_done, &rd);
	CU_ASSERT(g_unregister_calls == 0 && rd.done == 0);
	CU_ASSERT(dnv_concat_operation_str(g_cc, op, sizeof(op)) && strcmp(op, "detach 1") == 0);
	fio_ok(fio_find(fms[1], -1));
	free(p);
	poll_threads();
	CU_ASSERT(fms[1]->opens == 0);
	CU_ASSERT(g_unregister_calls == 1);
	ut_layer_destruct(g_cc);
	poll_threads();
	CU_ASSERT(rd.done == 1 && rd.rc == 0 && fms[1]->close_seq < rd.seq);
	ut_teardown();

	/* A member REMOVE while a delete waits for the concat's openers to
	 * close (unregistered, destruct not called yet): the detach runs and
	 * the member is closed at once, so that the member's own unregister
	 * does not wait for those openers (DESIGN 6.2). */
	ut_new_c0(fms, &m2);
	memset(&rd, 0, sizeof(rd));
	p = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	set_thread(0);
	dnv_concat_delete("c0", ut_done, &rd);
	CU_ASSERT(g_unregister_calls == 1 && g_cc->deleting && !g_cc->destructing);
	fm_remove(fms[1]);
	poll_threads();
	CU_ASSERT(dnv_concat_mstate(&g_cc->members[1]) == DNV_CONCAT_REMOVED);
	CU_ASSERT(dnv_concat_operation_str(g_cc, op, sizeof(op)) && strcmp(op, "detach 1") == 0);
	CU_ASSERT(cch(1)->m[1].detaching && fms[1]->opens == 1);
	fio_ok(fio_find(fms[1], -1));
	free(p);
	poll_threads();
	CU_ASSERT(fms[1]->opens == 0 && fms[1]->claim == NULL && fms[1]->close_thread == 0);
	CU_ASSERT(dnv_concat_mstate(&g_cc->members[1]) == DNV_CONCAT_CLOSED);
	CU_ASSERT(dnv_concat_operation_str(g_cc, op, sizeof(op)) && strcmp(op, "delete") == 0);
	CU_ASSERT(fms[0]->opens == 1 && rd.done == 0 && g_destruct_done == 0);
	ut_layer_destruct(g_cc);
	poll_threads();
	CU_ASSERT(rd.done == 1 && rd.rc == 0 && fms[0]->opens == 0);
	CU_ASSERT(g_unregister_calls == 1 && g_destruct_done == 1);
	g_cc = NULL;
	ut_teardown();

	/* The layer unregisters the concat already (at shutdown, with an
	 * unclaimed opener still open) when a delete arrives: the probe open
	 * fails with -ENODEV; the delete unregisters nothing itself and is
	 * answered after destruct. */
	ut_new_c0(fms, &m2);
	memset(&rd, 0, sizeof(rd));
	obdev_by_bdev(&g_cc->bdev)->unregistering = true;
	set_thread(0);
	dnv_concat_delete("c0", ut_done, &rd);
	CU_ASSERT(rd.done == 0 && g_cc->deleting && !g_cc->destructing);
	CU_ASSERT(strcmp(dnv_concat_state_str(g_cc), "deleting") == 0);
	poll_threads();
	CU_ASSERT(rd.done == 0 && g_destruct_done == 0);
	CU_ASSERT(fms[0]->opens == 1 && fms[1]->opens == 1);
	ut_layer_destruct(g_cc);
	poll_threads();
	CU_ASSERT(rd.done == 1 && rd.rc == 0 && rd.c == NULL);
	CU_ASSERT(g_unregister_calls == 0 && g_destruct_done == 1);
	CU_ASSERT(fms[0]->opens == 0 && fms[1]->opens == 0);
	g_cc = NULL;
	ut_teardown();

	/* Destruct called by the layer itself (shutdown) during an append's
	 * visits: no notify after it, the io_device unregister only after the
	 * append has rolled back. */
	ut_new_c0(fms, &m2);
	memset(&ra, 0, sizeof(ra));
	set_thread(0);
	dnv_concat_append("c0", "m2", ut_done, &ra);
	poll_thread(1);
	c = g_cc;
	ut_put_all_ch();
	set_thread(0);
	CU_ASSERT(c->bdev.fn_table->destruct(c) == 1);
	CU_ASSERT(c->deleting && c->destructing && !c->io_device_gone);
	CU_ASSERT(g_destruct_done == 0);
	poll_threads();
	CU_ASSERT(ra.done == 1 && ra.rc == -ENODEV);
	CU_ASSERT(g_notify_calls == 0);
	CU_ASSERT(g_destruct_done == 1 && ra.seq < g_destruct_done_seq);
	CU_ASSERT(m2->opens == 0 && fms[0]->opens == 0 && fms[1]->opens == 0);
	CU_ASSERT(dnv_concat_find("c0") == NULL);
	g_cc = NULL;
	ut_teardown();

	/* ... and during a detach's visits. */
	ut_new_c0(fms, &m2);
	fm_remove(fms[1]);
	poll_thread(0);
	CU_ASSERT(dnv_concat_operation_str(g_cc, op, sizeof(op)) && strcmp(op, "detach 1") == 0);
	c = g_cc;
	ut_put_all_ch();
	poll_thread(2);
	set_thread(0);
	CU_ASSERT(c->bdev.fn_table->destruct(c) == 1);
	CU_ASSERT(!c->io_device_gone);
	poll_threads();
	CU_ASSERT(g_destruct_done == 1);
	CU_ASSERT(fms[1]->close_seq < fms[0]->close_seq);
	CU_ASSERT(fms[0]->close_seq < g_destruct_done_seq);
	CU_ASSERT(dnv_concat_find("c0") == NULL);
	g_cc = NULL;
	ut_teardown();

	/* Destruct while concat channels are still alive (the test holds
	 * them; in SPDK the layer's may still be going) and a detach waits on
	 * a piece in flight. Nothing is closed before that piece ends; the
	 * detached member is closed then, the others only once every channel
	 * is gone; a REMOVE after destruct queues nothing (DESIGN 3.4, 6.2,
	 * 7). */
	ut_new_c0(fms, &m2);
	p = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	fm_remove(fms[1]);
	poll_threads();
	CU_ASSERT(cch(1)->m[1].detaching && cch(2)->m[1].ch != NULL);
	c = g_cc;
	set_thread(0);
	CU_ASSERT(c->bdev.fn_table->destruct(c) == 1);
	fm_remove(fms[0]);
	poll_threads();
	CU_ASSERT(dnv_concat_mstate(&c->members[0]) == DNV_CONCAT_REMOVED);
	CU_ASSERT(TAILQ_EMPTY(&c->ops));
	CU_ASSERT(fms[0]->opens == 1 && fms[1]->opens == 1);
	CU_ASSERT(!c->io_device_gone && g_destruct_done == 0);
	fio_ok(fio_find(fms[1], -1));
	CU_ASSERT(host_of(p)->status == SPDK_BDEV_IO_STATUS_SUCCESS);
	free(p);
	poll_threads();
	CU_ASSERT(fms[1]->opens == 0 && fms[0]->opens == 1);
	CU_ASSERT(c->io_device_gone && g_destruct_done == 0);
	ut_put_all_ch();
	CU_ASSERT(fms[0]->opens == 1 && g_destruct_done == 0);
	poll_threads();
	CU_ASSERT(fms[0]->opens == 0 && g_destruct_done == 1);
	CU_ASSERT(fms[1]->close_seq < fms[0]->close_seq);
	CU_ASSERT(fms[0]->close_seq < g_destruct_done_seq);
	CU_ASSERT(fms[0]->nch == 0 && fms[1]->nch == 0);
	g_cc = NULL;
	ut_teardown();

	/* Destruct with operations queued: they end at once. */
	ut_new_c0(fms, &m2);
	memset(&ra, 0, sizeof(ra));
	memset(&rd, 0, sizeof(rd));
	memset(&rd2, 0, sizeof(rd2));
	set_thread(0);
	dnv_concat_append("c0", "m2", ut_done, &ra);
	dnv_concat_append("c0", "m2", ut_done, &rd2);
	dnv_concat_delete("c0", ut_done, &rd);
	c = g_cc;
	ut_put_all_ch();
	set_thread(0);
	CU_ASSERT(c->bdev.fn_table->destruct(c) == 1);
	poll_threads();
	CU_ASSERT(ra.rc == -ENODEV && rd2.done == 1 && rd2.rc == -ENODEV);
	CU_ASSERT(rd.done == 1 && rd.rc == 0);
	CU_ASSERT(g_unregister_calls == 0 && g_destruct_done == 1);
	g_cc = NULL;
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* 15. status                                                          */
/* ------------------------------------------------------------------ */

static void
test_status(void)
{
	struct fake_member *fms[2], *m2;
	struct spdk_jsonrpc_request *r;
	struct spdk_json_write_ctx *w;
	struct spdk_bdev_io *b, *p;

	ut_setup();
	fms[0] = fm_new("m0", 16);
	fms[1] = fm_new("m1", 16);
	m2 = fm_new("m2", 32);
	g_cc = ut_create("c0", 2, fms, A8);
	ut_get_ch(1);

	r = ut_rpc("dnv_concat_get", "{\"name\": \"c0\"}");
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r));
	CU_ASSERT(r->out[0] == '[');
	CU_ASSERT(has(r, "\"name\":\"c0\""));
	CU_ASSERT(has(r, "\"state\":\"online\""));
	CU_ASSERT(has(r, "\"block_size\":4096"));
	CU_ASSERT(has(r, "\"size\":131072,"));
	CU_ASSERT(has(r, "\"alignment\":32768"));
	CU_ASSERT(has(r, "\"operation\":null"));
	CU_ASSERT(has(r, "{\"index\":0,\"bdev\":\"m0\",\"state\":\"present\",\"offset\":0,"
		      "\"size\":65536,\"errors\":0,\"refused\":0,\"unmaps\":0,\"write_zeroes\":0,"
		      "\"last_error\":null}"));
	CU_ASSERT(has(r, "{\"index\":1,\"bdev\":\"m1\",\"state\":\"present\",\"offset\":65536,"));
	free(r);

	/* After an append (9). */
	r = ut_rpc("dnv_concat_append", "{\"name\": \"c0\", \"member\": \"m2\"}");
	CU_ASSERT(!r->answered);
	poll_threads();
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r));
	CU_ASSERT(r->out[0] == '{');
	CU_ASSERT(has(r, "\"size\":262144,"));
	CU_ASSERT(has(r, "{\"index\":2,\"bdev\":\"m2\",\"state\":\"present\",\"offset\":131072,"
		      "\"size\":131072,"));
	free(r);

	/* Member errors, Unmap and Write Zeroes pieces. */
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 16, 1);
	fio_complete(fio_find(fms[1], -1), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_GENERIC,
		     SPDK_NVME_SC_CAPACITY_EXCEEDED);
	free(b);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_READ, 40, 1);
	fio_complete(fio_find(m2, -1), SPDK_BDEV_IO_STATUS_AIO_ERROR, -EIO, 0);
	free(b);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_UNMAP, 8, 16);
	fio_ok(fio_find(fms[0], -1));
	fio_ok(fio_find(fms[1], -1));
	free(b);
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE_ZEROES, 0, 8);
	fio_ok(fio_find(fms[0], -1));
	free(b);
	r = ut_rpc("dnv_concat_get", NULL);
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r));
	CU_ASSERT(has(r, "\"unmaps\":1,\"write_zeroes\":1,\"last_error\":null}"));
	CU_ASSERT(has(r, "\"errors\":1,\"refused\":0,\"unmaps\":1,\"write_zeroes\":0,"
		      "\"last_error\":{\"status\":\"nvme_error\",\"nvme_sct\":0,\"nvme_sc\":129}}"));
	CU_ASSERT(has(r, "\"last_error\":{\"status\":\"aio_error\",\"aio_result\":-5}}"));
	free(r);

	/* After a REMOVE (12): removed while a piece is in flight, then
	 * closed; the running detach shows. */
	p = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 0, 1);
	fm_remove(fms[0]);
	poll_threads();
	b = ut_io(1, SPDK_BDEV_IO_TYPE_WRITE, 1, 1);
	free(b);
	r = ut_rpc("dnv_concat_get", "{\"name\": \"c0\"}");
	CU_ASSERT(has(r, "\"operation\":\"detach 0\""));
	CU_ASSERT(has(r, "{\"index\":0,\"bdev\":\"m0\",\"state\":\"removed\",\"offset\":0,"
		      "\"size\":65536,\"errors\":0,\"refused\":1,"));
	free(r);
	fio_ok(fio_find(fms[0], -1));
	free(p);
	poll_threads();
	r = ut_rpc("dnv_concat_get", "{\"name\": \"c0\"}");
	CU_ASSERT(has(r, "{\"index\":0,\"bdev\":\"m0\",\"state\":\"closed\","));
	CU_ASSERT(has(r, "\"operation\":null"));
	CU_ASSERT(has(r, "\"state\":\"online\""));
	free(r);

	/* bdev_get_bdevs shows the same object under driver_specific. */
	r = calloc(1, sizeof(*r));
	SPDK_CU_ASSERT_FATAL(r != NULL);
	w = spdk_jsonrpc_begin_result(r);
	spdk_json_write_object_begin(w);
	CU_ASSERT(g_cc->bdev.fn_table->dump_info_json(g_cc, w) == 0);
	spdk_json_write_object_end(w);
	spdk_jsonrpc_end_result(r, w);
	CU_ASSERT(ut_json_ok(r));
	CU_ASSERT(has(r, "{\"dnv_concat\":{\"name\":\"c0\","));
	CU_ASSERT(has(r, "\"state\":\"closed\""));
	free(r);
	/* Nothing in the saved configuration. */
	r = calloc(1, sizeof(*r));
	SPDK_CU_ASSERT_FATAL(r != NULL);
	w = spdk_jsonrpc_begin_result(r);
	g_cc->bdev.fn_table->write_config_json(&g_cc->bdev, w);
	spdk_jsonrpc_end_result(r, w);
	CU_ASSERT(r->len == 0);
	free(r);

	/* Delete through the RPC: true once destructed; then gone. */
	r = ut_rpc("dnv_concat_delete", "{\"name\": \"c0\"}");
	CU_ASSERT(!r->answered);
	ut_layer_destruct(g_cc);
	poll_threads();
	CU_ASSERT(r->answered && r->is_bool && r->bool_val);
	free(r);
	g_cc = NULL;
	r = ut_rpc("dnv_concat_get", "{\"name\": \"c0\"}");
	CU_ASSERT(r->answered && r->code == -ENODEV);
	free(r);
	r = ut_rpc("dnv_concat_get", NULL);
	CU_ASSERT(r->answered && r->code == 0 && strcmp(r->out, "[]") == 0);
	free(r);
	ut_teardown();
}

/* ------------------------------------------------------------------ */
/* RPCs: registration, parameters, error codes                          */
/* ------------------------------------------------------------------ */

static void
test_rpc(void)
{
	static const char *const methods[] = {
		"dnv_concat_create", "dnv_concat_append", "dnv_concat_delete", "dnv_concat_get",
	};
	struct spdk_jsonrpc_request *r;
	struct fake_member *m0, *m1;
	char text[8192];
	size_t len;
	uint32_t i;
	int k;

	ut_setup();
	/* Four runtime RPCs (check-app counts the same). */
	CU_ASSERT(g_nrpcs == 4);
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

	m0 = fm_new("m0", 16);
	m1 = fm_new("m1", 16);
	r = ut_rpc("dnv_concat_create", "{\"name\": \"c0\", \"members\": [\"m0\", \"m1\"], "
		   "\"alignment\": 32768, \"uuid\": \"7f3c2a1e-5b4d-4c3e-9a2b-1c0d9e8f7a6b\"}");
	CU_ASSERT(r->answered && r->code == 0 && ut_json_ok(r));
	CU_ASSERT(has(r, "\"uuid\":\"7f3c2a1e-5b4d-4c3e-9a2b-1c0d9e8f7a6b\""));
	CU_ASSERT(has(r, "\"size\":131072,"));
	free(r);
	g_cc = dnv_concat_find("c0");
	SPDK_CU_ASSERT_FATAL(g_cc != NULL);
	CU_ASSERT(m0->claim != NULL && m1->claim != NULL);

	/* Parameters that do not decode. */
	r = ut_rpc("dnv_concat_create", "{\"name\": \"c1\", \"members\": \"m0\", \"alignment\": 32768}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_concat_create", "{\"name\": \"c1\", \"members\": [\"m0\"]}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_concat_create", "{\"name\": \"c1\", \"members\": [\"x\"], \"alignment\": 32768, "
		   "\"uuid\": \"not-a-uuid\"}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_concat_create", NULL);
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_concat_append", "{\"name\": \"c0\"}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_concat_delete", "{}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);
	r = ut_rpc("dnv_concat_get", "{\"name\": 5}");
	CU_ASSERT(r->answered && r->code == SPDK_JSONRPC_ERROR_INVALID_PARAMS);
	free(r);

	/* The module's errors, as negative errno codes with a message. */
	r = ut_rpc("dnv_concat_create", "{\"name\": \"c1\", \"members\": [\"nope\"], \"alignment\": 32768}");
	CU_ASSERT(r->answered && r->code == -ENODEV && strstr(r->msg, "nope") != NULL);
	free(r);
	r = ut_rpc("dnv_concat_create", "{\"name\": \"c1\", \"members\": [], \"alignment\": 32768}");
	CU_ASSERT(r->answered && r->code == -EINVAL);
	free(r);
	len = (size_t)snprintf(text, sizeof(text), "{\"name\": \"c1\", \"alignment\": 32768, \"members\": [");
	for (i = 0; i <= DNV_CONCAT_MAX_MEMBERS; i++) {
		len += (size_t)snprintf(text + len, sizeof(text) - len, "%s\"m0\"", i == 0 ? "" : ", ");
	}
	snprintf(text + len, sizeof(text) - len, "]}");
	r = ut_rpc("dnv_concat_create", text);
	CU_ASSERT(r->answered && r->code == -E2BIG);
	free(r);
	r = ut_rpc("dnv_concat_append", "{\"name\": \"nosuch\", \"member\": \"m1\"}");
	CU_ASSERT(r->answered && r->code == -ENODEV);
	free(r);
	r = ut_rpc("dnv_concat_append", "{\"name\": \"c0\", \"member\": \"m1\"}");
	CU_ASSERT(r->answered && r->code == -EINVAL);
	free(r);
	obdev_by_bdev(&g_cc->bdev)->claimed = true;
	r = ut_rpc("dnv_concat_delete", "{\"name\": \"c0\"}");
	CU_ASSERT(r->answered && r->code == -EBUSY && strstr(r->msg, "claimed") != NULL);
	free(r);
	obdev_by_bdev(&g_cc->bdev)->claimed = false;
	CU_ASSERT(ut_nothing_open() == false);
	ut_delete(g_cc);
	CU_ASSERT(ut_nothing_open());
	ut_teardown();
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;

	CU_initialize_registry();
	suite = CU_add_suite("concat_ctl", NULL, NULL);
	CU_ADD_TEST(suite, test_create);
	CU_ADD_TEST(suite, test_append);
	CU_ADD_TEST(suite, test_append_rollback);
	CU_ADD_TEST(suite, test_append_refusals);
	CU_ADD_TEST(suite, test_remove);
	CU_ADD_TEST(suite, test_remove_races);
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
