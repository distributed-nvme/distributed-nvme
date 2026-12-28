# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Unit tests of dnv_mirror (mirror/design/TEST_PLAN.md 3): every
# mirror/test/unit/<name>_ut.c becomes BUILD_DIR/unit/<name>_ut, linked with
# the module sources it names, CUnit and SPDK's libraries (static). Run from
# the dataplane folder through the top Makefile ("make unit", "make
# unit-run", which also run the fork's unit tests), or directly:
#
#   make -f mirror/test/unit/Makefile [all|run|clean] [UT="format_ut ..."]
#
# Per-test settings, either below or in a fragment mirror/test/unit/<name>.mk
# that the test's author writes next to the test:
#   <name>_SRCS    module sources (file names in mirror/module/) linked into
#                  the test. Default: dnv_mirror_<stem>.c (or dnv_<stem>.c,
#                  <stem>.c) of mirror/module/ when it exists,
#                  where <stem> is <name> without "_ut". A module source
#                  the test #includes itself (SPDK's pattern) is never
#                  linked a second time.
#   <name>_PKGS    SPDK pkg-config packages. Default: $(UT_DEFAULT_PKGS).
#                  A test that includes SPDK's test/common/lib/ut_multithread.c
#                  or test_env.c gets SPDK's env from those mocks and must
#                  not add spdk_env_dpdk.
#   <name>_CFLAGS  extra compile flags (test and its module sources)
#   <name>_LDLIBS  extra link flags
#   <name>_WRAP    extra symbols for -Wl,--wrap (besides SPDK's mock list)
# A test's objects and binary are rebuilt when its fragment changes.
#
# Include paths: mirror/module/, mirror/test/unit/, SPDK's include/
# (spdk_internal/mock.h, spdk_internal/cunit.h), build/include,
# test/common/lib and test/ (for "common/lib/test_env.c" as
# ut_multithread.c includes it), lib/.

DNV_ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST)))/../../..)
ifneq ($(words $(DNV_ROOT)),1)
$(error the folder path '$(DNV_ROOT)' contains a blank; SPDK cannot be built there: move the repository to a path without blanks)
endif
ifeq ($(wildcard $(DNV_ROOT)/mk/dnv.mk),)
$(error this Makefile does not find its folder ('$(DNV_ROOT)' has no mk/dnv.mk); does the folder path contain a blank? SPDK cannot be built in such a path)
endif
include $(DNV_ROOT)/mk/dnv.mk

.DEFAULT_GOAL := all

UT_SRC_DIR := $(DNV_ROOT)/mirror/test/unit
MODULE_DIR := $(DNV_ROOT)/mirror/module
UT_FLAGS_DIR := $(BUILD_DIR)/.flags

