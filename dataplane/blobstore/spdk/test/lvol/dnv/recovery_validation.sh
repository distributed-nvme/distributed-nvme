#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F13: unclean recovery (fixed by fork change 25 = Gerrit 29523 PS2, "blob: validate metadata
# during dirty recovery", always on, no new RPC).
#
# DN1 (aio 1 GiB) -> CN store lvs13 (64 KiB clusters, md ratio 10) with two lvols:
#   keep13   thick, 16 MiB
#   chain13  thin, 32 GiB = 1024 ranges of 512 clusters (32 MiB, one extent page each)
# The host writes 4 KiB at the start of every other range of chain13 (F13_W ranges, default 300).
# Each written range followed by an unwritten one adds two extent-table entries (an allocated
# extent page and a run of one unallocated page) to chain13's md chain. A root page holds at most
# ~487 entries (4072 descriptor bytes - flags 29 - xattrs "name" 77 and "uuid" 50 - table header 13,
# 8 bytes per entry), so 2 x 300 = 600 entries give the blob a chain of 2 pages (F7's approach,
# with alternating ranges so that half the writes suffice).
#
# Cases (PASS = fixed behaviour):
#   sanity          kill -9 the CN, restart, load by examine (recovery runs): the store, both
#                   lvols and every acknowledged write are back, including chain13 with its 2-page
#                   chain. Passes on every build (stock too).
#   bad_chain_page  kill -9 the CN again (the store stays dirty: nothing wrote blob md since the
#                   recovery load), flip byte 100 of chain13's second chain page
#                   (bsinspect.py corrupt; its CRC no longer matches), restart and load.
#                   PASS: the load fails (29523: bs_load_replay_md_cpl fails the load with -EILSEQ
#                   when a page of a live chain is invalid) and no store is listed.
#                   Stock: recovery stops following the chain at the bad page and carries on
#                   (bs_load_replay_md_cpl -> bs_load_replay_md_chain_cpl); after recovery the
#                   blob iterators open chain13, blob_load_cpl logs "Metadata page N crc mismatch
#                   for blobid 0x..." and returns -EINVAL, and bs_iter_cpl skips the blob. The
#                   store loads with chain13 missing and only that error logged -> FAIL.
#
# How the PASS check recognizes -EILSEQ: neither 29523 nor examine logs the errno of a failed
# load (vbdev_lvol only logs "Lvol store not found on <bdev>" at INFO level, which this script
# enables). If bdev_lvol_load_lvstore exists (fork change 28), the load uses it and the RPC must
# answer code -84 (-EILSEQ). Otherwise (stock, or 29523 without fork change 28) the load is
# bdev_examine, and the check is: no store listed, the CN log shows that recovery started
# ("Performing recovery on blobstore", i.e. the super block was accepted), and no "crc mismatch
# for blobid" line (that comes from opening the blob, which happens only after recovery
# completed), i.e. the load failed inside recovery.
#
# Env: F13_W (written ranges of chain13, default 300), DNV_KEEP=1 keeps the images.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

dnv_init recovery_validation

F13_CLUSTER=65536                    # bytes
F13_RANGE=$((512 * F13_CLUSTER))     # 32 MiB: the clusters of one extent page
F13_MD_RATIO=10                      # 1 GiB / 64 KiB = 16384 clusters -> 1638 md pages
F13_LVS=lvs13
F13_KEEP=keep13
F13_KEEP_MIB=16
F13_CHAIN=chain13
F13_CHAIN_MIB=32768                  # 1024 ranges
F13_W=${F13_W:-300}                  # chain13: ranges 0, 2, 4, ..., 2*(F13_W-1) are written
F13_STRIDE=2
F13_CORRUPT_OFFSET=100               # byte in the md page: inside the descriptor area (16..4087)
# keep13 offsets: first block, a block inside, the last block
F13_KEEP_OFFS=(0 $((4 * 1048576 + 4096)) $((F13_KEEP_MIB * 1048576 - 4096)))

F13_IMG=
F13_SRC=
F13_LVS_UUID=
F13_BUILT=0      # 1 once sanity built the store and its 2-page chain and killed/reloaded it
F13_CHAIN_LEN=0
F13_FREE_SANITY=   # free_clusters after sanity's recovery load
declare -a F13_KEEP_PATS=()

