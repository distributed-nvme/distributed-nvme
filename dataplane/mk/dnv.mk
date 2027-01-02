# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Shared build settings: included by the top-level Makefile, by
# mirror/test/unit/Makefile and by mk/unit.mk (the other modules' unit
# tests). The includer sets DNV_ROOT (the dataplane folder, absolute) before
# including this file.
#
# Knobs (command line; VARIANT, BUILD_DIR, DEBUG, SAN, UT and MUTANTS only
# from the command line: these generic names are often set in the
# environment for other tools, and a value from there is ignored):
#   VARIANT=debug|release  picks the pair of SPDK tree and output folder:
#                    debug (default)  SPDK_DIR=spdk-26.09      BUILD_DIR=build
#                    release          SPDK_DIR=spdk-26.09-rel  BUILD_DIR=build-rel
#                    (both relative to this folder; scripts/bootstrap.sh makes
#                    the trees)
#   SPDK_DIR=<dir>   a built, unmodified SPDK v26.09 tree; overrides VARIANT's.
#                    Checked below: mk/config.mk, build/lib/pkgconfig/
#                    spdk_event.pc and dpdk/config/meson.build must exist, the
#                    tree must not have been moved since it was built, and a
#                    git tree must be at the pinned v26.09 commit. Without
#                    VARIANT and BUILD_DIR, BUILD_DIR is the one of the tree's
#                    variant (build-rel for a release tree).
#   BUILD_DIR=<dir>  output folder; overrides VARIANT's. It must not lie
#                    inside SPDK_DIR or the fork (blobstore/spdk), nor hold
#                    either of them.
#   DEBUG=1|0        1: -O0 -DDEBUG -fno-omit-frame-pointer; 0: -O2 -DNDEBUG
#   SAN=1|0          1: -fsanitize=address,undefined (compile and link)
#   WERROR=1|0       1 (default): warnings are errors
#   WITH_FORK=1|0    0: dnv_tgt with SPDK's stock lvol stack, in
#                    $(BUILD_DIR)/nofork/ (diagnosis only)
#   EXTRA_CFLAGS, EXTRA_LDFLAGS  added to our own compile and link lines
#   V=1              show full commands
#
# DEBUG and SAN default to what SPDK was configured with (read from
# $(SPDK_DIR)/mk/config.mk), else to 1: our code must be built the way SPDK
# was, because SPDK's headers change with DEBUG (SPDK_DEBUGLOG) and an ASan
# SPDK needs the ASan runtime at link.

ifndef DNV_ROOT
$(error DNV_ROOT must be set before including mk/dnv.mk)
endif

# ------------------------------------------------- variant, SPDK, outputs

# The generic names: a value from the environment is ignored (see above).
DNV_CMDLINE_ONLY := VARIANT BUILD_DIR DEBUG SAN UT MUTANTS
$(foreach v,$(DNV_CMDLINE_ONLY),$(if $(filter environment,$(origin $(v))),$(eval undefine $(v))))

# Without VARIANT, BUILD_DIR follows the variant of the tree in SPDK_DIR.
DNV_VARIANT_GIVEN := $(if $(filter undefined,$(origin VARIANT)),,1)
VARIANT ?= debug
ifeq ($(VARIANT),debug)
DNV_DEFAULT_SPDK_DIR := $(DNV_ROOT)/spdk-26.09
DNV_DEFAULT_BUILD_DIR := $(DNV_ROOT)/build
else ifeq ($(VARIANT),release)
DNV_DEFAULT_SPDK_DIR := $(DNV_ROOT)/spdk-26.09-rel
DNV_DEFAULT_BUILD_DIR := $(DNV_ROOT)/build-rel
else
$(error VARIANT must be debug or release, not '$(VARIANT)')
endif

SPDK_DIR ?= $(DNV_DEFAULT_SPDK_DIR)
override SPDK_DIR := $(abspath $(SPDK_DIR))
# make splits a path with a blank into two (and SPDK's build cannot use one).
ifneq ($(words $(SPDK_DIR)),1)
$(error SPDK_DIR='$(SPDK_DIR)' is not one folder path without blanks; SPDK cannot be built or used in a path with a blank)
endif

SPDK_INC_DIR := $(SPDK_DIR)/build/include
SPDK_LIB_DIR := $(SPDK_DIR)/build/lib
SPDK_PKGCONFIG_DIR := $(SPDK_LIB_DIR)/pkgconfig
PKGCONF := PKG_CONFIG_PATH="$(SPDK_PKGCONFIG_DIR)" pkg-config

# The SPDK release every part of this folder is written against.
DNV_SPDK_VERSION := 26.09
DNV_SPDK_COMMIT := 0bbb7fe4dccfb31e8d446da8822360704949d1e9

