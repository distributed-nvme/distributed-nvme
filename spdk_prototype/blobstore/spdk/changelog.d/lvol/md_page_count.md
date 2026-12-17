`bdev_lvol_get_lvstores` reports `total_md_pages` and `used_md_pages` for each lvol store: the
number of metadata pages and the number in use. When none is free, creating an lvol fails and a
write that needs a new metadata page fails with Capacity Exceeded, while clusters may still be
free; growing the store adds no metadata pages.
