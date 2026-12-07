# Blobstore prototype plan: patching SPDK 26.09's blobstore and lvol code for dnv

> Carried 2026-12-06 from the original desktop; only paths were rewritten (mechanically), nothing
> else changed. `spdk-dnv`, `spdk-dnv-vm`, `spdk-dnv-rel` (and `$REPO`, `$PROTO`, `SPDK_A`-`SPDK_C`)
> name retired local trees and folders; SPDK paths without a prefix mean SPDK's own tree; labels:
> the note atop [blobstore_prototype_result.md](blobstore_prototype_result.md). Superseded by
> README.md: the sections on paths, environment, phases and the VM appendix (each marked below).

| | |
|---|---|
| Written | 2026-12-05, for an LLM (or a person) who implements it in later sessions |
| Based on | the investigation in `docs/investigation/`; SPDK v26.09 source in `spdk-26.09/`; four research reports and saved upstream patches in `docs/investigation/evidence/round5_blobstore_prototype/` (reports), `blobstore/docs/upstream/` (patches) |
| Decisions | Made by the user on 2026-12-05, in 35 questions. Every question and answer is in `docs/investigation/evidence/round5_blobstore_prototype/grilling_rounds.md`, and `blobstore/docs/STATUS.md` summarizes them. This plan follows them; where it adds a detail they did not cover, it says so |
| Status of facts | Nothing in this plan was built or run. File and line references were read in the v26.09 tree. Statements marked **[inferred]** are reasoning from code; expected test outcomes are predictions to confirm |

---

## 0. Read this first

### 0.1 What you are building

A branch of SPDK v26.09 with 14 patches (one conditional extra) to the blobstore (`lib/blob`), the lvol library (`lib/lvol`) and the lvol bdev module (`module/bdev/lvol`). The patches make an lvol store safe to use the way dnv plans to use it:
- thin provisioning on the controller node above a custom mirror, or on disk nodes under it;
- one active controller per pool;
- takeover after a crash;
- teardown of one store without restarting the SPDK process.

You also build the tests that prove each patch, and run them:
- unit tests on the desktop;
- everything else inside a local VM.

### 0.2 Hard rules (from the user)

1. **Never run SPDK on the desktop**, with one exception: the CUnit unit-test binaries under `test/unit/` run on the desktop. Everything else that starts SPDK code runs only inside the VM. That includes `spdk_tgt`, `bdevperf`, `scripts/setup.sh`, any `test/lvol/...` or `test/blobstore/...` script, and the CUnit-based `test/lvol/esnap/esnap` (it opens real files).
2. You may install SPDK's **build dependencies** on the desktop (section 3.1). Anything else to install on the desktop needs the user's go-ahead.
3. You may install anything you need **inside the VM**. The user gives you the VM's address when implementation starts; ask for it if you don't have it.
4. **Never create, delete or reconfigure a VM** unless the user asks. Appendix A has a recipe, used only on request.
5. **Never push or post** anything: no GitHub, no Gerrit, no mailing list. Commits stay local.
6. Commits happen only in the SPDK clone `spdk-dnv/`. Nothing is committed in the `distributed-nvme` repository that holds this plan.
7. Do not change the investigation record (`docs/investigation/`) beyond adding results (section 7). Ask the user first for anything more.
8. If `sudo` on the desktop asks for a password, ask the user to run the one `apt install` command from section 3.1 (they can type `! <command>` in the prompt).

### 0.3 When to stop and ask the user

- before any action listed as forbidden in 0.2;
- when a test contradicts the investigation in a way that **changes the patch list** (add, drop or reshape a patch). Smaller contradictions are recorded without asking (section 7);
- when a carried upstream patch does not apply or its own unit tests fail on the branch, and fixing it needs more than mechanical conflict resolution;
- when a design step in this plan turns out to be wrong in the code (a function does not behave as described) and the fix is not obvious;
- after 3 failed attempts at the same problem.

### 0.4 Paths

Superseded by README.md (this section describes the layout before the repackaging).

| Name used here | Path | What |
|---|---|---|
| `REPO` | `<project-root>` | the repository holding this plan (git, branch `dev`; no commits from you) |
| `PROTO` | `$REPO/blobstore-prototype` | working folder: research, status, runner scripts, results |
| `REF` | `$REPO/spdk-26.09` | untouched v26.09 tarball tree, the reference for line numbers. **Do not modify it.** It cannot be built (empty submodules) |
| `SPDK_A` | `$REPO/spdk-dnv` | **the** git clone (upstream tag `v26.09`, branch `dnv/blobstore-prototype`). All edits and commits happen here. It holds the desktop unit-test build (debug, ASAN, UBSAN) |
| `SPDK_B` | `$REPO/spdk-dnv-vm` | build tree for the VM, debug. An export of `SPDK_A`'s files, not a git repo (section 3.2) |
| `SPDK_C` | `$REPO/spdk-dnv-rel` | build tree for the VM, release (for the final pass and the measurements) |
| `INV` | `docs/investigation` | the investigation record (note: a different parent folder) |
| upstream patches | `$PROTO/research/upstream/` | `29522-ps1.patch`, `29523-ps2.patch`, `29555-ps3.patch`, `29556-ps3.patch` (carried), `29524-ps2.patch`, `29525-ps2.patch` (not carried), `issue-3113-repro-md0.sh` |

