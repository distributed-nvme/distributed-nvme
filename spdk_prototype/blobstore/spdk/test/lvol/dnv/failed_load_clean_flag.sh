#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F8: a failed load must not mark a store clean (fork change 20).
#
# Image Y holds a DIRTY store named "dup" (created, then kill -9). A new CN creates another store
# named "dup" on image X, then loads Y by examine. The load runs recovery on Y, then fails on the
# name collision (-EEXIST). The process never owned Y's store, so that failure must not write
# anything that claims Y was shut down cleanly: Y's super block must still say clean=0.
#
# Stock v26.09: lvs_read_uuid() -> add_lvs_to_list() fails -> spdk_blob_close(super blob) ->
# close_super_blob_with_error_cb() -> spdk_bs_unload(), a normal unload: it reads the super block,
# writes the three masks, then writes the super block with clean=1 (blobstore.c
# bs_unload_write_used_clusters_cpl). So Y's clean flag flips 0 -> 1 and the next load of Y skips
# recovery. The fork (change 20) abandons the blobstore before that unload (no masks, no
# clean=1).
#
# Cases:
#   clean_flag     PASS if Y still shows clean=0 after the failed load (stock: clean=1, FAIL), and
#                  the failed load released Y's base (bdev_aio_delete y0 completes; guards against
#                  a "fix" that leaks the blobstore instead of abandoning it).
#                  INCONCLUSIVE if the setup did not produce a dirty Y, or the collision did not
#                  happen as designed (Y loaded, no recovery ran in the failed load, CN died, ...).
#   sanity_reload  a fresh CN loads Y alone and sees its lvol dup/t, with the uuid Y was created
#                  with. Whether that load runs recovery must match the clean flag measured in
#                  clean_flag (recovery iff clean=0): on stock it does not run recovery, because
#                  the failed load marked Y clean; with the fork it does. PASS on both builds.
#
# Sizes: Y and X are 1 GiB aio files in the CN process, 4 MiB clusters, default md ratio; dup on
# Y has one thick lvol t of 64 MiB. No DN, no host IO: only the CN's own metadata IO matters.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

dnv_init failed_load_clean_flag

F8_Y=$DNV_DIR/Y.img
F8_X=$DNV_DIR/X.img
F8_LVS=dup
F8_LVOL=t
# INFO/DEBUG lines of the collision path (printed by debug builds only; evidence, not criteria):
# lvol "lvolstore with name dup already exists", vbdev_lvol "... conflicts with name for already
# loaded lvs", blob "Syncing blobstore" (spdk_bs_unload).
F8_LOGFLAGS=(-L lvol -L vbdev_lvol -L blob)

F8_Y_UUID=        # uuid of Y's store, from its creation
F8_CLEAN_AFTER=   # Y's clean flag after the failed load ("" = not measured)

# ---------------------------------------------------------------------------
# local helpers (prefix f8_)

# f8_super IMG TAG: print `bsinspect.py super` for IMG and cross-check the clean flag with a raw
# read of the u32 at byte 16 of page 0. Sets F8_SUPER_OUT, F8_CLEAN, F8_CLEAN_RAW, F8_CRC_OK and
# F8_SIG; returns bsinspect's exit status.
f8_super() {
	local img=$1 tag=$2 rc=0
	F8_SUPER_OUT=$(bsinspect super --img "$img" 2>&1) || rc=$?
	echo "f8: [$tag] bsinspect super --img $img -> rc=$rc"
	sed 's/^/f8:   | /' <<< "$F8_SUPER_OUT"
	F8_CLEAN=$(sed -n 's/^clean=//p' <<< "$F8_SUPER_OUT")
	F8_CRC_OK=$(sed -n 's/^crc_ok=//p' <<< "$F8_SUPER_OUT")
	F8_SIG=$(sed -n 's/^signature=//p' <<< "$F8_SUPER_OUT")
	F8_CLEAN_RAW=$(dd if="$img" bs=4096 count=1 iflag=direct status=none | od -An -tu4 -j16 -N4 | tr -d ' ') ||
		F8_CLEAN_RAW=ERR
	echo "f8: [$tag] clean=${F8_CLEAN:-?} (raw u32 at byte 16: ${F8_CLEAN_RAW:-?}) crc_ok=${F8_CRC_OK:-?} signature=${F8_SIG:-?}"
	return $rc
}

# f8_changed_fields BEFORE AFTER: "key:old->new" for every key=value line whose value changed
f8_changed_fields() {
	awk -F= 'NR == FNR { a[$1] = $2; next } ($1 in a) && a[$1] != $2 { printf "%s:%s->%s ", $1, a[$1], $2 }' \
		<(echo "$1") <(echo "$2")
}

