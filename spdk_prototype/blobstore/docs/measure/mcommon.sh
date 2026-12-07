# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
#  SPDX-License-Identifier: BSD-3-Clause
#
# Shared helpers for the dnv measurement scripts M2 and M3 (plan 8.2). Self-contained on purpose:
# it does not source autotest_common.sh (no xtrace, no ERR trap) or test/lvol/dnv/common.sh, so the
# measured loops are not slowed down by tracing. Topology follows plan 3.5:
#   CN  spdk_tgt -m 0xF  (cores 0-3) /var/tmp/cn.sock  -s 2048, NVMe/TCP 127.0.0.1:4420
#   DNn spdk_tgt -m 0x10<<(n-1)       /var/tmp/dnN.sock -s 1024, NVMe/TCP 127.0.0.1:(4420+n)
#   bdevperf -m 0x10 (core 4)         /var/tmp/bp.sock  -s 1024 (M3; then the DN is DN2, core 5)
#   host tools (fio, nvme-cli) on core 7.
# Every spdk_tgt starts with --wait-for-rpc and --no-pci, turns auto-examine off, applies options,
# then starts the framework. Run as root from the tree root (run.sh does this).
#
# Caller sets: rootdir (tree root), then calls m_init <name>.

rpc_py="$rootdir/scripts/rpc.py"
SPDK_TGT="$rootdir/build/bin/spdk_tgt"
BDEVPERF="$rootdir/build/examples/bdevperf"
BDEVPERF_PY="$rootdir/examples/bdev/bdevperf/bdevperf.py"

CN_SOCK=/var/tmp/cn.sock
CN_NQN=nqn.2016-06.io.spdk:cn
CN_PORT=4420
BP_SOCK=/var/tmp/bp.sock
HOST_CPU=${HOST_CPU:-7}

declare -ga M_PIDS=()
M_LABEL="VM-only, emulated devices, prototype"

m_log() { echo "m: $(date +%H:%M:%S.%N | cut -c1-12) $*"; }
m_die() {
	echo "M-ERROR $*" >&2
	echo "M-ERROR $*"
	exit 1
}

m_init() {
	M_NAME=${1:?name}
	M_WORK=/var/lib/dnvtest/$M_NAME
	M_LOG=/var/lib/dnvtest/logs/$M_NAME
	rm -rf "$M_WORK"
	mkdir -p "$M_WORK" "$M_LOG"
	trap 'm_cleanup' EXIT
	modprobe nvme-tcp 2> /dev/null || true
	export LC_ALL=C
	m_env > "$M_LOG/env.txt" 2>&1
	cat "$M_LOG/env.txt"
}

m_env() {
	echo "label: $M_LABEL"
	echo "date: $(date -Is)"
	echo "tree: $rootdir"
	echo "DNV_SOURCE: $(cat "$rootdir/DNV_SOURCE" 2> /dev/null)"
	echo "CONFIG_DEBUG: $(grep '^CONFIG_DEBUG=' "$rootdir/mk/config.mk" 2> /dev/null || grep '^CONFIG_DEBUG' "$rootdir/CONFIG" | head -1)"
	echo "kernel: $(uname -r)"
	echo "nproc: $(nproc)"
	echo "cpu: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-)"
	echo "mem: $(grep MemTotal /proc/meminfo)"
	echo "hugepages: $(cat /proc/sys/vm/nr_hugepages) x $(grep Hugepagesize /proc/meminfo | awk '{print $2 $3}')"
	echo "fio: $(fio --version 2> /dev/null)"
	echo "nvme-cli: $(nvme version 2> /dev/null | head -1)"
	echo "work fs: $(findmnt -no SOURCE,FSTYPE,OPTIONS -T /var/lib/dnvtest)"
	echo "disk: $(lsblk -dno NAME,MODEL,SIZE,ROTA /dev/sda 2> /dev/null)"
	echo "disk queue_depth: $(cat /sys/block/sda/device/queue_depth 2> /dev/null)"
	echo "disk nr_requests: $(cat /sys/block/sda/queue/nr_requests 2> /dev/null)"
	echo "disk scheduler: $(cat /sys/block/sda/queue/scheduler 2> /dev/null)"
	echo "disk write_cache: $(cat /sys/block/sda/queue/write_cache 2> /dev/null)"
	echo "disk controller: $(lspci 2> /dev/null | grep -i -E 'ide|sata|scsi|nvme|storage' | tr '\n' ';')"
	echo "vm dirty settings: ratio=$(cat /proc/sys/vm/dirty_ratio) background_ratio=$(cat /proc/sys/vm/dirty_background_ratio) expire_cs=$(cat /proc/sys/vm/dirty_expire_centisecs)"
	echo "settle: M_SETTLE=${M_SETTLE:-1} idle=${M_SETTLE_IDLE:-2}s (sync, then fsync of /dev/sda = FLUSH CACHE to the virtual disk, then wait for Dirty+Writeback < 4 MiB, then idle)"
	echo "loadavg: $(cat /proc/loadavg)"
}

