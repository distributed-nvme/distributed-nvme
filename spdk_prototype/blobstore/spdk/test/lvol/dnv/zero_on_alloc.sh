#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F1: old bytes in a new thin cluster, and Write Zeroes on never-written space (fork changes 11
# to 13).
#
# CN only: aio base (256 MiB, --fallocate) in the CN process -> store lvs1 (1 MiB clusters,
# --clear-method none, so creation does not unmap the data area) -> lvols exported over NVMe/TCP
# to the kernel host. zero-on-allocate is turned on through bdev_lvol_set_options when the build
# has it (fork change 13); stock v26.09 runs without it.
#
# Cases (PASS = fixed behavior):
#   old_bytes     a thick lvol (-c none) fills every free cluster with 0xA5 and is deleted; a new
#                 thin lvol's first 4 KiB write must leave the rest of its cluster reading zeros.
#   wz_noop       nvme write-zeroes on never-written clusters of a thin lvol (a whole cluster, and
#                 4 KiB inside another one) must not allocate, and the ranges must read zeros.
#   wz_allocated  control: Write Zeroes of 4 KiB inside an allocated cluster zeroes just that 4 KiB.
# Expected on stock: old_bytes FAIL (0xA5 visible), wz_noop FAIL (clusters allocated),
# wz_allocated PASS. With the fork's zero-on-allocate: all PASS.
#
# The script also checks that the host's Write Zeroes reaches the lvol as a native WRITE_ZEROES:
# ONCS bit 3 on the controller, supported_io_types.write_zeroes on the lvol bdev, the lvol's
# num_write_ops unchanged across the command (a bdev-layer emulation would count writes), and, in
# debug builds, the blobstore's "Claiming cluster" debug lines while the command runs.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

export LC_ALL=C

dnv_init zero_on_alloc

ZOA_CLUSTER=1048576
ZOA_BLK=4096
ZOA_BPC=$((ZOA_CLUSTER / ZOA_BLK)) # blocks per cluster (256)
ZOA_LVS=lvs1
ZOA_ON=0
ZOA_WZ_RC=0
ZOA_WZ_OUT=
# bs_allocate_cluster's debug line, one per cluster allocation (debug builds, flag "blob")
ZOA_CLAIM_RE='Claiming cluster [0-9]* for blob'

# ---------------------------------------------------------------------------
# local helpers (prefix zoa_)

zoa_free() { dnv_lvs_field "$ZOA_LVS" free_clusters; }

# zoa_bdev_writes BDEV: num_write_ops of the bdev
zoa_bdev_writes() { cn_rpc bdev_get_iostat --names "$1" | jq -r '.bdevs[0].num_write_ops'; }

# zoa_count_byte FILE OCTAL: number of bytes equal to \OCTAL in FILE
zoa_count_byte() { tr -cd "\\$2" < "$1" | wc -c; }

# zoa_nonzero FILE: number of non-zero bytes in FILE
zoa_nonzero() { tr -d '\000' < "$1" | wc -c; }

# zoa_fill_a5 MIB: write 0xA5 over the first MIB MiB of $DNV_DEV (direct IO); dd's status
zoa_fill_a5() {
	dd if=/dev/zero bs=1M count="$1" status=none | tr '\000' '\245' |
		dd of="$DNV_DEV" bs=1M iflag=fullblock oflag=direct status=none
}

# zoa_wz START_BLOCK NLB0: one NVMe Write Zeroes (nvme-cli passthrough, no DEAC bit); NLB0 is
# zero-based. Sets ZOA_WZ_RC and ZOA_WZ_OUT; always returns 0.
zoa_wz() {
	ZOA_WZ_RC=0
	ZOA_WZ_OUT=$(nvme write-zeroes "$DNV_DEV" -s "$1" -c "$2" 2>&1) || ZOA_WZ_RC=$?
	echo "zoa: nvme write-zeroes $DNV_DEV -s $1 -c $2 -> rc=$ZOA_WZ_RC: $ZOA_WZ_OUT"
	return 0
}

# CN log markers: zoa_log_mark prints the current line count, zoa_log_since N prints what follows
zoa_log_mark() { wc -l < "$DNV_CN_LOG"; }
zoa_log_since() { tail -n +$(($1 + 1)) "$DNV_CN_LOG"; }

