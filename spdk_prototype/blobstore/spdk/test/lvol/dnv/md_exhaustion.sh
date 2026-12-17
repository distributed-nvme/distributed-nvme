#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F7: a write acknowledged and then lost when md pages run out (fixed by fork change 7,
# "lib/blob: report metadata persist errors to every waiter", always on, no new RPC).
# With fork change 18, the F12 md page counter checks run too (guarded: only if
# bdev_lvol_get_lvstores reports total_md_pages / used_md_pages).
#
# Usage: md_exhaustion.sh [--extra N]   (N overrides E, the number of ranges written after range 0)
#
# CN only: aio file (2 GiB) in the CN process -> store lvs7 (-c 65536 -m 2) -> thin lvol L
# (32 GiB) -> kernel host over NVMe/TCP.
#
# Arithmetic, checked in the v26.09 code:
# - md_len: setup_lvs_opts (lib/lvol/lvol.c:670) num_md_pages = ratio * total_clusters / 100
#   = 2 * (2 GiB / 64 KiB = 32768) / 100 = 655; spdk_bs_init uses it as md_len (blobstore.c:5659).
# - one md page per thin lvol: bs_create_blob claims exactly one page (blobstore.c:6399-6406);
#   a thin lvol's md (flags 29 + xattr "name" 77 (value is always SPDK_LVOL_NAME_MAX = 64 bytes)
#   + xattr "uuid" 50 + extent table 13 + 8/entry) fits in it; lib/lvol's create path does no
#   further md write. With no free md page bs_create_blob fails with -ENOMEM (:6399-6403) before
#   claiming anything, so the fill loop below stops exactly when the pool is empty.
# - a 512-cluster range (one extent page) is 512 * 64 KiB = 32 MiB, so L has 1024 ranges.
# - extent table (blob_serialize_extent_table_entry, blobstore.c:1088-1136): one 8-byte entry
#   {page_idx, 1} per allocated extent page, one {0, n} per run of unallocated ones; n entries fit
#   in a page iff 13 + 8n <= the bytes left. Writing range r+1 right after ranges 0..r turns the
#   head of the trailing run into an allocated entry: exactly +8 bytes. bsinspect root-free gives
#   the free bytes F of L's root page after range 0; E = floor(F / 8) more ranges still fit.
# - the trigger, range E+1: bs_allocate_cluster claims the last free md page for its new extent
#   page (blobstore.c:190-205; -ENOSPC there if none is free, which would fail the write). The
#   insert writes the extent page and syncs L (blob_insert_new_ep_cb), whose serialized md now
#   needs a second chain page; blob_persist_generate_new_md finds none and completes with -ENOMEM
#   (:2422-2429), and blob_persist_complete_cb passes 0 to the waiter anyway (:1889). The insert
#   "succeeds", the data is written, the host gets success. L's root page on disk never references
#   the new extent page; after kill -9 the recovery scan skips it (its id does not match its page
#   index, bs_load_cur_md_page_valid), so the cluster is unmapped and range E+1 reads zeros.
# - every persist of a blob with a multi-page chain claims fresh pages for pages 1.. before it
#   releases the old ones, so any E >= floor(F/8) reproduces; E < floor(F/8) cannot (the root page
#   is rewritten in place, no new page is needed): that run is INCONCLUSIVE.
#
# Case acked_writes_durable (PASS = fixed behaviour): every write the host saw succeed reads back
# after kill -9 + recovery, and the trigger write was not acknowledged.
#   stock:   trigger dd exits 0, then reads zeros after recovery -> FAIL.
#   fork:    the trigger write fails (fork change 14 too: ENOSPC) -> PASS, but only if exactly one
#            md page was free before it (by count, and by the counters of fork change 18), the CN
#            survived it, and dd did not hit its 120 s timeout. A crashed CN or a hung write ->
#            FAIL; a failed trigger with 0 or 2+ free md pages proves nothing -> INCONCLUSIVE.
#   trigger acknowledged and it survives -> INCONCLUSIVE (boundary missed; use --extra >= floor(F/8)).
# Case md_counters (only when the counters exist, fork change 18 / F12): total_md_pages == md_len;
# creating an lvol adds 1, a write into a new range adds 1, deleting an lvol subtracts its page;
# used == total after the fill and total - 1 after one delete.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

