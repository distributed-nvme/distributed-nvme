# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
# core_ut #includes SPDK's lib/bdev/bdev.c (as SPDK's part_ut does) and
# dnv_mirror_core.c, links the module's other sources but its RPCs
# (dnv_mirror_rpc.c), and SPDK's thread, trace, util and log libraries; it
# stubs the JSON writer (json_mock.c) and what else bdev.c calls
# (common_stubs.h and the test itself).
core_ut_SRCS := dnv_mirror_io.c dnv_mirror_owner.c dnv_mirror_fill.c dnv_mirror_lease.c \
	dnv_mirror_format.c dnv_mirror_sbjson.c
core_ut_PKGS := spdk_ut spdk_ut_mock spdk_thread spdk_trace spdk_util spdk_log
