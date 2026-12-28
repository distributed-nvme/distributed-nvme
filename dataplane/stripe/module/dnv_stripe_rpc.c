/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_stripe JSON-RPC interface and status JSON (stripe/design/DESIGN.md
 * 10): six runtime calls, three for stripes and three for member views.
 *
 * Every call is registered with SPDK_RPC_REGISTER as a runtime call and
 * decodes its parameters with spdk_json_decode_object and the decoder
 * tables below. SPDK runs every handler on the app thread, and the module
 * calls back there, so nothing here needs a lock.
 *
 * Errors: a parameter that does not decode gets
 * SPDK_JSONRPC_ERROR_INVALID_PARAMS; an error from the module is answered
 * with its negative errno as the code (DESIGN 9) and its message, or
 * strerror when it gave none.
 *
 * The answers of the deletes come from the module's callbacks, which always
 * run before the bdev layer has finished its shutdown (destruct waits for
 * the running operation, DESIGN 8), so while SPDK's JSON-RPC server still
 * exists.
 */

#include "spdk/stdinc.h"
#include "spdk/rpc.h"
#include "spdk/jsonrpc.h"
#include "spdk/json.h"
#include "spdk/util.h"
#include "spdk/string.h"
#include "spdk/uuid.h"
#include "spdk/log.h"

#include "dnv_stripe_internal.h"

/* ------------------------------------------------------------------ */
/* Status JSON (DESIGN 10)                                             */
/* ------------------------------------------------------------------ */

static const char *
rpc_dnv_stripe_status_str(int status)
{
	switch (status) {
	case SPDK_BDEV_IO_STATUS_FAILED:
		return "failed";
	case SPDK_BDEV_IO_STATUS_NVME_ERROR:
		return "nvme_error";
	case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
		return "scsi_error";
	case SPDK_BDEV_IO_STATUS_NOMEM:
		return "nomem";
	case SPDK_BDEV_IO_STATUS_MISCOMPARE:
		return "miscompare";
	case SPDK_BDEV_IO_STATUS_FIRST_FUSED_FAILED:
		return "first_fused_failed";
	case SPDK_BDEV_IO_STATUS_ABORTED:
		return "aborted";
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		return "aio_error";
	default:
		return "unknown";
	}
}

static void
rpc_dnv_stripe_write_last_error(struct spdk_json_write_ctx *w, uint64_t packed)
{
	int status = dnv_stripe_err_status(packed);

	if (packed == 0) {
		spdk_json_write_named_null(w, "last_error");
		return;
	}
	spdk_json_write_named_object_begin(w, "last_error");
	spdk_json_write_named_string(w, "status", rpc_dnv_stripe_status_str(status));
	switch (status) {
	case SPDK_BDEV_IO_STATUS_NVME_ERROR:
		spdk_json_write_named_uint32(w, "nvme_sct", dnv_stripe_err_byte(packed, 1));
		spdk_json_write_named_uint32(w, "nvme_sc", dnv_stripe_err_byte(packed, 2));
		break;
	case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
		spdk_json_write_named_uint32(w, "scsi_sc", dnv_stripe_err_byte(packed, 1));
		spdk_json_write_named_uint32(w, "scsi_sk", dnv_stripe_err_byte(packed, 2));
		spdk_json_write_named_uint32(w, "scsi_asc", dnv_stripe_err_byte(packed, 3));
		spdk_json_write_named_uint32(w, "scsi_ascq", dnv_stripe_err_byte(packed, 4));
		break;
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		spdk_json_write_named_int32(w, "aio_result", (int32_t)dnv_stripe_err_high(packed));
		break;
	default:
		break;
	}
	spdk_json_write_object_end(w);
}

/* The fields of one slot; index and the Unmap and Write Zeroes counters
 * only for a stripe's member (a view's source takes reads only). */
static void
rpc_dnv_stripe_write_slot(struct spdk_json_write_ctx *w, const struct dnv_stripe *s,
			  const struct dnv_stripe_member *m)
{
	bool stripe = s->kind == DNV_STRIPE_KIND_STRIPE;

	if (stripe) {
		spdk_json_write_named_uint32(w, "index", m->index);
	}
	spdk_json_write_named_string(w, "bdev", m->name != NULL ? m->name : "");
	spdk_json_write_named_string(w, "state", dnv_stripe_mstate_str(dnv_stripe_mstate(m)));
	spdk_json_write_named_uint64(w, "size", m->num_blocks * s->block_size);
	spdk_json_write_named_uint64(w, "errors", dnv_stripe_stat_get(&m->errors));
	spdk_json_write_named_uint64(w, "refused", dnv_stripe_stat_get(&m->refused));
	if (stripe) {
		spdk_json_write_named_uint64(w, "unmaps", dnv_stripe_stat_get(&m->unmaps));
		spdk_json_write_named_uint64(w, "write_zeroes", dnv_stripe_stat_get(&m->write_zeroes));
	}
	rpc_dnv_stripe_write_last_error(w, dnv_stripe_stat_get(&m->last_error));
}

