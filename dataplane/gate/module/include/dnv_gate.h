/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Public C interface of the dnv_gate bdev module (gate/design/DESIGN.md
 * 5.5, 14).
 */
#ifndef DNV_GATE_H
#define DNV_GATE_H

#ifdef __cplusplus
extern "C" {
#endif

/*
 * For the application's shutdown callback, on the app thread, before
 * spdk_app_stop(): answers every dnv_gate JSON-RPC call that still waits
 * for the module (a suspend on its drain, a resume, a walk) with an error
 * (-ESHUTDOWN), and every later one at once; then releases every gate with
 * ANA Inaccessible, so that the target's shutdown, which waits for the
 * namespaces' IO, does not wait for a hold's deadline. No hold starts
 * afterwards.
 */
void dnv_gate_rpc_shutdown(void);

#ifdef __cplusplus
}
#endif

#endif /* DNV_GATE_H */
