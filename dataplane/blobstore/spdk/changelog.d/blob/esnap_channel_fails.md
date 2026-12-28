An I/O of an esnap clone that needs a channel to its external snapshot when the external
snapshot's device cannot give one (a bdev_nvme bdev whose controller is resetting fails to create
its qpair when `bdev_retry_count` is 0) fails with -ENOMEM in a debug build too, as it did in a
release build: a read of a hole, a first write to a cluster (its copy), a hydrate. It no longer
aborts the process on an assertion in `bs_sequence_start_blob()`. The next I/O tries again.