# f8_log_evidence TAG: the CN log lines that tell the load story
f8_log_evidence() {
	echo "f8: [$1] CN log $DNV_CN_LOG, lines of interest:"
	grep -nE 'Performing recovery|Recover: blob|already exists|conflicts with name|Syncing blobstore|Loading blobstore|Lvol store found|Lvol store not found|Failed|failed|ERROR|assert' \
		"$DNV_CN_LOG" | tail -n 40 | sed 's/^/f8:   | /' || true
}

# ---------------------------------------------------------------------------
# case clean_flag

clean_flag() {
	local valid=1 why="" detail="" before after changed x_uuid nlvs listed listed_uuid claimed n released=0

	# 1. image Y with a dirty store "dup" and a thick lvol: create, then kill -9
	dnv_start_cn
	dnv_cn_aio y0 1G "$F8_Y"
	F8_Y_UUID=$(cn_rpc bdev_lvol_create_lvstore y0 "$F8_LVS" -c 4194304)
	cn_rpc bdev_lvol_create -l "$F8_LVS" "$F8_LVOL" 64
	echo "f8: Y: store $F8_LVS uuid $F8_Y_UUID, free_clusters=$(dnv_lvs_field "$F8_LVS" free_clusters)" \
		"total_data_clusters=$(dnv_lvs_field "$F8_LVS" total_data_clusters)"
	dnv_kill_cn
	if ! f8_super "$F8_Y" "Y after kill -9 (before the failed load)"; then
		valid=0 why+="Y-super-unreadable-before "
	fi
	before=$F8_SUPER_OUT
	if [[ $F8_CLEAN != 0 || $F8_CLEAN_RAW != 0 ]]; then
		valid=0 why+="precondition:Y-not-dirty(clean=${F8_CLEAN:-?},raw=${F8_CLEAN_RAW:-?}) "
	fi

	# 2. a new CN; image X with a new store also named "dup"
	dnv_start_cn "${F8_LOGFLAGS[@]}"
	dnv_cn_aio x0 1G "$F8_X"
	x_uuid=$(cn_rpc bdev_lvol_create_lvstore x0 "$F8_LVS" -c 4194304)
	echo "f8: X: store $F8_LVS uuid $x_uuid"

	# 3. load Y by examine: recovery runs, then the load fails with -EEXIST (name collision).
	#    bdev_examine answers when the examine starts and never reports a failure.
	dnv_cn_aio y0 - "$F8_Y"
	if ! dnv_examine y0; then
		valid=0 why+="bdev_examine/wait-rpc-failed "
	fi

	# the collision must have happened: X's store is the only "dup", y0 is not claimed,
	# and the failed load ran recovery on Y (Y was dirty)
	listed=$(cn_rpc bdev_lvol_get_lvstores | jq -c '[.[] | {name, uuid, base_bdev}]')
	nlvs=$(jq length <<< "$listed")
	listed_uuid=$(jq -r --arg n "$F8_LVS" 'map(select(.name == $n)) | .[0].uuid // ""' <<< "$listed")
	claimed=$(cn_rpc bdev_get_bdevs -b y0 | jq -r '.[0].claimed')
	echo "f8: after examine of y0: lvstores=$listed y0.claimed=$claimed"
	if [[ $nlvs != 1 || $listed_uuid != "$x_uuid" ]]; then
		valid=0 why+="collision-not-seen(lvstores=$listed) "
	fi
	if [[ $claimed != false ]]; then
		valid=0 why+="y0-claimed=$claimed "
	fi
	if dnv_cn_log_has "Performing recovery on blobstore"; then
		detail+="failed-load-ran-recovery "
	else
		valid=0 why+="no-recovery-in-failed-load "
	fi
	if dnv_cn_log_has "lvolstore with name $F8_LVS already exists"; then
		detail+="log:EEXIST "
	fi
	n=$(grep -c "Syncing blobstore" "$DNV_CN_LOG") || n=0
	echo "f8: 'Syncing blobstore' (spdk_bs_unload, debug log) lines in the collision CN: $n"
	# The failed load must also have let go of Y's base (blobstore freed, descriptor closed), so
	# deleting y0 completes at once. A "fix" that skips the unload instead of abandoning it would
	# leave clean=0 too, but keep y0 open: the REMOVE event finds no store and the delete hangs.
	# Deleting y0 writes nothing to Y.
	if ! dnv_cn_alive; then
		valid=0 why+="collision-CN-died(see-$DNV_CN_LOG) "
	elif cn_rpc_t 20 bdev_aio_delete y0; then
		released=1 detail+="y0-released "
	else
		detail+="y0-NOT-released(bdev_aio_delete-failed-or-timed-out) "
	fi
	echo "f8: y0 released after the failed load: $released"
	f8_log_evidence "collision"

	# 4. kill -9: nothing else may touch Y
	dnv_kill_cn

	# 5. Y must still be dirty
	if ! f8_super "$F8_Y" "Y after the failed load"; then
		valid=0 why+="Y-super-unreadable-after "
	fi
	after=$F8_SUPER_OUT
	if [[ $F8_CRC_OK != 1 || $F8_SIG != SPDKBLOB ]]; then
		valid=0 why+="Y-super-bad(crc_ok=${F8_CRC_OK:-?},sig=${F8_SIG:-?}) "
	fi
	if [[ $F8_CLEAN != "$F8_CLEAN_RAW" ]]; then
		valid=0 why+="bsinspect-vs-raw-mismatch(${F8_CLEAN:-?}/${F8_CLEAN_RAW:-?}) "
	fi
	changed=$(f8_changed_fields "$before" "$after")
	echo "f8: super block fields changed by the failed load: ${changed:-none}"
	if [[ $F8_CLEAN == 0 || $F8_CLEAN == 1 ]]; then
		F8_CLEAN_AFTER=$F8_CLEAN
	fi
	if [[ $F8_CLEAN == 1 ]]; then
		# evidence: the masks the normal unload wrote (readable only when clean=1)
		bsinspect used-md --img "$F8_Y" | sed 's/^/f8:   used-md | /' || true
	fi

	if ((valid == 0)); then
		dnv_result clean_flag INCONCLUSIVE "setup-invalid: $why clean_after=${F8_CLEAN:-?} $detail"
	elif [[ $F8_CLEAN == 0 ]] && ((released)); then
		dnv_result clean_flag PASS "Y still clean=0 after the failed load (name collision); super changed: ${changed:-none}; $detail"
	elif [[ $F8_CLEAN == 0 ]]; then
		dnv_result clean_flag FAIL "Y stayed clean=0 but the failed load did not release y0 (blobstore not unloaded?); super changed: ${changed:-none}; $detail"
	else
		dnv_result clean_flag FAIL "failed load (name collision, -EEXIST) marked dirty Y clean: clean 0->${F8_CLEAN:-?}; super changed: ${changed:-none}; $detail"
	fi
}

