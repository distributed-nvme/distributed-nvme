# Prototype results written into the investigation record (2026-12-06)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Record: `docs/investigation` (`INV`). Rule: plan 0.2 rule 7 and
7.2. Only `TO_MEASURE.md` and `CORRECTIONS.md` were changed, and only by adding lines. No other record
file, no `spdk-dnv*` tree and no SPDK run was touched. Nothing was committed.

Files in this folder:
- `orig/TO_MEASURE.md` (local only, not in the repo), `orig/CORRECTIONS.md` (local only, not in the repo): the two files as they were before the edit (copied with
  `cp -p`; sha256 ccc9b9de... and 0da4d2cf... matched the record before editing).
- `to_measure.diff` (local only, not in the repo), `corrections.diff` (local only, not in the repo): `diff -u orig/<file> $INV/<file>` (local only, not in the repo).
- `verify_additive.py` (local only, not in the repo), `verify_additive.out` (local only, not in the repo): the check that both diffs only add lines. It reads each
  diff (only the `---`/`+++` headers, `@@` lines, context lines and `+` lines are allowed) and runs
  difflib on orig vs current (only `equal` and `insert` opcodes are allowed). Result: only additions.
- `writer-v1/` (local only, not in the repo): the two record files, diffs and check output as the writer left them (08:52-08:54),
  kept so the fixer pass can be compared with them.
- `build_additions.py` (local only, not in the repo): the fixer pass's builder. It writes orig/<file> (local only, not in the repo) plus the added blocks at fixed
  anchors (prose and bullets wrapped at 95 columns, code spans and number-unit pairs never split, a
  check that no wrapped line starts a Markdown block). The part I table rows come from `writer-v1/` (local only, not in the repo)
  with three edits. The record files now in place are its output (sha256 TO_MEASURE.md b2c6c305...,
  CORRECTIONS.md a25de22a...).
- `pre-m2m3/` (local only, not in the repo): the builder as it was before the M2/M3 pass (copied from the session scratchpad, where
  it was its only copy) and its TO_MEASURE.md output (sha256 b2c6c305..., the record before that pass).
- `m2m3-writer/`: the M2/M3 writer's builder, TO_MEASURE.md (5dd1500a...), `to_measure.diff` (local only, not in the repo),
  `verify_additive.out` (local only, not in the repo) and `notes.md` as the writer left them (09:54-09:55), before its fixer pass.
- Current state (after the M2/M3 fixer pass, section at the end): TO_MEASURE.md sha256 c307d61a...,
  CORRECTIONS.md still a25de22a....

## What was added to TO_MEASURE.md

1. A short paragraph after "Status of every item on 2026-12-04: **not done**." (line 13), with a blank
   line before it (fixer pass), so it renders as its own paragraph: which items got results on
   2026-12-06 and where. The existing line is unchanged.
2. A block "Results added on 2026-12-06 (VM-only, prototype):" directly below three tables, tables intact:
   - below the table of "First: the tests the two opinions put first": a setup paragraph (VM, bases,
     topology, stock/patched commits, dates, folder root) and item 2;
   - below the table of "The promise that a volume never shows old bytes": a short setup paragraph and
     items 4 and 5;
   - below the table of "The lvol store": a short setup paragraph and items 14, 16 and 19.
   Each bullet: test, setup, stock vs patched with the key numbers, what it does not answer, the result
   folders (relative to `results/` (local only, not in the repo)), "VM-only, prototype".