void
dnv_stripe_write_status_fields(struct spdk_json_write_ctx *w, const struct dnv_stripe *s)
{
	char op[DNV_STRIPE_MSG_LEN];
	uint32_t i;

	spdk_json_write_named_string(w, "name", s->name);
	spdk_json_write_named_uuid(w, "uuid", &s->bdev.uuid);
	spdk_json_write_named_string(w, "state", dnv_stripe_state_str(s));
	spdk_json_write_named_uint32(w, "block_size", s->block_size);
	spdk_json_write_named_uint64(w, "size", s->size_blocks * s->block_size);
	if (s->kind == DNV_STRIPE_KIND_VIEW) {
		spdk_json_write_named_uint32(w, "count", s->n);
		spdk_json_write_named_uint32(w, "index", s->index);
	}
	spdk_json_write_named_uint64(w, "unit", dnv_stripe_unit_blocks(s) * s->block_size);
	if (dnv_stripe_operation_str(s, op, sizeof(op))) {
		spdk_json_write_named_string(w, "operation", op);
	} else {
		spdk_json_write_named_null(w, "operation");
	}
	if (s->kind == DNV_STRIPE_KIND_VIEW) {
		spdk_json_write_named_object_begin(w, "source");
		rpc_dnv_stripe_write_slot(w, s, &s->members[0]);
		spdk_json_write_object_end(w);
		return;
	}
	spdk_json_write_named_array_begin(w, "members");
	for (i = 0; i < s->nslots; i++) {
		spdk_json_write_object_begin(w);
		rpc_dnv_stripe_write_slot(w, s, &s->members[i]);
		spdk_json_write_object_end(w);
	}
	spdk_json_write_array_end(w);
}

static void
rpc_dnv_stripe_send_status(struct spdk_jsonrpc_request *request, const struct dnv_stripe *s)
{
	struct spdk_json_write_ctx *w = spdk_jsonrpc_begin_result(request);

	spdk_json_write_object_begin(w);
	dnv_stripe_write_status_fields(w, s);
	spdk_json_write_object_end(w);
	spdk_jsonrpc_end_result(request, w);
}

static void
rpc_dnv_stripe_send_error(struct spdk_jsonrpc_request *request, int rc, const char *msg)
{
	if (rc >= 0) {
		rc = -EIO;
	}
	spdk_jsonrpc_send_error_response(request, rc,
					 msg != NULL && msg[0] != '\0' ? msg : spdk_strerror(-rc));
}

/* Parse an optional UUID text into *uuid; false if it is not a UUID. */
static bool
rpc_dnv_stripe_parse_uuid(const char *text, bool *has, struct spdk_uuid *uuid)
{
	*has = false;
	if (text == NULL) {
		return true;
	}
	if (spdk_uuid_parse(uuid, text) != 0) {
		return false;
	}
	*has = true;
	return true;
}

/* ------------------------------------------------------------------ */
/* Decoders                                                            */
/* ------------------------------------------------------------------ */

/* Member names of a create: any number decodes, so that more than the
 * module takes is answered -E2BIG by the module (DESIGN 2.1). */
struct rpc_dnv_stripe_names {
	size_t	count;
	size_t	cap;
	char	**items;
};

static int
rpc_dnv_stripe_decode_names(const struct spdk_json_val *val, void *out)
{
	struct rpc_dnv_stripe_names *l = out;
	size_t max;

	if (val->type != SPDK_JSON_VAL_ARRAY_BEGIN) {
		return -1;
	}
	/* val->len counts every value inside the array: a bound on the
	 * number of elements. */
	max = val->len;
	if (max == 0) {
		l->count = 0;
		return 0;
	}
	l->items = calloc(max, sizeof(char *));
	if (l->items == NULL) {
		return -1;
	}
	l->cap = max;
	return spdk_json_decode_array(val, spdk_json_decode_string, l->items, max, &l->count,
				      sizeof(char *));
}

