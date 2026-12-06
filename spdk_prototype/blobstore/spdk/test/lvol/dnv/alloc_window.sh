#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F2 (D2, fixed by patch 3 = Gerrit 29556): the second write into a cluster whose allocation is in
# flight.
#
# Stock v26.09 publishes a new cluster in the blob's in-memory map (blob_insert_cluster_msg) before
# it writes the extent page that records it. A second write to that cluster, from any thread, sees
# the cluster allocated, goes straight to the base and is acknowledged although the mapping is not
# on disk. After a crash the cluster is unmapped and the acknowledged write reads back as zeros.
#
# DN1 (aio 4 GiB) -> CN: DN1n1 -> EE_DN1n1 (error bdev) -> store lvs2 (1 MiB clusters) -> thin lvol
# lv (1 GiB) -> kernel host.
#  1. write P0 at offset 0 (allocates cluster 0 and the extent page of range 0, marks the store dirty)
#  2. bdev_error_inject_error EE_DN1n1 write pending -n 1: the next base WRITE is held
#  3. write A at 1 MiB (cluster 1) in the background: its extent-page write is the held IO
#  4. write B at 1 MiB + 4 KiB in the background; wait up to 3 s
#  5. kill -9 the CN; wait for the dd's
#  6. restart the CN, load the store from DN1n1 (unclean), export, reconnect
#  7. every write acknowledged (dd status 0) must read back its pattern; P0 too. A B that fails
#     while A is held is not the fix either (FAIL)
# PASS = fixed behaviour. Stock: B is acknowledged while A is held, and reads back zeros (FAIL).
# INCONCLUSIVE = the setup did not hold A's extent-page write (the test is invalid, see the plan).
#
# The CN runs with bdev tracepoints on (-e bdev) so the held IO can be identified after the kill:
# its LBA must be an md page that holds the extent page of range 0.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

dnv_init alloc_window

AW_CLUSTER=1048576
AW_OFF_A=$AW_CLUSTER
AW_OFF_B=$((AW_CLUSTER + 4096))
declare -gA AW_PID=()

# aw_now: seconds since the epoch, with ns
aw_now() { date +%s.%N; }

# aw_bg_write NAME PATFILE BYTE_OFFSET: one 4 KiB direct write in the background. When dd exits,
# $DNV_DIR/NAME.rc holds "<exit status> <start> <end>" and NAME.err its stderr.
aw_bg_write() {
	local name=$1 pat=$2 off=$3
	rm -f "$DNV_DIR/$name.rc" "$DNV_DIR/$name.err"
	(
		trap - ERR
		set +e
		t0=$(aw_now)
		dd if="$pat" of="$DNV_DEV" bs=4096 count=1 seek=$((off / 4096)) oflag=direct conv=notrunc \
			status=none 2> "$DNV_DIR/$name.err"
		rc=$?
		echo "$rc $t0 $(aw_now)" > "$DNV_DIR/$name.rc.tmp"
		mv "$DNV_DIR/$name.rc.tmp" "$DNV_DIR/$name.rc"
	) &
	AW_PID[$name]=$!
}

aw_done() { [[ -e $DNV_DIR/$1.rc ]]; }
aw_rc() { cut -d' ' -f1 "$DNV_DIR/$1.rc"; }
aw_end() { cut -d' ' -f3 "$DNV_DIR/$1.rc"; }
aw_err() { tr '\n' ' ' < "$DNV_DIR/$1.err" 2> /dev/null || true; }

# aw_wait_done NAME TENTHS: wait up to TENTHS/10 s for NAME's dd to exit
aw_wait_done() {
	local i
	for ((i = 0; i < $2; i++)); do
		aw_done "$1" && return 0
		sleep 0.1
	done
	aw_done "$1"
}

aw_iostat() {
	echo "aw: iostat ($1):"
	cn_rpc bdev_get_iostat --names "EE_DN1n1,DN1n1" \
		| jq -c '.bdevs[] | {name, num_write_ops, bytes_written, num_read_ops, num_unmap_ops}'
}

