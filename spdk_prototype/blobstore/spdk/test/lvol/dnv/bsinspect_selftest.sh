#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# bsinspect.py self test (tool check, not an SPDK defect test: it must pass on every build).
# 1. offline: CRC-32C vectors and a synthetic image (md_page_size 0 => 4096), no SPDK.
# 2. clean_image: the CN creates store lvsbsi (1 MiB clusters, so a 512-cluster range is
#    512 MiB) on an aio file, a thick lvol and a 4 GiB thin lvol bsilv, the host writes into
#    ranges 0, 1 and 3 of bsilv, then the CN stops gracefully (clean unload). Every read-only
#    subcommand runs on the image; values are checked against the layout SPDK wrote, and the
#    CRCs bsinspect computes must match the ones SPDK stored (find/root-free/chain fail with
#    exit 3 on a mismatch).
# 3. dirty_image: reload the store, write into range 5, kill -9: super shows clean=0 and
#    used-md refuses.
# 4. corrupt: corrupt --yes on a scratch copy of the clean image: bsinspect's CRC check fails,
#    and SPDK itself reports the CRC mismatch when it loads the copy.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

dnv_init bsinspect_selftest

MiB=$((1024 * 1024))
RANGE=$((512 * MiB)) # 512 clusters of 1 MiB
BSI_IMG=$DNV_DIR/bsi.img
BSI_SCRATCH=$DNV_DIR/bsi-scratch.img
BSI_LV_PAGE= # root page of bsilv, set by clean_image

# Sizes that follow from the layout (lib/blob/blobstore.h, bs_init, setup_lvs_opts):
# 2 GiB / 1 MiB = 2048 clusters; md_len = 100 * 2048 / 100 = 2048 md pages; each mask and the
# cluster-mask gap fit in 1 page, so md_start = 1 + 1 + 1 + 1 = 4.
# Root page of a thin or thick lvol: flags 29 + xattr name (5+4+4+64) 77 + xattr uuid (5+4+4+37)
# 50 + extent table 13 + 8 per entry.
BSI_ROOT_FIXED=$((29 + 77 + 50 + 13))

# ---------------------------------------------------------------------------
# local helpers

BSI_OK=1
BSI_DETAIL=

bsi_reset() {
	BSI_OK=1
	BSI_DETAIL=
}

# bsi_run ARGS...: run bsinspect, keep stdout in BSI_OUT and the exit status in BSI_RC
bsi_run() {
	BSI_RC=0
	BSI_OUT=$(bsinspect "$@" 2> "$DNV_DIR/bsi.err") || BSI_RC=$?
	echo "bsi: bsinspect.py $* -> rc=$BSI_RC"
	echo "$BSI_OUT" | sed 's/^/    /'
	if [[ -s $DNV_DIR/bsi.err ]]; then
		sed 's/^/    stderr: /' "$DNV_DIR/bsi.err"
	fi
	return 0
}

# bsi_get KEY: value of KEY in the last BSI_OUT
bsi_get() { sed -n "s/^$1=//p" <<< "$BSI_OUT" | head -n1; }

# bsi_expect WHAT ACTUAL EXPECTED
bsi_expect() {
	if [[ $2 == "$3" ]]; then
		echo "bsi: ok   $1 = $2"
	else
		echo "bsi: FAIL $1 = '$2', expected '$3'"
		BSI_OK=0
		BSI_DETAIL+="$1=$2(want:$3) "
	fi
}

# bsi_expect_arith WHAT EXPR: EXPR is a bash arithmetic expression that must be true
bsi_expect_arith() {
	if (($2)); then
		echo "bsi: ok   $1 ($2)"
	else
		echo "bsi: FAIL $1 ($2)"
		BSI_OK=0
		BSI_DETAIL+="$1 "
	fi
}

bsi_result() {
	local name=$1 extra=${2:-}
	if ((BSI_OK)); then
		dnv_result "$name" PASS "${extra:-ok}"
	else
		dnv_result "$name" FAIL "$BSI_DETAIL"
	fi
}

# ---------------------------------------------------------------------------
# cases

offline() {
	bsi_reset
	bsi_run selftest --dir "$DNV_DIR"
	bsi_expect "selftest rc" "$BSI_RC" 0
	bsi_expect "selftest failures" "$(bsi_get selftest_failures)" 0
	bsi_result offline "crc32c vectors and synthetic image ok"
}

