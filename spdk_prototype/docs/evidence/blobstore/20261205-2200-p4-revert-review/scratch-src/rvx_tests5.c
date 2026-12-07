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
	if (mode & 8) {
		/* Some md write, then a crash after the clean reload. */
		ut_spdk_blob_opts_init(&opts);
		opts.thin_provision = true;
		spdk_bs_create_blob_ext(bs, &opts, blob_op_with_id_complete, NULL);
		poll_threads();
		CU_ASSERT(g_bserrno == 0);
		printf("  L1 mode %d: bs clean flag before the crash=%d\n", mode, bs->clean);
		bs_free(bs);
		dev = init_dev();
		spdk_bs_load(dev, NULL, bs_op_with_handle_complete, NULL);
		poll_threads();
		printf("  L1 mode %d: dirty load after the clean reload rc=%d\n", mode, g_bserrno);
		CU_ASSERT(g_bserrno == 0);
		SPDK_CU_ASSERT_FATAL(g_bs != NULL);
		bs = g_bs;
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

static void
rvx_leftover_snapshot_ep_delete_clean_then_crash(void)
{
	rvx_leftover_snapshot_ep(12);
}