static void
rpc_dnv_stripe_names_free(struct rpc_dnv_stripe_names *l)
{
	size_t i;

	/* Entries decoded before a failure are freed too. */
	for (i = 0; i < l->cap; i++) {
		free(l->items[i]);
	}
	free(l->items);
	l->items = NULL;
	l->count = 0;
	l->cap = 0;
}

struct rpc_dnv_stripe_name {
	char	*name;
};

static const struct spdk_json_object_decoder rpc_dnv_stripe_name_decoders[] = {
	{"name", offsetof(struct rpc_dnv_stripe_name, name), spdk_json_decode_string},
};

static const struct spdk_json_object_decoder rpc_dnv_stripe_opt_name_decoders[] = {
	{"name", offsetof(struct rpc_dnv_stripe_name, name), spdk_json_decode_string, true},
};

/* ------------------------------------------------------------------ */
/* dnv_stripe_create                                                   */
/* ------------------------------------------------------------------ */

struct rpc_dnv_stripe_create {
	char				*name;
	struct rpc_dnv_stripe_names	members;
	uint64_t			unit;
	char				*uuid;
};

static const struct spdk_json_object_decoder rpc_dnv_stripe_create_decoders[] = {
	{"name", offsetof(struct rpc_dnv_stripe_create, name), spdk_json_decode_string},
	{"members", offsetof(struct rpc_dnv_stripe_create, members), rpc_dnv_stripe_decode_names},
	{"unit", offsetof(struct rpc_dnv_stripe_create, unit), spdk_json_decode_uint64, true},
	{"uuid", offsetof(struct rpc_dnv_stripe_create, uuid), spdk_json_decode_string, true},
};

static void
rpc_dnv_stripe_create(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnv_stripe_create req = { .unit = DNV_STRIPE_DEFAULT_UNIT };
	struct dnv_stripe_create_args args = {};
	struct dnv_stripe *s = NULL;
	char msg[DNV_STRIPE_MSG_LEN] = "";
	int rc;

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_dnv_stripe_create_decoders,
				    SPDK_COUNTOF(rpc_dnv_stripe_create_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name (string), members (array of bdev names), "
						 "an optional unit (bytes) and an optional uuid");
		goto out;
	}
	if (!rpc_dnv_stripe_parse_uuid(req.uuid, &args.has_uuid, &args.uuid)) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "uuid is not a UUID");
		goto out;
	}
	args.name = req.name;
	args.members = (const char *const *)req.members.items;
	args.nmembers = req.members.count > UINT32_MAX ? UINT32_MAX : (uint32_t)req.members.count;
	args.unit = req.unit;
	rc = dnv_stripe_create(&args, &s, msg, sizeof(msg));
	if (rc != 0) {
		rpc_dnv_stripe_send_error(request, rc, msg);
		goto out;
	}
	rpc_dnv_stripe_send_status(request, s);
out:
	free(req.name);
	free(req.uuid);
	rpc_dnv_stripe_names_free(&req.members);
}
SPDK_RPC_REGISTER("dnv_stripe_create", rpc_dnv_stripe_create, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_stripe_view_create                                              */
/* ------------------------------------------------------------------ */

struct rpc_dnv_stripe_view_create {
	char		*name;
	char		*source;
	uint32_t	count;
	uint32_t	index;
	uint64_t	unit;
	char		*uuid;
};

/* The uuid decodes as optional so that a missing one is the module's
 * -EINVAL with its reason (DESIGN 9). */
static const struct spdk_json_object_decoder rpc_dnv_stripe_view_create_decoders[] = {
	{"name", offsetof(struct rpc_dnv_stripe_view_create, name), spdk_json_decode_string},
	{"source", offsetof(struct rpc_dnv_stripe_view_create, source), spdk_json_decode_string},
	{"count", offsetof(struct rpc_dnv_stripe_view_create, count), spdk_json_decode_uint32},
	{"index", offsetof(struct rpc_dnv_stripe_view_create, index), spdk_json_decode_uint32},
	{"unit", offsetof(struct rpc_dnv_stripe_view_create, unit), spdk_json_decode_uint64, true},
	{"uuid", offsetof(struct rpc_dnv_stripe_view_create, uuid), spdk_json_decode_string, true},
};

static void
rpc_dnv_stripe_view_create(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnv_stripe_view_create req = { .unit = DNV_STRIPE_DEFAULT_UNIT };
	struct dnv_stripe_view_create_args args = {};
	struct dnv_stripe *s = NULL;
	char msg[DNV_STRIPE_MSG_LEN] = "";
	int rc;

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_dnv_stripe_view_create_decoders,
				    SPDK_COUNTOF(rpc_dnv_stripe_view_create_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name and source (strings), count and index "
						 "(numbers), an optional unit (bytes) and a uuid");
		goto out;
	}
	if (!rpc_dnv_stripe_parse_uuid(req.uuid, &args.has_uuid, &args.uuid)) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "uuid is not a UUID");
		goto out;
	}
	args.name = req.name;
	args.source = req.source;
	args.count = req.count;
	args.index = req.index;
	args.unit = req.unit;
	rc = dnv_stripe_view_create(&args, &s, msg, sizeof(msg));
	if (rc != 0) {
		rpc_dnv_stripe_send_error(request, rc, msg);
		goto out;
	}
	rpc_dnv_stripe_send_status(request, s);