# ---------------------------------------------------------------------------
# case sanity_reload

sanity_reload() {
	local ok=1 detail="" uuid aliases recov=0

	dnv_start_cn
	dnv_cn_aio y0 - "$F8_Y"
	if ! dnv_examine y0; then
		ok=0 detail+="bdev_examine/wait-rpc-failed "
	fi
	if dnv_cn_log_has "Performing recovery on blobstore"; then
		recov=1
	fi
	f8_log_evidence "reload"
	if ! dnv_lvs_exists "$F8_LVS"; then
		ok=0 detail+="store-$F8_LVS-not-loaded "
	else
		uuid=$(dnv_lvs_field "$F8_LVS" uuid)
		if [[ $uuid != "$F8_Y_UUID" ]]; then
			ok=0 detail+="uuid-mismatch($uuid!=$F8_Y_UUID) "
		fi
		aliases=$(cn_rpc bdev_lvol_get_lvols -l "$F8_LVS" | jq -r '[.[].alias] | join(",")')
		echo "f8: reload of Y: store uuid $uuid, lvols: $aliases"
		if [[ $aliases != "$F8_LVS/$F8_LVOL" ]]; then
			ok=0 detail+="lvols=[$aliases]!=[$F8_LVS/$F8_LVOL] "
		elif ! cn_rpc bdev_get_bdevs -b "$F8_LVS/$F8_LVOL" > /dev/null; then
			ok=0 detail+="bdev-$F8_LVS/$F8_LVOL-not-registered "
		else
			detail+="lvol-$F8_LVS/$F8_LVOL-loaded "
		fi
	fi
	if ((recov)); then
		detail+="recovery-ran "
	else
		detail+="no-recovery "
	fi
	# recovery must run iff the super block said clean=0
	if [[ $F8_CLEAN_AFTER == 1 ]] && ((recov)); then
		ok=0 detail+="inconsistent:clean=1-but-recovery-ran "
	elif [[ $F8_CLEAN_AFTER == 0 ]] && ((!recov)); then
		ok=0 detail+="inconsistent:clean=0-but-no-recovery "
	elif [[ $F8_CLEAN_AFTER == 1 ]]; then
		detail+="(Y was marked clean by the failed load) "
	elif [[ $F8_CLEAN_AFTER == 0 ]]; then
		detail+="(Y stayed dirty) "
	else
		detail+="(clean flag not measured) "
	fi
	dnv_kill_cn

	if ((ok)); then
		dnv_result sanity_reload PASS "$detail"
	else
		dnv_result sanity_reload FAIL "$detail"
	fi
}

run_test "dnv_failed_load_clean_flag" clean_flag
run_test "dnv_failed_load_sanity_reload" sanity_reload
dnv_finish
