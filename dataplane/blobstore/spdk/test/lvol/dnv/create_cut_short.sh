#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F19: a store whose create was cut short loads as "no valid store" (fork change 69).
#
# An lvol store's create writes its base in this order, each write after the one before it has
# ended: zeros over the metadata region; the blobstore's super block, which names no super blob
# yet (super_blob 0xffffffffffffffff); the super blob's root page, without xattrs; the super block
# again, naming the super blob; the super blob's root page again, with the xattrs uuid and name, in
# one metadata write. The create hands the store to its caller only in the callback that follows
# that last write (the lvol bdev module lists the store there), so no lvol can exist before it. A
# process that dies between the first super block and the last write leaves a blobstore that
# loads and is no lvol store. Stock v26.09 answers its load -ENODEV when the super
# block names no super blob (spdk_bs_get_super() answers -ENOENT) and -EINVAL when the super blob
# has no uuid, so a user that creates a store only where the load says "no valid store" never
# creates it again. The fork answers -EILSEQ, the answer for "no valid store", for these two
# states, and keeps every other answer of the load.
#
# The CN alone (auto-examine off). Image C, a sparse 64 MiB file, is the aio bdev c0. The cut: a
# delay bdev dc0 over c0 completes each write F19_DELAY_US (2 s) after it submitted it to c0 at
# once; reads and Write Zeroes are not delayed. bdev_lvol_create_lvstore dc0 (1 MiB clusters, clear
# method none) runs in the background, the image is read every 0.1 s (bsinspect.py super, and
# bsinspect.py page --page 0) until it shows the state of the case, and the CN is killed with -9.
# The state is read again from the image at rest. Cases:
#   no_super_blob  the super block reads super_blob=0xffffffffffffffff (for two delays).
#   no_uuid        the super block names a super blob, and md page 0 shows no xattr.uuid (for one
#                  delay).
# Each case then starts a new CN over the plain aio bdev c0 and PASSes when
# bdev_lvol_load_lvstore c0 answers JSON-RPC code -84 (-EILSEQ), twice; the CN is alive, no store
# is listed, c0 is not claimed and the super block still reads clean=0 (the failed load abandoned
# the blobstore); bdev_lvol_create_lvstore c0 succeeds and a thin lvol is made in the new store;
# after an unload, bdev_lvol_load_lvstore c0 answers the new store's uuid with one lvol found and
# opened. A case whose cut did not reach its state is INCONCLUSIVE. Without fork change 69 the
# loads answer -19 (no_super_blob) and -22 (no_uuid).
# Stock v26.09 has no load RPC: every case FAILs without running.
#
# Knobs: F19_DELAY_US (the write delay, us), F19_CUT_TMO (s to wait for the state of a case).

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

export LC_ALL=C

dnv_init create_cut_short

F19_DELAY_US=${F19_DELAY_US:-2000000}
F19_CUT_TMO=${F19_CUT_TMO:-30}
F19_IMG=$DNV_DIR/c0.img
F19_BDEV=c0
F19_DELAY=dc0
F19_LVS=lvs19
F19_LVOL=lv19
F19_NO_SUPER_BLOB=0xffffffffffffffff
F19_OUT=$DNV_DIR/f19_rpc.out
F19_BG_OUT=$DNV_DIR/f19_bg.out
F19_BG_RES=$DNV_DIR/f19_bg.res
F19_SUPER=$DNV_DIR/f19_super.out
F19_PAGE=$DNV_DIR/f19_page.out

# ---------------------------------------------------------------------------
# local helpers (prefix f19_)

# f19_rpc <method> ...: a CN RPC that may fail (rpc.py timeout 60 s); output in $F19_OUT, echoed;
# returns its status
f19_rpc() {
	local rc=0
	if cn_rpc_t 60 "$@" > "$F19_OUT" 2>&1; then
		rc=0
	else
		rc=$?
	fi
	echo "f19: rpc $* -> rc=$rc"
	sed 's/^/f19:   | /' "$F19_OUT"
	return $rc
}

# f19_code: the JSON-RPC error code of the last failed f19_rpc (rpc.py prints the error response),
# or "none"
f19_code() {
	local c
	c=$(grep -oE '"code": -?[0-9]+' "$F19_OUT" | head -n 1 | awk '{ print $2 }') || true
	echo "${c:-none}"
}

