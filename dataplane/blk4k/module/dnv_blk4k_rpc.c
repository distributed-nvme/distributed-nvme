/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_blk4k JSON-RPC interface and status JSON (blk4k/design/DESIGN.md 8).
 *
 * Every call is registered with SPDK_RPC_REGISTER as a runtime call and
 * decodes its parameters with spdk_json_decode_object and the decoder
 * tables below. SPDK runs every handler on the app thread, and the module
 * calls back there, so nothing here needs a lock.
 *
 * Errors: a parameter that does not decode gets
 * SPDK_JSONRPC_ERROR_INVALID_PARAMS; an error from the module is answered
 * with its negative errno as the code (DESIGN 7) and its message, or
 * strerror when it gave none.
 *
 * The answer of dnv_blk4k_delete comes from destruct, which the bdev layer
 * runs before it has finished its shutdown, so while SPDK's JSON-RPC server
 * still exists (as dnv_concat_delete).
 */

#include "spdk/stdinc.h"
#include "spdk/rpc.h"
#include "spdk/jsonrpc.h"
#include "spdk/json.h"
#include "spdk/util.h"
#include "spdk/string.h"
#include "spdk/uuid.h"
#include "spdk/log.h"

#include "dnv_blk4k_internal.h"

/* ------------------------------------------------------------------ */
/* Status JSON (DESIGN 8)                                              */
/* ------------------------------------------------------------------ */

void
dnv_blk4k_write_status_fields(struct spdk_json_write_ctx *w, const struct dnv_blk4k *b)
{
	uint64_t base_bytes = b->base_num_blocks * b->base_block_size;
	uint64_t bytes = b->bdev.blockcnt * b->bdev.blocklen;

	spdk_json_write_named_string(w, "name", b->name);
	spdk_json_write_named_uuid(w, "uuid", &b->bdev.uuid);
	spdk_json_write_named_string(w, "state", dnv_blk4k_state_str(b));
	spdk_json_write_named_string(w, "base", b->base_name);
	spdk_json_write_named_bool(w, "base_removed", b->base_removed);
	spdk_json_write_named_uint32(w, "base_block_size", b->base_block_size);
	spdk_json_write_named_uint64(w, "base_num_blocks", b->base_num_blocks);
	spdk_json_write_named_uint32(w, "factor", b->factor);
	spdk_json_write_named_uint32(w, "block_size", b->bdev.blocklen);
	spdk_json_write_named_uint64(w, "num_blocks", b->bdev.blockcnt);
	spdk_json_write_named_uint64(w, "unused_bytes", base_bytes >= bytes ? base_bytes - bytes : 0);
	spdk_json_write_named_uint64(w, "errors", dnv_blk4k_stat_get(&b->errors));
	spdk_json_write_named_uint64(w, "refused", dnv_blk4k_stat_get(&b->refused));
}

static void
rpc_dnv_blk4k_write_status(struct spdk_json_write_ctx *w, const struct dnv_blk4k *b)
{
	spdk_json_write_object_begin(w);
	dnv_blk4k_write_status_fields(w, b);
	spdk_json_write_object_end(w);
}

static void
rpc_dnv_blk4k_send_error(struct spdk_jsonrpc_request *request, int rc, const char *msg)
{
	if (rc >= 0) {
		rc = -EIO;
	}
	spdk_jsonrpc_send_error_response(request, rc,
					 msg != NULL && msg[0] != '\0' ? msg : spdk_strerror(-rc));
}

/* ------------------------------------------------------------------ */
/* dnv_blk4k_create                                                    */
/* ------------------------------------------------------------------ */

struct rpc_dnv_blk4k_create {
	char	*name;
	char	*base;
	char	*uuid;
};

static const struct spdk_json_object_decoder rpc_dnv_blk4k_create_decoders[] = {
	{"name", offsetof(struct rpc_dnv_blk4k_create, name), spdk_json_decode_string},
	{"base", offsetof(struct rpc_dnv_blk4k_create, base), spdk_json_decode_string},
	{"uuid", offsetof(struct rpc_dnv_blk4k_create, uuid), spdk_json_decode_string, true},
};

