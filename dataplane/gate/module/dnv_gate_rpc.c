/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_gate JSON-RPC interface, the status JSON and dnv_gate_rpc_shutdown()
 * (gate/design/DESIGN.md 5.5, 8).
 *
 * Every call is registered with SPDK_RPC_REGISTER as a runtime call and
 * decodes its parameters with spdk_json_decode_object. SPDK runs every
 * handler on the app thread, and the module calls back there, so nothing
 * here needs a lock.
 *
 * Errors: a parameter that does not decode gets
 * SPDK_JSONRPC_ERROR_INVALID_PARAMS; an error from the module is answered
 * with its negative errno as the code (DESIGN 8) and its message, or
 * strerror when it gave none.
 *
 * A call the module answers later (all but create) keeps a context on a
 * list until it is answered. dnv_gate_rpc_shutdown() answers every one
 * still waiting with -ESHUTDOWN while SPDK's JSON-RPC server exists, as
 * the mirror does; the module's later callback then only frees the
 * context.
 */

#include "spdk/stdinc.h"
#include "spdk/rpc.h"
#include "spdk/jsonrpc.h"
#include "spdk/json.h"
#include "spdk/env.h"
#include "spdk/util.h"
#include "spdk/string.h"
#include "spdk/uuid.h"
#include "spdk/log.h"

#include "dnv_gate_internal.h"
#include "dnv_gate.h"

/* ------------------------------------------------------------------ */
/* Status JSON (DESIGN 8)                                              */
/* ------------------------------------------------------------------ */

static const char *
rpc_gate_io_type_str(uint8_t type)
{
	switch (type) {
	case SPDK_BDEV_IO_TYPE_READ:
		return "read";
	case SPDK_BDEV_IO_TYPE_WRITE:
		return "write";
	case SPDK_BDEV_IO_TYPE_UNMAP:
		return "unmap";
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		return "write_zeroes";
	default:
		return "other";
	}
}

static void
rpc_gate_write_error(struct spdk_json_write_ctx *w, const char *key, const struct dnv_gate_error *e)
{
	if (!e->valid) {
		spdk_json_write_named_null(w, key);
		return;
	}
	spdk_json_write_named_object_begin(w, key);
	spdk_json_write_named_uint32(w, "nvme_sct", e->sct);
	spdk_json_write_named_uint32(w, "nvme_sc", e->sc);
	spdk_json_write_named_string(w, "io_type", rpc_gate_io_type_str(e->io_type));
	spdk_json_write_named_uint64(w, "offset_blocks", e->offset_blocks);
	spdk_json_write_named_uint64(w, "num_blocks", e->num_blocks);
	spdk_json_write_named_uint64(w, "count", e->count);
	spdk_json_write_object_end(w);
}

static void
rpc_gate_write_base(struct spdk_json_write_ctx *w, const char *key, const char *name,
		    const struct spdk_uuid *uuid, bool read_only, bool removed)
{
	spdk_json_write_named_object_begin(w, key);
	spdk_json_write_named_string(w, "name", name);
	spdk_json_write_named_uuid(w, "uuid", uuid);
	spdk_json_write_named_bool(w, "read_only", read_only);
	spdk_json_write_named_bool(w, "removed", removed);
	spdk_json_write_object_end(w);
}