# f19_json <jq filter>: apply jq to the last f19_rpc output; prints ERR if it is not JSON
f19_json() { jq -r "$1" "$F19_OUT" 2> /dev/null || echo ERR; }

# f19_claimed: c0's claimed field (true/false), or ERR
f19_claimed() {
	local out
	out=$(cn_rpc bdev_get_bdevs -b "$F19_BDEV" 2> /dev/null) || {
		echo ERR
		return 0
	}
	jq -r '.[0].claimed' <<< "$out" 2> /dev/null || echo ERR
}

# f19_bg_rpc <cmd...>: run in the background; writes its exit status to $F19_BG_RES
f19_bg_rpc() {
	local rc
	if "$@" > "$F19_BG_OUT" 2>&1; then
		rc=0
	else
		rc=$?
	fi
	echo "$rc" > "$F19_BG_RES"
}

# f19_state: read the image's super block and md page 0. Sets F19_SB (super_blob; empty when the
# super block does not read: no signature yet, or a bad CRC), F19_CLEAN, and F19_XUUID (yes when
# md page 0 carries the xattr uuid, no when it does not, empty when it does not read).
f19_state() {
	F19_SB='' F19_CLEAN='' F19_XUUID=''
	if bsinspect super --img "$F19_IMG" > "$F19_SUPER" 2>&1; then
		F19_SB=$(sed -n 's/^super_blob=//p' "$F19_SUPER")
		F19_CLEAN=$(sed -n 's/^clean=//p' "$F19_SUPER")
	fi
	if [[ -n $F19_SB ]] && bsinspect page --img "$F19_IMG" --page 0 > "$F19_PAGE" 2>&1; then
		if grep -q '^xattr\.uuid=' "$F19_PAGE"; then
			F19_XUUID=yes
		else
			F19_XUUID=no
		fi
	fi
	return 0
}

# f19_reached CASE: true when the state f19_state read is the one of CASE
f19_reached() {
	case $1 in
		no_super_blob) [[ $F19_SB == "$F19_NO_SUPER_BLOB" ]] ;;
		no_uuid) [[ -n $F19_SB && $F19_SB != "$F19_NO_SUPER_BLOB" && $F19_XUUID == no ]] ;;
		*) return 1 ;;
	esac
}

# f19_cut CASE: cut a create short in the state of CASE (see the top of this file). Returns 0 when
# the image at rest holds that state; sets F19_CUT to what was seen.
f19_cut() {
	local name=$1 i seen=no bg_pid bg_rc=none
	dnv_start_cn
	dnv_cn_aio "$F19_BDEV" 64M "$F19_IMG"
	cn_rpc bdev_delay_create -b "$F19_BDEV" -d "$F19_DELAY" -r 0 -t 0 -w "$F19_DELAY_US" -n "$F19_DELAY_US"
	rm -f "$F19_BG_RES" "$F19_BG_OUT"
	f19_bg_rpc cn_rpc_t 120 bdev_lvol_create_lvstore "$F19_DELAY" "$F19_LVS" -c 1048576 --clear-method none &
	bg_pid=$!
	for ((i = 0; i < F19_CUT_TMO * 10; i++)); do
		f19_state
		if f19_reached "$name"; then
			seen=yes
			break
		fi
		if [[ -s $F19_BG_RES ]]; then
			break
		fi
		sleep 0.1
	done
	dnv_kill_cn
	wait "$bg_pid" || true
	if [[ -s $F19_BG_RES ]]; then
		bg_rc=$(< "$F19_BG_RES")
	fi
	echo "f19: [$name] the create in the background: rc=$bg_rc (killed: non-zero)"
	sed 's/^/f19:   create | /' "$F19_BG_OUT" 2> /dev/null || true
	f19_state
	echo "f19: [$name] at rest: super_blob=${F19_SB:-unreadable} clean=${F19_CLEAN:-?} md0_xattr_uuid=${F19_XUUID:-?}"
	sed 's/^/f19:   super | /' "$F19_SUPER"
	if [[ -n $F19_SB ]]; then
		sed 's/^/f19:   page 0 | /' "$F19_PAGE"
	fi
	F19_CUT="seen_while_running=$seen create_rc=$bg_rc super_blob=${F19_SB:-unreadable} clean=${F19_CLEAN:-?} md0_xattr_uuid=${F19_XUUID:-?}"
	[[ $seen == yes ]] && f19_reached "$name"
}

