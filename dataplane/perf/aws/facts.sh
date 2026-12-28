#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# The facts of an AWS instance for the run's folder (perf/aws/README.md). Runs ON THE INSTANCE as
# root; the build host sends it over ssh and keeps what it writes to stdout, one gzipped tar:
#
#   ssh $DNV_SSH_OPTS "$DNV_TEST_VM" 'sudo bash -s -- LABEL [--trim-test]' \
#       < perf/aws/facts.sh > results/aws/<run>/facts-LABEL.tar.gz
#
# (perf/aws/aws_plan.py prints the exact command.) LABEL (e.g. "before", "after": before and
# after the setup role) names the tar's one folder, facts-LABEL/, which holds a file per fact and
#   index.txt     each file, the exit status of the command that wrote it ("missing": the tool
#                 is not installed) and the command
#   summary.txt   per NVMe namespace: the controller's model, the LBA formats (the one in use
#                 marked), OACS (whether Format NVM is advertised), ONCS, VWC, MDTS, AWUPF,
#                 NAWUPF, DLFEAT, and AWS's torn write prevention fields NTWPU, NTWPG and
#                 NTWPB, decoded: AWS gives them as bytes 256 to 263 "from the beginning of the
#                 NVMe namespace vendor-specific data", which starts at byte 384 of the
#                 namespace's Identify data, so bytes 640 to 647 of its raw data (little-endian
#                 16, 16 and 32 bits, zero-based counts of logical blocks; NTWPB 0: no boundary)
# The facts: nvme id-ctrl and id-ns as JSON (and -H) of every controller and namespace, the raw
# Identify data of the instance-store namespaces and controllers (nvme -b, hex-dumped with od);
# lsblk with the logical and physical sector sizes; /sys/block/<drive>/queue/*; the NVMe
# controllers in lspci -nn and in sysfs with their IOMMU groups, NUMA nodes and drivers, and
# every IOMMU group; uname -r and /proc/cmdline; the lockdown state; whether modinfo finds nvmet,
# nvmet_tcp, nvme_tcp, raid1, dm_thin_pool, vfio_pci and uio_pci_generic; the frequency driver
# and governor of each CPU (or that the machine has no frequency control); lscpu and lscpu
# -p=CPU,CORE,SOCKET,NODE; the root line of /proc/mounts, findmnt / and the root's block device
# as sysfs resolves it; the NVMe interrupt lines of /proc/interrupts with each one's effective
# affinity, and whether irqbalance runs; dpkg's kernel packages; free -m and the hugepages of
# each NUMA node.
#
# Read-only: it writes below its own temporary folder only, which it removes at the end; the one
# exception is --trim-test. It needs nothing the stock Ubuntu image lacks (bash, coreutils,
# util-linux, kmod, python3, tar): a tool that is missing there (nvme-cli, lspci before the setup
# role) is recorded as missing, and sysfs is read instead where it can be; it installs nothing.
# It reads no secret: no environment, no instance metadata, no user data, no key. Exit status 0
# even when a read fails (index.txt records it); 2 for a wrong argument (nothing written).
#
# --trim-test: one behaviour of the instance-store drive, for the record (the lab writes every
# new side before it reads it): on the first namespace whose controller's model is the instance
# store's (INSTANCE_MODEL), and never on the root disk: it refuses a drive that holds the root
# file system, is mounted or used as swap, has partitions or holders (md, dm), or whose model is
# any other. It reads the first MiB (O_DIRECT), writes a known pattern there, discards that MiB
# (the BLKDISCARD ioctl, as blkdiscard -o 0 -l 1MiB does), reads it back, and records in
# trim-test.txt whether the read gives the pattern, zeros, ones, or other bytes (per 4 KiB
# block). Python, because Ubuntu 26.04's default dd (uutils) fails O_DIRECT IO. The MiB is left
# discarded: the drive holds nothing of the run's yet (an instance store starts empty).

INSTANCE_MODEL='Amazon EC2 NVMe Instance Storage'
MODULES='nvmet nvmet_tcp nvme_tcp raid1 dm_thin_pool vfio_pci uio_pci_generic'
TMO=120

