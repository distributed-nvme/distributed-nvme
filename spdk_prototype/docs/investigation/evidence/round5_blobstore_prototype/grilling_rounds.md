# Grilling rounds for the blobstore prototype plan (2026-12-05)

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

The questions Claude asked and the user's answers, word for word. The user's answers are quoted exactly, spelling included. Decisions are summarized in `blobstore/docs/STATUS.md`; the plan is `blobstore/docs/blobstore_prototype_plan.md`.

## The request

The user invoked `/grill-me` with:

> Review the docs/investigation , and refer the spdk source code: spdk-26.09 . Generate a blobstore_prototype_plan.md, explain how to modify the blobstore to let it work on the move_to_spdk_investigation plan. Put enough context to the blobstore_prototype_plan.md, make sure a LLM could read it and implement it correctly. The blobstore_prototype_plan.md should also include a test plan in a local VM. When we implement, I will provide the VM address. The LLM could install any required dependencies to the VM. The LLM could install the build dependencies to the local desktop so it can build the spdk. But don't run the spdk on the local desktop, always run it in the VM.

## Round 1 (Q1-Q12)

I've read the investigation record and checked the desktop and your lab VMs. The four background agents are still working on the source map, the upstream reviews and the test tooling. Questions that depend on their results come in round 2. These don't depend on them:

---

❓ **Q1 - Which layout does the prototype serve?** The investigation's first open decision (O1) is where thin provisioning lives:
- **(A)** an lvol store per slice on the controller node, on top of the mirror;
- **(B)** thin lvols on each disk node as the mirror's legs, with no store on the controller node.

The patch list depends on this. A needs five patches plus some advised ones. B was only partly examined: zero-on-allocate and the no-space status are needed on the disk node. Nobody checked whether B also needs the allocation-window fix. My reading is that it probably does, because a disk-node crash could silently drop an acknowledged write on one leg.

Options:
- build for A only;
- build for B only;
- build layout-neutral: every patch A needs, each one switchable (most also apply to B), tested on a neutral stack, with the results feeding O1.

➡️ Layout-neutral. O1 stays open.

---

❓ **Q2 - Does "acknowledged" mean "durable" (O12)?** Today, a second write into a cluster whose allocation is still in flight can be acknowledged before the cluster's mapping is on disk. A crash in that window loses an acknowledged write. Hosts send no flush, because the namespace reports no write cache, so nothing else closes the window. Upstream review 29556 fixes it; it is still open and about 190 lines.

➡️ Yes: acknowledged means durable, and the prototype carries 29556.

---

❓ **Q3 - Must one stuck store be droppable without restarting the process (O13)?** Suppose a blob has unsaved metadata when the base starts failing. Then its close fails, the store never unloads, and the base stays claimed until the SPDK process restarts. That restart fails over every pool on the node. The fix is a close that tolerates a failing base, plus an unload mode that writes nothing. It is about 60 to 100 lines, and no upstream change exists.

➡️ Yes: a restart is not acceptable, so include both fixes.

---

❓ **Q4 - What else is in scope?** Zero-on-allocate and the no-space status are in under any layout. For the rest:

| Item | Proposed |
|---|---|
| Growth reserve: a creation option that reserves room to grow to a stated size without raising the metadata ratio. Only matters for A (CSI pools start at 1/8 and grow) | include |
| Snapshot-race guard (review 29555): a snapshot racing an allocation can write over metadata page 0 and make the store unloadable | include |
| Load and unload RPCs outside `bdev_examine`, which report a result and can be retried | include, last phase |
| Metadata-page counter in `bdev_lvol_get_lvstores`, plus the one-line 32-bit overflow fix | include |
| Batched unclean scan (29524/29525, about 1,160 lines) | exclude; measure the scan instead |
| Request-slot option; a fail-stop flag in the blobstore; skipping zeroing for whole-cluster writes | exclude (not needed, or unsafe) |

➡️ Yes, as in the table.

---

