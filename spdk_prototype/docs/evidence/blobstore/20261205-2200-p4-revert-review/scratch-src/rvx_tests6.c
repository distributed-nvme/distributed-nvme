/* N12: delete snapshot, clone and snapshot both have extent page 0 (rewritten
 * in place), the clone's sync fails; reload; then the clone is deleted. */
static void
rvx_delete_snapshot_shared_ep_clone_sync_fails(void)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob, *snap;
	struct spdk_io_channel *channel;
	spdk_blob_id id, snap_id, other_id;
	uint64_t cluster_io = spdk_bs_get_cluster_size(bs) / spdk_bs_get_io_unit_size(bs);
	uint64_t snap_lba;

	if (!g_use_extent_table) {
		return;
	}
	channel = spdk_bs_alloc_io_channel(bs);
	ut_spdk_blob_opts_init(&opts);
	opts.thin_provision = true;
	opts.num_clusters = 4;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	ut_write_unit(blob, channel, cluster_io + 1, 0xCD);	/* cluster 1 -> snapshot */
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	snap_id = g_blobid;
	ut_write_unit(blob, channel, 1, 0xAB);			/* cluster 0 -> clone, same EP */

	ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
	spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_held_io.held);
	ut_release_held_io(bs, true);
	poll_threads();
	CU_ASSERT(g_bserrno == -EIO);
	ut_check_parent(blob, snap_id);
	CU_ASSERT(blob->active.clusters[1] == 0);
	printf("\n  N12: after failed delete: clone maps cluster 1 in memory=%d on disk=%d\n",
	       blob->active.clusters[1] != 0, ut_cluster_mapped_on_disk(blob, 1));
	spdk_bs_free_io_channel(channel);
	poll_threads();
	spdk_blob_close(blob, blob_op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);

	ut_bs_reload(&bs, NULL);
	spdk_bs_open_blob(bs, id, blob_op_with_handle_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
	blob = g_blob;
	spdk_bs_open_blob(bs, snap_id, blob_op_with_handle_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
	snap = g_blob;
	snap_lba = snap->active.clusters[1];
	printf("  N12: after reload: clone parent=0x%" PRIx64 " clone maps cluster 1=%d (lba %" PRIu64
	       "), snapshot maps it at lba %" PRIu64 "\n", blob->parent_id, blob->active.clusters[1] != 0,
	       blob->active.clusters[1], snap_lba);
	ut_check_no_shared_clusters(blob, snap);
	/* A write to the clone's cluster 1 must not change the snapshot. */
	channel = spdk_bs_alloc_io_channel(bs);
	ut_write_unit(blob, channel, cluster_io + 1, 0x77);
	ut_read_unit_is(snap, channel, cluster_io + 1, 0xCD);
	spdk_bs_free_io_channel(channel);
	poll_threads();
	/* Deleting the clone must not free the snapshot's cluster. */
	ut_blob_close_and_delete(bs, blob);
	printf("  N12: after deleting the clone: snapshot's cluster in use=%d\n",
	       spdk_bit_pool_is_allocated(bs->used_clusters, bs_lba_to_cluster(bs, snap_lba)));
	CU_ASSERT(spdk_bit_pool_is_allocated(bs->used_clusters, bs_lba_to_cluster(bs, snap_lba)));
	(void)other_id;
	ut_blob_close_and_delete(bs, snap);
}

