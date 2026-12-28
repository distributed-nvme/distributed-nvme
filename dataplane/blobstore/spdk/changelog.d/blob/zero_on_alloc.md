Added `zero_on_alloc` to `struct spdk_bs_opts` (default off). When it is set, a cluster newly
allocated to a thin blob without data copied into it from a parent is zeroed with one Write Zeroes
before it is mapped, so a thin blob never shows the old contents of a reused cluster. With it set,
a Write Zeroes to an unallocated cluster of a thin blob that reads zeros from its back device
completes without allocating; the range stays unallocated, so if a parent is attached or replaced
later (`spdk_bs_blob_set_parent()`, `spdk_bs_blob_set_external_parent()`) it reads the new parent's
data, as an unmapped range does. Thick allocations (blob creation and resize) are not zeroed.
