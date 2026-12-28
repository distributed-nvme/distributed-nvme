# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
# blk4k_layer_ut #includes SPDK's lib/bdev/bdev.c (as SPDK's part_ut does),
# dnv_blk4k.c and dnv_blk4k_io.c; it links SPDK's thread, trace, util and log
# libraries, and stubs the JSON writer (json_mock.c) and what else bdev.c
# calls (common_stubs.h and the test itself).
blk4k_layer_ut_SRCS :=
blk4k_layer_ut_PKGS := spdk_ut spdk_ut_mock spdk_thread spdk_trace spdk_util spdk_log
