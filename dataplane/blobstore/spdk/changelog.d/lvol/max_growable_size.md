Added `max_growable_size` (bytes) to `struct spdk_lvs_opts` (default 0) and the
`max_growable_size` parameter to the `bdev_lvol_create_lvstore` RPC (`--max-growable-size`).
`spdk_lvs_init()` passes it, rounded up to whole clusters, to the blobstore's
`spdk_bs_opts.max_growable_clusters`, so that the lvol store can grow that far
(`bdev_lvol_grow_lvstore`) without a higher `num_md_pages_per_cluster_ratio`. It adds no metadata
pages for lvols. More than `UINT32_MAX` clusters is refused with -EINVAL. `vbdev_lvs_create_ext()`
takes it as a new parameter. `struct spdk_lvs_opts` grows from 93 to 101 bytes;
`spdk_lvs_opts_init()` takes no size, so callers must be rebuilt.