❓ **Q5 - Patch style?**
- Bug fixes are always on: 29555, 29556, the tolerant close, the no-space status and the 32-bit fix.
- New behaviors are opt-in and off by default: zero-on-allocate, the growth reserve, abandon unload and the load/unload RPCs.
- No on-disk format change.
- One commit per patch, with its unit tests, so each could be offered upstream.

➡️ Yes.

---

❓ **Q6 - SPDK base and branch?** The tarball tree in `spdk-26.09/` has empty submodule folders and can't be built. Proposed:
- clone upstream at tag `v26.09` with submodules. That is the release the investigation read; it is still the newest 26.09 tag, and 27.01 isn't out;
- put the clone at `spdk-dnv` (untracked), on branch `dnv/blobstore-prototype`;
- leave `spdk-26.09/` untouched as the reference;
- never push anywhere without asking you.

➡️ Yes.

---

❓ **Q7 - VM requirements?** Your `<test-vm>-*` VMs are small: 2 to 8 vCPUs, 4 to 8 GiB of RAM, one disk, no emulated NVMe. The desktop has only 95 GB free, so test images must be sparse. Proposed prerequisites:
- Ubuntu 26.04, 8 vCPUs, 16 GiB of RAM (8 GiB for hugepages);
- SSH key login with passwordless sudo, and internet access for apt;
- recommended: two QEMU-emulated NVMe disks (QEMU 8.2 here supports them), so the userspace driver and native Write Zeroes and deallocate get exercised.

The plan would add an appendix recipe for building such a VM from `<test-vm>`. The implementer would never create or change VMs unless you ask.

➡️ Yes.

---

❓ **Q8 - Unit tests in the VM too?** SPDK's unit tests touch no hardware or hugepages, but they are SPDK binaries. Proposed: the desktop only compiles, and everything runs only in the VM, unit tests included.

➡️ Yes.

---

❓ **Q9 - Test setup inside the one VM?** No custom mirror exists yet. Proposed:
- a "CN" SPDK process holds the store under test;
- up to three "DN" SPDK processes export bdevs over NVMe/TCP loopback, so the base survives a `kill -9` of the CN process;
- the VM's own Linux NVMe/TCP initiator checks what a host sees, for example ENOSPC;
- stock error and delay bdevs stand in for the mirror's fail-on-error behavior and for slow legs;
- stock raid1 is not used as a mirror stand-in, because it has known hangs under lvol stores.

➡️ Yes.

---

❓ **Q10 - Reproduce first, then fix?** Nothing in the investigation was ever run. Proposed: for each defect, first write a test that shows it on stock v26.09 in the VM, then patch and show the same test pass. The defects are:
- old bytes visible in a new cluster;
- the second-write window;
- the snapshot race;
- the teardown hang with a dirty blob;
- the growth limit;
- the generic error on a full store.

SPDK's own blob and lvol unit tests and the `test/lvol` suites run as regression.

➡️ Yes.

---

❓ **Q11 - Measurements?** The plan could include optional measurements that feed open questions:
- the cost per page of an unclean load on the app thread (B1/D1 in CORRECTIONS);
- first-write latency with zero-on-allocate;
- the cost of Write Zeroes per cluster.

Numbers from a VM don't represent real hardware and would be labeled as VM-only.

➡️ Yes, as a final optional phase.

---

❓ **Q12 - Where things go, and the record?**
- The plan goes at `blobstore/docs/blobstore_prototype_plan.md`.
- Working files go next to it in `blobstore-prototype/`: research notes, fetched upstream patches, and later the test scripts and results.
- Nothing is committed to git unless you ask.
- Once we agree, I record your answers to O1, O7, O12 and O13 in `docs/investigation/DECISIONS.md`, as its README asks.
- The plan tells the implementer to write results into `TO_MEASURE.md`.

➡️ Yes.

### User's answer

> Q4: "Snapshot-race guard", the golang agent could make sure no parallel snapshots on the same blobstore. If it could fix this issue, we can exlcude it. Q7: "test images must be sparse" is not true, I will make sure the desktop has enough free space when we start to implement it. Q8: Run SPDK unittest on the desktop, not VM. Agree all others from Q1 to Q12.

