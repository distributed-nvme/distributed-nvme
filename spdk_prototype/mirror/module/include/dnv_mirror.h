/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Public C interface of the dnv_mirror bdev module (DESIGN.md 11.2).
 */
#ifndef DNV_MIRROR_H
#define DNV_MIRROR_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/*
 * Returns a pointer to the lease flag of a lease group and term. The
 * pointer stays valid for the life of the process; 0 means the lease is
 * held, 1 means it is lost.
 *
 * The lease object is created on first use (by this call or by the first
 * mirror created or started with that group and term) and is never freed.
 * Returns NULL only if group is NULL or memory runs out.
 */
const volatile int *dnv_mirror_lease_flag(const char *group, uint64_t term);

/*
 * For the application's shutdown callback, on the app thread, before
 * spdk_app_stop(): answers every dnv_mirror JSON-RPC call that still waits
 * for the module with an error (-ESHUTDOWN), and every later one at once.
 * SPDK frees its JSON-RPC server when the application stops, while the
 * module may finish some calls (create, start, stop, membership changes)
 * only during the bdev layer's shutdown.
 */
void dnv_mirror_rpc_shutdown(void);

#ifdef __cplusplus
}
#endif

#endif /* DNV_MIRROR_H */