# rec FILE CMD [ARG...]: CMD's stdout and stderr into $out/FILE, its exit status into index.txt
rec() {
	local f=$1 rc
	shift
	if ! command -v "$1" > /dev/null 2>&1; then
		printf 'missing: %s is not installed\n' "$1" > "$out/$f"
		printf '%-40s %-8s %s\n' "$f" missing "$*" >> "$out/index.txt"
		return 0
	fi
	timeout "$TMO" "$@" > "$out/$f" 2>&1
	rc=$?
	printf '%-40s rc=%-5s %s\n' "$f" "$rc" "$*" >> "$out/index.txt"
	return 0
}

# note FILE WHAT: a line written by this script itself into index.txt
note() { printf '%-40s %-8s %s\n' "$1" script "$2" >> "$out/index.txt"; }

# show PATH...: "PATH: value" of each readable file (sysfs), "PATH: (unreadable)" otherwise
show() {
	local p v
	for p in "$@"; do
		[[ -e $p ]] || continue
		if v=$(timeout 10 cat "$p" 2> /dev/null); then
			printf '%s: %s\n' "$p" "${v//$'\n'/ }"
		else
			printf '%s: (unreadable)\n' "$p"
		fi
	done
}

trim() { # trim TEXT: TEXT without leading and trailing blanks
	local s=$1
	s=${s#"${s%%[![:space:]]*}"}
	s=${s%"${s##*[![:space:]]}"}
	printf '%s' "$s"
}

namespaces() { # the NVMe namespaces' block device names (nvme0n1 ...)
	local p n
	for p in /sys/block/nvme*; do
		n=${p##*/}
		[[ $n =~ ^nvme[0-9]+n[0-9]+$ ]] && printf '%s\n' "$n"
	done
}

controllers() { # the NVMe controllers' names (nvme0 ...)
	local p n
	for p in /sys/class/nvme/nvme*; do
		n=${p##*/}
		[[ $n =~ ^nvme[0-9]+$ ]] && printf '%s\n' "$n"
	done
}

ns_model() { # ns_model NS: the model string of the namespace's controller
	local n=$1 m=
	[[ -r /sys/block/$n/device/model ]] && m=$(cat "/sys/block/$n/device/model" 2> /dev/null)
	[[ -z $m && -r /sys/class/nvme/${n%n*}/model ]] && m=$(cat "/sys/class/nvme/${n%n*}/model" 2> /dev/null)
	trim "$m"
}

# root_disks: the block device(s) under the root file system, by the device number sysfs gives
# for every mount of "/" (/proc/self/mountinfo), whatever the mount table calls the source
# (/dev/root included); the whole disk of a partition. Nothing when it cannot be resolved.
root_disks() {
	local majmin p
	while read -r majmin; do
		p=$(readlink -f "/sys/dev/block/$majmin" 2> /dev/null) || continue
		[[ -n $p && -e $p ]] || continue
		if [[ -e $p/partition ]]; then p=${p%/*}; fi
		printf '%s\n' "${p##*/}"
	done < <(awk '$5 == "/" { print $3 }' /proc/self/mountinfo)
}

facts_system() {
	rec uname.txt uname -a
	rec kernel-release.txt uname -r
	rec cmdline.txt cat /proc/cmdline
	rec os-release.txt cat /etc/os-release
	rec lockdown.txt cat /sys/kernel/security/lockdown
	rec dd-version.txt dd --version
	rec systemd-version.txt systemctl --version
	rec dpkg-kernel.txt dpkg-query -W -f '${db:Status-Abbrev} ${Package} ${Version}\n' 'linux-*'
	rec lsmod.txt lsmod
	local m
	for m in $MODULES; do
		printf '%s: ' "$m"
		timeout "$TMO" modinfo -n "$m" 2>&1 || printf '(modinfo: not found, rc=%s)\n' "$?"
	done > "$out/modinfo.txt"
	note modinfo.txt "modinfo -n of: $MODULES"
}

facts_cpu() {
	rec lscpu.txt lscpu
	rec lscpu-p.txt lscpu -p=CPU,CORE,SOCKET,NODE
	rec lscpu.json lscpu -J
	{
		if [[ -d /sys/devices/system/cpu/cpufreq ]] && compgen -G '/sys/devices/system/cpu/cpu[0-9]*/cpufreq' > /dev/null; then
			local c
			for c in /sys/devices/system/cpu/cpu[0-9]*/cpufreq; do
				show "$c/scaling_driver" "$c/scaling_governor" "$c/scaling_available_governors" \
					"$c/cpuinfo_min_freq" "$c/cpuinfo_max_freq" "$c/scaling_min_freq" "$c/scaling_max_freq"
			done
		else
			echo 'no cpufreq: the kernel exposes no CPU frequency control (no /sys/devices/system/cpu/cpu*/cpufreq)'
		fi
		show /sys/devices/system/cpu/intel_pstate/status /sys/devices/system/cpu/cpuidle/current_driver \
			/sys/devices/system/cpu/cpuidle/current_governor
	} > "$out/cpufreq.txt" 2>&1
	note cpufreq.txt 'each CPU'"'"'s frequency driver and governors (sysfs)'
}

facts_memory() {
	rec free.txt free -m
	rec meminfo.txt cat /proc/meminfo
	show /sys/kernel/mm/hugepages/hugepages-*/nr_hugepages /sys/kernel/mm/hugepages/hugepages-*/free_hugepages \
		/sys/devices/system/node/node*/hugepages/hugepages-*/nr_hugepages \
		/sys/devices/system/node/node*/hugepages/hugepages-*/free_hugepages \
		/sys/devices/system/node/node*/cpulist > "$out/hugepages.txt" 2>&1
	note hugepages.txt 'the hugepage pools, whole and per NUMA node (sysfs)'
}

facts_mounts() {
	rec mounts-root.txt awk '$2 == "/"' /proc/mounts
	rec findmnt-root.txt findmnt /
	rec findmnt-root.json findmnt -J -o SOURCE,TARGET,FSTYPE,MAJ:MIN,OPTIONS /
	rec mounts.txt cat /proc/mounts
	rec swaps.txt cat /proc/swaps
	{
		echo "mountinfo of /: $(awk '$5 == "/" { print $3, $10 }' /proc/self/mountinfo | tr '\n' ' ')"
		echo "root disk(s) by device number (sysfs): $(root_disks | tr '\n' ' ')"
	} > "$out/root-disk.txt" 2>&1
	note root-disk.txt 'the root file system'"'"'s block device through /sys/dev/block'
}

facts_block() {
	rec lsblk.txt lsblk -b -o NAME,KNAME,TYPE,SIZE,LOG-SEC,PHY-SEC,MIN-IO,OPT-IO,DISC-GRAN,DISC-MAX,ROTA,MODEL,MOUNTPOINT
	rec lsblk.json lsblk -J -O -b
	local n f
	for n in $(namespaces); do
		{
			show "/sys/block/$n/size" "/sys/block/$n/device/model" "/sys/block/$n/device/firmware_rev" \
				"/sys/block/$n/device/transport" "/sys/block/$n/device/address" "/sys/block/$n/device/numa_node"
			for f in /sys/block/"$n"/queue/*; do
				[[ -f $f ]] && show "$f"
			done
		} > "$out/queue-$n.txt" 2>&1
		note "queue-$n.txt" "/sys/block/$n/queue/* and the device's attributes"
	done
}

facts_nvme() {
	local c n m
	{
		for c in $(controllers); do
			show "/sys/class/nvme/$c/model" "/sys/class/nvme/$c/serial" "/sys/class/nvme/$c/firmware_rev" \
				"/sys/class/nvme/$c/transport" "/sys/class/nvme/$c/address" "/sys/class/nvme/$c/state" \
				"/sys/class/nvme/$c/cntlid" "/sys/class/nvme/$c/numa_node" "/sys/class/nvme/$c/queue_count" \
				"/sys/class/nvme/$c/sqsize"
		done
	} > "$out/nvme-sysfs.txt" 2>&1
	note nvme-sysfs.txt 'the NVMe controllers in sysfs (all there is without nvme-cli)'
	if ! command -v nvme > /dev/null 2>&1; then
		note nvme-cli 'missing: nvme-cli is not installed (the setup role installs it): no Identify data here'
		return 0
	fi
	rec nvme-version.txt nvme version
	rec nvme-list.json nvme list -o json
	for c in $(controllers); do
		rec "id-ctrl-$c.json" nvme id-ctrl "/dev/$c" -o json
		rec "id-ctrl-$c.txt" nvme id-ctrl "/dev/$c" -H
	done
	for n in $(namespaces); do
		rec "id-ns-$n.json" nvme id-ns "/dev/$n" -o json
		rec "id-ns-$n.txt" nvme id-ns "/dev/$n" -H
		m=$(ns_model "$n")
		[[ $m == "$INSTANCE_MODEL" ]] || continue
		# the raw Identify data (4096 bytes each) of the instance store, for AWS's vendor fields
		timeout "$TMO" nvme id-ns "/dev/$n" -b > "$out/id-ns-$n.bin" 2> "$out/id-ns-$n.bin.err"
		printf '%-40s rc=%-5s %s\n' "id-ns-$n.bin" "$?" "nvme id-ns /dev/$n -b" >> "$out/index.txt"
		rec "id-ns-$n.hex" od -A d -t x1 -v "$out/id-ns-$n.bin"
		# AWS's torn write prevention fields: vendor-specific bytes 256 to 263 (the
		# vendor-specific data starts at byte 384)
		rec "id-ns-$n.640-647.hex" od -A d -t x1 -j 640 -N 8 "$out/id-ns-$n.bin"
		c=${n%n*}
		if [[ ! -e $out/id-ctrl-$c.bin ]]; then
			timeout "$TMO" nvme id-ctrl "/dev/$c" -b > "$out/id-ctrl-$c.bin" 2> "$out/id-ctrl-$c.bin.err"
			printf '%-40s rc=%-5s %s\n' "id-ctrl-$c.bin" "$?" "nvme id-ctrl /dev/$c -b" >> "$out/index.txt"
			rec "id-ctrl-$c.hex" od -A d -t x1 -v "$out/id-ctrl-$c.bin"
		fi
	done
}

facts_pci() {
	rec lspci-nvme.txt lspci -nn -D -d ::0108
	rec lspci-nvme-v.txt lspci -nn -D -v -d ::0108
	local d cls bdf g drv
	{
		for d in /sys/bus/pci/devices/*; do
			cls=$(cat "$d/class" 2> /dev/null)
			[[ $cls == 0x0108* ]] || continue
			bdf=${d##*/}
			g=$(readlink "$d/iommu_group" 2> /dev/null)
			drv=$(readlink "$d/driver" 2> /dev/null)
			printf '%s class=%s vendor=%s device=%s subsystem=%s:%s numa_node=%s iommu_group=%s driver=%s local_cpulist=%s\n' \
				"$bdf" "$cls" "$(cat "$d/vendor" 2> /dev/null)" "$(cat "$d/device" 2> /dev/null)" \
				"$(cat "$d/subsystem_vendor" 2> /dev/null)" "$(cat "$d/subsystem_device" 2> /dev/null)" \
				"$(cat "$d/numa_node" 2> /dev/null)" "${g:+${g##*/}}" "${drv:+${drv##*/}}" \
				"$(cat "$d/local_cpulist" 2> /dev/null)"
		done
	} > "$out/pci-nvme.txt" 2>&1
	note pci-nvme.txt 'the NVMe controllers (PCI class 0108) in sysfs: IOMMU group, NUMA node, driver'
	{
		if compgen -G '/sys/kernel/iommu_groups/*' > /dev/null; then
			for g in /sys/kernel/iommu_groups/*; do
				printf 'group %s:' "${g##*/}"
				for d in "$g"/devices/*; do
					[[ -e $d ]] && printf ' %s(class %s)' "${d##*/}" "$(cat "$d/class" 2> /dev/null)"
				done
				printf '\n'
			done
		else
			echo 'no IOMMU groups (/sys/kernel/iommu_groups is empty or absent)'
		fi
	} > "$out/iommu-groups.txt" 2>&1
	note iommu-groups.txt 'every IOMMU group and its devices'
	rec dmesg-iommu.txt sh -c 'dmesg | grep -i -E "iommu|dmar" | head -n 200'
}

