/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Fakes shared by stripe_io_ut.c and stripe_ctl_ut.c
 * (stripe/design/DESIGN.md 12): the bdev layer around the stripe and SPDK's
 * JSON-RPC server, written for these tests. Both programs #include the three
 * module sources, so stripes and views are made by the module's own create.
 *
 *  - Members and sources are fake bdevs ("fake members"), each with an
 *    io_device of its own for its channels, so that SPDK's real thread
 *    library hands out member channels and counts them.
 *  - Every member IO the module sends is queued in submit order; the test
 *    completes it with a chosen status (fio_complete), on the thread that
 *    sent it.
 *  - A refused submit (-ENOMEM, on request) queues an io_wait entry. As in
 *    SPDK, every spdk_bdev_free_io runs the entries of its thread at once,
 *    on its own call stack; wait_fire runs the oldest entry otherwise.
 *  - Descriptors record the thread of each open, claim and close; REMOVE is
 *    sent by message to the opening thread (fm_remove), as SPDK does.
 *  - Claims follow SPDK's rules for the two types the module takes
 *    (spdk-26.09/lib/bdev/bdev.c, claim_verify_rwo and claim_verify_rom,
 *    and the write open of bdev_open): READ_MANY_WRITE_ONE needs a writable
 *    descriptor, no other claim and no other writer; READ_MANY_WRITE_NONE
 *    needs a read-only descriptor and no writer, and any number of them
 *    coexist; a write open fails with -EPERM while any claim is held.
 *  - The stripes and views the module registers are "other bdevs" (obdev):
 *    a write open of a claimed one (a gate on a stripe, a clone on a view)
 *    fails with -EPERM; register refuses a name or a UUID in use with
 *    -EEXIST; unregister records the call and sends REMOVE to the obdev's
 *    open descriptors, and the test then plays the layer's part
 *    (ut_layer_destruct).
 *  - The close hook checks that a member is closed on thread 0 and that no
 *    channel of its stripe or view, alive on any thread, still holds it.
 *  - Host IO: spdk_bdev_io objects with the module's driver context and a
 *    record of their completion (struct host).
 *  - JSON-RPC requests are faked; answers are written with SPDK's JSON
 *    library and kept as text.
 *
 * Include it after the module sources.
 */
#ifndef STRIPE_UT_FAKES_H
#define STRIPE_UT_FAKES_H

#include "spdk/nvme_spec.h"

#define UT_HELPER	static __attribute__((unused))

#define FM_MAX		48
#define UT_NTHREADS	4
#define UT_BS		4096
#define UT_ALL_THREADS	99
#define OBDEV_MAX	16
#define UT_CDW0		0x5a5a1234u

static struct spdk_bdev_module g_fake_module = { .name = "fake" };
static uint64_t g_seq;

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
/* Fake members and descriptors                                        */
/* ------------------------------------------------------------------ */

struct fake_desc;

struct fake_member {
	struct spdk_bdev	bdev;
	char			name[32];
	char			alias[32];
	int			devtag;		/* io_device of its channels */
	bool			exists;
	bool			removing;	/* REMOVE sent: no new open */
	int			opens;
	int			writers;
	int			claim_type;	/* enum spdk_bdev_claim_type */
	int			nclaims;
	int			claim_thread;
	int			nch;		/* channels alive */
	int			nch_created;
	int			fail_ch_thread;	/* get_io_channel fails there (-1 none) */
	int			enomem;		/* refuse the next submits with -ENOMEM */
	int			submit_rc;	/* refuse every submit with this */
	int			open_thread;
	int			close_thread;
	int			closes;
	uint64_t		close_seq;
	int			nsubmits;
};
static struct fake_member g_fm[FM_MAX];
static int g_nfm;

struct fake_desc {
	struct fake_member	*fm;		/* NULL: a descriptor of an obdev */
	struct spdk_bdev	*bdev;
	spdk_bdev_event_cb_t	cb;
	void			*ctx;
	bool			write;
	bool			claimed;
	int			thread;
	bool			closed;
	int			removes;	/* REMOVE events delivered */
	struct fake_desc	*next_all;
};
static struct fake_desc *g_all_descs;

/* The bdevs the module registered (stripes and views). */
struct obdev {
	struct spdk_bdev	*bdev;
	bool			unregistering;
	bool			claimed;	/* a gate or a clone: a write open fails, -EPERM */
	int			opens;
};
static struct obdev g_obdev[OBDEV_MAX];

