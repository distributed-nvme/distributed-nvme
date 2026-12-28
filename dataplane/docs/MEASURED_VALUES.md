<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# Measured values

Every figure measured for dnv's data plane, each with the machine, the stack, the build and the
settings it was measured under. The figures are copied as the runs printed them, with their units
and rounding; a ratio marked "computed" is worked out here from two printed figures. No figure is a
bar or a verdict.

- Section 1 describes the five setups. Only the AWS box has real drives; the times of the other
  four do not carry over to real hardware.
- Section 2 gives the failover and dirty-load figures, section 3 the AWS box's table.
- The agents of each run are part of its settings. Sections 2.1 to 2.5, section 3 and the lab's
  figures of section 4 come from runs in which agent code of the lab's own, in Python, drove
  `dnv_tgt`: it fenced a pool's DNs by a direct call, and a new primary counted its lease wait from
  the DNs' last fence confirmation. dnv's Go agents, which the lab and the kit drive (decision
  row 12), fence through the worker and count the wait from the new primary's own receipt of the
  relayed confirmations (rows 149 and 150); section 2.6 gives their failover figures on the lane.
  The kit's variants `dnv_zoa_off`, `dnv_md_inline` and `dnv_floor` (section 3.3) do not run on
  the Go agents ([perf/README.md](../perf/README.md), "Cases and matrices").
- Section 4 goes through the questions the design left to measurement and says what answers each.
- Sections 5 and 6 give the mirror harness's speed items and the zeroing measurements on emulated
  devices.

What the design asked to have measured and nobody measured is one entry of
[open_questions.md](../open_questions.md) C2.

## 1. The setups

### 1.1 The AWS box: real drives, the 10 s lease, the serial scan

- **Machine.** One AWS i4i.metal: two sockets of 32 cores with two threads each (CPUs 0 to 127),
  two NUMA nodes (node 0: CPUs 0-31 and 64-95; node 1: 32-63 and 96-127), the IOMMU on, the governor
  `performance` (intel_pstate, EPP performance) on every CPU. Ubuntu 26.04.1 LTS, kernel
  7.0.0-1021-aws.
- **Drives.** Eight instance-store NVMe drives (model `Amazon EC2 NVMe Instance Storage`): four PCI
  devices of two functions each, each function alone in its IOMMU group; the drives the SPDK stacks
  use are handed to SPDK through `vfio-pci`. Each drive's Identify data: one LBA format of 512-byte
  blocks and no Format NVM command (`oacs` 8); `oncs` 4 (Dataset Management only: no Write Zeroes);
  no volatile write cache; `mdts` 5 (128 KiB); `awupf` 0; `dlfeat` 0; no SGL support; NOIOB 0;
  AWS's torn write prevention fields NTWPU 256 blocks (128 KiB), NTWPG 8 blocks (4 KiB) and NTWPB
  2097152 blocks (1 GiB). AWS documents 400,000
  random-read and 220,000 random-write 4 KiB IOPS per drive. The four DN drives sit on NUMA node 0,
  the drive of measure-unclean's `nvme` base on node 1. The raw case's drive was written whole once
  before its points (about 28 minutes); the other drives were new and far from full.
- **Roles.** Every role is a process pinned to its own cores, all on the one box, NVMe/TCP over
  loopback: no figure includes a real network. On node 0: the primary CN on 8 cores (CPUs 10-14 and
  16-18), the standby CN on 2, four DNs on 2 cores each (CPUs 1-6, 8 and 9). The hosts: the kernel
  NVMe/TCP host with fio (io_uring), one fio CPU per hardware queue of the head (CPU 39 at QD 1 and
  32; CPUs 39, 47, 55 and 63, on node 1, at QD 128; those and 7, 15, 23 and 31 at QD 256); and
  `spdk_nvme_perf`, a userspace NVMe/TCP host, on cores 32-38 and 40 (node 1). Under every SPDK
  stack's DN, `dnv_blk4k` presents 4096-byte blocks over the drive; the kernel stack's volumes have
  512-byte blocks. Every measured IO is at least 4 KiB.
- **Stacks** (the kit's cases: [perf/README.md](../perf/README.md), "Cases and matrices"): `raw`, a
  DN's disk exported as it is (and through `dnv_blk4k`); `stock`, stock SPDK v26.09's `spdk_tgt` as
  the CN, a thin lvol on stock raid1 over two legs, metadata inline; `dnv_base`, the dnv stack: the
  gate, the fork's lvol store with zero-on-allocate on and 1 MiB clusters, the concat, `dnv_mirror`
  with two legs over NVMe/TCP, one slice, the store's metadata on a mirror of its own; `kernel`,
  a Linux kernel stack the kit builds by hand to the same shape (dm-thin on md RAID1 over two
  NVMe/TCP legs, the kernel's NVMe target); the variants of section 3.3. The DN tier of the stock and dnv stacks is the same, the lab's DN role.
- **Build and settings.** The release build (no sanitizers), 9728 hugepages of 2 MiB reserved on
  each NUMA node, with a lease of 10 s, a leg deadline of 3 s, a lease margin of 3 s, the lease wait
  at every promotion, the serial dirty scan (one metadata page read at a time, each sent when the
  one before has completed) and the slice stores' metadata ratio 100 (the event cases' pool: 528332
  metadata pages). The layout
  [perf/layouts/aws-stage-a.json](../perf/layouts/aws-stage-a.json): volumes of 64 GiB, data groups
  of 128 GiB, each point 60 s after a ramp of 10 s, a sized point (the first writes, the
  overwrites) 16384 IOs (4096 at 4 MiB clusters). The matrix `aws-reduced`: one run of each point
  (n = 1), except `x_failover` (three events of each kind: medians) and measure-unclean (three
  repetitions of each point). Every case passed its checks, with a data verify of 256 MiB in every
  case but `x_unclean`, which makes none.

### 1.2 The 2-vCPU machine: the 4 s lease, the batched scan

- **Machine.** A KVM cloud VM with 2 vCPUs (CPUs 0 and 1, the two threads of one core), one NUMA
  node, MemTotal 7,831,532 kB (about 7.5 GiB), one disk; Ubuntu 26.04.1, kernel 7.0; 3,648 MiB of
  hugepages (`scripts/vm-setup.sh --vm blobstore --hugepages-exact 1824`); the kernel host's IO
  timeout 30 s.
- **Layout** [perf/layouts/tiny-2cpu.json](../perf/layouts/tiny-2cpu.json): both CNs and both DNs
  on CPU 1, fio alone on CPU 0; two legs on two DNs; DN disks of 4 GiB image files (aio); volumes and
  data groups of 1 GiB; no kernel stack. Every SPDK process shares one CPU with three others and
  busy-polls, so every IO is far slower than on real hardware: its times show what changed, not
  what real hardware does.
- **Build and settings.** The release build; the same cases once on the debug build (ASan, UBSan).
  The matrix `failover`: `x_failover`, `x_unclean`, `x_stale_read`. A lease of 4 s, a leg deadline of
  2 s, a lease margin of 3 s; a new primary whose mirrors all start clean after a complete fence
  pass (every leg fenced in that pass: a planned handover) opens without the lease wait, every
  other promotion waits; the batched dirty scan (`recovery_qd` 16, reads of up to
  256 pages, `scan_qd` 8 or 16); the slice stores' metadata ratio 10 (`x_failover`'s pool: 2,044
  metadata pages).
- **The comparison on the same machine** (marked "serial, 10 s" below): the same layout and cases
  with the serial scan, a lease of 10 s, a leg deadline of 3 s, metadata ratio 100 and the lease
  wait at every handover.

### 1.3 The WSL2 lane: feature evidence only

The lane ([README.md](../README.md), section 10) is a WSL2 distribution that shares its kernel, CPUs,
memory and hugepages with the build host: no NVMe; DN disks of 4 GiB sparse image files (aio,
`fallocate`) served from the host's cache. The lab's cases run on the debug build (ASan, UBSan):
five `dnv_tgt` processes (two CNs, three DNs), a sixth as the SPDK host, and the lane's kernel
NVMe/TCP host with native multipath; a pool of one slice, three legs per mirror, 1 MiB clusters,
8 MiB regions, a metadata mirror of 8 MiB, a data mirror of 256 MiB. The kit's lane runs
(`perf/layouts/lane.json`) use the release build.

Every lane figure on this page but those of section 2.6 was taken with a lease of 10 s, a leg
deadline of 3 s, metadata ratio 100 and the serial scan. The lab's defaults, which section 2.6's
runs take, are a lease of 4 s, a leg deadline of 2 s, a margin of 3 s and ratio 10, with the
batched scan ([DECISIONS.md](DECISIONS.md) rows 19 and 140); with them the failover and leg cases'
times are shorter. A lane result is pass or fail; its times show that a
feature works on a shared machine, and are not performance.

### 1.4 The blobstore VM: emulated devices

Ubuntu 26.04.1, kernel 7.0.0-44-generic, 8 vCPUs, 30 GiB of memory. It has no NVMe: its one disk is
an emulated IDE disk (PIIX3, queue depth 1), and every base is an aio bdev on an ext4 file on that
disk, or a malloc bdev. Where a test has a disk node, a DN `spdk_tgt` exports its aio base over
NVMe/TCP loopback to one CN `spdk_tgt`; the host is the VM's own kernel NVMe/TCP host (nvme-cli
2.16). Stock SPDK v26.09 against SPDK v26.09 with the fork's changes 1 to 30
([blobstore/README.md](../blobstore/README.md), the change table); no real drive, mirror or gate.
Section 6's figures are of the release build. The fork's F-suite outcomes of section 4 hold on the
debug and the release build; stock's were taken on the debug build, `snapshot_md0_race`'s on both.

### 1.5 The mirror VM: malloc legs

Ubuntu 26.04.1, kernel 7.0.0, 4 vCPUs, 15 GiB, 2048 hugepages of 2 MiB; the release build of
`dnv_tgt`; the mirror harness's `test_speed.py`
([mirror/test/harness/README.md](../mirror/test/harness/README.md), "Speed measurements"). Local legs
are malloc bdevs under error bdevs in one process (cores 0x3); the NVMe-oF items run DN processes
over NVMe/TCP loopback. Region 1 MiB; each figure the median of three repetitions.

## 2. Failover and the dirty load

### 2.1 Handover and takeover

On the AWS box a QD 1 random writer (fio through the kernel host) runs across three planned
handovers and then three takeovers (`kill -9` of the primary). The pause is the longest single
write across the event: the median of the three, the range in brackets. On the 2-vCPU machine the
kit prints each event: from the release (a handover) or the kill (a takeover) to the new
primary's listener ANA optimized, and fio's longest QD 1 write.

| Event | AWS box, release: 10 s lease, serial scan, ratio 100 | 2-vCPU machine, release: 4 s lease, batched scan, ratio 10 | 2-vCPU machine, release: serial, 10 s |
|---|---|---|---|
| Handover: the longest QD 1 write | 13.5 s (13.5 to 13.5) | 2.99 to 3.01 s | 14.0 to 14.1 s |
| Handover: to ANA optimized | 13.555, 13.557, 13.564 s | 3.124, 3.157, 3.145 s | 14.197, 14.183, 14.191 s |
| Handover: the lease wait | 12.443, 12.449, 12.43 s | none (skipped) | 11.1 s |
| Takeover: the longest QD 1 write | 70.8 s (70.1 to 72.7) | 7.39 to 7.42 s | 38.9 to 39.0 s |
| Takeover: kill to ANA optimized | not printed | 7.405, 7.406, 7.414 s | 39.0, 38.98, 38.96 s |

- **AWS, handover:** the new primary's store loaded clean at 1.026, 1.005 and 1.031 s, then the
  lease wait. The writer over its whole run (medians of the three): 16293 IOPS (14681 to 16345),
  63.6 MiB/s, p50 52.5 us, p99 89.6 us (481.28 us in the first of the three), p99.9 136.2 us; CN
  busy 0.081, 198576 IOPS per CN core, 1136 CPU us/IO.
- **AWS, takeover:** the mirrors started 0.726, 0.723 and 0.7 s after the kill; the store's dirty
  load (serial, 528332 metadata pages) ended at 70.025, 72.636 and 70.752 s; the lease wait was then
  0.006 to 0.007 s, the load having outlasted it. The writer over its whole run (medians): 9910
  IOPS (9632 to 9951), 38.7 MiB/s, p50 53.0 us, p99 103.9 us (113.152 us in the second, whose
  pause was 72.7159 s), p99.9 146.4 us; CN busy 0.092, 106652 IOPS per CN core, 1732 CPU us/IO.
- **2-vCPU machine, handover:** every mirror reports `clean_start` true (2 of 2), the new primary's
  timeline has `lease_skipped` and no `lease_waited`, the load is clean, and the listener is
  optimized about 1.9 s after the fence confirmation.
- **2-vCPU machine, takeover:** `clean_start` false, `lease_waited`; the mirrors' `lease_ms` 4000 and
  `deadline_ms` 2000; the listener optimized 7.035, 7.036 and 7.044 s after the DNs' last fence
  confirmation, against the floor of 7.000 s (the lease and the 3 s margin).
- **2-vCPU machine, debug build** (ASan, UBSan), the same settings: handovers 3.12, 3.182 and
  3.177 s, takeovers 7.456, 7.459 and 7.411 s.
- **2-vCPU machine, the batched scan, ratio 10 and the skip with the 10 s lease and the 3 s leg
  deadline:** a handover of about 3.2 s and a takeover of about 13.4 s. The takeover follows the
  lease plus the margin.

### 2.2 What the two sets show, and what "under 10 s" rests on

- **The two sets were not measured on the same hardware.** The 4 s lease and the batched scan have
  never run on the AWS box, and the 2-vCPU machine has no real drive. The only comparison on one
  machine is the 2-vCPU machine's pair of columns.
- **"Under 10 s on real hardware" is arithmetic from the AWS phases, not a measurement.** A handover
  whose wait is skipped keeps its bring-up alone: 13.5 s less the lease wait of about 12.4 s, about
  1.1 s. A takeover waits one lease and the margin from the new primary's own receipt of the
  confirmations, 7 s in place of 13 s: about 7.3 s, if the batched dirty load ends inside that
  wait. At ratio 10 the event cases' pool has 53,226 metadata pages; no batched load was timed on
  these drives.
