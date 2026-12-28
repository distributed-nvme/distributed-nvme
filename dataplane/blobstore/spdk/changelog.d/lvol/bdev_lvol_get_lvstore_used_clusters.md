Added the `bdev_lvol_get_lvstore_used_clusters` RPC (`uuid` or `lvs_name`, optional
`start_cluster` and `max_ranges`): the cluster size, the cluster count and the clusters in use of
an lvol store, as ranges `[first cluster, cluster count]` of cluster indexes on its base bdev
(cluster i covers bytes i * cluster_size to (i + 1) * cluster_size), metadata region and
allocations in flight included. Long answers come in pages of at most `max_ranges` ranges (default
16384, at most 65536): call again with `start_cluster` set to `next_cluster` while `more` is true.
Each page is copied at its own instant.