# What SPDK was configured with (empty when unknown).
SPDK_CONFIG_MK := $(wildcard $(SPDK_DIR)/mk/config.mk)
ifneq ($(SPDK_CONFIG_MK),)
SPDK_CONFIG_DEBUG := $(strip $(shell sed -n 's/^CONFIG_DEBUG?=//p' '$(SPDK_CONFIG_MK)'))
SPDK_CONFIG_ASAN := $(strip $(shell sed -n 's/^CONFIG_ASAN?=//p' '$(SPDK_CONFIG_MK)'))
SPDK_CONFIG_UBSAN := $(strip $(shell sed -n 's/^CONFIG_UBSAN?=//p' '$(SPDK_CONFIG_MK)'))
endif

# Goals that need no SPDK tree; with only these on the command line the tree
# is not checked (so that "make clean" works without one).
DNV_NO_SPDK_GOALS := clean distclean clean-mutants help check-portable check-model
ifneq ($(MAKECMDGOALS),)
ifeq ($(filter-out $(DNV_NO_SPDK_GOALS),$(MAKECMDGOALS)),)
DNV_SKIP_SPDK_CHECK := 1
endif
endif

DNV_BOOTSTRAP_HINT := run scripts/bootstrap.sh (add --release for the release tree), or pass SPDK_DIR=<a built SPDK v$(DNV_SPDK_VERSION) tree>

ifneq ($(DNV_SKIP_SPDK_CHECK),1)
ifeq ($(wildcard $(SPDK_DIR)/mk/config.mk),)
$(error SPDK_DIR=$(SPDK_DIR) is not a configured SPDK tree (no mk/config.mk); $(DNV_BOOTSTRAP_HINT))
endif
ifeq ($(wildcard $(SPDK_PKGCONFIG_DIR)/spdk_event.pc),)
$(error SPDK in $(SPDK_DIR) is not built (no build/lib/pkgconfig/spdk_event.pc); $(DNV_BOOTSTRAP_HINT))
endif
ifeq ($(wildcard $(SPDK_DIR)/dpdk/config/meson.build),)
$(error SPDK_DIR=$(SPDK_DIR) has no dpdk/config/meson.build (a tree without its submodules?); $(DNV_BOOTSTRAP_HINT))
endif
# A built tree cannot be moved: its pkg-config files hold absolute paths.
ifeq ($(shell grep -qF -e '-L$(SPDK_LIB_DIR) ' -e '-L$(realpath $(SPDK_LIB_DIR)) ' '$(SPDK_PKGCONFIG_DIR)/spdk_event.pc' && echo ok),)
$(error SPDK in $(SPDK_DIR) was built in another place ($(SPDK_PKGCONFIG_DIR)/spdk_event.pc names another build/lib); a built SPDK tree cannot be moved: build it where it stays)
endif
ifneq ($(wildcard $(SPDK_DIR)/.git),)
DNV_SPDK_HEAD := $(shell git -C '$(SPDK_DIR)' rev-parse HEAD 2>&1)
ifneq ($(DNV_SPDK_HEAD),$(DNV_SPDK_COMMIT))
$(error SPDK in $(SPDK_DIR) is at '$(DNV_SPDK_HEAD)', not v$(DNV_SPDK_VERSION) ($(DNV_SPDK_COMMIT)))
endif
else
ifeq ($(filter $(DNV_SPDK_VERSION).%,$(shell cat '$(SPDK_DIR)/VERSION' 2>/dev/null)),)
$(error SPDK in $(SPDK_DIR) is not a git tree and its VERSION file does not say $(DNV_SPDK_VERSION))
endif
endif
endif

# Passed to SPDK's make fragments when they compile out of tree: they would
# otherwise take "git rev-parse --short HEAD" of the folder the build runs in
# (this repository), and every commit here would change the binaries. With
# the value of the SPDK tree they compile as an in-tree build does; empty
# (no define) when the tree is not a git tree.
ifndef SPDK_GIT_COMMIT
ifneq ($(wildcard $(SPDK_DIR)/.git),)
SPDK_GIT_COMMIT := $(shell git -C '$(SPDK_DIR)' rev-parse --short HEAD 2>/dev/null)
else
SPDK_GIT_COMMIT :=
endif
endif

# The variant name of the tree in use (debug or release): what SPDK_DIR was
# configured with, whatever VARIANT says. An explicit VARIANT must agree.
DNV_VARIANT := $(if $(filter n,$(SPDK_CONFIG_DEBUG)),release,debug)
ifneq ($(DNV_SKIP_SPDK_CHECK),1)
ifneq ($(filter command line environment,$(origin VARIANT)),)
ifneq ($(VARIANT),$(DNV_VARIANT))
$(error VARIANT=$(VARIANT), but SPDK_DIR=$(SPDK_DIR) is a $(DNV_VARIANT) tree (CONFIG_DEBUG=$(SPDK_CONFIG_DEBUG)))
endif
endif
endif

