/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Fakes shared by gate_io_ut.c and gate_ctl_ut.c (gate/design/DESIGN.md 11):
 * the bdev layer around the gate and SPDK's JSON-RPC server, written for
 * these tests.
 *
 *  - Bases are fake bdevs ("fake bases"), each with an io_device of its own
 *    for its channels, so that SPDK's real thread library hands out base
 *    channels and counts them.
 *  - Every base IO the gate sends is queued and logged in submit order; the
 *    test completes it with a chosen status (fio_complete), on the thread
 *    that sent it.
 *  - A refused submit (-ENOMEM, on request) queues an io_wait entry. As in
 *    SPDK, every spdk_bdev_free_io runs the entries of its thread at once,
 *    on its own call stack; wait_fire runs the oldest entry otherwise.
 *  - Descriptors record the thread of each open, claim and close; REMOVE is
 *    sent by message to the opening thread (fb_remove), as SPDK does.
 *  - A base takes the gates' READ_MANY_WRITE_SHARED claim as SPDK does: a
 *    claim promotes its read-only descriptor to writing; refused while an
 *    unclaimed base has a writer open, or with another key; a claimed base
 *    refuses a write open; a close releases that descriptor's claim alone.
 *  - The gates the module registers are "other bdevs" (obdev): a write open
 *    of a claimed one fails with -EPERM; unregister only records the call.
 *  - Host IO: spdk_bdev_io objects with the gate's driver context and a
 *    record of their completion (struct host).
 *  - dnv_mirror_lease_flag returns a flag the test sets, and
 *    dnv_mirror_lease_valid_until an expiry the test sets (never, unless a
 *    test moves it).
 *  - JSON-RPC requests are faked; answers are written with SPDK's JSON
 *    library and kept as text.
 *
 * Include it after the module sources (it calls dnv_gate_get_ctx_size).
 */
#ifndef GATE_UT_FAKES_H
#define GATE_UT_FAKES_H

#include "spdk/nvme_spec.h"

#define UT_HELPER	static __attribute__((unused))

#define FB_MAX		32
#define UT_NTHREADS	4
#define UT_BS		4096
#define OBDEV_MAX	8
#define UT_LOG_MAX	4096

/* NVMe statuses as the gate packs them. */
#define ST_ANA		DNV_GATE_ST_ANA_INACCESSIBLE
#define ST_IDE		DNV_GATE_ST_INTERNAL_ERROR
#define ST_OK		DNV_GATE_ST_SUCCESS
#define ST_ABORTED	DNV_GATE_ST(SPDK_NVME_SCT_GENERIC, SPDK_NVME_SC_ABORTED_BY_REQUEST)
#define ST_CAP		DNV_GATE_ST(SPDK_NVME_SCT_GENERIC, SPDK_NVME_SC_CAPACITY_EXCEEDED)

static struct spdk_bdev_module g_fake_module = { .name = "fake" };

/* ------------------------------------------------------------------ */
/* Threads                                                             */
/* ------------------------------------------------------------------ */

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
/* The lease flag (dnv_mirror)                                          */
/* ------------------------------------------------------------------ */

static volatile int g_lease_flag;
static volatile uint64_t g_lease_until = UINT64_MAX;
static char g_lease_group[64];
static uint64_t g_lease_term;

const volatile int *
dnv_mirror_lease_flag(const char *group, uint64_t term)
{
	snprintf(g_lease_group, sizeof(g_lease_group), "%s", group);
	g_lease_term = term;
	return &g_lease_flag;
}

const volatile uint64_t *
dnv_mirror_lease_valid_until(const char *group, uint64_t term)
{
	return &g_lease_until;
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
	/* The shared claim: one descriptor that holds it (NULL when none
	 * does), how many hold it, and its key. */
	struct fake_desc	*claim;
	int			claims;
	uint64_t		claim_key;
	int			nch;		/* channels alive */
	int			enomem;		/* refuse the next submits with -ENOMEM */
	int			submit_rc;	/* refuse every submit with this */
	int			closes;
	uint64_t		close_seq;
	int			close_thread;
};
static struct fake_base g_fb[FB_MAX];
static int g_nfb;

