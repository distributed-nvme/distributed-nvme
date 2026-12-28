/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_concat: IO channels, the IO path and the channel visits of the
 * control operations (concat/design/DESIGN.md 2, 3, 4, 5.5, 5.6, 6.3).
 *
 * Every function here but dnv_concat_ch_visit runs on a channel thread and
 * touches only its own channel. The member table is read without locks: the
 * count with ACQUIRE (DESIGN 3.1), a slot's state with ACQUIRE (3.3); the
 * other fields of a published slot do not change.
 *
 * A "piece" is one member IO sent for a concat IO. While a piece is sent or
 * waits for memory, the channel's in-flight count of its member is held
 * (DESIGN 2); a detach of the member waits until that count is 0 (6.3), so
 * a member channel is never put under a piece.
 */

#include "spdk/stdinc.h"
#include "spdk/likely.h"
#include "spdk/string.h"
#include "spdk/util.h"

#include "dnv_concat_internal.h"

/* ------------------------------------------------------------------ */
/* Member table                                                        */
/* ------------------------------------------------------------------ */

uint32_t
dnv_concat_lookup(const struct dnv_concat *c, uint32_t n, uint64_t off)
{
	const struct dnv_concat_member *m;
	uint32_t lo = 0, hi = n, mid;

	if (n == 0) {
		return 0;
	}
	/* The last slot whose offset is at most off (offsets ascend). */
	while (hi - lo > 1) {
		mid = lo + (hi - lo) / 2;
		if (c->members[mid].offset_blocks <= off) {
			lo = mid;
		} else {
			hi = mid;
		}
	}
	m = &c->members[lo];
	if (off < m->offset_blocks || off - m->offset_blocks >= m->num_blocks) {
		return n;
	}
	return lo;
}

uint64_t
dnv_concat_pack_error(int status, const struct spdk_bdev_io *base_io)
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
 * dnv_concat_pack_error); returns the status. */
static int
dnv_concat_set_packed(struct spdk_bdev_io *bdev_io, uint64_t w)
{
	int status = dnv_concat_err_status(w);

	switch (status) {
	case SPDK_BDEV_IO_STATUS_NVME_ERROR:
		spdk_bdev_io_set_nvme_status(bdev_io, dnv_concat_err_high(w),
					     (int)dnv_concat_err_byte(w, 1), (int)dnv_concat_err_byte(w, 2));
		break;
	case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
		spdk_bdev_io_set_scsi_status(bdev_io, (enum spdk_scsi_status)dnv_concat_err_byte(w, 1),
					     (enum spdk_scsi_sense)dnv_concat_err_byte(w, 2),
					     (uint8_t)dnv_concat_err_byte(w, 3),
					     (uint8_t)dnv_concat_err_byte(w, 4));
		break;
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		spdk_bdev_io_set_aio_status(bdev_io, (int)(int32_t)dnv_concat_err_high(w));
		break;
	default:
		break;
	}
	return status;
}

/* A member IO ended in error (DESIGN 9: errors, last_error). */
static void
dnv_concat_note_error(struct dnv_concat_member *m, uint64_t packed)
{
	dnv_concat_stat_inc(&m->errors);
	__atomic_store_n(&m->last_error, packed, __ATOMIC_RELAXED);
}

/* ------------------------------------------------------------------ */
/* Pieces and the detach of a member                                    */
/* ------------------------------------------------------------------ */

/* A new piece may go to slot s from this channel (DESIGN 3.3, 4.5). */
static inline bool
dnv_concat_piece_ok(const struct dnv_concat_channel *ch, uint32_t s)
{
	const struct dnv_concat_ch_member *cm = &ch->m[s];

	return dnv_concat_mstate(&ch->c->members[s]) == DNV_CONCAT_PRESENT && cm->ch != NULL &&
	       !cm->detaching;
}

/* The detach of slot s on this channel ends: put the member's channel and
 * let the visit go on (DESIGN 3.4, 6.3). */