# blobstore debug log around a step (debug builds only print SPDK_DEBUGLOG; best effort)
ZOA_PRINT_LEVEL=
zoa_debug_on() {
	ZOA_PRINT_LEVEL=$(cn_rpc log_get_print_level 2> /dev/null | tr -d '"' || true)
	cn_rpc log_set_flag blob &> /dev/null || true
	cn_rpc log_set_print_level DEBUG &> /dev/null || true
}
zoa_debug_off() {
	cn_rpc log_clear_flag blob &> /dev/null || true
	cn_rpc log_set_print_level "${ZOA_PRINT_LEVEL:-NOTICE}" &> /dev/null || true
}

# zoa_read_count OFF LEN TAG: read LEN bytes at OFF into $DNV_DIR/TAG; sets ZOA_RD_RC, ZOA_RD_NZ
# (non-zero bytes) and ZOA_RD_A5 (0xA5 bytes); always returns 0
zoa_read_count() {
	local f=$DNV_DIR/$3
	ZOA_RD_RC=0 ZOA_RD_NZ=-1 ZOA_RD_A5=-1
	dnv_read "$1" "$f" "$2" || ZOA_RD_RC=$?
	if ((ZOA_RD_RC == 0)); then
		ZOA_RD_NZ=$(zoa_nonzero "$f")
		ZOA_RD_A5=$(zoa_count_byte "$f" 245)
	fi
	echo "zoa: read $2 bytes at $1 ($3): rc=$ZOA_RD_RC nonzero=$ZOA_RD_NZ a5=$ZOA_RD_A5 head=$(od -An -tx1 -N16 "$f" 2> /dev/null | tr -s ' ')"
	return 0
}

zoa_setup() {
	echo "zoa: host kernel $(uname -r), $(nvme version | head -1)"
	# applied by dnv_start_cn only if the build has bdev_lvol_set_options (fork change 13)
	DNV_LVOL_OPTS="--zero-on-allocate"
	dnv_start_cn
	if dnv_have_method bdev_lvol_set_options; then
		ZOA_ON=1
	fi
	echo "zoa: zero-on-allocate $( ((ZOA_ON)) && echo on || echo 'not available (stock)')"
	dnv_cn_aio base0 256M
	cn_rpc bdev_lvol_create_lvstore base0 "$ZOA_LVS" -c "$ZOA_CLUSTER" --clear-method none
	cn_rpc bdev_lvol_get_lvstores -l "$ZOA_LVS"
}

# ---------------------------------------------------------------------------
# case old_bytes

