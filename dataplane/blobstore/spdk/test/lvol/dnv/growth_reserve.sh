#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F5: the growth limit of an lvol store and its report (fixed by fork changes 15 and 16).
#
# The blobstore reserves a fixed region for the used-cluster mask at creation ("the gap",
# spdk_bs_init). A live grow (bs_grow_live_load_super_cpl) fails with -ENOSPC once the new
# cluster count's mask no longer fits in the gap. With G gap pages of 4 KiB and a 5-byte mask
# header (struct spdk_bs_md_mask), the limit is N_max(G) = 8 * (G * 4096 - 5) clusters, and a
# store of N clusters needs G(N) = ceil((5 + ceil(N / 8)) / 4096) pages.
#
# Stock sizes the gap as max(G(md_len), G(total_clusters)), so a store created small with a low
# md ratio has a 1-page gap and cannot grow past 32,728 clusters (case grow_past_one_page). Fork
# change 16 adds bdev_lvol_create_lvstore --max-growable-size, which reserves a bigger gap; the test
# uses it when the build offers it.
#
# Stock spdk_bs_get_max_growable_size() computes the gap from md_len only, so for ratios below 100
# the reported max_growable_size is too low, even below the store's own size, while the real
# limit (from the gap on disk) is higher (case reported_max). Fork change 15 reports the real limit.
# Both cases also check that the gap on disk is the computed one and that the report equals that
# gap's N_max before and after growing; in grow_past_one_page stock passes that part (gap 1 is
# G(md_len)), and with the reserve it checks that the fork reports the reserved gap's limit.
#
# Bases are sparse aio files in the CN process, without --fallocate: the creation's
# default clear method (unmap) is then completed at once by blob_bdev (no unmap support), and the
# md region's Write Zeroes is emulated by the bdev layer with zero buffers (a few MiB). The growth
# limit does not depend on either.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

dnv_init growth_reserve

GR_PAGE=4096    # md page size: max(phys_blocklen, 4096) for a 4096-byte aio bdev
GR_MASK_HDR=5   # sizeof(struct spdk_bs_md_mask), packed: u8 type + u32 length
GR_MIB=$((1 << 20))

# G(N): pages of a used-cluster mask for N clusters (the same formula sizes the md page masks)
gr_G() { echo $(((GR_MASK_HDR + ($1 + 7) / 8 + GR_PAGE - 1) / GR_PAGE)); }
# N_max(G): clusters a gap of G pages can track
gr_Nmax() { echo $((8 * ($1 * GR_PAGE - GR_MASK_HDR))); }
gr_max() {
	local m=$1 v
	shift
	for v in "$@"; do ((v > m)) && m=$v; done
	echo "$m"
}
# clusters the md area uses: super + used-page mask + gap + used-blobid mask + md_len pages
gr_md_clusters() {
	local md_len=$1 gap=$2 cs=$3 ppc pages
	ppc=$((cs / GR_PAGE))
	pages=$((1 + $(gr_G "$md_len") + gap + $(gr_G "$md_len") + md_len))
	echo $(((pages + ppc - 1) / ppc))
}

# gr_super IMG: decode the super block (page 0) straight from the image, O_DIRECT.
# Only the immutable layout fields and the fields bs_grow_live rewrites are used, so reading it
# while the store is loaded is fine (the CN writes it with O_DIRECT too).
gr_super() {
	dd if="$1" bs=4096 count=1 iflag=direct status=none | python3 -I -c '
import struct, sys
b = sys.stdin.buffer.read(4096)
ver, length, clean = struct.unpack_from("<III", b, 8)
cs, upms, upml, ucms, ucml, mds, mdl = struct.unpack_from("<7I", b, 28)
ubms, ubml = struct.unpack_from("<II", b, 72)
size, = struct.unpack_from("<Q", b, 80)
iou, mdps = struct.unpack_from("<II", b, 88)
print("super: sig=%s version=%d clean=%d cluster_size=%d used_page_mask=%d+%d "
      "used_cluster_mask=%d+%d gap_pages=%d used_blobid_mask=%d+%d md_start=%d md_len=%d "
      "size=%d md_page_size=%d" % (b[0:8].decode("ascii", "replace"), ver, clean, cs, upms, upml,
      ucms, ucml, ubms - ucms, ubms, ubml, mds, mdl, size, mdps))
'
}
gr_super_field() { gr_super "$1" | grep -o "$2=[0-9]*" | cut -d= -f2; }

