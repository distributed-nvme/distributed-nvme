The load of an lvol store whose create never completed answers -EILSEQ, the answer for a base
that holds no valid store: the blobstore names no super blob (`spdk_bs_get_super()` answers
-ENOENT), or the super blob has no `uuid` xattr. A create writes `uuid` and `name` in one metadata
write, its last, and hands the store to its caller only in the callback that follows it (the lvol
bdev module lists the store there), so such a store holds no lvol, and a user that creates a store
only where the load finds none can create it again. Every other failure of the load keeps its
errno: -ENODEV for a super blob that does not open, whatever the open's errno, or does not close;
-EINVAL for a `uuid` that is not valid and for a `name` that is absent or too long; -EEXIST for a
name that is taken. The failed load abandons the blobstore and releases the base, as every failed
load does. Stock SPDK v26.09 answers -ENODEV and -EINVAL for the two states.
