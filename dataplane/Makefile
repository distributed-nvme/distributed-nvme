# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# dataplane: one build for the blobstore fork (blobstore/spdk), the
# dnv_mirror bdev module (mirror/) and dnv's other bdev modules
# (DNV_NEW_MODULES), the target program dnv_tgt (app/dnv_tgt) in its test
# and product builds, and SPDK's own programs linked with the fork, against
# an unmodified, built SPDK v26.09 (scripts/bootstrap.sh makes it). Nothing
# is written into an SPDK tree; everything lands in BUILD_DIR.
# SPDK programs never run on the build host, only on a test VM (README.md).
#
#   make [all]         generated RPC header, the fork's libraries (forklib),
#                      the mirror module and the other modules
#                      (DNV_NEW_MODULES), both dnv_tgt builds (app, product),
#                      and spdk_tgt nvmf_tgt bdevperf bdev_svc esnap linked
#                      with the fork, all unit tests; the stock-header guard
#                      and the nm audits run on the way and fail the build on
#                      a finding
#   make product       the product dnv_tgt, BUILD_DIR/product/bin/dnv_tgt:
#                      app/dnv_tgt without dnvtest's test RPCs, every dnv
#                      module and an explicit list of SPDK libraries (no bdev
#                      module besides nvme, aio and the fork's lvol); its
#                      audit (scripts/nm-audit.sh product) runs on the way
#   make unit-run      build and run the fork's three, the mirror's nine and
#                      the other modules' unit tests; fails on any failure;
#                      prints a summary table
#   make check         after "all": portability, citations, the mirror's
#                      model, generated-header checksum, third-party notices,
#                      guard, nm audit and product audit (the model, the guard
#                      and the audits each with a negative control); one of
#                      them: make check-portable, check-citations,
#                      check-model, check-header, check-notices, check-guard,
#                      check-audit, check-product
#   make check-model   the mirror's model (mirror/design/model/sbmodel.py) on
#                      the three configurations that finish below its state
#                      limit, and the mutant any-start, which it must catch;
#                      needs Python 3 alone, no SPDK tree
#   make notices       writes THIRD_PARTY_NOTICES, the tracked notices of the
#                      code dnv_tgt links statically, from SPDK_DIR's license
#                      files and the copyright notices of the product's
#                      SPDK and DPDK sources (scripts/gen-notices.sh); the
#                      one goal that writes a tracked file
#   make lint-rpc      SPDK's RPC lints over the fork's schema, CLI, RPC code
#   make mutants       BUILD_DIR/mutants/dnv_tgt_<name>, one per module mutant
#   make mutant-hydrate-race  the hydrate-race mutant: blob_ut against a patched
#                      copy of the fork (scripts/mutant-hydrate-race.sh), by hand
#   make pb            the lab's Python message classes, build/pb/schema_pb2.py
#                      (always build/, whatever VARIANT and BUILD_DIR say),
#                      from the repository's pb/schema.proto by /usr/bin/protoc
#                      (apt's 3.21, for the python3-protobuf 3.21 runtime of
#                      the build host and the lane); needs no SPDK tree
#   make agents        the Go programs of the repository: dnv-agent and its
#                      test build dnv-agent-test (-tags dnvtest), built from
#                      the repository root with CGO_ENABLED=0 into
#                      BUILD_DIR/go/; needs Go, no SPDK tree
#   make pyunit        pb, then the Python unit tests of the lab
#                      (lab/tests/unit) and of the performance kit
#                      (perf/tests/unit); needs no SPDK tree
#   make stage         all, mutants, pb and agents, then scripts/stage.sh (test
#                      stages; the dnv stage also holds the product dnv_tgt,
#                      the Go agents, the role start-up configs of the
#                      repository's deploy/dnv/ and the Python classes)
#   make stage-nofork  the WITH_FORK=0 dnv_tgt and a dnv stage around it
#   make check-app     the test dnv_tgt's RPC registrations and its nm audit
#   make check-product the product's audit and its negative controls
#   make clean         removes what this Makefile made in BUILD_DIR (on its
#                      own: not together with another goal)
#   make help          this text
#   Parts of all: gen forklib module module-<m> app product spdk-progs unit
#   (fork-unit, mirror-unit, <m>-unit), <m> each of DNV_NEW_MODULES (dnv's
#   bdev modules besides the mirror); also clean-mutants.
#
# The goals pb, agents and pyunit (and stage, through them) read inputs from
# dnv's repository around this folder (README.md, rule 6): its Go module (the
# programs dnv-agent and dnv-agent-test) and pb/schema.proto. Without the
# repository they stop with a message.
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
#   WITH_MIRROR=1|0    0 links the test dnv_tgt without the module (the
#                      product always has it)
#   WITH_FORK=1|0      0 links the test dnv_tgt with SPDK's stock lvol stack, into
#                      BUILD_DIR/nofork/ (diagnosis only; goals:
#                      all app module mutants check-app)
#   MUTANTS="..."      a subset of the mutants; UT="..." a subset of the tests
#   STAGE_ARGS="..."   more arguments for scripts/stage.sh
#   PB_PROTOC=FILE     the protoc of make pb (default /usr/bin/protoc; it must
#                      say "libprotoc 3.21.")
#   GO=PROG            the go command of make agents (default go, from PATH)
#   DEBUG, SAN, EXTRA_CFLAGS, EXTRA_LDFLAGS: see mk/dnv.mk
#
# Outputs (BUILD_DIR): gen/spdk_internal/rpc_autogen.h,
#   forklib/libspdk_{blob,lvol,bdev_lvol}.a, bin/dnv_tgt (the test build),
#   product/bin/dnv_tgt (the product build), lib/libdnv_mirror.a,
#   lib/libdnv_<m>.a,
#   mutants/dnv_tgt_<name>, spdk/<name>/<name>, fork-unit/<name>/<name>,
#   unit/<name>, nofork/bin/dnv_tgt (WITH_FORK=0), go/dnv-agent and
#   go/dnv-agent-test (agents), stage-<kind>/ (stage.sh); and, whatever
#   BUILD_DIR says, build/pb/schema_pb2.py (pb).
#
# The modules are compiled against SPDK's installed headers only
# ($(SPDK_DIR)/build/include, mirror/design/DESIGN.md 16); they never see
# spdk/include or spdk_internal. The app links the modules and SPDK with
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

# Goals of this file that need no SPDK tree (pb, agents, pyunit: below;
# check-model). With only these on the command line, or these and
# mk/dnv.mk's own such goals (DNV_NO_SPDK_GOALS there), the tree is not
# checked, so that the Python unit tests and the mirror's model run on a
# machine without SPDK.
DNV_PY_GOALS := pb agents pyunit
ifneq ($(MAKECMDGOALS),)
ifeq ($(filter-out $(DNV_PY_GOALS) clean distclean clean-mutants help check-portable check-model,$(MAKECMDGOALS)),)
DNV_SKIP_SPDK_CHECK := 1
endif
endif

include $(DNV_ROOT)/mk/dnv.mk
include $(DNV_ROOT)/mk/fork.mk

.DEFAULT_GOAL := all

WITH_MIRROR ?= 1
ifeq ($(filter 0 1,$(WITH_MIRROR)),)
$(error WITH_MIRROR must be 1 or 0, not '$(WITH_MIRROR)')
endif

# dnv's bdev modules besides the mirror; a module joins the list in the commit
# that adds its first source (section "other modules" below).
DNV_NEW_MODULES := concat gate stripe blk4k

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
DNV_FORK_ONLY_GOALS := gen forklib product spdk-progs fork-unit mirror-unit unit unit-run check check-header \
	check-guard check-audit check-product lint-rpc stage $(addsuffix -unit,$(DNV_NEW_MODULES))
