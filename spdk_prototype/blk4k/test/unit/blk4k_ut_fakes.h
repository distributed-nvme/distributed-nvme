/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Fakes shared by blk4k_io_ut.c and blk4k_ctl_ut.c (blk4k/design/DESIGN.md
 * 10): the bdev layer below the adapter, written for these tests, after the
 * concat's (concat/test/unit/concat_ut_fakes.h).
 *
 *  - Bases are fake bdevs ("fake bases") of 512-byte blocks, each with an
 *    io_device of its own for its channels, so that SPDK's real thread
 *    library hands out base channels and counts them.
 *  - Every base IO the adapter sends is recorded with its type, offset,
 *    count, iovecs and thread; the test completes it with a chosen status
 *    (fio_complete), on the thread that sent it.
 *  - A refused submit (-ENOMEM) queues an io_wait entry. As in SPDK, every
 *    spdk_bdev_free_io runs the entries of its thread at once, on its own
 *    call stack; wait_fire runs the oldest entry otherwise.
 *  - Descriptors record the thread of each open, claim and close; REMOVE is
 *    sent by message to the opening thread (fb_remove), as SPDK does. A
 *    close checks that no base channel is left (DESIGN 6: close last).
 *  - The status calls (set_base_io_status, ...) behave as SPDK documents
 *    them, on the test's own spdk_bdev_io objects.
 *  - Host IO: spdk_bdev_io objects with the adapter's driver context (filled
 *    with bytes of 1, as a reused pooled spdk_bdev_io may hold anything) and
 *    a record of their completion (struct host).
 *
 * Include it after the module sources (it calls dnv_blk4k_get_ctx_size).
 */
#ifndef BLK4K_UT_FAKES_H
#define BLK4K_UT_FAKES_H

#include "spdk/nvme_spec.h"

#define UT_HELPER	static __attribute__((unused))

#define FB_MAX		16
#define UT_NTHREADS	4
#define UT_BS		512
#define UT_ABS		4096
#define UT_ALL_THREADS	99
#define OBDEV_MAX	8

static struct spdk_bdev_module g_fake_module = { .name = "fake" };

/* ------------------------------------------------------------------ */
/* Threads                                                             */
/* ------------------------------------------------------------------ */

/* Index of the current simulated thread, or -1. */
static int
ut_thread(void)
{
	struct spdk_thread *t = spdk_get_thread();
	uint32_t i;

	for (i = 0; i < g_ut_num_threads; i++) {
		if (g_ut_threads[i].thread == t) {
			return (int)i;
		}
	}
	return -1;
}

/* ------------------------------------------------------------------ */
/* Fake bases and descriptors                                          */
/* ------------------------------------------------------------------ */

struct fake_desc;

struct fake_base {
	struct spdk_bdev	bdev;
	char			name[32];
	int			devtag;		/* io_device of its channels */
	bool			exists;
	bool			removing;	/* REMOVE sent: no new open */
	int			opens;
	int			writers;
	struct fake_desc	*claim;
	int			claim_thread;
	int			nch;		/* channels alive */
	int			fail_ch_thread;	/* get_io_channel fails there (-1 none) */
	int			enomem;		/* refuse the next submits with -ENOMEM */
	int			submit_rc;	/* refuse every submit with this */
	int			open_thread;
	int			close_thread;
	int			closes;
	int			nch_at_close;	/* channels alive when the last close came */
};
static struct fake_base g_fb[FB_MAX];
static int g_nfb;

struct fake_desc {
	struct fake_base	*fb;		/* NULL: a descriptor of another bdev (an adapter) */
	struct spdk_bdev	*bdev;
	spdk_bdev_event_cb_t	cb;
	void			*ctx;
	bool			write;
	int			thread;
	bool			closed;
	struct fake_desc	*next_all;
};
static struct fake_desc *g_all_descs;

/* Other bdevs the fakes know (the adapters a test registered). */
struct obdev {
	struct spdk_bdev	*bdev;
	bool			unregistering;
	bool			claimed;	/* claimed by someone else: a write open fails with -EPERM */
	struct fake_desc	*claim;		/* claimed through a descriptor (an adapter over it) */
	int			opens;
};
static struct obdev g_obdev[OBDEV_MAX];

