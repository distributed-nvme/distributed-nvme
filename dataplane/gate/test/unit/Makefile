# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Unit tests of dnv_gate (gate/design/DESIGN.md 11): gate_io_ut and
# gate_ctl_ut, built by mk/unit.mk with the sanitizers of the variant and
# run by "make unit-run" from the dataplane folder, or directly:
#
#   make -f gate/test/unit/Makefile [all|run|list|clean] [UT="gate_io_ut ..."]
#
# Both programs #include the three module sources (SPDK's pattern), so
# nothing is linked from gate/module/; both write and parse JSON with
# SPDK's JSON library (gate_io_ut.mk, gate_ctl_ut.mk). The gate reads the
# mirror's lease flag and expiry: the mirror's public header is on the
# include path, and the tests define dnv_mirror_lease_flag and
# dnv_mirror_lease_valid_until themselves.

DNV_ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST)))/../../..)
ifneq ($(words $(DNV_ROOT)),1)
$(error the folder path '$(DNV_ROOT)' contains a blank; SPDK cannot be built there: move the repository to a path without blanks)
endif
ifeq ($(wildcard $(DNV_ROOT)/mk/unit.mk),)
$(error this Makefile does not find its folder ('$(DNV_ROOT)' has no mk/unit.mk); does the folder path contain a blank? SPDK cannot be built in such a path)
endif

UT_MOD := gate
UT_MOD_CFLAGS := -I$(DNV_ROOT)/mirror/module/include
include $(DNV_ROOT)/mk/unit.mk
