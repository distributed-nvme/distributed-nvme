# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# stripe_ctl_ut #includes dnv_stripe.c, dnv_stripe_io.c and dnv_stripe_rpc.c;
# it writes and parses the status JSON with SPDK's JSON library (the JSON-RPC
# server and the bdev layer are faked by the test, stripe_ut_fakes.h).
stripe_ctl_ut_SRCS :=
stripe_ctl_ut_PKGS := spdk_ut spdk_ut_mock spdk_thread spdk_json spdk_util spdk_log