static void
rpc_dnv_blk4k_create(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnv_blk4k_create req = {};
	struct dnv_blk4k_create_args args = {};
	struct spdk_json_write_ctx *w;
	struct dnv_blk4k *b = NULL;
	char msg[DNV_BLK4K_MSG_LEN] = "";
	int rc;

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_dnv_blk4k_create_decoders,
				    SPDK_COUNTOF(rpc_dnv_blk4k_create_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name and base (strings) and an optional uuid");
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
	args.base = req.base;
	rc = dnv_blk4k_create(&args, &b, msg, sizeof(msg));
	if (rc != 0) {
		rpc_dnv_blk4k_send_error(request, rc, msg);
		goto out;
	}
	w = spdk_jsonrpc_begin_result(request);
	rpc_dnv_blk4k_write_status(w, b);
	spdk_jsonrpc_end_result(request, w);
out:
	free(req.name);
	free(req.base);
	free(req.uuid);
}
SPDK_RPC_REGISTER("dnv_blk4k_create", rpc_dnv_blk4k_create, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_blk4k_delete                                                    */
/* ------------------------------------------------------------------ */

struct rpc_dnv_blk4k_name {
	char	*name;
};

static const struct spdk_json_object_decoder rpc_dnv_blk4k_name_decoders[] = {
	{"name", offsetof(struct rpc_dnv_blk4k_name, name), spdk_json_decode_string},
};

static const struct spdk_json_object_decoder rpc_dnv_blk4k_opt_name_decoders[] = {
	{"name", offsetof(struct rpc_dnv_blk4k_name, name), spdk_json_decode_string, true},
};

static void
rpc_dnv_blk4k_delete_done(void *cb_arg, int rc, const char *msg)
{
	struct spdk_jsonrpc_request *request = cb_arg;

	if (rc != 0) {
		rpc_dnv_blk4k_send_error(request, rc, msg);
		return;
	}
	spdk_jsonrpc_send_bool_response(request, true);
}

static void
rpc_dnv_blk4k_delete(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnv_blk4k_name req = {};

	if (params == NULL ||
	    spdk_json_decode_object(params, rpc_dnv_blk4k_name_decoders,
				    SPDK_COUNTOF(rpc_dnv_blk4k_name_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected name (string)");
	} else {
		dnv_blk4k_delete(req.name, rpc_dnv_blk4k_delete_done, request);
	}
	free(req.name);
}
SPDK_RPC_REGISTER("dnv_blk4k_delete", rpc_dnv_blk4k_delete, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnv_blk4k_get                                                       */
/* ------------------------------------------------------------------ */

static void
rpc_dnv_blk4k_get(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnv_blk4k_name req = {};
	struct spdk_json_write_ctx *w;
	struct dnv_blk4k *b = NULL;
	char msg[DNV_BLK4K_MSG_LEN];

	if (params != NULL &&
	    spdk_json_decode_object(params, rpc_dnv_blk4k_opt_name_decoders,
				    SPDK_COUNTOF(rpc_dnv_blk4k_opt_name_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "expected an optional name (string)");
		goto out;
	}
	if (req.name != NULL) {
		b = dnv_blk4k_find(req.name);
		if (b == NULL) {
			snprintf(msg, sizeof(msg), "no adapter named %s", req.name);
			spdk_jsonrpc_send_error_response(request, -ENODEV, msg);
			goto out;
		}
	}
	w = spdk_jsonrpc_begin_result(request);
	spdk_json_write_array_begin(w);
	if (b != NULL) {
		rpc_dnv_blk4k_write_status(w, b);
	} else {
		for (b = dnv_blk4k_first(); b != NULL; b = dnv_blk4k_next(b)) {
			rpc_dnv_blk4k_write_status(w, b);
		}
	}
	spdk_json_write_array_end(w);
	spdk_jsonrpc_end_result(request, w);
out:
	free(req.name);
}
SPDK_RPC_REGISTER("dnv_blk4k_get", rpc_dnv_blk4k_get, SPDK_RPC_RUNTIME)
