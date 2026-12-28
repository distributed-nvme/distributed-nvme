#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F14: the size of the metadata region at creation, md_size (spdk_bs_opts.md_size, spdk_lvs_opts.md_size,
# bdev_lvol_create_lvstore --md-size). F14 is its number in the F-suite.
#
# bdev_lvol_create_lvstore --md-size BYTES (a whole number of clusters) makes the store's
# metadata region (super block, used-page mask, used-cluster mask and its room, used-blobid mask,
# md pages) exactly BYTES long: spdk_bs_init takes the largest md_len whose md area fits in it and
# ends in its last cluster, so data starts at cluster md_size / cluster_size; every load and grow
# finds the same boundary from the super block's md_start and md_len (no new on-disk field).
# bdev_lvol_get_lvstores reports "md_size" for every store:
# ceil((md_start + md_len) / md pages per cluster) * cluster_size. Refusals: -EINVAL (code -22)
# for a size that is not whole clusters, given with a ratio (-m), or larger than the bdev; a size
# too small for the super block, the masks and one md page fails in spdk_bs_init (code -22 or
# -32602 "Invalid argument", by the path the refusal takes).
#
# Layout with 4 KiB md pages and 1 MiB clusters (256 md pages per cluster), as spdk_bs_init lays
# it out:
#   G(n) = ceil((5 + ceil(n / 8)) / 4096)                  pages of a mask of n bits
#   T(L) = 1 + 2 G(L) + max(G(L), G(C0), G(R)) + L         md area in pages for md_len L
#          (C0: clusters at creation; R: clusters of max_growable_size)
#   md_len = the largest L with T(L) <= md_size / 4096;    md_start = T(md_len) - md_len
# On the 4 GiB bases (C0 4096): 8 MiB -> md_start 4, md_len 2044; 3 MiB -> 4, 764; 8 MiB with
# max_growable_size 1 TiB (R 1,048,576, a room of 33 pages) -> 36, 2012; 1 MiB -> 4, 252.
#
# CN only; bases are sparse aio files in the CN process without --fallocate (as growth_reserve.sh),
# 4 GiB, 1 MiB clusters, --clear-method none. Cases, in order (PASS = patched behavior):
#   layout          8 MiB, 3 MiB, 8 MiB with --max-growable-size 1 TiB, and 1 MiB, each on a fresh
#                   file. PASS: the create answers a uuid; md_size is the request; total_md_pages
#                   the computed md_len; total_data_clusters 4096 - md_size / 1 MiB; after a clean
#                   unload, bsinspect super gives the computed md_start and md_len,
#                   ceil(md_end / 256) = md_size / 1 MiB, and md_len + 1 would not fit.
#   report_default  stores made without --md-size at -m 100 and -m 10 (17 MiB and 2 MiB of
#                   metadata). PASS: md_size = ceil(md_end / 256) MiB from bsinspect after a clean
#                   unload, before and after bdev_lvol_load_lvstore; total_data_clusters agrees.
#   refused         each on a fresh file: (a) --md-size 8 MiB + 4 KiB; (b) --md-size 8 MiB with
#                   -m 100; (c) --md-size 8 GiB on the 4 GiB file; (d) 16 KiB clusters with
#                   --md-size 32 KiB (8 pages; the masks of 262,144 clusters alone take 12). PASS:
#                   each answers an error, code -22 for (a)-(c), -22 or -32602 for (d); afterwards
#                   no store is listed, the aio bdev is not claimed, and a valid create (the same
#                   store name) on it succeeds.
#   placement       the file's first 32 MiB filled with 0xA5 before the bdev is created; a store
#                   with --md-size 8 MiB; four thin lvols v0-v3 of 64 MiB; a 4 KiB block tagged
#                   "DNVF14|<lvol>|<cluster>|<nonce>" at the start of 16 clusters of each (one
#                   lvol exported at a time, v0 first); snapshot s0 of v0, its clone k0, and 8
#                   tagged writes into clusters of k0 that s0 holds (copy on write); delete v3;
#                   clean unload; bsinspect scan. PASS: v0's cluster 0 tag (the first data write;
#                   a claim takes the lowest free cluster) is at byte 8 MiB; no tag below 8 MiB;
#                   every tag of a live lvol at or above 8 MiB; no block at or above 8 MiB is an
#                   md page with a valid CRC; [md end, 8 MiB) reads zeros; every block of
#                   [8 MiB, 32 MiB) that is not a tag still holds 0xA5 (creation wrote nothing
#                   past the region).
#   reload          placement's image: (a) bdev_lvol_load_lvstore (clean); (b) kill -9, restart,
#                   bdev_aio_create, bdev_lvol_load_lvstore (dirty); (c) clean unload and
#                   bdev_lvol_load_lvstore --force-recover; after each one more tagged write into a
#                   new cluster of v1; finally a clean unload and the scan. PASS: recovery runs
#                   none / once / once; md_size, total_data_clusters and used_md_pages as after
#                   placement; free_clusters down by exactly one per new write; the scan as in
#                   placement, with the three new tags at or above 8 MiB.
#   grow            a store with --md-size 8 MiB --max-growable-size 8 GiB on 4 GiB; the file
#                   truncated to 6 GiB, bdev_aio_rescan, bdev_lvol_grow_lvstore; clean unload;
#                   bdev_lvol_load_lvstore; a new thin lvol (a metadata change, so the store is
#                   dirty); kill -9; restart; bdev_lvol_load_lvstore (recovery runs, else
#                   INCONCLUSIVE). PASS: total_data_clusters 6144 - 8 after the grow and after both
#                   loads; md_size 8 MiB throughout; bsinspect md_start and md_len as at creation,
#                   ceil(md_end / 256) still 8.
# A case whose setup does not reach the state it tests is INCONCLUSIVE.
#
# The script uses the fork's bdev_lvol_load_lvstore and bdev_lvol_unload_lvstore, and ignores
# DNV_LVOL_OPTS (zero-on-allocate would rewrite the bytes placement checks around new clusters).
#
# Stock v26.09 has no --md-size: every case FAILs without running.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

