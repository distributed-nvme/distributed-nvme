# Patch 9: growth reserve and the reported growth limit (plan 6.10)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-wt`, branch `dnv/wip`, on top of P8 `4397df469`. Desktop only, debug+ASAN+UBSAN build.

| Commit | Subject |
|---|---|
| `2d8cf81c0` | lib/blob: report the real growth limit (9a, always on) |
| `5329cbdce` | lib/blob, lib/lvol, bdev/lvol: optional growth reserve at lvstore creation (9b, opt-in) |

Commit messages: `commit-9a.txt` (local only, not in the repo), `commit-9b.txt` (local only, not in the repo) (as committed).

## 9a

- `struct spdk_blob_store.max_used_cluster_mask_len` (md pages of the room reserved for the
  used-cluster mask, "the gap"), set in `spdk_bs_init` (computed gap), `bs_parse_super` and
  `bs_load_grow_continue` (from the super block).
- `spdk_bs_get_max_growable_size()` = `(gap * md_page_size - 5) * 8 * cluster_sz` (guard: gap 0 -> 0).
- One helper `bs_super_max_used_cluster_mask_len(super)` = `used_blobid_mask_start - used_cluster_mask_start`,
  or `used_cluster_mask_len` for a version 2 super block (no used-blobid mask: start/len 0, the old
  expression wrapped). The two grow checks use it too, so report == check by construction.
- Found by the new tests, fixed in the same commit (see deviations):
  - debug asserts in `bs_load_used_clusters_cpl` and `bs_load_grow_used_clusters_read_cpl` used
    `sizeof(struct spdk_blob_md_page)` (4 KiB) instead of `md_page_size`: with 16 KiB md pages a
    debug build aborted the clean load / offline grow of a store with > `used_cluster_mask_len` * 32,768 clusters;
  - `bs_load_grow_used_clusters_write_cpl` freed `ctx->mask` without clearing it: an offline grow
    that `bs_load_grow_continue` then fails (unclean or version 2 store) double-freed it.

Red (stock code, new tests): `red-9a-blob_ut.log` (local only, not in the repo)
- `bs_max_growable_size_small_md`: 5 failed getter checks in the 4 KiB configs (rc=5); abort on
  the 4 KiB mask assert at the offline grow in the 16 KiB config (rc=134).
