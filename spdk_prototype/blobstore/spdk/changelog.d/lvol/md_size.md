Added `md_size` (bytes) to `struct spdk_lvs_opts` (default 0): the size of the lvol store's
metadata region at the start of the device (`spdk_bs_opts.md_size`; not per-block metadata), so
that data starts right after it and the metadata can sit on a device of its own at the start of a
concatenation. With it, `num_md_pages_per_cluster_ratio` is not used. `spdk_lvs_init()` fails with
-EINVAL, before it creates anything, if `md_size` is not a whole number of clusters or is more than
the device's clusters; its callback gets -EINVAL if the region cannot hold the masks and one
metadata page. Loads find the region without being told. `struct spdk_lvs_opts` grows from 102 to
110 bytes; `spdk_lvs_opts_init()` takes no size, so callers must be rebuilt.
