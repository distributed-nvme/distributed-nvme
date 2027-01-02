# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Unit tests of one of dnv's bdev modules besides the mirror: every
# <m>/test/unit/<m>_<stem>_ut.c becomes BUILD_DIR/unit/<m>_<stem>_ut, with its
# objects in BUILD_DIR/unit/obj/<name>/ (beside the mirror's), linked with the
# module sources it names, CUnit and SPDK's libraries (static). The rules are
# those of mirror/test/unit/Makefile, which the mirror keeps. Included by
# <m>/test/unit/Makefile, which first sets DNV_ROOT, UT_MOD (the module's
# folder name) and UT_MOD_CFLAGS (more include folders, for example the
# mirror's public header for a module that reads its lease flag). Run through
# the top Makefile ("make <m>-unit", "make unit", "make unit-run"), or:
#
#   make -f <m>/test/unit/Makefile [all|run|list|clean] [UT="<m>_x_ut ..."]
#
# A test's name starts with "<m>_": every unit-test program shares
# BUILD_DIR/unit/, the top Makefile's UT= and its UNIT_EXPECT_<name>.
#
# Per-test settings, in a fragment <m>/test/unit/<name>.mk next to the test:
#   <name>_SRCS    module sources (file names in <m>/module/) linked into the
#                  test. Default: dnv_<m>_<stem>.c, else dnv_<m>.c, when it
#                  exists. A module source the test #includes itself (SPDK's
#                  pattern) is never linked a second time.
#   <name>_PKGS    SPDK pkg-config packages. Default: $(UT_DEFAULT_PKGS). A
#                  test that includes SPDK's test/common/lib/ut_multithread.c
#                  or test_env.c gets SPDK's env from those mocks and must not
#                  add spdk_env_dpdk.
#   <name>_CFLAGS  extra compile flags (test and its module sources)
#   <name>_LDLIBS  extra link flags
#   <name>_WRAP    extra symbols for -Wl,--wrap (besides SPDK's mock list)
# A test's objects and binary are rebuilt when its fragment changes.

ifndef DNV_ROOT
$(error DNV_ROOT must be set before including mk/unit.mk)
endif
ifndef UT_MOD
$(error UT_MOD must be set before including mk/unit.mk)
endif
include $(DNV_ROOT)/mk/dnv.mk

.DEFAULT_GOAL := all

UT_SRC_DIR := $(DNV_ROOT)/$(UT_MOD)/test/unit
MODULE_DIR := $(DNV_ROOT)/$(UT_MOD)/module
UT_FLAGS_DIR := $(BUILD_DIR)/.flags
UT_FLAGS_BASE := $(UT_FLAGS_DIR)/unit-$(UT_MOD)

