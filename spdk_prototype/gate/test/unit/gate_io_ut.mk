# gate_io_ut #includes dnv_gate.c, dnv_gate_io.c and dnv_gate_rpc.c; the bdev
# layer and the JSON-RPC server are faked by the test (gate_ut_fakes.h).
gate_io_ut_SRCS :=
gate_io_ut_PKGS := spdk_ut spdk_ut_mock spdk_thread spdk_json spdk_util spdk_log
