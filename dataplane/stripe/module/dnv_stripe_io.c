/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_stripe: IO channels, the IO path of stripes and views, and the
 * channel visits of a detach (stripe/design/DESIGN.md 3, 4, 5, 7).
 *
 * Every function here but dnv_stripe_ch_visit_detach runs on a channel
 * thread and touches only its own channel. The slot table is fixed at
 * create; only a slot's state changes, and it is loaded with ACQUIRE
 * (DESIGN 4, rules 1 and 2).
 *
 * A "piece" is one member IO sent for an IO of the stripe or view. While a
 * piece is sent or waits for memory, the channel's in-flight count of its
 * slot is held (DESIGN 3); a detach of the slot waits until that count is 0
 * (DESIGN 7, step 3), so a member channel is never put under a piece.
 */

#include "spdk/stdinc.h"
#include "spdk/likely.h"
#include "spdk/string.h"
#include "spdk/util.h"

#include "dnv_stripe_internal.h"

/* ------------------------------------------------------------------ */
/* Statuses (DESIGN 5.4)                                                */
/* ------------------------------------------------------------------ */

uint64_t
dnv_stripe_pack_error(int status, const struct spdk_bdev_io *base_io)
{
	uint64_t w = (uint64_t)(uint8_t)(int8_t)status;
	uint32_t cdw0;
	int sct, sc, sk, asc, ascq, aio;

	if (base_io == NULL) {
		return w;
	}
	switch (status) {
	case SPDK_BDEV_IO_STATUS_NVME_ERROR:
		spdk_bdev_io_get_nvme_status(base_io, &cdw0, &sct, &sc);
		w |= (uint64_t)(uint8_t)sct << 8 | (uint64_t)(uint8_t)sc << 16 | (uint64_t)cdw0 << 32;
		break;
	case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
		spdk_bdev_io_get_scsi_status(base_io, &sc, &sk, &asc, &ascq);
		w |= (uint64_t)(uint8_t)sc << 8 | (uint64_t)(uint8_t)sk << 16 |
		     (uint64_t)(uint8_t)asc << 24 | (uint64_t)(uint8_t)ascq << 32;
		break;
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		spdk_bdev_io_get_aio_status(base_io, &aio);
		w |= (uint64_t)(uint32_t)aio << 32;
		break;
	default:
		break;
	}
	return w;
}

/* Give bdev_io the detail of a packed status (the inverse of
 * dnv_stripe_pack_error); returns the status. */
static int
dnv_stripe_set_packed(struct spdk_bdev_io *bdev_io, uint64_t w)
{
	int status = dnv_stripe_err_status(w);

	switch (status) {
	case SPDK_BDEV_IO_STATUS_NVME_ERROR:
		spdk_bdev_io_set_nvme_status(bdev_io, dnv_stripe_err_high(w),
					     (int)dnv_stripe_err_byte(w, 1), (int)dnv_stripe_err_byte(w, 2));
		break;
	case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
		spdk_bdev_io_set_scsi_status(bdev_io, (enum spdk_scsi_status)dnv_stripe_err_byte(w, 1),
					     (enum spdk_scsi_sense)dnv_stripe_err_byte(w, 2),
					     (uint8_t)dnv_stripe_err_byte(w, 3),
					     (uint8_t)dnv_stripe_err_byte(w, 4));
		break;
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		spdk_bdev_io_set_aio_status(bdev_io, (int)(int32_t)dnv_stripe_err_high(w));
		break;
	default:
		break;
	}
	return status;
}

/* A member IO ended in error (DESIGN 10: errors, last_error). */
static void
dnv_stripe_note_error(struct dnv_stripe_member *m, uint64_t packed)
{
	dnv_stripe_stat_inc(&m->errors);
	__atomic_store_n(&m->last_error, packed, __ATOMIC_RELAXED);
}