`SPDK_B` and `SPDK_C` are copied into the VM at **the same absolute paths** (the user's decision Q31).

### 0.5 How to work

- Work phase by phase in the order of section 4. Each phase ends with a "done when" list. Do not start a phase before the previous one is done, except where a phase says it can run in parallel.
- Keep `$PROTO/PROGRESS.md` current (format in section 7.1): after every phase, every commit, and every test run that matters. A new session must be able to resume from it alone. `/tmp` and the scratchpad are wiped on reboot, so keep anything durable in `$PROTO`.
- Re-read the code before you change it. Line numbers in this plan are **v26.09** (`$REF`). Once earlier patches are applied they shift, so find code by function name.
- One commit per patch, with its unit tests (Q5). A patch that spans layers may be a short series of commits, one per layer, each building and passing tests. The functional (VM) tests are one test-only commit made in phase 1, so that they can run on stock code first (section 4.2).
- Commit messages:
  - **Carried upstream patches** are applied with `git am` from the saved files. They keep their author, message, `Signed-off-by` and `Change-Id`.
  - **Your own commits** use SPDK's subject style (`lib/blob: ...`, `lib/lvol: ...`, `bdev/lvol: ...`, `test/lvol: ...`). The body explains the bug, the fix and the test. There is **no** `Signed-off-by` line: that line is the user's Developer Certificate of Origin statement, and they add it themselves if they ever offer the patches upstream (Q35). Add whatever attribution trailer your own tooling requires.
- New behaviors are **opt-in and off by default**. Bug fixes are **always on**. There is **no on-disk format change** anywhere (Q5).
- When this plan and the code disagree, the code wins: record the disagreement (section 7) and adapt. Stop and ask only under 0.3.

### 0.6 Words

| Word | Meaning |
|---|---|
| dnv | the distributed NVMe system this is for |
| CN | controller node: runs the SPDK process that serves a volume to hosts |
| DN | disk node: holds the drives; exports pieces of them ("legs") |
| cntlr, primary | the CN that currently serves a pool; one active cntlr per pool |
| pool, slice | dnv's units of capacity. In layout A, each slice has its own lvol store on the CN |
| mirror | the custom out-of-tree SPDK bdev that will mirror a slice over legs on several DNs (not part of this plan) |
| gate | the custom suspend/resume pass-through module (not part of this plan) |
| agent | dnv's Go control-plane process that drives SPDK over JSON-RPC (not part of this plan) |
| layout A / B | investigation decision O1: A = lvol store per slice on the CN above the mirror; B = thin lvols on each DN, the mirror above them on the CN. **Still open**; this prototype serves both |
| blob, blobstore, bs | SPDK's object store under lvols (`lib/blob`) |
| lvs, lvol store, lvstore | an lvol store: a blobstore plus the lvol library's super blob |
| md page | a 4 KiB metadata page in the blobstore's metadata region |
| extent page | an md page holding the cluster map of one 512-cluster range of a blob |
| md thread | the thread that loaded or created the blobstore. For lvol stores it is the app thread |
| ack | the completion of a write to the host |
| stock | unmodified SPDK v26.09 |

---

## 1. Goal and context

### 1.1 dnv's plan in brief

Everything here is from the investigation (`$INV/README.md`, `SUMMARY.md`, `DECISIONS.md`).

dnv is moving its data path onto SPDK. The author decided:
- one active cntlr per pool;
- DN drives have no volatile write cache, so a completed write is durable;
- a custom out-of-tree mirror bdev instead of SPDK's raid1;
- a custom gate module for suspend and resume;
- a custom SPDK branch is acceptable where core code must change.

Where thin provisioning lives is open (O1). In both layouts an SPDK lvol store provides thin provisioning, snapshots and growth; the layouts differ in whether it sits on the CN or on the DNs. Hosts see a namespace with **no volatile write cache**, so they never send flush. Every acknowledged write must therefore already be durable, metadata included.

Several things in stock v26.09 break that promise, or make a store impossible to drop or recover cleanly. The investigation listed patches; this prototype implements them, plus what the research for this plan found.

### 1.2 The defects this plan fixes

"Q" numbers are the user's decisions in `$PROTO/grilling_rounds.md`.

| # | Defect in stock v26.09 | Consequence for dnv | Fixed by |
|---|---|---|---|
| D1 | A thin cluster is handed out without being cleared | A new volume can read another volume's old bytes | patch 7 (zero-on-allocate, opt-in) |
| D2 | A second write into a cluster whose allocation is in flight goes to disk and is acknowledged before the cluster's mapping is on disk (upstream issue #2144) | A crash in that window loses an acknowledged write | patch 3 (Gerrit 29556) |
| D3 | A snapshot racing a cluster allocation can write an extent page over md page 0, which holds the lvol store's own super blob (#3113) | After a restart the whole store fails to load | patch 2 (Gerrit 29555) |
| D4 | When a blob's metadata save fails without a disk error, the failure is reported as success. One such failure is running out of md pages | A write is acknowledged, then lost at the next restart | patch 4 (new) |
| D5 | A failed allocation leaks its cluster and md page | Space disappears, and clean restarts don't recover it | patch 5 (new) |
| D6 | A store on a failing base cannot be torn down: the close fails, lib/lvol keeps a dangling pointer, and the unload never happens or orphans the blobstore | A process restart is needed, and that fails over every pool on the node | patches 11 and 12 (new) |
| D7 | The store can grow only as far as its first bitmap page allows (32,728 clusters per page) unless the md ratio is raised. The reported limit is also wrong for ratios below 100 | Slices that start small cannot grow, or growth fails unexpectedly | patch 9 (new) |
| D8 | A full store fails writes with a generic error | Hosts can't tell "full" from "broken" | patch 8 (new) |
| D9 | A store can be loaded only by examine, once per registration of its base, with no result reported. A load that fails on a name collision or a claim failure writes "clean" to a store this process never owned. A hot-remove of the base during a load is lost, and the removal then hangs | The agent can't load, retry or unload a store explicitly, and a failed takeover can mark a dirty store clean | patches 11 and 14 (new) |
| D10 | Smaller items: a batch reports the last IO's status instead of the first error (29522); unclean recovery trusts bad metadata (29523); md page usage is invisible; the md page count can wrap at 32 bits; lib/lvol reads the caller's raw options | Silent corruption or silent misconfiguration | patches 1, 13, 10, 6 |

### 1.3 Out of scope

- The mirror, the gate, the agent, dnv's control plane.
- Stock raid1 (not used: known hangs under lvol stores).
- Batched unclean recovery (Gerrit 29524/29525): not carried; the scan time is measured instead (Q4).
- A request-slot option, a fail-stop flag in the blobstore, and skipping the zeroing for whole-cluster writes: excluded (Q4).
- Any on-disk format change, including a per-store flag in the lvs super blob (Q23 chose a process-wide switch).
- A hold on writes when the store is full: no hold in the blobstore. A full store fails the write with Capacity Exceeded, and the agent grows the store early. A hold, if ever wanted, belongs in the gate (Q34).
- Timeouts for a base that **hangs** instead of failing: nothing in the blobstore has a timer, and nothing here adds one. The mirror and gate must turn a hang into a failure.

### 1.4 The decisions that shape the work

| Topic | Decision (question) |
|---|---|
| Layout | Build layout-neutral: every patch layout A needs, each new behavior opt-in; O1 stays open, and the results feed it (Q1) |
| Durability | "Acknowledged" means durable: carry 29556 (Q2) and fix the persist errors (Q22) |
| Teardown | A process restart is not an acceptable way to drop one store: tolerant close plus abandon unload (Q3, Q26, Q27) |
| Scope | Growth reserve, load and unload RPCs, md page counter and 32-bit fix are in (Q4). 29555 is kept (Q13), 29522 carried (Q14), 29523 carried as its own phase (Q15) |
| Style | Bug fixes always on, new behaviors opt-in and off by default, no format change, one commit per patch with tests (Q5) |
| Base | Clone upstream tag v26.09 with submodules to `spdk-dnv`, branch `dnv/blobstore-prototype`; never push (Q6) |
| VM | Ubuntu 26.04, 8 vCPUs, 16 GiB RAM (8 GiB hugepages), SSH key login, passwordless sudo, internet; two emulated NVMe disks recommended; never create or change VMs unless asked (Q7) |
| Where tests run | `test/unit` CUnit binaries on the desktop; all other SPDK execution in the VM (Q8) |
| VM topology | One VM: a CN SPDK process, up to three DN SPDK processes exporting over NVMe/TCP loopback, the kernel NVMe/TCP initiator, and stock error and delay bdevs as fault injectors (Q9) |
| Method | Reproduce each defect on stock first (red), then patch (green); SPDK's own blob and lvol tests are the regression suite (Q10) |
| Measurements | Optional final phase, VM-only, labelled as such (Q11, Q19) |
| Record | Results to `TO_MEASURE.md`; contradictions to `CORRECTIONS.md`; ask only if the patch list changes (Q12, Q21) |
| Build | Desktop native build from an explicit apt list; reuse the build in the VM if `ldd` is clean, else rebuild in an `ubuntu:26.04` container (Q16, Q31). Flavors: desktop debug+ASAN+UBSAN for unit tests; VM debug for development; VM release for the final pass (Q17) |
| Crash model | `kill -9` of the CN process is the main crash; a hard reset of the guest is optional (Q18) |
| Sizes | Functional tests use 1-16 GiB stores, 1 and 4 MiB clusters, ratios 100 and 10, except where a test needs other values to reach its corner case (Q19) |
| Test location | New functional tests in the SPDK branch under `test/lvol/`; `$PROTO` holds only the runner and environment scripts (Q20) |
| Zero-on-allocate | Process-wide switch via a new RPC `bdev_lvol_set_options`; Write Zeroes to never-written space completes without allocating (same switch); thick lvols are not zeroed, only documented (Q23, Q24) |
| Growth reserve | New `max_growable_size` (bytes) on `bdev_lvol_create_lvstore`; md pages keep the stock rule; the reported `max_growable_size` is fixed, always on (Q25) |
| Load/unload | `bdev_lvol_load_lvstore {bdev_name, force_recover}` and `bdev_lvol_unload_lvstore {uuid or lvs_name, abandon}`; the hot-remove-during-load fix is always on (Q28, Q29) |
| Snapshot gap | Test whether 29555's freeze misses unmap frees in flight; extend it only if the test fails (Q30) |
| Commits | `git am` for carried reviews; SPDK subject style; no `Signed-off-by` on your own commits (Q35) |


---

## 2. What you need to know about SPDK 26.09 first

Read this section before touching code. Line numbers are v26.09 (`$REF`). The four research reports in `$PROTO/research/` hold more detail and are cited as R1-R4:
- R1: allocation path, options, growth;
- R2: teardown, snapshot race, load and unload;
- R3: upstream patches;
- R4: build and test infrastructure.

### 2.1 On-disk layout

- **The blobstore splits the base bdev into clusters** (the lvol store's cluster size, default 4 MiB). Cluster 0 onward first hold the metadata region, then data.
- **The super block** sits at page 0. It is `struct spdk_bs_super_block` in `lib/blob/blobstore.h:411-441`, packed, 4096 bytes, with a CRC over bytes 0-4091. Byte offsets:

  | Field | Offset | Field | Offset |
  |---|---|---|---|
  | signature "SPDKBLOB" (8 bytes) | 0 | md_start (u32, in md pages) | 48 |
  | version (u32, =3) | 8 | md_len (u32) | 52 |
  | length | 12 | bstype (16 bytes) | 56 |
  | clean (u32) | 16 | used_blobid_mask_start / len | 72 / 76 |
  | super_blob (u64, blob id) | 20 | size (u64, bytes) | 80 |
  | cluster_size (u32) | 28 | io_unit_size | 88 |
  | used_page_mask_start / len | 32 / 36 | md_page_size (u32; 0 means 4096) | 92 |
  | used_cluster_mask_start / len | 40 / 44 | reserved[3996], crc at 4092 | 96 |

  There is no flags field, and none is added (no format change).
- **Masks.** Three bit masks sit after the super block: used md pages, used clusters and used blob ids. Each is a `struct spdk_bs_md_mask {u8 type; u32 length_in_bits; u8 mask[]}`, packed, so the header is 5 bytes (`blobstore.h:268-272`). The masks are written by a clean unload, and also by a recovery that rebuilt them. A load of a dirty store ignores them and rebuilds them by scanning.
- **The gap.** The region reserved for the used-cluster mask ("the gap") is fixed at creation. It limits growth: a gap of G pages covers N_max(G) = 8 × (G × 4096 − 5) clusters, so one page covers 32,728 (R1 P4.4).
- **Md pages** (`struct spdk_blob_md_page`, `blobstore.h:388-399`): `u64 id; u32 sequence_num; u32 reserved0; u8 descriptors[4072]; u32 next; u32 crc;`. A blob's id is `0x1_0000_0000 | root_page_index` (`bs_page_to_blobid`, `blobstore.h:576-582`).
- **Descriptors** in a blob's chain (`blob_serialize`, `blobstore.c:1369`), in this order:
  - flags (type 3, 29 bytes);
  - xattrs (type 2: `u8 type; u32 length; u16 name_len; u16 value_len; name; value`);
  - internal xattrs (type 4);
  - the **extent table** (type 5: `u8 type; u32 length; u64 num_clusters; {u32 page_idx; u32 num_pages}[]`).

  Each entry of the extent table is one allocated extent page, or one run of unallocated extent pages (`blob_serialize_extent_table_entry`, `blobstore.c:1087-1136`). lvol blobs always use the extent table (`use_extent_table` defaults to true).
- **Extent pages** (type 6) hold the cluster numbers (`cluster_idx[]`) of the 512 clusters of one range. They are separate md pages, not part of the chain.
- **Md page 0** is the first blob ever created. In an lvol store that is the lvs super blob (`lvol.c:592-613`; `bs_create_blob` takes the first free page from 0, `blobstore.c:6399`). Overwriting it makes the store unloadable (D3).
- **The clean flag.** Every load sets `bs->clean = 1` in memory (`bs_parse_super`, `blobstore.c:5026`). The first metadata write after a load first rewrites the super block with clean=0 (`bs_mark_dirty`, `:2592-2624`). A clean unload writes the masks and then clean=1 (`:5924-5992`). A load of a dirty store scans every md page ("recovery", log line "Performing recovery on blobstore", `:4986`).
- **The md ratio.** lib/lvol sizes the metadata region as `num_md_pages = ratio × total_clusters / 100` (`setup_lvs_opts`, `lvol.c:670`; default ratio 100).

### 2.2 Threads

- The **md thread** is whichever thread loaded or created the blobstore (`bs_alloc`, `blobstore.c:4040`). Examine and lvol RPCs run on the app thread, so for every lvol store the md thread is the **app thread** (R2 1.1). Metadata ops assert it (`blob_verify_md_op`, `:86-91`).
- **IO** runs on any thread through a per-thread `struct spdk_bs_channel` (`blobstore.h:210-231`). All lvols of one store share their thread's channel (`spdk_lvol_get_io_channel`, `lvol.c:1639-1643`).
- **One allocation per channel.** Each channel has **at most one cluster allocation in flight**. Ops that need another allocation queue on `ch->need_cluster_alloc` (`bs_allocate_and_copy_cluster`, `blobstore.c:2896-2902`). Patches 2 and 3 rely on this. Do not change it.
- Base IO completes on the submitting thread. Failed IO becomes `-EIO` (`module/blob/bdev/blob_bdev.c:54-65`), but a synchronous submit error other than -ENOMEM is passed through as is (`:119-121`).

### 2.3 The first write to a thin cluster (stock)

| Step | Thread | Code |
|---|---|---|
| 1. Write or Write Zeroes arrives; is the cluster allocated? | IO thread T | `blob_request_submit_op_single` (`blobstore.c:3182-3359`); writev `blob_request_submit_rw_iov` (`:3483-3620`) |
| 2. Unallocated: create a user_op, call `bs_allocate_and_copy_cluster` | T | `:3261-3271`, `:3581-3595` |
| 3. If this channel already allocates: queue, return | T | `:2896-2902` |
| 4. Claim a cluster bit, and an md page bit if the range has no extent page yet, under `bs->used_lock`, without mapping | T | `bs_allocate_cluster(..., update_map=false)` (`:176-220`, called at `:2948-2951`) |
| 5. Start a sequence; queue the op on `need_cluster_alloc` | T | `:2963-2975` |
| 6a. Parent has data: copy the whole cluster, continue in `blob_write_copy_cpl` | T | `:2977-2987`, `:2820-2876` |
| 6b. **No parent, or parent reads zeros: go straight to the insert. Nothing clears the cluster** (D1) | T | `:2988-2991` |
| 7. Message to the md thread; ops on one extent page are serialized | md | `blob_insert_cluster_on_md_thread` → `_blob_cluster_op` (`:8901-8938`, `:9148-9172`), queue `blob->cluster_op_queue` |
| 8. **Publish the mapping in memory** (`active.clusters[n] = lba`), then write the extent page (new page: write it, publish its index, sync the blob md) | md | `blob_insert_cluster_msg` (`:9102-9146`), `blob_insert_new_ep_cb` (`:8986-8996`) |
| 9. Reply to T; T re-executes or aborts **every** op queued on the channel | T | `blob_insert_cluster_cpl` (`:2800-2818`), `blob_allocate_and_copy_cluster_cpl` (`:2682-2705`) |

D2 is the gap between step 8's publish and the end of its md writes: a second write to cluster n from any thread sees "allocated" and goes straight to disk. Patch 3 (29556) moves the publish after the md writes and queues those ops (R1 P3).

### 2.4 Metadata persist

- `blob_persist(seq, blob, cb_fn, cb_arg)` (`blobstore.c:2626-2659`) writes a dirty blob's metadata. Callers:
  - `spdk_blob_sync_md` / `blob_sync_md` (`:8840-8871`);
  - `spdk_blob_close` (`:9283-9315`);
  - blob creation (`:6482`);
  - blob deletion (`:8530`).
- Concurrent persists of one blob queue up:
  - the persist in flight and the callers it will complete are in `blob->persists_to_complete`;
  - callers that arrived while it ran are in `blob->pending_persists`;
  - when the persist ends, `blob_persist_complete` (`:1897-1926`) completes every ctx in `persists_to_complete`, one message each to `blob_persist_complete_cb` (`:1883-1894`), then starts the next persist for all pending ones.
- **Bug (D4).** `blob_persist_complete_cb` always calls `ctx->cb_fn(ctx->seq, ctx->cb_arg, 0)`:
  - an IO error reaches only the caller whose own sequence carried the failed IO, through `seq->bserrno` (`request.c:72-78`, `297-304`);
  - an error with no IO behind it is lost. One example is "no free md page" while the chain grows: `blob_persist_generate_new_md` returns -ENOMEM at `:2425-2429`.
- `blob_persist_generate_new_md` sets the blob CLEAN **before** writing the page chain (`:2448-2450`). A chain write that fails therefore leaves the blob CLEAN.
- Persist steps:
  1. `bs_mark_dirty` writes the super block once per load, only while `bs->clean == 1`;
  2. extent pages are written only after a resize (`blob_persist_write_extent_pages`, `:2453-2501`);
  3. new md is generated (`:2391-2450`);
  4. the chain's other pages are written as one batch, then the root page (`:2229-2260`). Patch 1 (29522) makes a failure in that batch stop the root write;
  5. old pages are zeroed and released.
- **A failed persist can leave the blob CLEAN.** `blob_persist_generate_new_md` sets CLEAN before the chain write. Stock sets the blob DIRTY again only when more persists are queued (`:1924`). So after a failed chain write, a later sync or close returns 0 without writing anything (`:2634-2637`). Patch 4 fixes this.
- **Close.** `blob_close_cpl` (`:9239-9262`) frees the blob only if it sees `bserrno == 0`. Because of D4 it sees 0 even after an IO error, so today the blob **is** freed on IO errors, and the caller still gets -EIO from `seq->bserrno` (R2 2.2).

### 2.5 Freeze and snapshot

- `blob_freeze_io` (`blobstore.c:526-548`) increments `frozen_refcnt` and runs one `spdk_for_each_channel` barrier. New IO is parked in `ch->queued_io`; IO already in flight is **not** waited for.
- Snapshot creation (`spdk_bs_create_snapshot`, `:6957`) freezes the origin, then swaps the cluster maps between the origin and the new snapshot blob (`bs_snapshot_swap_cluster_maps`, `:6641-6659`), then syncs both.
- An insert already in flight then finds the swapped (empty) extent table, and can write an extent page to md page 0 (D3, R2 3.5). 29555 makes the freeze wait for the channel's allocation in flight, and also guards md page 0.
- Other freeze users: snapshot delete (freezes the clone), `spdk_blob_resize`, `blob_set_back_bs_dev`.

### 2.6 lib/lvol and the lvol bdev module

- **Create.** `bdev_lvol_create_lvstore` (`vbdev_lvol_rpc.c:84-115`) → `vbdev_lvs_create_ext` (`vbdev_lvol.c:212-298`) → `spdk_lvs_init` (`lvol.c:677-753`) → `setup_lvs_opts` (`lvol.c:662-675`) → `spdk_bs_init`. Then `_vbdev_lvs_create_cb` (`vbdev_lvol.c:170-210`) claims the base and inserts the store into `g_spdk_lvol_pairs`.
- **Load by examine.** `vbdev_lvs_examine_disk` (`vbdev_lvol.c:1777-1800`) → `_vbdev_lvs_examine` (`:1728-1756`) → `vbdev_lvs_load` (`:1767-1775`) → `spdk_lvs_load_ext` → `lvs_load` (`lvol.c:420-473`) → `spdk_bs_load`. Then:
  - `_vbdev_lvs_examine_cb` (`vbdev_lvol.c:1664-1726`) claims the base **after** loading, inserts the store, and opens every lvol;
  - `_vbdev_lvs_examine_finish` (`:1577-1616`) registers one bdev per lvol, and always reports 0.
- **Examine limits.** Examine runs once per registration of the base. With auto-examine off, `bdev_examine -b NAME` adds the bdev to an allowlist and examines it once (`lib/bdev/bdev.c:837-871`).
- **Close.** `spdk_lvol_close` (`lvol.c:1601-1637`) → `spdk_blob_close` → `lvol_close_blob_cb` (`lvol.c:983-1002`). On any error that callback keeps `ref_count` and `lvol->blob`. Since the blobstore already freed the blob (2.4), lib/lvol now holds a dangling pointer (D6, R2 2.1-2.4).
- **Unload.** `vbdev_lvs_unload` → `_vbdev_lvs_remove(destroy=false)` (`vbdev_lvol.c:436-493`):
  1. it unregisters each lvol bdev;
  2. each bdev's destruct closes its lvol (`vbdev_lvol_unregister`, `:614-629`, → `_vbdev_lvol_unregister_cb`, `:599-612`);
  3. once all lvols are closed, it calls `spdk_lvs_unload` (`lvol.c:869-913`). That frees the lvol structs and the lvs **before** calling `spdk_bs_unload`, so an unload failure orphans the blobstore (R2 2.5).
- **Releasing the base.** `spdk_bs_unload` releases the base's descriptor and claim only through `bs_free` → `bs_dev_destroy` → `spdk_bdev_close`. The unload callback runs after that (R2 1.3), so an unload that ends with 0 or -EIO means "base released". Any other result leaves the blobstore allocated and the base claimed; patch 12 fixes that orphan.
- **Hot-remove.** When the base is removed, `vbdev_lvs_hotremove_cb` (`vbdev_lvol.c:143-154`) runs a normal unload. A store that is still loading has no `lvs_bdev` yet, so the event is dropped (D9, R2 4.5).

### 2.7 Adding an RPC in 26.09

RPC decoders (`include/spdk_internal/rpc_autogen.h`) are generated from `schema/schema.yaml` by `scripts/genrpc.py` during `make` (`include/Makefile:28-33`). The Python CLI (`python/spdk/cli/*.py`) is hand-written, but linted against the schema. The lints fail unless, for every non-private method:
- the schema has the method (params with types and descriptions; an object result needs `class: <name>_result` under **`return_objects:`** (`schema.yaml:466`), as `framework_get_scheduler_result` does (`:482-498`). Entries under `objects:` generate parameter decoders);
- the C handler is named `rpc_<method>` and registered with `SPDK_RPC_REGISTER("<method>", rpc_<method>, <states>)`. It uses the generated `struct rpc_<method>_ctx`, `rpc_<method>_decoders` and `free_rpc_<method>` from `spdk_internal/rpc_autogen.h`, as `rpc_bdev_lvol_create_lvstore` does (`vbdev_lvol_rpc.c:84-115`);
- `python/spdk/cli/lvol.py` has a subparser whose argument `dest` names and types match the schema params (pattern at `lvol.py:13-36`; boolean flags use `argparse.BooleanOptionalAction`, as in `python/spdk/cli/bdev.py:24-30`);
- `doc/jsonrpc.md.jinja2` has a section with `example_request("<method>", ...)` (no hand-written JSON request);
- the CLI never prints an RPC result with a bare `print(args.client.<method>(...))`; it uses `print_json`, `print_dict` or `print_array` from `spdk.rpc.cmd_parser` (`genrpc.py:38-58`).

The build re-runs `genrpc.py` only when `schema.yaml`, `genrpc.py` or its template change. After editing only the CLI or the docs, run the lints by hand, as `scripts/check_format.sh:814` does: `python3 scripts/genrpc.py --schema schema/schema.yaml > /dev/null`. For "this one or that one" parameters, use two optional flags, as `bdev_lvol_delete_lvstore` does with `-u`/`-l`; do not use a required mutually exclusive group (`genrpc.py:244-248`).

**Errors.** Stock lvol RPCs answer callback errors with code -32602 (invalid params) and the errno only as text (`vbdev_lvol_rpc.c:80`). The **new** RPCs in this plan answer with the negative errno as the code and `spdk_strerror(-rc)` as the message. Tests that check a stock RPC's failure match its message text.

The Python client dispatches methods dynamically (`python/spdk/rpc/client.py:224-232`); nothing else is needed. Copy the shape of an existing lvol RPC exactly. The template for an options RPC is `bdev_raid_set_options` (`module/bdev/raid/bdev_raid.c:91-112`, `bdev_raid_rpc.c:348-378`, its `config_json` at `bdev_raid.c:1450-1495`).

JSON config replay runs every method registered `SPDK_RPC_STARTUP | SPDK_RPC_RUNTIME` in the startup pass, before any bdev exists, and skips it in the runtime pass (`lib/init/json_config.c:555-570`). That is why `bdev_lvol_set_options` uses both states.

### 2.8 Options structs and ABI

`struct spdk_bs_opts` (`include/spdk/blob.h:270-319`, packed, `== 88` asserted at `blob.h:319` **and** `blobstore.c:5118`) and `struct spdk_lvs_opts` (`include/spdk/lvol.h:46-76`, packed, `== 92` asserted at `lvol.h:76` **and** `lvol.c:654`) use the `opts_size` pattern. To add a field:
1. append it at the end of the struct;
2. update **both** size asserts;
3. set its default in `spdk_bs_opts_init` (`blobstore.c:3876-3919`) or `spdk_lvs_opts_init` (`lvol.c:615-623`);
4. copy it with `SET_FIELD` in `bs_opts_copy` (`blobstore.c:5081-5124`) or `lvs_opts_copy` (`lvol.c:625-660`).

`spdk_bs_opts` stores booleans as `uint64_t` "for padding reasons" (`force_recover`, `blob.h:306-307`); follow that precedent there. In `spdk_lvs_opts`, use `bool` for flags and `uint64_t` for sizes.

`spdk_lvs_opts_init` takes no size and memsets `sizeof(*o)` (`lvol.c:618`), so growing `spdk_lvs_opts` is an ABI change for old callers. Note it in the commit message. New public functions go into `lib/blob/spdk_blob.map` or `lib/lvol/spdk_lvol.map`; follow `doc/libraries.md` (around lines 116-124) for SO version bumps. The builds here are static, so maps matter only for upstream.

### 2.9 Unit-test harnesses

- **The tests include the code under test.** Each unit test is one `.c` file that `#include`s it, so static functions are callable:
  - `test/unit/lib/blob/blob.c/blob_ut.c` includes `blob/blobstore.c`, `request.c`, `zeroes.c`, `blob_bs_dev.c` and the fake device `test/unit/lib/blob/bs_dev_common.c`;
  - `test/unit/lib/lvol/lvol.c/lvol_ut.c` includes `lvol/lvol.c` with a **fake blobstore**;
  - `test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c` includes `bdev/lvol/vbdev_lvol.c` with **fake lvol and bdev layers**.

  Any new external function called from `lvol.c` or `vbdev_lvol.c` needs a stub or fake in the matching test, or the test fails to link.
- **Suites.** blob_ut registers every test under 4 suite kinds × 5 device configurations: `nocopy_noextent`, `nocopy_extent`, `nocopy_extent_16k_phys`, `copy_noextent` and `copy_extent` (`blob_ut.c:10474-10543`). Extent-page tests must check `blob->use_extent_table`. lvol_ut and vbdev_lvol_ut have one suite, `lvol`, on one thread.
- **The fake device** (`bs_dev_common.c`) has a 64 MiB `g_dev_buffer`:
  - IO beyond it asserts;
  - data is copied at submission, and the completion is a message on the submitting thread;
  - unmap and write_zeroes zero the range;
  - flush has no effect;
  - counters `g_dev_write_bytes`, `g_dev_read_bytes` and `g_dev_copy_bytes`;
  - power-failure thresholds via `dev_set_power_failure_thresholds()` / `dev_reset_power_failure_event()`. The Nth IO of a kind, and every later IO of that kind, is not applied. The first such IO sets a global error, and from then on **every** completion of **every** kind returns -EIO, until `dev_reset_power_failure_event()` (`bs_dev_common.c:56-69, 106-112, 161-181`). Tests must reset before they unload or reload.
- **Threads.** `allocate_threads(2)` / `set_thread(i)`; `poll_threads()`; `poll_thread(i)`; `poll_thread_times(i, n)`, which runs at most n messages, one per poll, and is the stepping primitive.
- **Helpers:** `ut_bs_reload`, `ut_bs_dirty_load` (a crash: free without unload, then reload from the buffer), `ut_blob_create_and_open`, `ut_blob_close_and_delete`, `ut_spdk_blob_opts_init`, and `MOCK_SET`/`MOCK_CLEAR` (e.g. `MOCK_SET(calloc, NULL)`).
- **29555 adds** `ut_hold_io(bs, is_read, lba)` / `ut_release_held_io(bs, fail)`, which hold one write/read/copy at an LBA while others proceed. It does not hold write_zeroes. Extend it if a test needs that (patch 7).
- Run a single test: `test/unit/lib/blob/blob.c/blob_ut -s blob_bs_nocopy_extent -t blob_thin_prov_rw`. `-l` lists suites and tests. The exit code is the number of failures.
- blob_ut is built only if CUnit reports exactly `2.1-3` (`test/unit/lib/blob/Makefile:17-23`); otherwise it is silently skipped. Check that the binary exists.

### 2.10 Fault-injection and base bdevs (R4 section E)

- **Error bdev:**
  - `bdev_error_create BASE` creates `EE_BASE`;
  - `bdev_error_inject_error EE_BASE <clear|read|write|unmap|flush|all> <failure|nvme_failure|nomem|pending|corrupt_data> [-n N] [-q QD]`;
  - `bdev_error_resume_pending EE_BASE` re-submits every held IO.

  Limits:
  - it matches "the next N IOs of that type" (`-n` defaults to 1; `all` means read, write, unmap and flush), with **no LBA filter**;
  - it **never matches Write Zeroes**;
  - **held IOs must be resumed (or the bdev reset) before deleting anything**: delete does not release them, and debug builds assert;
  - **never use `corrupt_data` with writes**: it writes at byte offset 0, which is the super block.

  With auto-examine on, create the error bdev **before** its base exists, or turn auto-examine off and use `bdev_examine -b EE_BASE`.

  If a VM test cannot be made reliable within these limits, the user agreed (Q32) to add an LBA filter to the error bdev, as a separate test-only commit.
- **Delay bdev:** `bdev_delay_create -b BASE -d NAME -r avg_read_us -t p99_read_us -w avg_write_us -n p99_write_us`. Only read, write and zcopy are delayed, and only their completions: data reaches the base at once. `bdev_delay_update_latency NAME <avg_read|...> US`.
- **Malloc:** in-memory, from hugepages; unmap and write_zeroes zero the range; nothing survives the process.
- **AIO:**
  - `bdev_aio_create FILE NAME 4096 --fallocate` opens with O_DIRECT;
  - without `--fallocate` it supports **neither unmap nor write_zeroes**, and the bdev layer then emulates write_zeroes with zero buffers;
  - `bdev_aio_rescan NAME` after `truncate` grows the bdev.
- **Null bdev:** not usable as a blobstore base.
- `bdev_get_iostat --names NAME` gives `num_write_ops`, `num_unmap_ops` and `num_copy_ops` (`python/spdk/cli/bdev.py:625-631`). Write Zeroes is not counted at all (`lib/bdev/bdev.c:7886-7965`). To check that nothing was written, compare all three, and remember that a Write Zeroes would not show.
- `bdev_set_options --no-auto-examine` works only before `framework_start_init`, so start the app with `--wait-for-rpc`.

---

## 3. Environment

### 3.1 Desktop: dependencies and the clone

Superseded by README.md (this section describes the layout before the repackaging).

**The desktop.** R4 checked it:
- AMD Zen 5 with AVX-512, 32 threads, 62 GiB RAM;
- an Ubuntu 24.04-based distribution with gcc 13.3, Python 3.12;
- Docker 29 (image `ubuntu:26.04` already pulled), libvirt 10.0, QEMU 8.2.2.

None of SPDK's build dependencies were installed.

1. **Install the build dependencies** (Q31: an explicit apt list, not `scripts/pkgdep.sh`, which also creates a pip venv and writes into the tree):
   ```bash
   sudo apt-get update
   sudo apt-get install -y gcc g++ make pkg-config git ca-certificates file rsync \
       python3 python3-yaml python3-jinja2 python3-tabulate python3-pyelftools meson ninja-build \
       nasm autoconf automake libtool help2man \
       libaio-dev libssl-dev uuid-dev libnuma-dev libcunit1-dev libncurses-dev libkeyutils-dev
   ```
   If sudo asks for a password, give the user this command to run (0.2 rule 8).
2. **Clone** (Q6):
   ```bash
   cd <project-root>
   git clone --branch v26.09 https://github.com/spdk/spdk.git spdk-dnv
   cd spdk-dnv
   git submodule update --init --recursive
   git switch -c dnv/blobstore-prototype
   git log -1 --format='%H %s'      # expect 0bbb7fe4dccf... "version: v26.09"
   ```
   Check that the clone matches the reference for the files the patches touch (R3 verified the reference equals the tag):
   ```bash
   for f in lib/blob/blobstore.c lib/blob/blobstore.h lib/blob/request.c lib/lvol/lvol.c \
            include/spdk/blob.h include/spdk/lvol.h module/bdev/lvol/vbdev_lvol.c \
            module/bdev/lvol/vbdev_lvol_rpc.c test/unit/lib/blob/blob.c/blob_ut.c; do
     cmp -s "$f" "../spdk-26.09/$f" || echo "DIFFERS: $f"
   done
   ```
3. Do **not** add the clone to the `distributed-nvme` repository. It stays untracked there.

### 3.2 The three build trees

Superseded by README.md (this section describes the layout before the repackaging).

SPDK builds in place, so each build flavor needs its own tree (Q17):

| Tree | Configure | Runs where | Purpose |
|---|---|---|---|
| `SPDK_A` (`spdk-dnv`, the git clone) | `--enable-debug --enable-asan --enable-ubsan` + common flags | desktop | unit tests |
| `SPDK_B` (`spdk-dnv-vm`) | `--enable-debug` + common flags | VM | development, functional tests, phase 1 |
| `SPDK_C` (`spdk-dnv-rel`) | common flags only (release) | VM | final pass, F3 in release, measurements |

Common flags (Q31): `--without-nvme-cuse --without-fsdev --without-isal-crypto --without-vhost --without-virtio --without-vmd --target-arch=x86-64-v3`.

Notes on the flags:
- `--target-arch=x86-64-v3` keeps DPDK from using the desktop's AVX-512, which can crash in a VM whose CPU model hides it. After the first DPDK build, check that DPDK accepted the value: `grep -o 'march=[^ ]*' dpdk/build-tmp/build.ninja | sort -u` should show `x86-64-v3`.
- If DPDK rejects it, use `--target-arch=native` instead. That is safe only while the VM keeps `<cpu mode='host-passthrough'/>`, which the user's `<test-vm>` base VM has.
- Never add `--enable-werror`.
- Do not use `--without-isal` or `--without-fuse`; they do not exist.

`SPDK_B` and `SPDK_C` are **exports** of `SPDK_A`'s files. You edit only in `SPDK_A`. Write `$PROTO/vm/export_tree.sh`:
```bash
#!/usr/bin/env bash
# Usage: export_tree.sh <dest-dir>. Copies SPDK_A's source files (tracked and untracked-not-ignored
# files of the superproject, tracked files of the submodules) into <dest-dir>, leaving <dest-dir>'s
# build outputs alone so the next make is incremental.
set -euo pipefail
SRC=spdk-dnv
DST=${1:?dest}
mkdir -p "$DST"
git -C "$SRC" ls-files -z --cached --others --exclude-standard |
    rsync -a --from0 --files-from=- "$SRC/" "$DST/"
git -C "$SRC" ls-files -z --recurse-submodules |
    rsync -a --from0 --files-from=- "$SRC/" "$DST/"
git -C "$SRC" describe --always --dirty --abbrev=12 > "$DST/DNV_SOURCE"
```
The export never deletes, so a file deleted in `SPDK_A` stays in the export. If you ever delete a tracked file, remove the export and export again (that costs a full rebuild). Build outputs are git-ignored in SPDK (`.gitignore`), so `SPDK_A`'s ASAN objects never reach `SPDK_B`.

Building:
```bash
COMMON="--without-nvme-cuse --without-fsdev --without-isal-crypto --without-vhost --without-virtio --without-vmd --target-arch=x86-64-v3"
# desktop unit-test tree
cd $SPDK_A && ./configure --enable-debug --enable-asan --enable-ubsan $COMMON && make -j"$(nproc)"
# VM debug tree
$PROTO/vm/export_tree.sh $SPDK_B && cd $SPDK_B && ./configure --enable-debug $COMMON && make -j"$(nproc)"
# VM release tree (when needed)
$PROTO/vm/export_tree.sh $SPDK_C && cd $SPDK_C && ./configure $COMMON && make -j"$(nproc)"
```
Configure once per tree. Re-run it only if flags change. Later builds are `export_tree.sh` and then `make -j"$(nproc)"`. Unit tests can be rebuilt alone with `make -C test/unit/lib/blob/blob.c` (and the same for `lvol.c` and `vbdev_lvol.c`), after one top-level `make`.

**The build runs on the desktop, and the VM reuses it (Q16).** In phase 0, copy `SPDK_B` to the VM and check `ldd` there (3.4). If any library is missing, or a binary fails to start because of a library version, build `SPDK_B` and `SPDK_C` in an `ubuntu:26.04` container at the same absolute path instead:
```bash
cat > $PROTO/docker/Dockerfile.spdk-build <<'EOF'
FROM ubuntu:26.04
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    gcc g++ make pkg-config git ca-certificates file rsync \
    python3 python3-yaml python3-jinja2 python3-tabulate python3-pyelftools meson ninja-build \
    nasm autoconf automake libtool help2man \
    libaio-dev libssl-dev uuid-dev libnuma-dev libcunit1-dev libncurses-dev libkeyutils-dev \
 && rm -rf /var/lib/apt/lists/*
EOF
docker build -t spdk-build:26.04 -f $PROTO/docker/Dockerfile.spdk-build $PROTO/docker
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -v "$SPDK_B:$SPDK_B" -w "$SPDK_B" \
    spdk-build:26.04 bash -c "./configure --enable-debug $COMMON && make -j$(nproc)"
```
A tree built in the container must be configured and built only in the container from then on. (R4 0.2 has this recipe. The `ubuntu:26.04` image was pulled by mistake during research; the user kept it for this fallback.)

### 3.3 The VM

Superseded by README.md (this section describes the layout before the repackaging).

The user gives the address (`user@host`). The VM must provide (Q7):
- Ubuntu 26.04, 8 vCPUs, 16 GiB of RAM;
- SSH key login with passwordless sudo, and internet access for apt;
- recommended: two emulated NVMe disks, so the userspace NVMe driver, native Write Zeroes and deallocate get exercised.

Keep the address in `$PROTO/vm/env.sh`:
```bash
export VM=user@host                         # from the user
export REPO=<project-root>
export PROTO=$REPO/blobstore-prototype
export SPDK_A=$REPO/spdk-dnv SPDK_B=$REPO/spdk-dnv-vm SPDK_C=$REPO/spdk-dnv-rel
export SSH="ssh -o BatchMode=yes $VM"
```

One-time preparation, as a script `$PROTO/vm/vm_prepare.sh` that you copy and run in the VM with sudo:
1. Install packages:
   ```bash
   apt-get install -y libaio1t64 libssl3t64 libuuid1 libnuma1 libcunit1 libncurses6 libkeyutils1 \
       python3 jq bc fio nvme-cli kmod util-linux iproute2 iptables gdb rsync pciutils
   ```
   Package names on 26.04 may differ slightly. Adapt them until `ldd` shows nothing missing.
2. Check the kernel modules: `modinfo nvme_tcp nvme_fabrics uio_pci_generic nbd`. Load `nvme_tcp` with `modprobe nvme-tcp`.
3. Create the target paths: `mkdir -p $REPO && chown <vm-user>: $REPO`, so rsync can write the trees at the same absolute paths. Also create `mkdir -p /var/lib/dnvtest` for test images (sparse files).
4. Hugepages, 8 GiB:
   - with NVMe disks present: `HUGEMEM=8192 DEV_TYPE=NVME $SPDK_B/scripts/setup.sh`. This also binds **only** NVMe devices to `uio_pci_generic`;
   - without NVMe disks: `HUGEMEM=8192 PCI_ALLOWED=none DRIVER_OVERRIDE=none $SPDK_B/scripts/setup.sh`.

   **Never run `setup.sh` without `DEV_TYPE=NVME` or an explicit `PCI_ALLOWED`.** It grabs any blank virtio disk, and always grabs a virtio-fs device (R4 B1). Check the result with `setup.sh status`.
5. SPDK runs as **root** in the VM: a VM without a virtual IOMMU uses `uio_pci_generic` and physical addresses (R4 B1).
6. Record in `PROGRESS.md`:
   - `uname -r`, the CPU flags, `nproc`, the memory and the hugepages;
   - the NVMe BDFs (`lspci -D | grep -i 'non-volatile'`) and their sizes;
   - the output of `ldd $SPDK_B/build/bin/spdk_tgt | grep 'not found'`.

**Deploy** (`$PROTO/vm/deploy.sh <B|C>`):
```bash
source $PROTO/vm/env.sh
T=${1:-B}; [ "$T" = B ] && D=$SPDK_B || D=$SPDK_C
rsync -a --delete "$D/" "$VM:$D/"
$SSH "cat $D/DNV_SOURCE"
```

**Run** (`$PROTO/vm/run.sh <B|C> <command...>`): runs `cd <tree> && sudo -E <command>` over SSH, tees the output into `$PROTO/results/<date>-<tree>-<name>/`, and copies back any log files the test names. Results always go into `$PROTO/results/` on the desktop.

Before every functional test, run the cleanup script `$PROTO/vm/vm_clean.sh` in the VM. It must:
- kill any `spdk_tgt` or `bdevperf` left behind;
- `nvme disconnect-all`;
- remove `/var/tmp/*.sock` and `/dev/shm/spdk*`;
- run `$SPDK_B/scripts/setup.sh cleanup`. Careful: `cleanup` also sets `nr_hugepages=0` (R4 B1), so re-allocate hugepages afterwards, or remove the leftover files by hand instead of calling `cleanup`.

### 3.4 Phase-0 checks in the VM

Superseded by README.md (this section describes the layout before the repackaging).

1. `ldd $SPDK_B/build/bin/spdk_tgt $SPDK_B/build/examples/bdevperf $SPDK_B/test/lvol/esnap/esnap | grep 'not found'` prints nothing.
2. `sudo $SPDK_B/build/bin/spdk_tgt -m 0x1 --no-pci -s 512 &` starts. Then `sudo $SPDK_B/scripts/rpc.py spdk_get_version` answers (the socket belongs to root); kill the target.
3. If NVMe disks exist: start `spdk_tgt -m 0x1 -s 1024 -A <bdf>`; `bdev_nvme_attach_controller -b N0 -t PCIe -a <bdf>`; `bdev_get_bdevs -b N0n1` shows `supported_io_types.write_zeroes: true`.

### 3.5 The VM test topology (Q9)

One VM, 8 vCPUs (cores 0-7), 8 GiB of hugepages:

| Process | Cores | RPC socket | Memory | Role | Listens |
|---|---|---|---|---|---|
| CN | `-m 0xF` (0-3) | `/var/tmp/cn.sock` | `-s 2048` | holds the store under test; exports lvols to the kernel host | `127.0.0.1:4420`, NQN `nqn.2016-06.io.spdk:cn` |
| DN1 | `-m 0x10` (4) | `/var/tmp/dn1.sock` | `-s 1024` | exports a base namespace | `127.0.0.1:4421`, `nqn.2016-06.io.spdk:dn1` |
| DN2 | `-m 0x20` (5) | `/var/tmp/dn2.sock` | `-s 1024` | same | `4422`, `nqn.2016-06.io.spdk:dn2` |
| DN3 | `-m 0x40` (6) | `/var/tmp/dn3.sock` | `-s 1024` | same | `4423`, `nqn.2016-06.io.spdk:dn3` |
| host tools | core 7 | | | kernel NVMe/TCP initiator, dd, fio, nvme-cli, rpc.py | |

Rules:
- Use distinct `-m` masks.
- Never give two processes the same `-i`; omit `-i` (R4 B3).
- Processes without PCIe devices run with `--no-pci`. A DN that owns an emulated NVMe disk runs with `-A <bdf>` instead.
- **Every SPDK process, CN and DN, starts with `--wait-for-rpc`**, then:
  1. `bdev_set_options --no-auto-examine`;
  2. on the CN only, any `bdev_lvol_set_options` (once patch 7 exists);
  3. `framework_start_init`;
  4. `framework_wait_init`.

  A DN with auto-examine on would load any store it finds on its base and claim it, and nvmf could then not open that namespace for write (`lib/bdev/bdev.c:8949-8952`).
- With auto-examine off, stores load only when a test loads them: by `bdev_examine -b <bdev>` on stock, or by `bdev_lvol_load_lvstore` after patch 14.
- **`bdev_examine` answers as soon as the examine starts, and never reports a failure.** Follow it with `bdev_wait_for_examine`, then check `bdev_lvol_get_lvstores`. It works once per registration of a bdev: a second call for a bdev that is still registered fails with -EEXIST (`bdev.c:850-853`). Tests reload by restarting the CN.

**Bases:**
- in DN processes, aio files `/var/lib/dnvtest/dnN-*.img` (sparse; `truncate -s <size>`), created with `bdev_aio_create <file> <name> 4096 --fallocate` so unmap and Write Zeroes are native; or the emulated NVMe namespace;
- in the CN process itself, an aio file, for tests where the base topology does not matter;
- malloc bases only for small single-process cases.

A `kill -9` of the CN loses nothing that a DN, or the CN's own aio file (O_DIRECT, or the page cache: a process crash does not drop it), already completed.

**CN attaching a DN:** `bdev_nvme_attach_controller -b DN1 -t tcp -a 127.0.0.1 -s 4421 -f ipv4 -n nqn.2016-06.io.spdk:dn1` gives bdev `DN1n1`. A fault injector goes on top: `bdev_error_create DN1n1` gives `EE_DN1n1`. The store is created on, or loaded from, the top bdev.

**CN exporting an lvol:**
```bash
nvmf_create_transport -t TCP
nvmf_create_subsystem nqn.2016-06.io.spdk:cn -a -s DNV00000000000001
nvmf_subsystem_add_ns nqn.2016-06.io.spdk:cn <lvs>/<lvol>
nvmf_subsystem_add_listener nqn.2016-06.io.spdk:cn -t tcp -a 127.0.0.1 -s 4420 -f ipv4
```

**Kernel host:**
```bash
nvme connect -t tcp -a 127.0.0.1 -s 4420 -n nqn.2016-06.io.spdk:cn --ctrl-loss-tmo=1 --reconnect-delay=1
```
The short controller-loss timeout makes IO fail about a second after a `kill -9` of the CN, instead of hanging; then disconnect. Find the block device by NQN:
```bash
dnv_host_dev() {   # $1 = subsystem NQN; prints /dev/nvmeXnY
  local s d
  for s in /sys/class/nvme-subsystem/nvme-subsys* /sys/class/nvme/nvme*; do
    [ -r "$s/subsysnqn" ] && grep -qx "$1" "$s/subsysnqn" || continue
    for d in "$s"/nvme*n*; do [ -e "$d" ] && { echo "/dev/$(basename "$d")"; return 0; }; done
  done
  return 1
}
```
Use `dd ... oflag=direct` / `iflag=direct` with `bs=4096`, so each dd is exactly one 4 KiB command. Use random 4 KiB patterns in files (`head -c 4096 /dev/urandom > pat_X`) and compare with `cmp`.

**Measuring a write's outcome.** A dd's exit status and stderr tell the host's view:
- "No space left on device" is ENOSPC, which needs patch 8;
- "Input/output error" or "Remote I/O error" is a generic failure.

`nvme write <dev> -s <lba> -c 0 -z 4096 -d <file>` prints the NVMe status name (e.g. `CAPACITY_EXCEEDED`).

nvme-cli is not installed on the desktop, so none of its option names in this plan were checked: `connect --ctrl-loss-tmo --reconnect-delay`, `write`, `write-zeroes --start-block --block-count` and `disconnect-all`. Confirm them with `nvme <command> --help` in the VM (nvme-cli 2.x) before writing the tests.

### 3.6 Conventions for the new functional tests

All new functional tests live in the SPDK branch under `test/lvol/dnv/` (Q20). They follow SPDK's script style:
- `testdir=$(readlink -f "$(dirname "$0")")`, `rootdir=$(readlink -f "$testdir/../../..")`;
- `source "$rootdir/test/common/autotest_common.sh"`;
- `run_test` per case and a cleanup trap;
- they are run as root from the deployed tree, e.g. `sudo -E ./test/lvol/dnv/alloc_window.sh`.

**Expected failures.** Sourcing `autotest_common.sh` turns on `set -e`, `inherit_errexit`, `errtrace` and an ERR trap (`test/common/autotest_common.sh:33-36`, `2025-2027`). Wrap these in `NOT` (`autotest_common.sh:647`) or in `if ! ...; then`, or the script aborts before it prints its result:
- every step that is expected to fail;
- every step that fails on stock;
- every `timeout` that may fire.

Shared helpers go in `test/lvol/dnv/common.sh`:
- `dnv_start_dn N [aio:<size>|nvme:<bdf>|malloc:<MB>]`, which starts DN N with `--wait-for-rpc` and auto-examine off (3.5), creates its base, and exports it as namespace 1;
- `dnv_start_cn`, which starts with `--wait-for-rpc`, turns auto-examine off, applies the options passed in `DNV_LVOL_OPTS`, and runs `framework_start_init`;
- `dnv_start_cn_config FILE`, which starts the CN with `-c FILE` and without `--wait-for-rpc` (for F11);
- `dnv_cn_attach N` and `dnv_export LVOL`;
- `dnv_host_connect`, `dnv_host_dev`, `dnv_host_disconnect`;
- `dnv_kill_cn`: `kill -9` then wait;
- `dnv_cleanup`;
- `cn_rpc` / `dnN_rpc`: `rpc.py -s <sock>`;
- `dnv_have_method NAME`, true if `rpc_get_methods` lists it;
- `dnv_have_param METHOD PARAM`: `rpc.py METHOD --help | grep -q -- --PARAM`;
- `dnv_result NAME PASS|FAIL "detail"`, which prints one line `DNV-RESULT <name> <PASS|FAIL> <detail>` for the runner to collect.

Test scripts call `rpc.py` directly with `-s`, through plain function wrappers, so every call names its target process. Every test checks the **fixed** behavior and fails on stock (red). Tests for opt-in fixes enable the option if the build has it (`dnv_have_method bdev_lvol_set_options`, `dnv_have_param bdev_lvol_create_lvstore max-growable-size`) and otherwise run without it. So the same script shows the defect on stock and the fix on the patched branch.

`test/lvol/dnv/bsinspect.py` (Appendix B) reads on-disk structures straight from an image file with O_DIRECT. Tests use it to check:
- the clean flag;
- whether md page 0 holds the super blob;
- how many md pages are used;
- the free bytes in a blob's root page.

A store must be unloaded or its process killed before its image is read.

### 3.7 Unit tests on the desktop

Superseded by README.md (this section describes the layout before the repackaging).

```bash
cd $SPDK_A
test/unit/lib/blob/blob.c/blob_ut                  # all suites; takes minutes under ASAN
test/unit/lib/lvol/lvol.c/lvol_ut
test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut
test/unit/lib/blob/blob_bdev.c/blob_bdev_ut
```
Each prints a CUnit summary, and the exit code is the number of failures. Save the summaries in `$PROTO/results/`. For the final regression, also run `./test/unit/unittest.sh` on the desktop. It runs only unit tests; it creates `../output` and `/var/tmp/asan_suppression_file`, and needs no root.

---

## 4. Phases

Superseded by README.md (this section describes the layout before the repackaging).

| Phase | What | Section |
|---|---|---|
| 0 | Environment and stock baseline | 4.1 |
| 1 | Functional reproducers, run on stock (red) | 4.2, 5 |
| 2-15 | Patches 1-14, each red then green | 6 |
| 16 | Final regression (debug and release), optional measurements, results into the record | 8 |

### 4.1 Phase 0: environment and stock baseline

1. Desktop: install the dependencies, then clone and verify (3.1).
2. Build `SPDK_A` at `v26.09` (3.2). Run the four unit tests (3.7) and record the baseline: they should all pass. Record any failure as pre-existing.
3. Ask the user for the VM address if you don't have it. Prepare the VM (3.3).
4. Build `SPDK_B` at `v26.09`, deploy it, and run the 3.4 checks. If `ldd` or startup fails because of libraries, switch to the container build (3.2).
5. Stock regression baseline in the VM, debug tree. Run each and record pass/fail:
   - `test/lvol/lvol.sh` (runs every `test/lvol` script, including `esnap/esnap`);
   - `test/blobstore/blobstore_grow/blobstore_grow.sh`;
   - `test/blobstore/blobstore_grow/max_growable.sh`;
   - `NET_TYPE=virt test/nvmf/target/nvmf_lvs_grow.sh --transport=tcp`.

   These scripts use the default socket, core 0 and nbd devices: run them one at a time, with no CN or DN running (`vm_clean.sh` first).
6. Check that the carried upstream patches apply. On a throwaway branch from `v26.09`, run `git am` on `29522-ps1.patch`, `29555-ps3.patch`, `29556-ps3.patch` and `29523-ps2.patch`, in that order. R3 found each chain clean with zero offsets on v26.09, and the two chains together apply with line offsets only. Then delete the branch.

**Done when:** the unit-test baseline is recorded; the VM is ready, with `ldd` clean and spdk_tgt starting; the stock regression results are recorded; all four patches apply.

### 4.2 Phase 1: reproduce on stock (red)

1. In `SPDK_A` on `dnv/blobstore-prototype` (still at `v26.09`), write:
   - `test/lvol/dnv/common.sh` (3.6);
   - `test/lvol/dnv/bsinspect.py` (Appendix B);
   - the functional tests F0-F9 and F13 of section 5.

   `issue3113_md0_race.sh` is a copy of `$PROTO/research/upstream/issue-3113-repro-md0.sh`. Keep its header, and add one line: "Copied from the reproducer posted in spdk/spdk#3113 (2026-10-21)".
2. Commit them as **one test-only commit**: `test/lvol: add dnv reproducers for blobstore and lvol defects`. The body says the tests are expected to fail on v26.09 and which patch fixes which. When a patch is ever offered upstream, its functional test moves into it.
3. Export and build `SPDK_B`, deploy, and run F0 first. F0 must pass: it checks the harness, not SPDK.
4. Run F1-F9 and F13. Then build `SPDK_C` (release) at the same commit and run F3 there too: in release builds the race corrupts md page 0 instead of tripping an assert.
5. Record each result in `PROGRESS.md`: reproduced or not, with the key evidence (log lines, dd statuses, `bsinspect` output). A defect that does **not** reproduce is a finding:
   - re-check the test against the code;
   - if the test is right, record it under section 7;
   - ask the user only if it changes the patch list.

Predicted stock results (none of this was run):

| Test | Defect | Prediction on stock v26.09 | Turns green with |
|---|---|---|---|
| F0 | harness | PASS | - |
| F1 | D1, Q24 | FAIL: old bytes visible in a new cluster; Write Zeroes to a never-written cluster allocates it | patch 7 |
| F2 | D2 | FAIL: the second write is acknowledged and lost after `kill -9` | patch 3 |
| F3 | D3 | FAIL: debug build aborts on `assert(ctx->extent_page != 0)`; release build overwrites md page 0 and the store fails to load. Within 10 rounds per the upstream author; raise `ROUNDS` if not | patch 2 |
| F4 | D6 | FAIL: `bdev_error_delete` never answers (store stuck) | patch 12 |
| F5 | D7 | FAIL: growth past 32,728 clusters fails with ENOSPC; reported `max_growable_size` is below the store's own size | patch 9 |
| F6 | D8 | FAIL: host sees a generic error (EIO, NVMe Internal Device Error), not Capacity Exceeded / ENOSPC | patch 8 |
| F7 | D4 | FAIL: a write is acknowledged and lost after restart | patch 4 |
| F8 | D9 | FAIL: a failed load (name collision) flips a dirty store's clean flag to 1 | patch 11 |
| F9 | D9 | FAIL: deleting a base during a load hangs, or leaves the store loaded, or flips the clean flag | patch 14 |
| F13 | D10 | sanity part PASS. Optional corruption part FAIL: the store still loads, the damaged lvol is simply missing, and only an error is logged; recovery skips the bad page, and the lvol's blob then fails to open (`blobstore.c:4927-4952`, `1686-1692`, `9407-9431`) | patch 13 |

F10 (load/unload RPC lifecycle), F11 (options in `save_config`) and F12 (md page counters) test new features, so they are written with their patches.

**Done when:** the test commit exists, and every phase-1 result is recorded with its evidence.

---

## 5. Functional test catalogue (VM)

All files are in `test/lvol/dnv/` of the branch. Each script:
- starts from a clean VM state (`vm_clean.sh`);
- creates its images under `/var/lib/dnvtest/` and deletes them at the end;
- prints one `DNV-RESULT` line per case;
- exits non-zero if any case fails.

Sizes follow Q19 (1 or 4 MiB clusters, ratio 100 or 10), except where a case needs other values to reach its corner. Use `rpc.py -t 30` for calls that may block, and wrap calls that can hang on stock in `timeout 60`.

RPC flags used below: `bdev_lvol_create_lvstore <bdev> <name> -c <cluster_bytes> -m <md_pages_per_cluster_ratio> --clear-method <none|unmap|write_zeroes>`; `bdev_lvol_create -l <lvs> [-t] [-c <clear_method>] <name> <size_MiB>` (`-t` is a flag that makes the lvol thin). Check the exact flags with `--help` in the tree.

Every `bdev_examine` below is followed by `bdev_wait_for_examine` and a check that `bdev_lvol_get_lvstores` lists the store (3.5). Steps that must fail, and steps that hang or fail on stock, are wrapped in `NOT` or `if !` (3.6). Calls that may hang use `timeout 90 rpc.py -s <sock> -t 60 ...`, so that rpc.py's own timeout reports first.

### F0 `smoke.sh`: harness check

1. Start DN1 with an aio base of 1 GiB.
2. Start the CN; attach DN1; create store `lvs0` (4 MiB clusters) and thin lvol `lv0` (512 MiB); export it; connect the host.
3. Write a 4 KiB pattern at offset 0 and read it back.
4. `kill -9` the CN; restart it; `bdev_examine -b DN1n1`, then `bdev_wait_for_examine`, and check that the store is listed; export again; read the pattern back.

PASS if every step works and the data matches. If F0 fails, fix the harness before anything else.

### F1 `zero_on_alloc.sh`: old bytes, and Write Zeroes on never-written space (D1, Q24; patch 7)

Setup:
- CN only, with an aio base of 256 MiB (`--fallocate`) created in the CN process;
- if `bdev_lvol_set_options` exists, call `bdev_lvol_set_options --zero-on-allocate` **before** `framework_start_init`;
- store `lvs1`: `-c 1048576 --clear-method none`, so creation does not unmap the data area.

Case `old_bytes`:
1. Create a **thick** lvol `fill` (`-c none`) that takes all free clusters (size = `free_clusters` MiB from `bdev_lvol_get_lvstores`). Export it and write the byte 0xA5 over all of it with dd. Disconnect and remove it from the subsystem.
2. `bdev_lvol_delete lvs1/fill`. Its clear method is none, so the old bytes stay on disk.
3. Create thin lvol `t1` (64 MiB, `-t`); export; write a 4 KiB pattern at offset 0.
4. Read bytes 4096..1048575 of `t1` (the rest of cluster 0).
5. PASS if they are all zero. Stock: they hold 0xA5, so FAIL.

Case `wz_noop` (Q24.2):
1. Create thin lvol `t2` (64 MiB) and record `free_clusters`.
2. On the host: `nvme write-zeroes <dev> --start-block=0 --block-count=255` (nvme-cli sends a real NVMe Write Zeroes for 256 blocks of 4 KiB).
3. PASS if `free_clusters` is unchanged and the range reads back as zeros. Stock: one cluster is allocated (`free_clusters` − 1), so FAIL.

Case `wz_allocated` (control; must pass on stock and patched): write a pattern into cluster 0 of `t2`, Write Zeroes 4 KiB inside it, and read back zeros in that 4 KiB and the pattern elsewhere.

### F2 `alloc_window.sh`: the second write into an allocation in flight (D2; patch 3)

Setup:
- DN1 with an aio base of 4 GiB;
- the CN attaches DN1, then `bdev_error_create DN1n1`;
- store `lvs2` on `EE_DN1n1` (`-c 1048576`); thin lvol `lv` (1 GiB); export; connect.

Steps:
1. Precondition: write 4 KiB at offset 0 and wait for it. Cluster 0 and the extent page of range 0 now exist, and the store is already marked dirty, so later allocations in range 0 write only the extent page.
2. `bdev_error_inject_error EE_DN1n1 write pending -n 1`. The next WRITE to the base is held.
3. Write A (pattern `pa`) at byte offset 1 MiB (cluster 1), in the background. Sleep 1 s. A must still be running: its allocation's extent-page write is the held IO.
4. Write B (pattern `pb`) at offset 1 MiB + 4 KiB, in the background. Wait up to 3 s, and record whether B finished and with what status.
   - Stock: cluster 1 is already mapped in memory, so B goes to disk past the held write and finishes with status 0.
   - Patched: B waits behind A.
5. `kill -9` the CN. Wait for both dd's to exit (the controller-loss timeout fails them). Record their exit statuses.
6. Restart the CN, attach DN1 without the error bdev, `bdev_examine -b DN1n1` (an unclean load), `bdev_wait_for_examine`, check that the store is listed, export, and connect.
7. For every write whose dd finished with status 0 **before** the kill, read its 4 KiB back.

PASS if every acknowledged write reads back its pattern, and cluster 0 still holds its data. Stock: B was acknowledged but reads back zeros, so FAIL.

If, on stock, A also finished (meaning the held IO was not the extent-page write), the test is invalid:
- print the error bdev's iostat;
- check whether some other write came first, for example a zeroing write once patch 7 is on (F2 never turns zero-on-allocate on);
- adjust the setup. If no setup makes it reliable, the user's agreed fallback (Q32) is an LBA filter in the error bdev, as a separate test-only commit.

### F3 `issue3113_md0_race.sh`: snapshot during allocations (D3; patch 2)

Run the copied upstream script:
```bash
SPDK_DIR=<tree> WORK=/var/lib/dnvtest/f3 ROUNDS=10 RUNTIME=20 ./test/lvol/dnv/issue3113_md0_race.sh
```
The script:
- uses its own aio file of 32 GiB (sparse);
- runs bdevperf 4K randwrite on cores 0xF into a thin 256 MiB lvol with 32 KiB clusters;
- takes a snapshot every 0.2 s;
- after each round, checks md page 0 and reloads the store in `spdk_tgt`.

It exits 1 with "REPRODUCED" or 0 with "not reproduced in N rounds". Run nothing else on cores 0-3 meanwhile. Wrap it so it prints a `DNV-RESULT` line (PASS = not reproduced). Run it on the debug tree and on the release tree. Stock should reproduce on both.

### F4 `failing_base_teardown.sh`: teardown with a dirty blob on a failing base (D6; patches 11 and 12)

Case `resize_dirty` (steady state, `bs->clean == 0`):
1. In the CN: `bdev_malloc_create -b M0 256 4096`, `bdev_error_create M0`, store `lvs4` on `EE_M0` (`-c 1048576`), thick lvol `T` (32 MiB).
2. `bdev_error_inject_error EE_M0 all failure -n 1000000`.
3. `NOT bdev_lvol_resize lvs4/T 64`: it must fail. Its extent-page phase failed, so the blob stays dirty (R2 2.3).
4. `timeout 90 rpc.py -s /var/tmp/cn.sock -t 60 bdev_error_delete EE_M0` must answer success within 60 s.
5. Then:
   - `bdev_lvol_get_lvstores` and `bdev_lvol_get_lvols` are empty, and the process is still alive;
   - `bdev_malloc_delete M0` succeeds.

PASS if all of that holds. Stock: step 4 times out (the close fails, the lvol stays counted open, the unload never runs), so FAIL. Then kill -9 the CN.

Case `takeover_dirty` (`bs->clean == 1`: failure right after a load):
1. CN: aio base A (1 GiB), store `lvs4b` with thin lvol `old`, and one write. Stop the CN gracefully (`spdk_kill_instance SIGTERM`) so the store is unloaded cleanly.
2. Restart the CN: `bdev_aio_create ... A0`, `bdev_error_create A0`, `bdev_examine -b EE_A0`, `bdev_wait_for_examine`. The store loads with `bs->clean == 1` in memory.
3. Inject `all failure`, then `bdev_lvol_rename lvs4b/old new`, which fails at the mark-dirty step and leaves the blob dirty.
4. Same as step 4 of `resize_dirty`: `bdev_error_delete EE_A0` must answer within 60 s, and the store must be gone.

### F5 `growth_reserve.sh`: the growth limit and its report (D7; patch 9)

Expected values come from R1 P4.4: G(N) = ceil((5 + ceil(N/8)) / 4096) pages, and N_max(G) = 8 × (G × 4096 − 5) clusters. The script computes them.

Case `grow_past_one_page`:
1. CN, aio file `g.img` of 2 GiB, `bdev_aio_create g.img g0 4096`.
2. Store `lvs5` with `-c 1048576 -m 10`. md_len = floor(10 × 2048 / 100) = 204 pages, the gap is 1 page, and N_max = 32,728 clusters.
3. If `dnv_have_param bdev_lvol_create_lvstore max-growable-size`, add `--max-growable-size $((64<<30))`. The gap becomes G(65,536) = 3 pages, and N_max = 98,264.
4. `truncate -s 40G g.img`, `bdev_aio_rescan g0`, `bdev_lvol_grow_lvstore -l lvs5`.
5. PASS if the grow succeeds and `total_data_clusters` covers about 40 GiB. Stock: ENOSPC, so FAIL.

Case `reported_max`:
1. A new store on a 64 GiB sparse file, `-c 1048576 -m 10`, no reserve. That is C = 65,536 clusters and md_len = 6,553 pages. The real gap is max(G(6,553) = 1, G(65,536) = 3) = 3 pages, so N_max = 98,264 clusters.
2. PASS if `bdev_lvol_get_lvstores` reports `max_growable_size` = 98,264 × 1 MiB, **and** growing the file to 95 GiB with rescan and grow succeeds, **and** growing past N_max fails with ENOSPC. Stock reports 32,728 MiB, below the store's own size, so FAIL; the real growth succeeds anyway.

### F6 `no_space_status.sh`: what a host sees when the store is full (D8; patch 8)

1. DN1 with an aio base of 256 MiB; the CN attaches DN1; store `lvs6` (`-c 1048576`); thin lvol `big` (1 GiB); export; connect.
2. On the host, write 1 MiB chunks in order (`dd bs=1M count=1 seek=$i oflag=direct`) until a dd fails. Keep the failing dd's stderr.
3. `nvme write <dev> -s <first LBA of a still-unallocated cluster> -c 0 -z 4096 -d pat` and keep its output.
4. PASS if the dd stderr contains "No space left on device" and the nvme-cli output contains `CAPACITY_EXCEEDED`. Stock shows "Input/output error" (or "Remote I/O error") and `INTERNAL`, so FAIL.
5. Also check that the writes that succeeded still read back.

Linux retries Capacity Exceeded 5 times before failing, because a bdev cannot set DNR (R1 P2.3). The failing dd therefore takes a little longer; that is expected.

### F7 `md_exhaustion.sh`: a lost write when md pages run out (D4; patch 4)

The trap needs a write that:
1. takes the **last** free md page for a new extent page, and then
2. needs one more md page to grow the blob's md chain.

Stock reports the failed chain growth as success (R1 P2.1). F7 builds that state on purpose.

1. CN with an aio base of 2 GiB in the CN process. Store `lvs7` with `-c 65536 -m 2`: 64 KiB clusters, so a 512-cluster range is 32 MiB; md_len = floor(2 × 32,768 / 100) = 655 pages.
2. Thin lvol `L` of 32 GiB (1,024 ranges); export; connect.
3. Write 4 KiB at offset 0 (range 0). Stop the CN gracefully.
4. Run `bsinspect.py root-free --img <file> --name L`. It prints the free bytes F in L's root page and `extra_entries` E = floor(F / 8). Each newly written range at the front adds exactly one 8-byte extent-table entry, as long as a run of unwritten ranges follows (2.1).
5. Restart and load the store (`bdev_examine`, then `bdev_wait_for_examine`). Export and connect, then write 4 KiB at the start of ranges 1..E (offset r × 32 MiB). All must succeed.
6. Fill the md pool: call `bdev_lvol_create -l lvs7 -t fNNNN 1` in a loop until it fails (each thin lvol uses one md page; the failure is -ENOMEM from `bs_create_blob`). Then `bdev_lvol_delete lvs7/f0001`. Exactly one md page is free now. If patch 10 exists, check that `used_md_pages == total_md_pages - 1`.
7. Trigger: write pattern X at range E+1. Record its dd status:
   - stock: 0;
   - with patch 4: an error;
   - with patch 8 as well: ENOSPC.
8. `kill -9` the CN; restart; `bdev_examine` (recovery) and `bdev_wait_for_examine`; export; connect.
9. PASS if every acknowledged write reads back: ranges 0..E, and E+1 if its dd succeeded. Stock: E+1 was acknowledged but reads zeros, so FAIL.

If the trigger write is acknowledged **and** survives, the boundary was missed. Report the case as INCONCLUSIVE, not PASS. The script takes `--extra N` to override E; try E−1 and E+1, and record which value reproduces.

### F8 `failed_load_clean_flag.sh`: a failed load must not mark a store clean (D9; patch 11)

1. Make image Y (1 GiB) with a **dirty** store named `dup`: in a CN run, create store `dup` and a thick lvol, then `kill -9`. Check `bsinspect.py super --img Y` shows `clean=0`.
2. Start a new CN. Create image X (1 GiB) and a **new** store named `dup` on it.
3. `bdev_aio_create Y y0 4096; bdev_examine -b y0`. The load runs recovery, then fails on the name collision (-EEXIST).
4. Wait for the examine to finish (`bdev_wait_for_examine`), then `kill -9` the CN.
5. PASS if `bsinspect.py super --img Y` still shows `clean=0`. Stock: the failure path unloads normally, which writes the masks and `clean=1`, so FAIL.
6. Sanity check: a fresh CN that loads Y alone sees its lvol. On the patched build the log also shows "Performing recovery on blobstore". On stock it does not, because step 3 already marked Y clean.

### F9 `hotremove_during_load.sh`: base removed while a load runs (D9; patch 14)

1. Make image Z (64 MiB, `-c 1048576`, default ratio, so 64 md pages) with a dirty store holding one lvol: create it in a CN run, then `kill -9`.
2. Start a new CN: `bdev_aio_create Z z0 4096`, then `bdev_delay_create -b z0 -d dz -r 50000 -t 50000 -w 0 -n 0`, so each read takes 50 ms and recovery takes a few seconds.
3. Start the load: `bdev_examine -b dz` on stock, or `bdev_lvol_load_lvstore dz` in the background if it exists. Sleep 0.3 s.
4. `timeout 90 rpc.py -s /var/tmp/cn.sock -t 60 bdev_delay_delete dz`.
5. PASS if:
   - the delete answers within 60 s;
   - afterwards no store and no lvol bdev exist;
   - Z still shows `clean=0`.

   Stock, per R2 4.5 item 4 [inferred]: the REMOVE event is dropped because the store is not registered yet; the load completes and keeps the base open, so the delete hangs. Record what really happens.

### F10 `load_unload_rpc.sh`: the load and unload RPCs (patches 11 and 14; written with patch 14)

1. DN1 with an aio base of 4 GiB. CN (auto-examine off) attaches DN1, creates store `lvs10` and thin lvol `a`, writes a pattern from the host, then disconnects.
2. `bdev_lvol_unload_lvstore -l lvs10` answers `true`. Then:
   - `bdev_get_bdevs -b DN1n1` shows `claimed: false`;
   - `bdev_lvol_get_lvstores` is empty;
   - a second unload gets -ENODEV.
3. `bdev_lvol_load_lvstore DN1n1` answers `{uuid, name: "lvs10", base_bdev: "DN1n1", lvols_found: 1, lvols_opened: 1}`. Export again; the pattern reads back.
4. Refusals. The new RPCs answer with the negative errno as the code (2.7):
   - load again → -EEXIST;
   - a missing bdev → -ENODEV;
   - auto-examine on → -EPERM, with a message about auto-examine. Test this in a separate CN process started without `--no-auto-examine` and with **no bdevs at all**: the auto-examine check comes first, so `bdev_lvol_load_lvstore any_name` must already be refused. Never attach DN1 there, because auto-examine would load and recover `lvs10`. Start this CN after stopping the main one, or give it its own cores, socket and ports.
5. Abandon:
   1. Start fio randwrite from the host for 10 s.
   2. After 2 s, `bdev_lvol_unload_lvstore -l lvs10 --abandon`.
   3. Record `num_write_ops`, `num_unmap_ops` and `num_copy_ops` of `DN1n1` (`bdev_get_iostat --names DN1n1`) right after the RPC answers, and again 2 s later. Write Zeroes is not counted by iostat, so this check cannot see it.

   PASS if the two readings are equal, and loading again runs recovery (log line) while data written before the abandon reads back.
6. `force_recover`:
   1. Unload cleanly.
   2. `bdev_lvol_load_lvstore DN1n1 --force-recover`.

   PASS if the log shows "Performing recovery on blobstore" and the lvol is intact.
7. Unload on a failing base: put the store back on `EE_DN1n1`, inject `all failure`, and run `bdev_lvol_unload_lvstore -l lvs10`. PASS if it answers within 60 s and the base is released.

### F11 `options_config.sh`: the zero-on-allocate switch survives `save_config` (patch 7)

1. CN with `bdev_lvol_set_options --zero-on-allocate` before init, and nothing else: no bdevs, no nvmf subsystems, so the saved config replays cleanly.
2. `save_config > cfg.json`. The JSON's `bdev` subsystem contains `bdev_lvol_set_options` with `"zero_on_allocate": true`.
3. Stop the CN and start it with `dnv_start_cn_config cfg.json` (`-c cfg.json`, no `--wait-for-rpc`).
4. `save_config` shows the option again, and F1's `old_bytes` case, run on that CN, passes.
5. Refusal: with a store loaded, `bdev_lvol_set_options --no-zero-on-allocate` fails (-EBUSY), and the option keeps its value.

### F12 md page counters (patch 10)

Part of F7, once patch 10 exists:
- `bdev_lvol_get_lvstores` shows `total_md_pages` = md_len and `used_md_pages`;
- creating an lvol adds 1, writing into a new range adds 1, and deleting an lvol subtracts its pages.

### F13 `recovery_validation.sh`: unclean recovery (patch 13)

Case `sanity` (passes on every build):
1. Store, two lvols, writes from the host.
2. `kill -9`, reload, and check that the data is intact.

Case `bad_chain_page` (optional; needs `bsinspect.py chain` and `corrupt`):
1. Give an lvol a chain of at least 2 pages: write E+2 ranges as in F7, with md pages free.
2. `kill -9`.
3. Flip one byte in the descriptors of its **second** chain page: `bsinspect.py corrupt --img <file> --page <n> --offset 100`. The CRC no longer matches.
4. Load (`bdev_examine` + `bdev_wait_for_examine`).
   - Stock: recovery skips the bad page; the lvol's blob then fails its CRC check when opened, and the iterator skips it. The store loads with that lvol missing, and only an error is logged (`blobstore.c:4927-4952`, `1686-1692`, `9407-9431`).
   - With patch 13 (29523): the store load fails with -EILSEQ.

PASS if the store load fails with -EILSEQ (check the log; examine reports nothing) and no store is listed.

---

## 6. The patches

Every patch follows the same loop:
1. **Red.** Write the new unit tests first and run them against the current branch (before the fix). Each must fail for the reason the patch fixes. Tests of new APIs cannot compile before the API exists; for those, the red step is the functional test, or a unit test of the old behavior.
2. **Fix.** Implement the change.
3. **Green on the desktop.** Rebuild `SPDK_A`. The new tests and **all** four unit-test binaries pass (3.7).
4. **Commit** (0.5).
5. **Green in the VM.** Export and build `SPDK_B`, deploy, and run the patch's functional test (it turns green) plus every functional test that was green before (none may turn red).
6. **Record** in `PROGRESS.md`: the commit id, unit results, VM results.

Order matters: later patches assume earlier ones. Line numbers are v26.09; after patches 2 and 3 most of `blobstore.c` shifts, so find code by function name.

### 6.1 Patch 1: Gerrit 29522 PS1, a batch reports its first error (always on)

- **What:**
  - `lib/blob/request.c`, `bs_batch_completion`: a batch made by `bs_sequence_to_batch()` passes the accumulated `set->bserrno` to its callback, not the last IO's status;
  - 44 lines of unit test.
- **Do:** `git am $PROTO/research/upstream/29522-ps1.patch`.
- **Done when:** the unit tests are green, including its new test.

### 6.2 Patch 2: Gerrit 29555 PS3, the snapshot race guard (always on)

- **What it does** (R3 1.1, R2 3.8):
  - `blob_freeze_io` waits on each channel until that channel's allocation of the frozen blob, the head of `need_cluster_alloc`, is done. This adds `bs_channel_allocating()`, `struct spdk_bs_freeze_wait`, the `freeze_waits` list in `struct spdk_bs_channel`, and resume calls from `blob_allocate_and_copy_cluster_cpl` and `bs_channel_destroy`;
  - `blob_write_extent_page` refuses md page 0 with -EINVAL;
  - when the extent slot and `ctx->extent_page` are both 0, `blob_insert_cluster_msg` claims a page on the md thread (searching from 1), or fails with -ENOSPC;
  - a failed extent-page write undoes the in-memory mapping (`blob_insert_cluster_undo`, `blob_insert_existing_ep_cb`);
  - 840 lines of tests, among them `blob_snapshot_waits_for_cluster_alloc`, `blob_snapshot_waits_for_cow_alloc`, `blob_insert_cluster_write_fails` and `blob_insert_cluster_after_snapshot_write_fails`, plus the helpers `ut_hold_io` and `ut_release_held_io`.
- **Do:** `git am $PROTO/research/upstream/29555-ps3.patch`. A comment it adds in `blob_insert_cluster_msg` still says the freeze "does not wait". That comment is stale (R3); leave the patch as is.
- **VM:** F3 turns green on the debug and release trees.
- **Done when:** the unit tests are green and F3 does not reproduce in 10 rounds on both trees. Optionally run 30 rounds on release.

### 6.3 Patch 3: Gerrit 29556 PS3, no ack before the mapping is on disk (always on)

- **What it does** (R3 1.2):
  - with an extent table, a newly allocated cluster is mapped in memory only once its extent page (and, for a new extent page, the md that points at it) is persisted. This adds `blob_write_extent_page_with()`, `blob_serialize_extent_page_with()` and `blob_insert_cluster_persisted()`;
  - another channel that allocates the same cluster gets -EEXIST, releases its cluster and re-executes;
  - ops on the allocating channel to that cluster queue behind the allocation (`ch->alloc_blob`, `ch->alloc_cluster_num`, `bs_queue_behind_cluster_alloc()`);
  - a failed md sync undoes the mapping;
  - tests `blob_alloc_window_keeps_order`, `blob_alloc_window_other_channel`, `blob_alloc_failure_fails_queued_ops` and `blob_alloc_md_sync_fails`.
- **Residual, documented upstream:** blobs **without** an extent table can still complete first on another channel. lvol blobs always use the extent table, so this does not affect dnv.
- **Do:** `git am $PROTO/research/upstream/29556-ps3.patch`. It must follow patch 2.
- **VM:** F2 turns green.
- **Done when:** the unit tests are green and F2 passes.
- **Note:** 29556 trusts the persist result, so D4 is still open until patch 4. F7 stays red here.

### 6.4 Patch 3a (conditional): does the freeze miss unmap frees in flight? (Q30)

- **The suspected gap** (R2 3.5 "Unmap frees in flight", 3.8 "Not covered by 29555's wait") [inferred]:
  1. A thin, zero-backed blob frees whole clusters on unmap, through the channel's `pending_free_cluster`, and that free runs on the md thread later.
  2. If a snapshot swaps the maps meanwhile, and a write after the unfreeze allocates the same index in the clone, the stale free could release the clone's new cluster. Debug builds assert in `blob_free_cluster_msg`, at v26.09 `blobstore.c:9206`.
- **Do:**
  1. Write a blob_ut test that tries to produce this interleaving on top of patches 2 and 3 (29555's freeze as written). Use `poll_thread_times` stepping, as `blob_thin_prov_unmap_update_extpage_ordered` (`blob_ut.c:5280-5354`) and `blob_snapshot_freeze_io` (`:911-983`) do. To make the free run after the swap, queue it behind an insert on the same extent page (`cluster_op_queue`).
  2. **If the test fails** (wrong cluster freed, or the assert): extend 29555's wait so the freeze also waits while the head of `ch->pending_free_cluster` belongs to the frozen blob, and resume parked waits from `blob_free_cluster_cpl` (`:2707-2727`). Commit as `lib/blob: freeze also waits for cluster frees in flight` with the test.
  3. **If you cannot produce the interleaving** after a reasonable effort (half a day): commit nothing, record "not reproduced" with the attempted sequences in `PROGRESS.md`, and add a line to `CORRECTIONS.md` (section 7).

### 6.5 Patch 4: metadata persist errors reach every waiter (new; always on; Q22)

- **Commit:** `lib/blob: report metadata persist errors to every waiter`.
- **Why:** see 2.4.
  - `blob_persist_complete_cb` passes 0 to every waiter; only the waiter whose own sequence carried a failed IO learns of it.
  - A failure with no IO behind it is lost. Running out of md pages while the chain grows is such a failure, and loses acknowledged writes, even with patch 3.
- **Change**, all in `lib/blob/blobstore.c`:
  1. **Carry the error to each waiter.** Add `int bserrno;` to `struct spdk_blob_persist_ctx`.
     - In `blob_persist_complete(seq, ctx, bserrno)` (v26.09 `:1897-1926`), set `next_persist->bserrno = bserrno;` for each ctx in `persists_to_complete`, before sending its message.
     - In `blob_persist_complete_cb` (`:1883-1894`), call `ctx->cb_fn(ctx->seq, ctx->cb_arg, ctx->bserrno);`.
  2. **Start the next queued persist on its own sequence.** Stock calls `bs_mark_dirty(seq, ...)` with `seq`, the sequence of the persist that just finished. That sequence's completion message has already been queued, and running it finishes the sequence: `bs_sequence_finish` puts the request set back on the channel's free list (`request.c:58-68`). The next persist may still do IO on it in these cases:
     - `bs->clean == 1`: `bs_mark_dirty` reads and writes the super block on it;
     - a resize: `blob_persist_start` passes the same `seq` to `blob_persist_write_extent_pages`;
     - a delete: the zeroing phase also runs on that `seq` (`:2519`).

     If another md op takes that request set from the free list in between, the IO's completion runs the wrong callback [inferred]. Use `bs_mark_dirty(next_persist->seq, blob->bs, blob_persist_start, next_persist);`. Every ctx owns a live sequence until its own completion callback runs.
  3. **"No free md page" is ENOSPC.** In `blob_persist_generate_new_md` (`:2391-2450`), when `spdk_bit_array_find_first_clear(bs->used_md_pages, ...) == UINT32_MAX` (`:2425-2429`), complete with `-ENOSPC` instead of `-ENOMEM`. This keeps the bdev layer from retrying the write forever (it retries -ENOMEM), and lets patch 8 map it to Capacity Exceeded. Leave the other -ENOMEM returns (serialize, realloc) as they are.
  4. **Close keeps its rule explicitly.** Without a change, the persist errors that now arrive would make `blob_close_cpl` (`:9239-9262`) keep the blob open after an IO error, and teardown on a failing base would break. Change its condition from `if (bserrno == 0)` to `if (bserrno != -ENOMEM)`, with a comment:

     > On any error except -ENOMEM the metadata could not be written and will not be retried by close; the blob is closed anyway so that teardown on a failing base completes. -ENOMEM means nothing was attempted; the blob stays open and the caller may retry.

     Then check `blob_close_esnap_done` (`:9264-9281`). Its error comes from `blob_esnap_destroy_bs_dev_channels`, and it leaves the blob open. Verify that the only possible error there is -ENOMEM. If other errors are possible, map them to -ENOMEM or free the blob, so that the rule "open after close only on -ENOMEM" holds for every return of `spdk_blob_close`. -EBADF (not open) and the -ENOMEM from `bs_sequence_start_bs` (`:9302-9306`) are fine as they are.
  5. **A failed persist leaves the blob DIRTY** (an addition the user did not discuss: it keeps a persist error from being forgotten). Today a failed chain write leaves the blob CLEAN (2.4), so a later sync or close returns 0 without writing, and the change the caller was told had failed never reaches disk even when the base recovers. In `blob_persist_complete`, when `bserrno != 0`, set `blob->state = SPDK_BLOB_STATE_DIRTY`. Then a later sync or close writes again; on a dead base the retry fails again, and close frees the blob anyway under item 4.

     Check that the retry does not leak the md pages that the failed attempt claimed in `blob_persist_generate_new_md`: compare `spdk_bit_array_count_set(bs->used_md_pages)` in the test. If it leaks, release the pages that the failed attempt newly claimed, on the failure path.
  6. **Audit every caller that may now receive an error it never saw before.** v26.09 lines:
     - `blob_persist` callers: create `:6482`, delete `:8530` (`bs_delete_persist_cpl`), `blob_sync_md` `:8855`, close `:9280` and `:9314`. For create: `bs_create_blob_cpl` already releases the root md page and the blob id. Check what else a failed create leaves claimed: the clusters and extent pages of a thick create (`:2355-2366`), and the chain pages claimed in `blob_persist_generate_new_md` (`:2441`).
     - `spdk_blob_sync_md` / `blob_sync_md` callers: `:6713, 6787, 6848, 7123, 7167, 7661, 7857, 8266, 8293, 8318, 8340, 8416, 8450`. These are snapshot, clone, set_parent and delete-snapshot steps. Each already handles a non-zero status, because the head waiter could always see IO errors. Confirm each one, and note in the commit message that you did.
     - Cluster-op syncs (after patches 2 and 3 these are restructured): the insert path's sync (`:8995` in v26.09; now inside 29555/29556's `blob_insert_new_ep_cb` and `blob_insert_cluster_persisted`) must undo and fail the insert. 29556 does that once it gets a real error.
     - **The unmap free path releases a cluster that disk still maps.** This is an old bug, independent of item 1; fixing it here is an addition, always on.
       - `blob_free_cluster_msg` (`:9175-9210`) clears `active.clusters[n]` and writes the extent page.
       - `blob_free_cluster_update_ep_cb` (`:9023-9034`) passes a failed write's error to `blob_free_cluster_msg_cb` (`:9006-9019`), which releases the cluster **whatever the result**. The disk still maps it, and another blob can now take it.

       In `blob_free_cluster_msg_cb`, when `bserrno != 0`:
       - do not release the cluster (a leak until the next recovery is safe; a double use is not);
       - restore `active.clusters[cluster_num]` and `num_allocated_clusters`;
       - still trigger the next op on the extent page;
       - fail the unmap with the error.

       The sync inside `blob_free_cluster_update_ep_cb` is effectively unreachable (a successful extent-page write has already set `bs->clean = 0`). The no-extent-table path releases the cluster before its sync (`:9188-9199`). lvol blobs never take that path, so leave it, and note it in the commit message.
     - lib/lvol callers of `spdk_blob_sync_md` (lvs super blob ops, rename, resize, set_read_only) already handle errors; confirm them.
- **Unit tests** (blob_ut; add to `main` under the right suites):
  - Reset the fake device (`dev_reset_power_failure_event()`) before any unload or reload in these tests (2.9).
  - `blob_persist_failure_redirties`: a failed sync, then a sync on a healthy device, writes the change; after `ut_bs_reload` the change is there. Stock: the second sync writes nothing (red).
  - `blob_persist_error_reaches_all_waiters`. Start a sync (A) of a dirty blob; while it is in flight, queue two more syncs (B and C) of the same blob. Set a write power-failure threshold so that the persist for B+C fails. B **and** C must get -EIO. Stock: C gets 0 (red).
  - `blob_persist_md_exhausted_fails_write` (the unit reproducer of D4, F7's twin):
    1. `spdk_bs_init` with a small `bs_opts.num_md_pages`, and a thin blob with an extent table and many clusters. Run it in the `*_extent` configs only; the others have no extent pages.
    2. Fill most of the blob's root page with one large xattr (`spdk_blob_set_xattr`, a value of about 3,900 bytes), so that the extent table spills to a second page after a few new ranges. With default sizes, about 490 ranges would be needed, more than the 64 MiB fake device holds. Then write one block into consecutive 512-cluster ranges until the root page is full (watch `blob->active.num_pages` stay at 1).
    3. Consume md pages, by creating blobs, until exactly one is free.
    4. Write into the next new range. Expect the write to fail with -ENOSPC, `spdk_bs_free_cluster_count` unchanged and the used md page count unchanged; after `ut_bs_dirty_load` the cluster must be unallocated.

    Stock: the write returns 0, and after the dirty load the cluster is unmapped (red).
  - `blob_close_frees_on_io_error_keeps_on_enomem`:
    - a dirty blob with a failing device: close returns -EIO and the blob is freed; after `dev_reset_power_failure_event()`, `spdk_bs_unload` succeeds;
    - with `MOCK_SET(calloc, NULL)` around the close (so `blob_persist` fails its calloc), close returns -ENOMEM, the blob stays open, and a retry after `MOCK_CLEAR` succeeds.
  - `blob_persist_queued_uses_own_seq`. Use `bs_opts.max_channel_ops = 2`: the md channel is an ordinary bs channel (`spdk_get_io_channel(bs)`, `blobstore.c:6227`), sized by `max_channel_ops` (`:3670`); `max_md_ops` sizes nothing. So it has few request sets, and a freed one is reused at once. Queue persist B, of a **thick** blob just resized up in an extent config (only a thick blob has allocated extent pages for the extent-page phase to write), behind persist A. Let A complete, and start another md op (e.g. create a blob) before B's extent-page write completes. Every callback must fire exactly once, with the right status, and the md channel's free list must hold all its sets at the end. If no stock failure can be shown, keep the test as a guard; the one-line change stays.
- **VM:** F7 turns green: the trigger write fails instead of being acknowledged.
- **Done when:** the unit tests are green (in all five configs, except tests limited to the extent configs), F7 passes, and F2/F3 stay green.

### 6.6 Patch 5: release the claim of a failed allocation (new; always on; Q24.1)

- **Commit:** `lib/blob: release the cluster and md page of a failed allocation`.
- **Why** (R1 P1.3):
  - the cluster and the extent md page claimed at step 4 of 2.3 are released only on some failure paths;
  - the leak survives clean restarts, because a clean unload writes the in-memory bitmap, leaked bits included (`blobstore.c:4131-4133`).
- **Rule to enforce:** every exit after `bs_allocate_cluster()` succeeded, and before the insert takes ownership of the claim, releases **both** the cluster and the claimed md page. `blob_insert_cluster_revert(ctx)` (v26.09 `:2746-2755`) does both under `used_lock`.
- **Change.** Re-read `bs_allocate_and_copy_cluster`, `blob_write_copy`, `blob_write_copy_cpl` and their callers as they are after patches 2-4 (29556 rewrote parts of them). In v26.09 terms:
  1. `blob_write_copy_cpl` (`:2826-2830`), error branch: call `blob_insert_cluster_revert(ctx)` before `bs_sequence_finish(seq, bserrno)`. `ctx` is freed later, in `blob_allocate_and_copy_cluster_cpl`, so it is still valid here.
  2. `blob_write_copy` (`:2843-2846`), the copy-on-write read failure: same.
  3. `bs_allocate_and_copy_cluster`, `bs_sequence_start_blob` failure (`:2963-2972`): replace `bs_release_cluster(blob->bs, ctx->new_cluster)` with `blob_insert_cluster_revert(ctx)`. The stock code leaks the md page here. `ctx->blob` is set at `:2919`.
  4. Any new exit that patches 2-4 added between the claim and the insert hand-off: same rule.
- **Not changed:** an allocation failure still aborts **every** op queued on that channel, writes to other lvols of the store included (`:2693-2701`). Mention it in the commit message as known behavior.
- **Unit tests:**
  - `blob_alloc_cow_write_fails_releases`: a clone whose parent has data, run in the nocopy configs only (the copy configs use the fake device's synchronous copy, which has no failure hook). Set `write_threshold` so the copy's write fails. Expect `g_bserrno == -EIO`, `spdk_bs_free_cluster_count` back to its value before, `spdk_bit_array_count_set(bs->used_md_pages)` unchanged, the cluster unallocated, and, after `dev_reset_power_failure_event()` and `ut_bs_reload`, the same.
  - `blob_alloc_cow_read_fails_releases`: the same with `read_threshold`, so the copy's read fails.
  - `blob_alloc_no_reqs_releases_md_page`: `bs_opts.max_channel_ops = 1`, so the user op takes the only request set and `bs_sequence_start_blob` fails. Write into a new 512-cluster range, so an md page is claimed. Expect the md page count unchanged.

  Patch 7 adds the zeroing-failure case.
- **Done when:** the unit tests are green.

### 6.7 Patch 6: lib/lvol reads its validated copy of the options (always on)

- **Commit:** `lib/lvol: pass the validated options copy to setup_lvs_opts`.
- **Why:** `spdk_lvs_init` copies the caller's options with `lvs_opts_copy()`, which honors `opts_size` (`lvol.c:698-702`), but then calls `setup_lvs_opts(&opts, o, ...)` with the caller's raw `o` (`:717`). Fields beyond the caller's `opts_size` are then read from the caller's memory, which matters as soon as patches 7 and 9 add fields that `setup_lvs_opts` reads. Patch 14's field is read in `lvs_load` instead.
- **Change:** pass `&lvs_opts`.
- **Unit test** (lvol_ut):
  1. Allocate a buffer larger than `struct spdk_lvs_opts`, fill it with 0xFF, `spdk_lvs_opts_init` it, set valid values, and set `opts_size = offsetof(struct spdk_lvs_opts, md_page_size)`.
  2. Fill the bytes from `md_page_size` on with garbage.
  3. Call `spdk_lvs_init`. The stub `spdk_bs_init` copies `bs_opts` into `dev.bs->bs_opts` (`lvol_ut.c:350-368`). Assert that `md_page_size` got the default, not the garbage.

  Stock: garbage (red).
- **Done when:** the unit tests are green.

### 6.8 Patch 7: zero-on-allocate and the Write Zeroes shortcut (new; opt-in, process-wide; Q23, Q24)

Three commits, one per layer. Each builds and passes the unit tests on its own.

#### 7a `lib/blob: optionally zero a thin cluster before mapping it`

1. **Option.** Append `uint64_t zero_on_alloc;` to `struct spdk_bs_opts` (treated as a bool, following `force_recover`):
   - size 88 → 96; update both asserts (`include/spdk/blob.h:319`, `lib/blob/blobstore.c:5118`);
   - `SET_FIELD(zero_on_alloc, false)` in `spdk_bs_opts_init`, and `SET_FIELD(zero_on_alloc)` in `bs_opts_copy`;
   - document it in `blob.h`: "Zero a newly allocated cluster of a thin blob before it is mapped, when no data is copied into it from a parent. Thick allocations are never zeroed."
2. **Store it.** Add `bool zero_on_alloc;` to `struct spdk_blob_store` (`lib/blob/blobstore.h:158-208`) and set it in `bs_alloc` (`blobstore.c:3986-4094`), which init, load and offline grow all call.
3. **Zero before the insert.** In `bs_allocate_and_copy_cluster`, find the branch that inserts without copying. In v26.09 that is the `else` at `:2988-2991`; after 29556 it may look different. When `bs->zero_on_alloc` is set, submit instead:
   ```c
   bs_sequence_write_zeroes_dev(ctx->seq,
                                bs_cluster_to_lba(blob->bs, ctx->new_cluster),
                                bs_cluster_to_lba(blob->bs, 1),
                                <copy-path completion>, ctx);
   ```
   - `<copy-path completion>` is the function the copy-on-write path calls when its copy write completes (`blob_write_copy_cpl` in v26.09). It recomputes the cluster number from `ctx->io_unit` and starts the insert. Its error branch already releases the claim (patch 5).
   - Use `bs_cluster_to_lba` (base-device blocks). Do **not** use the back-device helpers (R1 P1.6).
   - The zeros land before the mapping is published, so any reader who sees the mapping sees a zeroed cluster. This also holds for the -EEXIST loser on another channel.
   - Order per cluster: zero, then persist the mapping, then the data write (re-executed op). Keep that order.
4. **Write Zeroes shortcut** (Q24.2). In `blob_request_submit_op_single`, WRITE and WRITE_ZEROES share a branch (v26.09 `:3237-3274`). For `SPDK_BLOB_WRITE_ZEROES` on a cluster that is **not allocated**, complete at once with success, without allocating, when **all** of these hold:
   - `blob->bs->zero_on_alloc` is set;
   - the blob is thin;
   - the range reads as zeros from the back device: `blob->back_bs_dev->is_zeroes(...)` is true for the back-device range, and the range is valid (the same test `bs_allocate_and_copy_cluster` uses to choose "copy or not", v26.09 `:2927-2936`);
   - this channel is not itself allocating this cluster right now (29556's `ch->alloc_blob == blob && ch->alloc_cluster_num == cluster`). If it is, skip the shortcut and let the op take the normal unallocated path, which queues it on `need_cluster_alloc` behind the allocation. (29556's own queue-behind check is for clusters that already look allocated.)

   Complete through the same completion the function uses for other synchronous results (the `cb_fn(cb_arg, 0)` it was passed). The blobstore splits ops per cluster (`blob_request_submit_op_split`), so a Write Zeroes over several clusters decides per cluster.

   Ordering argument: a Write Zeroes that is concurrent with an allocation of the same cluster on another channel may complete first, which is a valid order for concurrent IO. A Write Zeroes issued after that write completed sees the cluster allocated.

   A clone whose parent has data there is not covered by the shortcut: it allocates, copies and zeros as today.
5. **Thick allocations are not zeroed** (Q24.3). `blob_resize` maps clusters with no IO (`:2355-2367`). Document it in `blob.h` and later in `doc/lvol.md` (7c). Do not refuse thick blobs.
6. **Unit tests** (blob_ut, all five configs):
   - `blob_zero_on_alloc_thin`. Init with `zero_on_alloc = true` and tiny clusters, as `blob_thin_prov_write_count_io` (`blob_ut.c:4682-4834`) does. `memset` the data area of `g_dev_buffer` to 0xA5. Write one block into a thin blob, then read the whole cluster: zeros except the block. `g_dev_write_bytes` grows by one cluster of zeroing plus the data and md. Repeat with `zero_on_alloc = false`: 0xA5 shows through (this pins the default-off behavior).
   - `blob_zero_on_alloc_clone_empty_parent`: a clone whose snapshot has no data in the cluster is zeroed; a clone whose parent has data is copied, not zeroed.
   - `blob_zero_on_alloc_write_zeroes_fails_releases`: `write_zero_threshold = 1`. The write fails with -EIO, the free cluster and md page counts are restored, and the cluster is unallocated.
   - `blob_zero_on_alloc_two_threads`: copy `blob_thin_prov_rw` (`:4577-4679`). Two channels first-write the same cluster: both complete, one cluster is used, and the data is right.
   - `blob_write_zeroes_unallocated_noop`. With the option on, Write Zeroes to an unallocated cluster of a thin blob with no parent completes 0 and allocates nothing; a read returns zeros. On a clone whose parent has data, Write Zeroes allocates and zeros. With the option off, today's behavior is kept (it allocates).
   - If a test must hold the zeroing IO, extend 29555's `ut_hold_io` to hold write_zeroes too, and note it in the commit.

#### 7b `lib/lvol: pass zero_on_alloc to the blobstore`

1. Append `bool zero_on_alloc;` to `struct spdk_lvs_opts` (92 → 93; update `include/spdk/lvol.h:76` and `lib/lvol/lvol.c:654`). Default false in `spdk_lvs_opts_init`; `SET_FIELD` in `lvs_opts_copy`.
2. `setup_lvs_opts` (which reads the validated copy since patch 6): `bs_opts->zero_on_alloc = o->zero_on_alloc;`.
3. `lvs_load` (`lvol.c:420-473`): after `lvs_bs_opts_init(&bs_opts)`, also copy `bs_opts.zero_on_alloc = lvs_opts.zero_on_alloc;`, next to the esnap fields (`:466-470`).
4. `spdk_lvs_grow` (offline grow, `lvol.c:1765-1801`) takes no lvs options, and no module calls it. Leave it, and note this in the commit message.
5. **Unit tests** (lvol_ut):
   - init passes the flag: `dev.bs->bs_opts.zero_on_alloc` (copy `lvs_init_opts_success`, `lvol_ut.c:752-777`);
   - load passes it: extend the `spdk_bs_load` stub (`lvol_ut.c:167-179`) to record the opts it got.

#### 7c `bdev/lvol: add bdev_lvol_set_options with zero_on_allocate`

1. **Module options.** In `vbdev_lvol.c`:
   - add `struct vbdev_lvol_opts { bool zero_on_allocate; }` and `static struct vbdev_lvol_opts g_vbdev_lvol_opts = { .zero_on_allocate = false };`, with `vbdev_lvol_get_opts()` and `vbdev_lvol_set_opts()` (declared in `vbdev_lvol.h`);
   - **never reset it in `vbdev_lvs_init`**: that runs at framework init, after startup RPCs.
2. **Refuse changes once a store exists or is on its way.**
   - Keep a counter `g_lvs_inflight` of lvstore creates and loads in progress: increment in `vbdev_lvs_create_ext` and `_vbdev_lvs_examine`; decrement in their completion paths, every exit included.
   - `vbdev_lvol_set_opts` returns -EBUSY if the new value differs from the current one and `!TAILQ_EMPTY(&g_spdk_lvol_pairs) || g_lvs_inflight != 0`. Setting the same value always succeeds.
3. **Apply the option.**
   - `vbdev_lvs_create_ext`: `opts.zero_on_alloc = g_vbdev_lvol_opts.zero_on_allocate;` before `spdk_lvs_init` (`vbdev_lvol.c:290`);
   - `vbdev_lvs_load` (`:1767-1775`): `lvs_opts.zero_on_alloc = g_vbdev_lvol_opts.zero_on_allocate;`;
   - patch 14's load RPC goes through the same action.
4. **The RPC** `bdev_lvol_set_options`, in `vbdev_lvol_rpc.c`:
   - registered `SPDK_RPC_STARTUP | SPDK_RPC_RUNTIME` (2.7);
   - param `zero_on_allocate` (boolean, optional); a missing param keeps the current value;
   - answers `true`, or an error with the errno from `vbdev_lvol_set_opts`;
   - schema entry next to the other `bdev_lvol_*` methods;
   - CLI subparser `bdev_lvol_set_options` in `python/spdk/cli/lvol.py` with `--zero-on-allocate/--no-zero-on-allocate` (`BooleanOptionalAction`, `dest='zero_on_allocate'`);
   - a section with `example_request` in `doc/jsonrpc.md.jinja2`.
5. **save_config.**
   - Add `.config_json = vbdev_lvol_config_json` to `g_lvol_if` (`vbdev_lvol.c:30-39`). It writes `{"method": "bdev_lvol_set_options", "params": {"zero_on_allocate": <value>}}`, following `raid_bdev_config_json` (`module/bdev/raid/bdev_raid.c:1450-1495`).
   - Leave the existing empty per-bdev `vbdev_lvol_write_config_json` (`:828-832`) alone.
   - Replay works because of the startup pass (2.7).
6. **Docs.**
   - In `doc/lvol.md`: what zero-on-allocate does, that thick lvols are not zeroed, the cost (one Write Zeroes per new cluster, serialized with the allocation), and that the base must support native Write Zeroes or it is emulated with zero writes (R1 P1.5);
   - a `changelog.d/` fragment (pattern: `changelog.d/<component>/<name>.md`).
7. **Unit tests** (vbdev_lvol_ut):
   - `ut_lvol_set_opts`: a change is refused with a store present, and with a create in flight; the same value is accepted;
   - create and load pass the flag: capture it in the `spdk_lvs_load_ext` stub (`vbdev_lvol_ut.c:401-406`) and the `spdk_lvs_init` stub (`:471-...`).
8. **VM:** F1 and F11 turn green (F11 is written in this patch's commit).

**Done when:** the unit tests are green (blob_ut in all configs), F1 and F11 pass, and every earlier green test is still green.

### 6.9 Patch 8: a full store answers Capacity Exceeded (new; always on)

- **Commit:** `bdev/lvol: complete ENOSPC as NVMe Capacity Exceeded`.
- **Change.** In `lvol_op_comp` (`module/bdev/lvol/vbdev_lvol.c:862-877`), before the generic branch:
  ```c
  if (bserrno == -ENOSPC) {
          spdk_bdev_io_complete_nvme_status(bdev_io, 0, SPDK_NVME_SCT_GENERIC,
                                            SPDK_NVME_SC_CAPACITY_EXCEEDED);
          return;
  }
  ```
  Precedent: `module/bdev/kvmalloc/bdev_kvmalloc.c:194-196`.
- **Sources of -ENOSPC** on writes and Write Zeroes:
  - no free cluster (`bs_allocate_cluster`, `blobstore.c:184-188`);
  - no free md page for a new extent page (`:197-204`);
  - since patch 4, no free md page for the md chain;
  - since patch 2, no md page for an extent page claimed on the md thread.

  The status cannot tell "grow will help" (clusters) from "grow will not help" (md pages). Patch 10's counters let the agent tell them apart.
- **Propagation** (R1 P2.3):
  - for writes split at cluster boundaries, the bdev layer copies a failed child's NVMe status to the parent (`lib/bdev/bdev.c:3615-3621`);
  - the NVMe-oF target returns the stored SCT/SC (`lib/nvmf/ctrlr_bdev.c:95-100`);
  - DNR cannot be set from a bdev, so Linux retries 5 times, then returns ENOSPC;
  - SPDK's own NVMe initiator does not retry it.
- **Side effect, document it** (`doc/lvol.md` + changelog fragment): SCSI users (iSCSI, vhost-scsi) of a full store now see CHECK CONDITION / MEDIUM ERROR (`lib/bdev/scsi_nvme.c:39`) instead of ABORTED COMMAND (`bdev.c:8249-8254`). Not changed (dnv uses NVMe-oF).
- **Unit tests** (vbdev_lvol_ut):
  - add a mock `spdk_bdev_io_complete_nvme_status` that sets `bdev_io->internal.status = SPDK_BDEV_IO_STATUS_NVME_ERROR` and the `internal.error.nvme` sct/sc (the test does not link without it);
  - add a knob `g_blob_io_rc` to the `spdk_blob_io_writev_ext` / `spdk_blob_io_write_zeroes` stubs (`vbdev_lvol_ut.c:721-757`), which today always succeed;
  - `ut_lvol_io_enospc`: a write and a Write Zeroes with -ENOSPC give NVME_ERROR with sct 0 / sc 0x81; -EIO gives FAILED; -ENOMEM gives NOMEM. Copy `ut_lvol_read_write` (`:1732-1765`).
- **VM:** F6 turns green, and F7's trigger write now fails with ENOSPC at the host.

### 6.10 Patch 9: growth reserve and the reported growth limit (new; reserve opt-in, fix always on; Q25)

Two commits.

#### 9a `lib/blob: report the real growth limit` (always on)

- **Why** (R1 P4.3): `spdk_bs_get_max_growable_size` (`blobstore.c:6188-6204`) computes the gap from `md_len` only. The grow paths use the gap actually on disk (`:9926`, `:10066`). For ratios below 100 the report is too low; for example, a 1 TiB store with 4 MiB clusters at ratio 10 reports about 128 GiB instead of about 1.125 TiB.
- **Change:**
  1. Add `uint32_t max_used_cluster_mask_len;` (in md pages) to `struct spdk_blob_store`, and set it in three places:
     - `spdk_bs_init`, from the computed gap (`:5722-5731`);
     - `bs_parse_super` (`:5015-5049`), as `super->used_blobid_mask_start - super->used_cluster_mask_start`;
     - wherever the offline grow re-parses the super block (`bs_load_grow_continue`, `:9815-9856`).
  2. `spdk_bs_get_max_growable_size` returns `((uint64_t)bs->max_used_cluster_mask_len * spdk_bs_get_page_size(bs) - sizeof(struct spdk_bs_md_mask)) * 8 * bs->cluster_sz`. The 8 is bits per byte, and the result is bytes.
- **Unit test:** init with a small `num_md_pages` (the ratio-10 case) and enough clusters that the cluster-based gap is bigger. Assert the getter equals N_max(gap) × cluster size, and that `spdk_bs_grow_live` up to that limit succeeds and one cluster beyond it fails with -ENOSPC.
  - Template: `bs_grow_live_no_space` (`blob_ut.c:3203-3291`), which provokes -ENOSPC with `spdk_bs_get_max_growable_size(bs) + spdk_bs_get_cluster_size(bs)`. The template passes on stock; the new test (a small ratio, where the getter must equal the real limit) is red on stock.
  - Use `opts.clear_method = BS_CLEAR_WITH_NONE`, and grow only `dev->blockcnt`: the fake device buffer is 64 MiB, and nothing may write beyond it (R4 C3).

#### 9b `lib/blob, lib/lvol, bdev/lvol: optional growth reserve at lvstore creation` (opt-in)

1. **Blob option.** Append `uint64_t max_growable_clusters;` to `struct spdk_bs_opts` (96 → 104; both asserts; default 0; `SET_FIELD`).
   - In `spdk_bs_init` (`:5722-5731`), take G(max_growable_clusters) into the `spdk_max` that sizes the gap.
   - Validate: `max_growable_clusters <= UINT32_MAX` (the bit pool takes a `uint32_t`), else -EINVAL.
   - A value below the current cluster count has no effect.
   - The existing check that the md area fits (`:5753-5764`, -ENOMEM) also catches a reserve that does not fit; keep its errno and document it.
2. **lvs option.** Append `uint64_t max_growable_size;` (bytes) to `struct spdk_lvs_opts` (93 → 101; both asserts; default 0; `SET_FIELD`).
   - `setup_lvs_opts`: `bs_opts->max_growable_clusters = spdk_divide_round_up(o->max_growable_size, o->cluster_sz);`.
   - In `spdk_lvs_init`, reject a value whose cluster count does not fit in 32 bits (-EINVAL).
3. **vbdev.** `vbdev_lvs_create_ext` gets a new parameter `uint64_t max_growable_size`. It is declared in `vbdev_lvol.h:34-36`; update its callers `vbdev_lvol.c:307` (`vbdev_lvs_create`, which passes 0) and `vbdev_lvol_rpc.c:100`, and the unit-test stubs that need it.
4. **RPC.**
   - Add the param `max_growable_size` (uint64, bytes, optional, default 0) to `bdev_lvol_create_lvstore` in `schema/schema.yaml` (`:4424-4450`), and pass `req.max_growable_size`;
   - CLI: `--max-growable-size` (`type=int`, `dest='max_growable_size'`);
   - doc: the parameter, plus a fix of the growth note in `doc/jsonrpc.md.jinja2` (`:7633-7648`), which says growth needs a higher ratio, and of the same statement in the `bdev_lvol_grow_lvstore` description in `schema/schema.yaml` (`:4487-4492`).
5. **Metadata pages keep the stock rule** (Q25): ratio × size at creation. A store created at 1/8 of its final size with ratio 10 has md pages for about six fully allocated blobs at the final size. Running out is a visible ENOSPC since patches 4 and 8, and the counters of patch 10 let the agent watch it. Say so in `doc/lvol.md`.
6. **Unit tests:**
   - blob_ut: init with `max_growable_clusters = 40000` and fewer clusters; grow live past 32,728 clusters and succeed; the getter reports N_max(G(40000)) × cluster size;
   - lvol_ut: bytes become clusters (round up), and an out-of-range value is rejected;
   - vbdev_lvol_ut: create passes the value.
7. **VM:** F5 turns green.

### 6.11 Patch 10: md page counters and the 32-bit md page count (new; always on)

Two commits.

#### 10a `lib/lvol: compute the md page count in 64 bits`

- **Why** (R1 P8(b)):
  - `setup_lvs_opts` computes `num_md_pages = (ratio * total_clusters) / 100` in 32-bit arithmetic (`lvol.c:670`). It wraps silently: for example, above 5.12 TiB of 1 MiB clusters at ratio 800;
  - `total_clusters` itself is truncated from 64 to 32 bits at `:709`.
- **Change:** in `spdk_lvs_init`, compute both in `uint64_t`. Return -EINVAL, with an error log, before `setup_lvs_opts` (which returns void) in two cases:
  - total clusters exceed `UINT32_MAX`;
  - the md page count is `>= UINT32_MAX`. `UINT32_MAX` is the "default" sentinel `SPDK_BLOB_OPTS_NUM_MD_PAGES` (`blobstore.h:25`), so it is excluded too.

  Pass the checked values into `setup_lvs_opts`.
- **Unit test** (lvol_ut): copy `lvs_init_opts_success`, set `dev.bs_dev.blockcnt` large (the stub does no IO), set ratio 800 with 6,000,000 clusters, and expect the correct 48,000,000 pages. With ratio 100 and 2^32+ clusters, expect -EINVAL. Stock gives the wrapped value 5,050,327 (red).

#### 10b `lib/blob, bdev/lvol: report total and used md pages`

- **Blob API**, declared in `include/spdk/blob.h` and exported in `lib/blob/spdk_blob.map`:
  - `uint64_t spdk_bs_total_md_page_count(struct spdk_blob_store *bs)` returns `bs->md_len`;
  - `uint64_t spdk_bs_used_md_page_count(struct spdk_blob_store *bs)` is `spdk_bit_array_count_set(bs->used_md_pages)` under `spdk_spin_lock(&bs->used_lock)`. A popcount over 64-bit words is cheap (`lib/util/bit_array.c:264-280`).
- **RPC output.** `rpc_dump_lvol_store_info` (`vbdev_lvol_rpc.c:802-823`) adds `total_md_pages` and `used_md_pages`. The schema has no result section for `bdev_lvol_get_lvstores`, so no schema change is needed; extend its doc example (`doc/jsonrpc.md.jinja2:7719-7737`).
- **Unit tests** (blob_ut):
  - the used count grows by 1 per blob created and by 1 per new extent page;
  - it shrinks on blob delete;
  - total equals `num_md_pages`.

  vbdev_lvol_ut does not cover the RPC file; F12 checks the output in the VM.
- **VM:** F12 (inside F7) passes.

### 6.12 Patch 11: abandon mode (new; opt-in on unload, automatic after a failed load or unload; Q27)

An abandoned store writes **nothing** more to its base:
- close skips the md save;
- unload skips the masks and the clean flag;
- every further write the blobstore would send fails with -EIO, host writes included.

A deposed primary needs this even before its fence takes effect. Three commits.

#### 11a `lib/blob: add spdk_bs_set_abandoned()`

1. Add `bool abandoned;` to `struct spdk_blob_store`. Declare and export (`spdk_blob.map`) `void spdk_bs_set_abandoned(struct spdk_blob_store *bs);` and `bool spdk_bs_is_abandoned(struct spdk_blob_store *bs);`.
   - It is called on the md thread.
   - IO threads read the flag without a lock. A plain bool is a benign race: a write already submitted to the device is not recalled, and new writes see the flag within a poll. Say so in the header.
2. **Close.** In `spdk_blob_close` (v26.09 `blobstore.c:9283-9315`), if `blob->bs->abandoned` **and no persist is in flight** (`TAILQ_EMPTY(&blob->persists_to_complete)`), skip `blob_persist` and call `blob_close_cpl(seq, blob, 0)` directly. Otherwise, queue as stock does: the queued persist fails with -EIO at the write guard (item 4), and close then frees the blob under patch 4's rule. Freeing the blob under a persist in flight would be a use-after-free. For an esnap clone, apply the same test in `blob_close_esnap_done` after the channels are destroyed. On the shortcut, the blob is freed and the close returns 0.
3. **Unload.** In `spdk_bs_unload` (`:5994-6064`), after the esnap deferral (`:6006-6024`) and the open-blobs check (`:6026-6030`, which still returns -EBUSY), if `bs->abandoned`:
   1. fill `bs->unload_cpl` with a BS_BASIC completion for `cb_fn/cb_arg`;
   2. set `bs->unload_err = 0`;
   3. call `bs_free(bs)`.

   That mirrors `bs_unload_finish` (`:5886-5914`). There is no super read, no masks and no clean=1, and the callback still runs only after every channel is released and the descriptor is closed (R2 1.3).
4. **The write guard.** In `lib/blob/request.c`, each of the seven write helpers completes with -EIO **without submitting** when `set->channel->bs->abandoned` is set. They are, at v26.09 lines:
   - `bs_sequence_write_dev` 178, `bs_sequence_writev_dev` 240, `bs_sequence_write_zeroes_dev` 264, `bs_sequence_copy_dev` 282;
   - `bs_batch_write_dev` 406, `bs_batch_unmap_dev` 420, `bs_batch_write_zeroes_dev` 435.

   How to complete:
   - Do the helper's bookkeeping exactly as before, then call the completion the device would have called, synchronously: `set->cb_args.cb_fn(set->cb_args.channel, set->cb_args.cb_arg, -EIO)`. Batch helpers increment `outstanding_ops` first. That is what blob_bdev already does on a synchronous submit error (`module/blob/bdev/blob_bdev.c:119-121`), so the callers already cope with synchronous completion.
   - Every write the blobstore sends to its own base goes through these seven. The only direct `dev->write` in `blobstore.c` is the shallow copy to a different device (`:7444`); leave it.
   - Check that the channel struct gives you `bs` (`struct spdk_bs_channel` has a `bs` field).
5. **Unit tests** (blob_ut):
   - `bs_abandon_no_writes`:
     1. a store on a healthy device, a blob made dirty with `spdk_blob_resize`;
     2. `spdk_bs_set_abandoned`;
     3. close returns 0 and `g_dev_write_bytes` is unchanged;
     4. a write through an open blob's channel fails with -EIO, with no write bytes;
     5. `spdk_bs_unload` returns 0, with `g_dev_read_bytes` and `g_dev_write_bytes` unchanged;
     6. a later `ut_bs_dirty_load` shows the store dirty, so recovery runs.
   - `bs_abandon_unload_busy`: with a blob still open, unload of an abandoned store still returns -EBUSY.

#### 11b `lib/lvol: abandon on failed loads, and spdk_lvs_set_abandoned()`

1. Add `void spdk_lvs_set_abandoned(struct spdk_lvol_store *lvs)` (calls `spdk_bs_set_abandoned(lvs->blobstore)`), exported in `spdk_lvol.map`.
2. **G1.** Every load-failure path in `lib/lvol/lvol.c` that unloads a blobstore this process just loaded must abandon it first: `spdk_bs_set_abandoned(bs)` before `spdk_bs_unload`. They are, at v26.09 lines 221, 300, 317, 334 and 387. One of them follows the name collision `-EEXIST` at `:363-369`, through `close_super_blob_with_error_cb` (`:308-318`). Then a failed takeover never writes clean=1 to a store it does not own.
3. **Unit tests** (lvol_ut):
   - stub `spdk_bs_set_abandoned`, recording that it was called;
   - copy `test_lvs_load` (`lvol_ut.c:1212-1309`), which shows how each load failure is injected (`dev.load_status`, `get_super_status`, `open_status`, `close_status`), and assert that every failure path abandoned before unloading.

#### 11c `bdev/lvol: vbdev_lvs_unload_ext() with abandon`

1. Add `void vbdev_lvs_unload_ext(struct spdk_lvol_store *lvs, bool abandon, spdk_lvs_op_complete cb_fn, void *cb_arg)` (declared in `vbdev_lvol.h`). With `abandon`, it calls `spdk_lvs_set_abandoned(lvs)` first. Then it calls `_vbdev_lvs_remove(lvs, cb_fn, cb_arg, false)`. `vbdev_lvs_unload` becomes `vbdev_lvs_unload_ext(lvs, false, ...)`.
2. **G1 in examine.** `_vbdev_lvs_examine_cb`'s two failure unloads abandon first: the claim failure at `vbdev_lvol.c:1686-1691` and the `lvs_bdev` calloc failure at `:1694-1699`.
3. Hot-remove (`vbdev_lvs_hotremove_cb`) stays a normal unload: a planned removal wants the clean writes, and on a dead base they fail with -EIO, which unload tolerates. A deposed node runs the abandon unload (patch 14's RPC) before deleting its base.
4. **Unit tests** (vbdev_lvol_ut): stub `spdk_lvs_set_abandoned`; unload with abandon calls it; examine with a claim failure calls it before `spdk_lvs_unload`.
5. **VM:** F8 turns green.

### 6.13 Patch 12: tolerant close and consistent unload error paths (new; always on; Q26)

Three commits.

#### 12a `lib/lvol: a failed blob close still closes the lvol (except on -ENOMEM)`

- **Why** (R2 2.1-2.4):
  - `spdk_blob_close` frees the blob on every error except -ENOMEM; patch 4 made that rule explicit;
  - but `lvol_close_blob_cb` (`lib/lvol/lvol.c:983-1002`) keeps `ref_count` and `lvol->blob` on **any** error;
  - so the lvol stays "open", pointing at freed memory: a retried close, or `bdev_lvol_get_lvols` (its `rpc_dump_lvols`, `vbdev_lvol_rpc.c:905-917`), reads freed memory, and the store can never unload.
- **Change** (`lvol_close_blob_cb`):
  ```c
  if (lvolerrno == -ENOMEM) {
          SPDK_ERRLOG("lvol %s: blob close failed with -ENOMEM; still open\n", lvol->unique_id);
          goto end;                 /* blob still open in the blobstore; a retry is legal */
  }
  if (lvolerrno != 0) {
          SPDK_ERRLOG("lvol %s: blob close failed (%d); the lvol is closed anyway\n",
                      lvol->unique_id, lvolerrno);
  }
  lvol->ref_count--;
  lvol->blob = NULL;
  ```
  Keep `action_in_progress = false;` and pass `lvolerrno` to the caller unchanged: an honest error, with the lvol closed.
- **Unit tests** (lvol_ut). The existing `lvol_close` (`lvol_ut.c:1029-1085`) encodes today's behavior and must change: after its "close fails with -1" step, the lvol is closed, so its retry must now expect -EINVAL. Careful: the next line of that test is `lvol->blob->close_status = 0;` (`lvol_ut.c:1075`), and after 12a `lvol->blob` is NULL there, so save the blob pointer before the failing close. Add:
  - an -ENOMEM case where the retry succeeds;
  - "store with one lvol, close fails with -EIO, then `spdk_lvs_unload` returns 0".

  The lvol_ut blob stub already decrements on error (`:421-427`), which matches the blobstore.

#### 12b `lib/lvol: spdk_lvs_unload always calls back, and never orphans the blobstore`

- **Why** (R2 2.5):
  - `spdk_lvs_unload` (`lvol.c:869-913`) frees the lvols and the lvs before it knows the blobstore's result;
  - when `spdk_bs_unload` fails with anything but -EIO, the blobstore stays allocated, still holding the base's descriptor and claim, and nothing is left to retry with;
  - the -ENOMEM exit (`:899-903`) never calls back;
  - the -EBUSY exit calls back, but the caller then frees its own state while the store stays loaded.
- **The new contract.** Document it in `include/spdk/lvol.h`:
  - `cb_fn` is called exactly once, for every exit. For `lvs == NULL` it is also called with -ENODEV, if `cb_fn` is not NULL;
  - `cb_fn(0)`: unloaded and released; the clean state was written, or the store was abandoned on request;
  - `cb_fn(-EIO)`: unloaded and released, but the clean state was not written (the base failed, or the fallback below had to abandon);
  - `cb_fn(-EBUSY)` or `cb_fn(-ENOMEM)`: **refused before the store was touched**. The store is still loaded, so retry later. At the vbdev level its lvol bdevs may already be unregistered, so it is loaded but not serving;
  - the return value stays as today for compatibility (0, or the same negative errno that went to `cb_fn`). Callers must rely on `cb_fn` only.
- **Change:**
  1. Allocate `lvs_req` **before** freeing anything. On failure, call `cb_fn(cb_arg, -ENOMEM)` and return -ENOMEM.
  2. Keep the existing -EBUSY pre-check (open lvols, actions in progress), which calls back with -EBUSY.
  3. Store the `struct spdk_blob_store *bs` in `lvs_req`, then free the lvols and lvs as today, and call `spdk_bs_unload(bs, _lvs_unload_cb, lvs_req)`.
  4. In `_lvs_unload_cb`:
     - `0` or `-EIO`: done; report as is;
     - `-EBUSY` (a blobstore operation still holds a blob open, e.g. a snapshot in flight; `blobstore.c:6026-6030`): retry `spdk_bs_unload(bs, ...)` after 10 ms with a one-shot poller, as often as needed, logging once per second. Such an operation always ends, unless the base hangs, which nothing here can fix. This retry is an addition to Q26, which said "retried in abandon mode": an abandoned unload still answers -EBUSY while a blob is open (11a), so waiting is the only safe answer to -EBUSY. Say so in the commit message;
     - any other error (the blobstore is still allocated, per its contract at `include/spdk/blob.h:406`): `spdk_bs_set_abandoned(bs)` and call `spdk_bs_unload(bs, ...)` again. When that completes, report -EIO.
- **Unit tests** (lvol_ut; extend the `spdk_bs_unload` stub, `lvol_ut.c:371-375`, with a queue of results):
  - a calloc failure refuses and keeps the lvs (`MOCK_SET(calloc, NULL)` on the right call);
  - a blobstore unload error -EINVAL leads to abandon and a second unload, and reports -EIO;
  - -EBUSY is retried after the poller fires (advance virtual time with `spdk_delay_us`, then poll);
  - 0 and -EIO are passed through.

#### 12c `bdev/lvol: tolerate failed lvol closes and refused unloads`

1. `_vbdev_lvol_unregister_cb` (`vbdev_lvol.c:599-612`): at the top, **always** set `lvol_bdev->lvol->bdev = NULL`, before any `spdk_bdev_destruct_done()`. The bdev is about to be freed (`:611`) whatever the close result, and nothing else ever clears that pointer. Never touch the lvol in `_vbdev_lvol_unregister_unload_lvs` (`:583-597`): `spdk_lvs_unload` has freed it.

   After a close that failed with -ENOMEM, the lvol stays open (12a) and now has no bdev. Without more work, `_vbdev_lvs_remove_bdev_unregistered_cb` (`:421-433`) never sees every lvol closed, so the unload never runs, never calls back, and leaves `removal_in_progress` set. So in that callback, when not every lvol is closed, retry `spdk_lvol_close` after 10 ms (a one-shot poller; at most one pending retry per store) for each lvol with `ref_count > 0`, `bdev == NULL` and `!action_in_progress`, with the same callback.
2. `_vbdev_lvol_destroy_cb` (`:631-647`): if `bdeverrno < 0` but `lvol->ref_count == 0`, log it and continue with `spdk_lvol_destroy`. Its blob delete may then fail on a dead base, and `lvol_delete_blob_cb` already forces the removal (`lvol.c:1020-1021`). Note in the commit message that `bdev_lvol_delete` on a failing base therefore ends in a forced removal of the lvol. That is a consequence the user did not discuss. Today the same call reads freed memory.
3. `_vbdev_lvs_remove` (`:436-487`): in the loop over lvols, skip lvols with `ref_count == 0`. They are closed already; today a closed lvol with a stale `bdev` pointer gets `spdk_bdev_unregister` on freed memory (`:480-486`).
4. `_vbdev_lvs_remove_cb` (`:358-375`): if `lvserrno == -EBUSY || lvserrno == -ENOMEM`, the store is still loaded:
   - clear `lvs_bdev->removal_in_progress` and `lvs_bdev->req`;
   - report the error to `req->cb_fn`;
   - free `req`;
   - **do not** remove or free `lvs_bdev`.

   Otherwise, behave as today.
5. Hot-remove (`vbdev_lvs_hotremove_cb`, `:143-154`) passes a completion instead of NULL. If the unload was refused (-EBUSY or -ENOMEM), retry after 10 ms with a poller until the store is gone: the base is going away and must be released.
6. **The other callers of `spdk_lvs_unload` in `vbdev_lvol.c`** treat every result as "unloaded" today. Under the new contract each must handle a refusal (-EBUSY or -ENOMEM: the store is still loaded) by retrying after 10 ms with a poller, instead of freeing its state:
   - `_vbdev_lvol_unregister_unload_lvs` (shutdown, `:583-597`);
   - `vbdev_lvs_fini_start_unload_cb` (module fini, `:1517-1530`);
   - `_vbdev_lvs_examine_failed` (examine failure, `:1570-1575`).

   Only the unload RPC (patch 14d) reports a refusal to its caller.
7. **A store being removed has a freed `lvs`.** lib/lvol frees the lvs before the blobstore unload completes (`lvol.c:909-910`), and 12b's retry stretches that window from one IO to seconds. Yet `rpc_bdev_lvol_get_lvstores` (`vbdev_lvol_rpc.c:864-866`, then `:808-820`) and the lookups `vbdev_get_lvol_store_by_uuid` / `_by_name` (`vbdev_lvol.c:533-573`) walk every `lvs_bdev`, removals included. Make them skip entries with `removal_in_progress`. A refused unload clears the flag (item 4), so such a store shows again.
8. **Create claim failure** (`_vbdev_lvs_create_cb`, `:170-210`, R2 4.3). When `spdk_bs_bdev_claim` fails, or the `lvs_bdev` calloc fails:
   - do not call `bs_dev->destroy()` under a live store;
   - call `spdk_lvs_unload(lvs, <cb>, req)`, a normal unload: this process created the store. The callback then reports the original error with `req->cb_fn(req->cb_arg, NULL, err)` and frees `req`.
9. **Unit tests** (vbdev_lvol_ut):
   - give the `spdk_lvol_close` stub (`:638-645`) a `g_lvol_close_rc`;
   - relax the `spdk_bdev_destruct_done` stub's `CU_ASSERT(bdeverrno == 0)` (`:147-152`);
   - new: store plus lvol, the close returns -EIO, then `vbdev_lvs_hotremove_cb(&g_bdev)`; expect `g_lvol_store == NULL` and `TAILQ_EMPTY(&g_spdk_lvol_pairs)` (as `ut_lvol_hotremove` checks, `:1206-1209`);
   - new: a refused unload (-EBUSY) keeps `lvs_bdev` and clears `removal_in_progress`;
   - new: create with a claim failure calls `spdk_lvs_unload` and never `bs_dev->destroy` while the store lives;
   - new: a close that fails with -ENOMEM during unload is retried until the store unloads;
   - new: `bdev_lvol_get_lvstores` and the lookups skip a store whose removal is in progress.
10. **VM:** F4 turns green (both cases).

### 6.14 Patch 13: Gerrit 29523 PS2, strict checks during unclean recovery (always on; Q15)

- **What** (R3 1.4):
  - recovery checks descriptor lengths and counts each cluster once;
  - it fails the load with -EILSEQ when a page of a live chain is invalid, belongs to another blob, has the wrong sequence number or points outside the md region;
  - it fails on data claiming md clusters;
  - it marks the super block dirty before rewriting masks when recovery starts from a clean super block;
  - it handles more failures, and frees buffers on every path;
  - about 140 lines plus 420 lines of tests.
- **Behavior change for dnv:** a takeover whose metadata is damaged now fails loudly instead of quietly losing a volume's mappings.
- **Do:** `git am -3 $PROTO/research/upstream/29523-ps2.patch`. It applied cleanly to v26.09 after 29522, but here it comes after patches 2-12, which changed other parts of `blobstore.c`:
  - patch 9 touches `bs_parse_super` and `bs_load_grow_continue`;
  - patch 11 touches `spdk_bs_unload`;
  - 29523 touches the `bs_load_*` recovery functions.

  Resolve mechanical conflicts by keeping both sides. Stop and ask (0.3) if a conflict needs a design decision. Keep the original author and message. If you had to resolve conflicts, add a note at the end of the message: "Conflicts resolved against the dnv patch series: <files>".
- **VM:** F13 `sanity` stays green; the optional `bad_chain_page` case turns green.

### 6.15 Patch 14: load and unload RPCs, force_recover, and the hot-remove-during-load fix (new; Q28, Q29)

Four commits.

#### 14a `lib/lvol: add force_recover to spdk_lvs_opts`

- Append `bool force_recover;` to `struct spdk_lvs_opts` (101 → 102; both asserts; default false; `SET_FIELD`).
- In `lvs_load`, set `bs_opts.force_recover = lvs_opts.force_recover;`. The blobstore option already exists (`include/spdk/blob.h:307`) and forces recovery at `blobstore.c:5074`.
- **Unit test** (lvol_ut): the load stub sees the flag.

#### 14b `bdev/lvol: track loads in progress; a base removed during a load is unloaded` (always on)

- **Why** (R2 4.5 item 4, and the plan's review):
  - A remove during a load arrives in one of two windows.
  - **While lib/lvol loads**, before `_vbdev_lvs_examine_cb` runs, `vbdev_lvs_hotremove_cb` finds no `lvs_bdev`, so the event is dropped. The load completes, and the base's removal waits for ever.
  - **While the lvols open**, `_vbdev_lvs_examine_cb` has already inserted `lvs_bdev` (`vbdev_lvol.c:1705`) before opening the lvols (`:1720`). So the hot-remove finds the store and runs a normal unload. `spdk_lvol_open` sets no `action_in_progress`, and an lvol still opening has `ref_count == 0` (`lvol.c:144-180`). So `spdk_lvs_unload`'s pre-check passes, and it frees lvols whose opens are in flight, and `lvol_open_cb` and `_vbdev_lvs_examine_finish` then touch freed memory.
- **Change:**
  1. Add a module list of loads in progress, e.g. `struct vbdev_lvs_load { struct spdk_bdev *bdev; bool remove_pending; TAILQ_ENTRY(...) link; }`.
     - `_vbdev_lvs_examine` inserts an entry for its bdev, so examine and the RPC both get one.
     - The entry lives until the whole load ends, **lvol opens included**, and is removed in `_vbdev_lvs_examine_done` on every path.
  2. `vbdev_lvs_hotremove_cb(bdev)` checks the loads-in-progress list **first**. If the bdev has a load in progress, it only sets `remove_pending = true` and returns, even when an `lvs_bdev` for the bdev already exists. Only when no load is in progress does it unload as before.
  3. In `_vbdev_lvs_examine_cb`, after a successful lib/lvol load and **before** the claim: if `remove_pending`, abandon the store (`spdk_lvs_set_abandoned`), `spdk_lvs_unload` it, and finish the load with -ENODEV from that unload's completion.
  4. In `_vbdev_lvs_examine_finish`, once the last lvol open completed: if `remove_pending`, unload the whole store with abandon (`vbdev_lvs_unload_ext(lvs, true, cb, ...)`), and finish the load (and answer the RPC) with -ENODEV from that unload's completion.
  5. `vbdev_lvs_examine_disk` skips a bdev that already has a load in progress, so two loads never write before claiming (R2 4.5 item 3). It calls `spdk_bdev_module_examine_done` and returns.
- **Unit tests** (vbdev_lvol_ut):
  - examine, then hot-remove the base before the load stub completes: the load ends with -ENODEV, the store is unloaded with abandon, and no `lvs_bdev` remains;
  - examine, let the load complete, then hot-remove while the lvol opens are still pending (defer the `spdk_lvol_open` stub's completion): nothing is freed while the opens run; once they finish, the store is unloaded with abandon and the load ends with -ENODEV;
  - a second examine of the same bdev during a load is skipped.

  Copy `ut_lvol_examine_disk` (`:1258-1324`) and make the `lvs_load` stub's completion controllable: defer it until the test releases it.
- **VM:** F9 turns green.

#### 14c `bdev/lvol: add bdev_lvol_load_lvstore`

1. **Function.** `int vbdev_lvs_load_bdev(const char *base_bdev_name, bool force_recover, <completion with lvs, found, opened, errno>, void *cb_arg)` in `vbdev_lvol.c`. (The name `vbdev_lvs_load` is taken by the examine action at `:1767`.) Checks, in order:
   1. auto-examine is off (`spdk_bdev_get_opts()` → `bdev_auto_examine == false`), else -EPERM with the message "bdev_lvol_load_lvstore requires auto examine to be disabled (bdev_set_options --no-auto-examine)";
   2. the bdev exists, else -ENODEV;
   3. the bdev has no md (`spdk_bdev_get_md_size(bdev) == 0`), else -EINVAL;
   4. no store is on it (walk `g_spdk_lvol_pairs` comparing `lvs_bdev->bdev`, stores being removed included), else -EEXIST;
   5. no load is in progress for it, else -EBUSY.

   Then it creates a `struct spdk_lvs_req` with its own `cb_fn`, and calls `_vbdev_lvs_examine(bdev, req, action)`. The action's signature is fixed, `(bs_dev, cb_fn, cb_arg)` (`vbdev_lvol.c:1728-1730`), so it cannot take the flag. Use two action functions: the existing `vbdev_lvs_load` and a new `vbdev_lvs_load_recover`, which also sets `lvs_opts.force_recover = true`. Both set `lvs_opts.zero_on_alloc` (patch 7). The RPC picks one.
2. **Never call `spdk_bdev_module_examine_done` on this path** (R2 4.5 item 1). The examine counter was not raised for it: a debug build asserts, and a release build wraps a `uint32_t`, which hangs every later bdev registration and shutdown. The RPC completion frees its req and reads the uuid and name from `req->lvol_store`.
3. **Report found versus opened.**
   - Record `lvols_found` (the lvol count before opening) in `_vbdev_lvs_examine_cb` before opening the lvols;
   - `_vbdev_lvs_examine_finish` (`:1577-1616`) keeps decrementing `lvol_count` on failures, as today, so at the end `lvols_opened` is the number with a bdev;
   - add fields to the internal `struct spdk_lvs_req` (`include/spdk_internal/lvolstore.h:23-28`) or to the RPC's context to carry both numbers.

   Examine's own behavior (always 0) is unchanged.
4. **RPC** `bdev_lvol_load_lvstore`:
   - registered `SPDK_RPC_RUNTIME`;
   - params `bdev_name` (string, required) and `force_recover` (boolean, optional, default false);
   - result object `{uuid, name, base_bdev, lvols_found, lvols_opened}`, with schema `class: bdev_lvol_load_lvstore_result` under `return_objects:` (2.7);
   - it answers only after the load and the lvol opens finish. Errors are JSON-RPC errors with the negative errno as the code and `spdk_strerror` text (2.7);
   - CLI: `bdev_lvol_load_lvstore <bdev_name> [--force-recover]`; doc section with `example_request`.
5. **Failure timing** (R2 4.5 item 6): some load failures answer before the base's descriptor is closed (`bs_load_ctx_fail` calls back before `bs_free`). A retry right after can get -EBUSY or -EPERM for a moment. Document this in the RPC doc; the agent retries. Do not interpose `bs_dev->destroy` for this prototype.
6. **Unit tests** (vbdev_lvol_ut):
   - copy `ut_lvol_examine_disk`, but assert the RPC callback's values (uuid, found, opened) and that `g_examine_done` stayed false. The `spdk_bdev_module_examine_done` stub fails fatally on a second call (`:823-827`);
   - the refusal cases;
   - `force_recover` reaches `spdk_lvs_load_ext`'s opts.

#### 14d `bdev/lvol: add bdev_lvol_unload_lvstore`

1. **RPC** `bdev_lvol_unload_lvstore`:
   - registered `SPDK_RPC_RUNTIME`;
   - params `uuid` or `lvs_name` (two optional params, exactly one given, as `bdev_lvol_delete_lvstore` does) and `abandon` (boolean, optional, default false);
   - looks the store up with `vbdev_get_lvol_store_by_uuid_xor_name` (`vbdev_lvol_rpc.c:33-61`), then calls `vbdev_lvs_unload_ext(lvs, abandon, cb, request)`;
   - answers `true` only from the completion, after the descriptor is closed and the claim released (R2 1.3), or an error: -EBUSY or -ENOMEM means "refused, the store is still loaded" (patch 12), and -ENODEV means "no such store", which is also what a second call gets;
   - CLI: `bdev_lvol_unload_lvstore [-u UUID] [-l LVS_NAME] [--abandon]`, two optional flags as for `bdev_lvol_delete_lvstore` (not a required mutually exclusive group, 2.7); doc section.
2. lvol bdevs that nvmf exports are hot-removed from their subsystems by the bdev layer's REMOVE events (`lib/bdev/bdev.c:8697-8707`). Nothing extra is needed. Document that hosts lose the namespace.
3. **Unit tests** (vbdev_lvol_ut): unload and unload with abandon call the right functions (stubs); a refused unload answers an error and leaves the store listed.
4. **VM:** F10 passes.

**Done when (patch 14):** the unit tests are green, F9 and F10 pass, and every earlier test is still green.

---

## 7. Recording progress and results

### 7.1 `$PROTO/PROGRESS.md`

Create it in phase 0 and keep it current. A new session must be able to resume from it alone. Layout:
```markdown
# Blobstore prototype: progress
Plan: blobstore/docs/blobstore_prototype_plan.md. VM: <user@host>. Last update: <date time>.

## Environment
<desktop packages installed; VM facts from 3.3 step 6; build tree states (DNV_SOURCE of SPDK_B/SPDK_C)>

## Phases
| Phase | Status | Commit(s) | Unit tests | VM tests | Notes |
|---|---|---|---|---|---|
| 0 baseline | done | v26.09 | 4/4 pass | lvol.sh pass, ... | |
| 1 reproducers | ... | <sha> | - | F1 red (reproduced), F2 ... | |
| 2 patch 1 (29522) | ... | | | | |
...

## Findings and deviations
<every place the code or a test disagreed with this plan, and what you did>

## Open questions for the user
```
Keep the raw outputs (CUnit summaries, test logs, `DNV-RESULT` lines, `bsinspect` output) in `$PROTO/results/<YYYYMMDD-HHMM>-<phase>-<what>/`.

### 7.2 Writing results into the investigation record

The record's rules are in `$INV/METHOD.md`, section "How to add to this record". You may **add results**; anything more needs the user (0.2 rule 7).

**Results that answer an item in `$INV/TO_MEASURE.md`.** Write the result into that item, with the date, the setup (VM, emulated devices, build flavor, SPDK commit) and the label **"VM-only, prototype"**. Items this plan answers fully or in part:

| Item | This plan's evidence |
|---|---|
| 2 | Teardown of a deposed primary under faults: F4 and F10 (abandon). Partial: no mirror, no gate |
| 3 | Unclean load time per store: M1. Partial: VM, emulated NVMe, one store at a time |
| 4 | Old bytes in a new cluster: F1 |
| 5 | Deallocate reads zeros, native Write Zeroes on every hop: F1, `wz_noop`, M3 on emulated NVMe. Emulated drives only |
| 6 | Write Zeroes time for 1 and 16 MiB: M3. VM-only |
| 14 | Snapshot race under random writes, debug build: F3 (stock and patched) |
| 16 | Crash inside an allocation with a second write in flight: F2 |
| 17 | First-write latency with zero-on-allocate: M2. VM-only |
| 19 | Base failure during a metadata change, then teardown: F4 |

**Results that contradict the record** (for example, a predicted defect that does not reproduce, or one that behaves differently): add a line to `$INV/CORRECTIONS.md` in its format, citing the result folder. Ask the user only if the contradiction changes the patch list (Q21).

**Results with no matching item** (F7, F8, F9 and others) stay in `PROGRESS.md` and `$PROTO/results/`. Adding new items to `TO_MEASURE.md` needs the user's go-ahead.

---

## 8. Phase 16: final regression, release build, measurements

### 8.1 Final regression

Superseded by README.md (this section describes the layout before the repackaging).

1. **Desktop:** the four unit-test binaries plus `./test/unit/unittest.sh`, on the final branch. All pass.
2. **VM, debug tree (`SPDK_B`) at the final commit:**
   - all of F0-F13;
   - `test/lvol/lvol.sh`;
   - `test/blobstore/blobstore_grow/blobstore_grow.sh` and `max_growable.sh`;
   - `NET_TYPE=virt test/nvmf/target/nvmf_lvs_grow.sh --transport=tcp`;
   - `test/lvol/esnap/esnap`.

   Compare against the phase-0 baseline: no new failures.
3. **VM, release tree (`SPDK_C`) at the final commit:** the same set. F3 runs 30 rounds here.
4. **Optional crash model** (Q18): with DN bases on the emulated NVMe disks (DN processes with `-A <bdf>`), run F2 with a hard reset of the guest instead of `kill -9`: `echo b > /proc/sysrq-trigger` while write B is pending (the user must allow sysrq in the guest). After reboot, start the DN, then the CN, and verify. A guest reset loses only the guest's memory: writes QEMU already completed are in the host and survive, whatever the QEMU cache mode. So this models a crash of the whole node with drives that have no volatile cache. It does not model a host power loss. Skip it if the user does not enable sysrq, and say why.

**Done when:** all pass, or each failure is explained and recorded.

### 8.2 Optional measurements (VM-only; Q11, Q19)

Label every number "VM-only, emulated devices, prototype".

- **M1, unclean load time.**
  - Base: a 1.2 TiB emulated NVMe disk, owned by a DN process (`-A <bdf>`). Measure **one size at a time**:
    - `bdev_split_create -s <size_MiB> Nvme0n1 1` gives one piece of that size (splits are all equal-sized, and 32 + 256 + 1024 GiB would not fit in 1.2 TiB anyway);
    - export the piece over NVMe/TCP, measure, then `bdev_split_delete Nvme0n1`.
  - Configurations: cluster {1, 4} MiB × ratio {10, 100} × size {32 GiB, 256 GiB, 1 TiB}, 12 in all.
  - For each:
    1. create the store from the CN;
    2. create one thin lvol and write 1 GiB of random 4 KiB blocks;
    3. `kill -9` the CN;
    4. restart it, attach the DN, and time `bdev_lvol_load_lvstore` from request to answer (wall clock).
  - Also time the same load done locally in the DN process, from the NVMe bdev directly.
  - Record md_len, the time, and the time per md page. The load reads every md page, used or not (R4, investigation B1/D1).
- **M2, first-write latency with zero-on-allocate.**
  - fio randwrite, 4 KiB, QD1 and QD32, from the kernel host on a fresh thin lvol: switch off vs on, for 1 and 4 MiB clusters, and for bases with native Write Zeroes (emulated NVMe through a DN) vs `aio --fallocate` vs aio without it (emulated zero writes).
  - Report the latency per first write and the throughput until the volume is fully allocated.
- **M3, Write Zeroes cost.** bdevperf needs `-t` and a bdev:
  ```bash
  build/examples/bdevperf -z -r /var/tmp/bp.sock -m 0x10 -s 1024 -q 1 -o <bytes> -w write_zeroes -t 30 &
  # create or attach the base bdev on /var/tmp/bp.sock (bdev_nvme_attach_controller, bdev_aio_create ...)
  examples/bdev/bdevperf/bdevperf.py -s /var/tmp/bp.sock -t 120 perform_tests
  ```
  Use sizes of 1, 4 and 16 MiB, on each kind of base: emulated NVMe directly, through NVMe/TCP, and aio with `--fallocate`. Instead of RPCs, a `--json` config file can name the bdev (R4 F4/F5).

Write the results into `TO_MEASURE.md` items 3, 6 and 17 (7.2), and into `PROGRESS.md`.

---

## Appendix A. Building a VM for this plan (only when the user asks)

Superseded by README.md (this section describes the layout before the repackaging).

The user's existing VMs:
- `<test-vm>` and its clones `<test-vm>-*`, under `qemu:///system`, network `default` (NAT);
- the base is i440fx, `<cpu mode='host-passthrough'/>`, 4 vCPUs, 8 GiB, an IDE qcow2 disk `/var/lib/libvirt/images/<test-vm>.qcow2`, and an e1000 NIC.

None has 16 GiB or emulated NVMe. libvirt 10.0 here has no NVMe disk bus (`virsh domcapabilities` lists only ide, fdc, scsi, virtio, usb and sata), so NVMe disks need `<qemu:commandline>`.

Recipe (verify each step; do it only with the user's go-ahead):
1. `virt-clone --original <test-vm> --name <test-vm>-spdk --auto-clone` (the base must be shut off).
2. `virsh setmaxmem <test-vm>-spdk 16G --config; virsh setmem <test-vm>-spdk 16G --config; virsh setvcpus <test-vm>-spdk 8 --config --maximum; virsh setvcpus <test-vm>-spdk 8 --config`.
3. Grow the root disk if needed: `qemu-img resize <qcow2> +60G`, then grow the filesystem in the guest. The three SPDK trees and test images need roughly 30-40 GB.
4. NVMe disks, as sparse raw files on the desktop:
   - `truncate -s 64G nvme-func.img` and `truncate -s 1200G nvme-meas.img`, in a directory libvirt's AppArmor profile allows;
   - add to the domain XML (root element `xmlns:qemu='http://libvirt.org/schemas/domain/qemu/1.0'`):
     ```xml
     <qemu:commandline>
       <qemu:arg value='-drive'/><qemu:arg value='file=/var/lib/libvirt/images/nvme-func.img,format=raw,if=none,id=nvm0,cache=none,discard=unmap'/>
       <qemu:arg value='-device'/><qemu:arg value='nvme,id=nvme0,serial=dnv0001'/>
       <qemu:arg value='-device'/><qemu:arg value='nvme-ns,drive=nvm0,bus=nvme0,nsid=1,logical_block_size=4096,physical_block_size=4096'/>
       <qemu:arg value='-drive'/><qemu:arg value='file=/var/lib/libvirt/images/nvme-meas.img,format=raw,if=none,id=nvm1,cache=none,discard=unmap'/>
       <qemu:arg value='-device'/><qemu:arg value='nvme,id=nvme1,serial=dnv0002'/>
       <qemu:arg value='-device'/><qemu:arg value='nvme-ns,drive=nvm1,bus=nvme1,nsid=1,logical_block_size=4096,physical_block_size=4096'/>
     </qemu:commandline>
     ```
     (QEMU args as in SPDK's Vagrantfile, R4 B1.)
   - Disks passed this way are not labeled by libvirt. On Ubuntu hosts, AppArmor may deny QEMU access to them; if so, ask the user before adding the paths to `/etc/apparmor.d/local/abstractions/libvirt-qemu`.
5. Inside the guest: an SSH key for the implementer, passwordless sudo, `kernel.sysrq=1` if the hard-reset test is wanted, and nothing else. `vm_prepare.sh` (3.3) does the rest.
6. Give the address to the implementer.

---

## Appendix B. `test/lvol/dnv/bsinspect.py`

A small read-only (except `corrupt`) Python 3 tool, standard library only, run as root in the VM. It reads an image file with **O_DIRECT**:
```python
fd = os.open(path, os.O_RDONLY | os.O_DIRECT)
buf = mmap.mmap(-1, 4096)
os.preadv(fd, [buf], offset)
```
O_DIRECT avoids stale page-cache data next to SPDK's O_DIRECT writes. The store must be unloaded, or its process killed, first.

Layouts are in 2.1:
- the super block is at offset 0;
- md page i is at `(md_start + i) * md_page_size` (`md_page_size` is 4096 if the field is 0);
- a blob id's root page index is `id & 0xFFFFFFFF`.

Subcommands:
- `super --img F`: print every super block field as `key=value` lines, including `clean=0|1`, `md_start`, `md_len`, `super_blob=0x...`, the mask starts and lengths, and `max_used_cluster_mask_len = used_blobid_mask_start - used_cluster_mask_start`.
- `md0 --img F`: exit 0 if md page 0's `id` equals `super_blob`, else 1. Same check as the upstream reproducer.
- `used-md --img F`: count the set bits of the used-md-page mask (valid only after a clean unload; refuse if `clean=0`).
- `find --img F --name NAME`: scan md pages 0..md_len−1 for a root page (`(id & 0xFFFFFFFF) == i`, CRC valid) whose xattr `name` equals NAME. lib/lvol stores the name padded with NULs to 64 bytes (`lvol.c:1126-1129`), so strip trailing NULs before comparing. Print the page index and blob id.
- `root-free --img F --name NAME`: on that root page, walk the descriptors from byte 16: `u8 type; u32 length`, followed by `length` bytes of payload. Stop at type 0 (padding) or at the end of the 4072-byte area. Print `used_bytes`, `free_bytes = 4072 - used_bytes`, `extra_entries = free_bytes // 8`, the extent-table entry count, and `next` (the chain continues if `next != 0xFFFFFFFF`).
- `chain --img F --name NAME`: print the chain's page indexes.
- `corrupt --img F --page N --offset K`: XOR one byte at `(md_start + N) * md_page_size + K`. For test F13 only; it refuses unless `--yes` is given. Open the file for writing with O_DIRECT, and write a whole aligned page.

The CRC is crc32c, as SPDK computes it with `spdk_crc32c_update(page, 4092, ~0) ^ ~0` [check `blob_md_page_calc_crc` and `bs_super_validate`]. Implement crc32c in pure Python (a table-driven Castagnoli polynomial 0x82F63B78) and verify it against a page written by SPDK before trusting it.

---

## Appendix C. Known gaps and risks

| Item | Status after this plan |
|---|---|
| A base that hangs instead of failing | Not handled: no timers in the blobstore or lvol code. The mirror and gate must fail IO after a deadline |
| Blobs without an extent table | 29556's window stays open across channels for them. lvol blobs always use the extent table |
| Copy-on-write crash leaking old data into a free cluster (#2866) | Zero-on-allocate makes later thin allocations safe. Thick allocations from such a cluster can still expose data |
| Thick lvols | Never zeroed (documented, Q24.3) |
| An allocation failure aborts every op queued on that thread's channel, other lvols included | Unchanged (documented in patch 5) |
| Load failure answered before the base is released | A short race on retry (documented in patch 14) |
| Snapshot semantics with zero-on-allocate off | A snapshot taken while an allocation's user write is frozen contains that cluster's bytes from before the write: zeros only with zero-on-allocate (R2 3.8) |
| Batched recovery (29524/29525) | Not carried; M1 measures whether it is needed |
| Rebasing to 27.01 | Out of scope. The investigation advises pinning 27.01 when it is out; re-check every line reference then |

---

## Appendix D. New interfaces at a glance

| Interface | Patch | Default |
|---|---|---|
| `spdk_bs_opts.zero_on_alloc` (uint64 bool), `spdk_lvs_opts.zero_on_alloc` (bool) | 7 | off |
| RPC `bdev_lvol_set_options {zero_on_allocate}` (STARTUP\|RUNTIME; -EBUSY once a store exists or is being created or loaded; in `save_config`) | 7 | off |
| Write Zeroes to never-written thin space completes without allocating (under the same switch) | 7 | off |
| NVMe Capacity Exceeded (SCT 0, SC 0x81) for -ENOSPC on lvol writes and Write Zeroes | 8 | always |
| `spdk_bs_get_max_growable_size` reports the on-disk gap; `max_growable_size` in `bdev_lvol_get_lvstores` is right | 9a | always |
| `spdk_bs_opts.max_growable_clusters`, `spdk_lvs_opts.max_growable_size` (bytes), `bdev_lvol_create_lvstore --max-growable-size` | 9b | 0 (stock) |
| md page count computed in 64 bits; -EINVAL if it does not fit | 10a | always |
| `spdk_bs_total_md_page_count`, `spdk_bs_used_md_page_count`; `total_md_pages`, `used_md_pages` in `bdev_lvol_get_lvstores` | 10b | always |
| `spdk_bs_set_abandoned`, `spdk_bs_is_abandoned`, `spdk_lvs_set_abandoned`, `vbdev_lvs_unload_ext(lvs, abandon, ...)` | 11 | off (automatic after a failed load, or after an unload that failed with an error other than EIO, patch 12b) |
| `spdk_lvs_unload` contract: always calls back; -EBUSY/-ENOMEM mean "still loaded"; never orphans the blobstore | 12b | always |
| `spdk_lvs_opts.force_recover` | 14a | false |
| RPC `bdev_lvol_load_lvstore {bdev_name, force_recover}` → `{uuid, name, base_bdev, lvols_found, lvols_opened}` (refused while auto-examine is on) | 14c | - |
| RPC `bdev_lvol_unload_lvstore {uuid \| lvs_name, abandon}` → `true` after the base is released | 14d | - |
