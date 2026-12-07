# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# spdk_prototype: one build for the blobstore fork (blobstore/spdk), the
# dnv_mirror bdev module (mirror/), the target program dnv_tgt (app/dnv_tgt)
# and SPDK's own programs linked with the fork, against an unmodified, built
# SPDK v26.09 (scripts/bootstrap.sh makes it). Nothing is written into an SPDK
# tree; everything lands in BUILD_DIR. SPDK programs never run on the build
# host, only on a test VM (README.md).
#
#   make [all]         generated RPC header, the fork's libraries (forklib),
#                      the mirror module, dnv_tgt, and spdk_tgt nvmf_tgt
#                      bdevperf bdev_svc esnap linked with the fork, all unit
#                      tests; the stock-header guard and the nm audit run on
#                      the way and fail the build on a finding
#   make unit-run      build and run the fork's three and the mirror's six unit
#                      tests; fails on any failure; prints a summary table
#   make check         after "all": portability, citations, generated-header
#                      checksum, guard and nm audit (each with a negative
#                      control); one of them: make check-portable,
#                      check-citations, check-header, check-guard, check-audit
#   make lint-rpc      SPDK's RPC lints over the fork's schema, CLI, RPC code
#   make mutants       BUILD_DIR/mutants/dnv_tgt_<name>, one per module mutant
#   make stage         all and mutants, then scripts/stage.sh (test stages)
#   make stage-nofork  the WITH_FORK=0 dnv_tgt and a dnv stage around it
#   make check-app     dnv_tgt's RPC registrations and its nm audit
#   make clean         removes what this Makefile made in BUILD_DIR (on its
#                      own: not together with another goal)
#   make help          this text
#   Parts of all: gen forklib module app spdk-progs unit (fork-unit and
#   mirror-unit); also clean-mutants.
#
# Knobs (command line; VARIANT, BUILD_DIR, DEBUG, SAN, UT and MUTANTS are
# never taken from the environment):
#   VARIANT=debug|release  the pair SPDK_DIR + BUILD_DIR: spdk-26.09 + build
#                      (debug, ASan, UBSan; the default) or spdk-26.09-rel +
#                      build-rel
#   SPDK_DIR=, BUILD_DIR=  override VARIANT's pair (mk/dnv.mk checks SPDK_DIR;
#                      SPDK_DIR alone: BUILD_DIR follows the tree's variant)
#   JOBS=N             parallel jobs (default: JOBS of local.env, else the CPU
#                      count, at most 16); -j on the command line wins
#   V=1                full commands (also in SPDK's makes)
#   WERROR=1|0         warnings are errors in our code (default 1)
#   WITH_MIRROR=1|0    0 links dnv_tgt without the module
#   WITH_FORK=1|0      0 links dnv_tgt with SPDK's stock lvol stack, into
#                      BUILD_DIR/nofork/ (diagnosis only, plan 6.8; goals:
#                      all app module mutants check-app)
#   MUTANTS="..."      a subset of the mutants; UT="..." a subset of the tests
#   STAGE_ARGS="..."   more arguments for scripts/stage.sh
#   DEBUG, SAN, EXTRA_CFLAGS, EXTRA_LDFLAGS: see mk/dnv.mk
#
# Outputs (BUILD_DIR): gen/spdk_internal/rpc_autogen.h,
#   forklib/libspdk_{blob,lvol,bdev_lvol}.a, bin/dnv_tgt, lib/libdnv_mirror.a,
#   mutants/dnv_tgt_<name>, spdk/<name>/<name>, fork-unit/<name>/<name>,
#   unit/<name>, nofork/bin/dnv_tgt (WITH_FORK=0), stage-<kind>/ (stage.sh).
#
# The module is compiled against SPDK's installed headers only
# ($(SPDK_DIR)/build/include, mirror/design/DESIGN.md 16); it never sees
# spdk/include or spdk_internal. The app links the module and SPDK with
# --whole-archive so that constructors (SPDK_BDEV_MODULE_REGISTER,
# SPDK_RPC_REGISTER) are kept (spdk-26.09/doc/pkgconfig.md,
# spdk-26.09/test/external_code/hello_world/Makefile). With the fork, the
# folder of the fork's archives comes first on the link path (mk/fork.mk).

DNV_ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))

# make splits a folder path with a blank, and SPDK's build cannot use one: say
# so before anything else fails in a confusing way.
ifneq ($(words $(DNV_ROOT)),1)
$(error the folder path '$(DNV_ROOT)' contains a blank; SPDK cannot be built there: move the repository to a path without blanks)
endif
ifeq ($(wildcard $(DNV_ROOT)/mk/dnv.mk),)
$(error this Makefile does not find its folder ('$(DNV_ROOT)' has no mk/dnv.mk); does the folder path contain a blank? SPDK cannot be built in such a path)
endif

