#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Runs ON THE TEST VM, as root (scripts/vm-run.sh calls it before and after every run). Puts the VM
# back into a state in which a suite can start:
#
#   - kills every process whose executable (/proc/<pid>/exe) lies below the VM directory, which
#     covers dnv_tgt, the mutants, spdk_tgt, nvmf_tgt, bdevperf, bdev_svc and esnap of every
#     deployed stage. Never by command line (pkill -f would match the calling shell);
#   - undoes the baseline kernel stack that a perf run left (a registry kstack.json below
#     /var/tmp/dnvtest/perf, by the stage's perf/dnvperf/stacks/kernel.py --clean: the one beside
#     this file, or, when this file runs without a stage (`vm-run.sh clean` sends it through
#     bash -c), the newest deployed stage's under DIR/stages), before the disconnect below would
#     pull the legs from under a live md array; nothing when no registry is there, which is always
#     so on the lane (the lane's perf layout skips the kernel stack);
#   - disconnects the kernel NVMe hosts (nvme disconnect-all), unless a kernel stack is still up
#     or --keep-kernel-hosts is given (the Go-driven suites' lane mode: the lane's kernel is the
#     build host's too, and a suite disconnects only its own controllers, by host NQN);
#   - removes SPDK's sockets and lock files under /var/tmp, its files in /dev/shm and its hugepage
#     files, and deletes the nftables table "inet dnvtest" (mirror tests);
#   - brings the 2 MiB hugepage pool back to the size and loads the kernel modules that the marker
#     /etc/dnv-test-vm records (written by scripts/vm-setup.sh), so that a rebooted VM heals here:
#     a smaller pool is raised to the marker's count; a larger one is left, unless the count is
#     exact (hugepages_exact=1: vm-setup.sh --hugepages-exact, a small machine), which brings it
#     down to the count too.
#
#   clean.sh --vm-dir DIR [--keep-kernel-hosts]
#
# It touches nothing else (README.md lists what the scripts may do to a test VM), and nothing at
# all on a machine without the marker: that is not a test VM. Exit status 0; 1 when the marker is
# missing or a process could not be killed; 2 when the arguments are wrong.
set -uo pipefail

MARKER=/etc/dnv-test-vm
vm_dir=
keep_kernel_hosts=0

while (($#)); do
	case "$1" in
	--vm-dir) vm_dir=${2:-}; shift ;;
	--keep-kernel-hosts) keep_kernel_hosts=1 ;;
	-h | --help) awk 'NR >= 5 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0"; exit 0 ;;
	*) echo "clean: unknown argument $1" >&2; exit 2 ;;
	esac
	shift
done

say() { printf 'clean: %s\n' "$*"; }
die() { printf 'clean: ERROR: %s\n' "$*" >&2; exit 2; }

if [[ ! -e $MARKER ]]; then
	printf 'clean: ERROR: refusing to run: %s is missing, so this machine is not a dnv test VM; nothing was touched (scripts/vm-setup.sh prepares a test VM)\n' "$MARKER" >&2
	exit 1
