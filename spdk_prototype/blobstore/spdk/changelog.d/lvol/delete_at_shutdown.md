`bdev_lvol_delete` is refused with -ESHUTDOWN once the lvol bdev module is shutting down, as
`bdev_lvol_create_lvstore` already was. The delete's bdev unregister closes the lvol, and when it
was the last open lvol of its store that close unloads the store, which frees the store's lvols
before the delete went on with the freed one.
