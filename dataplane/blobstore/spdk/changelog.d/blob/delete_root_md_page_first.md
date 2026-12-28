A blob delete (`spdk_bs_delete_blob()`) now zeroes the blob's first metadata page on its own, and
its other metadata pages only once that write has completed. It used to zero them all at once, so
a crash or a failed write during the delete could leave the first page pointing at a page that
was already zeroed. The next dirty load then kept a half-deleted blob that could be neither opened
(-EINVAL) nor deleted, its first metadata page and blob id in use for good; with the stricter
dirty recovery ("blob: validate metadata during dirty recovery"), the whole load failed with
-EILSEQ, also with `force_recover`. An interrupted delete now leaves either the whole blob or
nothing of it.
