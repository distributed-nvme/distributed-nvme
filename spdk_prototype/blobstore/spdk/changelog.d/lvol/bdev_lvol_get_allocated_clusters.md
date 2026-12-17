Added the `bdev_lvol_get_allocated_clusters` RPC (`name`: the UUID or alias of an lvol, also of a
degraded one; optional `start_cluster` and `max_ranges`): the clusters of an lvol that the lvol or
one of its ancestor snapshots holds, as ranges `[first cluster, cluster count]` of the lvol's
cluster indexes, with `external_snapshot`, the id of the external snapshot its chain ends in (null
if none; its content is not looked at, so a cluster not listed may hold data there), and
`is_degraded`. Long answers come in pages, as for `bdev_lvol_get_lvstore_used_clusters`. Errors:
-ENODEV no such open lvol (also one of a store being unloaded or destroyed), -EBUSY the lvol is
being closed or an operation that changes the cluster maps or the parents in its chain is in
progress (retry), -EINVAL bad paging parameters, -ENOMEM, -EOVERFLOW an lvol of UINT32_MAX
clusters or more.
