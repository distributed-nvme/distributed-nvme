# Patch 14: fixes after review round 3 (lenses A and B)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-rv`, branch `dnv/rebased`. I worked on the desktop only. The only things I ran
were unit-test binaries, `genrpc.py`, `rpc.py <method> --help` and `bash -n`; no SPDK
application was started. I did not touch `spdk-dnv-wt` or `spdk-dnv`, and I did not run
`git clean`.

Backup of the state before this pass: branch `dnv/rebased-pre-p14fix3` = bed4732ab. The older
backups (`-pre-p14fix2` = 707d89abe, `-pre-p14fix` = 4c4775b77, `-pre14` = f3976ebd8) are
unchanged. f3976ebd8 (29523), cb8696ecf (14a) and everything below keep their hashes.

## The series now

| New | Was | Subject |
|---|---|---|
| cb8696ecf | cb8696ecf | lib/lvol: add force_recover to spdk_lvs_opts (14a, unchanged) |
| fc95aaff3 | a54f21b65 (load part) | bdev/lvol: track loads in progress; a base removed during a load is unloaded (14b) |
| 676461859 | 52a46cfe4 (load part) | bdev/lvol: add bdev_lvol_load_lvstore (14c) |
| 5ef842fc9 | bed4732ab | bdev/lvol: add bdev_lvol_unload_lvstore (14d; range-diff `=`, same diff) |
| 6b7449242 | a54f21b65 + 52a46cfe4 (create part) | bdev/lvol: track lvol store creates in progress (new, "14e") |

The top tree (6b7449242) is the tree I tested as one piece, plus one comment re-wrap (lines over
100 columns). The tree of the series without its last commit (5ef842fc9) contains no create
tracking at all: the create path there is the same as at f3976ebd8.

### How the series was rebuilt
The create tracking was spread over 14b and 14c, so this was more than fixup commits:
1. All fixes were made and tested on the top tree. That tree was saved as a temporary commit.
2. The per-commit trees were derived from it with `git merge-file`, file by file, and the
   conflicts were resolved by hand: 14c' = top minus 14d; 14b2 = 14c' minus 14c; 14b' = 14b2
   minus the create tracking (the create path restored from f3976ebd8).
3. `git rebase -i cb8696ecf` with `edit` on 14b and `drop` on the rest. At the stop, each new
   commit was made from its prepared tree, then built and run with `vbdev_lvol_ut`. 14c and
   14d keep their original authorship (`git commit -C`).
4. A first order (14b, creates, 14c, 14d) turned out to make the create commit impossible to
   drop: 14c's `-EBUSY` check and its tests used it. So a second rebase moved it last: 14c'' =
   14c' minus the create parts; 14d'' = top minus those same parts.
5. One `git commit --fixup=HEAD` + `GIT_SEQUENCE_EDITOR=true git rebase -i --autosquash HEAD~2`
   re-wrapped two comment lines in the last commit.

The temporary refs are deleted. The intermediate objects are not referenced any more:
- 731040daa: the saved top tree;
- e101783b2: the first order.

Files in this folder:
- `patches/` (local only, not in the repo): format-patch of cb8696ecf..6b7449242.
- `range-diff.txt` (local only, not in the repo): `git range-diff f3976ebd8..bed4732ab f3976ebd8..dnv/rebased`.
- `delta-bed4732ab-to-top.diff` (local only, not in the repo): the total change of this pass.
- `14b-old-to-new.diff` (local only, not in the repo): what left 14b (the create tracking).
- `red/` (local only, not in the repo): `mutants.py`, plus the logs and summary under `red/top/` (local only, not in the repo).
- `unit_each/` (local only, not in the repo), `unit_each.out` (local only, not in the repo), `unit_each_final*`, `lint.txt` (local only, not in the repo).

## Review issues: verdict and what was done

### A1 (minor): the resume checks loads with the old pointer but opens by name. CONFIRMED. Fixed, and taken further.

Checked in lib/bdev v26.09:
- `spdk_bdev_get_by_name()` still finds a REMOVING bdev.
- `bdev_unregister_unsafe()` deletes the name synchronously when the last descriptor closes.
- `bdev_open()` fails with -ENODEV for REMOVING and with -EPERM for any claim (bdev.c:8943-8953).
- `vbdev_lvs_base_busy()` compared pointers.

