# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
# blk4k_ctl_ut #includes dnv_blk4k.c, dnv_blk4k_io.c and dnv_blk4k_rpc.c; it
# writes and parses the status JSON with SPDK's JSON library (the JSON-RPC
# server and the bdev layer are faked by the test).
blk4k_ctl_ut_SRCS :=
blk4k_ctl_ut_PKGS := spdk_ut spdk_ut_mock spdk_thread spdk_json spdk_util spdk_log
