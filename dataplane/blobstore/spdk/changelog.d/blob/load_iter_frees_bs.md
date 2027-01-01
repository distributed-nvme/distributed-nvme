A load, or an offline grow, whose blob iteration fails frees the blobstore once it has answered
the error, as every other failed load does: every blob still open is freed, among them the one the
iteration holds and each snapshot a clone holds through its back device, and the device is
destroyed (for a bdev, its descriptor is closed), so that a new load of the same device works. A
clone's back device is freed without closing the snapshot, which is freed with the other blobs. A
stock defect: SPDK v26.09 finishes the load with the error and frees only its own context; the
caller gets no handle, so the blobstore, its open blobs and its open descriptor on the device stay
for the life of the process.
