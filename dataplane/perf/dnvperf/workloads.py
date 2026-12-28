# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The kit's workloads as points, and their tools' arguments. Pure.

A point is one measured run: a metric, a host ("fio": the kernel NVMe/TCP host's head device;
"spdk": spdk_nvme_perf as a userspace NVMe/TCP host), a queue depth, a pattern, an IO size, and
either a time (ramp, then runtime) or a size (every IO counts: the first writes).

Queue depth means IOs in flight in total: QD 1 = 1 job x 1, QD 32 = 1 job x 32, QD 128 = 4 jobs x
32 (one TCP queue is capped by the target's 128-entry queue), QD 256 = 8 jobs x 32 (the per-core
sweep's second host shape). fio's jobs run on the first CPUs of those given, one per job
(job_cpus: all of them when the point has more jobs than CPUs), as --cpus_allowed with
--cpus_allowed_policy=split, which is a set: job j runs on its j-th lowest CPU id, in turn. The
runner gives the CPUs it picked for the head's connection, one per hardware queue of the kernel
host, the layout's own first (queues.py), so that the jobs spread over the connection's NVMe/TCP
queues and a one-job point runs on the layout's first fio CPU when it has a queue of its own.
spdk_nvme_perf: -q per core, QD 1 and 32 on one core, QD 128 on up to 4 cores (-q 128 / cores).

The volume V of a case is split so that every first write meets a cluster nobody wrote:

  [0, V/2)       fill-128k: the first sequential write (MiB/s)
  [V/2, 3V/4)    first-write-4k at QD 1, then overwrite-4k at QD 1: one 4 KiB write at the start
                 of each cluster (fio rw=write:<cluster - 4 KiB>, number_ios = the clusters)
  [3V/4, V)      the same at QD 32
  [V/2, V)       "rest": an unmeasured sequential write after the fill, so that the whole volume
                 holds data before anything reads it (a thin volume reads a cluster nobody wrote
                 as zeros, without IO)
  [0, V)         seq-write-128k (an overwrite by then), seq-read-128k, rand-read-4k and
                 rand-write-4k at QD 1, 32, 128 (time-based), after the first writes and the fill

A sized point repeated in one bring-up (a headline case's timing.reps) takes its own part of its
region each time (rep_span): the first write and the fill never meet a cluster an earlier
repetition wrote; the overwrite's repetition i writes what the first write's repetition i did.

Order in a case: first-write, overwrite, fill, sequential, random; the extended
metrics after; the verify last (fio_verify_args).
"""

import collections

KiB = 1024
MiB = 1024 * KiB
GiB = 1024 * MiB
BLOCK = 4096

# fio's shape of each queue depth: (jobs, iodepth per job)
FIO_QD = {1: (1, 1), 32: (1, 32), 128: (4, 32), 256: (8, 32)}
PERCENTILES = (50.0, 99.0, 99.9)
FIO_PERCENTILE_LIST = '50:99:99.9'

Point = collections.namedtuple('Point', 'metric host qd rw bs region timed')
"""metric (a table row's name), host (fio, spdk), qd, rw (fio's pattern), bs (bytes), region
(fill, fw1, fw32, volume), timed (ramp + runtime; False: sized, every IO counts)."""


def P(metric, host, qd, rw, bs, region, timed):
    return Point(metric, host, qd, rw, bs, region, timed)


FIRST_WRITE = [P('first-write-4k', 'fio', 1, 'first-write', 4 * KiB, 'fw1', False),
               P('first-write-4k', 'fio', 32, 'first-write', 4 * KiB, 'fw32', False)]
OVERWRITE = [P('overwrite-4k', 'fio', 1, 'first-write', 4 * KiB, 'fw1', False),
             P('overwrite-4k', 'fio', 32, 'first-write', 4 * KiB, 'fw32', False)]
FILL = [P('fill-128k', 'fio', 32, 'write', 128 * KiB, 'fill', False)]
SEQ = [P('seq-write-128k', 'fio', 32, 'write', 128 * KiB, 'volume', True),
       P('seq-read-128k', 'fio', 32, 'read', 128 * KiB, 'volume', True)]
RANDOM = [P('rand-read-4k', 'fio', qd, 'randread', 4 * KiB, 'volume', True) for qd in (1, 32, 128)]
RANDOM += [P('rand-write-4k', 'fio', qd, 'randwrite', 4 * KiB, 'volume', True)
           for qd in (1, 32, 128)]
SPDK_RANDOM = [p._replace(host='spdk') for p in RANDOM]
SMOKE = FILL + [P('rand-write-4k', 'fio', 32, 'randwrite', 4 * KiB, 'volume', True)]

# The extended points that reuse a workload during an event (the snapshot, a degraded or
# rebuilding mirror, the per-core sweep): the same patterns, other metric names.
AFTER_SNAPSHOT = [P('after-snapshot-4k', 'fio', 32, 'randwrite', 4 * KiB, 'volume', True),
                  P('after-snapshot-seq-128k', 'fio', 32, 'write', 128 * KiB, 'volume', True)]
DEGRADED = [P('degraded-rand-read-4k', 'fio', 32, 'randread', 4 * KiB, 'volume', True),
            P('degraded-rand-write-4k', 'fio', 32, 'randwrite', 4 * KiB, 'volume', True),
            P('degraded-seq-read-128k', 'fio', 32, 'read', 128 * KiB, 'volume', True),
            P('degraded-seq-write-128k', 'fio', 32, 'write', 128 * KiB, 'volume', True)]
REBUILDING = [P('rebuild-rand-write-4k', 'fio', 32, 'randwrite', 4 * KiB, 'volume', True),
              P('rebuild-rand-read-4k', 'fio', 32, 'randread', 4 * KiB, 'volume', True)]
# the per-core sweep with 4 and 8 host jobs of 32: a CN that scales past what 4 jobs of the
# kernel host drive shows it at 8 (a point whose fio CPUs are busy is noted host-bound)
CORES = [P('cores-rand-read-4k', 'fio', qd, 'randread', 4 * KiB, 'volume', True)
         for qd in (128, 256)]
CORES += [P('cores-rand-write-4k', 'fio', qd, 'randwrite', 4 * KiB, 'volume', True)
          for qd in (128, 256)]
READS = ('read', 'randread')


def regions(volume_size, cluster):
    """{region: (offset, length)} of a volume (module docstring); each a whole number of
    clusters. ValueError if the volume is too small (under 4 clusters per quarter)."""
    q = volume_size // 4
    q -= q % cluster
    if q < cluster:
        raise ValueError('volume of %d bytes: a quarter holds no whole cluster of %d'
                         % (volume_size, cluster))
    return {'fill': (0, 2 * q), 'fw1': (2 * q, q), 'fw32': (3 * q, q),
            'rest': (2 * q, volume_size - 2 * q), 'volume': (0, volume_size)}


def rep_span(span, rep, reps, cluster):
    """Repetition rep (1..reps) of a sized point over span (offset, length): its own part, a
    whole number of clusters; the last part takes the remainder, so that the parts cover span.
    ValueError when a part would hold no whole cluster."""
    off, length = span
    if reps <= 1:
        return span
    part = (length // reps) - (length // reps) % cluster
    if part < cluster:
        raise ValueError('a region of %d bytes holds no whole cluster of %d per repetition (%d)'
                         % (length, cluster, reps))
    if rep < reps:
        return (off + (rep - 1) * part, part)
    return (off + (reps - 1) * part, length - (reps - 1) * part)


def first_write_ios(length, cluster):
    """IOs of a first-write point over length bytes: one per cluster."""
    return length // cluster


# -- fio ------------------------------------------------------------------------------------------

def cpus_text(cpus):
    return ','.join(str(c) for c in cpus)


def job_cpus(qd, cpus):
    """The CPUs a fio point of queue depth qd runs on: the first of cpus, one per job of its
    shape (FIO_QD), or all of them when it has more jobs than cpus holds (its jobs then take
    them in turn); all of them for a queue depth FIO_QD does not name."""
    cpus = list(cpus)
    jobs = FIO_QD[qd][0] if qd in FIO_QD else len(cpus)
    return cpus[:jobs] if jobs <= len(cpus) else cpus


def fio_args(point, dev, out_json, volume_size, cluster, timing, cpus, ioengine='io_uring',
             fio='fio', lat_log=None, iops_log=None, runtime_s=None, span=None):
    """argv of one fio run of a point on dev (the head device), JSON to out_json. timing: the
    layout's (ramp_s, runtime_s); runtime_s overrides it (a run across an event). cpus: fio's,
    in the order its jobs take them (the point runs on job_cpus of them). lat_log / iops_log: a
    log prefix (fio writes <prefix>_lat.<job>.log / <prefix>_iops.<job>.log). span: (offset,
    length) instead of the point's region."""
    jobs, depth = FIO_QD[point.qd]
    off, length = span if span is not None else regions(volume_size, cluster)[point.region]
    args = [fio, '--name=%s-qd%d' % (point.metric, point.qd), '--filename=%s' % dev,
            '--ioengine=%s' % ioengine, '--direct=1', '--bs=%d' % point.bs,
            '--iodepth=%d' % depth, '--numjobs=%d' % jobs, '--group_reporting',
            '--offset=%d' % off, '--size=%d' % length, '--norandommap', '--randrepeat=0',
            '--percentile_list=%s' % FIO_PERCENTILE_LIST,
            '--cpus_allowed=%s' % cpus_text(job_cpus(point.qd, cpus)),
            '--cpus_allowed_policy=split', '--output-format=json', '--output=%s' % out_json]
    if point.rw == 'first-write':
        n = first_write_ios(length, cluster)
        args += ['--rw=write:%d' % (cluster - point.bs), '--number_ios=%d' % n,
                 '--io_size=%d' % (n * point.bs)]
    else:
        args.append('--rw=%s' % point.rw)
    if point.timed or runtime_s is not None:
        ramp = 0 if runtime_s is not None else int(timing['ramp_s'])
        run = runtime_s if runtime_s is not None else timing['runtime_s']
        args += ['--time_based', '--runtime=%ds' % int(run)]
        if ramp:
            args.append('--ramp_time=%ds' % ramp)
    if lat_log:
        args += ['--write_lat_log=%s' % lat_log, '--log_avg_msec=0']
    if iops_log:
        args += ['--write_iops_log=%s' % iops_log, '--log_avg_msec=1000']
    return args


def fio_verify_args(dev, out_json, length, cpus, ioengine='io_uring', fio='fio',
                    verify_only=False):
    """argv of the verify pass: a crc32c-verified sequential write of length bytes
    at the volume's start, read back in the same job; verify_only: read and check again."""
    args = [fio, '--name=verify', '--filename=%s' % dev, '--ioengine=%s' % ioengine,
            '--direct=1', '--rw=write', '--bs=128k', '--iodepth=16', '--offset=0',
            '--size=%d' % length, '--verify=crc32c', '--verify_fatal=1', '--do_verify=1',
            '--cpus_allowed=%s' % cpus_text(cpus), '--output-format=json',
            '--output=%s' % out_json]
    if verify_only:
        args.append('--verify_only')
    return args


# -- spdk_nvme_perf -------------------------------------------------------------------------------

NVME_PERF_RW = {'randread': 'randread', 'randwrite': 'randwrite', 'read': 'read',
                'write': 'write'}


def tcp_trid(addr, port, nqn, host_nqn, nsid=1):
    return ('trtype:TCP adrfam:IPv4 traddr:%s trsvcid:%d subnqn:%s ns:%d hostnqn:%s'
            % (addr, int(port), nqn, int(nsid), host_nqn))


def pcie_trid(bdf):
    return 'trtype:PCIe traddr:%s' % bdf


def nvmeperf_cores(qd, cores):
    """(cores used, -q per core) of a queue depth: QD 1 and 32 on the first core, QD 128 on up
    to 4 (the depth split between them)."""
    if qd < 128 or len(cores) < 2:
        return cores[:1], qd
    n = 4 if len(cores) >= 4 else 2
    return cores[:n], qd // n


def nvmeperf_fill_args(binary, trid, cores, mem_mb, backstop_s):
    """argv of spdk_nvme_perf writing a whole namespace once, sequentially from block 0 (the
    drive's preconditioning: -d 100% stops it after one IO per 128 KiB of the namespace;
    backstop_s is its time limit, never reached on a sound drive)."""
    used, q = nvmeperf_cores(32, list(cores))
    return [binary, '-r', trid, '-q', str(q), '-o', str(128 * KiB), '-w', 'write', '-d', '100%',
            '-t', str(int(backstop_s)), '-c', hex(sum(1 << c for c in used)), '-s',
            str(int(mem_mb))]


def nvmeperf_args(binary, trid, point, timing, cores, mem_mb, runtime_s=None):
    """argv of one spdk_nvme_perf run: -r trid, -q, -o, -w, -t, -a (warm-up), -c
    (core mask), -P 1, -L (latency percentiles), -s (hugepage MB)."""
    used, q = nvmeperf_cores(point.qd, list(cores))
    mask = hex(sum(1 << c for c in used))
    run = runtime_s if runtime_s is not None else timing['runtime_s']
    args = [binary, '-r', trid, '-q', str(q), '-o', str(point.bs), '-w', NVME_PERF_RW[point.rw],
            '-t', str(int(run)), '-c', mask, '-P', '1', '-L', '-s', str(int(mem_mb))]
    if runtime_s is None and int(timing['ramp_s']):
        args += ['-a', str(int(timing['ramp_s']))]
    return args
