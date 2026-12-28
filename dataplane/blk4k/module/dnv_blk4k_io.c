/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_blk4k: IO channels and the IO path (blk4k/design/DESIGN.md 2, 4).
 *
 * One IO in gives exactly one IO out (DESIGN 1.4, 3.3): the base IO has the
 * adapter IO's offset and length times the factor, the same iovecs, and is
 * sent inside submit_request, or after -ENOMEM once from the thread's io_wait
 * queue. Its status passes up unchanged. The bdev layer has already split
 * the IO by the adapter's declared limits (DESIGN 3.2), so the base's layer
 * never splits it again. Nothing here keeps a queue or a count.
 *
 * Every function here runs on a channel thread and touches only its own
 * channel and the adapter's counters.
 */

#include "spdk/stdinc.h"
#include "spdk/likely.h"
#include "spdk/string.h"
#include "spdk/util.h"

#include "dnv_blk4k_internal.h"

static const char *
dnv_blk4k_type_str(int type)
{
	switch (type) {
	case SPDK_BDEV_IO_TYPE_READ:
		return "read";
	case SPDK_BDEV_IO_TYPE_WRITE:
		return "write";
	case SPDK_BDEV_IO_TYPE_UNMAP:
		return "unmap";
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		return "write zeroes";
	case SPDK_BDEV_IO_TYPE_FLUSH:
		return "flush";
	case SPDK_BDEV_IO_TYPE_RESET:
		return "reset";
	default:
		return "IO";
	}
}

/* The adapter fails an IO itself, with no base IO (DESIGN 7: refused). */
static void
dnv_blk4k_refuse(struct dnv_blk4k *b, struct spdk_bdev_io *bdev_io)
{
	dnv_blk4k_stat_inc(&b->refused);
	spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
}

/* The base IO ended: its status and detail, unchanged (DESIGN 1.7, 4.2).
 * The child is freed before the parent completes, so that what the parent's
 * caller sends next finds a free spdk_bdev_io (as dnv_concat). */
static void
dnv_blk4k_done(struct spdk_bdev_io *child, bool success, void *cb_arg)
{
	struct spdk_bdev_io *bdev_io = cb_arg;
	struct dnv_blk4k_io *io = (struct dnv_blk4k_io *)bdev_io->driver_ctx;
	int status;

	status = spdk_bdev_io_set_base_io_status(bdev_io, child);
	if (spdk_unlikely(!success)) {
		dnv_blk4k_stat_inc(&io->ch->b->errors);
	}
	spdk_bdev_free_io(child);
	spdk_bdev_io_complete(bdev_io, status);
}

static void dnv_blk4k_retry(void *arg);

/*
 * Send the one base IO of bdev_io (DESIGN 4.2-4.4). A type the base lacks
 * natively is never sent (DESIGN 4.1, 4.3): the bdev layer emulates it above
 * the adapter, or refuses it, so it cannot arrive; if it did, sending it
 * would let the base's layer emulate it below the adapter. A reset is sent
 * whatever the base reports (DESIGN 4.4).
 */
static void
dnv_blk4k_send(struct spdk_bdev_io *bdev_io)
{
	struct dnv_blk4k_io *io = (struct dnv_blk4k_io *)bdev_io->driver_ctx;
	struct dnv_blk4k_channel *ch = io->ch;
	struct dnv_blk4k *b = ch->b;
	uint64_t off = 0, num = 0;
	int type = bdev_io->type;
	int rc;

	if (type != SPDK_BDEV_IO_TYPE_RESET) {
		if (spdk_unlikely(!dnv_blk4k_native(b->base, (enum spdk_bdev_io_type)type))) {
			SPDK_ERRLOG("adapter %s: %s refused: base %s does not have it natively\n",
				    b->name, dnv_blk4k_type_str(type), b->base_name);
			dnv_blk4k_refuse(b, bdev_io);
			return;
		}
		off = bdev_io->u.bdev.offset_blocks;
		num = bdev_io->u.bdev.num_blocks;
		/* The layer refused this before (DESIGN 3.1); checked again so
		 * that no base IO ever reaches the tail. */
		if (spdk_unlikely(off > b->bdev.blockcnt || num > b->bdev.blockcnt - off)) {
			SPDK_ERRLOG("adapter %s: %s of %" PRIu64 " blocks at %" PRIu64 " ends past its "
				    "%" PRIu64 " blocks\n", b->name, dnv_blk4k_type_str(type), num, off,
				    b->bdev.blockcnt);
			dnv_blk4k_refuse(b, bdev_io);
			return;
		}
		/* DESIGN 1.3: offset and length times the factor. */
		off *= b->factor;
		num *= b->factor;
	}

	switch (type) {
	case SPDK_BDEV_IO_TYPE_READ:
		rc = spdk_bdev_readv_blocks(b->base_desc, ch->base_ch, bdev_io->u.bdev.iovs,
					    bdev_io->u.bdev.iovcnt, off, num, dnv_blk4k_done, bdev_io);
		break;
	case SPDK_BDEV_IO_TYPE_WRITE:
		rc = spdk_bdev_writev_blocks(b->base_desc, ch->base_ch, bdev_io->u.bdev.iovs,
					     bdev_io->u.bdev.iovcnt, off, num, dnv_blk4k_done, bdev_io);
		break;
	case SPDK_BDEV_IO_TYPE_UNMAP:
		rc = spdk_bdev_unmap_blocks(b->base_desc, ch->base_ch, off, num, dnv_blk4k_done,
					    bdev_io);
		break;
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		rc = spdk_bdev_write_zeroes_blocks(b->base_desc, ch->base_ch, off, num,
						   dnv_blk4k_done, bdev_io);
		break;
	case SPDK_BDEV_IO_TYPE_FLUSH:
		rc = spdk_bdev_flush_blocks(b->base_desc, ch->base_ch, off, num, dnv_blk4k_done,
					    bdev_io);
		break;
	default:
		rc = spdk_bdev_reset(b->base_desc, ch->base_ch, dnv_blk4k_done, bdev_io);
		break;
	}
	if (spdk_likely(rc == 0)) {
		return;
	}
	if (rc == -ENOMEM) {
		/* DESIGN 4.5: wait on the base's bdev and channel, at once; the
		 * same IO is sent again from the thread's io_wait queue. The
		 * entry goes to the queue's tail: driver_ctx is not cleared
		 * between uses of a pooled spdk_bdev_io, and a left-over
		 * dep_unblock would put it at the head. */
		io->wait.bdev = b->base;
		io->wait.cb_fn = dnv_blk4k_retry;
		io->wait.cb_arg = bdev_io;
		io->wait.dep_unblock = false;
		rc = spdk_bdev_queue_io_wait(b->base, ch->base_ch, &io->wait);
		if (spdk_likely(rc == 0)) {
			return;
		}
	}
	SPDK_ERRLOG("adapter %s: base %s refused a %s: %s\n", b->name, b->base_name,
		    dnv_blk4k_type_str(type), spdk_strerror(-rc));
	dnv_blk4k_refuse(b, bdev_io);
}

