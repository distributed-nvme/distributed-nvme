Added `spdk_blob_get_allocated_clusters()`: the clusters of a blob that the blob or one of its
ancestor snapshots maps, as a bit array of the blob's cluster count (an ancestor counts only below
the size of every blob between, as a clone reads zeroes past its parent's size), and the id of
the external snapshot the chain ends in, if any, whose content is not looked at (a clear bit reads
from it only below the smallest size of the blobs in the chain). A cluster is set from the moment
its allocation maps it, which is before the write that allocated it is done. It reads the
cluster maps only, never a back device, so it also answers for a blob whose external snapshot is
missing. It fails with -EBUSY while an operation that changes the cluster maps or the parents of
the blob or of an ancestor (snapshot, clone, delete of a snapshot, set parent, set external
parent, inflate, decouple, shallow copy, resize, hydrate of a range, detach of the external
snapshot) is in progress. Must be called on the blobstore's metadata thread.