# Start the CN with INFO logs for vbdev_lvol and lvol (load failures are INFO-only), attach DN1.
f13_start_cn() {
	dnv_start_cn
	cn_rpc log_set_flag vbdev_lvol || true
	cn_rpc log_set_flag lvol || true
	cn_rpc log_set_print_level INFO || true
	dnv_cn_attach 1
}

# f13_kv KEY TEXT: value of a key=value line
f13_kv() { sed -n "s/^$1=//p" <<< "$2" | head -n 1; }

# chain13: one 4 KiB block of $F13_SRC per written range. Sets F13_WFAIL, F13_WERR.
f13_write_chain() {
	local i off rc
	F13_WFAIL=0 F13_WERR=""
	: > "$DNV_DIR/ddw.err"
	xtrace_disable
	for ((i = 0; i < F13_W; i++)); do
		off=$((i * F13_STRIDE * F13_RANGE))
		dd if="$F13_SRC" of="$DNV_DEV" bs=4096 count=1 skip=$i seek=$((off / 4096)) oflag=direct \
			conv=notrunc status=none 2>> "$DNV_DIR/ddw.err" && rc=0 || rc=$?
		if ((rc != 0)); then
			F13_WFAIL=$((F13_WFAIL + 1))
			[[ -n $F13_WERR ]] || F13_WERR="range $((i * F13_STRIDE)) exit $rc: $(tail -n 1 "$DNV_DIR/ddw.err")"
		fi
	done
	xtrace_restore
}

# Read back every written block of chain13 in order and compare with $F13_SRC.
# Sets F13_RBAD (number of bad blocks, or "read-error"), F13_RFIRST (first bad range).
f13_check_chain() {
	local i off got=$DNV_DIR/chain_readback.bin rc=0
	F13_RBAD=0 F13_RFIRST=""
	: > "$got"
	xtrace_disable
	for ((i = 0; i < F13_W; i++)); do
		off=$((i * F13_STRIDE * F13_RANGE))
		if ! dd if="$DNV_DEV" bs=4096 count=1 skip=$((off / 4096)) iflag=direct status=none \
			>> "$got" 2>> "$DNV_DIR/ddr.err"; then
			rc=1
			break
		fi
	done
	xtrace_restore
	if ((rc != 0)); then
		F13_RBAD=read-error F13_RFIRST="range $((i * F13_STRIDE)): $(tail -n 1 "$DNV_DIR/ddr.err")"
		return 0
	fi
	if ! cmp -s "$got" "$F13_SRC"; then
		{ cmp -l "$got" "$F13_SRC" || true; } | awk '{print int(($1 - 1) / 4096)}' | uniq > "$DNV_DIR/badblocks.txt"
		F13_RBAD=$(wc -l < "$DNV_DIR/badblocks.txt")
		F13_RFIRST="range $(($(head -n 1 "$DNV_DIR/badblocks.txt") * F13_STRIDE))"
	fi
	rm -f "$got"
}

f13_log_evidence() {
	echo "F13: CN log ($DNV_CN_LOG) lines of interest:"
	grep -E 'Performing recovery|crc mismatch|Lvol store (not )?found|Error opening lvol|Failed to fetch|Error in iterating|added lvol|found superblob|EILSEQ|Failed to load' \
		"$DNV_CN_LOG" | tail -n 30 || true
	echo "F13: 'Recover: blob' lines: $(grep -c 'Recover: blob' "$DNV_CN_LOG" || true)," \
		"last: $(grep 'Recover: blob' "$DNV_CN_LOG" | tail -n 1 | sed 's/.*Recover/Recover/' || true)"
}

