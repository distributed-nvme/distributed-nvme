Added the `bdev_lvol_set_options` RPC with the `zero_on_allocate` parameter (default false). It
sets `zero_on_alloc` for every lvol store the lvol bdev module creates or loads afterwards: a new
cluster of a thin lvol is zeroed before it is mapped, and a Write Zeroes to never-written space of
a thin lvol completes without allocating (the range stays unallocated, so a parent attached later
with `bdev_lvol_set_parent` or `bdev_lvol_set_parent_bdev` shows through it, as after an unmap). A
change is refused with -EBUSY while an lvol store exists or is being created or loaded. The RPC can
be called before `framework_start_init` and is included in `save_config`.
