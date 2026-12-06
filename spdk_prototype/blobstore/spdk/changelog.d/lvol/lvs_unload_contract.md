`spdk_lvs_unload()` now calls `cb_fn` on every exit, also for a NULL lvol store (-ENODEV) and
when it cannot allocate its request (-ENOMEM, which used to return without calling back, after
the lvols were freed). -EBUSY and -ENOMEM now mean that the unload was refused before the store
was touched: it is still loaded, retry later. 0 and -EIO mean that the store is unloaded and its
base device released; -EIO says that the clean state was not written. A blobstore unload that
fails with -EBUSY (a blobstore operation still holds a blob open) is retried every 10 ms until it
goes through, and one that fails in any other way abandons the blobstore (`spdk_bs_set_abandoned()`)
and unloads it again, reporting -EIO. Before, those failures left the blobstore loaded, still
claiming the base device, with no handle left to unload it. The return value is unchanged.

`spdk_lvs_destroy()` follows the same contract: it calls `cb_fn` on every exit (-ENODEV for a NULL
store; -ENOMEM, which used to return without calling back after the lvols were freed, now refuses
before the store is touched, as -EBUSY does). A blobstore destroy that fails (the base device
failed, for example) used to leave the blobstore loaded and the base device claimed; the blobstore
is now abandoned and unloaded, which releases the base device, and `cb_fn` gets -EIO.

lib/lvol retries the close of the lvol store's super blob (when creating, loading or renaming the
store) every 10 ms while it fails with -ENOMEM: the blobstore keeps a blob open on -ENOMEM, and an
open super blob made every later unload or destroy of the store fail with -EBUSY.