static int
fb_ch_create(void *dev, void *buf)
{
	struct fake_base *fb = SPDK_CONTAINEROF(dev, struct fake_base, devtag);

	fb->nch++;
	return 0;
}

static void
fb_ch_destroy(void *dev, void *buf)
{
	struct fake_base *fb = SPDK_CONTAINEROF(dev, struct fake_base, devtag);

	fb->nch--;
}

/* A fake base of that many 512-byte blocks with native read, write, Unmap,
 * Write Zeroes, flush and reset, no limits. On thread 0. */
UT_HELPER struct fake_base *
fb_new(const char *name, uint64_t blocks)
{
	struct fake_base *fb;

	SPDK_CU_ASSERT_FATAL(g_nfb < FB_MAX);
	fb = &g_fb[g_nfb++];
	memset(fb, 0, sizeof(*fb));
	snprintf(fb->name, sizeof(fb->name), "%s", name);
	fb->bdev.name = fb->name;
	fb->bdev.blocklen = UT_BS;
	fb->bdev.blockcnt = blocks;
	fb->bdev.write_unit_size = 1;
	fb->bdev.module = &g_fake_module;
	fb->bdev.io_type_supported = (1u << SPDK_BDEV_IO_TYPE_READ) | (1u << SPDK_BDEV_IO_TYPE_WRITE) |
				     (1u << SPDK_BDEV_IO_TYPE_UNMAP) |
				     (1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES) |
				     (1u << SPDK_BDEV_IO_TYPE_FLUSH) |
				     (1u << SPDK_BDEV_IO_TYPE_RESET);
	spdk_uuid_generate(&fb->bdev.uuid);
	fb->exists = true;
	fb->fail_ch_thread = -1;
	fb->claim_thread = -1;
	fb->open_thread = -1;
	fb->close_thread = -1;
	fb->nch_at_close = -1;
	set_thread(0);
	spdk_io_device_register(&fb->devtag, fb_ch_create, fb_ch_destroy, 8, fb->name);
	return fb;
}

/* End of a test: every base is closed and has no channel. */
UT_HELPER void
fb_free_all(void)
{
	struct fake_desc *d;
	int i;

	set_thread(0);
	poll_threads();
	for (i = 0; i < g_nfb; i++) {
		CU_ASSERT(g_fb[i].nch == 0);
		CU_ASSERT(g_fb[i].opens == 0);
		CU_ASSERT(g_fb[i].claim == NULL);
		spdk_io_device_unregister(&g_fb[i].devtag, NULL);
	}
	poll_threads();
	g_nfb = 0;
	while ((d = g_all_descs) != NULL) {
		g_all_descs = d->next_all;
		free(d);
	}
}

static struct fake_base *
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

static struct fake_base *
fb_by_name(const char *name)
{
	int i;

	for (i = 0; i < g_nfb; i++) {
		if (g_fb[i].exists && strcmp(g_fb[i].name, name) == 0) {
			return &g_fb[i];
		}
	}
	return NULL;
}

static struct obdev *
obdev_by_name(const char *name)
{
	int i;

	for (i = 0; i < OBDEV_MAX; i++) {
		if (g_obdev[i].bdev != NULL && strcmp(g_obdev[i].bdev->name, name) == 0) {
			return &g_obdev[i];
		}
	}
	return NULL;
}

UT_HELPER struct obdev *
obdev_by_bdev(const struct spdk_bdev *bdev)
{
	int i;

	for (i = 0; i < OBDEV_MAX; i++) {
		if (g_obdev[i].bdev == bdev) {
			return &g_obdev[i];
		}
	}
	return NULL;
}

static void
fb_deliver_remove(void *arg)
{
	struct fake_desc *d = arg;

	if (!d->closed) {
		d->cb(SPDK_BDEV_EVENT_REMOVE, d->bdev, d->ctx);
	}
}

/* The base goes away: REMOVE to every open descriptor, by message to its
 * thread; no new open. */
