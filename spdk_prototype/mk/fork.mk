# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# The blobstore fork (blobstore/spdk: SPDK's lib/blob, lib/lvol and
# module/bdev/lvol with the dnv series on top) built against the unmodified
# SPDK in SPDK_DIR. Included by the top-level Makefile after
# mk/dnv.mk. Everything lands in BUILD_DIR:
#
#   gen/spdk_internal/rpc_autogen.h   the fork's RPC decoders, generated
#   fork/obj/<lib>_<file>.o .d .dep   the fork's objects
#   forklib/libspdk_{blob,lvol,bdev_lvol}.a   the same, under SPDK's names
#   spdk/<name>/<name>                spdk_tgt nvmf_tgt bdevperf bdev_svc esnap
#                                     built by SPDK's Makefiles, fork-linked
#   fork-unit/<name>/<name>           blob_ut lvol_ut vbdev_lvol_ut
#
# "-L precedence": the fork's archives carry SPDK's own library names
# and their folder comes first on the link path, so every -lspdk_blob,
# -lspdk_lvol and -lspdk_bdev_lvol that pkg-config or SPDK's make fragments
# emit resolves to the fork. No flag is filtered and no SPDK make logic is
# copied. The guard and the nm audit check the result.

FORK := $(DNV_ROOT)/blobstore/spdk
FORK_GUARD := $(DNV_ROOT)/scripts/fork-guard.py
# The audit runs through bash (a checkout may have lost its executable bits);
# NM_AUDIT_SH is the file, for prerequisites.
NM_AUDIT_SH := $(DNV_ROOT)/scripts/nm-audit.sh
NM_AUDIT := bash $(NM_AUDIT_SH)
SPDK_EXT_MK := $(DNV_ROOT)/mk/spdk-ext.mk

# ------------------------------------------------- generated RPC decoders
#
# vbdev_lvol_rpc.c includes spdk_internal/rpc_autogen.h, which SPDK generates
# from schema/schema.yaml; the stock header does not know the fork's RPCs.
# SPDK's own generator (scripts/genrpc.py and its template) makes the fork's
# header from the fork's schema; its folder comes first on the include path.
# The header does not depend on the variant.
#
# Self-check: the SHA-256 of the header that the fork's schema generates.
# It changes only when the fork's schema is changed on purpose: then
# put the value the failing build prints here first, and only then run
# "make lint-rpc", which needs the header and stops at the same check until
# the value is in (blobstore/README.md, "How to add an RPC").
RPC_AUTOGEN_SHA256 := e433eec926e6b63c283b48247832531772ac7c09728b85f273e4e6c91eace4f0

GEN_DIR := $(BUILD_DIR)/gen
GEN_HDR := $(GEN_DIR)/spdk_internal/rpc_autogen.h
GEN_SCHEMA := $(FORK)/schema/schema.yaml
GEN_INPUTS := $(GEN_SCHEMA) $(SPDK_DIR)/scripts/genrpc.py \
	$(SPDK_DIR)/include/spdk_internal/rpc_autogen.h.jinja2

# python3 -B: no .pyc files are written into the SPDK tree. Runs in the
# output folder, so nothing in the caller's folder shadows SPDK's modules.
GENRPC_PY := import sys, yaml; sys.path.insert(0, sys.argv[1] + "/scripts"); import genrpc; \
	print(genrpc.generate_rpcs(yaml.safe_load(open(sys.argv[2], encoding="utf-8"))))