static void (*g_close_hook)(struct fake_desc *d);

static int
fm_ch_create(void *dev, void *buf)
{
	struct fake_member *fm = SPDK_CONTAINEROF(dev, struct fake_member, devtag);

	fm->nch++;
	fm->nch_created++;
	return 0;
}

static void
fm_ch_destroy(void *dev, void *buf)
{
	struct fake_member *fm = SPDK_CONTAINEROF(dev, struct fake_member, devtag);

	fm->nch--;
}

/* A fake bdev of that many blocks of UT_BS bytes, with native read, write,
 * Unmap and Write Zeroes and no write cache, as the fork's lvol. On thread
 * 0. */
UT_HELPER struct fake_member *
fm_new(const char *name, uint64_t blocks)
{
	struct fake_member *fm;

	SPDK_CU_ASSERT_FATAL(g_nfm < FM_MAX);
	fm = &g_fm[g_nfm++];
	memset(fm, 0, sizeof(*fm));
	snprintf(fm->name, sizeof(fm->name), "%s", name);
	fm->bdev.name = fm->name;
	fm->bdev.blocklen = UT_BS;
	fm->bdev.blockcnt = blocks;
	fm->bdev.module = &g_fake_module;
	fm->bdev.io_type_supported = (1u << SPDK_BDEV_IO_TYPE_READ) | (1u << SPDK_BDEV_IO_TYPE_WRITE) |
				     (1u << SPDK_BDEV_IO_TYPE_UNMAP) |
				     (1u << SPDK_BDEV_IO_TYPE_WRITE_ZEROES);
	fm->exists = true;
	fm->fail_ch_thread = -1;
	fm->claim_thread = -1;
	fm->open_thread = -1;
	fm->close_thread = -1;
	set_thread(0);
	spdk_io_device_register(&fm->devtag, fm_ch_create, fm_ch_destroy, 8, fm->name);
	return fm;
}

static struct fake_member *
fm_by_bdev(const struct spdk_bdev *bdev)
{
	int i;

	for (i = 0; i < g_nfm; i++) {
		if (&g_fm[i].bdev == bdev) {
			return &g_fm[i];
		}
	}
	return NULL;
}

