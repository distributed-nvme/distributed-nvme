/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_tgt_probe_bdev: the product RPC by which a disk node's agent probes its
 * disk (docs/DECISIONS.md row 160): one read of one block of a named bdev.
 * It needs nothing of dnvtest, so that every dnv_tgt carries it.
 *
 *  dnv_tgt_probe_bdev {"name": a bdev's name or alias (required),
 *                      "offset_blocks": the block to read (0),
 *                      "timeout_ms": 1 to 60000 (2000)}      (at run time)
 *    -> {"ok": true, "write_cache": spdk_bdev_has_write_cache() of the bdev,
 *        read when it was opened}
 *    or an error, its code a negative errno (N the block, NAME the name the
 *    call gave):
 *      -32602 "Invalid parameters": the params do not decode (none, no name,
 *        a member of another type, an unknown member)
 *      -EINVAL "timeout_ms must be 1 to 60000"
 *      -EINVAL "block N is beyond the end of NAME (M blocks)"
 *      -ENODEV "no bdev named NAME"
 *      -EIO "the read of block N of NAME failed: nvme status sct S sc C, aio
 *        result R" (S and C spdk_bdev_io_get_nvme_status's, R
 *        spdk_bdev_io_get_aio_status's)
 *      -ETIMEDOUT "the read of block N of NAME did not end within T ms"
 *      -ETIMEDOUT "a probe read of NAME begun A ms ago has not ended": an
 *        earlier probe read of the same bdev is in flight and at least this
 *        call's timeout_ms old (A its age)
 *      -EBUSY "a probe read of NAME is in flight": an earlier probe read of
 *        the same bdev is in flight and younger than this call's timeout_ms
 *      -ENOMEM: no context, buffer, channel or timer
 *      -ESHUTDOWN "the application is shutting down": the call came after
 *        dnv_tgt_probe_shutdown() ran, or waited when it ran
 *      another negative errno, "cannot open NAME: ..." or "cannot read
 *        NAME: ...": what spdk_bdev_open_ext or spdk_bdev_read_blocks answered
 *
 * The bdev is opened read-only and without a claim, so that a bdev another
 * module claimed (a store's base, the block-size adapter's base) is read as
 * well, and closed when the read ends. One bdev has at most one probe read in
 * flight: a call that finds one answers at once and reads nothing, so a disk
 * that never answers holds one context and one descriptor, not one for each
 * call. The read is never aborted or reset: the bdev may be a store's base,
 * and a reset would fail the store's IO. A timeout answers the call and
 * leaves the read to end by itself.
 *
 * Threads: every function of this file runs on the app thread. SPDK runs the
 * JSON-RPC handlers there; the read is submitted on the app thread's channel
 * of the bdev, so its completion and the io-wait callback run there; the
 * timer is a poller of the app thread; dnv_tgt_probe_shutdown() runs in the
 * application's shutdown callback, which SPDK calls on the app thread. So
 * g_probes takes no lock.
 */

#include "spdk/stdinc.h"
#include "spdk/bdev.h"
#include "spdk/env.h"
#include "spdk/json.h"
#include "spdk/jsonrpc.h"
#include "spdk/log.h"
#include "spdk/queue.h"
#include "spdk/rpc.h"
#include "spdk/string.h"
#include "spdk/thread.h"
#include "spdk/util.h"

#include "dnv_tgt.h"

#define DNV_TGT_PROBE_DEFAULT_MS	2000u
#define DNV_TGT_PROBE_MAX_MS		60000u