sanity() {
	local i pat ok=1 detail="" out rc lvols nstores

	dnv_start_dn 1 aio:1G
	F13_IMG=$(dnv_dn_img 1)
	f13_start_cn
	F13_LVS_UUID=$(cn_rpc bdev_lvol_create_lvstore DN1n1 $F13_LVS -c $F13_CLUSTER -m $F13_MD_RATIO)
	cn_rpc bdev_lvol_create -l $F13_LVS $F13_KEEP $F13_KEEP_MIB
	cn_rpc bdev_lvol_create -l $F13_LVS -t $F13_CHAIN $F13_CHAIN_MIB
	cn_rpc bdev_lvol_get_lvstores -l $F13_LVS | jq -c '.[0] | {name, cluster_size, total_data_clusters, free_clusters}'

	# keep13: three patterns
	dnv_export $F13_LVS/$F13_KEEP
	dnv_host_connect
	for i in "${!F13_KEEP_OFFS[@]}"; do
		pat=$(dnv_mkpat keep$i)
		F13_KEEP_PATS[i]=$pat
		if ! dnv_write "$pat" "${F13_KEEP_OFFS[i]}"; then
			ok=0 detail+="keep13-write-$i-failed "
		fi
	done
	dnv_unexport

	# chain13: F13_W blocks, every other range
	F13_SRC=$DNV_DIR/chain_src.bin
	head -c $((F13_W * 4096)) /dev/urandom > "$F13_SRC"
	dnv_export $F13_LVS/$F13_CHAIN
	dnv_host_connect
	f13_write_chain
	echo "F13: chain13: $F13_W write(s) of 4 KiB at every other 32 MiB range, $F13_WFAIL failed ${F13_WERR:+(first: $F13_WERR)}"
	if ((F13_WFAIL != 0)); then
		ok=0 detail+="chain13-writes-failed=$F13_WFAIL "
	fi
	dnv_unexport
	cn_rpc bdev_lvol_get_lvstores -l $F13_LVS | jq -c '.[0] | {free_clusters, total_data_clusters}'

	dnv_kill_cn

	# on-disk state after the crash
	out=$(bsinspect super --img "$F13_IMG" 2>&1) && rc=0 || rc=$?
	echo "F13: bsinspect super (rc $rc): $(grep -E '^(clean|cluster_size|md_start|md_len|crc_ok)=' <<< "$out" | tr '\n' ' ')"
	if [[ $(f13_kv clean "$out") != 0 ]]; then
		ok=0 detail+="store-not-dirty-after-kill(clean=$(f13_kv clean "$out")) "
	fi
	out=$(bsinspect root-free --img "$F13_IMG" --name $F13_CHAIN 2>&1) && rc=0 || rc=$?
	echo "F13: bsinspect root-free chain13 (rc $rc):"
	echo "$out"
	out=$(bsinspect chain --img "$F13_IMG" --name $F13_CHAIN 2>&1) && rc=0 || rc=$?
	echo "F13: bsinspect chain chain13 (rc $rc): $(grep -vE '^extent_pages=' <<< "$out" | tr '\n' ' ')"
	F13_CHAIN_LEN=$(f13_kv chain_len "$out")
	F13_CHAIN_LEN=${F13_CHAIN_LEN:-0}
	if ((rc != 0 || F13_CHAIN_LEN < 2)); then
		detail+="chain13-chain-len=$F13_CHAIN_LEN(want>=2) "
	fi

	# restart, load (recovery), check. On a patched build the recovery code changes (29523), so a
	# crash or a hung examine here is a result (FAIL), not a harness error.
	f13_start_cn
	if ! dnv_examine DN1n1; then
		echo "F13: bdev_examine/bdev_wait_for_examine failed" >&2
	fi
	if ! dnv_cn_alive; then
		f13_log_evidence
		dnv_result sanity FAIL "the CN died during the recovery load of the intact store; see $DNV_CN_LOG"
		return 0
	fi
	nstores=$(dnv_lvs_count) || true
	if ! dnv_lvs_exists $F13_LVS; then
		ok=0 detail+="store-not-loaded(stores=$nstores) "
	else
		[[ $(dnv_lvs_field $F13_LVS uuid) == "$F13_LVS_UUID" ]] || { ok=0 detail+="uuid-changed "; }
		if dnv_cn_log_has "Performing recovery on blobstore"; then
			detail+="recovery-ran "
		else
			ok=0 detail+="no-recovery-logged "
		fi
		lvols=$(cn_rpc bdev_lvol_get_lvols -l $F13_LVS | jq -r '[.[].name] | sort | join(",")')
		F13_FREE_SANITY=$(dnv_lvs_field $F13_LVS free_clusters)
		echo "F13: lvols after reload: $lvols; free_clusters=$F13_FREE_SANITY"
		if [[ $lvols != "$F13_CHAIN,$F13_KEEP" ]]; then
			ok=0 detail+="lvols=[$lvols] "
		fi
	fi
	f13_log_evidence

	if cn_rpc bdev_get_bdevs -b $F13_LVS/$F13_KEEP &> /dev/null; then
		dnv_export $F13_LVS/$F13_KEEP
		dnv_host_connect
		for i in "${!F13_KEEP_OFFS[@]}"; do
			if ! dnv_check "${F13_KEEP_PATS[i]}" "${F13_KEEP_OFFS[i]}"; then
				ok=0 detail+="keep13-block-$i-mismatch "
			fi
		done
		dnv_unexport
	else
		ok=0 detail+="keep13-bdev-missing "
	fi

	if cn_rpc bdev_get_bdevs -b $F13_LVS/$F13_CHAIN &> /dev/null; then
		dnv_export $F13_LVS/$F13_CHAIN
		dnv_host_connect
		f13_check_chain
		echo "F13: chain13 readback: bad blocks=$F13_RBAD ${F13_RFIRST:+(first: $F13_RFIRST)}"
		if [[ $F13_RBAD != 0 ]]; then
			ok=0 detail+="chain13-readback-bad=$F13_RBAD($F13_RFIRST) "
		fi
		dnv_unexport
	else
		ok=0 detail+="chain13-bdev-missing "
	fi

	if ((ok)); then
		F13_BUILT=1
		dnv_result sanity PASS "store, keep13 (3 blocks) and chain13 ($F13_W blocks, md chain of $F13_CHAIN_LEN pages) intact after kill -9 and reload; $detail"
	else
		dnv_result sanity FAIL "$detail"
	fi
}

