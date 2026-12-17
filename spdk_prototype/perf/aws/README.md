<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# perf/aws: the AWS runbook

How the performance kit ([../README.md](../README.md), "The performance kit") runs on AWS: one
bare-metal box, every role a process pinned to its own cores, NVMe/TCP over loopback. This page is
the procedure of an AWS session and its guard rails, and the rules the plan printer enforces. The
decisions it rests on are rows of [docs/DECISIONS.md](../../docs/DECISIONS.md) (the block-size
adapter, fio's CPUs, the governor, the drives' 4 KiB promise, the IOMMU groups, the reading
limits); the figures measured on the box are in
[docs/MEASURED_VALUES.md](../../docs/MEASURED_VALUES.md); whether to run on AWS again is
[open_questions.md](../../open_questions.md) A16.

Nothing in this folder calls AWS:

- [aws_plan.py](aws_plan.py) prints the commands of one session from its arguments and runs none
  (its unit test reads its source: no process, socket or AWS module, no call that could reach
  out, and runs the printed shell against fakes);
- [facts.sh](facts.sh) runs on an instance, sent over ssh, and reads its facts;
- [drive_sanity.py](drive_sanity.py) reads a run's `perf.json` on the build host.

The commands are run singly, each answer read before the next, and only once the owner has given
the session's go (section 2). The AWS facts quoted here (prices, the vCPU quota, the image's name
pattern, the instance types and the zones that offer them) were read with read-only calls, which
neither create nor cost anything, on 2026-12-13; each session reads them afresh, and every cap is
a dollar amount.

## 1. The ladder

No long run is launched first. The work goes up a ladder:

| Step | Where | What | Planned | Go |
|---|---|---|---|---|
| Preparation | build host, lane | the kit's and the printer's changes, their tests | | none |
| Small instance | i4i.2xlarge | the guard rails with self-termination, the drive's facts, the setup role, the kernel stack, the lane matrix, the drive through the adapter (section 8) | sessions of at most 6 h | A |
| Bar before go B | lane | the full lane regression on the tree that goes to the box (section 2) | the regression's time ([README.md](../../README.md), "The regression") | none |
| Rehearsal | i4i.metal | the smoke at real sizes, then every case once at small sizes (section 9) | 3 h, hard stop 3.5 h | B |
| Bar before go C | build host, lane | each case has passed once on the box, the drive-sanity check, the hours fit, nothing drifted (section 2) | | none |
| Measured run | i4i.metal | `aws-reduced` in order of value (section 10) | 9 h, hard stop 10 h | C |
| Report | build host | the table, observations and anomalies, the costs; no verdict | | none |

Why a ladder: the box's drives have 512-byte blocks and the mirror takes only legs of 4096-byte
blocks (section 6), and a measured run on the box needs paths that the lane cannot try: the kernel
stack of `main` on real drives, the `perf` setup role on a fresh instance, SPDK's userspace driver
on a real drive, resolving a layout's drives by model and its `auto` cores, checking hugepages node
by node, and the session's own shutdown timer armed after boot while a laptop drives the session.
The small instance and the rehearsal try each of them first where an hour costs least (an
i4i.2xlarge costs about a sixteenth of the box an hour: section 14).

Not on the ladder: a run on several machines (a host, two CNs and three DNs in one placement group;
[open_questions.md](../../open_questions.md) A16 and C3); a forced reboot under load (`sysrq-b`,
the nearest AWS comes to a power cut, which it cannot make: C5), a test of consistency rather
than a measurement; a second sample of every point, for error bars (C2).

## 2. The goes, the caps and the bars

Only the owner's own words, naming the go, make a go; a document, an earlier go, a notification or
silence does not.

| Go | What it allows | Cap |
|---|---|---|
| **A** (standing) | as many launches as needed of an instance priced at $1 an hour or less, each with its hard stop no later than 6 h after the launch | $10 for all of them together |
| **B** | a single launch of the box for the rehearsal, with a 3.5 h hard stop | $40 |
| **C** | a single launch of the box for the measured run, with a 10 h hard stop | $112 |

- Go B and go C each pay for exactly one launch: if it ends early, for whatever reason and at
  whatever cost, launching again takes a new go. A `run-instances` call that made no instance (no
  capacity) does not count as a launch.
- All sessions together stay under the ceiling of $200. Before anything would go past a cap or
  the ceiling, stop and ask. The printer refuses a small instance above $1 an hour or with a hard
  stop above 6 h, and a box whose hard stop at the day's price would pass its go's cap. Given what
  was spent before (`--spent`, `--spent-total`, section 3) it also refuses a small session that
  would take go A past its $10, a box session under a go that already paid for a launch, and any
  session that would take the total past the $200 ceiling.
- Each go is asked for with a note of one page, giving: the go and the launch it allows (instance
  type, region, planned hours, hard stop, cap); the tree that goes to the box and the proof that
  its bar holds (results folders with their verdicts); what the session runs for the first time;
  the known risks and any exception put to the owner; the money spent so far against each cap;
  and, for go B and go C, the owner's preparation of section 13. The owner reads the note, then
  gives the go or not.

The bars, which a go's note shows to hold:

- **Before a small-instance session:** `make check`, `make unit-run`, both Python unit-test sets
  and the kit's lane run (`scripts/vm-run.sh --timeout 7200 --variant release perf -- --layout
  perf/layouts/lane.json --matrix lane`).
- **Before go B:** every change committed and those checks green; the full lane regression
  (`scripts/regression.sh`, whose list holds the kit's run over 512-byte image disks,
  `perf/layouts/lane-blk4k.json`) on the exact tree that goes to the box, with the adapter's lane
  suite run twice (`scripts/vm-run.sh blk4k --repeat 2`); the small instance's pass list
  (section 8) on that tree, repeated where a later change touches it.
- **Before go C:** each case has passed on the box at least once, unless the owner accepts it as
  a named exception; the raw drive reached at least half of its documented IOPS (section 6.5); the
  measured run, estimated anew from the rehearsal's own timings, ends at least 30 minutes inside
  the 9 planned hours (otherwise propose cuts, starting from the end of section 10's order);
  nothing changed since the rehearsal, or the change went through the bar before go B again, and
  anything fixed since its case last ran on the box is listed as not verified there. When the
  rehearsal leaves something that only the box can verify, the note recommends a second
  rehearsal (section 9), which takes a go B of its own.

## 3. The plan printer

```
python3 perf/aws/aws_plan.py --run <id> --mode small --price-per-hour <of the day> \
    --image-id <the image of the first session> --my-ipv4 <the build host's public IPv4> \
    [--steps S1,S2,S3] [--self-terminate-test] [--spent <go A so far>] [--spent-total <...>]
python3 perf/aws/aws_plan.py --run <id> --mode rehearsal --price-per-hour <of the day> \
    --image-id <the image of the first session> --my-ipv4 <...> [--spent 0] [--spent-total <...>]
python3 perf/aws/aws_plan.py --run <id> --mode rehearsal --runs S1,S5 --hours 2.25 \
    --hard-stop 2.75 --price-per-hour <...> --image-id <...> --my-ipv4 <...> \
    --case-minutes <...> --spent 0 [--spent-total <...>]    # a second rehearsal, its own go B
