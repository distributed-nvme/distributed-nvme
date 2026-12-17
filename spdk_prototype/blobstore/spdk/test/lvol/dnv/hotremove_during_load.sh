#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F9: the base bdev is removed while an lvol store load runs (fork change 27).
#
# CN only. Image Z (64 MiB aio file, 1 MiB clusters, default md ratio, so 64 md pages) holds a
# dirty store lvs9 with one thick lvol lv9: created in one CN run, then kill -9. A new CN puts a
# delay bdev dz on Z's aio bdev z0 (every read completes after F9_READ_US, default 500 ms), and
# loads the store from dz: bdev_examine on stock, or bdev_lvol_load_lvstore (fork change 28) in the
# background when the build has it. The dirty load runs recovery. The fork loads every lvol store
# with the batched scan (fork changes 61 and 62: chunks of up to 256 md pages, up to 16 reads in
# flight, then the md chains of the blobs found), which here is 4 reads, each after the one
# before: the 64 md pages in one, the root pages of the store's super blob and of lv9 one each,
# lv9's extent page. Before it come about 2 reads (the super block among them), after it about 6
# more until the lib/lvol load ends, then 2 to open lv9: about 14 in all, ~7 s at 500 ms. The
# script waits for the log line "Performing recovery on blobstore" (~1 s into the load), sleeps
# F9_SLEEP (0.3 s), then bdev_delay_delete dz removes the base; with rpc.py's ~0.25 s start-up
# the delete arrives during the recovery's second read, ~4.5 s before the lib/lvol load ends.
# (At a delay of 50 ms the batched load would end the lib/lvol load ~0.5 s after that line, about
# when the delete arrives. The serial scan of stock v26.09 reads the md pages one by one: 76 reads
# of z0 (measured), ~3.8 s at 50 ms, ~38 s at 500 ms, inside the 90 s the load is given.)
#
# PASS (fixed behavior) if:
#   - bdev_delay_delete answers success within F9_DELETE_TMO (60 s);
#   - afterwards no store and no lvol bdev exist;
#   - the CN is still alive;
#   - Z still shows clean=0 (after kill -9 of the CN; nothing may have marked it clean);
#   - with bdev_lvol_load_lvstore (fork change 28), the load answered with code -19 (-ENODEV): the
#     store was unloaded because its base went away. No answer within the RPC's timeout means a
#     lost load (or completion), which would also hold module fini; a success or another code
#     means the removal was not seen;
#   - (sanity) a fresh CN loads Z from z0 and finds lvs9 and lv9.
# The delete must have been issued while the load ran: the load must have ended at least
# F9_MARGIN seconds after the delete was sent (or, with the load RPC, been answered ENODEV),
# else the case is INCONCLUSIVE.
#
# Stock v26.09 (observed): vbdev_lvs_hotremove_cb finds no lvs_bdev while lib/lvol
# loads, so the REMOVE event is dropped (no "being removed: closing lvstore" line); the load
# completes, claims dz and keeps its descriptor open, so dz's unregister stays pending (dz hidden
# from bdev_get_bdevs, z0 still claimed by the delay module), the delete never answers, lvs9 and
# lvs9/lv9 stay registered on dz, and Z stays clean=0 (nothing unloads it before the kill -9).
#
# Knobs: F9_READ_US (read delay, us), F9_SLEEP (s between recovery start and the delete),
# F9_DELETE_TMO (s), F9_MARGIN (s).

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

export LC_ALL=C

dnv_init hotremove_during_load

F9_READ_US=${F9_READ_US:-500000}
F9_SLEEP=${F9_SLEEP:-0.3}
F9_DELETE_TMO=${F9_DELETE_TMO:-60}
F9_MARGIN=${F9_MARGIN:-0.5}
F9_LVS=lvs9
F9_LVOL=lv9
F9_IMG=$DNV_DIR/z0.img
F9_OUT=$DNV_DIR/f9_rpc.out
F9_BG_OUT=$DNV_DIR/f9_bg.out
F9_BG_RES=$DNV_DIR/f9_bg.res