export LC_ALL=C

dnv_init md_size

# placement and reload check the bytes of new clusters: no zero-on-allocate
DNV_LVOL_OPTS=

F14_PAGE=4096
F14_MIB=$((1 << 20))
F14_CS=$F14_MIB                   # cluster size
F14_PPC=$((F14_CS / F14_PAGE))    # md pages per cluster (256)
F14_SIZE=$((4 << 30))             # every base file
F14_C0=$((F14_SIZE / F14_CS))     # its clusters (4096)
F14_MD=$((8 * F14_MIB))           # placement, reload and grow: md_size 8 MiB
F14_FILL_END=$((32 * F14_MIB))    # placement: 0xA5 over [0, 32 MiB) before the store
F14_TAG="DNVF14|"
F14_NONCE=$(od -An -tx4 -N4 /dev/urandom | tr -d ' \n')
F14_OUT=$DNV_DIR/f14_rpc.out
F14_PIMG=$DNV_DIR/place.img       # placement's image, reloaded by reload
F14_PLACE_OK=0                    # placement left its store cleanly unloaded with its tags
F14_PLACE_MDS= F14_PLACE_TDC= F14_PLACE_USED= F14_PLACE_FREE=
F14_NFAIL=0
declare -A F14_TAGS=()            # tags of live lvols written so far: text -> 1

# ---------------------------------------------------------------------------
# local helpers (prefix f14_)

# f14_rpc <method> ...: a CN RPC that may fail (rpc.py timeout 120 s); output in $F14_OUT, echoed;
# returns its status
f14_rpc() {
	local rc=0
	if cn_rpc_t 120 "$@" > "$F14_OUT" 2>&1; then
		rc=0
	else
		rc=$?
	fi
	echo "f14: rpc $* -> rc=$rc"
	sed 's/^/f14:   | /' "$F14_OUT"
	return $rc
}

# f14_code: the JSON-RPC error code of the last failed f14_rpc, or "none"
f14_code() {
	local c
	c=$(grep -oE '"code": -?[0-9]+' "$F14_OUT" | head -n 1 | awk '{ print $2 }') || true
	echo "${c:-none}"
}

# f14_json <jq filter>: jq on the last f14_rpc output; ERR if it is not JSON
f14_json() { jq -r "$1" "$F14_OUT" 2> /dev/null || echo ERR; }

# f14_field LVS FIELD: a field of bdev_lvol_get_lvstores -l LVS, or ERR
f14_field() { dnv_lvs_field "$1" "$2" 2> /dev/null || echo ERR; }

# f14_kv KEY TEXT: the value of KEY=value in TEXT (bsinspect output)
f14_kv() { sed -n "s/^$1=//p" <<< "$2" | head -n 1; }

# G(n): pages of a mask of n bits; T(L C0 R): md area in pages (header)
f14_G() { echo $(((5 + ($1 + 7) / 8 + F14_PAGE - 1) / F14_PAGE)); }
f14_T() {
	local l=$1 gl gc gr room
	gl=$(f14_G "$l")
	gc=$(f14_G "$2")
	gr=$(f14_G "$3")
	room=$gl
	if ((gc > room)); then
		room=$gc
	fi
	if ((gr > room)); then
		room=$gr
	fi
	echo $((1 + 2 * gl + room + l))
}

