#!/usr/bin/env bash
#
# dnv-node-prep.sh: prepares a machine for dnv_tgt
# (deploy/systemd/dnv-tgt@.service). deploy/systemd/dnv-node-prep.service
# runs it as root, with the settings of /etc/dnv/node.env in its environment:
#
#   DNV_HUGEPAGES     the count of 2 MiB hugepages the kernel reserves
#   DNV_PCIE_DRIVES   the PCI addresses of the NVMe drives to bind to
#                     vfio-pci, separated by spaces; empty for none
#
# It checks every setting first and changes nothing when one is wrong: a
# count that is no number, an address that is no PCI address of the form
# 0000:01:00.0, a device that is missing or no NVMe drive, and, for a drive
# not bound to vfio-pci yet, one in no IOMMU group, one bound to another
# driver than nvme, and one whose block devices are in use: mounted, by their
# name or by their device number (a root file system shows as /dev/root),
# used for swap, held by another device, or carrying the signature of a
# member of a ZFS pool, a btrfs, an LVM volume group or a RAID array, which
# blkid finds (a member of a multi-device btrfs or of a ZFS pool shows in no
# other way). Then it sets the hugepage count, and when the kernel finds too
# few free 2 MiB pages it drops the page cache, compacts memory and tries
# again. Last it binds each drive that is not bound to vfio-pci yet, loading
# the module first; it leaves vfio-pci as the drive's driver_override, so
# that a new probe of the drive binds it to vfio-pci again until the next
# boot. A second run with the same settings changes nothing.
#
# DNV_NODE_PREP_ROOT, unset on a machine, puts every /sys, /proc and /dev
# path under another directory, for the unit tests, which run the script over
# a tree of plain files with a blkid of their own on the PATH; under it the
# script loads no module and needs no root.

set -euo pipefail
shopt -s nullglob

root=${DNV_NODE_PREP_ROOT:-}
hp_file=$root/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages
pci=$root/sys/bus/pci
nvme_class=0x010802
hp_tries=6
probe_tries=5

log() { echo "dnv-node-prep: $*"; }
die() {
	echo "dnv-node-prep: $*" >&2
	exit 1
}

# driver_of BDF prints the name of the driver the PCI device is bound to, or
# "none".
driver_of() {
	local link=$pci/devices/$1/driver
	if [[ -e $link ]]; then
		basename "$(readlink -f "$link")"
	else
		echo none
	fi
}

# listed FILE N VALUE says whether a line of FILE has VALUE as its field N,
# counted from 1: the source of a mount in /proc/mounts, the file of a swap
# in /proc/swaps, the device number major:minor of a mount in
# /proc/self/mountinfo.
listed() {
	local -a fields
	[[ -r $1 ]] || return 1
	while read -r -a fields; do
		[[ ${fields[$2 - 1]-} == "$3" ]] && return 0
	done < "$1"
	return 1
}

# signature DEV prints the type of the signature blkid's low-level probe finds
# on the block device node DEV, "ambivalent" for several, and nothing for
# none.
signature() {
	local out rc=0
	out=$(blkid -p -o value -s TYPE "$1" 2> /dev/null) || rc=$?
	case $rc in
	0) echo "$out" ;;
	2) ;;
	8) echo ambivalent ;;
	*) die "blkid cannot probe $1 (status $rc)" ;;
	esac
}

