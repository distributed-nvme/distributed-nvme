# Logical Volumes {#logical_volumes}

The Logical Volumes library is a flexible storage space management system. It provides creating and managing virtual
block devices with variable size. The SPDK Logical Volume library is built on top of @ref blob.

## Terminology {#lvol_terminology}

### Logical volume store {#lvs}

* Shorthand:  lvolstore, lvs
* Type name:  struct spdk_lvol_store

A logical volume store uses the super blob feature of blobstore to hold uuid (and in future other metadata).
Blobstore types are implemented in blobstore itself, and saved on disk. An lvolstore will generate a UUID on
creation, so that it can be uniquely identified from other lvolstores.
By default when creating lvol store data region is unmapped. Optional --clear-method parameter can be passed
on creation to change that behavior to writing zeroes or performing no operation.

### Logical volume {#lvol}

* Shorthand: lvol
* Type name: struct spdk_lvol

A logical volume is implemented as an SPDK blob created from an lvolstore. An lvol is uniquely identified by
its UUID. Lvol additional can have alias name.

### Logical volume block device {#lvol_bdev}

* Shorthand: lvol_bdev
* Type name: struct spdk_lvol_bdev

Representation of an SPDK block device (spdk_bdev) with an lvol implementation.
A logical volume block device translates generic SPDK block device I/O (spdk_bdev_io) operations into the
equivalent SPDK blob operations. Combination of lvol name and lvolstore name gives lvol_bdev alias name in
a form "lvs_name/lvol_name". block_size of the created bdev is always 4096, due to blobstore page size.
Cluster_size is configurable by parameter. Size of the new bdev will be rounded up to nearest multiple of
cluster_size. By default lvol bdevs claim part of lvol store equal to their set size. When thin provision
option is enabled, no space is taken from lvol store until data is written to lvol bdev.
By default when deleting lvol bdev or resizing down, allocated clusters are unmapped. Optional --clear-method
parameter can be passed on creation to change that behavior to writing zeroes or performing no operation.

### Thin provisioning {#lvol_thin_provisioning}

Thin provisioned lvols rely on dynamic cluster allocation (e.g. when the first write operation on a cluster is performed), only space
required to store data is used and unallocated clusters are obtained from underlying device (e.g. zeroes_dev).

Sample write operations of thin provisioned blob are shown on the diagram below:

![Writing clusters to the thin provisioned blob](lvol_thin_provisioning_write.svg)

Sample read operations and the structure of thin provisioned blob are shown on the diagram below:

![Reading clusters from thin provisioned blob](lvol_thin_provisioning.svg)

### Zero on allocate {#lvol_zero_on_allocate}

A cluster that a thin provisioned lvol allocates comes from the free clusters of the lvolstore. By
default nothing clears it first, so the rest of the cluster reads whatever was stored there before,
for example by an lvol that was deleted with clear method "none", or in an lvolstore created with
clear method "none". With zero on allocate, a new cluster of a thin provisioned lvol is zeroed with
one Write Zeroes to the base bdev before the lvol maps it, unless data is copied into it from a
snapshot (the copy writes the whole cluster). Clusters allocated by inflating a thin provisioned
lvol are zeroed the same way.

* Thick provisioned lvols are not zeroed: their clusters are allocated without IO when the lvol is
  created or resized. They can show old data unless the lvolstore and the deleted lvols cleared it.
* Cost: one Write Zeroes of a whole cluster for every new cluster. It is serialized with the
  allocation: the first write to a cluster waits for the zeroing, then for the metadata write, and
  first writes on one thread are allocated one at a time.
* The base bdev should support Write Zeroes natively. If it does not, the bdev layer emulates it
  with writes of zero buffers (1 MiB at a time), which costs a full cluster of data writes; on a base
  bdev that supports neither Write Zeroes nor writes, the allocation fails.
* A Write Zeroes to a range of a thin provisioned lvol that has no cluster allocated and reads zeros
  (no snapshot data there) completes without allocating, since the range reads zeros already. A
  clone whose snapshot has data in the cluster allocates and copies as before. The range stays
  unallocated, as after an unmap: if the lvol gets a new parent later (`bdev_lvol_set_parent`,
  `bdev_lvol_set_parent_bdev`), the range reads the new parent's data, not zeros.

