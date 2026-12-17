# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The machine-layout file (perf/README.md, "The machine layout"): load, check, resolve.

One JSON file per machine (perf/layouts/*.json: lane.json, lane-blk4k.json, aws-small.json,
aws-small-drive.json, aws-rehearsal.json, aws-stage-a.json, tiny-2cpu.json). JSON so that nothing
needs a parser beyond the standard library and the resolved layout goes into perf.json as it is.
Keys:

  layout            1 (the format's version)
  name              a label ("lane", "aws-stage-a"); never a host name
  numbers           "discard" (every output carries the banner NUMBERS DISCARDED: <name> run,
                    not a measurement: dnvperf.discard_banner) or "report"
  checks            which checks the run makes (checks_of): "full" (fio's CPUs chosen and
                    checked by physical core, a choice with a problem refused; the hugepages of
                    every NUMA node checked before anything starts; a fio CPU per job of the
                    matrix's points, queues.jobs_problem) or "lane" (each CPU counts alone, a
                    problem fails the case, the hugepages are only recorded, the job count is
                    not checked);
                    default "full" where the numbers are reported, "lane" where they are
                    discarded; "lane" with numbers "report" is refused. Whether the numbers may
                    be quoted is numbers' alone
  processes.<name>  role (cn, dn, host; the host process is named "host"), cores (a list of CPU
                    ids, a mask "0x..", or "auto:N"), mem_mb (hugepage MB), port (CN, DN), addr
                    (default 127.0.0.1); a DN has disk {kind, size_gib (aio-file), block_size
                    (aio-file: 4096, or 512 with blk4k; aio-dev: 4096), path (aio-dev), traddr
                    or select (pcie), blk4k (pcie, aio-file: true puts the block-size adapter
                    dnv_blk4k between the disk and the DN's store, 4096-byte blocks over a disk
                    of 512-byte blocks), fallocate, lba_ds (pcie: log2 of the data size of the
                    LBA format in use, written by check_lba on the machine; 12 = 4096 bytes, 9 =
                    512 bytes under blk4k), numa_node (pcie: the drive's, written by resolve)}
  nvme_perf         cores, mem_mb of spdk_nvme_perf
  fio               cpus (their count is the kernel host's --nr-io-queues; fio runs on one CPU
                    per hardware queue of each connection, these first: queues.py), ioengine
  kernel_stack      mode (skip, smoke, full), dn_port_base, cn_port, port_id_base
  devices           select_model (the model string of the drives "select" picks), precondition
                    ("none", "range": the range the floors' fio reads is written first, "full":
                    also the whole namespace of the raw case's drive, which spdk_nvme_perf's
                    floor reads; runner.run_floors), unclean_select ("instance-store:<i>": the
                    drive unclean_load.py's nvme base takes, which no DN may take; resolved to
                    unclean_traddr, its LBA format checked as a DN drive's, unclean_lba_ds;
                    none when the machine has no such drive: unclean_note says so),
                    unclean_blk4k (true: that drive is under dnv_blk4k, so its LBA format is
                    checked as a blk4k disk's), documented_iops {rand_read_4k, rand_write_4k}
                    (the drive's documented 4 KiB random IOPS, positive whole numbers: the
                    drive-sanity check holds the raw drive's best rows against half of them,
                    perf/aws/drive_sanity.py, through perf.json's meta.layout), iommu_groups
                    ({drive: {group, devices}}: the IOMMU group of every drive handed to SPDK,
                    written at the resolution on the machine, record_iommu; absent on a machine
                    without IOMMU groups)
  cn_core_sweep     counts (the CN core counts of the per-core metric), cores (the CPU ids the
                    sweep takes its first N from; default the first CN's cores)
  sizes             volume_gib, data_gib (the pool's data at creation: one data mirror of
                    data_gib / N per slice of a pool of N slices; perf/README.md, working choice
                    44), slice_gib_unclean (x_unclean's data size), verify_mib
  timing            ramp_s, runtime_s, reps (headline cases), reps_variants (the others),
                    rebuild_cap_mib_s (the capped copy of the rebuilding metric), est_mib_s (the
                    rate --plan assumes for the sized writes)
  cpufreq           governor ("performance": every CPU set to it at the run's start, before
                    and after in the table's header and perf.json, a CPU with frequency control
                    that does not take it refusing every case; absent or null: recorded only;
                    cpufreq.py)
  machine           cpus, mem_mib: the small-machine allowance, the minimums of the machine the
                    layout is for (its vCPUs; its MemTotal in MiB), which the perf preflight
                    (scripts/vm/preflight.sh) takes in place of its fixed ones (8 vCPUs, MemTotal
                    of 15 GiB, 4096 hugepages), with the layout's own hugepages (huge_mb);
                    absent or null: the fixed ones, raised to what the layout asks for. Only on
                    a layout whose numbers are discarded (machine_problems): a small machine runs
                    functional cases, never a measurement. A run does not use it; run_perf.py
                    --plan prints it (the minimums) and names vm-setup.sh --hugepages-exact for
                    the layout's hugepages
  matrix            the matrix run when --matrix is not given

The checks (problems(), pure) refuse what the kit cannot run, among them the 4096-byte rule: the
mirror needs legs with 4096-byte blocks, so a DN's store must see 4096-byte blocks: an aio-file
disk of 4096-byte blocks, or of 512-byte blocks with blk4k; an aio-dev disk of block_size 4096
(blk4k is refused there: AIO over the kernel device is not used for reported numbers); a pcie
disk whose namespace is formatted with 4096-byte blocks (lba_ds 12), or with 512-byte blocks
under blk4k (lba_ds 9). A 512-byte disk without blk4k is refused with the way out named
(CHOICE_512; perf/README.md, working choice 2). The kernel stack may run on any layout
(kernel_stack.mode smoke: loop devices over files; full: the drives, so not on image-file
disks), its numbers reported or discarded: whether the machine may hold its kernel objects is
decided at run time
(stacks/kernel.py, change_refusal: never on a WSL2 kernel, the lane's, which is the build host's;
only with the setup role perf). The lane's layout keeps it "skip".

resolve() turns "auto:N" cores and "select" disks into CPU lists and PCI addresses from a machine's
CPU list (lscpu -p), drive list (sysfs) and its drives' IOMMU groups (sysfs), read by probe_cpus(),
probe_drives() and read_iommu_group() on the machine while the drives are on the kernel NVMe driver
(reads only); the pure part is unit-tested. "instance-store:<i>" is the i-th drive of the
selection's order (select_drives): one drive of each IOMMU group before a second of any (decision
row 57), so that each DN, its own SPDK process, has a group of its own; without IOMMU groups, or
with one drive per group, that is PCI address order. A layout whose drives are already named
(traddr: a saved layout) is not selected again. "select" never takes the root drive:
root_controllers() finds its controllers through the system (the device number of "/" in
/sys/dev/block, down through partitions, device-mapper and md to the NVMe namespaces), whatever the
mount table calls the device, and when it cannot, no drive is selected on a machine that has NVMe
controllers. check_lba() then reads the LBA formats of every pcie drive still on the kernel NVMe
driver (read_id_ns: nvme id-ns -o json) and applies lba_decision(): a drive with 4096-byte blocks in
use gets lba_ds 12, a blk4k drive with 512-byte blocks in use lba_ds 9, any other stops the run
before anything starts with the way out named (a drive of 512-byte formats without blk4k), the
format to use, or, for a blk4k drive that offers a 4096-byte format after all, the owner to ask. The
drives an SPDK phase binds to vfio-pci leave the kernel's lists: that phase runs with the layout its
kernel phase resolved and saved (save(); run_perf.py --save-resolved). The resolution also records
each such drive's IOMMU group (record_iommu: devices.iommu_groups, its members' class and model read
while they are on the kernel driver): vfio-pci takes a group whole, so the drives go to SPDK with
their groups' other members when those are instance-store drives like them; a PCI bridge in a group
is not handed over and does not refuse it (decision row 58): it stays on its own driver; a group
that also holds the root drive's controller or another device is refused (hand_over; run_perf.py
--hand-over prints the list). VFIO lets one process open a group, and each DN is its own SPDK
process, all of them running at once in every case but raw: where the selection cannot give each DN
a group of its own (a select past the number of the machine's IOMMU groups; for DNs that select
instance-store:0 to N-1, a machine whose drives are in fewer groups than the N pcie DNs), a group
that holds the drives of two DNs is refused at the hand-over and by every SPDK case
(shared_group_problem), not at the resolution, so that the kernel phase, its drives on the kernel
driver, still runs; the unclean drive may share a DN's group (measure-unclean runs alone). On a
machine without IOMMU groups nothing changes.
"""

import copy
import json
import os
import re

LAYOUT_VERSION = 1
NUMBERS = ('discard', 'report')
CHECKS = ('full', 'lane')
ROLES = ('cn', 'dn', 'host')
HOST = 'host'
DISK_KINDS = ('aio-file', 'pcie', 'aio-dev')
BLK4K_KINDS = ('aio-file', 'pcie')      # the disks dnv_blk4k may sit on
KSTACK_MODES = ('skip', 'smoke', 'full')
PRECONDITIONS = ('none', 'range', 'full')
GOVERNORS = (None, 'performance')      # cpufreq.governor (cpufreq.py)
MACHINE_KEYS = ('cpus', 'mem_mib')     # machine: the small-machine allowance (machine_problems)
IOENGINES = ('io_uring', 'libaio')
BLOCK_SIZE = 4096
BLK4K_BASE_SIZE = 512                   # the block size of a disk under dnv_blk4k
DS_4096 = 12                            # LBA data sizes (log2) of 4096 and 512 bytes
DS_512 = 9
LOCALHOST = '127.0.0.1'

NAME_RE = re.compile(r'^[a-z0-9][a-z0-9._-]{0,31}$')
PROC_RE = re.compile(r'^[a-z][a-z0-9_]{0,15}$')
BDF_RE = re.compile(r'^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-7]$')
SELECT_RE = re.compile(r'^instance-store:(\d+)$')
IPV4_RE = re.compile(r'^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$')

DEFAULTS = {
    'sizes': {'volume_gib': 1, 'data_gib': 2, 'slice_gib_unclean': 2, 'verify_mib': 64},
    'timing': {'ramp_s': 1, 'runtime_s': 3, 'reps': 1, 'reps_variants': 1,
               'rebuild_cap_mib_s': 64},
    'fio': {'ioengine': 'io_uring'},
    'kernel_stack': {'mode': 'skip', 'dn_port_base': 4521, 'cn_port': 4529,
                     'port_id_base': 9101},
    'devices': {'select_model': None, 'precondition': 'none', 'unclean_select': None,
                'unclean_blk4k': False, 'documented_iops': None},
    'cpufreq': {'governor': None},
}

# The way out for a disk of 512-byte blocks (decision row 34), named by every refusal of the
# 4096-byte rule that meets one.
CHOICE_512 = ('a disk of 512-byte blocks takes the option "blk4k": true: dnv_blk4k, the '
              'block-size adapter bdev, presents 4096-byte blocks over it, under the DN\'s store '
              '(perf/README.md, working choice 2); AIO with 4096-byte blocks over the kernel '
              'device (the disk kind aio-dev) is not used for reported numbers')
# What a blk4k drive that offers a 4096-byte format after all needs: the owner's decision
# (decision row 50: stop and ask).
ASK_4096 = ('the option blk4k is for drives of 512-byte formats only, and this one offers a '
            '4096-byte format: stop and ask the owner (the kit formats nothing and does not '
            'choose)')


class LayoutError(ValueError):
    """A layout that cannot be read or does not pass the checks (the message lists why)."""


# -- reading --------------------------------------------------------------------------------------

def find(path, roots=()):
    """The layout file: path as given (absolute, or relative to the working folder), else
    relative to each of roots in order (the stage, its dnv/ folder). None if none exists."""
    if os.path.isfile(path):
        return os.path.abspath(path)
    if not os.path.isabs(path):
        for r in roots:
            p = os.path.join(r, path)
            if os.path.isfile(p):
                return os.path.abspath(p)
    return None


def load(path):
    """The layout dict of a file (LayoutError if it does not parse)."""
    try:
        with open(path) as f:
            lay = json.load(f)
    except (OSError, ValueError) as e:
        raise LayoutError('layout %s: %s' % (path, e))
    if not isinstance(lay, dict):
        raise LayoutError('layout %s: not a JSON object' % path)
    return lay


def section(lay, key):
    """A section with the defaults filled in (a new dict)."""
    out = dict(DEFAULTS.get(key) or {})
    out.update(lay.get(key) or {})
    return out


# -- cores ----------------------------------------------------------------------------------------

def cores_of(v):
    """(CPU ids, auto count) of a cores value: a list of ids -> (ids, 0); a mask "0x.." ->
    (ids, 0); "auto:N" -> ([], N). ValueError otherwise."""
    if isinstance(v, (list, tuple)):
        if not v or not all(isinstance(c, int) and not isinstance(c, bool) and c >= 0
                            for c in v) or len(set(v)) != len(v):
            raise ValueError('cores %r: a list of distinct CPU ids' % (v,))
        return list(v), 0
    if isinstance(v, str):
        m = re.match(r'^auto:(\d+)$', v)
        if m and int(m.group(1)) > 0:
            return [], int(m.group(1))
        if re.match(r'^0[xX][0-9a-fA-F]+$', v) and int(v, 16) > 0:
            mask = int(v, 16)
            return [i for i in range(mask.bit_length()) if mask >> i & 1], 0
    raise ValueError('cores %r: a list of CPU ids, a mask "0x..", or "auto:N"' % (v,))


def mask_of(cores):
    """The core mask ("0x..") of a list of CPU ids."""
    return hex(sum(1 << c for c in set(cores)))


# -- the 4096-byte rule -------------------------------------------------------------------------

def lba_formats(id_ns):
    """(formats, index in use) of `nvme id-ns -o json`: formats [{ds, ms, rp}] (ds: log2 of the
    data size), the index in use from flbas (bits 3:0, plus bits 6:5 as bits 5:4 when there are
    more than 16 formats)."""
    lbafs = [{'ds': int(x.get('ds', 0)), 'ms': int(x.get('ms', 0)), 'rp': int(x.get('rp', 0))}
             for x in (id_ns.get('lbafs') or [])]
    nlbaf = int(id_ns.get('nlbaf', len(lbafs) - 1))
    lbafs = lbafs[:nlbaf + 1]
    flbas = int(id_ns.get('flbas', 0))
    idx = flbas & 0xf
    if nlbaf + 1 > 16:
        idx |= ((flbas >> 5) & 0x3) << 4
    return lbafs, idx


def lba_decision(id_ns, drive='the drive', blk4k=False):
    """What the 4096-byte rule says of a namespace: {action, index, in_use,
    message}. Without blk4k: action "ok" (a format of 4096-byte data and no metadata is in use),
    "format" (one exists, not in use: index; nvme format --lbaf=<index> on an instance-store
    drive, then check again), "refuse" (only 512-byte formats, or none of 4096 without metadata:
    the message names the way out, CHOICE_512). With blk4k (the disk under dnv_blk4k): "ask" (the
    drive offers a format of 4096-byte data and no metadata after all: the owner decides, the
    message says so), "ok" (a format of 512-byte data and no metadata is in use: index), "refuse"
    (anything else: dnv_blk4k takes only a base of 512-byte blocks without metadata)."""
    lbafs, idx = lba_formats(id_ns)
    good = [i for i, f in enumerate(lbafs) if f['ds'] == DS_4096 and f['ms'] == 0]
    sizes = sorted({1 << f['ds'] for f in lbafs if f['ds']})
    if blk4k:
        if good:
            return {'action': 'ask', 'index': None, 'in_use': idx,
                    'message': '%s: LBA format %d has 4096-byte blocks without metadata (format '
                               '%d in use); %s' % (drive, good[0], idx, ASK_4096)}
        if idx < len(lbafs) and lbafs[idx]['ds'] == DS_512 and lbafs[idx]['ms'] == 0:
            return {'action': 'ok', 'index': idx, 'in_use': idx,
                    'message': '%s: LBA format %d (512-byte blocks, no metadata) in use, under '
                               'dnv_blk4k' % (drive, idx)}
        cur = lbafs[idx] if idx < len(lbafs) else None
        return {'action': 'refuse', 'index': None, 'in_use': idx,
                'message': '%s: LBA format %d in use (%s; data sizes %s): the option blk4k takes '
                           'a drive whose format in use has 512-byte blocks and no metadata '
                           '(dnv_blk4k takes no other base; the kit formats nothing)'
                           % (drive, idx, ('%d-byte blocks, %d bytes of metadata'
                                           % (1 << cur['ds'], cur['ms'])) if cur else 'not listed',
                              ', '.join(str(s) for s in sizes) or 'none')}
    if idx < len(lbafs) and idx in good:
        return {'action': 'ok', 'index': idx, 'in_use': idx,
                'message': '%s: LBA format %d (4096-byte blocks, no metadata) in use' % (drive, idx)}
    if good:
        best = min(good, key=lambda i: (lbafs[i]['rp'], i))
        return {'action': 'format', 'index': best, 'in_use': idx,
                'message': '%s: LBA format %d in use; format %d has 4096-byte blocks and no '
                           'metadata (nvme format --lbaf=%d, then check again)'
                           % (drive, idx, best, best)}
    return {'action': 'refuse', 'index': None, 'in_use': idx,
            'message': '%s: no LBA format of 4096-byte blocks without metadata (data sizes %s): '
                       'the mirror needs legs with 4096-byte blocks; %s'
                       % (drive, ', '.join(str(s) for s in sizes) or 'none', CHOICE_512)}


# -- checks ---------------------------------------------------------------------------------------

def _num(v, lo=0, integer=False, strict=True):
    if isinstance(v, bool) or not isinstance(v, (int, float)):
        return False
    if integer and not isinstance(v, int):
        return False
    return v > lo if strict else v >= lo


def _proc_problems(name, p):
    out = []
    if not PROC_RE.match(name):
        out.append('process name %r: lower case letters, digits and "_" (at most 16)' % name)
    if not isinstance(p, dict):
        return out + ['process %s: not an object' % name]
    role = p.get('role')
    if role not in ROLES:
        out.append('process %s: role %r (cn, dn, host)' % (name, role))
    elif (role == 'host') != (name == HOST):
        out.append('process %s: role %s (the host process is named "%s", and only it has role '
                   'host)' % (name, role, HOST))
    try:
        cores_of(p.get('cores'))
    except ValueError as e:
        out.append('process %s: %s' % (name, e))
    if not _num(p.get('mem_mb'), integer=True):
        out.append('process %s: mem_mb %r (hugepage MB, a positive whole number)'
                   % (name, p.get('mem_mb')))
    if role in ('cn', 'dn'):
        port = p.get('port')
        if not isinstance(port, int) or isinstance(port, bool) or not 1 <= port <= 65535:
            out.append('process %s: port %r' % (name, port))
    addr = p.get('addr', LOCALHOST)
    m = IPV4_RE.match(str(addr))
    if not m or any(int(x) > 255 for x in m.groups()):
        out.append('process %s: addr %r (an IPv4 address)' % (name, addr))
    if role == 'dn':
        out += disk_problems(name, p.get('disk'))
    elif p.get('disk') is not None:
        out.append('process %s: only a DN has a disk' % name)
    return out


def disk_problems(name, disk):
    """The problems of a DN's disk entry (the 4096-byte rule included: the block size the DN's
    store sees, with or without dnv_blk4k)."""
    if disk is None:
        disk = {}
    if not isinstance(disk, dict):
        return ['DN %s: disk is not an object' % name]
    kind = disk.get('kind') or 'aio-file'
    out = []
    if kind not in DISK_KINDS:
        return ['DN %s: disk kind %r (%s)' % (name, kind, ', '.join(DISK_KINDS))]
    blk4k = disk.get('blk4k', False)
    if not isinstance(blk4k, bool):
        out.append('DN %s: disk blk4k %r (true or false)' % (name, blk4k))
        blk4k = False
    if blk4k and kind not in BLK4K_KINDS:
        out.append('DN %s: blk4k on an %s disk: dnv_blk4k goes over a pcie or an aio-file disk '
                   'only (AIO over the kernel device is not used for reported numbers)'
                   % (name, kind))
    if kind == 'aio-file':
        if 'size_gib' in disk and not _num(disk.get('size_gib')):
            out.append('DN %s: aio-file size_gib %r' % (name, disk.get('size_gib')))
        bs = disk.get('block_size', BLOCK_SIZE)
        if bs not in (BLOCK_SIZE, BLK4K_BASE_SIZE) or isinstance(bs, bool):
            out.append('DN %s: aio-file block_size %r (4096, or 512 with the option blk4k)'
                       % (name, bs))
        elif bs == BLK4K_BASE_SIZE and not blk4k:
            out.append('DN %s: an aio-file disk of 512-byte blocks: the mirror needs legs with '
                       '4096-byte blocks; %s' % (name, CHOICE_512))
        elif blk4k and bs != BLK4K_BASE_SIZE:
            out.append('DN %s: an aio-file disk with blk4k needs block_size 512 (dnv_blk4k '
                       'takes a base of 512-byte blocks; a disk of 4096-byte blocks needs no '
                       'adapter)' % name)
    elif kind == 'aio-dev':
        path = disk.get('path')
        if not isinstance(path, str) or not path.startswith('/dev/'):
            out.append('DN %s: an aio-dev disk needs its block device path (/dev/...)' % name)
        bs = disk.get('block_size', BLOCK_SIZE)
        if bs != BLOCK_SIZE:
            out.append('DN %s: aio-dev block_size %r: the mirror needs legs with 4096-byte '
                       'blocks (an AIO bdev of block_size 4096 over the device)' % (name, bs))
    else:
        traddr, sel = disk.get('traddr'), disk.get('select')
        if traddr is None and sel is None:
            out.append('DN %s: a pcie disk needs traddr (a PCI address) or select '
                       '("instance-store:<i>")' % name)
        if traddr is not None and not BDF_RE.match(str(traddr)):
            out.append('DN %s: traddr %r is not a PCI address (dddd:bb:dd.f)' % (name, traddr))
        if sel is not None and not SELECT_RE.match(str(sel)):
            out.append('DN %s: select %r ("instance-store:<i>")' % (name, sel))
        out += lba_ds_problems('DN %s: the namespace in use' % name, disk.get('lba_ds'), blk4k)
    for k in ('fallocate',):
        if k in disk and not isinstance(disk[k], bool):
            out.append('DN %s: disk %s %r (true or false)' % (name, k, disk[k]))
    return out


def lba_ds_problems(what, ds, blk4k):
    """The 4096-byte rule on a recorded LBA data size (check_lba's lba_ds or unclean_lba_ds;
    None: not read yet): 12 (4096 bytes) without blk4k, 9 (512 bytes) with it; a blk4k drive of
    4096-byte blocks is the owner's to decide (ASK_4096)."""
    if ds is None:
        return []
    if isinstance(ds, bool) or not isinstance(ds, int) or not 0 < ds < 32:
        return ['%s: lba_ds %r (log2 of the data size of its LBA format)' % (what, ds)]
    if blk4k:
        if ds == DS_512:
            return []
        if ds == DS_4096:
            return ['%s has 4096-byte blocks under the option blk4k; %s' % (what, ASK_4096)]
        return ['%s has %d-byte blocks: the option blk4k takes a namespace of 512-byte blocks'
                % (what, 1 << ds)]
    if ds == DS_4096:
        return []
    return ['%s has %d-byte blocks; %s' % (what, 1 << ds, CHOICE_512)]


DOCUMENTED_IOPS = ('rand_read_4k', 'rand_write_4k')


def documented_iops_problems(di):
    """devices.documented_iops: absent, or exactly {"rand_read_4k": N, "rand_write_4k": N}
    with N positive whole numbers (the drive's documented figures; the drive-sanity check,
    perf/aws/drive_sanity.py)."""
    if di is None:
        return []
    if not isinstance(di, dict) or sorted(di) != sorted(DOCUMENTED_IOPS) or not all(
            _num(v, integer=True) for v in di.values()):
        return ['devices: documented_iops %r ({"rand_read_4k": N, "rand_write_4k": N}: the '
                'drive\'s documented 4 KiB random IOPS, positive whole numbers)' % (di,)]
    return []


def checks_of(lay):
    """The checks a run of the layout makes ("full" or "lane"): its "checks", by default "full"
    where the numbers are reported and "lane" where they are discarded."""
    ck = lay.get('checks')
    if ck in CHECKS:
        return ck
    return 'lane' if lay.get('numbers') == 'discard' else 'full'


def full_checks(lay):
    return checks_of(lay) == 'full'


def problems(lay, matrices=None):
    """Every reason the kit cannot run this layout ([] = fine). Pure. matrices: the known matrix
    names (matrix.MATRICES), for the default matrix."""
    out = []
    if not isinstance(lay, dict):
        return ['not a JSON object']
    if lay.get('layout') != LAYOUT_VERSION:
        out.append('layout %r: this kit reads format %d' % (lay.get('layout'), LAYOUT_VERSION))
    if not isinstance(lay.get('name'), str) or not NAME_RE.match(lay.get('name')):
        out.append('name %r: a label of lower case letters, digits, ".", "_", "-" (never a host '
                   'name)' % (lay.get('name'),))
    if lay.get('numbers') not in NUMBERS:
        out.append('numbers %r (%s)' % (lay.get('numbers'), ', '.join(NUMBERS)))
    ck = lay.get('checks')
    if ck is not None and ck not in CHECKS:
        out.append('checks %r (full, lane; default full where the numbers are reported, lane '
                   'where they are discarded)' % (ck,))
    elif ck == 'lane' and lay.get('numbers') == 'report':
        out.append('checks lane on a layout whose numbers are reported: a number that may be '
                   'quoted needs the full checks (leave checks out, or "full")')
    procs = lay.get('processes')
    if not isinstance(procs, dict) or not procs:
        return out + ['processes: a non-empty object']
    ports = {}
    for name, p in sorted(procs.items()):
        out += _proc_problems(name, p)
        if isinstance(p, dict) and p.get('role') in ('cn', 'dn'):
            key = (p.get('addr', LOCALHOST), p.get('port'))
            if key in ports:
                out.append('processes %s and %s listen on the same %s:%s'
                           % (ports[key], name, key[0], key[1]))
            ports[key] = name
    roles = [p.get('role') for p in procs.values() if isinstance(p, dict)]
    if 'cn' not in roles or 'dn' not in roles:
        out.append('a layout needs at least one CN and one DN process')
    nvp = lay.get('nvme_perf')
    if nvp is not None:
        try:
            cores_of(nvp.get('cores'))
        except ValueError as e:
            out.append('nvme_perf: %s' % e)
        if not _num(nvp.get('mem_mb'), integer=True):
            out.append('nvme_perf: mem_mb %r' % (nvp.get('mem_mb'),))
    else:
        out.append('nvme_perf: missing (cores, mem_mb of spdk_nvme_perf)')
    fio = section(lay, 'fio')
    try:
        cores_of(fio.get('cpus'))
    except ValueError as e:
        out.append('fio: cpus: %s' % e)
    if fio.get('ioengine') not in IOENGINES:
        out.append('fio: ioengine %r (%s)' % (fio.get('ioengine'), ', '.join(IOENGINES)))
    ks = section(lay, 'kernel_stack')
    if ks.get('mode') not in KSTACK_MODES:
        out.append('kernel_stack: mode %r (%s)' % (ks.get('mode'), ', '.join(KSTACK_MODES)))
    for k in ('dn_port_base', 'cn_port', 'port_id_base'):
        if not _num(ks.get(k), integer=True):
            out.append('kernel_stack: %s %r' % (k, ks.get(k)))
    if ks.get('mode') == 'full':
        images = [n for n, p in sorted(procs.items())
                  if isinstance(p, dict) and p.get('role') == 'dn'
                  and isinstance(p.get('disk') or {}, dict)
                  and ((p.get('disk') or {}).get('kind') or 'aio-file') == 'aio-file']
        if images:
            out.append('kernel_stack: mode full on image-file disks (%s): the full mode builds '
                       'main\'s kernel stack on the DNs\' drives (pcie or aio-dev disks); over '
                       'image files take mode smoke (loop devices over files)'
                       % ', '.join(images))
    cf = lay.get('cpufreq')
    if cf is not None and (not isinstance(cf, dict) or cf.get('governor') not in GOVERNORS):
        out.append('cpufreq %r: {"governor": "performance"}, or leave the key out (recorded '
                   'only)' % (cf,))
    dev = section(lay, 'devices')
    pre = dev.get('precondition')
    if pre not in PRECONDITIONS:
        out.append('devices: precondition %r (%s)' % (pre, ', '.join(PRECONDITIONS)))
    if dev.get('unclean_select') is not None and not SELECT_RE.match(str(dev['unclean_select'])):
        out.append('devices: unclean_select %r ("instance-store:<i>")' % dev['unclean_select'])
    if dev.get('unclean_traddr') and not BDF_RE.match(str(dev['unclean_traddr'])):
        out.append('devices: unclean_traddr %r (a PCI address)' % dev['unclean_traddr'])
    ub = dev.get('unclean_blk4k')
    if not isinstance(ub, bool):
        out.append('devices: unclean_blk4k %r (true or false)' % (ub,))
    else:
        out += lba_ds_problems('devices: the drive of unclean_load.py\'s nvme base',
                               dev.get('unclean_lba_ds'), ub)
    out += documented_iops_problems(dev.get('documented_iops'))
    sizes = section(lay, 'sizes')
    for k in ('volume_gib', 'data_gib', 'slice_gib_unclean', 'verify_mib'):
        if not _num(sizes.get(k), integer=True):
            out.append('sizes: %s %r (a positive whole number)' % (k, sizes.get(k)))
    if _num(sizes.get('volume_gib')) and _num(sizes.get('data_gib')) \
            and sizes['volume_gib'] > sizes['data_gib']:
        out.append('sizes: volume_gib %s above data_gib %s: the volume is filled, so it must fit '
                   'one data mirror' % (sizes['volume_gib'], sizes['data_gib']))
    if _num(sizes.get('verify_mib')) and _num(sizes.get('volume_gib')) \
            and sizes['verify_mib'] > sizes['volume_gib'] * 1024:
        out.append('sizes: verify_mib %s above the volume' % sizes['verify_mib'])
    tm = section(lay, 'timing')
    if not _num(tm.get('ramp_s'), strict=False):
        out.append('timing: ramp_s %r' % (tm.get('ramp_s'),))
    if not _num(tm.get('runtime_s')):
        out.append('timing: runtime_s %r' % (tm.get('runtime_s'),))
    for k in ('reps', 'reps_variants', 'rebuild_cap_mib_s'):
        if not _num(tm.get(k), integer=True):
            out.append('timing: %s %r' % (k, tm.get(k)))
    out += sweep_problems(lay)
    out += machine_problems(lay)
    if matrices is not None and lay.get('matrix') is not None and lay['matrix'] not in matrices:
        out.append('matrix %r (%s)' % (lay['matrix'], ', '.join(matrices)))
    return out


def sweep_problems(lay):
    sw = lay.get('cn_core_sweep')
    if sw is None:
        return []
    if not isinstance(sw, dict):
        return ['cn_core_sweep: {"counts": [...], "cores": [...]}']
    out = []
    counts = sw.get('counts')
    if not isinstance(counts, list) or not counts or not all(
            isinstance(c, int) and not isinstance(c, bool) and c > 0 for c in counts) \
            or counts != sorted(set(counts)):
        return ['cn_core_sweep: counts %r (ascending CN core counts)' % (counts,)]
    have = None
    if sw.get('cores') is not None:
        try:
            ids, auto = cores_of(sw.get('cores'))
            have = len(ids) or auto
        except ValueError as e:
            out.append('cn_core_sweep: %s' % e)
    else:
        cn = first_cn(lay)
        if cn is not None:
            try:
                ids, auto = cores_of(lay['processes'][cn].get('cores'))
                have = len(ids) or auto
            except ValueError:
                pass
    if have is not None and counts[-1] > have:
        out.append('cn_core_sweep: %d cores wanted, %d given' % (counts[-1], have))
    return out


def machine_problems(lay):
    """The problems of the optional machine entry (the small-machine allowance: the minimums of
    the machine the layout is for, which the perf preflight takes in place of its fixed ones): an
    object of exactly cpus (vCPUs) and mem_mib (MemTotal in MiB), positive whole numbers, on a
    layout whose numbers are discarded only. Absent or null: none."""
    m = lay.get('machine')
    if m is None:
        return []
    if not isinstance(m, dict) or sorted(m) != sorted(MACHINE_KEYS) \
            or not all(_num(m[k], integer=True) for k in MACHINE_KEYS):
        return ['machine %r: {"cpus": <vCPUs>, "mem_mib": <MemTotal in MiB>}, positive whole '
                'numbers, or leave the key out (the perf preflight\'s fixed minimums)' % (m,)]
    if lay.get('numbers') != 'discard':
        return ['machine: the small-machine allowance goes with numbers "discard" only (numbers '
                '%r): a layout whose numbers are reported keeps the perf preflight\'s fixed '
                'minimums' % (lay.get('numbers'),)]
    return []


def check(lay, matrices=None):
    """lay, or LayoutError listing its problems."""
    probs = problems(lay, matrices)
    if probs:
        raise LayoutError('layout %s: %s' % (lay.get('name') if isinstance(lay, dict) else '?',
                                             '; '.join(probs)))
    return lay


# -- reading a checked layout -------------------------------------------------------------------

def names_of(lay, role):
    """The process names of a role, in name order."""
    return sorted(n for n, p in (lay.get('processes') or {}).items() if p.get('role') == role)


def first_cn(lay):
    cns = names_of(lay, 'cn')
    return cns[0] if cns else None


def dn_disk(lay, name):
    d = dict((lay['processes'][name].get('disk') or {}))
    d.setdefault('kind', 'aio-file')
    return d


def raw_blk4k(lay):
    """True if the raw case's disk (the layout's first DN's: stacks/raw.py) has the option
    blk4k, so that its rows through dnv_blk4k run (matrix.estimate's blk4k). Pure."""
    dns = names_of(lay, 'dn')
    return bool(dns) and bool(dn_disk(lay, dns[0]).get('blk4k'))


def disk_block_size(disk):
    """The block size of a checked DN disk's own bdev, the drive or image as the raw case sees
    it (under dnv_blk4k: the adapter's base): an aio-file disk's block_size (4096, or 512 with
    blk4k); an aio-dev disk's 4096; a pcie disk's LBA format in use as check_lba recorded it
    (lba_ds), else 512 under blk4k and 4096 without. The DN's store sees 4096 whatever this is
    (dnv_blk4k's blocks over 512). Pure."""
    kind = disk.get('kind') or 'aio-file'
    if kind == 'pcie':
        ds = disk.get('lba_ds')
        if isinstance(ds, int) and not isinstance(ds, bool):
            return 1 << ds
        return BLK4K_BASE_SIZE if disk.get('blk4k') else BLOCK_SIZE
    return int(disk.get('block_size') or BLOCK_SIZE)


def huge_mb(lay):
    """Hugepage MB of every process of the layout and of spdk_nvme_perf at once."""
    return (sum(int(p.get('mem_mb') or 0) for p in (lay.get('processes') or {}).values())
            + int((lay.get('nvme_perf') or {}).get('mem_mb') or 0))


def node_demand(lay, cpus):
    """{NUMA node: hugepage MB} that a resolved layout's SPDK processes (every process and
    spdk_nvme_perf) take at once, each process's mem_mb split over the nodes of its cores in
    proportion to them, as DPDK splits -m over the sockets of its lcores (no --socket-mem: SPDK
    passes -m only); a CPU lscpu does not list counts on node 0. Pure."""
    node_of = {c['cpu']: c['node'] for c in cpus}
    out = {}
    procs = [(p['cores'], p.get('mem_mb')) for p in (lay.get('processes') or {}).values()]
    nvp = lay.get('nvme_perf') or {}
    if nvp.get('cores') is not None:
        procs.append((nvp['cores'], nvp.get('mem_mb')))
    for cores, mb in procs:
        ids = cores_of(cores)[0]
        mb = int(mb or 0)
        if not ids or not mb:
            continue
        per = {}
        for c in ids:
            n = node_of.get(c, 0)
            per[n] = per.get(n, 0) + 1
        for n, k in per.items():
            out[n] = out.get(n, 0) + mb * k / float(len(ids))
    return {n: int(round(v)) for n, v in sorted(out.items())}


def node_hugepages(sysfs='/sys'):
    """{NUMA node: {total, free}} of the 2 MiB hugepages of each node (reads
    /sys/devices/system/node/node<N>/hugepages/hugepages-2048kB); {} when the kernel shows no
    node."""
    base = os.path.join(sysfs, 'devices', 'system', 'node')
    out = {}
    for name in sorted(os.listdir(base)) if os.path.isdir(base) else []:
        m = re.match(r'^node(\d+)$', name)
        if not m:
            continue
        d = os.path.join(base, name, 'hugepages', 'hugepages-2048kB')
        vals = {}
        for key, fname in (('total', 'nr_hugepages'), ('free', 'free_hugepages')):
            try:
                with open(os.path.join(d, fname)) as f:
                    vals[key] = int(f.read().strip())
            except (OSError, ValueError):
                vals[key] = None
        out[int(m.group(1))] = vals
    return out


def hugepage_problem(demand, have):
    """Why the nodes' free 2 MiB hugepages (have: node_hugepages) cannot give the layout's
    processes their memory on their own node (demand: node_demand), or None. Without it DPDK
    takes what a node lacks from another node's pages, silently, and the processes run on far
    memory (perf/README.md, working choice 49). Pure."""
    short = []
    for n, mb in sorted(demand.items()):
        free = (have.get(n) or {}).get('free')
        if free is None:
            if len(demand) > 1 or have:
                short.append('node %d: %d MB wanted, its free hugepages not read' % (n, mb))
            continue
        if free * 2 < mb:
            short.append('node %d: %d MB wanted, %d x 2 MiB free (%d MB)' % (n, mb, free,
                                                                            free * 2))
    if not short:
        return None
    want = max(int((mb + 1) // 2) for mb in demand.values())
    return ('the 2 MiB hugepages of a NUMA node are fewer than the layout\'s processes on that '
            'node take (%s): DPDK would take the rest from another node, silently; reserve them '
            'per node (scripts/vm-setup.sh --perf --hugepages %d reserves that many on every '
            'node; by hand: echo N > /sys/devices/system/node/node<N>/hugepages/'
            'hugepages-2048kB/nr_hugepages)' % ('; '.join(short), want))


def selects_drives(lay):
    """True when a pcie disk or the unclean drive is still named by "select" (no traddr)."""
    for n in names_of(lay, 'dn'):
        d = dn_disk(lay, n)
        if d['kind'] == 'pcie' and not d.get('traddr'):
            return True
    od = lay.get('devices') or {}
    return bool(od.get('unclean_select')) and not od.get('unclean_traddr')


def is_resolved(lay):
    """True when no "auto" cores and no unresolved "select" disk are left."""
    vals = [p.get('cores') for p in lay['processes'].values()]
    vals += [(lay.get('nvme_perf') or {}).get('cores'), section(lay, 'fio').get('cpus')]
    sw = lay.get('cn_core_sweep') or {}
    if sw.get('cores') is not None:
        vals.append(sw['cores'])
    for v in vals:
        if isinstance(v, str) and v.startswith('auto:'):
            return False
    for n in names_of(lay, 'dn'):
        d = dn_disk(lay, n)
        if d['kind'] == 'pcie' and not d.get('traddr'):
            return False
    return True


def discards(lay):
    return lay.get('numbers') == 'discard'


def cpus_of(lay, where):
    """CPU ids of a resolved layout's cores: where = a process name, 'nvme_perf' or 'fio'."""
    if where == 'nvme_perf':
        v = lay['nvme_perf']['cores']
    elif where == 'fio':
        v = section(lay, 'fio')['cpus']
    else:
        v = lay['processes'][where]['cores']
    ids, auto = cores_of(v)
    if auto:
        raise ValueError('%s: cores %r not resolved' % (where, v))
    return ids


def sweep(lay):
    """(counts, CPU ids) of the CN core sweep of a resolved layout ([] counts: none)."""
    sw = lay.get('cn_core_sweep') or {}
    counts = list(sw.get('counts') or [])
    if not counts:
        return [], []
    cores = sw.get('cores')
    ids = cores_of(cores)[0] if cores is not None else cpus_of(lay, first_cn(lay))
    return counts, ids


def with_cn_cores(lay, cn, cores):
    """A copy of a resolved layout whose CN cn runs on cores (the sweep)."""
    out = copy.deepcopy(lay)
    out['processes'][cn]['cores'] = list(cores)
    return out


def world_layout(lay, names=None):
    """The layout lab/dnvlab/world.World takes: the processes named (default all), cores as
    lists, every DN's disk as resolved. A new dict."""
    procs = {}
    for n, p in lay['processes'].items():
        if names is not None and n not in names:
            continue
        q = {k: copy.deepcopy(v) for k, v in p.items() if k in ('role', 'cores', 'mem_mb', 'port',
                                                                 'addr', 'disk')}
        q['cores'] = cores_of(p['cores'])[0]
        procs[n] = q
    return {'layout': LAYOUT_VERSION, 'name': lay['name'], 'processes': procs}


# -- resolution on a machine ----------------------------------------------------------------------

def parse_lscpu(text):
    """`lscpu -p=CPU,CORE,SOCKET,NODE` as [{cpu, core, socket, node}] (offline CPUs and comment
    lines skipped; an empty NODE reads 0)."""
    out = []
    for line in (text or '').splitlines():
        line = line.strip()
        if not line or line.startswith('#'):
            continue
        f = line.split(',')
        if len(f) < 3 or not f[0].isdigit():
            continue
        node = f[3] if len(f) > 3 and f[3].strip().isdigit() else '0'
        out.append({'cpu': int(f[0]), 'core': int(f[1] or 0), 'socket': int(f[2] or 0),
                    'node': int(node)})
    return out


def physical_cores(cpus):
    """{node: [first hardware thread of each physical core, ...]} in CPU order; the physical
    core of CPU 0 is left out (the system's)."""
    first = {}
    for c in sorted(cpus, key=lambda x: x['cpu']):
        key = (c['socket'], c['core'])
        if key not in first:
            first[key] = c
    zero = next(((c['socket'], c['core']) for c in cpus if c['cpu'] == 0), None)
    out = {}
    for key, c in sorted(first.items(), key=lambda kv: kv[1]['cpu']):
        if key == zero:
            continue
        out.setdefault(c['node'], []).append(c['cpu'])
    return out


def blk_mq_groups(cpus, nq):
    """The CPU groups the kernel host's nq hardware queues get (blk_mq_map_queues, whose
    group_cpus_evenly in the kernel's lib/group_cpus.c is simulated here over lscpu's rows;
    pure): [[CPU ids], ...], queue i's group i. Each NUMA node gets groups in proportion to its
    CPUs, at least one (alloc_nodes_groups), the nodes taken from the fewest CPUs up; in a node
    each group takes the next CPUs in id order, each CPU's sibling threads with it
    (grp_spread_init_one); with no more queues than nodes, each node's CPUs go whole to the
    queues in turn. The kernel sorts nodes of equal size in no set order (here: by node id),
    so which queue number a group gets may differ on the machine; the groups themselves, what
    the choice of fio's CPUs needs (queues.py), do not. The lane's 8 CPUs at 2 queues: 0-3 and
    4-7, as its heads show."""
    rows = sorted(cpus, key=lambda x: x['cpu'])
    by_node = {}
    for c in rows:
        by_node.setdefault(c['node'], []).append(c['cpu'])
    siblings = {}
    for c in rows:
        siblings.setdefault((c['socket'], c['core']), []).append(c['cpu'])
    core_of = {c['cpu']: (c['socket'], c['core']) for c in rows}
    nq = max(1, int(nq))
    groups = [[] for _ in range(nq)]
    nodes = sorted(by_node)
    if not nodes:
        return groups
    if nq <= len(nodes):
        for i, n in enumerate(nodes):
            groups[i % nq] += by_node[n]
        return [sorted(g) for g in groups]
    remaining = sum(len(v) for v in by_node.values())
    numgrps = min(remaining, nq)
    order = sorted(nodes, key=lambda n: (len(by_node[n]), n))
    alloc = {}
    for n in order:
        ncpus = len(by_node[n])
        alloc[n] = max(1, numgrps * ncpus // remaining)
        remaining -= ncpus
        numgrps -= alloc[n]
    cur = 0
    for n in order:
        nmsk = list(by_node[n])
        ncpus, ng = len(nmsk), alloc[n]
        extra = ncpus - ng * (ncpus // ng)
        for _v in range(ng):
            per = ncpus // ng
            if extra:
                per += 1
                extra -= 1
            if cur >= nq:
                cur = 0
            while per > 0 and nmsk:
                cpu = nmsk.pop(0)
                groups[cur].append(cpu)
                per -= 1
                for sib in siblings[core_of[cpu]]:
                    if per <= 0:
                        break
                    if sib in nmsk:
                        nmsk.remove(sib)
                        groups[cur].append(sib)
                        per -= 1
            cur += 1
    return [sorted(g) for g in groups]


def group_reader(groups):
    """bdf -> its IOMMU group id (None: no group) from groups as resolve() and select_drives()
    take it: None (no group read: every drive without one), a reader (read_iommu_group: {group,
    devices} or None; or one that gives the group id itself), or a map {bdf: group id, or
    read_iommu_group's dict, or None}."""
    if groups is None:
        return lambda bdf: None
    if callable(groups):
        get = groups
    else:
        low = {str(k).lower(): v for k, v in groups.items()}

        def get(bdf):
            return low.get(bdf.lower())

    def gid(bdf):
        v = get(bdf)
        return v.get('group') if isinstance(v, dict) else v
    return gid


def select_drives(devices, model=None, root_bdfs=(), groups=None):
    """The drives "instance-store:<i>" picks from, in the selection's order: NVMe controllers
    whose model is model (any if None), the root disk's controllers left out, grouped by IOMMU
    group (groups: group_reader's; a drive without a group is a group of its own), the groups in
    the order of their lowest PCI address, each group's drives in PCI address order; then the
    first drive of each group in that order, then the second of each, and so on. So the first
    drives, as many as there are groups, are each in a group of its own: VFIO lets one process
    open a group, and each DN is its own SPDK process (decision row 57).
    Without IOMMU groups (groups None, or no drive in one), or with one drive per group, the
    order is PCI address order. Pure, but for what a reader passed as groups reads."""
    root = {b.lower() for b in root_bdfs or ()}
    cands = sorted([d for d in devices if d.get('bdf') and d['bdf'].lower() not in root
                    and (model is None or (d.get('model') or '').strip() == model)],
                   key=lambda d: d['bdf'].lower())
    gid = group_reader(groups)
    by, index = [], {}
    for d in cands:
        g = gid(d['bdf'])
        if g is None:
            by.append([d])
            continue
        key = str(g)
        if key not in index:
            index[key] = len(by)
            by.append([])
        by[index[key]].append(d)
    out = []
    for i in range(max([len(g) for g in by] or [0])):
        out += [g[i] for g in by if len(g) > i]
    return out


def resolve(lay, cpus, devices, root_bdfs=(), groups=None):
    """A resolved copy of lay: every "select" disk gets the PCI address (and numa node) of the
    i-th selected drive (select_drives: one drive of each IOMMU group before a second of any;
    groups: the drives' IOMMU groups as group_reader takes them, read only when the layout
    still selects a drive; None: no group, so PCI address order), and so does
    devices.unclean_select; every "auto:N" cores value gets N CPUs, one hardware thread per
    physical core, never the core of CPU 0. fio's "auto:N" first: one physical core in each of
    the CPU groups the kernel host's N hardware queues will have (blk_mq_groups: fio runs on one
    CPU per queue, and with the full checks never on a core a CN, a DN or CPU 0 holds,
    queues.py; perf/README.md, working choice 36), the group's last free core, kept from every
    other process (in the layout's order the cores off the node most DNs use first, so that a
    one-job point runs there; a group with no free core leaves its slot to the step below). Then
    the DNs (on their drive's node), then the CNs (on the node most DNs use), then spdk_nvme_perf,
    the rest of fio and the host process (on the other nodes first, then wherever cores are
    left). LayoutError when something cannot be placed. root_bdfs None (root_controllers could
    not resolve the root's device): selecting a drive on a machine that lists NVMe controllers
    is refused, since the root drive could be among them."""
    out = copy.deepcopy(lay)
    dev = section(lay, 'devices')
    if root_bdfs is None and devices and selects_drives(lay):
        raise LayoutError('the root file system\'s block device could not be resolved (its '
                          'device number in /sys/dev/block, its mount source in '
                          '/sys/class/block): no drive is selected on a machine with NVMe '
                          'controllers (%d listed), since the root drive could be among them; '
                          'name the drives by traddr' % len(devices))
    drives = select_drives(devices, dev.get('select_model'), root_bdfs,
                           groups if selects_drives(lay) else None)
    taken_bdf = set()
    node_of_dn = {}
    for n in names_of(out, 'dn'):
        d = out['processes'][n].setdefault('disk', {'kind': 'aio-file'})
        if d.get('kind') != 'pcie':
            continue
        if not d.get('traddr'):
            m = SELECT_RE.match(str(d.get('select') or ''))
            if not m:
                raise LayoutError('DN %s: a pcie disk with neither traddr nor select' % n)
            i = int(m.group(1))
            if i >= len(drives):
                raise LayoutError('DN %s: %s, but %d drive(s) of model %r are present on the '
                                  'kernel NVMe driver (drives bound to vfio-pci or '
                                  'uio_pci_generic leave its list: run with the layout the '
                                  'kernel phase saved, run_perf.py --save-resolved)'
                                  % (n, d['select'], len(drives), dev.get('select_model')))
            d['traddr'] = drives[i]['bdf']
        if d['traddr'].lower() in taken_bdf:
            raise LayoutError('DN %s: drive %s is taken twice' % (n, d['traddr']))
        taken_bdf.add(d['traddr'].lower())
        hit = next((x for x in devices if (x.get('bdf') or '').lower() == d['traddr'].lower()),
                   None)
        if hit is not None and hit.get('node') is not None:
            node_of_dn[n] = int(hit['node'])
            d['numa_node'] = int(hit['node'])
    od = out.get('devices') or {}
    m = SELECT_RE.match(str(od.get('unclean_select') or ''))
    if m and not od.get('unclean_traddr'):
        i = int(m.group(1))
        if i < len(drives) and drives[i]['bdf'].lower() not in taken_bdf:
            od['unclean_traddr'] = drives[i]['bdf']
        else:
            od['unclean_note'] = ('no drive for unclean_load.py\'s nvme base: %s, %d drive(s) '
                                  'of model %r, %s' % (od['unclean_select'], len(drives),
                                                       dev.get('select_model'),
                                                       'that one a DN\'s' if i < len(drives)
                                                       else 'the DNs take theirs'))
    if od.get('unclean_traddr') and od['unclean_traddr'].lower() in taken_bdf:
        raise LayoutError('devices: unclean_traddr %s is a DN\'s drive' % od['unclean_traddr'])
    free = physical_cores(cpus)
    used = set()
    for p in out['processes'].values():
        ids, _ = cores_of(p['cores'])
        used.update(ids)
    for v in ((out.get('nvme_perf') or {}).get('cores'), section(out, 'fio').get('cpus')):
        if v is not None:
            used.update(cores_of(v)[0])
    for node in free:
        free[node] = [c for c in free[node] if c not in used]
    nodes = sorted(free)
    dn_nodes = [node_of_dn[n] for n in sorted(node_of_dn)]
    main = max(set(dn_nodes), key=dn_nodes.count) if dn_nodes else (nodes[0] if nodes else 0)

    def take(n, prefer, what):
        order = [x for x in prefer if x in free] + [x for x in nodes if x not in prefer]
        got = []
        for node in order:
            while free.get(node) and len(got) < n:
                got.append(free[node].pop(0))
        if len(got) < n:
            raise LayoutError('%s: %d CPUs wanted, %d physical cores left' % (what, n, len(got)))
        return sorted(got)

    def auto(v):
        try:
            ids, k = cores_of(v)
        except ValueError:
            return 0
        return k

    others = [x for x in nodes if x != main] + [main]
    fio = out.setdefault('fio', {})
    fio_k = auto(fio.get('cpus'))
    node_of = {c['cpu']: c['node'] for c in cpus}
    reserved = []
    if fio_k:
        for grp in blk_mq_groups(cpus, fio_k):
            members = set(grp)
            cands = [c for node in nodes for c in free[node] if c in members]
            if cands:
                c = max(cands)
                free[node_of[c]].remove(c)
                reserved.append(c)
    for n in names_of(out, 'dn'):
        k = auto(out['processes'][n]['cores'])
        if k:
            out['processes'][n]['cores'] = take(k, [node_of_dn.get(n, main)], 'DN %s' % n)
    for n in names_of(out, 'cn'):
        k = auto(out['processes'][n]['cores'])
        if k:
            out['processes'][n]['cores'] = take(k, [main], 'CN %s' % n)
    nvp = out.get('nvme_perf') or {}
    if auto(nvp.get('cores')):
        nvp['cores'] = take(auto(nvp['cores']), others, 'nvme_perf')
    if fio_k:
        rest = take(fio_k - len(reserved), others, 'fio') if fio_k > len(reserved) else []
        fio['cpus'] = sorted(reserved, key=lambda c: (node_of[c] == main, c)) + rest
    for n in names_of(out, 'host'):
        k = auto(out['processes'][n]['cores'])
        if k:
            out['processes'][n]['cores'] = take(k, others, 'host')
    sw = out.get('cn_core_sweep')
    if isinstance(sw, dict) and sw.get('cores') is not None and auto(sw['cores']):
        sw['cores'] = take(auto(sw['cores']), [main], 'cn_core_sweep')
    out['resolved'] = True
    return out


def check_lba(lay, read_id_ns):
    """lay with lba_ds on every pcie disk whose drive read_id_ns(bdf) can read (`nvme id-ns -o
    json` of its namespace 1 as a dict; None: the drive is not on the kernel driver, so it is
    left to the DN's own check), after lba_decision() with the disk's blk4k: LayoutError for a
    drive whose format in use the disk cannot take (its message names the format to use, the way
    out for a drive of 512-byte formats, or, for a blk4k drive that offers a 4096-byte format,
    the owner to ask: "ask" stops the run as "refuse" does). The recorded lba_ds is 12, or 9
    under blk4k. A disk that already has lba_ds is not read again. The drive of
    unclean_load.py's nvme base (devices.unclean_traddr) the same way (unclean_lba_ds, with
    devices.unclean_blk4k), so that its format is known while it is still on the kernel driver,
    not at the session's last step (perf/aws/README.md, section 5). A new dict."""
    out = copy.deepcopy(lay)
    todo = []
    for n in names_of(out, 'dn'):
        d = out['processes'][n].get('disk') or {}
        if d.get('kind') != 'pcie' or not d.get('traddr') or d.get('lba_ds') is not None:
            continue
        todo.append((d, 'traddr', 'lba_ds', 'DN %s: drive %s' % (n, d['traddr']), '',
                     bool(d.get('blk4k'))))
    od = out.get('devices') or {}
    if od.get('unclean_traddr') and od.get('unclean_lba_ds') is None:
        todo.append((od, 'unclean_traddr', 'unclean_lba_ds',
                     'the drive of unclean_load.py\'s nvme base (devices.unclean_traddr) %s'
                     % od['unclean_traddr'],
                     '; or take devices.unclean_select out of the layout (measure-unclean then '
                     'without its nvme base)', bool(od.get('unclean_blk4k'))))
    for d, addr, key, what, alt, blk4k in todo:
        doc = read_id_ns(d[addr])
        if doc is None:
            continue
        dec = lba_decision(doc, what, blk4k=blk4k)
        if dec['action'] != 'ok':
            raise LayoutError(dec['message'] + ('; the kit formats nothing (perf/aws/README.md, '
                                                'section 6)' if dec['action'] == 'format'
                                                else '') + alt)
        d[key] = lba_formats(doc)[0][dec['index']]['ds']
    return out


def save(lay, path):
    """Write a (resolved) layout to path as JSON (a new file, replaced atomically)."""
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    tmp = path + '.tmp'
    with open(tmp, 'w') as f:
        json.dump(lay, f, indent=1, sort_keys=True)
        f.write('\n')
    os.replace(tmp, path)


def nvme_controller(bdf, sysfs='/sys'):
    """/dev/nvmeX, the controller of the PCIe NVMe device at bdf on the kernel driver, or None
    (reads sysfs)."""
    base = os.path.join(sysfs, 'bus', 'pci', 'devices', bdf, 'nvme')
    for ctrl in sorted(os.listdir(base)) if os.path.isdir(base) else []:
        if re.match(r'^nvme\d+$', ctrl):
            return '/dev/' + ctrl
    return None


def read_id_ns(bdf):
    """`nvme id-ns /dev/nvmeX --namespace-id=1 -o json` of the drive at bdf, or None when the
    drive is not on the kernel NVMe driver (an Identify command through the controller: a
    read)."""
    import subprocess
    dev = nvme_controller(bdf)
    if dev is None or not os.path.exists(dev):
        return None
    res = subprocess.run(['nvme', 'id-ns', dev, '--namespace-id=1', '-o', 'json'],
                         stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=60)
    if res.returncode != 0:
        raise LayoutError('nvme id-ns %s (drive %s): rc %d: %s'
                          % (dev, bdf, res.returncode, res.stderr.strip()[-300:]))
    return json.loads(res.stdout)


def probe_cpus():
    """The machine's CPU list (lscpu -p=CPU,CORE,SOCKET,NODE; a read)."""
    import subprocess
    res = subprocess.run(['lscpu', '-p=CPU,CORE,SOCKET,NODE'], stdout=subprocess.PIPE,
                         stderr=subprocess.PIPE, text=True, timeout=30)
    return parse_lscpu(res.stdout)


def probe_drives(sysfs='/sys'):
    """The machine's NVMe controllers from sysfs (reads only): [{name, bdf, model, serial,
    firmware, node, transport}], PCIe ones with their PCI address."""
    base = os.path.join(sysfs, 'class', 'nvme')
    out = []
    for name in sorted(os.listdir(base)) if os.path.isdir(base) else []:
        d = os.path.join(base, name)

        def rd(*p):
            try:
                with open(os.path.join(d, *p)) as f:
                    return f.read().strip()
            except OSError:
                return None
        if rd('transport') not in (None, 'pcie'):
            continue
        bdf = None
        try:
            bdf = os.path.basename(os.path.realpath(os.path.join(d, 'device')))
        except OSError:
            pass
        node = rd('device', 'numa_node')
        out.append({'name': name, 'bdf': bdf if bdf and BDF_RE.match(bdf) else None,
                    'model': rd('model'), 'serial': rd('serial'), 'firmware': rd('firmware_rev'),
                    'node': max(0, int(node)) if node and node.lstrip('-').isdigit() else 0})
    return out


NVME_DISK_RE = re.compile(r'^nvme\d+(c\d+)?n\d+$')
MAX_STACK_DEPTH = 8                 # device-mapper or md levels followed below the root


def _last_bdf(path):
    """The last PCI address among a sysfs path's components (the device nearest the leaf,
    below any bridge), or None."""
    hit = None
    for part in path.split(os.sep):
        if BDF_RE.match(part):
            hit = part
    return hit


def _disk_controllers(disk, sysfs):
    """PCI addresses of the NVMe controllers of a whole disk (its sysfs folder, real path):
    a namespace's own controller (its path's last PCI address); a native multipath head's (no
    PCI address in its path) from its multipath/ paths, else from the controllers its subsystem
    lists. [] for a disk that is not an NVMe namespace."""
    if not NVME_DISK_RE.match(os.path.basename(disk)):
        return []
    bdf = _last_bdf(disk)
    if bdf:
        return [bdf]
    out = []
    mp = os.path.join(disk, 'multipath')
    for ent in sorted(os.listdir(mp)) if os.path.isdir(mp) else []:
        b = _last_bdf(os.path.realpath(os.path.join(mp, ent)))
        if b:
            out.append(b)
    if not out:
        sub = os.path.dirname(disk)
        for ent in sorted(os.listdir(sub)) if os.path.isdir(sub) else []:
            if re.match(r'^nvme\d+$', ent):
                b = _last_bdf(os.path.realpath(os.path.join(sysfs, 'class', 'nvme', ent,
                                                            'device')))
                if b:
                    out.append(b)
    return out


def _below(dev, sysfs, depth=0):
    """The whole disks below a block device (its sysfs folder, real path): itself, the disk of a
    partition, the disks below a device-mapper or md device's slaves (each followed down).
    ValueError when the stack is deeper than MAX_STACK_DEPTH."""
    if depth > MAX_STACK_DEPTH:
        raise ValueError('more than %d levels of devices below the root' % MAX_STACK_DEPTH)
    if os.path.exists(os.path.join(dev, 'partition')):
        return _below(os.path.dirname(dev), sysfs, depth + 1)
    slaves = os.path.join(dev, 'slaves')
    names = sorted(os.listdir(slaves)) if os.path.isdir(slaves) else []
    if not names:
        return [dev]
    out = []
    for n in names:
        out += _below(os.path.realpath(os.path.join(slaves, n)), sysfs, depth + 1)
    return out


def root_device(sysfs='/sys', mounts='/proc/mounts', st_dev=None):
    """The sysfs folder (real path) of the block device that holds the root file system, found
    through the system rather than by its name (an image may show it as /dev/root): the device
    number of "/" (os.stat; st_dev for the unit tests) as /sys/dev/block/<major>:<minor>; when
    "/" has no block device number of its own (btrfs, for one), the mount table's source of "/"
    as /sys/class/block/<its kernel name>. None when neither resolves (an overlay, a network
    root, a container). Reads only."""
    if st_dev is None:
        try:
            st_dev = os.stat('/').st_dev
        except OSError:
            st_dev = None
    if st_dev is not None:
        p = os.path.join(sysfs, 'dev', 'block', '%d:%d' % (os.major(st_dev), os.minor(st_dev)))
        if os.path.exists(p):
            return os.path.realpath(p)
    src = None
    try:
        with open(mounts) as f:
            for line in f:
                q = line.split()
                if len(q) >= 2 and q[1] == '/':
                    src = q[0]
    except OSError:
        return None
    if src and src.startswith('/dev/'):
        p = os.path.join(sysfs, 'class', 'block', os.path.basename(os.path.realpath(src)))
        if os.path.exists(p):
            return os.path.realpath(p)
    return None


def root_controllers(sysfs='/sys', mounts='/proc/mounts', st_dev=None):
    """PCI addresses of the NVMe controllers that hold the root file system (reads only): the
    root's block device (root_device), down through a partition and any device-mapper or md
    slaves to its whole disks, each NVMe namespace among them to its controller. [] when the
    root is on no NVMe drive; None when the root's device cannot be resolved (resolve() then
    refuses to select drives on a machine that has NVMe controllers)."""
    dev = root_device(sysfs, mounts, st_dev)
    if dev is None:
        return None
    try:
        disks = _below(dev, sysfs)
    except (OSError, ValueError):
        return None
    out = []
    for d in disks:
        for b in _disk_controllers(d, sysfs):
            if b not in out:
                out.append(b)
    return sorted(out)


# -- IOMMU groups: the drives handed to SPDK go by whole groups -----------------------------------

NVME_CLASS = '0x0108'               # PCI class 01 (storage), subclass 08 (NVM)
PCI_BRIDGE_CLASS = '0x0604'         # PCI class 06 (bridge), subclass 04 (PCI-to-PCI: a root port,
                                    # a switch port)


def pci_info(bdf, sysfs='/sys'):
    """{bdf, class, vendor, device, model, driver} of a PCI device from sysfs (reads only):
    model is an NVMe controller's model string while it is on the kernel NVMe driver, else
    None; driver the bound driver's name, None when unbound."""
    d = os.path.join(sysfs, 'bus', 'pci', 'devices', bdf)

    def rd(*p):
        try:
            with open(os.path.join(d, *p)) as f:
                return f.read().strip()
        except OSError:
            return None
    model = None
    nv = os.path.join(d, 'nvme')
    for c in sorted(os.listdir(nv)) if os.path.isdir(nv) else []:
        model = rd('nvme', c, 'model') or model
    drv = os.path.join(d, 'driver')
    return {'bdf': bdf, 'class': rd('class'), 'vendor': rd('vendor'), 'device': rd('device'),
            'model': model, 'driver': (os.path.basename(os.path.realpath(drv))
                                       if os.path.exists(drv) else None)}


def read_iommu_group(bdf, sysfs='/sys'):
    """{group, devices: [pci_info of each member, in PCI address order]} of the IOMMU group of
    the PCI device at bdf, or None when it has none (no IOMMU: a virtual instance, a kernel
    without one). Reads sysfs only (/sys/bus/pci/devices/<bdf>/iommu_group ->
    /sys/kernel/iommu_groups/<n>/devices)."""
    link = os.path.join(sysfs, 'bus', 'pci', 'devices', bdf, 'iommu_group')
    if not os.path.exists(link):
        return None
    gdir = os.path.realpath(link)
    name = os.path.basename(gdir)
    devs = os.path.join(gdir, 'devices')
    members = sorted(os.listdir(devs)) if os.path.isdir(devs) else [bdf]
    return {'group': int(name) if name.isdigit() else name,
            'devices': [pci_info(m, sysfs) for m in members]}


def handover_drives(lay):
    """The PCI addresses a resolved layout hands to SPDK: every DN's pcie drive, then the drive
    of unclean_load.py's nvme base (devices.unclean_traddr), each once, in that order."""
    out = []
    for n in names_of(lay, 'dn'):
        d = dn_disk(lay, n)
        if d['kind'] == 'pcie' and d.get('traddr') and d['traddr'] not in out:
            out.append(d['traddr'])
    u = (lay.get('devices') or {}).get('unclean_traddr')
    if u and u not in out:
        out.append(u)
    return out


def record_iommu(lay, read_group):
    """lay with devices.iommu_groups {drive: read_group(drive)} for every drive it hands to SPDK
    (handover_drives) that has an IOMMU group, read at resolution while the drives are on the
    kernel NVMe driver (so their model strings are known); a layout that has the key already
    (a saved layout run again) is not read again, and on a machine without IOMMU groups nothing
    is added. A new dict."""
    out = copy.deepcopy(lay)
    if 'iommu_groups' in (out.get('devices') or {}):
        return out
    groups = {}
    for bdf in handover_drives(out):
        g = read_group(bdf)
        if g:
            groups[bdf] = g
    if groups:
        out.setdefault('devices', {})['iommu_groups'] = groups
    return out


def _member(group, bdf):
    return next((m for m in (group or {}).get('devices') or () if m.get('bdf') == bdf), None)


def is_nvme(info):
    return str((info or {}).get('class') or '').lower().startswith(NVME_CLASS)


def is_bridge(info):
    return str((info or {}).get('class') or '').lower().startswith(PCI_BRIDGE_CLASS)


def group_ids(lay, groups=None):
    """{drive (lower case): IOMMU group id} of the groups recorded for a resolved layout (groups:
    {drive: read_iommu_group}, default the layout's devices.iommu_groups): a drive is in a group
    when it is recorded with it or listed among its members. {} on a machine without IOMMU
    groups. Pure."""
    if groups is None:
        groups = (lay.get('devices') or {}).get('iommu_groups') or {}
    group_of = {}
    for bdf, g in sorted(groups.items()):
        if not g:
            continue
        group_of.setdefault(bdf.lower(), g.get('group'))
        for m in g.get('devices') or ():
            if m.get('bdf'):
                group_of.setdefault(m['bdf'].lower(), g.get('group'))
    return group_of


def shared_groups(lay, groups=None):
    """[(group, [(DN, drive), ...]), ...]: the IOMMU groups that hold the pcie drives of two or
    more DNs of a resolved layout (groups: {drive: read_iommu_group}, default the layout's
    devices.iommu_groups; a drive is in a group when it is recorded with it or listed among its
    members: group_ids), in group order, each group's DNs in name order. The unclean drive is
    not counted: measure-unclean runs alone. [] on a machine without IOMMU groups. Pure."""
    group_of = group_ids(lay, groups)
    by = {}
    for n in names_of(lay, 'dn'):
        d = dn_disk(lay, n)
        if d['kind'] != 'pcie' or not d.get('traddr'):
            continue
        gid = group_of.get(d['traddr'].lower())
        if gid is not None:
            by.setdefault(gid, []).append((n, d['traddr']))
    return [(gid, dns) for gid, dns in sorted(by.items(), key=lambda kv: (
        isinstance(kv[0], str), kv[0])) if len(dns) > 1]


def _and(items):
    items = list(items)
    return items[0] if len(items) == 1 else '%s and %s' % (', '.join(items[:-1]), items[-1])


def shared_group_problem(lay, groups=None):
    """Why the SPDK cases cannot run on a resolved layout whose DNs' drives share an IOMMU group
    (shared_groups), or None. Every DN is its own SPDK process, an independent DPDK primary
    allowed only its own drive, and every case but raw starts them all at once; VFIO lets one
    process open a group (DPDK opens /dev/vfio/<group> itself, and a second open of the group
    fails with EBUSY), so each DN after the first of a group would fail to attach its drive. The
    selection takes one drive of each IOMMU group before a second of any (select_drives, decision
    row 57), so DNs whose drives it selected share a group only where a
    select reaches past the number of the machine's IOMMU groups. For pcie DNs that select
    instance-store:0 to N-1 (every AWS layout) that is a machine whose drives are in fewer
    IOMMU groups than the N DNs: the message says so and names the DNs; for other selects it
    names the selects that reach past the groups (in each shared group, every DN but the one of
    the lowest select). A DN whose drive the layout names by traddr takes it whatever its group,
    and the message names it instead. Either way a billing box is collected,
    terminated, then the owner asked. Not refused at the resolution: the kernel phase runs on
    the kernel driver. Pure."""
    shared = shared_groups(lay, groups)
    if not shared:
        return None
    named = [n for _, dns in shared for n, _ in dns if not dn_disk(lay, n).get('select')]
    if named:
        cause = ('%s by traddr, which the kit takes whatever its IOMMU group: name drives in '
                 'distinct groups, or select them ("instance-store:<i>", one drive of each '
                 'group before a second of any)'
                 % ('The drive of DN %s is named' % named[0] if len(named) == 1
                    else 'The drives of DNs %s are named' % _and(named)))
    else:
        pcie = [n for n in names_of(lay, 'dn') if dn_disk(lay, n)['kind'] == 'pcie']
        index = {}
        for n in pcie:
            m = SELECT_RE.match(str(dn_disk(lay, n).get('select') or ''))
            if m:
                index[n] = int(m.group(1))
        if sorted(index.values()) == list(range(len(pcie))):
            cause = ('The kit selects one drive of each IOMMU group before a second of any (the '
                     'owner\'s decision of 2026-12-14), so this machine\'s drives are in fewer '
                     'IOMMU groups than the layout has pcie DNs (%d: %s), and the layout\'s SPDK '
                     'cases cannot run on it' % (len(pcie), _and(pcie)))
        else:
            # the DNs of each shared group but the one of its lowest select: each takes a
            # second drive of its group, so its select is past the machine's groups
            past = sorted(n for _, dns in shared
                          for _, n in sorted((index.get(n, -1), n) for n, _ in dns)[1:])
            past = ['%s (%s)' % (n, dn_disk(lay, n).get('select')) for n in past]
            cause = ('The kit selects one drive of each IOMMU group before a second of any (the '
                     'owner\'s decision of 2026-12-14), so a select takes a second drive of a '
                     'group only past the number of IOMMU groups among this machine\'s drives, '
                     'as %s here, and the layout\'s SPDK cases cannot run on it (the selects '
                     'instance-store:0 to N-1 of N pcie DNs share no group on a machine of N '
                     'groups or more)'
                     % ('the select of DN %s does' % past[0] if len(past) == 1
                        else 'the selects of DNs %s do' % _and(past)))
    return ('%s: the DNs run at the same time, each its own SPDK process (stock, dnv and the '
            'x_* cases start them all), and VFIO lets one process open an IOMMU group: DPDK '
            'opens /dev/vfio/<group> itself in each primary process, and the second open fails '
            'with EBUSY, so the second DN of a group would not attach its drive. %s; on a '
            'billing box: collect, terminate, ask. The unclean drive may share a DN\'s group '
            '(measure-unclean runs alone), and the kernel phase, its drives on the kernel '
            'driver, is not affected'
            % ('; '.join('IOMMU group %s holds the drives of DNs %s' % (
                gid, _and('%s (%s)' % (n, b) for n, b in dns)) for gid, dns in shared), cause))


def hand_over(lay, groups=None, root_bdfs=(), at_once=True):
    """(the PCI addresses to hand to SPDK, None) or (None, why not) for a resolved layout. Pure.
    Each drive of handover_drives, with the other devices of its IOMMU group (groups: {drive:
    read_iommu_group}, default the layout's devices.iommu_groups) when they are instance-store
    drives like it (NVMe class, the drive's own model string): vfio-pci takes a group whole, and
    a member left on the kernel driver keeps the group from it. A PCI bridge in the group (a
    root port or switch port without ACS shares its drive's group) neither refuses it nor is
    listed: it stays on its own driver (setup.sh binds only the listed addresses), and vfio-pci
    exempts a bridge from its viability rule (decision row 58). Refused when
    a group also holds the root drive's controller (root_bdfs: root_controllers) or any other
    device that is not such a drive. With at_once (the default), refused as well when a group
    holds the drives of two DNs, which run at once and could not both open it
    (shared_group_problem); the resolution passes at_once False, so that the kernel phase runs.
    A drive without a group (no IOMMU: uio_pci_generic takes devices one by one) goes alone.
    The list is in PCI address order."""
    if groups is None:
        groups = (lay.get('devices') or {}).get('iommu_groups') or {}
    root = {b.lower() for b in root_bdfs or ()}
    drives = handover_drives(lay)
    out = list(drives)
    for bdf in drives:
        if bdf.lower() in root:
            return None, 'drive %s is the root drive\'s controller' % bdf
        g = groups.get(bdf)
        if not g:
            continue
        me = _member(g, bdf) or {}
        model = me.get('model')
        for m in g.get('devices') or ():
            mb = m.get('bdf')
            if not mb or mb == bdf:
                continue
            if mb.lower() in root:
                return None, ('IOMMU group %s of drive %s also holds %s, the root drive\'s '
                              'controller: the group cannot go to SPDK' % (g.get('group'), bdf,
                                                                           mb))
            if is_bridge(m):
                continue                # stays on its own driver, not handed over
            if not is_nvme(m) or not model or (m.get('model') or '').strip() != model.strip():
                return None, ('IOMMU group %s of drive %s also holds %s (class %s, model %s), '
                              'not an instance-store drive like it (class %s..., model %s): '
                              'handing the group to SPDK would take that device from its '
                              'driver' % (g.get('group'), bdf, mb, m.get('class'),
                                          m.get('model'), NVME_CLASS, model))
            if mb not in out:
                out.append(mb)
    why = shared_group_problem(lay, groups) if at_once else None
    if why:
        return None, why
    return sorted(out, key=lambda b: b.lower()), None


def confirm_groups(saved, now):
    """The groups to hand over by (hand_over's groups), or (None, why): now {drive:
    read_iommu_group or None} as sysfs shows them at the hand-over, saved the layout's
    devices.iommu_groups from its resolution. A group that sysfs shows is taken as it shows,
    each member's model filled from the saved record when it cannot be read now (a member on
    vfio-pci already); it must have the members (and number) it had at resolution. A drive
    whose group sysfs does not show takes the saved group. Pure."""
    saved = saved or {}
    out = {}
    for bdf in sorted(set(saved) | set(now or {})):
        cur = (now or {}).get(bdf)
        old = saved.get(bdf)
        if not cur:
            if old:
                out[bdf] = old
            continue
        if old:
            was = (old.get('group'), sorted(m.get('bdf') for m in old.get('devices') or ()))
            is_ = (cur.get('group'), sorted(m.get('bdf') for m in cur.get('devices') or ()))
            if was != is_:
                return None, ('the IOMMU group of drive %s is not the one recorded at '
                              'resolution (then group %s: %s; now group %s: %s)'
                              % (bdf, was[0], ' '.join(was[1]), is_[0], ' '.join(is_[1])))
        g = {'group': cur.get('group'), 'devices': []}
        for m in cur.get('devices') or ():
            m = dict(m)
            if not m.get('model'):
                m['model'] = (_member(old, m.get('bdf')) or {}).get('model')
            g['devices'].append(m)
        out[bdf] = g
    return out, None
