# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# dnv_mirror: out-of-tree SPDK bdev module (DESIGN.md 16), its test
# application dnv_tgt and the unit tests.
#
#   make [all]        module (if WITH_MIRROR=1), app, unit
#   make module       build/lib/libdnv_mirror.a from module/*.c
#   make app          build/bin/dnv_tgt (SPDK linked statically)
#   make unit         build/unit/<name> from test/unit/*_ut.c
#   make unit-run     build and run every unit test; fails on any failure
#   make check-app    check that dnv_tgt carries the expected RPCs
#   make mutants      build/mutants/dnv_tgt_<name>, one per module mutant (below)
#   make clean
#
# Knobs: SPDK_DIR, DEBUG, SAN, WERROR, BUILD_DIR, V (see mk/dnv.mk) and
#   WITH_MIRROR=1|0   0 links dnv_tgt without the module.
#
# The module is compiled against SPDK's installed headers only
# ($(SPDK_DIR)/build/include, DESIGN.md 16); it never sees spdk/include or
# spdk_internal. The app links the module and SPDK with --whole-archive so
# that constructors (SPDK_BDEV_MODULE_REGISTER, SPDK_RPC_REGISTER) are kept
# (spdk/doc/pkgconfig.md, spdk/test/external_code/hello_world/Makefile).

DNV_ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))
include $(DNV_ROOT)/mk/dnv.mk

.DEFAULT_GOAL := all

WITH_MIRROR ?= 1

FLAGS_DIR := $(BUILD_DIR)/.flags

# ---------------------------------------------------------------- module

