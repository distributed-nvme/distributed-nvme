# Round 5: the blobstore prototype

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 5, for the blobstore prototype |
| Produced | 2026-12-05 |
| Trees | SPDK 26.09.0 at `spdk-26.09`, the tree that rounds 1 to 4 read. For the Linux host, R1 also read the author's 7.3 tree at `linux-7.3` |
| Web | R3 read upstream SPDK reviews on review.spdk.io, the six named below in full, and GitHub issues on 2026-12-05, between 18:33 and 18:46 UTC, through the sites' own APIs, not through a tool that summarises pages |
| The plan | `blobstore/docs/blobstore_prototype_plan.md`, outside this folder |

## What this round did

On 2026-12-05 the author asked for a plan, written for an implementer, to change SPDK's
blobstore and lvol code so that it works for the design in this record, with a test plan in a
VM. The request is quoted at the top of `grilling_rounds.md`.

Four readers (AI agents) did the reading for the patches that such a plan needs: R1, R2 and R4
read the SPDK 26.09.0 tree, and R3 read the upstream reviews and checked them against the same
release. The session that ran the round, here called the main session, then read the key claims
again in the code itself; they are listed below. The main session also put 35 questions (Q1 to
Q35) to the author in four rounds, and the author answered each round in one message.

Nothing was built or run: no SPDK build, no test, no VM. R3 used git on a fresh clone of
upstream SPDK to see whether the reviews apply to v26.09 (`git apply --check` and `git am`, on
throwaway branches). R4 pulled one Docker image (`ubuntu:26.04`) by mistake, through a quoting
error; nothing ran in it. Every statement in these files that a code path fails, leaks or loses
data is a reading of the code, not something seen.

## The files

| File | What it is |
|---|---|
| `R1_allocation_path.md` | One reader: the allocation path, mapped for zero-on-allocate, the no-space status, the allocation window, the growth reserve and the option plumbing. It ends with a list of the points where the code disagrees with this record |
| `R2_teardown_snapshot_load.md` | One reader: close, unload and abandon, the snapshot race and its guard, and loading and unloading outside examine. Section 6 lists the points where the code disagrees with this record |
| `R3_upstream.md` | One reader: upstream reviews 29522, 29523, 29524, 29525, 29555 and 29556, whether each applies to v26.09, the master branch since v26.09, and related GitHub issues |
| `R4_build_and_test_infra.md` | One reader: how to build SPDK 26.09.0, run it in a VM, and test blobstore and lvol changes with the unit tests, the functional scripts and the stock error and delay bdevs |
| `grilling_rounds.md` | The 35 questions the main session put to the author, each in full, and the author's four answers, word for word |

The five files are byte-for-byte copies of the working files in
`blobstore-prototype/` (the four reports are in its
`research/` folder), as they were on 2026-12-05. The upstream patch files that R3 saved there
(`blobstore/docs/upstream/`) were not copied, like the other downloaded sources (`METHOD.md`). The
working folder also holds `blobstore/docs/STATUS.md`, the main session's running summary of the answers. It was
not copied: `grilling_rounds.md` has the answers word for word.

R4's recommended path (build in a container, run the unit tests in the VM) was written before
the author's answers. The author chose to run the unit tests on the desktop (Q8) and to build SPDK
natively there (Q16).

## How to read the tags in these reports

Each report marks the basis of its facts in its own way. In this record's words (`METHOD.md`):

- R1: [src] is read in the tree, [inf] is inferred from code that was read.
- R2: [read] is read in the tree, [inferred] is inferred, [patch-text] is read in the text of
  review 29555, which is not in the tree.
- R3: facts from the web carry the time they were fetched (UTC). Its apply checks ran git on a
  clone; nothing was compiled.
- R4: read in the tree and its documents. "(verify)" marks what could not be checked without a
  VM.

## What the main session checked in the code

Read in the SPDK 26.09.0 tree on 2026-12-05:

- `lib/blob/blobstore.c` lines 1883-1894: `blob_persist_complete_cb` passes 0 to each waiter of
  a metadata save, whatever happened. Only the waiter whose own request carried a failed IO sees
  an error (`CORRECTIONS.md` H1).
- `lib/blob/blobstore.c` lines 2425-2429: `blob_persist_generate_new_md` fails with -ENOMEM when
  no metadata page is free for the blob's page chain. That failure carries no IO error, so it is
  reported as success to every waiter (H1).
- `lib/blob/blobstore.c` lines 9239-9262: `blob_close_cpl` frees the blob only when it sees no
  error. Because of the first point, it sees none even when the save's IO failed (H2).
- `lib/lvol/lvol.c` lines 983-1002: `lvol_close_blob_cb` keeps `ref_count` and `lvol->blob` when
  the close reports an error, so it keeps a pointer to the freed blob (H2).
- `lib/bdev/scsi_nvme.c` line 39 and `lib/bdev/bdev.c` lines 8249-8254: NVMe Capacity Exceeded
  maps to SCSI MEDIUM ERROR, and a generic failure maps to ABORTED COMMAND (new finding 10).

## Where the findings went

- Statements of this record that round 5 changed: `CORRECTIONS.md`, part H (H1 to H7). The
  briefs `topics/02_spdk_lvol_blobstore.md` and `topics/08_custom_mirror_gate_and_layering.md`
  were fixed to match, and both now give the prototype's patch list.
- The author's decisions: `DECISIONS.md`, part 1, rows 8 to 11 (O12, O13, and the settled parts of
  O7 and O11), and one line under O1.
