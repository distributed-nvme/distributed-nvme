/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_tgt_get_info: the product RPC by which an agent checks the API version
 * and the build of the dnv_tgt it talks to and tells a restart of that
 * process by its instance (docs/DECISIONS.md row 145). It needs nothing of
 * dnvtest, so that every dnv_tgt carries it.
 *
 *  dnv_tgt_get_info (no parameters; at start-up and at run time)
 *    -> {"version": dnv's version, "git describe --tags --always --dirty" of
 *         the repository when dnv_tgt was built ("unknown" without it),
 *        "api_version": 2,
 *        "spdk_version": SPDK's version string (SPDK_VERSION_STRING of
 *         spdk/version.h, such as "SPDK v26.09"),
 *        "instance": a random RFC 4122 UUID in lower case, made once when the
 *         process starts,
 *        "pid": the process id,
 *        "start_time": when the process started, whole seconds since the
 *         Unix epoch,
 *        "build": "product" in the product build, "test" in the test build
 *         (dnv_tgt_build(), dnv_tgt.c)}
 *    Any params, even an empty object, are refused with -32602, as
 *    spdk_get_version refuses them.
 *
 * api_version names the meaning of dnv_tgt's RPCs that an agent relies on;
 * an agent accepts exactly the version it was built for. The instance and
 * the start time are made by a constructor, before main() and so before the
 * RPC server listens: every answer of one process carries the same pair, and
 * a new process a new instance.
 */

#include "spdk/stdinc.h"
#include "spdk/json.h"
#include "spdk/jsonrpc.h"
#include "spdk/rpc.h"
#include "spdk/uuid.h"
#include "spdk/version.h"

#include "dnv_tgt.h"

/* DNV_TGT_VERSION, when the build defines it, is dnv's version as a C
 * string literal. */
#ifndef DNV_TGT_VERSION
#define DNV_TGT_VERSION "unknown"
#endif

#define DNV_TGT_API_VERSION 2

static char g_dnv_tgt_instance[SPDK_UUID_STRING_LEN];
static int64_t g_dnv_tgt_start_time;

static void __attribute__((constructor))
dnv_tgt_info_init(void)
{
	struct spdk_uuid uuid;

	spdk_uuid_generate(&uuid);
	spdk_uuid_fmt_lower(g_dnv_tgt_instance, sizeof(g_dnv_tgt_instance), &uuid);
	g_dnv_tgt_start_time = (int64_t)time(NULL);
}

static void
rpc_dnv_tgt_get_info(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct spdk_json_write_ctx *w;

	if (params != NULL) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "dnv_tgt_get_info method requires no parameters");
		return;
	}

	w = spdk_jsonrpc_begin_result(request);
	spdk_json_write_object_begin(w);
	spdk_json_write_named_string(w, "version", DNV_TGT_VERSION);
	spdk_json_write_named_uint32(w, "api_version", DNV_TGT_API_VERSION);
	spdk_json_write_named_string(w, "spdk_version", SPDK_VERSION_STRING);
	spdk_json_write_named_string(w, "instance", g_dnv_tgt_instance);
	spdk_json_write_named_int32(w, "pid", (int32_t)getpid());
	spdk_json_write_named_int64(w, "start_time", g_dnv_tgt_start_time);
	spdk_json_write_named_string(w, "build", dnv_tgt_build());
	spdk_json_write_object_end(w);
	spdk_jsonrpc_end_result(request, w);
}
SPDK_RPC_REGISTER("dnv_tgt_get_info", rpc_dnv_tgt_get_info, SPDK_RPC_STARTUP | SPDK_RPC_RUNTIME)
