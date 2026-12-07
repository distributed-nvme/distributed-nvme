# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Builds one SPDK program or unit test with SPDK's own Makefile, out of the
# SPDK tree (plan 5.7, 5.8). The make runs in an output folder of ours;
# objects, .d files and the binary land there. Nothing is written into SPDK.
#
#   cd <output folder> && CFLAGS=... LDFLAGS=... make -f mk/spdk-ext.mk \
#       SPDK_ROOT_DIR=<built SPDK tree> SPDK_MAKEFILE=<SPDK's Makefile of it> \
#       SRC_DIR=<folder of its .c files> [FORKLIB=<folder of the fork's
#       libspdk_*.a>] SPDK_GIT_COMMIT=<id or empty> [all | dnv-objs]
#
# CFLAGS and LDFLAGS come from the environment: SPDK appends to them with
# "+=" (on the command line they would replace SPDK's own flags), so ours go
# first: the fork's include folders before SPDK's, -L<forklib> before
# SPDK's build/lib.
#
# Only .c files are searched in SRC_DIR ("vpath %.c", not VPATH): with VPATH,
# make also looks there for the objects and the binary, and an SPDK tree
# that was built in place has them (stock esnap.o, bdev_svc, ...). Make could
# then take the in-tree, stock file as up to date instead of building ours.
#
# With FORKLIB:
#  - programs that name SPDK's archives by file path (unit-test style, like
#    test/lvol/esnap) get the fork's archive of the same name instead; LIBS
#    is expanded when the link recipe runs, so this later assignment counts;
#  - the binary depends on the fork's archives, so it is relinked when they
#    change (SPDK's own rule only knows SPDK's archives).

include $(SPDK_MAKEFILE)

vpath %.c $(SRC_DIR)

ifneq ($(FORKLIB),)
DNV_FORKLIB_ARCHIVES := $(wildcard $(FORKLIB)/libspdk_*.a)
SPDK_LIB_FILES := $(foreach f,$(SPDK_LIB_FILES),$(if $(filter $(notdir $(f)),$(notdir $(DNV_FORKLIB_ARCHIVES))),$(FORKLIB)/$(notdir $(f)),$(f)))
$(APP): $(DNV_FORKLIB_ARCHIVES)
endif

# The objects only (compiled in parallel; the link then runs alone).
.PHONY: dnv-objs
dnv-objs: $(OBJS)
	@:
