#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F3 (fixed by fork change 3, Gerrit 29555): a snapshot taken while a cluster allocation of the
# origin lvol is in flight lets the insert find the swapped (empty) extent table. Debug builds
# abort on assert(ctx->extent_page != 0) in blob_insert_cluster_msg; release builds write an
# extent page over md page 0 (the lvs super blob) and the store no longer loads.
#
# Runs the upstream reproducer issue3113_md0_race.sh unchanged: per round, bdevperf 4K randwrite
# on cores 0xF into a thin 256 MiB lvol with 32 KiB clusters, a snapshot every 0.2 s, then a
# check of md page 0 in the image and a reload of the store in spdk_tgt (core 0).
# PASS = not reproduced in ROUNDS rounds, and the race was really exercised: every round took at
# least F3_MIN_SNAPS snapshots and bdevperf finished every job with no failed write, with no abort
# that the reproducer missed. FAIL = reproduced, writes failed, or the reproducer hung (time
# bound F3_TIMEOUT). INCONCLUSIVE = an app did not start, or too few snapshots were taken.
#
# Env: ROUNDS (10), RUNTIME (20 s per round), SNAP_INTERVAL (0.2 s), APP_OPTS (--no-pci),
#      F3_MIN_SNAPS (RUNTIME/4), F3_TIMEOUT (ROUNDS * (RUNTIME + 240) + 60 s).
# Uses cores 0-3: run nothing else meanwhile.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

dnv_init snapshot_md0_race

# f3_md0 IMG: true if md page 0 of IMG holds the super blob (the reproducer's own check);
# also prints the super block fields through bsinspect when the tree has it
f3_md0() {
	if [[ -f $testdir/bsinspect.py ]]; then
		bsinspect super --img "$1" 2>&1 | grep -E '^(clean|md_start|md_len|super_blob|crc_ok)=' || true
		echo "bsinspect md0: $(bsinspect md0 --img "$1" 2>&1 | tr '\n' ' ' || true)"
	fi
	python3 - "$1" << 'EOF2'
import struct, sys
f = open(sys.argv[1], 'rb')
sb = f.read(4096)
super_blob, = struct.unpack_from('<Q', sb, 20)
clean, = struct.unpack_from('<I', sb, 16)
md_start, = struct.unpack_from('<I', sb, 48)
md_page_size, = struct.unpack_from('<I', sb, 92)
f.seek(md_start * (md_page_size or 4096))
page0_id, = struct.unpack_from('<Q', f.read(8))
print('clean=%d super_blob=0x%x md_page0_id=0x%x' % (clean, super_blob, page0_id))
sys.exit(0 if page0_id == super_blob else 1)
EOF2
}

# f3_io_ok LOG: true if bdevperf.py perform_tests printed results in which every job finished
# with no failed IO (on an IO error bdevperf stops and perform_tests prints an error instead)
f3_io_ok() {
	[[ -s $1 ]] && jq -e '(.results | length) > 0 and
		all(.results[]; .status == "finished" and .io_failed == 0)' "$1" &> /dev/null
}

md0_race() {
	local work=$DNV_DIR/f3 rounds=${ROUNDS:-10} runtime=${RUNTIME:-20}
	local out=$DNV_LOGDIR/repro.out rcfile=$DNV_DIR/repro.rc
	local rc start secs done_rounds round reason line f img perf_logs reload_logs
	local budget min_snaps r s i snaps_list few_snaps io_bad io_msg

	# The reproducer has unbounded waits (stop_app: wait for an app to exit after SIGINT), so a
	# hang in bdevperf or spdk_tgt would never end the test: bound it. A clean round takes about
	# RUNTIME + 15 s; the budget allows RUNTIME + 240 s per round.
	budget=${F3_TIMEOUT:-$((rounds * (runtime + 240) + 60))}
	min_snaps=${F3_MIN_SNAPS:-$((runtime / 4 > 0 ? runtime / 4 : 1))}

	mkdir -p "$work"
	echo "f3: tree $rootdir (CONFIG_DEBUG=$(grep -oP '^CONFIG_DEBUG\?=\K.*' "$rootdir/mk/config.mk" 2> /dev/null || echo '?'))," \
		"ROUNDS=$rounds RUNTIME=$runtime SNAP_INTERVAL=${SNAP_INTERVAL:-0.2} APP_OPTS='${APP_OPTS---no-pci}'" \
		"min snapshots/round $min_snaps, time bound ${budget}s"
	start=$(date +%s)
	# exit 1 = REPRODUCED, 0 = not reproduced, 2 = an app did not start, 124/137 = timed out
	{
		rc=0
		SPDK_DIR=$rootdir WORK=$work ROUNDS=$rounds RUNTIME=$runtime APP_OPTS=${APP_OPTS---no-pci} \
			timeout -k 30 "$budget" bash "$testdir/issue3113_md0_race.sh" 2>&1 || rc=$?
		echo "$rc" > "$rcfile"
	} | tee "$out"
	rc=$(< "$rcfile")
	secs=$(($(date +%s) - start))
	echo "f3: reproducer exit status $rc after ${secs}s"

	# bdevperf and spdk_tgt run with -r $work/spdk.sock. They are left behind when the reproducer
	# times out, or exits 2 while an app is still starting: kill them before cleanup.
	if pgrep -f -- "$work/spdk.sock" > /dev/null; then
		echo "f3: killing leftover processes: $(pgrep -af -- "$work/spdk.sock" | tr '\n' ';' || true)"
		pkill -9 -f -- "$work/spdk.sock" || true
		for ((i = 0; i < 50; i++)); do
			pgrep -f -- "$work/spdk.sock" > /dev/null || break
			sleep 0.2
		done
	fi

	# keep the per-round logs (the work dir with its 32 GiB image is deleted at cleanup)
	for f in "$work"/*.log; do
		cp "$f" "$DNV_LOGDIR/"
	done
	done_rounds=$(grep -cE '^round [0-9]+: [0-9]+ snapshots;' "$out" || true)
	round=$(grep -oP '^round \K[0-9]+(?=: )' "$out" | tail -1 || true)

	perf_logs=("$work"/bdevperf.*.log)
	reload_logs=("$work"/reload.*.log)
	echo "f3: evidence from the bdevperf logs:"
	if ((${#perf_logs[@]} > 0)); then
		grep -HE 'Assertion|ERROR|Aborted|core dumped' "${perf_logs[@]}" | head -20 || true
	fi
	echo "f3: evidence from the reload logs:"
	if ((${#reload_logs[@]} > 0)); then
		grep -HE 'blob_parse|lvs_load|ERROR' "${reload_logs[@]}" | head -20 || true
	fi

	img=$work/aio.img
	if [[ -f $img ]]; then
		echo "f3: on-disk state of the last round's image:"
		if f3_md0 "$img"; then
			echo "f3: md page 0 holds the super blob"
		else
			echo "f3: md page 0 does NOT hold the super blob"
		fi
	fi

	case $rc in
		0)
			# "Not reproduced" counts only if the race was exercised in every round: the
			# reproducer ignores failed snapshot RPCs and a perform_tests error (bdevperf stops
			# its jobs on the first failed write), and those would also hide the race.
			snaps_list="" few_snaps="" io_bad="" io_msg=""
			for ((r = 1; r <= rounds; r++)); do
				s=$(grep -oP "^round $r: \K[0-9]+(?= snapshots;)" "$out" | tail -1 || true)
				snaps_list+="${s:-none} "
				if [[ -z $s ]] || ((s < min_snaps)); then
					few_snaps+="round $r: ${s:-no} snapshots; "
				fi
				if ! f3_io_ok "$work/perform_tests.$r.log"; then
					io_bad+="$r "
					if [[ -z $io_msg ]]; then
						io_msg=$(grep -m1 -iE 'error|fail|status' "$work/perform_tests.$r.log" 2> /dev/null | head -c 200 || true)
					fi
				fi
			done
			echo "f3: snapshots per round: $snaps_list(minimum $min_snaps)"
			if grep -qE 'Assertion .* failed|Aborted|core dumped' "$out" "${perf_logs[@]}" 2> /dev/null; then
				dnv_result md0_race FAIL "reproducer exited 0 but bdevperf aborted:" \
					"$(grep -hE 'Assertion .* failed|Aborted|core dumped' "$out" "${perf_logs[@]}" 2> /dev/null | head -1 || true)"
			elif [[ -n $io_bad ]]; then
				dnv_result md0_race FAIL "not reproduced, but bdevperf writes failed in round(s) ${io_bad}(${io_msg:-no results})"
			elif [[ -n $few_snaps ]]; then
				dnv_result md0_race INCONCLUSIVE "race not exercised: fewer than $min_snaps snapshots in ${few_snaps}see $DNV_LOGDIR"
			else
				dnv_result md0_race PASS "not reproduced in $rounds rounds of ${runtime}s; snapshots per round: ${snaps_list}(${secs}s)"
			fi
			;;
		124 | 137)
			dnv_result md0_race FAIL "reproducer did not finish within ${budget}s (hung in round $((done_rounds + 1)) of $rounds:" \
				"an app did not exit or an RPC did not return); see $DNV_LOGDIR"
			;;
		1)
			line=$(grep -E "^round $round: " "$out" | tail -1 || true)
			if [[ $line == *"bdevperf exited during the run"* ]]; then
				if grep -q 'extent_page != 0' "$work/bdevperf.$round.log" 2> /dev/null; then
					reason="bdevperf aborted on assert(ctx->extent_page != 0)"
				else
					reason="bdevperf died: $(grep -hE 'Assertion|ERROR' "$work/bdevperf.$round.log" 2> /dev/null | head -1 || true)"
				fi
			elif [[ $line =~ md\ page\ 0\ holds\ blob\ (0x[0-9a-f]+),\ super\ blob\ is\ (0x[0-9a-f]+) ]] &&
				[[ ${BASH_REMATCH[1]} != "${BASH_REMATCH[2]}" ]]; then
				reason="md page 0 overwritten (holds blob ${BASH_REMATCH[1]}, super blob ${BASH_REMATCH[2]}); ${line##*; }"
			else
				reason="store not loaded after restart: ${line##*; }"
			fi
			dnv_result md0_race FAIL "REPRODUCED in round $round of $rounds (${secs}s): $reason"
			;;
		*)
			dnv_result md0_race INCONCLUSIVE "reproducer harness error (exit $rc) after $done_rounds round(s); see $DNV_LOGDIR"
			;;
	esac
}

run_test "dnv_snapshot_md0_race" md0_race
dnv_finish
