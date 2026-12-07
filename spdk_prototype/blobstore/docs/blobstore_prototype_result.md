# Blobstore prototype: results

> **Carried document** (2026-12-06). This file is the entry to `blobstore/docs/`, a set copied from
> the original desktop whose layout changed: every path in it, absolute or relative, was rewritten
> mechanically to a path inside `spdk_prototype/` or to a label; nothing else changed. Labels:
> `spdk-26.09/` upstream SPDK v26.09 (the clone the bootstrap makes), `blobstore/spdk/` the fork,
> `main:` a file on branch main, `linux-7.3:` Linux v7.3 source (not in the repo), `<test-vm>`,
> `<user>`, `<scratch>` (a session folder, not kept), "(local only, not in the repo)" for what stayed
> on that desktop, `<project-root>` and `<main-checkout>` its two checkouts of this repository.
> Retired names: `spdk-dnv` was the patched SPDK clone (its commit ids stay; `docs/HISTORY.md` maps
> them to the replayed commits), `spdk-dnv-vm` and `spdk-dnv-rel` its VM debug and release builds,
> `spdk-dnv-rv` and `spdk-dnv-wt` two work trees of it, `blobstore-prototype/` the working folder.
> SPDK paths without a prefix (`lib/blob/blobstore.c`, `scripts/rpc.py`) mean SPDK's own tree.
> Superseded by README.md: sections 11.1-11.3 and the old helper scripts named throughout (`vm/*.sh`,
> `unit_each.sh`, `verify_commit.sh`, `p16_release.sh`, ...), which were not carried.

Plan: `blobstore_prototype_plan.md` (this folder). Work done from the evening of 2026-12-05 to
2026-12-06 10:15, on the desktop and in the VM `<test-vm>` (libvirt
`<test-vm>`).
Day-by-day status, with every commit id and result folder, is in
`blobstore/docs/PROGRESS.md`. This file is the summary: what was done, what was found, what
you still have to decide, and how to pick the work up again.

Nothing was pushed or posted anywhere. All commits are local, in `spdk-dnv` only. Nothing was
committed in the distributed-nvme repository.

---

## 1. In short

- **The series exists and is green.** Branch `dnv/blobstore-prototype` in `spdk-dnv`, top
  `6b7449242`, holds 30 commits on SPDK v26.09 (`0bbb7fe4dccf`): the functional test commit, the
  4 carried Gerrit patches (29522, 29555, 29556, 29523), and 25 commits of our own. Every plan
  patch (1 to 14, and the conditional 3a) is in. Three commits are additions beyond the plan
  that came out of review (section 2, D2 and D3).
- **Every test passes at the top commit:**
  - desktop, the 4 unit-test binaries: blob_ut 805, lvol_ut 55, vbdev_lvol_ut 58, blob_bdev_ut 8
    tests (stock: 500, 37, 23, 8). `./test/unit/unittest.sh`: 97 CUnit binaries, 2036 of 2036
    tests pass;
  - VM debug build: the dnv functional tests F0 to F13, 37 of 37 cases pass (F3 at 5 and at 10
    rounds);
  - VM release build: the same 37 of 37 (F3 at 30 rounds);
  - SPDK's own `test/lvol/lvol.sh` (with esnap), `blobstore_grow.sh`, `max_growable.sh` and
    `nvmf_lvs_grow.sh` pass on both builds, as they did on stock (phase 0).
- **Every defect the plan targets was reproduced on stock first.** On stock, 14 of 23 cases fail
  as the plan predicted. The other 9 are harness, sanity and control cases, which pass on stock
  by design. Each failing case turns green with the patch named for it.
- **Measurements M2 and M3** ran on aio bases only. The VM has no NVMe disks, so M1 and the
  hard-reset crash model were skipped.
- **The investigation record got additions only:** results in `TO_MEASURE.md` items 2, 4, 5, 6,
  14, 16, 17 and 19, and a new part I in `CORRECTIONS.md`. No other record file was touched.
- **Seven decisions are yours** (section 2). Until you decide, the branch keeps the state
  described there.

---

## 2. Open decisions

### D1. Gerrit 29523 and interrupted blob deletes (changes the patch list; recommendation: A)

- **What we found.** 29523 (patch 13, carried unchanged) makes dirty recovery reject a blob
  whose root md page points at an invalid chain page.
  - A blob delete zeroes the root page and the other chain pages in ONE batch
    (`blob_persist_zero_pages`), so the writes can land in any order.
  - A crash, or a failed write, can therefore leave a valid root page pointing at a chain page
    already zeroed.
  - With 29523, the next dirty load of the WHOLE store then fails with -EILSEQ, and
    `force_recover` does not help.
  - Stock loads the store, and only leaks the half-deleted blob's root md page and blob id.
- **Who is hit.** Blobs whose md spans 2 or more pages. For an lvol that means about 500 or more
  allocated extent pages: about 1 TiB written at 4 MiB clusters, or 256 GiB at 1 MiB, sooner if
  fragmented. Large xattrs also count. A unit test confirms it.
- **Options:**
  - **A (recommended).** Add patch "13a lib/blob: zero a deleted blob's root md page before its
    other md pages", placed BEFORE 29523, so that no commit in the series has the regression.
    It also fixes the stock leak. Draft: `docs/evidence/blobstore/20261206-0234-p13-29523/fixer/draft_13a.diff`
    and `draft_13a_msg.txt` (about 30 lines of code plus a power-failure-loop test).
    - It was red and green on the old base: it fails on stock and on 29523, and passes with the
      fix.
    - On 2026-12-06 it was checked to apply cleanly, with `git apply --check`, both to
      `a77fba51d` (the commit before 29523) and to the top. It has NOT been built or tested on
      the final series yet.
  - **B.** Keep 29523 as it is, and record the risk in Appendix C.
  - **C.** Drop 29523. This loses its stricter recovery checks, and F13 `bad_chain_page` fails
    again.
- **If A:** see section 11.4 for the steps (insert, rebuild, unit_each, VM suite).
- **Until you decide:** 29523 stays committed as carried, and 13a is not committed.

### D2. The snapshot-failure commit `750ae8e42`, and the other snapshot/clone failure-path bugs

