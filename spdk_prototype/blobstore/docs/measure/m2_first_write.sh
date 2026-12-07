#!/usr/bin/env bash
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
#  SPDX-License-Identifier: BSD-3-Clause
#
# M2 (plan 8.2): first-write latency with zero-on-allocate, from the kernel NVMe/TCP host on fresh
# thin lvols of a store on the CN, whose base is a DN aio bdev attached over NVMe/TCP (as in the dnv
# tests). One configuration = zoa<0|1>-c<cluster MiB>-<falloc|nofalloc>[-pre]:
#   zoa       bdev_lvol_set_options --no-zero-on-allocate / --zero-on-allocate on the CN (before
#             framework_start_init)
#   c         store cluster size, 1 or 4 MiB (bdev_lvol_create_lvstore -c, --clear-method none)
#   falloc    DN base = aio --fallocate: the DN target advertises Write Zeroes and executes it as
#             fallocate(ZERO_RANGE) (native, metadata only)
#   nofalloc  DN base = aio without --fallocate: the DN target still advertises Write Zeroes
#             (spdk_bdev_io_type_supported() is true for any writable bdev), so the CN sends one
#             Write Zeroes command without data per new cluster and the DN's bdev layer emulates it
#             by writing a cluster of zeros into the file (255-block zero-buffer children, each
#             split into 8 writes of <= 128 KiB; see m_aio_args in mcommon.sh)
#   (none)    the DN file is sparse (truncate): a first 4 KiB data write without zeroing lands in a
#             hole (ext4 block allocation); after a native zeroing it lands in an unwritten extent
#             (conversion); after an emulated zeroing it overwrites written zeros
#   -pre      control: the DN file is preallocated with fallocate -l (every block an unwritten
#             extent), so with and without zeroing the data write lands in an unwritten extent and
#             on - off isolates the zeroing step from the ext4 hole-vs-unwritten difference
# Per configuration (fresh DN, CN, store; fresh thin lvols exported as namespaces of the CN):
#   fw    lvA (M2_N clusters): fio 4 KiB writes, QD1, direct, rw=write:<cluster-4k>: M2_N writes,
#         each the first write into a never-written cluster;
#   ow    the same job again on lvA: 4 KiB overwrites into the now allocated clusters;
#   fw32  lvD (M2_N32 clusters, default M2_N): the same strided first-write job at QD32;
#   ow32  the same job again on lvD (QD32 overwrites; with ow it shows the QD1 vs QD32 ceiling of the
#         path without allocation);
#   fill  m2_fill.py: fio randwrite 4 KiB at QD1 (lvB) and QD32 (lvC), M2_FILL_MIB each, until every
#         cluster is allocated (polled on the CN). M2_FILL_MIB=0 skips the fills.
# fio writes per-IO latency logs (<phase>_lat.1.log, ns) next to its JSON, so exact percentiles and
# stalls can be computed on the desktop. Before every phase m_settle (sync, FLUSH CACHE to the
# virtual disk, wait, idle) keeps writeback of the previous phase out of the next one. The DN base's
# own iostat (dn1_base) is taken around fw and fw32: bytes written there show native (about 4 MiB:
# user data + metadata) vs emulated (plus a cluster of zeros per allocation) directly.
#
# Usage (tree root, root): test/lvol/dnv/measure/m2_first_write.sh [CONFIG...]   (default: the 8 sparse)
# Env: M2_N (default 512), M2_N32 (default M2_N), M2_FILL_MIB (default 2048, 0 = no fills),
#      M2_TAG (suffix of the log dir, default r1). Label: VM-only, emulated devices, prototype.

set -uo pipefail
testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../../..")
source "$testdir/mcommon.sh"