bad_chain_page() {
	local out rc root page nstores lvols mode load_out="" load_rc=0 ncrc crc_after clean free_after=""

	if ((F13_BUILT == 0)); then
		dnv_result bad_chain_page INCONCLUSIVE "precondition: sanity did not pass, nothing to corrupt"
		return 0
	fi
	if ((F13_CHAIN_LEN < 2)); then
		dnv_result bad_chain_page INCONCLUSIVE "precondition: chain13 has a chain of $F13_CHAIN_LEN page(s); raise F13_W (now $F13_W)"
		return 0
	fi

	# The store was loaded (recovered) by sanity and only read since: kill -9 again.
	dnv_host_disconnect
	dnv_kill_cn

	out=$(bsinspect super --img "$F13_IMG" 2>&1) && rc=0 || rc=$?
	clean=$(f13_kv clean "$out")
	echo "F13: bsinspect super before the corruption (rc $rc): clean=$clean"
	if [[ $clean != 0 ]]; then
		dnv_result bad_chain_page INCONCLUSIVE "precondition: the store is marked clean (clean=$clean), so the load would not run recovery"
		return 0
	fi
	out=$(bsinspect chain --img "$F13_IMG" --name $F13_CHAIN 2>&1) && rc=0 || rc=$?
	echo "F13: bsinspect chain chain13 (rc $rc): $(grep -vE '^extent_pages=' <<< "$out" | tr '\n' ' ')"
	root=$(f13_kv chain_page_0 "$out")
	page=$(f13_kv chain_page_1 "$out")
	if ((rc != 0)) || [[ -z $page ]]; then
		dnv_result bad_chain_page INCONCLUSIVE "precondition: cannot find chain13's second chain page (rc $rc): $(tail -n 1 <<< "$out")"
		return 0
	fi
	echo "F13: md page $page before the corruption: $(bsinspect page --img "$F13_IMG" --page "$page" 2>&1 | grep -E '^(id|sequence_num|next|crc_ok|kind|descriptors)=' | tr '\n' ' ')"

	out=$(bsinspect corrupt --img "$F13_IMG" --page "$page" --offset $F13_CORRUPT_OFFSET --yes 2>&1) && rc=0 || rc=$?
	echo "F13: bsinspect corrupt (rc $rc): $(tr '\n' ' ' <<< "$out")"
	crc_after=$(f13_kv crc_ok_after "$out")
	if ((rc != 0)) || [[ $crc_after != 0 ]]; then
		dnv_result bad_chain_page INCONCLUSIVE "corrupt failed (rc $rc, crc_ok_after=$crc_after): $(tail -n 1 <<< "$out")"
		return 0
	fi
	echo "F13: md page $page after the corruption: $(bsinspect page --img "$F13_IMG" --page "$page" 2>&1 | grep -E '^(id|sequence_num|crc|crc_calc|crc_ok)=' | tr '\n' ' ')"

	f13_start_cn
	if dnv_have_method bdev_lvol_load_lvstore; then
		mode=load_rpc
		load_out=$(cn_rpc_t 60 bdev_lvol_load_lvstore DN1n1 2>&1) && load_rc=0 || load_rc=$?
		echo "F13: bdev_lvol_load_lvstore DN1n1: exit $load_rc, output: $(tr '\n' ' ' <<< "$load_out")"
	else
		mode=examine
		if ! dnv_examine DN1n1; then
			echo "F13: bdev_examine/bdev_wait_for_examine failed" >&2
		fi
	fi

	if ! dnv_cn_alive; then
		f13_log_evidence
		dnv_result bad_chain_page FAIL "the CN died during the load ($mode); see $DNV_CN_LOG"
		return 0
	fi
	# dnv_lvs_count is "rpc | jq length" (no pipefail): a failed RPC gives an empty string
	nstores=$(dnv_lvs_count) || nstores=err
	[[ $nstores =~ ^[0-9]+$ ]] || nstores=err
	lvols=$(cn_rpc bdev_lvol_get_lvols | jq -r '[.[].name] | sort | join(",")') || lvols=err
	ncrc=$(grep -c "crc mismatch for blobid" "$DNV_CN_LOG" || true)
	echo "F13: after the load ($mode): stores=$nstores lvols=[$lvols] crc-mismatch log lines=$ncrc"
	cn_rpc bdev_lvol_get_lvstores | jq -c '.[] | {name, base_bdev, free_clusters}' || true
	if dnv_lvs_exists $F13_LVS; then
		free_after=$(dnv_lvs_field $F13_LVS free_clusters)
		# Stock: recovery abandons the chain at the bad page, so the extent pages listed in
		# chain13's (intact) root page are never replayed either: its clusters return to the pool.
		echo "F13: free_clusters after this load=$free_after, after sanity's clean recovery=$F13_FREE_SANITY"
	fi
	f13_log_evidence

	if [[ $nstores == 0 ]]; then
		if [[ $mode == load_rpc ]]; then
			if ((load_rc != 0)) && grep -qE '"code": -84\b|EILSEQ|multibyte' <<< "$load_out"; then
				dnv_result bad_chain_page PASS "bdev_lvol_load_lvstore failed with -EILSEQ; no store listed"
			else
				dnv_result bad_chain_page FAIL "no store listed, but bdev_lvol_load_lvstore answered exit $load_rc without -EILSEQ: $(tr '\n' ' ' <<< "$load_out" | tail -c 300)"
			fi
		elif ! dnv_cn_log_has "Performing recovery on blobstore"; then
			dnv_result bad_chain_page INCONCLUSIVE "no store listed, but recovery never started (the load failed before replaying md)"
		elif ((ncrc != 0)); then
			# blob_load_cpl's "crc mismatch for blobid" comes from opening the blob (bs_load_iter,
			# load_next_lvol), which runs only after recovery completed. 29523 fails inside the
			# replay, before any blob is opened, so this is some other load failure.
			dnv_result bad_chain_page INCONCLUSIVE "no store listed, but recovery completed and the load failed later, when the damaged blob was opened ($ncrc 'crc mismatch for blobid' line(s)); recovery itself did not reject the chain (-EILSEQ)"
		else
			dnv_result bad_chain_page PASS "load by examine failed during recovery (no store listed, no blob opened; examine does not report the errno, 29523 fails the replay with -EILSEQ); last replayed root: $(grep -o 'Recover: blob 0x[0-9a-f]*' "$DNV_CN_LOG" | tail -n 1) (chain13's root is md page $root); $(grep -o 'Lvol store not found on [^ ]*' "$DNV_CN_LOG" | head -n 1)"
		fi
	elif [[ $nstores == err ]]; then
		dnv_result bad_chain_page INCONCLUSIVE "bdev_lvol_get_lvstores failed after the load"
	else
		dnv_result bad_chain_page FAIL "store loaded despite a bad page in chain13's md chain (md page $page, byte $F13_CORRUPT_OFFSET flipped): stores=$nstores lvols=[$lvols]$([[ ,$lvols, == *,$F13_CHAIN,* ]] || echo " ($F13_CHAIN missing)"); only '$(grep -o 'Metadata page [0-9]* crc mismatch for blobid 0x[0-9a-f]*' "$DNV_CN_LOG" | head -n 1)' logged ($ncrc time(s)); free_clusters=$free_after vs $F13_FREE_SANITY after the intact recovery"
	fi
}

run_test "dnv_f13_sanity" sanity
run_test "dnv_f13_bad_chain_page" bad_chain_page
dnv_finish
