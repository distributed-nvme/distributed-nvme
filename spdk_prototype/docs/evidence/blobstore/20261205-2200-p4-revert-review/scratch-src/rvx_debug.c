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