void
dnv_gate_write_status_fields(struct spdk_json_write_ctx *w, const struct dnv_gate *g,
			     int64_t in_flight)
{
	const struct dnv_gate_hold *h = &g->hold;
	const struct dnv_gate_counters *c = &g->cnt;
	uint64_t now = spdk_get_ticks();
	uint64_t hz = spdk_get_ticks_hz();

	spdk_json_write_named_string(w, "name", g->name);
	spdk_json_write_named_uuid(w, "uuid", &g->bdev.uuid);
	spdk_json_write_named_uint32(w, "block_size", g->block_size);
	spdk_json_write_named_uint64(w, "num_blocks", g->num_blocks);
	spdk_json_write_named_string(w, "state", dnv_gate_state_str(g));
	spdk_json_write_named_bool(w, "attaching", g->attaching);

	spdk_json_write_named_object_begin(w, "mode");
	spdk_json_write_named_string(w, "mode", dnv_gate_mode_str(g->mode));
	spdk_json_write_named_string(w, "by", g->mode_by_deadline ? "hold_deadline" : "rpc");
	if (g->mode != DNV_GATE_MODE_PASS) {
		spdk_json_write_named_uint32(w, "nvme_sct", (uint32_t)DNV_GATE_SCT(g->mode_st));
		spdk_json_write_named_uint32(w, "nvme_sc", (uint32_t)DNV_GATE_SC(g->mode_st));
	}
	spdk_json_write_object_end(w);

	if (g->base != NULL) {
		rpc_gate_write_base(w, "base", g->base->name, &g->base->uuid, g->base->read_only,
				    g->base->removed);
	} else {
		spdk_json_write_named_null(w, "base");
	}
	if (g->old != NULL) {
		rpc_gate_write_base(w, "old_base", g->old->name, &g->old->uuid, g->old->read_only,
				    g->old->removed);
	}
	if (g->base == NULL && g->last_name != NULL) {
		/* A suspended gate's closed base, reopened by a resume. */
		rpc_gate_write_base(w, "closed_base", g->last_name, &g->last_uuid, g->last_read_only,
				    false);
	}
	spdk_json_write_named_uint32(w, "queued", dnv_gate_queued(g));
	if (in_flight >= 0) {
		spdk_json_write_named_uint64(w, "in_flight", (uint64_t)in_flight);
	} else {
		spdk_json_write_named_null(w, "in_flight");
	}
	spdk_json_write_named_uint32(w, "queue_limit", g->queue_limit);

	if (h->active) {
		spdk_json_write_named_object_begin(w, "hold");
		spdk_json_write_named_string(w, "reason", dnv_gate_reason_str(h->reason));
		spdk_json_write_named_uint64(w, "since_ms", (now - h->since) * 1000 / hz);
		spdk_json_write_named_uint64(w, "deadline_in_ms",
					     h->fired || now >= h->deadline ? 0 : (h->deadline - now) * 1000 / hz);
		spdk_json_write_named_string(w, "action",
					     h->action == DNV_GATE_ACTION_RESUME ? "resume" : "fail");
		if (h->action == DNV_GATE_ACTION_FAIL) {
			spdk_json_write_named_uint32(w, "nvme_sct", (uint32_t)DNV_GATE_SCT(h->fail_st));
			spdk_json_write_named_uint32(w, "nvme_sc", (uint32_t)DNV_GATE_SC(h->fail_st));
		}
		rpc_gate_write_error(w, "error", &h->error);
		spdk_json_write_object_end(w);
	} else {
		spdk_json_write_named_null(w, "hold");
	}

	spdk_json_write_named_object_begin(w, "hold_on_error");
	spdk_json_write_named_bool(w, "enabled", g->hold_on_error);
	spdk_json_write_named_uint32(w, "deadline_ms", g->hold_deadline_ms);
	spdk_json_write_named_uint32(w, "sc", g->hold_sc);
	spdk_json_write_object_end(w);
	spdk_json_write_named_bool(w, "hold_on_no_space", g->hold_on_no_space);

	if (g->lease != NULL) {
		spdk_json_write_named_object_begin(w, "lease");
		spdk_json_write_named_string(w, "group", g->lease_group != NULL ? g->lease_group : "");
		spdk_json_write_named_uint64(w, "term", g->lease_term);
		/* Lost only: not serving (2) is a held lease (dnv_gate_internal.h). */
		spdk_json_write_named_bool(w, "lost", dnv_gate_flag_lost(*g->lease));
		spdk_json_write_object_end(w);
	} else {
		spdk_json_write_named_null(w, "lease");
	}

	spdk_json_write_named_object_begin(w, "counters");
	spdk_json_write_named_uint64(w, "suspends", dnv_gate_cnt_get(&c->suspends));
	spdk_json_write_named_uint64(w, "holds", dnv_gate_cnt_get(&c->holds));
	spdk_json_write_named_uint64(w, "holds_no_space", dnv_gate_cnt_get(&c->holds_no_space));
	spdk_json_write_named_uint64(w, "replayed", dnv_gate_cnt_get(&c->replayed));
	spdk_json_write_named_uint64(w, "failed_deadline", dnv_gate_cnt_get(&c->failed_deadline));
	spdk_json_write_named_uint64(w, "failed_age", dnv_gate_cnt_get(&c->failed_age));
	spdk_json_write_named_uint64(w, "failed_reset", dnv_gate_cnt_get(&c->failed_reset));
	spdk_json_write_named_uint64(w, "failed_lease", dnv_gate_cnt_get(&c->failed_lease));
	spdk_json_write_named_uint64(w, "failed_release", dnv_gate_cnt_get(&c->failed_release));
	spdk_json_write_named_uint64(w, "overflowed", dnv_gate_cnt_get(&c->overflowed));
	spdk_json_write_object_end(w);
}

/* ------------------------------------------------------------------ */
/* Request contexts                                                    */
/* ------------------------------------------------------------------ */

enum rpc_gate_kind {
	RPC_GATE_BOOL,		/* true */
	RPC_GATE_SUSPEND,	/* {"queued","drain_ms"} */
	RPC_GATE_RESUME,	/* {"replayed"} */
	RPC_GATE_LEASE,		/* {"lost"} */
	RPC_GATE_GET,		/* a list of status objects */
};

