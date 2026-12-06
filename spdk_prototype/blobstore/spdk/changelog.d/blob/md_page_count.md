Added `spdk_bs_total_md_page_count()`, the number of metadata pages (fixed at creation), and
`spdk_bs_used_md_page_count()`, the number in use (blob metadata pages, extent pages, and pages
claimed by allocations in flight). The used count is taken under the blobstore's lock and may be
read on any SPDK thread.
