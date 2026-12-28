#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The performance kit's lane suite "perf" (perf/README.md, "The performance kit").

One case per configuration of a matrix (perf/dnvperf/matrix.py) on the machine a layout file
describes (perf/layouts/*.json). Each case brings its stack up (stack 1 the raw disk bdev, 2
stock SPDK's thin lvol on stock raid1, 3 the dnv stack through the lab's flows with one cost
switched, 4 a kernel stack built by hand as a baseline), runs the kit's workloads through the
kernel NVMe/TCP host (fio) and, for the headline SPDK cases, spdk_nvme_perf, samples the CPU,
checks sanity, tears down, and writes <case>/samples.json. At the end every case is folded into
one table: perf_table.md, perf_table.tsv and perf.json in the run folder, and the table
appended to summary.txt.

A case passes when it ran to its end with its sanity checks (perf/dnvperf/sanity.py); the
numbers never fail it. A row the machine or the build cannot give says why ("n/a: lane ...",
"n/a: needs M<k>"). On a layout whose numbers are discarded every output starts with its banner,
NUMBERS DISCARDED: lane run, not a measurement on the lane (another layout's name in place of
"lane"). Which checks the run makes is the layout's "checks" (full: fio's CPUs by physical core,
the hugepages of every NUMA node, the job count; lane: recorded only), by default full where the
numbers are reported and lane where they are discarded.

Cases (matrix lane; scripts/vm-run.sh records them in LANE_CASES[perf], the other matrices in
PERF_CASES):
  raw             stack 1; the device floors on a machine with drives
  stock           stack 2; snapshot, degraded, rebuilding
  stock_forklvol  stack 2b: stock raid1 inside dnv_tgt under the fork's lvol
  dnv_base        stack 3's baseline; snapshot, degraded, rebuilding, replace_leg
  dnv_zoa_off, dnv_legs1, dnv_legs3, dnv_nogate, dnv_slices4, dnv_md_inline,
  dnv_cluster4m (snapshot), dnv_floor            stack 3, one cost switched (floor: all off)
  kernel, kernel_slices4                         stack 4 (skipped on the lane)
  x_cores_stock, x_cores_dnv                     IOPS per CN core
  x_failover, x_resync, x_unclean                failover pause, resync, dirty load
  x_stale_read (matrix failover only)            the hazard case: no stale read through a
                                                 deposed primary after a failover (four parts)

Run it from a dnv stage on a test machine (it re-executes itself as root, and refuses to run
without the marker /etc/dnv-test-vm), normally through scripts/vm-run.sh:

  scripts/vm-run.sh --variant release perf -- --layout perf/layouts/lane.json --matrix lane
  python3 -B dnv/perf/run_perf.py --layout perf/layouts/lane.json --matrix lane   (on the VM)

--plan prints the matrix's cases, their points, an estimated time and the layout's hugepages (with
the setup's flag that reserves them: --hugepages-exact for a layout with a machine entry, the
small-machine allowance, whose minimums it prints too), and starts nothing (no marker needed).
--save-resolved FILE writes the layout as this machine resolved it (cores, the drives' PCI
addresses, LBA formats and IOMMU groups) to FILE, for a later run whose drives the kernel does not
list then (the AWS runbook's SPDK phase, after its kernel phase). --resolve-only resolves the layout
and makes the run's checks (the LBA formats, the IOMMU groups, the hugepages of each NUMA node as
the layout's checks say), writes --save-resolved FILE if given, prints what it found (the CPU
frequency governor too, which it records and does not set: that is the run's first step), and starts
nothing; it needs root and the marker as a run does (it re-executes itself under sudo). The
resolution selects the DNs' drives one of each IOMMU group before a second of any, and prints each
DN's drive with its group and NUMA node. A layout whose DNs' drives still share an IOMMU group (a
select past the number of the machine's groups: for DNs that select instance-store:0 to N-1, a
machine whose drives are in fewer groups than the N pcie DNs) still resolves (the kernel phase runs
on the kernel driver), with a WARNING line: VFIO lets one process open a group, so the hand-over and
every SPDK case refuse it. --hand-over, with a saved layout, prints on one line the PCI addresses to
hand to SPDK (the stage's setup.sh, PCI_ALLOWED): every DN's drive and the unclean drive, each with
the other members of its IOMMU group when they are instance-store drives like it (the groups read
from sysfs again when it shows them, else the saved ones), a PCI bridge in a group left on its own
driver and not listed; a group that also holds the root drive's controller or another device, a
group that holds the drives of two DNs, or groups that changed since the resolution, exit 2 with the
reason on stderr; it starts nothing and needs neither root nor the marker. The runner's own options
(--only, --repeat, --run-dir, --stop-on-fail, --list) follow python/dnv_lane.py. A layout the kit
cannot run is refused before anything starts (--plan too), among them one with the full checks and
fewer fio CPUs, so fewer queues of the kernel host, than a point of the cases run has fio jobs
(dnvperf/queues.py, jobs_problem).
"""

import argparse
import os
import sys

sys.dont_write_bytecode = True

PERF_DIR = os.path.dirname(os.path.abspath(__file__))
if PERF_DIR not in sys.path:
    sys.path.insert(0, PERF_DIR)

import dnvperf  # noqa: E402  (puts python/, lab/ and the mirror harness on sys.path)
from dnvperf import layout as playout  # noqa: E402
from dnvperf import cpufreq, matrix, queues, report, runner  # noqa: E402
from dnvperf.stacks import stock as pstock  # noqa: E402


def pre_args(argv):
    ap = argparse.ArgumentParser(add_help=False)
    ap.add_argument('--layout')
    ap.add_argument('--matrix')
    ap.add_argument('--only')
    ap.add_argument('--plan', action='store_true')
    ap.add_argument('--save-resolved')
    ap.add_argument('--resolve-only', action='store_true')
    ap.add_argument('--hand-over', action='store_true')
    ap.add_argument('-h', '--help', action='store_true')
    a, _ = ap.parse_known_args(argv)
    return a


def add_args(ap):
    g = ap.add_argument_group('perf')
    g.add_argument('--layout', required=True,
                   help='the machine-layout file (absolute, or relative to the working folder, '
                        'the stage or its dnv/ folder): perf/layouts/lane.json on the lane')
    g.add_argument('--matrix', choices=matrix.MATRICES,
                   help='the matrix (default: the layout\'s "matrix")')
    g.add_argument('--plan', action='store_true',
                   help='print the cases, their points, an estimated time and the layout\'s '
                        'hugepages; start nothing')
    g.add_argument('--save-resolved', metavar='FILE',
                   help='write the layout as this machine resolved it (cores, drives, LBA '
                        'formats, IOMMU groups) to FILE, for a run whose drives the kernel no '
                        'longer lists')
    g.add_argument('--resolve-only', action='store_true',
                   help='resolve the layout and make the run\'s checks (LBA formats, IOMMU '
                        'groups, hugepages per NUMA node), save it with --save-resolved, print '
                        'what was found; start nothing (root and the marker, as a run)')
    g.add_argument('--hand-over', action='store_true',
                   help='print the PCI addresses to hand to SPDK for a saved layout, by whole '
                        'IOMMU groups, on one line; exit 2 with the reason when a group cannot '
                        'go; start nothing (no root, no marker)')


def load_layout(path):
    import common  # noqa: E402  (mirror/test/harness)
    found = playout.find(path, roots=[common.BASE_DIR, dnvperf.ROOT_DIR])
    if found is None:
        raise SystemExit('run_perf: layout %s not found (absolute, or relative to the working '
                         'folder, the stage or its dnv/)' % path)
    lay = playout.load(found)
    playout.check(lay, matrix.MATRICES)
    return lay, found


def hand_over(lay, sysfs='/sys', root_bdfs=None):
    """(0, the PCI addresses to hand to SPDK on one line) or (2, why not) for a saved layout
    (--hand-over): its drives (layout.handover_drives), their IOMMU groups read from sysfs again
    and confirmed against the ones saved at its resolution (layout.confirm_groups; the saved
    ones where sysfs shows none), the root drive's controllers (root_bdfs, default
    layout.root_controllers: read now) kept out, a group that holds the drives of two DNs
    refused (layout.hand_over, layout.shared_group_problem). Reads only."""
    if not playout.is_resolved(lay):
        return 2, ('layout %s is not resolved: hand over the drives of the layout a run saved '
                   'on this machine (--save-resolved)' % lay.get('name'))
    drives = playout.handover_drives(lay)
    if not drives:
        return 2, 'layout %s hands no drive to SPDK (no pcie disk, no unclean drive)' % (
            lay.get('name'))
    now = {b: playout.read_iommu_group(b, sysfs) for b in drives}
    groups, why = playout.confirm_groups((lay.get('devices') or {}).get('iommu_groups'), now)
    if why:
        return 2, why
    if root_bdfs is None:
        root_bdfs = playout.root_controllers(sysfs)
    if root_bdfs is None:
        return 2, ('the root file system\'s block device could not be resolved: the root '
                   'drive\'s controller cannot be kept out of the hand-over')
    lst, why = playout.hand_over(lay, groups, root_bdfs)
    if why:
        return 2, why
    return 0, ' '.join(lst)


def resolve_only(lay, path, mx, only, save):
    """--resolve-only: Run.resolve (resolution, the drives one of each IOMMU group before a
    second of any, LBA formats, IOMMU groups, hugepages per NUMA node), the layout saved to save,
    what was found printed; nothing started. Root and the
    marker first (common.ensure_root re-executes under sudo)."""
    import common  # noqa: E402  (mirror/test/harness)
    common.ensure_root()
    run = runner.Run(lay, path, mx, only, save_resolved=save)
    run.set_governor = False            # the governor is the run's to set; recorded here
    try:
        run.resolve()
    except playout.LayoutError as e:
        sys.stderr.write('run_perf: %s\n' % e)
        return 2
    for line in runner.resolved_lines(run.layout, run.hugepages, save) + [
            '  ' + x for x in cpufreq.lines(run.cpufreq)]:
        print(line, flush=True)
    return 0


def make_case(run, case):
    def fn(ctx):
        runner.run_case(ctx, case, run)
    fn.__doc__ = case.doc
    fn.__name__ = case.name
    return fn


def write_table(run):
    """perf_table.md, .tsv and perf.json in the run folder; the table appended to
    summary.txt."""
    import common  # noqa: E402
    docs = report.read_docs(run.run_dir)
    rows, paths = report.write(run.run_dir, docs, run.expected_all(), runner.meta(run),
                               run.banner())
    with open(paths['perf_table.md']) as f:
        table = f.read()
    with open(os.path.join(run.run_dir, 'summary.txt'), 'a') as f:
        if run.banner():
            f.write('\n%s\n' % run.banner())
        f.write('\n# the performance table (perf_table.md, perf_table.tsv, perf.json)\n')
        f.write(table)
    print(table, flush=True)
    if run.banner():
        print(run.banner(), flush=True)
    common.chown_tree(run.run_dir)
    return rows


def main(argv=None):
    argv = sys.argv[1:] if argv is None else list(argv)
    pre = pre_args(argv)
    import dnv_lane  # noqa: E402
    if pre.help or not pre.layout:
        S = dnv_lane.Suite('perf', __doc__)
        return S.main(argv, extra_args=add_args)       # prints the usage (argparse exits)
    try:
        lay, path = load_layout(pre.layout)
    except playout.LayoutError as e:
        sys.stderr.write('run_perf: %s\n' % e)
        return 2
    if pre.hand_over:
        rc, text = hand_over(lay)
        (sys.stdout if rc == 0 else sys.stderr).write(('' if rc == 0 else 'run_perf: ')
                                                      + text + '\n')
        return rc
    mx = pre.matrix or lay.get('matrix') or 'lane'
    if mx not in matrix.MATRICES:
        sys.stderr.write('run_perf: matrix %r (%s)\n' % (mx, ', '.join(matrix.MATRICES)))
        return 2
    only = [x.strip() for x in pre.only.split(',') if x.strip()] if pre.only else None
    why = queues.jobs_problem(lay, mx, only)
    if why:
        sys.stderr.write('run_perf: layout %s: %s\n' % (lay['name'], why))
        return 2
    banner = dnvperf.discard_banner(lay)
    if pre.plan:
        sizes = playout.section(lay, 'sizes')
        counts = (lay.get('cn_core_sweep') or {}).get('counts') or (1, 2, 4, 8)
        from dnvperf import extended
        for line in matrix.plan_text(mx, lay['name'], playout.section(lay, 'timing'),
                                     sizes['volume_gib'] * 1024 * matrix.MiB, counts,
                                     playout.section(lay, 'kernel_stack')['mode'], only, banner,
                                     extended.na,
                                     playout.section(lay, 'devices')['precondition'],
                                     playout.raw_blk4k(lay)):
            print(line)
        mb = playout.huge_mb(lay)
        mach = lay.get('machine')
        # a small machine (the layout's machine entry) takes exactly these: --hugepages only
        # raises the setup roles' 4096
        print('hugepages: %d MB for every process of the layout at once, %d x 2 MiB '
              '(scripts/vm-setup.sh %s %d)' % (mb, (mb + 1) // 2, '--hugepages-exact' if mach
                                               else '--hugepages', (mb + 1) // 2))
        if mach:
            print('machine: %d vCPUs, MemTotal >= %d MiB (the layout\'s machine entry: the perf '
                  'preflight\'s minimums, with these hugepages, in place of 8 vCPUs, 15 GiB and '
                  '4096)' % (mach['cpus'], mach['mem_mib']))
        return 0
    if banner:
        print(banner, flush=True)
    if pre.resolve_only:
        return resolve_only(lay, path, mx, only, pre.save_resolved)
    run = runner.Run(lay, path, mx, only, save_resolved=pre.save_resolved)
    S = dnv_lane.Suite('perf', __doc__)
    for c in matrix.cases(mx):
        S.case(c.name)(make_case(run, c))
    import spdk_proc  # noqa: E402
    spdk_proc.set_extra_binaries([pstock.stock_binary()])
    rc = S.main(argv, extra_args=add_args)
    if run.run_dir:
        try:
            write_table(run)
        except Exception as e:  # noqa: BLE001 - the cases' verdicts stand; the table failed
            print('run_perf: the table could not be written: %s: %s' % (type(e).__name__, e),
                  flush=True)
            return 1
    return rc


if __name__ == '__main__':
    sys.exit(main())