ifneq ($(filter $(DNV_FORK_ONLY_GOALS),$(MAKECMDGOALS)),)
$(error WITH_FORK=0 builds only dnv_tgt (goals all app module mutants check-app) with SPDK's stock lvol stack, into $(call dnv_rel,$(OUT_DIR)), for diagnosis only; "$(filter $(DNV_FORK_ONLY_GOALS),$(MAKECMDGOALS))" needs WITH_FORK=1)
endif
endif

# ---------------------------------------------------------------- module

MODULE_DIR := $(DNV_ROOT)/mirror/module
MODULE_SRCS := $(sort $(wildcard $(MODULE_DIR)/*.c))
MODULE_OBJS := $(patsubst $(MODULE_DIR)/%.c,$(OBJ_DIR)/module/%.o,$(MODULE_SRCS))
MODULE_LIB := $(LIB_DIR)/libdnv_mirror.a
MODULE_CFLAGS := $(DNV_CFLAGS) -I$(MODULE_DIR) -I$(SPDK_INC_DIR)

# --------------------------------------------------------- other modules
#
# dnv's bdev modules besides the mirror (DNV_NEW_MODULES), each built like
# the mirror: <m>/module/*.c compiled against SPDK's installed headers only,
# plus the module's own folder, its public headers (<m>/module/include/) and
# those of the modules it calls (MOD_EXTRA_INC_<m>). Objects in OBJ_DIR/<m>/,
# flags in FLAGS_DIR/<m>.cflags, the archive LIB_DIR/libdnv_<m>.a ("make
# module-<m>"), linked into dnv_tgt and into every mutant with
# --whole-archive. Such a module registers no examine callback: every
# registered module's examine_config runs on each bdev that may be examined,
# and dnv_tgt's default is auto-examine on (F-suite cases use it).

# The gate reads the mirror's lease flag (mirror/module/include/dnv_mirror.h).
MOD_EXTRA_INC_gate := -I$(MODULE_DIR)/include

# A module's name is part of C names (rpc_dnv_<m>_*, DNV_MUTANT_<M>_*) and of
# folder, flag-file and archive names beside the mirror's: lower-case letters
# and digits, and none of the build's own names.
$(foreach m,$(DNV_NEW_MODULES),$(if $(filter module app unit mirror,$(m))$(shell printf '%s' '$(m)' | \
	grep -qx '[a-z][a-z0-9]*' || echo bad),$(error DNV_NEW_MODULES: '$(m)' is reserved or not a name \
	of lower-case letters and digits)))
ifneq ($(words $(DNV_NEW_MODULES)),$(words $(sort $(DNV_NEW_MODULES))))
$(error DNV_NEW_MODULES names a module twice: $(DNV_NEW_MODULES))
endif
mod_dir = $(DNV_ROOT)/$(1)/module
mod_srcs = $(sort $(wildcard $(call mod_dir,$(1))/*.c))
mod_objs = $(patsubst $(call mod_dir,$(1))/%.c,$(OBJ_DIR)/$(1)/%.o,$(call mod_srcs,$(1)))
mod_lib = $(LIB_DIR)/libdnv_$(1).a
mod_cflags = $(DNV_CFLAGS) -I$(call mod_dir,$(1)) -I$(call mod_dir,$(1))/include $(MOD_EXTRA_INC_$(1)) \
	-I$(SPDK_INC_DIR)
MOD_LIBS := $(foreach m,$(DNV_NEW_MODULES),$(call mod_lib,$(m)))

# $(call dnv_mod_rules,<m>): objects and archive of module <m>.
define dnv_mod_rules
$$(OBJ_DIR)/$(1)/%.o: $$(call mod_dir,$(1))/%.c $$(FLAGS_DIR)/$(1).cflags
	@mkdir -p $$(@D)
	@echo "  CC      $(1)/module/$$*.c"
	$$(Q)$$(CC) $$(call mod_cflags,$(1)) $$(DNV_DEP_FLAGS) -c $$< -o $$@

$$(call mod_lib,$(1)): $$(call mod_objs,$(1))
	$$(if $$(call mod_srcs,$(1)),,@echo "no module sources ($(1)/module/*.c)"; exit 1)
	@mkdir -p $$(@D)
	@echo "  AR      $$(call dnv_rel,$$@)"
	$$(Q)rm -f $$@
	$$(Q)$$(AR) rcs $$@ $$(call mod_objs,$(1))

.PHONY: module-$(1)
module-$(1): $$(call mod_lib,$(1))
endef
$(foreach m,$(DNV_NEW_MODULES),$(eval $(call dnv_mod_rules,$(m))))

# ------------------------------------------------------------------- app

APP_DIR := $(DNV_ROOT)/app/dnv_tgt
APP_SRCS := $(sort $(wildcard $(APP_DIR)/*.c))
APP_OBJS := $(patsubst $(APP_DIR)/%.c,$(OBJ_DIR)/app/dnv_tgt/%.o,$(APP_SRCS))
APP_BIN := $(BIN_DIR)/dnv_tgt
# dnv_tgt's version, DNV_TGT_VERSION in both builds: "git describe --tags
# --always --dirty" of the repository, "unknown" when git fails; a character
# other than a letter, a digit or one of ._+- becomes "_". The app's flag file
# holds it, so that a new version rebuilds the app's objects.
APP_VERSION := $(shell v=$$(git -C '$(DNV_ROOT)' describe --tags --always --dirty 2> /dev/null | head -n 1); \
	printf '%s' "$${v:-unknown}" | tr -c 'A-Za-z0-9._+-' '_')
# The app includes the public headers of the mirror and of every other module
# that has them (the gate's dnv_gate.h: its shutdown hook).
APP_CFLAGS := $(DNV_CFLAGS) -I$(APP_DIR) -I$(MODULE_DIR)/include \
	$(addprefix -I,$(wildcard $(foreach m,$(DNV_NEW_MODULES),$(call mod_dir,$(m))/include))) -I$(SPDK_INC_DIR) \
	-DDNV_TGT_VERSION="\"$(APP_VERSION)\""

# SPDK libraries of the test build: the event framework with the bdev, nvmf, sock,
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
APP_MODULE_LIB := $(strip $(MODULE_LIB) $(MOD_LIBS))
else
APP_MODULE_LIB := $(MOD_LIBS)
endif

# Relink when SPDK's archives or the fork's archives change.
APP_SPDK_ARCHIVES := $(wildcard $(SPDK_LIB_DIR)/libspdk_*.a)

# ------------------------------------------------------------ flag files

$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/module.cflags,$(CC) $(MODULE_CFLAGS)))
$(foreach m,$(DNV_NEW_MODULES),$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/$(m).cflags,$(CC) $(call mod_cflags,$(m)))))
$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/app.cflags,$(CC) $(APP_CFLAGS)))
$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/app.ldflags,$(CC) $(DNV_LDFLAGS) $(FORK_LDFLAGS) WITH_MIRROR=$(WITH_MIRROR) $(if $(DNV_NEW_MODULES),MODULES=$(DNV_NEW_MODULES)) $(SPDK_DIR) $(APP_SPDK_PKGS)))

# ----------------------------------------------------------------- goals

.PHONY: all gen forklib module app product spdk-progs fork-unit mirror-unit unit unit-run \
	check-app check-product check notices stage stage-nofork clean distclean help

APP_STAMP := $(AUDIT_DIR)/dnv_tgt.ok

ifeq ($(WITH_FORK),1)
ALL_GOALS := gen forklib $(if $(filter 1,$(WITH_MIRROR)),module) $(addprefix module-,$(DNV_NEW_MODULES)) app \
	product spdk-progs unit
else
ALL_GOALS := $(if $(filter 1,$(WITH_MIRROR)),module) $(addprefix module-,$(DNV_NEW_MODULES)) app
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
# The other modules' (mk/unit.mk): <m>/test/unit/<m>_<stem>_ut.c.
mod_uts = $(basename $(notdir $(sort $(wildcard $(DNV_ROOT)/$(1)/test/unit/*_ut.c))))
run_mod_uts = $(if $(UT),$(filter $(UT),$(call mod_uts,$(1))),$(call mod_uts,$(1)))
DNV_ALL_UTS := $(strip $(FORK_UTS) $(MIRROR_UTS) $(foreach m,$(DNV_NEW_MODULES),$(call mod_uts,$(m))))
ifneq ($(words $(DNV_ALL_UTS)),$(words $(sort $(DNV_ALL_UTS))))
$(error two unit-test programs have one name (names are global: BUILD_DIR/unit/, UT=, UNIT_EXPECT_*): $(DNV_ALL_UTS))
endif
ifneq ($(UT),)
RUN_FORK_UTS := $(filter $(UT),$(FORK_UTS))
RUN_MIRROR_UTS := $(filter $(UT),$(MIRROR_UTS))
ifneq ($(filter-out $(DNV_ALL_UTS),$(UT)),)
$(error no such unit test: $(filter-out $(DNV_ALL_UTS),$(UT)) (have: $(DNV_ALL_UTS)))
endif
else
RUN_FORK_UTS := $(FORK_UTS)
RUN_MIRROR_UTS := $(MIRROR_UTS)
endif

# The recorded results (README.md, section 3): the number of CUnit tests
# each program must run and pass, or "ok" for a program that prints "all ok"
# (matched without regard to case: fill_ut prints "ALL OK"; mk/unit-run.sh).
# A program without an entry only has to pass. Change a number only when tests were
# added or removed on purpose.
UNIT_EXPECT_blob_ut := 1021
UNIT_EXPECT_lvol_ut := 59
UNIT_EXPECT_vbdev_lvol_ut := 65
UNIT_EXPECT_format_ut := 32
UNIT_EXPECT_io_ut := 16
UNIT_EXPECT_concurrency_ut := 13
UNIT_EXPECT_dnvtest_ut := 12
# The lease objects (mirror/module/dnv_mirror_lease.c): the objects, their
# flag's three values, the running count, and the status's pair from one
# read of the flag, also while a loss lands.
UNIT_EXPECT_lease_ut := 13
UNIT_EXPECT_owner_ut := ok
UNIT_EXPECT_fill_ut := ok
# The create on SPDK's bdev layer (mirror/module/dnv_mirror_core.c): the
# zeroing of the data area's start, natively and emulated, a leg that fails
# it, and a create refused before its writes.
UNIT_EXPECT_core_ut := 4
# dnv_tgt_probe_bdev (app/dnv_tgt/dnv_tgt_probe.c, built in mirror/test/unit):
# the result, the refused params, no bdev, a failed read, a timeout and the
# late completion, a second call while a read is in flight, the io-wait
# queue, the shutdown answer.
UNIT_EXPECT_tgt_probe_ut := 8
# dnv_concat (concat/design/DESIGN.md 10): the eight io cases and the nine
# control cases (rows 2 and 9-15, and the RPCs).
UNIT_EXPECT_concat_io_ut := 8
UNIT_EXPECT_concat_ctl_ut := 9
# dnv_gate (gate/design/DESIGN.md 11): rows 1-10 with 5a, 5b, 5c (the lease
# flag's "not serving", the lease's expiry, the lease at completion), 24
# (the hold on no-space) and 27 (a hold message sent again), and rows 11-23
# with 25 (gates that share a base) and 26 (no allocation in a transition).
UNIT_EXPECT_gate_io_ut := 15
UNIT_EXPECT_gate_ctl_ut := 15
# dnv_stripe (stripe/design/DESIGN.md 12): rows 1-11 and rows 12-17.
UNIT_EXPECT_stripe_io_ut := 11
UNIT_EXPECT_stripe_ctl_ut := 6
# dnv_blk4k (blk4k/design/DESIGN.md 10): rows 1-8, rows 9-14 and rows 15-21.
UNIT_EXPECT_blk4k_io_ut := 8
UNIT_EXPECT_blk4k_ctl_ut := 6
UNIT_EXPECT_blk4k_layer_ut := 7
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

# <m>-unit: the unit tests of module <m> (<m>/test/unit/Makefile, around mk/unit.mk).
define dnv_mod_unit_goal
.PHONY: $(1)-unit
$(1)-unit:
ifneq ($$(call run_mod_uts,$(1)),)
	$$(Q)$$(MAKE) --no-print-directory -f $$(DNV_ROOT)/$(1)/test/unit/Makefile VARIANT=$$(DNV_VARIANT) \
		SPDK_DIR=$$(SPDK_DIR) BUILD_DIR=$$(BUILD_DIR) UT="$$(call run_mod_uts,$(1))" all
endif
endef
$(foreach m,$(DNV_NEW_MODULES),$(eval $(call dnv_mod_unit_goal,$(m))))

unit: fork-unit mirror-unit $(addsuffix -unit,$(DNV_NEW_MODULES))

# Runs in BUILD_DIR, so that the paths it prints are relative to it.
unit-run: unit
	$(Q)cd $(BUILD_DIR) && bash $(DNV_ROOT)/mk/unit-run.sh --logs unit-logs --timeout $(UT_TIMEOUT) \
		--title "unit tests, $(DNV_VARIANT) (SPDK_DIR=$(call dnv_rel,$(SPDK_DIR)), BUILD_DIR=$(call dnv_rel,$(BUILD_DIR)))" \
		$(foreach u,$(RUN_FORK_UTS),$(u)=fork-unit/$(u)/$(u)=$(call unit_expect,$(u))) \
		$(foreach u,$(RUN_MIRROR_UTS),$(u)=$(patsubst $(BUILD_DIR)/%,%,$(UT_DIR))/$(u)=$(call unit_expect,$(u))) \
		$(foreach m,$(DNV_NEW_MODULES),$(foreach u,$(call run_mod_uts,$(m)),$(u)=$(patsubst $(BUILD_DIR)/%,%,$(UT_DIR))/$(u)=$(call unit_expect,$(u))))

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
	@echo "  LINK    $(call dnv_rel,$@)$(if $(filter 1,$(WITH_MIRROR)),, (without dnv_mirror))$(if $(FORK_LDFLAGS),, (stock lvol))"
	$(Q)$(DNV_LINK_LOCK) $(CC) $(FORK_LDFLAGS) $(DNV_LDFLAGS) -o $@ $(APP_OBJS) -pthread \
		-Wl,--whole-archive,-Bstatic $(APP_MODULE_LIB) $(APP_SPDK_LIBS) \
		-Wl,--no-whole-archive,-Bdynamic $(APP_SYS_LIBS)

# Checks that dnv_tgt carries the RPCs the tests need: dnvtest's, SPDK's
# bdev/nvmf/malloc/error/lvol ones, with WITH_MIRROR=1 the module's (15), and
# the fork's seven new lvol RPCs (none of them with WITH_FORK=0); dnv's product
# RPCs named in CHECK_PRODUCT_DNV_RPCS (below), which the test build carries
# too (the mirror's only with WITH_MIRROR=1); then the nm audit: the fork's
# lvol stack (or with WITH_FORK=0 the stock one). The total number of RPCs is
# printed, not checked (it depends on SPDK's configuration). The lists are in
# a flag file, so that a change of one checks the binary again.
CHECK_APP_RPCS := rpc_dnvtest_io rpc_dnvtest_io_status rpc_dnvtest_load_start \
	rpc_dnvtest_load_stop rpc_dnvtest_load_status rpc_dnvtest_verify rpc_dnvtest_close rpc_dnvtest_read_raw \
	rpc_bdev_malloc_create rpc_bdev_error_create rpc_bdev_error_inject_error \
	rpc_bdev_get_iostat rpc_bdev_nvme_attach_controller rpc_nvmf_create_subsystem \
	rpc_nvmf_subsystem_remove_host rpc_bdev_set_options \
	rpc_bdev_lvol_create_lvstore rpc_bdev_lvol_create rpc_bdev_examine \
	rpc_bdev_lvol_snapshot rpc_bdev_lvol_clone rpc_bdev_lvol_delete
CHECK_APP_FORK_RPCS := rpc_bdev_lvol_set_options rpc_bdev_lvol_load_lvstore rpc_bdev_lvol_unload_lvstore \
	rpc_bdev_lvol_get_lvstore_used_clusters rpc_bdev_lvol_get_allocated_clusters \
	rpc_bdev_lvol_hydrate rpc_bdev_lvol_detach_parent_bdev
CHECK_APP_MIRROR_RPCS := 15
CHECK_APP_DNV_RPCS = $(if $(filter 1,$(WITH_MIRROR)),$(CHECK_PRODUCT_DNV_RPCS),$(filter-out rpc_dnv_mirror_%,$(CHECK_PRODUCT_DNV_RPCS)))
# Each module <m> of DNV_NEW_MODULES, set in the commit that adds it: the
# number of its RPCs (registration constructors rpc_register_rpc_dnv_<m>_*,
# one per RPC its DESIGN.md lists) and the names its bdev modules register
# under (SPDK_BDEV_MODULE_REGISTER). For example:
#   CHECK_APP_RPCS_concat := 4
#   CHECK_APP_BDEV_MODULES_concat := dnv_concat
# dnv_concat (concat/design/DESIGN.md 9): create, append, delete, get.
CHECK_APP_RPCS_concat := 4
CHECK_APP_BDEV_MODULES_concat := dnv_concat
# dnv_gate (gate/design/DESIGN.md 8): create, delete, attach, suspend,
# resume, set_mode, set_lease, set_options, get.
CHECK_APP_RPCS_gate := 9
CHECK_APP_BDEV_MODULES_gate := dnv_gate
# dnv_stripe (stripe/design/DESIGN.md 10): create, delete, get, and the same
# three for member views; one bdev module for both kinds.
CHECK_APP_RPCS_stripe := 6
CHECK_APP_BDEV_MODULES_stripe := dnv_stripe
# dnv_blk4k (blk4k/design/DESIGN.md 8): create, delete, get.
CHECK_APP_RPCS_blk4k := 3
CHECK_APP_BDEV_MODULES_blk4k := dnv_blk4k
dnv_empty :=
dnv_space := $(dnv_empty) $(dnv_empty)

# $(call dnv_check_app,<binary>)
define dnv_check_app
	$(Q)bin='$(1)'; name='$(call dnv_rel,$(1))'; \
	syms="$$(nm "$$bin" | sed -n 's/.* rpc_register_\(.*\)$$/\1/p')"; fail=0; \
	has() { printf '%s\n' "$$syms" | grep -qx "$$1"; }; \
	for r in $(CHECK_APP_RPCS) $(CHECK_APP_DNV_RPCS); do has "$$r" || { echo "missing RPC registration: $$r"; fail=1; }; done; \
	echo "$$name: $$(printf '%s\n' "$$syms" | grep -c . || true) RPC registration constructors"; \
	fork=""; for r in $(CHECK_APP_FORK_RPCS); do if has "$$r"; then fork="$$fork $$r"; fi; done; \
	if [ "$(WITH_FORK)" = 1 ]; then \
		for r in $(CHECK_APP_FORK_RPCS); do has "$$r" || { echo "missing the fork's RPC registration: $$r"; fail=1; }; done; \
		echo "$$name: the fork's RPC registration constructors:$$fork"; \
	elif [ -n "$$fork" ]; then \
		echo "the fork's RPC registrations in a stock-lvol dnv_tgt:$$fork"; fail=1; \
	fi; \
	if [ "$(WITH_MIRROR)" = 1 ]; then \
		m="$$(printf '%s\n' "$$syms" | grep -c '^rpc_dnv_mirror_' || true)"; \
		echo "$$name: $$m dnv_mirror RPC registration constructors"; \
		if [ "$$m" -ne $(CHECK_APP_MIRROR_RPCS) ]; then echo "expected $(CHECK_APP_MIRROR_RPCS) dnv_mirror RPCs"; fail=1; fi; \
		if ! nm "$$bin" | grep -q ' T dnv_mirror_lease_flag$$'; then \
			echo "dnv_mirror_lease_flag missing from $$name"; fail=1; fi; \
	fi; \
	for spec in $(foreach m,$(DNV_NEW_MODULES),$(m):$(CHECK_APP_RPCS_$(m)):$(subst $(dnv_space),+,$(strip $(CHECK_APP_BDEV_MODULES_$(m))))); do \
		mod=$${spec%%:*}; rest=$${spec#*:}; want=$${rest%%:*}; regs=$$(printf '%s' "$${rest#*:}" | tr '+' ' '); \
		n="$$(printf '%s\n' "$$syms" | grep -c "^rpc_dnv_$${mod}_" || true)"; \
		echo "$$name: $$n dnv_$$mod RPC registration constructors"; \
		if [ -z "$$want" ]; then echo "CHECK_APP_RPCS_$$mod is not set (Makefile)"; fail=1; \
		elif [ "$$n" -ne "$$want" ]; then echo "expected $$want dnv_$$mod RPCs"; fail=1; fi; \
		[ -n "$$regs" ] || { echo "CHECK_APP_BDEV_MODULES_$$mod is not set (Makefile)"; fail=1; }; \
		for b in $$regs; do \
			nm "$$bin" | grep -q " [tT] _spdk_bdev_module_register_$$b\$$" || \
				{ echo "bdev module $$b is not registered in $$name"; fail=1; }; \
		done; \
	done; \
	[ $$fail -eq 0 ] && echo "check-app: ok"
	$(Q)cd $(BUILD_DIR) && $(NM_AUDIT) $(AUDIT_KIND) $(patsubst $(BUILD_DIR)/%,%,$(1))
endef

# The lists of check-app, expanded when the flag file is written (as
# CHECK_APP_DNV_RPCS needs CHECK_PRODUCT_DNV_RPCS, set below).
CHECK_APP_LISTS = $(CHECK_APP_RPCS) $(CHECK_APP_DNV_RPCS) FORK=$(CHECK_APP_FORK_RPCS) \
	MIRROR=$(CHECK_APP_MIRROR_RPCS) $(foreach m,$(DNV_NEW_MODULES),$(m)=$(CHECK_APP_RPCS_$(m)):$(CHECK_APP_BDEV_MODULES_$(m)))
$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/app.check,$$(CHECK_APP_LISTS)))

$(APP_STAMP): $(APP_BIN) $(NM_AUDIT_SH) $(FLAGS_DIR)/app.check
	$(call dnv_check_app,$(APP_BIN))
	@mkdir -p $(@D)
	$(Q)touch $@

check-app: $(APP_BIN)
	$(call dnv_check_app,$(APP_BIN))

# --------------------------------------------------------------- product
#
# The product dnv_tgt (README.md, section 3; docs/DECISIONS.md row 146):
# app/dnv_tgt without dnvtest.c, linked with dnv_mirror and every module of
# DNV_NEW_MODULES (whatever WITH_MIRROR says) and with an explicit list of
# SPDK libraries, named one by one: pkg-config cannot give that list, because
# spdk_bdev.pc requires spdk_bdev_modules, which pulls in every bdev module
# SPDK built, and spdk_accel.pc every accel module. PRODUCT_SPDK_LIBS holds
# the event framework (event, init, rpc, jsonrpc, json, trace, notify,
# thread with iobuf, util, log, dma, the DPDK env and its RPCs); the bdev and
# NVMe-oF subsystems with the subsystems they depend on (accel, iobuf,
# keyring, sock) and the scheduler subsystem, which SPDK links with the
# NVMe-oF one (spdk-26.09/mk/spdk.lib_deps.mk, DEPDIRS-event_nvmf); the
# libraries behind them (bdev, accel, keyring, sock with its posix module,
# nvme, the NVMe-oF target); the bdev modules nvme (which also carries the
# opal vbdev) and aio; and the lvol stack (bdev_lvol, lvol and blob resolve
# to the fork, whose folder comes first on the link path; blob_bdev). No
# other bdev module, no accel or keyring module, no vmd. The DPDK libraries
# are SPDK's own list for its configuration (spdk_dpdklibs.pc), the system
# libraries the test build's. The app's objects and the module archives are
# the test build's.
PRODUCT_BIN := $(BUILD_DIR)/product/bin/dnv_tgt
PRODUCT_APP_OBJS := $(filter-out %/dnvtest.o,$(APP_OBJS))
PRODUCT_MODULE_LIBS := $(MODULE_LIB) $(MOD_LIBS)
PRODUCT_SPDK_LIBS := event init rpc jsonrpc json trace notify thread util log dma env_dpdk env_dpdk_rpc \
	event_bdev event_nvmf event_accel event_iobuf event_keyring event_sock event_scheduler \
	bdev accel keyring sock sock_posix nvme nvmf bdev_nvme bdev_aio bdev_lvol lvol blob blob_bdev
# Recursive: pkg-config runs only when the link recipe runs.
PRODUCT_DPDK_LIBS = $(shell $(PKGCONF) --libs spdk_dpdklibs)
PRODUCT_STAMP := $(AUDIT_DIR)/product/dnv_tgt.ok

# The product audit (scripts/nm-audit.sh product), on the way and in make
# check: the fork's lvol stack; exactly the bdev modules of
# CHECK_PRODUCT_BDEV_MODULES; the RPCs of CHECK_PRODUCT_RPCS (those dnv's
# agents call, among them nvmf_*, bdev_nvme_*, bdev_aio_* and the fork's
# lvol RPCs) and of CHECK_PRODUCT_DNV_RPCS; every RPC of each dnv module (the
# counts of check-app above) and of the app itself (rpc_dnv_tgt_*, exactly the
# names in CHECK_PRODUCT_DNV_RPCS); and no RPC whose name starts with one of
# CHECK_PRODUCT_ABSENT_RPCS: dnvtest's, those of SPDK's other bdev modules
# (gpt registers none: the module list keeps it out), of SPDK's accel modules
# (error, ioat, ae4dma) and of its keyring modules (file, linux).
CHECK_PRODUCT_BDEV_MODULES = nvme opal aio lvol dnv_mirror $(foreach m,$(DNV_NEW_MODULES),$(CHECK_APP_BDEV_MODULES_$(m)))
CHECK_PRODUCT_RPCS := rpc_framework_start_init rpc_framework_wait_init rpc_framework_get_config \
	rpc_bdev_set_options rpc_iobuf_set_options rpc_sock_impl_set_options rpc_bdev_get_bdevs rpc_bdev_get_iostat \
	rpc_nvmf_set_config rpc_nvmf_set_max_subsystems rpc_nvmf_create_transport rpc_nvmf_get_transports \
	rpc_nvmf_create_subsystem rpc_nvmf_delete_subsystem rpc_nvmf_get_subsystems rpc_nvmf_subsystem_add_ns \
	rpc_nvmf_subsystem_remove_ns rpc_nvmf_subsystem_add_listener rpc_nvmf_subsystem_listener_set_ana_state \
	rpc_nvmf_subsystem_get_listeners rpc_nvmf_subsystem_add_host rpc_nvmf_subsystem_remove_host \
	rpc_nvmf_subsystem_get_controllers rpc_bdev_nvme_set_options rpc_bdev_nvme_attach_controller \
	rpc_bdev_nvme_detach_controller rpc_bdev_nvme_get_controllers rpc_bdev_aio_create rpc_bdev_aio_delete \
	rpc_bdev_lvol_get_lvstores rpc_bdev_lvol_create_lvstore rpc_bdev_lvol_get_lvols rpc_bdev_lvol_create \
	rpc_bdev_lvol_grow_lvstore rpc_bdev_lvol_snapshot rpc_bdev_lvol_clone rpc_bdev_lvol_clone_bdev \
	rpc_bdev_lvol_delete $(CHECK_APP_FORK_RPCS)
# dnv's product RPCs that the audit names one by one, besides the counts of
# their modules: every RPC of the app itself (an rpc_dnv_tgt_ name; the audit
# counts them) and the modules' RPCs that the agents need by name. Both builds
# carry them (check-app).
CHECK_PRODUCT_DNV_RPCS := rpc_dnv_tgt_get_info rpc_dnv_tgt_probe_bdev rpc_dnv_mirror_read_superblock
CHECK_PRODUCT_ABSENT_RPCS := rpc_dnvtest_ rpc_bdev_raid_ rpc_bdev_error_ rpc_bdev_delay_ rpc_bdev_split_ \
	rpc_bdev_null_ rpc_bdev_passthru_ rpc_bdev_malloc_ rpc_bdev_ftl_ rpc_bdev_zone_block_ rpc_bdev_kvmalloc_ \
	rpc_accel_error_ rpc_ioat_ rpc_ae4dma_ rpc_keyring_file_ rpc_keyring_linux_
PRODUCT_AUDIT_ARGS = --modules '$(strip $(CHECK_PRODUCT_BDEV_MODULES))' \
	--present '$(strip $(CHECK_PRODUCT_RPCS) $(CHECK_PRODUCT_DNV_RPCS))' \
	--absent '$(strip $(CHECK_PRODUCT_ABSENT_RPCS))' --count rpc_dnv_mirror_=$(CHECK_APP_MIRROR_RPCS) \
	$(foreach m,$(DNV_NEW_MODULES),--count rpc_dnv_$(m)_=$(CHECK_APP_RPCS_$(m))) \
	--count rpc_dnv_tgt_=$(words $(filter rpc_dnv_tgt_%,$(CHECK_PRODUCT_DNV_RPCS)))

$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/product.ldflags,$(CC) $(DNV_LDFLAGS) $(FORK_LDFLAGS) -L$(SPDK_LIB_DIR) MODULES=mirror $(DNV_NEW_MODULES) SPDK=$(PRODUCT_SPDK_LIBS)))
$(eval $(call dnv_flags_rule,$(FLAGS_DIR)/product.audit,$(subst ',,$(PRODUCT_AUDIT_ARGS))))

$(PRODUCT_BIN): $(PRODUCT_APP_OBJS) $(PRODUCT_MODULE_LIBS) $(FLAGS_DIR)/product.ldflags $(APP_SPDK_ARCHIVES) \
		$(APP_FORK_DEPS)
	$(dnv_check_spdk)
	@mkdir -p $(@D)
	@echo "  LINK    $(call dnv_rel,$@) (product)"
	$(Q)$(DNV_LINK_LOCK) $(CC) $(FORK_LDFLAGS) -L$(SPDK_LIB_DIR) $(DNV_LDFLAGS) -o $@ $(PRODUCT_APP_OBJS) -pthread \
		-Wl,--whole-archive,-Bstatic $(PRODUCT_MODULE_LIBS) $(addprefix -lspdk_,$(PRODUCT_SPDK_LIBS)) \
		$(PRODUCT_DPDK_LIBS) -Wl,--no-whole-archive,-Bdynamic $(APP_SYS_LIBS)

# $(call dnv_product_audit,<binary>): the product audit of one binary, its
# path relative to this folder in the output.
define dnv_product_audit
	$(Q)cd '$(DNV_ROOT)' && $(NM_AUDIT) product $(PRODUCT_AUDIT_ARGS) '$(call dnv_rel,$(1))'
endef

$(PRODUCT_STAMP): $(PRODUCT_BIN) $(NM_AUDIT_SH) $(FLAGS_DIR)/product.audit
	$(call dnv_product_audit,$(PRODUCT_BIN))
	@mkdir -p $(@D)
	$(Q)touch $@

product: $(PRODUCT_BIN) $(PRODUCT_STAMP)

# $(call dnv_product_refuses,<binary>,<what it is>,<rules>): a negative
# control of the product audit: it must refuse the binary, each of the rules
# firing (a rule as nm-audit.sh names it in a finding, "+" for a blank).
define dnv_product_refuses
	@echo "== product audit, negative control: $(2) must be refused"
	$(Q)cd '$(DNV_ROOT)' && out="$$($(NM_AUDIT) product $(PRODUCT_AUDIT_ARGS) '$(call dnv_rel,$(1))' 2>&1)"; rc=$$?; \
	if [ $$rc -ne 1 ]; then printf '%s\n' "$$out"; \
		echo "error: the product audit did not refuse $(call dnv_rel,$(1)) (exit $$rc)"; exit 1; fi; \
	for r in $(3); do r="$$(printf '%s' "$$r" | tr '+' ' ')"; \
		printf '%s\n' "$$out" | grep -qF -- ": FAIL: $$r" || { printf '%s\n' "$$out"; \
			echo "error: the product audit's rule \"$$r\" did not fire on $(call dnv_rel,$(1))"; exit 1; }; \
	done; \
	echo "the audit refuses it, as it must; rules that fired: $(subst +, ,$(3))"
endef

# The product passes; the test build's dnv_tgt (dnvtest, every SPDK bdev,
# accel and keyring module) fails the module list with modules beyond it and
# every prefix of CHECK_PRODUCT_ABSENT_RPCS; SPDK's own spdk_tgt fails the
# lvol stack, the module list with modules missing (the dnv ones), the named
# RPCs and the counts.
DNV_PRODUCT_TEST_RULES = modules:+bdev+modules+beyond $(addprefix absent+,$(CHECK_PRODUCT_ABSENT_RPCS))
DNV_PRODUCT_STOCK_RULES := expected+the+fork+lvol+stack modules:+bdev+modules+missing present count+rpc_dnv_mirror_
define dnv_check_product
	@echo "== product audit: $(call dnv_rel,$(PRODUCT_BIN))"
	$(call dnv_product_audit,$(PRODUCT_BIN))
	$(call dnv_product_refuses,$(APP_BIN),the test build's dnv_tgt,$(DNV_PRODUCT_TEST_RULES))
	$(call dnv_product_refuses,$(SPDK_DIR)/build/bin/spdk_tgt,SPDK's own spdk_tgt,$(DNV_PRODUCT_STOCK_RULES))
endef

check-product: product app
	$(dnv_check_product)

# ---------------------------------------------------------------- checks
#
# make check: the static checks (README.md, section 3), after a build, one
# after the other. Each part is also a target of its own (check-portable,
# check-citations, check-model, check-header, check-notices, check-guard,
# check-audit, check-product, above). A check that could pass by seeing
# nothing has a negative control.

CHECK_DIR := $(BUILD_DIR)/check
CHECK_PARTS := check-portable check-citations check-model check-header check-notices check-guard check-audit check-product
.PHONY: $(CHECK_PARTS)

define dnv_check_portable
	@echo "== portability"
	$(Q)if [ -f '$(DNV_ROOT)/scripts/check_portable.py' ]; then \
		mkdir -p '$(CHECK_DIR)/portable-tmp' && cd '$(DNV_ROOT)' && \
		if TMPDIR='$(CHECK_DIR)/portable-tmp' python3 -B scripts/check_portable.py --self-test \
			> '$(CHECK_DIR)/portable-selftest.log' 2>&1; then \
			tail -n 1 '$(CHECK_DIR)/portable-selftest.log'; \
		else cat '$(CHECK_DIR)/portable-selftest.log'; echo "check_portable --self-test FAILED"; exit 1; fi && \
		python3 -B scripts/check_portable.py; \
	else echo "skipped: scripts/check_portable.py does not exist (yet)"; fi
endef

# The folders whose Markdown cites SPDK by line, each with a CITATIONS.md:
# the mirror's design, the design folder of each module of DNV_NEW_MODULES
# (it must have one), and any other <folder>/design/ that holds one.
CITATION_FOLDERS := mirror/design $(filter-out mirror/design,$(sort $(foreach m,$(DNV_NEW_MODULES),$(m)/design) \
	$(patsubst $(DNV_ROOT)/%/CITATIONS.md,%,$(wildcard $(DNV_ROOT)/*/design/CITATIONS.md))))