fi
((EUID == 0)) || die "run as root"
vm_dir=${vm_dir%/}
[[ $vm_dir =~ ^/[A-Za-z0-9._/-]+$ && $vm_dir != *..* && $vm_dir == /*/* ]] ||
	die "--vm-dir must be an absolute directory at least two levels deep (got '$vm_dir')"
top=${vm_dir#/}
top=/${top%%/*}
case "$top" in
/home | /root | /usr | /etc | /proc | /sys | /dev | /boot | /bin | /sbin | /lib | /lib64)
	die "--vm-dir '$vm_dir' is not a directory of its own"
	;;
esac
case "$vm_dir" in
/var/lib | /var/tmp | /var | /tmp | /opt | /srv)
	die "--vm-dir '$vm_dir' is not a directory of its own"
	;;
esac
export PATH=$PATH:/usr/sbin:/sbin

marker_get() { [[ -r $MARKER ]] && sed -n "s/^$1=//p" "$MARKER" | head -n 1; }

# --- processes ----------------------------------------------------------------------------------------
pids_below() {
	local p exe
	for p in /proc/[0-9]*; do
		exe=$(readlink "$p/exe" 2> /dev/null) || continue
		exe=${exe% (deleted)}
		[[ $exe == "$vm_dir"/* ]] && printf '%s ' "${p#/proc/}"
	done
}
killed=$(pids_below)
if [[ -n $killed ]]; then
	say "killing $(wc -w <<< "$killed") process(es) running from $vm_dir: $killed"
	# shellcheck disable=SC2086 # a list of pids
	kill -9 $killed 2> /dev/null
	for _ in $(seq 50); do
		[[ -z $(pids_below) ]] && break
		sleep 0.1
	done
fi
left=$(pids_below)
rc=0
if [[ -n $left ]]; then
	say "still running after kill -9: $left"
	rc=1
fi

# --- the baseline kernel stack of a perf run (perf/README.md) ------------------------------------
# The kit writes each object of the stack to its registry before making it; kernel.py --clean REG
# removes them in reverse, then REG, and exits 0 once nothing of it is left.
KSTACK_DIR=/var/tmp/dnvtest/perf
kstack_left=0
mapfile -t kregs < <(find "$KSTACK_DIR" -maxdepth 3 -type f -name kstack.json 2> /dev/null | sort)
if ((${#kregs[@]})); then
	# kernel.py beside this file (run from a stage); else, sent through bash -c (no file, so
	# BASH_SOURCE is empty), the newest deployed stage's (kernel.py needs only python3)
	kpy=
	src=${BASH_SOURCE[0]:-}
	[[ -n $src && -f $(dirname "$src")/../../perf/dnvperf/stacks/kernel.py ]] &&
		kpy=$(dirname "$src")/../../perf/dnvperf/stacks/kernel.py
	if [[ -z $kpy ]]; then
		kpy=$(ls -1t "$vm_dir"/stages/*/dnv/perf/dnvperf/stacks/kernel.py 2> /dev/null | head -n 1)
	fi
	for reg in "${kregs[@]}"; do
		if [[ -n $kpy && -f $kpy ]] && command -v python3 > /dev/null; then
			if timeout 600 python3 -B "$kpy" --clean "$reg"; then
				say "kernel stack of $reg: undone (by $kpy)"
				continue
			fi
			say "kernel stack of $reg: the undo failed; what is left stays"
		else
			say "kernel stack registry $reg: no perf/dnvperf/stacks/kernel.py beside this clean.sh and no deployed stage under $vm_dir/stages holds one (deploy a dnv stage: scripts/vm-run.sh --stage <a dnv stage> preflight)"
		fi
		kstack_left=1
		rc=1
	done
fi

# --- kernel NVMe host, sockets, shared memory, hugepage files ------------------------------------
if ((kstack_left)); then
	say "kernel NVMe hosts left connected: a perf run's kernel stack is still up (above)"
elif ((keep_kernel_hosts)); then
	: # --keep-kernel-hosts: the kernel's NVMe hosts are left as they are
else
	command -v nvme > /dev/null && nvme disconnect-all > /dev/null 2>&1
fi
rm -f /var/tmp/*.sock /var/tmp/*.sock.lock /var/tmp/spdk*.lock /var/tmp/spdk_cpu_lock_* 2> /dev/null
rm -f /dev/shm/spdk* /dev/shm/*_trace.pid* 2> /dev/null
rm -rf /dev/hugepages/spdk* /dev/hugepages/*map_* 2> /dev/null
command -v nft > /dev/null && nft delete table inet dnvtest > /dev/null 2>&1

# --- hugepages and modules, as the marker records them -------------------------------------------
# the 2 MiB pool by its own size (/proc/sys/vm/nr_hugepages counts pages of the default size, which
# a VM booted with default_hugepagesz=1G makes 1 GiB)
HP_2M=/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages
# hp_restore FILE WANT WHERE LOWER: the pool of FILE (an nr_hugepages file; WHERE names it: "" the
# box's, " on nodeN" a node's) raised to WANT when below; with LOWER 1 (an exact count) also
# brought down to WANT when above (every process of the VM directory is gone by now)
hp_restore() {
	local f=$1 want=$2 where=$3 lower=$4 cur how=
	((lower)) && how=' exactly'
	cur=$(cat "$f")
	if ((cur < want || (lower && cur > want))); then
		echo "$want" > "$f"
		say "hugepages$where: $cur -> $(cat "$f") x 2 MiB (want $want$how)"
	fi
	return 0
}
# the role perf's pool per NUMA node first (scripts/vm/setup.sh, step 3), then the box's count;
# an exact count (hugepages_exact=1) is each node's with the role perf (the box's is then their
# sum, only raised), else the box's
exact=0
[[ $(marker_get hugepages_exact) == 1 ]] && exact=1
per_node=$(marker_get hugepages_per_node)
if [[ $per_node =~ ^[0-9]+$ ]]; then
	for nd in /sys/devices/system/node/node[0-9]*; do
		f=$nd/hugepages/hugepages-2048kB/nr_hugepages
		[[ -w $f ]] || continue
		hp_restore "$f" "$per_node" " on ${nd##*/}" "$exact"
	done
else
	per_node=
fi
want=$(marker_get hugepages)
if [[ $want =~ ^[0-9]+$ ]]; then
	if [[ ! -w $HP_2M ]]; then
		say "hugepages: this kernel has no 2 MiB pool ($HP_2M); not touched"
	else
		hp_restore "$HP_2M" "$want" "" $((exact && ${#per_node} == 0))
	fi
fi
if ! mountpoint -q /dev/hugepages; then
	mkdir -p /dev/hugepages && mount -t hugetlbfs nodev /dev/hugepages && say "mounted hugetlbfs on /dev/hugepages"
fi
mods=$(marker_get modules)
for m in ${mods//,/ } nvme-tcp; do
	modprobe "$m" 2> /dev/null || say "modprobe $m failed"
done

free=$(awk '/HugePages_Free/ { print $2 }' /proc/meminfo)
say "done; hugepages free: $free"
exit $rc