- **Through the worker** a crash takeover adds the worker's detection of the unhealthy primary, its
  demotion hold (3 s at most, run to its end when the old primary's machine is down) and its fence
  round to those 7.3 s: about 14 to 18 s at the default timers when the CN's `dnv_tgt` alone ends,
  16 to 20 s when its machine is down ([DECISIONS.md](DECISIONS.md) row 140). No failover of the Go
  agents is timed on real hardware ([open_questions.md](../open_questions.md) C1), and the kit's
  kernel stack has no failover at all (it has no agents).

### 2.3 The hazard case (`x_stale_read`, the 2-vCPU machine)

The case reads one never-written block through the old primary's own gate every 20 ms, against one
write of that block through the new primary once its path is optimized. A stale read is one that
started after the write completed and returned zeros. Four parts, each on a fresh pool; the release
build, the 4 s lease:

| Part | What | Stale reads | From the fault |
|---|---|---|---|
| 1 | an unclean takeover, the old primary cut off but alive, a lease of 15 s, the wait kept (0 of 2 mirrors clean) | 0 | optimized at 18.514 s, the write complete at 18.552 s, the old primary's last zeros at 14.240 s |
| 1n | the same, the new primary opening at once (its agent's margin is minus the lease) | 358 (271 on the debug build) | optimized at 2.793 s, the write at 2.829 s, the old primary's last zeros at 14.267 s |
| 2 | a clean handover, the wait skipped (2 of 2 clean) | 0 | the old primary's last zeros at 0.169 s, its release; no dirty load |
| 3 | every mirror stopped under a live gate on the old primary, the wait skipped (2 of 2 clean) | 0 | the old gate, still active with its base and its lease not lost, fails reads from the last stop on ("not serving"); its last zeros at 0.043 s; one dirty load, batched |

These parts ran on agent code of the lab's own (section 1). Its part 1n gave the new primary a
margin of minus the lease; dnv's Go agents refuse a margin below 1 ms, so the kit's part 1n gives
the new primary the lab's default lease of 4 s and a margin of 1 ms against the old primary's
15 s (`lab/dnvlab/hazard.py`, `negative_timers`), and its new primary opens about 4 s after its
receipt of the confirmations. No part has run on the Go agents on this machine
([open_questions.md](../open_questions.md) C1).

### 2.4 The dirty load of the store

**AWS box, `x_unclean`:** the store's dirty load (`bdev_lvol_load_lvstore`) inside a takeover of the
same cntlr, one leg, the serial scan:

| Ratio | Metadata pages | Load | Per page | Takeover |
|---|---|---|---|---|
| 10 | 106454 | 11.9 s | 111.98 us | 13.959 s |
| 25 | 264140 | 29.5 s | 111.64 us | 30.714 s |
| 100 | 1054620 | 117.7 s | 111.58 us | 118.92 s |

**AWS box, measure-unclean** ([perf/unclean_load.py](../perf/unclean_load.py); [perf/README.md](../perf/README.md),
"unclean_load.py"): `bdev_lvol_load_lvstore` alone, in a fresh `dnv_tgt` on one core of node 0,
the serial scan. A store of 1 MiB clusters over 256 GiB (262,144 clusters), 64 thin lvols, about
320 metadata pages in use. Base `nvme`: the drive on node 1, its 512-byte namespace under
`dnv_blk4k`, so that the store sees 4096-byte blocks. Base `malloc`: a 2 GiB malloc bdev, the
ratio scaled so that the region has the same page count: the CPU's part. Three
repetitions per point: the median, min to max in brackets; `reads` is the base's reads over the
load (967 for every clean load); `io_share` is the base's summed read latencies over the load's
seconds ([perf/README.md](../perf/README.md), "Output").

| Base | Ratio | Metadata pages | Clean load | Dirty load | Dirty, per page | Dirty, reads | `io_share`, clean / dirty |
|---|---|---|---|---|---|---|---|
| nvme | 10 | 26214 | 0.076 s (0.056 to 0.076) | 2.684 s (2.676 to 2.684) | 102.4 us | 27178 | 1.99 / 1.04 |
| nvme | 25 | 65536 | 0.072 s (0.072 to 0.072) | 6.616 s (6.612 to 6.616) | 101.0 us | 66500 | 2.04 / 1.01 |
| nvme | 100 | 262144 | 0.072 s (0.072 to 0.072) | 26.284 s (26.280 to 26.288) | 100.3 us | 263108 | 2.12 / 1.00 |
| malloc | 10 | 26214 | 0.008 s | 0.024 s (0.024 to 0.028) | 0.9 us | 27178 | 4.98 / 2.21 |
| malloc | 25 | 65536 | 0.008 s | 0.052 s (0.052 to 0.052) | 0.8 us | 66500 | 5.00 / 1.49 |
| malloc | 100 | 262144 | 0.008 s | 0.184 s (0.184 to 0.184) | 0.7 us | 263108 | 5.04 / 1.02 |

- Its least-squares fits: on `nvme`, dirty, 100.03 us per page with an intercept of 0.061 s; on
  `malloc`, dirty, 0.68 us per page and 0.007 s. A clean load does not depend on the region's size
  (`nvme` -0.01 us per page, intercept 0.075 s; `malloc` 0.00 and 0.008 s).
- So with the serial scan a dirty load on these drives costs about one read's latency per page
  (about 100 us); the CPU's part is under 1 us a page.
- "Ratio 100" is not the same region in the two cases: 1054620 pages in `x_unclean`, 262144 in
  measure-unclean. `x_unclean`'s 112 us a page is the whole load inside a takeover.
- The design's estimates, for comparison: 0.2 to 0.3 ms per read, 100 us per read, or 2 to 5 us of
  thread work per page; from under a second for one small store to minutes for a whole node.

**The 2-vCPU machine, `x_unclean`** (one leg, a takeover of the same cntlr):

| Ratio | Metadata pages | Batched, 4 s lease: load, takeover | Serial, 10 s: load, takeover |
|---|---|---|---|
| 10 | 2,044 | 0.136 s, 7.63 s | 16.5 s, 18.08 s |
| 25 | 2,044 | 0.135 s, 7.629 s | 16.5 s, 18.07 s |
| 100 | 6,140 | 0.167 s, 7.64 s | 49.5 s, 51.1 s |

The serial loads cost about 8.1 ms a page there. Each of the nine batched dirty loads of the
release run (`x_failover`'s three takeovers, `x_unclean`'s three loads, `x_stale_read`'s parts 1, 1n
and 3) logs one "Performing recovery on blobstore" line with `recovery_qd=16`, then "Starting
batched blobstore recovery" (`md_len` 2044, or 6140 at ratio 100; `scan_qd` 8 or 16;
`scan_pages_per_io=256`) and "Batched blobstore recovery completed: roots=2", and no line of a
fall-back to the serial scan or of a failed recovery.

**The lane:** measure-unclean's aio base (the same store on a sparse file), the release build, the
serial scan: about 19 us a page, on a virtual disk served from the host's cache. Relative only:
not a device figure.

### 2.5 The resync after a takeover (AWS box, `x_resync`)

At fill 10 % and at fill 100 % of the volume, the primary is killed with `kill -9` under random
writes and the standby takes over, its mirrors started unclean (the 10 s lease, the serial scan).
The resync starts with the mirrors and runs while the store loads; the token-0 bitmap, which lets it
skip the regions without data, comes only after the load.

| Fill | From the mirrors' start to in sync | From the kill | Regions equalized | Compared, copied | Takeover |
|---|---|---|---|---|---|
| 10 % | 77.1 s | 77.83 s | 4707 | 0, 0 | 77.854 s |
| 100 % | 142.7 s | 143.394 s | 8450 | 0, 0 | 68.527 s |

At fill 10 % the bitmap came 77.802 s after the kill, so the 77.1 s show how long the load took, not
how long a resync of 10 % of the volume needs. At fill 100 % the bitmap came at 68.475 s and the
resync went on until 143.394 s. A resync with an all-ones bitmap (a full compare) has no figure: the
CN agent answers a mirror's start with the token-0 bitmap of the store's used clusters, and no case
makes it answer with all ones. Stock raid1 does not resync after an
unclean stop.

### 2.6 The Go agents' failover on the lane

dnv's Go agents (their test build, `dnv-agent-test`) on the WSL2 lane (section 1.3), the debug
build of `dnv_tgt` (ASan, UBSan), with the lab's defaults: a lease of 4 s, a leg deadline of 2 s, a
margin of 3 s, slice stores at ratio 10, the batched scan; a pool of one slice, three legs per
mirror. The lab's scripted worker relays the DNs' fence confirmations to the new primary as the
worker does ([DECISIONS.md](DECISIONS.md) row 149), and it starts a takeover as soon as the case's
fault is done: no figure holds the worker's detection of an unhealthy primary (row 140). "To
optimized" is from the event to the new primary's path ANA optimized; "host" is the longest time
without a successful IO at the SPDK host process, then the kernel host's longest IO. One run each;
no acknowledged write was lost in any journal.

| Case | Event | To optimized | Host |
|---|---|---|---|
| every lab case | a pool's first bring-up: the lease wait of the lease and the margin | 7.0 s (the wait) | - |
| `lab.planned_handover` (a) | a planned handover: the old primary released 0.29 s after the hold, the new one's wait skipped, the flip 0.12 s after it served | 0.92 s after the hold | 1.21 s, 1.24 s |
| `lab.planned_handover` (b), (c) | the handover back; a release of a gate suspended with the action resume | 1.01 s, 1.02 s | 1.31 s and 1.27 s; 1.31 s and 1.28 s |
| `lab.hold_flip_handover` | a handover and back: both paths optimized together for 0.377 s and 0.372 s, the flip 0.09 s after the new primary served | 0.960 s, 0.986 s | 1.296 s, the SPDK host, over both |
| `lab.takeover` (a) | `kill -9` of the primary under a fresh writer: a dirty load and the lease wait | 7.32 s after the kill | 9.01 s, 8.73 s |
| `lab.takeover` (b) | the same, with a DN machine killed inside the fence and up again 4.0 s after its kill | 11.38 s | 12.05 s, 11.34 s |
| `lab.takeover` (c) | the fence of one DN held 15 s by the case | - | 23.01 s, 22.46 s |
| `lab.takeover` (d) | a CN cut off by nftables: two of its three pools moved, the third stayed | - | moved: 10.91 s and 7.99 s, 10.66 s and 8.50 s; stayed: 0.42 s and 0.19 s |
| `lab.data_plane_restart` (c) | the primary's `dnv_tgt` killed: the scripted worker reads `DATA_PLANE_RESTARTED`, then the takeover with its lease wait | 10.336 s after the kill | 11.009 s, the SPDK host, whose IO fails at its ANA transition time (the case allows it) |
| `lab.data_plane_restart` (a), (b) | a DN's `dnv_tgt` killed and started again; the standby's | - | 0.111 s, 0.110 s, the SPDK host |
| `lab.agent_restart` (a), (b) | every agent killed and started again under load; a takeover whose new primary's agent is killed at its gates' attach and started again (its full wait counted from its restart) | - | 0.112 s; 8.101 s, the SPDK host |
| `lab.group_cut_long` | the primary cut from its DNs for 8 s: deposed by its own watch, taken over | 15.311 s after the cut | 15.438 s, the SPDK host |
| campaign `primary_kill`, `primary_stop` | `kill -9`, then `SIGSTOP`, of the primary | 7.31 s, 7.30 s | 7.99 s, 8.21 s, the SPDK host |
| campaign `all_kill` | every process killed, every machine started again, the same cntlr promoted at a new term: the dirty load and the full wait | - | 34.02 s, the SPDK host |
| campaign `dn_cut` | the primary cut from every DN for 9 s: its first mirror read lease-lost 3.96 s and its watch's freeze 4.40 s after the cut | 16.49 s after the cut | 14.80 s, the SPDK host, 2,400 IOs failing at its ANA transition time |
| campaign `dn_kill` | `kill -9` of a DN: its legs healthy again 12.81 s later (the leg deadline, 2 s down, the restart, the re-add) | - | 0.11 s, the SPDK host |

The lane smokes of the agents, the repository's `integtest/dn_smoke.sh` and `integtest/cn_smoke.sh`
(the test builds, DN disks of 2 GiB image files, the drivers `dnagentctl` and `cnagentctl` playing
a minimal worker, the lane's kernel host with fio; the cn smoke twice, the dn smoke once):

| Smoke | Event | Figures |
|---|---|---|
| cn | a pool's first bring-up to its term served (the lease wait) | 8.10 s, 8.11 s |
| cn | a planned handover: the old primary released after the hold; the new primary served after its promotion, its wait skipped; the hold to the flip; the host's longest IO | 0.49 s and 0.51 s; 0.63 s and 0.62 s; 2.69 s and 2.81 s; 2.36 s and 2.37 s, with no sample of the host's paths (182 and 185, every 100 ms) all inaccessible |
| cn | `kill -9` of the primary's `dnv_tgt` to the first optimized path (the driver saw the loss after 0.69 s and 0.70 s; the promotion to served 8.35 s and 8.30 s, the lease and the margin being 7 s) | 8.42 s, 8.36 s |
| cn | the CN agent killed and started again under IO: the host's longest IO | 0.01 s |
| dn | the DN agent killed and started again under IO: the longest pass (8 MiB written, synced and read back) | 0.05 s |
| dn | the DN-role `dnv_tgt` killed and started again (it answered 1.88 s after the kill): the kill to each leg's controller live again at the host | 3.34 s, 4.38 s |

## 3. The AWS box's table

The setup is section 1.1; the points are the kit's ([perf/README.md](../perf/README.md), "Cases and
matrices"): first-write-4k writes once into clusters nobody wrote, overwrite-4k writes the same
blocks again, fill-128k is the first sequential write; `raw` has no clusters, so no first writes and
no overwrites. The columns:

- **QD:** the IOs in flight in total (QD 128 is four fio jobs of 32).
- **p50, p99, p99.9:** completion latencies in microseconds (fio's; for `spdk_nvme_perf`, the
  largest per-core value of its summary).
- **CN busy:** the busy cores of the primary CN's reactors during the point; `-` for the stacks with
  no CN reactors.
- **CPU us/IO:** the whole box's busy CPU microseconds per IO.
- **DN-bound** (marked †): a DN reactor was above 90 % busy.

### 3.1 The four stacks, host fio

| Point | QD | Stack | IOPS | MiB/s | p50 | p99 | p99.9 | CN busy | CPU us/IO |
|---|---|---|---|---|---|---|---|---|---|
| rand-read-4k | 1 | raw | 8076 | 31.6 | 128.5 | 152.6 | 216.1 | - | 262.4 |
| rand-read-4k | 1 | stock | 7317 | 28.6 | 142.3 | 150.5 | 154.6 | 0.098 | 2202 |
| rand-read-4k | 1 | dnv_base | 7274 | 28.4 | 142.3 | 152.6 | 193.5 | 0.097 | 2491 |
| rand-read-4k | 1 | kernel | 7603 | 29.7 | 138.2 | 148.5 | 154.6 | - | 24.8 |
| rand-read-4k | 32 | raw | 160662 | 627.6 | 193.5 | 297.0 | 358.4 | - | 19.1 |
| rand-read-4k | 32 | stock | 141676 | 553.4 | 224.3 | 301.1 | 342.0 | 0.986 | 119.1 |
| rand-read-4k | 32 | dnv_base | 136571 | 533.5 | 232.4 | 313.3 | 358.4 | 0.992 | 137.9 |
| rand-read-4k | 32 | kernel | 62289 | 243.3 | 510.0 | 659.5 | 716.8 | - | 18.3 |
| rand-read-4k | 128 | raw | 331851 | 1296 | 374.8 | 561.2 | 667.6 | - | 12.8 |
| rand-read-4k | 128 | stock | 450828 | 1761 | 276.5 | 403.5 | 477.2 | 3.6 | 42.6 |
| rand-read-4k | 128 | dnv_base † | 428047 | 1672 | 292.9 | 419.8 | 489.5 | 3.72 | 49.3 |
| rand-read-4k | 128 | kernel | 241095 | 941.8 | 522.2 | 700.4 | 766.0 | - | 18.9 |
| rand-write-4k | 1 | raw | 24225 | 94.6 | 37.6 | 48.4 | 119.3 | - | 96.6 |
| rand-write-4k | 1 | stock | 18104 | 70.7 | 51.5 | 89.6 | 134.1 | 0.232 | 898.9 |
| rand-write-4k | 1 | dnv_base | 17708 | 69.2 | 52.5 | 90.6 | 136.2 | 0.242 | 1030 |
| rand-write-4k | 1 | kernel | 17107 | 66.8 | 54.5 | 88.6 | 134.1 | - | 41.1 |
| rand-write-4k | 32 | raw | 222926 | 870.8 | 134.1 | 226.3 | 297.0 | - | 14.4 |
| rand-write-4k | 32 | stock | 157063 | 613.5 | 201.7 | 321.5 | 399.4 | 0.875 | 107.3 |
| rand-write-4k | 32 | dnv_base | 145149 | 567.0 | 220.2 | 346.1 | 428.0 | 0.879 | 129.4 |
| rand-write-4k | 32 | kernel | 44986 | 175.7 | 716.8 | 954.4 | 1044 | - | 24.2 |
| rand-write-4k | 128 | raw | 220585 | 861.7 | 577.5 | 667.6 | 741.4 | - | 16.7 |
| rand-write-4k | 128 | stock | 220584 | 861.7 | 577.5 | 692.2 | 831.5 | 2.09 | 80.4 |
| rand-write-4k | 128 | dnv_base | 220584 | 861.7 | 577.5 | 684.0 | 757.8 | 2.25 | 89.4 |
| rand-write-4k | 128 | kernel | 174040 | 679.9 | 733.2 | 962.6 | 1090 | - | 25.1 |
| seq-read-128k | 32 | raw † | 21701 | 2713 | 1466 | 1729 | 1810 | - | 126.2 |
| seq-read-128k | 32 | stock | 19663 | 2458 | 1630 | 1761 | 1778 | 1 | 845.2 |
| seq-read-128k | 32 | dnv_base | 19191 | 2399 | 1663 | 1794 | 2023 | 1 | 970.5 |
| seq-read-128k | 32 | kernel | 11936 | 1492 | 2703 | 3457 | 3686 | - | 90.1 |
| seq-write-128k | 32 | raw | 17233 | 2154 | 1843 | 3424 | 8094 | - | 162.8 |
| seq-write-128k | 32 | stock | 13939 | 1742 | 2245 | 3391 | 8454 | 0.989 | 1189 |
| seq-write-128k | 32 | dnv_base | 13565 | 1696 | 2310 | 2572 | 8454 | 0.993 | 1368 |
| seq-write-128k | 32 | kernel | 7636 | 954.6 | 4145 | 5734 | 6717 | - | 136.6 |
| first-write-4k | 1 | stock | 11063 | 43.2 | 85.5 | 156.7 | 175.1 | 0.319 | 2205 |
| first-write-4k | 1 | dnv_base | 1921 | 7.5 | 493.6 | 626.7 | 2441 | 0.079 | 10295 |
| first-write-4k | 1 | kernel | 1166 | 4.55 | 847.9 | 962.6 | 1696 | - | 1015 |
| first-write-4k | 32 | stock | 22693 | 88.6 | 1401 | 1565 | 2040 | 0.476 | 1664 |
| first-write-4k | 32 | dnv_base | 2187 | 8.54 | 13959 | 26870 | 30802 | 0.096 | 9251 |
| first-write-4k | 32 | kernel | 1700 | 6.64 | 17957 | 35914 | 41157 | - | 1258 |
| overwrite-4k | 1 | stock | 18044 | 70.5 | 51.5 | 88.6 | 134.1 | 0.157 | 1718 |
| overwrite-4k | 1 | dnv_base | 17655 | 69.0 | 52.5 | 88.6 | 134.1 | 0.163 | 2095 |
| overwrite-4k | 1 | kernel | 16667 | 65.1 | 55.0 | 127.5 | 246.8 | - | 464.5 |
| overwrite-4k | 32 | stock | 154566 | 603.8 | 203.8 | 346.1 | 536.6 | 0.176 | 1077 |
| overwrite-4k | 32 | dnv_base | 146286 | 571.4 | 216.1 | 342.0 | 536.6 | 0.188 | 1154 |
| overwrite-4k | 32 | kernel | 44888 | 175.3 | 700.4 | 1044 | 1991 | - | 661.6 |
| fill-128k | 32 | raw | 18540 | 2318 | 1548 | 3555 | 6980 | - | 184.6 |
| fill-128k | 32 | stock | 14145 | 1768 | 2212 | 3457 | 8290 | 0.988 | 1223 |
| fill-128k | 32 | dnv_base | 8892 | 1112 | 3195 | 7766 | 11338 | 0.733 | 2157 |
| fill-128k | 32 | kernel | 5730 | 716.2 | 5538 | 7963 | 9372 | - | 345.3 |

A kernel smoke of the same configuration before the table's kernel rows measured fill-128k at QD 32
at 5834 IOPS (729.2 MiB/s, p50 5472 us, p99 7832 us, p99.9 9503 us, 318.0 CPU us/IO) and
rand-write-4k at QD 32 at 39826 IOPS (155.6 MiB/s, p50 716.8 us, p99 2802 us, p99.9 19005 us,
29.5 CPU us/IO).

### 3.2 The SPDK stacks, host `spdk_nvme_perf`

The kernel stack has no such rows.

| Point | QD | Stack | IOPS | MiB/s | p50 | p99 | p99.9 | CN busy | CPU us/IO |
|---|---|---|---|---|---|---|---|---|---|
| rand-read-4k | 1 | raw | 8401 | 32.8 | 127.8 | 135.6 | 138.4 | - | 357.1 |
| rand-read-4k | 1 | stock | 7529 | 29.4 | 142.0 | 147.6 | 150.4 | 0.093 | 2258 |
| rand-read-4k | 1 | dnv_base | 7457 | 29.1 | 142.7 | 156.1 | 216.1 | 0.097 | 2548 |
| rand-read-4k | 32 | raw | 172301 | 673.0 | 183.6 | 286.7 | 350.3 | - | 17.4 |
| rand-read-4k | 32 | stock | 147510 | 576.2 | 217.5 | 296.6 | 339.0 | 0.987 | 115.2 |
| rand-read-4k | 32 | dnv_base | 142811 | 557.9 | 224.6 | 302.3 | 341.8 | 0.992 | 133.1 |
| rand-read-4k | 128 | raw | 337210 | 1317 | 381.4 | 581.9 | 689.3 | - | 17.8 |
| rand-read-4k | 128 | stock | 465940 | 1820 | 272.6 | 404.0 | 480.2 | 3.48 | 42.9 |
| rand-read-4k | 128 | dnv_base † | 443832 | 1734 | 288.1 | 420.9 | 491.5 | 3.59 | 49.6 |
| rand-write-4k | 1 | raw | 31139 | 121.6 | 31.3 | 41.7 | 114.4 | - | 96.4 |
| rand-write-4k | 1 | stock | 21596 | 84.4 | 45.0 | 93.2 | 129.9 | 0.264 | 787.2 |
| rand-write-4k | 1 | dnv_base | 21223 | 82.9 | 45.9 | 92.5 | 130.7 | 0.273 | 895.4 |
| rand-write-4k | 32 | raw | 220581 | 861.6 | 142.0 | 233.1 | 302.3 | - | 13.6 |
| rand-write-4k | 32 | stock | 164737 | 643.5 | 189.3 | 306.5 | 354.5 | 0.829 | 103.2 |
| rand-write-4k | 32 | dnv_base | 155547 | 607.6 | 199.2 | 319.2 | 364.4 | 0.824 | 122.2 |
| rand-write-4k | 128 | raw | 220583 | 861.6 | 587.6 | 675.2 | 740.1 | - | 27.2 |
| rand-write-4k | 128 | stock | 220583 | 861.6 | 584.8 | 689.3 | 762.7 | 1.39 | 90.7 |
| rand-write-4k | 128 | dnv_base | 220583 | 861.6 | 584.8 | 686.5 | 757.1 | 1.56 | 99.7 |

### 3.3 The cost switches

Each variant changes one thing against its base ([perf/README.md](../perf/README.md), "Cases and
matrices"): `dnv_zoa_off`, zero-on-allocate off (a measuring configuration: a thin volume then shows
old bytes); `dnv_legs1`, one leg; `dnv_legs3`, three legs; `dnv_nogate`, no gate (the volume's lvol
exported directly); `dnv_slices4`, four slices with the volume a `dnv_stripe` over them (unit 1 MiB);
`dnv_md_inline`, the store's metadata inside data group 0, no metadata mirror of its own;
`dnv_cluster4m`, 4 MiB clusters; `dnv_floor`, every cost off (zero-on-allocate off, one leg, no gate,
metadata inline); `stock_forklvol`, the same stock raid1 inside `dnv_tgt` under the fork's lvol,
zero-on-allocate off; `kernel_slices4`, the kernel stack at four slices (dm-striped over four thin
pools). The variants run the random points, the first writes, the overwrites and the fill only.
IOPS, host fio (fill-128k in MiB/s):

| Point | QD | dnv_base | zoa_off | legs1 | legs3 | nogate | slices4 | md_inline | cluster4m | floor |
|---|---|---|---|---|---|---|---|---|---|---|
| rand-read-4k | 1 | 7274 | 7280 | 7369 | 7340 | 7137 | 7079 | 7367 | 7138 | 7286 |
| rand-read-4k | 32 | 136571 | 136961 | 135983 | 133401 | 138096 | 115064 | 136819 | 137235 | 137608 |
| rand-read-4k | 128 | 428047 † | 415644 † | 303910 † | 451833 | 414878 † | 312325 † | 442562 | 416441 † | 328976 |
| rand-write-4k | 1 | 17708 | 17866 | 19284 | 16811 | 17898 | 17723 | 17848 | 17792 | 19547 |
| rand-write-4k | 32 | 145149 | 145497 | 170023 | 121905 | 148366 | 130911 | 146184 | 146009 | 177312 |
| rand-write-4k | 128 | 220584 | 220584 | 220584 | 220581 | 220584 | 220584 † | 220584 | 220584 | 220584 |
| first-write-4k | 1 | 1921 | 11063 | 2281 | 1814 | 1928 | 1904 | 1911 | 567.0 | 12172 |
| first-write-4k | 32 | 2187 | 22756 | 2273 | 2084 | 2210 | 2284 | 2214 | 573.5 | 25842 |
| overwrite-4k | 1 | 17655 | 17828 | 19185 | 16753 | 17809 | 17598 | 17789 | 17732 | 19505 |
| overwrite-4k | 32 | 146286 | 143719 | 168907 | 122269 | 146286 | 131072 | 146286 | 146286 | 176172 |
| fill-128k, MiB/s | 32 | 1112 | 1724 | 1112 | 1106 | 1112 | 1112 | 1112 | 1113 | 2298 |
| first-write-4k, p50 us | 1 | 493.6 | 85.5 | 374.8 | 522.2 | 493.6 | 497.7 | 497.7 | 1597 | 77.3 |
| first-write-4k, p50 us | 32 | 13959 | 1401 | 13959 | 14615 | 13828 | 13566 | 13959 | 53740 | 1221 |

`dnv_floor` also ran the sequential points and the `spdk_nvme_perf` points: seq-read-128k 18741 IOPS
(2343 MiB/s), seq-write-128k 17231 IOPS (2154 MiB/s); `spdk_nvme_perf` rand-read-4k 7424, 144460
and 332754 IOPS and rand-write-4k 23919, 195204 and 220583 IOPS at QD 1, 32 and 128.

The other two variants against their bases, IOPS, host fio (fill-128k in MiB/s):

| Point | QD | stock | stock_forklvol | kernel | kernel_slices4 |
|---|---|---|---|---|---|
| rand-read-4k | 1 | 7317 | 7339 | 7603 | 7435 |
| rand-read-4k | 32 | 141676 | 141139 | 62289 | 54104 |
| rand-read-4k | 128 | 450828 | 448187 | 241095 | 221540 |
| rand-write-4k | 1 | 18104 | 18053 | 17107 | 16362 |
| rand-write-4k | 32 | 157063 | 155439 | 44986 | 38820 |
| rand-write-4k | 128 | 220584 | 220584 | 174040 | 160362 |
| first-write-4k | 1 | 11063 | 11070 | 1166 | 1141 |
| first-write-4k | 32 | 22693 | 22693 | 1700 | 2300 |
| overwrite-4k | 1 | 18044 | 17985 | 16667 | 16079 |
| overwrite-4k | 32 | 154566 | 154566 | 44888 | 38917 |
| fill-128k, MiB/s | 32 | 1768 | 1734 | 716.2 | 1114 |

Every column of the variants' rows (the bases' rows are in section 3.1; † marks a DN-bound row):

| Variant | Host | Point | QD | IOPS | MiB/s | p50 | p99 | p99.9 | CN busy | CPU us/IO |
|---|---|---|---|---|---|---|---|---|---|---|
| dnv_zoa_off | fio | rand-read-4k | 1 | 7280 | 28.4 | 142.3 | 152.6 | 193.5 | 0.097 | 2488 |
| dnv_zoa_off | fio | rand-read-4k | 32 | 136961 | 535.0 | 230.4 | 313.3 | 354.3 | 0.991 | 137.5 |
| dnv_zoa_off | fio | rand-read-4k | 128 | 415644 † | 1624 | 301.1 | 428.0 | 497.7 | 3.72 | 50.8 |
| dnv_zoa_off | fio | rand-write-4k | 1 | 17866 | 69.8 | 52.0 | 89.6 | 134.1 | 0.241 | 1023 |
| dnv_zoa_off | fio | rand-write-4k | 32 | 145497 | 568.4 | 220.2 | 346.1 | 428.0 | 0.878 | 129.2 |
| dnv_zoa_off | fio | rand-write-4k | 128 | 220584 | 861.7 | 577.5 | 675.8 | 757.8 | 2.42 | 90.0 |
| dnv_zoa_off | fio | first-write-4k | 1 | 11063 | 43.2 | 85.5 | 156.7 | 173.1 | 0.318 | 2591 |
| dnv_zoa_off | fio | first-write-4k | 32 | 22756 | 88.9 | 1401 | 1565 | 2007 | 0.488 | 1774 |
| dnv_zoa_off | fio | overwrite-4k | 1 | 17828 | 69.6 | 52.0 | 90.6 | 134.1 | 0.161 | 2083 |
| dnv_zoa_off | fio | overwrite-4k | 32 | 143719 | 561.4 | 220.2 | 342.0 | 522.2 | 0.2 | 894.8 |
| dnv_zoa_off | fio | fill-128k | 32 | 13789 | 1724 | 2277 | 3391 | 8454 | 0.988 | 1416 |
| dnv_legs1 | fio | rand-read-4k | 1 | 7369 | 28.8 | 140.3 | 152.6 | 156.7 | 0.089 | 2458 |
| dnv_legs1 | fio | rand-read-4k | 32 | 135983 | 531.2 | 230.4 | 333.8 | 391.2 | 0.957 | 138.9 |
| dnv_legs1 | fio | rand-read-4k | 128 | 303910 † | 1187 | 411.6 | 577.5 | 675.8 | 2.2 | 66.8 |
| dnv_legs1 | fio | rand-write-4k | 1 | 19284 | 75.3 | 48.4 | 58.6 | 126.5 | 0.219 | 947.9 |
| dnv_legs1 | fio | rand-write-4k | 32 | 170023 | 664.1 | 183.3 | 309.2 | 395.3 | 0.776 | 111.4 |
| dnv_legs1 | fio | rand-write-4k | 128 | 220584 | 861.7 | 577.5 | 667.6 | 733.2 | 1.67 | 89.9 |
| dnv_legs1 | fio | first-write-4k | 1 | 2281 | 8.91 | 374.8 | 1974 | 3129 | 0.063 | 9069 |
| dnv_legs1 | fio | first-write-4k | 32 | 2273 | 8.88 | 13959 | 24510 | 28967 | 0.068 | 9125 |
| dnv_legs1 | fio | overwrite-4k | 1 | 19185 | 74.9 | 48.4 | 59.1 | 129.5 | 0.147 | 1974 |
| dnv_legs1 | fio | overwrite-4k | 32 | 168907 | 659.8 | 185.3 | 317.4 | 448.5 | 0.143 | 1127 |
| dnv_legs1 | fio | fill-128k | 32 | 8897 | 1112 | 3686 | 5800 | 10027 | 0.57 | 2162 |
| dnv_legs3 | fio | rand-read-4k | 1 | 7340 | 28.7 | 142.3 | 152.6 | 193.5 | 0.088 | 2468 |
| dnv_legs3 | fio | rand-read-4k | 32 | 133401 | 521.1 | 238.6 | 309.2 | 354.3 | 0.996 | 140.8 |
| dnv_legs3 | fio | rand-read-4k | 128 | 451833 | 1765 | 280.6 | 383.0 | 440.3 | 3.94 | 46.4 |
| dnv_legs3 | fio | rand-write-4k | 1 | 16811 | 65.7 | 55.0 | 105.0 | 138.2 | 0.263 | 1085 |
| dnv_legs3 | fio | rand-write-4k | 32 | 121905 | 476.2 | 264.2 | 387.1 | 456.7 | 0.906 | 153.4 |
| dnv_legs3 | fio | rand-write-4k | 128 | 220581 | 861.6 | 577.5 | 684.0 | 757.8 | 3.05 | 89.7 |
| dnv_legs3 | fio | first-write-4k | 1 | 1814 | 7.08 | 522.2 | 708.6 | 4178 | 0.097 | 10901 |
| dnv_legs3 | fio | first-write-4k | 32 | 2084 | 8.14 | 14615 | 27656 | 31064 | 0.122 | 9532 |
| dnv_legs3 | fio | overwrite-4k | 1 | 16753 | 65.4 | 55.6 | 103.9 | 138.2 | 0.186 | 2128 |
| dnv_legs3 | fio | overwrite-4k | 32 | 122269 | 477.6 | 264.2 | 378.9 | 593.9 | 0.162 | 1223 |
| dnv_legs3 | fio | fill-128k | 32 | 8846 | 1106 | 3228 | 8585 | 11731 | 0.887 | 2189 |
| dnv_nogate | fio | rand-read-4k | 1 | 7137 | 27.9 | 146.4 | 154.6 | 195.6 | 0.088 | 2537 |
| dnv_nogate | fio | rand-read-4k | 32 | 138096 | 539.4 | 230.4 | 309.2 | 350.2 | 0.991 | 136.5 |
| dnv_nogate | fio | rand-read-4k | 128 | 414878 † | 1621 | 301.1 | 428.0 | 501.8 | 3.72 | 51.0 |
| dnv_nogate | fio | rand-write-4k | 1 | 17898 | 69.9 | 52.0 | 90.6 | 134.1 | 0.24 | 1021 |
| dnv_nogate | fio | rand-write-4k | 32 | 148366 | 579.6 | 214.0 | 337.9 | 407.6 | 0.882 | 126.8 |
| dnv_nogate | fio | rand-write-4k | 128 | 220584 | 861.7 | 577.5 | 675.8 | 774.1 | 2.4 | 90.0 |
| dnv_nogate | fio | first-write-4k | 1 | 1928 | 7.53 | 493.6 | 626.7 | 2441 | 0.078 | 10341 |
| dnv_nogate | fio | first-write-4k | 32 | 2210 | 8.63 | 13828 | 26870 | 30015 | 0.098 | 9094 |
| dnv_nogate | fio | overwrite-4k | 1 | 17809 | 69.6 | 52.0 | 89.6 | 132.1 | 0.165 | 1890 |
| dnv_nogate | fio | overwrite-4k | 32 | 146286 | 571.4 | 214.0 | 346.1 | 456.7 | 0.183 | 1162 |
| dnv_nogate | fio | fill-128k | 32 | 8899 | 1112 | 3293 | 7832 | 11076 | 0.729 | 2150 |
| dnv_slices4 | fio | rand-read-4k | 1 | 7079 | 27.6 | 146.4 | 156.7 | 197.6 | 0.092 | 2559 |
| dnv_slices4 | fio | rand-read-4k | 32 | 115064 | 449.5 | 276.5 | 354.3 | 399.4 | 1 | 162.2 |
| dnv_slices4 | fio | rand-read-4k | 128 | 312325 † | 1220 | 403.5 | 544.8 | 618.5 | 3.47 | 65.5 |
| dnv_slices4 | fio | rand-write-4k | 1 | 17723 | 69.2 | 52.5 | 90.6 | 136.2 | 0.247 | 1029 |
| dnv_slices4 | fio | rand-write-4k | 32 | 130911 | 511.4 | 244.7 | 374.8 | 428.0 | 0.955 | 142.9 |
| dnv_slices4 | fio | rand-write-4k | 128 | 220584 † | 861.7 | 577.5 | 684.0 | 757.8 | 3.04 | 89.6 |
| dnv_slices4 | fio | first-write-4k | 1 | 1904 | 7.44 | 497.7 | 634.9 | 2540 | 0.083 | 10291 |
| dnv_slices4 | fio | first-write-4k | 32 | 2284 | 8.92 | 13566 | 27394 | 33817 | 0.101 | 8918 |
| dnv_slices4 | fio | overwrite-4k | 1 | 17598 | 68.7 | 53.0 | 89.6 | 138.2 | 0.167 | 2122 |
| dnv_slices4 | fio | overwrite-4k | 32 | 131072 | 512.0 | 244.7 | 374.8 | 428.0 | 0.241 | 902.1 |
| dnv_slices4 | fio | fill-128k | 32 | 8893 | 1112 | 3260 | 8028 | 11469 | 0.708 | 2156 |
| dnv_md_inline | fio | rand-read-4k | 1 | 7367 | 28.8 | 140.3 | 152.6 | 193.5 | 0.089 | 2458 |
| dnv_md_inline | fio | rand-read-4k | 32 | 136819 | 534.5 | 232.4 | 309.2 | 350.2 | 0.991 | 137.7 |
| dnv_md_inline | fio | rand-read-4k | 128 | 442562 | 1729 | 284.7 | 411.6 | 485.4 | 3.72 | 47.6 |
| dnv_md_inline | fio | rand-write-4k | 1 | 17848 | 69.7 | 52.0 | 89.6 | 134.1 | 0.24 | 1024 |
| dnv_md_inline | fio | rand-write-4k | 32 | 146184 | 571.0 | 218.1 | 337.9 | 415.7 | 0.885 | 128.5 |
| dnv_md_inline | fio | rand-write-4k | 128 | 220584 | 861.7 | 577.5 | 684.0 | 749.6 | 2.25 | 89.4 |
| dnv_md_inline | fio | first-write-4k | 1 | 1911 | 7.47 | 497.7 | 634.9 | 2376 | 0.079 | 10510 |
| dnv_md_inline | fio | first-write-4k | 32 | 2214 | 8.65 | 13959 | 26870 | 30802 | 0.099 | 9019 |
| dnv_md_inline | fio | overwrite-4k | 1 | 17789 | 69.5 | 52.0 | 90.6 | 134.1 | 0.161 | 2087 |
| dnv_md_inline | fio | overwrite-4k | 32 | 146286 | 571.4 | 214.0 | 337.9 | 553.0 | 0.199 | 900.9 |
| dnv_md_inline | fio | fill-128k | 32 | 8893 | 1112 | 3293 | 7832 | 10945 | 0.736 | 2148 |
| dnv_cluster4m | fio | rand-read-4k | 1 | 7138 | 27.9 | 146.4 | 154.6 | 195.6 | 0.089 | 2536 |
| dnv_cluster4m | fio | rand-read-4k | 32 | 137235 | 536.1 | 230.4 | 309.2 | 350.2 | 0.991 | 137.3 |
| dnv_cluster4m | fio | rand-read-4k | 128 | 416441 † | 1627 | 301.1 | 428.0 | 497.7 | 3.72 | 50.7 |
| dnv_cluster4m | fio | rand-write-4k | 1 | 17792 | 69.5 | 52.0 | 90.6 | 136.2 | 0.242 | 1026 |
| dnv_cluster4m | fio | rand-write-4k | 32 | 146009 | 570.4 | 218.1 | 342.0 | 423.9 | 0.883 | 128.7 |
| dnv_cluster4m | fio | rand-write-4k | 128 | 220584 | 861.7 | 577.5 | 675.8 | 757.8 | 2.42 | 89.9 |
| dnv_cluster4m | fio | first-write-4k | 1 | 567.0 | 2.21 | 1597 | 4047 | 8159 | 0.024 | 35642 |
| dnv_cluster4m | fio | first-write-4k | 32 | 573.5 | 2.24 | 53740 | 78119 | 98042 | 0.027 | 35566 |
| dnv_cluster4m | fio | overwrite-4k | 1 | 17732 | 69.3 | 52.5 | 89.6 | 132.1 | 0.078 | 4888 |
| dnv_cluster4m | fio | overwrite-4k | 32 | 146286 | 571.4 | 216.1 | 333.8 | 448.5 | 0.053 | 4773 |
| dnv_cluster4m | fio | fill-128k | 32 | 8906 | 1113 | 3228 | 7569 | 10945 | 0.527 | 2133 |
| dnv_floor | fio | rand-read-4k | 1 | 7286 | 28.5 | 142.3 | 152.6 | 154.6 | 0.098 | 2486 |
| dnv_floor | fio | rand-read-4k | 32 | 137608 | 537.5 | 228.4 | 329.7 | 387.1 | 0.955 | 137.4 |
| dnv_floor | fio | rand-read-4k | 128 | 328976 | 1285 | 378.9 | 561.2 | 659.5 | 2.04 | 61.6 |
| dnv_floor | fio | rand-write-4k | 1 | 19547 | 76.4 | 47.4 | 58.1 | 126.5 | 0.217 | 934.0 |
| dnv_floor | fio | rand-write-4k | 32 | 177312 | 692.6 | 175.1 | 292.9 | 346.1 | 0.789 | 107.0 |
| dnv_floor | fio | rand-write-4k | 128 | 220584 | 861.7 | 577.5 | 667.6 | 733.2 | 1.55 | 89.5 |
| dnv_floor | fio | seq-read-128k | 32 | 18741 | 2343 | 1712 | 1876 | 1909 | 0.995 | 995.9 |
| dnv_floor | fio | seq-write-128k | 32 | 17231 | 2154 | 1843 | 3293 | 7897 | 0.967 | 1087 |
| dnv_floor | fio | first-write-4k | 1 | 12172 | 47.5 | 77.3 | 132.1 | 164.9 | 0.232 | 2556 |
| dnv_floor | fio | first-write-4k | 32 | 25842 | 101.0 | 1221 | 1368 | 1729 | 0.345 | 1666 |
| dnv_floor | fio | overwrite-4k | 1 | 19505 | 76.2 | 47.4 | 58.1 | 127.5 | 0.144 | 1957 |
| dnv_floor | fio | overwrite-4k | 32 | 176172 | 688.2 | 175.1 | 297.0 | 432.1 | 0.138 | 1136 |
| dnv_floor | fio | fill-128k | 32 | 18387 | 2298 | 1630 | 3752 | 7700 | 0.939 | 1079 |
| dnv_floor | spdk | rand-read-4k | 1 | 7424 | 29.0 | 143.4 | 163.1 | 227.4 | 0.099 | 2560 |
| dnv_floor | spdk | rand-read-4k | 32 | 144460 | 564.3 | 218.9 | 317.8 | 378.5 | 0.957 | 131.5 |
| dnv_floor | spdk | rand-read-4k | 128 | 332754 | 1300 | 384.2 | 570.6 | 675.2 | 1.45 | 66.1 |
| dnv_floor | spdk | rand-write-4k | 1 | 23919 | 93.4 | 41.0 | 51.9 | 121.5 | 0.254 | 794.4 |
| dnv_floor | spdk | rand-write-4k | 32 | 195204 | 762.5 | 161.7 | 259.9 | 303.7 | 0.746 | 97.3 |
| dnv_floor | spdk | rand-write-4k | 128 | 220583 | 861.6 | 581.9 | 675.2 | 740.1 | 1.02 | 99.7 |
| stock_forklvol | fio | rand-read-4k | 1 | 7339 | 28.7 | 142.3 | 150.5 | 154.6 | 0.096 | 2195 |
| stock_forklvol | fio | rand-read-4k | 32 | 141139 | 551.3 | 224.3 | 301.1 | 342.0 | 0.988 | 119.6 |
| stock_forklvol | fio | rand-read-4k | 128 | 448187 | 1751 | 280.6 | 407.6 | 481.3 | 3.62 | 42.9 |
| stock_forklvol | fio | rand-write-4k | 1 | 18053 | 70.5 | 51.5 | 89.6 | 134.1 | 0.234 | 901.4 |
| stock_forklvol | fio | rand-write-4k | 32 | 155439 | 607.2 | 203.8 | 325.6 | 395.3 | 0.878 | 108.4 |
| stock_forklvol | fio | rand-write-4k | 128 | 220584 | 861.7 | 577.5 | 684.0 | 757.8 | 2.13 | 80.5 |
| stock_forklvol | fio | first-write-4k | 1 | 11070 | 43.2 | 85.5 | 158.7 | 175.1 | 0.323 | 2172 |
| stock_forklvol | fio | first-write-4k | 32 | 22693 | 88.6 | 1401 | 1565 | 1909 | 0.485 | 1595 |
| stock_forklvol | fio | overwrite-4k | 1 | 17985 | 70.2 | 51.5 | 90.6 | 132.1 | 0.157 | 1755 |
| stock_forklvol | fio | overwrite-4k | 32 | 154566 | 603.8 | 205.8 | 325.6 | 423.9 | 0.188 | 837.4 |
| stock_forklvol | fio | fill-128k | 32 | 13869 | 1734 | 2277 | 3293 | 8454 | 0.989 | 1261 |
| kernel_slices4 | fio | rand-read-4k | 1 | 7435 | 29.0 | 138.2 | 150.5 | 158.7 | - | 27.1 |
| kernel_slices4 | fio | rand-read-4k | 32 | 54104 | 211.3 | 585.7 | 725.0 | 790.5 | - | 20.2 |
| kernel_slices4 | fio | rand-read-4k | 128 | 221540 | 865.4 | 569.3 | 733.2 | 790.5 | - | 20.1 |
| kernel_slices4 | fio | rand-write-4k | 1 | 16362 | 63.9 | 55.6 | 89.6 | 138.2 | - | 40.2 |
| kernel_slices4 | fio | rand-write-4k | 32 | 38820 | 151.6 | 823.3 | 1057 | 1188 | - | 27.7 |
| kernel_slices4 | fio | rand-write-4k | 128 | 160362 | 626.4 | 790.5 | 1044 | 1155 | - | 27.1 |
| kernel_slices4 | fio | first-write-4k | 1 | 1141 | 4.46 | 864.3 | 987.1 | 1319 | - | 1240 |
| kernel_slices4 | fio | first-write-4k | 32 | 2300 | 8.99 | 13304 | 30540 | 38535 | - | 1338 |
| kernel_slices4 | fio | overwrite-4k | 1 | 16079 | 62.8 | 55.6 | 116.2 | 232.4 | - | 465.7 |
| kernel_slices4 | fio | overwrite-4k | 32 | 38917 | 152.0 | 815.1 | 1106 | 2114 | - | 449.8 |
| kernel_slices4 | fio | fill-128k | 32 | 8909 | 1114 | 3523 | 7832 | 11207 | - | 319.7 |

### 3.4 The raw drive, with and without the adapter; the device floors

The raw case's random points on the bare drive (512-byte blocks) and through `dnv_blk4k` over the
same range, one repetition each (the bare rows' other columns are in sections 3.1 and 3.2):

| Host | Point | QD | IOPS, bare | IOPS, `dnv_blk4k` | MiB/s, `dnv_blk4k` | p50 us, `dnv_blk4k` | p99 us, bare | p99 us, `dnv_blk4k` | p99.9 us, `dnv_blk4k` | CPU us/IO, bare | CPU us/IO, `dnv_blk4k` |
|---|---|---|---|---|---|---|---|---|---|---|---|
| fio | rand-read-4k | 1 | 8076 | 8157 | 31.9 | 128.5 | 152.6 | 138.2 | 142.3 | 262.4 | 259.9 |
| fio | rand-read-4k | 32 | 160662 | 160007 | 625.0 | 195.6 | 297.0 | 301.1 | 362.5 | 19.1 | 19.1 |
| fio | rand-read-4k | 128 | 331851 | 330723 | 1292 | 374.8 | 561.2 | 561.2 | 667.6 | 12.8 | 12.9 |
| fio | rand-write-4k | 1 | 24225 | 24469 | 95.6 | 37.6 | 48.4 | 47.9 | 117.2 | 96.6 | 94.6 |
| fio | rand-write-4k | 32 | 222926 | 223422 | 872.7 | 134.1 | 226.3 | 226.3 | 297.0 | 14.4 | 14.4 |
| fio | rand-write-4k | 128 | 220585 | 220585 | 861.7 | 577.5 | 667.6 | 667.6 | 733.2 | 16.7 | 16.7 |
| spdk | rand-read-4k | 1 | 8401 | 8374 | 32.7 | 128.5 | 135.6 | 136.3 | 139.1 | 357.1 | 358.4 |
| spdk | rand-read-4k | 32 | 172301 | 169627 | 662.6 | 186.4 | 286.7 | 292.4 | 355.9 | 17.4 | 17.7 |
| spdk | rand-read-4k | 128 | 337210 | 337251 | 1317 | 381.4 | 581.9 | 579.1 | 683.6 | 17.8 | 17.8 |
| spdk | rand-write-4k | 1 | 31139 | 31563 | 123.3 | 30.7 | 41.7 | 41.1 | 114.4 | 96.4 | 95.1 |
| spdk | rand-write-4k | 32 | 220581 | 220581 | 861.6 | 142.7 | 233.1 | 233.1 | 302.3 | 13.6 | 13.6 |
| spdk | rand-write-4k | 128 | 220583 | 220583 | 861.6 | 587.6 | 675.2 | 672.3 | 740.1 | 27.2 | 27.2 |

Through the adapter the IOPS are 0.98 to 1.01 of the bare drive's and the CPU per IO 0.98 to 1.02
(computed). The device floors at QD 32 (`spdk-pcie`: SPDK's driver on the drive; `fio-dev`: fio on
the drive under the kernel driver):

| Host | Point | IOPS | MiB/s | p50 | p99 | p99.9 | CPU us/IO |
|---|---|---|---|---|---|---|---|
| spdk-pcie | floor-rand-read-4k | 200676 | 783.9 | 156.8 | 268.4 | 337.6 | 4.99 |
| spdk-pcie | floor-rand-write-4k | 220581 | 861.6 | 142.7 | 234.5 | 300.9 | 4.54 |
| fio-dev | floor-rand-read-4k | 194020 | 757.9 | 160.8 | 268.3 | 337.9 | 1.66 |
| fio-dev | floor-rand-write-4k | 220584 | 861.7 | 140.3 | 228.4 | 305.2 | 1.71 |

The drive-sanity check (`perf/aws/drive_sanity.py`) holds the raw drive to half of the documented
figures: the best read 337210 IOPS (rand-read-4k, `spdk_nvme_perf`, QD 128) against 200,000, the best
write 222926 (rand-write-4k, fio, QD 32) against 110,000: PASS.

### 3.5 IOPS per CN core

`x_cores_stock` (stock) and `x_cores_dnv` (`dnv_base`'s configuration) put the primary CN on 1, 2, 4
and 8 cores; each count runs random reads and writes at QD 128 and 256 on the filled volume, host
fio, one repetition. IOPS per CN core is the IO rate divided by CN busy; the ratio is computed.

| CN cores | Point | QD | stock IOPS | stock per CN core | dnv IOPS | dnv per CN core | dnv / stock |
|---|---|---|---|---|---|---|---|
| 1 | rand-read-4k | 128 | 176461 | 177170 | 161505 | 163632 | 0.92 |
| 1 | rand-read-4k | 256 | 169494 | 170175 | 155732 | 157783 | 0.93 |
| 1 | rand-write-4k | 128 | 198435 | 199032 | 163276 | 164759 | 0.83 |
| 1 | rand-write-4k | 256 | 195697 | 196090 | 159690 | 160331 | 0.82 |
| 2 | rand-read-4k | 128 | 363845 | 182653 | 339146 | 171372 | 0.94 |
| 2 | rand-read-4k | 256 | 401605 | 201407 | 358720 | 180807 | 0.90 |
| 2 | rand-write-4k | 128 | 220585 | 130833 | 220585 | 122957 | 0.94 |
| 2 | rand-write-4k | 256 | 220585 | 144551 | 220581 | 128469 | 0.89 |
| 4 | rand-read-4k | 128 | 449579 | 124537 | 416977 † | 112941 | 0.91 |
| 4 | rand-read-4k | 256 | 592796 | 159311 | 557323 † | 145098 | 0.91 |
| 4 | rand-write-4k | 128 | 220584 | 105140 | 220584 | 92064 | 0.88 |
| 4 | rand-write-4k | 256 | 220580 | 118719 | 220581 | 99585 | 0.84 |
| 8 | rand-read-4k | 128 | 450905 | 125286 | 414672 † | 111741 | 0.89 |
| 8 | rand-read-4k | 256 | 609680 | 127202 | 542888 † | 125320 | 0.99 |
| 8 | rand-write-4k | 128 | 220584 | 105644 | 220585 | 90963 | 0.86 |
| 8 | rand-write-4k | 256 | 220581 | 111405 | 220581 | 94185 | 0.85 |

The whole box's CPU per IO at QD 128, one CN core: stock 57.0 and 53.4 us (read, write), dnv 74.7
and 78.7 us; at 8 CN cores stock 42.7 and 80.4 us, dnv 50.9 and 89.9 us. The other columns of the
sweep's rows (the IOPS are in the table above):

| Config | CN cores | Point | QD | MiB/s | p50 | p99 | p99.9 | CN busy | CPU us/IO |
|---|---|---|---|---|---|---|---|---|---|
| x_cores_stock | 1 | rand-read-4k | 128 | 689.3 | 725.0 | 880.6 | 921.6 | 0.996 | 57.0 |
| x_cores_stock | 1 | rand-read-4k | 256 | 662.1 | 1466 | 2023 | 2040 | 0.996 | 60.0 |
| x_cores_stock | 1 | rand-write-4k | 128 | 775.1 | 618.5 | 1004 | 1171 | 0.997 | 53.4 |
| x_cores_stock | 1 | rand-write-4k | 256 | 764.5 | 1303 | 2007 | 2179 | 0.998 | 55.6 |
| x_cores_stock | 2 | rand-read-4k | 128 | 1421 | 346.1 | 473.1 | 544.8 | 1.99 | 33.6 |
| x_cores_stock | 2 | rand-read-4k | 256 | 1569 | 626.7 | 1020 | 1044 | 1.99 | 31.0 |
| x_cores_stock | 2 | rand-write-4k | 128 | 861.7 | 577.5 | 684.0 | 757.8 | 1.69 | 52.4 |
| x_cores_stock | 2 | rand-write-4k | 256 | 861.7 | 1122 | 2007 | 2998 | 1.53 | 51.0 |
| x_cores_stock | 4 | rand-read-4k | 128 | 1756 | 276.5 | 403.5 | 477.2 | 3.61 | 33.9 |
| x_cores_stock | 4 | rand-read-4k | 256 | 2316 | 395.3 | 1012 | 1044 | 3.72 | 26.7 |
| x_cores_stock | 4 | rand-write-4k | 128 | 861.7 | 577.5 | 684.0 | 806.9 | 2.1 | 62.3 |
| x_cores_stock | 4 | rand-write-4k | 256 | 861.7 | 1122 | 2007 | 2998 | 1.86 | 60.6 |
| x_cores_stock | 8 | rand-read-4k | 128 | 1761 | 276.5 | 403.5 | 477.2 | 3.6 | 42.7 |
| x_cores_stock | 8 | rand-read-4k | 256 | 2382 | 383.0 | 1012 | 1044 | 4.79 | 32.8 |
| x_cores_stock | 8 | rand-write-4k | 128 | 861.7 | 577.5 | 684.0 | 757.8 | 2.09 | 80.4 |
| x_cores_stock | 8 | rand-write-4k | 256 | 861.7 | 1122 | 2007 | 2998 | 1.98 | 78.7 |
| x_cores_dnv | 1 | rand-read-4k | 128 | 630.9 | 790.5 | 954.4 | 1012 | 0.987 | 74.7 |
| x_cores_dnv | 1 | rand-read-4k | 256 | 608.4 | 1614 | 2023 | 2114 | 0.987 | 77.5 |
| x_cores_dnv | 1 | rand-write-4k | 128 | 637.8 | 766.0 | 1139 | 1303 | 0.991 | 78.7 |
| x_cores_dnv | 1 | rand-write-4k | 256 | 623.8 | 1417 | 2277 | 2998 | 0.996 | 77.0 |
| x_cores_dnv | 2 | rand-read-4k | 128 | 1325 | 370.7 | 501.8 | 569.3 | 1.98 | 41.2 |
| x_cores_dnv | 2 | rand-read-4k | 256 | 1401 | 708.6 | 1020 | 1044 | 1.98 | 39.4 |
| x_cores_dnv | 2 | rand-write-4k | 128 | 861.7 | 577.5 | 667.6 | 749.6 | 1.79 | 61.4 |
| x_cores_dnv | 2 | rand-write-4k | 256 | 861.7 | 1106 | 2007 | 2933 | 1.72 | 61.0 |
| x_cores_dnv | 4 | rand-read-4k | 128 | 1629 | 301.1 | 428.0 | 497.7 | 3.69 | 41.0 |
| x_cores_dnv | 4 | rand-read-4k | 256 | 2177 | 423.9 | 1012 | 1044 | 3.84 | 31.6 |
| x_cores_dnv | 4 | rand-write-4k | 128 | 861.7 | 577.5 | 675.8 | 757.8 | 2.4 | 71.8 |
| x_cores_dnv | 4 | rand-write-4k | 256 | 861.7 | 1106 | 2007 | 2023 | 2.21 | 71.4 |
| x_cores_dnv | 8 | rand-read-4k | 128 | 1620 | 301.1 | 428.0 | 501.8 | 3.71 | 50.9 |
| x_cores_dnv | 8 | rand-read-4k | 256 | 2121 | 436.2 | 1020 | 1044 | 4.33 | 39.7 |
| x_cores_dnv | 8 | rand-write-4k | 128 | 861.7 | 577.5 | 675.8 | 749.6 | 2.42 | 89.9 |
| x_cores_dnv | 8 | rand-write-4k | 256 | 861.7 | 1106 | 2007 | 2900 | 2.34 | 89.3 |

### 3.6 Snapshot, degraded, rebuilding, replace and md check

- **snapshot-pause:** the longest QD 1 write across a snapshot. **after-snapshot:** random 4 KiB
  writes at QD 32, or sequential 128 KiB writes at QD 32, for 60 s right after a snapshot; no stack
  reached 90 % of its overwrite rate (its rand-write-4k QD 32 figure, or its seq-write-128k) within
  the run (`dnv_cluster4m` runs no seq-write-128k point, so its sequential row had no rate to
  reach).

| Stack | snapshot-pause | after-snapshot-4k: IOPS (the first 5 s) | after-snapshot-4k p50, p99 | after-snapshot-seq-128k: MiB/s (the first 5 s) |
|---|---|---|---|---|
| kernel | 0.0338 s | 1728 (890.2) | 11076, 54264 us | 576.8 (568.7) |
| stock | 0.0027 s | 1402 (820.0) | 39584, 42205 us | 722.1 (721.0) |
| dnv_base | 0.041 s | 1358 (788.0) | 40108, 43254 us | 712.1 (713.3) |
| dnv_cluster4m | 0.0507 s | 958.7 (278.8) | 106.0, 124256 us | 724.6 (723.5) |

The QD 1 writer across the snapshot, over its whole run:

| Stack | IOPS | MiB/s | p50 | p99 | p99.9 | CN busy | CPU us/IO |
|---|---|---|---|---|---|---|---|
| kernel | 6069 | 23.7 | 54.5 | 2867 | 3424 | - | 105.0 |
| stock | 7102 | 27.7 | 51.5 | 1827 | 1991 | 0.221 | 2295 |
| dnv_base | 7018 | 27.4 | 52.5 | 1827 | 1991 | 0.227 | 2606 |
| dnv_cluster4m | 8881 | 34.7 | 52.0 | 5079 | 5734 | 0.214 | 2064 |

Every column of the after-snapshot rows; "mean" is the rate over the 60 s run, and the rate to reach
is 90 % of the one in the last column:

| Stack | Point | IOPS | MiB/s | p50 | p99 | p99.9 | CN busy | CPU us/IO | The first 5 s, mean | The overwrite rate |
|---|---|---|---|---|---|---|---|---|---|---|
| kernel | after-snapshot-4k | 1728 | 6.75 | 11076 | 54264 | 66847 | - | 731.3 | 890.2, 1728.5 IOPS | 44986.18 IOPS |
| stock | after-snapshot-4k | 1402 | 5.48 | 39584 | 42205 | 43254 | 0.328 | 11622 | 820.0, 1402.5 IOPS | 157062.75 IOPS |
| dnv_base | after-snapshot-4k | 1358 | 5.3 | 40108 | 43254 | 43778 | 0.325 | 13468 | 788.0, 1358.5 IOPS | 145149.4 IOPS |
| dnv_cluster4m | after-snapshot-4k | 958.7 | 3.75 | 106.0 | 124256 | 128451 | 0.292 | 19033 | 278.8, 960.1 IOPS | 146009.45 IOPS |
| kernel | after-snapshot-seq-128k | 4615 | 576.8 | 6849 | 10420 | 11862 | - | 393.2 | 568.7, 577.0 MiB/s | 954.5 MiB/s |
| stock | after-snapshot-seq-128k | 5777 | 722.1 | 5472 | 6455 | 11600 | 0.754 | 2913 | 721.0, 722.4 MiB/s | 1742.4 MiB/s |
| dnv_base | after-snapshot-seq-128k | 5697 | 712.1 | 5538 | 6455 | 11338 | 0.759 | 3298 | 713.3, 712.4 MiB/s | 1695.6 MiB/s |
| dnv_cluster4m | after-snapshot-seq-128k | 5797 | 724.6 | 5472 | 6783 | 11207 | 0.53 | 3206 | 723.5, 724.9 MiB/s | none |

- **Degraded** (one leg out: in `dnv_base` data group 0's last leg, held out for the four points,
  then re-added and caught up, which took 259.2 s), QD 32, host fio:

| Stack | Point | IOPS | MiB/s | p50 | p99 | p99.9 | CN busy | CPU us/IO |
|---|---|---|---|---|---|---|---|---|
| kernel | rand-read-4k | 75731 | 295.8 | 411.6 | 684.0 | 766.0 | - | 24.0 |
| stock | rand-read-4k | 139439 | 544.7 | 224.3 | 325.6 | 378.9 | 0.942 | 121.3 |
| dnv_base | rand-read-4k | 136295 | 532.4 | 230.4 | 333.8 | 391.2 | 0.961 | 138.6 |
| kernel | rand-write-4k | 51793 | 202.3 | 473.1 | 1925 | 33817 | - | 23.1 |
| stock | rand-write-4k | 187476 | 732.3 | 164.9 | 272.4 | 317.4 | 0.796 | 90.9 |
| dnv_base | rand-write-4k | 175709 | 686.4 | 177.2 | 297.0 | 346.1 | 0.812 | 107.9 |
| kernel | seq-read-128k | 12026 | 1503 | 2671 | 3588 | 3916 | - | 89.3 |
| stock | seq-read-128k | 14038 | 1755 | 2245 | 3424 | 3883 | 0.717 | 1179 |
| dnv_base | seq-read-128k | 14343 | 1793 | 2179 | 3359 | 3785 | 0.759 | 1294 |
| kernel | seq-write-128k | 11697 | 1462 | 2507 | 3162 | 4555 | - | 90.9 |
| stock | seq-write-128k | 17276 | 2160 | 1843 | 3228 | 7635 | 0.959 | 969.2 |
| dnv_base | seq-write-128k | 17323 | 2165 | 1843 | 3326 | 7832 | 0.979 | 1082 |

- **Rebuilding:** host IO at QD 32 during the copy, then the copy itself, rate unlimited and capped
  at 500 MiB/s (each copy of the same size). A third drive takes the new leg: in `dnv_base` `dn4`
  for the unlimited copy and `dn3` for the capped one, in the kernel stack DN 3.

| Stack | rand-write-4k during the copy | rand-read-4k during the copy | Copy, unlimited | Copy, capped |
|---|---|---|---|---|
| kernel | 39519 IOPS | 58234 IOPS | 714.0 MiB/s, 131072 MiB in 183.6 s | 494.1 MiB/s, 265.3 s |
| stock | 128193 IOPS | 104902 IOPS | 956.2 MiB/s, 133136.0 MiB in 139.2 s | 499.1 MiB/s, 266.7 s |
| dnv_base | 120645 IOPS | 134030 IOPS | 341.5 MiB/s, 114832.0 MiB in 336.3 s | 345.7 MiB/s, 332.2 s |

The host IO during the copy, every column:

| Stack | Point | IOPS | MiB/s | p50 | p99 | p99.9 | CN busy | CPU us/IO |
|---|---|---|---|---|---|---|---|---|
| kernel | rand-write-4k | 39519 | 154.4 | 741.4 | 2802 | 4424 | - | 42.4 |
| stock | rand-write-4k | 128193 | 500.8 | 216.1 | 569.3 | 667.6 | 0.813 | 135.0 |
| dnv_base | rand-write-4k | 120645 | 471.3 | 257.0 | 378.9 | 675.8 | 0.924 | 156.9 |
| kernel | rand-read-4k | 58234 | 227.5 | 489.5 | 1499 | 1958 | - | 28.4 |
| stock | rand-read-4k | 104902 | 409.8 | 248.8 | 708.6 | 1036 | 0.856 | 161.8 |
| dnv_base | rand-read-4k | 134030 | 523.5 | 234.5 | 346.1 | 460.8 | 0.986 | 142.1 |

- **replace_leg** (`dnv_base`, no host load; data group 0's second leg moved from `dn2` to `dn4`,
  then back, the move back untimed): at fill 0 % (the slice store 0.0 % used),
  0.0 MiB copied in 0.167 s; at fill 50 % (25.0 % used), 32768.0 MiB at 370.6 MiB/s in 88.4 s; at
  fill 100 % (50.0 % used), 65536.0 MiB at 370.1 MiB/s in 177.1 s.
- **The md check** (kernel stack, a full scan at md's default speeds, `speed_limit_min` and
  `speed_limit_max`): 194.5 MiB/s, 673.9 s.
- **Rows the table does not have:** neither stock raid1 nor the kernel stack has a replace (their
  rebuild is the copy above; `mdadm --replace` is md's); neither stock SPDK nor the kernel stack has
  a failover of its own (neither has agents); the kernel stack has no lvol store, so no dirty load;
  md's bitmap resync needs a crash of the box, so the kernel stack's resync figure is md's full-scan
  rate above, not a bitmap resync time.

### 3.7 Bring-up and teardown

| Case | Bring-up | Teardown | Case | Bring-up | Teardown |
|---|---|---|---|---|---|
| raw | 0.939 s | 0.277 s | dnv_zoa_off | 44.3 s | 3.88 s |
| stock | 29.3 s | 2.58 s | dnv_legs1 | 43.9 s | 3.52 s |
| stock_forklvol | 29.2 s | 2.45 s | dnv_legs3 | 45.3 s | 4.24 s |
| kernel | 1.94 s | 2.63 s | dnv_nogate | 44.4 s | 3.24 s |
| kernel (the smoke) | 1.86 s | 1.68 s | dnv_slices4 | 45.3 s | 4.81 s |
| kernel_slices4 | 7.64 s | 6.18 s | dnv_md_inline | 44.2 s | 3.64 s |
| dnv_base | 44.5 s | 4.16 s | dnv_cluster4m | 44.5 s | 3.83 s |
| dnv_floor | 43.2 s | 2.92 s | x_cores_stock | 29.1 s | 2.45 s |
| x_failover | 44.4 s | 3.05 s | x_cores_dnv | 44.4 s | 3.96 s |
| x_resync | 43.9 s | 3.88 s | x_unclean | 4.79 s | 0.295 s |

A dnv bring-up formats the four DN disks one after another (about 6 s each; `dn3` and `dn4` too,
though a case of two legs puts no leg on them), waits one lease
(11.6 s) and makes the pool (the DNs' part 24.4 s, the CNs' 13.3 s); a stock bring-up formats the
four disks too and has no lease wait. `x_unclean`'s bring-up only starts the processes. The core
sweeps' bring-up is the first stack's (one CN core) and their teardown the longest of the four.

### 3.8 What stands out

- **The write ceiling.** Every rand-write-4k row at QD 128 of an SPDK stack but the core sweep's at
  one CN core (stock 198435, dnv 163276) reads 220580 to 220585 IOPS on 1, 2 or 3 drives: the
  drives' documented 220,000. The kernel stack reads 174040 there, `kernel_slices4` 160362. No read
  from one drive reaches the documented 400,000 (the best 337251, through the adapter); every row
  above 400,000 reads from two or three drives, and none reaches two drives' 800,000.
- **DN-bound rows.** 13 rows, 12 of them dnv rows and 11 of those random reads at QD 128 or 256;
  the other two are `raw`'s seq-read-128k (its DN reactor at 0.9053, just over the mark) and
  `dnv_slices4`'s rand-write-4k at QD 128, the one DN-bound write. Every dnv configuration that
  keeps the store's metadata on a mirror of its own has a DN-bound random read at QD 128 but
  `dnv_legs3` (three DNs); `x_cores_dnv` has it only at 4 and 8 CN cores. In them a DN's load sits
  on one of its two cores (busy per core: `dnv_legs1` dn1 0.9945 and 0.0; `dnv_nogate` dn1 0.9812
  and 0.0, dn2 0.9709 and 0.0; `dnv_slices4`'s write dn1 0.9792 and 0.0, dn2 0.9774 and 0.0;
  `x_cores_dnv` at 8 cores dn1 0.9809 and 0.0, dn2 0.9726 and 0.0; `dnv_base` dn1 0.9766 and 0.0
  but dn2 0.4656 and 0.475); in rows at similar rates without the mark each DN's load is split over
  both cores (stock dn1 0.4726 and 0.4619, dn2 0.4613 and 0.4656; `dnv_md_inline` dn1 0.4715 and
  0.4647, dn2 0.458 and 0.464; `dnv_floor` dn1 0.4996 and 0.4945). The configurations with metadata
  on a mirror of its own keep each DN's load on one core in rows below the mark too (`dnv_legs3`'s
  read at QD 128: 0.8876, 0.855 and 0.8513; `x_cores_dnv` at 2 CN cores, QD 128: dn1 0.5718;
  `dnv_zoa_off`'s rand-write-4k at QD 128: dn1 0.8049; the other core at 0.0 in each).
- **The CN and the host.** At QD 128 (four fio jobs) the CN's load sits on four of its eight
  reactors in every stock and dnv point (`dnv_base`: 0.9351, 0.9256, 0.9286 and 0.9324 on CPUs 14
  and 16 to 18, the other four idle), so 8 CN cores give about the IOPS of 4 in the core sweep. No
  row is host-bound: fio's highest CPU share of any point is 0.519 (`raw`, rand-write-4k at QD 32
  through the adapter); `spdk_nvme_perf`'s points report none.
- **Degraded faster than healthy.** With one leg out, random writes at QD 32 are faster than
  healthy (stock 187476 against 157063, `dnv_base` 175709 against 145149, kernel 51793 against
  44986), and so are sequential writes and the kernel stack's random reads (75731 against 62289).
- **dnv's rebuild copy is no faster without the cap** (341.5 against 345.7 MiB/s); `replace_leg`
  with no host load copies at 370 MiB/s.
- **Repeated figures on the sized points.** A sized point is 16384 IOs (4096 at 4 MiB clusters) and
  fio times it in whole milliseconds, so different cases can print the same IOPS (overwrite-4k QD
  32: 146286 in four dnv cases, 154566 in stock and `stock_forklvol`; first-write-4k QD 32: 22693 in
  both stock cases; first-write-4k QD 1: 11063 in stock and `dnv_zoa_off`) or a round one
  (overwrite-4k QD 32: 131072 in `dnv_slices4`). Their CPU columns cover a window longer than the
  IOs: stock's overwrite-4k QD 32 ran 106 ms in fio against a CPU window of 0.539 s, hence its CN
  busy 0.176 and 1077 CPU us/IO beside 0.875 and 107.3 at rand-write-4k QD 32.
- **A mirrored write reaches every leg:** the drives' written bytes at rand-write-4k QD 128 are
  63826538496 for `raw` (one drive), 64271212544 for `dnv_floor` (one leg), 128702668800 for stock
  and 128525287424 for `dnv_base` (two legs), 192602345472 for `dnv_legs3` (three legs).

### 3.9 How far two runs differ

A second run of the same build, layout and matrix on another box of the same type gave the `raw` and
kernel cases a second sample (IOPS of the same point, the second run against the first):

| Case | Points | Median difference | Largest | Points over 2 % |
|---|---|---|---|---|
| raw | 29 | 0.22 % | 1.32 % | 0 |
| kernel | 24 | 1.07 % | 10.39 % (degraded rand-read-4k QD 32: 75731, then 67861) | 8 |
| kernel_slices4 | 11 | 0.94 % | 2.95 % | 1 |

The points over 2 %, IOPS, host fio, QD 32 unless marked:

| Case | Point | First run | Second run | Difference |
|---|---|---|---|---|
| kernel | degraded-rand-read-4k | 75731 | 67861 | -10.4 % |
| kernel | rebuild-rand-read-4k | 58234 | 55582 | -4.6 % |
| kernel | rebuild-rand-write-4k | 39519 | 38108 | -3.6 % |
| kernel | degraded-rand-write-4k | 51793 | 50156 | -3.2 % |
| kernel_slices4 | rand-read-4k, QD 1 | 7435 | 7216 | -2.9 % |
| kernel | after-snapshot-4k | 1728 | 1685 | -2.5 % |
| kernel | rand-read-4k, QD 1 | 7603 | 7421 | -2.4 % |
| kernel | degraded-seq-write-128k | 11697 | 11423 | -2.3 % |
| kernel | degraded-seq-read-128k | 12026 | 11751 | -2.3 % |

The kernel case's unlimited rebuild copy took 183.6 s and 176.5 s, the capped one 265.3 s and
264.4 s, the md check 673.9 s and 674.5 s. The stock and dnv rows have one sample each. Inside the
run, the core sweeps at 8 CN cores repeat `stock`'s and `dnv_base`'s QD 128 random points: stock's
read came back within 0.1 % (450905 against 450828), dnv's 3.1 % lower (414672 against 428047), and
the writes stand at the drives' ceiling.

### 3.10 How to read these numbers

- One box, loopback only: no figure includes a real network.
- One run per point for every stock and dnv row: no error bars.
- High queue depths reach the drives' write ceiling (220,000 IOPS per drive), not the read one.
- New drives, far from full.
- No core set for the kernel stack: its work runs in kernel threads nobody pins, so the stacks are
  compared by the whole box's CPU time per IO and by latency, not by throughput on equal cores.
- SPDK's pollers look fully busy to the operating system; the "CN busy" column holds the true share.
  That is why an SPDK stack's CPU per IO at QD 1 is far above the kernel stack's.
- The adapter is under every SPDK stack and under none of the kernel's; section 3.4 shows its cost.
- 512-byte drives: the kernel stack's volumes have 512-byte blocks, the SPDK stacks' 4096.
- The drives lack Write Zeroes: zeroing a new cluster writes real zeros, in every stack that zeroes.
- 4 KiB atomicity rests on AWS's torn write prevention ([DECISIONS.md](DECISIONS.md) row 52), not on
  the drives' standard fields; the run supports no crash-consistency claim.

## 4. The questions, one by one

Each question the design left to measurement, and what answers it. "Lane" marks a pass-or-fail
result of the WSL2 lane (section 1.3, with its timers), "AWS" the AWS box (section 1.1), "VM" the
blobstore VM (section 1.4). A figure of the lab or the campaign marked "Lane" comes from runs in
which agent code of the lab's own, in Python, drove `dnv_tgt`, at the lane timers of section 1.3 (a
10 s lease, a 3 s leg deadline, ratio 100, the serial scan); one marked "Lane, Go agents" is a
figure of section 2.6, dnv's Go agents at the lab's defaults. What no setup measured is in
[open_questions.md](../open_questions.md) C2.

### 4.1 Failover and the store's load

- **The primary killed under write load, then every leg compared.**
  - Lane: the mirror harness's scenario `full_stack_standin` (a primary crashes during cluster
    allocations, the next one loads the store while the resync runs, the legs are compared byte by
    byte). The lab's leg cases read every leg raw after each operation and compare it per 1 MiB
    cluster; after a `kill -9` of the primary under load and the takeover, every raw compare is
    equal (`lab.md_leg_fail_readd` (c), `lab.data_leg_fail_readd` (d)). Every scenario of the
    campaign (`scripts/vm-run.sh campaign`, [DECISIONS.md](DECISIONS.md) row 128) ends with a raw
    compare of every group's legs.
  - Lane, Go agents (section 2.6): the campaign's `primary_kill` and `primary_stop`, the new
    primary optimized 7.31 and 7.30 s after the fault, no acknowledged write lost.
  - AWS: `x_resync` (section 2.5) kills the primary under random writes and the standby's mirrors
    equalize 4707 and 8450 regions; the case makes no compare of the legs. Stock raid1 does not
    resync after an unclean stop.
- **A deposed primary torn down under faults, with and without a held gate.**
  - Lane: `lab.deposed_primary` (a) to (d): the deposed teardown (the mirrors frozen, the listener
    inaccessible, the gates released, the store unloaded with `abandon`, the mirrors deleted, the
    legs detached) runs inside the process; in (a) and (b) no DN-side write counter and no hash of
    the legs moves; in (a) the gate had held IO and fails the 20 IOs it held. `lab.md_forced_start`
    and `lab.data_forced_start` (b): the last healthy leg killed during a repair, the IO held at the
    gates, the lease lost 10.6 to 11.7 s after the kill, then the deposed teardown.
  - VM: the F-suite's `failing_base_teardown` and `load_unload_rpc` ([blobstore/README.md](../blobstore/README.md),
    "Tests"), in the CN process alone with the store on an error bdev that fails every IO. On stock
    SPDK v26.09, when a resize fails (a thick 32 MiB lvol to 64 MiB on a malloc base of 256 MiB, at
    its extent-page write) or a rename fails (an aio base of 1 GiB after a clean stop and load, at
    the store's mark-dirty step),
    the base's hot-remove (`bdev_error_delete`) gets no answer within 60 s, the store stays listed,
    the base stays claimed, the log says "Could not close blob on lvol", the process stays alive,
    and `bdev_lvol_get_lvols` with no arguments then crashed the process. On the fork the delete
    answers at once, no store and no lvol are left, the base can be deleted, and the process stays
    up. On a DN aio base of 4 GiB, an unload with `abandon` under host writes (4 KiB at random, QD
    16) leaves the base's write, unmap and copy counts unchanged right after its answer and 2 s
    later (7,967, 0 and 0 on the debug build, 8,446, 0 and 0 on the release build), releases the
    base, and the next load runs recovery and reads back what was written; with no host IO the
    abandon writes nothing and leaves the on-disk clean flag at 0, where a plain unload makes 4
    writes and sets it to 1. An unload of a store whose base fails every IO answers -5 (EIO) at once
    and releases the base. The abandon ran on a healthy base only, and `bdev_get_iostat` has no
    Write Zeroes count, so the base's counts cannot show one.
- **A whole-node takeover: the store's dirty load on the one app thread.** Section 2.4 (one store at
  a time) and sections 2.1 and 2.6 (the takeover's pause; `lab.takeover` (d), a CN cut with three
  pools, on the Go agents).