# BUILD_DIR: given, else VARIANT's, else the one of the tree's variant.
ifeq ($(origin BUILD_DIR),undefined)
BUILD_DIR := $(if $(DNV_VARIANT_GIVEN),$(DNV_DEFAULT_BUILD_DIR),$(DNV_ROOT)/$(if $(filter release,$(DNV_VARIANT)),build-rel,build))
endif
override BUILD_DIR := $(abspath $(BUILD_DIR))
ifneq ($(words $(BUILD_DIR)),1)
$(error BUILD_DIR='$(BUILD_DIR)' is not one folder path without blanks)
endif
ifeq ($(BUILD_DIR),/)
$(error BUILD_DIR=/ (the root folder) cannot be an output folder)
endif

# Nothing is written into an SPDK tree or the fork, and "make clean" must
# never reach one: BUILD_DIR may not lie inside SPDK_DIR, the fork or this
# folder's SPDK trees, and may not hold SPDK_DIR or the fork. Checked for
# every goal, clean included, with and without symbolic links resolved.
# $(call dnv_inside,<a>,<b>): non-empty when <a> is <b> or lies inside it.
dnv_inside = $(filter $(2) $(2)/%,$(1))
DNV_FORK_DIR := $(DNV_ROOT)/blobstore/spdk
DNV_BUILD_DIRS := $(sort $(BUILD_DIR) $(realpath $(BUILD_DIR)))
DNV_HELD_TREES := $(sort $(SPDK_DIR) $(DNV_FORK_DIR) $(realpath $(SPDK_DIR) $(DNV_FORK_DIR)))
DNV_OWNED_TREES := $(sort $(DNV_HELD_TREES) $(DNV_ROOT)/spdk-26.09 $(DNV_ROOT)/spdk-26.09-rel \
	$(realpath $(DNV_ROOT)/spdk-26.09 $(DNV_ROOT)/spdk-26.09-rel))
$(foreach b,$(DNV_BUILD_DIRS),$(foreach t,$(DNV_OWNED_TREES),$(if $(call dnv_inside,$(b),$(t)),\
	$(error BUILD_DIR=$(BUILD_DIR) lies inside $(t): nothing may be written into an SPDK tree or the fork))))
$(foreach b,$(DNV_BUILD_DIRS),$(foreach t,$(DNV_HELD_TREES),$(if $(call dnv_inside,$(t),$(b)),\
	$(error BUILD_DIR=$(BUILD_DIR) holds $(t): make clean could delete it; choose another BUILD_DIR))))

# Every build writes this file into BUILD_DIR (through the flag files and the
# generated header, which everything else depends on); "make clean" removes
# nothing from a folder without it.
DNV_BUILD_MARKER := $(BUILD_DIR)/.dnv-build-dir
$(DNV_BUILD_MARKER):
	@mkdir -p $(@D)
	@echo "dataplane output folder (make clean removes only what the build made here)" > $@

ifeq ($(SPDK_CONFIG_DEBUG),n)
DEBUG ?= 0
else
DEBUG ?= 1
endif

ifeq ($(SPDK_CONFIG_ASAN)$(SPDK_CONFIG_UBSAN),nn)
SAN ?= 0
else
SAN ?= 1
endif

WERROR ?= 1
WITH_FORK ?= 1

ifeq ($(filter 0 1,$(WITH_FORK)),)
$(error WITH_FORK must be 1 or 0, not '$(WITH_FORK)')
endif
ifneq ($(filter-out x0 x1,x$(strip $(DEBUG))),)
$(error DEBUG must be 1 or 0, not '$(DEBUG)')
endif
ifneq ($(filter-out x0 x1,x$(strip $(SAN))),)
$(error SAN must be 1 or 0, not '$(SAN)')
endif

ifeq ($(SAN),0)
ifeq ($(SPDK_CONFIG_ASAN),y)
$(warning SAN=0 but SPDK in $(SPDK_DIR) was built with ASan: linking will fail; use SAN=1 or a release SPDK_DIR)
endif
endif
ifneq ($(SPDK_CONFIG_DEBUG),)
ifneq ($(DEBUG),$(if $(filter y,$(SPDK_CONFIG_DEBUG)),1,0))
$(warning DEBUG=$(DEBUG) but SPDK in $(SPDK_DIR) has CONFIG_DEBUG=$(SPDK_CONFIG_DEBUG))
endif
endif