# m_settle WHAT: isolate a measured phase from writeback left over by the previous one.
# sync (guest page cache and ext4 journal), then fsync of the block device /dev/sda, which sends a
# FLUSH CACHE to the IDE virtual disk; QEMU (cache mode default = writeback) answers it with an
# fdatasync of the qcow2 on the host, so host page-cache data of earlier phases is written back
# before the next phase starts. Then wait until guest Dirty+Writeback is below 4 MiB (30 s cap) and
# idle M_SETTLE_IDLE seconds. Prints one "SETTLE" line with the flush time (a large flush time = a
# lot of earlier data was still in the host cache). M_SETTLE=0 disables it.
m_settle() {
	local what=${1:-?} t0 t1 t2 d=0 w=0 i idle=${M_SETTLE_IDLE:-2}
	[[ ${M_SETTLE:-1} == 1 ]] || return 0
	t0=$(date +%s%N)
	sync
	t1=$(date +%s%N)
	sync /dev/sda 2> /dev/null || true
	t2=$(date +%s%N)
	for ((i = 0; i < 300; i++)); do
		read -r d w < <(awk '/^Dirty:/ { d = $2 } /^Writeback:/ { w = $2 } END { print d + 0, w + 0 }' /proc/meminfo)
		((d + w < 4096)) && break
		sleep 0.1
	done
	sleep "$idle"
	echo "SETTLE what=$what sync_s=$(awk -v a="$t0" -v b="$t1" 'BEGIN { printf "%.3f", (b - a) / 1e9 }') flush_s=$(awk -v a="$t1" -v b="$t2" 'BEGIN { printf "%.3f", (b - a) / 1e9 }') dirty_kb=$d writeback_kb=$w idle_s=$idle"
}

# kill everything this script started; disconnect the host; remove the work dir (M_KEEP=1 keeps it)
m_cleanup() {
	local p
	nvme disconnect-all &> /dev/null || true
	for p in "${M_PIDS[@]}"; do
		kill -9 "$p" &> /dev/null || true
	done
	for p in "${M_PIDS[@]}"; do
		wait "$p" &> /dev/null || true
	done
	M_PIDS=()
	rm -f "$CN_SOCK" "$BP_SOCK" /var/tmp/dn[123].sock
	if [[ ${M_KEEP:-0} != 1 && -n ${M_WORK:-} ]]; then
		rm -rf "$M_WORK"
	fi
	return 0
}

# stop a process started by this script (SIGTERM, then SIGKILL after 15 s)
m_stop_pid() {
	local pid=$1 i
	kill -TERM "$pid" &> /dev/null || return 0
	for ((i = 0; i < 150; i++)); do
		kill -0 "$pid" &> /dev/null || break
		sleep 0.1
	done
	kill -9 "$pid" &> /dev/null || true
	wait "$pid" &> /dev/null || true
}

rpc() {
	local sock=$1
	shift
	"$rpc_py" -s "$sock" "$@"
}
cn_rpc() { rpc "$CN_SOCK" "$@"; }
dn_rpc() {
	local n=$1
	shift
	rpc "/var/tmp/dn$n.sock" "$@"
}
bp_rpc() { rpc "$BP_SOCK" "$@"; }

# m_waitsock PID SOCK: wait until the process answers rpc_get_methods (100 s)
m_waitsock() {
	local pid=$1 sock=$2 i
	for ((i = 0; i < 200; i++)); do
		kill -0 "$pid" &> /dev/null || m_die "process $pid died before listening on $sock"
		if [[ -S $sock ]] && "$rpc_py" -s "$sock" -t 2 rpc_get_methods &> /dev/null; then
			return 0
		fi
		sleep 0.5
	done
	m_die "process $pid does not answer on $sock"
}