python3 perf/aws/aws_plan.py --run <id> --price-per-hour <of the day> --image-id <...> \
    --my-ipv4 <...> --case-minutes raw=<min>,stock=<min>,... [--spent 0] [--spent-total <...>]
```

Run it from `spdk_prototype/`; `--help` explains every option. It writes nothing; it prints one
session from launch to the progress log, steps 1 to 14 of section 5, with the session's own work
at step 10. The three modes:

| Mode | Instance | Planned, hard stop (defaults) | Go | What step 10 prints |
|---|---|---|---|---|
| `small` | i4i.2xlarge | 3 h, 4 h (at most 6 h) | A | the steps S1 to S6 of section 8, or those `--steps` names; S7 with `--self-terminate-test` |
| `rehearsal` | i4i.metal | 3 h, 3.5 h | B | the facts and the setup, the kernel phase on both layouts, the hand-over, pass 1, pass 2, measure-unclean's short form (section 9) |
| `rehearsal --runs` | i4i.metal | as given (at most 3.5 h) | B (one of its own) | a second rehearsal: the facts and the setup, K0 on the measured layout, its hand-over, then only the measured run's runs named, at real size, with the drive-sanity check after S1 (section 9) |
| `measured` (default) | i4i.metal | 9 h, 10 h | C | the facts and the setup, K0, K1, the hand-over, S1 to S9 with the drive-sanity check after S1 (section 10) |

- `--price-per-hour` is required in every mode: the on-demand price read that day (step 1 prints
  the price-list query). The header gives the cost planned and at the hard stop, for the instance
  alone and with the root volume, the address and the Cost Explorer query, every figure to the
  cent and the price to three decimals (section 14 gives them at the prices of a stated day), and
  the go's cap.
- `--image-id`: the same image every session. The first session reads the image from
  Canonical's public SSM parameter and records the id in the progress log; every later session
  names it. Every printout that launches refuses to print without it: the rehearsal, the
  measured run and a small session with S1. The parameter names the newest image, so it is read
  only on request, `--image-from-ssm` (a small session with S1, never with `--image-id`): by the
  first session, and by a session that starts a new image because the recorded one can no
  longer be launched, after which the small instance's pass list (section 8) runs again on it
  before the box. A small printout without S1 launches nothing and needs neither.
- `--spent DOLLARS`: what this go's earlier sessions cost, from the progress log. A small session
  is refused when that sum and its own cost at its last stop (the hard stop, and with S7 the
  watchdog's 10 minutes after it) would pass go A's $10. A box session refuses any amount above
  0: go B and go C pay for one launch each, and another launch needs a new go.
- `--spent-total DOLLARS`: what every earlier session of every go cost. Refused when it and the
  session's cost at its last stop would pass the $200 ceiling, or when it is less than
  `--spent`. With either option the header prints the sum against the limit; without it, a line
  says the limit was not checked and what to add by hand.
- `--case-minutes`: minutes per case that replace the kit's estimates in the time checks (keys
  are case names, `smoke.<case>` for the smoke's runs, `measure-unclean`); before go C, the
  rehearsal's own timings.
- `--region` is us-east-1 only and `--instance-type` i4i.2xlarge (small) or i4i.metal (the box):
  no other without the owner. `--matrix` (measured only): `aws-reduced` or `aws-full`.
- `--steps` (small): a session may be split, and a printout without S1 continues on the running
  instance of the same run (it starts with its files and a timer check). Every printout ends
  with steps 11 to 14, which terminate the instance: a printout that a later one continues is
  followed only to the end of its step 10, and its steps 11 to 14 are left to the run's last
  printout. A printout with S1 and S7 needs S3 between them: S7 tests a machine that ran the
  setup role's package installs.
- `--runs` (rehearsal): the runs of the measured run's SPDK phase (S1 to S5, S7 to S9) that a
  second rehearsal runs at real size on the measured layout, in the measured run's order, after
  K0 and the hand-over; nothing else (no kernel cases beyond K0, no pass at small sizes, no
  measure-unclean).
- `--hours`, `--hard-stop`, `--deadline-utc`, `--root-gib` (100), `--key-dir`
  (`results/aws/<run>/`), `--layout` (the measured layout, `perf/layouts/aws-stage-a.json`).

## 4. The guard rails (every session)

| Rail | In practice |
|---|---|
| One key pair per run | made with `ssh-keygen -t ed25519` in the run's folder `results/aws/<run>/` (git ignores `results/`) and imported under the name `dnv-perf-<run>`; the private half stays on the build host; at the end the pair is deleted and the file removed |
| Ssh from the build host only | a group `dnv-perf-<run>` in the default VPC whose single ingress rule admits tcp port 22 from the build host's public IPv4 address as a /32; nothing over IPv6; the default egress (for packages); a changed address means replacing the rule, never widening it |
| Tags | `Project=dnv-perf`, `Run=<run>` and `ExpiresAt=<the deadline, UTC>`, set at launch on the instance, its volume and its network interface, and on the group and the key pair |
| The machine's own hard stop | instance-initiated shutdown set to terminate, and user data that writes the deadline to `/etc/dnv-perf-deadline` and installs two stops, both armed at every boot: the unit `dnv-perf-deadline.service`, which schedules `shutdown -h` at the deadline (at once if the deadline has passed or does not parse), and the timer `dnv-perf-poweroff.timer` at the same instant (`OnCalendar`, `Persistent=true`), which powers the machine off if the scheduled shutdown was lost |
| A second hard stop | a watchdog on the build host, the script `watchdog.sh` that step 7 writes into the run's folder and starts detached, which terminates the instance at the deadline and asks again until AWS confirms (below); checked after every run, started again after a restart of the build host; the credentials must outlast the deadline (step 1 prints only their expiry, never a key) |
| Nothing exposed beyond need | IMDSv2 only, no instance profile, a 100 GiB encrypted gp3 root volume that goes with the instance, no Elastic IP, on-demand pricing, termination protection off; never an AWS credential or any other secret on an instance |
| Every id recorded | each id into `results/aws/<run>/resources.env` before the next step; a new shell sources it and the run's `dnv.env` (the test-machine variables, the run's key and known-hosts file) |
| The launch tried dry first | `run-instances --dry-run` (the answer must be `DryRunOperation`) before the real call |
| Nothing left | termination, then the checks of step 12 (section 5) |

**The timer check**, every session: a script the printer writes once into the run's folder, run
after the first login, after the setup step, after any reboot and after every run. It passes when
cloud-init finished (status `done`, exit 0; "recoverable errors" count as a failure), the deadline
file names this run's deadline, the unit is enabled and ended its last run with success, a
power-off is scheduled within a minute of the deadline (`/run/systemd/shutdown/scheduled`, whose
`MODE=` must read `poweroff`), and the power-off timer is enabled and active with its next run
within a minute of the deadline (read with `systemctl show --timestamp=unix`: `@` and the
seconds). Both hold after a reboot as before it. `TIMER-CHECK FAIL`: terminate at once.
`TIMER-CHECK UNREACHABLE` (ssh itself failed): retry; both stops stand meanwhile.

**The watchdog.** Started as `setsid nohup sh watchdog.sh "$IID" "$WATCHDOG_AT" us-east-1`, its
output appended to `watchdog.log` in the run's folder, and only when both values are set (else
the printer's line says STOP). The script refuses an id that is not an instance's, a time that
does not parse, or no region. It writes its own process id to `watchdog.pid`, which becomes
`WATCHDOG` in `resources.env`; it reads the wall clock every 30 s, so a build host that slept
past `$WATCHDOG_AT` acts on waking. That time is the deadline, and with S7 (section 8) 10 minutes
after it. From that time on it calls `terminate-instances`, and calls again every 30 s until AWS
answers that the instance is shutting down or terminated; it gives up
only when AWS no longer knows the instance (`InvalidInstanceID.NotFound`). Each call adds one
line to the log, `<UTC time> terminate attempt N: rc=R previous=<state> current=<state>`, with
AWS's error text after a failed call. Whether it still runs is judged by its process's
arguments holding the instance id (`ps -o args= -p "$WATCHDOG" | grep -qF -- "$IID"`), not by
the process id alone, which a restarted build host may have given to another program: after
every run the printout says `WATCHDOG alive` or `WATCHDOG GONE` (read the end of the log, then
start it again), and the end kills `$WATCHDOG` only when it is the watchdog. To start it after a
restart of the build host: source `resources.env`, then step 7's start line (the script stays in
the run's folder); `ps -eo pid,args | grep -F watchdog.sh` lists every watchdog of the build
host.

**The zones:** the launch tries the zones that offer the type, one by one, each with a client
token of its own that holds the deadline (a retried call creates no second instance). Only an
`InsufficientInstanceCapacity` answer moves on to the next zone; any other error stops the loop to
be read. No zone with room: stop and ask; no other type or region without the owner. On
2026-12-13 i4i.metal was offered in all six us-east-1 zones.

## 5. A session, step by step

The steps as the printer gives them, run singly, each answer read before going on.

1. **Preconditions**, all reads: the identity, the vCPU quota (on-demand standard instances in
   us-east-1: 2,000 on 2026-12-13; the box needs 128), the type and the zones that offer it, the
   credentials' expiry, the image (from the SSM parameter in the first session, by id after it:
   on 2026-12-13 Canonical's `ubuntu/images/hvm-ssd-gp3/ubuntu-resolute-26.04-amd64-server-<date>`,
   x86_64, root `/dev/sda1`, boot mode `uefi-preferred`), the day's price, and the public IPv4
   address of the build host. The image id goes into `resources.env` at once. Last, the build
   host's clock against AWS's (the `Date` header of the address service's answer), because
   step 2 computes the deadline from it: more than 60 s apart is a STOP before anything is
   created (set the clock right, check again); no `Date` is `CLOCK UNCHECKED`, a retry, or a
   comparison by hand.
2. **The deadline** (the hard stop after launch, unless `--deadline-utc` names it) **and the
   run's key pair.**
3. **The security group**, with its single rule.
4. **The user data** that arms the machine's own hard stop.
5. **The launch**: first a check of the user data, `USER DATA OK` only when the deadline and its
   calendar form are set, name the same instant, have not passed, and both stand in
   `user-data.yaml` (else STOP: source `resources.env`, write step 4 again, launch nothing);
   then dry, then for real, zone by zone on a capacity error only.
6. **The waits**, first for running, then for status ok. The CLI's status wait stops after 10
   minutes while a bare-metal instance can need 20 or more, so it is tried up to three times.
7. **The watchdog** (section 4): its script written, started detached, its process checked.
8. **The first login**, using the run's key and a known-hosts file kept for this run alone (the
   image's user `ubuntu` has passwordless sudo; `DNV_SSH_OPTS` carries `-o ConnectTimeout=15`, the
   kit's own value). Both test-machine variables point at the instance, because the perf suite goes
   to `DNV_TEST_VM` and `measure-unclean` and `vm-setup.sh` go to `DNV_TEST_VM_MIRROR`. The login is
   tried up to 40 times, 15 s apart, and ends in `LOGIN OK (try N)` with the minutes from launch to
   the first login (for the progress log), or in `STOP: no login after 40 tries`: terminate (step
   12) and stop. Then **the clock check**: the machine's `date -u +%s` against the build host's. The
   deadline, the time checks, the watchdog and the cost all read the build host's clock, so more
   than 60 s apart is a STOP that says which way the build host's clock is off: start nothing,
   set the build host's clock right, ask the owner (on the box: collect, terminate, ask, which
   ends the box's go). No answer (ssh failed) is `CLOCK UNREACHABLE`: retry, as with the timer
   check, and start nothing before `CLOCK OK`. A printout without S1 starts with this check.
9. **The timer check.** If it fails, terminate at once.
10. **The session's work** (sections 8, 9 and 10). Before each run the **time check**: the run
    starts only if its estimate (the kit's, or `--case-minutes`) ends 30 minutes before the hard
    stop and the planned end has not passed; otherwise it is skipped and named in the report.
    Once a run ends `vm-run.sh` has brought its results to the build host; a line goes to the
    progress log, and the watchdog (by its arguments, section 4) and the timer are checked.
11. **Collect** whatever is left on the machine (a run whose results failed to come back is still in
    its folder there) and the layouts as the machine resolved them. Steps 11 to 14 end the run: in a
    small session split over several printouts, only the last one's are followed (section 3).
12. **Terminate, and confirm that nothing remains** (with S7 the machine's own stop takes the
    terminate's place, and AWS's state is read around the deadline: section 8): in the region
    the tag `Run=<run>` finds no instance that is not terminated, and none of its volumes,
    network interfaces, addresses, snapshots or images; the key pair and the group are deleted
    and no longer listed; in every enabled region the tag `Project=dnv-perf` finds no instance;
    the watchdog is stopped (killed only if `$WATCHDOG` is still the watchdog); the key file is
    gone.
13. **The cost** (section 14).
14. **The progress log:** the runs, their results folders, the session's cost and the total so
    far.

The progress log and the report are kept outside the repository; the run's folder
`results/aws/<run>/` holds the ids, the key while the session lasts, the facts and the results.
Hazards of a fresh instance: for some minutes after the first boot the image's own updates can
keep apt locked; installing packages can restart services (so the timer check follows the setup
step); the kernel's extra-modules package has to be the running kernel's.

## 6. The drives, the adapter and the hand-over

### 6.1 The facts

[facts.sh](facts.sh) runs on the instance as root, sent over ssh, and writes one tar
to the run's folder: `nvme id-ctrl` and `id-ns` as JSON of every controller and namespace, the raw
Identify data of the instance-store namespaces (AWS's torn write prevention fields NTWPU, NTWPG and
NTWPB sit at its bytes 640 to 647: AWS counts them as bytes 256 to 263 of the vendor-specific data,
which starts at byte 384; they are kept as hex and decoded into the summary, as zero-based block
counts, NTWPB 0 meaning no boundary), `lsblk` with the sector sizes, the queue limits under
`/sys/block/<drive>/queue/`, the NVMe controllers with their IOMMU groups, NUMA nodes and drivers,
the running kernel's release and command line, the kernel lockdown state, which of `nvmet`,
`nvmet_tcp`, `nvme_tcp`, `raid1`, `dm_thin_pool`, `vfio_pci` and `uio_pci_generic` `modinfo` finds,
the frequency driver and governors, `lscpu`, the root file system's device, the NVMe interrupts and
their affinity, the kernel packages, the hugepages per node; and a `summary.txt` per namespace. It
installs nothing and reads no secret. `--trim-test` (the first session only) writes a pattern to the
first MiB of the instance-store drive, discards it and reads it back, for the record (the lab writes
every new side before it reads it); it refuses any drive that holds the root file system, is mounted
or used, or has another model. The printer runs it before and after the setup role.

The drives as the facts of both instance types show them, and as AWS documents them (the box's
facts in full: [docs/MEASURED_VALUES.md](../../docs/MEASURED_VALUES.md) section 1.1). Each session
reads its instance's facts again and compares them with these:

| What the drives are | From |
|---|---|
| one LBA format on the instance-store drives of both types: 512-byte blocks without metadata | the facts |
| no Format command advertised (`oacs` 8): the drives cannot be reformatted | the facts |
| the standard atomic-write fields (`awupf` 0, `nawupf` 0) promise a single 512-byte block | the facts |
| torn write prevention on i4i: a write of 4, 8 or 16 KiB aligned to its own size, and neither split, merged nor moved, is never torn | AWS's documentation; the fields NTWPU, NTWPG and NTWPB in the facts |
| i4i.metal reports the same model string as the i4i.2xlarge (`Amazon EC2 NVMe Instance Storage`) and the same fields | the facts |
| i4i.metal shows its eight drives as four PCI devices of two functions each, each function alone in its IOMMU group | the box's facts |
| per i4i.metal drive at 4 KiB, 400,000 random-read and 220,000 random-write IOPS | AWS's documentation |
| no Write Zeroes (`oncs` 4: only TRIM), no volatile write cache, transfers of at most 128 KiB, no SGL support, NOIOB 0, and no promise about what a trimmed block returns (`dlfeat` 0) | the facts |
| Ubuntu 26.04's AWS kernel enables the Intel IOMMU by default and ships `vfio-pci` and `uio_pci_generic` as modules; i4i.metal exposes an IOMMU to it, so its drives go through vfio; the i4i.2xlarge, a virtual instance, has no IOMMU group (its drive goes to `uio_pci_generic`) | the facts |

### 6.2 The 512-byte drives and the adapter

On drives with only 512-byte blocks the SPDK stacks use the block-size adapter `dnv_blk4k`
([blk4k/README.md](../../blk4k/README.md); decision rows 34 and 50): it presents 4096-byte
blocks over the drive, each IO going down as one IO at eight times the offset and length, and sits
in each DN between the drive and the DN's lvol store, so that the stores, the sides and the
mirror's legs have 4096-byte blocks. The layouts `aws-stage-a.json`, `aws-rehearsal.json` and
`aws-small-drive.json` give each DN's disk the option `"blk4k": true`, and the first two set
`devices.unclean_blk4k` for the drive of measure-unclean's nvme base. AIO over the kernel's block
device (disk kind `aio-dev`) gives no reported number.

- **The check.** The kit's first run on the machine (or `run_perf.py --resolve-only`) reads every
  `pcie` drive of the layout with `nvme id-ns` while it is on the kernel driver. Under the option
  it takes a format of 512-byte blocks without metadata in use and records it (`lba_ds` 9). A
  drive that offers a format of 4096-byte blocks after all is not formatted or chosen: the run
  stops with the question to the owner (decision row 50), and the DN, the raw case and
  measure-unclean refuse such a drive with the same question. Without the option the kit wants a
  format of 4096-byte blocks without metadata in use (`lba_ds` 12). If the drive has one that is
  not in use, the run stops with the command that would select it (`nvme format --lbaf=<i>`, then
  check again): the kit formats nothing, and the AWS drives cannot take that command (no Format
  command, section 6.1). A drive with only 512-byte formats is refused, the message naming the
  option.
- **The rows** (decision row 51): the raw case's rows stay on the bare drive; 12 more rows
  (random read and write at QD 1, 32 and 128, of fio and of spdk_nvme_perf, variant `blk4k`) go
  through the adapter over the same range of the drive, once each, so that the table shows what
  the adapter costs.
- **measure-unclean** puts its nvme base under the adapter (`--nvme-blk4k`), so that the store it
  measures sees 4096-byte blocks as the DNs' stores do.
- **What a 4 KiB write rests on** (decision row 52): on these drives, the promise that a 4 KiB
  write lands whole or not at all rests on AWS's torn write prevention. The adapter never splits,
  merges or reorders an IO, so a 4096-byte block written above is one aligned write of eight
  blocks below. The report says which promise the numbers rest on; no power-loss or
  crash-consistency result is claimed on such drives. Below the adapter the NVMe driver splits a
  command by itself at the transfer limit, at the namespace's IO boundary (NOIOB) and, on a
  controller without SGL support, by the layout of its buffers. The instance-store drives have no
  SGL support, NOIOB 0 and a 128 KiB transfer limit (section 6.1); with these, the adapter's
  design note ([blk4k/design/DESIGN.md](../../blk4k/design/DESIGN.md) 4.7) shows from SPDK's code
  that none of the three cuts a 4 KiB block on the DN path or the raw case's adapter rows. Each
  session's facts read its drives again. The adapter neither counts nor bounces a write whose
  buffers could be cut (decision row 62; [open_questions.md](../../open_questions.md) B21).
- **`main`'s kernel stack** needs nothing: its volumes show 512-byte blocks.
- **A drive is reused across cases:** the kit deletes a store an earlier case (or measure-unclean)
  left on a DN's drive before the DNs' first converge, and each DN's own store at a clean
  teardown (decision row 61; [../README.md](../README.md), working choice 53).

### 6.3 The hand-over by whole IOMMU groups

The kernel phase runs with the drives on the kernel driver; SPDK's userspace driver then takes
them. vfio-pci takes an IOMMU group whole, so the drives go to SPDK by whole groups:

1. **Resolve while the kernel holds the drives.** The first kit run on the machine (K0, with
   `--save-resolved`) or `run_perf.py --resolve-only` (S5; it starts nothing) resolves the layout
   (`auto` cores, the drives by model and one DN drive per IOMMU group (below), the root drive's
   controllers left out whatever the mount table calls the root device), checks the LBA formats
   (and each NUMA node's hugepages, as the layout's checks say), records each handed drive's
   IOMMU group with its members' class and model, and saves the result on the machine under
   `/var/tmp/dnvtest/perf/`. Every later run takes the saved layout: the kernel no longer lists
   the drives. A drive's group with the root drive's controller in it, or any device but
   instance-store drives like it (a PCI bridge apart, step 2), or a root drive the kit cannot
   resolve, refuses the resolution: on the box K0 stops (collect, terminate, ask). When the
   drives of two DNs share an IOMMU group (a machine with fewer groups than the layout's DNs:
   the AWS layouts' N DNs select `instance-store:0` to N-1, and only a select past the machine's
   groups takes a second drive of one) the resolution still stands, so that the kernel phase
   runs, and the log (or `--resolve-only`'s output) carries a `WARNING` line naming the groups,
   the DNs and their drives: the hand-over will refuse that layout (step 2).
2. **The list.** `run_perf.py --hand-over --layout <the saved layout>` prints on one line the PCI
   addresses to hand over: every DN's drive and the unclean drive, each with the other members of
   its group when they are instance-store drives like it. A PCI bridge in a drive's group (a root
   or switch port without ACS) does not stop it and is not listed: vfio-pci takes such a group
   with the bridge left on its own driver (decision row 58). It refuses (exit 2, the reason on
   stderr, and the printer prints STOP: collect, terminate, ask) a group that also holds the root
   drive's controller or any other device, a group that holds the drives of two DNs (below),
   groups that changed since the resolution (a bridge that was not there at the resolution among
   them), and a root drive it cannot resolve. The rehearsal hands over the union of both saved
   layouts' lists.
3. **The hand-over.** SPDK's `setup.sh config` from the stage (its `scripts/` folder) with
   `PCI_ALLOWED` set to that list, only when the list holds PCI addresses and nothing else (an
   empty `PCI_ALLOWED` would let `setup.sh` take every free device); never the root drive. It
   binds `vfio-pci`, or `uio_pci_generic` on a machine without IOMMU groups (the small
   instance), and keeps the hugepages already reserved. `setup.sh status` then shows every
   address of the list on that driver and the root drive still on `nvme`. With `vfio-pci`,
   `setup.sh` prints `WARNING` lines for each group of more than one device: "detected multiple
   devices (N) under the same IOMMU group", then, for a member not on `vfio-pci` at that moment,
   that it is "not bound to vfio-pci" and that all devices in the group must be bound to the
   same driver. They change nothing, and they are expected when they name a PCI bridge of a
   listed drive's group, which stays on its own driver by design (step 2), or an address of the
   list still on `nvme` (`setup.sh` binds the drives in parallel, so a sibling may not be bound
   yet). The check is `setup.sh status`: every listed address on `vfio-pci`, the root drive on
   `nvme`. A `WARNING` that names any other device is a stop (collect, terminate, ask).
4. **Back** (the small instance only): `setup.sh reset` with the same list; the kernel must list
   the drive again.

**One DN drive per IOMMU group.** VFIO lets only one process open a group, and each DN is an
SPDK process of its own that runs beside the others in every case but `raw`; the second DN of a
group would fail to attach its drive. The box's eight drives come as four two-function devices
(section 6.1); a machine may put both functions of a device in one group, two drives to a group.
The kit's selection knows the groups (decision row 57): `instance-store:<i>` counts one drive of
each IOMMU group before a second of any, so the layouts' four DNs take four groups, and the
unclean drive, the fifth, may share a DN's group (measure-unclean runs alone). Without IOMMU
groups, or with one drive per group, the order is PCI address order. Only a machine with fewer
groups than the layout's DNs still puts two DNs' drives in one group: K0's `WARNING` names them,
and the hand-over and every SPDK case refuse the layout (on the box: collect, terminate, ask). The
setup step's facts list the groups, and K0's log has a line per DN with its drive, IOMMU group and
NUMA node. The DNs' cores follow their drive's node and the CNs go on the node most DNs use; the
selection prefers no node, so where the box's devices sit on both nodes the DNs may run on both.

### 6.4 Hugepages

The setup role reserves `--hugepages N` 2 MiB pages on every NUMA node: what the layout's
processes take at once, which `run_perf.py --plan` prints (9728 for the box's layouts, 3200 on
the small instance). The kit's processes sit on their drives' nodes (each DN on its drive's, the
CNs on the node most DNs use) and must find their pages there: the kit checks each node's free
pages before its first case ([../README.md](../README.md), working choice 49).

### 6.5 The drive-sanity check

The layouts name the drive's documented figures (`devices.documented_iops`: 400,000 random-read
and 220,000 random-write IOPS at 4 KiB, per drive). [drive_sanity.py](drive_sanity.py) reads a
run's `perf.json` and holds the best of the raw case's bare rows (fio over NVMe/TCP,
spdk_nvme_perf over NVMe/TCP or on the drive, the device floors) against half of each figure:
`drive sanity: PASS` or `FAIL`. The adapter's rows are printed for information. In the rehearsal
it runs after pass 2's `raw`, in a second rehearsal after S1 at real size, and in neither is it a
stop; in the measured run it runs right after S1, and a FAIL is a stop.

## 7. The CPUs: the governor and fio's queues

**The governor** (decision row 48). The layouts `aws-stage-a.json` and `aws-rehearsal.json` ask
for it (`cpufreq.governor: "performance"`). At the start of every run the kit records each CPU's
frequency driver, governor and energy-performance preference, sets every CPU to `performance`,
reads them back and records them again; both records go into the table's header and
`perf.json`. A CPU with frequency control that does not take it refuses every case of the run. A
machine without frequency control (a virtual instance, the small one included) is recorded as
such and the run goes on. Nothing else about power or interrupts is changed, and nothing is set
back at the end. The preflight fails when the driver does not offer the governor.

**fio's CPUs** (decision row 35). The kernel host connects with one queue per fio CPU, and
blk-mq maps the box's CPUs onto those queues in groups; the kit reads the groups after each
connect and runs fio on one CPU per queue group, counted by physical core under the layout's
full checks (the measured and the rehearsal layouts), never on a CN's or a DN's core
([../README.md](../README.md), working choice 36). The layout's `auto` placement puts fio's CPUs
first, one free physical core in each group the kernel host's queues will have. A connection
whose fio CPUs would still share a queue is refused before any point, its message naming the
queue groups, and its run's later cases stop at once: that is a stop (section 11). The first
connect of the box is K0's, so a refusal comes within its first minutes; K0 confirms the groups
before any number is taken.

## 8. The small instance (go A)

An i4i.2xlarge in us-east-1 with 8 vCPUs, 64 GiB and a single instance-store drive (1,875 GB)
of the same family as the box's, booting the box's image and kernel (its price: section 14). It
tries the guard rails, the drive's facts, the setup role, the kernel stack and the drive through
the adapter on a real instance-store drive, at a fraction of the box's price. What it cannot show
waits for the rehearsal: more than one drive, two NUMA nodes, 128 CPUs with the kernel host's
queue groups on them, the IOMMU path (a virtual instance has no IOMMU group, so the drive goes to
`uio_pci_generic`), and real sizes. A small session may fix the kit and the scripts and deploy
them again as it goes.

| Step | What the printer prints |
|---|---|
| S1 | the launch checklist in full (steps 1 to 9 of section 5) |
| S2 | the facts (`facts.sh before --trim-test`, section 6.1), the first session only with the trim test. **Decision point (decision row 50):** one LBA format of 512-byte blocks and no Format command are expected; a 4096-byte format: stop and ask |
| S3 | the setup role `perf` (`scripts/vm-setup.sh --vm blobstore --perf --hugepages 3200`, the most the session's layouts take), the timer check, the facts after it, the packages tied to the kernel release saved into the run's folder (for a later session whose archive no longer has them), the perf preflight with the release stage |
| S4 | `kernel` and `kernel_slices4` on `perf/layouts/aws-small.json` (`main`'s kernel stack on loop devices over files), then the whole lane matrix on it twice (`--repeat 2`) |
| S5 | the userspace NVMe path on the drive (`perf/layouts/aws-small-drive.json`): resolved while on the kernel driver (`run_perf.py --resolve-only`), handed to SPDK (section 6.3); S5a `raw` (bare and adapter rows) and `dnv_legs1`, twice; S5b `measure-unclean --quick --bases nvme,malloc --nvme-traddr <the drive> --nvme-blk4k`; S5c `dnv_legs1` once more, over the store measure-unclean left on the drive, which the kit deletes through the DN's adapter before the DN's first converge (that path on a real drive before the box relies on it; a line prints `STALE STORE CLEARED` or `NOT CLEARED`); the drive handed back, and the kernel must list it again |
| S6 | one reboot, the login tried again up to 40 times (`LOGIN OK after the reboot (try N)`, or STOP: read the instance's state, then terminate), then the timer check: the stop must be armed again for the same deadline |
| S7 | (`--self-terminate-test`) the machine left to its own deadline, the watchdog moved 10 minutes later, so that the machine's own stop is what is tested. The transition reason may carry no time (it can read "User initiated" alone), so a line started at the latest 2 minutes before the deadline reads AWS's state every 10 s from then until a read that starts 5 minutes after the deadline or later (each call cut at 5 s; a call cut so counts as no answer). The stop lies between the last read that found the instance up and the first that found it shutting down or terminated (`SELF_UP_AT` and `SELF_STOPPED_AT`; the latter is the cost's `TERMINATED_AT`). Found shutting down or terminated more than 60 s (the clocks' allowance) before the deadline is early, and found still up at or after the window's end is late: both FAIL. The stop is on time only when that bracket lies wholly inside the window, from 60 s before the deadline to 5 minutes after it. When the reads bracket the stop across an edge of the window, or no read found the instance up before its stop (the line started after it, or AWS did not answer around it), the time is not read and the check says UNTIMED, not PASS (its reads in `s7-poll.log` show which). The line blocks until the window ends, so it runs in the background or detached; it records its own result in `resources.env` and its reads in `s7-poll.log`, and without `DEADLINE` and `IID` it reads and records nothing. The check reads `resources.env` again (the line may run in another shell, or in the background) and goes on once the line has recorded early, late or on time; without such a record it waits until the line's last read has ended, 330 s after the deadline (the read before the window's end, a step of 10 s, the last read, two calls of at most 5 s, and a margin of 10 s). S7 passes on a stop on time, the instance terminated (or shutting down) with the reason `Client.InstanceInitiatedShutdown`, and a watchdog that did not act: the check prints `watchdog.log` and calls it acted only when an attempt found the instance pending, running, stopping or stopped (an attempt after the machine's own stop finds it shutting down or terminated, and does not count); then nothing left |

The layouts: `aws-small.json` is the lane's shape and sizes on image disks of 4096-byte blocks
(no adapter), except two CPUs: dn2 on CPU 4 beside dn1 and fio on 3 and 5, one CPU in each of the
kernel host's queue groups, which group by physical core on the instance (0-1,4-5 and 2-3,6-7);
the kernel stack in its `smoke` mode, numbers discarded, the lane's checks;
`aws-small-drive.json` is one DN on the instance-store drive (picked by model, under the adapter)
and one CN, a 4 GiB volume, points of 1 s + 5 s, numbers discarded, for `raw` and `dnv_legs1`
only (the other cases need more DNs, a second CN or the kernel driver).

Time: by the kit's estimates S4 takes about 2.75 h (the kernel cases about 10 minutes, each pass
of the lane matrix about 78), S5 about 31 minutes. With the launch, the facts and the setup, S1 to
S6 do not fit the default 3 h planned and 4 h hard stop: the time checks would skip S5. Split the
work into sessions (`--steps`; a printout that a later one continues on the same instance stops
after its step 10, section 3) or give `--hours` and `--hard-stop` up to 6. The estimate is long
(the lane's cases take about a third of it): on the instance S4 takes about 84 minutes, the
kernel cases about 6 and both passes of the lane matrix 78. S7 may be the last step of any
session.

The pass list (the small instance's share of the bar before go B):

- every session's guard rails held, S6 and S7 included;
- no session left anything behind;
- the facts are on record and agree with section 6.1, or the owner has said what follows from
  a difference;
- the setup role and the preflight passed;
- the two kernel cases and the full lane matrix passed, twice over;
- on the real drive, through the adapter, `raw` (bare and adapter rows) and `dnv_legs1` passed,
  measure-unclean ran, S5c cleared its store, and the drive went back to the kernel.

Go A's $10 buys about 14 hours of the instance at the price of section 14; the running total is
kept in the progress log and given to the printer as `--spent`.

## 9. The rehearsal (go B)

One i4i.metal in us-east-1, the image of the small-instance sessions, 3 h planned, hard stop
3.5 h, cap $40: the smoke at real sizes, then every case once at small sizes. Its numbers are
never quoted.

| Step | What the printer prints | Kit's estimate |
|---|---|---|
| launch | steps 1 to 9 of section 5 | 18 min (a fixed allowance) |
| setup | the facts before the setup role (compare the model, the formats and the PCI layout with the small instance's; whether IOMMU groups exist, and how many hold the instance-store drives: the kit takes one DN drive per group, so the layouts' four DNs need four), the setup role with `--hugepages 9728` on every NUMA node, the timer check, the facts after it, the preflight | 30 min (a fixed allowance) |
| K0 | the smoke's `kernel` at real sizes on the measured layout `aws-stage-a.json`, which resolves it and saves it on the box (`--save-resolved`); fio's CPUs against the kernel's queue groups | 3 min |
| K1 | `kernel` and `kernel_slices4` at small sizes on `perf/layouts/aws-rehearsal.json`, which saves its own resolution | 10 min |
| hand-over | both saved layouts' drives go to SPDK, whole IOMMU groups at a time (section 6.3); a refusal is collect, terminate, ask, to be expected when the facts show fewer IOMMU groups than the layouts' DNs | 5 min (a fixed allowance) |
| P1 | pass 1, the first bring-up at real size on the drives: the smoke's `raw`, `stock` and `dnv_base` on the measured layout | 9 min |
| S1 to S9 | pass 2: every case of `aws-reduced` but the kernel's, on the rehearsal layout, in the measured run's runs and order (section 10); the drive-sanity figures right after its `raw` (not a stop here) | 72 min |
| U | `measure-unclean --quick` on the measured layout's unclean drive, under the adapter | 10 min (a fixed allowance) |
| end | collect, terminate, nothing left, the cost | 18 min (a fixed allowance) |

Both box modes print, before K0, the note that a refusal of fio's CPUs stops the run's later
cases and is collect, terminate, ask, and right after K0's checks a line `STOP RULE on the box,
from K0 on`: a refusal by K0, by the resolution of a layout or by the hand-over (fio's CPUs; a
drive with a 4096-byte format, decision row 50's question; a drive's IOMMU group with the root
drive's controller in it, or any device but instance-store drives like it, a PCI bridge allowed,
or a root drive the kit cannot resolve; at the hand-over also a box with fewer IOMMU groups than
the layout's DNs, or groups that changed since the resolution) means collect, terminate, ask.
Never wait on the box for the answer, and never change the layout there: the placement of fio
and of the processes is the owner's (decision row 35 for fio's CPUs). The rehearsal records
`HAND_1` and `HAND_2`, the two saved layouts' lists, in `resources.env` as each is read, so that
a new shell can still hand over their union.

`aws-rehearsal.json` is the measured layout's processes, memory, drives (under the adapter),
kernel stack on the drives and full checks, at small sizes (a 4 GiB volume), points of 1 s + 5 s,
the CN core sweep at 1 and 8 cores, the fio floor's range written before it reads, numbers
discarded. Pass 2 runs every case of `aws-reduced` but the kernel's, `raw`, `stock` and
`dnv_base` again among them: 17 cases. By the kit's estimates the session takes about 2.9 h. The
last run is U: by the printer's sums it starts about 147 minutes after the launch checklist
begins. Planned at 2.5 h, the planned end would fall about 150 minutes in, and a delay of a few
minutes would skip U. The rehearsal is planned at 3 h so that U keeps its place last: the
planned end falls 30 minutes before the hard stop, where every run's time check already wants
the run to end, so a run starts only if, by its estimate, it ends by the planned end. U may
start until about 170 minutes in, some 23 minutes after its place by the estimates. A slower
session skips its last runs and names them.

Pass 1 runs on the measured layout, whose table therefore lacks the discard banner: its results
stay in the rehearsal's folder and are never quoted. What else the session must yield, for the
note for go C:

- **the drive-sanity figures** (section 6.5); should the small-size pass not give the read
  figure, write a range first and aim the floor at it;
- **timings** to estimate the measured run again: each run's wall time, the bring-up and teardown
  seconds at real size (pass 1), the fill rate in MiB/s; they become `--case-minutes`;
- **the queue groups the kernel forms**, and whether the kit accepts fio's CPUs (a refusal is a
  stop: section 11);
- **whether the box takes the `performance` governor** (K0's table header); if the box has no
  frequency control whatever, carry on and put it to the owner in the go C note as a named
  exception to decision row 48.

The kit and the scripts may be fixed and redeployed while the session runs; the fixes are
committed. When something needs the owner to decide: collect, terminate, and then ask.

**A second rehearsal.** The rehearsal runs every case at small sizes and only the smoke's three
cases at real size, so two things only the box can show do not run in it: the measured layout's
whole-drive write and the read floor after it (the raw case), and the event cases at real size,
whose dirty store loads read the whole metadata region of the measured layout's pools (the CN
agent waits for a store load at least 60 s plus 1 ms per metadata page: decision row 64). A
second rehearsal runs named runs of the measured run at real size; `--runs S1,S5` prints these
two: the setup, K0 (which resolves and saves the measured layout), the hand-over of that
layout's drives, S1 with the drive-sanity check, S5, then the end. Its hours come from the
rehearsal's timings (for S1 and S5: 2.25 h planned, a 2.75 h hard stop). It is a launch of its
own, under a go B of its own, asked for with its own note.

## 10. The measured run (go C)

One i4i.metal in us-east-1, the same image, 9 h planned, hard stop 10 h, cap $112. The matrix
`aws-reduced` on `perf/layouts/aws-stage-a.json`, from a release stage built from a clean tree,
the tree that passed the bar. The kernel stack goes first, since it needs the drives on the
kernel's driver; after the hand-over the runs are ordered by their value, so a session that runs
late loses as little as possible. The dnv variants are split over two runs, so that a lost
connection costs an hour or less.

| # | Cases | What the run is | Kit's estimate, min | With the known additions, min |
|---|---|---|---|---|
| | | launch with the timer check | 18 | |
| | | setup, facts and preflight | 30 | |
| K0 | the smoke's `kernel` | the kernel smoke: resolves and saves the layout, holds fio's CPUs against the queue groups the kernel forms | 3 | |
| K1 | `kernel`, `kernel_slices4` | `main`'s kernel stack | 42 | about 57 |
| | | the hand-over, whole IOMMU groups at a time (section 6.3); a refusal: collect, terminate, ask | 5 | |
| S1 | `raw` | the bare drive, written whole once, its bare rows and the 12 rows through the adapter | 69 | |
| | | the drive-sanity check, `drive_sanity.py` on S1's results; FAIL: collect, terminate, ask | | |
| S2 | `stock`, `stock_forklvol` | stock SPDK | 44 | about 51 |
| S3 | `dnv_base` | the dnv stack as it is | 43 | about 48 |
| S4 | `dnv_floor` | the dnv stack with every cost switched off | 20 | |
| S5 | `x_failover`, `x_resync`, `x_unclean` | the event cases | 18 | about 29 |
| S6 | `measure-unclean -- --bases nvme,malloc --nvme-traddr <the saved layout's unclean drive> --nvme-blk4k` | the unclean load on a real drive | 18 | |
| S7 | `dnv_zoa_off`, `dnv_legs1`, `dnv_legs3`, `dnv_nogate` | the dnv variants, part one | 42 | |
| S8 | `dnv_slices4`, `dnv_md_inline`, `dnv_cluster4m` | the dnv variants, part two | 35 | about 37 |
| S9 | `x_cores_stock`, `x_cores_dnv` | the CN core sweeps | 55 | |
| | | collect, terminate, the nothing-left check, the cost | 18 | |