| Item | Tests | Main sources |
|---|---|---|
| 2 | F4 (stock 5/5 hang, patched 0 s, debug+release); F10 abandon, abandon_quiesced, failing_base (patched only), red check | `*-B-suite-stock-final.txt`, `*-B-suite-r3fix.txt`, `*-C-suite-p16rel.txt`, `*-B-suite-r3fix-red-f10q.txt`, phase-1 agent reports |
| 4 | F1 old_bytes (stock 4/4: 1,044,480 bytes of 0xA5; patched zero), wz_noop partial case, F11 (old-bytes case after a `save_config` replay and on an examine load; the -EBUSY refusal stays in PROGRESS) | same suites, agent reports (F1 writer) |
| 5 | F1 wz_noop, wz_allocated, kernel BLKZEROOUT info | same; F1 writer report (ONCS, DLFEAT, write_zeroes_max_bytes, num_write_ops) |
| 14 | F3 stock debug 5/5 and release 4/4 reproduced in round 1; patched debug 5 and 10 rounds, release 30 rounds not reproduced | suites, `*-B-suite-p16-f3x10.txt`, F3 writer report |
| 16 | F2 stock 5/5 FAIL, patched PASS debug+release | suites, F2 writer and review reports |
| 19 | F4 (as item 2, with the in-memory inconsistency after the failed resize) | suites, F4 writer report |

Items 3, 6 and 17 were not written (M1 not possible without NVMe disks; M2/M3 still running), and the
added text says nothing about them.

## What was added to CORRECTIONS.md

A new part at the end, "## I. Statements changed by the blobstore prototype's tests (2026-12-06)", with an
intro and rows I1 to I4 in the file's format (`| # | First said | Corrected to | Where |`). Fixer pass: one
paragraph added to the file's intro, after the "Part H, added on 2026-12-05" paragraph (the precedent set
when part H was added), announcing part I and saying that the intro's "Nothing was built or run" does not
cover it. The intro's existing lines are unchanged.

| Row | First statement (record) | What the prototype found | Basis |
|---|---|---|---|
| I1 | round 5 R2 section 0 item 8, 3.5; round 5 README new finding 11: 29555's freeze may miss unmap frees in flight; narrow, inferred, not reproduced | reproduced with one held IO (unmap in flight, or a free queued behind another blob's free): assert (extent configs) or the clone loses the cluster holding an acknowledged write (no-extent configs); resize-shrink heap overflow | unit tests, `20261205-2007-p3a-freeze-unmap-free/` |
| I2 | round 5 R2 3.8: fix = wait while the head of `pending_free_cluster` is the blob | built and run: does not fix either route; committed fix = per-channel `frees_in_flight` list | unit tests, same folder (`plan-head-only-fix/`, `green/`) |
| I3 | grilling Q15/Q33, round 5 R3 1.4 and 5 item 2, README new finding 8: 29523 makes loads fail loudly instead of losing data; worth carrying | an interrupted delete of a blob with a 2+-page md chain makes every unclean load of the whole store fail with -EILSEQ (force_recover no help); without 29523 the load succeeds and leaks the root page and id; draft 13a pending the author | unit tests, `20261206-0234-p13-29523/` |
| I4 | `lvol-features` Q1a, `topics/02` "Snapshots and clones": a crash in the middle of a snapshot creation is repaired at the next load | not for a snapshot of an lvol that already has one: the load's cleanup of the unfinished snapshot asserts in `blob_get_snapshot_and_clone_entries` (NULL deref in release, by reading); seen after a failed md sync + reload; the crash case is by reading | unit tests, `20261205-2039-p4-persist-errors/`, `20261205-2232-p4-rework/`; code read again in `spdk-26.09` |

## Deviations from the task text

1. **Part I rests on unit tests, not VM tests.** The task asked for an intro saying the rows rest on VM
   tests (VM-only, prototype). No VM result contradicts the record: every VM test reproduced the defect it
   aimed at as predicted (those results went into TO_MEASURE). The four rows that do change record
   statements all rest on CUnit unit tests run on the desktop (blob_ut, simulated device), on v26.09 with
   some of the prototype's patches. Writing "VM-only" on them would be wrong, so the intro and each row say
   "unit tests on the desktop; prototype", and the intro states that the VM results (VM-only, prototype)
   correct nothing in that part.