# f19_case CASE: cut a create short in the state of CASE, then load and create again
f19_case() {
	local name=$1 st=PASS rc1=0 rc2=0 c1 c2 alive=no nlvs='?' claimed='?' clean='?' crc=0 lrc=0
	local rc3=0 rc4=0 uuid uuid2 found opened detail

	if ! f19_cut "$name"; then
		dnv_result "$name" INCONCLUSIVE "the cut did not reach the state: $F19_CUT"
		return 0
	fi

	dnv_start_cn
	dnv_cn_aio "$F19_BDEV" - "$F19_IMG"
	f19_rpc bdev_lvol_load_lvstore "$F19_BDEV" || rc1=$?
	c1=$(f19_code)
	f19_rpc bdev_lvol_load_lvstore "$F19_BDEV" || rc2=$?
	c2=$(f19_code)
	if dnv_cn_alive; then
		alive=yes
		nlvs=$(dnv_lvs_count 2> /dev/null || echo ERR)
		claimed=$(f19_claimed)
	fi
	f19_state
	clean=${F19_CLEAN:-?}
	grep -n 'never completed\|Lvol store\|lvol store\|lvolstore\|ERROR\|assert' "$DNV_CN_LOG" |
		tail -n 10 | sed 's/^/f19:   log | /' || true

	# a store made over it, which loads again
	uuid=$(cn_rpc bdev_lvol_create_lvstore "$F19_BDEV" "$F19_LVS" -c 1048576 --clear-method none) || crc=$?
	uuid=${uuid//\"/}
	cn_rpc bdev_lvol_create -l "$F19_LVS" -t "$F19_LVOL" 8 > /dev/null || lrc=$?
	f19_rpc bdev_lvol_unload_lvstore -l "$F19_LVS" || rc3=$?
	f19_rpc bdev_lvol_load_lvstore "$F19_BDEV" || rc4=$?
	uuid2=$(f19_json '.uuid')
	found=$(f19_json '.lvols_found')
	opened=$(f19_json '.lvols_opened')
	dnv_kill_cn

	detail="cut: $F19_CUT; loads: rc=$rc1 code=$c1, rc=$rc2 code=$c2 (want -84 twice) alive=$alive lvstores=$nlvs claimed=$claimed clean=$clean"
	detail+="; create_rc=$crc uuid=${uuid:-none} lvol_rc=$lrc unload_rc=$rc3 load_rc=$rc4 uuid_loaded=$uuid2 found=$found opened=$opened"
	if ((rc1 == 0 || rc2 == 0)) || [[ $c1 != -84 || $c2 != -84 || $alive != yes || $nlvs != 0 ]] ||
		[[ $claimed != false || $clean != 0 ]]; then
		st=FAIL
	fi
	if ((crc != 0 || lrc != 0 || rc3 != 0 || rc4 != 0)) || [[ -z $uuid || $uuid2 != "$uuid" ]] ||
		[[ $found != 1 || $opened != 1 ]]; then
		st=FAIL
	fi
	dnv_result "$name" "$st" "$detail"
	return 0
}

f19_no_super_blob() { f19_case no_super_blob; }
f19_no_uuid() { f19_case no_uuid; }

f19_stock() {
	local c
	for c in no_super_blob no_uuid; do
		dnv_result "$c" FAIL "bdev_lvol_load_lvstore not available in $1 (stock build)"
	done
}

# ---------------------------------------------------------------------------

# The CLI first (no process needed), then the methods of a CN.
if "$rpc_py" bdev_lvol_load_lvstore --help &> /dev/null; then
	dnv_start_cn
	if dnv_have_method bdev_lvol_load_lvstore && dnv_have_method bdev_lvol_unload_lvstore; then
		dnv_kill_cn
		run_test "dnv_f19_no_super_blob" f19_no_super_blob
		run_test "dnv_f19_no_uuid" f19_no_uuid
	else
		dnv_kill_cn
		f19_stock "the running CN"
	fi
else
	f19_stock "rpc.py"
fi
dnv_finish