### 4.2 The promise that a volume never shows old bytes

- **Old bytes in a new cluster, through the volume and on each leg.**
  - Lane: `lab.host_io`, isolation: 16 never-written clusters written once each (one block) read
    zeros but for the write, through the host and in a raw read of every leg on its DN; a
    prefilled cluster the store never allocated still holds the DN's pattern on every leg (the
    sides prefilled with a pattern stand in for a drive whose unmap leaves the data); the same at
    four slices. The F-suite's `zero_on_alloc` checks the same on one base (VM, next).
  - VM: in the CN process alone, on a CN-local aio base of 256 MiB (`--fallocate`) with 1 MiB
    clusters and clear method none, whose free clusters a thick lvol filled with 0xA5 and left so
    when it was deleted (a base whose unmap leaves the data), a 4 KiB write at offset 0 of a thin
    64 MiB lvol, the rest of its cluster read through the host: on stock SPDK v26.09 the other
    1,044,480 bytes of that cluster read 0xA5; with the fork's zero-on-allocate
    (`bdev_lvol_set_options --zero-on-allocate`), zeros, also when the switch comes from a saved
    configuration and for a store loaded by examine. Thick lvols are not zeroed.
- **The drives: a read after deallocate, a 4 KiB atomic write, a native Write Zeroes.**
  - AWS: the drives' Identify data (section 1.1). A read after deallocate has no promise (`dlfeat`
    0): a trim test (`perf/aws/facts.sh --trim-test`: a pattern written to the first MiB, discarded,
    read back with `O_DIRECT`), run on the same drive model in an i4i.2xlarge, not on the box, read
    "other", neither the pattern nor zeros nor ones. A 4 KiB write is atomic only by AWS's torn
    write prevention (NTWPG 4 KiB; [DECISIONS.md](DECISIONS.md) row 52), untested by any crash.
    Write Zeroes is not native on the drive (`oncs` 4), so zeroing writes real zeros in every stack
    that zeroes.
  - Lane: `blkdiscard -z` of 4 MiB through the kernel host reaches the data mirror as 4 Write
    Zeroes commands and 0 writes.
  - VM: from the kernel host over NVMe/TCP to an SPDK target with the lvol in the same process (a
    thin 64 MiB lvol of 1 MiB clusters on a CN-local aio base of 256 MiB with `--fallocate`; no
    mirror, no `bdev_nvme`, no DN, no drive), Write Zeroes is native: the controller advertises it
    (ONCS 0x12D, bit 3), the host allows 16 MiB per command, the lvol reports it supported, and its
    write count stays 0 across `nvme write-zeroes` and `blkdiscard -z`; the target reports DLFEAT 0,
    so by the kernel's rule the host never sets the deallocate bit (read in the kernel, not
    observed). On stock a Write Zeroes into never-written space allocates a cluster, whether it
    covers the whole cluster (free clusters 253 to 252) or 4 KiB (252 to 251), and a 4 KiB one
    leaves the other 1,044,480 bytes of its new cluster old (0xA5); with zero-on-allocate
    on, nothing is allocated and both read zeros. Inside an allocated cluster a 4 KiB Write Zeroes
    zeroes only that block, on both. `bdev_nvme` carries Write Zeroes over NVMe/TCP loopback without
    data, and the zeroing of a CN lvol reaches a DN's aio base (`--fallocate`) without zero data,
    the DN file growing in unwritten blocks.