UT_ALL_NAMES := $(basename $(notdir $(sort $(wildcard $(UT_SRC_DIR)/*_ut.c))))
ifneq ($(UT),)
UT_NAMES := $(filter $(UT),$(UT_ALL_NAMES))
UT_UNKNOWN := $(filter-out $(UT_ALL_NAMES),$(UT))
ifneq ($(UT_UNKNOWN),)
$(error no such unit test: $(UT_UNKNOWN) (have: $(UT_ALL_NAMES)))
endif
else
UT_NAMES := $(UT_ALL_NAMES)
endif
UT_BINS := $(addprefix $(UT_DIR)/,$(UT_NAMES))

UT_CFLAGS := $(DNV_CFLAGS) -DSPDK_UNIT_TEST=1 -I$(MODULE_DIR) -I$(UT_SRC_DIR) \
	-I$(SPDK_DIR)/include -I$(SPDK_INC_DIR) -I$(SPDK_DIR)/test/common/lib \
	-I$(SPDK_DIR)/test -I$(SPDK_DIR)/lib

UT_DEFAULT_PKGS := spdk_ut spdk_ut_mock spdk_thread spdk_util spdk_log

# SPDK's own mock list (spdk/mk/spdk.mock.unittest.mk): libspdk_ut_mock
# defines __wrap_<sym> for each, so MOCK_SET(calloc, NULL) works.
UT_MOCK_SYMBOLS := calloc pthread_mutexattr_init pthread_mutex_init recvmsg sendmsg writev

UT_SYS_LIBS = $(shell $(PKGCONF) --libs --static spdk_syslibs)
UT_TIMEOUT ?= 600

# ------------------------------------------------- known per-test settings
# The format and start-rule code is pure (dnv_mirror_format.c); format_ut
# also writes and parses the answer of dnv_mirror_read_superblock
# (dnv_mirror_sbjson.c) with SPDK's JSON library.
format_ut_SRCS := dnv_mirror_format.c dnv_mirror_sbjson.c
format_ut_PKGS := $(UT_DEFAULT_PKGS) spdk_json
start_ut_SRCS := dnv_mirror_format.c
start_rule_ut_SRCS := dnv_mirror_format.c
superblock_ut_SRCS := dnv_mirror_format.c
sb_ut_SRCS := dnv_mirror_format.c
savedmap_ut_SRCS := dnv_mirror_format.c
saved_maps_ut_SRCS := dnv_mirror_format.c
layout_ut_SRCS := dnv_mirror_format.c
# dnv_bitmap.h is header-only.
bitmap_ut_SRCS :=
# concurrency_ut (mirror/design/TEST_PLAN.md 3, DESIGN.md 14): the real IO path and owner
# code together on SPDK's simulated threads (ut_multithread.c, which brings
# SPDK's test env); the leg bdevs and the core.c/fill.c functions they call
# are stubbed in the test. Default packages (spdk_ut, spdk_ut_mock,
# spdk_thread, spdk_util, spdk_log).
concurrency_ut_SRCS := dnv_mirror_io.c dnv_mirror_owner.c dnv_mirror_format.c

# Fragments written by test authors override the above.
-include $(sort $(wildcard $(UT_SRC_DIR)/*.mk))

# ---------------------------------------------------------------- helpers

# Module .c files a test #includes itself.
ut_included_c = $(notdir $(shell sed -n 's/^[[:space:]]*#[[:space:]]*include[[:space:]]*"\([^"]*\.c\)".*/\1/p' '$(UT_SRC_DIR)/$(1).c'))
ut_stem = $(patsubst %_ut,%,$(1))
ut_guess_srcs = $(firstword $(notdir $(wildcard $(MODULE_DIR)/dnv_mirror_$(call ut_stem,$(1)).c \
	$(MODULE_DIR)/dnv_$(call ut_stem,$(1)).c $(MODULE_DIR)/$(call ut_stem,$(1)).c)))
ut_srcs = $(filter-out $(call ut_included_c,$(1)),$(if $(filter undefined,$(origin $(1)_SRCS)),$(call ut_guess_srcs,$(1)),$($(1)_SRCS)))
ut_pkgs = $(call dnv_existing_pkgs,$(if $(filter undefined,$(origin $(1)_PKGS)),$(UT_DEFAULT_PKGS),$($(1)_PKGS)))
ut_wrap_flags = $(if $(filter spdk_ut_mock,$(2)),$(addprefix -Wl$(comma)--wrap$(comma),$(UT_MOCK_SYMBOLS))) \
	$(addprefix -Wl$(comma)--wrap$(comma),$($(1)_WRAP))
comma := ,
# The test's own fragment, if it has one (a prerequisite of its objects and binary).
ut_fragment = $(wildcard $(UT_SRC_DIR)/$(1).mk)

$(eval $(call dnv_flags_rule,$(UT_FLAGS_DIR)/unit.cflags,$(CC) $(UT_CFLAGS)))
$(eval $(call dnv_flags_rule,$(UT_FLAGS_DIR)/unit.ldflags,$(CC) $(DNV_LDFLAGS) $(SPDK_DIR)))

# ------------------------------------------------------------------ rules

.PHONY: all run clean list

all: $(UT_BINS)
	@if [ -z "$(UT_NAMES)" ]; then echo "  no unit tests (mirror/test/unit/*_ut.c)"; fi

define UT_RULES
$(1)_EFF_SRCS := $$(call ut_srcs,$(1))
$(1)_EFF_PKGS := $$(call ut_pkgs,$(1))
$(1)_OBJS := $(UT_DIR)/obj/$(1)/$(1).o $$(patsubst %.c,$(UT_DIR)/obj/$(1)/module/%.o,$$($(1)_EFF_SRCS))

$(UT_DIR)/obj/$(1)/$(1).o: $(UT_SRC_DIR)/$(1).c $(UT_FLAGS_DIR)/unit.cflags $(call ut_fragment,$(1))
	@mkdir -p $$(@D)
	@echo "  CC      mirror/test/unit/$(1).c"
	$$(Q)$$(CC) $$(UT_CFLAGS) $$($(1)_CFLAGS) $$(DNV_DEP_FLAGS) -c $$< -o $$@

$(UT_DIR)/obj/$(1)/module/%.o: $(MODULE_DIR)/%.c $(UT_FLAGS_DIR)/unit.cflags $(call ut_fragment,$(1))
	@mkdir -p $$(@D)
	@echo "  CC      mirror/module/$$*.c (for $(1))"
	$$(Q)$$(CC) $$(UT_CFLAGS) $$($(1)_CFLAGS) $$(DNV_DEP_FLAGS) -c $$< -o $$@

$(UT_DIR)/$(1): $$($(1)_OBJS) $(UT_FLAGS_DIR)/unit.ldflags $(call ut_fragment,$(1))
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

clean:
	@if [ -e '$(BUILD_DIR)' ] && [ ! -f '$(DNV_BUILD_MARKER)' ]; then \
		echo "refusing to clean BUILD_DIR=$(BUILD_DIR): it has no .dnv-build-dir (see make clean)"; exit 1; fi
	rm -rf $(UT_DIR)