facts_irq() {
	local irq
	{
		head -n 1 /proc/interrupts
		grep -i nvme /proc/interrupts
		echo
		for irq in $(grep -i nvme /proc/interrupts | awk -F: '{ print $1 }' | tr -d ' '); do
			show "/proc/irq/$irq/effective_affinity_list" "/proc/irq/$irq/smp_affinity_list" "/proc/irq/$irq/node"
		done
	} > "$out/interrupts-nvme.txt" 2>&1
	note interrupts-nvme.txt 'the NVMe lines of /proc/interrupts and each one'"'"'s affinity'
	{
		echo "irqbalance active: $(systemctl is-active irqbalance 2>&1)"
		echo "irqbalance enabled: $(systemctl is-enabled irqbalance 2>&1)"
		echo "irqbalance processes: $(pgrep -a irqbalance 2>&1 | tr '\n' ' ')"
	} > "$out/irqbalance.txt" 2>&1
	note irqbalance.txt 'whether irqbalance runs'
}

summary() { # summary.txt from the JSON and raw files above (python3, standard library only)
	python3 - "$out" > "$out/summary.txt" 2>&1 << 'PY'
import glob, json, os, sys
out = sys.argv[1]
def load(p):
    try:
        with open(p) as f:
            return json.load(f)
    except (OSError, ValueError) as e:
        return {'error': str(e)}
def txt(p):
    try:
        with open(p) as f:
            return f.read().strip()
    except OSError:
        return '?'
print('kernel %s' % txt(os.path.join(out, 'kernel-release.txt')))
print('lockdown: %s' % txt(os.path.join(out, 'lockdown.txt')))
nss = sorted(glob.glob(os.path.join(out, 'id-ns-nvme*n*.json')))
if not nss:
    print('no Identify data (nvme-cli missing or no NVMe namespace): see index.txt')
for p in nss:
    ns = os.path.basename(p)[len('id-ns-'):-len('.json')]
    ctrl = ns.rsplit('n', 1)[0]
    idc = load(os.path.join(out, 'id-ctrl-%s.json' % ctrl))
    idn = load(p)
    fl = idn.get('flbas')
    inuse = fl & 0xf if isinstance(fl, int) else None
    fmts = []
    for i, f in enumerate(idn.get('lbafs') or []):
        fmts.append('%d:ds=%s(%s B),ms=%s%s' % (i, f.get('ds'), 2 ** f['ds'] if isinstance(f.get('ds'), int) else '?',
                                              f.get('ms'), ' in use' if i == inuse else ''))
    oacs = idc.get('oacs')
    fmt = ('advertised' if oacs & 0x2 else 'not advertised') if isinstance(oacs, int) else '?'
    raw = os.path.join(out, 'id-ns-%s.bin' % ns)
    twp = '-'
    if os.path.isfile(raw):
        with open(raw, 'rb') as f:
            b = f.read()
        if len(b) < 648:
            twp = 'short (%d bytes)' % len(b)
        else:
            # AWS's torn write prevention: vendor-specific bytes 256 to 263 (absolute 640 to
            # 647), zero-based counts of logical blocks; NTWPB 0 means no boundary
            fs = None
            if inuse is not None and inuse < len(idn.get('lbafs') or []):
                ds = (idn['lbafs'][inuse] or {}).get('ds')
                fs = 2 ** ds if isinstance(ds, int) else None
            def size(v):
                return ' (%d blocks%s)' % (v + 1, ', %d B' % ((v + 1) * fs) if fs else '')
            u = int.from_bytes(b[640:642], 'little')
            g = int.from_bytes(b[642:644], 'little')
            bd = int.from_bytes(b[644:648], 'little')
            twp = '[%s] ntwpu=%d%s ntwpg=%d%s ntwpb=%d%s' % (
                b[640:648].hex(' '), u, size(u), g, size(g), bd,
                size(bd) if bd else ' (no boundary)')
    print('%s model=%r nlbaf=%s formats=[%s] oacs=%s (Format NVM %s) oncs=%s vwc=%s mdts=%s awupf=%s '
          'nawupf=%s dlfeat=%s twp=%s'
          % (ns, (idc.get('mn') or '').strip(), idn.get('nlbaf'), '; '.join(fmts), oacs, fmt,
             idc.get('oncs'), idc.get('vwc'), idc.get('mdts'), idc.get('awupf'), idn.get('nawupf'),
             idn.get('dlfeat'), twp))
PY
	note summary.txt 'per namespace: formats, OACS, ONCS, VWC, MDTS, atomic write fields, AWS torn write prevention fields (id-ns bytes 640-647)'
}

