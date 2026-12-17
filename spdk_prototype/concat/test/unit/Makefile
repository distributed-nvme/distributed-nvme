# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Unit tests of dnv_concat (concat/design/DESIGN.md 10): concat_io_ut and
# concat_ctl_ut, built by mk/unit.mk with the sanitizers of the variant and
# run by "make unit-run" from the spdk_prototype folder, or directly:
#
#   make -f concat/test/unit/Makefile [all|run|list|clean] [UT="concat_io_ut ..."]
#
# Both programs #include the module sources they test (SPDK's pattern), so
# nothing is linked from concat/module/. concat_ctl_ut also needs SPDK's JSON
# library (concat_ctl_ut.mk).

DNV_ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST)))/../../..)
ifneq ($(words $(DNV_ROOT)),1)
$(error the folder path '$(DNV_ROOT)' contains a blank; SPDK cannot be built there: move the repository to a path without blanks)
endif
ifeq ($(wildcard $(DNV_ROOT)/mk/unit.mk),)
$(error this Makefile does not find its folder ('$(DNV_ROOT)' has no mk/unit.mk); does the folder path contain a blank? SPDK cannot be built in such a path)
endif

UT_MOD := concat
include $(DNV_ROOT)/mk/unit.mk
