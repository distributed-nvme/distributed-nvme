/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_concat JSON-RPC interface and status JSON (concat/design/DESIGN.md 9).
 *
 * Every call is registered with SPDK_RPC_REGISTER as a runtime call and
 * decodes its parameters with spdk_json_decode_object and the decoder
 * tables below. SPDK runs every handler on the app thread, and the module
 * calls back there, so nothing here needs a lock.
 *
 * Errors: a parameter that does not decode gets
 * SPDK_JSONRPC_ERROR_INVALID_PARAMS; an error from the module is answered
 * with its negative errno as the code (DESIGN 8) and its message, or
 * strerror when it gave none.
 *
 * The answers of dnv_concat_append and dnv_concat_delete come from the
 * module's callbacks, which always run before the bdev layer has finished
 * its shutdown (destruct waits for the running operation, DESIGN 7), so
 * while SPDK's JSON-RPC server still exists.
 */

#include "spdk/stdinc.h"
#include "spdk/rpc.h"
#include "spdk/jsonrpc.h"
#include "spdk/json.h"
#include "spdk/util.h"
#include "spdk/string.h"
#include "spdk/uuid.h"
#include "spdk/log.h"

#include "dnv_concat_internal.h"

/* ------------------------------------------------------------------ */
/* Status JSON (DESIGN 9)                                              */
/* ------------------------------------------------------------------ */

static const char *
rpc_dnv_concat_status_str(int status)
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
rpc_dnv_concat_write_last_error(struct spdk_json_write_ctx *w, uint64_t packed)
{
	int status = dnv_concat_err_status(packed);

	if (packed == 0) {
		spdk_json_write_named_null(w, "last_error");
		return;
	}
	spdk_json_write_named_object_begin(w, "last_error");
	spdk_json_write_named_string(w, "status", rpc_dnv_concat_status_str(status));
	switch (status) {
	case SPDK_BDEV_IO_STATUS_NVME_ERROR:
		spdk_json_write_named_uint32(w, "nvme_sct", dnv_concat_err_byte(packed, 1));
		spdk_json_write_named_uint32(w, "nvme_sc", dnv_concat_err_byte(packed, 2));
		break;
	case SPDK_BDEV_IO_STATUS_SCSI_ERROR:
		spdk_json_write_named_uint32(w, "scsi_sc", dnv_concat_err_byte(packed, 1));
		spdk_json_write_named_uint32(w, "scsi_sk", dnv_concat_err_byte(packed, 2));
		spdk_json_write_named_uint32(w, "scsi_asc", dnv_concat_err_byte(packed, 3));
		spdk_json_write_named_uint32(w, "scsi_ascq", dnv_concat_err_byte(packed, 4));
		break;
	case SPDK_BDEV_IO_STATUS_AIO_ERROR:
		spdk_json_write_named_int32(w, "aio_result", (int32_t)dnv_concat_err_high(packed));
		break;
	default:
		break;
	}
	spdk_json_write_object_end(w);
}

void
dnv_concat_write_status_fields(struct spdk_json_write_ctx *w, const struct dnv_concat *c)
{
	const struct dnv_concat_member *m;
	char op[DNV_CONCAT_MSG_LEN];
	uint32_t n = dnv_concat_count(c);
	uint32_t s;

	spdk_json_write_named_string(w, "name", c->name);
	spdk_json_write_named_uuid(w, "uuid", &c->bdev.uuid);
	spdk_json_write_named_string(w, "state", dnv_concat_state_str(c));
	spdk_json_write_named_uint32(w, "block_size", c->block_size);
	spdk_json_write_named_uint64(w, "size", c->size_blocks * c->block_size);
	spdk_json_write_named_uint64(w, "alignment", c->align_blocks * c->block_size);
	if (dnv_concat_operation_str(c, op, sizeof(op))) {
		spdk_json_write_named_string(w, "operation", op);
	} else {
		spdk_json_write_named_null(w, "operation");
	}
	spdk_json_write_named_array_begin(w, "members");
	for (s = 0; s < n; s++) {
		m = &c->members[s];
		spdk_json_write_object_begin(w);
		spdk_json_write_named_uint32(w, "index", s);
		spdk_json_write_named_string(w, "bdev", m->name != NULL ? m->name : "");
		spdk_json_write_named_string(w, "state", dnv_concat_mstate_str(dnv_concat_mstate(m)));
		spdk_json_write_named_uint64(w, "offset", m->offset_blocks * c->block_size);
		spdk_json_write_named_uint64(w, "size", m->num_blocks * c->block_size);
		spdk_json_write_named_uint64(w, "errors", dnv_concat_stat_get(&m->errors));
		spdk_json_write_named_uint64(w, "refused", dnv_concat_stat_get(&m->refused));
		spdk_json_write_named_uint64(w, "unmaps", dnv_concat_stat_get(&m->unmaps));
		spdk_json_write_named_uint64(w, "write_zeroes", dnv_concat_stat_get(&m->write_zeroes));
		rpc_dnv_concat_write_last_error(w, dnv_concat_stat_get(&m->last_error));
		spdk_json_write_object_end(w);
	}
	spdk_json_write_array_end(w);
}

