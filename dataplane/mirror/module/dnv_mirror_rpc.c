/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_mirror JSON-RPC interface (DESIGN 13).
 *
 * Every call is registered with SPDK_RPC_REGISTER as a runtime call and
 * decodes its parameters with spdk_json_decode_object and the hand-written
 * decoder tables below; nothing comes from spdk_internal/rpc_autogen.h,
 * which SPDK does not install (DESIGN 16). The handlers call the dnv_api_*
 * functions of dnv_mirror_core.c and dnv_mirror_fill.c and answer the
 * request from their callbacks.
 *
 * Threads: SPDK runs every RPC handler on the app thread, and every
 * dnv_api_* callback runs on the app thread too (ARCHITECTURE.md
 * "Threads"), so nothing in this file needs a lock.
 *
 * Errors: a parameter that does not decode or does not make sense gets
 * SPDK_JSONRPC_ERROR_INVALID_PARAMS. An error from the mirror is answered
 * with the API's negative errno as the code (SPDK's own convention, as in
 * spdk_jsonrpc_send_error_response(request, rc, spdk_strerror(-rc))) and the
 * API's message, or strerror when it gave none.
 */

#include "spdk/stdinc.h"
#include "spdk/rpc.h"
#include "spdk/jsonrpc.h"
#include "spdk/json.h"
#include "spdk/util.h"
#include "spdk/string.h"
#include "spdk/base64.h"
#include "spdk/uuid.h"
#include "spdk/log.h"

#include "dnv_mirror_internal.h"

/*
 * The largest data bitmap this file accepts in a chunked upload (bytes; 2^29
 * regions). It bounds what one call can make the app allocate.
 */
#define DNV_RPC_MAX_BITMAP_BYTES	(64u * 1024u * 1024u)

/* ------------------------------------------------------------------ */
/* Request context                                                     */
/* ------------------------------------------------------------------ */

/*
 * One JSON-RPC request in flight. It is freed once the request has been
 * answered AND every dnv_api_* call made with it has returned, so an API
 * that calls back before it returns (for example dnv_api_dispatch with
 * -ENODEV) can never touch a freed context or freed strings.
 */
struct rpc_ctx {
	struct spdk_jsonrpc_request	*request;
	const char			*method;
	int				calls;		/* dnv_api_* calls not yet returned */
	bool				answered;
	bool				want_warning;	/* forced start: reply has a warning */
	/* Answered by dnv_mirror_rpc_shutdown() before the module called back:
	 * the pending callback only frees the context (it holds one "call"). */
	bool				orphan;
	bool				waiting;	/* on g_rpc_waiting (not answered yet) */
	TAILQ_ENTRY(rpc_ctx)		link;

	/* Strings passed to the API; they live as long as the context. */
	char				name[DNV_MAX_NAME];
	char				s1[DNV_MAX_NAME];
	char				s2[DNV_MAX_NAME];
	char				msg[512];	/* success message of create/start */

	union {
		struct dnv_create_req	create;
		struct dnv_start_req	start;
	} req;

	void				*buf;		/* data bitmap, freed with the context */
	uint64_t			*regions;	/* scrub regions, freed with the context */
};

/* Requests with a context that are not answered yet (app thread), and
 * whether dnv_mirror_rpc_shutdown() ran. */
static TAILQ_HEAD(, rpc_ctx) g_rpc_waiting = TAILQ_HEAD_INITIALIZER(g_rpc_waiting);
static bool g_rpc_shutdown;

/* prefix starts the message of the two errors answered here (a start's
 * DNV_START_UNWRITTEN: nothing was opened). */
static struct rpc_ctx *
rpc_ctx_new_prefixed(struct spdk_jsonrpc_request *request, const char *method, const char *name,
		     const char *prefix)
{
	struct rpc_ctx *ctx;

	if (g_rpc_shutdown) {
		/* The server goes away with the application: answer now. */
		spdk_jsonrpc_send_error_response_fmt(request, -ESHUTDOWN,
						     "%sthe application is shutting down", prefix);
		return NULL;
	}
	ctx = calloc(1, sizeof(*ctx));

	if (ctx == NULL) {
		SPDK_ERRLOG("%s: out of memory\n", method);
		spdk_jsonrpc_send_error_response_fmt(request, -ENOMEM, "%s%s", prefix,
						     spdk_strerror(ENOMEM));
		return NULL;
	}
	ctx->request = request;
	ctx->method = method;
	if (name != NULL) {
		snprintf(ctx->name, sizeof(ctx->name), "%s", name);
	}
	TAILQ_INSERT_TAIL(&g_rpc_waiting, ctx, link);
	ctx->waiting = true;
	return ctx;
}

static struct rpc_ctx *
rpc_ctx_new(struct spdk_jsonrpc_request *request, const char *method, const char *name)
{
	return rpc_ctx_new_prefixed(request, method, name, "");
}

/* The request has been answered (exactly once). */
static void
rpc_ctx_mark_answered(struct rpc_ctx *ctx)
{
	assert(!ctx->answered);
	if (ctx->waiting) {
		TAILQ_REMOVE(&g_rpc_waiting, ctx, link);
		ctx->waiting = false;
	}
	ctx->answered = true;
}

static void
rpc_ctx_release(struct rpc_ctx *ctx)
{
	if (ctx->answered && ctx->calls == 0) {
		free(ctx->buf);
		free(ctx->regions);
		free(ctx);
	}
}

/* Every dnv_api_* callback starts with this: true when the request was
 * already answered at shutdown, in which case the context is released and
 * the callback must return at once without touching it. */
static bool
rpc_ctx_orphan_done(struct rpc_ctx *ctx)
{
	if (!ctx->orphan) {
		return false;
	}
	ctx->orphan = false;
	assert(ctx->calls > 0);
	ctx->calls--;
	rpc_ctx_release(ctx);
	return true;
}

/*
 * Public (dnv_mirror.h), app thread: answer every request that still waits
 * for the module with -ESHUTDOWN. SPDK frees the JSON-RPC server and its
 * connections when the application stops, while the module answers some
 * calls (create, start, stop, membership changes) only later, during or
 * after the bdev layer's shutdown; an answer then would write to freed
 * memory. The module still calls back exactly once for each of them; that
 * callback only frees the context.
 */
void
dnv_mirror_rpc_shutdown(void)
{
	struct rpc_ctx *ctx;

	g_rpc_shutdown = true;
	while ((ctx = TAILQ_FIRST(&g_rpc_waiting)) != NULL) {
		SPDK_NOTICELOG("%s %s: answered at application shutdown\n", ctx->method, ctx->name);
		spdk_jsonrpc_send_error_response(ctx->request, -ESHUTDOWN,
						 "the application is shutting down");
		rpc_ctx_mark_answered(ctx);
		ctx->orphan = true;
		ctx->calls++;	/* released by the module's callback (rpc_ctx_orphan_done) */
	}
}

/* Bracket every dnv_api_* call: enter before, leave right after it returns.
 * Nothing may touch ctx after rpc_ctx_leave(). */
static void
rpc_ctx_enter(struct rpc_ctx *ctx)
{
	ctx->calls++;
}

static void
rpc_ctx_leave(struct rpc_ctx *ctx)
{
	assert(ctx->calls > 0);
	ctx->calls--;
	rpc_ctx_release(ctx);
}

/* Answer with an error. rc is the API's negative errno; a non-negative rc on
 * an error path is answered as -EIO so that a failure never reads as success.
 * May free ctx. */
static void
rpc_ctx_send_error(struct rpc_ctx *ctx, int rc, const char *msg)
{
	assert(!ctx->answered);
	if (rc >= 0) {
		rc = -EIO;
	}
	if (msg == NULL || msg[0] == '\0') {
		msg = spdk_strerror(-rc);
	}
	SPDK_DEBUGLOG(dnv_mirror, "%s %s: error %d: %s\n", ctx->method, ctx->name, rc, msg);
	spdk_jsonrpc_send_error_response(ctx->request, rc, msg);
	rpc_ctx_mark_answered(ctx);
	rpc_ctx_release(ctx);
}

static void rpc_ctx_send_error_fmt(struct rpc_ctx *ctx, int rc, const char *fmt, ...)
__attribute__((format(printf, 3, 4)));

static void
rpc_ctx_send_error_fmt(struct rpc_ctx *ctx, int rc, const char *fmt, ...)
{
	char msg[512];
	va_list ap;

	va_start(ap, fmt);
	vsnprintf(msg, sizeof(msg), fmt, ap);
	va_end(ap);
	rpc_ctx_send_error(ctx, rc, msg);
}

/* Answer true. May free ctx. */
static void
rpc_ctx_send_true(struct rpc_ctx *ctx)
{
	assert(!ctx->answered);
	spdk_jsonrpc_send_bool_response(ctx->request, true);
	rpc_ctx_mark_answered(ctx);
	rpc_ctx_release(ctx);
}

/* INVALID_PARAMS answer for a request that has no context yet. */
static void rpc_send_invalid(struct spdk_jsonrpc_request *request, const char *fmt, ...)
__attribute__((format(printf, 2, 3)));

