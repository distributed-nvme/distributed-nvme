# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Unit tests of dnv_stripe (stripe/design/DESIGN.md 12): stripe_io_ut and
# stripe_ctl_ut, built by mk/unit.mk with the sanitizers of the variant and
# run by "make unit-run" from the spdk_prototype folder, or directly:
#
#   make -f stripe/test/unit/Makefile [all|run|list|clean] [UT="stripe_io_ut ..."]
#
# Both programs #include the three module sources (SPDK's pattern), so
# nothing is linked from stripe/module/; both write and parse JSON with
# SPDK's JSON library (stripe_io_ut.mk, stripe_ctl_ut.mk). They share the
# fake bdev layer of stripe_ut_fakes.h.

DNV_ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST)))/../../..)
ifneq ($(words $(DNV_ROOT)),1)
$(error the folder path '$(DNV_ROOT)' contains a blank; SPDK cannot be built there: move the repository to a path without blanks)
endif
ifeq ($(wildcard $(DNV_ROOT)/mk/unit.mk),)
$(error this Makefile does not find its folder ('$(DNV_ROOT)' has no mk/unit.mk); does the folder path contain a blank? SPDK cannot be built in such a path)
endif

UT_MOD := stripe
include $(DNV_ROOT)/mk/unit.mk
