<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# perf: measurements on a test VM

Measurement scripts for dnv's SPDK data plane: `unclean_load.py` (below) and the performance kit,
`run_perf.py` and its package `dnvperf/` ("The performance kit", below). They report numbers, not
PASS/FAIL cases: a run passes when it ran to the end with its sanity checks, whatever the numbers
are. Like the mirror harness, they start
SPDK and so run only on a test VM that carries the marker `/etc/dnv-test-vm` (top-level
[README.md](../README.md), section 2), from a **dnv stage** (they need `dnv_tgt`). Python 3,
standard library only; they reuse the mirror harness's
[`common.py`](../mirror/test/harness/common.py) (paths, the marker check, logging) and
[`spdk_proc.py`](../mirror/test/harness/spdk_proc.py) (processes, sanitizer scan) and the RPC client
[`python/dnv_rpc.py`](../python/dnv_rpc.py), found the way the harness finds them (the harness
[README.md](../mirror/test/harness/README.md), "Paths"); the kit also reuses the lab
([lab/README.md](../lab/README.md)).

## unclean_load.py: unclean-load time against the metadata size

The store's metadata region has a fixed size: it does not grow, and growable metadata is not
taken ([docs/DECISIONS.md](../docs/DECISIONS.md), row 15). This script measures the unclean-load
time against that size, over the metadata ratios 10, 25 and 100 (row 19). Every lvol store load
recovers with upstream's batched scan (reviews 29524 and 29525: fork changes 61 and 62 of
[blobstore/README.md](../blobstore/README.md); decision row 137), so every load this script times
takes it.

Why the size matters: a load of a store whose super block says "not clean" reads the whole
metadata region, used pages or not (`bs_recover` in
[blobstore/spdk/lib/blob/blobstore.c](../blobstore/spdk/lib/blob/blobstore.c)); a clean load
reads the masks instead. The region holds ratio x clusters / 100 pages. The batched scan reads
the region in chunks of up to 256 pages, up to 16 reads at a time (`recovery_qd`, 16 for every
lvol store load; fewer when the region has fewer chunks), then the metadata chains of the blobs it
found (adjacent pages in one read, as many reads at a time as the scan) and their extent pages,
and rebuilds the masks serially. The serial scan, the blobstore's own at a `recovery_qd` of 0 or 1
and the batched scan's fall-back, reads the region one page at a time, each read sent when the
one before has completed.

For each base and ratio, in a fresh `dnv_tgt` (one core, auto examine off):

1. **Base.** `aio` (default): an aio bdev on a sparse file of `--slice-gib` (256 GiB, 262,144
   clusters of 1 MiB) under `--work-dir` (`/var/tmp/dnvtest/unclean`), without fallocate, so every
   page the scan reads is a real read. `malloc` (optional, `--bases aio,malloc`): the CPU floor,
   a 2 GiB malloc bdev with the ratio scaled so that the region has the same page count. `nvme`
   (optional, `--bases nvme --nvme-traddr <bdf>`, for a machine with drives such as the AWS box):
   the drive at that PCI address over userspace NVMe (the process runs with `-A <bdf>` instead of
   `--no-pci`; the drive is bound to `vfio-pci` or `uio_pci_generic` beforehand), its namespace 1
   of 4096-byte blocks, and the first `--slice-gib` of it as one split (`bdev_split_create`): the
   aio store's size on a real drive, whose first `--slice-gib` is overwritten. With
   `--nvme-blk4k` (a drive of 512-byte blocks, such as the AWS box's, which the layout marks
   `devices.unclean_blk4k`): its namespace of 512-byte blocks, `dnv_blk4k` over it
   (`ucnvme4k`), and the split over the adapter (`ucnvme4kp0`), so that the store sees 4096-byte
   blocks as the dnv stack's DN stores do; made again after each restart. A namespace of
   4096-byte blocks with the option stops the configuration (the tool does not choose between a
   drive's 4096-byte format and the adapter), and one of 512 without it too, naming the option.
2. **Store.** 1 MiB clusters, clear method none, the ratio: 26,214 / 65,536 / 262,144 metadata
   pages at 10 / 25 / 100 (103 / 256 / 1024 MiB).
3. **Fill.** 64 thin lvols, each with one 4 KiB `dnvtest_io` write at the start of 4 windows of
   512 clusters (one extent page per window): about 320 metadata pages in use.
4. **Samples**, 3 of each kind: **clean** (clean unload, then the timed load) and **dirty** (the
   store renamed and back, because a store marks its super block dirty only at its first metadata
   write after a load; then `kill -9`, restart (nvme: the controller, the adapter under
   `--nvme-blk4k`, and the split attached again), and the timed load; for malloc an unload with
   `abandon` instead of the kill). The timed load is `bdev_lvol_load_lvstore` on an open RPC
   connection; it answers once the store and every lvol are open.
5. **Checks** (no bar on the numbers): a dirty load logged `Performing recovery on blobstore` once
   and a clean one not; every lvol was found and opened; the metadata page counts and free
   clusters are those of the filled store; every written block reads back; a clean stop with no
   sanitizer report. The image is removed at the end.

## Running it

From the top-level folder on the build host (it deploys the stage and collects the results,
like every suite of [scripts/vm-run.sh](../scripts/vm-run.sh)):

```
make VARIANT=release stage
scripts/vm-run.sh --variant release measure-unclean               # the full sweep
scripts/vm-run.sh --variant release measure-unclean -- --quick    # a smoke: 16 GiB, ratios 10 and 100, 1 rep
scripts/vm-run.sh --variant release measure-unclean -- --bases aio,malloc
scripts/vm-run.sh --variant release measure-unclean -- --bases nvme,malloc --nvme-traddr <bdf>   # real drives
scripts/vm-run.sh --variant release measure-unclean -- --bases nvme,malloc --nvme-traddr <bdf> --nvme-blk4k
                                              # a drive of 512-byte blocks, under dnv_blk4k
```

On a test VM, from a deployed dnv stage, while no suite uses the VM (the harness README,
"Directly on the VM"): `python3 -B dnv/perf/unclean_load.py [--quick]` (it re-executes itself
with `sudo`). `--help` lists the knobs (`--ratios`, `--slice-gib`, `--lvols`, `--windows`, `--reps`,
`--work-dir`, `--keep`, `--binary`); `--plan` prints the configurations and starts nothing, on any
machine.

Resources: one core, 1024 MB of hugepages (malloc: 3072), up to about 1.1 GiB allocated in the
sparse image at ratio 100. Run time of the full sweep on the aio base (three scans of each size,
nine restarts): under a minute on the WSL2 lane, where the serial scan cost about 19 us a page;
at most about 5 minutes on a drive where a page costs 100 us (the serial scan's cost on the AWS
drives; the batched scan overlaps the reads). The malloc base adds about 20 seconds; `--quick`
takes seconds.

## Output

One line per sample, as it is taken, then a table, one least-squares line per base and kind, and
the result:

```
UNCLEAN ratio=100 md_pages=262144 kind=dirty rep=1 seconds=<s> base=aio reads=<n> read_mib=<m> read_wait_s=<w> writes=<n> recovery=1 lvols_opened=64 restart_s=<r>
UNCLEAN-TABLE <base> <ratio> <md_pages> <kind> <n> <median_s> <min_s> <max_s> <us/page> <reads> <io_share>
UNCLEAN-FIT base=aio kind=clean region_dependence_us_per_page=<slope> intercept_s=<s> points=3
UNCLEAN-FIT base=aio kind=dirty us_per_page=<slope> intercept_s=<s> points=3
UNCLEAN-STATUS ok configs=3/3 samples=18 seconds=<s>
DNV-RESULT measure.unclean PASS
```

With the base nvme each of its configurations also prints, at its first attach, what the store
sits on (`UNCLEAN-NVME traddr=<bdf> ns_block_size=512 adapter=dnv_blk4k base=ucnvme4kp0
store_block_size=4096` under `--nvme-blk4k`, `adapter=none base=ucnvmen1p0` without), and each of
its sample lines ends with `adapter=dnv_blk4k` under the option; `summary.txt`'s header and
`unclean.json`'s `meta.nvme_base` say the same. The table still names the base `nvme`, so that its
rows compare page for page with the aio base's.

`reads`, `read_wait_s`: the base bdev's `bdev_get_iostat` deltas over the load. `read_wait_s` is
the sum of the reads' latencies, submission to completion, so reads in flight together each
count: `io_share` (`read_wait_s / seconds`) is above 1 when they overlap, as in a clean load,
which opens the blobs in parallel. What a dirty load's figures mean depends on the scan ("Why the
size matters", above):

- **The batched scan** (fork changes 61 and 62; every lvol store load): `reads` is about
  md_len / 256 for the scan (one per chunk), plus the reads of the chains and extent pages it
  found, plus the rest of the load's (the opens', about what a clean load reads); it does not grow
  one for one with md_len. Up to 16 of the scan's reads are in flight at once, so a dirty load's
  `io_share` can be above 1, like a clean load's, and it does not tend to 1 as the region grows.
  `us/page` (the median seconds over md_len) and the fit's `us_per_page` are seconds per page of
  the region, not the cost of one read: they do not compare with the serial scan's.
- **The serial scan** (the batched scan's fall-back; the AWS figures of
  [docs/MEASURED_VALUES.md](../docs/MEASURED_VALUES.md), section 2.4, and the lane's figure there
  were taken with it): one read per page, each sent when the one before has completed, so a dirty
  load's `reads` is md_len plus the rest of the load's (md_pages + 964 for this fill on the AWS
  drives, where a clean load reads 967), its `io_share` tends to 1 as the region grows, and its
  `us/page` is about one read's latency plus the CPU per page (about 100 us on the AWS drives
  under `dnv_blk4k`).

Neither splits device time from CPU. For that, compare with the malloc base (`--bases
aio,malloc`): its dirty seconds are the CPU floor of the scan, and the rest of the aio base's
seconds is the wait for the reads (the aio path and the disk), which the batched scan overlaps.

Files: `<results>/unclean_<timestamp>/` (on the VM the run's `harness/` folder, collected into
`vm/harness/`): `unclean.json` (every sample and the environment, no host name), `summary.txt`
(the lines above; `vm-run.sh` copies it into the run's summary), `test.log`, and one process log
per configuration. Exit status 0 when every configuration ran to the end, 1 otherwise, 2 on wrong
use.

## Reading the numbers

On the shared WSL2 lane the numbers are relative only: a virtual disk served from the host's
cache, no NVMe, one reactor busy-polling on a shared CPU. What carries over is the shape: a dirty
load's time grows linearly with the size of the metadata region (`md_len`), not with the pages in
use, as about `intercept + md_len x (the device's read latency at queue depth 1 + the CPU per
page)` with the serial scan. With the batched scan it still grows with md_len, every page of the
region still read and checked, but the device's part is the wait for about md_len / 256 reads of
up to 256 pages, up to 16 at a time, not for md_len reads one after the other, so the CPU per page
is a larger share of it. The CPU per page is the slope of the malloc base (a few tenths of a
microsecond on the lane's release stage, under 1 us on the AWS box). Everything else on the aio
base follows the lane's read latency and does not carry over to real drives: the seconds, the cost
per page (with the serial scan almost all of it is the wait for each read), the ratio of dirty to
clean, and the gap to the malloc floor. So the lane's cost per page is not a device figure: do not
compare it with a drive's (about 100 us per page with the serial scan on the AWS drives,
[docs/MEASURED_VALUES.md](../docs/MEASURED_VALUES.md), section 2.4). Real drives give the
device's part: the `nvme` base, with `--bases nvme,malloc` so that the CPU floor comes from the
same run.

The fill is nearly empty (about 320 metadata pages in use of 26,214 to 262,144), so the times are
those of a scan of an almost empty region. What pages in use add is not measured: their chains,
and the extent pages that are read one at a time when the blobs are opened, which a clean load pays
too. A clean load does not scan the region: its rows have no `us/page` (`-`), and the slope of its
fit line, `region_dependence_us_per_page`, is how its time depends on the region's size (about
zero), not a cost per page.

A debug stage (ASan, UBSan) inflates the CPU part: measure on the release stage, and compare only
runs of one variant.

## The performance kit

The kit brings up each of its four stacks (the raw disk, stock SPDK, the dnv stack, and a kernel
stack built by hand as a baseline: "Cases and matrices", below) on one machine described by a machine-layout file, runs
its workloads through the kernel NVMe/TCP host (fio) and, for the SPDK stacks, through
`spdk_nvme_perf` (a userspace NVMe/TCP host), samples the CPU, checks sanity, tears down, and
writes one table. The same kit is made to run on the lane, on a small machine (numbers discarded)
and on an AWS bare-metal box with drives ([aws/README.md](aws/README.md)); only the layout differs.

Known limits of the kit. On dnv's Go agents it has run on the lane alone: no run of the small
machine's layout, of an AWS layout, or of a DN of the `pcie` kind, which takes an NVMe drive with
SPDK's own driver ("The machine layout", below), has been made on them
([open_questions.md](../open_questions.md) C1 and C15; whether to make the AWS runs is A16). The
AWS figures the AWS layouts point to ([docs/MEASURED_VALUES.md](../docs/MEASURED_VALUES.md),
sections 1.1 and 3) were taken with agent code of the lab's own, in Python, a 10 s lease waited at
every failover, metadata ratio 100 and the serial dirty scan, not with the settings in force.

Files: [run_perf.py](run_perf.py), the lane suite `perf` (python/dnv_lane.py: one case per
configuration of a matrix); `dnvperf/`, its package ([dnvperf/__init__.py](dnvperf/__init__.py)
lists the modules: `layout`, `matrix`, `workloads`, `hosts/fio`, `hosts/nvmeperf`, `cpu`,
`queues`, `cpufreq`, `drives`, `stacks/` (`raw`, `stock`, `dnv`, `kernel` with `kstack`),
`extended` (with its `mirrorwatch`), `sanity`, `report`, `runner`); the machine layouts in
`layouts/` ([lane.json](layouts/lane.json), [lane-blk4k.json](layouts/lane-blk4k.json),
[aws-small.json](layouts/aws-small.json), [aws-small-drive.json](layouts/aws-small-drive.json),
[aws-rehearsal.json](layouts/aws-rehearsal.json), [aws-stage-a.json](layouts/aws-stage-a.json),
[tiny-2cpu.json](layouts/tiny-2cpu.json));
`tests/unit/`, the pure unit tests (on the build host: `python3 -m unittest discover -s
perf/tests/unit`, from the top-level folder); `aws/`, the AWS runbook
([aws/README.md](aws/README.md)) with its plan printer [aws/aws_plan.py](aws/aws_plan.py), the
facts collector [aws/facts.sh](aws/facts.sh) and the drive-sanity check
[aws/drive_sanity.py](aws/drive_sanity.py).

### Running it

```
make VARIANT=release stage
scripts/vm-run.sh --variant release perf -- --layout perf/layouts/lane.json --matrix lane
scripts/vm-run.sh --variant release perf -- --layout perf/layouts/lane.json --matrix lane --only dnv_base,stock
python3 perf/run_perf.py --plan --layout perf/layouts/lane.json --matrix lane     # anywhere: starts nothing
```