/*
 * One probe: one call of dnv_tgt_probe_bdev and its read.
 *
 * The lifetime rule; every function of this file keeps to it.
 *  P1. A request is answered exactly once, through probe_answer_result or
 *      probe_answer_error. Each sends the answer and then sets p->request to
 *      NULL; no function reads p->request after that, and each returns at
 *      once when it finds it NULL. A request whose connection closed is
 *      still answered once: SPDK drops the answer and frees the request
 *      itself. (A call for which no context could be allocated is answered
 *      -ENOMEM by the handler alone: there is no p.)
 *  P2. A context is freed in one function, probe_release: it unregisters the
 *      timer, puts the channel, closes the descriptor, frees the buffer, takes
 *      the context off g_probes and frees it. It is called from two places
 *      only: the read's completion callback, and a path on which no read was
 *      submitted and no io-wait entry is queued (the params are refused, the
 *      call came after the shutdown, the open failed, the offset is refused,
 *      another read is in flight, an allocation failed, the submit answered
 *      an error other than a queued -ENOMEM).
 *  P3. The timer callback never frees. It unregisters the timer, answers
 *      -ETIMEDOUT when the request is unanswered, and returns. The context
 *      stays on g_probes, owned by the read, which is neither aborted nor
 *      reset.
 *  P4. The completion callback reads the status from the bdev_io, calls
 *      spdk_bdev_free_io, answers when the request is unanswered (the result,
 *      or -EIO) and calls probe_release. After a timeout answer or a shutdown
 *      answer it only releases: a late completion touches the context, which
 *      P2 and P3 keep allocated, and never the request, which P1 made NULL.
 *  P5. dnv_tgt_probe_shutdown() sets g_probe_shutdown, which makes every
 *      later call answer -ESHUTDOWN, and answers -ESHUTDOWN to every context
 *      of g_probes whose request is unanswered, unregistering its timer. It
 *      frees nothing: SPDK frees its JSON-RPC server when the application
 *      stops, and a completion may come after that; by P1 it then finds no
 *      request.
 *  P6. A context with an io-wait entry queued counts as a read in flight: it
 *      stays on g_probes, its io-wait callback submits the read whether the
 *      request was answered meanwhile or not, and it is not freed until that
 *      read completed.
 * g_probes holds exactly the contexts whose read is in flight (submitted, or
 * waiting in the io-wait queue); listed says that p is on it.
 */
struct dnv_tgt_probe {
	struct spdk_jsonrpc_request	*request;	/* NULL once answered (P1) */
	/* The params, decoded in place. */
	char				*name;
	uint64_t			offset_blocks;
	uint32_t			timeout_ms;

	struct spdk_bdev_desc		*desc;
	struct spdk_bdev		*bdev;
	struct spdk_io_channel		*ch;
	void				*buf;		/* one block */
	bool				write_cache;
	uint64_t			start_ticks;	/* when the read was first submitted */
	struct spdk_poller		*timer;
	struct spdk_bdev_io_wait_entry	wait;
	bool				listed;		/* on g_probes */
	TAILQ_ENTRY(dnv_tgt_probe)	link;
};

static TAILQ_HEAD(, dnv_tgt_probe) g_probes = TAILQ_HEAD_INITIALIZER(g_probes);
static bool g_probe_shutdown;

static const struct spdk_json_object_decoder g_probe_decoders[] = {
	{"name", offsetof(struct dnv_tgt_probe, name), spdk_json_decode_string},
	{"offset_blocks", offsetof(struct dnv_tgt_probe, offset_blocks), spdk_json_decode_uint64, true},
	{"timeout_ms", offsetof(struct dnv_tgt_probe, timeout_ms), spdk_json_decode_uint32, true},
};

/* P1: the result. */
static void
probe_answer_result(struct dnv_tgt_probe *p)
{
	struct spdk_json_write_ctx *w;

	if (p->request == NULL) {
		return;
	}
	w = spdk_jsonrpc_begin_result(p->request);
	spdk_json_write_object_begin(w);
	spdk_json_write_named_bool(w, "ok", true);
	spdk_json_write_named_bool(w, "write_cache", p->write_cache);
	spdk_json_write_object_end(w);
	spdk_jsonrpc_end_result(p->request, w);
	p->request = NULL;
}

static void probe_answer_error(struct dnv_tgt_probe *p, int code, const char *fmt, ...)
__attribute__((format(printf, 3, 4)));

/* P1: an error, code a negative errno or a JSON-RPC code. */
static void
probe_answer_error(struct dnv_tgt_probe *p, int code, const char *fmt, ...)
{
	char msg[512];
	va_list ap;

	if (p->request == NULL) {
		return;
	}
	va_start(ap, fmt);
	vsnprintf(msg, sizeof(msg), fmt, ap);
	va_end(ap);
	spdk_jsonrpc_send_error_response(p->request, code, msg);
	p->request = NULL;
}