# Parallel by default: -j$(JOBS) unless -j was given. Only in the top make: a
# sub-make shares its parent's job slots (make 4.3 does not show an inherited
# -j at this point, and adding one would start a second pool).
# JOBS: the command line or the environment, else local.env (as the scripts
# read it), else the CPU count, at most 16.
ifndef JOBS
JOBS := $(shell [ -f '$(DNV_ROOT)/local.env' ] && (. '$(DNV_ROOT)/local.env' > /dev/null 2>&1; echo "$${JOBS:-}"))
endif
ifeq ($(strip $(JOBS)),)
JOBS := $(shell n=$$(nproc 2>/dev/null || echo 4); [ "$$n" -gt 16 ] && n=16; echo $$n)
endif
ifneq ($(shell echo '$(JOBS)' | grep -qx '[1-9][0-9]*' && echo ok),ok)
$(error JOBS must be a positive number, not '$(JOBS)')
endif
ifeq ($(MAKELEVEL),0)
ifeq ($(filter -j%,$(MAKEFLAGS)),)
MAKEFLAGS += -j$(JOBS)
endif
endif

# A clean goal runs on its own: goals given together run in parallel (-j
# above), and "make clean all" would delete outputs while they are built.
DNV_CLEAN_GOALS := clean distclean clean-mutants
ifneq ($(filter $(DNV_CLEAN_GOALS),$(MAKECMDGOALS)),)
ifneq ($(filter-out $(DNV_CLEAN_GOALS),$(MAKECMDGOALS)),)
$(error run "make $(filter $(DNV_CLEAN_GOALS),$(MAKECMDGOALS))" on its own, then "make $(filter-out $(DNV_CLEAN_GOALS),$(MAKECMDGOALS))": goals given together run at the same time)
endif
endif

include $(DNV_ROOT)/mk/dnv.mk
include $(DNV_ROOT)/mk/fork.mk

.DEFAULT_GOAL := all

WITH_MIRROR ?= 1
ifeq ($(filter 0 1,$(WITH_MIRROR)),)
$(error WITH_MIRROR must be 1 or 0, not '$(WITH_MIRROR)')
endif

FLAGS_DIR := $(OUT_DIR)/.flags
AUDIT_DIR := $(OUT_DIR)/.audit

ifeq ($(WITH_FORK),1)
# dnv_tgt and the mutants link the fork: its archives come first.
FORK_LDFLAGS := -L$(FORKLIB_DIR)
APP_FORK_DEPS := $(FORKLIB_ARCHIVES)
AUDIT_KIND := fork
else
FORK_LDFLAGS :=
APP_FORK_DEPS :=
AUDIT_KIND := stock
DNV_FORK_ONLY_GOALS := gen forklib spdk-progs fork-unit mirror-unit unit unit-run check check-header \
	check-guard check-audit lint-rpc stage
ifneq ($(filter $(DNV_FORK_ONLY_GOALS),$(MAKECMDGOALS)),)
$(error WITH_FORK=0 builds only dnv_tgt (goals all app module mutants check-app) with SPDK's stock lvol stack, into $(call dnv_rel,$(OUT_DIR)) (plan 6.8); "$(filter $(DNV_FORK_ONLY_GOALS),$(MAKECMDGOALS))" needs WITH_FORK=1)
endif
endif

# ---------------------------------------------------------------- module

MODULE_DIR := $(DNV_ROOT)/mirror/module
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
# the lvol, blob and blob_bdev libraries: the fork's lvol stack, or with
# WITH_FORK=0 SPDK's; spdk_bdev's own pkg-config file pulls in every bdev
# module SPDK built), posix sockets, the accel error module, the file and
# linux keyrings and the DPDK env. A package SPDK did not build (vmd with the
# configure set of scripts/bootstrap.sh) is left out with a note.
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

# Relink when SPDK's archives or the fork's archives change.
APP_SPDK_ARCHIVES := $(wildcard $(SPDK_LIB_DIR)/libspdk_*.a)

# ------------------------------------------------------------ flag files

$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/module.cflags,$(CC) $(MODULE_CFLAGS)))
$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/app.cflags,$(CC) $(APP_CFLAGS)))
$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/app.ldflags,$(CC) $(DNV_LDFLAGS) $(FORK_LDFLAGS) WITH_MIRROR=$(WITH_MIRROR) $(SPDK_DIR) $(APP_SPDK_PKGS)))

# ----------------------------------------------------------------- goals

.PHONY: all gen forklib module app spdk-progs fork-unit mirror-unit unit unit-run \
	check-app check stage stage-nofork clean distclean help

APP_STAMP := $(AUDIT_DIR)/dnv_tgt.ok