UT_HELPER void
fb_remove(struct fake_base *fb)
{
	struct fake_desc *d;

	fb->removing = true;
	for (d = g_all_descs; d != NULL; d = d->next_all) {
		if (d->fb == fb && !d->closed) {
			spdk_thread_send_msg(g_ut_threads[d->thread].thread, fb_deliver_remove, d);
		}
	}
}

/* An event of another type to every open descriptor of the base, at once. */
UT_HELPER void
fb_event(struct fake_base *fb, enum spdk_bdev_event_type type)
{
	struct fake_desc *d;

	for (d = g_all_descs; d != NULL; d = d->next_all) {
		if (d->fb == fb && !d->closed) {
			set_thread(d->thread);
			d->cb(type, d->bdev, d->ctx);
		}
	}
}

struct spdk_bdev *
spdk_bdev_get_by_name(const char *name)
{
	struct fake_base *fb = fb_by_name(name);
	struct obdev *o;

	if (fb != NULL) {
		return &fb->bdev;
	}
	o = obdev_by_name(name);
	return o != NULL ? o->bdev : NULL;
}

int
spdk_bdev_open_ext(const char *name, bool write, spdk_bdev_event_cb_t cb, void *ctx,
		   struct spdk_bdev_desc **out)
{
	struct fake_base *fb = fb_by_name(name);
	struct fake_desc *d;
	struct obdev *o = NULL;

	CU_ASSERT(cb != NULL);
	if (fb == NULL) {
		o = obdev_by_name(name);
		if (o == NULL || o->unregistering) {
			return -ENODEV;
		}
		if (write && (o->claimed || o->claim != NULL)) {
			return -EPERM;
		}
	} else {
		if (fb->removing) {
			return -ENODEV;
		}
		if (write && fb->claim != NULL) {
			return -EPERM;
		}
	}
	d = calloc(1, sizeof(*d));
	SPDK_CU_ASSERT_FATAL(d != NULL);
	d->fb = fb;
	d->bdev = fb != NULL ? &fb->bdev : o->bdev;
	d->cb = cb;
	d->ctx = ctx;
	d->write = write;
	d->thread = ut_thread();
	d->next_all = g_all_descs;
	g_all_descs = d;
	if (fb != NULL) {
		fb->opens++;
		fb->writers += write ? 1 : 0;
		fb->open_thread = d->thread;
	} else {
		o->opens++;
	}
	*out = (struct spdk_bdev_desc *)d;
	return 0;
}

void
spdk_bdev_close(struct spdk_bdev_desc *desc)
{
	struct fake_desc *d = (struct fake_desc *)desc;
	struct fake_base *fb = d->fb;
	struct obdev *o;

	CU_ASSERT(!d->closed);
	CU_ASSERT(d->thread == ut_thread());
	d->closed = true;
	if (fb == NULL) {
		o = obdev_by_bdev(d->bdev);
		if (o != NULL) {
			o->opens--;
			if (o->claim == d) {
				o->claim = NULL;
			}
		}
		return;
	}
	fb->opens--;
	fb->writers -= d->write ? 1 : 0;
	if (fb->claim == d) {
		fb->claim = NULL;
	}
	fb->closes++;
	fb->close_thread = ut_thread();
	/* DESIGN 6: the base is closed only after every adapter channel has
	 * put its base channel. */
	fb->nch_at_close = fb->nch;
	CU_ASSERT(fb->nch == 0);
}

struct spdk_bdev *
spdk_bdev_desc_get_bdev(struct spdk_bdev_desc *desc)
{
	return ((struct fake_desc *)desc)->bdev;
}

void
spdk_bdev_claim_opts_init(struct spdk_bdev_claim_opts *opts, size_t size)
{
	memset(opts, 0, size);
	opts->opts_size = size;
}

int
spdk_bdev_module_claim_bdev_desc(struct spdk_bdev_desc *desc, enum spdk_bdev_claim_type type,
				 struct spdk_bdev_claim_opts *opts, struct spdk_bdev_module *module)
{
	struct fake_desc *d = (struct fake_desc *)desc;
	struct fake_base *fb = d->fb;
	struct obdev *o;

