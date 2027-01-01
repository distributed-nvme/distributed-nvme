/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of app/dnv_tgt/dnv_tgt_probe.c (#included): dnv_tgt_probe_bdev
 * and the lifetime rule of its context (P1 to P6, the comment above struct
 * dnv_tgt_probe), on SPDK's simulated threads; thread 0 is the app thread.
 *
 * The bdev layer is faked: bdevs with an io_device of their own, so that
 * SPDK's real thread library hands out their channels and counts them;
 * descriptors that count opens and closes; reads queued until the test
 * completes them with a chosen status; a refused submit (-ENOMEM, on
 * request) and an io-wait entry the test fires. JSON-RPC requests are faked:
 * the params are parsed with SPDK's JSON library, the answers written with it
 * and kept as text, and an answer sent twice to one request fails a check.
 * Requests live until the program ends, so that a late answer after a
 * failed check writes to live memory and shows as a failed check. The
 * timer is the real poller, run by moving the simulated clock.
 *
 * Run with "make unit-run" or "make UT=tgt_probe_ut unit-run".
 */
#include "spdk_internal/cunit.h"
#include "spdk_internal/mock.h"
#include "common/lib/ut_multithread.c"
#include "spdk/bdev_module.h"

#include "dnv_tgt_probe.c"

#define FB_MAX		4
#define UT_BS		4096
#define NB		1024
#define UT_MAX_REQS	256
#define UT_MAX_WAITS	8

/* ------------------------------------------------------------------ */
/* Fake bdevs and descriptors                                          */
/* ------------------------------------------------------------------ */

struct fake_bdev {
	struct spdk_bdev	bdev;
	char			name[32];
	char			alias[32];	/* another name it is opened by ("" none) */
	int			devtag;		/* io_device of its channels */
	int			opens;
	int			closes;
	int			nch;		/* channels alive */
	int			submits;	/* read submits, refused ones included */
	int			reads;		/* reads queued */
	int			enomem;		/* refuse that many submits with -ENOMEM */
	int			submit_rc;	/* refuse every submit with this */
	int			open_rc;	/* refuse every open with this */
	bool			no_channel;
};
static struct fake_bdev g_fb[FB_MAX];
static int g_nfb;

struct fake_desc {
	struct fake_bdev	*fb;
	bool			closed;
	struct fake_desc	*next;
};
static struct fake_desc *g_descs;

static int
fb_ch_create(void *dev, void *buf)
{
	struct fake_bdev *fb = SPDK_CONTAINEROF(dev, struct fake_bdev, devtag);

	fb->nch++;
	return 0;
}

static void
fb_ch_destroy(void *dev, void *buf)
{
	struct fake_bdev *fb = SPDK_CONTAINEROF(dev, struct fake_bdev, devtag);

	fb->nch--;
}

/* A fake bdev of NB blocks of UT_BS bytes, 512-byte buffer alignment. */
static struct fake_bdev *
fb_new(const char *name, const char *alias, bool write_cache)
{
	struct fake_bdev *fb;

	SPDK_CU_ASSERT_FATAL(g_nfb < FB_MAX);
	fb = &g_fb[g_nfb++];
	memset(fb, 0, sizeof(*fb));
	snprintf(fb->name, sizeof(fb->name), "%s", name);
	snprintf(fb->alias, sizeof(fb->alias), "%s", alias != NULL ? alias : "");
	fb->bdev.name = fb->name;
	fb->bdev.blocklen = UT_BS;
	fb->bdev.blockcnt = NB;
	fb->bdev.write_cache = write_cache ? 1 : 0;
	fb->bdev.required_alignment = 9;
	set_thread(0);
	spdk_io_device_register(&fb->devtag, fb_ch_create, fb_ch_destroy, 8, fb->name);
	return fb;
}

static struct fake_bdev *
fb_by_bdev(const struct spdk_bdev *bdev)
{
	int i;

	for (i = 0; i < g_nfb; i++) {
		if (&g_fb[i].bdev == bdev) {
			return &g_fb[i];
		}
	}
	return NULL;
}

int
spdk_bdev_open_ext(const char *name, bool write, spdk_bdev_event_cb_t cb, void *ctx,
		   struct spdk_bdev_desc **out)
{
	struct fake_bdev *fb = NULL;
	struct fake_desc *d;
	int i;

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	/* Read-only, so that a claimed bdev opens as well. */
	CU_ASSERT(!write);
	CU_ASSERT(cb != NULL);
	for (i = 0; i < g_nfb; i++) {
		if (strcmp(g_fb[i].name, name) == 0 ||
		    (g_fb[i].alias[0] != '\0' && strcmp(g_fb[i].alias, name) == 0)) {
			fb = &g_fb[i];
		}
	}
	if (fb == NULL) {
		return -ENODEV;
	}
	if (fb->open_rc != 0) {
		return fb->open_rc;
	}
	d = calloc(1, sizeof(*d));
	SPDK_CU_ASSERT_FATAL(d != NULL);
	d->fb = fb;
	d->next = g_descs;
	g_descs = d;
	fb->opens++;
	*out = (struct spdk_bdev_desc *)d;
	return 0;
}

void
spdk_bdev_close(struct spdk_bdev_desc *desc)
{
	struct fake_desc *d = (struct fake_desc *)desc;

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	CU_ASSERT(!d->closed);
	d->closed = true;
	d->fb->opens--;
	d->fb->closes++;
}

struct spdk_bdev *
spdk_bdev_desc_get_bdev(struct spdk_bdev_desc *desc)
{
	struct fake_desc *d = (struct fake_desc *)desc;

	CU_ASSERT(!d->closed);
	return &d->fb->bdev;
}

uint32_t
spdk_bdev_get_block_size(const struct spdk_bdev *bdev)
{
	return bdev->blocklen;
}

uint64_t
spdk_bdev_get_num_blocks(const struct spdk_bdev *bdev)
{
	return bdev->blockcnt;
}

size_t
spdk_bdev_get_buf_align(const struct spdk_bdev *bdev)
{
	return (size_t)1 << bdev->required_alignment;
}

bool
spdk_bdev_has_write_cache(const struct spdk_bdev *bdev)
{
	return bdev->write_cache != 0;
}

struct spdk_io_channel *
spdk_bdev_get_io_channel(struct spdk_bdev_desc *desc)
{
	struct fake_desc *d = (struct fake_desc *)desc;

	CU_ASSERT(!d->closed);
	if (d->fb->no_channel) {
		return NULL;
	}
	return spdk_get_io_channel(&d->fb->devtag);
}

/* ------------------------------------------------------------------ */
/* Reads and the io-wait queue                                          */
/* ------------------------------------------------------------------ */

struct fake_io {
	struct spdk_bdev_io		bio;	/* first: spdk_bdev_free_io frees it */
	struct fake_bdev		*fb;
	uint64_t			off;
	uint64_t			num;
	spdk_bdev_io_completion_cb	cb;
	void				*cb_arg;
	TAILQ_ENTRY(fake_io)		link;
};
static TAILQ_HEAD(, fake_io) g_ios = TAILQ_HEAD_INITIALIZER(g_ios);
static int g_frees;

int
spdk_bdev_read_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, void *buf,
		      uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	struct fake_desc *d = (struct fake_desc *)desc;
	struct fake_bdev *fb = d->fb;
	struct fake_io *f;

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	CU_ASSERT(!d->closed);
	SPDK_CU_ASSERT_FATAL(ch != NULL);
	/* The bdev's own channel, on the app thread. */
	CU_ASSERT(spdk_io_channel_get_io_device(ch) == &fb->devtag);
	CU_ASSERT(spdk_io_channel_get_thread(ch) == spdk_get_thread());
	/* One block, into a buffer aligned to the block. */
	CU_ASSERT(num == 1);
	CU_ASSERT(off < fb->bdev.blockcnt);
	CU_ASSERT(buf != NULL && (uintptr_t)buf % UT_BS == 0);
	fb->submits++;
	if (fb->enomem > 0) {
		fb->enomem--;
		return -ENOMEM;
	}
	if (fb->submit_rc != 0) {
		return fb->submit_rc;
	}
	f = calloc(1, sizeof(*f));
	SPDK_CU_ASSERT_FATAL(f != NULL);
	f->bio.bdev = &fb->bdev;
	f->bio.type = SPDK_BDEV_IO_TYPE_READ;
	f->fb = fb;
	f->off = off;
	f->num = num;
	f->cb = cb;
	f->cb_arg = cb_arg;
	TAILQ_INSERT_TAIL(&g_ios, f, link);
	fb->reads++;
	return 0;
}