MODULE_DIR := $(DNV_ROOT)/module
MODULE_SRCS := $(sort $(wildcard $(MODULE_DIR)/*.c))
MODULE_OBJS := $(patsubst $(MODULE_DIR)/%.c,$(OBJ_DIR)/module/%.o,$(MODULE_SRCS))
MODULE_LIB := $(LIB_DIR)/libdnv_mirror.a
MODULE_CFLAGS := $(DNV_CFLAGS) -I$(MODULE_DIR) -I$(SPDK_INC_DIR)

# ------------------------------------------------------------------- app

APP_DIR := $(DNV_ROOT)/app/dnv_tgt
APP_SRCS := $(sort $(wildcard $(APP_DIR)/*.c))
APP_OBJS := $(patsubst $(APP_DIR)/%.c,$(OBJ_DIR)/app/dnv_tgt/%.o,$(APP_SRCS))
APP_BIN := $(BIN_DIR)/dnv_tgt
APP_CFLAGS := $(DNV_CFLAGS) -I$(APP_DIR) -I$(MODULE_DIR)/include -I$(SPDK_INC_DIR)

# SPDK libraries of the app: the event framework with the bdev, nvmf, sock,
# accel, iobuf, keyring, vmd and scheduler subsystems, the bdev modules the
# tests use (malloc, error, null, passthru, delay, nvme, aio, and lvol with
# the lvol, blob and blob_bdev libraries for the full-stack stand-in of
# test_nvmf.py; spdk_bdev's own pkg-config file pulls in every bdev module
# SPDK built), posix sockets, the accel error module, the file and linux
# keyrings and the DPDK env.
APP_SPDK_PKGS_WANTED := spdk_event spdk_event_bdev spdk_event_nvmf spdk_event_sock \
	spdk_event_accel spdk_event_iobuf spdk_event_keyring spdk_event_vmd \
	spdk_event_scheduler spdk_bdev_malloc spdk_bdev_error spdk_bdev_null \
	spdk_bdev_passthru spdk_bdev_delay spdk_bdev_nvme spdk_bdev_aio \
	spdk_bdev_lvol spdk_lvol spdk_blob spdk_blob_bdev \
	spdk_sock_posix spdk_accel_error spdk_keyring_file spdk_keyring_linux \
	spdk_env_dpdk spdk_env_dpdk_rpc
APP_SPDK_PKGS := $(call dnv_existing_pkgs,$(APP_SPDK_PKGS_WANTED))
APP_SPDK_PKGS_MISSING := $(call dnv_missing_pkgs,$(APP_SPDK_PKGS_WANTED))

# Recursive: pkg-config runs only when the link recipe runs.
APP_SPDK_LIBS = $(shell $(PKGCONF) --libs $(APP_SPDK_PKGS))
APP_SYS_LIBS = $(shell $(PKGCONF) --libs --static spdk_syslibs)

ifeq ($(WITH_MIRROR),1)
APP_MODULE_LIB := $(MODULE_LIB)
else
APP_MODULE_LIB :=
endif

# Relink when SPDK's archives change.
APP_SPDK_ARCHIVES := $(wildcard $(SPDK_LIB_DIR)/libspdk_*.a)

# ------------------------------------------------------------ flag files

$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/module.cflags,$(CC) $(MODULE_CFLAGS)))
$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/app.cflags,$(CC) $(APP_CFLAGS)))
$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/app.ldflags,$(CC) $(DNV_LDFLAGS) WITH_MIRROR=$(WITH_MIRROR) $(SPDK_DIR) $(APP_SPDK_PKGS)))

# ----------------------------------------------------------------- goals

.PHONY: all module app unit unit-run check-app clean distclean help

ALL_GOALS := $(if $(filter 1,$(WITH_MIRROR)),module) app unit
all: $(ALL_GOALS)

module: $(MODULE_LIB)

app: $(APP_BIN)

unit:
	$(Q)$(MAKE) --no-print-directory -f $(DNV_ROOT)/test/unit/Makefile all

unit-run:
	$(Q)$(MAKE) --no-print-directory -f $(DNV_ROOT)/test/unit/Makefile run

# ----------------------------------------------------------------- rules

$(OBJ_DIR)/module/%.o: $(MODULE_DIR)/%.c $(FLAGS_DIR)/module.cflags
	@mkdir -p $(@D)
	@echo "  CC      module/$*.c"
	$(Q)$(CC) $(MODULE_CFLAGS) $(DNV_DEP_FLAGS) -c $< -o $@

ifeq ($(MODULE_SRCS),)
$(MODULE_LIB):
	@echo "no module sources (module/*.c) in $(MODULE_DIR)"; exit 1
else
$(MODULE_LIB): $(MODULE_OBJS)
	@mkdir -p $(@D)
	@echo "  AR      $(patsubst $(DNV_ROOT)/%,%,$@)"
	$(Q)rm -f $@
	$(Q)$(AR) rcs $@ $(MODULE_OBJS)
endif

$(OBJ_DIR)/app/dnv_tgt/%.o: $(APP_DIR)/%.c $(FLAGS_DIR)/app.cflags
	@mkdir -p $(@D)
	@echo "  CC      app/dnv_tgt/$*.c"
	$(Q)$(CC) $(APP_CFLAGS) $(DNV_DEP_FLAGS) -c $< -o $@

$(APP_BIN): $(APP_OBJS) $(APP_MODULE_LIB) $(FLAGS_DIR)/app.ldflags $(APP_SPDK_ARCHIVES)
	$(dnv_check_spdk)
ifneq ($(APP_SPDK_PKGS_MISSING),)
	@echo "  note: SPDK in $(SPDK_DIR) has no $(APP_SPDK_PKGS_MISSING); linking without"
endif
	@mkdir -p $(@D)
	@echo "  LINK    $(patsubst $(DNV_ROOT)/%,%,$@)$(if $(APP_MODULE_LIB),, (without dnv_mirror))"
	$(Q)$(CC) $(DNV_LDFLAGS) -o $@ $(APP_OBJS) -pthread \
		-Wl,--whole-archive,-Bstatic $(APP_MODULE_LIB) $(APP_SPDK_LIBS) \
		-Wl,--no-whole-archive,-Bdynamic $(APP_SYS_LIBS)

# Checks that dnv_tgt carries the RPCs the tests need: dnvtest's, SPDK's
# bdev/nvmf/malloc/error/lvol ones, and with WITH_MIRROR=1 the module's.
CHECK_APP_RPCS := rpc_dnvtest_io rpc_dnvtest_io_status rpc_dnvtest_load_start \
	rpc_dnvtest_load_stop rpc_dnvtest_load_status rpc_dnvtest_verify rpc_dnvtest_close rpc_dnvtest_read_raw \
	rpc_bdev_malloc_create rpc_bdev_error_create rpc_bdev_error_inject_error \
	rpc_bdev_get_iostat rpc_bdev_nvme_attach_controller rpc_nvmf_create_subsystem \
	rpc_nvmf_subsystem_remove_host rpc_bdev_set_options \
	rpc_bdev_lvol_create_lvstore rpc_bdev_lvol_create rpc_bdev_examine
check-app: $(APP_BIN)
	$(Q)syms="$$(nm $(APP_BIN) | sed -n 's/.* rpc_register_\(.*\)$$/\1/p')"; fail=0; \
	for r in $(CHECK_APP_RPCS); do \
		if ! printf '%s\n' "$$syms" | grep -qx "$$r"; then echo "missing RPC registration: $$r"; fail=1; fi; \
	done; \
	n="$$(printf '%s\n' "$$syms" | grep -c . || true)"; \
	echo "dnv_tgt: $$n RPC registration constructors"; \
	if [ "$(WITH_MIRROR)" = 1 ]; then \
		m="$$(printf '%s\n' "$$syms" | grep -c dnv_mirror || true)"; \
		echo "dnv_tgt: $$m dnv_mirror RPC registration constructors"; \
		if [ "$$m" -eq 0 ]; then echo "no dnv_mirror RPCs in $(APP_BIN)"; fail=1; fi; \
		if ! nm $(APP_BIN) | grep -q ' T dnv_mirror_lease_flag$$'; then \
			echo "dnv_mirror_lease_flag missing from $(APP_BIN)"; fail=1; fi; \
	fi; \
	[ $$fail -eq 0 ] && echo "check-app: ok"

clean:
	rm -rf $(OBJ_DIR) $(LIB_DIR) $(BIN_DIR) $(UT_DIR) $(FLAGS_DIR)
	-@rmdir $(BUILD_DIR) 2>/dev/null || true

distclean: clean

help:
	@sed -n '4,20p' $(DNV_ROOT)/Makefile | sed 's/^# \{0,1\}//'

# --------------------------------------------------------------- mutants
#
# Module mutants, like the model's (mirror-design/model/README.md): each
# breaks one rule of the design through an #ifdef DNV_MUTANT_<NAME> block in
# module/*.c, to show that the VM tests catch a broken mirror
# (test/harness/run_mutants.py runs each against the tests that should).
#
#   make mutants [MUTANTS="no_anchor any_start ..."]   (default: all of them)
#   make clean-mutants
#
# build/mutants/dnv_tgt_<name> is linked like build/bin/dnv_tgt, from
# module/*.c compiled with -DDNV_MUTANT_<NAME> in build/mutants/obj/<name>/,
# the app compiled in build/mutants/obj/app/, and flag files in
# build/mutants/.flags/. Nothing of the normal build (build/obj, build/lib,
# build/bin, build/.flags) is read or written, and without a DNV_MUTANT_*
# define the module sources compile exactly as before.

DNV_MUTANTS_ALL := no_equalize early_ack no_anchor start_retry any_start no_todo_mark \
	no_epoch_drain no_freeze_guard no_exclude_sb equalize_no_todo tombstone_first
MUTANTS ?= $(DNV_MUTANTS_ALL)

MUTANT_ROOT := $(BUILD_DIR)/mutants
MUTANT_OBJ_ROOT := $(MUTANT_ROOT)/obj
MUTANT_FLAGS_DIR := $(MUTANT_ROOT)/.flags
MUTANT_APP_OBJS := $(patsubst $(APP_DIR)/%.c,$(MUTANT_OBJ_ROOT)/app/%.o,$(APP_SRCS))
MUTANT_BINS := $(addprefix $(MUTANT_ROOT)/dnv_tgt_,$(MUTANTS))

# Upper case without a shell (no_anchor -> NO_ANCHOR).
dnv_uc = $(subst a,A,$(subst b,B,$(subst c,C,$(subst d,D,$(subst e,E,$(subst f,F,$(subst g,G,$(subst \
	h,H,$(subst i,I,$(subst j,J,$(subst k,K,$(subst l,L,$(subst m,M,$(subst n,N,$(subst o,O,$(subst \
	p,P,$(subst q,Q,$(subst r,R,$(subst s,S,$(subst t,T,$(subst u,U,$(subst v,V,$(subst w,W,$(subst \
	x,X,$(subst y,Y,$(subst z,Z,$(1)))))))))))))))))))))))))))

$(eval $(call dnv_flags_rule,$(MUTANT_FLAGS_DIR)/module.cflags,$(CC) $(MODULE_CFLAGS)))
$(eval $(call dnv_flags_rule,$(MUTANT_FLAGS_DIR)/app.cflags,$(CC) $(APP_CFLAGS)))
$(eval $(call dnv_flags_rule,$(MUTANT_FLAGS_DIR)/app.ldflags,$(CC) $(DNV_LDFLAGS) $(SPDK_DIR) $(APP_SPDK_PKGS)))

.PHONY: mutants clean-mutants

mutants: $(MUTANT_BINS)
	@echo "mutants in $(patsubst $(DNV_ROOT)/%,%,$(MUTANT_ROOT)): $(notdir $(MUTANT_BINS))"

clean-mutants:
	rm -rf $(MUTANT_ROOT)

ifneq ($(filter-out $(DNV_MUTANTS_ALL),$(MUTANTS)),)
ifneq ($(filter mutants,$(MAKECMDGOALS)),)
$(error unknown mutant(s): $(filter-out $(DNV_MUTANTS_ALL),$(MUTANTS)) (have: $(DNV_MUTANTS_ALL)))
endif
endif

$(MUTANT_OBJ_ROOT)/app/%.o: $(APP_DIR)/%.c $(MUTANT_FLAGS_DIR)/app.cflags
	@mkdir -p $(@D)
	@echo "  CC      app/dnv_tgt/$*.c [mutants]"
	$(Q)$(CC) $(APP_CFLAGS) $(DNV_DEP_FLAGS) -c $< -o $@

# $(call dnv_mutant_rules,<name>,<NAME>): objects, archive and dnv_tgt of one mutant.
define dnv_mutant_rules
MUTANT_OBJS_$(1) := $$(patsubst $$(MODULE_DIR)/%.c,$$(MUTANT_OBJ_ROOT)/$(1)/%.o,$$(MODULE_SRCS))

$$(MUTANT_OBJ_ROOT)/$(1)/%.o: $$(MODULE_DIR)/%.c $$(MUTANT_FLAGS_DIR)/module.cflags
	@mkdir -p $$(@D)
	@echo "  CC      module/$$*.c [mutant $(1)]"
	$$(Q)$$(CC) $$(MODULE_CFLAGS) -DDNV_MUTANT_$(2) $$(DNV_DEP_FLAGS) -c $$< -o $$@

$$(MUTANT_ROOT)/lib/libdnv_mirror_$(1).a: $$(MUTANT_OBJS_$(1))
	@mkdir -p $$(@D)
	@echo "  AR      $$(patsubst $$(DNV_ROOT)/%,%,$$@)"
	$$(Q)rm -f $$@
	$$(Q)$$(AR) rcs $$@ $$(MUTANT_OBJS_$(1))

$$(MUTANT_ROOT)/dnv_tgt_$(1): $$(MUTANT_APP_OBJS) $$(MUTANT_ROOT)/lib/libdnv_mirror_$(1).a \
		$$(MUTANT_FLAGS_DIR)/app.ldflags $$(APP_SPDK_ARCHIVES)
	$$(dnv_check_spdk)
	@mkdir -p $$(@D)
	@echo "  LINK    $$(patsubst $$(DNV_ROOT)/%,%,$$@) (DNV_MUTANT_$(2))"
	$$(Q)$$(CC) $$(DNV_LDFLAGS) -o $$@ $$(MUTANT_APP_OBJS) -pthread \
		-Wl,--whole-archive,-Bstatic $$(MUTANT_ROOT)/lib/libdnv_mirror_$(1).a $$(APP_SPDK_LIBS) \
		-Wl,--no-whole-archive,-Bdynamic $$(APP_SYS_LIBS)
endef

$(foreach mu,$(DNV_MUTANTS_ALL),$(eval $(call dnv_mutant_rules,$(mu),$(call dnv_uc,$(mu)))))

-include $(MODULE_OBJS:.o=.d) $(APP_OBJS:.o=.d)
-include $(MUTANT_APP_OBJS:.o=.d) $(foreach mu,$(DNV_MUTANTS_ALL),$(MUTANT_OBJS_$(mu):.o=.d))
