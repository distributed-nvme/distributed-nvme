# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Prints the compiler and the compiler flags SPDK itself uses, by including
# SPDK's own make fragment from outside the tree (plan 5.5). The fork's
# sources are compiled with exactly these flags.
#
#   make -s -f mk/spdk-flags.mk SPDK_ROOT_DIR=<built SPDK tree> \
#        SPDK_GIT_COMMIT=<short id or empty> p-cc|p-cflags|p-ldflags|p-syslibs
#
# Pass SPDK_GIT_COMMIT on the command line: spdk.common.mk otherwise takes it
# from the git repository the make runs in.

include $(SPDK_ROOT_DIR)/mk/spdk.common.mk

.PHONY: p-cc p-cflags p-ldflags p-syslibs
p-cc: ; @echo $(CC)
p-cflags: ; @echo $(CFLAGS)
p-ldflags: ; @echo $(LDFLAGS)
p-syslibs: ; @echo $(SYS_LIBS)
