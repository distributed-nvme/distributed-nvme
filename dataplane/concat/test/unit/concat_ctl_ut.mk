# concat_ctl_ut #includes dnv_concat.c, dnv_concat_io.c and dnv_concat_rpc.c;
# it writes and parses the status JSON with SPDK's JSON library (the JSON-RPC
# server and the bdev layer are faked by the test).
concat_ctl_ut_SRCS :=
concat_ctl_ut_PKGS := spdk_ut spdk_ut_mock spdk_thread spdk_json spdk_util spdk_log
