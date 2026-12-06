#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F4: teardown of an lvol store with a dirty blob on a failing base (D6; patches 11 and 12).
#
# A store sits on an error bdev that fails every IO. One of its blobs is left DIRTY by a failed
# metadata update. Deleting the error bdev (a hot-remove of the store's base) must tear the store
# down in-process: bdev_error_delete answers success within 60 s, no store or lvol is left, the
# CN is still alive, and the bdev under the error bdev can be deleted.
#
# Stock v26.09: the lvol's close persists the dirty blob, the persist fails, lvol_close_blob_cb
# keeps ref_count (and a dangling lvol->blob), so the unload never starts, the base never
# finishes unregistering, and bdev_error_delete never answers. The test then kill -9s the CN.
#
# Cases:
#   resize_dirty   steady state (bs->clean == 0): malloc M0 -> EE_M0 -> lvs4 (1 MiB clusters),
#                  thick lvol T 32 MiB; fail all IO; resize T to 64 MiB fails in the extent-page
#                  phase of the persist, which leaves T dirty.
#   takeover_dirty right after a load (bs->clean == 1 in memory): aio A0 -> EE_A0 -> lvs4b, thin
#                  lvol old, one host write; graceful stop (clean unload); restart, examine EE_A0;
#                  fail all IO; rename old -> new fails at mark-dirty, which leaves old dirty.
#
# A case is INCONCLUSIVE (not FAIL) when its setup does not reach the state it tests: the resize or
# rename succeeds or gets no answer; or (takeover_dirty) the setup host IO fails, the disk is not
# clean=1 after the graceful stop, the load ran recovery, or EE_A0 saw a write since the load.
#
# Environment: F4_DELETE_TMO (default 60) is the rpc.py timeout of bdev_error_delete.
# F4_UAF_PROBE=1 adds, after a stuck teardown only, a bdev_lvol_get_lvols call that reads the
# freed blob of the zombie lvol (it segfaulted the stock CN; off by default).

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

dnv_init failing_base_teardown

F4_DELETE_TMO=${F4_DELETE_TMO:-60}
F4_OUT=$DNV_DIR/f4_rpc.out

# ---------------------------------------------------------------------------
# local helpers (prefix f4_)

# f4_clean_flag IMG: print the super block's clean field (u32 at byte 16), read with O_DIRECT
f4_clean_flag() {
	dd if="$1" bs=4096 count=1 iflag=direct status=none | od -An -tu4 -j16 -N4 | tr -d ' '
}

# f4_super_sig IMG: print the super block signature (8 bytes at offset 0)
f4_super_sig() {
	dd if="$1" bs=4096 count=1 iflag=direct status=none | head -c 8 | tr -cd '[:print:]'
}

# f4_show_super IMG: echo the clean flag and signature, and bsinspect's view if the tool exists
f4_show_super() {
	local img=$1 clean sig
	clean=$(f4_clean_flag "$img") || clean=ERR
	sig=$(f4_super_sig "$img") || sig=ERR
	echo "f4: super block of $img: signature='$sig' clean=$clean"
	if [[ -f $testdir/bsinspect.py ]]; then
		bsinspect super --img "$img" || echo "f4: bsinspect super failed (informational)"
	fi
	F4_CLEAN=$clean
}

# f4_rpc_try <method> ...: a CN RPC that may fail; output in $F4_OUT and echoed; returns its status
f4_rpc_try() {
	local rc=0
	if cn_rpc "$@" > "$F4_OUT" 2>&1; then
		rc=0
	else
		rc=$?
	fi
	echo "f4: rpc $* -> rc=$rc"
	sed 's/^/f4:   | /' "$F4_OUT"
	return $rc
}

# true if the last f4_rpc_try / f4_delete_base got no answer (rpc.py timeout), not an error reply
f4_no_answer() { grep -q 'Timeout while waiting for response' "$F4_OUT"; }

# f4_write_ops BDEV: print BDEV's num_write_ops (successful writes since it was registered), or ERR
f4_write_ops() {
	local n
	n=$(cn_rpc bdev_get_iostat --names "$1" | jq -r '.bdevs[0].num_write_ops') || n=ERR
	echo "${n:-ERR}"
}

# f4_iostat BDEV: one line of IO counters for BDEV (evidence only)
f4_iostat() {
	local out
	out=$(cn_rpc bdev_get_iostat --names "$1" |
		jq -c '.bdevs[0] | {name, num_read_ops, num_write_ops, num_unmap_ops, num_flush_ops: (.num_flush_ops // null), io_error: (.io_error // null)}') ||
		out="(bdev_get_iostat failed)"
	echo "f4: iostat $out"
}

