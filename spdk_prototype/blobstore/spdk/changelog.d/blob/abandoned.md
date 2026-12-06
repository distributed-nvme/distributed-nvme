Added `spdk_bs_set_abandoned()` and `spdk_bs_is_abandoned()`. An abandoned blobstore writes
nothing more to its device: `spdk_blob_close()` closes a blob without saving its metadata,
`spdk_bs_unload()` writes neither the used masks nor the clean flag (a blobstore that is dirty on
its device is recovered by its next load), and every other write, host writes included, fails with
-EIO without reaching the device. Reads still work. It is meant for a blobstore that this process
must stop writing to: one that another process may own now, or one whose load failed.