- **The time of a Write Zeroes of 1 MiB and of 16 MiB.** The AWS drives have none. On emulated
  devices: section 6.1. What zeroing costs where it happens, on AWS (section 3.3): first-write-4k
  with zero-on-allocate on (`dnv_base`) 1921 IOPS at QD 1 (p50 493.6 us) and 2187 at QD 32, off
  (`dnv_zoa_off`) 11063 (p50 85.5 us) and 22756, at 4 MiB clusters (`dnv_cluster4m`) 567.0 (p50
  1597 us) and 573.5; fill-128k 1112 MiB/s on, 1724 off. First writes run up to ten times slower
  with zeroing on ([DECISIONS.md](DECISIONS.md) row 99).

### 4.3 Leg failure handling

- **A leg's IO bounded when a DN's process stops.** The leg controllers run with `timeout_us` 0 and
  `action_on_timeout` none (the CN role's start-up config, [DECISIONS.md](DECISIONS.md) row 147);
  the mirror's own leg deadline fails a leg.
  - Lane (leg deadline 3 s): `lab.leg_deadline`: every write to one leg delayed 5 s, the leg out
    3.14 to 3.15 s after the delay, the longest host write 3069 to 3073 ms; a DN's packets dropped
    for 10 s under load, the kernel writer's longest write 3042 to 5887 ms; an idle DN cut, its legs
    out 4.7 to 6.0 s after the cut. `lab.teardown_ladder` (c): a DN stopped with `SIGSTOP` while
    the mirrors stop; a call to it times out after 2 s, and once it runs again the primary's
    controllers to it leave `reconnect_is_delayed` within 0.84 s.
  - Mirror VM (lease 10 s, deadline 3 s): a silent DN's leg excluded 3.08 s after the drop under
    load, idle median 3.98 s, maximum 5.44 s (section 5).
- **A controller reset and reconnect to a healthy DN, and the error burst on its other legs.** Not
  measured. The CN agent attaches one `bdev_nvme` controller per leg ([DECISIONS.md](DECISIONS.md)
  row 156).
- **`TCP_USER_TIMEOUT`, and when TCP gives up without it.** Not measured. Lane: SPDK's initiator acts
  on no missed keep-alive, so IO on a path that goes silent waits until TCP gives up (minutes), and
  the kernel's SYN backoff held a reconnect for 134 s.
- **Rebuild and resync throughput over NVMe/TCP, the copy through the CN.**
  - AWS (section 3.6): `dnv_base`'s rebuild copy 341.5 MiB/s (114832.0 MiB in 336.3 s) with no rate
    limit and 345.7 MiB/s capped at 500; `replace_leg` 370.6 MiB/s (32768.0 MiB in 88.4 s, fill 50 %)
    and 370.1 MiB/s (65536.0 MiB in 177.1 s, fill 100 %); stock raid1's rebuild 956.2 MiB/s
    (133136.0 MiB in 139.2 s), 499.1 capped; the kernel stack's 714.0 MiB/s (131072 MiB in
    183.6 s), 494.1 capped. Host IO during `dnv_base`'s rebuild at QD 32: 120645 random-write and
    134030 random-read IOPS. The resync after an unclean start: section 2.5 (142.7 s at fill 100 %
    from the mirrors' start; 77.1 s at fill 10 %, which is the store's load).
  - Mirror VM (section 5): the resync's compare 13263 MiB/s per leg with two legs, 8166 with three,
    17301 for four mirrors at once; a replace's copy through the primary 2424 MiB/s, steady 2831.