struct fake_desc {
	struct fake_base	*fb;		/* NULL: a descriptor of a gate */
	struct spdk_bdev	*bdev;
	spdk_bdev_event_cb_t	cb;
	void			*ctx;
	bool			write;
	bool			claimed;	/* holds the base's shared claim */
	int			thread;
	bool			closed;
	struct fake_desc	*next_all;
};
static struct fake_desc *g_all_descs;
static uint64_t g_seq;

/* The gates the module registered. */
struct obdev {
	struct spdk_bdev	*bdev;
	bool			unregistering;
	bool			claimed;	/* a write open fails with -EPERM */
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

/* A fake base of that many blocks of UT_BS bytes, with native read, write,
 * Unmap, Write Zeroes and reset, and a UUID of its own. On thread 0. */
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
	fb->bdev.module = &g_fake_module;
	fb->bdev.io_type_supported = (1u << SPDK_BDEV_IO_TYPE_READ) | (1u << SPDK_BDEV_IO_TYPE_WRITE) |
				     (1u << SPDK_BDEV_IO_TYPE_UNMAP) |
				     (1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES) |
				     (1u << SPDK_BDEV_IO_TYPE_RESET);
	spdk_uuid_generate(&fb->bdev.uuid);
	fb->exists = true;
	fb->close_thread = -1;
	set_thread(0);
	spdk_io_device_register(&fb->devtag, fb_ch_create, fb_ch_destroy, 8, fb->name);
	return fb;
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

/* The base is gone for good (after a remove): no lookup finds it. */
UT_HELPER void
fb_gone(struct fake_base *fb)
{
	fb->exists = false;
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
		if (write && o->claimed) {
			return -EPERM;
		}
	} else {
		if (fb->removing) {
			return -ENODEV;
		}
		/* A claimed bdev refuses a new writer. */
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
	} else {
		o->opens++;
	}
	*out = (struct spdk_bdev_desc *)d;
	return 0;
}

/* Called on every close of a base descriptor (a test checks that no gate
 * channel still holds the base). */
static void (*g_close_hook)(struct fake_desc *d);

void
spdk_bdev_close(struct spdk_bdev_desc *desc)
{
	struct fake_desc *d = (struct fake_desc *)desc;
	struct fake_base *fb = d->fb;
	struct fake_desc *o2;
	struct obdev *o;

	CU_ASSERT(!d->closed);
	CU_ASSERT(d->thread == ut_thread());
	d->closed = true;
	if (fb == NULL) {
		o = obdev_by_bdev(d->bdev);
		if (o != NULL) {
			o->opens--;
		}
		return;
	}
	fb->opens--;
	fb->writers -= d->write ? 1 : 0;
	if (d->claimed) {
		/* The descriptor's claim goes with it; the bdev stays claimed
		 * while another descriptor holds the claim. */
		d->claimed = false;
		fb->claims--;
		if (fb->claim == d) {
			fb->claim = NULL;
			for (o2 = g_all_descs; o2 != NULL; o2 = o2->next_all) {
				if (o2->fb == fb && !o2->closed && o2->claimed) {
					fb->claim = o2;
					break;
				}
			}
		}
		if (fb->claims == 0) {
			fb->claim_key = 0;
		}
	}
	fb->closes++;
	fb->close_thread = ut_thread();
	fb->close_seq = ++g_seq;
	if (g_close_hook != NULL) {
		g_close_hook(d);
	}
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

	SPDK_CU_ASSERT_FATAL(fb != NULL);
	CU_ASSERT(type == SPDK_BDEV_CLAIM_READ_MANY_WRITE_SHARED);
	CU_ASSERT(module != NULL && strcmp(module->name, "dnv_gate") == 0);
	SPDK_CU_ASSERT_FATAL(opts != NULL);
	CU_ASSERT(strcmp(opts->name, "dnv_gate") == 0);
	CU_ASSERT(opts->shared_claim_key != 0);
	/* Opened read-only; the claim promotes it (once). */
	CU_ASSERT(!d->write);
	CU_ASSERT(!d->claimed);
	/* READ_MANY_WRITE_SHARED: unclaimed, no writer may be open; claimed,
	 * the key must be the claim's. */
	if (fb->claims == 0 ? fb->writers > 0 : opts->shared_claim_key != fb->claim_key) {
		return -EPERM;
	}
	d->claimed = true;
	d->write = true;
	fb->writers++;
	fb->claims++;
	fb->claim_key = opts->shared_claim_key;
	if (fb->claim == NULL) {
		fb->claim = d;
	}
	return 0;
}