/* P2: the one place a context is freed. */
static void
probe_release(struct dnv_tgt_probe *p)
{
	assert(p->request == NULL);
	spdk_poller_unregister(&p->timer);
	if (p->ch != NULL) {
		spdk_put_io_channel(p->ch);
	}
	if (p->desc != NULL) {
		spdk_bdev_close(p->desc);
	}
	if (p->buf != NULL) {
		spdk_dma_free(p->buf);
	}
	if (p->listed) {
		TAILQ_REMOVE(&g_probes, p, link);
	}
	free(p->name);
	free(p);
}

static void
probe_event_cb(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
	/* Nothing to do on any event: the descriptor closes when the read
	 * ends, and a removal of the bdev waits for that. */
	(void)type;
	(void)bdev;
	(void)ctx;
}

/* How long ago p's read was first submitted, in milliseconds. */
static uint64_t
probe_age_ms(const struct dnv_tgt_probe *p)
{
	uint64_t hz = spdk_get_ticks_hz();
	uint64_t ticks = spdk_get_ticks() - p->start_ticks;

	return ticks / hz * 1000u + ticks % hz * 1000u / hz;
}

/* The context whose read is in flight on bdev, or NULL. */
static struct dnv_tgt_probe *
probe_in_flight(const struct spdk_bdev *bdev)
{
	struct dnv_tgt_probe *p;

	TAILQ_FOREACH(p, &g_probes, link) {
		if (p->bdev == bdev) {
			return p;
		}
	}
	return NULL;
}

/* P4. */
static void
probe_done(struct spdk_bdev_io *bdev_io, bool success, void *arg)
{
	struct dnv_tgt_probe *p = arg;
	uint32_t cdw0;
	int sct, sc, aio;

	spdk_bdev_io_get_nvme_status(bdev_io, &cdw0, &sct, &sc);
	spdk_bdev_io_get_aio_status(bdev_io, &aio);
	spdk_bdev_free_io(bdev_io);
	if (success) {
		probe_answer_result(p);
	} else {
		SPDK_WARNLOG("dnv_tgt_probe_bdev: the read of block %" PRIu64 " of %s failed: nvme "
			     "status sct %d sc %d, aio result %d\n", p->offset_blocks, p->name, sct, sc,
			     aio);
		probe_answer_error(p, -EIO, "the read of block %" PRIu64 " of %s failed: nvme status "
				   "sct %d sc %d, aio result %d", p->offset_blocks, p->name, sct, sc, aio);
	}
	probe_release(p);
}

/* P3. */
static int
probe_timer(void *arg)
{
	struct dnv_tgt_probe *p = arg;

	spdk_poller_unregister(&p->timer);
	if (p->request != NULL) {
		SPDK_WARNLOG("dnv_tgt_probe_bdev: the read of block %" PRIu64 " of %s did not end "
			     "within %u ms\n", p->offset_blocks, p->name, (unsigned int)p->timeout_ms);
		probe_answer_error(p, -ETIMEDOUT, "the read of block %" PRIu64 " of %s did not end "
				   "within %u ms", p->offset_blocks, p->name,
				   (unsigned int)p->timeout_ms);
	}
	return SPDK_POLLER_BUSY;
}

/* Submit the read; also the io-wait callback (P6). */
static void
probe_submit(void *arg)
{
	struct dnv_tgt_probe *p = arg;
	int rc;

	rc = spdk_bdev_read_blocks(p->desc, p->ch, p->buf, p->offset_blocks, 1, probe_done, p);
	if (rc == -ENOMEM) {
		p->wait.bdev = p->bdev;
		p->wait.cb_fn = probe_submit;
		p->wait.cb_arg = p;
		rc = spdk_bdev_queue_io_wait(p->bdev, p->ch, &p->wait);
		if (rc == 0) {
			return;
		}
	}
	if (rc != 0) {
		probe_answer_error(p, rc, "cannot read %s: %s", p->name, spdk_strerror(-rc));
		probe_release(p);
	}
}

