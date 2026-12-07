static struct spdk_bs_dev_cb_args g_landed_fail_cb_args;
static void
held_io_landed_fail_cb(struct spdk_io_channel *channel, void *cb_arg, int bserrno)
{
	struct spdk_bs_dev_cb_args *cb_args = cb_arg;

	CU_ASSERT(bserrno == 0);
	cb_args->cb_fn(cb_args->channel, cb_args->cb_arg, -EIO);
}

static void
ut_write_unit(struct spdk_blob *blob, struct spdk_io_channel *channel, uint64_t unit, uint8_t val)
{
	uint8_t buf[BLOCKLEN];

	memset(buf, val, sizeof(buf));
	g_bserrno = 1;
	spdk_blob_io_write(blob, channel, buf, unit, 1, blob_op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
}

static void
ut_check_parent(struct spdk_blob *blob, spdk_blob_id parent_id)
{
	spdk_blob_id ids[8], value_id;
	size_t count = SPDK_COUNTOF(ids), len, i;
	const void *value;
	bool found = false;
	int rc;

	CU_ASSERT(blob->parent_id == parent_id);
	rc = blob_get_xattr_value(blob, BLOB_SNAPSHOT, &value, &len, true);
	if (parent_id == SPDK_BLOBID_INVALID || parent_id == SPDK_BLOBID_EXTERNAL_SNAPSHOT) {
		CU_ASSERT(rc == -ENOENT);
		return;
	}
	CU_ASSERT(rc == 0 && len == sizeof(value_id));
	if (rc == 0 && len == sizeof(value_id)) {
		memcpy(&value_id, value, sizeof(value_id));
		CU_ASSERT(value_id == parent_id);
	}
	CU_ASSERT(spdk_blob_get_clones(blob->bs, parent_id, ids, &count) == 0);
	for (i = 0; i < count; i++) {
		found = found || ids[i] == blob->id;
	}
	CU_ASSERT(found);
}

static void
ut_check_no_shared_clusters(struct spdk_blob *a, struct spdk_blob *b)
{
	uint64_t i, j;

	for (i = 0; i < a->active.num_clusters; i++) {
		for (j = 0; a->active.clusters[i] != 0 && j < b->active.num_clusters; j++) {
			CU_ASSERT(a->active.clusters[i] != b->active.clusters[j]);
		}
	}
	for (i = 0; i < a->active.num_extent_pages; i++) {
		for (j = 0; a->active.extent_pages[i] != 0 && j < b->active.num_extent_pages; j++) {
			CU_ASSERT(a->active.extent_pages[i] != b->active.extent_pages[j]);
		}
	}
}

static uint64_t
ut_md_pages_used(struct spdk_blob_store *bs)
{
	return spdk_bit_array_count_set(bs->used_md_pages);
}

static void
ut_release_held_write_landed_fail(struct spdk_blob_store *bs)
{
	SPDK_CU_ASSERT_FATAL(g_held_io.held && g_held_io.kind == HELD_WRITE);
	bs->dev->write = g_held_io_dev_fns.write;
	g_held_io.held = false;
	g_landed_fail_cb_args.cb_fn = held_io_landed_fail_cb;
	g_landed_fail_cb_args.channel = g_held_io.cb_args->channel;
	g_landed_fail_cb_args.cb_arg = g_held_io.cb_args;
	g_held_io_dev_fns.write(g_held_io.dev, g_held_io.channel, g_held_io.payload, g_held_io.lba,
				g_held_io.lba_count, &g_landed_fail_cb_args);
}

static void
ut_read_unit_is_esnap(struct spdk_blob *blob, struct spdk_io_channel *channel, uint64_t unit)
{
	uint32_t io_unit = spdk_bs_get_io_unit_size(blob->bs);
	uint8_t buf[BLOCKLEN];

	SPDK_CU_ASSERT_FATAL(io_unit <= sizeof(buf));
	memset(buf, 0x5C, sizeof(buf));
	g_bserrno = 1;
	spdk_blob_io_read(blob, channel, buf, unit, 1, blob_op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
	/* The test's esnap device fills each block with its lba, and blob id 0. */
	CU_ASSERT(ut_esnap_content_is_correct(buf, io_unit, 0, unit * io_unit, io_unit));
}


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

static void
rvx_dump_bs(struct spdk_blob_store *bs, const char *tag)
{
	uint64_t i, n = spdk_bit_array_capacity(bs->used_md_pages);
	struct spdk_blob *b;

	printf("  [%s] free=%" PRIu64 " used clusters:", tag, spdk_bs_free_cluster_count(bs));
	for (i = 0; i < bs->total_clusters; i++) {
		if (spdk_bit_pool_is_allocated(bs->used_clusters, i)) {
			printf(" %" PRIu64, i);
		}
	}
	printf("\n");
	for (i = 0; i < n; i++) {
		if (!spdk_bit_array_get(bs->used_blobids, i)) {
			continue;
		}
		spdk_bs_open_blob(bs, bs_page_to_blobid(i), blob_op_with_handle_complete, NULL);
		poll_threads();
		if (g_bserrno != 0) {
			printf("    blob page %" PRIu64 ": open rc=%d\n", i, g_bserrno);
			continue;
		}
		b = g_blob;
		printf("    blob 0x%" PRIx64 " parent=0x%" PRIx64 " thin=%d clusters:", b->id, b->parent_id,
		       spdk_blob_is_thin_provisioned(b));
		for (uint64_t c = 0; c < b->active.num_clusters; c++) {
			printf(" %" PRIu64, b->active.clusters[c] ? bs_lba_to_cluster(bs, b->active.clusters[c]) : 0);
		}
		printf("\n");
		spdk_blob_close(b, blob_op_complete, NULL);
		poll_threads();
	}
}

/* S5 debug: phase by phase with dirty loads. phase = 0: failed delete + retry; 1: failed snapshot + retry */
static void
rvx_retry_debug_phase(int phase)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob;
	struct spdk_io_channel *channel;
	spdk_blob_id id, snap_id;
	uint64_t cluster_io = spdk_bs_get_cluster_size(bs) / spdk_bs_get_io_unit_size(bs);

	channel = spdk_bs_alloc_io_channel(bs);
	ut_spdk_blob_opts_init(&opts);
	opts.thin_provision = true;
	opts.num_clusters = 4;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	ut_write_unit(blob, channel, 1, 0xAB);
	ut_write_unit(blob, channel, cluster_io + 1, 0xCD);
	if (phase == 0) {
		spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
		poll_threads();
		snap_id = g_blobid;
		ut_write_unit(blob, channel, 2 * cluster_io + 1, 0xEF);
		rvx_dump_bs(bs, "setup");
		ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
		spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
		poll_threads();
		ut_release_held_io(bs, true);
		poll_threads();
		CU_ASSERT(g_bserrno == -EIO);
		rvx_dump_bs(bs, "after failed delete");
		spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		rvx_dump_bs(bs, "after retried delete");
	} else {
		rvx_dump_bs(bs, "setup");
		ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
		spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
		poll_threads();
		ut_release_held_io(bs, true);
		poll_threads();
		CU_ASSERT(g_bserrno == -EIO);
		rvx_dump_bs(bs, "after failed snapshot");
		spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		rvx_dump_bs(bs, "after retried snapshot");
	}
	spdk_bs_free_io_channel(channel);
	poll_threads();
	spdk_blob_close(blob, blob_op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
	ut_bs_dirty_load(&bs, NULL);
	rvx_dump_bs(bs, "after dirty load");
}

static void
rvx_retry_debug(void)
{
	printf("\n PHASE delete\n");
	rvx_retry_debug_phase(0);
}

static void
rvx_retry_debug2(void)
{
	printf("\n PHASE snapshot\n");
	rvx_retry_debug_phase(1);
}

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

/* N1 bisect: mode bit 0: failed snapshot first; bit 1: failed delete first; bit 2: clean reload instead of dirty */
static void
rvx_esnap_bisect(int mode)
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
	struct spdk_bs_dev *dev;

	ut_spdk_blob_opts_init(&opts);
	ut_esnap_opts_init(io_unit, 4 * cluster_io, __func__, NULL, &esnap_opts);
	opts.esnap_id = &esnap_opts;
	opts.esnap_id_len = sizeof(esnap_opts);
	opts.num_clusters = 4;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	channel = spdk_bs_alloc_io_channel(bs);
	ut_write_unit(blob, channel, 1, 0xAB);
	if (mode & 1) {
		ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
		spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
		poll_threads();
		ut_release_held_io(bs, true);
		poll_threads();
		CU_ASSERT(g_bserrno == -EIO);
	}
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
	snap_id = g_blobid;
	ut_write_unit(blob, channel, 2 * cluster_io + 1, 0xEF);
	if (mode & 2) {
		ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
		spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
		poll_threads();
		ut_release_held_io(bs, true);
		poll_threads();
		CU_ASSERT(g_bserrno == -EIO);
	}
	spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
	spdk_bs_free_io_channel(channel);
	poll_threads();
	spdk_blob_close(blob, blob_op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_bserrno == 0);
	spdk_bs_opts_init(&bs_opts, sizeof(bs_opts));
	bs_opts.esnap_bs_dev_create = ut_esnap_create;
	if (mode & 4) {
		spdk_bs_unload(bs, bs_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
	} else {
		bs_free(bs);
	}
	dev = init_dev();
	spdk_bs_load(dev, &bs_opts, bs_op_with_handle_complete, NULL);
	poll_threads();
	printf("\n  bisect mode %d: load rc=%d\n", mode, g_bserrno);
	CU_ASSERT(g_bserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_bs != NULL);
	g_bs = bs = g_bs;
	spdk_bs_open_blob(bs, id, blob_op_with_handle_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
	ut_blob_close_and_delete(bs, g_blob);
}
static void
rvx_esnap_bisect0(void)
{
	rvx_esnap_bisect(0);
}
static void
rvx_esnap_bisect1(void)
{
	rvx_esnap_bisect(1);
}
static void
rvx_esnap_bisect2(void)
{
	rvx_esnap_bisect(2);
}
static void
rvx_esnap_bisect3(void)
{
	rvx_esnap_bisect(3);
}
static void
rvx_esnap_bisect4(void)
{
	rvx_esnap_bisect(4);
}
static void
rvx_esnap_bisect5(void)
{
	rvx_esnap_bisect(5);
}

/* L1: a failed snapshot leaves the snapshot (SNAPSHOT_IN_PROGRESS) on disk
 * with origblob's extent pages. mode 0: then origblob is deleted; mode 1: a
 * snapshot succeeds, origblob writes to the same extent page range, the
 * snapshot is deleted. bit 2: clean reload instead of dirty load. */
static void
rvx_leftover_snapshot_ep(int mode)
{
	struct spdk_blob_store *bs = g_bs;
	struct spdk_blob_opts opts;
	struct spdk_blob *blob;
	struct spdk_io_channel *channel;
	spdk_blob_id id, snap_id, left_id;
	uint64_t cluster_io = spdk_bs_get_cluster_size(bs) / spdk_bs_get_io_unit_size(bs);
	struct spdk_bs_dev *dev;
	uint32_t ep;

	if (!g_use_extent_table) {
		return;
	}
	channel = spdk_bs_alloc_io_channel(bs);
	ut_spdk_blob_opts_init(&opts);
	opts.thin_provision = true;
	opts.num_clusters = 4;
	blob = ut_blob_create_and_open(bs, &opts);
	id = spdk_blob_get_id(blob);
	ut_write_unit(blob, channel, 1, 0xAB);
	ep = blob->active.extent_pages[0];

	ut_hold_io(bs, false, bs_md_page_to_lba(bs, bs_blobid_to_page(id)));
	spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(g_held_io.held);
	ut_release_held_io(bs, true);
	poll_threads();
	CU_ASSERT(g_bserrno == -EIO);
	left_id = g_blobid;
	CU_ASSERT(blob->active.extent_pages[0] == ep);

	if ((mode & 3) == 1) {
		spdk_bs_create_snapshot(bs, id, NULL, blob_op_with_id_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		snap_id = g_blobid;
		ut_write_unit(blob, channel, cluster_io + 1, 0xCD);
		CU_ASSERT(blob->active.extent_pages[0] != ep);
		spdk_bs_delete_blob(bs, snap_id, blob_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		ut_read_unit_is(blob, channel, 1, 0xAB);
		spdk_bs_free_io_channel(channel);
		poll_threads();
		spdk_blob_close(blob, blob_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
	} else {
		spdk_bs_free_io_channel(channel);
		poll_threads();
		ut_blob_close_and_delete(bs, blob);
	}
	printf("\n  L1 mode %d: leftover snapshot 0x%" PRIx64 " refers to md page %u; page in use=%d\n",
	       mode, left_id, ep, spdk_bit_array_get(bs->used_md_pages, ep));

	if (mode & 4) {
		spdk_bs_unload(bs, bs_op_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
	} else {
		bs_free(bs);
	}
	dev = init_dev();
	spdk_bs_load(dev, NULL, bs_op_with_handle_complete, NULL);
	poll_threads();
	printf("  L1 mode %d: load rc=%d\n", mode, g_bserrno);
	CU_ASSERT(g_bserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_bs != NULL);
	bs = g_bs;
	spdk_bs_open_blob(bs, left_id, blob_op_with_handle_complete, NULL);
	poll_threads();
	printf("  L1 mode %d: leftover open rc=%d\n", mode, g_bserrno);
	CU_ASSERT(g_bserrno == -ENOENT);
	if (g_bserrno == 0) {
		spdk_blob_close(g_blob, blob_op_complete, NULL);
		poll_threads();
	}
	if ((mode & 3) == 1) {
		spdk_bs_open_blob(bs, id, blob_op_with_handle_complete, NULL);
		poll_threads();
		SPDK_CU_ASSERT_FATAL(g_bserrno == 0 && g_blob != NULL);
		blob = g_blob;
		channel = spdk_bs_alloc_io_channel(bs);
		ut_read_unit_is(blob, channel, 1, 0xAB);
		ut_read_unit_is(blob, channel, cluster_io + 1, 0xCD);
		spdk_bs_free_io_channel(channel);
		poll_threads();
		ut_blob_close_and_delete(bs, blob);
	}
}

static void
rvx_leftover_snapshot_ep_delete_dirty(void)
{
	rvx_leftover_snapshot_ep(0);
}

static void
rvx_leftover_snapshot_ep_snapdel_dirty(void)
{
	rvx_leftover_snapshot_ep(1);
}

static void
rvx_leftover_snapshot_ep_delete_clean(void)
{
	rvx_leftover_snapshot_ep(4);
}

static void
rvx_leftover_snapshot_ep_snapdel_clean(void)
{
	rvx_leftover_snapshot_ep(5);
}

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