	CU_ASSERT(type == SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE);
	CU_ASSERT(module != NULL && strcmp(module->name, "dnv_blk4k") == 0);
	CU_ASSERT(opts != NULL && strncmp(opts->name, "dnv_blk4k ", 10) == 0);
	if (fb == NULL) {
		/* Another adapter as the base. */
		o = obdev_by_bdev(d->bdev);
		SPDK_CU_ASSERT_FATAL(o != NULL);
		if (o->claim != NULL || o->claimed) {
			return -EPERM;
		}
		o->claim = d;
		return 0;
	}
	/* READ_MANY_WRITE_ONE (claim_verify_rwo): no other claim, no other
	 * writer. */
	if (fb->claim != NULL || fb->writers > (d->write ? 1 : 0)) {
		return -EPERM;
	}
	fb->claim = d;
	fb->claim_thread = ut_thread();
	return 0;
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

uint32_t
spdk_bdev_get_md_size(const struct spdk_bdev *bdev)
{
	return bdev->md_len;
}

enum spdk_dif_type
spdk_bdev_get_dif_type(const struct spdk_bdev *bdev)
{
	return bdev->dif_type;
}

struct spdk_io_channel *
spdk_bdev_get_io_channel(struct spdk_bdev_desc *desc)
{
	struct fake_desc *d = (struct fake_desc *)desc;
	struct fake_base *fb = d->fb;

	SPDK_CU_ASSERT_FATAL(fb != NULL);
	CU_ASSERT(!d->closed);
	if (fb->fail_ch_thread == UT_ALL_THREADS || fb->fail_ch_thread == ut_thread()) {
		return NULL;
	}
	return spdk_get_io_channel(&fb->devtag);
}

/* ------------------------------------------------------------------ */
/* Base IO                                                             */
/* ------------------------------------------------------------------ */

enum { FOP_READ, FOP_WRITE, FOP_UNMAP, FOP_WZ, FOP_FLUSH, FOP_RESET };

struct fake_io {
	struct spdk_bdev_io		bio;	/* first: freed by spdk_bdev_free_io */
	struct fake_base		*fb;
	int				op;
	uint64_t			off;
	uint64_t			num;
	struct iovec			*iovs;
	int				iovcnt;
	int				thread;
	spdk_bdev_io_completion_cb	cb;
	void				*cb_arg;
	TAILQ_ENTRY(fake_io)		link;
};
static TAILQ_HEAD(, fake_io) g_fios = TAILQ_HEAD_INITIALIZER(g_fios);
static int g_nfios;
static int g_nsubmits;		/* base IOs accepted */
static int g_ncalls;		/* base submit calls, refused ones included */

static int
fake_submit(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, int op, struct iovec *iovs,
	    int iovcnt, uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	struct fake_desc *d = (struct fake_desc *)desc;
	struct fake_base *fb = d->fb;
	struct fake_io *f;

	g_ncalls++;
	SPDK_CU_ASSERT_FATAL(fb != NULL);
	CU_ASSERT(!d->closed);
	CU_ASSERT(d->write);
	SPDK_CU_ASSERT_FATAL(ch != NULL);
	/* The base's own channel, on this thread. */
	CU_ASSERT(spdk_io_channel_get_io_device(ch) == &fb->devtag);
	CU_ASSERT(spdk_io_channel_get_thread(ch) == spdk_get_thread());
	if (op != FOP_RESET) {
		CU_ASSERT(num > 0);
		/* DESIGN 3.1: nothing reaches the base's tail. */
		CU_ASSERT(off + num <= fb->bdev.blockcnt - fb->bdev.blockcnt % 8);
	}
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
	f->fb = fb;
	f->op = op;
	f->off = off;
	f->num = num;
	f->iovs = iovs;
	f->iovcnt = iovcnt;
	f->thread = ut_thread();
	f->cb = cb;
	f->cb_arg = cb_arg;
	TAILQ_INSERT_TAIL(&g_fios, f, link);
	g_nfios++;
	g_nsubmits++;
	return 0;
}

int
spdk_bdev_readv_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, struct iovec *iov,
		       int iovcnt, uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb,
		       void *cb_arg)
{
	CU_ASSERT(iov != NULL && iovcnt > 0 && iov[0].iov_base != NULL);
	return fake_submit(desc, ch, FOP_READ, iov, iovcnt, off, num, cb, cb_arg);
}

