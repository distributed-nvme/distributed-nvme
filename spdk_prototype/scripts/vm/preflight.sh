#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Runs ON THE TEST VM, as root, before every suite (scripts/vm-run.sh). Checks that the VM qualifies
# for a class of suites and, given a deployed stage, that every binary of the stage can start here.
# Prints one line per check and what is missing; never starts SPDK.
#
#   preflight.sh --class blobstore|mirror --vm-dir DIR [--stage DIR]
#
# Requirements (the same table is in README.md):
#                     blobstore suites                         mirror suites
#   marker            /etc/dnv-test-vm (scripts/vm-setup.sh)   same
#   vCPUs             8 (core masks 0xF, 0x10, 0x20, 0x40;     4
#                     core 7 for host tools)
#   RAM               16 GiB (MemTotal >= 15 GiB)              16 GiB used so far (warning only)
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

while (($#)); do
	case "$1" in
	--class) class=${2:-}; shift ;;
	--vm-dir) vm_dir=${2:-}; shift ;;
	--stage) stage=${2:-}; shift ;;
	-h | --help) awk 'NR >= 5 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0"; exit 0 ;;
	*) echo "preflight: unknown argument $1" >&2; exit 2 ;;
	esac
	shift
done
case "$class" in blobstore | mirror) ;; *) echo "preflight: --class must be blobstore or mirror" >&2; exit 2 ;; esac
[[ $vm_dir == /*/* ]] || { echo "preflight: --vm-dir must be an absolute directory" >&2; exit 2; }

fails=0
ok() { printf 'preflight: ok   %s\n' "$*"; }
warn() { printf 'preflight: warn %s\n' "$*"; }
fail() {
	printf 'preflight: FAIL %s\n' "$*"
	fails=$((fails + 1))
}

if [[ $class == blobstore ]]; then
	need_cpus=8 need_mem_kb=$((15 * 1024 * 1024)) mem_hard=1 need_huge=4096
	need_loaded=(nvme_tcp nvme_fabrics nbd)
	need_avail=(veth bridge xt_comment)
	need_tools=(nvme fio jq bc python3 ip iptables modprobe uuidgen mkfs.ext4 blkdiscard blockdev
		truncate cmp timeout awk od stat flock rsync)
	img_dir=/var/lib/dnvtest
else
	need_cpus=4 need_mem_kb=$((15 * 1024 * 1024)) mem_hard=0 need_huge=2048
	need_loaded=()
	need_avail=()
	need_tools=(python3 rsync)
	img_dir=/var/tmp/dnvtest
fi

# --- marker, root ---------------------------------------------------------------------------------
if [[ -e $MARKER ]]; then
	ok "marker: $MARKER ($(grep -E '^(roles|hugepages)=' "$MARKER" | tr '\n' ' '))"
else
	fail "marker: $MARKER is missing: this machine is not prepared as a dnv test VM (run scripts/vm-setup.sh on the build host)"
fi
((EUID == 0)) && ok "root" || fail "root: run as root"

# --- CPU, memory, hugepages -----------------------------------------------------------------------
cpus=$(nproc)
if ((cpus >= need_cpus)); then ok "vCPUs: $cpus (need $need_cpus)"; else fail "vCPUs: $cpus, need $need_cpus for the $class suites"; fi
mem_kb=$(awk '/^MemTotal:/ { print $2 }' /proc/meminfo)
if ((mem_kb >= need_mem_kb)); then
	ok "RAM: $((mem_kb / 1024)) MiB"
elif ((mem_hard)); then
	fail "RAM: $((mem_kb / 1024)) MiB, need a 16 GiB VM (MemTotal >= $((need_mem_kb / 1024)) MiB)"
else
	warn "RAM: $((mem_kb / 1024)) MiB; the mirror suites were only run with 16 GiB"
fi
hp_size=$(awk '/^Hugepagesize:/ { print $2 }' /proc/meminfo)
hp_free=$(awk '/^HugePages_Free:/ { print $2 }' /proc/meminfo)
hp_total=$(awk '/^HugePages_Total:/ { print $2 }' /proc/meminfo)
if [[ $hp_size != 2048 ]]; then
	fail "hugepages: the default hugepage size is ${hp_size} kB, need 2048 kB"
elif ((hp_free >= need_huge)); then
	ok "hugepages: $hp_free free of $hp_total (need $need_huge)"
else
	fail "hugepages: $hp_free free of $hp_total, need $need_huge free (scripts/vm-setup.sh reserves them; SPDK processes still running hold them)"
fi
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
if [[ $class == mirror ]]; then
	if command -v nft > /dev/null || command -v iptables > /dev/null; then ok "firewall tool: $(command -v nft || command -v iptables)"; else fail "neither nft nor iptables"; fi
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

# --- SPDK programs not started by us ------------------------------------------------------------------
others=()
for p in /proc/[0-9]*; do
	exe=$(readlink "$p/exe" 2> /dev/null) || continue
	exe=${exe% (deleted)}
	case "${exe##*/}" in
	spdk_tgt | nvmf_tgt | bdevperf | bdev_svc | esnap | dnv_tgt | dnv_tgt_* | iscsi_tgt | vhost)
		[[ $exe == "$vm_dir"/* ]] || others+=("${p#/proc/}:$exe")
		;;
	esac
done
if ((${#others[@]})); then warn "SPDK programs running outside $vm_dir (they hold hugepages): ${others[*]}"; fi

# --- the stage's binaries -------------------------------------------------------------------------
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
	fi
fi

if ((fails == 0)); then
	echo "preflight: PASS ($class)"
	exit 0
fi
echo "preflight: FAIL ($fails problem(s), $class)"
exit 1
