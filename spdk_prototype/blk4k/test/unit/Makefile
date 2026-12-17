# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Unit tests of dnv_blk4k (blk4k/design/DESIGN.md 10): blk4k_io_ut,
# blk4k_ctl_ut and blk4k_layer_ut, built by mk/unit.mk with the sanitizers of
# the variant and run by "make unit-run" from the spdk_prototype folder, or
# directly:
#
#   make -f blk4k/test/unit/Makefile [all|run|list|clean] [UT="blk4k_io_ut ..."]
#
# Every program #includes the module sources it tests (SPDK's pattern), so
# nothing is linked from blk4k/module/. blk4k_ctl_ut also needs SPDK's JSON
# library, blk4k_layer_ut SPDK's real bdev layer (its .mk fragments).

DNV_ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST)))/../../..)
ifneq ($(words $(DNV_ROOT)),1)
$(error the folder path '$(DNV_ROOT)' contains a blank; SPDK cannot be built there: move the repository to a path without blanks)
endif
ifeq ($(wildcard $(DNV_ROOT)/mk/unit.mk),)
$(error this Makefile does not find its folder ('$(DNV_ROOT)' has no mk/unit.mk); does the folder path contain a blank? SPDK cannot be built in such a path)
endif

UT_MOD := blk4k
include $(DNV_ROOT)/mk/unit.mk