static void
rpc_send_invalid(struct spdk_jsonrpc_request *request, const char *fmt, ...)
{
	char msg[512];
	va_list ap;

	va_start(ap, fmt);
	vsnprintf(msg, sizeof(msg), fmt, ap);
	va_end(ap);
	SPDK_DEBUGLOG(dnv_mirror, "invalid parameters: %s\n", msg);
	spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS, msg);
}

/* ------------------------------------------------------------------ */
/* Decoders                                                            */
/* ------------------------------------------------------------------ */

/* A list of up to DNV_MIRROR_MAX_SLOTS strings (the legs of create/start). */
struct rpc_str_list {
	size_t	count;
	char	*items[DNV_MIRROR_MAX_SLOTS];
};

static int
rpc_decode_str_list(const struct spdk_json_val *val, void *out)
{
	struct rpc_str_list *l = out;

	/* Entries decoded before a failure stay in items[] and are freed by
	 * rpc_str_list_free(); more than DNV_MIRROR_MAX_SLOTS fails. */
	return spdk_json_decode_array(val, spdk_json_decode_string, l->items,
				      SPDK_COUNTOF(l->items), &l->count, sizeof(char *));
}

static void
rpc_str_list_free(struct rpc_str_list *l)
{
	size_t i;

	for (i = 0; i < SPDK_COUNTOF(l->items); i++) {
		free(l->items[i]);
		l->items[i] = NULL;
	}
	l->count = 0;
}

/* A list of uint64 of any length (the regions of a scrub repair). */
struct rpc_u64_list {
	size_t		count;
	uint64_t	*items;
};

static int
rpc_decode_u64_list(const struct spdk_json_val *val, void *out)
{
	struct rpc_u64_list *l = out;
	size_t max;

	if (val->type != SPDK_JSON_VAL_ARRAY_BEGIN) {
		return -1;
	}
	free(l->items);
	l->items = NULL;
	l->count = 0;
	/* val->len counts every value inside the array, so it bounds the
	 * number of elements; a nested value makes the decode fail anyway. */
	max = val->len;
	if (max == 0) {
		return 0;
	}
	l->items = calloc(max, sizeof(uint64_t));
	if (l->items == NULL) {
		return -1;
	}
	return spdk_json_decode_array(val, spdk_json_decode_uint64, l->items, max, &l->count,
				      sizeof(uint64_t));
}

/* Optional numbers whose presence matters (0 is a valid value). */
struct rpc_opt_u64 {
	bool		set;
	uint64_t	val;
};

static int
rpc_decode_opt_u64(const struct spdk_json_val *val, void *out)
{
	struct rpc_opt_u64 *o = out;

	if (spdk_json_decode_uint64(val, &o->val) != 0) {
		return -1;
	}
	o->set = true;
	return 0;
}

struct rpc_opt_u32 {
	bool		set;
	uint32_t	val;
};

static int
rpc_decode_opt_u32(const struct spdk_json_val *val, void *out)
{
	struct rpc_opt_u32 *o = out;

	if (spdk_json_decode_uint32(val, &o->val) != 0) {
		return -1;
	}
	o->set = true;
	return 0;
}

/* ------------------------------------------------------------------ */
/* Parameter checks (each sends INVALID_PARAMS and returns false)      */
/* ------------------------------------------------------------------ */

/* A name, bdev name, leg name or lease group: present, not empty, and short
 * enough for the API's fixed buffers (DNV_MAX_NAME with its NUL). */
static bool
rpc_check_str(struct spdk_jsonrpc_request *request, const char *method, const char *field,
	      const char *s)
{
	if (s == NULL || s[0] == '\0') {
		rpc_send_invalid(request, "%s: '%s' must be a non-empty string", method, field);
		return false;
	}
	if (strlen(s) >= DNV_MAX_NAME) {
		rpc_send_invalid(request, "%s: '%s' is longer than %d characters", method, field,
				 DNV_MAX_NAME - 1);
		return false;
	}
	return true;
}

static bool
rpc_check_legs(struct spdk_jsonrpc_request *request, const char *method,
	       const struct rpc_str_list *legs, size_t min, size_t max)
{
	size_t i, j;

	if (legs->count < min || legs->count > max) {
		rpc_send_invalid(request, "%s: 'legs' must list %zu to %zu bdev names", method, min,
				 max);
		return false;
	}
	for (i = 0; i < legs->count; i++) {
		if (!rpc_check_str(request, method, "legs", legs->items[i])) {
			return false;
		}
		for (j = 0; j < i; j++) {
			if (strcmp(legs->items[i], legs->items[j]) == 0) {
				rpc_send_invalid(request, "%s: leg '%s' is given twice", method,
						 legs->items[i]);
				return false;
			}
		}
	}
	return true;
}

static void
rpc_decode_failed(struct spdk_jsonrpc_request *request, const char *method)
{
	rpc_send_invalid(request, "%s: invalid parameters (unknown, missing, duplicate or "
			 "mistyped field)", method);
}

/* ------------------------------------------------------------------ */
/* Status JSON (DESIGN 13 "The status")                                */
/* ------------------------------------------------------------------ */

/* A string from a fixed-size array, which may lack its NUL if full. */
static void
rpc_write_fixed_str(struct spdk_json_write_ctx *w, const char *name, const char *s, size_t cap,
		    bool empty_is_null)
{
	size_t len = strnlen(s, cap);

	spdk_json_write_name(w, name);
	if (len == 0 && empty_is_null) {
		spdk_json_write_null(w);
	} else {
		spdk_json_write_string_raw(w, s, len);
	}
}

static void
rpc_write_str_or_null(struct spdk_json_write_ctx *w, const char *name, const char *s)
{
	if (s == NULL) {
		spdk_json_write_named_null(w, name);
	} else {
		spdk_json_write_named_string(w, name, s);
	}
}

static const char *
rpc_fill_mode_str(enum dnv_fill_mode mode)
{
	switch (mode) {
	case DNV_FILL_CATCHUP:
		return "catchup";
	case DNV_FILL_COMPARE:
		return "compare";
	case DNV_FILL_COPY:
		return "copy";
	default:
		return "none";
	}
}

/* missed_regions means something only for a leg that misses writes: out,
 * filling, or failing (about to be out). Healthy, removed and empty legs
 * report 0. */
static bool
rpc_leg_misses_writes(const char *state)
{
	return state != NULL && (strcmp(state, "out") == 0 || strcmp(state, "filling") == 0 ||
				 strcmp(state, "failing") == 0);
}

static void
rpc_write_leg(struct spdk_json_write_ctx *w, int slot, const struct dnv_leg_status *leg)
{
	spdk_json_write_object_begin(w);

	/* legs[] of the snapshot is indexed by slot. */
	spdk_json_write_named_int32(w, "slot", slot);
	rpc_write_fixed_str(w, "uuid", leg->uuid, sizeof(leg->uuid), true);
	rpc_write_fixed_str(w, "bdev", leg->bdev, sizeof(leg->bdev), true);
	rpc_write_str_or_null(w, "state", leg->state);

	if (leg->has_failure) {
		spdk_json_write_named_object_begin(w, "failure");
		rpc_write_str_or_null(w, "reason", dnv_fail_reason_str(leg->failure.reason));
		spdk_json_write_named_int32(w, "nvme_sct", leg->failure.sct);
		spdk_json_write_named_int32(w, "nvme_sc", leg->failure.sc);
		spdk_json_write_named_uint64(w, "time", leg->failure.wall_ms);
		spdk_json_write_object_end(w);
	} else {
		spdk_json_write_named_null(w, "failure");
	}

	spdk_json_write_name(w, "missed_regions");
	if (!rpc_leg_misses_writes(leg->state)) {
		spdk_json_write_uint64(w, 0);
	} else if (leg->missed_known) {
		spdk_json_write_uint64(w, leg->missed_regions);
	} else {
		/* DESIGN 7.2 step 10: history unknown, a full compare is needed */
		spdk_json_write_string(w, "unknown");
	}

	if (leg->fill_mode != DNV_FILL_NONE) {
		spdk_json_write_named_object_begin(w, "fill");
		spdk_json_write_named_string(w, "mode", rpc_fill_mode_str(leg->fill_mode));
		spdk_json_write_named_uint64(w, "done", leg->fill_done);
		spdk_json_write_named_uint64(w, "total", leg->fill_total);
		spdk_json_write_object_end(w);
	} else {
		spdk_json_write_named_null(w, "fill");
	}

	if (leg->ms_since_contact < 0) {
		spdk_json_write_named_null(w, "ms_since_contact");
	} else {
		spdk_json_write_named_int64(w, "ms_since_contact", leg->ms_since_contact);
	}
	spdk_json_write_named_uint64(w, "ios", leg->ios);
	spdk_json_write_named_uint64(w, "errors", leg->errors);
	spdk_json_write_named_uint64(w, "resets", leg->resets);

	spdk_json_write_object_end(w);
}

