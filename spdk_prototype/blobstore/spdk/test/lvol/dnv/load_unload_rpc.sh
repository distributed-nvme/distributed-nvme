#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F10: the load and unload RPCs (fork changes 19 to 21 and 26 to 29).
#
# bdev_lvol_unload_lvstore {uuid|lvs_name, abandon} unloads a store and answers true once its base
# bdev is released; bdev_lvol_load_lvstore {bdev_name, force_recover} loads it again and answers
# once the load and the lvol opens are over, with {uuid, name, base_bdev, lvols_found,
# lvols_opened}. Both answer errors with the negative errno as the JSON-RPC code.
#
# DN1 exports a 4 GiB aio base; the CN (auto-examine off) attaches it as DN1n1, creates store lvs10
# (4 MiB clusters, clear method none) with a 1 GiB thin lvol a, and writes a 4 KiB pattern at
# offset 0 of a from the host. Cases, in order (PASS = patched behavior):
#   unload          bdev_lvol_unload_lvstore -l lvs10 answers true; then DN1n1 is not claimed, no
#                   store is listed, lvs10/a is gone, and a second unload gets code -19 (-ENODEV).
#   load            bdev_lvol_load_lvstore DN1n1 answers {uuid (the store's), name lvs10,
#                   base_bdev DN1n1, lvols_found 1, lvols_opened 1}; the pattern reads back.
#   refusals        with lvs10 loaded, loading DN1n1 again gets -17 (-EEXIST); a missing bdev gets
#                   -19 (-ENODEV); the store is still listed afterwards.
#   abandon         fio randwrite on lvol a (offsets 64 MiB-320 MiB, away from the pattern); after
#                   2 s bdev_lvol_unload_lvstore -l lvs10 --abandon answers true; DN1n1's
#                   num_write_ops/num_unmap_ops/num_copy_ops right after the answer equal those
#                   2 s later (Write Zeroes is not counted, so it is not checked); DN1n1 is not
#                   claimed; the next load runs recovery ("Performing recovery on blobstore") and
#                   the pattern reads back. (Once the unload has answered, nothing has DN1n1 open,
#                   so the two readings say only that the answer came after the release: the next
#                   case checks that the abandon unload itself writes nothing.)
#   abandon_quiesced
#                   no host IO (unexported): DN1n1's counts before and after
#                   bdev_lvol_unload_lvstore -l lvs10 --abandon are equal (a normal unload writes
#                   the used masks and the super block), it answers true, DN1n1 is not claimed,
#                   the super block says clean=0 after the unload as it did before (bsinspect,
#                   when present; a super block that does not say clean=0 before the unload makes
#                   the clean check INCONCLUSIVE, an unreadable one after it FAILs), and the next
#                   load runs recovery. F10_QUIESCED_ABANDON=0 sends --no-abandon instead, to see
#                   this case fail.
#   force_recover   a clean unload, then bdev_lvol_load_lvstore DN1n1 --force-recover: the log
#                   shows a new "Performing recovery on blobstore", and the pattern reads back.
#   failing_base    the store is moved onto EE_DN1n1 (clean unload, bdev_error_create DN1n1, load
#                   from EE_DN1n1); every IO of EE_DN1n1 fails; bdev_lvol_unload_lvstore -l lvs10
#                   answers within F10_UNLOAD_TMO with -5 (-EIO: unloaded and released, but not
#                   marked clean; lvol a is clean, so nothing is written before the blobstore
#                   unload reads the super block, and that read fails), and EE_DN1n1 is then not
#                   claimed and no store is listed. The super block's clean flag is recorded
#                   (not checked: the clean load from EE_DN1n1 does not mark it dirty by itself).
#   auto_examine    a separate CN started with auto-examine on and no bdevs at all (DN1 is never
#                   attached to it, so nothing loads lvs10): bdev_lvol_load_lvstore any_name gets
#                   -1 (-EPERM) with a message about auto examine (that check comes first).
# A case whose setup does not reach the state it tests is INCONCLUSIVE.
#
# Stock v26.09 has neither RPC: every case FAILs without running.
#
# Knobs: F10_UNLOAD_TMO (s, rpc.py timeout of the unload on the failing base, default 60);
# F10_QUIESCED_ABANDON (1, the default: abandon_quiesced unloads with --abandon; 0: with
# --no-abandon, which must make that case FAIL).

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