- Findings that change nothing this record said: the list below.
- R1's list of disagreements and R2's section 6 hold a few more points than part H and the list
  below. Those were not carried into the record in this update.

## New findings

These add to the record and correct nothing in it. The tags are the record's: [checked] means a
reader read it and the main session read the same lines; [read] means one reader read it in the
tree or in a document; [inferred] means reasoning from code that was read; [web] means read on
the web on 2026-12-05.

1. **A failed allocation leaks what it claimed.** When the copy-on-write of a new cluster fails,
   in its write (`lib/blob/blobstore.c` lines 2826-2830) or its read (2843-2846), neither the
   claimed cluster nor a metadata page claimed for a new extent page is released. When the
   allocation cannot start its request (2963-2972), the cluster is released but such a page is
   not. A clean unload writes the bitmaps from memory, so the leak survives clean restarts; only
   an unclean or forced recovery rebuilds them. Round 3 had named a missing release in passing
   (`evidence/round3_custom_modules/facts_blobstore-patches.md`, C1-zero-on-allocate). [read]
   (R1 P1.3; R1's list of disagreements, item 4)
2. **A Write Zeroes allocates.** In stock code a Write Zeroes to an unallocated cluster of a thin
   blob takes the write path: it allocates the cluster, maps it, and then zeroes the range asked
   for (`lib/blob/blobstore.c` lines 3237-3274). With zero-on-allocate the cluster would be
   zeroed twice. `topics/02` had this as reasoning; R1 read it in the tree. [read] (R1 P1.4; R1's
   list of disagreements, item 8)
3. **lib/lvol passes the caller's raw options.** `spdk_lvs_init` hands the caller's options, not
   its size-checked copy, to `setup_lvs_opts` (`lib/lvol/lvol.c` line 717). A new option read
   there would read past the end of an older caller's structure. [read] (R1 P1.9; R1's list of
   disagreements, item 7)
4. **Failed loads write a clean flag.** This confirms `topics/02` ("Clean or unclean on disk",
   third point) and names the code. The load-failure paths call `spdk_bs_unload`
   (`lib/lvol/lvol.c` lines 221, 300, 317, 334 and 387; `module/bdev/lvol/vbdev_lvol.c` lines
   1690 and 1698), for example after a store name already in use or a failed claim. That writes
   the bitmaps and clean=1 to a store this process never owned. [read] (R2 2.7, item 5; 2.8)
5. **A claim failure at create destroys the device under a live store.** When
   `bdev_lvol_create_lvstore` cannot claim the base, it destroys the store's device while the
   store stays alive (`module/bdev/lvol/vbdev_lvol.c` lines 184-189). The examine path unloads
   instead. [read] (R2 section 0, item 6; 4.3)
6. **A hot-remove during a load is lost.** If the base is removed while a load runs, through
   examine or a load RPC, the lvol module finds no record of the store: the record is made only
   after the load and the claim (`module/bdev/lvol/vbdev_lvol.c` lines 143-153 against line
   1705). Nothing unloads the store afterwards, and the removal of the base then waits for ever.
   [read] (R2 section 0, item 5; 4.5, item 4)
7. **Two loads of one bdev.** A load RPC, as the prototype adds one, could load a bdev that
   examine is loading at the same time, when auto-examine is on. Each load writes (the rebuilt
   bitmaps, the cleanup of unfinished snapshots) before it claims the bdev. [read] (R2 4.5,
   item 3; grilling Q29)
8. **Upstream reviews 29522 and 29523.** The record did not name them. 29522 is a one-line fix in
   `lib/blob/request.c`: a batch reports the error it gathered, not the status of its last IO.
   Round 2 had seen that problem (`evidence/round2_verification/spdk_lvol-write-path.md`, other
   findings). 29523 makes the unclean load stricter: a page that fails its checks ends the load
   with -EILSEQ instead of silently cutting the blob's page chain short, and a cluster that two
   blobs name is counted once. It applies on top of 29522. [web] (R3 1.3, 1.4, 2.2)
9. **The state of the six reviews.** On 2026-12-05 reviews 29522, 29523, 29524, 29525, 29555 and
   29556 were all open (NEW), and none had a human review. Their Verified -1 votes came only from
   the bot that flags a patch with no update for four weeks; the latest patch set of each had
   passed CI before that. In their chain order all six apply to v26.09. The master branch had no
   blob or lvol fix after v26.09 to carry. [web] (R3 Summary, 2.2, 3)
10. **The no-space status, details.** `lvol_op_comp` (`module/bdev/lvol/vbdev_lvol.c` lines
    862-877) turns every error other than -ENOMEM into a generic failure, and a bdev module
    cannot set the NVMe do-not-retry bit; both confirm the record. New: once an lvol answers
    Capacity Exceeded, as the no-space patch makes it do, its SCSI users (iSCSI, vhost-scsi) get
    MEDIUM ERROR (`lib/bdev/scsi_nvme.c` line 39), where today's generic failure gives them
    ABORTED COMMAND (`lib/bdev/bdev.c` lines 8249-8254).
    [checked] (R1 P2.2, P2.3; checked by the main session) What a Linux host does with Capacity
    Exceeded is `CORRECTIONS.md` H7.
11. **A possible gap in review 29555.** The freeze that 29555 adds waits for cluster allocations
    in flight. It may not wait for unmap frees already in flight (`pending_free_cluster`). A late
    free could then release a cluster that the clone allocated right after the snapshot: a debug
    build would stop on an assert, and a release build would free a cluster still in use. Not
    reproduced. The plan tests it with a unit test before it changes anything. [inferred] (R2
    section 0, item 8; 3.5; 3.8; grilling Q30)