# f14_md_len LIMIT C0 R: the largest L with T(L) <= LIMIT pages, 0 if none. T(L) - L does not
# grow as L shrinks, so L = LIMIT - (T(LIMIT) - LIMIT) fits; step up from there.
f14_md_len() {
	local limit=$1 l
	l=$((2 * limit - $(f14_T "$limit" "$2" "$3")))
	if ((l < 0)); then
		l=0
	fi
	while (($(f14_T $((l + 1)) "$2" "$3") <= limit)); do
		l=$((l + 1))
	done
	echo "$l"
}

# f14_newfile IMG SIZE: a fresh sparse file
f14_newfile() {
	rm -f "$1"
	truncate -s "$2" "$1"
}

# f14_aio IMG NAME: an aio bdev on IMG, 4096-byte blocks, no --fallocate
f14_aio() { cn_rpc bdev_aio_create "$1" "$2" 4096; }

# f14_unload LVS: clean unload; true if it answered true
f14_unload() {
	f14_rpc bdev_lvol_unload_lvstore -l "$1" || return 1
	[[ $(f14_json '.') == true ]]
}

# f14_load BDEV [--force-recover]: bdev_lvol_load_lvstore; true if it answered with every lvol found
# opened
f14_load() {
	f14_rpc bdev_lvol_load_lvstore "$@" || return 1
	[[ $(f14_json '.lvols_found') == "$(f14_json '.lvols_opened')" ]]
}

# f14_nrec: lines "Performing recovery on blobstore" in the current CN log
f14_nrec() {
	local n
	n=$(grep -c 'Performing recovery on blobstore' "$DNV_CN_LOG") || n=0
	echo "$n"
}

# f14_super IMG: bsinspect super of IMG into F14_SUP (empty if it failed); echoed
f14_super() {
	F14_SUP=$(bsinspect super --img "$1" 2> "$DNV_DIR/bsi.err") || F14_SUP=
	echo "f14: bsinspect super --img $1:"
	sed 's/^/f14:   | /' <<< "$F14_SUP"
	sed 's/^/f14:   stderr: /' "$DNV_DIR/bsi.err"
}

# f14_cn_restart: kill -9 the CN (if running) and start a new one
f14_cn_restart() {
	dnv_kill_cn
	dnv_start_cn
}

