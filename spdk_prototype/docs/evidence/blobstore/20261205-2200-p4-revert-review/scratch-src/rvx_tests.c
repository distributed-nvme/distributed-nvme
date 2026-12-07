/* ===== REVIEW SCRATCH (rvx) ===== */

/* The id the next spdk_bs_create_blob will get. */
static spdk_blob_id
rvx_next_blobid(struct spdk_blob_store *bs)
{
	return bs_page_to_blobid(spdk_bit_array_find_first_clear(bs->used_md_pages, 0));
}

/* Let the next write to lba through, hold the one after it and fail it. */
static void
rvx_fail_second_write(struct spdk_blob_store *bs, uint64_t lba)
{
	SPDK_CU_ASSERT_FATAL(g_held_io.held);
	ut_release_held_io(bs, false);
	ut_hold_io(bs, false, lba);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_held_io.held);
	ut_release_held_io(bs, true);
	poll_threads();
}

/* S1: snapshot of a thin clone, the new snapshot's md sync fails
 * (bs_snapshot_newblob_sync_cpl error path). */
static void
rvx_snapshot_newblob_sync_fails_clone(void)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob;
	struct spdk_io_channel *channel;
	spdk_blob_id id, parent_id, next_id;
	uint64_t cluster_io = spdk_bs_get_cluster_size(bs) / spdk_bs_get_io_unit_size(bs);
	uint64_t lba;

	channel = spdk_bs_alloc_io_channel(bs);
	SPDK_CU_ASSERT_FATAL(channel != NULL);
	ut_spdk_blob_opts_init(&opts);
	opts.thin_provision = true;
	opts.num_clusters = 4;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	ut_write_unit(blob, channel, cluster_io + 1, 0xCD);
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
	parent_id = g_blobid;

	next_id = rvx_next_blobid(bs);
	lba = bs_md_page_to_lba(bs, bs_blobid_to_page(next_id));
	ut_hold_io(bs, false, lba);
	g_bserrno = 1;
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	rvx_fail_second_write(bs, lba);
	CU_ASSERT(g_bserrno == -EIO);
	CU_ASSERT(g_blobid == next_id);
	printf("\n  S1: after failed snapshot: parent_id=0x%" PRIx64 " (want 0x%" PRIx64 ") back_bs_dev=%p\n",
	       blob->parent_id, parent_id, (void *)blob->back_bs_dev);
	ut_check_parent(blob, parent_id);
	/* Read through the parent: back_bs_dev */
	ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);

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
	ut_check_parent(blob, parent_id);
	channel = spdk_bs_alloc_io_channel(bs);
	ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);
	spdk_bs_free_io_channel(channel);
	poll_threads();
	ut_blob_close_and_delete(bs, blob);
	spdk_bs_open_blob(bs, parent_id, blob_op_with_handle_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
	ut_blob_close_and_delete(bs, g_blob);
}

/* S2: deleting a snapshot rewrites in place an extent page that the clone and
 * the snapshot both have; that write fails. */
static void
rvx_delete_snapshot_inplace_ep_write_fails(void)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob;
	struct spdk_io_channel *channel;
	spdk_blob_id id, snap_id;
	uint64_t cluster_io = spdk_bs_get_cluster_size(bs) / spdk_bs_get_io_unit_size(bs);
	uint64_t lba;
	int rc;

	if (!g_use_extent_table) {
		return;
	}
	channel = spdk_bs_alloc_io_channel(bs);
	SPDK_CU_ASSERT_FATAL(channel != NULL);
	ut_spdk_blob_opts_init(&opts);
	opts.thin_provision = true;
	opts.num_clusters = 4;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	ut_write_unit(blob, channel, cluster_io + 1, 0xCD);	/* cluster 1 -> snapshot */
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
	snap_id = g_blobid;
	ut_write_unit(blob, channel, 1, 0xAB);			/* cluster 0 -> clone, same EP */
	SPDK_CU_ASSERT_FATAL(blob->active.extent_pages[0] != 0);
	lba = bs_md_page_to_lba(bs, blob->active.extent_pages[0]);

	ut_hold_io(bs, false, lba);
	g_bserrno = 1;
	spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_held_io.held);
	ut_release_held_io(bs, true);
	poll_threads();
	rc = g_bserrno;
	printf("\n  S2: delete with failed in-place extent page write returned %d\n", rc);
	printf("  S2: clone maps cluster 1 in memory=%d, on disk=%d\n",
	       blob->active.clusters[1] != 0, ut_cluster_mapped_on_disk(blob, 1));
	ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);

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
	channel = spdk_bs_alloc_io_channel(bs);
	spdk_bs_open_blob(bs, snap_id, blob_op_with_handle_complete, NULL);
	poll_threads();
	printf("  S2: after reload: snapshot open rc=%d, clone parent=0x%" PRIx64 " maps cluster 1=%d\n",
	       g_bserrno, blob->parent_id, blob->active.clusters[1] != 0);
	if (g_bserrno == 0) {
		spdk_blob_close(g_blob, blob_op_complete, NULL);
		poll_threads();
	}
	/* The snapshot's data, which the clone read through it, must still be there. */
	ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);
	ut_read_unit_is(blob, channel, 1, 0xAB);
	spdk_bs_free_io_channel(channel);
	poll_threads();
	ut_blob_close_and_delete(bs, blob);
}

