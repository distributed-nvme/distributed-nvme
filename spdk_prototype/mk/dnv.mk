# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Shared build settings for dnv_mirror: included by the top-level Makefile
# and by test/unit/Makefile. The includer sets DNV_ROOT (the repository root,
# absolute) before including this file.
#
# Knobs (command line or environment):
#   SPDK_DIR=<dir>   SPDK tree with build/ (default: $(DNV_ROOT)/spdk)
#   DEBUG=1|0        1: -O0 -DDEBUG -fno-omit-frame-pointer; 0: -O2 -DNDEBUG
#   SAN=1|0          1: -fsanitize=address,undefined (compile and link)
#   WERROR=1|0       1 (default): warnings are errors
#   BUILD_DIR=<dir>  output folder (default: $(DNV_ROOT)/build)
#   V=1              show full commands
#
# DEBUG and SAN default to what SPDK was configured with (read from
# $(SPDK_DIR)/mk/config.mk when it exists), else to 1: the module must be
# built the way SPDK was, because SPDK's headers change with DEBUG
# (SPDK_DEBUGLOG) and an ASan SPDK needs the ASan runtime at link.

ifndef DNV_ROOT
$(error DNV_ROOT must be set before including mk/dnv.mk)
endif

SPDK_DIR ?= $(DNV_ROOT)/spdk
override SPDK_DIR := $(abspath $(SPDK_DIR))

SPDK_INC_DIR := $(SPDK_DIR)/build/include
SPDK_LIB_DIR := $(SPDK_DIR)/build/lib
SPDK_PKGCONFIG_DIR := $(SPDK_LIB_DIR)/pkgconfig
PKGCONF := PKG_CONFIG_PATH="$(SPDK_PKGCONFIG_DIR)" pkg-config

# What SPDK was configured with (empty when unknown).
SPDK_CONFIG_MK := $(wildcard $(SPDK_DIR)/mk/config.mk)
ifneq ($(SPDK_CONFIG_MK),)
SPDK_CONFIG_DEBUG := $(strip $(shell sed -n 's/^CONFIG_DEBUG?=//p' '$(SPDK_CONFIG_MK)'))
SPDK_CONFIG_ASAN := $(strip $(shell sed -n 's/^CONFIG_ASAN?=//p' '$(SPDK_CONFIG_MK)'))
SPDK_CONFIG_UBSAN := $(strip $(shell sed -n 's/^CONFIG_UBSAN?=//p' '$(SPDK_CONFIG_MK)'))
endif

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

BUILD_DIR ?= $(DNV_ROOT)/build
override BUILD_DIR := $(abspath $(BUILD_DIR))
OBJ_DIR := $(BUILD_DIR)/obj
LIB_DIR := $(BUILD_DIR)/lib
BIN_DIR := $(BUILD_DIR)/bin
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

# Flags shared by everything we compile.
DNV_WARN_CFLAGS := -Wall -Wextra -Wno-unused-parameter -Wno-missing-field-initializers \
	-Wmissing-declarations -fno-strict-aliasing -Wformat -Wformat-security
DNV_BASE_CFLAGS := -std=gnu11 -g $(DNV_WARN_CFLAGS) -D_GNU_SOURCE -fno-common
ifeq ($(WERROR),1)
DNV_BASE_CFLAGS += -Werror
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

# True when the goals need no build settings (no file writes at parse time).
.PHONY: FORCE
FORCE:

# $(eval $(call dnv_flags_rule,<file>,<content>)): a rule that rewrites
# <file> only when its content differs; it runs only when something that
# depends on <file> is built, and those targets rebuild after a change of
# flags (DEBUG, SAN, SPDK_DIR, WITH_MIRROR, ...). Content must not contain
# single quotes or '$'.
define dnv_flags_rule
$(1): FORCE
	@mkdir -p $$(@D)
	@printf '%s\n' '$(strip $(2))' | cmp -s - $$@ || printf '%s\n' '$(strip $(2))' > $$@
endef

# Fails the recipe unless SPDK is built in SPDK_DIR.
define dnv_check_spdk
	$(Q)if [ ! -f '$(SPDK_PKGCONFIG_DIR)/spdk_event.pc' ]; then \
		echo "SPDK is not built in $(SPDK_DIR) (no $(SPDK_PKGCONFIG_DIR)/spdk_event.pc)"; \
		echo "build it there first, or pass SPDK_DIR=<built SPDK tree>"; exit 1; fi
endef

# Keeps only the pkg-config packages SPDK actually installed.
dnv_existing_pkgs = $(strip $(foreach p,$(1),$(if $(wildcard $(SPDK_PKGCONFIG_DIR)/$(p).pc),$(p))))
dnv_missing_pkgs = $(strip $(foreach p,$(1),$(if $(wildcard $(SPDK_PKGCONFIG_DIR)/$(p).pc),,$(p))))
