#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Runs ON THE TEST VM, as root; scripts/vm-setup.sh sends it from the build host. Prepares a
# dedicated machine for the dnv test suites. Safe to repeat: it only does what is missing.
#
#   setup.sh --roles blobstore[,mirror][,perf] --hugepages N [--exact] --vm-dir DIR
#
#   1. packages (apt-get): the runtime libraries of the binaries and the test tools, Python's
#      gRPC and protobuf runtimes (python3-grpcio, python3-protobuf 3.21: the lab and the kit drive
#      dnv's Go agents over gRPC with message classes of protoc 3.21, make pb), and GNU
#      coreutils in place of Ubuntu 26.04's uutils (whose dd fails every O_DIRECT IO); with the
#      role perf (the performance kit's machine, perf/README.md: not the WSL2 lane, and refused
#      on a WSL2 kernel, which the build host and every lane distro share) also mdadm and
#      dmsetup for the kit's kernel stack built by hand as a baseline, and the kernel's extra
#      modules package when nvmet_tcp is not available (Ubuntu's cloud kernels keep some modules
#      there: to be checked on the AMI);
#      /etc/mdadm/mdadm.conf gets "AUTO -all" before mdadm is installed, so that no md array is
#      ever assembled by udev or at boot (the kit makes and stops its arrays itself)
#   2. kernel modules nvme-tcp, nvme-fabrics, nbd
#   3. hugepages: N x 2 MiB through /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages (never
#      shrunk; not /proc/sys/vm/nr_hugepages, which counts pages of the default size), hugetlbfs
#      mounted on /dev/hugepages. SPDK's setup.sh is not used: its reset and cleanup actions empty
#      the pool. With the role perf, N on every NUMA node first (each node's own pool under
#      /sys/devices/system/node): the kernel spreads the box's pool over its nodes, and DPDK,
#      given only -m, takes what a process's node lacks from another node, silently, while the
#      kit pins its processes to the drives' node (perf/README.md, working choice 49). With
#      --exact (scripts/vm-setup.sh --hugepages-exact N: a small machine) the pool is N exactly:
#      a larger one is brought down to N too (with the role perf each node's; pages a running
#      process holds go back when it ends)
#   4. directories: DIR (stages and runs), /var/lib/dnvtest (blobstore images and logs),
#      /var/tmp/dnvtest (mirror images)
#   5. the marker /etc/dnv-test-vm, which every staged SPDK test checks before it starts; it also
#      records N (with the role perf also hugepages_per_node=N; with --exact hugepages_exact=1)
#      and the modules, which the clean step of every run re-applies
#
# Nothing is made persistent across a reboot (no file in /etc/sysctl.d or /etc/modules-load.d):
# after a reboot the next run's clean step restores the hugepages and modules from the marker,
# and running scripts/vm-setup.sh again does the same.
set -uo pipefail
export DEBIAN_FRONTEND=noninteractive
export PATH=$PATH:/usr/sbin:/sbin
export LC_ALL=C

MARKER=/etc/dnv-test-vm
MODULES=(nvme-tcp nvme-fabrics nbd)
# Runtime libraries of the staged binaries, then the tools of the suites, among them uuid-runtime
# (uuidgen: max_growable.sh), e2fsprogs (mkfs.ext4: nbd_common.sh), xxd (test/nvmf/common.sh) and
# the lab's gRPC client of dnv's Go agents (python3-grpcio, python3-protobuf).
PACKAGES=(libaio1t64 libssl3t64 libuuid1 libnuma1 libcunit1 libncurses6 libkeyutils1
	python3 python3-yaml python3-jinja2 python3-tabulate python3-grpcio python3-protobuf jq bc fio
	nvme-cli kmod util-linux iproute2 iptables gdb rsync pciutils nftables procps uuid-runtime
	e2fsprogs xxd)
# The role perf: a kernel stack built by hand as a baseline (md RAID1, dm-thin, nvmet;
# perf/README.md)
PERF_PACKAGES=(mdadm dmsetup)
MDADM_CONF=/etc/mdadm/mdadm.conf

roles=
huge=
exact=0
vm_dir=
while (($#)); do
	case "$1" in
	--roles) roles=${2:-}; shift ;;
	--hugepages) huge=${2:-}; shift ;;
	--exact) exact=1 ;;
	--vm-dir) vm_dir=${2:-}; shift ;;
	*) echo "setup: unknown argument $1" >&2; exit 2 ;;
	esac
	shift