- **A late write of an earlier association after the catch-up; a deposed primary with one leg not
  fenced; a promotion with one DN down.** Lane: the mirror harness's `stuck_write` (a write stuck
  inside a DN; the deadline resets the controller; the reconnect refused while the write is
  pending; released, re-admitted, re-added; the leg holds the newest data). `lab.deposed_primary`
  (b): deposed while every leg still admits it, frozen, nothing moved. `lab.data_leg_fail_readd`
  (d): a DN kept down, the pool served 14.4 s after the kill of the primary. Lane, Go agents
  (section 2.6): `lab.takeover` (c), the fence of one DN held 15 s, every start refused -EAGAIN,
  then served; the hosts' longest pauses 23.01 and 22.46 s.
- **A DN restart under writes, and how long until every leg is in sync.** Lane:
  `lab.data_leg_fail_readd` (a): a DN killed under the SPDK host's load and a kernel synced writer,
  started again 5 s later from its files, its legs re-added by catch-ups of 1 metadata and 12 data
  regions; the kernel writer's longest write 167 to 193 ms, the SPDK host's longest pause 111 to
  112 ms. Lane, Go agents (section 2.6): `lab.takeover` (b), a DN machine killed inside the fence
  and up again 4.0 s after its kill, the new primary optimized 11.38 s after the primary's kill;
  the campaign's `dn_kill`, a DN killed under steady writes, its legs healthy again 12.81 s later
  (the leg deadline, 2 s down, the restart, the re-add).