static void
rpc_dnv_tgt_probe_bdev(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct dnv_tgt_probe *p, *other;
	uint64_t num_blocks, age_ms;
	uint32_t block_size;
	size_t align;
	int rc;

	assert(spdk_thread_is_app_thread(NULL));
	p = calloc(1, sizeof(*p));
	if (p == NULL) {
		spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
		return;
	}
	p->request = request;
	p->timeout_ms = DNV_TGT_PROBE_DEFAULT_MS;

	if (spdk_json_decode_object(params, g_probe_decoders, SPDK_COUNTOF(g_probe_decoders), p)) {
		probe_answer_error(p, SPDK_JSONRPC_ERROR_INVALID_PARAMS, "Invalid parameters");
		probe_release(p);
		return;
	}
	if (p->timeout_ms < 1 || p->timeout_ms > DNV_TGT_PROBE_MAX_MS) {
		probe_answer_error(p, -EINVAL, "timeout_ms must be 1 to %u", DNV_TGT_PROBE_MAX_MS);
		probe_release(p);
		return;
	}
	if (g_probe_shutdown) {
		probe_answer_error(p, -ESHUTDOWN, "the application is shutting down");
		probe_release(p);
		return;
	}

	rc = spdk_bdev_open_ext(p->name, false, probe_event_cb, p, &p->desc);
	if (rc != 0) {
		p->desc = NULL;
		if (rc == -ENODEV) {
			probe_answer_error(p, rc, "no bdev named %s", p->name);
		} else {
			probe_answer_error(p, rc, "cannot open %s: %s", p->name, spdk_strerror(-rc));
		}
		probe_release(p);
		return;
	}
	p->bdev = spdk_bdev_desc_get_bdev(p->desc);
	p->write_cache = spdk_bdev_has_write_cache(p->bdev);
	num_blocks = spdk_bdev_get_num_blocks(p->bdev);
	if (p->offset_blocks >= num_blocks) {
		probe_answer_error(p, -EINVAL, "block %" PRIu64 " is beyond the end of %s (%" PRIu64
				   " blocks)", p->offset_blocks, p->name, num_blocks);
		probe_release(p);
		return;
	}

	/* One probe read in flight for each bdev, whatever name the calls
	 * give it. */
	other = probe_in_flight(p->bdev);
	if (other != NULL) {
		age_ms = probe_age_ms(other);
		if (age_ms >= p->timeout_ms) {
			probe_answer_error(p, -ETIMEDOUT, "a probe read of %s begun %" PRIu64 " ms ago "
					   "has not ended", p->name, age_ms);
		} else {
			probe_answer_error(p, -EBUSY, "a probe read of %s is in flight", p->name);
		}
		probe_release(p);
		return;
	}

	/* One block, aligned for the bdev; a block size that is no power of two
	 * (interleaved metadata) cannot be an alignment. */
	block_size = spdk_bdev_get_block_size(p->bdev);
	align = spdk_bdev_get_buf_align(p->bdev);
	if (spdk_u32_is_pow2(block_size)) {
		align = spdk_max(align, (size_t)block_size);
	}
	p->buf = spdk_dma_zmalloc(block_size, align, NULL);
	p->ch = p->buf != NULL ? spdk_bdev_get_io_channel(p->desc) : NULL;
	p->timer = p->ch != NULL ? SPDK_POLLER_REGISTER(probe_timer, p,
			(uint64_t)p->timeout_ms * 1000u) : NULL;
	if (p->timer == NULL) {
		probe_answer_error(p, -ENOMEM, "no memory to read %s", p->name);
		probe_release(p);
		return;
	}
	p->start_ticks = spdk_get_ticks();
	TAILQ_INSERT_TAIL(&g_probes, p, link);
	p->listed = true;
	probe_submit(p);
}
SPDK_RPC_REGISTER("dnv_tgt_probe_bdev", rpc_dnv_tgt_probe_bdev, SPDK_RPC_RUNTIME)

/* P5; dnv_tgt.h. */
void
dnv_tgt_probe_shutdown(void)
{
	struct dnv_tgt_probe *p;

	assert(spdk_thread_is_app_thread(NULL));
	g_probe_shutdown = true;
	TAILQ_FOREACH(p, &g_probes, link) {
		spdk_poller_unregister(&p->timer);
		if (p->request != NULL) {
			SPDK_NOTICELOG("dnv_tgt_probe_bdev %s: answered at application shutdown\n",
				       p->name);
			probe_answer_error(p, -ESHUTDOWN, "the application is shutting down");
		}
	}
}