define dnv_check_citations
	$(Q)for d in $(CITATION_FOLDERS); do \
		echo "== citations: $$d/CITATIONS.md against $(call dnv_rel,$(SPDK_DIR))"; \
		python3 -B $(DNV_ROOT)/mirror/design/tools/check_citations.py --spdk '$(SPDK_DIR)' \
			--folder '$(DNV_ROOT)'/"$$d" || exit 1; \
	done
endef

# The mirror's model (mirror/design/model/README.md) on the configurations
# that finish below its default state limit, which stays: a change that
# blows a state space up ends at the limit with no " ok: " line and fails
# here. A design run exits 1 on a violation; a mutant run exits 0 and prints
# VIOLATION when it catches the mutant, which the negative control reads.
define dnv_check_model
	@echo "== mirror model: the superblock and start rules"
	$(Q)mkdir -p '$(CHECK_DIR)' && cd '$(DNV_ROOT)/mirror/design/model' && \
	for c in two-legs-takeovers one-leg-replaced two-legs-one-replaced; do \
		python3 -B sbmodel.py --config $$c > '$(CHECK_DIR)'/model-$$c.log 2>&1 \
			|| { cat '$(CHECK_DIR)'/model-$$c.log; exit 1; }; \
		grep -q ' ok: ' '$(CHECK_DIR)'/model-$$c.log \
			|| { cat '$(CHECK_DIR)'/model-$$c.log; echo "error: the model did not finish $$c"; exit 1; }; \
		tail -n 1 '$(CHECK_DIR)'/model-$$c.log; \
	done
	@echo "== mirror model, negative control: the mutant any-start must be caught"
	$(Q)mkdir -p '$(CHECK_DIR)' && cd '$(DNV_ROOT)/mirror/design/model' && \
	python3 -B sbmodel.py --config two-legs --mutant any-start \
		> '$(CHECK_DIR)'/model-mutant.log 2>&1; \
	if grep -q 'VIOLATION' '$(CHECK_DIR)'/model-mutant.log; then \
		echo "the model catches it, as it must"; \
	else cat '$(CHECK_DIR)'/model-mutant.log; \
		echo "error: the model did not catch the mutant any-start"; exit 1; fi
