At shutdown, an lvol bdev whose close fails with an error other than -ENOMEM (its blob's metadata
write failed, on a failing base for example) now completes its destruct with success, the error
logged: lib/lvol closed the lvol anyway, and the bdev is unregistered. The bdev layer's shutdown
took the error for an unregister that failed and removed the bdev from its list a second time.
After -ENOMEM the lvol is still open, and the destruct still fails. Outside shutdown the error is
passed on as before.