clean_image() {
	local p1 p2 p3 ep md_start upm cgap bm used free

	bsi_reset
	dnv_start_cn
	dnv_cn_aio bsi 2G "$BSI_IMG"
	cn_rpc bdev_lvol_create_lvstore bsi lvsbsi -c $MiB
	cn_rpc bdev_lvol_create -l lvsbsi bsithick 8
	cn_rpc bdev_lvol_create -l lvsbsi -t bsilv 4096
	cn_rpc bdev_lvol_get_lvstores -l lvsbsi
	dnv_export lvsbsi/bsilv
	dnv_host_connect
	p1=$(dnv_mkpat r0)
	p2=$(dnv_mkpat r1)
	p3=$(dnv_mkpat r3)
	dnv_write "$p1" 0
	dnv_write "$p2" $((RANGE + 8192))
	dnv_write "$p3" $((3 * RANGE + 12288))
	dnv_check "$p2" $((RANGE + 8192))
	dnv_stop_cn # disconnects the host, SIGTERM: the lvol module unloads the store cleanly
	grep -iE 'error|unload' "$DNV_CN_LOG" || true

	# super
	bsi_run super --img "$BSI_IMG"
	bsi_expect "super rc" "$BSI_RC" 0
	bsi_expect signature "$(bsi_get signature)" SPDKBLOB
	bsi_expect version "$(bsi_get version)" 3
	bsi_expect length "$(bsi_get length)" 4096
	bsi_expect clean "$(bsi_get clean)" 1
	bsi_expect crc_ok "$(bsi_get crc_ok)" 1
	bsi_expect super_blob "$(bsi_get super_blob)" 0x100000000
	bsi_expect cluster_size "$(bsi_get cluster_size)" $MiB
	bsi_expect size "$(bsi_get size)" $((2048 * MiB))
	bsi_expect total_clusters "$(bsi_get total_clusters)" 2048
	bsi_expect md_len "$(bsi_get md_len)" 2048
	bsi_expect bstype "$(bsi_get bstype)" LVOLSTORE
	bsi_expect md_page_size_effective "$(bsi_get md_page_size_effective)" 4096
	bsi_expect_arith "md_page_size raw 0 or 4096" "$(bsi_get md_page_size) == 0 || $(bsi_get md_page_size) == 4096"
	bsi_expect used_page_mask_start "$(bsi_get used_page_mask_start)" 1
	upm=$(bsi_get used_page_mask_len)
	cgap=$(bsi_get max_used_cluster_mask_len)
	bm=$(bsi_get used_blobid_mask_len)
	md_start=$(bsi_get md_start)
	bsi_expect used_cluster_mask_start "$(bsi_get used_cluster_mask_start)" $((1 + upm))
	bsi_expect used_blobid_mask_start "$(bsi_get used_blobid_mask_start)" $((1 + upm + cgap))
	bsi_expect md_start "$md_start" $((1 + upm + cgap + bm))
	bsi_expect md_start_value "$md_start" 4
	bsi_expect max_clusters_in_gap "$(bsi_get max_clusters_in_gap)" $((8 * (cgap * 4096 - 5)))
	bsi_expect_arith "md region inside the store" "($(bsi_get md_end)) * 4096 <= $(bsi_get size)"

	# md0
	bsi_run md0 --img "$BSI_IMG"
	bsi_expect "md0 rc" "$BSI_RC" 0
	bsi_expect md0_crc_ok "$(bsi_get md0_crc_ok)" 1

	# used-md: lvs super blob 1 + bsithick root 1 + its extent page 1 + bsilv root 1 +
	# 3 extent pages (ranges 0, 1, 3) = 7; blob ids: super blob, bsithick, bsilv
	bsi_run used-md --img "$BSI_IMG" --list
	bsi_expect "used-md rc" "$BSI_RC" 0
	used=$(bsi_get used_md_pages)
	bsi_expect_arith "used_md_pages > 0" "${used:-0} > 0"
	bsi_expect used_md_pages "$used" 7
	bsi_expect used_blobids "$(bsi_get used_blobids)" 3
	bsi_expect free_md_pages "$(bsi_get free_md_pages)" $((2048 - 7))

	# find: the CRC of the matching root page must validate (else exit 3)
	bsi_run find --img "$BSI_IMG" --name lvsbsi
	bsi_expect "find lvsbsi rc" "$BSI_RC" 0
	bsi_expect "find lvsbsi page (store super blob = md page 0)" "$(bsi_get page)" 0
	bsi_run find --img "$BSI_IMG" --name bsithick
	bsi_expect "find bsithick rc" "$BSI_RC" 0
	bsi_expect "find bsithick blobid" "$(bsi_get blobid)" 0x100000001
	bsi_run find --img "$BSI_IMG" --name bsilv
	bsi_expect "find bsilv rc" "$BSI_RC" 0
	bsi_expect "find bsilv matches" "$(bsi_get matches)" 1
	bsi_expect "find bsilv crc_ok" "$(bsi_get crc_ok)" 1
	BSI_LV_PAGE=$(bsi_get page)
	bsi_expect "find bsilv page" "$BSI_LV_PAGE" 3
	bsi_expect "find bsilv blobid" "$(bsi_get blobid)" 0x100000003
	bsi_run find --img "$BSI_IMG" --name no_such_lvol
	bsi_expect "find no_such_lvol rc" "$BSI_RC" 1

	# root-free: extent table [ep][ep][0 x1][ep][0 x4] = 5 entries, 3 allocated
	bsi_run root-free --img "$BSI_IMG" --name bsilv
	bsi_expect "root-free rc" "$BSI_RC" 0
	used=$(bsi_get used_bytes)
	free=$(bsi_get free_bytes)
	bsi_expect "root-free used+free" $((used + free)) 4072
	bsi_expect "root-free extra_entries" "$(bsi_get extra_entries)" $((free / 8))
	bsi_expect "root-free extent_table_entries" "$(bsi_get extent_table_entries)" 5
	bsi_expect "root-free extent_table_allocated" "$(bsi_get extent_table_allocated)" 3
	bsi_expect "root-free num_clusters" "$(bsi_get num_clusters)" 4096
	bsi_expect "root-free used_bytes" "$used" $((BSI_ROOT_FIXED + 5 * 8))
	bsi_expect "root-free chain_continues" "$(bsi_get chain_continues)" 0
	bsi_expect "root-free next" "$(bsi_get next)" 0xffffffff
	bsi_run root-free --img "$BSI_IMG" --name bsithick
	bsi_expect "root-free bsithick used_bytes" "$(bsi_get used_bytes)" $((BSI_ROOT_FIXED + 8))
	bsi_expect "root-free bsithick num_clusters" "$(bsi_get num_clusters)" 8

	# chain: one page; its extent pages' CRCs must validate too
	bsi_run chain --img "$BSI_IMG" --name bsilv
	bsi_expect "chain rc" "$BSI_RC" 0
	bsi_expect "chain" "$(bsi_get chain)" "$BSI_LV_PAGE"
	bsi_expect "chain_len" "$(bsi_get chain_len)" 1
	bsi_expect "chain extent_pages_count" "$(bsi_get extent_pages_count)" 3
	bsi_expect "chain crc_ok" "$(bsi_get crc_ok)" 1
	bsi_run chain --img "$BSI_IMG" --blobid 0x100000001
	bsi_expect "chain --blobid bsithick extent pages" "$(bsi_get extent_pages_count)" 1
	bsi_run chain --img "$BSI_IMG" --name bsilv
	for ep in $(bsi_get extent_pages | tr , ' ') 0; do
		bsi_run page --img "$BSI_IMG" --page "$ep"
		bsi_expect "page $ep crc (computed == stored by SPDK)" "$(bsi_get crc_ok)" 1
	done
	bsi_expect "page 0 kind" "$(bsi_get kind)" root

	# keep a clean copy for the corrupt case
	cp --sparse=always "$BSI_IMG" "$BSI_SCRATCH"

	bsi_result clean_image "md_start=$md_start used_md=7 bsilv=page:$BSI_LV_PAGE root_used=$used crc=spdk-match"
}