void
spdk_bdev_free_io(struct spdk_bdev_io *bio)
{
	g_frees++;
	free(bio);
}

static struct spdk_bdev_io_wait_entry *g_waits[UT_MAX_WAITS];
static int g_nwaits;

int
spdk_bdev_queue_io_wait(struct spdk_bdev *bdev, struct spdk_io_channel *ch,
			struct spdk_bdev_io_wait_entry *entry)
{
	struct fake_bdev *fb = fb_by_bdev(bdev);

	SPDK_CU_ASSERT_FATAL(fb != NULL);
	SPDK_CU_ASSERT_FATAL(g_nwaits < UT_MAX_WAITS);
	CU_ASSERT(entry->bdev == bdev);
	CU_ASSERT(entry->cb_fn != NULL);
	CU_ASSERT(spdk_io_channel_get_io_device(ch) == &fb->devtag);
	g_waits[g_nwaits++] = entry;
	return 0;
}

/* The bdev has memory again: run the oldest waiting entry. */
static void
wait_fire(void)
{
	struct spdk_bdev_io_wait_entry *e;
	int i;

	SPDK_CU_ASSERT_FATAL(g_nwaits > 0);
	e = g_waits[0];
	for (i = 1; i < g_nwaits; i++) {
		g_waits[i - 1] = g_waits[i];
	}
	g_nwaits--;
	set_thread(0);
	e->cb_fn(e->cb_arg);
}