# f14_tags LVOL NAME CLUSTER...: export LVOL (lvs/lvol), write a 4 KiB block tagged
# "DNVF14|NAME|CLUSTER|nonce" (then a newline, zero-padded) at the start of each CLUSTER, unexport.
# Records each acknowledged tag in F14_TAGS; F14_NFAIL counts the failed writes.
f14_tags() {
	local lvol=$1 name=$2 j text f
	shift 2
	dnv_export "$lvol"
	if ! dnv_host_connect; then
		dnv_unexport
		F14_NFAIL=$((F14_NFAIL + $#))
		return 0
	fi
	for j in "$@"; do
		text="${F14_TAG}${name}|${j}|${F14_NONCE}"
		f=$DNV_DIR/tag_${name}_$j
		printf '%s\n' "$text" > "$f"
		truncate -s 4096 "$f"
		if dnv_write "$f" $((j * F14_CS)); then
			F14_TAGS["$text"]=1
		else
			F14_NFAIL=$((F14_NFAIL + 1))
		fi
	done
	dnv_unexport
	return 0
}

# f14_scan_check IMG FIRST: bsinspect scan of IMG (boundary 8 MiB, the tags, 0xA5 up to 32 MiB) and
# placement's conditions; FIRST is the tag that must be at byte 8 MiB. Sets F14_SCAN_OK (1 if all
# hold) and F14_SCAN_DETAIL; always returns 0.
f14_scan_check() {
	local img=$1 first=$2 out rc=0 off text t missing=0 missing_list="" first_at=none
	local below above mdp slack fill past
	local -A at=()
	F14_SCAN_OK=0
	out=$(bsinspect scan --img "$img" --boundary "$F14_MD" --tag "$F14_TAG" --fill 0xa5 \
		--fill-end "$F14_FILL_END" 2> "$DNV_DIR/scan.err") || rc=$?
	echo "f14: bsinspect scan -> rc=$rc"
	sed 's/^/f14:   | /' <<< "$out"
	sed 's/^/f14:   stderr: /' "$DNV_DIR/scan.err"
	if ((rc != 0)); then
		F14_SCAN_DETAIL="bsinspect-scan-failed(rc=$rc)"
		return 0
	fi
	while read -r off text; do
		if [[ -n $text ]]; then
			at["$text"]+="$off "
		fi
	done < <(sed -n 's/^tag=//p' <<< "$out")
	for t in "${!F14_TAGS[@]}"; do
		if [[ -z ${at["$t"]:-} ]]; then
			missing=$((missing + 1))
			if ((missing <= 5)); then
				missing_list+="$t "
			fi
		fi
	done
	if [[ -n ${at["$first"]:-} ]]; then
		first_at=${at["$first"]% }
	fi
	below=$(f14_kv tags_below "$out")
	above=$(f14_kv tags_at_or_above "$out")
	mdp=$(f14_kv md_pages_at_or_above "$out")
	slack=$(f14_kv nonzero_slack_blocks "$out")
	fill=$(f14_kv fill_blocks_changed "$out")
	past=$(f14_kv md_end_past_boundary "$out")
	F14_SCAN_DETAIL="tags_below=$below tags_at_or_above=$above live_tags=${#F14_TAGS[@]} missing=$missing${missing_list:+($missing_list)}"
	F14_SCAN_DETAIL+=" first_write_at=$first_at md_pages_at_or_above=$mdp md_end_past_8MiB=$past"
	F14_SCAN_DETAIL+=" nonzero_slack_blocks=$slack fill_blocks_changed=$fill"
	if [[ $below == 0 && $mdp == 0 && $slack == 0 && $fill == 0 && $past == 0 ]] &&
		((missing == 0)) && [[ " $first_at " == *" $F14_MD "* ]]; then
		F14_SCAN_OK=1
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case layout

f14_layout() {
	local why="" summary="" spec mib r rclus kpages exp_len exp_start img=$DNV_DIR/layout.img
	local uuid mds tmp tdc md_start md_len md_end
	local -a args

	f14_cn_restart
	for spec in 8:0 3:0 8:1099511627776 1:0; do
		mib=${spec%%:*} r=${spec#*:}
		rclus=$(((r + F14_CS - 1) / F14_CS))
		kpages=$((mib * F14_MIB / F14_PAGE))
		exp_len=$(f14_md_len "$kpages" "$F14_C0" "$rclus")
		exp_start=$(($(f14_T "$exp_len" "$F14_C0" "$rclus") - exp_len))
		echo "f14: layout ${mib} MiB, reserve $r bytes ($rclus clusters): expected md_start=$exp_start md_len=$exp_len"
		f14_newfile "$img" "$F14_SIZE"
		f14_aio "$img" l14
		args=(-c "$F14_CS" --clear-method none --md-size $((mib * F14_MIB)))
		if ((r != 0)); then
			args+=(--max-growable-size "$r")
		fi
		if ! f14_rpc bdev_lvol_create_lvstore l14 lvs14 "${args[@]}"; then
			why+="${mib}M/$rclus:create-failed(code $(f14_code)) "
			cn_rpc bdev_aio_delete l14 || true
			continue
		fi
		# rpc.py prints a string answer bare, not as JSON
		uuid=$(tr -d '"[:space:]' < "$F14_OUT")
		mds=$(f14_field lvs14 md_size)
		tmp=$(f14_field lvs14 total_md_pages)
		tdc=$(f14_field lvs14 total_data_clusters)
		if ! f14_unload lvs14; then
			why+="${mib}M/$rclus:unload-failed "
		fi
		f14_super "$img"
		md_start=$(f14_kv md_start "$F14_SUP")
		md_len=$(f14_kv md_len "$F14_SUP")
		md_end=$(f14_kv md_end "$F14_SUP")
		summary+="${mib}M/$rclus:start=$md_start,len=$md_len,md_size=$mds,tdc=$tdc "
		if [[ ! $uuid =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]]; then
			why+="${mib}M/$rclus:answer=$uuid(not-a-uuid) "
		fi
		if [[ $mds != $((mib * F14_MIB)) ]]; then
			why+="${mib}M/$rclus:md_size=$mds "
		fi
		if [[ $tmp != "$exp_len" ]]; then
			why+="${mib}M/$rclus:total_md_pages=$tmp(want:$exp_len) "
		fi
		if [[ $tdc != $((F14_C0 - mib)) ]]; then
			why+="${mib}M/$rclus:total_data_clusters=$tdc(want:$((F14_C0 - mib))) "
		fi
		if [[ ! $md_len =~ ^[0-9]+$ || ! $md_start =~ ^[0-9]+$ || ! $md_end =~ ^[0-9]+$ ]]; then
			why+="${mib}M/$rclus:bsinspect-super-failed "
		else
			if ((md_start != exp_start || md_len != exp_len)); then
				why+="${mib}M/$rclus:on-disk-start=$md_start,len=$md_len(want:$exp_start,$exp_len) "
			fi
			if (((md_end + F14_PPC - 1) / F14_PPC != mib)); then
				why+="${mib}M/$rclus:ceil(md_end=$md_end/256)!=$mib "
			fi
			if (($(f14_T $((md_len + 1)) "$F14_C0" "$rclus") <= kpages)); then
				why+="${mib}M/$rclus:md_len+1-fits "
			fi
		fi
		cn_rpc bdev_aio_delete l14 || true
		rm -f "$img"
	done
	dnv_kill_cn

	if [[ -z $why ]]; then
		dnv_result layout PASS "$summary"
	else
		dnv_result layout FAIL "$why; $summary"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case report_default

f14_report_default() {
	local why="" summary="" m img=$DNV_DIR/report.img mds1 tdc1 mds2 tdc2 md_end exp

	f14_cn_restart
	for m in 100 10; do
		f14_newfile "$img" "$F14_SIZE"
		f14_aio "$img" d14
		if ! f14_rpc bdev_lvol_create_lvstore d14 lvs14d -c "$F14_CS" --clear-method none -m "$m"; then
			why+="m$m:create-failed(code $(f14_code)) "
			cn_rpc bdev_aio_delete d14 || true
			continue
		fi
		mds1=$(f14_field lvs14d md_size)
		tdc1=$(f14_field lvs14d total_data_clusters)
		if ! f14_unload lvs14d; then
			why+="m$m:unload-failed "
		fi
		f14_super "$img"
		md_end=$(f14_kv md_end "$F14_SUP")
		mds2=ERR tdc2=ERR
		if f14_load d14; then
			mds2=$(f14_field lvs14d md_size)
			tdc2=$(f14_field lvs14d total_data_clusters)
			f14_unload lvs14d || why+="m$m:second-unload-failed "
		else
			why+="m$m:load-failed "
		fi
		if [[ ! $md_end =~ ^[0-9]+$ ]]; then
			why+="m$m:bsinspect-super-failed "
			exp=ERR
		else
			exp=$((((md_end + F14_PPC - 1) / F14_PPC) * F14_CS))
		fi
		summary+="m$m:md_end=$md_end,md_size=$mds1/$mds2(want:$exp),tdc=$tdc1/$tdc2 "
		if [[ $mds1 != "$exp" || $mds2 != "$exp" ]]; then
			why+="m$m:md_size=$mds1,after-load=$mds2(want:$exp) "
		elif [[ $tdc1 != $((F14_C0 - exp / F14_CS)) || $tdc2 != "$tdc1" ]]; then
			why+="m$m:total_data_clusters=$tdc1/$tdc2(want:$((F14_C0 - exp / F14_CS))) "
		fi
		cn_rpc bdev_aio_delete d14 || true
		rm -f "$img"
	done
	dnv_kill_cn

	if [[ -z $why ]]; then
		dnv_result report_default PASS "$summary"
	else
		dnv_result report_default FAIL "$why; $summary"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case refused

f14_refused() {
	local why="" summary="" spec name cs mds extra rc code nlvs claimed ok_rc img=$DNV_DIR/refused.img
	local -a args

	f14_cn_restart
	for spec in "a:$F14_CS:$((F14_MD + F14_PAGE)):" "b:$F14_CS:$F14_MD:-m 100" \
		"c:$F14_CS:$((8 << 30)):" "d:16384:32768:"; do
		IFS=: read -r name cs mds extra <<< "$spec"
		f14_newfile "$img" "$F14_SIZE"
		f14_aio "$img" r14
		args=(-c "$cs" --clear-method none --md-size "$mds")
		if [[ -n $extra ]]; then
			# shellcheck disable=SC2206 # "-m 100": two words
			args+=($extra)
		fi
		rc=0
		f14_rpc bdev_lvol_create_lvstore r14 lvs14r "${args[@]}" || rc=$?
		code=$(f14_code)
		nlvs=$(dnv_lvs_count 2> /dev/null) || nlvs=ERR
		claimed=$(cn_rpc bdev_get_bdevs -b r14 2> /dev/null | jq -r '.[0].claimed' 2> /dev/null) || claimed=ERR
		ok_rc=0
		f14_rpc bdev_lvol_create_lvstore r14 lvs14r -c "$F14_CS" --clear-method none --md-size "$F14_MD" || ok_rc=$?
		if ((ok_rc == 0)); then
			cn_rpc bdev_lvol_delete_lvstore -l lvs14r || true
		fi
		summary+="($name) rc=$rc code=$code lvstores=$nlvs claimed=$claimed valid_create_rc=$ok_rc; "
		if ((rc == 0)); then
			why+="($name)accepted "
		elif [[ $name != d && $code != -22 ]] || [[ $name == d && $code != -22 && $code != -32602 ]]; then
			why+="($name)code=$code "
		fi
		if [[ $nlvs != 0 || $claimed != false || $ok_rc != 0 ]]; then
			why+="($name)left-state:lvstores=$nlvs,claimed=$claimed,valid_create_rc=$ok_rc "
		fi
		cn_rpc bdev_aio_delete r14 || true
		rm -f "$img"
	done
	dnv_kill_cn

	if [[ -z $why ]]; then
		dnv_result refused PASS "$summary"
	else
		dnv_result refused FAIL "$why; $summary"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case placement

f14_placement() {
	local img=$F14_PIMG why="" i t clusters

	F14_PLACE_OK=0
	F14_NFAIL=0
	F14_TAGS=()
	f14_cn_restart
	f14_newfile "$img" "$F14_SIZE"
	if ! dd if=/dev/zero bs=1M count=$((F14_FILL_END / F14_MIB)) status=none | tr '\000' '\245' |
		dd of="$img" bs=1M iflag=fullblock oflag=direct conv=notrunc status=none; then
		dnv_result placement INCONCLUSIVE "the 0xA5 fill of the file failed"
		return 0
	fi
	f14_aio "$img" p14
	if ! f14_rpc bdev_lvol_create_lvstore p14 lvs14p -c "$F14_CS" --clear-method none --md-size "$F14_MD"; then
		dnv_result placement FAIL "bdev_lvol_create_lvstore --md-size $F14_MD failed (code $(f14_code))"
		return 0
	fi
	for i in 0 1 2 3; do
		cn_rpc bdev_lvol_create -l lvs14p -t "v$i" 64
	done
	clusters=$(seq 0 4 60)
	for i in 0 1 2 3; do
		# shellcheck disable=SC2086 # the cluster list
		f14_tags "lvs14p/v$i" "v$i" $clusters
	done
	cn_rpc bdev_lvol_snapshot lvs14p/v0 s0
	cn_rpc bdev_lvol_clone lvs14p/s0 k0
	f14_tags lvs14p/k0 k0 0 4 8 12 16 20 24 28
	cn_rpc bdev_lvol_delete lvs14p/v3
	for t in "${!F14_TAGS[@]}"; do
		if [[ $t == "${F14_TAG}v3|"* ]]; then
			unset 'F14_TAGS[$t]'
		fi
	done
	cn_rpc bdev_lvol_get_lvstores -l lvs14p
	F14_PLACE_MDS=$(f14_field lvs14p md_size)
	F14_PLACE_TDC=$(f14_field lvs14p total_data_clusters)
	F14_PLACE_USED=$(f14_field lvs14p used_md_pages)
	F14_PLACE_FREE=$(f14_field lvs14p free_clusters)
	if ((F14_NFAIL != 0)); then
		dnv_result placement INCONCLUSIVE "$F14_NFAIL tagged write(s) failed"
		return 0
	fi
	if ! f14_unload lvs14p; then
		dnv_result placement INCONCLUSIVE "the clean unload failed"
		return 0
	fi
	dnv_kill_cn

	f14_scan_check "$img" "${F14_TAG}v0|0|$F14_NONCE"
	F14_PLACE_OK=1
	if [[ $F14_PLACE_MDS != "$F14_MD" ]]; then
		why+="md_size=$F14_PLACE_MDS "
	fi
	if ((F14_SCAN_OK != 1)); then
		why+="scan "
	fi
	if [[ -z $why ]]; then
		dnv_result placement PASS "$F14_SCAN_DETAIL"
	else
		dnv_result placement FAIL "${why}: $F14_SCAN_DETAIL"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case reload

# f14_reload_step TAG RECOVERIES: after a load, check md_size, total_data_clusters, used_md_pages
# against placement's, free_clusters against F14_FREE and the recovery count of the load; then
# one tagged write into v1's cluster F14_NEXT_CLUSTER and free_clusters one less. Adds to reload's
# why and steps.
f14_reload_step() {
	local tag=$1 rec=$2 mds tdc used free free2
	mds=$(f14_field lvs14p md_size)
	tdc=$(f14_field lvs14p total_data_clusters)
	used=$(f14_field lvs14p used_md_pages)
	free=$(f14_field lvs14p free_clusters)
	if [[ $mds != "$F14_PLACE_MDS" || $tdc != "$F14_PLACE_TDC" || $used != "$F14_PLACE_USED" ]]; then
		why+="$tag:md_size=$mds,tdc=$tdc,used_md_pages=$used(want:$F14_PLACE_MDS,$F14_PLACE_TDC,$F14_PLACE_USED) "
	fi
	if [[ $free != "$F14_FREE" ]]; then
		why+="$tag:free_clusters=$free(want:$F14_FREE) "
	fi
	f14_tags lvs14p/v1 v1 "$F14_NEXT_CLUSTER"
	free2=$(f14_field lvs14p free_clusters)
	used=$(f14_field lvs14p used_md_pages)
	if [[ $free2 != $((F14_FREE - 1)) || $used != "$F14_PLACE_USED" ]]; then
		why+="$tag:after-write:free_clusters=$free2(want:$((F14_FREE - 1))),used_md_pages=$used "
	fi
	steps+="$tag:recovery=$rec,free=$free->$free2 "
	F14_FREE=$((F14_FREE - 1))
	F14_NEXT_CLUSTER=$((F14_NEXT_CLUSTER + 1))
}

f14_reload() {
	local img=$F14_PIMG why="" steps="" n0 n1

	if ((F14_PLACE_OK != 1)) || [[ ! $F14_PLACE_FREE =~ ^[0-9]+$ ]]; then
		dnv_result reload INCONCLUSIVE "placement did not leave its store unloaded with its tags"
		return 0
	fi
	F14_FREE=$F14_PLACE_FREE
	F14_NEXT_CLUSTER=1
	F14_NFAIL=0

	# (a) clean load
	f14_cn_restart
	f14_aio "$img" p14
	n0=$(f14_nrec)
	if ! f14_load p14; then
		dnv_result reload FAIL "the clean load of placement's store failed"
		return 0
	fi
	n1=$(f14_nrec)
	if ((n1 - n0 != 0)); then
		why+="clean:recovery-ran "
	fi
	f14_reload_step clean $((n1 - n0))

	# (b) kill -9, dirty load
	dnv_kill_cn
	dnv_start_cn
	f14_aio "$img" p14
	n0=$(f14_nrec)
	if ! f14_load p14; then
		dnv_result reload FAIL "the load after kill -9 failed; ${why}"
		return 0
	fi
	n1=$(f14_nrec)
	if ((n1 - n0 != 1)); then
		why+="dirty:recovery-lines=$((n1 - n0))(want:1) "
	fi
	f14_reload_step dirty $((n1 - n0))

	# (c) clean unload, load with force_recover
	if ! f14_unload lvs14p; then
		dnv_result reload INCONCLUSIVE "the clean unload before --force-recover failed; ${why}"
		return 0
	fi
	n0=$(f14_nrec)
	if ! f14_load p14 --force-recover; then
		dnv_result reload FAIL "the load with --force-recover failed; ${why}"
		return 0
	fi
	n1=$(f14_nrec)
	if ((n1 - n0 != 1)); then
		why+="force_recover:recovery-lines=$((n1 - n0))(want:1) "
	fi
	f14_reload_step force_recover $((n1 - n0))

	if ((F14_NFAIL != 0)); then
		dnv_result reload INCONCLUSIVE "$F14_NFAIL tagged write(s) failed; ${why}"
		return 0
	fi
	if ! f14_unload lvs14p; then
		dnv_result reload INCONCLUSIVE "the final clean unload failed; ${why}"
		return 0
	fi
	dnv_kill_cn
	f14_scan_check "$img" "${F14_TAG}v0|0|$F14_NONCE"
	if ((F14_SCAN_OK != 1)); then
		why+="scan "
	fi
	if [[ -z $why ]]; then
		dnv_result reload PASS "$steps; $F14_SCAN_DETAIL"
	else
		dnv_result reload FAIL "${why}; $steps; $F14_SCAN_DETAIL"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case grow

f14_grow() {
	local img=$DNV_DIR/grow.img why="" summary="" exp_len exp_start rclus nb md_start0 md_len0 n0 n1
	local tdc1 mds1 tdc2 mds2 tdc3 mds3 md_start md_len md_end want_tdc=$((6144 - 8))

	rclus=$(((8 << 30) / F14_CS))
	exp_len=$(f14_md_len $((F14_MD / F14_PAGE)) "$F14_C0" "$rclus")
	exp_start=$(($(f14_T "$exp_len" "$F14_C0" "$rclus") - exp_len))
	f14_cn_restart
	f14_newfile "$img" "$F14_SIZE"
	f14_aio "$img" g14
	if ! f14_rpc bdev_lvol_create_lvstore g14 lvs14g -c "$F14_CS" --clear-method none --md-size "$F14_MD" \
		--max-growable-size $((8 << 30)); then
		dnv_result grow FAIL "bdev_lvol_create_lvstore --md-size $F14_MD --max-growable-size 8 GiB failed (code $(f14_code))"
		return 0
	fi
	# the super block as written at creation (layout fields only; the store is loaded)
	f14_super "$img"
	md_start0=$(f14_kv md_start "$F14_SUP")
	md_len0=$(f14_kv md_len "$F14_SUP")
	if [[ $md_start0 != "$exp_start" || $md_len0 != "$exp_len" ]]; then
		why+="created:md_start=$md_start0,md_len=$md_len0(want:$exp_start,$exp_len) "
	fi

	# grow the file to 6 GiB and the store with it
	truncate -s $((6 << 30)) "$img"
	cn_rpc bdev_aio_rescan g14
	nb=$(cn_rpc bdev_get_bdevs -b g14 | jq -r '.[0].num_blocks') || nb=ERR
	if [[ $nb != $(((6 << 30) / 4096)) ]]; then
		dnv_result grow INCONCLUSIVE "bdev_aio_rescan did not take the new size (num_blocks=$nb)"
		return 0
	fi
	if ! f14_rpc bdev_lvol_grow_lvstore -l lvs14g; then
		dnv_result grow FAIL "bdev_lvol_grow_lvstore failed (code $(f14_code))"
		return 0
	fi
	tdc1=$(f14_field lvs14g total_data_clusters)
	mds1=$(f14_field lvs14g md_size)

	# clean unload, the super block, clean load
	if ! f14_unload lvs14g; then
		dnv_result grow INCONCLUSIVE "the clean unload after the grow failed; ${why}"
		return 0
	fi
	f14_super "$img"
	md_start=$(f14_kv md_start "$F14_SUP")
	md_len=$(f14_kv md_len "$F14_SUP")
	md_end=$(f14_kv md_end "$F14_SUP")
	if [[ $md_start != "$md_start0" || $md_len != "$md_len0" ]]; then
		why+="after-grow:md_start=$md_start,md_len=$md_len(created:$md_start0,$md_len0) "
	fi
	if [[ ! $md_end =~ ^[0-9]+$ ]] || (((md_end + F14_PPC - 1) / F14_PPC != F14_MD / F14_CS)); then
		why+="after-grow:md_end=$md_end(ceil/256!=8) "
	fi
	if ! f14_load g14; then
		dnv_result grow FAIL "the clean load after the grow failed; ${why}"
		return 0
	fi
	tdc2=$(f14_field lvs14g total_data_clusters)
	mds2=$(f14_field lvs14g md_size)

	# a metadata change, kill -9, dirty load
	cn_rpc bdev_lvol_create -l lvs14g -t g 64
	dnv_kill_cn
	f14_super "$img"
	md_start=$(f14_kv md_start "$F14_SUP")
	md_len=$(f14_kv md_len "$F14_SUP")
	if [[ $md_start != "$md_start0" || $md_len != "$md_len0" ]]; then
		why+="after-kill:md_start=$md_start,md_len=$md_len "
	fi
	dnv_start_cn
	f14_aio "$img" g14
	n0=$(f14_nrec)
	if ! f14_load g14; then
		dnv_result grow FAIL "the load after kill -9 failed; ${why}"
		return 0
	fi
	n1=$(f14_nrec)
	tdc3=$(f14_field lvs14g total_data_clusters)
	mds3=$(f14_field lvs14g md_size)
	f14_unload lvs14g || true
	dnv_kill_cn

	summary="md_start=$md_start0 md_len=$md_len0 total_data_clusters grow/clean/dirty=$tdc1/$tdc2/$tdc3 md_size=$mds1/$mds2/$mds3 recovery=$((n1 - n0))"
	if [[ $tdc1 != "$want_tdc" || $tdc2 != "$want_tdc" || $tdc3 != "$want_tdc" ]]; then
		why+="total_data_clusters(want:$want_tdc) "
	fi
	if [[ $mds1 != "$F14_MD" || $mds2 != "$F14_MD" || $mds3 != "$F14_MD" ]]; then
		why+="md_size(want:$F14_MD) "
	fi
	if [[ -n $why ]]; then
		dnv_result grow FAIL "$why; $summary"
	elif ((n1 - n0 < 1)); then
		dnv_result grow INCONCLUSIVE "the load after kill -9 ran no recovery; $summary"
	else
		dnv_result grow PASS "$summary"
	fi
	return 0
}

# ---------------------------------------------------------------------------

# f14_stock WHY: every case FAIL
f14_stock() {
	local c
	for c in layout report_default refused placement reload grow; do
		dnv_result "$c" FAIL "$1"
	done
}

if ! dnv_have_param bdev_lvol_create_lvstore md-size; then
	f14_stock "bdev_lvol_create_lvstore has no --md-size in rpc.py (stock build, or the fork before md_size)"
elif ! "$rpc_py" bdev_lvol_load_lvstore --help &> /dev/null ||
	! "$rpc_py" bdev_lvol_unload_lvstore --help &> /dev/null; then
	f14_stock "bdev_lvol_load_lvstore / bdev_lvol_unload_lvstore not in rpc.py (stock build)"
else
	run_test "dnv_f14_layout" f14_layout
	run_test "dnv_f14_report_default" f14_report_default
	run_test "dnv_f14_refused" f14_refused
	run_test "dnv_f14_placement" f14_placement
	run_test "dnv_f14_reload" f14_reload
	run_test "dnv_f14_grow" f14_grow
fi
dnv_finish