dirty_image() {
	local p5

	bsi_reset
	dnv_start_cn
	dnv_cn_aio bsi - "$BSI_IMG"
	dnv_examine bsi
	if ! dnv_lvs_exists lvsbsi; then
		BSI_OK=0 BSI_DETAIL+="store-not-loaded "
		bsi_result dirty_image
		return 0
	fi
	if dnv_cn_log_has "Performing recovery on blobstore"; then
		BSI_OK=0 BSI_DETAIL+="recovery-ran-on-a-clean-store "
	fi
	dnv_export lvsbsi/bsilv
	dnv_host_connect
	p5=$(dnv_mkpat r5)
	dnv_write "$p5" $((5 * RANGE)) # allocates: the first md write marks the store dirty
	dnv_check "$p5" $((5 * RANGE))
	dnv_host_disconnect
	dnv_kill_cn

	bsi_run super --img "$BSI_IMG"
	bsi_expect "super rc" "$BSI_RC" 0
	bsi_expect "clean after kill -9" "$(bsi_get clean)" 0
	bsi_expect "super crc_ok" "$(bsi_get crc_ok)" 1
	bsi_run used-md --img "$BSI_IMG"
	bsi_expect "used-md on a dirty store is refused (rc)" "$BSI_RC" 2
	bsi_run used-md --img "$BSI_IMG" --force
	bsi_expect "used-md --force rc" "$BSI_RC" 0
	bsi_run md0 --img "$BSI_IMG"
	bsi_expect "md0 rc" "$BSI_RC" 0
	bsi_run chain --img "$BSI_IMG" --name bsilv
	bsi_expect "chain rc" "$BSI_RC" 0
	bsi_expect "chain extent_pages_count (range 5 added)" "$(bsi_get extent_pages_count)" 4
	bsi_run root-free --img "$BSI_IMG" --name bsilv
	# [ep][ep][0][ep][0][ep][0 x2] = 7 entries
	bsi_expect "root-free extent_table_entries" "$(bsi_get extent_table_entries)" 7
	bsi_expect "root-free used_bytes" "$(bsi_get used_bytes)" $((BSI_ROOT_FIXED + 7 * 8))

	bsi_result dirty_image "clean=0 after kill -9; used-md refused"
}