#define RPC_WRITE_COUNTER(w, st, field) \
	spdk_json_write_named_uint64((w), #field, (st)->counters.field)

/* One status object. warning (may be NULL) is added as "warning" (the reply
 * of a forced start, DESIGN 7.4). */
static void
rpc_write_status(struct spdk_json_write_ctx *w, const struct dnv_mirror_status *st,
		 const char *warning)
{
	uint32_t i, nrec;

	spdk_json_write_object_begin(w);

	rpc_write_fixed_str(w, "name", st->name, sizeof(st->name), false);
	rpc_write_fixed_str(w, "uuid", st->uuid, sizeof(st->uuid), false);
	rpc_write_str_or_null(w, "state", st->state);
	spdk_json_write_named_uint64(w, "term", st->term);
	rpc_write_fixed_str(w, "instance", st->instance, sizeof(st->instance), false);
	spdk_json_write_named_uint64(w, "generation", st->generation);
	spdk_json_write_named_uint64(w, "durable_generation", st->durable_generation);
	spdk_json_write_named_uint64(w, "region_size", st->region_size);
	spdk_json_write_named_uint64(w, "region_count", st->region_count);
	spdk_json_write_named_uint32(w, "block_size", st->block_size);
	spdk_json_write_named_uint64(w, "size", st->size);
	spdk_json_write_named_uint64(w, "data_offset", st->data_offset);
	spdk_json_write_named_bool(w, "forced", st->forced);
	/* True only for an instance whose dnv_mirror_start decided clean
	 * (DESIGN 7.2 step 5); false after a create, an unclean or a forced
	 * start. */
	spdk_json_write_named_bool(w, "clean_start", st->clean_start);
	spdk_json_write_named_bool(w, "no_orderly", st->no_orderly);
	spdk_json_write_named_bool(w, "sb_stuck", st->sb_stuck);

	spdk_json_write_named_array_begin(w, "legs");
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		rpc_write_leg(w, (int)i, &st->legs[i]);
	}
	spdk_json_write_array_end(w);

	spdk_json_write_named_object_begin(w, "resync");
	spdk_json_write_named_bool(w, "active", st->resync.active);
	spdk_json_write_named_int32(w, "source_slot", st->resync.source_slot);
	spdk_json_write_named_uint64(w, "unverified", st->resync.unverified);
	spdk_json_write_named_uint64(w, "total", st->resync.total);
	spdk_json_write_named_uint64(w, "position", st->resync.position);
	spdk_json_write_object_end(w);

	/* DESIGN 9.2 step 3: the agent answers "wanted" with this token */
	spdk_json_write_named_object_begin(w, "data_bitmap");
	spdk_json_write_named_bool(w, "wanted", st->data_bitmap.wanted);
	spdk_json_write_named_uint64(w, "token", st->data_bitmap.token);
	spdk_json_write_named_bool(w, "given", st->data_bitmap.given);
	spdk_json_write_object_end(w);

	spdk_json_write_named_object_begin(w, "scrub");
	spdk_json_write_named_bool(w, "active", st->scrub.active);
	spdk_json_write_named_uint64(w, "done", st->scrub.done);
	spdk_json_write_named_uint64(w, "total", st->scrub.total);
	spdk_json_write_named_uint64(w, "mismatches", st->scrub.mismatches);
	/* DESIGN 12: the first DNV_SCRUB_MAX_RECORDED mismatching regions */
	spdk_json_write_named_array_begin(w, "regions");
	nrec = spdk_min(st->scrub.nrecorded, (uint32_t)DNV_SCRUB_MAX_RECORDED);
	for (i = 0; i < nrec; i++) {
		spdk_json_write_uint64(w, st->scrub.recorded[i]);
	}
	spdk_json_write_array_end(w);
	spdk_json_write_object_end(w);

	/* DESIGN 9.3, 13: the last fill of this instance that stopped because no
	 * healthy leg could be read in a region; null while none did. */
	if (st->fill_stop.set) {
		spdk_json_write_named_object_begin(w, "fill_stop");
		rpc_write_fixed_str(w, "target", st->fill_stop.target, sizeof(st->fill_stop.target),
				    true);
		spdk_json_write_named_int32(w, "source_slot", st->fill_stop.source_slot);
		spdk_json_write_named_uint64(w, "region", st->fill_stop.region);
		spdk_json_write_named_uint64(w, "time", st->fill_stop.wall_ms);
		spdk_json_write_named_uint64(w, "count", st->fill_stop.count);
		spdk_json_write_object_end(w);
	} else {
		spdk_json_write_named_null(w, "fill_stop");
	}

	spdk_json_write_named_object_begin(w, "lease");
	rpc_write_fixed_str(w, "group", st->lease.group, sizeof(st->lease.group), false);
	spdk_json_write_named_uint64(w, "term", st->lease.term);
	spdk_json_write_named_bool(w, "held", st->lease.held);
	/* The flag is 0: a mirror of the group and term runs (dnv_mirror.h);
	 * held and not serving is 2. */
	spdk_json_write_named_bool(w, "serving", st->lease.serving);
	/* DESIGN 11.2: milliseconds until the lease's expiry, negative once it
	 * passed; null while no mirror of the group and term has run. */
	if (st->lease.has_expiry) {
		spdk_json_write_named_int64(w, "valid_for_ms", st->lease.valid_for_ms);
	} else {
		spdk_json_write_named_null(w, "valid_for_ms");
	}
	spdk_json_write_named_uint32(w, "lease_ms", st->lease.lease_ms);
	/* DESIGN 13: each healthy leg's milliseconds since its last contact
	 * (11.1), null when it has no open descriptor. legs[].ms_since_contact
	 * stays as well, for every attached leg. */
	spdk_json_write_named_array_begin(w, "legs");
	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		const struct dnv_leg_status *ls = &st->legs[i];

		if (ls->state == NULL || strcmp(ls->state, "healthy") != 0) {
			continue;
		}
		spdk_json_write_object_begin(w);
		/* legs[] of the snapshot is indexed by slot. */
		spdk_json_write_named_int32(w, "slot", (int32_t)i);
		if (ls->ms_since_contact < 0) {
			spdk_json_write_named_null(w, "ms_since_contact");
		} else {
			spdk_json_write_named_int64(w, "ms_since_contact", ls->ms_since_contact);
		}
		spdk_json_write_object_end(w);
	}
	spdk_json_write_array_end(w);
	spdk_json_write_object_end(w);

	spdk_json_write_named_object_begin(w, "counters");
	RPC_WRITE_COUNTER(w, st, reads);
	RPC_WRITE_COUNTER(w, st, writes);
	RPC_WRITE_COUNTER(w, st, write_zeroes);
	RPC_WRITE_COUNTER(w, st, unmaps);
	RPC_WRITE_COUNTER(w, st, read_errors);
	RPC_WRITE_COUNTER(w, st, write_errors);
	RPC_WRITE_COUNTER(w, st, read_retries);
	RPC_WRITE_COUNTER(w, st, failed_up);
	RPC_WRITE_COUNTER(w, st, parked_durable);
	RPC_WRITE_COUNTER(w, st, parked_barrier);
	RPC_WRITE_COUNTER(w, st, equalized_regions);
	RPC_WRITE_COUNTER(w, st, equalize_writes);
	RPC_WRITE_COUNTER(w, st, copied_regions);
	RPC_WRITE_COUNTER(w, st, compared_regions);
	RPC_WRITE_COUNTER(w, st, resets);
	RPC_WRITE_COUNTER(w, st, sb_writes);
	RPC_WRITE_COUNTER(w, st, sb_failures);
	spdk_json_write_object_end(w);

	spdk_json_write_named_uint32(w, "deadline_ms", st->deadline_ms);
	spdk_json_write_named_uint64(w, "rate_mib_s", st->rate_mib_s);

	if (warning != NULL && warning[0] != '\0') {
		spdk_json_write_named_string(w, "warning", warning);
	}

	spdk_json_write_object_end(w);
}

/* ------------------------------------------------------------------ */
/* Common callbacks                                                    */
/* ------------------------------------------------------------------ */

/* dnv_api_cb answering true or the error. */
static void
rpc_bool_cb(void *cb_arg, int rc, const char *msg)
{
	struct rpc_ctx *ctx = cb_arg;

	if (rpc_ctx_orphan_done(ctx)) {
		return;
	}
	if (rc != 0) {
		rpc_ctx_send_error(ctx, rc, msg);
		return;
	}
	SPDK_DEBUGLOG(dnv_mirror, "%s %s: done\n", ctx->method, ctx->name);
	rpc_ctx_send_true(ctx);
}

/* Status of the mirror just created or started: answer it as one object. */
static void
rpc_one_status_cb(void *cb_arg, int rc, const struct dnv_mirror_status *st, int count)
{
	struct rpc_ctx *ctx = cb_arg;
	struct spdk_json_write_ctx *w;

	if (rpc_ctx_orphan_done(ctx)) {
		return;
	}
	if (rc != 0 || st == NULL || count < 1) {
		rpc_ctx_send_error_fmt(ctx, rc != 0 ? rc : -ENODEV,
				       "%s of %s succeeded, but its status could not be read: %s",
				       ctx->method, ctx->name,
				       spdk_strerror(rc != 0 ? -rc : ENODEV));
		return;
	}
	w = spdk_jsonrpc_begin_result(ctx->request);
	rpc_write_status(w, &st[0], ctx->want_warning ? ctx->msg : NULL);
	spdk_jsonrpc_end_result(ctx->request, w);
	rpc_ctx_mark_answered(ctx);
	rpc_ctx_release(ctx);
}

