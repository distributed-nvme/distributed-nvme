# tgt_probe_ut #includes app/dnv_tgt/dnv_tgt_probe.c and SPDK's
# ut_multithread.c; it decodes the params and writes the answers with SPDK's
# JSON library (the JSON-RPC server and the bdev layer are faked by the test).
tgt_probe_ut_SRCS :=
tgt_probe_ut_CFLAGS := -I$(DNV_ROOT)/app/dnv_tgt
tgt_probe_ut_PKGS := spdk_ut spdk_ut_mock spdk_thread spdk_json spdk_util spdk_log
