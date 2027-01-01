#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F18: a load refuses a super block whose layout cannot be used (fork change 67).
#
# A crafted super block has a valid signature, version, CRC and bstype and a size inside the
# device, and names a layout the blobstore cannot use. Stock v26.09 checks only those fields and
# uses every other one as read: it divides by a zero cluster size, sizes a mask buffer with a
# 32-bit product of the mask's length and the page size and reads the whole mask into it, and
# numbers the md pages past 32 bits. The fork checks the layout before any of that
# (bs_super_check_layout()) and answers -EILSEQ, the answer for "no valid store", with a notice
# that names the field.
#
# The CN (auto-examine off) holds the aio bdev s0 over a sparse 8 GiB file. Each refusal case
# writes a crafted super block over page 0 of the file (bsinspect.py craft: version 3, bstype
# LVOLSTORE, a valid CRC, the layout of a clean 64 MiB store with the fields of the case
# changed) and calls bdev_lvol_load_lvstore s0. Cases, in order (PASS = patched behavior):
#   cluster_size_zero  --cluster-size 0.
#   mask_len_wrap      --used-page-mask-len 0x100001 with the used-cluster mask at page 2: the
#                      32-bit product of length and page size is 4 KiB, for a read of 4 GiB.
#   md_range_wrap      --md-start 0xfffffff0 --md-len 0x20: md_start + md_len wraps 32 bits.
#   Each PASSes when the load answers JSON-RPC code -84 (-EILSEQ), the CN log has the notice of
#   the field ("Super block layout: <field> ..."), the CN is alive, no store is listed, s0 is not
#   claimed and took no write during the load.
#   sanity             a store created on s0, unloaded and loaded again: the load answers the
#                      store's UUID (the checks pass a layout the fork writes).
# Stock v26.09 has no load RPC: every case FAILs without running.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

export LC_ALL=C

dnv_init super_fields

F18_IMG=$DNV_DIR/s0.img
F18_BDEV=s0
F18_LVS=lvs18
F18_OUT=$DNV_DIR/f18_rpc.out
F18_CRAFT=$DNV_DIR/f18_craft.out

# ---------------------------------------------------------------------------
# local helpers (prefix f18_)

# f18_rpc <method> ...: a CN RPC that may fail (rpc.py timeout 60 s); output in $F18_OUT, echoed;
# returns its status
f18_rpc() {
	local rc=0
	if cn_rpc_t 60 "$@" > "$F18_OUT" 2>&1; then
		rc=0
	else
		rc=$?
	fi
	echo "f18: rpc $* -> rc=$rc"
	sed 's/^/f18:   | /' "$F18_OUT"
	return $rc
}

# f18_code: the JSON-RPC error code of the last failed f18_rpc (rpc.py prints the error response),
# or "none"
f18_code() {
	local c
	c=$(grep -oE '"code": -?[0-9]+' "$F18_OUT" | head -n 1 | awk '{ print $2 }') || true
	echo "${c:-none}"
}

# f18_json <jq filter>: apply jq to the last f18_rpc output; prints ERR if it is not JSON
f18_json() { jq -r "$1" "$F18_OUT" 2> /dev/null || echo ERR; }

# f18_claimed: s0's claimed field (true/false), or ERR
f18_claimed() {
	local out
	out=$(cn_rpc bdev_get_bdevs -b "$F18_BDEV" 2> /dev/null) || {
		echo ERR
		return 0
	}
	jq -r '.[0].claimed' <<< "$out" 2> /dev/null || echo ERR
}

# f18_writes: s0's num_write_ops, or ERR
f18_writes() {
	local out
	out=$(cn_rpc bdev_get_iostat --names "$F18_BDEV" 2> /dev/null) || {
		echo ERR
		return 0
	}
	jq -r '.bdevs[0].num_write_ops // 0' <<< "$out" 2> /dev/null || echo ERR
}

# f18_start: the CN and s0 over the image (kept as it is)
f18_start() {
	dnv_start_cn
	dnv_cn_aio "$F18_BDEV" - "$F18_IMG"
}

# ---------------------------------------------------------------------------
# the refusal cases

