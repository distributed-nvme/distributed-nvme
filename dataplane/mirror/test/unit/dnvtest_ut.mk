# dnvtest_ut #includes app/dnv_tgt/dnvtest.c.
dnvtest_ut_SRCS :=
dnvtest_ut_CFLAGS := -I$(DNV_ROOT)/app/dnv_tgt -I$(DNV_ROOT)/mirror/module/include
dnvtest_ut_PKGS := spdk_ut spdk_bdev spdk_jsonrpc spdk_rpc spdk_thread spdk_util spdk_log spdk_env_dpdk
