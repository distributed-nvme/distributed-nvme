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
static void rvx_esnap_bisect0(void) { rvx_esnap_bisect(0); }
static void rvx_esnap_bisect1(void) { rvx_esnap_bisect(1); }
static void rvx_esnap_bisect2(void) { rvx_esnap_bisect(2); }
static void rvx_esnap_bisect3(void) { rvx_esnap_bisect(3); }
static void rvx_esnap_bisect4(void) { rvx_esnap_bisect(4); }
static void rvx_esnap_bisect5(void) { rvx_esnap_bisect(5); }