/* S3: creating a clone fails at the write of its root page. */
static void
rvx_clone_create_fails(void)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob;
	spdk_blob_id id, snap_id, next_id;

	ut_spdk_blob_opts_init(&opts);
	opts.thin_provision = true;
	opts.num_clusters = 4;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
	snap_id = g_blobid;

	next_id = rvx_next_blobid(bs);
	ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(next_id)));
	g_bserrno = 1;
	spdk_bs_create_clone(bs, snap_id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_held_io.held);
	printf("\n  S3: releasing the clone's failed root write\n");
	fflush(stdout);
	ut_release_held_io(bs, true);
	poll_threads();
	printf("  S3: clone create returned %d\n", g_bserrno);
	CU_ASSERT(g_bserrno == -EIO);

	ut_blob_close_and_delete(bs, blob);
	spdk_bs_open_blob(bs, snap_id, blob_op_with_handle_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
	ut_blob_close_and_delete(bs, g_blob);
}

/* S4: deleting a snapshot that has a parent snapshot; the clone's sync
 * succeeds, the snapshot's last sync fails. */
static void
rvx_delete_snapshot_last_sync_fails(void)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob;
	struct spdk_io_channel *channel;
	spdk_blob_id id, parent_id, snap_id, ids[4];
	size_t count;
	uint64_t cluster_io = spdk_bs_get_cluster_size(bs) / spdk_bs_get_io_unit_size(bs);
	uint64_t lba;

	channel = spdk_bs_alloc_io_channel(bs);
	SPDK_CU_ASSERT_FATAL(channel != NULL);
	ut_spdk_blob_opts_init(&opts);
	opts.thin_provision = true;
	opts.num_clusters = 4;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	ut_write_unit(blob, channel, 1, 0xAB);
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	parent_id = g_blobid;
	ut_write_unit(blob, channel, cluster_io + 1, 0xCD);
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	snap_id = g_blobid;

	/* The snapshot's root page: 1st write is the PENDING_REMOVAL sync, 2nd its last sync. */
	lba = bs_md_page_to_lba(bs, bs_blobid_to_page(snap_id));
	ut_hold_io(bs, false, lba);
	g_bserrno = 1;
	spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
	poll_threads();
	rvx_fail_second_write(bs, lba);
	printf("\n  S4: delete returned %d\n", g_bserrno);
	CU_ASSERT(g_bserrno == -EIO);
	count = SPDK_COUNTOF(ids);
	CU_ASSERT(spdk_blob_get_clones(bs, parent_id, ids, &count) == 0);
	printf("  S4: clone parent_id=0x%" PRIx64 " (parent 0x%" PRIx64 ", snap 0x%" PRIx64 "); "
	       "clones of parent: %zu first=0x%" PRIx64 "\n", blob->parent_id, parent_id, snap_id,
	       count, count ? ids[0] : 0);
	count = SPDK_COUNTOF(ids);
	CU_ASSERT(spdk_blob_get_clones(bs, snap_id, ids, &count) == 0);
	printf("  S4: clones of snap: %zu\n", count);
	/* The blob list must agree with the clone's parent (whichever it is). */
	ut_check_parent(blob, blob->parent_id);
	ut_read_unit_is(blob, channel, 1, 0xAB);
	ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);

	spdk_bs_free_io_channel(channel);
	poll_threads();
	/* Deleting the clone looks it up in its parent's clone list. */
	printf("  S4: deleting the clone\n");
	fflush(stdout);
	ut_blob_close_and_delete(bs, blob);
	printf("  S4: clone deleted\n");
}

/* S5: a failed snapshot delete (clone sync), then the same delete again without
 * a reload, then a failed snapshot create (origblob sync) and again. */
