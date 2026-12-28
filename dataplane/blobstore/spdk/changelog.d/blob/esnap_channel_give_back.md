A blobstore channel that is destroyed while it keeps channels to external snapshots (when its last
reference is put, or by `spdk_bs_free_io_channel()`) gives each back through the external
snapshot device's `destroy_channel()`, as the close and the detach of an esnap clone do. It put
them with `spdk_put_io_channel()`, and a bdev-backed external snapshot device
(`spdk_bdev_create_bs_dev()`), which counts its channels, was never freed after the clone's close
or detach. A stock defect: SPDK v26.09 has it, and so does master as of 2026-12-16.
