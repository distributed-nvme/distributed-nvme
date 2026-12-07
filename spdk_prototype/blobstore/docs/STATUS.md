# blobstore-prototype: working status

> Carried 2026-12-06 from the original desktop; only paths were rewritten (mechanically), nothing
> else changed. `spdk-dnv*` name retired local SPDK trees (the patched clone, its VM builds, two work
> trees); SPDK paths without a prefix mean SPDK's own tree; labels: the note atop
> [blobstore_prototype_result.md](blobstore_prototype_result.md).

Started 2026-12-05. Goal: write `blobstore_prototype_plan.md` (how to patch SPDK 26.09's
blobstore/lvol code for the plan in docs/investigation,
plus a test plan that runs SPDK only inside a local VM).

- docs/investigation/evidence/round5_blobstore_prototype/R1_allocation_path.md   - zero-on-allocate, no-space status, allocation window, growth reserve, options plumbing (agent)
- docs/investigation/evidence/round5_blobstore_prototype/R2_teardown_snapshot_load.md - tolerant close / abandon unload, snapshot race, load/unload RPC (agent)
- docs/investigation/evidence/round5_blobstore_prototype/R3_upstream.md + blobstore/docs/upstream/*.patch - Gerrit 29555/29556/29524/29525, master commits since v26.09 (agent)
- docs/investigation/evidence/round5_blobstore_prototype/R4_build_and_test_infra.md - build, deploy, unit/functional test tooling, error/delay bdevs (agent)

State: grilling round 1 in progress; plan not written yet.

## Decisions so far (user, 2026-12-05)

Round 1 answers (user: "Agree all others from Q1 to Q12", with three changes):
- Q1 layout-neutral: implement every patch layout A (store on CN above mirror) needs, each opt-in where it is a new behavior; test on a neutral stack; O1 stays open.
- Q2 acknowledged means durable (O12): carry upstream 29556.
- Q3 a process restart is not an acceptable way to drop one store (O13): tolerant close + abandon unload.
- Q4 scope: growth reserve (include), load/unload RPCs (include, last phase), md-page counter + 32-bit fix (include), batched scan 29524/29525 (exclude, measure instead), request-slot option / blobstore fail flag / whole-cluster zero skip (exclude).
  CHANGE: user proposed excluding the snapshot-race guard (29555) if the Go agent prevents parallel snapshots on one blobstore. Under discussion in round 2: serializing snapshots does not prevent the race (one snapshot vs in-flight allocations of writes), stock SPDK has no RPC for the agent to drain IO, and 29556 depends on 29555's code (29556 alone: 5/20 blobstore.c hunks fail on v26.09).
- Q5 style: bug fixes always on; new behaviors opt-in, off by default; no on-disk format change; one commit per patch with its unit tests.
- Q6 base: clone upstream tag v26.09 with submodules into spdk-dnv (untracked), branch dnv/blobstore-prototype; spdk-26.09/ stays the untouched reference; never push without asking.
- Q7 VM: Ubuntu 26.04, 8 vCPU, 16 GiB RAM (8 GiB hugepages), SSH key + passwordless sudo, internet; two QEMU-emulated NVMe disks recommended; appendix recipe from <test-vm>; implementer never creates/changes VMs unless asked.
  CHANGE: "test images must be sparse" dropped: the user will make sure the desktop has enough free space before implementation.
- Q8 CHANGE: SPDK unit tests run on the DESKTOP, not in the VM. Everything else SPDK runs only in the VM.
- Q9 one VM: a CN SPDK process (store under test) + up to 3 DN SPDK processes exporting over NVMe/TCP loopback + the VM's kernel NVMe/TCP initiator; stock error/delay bdevs as stand-ins; no stock raid1 stand-in.
- Q10 reproduce each defect on stock v26.09 first (red), then patch (green); SPDK's own blob/lvol unit tests and test/lvol suites as regression.
- Q11 optional final phase of VM-only measurements, labeled as such.
- Q12 plan at blobstore/docs/blobstore_prototype_plan.md, working files in blobstore-prototype/, no git commits unless asked; record O1/O7/O12/O13 answers in docs/investigation/DECISIONS.md once settled; implementer writes results into TO_MEASURE.md.

R3 finished (docs/investigation/evidence/round5_blobstore_prototype/R3_upstream.md): 29555 PS3 + 29556 PS3 apply verbatim to v26.09 (in that order); 29522 PS1 applies standalone (1-line error-propagation fix); 29523 (recovery validation) applies after 29522.

Round 2 answers (user: "Agree Q13 to Q21", 2026-12-05):
- Q13 keep 29555 (always on); the agent's drain-before-snapshot rule comes later with the gate as a second layer. (Supersedes the round-1 Q4 change.)
- Q14 carry 29522 (always on).
- Q15 carry 29523 as its own phase after the core patches.
- Q16 build natively on the desktop (pkgdep.sh); reuse that build in the VM if ldd shows all libs present there (phase 0 check), else a second build in an ubuntu:26.04 container.
- Q17 flavors: desktop debug+ASAN+UBSAN for unit tests; VM debug for dev + functional; VM release for a final pass + measurements.
- Q18 crash: kill -9 of the CN process (base in a DN process); optional guest hard reset (sysrq) with DN bases on emulated NVMe.
- Q19 sizes: functional 1-16 GiB stores, clusters 1 and 4 MiB, ratio 100 and 10; measurement unclean load over {1,4} MiB x ratio {10,100} x {32 GiB, 256 GiB, 1 TiB} on a 1.2 TiB emulated NVMe disk.
- Q20 new functional tests in the SPDK branch under test/lvol/; blobstore-prototype/ keeps the VM runner and env scripts.
- Q21 stop points: ask before creating/changing VMs, installing on the desktop beyond build deps, pushing/posting anywhere, changing the investigation record beyond adding results; record contradictions in CORRECTIONS.md and ask only if the patch list changes.

Next: round 3 (patch-level design) after R1/R2/R4 report.

All four research reports done (R1-R4). Notes:
- R4 accidentally ran `docker pull ubuntu:26.04` on the desktop (163 MB image; nothing else ran). Reported to the user; image kept for the container fallback.
- New findings verified in code by the main session: blob_persist_complete_cb always passes 0 (blobstore.c:1889), so persist errors reach only the IO-carrying waiter and non-IO errors (md page exhaustion -ENOMEM at :2425-2429) are reported as success; blob_close_cpl frees the blob only on bserrno==0 (:9239-9262), which today happens even on IO errors; lvol_close_blob_cb keeps ref_count and a dangling lvol->blob on error (lvol.c:983-1002).
- Round 3a (Q22-Q25) and 3b (Q22 amended, Q26-Q32) asked; waiting for answers.

Round 3 answers (user: "Agree Q22 to Q32", 2026-12-05):
- Q22 persist-error fix, always on: errors reach every waiter; close still frees the blob on every error except -ENOMEM; audit every persist/sync caller; "no free md page" becomes -ENOSPC (not -ENOMEM, which the bdev layer retries forever).
- Q23 zero-on-allocate switch is process-wide: new RPC bdev_lvol_set_options, refused once any store is loaded, written by save_config. Verified: register it SPDK_RPC_STARTUP|SPDK_RPC_RUNTIME like bdev_raid_set_options; JSON config replay runs such RPCs in the STARTUP pass, before any bdev exists (lib/init/json_config.c:565), so a replayed config sets it before any store loads.
- Q24 (1) release the claimed cluster and md page on every allocation failure path (always on); (2) Write Zeroes to a never-written region that reads as zeros completes without allocating (same switch); (3) thick lvols are not zeroed: documented only.
- Q25 growth reserve: max_growable_size (bytes) on bdev_lvol_create_lvstore, 0 = stock; md pages keep the stock rule (ratio x size at creation); always-on fix of max_growable_size reporting for ratio < 100.
- Q26 tolerant close (always on): close errors other than -ENOMEM count as closed, dangling pointers cleared; an unload that fails with anything but EIO is retried in abandon mode; both early exits always call back; fix the create_lvstore claim-failure bug.
- Q27 abandon mode: close skips the md save, unload skips bitmaps and the clean flag, a guard in the 7 request.c write helpers fails every further write with EIO (host writes too). A flag on the unload RPC; used automatically when a load fails after the blobstore itself loaded.
- Q28 force_recover on the load RPC: yes. G3 (skip unload writes if nothing changed): no.
- Q29 bdev_lvol_load_lvstore {bdev_name, force_recover} replies after the load with uuid, name, lvols found/opened; refuses while auto-examine is on, or if the bdev already has a store or a load in progress. bdev_lvol_unload_lvstore {uuid|lvs_name, abandon} replies after the descriptor is closed and the claim released. Hot-remove during any load (examine too) fixed, always on.
- Q30 unmap frees in flight vs 29555's freeze: unit test first on 29555; extend the wait only if it reproduces; otherwise record "not reproduced".
- Q31 explicit apt list, not pkgdep.sh; configure --without-nvme-cuse --without-fsdev --without-isal-crypto --without-vhost --without-virtio --without-vmd --target-arch=x86-64-v3; same absolute path in the VM; SPDK runs as root in the VM; setup.sh only with DEV_TYPE=NVME or an explicit PCI_ALLOWED.
- Q32 stock error/delay bdevs + unit tests; VM tests send one write at a time to a store that already wrote metadata; unit tests cover Write Zeroes failures; an LBA filter in the error bdev only as a separate test-only commit if needed. test/unit runs on the desktop; test/lvol/esnap and the functional tests run in the VM.
Verified 2026-12-05: SPDK maps NVMe CAPACITY_EXCEEDED to SCSI MEDIUM ERROR (lib/bdev/scsi_nvme.c:39). The saved upstream patches are git format-patch files carrying author, Signed-off-by and Change-Id, so git am keeps them.
Round 4 asked: Q33 add this research to the record per its README (docs/investigation/evidence/round5_blobstore_prototype/, CORRECTIONS.md lines, small fixes in topics/02 and topics/08, O11 in DECISIONS.md); Q34 O7: no hold in the blobstore when full; Q35 commit conventions (git am for carried reviews; SPDK subject style; no Signed-off-by on our commits). Shared-understanding summary posted with it. Plan NOT written yet: wait for the user's confirmation.

Round 4 answer (user: "Agree Q33 to Q35 and the summary, write the plan", 2026-12-05): Q33 record update per README rules; Q34 no hold in the blobstore when full; Q35 commit conventions; summary confirmed.

Plan written 2026-12-05: blobstore/docs/blobstore_prototype_plan.md (assembled from blobstore-prototype/plan_parts/0*.md (local only, not in the repo); edit the parts and re-run the cat to rebuild). Full question/answer text: docs/investigation/evidence/round5_blobstore_prototype/grilling_rounds.md.
Investigation record updated by an agent (reviewed by diff against blobstore-prototype/record_backup_2026-12-05/ (local only, not in the repo)): docs/investigation/evidence/round5_blobstore_prototype/ (4 reports + grilling_rounds.md + README), README row, CORRECTIONS.md part H (H1-H7), topics/02 and topics/08 patch lists, DECISIONS.md rows 8-11 (O12, O13, O7 part, O11 part) + O1/O7/O11/O12/O13 notes. Left unchanged (outside scope): "five patches" counts in SUMMARY.md, DECISIONS row 6, CORRECTIONS G6/D14, topics/08 outside section 6, briefs' open-question lists.
Plan verification by an independent agent: in progress.

Plan verification done (independent agent, 28 findings); all applied to plan_parts and the plan reassembled (1698 lines), 2026-12-05. Main fixes: patch 14b redesigned (hot-remove checks loads-in-progress first; abandon-unload after lvol opens finish); patch 4 gained "failed persist re-dirties the blob" and the real unmap-free bug (blob_free_cluster_msg_cb releases a still-mapped cluster on a failed extent-page write); patch 12c gained unconditional lvol->bdev clearing, -ENOMEM close retry, refusal handling in the other spdk_lvs_unload callers, skipping removal-in-progress stores in get_lvstores/lookups; tests: set -e/NOT wrapping, bdev_examine is async (bdev_wait_for_examine), bdev_get_iostat --names, F13 stock prediction, DNs also no-auto-examine, F10/F11 start paths; RPC result classes under return_objects:, new RPCs return -errno codes; M1 one size at a time, M3 full bdevperf command.
Additions beyond the user's explicit decisions (flagged in the plan): next queued persist on its own sequence; failed persist re-dirties; unmap-free release fix; -EBUSY unload waits (Q26 said abandon); bdev_lvol_delete on a failing base ends in forced removal.
State: plan complete; implementation not started.
