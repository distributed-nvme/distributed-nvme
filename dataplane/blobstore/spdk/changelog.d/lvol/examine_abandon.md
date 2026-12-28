An lvol store that examine loaded but could not claim (another module claimed the base bdev
meanwhile) or track is now abandoned (`spdk_lvs_set_abandoned()`) before it is unloaded, so the
failed examine writes nothing to the base bdev; it used to mark the store clean.