- `bs_max_growable_size_v2`: ASAN double free (stock grew the v2 store live and offline past its
  mask region, then the offline grow's refusal double-freed). `mutation-9a-v2-without-v2-branch.log` (local only, not in the repo):
  with the double free fixed but without the v2 branch, 8 failed checks (live grow past the region
  succeeds, offline grow grows before refusing).
- `bs_test_grow_unclean`: `red-9a-grow_unclean-without-null.log` (local only, not in the repo), ASAN double free without the
  `ctx->mask = NULL`.

Note on test robustness: on stock the first version of the v2 test shrank the device after an
unexpectedly successful grow, the unload then failed, the leaked md channel made `free_threads()`
spin forever at exit. The committed tests only grow the device and unload any store created by
mistake, so a regression fails instead of hanging.

Green: `green-9a/summary.txt` (local only, not in the repo) (blob_ut 705/705, lvol_ut 40/40, vbdev_lvol_ut 25/25, blob_bdev_ut 8/8),
run on exactly the committed 9a tree (full `make -j28` OK before the commit).

## 9b

- blob: `spdk_bs_opts.max_growable_clusters` (u64, default 0, 96 -> 104, both asserts, init + SET_FIELD);
  `bs_opts_verify` refuses > UINT32_MAX (-EINVAL); `spdk_bs_init` takes G(max_growable_clusters) into
  the spdk_max for the gap; a reserve that does not fit -> existing -ENOMEM check (documented).
- lvol: `spdk_lvs_opts.max_growable_size` (bytes, u64, default 0, 93 -> 101, both asserts, init + SET_FIELD);
  `setup_lvs_opts` sets `max_growable_clusters` = overflow-safe round-up of size / cluster_sz;
  `spdk_lvs_init` refuses > UINT32_MAX clusters with -EINVAL before creating anything.
- bdev/lvol: `vbdev_lvs_create_ext(..., md_page_size, uint64_t max_growable_size, cb_fn, cb_arg)`;
  `vbdev_lvs_create` passes 0; RPC param `max_growable_size` (uint64) in schema, handler passes
  `req.max_growable_size`; CLI `--max-growable-size` (dest max_growable_size, type=int).
- Docs: growth note of `bdev_lvol_create_lvstore` in `doc/jsonrpc.md.jinja2` rewritten; the same
  statement in the `bdev_lvol_grow_lvstore` schema description fixed; `doc/lvol.md` new section
  "Growing an lvolstore {#lvol_grow}" (limit, reserve, md pages keep the stock rule with the
  1/8-at-ratio-10 example) + RPC overview line. Changelog fragments (blob, lvol), `git add -f`.
- Lints: `python3 scripts/genrpc.py --schema schema/schema.yaml` rc=0; `--doc` renders the param;
  `python3 scripts/rpc.py bdev_lvol_create_lvstore --help` lists `--max-growable-size`.

Red (mutation runs, the tests need the new fields):
- `red-9b-blob_ut-gap-not-wired.log` (local only, not in the repo): field in place, gap sizing not wired: `bs_grow_reserve` 14
  failed checks in the 4 KiB configs, 2 (the -ENOMEM case) in the 16 KiB one (40,000 clusters fit
  one 16 KiB page anyway).
- `red-9b-lvol_ut-mutations.log` (local only, not in the repo): without the setup_lvs_opts line 5 failed checks; without the
  32-bit check 8.
- `red-9b-vbdev_lvol_ut-mutation.log` (local only, not in the repo): without `opts.max_growable_size = ...` 1 failed check.

Green: `green-9b/summary.txt` (local only, not in the repo) (blob_ut 710/710, lvol_ut 41/41, vbdev_lvol_ut 26/26, blob_bdev_ut 8/8)
= the committed HEAD tree (full `make -j28` OK).

## F5 (`test/lvol/dnv/growth_reserve.sh`) check, not run (VM)

- grow_past_one_page: 2 GiB, -c 1 MiB, -m 10 (md_len 204), `--max-growable-size 68719476736` when
  `--help` lists it -> 65,536 clusters -> G = ceil((5 + 8192) / 4096) = 3 pages; super:
  used_cluster_mask_start 2, used_blobid_mask_start 5 -> gap_pages 3; report 98,264 MiB; md area
  1+1+3+1+204 = 210 pages = 1 cluster, so total_data_clusters after the 40 GiB grow = 40,959 = C1 - mdc.
  Matches the implementation exactly; expected green with 9b (red on 9a: no param -> gap 1 -> ENOSPC).
- reported_max: 64 GiB, ratio 10, no reserve: gap max(G(6,553)=1, G(65,536)=3) = 3, report
  98,264 MiB; expected green from 9a on.
- Upstream `test/blobstore/blobstore_grow/max_growable.sh` uses ratios >= 100: report unchanged.
- `bash -n` OK; script not modified.

## Review fixes (2026-12-06, fixer)

Three review lenses approved; their minor issues and nits were handled as below. Each commit was amended
(`git commit --fixup` + `git rebase -i --autosquash 4397df469`, messages replaced by `exec git commit
--amend -F`). The final tree is byte-identical to the pre-rebase fixup head. New SHAs:

| Commit | Subject |
|---|---|
| `4cf2c4f5d` (was `2d8cf81c0`) | lib/blob: report the real growth limit (9a) |
| `cbb12c480` (was `5329cbdce`) | lib/blob, lib/lvol, bdev/lvol: optional growth reserve at lvstore creation (9b) |

`commit-9a.txt` (local only, not in the repo) / `commit-9b.txt` (local only, not in the repo) in this folder now hold the amended messages (as committed). The logs
are in `review-fix/` (local only, not in the repo).

### 9a (fixup)

- **The 32-bit cap (correctness lens, minor; real).** G(N) pages track a little more than N clusters:
  131,073 4 KiB pages, the room for UINT32_MAX, track 4,295,000,024. Neither grow checked the bit-pool
  limit, so a live grow to a size between UINT32_MAX+1 and 4,295,000,024 clusters passed the mask check.
  `spdk_bit_pool_create(uint32_t)` then truncated the pool: a debug build hits the capacity assert in
  `bs_grow_live_super_write_cpl()`, and a release build gets a pool shorter than total_clusters.
  - Already reachable on stock with an md_len or cluster count near 2^32; the 9b reserve makes it
    easier to reach.
  - Fix: `total_clusters > UINT32_MAX` added to both grow checks (live: -ENOSPC, offline: "No grow"), and
    the getter clamped to `spdk_min(N_max(gap), UINT32_MAX)`. Report and checks still agree.
  - blob.h getter doc and changelog fragment updated.
  - I put it in 9a, not 9b: it is about the reported limit and the grow checks, and stock can reach it.
- **The assert product (correctness nit).** `(uint64_t)` cast in both used-cluster-mask asserts.
- **New test `bs_grow_limit_32bit`** (5 configs). The test fakes the room in the on-disk super block
  (used_blobid_mask_start = used_cluster_mask_start + G(2^32)). Then:
  - the getter reports UINT32_MAX x cluster_sz (set through bs->max_used_cluster_mask_len);
  - a live grow to 2^32 clusters fails with -ENOSPC and writes nothing;
  - an offline grow of the same store, marked unclean, gets -EIO without growing it.
  - A read wrapper (`ut_dev_read_in_buffer`) records any read past the fake buffer and fails it with
    -EIO, so a regression in the offline check fails the test instead of aborting it and then hanging
    at exit.
- Red, `review-fix/red-32bit-cap.log` (local only, not in the repo): the final test against the unfixed blobstore.c aborts on the
  bit-pool capacity assert in all 5 configs.
- Mutations: `review-fix/mutations-32bit-cap.log` (local only, not in the repo) and `review-fix/mutation3-32bit-offline-with-wrapper.log` (local only, not in the repo).
  - Without the getter cap: the getter check fails.
  - Without the live cap: the capacity assert aborts.
  - Without the offline cap: `!g_ut_read_past_buffer` fails cleanly with the wrapper. Before the wrapper,
    the fake device's FATAL assert fired and the binary then hung at exit.

### 9b (fixup)

- **bs_grow_reserve (tests nit).** The reserve is now 40,000 clusters per 4 KiB of md page (160,000 with
  16 KiB pages), so the room is 2 pages in every config and the 16k config really tests the reserve.
  - Mutation without the gap sizing (`review-fix/mutations-9b-review-fix.log` (local only, not in the repo)): 14 failed checks in
    both the 4 KiB and the 16 KiB config. Before this change the 16 KiB config failed only 2.
- **lvol_ut lvs_init_max_growable_size (tests nit).** The bad[] loop unloads a store created by mistake.
  - Mutation without the 32-bit check (same log): only this test fails, 40/41, and the follow-up
    name-free check no longer fails.
- **doc/jsonrpc.md.jinja2 (plan-compliance nit).** "tracks 32,768 clusters (the first one 32,728)", as in
  doc/lvol.md.
- 9b commit message: test description and red counts updated, plus a note that the room for a value near
  UINT32_MAX is capped since 9a.

### Not changed

- **Plan-compliance minor: 9a carries three fixes beyond plan 6.10's list.** These are the v2 handling,
  the 16 KiB assert sizing and the double free, now plus the 32-bit cap. All are real bugs in the same
  grow/load paths, reproduced on the parent, and explained in the commit body. The plan's two-commit
  structure is kept; record them as deviations in PROGRESS.md (no code change asked).

### Verification

- `4cf2c4f5d` alone (detached checkout): `make -j28` OK; unit4 rc=0 (`review-fix/green-9a/summary.txt` (local only, not in the repo)):
  - blob_ut 710/710
  - lvol_ut 40/40
  - vbdev_lvol_ut 25/25
  - blob_bdev_ut 8/8
- `cbb12c480` = dnv/wip HEAD: `make -j28` OK; unit4 rc=0 (`review-fix/green-9b/` (local only, not in the repo), and again after
  returning to the branch, `review-fix/green-head-final/` (local only, not in the repo)). No sanitizer output.
  - blob_ut 715/715
  - lvol_ut 41/41
  - vbdev_lvol_ut 26/26
  - blob_bdev_ut 8/8
- `genrpc.py` lint rc=0; `rpc.py bdev_lvol_create_lvstore --help` lists `--max-growable-size`; F5
  `bash -n` OK.
- F5's expectations are unchanged: its values are far below 2^32 clusters.
