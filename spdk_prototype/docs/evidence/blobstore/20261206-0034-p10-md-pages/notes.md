# Patch 10: md page counters and the 32-bit md page count (plan 6.11)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-wt`, branch `dnv/wip`, on top of P9 `cbb12c480`. Desktop only, debug+ASAN+UBSAN build.

| Commit | Subject |
|---|---|
| `496133b7f` | lib/lvol: compute the md page count in 64 bits (10a, always on) |
| `81c56c510` | lib/blob, bdev/lvol: report total and used md pages (10b, always on) |

Commit messages: `commit-10a.txt` (local only, not in the repo), `commit-10b.txt` (local only, not in the repo) (as committed).

## 10a

- `spdk_lvs_init`: `total_clusters` and `num_md_pages` are `uint64_t`. -EINVAL (error log, before
  anything is created) if clusters > UINT32_MAX, or md pages >= UINT32_MAX (UINT32_MAX is the
  blobstore's "default" sentinel `SPDK_BLOB_OPTS_NUM_MD_PAGES`; that macro is private to lib/blob,
  so lvol.c uses UINT32_MAX with a comment).
- `setup_lvs_opts(bs_opts, o, uint32_t num_md_pages, esnap_ctx)`: takes the checked md page count
  instead of the cluster count (it only used the count for the md pages); asserts != UINT32_MAX.
- Doc of `num_md_pages_per_cluster_ratio` in lvol.h; changelog fragment `changelog.d/lvol/md_pages_64bit.md`.
- Test lvol_ut `lvs_init_md_pages_64bit`: 7 accepted cases (incl. 800 x 6,000,000 -> 48,000,000,
  both sides of the old wrap, UINT32_MAX - 1 pages), 6 refused cases (2^32, 2^32+1, 2^40 clusters;
  100 x UINT32_MAX, 800 x 600,000,000, UINT32_MAX x UINT32_MAX) with no callback and the name free.

Red (code before the fix, new test): `red-10a-lvol_ut.log` (local only, not in the repo): 28 failed asserts; ratio 800 with
6,000,000 clusters gave 5,050,327 md pages (the plan's predicted value), 5,368,710 clusters gave 7,
42,949,673 at ratio 100 gave 0; every refused case was accepted (2^32 + 1 clusters -> 1 md page).

Green: `green-10a/summary.txt` (local only, not in the repo) (blob_ut 715/715, lvol_ut 42/42, vbdev_lvol_ut 26/26,
blob_bdev_ut 8/8), on exactly the committed 10a tree after `make -j28`.

## 10b

- `spdk_bs_total_md_page_count()` = `bs->md_len`; `spdk_bs_used_md_page_count()` =
  `spdk_bit_array_count_set(bs->used_md_pages)` under `spdk_spin_lock(&bs->used_lock)`.
  Declared in `include/spdk/blob.h` (after `spdk_bs_total_data_cluster_count`), exported in
  `lib/blob/spdk_blob.map`. No SO bump (as the earlier commits).
- `rpc_dump_lvol_store_info`: `total_md_pages`, `used_md_pages` (after `max_growable_size`).
  No schema change (no result section). `genrpc.py --schema schema/schema.yaml` lint: OK;
  `rpc.py bdev_lvol_get_lvstores --help`: OK (CLI unchanged; prints with print_dict).
- Docs: `doc/jsonrpc.md.jinja2` Response paragraph + example fields (32 / 1 for the example's
  128 MiB Malloc0, 4 MiB clusters, ratio 100); `doc/lvol.md` two pointers (lvol_full, lvol_grow).
  Changelog fragments `changelog.d/blob/md_page_count.md`, `changelog.d/lvol/md_page_count.md`.
- Tests (blob_ut, every config): new `bs_md_page_counters` (suite `blob_*`); two asserts added to
  `blob_persist_md_exhausted_fails_write` (used == total - 1 after the fill and after the failed
  trigger), the unit form of F7's F12 check.

Red: the API is new. `red-10b-blob_ut-build.log` (local only, not in the repo): blob_ut does not link without it.
`red-10b-blob_ut-mutation.log` (local only, not in the repo): with the declarations and bodies returning `total_clusters` / `0`,
`bs_md_page_counters` fails 17 asserts in each of the 5 configs, the F7 test 3 in the 3 extent configs.

Green: `green-10b/summary.txt` (local only, not in the repo) (blob_ut 720/720, lvol_ut 42/42, vbdev_lvol_ut 26/26,
blob_bdev_ut 8/8), on the committed 10b tree after `make -j28` (only the two changelog .md files
were written after the run).

## F7 / F12 audit (test/lvol/dnv/md_exhaustion.sh, not changed)

The script checks the counters only if `bdev_lvol_get_lvstores` has both fields. Each expectation
against this implementation:
- `total_md_pages == floor(2*32768/100) = 655 == md_len on disk`: spdk_lvs_init computes 655 (no
  wrap anywhere near), spdk_bs_init sets md_len = num_md_pages, the getter returns md_len. OK.
- create thin lvol +1: bs_create_blob claims exactly one page; lib/lvol's create passes the xattrs
  at creation. OK.
- write into a new range +1: the extent page; L's single root page is rewritten in place. The
  measure follows a clean reload, whose used count comes from the mask (unit test checks reload). OK.
- used == total after the fill: bs_create_blob fails with -ENOMEM only when no md page is free
  (find_first_clear == UINT32_MAX) and claims nothing then; blob ids cannot run out first (one per
  blob, md_len of them; extent pages take no id). OK.
- delete filler -1, used == total - 1 before the trigger: deletion releases every md page of the
  blob (unit test: -2 for a 2-page chain, all pages of a blob with extent pages). OK.

## Deviations / notes

- `setup_lvs_opts` gets the md page count instead of the cluster count (plan: "pass the checked
  values"); the cluster count was used only for the md pages.
- The UINT32_MAX sentinel is spelled UINT32_MAX in lvol.c (the macro is private to lib/blob).
- Pre-existing, not changed: `test/spdkcli/match_files/spdkcli_details_lvs.test.match` lists the
  store fields line by line and lacks `max_growable_size` (stock v26.09) as well as the two new
  fields; its test `spdkcli_vhost` is in `test/common/skipped_tests.txt`.
- F7's header comment says the chain growth fails with -ENOMEM; on this branch (patch 4) it is
  -ENOSPC. Comment only; not changed (not part of this patch).
