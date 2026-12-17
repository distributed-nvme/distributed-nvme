Added `force_recover` to `struct spdk_lvs_opts` (default false). `spdk_lvs_load_ext()` passes it to
the blobstore's `spdk_bs_opts.force_recover`, so the load rebuilds the used masks by scanning every
metadata page even when the store was unloaded cleanly. `spdk_lvs_init()` ignores it. The struct
grows from 101 to 102 bytes; `spdk_lvs_opts_init()` takes no size, so callers must be rebuilt.