## Round 2 (Q13-Q21)

Round 1 is recorded, including your changes: images need not be sparse, and unit tests run on the desktop. One change I'd push back on is excluding the snapshot-race guard (Q13 below). The code and the upstream patches argue against it. Three agents are still mapping the source; the patch-level design questions will come in round 3, once their results are in.

---

❓ **Q13 - Keep the snapshot-race guard (29555)?** Making the Go agent avoid parallel snapshots won't close this race:

- **The race needs only one snapshot.** It is one snapshot against a cluster allocation that a write to the same lvol still has in flight. A snapshot delete or a resize can hit it the same way. The snapshot swaps the cluster maps under the pending insert. The insert then writes an extent page over metadata page 0, which holds the lvol store's own super blob, and the store never loads again.
- **Real cases are single snapshots.** Upstream's reproducer takes one snapshot every 0.2 s on one lvol under random writes. The field case took a snapshot every 300 s.
- **The agent has no stock way to drain.** It could only avoid the race by draining every writer of the lvol before each snapshot, snapshot delete or resize. Stock SPDK gives it no RPC for that: the target pauses a namespace internally but has no pause RPC, and there is no bdev quiesce RPC. The gate module would be that drain once it exists. Longhorn did exactly that after hitting this race ("do not take the rebuild snapshot without suspending I/O").
- **29556 depends on it.** 29556 (accepted in Q2) is built on 29555. On its own it doesn't apply to v26.09 (5 of 20 hunks fail in `blobstore.c`); after 29555 it applies cleanly. Dropping 29555 means rewriting 29556.
- **It fixes an error path too.** 29555 also undoes the in-memory mapping when an extent-page write fails. The investigation flagged that leftover mapping, because the cluster can then be handed to another blob.

➡️ Keep 29555, always on. The agent's drain-before-snapshot rule comes later with the gate, as a second layer.

---

❓ **Q14 - Also carry 29522?** It is a one-line fix in `lib/blob/request.c`. When a metadata batch completes, the caller gets the status of the last IO rather than the accumulated error. So an earlier failed IO can be reported as success, and the caller then uses a buffer that was never filled. It applies to v26.09 on its own, unchanged.

➡️ Yes, always on.

---

❓ **Q15 - Also carry 29523 (stricter checks in the unclean load)?** Today an unclean load trusts metadata too much:
- a chain with a bad page is silently truncated, so an lvol goes missing or loses mappings;
- a cluster referenced twice is counted twice;
- the rebuilt masks are written anyway.

29523 makes such loads fail with `-EILSEQ` instead, and counts each cluster once. The behavior change for dnv: a takeover fails loudly instead of quietly losing a volume's data. It is about 140 lines in `blobstore.c`, unreviewed upstream, and applies after 29522. It is also the base that 29524 (the batched scan) needs, if you ever take that.

➡️ Yes, as its own phase after the core patches.

---

❓ **Q16 - Build setup now that unit tests run on the desktop?**
- Install SPDK's build dependencies on the desktop (`scripts/pkgdep.sh`) and build natively there.
- Use that same build in the VM if `ldd` shows all its shared libraries exist there, checked in phase 0.
- Otherwise, make a second build for the VM inside a Docker container of the VM's OS (`ubuntu:26.04`).

➡️ Yes.

---

❓ **Q17 - Build flavors?**
1. Desktop: a debug build with ASAN and UBSAN, for the unit tests.
2. VM: a debug build (asserts on), for development and the functional suites.
3. VM: a release build, for a final full pass and the measurements. Some defects behave differently in release builds: the snapshot race trips an assert in debug but overwrites metadata page 0 in release.

➡️ Yes.

---

❓ **Q18 - Crash model?** The main crash is `kill -9` of the CN process, with the store's base in a DN process so that completed writes survive. Optionally, a hard reset of the whole guest (via sysrq) with DN bases on emulated NVMe, to model power loss on drives without a cache.