The kit's estimates come from `run_perf.py --plan` (measure-unclean's and the fixed steps' are
fixed allowances); the additions cover what that estimate times too short: the capped copies, the md
check, three repetitions of the failover case, the writer of the snapshot pause
([../README.md](../README.md), working choice 47; [open_questions.md](../../open_questions.md)
B22). S1 to S4 give the headline numbers. S5 and S6 are quick and give the failover pause and the
dirty load's time on real drives; S7 to S9 come after.

The measured printout carries the same note on fio's CPUs before K0 and the same `STOP RULE`
line after it as the rehearsal's (section 9).

While it runs:

- **No code change:** what is measured is the tree that passed the bar.
- **Each run** is preceded by the time check and followed by its results on the build host, a
  line in the progress log, and a look at the watchdog and the timer.
- **A case that fails** may be diagnosed on the box for 15 minutes at most, and re-run once at the
  end if the time check lets it.
- **At the planned end**, or once the list is through, nothing more starts: collect, terminate,
  confirm nothing is left, work out the cost.
- **Stops:** section 11.

## 11. Stop rules

| When | Then |
|---|---|
| The timer check fails | Terminate straight away and fix it; on the box, launching again takes a new go. |
| On the box, something needs the owner to decide | Collect, terminate, and only then ask: never wait on a box that bills. |
| On a small instance, something needs the owner to decide | Ask; the instance can wait until its own hard stop. |
| A drive offers a format of 4096-byte blocks | Stop and ask (decision row 50); on the box, collect, terminate, ask. |
| The clocks of the build host and the machine differ by more than 60 s, or the machine gives no time | Start nothing. Set the build host's clock right, then ask. |
| A login loop gives up (40 tries) | Terminate (step 12) and stop; after S6's reboot, read the instance's state first. |
| The user-data check fails before the launch | Write the user data again (step 4) and check again; launch nothing before. |
| fio's CPUs are refused by the kit | Collect, terminate, ask, bringing the kit's message with the kernel's queue groups in it. |
| K0's resolution or the hand-over is refused by the kit (among the reasons: fewer IOMMU groups than the layout's DNs, a drive's group with the root drive's controller in it, or any device but instance-store drives like it, a PCI bridge apart) | Collect, terminate, ask, with the reason it gave. |
| In the measured run, the drive-sanity check fails | Collect, terminate, ask. |
| In the measured run, a case fails | Diagnose for 15 minutes at most, change no code, and run it once more at the end if there is time. |
| A run could not end 30 minutes before the hard stop | Skip it and name it in the report. |
| The planned end has come | Start nothing else; collect, terminate, check, work out the cost. |
| The build host's public address has changed | Swap the group's rule for one with the new /32; never a wider one. |
| A cap would be exceeded | Stop and ask before spending. |
| No us-east-1 zone has i4i.metal capacity | Stop and ask; no other type or region without the owner. |