struct rpc_gate_ctx {
	struct spdk_jsonrpc_request	*request;
	const char			*method;
	enum rpc_gate_kind		kind;
	/* Answered by dnv_gate_rpc_shutdown() before the module called back:
	 * the callback only frees the context. */
	bool				orphan;
	bool				waiting;
	TAILQ_ENTRY(rpc_gate_ctx)	link;
	/* get: the gates by name and their in-flight counts. */
	char				**names;
	int64_t				*counts;
	size_t				n;
	size_t				pos;
};

static TAILQ_HEAD(, rpc_gate_ctx) g_rpc_waiting = TAILQ_HEAD_INITIALIZER(g_rpc_waiting);
static bool g_rpc_shutdown;

static void
rpc_gate_send_error(struct spdk_jsonrpc_request *request, int rc, const char *msg)
{
	if (rc >= 0) {
		rc = -EIO;
	}
	spdk_jsonrpc_send_error_response(request, rc,
					 msg != NULL && msg[0] != '\0' ? msg : spdk_strerror(-rc));
}

static bool
rpc_gate_refuse_at_shutdown(struct spdk_jsonrpc_request *request)
{
	if (g_rpc_shutdown) {
		spdk_jsonrpc_send_error_response(request, -ESHUTDOWN, "the application is shutting down");
		return true;
	}
	return false;
}

static struct rpc_gate_ctx *
rpc_gate_ctx_new(struct spdk_jsonrpc_request *request, const char *method, enum rpc_gate_kind kind)
{
	struct rpc_gate_ctx *ctx;

	if (rpc_gate_refuse_at_shutdown(request)) {
		return NULL;
	}
	ctx = calloc(1, sizeof(*ctx));
	if (ctx == NULL) {
		spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
		return NULL;
	}
	ctx->request = request;
	ctx->method = method;
	ctx->kind = kind;
	ctx->waiting = true;
	TAILQ_INSERT_TAIL(&g_rpc_waiting, ctx, link);
	return ctx;
}

static void
rpc_gate_ctx_free(struct rpc_gate_ctx *ctx)
{
	size_t i;

	if (ctx->waiting) {
		TAILQ_REMOVE(&g_rpc_waiting, ctx, link);
	}
	for (i = 0; i < ctx->n; i++) {
		free(ctx->names[i]);
	}
	free(ctx->names);
	free(ctx->counts);
	free(ctx);
}

/* The module's callback of every asynchronous call. */
static void
rpc_gate_done(void *cb_arg, int rc, const char *msg, const struct dnv_gate_answer *ans)
{
	struct rpc_gate_ctx *ctx = cb_arg;
	struct spdk_json_write_ctx *w;

	if (ctx->orphan) {
		rpc_gate_ctx_free(ctx);
		return;
	}
	if (rc != 0) {
		rpc_gate_send_error(ctx->request, rc, msg);
		rpc_gate_ctx_free(ctx);
		return;
	}
	switch (ctx->kind) {
	case RPC_GATE_SUSPEND:
		w = spdk_jsonrpc_begin_result(ctx->request);
		spdk_json_write_object_begin(w);
		spdk_json_write_named_uint64(w, "queued", ans->queued);
		spdk_json_write_named_uint64(w, "drain_ms", ans->drain_ms);
		spdk_json_write_object_end(w);
		spdk_jsonrpc_end_result(ctx->request, w);
		break;
	case RPC_GATE_RESUME:
		w = spdk_jsonrpc_begin_result(ctx->request);
		spdk_json_write_object_begin(w);
		spdk_json_write_named_uint64(w, "replayed", ans->replayed);
		spdk_json_write_object_end(w);
		spdk_jsonrpc_end_result(ctx->request, w);
		break;
	case RPC_GATE_LEASE:
		w = spdk_jsonrpc_begin_result(ctx->request);
		spdk_json_write_object_begin(w);
		spdk_json_write_named_bool(w, "lost", ans->lost);
		spdk_json_write_object_end(w);
		spdk_jsonrpc_end_result(ctx->request, w);
		break;
	default:
		spdk_jsonrpc_send_bool_response(ctx->request, true);
		break;
	}
	rpc_gate_ctx_free(ctx);
}

/*
 * Public (dnv_gate.h), app thread: answer every request that still waits
 * for the module with -ESHUTDOWN, refuse later ones, then release every
 * gate (DESIGN 5.5).
 */
void
dnv_gate_rpc_shutdown(void)
{
	struct rpc_gate_ctx *ctx;

	g_rpc_shutdown = true;
	while ((ctx = TAILQ_FIRST(&g_rpc_waiting)) != NULL) {
		TAILQ_REMOVE(&g_rpc_waiting, ctx, link);
		ctx->waiting = false;
		ctx->orphan = true;
		SPDK_NOTICELOG("%s: answered at application shutdown\n", ctx->method);
		spdk_jsonrpc_send_error_response(ctx->request, -ESHUTDOWN,
						 "the application is shutting down");
	}
	dnv_gate_shutdown_all();
}