➡️ Yes.

---

❓ **Q19 - Test sizes?**
- **Functional tests:** small stores (1 to 16 GiB), clusters of 1 MiB and 4 MiB, metadata ratio 100 and 10.
- **Measurement phase:** unclean-load time over clusters {1, 4} MiB × ratio {10, 100} × store size {32 GiB, 256 GiB, 1 TiB}, on a 1.2 TiB emulated NVMe disk. The load reads every metadata page whether it is used or not, so the data area can stay mostly unwritten.

➡️ Yes.

---

❓ **Q20 - Where the new functional tests live?** In the SPDK branch under `test/lvol/`, using SPDK's style and helpers so they can go upstream with the patches. `blobstore-prototype/` keeps only the VM runner and environment scripts.

➡️ Yes.

---

❓ **Q21 - When must the implementer stop and ask you?**
- before creating or changing VMs;
- before installing anything on the desktop other than SPDK's build dependencies;
- before pushing or posting anywhere (GitHub, Gerrit, mailing lists);
- before changing the investigation record beyond adding results.

When a test contradicts the investigation, the implementer records it in `CORRECTIONS.md`, and asks you only if the contradiction changes the patch list.

➡️ Yes.

### User's answer

> Agree Q13 to Q21

## Round 3a (Q22-Q25)

The first agent's source map is in. It confirms the investigation on the main points and found a few things the investigation missed. I checked the key ones in the code myself. These questions come from it. The questions on teardown, load/unload and test tooling follow when the other two agents report.

---

❓ **Q22 - Add a fix for metadata-save errors reported as success?** This is new; neither the investigation nor upstream covers it.
- **The bug.** When the blobstore saves a blob's metadata, every caller waiting on that save gets "success". Only the caller whose request carried the failed disk write sees the error. A save that fails without any disk error is reported as success to everyone. One such failure is running out of free metadata pages.
- **How it loses data.** The first write into a new 512-cluster range needs the blob's metadata saved, because the blob's index gains an entry. If the metadata pages are used up, the write is still acknowledged. After a restart, that cluster's mapping is gone and the data with it. The low metadata ratio the investigation recommends makes running out more likely.
- **Why only this case matters.** With a disk error instead, the fail-on-error layer under the store saves us: the data write that follows fails. Running out of pages produces no disk error at all.
- **Upstream.** 29556 trusts this result, so it doesn't fix it.

Fix: pass the error to every waiter, and report "no free metadata page" as `-ENOSPC` instead of `-ENOMEM`. The host then gets Capacity Exceeded, and the bdev layer doesn't retry the write forever (it retries `-ENOMEM` indefinitely). It is roughly 30 lines plus tests.

➡️ Yes, always on.

---

❓ **Q23 - Where does the zero-on-allocate switch live?** Create and load both pass one helper in lib/lvol, so a process-wide switch reaches every store.
- **Process-wide:** a new startup RPC `bdev_lvol_set_options`, modelled on `bdev_raid_set_options`. It refuses changes once any store is loaded, and `save_config` saves it.
- **Per store:** a flag in the store's super blob (an extra attribute, no format change), set when the store is created. It survives a misconfigured process, but it's more code, and a process-wide switch works for both layouts.

➡️ Process-wide.

---

❓ **Q24 - Zero-on-allocate details?**
1. **Leak fix.** When an allocation fails before its mapping is saved, the claimed cluster and metadata page are leaked today. The leak survives clean restarts, because unload writes the in-memory bitmap. Release them on every failure path. This is a bug fix, always on.
2. **Write Zeroes to a never-written region.** Today it allocates the cluster, so with the patch it would zero twice. It also wastes thin space. Instead, complete it without allocating when the region already reads as zeros. This sits under the same switch.
3. **Thick lvols.** They get their clusters with no IO, so zero-on-allocate never zeros them, and `bdev_lvol_create` makes thick lvols by default. Document this rather than refuse thick creation. Refusing would break thick sides on a disk node that shares a process with a controller node, and dnv only needs the promise for thin lvols.