endef

define dnv_check_header
	@echo "== generated RPC header: regenerated, SHA-256 against RPC_AUTOGEN_SHA256"
	$(call fork_gen_header,$(CHECK_DIR)/gen/rpc_autogen.h)
	$(Q)cmp '$(CHECK_DIR)/gen/rpc_autogen.h' '$(GEN_HDR)' && \
		echo "$(call dnv_rel,$(GEN_HDR)): SHA-256 $(RPC_AUTOGEN_SHA256), regenerated identically"
endef

# THIRD_PARTY_NOTICES: the notices of the code dnv_tgt links statically (SPDK
# with the fork, SPDK's DPDK, ISA-L), which the repository's release copies
# into its archive (README.md, section 11). It is tracked, since a release
# build has no SPDK tree; scripts/gen-notices.sh prints it from SPDK_DIR's
# license files and from the copyright notices of the sources of the
# product's SPDK libraries (PRODUCT_SPDK_LIBS) and DPDK libraries
# (PRODUCT_DPDK_LIBS, which SPDK's build gives). make notices writes it;
# check-notices prints it again into CHECK_DIR and fails when the tracked
# file differs, or when the system libraries of the link (APP_SYS_LIBS, the
# product's too) hold a static archive besides ISA-L's libisal.a, whose
# notices the file would lack.
NOTICES := $(DNV_ROOT)/THIRD_PARTY_NOTICES
GEN_NOTICES := $(DNV_ROOT)/scripts/gen-notices.sh
# Recursive: pkg-config runs only when a notices recipe runs.
GEN_NOTICES_ARGS = '$(SPDK_DIR)' '$(PRODUCT_SPDK_LIBS)' \
	'$(patsubst -lrte_%,%,$(filter -lrte_%,$(PRODUCT_DPDK_LIBS)))'

