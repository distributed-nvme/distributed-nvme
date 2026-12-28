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

/* The values of a lease flag (DESIGN 11.2). */
#define DNV_MIRROR_LEASE_SERVING	0	/* held; a mirror of the group and term runs */
#define DNV_MIRROR_LEASE_LOST		1	/* lost; never cleared */
#define DNV_MIRROR_LEASE_NOT_SERVING	2	/* held; no mirror of the group and term runs */

/*
 * Returns a pointer to the lease flag of a lease group and term. The
 * pointer stays valid for the life of the process. The flag reads 0 while
 * the lease is held and at least one mirror of the group and term is
 * running; 2 while it is held and none is (before the first one runs, and
 * again once the last running one stops, freezes or is deleted: the flag
 * reads 2 before an orderly stop writes anything); 1 once the lease is
 * lost, for ever. Only 0 may serve host IO, and only before the lease's
 * expiry (dnv_mirror_lease_valid_until).
 *
 * The lease object is created on first use (by this call, by
 * dnv_mirror_lease_valid_until or by the first mirror created or started
 * with that group and term), with the flag 2, and is never freed. Returns
 * NULL only if group is NULL or memory runs out.
 */
const volatile int *dnv_mirror_lease_flag(const char *group, uint64_t term);

/*
 * Returns a pointer to the expiry of the same lease object: a tick of
 * spdk_get_ticks(), the submit tick of the newest successful leg IO of a
 * healthy leg of a running mirror of the group and term, plus that mirror's
 * lease; 0 before any mirror of the object ran. It only moves forward, and
 * it is set before the flag can read 0. Host IO may be served only while
 * the flag reads 0 and spdk_get_ticks() is below it: the gate checks it
 * when it passes an IO to its base and again when the IO completes
 * (DESIGN.md 11.2). The pointer stays valid for the life of the process;
 * NULL only if group is NULL or memory runs out.
 */
const volatile uint64_t *dnv_mirror_lease_valid_until(const char *group, uint64_t term);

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