static void
dnv_concat_finish_detach(struct dnv_concat_channel *ch, uint32_t s)
{
	struct dnv_concat_ch_member *cm = &ch->m[s];
	struct spdk_io_channel_iter *i = cm->detach_iter;

	assert(cm->inflight == 0);
	if (cm->ch != NULL) {
		spdk_put_io_channel(cm->ch);
		cm->ch = NULL;
	}
	cm->detaching = false;
	cm->detach_iter = NULL;
	if (i != NULL) {
		spdk_for_each_channel_continue(i, 0);
	}
}

/* A held piece of slot s ended or was dropped. */
static void
dnv_concat_piece_put(struct dnv_concat_channel *ch, uint32_t s)
{
	struct dnv_concat_ch_member *cm = &ch->m[s];

	assert(cm->inflight > 0);
	cm->inflight--;
	if (spdk_unlikely(cm->detaching) && cm->inflight == 0) {
		dnv_concat_finish_detach(ch, s);
	}
}

/* -ENOMEM from a member submit: wait on that member's bdev and channel,
 * the piece's count held (DESIGN 4.5). */
static int
dnv_concat_wait(struct spdk_bdev_io *bdev_io, uint32_t s, spdk_bdev_io_wait_cb cb)
{
	struct dnv_concat_io *io = (struct dnv_concat_io *)bdev_io->driver_ctx;
	struct dnv_concat_channel *ch = io->ch;
	int rc;

	io->slot = s;
	io->waiting = true;
	io->wait.bdev = ch->c->members[s].bdev;
	io->wait.cb_fn = cb;
	io->wait.cb_arg = bdev_io;
	rc = spdk_bdev_queue_io_wait(io->wait.bdev, ch->m[s].ch, &io->wait);
	if (rc != 0) {
		SPDK_ERRLOG("concat %s: cannot wait for memory on member %u: %s\n", ch->c->name, s,
			    spdk_strerror(-rc));
		io->waiting = false;
	}
	return rc;
}

/* ------------------------------------------------------------------ */
/* Read and write (DESIGN 4.2)                                          */
/* ------------------------------------------------------------------ */

static void
dnv_concat_rw_done(struct spdk_bdev_io *child, bool success, void *cb_arg)
{
	struct spdk_bdev_io *bdev_io = cb_arg;
	struct dnv_concat_io *io = (struct dnv_concat_io *)bdev_io->driver_ctx;
	struct dnv_concat_channel *ch = io->ch;
	uint32_t s = io->slot;
	int status;

	/* The member's status and its detail, unchanged (DESIGN 1.6): what
	 * spdk_bdev_io_complete_base_io_status does, with the status kept for
	 * the member's counters. */
	status = spdk_bdev_io_set_base_io_status(bdev_io, child);
	if (!success) {
		dnv_concat_note_error(&ch->c->members[s], dnv_concat_pack_error(status, child));
	}
	/* The free may run other IO's retries (DESIGN 4.5); this IO has no
	 * other piece, so none of them is its own. */
	spdk_bdev_free_io(child);
	dnv_concat_piece_put(ch, s);
	spdk_bdev_io_complete(bdev_io, status);
}

static void dnv_concat_rw_retry(void *arg);

/* Send the piece of a read or write whose count is held. */
static void
dnv_concat_rw_submit(struct spdk_bdev_io *bdev_io)
{
	struct dnv_concat_io *io = (struct dnv_concat_io *)bdev_io->driver_ctx;
	struct dnv_concat_channel *ch = io->ch;
	uint32_t s = io->slot;
	struct dnv_concat_member *m = &ch->c->members[s];
	uint64_t off = bdev_io->u.bdev.offset_blocks - m->offset_blocks;
	int rc;

	if (bdev_io->type == SPDK_BDEV_IO_TYPE_READ) {
		rc = spdk_bdev_readv_blocks(m->desc, ch->m[s].ch, bdev_io->u.bdev.iovs,
					    bdev_io->u.bdev.iovcnt, off, bdev_io->u.bdev.num_blocks,
					    dnv_concat_rw_done, bdev_io);
	} else {
		rc = spdk_bdev_writev_blocks(m->desc, ch->m[s].ch, bdev_io->u.bdev.iovs,
					     bdev_io->u.bdev.iovcnt, off, bdev_io->u.bdev.num_blocks,
					     dnv_concat_rw_done, bdev_io);
	}
	if (spdk_likely(rc == 0)) {
		return;
	}
	if (rc == -ENOMEM && dnv_concat_wait(bdev_io, s, dnv_concat_rw_retry) == 0) {
		return;
	}
	SPDK_ERRLOG("concat %s: member %u (%s) refused a %s: %s\n", ch->c->name, s, m->name,
		    bdev_io->type == SPDK_BDEV_IO_TYPE_READ ? "read" : "write", spdk_strerror(-rc));
	dnv_concat_stat_inc(&m->refused);
	dnv_concat_piece_put(ch, s);
	spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
}