done
say() { printf 'setup: %s\n' "$*"; }
die() { printf 'setup: ERROR: %s\n' "$*" >&2; exit 1; }
((EUID == 0)) || die "run as root"
[[ $roles =~ ^(blobstore|mirror|perf)(,(blobstore|mirror|perf))*$ ]] || die "--roles must be blobstore, mirror and/or perf"
perf=0
[[ ,$roles, == *,perf,* ]] && perf=1
# the role perf lets the kit build its baseline kernel stack (md, dm, nvmet) on this kernel:
# never the WSL2 kernel, which the build host and every lane distro share
if ((perf)) && [[ $(cat /proc/sys/kernel/osrelease 2> /dev/null) == *[Mm]icrosoft* ]]; then
	die "the role perf is for the kit's own machine; this is a WSL2 kernel ($(uname -r)), shared with the build host and the lane: refused"
fi
[[ $huge =~ ^[0-9]+$ ]] || die "--hugepages must be a number"
((exact == 0 || huge > 0)) || die "--exact needs --hugepages above 0"
[[ $vm_dir =~ ^/[A-Za-z0-9._/-]+$ && $vm_dir == /*/* && $vm_dir != *..* ]] || die "--vm-dir must be an absolute directory"

. /etc/os-release 2> /dev/null
say "machine: ${PRETTY_NAME:-unknown OS}, kernel $(uname -r), $(nproc) vCPUs, $(awk '/^MemTotal:/ { printf "%d MiB", $2 / 1024 }' /proc/meminfo)"
[[ ${ID:-} == ubuntu ]] || say "WARNING: not Ubuntu; only Ubuntu 26.04 was tested"
[[ ${VERSION_ID:-} == 26.04 ]] || say "note: only Ubuntu 26.04 was tested (this is ${VERSION_ID:-?})"
if grep -qw avx2 /proc/cpuinfo; then say "CPU has AVX2 (x86-64-v3 builds run here)"; else say "WARNING: no AVX2: x86-64-v3 builds cannot run here"; fi

# --- 1. packages -----------------------------------------------------------------------------------
if ((perf)); then
	PACKAGES+=("${PERF_PACKAGES[@]}")
	# every module the kit's kernel stack loads (stacks/kernel.py MODULES; the perf preflight
	# checks nvmet, nvmet_tcp, raid1 and dm_thin_pool), not only nvmet_tcp
	kmissing=()
	for m in nvmet nvmet_tcp nvme_tcp raid1 dm_thin_pool; do
		[[ -d /sys/module/$m ]] || modinfo -n "$m" > /dev/null 2>&1 || kmissing+=("$m")
	done
	if ((${#kmissing[@]})); then
		PACKAGES+=("linux-modules-extra-$(uname -r)")
		say "${kmissing[*]} not available in kernel $(uname -r): adding its extra modules package"
	fi
	# before mdadm's package: its udev rule and its boot scripts read this file
	if [[ -f $MDADM_CONF ]] && grep -qx 'AUTO -all' "$MDADM_CONF"; then
		say "$MDADM_CONF: AUTO -all present"
	else
		mkdir -p "${MDADM_CONF%/*}" &&
			printf '# dnv perf (dataplane scripts/vm/setup.sh): never assemble an array by itself\nAUTO -all\n' >> "$MDADM_CONF" ||
			die "cannot write $MDADM_CONF"
		say "$MDADM_CONF: AUTO -all added (no array is assembled by udev or at boot)"
	fi
fi
installed() { dpkg-query -W -f='${db:Status-Abbrev}' "$1" 2> /dev/null | grep -q '^[ih]i'; }
missing=()
for p in "${PACKAGES[@]}"; do installed "$p" || missing+=("$p"); done
gnu_swap=()
if dd --version 2> /dev/null | head -n 1 | grep -q uutils; then
	gnu_swap=(coreutils-from-gnu coreutils-from-uutils-)
fi
# apt_get ARG...: apt-get, quiet; its whole output only when it fails
apt_get() {
	local out
	if out=$(apt-get "$@" < /dev/null 2>&1); then
		printf '%s\n' "$out" | grep -E 'newly installed|^E:|^W:' | sed 's/^/setup:   apt: /'
		return 0
	fi
	printf '%s\n' "$out" | tail -n 40 | sed 's/^/setup:   apt: /'
	return 1
}
if ((${#missing[@]} || ${#gnu_swap[@]})); then
	apt_get update || die "apt-get update failed"
fi
if ((${#missing[@]})); then
	say "installing: ${missing[*]}"
	apt_get install -y "${missing[@]}" || die "apt-get install failed"
else
	say "packages: all ${#PACKAGES[@]} present"
fi
if ((${#gnu_swap[@]})); then
	# Both are Ubuntu's "Essential" switch packages over the installed gnu-coreutils and
	# rust-coreutils: apt refuses the swap under -y without --allow-remove-essential.
	say "switching coreutils from uutils to GNU: ${gnu_swap[*]}"
	apt_get install -y --allow-remove-essential "${gnu_swap[@]}" || die "apt-get install ${gnu_swap[*]} failed"
fi
hash -r
say "dd: $(dd --version 2> /dev/null | head -n 1)"
dd --version 2> /dev/null | head -n 1 | grep -q uutils && die "dd is still uutils' (its O_DIRECT IO fails)"

# --- 2. modules ------------------------------------------------------------------------------------
for m in "${MODULES[@]}"; do
	if [[ -d /sys/module/${m//-/_} ]]; then
		say "module $m: loaded"
	else
		modprobe "$m" || die "modprobe $m failed"
		say "module $m: loaded now"
	fi
done

# --- 3. hugepages ----------------------------------------------------------------------------------
HP_2M=/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages
[[ -w $HP_2M ]] || die "this kernel has no 2 MiB hugepage pool ($HP_2M); the suites need 2 MiB hugepages"
# hp_pool FILE WHERE LOWER: the 2 MiB pool of FILE (an nr_hugepages file; WHERE names it in the
# messages: "" the box's, " on nodeN" a node's) raised to $huge when below, never shrunk; with
# LOWER 1 (--exact) also brought down to $huge when above
hp_pool() {
	local f=$1 where=$2 lower=$3 cur got how=
	((lower)) && how=' exactly'
	cur=$(cat "$f")
	if ((cur < huge || (lower && cur > huge))); then
		echo "$huge" > "$f"
		got=$(cat "$f")
		say "hugepages$where: $cur -> $got (asked for $huge$how)"
		if ((got < huge)); then
			say "WARNING: the kernel gave only $got hugepages$where (memory fragmented? reboot the VM and run vm-setup.sh again)"
		elif ((got > huge)); then
			say "WARNING: $got hugepages$where are left, not $huge (pages a running process holds go back when it ends)"
		fi
	elif ((lower)); then
		say "hugepages$where: $cur reserved (exactly $huge)"
	else
		say "hugepages$where: $cur reserved (need $huge; never shrunk)"
	fi
}
per_node=
if ((perf)); then
	# the role perf: N on every NUMA node (above); the box's pool is then their sum, so with
	# --exact each node's pool is made exact and the box's only raised below
	per_node=$huge
	for nd in /sys/devices/system/node/node[0-9]*; do
		f=$nd/hugepages/hugepages-2048kB/nr_hugepages
		[[ -w $f ]] || continue
		hp_pool "$f" " on ${nd##*/}" "$exact"
	done
fi
hp_pool "$HP_2M" "" $((exact && !perf))
if ! mountpoint -q /dev/hugepages; then
	mkdir -p /dev/hugepages
	mount -t hugetlbfs nodev /dev/hugepages || die "cannot mount hugetlbfs on /dev/hugepages"
	say "hugetlbfs mounted on /dev/hugepages"
fi

# --- 4. directories --------------------------------------------------------------------------------
for d in "$vm_dir" /var/lib/dnvtest /var/tmp/dnvtest; do
	if [[ -d $d ]]; then
		say "directory $d: exists"
	else
		mkdir -p "$d" && chmod 0755 "$d" && say "directory $d: created"
	fi
done

# --- 5. marker -------------------------------------------------------------------------------------
cat > "$MARKER.tmp" << EOF
# This machine is a dedicated dnv test VM: SPDK test programs may run here.
# Written by dataplane scripts/vm-setup.sh. Every staged SPDK test refuses to start without
# this file; delete it to stop all of them. The clean step of every run re-applies the hugepage
# count and the modules below.
roles=$roles
hugepages=$huge
hugepages_per_node=$per_node
hugepages_exact=$exact
modules=$(
	IFS=,
	echo "${MODULES[*]}"
)
vm_dir=$vm_dir
written=$(date -u +%Y-%m-%dT%H:%M:%SZ)
EOF
chmod 0644 "$MARKER.tmp" && mv "$MARKER.tmp" "$MARKER" || die "cannot write $MARKER"
say "marker $MARKER: roles=$roles hugepages=$huge hugepages_exact=$exact"
say "hugepages now: $(awk '/HugePages_Total/ { t = $2 } /HugePages_Free/ { f = $2 } END { printf "%d total, %d free", t, f }' /proc/meminfo)"
say "done"