export LC_ALL=C

dnv_init load_unload_rpc

F10_LVS=lvs10
F10_LVOL=a
F10_BASE=DN1n1
F10_EE=EE_DN1n1
F10_UNLOAD_TMO=${F10_UNLOAD_TMO:-60}
F10_QUIESCED_ABANDON=${F10_QUIESCED_ABANDON:-1}
F10_OUT=$DNV_DIR/f10_rpc.out
F10_UUID=
F10_PAT=

# ---------------------------------------------------------------------------
# local helpers (prefix f10_)

# f10_rpc <method> ...: a CN RPC that may fail (rpc.py timeout 60 s); output in $F10_OUT, echoed;
# returns its status
f10_rpc() {
	local rc=0
	if cn_rpc_t 60 "$@" > "$F10_OUT" 2>&1; then
		rc=0
	else
		rc=$?
	fi
	echo "f10: rpc $* -> rc=$rc"
	sed 's/^/f10:   | /' "$F10_OUT"
	return $rc
}

# f10_code: the JSON-RPC error code of the last failed f10_rpc (rpc.py prints the error response),
# or "none"
f10_code() {
	local c
	c=$(grep -oE '"code": -?[0-9]+' "$F10_OUT" | head -n 1 | awk '{ print $2 }') || true
	echo "${c:-none}"
}

# true if the last f10_rpc got no answer (rpc.py timeout), not an error reply
f10_no_answer() { grep -q 'Timeout while waiting for response' "$F10_OUT"; }

# f10_json <jq filter>: apply jq to the last f10_rpc output; prints ERR if it is not JSON
f10_json() { jq -r "$1" "$F10_OUT" 2> /dev/null || echo ERR; }

# f10_claimed BDEV: the bdev's claimed field (true/false), or ERR
f10_claimed() {
	local out
	out=$(cn_rpc bdev_get_bdevs -b "$1" 2> /dev/null) || {
		echo ERR
		return 0
	}
	jq -r '.[0].claimed' <<< "$out" 2> /dev/null || echo ERR
}

# f10_nlvs: the number of stores the CN lists, or ERR
f10_nlvs() { dnv_lvs_count 2> /dev/null || echo ERR; }

# f10_iostat BDEV: "num_write_ops num_unmap_ops num_copy_ops" of BDEV, or ERR
f10_iostat() {
	local out
	out=$(cn_rpc bdev_get_iostat --names "$1" 2> /dev/null) || {
		echo ERR
		return 0
	}
	jq -r '.bdevs[0] | "\(.num_write_ops // 0) \(.num_unmap_ops // 0) \(.num_copy_ops // 0)"' <<< "$out" 2> /dev/null || echo ERR
}

# f10_clean: the clean flag in DN1's base image super block (bsinspect), "?" without bsinspect.py,
# or ERR
f10_clean() {
	local c
	if [[ ! -f $testdir/bsinspect.py ]]; then
		echo "?"
		return 0
	fi
	c=$(bsinspect super --img "$(dnv_dn_img 1)" 2> /dev/null | awk -F= '$1 == "clean" { print $2 }') || c=
	echo "${c:-ERR}"
}

# f10_nrec: how many times the current CN log says "Performing recovery on blobstore"
f10_nrec() {
	local n
	n=$(grep -c 'Performing recovery on blobstore' "$DNV_CN_LOG") || n=0
	echo "$n"
}