# $(call fork_gen_header,<output file>): generate and check the SHA-256.
define fork_gen_header
	$(Q)mkdir -p $(dir $(1))
	$(Q)cd $(dir $(1)) && python3 -B -c '$(GENRPC_PY)' '$(SPDK_DIR)' '$(GEN_SCHEMA)' > '$(1).tmp'
	$(Q)sum=$$(sha256sum < '$(1).tmp' | cut -d' ' -f1); \
	if [ "$$sum" != "$(RPC_AUTOGEN_SHA256)" ]; then \
		echo "error: the generated $(notdir $(1)) has SHA-256 $$sum,"; \
		echo "       expected $(RPC_AUTOGEN_SHA256) (RPC_AUTOGEN_SHA256 in mk/fork.mk)."; \
		echo "       Kept as $(1).tmp. If blobstore/spdk/schema/schema.yaml was changed on"; \
		echo "       purpose, compare the two headers, put $$sum into RPC_AUTOGEN_SHA256,"; \
		echo "       then run 'make lint-rpc' (blobstore/README.md, 'How to add an RPC')."; \
		exit 1; fi
	$(Q)mv -f '$(1).tmp' '$(1)'
endef

$(GEN_HDR): $(GEN_INPUTS) | $(DNV_BUILD_MARKER)
	@echo "  GEN     $(call dnv_rel,$@)"
	$(call fork_gen_header,$@)

# ------------------------------------------------------- fork objects
#
# The fork's sources are compiled exactly as an in-tree build compiles them:
# with SPDK's own compiler and flags (read through mk/spdk-flags.mk), from
# inside their folder with a relative file name, so that __FILE__ (printed in
# SPDK's log lines) reads "blobstore.c". Include order is the point:
# generated folder, the fork's include/, then SPDK's flags (which carry
# SPDK's include/; the fork needs non-public headers, so the source include/,
# not build/include).
#
# The .d files name the files of the compile folder by relative path. Each
# compile also writes a .dep copy with those paths made absolute; make reads
# the .dep files, the guard reads the .d files (resolving them itself).

FORK_BUILD := $(BUILD_DIR)/fork
FORK_OBJ_DIR := $(FORK_BUILD)/obj
FORKLIB_DIR := $(BUILD_DIR)/forklib
FORK_FLAGS_FILE := $(FORK_BUILD)/.flags/fork.cflags

# The three libraries, SPDK's names, and their folders in the fork.
FORK_LIBS := blob lvol bdev_lvol
FORK_DIR_blob := lib/blob
FORK_DIR_lvol := lib/lvol
FORK_DIR_bdev_lvol := module/bdev/lvol

# Sources: C_SRCS of the fork's own Makefile in each folder (seven files:
# blobstore.c request.c zeroes.c blob_bs_dev.c, lvol.c, vbdev_lvol.c
# vbdev_lvol_rpc.c).
fork_srcs = $(strip $(shell sed -n 's/^C_SRCS[[:space:]]*[:+]\{0,1\}=//p' '$(FORK)/$(FORK_DIR_$(1))/Makefile' 2>/dev/null))
$(foreach l,$(FORK_LIBS),$(eval FORK_SRCS_$(l) := $(call fork_srcs,$(l))))
$(foreach l,$(FORK_LIBS),$(if $(FORK_SRCS_$(l)),,$(error no C_SRCS found in $(FORK)/$(FORK_DIR_$(l))/Makefile)))
$(foreach l,$(FORK_LIBS),$(eval FORK_OBJS_$(l) := $(patsubst %.c,$(FORK_OBJ_DIR)/$(l)_%.o,$(FORK_SRCS_$(l)))))
FORK_OBJS := $(foreach l,$(FORK_LIBS),$(FORK_OBJS_$(l)))
FORKLIB_ARCHIVES := $(foreach l,$(FORK_LIBS),$(FORKLIB_DIR)/libspdk_$(l).a)

# SPDK's compiler and flags, read once and only when a fork object is built.
# SPDK_GIT_COMMIT is passed so that SPDK's fragment does not take this
# repository's commit (mk/dnv.mk).
FORK_SPDK_FLAGS_CMD = MAKEFLAGS= $(MAKE) -s --no-print-directory -f $(DNV_ROOT)/mk/spdk-flags.mk \
	SPDK_ROOT_DIR=$(SPDK_DIR) SPDK_GIT_COMMIT=$(SPDK_GIT_COMMIT)