# Outputs of the mirror module and dnv_tgt. WITH_FORK=0 (stock lvol inside
# dnv_tgt, for diagnosis only) builds into a folder of its own, so the normal outputs
# are never mixed with it. The unit tests do not depend on the fork.
ifeq ($(WITH_FORK),1)
OUT_DIR := $(BUILD_DIR)
else
OUT_DIR := $(BUILD_DIR)/nofork
endif
OBJ_DIR := $(OUT_DIR)/obj
LIB_DIR := $(OUT_DIR)/lib
BIN_DIR := $(OUT_DIR)/bin
UT_DIR := $(BUILD_DIR)/unit

ifeq ($(origin CC),default)
CC := gcc
endif
AR ?= ar

ifeq ($(V),1)
Q :=
else
Q := @
endif

# ---------------------------------------------------------------- flags

# Flags shared by everything of ours we compile. The file-prefix map makes
# __FILE__ (printed in every SPDK log line) read mirror/module/<file>.c
# instead of the build host's absolute path; behaviour does not change.
DNV_WARN_CFLAGS := -Wall -Wextra -Wno-unused-parameter -Wno-missing-field-initializers \
	-Wmissing-declarations -fno-strict-aliasing -Wformat -Wformat-security
DNV_PREFIX_MAP := -ffile-prefix-map=$(DNV_ROOT)/=
DNV_BASE_CFLAGS := -std=gnu11 -g $(DNV_WARN_CFLAGS) -D_GNU_SOURCE -fno-common $(DNV_PREFIX_MAP)
ifeq ($(WERROR),1)
DNV_BASE_CFLAGS += -Werror
DNV_WERROR_FLAG := -Werror
else
DNV_WERROR_FLAG :=
endif

ifeq ($(DEBUG),1)
DNV_OPT_CFLAGS := -O0 -DDEBUG -fno-omit-frame-pointer
else
DNV_OPT_CFLAGS := -O2 -DNDEBUG
endif

DNV_SAN_FLAGS :=
ifeq ($(SAN),1)
DNV_SAN_FLAGS := -fsanitize=address,undefined -fno-omit-frame-pointer
endif

DNV_CFLAGS := $(DNV_BASE_CFLAGS) $(DNV_OPT_CFLAGS) $(DNV_SAN_FLAGS) $(EXTRA_CFLAGS)
DNV_LDFLAGS := $(DNV_SAN_FLAGS) $(EXTRA_LDFLAGS)

# Dependency files next to each object.
DNV_DEP_FLAGS = -MMD -MP -MF $(@:.o=.d)

# Links run one at a time (a sanitizer link of an SPDK program is
# about 85 MB and memory-hungry). flock is part of util-linux; without it
# links are not serialized.
DNV_FLOCK := $(shell command -v flock 2>/dev/null)
DNV_LINK_LOCK = $(if $(DNV_FLOCK),$(DNV_FLOCK) $(BUILD_DIR)/.link.lock)

# A prerequisite that is never up to date: a rule that names it (the flag
# files below, SPDK's makes in mk/fork.mk) runs its recipe every time, and
# the recipe decides what changed.
.PHONY: FORCE
FORCE:

# $(eval $(call dnv_flags_rule,<file>,<content>)): a rule that rewrites
# <file> only when its content differs; it runs only when something that
# depends on <file> is built, and those targets rebuild after a change of
# flags (DEBUG, SAN, SPDK_DIR, WITH_MIRROR, ...). Content must not contain
# single quotes or '$'.
define dnv_flags_rule
$(1): FORCE | $(DNV_BUILD_MARKER)
	@mkdir -p $$(@D)
	@printf '%s\n' '$(strip $(2))' | cmp -s - $$@ || printf '%s\n' '$(strip $(2))' > $$@
endef

# Fails the recipe unless SPDK is built in SPDK_DIR.
define dnv_check_spdk
	$(Q)if [ ! -f '$(SPDK_PKGCONFIG_DIR)/spdk_event.pc' ]; then \
		echo "SPDK is not built in $(SPDK_DIR) (no $(SPDK_PKGCONFIG_DIR)/spdk_event.pc)"; \
		echo "$(DNV_BOOTSTRAP_HINT)"; exit 1; fi
endef

# Keeps only the pkg-config packages SPDK actually installed.
dnv_existing_pkgs = $(strip $(foreach p,$(1),$(if $(wildcard $(SPDK_PKGCONFIG_DIR)/$(p).pc),$(p))))
dnv_missing_pkgs = $(strip $(foreach p,$(1),$(if $(wildcard $(SPDK_PKGCONFIG_DIR)/$(p).pc),,$(p))))

# A path relative to DNV_ROOT when it lies inside it (for messages).
dnv_rel = $(patsubst $(DNV_ROOT)/%,%,$(1))
