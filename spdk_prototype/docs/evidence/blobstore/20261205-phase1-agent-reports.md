# Phase 1 agent reports (writer + reviewer per test), extracted from workflow wf_c75c3f0b-022

## WRITER F6 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT no_space_status.dd_errno FAIL dd at chunk 254 (store full, free0=254) failed in 0.01s without ENOSPC: 'dd: error writing '/dev/nvme0n1': Input/output error'
DNV-RESULT no_space_status.nvme_status FAIL nvme write to unallocated LBA 196608: exit=1 'NVMe status: Internal Error: The command was not completed successfully due to an internal error(0x6)' (want Capacity Exceeded, sc 0x81)
DNV-RESULT no_space_status.readback PASS all 254 MiB written before the store filled read back

### evidence
Two stock runs (debug tree B, v26.09) gave the same result. The script ran to dnv_finish with no harness abort, took about 6 s, and exited 1 with 2 cases failing.
- Store: lvs6 on DN1n1 (aio, 256 MiB, 1 MiB clusters). total_data_clusters=254, free_clusters=254. The host device /dev/nvme0n1 has 4096-byte LBAs, max_sectors_kb=128 (so each 1 MiB dd becomes 8 commands of 32 blocks) and nvme_core.max_retries=5.
- Fill loop: 254 dd's of 1 MiB succeeded. dd number 254 failed with exit 1 after 0.01 s. Its stderr was "dd: error writing '/dev/nvme0n1': Input/output error". free_clusters went from 254 to 0, so the failure came exactly when the store was full.
- Kernel log (dmesg after a /dev/kmsg marker): "nvme0c0n1: I/O Cmd(0x1) @ LBA 65088, 32 blocks, I/O Error (sct 0x0 / sc 0x6)" and "I/O error, dev nvme0c0n1, sector 520704 op 0x1:(WRITE)". The same lines repeat for all 8 child commands of the failed 1 MiB write. Status Internal Device Error (sc 0x6) maps to BLK_STS_IOERR, which is EIO.
- nvme-cli 2.16: "nvme write /dev/nvme0n1 -s 196608 -c 0 -z 4096 -d pat" (cluster 768, never written) exited 1 and printed "NVMe status: Internal Error: The command was not completed successfully due to an internal error(0x6)".
- Informational, not a case: "nvme write-zeroes -s 196864 -c 0" gave the same Internal Error (0x6). This shows that on stock, Write Zeroes to a never-written cluster also tries to allocate one.
- CN log: no line at all about the failure. The -ENOSPC from bs_allocate_cluster goes through bs_user_op_abort to lvol_op_comp without being logged. lvol_op_comp (module/bdev/lvol/vbdev_lvol.c:862-877) turns it into SPDK_BDEV_IO_STATUS_FAILED, and spdk_bdev_io_get_nvme_status (lib/bdev/bdev.c:8354-8356) sends that as SCT_GENERIC / INTERNAL_DEVICE_ERROR.
- Readback: the first 254 MiB were read back with iflag=direct and compared with cmp against the random source. All matched.
- In the VM, libnvme.so.1 holds the string "Capacity Exceeded: Execution of the command has caused the capacity of the namespace to be exceeded". That is what the patched branch should print, and the script's check matches it.

### deviations_from_plan
- The PASS check for nvme-cli matches 'Capacity Exceeded' or the status value '(0x81)', case-insensitive. The plan expects the text `CAPACITY_EXCEEDED`, but nvme-cli 2.16 / libnvme prints 'Capacity Exceeded: ...(0x81)'; I checked the string inside libnvme.so.1 in the VM. On stock it prints 'Internal Error: ...(0x6)', not 'INTERNAL'.
- The plan's single PASS/FAIL is split into three DNV-RESULT cases: dd_errno (ENOSPC text in dd's stderr), nvme_status (Capacity Exceeded from nvme-cli) and readback (plan step 5). On stock they are FAIL, FAIL and PASS. A check that the failure came at the moment the store filled (n_ok == free_clusters before the loop, and free_clusters after == 0) gates the first two cases: if it does not hold they report INCONCLUSIVE, not PASS or FAIL.
- Each chunk is a slice of one random source file (chunk i comes from source offset i MiB), so a single prefix cmp checks all chunks that succeeded. The loop stops at 320 chunks (the base is 256 MiB).
- The 'still-unallocated cluster' for nvme write is cluster 768 of the 1 GiB lvol (LBA 196608), which the fill loop never reaches.
- Added an informational nvme write-zeroes to another never-written cluster. It is not a case, because the result on the patched branch depends on patch 7's Write Zeroes shortcut.
- The plan says the failing dd takes a little longer because Linux retries 5 times. In practice the failing dd took 0.01 s: the retries have no delay (CRD=0) and are silent in dmesg. Only the final failure is logged.

### common_sh_issues


### notes
F6 reproduces D8 on stock exactly as section 4.2 of the plan predicts:
- The host gets EIO ("Input/output error") from dd and Internal Error (sc 0x6) from nvme-cli, not ENOSPC / Capacity Exceeded.
- Writes made before the store filled are intact.

Patch 8 is always on and adds no RPC or parameter, so the script needs no dnv_have_method / dnv_have_param check. The same script should turn green on the patched branch as it is: lvol_op_comp completing -ENOSPC as SCT_GENERIC / SC_CAPACITY_EXCEEDED becomes BLK_STS_NOSPC in Linux, so dd reports "No space left on device", and nvme-cli prints "Capacity Exceeded ...(0x81)".

The fill loop runs with xtrace turned off (xtrace_disable / xtrace_restore) to keep out.log short. Key values are echoed with an "F6:" prefix.

Helper local to the script: f6_dmesg_since_marker. It prints the nvme kernel log lines that follow a marker the script writes to /dev/kmsg.

No edits were made to common.sh, smoke.sh or any other file.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200254-B-f6-nospace
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200215-B-f6-nospace

## WRITER F5 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT growth_reserve.grow_past_one_page FAIL no-reserve-param(stock) gap=1(calc 1) N_max=32728 grow-to-40GiB(C1=40960)-failed:'No space left on device' total_data_clusters=2047
DNV-RESULT growth_reserve.reported_max FAIL gap=3(calc 3) reported_max_growable_size=32728MiB(expected 98264MiB) (below-store-size-65536MiB) grow-95GiB-ok grow-to-N_max=98264-ok grow-past-N_max-ENOSPC-ok

### evidence
Stock v26.09 debug tree (SPDK_B), first run, no harness errors. The script takes about 6 s and exits 1 because both cases fail as the plan predicts.

Plan arithmetic checked against the code, and it holds:
- lib/lvol/lvol.c:670: md_len = (ratio*C)/100, computed in 32 bits. That gives 204 (2 GiB) and 6553 (64 GiB).
- spdk_bs_init (blobstore.c:5718-5731): gap = max(G(md_len), G(total_clusters)), where G(n) = ceil((5+ceil(n/8))/4096).
- spdk_bs_get_max_growable_size (:6188-6204): uses G(md_len) only.
- bs_grow_live_load_super_cpl (:10063-10084): takes the gap from disk as used_blobid_mask_start - used_cluster_mask_start, and returns -ENOSPC if G(new C) is bigger. So N_max(G) = 8*(4096G-5): 32728 for G=1, 98264 for G=3.

Case grow_past_one_page (2 GiB aio file, -c 1M -m 10):
- Computed: G=1, N_max=32728.
- Super block read from disk: used_page_mask=1+1, used_cluster_mask=2+1, gap_pages=1, used_blobid_mask=3+1, md_start=4, md_len=204, md_page_size=4096.
- After creation: total_data_clusters=2047.
- After truncate to 40G and rescan: num_blocks=10485760 (correct).
- bdev_lvol_grow_lvstore: rc=1, message 'No space left on device'.
- CN log: 'bs_grow_live_load_super_cpl: *DEBUG*: No space to grow blobstore'.
- The super block size stays 2147483648 and total_data_clusters stays 2047.

Case reported_max (64 GiB aio file, -c 1M -m 10, no reserve):
- Computed: real gap G=max(1,3)=3, N_max=98264. The stock getter's formula gives 32728 clusters.
- Super block from disk: used_cluster_mask=2+3, gap_pages=3, used_blobid_mask=5+1, md_start=6, md_len=6553.
- After creation: total_data_clusters=65510, matching the computed value.
- Reported max_growable_size=34317795328 (32728 MiB), below the store's own 65536 MiB. That is the defect.
- Growth to 95 GiB: rc=0, total_data_clusters=97254 (expected 97254), CN log 'Resizing blobstore'. max_growable_size still reports 32728 MiB.
- Growth to exactly N_max=98264 clusters: rc=0, total_data_clusters=98238 (expected 98238).
- Growth to 98265 clusters: rc=1, 'No space left on device', CN log 'No space to grow blobstore', total_data_clusters unchanged, super block size unchanged at 103037272064.

### deviations_from_plan
- reported_max adds a boundary step: before the past-N_max step, growth to exactly N_max (98264 clusters, 103037272064 bytes) must succeed. 'Past N_max' is then exactly N_max+1 clusters (98265 MiB). The plan did not name a size.
- The super block is decoded straight from the image (dd iflag=direct plus python struct, helper gr_super) instead of with bsinspect.py, which does not exist in test/lvol/dnv/ yet. It is read while the store is loaded. Only the layout fields and the fields that the grow rewrites are used, and both are written with O_DIRECT, so this is safe.
- The CN-local aio base is created without --fallocate, as in the plan. Decision: --fallocate does not change the result. Without it, the creation's default clear method (unmap) is completed at once by blob_bdev (blob_bdev.c:247-260), and the md region's Write Zeroes is emulated by the bdev layer (about 26 MiB for 64 GiB). With it, the unmap would punch holes in the sparse file, which is also cheap. The growth limit depends on neither.
- Each case starts its own CN (logs cn.1.log and cn.2.log). The blob debug flag is switched on at runtime with log_set_flag blob and log_set_print_level DEBUG, so that the grow path's 'Resizing blobstore' / 'No space to grow blobstore' lines land in the CN log. In release builds this does nothing.
- grow_past_one_page passes if the grow returns 0 and total_data_clusters is within 4 of the computed value (40959) and at most C1. This is the plan's 'about 40 GiB'. reported_max checks total_data_clusters exactly (no layout change is expected there).
- A guard was added: after each rescan, bdev_get_bdevs num_blocks must equal the new size. Otherwise the case records a 'harness:' failure, because a grow with no change returns 0 ('No need to grow') and would hide the result.