const struct spdk_uuid *
spdk_bdev_get_uuid(const struct spdk_bdev *bdev)
{
	return &bdev->uuid;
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

bool
spdk_bdev_has_write_cache(const struct spdk_bdev *bdev)
{
	return bdev->write_cache != 0;
}

struct spdk_io_channel *
spdk_bdev_get_io_channel(struct spdk_bdev_desc *desc)
{
	struct fake_desc *d = (struct fake_desc *)desc;

	SPDK_CU_ASSERT_FATAL(d->fb != NULL);
	CU_ASSERT(!d->closed);
	return spdk_get_io_channel(&d->fb->devtag);
}

/* ------------------------------------------------------------------ */
/* Base IO                                                             */
/* ------------------------------------------------------------------ */

enum { FOP_READ, FOP_WRITE, FOP_UNMAP, FOP_WZ };

struct fake_io {
	struct spdk_bdev_io		bio;	/* first: freed by spdk_bdev_free_io */
	struct fake_base		*fb;
	int				op;
	uint64_t			off;
	uint64_t			num;
	int				thread;
	spdk_bdev_io_completion_cb	cb;
	void				*cb_arg;	/* the gate's IO */
	TAILQ_ENTRY(fake_io)		link;
};
static TAILQ_HEAD(, fake_io) g_fios = TAILQ_HEAD_INITIALIZER(g_fios);
static int g_nfios;

/* Every base submit, in order: the gate IO it carries. */
static void *g_log[UT_LOG_MAX];
static int g_nlog;

static int
fake_submit(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, int op, uint64_t off,
	    uint64_t num, spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	struct fake_desc *d = (struct fake_desc *)desc;
	struct fake_base *fb = d->fb;
	struct fake_io *f;

	SPDK_CU_ASSERT_FATAL(fb != NULL);
	CU_ASSERT(!d->closed);
	SPDK_CU_ASSERT_FATAL(ch != NULL);
	/* The base's own channel, on this thread. */
	CU_ASSERT(spdk_io_channel_get_io_device(ch) == &fb->devtag);
	CU_ASSERT(spdk_io_channel_get_thread(ch) == spdk_get_thread());
	CU_ASSERT(num > 0);
	CU_ASSERT(off + num <= fb->bdev.blockcnt);
	if (op == FOP_WRITE || op == FOP_UNMAP || op == FOP_WZ) {
		CU_ASSERT(d->write);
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
	f->thread = ut_thread();
	f->cb = cb;
	f->cb_arg = cb_arg;
	TAILQ_INSERT_TAIL(&g_fios, f, link);
	g_nfios++;
	SPDK_CU_ASSERT_FATAL(g_nlog < UT_LOG_MAX);
	g_log[g_nlog++] = cb_arg;
	return 0;
}

int
spdk_bdev_readv_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, struct iovec *iov,
		       int iovcnt, uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb,
		       void *cb_arg)
{
	CU_ASSERT(iov != NULL && iovcnt > 0 && iov[0].iov_base != NULL);
	return fake_submit(desc, ch, FOP_READ, off, num, cb, cb_arg);
}

int
spdk_bdev_writev_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, struct iovec *iov,
			int iovcnt, uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb,
			void *cb_arg)
{
	CU_ASSERT(iov != NULL && iovcnt > 0);
	return fake_submit(desc, ch, FOP_WRITE, off, num, cb, cb_arg);
}

int
spdk_bdev_unmap_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, uint64_t off,
		       uint64_t num, spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	return fake_submit(desc, ch, FOP_UNMAP, off, num, cb, cb_arg);
}

int
spdk_bdev_write_zeroes_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch,
			      uint64_t off, uint64_t num, spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	return fake_submit(desc, ch, FOP_WZ, off, num, cb, cb_arg);
}

static void wait_run_thread(int t);

/* As SPDK's: the io_wait entries queued on this thread run at once, on
 * this call stack. */
void
spdk_bdev_free_io(struct spdk_bdev_io *bio)
{
	free(bio);
	wait_run_thread(ut_thread());
}

