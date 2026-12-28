`spdk_lvs_init()` computes the number of metadata pages (`num_md_pages_per_cluster_ratio` times
the cluster count, divided by 100) and the cluster count in 64 bits. Before, both were 32-bit and
wrapped silently (for example above 5.12 TiB of 1 MiB clusters at ratio 800), creating a store
with far fewer metadata pages than asked for. A device with more than `UINT32_MAX` clusters, or a
metadata page count of `UINT32_MAX` or more, now fails with -EINVAL.