int
spdk_bdev_writev_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, struct iovec *iov,
			int iovcnt, uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb,
			void *cb_arg)
{
	CU_ASSERT(iov != NULL && iovcnt > 0);
	return fake_submit(desc, ch, FOP_WRITE, iov, iovcnt, off, num, cb, cb_arg);
}

int
spdk_bdev_unmap_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, uint64_t off,
		       uint64_t num, spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	return fake_submit(desc, ch, FOP_UNMAP, NULL, 0, off, num, cb, cb_arg);
}

int
spdk_bdev_write_zeroes_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch,
			      uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	return fake_submit(desc, ch, FOP_WZ, NULL, 0, off, num, cb, cb_arg);
}

int
spdk_bdev_flush_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, uint64_t off,
		       uint64_t num, spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	return fake_submit(desc, ch, FOP_FLUSH, NULL, 0, off, num, cb, cb_arg);
}

int
spdk_bdev_reset(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch,
		spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	return fake_submit(desc, ch, FOP_RESET, NULL, 0, 0, 0, cb, cb_arg);
}

static void wait_run_thread(int t);

/* As SPDK's: the freed bdev_io goes to this thread's cache, and the io_wait
 * entries queued on this thread run at once, on this call stack (see
 * wait_run_thread). */
void
spdk_bdev_free_io(struct spdk_bdev_io *bio)
{
	free(bio);
	wait_run_thread(ut_thread());
}

/* The oldest recorded base IO of fb (any base if NULL) and op (any if
 * < 0), or NULL. */
UT_HELPER struct fake_io *
fio_find(struct fake_base *fb, int op)
{
	struct fake_io *f;

	TAILQ_FOREACH(f, &g_fios, link) {
		if ((fb == NULL || f->fb == fb) && (op < 0 || f->op == op)) {
			return f;
		}
	}
	return NULL;
}

/*
 * Complete a base IO on its thread with a status. Detail: NVME_ERROR:
 * a = sct, b = sc (cdw0 0x1234); AIO_ERROR: a = the result; SCSI_ERROR:
 * a = sc, b = sk (asc 0x11, ascq 0x22). The adapter frees it.
 */
UT_HELPER void
fio_complete(struct fake_io *f, int status, int a, int b)
{
	SPDK_CU_ASSERT_FATAL(f != NULL);
	TAILQ_REMOVE(&g_fios, f, link);
	g_nfios--;
	f->bio.internal.status = status;
	switch (status) {
	case SPDK_BDEV_IO_STATUS_NVME_ERROR:
		f->bio.internal.error.nvme.cdw0 = 0x1234;
		f->bio.internal.error.nvme.sct = a;
		f->bio.internal.error.nvme.sc = b;
		break;
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		f->bio.internal.error.aio_result = a;
		break;
	case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
		f->bio.internal.error.scsi.sc = a;
		f->bio.internal.error.scsi.sk = b;
		f->bio.internal.error.scsi.asc = 0x11;
		f->bio.internal.error.scsi.ascq = 0x22;
		break;
	default:
		break;
	}
	set_thread(f->thread);
	f->cb(&f->bio, status == SPDK_BDEV_IO_STATUS_SUCCESS, f->cb_arg);
}

UT_HELPER void
fio_ok(struct fake_io *f)
{
	fio_complete(f, SPDK_BDEV_IO_STATUS_SUCCESS, 0, 0);
}

/* io_wait entries, in order; each with its thread, base and queueing number. */
#define UT_MAX_WAITS 16
static struct spdk_bdev_io_wait_entry *g_waits[UT_MAX_WAITS];
static int g_wait_thread[UT_MAX_WAITS];
static uint64_t g_wait_seq[UT_MAX_WAITS];
static uint64_t g_wait_next_seq;
static int g_nwaits;
static int g_wait_runs;		/* entries run by spdk_bdev_free_io */

int
spdk_bdev_queue_io_wait(struct spdk_bdev *bdev, struct spdk_io_channel *ch,
			struct spdk_bdev_io_wait_entry *entry)
{
	struct fake_base *fb = fb_by_bdev(bdev);

