Added the `bdev_lvol_load_lvstore` RPC: load the lvol store on a named bdev, open its lvols and
register their bdevs, and answer once that is over with the store's `uuid`, `name`, `base_bdev`, and
the number of lvols found and opened (`lvols_found`, `lvols_opened`). With `force_recover`, the
store is recovered even if it was unloaded cleanly. It requires auto examine to be disabled, and
answers errors with the negative errno as the code (-EPERM auto examine on, -ENODEV no such bdev,
-EINVAL bdev with metadata, -EEXIST the bdev holds a listed store, loaded, still opening its lvols
or being removed, -EBUSY a load of the bdev that has not listed a store yet, or a create on it that
has started, in progress, the load's own errors, -ENODEV if the bdev is removed during the load).
Unlike `bdev_examine`, a failed load can be retried without registering the bdev again. A
`bdev_lvol_create_lvstore` on the bdev sent before the load has read the store waits until the load
is over.
