# owner_ut mocks SPDK's thread and bdev calls itself; it links owner.c and
# the pure format code, plus SPDK's util (crc32c) and log libraries.
owner_ut_SRCS := dnv_mirror_owner.c dnv_mirror_format.c
owner_ut_PKGS := spdk_util spdk_log