/* The oldest queued base IO of fb (any base if NULL) and op (any if < 0). */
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

/* The queued base IO that carries gate IO b, or NULL. */
UT_HELPER struct fake_io *
fio_of(struct spdk_bdev_io *b)
{
	struct fake_io *f;

	TAILQ_FOREACH(f, &g_fios, link) {
		if (f->cb_arg == b) {
			return f;
		}
	}
	return NULL;
}

UT_HELPER int
fio_count(struct fake_base *fb)
{
	struct fake_io *f;
	int n = 0;

	TAILQ_FOREACH(f, &g_fios, link) {
		if (fb == NULL || f->fb == fb) {
			n++;
		}
	}
	return n;
}

/*
 * Complete a base IO on its thread with a status. Detail: NVME_ERROR:
 * a = sct, b = sc; AIO_ERROR: a = the result. The gate frees it.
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
		f->bio.internal.error.nvme.cdw0 = 0;
		f->bio.internal.error.nvme.sct = a;
		f->bio.internal.error.nvme.sc = b;
		break;
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		f->bio.internal.error.aio_result = a;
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

/* Complete every queued base IO with success, oldest first. */
UT_HELPER int
fio_ok_all(void)
{
	struct fake_io *f;
	int n = 0;

	while ((f = TAILQ_FIRST(&g_fios)) != NULL) {
		fio_ok(f);
		n++;
	}
	return n;
}

/* io_wait entries, in order; each with its thread and its queueing number. */
#define UT_MAX_WAITS 16
static struct spdk_bdev_io_wait_entry *g_waits[UT_MAX_WAITS];
static int g_wait_thread[UT_MAX_WAITS];
static uint64_t g_wait_seq[UT_MAX_WAITS];
static uint64_t g_wait_next_seq;
static int g_nwaits;

int
spdk_bdev_queue_io_wait(struct spdk_bdev *bdev, struct spdk_io_channel *ch,
			struct spdk_bdev_io_wait_entry *entry)
{
	struct fake_base *fb = fb_by_bdev(bdev);

	SPDK_CU_ASSERT_FATAL(fb != NULL);
	SPDK_CU_ASSERT_FATAL(g_nwaits < UT_MAX_WAITS);
	CU_ASSERT(entry->bdev == bdev);
	CU_ASSERT(spdk_io_channel_get_io_device(ch) == &fb->devtag);
	g_waits[g_nwaits] = entry;
	g_wait_thread[g_nwaits] = ut_thread();
	g_wait_seq[g_nwaits] = ++g_wait_next_seq;
	g_nwaits++;
	return 0;
}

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

/* What spdk_bdev_free_io does after it caches the bdev_io: run, in order
 * and on the caller's stack, the io_wait entries queued on that thread. An
 * entry queued again while they run waits for the next free. */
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

enum spdk_bdev_io_status
spdk_bdev_io_set_aio_status(struct spdk_bdev_io *bio, int aio_result)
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
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		return spdk_bdev_io_set_aio_status(bio, base->internal.error.aio_result);
	default:
		return base->internal.status;
	}
}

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
	*cdw0 = bio->internal.error.nvme.cdw0;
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
/* The bdev layer above the gate                                        */
/* ------------------------------------------------------------------ */

static int g_register_rc;
/* Fail spdk_bdev_register after the bdev is registered: the layer then
 * unregisters it by itself (spdk_bdev_register's later failures). */
static int g_register_late_rc;
static int g_unregister_calls;
static int g_destruct_done;
static uint64_t g_unregister_seq;

void
spdk_bdev_module_list_add(struct spdk_bdev_module *bdev_module)
{
}