2. **Item 5 hops.** The task described the hops as "aio-backed DN through NVMe/TCP to the CN lvol and the
   kernel host". F1 has no disk node: its base is an aio file (`--fallocate`) created in the CN process.
   The hops observed are kernel host -> NVMe/TCP -> CN target -> lvol bdev (native Write Zeroes); the
   lvol -> aio hop was not observed. No test covered "read after deallocate returns zeros"; the item says
   so. The only related fact recorded is that the target reports DLFEAT=0; that the kernel then never
   sets DEAC is the test script's reading of the kernel, not an observation (marked so in the item).
3. **Item 14.** F3 creates snapshots only; snapshot delete was not tested, and the "full drain" variant
   was not run. Both are stated.
4. **Item 2.** F10 has no stock comparison (its RPCs are new); stated.

## Dropped candidates (no matching record statement is contradicted)

1. **Write Zeroes on a thin lvol (F1 wz_noop).** Confirms the record: round 5 R1 P1.4 ("Yes, it
   allocates. It is not a no-op"), round 5 README new finding 2, `topics/02` ("a write-zeroes sent through
   an lvol maps the cluster first and zeroes it after"). That a partial Write Zeroes leaves old bytes in
   the rest of the new cluster follows from those. `topics/02` "The lab's aio disks carry out a Write
   Zeroes as real writes of zeros" was not tested (F1's aio had `--fallocate` and its lvol -> aio hop was
   not observed; F3's aio without `--fallocate` emulated the md-region zeroing, consistent with
   `topics/04`). Results are in items 4 and 5.
2. **F6 error statuses.** Confirms `topics/02` (Internal Device Error without DNR; Capacity Exceeded after
   up to five retries), `topics/03` (retries take milliseconds) and H7. The F6 review counted 48 failed
   lvol IOs for the failing 1 MiB write: 8 commands x (1 + 5 retries), all within 0.01 s (CRD 0). Not a
   TO_MEASURE item, so it stays in PROGRESS. Note: PROGRESS "Phase 1 results" says the stock dd failed
   "immediately, not after retries"; the review shows the retries did happen, silently and without delay.
   PROGRESS was not edited here.
3. **F7's computed trigger.** Reproduced at the computed E = 485 with no +/-1 search, confirming H1 and
   `topics/02` ("Error paths of an allocation", tagged [inferred]). The record says nothing about how E is
   computed (that is in the plan). No TO_MEASURE item; stays in PROGRESS.
4. **F4's inferred use-after-free.** Confirmed (CN segfault 2/2 on `bdev_lvol_get_lvols` in the stuck
   state; crash site not verified), as H2 and round 5 R2 section 0 item 1 describe. A confirmation that
   adds no condition is not a correction; it is written into items 19 and 2 instead.
5. **F9's inferred hang.** Confirmed as described (delete issued 0.41 s into a 3.8 s dirty load never
   answered; the load completed and kept the store and its lvol bdev; clean stayed 0): round 5 README new
   finding 6, R2 section 0 item 5. No TO_MEASURE item; stays in PROGRESS.
6. **Stock thick-resize-during-persist bug.** No record statement says that a resize racing an in-flight
   persist is safe; R2 2.3's description of when the extent-page phase runs is accurate. A new finding;
   stays in PROGRESS (candidate upstream report).
