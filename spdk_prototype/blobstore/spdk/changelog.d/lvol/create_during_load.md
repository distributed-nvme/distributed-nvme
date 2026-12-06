The lvol bdev module now tracks the creates of lvol stores in progress. A hot-remove of the base
bdev during a create used to be lost (the create then claimed the base and kept it for ever); now
the create unloads the new store and fails with -ENODEV (or with the create's own error if it
failed meanwhile). `bdev_lvol_create_lvstore` on a bdev whose store a load (by examine, or by
`bdev_lvol_load_lvstore`) is still reading, before the load claims the bdev, no longer writes a new
store over the one being loaded: it waits until the load is over and then runs as if sent then. It
fails with -EPERM if the load left a store holding the bdev, and goes ahead otherwise, also over a
store that the load read but could not use, as a create sent after the load would. With auto
examine on, this covers the short examine of a bdev just registered, even an empty one, so a create
sent right after the bdev's creation still succeeds; the answer comes once the load and the create
are over. Errors of a create that waited are answered with the code -32602 and the errno's text, as
errors found after a create started always were (a create sent after the load gets -EPERM as the
code). It fails with -ENODEV if the bdev is removed meanwhile, and with -ESHUTDOWN if the
application is shutting down by then. A create sent once the load has claimed the bdev fails at
once, as before. A create on a bdev on which another create is in progress (also one still waiting
for a load) is refused with -EBUSY: retry once that create has answered. An examine of a bdev with
a create in progress is skipped (a create that waits for a load does not count: it waits for that
examine too).