So at bed4732ab, a bdev that took the name before the resume message ran was not held off. The
create then opened that other bdev and ran `spdk_lvs_init()` on it during its load.

What changed (in the create commit):
- `vbdev_lvs_create_resume()` fails with -ENODEV when
  `spdk_bdev_get_by_name(base_bdev_name) != req.base_bdev`. That is the reviewer's suggestion 2.
  The other bdev is never opened.
- Suggestion 1 (copy the load's `remove_pending` when parking) is not needed. A waiting create is
  no longer marked at all (B nit 4 below). When it starts, lib/bdev refuses a bdev being removed
  (-ENODEV), and a bdev that is gone, or renamed to another bdev, fails the identity check.
- Taken further: a waiting create no longer holds loads off. `vbdev_lvs_base_busy()` now counts
  only creates that have started; examine and `vbdev_lvs_load_bdev()` use it. A load of the bdev
  that starts after the first one ended but before the message runs is waited for too: the
  resume finds it and returns, and that load's end resumes the create.
  - Why: the reviewer's premise that the old address cannot be reused before the resume does
    not quite hold. The io_device free (`_finish_unregister`) is a message posted before the
    resume. `msg_queue_run_batch()` takes at most 8 messages per batch, and pollers (RPC, nvme
    reconnect) run between batches. So a module that frees in its destruct could see the address
    reused by a bdev with the same name before the resume runs. With the old rule, that bdev's
    examine would have been skipped (pointer match), and the create would have written over its
    store. With the new rule, every case behaves as "a create sent after the loads of whatever
    bdev the pointer and the name now mean". No examine is lost because of a waiting create.
  - `resume_posted` is now load-bearing, no longer defensive: a load that starts and ends before
    the message posts no second one. A test covers it.
- Tests (`ut_lvs_create_during_load`):
  - name taken over by another bdev being examined: -ENODEV, no open, no `spdk_lvs_init()`, and
    the other bdev's load goes on;
  - a load in the window, waited for;
  - a load in the window that ends at once: the create starts once.
- Red: mutants R1 (no identity check), R3 (waiting create holds loads off), R4 (no
  `resume_posted` guard: ASan use after free) and R6 (the resume ignores a later load).

### A2 (minor): the docs promise more than the code. CONFIRMED. Docs fixed; the -EEXIST code change REJECTED.

The waiting create goes ahead whenever the load left no store holding the bdev. That includes a
store the load read but could not use: -EEXIST name conflict, I/O or memory errors, damaged
metadata.

Wording fixed in all five places:
- the schema description of `bdev_lvol_create_lvstore`;
- `doc/lvol.md`;
- the changelog (now `changelog.d/lvol/create_during_load.md`);
- the `vbdev_lvol.h` comment;
- the module comment.

All of them now say: "fails with -EPERM if the load left a store holding the bdev; otherwise goes
ahead, also over a store that the load read but could not use, as a create sent after the load
would". A test pins the -EEXIST case: the create goes ahead.

Why I did not add the -EEXIST refusal:
- The design rule is "as if sent then". A create sent a moment after the failed load overwrites
  that store in stock and here alike. A special case only for creates that happened to wait would
  make two nearly simultaneous creates behave differently.
- It does not protect the dnv scenario the reviewer describes. dnv runs with auto examine off,
  so attaching a bdev starts no load, and a batched create never waits at all. The agent loads
  with `bdev_lvol_load_lvstore`, which reports -EEXIST to it explicitly.
- It is not a regression from stock.

### A3 (nit): the unreachable send_msg fallback. FIXED.

Both fallbacks are removed: the resume in the create commit, and examine_done's fini continue in
14b. They are now plain `spdk_thread_send_msg()` calls with a comment that it aborts rather than
fails. That is lib/bdev's own idiom (thread.c:1416-1460 aborts on every failure).

### B1 (major): the create tracking is outside the plan, and bundled into 14b. ACCEPTED, with a different placement.

- All create tracking is in its own commit, **6b7449242**, the **last** commit of the series.
  The reviewer proposed putting it between 14b and 14c. I put it last so that leaving it out is
  a one-line `drop` without conflicts.
- 14c's `-EBUSY` check is loads-only until the create commit extends it to started creates. Its
  create test cases, its doc and changelog sentences, and the create schema text all moved into
  that commit.
- `unit_each` shows the series without it building and passing: 5ef842fc9, `vbdev_lvol_ut`
  56/56.
- 14b (fc95aaff3) now matches plan 6.15 plus the load-side additions already documented: unload,
  destroy or lvol delete refused during the opens; fini waits for loads; the -ENOMEM reopen.
  - Its message drops the create sections. It says that creates have the same class of defect
    and that the last commit handles them.
  - Its `vbdev_lvs_hotremove_cb()` comment relies on the read-many-write-one claim argument
    alone.
  - Examine skips loads only.
- I did not rework to (b) "no waiting" or (c) "drop the create tracking". After this pass's
  fixes, the waiting design has no known defect: two reviews, 9/9 mutants killed. The reviewer
  recommends keeping it, and the VM is validating it. The choice is the user's (see the Finding
  below).

