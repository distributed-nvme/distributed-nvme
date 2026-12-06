A failed `spdk_lvol_close()` now closes the lvol anyway, except on -ENOMEM, as `spdk_blob_close()`
closes the blob on every error but -ENOMEM: the error still goes to the callback, but the lvol is
no longer left open pointing at a freed blob, so its lvol store can be unloaded (for example on a
failing base device, whose dirty blobs cannot save their metadata). After -ENOMEM the lvol is still
open and the close can be retried.
