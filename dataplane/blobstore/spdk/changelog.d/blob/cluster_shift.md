A blobstore whose cluster is not a power-of-two number of io units (or of metadata pages) no longer
keeps the cluster shift of the load options after its load reads the super block. Such a store,
loaded with options whose cluster is a power of two (the default 1 MiB), mapped every io unit past
the blob's first cluster into the wrong cluster, with no error: a read returned another cluster's
bytes, and a write landed in an allocated cluster instead of allocating its own.
