#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Prepare the test VM for the dnv_mirror harness. Run it ON THE DESKTOP,
# after the build. It is idempotent: run it again after every rebuild.
#
#   1. copies the sanitizer runtimes dnv_tgt was linked with (libasan,
#      libubsan) into build/vmlib (the VM has no compiler);
#   2. installs on the VM, with apt-get, only what the harness needs
#      (python3, rsync, nftables) if it is missing;
#   3. rsyncs build/, python/, test/harness/, spdk/scripts/, spdk/python/
#      (and the two headers spdk/scripts/setup.sh reads) to the VM at the
#      same absolute paths, without object files;
#   4. copies any other shared library dnv_tgt needs that the VM lacks;
#   5. reserves hugepages on the VM with spdk/scripts/setup.sh
#      (HUGEMEM MB, no PCI device is bound: PCI_ALLOWED=none);
#   6. prints a summary.
#
# Environment: VM (default yupeng@192.168.122.70), HUGEMEM (default 4096).

set -euo pipefail

VM=${VM:-yupeng@192.168.122.70}
HUGEMEM=${HUGEMEM:-4096}
ROOT=/home/yupeng/tasks/dnv/mirror
BIN=$ROOT/build/bin/dnv_tgt
VMLIB=$ROOT/build/vmlib
SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10)

log() { printf '[vm_setup] %s\n' "$*"; }
die() {
	printf '[vm_setup] ERROR: %s\n' "$*" >&2
	exit 1
}
vm() { ssh "${SSH_OPTS[@]}" "$VM" "$@"; }

[[ $(hostname -I 2> /dev/null || true) != *192.168.122.70* ]] || die "run this on the desktop, not on the VM"
[[ -x $BIN ]] || die "$BIN is not built yet (build on the desktop first)"
[[ -f $ROOT/python/dnv_rpc.py ]] || die "$ROOT/python/dnv_rpc.py is missing"
command -v rsync > /dev/null || die "rsync is not installed on the desktop"
vm true || die "cannot ssh to $VM"

# --- 1. sanitizer runtimes -------------------------------------------------
mkdir -p "$VMLIB"
for lib in libasan.so.8 libubsan.so.1; do
	# Prefer the exact file the binary resolves on the desktop.
	src=$(ldd "$BIN" | awk -v l="$lib" '$1 == l { print $3 }')
	if [[ -z $src || ! -e $src ]]; then
		src=$(gcc -print-file-name="$lib")
	fi
	[[ $src == /* && -e $src ]] || die "cannot find $lib on the desktop (gcc -print-file-name=$lib)"
	cp -L "$src" "$VMLIB/$lib"
	log "sanitizer runtime $lib <- $src"
done

# --- 2. packages on the VM -------------------------------------------------
need=()
vm 'command -v python3' > /dev/null || need+=(python3)
vm 'command -v rsync' > /dev/null || need+=(rsync)
vm 'command -v nft || command -v iptables' > /dev/null || need+=(nftables)
if ((${#need[@]})); then
	log "installing on the VM: ${need[*]}"
	vm "sudo DEBIAN_FRONTEND=noninteractive apt-get update -qq && \
		sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq ${need[*]}"
else
	log "VM already has python3, rsync and nft/iptables"
fi

# --- 3. files --------------------------------------------------------------
vm "mkdir -p $ROOT/build $ROOT/python $ROOT/test/harness $ROOT/spdk/scripts $ROOT/spdk/python \
	$ROOT/spdk/include/spdk $ROOT/spdk/module/bdev/gpt $ROOT/results/vm"
RSYNC=(rsync -a --delete -e "ssh ${SSH_OPTS[*]}"
	--exclude '*.o' --exclude '*.d' --exclude '*.a' --exclude '*.gcno' --exclude '*.gcda'
	--exclude '__pycache__' --exclude '*.pyc')
sync_dir() {
	log "rsync $1"
	"${RSYNC[@]}" "$ROOT/$1/" "$VM:$ROOT/$1/"
}
sync_dir build
sync_dir python
sync_dir test/harness
sync_dir spdk/scripts
sync_dir spdk/python
# spdk/scripts/setup.sh reads these two headers.
rsync -a -e "ssh ${SSH_OPTS[*]}" "$ROOT/spdk/include/spdk/pci_ids.h" "$VM:$ROOT/spdk/include/spdk/"
rsync -a -e "ssh ${SSH_OPTS[*]}" "$ROOT/spdk/module/bdev/gpt/gpt.h" "$VM:$ROOT/spdk/module/bdev/gpt/"

# --- 4. other shared libraries the VM lacks --------------------------------
for round in 1 2 3; do
	missing=$(vm "LD_LIBRARY_PATH=$VMLIB ldd $BIN || true" | awk '/not found/ { print $1 }' | sort -u)
	[[ -n $missing ]] || break
	for lib in $missing; do
		path=$(ldd "$BIN" | awk -v l="$lib" '$1 == l { print $3 }')
		[[ -n $path && -e $path ]] || die "the VM lacks $lib and the desktop does not resolve it either"
		cp -L "$path" "$VMLIB/"
		log "the VM lacks $lib: copying $path"
	done
	"${RSYNC[@]}" "$VMLIB/" "$VM:$VMLIB/"
done
still=$(vm "LD_LIBRARY_PATH=$VMLIB ldd $BIN || true" | awk '/not found/ { print $1 }' | sort -u)
[[ -z $still ]] || die "still missing on the VM: $still"

# --- 5. hugepages ----------------------------------------------------------
log "reserving ${HUGEMEM} MB of hugepages on the VM (no PCI device is bound)"
vm "sudo env HUGEMEM=$HUGEMEM PCI_ALLOWED=none $ROOT/spdk/scripts/setup.sh config" | sed 's/^/[vm] /'
# Hugepage files left by SPDK processes that died without --huge-unlink.
vm 'for f in /dev/hugepages/spdk_pid*; do [ -e "$f" ] || continue; p=${f##*/spdk_pid}; p=${p%%[!0-9]*}; \
	[ -n "$p" ] && ! kill -0 "$p" 2>/dev/null && sudo rm -f "$f"; done; true'

# --- 6. summary ------------------------------------------------------------
log "summary:"
vm "set -e
	echo \"  host:        \$(hostname) (\$(uname -r)), \$(nproc) vCPU, \$(free -g | awk '/Mem:/ {print \$2}') GB\"
	echo \"  python3:     \$(python3 --version 2>&1)\"
	echo \"  firewall:    \$(command -v nft || command -v iptables)\"
	echo \"  dnv_tgt:     \$(ls -l $BIN | awk '{print \$5, \$6, \$7, \$8}')\"
	echo \"  vmlib:       \$(ls $VMLIB | tr '\n' ' ')\"
	echo \"  hugepages:   \$(awk '/HugePages_Total/ {t=\$2} /HugePages_Free/ {f=\$2} /Hugepagesize/ {s=\$2} END {printf \"%d total, %d free, %d kB each\", t, f, s}' /proc/meminfo)\"
	LD_LIBRARY_PATH=$VMLIB ldd $BIN | grep -E 'asan|ubsan' | sed 's/^/  /'
"
log "done. On the VM: $ROOT/test/harness/run_all.sh"