F7_EXTRA=""
while (($# > 0)); do
	case $1 in
		--extra)
			F7_EXTRA=${2:-}
			shift 2 || shift
			;;
		--extra=*)
			F7_EXTRA=${1#--extra=}
			shift
			;;
		*)
			echo "usage: $0 [--extra N]" >&2
			exit 2
			;;
	esac
done
if [[ -n $F7_EXTRA && ! $F7_EXTRA =~ ^[0-9]+$ ]]; then
	echo "md_exhaustion: --extra needs a non-negative integer, got '$F7_EXTRA'" >&2
	exit 2
fi

dnv_init md_exhaustion

F7_LVS=lvs7
F7_CLUSTER=65536                       # 64 KiB clusters
F7_RATIO=2                             # md pages per cluster, percent
F7_BASE_BYTES=$((2 << 30))             # 2 GiB aio base
F7_LVOL_MIB=32768                      # thin lvol L, 32 GiB
F7_RANGE=$((512 * F7_CLUSTER))         # one extent page covers 512 clusters = 32 MiB
F7_RANGE_BLKS=$((F7_RANGE / 4096))     # dd seek stride in 4 KiB blocks
F7_RANGES=$((F7_LVOL_MIB * 1024 * 1024 / F7_RANGE))
F7_MD_LEN_EXPECTED=$((F7_RATIO * (F7_BASE_BYTES / F7_CLUSTER) / 100))

# f7_kv KEY TEXT: value of KEY=value in bsinspect output
f7_kv() { sed -n "s/^$1=//p" <<< "$2" | head -n 1; }

# true if this build reports the md page counters (fork change 18)
f7_have_counters() {
	cn_rpc bdev_lvol_get_lvstores -l "$F7_LVS" | jq -e '.[0] | has("total_md_pages") and has("used_md_pages")' > /dev/null
}

f7_used() { dnv_lvs_field "$F7_LVS" used_md_pages; }

# f7_cnt_check WHAT EXPECTED ACTUAL: record an F12 mismatch
f7_cnt_check() {
	if [[ $2 == "$3" ]]; then
		echo "F7/F12: $1: $3 (ok)"
	else
		echo "F7/F12: $1: expected $2, got $3 (MISMATCH)"
		F7_CNT_BAD+="$1:want=$2,got=$3 "
	fi
}

# f7_write R PATBLOCK: write 4 KiB (block PATBLOCK of the source file) at the start of range R.
# Sets f7_rc and f7_err.
f7_write() {
	f7_rc=0
	timeout 120 dd if="$F7_SRC" of="$DNV_DEV" bs=4096 count=1 skip="$2" seek=$(($1 * F7_RANGE_BLKS)) \
		oflag=direct conv=notrunc status=none 2> "$DNV_DIR/dd.err" || f7_rc=$?
	f7_err=$(cat "$DNV_DIR/dd.err")
}

# f7_check R PATBLOCK: prints ok | zero | other | readerr for the 4 KiB at the start of range R
f7_check() {
	local got=$DNV_DIR/got
	if ! dd if="$DNV_DEV" of="$got" bs=4096 count=1 skip=$(($1 * F7_RANGE_BLKS)) iflag=direct \
		status=none 2> "$DNV_DIR/dd.err"; then
		echo readerr
	elif cmp -s -n 4096 -i "$(($2 * 4096)):0" "$F7_SRC" "$got"; then
		echo ok
	elif dnv_is_zero "$got"; then
		echo zero
	else
		echo other
	fi
}

