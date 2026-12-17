Added `max_growable_clusters` to `struct spdk_bs_opts` (default 0). `spdk_bs_init()` reserves room
for the used-cluster mask of that many clusters, so the blobstore can grow (`spdk_bs_grow_live()`,
`spdk_bs_grow()`) that far without more metadata pages. A value above `UINT32_MAX` fails with
-EINVAL, and a reserve whose metadata area does not fit on the device with -ENOMEM. Nothing new is
stored on disk. The struct grows from 96 to 104 bytes.