➡️ Yes to all three.

---

❓ **Q25 - Growth reserve shape?**
- **The option.** A new `max_growable_size` (bytes) on `bdev_lvol_create_lvstore`, which reserves bitmap room to grow to that size. 0 keeps stock behavior.
- **Metadata pages keep the stock rule** (ratio × size at creation). A store created at 1/8 of its final size with ratio 10 then has pages for about six fully allocated blobs at the final size, for example an lvol and five snapshots. The alternative sizes the pages for the final size: 8× more pages and an 8× longer unclean load. With Q22, running out becomes a visible no-space error, and the new page counter lets the agent watch usage.
- **A reporting fix, always on.** Today `max_growable_size` in `bdev_lvol_get_lvstores` is computed wrongly for ratios below 100. A 1 TiB store at ratio 10 reports about 128 GiB when it can really grow to about 1.125 TiB.

➡️ Yes.

(Answered together with round 3b.)

## Round 3b (Q22 amended, Q26-Q32)

All four research reports are in.

First, a mistake to report: while researching, the build agent ran `docker pull ubuntu:26.04` on your desktop because of a shell quoting error. That added a 163 MB image to your Docker cache; nothing else ran. I left it in place because the fallback build uses it. `docker rmi ubuntu:26.04` removes it.

Q23 to Q25 from my last message are still open. The other two reports change Q22's size and settle the remaining design questions. I checked the key teardown claims in the code myself.

---

❓ **Q22 (amended) - Same recommendation, but bigger than I said.** `spdk_blob_close` relies on the same "always success" behavior. On a disk error it frees the blob only because the error never reaches its callback. So the fix has two more parts:
- keep that rule explicitly: a close frees the blob on any error except out-of-memory;
- check every caller of the metadata save for code that assumed success.

That makes it about 60 to 100 lines plus tests.

➡️ Still yes, always on.

---

❓ **Q26 - What must the tolerant close fix?** All of these are bug fixes, always on. The code is worse than the investigation said:
1. **Dangling pointer.** When a close fails, the blobstore has already freed the blob, but lib/lvol keeps the lvol counted as open with a pointer to the freed memory. Retrying the close, or a plain `bdev_lvol_get_lvols`, then reads freed memory. Fix: treat every close error except out-of-memory as closed, and clear the dangling pointers.
2. **Orphaned store.** If an unload fails with any error other than EIO, lib/lvol has already freed its own state. The blobstore keeps the base's descriptor and claim, and nothing can retry. Fix: retry such an unload in abandon mode (Q27), and make the two early exits always report back.
3. **Create bug.** `bdev_lvol_create_lvstore` destroys the device under a live store when it can't claim the base. Fix it the way examine already handles this.

The dirty-blob trap itself is narrower than the investigation said. It needs the base to fail before the store's first metadata write since loading, which is exactly a takeover followed by a quick failure.

➡️ Yes.

---

❓ **Q27 - What does abandon mode do?** A store marked abandoned writes nothing more to its base:
- close skips saving metadata;
- unload skips the bitmaps and the clean flag;
- a check in the blobstore's seven write paths fails every further write with EIO, host writes included. A deposed primary needs that, even before its fence takes effect.

It is a flag on the unload RPC (Q29). It is also used automatically when a load fails after the blobstore itself loaded, for example a name collision or a claim failure. Today those failed loads write bitmaps and clean=1 to a store this process never owned, which is one way a store ends up marked clean when it isn't.

➡️ Yes.

---

❓ **Q28 - Option to force a full scan on load?** The blobstore can already ignore the clean flag and rebuild its bitmaps (`force_recover`); lib/lvol just doesn't pass it through. Exposing it on the load RPC lets the agent force a scan after any unplanned event, at the cost of a full scan.

A third guard was proposed: an unload writes nothing if this process changed no metadata. It isn't needed. With auto-examine off, fencing, abandon mode and Q27's failed-load rule, no other process writes a clean flag. It would also make an unchanged takeover scan again next time.