	SPDK_CU_ASSERT_FATAL(fb != NULL);
	SPDK_CU_ASSERT_FATAL(g_nwaits < UT_MAX_WAITS);
	CU_ASSERT(entry->bdev == bdev);
	/* DESIGN 4.6: at the tail of the thread's queue (SPDK puts an entry
	 * with dep_unblock at the head); host_io leaves it 1 beforehand. */
	CU_ASSERT(!entry->dep_unblock);
	/* DESIGN 4.5: on the base's bdev and channel. */
	CU_ASSERT(spdk_io_channel_get_io_device(ch) == &fb->devtag);
	CU_ASSERT(spdk_io_channel_get_thread(ch) == spdk_get_thread());
	g_waits[g_nwaits] = entry;
	g_wait_thread[g_nwaits] = ut_thread();
	g_wait_seq[g_nwaits] = ++g_wait_next_seq;
	g_nwaits++;
	return 0;
}

/* Take entry i out of the queue and return it. */
static struct spdk_bdev_io_wait_entry *
wait_take(int i)
{
	struct spdk_bdev_io_wait_entry *e = g_waits[i];

	for (i = i + 1; i < g_nwaits; i++) {
		g_waits[i - 1] = g_waits[i];
		g_wait_thread[i - 1] = g_wait_thread[i];
		g_wait_seq[i - 1] = g_wait_seq[i];
	}
	g_nwaits--;
	return e;
}

/* The base has memory again: run the oldest waiting entry on its thread. */
UT_HELPER void
wait_fire(void)
{
	struct spdk_bdev_io_wait_entry *e;
	int t;

	SPDK_CU_ASSERT_FATAL(g_nwaits > 0);
	t = g_wait_thread[0];
	e = wait_take(0);
	set_thread(t);
	e->cb_fn(e->cb_arg);
}

/*
 * What spdk_bdev_free_io does after it puts the bdev_io into the thread's
 * cache: it runs, in order and on the caller's stack, the io_wait entries
 * queued on that thread, whatever their bdev. An entry queued again while
 * they run waits for the next free.
 */
static void
wait_run_thread(int t)
{
	struct spdk_bdev_io_wait_entry *e;
	uint64_t last = g_wait_next_seq;
	int i;

	for (;;) {
		for (i = 0; i < g_nwaits; i++) {
			if (g_wait_thread[i] == t && g_wait_seq[i] <= last) {
				break;
			}
		}
		if (i == g_nwaits) {
			return;
		}
		e = wait_take(i);
		g_wait_runs++;
		e->cb_fn(e->cb_arg);
		set_thread(t);
	}
}

/* ------------------------------------------------------------------ */
/* Status calls, as SPDK documents them                                 */
/* ------------------------------------------------------------------ */

enum spdk_bdev_io_status
spdk_bdev_io_set_nvme_status(struct spdk_bdev_io *bio, uint32_t cdw0, int sct, int sc)
{
	bio->internal.error.nvme.cdw0 = cdw0;
	bio->internal.error.nvme.sct = sct;
	bio->internal.error.nvme.sc = sc;
	if (sct == SPDK_NVME_SCT_GENERIC && sc == SPDK_NVME_SC_SUCCESS) {
		return SPDK_BDEV_IO_STATUS_SUCCESS;
	}
	if (sct == SPDK_NVME_SCT_GENERIC && sc == SPDK_NVME_SC_ABORTED_BY_REQUEST) {
		return SPDK_BDEV_IO_STATUS_ABORTED;
	}
	return SPDK_BDEV_IO_STATUS_NVME_ERROR;
}

static enum spdk_bdev_io_status
ut_set_scsi_status(struct spdk_bdev_io *bio, int sc, int sk, uint8_t asc, uint8_t ascq)
{
	bio->internal.error.scsi.sc = sc;
	bio->internal.error.scsi.sk = sk;
	bio->internal.error.scsi.asc = asc;
	bio->internal.error.scsi.ascq = ascq;
	return sc == 0 ? SPDK_BDEV_IO_STATUS_SUCCESS : SPDK_BDEV_IO_STATUS_SCSI_ERROR;
}