# trim_test: write, discard and read back the first MiB of the instance-store drive (above)
trim_test() {
	local res=$out/trim-test.txt n cand='' why='' r roots
	roots=$(root_disks | tr '\n' ' ')
	for n in $(namespaces); do
		[[ $(ns_model "$n") == "$INSTANCE_MODEL" ]] || continue
		cand=$n
		break
	done
	if [[ -z $cand ]]; then
		why="no namespace of the model '$INSTANCE_MODEL'"
	elif [[ -z ${roots// /} ]]; then
		why='the root file system'"'"'s disk could not be resolved, so no drive can be shown not to be it'
	else
		for r in $roots; do
			[[ $r == "$cand" ]] && why="$cand holds the root file system"
		done
	fi
	if [[ -z $why ]]; then
		if [[ $(ns_model "$cand") != "$INSTANCE_MODEL" ]]; then
			why="$cand is not an instance-store drive"
		elif grep -q -E "^/dev/${cand}(p[0-9]+)? " /proc/mounts || [[ -n $(lsblk -n -r -o MOUNTPOINT "/dev/$cand" 2> /dev/null | tr -d '[:space:]') ]]; then
			why="$cand (or a partition of it) is mounted"
		elif grep -q -E "^/dev/${cand}(p[0-9]+)? " /proc/swaps; then
			why="$cand is used as swap"
		elif compgen -G "/sys/block/$cand/${cand}p*" > /dev/null; then
			why="$cand has partitions"
		elif compgen -G "/sys/block/$cand/holders/*" > /dev/null; then
			why="$cand has holders ($(ls "/sys/block/$cand/holders" | tr '\n' ' '))"
		fi
	fi
	if [[ -n $why ]]; then
		printf 'trim test: refused: %s (root disk: %s); nothing written\n' "$why" "${roots:-unresolved}" > "$res"
		note trim-test.txt "trim test refused: $why"
		return 0
	fi
	{
		echo "trim test on /dev/$cand (model '$INSTANCE_MODEL'; root disk: $roots)"
		show "/sys/block/$cand/size" "/sys/block/$cand/queue/logical_block_size" \
			"/sys/block/$cand/queue/physical_block_size" "/sys/block/$cand/queue/discard_granularity" \
			"/sys/block/$cand/queue/discard_max_bytes" "/sys/block/$cand/queue/write_zeroes_max_bytes"
	} > "$res" 2>&1
	timeout "$TMO" python3 - "/dev/$cand" >> "$res" 2>&1 << 'PY'
import fcntl, mmap, os, struct, sys, time
dev = sys.argv[1]
SIZE = 1 << 20                 # the first MiB
BLK = 4096                     # the unit each block of the read-back is classified in
BLKDISCARD = 0x1277            # _IO(0x12, 119), linux/fs.h
period = bytes(((i * 131 + 7) % 251) + 1 for i in range(251))      # never 0x00, never 0xff
pattern = (period * (SIZE // len(period) + 1))[:SIZE]

def classify(data):
    kinds = {}
    for o in range(0, len(data), BLK):
        b = data[o:o + BLK]
        k = ('pattern' if b == pattern[o:o + BLK] else 'zeros' if b.count(0) == len(b)
             else 'ones' if b.count(255) == len(b) else 'other')
        kinds[k] = kinds.get(k, 0) + 1
    if len(kinds) == 1:
        return '%s (all %d blocks of %d bytes)' % (list(kinds)[0], len(data) // BLK, BLK)
    return 'mixed: ' + ', '.join('%s %d' % kv for kv in sorted(kinds.items()))

buf = mmap.mmap(-1, SIZE)      # page-aligned, as O_DIRECT needs
fd = None
step = 'open'
try:
    fd = os.open(dev, os.O_RDWR | os.O_DIRECT)
    step = 'read before'
    n = os.preadv(fd, [buf], 0)
    print('read before: %d bytes: %s' % (n, classify(bytes(buf[:n]))))
    step = 'write'
    buf[:] = pattern
    n = os.pwritev(fd, [buf], 0)
    os.fsync(fd)
    print('wrote the pattern: %d bytes at offset 0 (O_DIRECT, then fsync)' % n)
    step = 'read the pattern'
    buf[:] = b'\xee' * SIZE
    n = os.preadv(fd, [buf], 0)
    print('read after the write: %d bytes: %s' % (n, classify(bytes(buf[:n]))))
    step = 'discard'
    t = time.time()
    fcntl.ioctl(fd, BLKDISCARD, struct.pack('QQ', 0, SIZE))
    print('discarded offset 0, length %d (BLKDISCARD) in %.3f s' % (SIZE, time.time() - t))
    step = 'read after the discard'
    buf[:] = b'\xee' * SIZE
    n = os.preadv(fd, [buf], 0)
    got = classify(bytes(buf[:n]))
    print('read after the discard: %d bytes: %s' % (n, got))
    print('TRIM-TEST %s' % got.split(' ')[0].rstrip(':'))
except OSError as e:
    print('trim test: %s failed: %s' % (step, e))
    print('TRIM-TEST failed at %s' % step)
finally:
    if fd is not None:
        os.close(fd)
PY
	note trim-test.txt "trim test on /dev/$cand: pattern, discard, read back (python3, O_DIRECT)"
}

main() {
	local label='' trim=0 a
	for a in "$@"; do
		case "$a" in
		--trim-test) trim=1 ;;
		-*) echo "facts: unknown option $a (facts.sh LABEL [--trim-test])" >&2; return 2 ;;
		*)
			[[ -z $label ]] || { echo "facts: one LABEL only" >&2; return 2; }
			label=$a
			;;
		esac
	done
	[[ $label =~ ^[a-z0-9][a-z0-9-]{0,31}$ ]] || {
		echo "facts: LABEL: 1 to 32 lower-case letters, digits and '-' (facts.sh LABEL [--trim-test])" >&2
		return 2
	}
	export LC_ALL=C PATH=$PATH:/usr/sbin:/sbin
	tmp=$(mktemp -d "${TMPDIR:-/tmp}/dnv-facts.XXXXXX") || { echo 'facts: no temporary folder' >&2; return 0; }
	out=$tmp/facts-$label
	mkdir "$out" || return 0
	{
		echo "facts $label, $(date -u +%Y-%m-%dT%H:%M:%SZ), user id $(id -u)"
		((EUID == 0)) || echo 'not root: some reads below fail (run it with sudo)'
	} > "$out/index.txt"
	facts_system
	facts_cpu
	facts_memory
	facts_mounts
	facts_block
	facts_nvme
	facts_pci
	facts_irq
	summary
	((trim)) && trim_test
	echo "end $(date -u +%Y-%m-%dT%H:%M:%SZ)" >> "$out/index.txt"
	tar -C "$tmp" -czf - "facts-$label" >&3
	rm -rf "$tmp"
	echo "facts: facts-$label written" >&2
	return 0
}

# Everything above is a definition. bash -s reads this script from its stdin a command at a time,
# as it runs them (over ssh stdin is a pipe), so the lines below are read only after main
# returns; main's stdin is /dev/null, so that no command in it can read the rest of the script.
# Its stdout goes to stderr; only the tar goes to the real stdout (fd 3).
exec 3>&1 1>&2
main "$@" < /dev/null
rc=$?
((rc == 2)) && exit 2
exit 0
