# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""dnvperf: the performance kit (perf/README.md, "The performance kit").

The kit brings up each of its four stacks (raw, stock, dnv, kernel) on one machine described by a
machine-layout file, runs the workloads through the kernel NVMe/TCP host (fio) and, for the SPDK
stacks, through spdk_nvme_perf, samples the CPU, checks sanity, tears down, and folds every case
into one table. perf/run_perf.py is its lane suite (python/dnv_lane.py), one case per
configuration of a matrix.

Importing the package puts <root>/python, <root>/lab and <root>/mirror/test/harness on sys.path
(<root> is the folder two levels up from this file: spdk_prototype/ in the repository, <stage>/dnv
in a stage), and imports nothing beyond the standard library: the pure modules (layout, matrix,
workloads, the hosts' parsers, cpu's arithmetic, drives, report, sanity, the kernel stack's
generator, extended's capability table, mirrorwatch's views) stay importable on a build host,
where their unit tests run (perf/tests/unit). Everything that starts SPDK, a host tool or a
kernel object runs only on a marked test machine, behind the harness's guard
(common.ensure_root, common.require_test_vm).

Modules:
    layout     load and check a machine layout (the 4096-byte LBA rule, the disk option blk4k,
               the checks a run makes); resolve "auto" cores and "select" disks from a
               machine's CPU and drive lists
    matrix     the cases and the matrices (lane, smoke, aws-full, aws-reduced, failover); the
               plan and its time estimate
    workloads  the workload list as points; fio and spdk_nvme_perf arguments
    hosts      fio (job arguments, JSON and log parsers, runs) and nvmeperf (spdk_nvme_perf)
    cpu        /proc/stat and framework_get_reactors, and their deltas
    cpufreq    each CPU's frequency governor recorded at the run's start, and set to
               "performance" when the layout asks (cpufreq.governor), before and after
    queues     fio's CPUs for a connection of the kernel host: one per hardware queue of its
               head (the layout's first)
    drives     what reached the drives during a point (the DN disks' bdev_get_iostat, the
               kernel stack's /proc/diskstats) and the check that they saw the host's IO
    stacks     the four stacks: raw, stock, dnv (through the lab's flows), kernel (a command
               generator, lane-skipped)
    extended   the one adapter to the lab's flows (failover, leg operations, snapshots,
               slices, the hazard step; "n/a: needs M<k>" when one is missing) and the kit's
               compositions of them: each extended metric runs the lab cases' own
               operation (a handover, a takeover and its resync, a leg failed and re-added,
               a replace, a snapshot behind the barrier)
    mirrorwatch
               a thread polling mirrors' status: when a resync or a copy ended, while the
               lab's flow holds the main thread
    sanity     what PASS means
    report     the table (perf_table.md, .tsv) and perf.json
    runner     one case: bring-up, points, extended metrics, verify, teardown, samples.json
"""

import os
import sys

sys.dont_write_bytecode = True

PACKAGE_DIR = os.path.dirname(os.path.abspath(__file__))
PERF_DIR = os.path.dirname(PACKAGE_DIR)
ROOT_DIR = os.path.dirname(PERF_DIR)
PYTHON_DIR = os.path.join(ROOT_DIR, 'python')
LAB_DIR = os.path.join(ROOT_DIR, 'lab')
HARNESS_DIR = os.path.join(ROOT_DIR, 'mirror', 'test', 'harness')

for _d in (HARNESS_DIR, PYTHON_DIR, LAB_DIR):
    if _d not in sys.path:
        sys.path.insert(0, _d)

# The kit's own names: subsystems nqn.2026-12.io.dnvperf:<case>:<n> with model
# "dnvperf" (the lab's sweeps remove only model "dnv" subsystems), the userspace host's NQN that
# every subsystem of the kit admits, kernel objects dnvperf-<run>-* (stacks/kernel.py).
KIT_NQN_PREFIX = 'nqn.2026-12.io.dnvperf'
PERF_HOST_NQN = KIT_NQN_PREFIX + ':host.nvmeperf'
KIT_MODEL = 'dnvperf'
KIT_SERIAL_PREFIX = 'DNVPERF'

# Every output of a layout whose numbers are discarded starts with its banner: the lane's is
# DISCARD_BANNER; another layout's names it (discard_banner).
DISCARD_BANNER_FMT = 'NUMBERS DISCARDED: %s run, not a measurement'
DISCARD_BANNER = DISCARD_BANNER_FMT % 'lane'


def discard_banner(lay):
    """The banner of a layout whose numbers are discarded ("NUMBERS DISCARDED: <its name> run,
    not a measurement": DISCARD_BANNER on the lane), None when they are reported."""
    if not isinstance(lay, dict) or lay.get('numbers') != 'discard':
        return None
    return DISCARD_BANNER_FMT % (lay.get('name') or 'unnamed')

# The stage's programs of the kit (scripts/stage-files.txt): <root>/perf/bin/ in a dnv stage.
BIN_DIR = os.path.join(PERF_DIR, 'bin')
NVME_PERF_BIN = os.path.join(BIN_DIR, 'spdk_nvme_perf')
STOCK_TGT_BIN = os.path.join(BIN_DIR, 'spdk_tgt_stock')

# Where the kernel stack's registry lives on the machine (scripts/vm/clean.sh looks there)
KSTACK_ROOT = '/var/tmp/dnvtest/perf'