### B2 (minor): a create also waits during the lvol opens. CONFIRMED. Fixed.

`_vbdev_lvs_examine_cb()` claims the base in the same call that sets `load->lvs`. After that, the
base is either claimed (`bdev_open` returns -EPERM) or being removed (-ENODEV) in every sub-phase:
- the opens;
- the abandon-unload after a removal;
- the claim-failure unload (claimed by the other module);
- the calloc-failure unload (still claimed by the load).

So a create that proceeds is dropped synchronously, as in stock.

- Change: park only while `load->lvs == NULL`. Otherwise `vbdev_lvs_create_start()` fails at
  once with the stock code (-EPERM as JSON-RPC code -1).
- Tests:
  - a create sent during the deferred lvol opens: rc -EINVAL from the stub (lib/bdev: -EPERM),
    no wait, no callback, no `spdk_lvs_init()`;
  - one sent during the abandon-unload of a removed base: -ENODEV at once.
- Red: mutant R2.
- Docs: "while the store is being read (before the load claims the bdev)", in the message,
  header, schema, changelog and `doc/lvol.md`.

### B3 (minor): docs on error codes. CONFIRMED. Fixed.

`vbdev_lvol_rpc.c` answers callback errors as -32602 (lines 115-116) and synchronous errors with
the errno as the code (lines 139-140).

- `doc/lvol.md` gains -ESHUTDOWN, plus the line "errors of a create that waited or started come
  with the code -32602 and the errno's text; -EBUSY, and errors found before the create starts,
  come as the errno".
- The schema and the create commit's message say that a waiting create that fails with -EPERM is
  answered -32602, where a create sent after the load gets -EPERM (-1) as the code.

### B nit 4: marking a waiting create duplicates lib/bdev. APPLIED.

`vbdev_lvs_hotremove_cb()` now handles, in this order:
1. the load;
2. a started create;
3. the listed store.

A waiting create is never marked, so the two-phase hot-remove and its M5 bug class are gone. The
UT open stub models REMOVING (`g_bdev_removing`: still found by name, the open refused with
-ENODEV). The waiting-create hot-remove cases assert `!remove_pending` and one refused open.

### B nit 5: inventory of stock-visible changes. RECORDED (below), updated for this pass.

## Mutation run (red/top/summary.txt (local only, not in the repo))

Each mutant was applied to the final module, built, run with the whole binary, and the file was
restored. All 9 are killed:

| Mutant | Killed by |
|---|---|
| R1 no identity check at the resume | name takeover: -ENODEV, no open, no `spdk_lvs_init()` |
| R2 park during the lvol opens too | create during the opens: rc, open count, not listed |
| R3 a waiting create holds loads off (bed4732ab rule) | load in the window: `g_lvs_load_count == 2` |
| R4 no `resume_posted` guard | ASan heap-use-after-free in `vbdev_lvs_create_resume` |
| R5 the hot-remove marks the waiting create (bed4732ab) | `!remove_pending` |
| R6 the resume ignores a later load | the create starts during that load |
| R7 no resume at the load's end | the create never starts |
| R8 no shutdown check | -ESHUTDOWN |
| R9 create-on-create allowed | -EBUSY |

The earlier rounds' mutants M1 to M12 target code that is unchanged or now intended. M5, M9, M10
and M12 test the old marking and hold-off rules, which this pass replaced on purpose.

## Green

