/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * The functions the sources of app/dnv_tgt share among themselves (both
 * builds; dnvtest.h has the test build's).
 */
#ifndef DNV_TGT_H
#define DNV_TGT_H

#ifdef __cplusplus
extern "C" {
#endif

/* App thread, from the app's shutdown callback, before spdk_app_stop():
 * answers every dnv_tgt_probe_bdev request still waiting for its read with
 * -ESHUTDOWN (the RPC server frees its connections once the app stops) and
 * makes every later call answer -ESHUTDOWN at once. Frees nothing: each
 * probe's context goes when its read ends (dnv_tgt_probe.c). */
void dnv_tgt_probe_shutdown(void);

/* The build of this process: "test" when dnvtest is linked (the test build),
 * "product" otherwise. dnv_tgt_get_info answers it as "build". */
const char *dnv_tgt_build(void);

#ifdef __cplusplus
}
#endif

#endif /* DNV_TGT_H */