- **The amount resynced after a failover; the first write into a map block not yet dirty.**
  - AWS: after a takeover under random writes, `x_resync` equalized 4707 regions at fill 10 % and
    8450 at fill 100 %.
  - Lane: a catch-up after one write failure copied 1 region (the returning side's bytes 8392704);
    after a takeover a compare of 4 regions wrote 135168 bytes; after a takeover with a DN down,
    compares of 4 metadata and 16 data regions wrote about 65 MiB.
- **The cost of the lease's leg probes at 256 pools, and a lease length that fits.** Not measured.

### 4.4 Holds and hosts

- **Holds against real Linux hosts.** Lane: the gate's lane cases through the kernel host
  (`host_suspend_resume`, `host_suspend_swap`: no IO lost, none back in time, no host error;
  `host_hold_on_error`). `lab.park` (a): a namespace parked 35 s, its kernel load's longest IO
  36.1 s (above the host's 30 s IO timeout: the IO waited at the host), no failure.
- **A planned handover seen by a host on Linux 7.0 or 7.3, and on a kernel with the 7.4-rc5
  multipath rule.**
  - AWS: `x_failover`'s three planned handovers seen by the box's own kernel host
    (7.0.0-1021-aws): the longest QD 1 write 13.5 s, the case passed its checks.
  - Lane, Go agents (section 2.6): `lab.planned_handover` (a) to (c), the old primary holding
    its hosts' IO with its path optimized until the new one serves: the kernel host's longest IO
    1.21 to 1.31 s, none failed; `lab.hold_flip_handover`, both paths optimized together for
    about 0.37 s before the flip; the cn smoke of the repository's `integtest/cn_smoke.sh`, the
    host's longest IO 2.36 and 2.37 s, and no sample of its paths (182 and 185, every 100 ms) all
    inaccessible.
  - A host with the 7.4-rc5 rule: not measured; one test with a host on a 7.4 kernel comes before a
    support statement ([DECISIONS.md](DECISIONS.md) row 100).
- **The duplicate-host policy: a host that reconnects while its old writes are held.** Lane:
  `lab.host_cut` (d), the CNs with `restrict_per_listener`: a write held 8 s in the primary's
  suspended gate while the kernel host's connection broke. After a TCP reset of its sockets, 7
  reconnects were refused ("Host ID is already attached", Connect without DNR) until the gate
  replayed the write at its deadline; the write completed 8.26 to 8.28 s later and the journal
  verified. Through `nvme reset` (7.73 to 7.75 s) no reconnect was refused.
- **The IO scheduler of each path device.** Not measured for the path devices. The kit's lane runs
  read the kernel host's heads: `[none] mq-deadline kyber`, 127 requests
  ([perf/README.md](../perf/README.md), "On the lane").
- **The Identify data a host sees from the primary and from each standby.** Lane: `lab.standby`: at
  the kernel host one head, a path per cntlr, the same uuid, nguid, serial and model through both;
  no volatile write cache.
- **A namespace removed and added again under one subsystem pause; the race between an IO-queue
  Connect and host removal; the app thread's load with thousands of controllers.** Not measured.

### 4.5 The lvol store

- **Snapshot and snapshot delete under random writes; the same with a full drain.**
  - Lane: `lab.snapshot`, the snapshot under one gate suspend (the drain) under two loads: the drain
    0 to 1 ms, `bdev_lvol_snapshot` 6.2 to 6.4 ms, the window 10.3 to 11.5 ms, no IO failed.
    `lab.snapshot_diverge`: a hidden snapshot's delete (a merge) under IO, `bdev_lvol_delete` 19.3 to
    23.8 ms, no IO failed. The F-suite's `snapshot_md0_race`.
  - VM, `snapshot_md0_race` (one bdevperf process on a sparse 32 GiB aio file, a thin 256 MiB lvol of
    32 KiB clusters, 4 KiB random writes at QD 32 on four cores, a snapshot every 0.2 s for 20 s per
    round, then md page 0 checked and the store loaded again in `spdk_tgt`): stock SPDK v26.09 hits
    the race on metadata page 0 in its first round (the debug build aborts on
    `assert(ctx->extent_page != 0)` in `blob_insert_cluster_msg` 9 to 11 s into the run; on the
    release build md page 0 then holds a page of the lvol with a valid CRC, by the race's mechanism
    its extent page, and the store does not load); the fork does not, in 30 rounds of 57 to 64
    snapshots each on the release build, nor in 5 rounds of 54 to 59 and 10 rounds of 37 to 65 on
    the debug build. Snapshot delete and a full drain of every writer before the snapshot are not
    part of the case.
  - AWS, the longest QD 1 write across a snapshot: `dnv_base` 0.041 s, `dnv_cluster4m` 0.0507 s,
    stock 0.0027 s, the kernel stack 0.0338 s (section 3.6).
- **A crash at every step of snapshot create and delete.**
  - No power cut: AWS cannot cut power; a power cut needs owned hardware ([DECISIONS.md](DECISIONS.md)
    row 107).
  - Lane: `lab.snapshot_torn`: `kill -9` of the primary at four steps of dnv's snapshot (K1, K2, K4,
    K5), and the agent stopped at two (K2, K5): the next primary finds what the step left, deletes a
    torn snapshot and takes it again; every retaken snapshot is clean against its cut. The campaign's
    `snapshot_kill` (a `kill -9` inside `bdev_lvol_snapshot`) and `merge_kill` (inside the
    `bdev_lvol_delete` of a snapshot whose hidden snapshot is merged into its clone): at the load
    the snapshot is whole or absent, the merge done or not, and it then completes. The campaign's
    `all_kill` kills every CN and DN at once in place of a power cut.
- **A crash inside an allocation with a second write into the new cluster in flight.**
  - VM, the F-suite's `alloc_window` (a DN aio base of 4 GiB over NVMe/TCP, an error bdev over it
    in the CN, 1 MiB clusters, a thin 1 GiB lvol): write A into a new cluster, its extent-page write
    held by the error bdev, then write B 4 KiB further into the same cluster, then `kill -9` of the
    CN, a restart and an unclean load. On stock, B was acknowledged within 5 to 6 ms while A was
    held (the base's trace: the held IO A's extent-page write, B's data already on the base), and
    read zeros after the load, the earlier cluster keeping its data. On the fork B is not
    acknowledged before the kill (the host's write fails when it loses the controller), and every
    acknowledged write reads back. The kill is of the CN process only: no power cut, no node reset.
- **The first-write rate with zero-on-allocate at the chosen cluster size; the write rate right after
  a snapshot.**
  - AWS, first-write-4k (sections 3.1 and 3.3): `dnv_base` (1 MiB clusters, zeroing on, two legs)
    1921 IOPS at QD 1 (p50 493.6 us, p99 626.7 us) and 2187 at QD 32 (p50 13959 us);
    `dnv_cluster4m` 567.0 and 573.5; `dnv_zoa_off` 11063 and 22756; `dnv_floor` 12172 and 25842;
    stock 11063 and 22693; the kernel stack 1166 and 1700. fill-128k at QD 32: `dnv_base` 1112
    MiB/s, `dnv_zoa_off` 1724, `dnv_floor` 2298, stock 1768, the kernel stack 716.2.
  - AWS, right after a snapshot, 4 KiB random writes at QD 32 (section 3.6): `dnv_base` 1358 IOPS
    (788.0 in the first 5 s), `dnv_cluster4m` 958.7 (278.8), stock 1402 (820.0), the kernel stack
    1728 (890.2); none reached 90 % of its overwrite rate within the 60 s run. Sequential 128 KiB
    writes after a snapshot: `dnv_base` 712.1 MiB/s, `dnv_cluster4m` 724.6, stock 722.1, the kernel
    stack 576.8.
  - VM: section 6.2 (first writes only: no snapshot was taken there).
- **The fill rate of a volume that grows as it fills.** Not measured: the kit grows no slice. Lane:
  `lab.auto_grow`, a growth takes about 6 s with one load and about 18 s with two (not a data-plane
  number).
- **A base failure during a metadata change, then teardown.** The F-suite's `failing_base_teardown`
  (section 4.1). On both stock and the fork, after `bdev_lvol_resize` of a thick 32 MiB lvol to
  64 MiB fails at its extent-page write, the lvol reports 64 allocated clusters while its bdev stays
  at 32 MiB (8,192 blocks of 4 KiB): the fork makes the teardown answer, it does not change that
  inconsistency.
- **A clone's external source that went away, attached again without a restart.** Lane:
  `lab.clone_source`: the source's controller stays registered through an outage
  (`ctrlr_loss_timeout_sec` -1) and reconnects. With the source's listener removed, four reads of
  clusters not yet copied are held and the hydrator waits; once the listener is back every read is
  answered, all good (5.49 to 5.50 s after the cut), and the hydration goes on. With every packet of
  the source dropped, the agent resets every path to it 10.17 to 10.18 s later (the keep-alive
  timeout, 10 s), a cluster already hydrated reads in 8 to 12 ms, and the two held reads are
  answered 5.9 to 7.4 s after the drops end. No process restarts.

### 4.6 The stripe

- **A valid SPDK raid superblock at block 0 of a volume, then that volume's raid0 created again.**
  Does not apply: the stripe is `dnv_stripe` ([DECISIONS.md](DECISIONS.md) row 16), which keeps
  nothing on disk, no superblock and no examine ([stripe/design/DESIGN.md](../stripe/design/DESIGN.md),
  section 1). Related, on real drives: a stock raid1 deleted without SPDK's `clear_sb` leaves its
  superblock on each leg, and a later `bdev_raid_create` over legs at the same place is refused
  ("File exists"); the kit's stock teardown asks for `clear_sb` (row 66).

### 4.7 The node

- **CPU and hugepage memory at dnv's limits.** Not measured at the limits: the AWS run serves one
  pool. It gives each point's CN busy cores and the whole box's CPU per IO (section 3.1; for
  `dnv_base` from 0.097 busy cores at random reads QD 1 to 3.72 at QD 128).
- **IOPS per core with the extra bdev layers.** AWS (section 3.5): IOPS per CN core of the dnv stack
  against stock SPDK, at one CN core, 163632 against 177170 for random reads at QD 128 (0.92) and
  164759 against 199032 for random writes (0.83); over every core count and queue depth the ratio
  runs from 0.82 to 0.99 (computed). The whole box's CPU per IO at random reads QD 128: 49.3 us
  `dnv_base`, 42.6 us stock.
- **The whole stack with `--no-huge`.** Not measured.
- **The out-of-tree passthru example against an installed SPDK.** Not built. dnv's own modules
  compile against SPDK's installed headers only (`$(SPDK_DIR)/build/include`;
  [mirror/README.md](../mirror/README.md), "Build").
- **`spdk_bdev_unquiesce()` from another thread than the one that quiesced.** Not measured. The gate
  holds IO in its own queue and does not use `spdk_bdev_quiesce` ([gate/README.md](../gate/README.md)).

### 4.8 The mirror's rules

- **The mirror's rules as a state machine, checked with a model.** The superblock and start rules are
  checked by `sbmodel.py` with its mutants (the fence and the lease without time; it leaves out
  timing, regions and the data bitmap: [mirror/design/model/README.md](../mirror/design/model/README.md)).
  A model with the region map, timing and imperfect fencing: not done.
- **Crash-and-compare runs for the region map; a leg failure together with a failover.** Lane: the
  campaign's thirteen scenarios kill the CN primary, a DN or every process at once, stop the primary
  with `SIGSTOP`, drop packets between the primary and every DN, and fail metadata or data legs with
  error bdevs, each timed to an operation (allocations, snapshots, a merge, a delete, a replace, a
  growth); its oracle is the `dnvtest` journal (no acknowledged write lost, no read back in time), a
  raw compare of every leg and the store inspector. `lab.data_leg_fail_readd` (d) kills the primary
  with a DN down. No power cut, and no fault drawn at random over a whole run.
- **A fault-injection suite for the exact nesting, with a checker that reads every leg.** Lane: the
  lab's leg cases inject faults into the whole stack (gate, store, concat, mirror over NVMe/TCP legs)
  and read every leg raw after each operation; the campaign does the same over its scenarios.

## 5. The mirror harness's speed items (the mirror VM)

The items of [mirror/design/DESIGN.md](../mirror/design/DESIGN.md) section 17, as `test_speed.py`
measures them on the mirror VM (section 1.5). Malloc legs make IO nearly free, so items 1, 2, 4 and
6 show the mirror's own cost; item 5 adds TCP over loopback. Round trips in items 2 and 4 include
the Python client and the JSON-RPC server (about 100 to 300 us).

| Item | What | Figure |
|---|---|---|
| 1 `resync_rate` | the compare rate of the resync after an unclean start, per leg (legs of 1024 MiB, every block written) | 13263 MiB/s with two legs, 8166 with three; 17301 MiB/s in all for four mirrors of two legs started at once |
| 2 `unverified_read` | the cost of a 4 KiB read of a region not yet equalized, p50 | 7.98 ms, at the resolution of the RPC round trip |
| 3 `silent_dn` | from a DN's packets dropped to its leg's exclusion (two DNs over NVMe/TCP loopback, lease 10 s, deadline 3 s) | 3.08 s under load; idle, median 3.98 s, maximum 5.44 s |
| 4 `promotion_pause` | a promotion: from the re-add to healthy | 16.1 ms |
| 5 `replace_copy` | a replace's copy through the primary, legs of 256 MiB over NVMe/TCP loopback | 2424 MiB/s from the call, 2831 MiB/s steady |
| 6 `barrier_cost` | 4 KiB writes at QD 32 on a one-leg and a two-leg mirror (the load generator checks every block on the app thread, which caps the rate) | 1014 and 695 kIOPS |

Item 5 at its default leg size (512 MiB) does not fit the VM's 2048 hugepages ("Cannot allocate
memory"), hence the 256 MiB legs.

## 6. Zeroing and first writes on emulated devices (the blobstore VM)

On the blobstore VM (section 1.4), the release build. These figures describe the VM's emulated IDE
disk, not any drive.

### 6.1 The time of a Write Zeroes

bdevperf at QD 1, 15 s per cell, Write Zeroes of 1, 4 and 16 MiB, three runs: medians, the range in
brackets. Four bases: aio with `--fallocate` in the bdevperf process; the same on a DN over NVMe/TCP
loopback, attached with `bdev_nvme`; aio without `--fallocate`, locally (through a passthru bdev)
and on a DN over NVMe/TCP. No lvol and no mirror is on the path.

- **Native** (aio with `--fallocate`: ext4 `fallocate(FALLOC_FL_ZERO_RANGE)`, which changes
  metadata only): the time does not depend on the size. 1 MiB and 16 MiB both took 0.6 us at p50
  locally (1.46 to 1.54 million a second) and 4.3 us at p50 over NVMe/TCP loopback (p99 19 us;
  about 212,000 to 214,000 a second). No data byte reached the wire or the base.
- **Emulated** (aio without `--fallocate`: the bdev layer writes zeros, one data byte per byte
  zeroed, 9, 33 and 129 base writes per 1, 4 and 16 MiB): at p50, 1 MiB took 1,543 us
  [1,215-1,576] locally and 1,215 us [1,215-1,220] over NVMe/TCP; 16 MiB took 22,149 us
  [16,721-22,236] and 16,721 us [16,634-16,809]. That is 1.04 to 1.58 ms per MiB at p50 over all
  runs and sizes, 397 to 548 MiB/s (medians; single runs 327 to 593), with multi-second stalls of
  the virtual disk in every cell (at most 2.7 to 8.7 s). Over NVMe/TCP the command crossed without
  data and the DN wrote the zeros. The design's estimate for a hop that writes zeros is a few
  hundred MiB/s per IO thread on 10 GbE (computed); these cells zero at a few hundred MiB/s too,
  but the limit here is the virtual disk, not the wire, which no zero crossed.
- The bdev reports Write Zeroes as supported and the target advertises it in both cases (ONCS 0x129
  against 0x12D with `--fallocate`: only the Dataset Management bit differs), so neither
  `supported_io_types` nor ONCS tells native from emulated.

### 6.2 First writes with zero-on-allocate

The VM's kernel host writes 4 KiB blocks over NVMe/TCP loopback to a thin lvol on the CN, whose base
is a DN's aio bdev attached over NVMe/TCP; clear method none; zero-on-allocate on or off; three
rounds with fresh processes and files, on and off paired in each round. The DN bases are ext4 files:
aio with `--fallocate` on a sparse file (native zeroing), the same on a preallocated file (a
control), and aio without `--fallocate` (the DN writes the zeros). fio writes once into each
never-written cluster (2,048 clusters per pass native, 512 emulated) at QD 1 and 32, then overwrites
the same blocks; it runs on one core, so there is one host queue and one CN channel. Each value is a
median of the three rounds; a range spans the configurations.

- **Zeroing off, QD 1:** a first write 538 to 546 us at p50, an overwrite 273 to 282 us; the gap 242
  to 274 us per round. The CN sent the DN about 8 KiB per first write (the data and one 4 KiB
  metadata write), so the gap fits one more serial write; no trace splits the time.
- **Native zeroing, QD 1:** +10.8 us at p50 (the median of 12 pairs: two cluster sizes, sparse and
  preallocated, three rounds; range -14 to +27 us), about 2 % of a first write and within the 5 to
  26 us by which the off baseline moved between rounds. 1,785 to 1,807 first writes a second on,
  1,812 to 1,846 off. The DN file grew by the zeroed size in unwritten blocks, and no zero data
  reached the DN's base. At QD 32 native zeroing added 0.73 to 1.34 ms at p50 on about 15 ms and
  cost 4 to 7 % of the first writes a second.
- **Emulated zeroing:** +1.31 ms at p50 at 1 MiB clusters and 4.65 ms at 4 MiB (p50 1,862 and
  5,189 us; 528 and 191 first writes a second, which is 528 and 764 MiB/s of fresh clusters,
  computed). The DN's base wrote 1,032 KiB and 4,104 KiB per first write while the CN sent about
  8 KiB: no zeros crossed the wire. At QD 32: 570 and 193 a second, p50 56 and 165 ms.
- **QD 32:** with zeroing off 2,106 to 2,160 first writes a second, 1.15 to 1.19 times QD 1 (native
  2,000 to 2,035, 1.12 to 1.14 times); overwrites, in every configuration, 1.3 to 1.4 times (4,530
  to 4,982 a second) on this disk of queue depth 1. One allocation at a time per channel and the
  disk both limit; the runs do not separate them.
- **Fill:** 4 KiB writes at random into a fresh 2 GiB thin lvol until every cluster is allocated.
  15,905 to 16,003 writes (about 62 MiB) allocated the 2,048 clusters of 1 MiB, 2,771 to 2,833
  (about 11 MiB) the 512 of 4 MiB. With zeroing off or native every cluster was allocated in 5.43 to
  5.50 s (1 MiB clusters) and 0.95 to 0.96 s (4 MiB) at QD 1, and in 3.98 to 4.03 s and 0.74 to
  0.75 s at QD 32; with emulated zeroing in 10.00 s and 3.42 s at QD 1, and 8.52 s and 3.16 s at
  QD 32. As fio's 4 KiB data rate over that time (not an allocation rate): 11.25 to 11.43 MiB/s
  at QD 1 and 14.54 to 15.60 MiB/s at QD 32 with zeroing off or native; with emulated zeroing 6.22
  and 3.17 MiB/s at QD 1, 7.32 and 3.49 MiB/s at QD 32.
- With zeroing off a first write made two serial writes to the DN; with zeroing on, the Write Zeroes
  made a third (the order read in code), which cost about 11 us here when native. There was no
  mirror, so no fourth write, and every hop was loopback.