static void
rvx_retry_after_revert(void)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob;
	struct spdk_io_channel *channel;
	spdk_blob_id id, parent_id, snap_id;
	uint64_t cluster_io = spdk_bs_get_cluster_size(bs) / spdk_bs_get_io_unit_size(bs);
	uint64_t free_before, md_before;
	int i;

	for (i = 0; i < 2; i++) {
		bool with_parent = i == 1;

		channel = spdk_bs_alloc_io_channel(bs);
		SPDK_CU_ASSERT_FATAL(channel != NULL);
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
		ut_write_unit(blob, channel, 2 * cluster_io + 1, 0xEF);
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
		ut_check_parent(blob, snap_id);
		CU_ASSERT(spdk_bs_free_cluster_count(bs) == free_before);
		CU_ASSERT(ut_md_pages_used(bs) == md_before);

		/* Again, without reload: succeeds. */
		spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		ut_check_parent(blob, parent_id);
		ut_check_cluster_map(blob);
		ut_read_unit_is(blob, channel, 1, 0xAB);
		ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);
		ut_read_unit_is(blob, channel, 2 * cluster_io + 1, 0xEF);
		CU_ASSERT(spdk_bs_free_cluster_count(bs) == free_before);

		/* A failed snapshot, then again. */
		free_before = spdk_bs_free_cluster_count(bs);
		ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
		g_bserrno = 1;
		spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
		poll_threads();
		SPDK_CU_ASSERT_FATAL(g_held_io.held);
		ut_release_held_io(bs, true);
		poll_threads();
		CU_ASSERT(g_bserrno == -EIO);
		ut_check_parent(blob, parent_id);
		spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		snap_id = g_blobid;
		ut_check_parent(blob, snap_id);
		ut_read_unit_is(blob, channel, 1, 0xAB);
		ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);
		ut_read_unit_is(blob, channel, 2 * cluster_io + 1, 0xEF);
		CU_ASSERT(spdk_bs_free_cluster_count(bs) == free_before);

		spdk_bs_free_io_channel(channel);
		poll_threads();
		spdk_blob_close(blob, blob_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		ut_bs_dirty_load(&bs, NULL);
		spdk_bs_open_blob(bs, id, blob_op_with_handle_complete, NULL);
		poll_threads();
		SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
		blob = g_blob;
		ut_check_parent(blob, snap_id);
		channel = spdk_bs_alloc_io_channel(bs);
		ut_read_unit_is(blob, channel, 1, 0xAB);
		ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);
		ut_read_unit_is(blob, channel, 2 * cluster_io + 1, 0xEF);
		CU_ASSERT(spdk_bs_free_cluster_count(bs) == free_before);
		spdk_bs_free_io_channel(channel);
		poll_threads();
		ut_blob_close_and_delete(bs, blob);
		spdk_bs_open_blob(bs, snap_id, blob_op_with_handle_complete, NULL);
		poll_threads();
		SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
		ut_blob_close_and_delete(bs, g_blob);
		if (with_parent) {
			spdk_bs_open_blob(bs, parent_id, blob_op_with_handle_complete, NULL);
			poll_threads();
			SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
			ut_blob_close_and_delete(bs, g_blob);
		}
	}
}

/* S7: snapshot delete: the clone's sync fails and the sync of the reverted
 * clone fails too. */
static void
rvx_delete_snapshot_double_failure(void)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob, *snap;
	struct spdk_io_channel *channel;
	spdk_blob_id id, snap_id;
	uint64_t cluster_io = spdk_bs_get_cluster_size(bs) / spdk_bs_get_io_unit_size(bs);
	uint64_t lba;
	const void *value;
	size_t len;

	channel = spdk_bs_alloc_io_channel(bs);
	SPDK_CU_ASSERT_FATAL(channel != NULL);
	ut_spdk_blob_opts_init(&opts);
	opts.thin_provision = true;
	opts.num_clusters = 4;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	ut_write_unit(blob, channel, cluster_io + 1, 0xCD);
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	snap_id = g_blobid;

	lba = bs_md_page_to_lba(bs, bs_blobid_to_page(id));
	ut_hold_io(bs, false, lba);
	g_bserrno = 1;
	spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_held_io.held);
	ut_release_held_io(bs, true);
	ut_hold_io(bs, false, lba);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_held_io.held);
	ut_release_held_io(bs, true);
	poll_threads();
	CU_ASSERT(g_bserrno == -EIO);
	ut_check_parent(blob, snap_id);
	ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);
	ut_write_unit(blob, channel, 2 * cluster_io + 1, 0xEF);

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
	ut_check_parent(blob, snap_id);
	spdk_bs_open_blob(bs, snap_id, blob_op_with_handle_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
	snap = g_blob;
	CU_ASSERT(blob_get_xattr_value(snap, SNAPSHOT_PENDING_REMOVAL, &value, &len, true) == -ENOENT);
	ut_check_no_shared_clusters(blob, snap);
	channel = spdk_bs_alloc_io_channel(bs);
	ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);
	ut_read_unit_is(blob, channel, 2 * cluster_io + 1, 0xEF);
	spdk_bs_free_io_channel(channel);
	poll_threads();
	ut_blob_close_and_delete(bs, snap);
	ut_blob_close_and_delete(bs, blob);
}
/* ===== END REVIEW SCRATCH ===== */