/* The oldest queued read (of fb, or of any bdev for NULL). */
static struct fake_io *
io_first(struct fake_bdev *fb)
{
	struct fake_io *f;

	TAILQ_FOREACH(f, &g_ios, link) {
		if (fb == NULL || f->fb == fb) {
			return f;
		}
	}
	return NULL;
}

/* Complete a queued read with a status. NVME_ERROR: a = sct, b = sc;
 * AIO_ERROR: a = the result. The probe frees it. */
static void
io_complete(struct fake_io *f, int status, int a, int b)
{
	SPDK_CU_ASSERT_FATAL(f != NULL);
	TAILQ_REMOVE(&g_ios, f, link);
	f->bio.internal.status = status;
	switch (status) {
	case SPDK_BDEV_IO_STATUS_NVME_ERROR:
		f->bio.internal.error.nvme.sct = a;
		f->bio.internal.error.nvme.sc = b;
		break;
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		f->bio.internal.error.aio_result = a;
		break;
	default:
		break;
	}
	set_thread(0);
	f->cb(&f->bio, status == SPDK_BDEV_IO_STATUS_SUCCESS, f->cb_arg);
}

static void
io_ok(struct fake_io *f)
{
	io_complete(f, SPDK_BDEV_IO_STATUS_SUCCESS, 0, 0);
}

/* As SPDK's (lib/bdev/bdev.c). */
void
spdk_bdev_io_get_nvme_status(const struct spdk_bdev_io *bio, uint32_t *cdw0, int *sct, int *sc)
{
	switch (bio->internal.status) {
	case SPDK_BDEV_IO_STATUS_SUCCESS:
		*sct = SPDK_NVME_SCT_GENERIC;
		*sc = SPDK_NVME_SC_SUCCESS;
		break;
	case SPDK_BDEV_IO_STATUS_NVME_ERROR:
		*sct = bio->internal.error.nvme.sct;
		*sc = bio->internal.error.nvme.sc;
		break;
	case SPDK_BDEV_IO_STATUS_ABORTED:
		*sct = SPDK_NVME_SCT_GENERIC;
		*sc = SPDK_NVME_SC_ABORTED_BY_REQUEST;
		break;
	default:
		*sct = SPDK_NVME_SCT_GENERIC;
		*sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
		break;
	}
	*cdw0 = 0;
}

void
spdk_bdev_io_get_aio_status(const struct spdk_bdev_io *bio, int *aio_result)
{
	if (bio->internal.status == SPDK_BDEV_IO_STATUS_AIO_ERROR) {
		*aio_result = bio->internal.error.aio_result;
	} else if (bio->internal.status == SPDK_BDEV_IO_STATUS_SUCCESS) {
		*aio_result = 0;
	} else {
		*aio_result = -EIO;
	}
}

/* ------------------------------------------------------------------ */
/* JSON-RPC (fakes)                                                    */
/* ------------------------------------------------------------------ */

struct spdk_jsonrpc_request {
	int				answers;
	int				code;		/* 0 for a result */
	char				msg[512];
	char				out[4096];
	size_t				len;
	struct spdk_json_write_ctx	*w;
};

static struct spdk_jsonrpc_request *g_reqs[UT_MAX_REQS];
static int g_nreqs;

/* SPDK_RPC_REGISTER's constructor runs before main: no CU_ASSERT here. */
static const char *g_rpc_name;
static spdk_rpc_method_handler g_rpc_fn;
static uint32_t g_rpc_mask;
static int g_rpc_registrations;

