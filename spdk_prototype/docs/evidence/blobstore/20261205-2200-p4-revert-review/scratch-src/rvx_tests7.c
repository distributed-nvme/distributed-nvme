/* L2: a failed snapshot leaves the snapshot on disk; origblob is then deleted,
 * a new thick blob takes the freed clusters; reload (bit 0: dirty). */
static void
rvx_leftover_snapshot_after_origblob_delete(int dirty)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob, *x, *left;
	struct spdk_io_channel *channel;
	spdk_blob_id id, left_id, x_id;
	uint64_t free_after;

	channel = spdk_bs_alloc_io_channel(bs);
	ut_spdk_blob_opts_init(&opts);
	opts.thin_provision = false;
	opts.num_clusters = 2;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	ut_write_unit(blob, channel, 1, 0xAB);

	ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_held_io.held);
	ut_release_held_io(bs, true);
	poll_threads();
	CU_ASSERT(g_bserrno == -EIO);
	left_id = g_blobid;
	spdk_bs_free_io_channel(channel);
	poll_threads();
	ut_blob_close_and_delete(bs, blob);

	/* A new thick blob takes the freed clusters. */
	ut_spdk_blob_opts_init(&opts);
	opts.thin_provision = false;
	opts.num_clusters = 2;
	x = ut_blob_create_and_open(bs, &opts);
	x_id = spdk_blob_get_id(x);
	channel = spdk_bs_alloc_io_channel(bs);
	ut_write_unit(x, channel, 1, 0x5A);
	spdk_bs_free_io_channel(channel);
	poll_threads();
	spdk_blob_close(x, blob_op_complete, NULL);
	poll_threads();

	if (dirty) {
		ut_bs_dirty_load(&bs, NULL);
	} else {
		ut_bs_reload(&bs, NULL);
	}
	spdk_bs_open_blob(bs, left_id, blob_op_with_handle_complete, NULL);
	poll_threads();
	printf("\n  L2 dirty=%d: leftover snapshot open rc=%d (want -ENOENT)\n", dirty, g_bserrno);
	CU_ASSERT(g_bserrno == -ENOENT);
	if (g_bserrno != 0) {
		return;
	}
	left = g_blob;
	spdk_bs_open_blob(bs, x_id, blob_op_with_handle_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
	x = g_blob;
	printf("  L2: leftover maps lba %" PRIu64 " %" PRIu64 ", new blob maps %" PRIu64 " %" PRIu64 "\n",
	       left->active.clusters[0], left->active.clusters[1], x->active.clusters[0], x->active.clusters[1]);
	ut_check_no_shared_clusters(left, x);
	/* Deleting the leftover (an lvol snapshot that reappeared) frees x's clusters. */
	ut_blob_close_and_delete(bs, left);
	free_after = spdk_bs_free_cluster_count(bs);
	printf("  L2: after deleting the leftover: x's cluster 0 in use=%d free=%" PRIu64 "\n",
	       spdk_bit_pool_is_allocated(bs->used_clusters, bs_lba_to_cluster(bs, x->active.clusters[0])),
	       free_after);
	CU_ASSERT(spdk_bit_pool_is_allocated(bs->used_clusters, bs_lba_to_cluster(bs, x->active.clusters[0])));
	ut_blob_close_and_delete(bs, x);
}

static void
rvx_leftover_after_delete_clean(void)
{
	rvx_leftover_snapshot_after_origblob_delete(0);
}

static void
rvx_leftover_after_delete_dirty(void)
{
	rvx_leftover_snapshot_after_origblob_delete(1);
}

