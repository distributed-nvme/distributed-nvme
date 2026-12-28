Added `spdk_bs_blob_detach_external_parent()`: turn an esnap clone into a thin blob without a
parent. The blob keeps every cluster it maps; its other clusters become holes that read zeroes,
which the caller guarantees they also read in the external snapshot (for example once every
cluster that holds data there was hydrated with `spdk_bs_blob_hydrate_range()`). The external
snapshot's device is destroyed (for a bdev, its descriptor is closed and its claim released)
before the call completes, and the change is on disk when it reports success; a thin blob
without a parent is accepted as detached already. Host I/O may go on meanwhile, except reads
already in flight to the external snapshot, which the detach does not wait for.
