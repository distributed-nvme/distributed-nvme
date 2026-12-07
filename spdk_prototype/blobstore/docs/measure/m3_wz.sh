#!/usr/bin/env bash
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
#  SPDX-License-Identifier: BSD-3-Clause
#
# M3 (plan 8.2): Write Zeroes cost. bdevperf, QD1, workload write_zeroes (sequential offsets, wrapping
# at the end of the bdev), sizes 1, 4 and 16 MiB, per base kind:
#   local-falloc          aio bdev with --fallocate in the bdevperf process (native: fallocate ZERO_RANGE)
#   tcp-falloc            the same kind of base in a DN process (core 5), exported over NVMe/TCP
#                         loopback and attached in bdevperf with bdev_nvme_attach_controller
#   local-nofalloc        aio without --fallocate, tested through a passthru bdev pt0 on top of it:
#                         the aio module does not support Write Zeroes, the bdev layer emulates it below
#                         the passthru (255-block zero-buffer children, up to 8 at a time, each split
#                         into 8 writes of <= 128 KiB: 9/33/129 aio writes per 1/4/16 MiB and up to
#                         about 64 in flight; see m_aio_args in mcommon.sh), as it does under a
#                         blobstore or an nvmf target. The passthru keeps bdevperf's
#                         latency histogram (the bdev layer's per-channel histogram of the bdev under
#                         test) to one entry per Write Zeroes; on the aio bdev itself the emulation's
#                         child IOs would be tallied too.
#   tcp-nofalloc          the DN exports an aio base without --fallocate. The target still advertises
#                         Write Zeroes (spdk_bdev_io_type_supported() is true for any writable bdev),
#                         so the command crosses the wire without data and the DN emulates it locally
# nofalloc images are written once before the runs (M3_PREFILL=1, default), so the emulation's
# writes are overwrites; falloc images stay sparse. Before every cell, m_settle (sync, FLUSH CACHE
# to the virtual disk, idle) keeps writeback of the previous cell or prefill out of the next one.
# M3_SIZES sets the order of the sizes (the caller rotates it between rounds).
#   micro                 m3_falloc_micro.py: the fallocate(ZERO_RANGE) syscall alone (no SPDK), on
#                         holes, unwritten extents and written extents. (A bdevperf run cannot keep to
#                         written extents: a native Write Zeroes takes about 1 us here, so a run covers
#                         the 4 GiB file hundreds of times per second and all but the first pass find
#                         unwritten extents.)
# Emulated NVMe directly is not possible: the VM has no NVMe disks.
#
# Usage (from the tree root, as root): test/lvol/dnv/measure/m3_wz.sh [T] [KIND...]
#   T = seconds per cell (default 15). Output: one "M3 ..." line per cell (wz_supported =
#   supported_io_types.write_zeroes, true for native and emulated alike; aio_fallocate = the base's
#   driver_specific.aio.fallocate, true = native), raw files in
#   /var/lib/dnvtest/logs/m3/<kind>/ (bdevperf log, perform_tests JSON, bdev JSON, iostat).

set -uo pipefail
testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../../..")
source "$testdir/mcommon.sh"