FORK_SPDK_CC = $(eval FORK_SPDK_CC := $$(shell $(FORK_SPDK_FLAGS_CMD) p-cc))$(FORK_SPDK_CC)
FORK_SPDK_CFLAGS = $(eval FORK_SPDK_CFLAGS := $$(shell $(FORK_SPDK_FLAGS_CMD) p-cflags))$(FORK_SPDK_CFLAGS)
FORK_INC := -I$(GEN_DIR) -I$(FORK)/include
# The sources compile by relative name, but headers come through absolute -I
# folders: the generated rpc_autogen.h logs with __FILE__. The maps make that
# "spdk_internal/rpc_autogen.h" (as in SPDK's include/), and anything else of
# this folder relative to it; the code does not change. (gcc 13 does not apply
# them to the sanitizers' own location strings.)
FORK_PREFIX_MAP := $(DNV_PREFIX_MAP) -ffile-prefix-map=$(GEN_DIR)/=
FORK_CC_LINE = $(FORK_SPDK_CC) $(FORK_INC) $(FORK_SPDK_CFLAGS) $(DNV_WERROR_FLAG) $(FORK_PREFIX_MAP)

$(eval $(call dnv_flags_rule,$(FORK_FLAGS_FILE),$$(FORK_CC_LINE)))

# $(call fork_lib_rules,<lib>): objects and archive of one fork library.
define fork_lib_rules
$$(FORK_OBJ_DIR)/$(1)_%.o: $$(FORK)/$$(FORK_DIR_$(1))/%.c $$(FORK_FLAGS_FILE) | $$(GEN_HDR)
	@mkdir -p $$(@D)
	@echo "  CC      blobstore/spdk/$$(FORK_DIR_$(1))/$$*.c"
	$$(Q)cd '$$(FORK)/$$(FORK_DIR_$(1))' && $$(FORK_CC_LINE) -MMD -MP -MF $$(@:.o=.d) -c $$*.c -o $$@
	$$(Q)sed -e 's#\(^\|[[:space:]]\)\([^/[:space:]\\]\)#\1$$(FORK)/$$(FORK_DIR_$(1))/\2#g' \
		$$(@:.o=.d) > $$(@:.o=.dep)

# The guard runs before anything is archived: a stock-header object never
# reaches a library. The .d files name the compile folder's files by
# relative path: -C gives the guard that folder.
$$(FORK_BUILD)/.guard-$(1).ok: $$(FORK_OBJS_$(1)) $$(FORK_GUARD)
	$$(Q)python3 -B $$(FORK_GUARD) --spdk $$(SPDK_DIR) --fork $$(FORK) --label "fork objects of $$(FORK_DIR_$(1))" \
		-C $$(FORK)/$$(FORK_DIR_$(1)) $$(FORK_OBJS_$(1):.o=.d)
	$$(Q)touch $$@

$$(FORKLIB_DIR)/libspdk_$(1).a: $$(FORK_OBJS_$(1)) $$(FORK_BUILD)/.guard-$(1).ok
	@mkdir -p $$(@D)
	@echo "  AR      $$(call dnv_rel,$$@)"
	$$(Q)rm -f $$@
	$$(Q)$$(AR) rcs $$@ $$(FORK_OBJS_$(1))
endef
$(foreach l,$(FORK_LIBS),$(eval $(call fork_lib_rules,$(l))))

# All seven at once (make check).
FORK_GUARD_ARGS := $(foreach l,$(FORK_LIBS),-C $(FORK)/$(FORK_DIR_$(l)) $(FORK_OBJS_$(l):.o=.d))

-include $(FORK_OBJS:.o=.dep)

