A cluster allocation whose metadata write fails after it was submitted no longer releases the
cluster. That write is the write of the blob's existing extent page that maps the cluster, or the
metadata sync that points the blob's extent table at a new extent page (which is kept too) or, for
a blob without an extent table, that maps the cluster; a sync counts once the write of the blob's
first metadata page was submitted, or once an earlier sync of the blob that succeeded wrote the
mapping while this one waited behind it. The failed write may have reached the disk, where the metadata
then maps the cluster. Released, the cluster could be given to another blob, and after a reload
both blobs mapped it (with no crash needed when the existing extent page was rewritten). The
cluster now stays in use, mapped by no blob in memory, also across a clean unload, until a load
that runs recovery (a dirty load, or `force_recover`) rebuilds the masks from the metadata. A
failure before any such write, or in an abandoned blobstore (which writes nothing more), still
releases what the allocation claimed. The write fails as before.