/* ------------------------------------------------------------------ */
/* Decoders                                                            */
/* ------------------------------------------------------------------ */

#define RPC_GATE_UNSET	UINT32_MAX

/* A bool that may be absent: -1 absent, 0, 1. */
static int
rpc_gate_decode_tri(const struct spdk_json_val *val, void *out)
{
	bool b;

	if (spdk_json_decode_bool(val, &b) != 0) {
		return -1;
	}
	*(int *)out = b ? 1 : 0;
	return 0;
}

struct rpc_gate_name {
	char	*name;
};

static const struct spdk_json_object_decoder rpc_gate_name_decoders[] = {
	{"name", offsetof(struct rpc_gate_name, name), spdk_json_decode_string},
};

static const struct spdk_json_object_decoder rpc_gate_opt_name_decoders[] = {
	{"name", offsetof(struct rpc_gate_name, name), spdk_json_decode_string, true},
};

/* ------------------------------------------------------------------ */
/* dnv_gate_create                                                     */
/* ------------------------------------------------------------------ */

struct rpc_gate_create {
	char		*name;
	char		*uuid;
	uint64_t	num_blocks;
	uint32_t	block_size;
	char		*base;
	int		hold_on_error;
	int		hold_on_no_space;
	uint32_t	hold_deadline_ms;
	uint32_t	hold_sc;
	uint32_t	queue_limit;
	char		*lease_group;
	uint64_t	lease_term;
	bool		has_term;
};

static int
rpc_gate_decode_create_term(const struct spdk_json_val *val, void *out)
{
	struct rpc_gate_create *req = SPDK_CONTAINEROF(out, struct rpc_gate_create, lease_term);

	if (spdk_json_decode_uint64(val, out) != 0) {
		return -1;
	}
	req->has_term = true;
	return 0;
}

static const struct spdk_json_object_decoder rpc_gate_create_decoders[] = {
	{"name", offsetof(struct rpc_gate_create, name), spdk_json_decode_string},
	{"uuid", offsetof(struct rpc_gate_create, uuid), spdk_json_decode_string, true},
	{"num_blocks", offsetof(struct rpc_gate_create, num_blocks), spdk_json_decode_uint64},
	{"block_size", offsetof(struct rpc_gate_create, block_size), spdk_json_decode_uint32, true},
	{"base", offsetof(struct rpc_gate_create, base), spdk_json_decode_string, true},
	{"hold_on_error", offsetof(struct rpc_gate_create, hold_on_error), rpc_gate_decode_tri, true},
	{"hold_on_no_space", offsetof(struct rpc_gate_create, hold_on_no_space), rpc_gate_decode_tri, true},
	{"hold_deadline_ms", offsetof(struct rpc_gate_create, hold_deadline_ms), spdk_json_decode_uint32, true},
	{"hold_sc", offsetof(struct rpc_gate_create, hold_sc), spdk_json_decode_uint32, true},
	{"queue_limit", offsetof(struct rpc_gate_create, queue_limit), spdk_json_decode_uint32, true},
	{"lease_group", offsetof(struct rpc_gate_create, lease_group), spdk_json_decode_string, true},
	{"lease_term", offsetof(struct rpc_gate_create, lease_term), rpc_gate_decode_create_term, true},
};