Through `vm-run.sh` the run needs `--matrix` (it picks the recorded cases, `PERF_CASES` in
[scripts/vm-run.sh](../scripts/vm-run.sh); `LANE_CASES[perf]` is the lane matrix's). On the VM,
from the stage's root, `python3 -B dnv/perf/run_perf.py --layout perf/layouts/lane.json --matrix
lane` (it re-executes itself as root and refuses to run without the marker); without
`--matrix` it takes the layout's `matrix`. The runner's own options follow python/dnv_lane.py:
`--only`, `--repeat K` (every case K times, interleaved: A B C, A B C; the table folds the
repetitions), `--run-dir`, `--stop-on-fail`, `--list`. `--plan` prints the cases, their points, an
estimated time (twice: with the lab's capabilities as found, and with all of them; in this tree
the two are the same, "The extended metrics"), and the hugepages the layout's processes take at
once with the setup's flag that reserves them (for a layout with a `machine` entry,
`--hugepages-exact`, and a line of the entry's minimums: working choice 80), and starts nothing.
`--save-resolved FILE` writes the layout as the machine resolved it (cores, the drives' PCI
addresses, LBA formats and IOMMU groups) to FILE, for a later run whose drives the kernel no
longer lists (the AWS runbook's SPDK phase).

Two more modes start no stack (working choice 59). `--resolve-only` resolves the layout on the
machine and makes the run's checks (the LBA formats, the IOMMU groups, each NUMA node's
hugepages as the layout's `checks` say), writes `--save-resolved FILE` if given, prints what it
found (the CPU frequency governor too, which it records and does not set; each DN's drive with
its NUMA node and IOMMU group) and starts nothing; it needs root and the marker, as a run does.
A layout whose DNs' drives still share an IOMMU group (a machine whose drives are in fewer
groups than the layout has `pcie` DNs: working choice 60) still resolves, so that the kernel
phase can run on the kernel driver: `--resolve-only` then prints its
hand-over line as `REFUSED` and a `WARNING` line that names the groups, the DNs and their drives,
and still exits 0. `--hand-over`, with a saved layout, prints on one line the PCI addresses to
hand to SPDK (the stage's `setup.sh`, `PCI_ALLOWED`): every DN's drive and the unclean drive,
each with the other members of its IOMMU group when they are instance-store drives like it (a
PCI bridge in the group is left on its own driver and not listed); a group that also holds the
root drive's controller or another device, a group that holds the drives of two DNs, groups
that changed since the resolution, or a root drive it cannot resolve exit 2 with the reason on
stderr (working choice 60); it needs neither root nor the marker
([aws/README.md](aws/README.md), section 6.3).

Each case prints `DNV-RESULT perf.<case> PASS|FAIL`; a case passes when it ran to its end with its
sanity checks ([dnvperf/sanity.py](dnvperf/sanity.py): the stack came up sound, every
fio and spdk_nvme_perf run exited 0 with no IO error and IOPS above 0 (the line `CQ transport
error -6` that SPDK v26.09 logs for each TCP qpair spdk_nvme_perf frees after a sound run, on a
`DISCONNECTED` qpair and with exit status 0, is its teardown, not an error:
[dnvperf/hosts/nvmeperf.py](dnvperf/hosts/nvmeperf.py)), a sized run did every IO of its region,
the drives saw each point's IO ([dnvperf/drives.py](dnvperf/drives.py): the DN disks'
`bdev_get_iostat`, or `/proc/diskstats` of the kernel stack's drives, around the run: at least half
the bytes the host read or wrote), the verify pass wrote and read back every byte (every case
that connected the kernel host owes one, the extended cases too: `x_cores_*` one per core count),
the lab's checks after each leg operation of the dnv stack held (working choice 48), nothing left
after the teardown, a CPU sample per point that every SPDK process of the stack answered, with
the primary CN's busy share, every row of the table filled or explained, no unexpected process
exit and no sanitizer line). The numbers never fail a case. A refusal of fio's CPUs (working
choice 36) stops the run's later cases at once (working choice 51).

### The machine layout

One JSON file per machine ([dnvperf/layout.py](dnvperf/layout.py) lists every key): `processes`
(role `cn`, `dn` or `host`, cores, hugepage MB, port, address; a DN's disk: `aio-file` an image
of `block_size` 4096, or 512 under the option `blk4k`; `aio-dev` an AIO bdev of 4096-byte blocks
over a block device; `pcie` a drive taken by the DN's process over userspace NVMe, by PCI address
or `select: "instance-store:<i>"`; the option `"blk4k": true`, on `aio-file` and `pcie` disks
only, puts the adapter `dnv_blk4k` between a disk of 512-byte blocks and the DN's store: working
choices 2 and 56), `nvme_perf` and `fio` (their CPUs; fio's count is the kernel host's queue
count, and fio runs on one CPU per queue of each connection, the layout's first: working choice
36), `kernel_stack` (`skip`, `smoke` on loop devices over files, `full` on the drives),
`devices`, `cn_core_sweep`, `sizes`, `timing`, `numbers` (`discard` or `report`: whether the
numbers may be quoted), `checks` (`full` or `lane`: which checks the run makes, by default `full`
where the numbers are reported and `lane` where they are discarded, working choice 57),
`cpufreq` (`governor`: `performance` sets every CPU to it at the run's start, working choice 58),
`machine` (`cpus`, the vCPUs, and `mem_mib`, the MemTotal in MiB, of the small machine the
layout is for: allowed only with `numbers: "discard"`; a run does not use it, and the perf
preflight takes it, with the layout's own hugepages, in place of its fixed minimums: the
small-machine allowance, [docs/DECISIONS.md](../docs/DECISIONS.md) row 143, working choices 77
and 78) and the default `matrix`. `devices` holds `select_model`, `precondition` (below),
`unclean_select` (the drive of `unclean_load.py`'s nvme base, working choice 52) and
`unclean_blk4k` (that drive under the adapter), and `documented_iops` (`rand_read_4k`,
`rand_write_4k`: the drive's documented 4 KiB IOPS, which the drive-sanity check holds the raw
drive's best rows against, working choice 70). The resolution adds `lba_ds` to each `pcie` disk
(and `devices.unclean_lba_ds`), its `numa_node`, and `devices.iommu_groups` (the IOMMU group of
every drive handed to SPDK, with its members' class and model; absent on a machine without IOMMU
groups: working choice 60).

The kit checks a layout before anything starts and refuses one it cannot run, among them a disk
whose store would not see 4096-byte blocks (an image or a drive of 512-byte blocks without the
option, the option on an `aio-dev` disk or over 4096-byte blocks: working choices 2 and 56),
the kernel stack's `full` mode on image disks, `checks: "lane"` with `numbers: "report"`, and,
under the full checks, fewer fio CPUs than a point of the run's cases has fio jobs (8 with the
per-core sweep's QD 256: working choice 36). On the machine it resolves `auto:N` cores (one
hardware thread per physical core, never CPU 0's core; fio's first, one free core in each CPU
group the kernel host's queues will have, working choice 36; then the DNs on their drive's NUMA
node, the CNs on the node most DNs use, the hosts elsewhere first) and `select` disks (the drives
of `devices.select_model`, the root drive's controllers left out, found through the system
whatever the mount table calls the root device: working choice 61; `instance-store:<i>` the
i-th of them in an order that takes one drive of each IOMMU group before a second of any, the
groups read while the drives are on the kernel driver: working choice 60; each DN's drive
logged with its IOMMU group and NUMA node), then reads the LBA formats of
every `pcie` drive still on the kernel driver (`nvme id-ns`, an Identify command). Without the
option a drive must have a format of 4096-byte blocks without metadata in use: a drive with only
512-byte formats stops the run with the option named, one whose 4096-byte format is not in use
with the format to use (the kit formats nothing). Under the option a format of 512-byte blocks
without metadata must be in use, and a drive that offers a 4096-byte format after all stops the
run: whether that format is to be used instead of the adapter is not the kit's to choose (working
choice 62). It then records each handed drive's IOMMU group and refuses a group it may not hand
over whole (working choice 60); a group that holds the drives of two DNs (a select past the
number of the machine's groups: for DNs that select `instance-store:0` to N-1, fewer groups than
the N `pcie` DNs) is only warned about there (a `WARNING` line), and refused by the hand-over and
by every SPDK case, `raw` included (working choice 60); and, under
the full checks, stops when a NUMA node has fewer free 2 MiB hugepages than the
layout's processes on that node take (working choice 49).
`devices.precondition` says what is written before the device floors (`none`; `range`: the range the
fio floor reads; `full`: also the whole namespace of the raw case's drive, which spdk_nvme_perf's
floor reads, as it takes no range); a floor that would read never-written blocks is `n/a`.

- **The lane** ([layouts/lane.json](layouts/lane.json)): CN A on core 0, CN B on 2, the DNs on 4,
  5, 6 and 6 (dn4, the rebuild target, shares dn3's core), the lab's host process and
  spdk_nvme_perf on 7, fio on CPUs 1 and 3 (2 kernel host queues, CPUs 0-3 and 4-7: the kit runs
  fio on 3 and 7, one per queue, 1 being the CN core sweep's second core, working choice 36);
  6400 MB of the lane's 8192 MB of hugepages for every process at once; 4 GiB image disks; a
  1 GiB volume on 2 GiB data mirrors; points of 1 s ramp and 3 s; the CN core sweep 1 and 2
  cores (cores 0 and 1); the kernel stack skipped; `numbers: discard`; its default matrix `lane`,
  and the matrix `failover` runs on it too ("On the lane", below).
- **The lane over 512-byte disks** ([layouts/lane-blk4k.json](layouts/lane-blk4k.json)): the
  lane's layout with image disks of 512-byte blocks under `blk4k`, for the kit's second lane run
  (`--only raw,stock,dnv_base`): every DN's store on its `dnv_blk4k`, the raw case's adapter
  rows filled.
- **The AWS box** ([layouts/aws-stage-a.json](layouts/aws-stage-a.json), a template for an
  i4i.metal-shaped box, the layout of the AWS figures in
  [docs/MEASURED_VALUES.md](../docs/MEASURED_VALUES.md)): `auto` cores (CN A 8, CN B 2, each
  DN 2, spdk_nvme_perf and fio 8 each), four DNs on instance-store drives 0 to 3 (`pcie`, each
  under `blk4k`: the drives have 512-byte blocks), drive 4 for `unclean_load.py`'s nvme base
  (`devices.unclean_select`, under the adapter: `devices.unclean_blk4k`; on a box of four
  two-function drives whose functions share a group, drives 0 to 3 are the four first functions
  and drive 4 dn1's sibling: working choice 60), a 64 GiB volume on 128 GiB data mirrors, points
  of 10 s ramp and 60 s, 3 repetitions of the headline cases (one in `aws-reduced`, its default
  matrix: working choice 25), the sweep 1, 2, 4, 8, the kernel stack `full`, the raw case's
  drive preconditioned in `full`, the drives' documented IOPS (400,000 random-read and 220,000
  random-write), the `performance` governor, `numbers: report`. The drives' model string is the
  one public captures show; the box's facts are read again before a run
  ([aws/facts.sh](aws/facts.sh)).
- **The AWS rehearsal** ([layouts/aws-rehearsal.json](layouts/aws-rehearsal.json)):
  `aws-stage-a.json`'s processes, memory, drives (under the adapter), kernel stack, governor and
  full checks at small sizes (a 4 GiB volume on 8 GiB data mirrors), points of 1 s ramp and
  5 s, the sweep 1 and 8, the fio floor's range written first, `numbers: discard`.
- **The small AWS instance** ([layouts/aws-small.json](layouts/aws-small.json)): the lane's
  shape and sizes except two CPUs (dn2 on CPU 4 beside dn1, fio on 3 and 5: one CPU in each of
  the kernel host's two queue groups, which group by physical core there and not on the lane) on
  image disks of 4096-byte blocks, the kernel stack `smoke` (loop devices over
  files), the lane's checks, numbers discarded; and its drive
  ([layouts/aws-small-drive.json](layouts/aws-small-drive.json)): one DN on the instance-store
  drive under `blk4k`, one CN and the host process, a 4 GiB volume, numbers discarded, for `raw`
  and `dnv_legs1` only (working choice 72).
- **A machine of 2 vCPUs and 7.5 GiB** ([layouts/tiny-2cpu.json](layouts/tiny-2cpu.json),
  [docs/DECISIONS.md](../docs/DECISIONS.md) row 143): CN A, CN B, dn1 and
  dn2 on CPU 1, fio alone on CPU 0 (on two sibling CPUs the one shape the fio-CPU rule accepts),
  spdk_nvme_perf on CPU 0 too (no case of its matrix starts it); 4 GiB image disks; no kernel
  stack, no host process; a 1 GiB volume on 1 GiB data mirrors, `x_unclean`'s pools of 1 GiB;
  points of 1 s ramp and 3 s, 3 repetitions of each failover event; numbers discarded under the
  lane checks; the machine entry 2 vCPUs and 7000 MiB; 3648 MB of hugepages for every process at
  once, 1824 pages (`scripts/vm-setup.sh --hugepages-exact 1824`); its default matrix `failover`.
  The size check (computed; the layout's note states it): a DN's store has the lab's 64 MiB
  extents as its clusters and keeps its first extent for its own metadata (decision row 154), so a
  4 GiB image offers 63 extents, 4032 MiB, and every side is a whole number of extents; a pool of
  1 GiB data groups, its metadata sized for the lab's 4 groups at most, takes at its creation one
  extent for its metadata side at every ratio of `x_unclean` (a region of 25 MiB at ratio 100, of
  9 MiB at 10 and 25) and 17 for its data side (1 GiB and the mirror's superblock area):
  64 + 1088 = 1152 MiB on each leg's DN. Each case of the matrix holds one pool at a time and
  grows none, so 4 GiB fits (a slice grown to 4 data groups, 64 + 4 x 1088 = 4416 MiB, would
  not).

### Cases and matrices

| Case | Stack | What | Extended metrics |
|---|---|---|---|
| `raw` | 1 | the raw disk bdev of a DN process, exported by a subsystem of the kit | device floors (a machine with drives); `blk4k`: on a disk under the option `blk4k`, the random reads and writes at QD 1, 32 and 128 of fio and spdk_nvme_perf again (12 rows, variant `blk4k`, once each), through `dnv_blk4k` over the same range of the drive (the bare split and export replaced by the adapter, a split of the same MiB over it and a subsystem of its own, then a verify of that export); `n/a` on a disk without the option; not in the smoke |
| `stock` | 2 | stock SPDK's `spdk_tgt` as the CN: a thin lvol on stock raid1 over the DNs' legs, metadata inline | snapshot, degraded, rebuilding |
| `stock_forklvol` | 2b | the same raid1 inside `dnv_tgt` under the fork's lvol, zero-on-allocate off | - |
| `dnv_base` | 3 | zero-on-allocate on, 2 legs, the gate, 1 slice, metadata on its own mirror, 1 MiB clusters | snapshot, degraded, rebuilding, replace_leg at 3 fills |
| `dnv_zoa_off`, `dnv_legs1`, `dnv_legs3`, `dnv_nogate`, `dnv_slices4` (4 slices), `dnv_md_inline`, `dnv_cluster4m`, `dnv_floor` | 3 | one cost switched; the floor has every cost off; `dnv_zoa_off`, `dnv_md_inline` and `dnv_floor` owe `n/a` rows: the Go agents run no dnv stack with zero-on-allocate off (the CN agent refuses such a `dnv_tgt`) or the metadata inline (every slice has its own metadata group) | `dnv_cluster4m`: snapshot |
| `kernel`, `kernel_slices4` | 4 | a kernel stack built by hand as a baseline (dm-thin on md RAID1 over NVMe/TCP legs, the kernel NVMe target), 1 and 4 slices | `kernel`: the kernel driver's device floor (a `pcie` drive), snapshot, degraded, rebuilding, md check rate |
| `x_cores_stock`, `x_cores_dnv` | 2, 3 | IOPS per CN core: the CN on each core count of the sweep, 4 and 8 fio jobs of 32 | |
| `x_failover` | 3 | the pause a QD 1 writer sees across a planned handover and a takeover, as the lab's failover cases make them; a handover's new primary opens without the lease wait, on the evidence of its mirrors' clean starts, and a takeover's after it ([docs/DECISIONS.md](../docs/DECISIONS.md) row 139); needs a second CN | |
| `x_resync` | 3 | resync time after a takeover by the standby (CN B) under writes, at fill 10 % and 100 % (the lab's takeover; needs a second CN) | |
| `x_unclean` | 3 | the store's dirty load inside a takeover of the same cntlr at metadata ratios 10, 25, 100 | |
| `x_stale_read` | 3 | the hazard case ([docs/DECISIONS.md](../docs/DECISIONS.md) row 142; the matrix `failover` only): no read through a deposed primary returns the old zeros once a write through the new primary has completed; four parts, each on a fresh pool: an unclean takeover with the old primary alive (a lease of 15 s), the negative run (the new primary is given the lab's default lease of 4 s and a margin of 1 ms while the old primary holds 15 s, `hazard.negative_timers`, so it opens while the old one may still answer: its violation must show), a clean handover, and the mirrors stopped under a live gate (the lease flag's "not serving", row 139); needs a second CN | |

Matrices ([dnvperf/matrix.py](dnvperf/matrix.py)): `lane` (every case once, the layout's tiny
sizes; about an hour (68 minutes) by `--plan`'s estimate, a run on the lane far less, "On the
lane" below), `smoke` (`raw`, `stock`,
`dnv_base`, `kernel`, the fill and one random-write point each), `aws-full` (every case and
point; about 9.1 h on the AWS layout by the estimate), `aws-reduced` (the headline cases with
every point, the variants with the first writes and the random points only, one repetition of
every point: about 6.1 h; both with the raw case's adapter rows, about 15 minutes, and both
about 0.7 h more by the steps the estimate times too short, working choice 47), `failover` (the
default matrix of [layouts/tiny-2cpu.json](layouts/tiny-2cpu.json), and run on the lane's layout
too: `x_failover` and `x_unclean`, then `x_stale_read`, which no other matrix runs: working
choice 79; about 19 minutes by `--plan`'s estimate, which counts one event of each kind of
`x_failover`, working choice 47, and 150 s for each part of `x_stale_read`; about 7 minutes on
the small machine, "On a small machine" below). The lane, smoke, aws-full and aws-reduced
matrices hold 19, 4, 19 and 19 cases, `failover` 3: only `failover` holds `x_stale_read`.

The points of a case, in order ([dnvperf/workloads.py](dnvperf/workloads.py)):
first-write-4k at QD 1 and 32 (one 4 KiB write at the start of each cluster of a quarter of the
volume nobody wrote, every IO counted), overwrite-4k (the same IOs again), fill-128k (the first
sequential write, over the volume's first half), then, unmeasured, a sequential write of the
volume's second half (so that every cluster holds data before anything reads it: a thin volume
reads a cluster nobody wrote as zeros, without IO), seq-write-128k and seq-read-128k at QD 32,
rand-read-4k and rand-write-4k at QD 1, 32 and 128 (QD 128 = 4 fio jobs of 32; a point runs on the
first of the CPUs the kit picked for the connection, one per job and one per hardware queue, the
layout's own first: working choice 36); spdk_nvme_perf's rand-read-4k and rand-write-4k at QD 1,
32, 128 on the headline cases (`raw`, `stock`, `dnv_base`, `dnv_floor`); then the extended metrics;
then a crc32c-verified write and read (`sizes.verify_mib`). A sized point (the first writes, the
overwrites, the fill) that a headline case repeats takes its own part of its region each time, so
that every repetition of a first write meets clusters nobody wrote. The raw stack has no clusters:
no first writes; it exports the first `sizes.volume_gib` of its disk (a split bdev), so that fio
and spdk_nvme_perf cover the same, filled range.

The stacks ([dnvperf/stacks/](dnvperf/stacks/__init__.py)): the DN tier of stacks 2 and 3 is the
DN agent's role (agent/dnagent: thick sides, one subsystem per leg, the fence), so the two
differ only in the CN stack; stack 3 is brought up by the lab's flows (lab/dnvlab/flows.py), its
hosts connected to the primary only; stack 2's CN is started by the kit and played by it (raid
over the legs, the stock store, a thin lvol); stack 1 is the first DN process with its disk
exported; stack 4 is a pure command generator ([dnvperf/stacks/kernel.py](dnvperf/stacks/kernel.py),
`--plan` prints its steps) with an executor that writes every object to a registry before it
makes it (`/var/tmp/dnvtest/perf/<run>/kstack.json`, undone by `kernel.py --clean` and by
[scripts/vm/clean.sh](../scripts/vm/clean.sh)). Every name the kit makes carries
`nqn.2026-12.io.dnvperf:` (SPDK subsystems of model `dnvperf`) or `dnvperf-<run>` (kernel
objects).

The stock and kernel stacks do their snapshot, degraded and rebuild steps themselves; the dnv
stack's go through the lab's flows ("The extended metrics", below).

The DNs' disks: on a layout whose disks are `pcie` drives, the stock and dnv stacks delete a
store an earlier case (or `unclean_load.py`) left on a DN's drive before the DNs' first converge,
and each DN's own store at a teardown that found it all free (working choice 53). After every
bring-up, each DN's store is checked to sit where the layout's disk says: under `blk4k` on a
`dnv_blk4k` of 4096-byte blocks whose base is the DN's disk bdev of 512-byte blocks, else on the
disk bdev itself; a mismatch stops the case before any point, and samples.json records what each
store sits on (`dn_disks`; working choice 66).

### The extended metrics

The metrics that need the lab's flows on the dnv stack (failover and resync; degraded,
rebuilding and replace_leg; the write rate after a snapshot; 4 slices; the hazard case's step) go
through one adapter, [dnvperf/extended.py](dnvperf/extended.py): each runs the operation the
lab's own cases run, by the lab's functions (its table `CAPS` names each one with the call the
kit makes), with the arguments the kit has (its World, the pool's record, a leg of it, a DN of
the layout). The adapter imports those flows lazily, one capability at a time (`failover`,
`legs`, `snapshots`, `slices`, `hazard`): a capability whose lab module or function is missing
makes its rows read `n/a: needs M<k>` (with the capability's label in the table) and the case
still passes; a call of the kit that does not fit the flow's signature is an error
("misfit"), not an n/a.
[tests/unit/test_extended.py](tests/unit/test_extended.py) checks on the build host that every
function of the table is the lab's and takes the kit's call, that every call of the adapter is
one of the table's, and runs each composition against stand-ins of the lab (the calls in order,
their arguments, what is measured). In this tree the lab has every capability: no row reads
`n/a: needs M<k>`.

| Rows (cases) | What runs (the lab's functions) | What is measured |
|---|---|---|
| every dnv case: the start | as the lab's failover, leg-operation and snapshot cases start (`failover.start_world`'s steps: `cn_policy`, restrict_per_listener; `check_timers`, the timer rule against the kernel host's IO timeout, with the two checks of [docs/DECISIONS.md](../docs/DECISIONS.md) row 140; `flows.start_world`; `dup_host_policy` read back from every CN), without the lab's host process (working choice 37); the World's timers and metadata ratio the lab's defaults (working choices 85 and 86) | - |
| `snapshot-pause`, `after-snapshot-4k`, `after-snapshot-seq-128k` (`dnv_base`, `dnv_cluster4m`) | `flows_m7.create_snapshot` of the volume: the record's snapshot volume, the CNs' converges until it is created (the agent's barrier: the origin's gates suspended, the snapshot and the clone per slice, the gates resumed); each deleted after its measurement (`flows.delete_volume`) | fio's longest QD 1 write across it, then the write rates after it; each row also keeps the agent's own figures of its take (`flows_m7.take_events`: `snapshot_made`'s drain, window, pause, snapshot and clone ms) |
| `degraded-*` (`dnv_base`) | `legflows.fail_leg(how "rpc", hold)` of data group 0's last leg (`dnv_mirror_fail_leg` on the primary, polled until out; the hold keeps a converge from re-adding it), the four points, then `legflows.readd` (the hold released, converge rounds until the leg is healthy and caught up), then the lab's checks of the re-add (working choice 48: what does not hold is a problem of the case) | the points with one leg out; the fault, the re-add's fill and the checks' problems in samples.json "extended" |
| `rebuild-rand-write-4k`, `rebuild-rand-read-4k`, `rebuild-copy` (`dnv_base`) | `legflows.replace_leg` of data group 0's last leg onto the last DN of the layout that holds none of the group (dn4, the layout's rebuild target, first; its new side prefilled as the lab's are), rate unlimited, then capped at `timing.rebuild_cap_mib_s`; after each, the lab's checks of it (working choice 48: a problem of the copy's row) | the copy: from the agent's `dnv_mirror_replace_leg` (its RPC record) to the new leg healthy, as the kit's mirror watch saw it ([dnvperf/mirrorwatch.py](dnvperf/mirrorwatch.py), 100 ms polls from a thread of its own); its MiB, the fill's copied regions times the region size; the host's IOPS from the lab's first poll that sees the new leg filling |
| `replace-leg` at fill 0, 50 and 100 % (`dnv_base`) | the same replace onto dn4, rate unlimited, no load, then the leg moved back onto the DN it came from, untimed (working choice 14), each with the lab's checks (working choice 48) | as `rebuild-copy`; the whole operation (the new side, its prefill, the converge rounds) in samples.json (`op_s`), the move back beside it (`back`) |
| `resync`, token 0, fill 10 and 100 % (`x_resync`) | the kernel host on both CNs' paths; under random writes of the filled part, a takeover: `failover.takeover` of the killed primary by the first standby (it starts the mirrors unclean, loads the store dirty, resyncs by the token-0 bitmap), then as `x_failover`'s takeover `failover.readd_out_legs`, `failover.wait_resync`, the lab's failover cases' checks of the load and `x_failover`'s takeover checks (the lease wait kept, the mirrors' unclean starts and timers, every dirty load by the batched scan: working choice 83), `failover.come_back`, the kernel host's paths as the roles want (working choice 40) | the resync: from the new primary's first `dnv_mirror_start` of the pool (its agent's RPC records) to every mirror in sync at the new term (no resync, every leg healthy and not filling), as the mirror watch on the new primary saw it: it can end inside the takeover's own lease wait, where the flow cannot look; beside it the seconds from the kill, the takeover's (the kill to ANA optimized), the compared, copied and equalized regions, the re-adds; the takeover's checks that do not hold are the row's problems |
| `failover-handover`, `failover-takeover` (`x_failover`) | the kernel host on both CNs' paths, the QD 1 writers over the volume's first half; `failover.handover` to the first standby (its new primary opens without the lease wait, its mirrors having started clean: [docs/DECISIONS.md](../docs/DECISIONS.md) row 139); before each takeover one cluster of the second half that nobody wrote is written (a cluster allocation since the primary's load, so that the store the takeover loads is dirty, as the lab's takeover case's fresh-cluster writer makes it); `failover.takeover` of the killed primary by the first standby (it waits one lease and the margin after the last fence confirmation), then, as `flows_m5`'s takeover (a), `failover.readd_out_legs`, `failover.wait_resync`, `failover.come_back` (the killed CN started again, a standby); after each, the lab's failover cases' checks of the new primary's load (clean after a handover; once dirty and nothing made again after a takeover: working choice 41), the checks of working choice 83 (the lease wait skipped at a handover and kept at a takeover, `extended.lease_problems`; the new primary's mirrors right after the promotion, `clean_start` true after a handover and false after a takeover, with the pool's lease and leg deadline, `failover.mirror_statuses` and `extended.mirror_problems`; every dirty load by the batched scan, `extended.batched_problems`; the store's metadata pages those of the World's ratio, `DnvStack.md_pages`) and the kernel host's paths as the roles want (`wait_ana`) | the host's pause: fio's longest QD 1 write across the event; the row keeps the flow's timeline (each step after the fault; `total_s`, the fault to optimized), the lease wait, the term, the checks' findings (`recovery_lines`, `made_again`, `loads`: each dirty load's lines of the batched scan, `mirrors`: each one's `clean_start` and timers, `md_pages`, `lease`: `skipped` or `waited`; one that does not hold is the row's problem); the note says `lease wait skipped` or `lease waited` (working choice 84) |
| `unclean-load` (`x_unclean`) | the lab's restart of the primary CN (`flows.restart_cn`, the same cntlr promoted, its converge) | the store's dirty load (working choice 18); beside it the store's metadata pages and the pages the ratio gives (`md_pages`, `md_pages_want`), the load's lines of the batched scan (`batched`); not one recovery line, a load not by the batched scan or other metadata pages are the row's problems (working choices 33 and 83) |
| `stale-read`, parts 1, 1n, 2, 3 (`x_stale_read`) | the processes with the kernel host and no pool (`DnvStack.start_host`); per part a fresh pool `stale<part>` made as `p1` (parts 1 and 1n at a lease of 15 s, `hazard.part_lease_ms`), then the lab's `hazard.run_part`: the kernel host connected to the new primary only; `dnvtest_io` reads of block B (the first block of the volume's middle cluster) on the old primary's gate, 20 ms apart, from before the fault to one lease and the margin after the write; the part's fault and promotion (1: a cut, a takeover expecting the wait; 1n: the same with a new primary given a lease of 4 s and a margin of 1 ms, `hazard.negative_timers`, without the lab's promotion checks; 2: a handover; 3: a cut, `dnv_mirror_stop` of every mirror on the old primary, a takeover expecting the skip); one O_DIRECT write of dnvtest's pattern to B once the host sees the path optimized, and its read back; the old primary back as a standby; the new primary's dirty loads since the part's start checked, their number and each by the batched scan (`extended.load_problems`, then `extended.batched_problems`: one per slice store in parts 1, 1n and 3, whose store was never unloaded, none in part 2, whose release unloads it clean; `extended.stale_read_dirty`); then the verify pass of the part's volume through the new primary, and the pool deleted (working choice 82) | seconds: the write's completion after the fault; the note: the verdict, the stale reads, the times the new primary went optimized, the write completed and the old primary last answered zeros, the lease phase, the dirty loads; perf.json: the part's record (times after the fault, the reads' summary and the reads around the last zeros and the write, the violations, the lease event, the clean starts, the problems, the loads); every read in `<case>/stale_read_part<part>.json`; a part that does not hold (part 1n: one without its violation), a number of dirty loads other than the part's and a dirty load not by the batched scan are the row's problems |
| every row of `dnv_slices4` (4 slices) | the World at `--slices 4`, `flows.create_pool(slices=4)` (each slice its metadata and data mirror on dn1 and dn2 and a store; the pool's stripe unit 1 MiB, the control plane's `model.FitStripe`), then `flows.export_volume`: a thin lvol per slice under the volume's `dnv_stripe` (the CN agent makes it over the slices' lvols, unit 1 MiB), the gate on the stripe (working choices 44 to 46) | the points of every variant, through the stripe: each MiB of the volume on the next slice in turn, every first write on a slice cluster nobody wrote |

What a flow needs of the World: the kit's World is the layout's processes (working choice 12),
so the World needs of the lab's cases (the takeover case's `world_needs`, a loopback address per
process; the leg-operation cases' `flows_m6.M6_WORLD`, a fourth DN) do not apply. The lab's
takeover case asks for an address per process only for its part (d), a cut by nftables, which
the kit does not run; the kit's fourth DN for a replace is the last DN of the layout that holds
no leg of the group (dn4 first). A layout that cannot
give an operation what it needs gets its rows `n/a` with the reason: `x_failover`, `x_resync` and
`x_stale_read` on a layout of one CN (every row: a failover, the resync's takeover, or the hazard
case's failovers, needs a standby cntlr on a second CN), the degraded rows when the group has one
leg, a replace when every DN holds a leg of the group. The hazard case's cut (`failover.cut`: the
old primary no longer reached by the lab, its process running on) needs no address of its own.

### The table

At the end of a run `run_perf.py` folds every case's `samples.json` into `perf_table.md`,
`perf_table.tsv` and `perf.json` in the run folder and appends the table to `summary.txt`
([dnvperf/report.py](dnvperf/report.py)). One row per case, host, metric, queue depth and variant,
for every metric of the kit that applies to the case's stack:

| Column | Meaning |
|---|---|
| stack, config | the stack (raw, stock, dnv, kernel) and the case |
| host | `fio` (kernel NVMe/TCP host), `spdk` (spdk_nvme_perf over NVMe/TCP), `spdk-pcie` and `fio-dev` (the device floors), `-` (a time) |
| metric, QD | the workload or event; IOs in flight in total |
| IOPS, MiB/s | the median over the repetitions |
| p50, p99, p99.9 us | completion latency percentiles (fio's clat; spdk_nvme_perf's `-L` summary, the largest per-core value) |
| seconds | bring-up, teardown, a copy (from the replace's RPC to the new leg healthy), a resync (from the mirrors' start to in sync), a dirty load, the longest QD 1 IO across a snapshot or a failover, the seconds to 90 % of the overwrite rate after a snapshot (empty when no second of the run reached it: the note says so), the hazard case's write through the new primary (its completion after the fault) |
| CN busy | the primary CN's reactors' busy cores (framework_get_reactors: busy over busy + idle per lcore, summed) |
| IOPS/CN core | the IOs of the CPU window over the CN's busy core-seconds in it (cpu.window_rate: a timed point's IOPS over CN busy; a sized point's window also holds fio's start-up) |
| CPU us/IO | the whole box's busy CPU per IO (/proc/stat), over a window inside the point's measured runtime (after the tool's start-up and ramp, before its end), with IOPS times the window as the IO count |
| n | repetitions folded into the row |
| note | the variant (CN cores, fill, ratio, rate, `blk4k`: the raw case through the adapter, `part <part>`: the hazard case), the spread (min-max) when n > 1, `DN-bound` when a DN reactor was above 90 % busy, `host-bound` when fio's CPUs were above 90 % busy, a failover row's lease phase (`lease wait skipped`, `lease waited`, or how many repetitions did which: working choice 84), a stale-read row's verdict, stale reads, times and dirty loads, or why the row has no numbers: `n/a: lane ...`, `n/a: needs M<k>`, what the stack cannot do (stock raid1 does not resync, the kernel stack has no failover of its own, ...) |

The header lines name the layout (its numbers and the checks the run made), the CPU, the CPU
frequency governor of the run's start (before and after it was set, or that the machine has no
frequency control, or that the layout does not ask: working choice 58), the kernel, the drives,
the stage's source and the CPUs
fio ran on (per choice: the ones the kit picked, in the order fio's jobs take them, the layout's
fio CPUs, the head's queue groups, the cases, and whether they shared a queue, may have (the groups
not read), included one fio may not take, or were refused: working choice 36); on a layout whose
numbers are discarded the first line of the table, of `summary.txt`, of every case's log and of
`perf.json` is `NUMBERS DISCARDED: lane run, not a measurement` (with the layout's name).
`perf.json` holds every sample
(each repetition, every percentile, the time series, the per-lcore CPU, the resolved layout, the
lab's capabilities as found); each case folder holds its `samples.json`, fio's reports and logs
(`fio/`), spdk_nvme_perf's output (`nvmeperf/`), the lab's record and RPC logs, and every process
log. No host name, address or serial number is recorded.

### What the kit needs outside `perf/`

- **In the dnv stage** ([scripts/stage-files.txt](../scripts/stage-files.txt)):
  `dnv/perf/bin/spdk_nvme_perf` (SPDK's own host program from `SPDK_DIR`; no lvol stack, so the
  nm audit passes it as it is) and
  `dnv/perf/bin/spdk_tgt_stock`, SPDK's own `spdk_tgt` from `SPDK_DIR` as it is: unmodified
  v26.09, the stock lvol stack and the stock raid1, the same file the stock stage carries. It is
  the CN of the kit's stock stack (a thin lvol on stock raid1 over NVMe-oF). Its entry carries
  `audit=stock`, so the stage's nm audit expects the stock lvol stack in that one file and the
  manifest labels it `stock`; every other ELF file of a dnv stage must still hold the fork's
  ([scripts/stage.sh](../scripts/stage.sh)). The test build of `dnv_tgt` links SPDK's raid module
  too (`spdk_bdev.pc` requires `spdk_bdev_modules`, which pulls in every bdev module SPDK built;
  `nm` finds the six `bdev_raid_*` RPC registrations and `raid1_submit_rw_request` in the debug
  and release test builds), but with the fork's lvol: the stock stack needs the stock lvol, hence
  the stock binary.
- **The suite** `perf` of [scripts/vm-run.sh](../scripts/vm-run.sh): `dnv/perf/run_perf.py ARG...`
  through [python/dnv_lane.py](../python/dnv_lane.py), like the lab, on `DNV_TEST_VM`, with the
  preflight class `perf`, no default timeout (`--timeout` sets a backstop), and a warning on a
  stage that is not a release one (`--variant release` is the normal use). Its recorded cases
  are one list per matrix (`PERF_CASES`; `LANE_CASES[perf]` is the lane's,
  `PERF_CASES[failover]` is `x_failover x_unclean x_stale_read`), picked by the run's `--matrix`,
  which the suite therefore requires; perf/tests/unit/test_matrix.py checks the lists against the
  kit's matrices.
- **The preflight class `perf`** ([scripts/vm/preflight.sh](../scripts/vm/preflight.sh)): the
  fullstack class plus `fio`, and what the run's `--layout FILE` asks for (vm-run.sh hands it
  over; the file is read relative to the stage or to its `dnv/`): hugepages for every process of
  the layout at once and vCPUs up to its highest core; under the small-machine allowance (a
  layout whose numbers are discarded, with a `machine` entry) the minimums are the entry's vCPUs
  (still at least up to the highest core) and MemTotal and the layout's own hugepages, in place
  of the class's 8 vCPUs, 15 GiB and 4096, with an `ok` line that says so, and an entry it does
  not take is a warning (working choice 78); with `kernel_stack.mode` other than `skip`,
  a kernel of the machine's own (a WSL2 kernel fails) and the marker's role `perf`, `mdadm`,
  `dmsetup`, `losetup` and the modules `nvmet`, `nvmet_tcp`, `raid1`, `dm_thin_pool` available
  (read with `modinfo`; nothing is loaded), and for `smoke` loop devices; with a `pcie` disk, an
  IOMMU group or `uio_pci_generic`, and each named controller (`traddr`) present, an NVMe
  controller, none of its namespaces mounted or under the root file system (a `select` not yet
  resolved to an address is a warning: the kit resolves it on the machine); with an `aio-dev`
  disk, the block device present, not mounted, not the root disk, logical blocks of at most 4096
  bytes, and no `blk4k`; an `aio-file` disk of other than 4096-byte blocks only under `blk4k`
  (512); with any disk under `blk4k` (or `devices.unclean_blk4k`), the stage's `dnv_tgt`
  carrying the adapter (the RPC name `dnv_blk4k_create` in the binary; without a stage, a
  warning); with `cpufreq.governor`, the governor offered by the CPUs' frequency driver (a
  machine without frequency control is a warning). The keys it reads: `processes.<name>.cores` (a
  list of CPU ids, a mask, or `auto:N`), `.mem_mb`, `.disk.kind` (`aio-file`, `pcie`,
  `aio-dev`), `.disk.traddr`, `.disk.select`, `.disk.path`, `.disk.blk4k`, `.disk.block_size`;
  `nvme_perf.cores`, `nvme_perf.mem_mb`; `fio.cpus`; `kernel_stack.mode`; `cpufreq.governor`;
  `devices.unclean_blk4k` (working choice 64); `numbers`, `machine.cpus`, `machine.mem_mib`.
- **The setup role `perf`** (`scripts/vm-setup.sh --perf [--hugepages N | --hugepages-exact N]`,
  for the kit's machine, refused on a WSL2 kernel, the lane's, which the build host shares): the
  lane's packages plus `mdadm` and `dmsetup`, the
  kernel's `linux-modules-extra-<release>` when any of `nvmet`, `nvmet_tcp`, `nvme_tcp`, `raid1`
  or `dm_thin_pool` is not available (working choice 65), and `AUTO -all` in
  `/etc/mdadm/mdadm.conf`, written before `mdadm` is installed, so that
  no array is ever assembled by udev or at boot; `--hugepages` raises the pool to what the
  layout's processes take, that many on every NUMA node (the marker's `hugepages_per_node`,
  which the clean step restores per node: working choice 49). **`--hugepages-exact N`**, with
  `--perf` or without it, and not with `--hugepages`, is for a small machine whose layout has a
  `machine` entry (`run_perf.py --plan` names it with the layout's own count): exactly N pages
  in place of the roles' counts, even below them, a larger pool brought down to N too (with
  `--perf` each NUMA node's pool N exactly, the box's their sum, only raised), and the marker
  records `hugepages_exact=1` (working choice 76).
- **The clean step** ([scripts/vm/clean.sh](../scripts/vm/clean.sh)) of every run looks for a
  registry of the kernel stack that a perf run left: a file `kstack.json` up to three levels
  below `/var/tmp/dnvtest/perf`. For each it runs the kit's `stacks/kernel.py --clean
  <registry>` from the stage's `dnv/perf/dnvperf/` (or, when the clean step runs without a stage,
  as `vm-run.sh clean` does, the newest deployed stage's under the VM directory) (the kit writes
  every kernel object to the registry before it makes it; `--clean` removes them in reverse, each
  failed removal tried again after `udevadm settle`, then the registry, and exits 0 once nothing
  is left; a later `--clean` goes on where a failed one stopped) **before** `nvme
  disconnect-all`, which would otherwise pull the legs from under a live md array; if an undo
  fails, the hosts stay connected and the clean step fails. With no registry nothing changes,
  which is always the case on the lane (its layout skips the kernel stack, and the executor
  refuses to make kernel objects on a WSL2 kernel or on a machine set up without the role
  `perf`). The clean step also brings the 2 MiB hugepage pool back to the marker's count (each
  NUMA node's first, with the role `perf`): a smaller pool is raised; under `hugepages_exact=1` a
  larger one is brought down too (with the role `perf` each node's, the box's then their sum), so
  that an exact reservation outlasts every run and a reboot; a marker without the key is only
  raised (working choice 76).

### On the lane

The lane runs the kit three times, from the release stage, its numbers discarded; the regression
([README.md](../README.md), section 4) gives each run a backstop with `--timeout`:

```
scripts/vm-run.sh --variant release perf -- --layout perf/layouts/lane.json --matrix lane
scripts/vm-run.sh --variant release perf -- --layout perf/layouts/lane-blk4k.json --matrix lane --only raw,stock,dnv_base
scripts/vm-run.sh --variant release perf -- --layout perf/layouts/lane.json --matrix failover
```

What each run gives:

- **The lane matrix** (`lane.json`, `--matrix lane`): 19 of 19 `DNV-RESULT perf.*` lines PASS,
  no sanitizer report line, verdict PASS; about 20 minutes. 14 cases
  bring their stack up and run all their points and extended metrics, each with no problem, its
  stack sound after the bring-up and nothing left after its teardown: `raw`, `stock`,
  `stock_forklvol`, `dnv_base`, `dnv_legs1`, `dnv_legs3`, `dnv_nogate`, `dnv_slices4`,
  `dnv_cluster4m`, `x_cores_stock`, `x_cores_dnv` (the CN on 1 and 2 cores), `x_failover`,
  `x_resync` and `x_unclean` (ratios 10, 25, 100); the 13 that connect the kernel host each with
  its verify pass written and read back (`x_cores_*` one per core count). `kernel` and
  `kernel_slices4` bring nothing up, every row saying why (`n/a: lane`), and neither do
  `dnv_zoa_off`, `dnv_md_inline` and `dnv_floor`, every row saying why (`n/a`: the Go agents run no
  dnv stack with zero-on-allocate off or the metadata inline).
- **Its table:** 333 rows, 210 with numbers. The other 123 say why: the kernel cases' 49 rows
  (`n/a: lane`: 34 of `kernel`, 15 of `kernel_slices4`), the 51 rows of the dnv stacks the Go
  agents do not run (15 of `dnv_zoa_off`, 15 of `dnv_md_inline`, 21 of `dnv_floor`), the raw
  case's four device floors (`n/a: lane (no drive: the DN disk is an image file)`), its 12 `blk4k`
  rows (`n/a`: the lane's disks have no option), the five rows stock SPDK cannot give (resync,
  replace_leg, the two failovers, the unclean load) and `x_resync`'s two rows of the all-ones
  bitmap (working choice 17). No row reads `n/a: needs M<k>`, `n/a: not run` or `n/a: refused`. Every metric that the
  lane can produce has rows with numbers, on every stack the lane runs: the random and sequential
  points, spdk_nvme_perf's on the headline cases, the first writes and overwrites, the write rate
  after a snapshot (stock, `dnv_base`, `dnv_cluster4m`), the degraded and the rebuilding mirror
  (stock, `dnv_base`), replace_leg, IOPS per CN core, the unclean load, the resync, the pause at a
  handover and at a takeover, four slices, bring-up and teardown. perf.json's meta records the
  hugepages per NUMA node (the lane's one node: the layout's 6400 MB, 4096 pages free at the
  start).
- **The 512-byte run** (`lane-blk4k.json`, `--matrix lane --only raw,stock,dnv_base`): 3 of 3
  PASS, no sanitizer report line; about 8.5 minutes. Every DN's store sits
  on its `dnv_blk4k` over a 512-byte image, the raw case's bare rows run on the 512-byte image and
  its 12 `blk4k` rows are filled, both verify passes clean; the table has 105 rows, 96 with
  numbers.
- **The matrix `failover`** (`lane.json`, `--matrix failover`): `x_failover`, `x_unclean` and
  `x_stale_read`, 3 of 3 PASS, no row problem, no sanitizer report line;
  about 5 minutes. On the lane's layout `x_failover` makes one event
  of each kind (`timing.reps` 1). `x_stale_read`'s parts 1, 2 and 3 hold and part 1n reports its
  stale reads, as it must; in part 3 the old primary answers no zeros after its last mirror
  stopped (the lease flag's "not serving"); the new primary loads the part's store dirty, by the
  batched scan, in parts 1, 1n and 3, and clean in part 2.

What the rows of the lane matrix show (each case's samples.json; no performance figure is quoted):

- `x_failover`: the handover (CN A to CN B) leaves a clean load on the new primary, no
  "Performing recovery" line, the lease wait skipped (`lease_skipped`, `clean_start` true on every
  mirror); the cluster written before the takeover (`fills`: `takeover-dirty`) makes the store
  dirty, and the takeover (CN B killed, CN A the new primary) waits the lease (`lease_waited`,
  `clean_start` false), logs one recovery line, by the batched scan, and makes nothing again. Each
  row keeps the flow's timeline (fence confirmed, legs attached, mirrors started, store loaded,
  gates attached, the lease skipped or waited, ANA optimized); no path has to be connected again;
  the verify pass after the takeover holds.
- `x_resync`: the takeover from CN A to CN B at fill 10 %, and back at fill 100 %, each holds
  every check (one dirty load, nothing made again, no leg to re-add); the token-0 resync
  equalizes regions and copies none, and the mirror watch sees every mirror in sync, which can be
  before the takeover's lease wait ends; the verify pass after both holds.
- `dnv_base`: each of the three replace_leg levels moves data group 0's second leg from dn2 to
  dn4 (0, 512 and 1024 MiB copied) and back to dn2 (working choice 14), and the case's points run
  on dn1 and dn2, as the variants' do (the DNs' busy shares: dn3 and dn4 about idle). The lab's
  checks after the eight leg operations (the six moves, the two rebuilding copies) and the re-add
  hold; they follow one converge round, as the leg-operation cases' do, because the agent detaches
  a replaced leg's NVMe controller from the primary in the round after the mirror has let the leg
  go (working choice 48). Each snapshot row keeps the agent's figures of its take, and the rows
  after a snapshot say when the lane's 3 s do not reach 90 % of the overwrite rate; the degraded
  points run with data group 0's last leg held out, and its catch-up (128 regions) follows the
  re-add; both rebuilding copies (onto dn4 rate unlimited, then onto dn3 capped) copy 1024 MiB,
  the regions of the 2 GiB data mirror written by then. `dnv_cluster4m`'s snapshot rows are as
  `dnv_base`'s. Stock's rebuild copies its whole leg each time (working choice 16).
- `dnv_slices4`: the volume is a `dnv_stripe` over the four slices' lvols (unit 1 MiB, made by
  the CN agent), every point through it.
- `x_unclean`: one "Performing recovery" line at each ratio, by the batched scan.
- **The heads.** Each of the 16 cases that connect the kernel host (samples.json "head", and
  "heads" of the core sweeps, `x_failover` and `x_resync`) has fio on 3 and 7, one per hardware
  queue (`"fio_queues": {"3": "0", "7": "1"}`; a point of one job on 3, of four jobs on both), the
  IO scheduler `[none] mq-deadline kyber` and 127 requests, the heads of two paths included; the
  table's header has one line of fio's CPUs for all 16. In the CN core sweep at two cores both of
  the CN's cores do work (`x_cores_stock`, `x_cores_dnv`). A load across an event has a CPU window
  of fio's own run, which ends when fio does, not when the event does; the one process that does
  not answer a CPU sample is the CN that `x_failover`'s takeover killed (working choice 32).

Why the lane's fio runs on 3 and 7 (working choice 36; [docs/DECISIONS.md](../docs/DECISIONS.md)
row 35): the kernel host connects with `--nr-io-queues=len(fio.cpus)`, two on the lane, and blk-mq
gives each hardware queue a group of CPUs (0-3 and 4-7 here). fio CPUs of one group submit on one
queue, one NVMe/TCP connection, one poll group of the CN: the CN core sweep could not show a
second core, and a QD 256 point would put 256 IOs on one queue of 127 requests. So each
connection of the kernel host has fio on one CPU per hardware queue, never on a CN's or a DN's
CPU, the layout's own included: on the lane 3 and 7 (1 is the CN core sweep's second core, CN A's
in `x_cores_*` at 2 cores; 7 is the host process's and spdk_nvme_perf's, neither of which runs
while fio does). With 2 queues the lane's QD 128 still puts 2 jobs on each queue and its QD 256
puts 4 (128 IOs on a queue of 127 requests): its numbers are discarded; a layout with the full
checks needs a fio CPU per job. With native NVMe multipath (the lane's kernel) the head device has
no queues, IO scheduler or request count of its own: the kit reads them from the head's path.

The watcher thread of a background load samples with RPC clients of its own: an RPC client is not
thread-safe.

`--plan`'s 68 minutes for the lane matrix are far above a run's time: most of the estimate is its
allowances (bring-up 60 s and teardown 30 s for the dnv stack, 3 s per point, against points of
1 s + 3 s); on the AWS layout they are about a ninth of `aws-full`'s estimate
([aws/README.md](aws/README.md), sections 10 and 14, with the AWS estimates per run).

### On a small machine

The matrix `failover` runs on [layouts/tiny-2cpu.json](layouts/tiny-2cpu.json) on a machine of
2 vCPUs (CPUs 0 and 1, the two threads of one core, one NUMA node) and 7.5 GiB (MemTotal
7,831,532 kB) with one disk, a KVM cloud VM: functional runs only, numbers discarded, no timing bar
([docs/DECISIONS.md](../docs/DECISIONS.md) row 143). Prepare the machine once with
`scripts/vm-setup.sh --vm blobstore --hugepages-exact 1824`, and before each run set the kernel
host's IO timeout to Linux's default of 30 s (`/sys/module/nvme_core/parameters/io_timeout`, which
the run's own connections take; the timer rule is checked against it):

```
make VARIANT=release stage
scripts/vm-run.sh --timeout 7200 --variant release perf -- \
    --layout perf/layouts/tiny-2cpu.json --matrix failover
```

The sanitizer pass: `make stage` and the same call without `--variant release`; the debug build
(ASan, UBSan) fits the machine's memory with the layout as it is. No run of this layout has been
made on dnv's Go agents ([open_questions.md](../open_questions.md) C1): what follows is what a run
must show, on either stage, to pass: verdict PASS, 3 of 3 cases, no sanitizer report, every row's
checks held (working choice 83):

- `x_failover`: each handover opens without the lease wait (the new primary's timeline has
  `lease_skipped`, with the counts of its mirrors and of the pool's legs), each takeover after it.
- Every dirty load (`x_failover`'s takeovers, `x_unclean`'s three loads) is by the batched scan:
  the CN log shows the recovery line with `recovery_qd=16`, the batched scan's start (`md_len`
  2044, or 6140 at ratio 100; `scan_qd` 8 or 16; `scan_pages_per_io` 256) and its completion, and
  no line of a fall-back to the serial scan.
- `x_stale_read`: parts 1, 2 and 3 hold and part 1n reports its stale reads, as it must; in part 3
  the old primary answers no zeros after its last mirror stopped (the lease flag's "not
  serving"); the new primary's one dirty load in parts 1, 1n and 3 is by the batched scan, and
  part 2 has none.

The times this matrix printed on that machine when agent code of the lab's own, in Python, drove
`dnv_tgt`, beside the same cases with the serial scan, a 10 s lease and the lease wait at every
handover, are in [docs/MEASURED_VALUES.md](../docs/MEASURED_VALUES.md), sections 1.2 and 2; they
are not figures of the Go agents.

## Working choices

The points where the kit makes a choice of its own, each with that choice and its reason. Other
documents cite them by number ("working choice 36"). They are confirmed as built: decision row 108
of [docs/DECISIONS.md](../docs/DECISIONS.md) for items 1 to 75; items 76 to 86 are the kit's side
of the small machine (row 143; "On a small machine", above), of the hazard case and its matrix
(row 142), and of the lease skip, the batched scan, the metadata ratio and the timers (rows 137 to
140). An item that a decision row states cites the row; the points still open are entries of
[open_questions.md](../open_questions.md), cited where they arise. Items 1 to 3 are what the AWS
plan printer, the layout check and the kernel stack's generator do.

1. **The kit calls no AWS API.** [aws/aws_plan.py](aws/aws_plan.py) only prints the AWS CLI
   commands of a session from its arguments and calls nothing (its unit test reads its source: no
   process, socket or AWS module, no call that could reach out); [aws/facts.sh](aws/facts.sh)
   runs on an instance and [aws/drive_sanity.py](aws/drive_sanity.py) reads a run's results. The
   AWS facts in the kit's documents (prices, the vCPU quota, the image's name pattern, the types'
   offerings) were read on 2026-12-13 with read-only calls that create and cost nothing; every
   session reads them again.
2. **A drive with only 512-byte LBA formats** takes the disk option `"blk4k": true`: the adapter
   `dnv_blk4k` ([../blk4k/README.md](../blk4k/README.md)) between the drive and the DN's store,
   4096-byte blocks over it; AIO over the kernel device (`aio-dev`) is not used for reported
   numbers (decision rows 34 and 50; row 51 for the raw case's adapter rows, item 54; row 52 for
   what a 4 KiB write rests on). Without the option such a drive is refused by
   the kit's layout check, and by the DN's own check, both naming the option; with it, a drive
   that offers a 4096-byte format after all stops the run for the owner (item 62). The check
   runs at the kit's first run on the machine, or at `run_perf.py --resolve-only`, while the
   drives are on the kernel driver (`nvme id-ns` of each `pcie` drive).
3. **The kernel stack (stack 4) runs wherever the kernel is the machine's own**: the layout
   check does not tie `kernel_stack` to reported numbers, so a layout
   whose numbers are discarded may run it (`smoke` on loop devices over files, `full` on the
   drives, which an image-disk layout may not ask for); the refusals stay at run time, whatever
   the layout says (`stacks/kernel.py` `change_refusal`: never on a WSL2 kernel, the lane's,
   which is the build host's; only on a machine set up with the role `perf`), and the preflight
   checks the same. The lane's layout keeps `skip`: a command generator with unit tests on its
   output, rows `n/a: lane` in the lane's table. On AWS it runs on the small instance
   (`aws-small.json`, loop devices) and in the box's kernel phase on the drives.
4. **Small-instance sessions before the bare-metal box**: an i4i.2xlarge reads the drive's facts,
   runs the setup role, the kernel stack on loop devices, the lane matrix and the drive through
   the adapter before the rehearsal on the box ([aws/README.md](aws/README.md), section 8).
5. **No VirtualBox machine** is used to try the kernel stack on a kernel of its own: the small
   AWS instance has a kernel of its own (item 4).
6. **The test build of `dnv_tgt` links SPDK's raid module** (above): it keeps every SPDK bdev
   module, where the product build links an explicit list without it (decision rows 132 and 146).
   The stock stack runs the stage's `dnv/perf/bin/spdk_tgt_stock` for the stock lvol.
7. **One stage, a per-file audit** (`audit=stock`), not a second stage deployed beside the dnv one.
8. **`aio-dev` disks have fallocate off** unless the layout turns it on (not checked on a
   drive).
9. **A `pcie` disk whose namespace has other than 4096-byte blocks** (512 under the option
   `blk4k`) gets an error row and no store; its controller stays attached.
10. **`md_inline`:** data group 0 gets every region in a token-0 answer, as the metadata mirror
    does.
11. **A failed undo of a kernel stack** in the clean step leaves the kernel NVMe hosts connected
    and fails the clean step.
12. **A World from a machine layout** starts every process the layout names; `--cn-cores`,
    `--addrs`, `--dn4` and `--*-mem-mb` then do not apply. Zero-on-allocate off is a measuring
    configuration only.
13. **The volume is split** so that every first write meets a cluster nobody wrote: the fill (the
    first sequential write) covers the volume's first half, the first writes at QD 1 and at QD 32
    a quarter each, and each repetition of a sized point has its own part of its region; an
    unmeasured write of the second half follows the fill, and the sequential and random points
    then run over the whole volume, every cluster of which holds data.
14. **replace_leg's fill levels are the volume's** (before any write; when the first writes have put
    a write into every cluster of the volume's second half, before the fill of its first half; after
    the whole volume is written: rows "fill 0 %", "fill 50 %", "fill 100 %",
    `matrix.replace_steps`); the note gives the slice store's share, which is half as much when the
    volume is half the data mirror (both layouts). "Fill 50 %" comes before the fill of the first
    half: after it the whole volume holds data, and the copy would be the same as at "fill 100 %".
    Each level's replace (onto the layout's rebuild target, dn4) is followed by a move of the leg
    back onto the DN it came from (dn2), untimed (samples.json: the row's copy, `back`), so that
    `dnv_base`'s points between the levels run on dn1 and dn2, the DNs every one-switch variant runs
    on, not on a replace target, another DN process and drive (on the lane dn3 and dn4 share CPU 6).
    `--plan` counts the move back as one more replace per level.
15. **Each snapshot measurement has a snapshot of its own**, deleted after it (the QD 1 writer's
    pause, the random-write rate per second after it, the sequential overwrite after it), so that
    the copies of three snapshots never fill the store.
16. **The rebuilding rows** give the host's IOPS in the first `runtime_s` of the copy (random
    writes while the copy runs unlimited, random reads while it runs at `timing.rebuild_cap_mib_s`),
    noted when the copy ended earlier; stock raid1's rebuild re-adds its removed leg (a full copy,
    as onto a new leg: it keeps no bitmap) rather than a new leg on another DN.
17. **x_resync's all-ones bitmap** (a full compare) is not built: the CN agent answers a mirror's
    start with the token-0 bitmap of the used clusters only; its rows say so.
18. **x_unclean** takes the store's dirty load from a takeover of the same cntlr with the lab's
    steps (kill -9, start, promote, converge), on pools of `sizes.slice_gib_unclean` (2 GiB on the
    lane, so that one fits a 4 GiB DN image; 1 GiB on `tiny-2cpu.json`); `unclean_load.py` stays its
    own suite. It sets the World's metadata ratio for each of its pools itself (10, 25, 100),
    whatever the lab's default (item 85).
19. **The power cut** (`sysrq-b`) is not a case of the kit: the reboot ends the kit's own process;
    it is a procedure of the AWS session.
20. **Repetitions:** a headline case repeats each point `timing.reps` times back to back (a sized
    point on its own part of its region each time); `--repeat K` repeats whole cases interleaved
    (A B C, A B C), and the table folds both.
21. **spdk_nvme_perf's percentiles** on several cores (QD 128) are the largest per-core value. The
    CPU of a timed point is sampled over a window inside its measured runtime: after a start-up
    allowance (fio 0.5 s, spdk_nvme_perf 2 s) and the ramp, ending that allowance (at most half
    the runtime) before the runtime does; its IO count is the IOPS times the window. A point that
    runs across an event (a snapshot, a rebuild, a failover) is sampled over its whole run: a
    watcher thread, with RPC clients of its own, takes the closing sample when fio exits.
22. **The lab's host process** (its SPDK host and journaled loads) is not started by the kit: the
    failover pause is the kernel host's (fio's longest QD 1 write); spdk_nvme_perf is the
    userspace host.
23. **The case `stock_forklvol`** (stack 2b) is in every matrix but the smoke.
24. **The perf suite needs `--matrix`** through `scripts/vm-run.sh` (one recorded case list per
    matrix, `PERF_CASES`); the layout files are JSON, which has no comment: their license is their
    first key, `"spdx"`.
25. **`aws-reduced` takes one repetition of every point**, the headline cases too: on the AWS
    template the kit's estimate (`--plan`) puts it at about 6.1 h (the moves back of working
    choice 14 and the raw case's adapter rows of working choice 54 included), against about 9.1 h
    for `aws-full`; three repetitions of the headline cases would put it at about 8.8 h, within half
    an hour of `aws-full`. A spread then comes from a second run or `--repeat`. `x_failover` keeps
    its repetitions (working choice 50). The printer's measured run is `aws-reduced`, every case,
    each point once, 9 h planned, hard stop 10 h ([aws/README.md](aws/README.md), section 10).
26. **The drives are preconditioned for the floors' reads** (`devices.precondition`): `none`
    leaves the drive as it is, and the read floors are `n/a`; `range` writes the range the fio
    floor reads first; `full` also writes the whole namespace of the raw case's drive once
    (spdk_nvme_perf `-w write -d 100%` over PCIe), because spdk_nvme_perf takes no range. The AWS
    template says `full` (by estimate about half an hour on a 3.75 TB drive at about 2 GB/s).
27. **The kernel driver's device floor of a `pcie` drive is the kernel case's** (fio on the drive's
    kernel device, its range written first), not the raw case's: the kernel phase has the drives
    on the kernel driver, the raw case runs in the SPDK phase.
28. **The raw stack exports a split of its disk** of `sizes.volume_gib` (`bdev_split_create`), not
    the whole drive, so that its fio and spdk_nvme_perf rows cover the same range, written by its
    fill before anything reads it.
29. **The drives' counters** (`bdev_get_iostat` of the DN disks, `/proc/diskstats` of the kernel
    stack's drives) are taken around every fio and spdk_nvme_perf point, not around the points
    that run across an event, and a point fails when its drives read less than half the bytes the
    host read, or wrote less than half of one copy of what it wrote.
30. **md's resync speed** in the kernel case: "rate unlimited" sets the array's own
    `sync_speed_min` and `sync_speed_max` to 100 GB/s (no throttle, no yield to host IO; the
    defaults would cap it at `speed_limit_max` and yield above `speed_limit_min`), "rate capped"
    both to the cap; the md check runs at md's defaults again (`system`).
31. **The per-core sweep** runs 4 and 8 fio jobs of 32 (QD 128 and 256); a point whose fio CPUs
    were above 90 % busy over its window is noted `host-bound`.
32. **A CPU sample is owed**: a point fails when an SPDK process of its stack did not answer
    `framework_get_reactors`, or when the primary CN's busy share is missing, except across a
    failover (its processes restart); a point across an event also fails when its watcher has not
    taken the closing sample 300 s after fio's exit (no CPU window of fio's run).
33. **x_unclean's row owes one "Performing recovery on blobstore" line** in the primary's log
    since its restart, as `unclean_load.py` checks, or the row is a problem. The log is read from
    just before the restart (the same file across it), the load must have run the batched scan to
    its end, and the store must have the metadata pages the case's ratio gives (item 83).
34. **The AWS SPDK phase runs with the layout its kernel phase saved** (`--save-resolved`): drives
    bound to vfio-pci leave the kernel's lists, so a `select` cannot be resolved then.
35. **The kernel stack's teardown** tries a failed removal again after `udevadm settle`
    (`dmsetup remove --retry`, up to 4 tries), keeps its progress in the registry, tries every
    undo of a step that failed part-way, zeroes an md member's superblock in the undo of the step
    that made it a member, and takes a rebuilt leg out of its array only while it is a member.
36. **The kernel host's queues: fio's CPUs one per hardware queue of each connection** (option (b),
    the kit picks fio's CPUs one per queue group, over (a), below; "On the lane", above): fio's CPUs
    are where the kit puts them, one in each queue group of the kernel host, counted by physical
    core (decision row 35). The kernel host connects with `--nr-io-queues=len(fio.cpus)`; blk-mq
    maps the box's CPUs onto those queues in groups (by NUMA node, then runs of cores with their
    sibling threads), so the layout's fio CPUs can share one queue (the lane's 1 and 3 do: one
    NVMe/TCP connection, one poll group of the CN, 127 requests, so that a QD 256 point would queue
    in the host and the CN core sweep could not show a second core), and a point of 4 jobs x 32 runs
    on 4 host CPUs and 4 queues only when each fio job has a CPU and a queue of its own. After each
    connect the kit reads the head's groups (its own, or its paths' under native multipath; with
    several paths, as in `x_failover`, every path must have the same groups, numbered as the first
    path numbers them), once they show: the kernel registers a multipath head, with its size, before
    it links the head's `multipath/<path>`, so the connect waits up to 10 s for every path's queues
    (`stacks/common.py` `wait_queues`: a head read right after the connect can show no queue yet),
    and picks fio's CPUs for that connection ([dnvperf/queues.py](dnvperf/queues.py)): the layout's
    fio CPUs first, one per queue; each queue left without one takes, lowest CPU id first, a CPU
    that no process of the layout (the CN core sweep's included) and not spdk_nvme_perf uses, else
    one that only spdk_nvme_perf uses (it never runs while fio does), else, only under the lane
    checks (working choice 57) and while the lab's host process does not run (the kit never starts
    it, working choice 22), one that only the host process (and spdk_nvme_perf) uses. fio never
    takes a CN's or a DN's CPU (the CN core sweep's included), the layout's own fio CPUs included
    (on the lane 1, the sweep's second core, gives its place to 7), nor CPU 0 unless the layout
    names it for fio. Under the full checks (by default a layout whose numbers are reported;
    `aws-rehearsal.json`'s too) the unit is the physical core (lscpu): a CPU counts as used when a
    thread of its core is, CPU 0's core is left alone and two of fio's CPUs never share a core, as
    `layout.resolve` gives each process whole cores, and a machine whose topology cannot be read is
    refused. Option (b)'s rule as such counts CPUs; the physical core is the kit's unit, which
    decision row 35 states. For it, `layout.resolve` places fio's `auto` CPUs first, one free
    physical core in each CPU group the kernel host's queues will have (`layout.blk_mq_groups`
    simulates the kernel's `group_cpus_evenly` over lscpu's rows: per NUMA node, runs of cores with
    their sibling threads; the lane's 0-3 and 4-7), kept from every other process, the cores off the
    drives' node first in the layout's order. With that the AWS template is not refused on boxes
    shaped like an i4i.metal or an i3en.metal in any placement of the four drives (unit tests); the
    groups the box gives are still read at every connect and the choice made there. Under the lane
    checks each CPU counts alone (by physical core the lane would have no CPU for queue 1, 7 being
    the sibling of the DNs' 6; on the lane fio on 7 shares a core with the dn3 and dn4 reactors, and
    on 3 with CN B's). The cost of (b): the groups are per NUMA node, so one CPU per queue puts fio
    on every node the groups span, the drives' and the CNs' included (so does `layout.resolve`'s
    placement of fio's `auto` CPUs, the drives' node's last in the layout's order); (a) keeps fio on
    the layout's CPUs. fio's jobs take the picked CPUs in order, the layout's own first: a point of
    j jobs runs on the first j (`workloads.job_cpus`; a one-job point on the layout's first fio CPU
    when that kept its queue), and the busy share of fio's CPUs is over those; spdk_nvme_perf's
    points have no figures of fio's CPUs (one of the CPUs picked for fio may be spdk_nvme_perf's).
    Every fio run on that connection (the points, the fills, the loads across an event, the verify)
    uses the picked CPUs; the device floors, which are no NVMe/TCP connection and run one job, keep
    the layout's. Each head in samples.json ("head", and "heads" of the extended cases) records
    `fio` (the layout's CPUs, the picked ones and why each, the queue groups and which path numbers
    them, any problem and its kind), `fio_queues` (the picked CPUs' queues) and `layout_fio_queues`;
    the case's log and the table's header say the same. A head of several paths (`x_failover`,
    `x_resync`) records each path's IO scheduler and request count (`path_queue`), and as its own
    the value every path has (the head of a native multipath namespace has neither). A queue that
    gets no CPU leaves the layout's CPU in its slot, which then shares a queue or is one fio may not
    take: a problem of the case (it fails), and under the full checks a refusal before any point on
    that connection (the device floors run before it): the rows of the case not recorded yet say
    `n/a: refused: ...` with what was wrong (fio's CPUs would share a queue, may share one as the
    groups were not read, would include a CPU fio may not take, or were not checked by physical
    core), except those with a reason of their own (what the stack cannot do, `n/a: needs M<k>`);
    the message names the queue groups, why no CPU of an empty group could be taken, and what the
    owner can change. A point also needs as many fio CPUs, so queues, as it has jobs: a layout with
    the full checks is refused before the run when it has fewer than a point of the run's cases (8
    with the per-core sweep's QD 256; `queues.jobs_problem`). The lane, with the lane checks, has 2:
    QD 128 puts 2 jobs on each queue and QD 256 puts 4 (128 IOs on a queue of 127 requests). On the
    lane: fio on 3 and 7. On the AWS box the groups are read at the kernel phase's smoke, the
    session's first connect ([aws/README.md](aws/README.md), section 7); a refusal there is a stop.
    The alternative not taken: (a) the host opens a queue per CPU of the box (each fio CPU then on a
    queue of its own whatever the layout, on the CPUs the layout gives fio; the target places the
    connections on its poll groups in turn), which needs no choice of CPUs but opens as many
    NVMe/TCP connections as the box has CPUs.
37. **The dnv stack starts as the lab's failover, leg-operation and snapshot cases do**
    (`failover.start_world`'s steps: the CNs with `dup_host_policy` `restrict_per_listener`, read
    back; the timer rule against the kernel host's IO timeout, which the kit's kernel host, made
    before the processes as `flows_m5.setup` makes it, reads), in every dnv case, not only those
    that run a failover, leg-operation or snapshot flow, so that the dnv cases differ only in
    their switch; without the lab's host process (working choice 22). The policy plays no part in
    a point (it is checked at a connect only). When the lab lacks the failover capability the
    stack starts with `flows.start_world` alone.
38. **The degraded mirror's leg is failed by RPC and held** (`legflows.fail_leg`, how `rpc`, as the
    forced-start cases fail one), not by an injected error or a killed DN: every converge re-adds an
    out leg it can reach, and the hold keeps the leg out while the points run; `legflows.readd`
    releases it and waits for its catch-up, up to the kit's hour (the lab's bound, 180 s, is its
    small mirrors': the degraded points' writes may leave up to the whole volume to catch up).
39. **A replace's new leg is prefilled as the lab's are** (`legflows.replace_leg`'s default: the
    dnvtest pattern over the side's superblock slots and the first 16 blocks of each region): a new
    side over an earlier side's blocks (a later replace back onto a DN, or a reused drive on AWS)
    can hold a valid superblock, which `dnv_mirror_replace_leg` refuses (`-EEXIST`) unless the call
    passes `wipe`. The CN agent passes `wipe` on every replace (decision row 133), so the
    prefill, which writes over the superblock slots as well, only keeps the kit's replace the one
    its AWS figures were measured with. The prefill, the new side's provisioning and the converge
    rounds are not the copy's: its seconds run from the agent's `dnv_mirror_replace_leg` to the new leg healthy (the
    kit's mirror watch, 100 ms polls; `op_s` has the whole operation). The replace takes the last DN
    of the layout that holds no leg of the group: dn4, the layouts' rebuild target; since
    replace_leg's levels move the leg back (working choice 14) each of them and the first rebuilding
    copy go to dn4, the capped copy to whichever DN the first left free (dn3). A rebuilding row's
    load starts at the lab's first poll that sees the new leg filling, at most one converge round
    after the copy started (samples.json's copy has it: `load_after_s`). A replace is waited for up
    to 3600 s, the kit's bound of a resync, not the lab's 180 s of an unlimited copy: the agent's
    `dnv_mirror_replace_leg` has no deadline (`deadline_s` 0), so the mirror never drops a new leg
    whose copy goes on, however long it takes.
40. **x_resync takes over by CN B** (kill -9 of CN A under writes, CN B starts the mirrors unclean):
    the lab's `failover.takeover` to the first standby, as x_failover's takeover runs it (the out
    legs re-added, the resync waited for, the failover cases' checks of the load, the killed CN back
    as a standby, the host's paths as the roles want: working choice 41), at each fill level; the
    second level's takeover goes back to the CN that came back. The takeover goes on under the
    host's writes, so the kernel host connects through both CNs, as in x_failover (one path, to the
    primary alone, would leave the writes no path), and the case needs a second CN (working choice
    43). Its resync is timed from the new primary's first `dnv_mirror_start` (its agent's RPC
    record) to every mirror in sync at the new term (no resync, every leg healthy and not filling: a
    re-add the start led to counts), by the kit's mirror watch on the new primary, since it can end
    inside the takeover's own lease wait. The seconds from the kill and the takeover's own (the kill
    to ANA optimized) go with the row; the takeover's checks that do not hold are its problems.
41. **x_failover runs the lab's handover and takeover as `flows_m5` does**, to the first standby:
    after a takeover the out legs re-added, the resync waited for (the kit's bound, an hour, not the
    lab's two minutes: a 64 GiB volume the QD 1 writer touched all over may resync longer) and the
    killed CN started again as a standby; after either, the kernel host's paths as the roles want,
    before the next event. The kernel host connects with the lab's `ctrl_loss_tmo`, 600 s
    (`host.CTRL_LOSS_TMO`), after which the kernel deletes the controller of a path that does not
    come back: when the takeover's waits outlast it, the path through the killed CN is gone when the
    CN is back, so the kit connects every path that is gone again, as at the start, before it waits
    for the ANA states (samples.json: `paths_connected_again`), rather than cut its bound to the
    lab's ten minutes. A store marks its super block dirty only at its first metadata write after a
    load, so a takeover after a handover (whose new primary loads the store clean) loads it clean
    unless the primary wrote metadata since: a QD 1 writer over a volume whose clusters were all
    allocated before the handover writes none, and the takeover's new primary then logs no
    "Performing recovery" line. A takeover is to load every store dirty, as part (a) of
    `lab.takeover` does with a fresh-cluster writer across the kill; the kit's writers keep to the
    volume's first half, and before each takeover one cluster of the second half that nobody wrote
    is written (`runner.failover_spans`; samples.json's "fills": `takeover-dirty`), so that the
    takeover's load is the dirty one the check wants. The lab's own checks inside the flows (the
    release's rows, the lease wait from the agent's timeline and from the DNs' confirmations, the
    attaches after the fence) run and fail the case if they do not hold. Of the checks the lab's
    failover cases make after the flow, the kit makes those of the new primary's store load: after a
    handover no "Performing recovery on blobstore" line in its log since the flow's start (a clean
    load, `flows_m5.no_recovery`); after a takeover exactly one per slice (one dirty load of each
    slice store, as part (a) of `lab.takeover` counts them) and nothing made again (no
    `bdev_lvol_create`, `bdev_lvol_create_lvstore` or `dnv_mirror_create` in its agent's writes
    since the takeover's mark). One that does not hold is a problem of the failover's row (the
    case fails; its other rows still run). The others are left out: the release's exact RPC sequence
    and its answers, the starts' answers (`resync.active` false after a handover), the load's
    `lvols_found` against `lvols_opened`, the gate's lease, the DNs' admissions, the identity, the
    metadata image's `bsinspect` (the pool sound is the teardown's, `flows.finish`), and the host
    check (their journaled loads and pause guard): the pause is fio's longest QD 1 write (working
    choice 22). As every case that connects the kernel host, `x_failover` and `x_resync` check the
    pool sound after the bring-up and end with the verify pass (a crc32c write and read back of the
    volume's first `verify_mib`) after their last event, before the teardown, so that a case that
    kills a CN under writes checks the data written through the stack after it. The lab's own checks
    inside the flows read which lease rule held from the new primary's mirrors (a handover skips the
    wait, a takeover waits), and each failover row also holds the checks of item 83: the "Performing
    recovery" lines are counted as above, and each dirty load among them must have run the batched
    scan.
42. **The snapshot rows keep the agent's own figures of each take** (`snapshot_made`: drain,
    window, pause, snapshot and clone ms) beside the host's pause, which stays the row's number.
43. **A layout that cannot give an operation what it needs** gets its rows `n/a` with the reason
    (`x_failover` and `x_resync` on one CN; degraded on a group of one leg; a replace when every
    DN holds a leg of the group), rather than a failed case.
44. **A pool of several slices splits the layout's data over its slices.** `sizes.data_gib` is the
    pool's data at creation, one data mirror of `data_gib / N` per slice (at four slices 512 MiB on
    the lane, 32 GiB on the AWS layout), and the volume (`sizes.volume_gib`) is striped over the
    slices: `dnv_slices4`'s pool and volume hold what the one-slice cases' do, and each slice's lvol
    is a quarter of the volume, half its slice's data mirror, as the one slice's lvol is at one
    slice. Each DN of a leg then holds four metadata and four data sides: on the lane the record's
    sides of 17 and 513 MiB in whole extents of 64 MiB, 4 x (64 + 576) MiB = 2560 MiB of its 4 GiB
    image, on the AWS layout about 130 GiB of each drive. The processes keep the layout's memory:
    the lab's four-slice worlds keep its 1024 MB CNs and 768 MB DNs (24 leg controllers per CN in
    the lab's four-slice worlds: [lab/README.md](../lab/README.md), "Working choices for several
    slices"), and the kit's pool of 2 legs has 16 per CN. The CN agent overlaps the fences, the
    attaches and the slices' steps as in the lab's four-slice worlds (its converge,
    `agent/cnagent/converge.go`).
45. **The first writes over several slices need a stripe unit of whole clusters.** The stripe maps
    volume unit k to slice k mod N at slice offset (k div N) units (the stripe's DESIGN 2.2):
    with the unit a whole number of clusters (`dnv_slices4`: the control plane's `model.FitStripe`
    gives 1 MiB at four slices, the cluster is 1 MiB) each first write, one 4 KiB write at the start of a volume
    cluster, lands at the start of a slice cluster nobody wrote, the slices in turn, and its
    overwrite on the same one. Where the host's other writes land: the fill (the volume's first
    half) is the first half of every slice's lvol, each first-write quarter a quarter of every
    slice's lvol, the verify's first `verify_mib` (64 MiB on the lane) 16 MiB of each slice. A
    case of several slices whose pool's unit is not a whole number of its clusters (4 MiB
    clusters at four slices: unit 1 MiB) is refused at bring-up, the case failing with the
    reason (`extended.stripe_problem`), rather than its first-write rows measuring overwrites; no
    case of the matrices is one.
46. **What else several slices change in the kit:** without the gate the kit's subsystem exports
    the volume's stripe (`flows.volume_bdev`), not one slice's lvol; the fill levels (`usage`,
    replace_leg's note) sum every slice store (`flows.store_states`); a takeover's check wants
    one dirty load per slice (choice 41). The dnv stack's other extended operations (degraded,
    rebuild and replace_leg on data group 0 of slice 0; the snapshot) are run by no case of
    several slices, and the `x_*` cases run one slice.
47. **`--plan`'s time estimate is kept as written** ([open_questions.md](../open_questions.md)
    B22); replace_leg's move back (working choice 14) counts as one more replace per level. It
    times a rebuilding copy as one volume at `timing.est_mib_s` and 30 s, and the md check the
    same way ([dnvperf/matrix.py](dnvperf/matrix.py), `extended_seconds`). A copy can be larger:
    `dnv_base`'s copies the volume and any clusters the snapshot measurements' writes left
    allocated, up to its whole data mirror; stock's copies its whole leg. The code shows six more
    steps it times too short:
    - the capped copies run at `timing.rebuild_cap_mib_s`;
    - the stock stack's degraded step ends with an uncapped full copy of its leg (raid1 keeps no
      bitmap);
    - md's check runs under md's default ceiling;
    - `x_failover` repeats each event `timing.reps` times (3 on the AWS template, in
      `aws-reduced` too: working choice 50), each a writer of three runtimes (180 s), where the
      estimate counts one event per kind;
    - the snapshot measurements' pause writer runs three runtimes (180 s), counted as one point,
      in `stock`, `dnv_base`, `dnv_cluster4m` and `kernel`;
    - `dnv_base`'s degraded re-add ends with the catch-up copy of what the four degraded points
      wrote (on the lane 128 to 211 of the data mirror's 256 regions), which the estimate leaves
      out (stock's equivalent is the full copy above).

    On the AWS layout these add about 0.7 h to both `aws-full` and `aws-reduced` (about 0.4 h
    the first three, about 11 minutes `x_failover`, 5 the pause writers, 1 to 2 the catch-up).
    Against that, the estimate's allowances are generous on the lane, whose cases take about a
    third of it. [aws/README.md](aws/README.md), section 14, gives both sides. The printer does
    not correct the estimate: the rehearsal's own timings replace it in the measured run's time
    checks (the printer's `--case-minutes`).
48. **The lab's checks after each leg operation the kit runs** (`extended.op_problems`, after every
    replace, the moves back included, and the degraded mirror's re-add): the fill through
    `legflows.fill_check` (`oracle.fill_problems`: the copied, compared or caught-up regions against
    the data bitmap's answer and against F3 (the store's used clusters), the new leg's bytes against
    the copy and the survivor's writes, the data bitmap given and not wanted; `hole=False`: the
    kit's volume is not the leg-operation cases' hole layout, whose interior hole the check would
    otherwise want), one converge round (`legflows.converge`: the agents' sweep of what the
    operation left: right after a replace the replaced leg's controller can still be attached, the
    round that completed the replace having swept before the mirror let the leg go, as the
    leg-operation cases' phases converge again before their `op_check`), then the record's legs
    against the mirrors (`legflows.leg_model_problems`) and every node's status against the record
    (`flows.model_problems`). What does not hold is a problem of the replace-leg row, of the
    rebuilding copy's row, or of the case for the re-add. Left out, of the leg-operation cases'
    `op_check`: the raw compare of the legs and their superblock check (they need the pool quiet and
    read every leg whole, 128 GiB a leg on the AWS layout), the gates' counters (no hold since the
    operation's start, nothing queued), the loads' own checks (the kit's loads are fio's). Of the
    checks of the lab's case `lab.snapshot` the kit makes none (the free clusters and metadata pages
    per take, the image's, the take's moves, the legs equal after it): its snapshots are deleted
    after each measurement, and `flows.finish` checks every pool sound and its stores all free at
    the teardown.
49. **Hugepages per NUMA node.** The kernel spreads the box's 2 MiB pool over its nodes, and
    SPDK gives DPDK only `-m`, so a process whose node lacks pages gets them from another node,
    silently (DPDK's `calc_num_pages_per_socket`); `layout.resolve` puts 16384 MB of the AWS
    template's processes on the drives' node, where 9728 pages for the box give each node 4864.
    The setup role `perf` therefore reserves `--hugepages N` on every NUMA node (the marker's
    `hugepages_per_node`, restored per node by the clean step), and the kit checks, before its
    run's first case, each node's free pages against what the layout's processes on it take
    (`layout.node_demand`, each process's memory split over its cores' nodes as DPDK splits it):
    under the full checks (by default a layout whose numbers are reported) a short node stops
    the run, naming the reservation per node; under the lane checks (the lane: one node, numbers
    discarded) it is only recorded. perf.json's meta
    keeps both (`hugepages_numa`). `--enforce-numa` is not used.
50. **`x_failover` repeats each event `timing.reps` times in every matrix** (3 on the AWS
    template: three handovers, three takeovers, each with its fresh cluster written first), not
    `aws-reduced`'s one repetition of working choice 25: a pause is one sample per event, and
    three give a spread. With one, `x_failover` would take about 12 minutes less on the AWS
    layout.
51. **A run's first refusal of fio's CPUs stops its later cases** that connect the kernel host:
    the machine and the layout, so the queue groups, are the same for all of them, and each would
    otherwise still bring its stack up (and `raw` precondition a whole drive) before its own
    refusal. Each later case brings nothing up, its rows say `n/a: refused: ... at case <case>
    of this run ... not run` (or their own reason), and it fails at once; `x_unclean`, which
    connects no host, still runs.
52. **The drive of `unclean_load.py`'s nvme base is in the layout** (`devices.unclean_select`,
    the AWS template's `instance-store:4`, never a DN's drive): the kit's first run on the box
    resolves it (`devices.unclean_traddr` in the saved layout) and checks its LBA format with the
    DNs' drives while it is on the kernel driver, so that a format not in use is found at the
    kernel phase's smoke, not by `measure-unclean` at the session's last step with the drive on
    vfio-pci. A box without such a drive (c6id.metal's four) says so
    (`devices.unclean_note`) and measure-unclean runs without its nvme base.
53. **A store an earlier case left on a drive is deleted before the DNs' first converge**
    (`stacks/common.py`, `Stack.clear_stale_stores`): each case's World has a cluster id of its
    own, the lab's DN never formats over a store of another name, and a drive, unlike an image
    file, keeps what an earlier case (or `unclean_load.py`) made on it. The stock and dnv stacks,
    once their DN processes run and before their first pool, attach each `pcie` DN's drive as
    its converge would (under the adapter with `blk4k`), and delete a store that loads there
    under any name but the DN's own (whatever its name: the layout gives the kit the drive, and
    the DN formats it anyway when nothing loads), logged and reported with the DNs' disks. A
    namespace whose block size the DN's disk does not take (512 under `blk4k`, 4096 without) is
    left as attached, nothing loaded or deleted, so that the DN's converge refuses it in its own
    words (a drive of 4096-byte blocks under `blk4k`: ask the owner) and no store is loaded from
    a base the DN would not take (the kit raises no error of its own there). The controller and
    the adapter the clear attaches stay; the DN's converge finds them and reports them present.
    At a teardown whose checks found every store all free, each drive's own store is deleted
    (`drop_dn_stores`). Neither touches an image or `aio-dev` disk,
    a drive the layout does not give the DN, or a controller of the root drive. The lane's image
    disks never meet the deletion, so the `blk4k` suite's case `kit_stale_store` runs the clear
    against SPDK over a 512-byte image (`clear_store_on`, the part after the attach), and the AWS
    printer's small-instance session runs `dnv_legs1` once more after measure-unclean (`S5c`), so
    that the deletion meets a real store on a drive (measure-unclean's) before a measured session
    relies on it (decision row 61).
54. **The raw case's rows through `dnv_blk4k` are its extended metric `blk4k`** (decision row
    51), not a case of their own: 12 rows (random read and write at QD 1, 32 and 128 of fio and
    of spdk_nvme_perf, variant `blk4k`), one repetition each whatever `timing.reps` says (one
    short set), in the raw case's own DN process after its bare points and their verify (the
    bare export and split replaced by the adapter over the bare bdev and a split of the same
    MiB over it, a subsystem of its own, then a verify of that export), `n/a` on a disk without
    the option, none in the smoke. The drives' counters still read the bare bdev (one IO out
    for one IO in). `--plan` and the AWS printer leave their time out on a layout whose raw disk
    has no option; on the AWS template they add about 15 minutes. Before the adapter goes over
    the bare bdev the raw case waits, up to 10 s, until the bare split's parts have released it
    (`bdev_split_delete` answers before they do). A `pcie` drive that shows 4096-byte blocks
    under `blk4k` is refused with the question to the owner (`layout.ASK_4096`); an image of
    4096-byte blocks the kit made itself keeps the plain refusal (a dropped option, no drive).
55. **`unclean_load.py --nvme-blk4k`** puts its nvme base through the adapter (namespace,
    `dnv_blk4k`, split, store), made again after each restart; its table still names the base
    `nvme`; a namespace of 4096-byte blocks with the option fails that configuration (decision
    row 50), and the measurement's other configurations go on. The option without
    `nvme` in `--bases` is refused (exit 2), as an option that would do nothing; the AWS printer's
    line for a box without the drive says to drop it with `--nvme-traddr`.
56. **The disk option is named `blk4k`** (after the adapter `dnv_blk4k` of decision row 50): a
    layout's disk `"blk4k": true` (with `"block_size": 512` on an image disk), the lab's SyncupDn
    `disk.blk4k`, `devices.unclean_blk4k` for measure-unclean's drive, `--nvme-blk4k` of
    `unclean_load.py`, the raw case's variant `blk4k`. It is taken by `aio-file` and `pcie` disks
    only; on an `aio-dev` disk, or over a disk of 4096-byte blocks, it is refused.
57. **The layout key `checks`** separates which checks a run makes from whether its numbers may be
    quoted (the rehearsal makes every check of the measured run and discards its numbers). `full`:
    fio's CPUs chosen and checked by physical core and a problem refused, each NUMA node's hugepages
    checked before anything starts, a fio CPU per job of the matrix's points; `lane`: each CPU
    counts alone and a problem fails the case, the hugepages only recorded, the job count not
    checked. By default `full` where the numbers are reported and `lane` where they are discarded;
    `lane` with `numbers: "report"` is refused. Where a `numbers` value is passed in its place,
    `queues` reads `report` as `full` and `discard` as `lane`.
58. **The governor** (decision row 48): the layout key `cpufreq.governor`
    (`"performance"`, or absent: recorded only). It is applied at the run's start, before the
    resolution: every online CPU set and read back; the driver, the governor and the
    energy-performance preference (EPP) of each CPU recorded before and after, in the table's
    header and `perf.json`'s meta. The EPP is never written (intel_pstate sets its own with the
    governor, which the "after" record shows), nothing else about power, idle states or
    interrupts is changed, and nothing is set back at the end. A CPU with frequency control that
    does not end on the governor refuses every case of the run; a CPU without it, among CPUs that
    have it, is reported and not a failure; a machine with none (a virtual instance, WSL2) is
    recorded as such and runs. The kit does not record the interrupt placement; the AWS facts
    collector records the NVMe interrupts and their affinity.
59. **`run_perf.py --resolve-only`** resolves and checks a layout on the machine and starts
    nothing; `--save-resolved` is optional with it; it records the governor's state and does not
    set it (that is a run's first step). **`--hand-over`** reads a saved layout, needs neither
    root nor the marker, and prints the PCI addresses on one line (empty output and exit 2 on a
    refusal), so that the AWS printer can hand exactly that list to `setup.sh`.
60. **Drives go to SPDK by whole IOMMU groups**: the groups are recorded only for the drives that
    are handed over (`devices.iommu_groups`); an "instance-store drive" is an NVMe controller (class
    0x0108) with the drive's own model string; a group that also holds the root drive's controller
    or any other device is refused. A PCI bridge (class 0x0604: a root port or switch port without
    ACS shares its drive's group) is allowed in a drive's group (decision row 58): it is not handed
    over, so it stays on its own driver (`setup.sh` binds only the listed addresses), and vfio-pci
    takes such a group (a bridge is exempt from its viability rule). The group check also runs at
    the resolution; `--hand-over` refuses groups that changed since the resolution, and a root drive
    it cannot resolve. On a machine without IOMMU groups nothing changes (`uio_pci_generic`). **Two
    DNs' drives in one group**: VFIO lets one process open a group, the bundled DPDK opens
    `/dev/vfio/<group>` itself in each primary process, and each DN is its own SPDK process allowed
    only its own drive, all of them running at once in every case but `raw`; so the second DN of a
    group could not attach its drive (EBUSY). **The selection is group-aware** (decision row 57):
    `instance-store:<i>`, for the DNs' `select` and `devices.unclean_select` alike, is the i-th
    candidate drive in an order that groups the candidates by IOMMU group (a drive without one is a
    group of its own), puts the groups in the order of their lowest PCI address and each group's
    drives in PCI address order, and takes the first drive of each group, then the second of each,
    and so on (`layout.select_drives`). The groups are read at the resolution, on the machine, while
    the drives are on the kernel driver (`layout.read_iommu_group`, the reader `Run.resolve` passes
    to `layout.resolve`); a saved layout, its drives named, is not selected again. Without IOMMU
    groups, or with one drive per group, the order is PCI address order, as on the lane and the
    small instance. On a box of four two-function drives whose functions share a group, dn1 to dn4
    take a group each and drive 4, the unclean drive, dn1's sibling (measure-unclean runs alone).
    The resolution logs each DN's drive with its group and NUMA node. The DNs' cores still follow
    their drive's node and the CNs go on the node most DNs use (the selection prefers no node:
    placement is decision row 35's), so where the devices sit on both nodes, one drive per group may
    put DNs on both nodes where PCI address order would keep them on one. The guard against a shared
    group is the safety net: `layout.shared_groups` lists the groups that still hold the drives of two DNs (a drive counts
    when it is recorded with the group or listed among its members; the unclean drive is not
    counted, since measure-unclean runs alone): with the selection, a select past the number of the
    machine's IOMMU groups, which for DNs that select `instance-store:0` to N-1 (every AWS layout)
    is a machine whose drives are in fewer groups than the N `pcie` DNs.
    `layout.shared_group_problem` words the refusal: the groups with their DNs and drives, why, and
    the cause: for such DNs that the machine has fewer groups than the layout's `pcie` DNs, named;
    for other selects the selects that reach past the groups (in each shared group every DN but the
    one of the lowest select); for a DN whose drive the layout names by `traddr`, that the kit takes
    such a drive whatever its group. Then, on a billing box: collect, terminate, ask.
    `layout.hand_over` refuses it (its `at_once`, by default true), so `--hand-over` exits 2;
    `Run.resolve` passes `at_once` false and logs `WARNING: layout <name>: ...` once, so that the
    resolution stands and the kernel phase runs; `Run.resolve(spdk=True)`, which `run_case` asks for
    every case whose stack is not the kernel's (`raw` too, the simpler rule, though it starts only
    dn1), raises the refusal on every call.
61. **The root drive is found through the system**: the device number of `/`
    in `/sys/dev/block`, down through partitions, device-mapper and md to the NVMe namespaces;
    when `/` has no device number of its own (btrfs), from its mount source. Drive selection is
    refused only when the root cannot be resolved, the machine has NVMe controllers and the layout
    picks drives by `select`.
62. **The LBA rule under `blk4k`:** a drive that offers a format of 4096-byte blocks without
    metadata stops the run with the question to the owner whether that format is in use or not
    (decision row 50); a drive with a 512-byte format without metadata that is not in use is
    refused (the kit formats nothing); the drive of measure-unclean's nvme base is checked the
    same way under `devices.unclean_blk4k`. The refusal of a 512-byte disk without the option
    names the option.
63. **The kernel stack's `full` mode is refused on image disks** (it needs drives): the layout
    check names the DNs. `smoke` (loop devices over files) needs no drive.
64. **The preflight** fails a layout's governor that the CPUs' frequency driver does not offer
    and only warns on a machine without frequency control; with the kernel stack it fails a WSL2
    kernel, a marker without the role `perf`, and for `smoke` a machine without loop devices
    (the kit refuses the first two at the bring-up anyway); with a disk under `blk4k` it fails a
    stage whose `dnv_tgt` does not carry the adapter, found by the RPC name `dnv_blk4k_create` in
    the binary (no stage given: a warning).
65. **The setup role `perf` installs the kernel's extra-modules package** when any of the kernel
    stack's modules (`nvmet`, `nvmet_tcp`, `nvme_tcp`, `raid1`, `dm_thin_pool`) is missing, not
    only `nvmet_tcp`; a unit test ties the list to the kernel stack's.
66. **The DNs' disks are checked after every bring-up** (`common.dn_disk_check`,
    `runner.check_dn_disks`): under `blk4k` each DN's store must sit on a `dnv_blk4k` of
    4096-byte blocks whose base is exactly the DN's disk bdev (`names.disk_bdev`, with `n1` for a
    `pcie` disk), of 512-byte blocks, read from `bdev_get_bdevs` (`driver_specific.dnv_blk4k`
    and its `base`); without it, on the disk bdev itself, of 4096-byte blocks, with no adapter.
    A mismatch stops the case at once, before any point, rather than a problem recorded while the
    points still run (on the box this saves the case's time). `x_unclean`, whose start makes no
    store, is checked after its first pool. samples.json records `dn_disks`.
67. **The raw case's bdev has the layout disk's block size** (512 under `blk4k`) and its bare rows
    run on it (decision row 51); for a `pcie` disk with no recorded LBA format the expected size is
    512 with `blk4k` and 4096 without, and any other stops the case.
68. **The plan printer's sessions** ([aws/aws_plan.py](aws/aws_plan.py); the runbook,
    [aws/README.md](aws/README.md), says what each prints): only i4i.2xlarge for a small session and
    only i4i.metal for the box, us-east-1 only; `--price-per-hour` required in every mode, a small
    instance at most $1 an hour with a hard stop of at most 6 h (default 3 h planned, 4 h hard
    stop), a box's hard stop refused when its cost would pass the go's cap ($40, $112); `--matrix`
    only `aws-reduced` or `aws-full`, in the measured mode only; the setup role's hugepages the most
    the session's layouts take; each time check applies both the 30-minutes rule and the planned
    end; measure-unclean's minutes are estimated at 18 (10 with `--quick`); `--case-minutes` also
    takes `smoke.<case>` and `measure-unclean`, and refuses an unknown key; `--image-id` required
    for every printout that launches, the box's and a small one with S1 (one Ubuntu image for every
    session), and the SSM parameter read only with `--image-from-ssm` (a small session with S1: the
    first session, or a new image once the recorded one can no longer be launched); `--spent` (this
    go's earlier sessions) and `--spent-total` (every earlier session), two options because go A's
    $10 and the $200 ceiling are two sums: a small session refused past $10 at its last stop (the
    hard stop, with S7 the watchdog's 10 minutes after it), a box session refused any `--spent`
    above 0 (its go pays for one launch), any session refused past $200, and a `--spent-total` below
    `--spent` refused; without them the header says the limit was not checked; with S7 and a 6 h
    hard stop the watchdog acts at 6 h 10 min, which is not refused; the cost figures to the cent.
    `--runs` (rehearsal mode only) prints the measured run's runs named, at real size on the
    measured layout, after the setup, K0 and the hand-over, and nothing else; the header says so,
    and go B's limits apply.
69. **The printer's guard rails, as written:** a second stop in the user data, the timer
    `dnv-perf-poweroff.timer` at the deadline (`OnCalendar`, `Persistent=true`), beside the
    scheduled shutdown; the timer check a script written once into the run's folder (it works across
    shells; `cloud-init`'s "recoverable errors" fail it; an ssh failure is "unreachable", not a
    fail); values in `resources.env` single-quoted; the watchdog a script of its own in the run's
    folder (`watchdog.sh`), started with `setsid nohup` and checked by its arguments holding the
    instance id, that reads the wall clock every 30 s (not one long sleep) and from `$WATCHDOG_AT`
    on (the deadline, or with S7 10 minutes after it) calls `terminate-instances` every 30 s until
    AWS answers shutting-down or terminated, giving up only on `InvalidInstanceID.NotFound`, one
    line per attempt in `watchdog.log`; the user data checked against the deadline before the
    launch; the first login and S6's login tried 40 times 15 s apart, with `ConnectTimeout=15` (the
    kit's own value), and said to have succeeded or not; the build host's clock checked against
    AWS's (the `Date` header of the address service's answer) at the end of step 1, before the
    deadline is computed, and against the machine's at the first login and first in a printout
    without S1 (60 s at most each), not after every run, no answer being a retry (`CLOCK UNCHECKED`,
    `CLOCK UNREACHABLE`) and a skew a STOP that says which way the clock is off; in both box modes
    the note on fio's CPUs before K0 and a `STOP RULE` line after it (any refusal from K0 on:
    collect, terminate, ask); the rehearsal's two hand-over lists recorded in `resources.env`; the
    launch loop moves to the next zone on `InsufficientInstanceCapacity` only, each zone with a
    client token that holds the deadline; the credentials' check prints only their expiry (not `aws
    configure list`); S7 reads AWS's state every 10 s from 2 minutes before the deadline until a
    read that starts 5 minutes after it or later, each call cut at 5 s, and the stop lies between
    the last read that found the instance up and the first that found it shutting down or terminated
    (the reading line needs `DEADLINE` and `IID`, and records its own result in `resources.env`,
    which the check reads again, waiting without that record until 330 s after the deadline); S7
    passes only when that bracket lies wholly between 60 s (the clocks' allowance) before the
    deadline and 5 minutes after it, the instance is terminated or shutting down with the reason
    `Client.InstanceInitiatedShutdown`, and no attempt in `watchdog.log` found it pending, running,
    stopping or stopped; found shutting down or terminated earlier, or still up at or after the
    window's end, is a FAIL, and a bracket across an edge of the window, or no read that found the
    instance up before its stop, is UNTIMED, not a pass; `TERMINATED_AT` is the first read that
    found it shutting down or terminated; S7 printed without S1 moves the running watchdog to the
    deadline plus 10 minutes rather than refusing, so that a small session can be split; the Cost
    Explorer query by the session's days and service (the `Run` tag is not an active cost allocation
    tag). A skew at the box's first login is a stop: collect, terminate, ask.
70. **The drive-sanity check** ([aws/drive_sanity.py](aws/drive_sanity.py)):
    `devices.documented_iops` must hold positive whole numbers; the check counts the raw case's
    bare rows only (case `raw`, no variant: fio, spdk_nvme_perf and the device floors), the best
    of each family against half of its figure, and prints the adapter's rows for information.
    In the rehearsal it is not a stop.
71. **The facts collector** ([aws/facts.sh](aws/facts.sh)): the trim test runs on
    the first instance-store namespace only, through the `BLKDISCARD` ioctl, and leaves its MiB
    discarded; the packages tied to the kernel release (every installed package whose name holds
    `uname -r`) are fetched with `apt-get download` and kept in the run's folder as a tar.
72. **The ladder's layouts:** `aws-small.json` is the lane's processes, cores, sizes and timing on
    image disks, except dn2's CPU and fio's (dn2 on 4 beside dn1, fio on 3 and 5: the small
    instance's kernel host groups its two queues by physical core, 0-1,4-5 and 2-3,6-7, where the
    lane's are 0-3 and 4-7, and the lane's CPUs would leave fio none in the first group; the layout
    test runs `queues.choose` on both groupings), the kernel stack `smoke`, the lane checks;
    `aws-small-drive.json` one DN on the drive under `blk4k`, one CN and the host process (fio on
    CPUs apart from them), a 4 GiB volume on 8 GiB of data, no preconditioning (`range` changes
    nothing for a `pcie` drive's floor), its default matrix `lane`, run `--only raw,dnv_legs1`;
    `aws-rehearsal.json` keeps `aws-stage-a.json`'s processes, memory, drives, full kernel stack and
    full checks, writes the fio floor's range (`range`), points of 1 s + 5 s, the CN core sweep at 1
    and 8 cores, the drive's documented IOPS. On `aws-small.json`'s image disks the floor rows of
    the raw and kernel cases keep the lane's label, `n/a: lane (no drive: the DN disk is an image
    file)` (`stacks/raw.py`, `stacks/kstack.py`): the reason holds there, though the machine is not
    the lane.
73. **The rehearsal's pass 2 runs every case of `aws-reduced` but the kernel's** (17 cases,
    `raw`, `stock` and `dnv_base` again among them, at small sizes), in the measured run's runs
    and order: every case once at small sizes. The kit estimates pass 2 at about 72 minutes and
    the session at about 2.9 h. The rehearsal's measure-unclean runs after pass 2, last, on the
    measured layout's unclean drive; its drive-sanity figures come from pass 2's `raw`. The
    printer's mode `rehearsal` plans the session at 3 h, its hard stop at 3.5 h and its cap at
    $40, which leaves measure-unclean about 23 minutes of slack by the kit's estimates
    ([aws/README.md](aws/README.md), section 9).
74. **The small instance's sessions** run measure-unclean (`--quick --bases nvme,malloc
    --nvme-blk4k`) on the DN's drive (the small instance has one drive), `raw` and `dnv_legs1`
    twice (`--repeat 2`), and one more `dnv_legs1` after measure-unclean (S5c, about 3 minutes)
    so that the stale-store clear of item 53 meets a real store on a drive. That clear is also a
    condition of the small instance's pass list ([aws/README.md](aws/README.md), section 8).
75. **The stock raid's superblock is cleared off its legs at teardown** (`stacks/stock.py`):
    stock raid1 is made with a superblock, which sits on each leg, and on a real drive it outlives
    the case: the next case's DN store and sides land at the same place, and SPDK refuses a new raid
    over a superblock of another ("File exists"). Image disks do not keep it: the lane's and the
    small instance's stock cases run on image files made fresh for each World (the small
    instance's drive layout runs raw and dnv_legs1 only). The teardown deletes the raid with
    `clear_sb` (SPDK's own option), in a step of its own so that it runs after an earlier step
    failed; that clears the superblock on every leg in the raid. A leg out of the raid at that
    moment (a case that failed while degraded), a clear that failed (SPDK only logs it) or a CN that
    died leaves one behind, and no later bring-up can clear it: SPDK's examine assembles a raid only
    from bdevs whose uuids its superblock lists, and each case's legs have new ones (their NGUIDs
    come from the World's cluster id). The next stock-type case whose legs land at the same place
    (stock_forklvol right after stock, the next bring-up in x_cores_stock's sweep) is then refused
    at its raid; a later one can come up if a case in between wrote over the leg's first block.
    Clearing a leg's first block before every create would cover those paths too; it is not done
    (decision row 66; [open_questions.md](../open_questions.md) B20).
76. **`scripts/vm-setup.sh --hugepages-exact N`** (the setup's flag of decision row 143): N a
    positive number, refused together with `--hugepages`; it sends `scripts/vm/setup.sh --hugepages
    N --exact`. Exact means both ways: the pool is set to N, a larger one lowered too (pages a
    running process holds go back when it ends, and the setup warns of those left); with `--perf`
    each NUMA node's pool is set to N exactly and the box's, their sum, only raised. The marker gets
    a key, `hugepages_exact=1` (0 without the flag), and the clean step of every run then brings the
    pool back to N, up or down; a marker without the key keeps the rule of `--hugepages`, raised
    only. `--hugepages` means what it does without the flag (the AWS printer's commands use it;
    `tests/unit/test_aws_plan.py` pins them). The pool logic of `setup.sh` and of `clean.sh` is one
    helper each (`hp_pool`, `hp_restore`) for a node's pool and the box's, so that the unit tests
    run it over files that stand for sysfs and the marker (`tests/unit/test_small_machine.py`); one
    message names its pool ("the kernel gave only N hugepages on nodeX"). The flag's tests run
    `vm-setup.sh`'s dry run from a copy of `scripts/` with no `local.env` beside it, so that a
    developer's own `local.env` (which may name a second VM for the mirror suites) does not change
    what they see.
77. **The layout's machine entry** (decision row 143): exactly the keys `cpus` (vCPUs) and
    `mem_mib` (MemTotal in MiB), each a positive whole number (a boolean or a float is refused);
    `null` counts as absent; refused whenever `numbers` is not `discard` (a small machine runs
    functional cases, never a measurement), whatever its values. `problems()`
    (`layout.machine_problems`) does not cross-check it against the layout's cores or hugepages:
    the preflight raises the vCPUs to the layout's highest core anyway (item 78). A run does not
    use the entry; `run_perf.py --plan` prints it (item 80).
78. **The perf preflight under the small-machine allowance** (decision row 143), for the class
    `perf` only, on a layout whose numbers are discarded and whose entry holds two positive whole
    numbers: `need_cpus` is `machine.cpus`, still raised to the layout's highest core + 1;
    `need_mem_kb` is `mem_mib` x 1024 against MemTotal, and a shortfall is still a FAIL; `need_huge`
    is the layout's own page count (every process at once), even below 4096, and its shortfall names
    `--hugepages-exact`. An `ok` line states the allowance; an entry that is there but not taken
    (numbers not `discard`, or not two positive whole numbers) is a `warn` line, and the fixed
    minimums hold. The layout reader (`LAYOUT_PY`) prints the entry's values as JSON, so that a
    string `"2"` or `true` never passes the shell's number pattern. So that the allowance can be
    tested on the build host, the preflight's minimums are four functions, `class_minimums`,
    `read_layout`, `layout_minimums` and `fit_checks` (which takes the machine's figures as
    arguments); the marker line also shows `hugepages_exact`. Every other class, and every layout
    without the entry or whose numbers are reported, keeps the fixed minimums (8 vCPUs, MemTotal of
    15 GiB, 4096 hugepages), which a layout only raises. On a machine of 2 vCPUs, MemTotal 7,831,532
    kB and 1824 hugepages `tiny-2cpu.json` passes with its entry and fails the vCPU, RAM and
    hugepage checks without it (`tests/unit/test_small_machine.py`, `PreflightAllowance`).
79. **The matrix `failover`** (`x_failover`, `x_unclean` and the hazard case of decision row 142;
    not `x_resync`): `matrix.FAILOVER_CASES` (`x_failover`, `x_unclean`), then
    `matrix.FAILOVER_ONLY` (`x_stale_read`), the cases of this matrix alone. `cases()` leaves
    `FAILOVER_ONLY` out of `lane`, `aws-full` and `aws-reduced` (the smoke has its own list), so
    that their recorded case lists and counts hold no failover-only case; a case joins with its name
    there, its `Case` in `CASES` and the matrix's list in `PERF_CASES` of `scripts/vm-run.sh`, which
    `tests/unit/test_matrix.py` ties together. The cases run as in the lane matrix: no core points,
    their extended metric, each event of `x_failover` `timing.reps` times.
80. **`run_perf.py --plan` names the exact flag**: for a layout with a `machine` entry its hugepage
    line names `scripts/vm-setup.sh --hugepages-exact N`, not `--hugepages N`, which on the small
    machine would reserve the roles' 4096 pages (8 GiB, more than the machine has), and a `machine:`
    line gives the entry's minimums; every other layout's hugepage line names `--hugepages N`. Its
    estimate and its `reps` column count one event of each kind of `x_failover`, which runs
    `timing.reps` of each (item 47; [open_questions.md](../open_questions.md) B22); on
    `tiny-2cpu.json` the estimate, 19 minutes for the matrix, is generous all the same.
81. **`tiny-2cpu.json`'s image disks are 4 GiB.** Its size check ("The machine layout") holds
    only because no case of its matrix grows a pool: each holds one pool at a time, made at the
    kit's sizes (1152 MiB on each leg's DN), and a slice grown to the lab's 4 data groups
    (4416 MiB) would not fit the 4032 MiB, 63 extents of 64 MiB, a DN offers. Its shape is decision row 143's (every CN and DN on one CPU, fio alone on the
    other, two legs on two DNs, image disks, no kernel stack); its note states the check.
82. **`x_stale_read`** (the hazard case of decision row 142; the lab's step is
    `hazard.run_part`, whose own choices [lab/README.md](../lab/README.md) lists):
    - The kit reaches the step through a capability of its own, `hazard` in `extended.CAPS`
      (`dnvlab.hazard`: `part_lease_ms`, `run_part`), labelled `F8`, so that a lab without the
      module reads `n/a: needs F8`; the case needs `failover` and `hazard`.
    - One World for the four parts. Its bring-up (`DnvStack.start_host`) starts the processes,
      the kernel host first (the timer rule reads its IO timeout), and makes no pool and connects
      no host. Each part makes a fresh pool `stale<part>` as the other cases make `p1` and
      deletes it afterwards, so that one pool stands at a time, as in `x_unclean`. For parts 1 and
      1n the World's lease is set to 15 s before the pool is made (`hazard.part_lease_ms`, as
      `x_unclean` sets the ratio); the other parts take the default. Each pool's soundness right
      after it is made goes into the case's `up_problems`, and the DNs' disks are checked after
      the first pool (the bring-up makes no store).
    - The step connects the kernel host to the new primary only, so no head of this case has two
      paths.
    - Block B is the first 4 KiB block of the volume's middle cluster (`runner.stale_read_lba`;
      LBA 131072 on `tiny-2cpu.json`): past the verify pass's first `verify_mib`, away from the
      volume's first and last clusters (a new head's partition and signature probes read there),
      the same in every part, and never written before the part's write, each part's pool being
      fresh.
    - After each part the kit runs a verify pass of the part's volume through the new primary
      (samples.json's head `part<part>`, the verify label `part<part>`), as every case that
      connects the kernel host owes one, then disconnects the host and deletes the pool.
    - The row: metric `stale-read`, variant `part <part>`, its seconds the write's completion
      after the fault, its problems the part's and those of the new primary's dirty loads since
      the part's start: their number (`extended.stale_read_dirty`, `STALE_READ_DIRTY`: one per
      slice store in parts 1, 1n and 3, none in part 2) and the batched-scan check of item 83
      over each. Each part's store is fresh, made by the old primary: `spdk_bs_init` writes
      the superblock not clean and only an unload writes it clean, so parts 1, 1n and 3, whose
      store was never unloaded, each load dirty, and part 2's release unloads it clean first; no
      0 is accepted for part 3 (the clean flag's laziness follows a clean load only, which these
      stores never had).
      perf.json keeps the part's record; every read goes to `<case>/stale_read_part<part>.json`,
      beside samples.json.
    - Part 1n holds only with its violation, and that rests on timing: the old primary's gates
      serve until its lease's expiry, the send of its last successful leg IO plus the 15 s lease
      (at the earliest about 11.25 s after the fence, idle legs being probed every quarter
      lease), so a new primary whose bring-up and write took longer would show no stale read,
      and the part would fail; its record shows why (the write's completion against the old
      primary's last zeros).
      A longer lease for part 1n is [open_questions.md](../open_questions.md) A5.
    - `--plan` counts 150 s a part (the pool, about 40 s with its first bring-up's wait of one
      lease and the margin; the part, about 45 s for part 1, 25 to 35 s for the others; the old
      primary back, the verify and the pool's delete, about 25 s): about 11.5 minutes for the
      case, 19 for the matrix, under `tests/unit/test_layout.py`'s bound of 20 for
      `tiny-2cpu.json`.
83. **A failover row's own problems include four checks of the new primary**: the lease wait,
    the mirrors' starts and timers, the batched scan and the metadata pages, so that a PASS means
    they hold (decision rows 137 to 140; the lab's promotion checks hold parts of the first two
    too, and stop the case when they fail):
    - **The lease wait** (`extended.lease_problems`, pure), over the new primary's
      timeline of the pool (its agent's, by the pool's id) since the fault, from the event of the
      new term on: a handover wants `lease_skipped` and no `lease_waited` before `ana_optimized`,
      which comes no earlier than the last fence confirmation before it; a takeover wants
      `lease_waited` and no `lease_skipped`, and `ana_optimized` no earlier than the pool's lease
      (the record's) and the agent's margin (its `lease_margin_s`, else the lab's 3 s) after that
      confirmation, with the lab's checks' tolerance of 2 ms. Either way a `lease_skipped` must
      come in a fence pass that confirmed every leg: the last `fence_confirmed` before it, with
      `all` (the lab's `failover.decision_pass`); one before any pass, or after a pass with a leg
      not confirmed, is a problem, whatever an earlier pass of the term confirmed. The summary
      keeps `lease` (`skipped` or `waited`; item 84).
    - **The mirrors** (`extended.mirror_problems`, pure): every mirror of every slice
      of the pool as the new primary reports it (`failover.mirror_statuses`, which the lab's
      promotion checks read too), read right after the promotion, before a takeover's re-adds:
      there, with `clean_start` exactly true after a handover and exactly false after a takeover
      (a missing field is no evidence), and with the pool's `lease.lease_ms` and `deadline_ms`
      (the record's: the lab's defaults, item 86). The lab's own check of a takeover (`expect`
      `wait`) fails only when every mirror started clean; the row fails on one. The summary keeps
      `mirrors`.
    - **The batched scan** (`extended.batched_problems`, pure; every run shows that it ran, as
      decision row 137 holds the failover cases' dirty loads to it): the new primary's process
      log since the flow's start (in
      `x_unclean` since just before the restart); each "Performing recovery on blobstore" line
      must name `recovery_qd=16` (lib/lvol's constant) and be followed, before the next one, by
      exactly one "Starting batched blobstore recovery" and then one "Batched blobstore recovery
      completed"; no "Falling back to serial blobstore recovery" and no "Batched blobstore
      recovery failed" line anywhere, and no line of the batched scan before the first recovery
      line. The check wants the batched lines, not only no fall-back, because four of the batched
      path's fall-backs to the serial scan, all before its start, log nothing. How many dirty
      loads there must be stays each row's own count (none after a handover, one per slice after
      a takeover, one per load of `x_unclean`; in `x_stale_read` one per slice in parts 1, 1n and
      3, none in part 2: item 82). The summary keeps
      `loads` (each with its `recovery_qd`, `md_len`, `scan_qd` and `roots`).
    - **The metadata pages** (`DnvStack.md_pages`, `extended.md_pages_problems`): every
      slice store's `total_md_pages` as the CN reports it (`bdev_lvol_get_lvstores`) against the
      `md_len` the lab's sizes give the pool's slice at the ratio (`sizes.SliceSizes` over the
      record's data size, data groups, cluster, region and `md_inline`, so that no figure is
      written as a literal): after each failover of `x_failover` on the new primary, at the
      World's ratio (the lab's default, item 85); in each load of `x_unclean` before the
      restart, at the case's ratio (not the record's, so that a pool made at another ratio fails
      too). On `tiny-2cpu.json`'s 1 GiB data groups: 2,044 pages at ratios 10 and 25, 6,140 at
      100. The summary keeps `md_pages` (`x_unclean`: `md_pages_want` beside `md_pages`).
    `x_resync`'s takeover shares `x_failover`'s (`extended.takeover`), so its row holds the
    lease wait, the mirrors and the batched scan of a takeover; it does not check the metadata
    pages.
84. **A failover row's note says which rule the agent's step 13 took** (`report.lease_note`):
    `lease wait skipped` or `lease waited` when every repetition did the same, else how many did
    which (`lease wait: skipped 2, waited 1 of 3`), read from each point's summary (`lease`) or,
    in a perf.json without that summary, from its timing's steps (`lease_skipped`,
    `lease_waited`).
85. **The kit's dnv pools take the lab's metadata ratio**, 10 (`sizes.MD_RATIO`, decision row 138),
    as every World takes the lab's options; a DN's own store is sized by the sides it can hold
    (decision row 154). A slice
    store of the lane layout's 2 GiB data groups then has 2,044 metadata pages, not 10,236, and one
    of `aws-stage-a.json`'s 128 GiB 53,226, not 528,332. `x_unclean` sweeps 10, 25 and 100 itself
    (item 18: on the lane's 2 GiB pools 2,044, 4,092 and 10,236 pages; on `tiny-2cpu.json`'s 1 GiB,
    2,044, 2,044 and 6,140). The stock cases (`stock`, `stock_forklvol`, `x_cores_stock`) make
    their store over the raid at SPDK's default ratio 100 and size their `d0` leg at that ratio
    too (D + md_size at 100: `stacks/stock.py`, `STOCK_MD_RATIO`): sized at the lab's 10, the leg
    of the lane layout's 2 GiB of data would leave the stock store 2,047 data clusters, one short of
    the 1 GiB volume and the snapshot that the stock case's fill and its writes after the snapshot
    use (writes then fail with EIO), since a store at ratio 100 needs a little more than the 8 MiB
    of metadata room that ratio 10 gives; at 100 the leg gets 40 MiB (a pool of up to four data
    groups), as the lab's leg-operation cases' pool does (`flows_m6.M6_RATIO`).
86. **The timers are the lab's defaults**: the kit has no layout key for them, so a case's World
    takes the lab's (a lease of 4 s, a leg deadline of 2 s and a margin of 3 s: decision row 140)
    and gives them to every pool it makes (`x_stale_read`'s parts 1 and 1n a lease of 15 s: item
    82); the timer rule at every dnv case's start includes decision row 140's two checks (the leg
    deadline + 0.1 s below 11/16 of the lease; the margin at least lease/16 + 0.5 s).
    `tests/unit/test_extended.py` (`KitTimers`) pins that the kit takes the lab's timers and that
    its start's check passes with them.