`unit_each.sh spdk-dnv-rv cb8696ecf..dnv/rebased` (`make -j24`, ASan/UBSan, no build warning):
```
fc95aaff3 14b      :: blob_ut 805/805; lvol_ut 55/55; vbdev_lvol_ut 52/52; blob_bdev_ut 8/8
676461859 14c      :: blob_ut 805/805; lvol_ut 55/55; vbdev_lvol_ut 55/55; blob_bdev_ut 8/8
5ef842fc9 14d      :: blob_ut 805/805; lvol_ut 55/55; vbdev_lvol_ut 56/56; blob_bdev_ut 8/8
c13ed2159 creates  :: blob_ut 805/805; lvol_ut 55/55; vbdev_lvol_ut 58/58; blob_bdev_ut 8/8
FAILS=0
```
After the comment re-wrap, the last commit is 6b7449242. `unit_each_final.out` (local only, not in the repo) re-runs it: 58/58,
FAILS=0.

`lint.txt` (local only, not in the repo), per commit with that commit checked out: `genrpc.py -s` and `genrpc.py -s -d` pass;
`rpc.py --help` works for create, and for load and unload where present; `bash -n` passes on the
F9/F10 scripts. The F9/F10 scripts are byte-identical to bed4732ab. No new line is longer than 100
columns. astyle is not installed, so `check_format.sh` was not run.

The `changelog.d/` fragments are matched by `*.d` in `.gitignore`. The new
`create_during_load.md` was added with `git add -f`, as the existing fragments were.

## Finding for the user (plan 0.3: the patch list changed)

Patch 14 now has five commits. The fifth, "bdev/lvol: track lvol store creates in progress", is
not in the plan: it was added in review (rounds 1 to 3) and fixes pre-existing stock defects of
the create path:
- a hot-remove during `spdk_lvs_init()` is lost: the store is listed and the base held until the
  store is deleted or unloaded;
- a create during examine's read of a store overwrites it;
- two creates race;
- a load reads a store being created.

It is last, so the user can:
- **keep it** (current state);
- **drop it** (`git rebase -i cb8696ecf`, `drop 6b7449242`). This is (c) of review B: the four
  stock gaps above stay. Proposed Appendix C row: "Create path (stock): a hot-remove during
  spdk_lvs_init() is lost (base held until the store is deleted or unloaded; dnv recovers with
  bdev_lvol_unload_lvstore); a create racing a load or another create may overwrite a store";
- **reduce it** to (b): hot-remove during a create, create-on-create -EBUSY and the examine skip,
  without waiting. Then `vbdev_lvs_hotremove_cb()` must mark both a load and a create, because
  both can have the base open.

For dnv (auto examine off, one agent), only the hot-remove during a create matters. A long
`--clear-method unmap` makes that window seconds long.

Suggested PROGRESS.md "Findings and deviations" line (I did not edit PROGRESS.md):
> Patch 14 has a fifth commit (create tracking, added in review, outside plan 6.15), placed last so it can be dropped; user decision pending (keep / drop / reduce).

## Stock-visible behaviour of the series (for a user who never calls the new RPCs)

Outside race and failure windows, nothing changes: answers, errnos, timing and log lines are as in
stock. The only additions are the two RPC methods and `spdk_lvs_opts.force_recover` (struct size).

In the windows, from the load commits:
1. A base hot-removed during examine's lib/lvol load: the store is abandoned and unloaded and the
   base released, with NOTICE lines. Stock held the base.
2. A hot-remove while the lvols open: the store is unloaded with abandon after the opens. Stock:
   use after free.
3. `bdev_lvol_delete_lvstore` or `bdev_lvol_delete` during the opens: -32602 "Device or resource
   busy" and an ERRLOG. Stock: use after free.
4. Shutdown with a load in flight waits for it, with a NOTICE.
5. A lone -ENOMEM lvol open is retried 10 ms later. Stock: the examine never ended.

From the create commit only:

6. A hot-remove during `spdk_lvs_init()`: the create answers -32602 "No such device" and the
   store is unloaded. Stock: success, base held.
7. A create sent while examine reads the store, before the claim: with auto examine on, right
   after a non-aio/nvme bdev registers, until its first read (batch, pipelined or slow base).
   - The answer comes after the load, and later in a batch array, with a NOTICE "... waits for
     it".
   - The result is the stock one for an empty bdev, also over a store the load could not use.
   - It is -32602 EPERM if the load found a store. A create sent after the load gets code -1.
   - It is -32602 ENODEV or ESHUTDOWN after a removal or at shutdown.
   - A create sent during the opens fails at once with the stock code -1. (bed4732ab made it
     wait; this is now as in stock.)
