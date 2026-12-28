Added `spdk_bs_blob_hydrate_range()`: allocate every cluster of a range of a clone (of a snapshot
or of an external snapshot) that the clone does not map and whose parent range does not read
zeroes, and fill it with the parent's data, as the first write to it would; the clone keeps its
parent. Host I/O may go on meanwhile: a write to a cluster being hydrated is kept whichever of the
two maps the cluster first. The clusters are done one at a time on the caller's channel of the
metadata thread; for a blob with an extent table, each cluster's mapping is on disk when the call
completes. While a call runs, the operations that take the blob's operation lock fail with
-EBUSY.
