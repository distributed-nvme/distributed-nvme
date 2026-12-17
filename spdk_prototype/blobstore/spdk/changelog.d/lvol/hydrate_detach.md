Added `spdk_lvol_hydrate_range()` and `spdk_lvol_detach_external_parent()`: the blobstore's
`spdk_bs_blob_hydrate_range()` and `spdk_bs_blob_detach_external_parent()` for an lvol, called on
the lvol store's thread. Both refuse with -ENODEV an lvol that is not open or is degraded, and with
-EBUSY one being closed or deleted, or with a hydrate or a detach in progress. The hydrate takes an
I/O channel of the calling thread and gives it back with `spdk_put_io_channel()`, which leaves the
external snapshot channels of other esnap clones on that thread alone. While either runs,
`spdk_lvol_destroy()` of the lvol, and `spdk_lvs_unload()` and `spdk_lvs_destroy()` of its store,
are refused with -EBUSY: their completion needs the lvol. A close of the lvol is not refused.