➡️ Yes to `force_recover` on the load RPC; no to the third guard.

---

❓ **Q29 - How do the load and unload RPCs behave?**
- **Load.** `bdev_lvol_load_lvstore {bdev_name, force_recover}` replies only after the load finishes. The reply gives the store's uuid and name and how many lvols it found and opened; today's examine reports nothing and silently drops lvols that fail to open. It refuses while auto-examine is on, because examine and the RPC could then both load the same bdev and both write before either claims it. It also refuses if the bdev already has a store or a load in progress.
- **Unload.** `bdev_lvol_unload_lvstore {uuid or name, abandon}` replies after the base's descriptor is closed and its claim released. The agent can then reload or delete the base immediately.
- **Also fixed, always on.** A hot-remove of the base during any load, examine included, is silently dropped today, and the base's removal then hangs forever.

➡️ Yes.

---

❓ **Q30 - Close one more possible snapshot gap?** From reading the code, 29555's freeze doesn't wait for unmap frees already in flight. In rare cases a late free could release a cluster that the clone allocated right after a snapshot. A debug build would assert; a release build would free a cluster still in use. Proposed:
- first write a unit test that tries to reproduce it on 29555 alone;
- extend 29555's wait to cover unmap frees only if that test fails;
- otherwise record the gap as not reproduced.

➡️ Yes.

---

❓ **Q31 - Build details?**
1. **Dependencies.** Install an explicit apt list on the desktop instead of running `scripts/pkgdep.sh`, which also sets up a pip environment of developer tools and writes a file into the source tree. If sudo needs a password, the implementer asks you to run that one apt command.
2. **Configure flags.** `--without-nvme-cuse --without-fsdev --without-isal-crypto --without-vhost --without-virtio --without-vmd --target-arch=x86-64-v3`. By default DPDK is compiled for the desktop's Zen 5 CPU, including AVX-512, and can crash in a VM whose CPU model hides AVX-512. The last flag prevents that. Your lab VMs use host-passthrough, which would also avoid it.
3. **VM path.** Copy the built tree into the VM at the same absolute path as on the desktop. Coverage output uses absolute paths, and the same path avoids surprises.
4. **Root and setup.sh.** SPDK runs as root in the VM: with no virtual IOMMU, the NVMe driver needs physical addresses. `setup.sh` always runs with `DEV_TYPE=NVME` or an explicit `PCI_ALLOWED`, because otherwise it grabs any blank virtio disk.

➡️ Yes.

---

❓ **Q32 - Test tooling?** No new fault-injection module: SPDK's error and delay bdevs plus the unit tests cover the plan. The error bdev's limits shape the tests:
- it holds or fails "the next N writes" with no address filter;
- it can't target Write Zeroes;
- held IO must be resumed before anything is deleted;
- its corrupt-data mode has a bug, so it isn't used.

So the VM tests send one write at a time to a store that has already written metadata, and unit tests cover Write Zeroes failures. If some VM scenario can't be made reliable this way, add an address filter to the error bdev as a separate test-only commit.

"Unit tests" means the CUnit programs under `test/unit`, which run on the desktop. The CUnit-based `test/lvol/esnap` test opens real files, so it runs in the VM.

➡️ Yes.

### User's answer

> Agree Q22 to Q32

## Round 4 (Q33-Q35) and the shared-understanding summary

Q22 to Q32 are recorded. Three questions remain. Below them is a summary of everything we've agreed; once you confirm it, I'll write the plan.

---

❓ **Q33 - Add this research to the investigation record, as its rules ask?** Q12 covered only `DECISIONS.md`. The record's README asks for two more things:
- new reports go in a new folder under `evidence/`;
- a finding that changes an old one gets a line in `CORRECTIONS.md` and a fix in its brief under `topics/`.

