Added `zero_on_alloc` to `struct spdk_lvs_opts` (default false), passed to the blobstore's
`spdk_bs_opts.zero_on_alloc` by `spdk_lvs_init()` and `spdk_lvs_load_ext()`. The option is not
stored on disk, so every load must pass it again. `spdk_lvs_load()` and the offline
`spdk_lvs_grow()` take no options and load with it off. The struct grows from 92 to 93 bytes;
`spdk_lvs_opts_init()` takes no size, so callers must be rebuilt.
