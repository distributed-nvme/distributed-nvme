Added `md_size` to `struct spdk_bs_opts` (bytes, default 0): the size of the metadata region at the
start of the device, not per-block metadata. `spdk_bs_init()` then lays out the super block, the
used-page, used-cluster and used-blobid masks (with the room for `max_growable_clusters`) and as
many metadata pages as fit in that region, ending in its last cluster, zeroes the whole region,
and data starts at cluster `md_size / cluster_sz`. Loads and grows find the same boundary from the
existing layout, so nothing new is stored on disk. `md_size` must be a whole number of clusters,
at most the device's clusters, large enough for the masks and one metadata page, and not set
together with `num_md_pages`; otherwise `spdk_bs_init()` fails with -EINVAL. Added
`spdk_bs_get_md_size()`, the size of any blobstore's metadata region. The struct grows from 104 to
112 bytes.
