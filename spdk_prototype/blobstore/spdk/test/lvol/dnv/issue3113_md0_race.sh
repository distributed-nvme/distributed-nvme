#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
# Copied from the reproducer posted in spdk/spdk#3113 (2026-10-21)
#
# Reproducer: an extent page is written over md page 0 (the lvolstore super
# blob) when a snapshot is created while a cluster allocation of the lvol is
# in flight. After a restart the lvolstore fails to load with
#   blob_parse: *ERROR*: Blobid (0x100000000) doesn't match what's in metadata (0x...)
# In a debug build bdevperf instead aborts on
#   blob_insert_cluster_msg: Assertion `ctx->extent_page != 0' failed.
#
# bdevperf writes randomly to a thin lvol (32 KiB clusters, so most writes
# allocate a cluster) from several cores while bdev_lvol_snapshot runs in a
# loop. After each round md page 0 is checked in the backing file and the
# lvolstore is reloaded with spdk_tgt.
#
# Usage: sudo SPDK_DIR=/path/to/built/spdk ./repro-md0.sh
# Env: WORK (scratch dir, default /tmp/blob-md0-repro), ROUNDS (10),
#      RUNTIME (seconds per round, 20), SNAP_INTERVAL (seconds, 0.2),
#      CORES (bdevperf core mask, 0xF), APP_OPTS (extra app options, e.g.
#      "--no-huge -s 2048" when no hugepages are configured).

set -u

SPDK_DIR=${SPDK_DIR:?set SPDK_DIR to a built SPDK tree}
WORK=${WORK:-/tmp/blob-md0-repro}
ROUNDS=${ROUNDS:-10}
RUNTIME=${RUNTIME:-20}
SNAP_INTERVAL=${SNAP_INTERVAL:-0.2}
CORES=${CORES:-0xF}
APP_OPTS=${APP_OPTS:-}

export PYTHONPATH=$SPDK_DIR/python${PYTHONPATH:+:$PYTHONPATH}
SOCK=$WORK/spdk.sock
FILE=$WORK/aio.img
mkdir -p "$WORK"

rpc() { "$SPDK_DIR/scripts/rpc.py" -s "$SOCK" "$@"; }

wait_for_rpc() {
	local i
	for ((i = 0; i < 100; i++)); do
		rpc -t 1 spdk_get_version > /dev/null 2>&1 && return 0
		kill -0 "$1" 2> /dev/null || return 1
		sleep 0.2
	done
	return 1
}

stop_app() {
	rpc spdk_kill_instance SIGINT > /dev/null 2>&1
	wait "$1"
}

# Prints the id stored in md page 0 and the super blob id; returns 1 if they
# differ, i.e. md page 0 no longer holds the lvolstore super blob.
check_md_page0() {
	python3 - "$FILE" << 'EOF'
import struct, sys
f = open(sys.argv[1], 'rb')
sb = f.read(4096)
super_blob, = struct.unpack_from('<Q', sb, 20)
md_start, = struct.unpack_from('<I', sb, 48)
md_page_size, = struct.unpack_from('<I', sb, 92)
f.seek(md_start * (md_page_size or 4096))
page0_id, = struct.unpack_from('<Q', f.read(8))
print('md page 0 holds blob 0x%x, super blob is 0x%x' % (page0_id, super_blob))
sys.exit(0 if page0_id == super_blob else 1)
EOF
}

for ((round = 1; round <= ROUNDS; round++)); do
	rm -f "$FILE" "$SOCK"
	truncate -s 32G "$FILE"

	"$SPDK_DIR/build/examples/bdevperf" -z -r "$SOCK" -m "$CORES" -C -T lvs0/lvol0 \
		-q 32 -o 4096 -w randwrite -t "$RUNTIME" $APP_OPTS > "$WORK/bdevperf.$round.log" 2>&1 &
	perf_pid=$!
	wait_for_rpc $perf_pid || {
		echo "bdevperf did not start, see $WORK/bdevperf.$round.log"
		exit 2
	}

	rpc bdev_aio_create "$FILE" aio0 4096 > /dev/null
	rpc bdev_lvol_create_lvstore -c 32768 aio0 lvs0 > /dev/null
	rpc bdev_lvol_create -l lvs0 -t lvol0 256 > /dev/null

	"$SPDK_DIR/examples/bdev/bdevperf/bdevperf.py" -s "$SOCK" -t $((RUNTIME + 60)) \
		perform_tests > "$WORK/perform_tests.$round.log" 2>&1 &
	tests_pid=$!

	snaps=0
	while kill -0 $tests_pid 2> /dev/null && kill -0 $perf_pid 2> /dev/null; do
		rpc bdev_lvol_snapshot lvs0/lvol0 "snap$snaps" > /dev/null 2>&1 && ((snaps++))
		sleep "$SNAP_INTERVAL"
	done
	wait $tests_pid

	if ! kill -0 $perf_pid 2> /dev/null; then
		wait $perf_pid
		echo "round $round: bdevperf exited during the run (rc=$?) after $snaps snapshots:"
		grep -E "Assertion|ERROR" "$WORK/bdevperf.$round.log" | head -5
		echo "REPRODUCED (see $WORK/bdevperf.$round.log)"
		exit 1
	fi
	stop_app $perf_pid

	md0=$(check_md_page0)
	md0_rc=$?

	# Reload the lvolstore.
	rm -f "$SOCK"
	"$SPDK_DIR/build/bin/spdk_tgt" -r "$SOCK" -m 0x1 $APP_OPTS > "$WORK/reload.$round.log" 2>&1 &
	tgt_pid=$!
	wait_for_rpc $tgt_pid || {
		echo "spdk_tgt did not start, see $WORK/reload.$round.log"
		exit 2
	}
	rpc bdev_aio_create "$FILE" aio0 4096 > /dev/null
	rpc bdev_wait_for_examine > /dev/null
	lvstores=$(rpc bdev_lvol_get_lvstores | python3 -c 'import json, sys; print(len(json.load(sys.stdin)))')
	stop_app $tgt_pid

	echo "round $round: $snaps snapshots; $md0; lvstores loaded after restart: $lvstores"
	if ((md0_rc != 0 || lvstores != 1)); then
		grep -E "blob_parse|lvs_load|ERROR" "$WORK/reload.$round.log" | head -5
		echo "REPRODUCED in round $round"
		exit 1
	fi
done
echo "not reproduced in $ROUNDS rounds"
