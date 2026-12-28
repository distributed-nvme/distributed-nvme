#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F6: what a host sees when a thin store is full (fixed by fork change 14,
# "bdev/lvol: complete ENOSPC as NVMe Capacity Exceeded", always on, no new RPC).
#
# DN1 (aio 256 MiB) -> CN store lvs6 (1 MiB clusters) -> thin lvol big (1 GiB) -> kernel host.
# The host writes 1 MiB chunks in order until a dd fails (the store has fewer clusters than the
# lvol). Then a single 4 KiB nvme-cli write goes to a never-written cluster.
#
# Cases (PASS = fixed behaviour):
#   dd_errno     the failing dd reports "No space left on device" (ENOSPC). Stock: lvol_op_comp
#                completes the blobstore's -ENOSPC as SPDK_BDEV_IO_STATUS_FAILED, which the
#                NVMe-oF target sends as Internal Device Error (sct 0 / sc 0x6), which Linux maps
#                to EIO, so dd says "Input/output error" -> FAIL.
#   nvme_status  nvme-cli prints Capacity Exceeded (sc 0x81) for the write. Stock: Internal -> FAIL.
#   readback     every chunk written before the store filled still reads back (PASS on stock too).
#
# Linux retries both Internal Error and Capacity Exceeded 5 times (a bdev cannot set DNR). The
# retries are immediate (CRD 0) and only the last failure is logged, so the failing dd is not
# noticeably slower. nvme-cli passthrough commands are not retried (REQ_FAILFAST_DRIVER).
#
# Evidence in the log: the per-bdev io_error counts show which layer failed. Stock: the lvol bdev
# completes its writes as "failed" and the base DN1n1 has no errors; the fork: "nvme_error".

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

dnv_init no_space_status

F6_CLUSTER=1048576   # bytes; one dd chunk = one cluster
F6_MAX_CHUNKS=320    # the base is 256 MiB, so the store must fill well before this
F6_PROBE_CLUSTER=768 # a cluster of the 1 GiB lvol that the fill loop never reaches

# kernel log lines since the marker this test wrote to /dev/kmsg
f6_dmesg_since_marker() {
	dmesg 2> /dev/null | awk -v m="$1" 'f; index($0, m) {f = 1}' | grep -i nvme | tail -n "${2:-20}" || true
}