out:
	free(req.name);
	free(req.source);
	free(req.uuid);
}
SPDK_RPC_REGISTER("dnv_stripe_view_create", rpc_dnv_stripe_view_create, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_stripe_delete, dnv_stripe_view_delete                           */
/* ------------------------------------------------------------------ */

static void
rpc_dnv_stripe_delete_done(void *cb_arg, int rc, const char *msg)
{
	struct spdk_jsonrpc_request *request = cb_arg;

	if (rc != 0) {
		rpc_dnv_stripe_send_error(request, rc, msg);
		return;
	}
	spdk_jsonrpc_send_bool_response(request, true);
}

static void
rpc_dnv_stripe_delete_kind(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params,
			   enum dnv_stripe_kind kind)
{
	struct rpc_dnv_stripe_name req = {};

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_dnv_stripe_name_decoders,
				    SPDK_COUNTOF(rpc_dnv_stripe_name_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name (string)");
	} else {
		dnv_stripe_delete(req.name, kind, rpc_dnv_stripe_delete_done, request);
	}
	free(req.name);
}

static void
rpc_dnv_stripe_delete(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	rpc_dnv_stripe_delete_kind(request, params, DNV_STRIPE_KIND_STRIPE);
}
SPDK_RPC_REGISTER("dnv_stripe_delete", rpc_dnv_stripe_delete, SPDK_RPC_RUNTIME)

static void
rpc_dnv_stripe_view_delete(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	rpc_dnv_stripe_delete_kind(request, params, DNV_STRIPE_KIND_VIEW);
}
SPDK_RPC_REGISTER("dnv_stripe_view_delete", rpc_dnv_stripe_view_delete, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_stripe_get, dnv_stripe_view_get                                 */
/* ------------------------------------------------------------------ */

static void
rpc_dnv_stripe_get_kind(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params,
			enum dnv_stripe_kind kind)
{
	struct rpc_dnv_stripe_name req = {};
	struct spdk_json_write_ctx *w;
	struct dnv_stripe *s = NULL;
	char msg[DNV_STRIPE_MSG_LEN];

	if (params != NULL &&
	    spdk_json_decode_object(params, rpc_dnv_stripe_opt_name_decoders,
				    SPDK_COUNTOF(rpc_dnv_stripe_opt_name_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected an optional name (string)");
		goto out;
	}
	if (req.name != NULL) {
		s = dnv_stripe_find(req.name, kind);
		if (s == NULL) {
			snprintf(msg, sizeof(msg), "no %s named %s", dnv_stripe_kind_str(kind), req.name);
			spdk_jsonrpc_send_error_response(request, -ENODEV, msg);
			goto out;
		}
	}
	w = spdk_jsonrpc_begin_result(request);
	spdk_json_write_array_begin(w);
	if (s != NULL) {
		spdk_json_write_object_begin(w);
		dnv_stripe_write_status_fields(w, s);
		spdk_json_write_object_end(w);
	} else {
		for (s = dnv_stripe_first(kind); s != NULL; s = dnv_stripe_next(s)) {
			spdk_json_write_object_begin(w);
			dnv_stripe_write_status_fields(w, s);
			spdk_json_write_object_end(w);
		}
	}
	spdk_json_write_array_end(w);
	spdk_jsonrpc_end_result(request, w);
out:
	free(req.name);
}

static void
rpc_dnv_stripe_get(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	rpc_dnv_stripe_get_kind(request, params, DNV_STRIPE_KIND_STRIPE);
}
SPDK_RPC_REGISTER("dnv_stripe_get", rpc_dnv_stripe_get, SPDK_RPC_RUNTIME)

static void
rpc_dnv_stripe_view_get(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	rpc_dnv_stripe_get_kind(request, params, DNV_STRIPE_KIND_VIEW);
}
SPDK_RPC_REGISTER("dnv_stripe_view_get", rpc_dnv_stripe_view_get, SPDK_RPC_RUNTIME)
