/* N10: the clone is closed when its snapshot is deleted (the delete opens it,
 * and with it a second instance of the snapshot); the clone's sync fails. */
static void
rvx_delete_snapshot_clone_closed_sync_fails(void)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob, *snap;
	struct spdk_io_channel *channel;
	spdk_blob_id id, snap_id, parent_id;
	uint64_t cluster_io = spdk_bs_get_cluster_size(bs) / spdk_bs_get_io_unit_size(bs);
	uint64_t free_before, md_before;
	int i;

	for (i = 0; i < 2; i++) {
		bool with_parent = i == 1;

		channel = spdk_bs_alloc_io_channel(bs);
		ut_spdk_blob_opts_init(&opts);
		opts.thin_provision = true;
		opts.num_clusters = 4;
		blob = ut_blob_create_and_open(bs, &opts);
		id = spdk_blob_get_id(blob);
		parent_id = SPDK_BLOBID_INVALID;
		ut_write_unit(blob, channel, 1, 0xAB);
		if (with_parent) {
			spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
			poll_threads();
			parent_id = g_blobid;
		}
		ut_write_unit(blob, channel, cluster_io + 1, 0xCD);
		spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		snap_id = g_blobid;
		spdk_bs_free_io_channel(channel);
		poll_threads();
		spdk_blob_close(blob, blob_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		free_before = spdk_bs_free_cluster_count(bs);
		md_before = ut_md_pages_used(bs);

		ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
		g_bserrno = 1;
		spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
		poll_threads();
		SPDK_CU_ASSERT_FATAL(g_held_io.held);
		ut_release_held_io(bs, true);
		poll_threads();
		CU_ASSERT(g_bserrno == -EIO);
		CU_ASSERT(blob_lookup(bs, id) == NULL);
		snap = blob_lookup(bs, snap_id);
		printf("\n  N10[%d]: after failed delete: snapshot in tree=%p open_ref=%d\n", i, (void *)snap,
		       snap ? snap->open_ref : -1);
		CU_ASSERT(snap == NULL);
		CU_ASSERT(spdk_bs_free_cluster_count(bs) == free_before);
		CU_ASSERT(ut_md_pages_used(bs) == md_before);

		spdk_bs_open_blob(bs, id, blob_op_with_handle_complete, NULL);
		poll_threads();
		SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
		blob = g_blob;
		ut_check_parent(blob, snap_id);
		channel = spdk_bs_alloc_io_channel(bs);
		ut_read_unit_is(blob, channel, 1, 0xAB);
		ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);

		/* Retry, clone open this time. */
		spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		ut_check_parent(blob, parent_id);
		ut_read_unit_is(blob, channel, 1, 0xAB);
		ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);
		spdk_bs_free_io_channel(channel);
		poll_threads();
		spdk_blob_close(blob, blob_op_complete, NULL);
		poll_threads();
		ut_bs_reload(&bs, NULL);
		spdk_bs_open_blob(bs, id, blob_op_with_handle_complete, NULL);
		poll_threads();
		SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
		blob = g_blob;
		ut_check_parent(blob, parent_id);
		channel = spdk_bs_alloc_io_channel(bs);
		ut_read_unit_is(blob, channel, 1, 0xAB);
		ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);
		spdk_bs_free_io_channel(channel);
		poll_threads();
		ut_blob_close_and_delete(bs, blob);
		if (with_parent) {
			spdk_bs_open_blob(bs, parent_id, blob_op_with_handle_complete, NULL);
			poll_threads();
			SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
			ut_blob_close_and_delete(bs, g_blob);
		}
	}
}

/* N11: the snapshot's open_ref after a failed delete with the clone open: the
 * clone's back_bs_dev holds one reference, nothing else. */