static void
rpc_dnv_gate_create(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_gate_create req = {
		.hold_on_error = -1,
		.hold_on_no_space = -1,
		.hold_deadline_ms = RPC_GATE_UNSET,
		.hold_sc = RPC_GATE_UNSET,
		.queue_limit = RPC_GATE_UNSET,
	};
	struct dnv_gate_create_args a = {};
	struct spdk_json_write_ctx *w;
	struct dnv_gate *g = NULL;
	char msg[DNV_GATE_MSG_LEN] = "";
	int rc;

	if (rpc_gate_refuse_at_shutdown(request)) {
		return;
	}
	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_gate_create_decoders,
				    SPDK_COUNTOF(rpc_gate_create_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name (string), num_blocks and optional uuid, "
						 "block_size, base, hold_on_error, hold_on_no_space, "
						 "hold_deadline_ms, hold_sc, queue_limit, lease_group, "
						 "lease_term");
		goto out;
	}
	/* A lease is a group and a term, as dnv_gate_set_lease takes it (DESIGN 8). */
	if ((req.lease_group != NULL) != req.has_term) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "lease_group and lease_term go together");
		goto out;
	}
	if (req.uuid != NULL) {
		if (spdk_uuid_parse(&a.uuid, req.uuid) != 0) {
			spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
							 "uuid is not a UUID");
			goto out;
		}
		a.has_uuid = true;
	}
	/* An explicit 0 is refused by the module, as the RPC table says. */
	if (req.hold_deadline_ms == 0 || req.queue_limit == 0) {
		spdk_jsonrpc_send_error_response(request, -EINVAL,
						 "hold_deadline_ms and queue_limit must not be 0");
		goto out;
	}
	a.name = req.name;
	a.num_blocks = req.num_blocks;
	a.block_size = req.block_size;
	a.base = req.base;
	a.has_hold_on_error = req.hold_on_error >= 0;
	a.hold_on_error = req.hold_on_error > 0;
	a.has_hold_on_no_space = req.hold_on_no_space >= 0;
	a.hold_on_no_space = req.hold_on_no_space > 0;
	a.hold_deadline_ms = req.hold_deadline_ms != RPC_GATE_UNSET ? req.hold_deadline_ms : 0;
	a.has_hold_sc = req.hold_sc != RPC_GATE_UNSET;
	a.hold_sc = req.hold_sc;
	a.queue_limit = req.queue_limit != RPC_GATE_UNSET ? req.queue_limit : 0;
	a.lease_group = req.lease_group;
	a.lease_term = req.lease_term;
	rc = dnv_gate_create(&a, &g, msg, sizeof(msg));
	if (rc != 0) {
		rpc_gate_send_error(request, rc, msg);
		goto out;
	}
	w = spdk_jsonrpc_begin_result(request);
	spdk_json_write_string(w, g->name);
	spdk_jsonrpc_end_result(request, w);