# m_start_tgt NAME MASK SOCK MEM [bdev_lvol_set_options args...]
# Starts spdk_tgt with --wait-for-rpc, auto-examine off, optional lvol options, framework start.
# Sets M_TGT_PID.
m_start_tgt() {
	local name=$1 mask=$2 sock=$3 mem=$4
	shift 4
	"$SPDK_TGT" -m "$mask" -r "$sock" -s "$mem" --no-pci --wait-for-rpc &>> "$M_LOG/$name.log" &
	M_TGT_PID=$!
	M_PIDS+=("$M_TGT_PID")
	m_waitsock "$M_TGT_PID" "$sock"
	rpc "$sock" bdev_set_options --no-auto-examine || m_die "$name: bdev_set_options"
	if (($# > 0)); then
		rpc "$sock" bdev_lvol_set_options "$@" || m_die "$name: bdev_lvol_set_options $*"
	fi
	rpc "$sock" framework_start_init || m_die "$name: framework_start_init"
	rpc "$sock" framework_wait_init || m_die "$name: framework_wait_init"
	m_log "$name started (pid $M_TGT_PID, mask $mask, sock $sock)"
}

# m_aio_args KIND FILE NAME: bdev_aio_create arguments for an aio base on FILE
#   falloc   : --fallocate (unmap = PUNCH_HOLE, Write Zeroes = fallocate ZERO_RANGE, native)
#   nofalloc : no --fallocate. The aio module does not support Write Zeroes, but
#              spdk_bdev_io_type_supported() still answers true for it, because the bdev layer
#              emulates it with writes from its 1 MiB zero buffer. So bdev_get_bdevs shows
#              write_zeroes=true and an nvmf target exporting this bdev advertises Write Zeroes
#              (ONCS bit 3) and executes each Write Zeroes command by writing zeros locally.
#              Emulation in lib/bdev/bdev.c (aio, 4 KiB blocks, buf alignment 4096):
#                max_write_zeroes = bdev_get_max_write(ZERO_BUFFER_SIZE) = (1 MiB - 4095) / 4 KiB
#                  = 255 blocks, so a Write Zeroes splits into 255-block children plus a remainder
#                  (1 MiB -> 255 + 1 blocks: one extra 4 KiB write per 255 blocks), at most 8
#                  children at a time (SPDK_BDEV_MAX_CHILDREN_UNMAP_WRITE_ZEROES_REQS);
#                each 255-block zero-buffer write splits again at max_rw_size
#                  = (132 KiB iobuf - 4095) / 4 KiB = 32 blocks into 8 writes of <= 128 KiB.
#              So 1/4/16 MiB = 9/33/129 aio writes, and up to about 64 writes are in flight on
#              the file even when the Write Zeroes queue depth is 1. Native vs emulated is shown by
#              byte counters (bytes_written of the base; bdev iostat does not count Write Zeroes
#              themselves) and by driver_specific.aio.fallocate.
m_aio_args() {
	local kind=$1 file=$2 name=$3
	case $kind in
		falloc) echo "$file $name 4096 --fallocate" ;;
		nofalloc) echo "$file $name 4096" ;;
		*) m_die "bad base kind $kind" ;;
	esac
}

# m_mkimg FILE SIZE: a fresh sparse file (truncate; every block is a hole)
m_mkimg() {
	rm -f "$1"
	truncate -s "$2" "$1" || m_die "truncate $1"
}

# m_prefill FILE: write the whole file once (zeros as data, O_DIRECT), so that later writes are
# overwrites of allocated blocks (no ext4 block allocation, no qcow2 growth on the host)
m_prefill() {
	local t0=$SECONDS bytes
	bytes=$(stat -c %s "$1")
	dd if=/dev/zero of="$1" bs=16M count=$((bytes / 16777216)) oflag=direct conv=notrunc status=none ||
		m_die "prefill $1"
	m_log "prefilled $1 ($bytes bytes) in $((SECONDS - t0)) s"
}

# m_start_dn N KIND SIZE: DN N (core 3+N) with an aio base dnN_base on a fresh sparse file
# (M_DN_PREFILL=1: written once with zeros; M_DN_PREALLOC=1: fallocate -l, all unwritten extents),
# exported as namespace 1 of nqn.2016-06.io.spdk:dnN on 127.0.0.1:(4420+N). Sets M_DN_IMG, M_DN_PID.
m_start_dn() {
	local n=$1 kind=$2 size=$3 mask nqn sock
	nqn=nqn.2016-06.io.spdk:dn$n
	sock=/var/tmp/dn$n.sock
	mask=$(printf '0x%x' $((0x10 << (n - 1))))
	M_DN_IMG=$M_WORK/dn$n-$kind.img
	m_mkimg "$M_DN_IMG" "$size"
	if [[ ${M_DN_PREFILL:-0} == 1 ]]; then
		m_prefill "$M_DN_IMG"
	elif [[ ${M_DN_PREALLOC:-0} == 1 ]]; then
		# every block of the file becomes an unwritten extent (metadata only, reads as zeros)
		fallocate -l "$size" "$M_DN_IMG" || m_die "fallocate $M_DN_IMG"
		m_log "preallocated $M_DN_IMG ($(m_blocks "$M_DN_IMG") bytes, unwritten extents)"
	fi
	m_start_tgt "dn$n" "$mask" "$sock" 1024
	M_DN_PID=$M_TGT_PID
	# shellcheck disable=SC2046
	dn_rpc "$n" bdev_aio_create $(m_aio_args "$kind" "$M_DN_IMG" "dn${n}_base") || m_die "dn$n: bdev_aio_create"
	dn_rpc "$n" nvmf_create_transport -t TCP || m_die "dn$n: transport"
	dn_rpc "$n" nvmf_create_subsystem "$nqn" -a -s "DNVDN000000000$n" || m_die "dn$n: subsystem"
	dn_rpc "$n" nvmf_subsystem_add_ns "$nqn" "dn${n}_base" || m_die "dn$n: add_ns"
	dn_rpc "$n" nvmf_subsystem_add_listener "$nqn" -t tcp -a 127.0.0.1 -s $((4420 + n)) -f ipv4 ||
		m_die "dn$n: listener"
	m_log "dn$n: base $kind $size on $M_DN_IMG, exported on 127.0.0.1:$((4420 + n))"
}

