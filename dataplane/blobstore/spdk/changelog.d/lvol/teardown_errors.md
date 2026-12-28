The lvol bdev module now copes with failed lvol closes and refused unloads. An lvol store whose
unload `spdk_lvs_unload()` refuses (-EBUSY or -ENOMEM) is kept, listed again, and can be unloaded
later; when its base bdev is being removed, the unload is retried every 10 ms until the store is
gone. The same holds for `bdev_lvol_delete_lvstore`, now that `spdk_lvs_destroy()` has the same
contract. An unload (or the hot-remove of the base bdev) that finds an lvol bdev being unregistered
already by a `bdev_lvol_delete` waits for that delete instead of hanging. A store that is being
unloaded or destroyed is no longer listed by `bdev_lvol_get_lvstores` and `bdev_lvol_get_lvols`,
nor found by name or uuid. `bdev_lvol_delete` of an lvol whose close fails (other than with
-ENOMEM) now deletes it: on a failing base this ends in a forced removal of the lvol.
`bdev_lvol_delete` of an lvol whose delete is still in flight fails with -EBUSY, and so does
`bdev_lvol_delete_lvstore` while one of the store's lvols is being deleted (it used to recurse
without end when that delete had not reached the lvol yet); the store is kept.
`bdev_lvol_rename_lvstore` no longer crashes on a store with lvols that have no bdev (degraded
lvols, or the lvols of a store whose unload was refused). A create whose claim of the base bdev
fails unloads the new store instead of destroying its device under it.
