/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_tgt: dnv's test SPDK application, built like spdk_tgt (standard SPDK
 * options: -m, -r, -s, --wait-for-rpc, -L, ...) with the bdev, nvmf, sock,
 * accel, iobuf and keyring subsystems, SPDK's bdev modules, the dnv_mirror
 * module (when linked in), dnv's other bdev modules and dnvtest's test RPCs.
 */

#include "spdk/stdinc.h"
#include "spdk/env.h"
#include "spdk/event.h"
#include "spdk/log.h"

#include "dnv_mirror.h"
#include "dnv_gate.h"
#include "dnvtest.h"

/* Weak, so that the app also links without the module (WITH_MIRROR=0). */
#pragma weak dnv_mirror_lease_flag
#pragma weak dnv_mirror_rpc_shutdown
/* Weak like the mirror's (gate/design/DESIGN.md 5.5). */
#pragma weak dnv_gate_rpc_shutdown

static const char *g_pid_path;

static void
dnv_tgt_usage(void)
{
	printf(" -f <file>                 save pid to file under given path\n");
}

static int
dnv_tgt_parse_arg(int ch, char *arg)
{
	switch (ch) {
	case 'f':
		g_pid_path = arg;
		break;
	default:
		return -EINVAL;
	}
	return 0;
}

static int
dnv_tgt_save_pid(const char *path)
{
	FILE *f;

	f = fopen(path, "w");
	if (f == NULL) {
		fprintf(stderr, "cannot create pid file '%s': %s\n", path, strerror(errno));
		return -errno;
	}
	fprintf(f, "%d\n", getpid());
	if (fclose(f) != 0) {
		fprintf(stderr, "cannot write pid file '%s': %s\n", path, strerror(errno));
		return -errno;
	}
	return 0;
}

static void
dnv_tgt_started(void *arg)
{
	SPDK_NOTICELOG("dnv_tgt started (dnv_mirror module %s)\n",
		       dnv_mirror_lease_flag != NULL ? "linked" : "not linked");
}

static void
dnv_tgt_shutdown(void)
{
	/* Answer the module's RPCs still in progress while the RPC server
	 * exists (it is freed when the app stops). */
	if (dnv_mirror_rpc_shutdown != NULL) {
		dnv_mirror_rpc_shutdown();
	}
	/* Answer the gate's waiting RPCs and release every gate, so that the
	 * target's shutdown, which waits for the namespaces' IO, does not
	 * wait for a hold's deadline. */
	if (dnv_gate_rpc_shutdown != NULL) {
		dnv_gate_rpc_shutdown();
	}
	/* Stop dnvtest's loads and release its descriptors so that the bdev
	 * layer's shutdown does not wait for them. */
	dnvtest_shutdown();
	spdk_app_stop(0);
}

int
main(int argc, char **argv)
{
	struct spdk_app_opts opts = {};
	int rc;

	spdk_app_opts_init(&opts, sizeof(opts));
	opts.name = "dnv_tgt";
	opts.shutdown_cb = dnv_tgt_shutdown;

	rc = spdk_app_parse_args(argc, argv, &opts, "f:", NULL, dnv_tgt_parse_arg, dnv_tgt_usage);
	if (rc != SPDK_APP_PARSE_ARGS_SUCCESS) {
		return rc;
	}

	/* spdk_app_start() does not fork: the pid is final now. */
	if (g_pid_path != NULL && dnv_tgt_save_pid(g_pid_path) != 0) {
		return EXIT_FAILURE;
	}

	rc = spdk_app_start(&opts, dnv_tgt_started, NULL);
	spdk_app_fini();

	return rc;
}