define dnv_check_notices
	@echo "== third-party notices: $(call dnv_rel,$(NOTICES)) against $(call dnv_rel,$(SPDK_DIR)), and the link's static archives"
	@mkdir -p '$(CHECK_DIR)'
	$(Q)'$(GEN_NOTICES)' $(GEN_NOTICES_ARGS) > '$(CHECK_DIR)/THIRD_PARTY_NOTICES'
	$(Q)if cmp -s '$(CHECK_DIR)/THIRD_PARTY_NOTICES' '$(NOTICES)'; then \
		echo "$(call dnv_rel,$(NOTICES)): regenerated identically"; \
	else diff -u '$(NOTICES)' '$(CHECK_DIR)/THIRD_PARTY_NOTICES' | head -n 40; \
		echo "error: $(call dnv_rel,$(NOTICES)) differs from what $(call dnv_rel,$(SPDK_DIR)) gives; run make notices and commit the file"; \
		exit 1; fi
	$(Q)libs='$(APP_SYS_LIBS)'; \
	[ -n "$$libs" ] || { echo "error: pkg-config gives no system libraries for the link (spdk_syslibs)"; exit 1; }; \
	static=; bad=; for w in $$libs; do case "$$w" in *.a) static="$$static $${w##*/}"; \
		[ "$${w##*/}" = libisal.a ] || bad="$$bad $$w";; esac; done; \
	if [ -n "$$bad" ]; then echo "error: the link takes a static archive whose notices $(call dnv_rel,$(NOTICES)) lacks:$$bad"; exit 1; fi; \
	echo "static archives of the link besides SPDK's and DPDK's:$${static:- none}; the notices cover them"
