# Patch 6: lib/lvol reads its validated copy of the options (plan 6.7)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: spdk-dnv-wt, branch dnv/wip
Commit: d8213075d lib/lvol: pass the validated options copy to setup_lvs_opts (parent f9816f1ad, P5)

## Change
- lib/lvol/lvol.c spdk_lvs_init(): setup_lvs_opts(&opts, o, ...) -> setup_lvs_opts(&opts, &lvs_opts, ...)
- setup_lvs_opts() now takes `const struct spdk_lvs_opts *` (small extra, read-only use).
- Audit: spdk_lvs_init is the only reader of raw caller options; lvs_load() already reads only its copy.

## Test (lvol_ut, suite lvol): lvs_init_short_opts
spdk_lvs_opts placed in a buffer of sizeof+64 bytes filled with 0xFF, spdk_lvs_opts_init, name "lvs",
cluster_sz 8192, opts_size = offsetof(md_page_size) [case 1] / offsetof(esnap_bs_dev_create) [case 2];
bytes from that offset to the end of the buffer = 0xA5. Asserts on the bs_opts the stub spdk_bs_init stores:
cluster_sz == 8192, md_page_size == default (0), esnap_bs_dev_create == NULL (bs_opts and bs).

## Red (before the fix): red-lvs_init_short_opts.log (local only, not in the repo)
  lvol_ut.c:827 md_page_size == defaults.md_page_size   FAILED (case 1 and case 2)
  lvol_ut.c:828 bs_opts.esnap_bs_dev_create == NULL     FAILED (case 2)
  lvol_ut.c:829 bs->esnap_bs_dev_create == NULL         FAILED (case 2)
  28 asserts, 4 failed, rc=4

## Green (after the fix): green/summary.txt (local only, not in the repo), green-lvs_init_short_opts.log (local only, not in the repo)
  full make -j28: rc=0, no warnings
  blob_ut rc=0 655/655; lvol_ut rc=0 38/38 (37 + new); vbdev_lvol_ut rc=0 23/23; blob_bdev_ut rc=0 8/8
  blob_ut ran 20 suites.

## Deviations
- setup_lvs_opts parameter made const (not in the plan; harmless).
- Test also covers esnap_bs_dev_create (second case) besides the plan's md_page_size case.
- VM step (plan 6 loop step 5) not run: the task says not to touch the VM; patch 6 has no functional test.
