#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Prepare the test VM(s) of local.env for the dnv suites. Runs on the build host and acts on the
# VM over ssh (key-based, batch mode; the VM user needs passwordless sudo and the VM needs apt
# access). Safe to repeat. Never starts SPDK.
#
#   scripts/vm-setup.sh [--vm blobstore|mirror|both] [--dry-run]
#
#   --vm both       (default) DNV_TEST_VM for the blobstore suites and DNV_TEST_VM_MIRROR for the
#                   mirror suites; a VM that serves both gets the larger hugepage pool
#   --vm blobstore  only DNV_TEST_VM
#   --vm mirror     only the mirror VM (DNV_TEST_VM_MIRROR, else DNV_TEST_VM)
#   --dry-run       print what would run on which VM, change nothing
#
# On the VM (scripts/vm/setup.sh, sent in the ssh command line): packages, GNU coreutils, the
# modules nvme-tcp nvme-fabrics nbd, hugepages (blobstore 4096, mirror 2048 x 2 MiB, never shrunk),
# the directories DNV_VM_DIR, /var/lib/dnvtest and /var/tmp/dnvtest, and the marker
# /etc/dnv-test-vm without which no staged SPDK test starts. Nothing is made persistent across a
# reboot; the clean step of every vm-run.sh call restores hugepages and modules from the marker.
set -euo pipefail

DNV_PROG=vm-setup.sh
# shellcheck source=lib/common.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

usage() { awk 'NR >= 5 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0"; }

which=both
while (($#)); do
	case "$1" in
	--vm) which=${2:?--vm needs blobstore, mirror or both}; shift ;;
	--dry-run) export DNV_DRY_RUN=1 ;;
	-h | --help) usage; exit 0 ;;
	*) usage >&2; die "unknown argument '$1'" ;;
	esac
	shift
done
case "$which" in blobstore | mirror | both) ;; *) die "--vm must be blobstore, mirror or both" ;; esac

dnv_load_env
HUGE_BLOBSTORE=4096
HUGE_MIRROR=2048

bs_addr=$(dnv_vm_addr blobstore)
mi_addr=$(dnv_vm_addr mirror)

targets=()
case "$which" in
blobstore) targets=("$bs_addr") ;;
mirror) targets=("$mi_addr") ;;
both)
	targets=("$bs_addr")
	[[ $mi_addr != "$bs_addr" ]] && targets+=("$mi_addr")
	;;
esac

rc=0
for addr in "${targets[@]}"; do
	roles=() huge=0 label=
	if [[ $addr == "$bs_addr" ]]; then roles+=(blobstore); huge=$HUGE_BLOBSTORE; label=blobstore-vm; fi
	if [[ $addr == "$mi_addr" ]]; then
		roles+=(mirror)
		((huge >= HUGE_MIRROR)) || huge=$HUGE_MIRROR
		[[ -n $label ]] && label=$label+mirror-vm || label=mirror-vm
	fi
	role_list=$(
		IFS=,
		echo "${roles[*]}"
	)
	say "== $label (roles $role_list, $huge hugepages, VM directory $DNV_VM_DIR)"
	if [[ ${DNV_DRY_RUN:-0} != 1 ]]; then
		if ! vm_ssh "$addr" true; then
			warn "$label: ssh in batch mode failed (address in local.env; key-based login needed)"
			rc=1
			continue
		fi
		if ! vm_ssh "$addr" 'sudo -n true'; then
			warn "$label: sudo needs a password there (passwordless sudo is required)"
			rc=1
			continue
		fi
	fi
	if vm_script "$addr" "$DNV_ROOT/scripts/vm/setup.sh" --roles "$role_list" --hugepages "$huge" --vm-dir "$DNV_VM_DIR" 2>&1 |
		sed "s/^/[$label] /"; then
		if [[ ${DNV_DRY_RUN:-0} == 1 ]]; then say "$label: dry run, nothing done"; else say "$label: ready"; fi
	else
		warn "$label: setup failed (output above)"
		rc=1
	fi
done
exit $rc