# f4_log_evidence TAG: grep the current CN log for the lines that tell the teardown story
f4_log_evidence() {
	local tag=$1 n
	echo "f4: [$tag] CN log $DNV_CN_LOG, lines of interest:"
	grep -nE 'being removed|Could not close blob|rename|renam|receive error|Lvol store removed|still has open blobs|Performing recovery|unload|Unload|Failed|failed|ERROR|assert' \
		"$DNV_CN_LOG" | tail -n 40 | sed 's/^/f4:   | /' || true
	n=$(grep -c 'Could not close blob on lvol' "$DNV_CN_LOG") || n=0
	echo "f4: [$tag] 'Could not close blob on lvol' count=$n"
	F4_CLOSE_ERRS=$n
}

# f4_delete_base EE_NAME: bdev_error_delete with a ${F4_DELETE_TMO} s rpc.py timeout.
# Sets F4_DEL_RC (0 = answered success), F4_DEL_SECS and F4_DEL_MSG.
f4_delete_base() {
	local t0 t1
	t0=$(date +%s)
	if cn_rpc_t "$F4_DELETE_TMO" bdev_error_delete "$1" > "$F4_OUT" 2>&1; then
		F4_DEL_RC=0
	else
		F4_DEL_RC=$?
	fi
	t1=$(date +%s)
	F4_DEL_SECS=$((t1 - t0))
	F4_DEL_MSG=$(tr '\n' ' ' < "$F4_OUT" | cut -c1-200)
	echo "f4: bdev_error_delete $1 -> rc=$F4_DEL_RC after ${F4_DEL_SECS}s: $F4_DEL_MSG"
}

# f4_after_delete CASE BASE_DELETE_CMD...: the checks after bdev_error_delete, then kill -9 the CN.
# Appends to the caller's $ok/$detail.
f4_after_delete() {
	local case=$1 nlvs nlvols claimed base=${3:-}
	shift
	if ((F4_DEL_RC == 0)); then
		detail+="delete-answered-in-${F4_DEL_SECS}s "
		if ! dnv_cn_alive; then
			ok=0 detail+="CN-died "
		else
			nlvs=$(cn_rpc bdev_lvol_get_lvstores | jq length) || nlvs=ERR
			nlvols=$(cn_rpc bdev_lvol_get_lvols | jq length) || nlvols=ERR
			echo "f4: [$case] after delete: lvstores=$nlvs lvols=$nlvols"
			cn_rpc bdev_lvol_get_lvstores || true
			if [[ $nlvs != 0 ]]; then
				ok=0 detail+="lvstores-left=$nlvs "
			fi
			if [[ $nlvols != 0 ]]; then
				ok=0 detail+="lvols-left=$nlvols "
			fi
			if f4_rpc_try "$@"; then
				detail+="$1-ok "
			else
				ok=0 detail+="$1-failed "
			fi
			if ! dnv_cn_alive; then
				ok=0 detail+="CN-died-after-checks "
			fi
		fi
		f4_log_evidence "$case/after-delete"
	else
		ok=0
		if ((F4_DEL_RC == 124)); then
			detail+="bdev_error_delete-hung(outer-timeout) "
		elif grep -q 'Timeout while waiting for response' "$F4_OUT"; then
			detail+="bdev_error_delete-no-answer-in-${F4_DELETE_TMO}s "
		else
			detail+="bdev_error_delete-failed(rc=$F4_DEL_RC:${F4_DEL_MSG:0:60}) "
		fi
		# evidence of the stuck state (stock): the process is alive, the store is still listed
		# (bdev_lvol_get_lvstores has no removal filter), and the bdev under the error bdev is
		# still claimed (the error bdev never finishes unregistering).
		if dnv_cn_alive; then
			echo "f4: [$case] CN alive after the delete timed out"
			nlvs=$(cn_rpc_t 10 bdev_lvol_get_lvstores | jq length) || nlvs=ERR
			echo "f4: [$case] stuck state: lvstores listed=$nlvs"
			cn_rpc_t 10 bdev_lvol_get_lvstores || true
			cn_rpc_t 10 bdev_get_bdevs | jq -c '[.[] | {name, claimed, aliases}]' || true
			claimed=$(cn_rpc_t 10 bdev_get_bdevs -b "$base" | jq -r '.[0].claimed') || claimed=ERR
			echo "f4: [$case] stuck state: $base claimed=$claimed"
			detail+="CN-alive,lvstores-listed=$nlvs,$base-claimed=$claimed "
		else
			echo "f4: [$case] CN died during the delete"
			detail+="CN-died "
		fi
		f4_log_evidence "$case/stuck"
		if ((F4_CLOSE_ERRS > 0)); then
			detail+="log:'Could not close blob on lvol' "
		fi
		# Opt-in (F4_UAF_PROBE=1), informational, last: bdev_lvol_get_lvols without arguments
		# dumps every lvol whose ref_count != 0 and reads its lvol->blob. After the failed close
		# lib/lvol still counts the lvol open, and lvol->blob points at the blob the blobstore
		# already freed (D6, R2 2.4). On stock v26.09 (debug build) this crashed the CN with
		# SIGSEGV in both cases, 2 runs out of 2, which leaves a core dump in the VM; hence opt-in.
		if [[ ${F4_UAF_PROBE:-0} == 1 ]] && dnv_cn_alive; then
			echo "f4: [$case] probe: bdev_lvol_get_lvols (no args) on the stuck store"
			nlvols=$(cn_rpc_t 10 bdev_lvol_get_lvols | jq -c '[.[] | {alias, num_allocated_clusters}]') ||
				nlvols=ERR
			echo "f4: [$case] probe: zombie lvols listed: $nlvols; CN alive after probe: $(dnv_cn_alive && echo yes || echo no)"
		fi
	fi
	dnv_kill_cn
}