void
spdk_rpc_register_method(const char *method, spdk_rpc_method_handler func, uint32_t state_mask)
{
	g_rpc_name = method;
	g_rpc_fn = func;
	g_rpc_mask = state_mask;
	g_rpc_registrations++;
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
	CU_ASSERT(r->answers == 0);
	r->w = spdk_json_write_begin(ut_rpc_write, r, 0);
	return r->w;
}

void
spdk_jsonrpc_end_result(struct spdk_jsonrpc_request *r, struct spdk_json_write_ctx *w)
{
	CU_ASSERT(w == r->w);
	CU_ASSERT(spdk_json_write_end(w) == 0);
	r->answers++;
	r->code = 0;
}

void
spdk_jsonrpc_send_error_response(struct spdk_jsonrpc_request *r, int code, const char *msg)
{
	CU_ASSERT(r->answers == 0);
	r->answers++;
	r->code = code;
	snprintf(r->msg, sizeof(r->msg), "%s", msg);
}

/* Fail every calloc while the handler runs (the context's). */
static bool g_rpc_no_calloc;

/* Call dnv_tgt_probe_bdev on the app thread with params (JSON text, or
 * NULL for none). */
static struct spdk_jsonrpc_request *
ut_rpc(const char *params)
{
	static struct spdk_json_val vals[64];
	static char buf[1024];
	struct spdk_jsonrpc_request *r;
	void *end = NULL;
	ssize_t n = 0;

	SPDK_CU_ASSERT_FATAL(g_nreqs < UT_MAX_REQS);
	r = calloc(1, sizeof(*r));
	SPDK_CU_ASSERT_FATAL(r != NULL);
	g_reqs[g_nreqs++] = r;
	if (params != NULL) {
		SPDK_CU_ASSERT_FATAL(strlen(params) < sizeof(buf));
		snprintf(buf, sizeof(buf), "%s", params);
		n = spdk_json_parse(buf, strlen(buf), vals, SPDK_COUNTOF(vals), &end,
				    SPDK_JSON_PARSE_FLAG_DECODE_IN_PLACE);
		SPDK_CU_ASSERT_FATAL(n > 0);
	}
	set_thread(0);
	if (g_rpc_no_calloc) {
		MOCK_SET(calloc, NULL);
	}
	g_rpc_fn(r, params != NULL ? vals : NULL);
	if (g_rpc_no_calloc) {
		MOCK_CLEAR(calloc);
	}
	return r;
}

/* Answered once, with that error code and message. */
static bool
is_error(const struct spdk_jsonrpc_request *r, int code, const char *msg)
{
	return r->answers == 1 && r->code == code && strcmp(r->msg, msg) == 0;
}

static bool
is_result(const struct spdk_jsonrpc_request *r, bool write_cache)
{
	return r->answers == 1 && r->code == 0 &&
	       strcmp(r->out, write_cache ? "{\"ok\":true,\"write_cache\":true}" :
		      "{\"ok\":true,\"write_cache\":false}") == 0;
}

static int
probes_listed(void)
{
	struct dnv_tgt_probe *p;
	int n = 0;

	TAILQ_FOREACH(p, &g_probes, link) {
		n++;
	}
	return n;
}

/* The contexts of g_probes whose timer is still registered. */
static int
probes_timed(void)
{
	struct dnv_tgt_probe *p;
	int n = 0;

	TAILQ_FOREACH(p, &g_probes, link) {
		if (p->timer != NULL) {
			n++;
		}
	}
	return n;
}

/* Move the simulated clock by ms in steps of 1 ms, running the thread
 * after each step. */
static void
ut_wait_ms(uint64_t ms)
{
	uint64_t i;

	set_thread(0);
	poll_threads();
	for (i = 0; i < ms; i++) {
		spdk_delay_us(1000);
		poll_threads();
	}
}

/* End of a test: no read, entry or context left, every descriptor closed
 * and every channel put; the fakes reset. Reads and entries a failed test
 * left behind are completed first, so that their contexts go. */
static void
ut_teardown(void)
{
	struct fake_desc *d;
	struct fake_io *f;
	int i;

	set_thread(0);
	poll_threads();
	CU_ASSERT(g_nwaits == 0);
	while (g_nwaits > 0) {
		wait_fire();
	}
	CU_ASSERT(TAILQ_EMPTY(&g_ios));
	while ((f = TAILQ_FIRST(&g_ios)) != NULL) {
		io_ok(f);
	}
	poll_threads();
	CU_ASSERT(TAILQ_EMPTY(&g_probes));
	for (i = 0; i < g_nfb; i++) {
		CU_ASSERT(g_fb[i].opens == 0);
		CU_ASSERT(g_fb[i].nch == 0);
		spdk_io_device_unregister(&g_fb[i].devtag, NULL);
	}
	poll_threads();
	g_nfb = 0;
	while ((d = g_descs) != NULL) {
		g_descs = d->next;
		free(d);
	}
	g_probe_shutdown = false;
}