7. **The other snapshot/clone failure-path bugs found in patch 4** (half-reverted state after a failed
   snapshot or snapshot delete; the clone left frozen after a failed delete; the :6848 use-after-free; the
   :8293 clone-list corruption; the leftover SNAPSHOT_IN_PROGRESS blob naming origblob's extent pages; the
   in-place extent-page rewrite in delete not undone and its error ignored; the clone-create NULL
   dereference; the dirty-load free-cluster count). `topics/02` ("A snapshot delete whose metadata write
   fails after the clone's IO was frozen leaves that IO frozen") is confirmed, not changed. H3 ("a failed
   snapshot leaves no dirty blob") is about the dirty flag and still holds. Round 5 R2 3.6 says the
   clone-sync failure path "restores and unfreezes", but its next sentence says the cleanup branches do
   not unfreeze, which matches `topics/02`: an inconsistency inside R2 that the brief already resolves.
   The rest are new findings that no record statement contradicts. Only the crash-repair claim became a
   row (I4).
8. **Dated status statements** ("The race was not run" in `topics/02` "The snapshot race"; "None was
   reproduced" in `topics/02` "Not checked, estimated, or to be measured"; "Nothing was built or run" in
   README and elsewhere). They describe what the record's readers did by their date, not SPDK; the
   TO_MEASURE results supersede them. Fixing briefs is outside this task (rule 7).

## Results confirmed but left out of the record (no TO_MEASURE item)

F5 (growth limit and its report, matches H5 arithmetic), F7, F8 (a failed load marks the store clean, README
new finding 4), F9, F12, F13 (bad chain page: stock loads without the blob; 29523 fails the load), and the
stock findings listed in PROGRESS "Findings and deviations" (create-path races, the lib/lvol create-failure
descriptor leak, the stock rename alias bug from the F4 writer report). They stay in `PROGRESS.md` and
`results/` (local only, not in the repo).

## Fixer pass (2026-12-06, 09:15-09:25)

Two reviews (8 and 7 issues) were checked against the result folders; every issue below was verified
before a change. Only text the writer had added was rewritten; the record files were rebuilt from
`orig/` (local only, not in the repo) with `build_additions.py` (local only, not in the repo), the diffs regenerated, and `verify_additive.py` (local only, not in the repo) rerun. Result:
`to_measure.diff` (local only, not in the repo) added=176, 0 bad lines, 0 non-insert ops (124 -> 300 lines, 4 insert blocks);
`corrections.diff` (local only, not in the repo) added=28, 0 bad lines, 0 non-insert ops (491 -> 519 lines, 2 insert blocks); RESULT:
only additions. An independent check finds every orig line in order in the new files (125/125, 492/492
with the final empty split element). Only TO_MEASURE.md and CORRECTIONS.md in the record have a
2026-12-06 mtime. The orig/ (local only, not in the repo) copies still hash ccc9b9de... and 0da4d2cf.... Nothing committed, no
spdk-dnv* tree touched (v26.09 source read only in `spdk-26.09/`), no SPDK run.

Review 1:
1. Item 19 "(stock)" - real. num_allocated_clusters 64 and lvol bdev num_blocks 8192 (4 KiB blocks)
   after the failed resize also in `20261206-074117-B-r3fix-failing_base_teardown/out.log:183,188` and
   `20261206-080529-C-p16rel-failing_base_teardown/out.log:183,188`. Now "on both builds: the patched
   series does not change this inconsistency, it only makes the teardown answer".
2. Missing stock folders - real. Added F4 `200452`, `202051` (items 2, 19); F2 `200656`, `200823`,
   `200958` (item 16); F1 `201448` (item 4) and `200549` (item 5); item 14 now names all 9 full stock F3
   runs instead of "the -2, -3 and f3rev-full runs". All checked: each gives the claimed FAIL. The early
   F4 runs' DNV-RESULT lacks `M0-claimed=`, but their logs show `"claimed":true` in the stuck state, so
   "base still claimed, 5 of 5" holds.
3. Item 16 details - real. Now "within 5 to 6 ms" (0.005 s x3, 0.006 s x2); cores "two cores in two
   runs and one core in one (not recorded in the other two)"; held extent-page write and B's data on the
   base "in the 4 runs that traced the base's IO", with 200656 marked as the run without a trace.
   "Cluster 0 kept its data" kept: "P0 reads back" in all 5.
4. Draft test scripts - real (commit-msg file 20:35:02, stock-final suite from 20:34; early runs print
   different fields). Setup paragraph now says the `stock-final` runs used fb2ae0a83's scripts and the
   earlier ones drafts of them on the same v26.09 code; the two short setup paragraphs repeat it.
5. Item 14 release md page 0 - real (bsinspect gives only id 0x100000001 and a valid CRC). Now "a page
   of the lvol with a valid CRC (blob 0x100000001; by the race's mechanism, its extent page)".
6. I3 force_recover - real (notes.md of p13 reads the code; no test). Appended "(read, not tested)".
   Also found while checking: I3's exposure figures (about 500 extent pages, 1 TiB at 4 MiB) are
   computed (p13 notes.md:73-76) and the unit test used a large xattr; I3 now says "computed" and names
   the xattr test.
7. Item 5 framing and DLFEAT - real. Now "answered in part: Write Zeroes only, and only on a path the
   item does not list, from the kernel host over NVMe/TCP to an SPDK target and an lvol in the same
   process", and the deallocate bit is "a reading of the kernel, not observed".
8. Blank line before the status line - real; added (still an insertion).

Review 2:
1. CORRECTIONS intro does not announce part I - real (part H set the precedent: one intro paragraph at
   lines 15-16). Added one paragraph after it; it says the intro's "Nothing was built or run" does not
   cover part I. Line 28 untouched.
2. Part I label "unit tests on the desktop; prototype" instead of "VM-only, prototype" - kept, as the
   reviewer advises: every part I row rests on desktop blob_ut runs, so "VM-only" would be false, and
   plan 7.2 asks for the VM-only label on TO_MEASURE results only. Accepted deviation from the task
   text (see "Deviations" 1). The part I intro now also says that a row marks what is only read or
   computed.
3. Blank line - same as review 1 item 8.
4. ONCS is a controller field - real (the F1 log says "host: ONCS=301"). Now "The controller
   advertises it".
5. Long sentences and unwrapped prose - done: the four longest setup sentences were split, and all new
   prose and bullets are wrapped at 95 columns like the files' intros (bullets with a two-space
   continuation, as in CORRECTIONS part F). Part I table rows stay one line (Markdown tables).
6. I2 does not name its base - real (`plan-head-only-fix` was built on 8ed76ec76 = patches 1-3). Added
   "on the same base as I1 (v26.09 with 29522, 29555 and 29556)".
7. F11 in item 4 - trimmed to the item-4 results: the old-bytes case on a CN whose switch came only from
   a replayed `save_config`, and on an examine load (both all zero, debug and release; DNV-RESULT
   `options_config.old_bytes` and `.examine_load` PASS). The -EBUSY refusal is configuration only and
   stays in PROGRESS (task rule: results with no matching item stay there).

Also checked, no change needed: F10 numbers (7,967/0/0, 8,446/0/0; red check 8381 -> 8385, clean 0 ->
1; failing_base -5 in 0 s); the F4 segfault "2 of 2" is both cases of the one probe run (200825), now
written that way; v26.09 `bdev_io_update_io_stat` has no WRITE_ZEROES case, so "iostat does not count
Write Zeroes" holds; nvme-cli 2.16 (`20261205-200427-B-diag-f1-env`); free clusters 253 -> 252 -> 251
in all 4 stock F1 runs; all patched runs cited are at 6b7449242.

## M2/M3 pass (2026-12-06, 09:45-10:00): items 6 and 17

Input: `docs/evidence/blobstore/20261206-0752-m2m3/` v2, written after its methodology review (`summary.md`,
`tables.md`, `compact.md`; v2 runs `runs/20261206-091103-C-m2m3v2-m3-r1`, `-092120-...-m3-r2`,
`-093054-...-m3-r3`, `-091601-...-m2-r1`, `-092536-...-m2-r2`, `-093516-...-m2-r3`). Every number is
VM-only, emulated devices, prototype: one QEMU VM, PIIX3 IDE disk (queue_depth 1), aio bases on ext4
files, no NVMe, release build (`CONFIG_DEBUG=n`) at 6b7449242. The section "Items 3, 6 and 17 were not
written" above is history: 6 and 17 are written now, 3 is still not.

How the numbers were checked:
- `scripts/summarize_v2.py` was run again on the desktop (Python only; it reads the run logs and
  prints; output went to the scratchpad) with the six v2 runs. Its output matches `tables.md` and
  `compact.md` byte for byte.
- Raw spot checks: out.log headers (src 6b74492423ff, CONFIG_DEBUG=n, PIIX3 IDE, queue_depth 1,
  nr_requests 2); the kernel-host ONCS lines (301 with `--fallocate`, 297 without, wzbit=1 in all six);
  per-run M3 lines (emulated p50 per MiB over all 18 runs: 1.040-1.576 ms).
- Code read only (not run) in `spdk-dnv-rel`: `bdev_aio_io_type_supported` returns `fdisk->fallocate`
  for UNMAP and WRITE_ZEROES. `blob_allocate_and_copy_cluster` in the patched blobstore runs Write
  Zeroes, then the insert on the md thread, then re-executes the queued ops, and queues every later op
  of the channel behind `need_cluster_alloc`. The order of the serial rounds in item 17 comes from this
  reading.

What was added to TO_MEASURE.md (all of it built by `build_additions.py` (local only, not in the repo) from `orig/` (local only, not in the repo)):
1. The status paragraph that the earlier pass added after line 13 now also names items 6 and 17
   ("from its measurements M3 and M2 (VM-only, emulated devices, prototype)"). Against `orig/` (local only, not in the repo) it is
   still an insertion.
2. Item 6: a bullet at the end of the block under "The promise that a volume never shows old bytes",
   after item 5. It gives the M3 setup, native times (0.6 us p50 locally, 4.3 us over NVMe/TCP, at
   1 and 16 MiB alike), emulated times (1 MiB and 16 MiB p50 with ranges, 1.04-1.58 ms per MiB,
   397-548 MiB/s), why ONCS and `supported_io_types` do not tell the two apart, the comparison with the
   item's "few hundred MiB/s" estimate (an observation only), what is not answered, the folders and the
   label.
3. Item 17: a bullet between items 16 and 19 in the block under "The lvol store". It gives the M2 setup;
   QD1 off (first write 538-546 us, overwrite 273-282 us, gap 242-274 us, the attribution inferred);
   native on (+10.8 us p50, within noise; rates); QD32 native (+0.73-1.34 ms, -4 to -7%); emulated on
   (+1.31 / +4.65 ms, 528 / 191 per s, no zeros on the wire); QD32 scaling; fill rates; the comparison
   with the item's "three to four serial network rounds" premise (an observation only); a statement that
   the after-snapshot rate was NOT measured; what else is not answered; the folders and the label.
4. No new item. Item 3 (M1) was not written. Item 18 was not written either: M2's fill is of a volume
   that does not grow.

Builder changes: `STATUS`, `ITEM6`, `ITEM17` and their places in the block lists. `us` was added to the
units that never split from their number. No earlier added text contains "<number> us", so the earlier
blocks wrap as before. A difflib of TO_MEASURE.md before against after this pass shows one replace
(the status paragraph, 2 lines to 3) and two inserts (item 6, 32 lines; item 17, 42 lines). The builder's
CORRECTIONS.md output is still byte-identical to the record.

Checks after the pass:
- `verify_additive.out` (local only, not in the repo): to_measure.diff (local only, not in the repo) added=251, 0 bad lines, 0 non-insert ops (124 -> 375 lines, 4
  insert blocks); corrections.diff (local only, not in the repo) added=28, unchanged; RESULT: only additions.
- All 124 orig lines are present in order. No added line is longer than 95 columns. The label "VM-only,
  emulated devices, prototype" appears intact 3 times (status, item 6, item 17).
- CORRECTIONS.md was compared with `cmp` against a copy taken before the pass: identical (sha256
  a25de22a...). `diff -u orig/CORRECTIONS.md` (local only, not in the repo) reproduces `corrections.diff` (local only, not in the repo) exactly.
- TO_MEASURE.md now hashes 5dd1500a.... It is the only record file newer than the start of the pass.
  orig/ (local only, not in the repo) still hashes ccc9b9de... and 0da4d2cf....
- No SPDK, fio or bdevperf was run, nothing ran in the VM, and nothing was committed.

Where the task's key facts were replaced by the verified v2 values:
1. Emulated Write Zeroes cost. The task's "~1.2-1.6 ms per MiB (~360-550 MiB/s)" is close to v1's
   range. v2 gives a p50 of 1.04-1.58 ms per MiB over all runs and sizes (cell medians 1.05-1.54),
   397-548 MiB/s zeroed (cell medians) and 327-593 MiB/s (single runs). summary.md's "1.05-1.58" pairs a
   median at the low end with a single run at the high end. The record uses the all-runs range.
2. Native zero-on-allocate at QD1. "+11 us p50" becomes a median of +10.8 us p50 over the 12 pairs (the
   mean delta is +11.7). The p50 deltas range from -13.7 to +27.0 us. summary.md's "-14 to +30" mixes the
   p50 and mean deltas.
3. QD1 overwrite IOPS run 3,390-3,586 (the 4 MiB emulated-on row is 3,390), not 3,436-3,586 as
   summary.md says. The record quotes only the QD32 overwrite range and the 1.3-1.4x ratio, which holds
   per configuration (1.30-1.40).
4. ONCS 297 = 0x129 and 301 = 0x12D. Both have bit 3 (Write Zeroes) set; they differ only in bit 2
   (Dataset Management), because aio without fallocate has no unmap. The record says so.
5. Native "~0.6 us locally" is bdevperf's p50 (1.46-1.54 M/s, mean about 0.65 us per op). The Python
   micro benchmark times the syscall alone at 1.35-3.4 us p50 (ctypes overhead 0.23-0.31 us), which is
   slower than bdevperf's whole op. That gap is not explained in the results, so the micro numbers are
   left out of the record. Both show that the cost does not depend on the size.
6. Item 6 adds a figure computed from measured values: M2's fresh-cluster rate with emulated zeroing,
   528 MiB/s (1 MiB clusters) and 764 MiB/s (4 MiB). It is cluster size times the median first writes
   per second at QD1, and the record marks it "computed".
7. "QD32 barely scales" is written with both limits (one allocation at a time per channel, read in
   code, and the disk's ceiling, seen in the overwrites), and the record says the runs do not separate
   them.

## M2/M3 fixer pass (2026-12-06, 10:00-10:10)

One review of the M2/M3 pass (1 major, 2 minor, 4 nits). Each issue was checked against
`docs/evidence/blobstore/20261206-0752-m2m3/` (`compact.md`, `summary.md`, and the `M2-FILL` lines of the three
v2 M2 `out.log` files) before any change. All seven were real and all were fixed. Only text that
earlier passes added was changed. The record was rebuilt from `orig/` (local only, not in the repo) with `build_additions.py` (local only, not in the repo).
Nothing in SPDK or the VM was run, and nothing was committed.

What changed in TO_MEASURE.md:
1. Item 17, fill (major). The old sentence said the random writes "filled a fresh 2 GiB thin lvol at
   11.25 to 11.43 MiB/s", which reads as about 3 minutes to fill. In fact every cluster was
   allocated in 5.4 s (1 MiB clusters) or 0.96 s (4 MiB). The sentence now gives the time to full
   first, from `compact.md` (2). Zeroing off or native: 5.43-5.50 s and 0.95-0.96 s at QD1,
   3.98-4.03 s and 0.74-0.75 s at QD32. Emulated: 10.00 s and 3.42 s at QD1, 8.52 s and 3.16 s at
   QD32. It also gives the number of writes until full, from the 48 `M2-FILL` lines: 15,905-16,003
   for 2,048 clusters (about 62 MiB of data) and 2,771-2,833 for 512 (about 11 MiB), so most writes
   landed in clusters already allocated. The MiB/s is then named for what it is: fio's 4 KiB data
   rate (`until_full_mibps` = writes x 4 KiB / t100), not an allocation rate.
2. Item 17, QD32 scaling (minor). "Even without zeroing: 2,000 to 2,160" mixed in native-on values.
   It now reads: with zeroing off 2,106-2,160 first writes per second, 1.15-1.19 times QD1; with
   native zeroing 2,000-2,035, 1.12-1.14 times (`compact.md` (1b)). Overwrites in every configuration
   gained 1.30-1.40 times (4,530-4,982 per second). summary.md line 210 has the same mix.
3. Item 5 (minor; an earlier pass added this text). The "Not answered" list contradicted items 6 and
   17. "Not observed" is now "not observed in F1", and bdev_nvme left the "(none in the VM)" list
   ("bdev_nvme (not on F1's path)"). One sentence now points to items 6 and 17: in the same VM, M3
   and M2 saw bdev_nvme carry Write Zeroes over NVMe/TCP loopback without data (M3: 0.00 data bytes
   on the wire per byte zeroed), and saw a CN lvol's zeroing reach a DN's aio base (`--fallocate`)
   through bdev_nvme without zero data, the DN file growing in unwritten blocks (summary.md "Zeroing
   evidence"). The sentence carries the label. The drive, mirror and DN-lvol hops are still not
   answered.
4. Item 17: "was NOT measured" is now "was **not** measured", in the bold that orig uses.
5. Items 6 and 17: microseconds are now written "µs" (U+00B5) instead of "us"; there were 15, all
   after a number. orig spells out "microseconds" and abbreviates "ms". "µs" keeps the bullets short
   and cannot be misread. `µs` replaces `us` in the builder's list of units kept with their number.
6. Item 6, comparison: "an emulating hop gave a few hundred MiB/s here too" became "the emulated
   cells also zeroed a few hundred MiB/s ... But the limit was not the one the estimate assumes
   (zeros sent over 10 GbE): it was the virtual disk". Item 17: "no network round was timed" became
   "no round over a real network was timed", because loopback rounds were timed (M3: 4.3 µs p50).
7. The builder backup from the scratchpad is now in `pre-m2m3/` (local only, not in the repo), and the writer's state is in
   `m2m3-writer/` (see the file list at the top).

Builder change: `_protect` also keeps the label "VM-only, emulated devices, prototype" on one line,
so a grep finds every copy. This moved only the new item 5 sentence. The other three copies were
already on one line, and greedy wrapping leaves them where they were.

Checks after the pass:
- `verify_additive.out` (local only, not in the repo): to_measure.diff (local only, not in the repo) added=262, 0 bad lines, 0 non-insert ops (124 -> 386
  lines, 4 insert blocks); corrections.diff (local only, not in the repo) added=28, unchanged; RESULT: only additions (exit 0).
- All 124 orig lines are present in order. Added lines are at most 95 columns. No "<number> us" is
  left, and no all-caps word other than file names. No wrapped continuation line starts a Markdown
  block. The label appears 4 times, each on one line (status, item 5, item 6, item 17).
- Against the record before the M2/M3 pass (`pre-m2m3/TO_MEASURE.md` (local only, not in the repo)), difflib shows the status
  paragraph (2 -> 3 lines) and the end of item 5 (2 -> 6 lines) as replaces of earlier-pass text,
  and item 6 (32 lines) and item 17 (49 lines) as inserts.
- The builder's output equals the installed TO_MEASURE.md (sha256 c307d61a...). Its CORRECTIONS.md
  output equals the record (a25de22a...), and `diff -u orig/CORRECTIONS.md` (local only, not in the repo) reproduces
  `corrections.diff` (local only, not in the repo). A sha256 listing of every file in the record folder, taken before and after
  the pass, differs only in TO_MEASURE.md. orig/ (local only, not in the repo) still hashes ccc9b9de... and 0da4d2cf....
- No new item. Item 3 (M1) and item 18 are still not written.