This research changes or adds to the record in about ten places. The main ones:
- **Save errors (Q22).** Metadata-save errors are reported as success. This is new.
- **Close trap (Q26).** It is narrower than the record says, but a failed close is worse: it leaves a pointer to freed memory.
- **Failed loads (Q27).** A failed load marks the store clean, though this process never owned it.
- **Growth size (Q25).** `max_growable_size` is under-reported.
- **Upstream reviews.** 29556 doesn't apply without 29555, and 29522 and 29523 are worth carrying.

Proposed, done together with the plan:
- copy the four research reports into `evidence/round5_blobstore_prototype/`;
- add the corrections to `CORRECTIONS.md`;
- make the matching small fixes in `topics/02` and in the patch list in `topics/08`;
- also record what you settled for O11 (SPDK base and upstream reviews) in `DECISIONS.md`:
  - v26.09 for the prototype;
  - carry 29522, 29555, 29556 and 29523;
  - leave out 29524 and 29525 for now.

➡️ Yes.

---

❓ **Q34 - Should a full store hold writes until it grows (O7)?** O7 asks whether a full store must hold writes until it grows, or whether growing early plus a no-space error is enough. Proposed: no hold in the blobstore.
- A write that finds no free cluster fails at once with Capacity Exceeded, the status from the always-on no-space fix.
- Linux retries it five times, then fails it with ENOSPC.
- The agent grows the store early. `bdev_lvol_get_lvstores` shows it the free clusters and, new, the metadata pages in use.
- If a hold is ever wanted, it goes in the gate module, not the blobstore.

➡️ Yes.

---

❓ **Q35 - Commit conventions?** The four upstream patches go in with `git am` from the saved patch files. That keeps their authors, messages and `Signed-off-by` and `Change-Id` lines. Our own commits:
- use SPDK's subject style, for example `lib/blob: ...`;
- explain the bug and its test in the body;
- carry no `Signed-off-by` line. That line is your own sign-off under the Developer Certificate of Origin, so you add it (`git rebase --signoff`) if you ever offer the patches upstream.

➡️ Yes.

---

### Summary of what we agreed (assuming yes to Q33–Q35)

**Deliverable.**
- One self-contained `blobstore_prototype_plan.md` in `<project-root>/`, written so an LLM can implement it without this conversation.
- It covers:
  - the background;
  - each patch's design, with file and line references in v26.09;
  - unit tests and VM tests;
  - build and deploy, and VM setup;
  - phases with pass criteria, and stop points.
- The research reports and saved upstream patches in `docs/investigation/evidence/round5_blobstore_prototype/` (reports), `blobstore/docs/upstream/` (patches) back it up.
- It doesn't pick a layout: O1 stays open, and the results feed it.

**Code base.**
- A fresh clone of upstream `v26.09` with submodules at `spdk-dnv/`, on branch `dnv/blobstore-prototype`.
- One commit per patch, each with its tests. Commits happen only in that clone.
- `spdk-26.09/` stays untouched.
- Nothing is pushed or posted without asking you.

**Patches, in order.** None changes the on-disk format.

| # | Patch | On |
|---|---|---|
| 1 | 29522: a metadata batch reports its first error, not the last IO's status | always |
| 2 | 29555: snapshot race guard (no extent page written over metadata page 0) | always |
| 3 | 29556: no write is acknowledged before its cluster's mapping is on disk | always |
| 3a | Make 29555's freeze also wait for unmap frees already in flight, only if a unit test shows the gap | always |
| 4 | Metadata-save errors reach every waiter. Close still frees the blob on every error except out-of-memory. "No free metadata page" becomes ENOSPC | always |
| 5 | Release the claimed cluster and metadata page when an allocation fails | always |
| 6 | lib/lvol reads its validated copy of the store options | always |
| 7 | Zero-on-allocate. Write Zeroes to never-written space completes without allocating. Thick lvols are not zeroed (documented) | opt-in, process-wide |
| 8 | A full store returns NVMe Capacity Exceeded instead of a generic error | always |
| 9 | Growth reserve (`max_growable_size`), plus a fix to the reported `max_growable_size` | reserve opt-in; fix always |
| 10 | Metadata-page counts in `bdev_lvol_get_lvstores`. A metadata-page count too large for 32 bits gives an error instead of overflowing | always |
| 11 | Abandon mode | opt-in through the unload RPC; automatic after a failed load or unload |
| 12 | Tolerant close, consistent unload error paths, fix for the create claim failure | always |
| 13 | 29523: strict checks during the unclean load | always |
| 14 | Load and unload RPCs with `force_recover`, plus a fix for a hot-remove during a load | RPCs opt-in; fix always |