static const char *
dnv_stripe_type_str(const struct spdk_bdev_io *bdev_io)
{
	switch (bdev_io->type) {
	case SPDK_BDEV_IO_TYPE_READ:
		return "read";
	case SPDK_BDEV_IO_TYPE_WRITE:
		return "write";
	case SPDK_BDEV_IO_TYPE_UNMAP:
		return "Unmap";
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		return "Write Zeroes";
	default:
		return "IO";
	}
}

/* ------------------------------------------------------------------ */
/* Pieces and the detach of a slot                                      */
/* ------------------------------------------------------------------ */

/* A new piece may go to slot i from this channel (DESIGN 4, rule 2; 5.6). */
static inline bool
dnv_stripe_piece_ok(const struct dnv_stripe_channel *ch, uint32_t i)
{
	const struct dnv_stripe_ch_member *cm = &ch->m[i];

	return dnv_stripe_mstate(&ch->s->members[i]) == DNV_STRIPE_PRESENT && cm->ch != NULL &&
	       !cm->detaching;
}

/* The detach of slot i on this channel ends: put the member's channel and
 * let the visit go on (DESIGN 4, rule 3; 7, step 3). */
static void
dnv_stripe_finish_detach(struct dnv_stripe_channel *ch, uint32_t i)
{
	struct dnv_stripe_ch_member *cm = &ch->m[i];
	struct spdk_io_channel_iter *it = cm->detach_iter;

	assert(cm->inflight == 0);
	if (cm->ch != NULL) {
		spdk_put_io_channel(cm->ch);
		cm->ch = NULL;
	}
	cm->detaching = false;
	cm->detach_iter = NULL;
	if (it != NULL) {
		spdk_for_each_channel_continue(it, 0);
	}
}

/* A held piece of slot i ended or was dropped. */
static void
dnv_stripe_piece_put(struct dnv_stripe_channel *ch, uint32_t i)
{
	struct dnv_stripe_ch_member *cm = &ch->m[i];

	assert(cm->inflight > 0);
	cm->inflight--;
	if (spdk_unlikely(cm->detaching) && cm->inflight == 0) {
		dnv_stripe_finish_detach(ch, i);
	}
}

/* -ENOMEM from a member submit: wait on that member's bdev and channel, the
 * piece's count held (DESIGN 5.6). */
static int
dnv_stripe_wait(struct spdk_bdev_io *bdev_io, uint32_t i, spdk_bdev_io_wait_cb cb)
{
	struct dnv_stripe_io *io = (struct dnv_stripe_io *)bdev_io->driver_ctx;
	struct dnv_stripe_channel *ch = io->ch;
	int rc;

	io->slot = i;
	io->waiting = true;
	io->wait.bdev = ch->s->members[i].bdev;
	io->wait.cb_fn = cb;
	io->wait.cb_arg = bdev_io;
	rc = spdk_bdev_queue_io_wait(io->wait.bdev, ch->m[i].ch, &io->wait);
	if (rc != 0) {
		SPDK_ERRLOG("%s %s: cannot wait for memory on member %u: %s\n",
			    dnv_stripe_kind_str(ch->s->kind), ch->s->name, i, spdk_strerror(-rc));
		io->waiting = false;
	}
	return rc;
}

/* ------------------------------------------------------------------ */
/* Read and write (DESIGN 5.2)                                          */
/* ------------------------------------------------------------------ */

static void
dnv_stripe_rw_done(struct spdk_bdev_io *child, bool success, void *cb_arg)
{
	struct spdk_bdev_io *bdev_io = cb_arg;
	struct dnv_stripe_io *io = (struct dnv_stripe_io *)bdev_io->driver_ctx;
	struct dnv_stripe_channel *ch = io->ch;
	uint32_t i = io->slot;
	int status;

	/* The member's status and its detail, unchanged (DESIGN 1 point 6,
	 * 5.4): what spdk_bdev_io_complete_base_io_status does, with the
	 * status kept for the slot's counters. */
	status = spdk_bdev_io_set_base_io_status(bdev_io, child);
	if (!success) {
		dnv_stripe_note_error(&ch->s->members[i], dnv_stripe_pack_error(status, child));
	}
	/* The free may run other IO's retries (DESIGN 5.6); this IO has no
	 * other piece, so none of them is its own. */
	spdk_bdev_free_io(child);
	dnv_stripe_piece_put(ch, i);
	spdk_bdev_io_complete(bdev_io, status);
}

