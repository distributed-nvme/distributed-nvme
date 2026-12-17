Added `spdk_bs_get_used_clusters()`: a copy of the blobstore's set of clusters in use (the
clusters of the metadata region, every cluster a blob maps, and every cluster claimed by an
allocation, or still held by a release, whose metadata is not on disk yet), taken at one instant
under the blobstore's lock, as a bit array of the blobstore's cluster count. Must be called on the
blobstore's metadata thread. The set leaves out a cluster that the metadata on disk may still map
in one case: a blob without an extent table releases a cluster that an unmap frees before its
metadata is written. A cluster whose allocation failed stays in the set once a metadata write
that maps it was submitted (the write of the blob's existing extent page, or of its first metadata
page that points at a new extent page or, without an extent table, maps the cluster), as that
write may have reached the disk: it stays in use, mapped by no blob, until a load that runs
recovery rebuilds the set from the metadata, which frees the cluster or gives it to the blob.