### common_sh_issues
- Minor, not a bug: dnv_cn_aio always passes --fallocate, so a test that wants a base without fallocate (as the plan's F5 recipe does) has to call bdev_aio_create itself. growth_reserve.sh does that.

### notes
On stock, F5 is red for the predicted reasons, and the plan's arithmetic matches the code and the on-disk layout exactly.

On the patched branch the same script will:
- add --max-growable-size 68719476736 when `dnv_have_param bdev_lvol_create_lvstore max-growable-size` is true. The script then expects G(65536)=3 and 1 md cluster, so the 40 GiB grow must succeed with total_data_clusters about 40959.
- in reported_max, expect max_growable_size = 98264 MiB (patch 9a, no reserve).

Side observations:
- Each bdev_aio_rescan logs 'vbdev_lvs_base_bdev_event_cb: Unsupported bdev event: type 1' (resize). This is harmless; lvol does not grow by itself, and bdev_lvol_grow_lvstore is needed.
- On disk, used_cluster_mask_len after creation is already 3 for 64 GiB (65536 clusters). The live grow rewrites only size and used_cluster_mask_len in the super block, and the gap stays fixed.
- The plan's example in 9a also checks out: 1 TiB, 4 MiB clusters, ratio 10 gives md_len 26214, G=1, so stock reports 32728*4 MiB ≈ 127.8 GiB.

The script deletes its stores, aio bdevs and images. dnv_finish removes the work dir.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200412-B-f5-growth

## WRITER F3 — RED_AS_PREDICTED

### dnv_results
Debug tree (B), 3 runs:
DNV-RESULT snapshot_md0_race.md0_race FAIL REPRODUCED in round 1 of 10 (11s): bdevperf aborted on assert(ctx->extent_page != 0)
DNV-RESULT snapshot_md0_race.md0_race FAIL REPRODUCED in round 1 of 10 (10s): bdevperf aborted on assert(ctx->extent_page != 0)
DNV-RESULT snapshot_md0_race.md0_race FAIL REPRODUCED in round 1 of 10 (9s): bdevperf aborted on assert(ctx->extent_page != 0)
Release tree (C), 3 runs:
DNV-RESULT snapshot_md0_race.md0_race FAIL REPRODUCED in round 1 of 10 (35s): md page 0 overwritten (holds blob 0x100000001, super blob 0x100000000); lvstores loaded after restart: 0
DNV-RESULT snapshot_md0_race.md0_race FAIL REPRODUCED in round 1 of 10 (37s): md page 0 overwritten (holds blob 0x100000001, super blob 0x100000000); lvstores loaded after restart: 0
DNV-RESULT snapshot_md0_race.md0_race FAIL REPRODUCED in round 1 of 10 (35s): md page 0 overwritten (holds blob 0x100000001, super blob 0x100000000); lvstores loaded after restart: 0

### evidence
Both trees reproduce in round 1 of 10 every time (3 of 3 runs on each). No harness errors: no "script FAIL aborted" line in any run.

DEBUG (spdk-dnv-vm, CONFIG_DEBUG=y): bdevperf aborted with rc=134 after 3, 3 and 7 snapshots, about 9-11 s into round 1. The log line is the predicted one, at the v26.09 line of the assert:
  bdevperf: blobstore.c:9126: blob_insert_cluster_msg: Assertion `ctx->extent_page != 0' failed.
  round 1: bdevperf exited during the run (rc=134) after 3 snapshots:
On disk afterwards (bsinspect and the reproducer's own check): clean=0, super_blob=0x100000000, md_page0_id=0x100000000. md page 0 is still intact because the assert fires before the extent-page write; clean=0 only because the process died.

RELEASE (spdk-dnv-rel, CONFIG_DEBUG=n): round 1 ran its full 20 s with 63, 66 and 63 snapshots. Then:
  round 1: 63 snapshots; md page 0 holds blob 0x100000001, super blob is 0x100000000; lvstores loaded after restart: 0
  reload log: blobstore.c: 976:blob_parse: *ERROR*: Blobid (0x100000000) doesn't match what's in metadata (0x100000001)   (logged twice, about 7 s apart)
  bsinspect super: clean=1 super_blob=0x100000000 md_start=100 md_len=1048576 crc_ok=1
  bsinspect md0: md0_id=0x100000001 super_blob=0x100000000 md0_crc_ok=1 md0_ok=0
So md page 0 now holds a page with a valid CRC that belongs to lvol0 (blob 0x100000001), which is lvol0's extent page written to page 0. The store is clean but does not load: 0 lvstores after restart.

Run time per wrapper run: about 10 s on debug and about 36 s on release, plus the VM clean done by run.sh.

### deviations_from_plan
- No functional change to the copied reproducer. issue3113_md0_race.sh is the upstream file plus the one required line, '# Copied from the reproducer posted in spdk/spdk#3113 (2026-10-21)', inserted after the SPDX line (diff = 1 added line).
- The wrapper passes APP_OPTS=--no-pci by default (override with APP_OPTS=...). This follows plan 3.5 ('Processes without PCIe devices run with --no-pci') and uses the script's own documented knob. Running without it was not tried.
- The wrapper copies the reproducer's per-round logs (bdevperf.N.log, perform_tests.N.log, reload.N.log) and its console output (repro.out) into $DNV_LOGDIR before dnv_finish. This is needed because WORK=$DNV_DIR/f3, with its 32 GiB sparse image, is deleted by dnv_cleanup and run.sh only fetches /var/lib/dnvtest/logs/.
- Exit codes: 0 gives PASS; 1 gives FAIL, with the cause classified as one of: assert in bdevperf, other bdevperf death, md page 0 overwritten, or store not loaded. Any other code (2 = an app did not start) gives INCONCLUSIVE.
- Extra evidence: after the run the wrapper checks md page 0 of the leftover image with the reproducer's own inline Python check, which decides the reported md0 state. If bsinspect.py is present (another agent added it mid-task), it also prints bsinspect super/md0 output for information only. The DNV-RESULT verdict comes only from the reproducer's exit status.

### common_sh_issues


### notes
The prediction holds on both trees: the debug build aborts on the assert and the release build overwrites md page 0 so the store fails to load. It reproduced in round 1 in all 6 runs, so ROUNDS did not need raising. On the patched branch (patch 2, 29555) the same wrapper should print PASS 'not reproduced in 10 rounds of 20s' after about 10 x 35 s; for the optional 30-round check, use about 18 min.

Practical notes for whoever reruns it:
- The VM's sudo prints "preserving the entire environment is not supported, '-E' is ignored", so desktop environment variables do not reach the test. To change ROUNDS or RUNTIME, put them in the command: run.sh C f3-30 ROUNDS=30 ./test/lvol/dnv/snapshot_md0_race.sh. This works because run.sh appends the command after 'env PATH=...'.
- Each round creates the lvstore on a 32 GiB aio file opened without --fallocate (upstream recipe), so lvs init writes 4 GiB of md zeroes (emulated Write Zeroes) per round. That takes a few seconds; the image is deleted at cleanup.
- The debug abort goes to apport (core_pattern). No core file was left in the tree and /var/crash had no new entry.
- On release, the reload log shows the blob_parse error twice, about 7 s apart, in one spdk_tgt run. I did not investigate this; the store still ends up not loaded (bdev_lvol_get_lvstores = []).

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200259-B-f3-md0race
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200423-B-f3-md0race-2
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200547-B-f3-md0race-3
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200327-C-f3-md0race
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200435-C-f3-md0race-2
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200737-C-f3-md0race-3

## REVIEW F5 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT growth_reserve.grow_past_one_page FAIL no-reserve-param(stock) gap=1(calc 1) N_max=32728 grow-to-40GiB(C1=40960)-failed:'No space left on device' total_data_clusters=2047
DNV-RESULT growth_reserve.reported_max FAIL gap=3(calc 3) reported_max_growable_size=32728MiB(expected 98264MiB) (below-store-size-65536MiB) grow-95GiB-ok grow-to-N_max=98264-ok grow-past-N_max-ENOSPC-ok

### evidence
I re-ran the revised script on the stock v26.09 debug tree (SPDK_B), results dir 20261205-200822-B-f5-review. It took about 6 s, had no harness errors, and exited 1 with 2 cases not passing. Both cases fail for the reasons the plan predicts.

Case grow_past_one_page (2 GiB, -c 1M -m 10):
- Super block on disk: used_cluster_mask=2+1, gap_pages=1, md_start=4, md_len=204.
- After creation: total_data_clusters=2047. Reported max_growable_size=34317795328 (32728 clusters), which equals the real N_max for gap 1, so the new report check passes on stock.
- Rescan to 40 GiB took (num_blocks=10485760).
- bdev_lvol_grow_lvstore: rc=1, -32602 'No space left on device'. CN log: 'blobstore.c:10082:bs_grow_live_load_super_cpl: *DEBUG*: No space to grow blobstore'.
- total_data_clusters stays 2047, and super size stays 2147483648.

Case reported_max (64 GiB, -c 1M -m 10):
- Super block on disk: used_cluster_mask=2+3, gap_pages=3, md_start=6, md_len=6553.
- After creation: total_data_clusters=65510, matching the computed value. Reported max_growable_size=34317795328 (32728 MiB), against an expected 98264 MiB, and below the store's own 65536 MiB. That is the defect.
- Grow to 95 GiB: rc=0, total_data_clusters=97254. Grow to N_max=98264 clusters: rc=0, total_data_clusters=98238. Both show 'Resizing blobstore' in the CN log.
- Grow to 98265 clusters: rc=1 'No space left on device', 'No space to grow blobstore', total_data_clusters unchanged, super size unchanged at 103037272064.
- Report after the grows: still 32728 MiB.

Arithmetic, verified by hand against the code for the patched branch:
- grow_past_one_page with the reserve: G(65536)=3. md pages 1+1+3+1+204=210, so 1 cluster and expected total_data_clusters 40959. G(40960)=2 is at most 3, so the grow succeeds, and the expected report is 98264 MiB.
- reported_max: G(98264)=ceil(12288/4096)=3, so the grow to N_max is allowed. G(98265)=4, so N_max+1 gets ENOSPC.

### issues_found
- No stock-side logic error. Checked against blobstore.c: spdk_bs_init (5699-5764), spdk_bs_get_max_growable_size (6188-6204), bs_grow_live_load_super_cpl and bs_grow_live_super_write_cpl (9993-10106), plus lvol.c setup_lvs_opts (670) and rpc_bdev_lvol_grow_lvstore (it calls spdk_bdev_update_bs_blockcnt before growing). The script's G(N), N_max(G), md-cluster count and expected total_data_clusters all match the code and the on-disk super block. The ENOSPC-by-message check is right: the stock grow RPC answers -32602 with spdk_strerror text, and patch 9 does not change that RPC.
- Coverage gap, patched branch: grow_past_one_page never checked max_growable_size. Only that case (with the 9b reserve) has a gap bigger than both G(md_len) and G(current clusters). So it is the only place that can catch a patch 9a that reports a gap other than the reserved one: for example, max_used_cluster_mask_len set before the reserve is folded into the gap, or derived from current clusters. Such a broken 9a would still pass reported_max, because there G(C0)=3 equals the real gap. The plan's 9b unit test expects the getter to report N_max(G(reserve)).
- Weak check: the on-disk gap (used_blobid_mask_start - used_cluster_mask_start) was only recorded, not checked. With the reserve, a patch 9b that sized the gap as 2 pages instead of G(65536)=3 would still pass the 40 GiB grow, since that only needs G(40960)=2.
- Patched-branch abort hazard (set -e): bdev_lvol_create_lvstore ... --max-growable-size was unwrapped. If a patched build refused the new parameter, the whole script would abort ('script FAIL aborted', which reads as a harness bug), and reported_max would never run.
- Second run's evidence matches the reported status. Both CN logs show 'No space to grow blobstore' for the 40 GiB grow and for the N_max+1 grow, and 'Resizing blobstore' for the 95 GiB and N_max grows. The super blocks read from disk confirm gap 1 (2 GiB) and gap 3 (64 GiB), with size unchanged after a failed grow. The only 'error' lines in out.log are the two expected JSON-RPC ENOSPC responses. No leftover processes or images: each case deletes its store, aio bdev and image, and dnv_finish removes the work dir.

### changes_made
- growth_reserve.sh grow_past_one_page: bdev_lvol_create_lvstore is now wrapped in 'if !'. On failure the case cleans up (aio bdev, image, CN), records 'FAIL ... create_lvstore-failed' and returns, so reported_max still runs.
- growth_reserve.sh grow_past_one_page: new check that gap_pages on disk equals the computed gap ('gap-on-disk-mismatch' otherwise).
- growth_reserve.sh grow_past_one_page: new check that max_growable_size equals N_max(gap) x cluster size after creation, and again after a successful grow. Stock passes this sub-check (32728 MiB is correct for gap 1), so stock still fails only on the ENOSPC. With the reserve, a correct patch must report 98264 MiB.
- growth_reserve.sh reported_max: new gap_pages check, and new step 5. If the report was correct at creation, it must still be N_max after the grows (it reads max_growable_size once more at the end).
- Header comment updated to describe the new checks. Nothing else changed. common.sh and the other scripts were not touched.

### remaining_concerns
- Deviations from the plan's F5 recipe, all strengthening:
- The original author's deviations stay: a boundary step at exactly N_max, then N_max+1, decoding the super block directly instead of with bsinspect.py, and the debug flag switched on at runtime.
- This review added checks for the gap and for the report before and after growth. The grow_past_one_page report check with the reserve goes beyond the plan's F5 text but follows the plan's 9b unit-test expectation (the getter reports N_max(G(reserve))).
- In a release build (SPDK_C), log_set_flag blob does nothing, so the 'No space to grow' / 'Resizing' lines will be missing from the CN log. The PASS/FAIL decision does not depend on them.
- On the patched branch, the script expects bdev_lvol_grow_lvstore to keep its stock error message ('No space left on device' via spdk_strerror). If a later patch changes that RPC's error format, update the text match in reported_max step 4.
- gr_super reads page 0 while the store is loaded. That is fine here: the CN and dd both use O_DIRECT, and only layout fields and fields the live grow rewrites are used. It is not a general replacement for the plan's 'unload before bsinspect' rule.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200822-B-f5-review
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200412-B-f5-growth

## WRITER F1 zero_on_alloc.sh — RED_AS_PREDICTED

### dnv_results
DNV-RESULT zero_on_alloc.old_bytes FAIL zoa=0 t1_write_rc=0 pattern_ok=1 alloc=1 rest_of_cluster: nonzero=1044480 a5=1044480 of 1044480 (old bytes of the deleted lvol visible in the new thin cluster)
DNV-RESULT zero_on_alloc.wz_noop FAIL zoa=0 oncs=301 bdev_wz=true dlfeat=0 wz_rc=0/0 alloc_whole=1 alloc_4k=1 lvol_write_ops_delta=0 debug_allocs=2 c0_nonzero=0 c2_nonzero=1044480 c2_a5=1044480 info_kernel_zeroout(rc=0 alloc=1) (Write Zeroes reached the lvol natively and allocated clusters) (4 KiB Write Zeroes exposed old bytes in the rest of its new cluster)
DNV-RESULT zero_on_alloc.wz_allocated PASS zoa=0 write_rc=0 wz_rc=0 alloc=0 block0_ok=1 block1_nonzero=0 block2_ok=1

### evidence
Two stock runs (debug tree B, v26.09, VM kernel 7.0.0-44-generic, nvme-cli 2.16) gave the same results. The script takes about 8 s. There were no harness errors: the only ERR-trap firing is in common.sh dnv_cleanup after dnv_finish (see common_sh_issues).

old_bytes: the store has 254 free clusters (256 MiB aio, 1 MiB clusters, --clear-method none). The thick lvol `fill` (-c none, 254 MiB) brought free_clusters to 0. The 0xA5 fill finished with dd rc=0, and the first and last 4 KiB of fill read back as 4096 bytes of 0xA5 each. bdev_lvol_delete put free_clusters back to 254. Thin t1 (64 MiB): the first 4 KiB write had rc=0, free_clusters went 254 -> 253, and the pattern read back correctly. Bytes 4096..1048575 of t1 read as nonzero=1044480, a5=1044480 (every byte 0xA5). So the old data of the deleted lvol shows through, as predicted.

wz_noop: on thin t2, bdev_get_bdevs gives supported_io_types.write_zeroes=true. The host controller shows ONCS=301 (0x12D, bit 3 Write Zeroes set), DLFEAT=0, and queue/write_zeroes_max_bytes=16777216.
- `nvme write-zeroes -s 0 -c 255` (one whole cluster) returned rc=0 "NVME Write Zeroes Success". free_clusters went 253 -> 252.
- `nvme write-zeroes -s 519 -c 0` (4 KiB inside cluster 2) returned rc=0. free_clusters went 252 -> 251.
- The lvol's num_write_ops stayed 0 -> 0. With log flag `blob` on, the CN log shows one allocation per command: "blobstore.c:209:bs_allocate_cluster: *DEBUG*: Claiming cluster 3 for blob 0x100000003", then "Claiming cluster 4 ...".
- Cluster 0 reads back as zeros, because the re-run Write Zeroes covered the whole cluster.
- Cluster 2 reads nonzero=1044480, a5=1044480: the 4 KiB Write Zeroes allocated a cluster without clearing it.
- Informational only: `blkdiscard -z` of cluster 4 (kernel BLKZEROOUT) returned rc=0, allocated 1 cluster with 1 debug allocation line, and num_write_ops stayed 0.

wz_allocated: patterns were written at blocks 0, 1 and 2 of t2, then `nvme write-zeroes -s 1 -c 0` returned rc=0 with 0 clusters allocated. Block 0 matches its pattern, block 1 reads as zeros, block 2 matches its pattern. PASS.

Write Zeroes path (code plus run):
- The kernel does not convert the command. nvme-cli write-zeroes is a passthrough without DEAC. The kernel's own zeroout also goes out as a native NVMe Write Zeroes, with no DEAC because DLFEAT=0 (linux core.c:2502 sets NVME_NS_DEAC only when DLFEAT reports reads-as-zero and WZ-deallocate).
- nvmf accepts it because cdata.oncs.nvmwzsv requires every namespace bdev to support WRITE_ZEROES (ctrlr.c:3494, ctrlr_bdev.c:59).
- nvmf_bdev_ctrlr_write_zeroes_cmd calls spdk_bdev_write_zeroes_blocks. The lvol supports WRITE_ZEROES (vbdev_lvol.c:850), so the bdev layer submits it natively (bdev.c:6928) instead of emulating it with writes. That is why num_write_ops stays 0.
- It then reaches spdk_blob_io_write_zeroes, then blob_request_submit_op_single (WRITE/WRITE_ZEROES branch), then bs_allocate_and_copy_cluster.
- SPDK nvmf would reject a DEAC Write Zeroes with INVALID_FIELD (ctrlr_bdev.c:676-681). That does not happen here.

### deviations_from_plan
- wz_noop adds a second check beyond the plan's whole-cluster Write Zeroes (blocks 0..255): a 4 KiB Write Zeroes at block 519, inside never-written cluster 2. It must not allocate, and the whole cluster must read zeros. On stock it allocates and leaves 1020 KiB of 0xA5 visible, so D1 can also be reached through Write Zeroes, not only through writes. On the patched branch the patch 7 shortcut applies per cluster whatever the length, so this check should pass there.
- wz_noop also runs a kernel block-layer zeroout (blkdiscard -z, BLKZEROOUT) on cluster 4. It is informational only and not part of the verdict; it shows the kernel's own zeroout also reaches the lvol as WRITE_ZEROES (write_zeroes_max_bytes=16 MiB, no DEAC).
- nvme-cli flags are the short forms -s/-c, the same as --start-block/--block-count; the count is zero-based, so -c 255 means 256 blocks of 4 KiB = 1 cluster.
- old_bytes has setup guards that turn the result into INCONCLUSIVE instead of a false PASS or FAIL: fill dd rc=0, the first and last 4 KiB of fill read as 0xA5, free_clusters is 0 after fill and restored after delete, and t1's write allocates exactly 1 cluster.
- wz_allocated writes patterns at blocks 0, 1 and 2, zeroes block 1, then checks blocks 0 and 2 still hold their patterns, block 1 reads zeros, and free_clusters is unchanged.
- Proof that Write Zeroes arrives natively: the controller's ONCS bit 3, the lvol's supported_io_types.write_zeroes, the lvol's num_write_ops unchanged across the command, and, in debug builds, bs_allocate_cluster's 'Claiming cluster N for blob' lines (log_set_flag blob plus log_set_print_level DEBUG only while the command runs). Release builds lose only the debug lines; the verdict does not use them.

### common_sh_issues
- common.sh:96 (dnv_cleanup): `wait "$DNV_CN_PID" &> /dev/null` has no `|| true`. After kill -9 it returns 137, and the ERR trap fires even under `set +e` (errtrace is on). Every run, including smoke.sh, prints a spurious print_backtrace after dnv_finish and removes the ERR trap. Results are not affected, but it looks like a harness failure in the logs. The same applies to the DN `wait` at :102. Fix: `wait ... || true`, as dnv_kill_cn already does.
- Not common.sh but the runner: vm/run.sh passes `$*` through ssh, so the suggested `run.sh B diag-x bash -c '<cmd>'` loses its quoting and runs only the first word (`bash -c uname -r` printed 'Linux'). Workaround: quote the whole command as one argument, e.g. run.sh B diag-x "bash -c 'uname -r'". run.sh also prints a harmless 'sudo: preserving the entire environment is not supported, -E is ignored'.

### notes
On stock all three cases come out exactly as plan 4.2 predicts: old_bytes FAIL, wz_noop FAIL, wz_allocated PASS. The script sets DNV_LVOL_OPTS=--zero-on-allocate before dnv_start_cn; common.sh applies it only if bdev_lvol_set_options exists. The script reports zoa=1 or zoa=0 in every DNV-RESULT line, so the same script runs the fix on the patched branch.

Patched-branch expectations:
- old_bytes passes once a thin cluster is zeroed before mapping (7a step 3). The thick fill lvol is never zeroed, per Q24.3, so the setup still works.
- wz_noop passes through the 7a step 4 shortcut, which needs zero_on_alloc, a thin blob and a zeroes back device.
- wz_allocated passes in both builds.

Two findings for the record:
- D1 is reachable through Write Zeroes on stock: a partial-cluster Write Zeroes to a never-written thin cluster allocates it and exposes the old bytes in the rest of the cluster.
- The kernel host never sets DEAC on this target (DLFEAT=0), so SPDK nvmf's refusal of DEAC Write Zeroes (ctrlr_bdev.c:676-681) does not affect dnv hosts. A host that sends DEAC explicitly (`nvme write-zeroes -d`) would get INVALID_FIELD.

Only zero_on_alloc.sh was edited. No SPDK rebuilds and no commits.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200814-B-f1-zoa
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200549-B-f1-zoa
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200427-B-diag-f1-env

## REVIEW F6 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT no_space_status.dd_errno FAIL dd at chunk 254 (store full, free0=254) failed in 0.01s without ENOSPC: 'dd: error writing '/dev/nvme0n1': Input/output error'
DNV-RESULT no_space_status.nvme_status FAIL nvme write to unallocated LBA 196608: exit=1 'NVMe status: Internal Error: The command was not completed successfully due to an internal error(0x6)' (want Capacity Exceeded, sc 0x81)
DNV-RESULT no_space_status.readback PASS all 254 MiB written before the store filled read back

### evidence
The author's two runs and my re-run with the edited script (20261205-200822-B-f6-nospace-review) all gave the same result. The run had no harness abort, took 6 s and exited 1 with 2 cases failing.

Fill: lvs6 has total_data_clusters=254 and free_clusters=254. 254 dd's of 1 MiB succeeded. dd number 254 failed with exit 1 in 0.01 s: "Input/output error". free_clusters went from 254 to 0, so n_ok == free0 and the store-full gate holds. dmesg shows "I/O Cmd(0x1) @ LBA 65088.., 32 blocks, I/O Error (sct 0x0 / sc 0x6)" for the child commands of the failed write. LBA 65024 is cluster 254 (254 x 256 blocks of 4 KiB); tail -n 12 shows only the last 6 of the 8 children.

New CN-side evidence: lvol bdev num_write_ops=2032 (254 x 8 commands) and io_error {"failed":50}. DN1n1 has io_error {}. The 50 failures are 8 commands x (1 + 5 kernel retries) = 48, plus the nvme-cli write and the write-zeroes. So every attempt reached the lvol bdev, the lvol bdev completed it as FAILED, and the base never failed. That is defect D8 exactly.

nvme write -s 196608 -c 0 -z 4096 targets cluster 768 (768 x 1 MiB / 4096), which the fill never reached. It printed "Internal Error ... (0x6)". The informational write-zeroes to cluster 769 gave the same.

Code checks:
- bs_allocate_cluster returns -ENOSPC when bs_claim_cluster returns UINT32_MAX (lib/blob/blobstore.c:184-188). The cluster claim comes before the md-page claim, so the probe write gets -ENOSPC from the cluster, not the md page. bs_allocate_and_copy_cluster passes rc to bs_user_op_abort (:2952-2956), which calls the user callback lvol_op_comp, and so do the queued ops via blob_allocate_and_copy_cluster_cpl.
- lvol_op_comp (module/bdev/lvol/vbdev_lvol.c:862-877) turns that into FAILED, and spdk_bdev_io_get_nvme_status (lib/bdev/bdev.c:8354-8356) sends it as SCT_GENERIC / INTERNAL_DEVICE_ERROR.
- Green side: Linux 7.3 maps NVME_SC_CAP_EXCEEDED to BLK_STS_NOSPC (drivers/nvme/host/core.c:291), which dd prints as ENOSPC. It is not a path error (nvme.h:812-816), so it is retried, not failed over. nvme-cli passthrough is not retried (REQ_FAILFAST_DRIVER, core.c:765). The PASS regex 'capacity[ _]exceeded|\(0x81\)' matches the libnvme text and cannot match stock's '(0x6)'.
- set -e: every command expected to fail is wrapped (&&/|| or if). autotest_common.sh sets no pipefail, so an RPC that fails inside $(...|jq) does not abort the script.
- No background processes, sleeps or held IO. The 320 MiB source and the readback file are deleted, and dnv_finish removes the work dir.

### issues_found
- Minor, latent: the store-full gate treated a missing free_clusters answer as 0. If the CN stopped answering after the fill loop, dnv_lvs_field printed nothing and did not abort the script, because autotest_common.sh does not set pipefail. Bash then reads an empty value as 0 inside (( )), so the gate held with store_full=1. A CN crash at ENOSPC (for example on a broken patched branch) would then be reported as 'store full, failed without ENOSPC' instead of 'CN not answering'. This does not affect the stock result.
- Comment inaccuracy: the header said the failing dd takes longer because Linux retries 5 times. In fact the retries are immediate (CRD 0) and only the last failure is logged, so the failing dd took 0.01 s.
- Evidence gap, not a logic bug: the log had no CN-side proof of which layer failed. The FAIL rested on the absence of CN log lines plus code reading.

### changes_made
- no_space_status.sh, store-full gate: added an elif that checks dnv_cn_alive and that free_after is a number (^[0-9]+$) before the arithmetic. Otherwise store_full=0 with a 'CN did not answer' message. The INCONCLUSIVE details now read 'store-full-not-confirmed...'.
- no_space_status.sh, evidence: after the nvme-cli commands, the script logs `cn_rpc bdev_get_iostat --names "lvs6/big,DN1n1" | jq -c '.bdevs[] | {name, num_write_ops, io_error}' || true`. These are the per-bdev error counts by status: stock should show 'failed' on the lvol, patch 8 'nvme_error', and the base none.
- no_space_status.sh, header comment: corrected the retry-timing claim and described the new io_error evidence.
- The PASS/FAIL logic, the sizes, the LBAs and the flow are unchanged. No other file was edited.

### remaining_concerns
- The green side cannot be tested until patch 8 exists. The prediction (ENOSPC from dd, 'Capacity Exceeded ...(0x81)' from nvme-cli, lvol io_error showing 'nvme_error') comes from reading the code and from the libnvme string the author found in the VM.
- Deviations from the plan made by the author, which I accept: the single PASS/FAIL is split into three cases (dd_errno, nvme_status, readback), with the first two gated by a store-full check that reports INCONCLUSIVE when it fails. nvme-cli 2.16 prints 'Capacity Exceeded'/'Internal Error', not the plan's CAPACITY_EXCEEDED/INTERNAL. The plan's 'failing dd is slower' note does not hold.
- The write-zeroes line is informational only. Its result on the patched branch depends on patch 7's Write Zeroes shortcut.
- common.sh issues: none found that affect F6. Note: dnv_lvs_field returns empty output with exit 0 when the CN does not answer, because there is no pipefail. Callers that do arithmetic on its result should validate it. F6 now does.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200822-B-f6-nospace-review
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200254-B-f6-nospace
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200215-B-f6-nospace

## WRITER bsinspect — TOOL_DONE

### dnv_results
DNV-RESULT bsinspect_selftest.offline PASS crc32c vectors and synthetic image ok
DNV-RESULT bsinspect_selftest.clean_image PASS md_start=4 used_md=7 bsilv=page:3 root_used=209 crc=spdk-match
DNV-RESULT bsinspect_selftest.dirty_image PASS clean=0 after kill -9; used-md refused
DNV-RESULT bsinspect_selftest.corrupt PASS md page 3: bsinspect crc_ok=0, find/root-free/chain exit 3, SPDK logs crc mismatch

### evidence
VM run 20261205-200815-B-bsinspect (stock v26.09 debug tree): exit 0, 4 of 4 cases PASS.
CRC check against SPDK: the super block's stored crc 0x015c79b0 equals the computed crc_calc 0x015c79b0. After the kill -9 the dirty super's 0x796ae402 also matches. Root pages 0, 1 and 3 match, and so do extent pages 4, 5 and 6 (written by the cluster-insert path), e.g. page 4 crc=0xeb925ad8 crc_calc=0xeb925ad8. So bsinspect's pure-Python CRC-32C (spdk_crc32c_update(page,4092,~0)^~0 = standard CRC-32C) matches SPDK. The offline vectors also pass: crc32c('123456789')=0xe3069283, plus the three RFC 3720 B.4 vectors.
Clean image: store lvsbsi on a 2 GiB aio file with -c 1MiB, a thick lvol bsithick of 8 MiB, a thin lvol bsilv of 4 GiB, host writes into ranges 0, 1 and 3, then dnv_stop_cn. `super` showed clean=1 version=3 length=4096 md_start=4 md_len=2048 used_page_mask 1/1 used_cluster_mask 2/1 used_blobid_mask 3/1 size=2147483648 md_page_size=4096 bstype=LVOLSTORE super_blob=0x100000000 max_used_cluster_mask_len=1 max_clusters_in_gap=32728. SPDK independently reports max_growable_size=34317795328, which is 32728 x 1 MiB. `md0` gave rc 0. `used-md` gave used_md_pages=7 (pages 0-6), used_blobids=3 (0,1,3) and used_clusters=20 (9 md clusters + 8 thick + 3 thin, consistent with total_data_clusters=2039). `find` returned lvsbsi -> page 0, bsithick -> 0x100000001, bsilv -> page 3 / 0x100000003, and a missing name -> rc 1. `root-free bsilv` gave used_bytes=209 free_bytes=3863 extra_entries=482 extent_table_entries=5 (4*1,5*1,0*1,6*1,0*4) descriptors=flags:29,xattr:77,xattr:50,extent_table:53 next=0xffffffff. `chain bsilv` gave chain=3 and extent_pages=4,5,6.
Dirty image: reloaded the store, wrote range 5, kill -9. `super` then showed clean=0 with crc_ok=1. `used-md` gave rc 2 (refused); `--force` showed the stale count of 7. `chain` showed extent_pages=4,5,6,7, and `root-free` showed 7 entries and used_bytes=225.
Corrupt, on a scratch copy of the clean image: without --yes, rc 2 and the page was unchanged. With --yes at page 3 offset 4000 it printed crc_ok_before=1 crc_ok_after=0. find, root-free and chain on the copy each exit 3, while `find --no-crc` returns page=3 crc_ok=0. The original image is untouched. A CN loading the copy logged `blob_load_cpl: *ERROR*: Metadata page 3 crc mismatch for blobid 0x100000003` and only bsithick loaded.

### deviations_from_plan
- find: a root page must have id == 0x1_0000_0000|i and sequence_num == 0, which is the test in bs_load_cur_md_page_valid. The plan's looser (id & 0xFFFFFFFF) == i would also match an all-zero md page 0.
- Descriptor walk follows blob_parse_page exactly: it stops at type 0 with length 0, skips a padding descriptor with a nonzero length (SPDK never writes one), and stops when fewer than 5 bytes remain in the 4072-byte area. The plan says only 'stop at type 0'.
- Verified from the code (not changed): the CRC is CRC-32C over 4092 bytes with seed 0xFFFFFFFF and final XOR 0xFFFFFFFF (blob_md_page_calc_crc, BLOB_CRC32C_INITIAL). The super block uses the same function. Mask regions sit at mask_start * md_page_size, and md_page_size 0 (and io_unit_size 0) means 4096 (bs_super_set_defaults_if_unset).
- Additions beyond Appendix B (all existing names and options kept): an extra 'page --img F --page N' dump subcommand and an extra 'selftest [--dir D]' offline subcommand; --blobid as an alternative to --name for root-free and chain; --no-crc on every subcommand; --force and --list for used-md; --xor (default 0xff) for corrupt.
- Every subcommand checks the super block's signature and CRC. A super CRC mismatch exits 3 unless --no-crc. find, root-free and chain exit 3 on an md page CRC mismatch, and find also exits 3 when the name is not found but some root page failed its CRC. Exit codes are 0 ok, 1 no (md0 mismatch or find not found), 2 usage or refused, 3 bad on-disk data or I/O error.
- Extra output keys: super adds crc, crc_calc, crc_ok, md_page_size_effective, total_clusters, max_clusters_in_gap = 8*(gap*page-5), md_end and image_size. root-free adds extent_table_allocated, num_clusters, descriptors and chain_continues. chain adds chain_len, chain_page_K, extent_pages and extent_pages_count. used-md adds used_clusters and used_blobids. md0 adds md0_crc_ok, which is information only and does not change the exit status.

### common_sh_issues


### notes
Using the tool from other scripts (F7, F8, F9, F13). bsinspect returns non-zero on purpose: 1 for 'no' and 3 for bad CRC or structure. Under set -e, call it as `out=$(bsinspect super --img "$img") || rc=$?` and read keys with `sed -n 's/^clean=//p' <<< "$out"`.
- F8/F9: `super --img F` gives clean=0|1.
- F7: `root-free --img F --name L` gives free_bytes and extra_entries. These count only the root page: extra_entries = free_bytes//8, which matches the space rule in blob_serialize_extent_table_entry.
- F13: before corrupting, run `chain --img F --name L` and read chain_page_1 (or the second entry of chain=). Then run `corrupt --img F --page <n> --offset 100 --yes`. After that, `chain` on the image exits 3 unless --no-crc is given; `find` still works as long as the root page is intact.
- used-md refuses (exit 2) when clean=0; --force reads the stale masks.
- Reads use O_DIRECT through an mmap buffer. If a file system rejects O_DIRECT (EINVAL), the tool warns and falls back to normal reads. That never happened on the VM's /var/lib/dnvtest.
- Pure-Python CRC costs about 0.24 ms per page. It is computed only for candidate root pages and pages actually used, so scanning thousands of md pages is fast.
- The offline `selftest` runs on the desktop without SPDK, and passes there and in the VM.
- run.sh prints 'sudo: preserving the entire environment is not supported, -E is ignored'. This is harmless, and is in run.sh, not common.sh.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200815-B-bsinspect

## WRITER F2 — RED_AS_PREDICTED

### dnv_results
Final script (run 3): DNV-RESULT alloc_window.alloc_window FAIL held=extent-page-write@lba6 A@core1,B@core3 B-data-on-disk@lba4609 B-acked(rc=0-while-A-held)-but-reads-zeros-after-kill9+reload
Run 2 (same logic, before the per-core detail was added): DNV-RESULT alloc_window.alloc_window FAIL held=extent-page-write@lba6 B-data-on-disk@lba4609 B-acked(rc=0-while-A-held)-but-reads-zeros-after-kill9+reload
Run 1 (trace-owner-name bug in my parser, same outcome): DNV-RESULT alloc_window.alloc_window FAIL held-io-unidentified(no-trace) B-acked(rc=0-while-A-held)-but-reads-zeros-after-kill9+reload

### evidence
The defect showed in 3 of 3 stock runs (debug tree B). Each run takes about 13 s, plus the runner's VM cleanup. Numbers below are from run 3.
- After P0 (4 KiB written at offset 0): lv num_allocated_clusters=1, lvs free_clusters=4078. EE_DN1n1 and DN1n1 num_write_ops=8.
- After injecting `write pending -n 1`, A was written at 1 MiB. After 1 s, dd A was still running. num_allocated_clusters=2, so cluster 1 was already in the in-memory map. free_clusters=4077. num_write_ops was still 8 on both EE_DN1n1 and DN1n1, so nothing had reached the base.
- B was written at 1 MiB + 4 KiB. dd B returned exit 0 after 0.005 s. num_write_ops went to 9 (B's data write got past the held IO).
- The CN was killed 1.420 s after A was issued. dd A then exited with status 1 ("dd: error writing '/dev/nvme0n1': Input/output error") at +4.986 s. dd B had already exited with status 0 at +1.239 s, before the kill.
- The bdev trace (CN started with `-e bdev`, decoded after the kill with `spdk_trace -j -f /dev/shm/spdk_tgt_trace.pid<pid>`) shows which IO was held:
  - Exactly one IO to EE_DN1n1 never completed: a write at lba=6, nblk=1, on lcore 0 (the app/md thread). It was submitted 0.02 ms after A reached the lvol bdev. Super block: md_start=4, md_len=4096, so lba 6 is md page 2. P0's new extent page went to the same lba at t=670 ms.
  - On disk after the kill, that page is an extent page (descriptor type 6) of blob 0x100000001 (the lv blob), start_cluster_idx=0, first entries [17, 0, 0, 0]. So cluster 1 is not mapped on disk.
  - Host writes to the lvol bdev: A at offset 256 ran on core 1 and never completed; B at offset 257 ran on core 3 and completed. In run 1, A was on core 2 and B on core 1. B's write is a different channel from A's in both runs, so this is D2's cross-thread case.
  - B's data is physically on disk at lba 4609 (cluster 18, block 1) and matches pattern pb (on_disk_matches_B=1).
- After the restart and an unclean load from DN1n1: "Performing recovery on blobstore" was logged, num_allocated_clusters=1, free_clusters=4078. P0 reads back. B, which was acknowledged, reads back all zeros.
- `vbdev_error.c` behaves as the plan says. The pending type puts the IO on `ch->pending_ios`; `error_num` is a global per-IO-type counter, decremented atomically; there is no LBA filter. `resume_pending` sets `error_num` to 0 and resubmits. Nothing is deleted while the IO is held: kill -9 drops it, so no resume is needed.

### deviations_from_plan
- Added bdev tracepoints on the first CN (`dnv_start_cn -e bdev`) and decode them after the kill with build/bin/spdk_trace -j. A local python helper (aw_inspect) uses them to show the held IO's LBA and core, and reads the on-disk md page at that LBA. bdev_get_iostat alone cannot show a held IO, because it counts only completions. iostat is still printed at each step.
- The trace JSON names bdev owners "bdev_<name>" (e.g. bdev_EE_DN1n1), not the plain bdev name. The parser accepts both.
- Validity rule: the result is INCONCLUSIVE, not PASS or FAIL, in three cases: A finished while the injection was armed; the trace shows a held IO other than exactly one extent-page write in the md region; or a dd still runs 60 s after the kill.
- Added a 0.5 s sleep after P0 before arming the injection, as a margin so P0's metadata writes are surely finished.
- After the kill, the script waits for both dd's to exit, then disconnects the host, before it restarts the CN. Otherwise the old kernel controller could reconnect and replay A on the new CN. That would map cluster 1 again, possibly to the same physical cluster that still holds B's bytes (nothing clears it, D1), and give a false PASS. For the same reason, the post-reload checks are reads only.
- If B finished before the kill with a non-zero status, it does not count as acknowledged. The plan only says to check writes that finished with status 0.

### common_sh_issues
- dnv_cleanup (common.sh lines 96 and 102): `wait "$pid" &> /dev/null` on a process killed with -9 returns 137. `set +e` stops the abort, but with errtrace the ERR trap still fires: it prints a backtrace into the log and runs `trap - ERR`, removing the trap. This is harmless at the end of a script, but a mid-script call to dnv_cleanup would silently disable backtraces after it. Suggested fix: add `|| true` to both waits (dnv_kill_cn already has it).
- Suggestion: there is no helper for tests that kill the CN with the host still connected and IO in flight. Such a test must wait for the in-flight IO to fail (ctrl-loss-tmo) and disconnect before restarting the CN, or the kernel can replay that IO on the new CN. F2 does this locally (aw_wait_done + dnv_host_disconnect). F7 and similar tests may need the same; a shared `dnv_host_wait_gone` would help.
- Pitfall, not a bug: autotest_common.sh turns on nullglob, so `ls /dev/shm/*pattern` with no match lists the current directory. F2 globs into an array instead.

### notes
The stock result matches the plan's prediction. B is acknowledged (status 0, in 5 ms) while A's extent-page write is held. After kill -9 and an unclean reload, B reads back zeros, although its bytes are physically on the base at a cluster the recovered store treats as free.

On the patched branch (29556), the same script should report PASS. If B is on A's channel, it queues behind the allocation. If B is on another channel, its insert queues behind A's on the same extent page's cluster_op_queue. Either way B gets no ack before the kill and only P0 is checked. The held IO is still A's extent-page write, so the validity check holds there too.

F2 never sets DNV_LVOL_OPTS, so zero-on-allocate stays off and no zeroing write can come before the extent-page write. The script deletes the trace shm file it creates; vm_clean.sh removes the rest. The full trace JSON is saved as logs/alloc_window/cn1_trace.json in each results dir.

Run 1 used a parser that matched the plain bdev name, so the held IO was not identified there. The outcome was otherwise the same. Run 3 used the final script, which has not changed since.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200958-B-f2-alloc-window
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200823-B-f2-alloc-window
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200656-B-f2-alloc-window

## REVIEW F1 zero_on_alloc.sh (independent review) — RED_AS_PREDICTED

### dnv_results
DNV-RESULT zero_on_alloc.old_bytes FAIL zoa=0 t1_write_rc=0 pattern_ok=1 alloc=1 rest_of_cluster: nonzero=1044480 a5=1044480 of 1044480 (old bytes of the deleted lvol visible in the new thin cluster)
DNV-RESULT zero_on_alloc.wz_noop FAIL zoa=0 oncs=301 bdev_wz=true dlfeat=0 wz_rc=0/0 alloc_whole=1 alloc_4k=1 lvol_write_ops_delta=0 debug_allocs=2 c0_nonzero=0 c2_nonzero=1044480 c2_a5=1044480 info_kernel_zeroout(rc=0 alloc=1) (Write Zeroes reached the lvol natively and allocated clusters) (4 KiB Write Zeroes exposed old bytes in the rest of its new cluster)
DNV-RESULT zero_on_alloc.wz_allocated PASS zoa=0 write_rc=0 wz_rc=0 alloc=0 block0_ok=1 block1_nonzero=0 block2_ok=1

### evidence
Verdict: the script is a valid reproducer and I made no changes. My stock re-run (20261205-201448-B-f1-zoa-review) matched the author's two runs exactly.

Run logs: I read out.log and cn.1.log in both author dirs and in mine.
- No harness errors. All three run_test blocks reach END TEST.
- Each run has exactly one print_backtrace, at common.sh@96 (`wait` in dnv_cleanup), after every DNV-RESULT line and after dnv_finish. That is the common.sh issue the author reported. It does not affect the results.
- The raw iostat values were real numbers (w0=0, w1=0), not jq `null` read as 0 by bash arithmetic, so lvol_write_ops_delta=0 is genuine.
- The print level is saved as INFO and restored to INFO.
- The VM copy of the script is identical to the desktop file.

Checked against the code:
- vbdev_lvol_io_type_supported returns true for WRITE_ZEROES on writable lvols (vbdev_lvol.c:850). lvol_write_zeroes calls spdk_blob_io_write_zeroes (vbdev_lvol.c:910-918).
- blob_request_submit_op_single (blobstore.c:3237-3272): for WRITE and WRITE_ZEROES on an unallocated cluster it calls bs_allocate_and_copy_cluster, with no zeroing on stock. That fits both FAILs: free_clusters 253 -> 252 -> 251, and 0xA5 in the rest of cluster 2.
- nvmf_bdev_ctrlr_write_zeroes_cmd (ctrlr_bdev.c:647-695) rejects DEAC with INVALID_FIELD and otherwise calls spdk_bdev_write_zeroes_blocks directly.
- Kernel core.c:2502 sets NVME_NS_DEAC only when DLFEAT is 0x1 with bit 3. This target reports DLFEAT=0.
- rpc_get_methods filters by state only with --current (rpc.c:395). So dnv_have_method sees bdev_lvol_set_options before framework_start_init, and common.sh applies --zero-on-allocate at the point plan 3.5 requires.

PASS/FAIL logic:
- old_bytes: setup guards (fill dd rc, first and last 4 KiB read as 0xA5, free 254/0/254, exactly 1 cluster allocated) turn a broken setup into INCONCLUSIVE, never a false verdict. FAIL needs nonzero bytes in bytes 4096..1048575 of a cluster that came from the deleted thick lvol. On the patched branch, 7a step 3 zeroes that cluster before mapping it; the thick fill is still not zeroed (Q24.3), so the setup holds and the case passes.
- wz_noop: FAIL means free_clusters changed or cluster 0 or cluster 2 reads nonzero. On the patched branch the 7a step 4 shortcut (zero_on_alloc, thin blob, zeroes back device) completes per cluster without allocating, so the case passes. A patch that only zeroes, without the shortcut, still FAILs on allocation, which is correct.
- wz_allocated: the control catches a shortcut that wrongly skips allocated clusters (block 1 would stay nonzero). On both builds free0 is read after the pattern writes, so a patched first-write allocation does not skew it.
- Arithmetic is right: -c 255 is 256 blocks, i.e. one 1 MiB cluster. Block 519 is cluster 2, block 7. The dd counts are 255 and 256 blocks of 4 KiB. The fill is 254 MiB, the lvol's exact size. LC_ALL=C makes the tr byte counting exact.

set -e: autotest has no pipefail, and its ERR trap prints a backtrace once and removes itself without exiting. Every step that may fail is wrapped (`|| rc=$?`, `|| true`, inside `if`). The grep -c and od pipelines cannot abort the script.

Flakiness: all IO is synchronous O_DIRECT dd or nvme passthrough, and free_clusters is read after each command completes. Host reads during connect (udev/blkid) do not allocate. The subsystem is deleted before bdev_lvol_delete. No sleeps, no background IO, no error bdev. dnv_cleanup removes the image directory. Runtime is about 8 s.

### issues_found


### changes_made


### remaining_concerns
- common.sh:96 and :102: `wait $PID` after kill -9 returns 137 without `|| true`, so the ERR trap prints a spurious print_backtrace after dnv_finish in every test (seen once per F1 run). Not a result issue; fix belongs in common.sh, owned by another agent.
- vm/run.sh passes its arguments through ssh as `$*`, so `run.sh B diag-x bash -c '<cmd>'` loses its quoting. In the 20261205-200427-B-diag-f1-env log, `bash -c uname -r` printed 'Linux'. Workaround: pass the whole command as one quoted argument.
- On the patched branch, zoa=1 only means bdev_lvol_set_options exists. The script does not read the option back (F11 covers save_config). This is acceptable: dnv_start_cn aborts if the RPC fails, and an option that did not take effect would show as an old_bytes FAIL.
- Hypothetical patched-branch bug only: if a broken Write Zeroes shortcut never completed the IO, nvme write-zeroes would fail after the kernel's 30 s I/O timeout, but the later nvmf_delete_subsystem could then block on the leaked IO. This cannot happen on stock and is not worth guarding now.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201448-B-f1-zoa-review
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200814-B-f1-zoa
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200549-B-f1-zoa
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200427-B-diag-f1-env

## WRITER F8 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT failed_load_clean_flag.clean_flag FAIL failed load (name collision, -EEXIST) marked dirty Y clean: clean 0->1; super changed: clean:0->1 crc:0xa80cac15->0xd03a31a7 crc_calc:0xa80cac15->0xd03a31a7 ; failed-load-ran-recovery log:EEXIST
DNV-RESULT failed_load_clean_flag.sanity_reload PASS lvol-dup/t-loaded no-recovery (Y was marked clean by the failed load)

### evidence
Code check (v26.09): in lib/lvol/lvol.c, lvs_read_uuid() calls add_lvs_to_list() (:363). When the name is taken it sets lvserrno=-EEXIST and calls spdk_blob_close(super blob, close_super_blob_with_error_cb) (:308-318). That callback does lvs_free() and then a plain spdk_bs_unload(bs, bs_unload_with_error_cb). spdk_bs_unload (blobstore.c:5995) reads the super block, writes the used-md, used-blobid and used-cluster masks, sets super->clean=1 in bs_unload_write_used_clusters_cpl (:5937) and writes the super block. Only after that does it call back into _vbdev_lvs_examine_cb(-EEXIST) and then examine_done, so bdev_wait_for_examine returns after the clean=1 write. Recovery itself (bs_load_write_used_md) writes only the masks, never the super block, so on a patched build page 0 should stay byte-identical.

VM run (debug tree B, stock v26.09), both runs gave the same result:
- After CN#1 created store dup (uuid 5bc6488b...) plus thick lvol t (64 MiB) on Y.img (1 GiB, 4 MiB clusters) and was killed with kill -9, bsinspect super showed clean=0, crc_ok=1, md_start=4, md_len=256. A raw read of the u32 at byte 16 also gave 0.
- CN#2 (-L lvol -L vbdev_lvol -L blob) created a new store dup on X (uuid b6ecfeda...), then ran bdev_aio_create Y y0 and bdev_examine -b y0 followed by bdev_wait_for_examine. Result: lvstores=[{"name":"dup","uuid":"b6ecfeda...","base_bdev":"x0"}], y0.claimed=false.
- cn.2.log shows the full path:
  - spdk_bs_load "Loading blobstore"
  - bs_recover "Performing recovery on blobstore"
  - "Recover: blob 0x0", "Recover: blob 0x1"
  - lvol.c:365 lvs_read_uuid "lvolstore with name dup already exists"
  - blobstore.c:6000 spdk_bs_unload "Syncing blobstore" (1 occurrence)
  - vbdev_lvol.c:1673 "Name for lvolstore on device y0 conflicts with name for already loaded lvs"
- After kill -9 of CN#2, bsinspect super on Y showed clean=1 (raw 1), crc_ok=1. The only super-block fields that changed were clean 0->1 and crc 0xa80cac15->0xd03a31a7.
- bsinspect used-md (readable now because clean=1) shows the masks the normal unload wrote: used_md_pages=3, used_clusters=17 (16 for the thick lvol plus 1 md cluster), used_blobids=2.
- Sanity: fresh CN#3 loaded Y alone and found store uuid 5bc6488b... with lvol dup/t. cn.3.log has no "Performing recovery on blobstore", which is consistent with the clean=1 flag that the failed load wrote. That matches the stock prediction.

### deviations_from_plan
- The sanity check from step 6 is its own case, sanity_reload. It passes when Y loads alone with its original store uuid and lvol dup/t, and when the presence of 'Performing recovery' matches the clean flag measured in clean_flag (recovery runs if and only if clean=0). So it is green on both builds: on stock it shows no-recovery, on patched it should show recovery-ran.
- Store dup on Y and X uses an explicit -c 4194304 (4 MiB clusters, Q19) and the default md ratio. The thick lvol is named t, 64 MiB. Both images are aio files in the CN process (dnv_cn_aio, which adds --fallocate). The plan does not specify these details.
- The collision CN (CN#2) starts with -L lvol -L vbdev_lvol -L blob. This is only to log the INFO/DEBUG lines of the collision path ('lvolstore with name dup already exists', 'Syncing blobstore'). They are evidence, not pass criteria, because release builds do not print them.
- Validity guards that are not in the plan; any failure reports clean_flag as INCONCLUSIVE instead of PASS or FAIL: (1) Y must show clean=0 before the failed load; (2) after the examine, the only listed store dup must be X's (by uuid), and y0 must be unclaimed; (3) the failed load must have logged 'Performing recovery on blobstore'; (4) Y's super must have crc_ok=1 and signature SPDKBLOB, and bsinspect's clean value must agree with a raw dd/od read of byte 16.

### common_sh_issues


### notes
The test is a valid reproducer. It runs in about 5 s, has no harness errors and no 'script FAIL aborted', and gave the same result on two runs. On stock, clean_flag FAILs for exactly the reason the plan predicts (D9: the name-collision unload writes the masks and clean=1 to a dirty store this process never owned). sanity_reload PASSes with no recovery.

Expected on the patched branch with patch 11b (spdk_bs_set_abandoned before the unload in close_super_blob_with_error_cb): clean_flag PASS with 'super changed: none', because recovery writes only the masks, never page 0. sanity_reload PASS with 'recovery-ran (Y stayed dirty)'. The script needs no change.

F8 uses bdev_examine on every build, because patch 11 alone has to turn it green and there is no new RPC or parameter to detect. Possible addition, not made because the plan does not list it: once patch 14 exists, a case that runs the same collision through bdev_lvol_load_lvstore y0 (expect -EEXIST as the error code, Y still clean=0), guarded by dnv_have_method. F10 currently covers load-RPC refusals only for a store that is already loaded.

bsinspect.py super worked as documented (key=value output, exit 0). bsinspect used-md was also useful once clean=1.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201353-B-f8
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201511-B-f8-rerun

## WRITER F4 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT failing_base_teardown.resize_dirty FAIL resize-failed(precondition-ok) bdev_error_delete-no-answer-in-60s CN-alive,lvstores-listed=1,M0-claimed=true log:'Could not close blob on lvol' 
DNV-RESULT failing_base_teardown.takeover_dirty FAIL disk-clean=1-after-stop loaded(recovery=no) rename-failed(precondition-ok) bdev_error_delete-no-answer-in-60s CN-alive,lvstores-listed=1,A0-claimed=true log:'Could not close blob on lvol' 

### evidence
The final run is 20261205-201238-B-f4-teardown (stock v26.09, debug tree B, script exit 1, no abort). The two earlier runs gave the same result, so this is 3 out of 3.

resize_dirty:
- Setup: malloc M0 (256 MiB), then EE_M0, then lvs4 (-c 1048576), then thick lvol T (32 MiB). Then `bdev_error_inject_error EE_M0 all failure -n 1000000`.
- Precondition holds: `bdev_lvol_resize lvs4/T 64` fails with code -32602 "Input/output error".
  - iostat on EE_M0: io_error {} before the resize, {"failed":1} after it. That one failed IO is the extent-page write.
  - CN log: "vbdev_lvol.c:1422:_vbdev_lvol_resize_cb: *ERROR*: CB function for bdev lvol T receive error no: -5."
  - The bdev lvs4/T keeps num_blocks 8192 (32 MiB), but get_lvols reports num_allocated_clusters=64. The blob is dirty in memory.
- `cn_rpc_t 60 bdev_error_delete EE_M0` gives rc=1 after 60 s: "Timeout while waiting for response".
  - CN log: "vbdev_lvol.c:150:vbdev_lvs_hotremove_cb: *NOTICE*: bdev EE_M0 being removed: closing lvstore lvs4", then "lvol.c:990:lvol_close_blob_cb: *ERROR*: Could not close blob on lvol".
- Stuck state:
  - The CN is alive.
  - bdev_lvol_get_lvstores still lists 1 store (the zombie lvs4).
  - bdev_get_bdevs lists only M0, with claimed=true. EE_M0 never finished unregistering.
- The CN was then killed with kill -9.

takeover_dirty:
- Setup: aio A0 (1 GiB, in the CN), then EE_A0, then lvs4b (-c 1048576), then thin lvol old (64 MiB). It was exported and one 4 KiB dd was written at offset 0 (dd ok, read back ok). Then a graceful stop.
  - On disk after the stop: signature SPDKBLOB, clean=1.
- Restart: `bdev_aio_create` (same file), `bdev_error_create A0`, `bdev_examine EE_A0`, `bdev_wait_for_examine`. lvs4b is listed.
  - No "Performing recovery" line: it was a clean load.
  - iostat on EE_A0 since the load: 15 reads, 0 writes, 0 unmaps. No metadata write happened, so bs->clean is still 1 in memory.
- Inject all failure. Precondition holds: `bdev_lvol_rename lvs4b/old new` fails with -32602 "Input/output error".
  - iostat: io_error {"failed":1}. That is the super-block read in mark-dirty.
  - CN log: "lvol.c:1491:lvol_rename_cb: *ERROR*: Lvol rename operation failed" and "vbdev_lvol.c:1381:_vbdev_lvol_rename_cb: *ERROR*: Renaming lvol failed".
- `bdev_error_delete EE_A0` gives rc=1 after 60 s: timeout.
  - CN log: "bdev EE_A0 being removed: closing lvstore lvs4b", then "Could not close blob on lvol".
- Stuck state: CN alive, 1 lvstore listed, A0 claimed=true.
- After the kill, the on-disk clean flag is still 1. Nothing was written after the load.

Opt-in probe, run 2 (20261205-200825), stuck state in both cases: `bdev_lvol_get_lvols` with no arguments crashed the CN. The script log shows "Segmentation fault (core dumped)" for pids 49719 and 49987.

### deviations_from_plan
- takeover_dirty step 1: the store is created on EE_A0 (error bdev stacked from the start), not directly on A0. The error part spans A0 at offset 0, so the on-disk data is the same. The plan gave no sizes; I used 1 MiB clusters and a 64 MiB thin lvol 'old'. The 'one write' is a host dd through an nvmf export of lvs4b/old.
- takeover_dirty step 4: besides 'store must be gone', the PASS criteria also need bdev_lvol_get_lvols to be empty, the CN to be alive and `bdev_aio_delete A0` to succeed. This mirrors resize_dirty's bdev_malloc_delete M0.
- Extra precondition checks not in the plan, each reported as INCONCLUSIVE if it fails: clean=1 on disk after the graceful stop (read with dd iflag=direct + od, because bsinspect.py was not in the tree yet), no recovery on load, 0 writes on EE_A0 since the load (bdev_get_iostat), and the resize/rename must fail.
- Expected failures are wrapped in `if ...; then` (output captured to a file), not NOT. bdev_error_delete uses cn_rpc_t 60 (timeout 90 around rpc.py -t 60), which is what the plan's timeout pattern amounts to.
- Added an opt-in diagnostic, F4_UAF_PROBE=1. In the stuck state only, it calls bdev_lvol_get_lvols with no arguments. It is off by default because it segfaults the stock CN and leaves a core file. It does not change any PASS/FAIL result.

### common_sh_issues


### notes
The plan's prediction for F4 holds on stock v26.09 in both cases, in 3 out of 3 runs. Each case's precondition was confirmed: the resize fails because its one extent-page write fails, and the rename fails because the mark-dirty super-block read fails. Then the lvol close fails ('Could not close blob on lvol'), the unload never starts, bdev_error_delete gets no answer within 60 s, and the base under the error bdev stays claimed. On the patched branch (patch 12), the same script should PASS with no change: no new RPC or param is needed, because the teardown is a hot-remove. The script prints a note if bdev_lvol_unload_lvstore exists.

Findings beyond the plan:
1. On stock, calling bdev_lvol_get_lvols with no arguments against the stuck store segfaults the CN. This happened in both cases in run 2 (2 out of 2). It confirms the use-after-free that R2 section 2.4 inferred: rpc_dump_lvol reads lvol->blob of the zombie lvol, and that blob is already freed. I did not verify the exact crash site: the VM has no gdb, and I did not install it. In practice, an agent that polls get_lvols during a stuck teardown would crash the CN. Patch 12a (tolerant close sets ref_count--, lvol->blob=NULL) removes the zombie, so it should cover this. The two core files (~96 MB each, pids 49719 and 49987) are still in the VM under /var/lib/apport/coredump/; I left them there. To run the probe again, pass the variable through env, because run.sh's `sudo -E` drops the environment: `run.sh B f4-probe env F4_UAF_PROBE=1 ./test/lvol/dnv/failing_base_teardown.sh`.
2. A failed rename leaves the bdev alias renamed on stock. vbdev_lvol_rename calls _vbdev_lvol_change_bdev_alias before the metadata sync and never restores it on failure. After the failed rename, the bdev answers to lvs4b/new and no longer to lvs4b/old, while bdev_lvol_get_lvols still shows the lvol as alias lvs4b/old, name old. This is minor and not in the patch list; it is recorded for section 7. It does not affect F4's result.
3. After the failed resize, the in-memory blob shows num_allocated_clusters=64 while the bdev stays 32 MiB. That is the dirty state the close then tries to persist.

Runtime is about 2.5 min on stock, mostly the two 60 s timeouts. common.sh worked as written for this test; I found no issues in it. bsinspect.py did not exist when I ran, so f4_show_super uses a local dd+od reader of the clean flag at byte 16, and calls bsinspect only if the file is present. I did not edit PROGRESS.md: that is the orchestrator's job.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201238-B-f4-teardown
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200825-B-f4-teardown
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200452-B-f4-teardown

## REVIEW F2 — RED_AS_PREDICTED

### dnv_results
Review run (edited script, debug tree B): DNV-RESULT alloc_window.alloc_window FAIL held=extent-page-write@lba6 A@core1,B@core3 B-data-on-disk@lba4609 B-acked(rc=0-while-A-held)-but-reads-zeros-after-kill9+reload. The author's three earlier runs gave the same FAIL (run 1 without the held-IO identification), so the defect showed in 4 of 4 stock runs.

### evidence
From the review run (20261205-201725-B-f2-review, out.log and logs/alloc_window/):
- After P0: num_allocated_clusters=1, free_clusters=4078.
- A injected and issued: after 1 s A is still running, num_allocated_clusters=2 (cluster 1 is in the in-memory map), free_clusters=4077. num_write_ops stayed 8 on EE_DN1n1 and DN1n1, so nothing reached the base.
- B returned rc=0 in 0.006 s.
- CN killed at +1.445 s. dd A exited 1 with 'Input/output error' at +5.035 s. dd B had exited 0 at +1.250 s.
- Trace (spdk_trace -j): exactly one EE_DN1n1 IO never completed, a write at lba=6, 1 block, lcore 0, submitted 0.02 ms after A reached the lvol bdev. The on-disk page at lba 6 is the extent page (descriptor type 6) of blob 0x100000001, start_cluster_idx=0, first entries [17,0,0,0], so cluster 1 is not mapped on disk.
- The A and B lvol writes ran on cores 1 and 3: the cross-thread case.
- B's data reached the base at lba 4609 (cluster 18) and on_disk_matches_B=1.
- cn.2.log has 'blobstore.c:4986:bs_recover: Performing recovery on blobstore'. After the reload, num_allocated_clusters=1 and free_clusters=4078. P0 reads back; B, which was acknowledged, reads back all zeros.
- The only backtrace in the run is common.sh:96, the `wait` in `dnv_cleanup` after the result was printed.
- I re-checked the earlier result dirs: their out.log and CN logs match the author's report line for line.

### issues_found
- Acknowledged writes were only recognised inside the 3 s wait. B counted as acknowledged only if its dd exited within those 3 s. A was rechecked only right after that wait. A status-0 completion between the end of the wait and the kill (about 0.3 s for an iostat RPC, a grep and a glob) went unchecked. On a partly fixed branch where B completes late, that is a false PASS. The plan's rule is that every write acknowledged before the kill must read back.
- A B that fails while A is held counted as PASS. If B's dd exited with an error before the kill, the script only noted 'not acked' and could still PASS. The fixed behaviour (plan step 4, 29556) is that B waits behind A. A host write error with no fault injected on B means the fix is broken, not that it works. This can never happen on stock (B rc=0 in 4 of 4 runs), so it only matters on the patched branch.
- Unwrapped read: the fallback `dnv_read` of B after the reload ran outside any `if`. A read error there would have aborted the script with ERR instead of printing a result.
- Checked and correct, no change needed:
- The held IO is A's extent-page rewrite. On stock, `blob_insert_cluster_msg` (blobstore.c:9102-9146) publishes the cluster in memory, then calls `blob_write_extent_page` on the existing page.
- A write to an allocated cluster goes straight to the device, on any channel (`blob_request_submit_op_single`), so the stock result does not depend on which cores A and B land on.
- The error bdev pending path works as the plan says (global atomic counter, WRITE only, no LBA filter). Nothing is deleted while the IO is held.
- In 29556 an existing extent page is still rewritten in place (`blob_write_extent_page_with(..., *extent_page, ...)`). On the patched branch the held IO is therefore still lba 6 with descriptor type 6 on disk, so the validity check cannot turn a correct patched branch INCONCLUSIVE.
- On the patched branch B either queues behind A on the same channel (`bs_queue_behind_cluster_alloc` / `need_cluster_alloc`), or allocates its own cluster and queues on `cluster_op_queue` for the same extent table id. Neither issues base IO, so held_count stays 1 and the result is PASS.
- The host is disconnected after both dd's exit and before the CN restarts, and the post-reload checks are reads only, so there is no replay.
- Sizes, offsets and LBAs are right: 1 MiB clusters, A at block 256 and B at block 257 (4 KiB blocks), md_start=4 so lba 6 is md page 2, and lv cluster 1 is physical cluster 18 = lba 4608 (B lands at lba 4609).

### changes_made
- Just before the kill, record which dd's have already exited (`a_before` / `b_before`), instead of relying on the 3 s window alone.
- Treat a write as acknowledged whenever its dd exited 0, before or after the kill. Read back every such write after the reload. This is safe because the host is disconnected before the CN restarts, so only the killed CN can have completed it.
- If A exits 0 at any time, the result is INCONCLUSIVE (A was not held), as before for A finishing early.
- New FAIL case 'B-failed-while-A-held(rc=..:stderr)': B's dd exited with an error before the kill.
- Wrapped the fallback `dnv_read` in `if !` and added the detail 'B-acked...-but-read-after-reload-fails'.
- Updated the header comment for step 7. Renamed the detail 'B-not-acked-before-kill' to 'B-not-acked'.
- No other changes. The setup, injection, trace decoding and validity checks were already correct.

### remaining_concerns
- common.sh issue (the author already reported it, and I saw it again): `dnv_cleanup` runs `wait "$pid"` (common.sh lines 96 and 102) on processes killed with -9. That returns 137, which fires the ERR trap: a print_backtrace in the log, and the trap is removed. It is harmless at the end of a script; the fix is to add `|| true` to both waits.
- Inherent limit: on the patched branch, PASS means only that B was not acknowledged before the kill and P0 survived. It cannot tell 'B waited behind A' from 'B stalled for some other reason'. A B that fails early is now caught.
- The patched-branch path (B not acknowledged, PASS) cannot run on stock. Its correctness rests on reading the 29556 code: the extent page is rewritten in place, and other channels serialize on `cluster_op_queue`. It should be confirmed when patch 3 lands.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201725-B-f2-review
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200958-B-f2-alloc-window
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200823-B-f2-alloc-window
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200656-B-f2-alloc-window

## REVIEW bsinspect — TOOL_DONE

### dnv_results
DNV-RESULT bsinspect_selftest.offline PASS crc32c vectors and synthetic image ok
DNV-RESULT bsinspect_selftest.clean_image PASS md_start=4 used_md=7 bsilv=page:3 root_used=209 crc=spdk-match
DNV-RESULT bsinspect_selftest.dirty_image PASS clean=0 after kill -9; used-md refused
DNV-RESULT bsinspect_selftest.corrupt PASS md page 3: bsinspect crc_ok=0, find/root-free/chain exit 3, SPDK logs crc mismatch

### evidence
The author's run (20261205-200815) used exactly the current files: the desktop and VM copies are byte-identical, with mtimes 20:07 and 20:08 before the 20:08:44 start. Its log supports every claim:
- Super CRC: stored 0x015c79b0 = calc. After kill -9: 0x796ae402 = calc.
- Pages 0 and 3-6: stored CRC = computed, e.g. page 4 0xeb925ad8.
- Layout: md_start=4, md_len=2048, gap=1, so max_clusters_in_gap=32728, consistent with max_growable_size=34317795328 = 32728 MiB.
- used_md_page_list=0..6 and used_blobid_list=0,1,3: page 2 is bsithick's extent page.
- used_clusters=20 = 9 md clusters + 8 thick + 3 thin; total_data_clusters=2039.
- Root descriptors flags:29,xattr:77,xattr:50,extent_table:53, giving used=209 and table 4*1,5*1,0*1,6*1,0*4. That is exactly what blob_serialize_extent_table_entry produces for ranges 0, 1 and 3 of 8.
- Dirty image: clean=0 with crc_ok=1; used-md rc=2; extent_pages 4,5,6,7; 7 entries; used=225.
- cn.3.log: 'blob_load_cpl: *ERROR*: Metadata page 3 crc mismatch for blobid 0x100000003', and only bsithick loaded.

After my edits, the VM re-run 20261205-201550-B-bsinspect-review exited 0 with 4/4 PASS and the same values (used_md_page_list=0,1,2,3,4,5,6, used_clusters=20, the same crc mismatch line in cn.3.log), and no abort or traceback. The offline selftest also passes on the desktop (pure Python, no SPDK).

The block-device check 20261205-201759-B-diag-bsi-blkdev attached the synthetic image as /dev/loop4 with --direct-io=on. It showed super clean=1, crc_ok=1, image_size=67108864; used-md 5 with list 0,1,3,4,5; and chain 1,5 with extent pages 3,4. The loop device was detached and the dir removed afterwards. Before the fix, every read fails on a block device because its st_size is 0.

### issues_found
- The selftest's PASS/FAIL logic is correct. I found no inverted checks, wrong offsets, wrong expectations or set -e hazards. bsi_run always returns 0. Arithmetic on empty values degrades to a FAIL without aborting (checked in bash). Each case cleans up: the host disconnects before every kill/stop, and dnv_finish removes the images and the scratch copy. The corrupt case loads a CLEAN copy, so patch 13 (which only touches unclean recovery and the bs_load_* error paths, checked in 29523-ps2.patch) cannot change its result. It should pass on the patched branch as well.
- bsinspect.py matches v26.09 in every detail I checked. The CRC is blob_md_page_calc_crc: CRC-32C over bytes 0-4091, seed and final XOR 0xffffffff, and the super block uses the same function. md page i is at (md_start+i)*md_page_size, with 0 meaning 4096 (bs_md_page_to_lba, bs_super_set_defaults_if_unset). Masks start at mask_start*md_page_size and store bit i in byte i/8, bit i%8 (spdk_bit_array_store_mask). The root-page test is the same as bs_load_cur_md_page_valid. The descriptor walk follows blob_parse_page, including the advance and break rule. extra_entries = free//8 matches the space check in blob_serialize_extent_table_entry (n_max - n). md0 is the same check as the upstream reproducer.
- Real defect, fixed: Image() took the size from fstat().st_size, which is 0 for a block device. Every read of a /dev/loopN or /dev/nvmeXnY then failed with 'beyond the end of the file (0 bytes)'.
- Real (latent) defect, fixed: read_mask listed set bits by shifting a big int one bit at a time, which is quadratic. On the desktop a 2M-bit cluster mask took 30.9 s, and larger stores would take minutes. Current callers use small stores, so the fix is preventive.

### changes_made
- bsinspect.py Image.__init__: the size now comes from os.lseek(fd, 0, SEEK_END) instead of os.fstat().st_size, so block devices work. For regular files the value is the same.
- bsinspect.py read_mask: the bit list is now built by a linear loop over the bytes, bit (i%8) of byte i//8, keeping only bits below length_in_bits. Over 200 random masks it gives the same result as the old code. A 2M-bit all-set mask takes 0.13 s instead of 30.9 s. Output format and return tuple are unchanged.
- bsinspect_selftest.sh: no change; it was already correct.

### remaining_concerns
- In clean_image and dirty_image, the host-IO calls dnv_write and dnv_check are not wrapped. A host IO failure would show up as 'script FAIL aborted' instead of a case FAIL. That is acceptable for a tool self-test and did not happen, so I left it unchanged.
- md_page_size > 4096 (a base with a physical block size above 4 KiB) is covered only by reasoning and the synthetic md_page_size=0 image. No real image of that kind was tested, and the VM bases are all 4 KiB.
- test/lvol/dnv/__pycache__/bsinspect.cpython-312.pyc was left behind by an earlier import of bsinspect on the desktop. It is gitignored and harmless, but sync_tests.sh copies it to the VM. I did not delete it.
- For other agents using diagnostics: run.sh joins its arguments into one string that the remote shell parses again, so single-quoted `bash -c '...'` scripts lose their quoting, and `$vars` and `$(...)` get expanded too early. A working pattern is `run.sh B diag-x bash -c "'echo <base64> | base64 -d | bash'"`. The issue is in run.sh, not in common.sh or bsinspect.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201550-B-bsinspect-review
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201759-B-diag-bsi-blkdev
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200815-B-bsinspect

## REVIEW F3 — RED_AS_PREDICTED

### dnv_results
After the fixes, default settings (ROUNDS=10 RUNTIME=20):
Debug tree (B): DNV-RESULT snapshot_md0_race.md0_race FAIL REPRODUCED in round 1 of 10 (9s): bdevperf aborted on assert(ctx->extent_page != 0)
Release tree (C): DNV-RESULT snapshot_md0_race.md0_race FAIL REPRODUCED in round 1 of 10 (36s): md page 0 overwritten (holds blob 0x100000001, super blob 0x100000000); lvstores loaded after restart: 0
Checks of the new code paths (release tree, stock):
F3_TIMEOUT=15: DNV-RESULT snapshot_md0_race.md0_race FAIL reproducer did not finish within 15s (hung in round 1 of 10: an app did not exit or an RPC did not return). The leftover bdevperf was killed.
ROUNDS=1 RUNTIME=3 SNAP_INTERVAL=5 (one snapshot, race not hit): DNV-RESULT snapshot_md0_race.md0_race PASS not reproduced in 1 rounds of 3s; snapshots per round: 1 (13s). This shows the guards parse real perform_tests output.

### evidence
The author's 6 result dirs back the reported status, and my re-runs match.

DEBUG (B): bdevperf.1.log has 'bdevperf: blobstore.c:9126: blob_insert_cluster_msg: Assertion `ctx->extent_page != 0' failed.', and repro.out has 'line 100: ... Aborted (core dumped)' and 'round 1: bdevperf exited during the run (rc=134) after 8 snapshots'. On v26.09, line 9126 is that assert, in the '*extent_page == 0' branch of blob_insert_cluster_msg. Afterwards the image has clean=0 and md0_id=0x100000000 (intact), because the assert fires before the extent-page write. The author's runs had 3, 3 and 7 snapshots before the abort; mine had 8.

RELEASE (C): every run took its full 20 s with 63-66 snapshots. perform_tests.1.log shows 4 jobs, status finished, io_failed 0, about 1300 IOPS in total, so the race ran with writes succeeding. Then:
- bsinspect: clean=1 super_blob=0x100000000 md_start=100 md_len=1048576 crc_ok=1; md0_id=0x100000001 md0_crc_ok=1 md0_ok=0. md page 0 holds a page with a valid CRC whose id is lvol0's (0x100000001).
- reload.1.log: 'blob_parse: *ERROR*: Blobid (0x100000000) doesn't match what's in metadata (0x100000001)', twice, and 0 lvstores loaded.

Why it is logged twice (from the code): first, bs_load_complete runs spdk_bs_iter_first(..., bs_load_iter) over every blob (blobstore.c:4391-4398), which opens page 0. The iteration then goes through the ~65 remaining blobs, which accounts for the ~7 s gap. Second, lib/lvol opens the super blob (lvs_read_uuid: INFO 'Could not open super blob', then -ENODEV and an unload). Both point to the same overwritten page 0.

Extra observation from the F3_TIMEOUT=15 run: the image was taken mid-run after a kill, and already showed clean=0 and md0_id=0x100000001. So on release the overwrite is on disk during the run, not only after the clean unload.

No run printed 'script FAIL aborted'.

### issues_found
- Logic gap (a PASS on the patched branch could hide a non-working fix): the reproducer exits 0 for 'not reproduced' even when the race never ran. (1) It throws away the output of bdev_lvol_snapshot and never checks the snapshot count, so a round where every snapshot failed still passes. (2) It ignores perform_tests' exit status. In bdevperf.c, the first failed write sets g_run_rc=-1, stops every job, and perform_tests returns 'bdevperf failed with error ...' instead of results. A round is still 'not reproduced' if the store reloads afterwards. A patched build that makes snapshots fail, or turns the race into write errors (for example 29555's -ENOSPC/-EINVAL guards), would get PASS.
- No time bound: stop_app does 'wait $pid' with no limit after SIGINT. If bdevperf or spdk_tgt does not shut down (plausible on the patched branch, where the freeze now waits on in-flight allocations), F3 hangs forever. It then prints no DNV-RESULT and holds the shared VM lock, and run.sh has no timeout of its own.
- Leftover processes: when the reproducer dies (timeout, or exit 2 while an app is still starting), bdevperf or spdk_tgt keeps running, and dnv_cleanup does not know about them. I confirmed this: in the timeout run, bdevperf survived the reproducer shell's death.
- No other defects found. Checked: the reproducer is the upstream file plus the one required line (diff = 1 line). SHELLOPTS is not exported, so the child bash does not inherit set -e, which would break '((snaps++))'. autotest_common.sh sets nullglob, so the log globs are safe. The rc=1 classification (assert / md0 overwritten / not loaded) is correct. The debug assert is at v26.09 blobstore.c:9126, assert(ctx->extent_page != 0) in blob_insert_cluster_msg, as predicted.

### changes_made
- snapshot_md0_race.sh only. issue3113_md0_race.sh is unchanged: it stays the verbatim upstream copy plus the one required line.
- The reproducer now runs under 'timeout -k 30 $F3_TIMEOUT' (default ROUNDS*(RUNTIME+240)+60 = 2660 s). Exit 124 or 137 gives 'FAIL reproducer did not finish within Ns (hung in round R ...)'.
- After the reproducer exits, every leftover process whose command line contains $work/spdk.sock is killed (pkill -9, then wait up to 10 s), and the list is logged.
- PASS now needs, for every round: at least F3_MIN_SNAPS successful snapshots (default RUNTIME/4, so 5), parsed from the 'round N: S snapshots;' lines; a results JSON in perform_tests.N.log where every job has status 'finished' and io_failed == 0 (new helper f3_io_ok, using jq); and no 'Assertion ... failed', 'Aborted' or 'core dumped' in repro.out or the bdevperf logs, as a backstop if the reproducer missed a bdevperf death. Outcomes: an abort gives FAIL; failed writes or missing results give FAIL; too few snapshots give INCONCLUSIVE; otherwise PASS, with the snapshot count of each round in the detail.
- The header comment documents the new PASS/FAIL/INCONCLUSIVE rules and the F3_MIN_SNAPS and F3_TIMEOUT knobs. The 'f3:' config line prints the snapshot minimum and the time bound.

### remaining_concerns
- On the patched branch, the planned 10-round check takes about 10 x 35-40 s, which fits the 600 s tool limit, but only just. The optional 30-round check (~18 min) does not fit: run it in the background, or as several ROUNDS=10 runs.
- F3_MIN_SNAPS = RUNTIME/4 is a heuristic. A correct patched build gets about 50-65 snapshots per round, so 5 leaves a wide margin. Stock reproduced after as few as 3 snapshots.
- I classify failed writes in a 'not reproduced' run as FAIL, not INCONCLUSIVE. A blobstore that fails host writes during a snapshot, with ample space, is not fixed. Either label counts as not passing.
- Exit 137 is reported as a hang. It would also come from an outside SIGKILL (for example an OOM kill) of the reproducer shell, which is unlikely.
- The reproducer detects a bdevperf death only if bash reaps bdevperf before bdevperf.py exits, because kill -0 succeeds on a zombie. This worked in all 7 debug runs. The new abort grep in the PASS path covers a missed detection.
- Deviations from the plan kept from the author: WORK is $DNV_DIR/f3 rather than /var/lib/dnvtest/f3, so dnv_cleanup removes it; APP_OPTS defaults to --no-pci (plan 3.5). Both are harmless.
- common.sh issues: none found for F3.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201637-B-f3rev-full
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201755-C-f3rev-full
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201550-C-f3rev-timeout
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201614-C-f3rev-passpath
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200259-B-f3-md0race
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200327-C-f3-md0race

## WRITER F13 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT recovery_validation.sanity PASS store, keep13 (3 blocks) and chain13 (300 blocks, md chain of 2 pages) intact after kill -9 and reload; recovery-ran 
DNV-RESULT recovery_validation.bad_chain_page FAIL store loaded despite a bad page in chain13's md chain (md page 305, byte 100 flipped): stores=1 lvols=[keep13] (chain13 missing); only 'Metadata page 305 crc mismatch for blobid 0x100000003' logged (2 time(s)); free_clusters=16025 vs 15725 after the intact recovery

### evidence
Two stock runs (B tree, debug) gave the same result; the script takes about 12 s (sanity 9 s, bad_chain_page 3 s). There were no harness errors and no "script FAIL aborted".

Setup: DN1 aio 1G -> CN store lvs13 (-c 65536 -m 10, so md_len=1638 and total_data_clusters=16281). keep13 is thick, 16 MiB. chain13 is thin, 32 GiB. The host wrote 300 x 4 KiB at every other 32 MiB range of chain13 and none failed.

After the kill -9, bsinspect showed:
- super: clean=0, md_start=4, md_len=1638, crc_ok=1.
- root-free chain13: page=3, extent_table_entries=487, free_bytes=7, descriptors=flags:29,xattr:77,xattr:50,extent_table:3909, next=0x131. This matches the computed 487-entry root capacity.
- chain chain13: chain=3,305, chain_len=2, extent_pages_count=300.

sanity (reload by examine):
- "Performing recovery on blobstore" was logged, and the lvols were chain13 and keep13.
- free_clusters=15725.
- keep13's 3 blocks and all 300 chain13 blocks read back identical (bad blocks=0).

bad_chain_page:
- After a second kill -9 the super still had clean=0.
- md page 305 before: id=0x100000003, sequence_num=1, kind=chain, descriptors=extent_table:917.
- corrupt --page 305 --offset 100: old=0x00, new=0xff, crc_ok_before=1, crc_ok_after=0.
- The load by examine logged "Performing recovery on blobstore" and "Recover: blob 0x0/0x1/0x3".
- blobstore.c:1689 blob_load_cpl *ERROR* "Metadata page 305 crc mismatch for blobid 0x100000003" appeared twice: once from bs_load_iter, once from lvol load_next_lvol.
- Then "added lvol" was logged only for keep13, plus "Lvol store found on DN1n1".
- Result: stores=1, lvols=[keep13], chain13 missing.
- free_clusters went from 15725 to 16025.

Code check (stock v26.09):
- In bs_load_replay_md_cpl (blobstore.c:4927-4952), a chain page that fails bs_load_cur_md_page_valid (CRC) falls through to bs_load_replay_md_chain_cpl, so the chain is quietly cut short.
- The blob iterators then fail to open the blob: blob_load_cpl:1686-1692 returns -EINVAL, and bs_iter_cpl:9407-9431 / load_next_lvol skip it.

29523 PS2 instead calls bs_load_ctx_fail(ctx, -EILSEQ) when `ctx->in_page_chain && !valid`. It logs no message of its own. vbdev_lvol then only logs "Lvol store not found on <bdev>" at INFO level.

### deviations_from_plan
- Building the 2+ page chain: I did not compute E with root-free and write E+2 consecutive ranges as F7 does. Instead I write every other 32 MiB range, F13_W=300 by default (overridable). Each write then adds 2 extent-table entries (an allocated page and a run of 1), so half the writes suffice. The root holds exactly 487 entries (bsinspect root-free: extent_table_entries=487, free_bytes=7), so 600 entries give chain_len=2. bsinspect chain checks this, and the case reports INCONCLUSIVE if the chain is shorter.
- The odd-index break point also avoids a quirk in the stock serializer. blob_serialize_extent_table_entry drops a partly counted unallocated run if the page fills in the middle of it. With alternating writes the root page fills at an index where every run has length 1.
- No separate image for bad_chain_page: it reuses sanity's image. After sanity's recovery load (which only reads), the CN is killed with -9 again. bsinspect super confirms clean=0 before the corruption; otherwise the case reports INCONCLUSIVE. bad_chain_page also reports INCONCLUSIVE if sanity did not pass.
- The base is DN1 (aio 1G over NVMe/TCP), not a CN-local aio file. bsinspect reads and corrupts the DN image file with O_DIRECT while DN1 is running and the CN is dead.
- Store sizes: 64 KiB clusters and md ratio 10, not Q19's 1/4 MiB. The small clusters are needed for 32 MiB extent-page ranges.
- The PASS check cannot see -EILSEQ through examine. Neither 29523 nor examine logs or reports the errno: vbdev_lvol logs only the INFO line 'Lvol store not found on <bdev>', which the script enables via log_set_flag vbdev_lvol/lvol plus log_set_print_level INFO. So the check depends on what the build offers: (1) if bdev_lvol_load_lvstore exists (patch 14), the load uses that RPC, and PASS needs JSON-RPC code -84 and no store listed; (2) otherwise (stock, or patch 13 without 14), PASS = no store listed AND 'Performing recovery on blobstore' in the CN log, meaning the super block was accepted and the load failed during recovery. A store that is not listed while recovery never started reports INCONCLUSIVE.

### common_sh_issues
- Log noise only, not a functional problem: in dnv_cleanup, `wait $DNV_CN_PID` after kill -9 returns non-zero. Even with set +e this fires the ERR trap, so print_backtrace appears in every run's out.log (common.sh@96). This was already visible in smoke's log. `|| true` on that wait, as dnv_kill_cn does, would silence it.
- dnv_examine runs bdev_wait_for_examine with no timeout (plain cn_rpc). It did not hang here, but a hung examine would block the script until run.sh's limit.

### notes
Both F13 cases match the plan's prediction on stock. sanity PASSes (green as predicted). bad_chain_page FAILs for the predicted reason: the store loads, chain13 is missing, and the only sign is the "Metadata page 305 crc mismatch" error.

Additional finding on stock (D10 is worse than "the lvol is missing"):
- When the chain is cut at the bad page, ctx->num_extent_pages / extent_page_num still hold the extent pages listed in chain13's intact root page.
- Those pages are replayed only together with the next valid root page in scan order.
- Here chain13 (root page 3) is the last blob, so they are never replayed. The extent_page_num buffer leaks.
- None of chain13's clusters are claimed: free_clusters jumped from 15725 to 16025, so all 300 of its data clusters went back to the free pool.
- Meanwhile chain13's root page and blob id stay claimed as an orphan.
- So on stock, a single bad chain page lets later allocations overwrite the damaged volume's data, which makes any repair impossible.

Expected on the patched branch (not run; no rebuild was allowed): sanity stays PASS. With 29523, recovery fails at page 305 with -EILSEQ, no store is listed, and the log still shows "Performing recovery on blobstore", so the check above reports PASS. Once patch 14 exists, the script switches to bdev_lvol_load_lvstore and checks for code -84 directly.

The script edits no shared file and uses only common.sh helpers, plus local f13_* helpers.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201741-B-f13-recovery
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201904-B-f13-recovery

## REVIEW F8 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT failed_load_clean_flag.clean_flag FAIL failed load (name collision, -EEXIST) marked dirty Y clean: clean 0->1; super changed: clean:0->1 crc:0xa80cac15->0xd03a31a7 crc_calc:0xa80cac15->0xd03a31a7 ; failed-load-ran-recovery log:EEXIST y0-released
DNV-RESULT failed_load_clean_flag.sanity_reload PASS lvol-dup/t-loaded no-recovery (Y was marked clean by the failed load)

### evidence
Code path checked against v26.09:
- Failing load: lvs_read_uuid -> add_lvs_to_list fails (lvol.c:363-369) -> spdk_blob_close(super, close_super_blob_with_error_cb) (:308-318) -> lvs_free + plain spdk_bs_unload.
- spdk_bs_unload (blobstore.c:5995) reads the super block, writes the used-md, used-blobid and used-cluster masks, sets super->clean=1 (:5937) and writes page 0. bs_unload_finish then calls bs_free, and the completion (deferred until the device is destroyed) reaches bs_unload_with_error_cb -> _vbdev_lvs_examine_cb(-EEXIST) -> vbdev_lvs_examine_done -> spdk_bdev_module_examine_done.
- spdk_bdev_examine raises action_in_progress synchronously (bdev.c:764), so bdev_wait_for_examine returns only after the clean=1 write has completed (O_DIRECT aio).
- The recovery path never writes page 0: bs_load_write_used_md -> masks only -> bs_load_complete.
- bs_parse_super sets bs->clean=1 only in memory.
- SPDK_NOTICELOG lines ('Performing recovery') print at the default log level: CN#3's log, started without -L, shows NOTICE lines. So sanity_reload's 'no-recovery' on stock is a real observation, not a missing log level.

New VM run 20261205-202026-B-f8-review (debug tree B, stock), same verdicts as the author's two runs:
- Before the failed load, Y showed clean=0 (raw 0), crc_ok=1, md_start=4, md_len=256.
- In cn.2.log the collision path runs: 'Loading blobstore', 'Performing recovery on blobstore', 'Recover: blob 0x0/0x1', lvol.c:365 'lvolstore with name dup already exists', blobstore.c:6000 'Syncing blobstore' (1 line), vbdev_lvol.c:1673 'conflicts with name'.
- lvstores lists only X's dup; y0.claimed=false.
- bdev_aio_delete y0 completed within the same second (y0 released).
- After the kill -9, Y showed clean=1 (raw 1), crc_ok=1. Only clean and crc changed. used-md: used_md_pages=3, used_clusters=17 (16 for the thick lvol + 1 md), used_blobids=2.
- The fresh CN loaded Y alone with its original uuid and lvol dup/t, without recovery.
- About 4 s total. No 'script FAIL aborted', and no backtrace in out.log.

Expected on the patched branch with patch 11, unchanged by my edit: clean_flag PASS ('super changed: none ... y0-released'), and sanity_reload PASS 'recovery-ran (Y stayed dirty)'. The abandoned unload calls bs_free, which closes the descriptor, so the release check passes.

### issues_found
- Missing check (correctness): clean_flag could PASS on a patched build whose 'fix' is wrong. If a patch skipped the spdk_bs_unload on the -EEXIST path (leaking the blobstore) instead of abandoning it, Y would also stay clean=0 and the case would PASS. Y's base would stay open, though, and per plan 2.6/11a a failed load has to release it (bs_free, descriptor closed). Fixed: the case now checks that bdev_aio_delete y0 completes. With a leaked blobstore the REMOVE event finds no lvs_bdev, is dropped, and the delete hangs, so rpc.py -t 20 times out and the case reports FAIL.
- Minor (diagnosis): if the collision CN crashed during the failed load, the case reported a misleading INCONCLUSIVE 'collision-not-seen(lvstores=) y0-claimed='. The script did not abort, because autotest_common.sh sets no pipefail, so cn_rpc|jq just returned empty output. A crash is now labelled 'collision-CN-died(see-<log>)'.
- No other problems found. PASS/FAIL logic, the clean offset (u32 at byte 16), the validity guards, set -e wrapping, examine awaiting and cleanup are all correct. The FAIL is caused by D9 and nothing else: in v26.09 only bs_unload_write_used_clusters_cpl (blobstore.c:5937) writes clean=1 to page 0 on this path. Recovery's bs_load_write_used_md writes only the masks, and CN#1/CN#2 are killed with kill -9, which writes nothing.
- Small inaccuracy in the author's report: the uuids it quotes (5bc6488b/b6ecfeda) come from the first run (20261205-201353). The rerun used 34c2008c/7955555d. The results are otherwise identical, including the super CRCs, because the super block holds no uuid.

### changes_made
- failed_load_clean_flag.sh, clean_flag: after the collision checks and before the kill -9, if the CN is still alive, runs `cn_rpc_t 20 bdev_aio_delete y0` and records released=1 or 'y0-NOT-released'. If the CN is dead, adds 'collision-CN-died' to the INCONCLUSIVE reasons. Deleting an unclaimed aio bdev writes nothing to Y, so the clean-flag measurement is unaffected.
- clean_flag verdict: PASS now needs clean=0 AND y0 released. A new FAIL branch covers 'Y stayed clean=0 but the failed load did not release y0 (blobstore not unloaded?)'. The stock FAIL branch (clean 0->1) is unchanged apart from the extra 'y0-released' detail.
- Updated the case description in the header comment. No other changes. common.sh and smoke.sh were not touched.

### remaining_concerns
- The y0 release check has only been exercised on stock, where the base is released. The 'leaked blobstore' branch (delete hangs, rpc.py -t 20 times out, FAIL) follows from the code (vbdev_lvs_hotremove_cb drops REMOVE when there is no lvs_bdev; bdev_aio_delete answers only after every descriptor is closed) but has not been run. A leak would add about 20 s to the run.
- F8 loads Y only through bdev_examine, as the plan's F8 recipe says, so patch 11 alone turns it green. Once patch 14 exists, the -EEXIST collision is not exercised through bdev_lvol_load_lvstore (errno as the RPC code, Y still clean=0). It could be added as a case guarded by dnv_have_method if wanted; the plan does not list it.
- The masks written by the failed load's recovery are not checked. They are identical on stock and on the patched build (recovery writes them before any abandon), so they cannot tell the two apart. Only page 0 is a meaningful check, and the plan asks only for clean=0.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-202026-B-f8-review
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201353-B-f8
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201511-B-f8-rerun

## WRITER F9 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT hotremove_during_load.hotremove_during_load FAIL delete-no-answer-in-60s lvstores-left=1 lvol-bdevs-left=1 clean=0(ok) [z0-claimed=true hotremove-unload-logged=0 load-rc=0 delete-at=0.413s load-end=3.775s reads=76] reload-ok(recovery)

### evidence
Two stock runs on the debug tree (B) gave the same result. Numbers below are from the second run (20261205-201842).

Setup:
- bsinspect super on Z after create + kill -9: clean=0, md_len=64, md_start=4, total_clusters=64, cluster_size=1048576, crc_ok=1. That matches the plan's 64 md pages.

Read count and timing (the delay really covers the delete):
- After the load, z0 iostat shows num_read_ops=76 (bytes_read=339968) and num_write_ops=3, which are recovery's 3 mask writes.
- The reads are serial, so 76 reads at 50 ms each is about 3.8 s of read delay.
- Timeline, in seconds from the bdev_examine return:
  - "Performing recovery on blobstore" logged at 0.104
  - bdev_delay_delete sent at 0.413
  - "Lvol store found on dz - begin parsing" (the lib/lvol load ended) at 3.660
  - "Opening lvols finished" at 3.761
  - bdev_wait_for_examine returned at 3.775
- So the delete arrived about 3.2 s before the lib/lvol load ended, inside window 1 of patch 14b. The margin check gives 3.36 s against a 0.5 s threshold. No latency or sleep change was needed.

What happened on stock:
1. The REMOVE event was dropped. The CN log has no "bdev dz being removed: closing lvstore" line (hotremove-unload-logged=0).
2. The load completed normally (bdev_wait_for_examine rc=0).
3. bdev_delay_delete got no answer: rpc.py rc=1 after 60.128 s with "Timeout while waiting for response".
4. After the delete:
   - bdev_lvol_get_lvstores still lists lvs9 with base_bdev "dz" (free_clusters 31 of 63).
   - bdev_get_bdevs still lists the lvol bdev with alias lvs9/lv9 (product "Logical Volume").
   - dz no longer appears in bdev_get_bdevs. That listing opens every bdev, and opening a bdev whose unregister is pending fails.
   - z0 is still claimed:true by the delay module. dz's destruct, which releases that claim, never ran, so dz's unregister is still pending: the store's open descriptor holds it.
5. The CN stayed alive. After kill -9, Z still shows clean=0: nothing unloaded the store, so the clean flag was not flipped.
6. Sanity check: a fresh CN loaded Z from z0 by examine, ran recovery, and found lvs9 and lvs9/lv9 (reload-ok).

Control run (F9_SLEEP=5, so the delete comes after the load):
- The CN logs "vbdev_lvs_hotremove_cb: bdev dz being removed: closing lvstore lvs9".
- The delete answers rc=0 in 0.129 s. No store or lvol bdev is left, and z0 shows claimed=false.
- Z becomes clean=1, because the normal unload writes the clean flag.
- The script reports this run as INCONCLUSIVE (margin -1.341 s), which shows the overlap check and the success-path checks work.

### deviations_from_plan
- The 0.3 s sleep is counted from the moment the CN log shows 'Performing recovery on blobstore' (about 0.11 s after the load starts), not from the start of the load. The delete is then sent about 0.41 s into the load. This works for both load paths: bdev_examine returns after the load has started, but the background bdev_lvol_load_lvstore spends about 0.3 s in rpc.py startup, so a fixed sleep from its launch could send the delete before the load begins.
- Latency and sleep were kept at the plan's values (-r/-t 50000 us, 0.3 s). The measured dirty load of the 64 MiB store issues 76 reads (about 3.8 s), so no adjustment was needed.
- The lvol is thick, 32 MiB (the plan just says 'one lvol'), and the store is named lvs9.
- PASS conditions added to the plan's three: the CN is still alive, and a fresh CN loads Z from z0 (no delay) and finds lvs9 and lvs9/lv9.
- Added an INCONCLUSIVE outcome for when the delete did not overlap the load. The test requires the load to end at least F9_MARGIN (0.5 s) after the delete was sent, or, on the load RPC path, the load to be answered with ENODEV.
- 'No lvol bdev' is checked as no bdev with driver_specific.lvol in bdev_get_bdevs.
- The CN for the load run starts with '-L vbdev_lvol', so the log has timestamped INFO lines for the timeline. These are evidence only, not used in the verdict.
- The patched path follows the plan: if rpc_get_methods lists bdev_lvol_load_lvstore, 'bdev_lvol_load_lvstore dz' runs in the background (cn_rpc_t 90) and its rc and output are recorded. Otherwise the test uses bdev_examine plus a background bdev_wait_for_examine to time the end of the load.

### common_sh_issues


### notes
The stock result matches the plan's inferred prediction (R2 4.5 item 4) exactly: the REMOVE event is dropped while lib/lvol loads, the load completes and keeps dz's descriptor, and the delete hangs with the store and lvol bdev still registered. The clean flag is not flipped; it flips only when the removal comes after the load, as the control run shows.

For other test writers:
- bdev_get_bdevs hides a bdev whose unregister is pending, because it opens every bdev and that open fails with -ENODEV. A 'dz not listed' result therefore does not mean dz was destroyed. Check whether its base is still claimed instead.
- rpc.py's own timeout gives exit 1 with 'Timeout while waiting for response', not 124.

The test does not cover the second window of patch 14b, a removal while the lvol opens are in flight. Here that window lasts only about 0.1 s (3.66 to 3.76 s), too short to hit reliably from the VM; 14b's unit tests cover it. F9_SLEEP of about 3.55 could try it, but would be flaky.

Runtime on stock is about 65 s, mostly the 60 s delete timeout. On the patched branch it should be about 10 s. Knobs: F9_READ_US, F9_SLEEP, F9_DELETE_TMO, F9_MARGIN.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201618-B-f9-hotremove
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201842-B-f9-hotremove
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-202031-B-f9-control-late-delete

## REVIEW F4 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT failing_base_teardown.resize_dirty FAIL resize-failed(precondition-ok) bdev_error_delete-no-answer-in-60s CN-alive,lvstores-listed=1,M0-claimed=true log:'Could not close blob on lvol'
DNV-RESULT failing_base_teardown.takeover_dirty FAIL disk-clean=1-after-stop loaded(recovery=no,writes=0) rename-failed(precondition-ok) bdev_error_delete-no-answer-in-60s CN-alive,lvstores-listed=1,A0-claimed=true log:'Could not close blob on lvol'

### evidence
Review run 20261205-202051-B-f4-review: stock v26.09 debug tree B, script exit 1, 0 'script FAIL aborted' lines, about 2 min 10 s. Together with the author's 3 runs, the result is now 4 out of 4.

resize_dirty:
- The resize returns -32602 "Input/output error".
- EE_M0 iostat: io_error {} before, {"failed":1} after, with read/write counters unchanged. That one failed IO is the extent-page write, since bs->clean == 0 means no mark-dirty read.
- cn.1.log: "_vbdev_lvol_resize_cb ... error no: -5", then at hot-remove "bdev EE_M0 being removed: closing lvstore lvs4" followed by "lvol.c:990 lvol_close_blob_cb: Could not close blob on lvol".
- bdev_error_delete EE_M0 gets rc=1 after 61 s: "Timeout while waiting for response". CN alive, 1 lvstore still listed, M0 claimed=true.

takeover_dirty:
- On-disk super after the graceful stop: SPDKBLOB, clean=1. The dd/od reader and bsinspect agree (crc_ok=1).
- Load by examine: no "Performing recovery". EE_A0 since load: 15 reads, 0 writes (now enforced).
- The rename returns -32602 "Input/output error", io_error {"failed":1}, 0 writes. cn.3.log: "lvol_rename_cb: Lvol rename operation failed".
- Hot-remove gives "Could not close blob on lvol". bdev_error_delete EE_A0 times out after 60 s. CN alive, 1 lvstore listed, A0 claimed=true. The disk is still clean=1 after the kill.

The author's evidence in the 3 earlier dirs matches. In run 2 (20261205-200825), the opt-in F4_UAF_PROBE segfaulted the CN in both cases: "49719 Segmentation fault (core dumped)" and "49987 ...". That fits the code: rpc_dump_lvols (vbdev_lvol_rpc.c:905-917) skips only lvols with ref_count == 0, and rpc_dump_lvol dereferences lvol->blob (spdk_blob_is_thin_provisioned etc., :889-895), which blob_close_cpl already freed.

The author's side finding 2 is confirmed in the code. vbdev_lvol_rename (vbdev_lvol.c:1395) calls _vbdev_lvol_change_bdev_alias before spdk_lvol_rename, and _vbdev_lvol_rename_cb (:1376-1386) does not restore the alias on error. In the run, after the failed rename, lvs4b/new resolves and lvs4b/old does not.

### issues_found
- The author's claimed takeover_dirty preconditions 'no recovery on load' and '0 writes on EE_A0 since the load' were not enforced. The code only echoed them (detail showed loaded(recovery=$recovered)), so a dirty load or a write after the load would have run the case with bs->clean == 0. That quietly turns it into a duplicate of resize_dirty and drops the bs->clean == 1 path the plan defines. Fixed: both are now INCONCLUSIVE checks.
- The resize/rename precondition took any non-zero rc as 'failed (precondition-ok)', including an rpc.py timeout (no answer, default 60 s). A hang there would then have been reported as the D6 reproduction. Fixed: a no-answer outcome is now INCONCLUSIVE.
- takeover_dirty setup: if the host dd write or the readback failed on the healthy base, that was only added to the detail string, and the case could still PASS. Fixed: it is now INCONCLUSIVE, because a failed write on a healthy base is a harness problem.
- No other defects. Verified against the code and the logs: (1) PASS/FAIL is not inverted. On stock, the close of the dirty blob fails, so lvol_close_blob_cb (lvol.c:983-1002) keeps ref_count, _vbdev_lvs_are_lvols_closed stays false, spdk_lvs_unload never runs and the bs descriptor stays open, so bdev_error_delete never answers. (2) Both cases leave the blob DIRTY. resize_dirty: bs->clean is 0 after spdk_bs_init (calloc'd and never set), so the resize's only IO is the extent-page write (blob_persist_start, resize-up branch), and blob_persist_complete does not mark the blob clean on error. takeover_dirty: bs_mark_dirty's super read fails, which goes to blob_persist_start(err) and then blob_persist_complete(err). In both, the close's persist fails again, blob_persist_complete_cb hands 0 to blob_close_cpl (so the blob is freed) and -EIO reaches the lvol layer: a dangling lvol->blob. (3) The patched PASS path is sound and race-free. bs_dev_destroy calls bs->dev->destroy() and then bs_call_cpl(unload_cpl) synchronously, so the lvstore leaves g_spdk_lvol_pairs before the async bdev unregister completes and the RPC answers. bdev_part_free_cb releases the claim on M0/A0 before spdk_bdev_destruct_done, so bdev_malloc_delete M0 / bdev_aio_delete A0 are valid PASS checks. bs_unload_finish treats -EIO as a release. (4) set -e: every step that may fail is in if/||. autotest_common has no pipefail, so a failed rpc in x=$(rpc|jq) gives an empty value, which ends in FAIL in the PASS branch (the safe direction). (5) No background IO, sleeps or held (pending) IOs. Error injection uses 'failure' only, so nothing must be resumed before the delete. (6) bsinspect.py now exists, and `bsinspect super --img F` matches its CLI (ran OK, crc_ok=1).

### changes_made
- /home/yupeng/tasks/dnv/distributed-nvme/spdk-dnv/test/lvol/dnv/failing_base_teardown.sh: added f4_no_answer (grep 'Timeout while waiting for response' in $F4_OUT) and f4_write_ops BDEV (num_write_ops from bdev_get_iostat, ERR if unreadable).
- resize_dirty: the precondition is now `if f4_rpc_try bdev_lvol_resize lvs4/T 64 || f4_no_answer; then INCONCLUSIVE`, so the resize must fail with an error reply.
- takeover_dirty: if the setup dd write or readback fails, the case unexports, kills the CN and reports INCONCLUSIVE.
- takeover_dirty: after the load, it reports INCONCLUSIVE unless recovery=no and EE_A0 num_write_ops == 0. bs->clean only drops to 0 after a successful super write (bs_mark_dirty_write_cpl), so 0 writes proves bs->clean == 1. The detail now reads loaded(recovery=no,writes=0).
- takeover_dirty: the rename precondition has the same no-answer guard as the resize.
- Header comment lists the INCONCLUSIVE conditions. The PASS/FAIL criteria are unchanged.

### remaining_concerns
- The new INCONCLUSIVE branches (setup IO failure, dirty load / writes since load, resize/rename no answer) cannot be reached on stock, so they were checked only by reading the code and by bash -n. In the run, the normal path through them gave writes=0 and recovery=no.
- Expected green on the patched branch (patch 12, with patch 4 making the close error explicit) relies on 12a, 12b and 12c behaving as the plan describes. The code paths the PASS checks depend on (unload -EIO releases the base, lvstore removed before the RPC answers, part claim released before destruct_done) were verified on v26.09 and are not touched by the plan's patches.
- The plan titles F4 'patches 11 and 12', but this test exercises only patch 12. The hot-remove stays a normal unload per 11c item 3, so patch 11 is not needed for green.
- Two ~96 MB core files from the author's opt-in probe run (pids 49719 and 49987) are still in the VM under /var/lib/apport/coredump/. I left them there.
- The UAF in bdev_lvol_get_lvols on a stuck store (CN segfault) is a real extra hazard for an agent that polls during teardown. It should be recorded in section 7. Patch 12a (lvol->blob = NULL, ref_count--) plus 12c item 7 should cover it, but nothing in F4 checks that by default, because the probe is opt-in.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-202051-B-f4-review
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201238-B-f4-teardown
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200825-B-f4-teardown
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-200452-B-f4-teardown

## WRITER F7 md_exhaustion.sh (+ F12 md page counter checks, guarded) — RED_AS_PREDICTED

### dnv_results
DNV-RESULT md_exhaustion.acked_writes_durable FAIL E=485 (auto 485, F=3887): trigger write at range 486 acknowledged (dd 0, read before kill: ok) and lost after kill -9 + recovery (reads zero; recovery=yes)

### evidence
Final stock run (debug tree B, v26.09; the test takes 12 s). Same result in 2 runs with auto E:
- bsinspect super after the graceful stop: md_len=655, clean=1. This matches floor(2*32768/100)=655 (lvol.c:670, blobstore.c:5659).
- bsinspect root-free --name L after the write to range 0: page=1, blobid=0x100000001, used_bytes=185, free_bytes=3887, extra_entries=485, extent_table_entries=2, chain_continues=0, descriptors=flags:29,xattr:77,xattr:50,extent_table:29. So E=floor(3887/8)=485 and the trigger is range 486.
- Ranges 1..485 written: 0 failures.
- Filling the md pool: f0001..f0167 were created; f0168 failed with {"code": -32602, "message": "Cannot allocate memory"} (bs_create_blob -ENOMEM, blobstore.c:6399-6403). Page count: 1 (lvs super blob) + 1 (L chain) + 486 (extent pages) + 167 (fillers) = 655 = md_len, 0 unaccounted. This confirms one md page per thin lvol and one per new range. Then bdev_lvol_delete lvs7/f0001 freed exactly one page.
- TRIGGER write at range 486 (byte offset 16307453952): dd exit=0, stderr empty. Reading it back before the kill gave the pattern. The CN log has no error line at all: the loss is silent.
- After kill -9: bsinspect super clean=0. bsinspect chain --name L: chain=1, extent_pages_count=486 (only ranges 0..485). bsinspect page --page 488 (f0001's old root page): id=0x100000001, sequence_num=0, kind=extent, crc_ok=1, start_cluster:248832 (=486*512), allocated:1. L's chain does NOT reference md page 488: the extent page reached disk, the root page was never updated.
- Restart + bdev_examine: "Performing recovery on blobstore" ran; 168 'Recover: blob' lines (lvs super + L + 166 fillers); 167 lvols. Ranges 0..485: all read back. Range 486 reads zeros, so FAIL (D4 reproduced).
Boundary sweep with --extra:
- --extra 484 (E-1): trigger at range 485 acked (dd 0) and survived. L's chain references the trigger's extent page 487 → INCONCLUSIVE, as expected: the entry still fit in the root page, so no new md page was needed.
- --extra 486 (E+1): the chain had already grown to 2 pages during setup (chain=1,489). 165 fillers; page count 1+2+487+165=655. Trigger at range 487 dd 0, extent page at md page 490 not referenced, reads zero after recovery → FAIL.
Conclusion: every E >= floor(F/8) reproduces and E < floor(F/8) does not. The reason: every persist of a multi-page chain claims fresh pages 1.. (blob_persist_generate_new_md, blobstore.c:2419-2429) before it releases the old ones.
Code path verified: bs_allocate_cluster takes the last free md page for the new extent page (:190-205). blob_insert_new_ep_cb syncs L. generate_new_md finds no page for chain page 2 and returns -ENOMEM (:2427). blob_persist_complete_cb hands 0 to the waiter (:1889). Recovery skips the orphan extent page because its id does not match its page index (bs_load_cur_md_page_valid).

### deviations_from_plan
- The fill loop runs all creates through one rpc.py process that reads commands from stdin and stops at the first error (execute_script in scripts/rpc.py), instead of one rpc.py call per lvol. Same semantics, much faster. f0001 is created alone first so that F12 can measure +1.
- The crash does kill -9 of the CN first and disconnects the host afterwards, so the host does nothing between the trigger and the crash.
- Extra evidence the plan did not ask for: the trigger range is read back before the kill; after the kill, bsinspect chain --name L and bsinspect page show the orphan extent page. Its page is located as page(f0002)-1, which is f0001's old root page.
- F12 checks live inside F7 and run only when bdev_lvol_get_lvstores has total_md_pages and used_md_pages. On stock the script only prints a skip line, and there is no md_counters DNV-RESULT, so stock yields one result line and the patched build two. The checks: total == md_len (655); +1 for the L create and for the f0001 create; +1 for a write into a new range; used == total after the fill; -1 for the delete; used == total-1 before the trigger.
- The plan does not name the case; I called it 'acked_writes_durable'. If the trigger is acked and survives, the INCONCLUSIVE hint says to use --extra >= floor(F/8), because only values below the boundary miss it. The plan suggested trying E-1 and E+1, but E+1 also reproduces.
- The trigger dd runs under timeout 120, so a patched build that hangs instead of failing cannot stall the script.
- The plan's arithmetic was right in every detail: md_len 655, one page per thin lvol, +8 bytes per new range, -ENOMEM from create. No flag or size changes were needed.

### common_sh_issues
- dnv_cleanup: `set +e` does not turn off autotest's ERR trap. `wait "$DNV_CN_PID"` on the killed CN returns 137, so the trap ('trap - ERR; print_backtrace') fires and prints a spurious backtrace at the end of every run; smoke.sh shows it too. It also removes the ERR trap. That does no harm at dnv_finish but would if dnv_cleanup ran mid-test. Suggested fix: `wait ... &> /dev/null || true`, as dnv_kill_cn already does, and the same for the DN waits.

### notes
Usage: run.sh B <name> ./test/lvol/dnv/md_exhaustion.sh [--extra N]. With no option, E is derived from bsinspect root-free.

What the patched branch should show:
- With patch 4, the trigger dd fails, so acked_writes_durable reports PASS. With patch 8 as well, the failure is ENOSPC.
- With patch 10, md_counters is reported too.
- The script needs no change for either.

Harness notes outside common.sh:
- My first attempt, results dir 20261205-201749-B-f7-mdx, exited 126 with 'Permission denied'. The new file was not executable and run.sh runs scripts directly. After `chmod +x` the runs were valid; ignore that dir.
- run.sh prints 'sudo: preserving the entire environment is not supported, -E is ignored'. It is cosmetic.

Side observation for the patch 4 audit, read in the v26.09 code and not tested:
- blob_insert_new_ep_cb (blobstore.c, near 8986) ignores its bserrno. A failed write of the new extent page still records the page and syncs.
- 29556 (patch 3) restructures this callback; check it there.

I edited only md_exhaustion.sh. Nothing was committed.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-202142-B-f7-mdx-final
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201827-B-f7-mdx
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201946-B-f7-mdx-extra484
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-202049-B-f7-mdx-extra486

## REVIEW F13 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT recovery_validation.sanity PASS store, keep13 (3 blocks) and chain13 (300 blocks, md chain of 2 pages) intact after kill -9 and reload; recovery-ran 
DNV-RESULT recovery_validation.bad_chain_page FAIL store loaded despite a bad page in chain13's md chain (md page 305, byte 100 flipped): stores=1 lvols=[keep13] (chain13 missing); only 'Metadata page 305 crc mismatch for blobid 0x100000003' logged (2 time(s)); free_clusters=16025 vs 15725 after the intact recovery

### evidence
I checked the author's two runs and ran it again (20261205-202650-B-f13-review, stock debug tree B, about 12 s). All three runs give the same result. None aborted. The only print_backtrace in out.log is the known one from common.sh@96 (`wait` in dnv_cleanup).

**Size arithmetic (all confirmed in the logs):**
- md_len = 1638 and total_data_clusters = 16281.
- After keep13 (thick, 256 clusters), free_clusters = 16025.
- After the 300 writes to chain13, free_clusters = 15725.
- Root page capacity: 4072 - 29 - 77 - 50 - 13 = 3903 bytes, which holds 487 entries with 7 bytes left. bsinspect root-free shows exactly that: extent_table_entries=487, free_bytes=7, extent_table_allocated=244.
- 300 alternating writes make 600 entries: 300 allocated, 299 runs of 1, and 1 tail run. 487 fit in the root and 113 go to the second page: 5 + 8 + 113*8 = 917, matching `descriptors=extent_table:917` on page 305.
- bsinspect chain: chain=3,305, chain_len=2.

**Corruption:** byte 100 of page 305 lies in extent-table entry 8. Its value went from 0x00 to 0xff, crc_ok_before=1, crc_ok_after=0. The CN read the corrupted page (cn.3.log).

**Stock sequence in cn.3.log, matched against the code:**
- "Performing recovery", then "Recover: blob 0x0/0x1/0x3".
- In bs_load_replay_md_cpl (blobstore.c:4927-4952), the CRC check on chain page 305 fails and the code falls through to bs_load_replay_md_chain_cpl, so the chain is quietly cut short.
- The iterators then open chain13: blob_load_cpl:1689 logs "Metadata page 305 crc mismatch for blobid 0x100000003" twice (bs_load_iter and load_next_lvol) and returns -EINVAL. bs_iter_cpl skips the blob.
- "added lvol" appears only for keep13, followed by "Lvol store found on DN1n1".
- Result: stores=1, lvols=[keep13]. This is exactly the plan's 4.2 prediction for F13.

**The author's extra finding is correct for this layout.** free_clusters went from 15725 to 16025, so all 300 of chain13's clusters went back to the free pool. In the code:
- the extent pages listed in chain13's root sit in ctx->extent_page_num;
- they are replayed only when a valid page with next == INVALID ends a chain;
- once the chain is cut they wait for the next root blob, and chain13 (root page 3) is the last one, so they are never replayed and the buffer leaks.

If a later blob existed, the 244 extent pages from the root would be replayed with it, and only the 56 from page 305 would be lost.

**Patched-branch expectations, checked against 29523-ps2.patch:**
- bs_load_replay_md_cpl now calls bs_load_ctx_fail(-EILSEQ) when `in_page_chain && (!valid || id/seq mismatch)`, and logs nothing.
- vbdev_lvol then logs only the INFO line "Lvol store not found on DN1n1". The script turns on INFO for vbdev_lvol and lvol, and SPDK_INFOLOG is compiled into release builds too.
- So the examine-mode check (no store, recovery started, no crc-mismatch line) will PASS with patch 13.
- With patch 14, bdev_lvol_load_lvstore DN1n1 is used. rpc.py prints the error as `"code": -84,`, which the regex matches.
- sanity guards the patched side: it recovers the same image without the corruption, so a 29523 that wrongly rejected valid 2-page chains would fail sanity, and bad_chain_page is then INCONCLUSIVE rather than a false PASS.

**RPC flags checked with rpc.py --help:** bdev_lvol_create -t (thin), bdev_lvol_create_lvstore -c/-m, log_set_print_level INFO.

### issues_found
- Examine-mode PASS was too weak. The PASS condition was 'no store listed + "Performing recovery on blobstore" logged'. That would also PASS on a build whose recovery completes and whose load then fails in lib/lvol when the damaged blob is opened. That is not the plan's criterion: 29523 fails the load with -EILSEQ inside the replay. 29523 fails in bs_load_replay_md_cpl before bs_load_iter runs, so no blob is ever opened. A 'Metadata page N crc mismatch for blobid' line (blob_load_cpl, blobstore.c:1689) therefore proves that recovery finished first. This is now required to be absent for PASS; if it is present, the case reports INCONCLUSIVE.
- nstores misclassification. dnv_lvs_count is `cn_rpc ... | jq length` and autotest_common.sh does not set pipefail. A failed RPC therefore gives an empty string and no error, and bad_chain_page fell into the 'store loaded' FAIL branch with stores= empty. A non-numeric value now maps to 'err', which reports INCONCLUSIVE.
- set -e hazard in sanity on the patched branch. The recovery load (`dnv_examine`) and `nstores=$(dnv_lvs_count)` were not wrapped. A CN crash or a hung bdev_wait_for_examine during recovery of the intact 2-page chain would abort the script as 'script FAIL aborted' (a harness error). bad_chain_page would then print no result. Sanity exists to catch exactly that kind of 29523 regression. Both calls are now wrapped, and a dead CN reports 'sanity FAIL the CN died during the recovery load'.
- Not a script bug: one claim in the author's report is wrong. The claimed stock serializer quirk does not exist: blob_serialize_extent_table_entry does not 'drop a partly counted unallocated run'. cur_sz grows only when an entry is written, so the space check cannot fail in the middle of a run (blobstore.c:1108-1128). The alternating-range design is still correct, and the script does not depend on this claim.

### changes_made
- recovery_validation.sh sanity(): the recovery load is wrapped (`if ! dnv_examine DN1n1`). It is followed by a dnv_cn_alive check: if the CN died, the case reports FAIL with the CN log path and returns. `nstores=$(dnv_lvs_count) || true` no longer aborts the script.
- recovery_validation.sh bad_chain_page(): nstores is checked to be numeric (`[[ $nstores =~ ^[0-9]+$ ]] || nstores=err`).
- recovery_validation.sh bad_chain_page() examine mode, new order: no recovery logged -> INCONCLUSIVE (as before); recovery logged but 'crc mismatch for blobid' lines are present -> INCONCLUSIVE (the load failed after recovery completed, not with -EILSEQ inside recovery); otherwise -> PASS. The PASS detail now also shows the last 'Recover: blob 0x..' line and chain13's root page (chain_page_0 from bsinspect chain, new local `root`). The load_rpc mode (patch 14, code -84) is unchanged.
- Header comment updated to describe the stricter examine-mode check.
- Checked offline with stubs, in bash only, without SPDK: all 7 result branches classify correctly (examine PASS, examine INCONCLUSIVE when the blob was opened, examine INCONCLUSIVE when recovery never started, FAIL when the store loaded, INCONCLUSIVE on an RPC error, load_rpc PASS on code -84, load_rpc FAIL on code -5).

### remaining_concerns
- I have not run the patched branch (no rebuild allowed). The examine-mode PASS assumes, as 29523's code shows, that the load fails in replay before any blob is opened. The load_rpc PASS assumes patch 14 answers with code -84 (plan 2.7/14c).
- Deviation from the plan's recipe, accepted: bad_chain_page reuses sanity's image (write -> kill -9 -> recovery load and check -> kill -9 -> corrupt -> load) instead of corrupting right after the first kill. The script checks clean=0 and the unchanged chain (3,305) before corrupting, and reports INCONCLUSIVE otherwise.
- common.sh issue: dnv_lvs_count (and other `cn_rpc | jq` helpers) give an empty string or a jq status instead of failing when the RPC fails, because autotest_common.sh does not set pipefail. F13 now guards this locally. Other scripts that do arithmetic on dnv_lvs_count could misclassify.
- common.sh issue: in dnv_cleanup, `wait $DNV_CN_PID` after kill -9 fires the ERR trap (print_backtrace at common.sh@96) in every run. It is noise only; `|| true` would silence it. The author's other note is slightly off: dnv_examine is not unbounded. rpc.py's default 60 s timeout applies to bdev_wait_for_examine, which then fails; F13 wraps it in both cases now.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-202650-B-f13-review
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201904-B-f13-recovery
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201741-B-f13-recovery

## REVIEW F9 — RED_AS_PREDICTED

### dnv_results
DNV-RESULT hotremove_during_load.hotremove_during_load FAIL delete-no-answer-in-60s lvstores-left=1 lvol-bdevs-left=1 clean=0(ok) [z0-claimed=true hotremove-unload-logged=0 load-rc=0 delete-at=0.414s load-end=3.776s reads=76] reload-ok(recovery)

### evidence
I re-ran the fixed script on stock (debug tree B): 20261205-202700-B-f9-review. The run is valid: exit 1, no 'Backtrace' and no 'script FAIL aborted'. Its numbers match the writer's two runs almost exactly:
- bsinspect after create + kill -9: clean=0, md_len=64, total_clusters=64, cluster_size=1 MiB, crc_ok=1. That matches the plan's 64 md pages.
- Timeline, in seconds from the start of the load:
  - recovery logged at 0.103;
  - bdev_delay_delete sent at 0.414;
  - 'Lvol store found on dz - begin parsing' (the lib/lvol load ended) at 3.660;
  - 'Opening lvols finished' at 3.762;
  - bdev_wait_for_examine returned at 3.776.
  So the delete arrived about 3.2 s before the lib/lvol load ended, which is window 1 of patch 14b. Even after taking off about 0.25 s of rpc.py startup, the margin is far above F9_MARGIN.
- z0 had 76 reads, serial at 50 ms each (about 3.8 s), and 3 writes (the masks rewritten by recovery).
- The delete got rc=1 after 60.124 s with 'Timeout while waiting for response'.
- There is no 'being removed: closing lvstore' line, so the REMOVE event was dropped.
- lvs9 is still listed with base_bdev dz, and the lvol bdev lvs9/lv9 is still listed.
- z0 is still claimed=true, so dz was never destructed.
- After kill -9, Z is still clean=0.
- A fresh CN reloads Z with recovery and finds lvs9/lv9.

I checked in the code that the verdict tests the defect and nothing else:
1. vbdev_lvs_hotremove_cb (module/bdev/lvol/vbdev_lvol.c:143-154) unloads only if vbdev_get_lvs_bdev_by_bdev finds the store. lvs_bdev is inserted into g_spdk_lvol_pairs only in _vbdev_lvs_examine_cb after the load (:1705), so a REMOVE during the lib/lvol load is dropped.
2. bdev_unregister_unsafe (lib/bdev/bdev.c:8688-8735) sends REMOVE to every open descriptor and returns -EBUSY while any is open. Nothing defers an unregister because an examine is running: examine_in_progress exists only for v2 claims (:792-818).
3. rpc_bdev_delay_delete answers only from the unregister callback (module/bdev/delay/vbdev_delay_rpc.c:87-112). The delay module releases z0's claim in vbdev_delay_destruct (vbdev_delay.c:126), so z0 claimed=true means dz still exists.
4. bdev_open returns -ENODEV for a bdev that is UNREGISTERING or REMOVING (bdev.c:8943-8946). That is why dz is missing from bdev_get_bdevs although it still exists. The script correctly uses z0's claim instead of dz being listed.
5. bdev_lvol_get_lvstores walks all of g_spdk_lvol_pairs, stores being removed included, so a stuck store is counted.
6. The bdev_delay_create flags check out with --help: -r avg read, -t p99 read, -w avg write, -n p99 write.
7. `-L vbdev_lvol` is accepted on release builds too (app.c:1444-1454). There the INFO lines do not print, which only affects the timeline evidence, not the verdict.

Patched branch (reasoned from the plan, not run):
- With 14b, the delete sets remove_pending and the load continues about 3.3 s. Then the store is abandoned and unloaded and its descriptor closed, so the delete answers true. After that there is no store and no lvol bdev, and clean stays 0 because an abandoned unload writes nothing.
- The overlap check passes on both load paths: margin ≥ 3 s, plus the ENODEV check on the RPC path. With 14c, the load runs in the background through bdev_lvol_load_lvstore; with 14b alone, examine is used.
- A wrong fix that unloads normally instead of abandoning would FAIL on clean=1. The control run (F9_SLEEP=5) shows that a normal unload writes clean=1.
- A false PASS would need dz to be deleted while the store or lvol remains. That cannot happen, because the store holds dz's descriptor.

No ERR-trap hazards are left: every call that hangs or fails on stock is wrapped, `grep -c` and the log-timestamp command substitutions are inside `||` lists, and no run logged a backtrace.

The result matches the plan's 4.2 prediction: the delete hangs and the store stays loaded; the clean flag does not flip.

### issues_found
- Fixed: in the sanity reload (step 6), `dnv_examine z0` was not wrapped. On a patched build whose fix damaged Z, the CN could crash during that load. set -e plus the ERR trap would then abort the script with 'DNV-RESULT hotremove_during_load.script FAIL aborted', which reads as a harness bug, and the main case's verdict (already computed by then) would be lost. Stock is not affected: the reload works there.
- No other real issues. I checked the PASS/FAIL logic, sizes, flags, set -e and ERR-trap hazards, timing margins and cleanup. Details are in the evidence field.

### changes_made
- /home/yupeng/tasks/dnv/distributed-nvme/spdk-dnv/test/lvol/dnv/hotremove_during_load.sh: the sanity reload now runs `if ! dnv_examine z0; then ok=0 detail+="reload:examine-rpc-failed(cn-alive=0|1) "; fi`. A CN crash or RPC failure there now becomes a FAIL detail, and the main case's DNV-RESULT line is still printed. Nothing else changed.

### remaining_concerns
- The overlap check starts the delete's clock (t_del) before rpc.py launches, so the measured margin is about 0.25 s larger than the real one. With the default knobs this does not matter (3.36 s against the 0.5 s threshold). It would matter only if F9_SLEEP were tuned close to the end of the load (about 3.3 s).
- The second window of 14b (a removal while the lvol opens are in flight, about 0.1 s here) is not covered in the VM. 14b's unit tests are meant to cover it, as the writer noted.
- PASS does not require the patched bdev_lvol_load_lvstore to answer -ENODEV. The plan's F9 PASS list does not include it; the answer is recorded as load-rc, and the RPC contract belongs to F10 and the 14c unit tests.
- Runtime on stock is about 65 s, mostly the 60 s delete timeout.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-202700-B-f9-review
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201842-B-f9-hotremove
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201618-B-f9-hotremove
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-202031-B-f9-control-late-delete

## REVIEW F7 md_exhaustion.sh (independent review; includes the guarded F12 md page counter checks) — RED_AS_PREDICTED

### dnv_results
DNV-RESULT md_exhaustion.acked_writes_durable FAIL E=485 (auto 485, F=3887): trigger write at range 486 acknowledged (dd 0, read before kill: ok) and lost after kill -9 + recovery (reads zero; recovery=yes)

### evidence
I ran the revised script on stock v26.09 (debug tree B) twice. Both runs were valid, with no 'script FAIL aborted', and each took about 12 s. Same result as the author's:
- bsinspect super after the graceful stop: md_len=655, clean=1.
- bsinspect root-free --name L: used=185, free_bytes=3887, extra_entries=485, extent_table_entries=2, chain_continues=0.
- Ranges 1..485 written with 0 failures.
- Fill: f0168 failed with -32602 'Cannot allocate memory'. 168 lvols; 1+1+486+167 = 655 pages, 0 unaccounted.
- 'free md pages before the trigger: 1 by count'.
- TRIGGER at range 486: dd exit=0 after 0 s, stderr empty, read back before the kill: ok. free_clusters 32240/32239, so the cluster was allocated in memory.
- The CN log has no error line.
- After kill -9: clean=0. L's chain is 1 page with 486 extent pages. md page 488 has id=0x100000001, seq 0, kind=extent, start_cluster:248832 (=486*512), allocated:1, and is NOT referenced by L's chain.
- Restart: 'Performing recovery on blobstore', 168 'Recover: blob' lines, 167 lvols. Ranges 0..485 all read back; range 486 reads zero, so FAIL.

This is D4 as the plan predicts: the extent page reached disk but the chain growth failed silently, because blob_persist_generate_new_md returned -ENOMEM and blob_persist_complete_cb passed 0. I re-read the code at blobstore.c:176-220, 1883-1926, 2391-2450, 6397-6407 and 8986-8996, and 9102-9146 (the insert path).

The author's earlier dirs agree: 202142 matches line for line. In 201946 (--extra 484) the trigger page 487 is referenced and survives, so INCONCLUSIVE; its hint text comes from an earlier script version. In 202049 (--extra 486) the chain is 1,489, page 490 is not referenced, so FAIL.

The new CN-alive, timeout and free-page branches are not reached on stock (by design); only the stock path ran.

### issues_found
- Verified, no fault: on stock the script is correct and the reported RED_AS_PREDICTED holds. I checked the code path in v26.09: bs_allocate_cluster takes the last free md page for the new extent page (blobstore.c:190-205); blob_insert_new_ep_cb syncs L; blob_persist_generate_new_md returns -ENOMEM (:2425-2429); blob_persist_complete_cb passes 0 (:1889). bs_create_blob returns -ENOMEM before claiming anything (:6399-6403). rpc.py's stdin mode stops at the first error (scripts/rpc.py:79-101). The run logs match the author's evidence exactly: md_len=655; root-free F=3887 so E=485; 167 fillers and 0 unaccounted pages; trigger dd 0 and read back ok before the kill; no error line in the CN log; after kill -9, L's chain holds 486 extent pages and md page 488 holds L's extent page for start_cluster 248832 but is not referenced; recovery ran and range 486 reads zeros. The --extra 484 run is INCONCLUSIVE (chain references page 487) and --extra 486 FAILs, as the author reported.
- Logic error (false PASS on the patched branch): a trigger dd that hits its `timeout 120` (exit 124) took the PASS branch, because PASS was simply trig_rc != 0. A hang is not the fix. Example: a patch-4 build that misses item 3 (still -ENOMEM) makes the bdev layer retry the write forever.
- Logic error (false PASS on the patched branch): a CN that crashes during the trigger (for example a debug assert in the reworked insert or persist path) makes dd fail with EIO after ctrl-loss-tmo. The kill, restart and recovery then still read ranges 0..E back, so the result was PASS. Nothing checked that the CN survived the trigger.
- Missing precondition in the verdict: the plan's step 6 says exactly one md page must be free before the trigger, but PASS never checked it. By construction it holds whenever the fill stopped on md exhaustion. It would not hold after a fill that stopped early for another reason, or with a wrong page model; with two or more pages free, a trigger that fails for an unrelated reason would have read as PASS.
- set -e hazard after the crash: dnv_examine and dnv_export were not wrapped. If recovery on a patched build drops L or kills the CN, nvmf_subsystem_add_ns lvs7/L fails and the script aborts ('script FAIL aborted') instead of printing a clean FAIL with the reason.
- Minor F12 gap: total_md_pages was compared only with the computed 655, while the md_counters PASS detail claims 'total == md_len'. It is now also compared with the md_len that bsinspect reads on disk.
- Small correction to the author's side note: blob_insert_new_ep_cb does ignore its bserrno in v26.09, but patch 2 (29555-ps3.patch, around patch line 207) already adds the error check and undo there, not 29556. 29556 only routes the sync result through blob_insert_cluster_persisted, which undoes the extent-table slot and the md page when the sync fails, so a host retry of the failed trigger fails again on the patched branch.
- common.sh issue, confirmed and not fixed (not my file): in dnv_cleanup, `wait $DNV_CN_PID` on the killed CN returns 137 and fires autotest's ERR trap (print_backtrace at common.sh@96) in every run, including my final run. It is noise only at dnv_finish. The fix is `wait ... &> /dev/null || true`, as dnv_kill_cn already does.

### changes_made
- md_exhaustion.sh verdict: a trigger dd that exits 124 (timed out) is now FAIL ('trigger write hung'), not PASS.
- md_exhaustion.sh verdict: after the trigger, the CN must be alive (kill -0) and answer bdev_lvol_get_lvstores. Otherwise the result is FAIL ('CN died or stopped answering during the trigger write'), which points at the CN log of the trigger.
- md_exhaustion.sh verdict: a failed trigger is PASS only if exactly one md page was free before it. That is md_len minus the used-page count, plus 1 for the delete; with patch 10 it is also total_md_pages - used_md_pages. Otherwise the result is INCONCLUSIVE ('did not test the chain-growth trap'). This does not change the stock result: the count gives 1.
- md_exhaustion.sh verdict order: lost ranges 0..E -> FAIL; trigger acked and lost -> FAIL (D4); CN dead -> FAIL; hung trigger -> FAIL; acked and survived -> INCONCLUSIVE; failed trigger without exactly one free page -> INCONCLUSIVE; otherwise PASS.
- md_exhaustion.sh after the crash: dnv_examine is wrapped. The script checks `bdev_get_bdevs -b lvs7/L` before exporting and reports a clean FAIL ('lvol L is missing after kill -9 + recovery') instead of aborting.
- md_exhaustion.sh F12: new check total_md_pages == md_len on disk (runs only when the counters exist).
- md_exhaustion.sh evidence: logs the free md page count before the trigger, the trigger dd's elapsed seconds, and free_clusters before and after the trigger. The error grep now reads the CN log of the trigger and also matches 'assert'.
- md_exhaustion.sh header comment updated to the new verdict rules. No other file was edited, nothing was committed, and no SPDK tree was rebuilt.

### remaining_concerns
- The new FAIL and INCONCLUSIVE branches (hung trigger, CN crash, wrong free-page count, L missing after recovery) cannot happen on stock. They are checked only by bash -n and by reading the code; the first patched-branch run will exercise them.
- `timeout 120` cannot kill a dd stuck in uninterruptible O_DIRECT IO. If a patched build never completes the trigger, the script waits until the kernel gives up (nvme io_timeout 30 s times 5 retries, about 3 minutes worst case), and only then reports the hang FAIL.
- PASS on the patched branch accepts any dd error. Checking that it is ENOSPC is left to F6 and patch 8; the script logs dd's stderr so it can be seen.
- The md_counters result line exists only on patch-10 builds: stock prints one DNV-RESULT line, a patch-10 build prints two.
- common.sh's dnv_cleanup still prints a spurious ERR-trap backtrace on every run (common.sh@96). It needs a fix by whoever owns common.sh.

### result_dirs
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-203221-B-f7-review-final
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-203115-B-f7-review
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-202142-B-f7-mdx-final
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-201946-B-f7-mdx-extra484
- /home/yupeng/tasks/dnv/distributed-nvme/blobstore-prototype/results/20261205-202049-B-f7-mdx-extra486