# f18_refused CASE NOTICE CRAFT-OPTION...: craft the super block, load it, judge the refusal.
# NOTICE is the start of the fork's notice for the field.
f18_refused() {
	local name=$1 notice=$2 st=PASS rc=0 code alive=no nlvs='?' claimed='?' w0 w1='?' logged=no detail
	shift 2

	if ! bsinspect craft --img "$F18_IMG" "$@" > "$F18_CRAFT" 2>&1; then
		sed 's/^/f18:   craft | /' "$F18_CRAFT"
		dnv_result "$name" INCONCLUSIVE "bsinspect.py craft $* failed"
		return 0
	fi
	sed 's/^/f18:   craft | /' "$F18_CRAFT"
	w0=$(f18_writes)
	f18_rpc bdev_lvol_load_lvstore "$F18_BDEV" || rc=$?
	code=$(f18_code)
	if dnv_cn_alive; then
		alive=yes
		w1=$(f18_writes)
		nlvs=$(dnv_lvs_count 2> /dev/null || echo ERR)
		claimed=$(f18_claimed)
	fi
	if dnv_cn_log_has "Super block layout: $notice"; then
		logged=yes
	fi
	grep -n 'Super block layout\|Size mismatch\|Lvol store\|lvol store\|ERROR\|assert' "$DNV_CN_LOG" |
		tail -n 10 | sed 's/^/f18:   log | /' || true

	detail="craft: $* load_rc=$rc code=$code (want -84) notice('$notice')=$logged alive=$alive lvstores=$nlvs claimed=$claimed s0_writes=$w0->$w1"
	if ((rc == 0)) || [[ $code != -84 || $logged != yes || $alive != yes || $nlvs != 0 ]] ||
		[[ $claimed != false || $w0 == ERR || $w0 != "$w1" ]]; then
		st=FAIL
	fi
	dnv_result "$name" "$st" "$detail"

	# a CN that did not survive the load gets a successor for the next case
	if [[ $alive != yes ]]; then
		dnv_kill_cn
		f18_start
	fi
	return 0
}

f18_cluster_size_zero() {
	f18_refused cluster_size_zero "cluster_size 0 " --cluster-size 0
}

f18_mask_len_wrap() {
	f18_refused mask_len_wrap "used_page_mask_start 1, used_page_mask_len 1048577 " \
		--used-page-mask-len 0x100001 --used-cluster-mask-start 2
}

f18_md_range_wrap() {
	f18_refused md_range_wrap "md_start 4294967280, md_len 32 " --md-start 0xfffffff0 --md-len 0x20
}

# ---------------------------------------------------------------------------
# case sanity

f18_sanity() {
	local st=PASS rc=0 uuid out rc2=0 rc3=0 uuid2 claimed detail

	uuid=$(cn_rpc bdev_lvol_create_lvstore "$F18_BDEV" "$F18_LVS" --clear-method none) || rc=$?
	uuid=${uuid//\"/}
	f18_rpc bdev_lvol_unload_lvstore -l "$F18_LVS" || rc2=$?
	out=$(f18_json '.')
	claimed=$(f18_claimed)
	f18_rpc bdev_lvol_load_lvstore "$F18_BDEV" || rc3=$?
	uuid2=$(f18_json '.uuid')

	detail="create_rc=$rc uuid=$uuid unload_rc=$rc2 answer=$out claimed_after_unload=$claimed load_rc=$rc3 uuid_loaded=$uuid2"
	if ((rc != 0 || rc2 != 0 || rc3 != 0)) || [[ -z $uuid || $out != true || $claimed != false ]] ||
		[[ $uuid2 != "$uuid" ]]; then
		st=FAIL
	fi
	dnv_result sanity "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------

f18_stock() {
	local c
	for c in cluster_size_zero mask_len_wrap md_range_wrap sanity; do
		dnv_result "$c" FAIL "bdev_lvol_load_lvstore not available in $1 (stock build)"
	done
}

# The CLI first (no process needed), then the methods of the CN.
if "$rpc_py" bdev_lvol_load_lvstore --help &> /dev/null; then
	truncate -s 8G "$F18_IMG"
	f18_start
	if dnv_have_method bdev_lvol_load_lvstore && dnv_have_method bdev_lvol_unload_lvstore; then
		run_test "dnv_f18_cluster_size_zero" f18_cluster_size_zero
		run_test "dnv_f18_mask_len_wrap" f18_mask_len_wrap
		run_test "dnv_f18_md_range_wrap" f18_md_range_wrap
		run_test "dnv_f18_sanity" f18_sanity
	else
		f18_stock "the running CN"
	fi
else
	f18_stock "rpc.py"
fi
dnv_finish
