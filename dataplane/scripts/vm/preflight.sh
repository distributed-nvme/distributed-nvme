#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Runs ON THE TEST VM, as root, before every suite (scripts/vm-run.sh). Checks that the VM qualifies
# for a class of suites and, given a deployed stage, that every binary of the stage can start here.
# Prints one line per check and what is missing; never starts SPDK.
#
#   preflight.sh --class blobstore|mirror|fullstack|perf --vm-dir DIR [--stage DIR] [--layout FILE]
#
# Requirements (the same table is in README.md):
#                     blobstore suites                         mirror suites
#   marker            /etc/dnv-test-vm (scripts/vm-setup.sh)   same
#   vCPUs             8 (core masks 0xF, 0x10, 0x20, 0x40;     4
#                     core 7 for host tools)
#   RAM               16 GiB (MemTotal >= 15 GiB)              16 GiB (MemTotal >= 15 GiB; warning only)
#   hugepages         4096 free x 2 MiB                        2048 free x 2 MiB
#   kernel            nvme_tcp, nvme_fabrics, nbd loaded;      hugetlbfs
#                     veth, bridge, xt_comment available;
#                     network namespaces
#   tools             nvme fio jq bc python3 ip iptables       python3, nft or iptables
#                     modprobe uuidgen mkfs.ext4 blkdiscard
#                     blockdev ...; GNU coreutils' dd, and
#                     O_DIRECT works (uutils' dd fails it)
#   CPU               the stage's baseline (x86-64-v3: AVX2, BMI1/2, FMA, F16C, MOVBE, LZCNT)
#   disk              4 GiB free under the VM directory and the test image directories
#   libraries         `ldd` of every ELF file of the stage, with the stage's build/lib (and
#                     dnv/extra-lib) first: nothing "not found"
# The fullstack class (the lab, the campaign, and module suites that use the kernel NVMe/TCP host):
# vCPUs, RAM and hugepages as for the blobstore suites; nvme_tcp and nvme_fabrics loaded; the
# kernel's native NVMe multipath on; tools nvme, python3, rsync, timeout, flock, and nft or
# iptables; Python's gRPC and protobuf runtimes (python3-grpcio, python3-protobuf: the lab drives
# dnv's Go agents over gRPC); 4 GiB free under the VM directory and /var/tmp/dnvtest. Given a
# stage (fullstack and perf): its Go agents bin/dnv-agent-test and bin/dnv-agent answer --version
# here, its role start-up configs deploy/dnv/dnv-tgt-dn.json and deploy/dnv/dnv-tgt-cn.json are
# JSON, and its message classes dnv/build/pb/schema_pb2.py import with this machine's protobuf
# runtime (protoc 3.21's classes need 3.20 or newer; make pb).
# The perf class (the performance kit, perf/README.md): the fullstack class plus fio, and what the
# run's machine layout (--layout FILE: absolute, or relative to the stage or to its dnv/) asks for:
# hugepages for every process of the layout, vCPUs up to its highest core; with a kernel stack
# (kernel_stack.mode not "skip"): a kernel of the machine's own (not a WSL2 kernel) and the
# marker's role perf (the kit refuses either at the bring-up anyway: stacks/kernel.py), mdadm,
# dmsetup, losetup and the modules nvmet, nvmet_tcp, raid1, dm_thin_pool available (modinfo;
# nothing is loaded here), and for "smoke" loop devices; with a "pcie" disk: an IOMMU group or
# uio_pci_generic available, and each named PCI device (traddr) present, an NVMe controller, with
# no namespace mounted or holding the root file system (under the disk option blk4k a namespace
# of 512-byte blocks is expected, which the kit's check_lba reads); with an "aio-dev" disk: the
# block device present, not mounted, not the root disk, and no blk4k; an "aio-file" disk of
# other than 4096-byte blocks only with blk4k (512); with a disk under blk4k (or
# devices.unclean_blk4k): the stage's dnv_tgt carries the adapter dnv_blk4k (its RPC
# dnv_blk4k_create; the kit itself checks after each bring-up that every DN's store sits on
# it); with cpufreq.governor asked: the governor
# offered by the frequency driver (a machine without frequency control is a warning: the kit
# records it and goes on). Without --layout: the lane's checks only.
# The small-machine allowance (the perf class only): a layout whose numbers are discarded may
# state the machine it is for, "machine": {"cpus": N, "mem_mib": M} (perf/dnvperf/layout.py);
# the vCPUs, RAM and hugepages needed are then N vCPUs (at least up to the layout's highest
# core), MemTotal >= M MiB and the layout's own hugepages, in place of 8, 15 GiB and 4096
# (scripts/vm-setup.sh --hugepages-exact reserves exactly that many: a 2-vCPU machine of 7.5 GiB
# cannot hold 4096). Every other class, and every layout without the entry or whose numbers are
# reported, keeps the fixed minimums above (a layout only raises them).
# The hugepage floor: a marker line hugepages_floor=N lowers the 4096 of the blobstore and
# fullstack classes to N, for a machine whose kernel cannot give 4096 x 2 MiB at once (a lane
# that shares a long-running kernel with the build host, whose memory is too fragmented for that
# many free 2 MiB blocks). N below 3456, the pages the processes of the largest suite take at
# once (the e2e suite's three CNs, four DNs and host process), is refused; the marker's
# hugepages= count is then the pool the clean step and the reserve steps aim at.
#
# Output: "preflight: ok|warn|FAIL <check>: <detail>", for a library the VM lacks also
# "preflight: MISSING-LIB <soname> <file>"; last line "preflight: PASS" or "preflight: FAIL (<n>)".
# Exit status 0 when the VM qualifies, 1 when it does not, 2 on wrong arguments.
set -uo pipefail
export LC_ALL=C
export PATH=$PATH:/usr/sbin:/sbin

