/*
 * A crash at any point of the delete of a blob whose md spans more than one
 * page. The next dirty load must succeed, and leave either the whole blob or
 * nothing of it. A delete that zeroed the root page and its chain pages at the
 * same time could leave a valid root page that points at a zeroed chain page.
 */
static void
blob_delete_md_chain_power_failure(void)
{
	struct spdk_power_failure_thresholds thresholds = {};
	struct spdk_blob_store *bs;
	struct spdk_blob *blob;
	struct spdk_blob_md_page *page;
	spdk_blob_id blobid;
	uint8_t xattr[4072 - sizeof(struct spdk_blob_md_descriptor_xattr) - 5] = {};
	const void *value;
	size_t value_len;
	uint64_t free_clusters;
	int delete_rc = -1;

	thresholds.general_threshold = 1;
	while (delete_rc != 0) {
		memset(g_dev_buffer, 0, DEV_BUFFER_SIZE);
		spdk_bs_init(init_dev(), NULL, bs_op_with_handle_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		SPDK_CU_ASSERT_FATAL(g_bs != NULL);
		bs = g_bs;
		free_clusters = spdk_bs_free_cluster_count(bs);

		/* The large xattr fills the root page: the clusters go to a second page. */
		blob = ut_blob_create_and_open(bs, NULL);
		blobid = spdk_blob_get_id(blob);
		CU_ASSERT(spdk_blob_set_xattr(blob, "large", xattr, sizeof(xattr)) == 0);
		spdk_blob_resize(blob, 4, blob_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		spdk_blob_close(blob, blob_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		page = (void *)&g_dev_buffer[bs_md_page_to_lba(bs, bs_blobid_to_page(blobid)) *
					     bs->dev->blocklen];
		SPDK_CU_ASSERT_FATAL(page->next != SPDK_INVALID_MD_PAGE);

		dev_set_power_failure_thresholds(thresholds);
		spdk_bs_delete_blob(bs, blobid, blob_op_complete, NULL);
		poll_threads();
		delete_rc = g_bserrno;
		dev_reset_power_failure_event();

		/* No clean shutdown: the load replays the md pages. */
		ut_bs_dirty_load(&bs, NULL);
		CU_ASSERT(spdk_bs_free_cluster_count(bs) == spdk_bit_pool_count_free(bs->used_clusters));

		spdk_bs_open_blob(bs, blobid, blob_op_with_handle_complete, NULL);
		poll_threads();
		if (g_bserrno == 0) {
			/* The delete failed before the root page was zeroed. */
			CU_ASSERT(delete_rc != 0);
			SPDK_CU_ASSERT_FATAL(g_blob != NULL);
			blob = g_blob;
			CU_ASSERT(spdk_blob_get_num_clusters(blob) == 4);
			CU_ASSERT(spdk_blob_get_xattr_value(blob, "large", &value, &value_len) == 0);
			CU_ASSERT(value_len == sizeof(xattr));
			CU_ASSERT(spdk_bs_free_cluster_count(bs) == free_clusters - 4);
			spdk_blob_close(blob, blob_op_complete, NULL);
			poll_threads();
			CU_ASSERT(g_bserrno == 0);
		} else {
			/* Nothing of the blob is left: no blob id, md page or cluster. */
			CU_ASSERT(g_bserrno == -ENOENT);
			CU_ASSERT(spdk_bit_array_count_set(bs->used_md_pages) == 0);
			CU_ASSERT(spdk_bs_free_cluster_count(bs) == free_clusters);
		}

		spdk_bs_unload(bs, bs_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		g_bs = NULL;

		thresholds.general_threshold++;
	}
}

