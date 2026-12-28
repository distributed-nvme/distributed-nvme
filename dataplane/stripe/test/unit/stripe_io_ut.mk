# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# stripe_io_ut #includes dnv_stripe.c, dnv_stripe_io.c and dnv_stripe_rpc.c;
# the bdev layer and the JSON-RPC server are faked by the test
# (stripe_ut_fakes.h).
stripe_io_ut_SRCS :=
stripe_io_ut_PKGS := spdk_ut spdk_ut_mock spdk_thread spdk_json spdk_util spdk_log