MARKER=/etc/dnv-test-vm
class=
vm_dir=
stage=
layout=

while (($#)); do
	case "$1" in
	--class) class=${2:-}; shift ;;
	--vm-dir) vm_dir=${2:-}; shift ;;
	--stage) stage=${2:-}; shift ;;
	--layout) layout=${2:-}; shift ;;
	-h | --help) awk 'NR >= 5 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0"; exit 0 ;;
	*) echo "preflight: unknown argument $1" >&2; exit 2 ;;
	esac
	shift
done
case "$class" in blobstore | mirror | fullstack | perf) ;; *) echo "preflight: --class must be blobstore, mirror, fullstack or perf" >&2; exit 2 ;; esac
[[ -z $layout || $class == perf ]] || { echo "preflight: --layout goes with --class perf" >&2; exit 2; }
[[ $vm_dir == /*/* ]] || { echo "preflight: --vm-dir must be an absolute directory" >&2; exit 2; }

fails=0
ok() { printf 'preflight: ok   %s\n' "$*"; }
warn() { printf 'preflight: warn %s\n' "$*"; }
fail() {
	printf 'preflight: FAIL %s\n' "$*"
	fails=$((fails + 1))
}

# class_minimums: the class's fixed minimums (need_cpus, need_mem_kb, mem_hard, need_huge) and
# what it needs of the kernel, the tools and the disk
class_minimums() {
	if [[ $class == blobstore ]]; then
		need_cpus=8 need_mem_kb=$((15 * 1024 * 1024)) mem_hard=1 need_huge=4096
		need_loaded=(nvme_tcp nvme_fabrics nbd)
		need_avail=(veth bridge xt_comment)
		need_tools=(nvme fio jq bc python3 ip iptables modprobe uuidgen mkfs.ext4 blkdiscard blockdev
			truncate cmp timeout awk od stat flock rsync)
		img_dir=/var/lib/dnvtest
	elif [[ $class == fullstack || $class == perf ]]; then
		need_cpus=8 need_mem_kb=$((15 * 1024 * 1024)) mem_hard=1 need_huge=4096
		need_loaded=(nvme_tcp nvme_fabrics)
		need_avail=()
		need_tools=(nvme python3 rsync timeout flock)
		[[ $class == perf ]] && need_tools+=(fio)
		img_dir=/var/tmp/dnvtest
	else
		need_cpus=4 need_mem_kb=$((15 * 1024 * 1024)) mem_hard=0 need_huge=2048
		need_loaded=()
		need_avail=()
		need_tools=(python3 rsync)
		img_dir=/var/tmp/dnvtest
	fi
}
class_minimums

# The hugepage floor (above): the marker's hugepages_floor=N in place of the 4096 of the blobstore
# and fullstack classes, never below HUGE_FLOOR_MIN
HUGE_FLOOR_MIN=3456
huge_floor=
if [[ -r $MARKER ]]; then
	huge_floor=$(sed -n 's/^hugepages_floor=//p' "$MARKER" | head -n 1)
fi
if [[ -n $huge_floor && ($class == blobstore || $class == fullstack) ]]; then
	if [[ ! $huge_floor =~ ^[0-9]+$ ]]; then
		fail "hugepages: the marker's hugepages_floor=$huge_floor is no count"
	elif ((huge_floor < HUGE_FLOOR_MIN)); then
		fail "hugepages: the marker's hugepages_floor=$huge_floor is below $HUGE_FLOOR_MIN, what the largest suite's processes take at once"
	elif ((huge_floor < need_huge)); then
		warn "hugepages: the marker's hugepages_floor=$huge_floor in place of $need_huge (a kernel that cannot give $need_huge at once)"
		need_huge=$huge_floor
	fi
fi

# --- the perf class: the run's machine layout (read only; the kit resolves "auto" cores itself) -----
layout_path= lay_err= lay_name= lay_huge_mb=0 lay_top=-1 lay_auto=0 lay_kstack=skip lay_gov=-
lay_ublk4k=0 lay_numbers=- lay_mcpus= lay_mmib= lay_machine=0
lay_disks=()
LAYOUT_PY='
import json, sys

def cores(v):
    """(cpu ids, auto) of a cores value: a list of ids, a mask "0x..", or "auto:N"."""
    if isinstance(v, list):
        return [int(x) for x in v if str(x).isdigit()], False
    if isinstance(v, str) and v.startswith("auto:"):
        return [], True
    if isinstance(v, str) and v.lower().startswith("0x"):
        m = int(v, 16)
        return [i for i in range(m.bit_length()) if m >> i & 1], False
    return [], False

try:
    with open(sys.argv[1]) as f:
        lay = json.load(f)
    huge, top, auto = 0, -1, False
    for name, p in sorted((lay.get("processes") or {}).items()):
        huge += int(p.get("mem_mb") or 0)
        c, a = cores(p.get("cores"))
        top, auto = max([top] + c), auto or a
        d = p.get("disk")
        if isinstance(d, dict):
            print("disk\t%s\t%s\t%s\t%s\t%s\t%s\t%s" % (name, d.get("kind") or "aio-file",
                  d.get("traddr") or "-", d.get("select") or "-", d.get("path") or "-",
                  "blk4k" if d.get("blk4k") is True else "-", d.get("block_size") or "-"))
    nvp = lay.get("nvme_perf") or {}
    huge += int(nvp.get("mem_mb") or 0)
    for v in (nvp.get("cores"), (lay.get("fio") or {}).get("cpus")):
        c, a = cores(v)
        top, auto = max([top] + c), auto or a
    print("name\t%s" % (lay.get("name") or "-"))
    print("huge_mb\t%d" % huge)
    print("top_core\t%d" % top)
    print("auto\t%d" % int(auto))
    print("kstack\t%s" % ((lay.get("kernel_stack") or {}).get("mode") or "skip"))
    print("governor\t%s" % ((lay.get("cpufreq") or {}).get("governor") or "-"))
    print("unclean_blk4k\t%d" % int((lay.get("devices") or {}).get("unclean_blk4k") is True))
    print("numbers\t%s" % (lay.get("numbers") or "-"))
    m = lay.get("machine")
    if isinstance(m, dict):
        # as JSON: only a whole number reads as one ("2" stays a string, true a boolean)
        print("machine\t%s\t%s" % (json.dumps(m.get("cpus")), json.dumps(m.get("mem_mib"))))
except Exception as e:  # noqa: BLE001 - reported as a failed check
    print("error\t%s: %s" % (type(e).__name__, e))
'
# read_layout FILE: what LAYOUT_PY reads of the layout FILE, into the lay_* variables above
read_layout() {
	local key a b c d e f g
	while IFS=$'\t' read -r key a b c d e f g; do
		case "$key" in
		disk) lay_disks+=("$a $b $c $d $e $f $g") ;;
		name) lay_name=$a ;;
		huge_mb) lay_huge_mb=$a ;;
		top_core) lay_top=$a ;;
		auto) lay_auto=$a ;;
		kstack) lay_kstack=$a ;;
		governor) lay_gov=$a ;;
		unclean_blk4k) lay_ublk4k=$a ;;
		numbers) lay_numbers=$a ;;
		machine) lay_mcpus=$a lay_mmib=$b ;;
		error) lay_err=$a ;;
		esac
	done < <(python3 -B -c "$LAYOUT_PY" "$1" 2>&1)
}
# layout_minimums: the class's minimums as the layout read changes them. The small-machine
# allowance: for the perf class, a layout whose numbers are discarded and that states its machine
# (machine.cpus, machine.mem_mib, positive whole numbers: perf/dnvperf/layout.py) sets them, its
# vCPUs, its MemTotal and its own hugepages (every process of the layout at once), lay_machine 1.
# Any other layout, and every other class, only raises the fixed ones to the hugepages of every
# process of the layout at once. Either way, vCPUs up to the layout's highest core.
layout_minimums() {
	local pages=$(((lay_huge_mb + 1) / 2))
	if [[ $class == perf && $lay_numbers == discard && $lay_mcpus =~ ^[1-9][0-9]{0,5}$ &&
		$lay_mmib =~ ^[1-9][0-9]{0,9}$ ]]; then
		need_cpus=$lay_mcpus need_mem_kb=$((lay_mmib * 1024)) need_huge=$pages lay_machine=1
	else
		((pages > need_huge)) && need_huge=$pages
	fi
	((lay_top + 1 > need_cpus)) && need_cpus=$((lay_top + 1))
	return 0
}
if [[ -n $layout ]]; then
	for cand in "$layout" ${stage:+"$stage/$layout" "$stage/dnv/$layout"}; do
		if [[ -f $cand ]]; then
			layout_path=$cand
			break
		fi
	done
	if [[ -n $layout_path ]] && command -v python3 > /dev/null; then
		read_layout "$layout_path"
		layout_minimums
	fi
fi

# --- marker, root ---------------------------------------------------------------------------------
if [[ -e $MARKER ]]; then
	ok "marker: $MARKER ($(grep -E '^(roles|hugepages|hugepages_exact)=' "$MARKER" | tr '\n' ' '))"
else
	fail "marker: $MARKER is missing: this machine is not prepared as a dnv test VM (run scripts/vm-setup.sh on the build host)"
fi
((EUID == 0)) && ok "root" || fail "root: run as root"

# --- CPU, memory, hugepages -----------------------------------------------------------------------
# fit_checks CPUS MEM_KB HP_SIZE HP_FREE HP_TOTAL: the machine's vCPUs, MemTotal (kB), default
# hugepage size (kB) and 2 MiB hugepages free and in all against the minimums above
fit_checks() {
	local cpus=$1 mem_kb=$2 hp_size=$3 hp_free=$4 hp_total=$5 by=
	((lay_machine)) && by="the layout's machine entry"
	if ((cpus >= need_cpus)); then
		ok "vCPUs: $cpus (need $need_cpus${by:+: $by})"
	else
		fail "vCPUs: $cpus, need $need_cpus for the $class suites${by:+ ($by)}"
	fi
	if ((mem_kb >= need_mem_kb)); then
		ok "RAM: $((mem_kb / 1024)) MiB${by:+ (need $((need_mem_kb / 1024)) MiB: $by)}"
	elif ((lay_machine)); then
		fail "RAM: $((mem_kb / 1024)) MiB, need MemTotal >= $((need_mem_kb / 1024)) MiB ($by)"
	elif ((mem_hard)); then
		fail "RAM: $((mem_kb / 1024)) MiB, need a 16 GiB VM (MemTotal >= $((need_mem_kb / 1024)) MiB)"
	else
		warn "RAM: $((mem_kb / 1024)) MiB; the mirror suites were only run with 16 GiB"
	fi
	if [[ $hp_size != 2048 ]]; then
		fail "hugepages: the default hugepage size is ${hp_size} kB, need 2048 kB"
	elif ((hp_free >= need_huge)); then
		ok "hugepages: $hp_free free of $hp_total (need $need_huge)"
	elif ((lay_machine)); then
		fail "hugepages: $hp_free free of $hp_total, need $need_huge free, the layout's own (scripts/vm-setup.sh --hugepages-exact $need_huge reserves exactly them; SPDK processes still running hold them)"
	else
		fail "hugepages: $hp_free free of $hp_total, need $need_huge free (scripts/vm-setup.sh reserves them; SPDK processes still running hold them)"
	fi
}
fit_checks "$(nproc)" "$(awk '/^MemTotal:/ { print $2 }' /proc/meminfo)" \
	"$(awk '/^Hugepagesize:/ { print $2 }' /proc/meminfo)" \
	"$(awk '/^HugePages_Free:/ { print $2 }' /proc/meminfo)" \
	"$(awk '/^HugePages_Total:/ { print $2 }' /proc/meminfo)"
if mountpoint -q /dev/hugepages && [[ $(stat -f -c %T /dev/hugepages 2> /dev/null) == hugetlbfs ]]; then
	ok "hugetlbfs on /dev/hugepages"
else
	fail "hugetlbfs is not mounted on /dev/hugepages"
fi

# --- CPU baseline of the stage ----------------------------------------------------------------------
arch=
if [[ -n $stage && -f $stage/dnv/stage.env ]]; then
	arch=$(sed -n 's/^DNV_STAGE_ARCH=//p' "$stage/dnv/stage.env")
fi
flags=" $(grep -m1 '^flags' /proc/cpuinfo | cut -d: -f2) "
check_flags() {
	local missing=() f
	for f in "$@"; do [[ $flags == *" $f "* ]] || missing+=("$f"); done
	if ((${#missing[@]} == 0)); then ok "CPU: $arch ($*)"; else fail "CPU: the stage is built for $arch, this CPU lacks ${missing[*]}"; fi
}
case "$arch" in
'') ;;
x86-64-v4) check_flags avx512f avx512bw avx512cd avx512dq avx512vl avx2 bmi1 bmi2 fma f16c movbe abm ;;
x86-64-v3) check_flags avx2 bmi1 bmi2 fma f16c movbe abm ;;
x86-64-v2) check_flags sse4_2 popcnt ssse3 cx16 ;;
x86-64) ok "CPU: x86-64 baseline" ;;
native) warn "CPU: the stage was built with -march=native: it runs only on a CPU like the build host's" ;;
*) warn "CPU: unknown baseline '$arch', not checked" ;;
esac

# --- kernel -----------------------------------------------------------------------------------------
for m in "${need_loaded[@]}"; do
	if [[ -d /sys/module/$m ]]; then ok "module $m loaded"; else fail "module $m is not loaded (modprobe ${m//_/-}; scripts/vm-setup.sh)"; fi
done
for m in "${need_avail[@]}"; do
	if [[ -d /sys/module/$m ]] || modprobe -n "$m" > /dev/null 2>&1; then ok "module $m available"; else fail "module $m is not available (needed by nvmf_lvs_grow.sh NET_TYPE=virt)"; fi
done
if [[ $class == blobstore ]]; then
	if ip netns list > /dev/null 2>&1; then ok "network namespaces"; else fail "ip netns does not work (needed by nvmf_lvs_grow.sh NET_TYPE=virt)"; fi
fi

# --- tools ------------------------------------------------------------------------------------------
missing=()
for t in "${need_tools[@]}"; do command -v "$t" > /dev/null || missing+=("$t"); done
if ((${#missing[@]} == 0)); then ok "tools: ${need_tools[*]}"; else fail "tools missing: ${missing[*]} (scripts/vm-setup.sh installs them)"; fi
if [[ $class == mirror || $class == fullstack ]]; then
	if command -v nft > /dev/null || command -v iptables > /dev/null; then ok "firewall tool: $(command -v nft || command -v iptables)"; else fail "neither nft nor iptables"; fi
fi
if [[ $class == fullstack || $class == perf ]]; then
	if pyv=$(python3 -B -I -c 'import grpc, google.protobuf; print("grpc %s, protobuf %s" % (grpc.__version__, google.protobuf.__version__))' 2>&1); then
		ok "Python gRPC: $pyv"
	else
		fail "Python gRPC: python3 cannot import grpc and google.protobuf (${pyv##*$'\n'}); the lab drives dnv's Go agents with them (apt-get install python3-grpcio python3-protobuf; scripts/vm-setup.sh)"
	fi
fi
if [[ $class == fullstack ]]; then
	mp=$(cat /sys/module/nvme_core/parameters/multipath 2> /dev/null)
	if [[ $mp == Y ]]; then ok "kernel NVMe multipath on"; else fail "kernel NVMe multipath is not on (nvme_core multipath=${mp:-unknown}); the lab's host uses native multipath"; fi
fi
if [[ $class == blobstore ]]; then
	ddv=$(dd --version 2> /dev/null | head -n 1)
	# GNU's dd names the Free Software Foundation in its --version text; its first line need not say
	# GNU (Ubuntu 26.04's gnudd: "dd (coreutils) 9.7"); uutils' says "dd (uutils coreutils) ..."
	ddv_all=$(dd --version 2> /dev/null)
	if [[ $ddv_all == *"Free Software Foundation"* && $ddv_all != *uutils* ]]; then
		ok "dd: GNU coreutils ($ddv)"
	else
		fail "dd: not GNU coreutils' (${ddv:-no version}); the tests rely on its behaviour and messages: install GNU coreutils (apt-get install coreutils-from-gnu coreutils-from-uutils-; scripts/vm-setup.sh does it)"
	fi
	probe_dir=$img_dir
	[[ -d $probe_dir ]] || probe_dir=$vm_dir
	probe=$probe_dir/.dd-direct-probe.$$
	if mkdir -p "$probe_dir" && dd if=/dev/zero of="$probe" bs=4096 count=1 oflag=direct status=none 2> /dev/null &&
		dd if="$probe" of=/dev/null bs=4096 count=1 iflag=direct status=none 2> /dev/null; then
		ok "dd: O_DIRECT works ($ddv)"
	else
		fail "dd: O_DIRECT IO fails ($ddv): install GNU coreutils (apt-get install coreutils-from-gnu coreutils-from-uutils-; scripts/vm-setup.sh does it)"
	fi
	rm -f "$probe"
fi

# --- disk -------------------------------------------------------------------------------------------
for d in "$vm_dir" "$img_dir"; do
	p=$d
	while [[ ! -d $p ]]; do p=$(dirname "$p"); done
	avail_kb=$(df -Pk "$p" | awk 'NR == 2 { print $4 }')
	if ((avail_kb >= 4 * 1024 * 1024)); then ok "disk: $((avail_kb / 1024 / 1024)) GiB free for $d"; else fail "disk: only $((avail_kb / 1024)) MiB free for $d, need 4 GiB"; fi
done

# --- the perf class: what the layout asks for -------------------------------------------------------
# root_disks: the whole disks below the root file system
root_disks() {
	local src
	src=$(findmnt -n -o SOURCE / 2> /dev/null)
	[[ $src == /dev/* ]] || return 0
	lsblk -n -l -s -o NAME,TYPE "$src" 2> /dev/null | awk '$2 == "disk" { print $1 }'
}
# in_use DEV: true when DEV (a block device name) or one of its partitions is mounted or swap
in_use() { [[ -n $(lsblk -n -l -o MOUNTPOINT "/dev/$1" 2> /dev/null | tr -d ' \n') ]]; }
# nvme_blockdevs BDF: the block devices of the namespaces of the NVMe controller at BDF (the
# controller's own without native multipath, its subsystem's heads with it)
nvme_blockdevs() {
	local dev=/sys/bus/pci/devices/$1 c n s
	for c in "$dev"/nvme/nvme*; do
		[[ -d $c ]] || continue
		c=${c##*/}
		for n in "$dev/nvme/$c/$c"n*; do [[ -e $n ]] && echo "${n##*/}"; done
		for s in /sys/class/nvme-subsystem/nvme-subsys*; do
			[[ -e $s/$c ]] || continue
			for n in "$s"/nvme*n*; do [[ -e $n ]] && echo "${n##*/}"; done
		done
	done
	return 0
}
check_pcie() { # check_pcie NAME TRADDR SELECT
	local name=$1 bdf=$2 sel=$3 dev cls drv b roots bad=()
	if [[ $bdf == - ]]; then
		warn "layout: $name: PCIe disk '$sel' is resolved to a PCI address by the kit on this machine; not checked here"
		return
	fi
	dev=/sys/bus/pci/devices/$bdf
	if [[ ! -e $dev ]]; then
		fail "layout: $name: no PCI device $bdf"
		return
	fi
	cls=$(cat "$dev/class" 2> /dev/null)
	if [[ $cls != 0x0108* ]]; then
		fail "layout: $name: PCI device $bdf is not an NVMe controller (class ${cls:-unknown})"
		return
	fi
	drv=$(readlink "$dev/driver" 2> /dev/null)
	roots=" $(root_disks | tr '\n' ' ') "
	for b in $(nvme_blockdevs "$bdf"); do
		in_use "$b" && bad+=("$b mounted")
		[[ $roots == *" $b "* ]] && bad+=("$b holds the root file system")
	done
	if ((${#bad[@]})); then
		fail "layout: $name: PCI device $bdf is in use: ${bad[*]}; a DN takes the whole drive"
	else
		ok "layout: $name: NVMe controller $bdf, driver ${drv##*/}, no namespace in use"
	fi
}
check_blockdev() { # check_blockdev NAME PATH
	local name=$1 path=$2 b disk lbs
	if [[ ! -b $path ]]; then
		fail "layout: $name: $path is not a block device"
		return
	fi
	b=$(basename "$(readlink -f "$path")")
	disk=$(lsblk -n -l -o PKNAME "/dev/$b" 2> /dev/null | head -n 1)
	lbs=$(cat "/sys/class/block/$b/queue/logical_block_size" 2> /dev/null)
	if in_use "$b"; then
		fail "layout: $name: $path is mounted or in use as swap"
	elif [[ " $(root_disks | tr '\n' ' ') " == *" ${disk:-$b} "* ]]; then
		fail "layout: $name: $path is on the root disk ${disk:-$b}"
	elif [[ -z $lbs ]] || ((lbs > 4096)); then
		fail "layout: $name: $path has ${lbs:-unknown}-byte logical blocks; the DN's AIO bdev uses 4096"
	else
		ok "layout: $name: block device $path ($lbs-byte logical blocks; the DN's AIO bdev uses 4096)"
	fi
}
# check_blk4k_module N: N disks of the layout (the unclean drive counted) are under dnv_blk4k,
# so the stage's dnv_tgt must carry the adapter (the RPC name dnv_blk4k_create in the binary): a
# stage built without it fails every DN's bring-up under the option
check_blk4k_module() {
	local n=$1 tgt=${stage:+$stage/build/bin/dnv_tgt}
	if [[ -z $tgt ]]; then
		warn "layout: $n disk(s) under dnv_blk4k; no stage given, so its dnv_tgt is not checked for the adapter"
	elif [[ ! -f $tgt ]]; then
		fail "layout: $n disk(s) under dnv_blk4k, and the stage has no build/bin/dnv_tgt"
	elif grep -a -q -F dnv_blk4k_create "$tgt"; then
		ok "layout: $n disk(s) under dnv_blk4k: the stage's dnv_tgt carries the adapter (RPC dnv_blk4k_create); the kit checks after each bring-up that every DN's store sits on it"
	else
		fail "layout: $n disk(s) under dnv_blk4k, but the stage's dnv_tgt carries no adapter (no RPC dnv_blk4k_create): build the stage with the module dnv_blk4k"
	fi
}
if [[ $class == perf ]]; then
	if [[ -z $layout ]]; then
		ok "layout: none given (the lane's checks: no kernel stack, no PCIe or block-device disk)"
	elif [[ -z $layout_path ]]; then
		fail "layout: $layout not found (absolute, or relative to the stage or to its dnv/)"
	elif [[ -n $lay_err ]]; then
		fail "layout: $layout_path does not parse: $lay_err"
	else
		ok "layout: ${layout_path#"$stage"/} (name $lay_name; $lay_huge_mb MB of hugepages, cores up to $lay_top, kernel stack $lay_kstack, ${#lay_disks[@]} disk(s), governor $lay_gov)"
		((lay_auto)) && warn "layout: cores given as auto:N are resolved by the kit on this machine; not counted here"
		if ((lay_machine)); then
			ok "layout: the small-machine allowance (numbers discarded, a machine entry): the minimums are the layout's, $need_cpus vCPUs, MemTotal >= $((need_mem_kb / 1024)) MiB and its own $need_huge hugepages, in place of the perf class's 8 vCPUs, 15 GiB and 4096"
		elif [[ -n $lay_mcpus$lay_mmib ]]; then
			warn "layout: its machine entry ($lay_mcpus vCPUs, $lay_mmib MiB) is not taken (numbers $lay_numbers, not discard, or not two positive whole numbers; the kit refuses such a layout): the perf class's fixed minimums hold"
		fi
		if [[ $lay_kstack != skip ]]; then
			rel=$(cat /proc/sys/kernel/osrelease 2> /dev/null)
			roles=$(sed -n 's/^roles=//p' "$MARKER" 2> /dev/null | tail -n 1)
			if [[ $rel == *[Mm]icrosoft* ]]; then
				fail "kernel stack ($lay_kstack): kernel $rel is a WSL2 kernel (the lane's, shared with the build host): the kernel stack never runs there (perf/README.md, working choice 3)"
			elif [[ ,$roles, != *,perf,* ]]; then
				fail "kernel stack ($lay_kstack): the marker's roles are ${roles:-none}, not perf (scripts/vm-setup.sh --perf)"
			else
				ok "kernel stack ($lay_kstack): kernel $rel (the machine's own), marker role perf"
			fi
			if [[ $lay_kstack == smoke ]]; then
				if [[ -e /dev/loop-control || -d /sys/module/loop ]] || modinfo -n loop > /dev/null 2>&1; then
					ok "kernel stack (smoke): loop devices (/dev/loop-control)"
				else
					fail "kernel stack (smoke): no loop devices (/dev/loop-control, module loop): the smoke runs on loop devices over files"
				fi
			fi
			missing=()
			for t in mdadm dmsetup losetup; do command -v "$t" > /dev/null || missing+=("$t"); done
			if ((${#missing[@]} == 0)); then
				ok "kernel stack ($lay_kstack): mdadm dmsetup losetup"
			else
				fail "kernel stack ($lay_kstack): tools missing: ${missing[*]} (scripts/vm-setup.sh --perf)"
			fi
			missing=()
			for m in nvmet nvmet_tcp raid1 dm_thin_pool; do
				[[ -d /sys/module/$m ]] || modinfo -n "$m" > /dev/null 2>&1 || missing+=("$m")
			done
			if ((${#missing[@]} == 0)); then
				ok "kernel stack ($lay_kstack): modules nvmet nvmet_tcp raid1 dm_thin_pool available (the kit loads one only if absent)"
			else
				fail "kernel stack ($lay_kstack): modules not available: ${missing[*]} (linux-modules-extra-$(uname -r)? scripts/vm-setup.sh --perf)"
			fi
		fi
		npcie=0 nblk4k=$lay_ublk4k
		for d in "${lay_disks[@]}"; do
			read -r dname kind traddr select dpath blk4k dbs <<< "$d"
			[[ $blk4k == blk4k ]] && nblk4k=$((nblk4k + 1))
			case "$kind" in
			aio-file)
				if [[ $blk4k == blk4k && $dbs == 512 ]]; then
					ok "layout: $dname: image file of 512-byte blocks under dnv_blk4k (4096-byte blocks to the DN's store)"
				elif [[ $blk4k == blk4k ]]; then
					fail "layout: $dname: an image file with blk4k needs block_size 512 (has ${dbs/-/4096}): dnv_blk4k takes a base of 512-byte blocks"
				elif [[ $dbs != - && $dbs != 4096 ]]; then
					fail "layout: $dname: an image file of ${dbs}-byte blocks without blk4k: the mirror needs legs with 4096-byte blocks (the disk option \"blk4k\": true puts dnv_blk4k over 512)"
				fi
				;;
			pcie)
				npcie=$((npcie + 1))
				check_pcie "$dname" "$traddr" "$select"
				if [[ $blk4k == blk4k ]]; then
					ok "layout: $dname: under dnv_blk4k: a namespace of 512-byte blocks expected (the kit's check_lba reads it with nvme id-ns while the drive is on the kernel driver; a 4096-byte format stops the run for the owner)"
				fi
				;;
			aio-dev)
				[[ $blk4k == blk4k ]] && fail "layout: $dname: blk4k on an aio-dev disk: dnv_blk4k goes over a pcie or an aio-file disk only (AIO over the kernel device is not used for reported numbers)"
				check_blockdev "$dname" "$dpath"
				;;
			*) fail "layout: $dname: unknown disk kind '$kind' (aio-file, pcie, aio-dev)" ;;
			esac
		done
		((nblk4k)) && check_blk4k_module "$nblk4k"
		if [[ $lay_gov != - ]]; then
			cf=/sys/devices/system/cpu/cpu0/cpufreq
			if [[ ! -d $cf ]]; then
				warn "cpufreq: the layout asks for the governor $lay_gov; this machine shows no frequency control (no cpufreq: a virtual machine): the kit records it as such and sets nothing"
			elif [[ " $(cat "$cf/scaling_available_governors" 2> /dev/null) " == *" $lay_gov "* ]]; then
				ok "cpufreq: governor $lay_gov offered by $(cat "$cf/scaling_driver" 2> /dev/null) (CPU 0 now: $(cat "$cf/scaling_governor" 2> /dev/null)); the kit sets every CPU at the run's start"
			else
				fail "cpufreq: the layout asks for the governor $lay_gov; $(cat "$cf/scaling_driver" 2> /dev/null) offers $(cat "$cf/scaling_available_governors" 2> /dev/null): the kit would refuse every case"
			fi
		fi
		if ((npcie)); then
			if [[ -n $(ls -A /sys/kernel/iommu_groups 2> /dev/null) ]]; then
				ok "PCIe disks: IOMMU groups present (vfio-pci)"
			elif [[ -d /sys/module/uio_pci_generic ]] || modinfo -n uio_pci_generic > /dev/null 2>&1; then
				ok "PCIe disks: no IOMMU group; uio_pci_generic available"
			else
				fail "PCIe disks: neither an IOMMU group nor uio_pci_generic: no driver hands a drive to SPDK"
			fi
		fi
	fi
fi

# --- SPDK programs not started by us ------------------------------------------------------------------
others=()
for p in /proc/[0-9]*; do
	exe=$(readlink "$p/exe" 2> /dev/null) || continue
	exe=${exe% (deleted)}
	case "${exe##*/}" in
	spdk_tgt | nvmf_tgt | bdevperf | bdev_svc | esnap | dnv_tgt | dnv_tgt_* | iscsi_tgt | vhost | \
		spdk_tgt_stock | spdk_nvme_perf)
		[[ $exe == "$vm_dir"/* ]] || others+=("${p#/proc/}:$exe")
		;;
	esac
done
if ((${#others[@]})); then warn "SPDK programs running outside $vm_dir (they hold hugepages): ${others[*]}"; fi

# --- the stage's binaries -------------------------------------------------------------------------
# check_stage_agents: what the lab's World starts and imports from the stage (fullstack, perf):
# the Go agents (run with --version only: not SPDK programs), the role start-up configs, the
# Python message classes with this machine's protobuf runtime
check_stage_agents() {
	local b f r out pbdir=$stage/dnv/build/pb
	for b in bin/dnv-agent-test bin/dnv-agent; do
		if [[ ! -f $stage/$b ]]; then
			fail "stage: no $b, a Go agent the lab starts (make stage builds it: make agents; scripts/stage-files.txt)"
		elif out=$(timeout 10 "$stage/$b" --version 2>&1); then
			ok "stage: $b runs here ($out)"
		else
			fail "stage: $b does not run here (--version: exit $?): $(head -c 200 <<< "$out")"
		fi
	done
	for r in dn cn; do
		f=deploy/dnv/dnv-tgt-$r.json
		if [[ ! -f $stage/$f ]]; then
			fail "stage: no $f, the role start-up config of the $r role's dnv_tgt (scripts/stage-files.txt)"
		elif out=$(python3 -B -I -c 'import json, sys; json.load(open(sys.argv[1]))' "$stage/$f" 2>&1); then
			ok "stage: $f"
		else
			fail "stage: $f is not JSON: ${out##*$'\n'}"
		fi
	done
	if [[ ! -f $pbdir/schema_pb2.py ]]; then
		fail "stage: no dnv/build/pb/schema_pb2.py, the lab's message classes (make stage makes them: make pb)"
	elif out=$(python3 -B -I -c 'import sys; sys.path.insert(0, sys.argv[1]); import google.protobuf, schema_pb2
print("%d services, protobuf %s" % (len(schema_pb2.DESCRIPTOR.services_by_name), google.protobuf.__version__))' "$pbdir" 2>&1); then
		ok "stage: dnv/build/pb/schema_pb2.py imports ($out)"
	else
		fail "stage: dnv/build/pb/schema_pb2.py does not import with this machine's python3-protobuf (${out##*$'\n'}); protoc 3.21's classes need python3-protobuf 3.20 or newer (scripts/vm-setup.sh)"
	fi
}
if [[ -n $stage ]]; then
	if [[ ! -f $stage/dnv/MANIFEST.tsv || ! -f $stage/dnv/stage.env ]]; then
		fail "stage $stage: no dnv/MANIFEST.tsv or dnv/stage.env (not a deployed stage)"
	else
		libpath=$stage/build/lib
		[[ -d $stage/dnv/extra-lib ]] && libpath=$libpath:$stage/dnv/extra-lib
		n=0 nmiss=0
		while IFS=$'\t' read -r path _ _ cls; do
			[[ $path == \#* || $cls == - || -z $cls ]] && continue
			[[ $path == build/lib/* || $path == dnv/extra-lib/* ]] && continue
			n=$((n + 1))
			if [[ ! -f $stage/$path ]]; then
				fail "stage file $path is missing"
				continue
			fi
			while read -r lib _; do
				printf 'preflight: MISSING-LIB %s %s\n' "$lib" "$path"
				nmiss=$((nmiss + 1))
			done < <(LD_LIBRARY_PATH=$libpath ldd "$stage/$path" 2>&1 | awk '/not found/ { print $1 }')
		done < "$stage/dnv/MANIFEST.tsv"
		if ((nmiss == 0)); then
			ok "libraries: ldd finds every library of the stage's $n ELF programs (LD_LIBRARY_PATH=${libpath//"$stage"\//})"
		else
			fail "libraries: $nmiss library reference(s) not found on this VM (MISSING-LIB lines above; install the package, or run vm-run.sh with --copy-missing-libs)"
		fi
		ok "stage: $(cat "$stage/DNV_SOURCE" 2> /dev/null)"
		if [[ $class == fullstack || $class == perf ]]; then
			check_stage_agents
		fi
	fi
fi

if ((fails == 0)); then
	echo "preflight: PASS ($class)"
	exit 0
fi
echo "preflight: FAIL ($fails problem(s), $class)"
exit 1