# gr_resize IMG BDEV BYTES: grow the file and rescan the aio bdev; true if the bdev took the size
gr_resize() {
	local img=$1 bdev=$2 bytes=$3 nb
	truncate -s "$bytes" "$img"
	cn_rpc bdev_aio_rescan "$bdev"
	nb=$(cn_rpc bdev_get_bdevs -b "$bdev" | jq -r '.[0].num_blocks')
	echo "gr: $bdev rescanned: num_blocks=$nb ($((nb * 4096)) bytes, wanted $bytes)"
	((nb * 4096 == bytes))
}

# gr_grow LVS: bdev_lvol_grow_lvstore; sets GR_RC, GR_OUT and GR_MSG (the error message, if any)
gr_grow() {
	if GR_OUT=$(cn_rpc_t 60 bdev_lvol_grow_lvstore -l "$1" 2>&1); then
		GR_RC=0
	else
		GR_RC=$?
	fi
	GR_MSG=$(grep -o '"message": "[^"]*"' <<< "$GR_OUT" | head -1 | sed 's/"message": //; s/"//g' || true)
	echo "gr: bdev_lvol_grow_lvstore -l $1: rc=$GR_RC msg='${GR_MSG}' output: $GR_OUT"
}

gr_log_blob_debug() {
	# SPDK_DEBUGLOG(blob, ...) of the grow path ("Resizing blobstore", "No space to grow blobstore");
	# a no-op in release builds
	cn_rpc log_set_flag blob || true
	cn_rpc log_set_print_level DEBUG || true
}

gr_cn_grow_lines() {
	grep -E 'Growing blobstore|Resizing blobstore|No space to grow|No need to grow|Size mismatch' \
		"$DNV_CN_LOG" | tail -n 20 || true
}

# ---------------------------------------------------------------------------

grow_past_one_page() {
	local img=$DNV_DIR/g.img cs=$GR_MIB ratio=10 size0=$((2 << 30)) size1=$((40 << 30))
	local c0 c1 md_len g g_res=0 nmax reserve=0 extra=() mdc exp1 tdc0 tdc1 rep rep1 gap_disk
	local ok=1 detail=""

	dnv_start_cn
	gr_log_blob_debug

	c0=$((size0 / cs))
	c1=$((size1 / cs))
	md_len=$((ratio * c0 / 100))
	if dnv_have_param bdev_lvol_create_lvstore max-growable-size; then
		reserve=$((64 << 30))
		extra=(--max-growable-size "$reserve")
		g_res=$(gr_G $(((reserve + cs - 1) / cs)))
		detail+="reserve=64GiB "
	else
		detail+="no-reserve-param(stock) "
	fi
	g=$(gr_max "$(gr_G "$md_len")" "$(gr_G "$c0")" "$g_res")
	nmax=$(gr_Nmax "$g")
	mdc=$(gr_md_clusters "$md_len" "$g" "$cs")
	exp1=$((c1 - mdc))
	echo "gr: grow_past_one_page: C0=$c0 clusters, md_len=$md_len, G(md_len)=$(gr_G "$md_len")," \
		"G(C0)=$(gr_G "$c0"), G(reserve)=$g_res -> gap G=$g, N_max=$nmax clusters;" \
		"target C1=$c1 needs G(C1)=$(gr_G "$c1"); md clusters=$mdc, expected total_data_clusters=$exp1"

	rm -f "$img"
	truncate -s "$size0" "$img"
	cn_rpc bdev_aio_create "$img" g0 4096
	# With the reserve this is a new parameter (fork change 16); a refusal is a FAIL of this case,
	# not a script abort that would also lose the next case.
	if ! cn_rpc bdev_lvol_create_lvstore g0 lvs5 -c "$cs" -m "$ratio" "${extra[@]}"; then
		cn_rpc bdev_aio_delete g0 || true
		rm -f "$img"
		dnv_kill_cn
		dnv_result grow_past_one_page FAIL "${detail}create_lvstore-failed"
		return 0
	fi
	cn_rpc bdev_lvol_get_lvstores -l lvs5
	tdc0=$(dnv_lvs_field lvs5 total_data_clusters)
	rep=$(dnv_lvs_field lvs5 max_growable_size)
	gr_super "$img"
	gap_disk=$(gr_super_field "$img" gap_pages)
	echo "gr: created: total_data_clusters=$tdc0 (expected $((c0 - mdc))), gap on disk=$gap_disk" \
		"(computed $g), reported max_growable_size=$rep ($((rep / cs)) clusters; real N_max=$nmax)"
	detail+="gap=$gap_disk(calc $g) N_max=$nmax "
	# The gap on disk must be the one the script computed (with the reserve: G(65,536) = 3 pages).
	if [[ $gap_disk != "$g" ]]; then
		ok=0 detail+="gap-on-disk-mismatch "
	fi
	# The report must be the real limit of that gap. Stock is right here (gap 1 = G(md_len)); with
	# the reserve, the fork (change 15) must report the reserved gap's limit (98,264 MiB), not
	# G(md_len)'s.
	if ((rep != nmax * cs)); then
		ok=0 detail+="reported_max_growable_size=$((rep / cs))MiB(expected $nmax) "
	fi

	if ! gr_resize "$img" g0 "$size1"; then
		ok=0 detail+="harness:rescan-did-not-take "
	fi
	gr_grow lvs5
	tdc1=$(dnv_lvs_field lvs5 total_data_clusters)
	rep1=$(dnv_lvs_field lvs5 max_growable_size)
	gr_super "$img"
	echo "gr: after grow to 40 GiB: total_data_clusters=$tdc1 (expected $exp1)," \
		"max_growable_size=$rep1 ($((rep1 / cs)) clusters)"
	echo "gr: CN grow log lines:"
	gr_cn_grow_lines

	if ((GR_RC != 0)); then
		ok=0 detail+="grow-to-40GiB(C1=$c1)-failed:'${GR_MSG:-rc=$GR_RC}' total_data_clusters=$tdc1 "
	elif ((tdc1 < exp1 - 4 || tdc1 > c1)); then
		ok=0 detail+="grow-returned-0-but-total_data_clusters=$tdc1(expected~$exp1) "
	else
		detail+="grew-to-40GiB total_data_clusters=$tdc1 "
		# the gap is fixed at creation, so a grow must not change the report
		if ((rep1 != nmax * cs)); then
			ok=0 detail+="reported-after-grow=$((rep1 / cs))MiB(expected $nmax) "
		fi
	fi

	cn_rpc bdev_lvol_delete_lvstore -l lvs5 || echo "gr: delete lvs5 failed (ignored)"
	cn_rpc bdev_aio_delete g0 || echo "gr: delete g0 failed (ignored)"
	rm -f "$img"
	dnv_kill_cn

	if ((ok)); then
		dnv_result grow_past_one_page PASS "$detail"
	else
		dnv_result grow_past_one_page FAIL "$detail"
	fi
}

