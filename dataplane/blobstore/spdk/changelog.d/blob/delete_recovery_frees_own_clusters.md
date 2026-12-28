A load that finds a snapshot delete interrupted after the clone's metadata was written (a crash)
now frees the snapshot's own clusters, those the clone does not map, when it removes the snapshot.
It cleared the snapshot's whole cluster map first, as if the clone mapped all of it, and the
snapshot's clusters under the clone's own (a cluster the clone had written since the snapshot)
stayed in use and mapped by no blob; a clean unload wrote them into the used-cluster mask. With
an extent table, the snapshot's own extent pages are rewritten with what it keeps before its
delete. No cluster the clone maps is freed; when the clone is no longer as the interrupted delete
left it (the store went on after two failed metadata writes in one delete), the old handling stays.
A stock defect: SPDK v26.09 has it, and so does master as of 2026-12-16.