CONFIGS=("$@")
if ((${#CONFIGS[@]} == 0)); then
	CONFIGS=(zoa0-c1-falloc zoa1-c1-falloc zoa0-c1-nofalloc zoa1-c1-nofalloc
		zoa0-c4-falloc zoa1-c4-falloc zoa0-c4-nofalloc zoa1-c4-nofalloc)
fi
N=${M2_N:-512}
N32=${M2_N32:-$N}
FILL=${M2_FILL_MIB:-2048}
TAG=${M2_TAG:-r1}
MIB=1048576

m_init "m2-$TAG"
m_log "M2: N=$N (QD1) / N32=$N32 (QD32) first writes per config, fill lvols ${FILL} MiB, configs ${CONFIGS[*]}"

# m2_fio_seq DEV CLUSTER_BYTES NIOS QD OUT: NIOS 4 KiB writes at queue depth QD, one at the start
# of each cluster; per-IO latency log OUT minus .json + _lat.1.log (ns)
m2_fio_seq() {
	local dev=$1 c=$2 nios=$3 qd=$4 out=$5 rc=0
	fio --name=seq --filename="$dev" --ioengine=libaio --direct=1 --iodepth="$qd" --rw=write:$((c - 4096)) \
		--bs=4k --size=$((nios * c)) --number_ios="$nios" --lat_percentiles=1 --percentile_list=50:90:99:99.9 \
		--write_lat_log="${out%.json}" --log_avg_msec=0 \
		--cpus_allowed="$HOST_CPU" --output-format=json --output="$out" > /dev/null 2> "$out.err" || rc=$?
	rm -f "${out%.json}"_clat.*.log "${out%.json}"_slat.*.log
	return $rc
}

# m2_dn_iostat: "num_write_ops bytes_written" of the DN's base bdev dn1_base (DN side)
m2_dn_iostat() { m_iostat /var/tmp/dn1.sock dn1_base; }

# m2_fio_line JSON: "ios iops mean p50 p90 p99 p999 max" (latencies in us)
m2_fio_line() {
	jq -r '.jobs[0].write | [.total_ios, (.iops | floor), (.lat_ns.mean / 1000 | . * 10 | round / 10),
		(.lat_ns.percentile["50.000000"] / 1000 | . * 10 | round / 10),
		(.lat_ns.percentile["90.000000"] / 1000 | . * 10 | round / 10),
		(.lat_ns.percentile["99.000000"] / 1000 | . * 10 | round / 10),
		(.lat_ns.percentile["99.900000"] / 1000 | . * 10 | round / 10),
		(.lat_ns.max / 1000 | . * 10 | round / 10)] | @tsv' "$1" 2> /dev/null | tr '\t' ' '
}

m2_alloc() { cn_rpc bdev_get_bdevs -b "lvs0/$1" | jq -r '.[0].driver_specific.lvol.num_allocated_clusters'; }

m2_config() {
	local cfg=$1 zoa cmib base prep c out size_mib opts wz oncs lvol_opts devA devB devC devD rc nns falloc
	local blk0 blk1 io0 io1 dio0 dio1 alloc line lv dev nios qd ph
	if [[ ! $cfg =~ ^zoa([01])-c([0-9]+)-(falloc|nofalloc)(-pre)?$ ]]; then
		m_die "bad config $cfg"
	fi
	zoa=${BASH_REMATCH[1]} cmib=${BASH_REMATCH[2]} base=${BASH_REMATCH[3]}
	prep=sparse
	[[ -n ${BASH_REMATCH[4]} ]] && prep=pre
	c=$((cmib * MIB))
	out=$M_LOG/$cfg
	mkdir -p "$out"
	# lvA (N clusters) + lvD (N32 clusters) + lvB + lvC + metadata and slack
	size_mib=$((((N + N32) * cmib + 2 * FILL + 1024 + 1023) / 1024 * 1024))
	m_log "=== $cfg: zero_on_allocate=$zoa cluster=${cmib}MiB base=$base prep=$prep (${size_mib}MiB)"

	M_DN_PREALLOC=0
	[[ $prep == pre ]] && M_DN_PREALLOC=1
	m_start_dn 1 "$base" "${size_mib}M"
	dn_rpc 1 bdev_get_bdevs -b dn1_base > "$out/dn_base_bdev.json"
	falloc=$(jq -r '.[0].driver_specific.aio.fallocate' "$out/dn_base_bdev.json")
	oncs=$(m_host_oncs nqn.2016-06.io.spdk:dn1 4421)
	if ((zoa)); then opts=--zero-on-allocate; else opts=--no-zero-on-allocate; fi
	m_start_tgt cn 0xF "$CN_SOCK" 2048 "$opts"
	M_CN_PID=$M_TGT_PID
	lvol_opts=$(cn_rpc framework_get_config bdev | jq -c '.[] | select(.method == "bdev_lvol_set_options") | .params')
	m_attach "$CN_SOCK" 1
	cn_rpc bdev_get_bdevs -b DN1n1 > "$out/DN1n1.json"
	wz=$(jq -r '.[0].supported_io_types.write_zeroes' "$out/DN1n1.json")
	m_log "$cfg: CN lvol options $lvol_opts; DN1n1 write_zeroes=$wz; kernel host view of the DN: $oncs"
	cn_rpc bdev_lvol_create_lvstore DN1n1 lvs0 -c "$c" --clear-method none > /dev/null || m_die "$cfg: lvstore"
	cn_rpc bdev_lvol_create -l lvs0 -t lvA $((N * cmib)) > /dev/null || m_die "$cfg: lvA"
	cn_rpc bdev_lvol_create -l lvs0 -t lvD $((N32 * cmib)) > /dev/null || m_die "$cfg: lvD"
	if ((FILL > 0)); then
		cn_rpc bdev_lvol_create -l lvs0 -t lvB "$FILL" > /dev/null || m_die "$cfg: lvB"
		cn_rpc bdev_lvol_create -l lvs0 -t lvC "$FILL" > /dev/null || m_die "$cfg: lvC"
	fi
	cn_rpc bdev_lvol_get_lvstores -l lvs0 > "$out/lvs_before.json"
	cn_rpc nvmf_create_transport -t TCP || m_die "$cfg: CN transport"
	cn_rpc nvmf_create_subsystem "$CN_NQN" -a -s DNV00000000000001 || m_die "$cfg: CN subsystem"
	cn_rpc nvmf_subsystem_add_ns -n 1 "$CN_NQN" lvs0/lvA > /dev/null || m_die "$cfg: ns1"
	cn_rpc nvmf_subsystem_add_ns -n 2 "$CN_NQN" lvs0/lvD > /dev/null || m_die "$cfg: ns2"
	nns=2
	if ((FILL > 0)); then
		cn_rpc nvmf_subsystem_add_ns -n 3 "$CN_NQN" lvs0/lvB > /dev/null || m_die "$cfg: ns3"
		cn_rpc nvmf_subsystem_add_ns -n 4 "$CN_NQN" lvs0/lvC > /dev/null || m_die "$cfg: ns4"
		nns=4
	fi
	cn_rpc nvmf_subsystem_add_listener "$CN_NQN" -t tcp -a 127.0.0.1 -s $CN_PORT -f ipv4 || m_die "$cfg: listener"
	m_host_connect "$CN_NQN" $CN_PORT $nns
	devA=$(m_host_dev "$CN_NQN" 1)
	devD=$(m_host_dev "$CN_NQN" 2)
	devB=-
	devC=-
	if ((FILL > 0)); then
		devB=$(m_host_dev "$CN_NQN" 3)
		devC=$(m_host_dev "$CN_NQN" 4)
	fi
	m_log "$cfg: host devices lvA=$devA lvD=$devD lvB=$devB lvC=$devC; allocated before: lvA $(m2_alloc lvA) lvD $(m2_alloc lvD)"

	# (1) first writes, then overwrites at the same offsets: QD1 on lvA, QD32 on lvD
	for qd in 1 32; do
		if ((qd == 1)); then lv=lvA dev=$devA nios=$N ph=""; else lv=lvD dev=$devD nios=$N32 ph=32; fi
		m_settle "$cfg-fw$ph"
		blk0=$(m_blocks "$M_DN_IMG")
		io0=$(m_iostat "$CN_SOCK" DN1n1)
		dio0=$(m2_dn_iostat)
		rc=0
		m2_fio_seq "$dev" "$c" "$nios" "$qd" "$out/fw$ph.json" || rc=$?
		alloc=$(m2_alloc "$lv")
		blk1=$(m_blocks "$M_DN_IMG")
		io1=$(m_iostat "$CN_SOCK" DN1n1)
		dio1=$(m2_dn_iostat)
		line=$(m2_fio_line "$out/fw$ph.json")
		echo "M2 cfg=$cfg zoa=$zoa cluster_mib=$cmib base=$base prep=$prep wz_supported=$wz aio_fallocate=$falloc qd=$qd phase=first_write rc=$rc ios_iops_mean_p50_p90_p99_p999_max=${line// /,} ${lv}_allocated=$alloc/$nios dn_file_bytes_delta=$((blk1 - blk0)) DN1n1_write_ops_bytes_delta=$((${io1% *} - ${io0% *})),$((${io1#* } - ${io0#* })) dn_base_write_ops_bytes_delta=$((${dio1% *} - ${dio0% *})),$((${dio1#* } - ${dio0#* }))"
		m_settle "$cfg-ow$ph"
		rc=0
		m2_fio_seq "$dev" "$c" "$nios" "$qd" "$out/ow$ph.json" || rc=$?
		line=$(m2_fio_line "$out/ow$ph.json")
		echo "M2 cfg=$cfg zoa=$zoa cluster_mib=$cmib base=$base prep=$prep wz_supported=$wz aio_fallocate=$falloc qd=$qd phase=overwrite rc=$rc ios_iops_mean_p50_p90_p99_p999_max=${line// /,} ${lv}_allocated=$(m2_alloc "$lv")/$nios"
	done

	# (2) throughput until fully allocated
	if ((FILL > 0)); then
		m_settle "$cfg-fill1"
		python3 "$testdir/m2_fill.py" --sock "$CN_SOCK" --lvol lvs0/lvB --clusters $((FILL / cmib)) --dev "$devB" \
			--qd 1 --cpu "$HOST_CPU" --out "$out/fill-qd1.json" --fio-out "$out/fill-qd1.fio.json" |
			sed "s/^M2-FILL /M2-FILL cfg=$cfg /"
		m_settle "$cfg-fill32"
		python3 "$testdir/m2_fill.py" --sock "$CN_SOCK" --lvol lvs0/lvC --clusters $((FILL / cmib)) --dev "$devC" \
			--qd 32 --cpu "$HOST_CPU" --out "$out/fill-qd32.json" --fio-out "$out/fill-qd32.fio.json" |
			sed "s/^M2-FILL /M2-FILL cfg=$cfg /"
	fi
	dn_rpc 1 bdev_get_iostat --names dn1_base > "$out/dn_base_iostat_end.json"
	cn_rpc bdev_lvol_get_lvstores -l lvs0 > "$out/lvs_after.json"
	cn_rpc bdev_lvol_get_lvols -l lvs0 > "$out/lvols_after.json"
	{
		echo "zero_on_allocate=$zoa cluster_mib=$cmib base=$base prep=$prep dn_img=$M_DN_IMG size_mib=$size_mib N=$N N32=$N32 fill_mib=$FILL"
		echo "cn lvol options: $lvol_opts"
		echo "DN1n1 supported_io_types.write_zeroes=$wz (true for native and emulated); dn1_base aio fallocate=$falloc (true = native); kernel host view of DN1 subsystem: $oncs"
		echo "dn file bytes at end: $(m_blocks "$M_DN_IMG")"
	} > "$out/config.txt"

	nvme disconnect -n "$CN_NQN" > /dev/null 2>&1 || true
	m_stop_pid "$M_CN_PID"
	m_stop_pid "$M_DN_PID"
	rm -f "$M_DN_IMG"
}

for cfg in "${CONFIGS[@]}"; do
	m2_config "$cfg"
done
m_log "M2 done"