ifeq ($(WITH_FORK),1)
ALL_GOALS := gen forklib $(if $(filter 1,$(WITH_MIRROR)),module) app spdk-progs unit
else
ALL_GOALS := $(if $(filter 1,$(WITH_MIRROR)),module) app
endif
all: $(ALL_GOALS)

gen: $(GEN_HDR)

forklib: $(FORKLIB_ARCHIVES)

module: $(MODULE_LIB)

app: $(APP_BIN) $(APP_STAMP)

spdk-progs: $(SPDK_PROG_BINS) $(SPDK_PROG_STAMPS)

# ------------------------------------------------------------ unit tests
#
# The fork's three (built by SPDK's unit-test Makefiles, mk/fork.mk) and the
# mirror's (mirror/test/unit/Makefile, one per mirror/test/unit/*_ut.c).
# UT="name ..." picks some of them.

MIRROR_UTS := $(basename $(notdir $(sort $(wildcard $(DNV_ROOT)/mirror/test/unit/*_ut.c))))
ifneq ($(UT),)
RUN_FORK_UTS := $(filter $(UT),$(FORK_UTS))
RUN_MIRROR_UTS := $(filter $(UT),$(MIRROR_UTS))
ifneq ($(filter-out $(FORK_UTS) $(MIRROR_UTS),$(UT)),)
$(error no such unit test: $(filter-out $(FORK_UTS) $(MIRROR_UTS),$(UT)) (have: $(FORK_UTS) $(MIRROR_UTS)))
endif
else
RUN_FORK_UTS := $(FORK_UTS)
RUN_MIRROR_UTS := $(MIRROR_UTS)
endif

# The recorded results (plan 1.5): the number of CUnit tests each program
# must run and pass, or "ok" for a program that prints "all ok". A program
# without an entry only has to pass. Change a number only when tests were
# added or removed on purpose.
UNIT_EXPECT_blob_ut := 805
UNIT_EXPECT_lvol_ut := 55
UNIT_EXPECT_vbdev_lvol_ut := 58
UNIT_EXPECT_format_ut := 22
UNIT_EXPECT_io_ut := 16
UNIT_EXPECT_concurrency_ut := 13
UNIT_EXPECT_dnvtest_ut := 12
UNIT_EXPECT_owner_ut := ok
UNIT_EXPECT_fill_ut := ok
unit_expect = $(or $(UNIT_EXPECT_$(1)),any)
UT_TIMEOUT ?= 600

# $(MAKE) must appear literally in the recipe line, or the sub-make gets no
# jobserver (make recognizes recursive lines by it).
MIRROR_UNIT_ARGS = --no-print-directory -f $(DNV_ROOT)/mirror/test/unit/Makefile \
	VARIANT=$(DNV_VARIANT) SPDK_DIR=$(SPDK_DIR) BUILD_DIR=$(BUILD_DIR) UT="$(RUN_MIRROR_UTS)"

fork-unit: $(foreach u,$(RUN_FORK_UTS),$(BUILD_DIR)/fork-unit/$(u)/$(u) $(BUILD_DIR)/fork-unit/$(u)/.guard.ok)

mirror-unit:
ifneq ($(RUN_MIRROR_UTS),)
	$(Q)$(MAKE) $(MIRROR_UNIT_ARGS) all
endif

unit: fork-unit mirror-unit

# Runs in BUILD_DIR, so that the paths it prints are relative to it.
unit-run: unit
	$(Q)cd $(BUILD_DIR) && bash $(DNV_ROOT)/mk/unit-run.sh --logs unit-logs --timeout $(UT_TIMEOUT) \
		--title "unit tests, $(DNV_VARIANT) (SPDK_DIR=$(call dnv_rel,$(SPDK_DIR)), BUILD_DIR=$(call dnv_rel,$(BUILD_DIR)))" \
		$(foreach u,$(RUN_FORK_UTS),$(u)=fork-unit/$(u)/$(u)=$(call unit_expect,$(u))) \
		$(foreach u,$(RUN_MIRROR_UTS),$(u)=$(patsubst $(BUILD_DIR)/%,%,$(UT_DIR))/$(u)=$(call unit_expect,$(u)))

# ----------------------------------------------------------------- rules

$(OBJ_DIR)/module/%.o: $(MODULE_DIR)/%.c $(FLAGS_DIR)/module.cflags
	@mkdir -p $(@D)
	@echo "  CC      mirror/module/$*.c"
	$(Q)$(CC) $(MODULE_CFLAGS) $(DNV_DEP_FLAGS) -c $< -o $@

ifeq ($(MODULE_SRCS),)
$(MODULE_LIB):
	@echo "no module sources (mirror/module/*.c) in $(MODULE_DIR)"; exit 1
else
$(MODULE_LIB): $(MODULE_OBJS)
	@mkdir -p $(@D)
	@echo "  AR      $(call dnv_rel,$@)"
	$(Q)rm -f $@
	$(Q)$(AR) rcs $@ $(MODULE_OBJS)
endif

$(OBJ_DIR)/app/dnv_tgt/%.o: $(APP_DIR)/%.c $(FLAGS_DIR)/app.cflags
	@mkdir -p $(@D)
	@echo "  CC      app/dnv_tgt/$*.c"
	$(Q)$(CC) $(APP_CFLAGS) $(DNV_DEP_FLAGS) -c $< -o $@

$(APP_BIN): $(APP_OBJS) $(APP_MODULE_LIB) $(FLAGS_DIR)/app.ldflags $(APP_SPDK_ARCHIVES) $(APP_FORK_DEPS)
	$(dnv_check_spdk)
ifneq ($(APP_SPDK_PKGS_MISSING),)
	@echo "  note: SPDK in $(call dnv_rel,$(SPDK_DIR)) has no $(APP_SPDK_PKGS_MISSING); linking without"
endif
	@mkdir -p $(@D)
	@echo "  LINK    $(call dnv_rel,$@)$(if $(APP_MODULE_LIB),, (without dnv_mirror))$(if $(FORK_LDFLAGS),, (stock lvol))"
	$(Q)$(DNV_LINK_LOCK) $(CC) $(FORK_LDFLAGS) $(DNV_LDFLAGS) -o $@ $(APP_OBJS) -pthread \
		-Wl,--whole-archive,-Bstatic $(APP_MODULE_LIB) $(APP_SPDK_LIBS) \
		-Wl,--no-whole-archive,-Bdynamic $(APP_SYS_LIBS)

# Checks that dnv_tgt carries the RPCs the tests need: dnvtest's, SPDK's
# bdev/nvmf/malloc/error/lvol ones, with WITH_MIRROR=1 the module's (14), and
# the fork's three new lvol RPCs (none of them with WITH_FORK=0); then the nm
# audit: the fork's lvol stack (or with WITH_FORK=0 the stock one). The total
# number of RPCs is printed, not checked (it depends on SPDK's configuration).
CHECK_APP_RPCS := rpc_dnvtest_io rpc_dnvtest_io_status rpc_dnvtest_load_start \
	rpc_dnvtest_load_stop rpc_dnvtest_load_status rpc_dnvtest_verify rpc_dnvtest_close rpc_dnvtest_read_raw \
	rpc_bdev_malloc_create rpc_bdev_error_create rpc_bdev_error_inject_error \
	rpc_bdev_get_iostat rpc_bdev_nvme_attach_controller rpc_nvmf_create_subsystem \
	rpc_nvmf_subsystem_remove_host rpc_bdev_set_options \
	rpc_bdev_lvol_create_lvstore rpc_bdev_lvol_create rpc_bdev_examine
CHECK_APP_FORK_RPCS := rpc_bdev_lvol_set_options rpc_bdev_lvol_load_lvstore rpc_bdev_lvol_unload_lvstore
CHECK_APP_MIRROR_RPCS := 14

# $(call dnv_check_app,<binary>)
define dnv_check_app
	$(Q)bin='$(1)'; name='$(call dnv_rel,$(1))'; \
	syms="$$(nm "$$bin" | sed -n 's/.* rpc_register_\(.*\)$$/\1/p')"; fail=0; \
	has() { printf '%s\n' "$$syms" | grep -qx "$$1"; }; \
	for r in $(CHECK_APP_RPCS); do has "$$r" || { echo "missing RPC registration: $$r"; fail=1; }; done; \
	echo "$$name: $$(printf '%s\n' "$$syms" | grep -c . || true) RPC registration constructors"; \
	fork=""; for r in $(CHECK_APP_FORK_RPCS); do if has "$$r"; then fork="$$fork $$r"; fi; done; \
	if [ "$(WITH_FORK)" = 1 ]; then \
		for r in $(CHECK_APP_FORK_RPCS); do has "$$r" || { echo "missing the fork's RPC registration: $$r"; fail=1; }; done; \
		echo "$$name: the fork's RPC registration constructors:$$fork"; \
	elif [ -n "$$fork" ]; then \
		echo "the fork's RPC registrations in a stock-lvol dnv_tgt:$$fork"; fail=1; \
	fi; \
	if [ "$(WITH_MIRROR)" = 1 ]; then \
		m="$$(printf '%s\n' "$$syms" | grep -c dnv_mirror || true)"; \
		echo "$$name: $$m dnv_mirror RPC registration constructors"; \
		if [ "$$m" -ne $(CHECK_APP_MIRROR_RPCS) ]; then echo "expected $(CHECK_APP_MIRROR_RPCS) dnv_mirror RPCs"; fail=1; fi; \
		if ! nm "$$bin" | grep -q ' T dnv_mirror_lease_flag$$'; then \
			echo "dnv_mirror_lease_flag missing from $$name"; fail=1; fi; \
	fi; \
	[ $$fail -eq 0 ] && echo "check-app: ok"
	$(Q)cd $(BUILD_DIR) && $(NM_AUDIT) $(AUDIT_KIND) $(patsubst $(BUILD_DIR)/%,%,$(1))
endef

$(APP_STAMP): $(APP_BIN) $(NM_AUDIT_SH)
	$(call dnv_check_app,$(APP_BIN))
	@mkdir -p $(@D)
	$(Q)touch $@

check-app: $(APP_BIN)
	$(call dnv_check_app,$(APP_BIN))

# ---------------------------------------------------------------- checks
#
# make check: the static checks of plan 5.12 and 9 (check 4), after a build,
# one after the other. Each part is also a target of its own (check-portable,
# check-citations, check-header, check-guard, check-audit). A check that
# could pass by seeing nothing has a negative control.

CHECK_DIR := $(BUILD_DIR)/check
CHECK_PARTS := check-portable check-citations check-header check-guard check-audit
.PHONY: $(CHECK_PARTS)

define dnv_check_portable
	@echo "== portability (plan 7.6)"
	$(Q)if [ -f '$(DNV_ROOT)/scripts/check_portable.py' ]; then \
		mkdir -p '$(CHECK_DIR)/portable-tmp' && cd '$(DNV_ROOT)' && \
		if TMPDIR='$(CHECK_DIR)/portable-tmp' python3 -B scripts/check_portable.py --self-test \
			> '$(CHECK_DIR)/portable-selftest.log' 2>&1; then \
			tail -n 1 '$(CHECK_DIR)/portable-selftest.log'; \
		else cat '$(CHECK_DIR)/portable-selftest.log'; echo "check_portable --self-test FAILED"; exit 1; fi && \
		python3 -B scripts/check_portable.py; \
	else echo "skipped: scripts/check_portable.py does not exist (yet)"; fi
endef

define dnv_check_citations
	@echo "== citations: mirror/design/CITATIONS.md against $(call dnv_rel,$(SPDK_DIR))"
	$(Q)python3 -B $(DNV_ROOT)/mirror/design/tools/check_citations.py --spdk '$(SPDK_DIR)'
endef

define dnv_check_header
	@echo "== generated RPC header: regenerated, SHA-256 against RPC_AUTOGEN_SHA256"
	$(call fork_gen_header,$(CHECK_DIR)/gen/rpc_autogen.h)
	$(Q)cmp '$(CHECK_DIR)/gen/rpc_autogen.h' '$(GEN_HDR)' && \
		echo "$(call dnv_rel,$(GEN_HDR)): SHA-256 $(RPC_AUTOGEN_SHA256), regenerated identically"
endef

define dnv_check_guard
	@echo "== guard: no stock copy of a fork file (plan 5.6)"
	$(Q)python3 -B $(FORK_GUARD) --spdk '$(SPDK_DIR)' --fork '$(FORK)' --label "fork objects" $(FORK_GUARD_ARGS)
	$(Q)for d in $(foreach p,$(SPDK_PROGS),$(BUILD_DIR)/spdk/$(p)) $(foreach u,$(FORK_UTS),$(BUILD_DIR)/fork-unit/$(u)); do \
		python3 -B $(FORK_GUARD) --spdk '$(SPDK_DIR)' --fork '$(FORK)' --label "$$(basename $$d)" $$d/*.d || exit 1; done
	$(Q)python3 -B $(FORK_GUARD) --spdk '$(SPDK_DIR)' --fork '$(FORK)' --label "mirror module, dnv_tgt, mirror unit tests" \
		$$(find '$(OBJ_DIR)/module' '$(OBJ_DIR)/app' '$(UT_DIR)/obj' -name '*.d' 2>/dev/null | sort)
	@echo "== guard, negative control: SPDK's own lib/blob/zeroes.c, compiled in place, must be refused"
	@mkdir -p $(CHECK_DIR)/guard-negative
	$(Q)cd '$(SPDK_DIR)/lib/blob' && $(FORK_CC_LINE) -MMD -MP -MF '$(CHECK_DIR)/guard-negative/zeroes.d' \
		-c zeroes.c -o '$(CHECK_DIR)/guard-negative/zeroes.o'
	$(Q)python3 -B $(FORK_GUARD) --spdk '$(SPDK_DIR)' --fork '$(FORK)' --label "negative control" \
		-C '$(SPDK_DIR)/lib/blob' '$(CHECK_DIR)/guard-negative/zeroes.d'; rc=$$?; \
	if [ $$rc -eq 1 ]; then echo "the guard fires, as it must"; \
	else echo "error: the guard did not fire on a stock lib/blob file (exit $$rc)"; exit 1; fi
endef

define dnv_check_audit
	@echo "== nm audit (plan 5.9)"
	$(Q)cd $(BUILD_DIR) && $(NM_AUDIT) fork bin/dnv_tgt $(foreach p,$(SPDK_PROGS),spdk/$(p)/$(p)) \
		$$(ls mutants/dnv_tgt_* 2>/dev/null)
	$(Q)cd $(BUILD_DIR) && if [ -f nofork/bin/dnv_tgt ]; then $(NM_AUDIT) stock nofork/bin/dnv_tgt; fi
	@echo "== nm audit, negative control: SPDK's own spdk_tgt is stock"
	$(Q)cd '$(DNV_ROOT)' && $(NM_AUDIT) stock '$(call dnv_rel,$(SPDK_DIR))/build/bin/spdk_tgt'
	$(Q)if cd '$(DNV_ROOT)' && $(NM_AUDIT) fork '$(call dnv_rel,$(SPDK_DIR))/build/bin/spdk_tgt'; then \
		echo "error: the audit took SPDK's stock spdk_tgt for a fork build"; exit 1; \
	else echo "the audit refuses it as a fork build, as it must"; fi
endef

check: all
	$(dnv_check_portable)
	$(dnv_check_citations)
	$(dnv_check_header)
	$(dnv_check_guard)
	$(dnv_check_audit)
	@echo "make check: all checks passed"

check-portable:
	$(dnv_check_portable)
check-citations:
	$(dnv_check_citations)
check-header: $(GEN_HDR)
	$(dnv_check_header)
check-guard: all
	$(dnv_check_guard)
check-audit: all
	$(dnv_check_audit)

# --------------------------------------------------------------- mutants
#
# Module mutants, like the model's (mirror/design/model/README.md): each
# breaks one rule of the design through an #ifdef DNV_MUTANT_<NAME> block in
# mirror/module/*.c, to show that the VM tests catch a broken mirror
# (mirror/test/harness/run_mutants.py runs each against the tests that should).
#
#   make mutants [MUTANTS="no_anchor any_start ..."]   (default: all of them)
#   make clean-mutants
#
# BUILD_DIR/mutants/dnv_tgt_<name> is linked like BUILD_DIR/bin/dnv_tgt (with
# the fork, and audited), from mirror/module/*.c compiled with
# -DDNV_MUTANT_<NAME> in mutants-build/obj/<name>/, the app compiled in
# mutants-build/obj/app/, and flag files in mutants-build/.flags/; mutants/
# holds the binaries and nothing else (the stage copies it). Nothing of the
# normal build (obj, lib, bin, .flags) is read or written, and without a
# DNV_MUTANT_* define the module sources compile exactly as before. With
# WITH_FORK=0 they go to BUILD_DIR/nofork/mutants/.

DNV_MUTANTS_ALL := no_equalize early_ack no_anchor start_retry any_start no_todo_mark \
	no_epoch_drain no_freeze_guard no_exclude_sb equalize_no_todo tombstone_first
MUTANTS ?= $(DNV_MUTANTS_ALL)

MUTANT_ROOT := $(OUT_DIR)/mutants
MUTANT_BUILD := $(OUT_DIR)/mutants-build
MUTANT_OBJ_ROOT := $(MUTANT_BUILD)/obj
MUTANT_LIB_DIR := $(MUTANT_BUILD)/lib
MUTANT_FLAGS_DIR := $(MUTANT_BUILD)/.flags
MUTANT_APP_OBJS := $(patsubst $(APP_DIR)/%.c,$(MUTANT_OBJ_ROOT)/app/%.o,$(APP_SRCS))
MUTANT_BINS := $(addprefix $(MUTANT_ROOT)/dnv_tgt_,$(MUTANTS))
MUTANT_STAMPS := $(addprefix $(AUDIT_DIR)/mutants/dnv_tgt_,$(addsuffix .ok,$(MUTANTS)))

# Upper case without a shell (no_anchor -> NO_ANCHOR).
dnv_uc = $(subst a,A,$(subst b,B,$(subst c,C,$(subst d,D,$(subst e,E,$(subst f,F,$(subst g,G,$(subst \
	h,H,$(subst i,I,$(subst j,J,$(subst k,K,$(subst l,L,$(subst m,M,$(subst n,N,$(subst o,O,$(subst \
	p,P,$(subst q,Q,$(subst r,R,$(subst s,S,$(subst t,T,$(subst u,U,$(subst v,V,$(subst w,W,$(subst \
	x,X,$(subst y,Y,$(subst z,Z,$(1)))))))))))))))))))))))))))

$(eval $(call dnv_flags_rule,$(MUTANT_FLAGS_DIR)/module.cflags,$(CC) $(MODULE_CFLAGS)))
$(eval $(call dnv_flags_rule,$(MUTANT_FLAGS_DIR)/app.cflags,$(CC) $(APP_CFLAGS)))
$(eval $(call dnv_flags_rule,$(MUTANT_FLAGS_DIR)/app.ldflags,$(CC) $(DNV_LDFLAGS) $(FORK_LDFLAGS) $(SPDK_DIR) $(APP_SPDK_PKGS)))

.PHONY: mutants clean-mutants

mutants: $(MUTANT_BINS) $(MUTANT_STAMPS)
	@echo "mutants in $(call dnv_rel,$(MUTANT_ROOT)): $(notdir $(MUTANT_BINS))"

clean-mutants:
	@if [ -e '$(BUILD_DIR)' ] && [ ! -f '$(DNV_BUILD_MARKER)' ]; then \
		echo "refusing to clean BUILD_DIR=$(BUILD_DIR): it has no .dnv-build-dir (see make clean)"; exit 1; fi
	rm -rf $(MUTANT_ROOT) $(MUTANT_BUILD) $(AUDIT_DIR)/mutants

ifneq ($(filter-out $(DNV_MUTANTS_ALL),$(MUTANTS)),)
ifneq ($(filter mutants stage,$(MAKECMDGOALS)),)
$(error unknown mutant(s): $(filter-out $(DNV_MUTANTS_ALL),$(MUTANTS)) (have: $(DNV_MUTANTS_ALL)))
endif
endif

$(MUTANT_OBJ_ROOT)/app/%.o: $(APP_DIR)/%.c $(MUTANT_FLAGS_DIR)/app.cflags
	@mkdir -p $(@D)
	@echo "  CC      app/dnv_tgt/$*.c [mutants]"
	$(Q)$(CC) $(APP_CFLAGS) $(DNV_DEP_FLAGS) -c $< -o $@

# $(call dnv_mutant_rules,<name>,<NAME>): objects, archive, dnv_tgt and audit of one mutant.
define dnv_mutant_rules
MUTANT_OBJS_$(1) := $$(patsubst $$(MODULE_DIR)/%.c,$$(MUTANT_OBJ_ROOT)/$(1)/%.o,$$(MODULE_SRCS))

$$(MUTANT_OBJ_ROOT)/$(1)/%.o: $$(MODULE_DIR)/%.c $$(MUTANT_FLAGS_DIR)/module.cflags
	@mkdir -p $$(@D)
	@echo "  CC      mirror/module/$$*.c [mutant $(1)]"
	$$(Q)$$(CC) $$(MODULE_CFLAGS) -DDNV_MUTANT_$(2) $$(DNV_DEP_FLAGS) -c $$< -o $$@

$$(MUTANT_LIB_DIR)/libdnv_mirror_$(1).a: $$(MUTANT_OBJS_$(1))
	@mkdir -p $$(@D)
	@echo "  AR      $$(call dnv_rel,$$@)"
	$$(Q)rm -f $$@
	$$(Q)$$(AR) rcs $$@ $$(MUTANT_OBJS_$(1))

$$(MUTANT_ROOT)/dnv_tgt_$(1): $$(MUTANT_APP_OBJS) $$(MUTANT_LIB_DIR)/libdnv_mirror_$(1).a \
		$$(MUTANT_FLAGS_DIR)/app.ldflags $$(APP_SPDK_ARCHIVES) $$(APP_FORK_DEPS)
	$$(dnv_check_spdk)
	@mkdir -p $$(@D)
	@echo "  LINK    $$(call dnv_rel,$$@) (DNV_MUTANT_$(2))"
	$$(Q)$$(DNV_LINK_LOCK) $$(CC) $$(FORK_LDFLAGS) $$(DNV_LDFLAGS) -o $$@ $$(MUTANT_APP_OBJS) -pthread \
		-Wl,--whole-archive,-Bstatic $$(MUTANT_LIB_DIR)/libdnv_mirror_$(1).a $$(APP_SPDK_LIBS) \
		-Wl,--no-whole-archive,-Bdynamic $$(APP_SYS_LIBS)

$$(AUDIT_DIR)/mutants/dnv_tgt_$(1).ok: $$(MUTANT_ROOT)/dnv_tgt_$(1) $$(NM_AUDIT_SH)
	$$(Q)cd $$(BUILD_DIR) && $$(NM_AUDIT) $$(AUDIT_KIND) $$(patsubst $$(BUILD_DIR)/%,%,$$<)
	@mkdir -p $$(@D)
	$$(Q)touch $$@
endef

$(foreach mu,$(DNV_MUTANTS_ALL),$(eval $(call dnv_mutant_rules,$(mu),$(call dnv_uc,$(mu)))))

# ----------------------------------------------------------------- stage
#
# The test stages (plan 6.4) are assembled by scripts/stage.sh from SPDK_DIR,
# the fork and BUILD_DIR; they land in BUILD_DIR/stage-<kind>/.

STAGE_SH := $(DNV_ROOT)/scripts/stage.sh
ifneq ($(filter stage stage-nofork,$(MAKECMDGOALS)),)
ifeq ($(wildcard $(STAGE_SH)),)
$(error make stage needs scripts/stage.sh, which does not exist (yet))
endif
endif

stage: all mutants
	$(Q)bash '$(STAGE_SH)' --variant $(DNV_VARIANT) --spdk-dir '$(SPDK_DIR)' --build-dir '$(BUILD_DIR)' $(STAGE_ARGS)

# A dnv stage around the WITH_FORK=0 dnv_tgt (stock lvol), for the diagnosis
# re-runs of plan 6.8; the rest of the stage comes from the normal build.
stage-nofork: all
	$(Q)$(MAKE) --no-print-directory -f $(DNV_ROOT)/Makefile WITH_FORK=0 VARIANT=$(DNV_VARIANT) \
		SPDK_DIR='$(SPDK_DIR)' BUILD_DIR='$(BUILD_DIR)' all
	$(Q)bash '$(STAGE_SH)' --variant $(DNV_VARIANT) --spdk-dir '$(SPDK_DIR)' --build-dir '$(BUILD_DIR)' \
		--kinds dnv --dnv-tgt '$(BUILD_DIR)/nofork/bin/dnv_tgt' --dnv-tgt-expect stock \
		--name stage-dnv-nofork $(STAGE_ARGS)

# ----------------------------------------------------------------- clean
#
# Removes only what this Makefile (and scripts/stage.sh) made in BUILD_DIR,
# never an SPDK tree, and only from a folder a build marked as its own
# (.dnv-build-dir, written by every build). Refused besides: the root folder,
# this folder or a folder above it, a folder that looks like an SPDK tree or
# a source tree, and a clean that would remove files git tracks here. (mk/dnv.mk
# refuses a BUILD_DIR inside SPDK_DIR or the fork, or one that holds either.)

DNV_CLEAN_ITEMS := obj lib bin unit unit-logs gen fork forklib spdk fork-unit mutants mutants-build nofork \
	lint-rpc check .flags .audit .link.lock

clean:
	$(Q)b='$(BUILD_DIR)'; b="$${b%/}"; \
	refuse() { echo "refusing to clean BUILD_DIR=$(BUILD_DIR): $$*"; exit 1; }; \
	[ -n "$$b" ] || refuse "the root folder"; \
	case '$(DNV_ROOT)/' in "$$b"/*) refuse "it is this folder or holds it" ;; esac; \
	for f in mk/config.mk .git Makefile configure; do \
		if [ -e "$$b/$$f" ]; then refuse "it has $$f"; fi; done; \
	if [ ! -e "$$b" ]; then echo "  CLEAN   $(call dnv_rel,$(BUILD_DIR)) (does not exist)"; exit 0; fi; \
	[ -f "$$b/.dnv-build-dir" ] || refuse "it has no .dnv-build-dir, the mark every build writes into its" \
		"output folder (run make once, or remove the folder yourself)"; \
	case "$$b/" in '$(DNV_ROOT)'/*) \
		t="$$(cd '$(DNV_ROOT)' && git ls-files -- $(addprefix "$$b"/,$(DNV_CLEAN_ITEMS) 'stage-*') 2> /dev/null | head -3)"; \
		[ -z "$$t" ] || refuse "it would remove files git tracks:" $$t ;; \
	esac; \
	echo "  CLEAN   $(call dnv_rel,$(BUILD_DIR))"; \
	rm -rf $(addprefix "$$b"/,$(DNV_CLEAN_ITEMS)) "$$b"/stage-*; \
	if [ "$$(ls -A "$$b")" = .dnv-build-dir ]; then rm -f "$$b/.dnv-build-dir"; rmdir "$$b"; fi

distclean: clean

help:
	@sed -n '4,/^[^#]/{/^#/p}' $(DNV_ROOT)/Makefile | sed 's/^# \{0,1\}//'

-include $(MODULE_OBJS:.o=.d) $(APP_OBJS:.o=.d)
-include $(MUTANT_APP_OBJS:.o=.d) $(foreach mu,$(DNV_MUTANTS_ALL),$(MUTANT_OBJS_$(mu):.o=.d))