static void
rvx_delete_snapshot_failed_refs(void)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob, *snap;
	struct spdk_io_channel *channel;
	spdk_blob_id id, snap_id;
	uint64_t cluster_io = spdk_bs_get_cluster_size(bs) / spdk_bs_get_io_unit_size(bs);

	channel = spdk_bs_alloc_io_channel(bs);
	ut_spdk_blob_opts_init(&opts);
	opts.thin_provision = true;
	opts.num_clusters = 4;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	ut_write_unit(blob, channel, cluster_io + 1, 0xCD);
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	snap_id = g_blobid;
	snap = blob_lookup(bs, snap_id);
	SPDK_CU_ASSERT_FATAL(snap != NULL);
	CU_ASSERT(snap->open_ref == 1);

	ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
	spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
	poll_threads();
	ut_release_held_io(bs, true);
	poll_threads();
	CU_ASSERT(g_bserrno == -EIO);
	CU_ASSERT(blob_lookup(bs, snap_id) == snap);
	CU_ASSERT(snap->open_ref == 1);
	CU_ASSERT(snap->md_ro == true && snap->data_ro == true);
	CU_ASSERT(snap->locked_operation_in_progress == false);
	CU_ASSERT(blob->locked_operation_in_progress == false);
	CU_ASSERT(blob->frozen_refcnt == 0);
	CU_ASSERT(blob->open_ref == 1);
	CU_ASSERT(blob->state == SPDK_BLOB_STATE_CLEAN);
	CU_ASSERT(snap->state == SPDK_BLOB_STATE_CLEAN);
	printf("\n  N11: snap open_ref=%d md_ro=%d clone state=%d snap state=%d\n", snap->open_ref,
	       snap->md_ro, blob->state, snap->state);

	/* The same after a failed snapshot create. */
	ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	ut_release_held_io(bs, true);
	poll_threads();
	CU_ASSERT(g_bserrno == -EIO);
	CU_ASSERT(blob_lookup(bs, g_blobid) == NULL);
	CU_ASSERT(snap->open_ref == 1);
	CU_ASSERT(blob->locked_operation_in_progress == false);
	CU_ASSERT(blob->frozen_refcnt == 0);
	CU_ASSERT(blob->open_ref == 1);
	printf("  N11: after failed snapshot: clone state=%d (dirty=%d) parent=0x%" PRIx64 "\n",
	       blob->state, blob->state == SPDK_BLOB_STATE_DIRTY, blob->parent_id);

	spdk_bs_free_io_channel(channel);
	poll_threads();
	ut_blob_close_and_delete(bs, blob);
	ut_blob_close_and_delete(bs, snap);
}

/* N1: esnap: failed snapshot then snapshot again; failed delete then delete
 * again; no reload in between. */
static void
rvx_esnap_retry_after_revert(void)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_bs_opts bs_opts;
	struct spdk_blob_opts opts;
	struct ut_esnap_opts esnap_opts;
	struct spdk_blob *blob;
	struct spdk_io_channel *channel;
	spdk_blob_id id, snap_id;
	uint32_t io_unit = spdk_bs_get_io_unit_size(bs);
	uint64_t cluster_io = spdk_bs_get_cluster_size(bs) / io_unit;

	ut_spdk_blob_opts_init(&opts);
	ut_esnap_opts_init(io_unit, 4 * cluster_io, __func__, NULL, &esnap_opts);
	opts.esnap_id = &esnap_opts;
	opts.esnap_id_len = sizeof(esnap_opts);
	opts.num_clusters = 4;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	channel = spdk_bs_alloc_io_channel(bs);
	SPDK_CU_ASSERT_FATAL(channel != NULL);
	ut_write_unit(blob, channel, 1, 0xAB);
	ut_read_unit_is_esnap(blob, channel, cluster_io + 1);

	ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_held_io.held);
	ut_release_held_io(bs, true);
	poll_threads();
	CU_ASSERT(g_bserrno == -EIO);
	UT_ASSERT_IS_ESNAP_CLONE(blob, &esnap_opts, sizeof(esnap_opts));
	ut_read_unit_is_esnap(blob, channel, cluster_io + 1);
	ut_read_unit_is(blob, channel, 1, 0xAB);

	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
	snap_id = g_blobid;
	ut_check_parent(blob, snap_id);
	ut_read_unit_is_esnap(blob, channel, cluster_io + 1);
	ut_read_unit_is(blob, channel, 1, 0xAB);
	ut_write_unit(blob, channel, 2 * cluster_io + 1, 0xEF);

	ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
	spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_held_io.held);
	ut_release_held_io(bs, true);
	poll_threads();
	CU_ASSERT(g_bserrno == -EIO);
	ut_check_parent(blob, snap_id);
	ut_read_unit_is_esnap(blob, channel, cluster_io + 1);
	ut_read_unit_is(blob, channel, 1, 0xAB);

	spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
	UT_ASSERT_IS_ESNAP_CLONE(blob, &esnap_opts, sizeof(esnap_opts));
	ut_read_unit_is_esnap(blob, channel, cluster_io + 1);
	ut_read_unit_is(blob, channel, 1, 0xAB);
	ut_read_unit_is(blob, channel, 2 * cluster_io + 1, 0xEF);

	spdk_bs_free_io_channel(channel);
	poll_threads();
	spdk_blob_close(blob, blob_op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
	spdk_bs_opts_init(&bs_opts, sizeof(bs_opts));
	bs_opts.esnap_bs_dev_create = ut_esnap_create;
	ut_bs_dirty_load(&bs, &bs_opts);
	spdk_bs_open_blob(bs, id, blob_op_with_handle_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
	blob = g_blob;
	UT_ASSERT_IS_ESNAP_CLONE(blob, &esnap_opts, sizeof(esnap_opts));
	channel = spdk_bs_alloc_io_channel(bs);
	ut_read_unit_is_esnap(blob, channel, cluster_io + 1);
	ut_read_unit_is(blob, channel, 1, 0xAB);
	ut_read_unit_is(blob, channel, 2 * cluster_io + 1, 0xEF);
	spdk_bs_free_io_channel(channel);
	poll_threads();
	ut_blob_close_and_delete(bs, blob);
}

