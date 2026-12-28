Added the `bdev_lvol_hydrate` RPC (`name`: the UUID or alias of an lvol; `start_cluster`,
`num_clusters`): allocate and fill from the parent every cluster of the range that a clone does
not map and whose parent range does not read zeros (`spdk_lvol_hydrate_range()`), while host I/O
goes on. It answers when the whole range is done, with `cluster_size`, `start_cluster`,
`num_clusters` and `unallocated_clusters`, the clusters of the range the lvol still does not map
(0 for an esnap clone). Errors, as the negative errno: -ENODEV no such open lvol, a degraded one,
or one of a store being unloaded or destroyed; -EINVAL no parent, or an empty or too long range;
-EPERM a read-only lvol; -EBUSY another operation on the lvol (retry); -ENOSPC; -EIO; -ENOMEM.
While a hydrate or a detach of an lvol runs, `bdev_lvol_delete` of it and
`bdev_lvol_unload_lvstore` and `bdev_lvol_delete_lvstore` of its store are refused with -EBUSY
before anything is touched; the unload of a store whose base bdev is being removed is retried
until the operation is over.