**New interfaces.**
- `bdev_lvol_set_options {zero_on_allocate}`:
  - allowed until a store is loaded, then refused;
  - `save_config` writes it, and a replayed config runs it before any bdev exists (checked in `lib/init/json_config.c`).
- `bdev_lvol_create_lvstore` gets `max_growable_size` in bytes; 0 keeps stock behavior.
- `bdev_lvol_get_lvstores` adds `total_md_pages` and `used_md_pages`, and reports `max_growable_size` correctly.
- `bdev_lvol_load_lvstore {bdev_name, force_recover}` returns the store's uuid and name, and how many lvols it found and opened.
- `bdev_lvol_unload_lvstore {uuid or lvs_name, abandon}` returns once the base is released.
- One side effect, documented but not changed: iSCSI and vhost-scsi users of a full store get MEDIUM ERROR instead of today's ABORTED COMMAND.

**Where things run.**
- **Desktop.** Builds SPDK natively, with dependencies from an explicit apt list. Runs the CUnit tests under `test/unit` in a debug build with ASAN and UBSAN. Runs no other SPDK program.
- **VM.**
  - Ubuntu 26.04, 8 vCPUs, 16 GiB of RAM (8 GiB of hugepages); two emulated NVMe disks recommended.
  - You give the address. The implementer may install packages there but never creates or changes a VM.
  - The plan includes a recipe for building one from your `<test-vm>` image, used only if you ask.
- **Builds.** The VM reuses the desktop build, copied to the same path, if `ldd` shows no missing libraries; otherwise it is rebuilt in an `ubuntu:26.04` container. A debug build is used for development, and a release build for the final pass and the measurements.

**Tests.**
- **Phase 0, baseline.** Build stock v26.09. Run its unit tests on the desktop and its `test/lvol` suites in the VM. Record any failures that already exist.
- **Phase 1, reproduce first.** On stock v26.09 in the VM, reproduce every defect that stock RPCs can show, and record each as reproduced or not:
  - old bytes visible in a new cluster;
  - the second-write window;
  - the snapshot race;
  - the teardown hang;
  - the growth limit;
  - the generic error on a full store;
  - the write lost when metadata pages run out (Q22).
- **Each patch.** Its new unit tests fail before the fix and pass after, and its VM test passes. All blob and lvol unit tests and the `test/lvol` suites stay green.
- **Setup.** One VM with:
  - a CN process that holds the store;
  - up to three DN processes exporting bases over NVMe/TCP loopback;
  - the kernel initiator, connected with a short controller-loss timeout;
  - the error and delay bdevs to inject faults.

  The main crash is `kill -9` of the CN process; a hard reset of the guest is optional.
- **Last phase.** A release-build pass, then the optional VM-only measurements from Q19.

**Record and stop points.**
- Measured results go to `TO_MEASURE.md`. Contradictions go to `CORRECTIONS.md`, and you're asked only if one changes the patch list.
- The implementer stops and asks before:
  - creating or changing a VM;
  - installing anything on the desktop beyond build dependencies;
  - pushing or posting anywhere;
  - changing the investigation record beyond adding results.
- Progress is kept in `blobstore-prototype/` so a new session can pick up where the last one stopped.

**Still open afterwards, outside the prototype:**
- O1, the layout: these results feed it.
- O5's sizes: the measurements feed them.
- Whether mirror legs grow in place or by appending (part of O7): a question for the mirror design.

If Q33 to Q35 and this summary are right, say so, and I'll write the plan and update the investigation record.

### User's answer

> Agree Q33 to Q35 and the summary, write the plan