Zero on allocate is off by default. It is a setting of the lvol bdev module, not of an lvolstore:
`bdev_lvol_set_options --zero-on-allocate` turns it on for every lvolstore the module creates or
loads afterwards. It is not stored on disk, so it must be set again in every process, before any
lvolstore is created or loaded: before `framework_start_init` (start the application with
`--wait-for-rpc`), or before the first lvolstore when automatic examine is off. A change is refused
with EBUSY while an lvolstore exists or is being created or loaded. `save_config` writes the setting,
and a saved configuration applies it at startup, before any bdev is examined.

### A full lvolstore {#lvol_full}

The first write to a cluster of a thin provisioned lvol, or of a clone, allocates a cluster from the
lvolstore. The allocation fails when no cluster is free, or when no metadata page is free for the
metadata that maps the new cluster (an extent page for each range of 512 clusters of the lvol, and
at times one more page of the lvol's own metadata). The write, or the Write Zeroes, then completes
with the NVMe status Capacity Exceeded (status code type 0h, status code 81h) instead of a generic
failure. Writes to allocated clusters and reads are not affected. Unmaps are not affected either,
except on a thin provisioned lvol whose blob has no extent table (one created by an SPDK older than
v20.01): freeing a cluster there can need one more metadata page, and when none is free the unmap
also completes with Capacity Exceeded.

* An NVMe-oF host gets Capacity Exceeded. A bdev cannot set the Do Not Retry bit, so a Linux host
  retries the command (`nvme_core.max_retries` times, 5 by default) and then fails it with ENOSPC
  ("No space left on device"). An SPDK host that uses the NVMe bdev module retries it too
  (`bdev_retry_count` times, 3 by default, as it retried the generic failure before) and then
  completes the I/O with the NVMe status; the SPDK NVMe driver alone does not retry it.
* SCSI users of the lvol bdev (iSCSI, vhost-scsi) get CHECK CONDITION with the sense key MEDIUM
  ERROR for such a command. Before, it completed as a generic failure, which they see as ABORTED
  COMMAND.
* The status does not tell a lack of clusters, which growing the lvolstore cures
  (`bdev_lvol_grow_lvstore` after the base bdev grew), from a lack of metadata pages, which it does
  not cure. The `free_clusters` count of `bdev_lvol_get_lvstores` tells whether clusters are left,
  and `total_md_pages` and `used_md_pages` whether metadata pages are.
* With zero on allocate, a Write Zeroes to a never-written cluster of a thin provisioned lvol that
  reads zeros (no snapshot below it holds data there) normally completes without allocating, so it
  succeeds in a full lvolstore too. It does allocate, and can fail, when a snapshot holds data for
  the cluster. And when it is issued while another allocation is in flight on the same channel, it
  waits behind that allocation, and fails with Capacity Exceeded if that allocation fails.

### Growing an lvolstore {#lvol_grow}

`bdev_lvol_grow_lvstore` grows an lvolstore to fill its base bdev after the bdev grew. The limit is
fixed when the lvolstore is created, by the room reserved for its bitmap of used clusters. That room
holds the bitmap for the largest of:

* the number of metadata pages (`num_md_pages_per_cluster_ratio` percent of the clusters at creation);
* the number of clusters at creation;
* `max_growable_size` of `bdev_lvol_create_lvstore`, rounded up to whole clusters (default 0).

With 4 KiB metadata pages, one page of the bitmap tracks 32,768 clusters (the first one 32,728), and
the room is whole pages. `bdev_lvol_get_lvstores` reports the limit as `max_growable_size`, in
bytes; it does not change when the lvolstore grows. A grow past it fails with ENOSPC ("No space left
on device").

`max_growable_size` lets an lvolstore start small and grow far without a high ratio: a reserve of
64 GiB with 1 MiB clusters takes 3 metadata pages. It adds no metadata pages for lvols, and nothing
new is stored on disk: the room is part of the existing layout.

The metadata pages stay as allocated at creation: `num_md_pages_per_cluster_ratio` percent of the
clusters the lvolstore had then. Growing adds clusters, not metadata pages. Each lvol needs a
metadata page of its own, plus one for every range of 512 clusters in which it has clusters
allocated: a thick provisioned lvol for its whole size when it is created, a thin provisioned lvol
or a clone as it writes, and a snapshot keeps those of the clusters it holds. For example, an lvolstore
created at 1/8 of its final size with ratio 10 has metadata pages for 1/80 of its final cluster
count: enough to map every cluster of the final size about six times over, if lvols allocate their
clusters densely; lvols that allocate sparsely over many ranges need more. When no metadata page is
left, a write that needs one fails with Capacity Exceeded (see @ref lvol_full) while clusters may
still be free, and growing the lvolstore does not help. Choose the ratio for the metadata pages the
lvolstore will need at its final size. `bdev_lvol_get_lvstores` reports the metadata pages as
`total_md_pages` and those in use as `used_md_pages` (the lvolstore itself uses one), so their use
can be watched.

### Metadata region size {#lvol_md_size}

The metadata of an lvolstore (its super block, the bitmaps of used metadata pages, clusters and
blob ids, and the metadata pages) sits at the start of the base bdev, in whole clusters, and data
clusters follow it. `bdev_lvol_get_lvstores` reports that region's size as `md_size`, in bytes. By
default the metadata pages, and so the region, follow `num_md_pages_per_cluster_ratio`.
`md_size` of `bdev_lvol_create_lvstore` sets the region's size instead: a whole number of clusters,
at most the bdev's size, not together with the ratio. The lvolstore then takes as many metadata
pages as fit in the region next to the bitmaps (the room reserved by `max_growable_size` comes out
of it), and its data starts exactly at `md_size`, also after a load or a grow, so the metadata can
be kept on a bdev of its own at the start of a concatenation. Nothing new is stored on disk: loads
find the region from the layout. A size that cannot hold the bitmaps and one metadata page fails
the creation with EINVAL. `md_size` is the size of the lvolstore's metadata, not per-block
metadata.

### Clusters in use {#lvol_used_clusters}

`bdev_lvol_get_lvstore_used_clusters` lists the clusters of an lvolstore that are in use, as
ranges of cluster indexes on the base bdev (cluster i covers bytes i * cluster_size to
(i + 1) * cluster_size of the bdev): the clusters of the metadata region, every cluster an lvol,
snapshot or clone owns, and the clusters whose allocation or release is in flight. A cluster that
a first write is allocating is listed from the moment it is claimed, before its mapping is on
disk, and a cluster that is being released is listed until its mapping is removed on disk. The
set is meant to list every cluster that an lvol maps, in memory or on disk. When an allocation
fails after a metadata write that maps the cluster was submitted (the write of the lvol's existing
extent page, or of its first metadata page that points at a new extent page), the cluster stays
listed, as that write may have reached the disk; a failed write of a new extent page, to which
nothing points yet, releases it. A cluster that stays is owned by no lvol until a load that runs
recovery (after a crash, or with `force_recover`) frees it, or gives it to the lvol if the write
landed. The set is copied at one instant, under the lock that allocations take. Long lists come in
pages (`max_ranges`, by default 16384 ranges): while `more` is true, ask again from `next_cluster`.
Each page is a copy of its own instant.

### Snapshots and clone {#lvol_snapshots}

Logical volumes support snapshots and clones functionality. User may at any given time create snapshot of existing
logical volume to save a backup of current volume state. When creating snapshot original volume becomes thin provisioned
and saves only incremental differences from its underlying snapshot. This means that every read from unallocated cluster
is actually a read from the snapshot and every write to unallocated cluster triggers new cluster allocation and data copy
from corresponding cluster in snapshot to the new cluster in logical volume before the actual write occurs.

The read operation is performed as shown in the diagram below:
![Reading cluster from clone](lvol_clone_snapshot_read.svg)

The write operation is performed as shown in the diagram below:
![Writing cluster to the clone](lvol_clone_snapshot_write.svg)

User may also create clone of existing snapshot that will be thin provisioned and it will behave in the same way as logical volume
from which snapshot is created. There is no limit of clones and snapshots that may be created as long as there is enough space on
logical volume store. Snapshots are read only. Clones may be created only from snapshots or read only logical volumes.

A snapshot can be removed only if there is a single clone on top of it. The relation chain will be updated accordingly.
The cluster map of clone and snapshot will be merged and entries for unallocated clusters in the clone will be updated with
addresses from the snapshot cluster map. The entire operation modifies metadata only - no data is copied during this process.

### External Snapshots

With the external snapshots feature, clones can be made of any bdev. These clones are commonly called *esnap clones*.
Esnap clones work very similarly to thin provisioning. Rather than the back device being an zeroes device, the external snapshot
bdev is used as the back device.

![Clone of External Snapshot](lvol_esnap_clone.svg)

A bdev that is used as an external snapshot cannot be opened for writing by anything else so long as an esnap clone exists.

A bdev may have multiple esnap clones and esnap clones can themselves be snapshotted and cloned.

### Inflation {#lvol_inflation}

Blobs can be inflated to copy data from backing devices (e.g. snapshots) and allocate all remaining clusters. As a result of this
operation all dependencies for the blob are removed.

![Removing backing blob and bdevs relations using inflate call](lvol_inflate_clone_snapshot.svg)

### Decoupling {#lvol_decoupling}

Blobs can be decoupled from their parent blob by copying data from backing devices (e.g. snapshots) for all allocated clusters.
Remaining unallocated clusters are kept thin provisioned.
Note: When decouple is performed, only single dependency is removed. To remove all dependencies in a chain of blobs depending
on each other, multiple calls need to be issued.

### Clusters that hold data {#lvol_allocated_clusters}

`bdev_lvol_get_allocated_clusters` lists the clusters of an lvol that hold data in the lvol or in
one of its ancestor snapshots (the snapshot it is a clone of, that snapshot's parent snapshot, and
so on), as ranges of the lvol's cluster indexes (cluster i covers bytes i * cluster_size to
(i + 1) * cluster_size of the lvol). A clone reads zeros past its parent's size, so a snapshot
counts only below the size of every lvol between. `bdev_lvol_get_lvols` reports
`num_allocated_clusters`, the lvol's own clusters only. The first write to a cluster maps it
before the write itself is done, so a cluster is listed while that write may still be in flight,
and stays listed if the write fails; it holds what its allocation put there: data copied from a
snapshot or an external snapshot, zeros with zero on allocate, else what the cluster held before.
A cluster not listed reads zeros, unless the chain ends in an external snapshot:
`external_snapshot` then names it (the UUID of its bdev), and such a cluster reads from it if the
cluster is below the size of every lvol in the chain (zeros at or past it, as a clone reads zeros
past its parent's size). The external snapshot's content is not looked at, so a degraded lvol,
whose external snapshot is missing, gives the same answer. While an operation changes the cluster
maps or the parents in the chain (snapshot, clone, delete of a snapshot, set parent or external
parent, inflate, decouple, shallow copy, resize, hydrate of a range, detach of the external
snapshot), the call fails with EBUSY: ask again. Long lists come in pages, as in
`bdev_lvol_get_lvstore_used_clusters`.

### Hydrating and detaching an esnap clone {#lvol_hydrate_detach}

An esnap clone can take over its external snapshot's data while hosts use it.
`bdev_lvol_hydrate` copies a range of clusters from the parent into the clone, as a first write
to each would: clusters the clone maps already, or that a host write maps first, are left alone,
and no host write is lost. It answers when the whole range is done, with the number of clusters
of the range the clone still does not map (0 for an esnap clone); call it in batches, over the
clusters where the external snapshot holds data. Once all of them are mapped,
`bdev_lvol_detach_parent_bdev` turns the clone into a thin lvol without a parent: its unmapped
clusters read zeros from then on, and the claim on the external snapshot's bdev is released, so
that bdev can be deleted. The detach trusts its caller: a cluster with data in the external
snapshot that was not hydrated reads zeros afterwards. It also does not wait for reads already
sent to the external snapshot, so the I/O above the lvol is paused around it. A degraded clone
(its external snapshot missing) can do neither: the external snapshot must come back first.
While a hydrate or a detach runs, the lvol cannot be deleted and its lvolstore cannot be
unloaded or deleted (EBUSY).

## Configuring Logical Volumes

There is no static configuration available for logical volumes. All configuration is done through RPC. Information about
logical volumes is kept on block devices.

## RPC overview {#lvol_rpc}

RPC regarding lvolstore:

```bash
bdev_lvol_set_options [-h] [--zero-on-allocate | --no-zero-on-allocate]
    Set options of the lvol bdev module. They apply to the lvolstores created
    or loaded afterwards; a change is refused while an lvolstore exists or is
    being created or loaded.
    optional arguments:
    -h, --help  show help
    --zero-on-allocate, --no-zero-on-allocate  zero a new cluster of a thin
    provisioned lvol before mapping it (default: off)
bdev_lvol_create_lvstore [-h] [-c CLUSTER_SZ] bdev_name lvs_name
    Constructs lvolstore on specified bdev with specified name. During
    construction bdev is unmapped at initialization and all data is
    erased. Then original bdev is claimed by
    SPDK, but no additional spdk bdevs are created.
    Returns uuid of created lvolstore.
    On a bdev whose lvolstore a load is still reading (examine or
    bdev_lvol_load_lvstore, before the load claims the bdev; with automatic
    examine on, also right after the bdev is registered, even if empty),
    it waits until the load is over, then runs: it fails (-EPERM) if the
    load left an lvolstore holding the bdev, and goes ahead otherwise,
    also over an lvolstore the load read but could not use (name taken,
    I/O error, damaged metadata). -ENODEV: the bdev was removed meanwhile;
    -ESHUTDOWN: the application is shutting down; -EBUSY: another create
    on the bdev is in progress (retry once it has answered). Errors of a
    create that waited or started come with the code -32602 and the
    errno's text; -EBUSY, and errors found before the create starts, come
    as the errno.
    Optional parameters:
    -h  show help
    -c  CLUSTER_SZ Specifies the size of cluster. By default its 4MiB.
    --clear-method specify data region clear method "none", "unmap" (default), "write_zeroes"
    --max-growable-size MAX_GROWABLE_SIZE size in bytes the lvolstore must be
    able to grow to with bdev_lvol_grow_lvstore (see Growing an lvolstore)
    --md-size MD_SIZE size in bytes of the metadata region at the start of
    the bdev, a whole number of clusters; data starts right after it (see
    Metadata region size; not with --md-pages-per-cluster-ratio)
bdev_lvol_load_lvstore [-h] [--force-recover | --no-force-recover] bdev_name
    Load the lvolstore on the specified bdev, open its lvols and register
    their bdevs; answers once that is over with the lvolstore's uuid, name,
    base bdev and the numbers of lvols found and opened. Requires automatic
    examine to be off (bdev_set_options --no-auto-examine); a failed load
    can be retried. Errors are the negative errno.
    optional arguments:
    -h, --help  show help
    --force-recover  recover the lvolstore even if it was unloaded cleanly
bdev_lvol_unload_lvstore [-h] [-u UUID] [-l LVS_NAME] [--abandon | --no-abandon]
    Unload an lvolstore without destroying it: its lvol bdevs are
    unregistered (NVMe-oF hosts lose those namespaces), and its base bdev is
    released before the answer, so it can be deleted or loaded again at once.
    Refusals (-EBUSY, -ENOMEM) leave the lvolstore loaded (with --abandon,
    already abandoned: retry until true or -EIO); -ENODEV: no such
    lvolstore listed, nothing abandoned (an lvolstore still being removed,
    or not yet read by a load in progress, is not listed either: wait until
    that removal or load is over; a load that succeeds leaves the
    lvolstore listed and loaded, to be unloaded then); -EIO: unloaded and
    released, but not marked clean.
    optional arguments:
    -h, --help  show help
    -u UUID, --uuid UUID  UUID of the lvolstore
    -l LVS_NAME, --lvs-name LVS_NAME  name of the lvolstore
    --abandon  write nothing more to the base bdev (no metadata, no clean
    flag), for a node that loses the lvolstore to another; the next load
    recovers it
bdev_lvol_delete_lvstore [-h] [-u UUID] [-l LVS_NAME]
    Destroy lvolstore on specified bdev. Removes lvolstore along with lvols on
    it. User can identify lvol store by UUID or its name. Note that destroying
    lvolstore requires using this call, while deleting single lvol requires
    using bdev_lvol_delete rpc call.
    optional arguments:
    -h, --help  show help
bdev_lvol_get_lvstores [-h] [-u UUID] [-l LVS_NAME]
    Display current logical volume store list
    optional arguments:
    -h, --help  show help
    -u UUID, --uuid UUID  show details of specified lvol store
    -l LVS_NAME, --lvs_name LVS_NAME  show details of specified lvol store
bdev_lvol_get_lvstore_used_clusters [-h] [-u UUID] [-l LVS_NAME]
    [--start-cluster START_CLUSTER] [--max-ranges MAX_RANGES]
    The clusters in use of an lvolstore, as ranges [first cluster, cluster
    count] on its base bdev, one page at a time (see Clusters in use).
    optional arguments:
    -h, --help  show help
    -u UUID, --uuid UUID  UUID of the lvolstore
    -l LVS_NAME, --lvs-name LVS_NAME  name of the lvolstore
    --start-cluster START_CLUSTER  first cluster of the page (default 0)
    --max-ranges MAX_RANGES  most ranges in the page, 1 to 65536 (default
    16384)
bdev_lvol_rename_lvstore [-h] old_name new_name
    Change logical volume store name
    optional arguments:
    -h, --help  show this help message and exit
```

RPC regarding lvol and spdk bdev:

```bash
bdev_lvol_create [-h] [-u UUID] [-l LVS_NAME] [-t] [-c CLEAR_METHOD] lvol_name size
    Creates lvol with specified size and name on lvolstore specified by its uuid
    or name. Then constructs spdk bdev on top of that lvol and presents it as spdk bdev.
    User may use -t switch to create thin provisioned lvol.
    Returns the name of new spdk bdev
    optional arguments:
    -h, --help  show help
    -c, --clear-method specify data clusters clear method "none", "unmap" (default), "write_zeroes"
bdev_lvol_get_lvols [-h] [-u LVS_UUID] [-l LVS_NAME]
    Display logical volume list, including those that do not have associated bdevs.
    optional arguments:
    -h, --help  show help
    -u LVS_UUID, --lvs_uuid UUID  show volumes only in the specified lvol store
    -l LVS_NAME, --lvs_name LVS_NAME  show volumes only in the specified lvol store
bdev_lvol_get_allocated_clusters [-h] [--start-cluster START_CLUSTER]
    [--max-ranges MAX_RANGES] name
    The clusters of a logical volume that it or one of its ancestor snapshots
    holds, as ranges [first cluster, cluster count], one page at a time (see
    Clusters that hold data).
    optional arguments:
    -h, --help  show help
    --start-cluster START_CLUSTER  first cluster of the page (default 0)
    --max-ranges MAX_RANGES  most ranges in the page, 1 to 65536 (default
    16384)
bdev_lvol_hydrate [-h] name start_cluster num_clusters
    Allocate and fill from the parent every cluster of the range that a clone
    does not map (see Hydrating and detaching an esnap clone).
    optional arguments:
    -h, --help  show help
bdev_lvol_detach_parent_bdev [-h] [-p PARENT] name
    Detach an esnap clone from its external snapshot: it becomes a thin lvol
    without a parent.
    optional arguments:
    -h, --help  show help
    -p PARENT, --parent PARENT  the id of the external snapshot the lvol must
    have (the UUID of the source bdev)
bdev_get_bdevs [-h] [-b NAME]
    User can view created bdevs using this call including those created on top of lvols.
    optional arguments:
    -h, --help  show help
    -b NAME, --name NAME  Name of the block device. Example: Nvme0n1
bdev_lvol_delete [-h] bdev_name
    Deletes a logical volume previously created by bdev_lvol_create.
    optional arguments:
    -h, --help  show help
bdev_lvol_snapshot [-h] lvol_name snapshot_name
    Create a snapshot with snapshot_name of a given lvol bdev.
    optional arguments:
    -h, --help  show help
bdev_lvol_clone [-h] snapshot_name clone_name
    Create a clone with clone_name of a given lvol snapshot.
    optional arguments:
    -h, --help  show help
bdev_lvol_clone_bdev [-h] bdev_name_or_uuid lvs_name clone_name
    Create a clone with clone_name of a bdev. The bdev must not be an lvol in the lvs_name lvstore.
    optional arguments:
    -h, --help  show help
bdev_lvol_rename [-h] old_name new_name
    Change lvol bdev name
    optional arguments:
    -h, --help  show help
bdev_lvol_resize [-h] name size
    Resize existing lvol bdev
    optional arguments:
    -h, --help  show help
bdev_lvol_set_read_only [-h] name
    Mark lvol bdev as read only
    optional arguments:
    -h, --help  show help
bdev_lvol_inflate [-h] name
    Inflate lvol bdev
    optional arguments:
    -h, --help  show help
bdev_lvol_decouple_parent [-h] name
    Decouple parent of a logical volume
    optional arguments:
    -h, --help  show help
bdev_lvol_start_shallow_copy [-h] src_lvol_name dst_bdev_name
    Make a shallow copy of lvol over a given bdev
    This RPC starts the operation and returns an identifier that can be used to query the status
    of the operation with the RPC bdev_lvol_check_shallow_copy.
    optional arguments:
    -h, --help  show help
bdev_lvol_check_shallow_copy [-h] operation_id
    Get shallow copy status
    optional arguments:
    -h, --help  show help
bdev_lvol_set_parent [-h] lvol_name snapshot_name
    Set the parent snapshot of a lvol
    optional arguments:
    -h, --help  show help
bdev_lvol_set_parent_bdev lvol_name esnap_name
    Set the parent external snapshot of a lvol
    optional arguments:
    -h, --help  show help
```