/* dnv_api_cb of create and start: on success, read and answer the status. */
static void
rpc_then_status_cb(void *cb_arg, int rc, const char *msg)
{
	struct rpc_ctx *ctx = cb_arg;

	if (rpc_ctx_orphan_done(ctx)) {
		return;
	}
	if (rc != 0) {
		rpc_ctx_send_error(ctx, rc, msg);
		return;
	}
	if (msg != NULL && msg[0] != '\0') {
		snprintf(ctx->msg, sizeof(ctx->msg), "%s", msg);
		if (ctx->want_warning) {
			/* DESIGN 7.4: a forced start can lose acknowledged writes */
			SPDK_WARNLOG("%s %s: %s\n", ctx->method, ctx->name, msg);
		} else {
			SPDK_DEBUGLOG(dnv_mirror, "%s %s: %s\n", ctx->method, ctx->name, msg);
		}
	}
	rpc_ctx_enter(ctx);
	dnv_api_get(ctx->name, rpc_one_status_cb, ctx);
	rpc_ctx_leave(ctx);
}

/* ------------------------------------------------------------------ */
/* dnv_mirror_create (DESIGN 7.1)                                      */
/* ------------------------------------------------------------------ */

struct rpc_create {
	char			*name;
	struct rpc_str_list	legs;
	uint64_t		region_size;
	uint64_t		term;
	char			*lease_group;
	char			*uuid;
	uint64_t		size;
	bool			wipe;
	uint32_t		lease_ms;
	uint32_t		deadline_ms;
	uint64_t		rate_mib_s;
};

static const struct spdk_json_object_decoder rpc_create_decoders[] = {
	{"name", offsetof(struct rpc_create, name), spdk_json_decode_string},
	{"legs", offsetof(struct rpc_create, legs), rpc_decode_str_list},
	{"region_size", offsetof(struct rpc_create, region_size), spdk_json_decode_uint64},
	{"term", offsetof(struct rpc_create, term), spdk_json_decode_uint64},
	{"lease_group", offsetof(struct rpc_create, lease_group), spdk_json_decode_string},
	{"uuid", offsetof(struct rpc_create, uuid), spdk_json_decode_string, true},
	{"size", offsetof(struct rpc_create, size), spdk_json_decode_uint64, true},
	{"wipe", offsetof(struct rpc_create, wipe), spdk_json_decode_bool, true},
	{"lease_ms", offsetof(struct rpc_create, lease_ms), spdk_json_decode_uint32, true},
	{"deadline_ms", offsetof(struct rpc_create, deadline_ms), spdk_json_decode_uint32, true},
	{"rate_mib_s", offsetof(struct rpc_create, rate_mib_s), spdk_json_decode_uint64, true},
};

