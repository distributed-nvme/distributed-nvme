#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F11: the zero-on-allocate switch survives save_config (fork change 13).
#
# bdev_lvol_set_options {zero_on_allocate} is a setting of the lvol bdev module, not of a store, and
# is not on disk: a process gets it from the RPC or from a saved JSON config. The method is
# registered for the startup and the runtime state, so a config replays it in the startup pass,
# before any bdev exists. A change is refused with -EBUSY while a store exists.
#
# Cases (PASS = patched behavior):
#   saved              a CN that got --zero-on-allocate before framework_start_init, and nothing
#                      else (no bdevs, no nvmf subsystems), saves bdev_lvol_set_options with
#                      "zero_on_allocate": true in its bdev subsystem config.
#   replayed           the CN restarted from that config (-c, no --wait-for-rpc) saves it again.
#   old_bytes          F1's old_bytes case on the replayed CN: a thick lvol (-c none) fills every
#                      free cluster with 0xA5 and is deleted; a new thin lvol's first 4 KiB write
#                      leaves the rest of its cluster reading zeros (store created by RPC).
#   examine_load       the CN restarted from the config again; the store is loaded by examine; a
#                      new thin lvol's first write leaves zeros in the rest of its cluster, though
#                      the free clusters still hold 0xA5 (the load path takes the option).
#   refused_with_store with the store loaded, --no-zero-on-allocate fails with EBUSY and the
#                      option keeps its value; --zero-on-allocate (the current value) succeeds.
# Stock v26.09 has no bdev_lvol_set_options: every case FAILs without running.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

export LC_ALL=C

dnv_init options_config

ZOC_CLUSTER=1048576
ZOC_LVS=lvs11
ZOC_CFG=$DNV_DIR/cfg.json

# ---------------------------------------------------------------------------
# local helpers (prefix zoc_)

zoc_free() { dnv_lvs_field "$ZOC_LVS" free_clusters; }

# zoc_saved_value FILE: the zero_on_allocate values of bdev_lvol_set_options in a saved config,
# as a JSON array (e.g. [true]); [] if the method is not there
zoc_saved_value() {
	jq -c '[.subsystems[] | select(.subsystem == "bdev") | .config[]? |
		select(.method == "bdev_lvol_set_options") | .params.zero_on_allocate]' "$1"
}

# zoc_save FILE: save_config of the CN into FILE; prints the saved value
zoc_save() {
	cn_rpc save_config > "$1"
	zoc_saved_value "$1"
}

# zoc_fill_a5 MIB: write 0xA5 over the first MIB MiB of $DNV_DEV (direct IO); dd's status
zoc_fill_a5() {
	dd if=/dev/zero bs=1M count="$1" status=none | tr '\000' '\245' |
		dd of="$DNV_DEV" bs=1M iflag=fullblock oflag=direct status=none
}

# zoc_first_write_rest LVOL TAG: export LVOL, write a 4 KiB pattern at offset 0, and read the rest
# of cluster 0. Sets ZOC_WR_RC, ZOC_PAT_OK, ZOC_RD_RC, ZOC_RD_NZ (non-zero bytes), ZOC_RD_A5
# (0xA5 bytes). Always returns 0.
zoc_first_write_rest() {
	local pat f=$DNV_DIR/$2_rest
	ZOC_WR_RC=0 ZOC_PAT_OK=0 ZOC_RD_RC=0 ZOC_RD_NZ=-1 ZOC_RD_A5=-1
	dnv_export "$1"
	dnv_host_connect
	pat=$(dnv_mkpat "$2")
	dnv_write "$pat" 0 || ZOC_WR_RC=$?
	if dnv_check "$pat" 0; then
		ZOC_PAT_OK=1
	fi
	dnv_read 4096 "$f" $((ZOC_CLUSTER - 4096)) || ZOC_RD_RC=$?
	if ((ZOC_RD_RC == 0)); then
		ZOC_RD_NZ=$(tr -d '\000' < "$f" | wc -c)
		ZOC_RD_A5=$(tr -cd '\245' < "$f" | wc -c)
	fi
	dnv_unexport
	echo "zoc: $1: write rc=$ZOC_WR_RC pattern_ok=$ZOC_PAT_OK; rest of cluster 0: rc=$ZOC_RD_RC nonzero=$ZOC_RD_NZ a5=$ZOC_RD_A5 of $((ZOC_CLUSTER - 4096))"
	return 0
}

# ---------------------------------------------------------------------------
# case saved

zoc_saved() {
	local st=PASS v

	DNV_LVOL_OPTS="--zero-on-allocate"
	dnv_start_cn
	DNV_LVOL_OPTS=
	v=$(zoc_save "$ZOC_CFG")
	echo "zoc: saved config $ZOC_CFG: bdev_lvol_set_options zero_on_allocate=$v"
	jq -c '.subsystems[] | select(.subsystem == "bdev") | .config[]? |
		select(.method == "bdev_lvol_set_options")' "$ZOC_CFG" || true
	if [[ $v != "[true]" ]]; then
		st=FAIL
	fi
	dnv_result saved "$st" "saved_zero_on_allocate=$v"
	return 0
}

# ---------------------------------------------------------------------------
# case replayed

zoc_replayed() {
	local st=PASS v

	dnv_stop_cn
	dnv_start_cn_config "$ZOC_CFG"
	v=$(zoc_save "$DNV_DIR/cfg2.json")
	echo "zoc: after replay of $ZOC_CFG: bdev_lvol_set_options zero_on_allocate=$v"
	if [[ $v != "[true]" ]]; then
		st=FAIL
	fi
	dnv_result replayed "$st" "zero_on_allocate_after_replay=$v"
	return 0
}

