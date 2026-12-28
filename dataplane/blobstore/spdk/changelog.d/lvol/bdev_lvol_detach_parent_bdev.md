Added the `bdev_lvol_detach_parent_bdev` RPC (`name`: the UUID or alias of an lvol; optional
`parent`): turn an esnap clone into a thin lvol without a parent
(`spdk_lvol_detach_external_parent()`); its unmapped clusters read zeros from then on, and the
claim on the external snapshot's bdev is released. The caller hydrates every cluster with data in
the external snapshot first, and pauses the I/O above the lvol around the call. `parent`, when
given, must equal the external snapshot's id (the source bdev's UUID, case ignored) on an esnap
clone; a thin lvol without a parent answers `true` with or without it, so that a retry of a
detach whose answer was lost succeeds. Errors, as the negative errno: -ENODEV no such open lvol, a
degraded one, or one of a store being unloaded or destroyed; -EINVAL not an esnap clone (a clone
of a snapshot, a thick lvol), or `parent` does not match; -EBUSY another operation on the lvol
(retry); -EIO the metadata write failed (retry); -ENOMEM.