int
spdk_bdev_register(struct spdk_bdev *bdev)
{
	int i;

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	if (g_register_rc != 0) {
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
	if (g_register_late_rc != 0) {
		/* The layer's own spdk_bdev_unregister: a second one fails the
		 * check in spdk_bdev_unregister. */
		g_obdev[i].unregistering = true;
		return g_register_late_rc;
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
	CU_ASSERT(cb_fn == NULL);
	o->unregistering = true;
	g_unregister_calls++;
	g_unregister_seq = ++g_seq;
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
/* Host IO (IO to the gate)                                             */
/* ------------------------------------------------------------------ */

struct host {
	int			status;		/* the bdev status; valid when ncompl > 0 */
	int			ncompl;
	int			thread;		/* thread of the completion */
	uint64_t		order;		/* completion order (g_seq) */
	struct spdk_io_channel	*ch;
	struct iovec		iov;
};

static char g_hbuf[UT_BS * 64];

UT_HELPER struct spdk_bdev_io *
host_io(struct spdk_bdev *gbdev, int type, uint64_t off, uint64_t num)
{
	struct spdk_bdev_io *b;
	struct host *h;

	b = calloc(1, sizeof(*b) + (size_t)dnv_gate_get_ctx_size() + sizeof(struct host));
	SPDK_CU_ASSERT_FATAL(b != NULL);
	h = (struct host *)(b->driver_ctx + dnv_gate_get_ctx_size());
	b->type = type;
	b->bdev = gbdev;
	b->u.bdev.offset_blocks = off;
	b->u.bdev.num_blocks = num;
	h->iov.iov_base = g_hbuf;
	h->iov.iov_len = sizeof(g_hbuf);
	b->u.bdev.iovs = &h->iov;
	b->u.bdev.iovcnt = 1;
	return b;
}

static struct host *
host_of(struct spdk_bdev_io *b)
{
	return (struct host *)(b->driver_ctx + dnv_gate_get_ctx_size());
}

UT_HELPER void
host_submit(int thread, struct spdk_io_channel *ch, struct spdk_bdev_io *b)
{
	set_thread(thread);
	host_of(b)->ch = ch;
	dnv_gate_submit_request(ch, b);
}

UT_HELPER bool
host_done(struct spdk_bdev_io *b)
{
	return host_of(b)->ncompl > 0;
}

/* The NVMe status the target would send for a completed host IO. */
UT_HELPER uint16_t
host_st(struct spdk_bdev_io *b)
{
	uint32_t cdw0;
	int sct, sc;

	CU_ASSERT(host_done(b));
	spdk_bdev_io_get_nvme_status(b, &cdw0, &sct, &sc);
	return DNV_GATE_ST(sct, sc);
}

void
spdk_bdev_io_complete(struct spdk_bdev_io *b, enum spdk_bdev_io_status status)
{
	struct host *h = host_of(b);

	/* DESIGN 15 point 2: never NOMEM. */
	CU_ASSERT(status != SPDK_BDEV_IO_STATUS_NOMEM);
	CU_ASSERT(status != SPDK_BDEV_IO_STATUS_PENDING);
	CU_ASSERT(h->ncompl == 0);
	/* On the thread that submitted it (DESIGN 2). */
	CU_ASSERT(h->ch == NULL || spdk_io_channel_get_thread(h->ch) == spdk_get_thread());
	h->ncompl++;
	h->status = status;
	h->thread = ut_thread();
	h->order = ++g_seq;
	b->internal.status = status;
}

void
spdk_bdev_io_complete_nvme_status(struct spdk_bdev_io *b, uint32_t cdw0, int sct, int sc)
{
	spdk_bdev_io_complete(b, spdk_bdev_io_set_nvme_status(b, cdw0, sct, sc));
}

void
spdk_bdev_io_get_buf(struct spdk_bdev_io *b, spdk_bdev_io_get_buf_cb cb, uint64_t len)
{
	struct host *h = host_of(b);

	CU_ASSERT(len == b->u.bdev.num_blocks * UT_BS);
	b->u.bdev.iovs[0].iov_base = g_hbuf;
	cb(h->ch, b, true);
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
static int g_nrpcs;

/* Runs before main (SPDK_RPC_REGISTER constructors): no CU_ASSERT here. */
void
spdk_rpc_register_method(const char *method, spdk_rpc_method_handler func, uint32_t state_mask)
{
	if (g_nrpcs < UT_MAX_RPCS) {
		g_rpc_names[g_nrpcs] = method;
		g_rpc_fns[g_nrpcs] = func;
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
UT_HELPER struct spdk_jsonrpc_request *
ut_rpc(const char *method, const char *params)
{
	static struct spdk_json_val vals[512];
	static char buf[8192];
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
UT_HELPER bool
ut_json_ok(struct spdk_jsonrpc_request *r)
{
	static struct spdk_json_val vals[4096];
	static char buf[65536];
	void *end = NULL;

	snprintf(buf, sizeof(buf), "%s", r->out);
	return spdk_json_parse(buf, strlen(buf), vals, SPDK_COUNTOF(vals), &end, 0) > 0;
}

UT_HELPER bool
has(const struct spdk_jsonrpc_request *r, const char *s)
{
	return strstr(r->out, s) != NULL;
}

/* ------------------------------------------------------------------ */
/* Helpers shared by both programs                                      */
/* ------------------------------------------------------------------ */

/* The result of an asynchronous call of the module. */
struct ut_res {
	int			done;
	int			rc;
	char			msg[DNV_GATE_MSG_LEN];
	struct dnv_gate_answer	ans;
	uint64_t		seq;
};

static void
ut_cb(void *cb_arg, int rc, const char *msg, const struct dnv_gate_answer *ans)
{
	struct ut_res *r = cb_arg;

	CU_ASSERT(ut_thread() == 0);
	r->done++;
	r->rc = rc;
	r->seq = ++g_seq;
	snprintf(r->msg, sizeof(r->msg), "%s", msg != NULL ? msg : "");
	CU_ASSERT((ans != NULL) == (rc == 0));
	if (ans != NULL) {
		r->ans = *ans;
	}
}

static char g_msg[DNV_GATE_MSG_LEN];

/* A gate of that many blocks, with base (or none), hold on error as
 * given; on thread 0. */
UT_HELPER struct dnv_gate *
ut_gate_new(const char *name, uint64_t blocks, const char *base, bool hold_on_error, int *rc)
{
	struct dnv_gate_create_args a = {
		.name = name,
		.num_blocks = blocks,
		.base = base,
		.has_hold_on_error = true,
		.hold_on_error = hold_on_error,
	};
	struct dnv_gate *g = NULL;

	set_thread(0);
	g_msg[0] = '\0';
	*rc = dnv_gate_create(&a, &g, g_msg, sizeof(g_msg));
	return *rc == 0 ? g : NULL;
}

/* The bdev layer's channels of the gate under test, one per thread. */
static struct dnv_gate *g_g;
static struct spdk_io_channel *g_gch[UT_NTHREADS];

UT_HELPER struct dnv_gate_channel *
gch(int t)
{
	return spdk_io_channel_get_ctx(g_gch[t]);
}

UT_HELPER void
ut_get_ch(int t)
{
	set_thread(t);
	g_gch[t] = spdk_get_io_channel(g_g);
	SPDK_CU_ASSERT_FATAL(g_gch[t] != NULL);
}

/* The layer puts its channels only with no IO outstanding: base IO a
 * mutant left behind is completed first (none is left in a passing run). */
UT_HELPER void
ut_put_all_ch(void)
{
	int t;

	poll_threads();
	if (fio_ok_all() != 0) {
		poll_threads();
	}
	for (t = 0; t < UT_NTHREADS; t++) {
		if (g_gch[t] != NULL) {
			set_thread(t);
			spdk_put_io_channel(g_gch[t]);
			g_gch[t] = NULL;
		}
	}
	poll_threads();
}

UT_HELPER struct spdk_bdev_io *
ut_io(int t, int type, uint64_t off, uint64_t num)
{
	struct spdk_bdev_io *b = host_io(&g_g->bdev, type, off, num);

	host_submit(t, g_gch[t], b);
	return b;
}

/* Run the threads, then advance the clock by ms in steps of 10 ms, running
 * them after each step. */
UT_HELPER void
ut_wait_ms(uint64_t ms)
{
	uint64_t i;

	poll_threads();
	for (i = 0; i < ms; i += 10) {
		spdk_delay_us(10000);
		poll_threads();
	}
}

/* Module calls on thread 0, then run the threads. */
UT_HELPER int
ut_suspend(const char *name, uint32_t ms, int action, uint16_t st, struct ut_res *r)
{
	memset(r, 0, sizeof(*r));
	set_thread(0);
	dnv_gate_suspend(name, ms, action >= 0, action >= 0 ? (enum dnv_gate_action)action :
			 DNV_GATE_ACTION_RESUME, st != 0, (uint32_t)DNV_GATE_SCT(st),
			 (uint32_t)DNV_GATE_SC(st), ut_cb, r);
	poll_threads();
	return r->done ? r->rc : 1;
}

UT_HELPER int
ut_resume(const char *name, const char *base, int ro, struct ut_res *r)
{
	memset(r, 0, sizeof(*r));
	set_thread(0);
	dnv_gate_resume(name, base, ro, ut_cb, r);
	poll_threads();
	return r->done ? r->rc : 1;
}

UT_HELPER int
ut_set_mode(const char *name, enum dnv_gate_mode mode, uint16_t st)
{
	struct ut_res r = {};

	set_thread(0);
	dnv_gate_set_mode(name, mode, st != 0, (uint32_t)DNV_GATE_SCT(st), (uint32_t)DNV_GATE_SC(st),
			  ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1);
	return r.rc;
}

UT_HELPER int
ut_attach(const char *name, const char *base, bool ro)
{
	struct ut_res r = {};

	set_thread(0);
	dnv_gate_attach(name, base, ro, ut_cb, &r);
	poll_threads();
	CU_ASSERT(r.done == 1);
	return r.rc;
}

/* Delete a gate the way the lab and the bdev layer do: the delete, then
 * (the layer) the channels go and destruct is called. ut_teardown checks
 * that every base is closed and has no channel. */
UT_HELPER void
ut_delete(struct dnv_gate *g)
{
	struct ut_res r = {};

	set_thread(0);
	dnv_gate_delete(g->name, ut_cb, &r);
	poll_threads();
	CU_ASSERT(g->unregistering);
	if (g == g_g) {
		ut_put_all_ch();
	}
	poll_threads();
	set_thread(0);
	CU_ASSERT(g->bdev.fn_table->destruct(g->bdev.ctxt) == 1);
	poll_threads();
	CU_ASSERT(r.done == 1);
	CU_ASSERT(r.rc == 0);
	if (g == g_g) {
		g_g = NULL;
	}
}

/* Host IO a test is done with. One that has not completed (a mutant, or a
 * failed check, left it at the base or in the gate) is kept until the
 * program ends, so that its late completion writes to live memory and the
 * failure shows as a failed check, not as a crash. */
static struct spdk_bdev_io *g_zombies[UT_LOG_MAX];
static int g_nzombies;

UT_HELPER void
free_ios(struct spdk_bdev_io **b, int n)
{
	int i;

	for (i = 0; i < n; i++) {
		if (b[i] != NULL && !host_done(b[i]) && g_nzombies < UT_LOG_MAX) {
			g_zombies[g_nzombies++] = b[i];
		} else {
			free(b[i]);
		}
		b[i] = NULL;
	}
}

/* main's end: after a failed test, threads may still hold the module's
 * pollers and channels and never exit; skip freeing them then. */
UT_HELPER int
ut_main_end(unsigned int nfail)
{
	int i;

	if (nfail == 0) {
		set_thread(0);
		poll_threads();
		free_threads();
	}
	for (i = 0; i < g_nzombies; i++) {
		free(g_zombies[i]);
	}
	return (int)nfail;
}

/* End of a test: no base IO left; the fakes reset. */
UT_HELPER void
ut_teardown(void)
{
	struct fake_desc *d;
	int i;

	set_thread(0);
	poll_threads();
	CU_ASSERT(TAILQ_EMPTY(&g_fios));
	CU_ASSERT(g_nwaits == 0);
	for (i = 0; i < g_nfb; i++) {
		CU_ASSERT(g_fb[i].nch == 0);
		CU_ASSERT(g_fb[i].opens == 0);
		CU_ASSERT(g_fb[i].claim == NULL && g_fb[i].claims == 0);
		spdk_io_device_unregister(&g_fb[i].devtag, NULL);
	}
	poll_threads();
	g_nfb = 0;
	while ((d = g_all_descs) != NULL) {
		g_all_descs = d->next_all;
		free(d);
	}
	memset(g_obdev, 0, sizeof(g_obdev));
	g_nlog = 0;
	g_lease_flag = 0;
	g_lease_until = UINT64_MAX;
	g_close_hook = NULL;
	g_register_rc = 0;
	g_register_late_rc = 0;
	g_unregister_calls = 0;
	g_destruct_done = 0;
	CU_ASSERT(dnv_gate_first() == NULL);
}

#endif /* GATE_UT_FAKES_H */