/* ------------------------------------------------------------------ */
/* The tests                                                           */
/* ------------------------------------------------------------------ */

/* The result; the descriptor closed, the channel put, g_probes empty. */
static void
test_probe_ok(void)
{
	struct fake_bdev *d0, *d1;
	struct spdk_jsonrpc_request *r;
	struct fake_io *f;

	/* Registered once, under its name, at run time. */
	CU_ASSERT(g_rpc_registrations == 1);
	CU_ASSERT(g_rpc_name != NULL && strcmp(g_rpc_name, "dnv_tgt_probe_bdev") == 0);
	CU_ASSERT(g_rpc_fn == rpc_dnv_tgt_probe_bdev);
	CU_ASSERT(g_rpc_mask == SPDK_RPC_RUNTIME);

	d0 = fb_new("d0", NULL, false);
	r = ut_rpc("{\"name\":\"d0\"}");
	CU_ASSERT(r->answers == 0);
	f = io_first(d0);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 0 && f->num == 1);
	CU_ASSERT(d0->opens == 1 && d0->nch == 1 && d0->reads == 1);
	CU_ASSERT(probes_listed() == 1);
	io_ok(f);
	CU_ASSERT(is_result(r, false));
	CU_ASSERT(g_frees == 1);
	poll_threads();
	CU_ASSERT(d0->opens == 0 && d0->closes == 1 && d0->nch == 0);
	CU_ASSERT(probes_listed() == 0);
	/* The timer went with the context: nothing more is answered. */
	ut_wait_ms(2100);
	CU_ASSERT(r->answers == 1);

	/* A bdev that reports a write cache, by its alias, at its last block,
	 * with the largest timeout. */
	d1 = fb_new("d1", "a1", true);
	r = ut_rpc("{\"name\":\"a1\",\"offset_blocks\":1023,\"timeout_ms\":60000}");
	f = io_first(d1);
	SPDK_CU_ASSERT_FATAL(f != NULL);
	CU_ASSERT(f->off == 1023);
	io_ok(f);
	CU_ASSERT(is_result(r, true));
	poll_threads();
	CU_ASSERT(d1->opens == 0 && d1->nch == 0);
	ut_teardown();
}

/* Params that do not decode, a timeout outside its range, an offset beyond
 * the end. */
static void
test_probe_params(void)
{
	static const char *undecodable[] = {
		NULL,
		"{}",
		"[]",
		"{\"name\":\"d0\",\"bogus\":1}",
		"{\"name\":7}",
		"{\"name\":null}",
		"{\"name\":\"d0\",\"name\":\"d0\"}",
		"{\"name\":\"d0\",\"offset_blocks\":-1}",
		"{\"name\":\"d0\",\"timeout_ms\":\"x\"}",
		"{\"name\":\"d0\",\"timeout_ms\":4294967296}",
	};
	struct fake_bdev *d0;
	struct spdk_jsonrpc_request *r;
	size_t i;

	d0 = fb_new("d0", NULL, false);
	for (i = 0; i < SPDK_COUNTOF(undecodable); i++) {
		r = ut_rpc(undecodable[i]);
		CU_ASSERT(is_error(r, SPDK_JSONRPC_ERROR_INVALID_PARAMS, "Invalid parameters"));
	}
	CU_ASSERT(d0->opens == 0 && d0->closes == 0);

	r = ut_rpc("{\"name\":\"d0\",\"timeout_ms\":0}");
	CU_ASSERT(is_error(r, -EINVAL, "timeout_ms must be 1 to 60000"));
	r = ut_rpc("{\"name\":\"d0\",\"timeout_ms\":60001}");
	CU_ASSERT(is_error(r, -EINVAL, "timeout_ms must be 1 to 60000"));
	CU_ASSERT(d0->closes == 0);

	/* The offset equal to the block count: opened, refused, closed. */
	r = ut_rpc("{\"name\":\"d0\",\"offset_blocks\":1024}");
	CU_ASSERT(is_error(r, -EINVAL, "block 1024 is beyond the end of d0 (1024 blocks)"));
	CU_ASSERT(d0->opens == 0 && d0->closes == 1 && d0->submits == 0);
	CU_ASSERT(probes_listed() == 0);

	/* The smallest timeout is taken. */
	r = ut_rpc("{\"name\":\"d0\",\"timeout_ms\":1}");
	CU_ASSERT(r->answers == 0 && d0->reads == 1);
	io_ok(io_first(d0));
	CU_ASSERT(is_result(r, false));
	ut_teardown();
}