# ------------------------------------- SPDK's programs and the unit tests
#
# Built by SPDK's own Makefiles, run from an output folder of ours through
# mk/spdk-ext.mk (sources found by "vpath %.c"; CFLAGS and LDFLAGS from the
# environment, so SPDK appends its own after ours). The make always runs
# (FORCE) and decides itself what is out of date. Two steps: the objects in
# parallel, then the link under the link lock. When the flags or SPDK_DIR
# change, the folder's objects are removed first: SPDK's rules do not track
# flags.
#
# __FILE__: the program's source folder is mapped to nothing (as in an
# in-tree build: "bdevperf.c"), and DNV_ROOT to nothing for files included
# from elsewhere in this folder ("blobstore/spdk/lib/lvol/lvol.c").

SPDK_PROGS := spdk_tgt nvmf_tgt bdevperf bdev_svc esnap
SPDK_PROG_DIR_spdk_tgt := app/spdk_tgt
SPDK_PROG_DIR_nvmf_tgt := app/nvmf_tgt
SPDK_PROG_DIR_bdevperf := examples/bdev/bdevperf
SPDK_PROG_DIR_bdev_svc := test/app/bdev_svc
SPDK_PROG_DIR_esnap := test/lvol/esnap
SPDK_PROG_BINS := $(foreach p,$(SPDK_PROGS),$(BUILD_DIR)/spdk/$(p)/$(p))

# esnap (a unit-test style program) compiles lvol.c and vbdev_lvol.c into
# itself and names the blob archive by file path: it needs the fork's include
# folders, and -Werror like the unit tests.
FORK_SRC_INC := -I$(GEN_DIR) -I$(FORK)/include -I$(FORK)/lib -I$(FORK)/module
spdk_prog_cflags = $(DNV_PREFIX_MAP) -ffile-prefix-map=$(SPDK_DIR)/$(SPDK_PROG_DIR_$(1))/= \
	$(if $(filter esnap,$(1)),$(FORK_SRC_INC) $(DNV_WERROR_FLAG))

FORK_UTS := blob_ut lvol_ut vbdev_lvol_ut
FORK_UT_DIR_blob_ut := test/unit/lib/blob/blob.c
FORK_UT_DIR_lvol_ut := test/unit/lib/lvol/lvol.c
FORK_UT_DIR_vbdev_lvol_ut := test/unit/lib/bdev/vbdev_lvol.c
FORK_UT_BINS := $(foreach u,$(FORK_UTS),$(BUILD_DIR)/fork-unit/$(u)/$(u))

# The unit tests: SPDK's unit-test Makefile, the fork's test source. -I of the
# fork's lib/ and module/ makes "blob/blobstore.c", "lvol/lvol.c" and
# "bdev/lvol/vbdev_lvol.c" resolve to the fork; -I of SPDK's folder of the
# same test supplies the helper files next to it that the series does not
# touch (../bs_dev_common.c, ext_dev.c, esnap_dev.c).
fork_ut_cflags = $(FORK_SRC_INC) -I$(SPDK_DIR)/$(FORK_UT_DIR_$(1)) $(DNV_WERROR_FLAG) \
	$(DNV_PREFIX_MAP) -ffile-prefix-map=$(FORK)/$(FORK_UT_DIR_$(1))/=