## 12. After an interruption

The laptop that drives the session (the build host) can sleep, restart or drop off the network,
and the shell that drives the session can be restarted. A broken
ssh connection ends the run it carried on the machine (`scripts/vm/run.sh` hands the hang-up on
to the run); finished runs are already on the build host. Then:

1. Read the progress log and `results/aws/<run>/resources.env`.
2. Look the instance up in AWS by its tag `Run=<run>`.
3. **Still running:** make sure the deadline is still ahead; restart the watchdog (source
   `resources.env`, then step 7's start line: `watchdog.sh` stays in the run's folder); log in
   and run the timer check again; see whether a run is still in progress; collect whatever the
   machine holds; run the clean step (`scripts/vm-run.sh clean`); carry on with the next run if
   its time check passes. A lost run is only repeated at the end, time permitting.
4. **Gone** (past the deadline): do the nothing-left check and the cost, and tell the owner what
   the interruption cost.
5. Should the build host's public address have changed, replace the group's rule before anything
   else.

## 13. The owner's part

**Before go B and go C** the go's note (section 2) asks the owner to confirm that the laptop
driving the session will stay awake and connected for all of it: automatic updates held off for
the day, mains power with sleep and hibernation off and the lid open, the same network and VPN
throughout; and that the owner can be reached throughout.