static struct fake_member *
fm_by_name(const char *name)
{
	int i;

	for (i = 0; i < g_nfm; i++) {
		if (g_fm[i].exists && (strcmp(g_fm[i].name, name) == 0 ||
				       (g_fm[i].alias[0] != '\0' && strcmp(g_fm[i].alias, name) == 0))) {
			return &g_fm[i];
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
fake_deliver_remove(void *arg)
{
	struct fake_desc *d = arg;

	if (!d->closed) {
		d->removes++;
		d->cb(SPDK_BDEV_EVENT_REMOVE, d->bdev, d->ctx);
	}
}

/* The member goes away (a store unload, an lvol delete, bdev_nvme giving
 * up): REMOVE to every open descriptor, by message to its thread; no new
 * open. */
UT_HELPER void
fm_remove(struct fake_member *fm)
{
	struct fake_desc *d;

	fm->removing = true;
	for (d = g_all_descs; d != NULL; d = d->next_all) {
		if (d->fm == fm && !d->closed) {
			spdk_thread_send_msg(g_ut_threads[d->thread].thread, fake_deliver_remove, d);
		}
	}
}

/* The open descriptor of a member, or NULL. */
UT_HELPER struct fake_desc *
fm_desc(struct fake_member *fm)
{
	struct fake_desc *d;

	for (d = g_all_descs; d != NULL; d = d->next_all) {
		if (d->fm == fm && !d->closed) {
			return d;
		}
	}
	return NULL;
}

struct spdk_bdev *
spdk_bdev_get_by_name(const char *name)
{
	struct fake_member *fm = fm_by_name(name);
	struct obdev *o;

	if (fm != NULL) {
		return &fm->bdev;
	}
	o = obdev_by_name(name);
	return o != NULL ? o->bdev : NULL;
}

int
spdk_bdev_open_ext(const char *name, bool write, spdk_bdev_event_cb_t cb, void *ctx,
		   struct spdk_bdev_desc **out)
{
	struct fake_member *fm = fm_by_name(name);
	struct fake_desc *d;
	struct obdev *o = NULL;

	CU_ASSERT(cb != NULL);
	if (fm == NULL) {
		o = obdev_by_name(name);
		if (o == NULL || o->unregistering) {
			return -ENODEV;
		}
		if (write && o->claimed) {
			return -EPERM;
		}
	} else {
		if (fm->removing) {
			return -ENODEV;
		}
		if (write && fm->claim_type != SPDK_BDEV_CLAIM_NONE) {
			return -EPERM;
		}
	}
	d = calloc(1, sizeof(*d));
	SPDK_CU_ASSERT_FATAL(d != NULL);
	d->fm = fm;
	d->bdev = fm != NULL ? &fm->bdev : o->bdev;
	d->cb = cb;
	d->ctx = ctx;
	d->write = write;
	d->thread = ut_thread();
	d->next_all = g_all_descs;
	g_all_descs = d;
	if (fm != NULL) {
		fm->opens++;
		fm->writers += write ? 1 : 0;
		fm->open_thread = d->thread;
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
	struct fake_member *fm = d->fm;
	struct obdev *o;

	CU_ASSERT(!d->closed);
	CU_ASSERT(d->thread == ut_thread());
	d->closed = true;
	if (fm == NULL) {
		o = obdev_by_bdev(d->bdev);
		if (o != NULL) {
			o->opens--;
		}
		return;
	}
	fm->opens--;
	fm->writers -= d->write ? 1 : 0;
	if (d->claimed) {
		d->claimed = false;
		fm->nclaims--;
		if (fm->nclaims == 0) {
			fm->claim_type = SPDK_BDEV_CLAIM_NONE;
		}
	}
	fm->closes++;
	fm->close_thread = ut_thread();
	fm->close_seq = ++g_seq;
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
	struct fake_member *fm = d->fm;

	SPDK_CU_ASSERT_FATAL(fm != NULL);
	CU_ASSERT(!d->claimed);
	CU_ASSERT(module == &dnv_stripe_if);
	switch (type) {
	case SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE:
		CU_ASSERT(opts != NULL && strncmp(opts->name, "dnv_stripe ", 11) == 0);
		if (!d->write) {
			return -EINVAL;
		}
		if (fm->claim_type != SPDK_BDEV_CLAIM_NONE || fm->writers > 1) {
			return -EPERM;
		}
		break;
	case SPDK_BDEV_CLAIM_READ_MANY_WRITE_NONE:
		CU_ASSERT(opts != NULL && strncmp(opts->name, "dnv_stripe_view ", 16) == 0);
		if (d->write) {
			return -EINVAL;
		}
		if ((fm->claim_type != SPDK_BDEV_CLAIM_NONE &&
		     fm->claim_type != SPDK_BDEV_CLAIM_READ_MANY_WRITE_NONE) || fm->writers > 0) {
			return -EPERM;
		}
		break;
	default:
		CU_FAIL("a claim type the module does not take");
		return -EINVAL;
	}
	fm->claim_type = type;
	fm->nclaims++;
	fm->claim_thread = ut_thread();
	d->claimed = true;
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

bool
spdk_bdev_has_write_cache(const struct spdk_bdev *bdev)
{
	return bdev->write_cache != 0;
}

struct spdk_io_channel *
spdk_bdev_get_io_channel(struct spdk_bdev_desc *desc)
{
	struct fake_desc *d = (struct fake_desc *)desc;
	struct fake_member *fm = d->fm;

	SPDK_CU_ASSERT_FATAL(fm != NULL);
	CU_ASSERT(!d->closed);
	if (fm->fail_ch_thread == UT_ALL_THREADS || fm->fail_ch_thread == ut_thread()) {
		return NULL;
	}
	return spdk_get_io_channel(&fm->devtag);
}

/* ------------------------------------------------------------------ */
/* Member IO                                                           */
/* ------------------------------------------------------------------ */

enum { FOP_READ, FOP_WRITE, FOP_UNMAP, FOP_WZ };

struct fake_io {
	struct spdk_bdev_io		bio;	/* first: freed by spdk_bdev_free_io */
	struct fake_member		*fm;
	int				op;
	uint64_t			off;
	uint64_t			num;
	int				thread;
	uint64_t			seq;	/* submit order */
	spdk_bdev_io_completion_cb	cb;
	void				*cb_arg;
	TAILQ_ENTRY(fake_io)		link;
};
static TAILQ_HEAD(, fake_io) g_fios = TAILQ_HEAD_INITIALIZER(g_fios);
static int g_nfios;
static int g_nsubmits;

static int
fake_submit(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch, int op, uint64_t off,
	    uint64_t num, spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	struct fake_desc *d = (struct fake_desc *)desc;
	struct fake_member *fm = d->fm;
	struct fake_io *f;

	SPDK_CU_ASSERT_FATAL(fm != NULL);
	CU_ASSERT(!d->closed);
	/* A view's source only ever sees reads (DESIGN 5.1). */
	CU_ASSERT(d->write || op == FOP_READ);
	SPDK_CU_ASSERT_FATAL(ch != NULL);
	/* The member's own channel, on this thread. */
	CU_ASSERT(spdk_io_channel_get_io_device(ch) == &fm->devtag);
	CU_ASSERT(spdk_io_channel_get_thread(ch) == spdk_get_thread());
	CU_ASSERT(num > 0);
	CU_ASSERT(off + num <= fm->bdev.blockcnt);
	if (fm->enomem > 0) {
		fm->enomem--;
		return -ENOMEM;
	}
	if (fm->submit_rc != 0) {
		return fm->submit_rc;
	}
	f = calloc(1, sizeof(*f));
	SPDK_CU_ASSERT_FATAL(f != NULL);
	f->bio.bdev = &fm->bdev;
	f->fm = fm;
	f->op = op;
	f->off = off;
	f->num = num;
	f->thread = ut_thread();
	f->seq = ++g_seq;
	f->cb = cb;
	f->cb_arg = cb_arg;
	TAILQ_INSERT_TAIL(&g_fios, f, link);
	g_nfios++;
	g_nsubmits++;
	fm->nsubmits++;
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

/* As SPDK's: the freed bdev_io goes to this thread's cache, and the io_wait
 * entries queued on this thread run at once, on this call stack (see
 * wait_run_thread). */
void
spdk_bdev_free_io(struct spdk_bdev_io *bio)
{
	free(bio);
	wait_run_thread(ut_thread());
}

/* The oldest queued member IO of fm (any member if NULL) and op (any if
 * < 0), or NULL. */
UT_HELPER struct fake_io *
fio_find(struct fake_member *fm, int op)
{
	struct fake_io *f;

	TAILQ_FOREACH(f, &g_fios, link) {
		if ((fm == NULL || f->fm == fm) && (op < 0 || f->op == op)) {
			return f;
		}
	}
	return NULL;
}

UT_HELPER int
fio_count(struct fake_member *fm, int op)
{
	struct fake_io *f;
	int n = 0;

	TAILQ_FOREACH(f, &g_fios, link) {
		if ((fm == NULL || f->fm == fm) && (op < 0 || f->op == op)) {
			n++;
		}
	}
	return n;
}

/*
 * Complete a member IO on its thread with a status. Detail: NVME_ERROR:
 * a = sct, b = sc, cdw0 UT_CDW0; AIO_ERROR: a = the result; SCSI_ERROR:
 * a = sc, b = sk (asc 0x11, ascq 0x22). The module frees it.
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
		f->bio.internal.error.nvme.cdw0 = UT_CDW0;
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

/* io_wait entries, in order; each with its thread and its queueing number. */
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
	struct fake_member *fm = fm_by_bdev(bdev);

	SPDK_CU_ASSERT_FATAL(fm != NULL);
	SPDK_CU_ASSERT_FATAL(g_nwaits < UT_MAX_WAITS);
	CU_ASSERT(entry->bdev == bdev);
	/* On that member's bdev and channel (DESIGN 5.6). */
	CU_ASSERT(spdk_io_channel_get_io_device(ch) == &fm->devtag);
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

/* The member has memory again: run the oldest waiting entry on its thread. */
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
 * cache (spdk-26.09/lib/bdev/bdev.c, spdk_bdev_free_io): it runs, in order
 * and on the caller's stack, the io_wait entries queued on that thread's
 * management channel, whatever their bdev. An entry queued again while
 * they run waits for the next free: in SPDK a new -ENOMEM means the cache
 * is empty again, which ends that loop.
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

enum spdk_bdev_io_status
spdk_bdev_io_set_scsi_status(struct spdk_bdev_io *bio, enum spdk_scsi_status sc,
			     enum spdk_scsi_sense sk, uint8_t asc, uint8_t ascq)
{
	bio->internal.error.scsi.sc = sc;
	bio->internal.error.scsi.sk = sk;
	bio->internal.error.scsi.asc = asc;
	bio->internal.error.scsi.ascq = ascq;
	return sc == SPDK_SCSI_STATUS_GOOD ? SPDK_BDEV_IO_STATUS_SUCCESS :
	       SPDK_BDEV_IO_STATUS_SCSI_ERROR;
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
	case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
		return spdk_bdev_io_set_scsi_status(bio, base->internal.error.scsi.sc,
						    base->internal.error.scsi.sk,
						    base->internal.error.scsi.asc,
						    base->internal.error.scsi.ascq);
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
spdk_bdev_io_get_scsi_status(const struct spdk_bdev_io *bio, int *sc, int *sk, int *asc,
			     int *ascq)
{
	if (bio->internal.status == SPDK_BDEV_IO_STATUS_SCSI_ERROR) {
		*sc = bio->internal.error.scsi.sc;
		*sk = bio->internal.error.scsi.sk;
		*asc = bio->internal.error.scsi.asc;
		*ascq = bio->internal.error.scsi.ascq;
	} else {
		*sc = *sk = *asc = *ascq = 0;
	}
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
/* The bdev layer above the module                                      */
/* ------------------------------------------------------------------ */

static int g_register_rc;
static bool g_register_then_unregister;	/* registered, then unregistered by the layer */
static int g_unregister_calls;
static int g_destruct_done;
static uint64_t g_destruct_done_seq;

void
spdk_bdev_module_list_add(struct spdk_bdev_module *bdev_module)
{
}

static bool
ut_uuid_in_use(const struct spdk_uuid *uuid)
{
	int i;

	if (spdk_uuid_is_null(uuid)) {
		return false;
	}
	for (i = 0; i < OBDEV_MAX; i++) {
		if (g_obdev[i].bdev != NULL && spdk_uuid_compare(&g_obdev[i].bdev->uuid, uuid) == 0) {
			return true;
		}
	}
	for (i = 0; i < g_nfm; i++) {
		if (g_fm[i].exists && spdk_uuid_compare(&g_fm[i].bdev.uuid, uuid) == 0) {
			return true;
		}
	}
	return false;
}

/* As SPDK's: a name or UUID in use fails with -EEXIST
 * (spdk-26.09/lib/bdev/bdev.c:5119-5122, the UUID being an alias); a null
 * UUID is generated (8523-8524). */
int
spdk_bdev_register(struct spdk_bdev *bdev)
{
	int i;

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	if (g_register_rc != 0 && !g_register_then_unregister) {
		return g_register_rc;
	}
	if (spdk_bdev_get_by_name(bdev->name) != NULL || ut_uuid_in_use(&bdev->uuid)) {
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
		/* The layer's own spdk_bdev_unregister after a failed open. */
		g_obdev[i].unregistering = true;
		return g_register_rc;
	}
	return 0;
}

/* Records the call; every open descriptor of the bdev gets REMOVE by
 * message to its thread (spdk-26.09/lib/bdev/bdev.c:8700-8706). */
void
spdk_bdev_unregister(struct spdk_bdev *bdev, spdk_bdev_unregister_cb cb_fn, void *cb_arg)
{
	struct obdev *o = obdev_by_bdev(bdev);
	struct fake_desc *d;

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	SPDK_CU_ASSERT_FATAL(o != NULL);
	CU_ASSERT(!o->unregistering);
	CU_ASSERT(cb_fn == NULL);
	o->unregistering = true;
	g_unregister_calls++;
	for (d = g_all_descs; d != NULL; d = d->next_all) {
		if (d->fm == NULL && d->bdev == bdev && !d->closed) {
			spdk_thread_send_msg(g_ut_threads[d->thread].thread, fake_deliver_remove, d);
		}
	}
}

void
spdk_bdev_destruct_done(struct spdk_bdev *bdev, int bdeverrno)
{
	struct obdev *o = obdev_by_bdev(bdev);

	CU_ASSERT(spdk_thread_is_app_thread(NULL));
	CU_ASSERT(bdeverrno == 0);
	SPDK_CU_ASSERT_FATAL(o != NULL);
	CU_ASSERT(o->opens == 0);
	o->bdev = NULL;
	g_destruct_done++;
	g_destruct_done_seq = ++g_seq;
}

/* ------------------------------------------------------------------ */
/* Host IO (IO to a stripe or a view)                                   */
/* ------------------------------------------------------------------ */

struct host {
	int			status;		/* the bdev status; valid when ncompl > 0 */
	int			ncompl;
	int			thread;		/* thread of the completion */
	struct spdk_io_channel	*ch;
	bool			got_buf;
	struct iovec		iov;
};

static char g_hbuf[UT_BS * 64];

UT_HELPER struct spdk_bdev_io *
host_io(struct spdk_bdev *sbdev, int type, uint64_t off, uint64_t num)
{
	struct spdk_bdev_io *b;
	struct host *h;

	b = calloc(1, sizeof(*b) + (size_t)dnv_stripe_get_ctx_size() + sizeof(struct host));
	SPDK_CU_ASSERT_FATAL(b != NULL);
	h = (struct host *)(b->driver_ctx + dnv_stripe_get_ctx_size());
	b->type = type;
	b->bdev = sbdev;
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
	return (struct host *)(b->driver_ctx + dnv_stripe_get_ctx_size());
}

UT_HELPER void
host_submit(int thread, struct spdk_io_channel *ch, struct spdk_bdev_io *b)
{
	set_thread(thread);
	host_of(b)->ch = ch;
	dnv_stripe_submit_request(ch, b);
}

UT_HELPER bool
host_done(struct spdk_bdev_io *b)
{
	return host_of(b)->ncompl > 0;
}

void
spdk_bdev_io_complete(struct spdk_bdev_io *b, enum spdk_bdev_io_status status)
{
	struct host *h = host_of(b);

	/* DESIGN 5.5: never NOMEM. */
	CU_ASSERT(status != SPDK_BDEV_IO_STATUS_NOMEM);
	CU_ASSERT(status != SPDK_BDEV_IO_STATUS_PENDING);
	CU_ASSERT(h->ncompl == 0);
	/* On the thread that submitted it (DESIGN 5.2). */
	CU_ASSERT(h->ch == NULL || spdk_io_channel_get_thread(h->ch) == spdk_get_thread());
	h->ncompl++;
	h->status = status;
	h->thread = ut_thread();
	b->internal.status = status;
}

void
spdk_bdev_io_get_buf(struct spdk_bdev_io *b, spdk_bdev_io_get_buf_cb cb, uint64_t len)
{
	struct host *h = host_of(b);

	CU_ASSERT(len == b->u.bdev.num_blocks * UT_BS);
	h->got_buf = true;
	b->u.bdev.iovs[0].iov_base = g_hbuf;
	cb(h->ch, b, true);
}

/* Host IO a test is done with. One that has not completed (a broken
 * module, or a failed check, left it in flight) is kept until the program
 * ends, so that its late completion writes to live memory and the failure
 * shows as a failed check, not as a crash. */
#define UT_ZOMBIES_MAX 256
static struct spdk_bdev_io *g_zombies[UT_ZOMBIES_MAX];
static int g_nzombies;

UT_HELPER void
host_free(struct spdk_bdev_io *b)
{
	if (b != NULL && !host_done(b) && g_nzombies < UT_ZOMBIES_MAX) {
		g_zombies[g_nzombies++] = b;
	} else {
		free(b);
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
UT_HELPER struct spdk_jsonrpc_request *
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
/* Helpers                                                             */
/* ------------------------------------------------------------------ */

/* The object under test and the test-held channels of it, one per thread
 * (standing in for the bdev layer's). */
static struct dnv_stripe *g_ss;
static struct spdk_io_channel *g_sch[UT_NTHREADS];

/* DESIGN 4, rule 3: a member is closed on the app thread, only once no
 * channel of its stripe or view holds it. Every channel still alive on any
 * thread is checked: those the test holds, and those it has put whose
 * destroy has not run yet. */
static void
ut_close_hook(struct fake_desc *d)
{
	struct dnv_stripe_member *m = d->ctx;
	struct dnv_stripe_channel *sc;
	struct spdk_io_channel *ch;
	uint32_t t;

	CU_ASSERT(ut_thread() == 0);
	if (m == NULL) {
		return;
	}
	for (t = 0; t < g_ut_num_threads; t++) {
		for (ch = spdk_thread_get_first_io_channel(g_ut_threads[t].thread); ch != NULL;
		     ch = spdk_thread_get_next_io_channel(ch)) {
			if (spdk_io_channel_get_io_device(ch) != m->s) {
				continue;
			}
			sc = spdk_io_channel_get_ctx(ch);
			CU_ASSERT(sc->m[m->index].ch == NULL);
			CU_ASSERT(sc->m[m->index].inflight == 0);
		}
	}
}

struct ut_result {
	int		done;
	int		rc;
	char		msg[DNV_STRIPE_MSG_LEN];
	uint64_t	seq;
};

static void
ut_done(void *cb_arg, int rc, const char *msg)
{
	struct ut_result *r = cb_arg;

	CU_ASSERT(ut_thread() == 0);
	r->done++;
	r->rc = rc;
	r->seq = ++g_seq;
	snprintf(r->msg, sizeof(r->msg), "%s", msg != NULL ? msg : "");
	/* A failure always says why; a success has no message. */
	CU_ASSERT((rc != 0) == (msg != NULL) || rc == -ENOMEM);
}

static char g_msg[DNV_STRIPE_MSG_LEN];

/* dnv_stripe_create on thread 0; the stripe or NULL, the code in *rc. */
UT_HELPER struct dnv_stripe *
ut_create_names(const char *name, uint32_t n, const char *const *names, uint64_t unit, int *rc)
{
	struct dnv_stripe_create_args a = {
		.name = name,
		.members = names,
		.nmembers = n,
		.unit = unit,
	};
	struct dnv_stripe *s = NULL;

	set_thread(0);
	g_msg[0] = '\0';
	*rc = dnv_stripe_create(&a, &s, g_msg, sizeof(g_msg));
	return *rc == 0 ? s : NULL;
}

UT_HELPER struct dnv_stripe *
ut_create(const char *name, uint32_t n, struct fake_member **fms, uint64_t unit)
{
	const char *names[64];
	struct dnv_stripe *s;
	uint32_t i;
	int rc;

	SPDK_CU_ASSERT_FATAL(n <= SPDK_COUNTOF(names));
	for (i = 0; i < n; i++) {
		names[i] = fms[i]->name;
	}
	s = ut_create_names(name, n, names, unit, &rc);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(s != NULL);
	return s;
}

/* A UUID made from a small number, for views. */
UT_HELPER struct spdk_uuid
ut_uuid(uint32_t k)
{
	struct spdk_uuid u;
	char text[64];

	snprintf(text, sizeof(text), "7f3c2a1e-5b4d-4c3e-9a2b-%012x", k);
	SPDK_CU_ASSERT_FATAL(spdk_uuid_parse(&u, text) == 0);
	return u;
}

/* dnv_stripe_view_create on thread 0; uuid_k 0 gives no UUID. */
UT_HELPER struct dnv_stripe *
ut_view_new(const char *name, const char *source, uint32_t count, uint32_t index, uint64_t unit,
	    uint32_t uuid_k, int *rc)
{
	struct dnv_stripe_view_create_args a = {
		.name = name,
		.source = source,
		.count = count,
		.index = index,
		.unit = unit,
	};
	struct dnv_stripe *s = NULL;

	if (uuid_k != 0) {
		a.has_uuid = true;
		a.uuid = ut_uuid(uuid_k);
	}
	set_thread(0);
	g_msg[0] = '\0';
	*rc = dnv_stripe_view_create(&a, &s, g_msg, sizeof(g_msg));
	return *rc == 0 ? s : NULL;
}

static struct dnv_stripe_channel *
sch(int t)
{
	return spdk_io_channel_get_ctx(g_sch[t]);
}

UT_HELPER void
ut_get_ch(int t)
{
	set_thread(t);
	g_sch[t] = spdk_get_io_channel(g_ss);
	SPDK_CU_ASSERT_FATAL(g_sch[t] != NULL);
}

/* A channel of any stripe or view on thread t. */
UT_HELPER struct spdk_io_channel *
ut_ch_of(struct dnv_stripe *s, int t)
{
	struct spdk_io_channel *ch;

	set_thread(t);
	ch = spdk_get_io_channel(s);
	SPDK_CU_ASSERT_FATAL(ch != NULL);
	return ch;
}

/* The number of objects of a kind in the registry. */
UT_HELPER int
ut_count(enum dnv_stripe_kind kind)
{
	struct dnv_stripe *s;
	int n = 0;

	set_thread(0);
	for (s = dnv_stripe_first(kind); s != NULL; s = dnv_stripe_next(s)) {
		n++;
	}
	return n;
}

/* The bdev layer lets go of its channels. */
UT_HELPER void
ut_put_all_ch(void)
{
	int t;

	for (t = 0; t < UT_NTHREADS; t++) {
		if (g_sch[t] != NULL) {
			set_thread(t);
			spdk_put_io_channel(g_sch[t]);
			g_sch[t] = NULL;
		}
	}
}

/* Submit on thread t a host IO of the object under test. */
UT_HELPER struct spdk_bdev_io *
ut_io(int t, int type, uint64_t off, uint64_t num)
{
	struct spdk_bdev_io *b = host_io(&g_ss->bdev, type, off, num);

	host_submit(t, g_sch[t], b);
	return b;
}

/* The bdev layer's part after an unregister (or at shutdown): its channels
 * go, then it calls destruct on the app thread. */
UT_HELPER void
ut_layer_destruct(struct dnv_stripe *s)
{
	if (s == g_ss) {
		ut_put_all_ch();
	}
	poll_threads();
	set_thread(0);
	CU_ASSERT(s->bdev.fn_table->destruct(s->bdev.ctxt) == 1);
}

/* Delete through the API and play the layer; the object is gone after. */
UT_HELPER void
ut_delete(struct dnv_stripe *s)
{
	struct ut_result r = {};

	set_thread(0);
	dnv_stripe_delete(s->name, s->kind, ut_done, &r);
	CU_ASSERT(r.done == 0);
	ut_layer_destruct(s);
	poll_threads();
	CU_ASSERT(r.done == 1 && r.rc == 0);
	if (s == g_ss) {
		g_ss = NULL;
	}
}

UT_HELPER bool
ut_nothing_open(void)
{
	int i;

	for (i = 0; i < g_nfm; i++) {
		if (g_fm[i].opens != 0 || g_fm[i].nclaims != 0 ||
		    g_fm[i].claim_type != SPDK_BDEV_CLAIM_NONE) {
			return false;
		}
	}
	return true;
}

/* Opens and claims of every fake member: unchanged by a refused create. */
UT_HELPER int
ut_holds(void)
{
	int i, n = 0;

	for (i = 0; i < g_nfm; i++) {
		n += g_fm[i].opens + g_fm[i].nclaims;
	}
	return n;
}

UT_HELPER void
ut_setup(void)
{
	g_close_hook = ut_close_hook;
	g_register_rc = 0;
	g_register_then_unregister = false;
	g_unregister_calls = 0;
	g_destruct_done = 0;
	g_nsubmits = 0;
	g_ss = NULL;
	memset(g_sch, 0, sizeof(g_sch));
	set_thread(0);
}

/* End of a test: every object deleted, no member IO left, every member
 * closed and without a channel; the fakes reset. */
UT_HELPER void
ut_teardown(void)
{
	struct fake_desc *d;
	int i;

	ut_put_all_ch();
	set_thread(0);
	poll_threads();
	CU_ASSERT(TAILQ_EMPTY(&g_stripes));
	CU_ASSERT(TAILQ_EMPTY(&g_fios));
	CU_ASSERT(g_nwaits == 0);
	for (i = 0; i < g_nfm; i++) {
		CU_ASSERT(g_fm[i].nch == 0);
		CU_ASSERT(g_fm[i].opens == 0);
		CU_ASSERT(g_fm[i].nclaims == 0);
		spdk_io_device_unregister(&g_fm[i].devtag, NULL);
	}
	poll_threads();
	g_nfm = 0;
	while ((d = g_all_descs) != NULL) {
		g_all_descs = d->next_all;
		free(d);
	}
	memset(g_obdev, 0, sizeof(g_obdev));
	g_ss = NULL;
	g_close_hook = NULL;
}

/* main's end: after a failed test, threads may still hold the module's
 * channels and never exit; skip freeing them then. */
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

#endif /* STRIPE_UT_FAKES_H */