static void dnv_stripe_rw_retry(void *arg);

/* Send the piece of a read or write whose count is held. */
static void
dnv_stripe_rw_submit(struct spdk_bdev_io *bdev_io)
{
	struct dnv_stripe_io *io = (struct dnv_stripe_io *)bdev_io->driver_ctx;
	struct dnv_stripe_channel *ch = io->ch;
	uint32_t i = io->slot;
	struct dnv_stripe_member *m = &ch->s->members[i];
	int rc;

	if (bdev_io->type == SPDK_BDEV_IO_TYPE_READ) {
		rc = spdk_bdev_readv_blocks(m->desc, ch->m[i].ch, bdev_io->u.bdev.iovs,
					    bdev_io->u.bdev.iovcnt, io->off, bdev_io->u.bdev.num_blocks,
					    dnv_stripe_rw_done, bdev_io);
	} else {
		rc = spdk_bdev_writev_blocks(m->desc, ch->m[i].ch, bdev_io->u.bdev.iovs,
					     bdev_io->u.bdev.iovcnt, io->off, bdev_io->u.bdev.num_blocks,
					     dnv_stripe_rw_done, bdev_io);
	}
	if (spdk_likely(rc == 0)) {
		return;
	}
	if (rc == -ENOMEM && dnv_stripe_wait(bdev_io, i, dnv_stripe_rw_retry) == 0) {
		return;
	}
	SPDK_ERRLOG("%s %s: member %u (%s) refused a %s: %s\n", dnv_stripe_kind_str(ch->s->kind),
		    ch->s->name, i, m->name, dnv_stripe_type_str(bdev_io), spdk_strerror(-rc));
	dnv_stripe_stat_inc(&m->refused);
	dnv_stripe_piece_put(ch, i);
	spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
}

/* The member has memory again: resume at the refused piece, checking the
 * slot's state first (DESIGN 5.6). */