endef

define dnv_check_guard
	@echo "== guard: no stock copy of a fork file"
	$(Q)python3 -B $(FORK_GUARD) --spdk '$(SPDK_DIR)' --fork '$(FORK)' --label "fork objects" $(FORK_GUARD_ARGS)
	$(Q)for d in $(foreach p,$(SPDK_PROGS),$(BUILD_DIR)/spdk/$(p)) $(foreach u,$(FORK_UTS),$(BUILD_DIR)/fork-unit/$(u)); do \
		python3 -B $(FORK_GUARD) --spdk '$(SPDK_DIR)' --fork '$(FORK)' --label "$$(basename $$d)" $$d/*.d || exit 1; done
	$(Q)python3 -B $(FORK_GUARD) --spdk '$(SPDK_DIR)' --fork '$(FORK)' --label "dnv modules, dnv_tgt, module unit tests" \
		$$(find '$(OBJ_DIR)/module' $(foreach m,$(DNV_NEW_MODULES),'$(OBJ_DIR)/$(m)') '$(OBJ_DIR)/app' '$(UT_DIR)/obj' \
			-name '*.d' 2>/dev/null | sort)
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
	@echo "== nm audit"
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
	$(dnv_check_model)
	$(dnv_check_header)
	$(dnv_check_notices)
	$(dnv_check_guard)
	$(dnv_check_audit)
	$(dnv_check_product)
	@echo "make check: all checks passed"

check-portable:
	$(dnv_check_portable)
check-citations:
	$(dnv_check_citations)
check-model:
	$(dnv_check_model)
check-header: $(GEN_HDR)
	$(dnv_check_header)
check-notices:
	$(dnv_check_notices)
notices:
	@mkdir -p '$(CHECK_DIR)'
	$(Q)'$(GEN_NOTICES)' $(GEN_NOTICES_ARGS) > '$(CHECK_DIR)/THIRD_PARTY_NOTICES.new'
	$(Q)cp '$(CHECK_DIR)/THIRD_PARTY_NOTICES.new' '$(NOTICES)'
	@echo "wrote $(call dnv_rel,$(NOTICES)) from $(call dnv_rel,$(SPDK_DIR))"
check-guard: all
	$(dnv_check_guard)
check-audit: all
	$(dnv_check_audit)

# --------------------------------------------------------------- mutants
#
# Module mutants, like the model's (mirror/design/model/README.md): each
# breaks one rule of a module's design through an #ifdef DNV_MUTANT_<NAME>
# block in that module's sources (the mirror's, and those of each other
# module with mutants), to show that the VM tests catch a broken module
# (mirror/test/harness/run_mutants.py runs each against the tests that should).
#
#   make mutants [MUTANTS="no_anchor any_start ..."]   (default: all of them)
#   make clean-mutants
#
# BUILD_DIR/mutants/dnv_tgt_<name> is linked like BUILD_DIR/bin/dnv_tgt (with
# the fork, and audited), from its module's sources compiled with
# -DDNV_MUTANT_<NAME> in mutants-build/obj/<name>/, the other modules compiled
# without it in mutants-build/obj/base-<m>/ (archives in
# mutants-build/lib/base/), the app compiled in mutants-build/obj/app/, and
# flag files in mutants-build/.flags/; mutants/
# holds the binaries and nothing else (the stage copies it). Nothing of the
# normal build (obj, lib, bin, .flags) is read or written, and without a
# DNV_MUTANT_* define the module sources compile exactly as in that build. With
# WITH_FORK=0 they go to BUILD_DIR/nofork/mutants/.

# The mutants of each module by name; DNV_MUTANT_<NAME> is the define. The
# mirror's keep their names; those of another module <m> are named
# <m>_<rule> (DNV_MUTANTS_<m>, set in the commit that adds them).
DNV_MUTANTS_mirror := no_equalize early_ack no_anchor start_retry any_start no_todo_mark \
	no_epoch_drain no_freeze_guard no_exclude_sb equalize_no_todo tombstone_first
# dnv_gate (gate/design/DESIGN.md 12): the base closed before the IO in
# flight ended; the queue replayed out of order; a hold with no deadline;
# fail-writes letting a write through; no lease check; an error passed up
# while hold-on-error is on; resume without the geometry check.
DNV_MUTANTS_gate := gate_early_release gate_replay_unordered gate_no_deadline gate_write_leak \
	gate_no_lease gate_error_up gate_no_geometry
# dnv_stripe (stripe/README.md): a member view that maps another member's blocks.
DNV_MUTANTS_stripe := stripe_view_member
DNV_MUTANT_MODULES := mirror $(foreach m,$(DNV_NEW_MODULES),$(if $(DNV_MUTANTS_$(m)),$(m)))
$(foreach m,$(filter-out mirror,$(DNV_MUTANT_MODULES)),$(foreach mu,$(DNV_MUTANTS_$(m)),\
	$(if $(filter $(m)_%,$(mu)),,$(error mutant '$(mu)' of $(m) must be named $(m)_<rule>))))
DNV_MUTANTS_ALL := $(foreach m,$(DNV_MUTANT_MODULES),$(DNV_MUTANTS_$(m)))
$(foreach m,$(DNV_MUTANT_MODULES),$(foreach mu,$(DNV_MUTANTS_$(m)),$(eval DNV_MUTANT_MODULE_$(mu) := $(m))))
# The modules every mutant links (one of them built with the mutant's define).
DNV_LINKED_MODULES := $(if $(filter 1,$(WITH_MIRROR)),mirror) $(DNV_NEW_MODULES)
MUTANTS ?= $(DNV_MUTANTS_ALL)

# Any module's source folder, sources, compile flags and flag-file name.
msrc_dir = $(if $(filter mirror,$(1)),$(MODULE_DIR),$(call mod_dir,$(1)))
msrcs = $(if $(filter mirror,$(1)),$(MODULE_SRCS),$(call mod_srcs,$(1)))
mcflags = $(if $(filter mirror,$(1)),$(MODULE_CFLAGS),$(call mod_cflags,$(1)))
mflags_name = $(if $(filter mirror,$(1)),module,$(1))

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
$(foreach m,$(DNV_NEW_MODULES),$(eval $(call dnv_flags_rule,$(MUTANT_FLAGS_DIR)/$(m).cflags,$(CC) $(call mod_cflags,$(m)))))
$(eval $(call dnv_flags_rule,$(MUTANT_FLAGS_DIR)/app.cflags,$(CC) $(APP_CFLAGS)))
$(eval $(call dnv_flags_rule,$(MUTANT_FLAGS_DIR)/app.ldflags,$(CC) $(DNV_LDFLAGS) $(FORK_LDFLAGS) $(if $(DNV_NEW_MODULES),MODULES=$(DNV_LINKED_MODULES)) $(SPDK_DIR) $(APP_SPDK_PKGS)))

# The hydrate-race mutant: a hydrate that does not look at its cluster again after a step
# waited. The fork takes no switch for it: scripts/mutant-hydrate-race.sh patches a copy of
# the fork under build/mutant-hydrate-race/, builds blob_ut against the copy and runs
# blob_esnap_hydrate_races_write. Exit 0 CAUGHT, 1 MISSED, 2 not done. Run by hand on the build
# host; not a part of "mutants" (those are dnv_tgt builds for the test lane).
.PHONY: mutant-hydrate-race
mutant-hydrate-race:
	$(Q)SPDK_DIR='$(SPDK_DIR)' bash '$(DNV_ROOT)/scripts/mutant-hydrate-race.sh'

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

# $(call dnv_mutant_rules,<name>,<NAME>,<module>): objects, archive, dnv_tgt
# and audit of one mutant.
define dnv_mutant_rules
MUTANT_OBJS_$(1) := $$(patsubst $$(call msrc_dir,$(3))/%.c,$$(MUTANT_OBJ_ROOT)/$(1)/%.o,$$(call msrcs,$(3)))
MUTANT_OTHER_LIBS_$(1) := $$(foreach m,$$(filter-out $(3),$$(DNV_LINKED_MODULES)),$$(MUTANT_LIB_DIR)/base/libdnv_$$(m).a)
MUTANT_LINK_LIBS_$(1) := $$(strip $$(MUTANT_LIB_DIR)/libdnv_$(3)_$(1).a $$(MUTANT_OTHER_LIBS_$(1)))

$$(MUTANT_OBJ_ROOT)/$(1)/%.o: $$(call msrc_dir,$(3))/%.c $$(MUTANT_FLAGS_DIR)/$$(call mflags_name,$(3)).cflags
	@mkdir -p $$(@D)
	@echo "  CC      $(3)/module/$$*.c [mutant $(1)]"
	$$(Q)$$(CC) $$(call mcflags,$(3)) -DDNV_MUTANT_$(2) $$(DNV_DEP_FLAGS) -c $$< -o $$@

$$(MUTANT_LIB_DIR)/libdnv_$(3)_$(1).a: $$(MUTANT_OBJS_$(1))
	@mkdir -p $$(@D)
	@echo "  AR      $$(call dnv_rel,$$@)"
	$$(Q)rm -f $$@
	$$(Q)$$(AR) rcs $$@ $$(MUTANT_OBJS_$(1))

$$(MUTANT_ROOT)/dnv_tgt_$(1): $$(MUTANT_APP_OBJS) $$(MUTANT_LIB_DIR)/libdnv_$(3)_$(1).a $$(MUTANT_OTHER_LIBS_$(1)) \
		$$(MUTANT_FLAGS_DIR)/app.ldflags $$(APP_SPDK_ARCHIVES) $$(APP_FORK_DEPS)
	$$(dnv_check_spdk)
	@mkdir -p $$(@D)
	@echo "  LINK    $$(call dnv_rel,$$@) (DNV_MUTANT_$(2))"
	$$(Q)$$(DNV_LINK_LOCK) $$(CC) $$(FORK_LDFLAGS) $$(DNV_LDFLAGS) -o $$@ $$(MUTANT_APP_OBJS) -pthread \
		-Wl,--whole-archive,-Bstatic $$(MUTANT_LINK_LIBS_$(1)) $$(APP_SPDK_LIBS) \
		-Wl,--no-whole-archive,-Bdynamic $$(APP_SYS_LIBS)

$$(AUDIT_DIR)/mutants/dnv_tgt_$(1).ok: $$(MUTANT_ROOT)/dnv_tgt_$(1) $$(NM_AUDIT_SH)
	$$(Q)cd $$(BUILD_DIR) && $$(NM_AUDIT) $$(AUDIT_KIND) $$(patsubst $$(BUILD_DIR)/%,%,$$<)
	@mkdir -p $$(@D)
	$$(Q)touch $$@
endef

# $(call dnv_mutant_base_rules,<module>): the module compiled without any
# mutant define, for the mutants of the other modules.
define dnv_mutant_base_rules
MUTANT_BASE_OBJS_$(1) := $$(patsubst $$(call msrc_dir,$(1))/%.c,$$(MUTANT_OBJ_ROOT)/base-$(1)/%.o,$$(call msrcs,$(1)))

$$(MUTANT_OBJ_ROOT)/base-$(1)/%.o: $$(call msrc_dir,$(1))/%.c $$(MUTANT_FLAGS_DIR)/$$(call mflags_name,$(1)).cflags
	@mkdir -p $$(@D)
	@echo "  CC      $(1)/module/$$*.c [mutants]"
	$$(Q)$$(CC) $$(call mcflags,$(1)) $$(DNV_DEP_FLAGS) -c $$< -o $$@

$$(MUTANT_LIB_DIR)/base/libdnv_$(1).a: $$(MUTANT_BASE_OBJS_$(1))
	@mkdir -p $$(@D)
	@echo "  AR      $$(call dnv_rel,$$@)"
	$$(Q)rm -f $$@
	$$(Q)$$(AR) rcs $$@ $$(MUTANT_BASE_OBJS_$(1))
endef

$(foreach mu,$(DNV_MUTANTS_ALL),$(eval $(call dnv_mutant_rules,$(mu),$(call dnv_uc,$(mu)),$(DNV_MUTANT_MODULE_$(mu)))))
$(foreach m,$(DNV_LINKED_MODULES),$(eval $(call dnv_mutant_base_rules,$(m))))

# ------------------------------------------------ the repository's inputs
#
# The lab drives dnv's Go agents over gRPC beside dnv_tgt (lab/README.md).
# Its inputs from dnv's repository around this folder (README.md, rule 6):
#   pb      the Python message classes of the repository's pb/schema.proto,
#           build/pb/schema_pb2.py; the lab imports them from build/pb/ here
#           and from dnv/build/pb/ in a stage. Always this folder's build/pb/,
#           whatever BUILD_DIR says. The protoc is apt's (3.21): its classes
#           need a python3-protobuf runtime of 3.20 or newer, and the lane's
#           is 3.21 (scripts/vm/setup.sh), while a newer protoc writes classes
#           that refuse an older runtime. Written into a temporary folder,
#           imported once with this host's python3-protobuf, then moved in
#           only when it changed.
#   agents  dnv-agent and its test build dnv-agent-test (-tags dnvtest: the
#           test hooks the lab's faults use), from the repository root with
#           CGO_ENABLED=0 (static) and -trimpath (no path of this host in
#           the binaries), into BUILD_DIR/go/; Go's own cache decides what
#           to rebuild. The stage carries both in its bin/
#           (scripts/stage-files.txt).
#   pyunit  pb, then the lab's and the kit's Python unit tests (README.md,
#           section 3), both folders also when the first fails.

DNV_REPO_ROOT := $(abspath $(DNV_ROOT)/..)
DNV_REPO_SCHEMA := $(DNV_REPO_ROOT)/pb/schema.proto
PB_DIR := $(DNV_ROOT)/build/pb
PB_PROTOC ?= /usr/bin/protoc
PB_PROTOC_VERSION := 3.21
GO ?= go
GO_DIR := $(BUILD_DIR)/go
PYUNIT_DIRS := lab/tests/unit perf/tests/unit

.PHONY: pb agents pyunit

# Fails the recipe unless this folder lies in dnv's repository.
define dnv_check_repo
	$(Q)if [ ! -f '$(DNV_REPO_ROOT)/go.mod' ] || [ ! -f '$(DNV_REPO_SCHEMA)' ]; then \
		echo "make $@: no go.mod and pb/schema.proto in '$(DNV_REPO_ROOT)': this folder does not lie in dnv's repository, whose files $@ reads (README.md, rule 6)"; \
		exit 1; fi
endef

pb:
	$(dnv_check_repo)
	$(Q)v=$$('$(PB_PROTOC)' --version 2> /dev/null) || { \
		echo "make pb: no protoc at $(PB_PROTOC) (apt-get install protobuf-compiler libprotobuf-dev python3-protobuf; scripts/install-deps.sh)"; exit 1; }; \
	case "$$v" in "libprotoc $(PB_PROTOC_VERSION)."*) ;; \
	*) echo "make pb: $(PB_PROTOC) says '$$v', not libprotoc $(PB_PROTOC_VERSION).x: the classes must run on python3-protobuf 3.21, the lane's (PB_PROTOC=<file> names another protoc)"; exit 1 ;; esac
	$(Q)inc=$$(dirname "$$(readlink -f '$(PB_PROTOC)')")/../include; \
	[ -f "$$inc/google/protobuf/timestamp.proto" ] || { \
		echo "make pb: no google/protobuf/timestamp.proto under $$inc, the well-known types pb/schema.proto imports (apt-get install libprotobuf-dev)"; exit 1; }; \
	mkdir -p '$(DNV_ROOT)/build' && \
	{ [ -f '$(DNV_ROOT)/build/.dnv-build-dir' ] || \
		echo "dataplane output folder (make clean removes only what the build made here)" > '$(DNV_ROOT)/build/.dnv-build-dir'; } && \
	tmp='$(PB_DIR).tmp.'$$$$ && rm -rf "$$tmp" && mkdir -p "$$tmp" && \
	'$(PB_PROTOC)' -I '$(DNV_REPO_ROOT)/pb' -I "$$inc" --python_out="$$tmp" '$(DNV_REPO_SCHEMA)' || { rm -rf "$$tmp"; exit 1; }; \
	(cd "$$tmp" && python3 -B -I -c 'import sys; sys.path.insert(0, "."); import schema_pb2') || { \
		rm -rf "$$tmp"; echo "make pb: the classes do not import with this host's python3 (apt-get install python3-protobuf)"; exit 1; }; \
	mkdir -p '$(PB_DIR)' && \
	if cmp -s "$$tmp/schema_pb2.py" '$(PB_DIR)/schema_pb2.py'; then \
		echo "  PB      $(call dnv_rel,$(PB_DIR))/schema_pb2.py (unchanged)"; \
	else mv -f "$$tmp/schema_pb2.py" '$(PB_DIR)/schema_pb2.py' && \
		echo "  PB      $(call dnv_rel,$(PB_DIR))/schema_pb2.py ($$('$(PB_PROTOC)' --version))"; fi; \
	rc=$$?; rm -rf "$$tmp"; exit $$rc

agents: | $(DNV_BUILD_MARKER)
	$(dnv_check_repo)
	$(Q)command -v '$(GO)' > /dev/null || { \
		echo "make agents: no '$(GO)' on the PATH (Go, the version the repository's go.mod names; GO=<command> names another)"; exit 1; }
	@mkdir -p '$(GO_DIR)'
	@echo "  GO      $(call dnv_rel,$(GO_DIR))/dnv-agent"
	$(Q)cd '$(DNV_REPO_ROOT)' && CGO_ENABLED=0 '$(GO)' build -trimpath -o '$(GO_DIR)/dnv-agent' ./cmd/dnv-agent
	@echo "  GO      $(call dnv_rel,$(GO_DIR))/dnv-agent-test (-tags dnvtest)"
	$(Q)cd '$(DNV_REPO_ROOT)' && CGO_ENABLED=0 '$(GO)' build -trimpath -tags dnvtest -o '$(GO_DIR)/dnv-agent-test' ./cmd/dnv-agent

pyunit: pb
	$(Q)cd '$(DNV_ROOT)' && failed=; for d in $(PYUNIT_DIRS); do \
		echo "== Python unit tests: $$d"; \
		python3 -B -m unittest discover -s "$$d" || failed="$$failed $$d"; \
	done; \
	if [ -n "$$failed" ]; then echo "make pyunit: failures in$$failed"; exit 1; fi; \
	echo "make pyunit: $(PYUNIT_DIRS) passed"

# ----------------------------------------------------------------- stage
#
# The test stages (README.md, section 4) are assembled by scripts/stage.sh from SPDK_DIR,
# the fork, BUILD_DIR (the product dnv_tgt and the Go agents among them), this folder (the
# Python classes in build/pb/ among it) and the repository root (the role start-up configs):
# scripts/stage-files.txt; they land in BUILD_DIR/stage-<kind>/.

STAGE_SH := $(DNV_ROOT)/scripts/stage.sh
ifneq ($(filter stage stage-nofork,$(MAKECMDGOALS)),)
ifeq ($(wildcard $(STAGE_SH)),)
$(error make stage needs scripts/stage.sh, which does not exist (yet))
endif
endif

stage: all mutants pb agents
	$(Q)bash '$(STAGE_SH)' --variant $(DNV_VARIANT) --spdk-dir '$(SPDK_DIR)' --build-dir '$(BUILD_DIR)' $(STAGE_ARGS)

# A dnv stage around the WITH_FORK=0 dnv_tgt (stock lvol), for diagnosis
# runs only; the rest of the stage comes from the normal build.
stage-nofork: all pb agents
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

DNV_CLEAN_ITEMS := obj lib bin product unit unit-logs gen fork forklib spdk fork-unit mutants mutants-build \
	nofork lint-rpc check .flags .audit .link.lock go pb pb.tmp.*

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

-include $(MODULE_OBJS:.o=.d) $(APP_OBJS:.o=.d) $(foreach m,$(DNV_NEW_MODULES),$(patsubst %.o,%.d,$(call mod_objs,$(m))))
-include $(MUTANT_APP_OBJS:.o=.d) $(foreach mu,$(DNV_MUTANTS_ALL),$(MUTANT_OBJS_$(mu):.o=.d))
-include $(foreach m,$(DNV_LINKED_MODULES),$(MUTANT_BASE_OBJS_$(m):.o=.d))