/* No bdev of that name; an open that fails otherwise. */
static void
test_probe_no_bdev(void)
{
	struct fake_bdev *d0;
	struct spdk_jsonrpc_request *r;
	char want[256];

	d0 = fb_new("d0", NULL, false);
	r = ut_rpc("{\"name\":\"nope\"}");
	CU_ASSERT(is_error(r, -ENODEV, "no bdev named nope"));
	CU_ASSERT(d0->submits == 0 && probes_listed() == 0);

	d0->open_rc = -EPERM;
	r = ut_rpc("{\"name\":\"d0\"}");
	snprintf(want, sizeof(want), "cannot open d0: %s", spdk_strerror(EPERM));
	CU_ASSERT(is_error(r, -EPERM, want));
	CU_ASSERT(d0->opens == 0 && d0->submits == 0 && probes_listed() == 0);
	ut_teardown();
}

/* A read that fails answers -EIO with the read's statuses and frees the
 * context; a submit refused otherwise than for memory too. */
static void
test_probe_read_error(void)
{
	struct fake_bdev *d0;
	struct spdk_jsonrpc_request *r;
	char want[256];

	d0 = fb_new("d0", NULL, false);
	r = ut_rpc("{\"name\":\"d0\"}");
	io_complete(io_first(d0), SPDK_BDEV_IO_STATUS_AIO_ERROR, -EIO, 0);
	CU_ASSERT(is_error(r, -EIO, "the read of block 0 of d0 failed: nvme status sct 0 sc 6, "
			   "aio result -5"));
	poll_threads();
	CU_ASSERT(probes_listed() == 0 && d0->opens == 0 && d0->nch == 0);

	r = ut_rpc("{\"name\":\"d0\",\"offset_blocks\":7}");
	io_complete(io_first(d0), SPDK_BDEV_IO_STATUS_NVME_ERROR, SPDK_NVME_SCT_MEDIA_ERROR,
		    SPDK_NVME_SC_UNRECOVERED_READ_ERROR);
	CU_ASSERT(is_error(r, -EIO, "the read of block 7 of d0 failed: nvme status sct 2 sc 129, "
			   "aio result -5"));
	poll_threads();
	CU_ASSERT(probes_listed() == 0 && d0->opens == 0 && d0->nch == 0);

	d0->submit_rc = -EINVAL;
	r = ut_rpc("{\"name\":\"d0\"}");
	snprintf(want, sizeof(want), "cannot read d0: %s", spdk_strerror(EINVAL));
	CU_ASSERT(is_error(r, -EINVAL, want));
	poll_threads();
	CU_ASSERT(probes_listed() == 0 && d0->opens == 0 && d0->nch == 0);
	ut_teardown();
}

/* The timer answers -ETIMEDOUT once and keeps the context for the read;
 * the late completion, a success or a failure, frees it with no answer. */