md_exhaustion() {
	local img out sup rf e_auto free_bytes used_bytes md_len e r i n_fail first_fail="" fill_rc
	local n_lvols n_fill fill_msg trig trig_rc trig_err trig_pre="" st lost="" lost_n=0 trig_post
	local counters=0 c0 c1 total p_f2 p_trig chain_out recovered
	local expect_used chain_pages hint t0 trig_secs cn_ok trig_log fc_before fc_after
	local free_count free_cnt="" free_ok
	F7_CNT_BAD=""

	# ---- 1. store, lvol L, one write into range 0, graceful stop
	dnv_start_cn
	img=$DNV_DIR/aio7.img
	dnv_cn_aio aio7 "$F7_BASE_BYTES" "$img"
	cn_rpc bdev_lvol_create_lvstore aio7 "$F7_LVS" -c "$F7_CLUSTER" -m "$F7_RATIO"
	cn_rpc bdev_lvol_get_lvstores -l "$F7_LVS"
	if f7_have_counters; then
		counters=1
		total=$(dnv_lvs_field "$F7_LVS" total_md_pages)
		f7_cnt_check "total_md_pages==floor(ratio*clusters/100)" "$F7_MD_LEN_EXPECTED" "$total"
		c0=$(f7_used)
	else
		echo "F7: bdev_lvol_get_lvstores has no total_md_pages/used_md_pages: F12 checks skipped (stock build)"
	fi
	cn_rpc bdev_lvol_create -l "$F7_LVS" -t L "$F7_LVOL_MIB"
	if ((counters)); then
		c1=$(f7_used)
		f7_cnt_check "create-thin-lvol-adds-1" $((c0 + 1)) "$c1"
	fi
	dnv_export "$F7_LVS/L"
	dnv_host_connect

	# one random source: block r is range r's pattern (block 0 for range 0, block E+1 for the trigger)
	F7_SRC=$DNV_DIR/src.bin
	head -c $(((F7_RANGES + 1) * 4096)) /dev/urandom > "$F7_SRC"

	f7_write 0 0
	if ((f7_rc != 0)); then
		dnv_result acked_writes_durable INCONCLUSIVE "setup: write to range 0 failed (dd $f7_rc: $f7_err)"
		return 0
	fi
	dnv_stop_cn

	# ---- 2. measure L's root page
	if ! sup=$(bsinspect super --img "$img"); then
		dnv_result acked_writes_durable INCONCLUSIVE "setup: bsinspect super failed: $sup"
		return 0
	fi
	echo "F7: bsinspect super after the graceful stop:"
	echo "$sup"
	md_len=$(f7_kv md_len "$sup")
	echo "F7: md_len on disk=$md_len, expected floor($F7_RATIO*$((F7_BASE_BYTES / F7_CLUSTER))/100)=$F7_MD_LEN_EXPECTED," \
		"clean=$(f7_kv clean "$sup")"
	if ((counters)); then
		f7_cnt_check "total_md_pages==md_len-on-disk" "$md_len" "$total"
	fi
	if ! rf=$(bsinspect root-free --img "$img" --name L); then
		dnv_result acked_writes_durable INCONCLUSIVE "setup: bsinspect root-free failed: $rf"
		return 0
	fi
	echo "F7: bsinspect root-free --name L after range 0:"
	echo "$rf"
	free_bytes=$(f7_kv free_bytes "$rf")
	used_bytes=$(f7_kv used_bytes "$rf")
	e_auto=$(f7_kv extra_entries "$rf")
	if [[ ! $e_auto =~ ^[0-9]+$ || $(f7_kv chain_continues "$rf") != 0 || $(f7_kv extent_table_entries "$rf") != 2 ]]; then
		dnv_result acked_writes_durable INCONCLUSIVE "setup: unexpected root page of L (want 1 page, 2 extent-table entries): $(tr '\n' ' ' <<< "$rf")"
		return 0
	fi
	e=${F7_EXTRA:-$e_auto}
	echo "F7: root page of L: used=$used_bytes free=$free_bytes -> E(auto)=floor($free_bytes/8)=$e_auto;" \
		"using E=$e${F7_EXTRA:+ (--extra override)}; trigger range E+1=$((e + 1))"
	if ((e + 2 >= F7_RANGES || e + 4 >= md_len)); then
		dnv_result acked_writes_durable INCONCLUSIVE "setup: E=$e does not fit (ranges=$F7_RANGES, md_len=$md_len)"
		return 0
	fi

	# ---- 3. reload (clean), write ranges 1..E
	dnv_start_cn
	dnv_cn_aio aio7 - "$img"
	dnv_examine aio7
	if ! dnv_lvs_exists "$F7_LVS"; then
		dnv_result acked_writes_durable INCONCLUSIVE "setup: store not loaded after the clean restart"
		return 0
	fi
	if dnv_cn_log_has "Performing recovery on blobstore"; then
		echo "F7: unexpected: recovery ran on the clean reload"
	fi
	dnv_export "$F7_LVS/L"
	dnv_host_connect
	if ((counters)); then
		c0=$(f7_used)
	fi

	n_fail=0
	xtrace_disable
	for ((r = 1; r <= e; r++)); do
		f7_write "$r" "$r"
		if ((f7_rc != 0)); then
			n_fail=$((n_fail + 1))
			[[ -n $first_fail ]] || first_fail="range $r: dd $f7_rc: $f7_err"
		fi
		if ((r == 1 && counters)); then
			c1=$(f7_used)
		fi
	done
	xtrace_restore
	echo "F7: wrote ranges 1..$e: $n_fail failure(s)${first_fail:+, first: $first_fail}"
	if ((counters && e >= 1)); then
		f7_cnt_check "write-into-new-range-adds-1" $((c0 + 1)) "$c1"
	fi
	if ((n_fail != 0)); then
		dnv_result acked_writes_durable INCONCLUSIVE "setup: $n_fail of the writes to ranges 1..$e failed (first: $first_fail)"
		return 0
	fi
	cn_rpc bdev_lvol_get_lvstores -l "$F7_LVS"

	# ---- 4. fill the md pool with 1 MiB thin lvols until a create fails, then free one page
	if ((counters)); then
		c0=$(f7_used)
	fi
	if ! out=$(cn_rpc bdev_lvol_create -l "$F7_LVS" -t f0001 1 2>&1); then
		dnv_result acked_writes_durable INCONCLUSIVE "setup: the first filler lvol could not be created: $out"
		return 0
	fi
	if ((counters)); then
		c1=$(f7_used)
		f7_cnt_check "create-filler-adds-1" $((c0 + 1)) "$c1"
	fi
	for ((i = 2; i <= md_len + 10; i++)); do
		printf 'bdev_lvol_create -l %s -t f%04d 1\n' "$F7_LVS" "$i"
	done > "$DNV_DIR/fill.cmds"
	fill_rc=0
	"$rpc_py" -s "$CN_SOCK" < "$DNV_DIR/fill.cmds" > "$DNV_DIR/fill.out" 2>&1 || fill_rc=$?
	n_lvols=$(cn_rpc bdev_lvol_get_lvols -l "$F7_LVS" | jq length)
	n_fill=$((n_lvols - 1))
	# rpc.py echoes every command it ran before the failing one; keep from the failing one ("<<<") on
	fill_msg=$(sed -n '/<<<$/,$p' "$DNV_DIR/fill.out" | sed 's/^.*\(bdev_lvol_create .*<<<\)$/\1/' |
		tr -s ' \n' ' ' | tail -c 600 || true)
	if [[ -z $fill_msg ]]; then
		fill_msg=$(grep -v -E '^[0-9a-f-]{36}$' "$DNV_DIR/fill.out" | tr -s ' \n' ' ' | tail -c 600 || true)
	fi
	echo "F7: fill: rpc.py exit=$fill_rc, lvols in $F7_LVS=$n_lvols (L + $n_fill fillers); failure text: $fill_msg"
	if ((fill_rc == 0)); then
		dnv_result acked_writes_durable INCONCLUSIVE "setup: $((md_len + 10)) filler creates all succeeded; md pool not exhausted"
		return 0
	fi
	if [[ $fill_msg != *"Cannot allocate memory"* ]]; then
		echo "F7: WARNING: the failing create did not report ENOMEM (bs_create_blob: no free md page)"
	fi
	# md page accounting: lvs super blob + L's chain + extent pages of ranges 0..E + fillers
	chain_pages=1
	if ((e > e_auto)); then
		chain_pages=2
	fi
	expect_used=$((1 + chain_pages + (e + 1) + n_fill))
	echo "F7: md pages by count: 1 (lvs super blob) + $chain_pages (L chain) + $((e + 1)) (extent pages)" \
		"+ $n_fill (fillers) = $expect_used; md_len=$md_len ($((md_len - expect_used)) unaccounted)"
	if ((counters)); then
		f7_cnt_check "used==total-after-fill" "$total" "$(f7_used)"
		c0=$(f7_used)
	fi
	cn_rpc bdev_lvol_delete "$F7_LVS/f0001"
	# The trap needs exactly one free md page: the trigger takes it for its new extent page, and
	# then L's chain growth finds none (with two free pages the trigger succeeds; with none it fails
	# in bs_allocate_cluster with -ENOSPC, even on stock). The fill makes this true by construction
	# when it stopped on md exhaustion; the count below checks it (a fill that stopped early, or a
	# wrong page model), and a failed trigger counts as PASS only if it holds (by count, and by the
	# counters if they exist).
	free_count=$((md_len - expect_used + 1))
	if ((counters)); then
		c1=$(f7_used)
		f7_cnt_check "delete-lvol-subtracts-1" $((c0 - 1)) "$c1"
		f7_cnt_check "used==total-1-before-trigger" $((total - 1)) "$c1"
		free_cnt=$((total - c1))
	fi
	free_ok=0
	if ((free_count == 1)) && [[ -z $free_cnt || $free_cnt == 1 ]]; then
		free_ok=1
	fi
	echo "F7: free md pages before the trigger: $free_count by count${free_cnt:+, $free_cnt by the counters} (the trap needs exactly 1)"
	fc_before=$(dnv_lvs_field "$F7_LVS" free_clusters)

	# ---- 5. trigger: a write into range E+1
	trig=$((e + 1))
	trig_log=$DNV_CN_LOG
	t0=$SECONDS
	f7_write "$trig" "$trig"
	trig_secs=$((SECONDS - t0))
	trig_rc=$f7_rc trig_err=$f7_err
	echo "F7: TRIGGER write at range $trig (byte offset $((trig * F7_RANGE))): dd exit=$trig_rc after ${trig_secs}s" \
		"stderr: ${trig_err:-<none>}"
	if ((trig_rc == 0)); then
		trig_pre=$(f7_check "$trig" "$trig")
		echo "F7: trigger range read back before the kill: $trig_pre"
	fi
	# a CN that crashed (e.g. an assert) also fails the write; that is not the fixed behaviour
	cn_ok=no
	if dnv_cn_alive && cn_rpc bdev_lvol_get_lvstores -l "$F7_LVS" > "$DNV_DIR/lvs_after.json" 2>&1; then
		cn_ok=yes
		cat "$DNV_DIR/lvs_after.json"
		fc_after=$(jq -r '.[0].free_clusters' "$DNV_DIR/lvs_after.json")
		echo "F7: free_clusters before/after the trigger: $fc_before/$fc_after"
		if ((counters)); then
			echo "F7/F12: used_md_pages after the trigger: $(f7_used) (total $total)"
		fi
	else
		echo "F7: the CN is dead or does not answer after the trigger write"
	fi
	echo "F7: CN log lines about errors so far:"
	grep -iE 'error|fail|ENOSPC|ENOMEM|no space|md page|assert' "$trig_log" | tail -n 20 || true

	# ---- 6. crash
	dnv_kill_cn
	dnv_host_disconnect
	echo "F7: on-disk state after kill -9:"
	out=$(bsinspect super --img "$img" 2>&1) || true
	echo "F7: super: clean=$(f7_kv clean "$out")"
	chain_out=$(bsinspect chain --img "$img" --name L 2>&1) || true
	echo "F7: bsinspect chain --name L: chain=$(f7_kv chain "$chain_out") extent_pages_count=$(f7_kv extent_pages_count "$chain_out")" \
		"(ranges 0..E = $((e + 1)) if the trigger's extent page is not referenced)"
	out=$(bsinspect find --img "$img" --name f0002 2>&1) || true
	p_f2=$(f7_kv page "$out")
	if [[ $p_f2 =~ ^[0-9]+$ ]] && ((p_f2 > 0)); then
		p_trig=$((p_f2 - 1))
		out=$(bsinspect page --img "$img" --page "$p_trig" 2>&1) || true
		echo "F7: md page $p_trig (f0001's old root page, where the trigger's extent page should be):" \
			"$(tr '\n' ' ' <<< "$out")"
		if grep -qE "(^|,)$p_trig(,|$)" <<< "$(f7_kv extent_pages "$chain_out")"; then
			echo "F7: L's chain references md page $p_trig"
		else
			echo "F7: L's chain does NOT reference md page $p_trig"
		fi
	fi

	# ---- 7. restart, recovery, read back
	dnv_start_cn
	dnv_cn_aio aio7 - "$img"
	if ! dnv_examine aio7; then
		echo "F7: bdev_examine / bdev_wait_for_examine failed after the crash"
	fi
	if ! dnv_lvs_exists "$F7_LVS"; then
		dnv_result acked_writes_durable FAIL "store not loaded after kill -9 + restart (trigger dd $trig_rc)"
		return 0
	fi
	if dnv_cn_log_has "Performing recovery on blobstore"; then
		recovered=yes
	else
		recovered=no
	fi
	echo "F7: recovery ran: $recovered; 'Recover: blob' lines: $(grep -c 'Recover: blob' "$DNV_CN_LOG" || true)"
	cn_rpc bdev_lvol_get_lvstores -l "$F7_LVS"
	echo "F7: lvols after recovery: $(cn_rpc bdev_lvol_get_lvols -l "$F7_LVS" | jq length)"
	if ! cn_rpc bdev_get_bdevs -b "$F7_LVS/L" > /dev/null; then
		dnv_result acked_writes_durable FAIL "lvol L is missing after kill -9 + recovery (trigger dd $trig_rc, recovery=$recovered)"
		return 0
	fi
	dnv_export "$F7_LVS/L"
	dnv_host_connect

	xtrace_disable
	for ((r = 0; r <= e; r++)); do
		st=$(f7_check "$r" "$r")
		if [[ $st != ok ]]; then
			lost_n=$((lost_n + 1))
			if ((lost_n <= 10)); then
				lost+="$r:$st "
			fi
		fi
	done
	xtrace_restore
	trig_post=$(f7_check "$trig" "$trig")
	echo "F7: after recovery: ranges 0..$e: $lost_n not reading back${lost:+ ($lost)}; trigger range $trig reads: $trig_post"
	dnv_unexport

	# ---- results
	if ((lost_n != 0)); then
		dnv_result acked_writes_durable FAIL "E=$e: $lost_n acknowledged write(s) in ranges 0..$e lost after kill -9 ($lost); trigger dd $trig_rc, reads $trig_post"
	elif ((trig_rc == 0)) && [[ $trig_post != ok ]]; then
		dnv_result acked_writes_durable FAIL "E=$e (auto $e_auto, F=$free_bytes): trigger write at range $trig acknowledged (dd 0, read before kill: $trig_pre) and lost after kill -9 + recovery (reads $trig_post; recovery=$recovered)"
	elif [[ $cn_ok != yes ]]; then
		dnv_result acked_writes_durable FAIL "E=$e: the CN died or stopped answering during the trigger write (dd $trig_rc after ${trig_secs}s: ${trig_err:-<none>}); see $trig_log"
	elif ((trig_rc == 124)); then
		dnv_result acked_writes_durable FAIL "E=$e: the trigger write at range $trig hung (no completion within 120 s); a fixed build fails it"
	elif ((trig_rc == 0)); then
		if ((e < e_auto)); then
			hint="E is below floor(F/8)=$e_auto, so the trigger's entry still fit in L's root page and no chain page was needed; use --extra >= $e_auto"
		else
			hint="try --extra $((e - 1)) / --extra $((e + 1))"
		fi
		dnv_result acked_writes_durable INCONCLUSIVE "E=$e (auto $e_auto, F=$free_bytes): trigger write at range $trig acknowledged and survived: boundary missed; $hint"
	elif ((free_ok == 0)); then
		dnv_result acked_writes_durable INCONCLUSIVE "E=$e: the trigger write failed (dd $trig_rc: $trig_err), but $free_count md page(s) were free before it by count${free_cnt:+ ($free_cnt by the counters)}, not exactly 1: it did not test the chain-growth trap"
	else
		dnv_result acked_writes_durable PASS "E=$e (auto $e_auto): trigger write at range $trig failed (dd $trig_rc: $trig_err), after recovery it reads $trig_post; ranges 0..$e intact"
	fi

	if ((counters)); then
		if [[ -z $F7_CNT_BAD ]]; then
			dnv_result md_counters PASS "total_md_pages=$total == md_len $md_len; +1 per lvol, +1 per new range, -1 per delete"
		else
			dnv_result md_counters FAIL "$F7_CNT_BAD"
		fi
	fi
}

run_test "dnv_md_exhaustion" md_exhaustion
dnv_finish