# ---------------------------------------------------------------------------
# local helpers (prefix f9_)

f9_now() { date +%s.%N; }

# f9_sub A B: B - A in seconds, 3 decimals
f9_sub() { awk -v a="$1" -v b="$2" 'BEGIN { printf "%.3f", b - a }'; }

# f9_ge A B: true if A >= B (floats)
f9_ge() { awk -v a="$1" -v b="$2" 'BEGIN { exit !(a >= b) }'; }

# f9_super IMG: print bsinspect super with a prefix; sets F9_CLEAN and F9_MD_LEN
f9_super() {
	local img=$1 out=$DNV_DIR/f9_super.out
	F9_CLEAN=ERR F9_MD_LEN=ERR
	if bsinspect super --img "$img" > "$out" 2>&1; then
		F9_CLEAN=$(awk -F= '$1 == "clean" { print $2 }' "$out")
		F9_MD_LEN=$(awk -F= '$1 == "md_len" { print $2 }' "$out")
	fi
	sed 's/^/f9:   super | /' "$out"
	echo "f9: super block of $img: clean=$F9_CLEAN md_len=$F9_MD_LEN"
}

# f9_log_ts PATTERN [first|last]: epoch seconds of the first (default) or last CN log line that
# contains PATTERN (SPDK log lines start with "[YYYY-MM-DD HH:MM:SS.uuuuuu]"); empty if none
f9_log_ts() {
	local ts
	ts=$(grep -F -- "$1" "$DNV_CN_LOG" | sed -n 's/^\[\([0-9-]* [0-9:.]*\)\].*/\1/p' |
		if [[ ${2:-first} == last ]]; then tail -n 1; else head -n 1; fi) || true
	[[ -n $ts ]] && date -d "$ts" +%s.%N
	return 0
}

# f9_wait_log PATTERN SECS: wait until the CN log contains PATTERN; false on timeout
f9_wait_log() {
	local i
	for ((i = 0; i < $2 * 50; i++)); do
		grep -qF -- "$1" "$DNV_CN_LOG" && return 0
		sleep 0.02
	done
	return 1
}

# f9_bg_rpc <cmd...>: run in the background; writes "<rc> <end-time>" to $F9_BG_RES
f9_bg_rpc() {
	local rc
	if "$@" > "$F9_BG_OUT" 2>&1; then
		rc=0
	else
		rc=$?
	fi
	echo "$rc $(f9_now)" > "$F9_BG_RES"
}

# f9_json <file> <jq filter>: apply jq to a saved RPC output; prints ERR if the file is not JSON
f9_json() { jq -r "$2" "$1" 2> /dev/null || echo ERR; }

# f9_rpc_save <file> <rpc args...>: cn_rpc_t 10 into a file; false if the RPC failed
f9_rpc_save() {
	local f=$1
	shift
	cn_rpc_t 10 "$@" > "$f" 2>&1
}

# f9_log_evidence TAG: CN log lines that tell the load / removal story
f9_log_evidence() {
	echo "f9: [$1] CN log $DNV_CN_LOG, lines of interest:"
	grep -nE 'Performing recovery|[Bb]atched blobstore recovery|Falling back to serial|Recover: blob|being removed|closing lvstore|Lvol store found|Lvol store not found|Opening lvol|examination done|Lvol store removed|abandon|unload|Unload|ERROR|assert|Assert' \
		"$DNV_CN_LOG" | tail -n 40 | sed 's/^/f9:   | /' || true
}

# ---------------------------------------------------------------------------
# case hotremove_during_load