/* The member has memory again: resume at the refused piece, checking the
 * member's state first (DESIGN 4.5). */
static void
dnv_concat_rw_retry(void *arg)
{
	struct spdk_bdev_io *bdev_io = arg;
	struct dnv_concat_io *io = (struct dnv_concat_io *)bdev_io->driver_ctx;
	struct dnv_concat_channel *ch = io->ch;
	uint32_t s = io->slot;

	io->waiting = false;
	if (dnv_concat_mstate(&ch->c->members[s]) != DNV_CONCAT_PRESENT) {
		dnv_concat_stat_inc(&ch->c->members[s].refused);
		dnv_concat_piece_put(ch, s);
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
	dnv_concat_rw_submit(bdev_io);
}

static void
dnv_concat_rw_start(struct dnv_concat_channel *ch, struct spdk_bdev_io *bdev_io)
{
	struct dnv_concat_io *io = (struct dnv_concat_io *)bdev_io->driver_ctx;
	struct dnv_concat *c = ch->c;
	uint64_t off = bdev_io->u.bdev.offset_blocks;
	uint64_t num = bdev_io->u.bdev.num_blocks;
	uint32_t n = dnv_concat_count(c);
	uint32_t s = dnv_concat_lookup(c, n, off);
	struct dnv_concat_member *m;

	if (spdk_unlikely(s == n)) {
		SPDK_ERRLOG("concat %s: block %" PRIu64 " is in no member\n", c->name, off);
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
	m = &c->members[s];
	/* The layer splits at multiples of A and members start at multiples
	 * of A, so this cannot happen (DESIGN 4.2). */
	if (spdk_unlikely(num > m->offset_blocks + m->num_blocks - off)) {
		SPDK_ERRLOG("concat %s: %s at block %" PRIu64 ", %" PRIu64 " blocks, crosses the end "
			    "of member %u (%s)\n", c->name,
			    bdev_io->type == SPDK_BDEV_IO_TYPE_READ ? "read" : "write", off, num, s,
			    m->name);
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
	if (spdk_unlikely(!dnv_concat_piece_ok(ch, s))) {
		dnv_concat_stat_inc(&m->refused);
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
	ch->m[s].inflight++;
	io->slot = s;
	dnv_concat_rw_submit(bdev_io);
}

static void
dnv_concat_read_get_buf_cb(struct spdk_io_channel *_ch, struct spdk_bdev_io *bdev_io, bool success)
{
	if (!success) {
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
	dnv_concat_rw_start(spdk_io_channel_get_ctx(_ch), bdev_io);
}

/* ------------------------------------------------------------------ */
/* Unmap, Write Zeroes and reset: several pieces (DESIGN 4.3, 4.4)      */
/* ------------------------------------------------------------------ */

static void dnv_concat_multi_done(struct spdk_bdev_io *child, bool success, void *cb_arg);
static void dnv_concat_multi_retry(void *arg);

/* The first failure wins (DESIGN 4.3); its packed status is kept. */
static void
dnv_concat_multi_fail(struct dnv_concat_io *io, uint64_t packed)
{
	if (!io->failed) {
		io->failed = true;
		io->status = dnv_concat_err_status(packed);
		io->first_error = packed;
	}
}

/* The parent ends with its last piece. */
static void
dnv_concat_multi_maybe_complete(struct spdk_bdev_io *bdev_io)
{
	struct dnv_concat_io *io = (struct dnv_concat_io *)bdev_io->driver_ctx;

	if (io->pumping || io->waiting || io->outstanding > 0) {
		return;
	}
	spdk_bdev_io_complete(bdev_io, io->failed ? io->status : SPDK_BDEV_IO_STATUS_SUCCESS);
}

static int
dnv_concat_multi_send(struct spdk_bdev_io *bdev_io, struct dnv_concat_member *m,
		      struct spdk_io_channel *mch, uint64_t off, uint64_t num)
{
	switch (bdev_io->type) {
	case SPDK_BDEV_IO_TYPE_UNMAP:
		return spdk_bdev_unmap_blocks(m->desc, mch, off, num, dnv_concat_multi_done, bdev_io);
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		return spdk_bdev_write_zeroes_blocks(m->desc, mch, off, num, dnv_concat_multi_done,
						     bdev_io);
	default:
		return spdk_bdev_reset(m->desc, mch, dnv_concat_multi_done, bdev_io);
	}
}

/*
 * Send pieces from the cursor on: Unmap and Write Zeroes cut at member ends,
 * in member order (io->next .. io->end); a reset to every present member
 * this channel holds (io->slot .. io->end). held: the count of the piece at
 * the cursor is already held (a retry after -ENOMEM, slot io->slot). Stops
 * at the first failure, and while a piece waits for memory.
 */
static void
dnv_concat_multi_pump(struct spdk_bdev_io *bdev_io, bool held)
{
	struct dnv_concat_io *io = (struct dnv_concat_io *)bdev_io->driver_ctx;
	struct dnv_concat_channel *ch = io->ch;
	struct dnv_concat *c = ch->c;
	bool reset = bdev_io->type == SPDK_BDEV_IO_TYPE_RESET;
	struct dnv_concat_member *m;
	uint64_t off = 0, num = 0;
	uint32_t n, s;
	int rc;

	io->pumping = true;
	while (!io->failed) {
		n = dnv_concat_count(c);
		if (reset) {
			if (!held) {
				/* Never an attaching, removed or closed member (DESIGN 4.4). */
				while (io->slot < spdk_min(io->end, (uint64_t)n) &&
				       !dnv_concat_piece_ok(ch, io->slot)) {
					io->slot++;
				}
				if (io->slot >= spdk_min(io->end, (uint64_t)n)) {
					break;
				}
				ch->m[io->slot].inflight++;
			}
			s = io->slot;
			m = &c->members[s];
		} else {
			if (io->next >= io->end) {
				break;
			}
			if (!held) {
				s = dnv_concat_lookup(c, n, io->next);
				if (spdk_unlikely(s == n)) {
					SPDK_ERRLOG("concat %s: block %" PRIu64 " is in no member\n", c->name,
						    io->next);
					dnv_concat_multi_fail(io, dnv_concat_pack_error(SPDK_BDEV_IO_STATUS_FAILED,
							      NULL));
					break;
				}
				if (!dnv_concat_piece_ok(ch, s)) {
					dnv_concat_stat_inc(&c->members[s].refused);
					dnv_concat_multi_fail(io, dnv_concat_pack_error(SPDK_BDEV_IO_STATUS_FAILED,
							      NULL));
					break;
				}
				ch->m[s].inflight++;
				io->slot = s;
			}
			s = io->slot;
			m = &c->members[s];
			off = io->next - m->offset_blocks;
			num = spdk_min(io->end, m->offset_blocks + m->num_blocks) - io->next;
		}
		held = false;

		rc = dnv_concat_multi_send(bdev_io, m, ch->m[s].ch, off, num);
		if (spdk_likely(rc == 0)) {
			io->outstanding++;
			if (reset) {
				io->slot++;
			} else {
				io->next += num;
				dnv_concat_stat_inc(bdev_io->type == SPDK_BDEV_IO_TYPE_UNMAP ? &m->unmaps :
						    &m->write_zeroes);
			}
			continue;
		}
		if (rc == -ENOMEM && dnv_concat_wait(bdev_io, s, dnv_concat_multi_retry) == 0) {
			break;
		}
		SPDK_ERRLOG("concat %s: member %u (%s) refused a piece of type %d: %s\n", c->name, s,
			    m->name, bdev_io->type, spdk_strerror(-rc));
		dnv_concat_stat_inc(&m->refused);
		dnv_concat_piece_put(ch, s);
		dnv_concat_multi_fail(io, dnv_concat_pack_error(SPDK_BDEV_IO_STATUS_FAILED, NULL));
		break;
	}
	io->pumping = false;
	dnv_concat_multi_maybe_complete(bdev_io);
}

static void
dnv_concat_multi_retry(void *arg)
{
	struct spdk_bdev_io *bdev_io = arg;
	struct dnv_concat_io *io = (struct dnv_concat_io *)bdev_io->driver_ctx;
	struct dnv_concat_channel *ch = io->ch;
	uint32_t s = io->slot;

	io->waiting = false;
	if (io->failed || dnv_concat_mstate(&ch->c->members[s]) != DNV_CONCAT_PRESENT) {
		/* A piece failed meanwhile: send nothing more. Else the member
		 * went away while the piece waited (DESIGN 4.5). */
		if (!io->failed) {
			dnv_concat_stat_inc(&ch->c->members[s].refused);
			dnv_concat_multi_fail(io, dnv_concat_pack_error(SPDK_BDEV_IO_STATUS_FAILED, NULL));
		}
		dnv_concat_piece_put(ch, s);
		dnv_concat_multi_maybe_complete(bdev_io);
		return;
	}
	dnv_concat_multi_pump(bdev_io, true);
}

/* The slot a piece went to: the member whose bdev it ran on, among the
 * slots this IO can have used (UINT32_MAX if none, which cannot happen). A
 * closed slot has no piece in flight; its bdev pointer may be stale. */
static uint32_t
dnv_concat_piece_slot(const struct dnv_concat_io *io, const struct spdk_bdev_io *child)
{
	const struct dnv_concat *c = io->ch->c;
	uint32_t n = dnv_concat_count(c);
	uint32_t s;

	for (s = io->first_slot; s < n; s++) {
		if (c->members[s].bdev == child->bdev &&
		    dnv_concat_mstate(&c->members[s]) != DNV_CONCAT_CLOSED) {
			return s;
		}
	}
	assert(false);
	return UINT32_MAX;
}

static void
dnv_concat_multi_done(struct spdk_bdev_io *child, bool success, void *cb_arg)
{
	struct spdk_bdev_io *bdev_io = cb_arg;
	struct dnv_concat_io *io = (struct dnv_concat_io *)bdev_io->driver_ctx;
	struct dnv_concat_channel *ch = io->ch;
	uint32_t s = dnv_concat_piece_slot(io, child);
	uint64_t packed;
	int status;

	assert(io->outstanding > 0);
	if (!success) {
		/* The status and detail go to the parent when the first failure
		 * happens (DESIGN 4.3). A later failure is read the same way, for
		 * the member's counters, and the first one put back. */
		status = spdk_bdev_io_set_base_io_status(bdev_io, child);
		packed = dnv_concat_pack_error(status, child);
		if (s != UINT32_MAX) {
			dnv_concat_note_error(&ch->c->members[s], packed);
		}
		if (io->failed) {
			dnv_concat_set_packed(bdev_io, io->first_error);
		} else {
			dnv_concat_multi_fail(io, packed);
		}
	}
	/* The free runs this thread's io_wait entries at once, on this stack
	 * (DESIGN 4.5), this IO's own retry among them. The piece stays
	 * counted until the free returns, so that the retry cannot complete
	 * the parent: only the last line here does. */
	spdk_bdev_free_io(child);
	io->outstanding--;
	if (s != UINT32_MAX) {
		dnv_concat_piece_put(ch, s);
	}
	dnv_concat_multi_maybe_complete(bdev_io);
}

/* ------------------------------------------------------------------ */
/* bdev function table entries                                          */
/* ------------------------------------------------------------------ */

void
dnv_concat_submit_request(struct spdk_io_channel *_ch, struct spdk_bdev_io *bdev_io)
{
	struct dnv_concat_channel *ch = spdk_io_channel_get_ctx(_ch);
	struct dnv_concat_io *io = (struct dnv_concat_io *)bdev_io->driver_ctx;
	struct dnv_concat *c = ch->c;

	memset(io, 0, sizeof(*io));
	io->ch = ch;

	switch (bdev_io->type) {
	case SPDK_BDEV_IO_TYPE_READ:
		if (bdev_io->u.bdev.iovs == NULL || bdev_io->u.bdev.iovs[0].iov_base == NULL) {
			spdk_bdev_io_get_buf(bdev_io, dnv_concat_read_get_buf_cb,
					     bdev_io->u.bdev.num_blocks * (uint64_t)bdev_io->bdev->blocklen);
			return;
		}
		dnv_concat_rw_start(ch, bdev_io);
		return;
	case SPDK_BDEV_IO_TYPE_WRITE:
		dnv_concat_rw_start(ch, bdev_io);
		return;
	case SPDK_BDEV_IO_TYPE_UNMAP:
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		io->next = bdev_io->u.bdev.offset_blocks;
		io->end = bdev_io->u.bdev.offset_blocks + bdev_io->u.bdev.num_blocks;
		io->first_slot = dnv_concat_lookup(c, dnv_concat_count(c), io->next);
		dnv_concat_multi_pump(bdev_io, false);
		return;
	case SPDK_BDEV_IO_TYPE_RESET:
		io->slot = 0;
		io->first_slot = 0;
		io->end = dnv_concat_count(c);
		dnv_concat_multi_pump(bdev_io, false);
		return;
	default:
		/* Not advertised (DESIGN 4.1). */
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
}

bool
dnv_concat_io_type_supported(void *ctx, enum spdk_bdev_io_type type)
{
	switch (type) {
	case SPDK_BDEV_IO_TYPE_READ:
	case SPDK_BDEV_IO_TYPE_WRITE:
	case SPDK_BDEV_IO_TYPE_UNMAP:
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
	case SPDK_BDEV_IO_TYPE_RESET:
		return true;
	default:
		/* No FLUSH, COPY, COMPARE, ZCOPY, ABORT, SEEK or NVMe
		 * passthrough (DESIGN 4.1). */
		return false;
	}
}

struct spdk_io_channel *
dnv_concat_get_io_channel(void *ctx)
{
	return spdk_get_io_channel(ctx);
}

int
dnv_concat_get_ctx_size(void)
{
	return sizeof(struct dnv_concat_io);
}

/* ------------------------------------------------------------------ */
/* Channels                                                            */
/* ------------------------------------------------------------------ */

static void
dnv_concat_ch_put_all(struct dnv_concat_channel *ch)
{
	struct dnv_concat_ch_member *cm;
	uint32_t s;

	for (s = 0; s < DNV_CONCAT_MAX_MEMBERS; s++) {
		cm = &ch->m[s];
		if (cm->inflight != 0) {
			/* No concat IO is outstanding on a channel being destroyed. */
			SPDK_ERRLOG("concat %s: channel destroyed with %u pieces in flight to member %u\n",
				    ch->c->name, cm->inflight, s);
			assert(false);
		}
		if (cm->detaching) {
			/* A detach waits on this channel: it is done here. */
			dnv_concat_finish_detach(ch, s);
		} else if (cm->ch != NULL) {
			spdk_put_io_channel(cm->ch);
			cm->ch = NULL;
		}
	}
}

/* A channel created later reads the published table (DESIGN 3.2): it takes
 * a channel of every attaching or present member, and skips the removed
 * and closed ones (6.1). */
int
dnv_concat_ch_create(void *io_device, void *ctx_buf)
{
	struct dnv_concat *c = io_device;
	struct dnv_concat_channel *ch = ctx_buf;
	struct dnv_concat_member *m;
	uint32_t n = dnv_concat_count(c);
	uint32_t s, st;

	ch->c = c;
	for (s = 0; s < n; s++) {
		m = &c->members[s];
		st = dnv_concat_mstate(m);
		if (st != DNV_CONCAT_ATTACHING && st != DNV_CONCAT_PRESENT) {
			continue;
		}
		ch->m[s].ch = spdk_bdev_get_io_channel(m->desc);
		if (ch->m[s].ch == NULL) {
			SPDK_ERRLOG("concat %s: no IO channel of member %u (%s) on thread %s\n", c->name,
				    s, m->name, spdk_thread_get_name(spdk_get_thread()));
			dnv_concat_ch_put_all(ch);
			return -ENOMEM;
		}
	}
	return 0;
}

void
dnv_concat_ch_destroy(void *io_device, void *ctx_buf)
{
	dnv_concat_ch_put_all(ctx_buf);
}

/* ------------------------------------------------------------------ */
/* Visits of the control operations (app thread starts them)            */
/* ------------------------------------------------------------------ */

static struct dnv_concat_channel *
dnv_concat_iter_channel(struct spdk_io_channel_iter *i)
{
	return spdk_io_channel_get_ctx(spdk_io_channel_iter_get_channel(i));
}

static void
dnv_concat_attach_visit(struct spdk_io_channel_iter *i)
{
	struct dnv_concat_op *op = spdk_io_channel_iter_get_ctx(i);
	struct dnv_concat_channel *ch = dnv_concat_iter_channel(i);
	struct dnv_concat_ch_member *cm = &ch->m[op->slot];
	struct dnv_concat_member *m = &op->c->members[op->slot];

	if (cm->ch == NULL) {
		cm->ch = spdk_bdev_get_io_channel(m->desc);
		if (cm->ch == NULL) {
			SPDK_ERRLOG("concat %s: no IO channel of member %u (%s) on thread %s\n",
				    op->c->name, op->slot, m->name,
				    spdk_thread_get_name(spdk_get_thread()));
			spdk_for_each_channel_continue(i, -ENOMEM);
			return;
		}
	}
	spdk_for_each_channel_continue(i, 0);
}

static void
dnv_concat_release_visit(struct spdk_io_channel_iter *i)
{
	struct dnv_concat_op *op = spdk_io_channel_iter_get_ctx(i);
	struct dnv_concat_channel *ch = dnv_concat_iter_channel(i);
	struct dnv_concat_ch_member *cm = &ch->m[op->slot];

	/* No piece goes to an attaching slot: it is outside the size, and a
	 * reset skips it (DESIGN 4.4, 5.6). */
	assert(cm->inflight == 0);
	if (cm->ch != NULL) {
		spdk_put_io_channel(cm->ch);
		cm->ch = NULL;
	}
	spdk_for_each_channel_continue(i, 0);
}

static void
dnv_concat_detach_visit(struct spdk_io_channel_iter *i)
{
	struct dnv_concat_op *op = spdk_io_channel_iter_get_ctx(i);
	struct dnv_concat_channel *ch = dnv_concat_iter_channel(i);
	struct dnv_concat_ch_member *cm = &ch->m[op->slot];

	if (cm->ch == NULL) {
		assert(cm->inflight == 0);
		spdk_for_each_channel_continue(i, 0);
		return;
	}
	/* The state is already "removed", so no new piece goes to it; the
	 * visit goes on when the last piece in flight has ended. */
	assert(!cm->detaching);
	cm->detaching = true;
	cm->detach_iter = i;
	if (cm->inflight == 0) {
		dnv_concat_finish_detach(ch, op->slot);
	}
}

static void
dnv_concat_visit_end(struct spdk_io_channel_iter *i, int status)
{
	struct dnv_concat_op *op = spdk_io_channel_iter_get_ctx(i);

	op->visit_cb(op, status);
}

void
dnv_concat_ch_visit(struct dnv_concat_op *op, enum dnv_concat_visit kind, dnv_concat_visit_cb cb)
{
	spdk_channel_msg fn;

	DNV_CONCAT_ASSERT_APP();
	switch (kind) {
	case DNV_CONCAT_VISIT_ATTACH:
		fn = dnv_concat_attach_visit;
		break;
	case DNV_CONCAT_VISIT_RELEASE:
		fn = dnv_concat_release_visit;
		break;
	default:
		fn = dnv_concat_detach_visit;
		break;
	}
	op->visit_cb = cb;
	spdk_for_each_channel(op->c, fn, op, dnv_concat_visit_end);
}