# f4_bdev_probe NAME: say whether a bdev name or alias resolves (evidence only)
f4_bdev_probe() {
	if cn_rpc bdev_get_bdevs -b "$1" > "$F4_OUT" 2>&1; then
		echo "f4: bdev '$1' found: $(jq -c '.[] | {name, aliases, num_blocks}' "$F4_OUT")"
	else
		echo "f4: bdev '$1' not found"
	fi
}

# ---------------------------------------------------------------------------
# case resize_dirty: steady state (bs->clean == 0), dirty blob from a failed resize

resize_dirty() {
	local ok=1 detail=""

	dnv_start_cn
	if dnv_have_method bdev_lvol_unload_lvstore; then
		echo "f4: build has bdev_lvol_unload_lvstore (patch 14); not used here, the base is hot-removed"
	fi
	cn_rpc bdev_malloc_create -b M0 256 4096
	cn_rpc bdev_error_create M0
	cn_rpc bdev_lvol_create_lvstore EE_M0 lvs4 -c 1048576
	cn_rpc bdev_lvol_create -l lvs4 T 32
	cn_rpc bdev_lvol_get_lvstores -l lvs4
	cn_rpc bdev_lvol_get_lvols -l lvs4
	f4_iostat EE_M0

	cn_rpc bdev_error_inject_error EE_M0 all failure -n 1000000

	# precondition: the resize must fail (extent-page phase of the persist), leaving T dirty.
	# A resize that got no answer is not that failure: the case cannot be judged then.
	if f4_rpc_try bdev_lvol_resize lvs4/T 64 || f4_no_answer; then
		f4_log_evidence resize_dirty/resize
		dnv_kill_cn
		dnv_result resize_dirty INCONCLUSIVE "precondition-failed: bdev_lvol_resize did not fail with an error reply on a base failing all IO"
		return 0
	fi
	detail+="resize-failed(precondition-ok) "
	f4_iostat EE_M0
	f4_log_evidence resize_dirty/resize
	cn_rpc bdev_lvol_get_lvols -l lvs4 | jq -c '.[] | {alias, num_allocated_clusters}' || true
	f4_bdev_probe lvs4/T

	f4_delete_base EE_M0
	f4_after_delete resize_dirty bdev_malloc_delete M0

	if ((ok)); then
		dnv_result resize_dirty PASS "$detail"
	else
		dnv_result resize_dirty FAIL "$detail"
	fi
}

# ---------------------------------------------------------------------------
# case takeover_dirty: right after a clean load (bs->clean == 1), dirty blob from a failed rename