- **The commit.** Patch 4 item 5 (a failed persist leaves the blob dirty, so its change is
  written later) made old bugs in the snapshot-create and delete-snapshot error paths write their
  half-reverted state to disk at once.
  - The commit "lib/blob: undo snapshot and delete-snapshot changes when their md sync fails"
    adds the revert paths.
  - It also fixes two stock bugs met on the way:
    - a failed delete-snapshot never unfroze the clone;
    - recovery asserts, or dereferences NULL, when it deletes an unfinished snapshot that has a
      parent.
  - It also fixes a use-after-free (v26.09 `:6848`: a failed sync of a new snapshot destroys
    origblob's shared back_bs_dev; patch 4 also makes it reachable from md page exhaustion) and
    a clone-list corruption (`:8293`: the snapshot's last sync fails during a delete).
  - It is an addition beyond the plan. The reviewers recommend keeping it: dropping patch 4
    item 5 would not remove the need for it (stock writes the same state at the blob's next md
    write), and would lose the Q22 guarantees.
  - The small commit `65c71f28f` "lib/lvol: put the old name back when a rename fails" is
    needed for the same reason (item 5 would otherwise write a failed rename's new name later).
- **Question 1:** keep `750ae8e42` (and `65c71f28f`)? Current state: kept.
- **Question 2:** the reviewers found more pre-existing bugs in the same family that the series
  does NOT fix. All of them need a base IO error during a snapshot, clone or delete:
  1. After a failed snapshot, the leftover SNAPSHOT_IN_PROGRESS blob still names origblob's
     extent pages. Once origblob reuses them, every later dirty load fails with -EILSEQ (clean
     loads silently skip the leftover).
  2. Delete-snapshot rewrites a shared extent page in place before the clone's md sync, and
     does not undo it on failure. After a reload the clone and the snapshot share a cluster: the
     snapshot is corrupted, and the cluster is freed when the clone is deleted.
  3. Delete-snapshot ignores the error of that in-place extent-page write: it returns 0, and the
     data is lost after a reload.
  4. Clone create ignores a failed create (a NULL dereference).
  5. A dirty load counts free clusters wrong when two blobs map one cluster.
  6. Load recovery: when the close of the unfinished snapshot fails inside
     `bs_delete_corrupted_blob()`, the freed blob is handed to `spdk_bs_iter_next()` (a
     use-after-free during the load).
  7. A delete-snapshot whose last sync fails and whose delete then also fails can leave the
     snapshot's root page on disk naming clusters the clone owns. This takes two failures in a
     row; stock needed one.

  Options: leave them recorded (current choice), or add a "snapshot failure paths" patch to the
  series. Scratch reproducers: `docs/evidence/blobstore/20261205-2200-p4-revert-review/` and
  `results/20261205-p4rv-scope-alt/` (local only, not in the repo). The full list, with code references, is in the `750ae8e42`
  commit message ("Not fixed").

### D3. The create-tracking commit `6b7449242` (changes the patch list)

- **What it is.** "bdev/lvol: track lvol store creates in progress". It came out of the patch-14
  review rounds and is not in plan 6.15. It fixes stock races of `bdev_lvol_create_lvstore`:
  - a hot-remove of the base during `spdk_lvs_init()` is lost: the store is listed and holds the
    base until it is deleted or unloaded, so `bdev_*_delete` of the base hangs;
  - a create while a load (examine or `bdev_lvol_load_lvstore`) is still reading the store writes
    a new store over it;
  - two creates on one bdev race;
  - a load can read a store that is being created.
- **How the fix behaves:**
  - A create that arrives while lib/lvol is still reading the bdev's store waits for the load,
    then runs as if it had been sent then. It succeeds on a blank bdev, and gets -EPERM if the
    load found a store. A create sent later (during the lvol opens, when the base is already
    claimed) fails at once, as on stock.
  - A second create on the same bdev gets -EBUSY.
  - A hot-remove during a create unloads the new store, and the create answers -ENODEV.
  - SPDK's own tests never reach these windows.
- **It is the last commit, so it can be dropped on its own.** The series without it builds and
  its unit tests pass (`5ef842fc9`: vbdev_lvol_ut 56/56). The VM suite was not run on
  `5ef842fc9` alone.
- **For dnv** (auto examine off, one agent), only "hot-remove during a create" matters. A long
  `--clear-method unmap` makes that window seconds long.
- **Options:**
  - **keep** (current);
  - **drop** it, and add an Appendix C row: "Create path (stock): a hot-remove during
    spdk_lvs_init() is lost (base held until the store is deleted or unloaded; dnv recovers with
    bdev_lvol_unload_lvstore); a create racing a load or another create may overwrite a store";
  - **reduce** it to the hot-remove handling plus create-on-create -EBUSY, without the waiting
    creates. Then `vbdev_lvs_hotremove_cb()` must mark both a load and a create.

### D4. Patch 5: the release rule when a failed md write may have reached the disk (non-blocking)

- **The situation.** After a failed insert, the allocating thread releases the new cluster and
  extent md page (`blob_insert_cluster_cpl` -> `blob_insert_cluster_revert`) even when the failed
  write may have landed. That happens in two cases:
  - (a) the write of an existing extent page fails (if it landed, the disk maps the cluster);
  - (b) the md sync of a new extent page fails after its root page write was submitted
    (`blob->md_root_may_be_new`).
- **The risk.** If another blob takes that cluster or page before this blob's next successful
  write of it, a crash in that window leaves two blobs mapping it. This is stock behaviour (also
  with 29555 and 29556), and patch 5 does not make it worse.
- **Options:**
  - **A.** Keep releasing (current code), and accept the crash window.
  - **B.** Keep the claim when the failed write may have landed, as patch 4 already does for a
    failed create and a failed unmap free ("a leak is safe, a double use is not"). This needs a
    keep-claim signal from the md thread to the revert. The cost: the cluster or page leaks across
    clean restarts until a dirty load. It would be a follow-up commit.
- Details: `docs/evidence/blobstore/20261205-2153-p5-alloc-release/notes.md`.

### D5. A stock lib/lvol leak on create failure (needs a new commit if wanted)

- **The bug.** When `spdk_lvs_init()` fails after `spdk_bs_init()` succeeded (the super blob's
  create, open, set_super, sync_md or close fails), `exit_error_lvs_req()` calls back first. Only
  then does it call `spdk_bs_destroy()`, and it ignores the result.
  - With the super blob still open, the destroy refuses with -EBUSY.
  - On a failing base, the super block's write zeroes fail.
  - Either way the blobstore is orphaned, and the base's write descriptor stays open for ever.
- **Why it matters.** This is the likely end of "hot-remove during a create" on a base that fails
  IO, such as a lost NVMe-oF path. After it, the base's unregister never completes.
- **Fix design** (not implemented), in the spirit of patch 12b: close the super blob first, call
  back only after the destroy completes, and abandon and unload if the destroy fails. See
  `docs/evidence/blobstore/20261206-0617-p14-review2-fix/notes.md`, section A2.
- **Options:** add a lib/lvol commit, or record it in Appendix C.

### D6. The investigation record's briefs

- Results were only ADDED to the record (section 8).
- The record's own `METHOD.md` also asks to fix the estimates in the `docs/investigation/topics/` briefs once an
  item is measured, and `CORRECTIONS.md` says the briefs should state corrected facts. Examples:
  `topics/02` on crash repair of an unfinished snapshot, R2 3.8's proposed fix, and 29523.
- That is more than adding results (plan 0.2 rule 7), so it was not done. Do you want the briefs
  updated?

### D7. A VM change for NVMe disks (only if you want M1 and the crash model)

- The VM has no emulated NVMe disks and no sysrq. So measurement M1 (unclean load time on a
  1.2 TiB disk, `TO_MEASURE` item 3) and the optional hard-reset crash model (plan 8.1 step 4)
  were skipped.
- Both need the VM recipe of plan Appendix A (two NVMe disks via `<qemu:commandline>`, and
  `kernel.sysrq=1`).
- Nothing was changed on any VM.

Also yours: whether any of the stock bugs in section 9.2 should be reported upstream. Nothing was
posted.

---

## 3. The branch

### 3.1 Where

| Item | Value |
|---|---|
| Repository | `spdk-dnv` (SPDK_A; desktop debug+ASAN+UBSAN build, built at the top) |
| Branch | `dnv/blobstore-prototype`, top `6b7449242` |
| Base | v26.09, `0bbb7fe4dccf` |
| Size | 58 files, +22,536 / -1,306 lines; outside `test/`: 37 files, +4,213 / -401 |
| Same commits also on | `dnv/rebased` (where the final series was built) |
| VM trees | `spdk-dnv-vm` (SPDK_B, debug) and `spdk-dnv-rel` (SPDK_C, release), both built and deployed at `6b7449242` (`DNV_SOURCE`) |

### 3.2 The 30 commits, oldest first

Kind: **carried** = upstream Gerrit change via `git am`, kept with its author, message,
Signed-off-by and Change-Id; **own** = new; **addition** = own, not in the plan, needs your
approval.

| # | Commit | Subject | Plan | Kind | Default |
|---|---|---|---|---|---|
| 1 | `fb2ae0a83` | test/lvol: add dnv reproducers for blobstore and lvol defects | phase 1 | own (tests only) | - |
| 2 | `58cebd16f` | blob: preserve earlier errors in sequence-to-batch completion | P1 (29522 PS1) | carried | always |
| 3 | `07da0a275` | lib/blob: never write an extent page over md page 0 | P2 (29555 PS3) | carried | always |
| 4 | `b82a10850` | lib/blob: don't complete I/O to a new cluster before its mapping is persisted | P3 (29556 PS3) | carried | always |
| 5 | `87b21f300` | lib/blob: freeze also waits for cluster frees in flight | P3a | own (broader than plan) | always |
| 6 | `750ae8e42` | lib/blob: undo snapshot and delete-snapshot changes when their md sync fails | (P4 review) | **addition** (D2) | always |
| 7 | `bcad4b429` | lib/blob: report metadata persist errors to every waiter | P4 | own | always |
| 8 | `65c71f28f` | lib/lvol: put the old name back when a rename fails | (P4 review) | addition (needed by P4 item 5) | always |
| 9 | `d6c6e8646` | lib/blob: release the cluster and md page of a failed allocation | P5 | own | always |
| 10 | `b5e270d14` | lib/lvol: pass the validated options copy to setup_lvs_opts | P6 | own | always |
| 11 | `30960f9b9` | lib/blob: optionally zero a thin cluster before mapping it | P7a | own | opt-in |
| 12 | `4ff810423` | lib/lvol: pass zero_on_alloc to the blobstore | P7b | own | opt-in |
| 13 | `1a74af755` | bdev/lvol: add bdev_lvol_set_options with zero_on_allocate | P7c | own | opt-in |
| 14 | `21165c361` | bdev/lvol: complete ENOSPC as NVMe Capacity Exceeded | P8 | own | always |
| 15 | `c3d5a9848` | lib/blob: report the real growth limit | P9a | own | always |
| 16 | `7fac6d219` | lib/blob, lib/lvol, bdev/lvol: optional growth reserve at lvstore creation | P9b | own | opt-in |
| 17 | `2c9f38c72` | lib/lvol: compute the md page count in 64 bits | P10a | own | always |
| 18 | `84660d8af` | lib/blob, bdev/lvol: report total and used md pages | P10b | own | always |
| 19 | `fc705bb0c` | lib/blob: add spdk_bs_set_abandoned() | P11a | own | off unless called |
| 20 | `c853f4c94` | lib/lvol: abandon on failed loads, and spdk_lvs_set_abandoned() | P11b | own | always (failed loads) |
| 21 | `f81493ad4` | bdev/lvol: vbdev_lvs_unload_ext() with abandon | P11c | own | opt-in per unload |
| 22 | `ca0e70652` | lib/lvol: a failed blob close still closes the lvol (except on -ENOMEM) | P12a | own | always |
| 23 | `b63f23418` | lib/lvol: spdk_lvs_unload always calls back, and never orphans the blobstore | P12b | own | always |
| 24 | `a77fba51d` | bdev/lvol: tolerate failed lvol closes and refused unloads | P12c | own | always |
| 25 | `f3976ebd8` | blob: validate metadata during dirty recovery | P13 (29523 PS2) | carried (D1 pending) | always |
| 26 | `cb8696ecf` | lib/lvol: add force_recover to spdk_lvs_opts | P14a | own | off |
| 27 | `fc95aaff3` | bdev/lvol: track loads in progress; a base removed during a load is unloaded | P14b | own | always |
| 28 | `676461859` | bdev/lvol: add bdev_lvol_load_lvstore | P14c | own | new RPC |
| 29 | `5ef842fc9` | bdev/lvol: add bdev_lvol_unload_lvstore | P14d | own | new RPC |
| 30 | `6b7449242` | bdev/lvol: track lvol store creates in progress | (P14 review) | **addition** (D3) | always |

### 3.3 Checks on the commits

- **Carried patches are upstream's code.** Each upstream patch file
  (`blobstore/docs/upstream/*.patch`) was applied to the parent of its commit in a
  temporary index. The resulting files are byte-identical to the commit's, for all four.
  - 29523 needed reduced context (`-C1`), because the series' own tests sit around its
    `blob_ut.c` hunks.
  - Its message carries one extra trailing line from that merge: "Conflicts resolved against
    the dnv patch series: test/unit/lib/blob/blob.c/blob_ut.c".
- **Conventions.** All 4 carried commits keep their upstream author, Signed-off-by and
  Change-Id. All 26 own commits (the test commit included) have the trailer
  `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`, and none has a Signed-off-by.
- **Unit tests per commit.** Every commit was built and passed the 4 unit binaries when it was
  made. After each rebase or port, the affected range was run again with `unit_each.sh`; the
  final hashes of patches 5 to 14 and 29523 were all run this way. Patches 1 to 3a were rebased
  only onto the test commit, which adds no unit test, so their content is unchanged.
  `unittest.sh` ran at the top only.
- **Messages.** Each commit message explains the problem, the fix, the tests, and which tests
  were red before the fix. Where an API was new, so that a test could not be red, the red step
  was a mutation run instead.

### 3.4 Other branches (kept for history; safe to delete once you are done)

| Branch | Points at | What it is |
|---|---|---|
| `dnv/rebased` | `6b7449242` | same as `dnv/blobstore-prototype` |
| `dnv/blobstore-prototype-old-4f2834e59` | `4f2834e59` | the branch tip before it was reset to the final series (old patch-4 base, up to patch 6) |
| `dnv/wip` | `783aebfdb` | the old development line (old patch 4, patches 5-14 first versions) |
| `dnv/p4-old` | `f0fa99b57` | patch 4 before its rework |
| `dnv/p4fix`, `dnv/p4fix-pre-uaf`, `dnv/p4fix-pre-review-fix` | | patch-4 rework stages |
| `dnv/rebased-pre14` | `f3976ebd8` | the series before patch 14 was ported |
| `dnv/rebased-pre-p14fix`, `-fix2`, `-fix3` | `4c4775b77`, `707d89abe`, `bed4732ab` | patch 14 before each of its three review fixes |

The worktrees `spdk-dnv-rv` and `spdk-dnv-wt` were removed after the work. Both were clean, and
their branches stay.

---

## 4. What the series changes, by defect

D numbers are the plan's (section 1.2).

### D1. Old bytes in a new thin cluster (patch 7; opt-in)
- `spdk_bs_opts.zero_on_alloc` → `spdk_lvs_opts.zero_on_alloc` → RPC
  `bdev_lvol_set_options {zero_on_allocate}`. The RPC is process-wide, STARTUP|RUNTIME,
  refused with -EBUSY while any store exists or is being created or loaded, and written by
  `save_config`.
- With the switch on, a thin cluster gets one Write Zeroes before its mapping is published:
  zero, then persist the mapping, then the data write. Inflate is covered too.
- With the switch on, a Write Zeroes to never-written thin space completes without allocating,
  unless an allocation is in flight on that channel. A range left unallocated this way shows a
  parent attached later with set_parent; this is documented.
- Thick lvols are never zeroed (documented, Q24.3).
- `save_config` now always writes `bdev_lvol_set_options`, so it was added to
  `test/json_config/config_filter.py` `global_rpcs`, as upstream did for
  `bdev_raid_set_options`.

### D2. A second write acknowledged before the cluster's mapping is on disk (patch 3 = 29556)
- Carried unchanged. With an extent table, a new cluster is mapped only once its extent page
  (and, for a new page, the md pointing at it) is persisted.
- Ops on the allocating channel queue behind the allocation.

### D3. A snapshot racing an allocation writes over md page 0 (patch 2 = 29555; patch 3a)
- 29555: the freeze waits for each channel's cluster allocation of the blob, and md page 0 is
  guarded directly.
- **3a (our commit, broader than the plan):** the freeze also waits for cluster FREES in flight.
  - Each channel now has a `frees_in_flight` list, from submission to completion. A freeze
    waits while the channel has a free of the blob in it.
  - Without this, a snapshot during a whole-cluster unmap free lets the stale free release the
    clone's new cluster. Debug builds assert; release builds lose an acknowledged write. A
    shrink in the same window gives an ASAN heap overflow.
  - The plan's narrow fix (wait while the head of `pending_free_cluster` is the blob's) was
    built and does not fix it. Cost: a freeze waits for the slowest in-flight free, with no
    timeout.

### D4. Metadata persist errors reported as success (patch 4)
- **Every waiter now gets the error.** Before, only the waiter whose own IO failed learned of
  it; errors without IO, such as running out of md pages, reached everybody as success.
- **The next queued persist runs on its own sequence.** It used to run on the finished one's,
  which could misroute an IO completion (a SEGV in the unit test).
- **No free md page is now -ENOSPC.** It was -ENOMEM, which the bdev layer retries forever.
- **A close frees the blob on every error except -ENOMEM.** -ENOMEM keeps the blob open, so the
  close can be retried.
- **A failed persist leaves the blob DIRTY**, so its change is written by the next sync or
  close.
  - Page bookkeeping is now safe for retries: `md_step` and `md_root_may_be_new`.
  - A failed first serialize no longer zeroes `active.num_pages`. That stock bug made the next
    persist delete the blob on disk.
- **Callers audited:**
  - a failed create releases a thick blob's clusters unless its root page may be on disk;
  - a failed unmap free keeps the cluster claimed and the slot unmapped. Plan 6.5 item 6 said
    to map the cluster again, which loses acknowledged writes if the failed write landed.
- **Needed consequences:** the snapshot-family revert commit (D2 above) and the lvol rename
  commit.

### D5. A failed allocation leaks its cluster and md page (patch 5)
- **Every failure exit now releases the claim.** That covers a failed copy-on-write read, a
  failed write or device copy, and no free request set. Before, these leaks were permanent
  across clean restarts.
- **A failed copy clears the cluster with the blob's clear method first**, because it may hold
  part of a parent's data.
- **A double release of a spare extent md page was fixed.** It happened when two threads
  allocated into one new range: debug builds asserted, and release builds could hand two md
  pages the same disk location.
- **Not changed:** the release rule of D4 above (open decision), and "an allocation failure
  aborts every op queued on that channel" (stock, documented).

### D6. A store on a failing base cannot be torn down (patches 11 and 12)
- **11a: `spdk_bs_set_abandoned()`.** It is a one-way switch, and after it nothing is written
  to the device:
  - the 7 device-write helpers complete at once with -EIO;
  - a close skips its persist (unless one is in flight);
  - the unload writes no masks and no clean flag, but still releases the device.
- **11b: failed loads are abandoned.** All 5 lib/lvol load-failure unloads now abandon, so a
  load that fails (for example on a name collision) no longer marks a store it never owned
  clean (F8). New: `spdk_lvs_set_abandoned()`.
- **11c: `vbdev_lvs_unload_ext(lvs, abandon, ...)`.** It abandons before anything can refuse
  the unload. The examine path's claim and calloc failures also abandon.
- **12a: a failed blob close still closes the lvol**, except on -ENOMEM. Before, the lvol kept
  a pointer to the freed blob: `bdev_lvol_get_lvols` crashed (F4 probe), and the store could
  never unload.
- **12b: the `spdk_lvs_unload()` contract.**
  - It always calls back, exactly once.
  - 0 means unloaded and released. -EIO means released, but the clean state was not written.
    -EBUSY and -ENOMEM mean refused before touching the store (still loaded).
  - It never orphans the blobstore. A blobstore -EBUSY is retried every 10 ms; other errors
    abandon and unload again.
  - `spdk_lvs_destroy()` got the same contract (beyond the plan).
  - Super-blob closes retry -ENOMEM every 10 ms.
- **12c: the bdev module copes with all of that.**
  - `lvol->bdev` is cleared, lvols are closed without a bdev, and closes that fail with -ENOMEM
    are retried.
  - A removal looks again every 10 ms until every lvol is closed.
  - Refused unloads keep the store.
  - A hot-remove sets `base_removed` and retries refused unloads until the base is released.
  - Stores being removed are hidden from listings and lookups.
  - Lvols with an operation in progress are not deleted twice, and the unbounded recursion of
    `bdev_lvol_delete_lvstore` is gone.
  - Consequence you did not discuss: `bdev_lvol_delete` on a failing base ends in a forced
    removal of the lvol.

### D7. Growth limited by the used-cluster mask gap; wrong reported limit (patch 9)
- **9a: `spdk_bs_get_max_growable_size()` reports the gap on disk.** Before, it was recomputed
  from md_len and wrong for ratios below 100: a 1 TiB store with 4 MiB clusters at ratio 10
  reported 32,728 clusters, while the grows allow 294,872.
- **9a also fixed, found by its tests:**
  - a version-2 super block wrap that let a live grow write past the mask region;
  - debug mask-length asserts sized for 4 KiB md pages instead of `md_page_size`;
  - a double free in the offline grow;
  - grows beyond UINT32_MAX clusters truncating the bit pool.
- **9b: an opt-in growth reserve.** `bdev_lvol_create_lvstore --max-growable-size <bytes>`
  sets `spdk_lvs_opts.max_growable_size`, which becomes `spdk_bs_opts.max_growable_clusters`.
  md pages keep the stock rule (ratio x clusters at creation).

### D8. A full store answers a generic error (patch 8)
- -ENOSPC on an lvol write or Write Zeroes completes as NVMe Capacity Exceeded (SCT 0,
  SC 0x81).
- A bdev cannot set DNR, so hosts retry: Linux 5 times, then ENOSPC; bdev_nvme 3 times.
- SCSI consumers now see MEDIUM ERROR instead of ABORTED COMMAND.

### D9. Loading is examine-only; failed loads write "clean"; hot-remove during a load is lost (patches 11 and 14)
- **14a:** `spdk_lvs_opts.force_recover`.
- **14b: loads in progress are tracked** (`g_lvs_loads`).
  - A REMOVE during a load sets `remove_pending`. The load then abandons and unloads its store,
    and answers -ENODEV.
  - Unload, destroy and lvol delete during the lvol opens are refused with -EBUSY. Before,
    these were use-after-frees.
  - Module fini waits for loads.
  - A lone -ENOMEM lvol open is retried after 10 ms. Before, examine never ended.
  - A second examine of a bdev being loaded is skipped.
- **14c: RPC `bdev_lvol_load_lvstore {bdev_name, force_recover}`.**
  - It answers `{uuid, name, base_bdev, lvols_found, lvols_opened}` after every lvol open.
  - Its refusals, in order: -EPERM if auto examine is on (with a message), -ENODEV, -EINVAL
    (bdev with md), -EEXIST (a store listed), -EBUSY (a load still reading).
  - A load failure passes through its errno: -EILSEQ, -EEXIST, -EPERM, -ENODEV.
- **14d: RPC `bdev_lvol_unload_lvstore {uuid | lvs_name, abandon}`.**
  - It answers `true` only after the base is released.
  - Errors: -ENODEV (not listed, nothing abandoned), -EBUSY or -ENOMEM (refused, still loaded),
    -EIO (released, clean state not written).
  - -ENODEV does not prove the base free: a removal or load may still be in progress. This is
    documented.

### D10. Smaller items (patches 1, 6, 10, 13)
- **29522:** a batch reports its first error.
- **P6:** lib/lvol reads its validated options copy. Before, a short caller struct gave garbage
  md_page_size and esnap callbacks.
- **P10a:** the md page count is computed in 64 bits, and -EINVAL is returned if it does not
  fit. Before, ratio 800 with 6,000,000 clusters gave 5,050,327 pages instead of 48,000,000.
- **P10b:** `total_md_pages` and `used_md_pages` in `bdev_lvol_get_lvstores`
  (`spdk_bs_total_md_page_count`, `spdk_bs_used_md_page_count`).
- **29523:** strict dirty-recovery checks (D1 above).

---

## 5. Interfaces (actual, compare plan Appendix D)

### 5.1 New or changed

| Interface | Commit | Default |
|---|---|---|
| `spdk_bs_opts.zero_on_alloc`, `spdk_lvs_opts.zero_on_alloc` | P7a/b | off |
| RPC `bdev_lvol_set_options {zero_on_allocate}` (STARTUP\|RUNTIME; -EBUSY with a store or a create/load in flight; in `save_config`); CLI `--zero-on-allocate/--no-zero-on-allocate` | P7c | off |
| Write Zeroes to never-written thin space completes without allocating | P7a | with zero_on_allocate |
| -ENOSPC on lvol write / Write Zeroes → NVMe Capacity Exceeded | P8 | always |
| `max_growable_size` in `bdev_lvol_get_lvstores` is the real limit | P9a | always |
| `spdk_bs_opts.max_growable_clusters`, `spdk_lvs_opts.max_growable_size` (bytes), `bdev_lvol_create_lvstore --max-growable-size` | P9b | 0 (stock) |
| md page count in 64 bits, -EINVAL if it does not fit | P10a | always |
| `spdk_bs_total_md_page_count()`, `spdk_bs_used_md_page_count()`; `total_md_pages`, `used_md_pages` in `bdev_lvol_get_lvstores` | P10b | always |
| `spdk_bs_set_abandoned()`, `spdk_bs_is_abandoned()`, `spdk_lvs_set_abandoned()`, `vbdev_lvs_unload_ext(lvs, abandon, ...)` | P11 | off unless called; automatic for failed loads |
| `spdk_lvs_unload()` and `spdk_lvs_destroy()` contract (always call back; 0 / -EIO final; -EBUSY / -ENOMEM refused) | P12b | always |
| `spdk_lvs_opts.force_recover` | P14a | false |
| `vbdev_lvs_load_bdev()`; RPC `bdev_lvol_load_lvstore {bdev_name, force_recover}` → `{uuid, name, base_bdev, lvols_found, lvols_opened}` | P14c | - |
| RPC `bdev_lvol_unload_lvstore {uuid \| lvs_name, abandon}` → `true` | P14d | - |
| `bdev_lvol_create_lvstore`: waits for a load reading its bdev; -EBUSY on create-on-create; -ENODEV after a hot-remove during the create | creates commit | always |

### 5.2 Struct sizes and ABI
- `spdk_bs_opts`: 88 → 104 bytes. `spdk_lvs_opts`: 92 → 102 bytes. Fields are appended and
  copied within the caller's `opts_size`.
- `spdk_lvs_opts_init()` takes no size and clears `sizeof(*o)`, so callers built against the old
  struct must be rebuilt (as with any new field).
- No SO version bump (static builds; upstream bumps once per release). No on-disk format change
  anywhere.

### 5.3 What a stock user sees (one who uses no new RPC or option)
- **Normal flows:** no change in answers, errnos, timing or log lines.
- **Things that are only added:**
  - three RPC methods (`bdev_lvol_set_options`, `bdev_lvol_load_lvstore`,
    `bdev_lvol_unload_lvstore`) and one optional param (`max_growable_size`);
  - `total_md_pages` and `used_md_pages` in `bdev_lvol_get_lvstores`;
  - `save_config` output now always contains `bdev_lvol_set_options`.
- **Corrected values:** `max_growable_size` in `bdev_lvol_get_lvstores` is right for ratios below
  100. Stores beyond the old 32-bit wrap points get the md pages they ask for.
- **A full store:** writes fail with Capacity Exceeded instead of Internal Device Error. When md
  pages run out, the write fails with ENOSPC instead of being acknowledged and lost.
- **Failure windows:**
  - a teardown on a failing base completes (stock hung);
  - a failed load no longer marks the store clean;
  - a failed persist is written by the blob's next sync or close;
  - damaged metadata fails a dirty load with -EILSEQ (29523) instead of silently dropping a
    blob.
- **Race windows:**
  - a base hot-removed during a load is released (stock held it);
  - delete/unload during the lvol opens gets -EBUSY (stock: use-after-free);
  - shutdown waits for a load in flight;
  - creates behave as in D3 of section 2.
- The inventory for patch 14 and the creates commit is in
  `docs/evidence/blobstore/20261206-0735-p14-review3-fix/notes.md`, "Stock-visible
  behaviour".

### 5.4 Docs
- `doc/lvol.md` gets sections on zero on allocate, a full lvolstore, growing an lvolstore, and
  the load and unload RPCs.
- Updated: `doc/jsonrpc.md.jinja2`, `schema/schema.yaml` (genrpc lint passes), and
  `python/spdk/cli/lvol.py`.
- 21 changelog fragments under `changelog.d/`. They had to be added with `git add -f`, because
  v26.09's `.gitignore` pattern `*.d` matches them.

---

## 6. Tests

### 6.1 Unit tests (desktop, ASAN+UBSAN)

| Binary | Stock | Final |
|---|---|---|
| blob_ut | 500 | 805 |
| lvol_ut | 37 | 55 |
| vbdev_lvol_ut | 23 | 58 |
| blob_bdev_ut | 8 | 8 |
| `./test/unit/unittest.sh` | (not run at phase 0) | 97 binaries, 2036/2036, "All unit tests passed" |

Result folders: `results/20261205-phase0-unit-baseline/` (local only, not in the repo) (stock) and
`results/20261206-0737-p16-desktop/` (local only, not in the repo) (final).

### 6.2 VM functional tests (`blobstore/spdk/test/lvol/dnv/`, committed in `fb2ae0a83` and the patch commits)

**Topology.**
- One CN `spdk_tgt` (cores 0xF, `/var/tmp/cn.sock`, NVMe/TCP port 4420) holds the store.
- Up to three DN `spdk_tgt` (0x10/0x20/0x40, ports 4421-4423) export aio or malloc bases over
  NVMe/TCP loopback.
- The VM's kernel NVMe/TCP host does the IO.
- Error and delay bdevs inject faults.
- Every process runs with `--wait-for-rpc` and auto examine off (except the cases that test it).

**Output.** Each script prints `DNV-RESULT <test>.<case> PASS|FAIL <detail>`. PASS means the
fixed behaviour.

**Helpers:** `common.sh` (topology, RPC wrappers, host IO, results), `bsinspect.py` (read-only
on-disk inspector with a guarded byte flip for F13), and `bsinspect_selftest.sh`.

| Test | Script | Cases | Defect, patch | Stock (2026-12-05) | Final debug | Final release |
|---|---|---|---|---|---|---|
| F0 | `smoke.sh` | 1 | harness | PASS | PASS | PASS |
| - | `bsinspect_selftest.sh` | 4 | tool check | PASS | PASS | PASS |
| F1 | `zero_on_alloc.sh` | old_bytes, wz_noop, wz_allocated | D1, P7 | FAIL, FAIL, PASS | PASS | PASS |
| F2 | `alloc_window.sh` | 1 | D2, P3 | FAIL in every run | PASS | PASS |
| F3 | `snapshot_md0_race.sh` (+ `issue3113_md0_race.sh`) | 1 | D3, P2 | FAIL in round 1 (debug: assert; release: md page 0 overwritten, store does not load) | PASS, 5 and 10 rounds | PASS, 30 rounds |
| F4 | `failing_base_teardown.sh` | resize_dirty, takeover_dirty | D6, P11/12 | FAIL both: delete never answers; probe segfaults the CN | PASS (delete answers within 1 s) | PASS |
| F5 | `growth_reserve.sh` | grow_past_one_page, reported_max | D7, P9 | FAIL both | PASS | PASS |
| F6 | `no_space_status.sh` | dd_errno, nvme_status, readback | D8, P8 | FAIL, FAIL, PASS | PASS | PASS |
| F7 + F12 | `md_exhaustion.sh` | acked_writes_durable, md_counters | D4 P4; P10 | FAIL (md_counters not on stock) | PASS | PASS |
| F8 | `failed_load_clean_flag.sh` | clean_flag, sanity_reload | D9, P11 | FAIL, PASS | PASS | PASS |
| F9 | `hotremove_during_load.sh` | 1 | D9, P14b | FAIL: delete never answers, store stays | PASS: delete answers in 3.3 s, load RPC -19 | PASS |
| F10 | `load_unload_rpc.sh` | unload, load, refusals, abandon, abandon_quiesced, force_recover, failing_base, auto_examine | P11, P14c/d | n/a (new RPCs) | PASS (8) | PASS (8) |
| F11 | `options_config.sh` | saved, replayed, old_bytes, examine_load, refused_with_store | P7c | n/a | PASS (5) | PASS (5) |
| F13 | `recovery_validation.sh` | sanity, bad_chain_page | D10, P13 | PASS, FAIL | PASS | PASS |

**Totals:** stock 23 cases (14 FAIL, 9 PASS); final 37 of 37 PASS on both builds.

**Red check of the new case:** with `F10_QUIESCED_ABANDON=0`, `abandon_quiesced` sends
`--no-abandon` and must FAIL. It does: 4 writes, and clean 0 → 1.

**Key numbers from these runs:**
- F1: 1,044,480 of 1,044,480 old bytes visible on stock.
- F5: a 64 GiB store at ratio 10 has a 3-page gap, N_max 98,264 clusters; stock reported
  32,728 MiB.
- F7: E = 485 ranges, exactly as computed.
- F6 on stock: "Input/output error" within 0.01 s (48 failed attempts = 8 commands x 6).
  nvme-cli 2.16 spells "Internal Error (0x6)" and "Capacity Exceeded (0x81)".

### 6.3 SPDK's own regression tests (VM)

| Test | Stock (phase 0) | Final debug | Final release |
|---|---|---|---|
| `test/lvol/lvol.sh` (10 sub-suites incl. esnap; 70 END TEST lines) | pass | pass, 70 | pass, 70 |
| `test/blobstore/blobstore_grow/blobstore_grow.sh` | pass | pass | pass |
| `test/blobstore/blobstore_grow/max_growable.sh` | pass | pass | pass |
| `NET_TYPE=virt test/nvmf/target/nvmf_lvs_grow.sh --transport=tcp` | pass | pass | pass |

### 6.4 Ad hoc checks of the create tracking (`blobstore/docs/adhoc/adhoc_create_wait.sh`, not committed)

All run with auto examine on, at `6b7449242`, debug build. All PASS:
- (a) `bdev_malloc_create` and `bdev_lvol_create_lvstore` in one `rpc.py --batch-mode` batch:
  the create waits for examine's load and succeeds. `707d89abe` had answered -16.
- (b) The same over a delay bdev on a base that holds a store: "Operation not permitted", and
  the loaded store and its lvol stay intact.
- (c) A create sent during the lvol opens fails at once with code -1 (0.1 s), as on stock.

### 6.5 Result summaries (in `docs/evidence/blobstore/`)

| What | File or folder |
|---|---|
| Stock suite | `20261205-203434-B-suite-stock-final.txt` |
| Final debug suite | `20261206-073639-B-suite-r3fix.txt` |
| F3 10 rounds | `20261206-081325-B-suite-p16-f3x10.txt` |
| Red check | `20261206-080659-B-suite-r3fix-red-f10q.txt` |
| Ad hoc | `20261206-080732-B-suite-r3fix-adhoc.txt` |
| SPDK suites, debug | `20261206-080823-B-stock-regress-r3fix.txt` |
| Final release suite | `20261206-074120-C-suite-p16rel.txt` |
| SPDK suites, release | `20261206-081229-C-stock-regress-p16rel.txt` |
| Per-run logs | `<date>-<B\|C>-<tag>-<test>/` (`out.log`, `results.txt`, CN/DN logs) |
| Phase-1 reports | `20261205-phase1-agent-reports.md` (writer and reviewer report per test) |

---

## 7. Measurements M2 and M3 (VM-only, emulated devices, prototype)

**Setup.**
- One QEMU VM with a PIIX3 IDE disk (queue depth 1) on qcow2; no NVMe.
- aio bases on ext4 files; release build at `6b7449242`.
- Folder: `docs/evidence/blobstore/20261206-0752-m2m3/` (`summary.md`, `tables.md`,
  `compact.md`, `runs/` (local only, not in the repo), `scripts/` (local only, not in the repo)).
- Version v2 after a methodology review: 3 runs per cell, exact percentiles from per-IO logs.
- **These numbers say nothing about real drives.**

### 7.1 M3: Write Zeroes cost (bdevperf, QD1, 15 s per cell, median of 3)

| Base | 1 MiB p50 | 4 MiB p50 | 16 MiB p50 | Zeroed |
|---|---|---|---|---|
| local aio `--fallocate` (native: ext4 `fallocate(ZERO_RANGE)`) | 0.6 µs | 0.6 µs | 0.6 µs | ~1.5 M Write Zeroes per s at every size |
| NVMe/TCP loopback to a DN, aio `--fallocate` | 4.3 µs | 4.3 µs | 4.3 µs | ~212 k per s at every size |
| local aio without fallocate (bdev layer writes zeros) | 1,543 µs | 5,690 µs | 22,149 µs | 397-514 MiB/s |
| NVMe/TCP to a DN, aio without fallocate | 1,215 µs | 4,268 µs | 16,721 µs | 500-548 MiB/s |

- **Native Write Zeroes costs the same at every size.** Emulated Write Zeroes is a full write of
  zeros: 1.0 to 1.6 ms per MiB on this disk, with multi-second stalls.
- **An NVMe-oF target advertises Write Zeroes even when its bdev only emulates it.** ONCS has
  bit 3 set in both cases (0x12D vs 0x129; they differ only in the Dataset Management bit), so
  neither ONCS nor `supported_io_types` tells native from emulated. Only byte counters on the
  base show it.

### 7.2 M2: first writes with zero-on-allocate (kernel host → CN thin lvol → DN aio over NVMe/TCP)

| | 1 MiB clusters | 4 MiB clusters |
|---|---|---|
| First write p50, QD1, zeroing off (all base kinds) | 538-544 µs | 538-546 µs |
| Overwrite p50, QD1 | 273-282 µs | 277-291 µs |
| Cost of zero-on-allocate, native Write Zeroes | +10.8 µs median (-14 to +27 over 12 pairs; within noise) | (same) |
| Cost of zero-on-allocate, emulated on the DN | +1,309 µs (1,862 µs per first write; 528/s) | +4,648 µs (5,189 µs; 191/s) |
| QD32 first writes per s, off or native | 2,000-2,160 (1.1-1.2 x QD1) | (same) |
| Time until a fresh 2 GiB lvol is fully allocated, 4 KiB randwrite QD1, off or native | 5.4-5.5 s | 0.95-0.96 s |
| The same, emulated zeroing | 10.0 s | 3.42 s |

- **First write vs overwrite.** The gap of 242-274 µs fits the one extra 4 KiB md write that an
  allocation makes (counted on the CN). The attribution is inferred, not traced.
- **QD32 barely scales.** Allocation is one at a time per channel (stock), and the IDE disk has
  queue depth 1. The two limits were not separated.
- **Not measured:**
  - the write rate right after a snapshot (`TO_MEASURE` item 17's second part);
  - M1 (item 3);
  - anything on NVMe.

---

## 8. The investigation record (`docs/investigation/`)

**Additions only (plan 7.2).** Verified after both passes:
- the live files differ from the originals only by inserted lines (difflib: insert operations
  only);
- no other record file changed.

Originals, diffs, the builder script, the checker and notes are in
`docs/evidence/blobstore/20261206-inv-record/`.

**`TO_MEASURE.md`** (262 lines inserted):
- A status line under "Status of every item on 2026-12-04".
- Result blocks under the tables of their sections, for items 2, 4, 5, 14, 16 and 19 (VM tests;
  labelled "VM-only, prototype") and 6 and 17 (M3/M2; labelled "VM-only, emulated devices,
  prototype").
- Each gives date, setup, stock vs patched outcome, result folders, and what the item still
  lacks.
- Item 3 got nothing (M1 not run).

**`CORRECTIONS.md`** (28 lines inserted): an intro paragraph and a new part
"I. Statements changed by the blobstore prototype's tests". These rows rest on unit tests, unlike
parts A to H:
- **I1:** the 29555 freeze missing unmap frees in flight, called narrow and inferred, is
  reproduced.
- **I2:** R2 3.8's head-of-queue fix is not enough.
- **I3:** 29523 also fails loads where stock loses no data (interrupted multi-page delete).
- **I4:** a crash in the middle of a snapshot of an lvol that already has a snapshot is NOT
  repaired at load: recovery asserts in a debug build, a NULL dereference in release by reading.

**Not done** (needs you, D6): fixing the estimates in the `docs/investigation/topics/` briefs.

**No matching item.** Results without a matching TO_MEASURE item (F7 with F12, F8, F9, F10, F11,
F13) stay in `PROGRESS.md` and this file.

---

## 9. Findings

### 9.1 What reproduced on stock (phase 1)
All predictions held; details in `PROGRESS.md`, "Phase 1 results".
- **F2:** A's held extent-page write; B acknowledged with status 0, then zeros after `kill -9`
  and reload.
- **F3:** assert in debug (round 1, 9 s); md page 0 overwritten in release, so the store does not
  load (round 1, 35-37 s).
- **F4:** `bdev_error_delete` never answers. An opt-in probe confirmed the inferred
  use-after-free (`bdev_lvol_get_lvols` segfaults the CN, 2 of 2).
- **F9:** the delete never answers.
- **F13:** the store loads without the damaged lvol, logging only a CRC mismatch.

### 9.2 Bugs found beyond the plan

**Fixed in the series:**
- 3a: the freeze missed unmap frees in flight (above).
- Patch 4 rework: the snapshot-create and delete-snapshot error paths, the clone left frozen
  after a failed delete, recovery of an unfinished snapshot with a parent, and the `:6848` and
  `:8293` steps.
- Patch 4 also fixed two bugs in its own first version: an unmap-free error branch that restored
  the mapping, and a serialize into `&active.num_pages` that deleted blobs on retry.
- A failed persist's next queued persist ran on the wrong sequence (misrouted completion).
- Patch 5: the spare extent md page released twice.
- Patch 9a: a version-2 super block mask-region wrap; debug asserts sized for 4 KiB md pages; a
  double free in the offline grow; grows past UINT32_MAX clusters truncating the bit pool.
- Patch 12: `spdk_lvs_destroy` freed the store and kept an orphan blobstore; the super-blob
  close kept a blob open on -ENOMEM; the module never cleared `lvol->bdev`; an unload or
  hot-remove hung with an lvol delete in flight; `bdev_lvol_delete_lvstore` recursed without
  bound; rename crashed on lvols without a bdev; a create's claim failure destroyed bs_dev under
  a live blobstore.
- Patch 14: use-after-frees when unload, destroy or lvol delete ran during the lvol opens; a
  lone -ENOMEM open hung examine; the create races (D3).

**Not fixed** (stock, recorded):
- the snapshot/clone family (D2, items 1-7);
- the lib/lvol create-failure descriptor leak (D5);
- the release rule (D4);
- **a thick blob resized up while its persist is in flight.** If that persist succeeds,
  `blob_mark_clean()` copies the resized state into `clean`. The queued persist then skips the
  extent-page phase, and the new clusters' mapping never reaches disk. Thin lvols don't resize
  this way; a thick lvol resize could. Candidate upstream report;
- the `spdk_lvol_open()` request calloc failure (a NULL dereference in
  `_vbdev_lvs_examine_finish`);
- `lvs_load()`'s early -ENOMEM failures leak bs_dev;
- a rename in flight when a removal starts.

### 9.3 Known gaps after the series (proposed additions to plan Appendix C)

The plan's own Appendix C rows still hold. New:

| Gap | Note |
|---|---|
| 29523 + interrupted multi-page delete fails whole-store loads | D1; fixed by 13a if you choose A |
| Remaining snapshot/clone failure-path bugs | D2 |
| Failed insert releases a claim the disk may map (crash window) | D4 |
| A failed unmap free keeps its cluster claimed until a dirty load | deliberate: a leak, not a double use |
| lib/lvol create failure after `spdk_bs_init()` leaks the base descriptor | D5 |
| Create-path races, if the creates commit is dropped | D3 |
| Unbounded waits | `spdk_lvs_unload()` retries a blobstore -EBUSY every 10 ms for as long as a blob stays open (a hanging base); a freeze waits for the slowest in-flight free; neither has a timeout (by design: the mirror and gate own timeouts) |
| A refused unload whose retry context and poller both cannot be allocated | logged; the store stays loaded |
| Module fini waits for loads | a load whose unload retry cannot be allocated holds shutdown; fini does not wait for creates that have started (stock) |
| `bdev_lvol_unload_lvstore` -ENODEV | cannot tell "no store" from "a removal or load still in progress"; an unload cannot fence a store whose load is still in its lib/lvol phase (documented: wait for the load's answer) |
| Abandon is not instant across threads | a write already submitted, or submitted on another thread at the moment the flag is set, may still reach the device (documented in blob.h) |
| Load failure answered before the base is released | a retry right after a failure may get -EPERM for a moment (documented in 14c) |
| Thick-resize-during-persist, `spdk_lvol_open` calloc, `lvs_load` -ENOMEM leak, rename during removal | stock, section 9.2 |

### 9.4 Where the plan was wrong or incomplete
- **6.4:** the narrow 3a fix (head of `pending_free_cluster`) does not fix the race.
- **6.5:** expected the snapshot and delete-snapshot callers to need no change; they needed the
  revert commit.
- **6.5 item 6:** "map the old cluster again" after a failed unmap free loses acknowledged
  writes if the failed write landed. Implemented instead: keep the cluster claimed, with the
  slot unmapped.
- **6.9:** "SPDK's initiator does not retry Capacity Exceeded" holds only for the raw NVMe
  driver. bdev_nvme retries it `bdev_retry_count` times.
- **Q26:** "a failed unload is retried in abandon mode". An abandoned unload still answers
  -EBUSY while a blob is open, so a wait-and-retry was added.
- **F6:** nvme-cli 2.16 prints "Capacity Exceeded" and "Internal Error", not
  CAPACITY_EXCEEDED/INTERNAL.
- **14b item 2** ("only set remove_pending and return") is right as written. A first port
  changed it on a false premise, and review reverted it: RWO claims make another store on the
  same bdev unreachable during a load.
- **14c sketch:** no new fields in `struct spdk_lvs_req` were needed; the load reports to its
  own completion.
- **14d:** -EIO is reported as an error, not `true`, so the agent knows the store was not marked
  clean. The plan named only the refusals and -ENODEV.
- **VM:** plan 3.3 expected 16 GiB and NVMe disks. The VM has 30 GiB and no NVMe.

---

## 10. Deviations from the plan

1. **Phase order.** Patches were developed in a worktree while phase 1 used the VM. The branch
   was later rebased so that each commit has its VM run in order.
2. **3a** is broader than plan 6.4 (frees_in_flight list).
3. **Three commits are not in the plan:** `750ae8e42` (D2), `65c71f28f` (needed by patch 4
   item 5), `6b7449242` (D3).
4. **Patch 4** keeps a failed unmap free's cluster claimed (see 9.4).
5. **Patch 5:** a failed copy clears the cluster before release. A failed zero-on-allocate write
   (P7a) reverts without a clear.
6. **Patch 7c:** `test/json_config/config_filter.py` changed (`bdev_lvol_set_options` in
   `global_rpcs`).
7. **Patch 9a:** extra fixes in the same grow and load paths (9.2).
8. **Patch 12:** `spdk_lvs_destroy` got the unload contract. The -EBUSY wait was added. Super-blob
   close retries. `bdev_lvol_delete` on a failing base ends in a forced removal. Destroy refuses
   while an lvol delete is in flight.
9. **Patch 13 (29523):** its blob_ut.c context was merged by hand against the series' tests (one
   trailing message line says so); its code is upstream's.
10. **Patch 14:**
    - 14b also refuses unload, destroy and lvol delete during the opens, makes fini wait for
      loads, and retries a lone -ENOMEM open;
    - 14c reports to its own completion;
    - 14d answers -EIO as an error;
    - F10 has an extra case (`abandon_quiesced`) and stricter verdicts (failing_base must get
      -5; F9 must see the load RPC answer -19).
11. **Changelog fragments** were added with `git add -f`.
12. **Harness:**
    - F6 split into three cases;
    - the F3 wrapper adds a hang timeout and a minimum-snapshots guard;
    - F13 reuses the sanity image before corrupting;
    - bsinspect has extra subcommands (`page`, `selftest`) and flags (`--blobid`, `--no-crc`,
      `--force`);
    - `find` uses SPDK's root-page test.
13. **VM:** GNU coreutils installed (section 11.5).
14. **Phase 16:** the crash model and M1 were skipped; M2 and M3 were partial (aio only).
15. **Each patch went through independent review, then a fixer:** reviewers with correctness,
    tests and plan-compliance lenses (P4 three rounds; P12 two; P14 four: the old base, the
    port, and two more). That is more process than the plan asked for, not less.

---

## 11. How to pick the work up again

### 11.1 Paths

Superseded by README.md (this section describes the layout before the repackaging).

| Name | Path |
|---|---|
| REPO | `<project-root>` |
| PROTO | `$REPO/blobstore-prototype` (blobstore/docs/PROGRESS.md, results/ (local only, not in the repo), vm/ (old scripts, local only, not in the repo), docs/investigation/evidence/round5_blobstore_prototype/, workflows/ (local only, not in the repo), blobstore/docs/STATUS.md and docs/investigation/evidence/round5_blobstore_prototype/grilling_rounds.md with the Q1-Q35 decisions) |
| SPDK_A | `$REPO/spdk-dnv`: the clone; branch `dnv/blobstore-prototype`; desktop ASAN build; unit tests only |
| SPDK_B | `$REPO/spdk-dnv-vm`: VM debug tree, same path in the VM |
| SPDK_C | `$REPO/spdk-dnv-rel`: VM release tree, same path in the VM |
| Reference | `$REPO/spdk-26.09`: untouched v26.09 |
| INV | `docs/investigation` |

### 11.2 Scripts in `$PROTO/vm/`

Superseded by README.md (this section describes the layout before the repackaging).

| Script | Use |
|---|---|
| `env.sh` | paths, `VM`, `SSH`, `COMMON_CFG` (configure flags) |
| `run.sh B\|C <name> <cmd...>` | run one command as root in the VM tree. It holds a flock on `.vm.lock` (exit 75 if busy; `DNV_LOCK_WAIT` seconds), runs `vm_clean.sh` first, and collects logs into `results/<date>-<T>-<name>/` (local only, not in the repo) |
| `run_all.sh B\|C <tag> [tests...]` | run dnv tests one by one (default: all); environment via `DNV_ENV="ROUNDS=10 ..."`; summary in `results/<date>-<T>-suite-<tag>.txt` (local only, not in the repo) |
| `export_commit.sh <commit> <dest> [tests-from]` | `git archive` a commit into a build tree (rsync by checksum, so make stays incremental) |
| `verify_commit.sh <commit> B\|C <tag> [tests...]` | export, `make -j28`, deploy, run_all. Set `TESTS_FROM=<commit>` to take that commit's tests |
| `deploy.sh B\|C` | rsync a built tree to the VM |
| `sync_tests.sh [B\|C]` | copy test scripts only |
| `stock_regress.sh B\|C <tag>` | SPDK's lvol.sh, blobstore_grow.sh, max_growable.sh, nvmf_lvs_grow.sh |
| `p16_release.sh <commit> <tag>` | the release pass: verify_commit on C with F3 30 rounds, then stock_regress C |
| `unit4.sh <tree> <dir>` | the 4 unit binaries (desktop) |
| `unit_each.sh <tree> <range> <dir>` | for each commit: checkout, make, unit4; restores the branch (desktop) |
| `vm_clean.sh` | in the VM before each test: kills SPDK apps by path, keeps 4096 hugepages, loads nvme-tcp |
| `vm_prepare.sh` | one-time VM setup (done) |
| `blobstore/docs/adhoc/adhoc_create_wait.sh`, `blobstore/docs/adhoc/run_r2fix.sh` | the create-tracking checks of 6.4 |
| `blobstore/docs/measure/*` | M2/M3 scripts (`sync_measure.sh` copies them into SPDK_C) |

### 11.3 Typical commands

Superseded by README.md (this section describes the layout before the repackaging).

```bash
cd vm
# desktop: unit tests of every commit in a range (checks out each commit in spdk-dnv)
./unit_each.sh spdk-dnv 0bbb7fe4dccf..dnv/blobstore-prototype results/<date>-unit
# VM debug: build a commit and run every dnv test
TESTS_FROM=<commit> DNV_ENV="ROUNDS=10" ./verify_commit.sh <commit> B <tag>
./stock_regress.sh B <tag>
# VM release pass
./p16_release.sh <commit> <tag>
# one test with a knob (the F10 red check)
DNV_ENV="F10_QUIESCED_ABANDON=0" ./run_all.sh B <tag> load_unload_rpc
```

### 11.4 Acting on the decisions

- **D1 = A (add 13a before 29523):**
  ```bash
  cd spdk-dnv
  git branch dnv/before-13a dnv/blobstore-prototype          # backup
  git checkout -b dnv/with-13a a77fba51d
  git apply --index docs/evidence/blobstore/20261206-0234-p13-29523/fixer/draft_13a.diff
  git commit -F docs/evidence/blobstore/20261206-0234-p13-29523/fixer/draft_13a_msg.txt
  git cherry-pick f3976ebd8^..6b7449242                      # 29523, patch 14, creates
  ```
  Then run `unit_each.sh` over `a77fba51d..HEAD`, and `verify_commit.sh` and `p16_release.sh` on
  the new top. Point `dnv/blobstore-prototype` at it once green. The draft was tested on the old
  base only.
- **D3 = drop:** `git branch dnv/with-creates 6b7449242`, then
  `git reset --hard 5ef842fc9` on `dnv/blobstore-prototype`. Rerun the VM suite: `5ef842fc9`
  alone was never run in the VM.
- **D2 = add a snapshot-failure patch, D4 = B, D5 = fix:** a new commit each. Write a red unit
  test first. The reproducers and designs are in the folders named in section 2.

### 11.5 VM facts and gotchas

- **The VM:** Ubuntu 26.04.1, kernel 7.0.0-44-generic, 8 vCPU, 30 GiB, 80 GB disk (65 GB
  free), 4096 x 2 MiB hugepages, `/var/lib/dnvtest` for images and logs. It was left clean: no
  SPDK process running, all hugepages free.
- **Ubuntu 26.04's Rust coreutils** (`uutils`) `dd` fails every O_DIRECT IO ("dd: IO error:
  Invalid input"). That breaks SPDK's lvol.sh and every dnv test. Fixed in the VM with
  `apt-get install coreutils-from-gnu coreutils-from-uutils-`.
- **The desktop build runs in the VM** (`ldd` clean; desktop glibc 2.39 < VM glibc 2.43), so
  no container build is needed.
- **Never run SPDK on the desktop.** Only the `test/unit` CUnit binaries run there.
- **Do not edit a shell script while it is running** (bash reads it as it goes). Write a new file
  and `mv` it into place.
- **`git worktree remove` refuses worktrees with initialized submodules.** Use `-f -f` only after
  checking them clean.
- **`.gitignore`'s `*.d` matches `changelog.d/`.** New fragments need `git add -f`.
- **`rpc.py --batch-mode`** prints a warning line, and exits non-zero if any command fails.
- **bdevperf's latency histogram counts the children of an emulated Write Zeroes.** Measure
  through a passthru bdev.
- **The VM disk is IDE with queue depth 1.** Throughput and QD scaling there are not
  representative.
- **`pgrep -f` over ssh matches its own command line.** Look for SPDK processes by executable
  path.

### 11.6 Where to find details

| Topic | Folder or file (under `spdk_prototype/`) |
|---|---|
| Status, all commit ids, every run | `blobstore/docs/PROGRESS.md` |
| Phase 0 / phase 1 | `results/20261205-phase0-unit-baseline/` (local only, not in the repo), `docs/evidence/blobstore/20261205-phase1-agent-reports.md` |
| Patch 3a | `docs/evidence/blobstore/20261205-2007-p3a-freeze-unmap-free/` |
| Patch 4 | `docs/evidence/blobstore/20261205-2039-p4-persist-errors/`, `-2232-p4-rework/`, `-2348-p4-uaf-fix/`, `docs/evidence/blobstore/20261205-p4-second-review.md`, `-2200-p4-revert-review/`, `-p4rv-scope-alt/` (local only, not in the repo) |
| Patch 5 | `docs/evidence/blobstore/20261205-2153-p5-alloc-release/` |
| Patch 6 | `docs/evidence/blobstore/20261205-2218-p6-lvs-opts-copy/` |
| Patch 7 | `docs/evidence/blobstore/20261205-2230-p7-zero-on-alloc/`, `-2330-p7-fix-review/` |
| Patch 8 | `docs/evidence/blobstore/20261205-2315-p8-enospc-status/` |
| Patch 9 | `docs/evidence/blobstore/20261205-2333-p9-growth-reserve/` |
| Patch 10 | `docs/evidence/blobstore/20261206-0034-p10-md-pages/` |
| Patch 11 | `docs/evidence/blobstore/20261206-0058-p11-abandon/` |
| Patch 12 | `docs/evidence/blobstore/20261206-0147-p12-tolerant-close/`, `-0405-p12-second-fix/` (local only, not in the repo) |
| Patch 13 and the 13a draft | `docs/evidence/blobstore/20261206-0234-p13-29523/` |
| Patch 14 | `docs/evidence/blobstore/20261206-0314-p14-load-unload/`, `-0422-p14-port/`, `-0514-p14-port-fix/`, `-0617-p14-review2-fix/`, `-0735-p14-review3-fix/` |
| Rebased unit runs | `results/20261206-rebased-5-10-unit/` (local only, not in the repo), `results/20261206-rebased-11-13-unit/` (local only, not in the repo) |
| Final desktop run | `results/20261206-0737-p16-desktop/` (local only, not in the repo) |
| M2/M3 | `docs/evidence/blobstore/20261206-0752-m2m3/` |
| Record additions | `docs/evidence/blobstore/20261206-inv-record/` |
| Upstream patch files, issue 3113 reproducer | `blobstore/docs/upstream/` |
| Research reports R1-R4 | `docs/investigation/evidence/round5_blobstore_prototype/` |
| Agent orchestration scripts | `workflows/` (local only, not in the repo) |
