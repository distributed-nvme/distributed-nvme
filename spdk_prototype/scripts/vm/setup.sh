#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Runs ON THE TEST VM, as root; scripts/vm-setup.sh sends it from the build host. Prepares a
# dedicated machine for the dnv test suites. Safe to repeat: it only does what is missing.
#
#   setup.sh --roles blobstore[,mirror] --hugepages N --vm-dir DIR
#
#   1. packages (apt-get): the runtime libraries of the binaries and the test tools, and GNU
#      coreutils in place of Ubuntu 26.04's uutils (whose dd fails every O_DIRECT IO)
#   2. kernel modules nvme-tcp, nvme-fabrics, nbd
#   3. hugepages: N x 2 MiB through /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages (never
#      shrunk; not /proc/sys/vm/nr_hugepages, which counts pages of the default size), hugetlbfs
#      mounted on /dev/hugepages. SPDK's setup.sh is not used: its reset and cleanup actions empty
#      the pool.
#   4. directories: DIR (stages and runs), /var/lib/dnvtest (blobstore images and logs),
#      /var/tmp/dnvtest (mirror images)
#   5. the marker /etc/dnv-test-vm, which every staged SPDK test checks before it starts; it also
#      records N and the modules, which the clean step of every run re-applies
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
# Runtime libraries of the staged binaries, then the tools of the suites. The list of the old VM setup, plus
# uuid-runtime (uuidgen: max_growable.sh), e2fsprogs (mkfs.ext4: nbd_common.sh) and xxd
# (test/nvmf/common.sh).
PACKAGES=(libaio1t64 libssl3t64 libuuid1 libnuma1 libcunit1 libncurses6 libkeyutils1
	python3 python3-yaml python3-jinja2 python3-tabulate jq bc fio nvme-cli kmod util-linux iproute2
	iptables gdb rsync pciutils nftables procps uuid-runtime e2fsprogs xxd)

roles=
huge=
vm_dir=
while (($#)); do
	case "$1" in
	--roles) roles=${2:-}; shift ;;
	--hugepages) huge=${2:-}; shift ;;
	--vm-dir) vm_dir=${2:-}; shift ;;
	*) echo "setup: unknown argument $1" >&2; exit 2 ;;
	esac
	shift
done
say() { printf 'setup: %s\n' "$*"; }
die() { printf 'setup: ERROR: %s\n' "$*" >&2; exit 1; }
((EUID == 0)) || die "run as root"
[[ $roles =~ ^(blobstore|mirror)(,(blobstore|mirror))*$ ]] || die "--roles must be blobstore and/or mirror"
[[ $huge =~ ^[0-9]+$ ]] || die "--hugepages must be a number"
[[ $vm_dir =~ ^/[A-Za-z0-9._/-]+$ && $vm_dir == /*/* && $vm_dir != *..* ]] || die "--vm-dir must be an absolute directory"

. /etc/os-release 2> /dev/null
say "machine: ${PRETTY_NAME:-unknown OS}, kernel $(uname -r), $(nproc) vCPUs, $(awk '/^MemTotal:/ { printf "%d MiB", $2 / 1024 }' /proc/meminfo)"
[[ ${ID:-} == ubuntu ]] || say "WARNING: not Ubuntu; only Ubuntu 26.04 was tested"
[[ ${VERSION_ID:-} == 26.04 ]] || say "note: only Ubuntu 26.04 was tested (this is ${VERSION_ID:-?})"
if grep -qw avx2 /proc/cpuinfo; then say "CPU has AVX2 (x86-64-v3 builds run here)"; else say "WARNING: no AVX2: x86-64-v3 builds cannot run here"; fi

# --- 1. packages -----------------------------------------------------------------------------------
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
cur=$(cat "$HP_2M")
if ((cur < huge)); then
	echo "$huge" > "$HP_2M"
	got=$(cat "$HP_2M")
	say "hugepages: $cur -> $got (asked for $huge)"
	((got >= huge)) || say "WARNING: the kernel gave only $got hugepages (memory fragmented? reboot the VM and run vm-setup.sh again)"
else
	say "hugepages: $cur reserved (need $huge; never shrunk)"
fi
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
# Written by spdk_prototype scripts/vm-setup.sh. Every staged SPDK test refuses to start without
# this file; delete it to stop all of them. The clean step of every run re-applies the hugepage
# count and the modules below.
roles=$roles
hugepages=$huge
modules=$(
	IFS=,
	echo "${MODULES[*]}"
)
vm_dir=$vm_dir
written=$(date -u +%Y-%m-%dT%H:%M:%SZ)
EOF
chmod 0644 "$MARKER.tmp" && mv "$MARKER.tmp" "$MARKER" || die "cannot write $MARKER"
say "marker $MARKER: roles=$roles hugepages=$huge"
say "hugepages now: $(awk '/HugePages_Total/ { t = $2 } /HugePages_Free/ { f = $2 } END { printf "%d total, %d free", t, f }' /proc/meminfo)"
say "done"
