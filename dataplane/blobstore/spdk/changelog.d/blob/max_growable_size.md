`spdk_bs_get_max_growable_size()` now reports the limit that `spdk_bs_grow_live()` and
`spdk_bs_grow()` enforce: what the md pages reserved for the used-cluster mask at creation can
track. It used to compute that region from the number of metadata pages alone, which is too low,
even below the blobstore's own size, when there are fewer metadata pages than clusters (an lvol
store with `num_md_pages_per_cluster_ratio` below 100). The live and the offline grow no longer let
the used-cluster mask of a version 2 blobstore outgrow its region.
Both grows, and the reported limit, stop at `UINT32_MAX` clusters, the most the used-cluster bit
pool counts; a grow past it used to truncate the bit pool.