static void
dnv_stripe_rw_retry(void *arg)
{
	struct spdk_bdev_io *bdev_io = arg;
	struct dnv_stripe_io *io = (struct dnv_stripe_io *)bdev_io->driver_ctx;
	struct dnv_stripe_channel *ch = io->ch;
	uint32_t i = io->slot;

	io->waiting = false;
	if (dnv_stripe_mstate(&ch->s->members[i]) != DNV_STRIPE_PRESENT) {
		dnv_stripe_stat_inc(&ch->s->members[i].refused);
		dnv_stripe_piece_put(ch, i);
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
	dnv_stripe_rw_submit(bdev_io);
}

static void
dnv_stripe_rw_start(struct dnv_stripe_channel *ch, struct spdk_bdev_io *bdev_io)
{
	struct dnv_stripe_io *io = (struct dnv_stripe_io *)bdev_io->driver_ctx;
	struct dnv_stripe *s = ch->s;
	uint64_t x = bdev_io->u.bdev.offset_blocks;
	uint64_t num = bdev_io->u.bdev.num_blocks;
	uint64_t off;
	uint32_t i;

	/* The layer splits at multiples of u (DESIGN 5.2), so a read or write
	 * lies in one unit; one that does not cannot happen. */
	if (spdk_unlikely(x >= s->size_blocks || num > s->size_blocks - x ||
			  num > dnv_stripe_map_unit_left(x, s->shift))) {
		SPDK_ERRLOG("%s %s: %s at block %" PRIu64 ", %" PRIu64 " blocks, crosses a unit end "
			    "(%" PRIu64 " blocks) or the end\n", dnv_stripe_kind_str(s->kind), s->name,
			    dnv_stripe_type_str(bdev_io), x, num, dnv_stripe_unit_blocks(s));
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
	if (s->kind == DNV_STRIPE_KIND_STRIPE) {
		i = dnv_stripe_map_member(x, s->n, s->shift, &off);
	} else {
		i = 0;
#ifdef DNV_MUTANT_STRIPE_VIEW_MEMBER
		/* The mutant stripe_view_member: a view that maps another member's
		 * blocks (index + 1), so that a clone over it would copy the wrong
		 * part of its source. */
		off = dnv_stripe_map_view(x, (s->index + 1) % s->n, s->n, s->shift);
#else
		off = dnv_stripe_map_view(x, s->index, s->n, s->shift);
#endif
	}
	if (spdk_unlikely(!dnv_stripe_piece_ok(ch, i))) {
		dnv_stripe_stat_inc(&s->members[i].refused);
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
	ch->m[i].inflight++;
	io->slot = i;
	io->off = off;
	dnv_stripe_rw_submit(bdev_io);
}

static void
dnv_stripe_read_get_buf_cb(struct spdk_io_channel *_ch, struct spdk_bdev_io *bdev_io, bool success)
{
	if (!success) {
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
	dnv_stripe_rw_start(spdk_io_channel_get_ctx(_ch), bdev_io);
}

/* ------------------------------------------------------------------ */
/* Unmap and Write Zeroes: one piece per member (DESIGN 2.3, 5.3)       */
/* ------------------------------------------------------------------ */

static void dnv_stripe_multi_done(struct spdk_bdev_io *child, bool success, void *cb_arg);
static void dnv_stripe_multi_retry(void *arg);

/* The first failure wins (DESIGN 5.3); its packed status is kept. */
static void
dnv_stripe_multi_fail(struct dnv_stripe_io *io, uint64_t packed)
{
	if (!io->failed) {
		io->failed = true;
		io->status = dnv_stripe_err_status(packed);
		io->first_error = packed;
	}
}

/* The parent ends with its last piece. */
static void
dnv_stripe_multi_maybe_complete(struct spdk_bdev_io *bdev_io)
{
	struct dnv_stripe_io *io = (struct dnv_stripe_io *)bdev_io->driver_ctx;

	if (io->pumping || io->waiting || io->outstanding > 0) {
		return;
	}
	spdk_bdev_io_complete(bdev_io, io->failed ? io->status : SPDK_BDEV_IO_STATUS_SUCCESS);
}

/*
 * Send the pieces from slot io->slot on, in member order: each member with
 * a non-empty share of [io->a, io->b) gets one piece covering its whole
 * share, as the same command (DESIGN 2.3, 5.3). held: the count of the
 * piece of slot io->slot is already held (a retry after -ENOMEM). Stops at
 * the first failure, and while a piece waits for memory.
 */
static void
dnv_stripe_multi_pump(struct spdk_bdev_io *bdev_io, bool held)
{
	struct dnv_stripe_io *io = (struct dnv_stripe_io *)bdev_io->driver_ctx;
	struct dnv_stripe_channel *ch = io->ch;
	struct dnv_stripe *s = ch->s;
	struct dnv_stripe_member *m;
	uint64_t first, num;
	uint32_t i;
	int rc;

	io->pumping = true;
	while (!io->failed && io->slot < s->n) {
		i = io->slot;
		num = dnv_stripe_map_share(io->a, io->b, i, s->n, s->shift, &first);
		if (num == 0) {
			/* No share, no piece; a held piece always has one. */
			assert(!held);
			io->slot++;
			continue;
		}
		m = &s->members[i];
		if (!held) {
			if (!dnv_stripe_piece_ok(ch, i)) {
				dnv_stripe_stat_inc(&m->refused);
				dnv_stripe_multi_fail(io, dnv_stripe_pack_error(SPDK_BDEV_IO_STATUS_FAILED, NULL));
				break;
			}
			ch->m[i].inflight++;
		}
		held = false;

		if (bdev_io->type == SPDK_BDEV_IO_TYPE_UNMAP) {
			rc = spdk_bdev_unmap_blocks(m->desc, ch->m[i].ch, first, num, dnv_stripe_multi_done,
						    bdev_io);
		} else {
			rc = spdk_bdev_write_zeroes_blocks(m->desc, ch->m[i].ch, first, num,
							   dnv_stripe_multi_done, bdev_io);
		}
		if (spdk_likely(rc == 0)) {
			io->outstanding++;
			io->slot++;
			dnv_stripe_stat_inc(bdev_io->type == SPDK_BDEV_IO_TYPE_UNMAP ? &m->unmaps :
					    &m->write_zeroes);
			continue;
		}
		if (rc == -ENOMEM && dnv_stripe_wait(bdev_io, i, dnv_stripe_multi_retry) == 0) {
			break;
		}
		SPDK_ERRLOG("stripe %s: member %u (%s) refused a piece (%s): %s\n", s->name, i,
			    m->name, dnv_stripe_type_str(bdev_io), spdk_strerror(-rc));
		dnv_stripe_stat_inc(&m->refused);
		dnv_stripe_piece_put(ch, i);
		dnv_stripe_multi_fail(io, dnv_stripe_pack_error(SPDK_BDEV_IO_STATUS_FAILED, NULL));
		break;
	}
	io->pumping = false;
	dnv_stripe_multi_maybe_complete(bdev_io);
}

static void
dnv_stripe_multi_retry(void *arg)
{
	struct spdk_bdev_io *bdev_io = arg;
	struct dnv_stripe_io *io = (struct dnv_stripe_io *)bdev_io->driver_ctx;
	struct dnv_stripe_channel *ch = io->ch;
	uint32_t i = io->slot;

	io->waiting = false;
	if (io->failed || dnv_stripe_mstate(&ch->s->members[i]) != DNV_STRIPE_PRESENT) {
		/* A piece failed meanwhile: send nothing more. Else the member
		 * went away while the piece waited (DESIGN 5.6). */
		if (!io->failed) {
			dnv_stripe_stat_inc(&ch->s->members[i].refused);
			dnv_stripe_multi_fail(io, dnv_stripe_pack_error(SPDK_BDEV_IO_STATUS_FAILED, NULL));
		}
		dnv_stripe_piece_put(ch, i);
		dnv_stripe_multi_maybe_complete(bdev_io);
		return;
	}
	dnv_stripe_multi_pump(bdev_io, true);
}

/* The slot a piece went to: the member whose bdev it ran on (members are
 * distinct bdevs, DESIGN 8). A closed slot has no piece in flight; its bdev
 * pointer may be stale. UINT32_MAX if none, which cannot happen. */
static uint32_t
dnv_stripe_piece_slot(const struct dnv_stripe_io *io, const struct spdk_bdev_io *child)
{
	const struct dnv_stripe *s = io->ch->s;
	uint32_t i;

	for (i = 0; i < s->nslots; i++) {
		if (s->members[i].bdev == child->bdev &&
		    dnv_stripe_mstate(&s->members[i]) != DNV_STRIPE_CLOSED) {
			return i;
		}
	}
	assert(false);
	return UINT32_MAX;
}

static void
dnv_stripe_multi_done(struct spdk_bdev_io *child, bool success, void *cb_arg)
{
	struct spdk_bdev_io *bdev_io = cb_arg;
	struct dnv_stripe_io *io = (struct dnv_stripe_io *)bdev_io->driver_ctx;
	struct dnv_stripe_channel *ch = io->ch;
	uint32_t i = dnv_stripe_piece_slot(io, child);
	uint64_t packed;
	int status;

	assert(io->outstanding > 0);
	if (!success) {
		/* The status and detail go to the parent when the first failure
		 * happens (DESIGN 5.3). A later failure is read the same way, for
		 * the slot's counters, and the first one put back. */
		status = spdk_bdev_io_set_base_io_status(bdev_io, child);
		packed = dnv_stripe_pack_error(status, child);
		if (i != UINT32_MAX) {
			dnv_stripe_note_error(&ch->s->members[i], packed);
		}
		if (io->failed) {
			dnv_stripe_set_packed(bdev_io, io->first_error);
		} else {
			dnv_stripe_multi_fail(io, packed);
		}
	}
	/* The free runs this thread's io_wait entries at once, on this stack
	 * (DESIGN 5.6), this IO's own retry among them. The piece stays
	 * counted until the free returns, so that the retry cannot complete
	 * the parent: only the last line here does. */
	spdk_bdev_free_io(child);
	io->outstanding--;
	if (i != UINT32_MAX) {
		dnv_stripe_piece_put(ch, i);
	}
	dnv_stripe_multi_maybe_complete(bdev_io);
}

/* ------------------------------------------------------------------ */
/* bdev function table entries                                          */
/* ------------------------------------------------------------------ */

void
dnv_stripe_submit_request(struct spdk_io_channel *_ch, struct spdk_bdev_io *bdev_io)
{
	struct dnv_stripe_channel *ch = spdk_io_channel_get_ctx(_ch);
	struct dnv_stripe_io *io = (struct dnv_stripe_io *)bdev_io->driver_ctx;
	struct dnv_stripe *s = ch->s;

	memset(io, 0, sizeof(*io));
	io->ch = ch;

	switch (bdev_io->type) {
	case SPDK_BDEV_IO_TYPE_READ:
		if (bdev_io->u.bdev.iovs == NULL || bdev_io->u.bdev.iovs[0].iov_base == NULL) {
			spdk_bdev_io_get_buf(bdev_io, dnv_stripe_read_get_buf_cb,
					     bdev_io->u.bdev.num_blocks * (uint64_t)bdev_io->bdev->blocklen);
			return;
		}
		dnv_stripe_rw_start(ch, bdev_io);
		return;
	case SPDK_BDEV_IO_TYPE_WRITE:
		if (s->kind != DNV_STRIPE_KIND_STRIPE) {
			break;
		}
		dnv_stripe_rw_start(ch, bdev_io);
		return;
	case SPDK_BDEV_IO_TYPE_UNMAP:
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		if (s->kind != DNV_STRIPE_KIND_STRIPE) {
			break;
		}
		if (spdk_unlikely(bdev_io->u.bdev.offset_blocks > s->size_blocks ||
				  bdev_io->u.bdev.num_blocks > s->size_blocks - bdev_io->u.bdev.offset_blocks)) {
			SPDK_ERRLOG("stripe %s: %s past the end\n", s->name, dnv_stripe_type_str(bdev_io));
			spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
			return;
		}
		io->a = bdev_io->u.bdev.offset_blocks;
		io->b = io->a + bdev_io->u.bdev.num_blocks;
		io->slot = 0;
		dnv_stripe_multi_pump(bdev_io, false);
		return;
	case SPDK_BDEV_IO_TYPE_RESET:
		/* DESIGN 5.5: never passed to a member or a source; the layer
		 * skips a reset when the IO drains in time. Never NOMEM. */
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	default:
		break;
	}
	/* Not advertised (DESIGN 5.1); a write-like IO to a view reaches
	 * nothing: the view opened its source read-only. */
	spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
}

bool
dnv_stripe_io_type_supported(void *ctx, enum spdk_bdev_io_type type)
{
	const struct dnv_stripe *s = ctx;

	switch (type) {
	case SPDK_BDEV_IO_TYPE_READ:
		return true;
	case SPDK_BDEV_IO_TYPE_WRITE:
	case SPDK_BDEV_IO_TYPE_UNMAP:
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		return s->kind == DNV_STRIPE_KIND_STRIPE;
	default:
		/* No RESET, FLUSH, COPY, COMPARE, ZCOPY, ABORT, SEEK or NVMe
		 * passthrough (DESIGN 5.1). */
		return false;
	}
}

struct spdk_io_channel *
dnv_stripe_get_io_channel(void *ctx)
{
	return spdk_get_io_channel(ctx);
}

int
dnv_stripe_get_ctx_size(void)
{
	return sizeof(struct dnv_stripe_io);
}

/* ------------------------------------------------------------------ */
/* Channels                                                            */
/* ------------------------------------------------------------------ */

size_t
dnv_stripe_ch_ctx_size(uint32_t nslots)
{
	return sizeof(struct dnv_stripe_channel) + (size_t)nslots * sizeof(struct dnv_stripe_ch_member);
}

static void
dnv_stripe_ch_put_all(struct dnv_stripe_channel *ch)
{
	struct dnv_stripe_ch_member *cm;
	uint32_t i;

	for (i = 0; i < ch->s->nslots; i++) {
		cm = &ch->m[i];
		if (cm->inflight != 0) {
			/* No IO is outstanding on a channel being destroyed. */
			SPDK_ERRLOG("%s %s: channel destroyed with %u pieces in flight to member %u\n",
				    dnv_stripe_kind_str(ch->s->kind), ch->s->name, cm->inflight, i);
			assert(false);
		}
		if (cm->detaching) {
			/* A detach waits on this channel: it is done here. */
			dnv_stripe_finish_detach(ch, i);
		} else if (cm->ch != NULL) {
			spdk_put_io_channel(cm->ch);
			cm->ch = NULL;
		}
	}
}

/* A channel takes a channel of every present slot and skips the removed and
 * closed ones (DESIGN 3; 7, step 1). */
int
dnv_stripe_ch_create(void *io_device, void *ctx_buf)
{
	struct dnv_stripe *s = io_device;
	struct dnv_stripe_channel *ch = ctx_buf;
	struct dnv_stripe_member *m;
	uint32_t i;

	ch->s = s;
	for (i = 0; i < s->nslots; i++) {
		m = &s->members[i];
		ch->m[i].ch = NULL;
		ch->m[i].inflight = 0;
		ch->m[i].detaching = false;
		ch->m[i].detach_iter = NULL;
		if (dnv_stripe_mstate(m) != DNV_STRIPE_PRESENT) {
			continue;
		}
		ch->m[i].ch = spdk_bdev_get_io_channel(m->desc);
		if (ch->m[i].ch == NULL) {
			SPDK_ERRLOG("%s %s: no IO channel of member %u (%s) on thread %s\n",
				    dnv_stripe_kind_str(s->kind), s->name, i, m->name,
				    spdk_thread_get_name(spdk_get_thread()));
			dnv_stripe_ch_put_all(ch);
			return -ENOMEM;
		}
	}
	return 0;
}

void
dnv_stripe_ch_destroy(void *io_device, void *ctx_buf)
{
	dnv_stripe_ch_put_all(ctx_buf);
}

/* ------------------------------------------------------------------ */
/* The detach visit (the app thread starts it)                          */
/* ------------------------------------------------------------------ */

static void
dnv_stripe_detach_visit(struct spdk_io_channel_iter *it)
{
	struct dnv_stripe_op *op = spdk_io_channel_iter_get_ctx(it);
	struct dnv_stripe_channel *ch = spdk_io_channel_get_ctx(spdk_io_channel_iter_get_channel(it));
	struct dnv_stripe_ch_member *cm = &ch->m[op->slot];

	if (cm->ch == NULL) {
		assert(cm->inflight == 0);
		spdk_for_each_channel_continue(it, 0);
		return;
	}
	/* The state is already "removed", so no new piece goes to it; the
	 * visit goes on when the last piece in flight has ended. */
	assert(!cm->detaching);
	cm->detaching = true;
	cm->detach_iter = it;
	if (cm->inflight == 0) {
		dnv_stripe_finish_detach(ch, op->slot);
	}
}

static void
dnv_stripe_visit_end(struct spdk_io_channel_iter *it, int status)
{
	struct dnv_stripe_op *op = spdk_io_channel_iter_get_ctx(it);

	op->visit_cb(op, status);
}

void
dnv_stripe_ch_visit_detach(struct dnv_stripe_op *op, dnv_stripe_visit_cb cb)
{
	DNV_STRIPE_ASSERT_APP();
	op->visit_cb = cb;
	spdk_for_each_channel(op->s, dnv_stripe_detach_visit, op, dnv_stripe_visit_end);
}