static void
dnv_blk4k_retry(void *arg)
{
	dnv_blk4k_send(arg);
}

static void
dnv_blk4k_read_get_buf_cb(struct spdk_io_channel *_ch, struct spdk_bdev_io *bdev_io, bool success)
{
	struct dnv_blk4k_io *io = (struct dnv_blk4k_io *)bdev_io->driver_ctx;

	if (!success) {
		dnv_blk4k_refuse(io->ch->b, bdev_io);
		return;
	}
	dnv_blk4k_send(bdev_io);
}

/* ------------------------------------------------------------------ */
/* bdev function table entries                                          */
/* ------------------------------------------------------------------ */

void
dnv_blk4k_submit_request(struct spdk_io_channel *_ch, struct spdk_bdev_io *bdev_io)
{
	struct dnv_blk4k_channel *ch = spdk_io_channel_get_ctx(_ch);
	struct dnv_blk4k_io *io = (struct dnv_blk4k_io *)bdev_io->driver_ctx;

	io->ch = ch;
	switch (bdev_io->type) {
	case SPDK_BDEV_IO_TYPE_READ:
		if (bdev_io->u.bdev.iovs == NULL || bdev_io->u.bdev.iovs[0].iov_base == NULL) {
			/* DESIGN 4.2: a read without a buffer gets one first. */
			spdk_bdev_io_get_buf(bdev_io, dnv_blk4k_read_get_buf_cb,
					     bdev_io->u.bdev.num_blocks * (uint64_t)bdev_io->bdev->blocklen);
			return;
		}
		break;
	case SPDK_BDEV_IO_TYPE_WRITE:
	case SPDK_BDEV_IO_TYPE_UNMAP:
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
	case SPDK_BDEV_IO_TYPE_FLUSH:
	case SPDK_BDEV_IO_TYPE_RESET:
		break;
	default:
		/* Not advertised (DESIGN 4.1). */
		SPDK_ERRLOG("adapter %s: IO type %d refused: not advertised\n", ch->b->name,
			    bdev_io->type);
		dnv_blk4k_refuse(ch->b, bdev_io);
		return;
	}
	dnv_blk4k_send(bdev_io);
}

/* DESIGN 4.1: the base's own bits for the six types it may pass; nothing
 * else. */
bool
dnv_blk4k_io_type_supported(void *ctx, enum spdk_bdev_io_type type)
{
	struct dnv_blk4k *b = ctx;

	switch (type) {
	case SPDK_BDEV_IO_TYPE_READ:
	case SPDK_BDEV_IO_TYPE_WRITE:
	case SPDK_BDEV_IO_TYPE_UNMAP:
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
	case SPDK_BDEV_IO_TYPE_FLUSH:
	case SPDK_BDEV_IO_TYPE_RESET:
		return dnv_blk4k_native(b->base, type);
	default:
		/* No COPY, COMPARE, COMPARE_AND_WRITE, ZCOPY, ABORT, NVMe
		 * passthrough, SEEK or zone types. */
		return false;
	}
}

struct spdk_io_channel *
dnv_blk4k_get_io_channel(void *ctx)
{
	return spdk_get_io_channel(ctx);
}

int
dnv_blk4k_get_ctx_size(void)
{
	return sizeof(struct dnv_blk4k_io);
}

/* ------------------------------------------------------------------ */
/* Channels                                                            */
/* ------------------------------------------------------------------ */

int
dnv_blk4k_ch_create(void *io_device, void *ctx_buf)
{
	struct dnv_blk4k *b = io_device;
	struct dnv_blk4k_channel *ch = ctx_buf;

	ch->b = b;
	ch->base_ch = spdk_bdev_get_io_channel(b->base_desc);
	if (ch->base_ch == NULL) {
		SPDK_ERRLOG("adapter %s: no IO channel of base %s on thread %s\n", b->name,
			    b->base_name, spdk_thread_get_name(spdk_get_thread()));
		return -ENOMEM;
	}
	return 0;
}

void
dnv_blk4k_ch_destroy(void *io_device, void *ctx_buf)
{
	struct dnv_blk4k_channel *ch = ctx_buf;

	if (ch->base_ch != NULL) {
		spdk_put_io_channel(ch->base_ch);
		ch->base_ch = NULL;
	}
}