static enum spdk_bdev_io_status
ut_set_aio_status(struct spdk_bdev_io *bio, int aio_result)
{
	bio->internal.error.aio_result = aio_result;
	return aio_result == 0 ? SPDK_BDEV_IO_STATUS_SUCCESS : SPDK_BDEV_IO_STATUS_AIO_ERROR;
}

enum spdk_bdev_io_status
spdk_bdev_io_set_base_io_status(struct spdk_bdev_io *bio, const struct spdk_bdev_io *base)
{
	switch (base->internal.status) {
	case SPDK_BDEV_IO_STATUS_NVME_ERROR:
		return spdk_bdev_io_set_nvme_status(bio, base->internal.error.nvme.cdw0,
						    base->internal.error.nvme.sct,
						    base->internal.error.nvme.sc);
	case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
		return ut_set_scsi_status(bio, base->internal.error.scsi.sc,
					  base->internal.error.scsi.sk,
					  base->internal.error.scsi.asc,
					  base->internal.error.scsi.ascq);
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		return ut_set_aio_status(bio, base->internal.error.aio_result);
	default:
		return base->internal.status;
	}
}

/* ------------------------------------------------------------------ */
/* Host IO (IO to the adapter)                                          */
/* ------------------------------------------------------------------ */

struct host {
	int			status;		/* 0 pending, else the completion status */
	int			ncompl;
	int			thread;		/* thread of the completion */
	struct spdk_io_channel	*ch;
	bool			got_buf;
	uint64_t		buf_len;
	struct iovec		iov[4];
};

static char g_hbuf[UT_ABS * 64];

UT_HELPER struct spdk_bdev_io *
host_io(struct spdk_bdev *abdev, int type, uint64_t off, uint64_t num)
{
	struct spdk_bdev_io *b;
	struct host *h;

	b = calloc(1, sizeof(*b) + (size_t)dnv_blk4k_get_ctx_size() + sizeof(struct host));
	SPDK_CU_ASSERT_FATAL(b != NULL);
	/* As a pooled spdk_bdev_io: the layer does not clear driver_ctx
	 * between uses. Bytes of 1 leave every bool true and every pointer
	 * unusable, so the module must set each field before it reads it. */
	memset(b->driver_ctx, 1, (size_t)dnv_blk4k_get_ctx_size());
	h = (struct host *)(b->driver_ctx + dnv_blk4k_get_ctx_size());
	b->type = type;
	b->bdev = abdev;
	b->u.bdev.offset_blocks = off;
	b->u.bdev.num_blocks = num;
	h->iov[0].iov_base = g_hbuf;
	h->iov[0].iov_len = sizeof(g_hbuf);
	b->u.bdev.iovs = h->iov;
	b->u.bdev.iovcnt = 1;
	return b;
}

static struct host *
host_of(struct spdk_bdev_io *b)
{
	return (struct host *)(b->driver_ctx + dnv_blk4k_get_ctx_size());
}

UT_HELPER void
host_submit(int thread, struct spdk_io_channel *ch, struct spdk_bdev_io *b)
{
	set_thread(thread);
	host_of(b)->ch = ch;
	dnv_blk4k_submit_request(ch, b);
}

void
spdk_bdev_io_complete(struct spdk_bdev_io *b, enum spdk_bdev_io_status status)
{
	struct host *h = host_of(b);

	/* DESIGN 4.4: never NOMEM. */
	CU_ASSERT(status != SPDK_BDEV_IO_STATUS_NOMEM);
	CU_ASSERT(status != SPDK_BDEV_IO_STATUS_PENDING);
	CU_ASSERT(h->ncompl == 0);
	h->ncompl++;
	h->status = status;
	h->thread = ut_thread();
	b->internal.status = status;
}

void
spdk_bdev_io_get_buf(struct spdk_bdev_io *b, spdk_bdev_io_get_buf_cb cb, uint64_t len)
{
	struct host *h = host_of(b);

	h->got_buf = true;
	h->buf_len = len;
	b->u.bdev.iovs[0].iov_base = g_hbuf;
	cb(h->ch, b, true);
}

#endif /* BLK4K_UT_FAKES_H */