# f10_pattern_ok: export lvs10/a, check the pattern at offset 0, unexport; true if it reads back
f10_pattern_ok() {
	local ok=1
	dnv_export "$F10_LVS/$F10_LVOL"
	if dnv_host_connect && dnv_check "$F10_PAT" 0; then
		ok=0
	fi
	dnv_unexport
	return $ok
}

# f10_loaded: true if lvs10 is listed and lvs10/a exists
f10_loaded() {
	dnv_lvs_exists "$F10_LVS" && cn_rpc bdev_get_bdevs -b "$F10_LVS/$F10_LVOL" &> /dev/null
}

# f10_log_evidence TAG: CN log lines that tell the load / unload story
f10_log_evidence() {
	echo "f10: [$1] CN log $DNV_CN_LOG, lines of interest:"
	grep -nE 'Performing recovery|abandon|unload|Unload|being removed|lvstore|lvol store|refused|ERROR|assert' \
		"$DNV_CN_LOG" | tail -n 30 | sed 's/^/f10:   | /' || true
}

# ---------------------------------------------------------------------------
# setup: DN1, CN, store lvs10 with thin lvol a, a pattern at offset 0

f10_setup() {
	dnv_start_dn 1 aio:4G
	dnv_start_cn
	dnv_cn_attach 1
	F10_UUID=$(cn_rpc bdev_lvol_create_lvstore "$F10_BASE" "$F10_LVS" --clear-method none)
	F10_UUID=${F10_UUID//\"/}
	cn_rpc bdev_lvol_create -l "$F10_LVS" -t "$F10_LVOL" 1024
	F10_PAT=$(dnv_mkpat a0)
	dnv_export "$F10_LVS/$F10_LVOL"
	dnv_host_connect
	dnv_write "$F10_PAT" 0
	dnv_unexport
	echo "f10: store $F10_LVS ($F10_UUID) on $F10_BASE, thin lvol $F10_LVOL, pattern at offset 0"
}

# ---------------------------------------------------------------------------
# case unload

f10_unload() {
	local st=PASS detail rc=0 out claimed nlvs lvb=gone rc2=0 code2

	if ! f10_loaded; then
		dnv_result unload INCONCLUSIVE "store $F10_LVS not loaded after setup"
		return 0
	fi
	f10_rpc bdev_lvol_unload_lvstore -l "$F10_LVS" || rc=$?
	out=$(f10_json '.')
	claimed=$(f10_claimed "$F10_BASE")
	nlvs=$(f10_nlvs)
	if cn_rpc bdev_get_bdevs -b "$F10_LVS/$F10_LVOL" &> /dev/null; then
		lvb=present
	fi
	f10_rpc bdev_lvol_unload_lvstore -l "$F10_LVS" || rc2=$?
	code2=$(f10_code)

	detail="unload_rc=$rc answer=$out claimed=$claimed lvstores=$nlvs lvol_bdev=$lvb second_unload_rc=$rc2 code=$code2"
	if ((rc != 0)) || [[ $out != true || $claimed != false || $nlvs != 0 || $lvb != gone ]] ||
		((rc2 == 0)) || [[ $code2 != -19 ]]; then
		st=FAIL
	fi
	dnv_result unload "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case load

f10_load() {
	local st=PASS detail rc=0 uuid name base found opened pat=bad

	f10_rpc bdev_lvol_load_lvstore "$F10_BASE" || rc=$?
	uuid=$(f10_json '.uuid')
	name=$(f10_json '.name')
	base=$(f10_json '.base_bdev')
	found=$(f10_json '.lvols_found')
	opened=$(f10_json '.lvols_opened')
	if ((rc == 0)) && f10_pattern_ok; then
		pat=ok
	fi

	detail="load_rc=$rc uuid=$uuid(created:$F10_UUID) name=$name base_bdev=$base found=$found opened=$opened pattern=$pat"
	if ((rc != 0)) || [[ $uuid != "$F10_UUID" || $name != "$F10_LVS" || $base != "$F10_BASE" ]] ||
		[[ $found != 1 || $opened != 1 || $pat != ok ]]; then
		st=FAIL
	fi
	dnv_result load "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case refusals

f10_refusals() {
	local st=PASS detail rc1=0 c1 rc2=0 c2 still=no

	if ! f10_loaded; then
		dnv_result refusals INCONCLUSIVE "store $F10_LVS not loaded"
		return 0
	fi
	f10_rpc bdev_lvol_load_lvstore "$F10_BASE" || rc1=$?
	c1=$(f10_code)
	f10_rpc bdev_lvol_load_lvstore no_such_bdev || rc2=$?
	c2=$(f10_code)
	if f10_loaded; then
		still=yes
	fi

	detail="load_again: rc=$rc1 code=$c1 (want -17); missing_bdev: rc=$rc2 code=$c2 (want -19); store_still_loaded=$still"
	if ((rc1 == 0 || rc2 == 0)) || [[ $c1 != -17 || $c2 != -19 || $still != yes ]]; then
		st=FAIL
	fi
	dnv_result refusals "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case abandon

f10_abandon() {
	local st=PASS detail rc=0 out w1 w2 claimed nlvs fio_pid fio_rc=0 nrec0 nrec1 ld_rc=0 pat=bad
	local fio_out=$DNV_DIR/f10_fio.out

	if ! f10_loaded; then
		dnv_result abandon INCONCLUSIVE "store $F10_LVS not loaded"
		return 0
	fi
	dnv_export "$F10_LVS/$F10_LVOL"
	dnv_host_connect
	fio --name=f10 --filename="$DNV_DEV" --rw=randwrite --bs=4k --iodepth=16 --ioengine=libaio \
		--direct=1 --time_based --runtime=10 --offset=64M --size=256M > "$fio_out" 2>&1 &
	fio_pid=$!
	sleep 2
	f10_rpc bdev_lvol_unload_lvstore -l "$F10_LVS" --abandon || rc=$?
	out=$(f10_json '.')
	w1=$(f10_iostat "$F10_BASE")
	sleep 2
	w2=$(f10_iostat "$F10_BASE")
	wait "$fio_pid" || fio_rc=$?
	echo "f10: fio exit $fio_rc (errors expected once the namespace is gone):"
	tail -n 15 "$fio_out" | sed 's/^/f10:   fio | /'
	dnv_unexport
	claimed=$(f10_claimed "$F10_BASE")
	nlvs=$(f10_nlvs)
	f10_log_evidence abandon

	nrec0=$(f10_nrec)
	f10_rpc bdev_lvol_load_lvstore "$F10_BASE" || ld_rc=$?
	nrec1=$(f10_nrec)
	if ((ld_rc == 0)) && f10_pattern_ok; then
		pat=ok
	fi

	detail="unload_rc=$rc answer=$out iostat(write unmap copy): after=[$w1] +2s=[$w2] claimed=$claimed lvstores=$nlvs reload_rc=$ld_rc recovery_lines=$nrec0->$nrec1 pattern=$pat"
	if ((rc != 0)) || [[ $out != true || $claimed != false || $nlvs != 0 ]]; then
		st=FAIL
	elif [[ $w1 == ERR || $w1 != "$w2" ]]; then
		st=FAIL
		detail+=" (writes reached the base after the abandon unload answered)"
	elif ((ld_rc != 0 || nrec1 <= nrec0)) || [[ $pat != ok ]]; then
		st=FAIL
	fi
	dnv_result abandon "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case abandon_quiesced

f10_abandon_quiesced() {
	local st=PASS detail rc=0 out q1 q2 clean0 clean claimed nrec0 nrec1 ld_rc=0 flag=--abandon

	if ! f10_loaded; then
		dnv_result abandon_quiesced INCONCLUSIVE "store $F10_LVS not loaded"
		return 0
	fi
	if [[ $F10_QUIESCED_ABANDON == 0 ]]; then
		flag=--no-abandon
	fi
	# No host IO: the unload is the only one that could write to DN1n1. The previous case left
	# the store loaded after a recovery, so its super block should say clean=0: measured, as the
	# clean check below depends on it.
	dnv_unexport
	clean0=$(f10_clean)
	q1=$(f10_iostat "$F10_BASE")
	f10_rpc bdev_lvol_unload_lvstore -l "$F10_LVS" "$flag" || rc=$?
	out=$(f10_json '.')
	q2=$(f10_iostat "$F10_BASE")
	claimed=$(f10_claimed "$F10_BASE")
	clean=$(f10_clean)
	f10_log_evidence abandon_quiesced

	# Load it again for the next cases: as it was not marked clean, recovery runs
	nrec0=$(f10_nrec)
	f10_rpc bdev_lvol_load_lvstore "$F10_BASE" || ld_rc=$?
	nrec1=$(f10_nrec)

	detail="unload($flag)_rc=$rc answer=$out iostat(write unmap copy): before=[$q1] after=[$q2] clean(before->after)=$clean0->$clean claimed=$claimed reload_rc=$ld_rc recovery_lines=$nrec0->$nrec1"
	if ((rc != 0)) || [[ $out != true || $claimed != false ]]; then
		st=FAIL
	elif [[ $q1 == ERR || $q1 != "$q2" ]]; then
		st=FAIL
		detail+=" (the unload wrote to the base)"
	elif [[ $clean0 != 0 && $clean0 != "?" ]]; then
		st=INCONCLUSIVE
		detail+=" (the super block did not say clean=0 before the unload)"
	elif [[ $clean != 0 && $clean != "?" ]]; then
		st=FAIL
		detail+=" (the super block does not say clean=0 after the unload)"
	elif ((ld_rc != 0 || nrec1 <= nrec0)); then
		st=FAIL
	fi
	dnv_result abandon_quiesced "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case force_recover

f10_force_recover() {
	local st=PASS detail rc=0 out clean=? nrec0 nrec1 ld_rc=0 opened pat=bad

	if ! f10_loaded; then
		dnv_result force_recover INCONCLUSIVE "store $F10_LVS not loaded"
		return 0
	fi
	f10_rpc bdev_lvol_unload_lvstore -l "$F10_LVS" || rc=$?
	out=$(f10_json '.')
	if ((rc != 0)) || [[ $out != true ]]; then
		dnv_result force_recover INCONCLUSIVE "clean unload failed: rc=$rc answer=$out"
		return 0
	fi
	clean=$(f10_clean)
	nrec0=$(f10_nrec)
	f10_rpc bdev_lvol_load_lvstore "$F10_BASE" --force-recover || ld_rc=$?
	opened=$(f10_json '.lvols_opened')
	nrec1=$(f10_nrec)
	if ((ld_rc == 0)) && f10_pattern_ok; then
		pat=ok
	fi

	detail="clean_after_unload=$clean load_rc=$ld_rc opened=$opened recovery_lines=$nrec0->$nrec1 pattern=$pat"
	if ((ld_rc != 0 || nrec1 <= nrec0)) || [[ $opened != 1 || $pat != ok ]]; then
		st=FAIL
	fi
	dnv_result force_recover "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case failing_base

f10_failing_base() {
	local st=PASS detail rc=0 t0 t1 secs answered=no code claimed nlvs ld_rc=0 clean

	if ! f10_loaded; then
		dnv_result failing_base INCONCLUSIVE "store $F10_LVS not loaded"
		return 0
	fi
	if ! f10_rpc bdev_lvol_unload_lvstore -l "$F10_LVS"; then
		dnv_result failing_base INCONCLUSIVE "clean unload before the move failed"
		return 0
	fi
	cn_rpc bdev_error_create "$F10_BASE"
	f10_rpc bdev_lvol_load_lvstore "$F10_EE" || ld_rc=$?
	if ((ld_rc != 0)) || ! f10_loaded; then
		dnv_result failing_base INCONCLUSIVE "load from $F10_EE failed (rc=$ld_rc)"
		cn_rpc bdev_error_delete "$F10_EE" || true
		return 0
	fi
	cn_rpc bdev_error_inject_error "$F10_EE" all failure -n 1000000

	t0=$(date +%s)
	if cn_rpc_t "$F10_UNLOAD_TMO" bdev_lvol_unload_lvstore -l "$F10_LVS" > "$F10_OUT" 2>&1; then
		rc=0
	else
		rc=$?
	fi
	t1=$(date +%s)
	secs=$((t1 - t0))
	echo "f10: unload on the failing base -> rc=$rc after ${secs}s"
	sed 's/^/f10:   | /' "$F10_OUT"
	code=$(f10_code)
	if ((rc == 0)); then
		answered=true
	elif ((rc != 124)) && ! f10_no_answer && [[ $code != none ]]; then
		answered="error($code)"
	fi
	claimed=$(f10_claimed "$F10_EE")
	nlvs=$(f10_nlvs)
	clean=$(f10_clean)
	f10_log_evidence failing_base

	cn_rpc bdev_error_inject_error "$F10_EE" clear failure || true
	if [[ $claimed == false ]]; then
		cn_rpc bdev_error_delete "$F10_EE" || true
	fi

	detail="unload_rc=$rc answered=$answered in ${secs}s claimed=$claimed lvstores=$nlvs clean=$clean"
	if [[ $answered == no || $claimed != false || $nlvs != 0 ]]; then
		st=FAIL
	elif [[ $answered != "error(-5)" ]]; then
		st=FAIL
		detail+=" (want -5: unloaded and released, but not marked clean)"
	fi
	dnv_result failing_base "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case auto_examine: a separate CN, auto-examine on, no bdevs

f10_auto_examine() {
	local st=PASS detail rc=0 code msg=no

	dnv_stop_cn
	DNV_CN_AUTO_EXAMINE=1 dnv_start_cn
	f10_rpc bdev_lvol_load_lvstore any_name || rc=$?
	code=$(f10_code)
	if grep -qi 'auto examine' "$F10_OUT"; then
		msg=yes
	fi

	detail="rc=$rc code=$code (want -1) message_mentions_auto_examine=$msg"
	if ((rc == 0)) || [[ $code != -1 || $msg != yes ]]; then
		st=FAIL
	fi
	dnv_result auto_examine "$st" "$detail"
	return 0
}

# ---------------------------------------------------------------------------

# f10_stock WHERE: every case FAIL, the RPCs missing from WHERE (rpc.py, or the running target)
f10_stock() {
	local c
	for c in unload load refusals abandon abandon_quiesced force_recover failing_base auto_examine; do
		dnv_result "$c" FAIL "bdev_lvol_load_lvstore / bdev_lvol_unload_lvstore not available in $1 (stock build)"
	done
}

# The CLI first (no process needed), then the methods of the CN that f10_setup started (with
# stock RPCs only).
if "$rpc_py" bdev_lvol_load_lvstore --help &> /dev/null &&
	"$rpc_py" bdev_lvol_unload_lvstore --help &> /dev/null; then
	f10_setup
	if dnv_have_method bdev_lvol_load_lvstore && dnv_have_method bdev_lvol_unload_lvstore; then
		run_test "dnv_f10_unload" f10_unload
		run_test "dnv_f10_load" f10_load
		run_test "dnv_f10_refusals" f10_refusals
		run_test "dnv_f10_abandon" f10_abandon
		run_test "dnv_f10_abandon_quiesced" f10_abandon_quiesced
		run_test "dnv_f10_force_recover" f10_force_recover
		run_test "dnv_f10_failing_base" f10_failing_base
		run_test "dnv_f10_auto_examine" f10_auto_examine
	else
		f10_stock "the running CN"
	fi
else
	f10_stock "rpc.py"
fi
dnv_finish