# ---------------------------------------------------------------------------
# case old_bytes (F1's, on the replayed CN; the store is created here)

zoc_old_bytes() {
	local st=PASS detail free0 free1 free2 free3 fill_rc=0

	dnv_cn_aio base0 256M
	cn_rpc bdev_lvol_create_lvstore base0 "$ZOC_LVS" -c "$ZOC_CLUSTER" --clear-method none
	free0=$(zoc_free)
	cn_rpc bdev_lvol_create -l "$ZOC_LVS" -c none fill "$free0"
	free1=$(zoc_free)
	dnv_export "$ZOC_LVS/fill"
	dnv_host_connect
	zoc_fill_a5 "$free0" || fill_rc=$?
	dnv_unexport
	cn_rpc bdev_lvol_delete "$ZOC_LVS/fill"
	free2=$(zoc_free)
	echo "zoc: thick fill of $free0 MiB with 0xA5: dd rc=$fill_rc, free_clusters $free0 -> $free1 -> $free2 (deleted, clear method none)"

	cn_rpc bdev_lvol_create -l "$ZOC_LVS" -t t1 64
	zoc_first_write_rest "$ZOC_LVS/t1" t1
	free3=$(zoc_free)

	detail="fill_rc=$fill_rc free=$free0/$free1/$free2/$free3 write_rc=$ZOC_WR_RC pattern_ok=$ZOC_PAT_OK rest_of_cluster: nonzero=$ZOC_RD_NZ a5=$ZOC_RD_A5"
	if ((fill_rc != 0 || free1 != 0 || free2 != free0 || ZOC_WR_RC != 0 || ZOC_PAT_OK != 1 || ZOC_RD_RC != 0 || free2 - free3 != 1)); then
		st=INCONCLUSIVE
	elif ((ZOC_RD_NZ != 0)); then
		st=FAIL
		detail+=" (old bytes of the deleted lvol visible in the new thin cluster)"
	fi
	dnv_result old_bytes "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case examine_load

zoc_examine_load() {
	local st=PASS detail v free0 free1

	dnv_stop_cn
	dnv_start_cn_config "$ZOC_CFG"
	v=$(zoc_save "$DNV_DIR/cfg3.json")
	dnv_cn_aio base0 -
	if ! dnv_examine base0 || ! dnv_lvs_exists "$ZOC_LVS"; then
		dnv_result examine_load FAIL "zero_on_allocate=$v store $ZOC_LVS not loaded by examine"
		return 0
	fi
	free0=$(zoc_free)
	cn_rpc bdev_lvol_create -l "$ZOC_LVS" -t t2 64
	zoc_first_write_rest "$ZOC_LVS/t2" t2
	free1=$(zoc_free)

	detail="zero_on_allocate=$v free=$free0/$free1 write_rc=$ZOC_WR_RC pattern_ok=$ZOC_PAT_OK rest_of_cluster: nonzero=$ZOC_RD_NZ a5=$ZOC_RD_A5"
	if [[ $v != "[true]" ]]; then
		st=FAIL
	elif ((ZOC_WR_RC != 0 || ZOC_PAT_OK != 1 || ZOC_RD_RC != 0 || free0 - free1 != 1)); then
		st=INCONCLUSIVE
	elif ((ZOC_RD_NZ != 0)); then
		st=FAIL
		detail+=" (old bytes visible: the loaded store does not zero)"
	fi
	dnv_result examine_load "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case refused_with_store

zoc_refused_with_store() {
	local st=PASS out refused=0 busy=0 same_rc=0 v

	if ! dnv_lvs_exists "$ZOC_LVS"; then
		dnv_result refused_with_store INCONCLUSIVE "store $ZOC_LVS not loaded"
		return 0
	fi
	if out=$(cn_rpc bdev_lvol_set_options --no-zero-on-allocate 2>&1); then
		refused=0
	else
		refused=1
	fi
	echo "zoc: --no-zero-on-allocate with $ZOC_LVS loaded: refused=$refused: $(tr '\n' ' ' <<< "$out")"
	if [[ $out == *"Device or resource busy"* ]]; then
		busy=1
	fi
	cn_rpc bdev_lvol_set_options --zero-on-allocate || same_rc=$?
	v=$(zoc_save "$DNV_DIR/cfg4.json")
	echo "zoc: --zero-on-allocate (current value) rc=$same_rc; saved zero_on_allocate=$v"
	if ((refused != 1 || busy != 1 || same_rc != 0)) || [[ $v != "[true]" ]]; then
		st=FAIL
	fi
	dnv_result refused_with_store "$st" "refused=$refused ebusy=$busy same_value_rc=$same_rc zero_on_allocate=$v"
	return 0
}

# ---------------------------------------------------------------------------

zoc_stock() {
	local c
	for c in saved replayed old_bytes examine_load refused_with_store; do
		dnv_result "$c" FAIL "bdev_lvol_set_options not available (stock build)"
	done
}

if "$rpc_py" bdev_lvol_set_options --help &> /dev/null; then
	run_test "dnv_zoc_saved" zoc_saved
	run_test "dnv_zoc_replayed" zoc_replayed
	run_test "dnv_zoc_old_bytes" zoc_old_bytes
	run_test "dnv_zoc_examine_load" zoc_examine_load
	run_test "dnv_zoc_refused_with_store" zoc_refused_with_store
	cn_rpc bdev_lvol_get_lvstores
else
	zoc_stock
fi
dnv_finish