**How the owner stops everything by hand.** In the EC2 console, choose the region US East (N.
Virginia), open Instances, filter on the tag `Project = dnv-perf`, then Instance state,
Terminate; afterwards the security group and key pair called `dnv-perf-<run>` may be deleted.
From any shell that has the CLI:

```
aws ec2 describe-instances --region us-east-1 --output text \
    --filters Name=instance-state-name,Values=pending,running,stopping,stopped \
    Name=tag:Project,Values=dnv-perf --query 'Reservations[].Instances[].InstanceId'
aws ec2 terminate-instances --region us-east-1 --instance-ids <every id it printed>
```

## 14. Hours and cost

Prices read on 2026-12-13 (AWS's price list, us-east-1, Linux, on demand, effective 2026-12-01):
i4i.metal $10.982 an hour, i4i.2xlarge $0.686 (i3en.metal $10.848, not used without the owner).
gp3 about $0.08 per GB-month and a public IPv4 address about $0.005 an hour (the printer's own
figures for these two, not read again: step 1 reads the instance's price only). With H the hours
from launch to termination (billed per second):

```
cost = H x P_instance + S_root x P_gp3 x H / 730 + H x P_ipv4
```

The printer computes the cost planned and at the hard stop from the price given, and step 13 the
session's own from the launch and termination times. With `--spent` and `--spent-total` its header
also shows what the session leaves under go A's $10 and under the $200 ceiling (section 3). One Cost
Explorer query a day later ($0.01, part of the session's cost) is meant to confirm it, by the
session's days and service: the `Run` tag is not an active cost allocation tag. The account is not
enabled for Cost Explorer (the query is refused), a setting that is the owner's to change; until
it is, the computed cost stands and the bill is the check.

At the prices above, with the 100 GiB root volume, the address and the query (the printer's
header gives the same figures):

| Session | Hours | Dollars | Cap |
|---|---|---|---|
| The small-instance sessions (i4i.2xlarge) | at most 6 each, about 14 in all | 0.686 an hour | 10 for all of them (go A) |
| The rehearsal (i4i.metal) | 3 planned, 3.5 at most | 33.00 planned, 38.50 at the hard stop (the instance alone: 32.95 and 38.44) | 40 (go B) |
| A second rehearsal (i4i.metal) | as planned, 3.5 at most | by its hours | 40 (a go B of its own) |
| The measured run (i4i.metal) | 9 planned, 10 at most | 98.99 planned, 109.99 at the hard stop | 112 (go C) |
| Every session of every go together | | | 200, the ceiling |

**The kit's estimates** (`python3 perf/run_perf.py --plan --layout
perf/layouts/aws-stage-a.json --matrix aws-reduced`, which starts nothing): 368 minutes of cases
(6.1 h) for `aws-reduced`, of which about 15 minutes are the raw case's adapter rows; 548 (9.1 h)
for `aws-full`. Per run they are the "kit's estimate" column of section 10. With the fixed steps
(launch, setup, hand-over, end: 71 minutes) the measured run comes to about 7.7 h, and with the
steps the estimate times too short (the "additions" of section 10, about 40 minutes;
[../README.md](../README.md), working choice 47) to about 8.3 h: about 40 minutes to spare inside
the 9 h planned. Against that, the lane's cases take about a third of the kit's estimate for the
lane, most of which is allowances. Before go C the rehearsal's own timings replace all of these
(`--case-minutes`). On `aws-rehearsal.json` the kit estimates 82 minutes for `aws-reduced` (pass 2
is all of it but the kernel cases' 10); on `aws-small.json` 78 for the lane matrix.

## 15. How the numbers must be read

The report gives these limits (decision row 56; [open_questions.md](../../open_questions.md)
B23); they follow from how the kit is built.

- **One box, loopback only:** no figure includes the cost of a real network.
- **A single run per point:** no error bars (the failover case keeps its three events of each
  kind).
- **High queue depths hit the drives' own ceiling:** 400,000 random-read and 220,000
  random-write IOPS per drive.
- **New drives:** far from full.
- **No core set for the kernel stack:** its work happens in kernel threads nobody pins, so the
  stacks are compared by the whole box's CPU time per IO and by latency, not by throughput on an
  equal number of cores.
- **SPDK's pollers look fully busy to the operating system:** the table's "CN busy" column holds
  the true share.
- **The adapter is under every SPDK stack and under none of the kernel's:** the raw case's
  adapter rows measure what it costs.
- **512-byte drives:** the kernel stack's volumes have 512-byte blocks and the SPDK stacks'
  4096; every measured IO is at least 4 KiB.
- **The drives lack Write Zeroes:** zeroing a new cluster writes real zeros, in every stack that
  zeroes.
- **4 KiB atomicity rests on AWS's torn write prevention** (decision row 52) and not on the
  standard fields of the drive; a run supports no crash-consistency claim.

## 16. What the run feeds

A measured run answers the questions of [docs/MEASURED_VALUES.md](../../docs/MEASURED_VALUES.md)
section 4 that need real drives, and its figures go there (section 1.1 gives the setup, sections 2
and 3 the figures): the unclean-load time on real drives (`x_unclean` and measure-unclean's nvme
base) and the failover pause (`x_failover`); the drives' facts (`dlfeat`, `oncs`, `awupf`,
`nawupf`, `vwc`), with the first-write rows showing what zeroing costs without Write Zeroes;
rebuilding (`replace_leg`); the first write and the write rate after a snapshot; IOPS per CN
core, stock against dnv. The report names the decisions that then wait for the owner. What a run
on one box cannot answer, and what no run measured, are
[open_questions.md](../../open_questions.md) A16 and C2.