static void
rpc_dnv_concat_send_status(struct spdk_jsonrpc_request *request, const struct dnv_concat *c)
{
	struct spdk_json_write_ctx *w = spdk_jsonrpc_begin_result(request);

	spdk_json_write_object_begin(w);
	dnv_concat_write_status_fields(w, c);
	spdk_json_write_object_end(w);
	spdk_jsonrpc_end_result(request, w);
}

static void
rpc_dnv_concat_send_error(struct spdk_jsonrpc_request *request, int rc, const char *msg)
{
	if (rc >= 0) {
		rc = -EIO;
	}
	spdk_jsonrpc_send_error_response(request, rc,
					 msg != NULL && msg[0] != '\0' ? msg : spdk_strerror(-rc));
}

/* ------------------------------------------------------------------ */
/* Decoders                                                            */
/* ------------------------------------------------------------------ */

/* Member names of a create: any number decodes, so that more than the
 * module takes is answered -E2BIG by the module (DESIGN 8). */
struct rpc_dnv_concat_names {
	size_t	count;
	size_t	cap;
	char	**items;
};

static int
rpc_dnv_concat_decode_names(const struct spdk_json_val *val, void *out)
{
	struct rpc_dnv_concat_names *l = out;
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
rpc_dnv_concat_names_free(struct rpc_dnv_concat_names *l)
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

/* ------------------------------------------------------------------ */
/* dnv_concat_create                                                   */
/* ------------------------------------------------------------------ */

struct rpc_dnv_concat_create {
	char				*name;
	struct rpc_dnv_concat_names	members;
	uint64_t			alignment;
	char				*uuid;
};

static const struct spdk_json_object_decoder rpc_dnv_concat_create_decoders[] = {
	{"name", offsetof(struct rpc_dnv_concat_create, name), spdk_json_decode_string},
	{"members", offsetof(struct rpc_dnv_concat_create, members), rpc_dnv_concat_decode_names},
	{"alignment", offsetof(struct rpc_dnv_concat_create, alignment), spdk_json_decode_uint64},
	{"uuid", offsetof(struct rpc_dnv_concat_create, uuid), spdk_json_decode_string, true},
};

static void
rpc_dnv_concat_create(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnv_concat_create req = {};
	struct dnv_concat_create_args args = {};
	struct dnv_concat *c = NULL;
	char msg[DNV_CONCAT_MSG_LEN] = "";
	int rc;

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_dnv_concat_create_decoders,
				    SPDK_COUNTOF(rpc_dnv_concat_create_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name (string), members (array of bdev names), "
						 "alignment (bytes) and an optional uuid");
		goto out;
	}
	if (req.uuid != NULL) {
		if (spdk_uuid_parse(&args.uuid, req.uuid) != 0) {
			spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
							 "uuid is not a UUID");
			goto out;
		}
		args.has_uuid = true;
	}
	args.name = req.name;
	args.members = (const char *const *)req.members.items;
	args.nmembers = req.members.count > UINT32_MAX ? UINT32_MAX : (uint32_t)req.members.count;
	args.alignment = req.alignment;
	rc = dnv_concat_create(&args, &c, msg, sizeof(msg));
	if (rc != 0) {
		rpc_dnv_concat_send_error(request, rc, msg);
		goto out;
	}
	rpc_dnv_concat_send_status(request, c);