static void
test_probe_timeout_then_completion(void)
{
	struct fake_bdev *d0;
	struct spdk_jsonrpc_request *r;
	int i;

	d0 = fb_new("d0", NULL, false);
	for (i = 0; i < 2; i++) {
		r = ut_rpc("{\"name\":\"d0\",\"timeout_ms\":100}");
		ut_wait_ms(99);
		CU_ASSERT(r->answers == 0);
		ut_wait_ms(1);
		CU_ASSERT(is_error(r, -ETIMEDOUT, "the read of block 0 of d0 did not end within "
				   "100 ms"));
		CU_ASSERT(probes_listed() == 1);
		CU_ASSERT(d0->opens == 1 && d0->nch == 1);
		ut_wait_ms(500);
		CU_ASSERT(r->answers == 1);
		/* The late completion. */
		if (i == 0) {
			io_ok(io_first(d0));
		} else {
			io_complete(io_first(d0), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
		}
		CU_ASSERT(r->answers == 1);
		CU_ASSERT(is_error(r, -ETIMEDOUT, "the read of block 0 of d0 did not end within "
				   "100 ms"));
		poll_threads();
		CU_ASSERT(probes_listed() == 0);
		CU_ASSERT(d0->opens == 0 && d0->nch == 0);
	}
	CU_ASSERT(d0->reads == 2);
	ut_teardown();
}

/* A call that finds a read of its bdev in flight answers at once and reads
 * nothing: -EBUSY while that read is younger than the call's timeout,
 * -ETIMEDOUT once it is as old; another bdev runs on its own. */
static void
test_probe_second_call(void)
{
	struct fake_bdev *d0, *d1;
	struct spdk_jsonrpc_request *r1, *r;

	d0 = fb_new("d0", "a0", false);
	d1 = fb_new("d1", NULL, false);
	r1 = ut_rpc("{\"name\":\"d0\",\"timeout_ms\":1000}");
	CU_ASSERT(d0->reads == 1);
	ut_wait_ms(300);

	r = ut_rpc("{\"name\":\"d0\",\"timeout_ms\":1000}");
	CU_ASSERT(is_error(r, -EBUSY, "a probe read of d0 is in flight"));
	/* By another name of the same bdev. */
	r = ut_rpc("{\"name\":\"a0\"}");
	CU_ASSERT(is_error(r, -EBUSY, "a probe read of a0 is in flight"));
	/* As old as this call's timeout. */
	r = ut_rpc("{\"name\":\"d0\",\"timeout_ms\":300}");
	CU_ASSERT(is_error(r, -ETIMEDOUT, "a probe read of d0 begun 300 ms ago has not ended"));
	CU_ASSERT(d0->submits == 1 && d0->reads == 1);
	CU_ASSERT(d0->opens == 1 && d0->closes == 3);
	CU_ASSERT(probes_listed() == 1);

	ut_wait_ms(700);
	CU_ASSERT(is_error(r1, -ETIMEDOUT, "the read of block 0 of d0 did not end within 1000 ms"));
	r = ut_rpc("{\"name\":\"d0\",\"timeout_ms\":500}");
	CU_ASSERT(is_error(r, -ETIMEDOUT, "a probe read of d0 begun 1000 ms ago has not ended"));
	CU_ASSERT(d0->submits == 1);

	/* Another bdev. */
	r = ut_rpc("{\"name\":\"d1\"}");
	CU_ASSERT(r->answers == 0 && d1->reads == 1);
	io_ok(io_first(d1));
	CU_ASSERT(is_result(r, false));

	/* The first read ends: the bdev is read again. */
	io_ok(io_first(d0));
	CU_ASSERT(r1->answers == 1);
	CU_ASSERT(probes_listed() == 0);
	r = ut_rpc("{\"name\":\"d0\"}");
	CU_ASSERT(r->answers == 0 && d0->reads == 2);
	io_ok(io_first(d0));
	CU_ASSERT(is_result(r, false));
	ut_teardown();
}

/* A submit refused for memory waits in the io-wait queue and counts as a
 * read in flight; the timer answers meanwhile and frees nothing; a context,
 * buffer or channel that cannot be had answers -ENOMEM. */
static void
test_probe_nomem(void)
{
	struct fake_bdev *d0;
	struct spdk_jsonrpc_request *r, *r2;
	char want[256];

	d0 = fb_new("d0", NULL, false);
	d0->enomem = 1;
	r = ut_rpc("{\"name\":\"d0\"}");
	CU_ASSERT(r->answers == 0 && g_nwaits == 1 && d0->reads == 0);
	CU_ASSERT(probes_listed() == 1);
	wait_fire();
	CU_ASSERT(g_nwaits == 0 && d0->reads == 1);
	io_ok(io_first(d0));
	CU_ASSERT(is_result(r, false));

	/* Refused again from the queue: queued again. */
	d0->enomem = 2;
	r = ut_rpc("{\"name\":\"d0\"}");
	wait_fire();
	CU_ASSERT(g_nwaits == 1 && d0->reads == 1);
	wait_fire();
	CU_ASSERT(g_nwaits == 0 && d0->reads == 2);
	io_ok(io_first(d0));
	CU_ASSERT(is_result(r, false));

	/* The timer fires while the entry waits. */
	d0->enomem = 1;
	r = ut_rpc("{\"name\":\"d0\",\"timeout_ms\":100}");
	ut_wait_ms(100);
	CU_ASSERT(is_error(r, -ETIMEDOUT, "the read of block 0 of d0 did not end within 100 ms"));
	CU_ASSERT(g_nwaits == 1 && probes_listed() == 1 && d0->opens == 1);
	r2 = ut_rpc("{\"name\":\"d0\",\"timeout_ms\":100}");
	CU_ASSERT(is_error(r2, -ETIMEDOUT, "a probe read of d0 begun 100 ms ago has not ended"));
	/* The entry still submits the read, whose end frees the context. */
	wait_fire();
	CU_ASSERT(d0->reads == 3 && probes_listed() == 1);
	io_ok(io_first(d0));
	CU_ASSERT(r->answers == 1);
	poll_threads();
	CU_ASSERT(probes_listed() == 0 && d0->opens == 0 && d0->nch == 0);

	/* No context. */
	g_rpc_no_calloc = true;
	r = ut_rpc("{\"name\":\"d0\"}");
	g_rpc_no_calloc = false;
	snprintf(want, sizeof(want), "%s", spdk_strerror(ENOMEM));
	CU_ASSERT(is_error(r, -ENOMEM, want));
	CU_ASSERT(d0->closes == 4);
	/* No buffer. */
	MOCK_SET(spdk_dma_zmalloc, NULL);
	r = ut_rpc("{\"name\":\"d0\"}");
	MOCK_CLEAR(spdk_dma_zmalloc);
	CU_ASSERT(is_error(r, -ENOMEM, "no memory to read d0"));
	CU_ASSERT(d0->opens == 0 && d0->closes == 5);
	/* No channel. */
	d0->no_channel = true;
	r = ut_rpc("{\"name\":\"d0\"}");
	CU_ASSERT(is_error(r, -ENOMEM, "no memory to read d0"));
	CU_ASSERT(d0->opens == 0 && d0->closes == 6 && d0->submits == 7);
	CU_ASSERT(probes_listed() == 0);
	ut_teardown();
}

/* The shutdown hook answers every waiting call -ESHUTDOWN once, unregisters
 * every timer and frees nothing; a later call answers -ESHUTDOWN at once;
 * the late completion frees the context with no answer. */
static void
test_probe_shutdown(void)
{
	struct fake_bdev *d0, *d1;
	struct spdk_jsonrpc_request *r0, *r1, *r;

	d0 = fb_new("d0", NULL, false);
	d1 = fb_new("d1", NULL, false);
	/* Answered by its timer before the hook runs. */
	r0 = ut_rpc("{\"name\":\"d1\",\"timeout_ms\":50}");
	ut_wait_ms(50);
	CU_ASSERT(is_error(r0, -ETIMEDOUT, "the read of block 0 of d1 did not end within 50 ms"));
	r1 = ut_rpc("{\"name\":\"d0\",\"timeout_ms\":100}");
	CU_ASSERT(probes_listed() == 2);
	/* The fired timer unregistered itself; r1's is still registered. */
	CU_ASSERT(probes_timed() == 1);

	dnv_tgt_probe_shutdown();
	CU_ASSERT(is_error(r1, -ESHUTDOWN, "the application is shutting down"));
	CU_ASSERT(r0->answers == 1);
	CU_ASSERT(probes_listed() == 2 && d0->opens == 1 && d1->opens == 1);
	/* The timer is gone: nothing more is answered. */
	CU_ASSERT(probes_timed() == 0);
	ut_wait_ms(200);
	CU_ASSERT(r1->answers == 1);

	r = ut_rpc("{\"name\":\"d0\"}");
	CU_ASSERT(is_error(r, -ESHUTDOWN, "the application is shutting down"));
	CU_ASSERT(d0->opens == 1 && d0->closes == 0 && d0->submits == 1);

	/* The late completions. */
	io_ok(io_first(d0));
	io_complete(io_first(d1), SPDK_BDEV_IO_STATUS_FAILED, 0, 0);
	CU_ASSERT(r1->answers == 1 && r0->answers == 1);
	poll_threads();
	CU_ASSERT(probes_listed() == 0);
	CU_ASSERT(d0->opens == 0 && d0->nch == 0 && d1->opens == 0 && d1->nch == 0);
	ut_teardown();
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;
	unsigned int nfail;
	int i;

	CU_initialize_registry();
	suite = CU_add_suite("tgt_probe", NULL, NULL);
	CU_ADD_TEST(suite, test_probe_ok);
	CU_ADD_TEST(suite, test_probe_params);
	CU_ADD_TEST(suite, test_probe_no_bdev);
	CU_ADD_TEST(suite, test_probe_read_error);
	CU_ADD_TEST(suite, test_probe_timeout_then_completion);
	CU_ADD_TEST(suite, test_probe_second_call);
	CU_ADD_TEST(suite, test_probe_nomem);
	CU_ADD_TEST(suite, test_probe_shutdown);

	allocate_threads(1);
	set_thread(0);
	nfail = spdk_ut_run_tests(argc, argv, NULL);
	if (nfail == 0) {
		set_thread(0);
		poll_threads();
		free_threads();
	}
	for (i = 0; i < g_nreqs; i++) {
		free(g_reqs[i]);
	}
	return (int)nfail;
}