# drive_users BDF prints, separated by commas, the uses of the block devices
# of the NVMe drive at BDF and of their partitions: a mount, a swap, a device
# that holds it, a signature of a volume's member. It prints nothing for a
# drive in no use. Its namespaces are the visible block devices of the
# drive's NVMe subsystem, as the kernel's native multipath shows them.
drive_users() {
	local bdf=$1 ctrl sub="" blk name dev holder majmin sig
	local -a devs=() used=()
	for ctrl in "$root"/sys/class/nvme/nvme*; do
		[[ -r $ctrl/address && $(< "$ctrl/address") == "$bdf" ]] || continue
		[[ -r $ctrl/subsysnqn ]] && sub=$(< "$ctrl/subsysnqn")
		break
	done
	[[ -n $sub ]] || return 0
	for blk in "$root"/sys/block/nvme*; do
		[[ -r $blk/hidden && $(< "$blk/hidden") == 1 ]] && continue
		[[ -r $blk/device/subsysnqn && $(< "$blk/device/subsysnqn") == "$sub" ]] || continue
		name=${blk##*/}
		devs+=("$blk")
		for dev in "$blk/$name"*; do
			[[ -d $dev ]] && devs+=("$dev")
		done
	done
	if ((${#devs[@]} > 0)); then
		command -v blkid > /dev/null ||
			die "no blkid, which the check of a drive's signatures needs"
	fi
	for dev in "${devs[@]}"; do
		name=${dev##*/}
		for holder in "$dev"/holders/*; do
			used+=("$name held by ${holder##*/}")
		done
		majmin=""
		[[ -r $dev/dev ]] && majmin=$(< "$dev/dev")
		if listed "$root/proc/mounts" 1 "/dev/$name" ||
			{ [[ -n $majmin ]] && listed "$root/proc/self/mountinfo" 3 "$majmin"; }; then
			used+=("$name mounted")
		fi
		if listed "$root/proc/swaps" 1 "/dev/$name"; then
			used+=("$name used for swap")
		fi
		# A command substitution does not inherit set -e. A member of a
		# volume made of several devices, the second device of a btrfs or a
		# device of a ZFS pool, shows neither as a mount nor as a holder.
		sig=$(signature "$root/dev/$name") || exit 1
		case $sig in
		zfs_member | btrfs | LVM2_member | *_raid_member)
			used+=("$name carries a $sig signature")
			;;
		ambivalent)
			used+=("$name carries several signatures")
			;;
		esac
	done
	if ((${#used[@]} > 0)); then
		local IFS=,
		echo "${used[*]}"
	fi
}

# check_drive BDF refuses a drive the script must not bind.
check_drive() {
	local bdf=$1 dev=$pci/devices/$1 class drv users hint=""
	[[ -e $dev ]] || die "$bdf: no such PCI device"
	class=$(< "$dev/class")
	[[ $class == "$nvme_class" ]] ||
		die "$bdf: a device of class $class, not an NVMe drive ($nvme_class)"
	drv=$(driver_of "$bdf")
	[[ $drv == vfio-pci ]] && return 0
	[[ -e $dev/iommu_group ]] ||
		die "$bdf: in no IOMMU group; vfio-pci needs the IOMMU on, in the firmware and on the kernel's command line"
	[[ $drv == nvme || $drv == none ]] ||
		die "$bdf: bound to the driver $drv, neither nvme nor vfio-pci; not unbound"
	users=$(drive_users "$bdf")
	[[ -n $users ]] || return 0
	if [[ $users == *signature* ]]; then
		hint="; wipefs erases a signature that no longer serves"
	fi
	die "$bdf: in use ($users); not unbound$hint"
}

set_hugepages() {
	local want=$1 cur got try
	cur=$(< "$hp_file")
	if ((cur == want)); then
		log "hugepages: $cur x 2 MiB, as set"
		return 0
	fi
	for ((try = 1; try <= hp_tries; try++)); do
		echo "$want" > "$hp_file"
		got=$(< "$hp_file")
		if ((got >= want)); then
			log "hugepages: $cur -> $got x 2 MiB"
			return 0
		fi
		log "hugepages: $got of $want x 2 MiB after try $try"
		((try < hp_tries)) || break
		sync
		echo 3 > "$root/proc/sys/vm/drop_caches"
		if [[ -w $root/proc/sys/vm/compact_memory ]]; then
			echo 1 > "$root/proc/sys/vm/compact_memory"
		fi
		sleep 1
	done
	die "hugepages: the kernel found $got of $want free 2 MiB pages; free memory, or lower DNV_HUGEPAGES with the roles' DNV_TGT_MEM_MB"
}

load_vfio() {
	[[ -d $pci/drivers/vfio-pci ]] && return 0
	if [[ -z $root ]]; then
		modprobe vfio-pci || die "cannot load the module vfio-pci"
	fi
	[[ -d $pci/drivers/vfio-pci ]] || die "the driver vfio-pci is not loaded"
}

bind_drive() {
	local bdf=$1 dev=$pci/devices/$1 drv try
	drv=$(driver_of "$bdf")
	if [[ $drv == vfio-pci ]]; then
		log "$bdf: bound to vfio-pci already"
		return 0
	fi
	if [[ $drv != none ]]; then
		{ echo "$bdf" > "$dev/driver/unbind"; } 2> /dev/null ||
			die "$bdf: cannot unbind it from $drv"
	fi
	echo vfio-pci > "$dev/driver_override"
	for ((try = 1; try <= probe_tries; try++)); do
		{ echo "$bdf" > "$pci/drivers_probe"; } 2> /dev/null || true
		[[ -e $pci/drivers/vfio-pci/$bdf ]] && break
		sleep 0.5
	done
	[[ -e $pci/drivers/vfio-pci/$bdf ]] ||
		die "$bdf: not bound to vfio-pci after its probe; the kernel's log says why"
	log "$bdf: $drv -> vfio-pci"
}

main() {
	local want bdf
	local -a words=() drives=()
	(($# == 0)) || die "takes no arguments; its settings come from the environment"
	if [[ -z $root && $EUID -ne 0 ]]; then
		die "run it as root"
	fi
	want=${DNV_HUGEPAGES-}
	[[ $want =~ ^[0-9]+$ ]] ||
		die "DNV_HUGEPAGES is \"$want\", not a count of 2 MiB hugepages"
	want=$((10#$want))
	[[ -w $hp_file ]] || die "this kernel has no pool of 2 MiB hugepages ($hp_file)"
	read -r -a words <<< "${DNV_PCIE_DRIVES-}"
	for bdf in "${words[@]}"; do
		bdf=${bdf,,}
		[[ $bdf =~ ^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$ ]] ||
			die "DNV_PCIE_DRIVES: \"$bdf\" is no PCI address of the form 0000:01:00.0"
		check_drive "$bdf"
		drives+=("$bdf")
	done

	set_hugepages "$want"
	if ((${#drives[@]} == 0)); then
		log "no pcie drive to bind"
		return 0
	fi
	load_vfio
	for bdf in "${drives[@]}"; do
		bind_drive "$bdf"
	done
}

main "$@"