aw_lv_alloc() { cn_rpc bdev_lvol_get_lvols -l lvs2 | jq -r '.[] | select(.name == "lv") | .num_allocated_clusters'; }

# aw_inspect TRACE_JSON IMAGE PB_FILE LVOL_BDEV: decode the CN's bdev trace after the kill. Lists the
# host writes to the lvol bdev (with the core, i.e. the blobstore channel, each ran on) and every IO
# submitted to EE_DN1n1 (type 2 = write), the IOs that never completed (the held one), and reads
# the on-disk content of the held LBA (an md page: extent page?) and of B's physical LBA.
# Machine-readable lines start with AW-.
aw_inspect() {
	python3 - "$@" << 'PY'
import json, mmap, os, struct, sys

trace, img, pb_file, lvol_bdev = sys.argv[1:5]
BDEV = "EE_DN1n1"
BLK = 4096

def rd(off, n=4096):
    fd = os.open(img, os.O_RDONLY | os.O_DIRECT)
    try:
        m = mmap.mmap(-1, n)
        os.preadv(fd, [m], off)
        return bytes(m)
    finally:
        os.close(fd)

sb = rd(0)
sig = sb[0:8]
clean, = struct.unpack_from("<I", sb, 16)
cluster_sz, = struct.unpack_from("<I", sb, 28)
md_start, md_len = struct.unpack_from("<II", sb, 48)
md_page_size, = struct.unpack_from("<I", sb, 92)
md_page_size = md_page_size or 4096
print(f"aw: super block sig={sig!r} clean={clean} cluster_size={cluster_sz} md_start={md_start} "
      f"md_len={md_len} md_page_size={md_page_size}")
md_lo = md_start * md_page_size // BLK
md_hi = (md_start + md_len) * md_page_size // BLK

d = json.load(open(trace))
names = {t["id"]: t["name"] for t in d["tpoints"]}
rate = d.get("tsc_rate", 1) or 1
ios, open_ios = [], {}
for e in d["entries"]:
    # the bdev layer registers its trace owners as "bdev_<name>"
    if e.get("owner") not in (BDEV, "bdev_" + BDEV):
        continue
    n = names.get(e["tpoint"], "?")
    v = e.get("object", {}).get("value")
    if n == "BDEV_IO_START":
        a = e.get("args", [])
        io = dict(tsc=e["tsc"], lcore=e["lcore"], type=a[0] if a else -1,
                  lba=a[2] if len(a) > 2 else -1, nblk=e.get("size", 0), done=False)
        ios.append(io)
        open_ios[v] = io
    elif n == "BDEV_IO_DONE":
        io = open_ios.pop(v, None)
        if io is not None:
            io["done"] = True
            io["done_tsc"] = e["tsc"]

if not ios:
    print("AW-TRACE none")
    sys.exit(0)
t0 = ios[0]["tsc"]
def ms(t):
    return (t - t0) * 1000.0 / rate

print(f"aw: {len(ios)} IOs submitted to {BDEV} (type 1=read 2=write 3=unmap 4=flush 9=write_zeroes); writes:")
for io in ios:
    if io["type"] != 2:
        continue
    where = "md" if md_lo <= io["lba"] < md_hi else ("data" if io["lba"] >= md_hi else "super/masks")
    state = f"done +{ms(io['done_tsc']) - ms(io['tsc']):.3f}ms" if io["done"] else "NEVER COMPLETED"
    print(f"aw:   t={ms(io['tsc']):12.3f}ms lcore={io['lcore']} lba={io['lba']} nblk={io['nblk']} ({where}) {state}")

held = [io for io in ios if not io["done"]]
print(f"AW-HELD-COUNT {len(held)}")

# host writes to the lvol bdev: which core (blobstore channel) each ran on, and whether it completed
lv_open = {}
print(f"aw: host writes to the lvol bdev {lvol_bdev} (offset in 4 KiB blocks: A=256, B=257):")
lv_ios = []
for e in d["entries"]:
    if e.get("owner") not in (lvol_bdev, "bdev_" + lvol_bdev):
        continue
    n = names.get(e["tpoint"], "?")
    v = e.get("object", {}).get("value")
    if n == "BDEV_IO_START" and e.get("args", [0])[0] == 2:
        io = dict(tsc=e["tsc"], lcore=e["lcore"], lba=e["args"][2], done=False)
        lv_ios.append(io)
        lv_open[v] = io
    elif n == "BDEV_IO_DONE":
        io = lv_open.pop(v, None)
        if io is not None:
            io["done"] = True
for io in lv_ios:
    print(f"AW-LVOL-WRITE offset={io['lba']} lcore={io['lcore']} t={ms(io['tsc']):.3f}ms "
          f"{'completed' if io['done'] else 'NEVER COMPLETED'}")
pb = open(pb_file, "rb").read()
for io in held:
    is_md = md_lo <= io["lba"] < md_hi
    desc_type = -1
    info = ""
    if io["nblk"] == 1:
        page = rd(io["lba"] * BLK)
        pid, = struct.unpack_from("<Q", page, 0)
        desc_type = page[16]
        if desc_type == 6:
            length, start = struct.unpack_from("<II", page, 17)
            nidx = max(0, (length - 4) // 4)
            idx = struct.unpack_from(f"<{min(nidx, 4)}I", page, 25)
            info = f"blob_id=0x{pid:x} extent_page start_cluster_idx={start} entries={nidx} first={list(idx)}"
        else:
            info = f"blob_id=0x{pid:x} first_descriptor_type={desc_type}"
    print(f"AW-HELD type={io['type']} lba={io['lba']} nblk={io['nblk']} lcore={io['lcore']} "
          f"md={int(is_md)} desc_type={desc_type} t={ms(io['tsc']):.3f}ms on_disk: {info}")
    # B: a completed 1-block data write submitted after the held IO
    for w in ios:
        if w["type"] == 2 and w["done"] and w["tsc"] > io["tsc"] and w["nblk"] == 1 \
                and not (md_lo <= w["lba"] < md_hi):
            got = rd(w["lba"] * BLK)
            print(f"AW-LATER-WRITE lba={w['lba']} lcore={w['lcore']} t={ms(w['tsc']):.3f}ms "
                  f"cluster={w['lba'] * BLK // cluster_sz} on_disk_matches_B={int(got == pb)}")
PY
}

alloc_window() {
	local p0 pa pb lvs_uuid lv_uuid trace_file="" trace_json held_count held_line="" held_lba later
	local -a tfiles
	local a_core b_core
	local a_rc="" b_rc="" a_before=0 b_before=0 t_a t_b t_kill
	local alloc_before alloc_held free_before free_held
	local ok=1 valid=1 detail="" i

	dnv_start_dn 1 aio:4G
	# bdev tracepoints: identify the held IO after the kill
	dnv_start_cn -e bdev
	dnv_cn_attach 1
	cn_rpc bdev_error_create DN1n1
	lvs_uuid=$(cn_rpc bdev_lvol_create_lvstore EE_DN1n1 lvs2 -c $AW_CLUSTER)
	lv_uuid=$(cn_rpc bdev_lvol_create -l lvs2 -t lv 1024)
	dnv_export lvs2/lv
	dnv_host_connect

	p0=$(dnv_mkpat p0)
	pa=$(dnv_mkpat a)
	pb=$(dnv_mkpat b)

	# 1. precondition: cluster 0 and the extent page of range 0 exist; the store is dirty
	dnv_write "$p0" 0
	sleep 0.5
	alloc_before=$(aw_lv_alloc)
	free_before=$(dnv_lvs_field lvs2 free_clusters)
	echo "aw: after P0: lv num_allocated_clusters=$alloc_before lvs free_clusters=$free_before"
	aw_iostat "before injection"

	# 2. hold the next WRITE that reaches the base
	cn_rpc bdev_error_inject_error EE_DN1n1 write pending -n 1

	# 3. write A into cluster 1: allocation, publish in memory, extent-page write (held)
	t_a=$(aw_now)
	aw_bg_write A "$pa" $AW_OFF_A
	sleep 1
	if aw_done A; then
		a_before=1
		echo "aw: A already finished after 1 s (rc=$(aw_rc A)): the held IO was not its extent-page write"
	else
		echo "aw: A still running after 1 s (held, as intended)"
	fi
	alloc_held=$(aw_lv_alloc)
	free_held=$(dnv_lvs_field lvs2 free_clusters)
	echo "aw: A in flight: lv num_allocated_clusters=$alloc_held (in-memory map) lvs free_clusters=$free_held"
	aw_iostat "A in flight"

	# 4. write B into the same cluster
	t_b=$(aw_now)
	aw_bg_write B "$pb" $AW_OFF_B
	if aw_wait_done B 30; then
		echo "aw: B finished within 3 s: rc=$(aw_rc B) after $(awk -v a="$t_b" -v b="$(aw_end B)" 'BEGIN{printf "%.3f", b-a}') s; stderr: $(aw_err B)"
	else
		echo "aw: B did not finish within 3 s (waits behind A)"
	fi
	aw_iostat "after B"
	echo "aw: CN log lines of note before the kill:"
	grep -E 'ERROR|error|bdev_error|blob' "$DNV_CN_LOG" | tail -n 20 || true

	# 5. crash the CN with A's extent-page write held
	# (nullglob is on: an unmatched glob gives an empty array)
	tfiles=(/dev/shm/*_trace.pid"$DNV_CN_PID")
	trace_file=${tfiles[0]:-}
	# which dd's had exited just before the kill (A must not have; B with an error must not have)
	if aw_done A; then
		a_before=1
	fi
	if aw_done B; then
		b_before=1
	fi
	t_kill=$(aw_now)
	dnv_kill_cn
	echo "aw: CN killed at +$(awk -v a="$t_a" -v b="$t_kill" 'BEGIN{printf "%.3f", b-a}') s after A was issued"
	aw_wait_done A 600 || true
	aw_wait_done B 600 || true
	for i in A B; do
		if aw_done $i; then
			echo "aw: dd $i exit status $(aw_rc $i), ended +$(awk -v a="$t_a" -v b="$(aw_end $i)" 'BEGIN{printf "%.3f", b-a}') s after A was issued; stderr: $(aw_err $i)"
		else
			echo "aw: dd $i still running 60 s after the kill"
			valid=0 detail+="dd-$i-hung-after-kill "
		fi
	done
	# A write is acknowledged if its dd exited 0, whenever it noticed: the host is disconnected
	# before the CN restarts, so only the killed CN can have completed it.
	if aw_done A; then
		a_rc=$(aw_rc A)
	fi
	if aw_done B; then
		b_rc=$(aw_rc B)
	fi
	dnv_host_disconnect

	# identify the held IO from the trace, and read the on-disk md page it targeted
	held_count=""
	if [[ -n $trace_file ]]; then
		trace_json=$DNV_LOGDIR/cn1_trace.json
		if "$rootdir/build/bin/spdk_trace" -j -f "$trace_file" > "$trace_json" 2> "$DNV_LOGDIR/spdk_trace.err"; then
			aw_inspect "$trace_json" "$(dnv_dn_img 1)" "$pb" "$lv_uuid" | tee "$DNV_DIR/inspect.txt" || true
			held_count=$(awk '/^AW-HELD-COUNT/ {print $2}' "$DNV_DIR/inspect.txt")
			held_line=$(grep -m1 '^AW-HELD ' "$DNV_DIR/inspect.txt" || true)
		else
			echo "aw: spdk_trace failed: $(cat "$DNV_LOGDIR/spdk_trace.err")"
		fi
		rm -f "$trace_file"
	else
		echo "aw: no trace file for the CN"
	fi

	# validity: A was held, and the held IO is an extent-page write (when the trace tells)
	if ((a_before)) || [[ $a_rc == 0 ]]; then
		valid=0 detail+="invalid:A-completed-while-injection-armed(rc=$a_rc) "
	fi
	# fixed behaviour: B waits behind A's allocation; failing it is not a fix either
	if ((b_before)) && [[ $b_rc != 0 ]]; then
		ok=0 detail+="B-failed-while-A-held(rc=$b_rc:$(aw_err B)) "
	fi
	if [[ -n $held_count ]]; then
		if [[ $held_count != 1 ]] || [[ $held_line != *" md=1 desc_type=6 "* ]]; then
			valid=0 detail+="invalid:held-io-not-an-extent-page-write($held_count:${held_line#AW-HELD }) "
		else
			held_lba=$(sed -n 's/^AW-HELD .* lba=\([0-9]*\) .*/\1/p' <<< "$held_line")
			detail+="held=extent-page-write@lba$held_lba "
		fi
		a_core=$(sed -n 's/^AW-LVOL-WRITE offset=256 lcore=\([0-9]*\) .*/\1/p' "$DNV_DIR/inspect.txt" | head -n 1)
		b_core=$(sed -n 's/^AW-LVOL-WRITE offset=257 lcore=\([0-9]*\) .*/\1/p' "$DNV_DIR/inspect.txt" | head -n 1)
		detail+="A@core${a_core:-?},B@core${b_core:-?} "
		later=$(grep -m1 '^AW-LATER-WRITE .*on_disk_matches_B=1' "$DNV_DIR/inspect.txt" || true)
		if [[ -n $later ]]; then
			detail+="B-data-on-disk@lba$(sed -n 's/^AW-LATER-WRITE lba=\([0-9]*\) .*/\1/p' <<< "$later") "
		fi
	else
		detail+="held-io-unidentified(no-trace) "
	fi

	# 6. restart, unclean load from DN1n1 without the error bdev
	dnv_start_cn
	dnv_cn_attach 1
	dnv_examine DN1n1
	if ! dnv_lvs_exists lvs2; then
		dnv_result alloc_window FAIL "store-not-loaded-after-restart $detail"
		return 0
	fi
	if [[ $(dnv_lvs_field lvs2 uuid) != "$lvs_uuid" ]]; then
		ok=0 detail+="uuid-changed "
	fi
	if dnv_cn_log_has "Performing recovery on blobstore"; then
		echo "aw: unclean load ran recovery (expected)"
	fi
	echo "aw: after reload: lv num_allocated_clusters=$(aw_lv_alloc) lvs free_clusters=$(dnv_lvs_field lvs2 free_clusters)"
	dnv_export lvs2/lv
	dnv_host_connect

	# 7. read back (reads only: a write would allocate cluster 1 again)
	if dnv_check "$p0" 0; then
		echo "aw: P0 reads back"
	else
		ok=0 detail+="P0-lost "
	fi
	if [[ $a_rc == 0 ]]; then
		if dnv_check "$pa" $AW_OFF_A; then
			echo "aw: A reads back"
		else
			ok=0 detail+="A-acked-but-lost "
		fi
	fi
	if [[ $b_rc == 0 ]]; then
		if dnv_check "$pb" $AW_OFF_B; then
			echo "aw: B reads back"
			detail+="B-acked-and-reads-back "
		else
			if ! dnv_read $AW_OFF_B "$DNV_DIR/b_after"; then
				detail+="B-acked(rc=0-while-A-held)-but-read-after-reload-fails "
			elif dnv_is_zero "$DNV_DIR/b_after"; then
				detail+="B-acked(rc=0-while-A-held)-but-reads-zeros-after-kill9+reload "
			else
				detail+="B-acked(rc=0-while-A-held)-but-reads-other-data-after-kill9+reload "
			fi
			ok=0
		fi
	else
		detail+="B-not-acked(rc=${b_rc:-none}) "
	fi
	dnv_unexport

	if ((!valid)); then
		dnv_result alloc_window INCONCLUSIVE "$detail"
	elif ((ok)); then
		dnv_result alloc_window PASS "$detail"
	else
		dnv_result alloc_window FAIL "$detail"
	fi
}

run_test "dnv_alloc_window" alloc_window
dnv_finish