no_space_status() {
	local free0 total0 free_after src i rc n_ok=0 fail_rc=-1 t0 t1 dd_secs="?"
	local dd_err="" nvme_out="" nvme_rc=-1 wz_out="" wz_rc=-1 bs lba pat marker
	local store_full=1

	dnv_start_dn 1 aio:256M
	dnv_start_cn
	dnv_cn_attach 1
	cn_rpc bdev_lvol_create_lvstore DN1n1 lvs6 -c $F6_CLUSTER
	cn_rpc bdev_lvol_create -l lvs6 -t big 1024
	dnv_export lvs6/big
	dnv_host_connect

	total0=$(dnv_lvs_field lvs6 total_data_clusters)
	free0=$(dnv_lvs_field lvs6 free_clusters)
	bs=$(blockdev --getss "$DNV_DEV")
	echo "F6: store lvs6 total_data_clusters=$total0 free_clusters=$free0; host dev $DNV_DEV, lba size $bs," \
		"max_sectors_kb=$(cat "/sys/block/${DNV_DEV#/dev/}/queue/max_sectors_kb" 2> /dev/null || echo '?')," \
		"nvme_core.max_retries=$(cat /sys/module/nvme_core/parameters/max_retries 2> /dev/null || echo '?')"

	# One random source; chunk i of the lvol gets source chunk i, so a prefix compare checks them all.
	src=$DNV_DIR/src.bin
	head -c $((F6_MAX_CHUNKS * F6_CLUSTER)) /dev/urandom > "$src"

	marker="dnv-F6-marker-$$-$(date +%s%N)"
	echo "$marker" > /dev/kmsg 2> /dev/null || true

	# Fill: one cluster per dd, in order, until one fails.
	xtrace_disable
	for ((i = 0; i < F6_MAX_CHUNKS; i++)); do
		t0=$(date +%s.%N)
		dd if="$src" of="$DNV_DEV" bs=$F6_CLUSTER count=1 skip=$i seek=$i oflag=direct conv=notrunc \
			status=none 2> "$DNV_DIR/dd.err" && rc=0 || rc=$?
		if ((rc != 0)); then
			t1=$(date +%s.%N)
			fail_rc=$rc
			dd_err=$(cat "$DNV_DIR/dd.err")
			dd_secs=$(awk -v a="$t0" -v b="$t1" 'BEGIN {printf "%.2f", b - a}')
			break
		fi
		n_ok=$((n_ok + 1))
	done
	xtrace_restore
	free_after=$(dnv_lvs_field lvs6 free_clusters)
	echo "F6: fill loop: $n_ok chunk(s) of 1 MiB written; failing dd index=$n_ok exit=$fail_rc" \
		"time=${dd_secs}s stderr: ${dd_err:-<none>}"
	echo "F6: free_clusters before=$free0 after=$free_after"
	echo "F6: kernel log after the failing dd:"
	f6_dmesg_since_marker "$marker" 12

	if ((fail_rc == -1)); then
		store_full=0
		echo "F6: no dd failed in $F6_MAX_CHUNKS MiB although the base is 256 MiB" >&2
	elif ! dnv_cn_alive || [[ ! $free_after =~ ^[0-9]+$ ]]; then
		# an empty answer would read as 0 in (( )), so check it is a number first
		store_full=0
		echo "F6: the CN did not answer after the fill (alive: $(dnv_cn_alive && echo yes || echo no)," \
			"free_after='$free_after'): cannot tell whether the store was full" >&2
	elif ((free_after != 0 || n_ok != free0)); then
		store_full=0
		echo "F6: the dd failed before the store was full (free_after=$free_after, n_ok=$n_ok," \
			"free0=$free0): not the condition under test" >&2
	fi

	# A single 4 KiB passthrough write into a never-written cluster.
	pat=$(dnv_mkpat probe)
	lba=$((F6_PROBE_CLUSTER * F6_CLUSTER / bs))
	echo "$marker-nvme" > /dev/kmsg 2> /dev/null || true
	nvme_out=$(nvme write "$DNV_DEV" -s "$lba" -c 0 -z "$bs" -d "$pat" 2>&1) && nvme_rc=0 || nvme_rc=$?
	echo "F6: nvme write -s $lba -c 0 -z $bs: exit=$nvme_rc output: $nvme_out"

	# Informational only (not a case): Write Zeroes to a never-written cluster of the full store.
	# On stock it allocates a cluster, so it fails like a write; with the fork's Write Zeroes
	# shortcut (fork changes 11 to 13) it may succeed without allocating.
	wz_out=$(nvme write-zeroes "$DNV_DEV" -s "$((lba + F6_CLUSTER / bs))" -c 0 2>&1) && wz_rc=0 || wz_rc=$?
	echo "F6: (info) nvme write-zeroes -s $((lba + F6_CLUSTER / bs)) -c 0: exit=$wz_rc output: $wz_out"
	echo "F6: kernel log after the nvme-cli commands:"
	f6_dmesg_since_marker "$marker-nvme" 6

	echo "F6: io_error counts per bdev status (the lvol bdev, then the base DN1n1):"
	cn_rpc bdev_get_iostat --names "lvs6/big,DN1n1" |
		jq -c '.bdevs[] | {name, num_write_ops, io_error}' || true

	echo "F6: CN log lines about the failure (if any):"
	grep -iE 'ENOSPC|no space|capacity|cluster|error' "$DNV_CN_LOG" | tail -n 20 || true

	# Case: dd_errno
	if ((store_full == 0)); then
		dnv_result dd_errno INCONCLUSIVE "store-full-not-confirmed-at-failure n_ok=$n_ok free0=$free0 free_after=$free_after dd_exit=$fail_rc stderr='$dd_err'"
	elif [[ $dd_err == *"No space left on device"* ]]; then
		dnv_result dd_errno PASS "dd at chunk $n_ok (store full, free0=$free0) failed with ENOSPC in ${dd_secs}s: '$dd_err'"
	else
		dnv_result dd_errno FAIL "dd at chunk $n_ok (store full, free0=$free0) failed in ${dd_secs}s without ENOSPC: '$dd_err'"
	fi

	# Case: nvme_status
	if ((store_full == 0)); then
		dnv_result nvme_status INCONCLUSIVE "store-full-not-confirmed exit=$nvme_rc output='$nvme_out'"
	# nvme-cli 2.16 (libnvme) prints "Capacity Exceeded: ...(0x81)"; older versions CAPACITY_EXCEEDED
	elif ((nvme_rc != 0)) && grep -qiE 'capacity[ _]exceeded|\(0x81\)' <<< "$nvme_out"; then
		dnv_result nvme_status PASS "nvme write to unallocated LBA $lba: $nvme_out"
	else
		dnv_result nvme_status FAIL "nvme write to unallocated LBA $lba: exit=$nvme_rc '$nvme_out' (want Capacity Exceeded, sc 0x81)"
	fi

	# Case: readback of the chunks written before the store filled
	if ((n_ok == 0)); then
		dnv_result readback FAIL "no chunk was written"
	else
		rc=0
		dd if="$DNV_DEV" of="$DNV_DIR/readback.bin" bs=$F6_CLUSTER count=$n_ok iflag=direct status=none \
			2> "$DNV_DIR/rd.err" || rc=$?
		if ((rc != 0)); then
			dnv_result readback FAIL "read of $n_ok MiB failed (exit $rc): $(cat "$DNV_DIR/rd.err")"
		elif cmp -n $((n_ok * F6_CLUSTER)) "$src" "$DNV_DIR/readback.bin" > "$DNV_DIR/cmp.out" 2>&1; then
			dnv_result readback PASS "all $n_ok MiB written before the store filled read back"
		else
			dnv_result readback FAIL "mismatch in the first $n_ok MiB: $(head -n 1 "$DNV_DIR/cmp.out")"
		fi
	fi
	rm -f "$src" "$DNV_DIR/readback.bin"

	dnv_unexport
}

run_test "dnv_no_space_status" no_space_status
dnv_finish