static void
rpc_dnv_mirror_create(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	static const char *method = "dnv_mirror_create";
	struct rpc_create req = {};
	struct spdk_uuid uuid = {};
	struct dnv_create_req *cr;
	struct rpc_ctx *ctx;
	size_t i;

	if (spdk_json_decode_object(params, rpc_create_decoders, SPDK_COUNTOF(rpc_create_decoders),
				    &req)) {
		rpc_decode_failed(request, method);
		goto out;
	}
	if (!rpc_check_str(request, method, "name", req.name) ||
	    !rpc_check_str(request, method, "lease_group", req.lease_group) ||
	    !rpc_check_legs(request, method, &req.legs, 1, DNV_MIRROR_MAX_LEGS)) {
		goto out;
	}
	/* DESIGN 3.1: whole 4 KiB blocks per region, whole regions of data */
	if (req.region_size == 0 || req.region_size % DNV_MIRROR_BLOCK_SIZE != 0) {
		rpc_send_invalid(request, "%s: 'region_size' must be a non-zero multiple of %u "
				 "bytes", method, DNV_MIRROR_BLOCK_SIZE);
		goto out;
	}
	if (req.size % req.region_size != 0) {
		rpc_send_invalid(request, "%s: 'size' must be a whole number of regions", method);
		goto out;
	}
	if (req.uuid != NULL && spdk_uuid_parse(&uuid, req.uuid) != 0) {
		rpc_send_invalid(request, "%s: 'uuid' is not a UUID: %s", method, req.uuid);
		goto out;
	}

	ctx = rpc_ctx_new(request, method, req.name);
	if (ctx == NULL) {
		goto out;
	}
	cr = &ctx->req.create;
	snprintf(cr->name, sizeof(cr->name), "%s", req.name);
	for (i = 0; i < req.legs.count; i++) {
		snprintf(cr->legs[i], sizeof(cr->legs[i]), "%s", req.legs.items[i]);
	}
	cr->nlegs = (int)req.legs.count;
	cr->region_size = req.region_size;
	cr->term = req.term;
	snprintf(cr->lease_group, sizeof(cr->lease_group), "%s", req.lease_group);
	if (req.uuid != NULL) {
		cr->has_uuid = true;
		spdk_uuid_copy(&cr->uuid, &uuid);
	}
	cr->size = req.size;
	cr->wipe = req.wipe;
	cr->lease_ms = req.lease_ms;
	cr->deadline_ms = req.deadline_ms;
	cr->rate_mib_s = req.rate_mib_s;

	rpc_ctx_enter(ctx);
	dnv_api_create(cr, rpc_then_status_cb, ctx);
	rpc_ctx_leave(ctx);
out:
	free(req.name);
	rpc_str_list_free(&req.legs);
	free(req.lease_group);
	free(req.uuid);
}
SPDK_RPC_REGISTER("dnv_mirror_create", rpc_dnv_mirror_create, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_mirror_start (DESIGN 7.2, 7.4)                                  */
/* ------------------------------------------------------------------ */

struct rpc_start {
	char			*name;
	struct rpc_str_list	legs;
	uint64_t		term;
	char			*lease_group;
	bool			force;
	uint32_t		lease_ms;
	uint32_t		deadline_ms;
	uint64_t		rate_mib_s;
	char			*uuid;
	uint64_t		min_term;
	bool			dry_run;
};

static const struct spdk_json_object_decoder rpc_start_decoders[] = {
	{"name", offsetof(struct rpc_start, name), spdk_json_decode_string},
	{"legs", offsetof(struct rpc_start, legs), rpc_decode_str_list},
	{"term", offsetof(struct rpc_start, term), spdk_json_decode_uint64},
	{"lease_group", offsetof(struct rpc_start, lease_group), spdk_json_decode_string},
	{"force", offsetof(struct rpc_start, force), spdk_json_decode_bool, true},
	{"lease_ms", offsetof(struct rpc_start, lease_ms), spdk_json_decode_uint32, true},
	{"deadline_ms", offsetof(struct rpc_start, deadline_ms), spdk_json_decode_uint32, true},
	{"rate_mib_s", offsetof(struct rpc_start, rate_mib_s), spdk_json_decode_uint64, true},
	{"uuid", offsetof(struct rpc_start, uuid), spdk_json_decode_string, true},
	{"min_term", offsetof(struct rpc_start, min_term), spdk_json_decode_uint64, true},
	{"dry_run", offsetof(struct rpc_start, dry_run), spdk_json_decode_bool, true},
};

static void
rpc_write_uuid_or_null(struct spdk_json_write_ctx *w, const char *name, bool set,
		       const struct spdk_uuid *u)
{
	if (set) {
		spdk_json_write_named_uuid(w, name, u);
	} else {
		spdk_json_write_named_null(w, name);
	}
}

/* dnv_api_dry_cb: what the start would decide, as one object (DESIGN 13). */
static void
rpc_start_dry_cb(void *cb_arg, const struct dnv_dry_result *r)
{
	struct rpc_ctx *ctx = cb_arg;
	struct spdk_json_write_ctx *w;
	int i;

	if (rpc_ctx_orphan_done(ctx)) {
		return;
	}
	w = spdk_jsonrpc_begin_result(ctx->request);
	spdk_json_write_object_begin(w);
	spdk_json_write_named_bool(w, "dry_run", true);
	rpc_write_fixed_str(w, "name", r->name, sizeof(r->name), false);
	spdk_json_write_named_bool(w, "force", r->force);
	spdk_json_write_named_uint64(w, "term", r->term);
	spdk_json_write_named_bool(w, "would_start", r->would_start);
	if (r->would_start) {
		spdk_json_write_named_null(w, "refusal");
	} else {
		spdk_json_write_named_object_begin(w, "refusal");
		spdk_json_write_named_int32(w, "errno", r->rc);
		rpc_write_str_or_null(w, "verdict", r->verdict);
		rpc_write_str_or_null(w, "bdev", r->bad_leg >= 0 && r->bad_leg < r->nlegs ?
				      r->legs[r->bad_leg].bdev : NULL);
		rpc_write_fixed_str(w, "message", r->message, sizeof(r->message), false);
		spdk_json_write_object_end(w);
	}
	rpc_write_uuid_or_null(w, "array_uuid", r->has_s, &r->array_uuid);
	if (r->has_s && r->s_leg >= 0 && r->s_leg < r->nlegs) {
		spdk_json_write_named_object_begin(w, "newest");
		rpc_write_fixed_str(w, "bdev", r->legs[r->s_leg].bdev,
				    sizeof(r->legs[r->s_leg].bdev), false);
		spdk_json_write_named_uint64(w, "term", r->s_term);
		spdk_json_write_named_uint64(w, "generation", r->s_generation);
		spdk_json_write_object_end(w);
	} else {
		spdk_json_write_named_null(w, "newest");
	}
	spdk_json_write_named_bool(w, "clean", r->clean);
	spdk_json_write_named_array_begin(w, "legs");
	for (i = 0; i < r->nlegs; i++) {
		const struct dnv_dry_leg *l = &r->legs[i];

		spdk_json_write_object_begin(w);
		rpc_write_fixed_str(w, "bdev", l->bdev, sizeof(l->bdev), false);
		rpc_write_str_or_null(w, "read", l->read);
		rpc_write_uuid_or_null(w, "leg_uuid", l->has_sb, &l->leg_uuid);
		spdk_json_write_named_uint64(w, "term", l->term);
		spdk_json_write_named_uint64(w, "generation", l->generation);
		if (l->slot >= 0) {
			spdk_json_write_named_int32(w, "slot", l->slot);
		} else {
			spdk_json_write_named_null(w, "slot");
		}
		rpc_write_str_or_null(w, "state", l->state);
		spdk_json_write_object_end(w);
	}
	spdk_json_write_array_end(w);
	spdk_json_write_named_array_begin(w, "left_out");
	for (i = 0; i < r->nleft_out; i++) {
		spdk_json_write_uuid(w, &r->left_out[i]);
	}
	spdk_json_write_array_end(w);
	spdk_json_write_object_end(w);
	spdk_jsonrpc_end_result(ctx->request, w);
	rpc_ctx_mark_answered(ctx);
	rpc_ctx_release(ctx);
}

static void
rpc_dnv_mirror_start(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	static const char *method = "dnv_mirror_start";
	struct rpc_start req = {};
	struct spdk_uuid uuid = {};
	struct dnv_start_req *sr;
	struct rpc_ctx *ctx;
	size_t i;

	if (spdk_json_decode_object(params, rpc_start_decoders, SPDK_COUNTOF(rpc_start_decoders),
				    &req)) {
		rpc_decode_failed(request, method);
		goto out;
	}
	/* DESIGN 7.2: the legs the agent fenced; a replace may hold 4 slots */
	if (!rpc_check_str(request, method, "name", req.name) ||
	    !rpc_check_str(request, method, "lease_group", req.lease_group) ||
	    !rpc_check_legs(request, method, &req.legs, 1, DNV_MIRROR_MAX_SLOTS)) {
		goto out;
	}
	/* DESIGN 7.2 step 2: the array the start expects. */
	if (req.uuid != NULL && spdk_uuid_parse(&uuid, req.uuid) != 0) {
		rpc_send_invalid(request, "%s: 'uuid' is not a UUID: %s", method, req.uuid);
		goto out;
	}

	/* DESIGN 13: a call refused before anything was opened wrote nothing;
	 * a dry run answers a result, never such an error. */
	ctx = rpc_ctx_new_prefixed(request, method, req.name,
				   req.dry_run ? "" : DNV_START_UNWRITTEN);
	if (ctx == NULL) {
		goto out;
	}
	sr = &ctx->req.start;
	snprintf(sr->name, sizeof(sr->name), "%s", req.name);
	for (i = 0; i < req.legs.count; i++) {
		snprintf(sr->legs[i], sizeof(sr->legs[i]), "%s", req.legs.items[i]);
	}
	sr->nlegs = (int)req.legs.count;
	sr->term = req.term;
	snprintf(sr->lease_group, sizeof(sr->lease_group), "%s", req.lease_group);
	sr->force = req.force;
	sr->lease_ms = req.lease_ms;
	sr->deadline_ms = req.deadline_ms;
	sr->rate_mib_s = req.rate_mib_s;
	if (req.uuid != NULL) {
		sr->has_uuid = true;
		spdk_uuid_copy(&sr->uuid, &uuid);
	}
	sr->min_term = req.min_term;
	sr->dry_run = req.dry_run;

	rpc_ctx_enter(ctx);
	if (req.dry_run) {
		/* DESIGN 7.2, 13: decide only; nothing is opened for write. */
		dnv_api_start_dry_run(sr, rpc_start_dry_cb, ctx);
	} else {
		/* DESIGN 7.4: the reply of a forced start says it may lose writes */
		ctx->want_warning = req.force;
		dnv_api_start(sr, rpc_then_status_cb, ctx);
	}
	rpc_ctx_leave(ctx);
out:
	free(req.name);
	rpc_str_list_free(&req.legs);
	free(req.lease_group);
	free(req.uuid);
}
SPDK_RPC_REGISTER("dnv_mirror_start", rpc_dnv_mirror_start, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* Calls that take only a name: stop (10), delete (11.3)               */
/* ------------------------------------------------------------------ */

struct rpc_name {
	char	*name;
};

static const struct spdk_json_object_decoder rpc_name_decoders[] = {
	{"name", offsetof(struct rpc_name, name), spdk_json_decode_string},
};

/* Decode {"name"} into a new context; NULL when the request was answered. */
static struct rpc_ctx *
rpc_name_only(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params,
	      const char *method)
{
	struct rpc_name req = {};
	struct rpc_ctx *ctx = NULL;

	if (spdk_json_decode_object(params, rpc_name_decoders, SPDK_COUNTOF(rpc_name_decoders),
				    &req)) {
		rpc_decode_failed(request, method);
	} else if (rpc_check_str(request, method, "name", req.name)) {
		ctx = rpc_ctx_new(request, method, req.name);
	}
	free(req.name);
	return ctx;
}

static void rpc_bitmap_pending_drop(const char *name);

static void
rpc_dnv_mirror_stop(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_ctx *ctx = rpc_name_only(request, params, "dnv_mirror_stop");

	if (ctx == NULL) {
		return;
	}
	rpc_ctx_enter(ctx);
	dnv_api_stop(ctx->name, rpc_bool_cb, ctx);
	rpc_ctx_leave(ctx);
}
SPDK_RPC_REGISTER("dnv_mirror_stop", rpc_dnv_mirror_stop, SPDK_RPC_RUNTIME)

static void
rpc_dnv_mirror_delete(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_ctx *ctx = rpc_name_only(request, params, "dnv_mirror_delete");

	if (ctx == NULL) {
		return;
	}
	/* A half-sent data bitmap of the mirror is of no use any more. */
	rpc_bitmap_pending_drop(ctx->name);
	rpc_ctx_enter(ctx);
	dnv_api_delete(ctx->name, rpc_bool_cb, ctx);
	rpc_ctx_leave(ctx);
}
SPDK_RPC_REGISTER("dnv_mirror_delete", rpc_dnv_mirror_delete, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_mirror_freeze (DESIGN 11.3)                                     */
/* ------------------------------------------------------------------ */

struct rpc_freeze {
	char			*name;
	char			*lease_group;
	struct rpc_opt_u64	term;
};

static const struct spdk_json_object_decoder rpc_freeze_decoders[] = {
	{"name", offsetof(struct rpc_freeze, name), spdk_json_decode_string, true},
	{"lease_group", offsetof(struct rpc_freeze, lease_group), spdk_json_decode_string, true},
	{"term", offsetof(struct rpc_freeze, term), rpc_decode_opt_u64, true},
};

static void
rpc_dnv_mirror_freeze(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	static const char *method = "dnv_mirror_freeze";
	struct rpc_freeze req = {};
	struct rpc_ctx *ctx;
	bool by_group;

	if (spdk_json_decode_object(params, rpc_freeze_decoders, SPDK_COUNTOF(rpc_freeze_decoders),
				    &req)) {
		rpc_decode_failed(request, method);
		goto out;
	}
	/* Either one mirror by name, or every mirror of (lease_group, term). */
	by_group = req.name == NULL;
	if (by_group ? (req.lease_group == NULL || !req.term.set) :
	    (req.lease_group != NULL || req.term.set)) {
		rpc_send_invalid(request, "%s: give either 'name', or 'lease_group' and 'term'",
				 method);
		goto out;
	}
	if (by_group) {
		if (!rpc_check_str(request, method, "lease_group", req.lease_group)) {
			goto out;
		}
	} else if (!rpc_check_str(request, method, "name", req.name)) {
		goto out;
	}

	ctx = rpc_ctx_new(request, method, req.name);
	if (ctx == NULL) {
		goto out;
	}
	rpc_ctx_enter(ctx);
	if (by_group) {
		snprintf(ctx->s1, sizeof(ctx->s1), "%s", req.lease_group);
		dnv_api_freeze(NULL, ctx->s1, req.term.val, true, rpc_bool_cb, ctx);
	} else {
		dnv_api_freeze(ctx->name, NULL, 0, false, rpc_bool_cb, ctx);
	}
	rpc_ctx_leave(ctx);
out:
	free(req.name);
	free(req.lease_group);
}
SPDK_RPC_REGISTER("dnv_mirror_freeze", rpc_dnv_mirror_freeze, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_mirror_get (DESIGN 13)                                          */
/* ------------------------------------------------------------------ */

static const struct spdk_json_object_decoder rpc_get_decoders[] = {
	{"name", offsetof(struct rpc_name, name), spdk_json_decode_string, true},
};

static void
rpc_get_cb(void *cb_arg, int rc, const struct dnv_mirror_status *st, int count)
{
	struct rpc_ctx *ctx = cb_arg;
	struct spdk_json_write_ctx *w;
	int i;

	if (rpc_ctx_orphan_done(ctx)) {
		return;
	}
	if (rc == 0 && ctx->name[0] != '\0' && (st == NULL || count < 1)) {
		rc = -ENODEV;
	}
	if (rc != 0) {
		if (rc == -ENODEV && ctx->name[0] != '\0') {
			rpc_ctx_send_error_fmt(ctx, rc, "no mirror named %s", ctx->name);
		} else {
			rpc_ctx_send_error(ctx, rc, NULL);
		}
		return;
	}
	w = spdk_jsonrpc_begin_result(ctx->request);
	spdk_json_write_array_begin(w);
	for (i = 0; st != NULL && i < count; i++) {
		rpc_write_status(w, &st[i], NULL);
	}
	spdk_json_write_array_end(w);
	spdk_jsonrpc_end_result(ctx->request, w);
	rpc_ctx_mark_answered(ctx);
	rpc_ctx_release(ctx);
}

static void
rpc_dnv_mirror_get(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	static const char *method = "dnv_mirror_get";
	struct rpc_name req = {};
	struct rpc_ctx *ctx;

	/* No params at all means every mirror. */
	if (params != NULL &&
	    spdk_json_decode_object(params, rpc_get_decoders, SPDK_COUNTOF(rpc_get_decoders),
				    &req)) {
		rpc_decode_failed(request, method);
		goto out;
	}
	if (req.name != NULL && !rpc_check_str(request, method, "name", req.name)) {
		goto out;
	}
	ctx = rpc_ctx_new(request, method, req.name);
	if (ctx == NULL) {
		goto out;
	}
	rpc_ctx_enter(ctx);
	dnv_api_get(ctx->name[0] != '\0' ? ctx->name : NULL, rpc_get_cb, ctx);
	rpc_ctx_leave(ctx);
out:
	free(req.name);
}
SPDK_RPC_REGISTER("dnv_mirror_get", rpc_dnv_mirror_get, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* Membership (DESIGN 9)                                               */
/* ------------------------------------------------------------------ */

struct rpc_add_leg {
	char	*name;
	char	*bdev;
	bool	wipe;
};

static const struct spdk_json_object_decoder rpc_add_leg_decoders[] = {
	{"name", offsetof(struct rpc_add_leg, name), spdk_json_decode_string},
	{"bdev", offsetof(struct rpc_add_leg, bdev), spdk_json_decode_string},
	{"wipe", offsetof(struct rpc_add_leg, wipe), spdk_json_decode_bool, true},
};

/* DESIGN 9.4 */
static void
rpc_dnv_mirror_add_leg(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	static const char *method = "dnv_mirror_add_leg";
	struct rpc_add_leg req = {};
	struct rpc_ctx *ctx;

	if (spdk_json_decode_object(params, rpc_add_leg_decoders,
				    SPDK_COUNTOF(rpc_add_leg_decoders), &req)) {
		rpc_decode_failed(request, method);
		goto out;
	}
	if (!rpc_check_str(request, method, "name", req.name) ||
	    !rpc_check_str(request, method, "bdev", req.bdev)) {
		goto out;
	}
	ctx = rpc_ctx_new(request, method, req.name);
	if (ctx == NULL) {
		goto out;
	}
	snprintf(ctx->s1, sizeof(ctx->s1), "%s", req.bdev);
	rpc_ctx_enter(ctx);
	dnv_api_add_leg(ctx->name, ctx->s1, req.wipe, rpc_bool_cb, ctx);
	rpc_ctx_leave(ctx);
out:
	free(req.name);
	free(req.bdev);
}
SPDK_RPC_REGISTER("dnv_mirror_add_leg", rpc_dnv_mirror_add_leg, SPDK_RPC_RUNTIME)

/* Calls with a name and one more string: readd_leg {bdev}, remove_leg {leg},
 * fail_leg {leg}. */
struct rpc_name_str {
	char	*name;
	char	*str;
};

static const struct spdk_json_object_decoder rpc_name_bdev_decoders[] = {
	{"name", offsetof(struct rpc_name_str, name), spdk_json_decode_string},
	{"bdev", offsetof(struct rpc_name_str, str), spdk_json_decode_string},
};

static const struct spdk_json_object_decoder rpc_name_leg_decoders[] = {
	{"name", offsetof(struct rpc_name_str, name), spdk_json_decode_string},
	{"leg", offsetof(struct rpc_name_str, str), spdk_json_decode_string},
};

/* Decode {name, <field>} into a new context (the string in ctx->s1); NULL
 * when the request was answered. */
static struct rpc_ctx *
rpc_name_and_str(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params,
		 const char *method, const struct spdk_json_object_decoder *decoders,
		 size_t ndecoders, const char *field)
{
	struct rpc_name_str req = {};
	struct rpc_ctx *ctx = NULL;

	if (spdk_json_decode_object(params, decoders, ndecoders, &req)) {
		rpc_decode_failed(request, method);
	} else if (rpc_check_str(request, method, "name", req.name) &&
		   rpc_check_str(request, method, field, req.str)) {
		ctx = rpc_ctx_new(request, method, req.name);
		if (ctx != NULL) {
			snprintf(ctx->s1, sizeof(ctx->s1), "%s", req.str);
		}
	}
	free(req.name);
	free(req.str);
	return ctx;
}

/* DESIGN 9.3 */
static void
rpc_dnv_mirror_readd_leg(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_ctx *ctx;

	ctx = rpc_name_and_str(request, params, "dnv_mirror_readd_leg", rpc_name_bdev_decoders,
			       SPDK_COUNTOF(rpc_name_bdev_decoders), "bdev");
	if (ctx == NULL) {
		return;
	}
	rpc_ctx_enter(ctx);
	dnv_api_readd_leg(ctx->name, ctx->s1, rpc_bool_cb, ctx);
	rpc_ctx_leave(ctx);
}
SPDK_RPC_REGISTER("dnv_mirror_readd_leg", rpc_dnv_mirror_readd_leg, SPDK_RPC_RUNTIME)

/* DESIGN 9.5 */
static void
rpc_dnv_mirror_remove_leg(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_ctx *ctx;

	ctx = rpc_name_and_str(request, params, "dnv_mirror_remove_leg", rpc_name_leg_decoders,
			       SPDK_COUNTOF(rpc_name_leg_decoders), "leg");
	if (ctx == NULL) {
		return;
	}
	rpc_ctx_enter(ctx);
	dnv_api_remove_leg(ctx->name, ctx->s1, rpc_bool_cb, ctx);
	rpc_ctx_leave(ctx);
}
SPDK_RPC_REGISTER("dnv_mirror_remove_leg", rpc_dnv_mirror_remove_leg, SPDK_RPC_RUNTIME)

/* DESIGN 9.1 */
static void
rpc_dnv_mirror_fail_leg(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_ctx *ctx;

	ctx = rpc_name_and_str(request, params, "dnv_mirror_fail_leg", rpc_name_leg_decoders,
			       SPDK_COUNTOF(rpc_name_leg_decoders), "leg");
	if (ctx == NULL) {
		return;
	}
	rpc_ctx_enter(ctx);
	dnv_api_fail_leg(ctx->name, ctx->s1, rpc_bool_cb, ctx);
	rpc_ctx_leave(ctx);
}
SPDK_RPC_REGISTER("dnv_mirror_fail_leg", rpc_dnv_mirror_fail_leg, SPDK_RPC_RUNTIME)

struct rpc_replace_leg {
	char		*name;
	char		*old;
	char		*new_bdev;
	uint32_t	deadline_s;
	bool		wipe;
};

static const struct spdk_json_object_decoder rpc_replace_leg_decoders[] = {
	{"name", offsetof(struct rpc_replace_leg, name), spdk_json_decode_string},
	{"old", offsetof(struct rpc_replace_leg, old), spdk_json_decode_string},
	{"new", offsetof(struct rpc_replace_leg, new_bdev), spdk_json_decode_string},
	{"deadline_s", offsetof(struct rpc_replace_leg, deadline_s), spdk_json_decode_uint32},
	{"wipe", offsetof(struct rpc_replace_leg, wipe), spdk_json_decode_bool, true},
};

/* DESIGN 9.6 */
static void
rpc_dnv_mirror_replace_leg(struct spdk_jsonrpc_request *request,
			   const struct spdk_json_val *params)
{
	static const char *method = "dnv_mirror_replace_leg";
	struct rpc_replace_leg req = {};
	struct rpc_ctx *ctx;

	if (spdk_json_decode_object(params, rpc_replace_leg_decoders,
				    SPDK_COUNTOF(rpc_replace_leg_decoders), &req)) {
		rpc_decode_failed(request, method);
		goto out;
	}
	if (!rpc_check_str(request, method, "name", req.name) ||
	    !rpc_check_str(request, method, "old", req.old) ||
	    !rpc_check_str(request, method, "new", req.new_bdev)) {
		goto out;
	}
	/* deadline_s 0: the replace has no deadline (DESIGN 9.6). */
	ctx = rpc_ctx_new(request, method, req.name);
	if (ctx == NULL) {
		goto out;
	}
	snprintf(ctx->s1, sizeof(ctx->s1), "%s", req.old);
	snprintf(ctx->s2, sizeof(ctx->s2), "%s", req.new_bdev);
	rpc_ctx_enter(ctx);
	dnv_api_replace_leg(ctx->name, ctx->s1, ctx->s2, req.deadline_s, req.wipe, rpc_bool_cb,
			    ctx);
	rpc_ctx_leave(ctx);
out:
	free(req.name);
	free(req.old);
	free(req.new_bdev);
}
SPDK_RPC_REGISTER("dnv_mirror_replace_leg", rpc_dnv_mirror_replace_leg, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_mirror_set_data_regions (DESIGN 8.2, 9.2)                       */
/* ------------------------------------------------------------------ */

/*
 * SPDK's JSON-RPC server reads a request into a fixed 256 KiB buffer
 * (SPDK_JSONRPC_RECV_BUF_SIZE, lib/jsonrpc/jsonrpc_internal.h) and drops the
 * connection when a request does not fit. A base64 bitmap of more than about
 * 1.5 million regions (DESIGN 3.4's 4 TiB / 1 MiB example has 4,194,304)
 * cannot be sent in one call. So, besides the one-shot form of DESIGN 13,
 * this call takes the bitmap in pieces: optional "offset" (byte offset of
 * this piece in the whole bitmap) and "more" (true while pieces follow).
 * Pieces are kept here, on the app thread, until the last one arrives; only
 * then is the whole bitmap handed to dnv_api_set_data_regions, exactly as a
 * one-shot call would. A call without "offset" and "more" is the one-shot
 * form. A new piece at offset 0 (or a one-shot call, or a delete) for the
 * same mirror drops an unfinished upload.
 */
struct rpc_bitmap_pending {
	char				name[DNV_MAX_NAME];
	uint64_t			token;
	uint64_t			region_count;
	uint8_t				*buf;
	size_t				len;		/* ceil(region_count / 8) */
	size_t				received;
	TAILQ_ENTRY(rpc_bitmap_pending)	link;
};

static TAILQ_HEAD(, rpc_bitmap_pending) g_bitmap_pending =
	TAILQ_HEAD_INITIALIZER(g_bitmap_pending);

static struct rpc_bitmap_pending *
rpc_bitmap_pending_find(const char *name)
{
	struct rpc_bitmap_pending *p;

	TAILQ_FOREACH(p, &g_bitmap_pending, link) {
		if (strcmp(p->name, name) == 0) {
			return p;
		}
	}
	return NULL;
}

static void
rpc_bitmap_pending_free(struct rpc_bitmap_pending *p)
{
	TAILQ_REMOVE(&g_bitmap_pending, p, link);
	free(p->buf);
	free(p);
}

static void
rpc_bitmap_pending_drop(const char *name)
{
	struct rpc_bitmap_pending *p = rpc_bitmap_pending_find(name);

	if (p != NULL) {
		SPDK_DEBUGLOG(dnv_mirror, "dropping unfinished data bitmap upload of %s\n", name);
		rpc_bitmap_pending_free(p);
	}
}

struct rpc_set_data_regions {
	char			*name;
	uint64_t		token;
	uint64_t		region_count;
	char			*bitmap;
	struct rpc_opt_u64	offset;
	bool			more;
};

static const struct spdk_json_object_decoder rpc_set_data_regions_decoders[] = {
	{"name", offsetof(struct rpc_set_data_regions, name), spdk_json_decode_string},
	{"token", offsetof(struct rpc_set_data_regions, token), spdk_json_decode_uint64},
	{
		"region_count", offsetof(struct rpc_set_data_regions, region_count),
		spdk_json_decode_uint64
	},
	{"bitmap", offsetof(struct rpc_set_data_regions, bitmap), spdk_json_decode_string},
	{"offset", offsetof(struct rpc_set_data_regions, offset), rpc_decode_opt_u64, true},
	{"more", offsetof(struct rpc_set_data_regions, more), spdk_json_decode_bool, true},
};

/*
 * Add one piece to the upload of req->name. Returns 1 when more pieces are
 * expected (the caller answers true), 0 when the bitmap is complete (*out and
 * *out_len are the whole bitmap, owned by the caller), or -1 when the request
 * was answered with an error (the upload is dropped).
 */
static int
rpc_bitmap_add_piece(struct spdk_jsonrpc_request *request, const char *method,
		     const struct rpc_set_data_regions *req, size_t need, const uint8_t *raw,
		     size_t raw_len, uint8_t **out, size_t *out_len)
{
	struct rpc_bitmap_pending *p = rpc_bitmap_pending_find(req->name);
	uint64_t offset = req->offset.set ? req->offset.val : 0;

	if (offset == 0) {
		/* A new upload replaces an unfinished one. */
		if (p != NULL) {
			rpc_bitmap_pending_free(p);
		}
		p = calloc(1, sizeof(*p));
		if (p == NULL || (p->buf = calloc(1, need)) == NULL) {
			free(p);
			spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
			return -1;
		}
		snprintf(p->name, sizeof(p->name), "%s", req->name);
		p->token = req->token;
		p->region_count = req->region_count;
		p->len = need;
		TAILQ_INSERT_TAIL(&g_bitmap_pending, p, link);
	} else if (p == NULL || p->token != req->token || p->region_count != req->region_count ||
		   offset != p->received) {
		if (p != NULL) {
			rpc_bitmap_pending_free(p);
		}
		rpc_send_invalid(request, "%s: bitmap piece at offset %" PRIu64 " does not "
				 "continue an upload with this token and region_count; start "
				 "again at offset 0", method, offset);
		return -1;
	}

	if (raw_len > p->len - p->received) {
		rpc_bitmap_pending_free(p);
		rpc_send_invalid(request, "%s: bitmap pieces exceed the %zu bytes of %" PRIu64
				 " regions", method, need, req->region_count);
		return -1;
	}
	memcpy(p->buf + p->received, raw, raw_len);
	p->received += raw_len;

	if (req->more) {
		return 1;
	}
	if (p->received != p->len) {
		size_t got = p->received;

		rpc_bitmap_pending_free(p);
		rpc_send_invalid(request, "%s: bitmap ended after %zu of %zu bytes", method, got,
				 need);
		return -1;
	}
	*out = p->buf;
	*out_len = p->len;
	p->buf = NULL;
	rpc_bitmap_pending_free(p);
	return 0;
}

static void
rpc_dnv_mirror_set_data_regions(struct spdk_jsonrpc_request *request,
				const struct spdk_json_val *params)
{
	static const char *method = "dnv_mirror_set_data_regions";
	struct rpc_set_data_regions req = {};
	struct rpc_ctx *ctx;
	uint8_t *raw = NULL, *bitmap = NULL;
	size_t enc_len, raw_len = 0, bitmap_len = 0, need;
	int rc;

	if (spdk_json_decode_object(params, rpc_set_data_regions_decoders,
				    SPDK_COUNTOF(rpc_set_data_regions_decoders), &req)) {
		rpc_decode_failed(request, method);
		goto out;
	}
	if (!rpc_check_str(request, method, "name", req.name)) {
		goto out;
	}
	if (req.region_count == 0 ||
	    req.region_count > (uint64_t)DNV_RPC_MAX_BITMAP_BYTES * 8) {
		rpc_send_invalid(request, "%s: 'region_count' must be 1 to %" PRIu64, method,
				 (uint64_t)DNV_RPC_MAX_BITMAP_BYTES * 8);
		goto out;
	}
	/* bit i = byte i / 8, bit i % 8 (LSB first) */
	need = (size_t)SPDK_CEIL_DIV(req.region_count, 8);

	enc_len = strlen(req.bitmap);
	raw = malloc(spdk_max(spdk_base64_get_decoded_len(enc_len), (size_t)1));
	if (raw == NULL) {
		spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
		goto out;
	}
	if (spdk_base64_decode(raw, &raw_len, req.bitmap) != 0) {
		rpc_send_invalid(request, "%s: 'bitmap' is not valid, non-empty base64", method);
		goto out;
	}

	if (!req.more && (!req.offset.set || req.offset.val == 0)) {
		/* The one-shot form (DESIGN 13). */
		rpc_bitmap_pending_drop(req.name);
		if (raw_len < need) {
			rpc_send_invalid(request, "%s: 'bitmap' has %zu bytes; %" PRIu64
					 " regions need %zu", method, raw_len, req.region_count,
					 need);
			goto out;
		}
		bitmap = raw;
		bitmap_len = raw_len;
		raw = NULL;
	} else {
		rc = rpc_bitmap_add_piece(request, method, &req, need, raw, raw_len, &bitmap,
					  &bitmap_len);
		if (rc < 0) {
			goto out;
		}
		if (rc > 0) {
			spdk_jsonrpc_send_bool_response(request, true);
			goto out;
		}
	}

	ctx = rpc_ctx_new(request, method, req.name);
	if (ctx == NULL) {
		free(bitmap);
		goto out;
	}
	/* The bitmap lives as long as the context, whatever the API does with it. */
	ctx->buf = bitmap;
	rpc_ctx_enter(ctx);
	dnv_api_set_data_regions(ctx->name, req.token, req.region_count, bitmap, bitmap_len,
				 rpc_bool_cb, ctx);
	rpc_ctx_leave(ctx);
out:
	free(raw);
	free(req.name);
	free(req.bitmap);
}
SPDK_RPC_REGISTER("dnv_mirror_set_data_regions", rpc_dnv_mirror_set_data_regions,
		  SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_mirror_scrub (DESIGN 12)                                        */
/* ------------------------------------------------------------------ */

struct rpc_scrub {
	char			*name;
	char			*action;
	struct rpc_opt_u64	rate_mib_s;
	struct rpc_u64_list	regions;
};

static const struct spdk_json_object_decoder rpc_scrub_decoders[] = {
	{"name", offsetof(struct rpc_scrub, name), spdk_json_decode_string},
	{"action", offsetof(struct rpc_scrub, action), spdk_json_decode_string},
	{"rate_mib_s", offsetof(struct rpc_scrub, rate_mib_s), rpc_decode_opt_u64, true},
	{"regions", offsetof(struct rpc_scrub, regions), rpc_decode_u64_list, true},
};

static void
rpc_dnv_mirror_scrub(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	static const char *method = "dnv_mirror_scrub";
	struct rpc_scrub req = {};
	enum dnv_scrub_action action;
	struct rpc_ctx *ctx;
	uint32_t nregions;

	if (spdk_json_decode_object(params, rpc_scrub_decoders, SPDK_COUNTOF(rpc_scrub_decoders),
				    &req)) {
		rpc_decode_failed(request, method);
		goto out;
	}
	if (!rpc_check_str(request, method, "name", req.name)) {
		goto out;
	}
	if (req.action != NULL && strcmp(req.action, "start") == 0) {
		action = DNV_SCRUB_START;
	} else if (req.action != NULL && strcmp(req.action, "stop") == 0) {
		action = DNV_SCRUB_STOP;
	} else if (req.action != NULL && strcmp(req.action, "repair") == 0) {
		action = DNV_SCRUB_REPAIR;
	} else {
		rpc_send_invalid(request, "%s: 'action' must be \"start\", \"stop\" or \"repair\"",
				 method);
		goto out;
	}
	/* DESIGN 12: repair takes a list of regions */
	if (action == DNV_SCRUB_REPAIR && req.regions.count == 0) {
		rpc_send_invalid(request, "%s: 'repair' needs a non-empty 'regions' list", method);
		goto out;
	}
	if (req.regions.count > UINT32_MAX) {
		rpc_send_invalid(request, "%s: too many regions", method);
		goto out;
	}
	nregions = (uint32_t)req.regions.count;

	ctx = rpc_ctx_new(request, method, req.name);
	if (ctx == NULL) {
		goto out;
	}
	/* The list lives as long as the context. */
	ctx->regions = req.regions.items;
	req.regions.items = NULL;
	rpc_ctx_enter(ctx);
	dnv_api_scrub(ctx->name, action, req.rate_mib_s.set, req.rate_mib_s.val, ctx->regions,
		      nregions, rpc_bool_cb, ctx);
	rpc_ctx_leave(ctx);
out:
	free(req.name);
	free(req.action);
	free(req.regions.items);
}
SPDK_RPC_REGISTER("dnv_mirror_scrub", rpc_dnv_mirror_scrub, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_mirror_set_options (DESIGN 13, R16)                             */
/* ------------------------------------------------------------------ */

struct rpc_set_options {
	char			*name;
	struct rpc_opt_u64	rate_mib_s;
	struct rpc_opt_u32	deadline_ms;
};

static const struct spdk_json_object_decoder rpc_set_options_decoders[] = {
	{"name", offsetof(struct rpc_set_options, name), spdk_json_decode_string},
	{"rate_mib_s", offsetof(struct rpc_set_options, rate_mib_s), rpc_decode_opt_u64, true},
	{"deadline_ms", offsetof(struct rpc_set_options, deadline_ms), rpc_decode_opt_u32, true},
};

static void
rpc_dnv_mirror_set_options(struct spdk_jsonrpc_request *request,
			   const struct spdk_json_val *params)
{
	static const char *method = "dnv_mirror_set_options";
	struct rpc_set_options req = {};
	struct rpc_ctx *ctx;

	if (spdk_json_decode_object(params, rpc_set_options_decoders,
				    SPDK_COUNTOF(rpc_set_options_decoders), &req)) {
		rpc_decode_failed(request, method);
		goto out;
	}
	if (!rpc_check_str(request, method, "name", req.name)) {
		goto out;
	}
	/* A zero deadline would expire every leg IO at once (DESIGN 5.7). */
	if (req.deadline_ms.set && req.deadline_ms.val == 0) {
		rpc_send_invalid(request, "%s: 'deadline_ms' must be at least 1", method);
		goto out;
	}
	ctx = rpc_ctx_new(request, method, req.name);
	if (ctx == NULL) {
		goto out;
	}
	rpc_ctx_enter(ctx);
	dnv_api_set_options(ctx->name, req.rate_mib_s.set, req.rate_mib_s.val, req.deadline_ms.set,
			    req.deadline_ms.val, rpc_bool_cb, ctx);
	rpc_ctx_leave(ctx);
out:
	free(req.name);
}
SPDK_RPC_REGISTER("dnv_mirror_set_options", rpc_dnv_mirror_set_options, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_mirror_read_superblock (DESIGN 13)                              */
/* ------------------------------------------------------------------ */

struct rpc_read_superblock {
	char	*bdev;
};

static const struct spdk_json_object_decoder rpc_read_superblock_decoders[] = {
	{"bdev", offsetof(struct rpc_read_superblock, bdev), spdk_json_decode_string},
};

/* dnv_api_sb_cb: both slots decoded (a slot whose read failed marked
 * unread), or the error of the reads. */
static void
rpc_read_superblock_cb(void *cb_arg, int rc, const char *msg, const void *buf8k,
		       uint8_t unread_mask)
{
	struct rpc_ctx *ctx = cb_arg;
	struct spdk_json_write_ctx *w;

	if (rpc_ctx_orphan_done(ctx)) {
		return;
	}
	if (rc != 0 || buf8k == NULL) {
		rpc_ctx_send_error(ctx, rc != 0 ? rc : -EIO, msg);
		return;
	}
	w = spdk_jsonrpc_begin_result(ctx->request);
	dnv_sb_write_answer(w, ctx->name, buf8k, unread_mask);
	spdk_jsonrpc_end_result(ctx->request, w);
	rpc_ctx_mark_answered(ctx);
	rpc_ctx_release(ctx);
}

/* Any bdev, a mirror's leg or not; the bdev is read, never claimed or
 * written. */
static void
rpc_dnv_mirror_read_superblock(struct spdk_jsonrpc_request *request,
			       const struct spdk_json_val *params)
{
	static const char *method = "dnv_mirror_read_superblock";
	struct rpc_read_superblock req = {};
	struct rpc_ctx *ctx;

	if (spdk_json_decode_object(params, rpc_read_superblock_decoders,
				    SPDK_COUNTOF(rpc_read_superblock_decoders), &req)) {
		rpc_decode_failed(request, method);
		goto out;
	}
	if (!rpc_check_str(request, method, "bdev", req.bdev)) {
		goto out;
	}
	/* The context's name is the bdev's. */
	ctx = rpc_ctx_new(request, method, req.bdev);
	if (ctx == NULL) {
		goto out;
	}
	rpc_ctx_enter(ctx);
	dnv_api_read_superblock(ctx->name, rpc_read_superblock_cb, ctx);
	rpc_ctx_leave(ctx);
out:
	free(req.bdev);
}
SPDK_RPC_REGISTER("dnv_mirror_read_superblock", rpc_dnv_mirror_read_superblock,
		  SPDK_RPC_RUNTIME)