# m_attach SOCK N: attach DN N's namespace in the process on SOCK as bdev DN<N>n1
m_attach() {
	local sock=$1 n=$2
	rpc "$sock" bdev_nvme_attach_controller -b "DN$n" -t tcp -a 127.0.0.1 -s $((4420 + n)) -f ipv4 \
		-n "nqn.2016-06.io.spdk:dn$n" > /dev/null || m_die "attach DN$n on $sock"
}

# m_bdev_wz SOCK BDEV: supported_io_types.write_zeroes of the bdev. True for native AND emulated
# Write Zeroes (see m_aio_args), so it is printed as wz_supported, never as "native".
m_bdev_wz() { rpc "$1" bdev_get_bdevs -b "$2" | jq -r '.[0].supported_io_types.write_zeroes'; }

# m_aio_falloc SOCK BDEV: driver_specific.aio.fallocate of an aio bdev (true = native Write Zeroes)
m_aio_falloc() { rpc "$1" bdev_get_bdevs -b "$2" | jq -r '.[0].driver_specific.aio.fallocate'; }

# m_iostat SOCK BDEV: "num_write_ops bytes_written" of the bdev
m_iostat() { rpc "$1" bdev_get_iostat --names "$2" | jq -r '.bdevs[0] | "\(.num_write_ops) \(.bytes_written)"'; }

# m_blocks FILE: allocated bytes of the file (st_blocks * 512)
m_blocks() { echo $(($(stat -c %b "$1") * 512)); }

# m_host_oncs NQN PORT: connect the kernel host to a subsystem, print "oncs=<n> wzbit=<0|1>",
# disconnect. Used to show what a target advertises to an NVMe/TCP initiator.
m_host_oncs() {
	local nqn=$1 port=$2 dev oncs i
	nvme connect -t tcp -a 127.0.0.1 -s "$port" -n "$nqn" &> /dev/null || {
		echo "oncs=? (connect failed)"
		return 0
	}
	for ((i = 0; i < 50; i++)); do
		dev=$(m_host_dev "$nqn" 1) && break
		sleep 0.1
	done
	oncs=$(nvme id-ctrl "${dev:-/dev/null}" -o json 2> /dev/null | jq -r '.oncs' 2> /dev/null)
	nvme disconnect -n "$nqn" &> /dev/null || true
	if [[ $oncs =~ ^[0-9]+$ ]]; then
		echo "oncs=$oncs wzbit=$(((oncs >> 3) & 1))"
	else
		echo "oncs=? dev=${dev:-none}"
	fi
}

# m_host_dev NQN NSID: /dev/nvmeXnY of namespace NSID of a connected subsystem
m_host_dev() {
	local nqn=$1 nsid=$2 s d b id
	for s in /sys/class/nvme-subsystem/nvme-subsys*; do
		[[ -r $s/subsysnqn ]] && grep -qx "$nqn" "$s/subsysnqn" || continue
		for d in "$s"/nvme*n*; do
			[[ -e $d ]] || continue
			b=$(basename "$d")
			[[ -b /dev/$b ]] || continue
			id=$(cat "/sys/block/$b/nsid" 2> /dev/null || echo "${b##*n}")
			if [[ $id == "$nsid" ]]; then
				echo "/dev/$b"
				return 0
			fi
		done
	done
	return 1
}

# m_host_connect NQN PORT NNS: connect and wait until NNS namespaces have block devices
m_host_connect() {
	local nqn=$1 port=$2 nns=$3 i k ok
	nvme connect -t tcp -a 127.0.0.1 -s "$port" -n "$nqn" --ctrl-loss-tmo=1 --reconnect-delay=1 > /dev/null ||
		m_die "nvme connect $nqn"
	for ((i = 0; i < 100; i++)); do
		ok=1
		for ((k = 1; k <= nns; k++)); do
			m_host_dev "$nqn" "$k" > /dev/null || ok=0
		done
		((ok)) && break
		sleep 0.1
	done
	((ok)) || m_die "namespaces of $nqn did not appear"
	udevadm settle -t 10 2> /dev/null || true
	sleep 0.5
}