zoa_old_bytes() {
	local free0 free1 free2 free3 pat st=PASS detail="zoa=$ZOA_ON"
	local fill_rc=0 a5_first a5_last t1_rc=0 pat_ok=1

	free0=$(zoa_free)
	echo "zoa: free_clusters before fill: $free0"
	cn_rpc bdev_lvol_create -l "$ZOA_LVS" -c none fill "$free0"
	free1=$(zoa_free)
	echo "zoa: free_clusters after thick fill ($free0 MiB): $free1"
	dnv_export "$ZOA_LVS/fill"
	dnv_host_connect
	zoa_fill_a5 "$free0" || fill_rc=$?
	echo "zoa: 0xA5 fill of $free0 MiB: dd rc=$fill_rc"
	zoa_read_count 0 4096 fill_first
	a5_first=$ZOA_RD_A5
	zoa_read_count $(((free0 * ZOA_CLUSTER) - 4096)) 4096 fill_last
	a5_last=$ZOA_RD_A5
	dnv_unexport
	cn_rpc bdev_lvol_delete "$ZOA_LVS/fill"
	free2=$(zoa_free)
	echo "zoa: free_clusters after deleting fill (clear method none): $free2"
	if ((fill_rc != 0 || a5_first != 4096 || a5_last != 4096 || free1 != 0 || free2 != free0)); then
		st=INCONCLUSIVE
		detail+=" setup-failed(fill_rc=$fill_rc a5_first=$a5_first a5_last=$a5_last free=$free0/$free1/$free2)"
	fi

	cn_rpc bdev_lvol_create -l "$ZOA_LVS" -t t1 64
	dnv_export "$ZOA_LVS/t1"
	dnv_host_connect
	pat=$(dnv_mkpat t1)
	dnv_write "$pat" 0 || t1_rc=$?
	free3=$(zoa_free)
	echo "zoa: t1 first 4 KiB write rc=$t1_rc, free_clusters $free2 -> $free3"
	if ! dnv_check "$pat" 0; then
		pat_ok=0
	fi
	zoa_read_count 4096 $((ZOA_CLUSTER - 4096)) t1_rest
	dnv_unexport

	detail+=" t1_write_rc=$t1_rc pattern_ok=$pat_ok alloc=$((free2 - free3)) rest_of_cluster: nonzero=$ZOA_RD_NZ a5=$ZOA_RD_A5 of $((ZOA_CLUSTER - 4096))"
	if [[ $st == PASS ]]; then
		if ((t1_rc != 0 || ZOA_RD_RC != 0 || pat_ok == 0 || free2 - free3 != 1)); then
			st=INCONCLUSIVE
		elif ((ZOA_RD_NZ != 0)); then
			st=FAIL
			detail+=" (old bytes of the deleted lvol visible in the new thin cluster)"
		fi
	fi
	dnv_result old_bytes "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case wz_noop

ZOA_T2=

zoa_wz_noop() {
	local st=PASS detail="zoa=$ZOA_ON" oncs dlfeat wzmax bdev_wz free0 free1 free2 free3
	local w0 w1 mark claims rc1 rc2 wz_ok=1 nz0 a50 nz2 a52 kz_rc=0 kz_alloc kz_claims

	cn_rpc bdev_lvol_create -l "$ZOA_LVS" -t t2 64
	ZOA_T2=$(cn_rpc bdev_get_bdevs -b "$ZOA_LVS/t2" | jq -r '.[0].name')
	dnv_export "$ZOA_LVS/t2"
	dnv_host_connect

	# Does a host Write Zeroes reach the lvol as WRITE_ZEROES?
	bdev_wz=$(cn_rpc bdev_get_bdevs -b "$ZOA_LVS/t2" | jq -r '.[0].supported_io_types.write_zeroes')
	oncs=$(nvme id-ctrl "$DNV_DEV" -o json 2> /dev/null | jq -r '.oncs' 2> /dev/null || true)
	dlfeat=$(nvme id-ns "$DNV_DEV" -o json 2> /dev/null | jq -r '.dlfeat' 2> /dev/null || true)
	wzmax=$(cat "/sys/block/${DNV_DEV#/dev/}/queue/write_zeroes_max_bytes" 2> /dev/null || echo '?')
	echo "zoa: lvol supported_io_types.write_zeroes=$bdev_wz; host: ONCS=${oncs:-?} (bit 3 = Write Zeroes), DLFEAT=${dlfeat:-?} (kernel sets DEAC only if DLFEAT reads-zeroes+WZ-dealloc), queue/write_zeroes_max_bytes=$wzmax"
	if [[ $bdev_wz != true || ! ${oncs:-x} =~ ^[0-9]+$ ]] || ((!(oncs & 8))); then
		wz_ok=0
	fi
	detail+=" oncs=${oncs:-?} bdev_wz=$bdev_wz dlfeat=${dlfeat:-?}"

	free0=$(zoa_free)
	w0=$(zoa_bdev_writes "$ZOA_T2")
	mark=$(zoa_log_mark)
	zoa_debug_on
	# a whole never-written cluster (cluster 0: blocks 0..255)
	zoa_wz 0 $((ZOA_BPC - 1))
	rc1=$ZOA_WZ_RC
	free1=$(zoa_free)
	# 4 KiB inside another never-written cluster (cluster 2, block 7 of it)
	zoa_wz $((2 * ZOA_BPC + 7)) 0
	rc2=$ZOA_WZ_RC
	free2=$(zoa_free)
	zoa_debug_off
	w1=$(zoa_bdev_writes "$ZOA_T2")
	claims=$(zoa_log_since "$mark" | grep -c "$ZOA_CLAIM_RE" || true)
	echo "zoa: CN log while the Write Zeroes ran (debug builds):"
	zoa_log_since "$mark" | grep -E "$ZOA_CLAIM_RE|ERROR" | sed 's/^/zoa:   cn: /' | head -20 || true
	echo "zoa: free_clusters $free0 -> $free1 (whole cluster) -> $free2 (4 KiB); lvol num_write_ops $w0 -> $w1; cluster allocations in the debug log: $claims"

	zoa_read_count 0 "$ZOA_CLUSTER" t2_c0
	nz0=$ZOA_RD_NZ a50=$ZOA_RD_A5
	zoa_read_count $((2 * ZOA_CLUSTER)) "$ZOA_CLUSTER" t2_c2
	nz2=$ZOA_RD_NZ a52=$ZOA_RD_A5

	# Informational: the kernel block layer's zeroout (BLKZEROOUT -> REQ_OP_WRITE_ZEROES with
	# NOUNMAP when write_zeroes_max_bytes > 0) on cluster 4. Not part of the verdict.
	mark=$(zoa_log_mark)
	zoa_debug_on
	blkdiscard -z -o $((4 * ZOA_CLUSTER)) -l "$ZOA_CLUSTER" "$DNV_DEV" || kz_rc=$?
	zoa_debug_off
	free3=$(zoa_free)
	kz_alloc=$((free2 - free3))
	kz_claims=$(zoa_log_since "$mark" | grep -c "$ZOA_CLAIM_RE" || true)
	echo "zoa: info: blkdiscard -z of cluster 4: rc=$kz_rc, clusters allocated $kz_alloc, allocations in the debug log $kz_claims, lvol num_write_ops now $(zoa_bdev_writes "$ZOA_T2")"
	dnv_unexport

	detail+=" wz_rc=$rc1/$rc2 alloc_whole=$((free0 - free1)) alloc_4k=$((free1 - free2)) lvol_write_ops_delta=$((w1 - w0)) debug_allocs=$claims c0_nonzero=$nz0 c2_nonzero=$nz2 c2_a5=$a52 info_kernel_zeroout(rc=$kz_rc alloc=$kz_alloc)"
	if ((wz_ok == 0 || rc1 != 0 || rc2 != 0 || nz0 < 0 || nz2 < 0)); then
		st=INCONCLUSIVE
		detail+=" (Write Zeroes not advertised or not accepted)"
	elif ((free0 != free2 || nz0 != 0 || nz2 != 0)); then
		st=FAIL
		if ((free0 != free2 && w1 == w0)); then
			detail+=" (Write Zeroes reached the lvol natively and allocated clusters)"
		fi
		if ((nz2 != 0)); then
			detail+=" (4 KiB Write Zeroes exposed old bytes in the rest of its new cluster)"
		fi
	fi
	dnv_result wz_noop "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case wz_allocated (control)

zoa_wz_allocated() {
	local st=PASS detail="zoa=$ZOA_ON" pa pb pc wrc=0 free0 free1 a_ok=0 c_ok=0 b_nz

	dnv_export "$ZOA_LVS/t2"
	dnv_host_connect
	pa=$(dnv_mkpat wa)
	pb=$(dnv_mkpat wb)
	pc=$(dnv_mkpat wc)
	dnv_write "$pa" 0 || wrc=$?
	dnv_write "$pb" 4096 || wrc=$?
	dnv_write "$pc" 8192 || wrc=$?
	free0=$(zoa_free)
	zoa_wz 1 0
	free1=$(zoa_free)
	if dnv_check "$pa" 0; then a_ok=1; fi
	if dnv_check "$pc" 8192; then c_ok=1; fi
	zoa_read_count 4096 4096 t2_b1
	b_nz=$ZOA_RD_NZ
	dnv_unexport

	detail+=" write_rc=$wrc wz_rc=$ZOA_WZ_RC alloc=$((free0 - free1)) block0_ok=$a_ok block1_nonzero=$b_nz block2_ok=$c_ok"
	if ((wrc != 0 || ZOA_WZ_RC != 0 || b_nz < 0)); then
		st=INCONCLUSIVE
	elif ((a_ok != 1 || c_ok != 1 || b_nz != 0 || free0 != free1)); then
		st=FAIL
	fi
	dnv_result wz_allocated "$st" "$detail"
	return 0
}

zoa_setup
run_test "dnv_zoa_old_bytes" zoa_old_bytes
run_test "dnv_zoa_wz_noop" zoa_wz_noop
run_test "dnv_zoa_wz_allocated" zoa_wz_allocated
cn_rpc bdev_lvol_get_lvstores -l "$ZOA_LVS"
dnv_finish