UT_ALL_NAMES := $(basename $(notdir $(sort $(wildcard $(UT_SRC_DIR)/*_ut.c))))
UT_BAD_NAMES := $(filter-out $(UT_MOD)_%,$(UT_ALL_NAMES))
ifneq ($(UT_BAD_NAMES),)
$(error $(UT_MOD)/test/unit: $(UT_BAD_NAMES): a unit test of $(UT_MOD) is named $(UT_MOD)_<stem>_ut.c)
endif
ifneq ($(UT),)
UT_NAMES := $(filter $(UT),$(UT_ALL_NAMES))
UT_UNKNOWN := $(filter-out $(UT_ALL_NAMES),$(UT))
ifneq ($(UT_UNKNOWN),)
$(error no such unit test of $(UT_MOD): $(UT_UNKNOWN) (have: $(UT_ALL_NAMES)))
endif
else
UT_NAMES := $(UT_ALL_NAMES)
endif
UT_BINS := $(addprefix $(UT_DIR)/,$(UT_NAMES))

UT_CFLAGS := $(DNV_CFLAGS) -DSPDK_UNIT_TEST=1 -I$(MODULE_DIR) -I$(MODULE_DIR)/include -I$(UT_SRC_DIR) \
	$(UT_MOD_CFLAGS) -I$(SPDK_DIR)/include -I$(SPDK_INC_DIR) -I$(SPDK_DIR)/test/common/lib \
	-I$(SPDK_DIR)/test -I$(SPDK_DIR)/lib

UT_DEFAULT_PKGS := spdk_ut spdk_ut_mock spdk_thread spdk_util spdk_log

# SPDK's own mock list (spdk-26.09/mk/spdk.mock.unittest.mk): libspdk_ut_mock
# defines __wrap_<sym> for each, so MOCK_SET(calloc, NULL) works.
UT_MOCK_SYMBOLS := calloc pthread_mutexattr_init pthread_mutex_init recvmsg sendmsg writev

UT_SYS_LIBS = $(shell $(PKGCONF) --libs --static spdk_syslibs)
UT_TIMEOUT ?= 600

# Fragments written by test authors.
-include $(sort $(wildcard $(UT_SRC_DIR)/*.mk))

# ---------------------------------------------------------------- helpers

comma := ,
# Module .c files a test #includes itself.
ut_included_c = $(notdir $(shell sed -n 's/^[[:space:]]*#[[:space:]]*include[[:space:]]*"\([^"]*\.c\)".*/\1/p' '$(UT_SRC_DIR)/$(1).c'))
ut_stem = $(patsubst $(UT_MOD)_%_ut,%,$(1))
ut_guess_srcs = $(firstword $(notdir $(wildcard $(MODULE_DIR)/dnv_$(UT_MOD)_$(call ut_stem,$(1)).c \
	$(MODULE_DIR)/dnv_$(UT_MOD).c)))
ut_srcs = $(filter-out $(call ut_included_c,$(1)),$(if $(filter undefined,$(origin $(1)_SRCS)),$(call ut_guess_srcs,$(1)),$($(1)_SRCS)))
ut_pkgs = $(call dnv_existing_pkgs,$(if $(filter undefined,$(origin $(1)_PKGS)),$(UT_DEFAULT_PKGS),$($(1)_PKGS)))
ut_wrap_flags = $(if $(filter spdk_ut_mock,$(2)),$(addprefix -Wl$(comma)--wrap$(comma),$(UT_MOCK_SYMBOLS))) \
	$(addprefix -Wl$(comma)--wrap$(comma),$($(1)_WRAP))
# The test's own fragment, if it has one (a prerequisite of its objects and binary).
ut_fragment = $(wildcard $(UT_SRC_DIR)/$(1).mk)

$(eval $(call dnv_flags_rule,$(UT_FLAGS_BASE).cflags,$(CC) $(UT_CFLAGS)))
$(eval $(call dnv_flags_rule,$(UT_FLAGS_BASE).ldflags,$(CC) $(DNV_LDFLAGS) $(SPDK_DIR)))

# ------------------------------------------------------------------ rules

.PHONY: all run clean list

all: $(UT_BINS)
	@if [ -z "$(UT_NAMES)" ]; then echo "  no unit tests ($(UT_MOD)/test/unit/$(UT_MOD)_*_ut.c)"; fi

define UT_RULES
$(1)_EFF_SRCS := $$(call ut_srcs,$(1))
$(1)_EFF_PKGS := $$(call ut_pkgs,$(1))
$(1)_OBJS := $(UT_DIR)/obj/$(1)/$(1).o $$(patsubst %.c,$(UT_DIR)/obj/$(1)/module/%.o,$$($(1)_EFF_SRCS))

$(UT_DIR)/obj/$(1)/$(1).o: $(UT_SRC_DIR)/$(1).c $(UT_FLAGS_BASE).cflags $(call ut_fragment,$(1))
	@mkdir -p $$(@D)
	@echo "  CC      $(UT_MOD)/test/unit/$(1).c"
	$$(Q)$$(CC) $$(UT_CFLAGS) $$($(1)_CFLAGS) $$(DNV_DEP_FLAGS) -c $$< -o $$@

$(UT_DIR)/obj/$(1)/module/%.o: $(MODULE_DIR)/%.c $(UT_FLAGS_BASE).cflags $(call ut_fragment,$(1))
	@mkdir -p $$(@D)
	@echo "  CC      $(UT_MOD)/module/$$*.c (for $(1))"
	$$(Q)$$(CC) $$(UT_CFLAGS) $$($(1)_CFLAGS) $$(DNV_DEP_FLAGS) -c $$< -o $$@

$(UT_DIR)/$(1): $$($(1)_OBJS) $(UT_FLAGS_BASE).ldflags $(call ut_fragment,$(1))
	$$(dnv_check_spdk)
	@echo "  LINK    $$(call dnv_rel,$(UT_DIR))/$(1)"
	$$(Q)$$(DNV_LINK_LOCK) $$(CC) $$(DNV_LDFLAGS) -o $$@ $$($(1)_OBJS) $$(call ut_wrap_flags,$(1),$$($(1)_EFF_PKGS)) \
		-Wl,-Bstatic $$(if $$($(1)_EFF_PKGS),$$(shell $$(PKGCONF) --libs $$($(1)_EFF_PKGS))) -Wl,-Bdynamic \
		$$($(1)_LDLIBS) -lcunit $$(UT_SYS_LIBS)

-include $$($(1)_OBJS:.o=.d)
endef

$(foreach t,$(UT_NAMES),$(eval $(call UT_RULES,$(t))))

# Runs every test (or those named in UT); fails if any fails or times out.
run: all
	$(Q)if [ -z "$(UT_NAMES)" ]; then echo "no unit tests to run"; exit 0; fi; \
	fail=""; \
	for t in $(UT_BINS); do \
		n=$$(basename $$t); echo "=== $$n"; \
		if ! timeout $(UT_TIMEOUT) $$t; then echo "=== $$n FAILED"; fail="$$fail $$n"; fi; \
	done; \
	if [ -n "$$fail" ]; then echo "unit tests FAILED:$$fail"; exit 1; fi; \
	echo "all $(words $(UT_BINS)) unit tests passed"

list:
	@$(foreach t,$(UT_NAMES),echo "$(t): srcs=[$($(t)_EFF_SRCS)] pkgs=[$($(t)_EFF_PKGS)]";)

# Removes this module's unit tests only (the mirror's Makefile removes BUILD_DIR/unit whole).
clean:
	@if [ -e '$(BUILD_DIR)' ] && [ ! -f '$(DNV_BUILD_MARKER)' ]; then \
		echo "refusing to clean BUILD_DIR=$(BUILD_DIR): it has no .dnv-build-dir (see make clean)"; exit 1; fi
	rm -rf $(addprefix $(UT_DIR)/,$(UT_ALL_NAMES)) $(addprefix $(UT_DIR)/obj/,$(UT_ALL_NAMES))