8. A second create while one is running or waiting: synchronous -EBUSY, code -16, with an ERRLOG.
9. Examine skipped: only for a create that has started. With auto examine on this never happens
   (one examine per registration). With it off, a `bdev_examine` during a running create is
   skipped (INFOLOG; the RPC still returns 0). During a waiting create it is no longer skipped:
   it loads, and the create waits for it.

SPDK's own tests reach none of these windows (review B's analysis: sequential `rpc_cmd`; aio and
nvme creates wait for examine; no `--batch-mode`; no double creates).

## Known gaps (updated)

- The create commit can be dropped; if it is, the create-path stock gaps listed above remain.
- Still open, as before:
  - lib/lvol's create failure after `spdk_bs_init()` can leave the base's descriptor open (A2 of
    round 2; stock; needs a new lib/lvol commit and the user's go-ahead);
  - the `spdk_lvol_open()` request calloc failure (stock);
  - module fini waits for loads, so a load whose unload retry cannot be allocated holds shutdown;
  - `lvs_load()`'s early -ENOMEM failures leak bs_dev (stock);
  - a rename in flight when a removal starts (stock);
  - unload -ENODEV cannot tell "no store" from "a removal or load in progress";
  - an unload cannot fence a store whose load is still in its lib/lvol phase;
  - module fini does not wait for creates that have started (stock).
- A store that a load read but could not use is overwritten by a create that waited for that load,
  as by a create sent after it (documented now; A2).
- Plan Appendix C and D are not edited: the plan is the user's. Rows are proposed above.

## VM (not run here; for the orchestrator)

Re-export SPDK_B from `spdk-dnv-rv` at **6b7449242** (`dnv/rebased`), then run these. Expected
results are in `needs_vm` of the structured answer and repeated here:
1. Stock regressions, auto examine on: `test/lvol/lvol.sh`, `test/nvmf/target/nvmf_lvs_grow.sh`,
   `test/blobstore/blobstore_grow/blobstore_grow.sh` and the max-grow test of the last regression
   ("bsgrow", "maxgrow"). All must pass. No log line "waits for it" is expected.
2. Ad hoc (A1 of round 2, still valid), on `spdk_tgt` with auto examine on:
   - (a) `printf 'bdev_malloc_create -b m0 64 512\nbdev_lvol_create_lvstore m0 lvs0\n' | scripts/rpc.py --batch-mode`.
     Expect: the second answer is a UUID, the log has "the create of lvol store lvs0 waits for
     it", and lvs0 is listed on m0.
   - (b) Setup: m1 with lvsA and lvol `a`, then `bdev_lvol_unload_lvstore -l lvsA`. Then a batch
     of `bdev_delay_create -b m1 -d d1 -r 200000 -t 200000 -w 200000 -n 200000` and
     `bdev_lvol_create_lvstore d1 lvsB`. Expect: the create answers code -32602 "Operation not
     permitted", the log has "... lvsB waits for it", and lvsA is listed on d1 with `lvsA/a`.
3. New ad hoc check of B2 (optional; it depends on timing). Setup: m2 with lvsC and 8 lvols, then
   unload it. Then `bdev_delay_create -b m2 -d d2` with 1 s latencies (`-r/-t/-w/-n 1000000`).
   Poll `bdev_lvol_get_lvstores` until lvsC is listed while its lvol bdevs are not all
   registered, then send `bdev_lvol_create_lvstore d2 lvsD`. Expect: an immediate error with code
   -1 "Operation not permitted", no "lvsD waits for it" line, and lvsC intact with 8 lvols. If the
   opens finish before the create is sent, the result is the same (claimed) and the check is
   INCONCLUSIVE, not FAIL.
4. F9 `test/lvol/dnv/hotremove_during_load.sh`: PASS with `load-rpc=-19(ok)`. The hot-remove
   path changed: a waiting create is no longer marked.
5. F10 `test/lvol/dnv/load_unload_rpc.sh`: every case PASS.
6. F4 `failing_base_teardown.sh` and F8 `failed_load_clean_flag.sh`: regressions of the touched
   hot-remove and examine-end code. Expected PASS.