reported_max() {
	local img=$DNV_DIR/r.img cs=$GR_MIB ratio=10 size0=$((64 << 30)) size1=$((95 << 30))
	local c0 md_len g nmax mdc rep rep_end rep_stock tdc0 tdc tdc_prev gap_disk size_nmax size_past
	local ok=1 detail="" rc95 rcmax rcpast msgpast

	dnv_start_cn
	gr_log_blob_debug

	c0=$((size0 / cs))
	md_len=$((ratio * c0 / 100))
	g=$(gr_max "$(gr_G "$md_len")" "$(gr_G "$c0")")
	nmax=$(gr_Nmax "$g")
	rep_stock=$(($(gr_Nmax "$(gr_G "$md_len")") * cs))
	mdc=$(gr_md_clusters "$md_len" "$g" "$cs")
	size_nmax=$((nmax * cs))
	size_past=$(((nmax + 1) * cs))
	echo "gr: reported_max: C0=$c0 clusters, md_len=$md_len, G(md_len)=$(gr_G "$md_len")," \
		"G(C0)=$(gr_G "$c0") -> real gap G=$g, N_max=$nmax clusters ($size_nmax bytes);" \
		"stock getter formula (gap from md_len) gives $rep_stock bytes ($((rep_stock / cs)) clusters)"

	rm -f "$img"
	truncate -s "$size0" "$img"
	cn_rpc bdev_aio_create "$img" r0 4096
	cn_rpc bdev_lvol_create_lvstore r0 lvs5r -c "$cs" -m "$ratio"
	cn_rpc bdev_lvol_get_lvstores -l lvs5r
	tdc0=$(dnv_lvs_field lvs5r total_data_clusters)
	rep=$(dnv_lvs_field lvs5r max_growable_size)
	gr_super "$img"
	gap_disk=$(gr_super_field "$img" gap_pages)
	echo "gr: created: total_data_clusters=$tdc0 (expected $((c0 - mdc))), gap on disk=$gap_disk" \
		"(computed $g), reported max_growable_size=$rep ($((rep / cs)) MiB)," \
		"store size $size0 ($((size0 / cs)) MiB)"
	detail+="gap=$gap_disk(calc $g) "
	if [[ $gap_disk != "$g" ]]; then
		ok=0 detail+="gap-on-disk-mismatch "
	fi

	# 1. the report
	if ((rep != size_nmax)); then
		ok=0 detail+="reported_max_growable_size=$((rep / cs))MiB(expected $((size_nmax / cs))MiB) "
		if ((rep < size0)); then
			detail+="(below-store-size-$((size0 / cs))MiB) "
		fi
	else
		detail+="reported=$((rep / cs))MiB-ok "
	fi

	# 2. the real growth to 95 GiB (past the reported limit on stock)
	if ! gr_resize "$img" r0 "$size1"; then
		ok=0 detail+="harness:rescan-95GiB-did-not-take "
	fi
	gr_grow lvs5r
	rc95=$GR_RC
	tdc=$(dnv_lvs_field lvs5r total_data_clusters)
	echo "gr: after grow to 95 GiB: rc=$rc95 total_data_clusters=$tdc (expected $((size1 / cs - mdc)))," \
		"max_growable_size=$(dnv_lvs_field lvs5r max_growable_size)"
	gr_super "$img"
	if ((rc95 != 0 || tdc != size1 / cs - mdc)); then
		ok=0 detail+="grow-95GiB:rc=$rc95,msg='$GR_MSG',tdc=$tdc "
	else
		detail+="grow-95GiB-ok "
	fi

	# 3. growth to exactly N_max clusters succeeds (the boundary of the gap on disk)
	if ! gr_resize "$img" r0 "$size_nmax"; then
		ok=0 detail+="harness:rescan-Nmax-did-not-take "
	fi
	gr_grow lvs5r
	rcmax=$GR_RC
	tdc=$(dnv_lvs_field lvs5r total_data_clusters)
	echo "gr: after grow to N_max=$nmax clusters: rc=$rcmax total_data_clusters=$tdc (expected $((nmax - mdc)))"
	gr_super "$img"
	if ((rcmax != 0 || tdc != nmax - mdc)); then
		ok=0 detail+="grow-to-N_max:rc=$rcmax,msg='$GR_MSG',tdc=$tdc "
	else
		detail+="grow-to-N_max=$nmax-ok "
	fi
	tdc_prev=$tdc

	# 4. one cluster past N_max fails with ENOSPC and changes nothing
	if ! gr_resize "$img" r0 "$size_past"; then
		ok=0 detail+="harness:rescan-past-Nmax-did-not-take "
	fi
	gr_grow lvs5r
	rcpast=$GR_RC
	msgpast=$GR_MSG
	tdc=$(dnv_lvs_field lvs5r total_data_clusters)
	echo "gr: after grow to N_max+1=$((nmax + 1)) clusters: rc=$rcpast msg='$msgpast' total_data_clusters=$tdc"
	gr_super "$img"
	if ((rcpast == 0)); then
		ok=0 detail+="grow-past-N_max-succeeded(tdc=$tdc) "
	elif [[ $msgpast != *"No space left on device"* ]]; then
		ok=0 detail+="grow-past-N_max-failed-with:'$msgpast'(expected ENOSPC) "
	elif ((tdc != tdc_prev)); then
		ok=0 detail+="failed-grow-changed-tdc:$tdc_prev->$tdc "
	else
		detail+="grow-past-N_max-ENOSPC-ok "
	fi
	# 5. the gap is fixed at creation, so the grows must not change a correct report
	rep_end=$(dnv_lvs_field lvs5r max_growable_size)
	echo "gr: max_growable_size after the grows: $rep_end ($((rep_end / cs)) MiB; expected $((size_nmax / cs)))"
	if ((rep == size_nmax && rep_end != size_nmax)); then
		ok=0 detail+="reported-after-grows=$((rep_end / cs))MiB "
	fi
	echo "gr: CN grow log lines:"
	gr_cn_grow_lines

	cn_rpc bdev_lvol_delete_lvstore -l lvs5r || echo "gr: delete lvs5r failed (ignored)"
	cn_rpc bdev_aio_delete r0 || echo "gr: delete r0 failed (ignored)"
	rm -f "$img"
	dnv_kill_cn

	if ((ok)); then
		dnv_result reported_max PASS "$detail"
	else
		dnv_result reported_max FAIL "$detail"
	fi
}

run_test "dnv_growth_reserve_grow_past_one_page" grow_past_one_page
run_test "dnv_growth_reserve_reported_max" reported_max
dnv_finish