takeover_dirty() {
	local ok=1 detail="" img=$DNV_DIR/A0.img pat recovered writes

	# 1. a store with one written thin lvol, unloaded cleanly by a graceful stop
	dnv_start_cn
	dnv_cn_aio A0 1G "$img"
	cn_rpc bdev_error_create A0
	cn_rpc bdev_lvol_create_lvstore EE_A0 lvs4b -c 1048576
	cn_rpc bdev_lvol_create -l lvs4b -t old 64
	dnv_export lvs4b/old
	dnv_host_connect
	pat=$(dnv_mkpat old)
	if dnv_write "$pat" 0; then
		echo "f4: host write to lvs4b/old: dd ok"
	else
		echo "f4: host write to lvs4b/old: dd failed rc=$?"
		detail+="setup-write-failed "
	fi
	if ! dnv_check "$pat" 0; then
		detail+="setup-readback-mismatch "
	fi
	cn_rpc bdev_lvol_get_lvols -l lvs4b | jq -c '.[] | {alias, num_allocated_clusters}' || true
	if [[ -n $detail ]]; then
		# the base is healthy here: a failed host write is a harness problem, not the defect
		dnv_unexport
		dnv_kill_cn
		dnv_result takeover_dirty INCONCLUSIVE "precondition-failed: setup IO on a healthy base: $detail"
		return 0
	fi
	dnv_unexport
	dnv_stop_cn
	f4_show_super "$img"
	if [[ $F4_CLEAN != 1 ]]; then
		dnv_result takeover_dirty INCONCLUSIVE "precondition-failed: clean=$F4_CLEAN on disk after graceful stop (expected 1) $detail"
		return 0
	fi
	detail+="disk-clean=1-after-stop "

	# 2. takeover: restart, stack the error bdev, load the store by examine
	dnv_start_cn
	dnv_cn_aio A0 - "$img"
	cn_rpc bdev_error_create A0
	dnv_examine EE_A0
	if ! dnv_lvs_exists lvs4b; then
		f4_log_evidence takeover_dirty/load
		dnv_kill_cn
		dnv_result takeover_dirty INCONCLUSIVE "precondition-failed: lvs4b not loaded by examine $detail"
		return 0
	fi
	recovered=no
	if dnv_cn_log_has "Performing recovery on blobstore"; then
		recovered=yes
	fi
	echo "f4: lvs4b loaded; recovery ran: $recovered (expected no: clean load, bs->clean == 1 in memory)"
	cn_rpc bdev_lvol_get_lvols -l lvs4b | jq -c '.[] | {alias, num_allocated_clusters}' || true
	# Nothing but reads since the load. bs->clean only drops to 0 after a successful super block
	# write (bs_mark_dirty_write_cpl), so 0 writes on EE_A0 (registered just before the load)
	# proves bs->clean is still 1 when the failures start: the case this one exists for.
	f4_iostat EE_A0
	writes=$(f4_write_ops EE_A0)
	if [[ $recovered != no || $writes != 0 ]]; then
		f4_log_evidence takeover_dirty/load
		dnv_kill_cn
		dnv_result takeover_dirty INCONCLUSIVE "precondition-failed: not a clean load (recovery=$recovered, writes-since-load=$writes), bs->clean may be 0 $detail"
		return 0
	fi
	detail+="loaded(recovery=no,writes=0) "

	# 3. fail all IO; the rename must fail at the mark-dirty step (super block read), leaving old dirty
	cn_rpc bdev_error_inject_error EE_A0 all failure -n 1000000
	if f4_rpc_try bdev_lvol_rename lvs4b/old new || f4_no_answer; then
		f4_log_evidence takeover_dirty/rename
		dnv_kill_cn
		dnv_result takeover_dirty INCONCLUSIVE "precondition-failed: bdev_lvol_rename did not fail with an error reply on a base failing all IO $detail"
		return 0
	fi
	detail+="rename-failed(precondition-ok) "
	f4_iostat EE_A0
	f4_log_evidence takeover_dirty/rename
	# The lvol keeps its name; stock vbdev_lvol_rename changes the bdev alias before the metadata
	# update and does not restore it on failure, so the alias may now read lvs4b/new.
	cn_rpc bdev_lvol_get_lvols -l lvs4b | jq -c '.[] | {alias, name}' || true
	f4_bdev_probe lvs4b/old
	f4_bdev_probe lvs4b/new

	# 4. the teardown
	f4_delete_base EE_A0
	f4_after_delete takeover_dirty bdev_aio_delete A0

	# informational: the on-disk clean flag after the case (the CN is gone now)
	f4_show_super "$img"
	echo "f4: takeover_dirty: on-disk clean flag after teardown/kill = $F4_CLEAN (informational)"

	if ((ok)); then
		dnv_result takeover_dirty PASS "$detail"
	else
		dnv_result takeover_dirty FAIL "$detail"
	fi
}

run_test "dnv_f4_resize_dirty" resize_dirty
run_test "dnv_f4_takeover_dirty" takeover_dirty
dnv_finish