out:
	free(req.name);
	free(req.uuid);
	free(req.base);
	free(req.lease_group);
}
SPDK_RPC_REGISTER("dnv_gate_create", rpc_dnv_gate_create, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_gate_delete                                                     */
/* ------------------------------------------------------------------ */

static void
rpc_dnv_gate_delete(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_gate_name req = {};
	struct rpc_gate_ctx *ctx;

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_gate_name_decoders,
				    SPDK_COUNTOF(rpc_gate_name_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name (string)");
		goto out;
	}
	ctx = rpc_gate_ctx_new(request, "dnv_gate_delete", RPC_GATE_BOOL);
	if (ctx != NULL) {
		dnv_gate_delete(req.name, rpc_gate_done, ctx);
	}
out:
	free(req.name);
}
SPDK_RPC_REGISTER("dnv_gate_delete", rpc_dnv_gate_delete, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_gate_attach                                                     */
/* ------------------------------------------------------------------ */

struct rpc_gate_attach {
	char	*name;
	char	*base;
	bool	read_only;
};

static const struct spdk_json_object_decoder rpc_gate_attach_decoders[] = {
	{"name", offsetof(struct rpc_gate_attach, name), spdk_json_decode_string},
	{"base", offsetof(struct rpc_gate_attach, base), spdk_json_decode_string},
	{"read_only", offsetof(struct rpc_gate_attach, read_only), spdk_json_decode_bool, true},
};

static void
rpc_dnv_gate_attach(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_gate_attach req = {};
	struct rpc_gate_ctx *ctx;

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_gate_attach_decoders,
				    SPDK_COUNTOF(rpc_gate_attach_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name and base (strings), optional read_only");
		goto out;
	}
	ctx = rpc_gate_ctx_new(request, "dnv_gate_attach", RPC_GATE_BOOL);
	if (ctx != NULL) {
		dnv_gate_attach(req.name, req.base, req.read_only, rpc_gate_done, ctx);
	}
out:
	free(req.name);
	free(req.base);
}
SPDK_RPC_REGISTER("dnv_gate_attach", rpc_dnv_gate_attach, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_gate_suspend                                                    */
/* ------------------------------------------------------------------ */

struct rpc_gate_suspend {
	char		*name;
	uint32_t	deadline_ms;
	char		*action;
	uint32_t	nvme_sct;
	uint32_t	nvme_sc;
};

static const struct spdk_json_object_decoder rpc_gate_suspend_decoders[] = {
	{"name", offsetof(struct rpc_gate_suspend, name), spdk_json_decode_string},
	{"deadline_ms", offsetof(struct rpc_gate_suspend, deadline_ms), spdk_json_decode_uint32, true},
	{"action", offsetof(struct rpc_gate_suspend, action), spdk_json_decode_string, true},
	{"nvme_sct", offsetof(struct rpc_gate_suspend, nvme_sct), spdk_json_decode_uint32, true},
	{"nvme_sc", offsetof(struct rpc_gate_suspend, nvme_sc), spdk_json_decode_uint32, true},
};

static void
rpc_dnv_gate_suspend(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_gate_suspend req = {
		.nvme_sct = RPC_GATE_UNSET,
		.nvme_sc = RPC_GATE_UNSET,
	};
	enum dnv_gate_action action = DNV_GATE_ACTION_RESUME;
	struct rpc_gate_ctx *ctx;
	bool has_action = false;

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_gate_suspend_decoders,
				    SPDK_COUNTOF(rpc_gate_suspend_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name, deadline_ms, action (resume or fail) "
						 "and for fail nvme_sct and nvme_sc");
		goto out;
	}
	if (req.action != NULL) {
		if (strcmp(req.action, "resume") == 0) {
			has_action = true;
		} else if (strcmp(req.action, "fail") == 0) {
			has_action = true;
			action = DNV_GATE_ACTION_FAIL;
		} else {
			spdk_jsonrpc_send_error_response(request, -EINVAL,
							 "action must be resume or fail");
			goto out;
		}
	}
	ctx = rpc_gate_ctx_new(request, "dnv_gate_suspend", RPC_GATE_SUSPEND);
	if (ctx != NULL) {
		/* A missing deadline or action is refused by the module: a
		 * suspend has both (DESIGN 1.5). */
		dnv_gate_suspend(req.name, req.deadline_ms, has_action, action,
				 req.nvme_sct != RPC_GATE_UNSET && req.nvme_sc != RPC_GATE_UNSET,
				 req.nvme_sct, req.nvme_sc, rpc_gate_done, ctx);
	}
out:
	free(req.name);
	free(req.action);
}
SPDK_RPC_REGISTER("dnv_gate_suspend", rpc_dnv_gate_suspend, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_gate_resume                                                     */
/* ------------------------------------------------------------------ */

struct rpc_gate_resume {
	char	*name;
	char	*base;
	int	read_only;
};

static const struct spdk_json_object_decoder rpc_gate_resume_decoders[] = {
	{"name", offsetof(struct rpc_gate_resume, name), spdk_json_decode_string},
	{"base", offsetof(struct rpc_gate_resume, base), spdk_json_decode_string, true},
	{"read_only", offsetof(struct rpc_gate_resume, read_only), rpc_gate_decode_tri, true},
};

static void
rpc_dnv_gate_resume(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_gate_resume req = { .read_only = -1 };
	struct rpc_gate_ctx *ctx;

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_gate_resume_decoders,
				    SPDK_COUNTOF(rpc_gate_resume_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name, optional base and read_only");
		goto out;
	}
	ctx = rpc_gate_ctx_new(request, "dnv_gate_resume", RPC_GATE_RESUME);
	if (ctx != NULL) {
		dnv_gate_resume(req.name, req.base, req.read_only, rpc_gate_done, ctx);
	}
out:
	free(req.name);
	free(req.base);
}
SPDK_RPC_REGISTER("dnv_gate_resume", rpc_dnv_gate_resume, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_gate_set_mode                                                   */
/* ------------------------------------------------------------------ */

struct rpc_gate_set_mode {
	char		*name;
	char		*mode;
	uint32_t	nvme_sct;
	uint32_t	nvme_sc;
};

static const struct spdk_json_object_decoder rpc_gate_set_mode_decoders[] = {
	{"name", offsetof(struct rpc_gate_set_mode, name), spdk_json_decode_string},
	{"mode", offsetof(struct rpc_gate_set_mode, mode), spdk_json_decode_string},
	{"nvme_sct", offsetof(struct rpc_gate_set_mode, nvme_sct), spdk_json_decode_uint32, true},
	{"nvme_sc", offsetof(struct rpc_gate_set_mode, nvme_sc), spdk_json_decode_uint32, true},
};

static void
rpc_dnv_gate_set_mode(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_gate_set_mode req = {
		.nvme_sct = RPC_GATE_UNSET,
		.nvme_sc = RPC_GATE_UNSET,
	};
	enum dnv_gate_mode mode;
	struct rpc_gate_ctx *ctx;

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_gate_set_mode_decoders,
				    SPDK_COUNTOF(rpc_gate_set_mode_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name, mode, optional nvme_sct and nvme_sc");
		goto out;
	}
	if (strcmp(req.mode, "pass") == 0) {
		mode = DNV_GATE_MODE_PASS;
	} else if (strcmp(req.mode, "fail_all") == 0) {
		mode = DNV_GATE_MODE_FAIL_ALL;
	} else if (strcmp(req.mode, "fail_writes") == 0) {
		mode = DNV_GATE_MODE_FAIL_WRITES;
	} else {
		spdk_jsonrpc_send_error_response(request, -EINVAL,
						 "mode must be pass, fail_all or fail_writes");
		goto out;
	}
	if ((req.nvme_sct == RPC_GATE_UNSET) != (req.nvme_sc == RPC_GATE_UNSET)) {
		spdk_jsonrpc_send_error_response(request, -EINVAL,
						 "give both nvme_sct and nvme_sc, or neither");
		goto out;
	}
	ctx = rpc_gate_ctx_new(request, "dnv_gate_set_mode", RPC_GATE_BOOL);
	if (ctx != NULL) {
		dnv_gate_set_mode(req.name, mode, req.nvme_sct != RPC_GATE_UNSET, req.nvme_sct,
				  req.nvme_sc, rpc_gate_done, ctx);
	}
out:
	free(req.name);
	free(req.mode);
}
SPDK_RPC_REGISTER("dnv_gate_set_mode", rpc_dnv_gate_set_mode, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_gate_set_lease                                                  */
/* ------------------------------------------------------------------ */

struct rpc_gate_set_lease {
	char		*name;
	char		*lease_group;
	uint64_t	lease_term;
	bool		has_term;
	bool		clear;
};

static int
rpc_gate_decode_term(const struct spdk_json_val *val, void *out)
{
	struct rpc_gate_set_lease *req = SPDK_CONTAINEROF(out, struct rpc_gate_set_lease, lease_term);

	if (spdk_json_decode_uint64(val, out) != 0) {
		return -1;
	}
	req->has_term = true;
	return 0;
}

static const struct spdk_json_object_decoder rpc_gate_set_lease_decoders[] = {
	{"name", offsetof(struct rpc_gate_set_lease, name), spdk_json_decode_string},
	{"lease_group", offsetof(struct rpc_gate_set_lease, lease_group), spdk_json_decode_string, true},
	{"lease_term", offsetof(struct rpc_gate_set_lease, lease_term), rpc_gate_decode_term, true},
	{"clear", offsetof(struct rpc_gate_set_lease, clear), spdk_json_decode_bool, true},
};

static void
rpc_dnv_gate_set_lease(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_gate_set_lease req = {};
	struct rpc_gate_ctx *ctx;

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_gate_set_lease_decoders,
				    SPDK_COUNTOF(rpc_gate_set_lease_decoders), &req) != 0 ||
	    (req.clear ? (req.lease_group != NULL || req.has_term) :
	     (req.lease_group == NULL || !req.has_term))) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name with lease_group and lease_term, or "
						 "name with clear true");
		goto out;
	}
	ctx = rpc_gate_ctx_new(request, "dnv_gate_set_lease", RPC_GATE_LEASE);
	if (ctx != NULL) {
		dnv_gate_set_lease(req.name, req.lease_group, req.lease_term, req.clear, rpc_gate_done,
				   ctx);
	}
out:
	free(req.name);
	free(req.lease_group);
}
SPDK_RPC_REGISTER("dnv_gate_set_lease", rpc_dnv_gate_set_lease, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_gate_set_options                                                */
/* ------------------------------------------------------------------ */

struct rpc_gate_set_options {
	char		*name;
	int		hold_on_error;
	int		hold_on_no_space;
	uint32_t	hold_deadline_ms;
	uint32_t	hold_sc;
	uint32_t	queue_limit;
};

static const struct spdk_json_object_decoder rpc_gate_set_options_decoders[] = {
	{"name", offsetof(struct rpc_gate_set_options, name), spdk_json_decode_string},
	{"hold_on_error", offsetof(struct rpc_gate_set_options, hold_on_error), rpc_gate_decode_tri, true},
	{"hold_on_no_space", offsetof(struct rpc_gate_set_options, hold_on_no_space), rpc_gate_decode_tri, true},
	{"hold_deadline_ms", offsetof(struct rpc_gate_set_options, hold_deadline_ms), spdk_json_decode_uint32, true},
	{"hold_sc", offsetof(struct rpc_gate_set_options, hold_sc), spdk_json_decode_uint32, true},
	{"queue_limit", offsetof(struct rpc_gate_set_options, queue_limit), spdk_json_decode_uint32, true},
};

static void
rpc_dnv_gate_set_options(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_gate_set_options req = {
		.hold_on_error = -1,
		.hold_on_no_space = -1,
		.hold_deadline_ms = RPC_GATE_UNSET,
		.hold_sc = RPC_GATE_UNSET,
		.queue_limit = RPC_GATE_UNSET,
	};
	struct dnv_gate_opts o = {};
	struct rpc_gate_ctx *ctx;

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_gate_set_options_decoders,
				    SPDK_COUNTOF(rpc_gate_set_options_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name, optional hold_on_error, "
						 "hold_on_no_space, hold_deadline_ms, hold_sc and "
						 "queue_limit");
		goto out;
	}
	o.has_hold_on_error = req.hold_on_error >= 0;
	o.hold_on_error = req.hold_on_error > 0;
	o.has_hold_on_no_space = req.hold_on_no_space >= 0;
	o.hold_on_no_space = req.hold_on_no_space > 0;
	o.has_hold_deadline_ms = req.hold_deadline_ms != RPC_GATE_UNSET;
	o.hold_deadline_ms = req.hold_deadline_ms;
	o.has_hold_sc = req.hold_sc != RPC_GATE_UNSET;
	o.hold_sc = req.hold_sc;
	o.has_queue_limit = req.queue_limit != RPC_GATE_UNSET;
	o.queue_limit = req.queue_limit;
	ctx = rpc_gate_ctx_new(request, "dnv_gate_set_options", RPC_GATE_BOOL);
	if (ctx != NULL) {
		dnv_gate_set_options(req.name, &o, rpc_gate_done, ctx);
	}
out:
	free(req.name);
}
SPDK_RPC_REGISTER("dnv_gate_set_options", rpc_dnv_gate_set_options, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_gate_get                                                        */
/* ------------------------------------------------------------------ */

static void rpc_gate_get_next(struct rpc_gate_ctx *ctx);

/* Every in-flight count is in: write the list, gates gone meanwhile left
 * out. */
static void
rpc_gate_get_answer(struct rpc_gate_ctx *ctx)
{
	struct spdk_json_write_ctx *w;
	struct dnv_gate *g;
	size_t i;

	w = spdk_jsonrpc_begin_result(ctx->request);
	spdk_json_write_array_begin(w);
	for (i = 0; i < ctx->n; i++) {
		g = dnv_gate_find(ctx->names[i]);
		if (g == NULL) {
			continue;
		}
		spdk_json_write_object_begin(w);
		dnv_gate_write_status_fields(w, g, ctx->counts[i]);
		spdk_json_write_object_end(w);
	}
	spdk_json_write_array_end(w);
	spdk_jsonrpc_end_result(ctx->request, w);
	rpc_gate_ctx_free(ctx);
}

static void
rpc_gate_get_counted(void *cb_arg, struct dnv_gate *g, uint64_t in_flight)
{
	struct rpc_gate_ctx *ctx = cb_arg;

	ctx->counts[ctx->pos] = (int64_t)in_flight;
	ctx->pos++;
	rpc_gate_get_next(ctx);
}

/* The in-flight count of each gate in turn, by a walk (DESIGN 8); null for
 * a gate the walk cannot count (no memory, or the delete's last step). */
static void
rpc_gate_get_next(struct rpc_gate_ctx *ctx)
{
	struct dnv_gate *g;

	if (ctx->orphan) {
		rpc_gate_ctx_free(ctx);
		return;
	}
	while (ctx->pos < ctx->n) {
		g = dnv_gate_find(ctx->names[ctx->pos]);
		if (g != NULL && dnv_gate_count_in_flight(g, rpc_gate_get_counted, ctx) == 0) {
			return;
		}
		ctx->counts[ctx->pos] = -1;
		ctx->pos++;
	}
	rpc_gate_get_answer(ctx);
}

static void
rpc_dnv_gate_get(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_gate_name req = {};
	struct rpc_gate_ctx *ctx;
	struct dnv_gate *g = NULL;
	char msg[DNV_GATE_MSG_LEN];
	size_t n = 0;

	if (params != NULL &&
	    spdk_json_decode_object(params, rpc_gate_opt_name_decoders,
				    SPDK_COUNTOF(rpc_gate_opt_name_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected an optional name (string)");
		goto out;
	}
	if (req.name != NULL) {
		g = dnv_gate_find(req.name);
		if (g == NULL) {
			snprintf(msg, sizeof(msg), "no gate named %s", req.name);
			spdk_jsonrpc_send_error_response(request, -ENODEV, msg);
			goto out;
		}
		n = 1;
	} else {
		for (g = dnv_gate_first(); g != NULL; g = dnv_gate_next(g)) {
			n++;
		}
	}
	ctx = rpc_gate_ctx_new(request, "dnv_gate_get", RPC_GATE_GET);
	if (ctx == NULL) {
		goto out;
	}
	ctx->names = calloc(n + 1, sizeof(char *));
	ctx->counts = calloc(n + 1, sizeof(int64_t));
	if (ctx->names == NULL || ctx->counts == NULL) {
		spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
		rpc_gate_ctx_free(ctx);
		goto out;
	}
	if (req.name != NULL) {
		ctx->names[ctx->n] = strdup(req.name);
		ctx->n += ctx->names[ctx->n] != NULL ? 1 : 0;
	} else {
		for (g = dnv_gate_first(); g != NULL; g = dnv_gate_next(g)) {
			ctx->names[ctx->n] = strdup(g->name);
			ctx->n += ctx->names[ctx->n] != NULL ? 1 : 0;
		}
	}
	rpc_gate_get_next(ctx);
out:
	free(req.name);
}
SPDK_RPC_REGISTER("dnv_gate_get", rpc_dnv_gate_get, SPDK_RPC_RUNTIME)