hotremove_during_load() {
	local ok=1 detail="" use_rpc=0 t_start t_rec t_del t_del_end t_load_done bg_rc
	local del_rc del_msg nlvs nlvb z0_claimed reads load_s del_at margin ts_rec ts_parse ts_done
	local overlap=0
	local bg_pid n_hot

	# --- 1. image Z with a dirty store holding one lvol
	dnv_start_cn
	dnv_cn_aio z0 64M "$F9_IMG"
	cn_rpc bdev_lvol_create_lvstore z0 "$F9_LVS" -c 1048576
	cn_rpc bdev_lvol_create -l "$F9_LVS" "$F9_LVOL" 32
	cn_rpc bdev_lvol_get_lvstores
	dnv_kill_cn
	f9_super "$F9_IMG"
	if [[ $F9_CLEAN != 0 ]]; then
		dnv_result hotremove_during_load INCONCLUSIVE "precondition: Z not dirty after kill -9 (clean=$F9_CLEAN)"
		return 0
	fi

	# --- 2. new CN: z0 -> dz (reads delayed), start the load
	dnv_start_cn -L vbdev_lvol
	dnv_cn_aio z0 - "$F9_IMG"
	cn_rpc bdev_delay_create -b z0 -d dz -r "$F9_READ_US" -t "$F9_READ_US" -w 0 -n 0
	if dnv_have_method bdev_lvol_load_lvstore; then
		use_rpc=1
		echo "f9: build has bdev_lvol_load_lvstore (patch 14c): loading with it, in the background"
	else
		echo "f9: no bdev_lvol_load_lvstore (stock): loading with bdev_examine"
	fi
	rm -f "$F9_BG_RES" "$F9_BG_OUT"
	t_start=$(f9_now)
	if ((use_rpc)); then
		f9_bg_rpc cn_rpc_t 90 bdev_lvol_load_lvstore dz &
		bg_pid=$!
	else
		cn_rpc bdev_examine -b dz
		# returns when every examine, so the lvol load (lvol opens included), has finished
		f9_bg_rpc cn_rpc_t 90 bdev_wait_for_examine &
		bg_pid=$!
	fi
	# the load reads the super block (one delayed read), then logs this and starts recovery
	if f9_wait_log "Performing recovery on blobstore" 15; then
		t_rec=$(f9_now)
		echo "f9: recovery started $(f9_sub "$t_start" "$t_rec") s after the load was started"
	else
		t_rec=
		echo "f9: no 'Performing recovery on blobstore' in the CN log within 15 s"
	fi
	sleep "$F9_SLEEP"

	# --- 3. remove the base while the load runs
	t_del=$(f9_now)
	echo "f9: bdev_delay_delete dz sent $(f9_sub "$t_start" "$t_del") s after the load was started"
	if cn_rpc_t "$F9_DELETE_TMO" bdev_delay_delete dz > "$F9_OUT" 2>&1; then
		del_rc=0
	else
		del_rc=$?
	fi
	t_del_end=$(f9_now)
	del_msg=$(tr '\n' ' ' < "$F9_OUT" | cut -c1-200)
	echo "f9: bdev_delay_delete dz -> rc=$del_rc after $(f9_sub "$t_del" "$t_del_end") s: $del_msg"

	# the load's own end (stock: bdev_wait_for_examine; patched: the load RPC's answer)
	wait "$bg_pid" || true
	if [[ -s $F9_BG_RES ]]; then
		read -r bg_rc t_load_done < "$F9_BG_RES"
	else
		bg_rc=ERR t_load_done=
	fi
	echo "f9: load waiter ($( ((use_rpc)) && echo bdev_lvol_load_lvstore || echo bdev_wait_for_examine)) -> rc=$bg_rc: $(tr '\n' ' ' < "$F9_BG_OUT" | cut -c1-300)"

	# --- 4. state after the delete
	if dnv_cn_alive; then
		if f9_rpc_save "$DNV_DIR/f9_lvs.json" bdev_lvol_get_lvstores; then
			nlvs=$(f9_json "$DNV_DIR/f9_lvs.json" 'length')
		else
			nlvs=ERR
		fi
		echo "f9: after delete: bdev_lvol_get_lvstores:"
		sed 's/^/f9:   | /' "$DNV_DIR/f9_lvs.json"
		if f9_rpc_save "$DNV_DIR/f9_bdevs.json" bdev_get_bdevs; then
			nlvb=$(f9_json "$DNV_DIR/f9_bdevs.json" '[.[] | select(.driver_specific.lvol != null)] | length')
			# a bdev whose unregister is pending is hidden here (bdev_get_bdevs opens every bdev,
			# and the open fails); its base stays claimed by the delay module until dz's last
			# descriptor closes and dz is destructed, so z0's claim shows whether dz is gone.
			z0_claimed=$(f9_json "$DNV_DIR/f9_bdevs.json" '[.[] | select(.name == "z0") | .claimed] | .[0]')
			echo "f9: after delete: bdevs $(f9_json "$DNV_DIR/f9_bdevs.json" '[.[] | {name, aliases, claimed, product_name}] | tostring')"
		else
			nlvb=ERR z0_claimed=ERR
		fi
		if f9_rpc_save "$DNV_DIR/f9_iostat.json" bdev_get_iostat --names z0; then
			reads=$(f9_json "$DNV_DIR/f9_iostat.json" '.bdevs[0].num_read_ops')
			echo "f9: z0 iostat: $(f9_json "$DNV_DIR/f9_iostat.json" '.bdevs[0] | {num_read_ops, bytes_read, num_write_ops, bytes_written} | tostring')"
		else
			reads=ERR
		fi
	else
		nlvs=ERR nlvb=ERR z0_claimed=ERR reads=ERR
		echo "f9: CN died during the load or the delete"
	fi
	f9_log_evidence after-delete
	n_hot=$(grep -c 'being removed: closing lvstore' "$DNV_CN_LOG") || n_hot=0

	# --- timing: was the delete issued while the load ran?
	ts_rec=$(f9_log_ts "Performing recovery on blobstore")
	ts_parse=$(f9_log_ts "begin parsing")
	ts_done=$(f9_log_ts "Lvol store examination done")
	[[ -n $ts_done ]] || ts_done=$(f9_log_ts "Opening lvols finished")
	echo "f9: timeline (s from load start): recovery-logged=$([[ -n $ts_rec ]] && f9_sub "$t_start" "$ts_rec" || echo -)" \
		"delete-sent=$(f9_sub "$t_start" "$t_del")" \
		"lvs-loaded(begin parsing)=$([[ -n $ts_parse ]] && f9_sub "$t_start" "$ts_parse" || echo -)" \
		"lvols-opened=$([[ -n $ts_done ]] && f9_sub "$t_start" "$ts_done" || echo -)" \
		"load-waiter-returned=$([[ -n $t_load_done ]] && f9_sub "$t_start" "$t_load_done" || echo -)" \
		"delete-returned=$(f9_sub "$t_start" "$t_del_end")"
	if [[ $reads =~ ^[0-9]+$ ]]; then
		echo "f9: the load issued $reads reads to z0 (one at a time on this image, ${F9_READ_US} us each: ~$((reads * F9_READ_US / 1000)) ms of read delay)"
	fi
	del_at=$(f9_sub "$t_start" "$t_del")
	if [[ -n $t_load_done ]]; then
		load_s=$(f9_sub "$t_start" "$t_load_done")
		margin=$(f9_sub "$t_del" "$t_load_done")
	else
		load_s=? margin=?
	fi

	# --- 5. clean flag: kill -9 (no unload of any kind), then read Z's super block
	dnv_kill_cn
	f9_super "$F9_IMG"

	# --- verdict
	# the delete overlapped the load if the load ended well after the delete was sent, or (load
	# RPC) if the load itself was answered with ENODEV, i.e. the fix saw the removal during it
	if [[ $margin != "?" ]] && f9_ge "$margin" "$F9_MARGIN"; then
		overlap=1
	elif ((use_rpc)) && [[ $bg_rc != 0 ]] && grep -qiE 'no such device|-19' "$F9_BG_OUT"; then
		overlap=1
	fi
	if ((overlap == 0)); then
		detail+="timing:delete-at=${del_at}s,load-end=${load_s}s,margin=${margin}s<${F9_MARGIN}s "
		detail+="del_rc=$del_rc lvs=$nlvs lvol_bdevs=$nlvb clean=$F9_CLEAN reads=$reads"
		dnv_result hotremove_during_load INCONCLUSIVE "the delete may not have overlapped the load: $detail"
		return 0
	fi
	if ((del_rc == 0)); then
		detail+="delete-answered-in-$(f9_sub "$t_del" "$t_del_end")s "
	elif ((del_rc == 124)); then
		ok=0 detail+="delete-hung(outer-timeout) "
	elif grep -q 'Timeout while waiting for response' "$F9_OUT"; then
		ok=0 detail+="delete-no-answer-in-${F9_DELETE_TMO}s "
	else
		ok=0 detail+="delete-failed(rc=$del_rc:${del_msg:0:60}) "
	fi
	if [[ $nlvs != 0 ]]; then
		ok=0 detail+="lvstores-left=$nlvs "
	fi
	if [[ $nlvb != 0 ]]; then
		ok=0 detail+="lvol-bdevs-left=$nlvb "
	fi
	if [[ $nlvs == ERR ]]; then
		ok=0 detail+="CN-dead-or-rpc-failed "
	fi
	if [[ $F9_CLEAN == 0 ]]; then
		detail+="clean=0(ok) "
	else
		ok=0 detail+="clean=$F9_CLEAN "
	fi
	if ((use_rpc)); then
		if [[ $bg_rc == ERR || $bg_rc == 124 ]] || grep -q 'Timeout while waiting for response' "$F9_BG_OUT"; then
			ok=0 detail+="load-rpc-no-answer(rc=$bg_rc) "
		elif [[ $bg_rc == 0 ]] || ! grep -qE '"code": -19([^0-9]|$)' "$F9_BG_OUT"; then
			ok=0 detail+="load-rpc-not-ENODEV(rc=$bg_rc) "
		else
			detail+="load-rpc=-19(ok) "
		fi
	fi
	detail+="[z0-claimed=$z0_claimed hotremove-unload-logged=$n_hot load-rc=$bg_rc delete-at=${del_at}s load-end=${load_s}s reads=$reads] "

	# --- 6. sanity: a fresh CN loads Z from z0 (no delay) and finds lvs9 and lv9
	dnv_start_cn
	dnv_cn_aio z0 - "$F9_IMG"
	# guarded: if a bad fix damaged Z, this load may crash the CN; record that as a FAIL detail
	# instead of aborting the script (which would read as a harness error and lose the verdict)
	if ! dnv_examine z0; then
		ok=0 detail+="reload:examine-rpc-failed(cn-alive=$(dnv_cn_alive && echo 1 || echo 0)) "
	fi
	if dnv_lvs_exists "$F9_LVS"; then
		if cn_rpc bdev_get_bdevs -b "$F9_LVS/$F9_LVOL" > /dev/null 2>&1; then
			detail+="reload-ok"
		else
			ok=0 detail+="reload:lvol-missing"
		fi
		dnv_cn_log_has "Performing recovery on blobstore" && detail+="(recovery)"
	else
		ok=0 detail+="reload:store-missing"
	fi
	f9_log_evidence reload
	dnv_kill_cn

	if ((ok)); then
		dnv_result hotremove_during_load PASS "$detail"
	else
		dnv_result hotremove_during_load FAIL "$detail"
	fi
}

run_test "dnv_hotremove_during_load" hotremove_during_load
dnv_finish