# $(call spdk_ext_rules,<name>,<out dir>,<SPDK makefile dir>,<source dir>,<CFLAGS>,<LDFLAGS>,<FORKLIB>,<prereqs>)
define spdk_ext_rules
$(2)/$(1): $(8) FORCE
	@mkdir -p $$(@D)
	$$(Q)new='SPDK_ROOT_DIR=$$(SPDK_DIR) CFLAGS=$(strip $(5)) LDFLAGS=$(strip $(6)) FORKLIB=$(7) SPDK_GIT_COMMIT=$$(SPDK_GIT_COMMIT)'; \
	if [ "$$$$(cat '$(2)/.dnv-flags' 2>/dev/null)" != "$$$$new" ]; then \
		rm -f '$(2)'/*.o '$(2)'/*.d '$(2)'/*.d.tmp '$$@'; printf '%s\n' "$$$$new" > '$(2)/.dnv-flags'; fi
	$$(Q)cd '$(2)' && CFLAGS='$(strip $(5))' LDFLAGS='$(strip $(6))' $$(MAKE) --no-print-directory \
		-f $$(SPDK_EXT_MK) SPDK_ROOT_DIR=$$(SPDK_DIR) SPDK_MAKEFILE=$$(SPDK_DIR)/$(3)/Makefile \
		SRC_DIR=$(4) FORKLIB=$(7) SPDK_GIT_COMMIT=$$(SPDK_GIT_COMMIT) dnv-objs
	$$(Q)cd '$(2)' && CFLAGS='$(strip $(5))' LDFLAGS='$(strip $(6))' $$(DNV_LINK_LOCK) $$(MAKE) --no-print-directory \
		-f $$(SPDK_EXT_MK) SPDK_ROOT_DIR=$$(SPDK_DIR) SPDK_MAKEFILE=$$(SPDK_DIR)/$(3)/Makefile \
		SRC_DIR=$(4) FORKLIB=$(7) SPDK_GIT_COMMIT=$$(SPDK_GIT_COMMIT) all
	$$(Q)test -x '$$@' || { echo "error: SPDK's make did not produce $$@"; exit 1; }

$(2)/.guard.ok: $(2)/$(1) $$(FORK_GUARD)
	$$(Q)python3 -B $$(FORK_GUARD) --spdk $$(SPDK_DIR) --fork $$(FORK) --label "$(1)" $(2)/*.d
	$$(Q)touch $$@
endef

$(foreach p,$(SPDK_PROGS),$(eval $(call spdk_ext_rules,$(p),$(BUILD_DIR)/spdk/$(p),$(SPDK_PROG_DIR_$(p)),$(SPDK_DIR)/$(SPDK_PROG_DIR_$(p)),$(call spdk_prog_cflags,$(p)),-L$(FORKLIB_DIR),$(FORKLIB_DIR),$(FORKLIB_ARCHIVES) $(GEN_HDR))))
$(foreach u,$(FORK_UTS),$(eval $(call spdk_ext_rules,$(u),$(BUILD_DIR)/fork-unit/$(u),$(FORK_UT_DIR_$(u)),$(FORK)/$(FORK_UT_DIR_$(u)),$(call fork_ut_cflags,$(u)),,,$(GEN_HDR))))

# The nm audit of each fork-linked SPDK program (paths relative to BUILD_DIR).
define spdk_prog_audit_rule
$(BUILD_DIR)/spdk/$(1)/.audit.ok: $(BUILD_DIR)/spdk/$(1)/$(1) $$(NM_AUDIT_SH)
	$$(Q)cd $$(BUILD_DIR) && $$(NM_AUDIT) fork spdk/$(1)/$(1)
	$$(Q)touch $$@
endef
$(foreach p,$(SPDK_PROGS),$(eval $(call spdk_prog_audit_rule,$(p))))

SPDK_PROG_STAMPS := $(foreach p,$(SPDK_PROGS),$(BUILD_DIR)/spdk/$(p)/.guard.ok $(BUILD_DIR)/spdk/$(p)/.audit.ok)
FORK_UT_STAMPS := $(foreach u,$(FORK_UTS),$(BUILD_DIR)/fork-unit/$(u)/.guard.ok)

# ------------------------------------------------------- make lint-rpc
#
# A second check besides the header's checksum: an overlay tree with real copies of SPDK's
# generator, CLI, python package, template and every *rpc.c, with the fork's
# files laid over, so that SPDK's consistency lints (schema against the
# Python CLI, the C registrations and the documentation examples) run on the
# fork. The check to run after changing the fork's schema, CLI or RPC file.
LINT_RPC_DIR := $(BUILD_DIR)/lint-rpc

.PHONY: lint-rpc
lint-rpc: $(GEN_HDR)
	$(Q)bash $(DNV_ROOT)/scripts/lint-rpc.sh --spdk-dir '$(SPDK_DIR)' --fork-dir '$(FORK)' \
		--out-dir '$(LINT_RPC_DIR)' --expect '$(GEN_HDR)'