out:
	free(req.name);
	free(req.uuid);
	rpc_dnv_concat_names_free(&req.members);
}
SPDK_RPC_REGISTER("dnv_concat_create", rpc_dnv_concat_create, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_concat_append                                                   */
/* ------------------------------------------------------------------ */

struct rpc_dnv_concat_append {
	char	*name;
	char	*member;
};

static const struct spdk_json_object_decoder rpc_dnv_concat_append_decoders[] = {
	{"name", offsetof(struct rpc_dnv_concat_append, name), spdk_json_decode_string},
	{"member", offsetof(struct rpc_dnv_concat_append, member), spdk_json_decode_string},
};

static void
rpc_dnv_concat_append_done(void *cb_arg, struct dnv_concat *c, int rc, const char *msg)
{
	struct spdk_jsonrpc_request *request = cb_arg;

	if (rc != 0 || c == NULL) {
		rpc_dnv_concat_send_error(request, rc, msg);
		return;
	}
	rpc_dnv_concat_send_status(request, c);
}

static void
rpc_dnv_concat_append(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnv_concat_append req = {};

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_dnv_concat_append_decoders,
				    SPDK_COUNTOF(rpc_dnv_concat_append_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name and member (strings)");
	} else {
		dnv_concat_append(req.name, req.member, rpc_dnv_concat_append_done, request);
	}
	free(req.name);
	free(req.member);
}
SPDK_RPC_REGISTER("dnv_concat_append", rpc_dnv_concat_append, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_concat_delete                                                   */
/* ------------------------------------------------------------------ */

struct rpc_dnv_concat_name {
	char	*name;
};

static const struct spdk_json_object_decoder rpc_dnv_concat_name_decoders[] = {
	{"name", offsetof(struct rpc_dnv_concat_name, name), spdk_json_decode_string},
};

static const struct spdk_json_object_decoder rpc_dnv_concat_opt_name_decoders[] = {
	{"name", offsetof(struct rpc_dnv_concat_name, name), spdk_json_decode_string, true},
};

static void
rpc_dnv_concat_delete_done(void *cb_arg, struct dnv_concat *c, int rc, const char *msg)
{
	struct spdk_jsonrpc_request *request = cb_arg;

	if (rc != 0) {
		rpc_dnv_concat_send_error(request, rc, msg);
		return;
	}
	spdk_jsonrpc_send_bool_response(request, true);
}

static void
rpc_dnv_concat_delete(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnv_concat_name req = {};

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_dnv_concat_name_decoders,
				    SPDK_COUNTOF(rpc_dnv_concat_name_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name (string)");
	} else {
		dnv_concat_delete(req.name, rpc_dnv_concat_delete_done, request);
	}
	free(req.name);
}
SPDK_RPC_REGISTER("dnv_concat_delete", rpc_dnv_concat_delete, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_concat_get                                                      */
/* ------------------------------------------------------------------ */

static void
rpc_dnv_concat_get(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnv_concat_name req = {};
	struct spdk_json_write_ctx *w;
	struct dnv_concat *c = NULL;
	char msg[DNV_CONCAT_MSG_LEN];

	if (params != NULL &&
	    spdk_json_decode_object(params, rpc_dnv_concat_opt_name_decoders,
				    SPDK_COUNTOF(rpc_dnv_concat_opt_name_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected an optional name (string)");
		goto out;
	}
	if (req.name != NULL) {
		c = dnv_concat_find(req.name);
		if (c == NULL) {
			snprintf(msg, sizeof(msg), "no concat named %s", req.name);
			spdk_jsonrpc_send_error_response(request, -ENODEV, msg);
			goto out;
		}
	}
	w = spdk_jsonrpc_begin_result(request);
	spdk_json_write_array_begin(w);
	if (c != NULL) {
		spdk_json_write_object_begin(w);
		dnv_concat_write_status_fields(w, c);
		spdk_json_write_object_end(w);
	} else {
		for (c = dnv_concat_first(); c != NULL; c = dnv_concat_next(c)) {
			spdk_json_write_object_begin(w);
			dnv_concat_write_status_fields(w, c);
			spdk_json_write_object_end(w);
		}
	}
	spdk_json_write_array_end(w);
	spdk_jsonrpc_end_result(request, w);
out:
	free(req.name);
}
SPDK_RPC_REGISTER("dnv_concat_get", rpc_dnv_concat_get, SPDK_RPC_RUNTIME)
