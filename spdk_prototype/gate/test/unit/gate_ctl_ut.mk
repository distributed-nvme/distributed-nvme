# gate_ctl_ut #includes dnv_gate.c, dnv_gate_io.c and dnv_gate_rpc.c; it
# writes and parses the status JSON with SPDK's JSON library (the JSON-RPC
# server and the bdev layer are faked by the test, gate_ut_fakes.h).
gate_ctl_ut_SRCS :=
gate_ctl_ut_PKGS := spdk_ut spdk_ut_mock spdk_thread spdk_json spdk_util spdk_log