T=${1:-15}
shift || true
KINDS=("$@")
if ((${#KINDS[@]} == 0)); then
	KINDS=(micro local-falloc tcp-falloc local-nofalloc tcp-nofalloc)
fi
SIZES=(${M3_SIZES:-1048576 4194304 16777216})
IMG_SIZE=${M3_IMG_SIZE:-4G}
IMG_BYTES=$(numfmt --from=iec "$IMG_SIZE")

m_init m3
m_log "M3: T=$T s per cell, sizes ${SIZES[*]}, image $IMG_SIZE (sparse), kinds ${KINDS[*]}"

# m3_lat FILE: "p50 p99 p99.9" (us) from bdevperf's -l latency summary in FILE
m3_lat() {
	tr -d '\r' < "$1" | awk '
		/Latency summary/ { s = 1 }
		s && $2 == ":" {
			v = $3; sub(/us$/, "", v)
			if ($1 == "50.00000%") p50 = v
			if ($1 == "99.00000%") p99 = v
			if ($1 == "99.90000%") p999 = v
		}
		END { printf "%s %s %s\n", (p50 == "" ? "?" : p50), (p99 == "" ? "?" : p99), (p999 == "" ? "?" : p999) }'
}

m3_kind() {
	local kind=$1 where base out bp_pid bdev img wz oncs="n/a" sz t rc
	local io0 io1 dio0 dio1 blk0 blk1 mark iops mibps avg minl maxl runtime lat passes res status falloc
	where=${kind%%-*}
	base=${kind#*-}
	t=$T
	out=$M_LOG/$kind
	mkdir -p "$out"

	if [[ $where == tcp ]]; then
		M_DN_PREFILL=0
		[[ $base == nofalloc && ${M3_PREFILL:-1} == 1 ]] && M_DN_PREFILL=1
		m_start_dn 2 "$base" "$IMG_SIZE"
		img=$M_DN_IMG
		oncs=$(m_host_oncs nqn.2016-06.io.spdk:dn2 4422)
		m_log "$kind: kernel host sees the DN subsystem with $oncs"
	fi

	"$BDEVPERF" -z -r "$BP_SOCK" -m 0x10 -s 1024 -q 1 -o "${SIZES[0]}" -w write_zeroes -t "$t" -l \
		&> "$out/bdevperf.log" &
	bp_pid=$!
	M_PIDS+=("$bp_pid")
	m_waitsock "$bp_pid" "$BP_SOCK"

	if [[ $where == local ]]; then
		img=$M_WORK/m3-$kind.img
		m_mkimg "$img" "$IMG_SIZE"
		[[ $base == nofalloc && ${M3_PREFILL:-1} == 1 ]] && m_prefill "$img"
		# shellcheck disable=SC2046
		bp_rpc bdev_aio_create $(m_aio_args "$base" "$img" base0) > /dev/null || m_die "$kind: aio create"
		bp_rpc bdev_get_bdevs -b base0 > "$out/aio_bdev.json"
		bdev=base0
		if [[ $base == nofalloc ]]; then
			bp_rpc bdev_passthru_create -b base0 -p pt0 > /dev/null || m_die "$kind: passthru"
			bdev=pt0
		fi
	else
		m_attach "$BP_SOCK" 2
		bdev=DN2n1
		dn_rpc 2 bdev_get_bdevs -b dn2_base > "$out/dn_base_bdev.json"
	fi
	if [[ $where == tcp ]]; then
		falloc=$(jq -r '.[0].driver_specific.aio.fallocate' "$out/dn_base_bdev.json")
	else
		falloc=$(jq -r '.[0].driver_specific.aio.fallocate' "$out/aio_bdev.json")
	fi
	bp_rpc bdev_get_bdevs -b "$bdev" > "$out/bdev.json"
	wz=$(jq -r '.[0].supported_io_types.write_zeroes' "$out/bdev.json")
	m_log "$kind: bdev $bdev supported_io_types.write_zeroes=$wz (true for native and emulated), base aio fallocate=$falloc (true = native)"

	for sz in "${SIZES[@]}"; do
		m_settle "m3-$kind-$sz"
		io0=$(m_iostat "$BP_SOCK" "$bdev")
		dio0="- -"
		[[ $where == tcp ]] && dio0=$(m_iostat /var/tmp/dn2.sock dn2_base)
		[[ $where == local ]] && dio0=$(m_iostat "$BP_SOCK" base0)
		blk0=$(m_blocks "$img")
		mark=$(wc -l < "$out/bdevperf.log")
		rc=0
		python3 "$BDEVPERF_PY" -s "$BP_SOCK" -t $((t + 60)) perform_tests -q 1 -o "$sz" -w write_zeroes -t "$t" \
			> "$out/res-$sz.json" 2>&1 || rc=$?
		sleep 0.2
		io1=$(m_iostat "$BP_SOCK" "$bdev")
		dio1="- -"
		[[ $where == tcp ]] && dio1=$(m_iostat /var/tmp/dn2.sock dn2_base)
		[[ $where == local ]] && dio1=$(m_iostat "$BP_SOCK" base0)
		blk1=$(m_blocks "$img")
		tail -n +$((mark + 1)) "$out/bdevperf.log" > "$out/log-$sz.txt"
		echo "iostat $bdev (bdev under test) before: $io0 after: $io1; base (dn2_base or local base0) before: $dio0 after: $dio1; file bytes before: $blk0 after: $blk1" \
			> "$out/iostat-$sz.txt"
		if ((rc != 0)) || ! res=$(jq -c '.results[0]' "$out/res-$sz.json" 2> /dev/null) || [[ $res == null ]]; then
			echo "M3 kind=$kind size=$sz FAILED rc=$rc $(tr '\n' ' ' < "$out/res-$sz.json" | cut -c1-300)"
			continue
		fi
		read -r status runtime iops mibps avg minl maxl < <(jq -r '"\(.status) \(.runtime) \(.iops) \(.mibps) \(.avg_latency_us) \(.min_latency_us) \(.max_latency_us)"' <<< "$res")
		lat=$(m3_lat "$out/log-$sz.txt")
		passes=$(awk -v i="$iops" -v r="$runtime" -v s="$sz" -v b="$IMG_BYTES" 'BEGIN { printf "%.2f", i * r * s / b }')
		echo "M3 kind=$kind size=$sz t=$t status=$status runtime=$runtime wz_supported=$wz aio_fallocate=$falloc host_view=${oncs// /,} iops=$iops mibps=$mibps avg_us=$avg min_us=$minl max_us=$maxl p50_p99_p999_us=${lat// /,} passes=$passes bdev_writes_before_after=${io0// /:},${io1// /:} base_writes_before_after=${dio0// /:},${dio1// /:} file_bytes_before_after=$blk0,$blk1"
	done
	m_stop_pid "$bp_pid"
	if [[ $where == tcp ]]; then
		m_stop_pid "$M_DN_PID"
	fi
	rm -f "$img"
}

for kind in "${KINDS[@]}"; do
	case $kind in
		micro)
			mkdir -p "$M_LOG/micro"
			m_settle m3-micro
			python3 "$testdir/m3_falloc_micro.py" "$M_WORK/micro.img" "$M_LOG/micro/micro.json" ||
				echo "M3-MICRO FAILED rc=$?"
			;;
		local-falloc | tcp-falloc | local-nofalloc | tcp-nofalloc)
			m3_kind "$kind"
			;;
		*) m_die "unknown kind $kind" ;;
	esac
done
m_log "M3 done"
