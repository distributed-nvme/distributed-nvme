At shutdown, the unregister of the last lvol bdev of a store unloads the store; when that unload
fails (-EIO: the store's clean state was not written, on a failing base for example), the lvol
bdev module now logs the error and completes the bdev's destruct with success: the bdev is
unregistered and its lvol closed. It used to pass the error on, and the bdev layer then logged the
bdev's name, which is the lvol's unique id, freed by the unload (a use after free), and removed the
bdev from its list a second time.
