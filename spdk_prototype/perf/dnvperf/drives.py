# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""What reached the drives during a point: the counters of every DN's disk and their deltas,
and the check that the drives saw the host's IO. Pure; the stacks read the counters on the
machine (stacks/common.py, stacks/kstack.py).

  SPDK stacks (raw, stock, dnv)  bdev_get_iostat of each DN process's disk bdev (the AIO bdev
                                 or the PCIe controller's namespace 1): num_read_ops,
                                 bytes_read, num_write_ops, bytes_written
  main's kernel stack            /proc/diskstats of the drives' kernel devices (the smoke: the
                                 loop devices): reads completed, sectors read, writes completed,
                                 sectors written (512-byte sectors)

A point whose drives read less than half the bytes the host read, or wrote less than half of
one copy of what the host wrote, measured something else: a thin layer that answered reads of
clusters nobody wrote with zeros, a wrong device exported, a cache above the legs. The counters
span the whole run of the tool (its ramp included), the host's bytes only its measured part,
so a sound point has drive bytes at or above the host's (above with more legs).
"""

FIELDS = ('read_ops', 'read_bytes', 'write_ops', 'write_bytes')
SHARE = 0.5


def zero():
    return dict.fromkeys(FIELDS, 0)


def iostat_counts(res, names):
    """The sum of bdev_get_iostat's counters over the bdevs named (an answer {bdevs: [...]})."""
    out = zero()
    want = set(names)
    for b in (res or {}).get('bdevs') or []:
        if b.get('name') not in want:
            continue
        out['read_ops'] += int(b.get('num_read_ops') or 0)
        out['read_bytes'] += int(b.get('bytes_read') or 0)
        out['write_ops'] += int(b.get('num_write_ops') or 0)
        out['write_bytes'] += int(b.get('bytes_written') or 0)
    return out


def diskstats_counts(text, devs):
    """The sum of /proc/diskstats' counters over the block devices named (sda, nvme1n1,
    loop3)."""
    out = zero()
    want = set(devs)
    for line in (text or '').splitlines():
        f = line.split()
        if len(f) < 10 or f[2] not in want:
            continue
        try:
            out['read_ops'] += int(f[3])
            out['read_bytes'] += int(f[5]) * 512
            out['write_ops'] += int(f[7])
            out['write_bytes'] += int(f[9]) * 512
        except ValueError:
            continue
    return out


def add(a, b):
    return {k: int(a.get(k) or 0) + int(b.get(k) or 0) for k in FIELDS}


def delta(before, after):
    """after - before (None if either is None)."""
    if before is None or after is None:
        return None
    return {k: max(0, int(after.get(k) or 0) - int(before.get(k) or 0)) for k in FIELDS}


def problems(drives, rw, host_bytes):
    """Why a point's drives did not see its IO ([] = they did). drives: the point's delta;
    rw: fio's pattern (read, randread, write, randwrite, first-write); host_bytes: what the host
    moved in its measured part."""
    if drives is None or not host_bytes:
        return []
    if rw in ('read', 'randread'):
        if drives['read_bytes'] < SHARE * host_bytes:
            return ['the drives read %d bytes while the host read %d: the reads did not reach '
                    'the drives (a cluster nobody wrote? another device?)'
                    % (drives['read_bytes'], host_bytes)]
        return []
    if drives['write_bytes'] < SHARE * host_bytes:
        return ['the drives wrote %d bytes while the host wrote %d: the writes did not reach '
                'the drives' % (drives['write_bytes'], host_bytes)]
    return []