corrupt() {
	local page=${BSI_LV_PAGE:-3} names

	bsi_reset
	# refused without --yes, and the copy is left alone
	bsi_run corrupt --img "$BSI_SCRATCH" --page "$page" --offset 4000
	bsi_expect "corrupt without --yes rc" "$BSI_RC" 2
	bsi_run page --img "$BSI_SCRATCH" --page "$page"
	bsi_expect "page crc_ok after refusal" "$(bsi_get crc_ok)" 1

	# flip a byte in the unused tail of bsilv's root page: parsing is unaffected, the CRC is not
	bsi_run corrupt --img "$BSI_SCRATCH" --page "$page" --offset 4000 --yes
	bsi_expect "corrupt --yes rc" "$BSI_RC" 0
	bsi_expect "corrupt crc_ok_before" "$(bsi_get crc_ok_before)" 1
	bsi_expect "corrupt crc_ok_after" "$(bsi_get crc_ok_after)" 0
	bsi_run page --img "$BSI_SCRATCH" --page "$page"
	bsi_expect "page crc_ok after corrupt" "$(bsi_get crc_ok)" 0
	bsi_run find --img "$BSI_SCRATCH" --name bsilv
	bsi_expect "find on corrupted copy fails loudly (rc)" "$BSI_RC" 3
	bsi_run find --img "$BSI_SCRATCH" --name bsilv --no-crc
	bsi_expect "find --no-crc rc" "$BSI_RC" 0
	bsi_expect "find --no-crc page" "$(bsi_get page)" "$page"
	bsi_expect "find --no-crc crc_ok" "$(bsi_get crc_ok)" 0
	bsi_run root-free --img "$BSI_SCRATCH" --name bsilv
	bsi_expect "root-free on corrupted copy (rc)" "$BSI_RC" 3
	bsi_run chain --img "$BSI_SCRATCH" --blobid $((0x100000000 + page))
	bsi_expect "chain on corrupted copy (rc)" "$BSI_RC" 3
	bsi_run chain --img "$BSI_SCRATCH" --name bsilv --no-crc
	bsi_expect "chain --no-crc rc" "$BSI_RC" 0
	# the original is untouched
	bsi_run page --img "$BSI_IMG" --page "$page"
	bsi_expect "original page crc_ok" "$(bsi_get crc_ok)" 1

	# SPDK agrees: loading the clean copy opens bsilv's blob, which fails its CRC check
	dnv_start_cn
	dnv_cn_aio scr - "$BSI_SCRATCH"
	dnv_examine scr
	cn_rpc bdev_lvol_get_lvstores || true
	names=$(cn_rpc bdev_lvol_get_lvols | jq -r '.[].name' | sort | tr '\n' ' ')
	echo "bsi: lvols loaded from the corrupted copy: $names"
	grep -E 'crc mismatch|ERROR' "$DNV_CN_LOG" || true
	if dnv_cn_log_has "Metadata page $page crc mismatch"; then
		echo "bsi: ok   SPDK logged the crc mismatch of md page $page"
	else
		BSI_OK=0 BSI_DETAIL+="spdk-did-not-log-crc-mismatch "
	fi
	bsi_expect "lvols loaded from the corrupted copy" "$names" "bsithick "
	dnv_kill_cn

	bsi_result corrupt "md page $page: bsinspect crc_ok=0, find/root-free/chain exit 3, SPDK logs crc mismatch"
}

run_test "dnv_bsinspect_offline" offline
run_test "dnv_bsinspect_clean_image" clean_image
run_test "dnv_bsinspect_dirty_image" dirty_image
run_test "dnv_bsinspect_corrupt" corrupt
dnv_finish
