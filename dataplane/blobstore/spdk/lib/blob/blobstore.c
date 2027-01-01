/*   SPDX-License-Identifier: BSD-3-Clause
 *   Copyright (C) 2017 Intel Corporation.
 *   All rights reserved.
 *   Copyright (c) 2021-2023 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 */

#include "spdk/stdinc.h"

#include "spdk/blob.h"
#include "spdk/crc32.h"
#include "spdk/env.h"
#include "spdk/queue.h"
#include "spdk/thread.h"
#include "spdk/bit_array.h"
#include "spdk/bit_pool.h"
#include "spdk/likely.h"
#include "spdk/util.h"
#include "spdk/string.h"
#include "spdk/trace.h"

#include "spdk_internal/assert.h"
#include "spdk_internal/trace_defs.h"
#include "spdk/log.h"

#include "blobstore.h"

#define BLOB_CRC32C_INITIAL    0xffffffffUL

/* What a failed cluster insert keeps claimed because the md on disk may map it
 * (blob_insert_cluster_keep()); the caller's blob_insert_cluster_revert() releases
 * the rest. */
enum blob_insert_keep {
	BLOB_INSERT_KEEP_NONE = 0,
	/* The cluster */
	BLOB_INSERT_KEEP_CLUSTER,
	/* The cluster and the new extent page that maps it */
	BLOB_INSERT_KEEP_CLUSTER_AND_EP,
};

static int bs_register_md_thread(struct spdk_blob_store *bs);
static int bs_unregister_md_thread(struct spdk_blob_store *bs);
static void blob_close_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno);
static void blob_insert_cluster_on_md_thread(struct spdk_blob *blob, uint32_t cluster_num,
		uint64_t cluster, uint32_t extent, struct spdk_blob_md_page *page,
		enum blob_insert_keep *keep, spdk_blob_op_complete cb_fn, void *cb_arg);
static void blob_free_cluster_on_md_thread(struct spdk_blob *blob, uint32_t cluster_num,
		uint32_t extent_page, struct spdk_blob_md_page *page, spdk_blob_op_complete cb_fn, void *cb_arg);

static int blob_set_xattr(struct spdk_blob *blob, const char *name, const void *value,
			  uint16_t value_len, bool internal);
static int blob_get_xattr_value(struct spdk_blob *blob, const char *name,
				const void **value, size_t *value_len, bool internal);
static int blob_remove_xattr(struct spdk_blob *blob, const char *name, bool internal);

static void blob_write_extent_page_with(struct spdk_blob *blob, uint32_t extent,
					uint64_t cluster_num, uint64_t add_lba,
					struct spdk_blob_md_page *page, bool *submitted,
					spdk_blob_op_complete cb_fn, void *cb_arg);
static void blob_write_extent_page(struct spdk_blob *blob, uint32_t extent, uint64_t cluster_num,
				   struct spdk_blob_md_page *page, spdk_blob_op_complete cb_fn, void *cb_arg);
static void blob_freeze_io(struct spdk_blob *blob, spdk_blob_op_complete cb_fn, void *cb_arg);
static bool bs_channel_freeing(struct spdk_bs_channel *ch, struct spdk_blob *blob);

static void bs_shallow_copy_cluster_find_next(void *cb_arg);

/*
 * External snapshots require a channel per thread per esnap bdev.  The tree
 * is populated lazily as blob IOs are handled by the back_bs_dev. When this
 * channel is destroyed, all the channels in the tree are destroyed.
 */

struct blob_esnap_channel {
	RB_ENTRY(blob_esnap_channel)	node;
	spdk_blob_id			blob_id;
	struct spdk_io_channel		*channel;
	/* The device that made the channel: the channel goes back through its destroy_channel(),
	 * which a device may count channels in (the bdev device frees itself only when its count
	 * and its own reference are gone). */
	struct spdk_bs_dev		*bs_dev;
};

static int blob_esnap_channel_compare(struct blob_esnap_channel *c1, struct blob_esnap_channel *c2);
static void blob_esnap_destroy_bs_dev_channels(struct spdk_blob *blob, bool abort_io,
		spdk_blob_op_with_handle_complete cb_fn, void *cb_arg);
static void blob_esnap_destroy_bs_channel(struct spdk_bs_channel *ch);
static void blob_set_back_bs_dev_frozen(void *_ctx, int bserrno);
RB_GENERATE_STATIC(blob_esnap_channel_tree, blob_esnap_channel, node, blob_esnap_channel_compare)

static inline bool
blob_is_esnap_clone(const struct spdk_blob *blob)
{
	assert(blob != NULL);
	return !!(blob->invalid_flags & SPDK_BLOB_EXTERNAL_SNAPSHOT);
}

static int
blob_id_cmp(struct spdk_blob *blob1, struct spdk_blob *blob2)
{
	assert(blob1 != NULL && blob2 != NULL);
	return (blob1->id < blob2->id ? -1 : blob1->id > blob2->id);
}

RB_GENERATE_STATIC(spdk_blob_tree, spdk_blob, link, blob_id_cmp);

static void
blob_verify_md_op(struct spdk_blob *blob)
{
	assert(blob != NULL);
	assert(spdk_get_thread() == blob->bs->md_thread);
	assert(blob->state != SPDK_BLOB_STATE_LOADING);
}

static struct spdk_blob_list *
bs_get_snapshot_entry(struct spdk_blob_store *bs, spdk_blob_id blobid)
{
	struct spdk_blob_list *snapshot_entry = NULL;

	TAILQ_FOREACH(snapshot_entry, &bs->snapshots, link) {
		if (snapshot_entry->id == blobid) {
			break;
		}
	}

	return snapshot_entry;
}

static void
bs_claim_md_page(struct spdk_blob_store *bs, uint32_t page)
{
	assert(spdk_spin_held(&bs->used_lock));
	assert(page < spdk_bit_array_capacity(bs->used_md_pages));
	assert(spdk_bit_array_get(bs->used_md_pages, page) == false);

	spdk_bit_array_set(bs->used_md_pages, page);
}

static void
bs_release_md_page(struct spdk_blob_store *bs, uint32_t page)
{
	assert(spdk_spin_held(&bs->used_lock));
	assert(page < spdk_bit_array_capacity(bs->used_md_pages));
	assert(spdk_bit_array_get(bs->used_md_pages, page) == true);

	spdk_bit_array_clear(bs->used_md_pages, page);
}

static uint32_t
bs_claim_cluster(struct spdk_blob_store *bs)
{
	uint32_t cluster_num;

	assert(spdk_spin_held(&bs->used_lock));

	cluster_num = spdk_bit_pool_allocate_bit(bs->used_clusters);
	if (cluster_num == UINT32_MAX) {
		return UINT32_MAX;
	}

	SPDK_DEBUGLOG(blob, "Claiming cluster %u\n", cluster_num);
	bs->num_free_clusters--;

	return cluster_num;
}

static void
bs_release_cluster(struct spdk_blob_store *bs, uint32_t cluster_num)
{
	assert(spdk_spin_held(&bs->used_lock));
	assert(cluster_num < spdk_bit_pool_capacity(bs->used_clusters));
	assert(spdk_bit_pool_is_allocated(bs->used_clusters, cluster_num) == true);
	assert(bs->num_free_clusters < bs->total_clusters);

	SPDK_DEBUGLOG(blob, "Releasing cluster %u\n", cluster_num);

	spdk_bit_pool_free_bit(bs->used_clusters, cluster_num);
	bs->num_free_clusters++;
}

static int
blob_insert_cluster(struct spdk_blob *blob, uint32_t cluster_num, uint64_t cluster)
{
	uint64_t *cluster_lba = &blob->active.clusters[cluster_num];

	blob_verify_md_op(blob);

	if (*cluster_lba != 0) {
		return -EEXIST;
	}

	*cluster_lba = bs_cluster_to_lba(blob->bs, cluster);
	blob->active.num_allocated_clusters++;

	return 0;
}

static int
bs_allocate_cluster(struct spdk_blob *blob, uint32_t cluster_num,
		    uint64_t *cluster, uint32_t *lowest_free_md_page, bool update_map)
{
	uint32_t *extent_page = 0;

	assert(spdk_spin_held(&blob->bs->used_lock));

	*cluster = bs_claim_cluster(blob->bs);
	if (*cluster == UINT32_MAX) {
		/* No more free clusters. Cannot satisfy the request */
		return -ENOSPC;
	}

	if (blob->use_extent_table) {
		extent_page = bs_cluster_to_extent_page(blob, cluster_num);
		if (*extent_page == 0) {
			/* Extent page shall never occupy md_page so start the search from 1 */
			if (*lowest_free_md_page == 0) {
				*lowest_free_md_page = 1;
			}
			/* No extent_page is allocated for the cluster */
			*lowest_free_md_page = spdk_bit_array_find_first_clear(blob->bs->used_md_pages,
					       *lowest_free_md_page);
			if (*lowest_free_md_page == UINT32_MAX) {
				/* No more free md pages. Cannot satisfy the request */
				bs_release_cluster(blob->bs, *cluster);
				return -ENOSPC;
			}
			bs_claim_md_page(blob->bs, *lowest_free_md_page);
		}
	}

	SPDK_DEBUGLOG(blob, "Claiming cluster %" PRIu64 " for blob 0x%" PRIx64 "\n", *cluster,
		      blob->id);

	if (update_map) {
		blob_insert_cluster(blob, cluster_num, *cluster);
		if (blob->use_extent_table && *extent_page == 0) {
			*extent_page = *lowest_free_md_page;
		}
	}

	return 0;
}

static void
blob_xattrs_init(struct spdk_blob_xattr_opts *xattrs)
{
	xattrs->count = 0;
	xattrs->names = NULL;
	xattrs->ctx = NULL;
	xattrs->get_value = NULL;
}

void
spdk_blob_opts_init(struct spdk_blob_opts *opts, size_t opts_size)
{
	if (!opts) {
		SPDK_ERRLOG("opts should not be NULL\n");
		return;
	}

	if (!opts_size) {
		SPDK_ERRLOG("opts_size should not be zero value\n");
		return;
	}

	memset(opts, 0, opts_size);
	opts->opts_size = opts_size;

#define FIELD_OK(field) \
        offsetof(struct spdk_blob_opts, field) + sizeof(opts->field) <= opts_size

#define SET_FIELD(field, value) \
        if (FIELD_OK(field)) { \
                opts->field = value; \
        } \

	SET_FIELD(num_clusters, 0);
	SET_FIELD(thin_provision, false);
	SET_FIELD(clear_method, BLOB_CLEAR_WITH_DEFAULT);

	if (FIELD_OK(xattrs)) {
		blob_xattrs_init(&opts->xattrs);
	}

	SET_FIELD(use_extent_table, true);

#undef FIELD_OK
#undef SET_FIELD
}

void
spdk_blob_open_opts_init(struct spdk_blob_open_opts *opts, size_t opts_size)
{
	if (!opts) {
		SPDK_ERRLOG("opts should not be NULL\n");
		return;
	}

	if (!opts_size) {
		SPDK_ERRLOG("opts_size should not be zero value\n");
		return;
	}

	memset(opts, 0, opts_size);
	opts->opts_size = opts_size;

#define FIELD_OK(field) \
        offsetof(struct spdk_blob_open_opts, field) + sizeof(opts->field) <= opts_size

#define SET_FIELD(field, value) \
        if (FIELD_OK(field)) { \
                opts->field = value; \
        } \

	SET_FIELD(clear_method, BLOB_CLEAR_WITH_DEFAULT);

#undef FIELD_OK
#undef SET_FILED
}

static struct spdk_blob *
blob_alloc(struct spdk_blob_store *bs, spdk_blob_id id)
{
	struct spdk_blob *blob;

	blob = calloc(1, sizeof(*blob));
	if (!blob) {
		return NULL;
	}

	blob->id = id;
	blob->bs = bs;

	blob->parent_id = SPDK_BLOBID_INVALID;

	blob->state = SPDK_BLOB_STATE_DIRTY;
	blob->extent_rle_found = false;
	blob->extent_table_found = false;
	blob->active.num_pages = 1;
	blob->active.pages = calloc(1, sizeof(*blob->active.pages));
	if (!blob->active.pages) {
		free(blob);
		return NULL;
	}

	blob->active.pages[0] = bs_blobid_to_page(id);

	TAILQ_INIT(&blob->xattrs);
	TAILQ_INIT(&blob->xattrs_internal);
	TAILQ_INIT(&blob->pending_persists);
	TAILQ_INIT(&blob->persists_to_complete);
	TAILQ_INIT(&blob->cluster_op_queue);

	return blob;
}

static void
xattrs_free(struct spdk_xattr_tailq *xattrs)
{
	struct spdk_xattr	*xattr, *xattr_tmp;

	TAILQ_FOREACH_SAFE(xattr, xattrs, link, xattr_tmp) {
		TAILQ_REMOVE(xattrs, xattr, link);
		free(xattr->name);
		free(xattr->value);
		free(xattr);
	}
}

static void
xattr_free(struct spdk_xattr *xattr)
{
	free(xattr->name);
	free(xattr->value);
	free(xattr);
}

/*
 * Take internal xattr `name` out of `blob` without freeing it, so that an
 * operation that fails later can put it back without allocating
 * (blob_xattr_internal_attach()). Does not change the blob's state: the caller
 * marks the blob dirty if it is to be persisted without the xattr.
 */
static struct spdk_xattr *
blob_xattr_internal_detach(struct spdk_blob *blob, const char *name)
{
	struct spdk_xattr *xattr;

	TAILQ_FOREACH(xattr, &blob->xattrs_internal, link) {
		if (!strcmp(name, xattr->name)) {
			TAILQ_REMOVE(&blob->xattrs_internal, xattr, link);
			if (TAILQ_EMPTY(&blob->xattrs_internal)) {
				blob->invalid_flags &= ~SPDK_BLOB_INTERNAL_XATTR;
			}
			return xattr;
		}
	}

	return NULL;
}

/* Put a detached internal xattr into `blob`, replacing one of the same name. */
static void
blob_xattr_internal_attach(struct spdk_blob *blob, struct spdk_xattr *xattr)
{
	struct spdk_xattr *old;

	old = blob_xattr_internal_detach(blob, xattr->name);
	if (old != NULL) {
		xattr_free(old);
	}
	TAILQ_INSERT_TAIL(&blob->xattrs_internal, xattr, link);
	blob->invalid_flags |= SPDK_BLOB_INTERNAL_XATTR;
	blob->state = SPDK_BLOB_STATE_DIRTY;
}

static void
blob_unref_back_bs_dev(struct spdk_blob *blob)
{
	blob->back_bs_dev->destroy(blob->back_bs_dev);
	blob->back_bs_dev = NULL;
}

static void
blob_free(struct spdk_blob *blob)
{
	assert(blob != NULL);
	assert(TAILQ_EMPTY(&blob->pending_persists));
	assert(TAILQ_EMPTY(&blob->persists_to_complete));
	assert(TAILQ_EMPTY(&blob->cluster_op_queue));

	free(blob->active.extent_pages);
	free(blob->clean.extent_pages);
	free(blob->active.clusters);
	free(blob->clean.clusters);
	free(blob->active.pages);
	free(blob->clean.pages);

	xattrs_free(&blob->xattrs);
	xattrs_free(&blob->xattrs_internal);

	if (blob->back_bs_dev) {
		blob_unref_back_bs_dev(blob);
	}

	free(blob);
}

static void
blob_back_bs_destroy_esnap_done(void *ctx, struct spdk_blob *blob, int bserrno)
{
	struct spdk_bs_dev	*bs_dev = ctx;

	if (bserrno != 0) {
		/*
		 * This is probably due to a memory allocation failure when creating the
		 * blob_esnap_destroy_ctx before iterating threads.
		 */
		SPDK_ERRLOG("blob 0x%" PRIx64 ": Unable to destroy bs dev channels: error %d\n",
			    blob->id, bserrno);
		assert(false);
	}

	if (bs_dev == NULL) {
		/*
		 * This check exists to make scanbuild happy.
		 *
		 * blob->back_bs_dev for an esnap is NULL during the first iteration of blobs while
		 * the blobstore is being loaded. It could also be NULL if there was an error
		 * opening the esnap device. In each of these cases, no channels could have been
		 * created because back_bs_dev->create_channel() would have led to a NULL pointer
		 * deref.
		 */
		assert(false);
		return;
	}

	SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64 ": calling destroy on back_bs_dev\n", blob->id);
	bs_dev->destroy(bs_dev);
}

static void
blob_back_bs_destroy(struct spdk_blob *blob)
{
	SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64 ": preparing to destroy back_bs_dev\n",
		      blob->id);

	blob_esnap_destroy_bs_dev_channels(blob, false, blob_back_bs_destroy_esnap_done,
					   blob->back_bs_dev);
	blob->back_bs_dev = NULL;
}

struct blob_parent {
	union {
		struct {
			spdk_blob_id id;
			struct spdk_blob *blob;
		} snapshot;

		struct {
			void *id;
			uint32_t id_len;
			struct spdk_bs_dev *back_bs_dev;
		} esnap;
	} u;
};

typedef int (*set_parent_refs_cb)(struct spdk_blob *blob, struct blob_parent *parent);

struct set_bs_dev_ctx {
	struct spdk_blob	*blob;
	struct spdk_bs_dev	*back_bs_dev;

	/*
	 * This callback is used during a set parent operation to change the references
	 * to the parent of the blob.
	 */
	set_parent_refs_cb	parent_refs_cb_fn;
	struct blob_parent	*parent_refs_cb_arg;

	spdk_blob_op_complete	cb_fn;
	void			*cb_arg;
	int			bserrno;
};

static void
blob_set_back_bs_dev(struct spdk_blob *blob, struct spdk_bs_dev *back_bs_dev,
		     set_parent_refs_cb parent_refs_cb_fn, struct blob_parent *parent_refs_cb_arg,
		     spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct set_bs_dev_ctx	*ctx;

	ctx = calloc(1, sizeof(*ctx));
	if (ctx == NULL) {
		SPDK_ERRLOG("blob 0x%" PRIx64 ": out of memory while setting back_bs_dev\n",
			    blob->id);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->parent_refs_cb_fn = parent_refs_cb_fn;
	ctx->parent_refs_cb_arg = parent_refs_cb_arg;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->back_bs_dev = back_bs_dev;
	ctx->blob = blob;

	blob_freeze_io(blob, blob_set_back_bs_dev_frozen, ctx);
}

struct freeze_io_ctx {
	struct spdk_bs_cpl cpl;
	struct spdk_blob *blob;
	/* A freeze visits one channel at a time, so it waits on at most one. */
	struct spdk_bs_freeze_wait wait;
};

/* A channel allocates one cluster at a time: that of the head of
 * need_cluster_alloc, while the list is not empty. */
static bool
bs_channel_allocating(struct spdk_bs_channel *ch, struct spdk_blob *blob)
{
	spdk_bs_user_op_t *op = TAILQ_FIRST(&ch->need_cluster_alloc);

	return op != NULL && op->u.user_op.blob == blob;
}

/* Whether a freeze of the blob must wait on this channel. */
static bool
bs_channel_changing_map(struct spdk_bs_channel *ch, struct spdk_blob *blob)
{
	return bs_channel_allocating(ch, blob) || bs_channel_freeing(ch, blob);
}

/*
 * A freeze completes only when no cluster allocation and no cluster free of
 * the blob is in flight. The operations that freeze a blob change what an
 * allocation's insert or a free works on: bs_snapshot_swap_cluster_maps()
 * hands the blob the new snapshot's empty cluster map and extent table, and
 * spdk_blob_resize() shrinks the map. An insert still in flight then wrote its
 * extent page to md page 0 (#3113), or, when its extent page write failed,
 * undid the mapping on the wrong map and released a cluster the snapshot still
 * mapped. A free still in flight, which captured the extent page at submission
 * and reads the cluster map only when it runs, released a cluster that a write
 * after the snapshot had allocated in the clone, or read a shrunk map past its
 * end. New allocations and frees of a frozen blob do not start: its ops are
 * queued on submission (queued_io), including those re-executed when an
 * allocation completes.
 */
static void
blob_io_sync(struct spdk_io_channel_iter *i)
{
	struct freeze_io_ctx *ctx = spdk_io_channel_iter_get_ctx(i);
	struct spdk_bs_channel *ch = spdk_io_channel_get_ctx(spdk_io_channel_iter_get_channel(i));

	if (bs_channel_changing_map(ch, ctx->blob)) {
		ctx->wait.iter = i;
		ctx->wait.blob = ctx->blob;
		TAILQ_INSERT_TAIL(&ch->freeze_waits, &ctx->wait, link);
		return;
	}
	spdk_for_each_channel_continue(i, 0);
}

/* A cluster allocation or a cluster free on ch completed: resume the freezes
 * of blobs that ch is no longer allocating or freeing for. */
static void
bs_channel_continue_freezes(struct spdk_bs_channel *ch)
{
	struct spdk_bs_freeze_wait *wait, *tmp;

	TAILQ_FOREACH_SAFE(wait, &ch->freeze_waits, link, tmp) {
		if (!bs_channel_changing_map(ch, wait->blob)) {
			TAILQ_REMOVE(&ch->freeze_waits, wait, link);
			spdk_for_each_channel_continue(wait->iter, 0);
		}
	}
}

static void
blob_execute_queued_io(struct spdk_io_channel_iter *i)
{
	struct spdk_io_channel *_ch = spdk_io_channel_iter_get_channel(i);
	struct spdk_bs_channel *ch = spdk_io_channel_get_ctx(_ch);
	struct freeze_io_ctx *ctx = spdk_io_channel_iter_get_ctx(i);
	struct spdk_bs_request_set	*set;
	struct spdk_bs_user_op_args	*args;
	spdk_bs_user_op_t *op, *tmp;

	TAILQ_FOREACH_SAFE(op, &ch->queued_io, link, tmp) {
		set = (struct spdk_bs_request_set *)op;
		args = &set->u.user_op;

		if (args->blob == ctx->blob) {
			TAILQ_REMOVE(&ch->queued_io, op, link);
			bs_user_op_execute(op);
		}
	}

	spdk_for_each_channel_continue(i, 0);
}

static void
blob_io_cpl(struct spdk_io_channel_iter *i, int status)
{
	struct freeze_io_ctx *ctx = spdk_io_channel_iter_get_ctx(i);

	ctx->cpl.u.blob_basic.cb_fn(ctx->cpl.u.blob_basic.cb_arg, 0);

	free(ctx);
}

static void
blob_freeze_io(struct spdk_blob *blob, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct freeze_io_ctx *ctx;

	blob_verify_md_op(blob);

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->cpl.type = SPDK_BS_CPL_TYPE_BS_BASIC;
	ctx->cpl.u.blob_basic.cb_fn = cb_fn;
	ctx->cpl.u.blob_basic.cb_arg = cb_arg;
	ctx->blob = blob;

	/* Freeze I/O on blob */
	blob->frozen_refcnt++;

	spdk_for_each_channel(blob->bs, blob_io_sync, ctx, blob_io_cpl);
}

static void
blob_unfreeze_io(struct spdk_blob *blob, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct freeze_io_ctx *ctx;

	blob_verify_md_op(blob);

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->cpl.type = SPDK_BS_CPL_TYPE_BS_BASIC;
	ctx->cpl.u.blob_basic.cb_fn = cb_fn;
	ctx->cpl.u.blob_basic.cb_arg = cb_arg;
	ctx->blob = blob;

	assert(blob->frozen_refcnt > 0);

	blob->frozen_refcnt--;

	spdk_for_each_channel(blob->bs, blob_execute_queued_io, ctx, blob_io_cpl);
}

static int
blob_mark_clean(struct spdk_blob *blob)
{
	uint32_t *extent_pages = NULL;
	uint64_t *clusters = NULL;
	uint32_t *pages = NULL;

	assert(blob != NULL);

	if (blob->active.num_extent_pages) {
		assert(blob->active.extent_pages);
		extent_pages = calloc(blob->active.num_extent_pages, sizeof(*blob->active.extent_pages));
		if (!extent_pages) {
			return -ENOMEM;
		}
		memcpy(extent_pages, blob->active.extent_pages,
		       blob->active.num_extent_pages * sizeof(*extent_pages));
	}

	if (blob->active.num_clusters) {
		assert(blob->active.clusters);
		clusters = calloc(blob->active.num_clusters, sizeof(*blob->active.clusters));
		if (!clusters) {
			free(extent_pages);
			return -ENOMEM;
		}
		memcpy(clusters, blob->active.clusters, blob->active.num_clusters * sizeof(*blob->active.clusters));
	}

	if (blob->active.num_pages) {
		assert(blob->active.pages);
		pages = calloc(blob->active.num_pages, sizeof(*blob->active.pages));
		if (!pages) {
			free(extent_pages);
			free(clusters);
			return -ENOMEM;
		}
		memcpy(pages, blob->active.pages, blob->active.num_pages * sizeof(*blob->active.pages));
	}

	free(blob->clean.extent_pages);
	free(blob->clean.clusters);
	free(blob->clean.pages);

	blob->clean.num_extent_pages = blob->active.num_extent_pages;
	blob->clean.extent_pages = blob->active.extent_pages;
	blob->clean.num_clusters = blob->active.num_clusters;
	blob->clean.clusters = blob->active.clusters;
	blob->clean.num_allocated_clusters = blob->active.num_allocated_clusters;
	blob->clean.num_pages = blob->active.num_pages;
	blob->clean.pages = blob->active.pages;

	blob->active.extent_pages = extent_pages;
	blob->active.clusters = clusters;
	blob->active.pages = pages;

	/* If the metadata was dirtied again while the metadata was being written to disk,
	 *  we do not want to revert the DIRTY state back to CLEAN here.
	 */
	if (blob->state == SPDK_BLOB_STATE_LOADING) {
		blob->state = SPDK_BLOB_STATE_CLEAN;
	}

	return 0;
}

static int
blob_deserialize_xattr(struct spdk_blob *blob,
		       struct spdk_blob_md_descriptor_xattr *desc_xattr, bool internal)
{
	struct spdk_xattr                       *xattr;

	if (desc_xattr->length != sizeof(desc_xattr->name_length) +
	    sizeof(desc_xattr->value_length) +
	    desc_xattr->name_length + desc_xattr->value_length) {
		return -EINVAL;
	}

	xattr = calloc(1, sizeof(*xattr));
	if (xattr == NULL) {
		return -ENOMEM;
	}

	xattr->name = malloc(desc_xattr->name_length + 1);
	if (xattr->name == NULL) {
		free(xattr);
		return -ENOMEM;
	}

	xattr->value = malloc(desc_xattr->value_length);
	if (xattr->value == NULL) {
		free(xattr->name);
		free(xattr);
		return -ENOMEM;
	}

	memcpy(xattr->name, desc_xattr->name, desc_xattr->name_length);
	xattr->name[desc_xattr->name_length] = '\0';
	xattr->value_len = desc_xattr->value_length;
	memcpy(xattr->value,
	       (void *)((uintptr_t)desc_xattr->name + desc_xattr->name_length),
	       desc_xattr->value_length);

	TAILQ_INSERT_TAIL(internal ? &blob->xattrs_internal : &blob->xattrs, xattr, link);

	return 0;
}


static int
blob_parse_page(const struct spdk_blob_md_page *page, struct spdk_blob *blob)
{
	struct spdk_blob_md_descriptor *desc;
	size_t	cur_desc = 0;
	void *tmp;

	desc = (struct spdk_blob_md_descriptor *)page->descriptors;
	while (cur_desc < sizeof(page->descriptors)) {
		if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_PADDING) {
			if (desc->length == 0) {
				/* If padding and length are 0, this terminates the page */
				break;
			}
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_FLAGS) {
			struct spdk_blob_md_descriptor_flags	*desc_flags;

			desc_flags = (struct spdk_blob_md_descriptor_flags *)desc;

			if (desc_flags->length != sizeof(*desc_flags) - sizeof(*desc)) {
				return -EINVAL;
			}

			if ((desc_flags->invalid_flags | SPDK_BLOB_INVALID_FLAGS_MASK) !=
			    SPDK_BLOB_INVALID_FLAGS_MASK) {
				return -EINVAL;
			}

			if ((desc_flags->data_ro_flags | SPDK_BLOB_DATA_RO_FLAGS_MASK) !=
			    SPDK_BLOB_DATA_RO_FLAGS_MASK) {
				blob->data_ro = true;
				blob->md_ro = true;
			}

			if ((desc_flags->md_ro_flags | SPDK_BLOB_MD_RO_FLAGS_MASK) !=
			    SPDK_BLOB_MD_RO_FLAGS_MASK) {
				blob->md_ro = true;
			}

			if ((desc_flags->data_ro_flags & SPDK_BLOB_READ_ONLY)) {
				blob->data_ro = true;
				blob->md_ro = true;
			}

			blob->invalid_flags = desc_flags->invalid_flags;
			blob->data_ro_flags = desc_flags->data_ro_flags;
			blob->md_ro_flags = desc_flags->md_ro_flags;

		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_EXTENT_RLE) {
			struct spdk_blob_md_descriptor_extent_rle	*desc_extent_rle;
			unsigned int				i, j;
			unsigned int				cluster_count = blob->active.num_clusters;

			if (blob->extent_table_found) {
				/* Extent Table already present in the md,
				 * both descriptors should never be at the same time. */
				return -EINVAL;
			}
			blob->extent_rle_found = true;

			desc_extent_rle = (struct spdk_blob_md_descriptor_extent_rle *)desc;

			if (desc_extent_rle->length == 0 ||
			    (desc_extent_rle->length % sizeof(desc_extent_rle->extents[0]) != 0)) {
				return -EINVAL;
			}

			for (i = 0; i < desc_extent_rle->length / sizeof(desc_extent_rle->extents[0]); i++) {
				for (j = 0; j < desc_extent_rle->extents[i].length; j++) {
					if (desc_extent_rle->extents[i].cluster_idx != 0) {
						if (!spdk_bit_pool_is_allocated(blob->bs->used_clusters,
										desc_extent_rle->extents[i].cluster_idx + j)) {
							return -EINVAL;
						}
					}
					cluster_count++;
				}
			}

			if (cluster_count == 0) {
				return -EINVAL;
			}
			tmp = realloc(blob->active.clusters, cluster_count * sizeof(*blob->active.clusters));
			if (tmp == NULL) {
				return -ENOMEM;
			}
			blob->active.clusters = tmp;
			blob->active.cluster_array_size = cluster_count;

			for (i = 0; i < desc_extent_rle->length / sizeof(desc_extent_rle->extents[0]); i++) {
				for (j = 0; j < desc_extent_rle->extents[i].length; j++) {
					if (desc_extent_rle->extents[i].cluster_idx != 0) {
						blob->active.clusters[blob->active.num_clusters++] = bs_cluster_to_lba(blob->bs,
								desc_extent_rle->extents[i].cluster_idx + j);
						blob->active.num_allocated_clusters++;
					} else if (spdk_blob_is_thin_provisioned(blob)) {
						blob->active.clusters[blob->active.num_clusters++] = 0;
					} else {
						return -EINVAL;
					}
				}
			}
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_EXTENT_TABLE) {
			struct spdk_blob_md_descriptor_extent_table *desc_extent_table;
			uint32_t num_extent_pages = blob->active.num_extent_pages;
			uint32_t i, j;
			size_t extent_pages_length;

			desc_extent_table = (struct spdk_blob_md_descriptor_extent_table *)desc;
			extent_pages_length = desc_extent_table->length - sizeof(desc_extent_table->num_clusters);

			if (blob->extent_rle_found) {
				/* This means that Extent RLE is present in MD,
				 * both should never be at the same time. */
				return -EINVAL;
			} else if (blob->extent_table_found &&
				   desc_extent_table->num_clusters != blob->remaining_clusters_in_et) {
				/* Number of clusters in this ET does not match number
				 * from previously read EXTENT_TABLE. */
				return -EINVAL;
			}

			if (desc_extent_table->length == 0 ||
			    (extent_pages_length % sizeof(desc_extent_table->extent_page[0]) != 0)) {
				return -EINVAL;
			}

			blob->extent_table_found = true;

			for (i = 0; i < extent_pages_length / sizeof(desc_extent_table->extent_page[0]); i++) {
				num_extent_pages += desc_extent_table->extent_page[i].num_pages;
			}

			if (num_extent_pages > 0) {
				tmp = realloc(blob->active.extent_pages, num_extent_pages * sizeof(uint32_t));
				if (tmp == NULL) {
					return -ENOMEM;
				}
				blob->active.extent_pages = tmp;
			}
			blob->active.extent_pages_array_size = num_extent_pages;

			blob->remaining_clusters_in_et = desc_extent_table->num_clusters;

			/* Extent table entries contain md page numbers for extent pages.
			 * Zeroes represent unallocated extent pages, those are run-length-encoded.
			 */
			for (i = 0; i < extent_pages_length / sizeof(desc_extent_table->extent_page[0]); i++) {
				if (desc_extent_table->extent_page[i].page_idx != 0) {
					assert(desc_extent_table->extent_page[i].num_pages == 1);
					blob->active.extent_pages[blob->active.num_extent_pages++] =
						desc_extent_table->extent_page[i].page_idx;
				} else if (spdk_blob_is_thin_provisioned(blob)) {
					for (j = 0; j < desc_extent_table->extent_page[i].num_pages; j++) {
						blob->active.extent_pages[blob->active.num_extent_pages++] = 0;
					}
				} else {
					return -EINVAL;
				}
			}
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_EXTENT_PAGE) {
			struct spdk_blob_md_descriptor_extent_page	*desc_extent;
			unsigned int					i;
			unsigned int					cluster_count = 0;
			size_t						cluster_idx_length;

			if (blob->extent_rle_found) {
				/* This means that Extent RLE is present in MD,
				 * both should never be at the same time. */
				return -EINVAL;
			}

			desc_extent = (struct spdk_blob_md_descriptor_extent_page *)desc;
			cluster_idx_length = desc_extent->length - sizeof(desc_extent->start_cluster_idx);

			if (desc_extent->length <= sizeof(desc_extent->start_cluster_idx) ||
			    (cluster_idx_length % sizeof(desc_extent->cluster_idx[0]) != 0)) {
				return -EINVAL;
			}

			for (i = 0; i < cluster_idx_length / sizeof(desc_extent->cluster_idx[0]); i++) {
				if (desc_extent->cluster_idx[i] != 0) {
					if (!spdk_bit_pool_is_allocated(blob->bs->used_clusters, desc_extent->cluster_idx[i])) {
						return -EINVAL;
					}
				}
				cluster_count++;
			}

			if (cluster_count == 0) {
				return -EINVAL;
			}

			/* When reading extent pages sequentially starting cluster idx should match
			 * current size of a blob.
			 * If changed to batch reading, this check shall be removed. */
			if (desc_extent->start_cluster_idx != blob->active.num_clusters) {
				return -EINVAL;
			}

			tmp = realloc(blob->active.clusters,
				      (cluster_count + blob->active.num_clusters) * sizeof(*blob->active.clusters));
			if (tmp == NULL) {
				return -ENOMEM;
			}
			blob->active.clusters = tmp;
			blob->active.cluster_array_size = (cluster_count + blob->active.num_clusters);

			for (i = 0; i < cluster_idx_length / sizeof(desc_extent->cluster_idx[0]); i++) {
				if (desc_extent->cluster_idx[i] != 0) {
					blob->active.clusters[blob->active.num_clusters++] = bs_cluster_to_lba(blob->bs,
							desc_extent->cluster_idx[i]);
					blob->active.num_allocated_clusters++;
				} else if (spdk_blob_is_thin_provisioned(blob)) {
					blob->active.clusters[blob->active.num_clusters++] = 0;
				} else {
					return -EINVAL;
				}
			}
			assert(desc_extent->start_cluster_idx + cluster_count == blob->active.num_clusters);
			assert(blob->remaining_clusters_in_et >= cluster_count);
			blob->remaining_clusters_in_et -= cluster_count;
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_XATTR) {
			int rc;

			rc = blob_deserialize_xattr(blob,
						    (struct spdk_blob_md_descriptor_xattr *) desc, false);
			if (rc != 0) {
				return rc;
			}
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_XATTR_INTERNAL) {
			int rc;

			rc = blob_deserialize_xattr(blob,
						    (struct spdk_blob_md_descriptor_xattr *) desc, true);
			if (rc != 0) {
				return rc;
			}
		} else {
			/* Unrecognized descriptor type.  Do not fail - just continue to the
			 *  next descriptor.  If this descriptor is associated with some feature
			 *  defined in a newer version of blobstore, that version of blobstore
			 *  should create and set an associated feature flag to specify if this
			 *  blob can be loaded or not.
			 */
		}

		/* Advance to the next descriptor */
		cur_desc += sizeof(*desc) + desc->length;
		if (cur_desc + sizeof(*desc) > sizeof(page->descriptors)) {
			break;
		}
		desc = (struct spdk_blob_md_descriptor *)((uintptr_t)page->descriptors + cur_desc);
	}

	return 0;
}

static bool bs_load_cur_extent_page_valid(struct spdk_blob_md_page *page);

static int
blob_parse_extent_page(struct spdk_blob_md_page *extent_page, struct spdk_blob *blob)
{
	assert(blob != NULL);
	assert(blob->state == SPDK_BLOB_STATE_LOADING);

	if (bs_load_cur_extent_page_valid(extent_page) == false) {
		return -ENOENT;
	}

	return blob_parse_page(extent_page, blob);
}

static int
blob_parse(const struct spdk_blob_md_page *pages, uint32_t page_count,
	   struct spdk_blob *blob)
{
	const struct spdk_blob_md_page *page;
	uint32_t i;
	int rc;
	void *tmp;

	assert(page_count > 0);
	assert(pages[0].sequence_num == 0);
	assert(blob != NULL);
	assert(blob->state == SPDK_BLOB_STATE_LOADING);
	assert(blob->active.clusters == NULL);

	/* The blobid provided doesn't match what's in the MD, this can
	 * happen for example if a bogus blobid is passed in through open.
	 */
	if (blob->id != pages[0].id) {
		SPDK_ERRLOG("Blobid (0x%" PRIx64 ") doesn't match what's in metadata "
			    "(0x%" PRIx64 ")\n", blob->id, pages[0].id);
		return -ENOENT;
	}

	tmp = realloc(blob->active.pages, page_count * sizeof(*blob->active.pages));
	if (!tmp) {
		return -ENOMEM;
	}
	blob->active.pages = tmp;

	blob->active.pages[0] = pages[0].id;

	for (i = 1; i < page_count; i++) {
		assert(spdk_bit_array_get(blob->bs->used_md_pages, pages[i - 1].next));
		blob->active.pages[i] = pages[i - 1].next;
	}
	blob->active.num_pages = page_count;

	for (i = 0; i < page_count; i++) {
		page = &pages[i];

		assert(page->id == blob->id);
		assert(page->sequence_num == i);

		rc = blob_parse_page(page, blob);
		if (rc != 0) {
			return rc;
		}
	}

	return 0;
}

static int
blob_serialize_add_page(const struct spdk_blob *blob,
			struct spdk_blob_md_page **pages,
			uint32_t *page_count,
			struct spdk_blob_md_page **last_page)
{
	struct spdk_blob_md_page *page, *tmp_pages;

	assert(pages != NULL);
	assert(page_count != NULL);

	*last_page = NULL;
	if (*page_count == 0) {
		assert(*pages == NULL);
		*pages = spdk_malloc(blob->bs->md_page_size, 0,
				     NULL, SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
		if (*pages == NULL) {
			return -ENOMEM;
		}
		*page_count = 1;
	} else {
		assert(*pages != NULL);
		tmp_pages = spdk_realloc(*pages, blob->bs->md_page_size * (*page_count + 1), 0);
		if (tmp_pages == NULL) {
			return -ENOMEM;
		}
		(*page_count)++;
		*pages = tmp_pages;
	}

	page = &(*pages)[*page_count - 1];
	memset(page, 0, sizeof(*page));
	page->id = blob->id;
	page->sequence_num = *page_count - 1;
	page->next = SPDK_INVALID_MD_PAGE;
	*last_page = page;

	return 0;
}

/* Transform the in-memory representation 'xattr' into an on-disk xattr descriptor.
 * Update required_sz on both success and failure.
 *
 */
static int
blob_serialize_xattr(const struct spdk_xattr *xattr,
		     uint8_t *buf, size_t buf_sz,
		     size_t *required_sz, bool internal)
{
	struct spdk_blob_md_descriptor_xattr	*desc;

	*required_sz = sizeof(struct spdk_blob_md_descriptor_xattr) +
		       strlen(xattr->name) +
		       xattr->value_len;

	if (buf_sz < *required_sz) {
		return -1;
	}

	desc = (struct spdk_blob_md_descriptor_xattr *)buf;

	desc->type = internal ? SPDK_MD_DESCRIPTOR_TYPE_XATTR_INTERNAL : SPDK_MD_DESCRIPTOR_TYPE_XATTR;
	desc->length = sizeof(desc->name_length) +
		       sizeof(desc->value_length) +
		       strlen(xattr->name) +
		       xattr->value_len;
	desc->name_length = strlen(xattr->name);
	desc->value_length = xattr->value_len;

	memcpy(desc->name, xattr->name, desc->name_length);
	memcpy((void *)((uintptr_t)desc->name + desc->name_length),
	       xattr->value,
	       desc->value_length);

	return 0;
}

static void
blob_serialize_extent_table_entry(const struct spdk_blob *blob,
				  uint64_t start_ep, uint64_t *next_ep,
				  uint8_t **buf, size_t *remaining_sz)
{
	struct spdk_blob_md_descriptor_extent_table *desc;
	size_t cur_sz;
	uint64_t i, et_idx;
	uint32_t extent_page, ep_len;

	/* The buffer must have room for at least num_clusters entry */
	cur_sz = sizeof(struct spdk_blob_md_descriptor) + sizeof(desc->num_clusters);
	if (*remaining_sz < cur_sz) {
		*next_ep = start_ep;
		return;
	}

	desc = (struct spdk_blob_md_descriptor_extent_table *)*buf;
	desc->type = SPDK_MD_DESCRIPTOR_TYPE_EXTENT_TABLE;

	desc->num_clusters = blob->active.num_clusters;

	ep_len = 1;
	et_idx = 0;
	for (i = start_ep; i < blob->active.num_extent_pages; i++) {
		if (*remaining_sz < cur_sz  + sizeof(desc->extent_page[0])) {
			/* If we ran out of buffer space, return */
			break;
		}

		extent_page = blob->active.extent_pages[i];
		/* Verify that next extent_page is unallocated */
		if (extent_page == 0 &&
		    (i + 1 < blob->active.num_extent_pages && blob->active.extent_pages[i + 1] == 0)) {
			ep_len++;
			continue;
		}
		desc->extent_page[et_idx].page_idx = extent_page;
		desc->extent_page[et_idx].num_pages = ep_len;
		et_idx++;

		ep_len = 1;
		cur_sz += sizeof(desc->extent_page[et_idx]);
	}
	*next_ep = i;

	desc->length = sizeof(desc->num_clusters) + sizeof(desc->extent_page[0]) * et_idx;
	*remaining_sz -= sizeof(struct spdk_blob_md_descriptor) + desc->length;
	*buf += sizeof(struct spdk_blob_md_descriptor) + desc->length;
}

static int
blob_serialize_extent_table(const struct spdk_blob *blob,
			    struct spdk_blob_md_page **pages,
			    struct spdk_blob_md_page *cur_page,
			    uint32_t *page_count, uint8_t **buf,
			    size_t *remaining_sz)
{
	uint64_t				last_extent_page;
	int					rc;

	last_extent_page = 0;
	/* At least single extent table entry has to be always persisted.
	 * Such case occurs with num_extent_pages == 0. */
	while (last_extent_page <= blob->active.num_extent_pages) {
		blob_serialize_extent_table_entry(blob, last_extent_page, &last_extent_page, buf,
						  remaining_sz);

		if (last_extent_page == blob->active.num_extent_pages) {
			break;
		}

		rc = blob_serialize_add_page(blob, pages, page_count, &cur_page);
		if (rc < 0) {
			return rc;
		}

		*buf = (uint8_t *)cur_page->descriptors;
		*remaining_sz = sizeof(cur_page->descriptors);
	}

	return 0;
}

static void
blob_serialize_extent_rle(const struct spdk_blob *blob,
			  uint64_t start_cluster, uint64_t *next_cluster,
			  uint8_t **buf, size_t *buf_sz)
{
	struct spdk_blob_md_descriptor_extent_rle *desc_extent_rle;
	size_t cur_sz;
	uint64_t i, extent_idx;
	uint64_t lba, lba_per_cluster, lba_count;

	/* The buffer must have room for at least one extent */
	cur_sz = sizeof(struct spdk_blob_md_descriptor) + sizeof(desc_extent_rle->extents[0]);
	if (*buf_sz < cur_sz) {
		*next_cluster = start_cluster;
		return;
	}

	desc_extent_rle = (struct spdk_blob_md_descriptor_extent_rle *)*buf;
	desc_extent_rle->type = SPDK_MD_DESCRIPTOR_TYPE_EXTENT_RLE;

	lba_per_cluster = bs_cluster_to_lba(blob->bs, 1);
	/* Assert for scan-build false positive */
	assert(lba_per_cluster > 0);

	lba = blob->active.clusters[start_cluster];
	lba_count = lba_per_cluster;
	extent_idx = 0;
	for (i = start_cluster + 1; i < blob->active.num_clusters; i++) {
		if ((lba + lba_count) == blob->active.clusters[i] && lba != 0) {
			/* Run-length encode sequential non-zero LBA */
			lba_count += lba_per_cluster;
			continue;
		} else if (lba == 0 && blob->active.clusters[i] == 0) {
			/* Run-length encode unallocated clusters */
			lba_count += lba_per_cluster;
			continue;
		}
		desc_extent_rle->extents[extent_idx].cluster_idx = lba / lba_per_cluster;
		desc_extent_rle->extents[extent_idx].length = lba_count / lba_per_cluster;
		extent_idx++;

		cur_sz += sizeof(desc_extent_rle->extents[extent_idx]);

		if (*buf_sz < cur_sz) {
			/* If we ran out of buffer space, return */
			*next_cluster = i;
			break;
		}

		lba = blob->active.clusters[i];
		lba_count = lba_per_cluster;
	}

	if (*buf_sz >= cur_sz) {
		desc_extent_rle->extents[extent_idx].cluster_idx = lba / lba_per_cluster;
		desc_extent_rle->extents[extent_idx].length = lba_count / lba_per_cluster;
		extent_idx++;

		*next_cluster = blob->active.num_clusters;
	}

	desc_extent_rle->length = sizeof(desc_extent_rle->extents[0]) * extent_idx;
	*buf_sz -= sizeof(struct spdk_blob_md_descriptor) + desc_extent_rle->length;
	*buf += sizeof(struct spdk_blob_md_descriptor) + desc_extent_rle->length;
}

static int
blob_serialize_extents_rle(const struct spdk_blob *blob,
			   struct spdk_blob_md_page **pages,
			   struct spdk_blob_md_page *cur_page,
			   uint32_t *page_count, uint8_t **buf,
			   size_t *remaining_sz)
{
	uint64_t				last_cluster;
	int					rc;

	last_cluster = 0;
	while (last_cluster < blob->active.num_clusters) {
		blob_serialize_extent_rle(blob, last_cluster, &last_cluster, buf, remaining_sz);

		if (last_cluster == blob->active.num_clusters) {
			break;
		}

		rc = blob_serialize_add_page(blob, pages, page_count, &cur_page);
		if (rc < 0) {
			return rc;
		}

		*buf = (uint8_t *)cur_page->descriptors;
		*remaining_sz = sizeof(cur_page->descriptors);
	}

	return 0;
}

/* add_lba != 0: serialize cluster add_num as mapped to add_lba, although the
 * blob does not map it yet (see blob_insert_cluster_persisted()). */
static void
blob_serialize_extent_page_with(const struct spdk_blob *blob, uint64_t cluster,
				struct spdk_blob_md_page *page, uint64_t add_num, uint64_t add_lba)
{
	struct spdk_blob_md_descriptor_extent_page *desc_extent;
	uint64_t i, extent_idx;
	uint64_t lba, lba_per_cluster;
	uint64_t start_cluster_idx = (cluster / SPDK_EXTENTS_PER_EP) * SPDK_EXTENTS_PER_EP;

	desc_extent = (struct spdk_blob_md_descriptor_extent_page *) page->descriptors;
	desc_extent->type = SPDK_MD_DESCRIPTOR_TYPE_EXTENT_PAGE;

	lba_per_cluster = bs_cluster_to_lba(blob->bs, 1);

	desc_extent->start_cluster_idx = start_cluster_idx;
	extent_idx = 0;
	for (i = start_cluster_idx; i < blob->active.num_clusters; i++) {
		lba = add_lba != 0 && i == add_num ? add_lba : blob->active.clusters[i];
		desc_extent->cluster_idx[extent_idx++] = lba / lba_per_cluster;
		if (extent_idx >= SPDK_EXTENTS_PER_EP) {
			break;
		}
	}
	desc_extent->length = sizeof(desc_extent->start_cluster_idx) +
			      sizeof(desc_extent->cluster_idx[0]) * extent_idx;
}

static void
blob_serialize_extent_page(const struct spdk_blob *blob,
			   uint64_t cluster, struct spdk_blob_md_page *page)
{
	blob_serialize_extent_page_with(blob, cluster, page, 0, 0);
}

static void
blob_serialize_flags(const struct spdk_blob *blob,
		     uint8_t *buf, size_t *buf_sz)
{
	struct spdk_blob_md_descriptor_flags *desc;

	/*
	 * Flags get serialized first, so we should always have room for the flags
	 *  descriptor.
	 */
	assert(*buf_sz >= sizeof(*desc));

	desc = (struct spdk_blob_md_descriptor_flags *)buf;
	desc->type = SPDK_MD_DESCRIPTOR_TYPE_FLAGS;
	desc->length = sizeof(*desc) - sizeof(struct spdk_blob_md_descriptor);
	desc->invalid_flags = blob->invalid_flags;
	desc->data_ro_flags = blob->data_ro_flags;
	desc->md_ro_flags = blob->md_ro_flags;

	*buf_sz -= sizeof(*desc);
}

static int
blob_serialize_xattrs(const struct spdk_blob *blob,
		      const struct spdk_xattr_tailq *xattrs, bool internal,
		      struct spdk_blob_md_page **pages,
		      struct spdk_blob_md_page *cur_page,
		      uint32_t *page_count, uint8_t **buf,
		      size_t *remaining_sz)
{
	const struct spdk_xattr	*xattr;
	int	rc;

	TAILQ_FOREACH(xattr, xattrs, link) {
		size_t required_sz = 0;

		rc = blob_serialize_xattr(xattr,
					  *buf, *remaining_sz,
					  &required_sz, internal);
		if (rc < 0) {
			/* Need to add a new page to the chain */
			rc = blob_serialize_add_page(blob, pages, page_count,
						     &cur_page);
			if (rc < 0) {
				spdk_free(*pages);
				*pages = NULL;
				*page_count = 0;
				return rc;
			}

			*buf = (uint8_t *)cur_page->descriptors;
			*remaining_sz = sizeof(cur_page->descriptors);

			/* Try again */
			required_sz = 0;
			rc = blob_serialize_xattr(xattr,
						  *buf, *remaining_sz,
						  &required_sz, internal);

			if (rc < 0) {
				spdk_free(*pages);
				*pages = NULL;
				*page_count = 0;
				return rc;
			}
		}

		*remaining_sz -= required_sz;
		*buf += required_sz;
	}

	return 0;
}

static int
blob_serialize(const struct spdk_blob *blob, struct spdk_blob_md_page **pages,
	       uint32_t *page_count)
{
	struct spdk_blob_md_page		*cur_page;
	int					rc;
	uint8_t					*buf;
	size_t					remaining_sz;

	assert(pages != NULL);
	assert(page_count != NULL);
	assert(blob != NULL);
	assert(blob->state == SPDK_BLOB_STATE_DIRTY);

	*pages = NULL;
	*page_count = 0;

	/* A blob always has at least 1 page, even if it has no descriptors */
	rc = blob_serialize_add_page(blob, pages, page_count, &cur_page);
	if (rc < 0) {
		return rc;
	}

	buf = (uint8_t *)cur_page->descriptors;
	remaining_sz = sizeof(cur_page->descriptors);

	/* Serialize flags */
	blob_serialize_flags(blob, buf, &remaining_sz);
	buf += sizeof(struct spdk_blob_md_descriptor_flags);

	/* Serialize xattrs */
	rc = blob_serialize_xattrs(blob, &blob->xattrs, false,
				   pages, cur_page, page_count, &buf, &remaining_sz);
	if (rc < 0) {
		return rc;
	}

	/* Serialize internal xattrs */
	rc = blob_serialize_xattrs(blob, &blob->xattrs_internal, true,
				   pages, cur_page, page_count, &buf, &remaining_sz);
	if (rc < 0) {
		return rc;
	}

	if (blob->use_extent_table) {
		/* Serialize extent table */
		rc = blob_serialize_extent_table(blob, pages, cur_page, page_count, &buf, &remaining_sz);
	} else {
		/* Serialize extents */
		rc = blob_serialize_extents_rle(blob, pages, cur_page, page_count, &buf, &remaining_sz);
	}

	return rc;
}

struct spdk_blob_load_ctx {
	struct spdk_blob		*blob;

	struct spdk_blob_md_page	*pages;
	uint32_t			num_pages;
	uint32_t			next_extent_page;
	spdk_bs_sequence_t	        *seq;

	spdk_bs_sequence_cpl		cb_fn;
	void				*cb_arg;
};

static uint32_t
blob_md_page_calc_crc(void *page)
{
	uint32_t		crc;

	crc = BLOB_CRC32C_INITIAL;
	crc = spdk_crc32c_update(page, SPDK_BS_PAGE_SIZE - 4, crc);
	crc ^= BLOB_CRC32C_INITIAL;

	return crc;

}

static void
blob_load_final(struct spdk_blob_load_ctx *ctx, int bserrno)
{
	struct spdk_blob		*blob = ctx->blob;

	if (bserrno == 0) {
		blob_mark_clean(blob);
	}

	ctx->cb_fn(ctx->seq, ctx->cb_arg, bserrno);

	/* Free the memory */
	spdk_free(ctx->pages);
	free(ctx);
}

static void
blob_load_snapshot_cpl(void *cb_arg, struct spdk_blob *snapshot, int bserrno)
{
	struct spdk_blob_load_ctx	*ctx = cb_arg;
	struct spdk_blob		*blob = ctx->blob;

	if (bserrno == 0) {
		blob->back_bs_dev = bs_create_blob_bs_dev(snapshot);
		if (blob->back_bs_dev == NULL) {
			bserrno = -ENOMEM;
		}
	}
	if (bserrno != 0) {
		SPDK_ERRLOG("Snapshot fail\n");
	}

	blob_load_final(ctx, bserrno);
}

static void blob_update_clear_method(struct spdk_blob *blob);

static int
blob_load_esnap(struct spdk_blob *blob, void *blob_ctx)
{
	struct spdk_blob_store *bs = blob->bs;
	struct spdk_bs_dev *bs_dev = NULL;
	const void *esnap_id = NULL;
	size_t id_len = 0;
	int rc;

	if (bs->esnap_bs_dev_create == NULL) {
		SPDK_NOTICELOG("blob 0x%" PRIx64 " is an esnap clone but the blobstore was opened "
			       "without support for esnap clones\n", blob->id);
		return -ENOTSUP;
	}
	assert(blob->back_bs_dev == NULL);

	rc = blob_get_xattr_value(blob, BLOB_EXTERNAL_SNAPSHOT_ID, &esnap_id, &id_len, true);
	if (rc != 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 " is an esnap clone but has no esnap ID\n", blob->id);
		return -EINVAL;
	}
	assert(id_len > 0 && id_len < UINT32_MAX);

	SPDK_INFOLOG(blob, "Creating external snapshot device\n");

	rc = bs->esnap_bs_dev_create(bs->esnap_ctx, blob_ctx, blob, esnap_id, (uint32_t)id_len,
				     &bs_dev);
	if (rc != 0) {
		SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64 ": failed to load back_bs_dev "
			      "with error %d\n", blob->id, rc);
		return rc;
	}

	/*
	 * Note: bs_dev might be NULL if the consumer chose to not open the external snapshot.
	 * This especially might happen during spdk_bs_load() iteration.
	 */
	if (bs_dev != NULL) {
		SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64 ": loaded back_bs_dev\n", blob->id);
		if ((bs->io_unit_size % bs_dev->blocklen) != 0) {
			SPDK_NOTICELOG("blob 0x%" PRIx64 " external snapshot device block size %u "
				       "is not compatible with blobstore block size %u\n",
				       blob->id, bs_dev->blocklen, bs->io_unit_size);
			bs_dev->destroy(bs_dev);
			return -EINVAL;
		}
	}

	blob->back_bs_dev = bs_dev;
	blob->parent_id = SPDK_BLOBID_EXTERNAL_SNAPSHOT;

	return 0;
}

static void
blob_load_backing_dev(spdk_bs_sequence_t *seq, void *cb_arg)
{
	struct spdk_blob_load_ctx	*ctx = cb_arg;
	struct spdk_blob		*blob = ctx->blob;
	const void			*value;
	size_t				len;
	int				rc;

	if (blob_is_esnap_clone(blob)) {
		rc = blob_load_esnap(blob, seq->cpl.u.blob_handle.esnap_ctx);
		blob_load_final(ctx, rc);
		return;
	}

	if (spdk_blob_is_thin_provisioned(blob)) {
		rc = blob_get_xattr_value(blob, BLOB_SNAPSHOT, &value, &len, true);
		if (rc == 0) {
			if (len != sizeof(spdk_blob_id)) {
				blob_load_final(ctx, -EINVAL);
				return;
			}
			/* open snapshot blob and continue in the callback function */
			blob->parent_id = *(spdk_blob_id *)value;
			spdk_bs_open_blob(blob->bs, blob->parent_id,
					  blob_load_snapshot_cpl, ctx);
			return;
		} else {
			/* add zeroes_dev for thin provisioned blob */
			blob->back_bs_dev = bs_create_zeroes_dev();
		}
	} else {
		/* standard blob */
		blob->back_bs_dev = NULL;
	}
	blob_load_final(ctx, 0);
}

static void
blob_load_cpl_extents_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_load_ctx	*ctx = cb_arg;
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_blob_md_page	*page;
	uint64_t			i;
	uint32_t			crc;
	uint64_t			lba;
	void				*tmp;
	uint64_t			sz;

	if (bserrno) {
		SPDK_ERRLOG("Extent page read failed: %d\n", bserrno);
		blob_load_final(ctx, bserrno);
		return;
	}

	if (ctx->pages == NULL) {
		/* First iteration of this function, allocate buffer for single EXTENT_PAGE */
		ctx->pages = spdk_zmalloc(blob->bs->md_page_size, 0,
					  NULL, SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
		if (!ctx->pages) {
			blob_load_final(ctx, -ENOMEM);
			return;
		}
		ctx->num_pages = 1;
		ctx->next_extent_page = 0;
	} else {
		page = &ctx->pages[0];
		crc = blob_md_page_calc_crc(page);
		if (crc != page->crc) {
			blob_load_final(ctx, -EINVAL);
			return;
		}

		if (page->next != SPDK_INVALID_MD_PAGE) {
			blob_load_final(ctx, -EINVAL);
			return;
		}

		bserrno = blob_parse_extent_page(page, blob);
		if (bserrno) {
			blob_load_final(ctx, bserrno);
			return;
		}
	}

	for (i = ctx->next_extent_page; i < blob->active.num_extent_pages; i++) {
		if (blob->active.extent_pages[i] != 0) {
			/* Extent page was allocated, read and parse it. */
			lba = bs_md_page_to_lba(blob->bs, blob->active.extent_pages[i]);
			ctx->next_extent_page = i + 1;

			bs_sequence_read_dev(seq, &ctx->pages[0], lba,
					     bs_byte_to_lba(blob->bs, blob->bs->md_page_size),
					     blob_load_cpl_extents_cpl, ctx);
			return;
		} else {
			/* Thin provisioned blobs can point to unallocated extent pages.
			 * In this case blob size should be increased by up to the amount left in remaining_clusters_in_et. */

			sz = spdk_min(blob->remaining_clusters_in_et, SPDK_EXTENTS_PER_EP);
			blob->active.num_clusters += sz;
			blob->remaining_clusters_in_et -= sz;

			assert(spdk_blob_is_thin_provisioned(blob));
			assert(i + 1 < blob->active.num_extent_pages || blob->remaining_clusters_in_et == 0);

			tmp = realloc(blob->active.clusters, blob->active.num_clusters * sizeof(*blob->active.clusters));
			if (tmp == NULL) {
				blob_load_final(ctx, -ENOMEM);
				return;
			}
			memset(tmp + sizeof(*blob->active.clusters) * blob->active.cluster_array_size, 0,
			       sizeof(*blob->active.clusters) * (blob->active.num_clusters - blob->active.cluster_array_size));
			blob->active.clusters = tmp;
			blob->active.cluster_array_size = blob->active.num_clusters;
		}
	}

	blob_load_backing_dev(seq, ctx);
}

static void
blob_load_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_load_ctx	*ctx = cb_arg;
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_blob_md_page	*page;
	int				rc;
	uint32_t			crc;
	uint32_t			current_page;

	if (ctx->num_pages == 1) {
		current_page = bs_blobid_to_page(blob->id);
	} else {
		assert(ctx->num_pages != 0);
		page = &ctx->pages[ctx->num_pages - 2];
		current_page = page->next;
	}

	if (bserrno) {
		SPDK_ERRLOG("Metadata page %d read failed for blobid 0x%" PRIx64 ": %d\n",
			    current_page, blob->id, bserrno);
		blob_load_final(ctx, bserrno);
		return;
	}

	page = &ctx->pages[ctx->num_pages - 1];
	crc = blob_md_page_calc_crc(page);
	if (crc != page->crc) {
		SPDK_ERRLOG("Metadata page %d crc mismatch for blobid 0x%" PRIx64 "\n",
			    current_page, blob->id);
		blob_load_final(ctx, -EINVAL);
		return;
	}

	if (page->next != SPDK_INVALID_MD_PAGE) {
		struct spdk_blob_md_page *tmp_pages;
		uint32_t next_page = page->next;
		uint64_t next_lba = bs_md_page_to_lba(blob->bs, next_page);

		/* Read the next page */
		tmp_pages = spdk_realloc(ctx->pages, (sizeof(*page) * (ctx->num_pages + 1)), 0);
		if (tmp_pages == NULL) {
			blob_load_final(ctx, -ENOMEM);
			return;
		}
		ctx->num_pages++;
		ctx->pages = tmp_pages;

		bs_sequence_read_dev(seq, &ctx->pages[ctx->num_pages - 1],
				     next_lba,
				     bs_byte_to_lba(blob->bs, sizeof(*page)),
				     blob_load_cpl, ctx);
		return;
	}

	/* Parse the pages */
	rc = blob_parse(ctx->pages, ctx->num_pages, blob);
	if (rc) {
		blob_load_final(ctx, rc);
		return;
	}

	if (blob->extent_table_found == true) {
		/* If EXTENT_TABLE was found, that means support for it should be enabled. */
		assert(blob->extent_rle_found == false);
		blob->use_extent_table = true;
	} else {
		/* If EXTENT_RLE or no extent_* descriptor was found disable support
		 * for extent table. No extent_* descriptors means that blob has length of 0
		 * and no extent_rle descriptors were persisted for it.
		 * EXTENT_TABLE if used, is always present in metadata regardless of length. */
		blob->use_extent_table = false;
	}

	/* Check the clear_method stored in metadata vs what may have been passed
	 * via spdk_bs_open_blob_ext() and update accordingly.
	 */
	blob_update_clear_method(blob);

	spdk_free(ctx->pages);
	ctx->pages = NULL;

	if (blob->extent_table_found) {
		blob_load_cpl_extents_cpl(seq, ctx, 0);
	} else {
		blob_load_backing_dev(seq, ctx);
	}
}

/* Load a blob from disk given a blobid */
static void
blob_load(spdk_bs_sequence_t *seq, struct spdk_blob *blob,
	  spdk_bs_sequence_cpl cb_fn, void *cb_arg)
{
	struct spdk_blob_load_ctx *ctx;
	struct spdk_blob_store *bs;
	uint32_t page_num;
	uint64_t lba;

	blob_verify_md_op(blob);

	bs = blob->bs;

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(seq, cb_arg, -ENOMEM);
		return;
	}

	ctx->blob = blob;
	ctx->pages =  spdk_malloc(bs->md_page_size, 0, NULL, SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->pages) {
		free(ctx);
		cb_fn(seq, cb_arg, -ENOMEM);
		return;
	}
	ctx->num_pages = 1;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->seq = seq;

	page_num = bs_blobid_to_page(blob->id);
	lba = bs_md_page_to_lba(blob->bs, page_num);

	blob->state = SPDK_BLOB_STATE_LOADING;

	bs_sequence_read_dev(seq, &ctx->pages[0], lba,
			     bs_byte_to_lba(bs, bs->md_page_size),
			     blob_load_cpl, ctx);
}

/* How far a persist got in replacing the blob's md pages (all but the root
 * page, whose place is fixed by the blob id). A persist that fails uses it to
 * leave the pages consistent for the next one: blob_persist_failed(). */
enum blob_persist_md_step {
	/* No md page claimed. */
	BLOB_PERSIST_MD_NONE,
	/* blob_persist_generate_new_md() claimed the new pages (active.pages). */
	BLOB_PERSIST_MD_CLAIMED,
	/* The root page write was submitted: the root page on disk may point at
	 * the old pages (clean.pages) or at the new ones. */
	BLOB_PERSIST_MD_ROOT_SUBMITTED,
	/* The root page points at the new pages; the old ones were released. */
	BLOB_PERSIST_MD_OLD_RELEASED,
};

struct spdk_blob_persist_ctx {
	struct spdk_blob		*blob;

	struct spdk_blob_md_page	*pages;
	uint32_t			next_extent_page;
	struct spdk_blob_md_page	*extent_page;
	enum blob_persist_md_step	md_step;

	spdk_bs_sequence_t		*seq;
	spdk_bs_sequence_cpl		cb_fn;
	void				*cb_arg;
	/* The result of the persist this ctx waited for. */
	int				bserrno;
	TAILQ_ENTRY(spdk_blob_persist_ctx) link;
};

static void
bs_batch_clear_dev(struct spdk_blob *blob, spdk_bs_batch_t *batch, uint64_t lba,
		   uint64_t lba_count)
{
	switch (blob->clear_method) {
	case BLOB_CLEAR_WITH_DEFAULT:
	case BLOB_CLEAR_WITH_UNMAP:
		bs_batch_unmap_dev(batch, lba, lba_count);
		break;
	case BLOB_CLEAR_WITH_WRITE_ZEROES:
		bs_batch_write_zeroes_dev(batch, lba, lba_count);
		break;
	case BLOB_CLEAR_WITH_NONE:
	default:
		break;
	}
}

/*
 * io_unit_size and md_page_size were added to the super block after the initial
 * format; blobstores created before that have them zeroed on disk, so treat zero
 * as unset and fall back to the size that was fixed at the time.
 */
static void
bs_super_set_defaults_if_unset(struct spdk_bs_super_block *super)
{
	if (super->io_unit_size == 0) {
		super->io_unit_size = SPDK_BS_PAGE_SIZE;
	}
	if (super->md_page_size == 0) {
		super->md_page_size = SPDK_BS_PAGE_SIZE;
	}
}

/*
 * The md pages reserved for the used-cluster mask: from its start up to the used-blobid mask,
 * a region fixed at creation. A version 2 super block has no used-blobid mask (its start and
 * length are 0), and nothing was reserved there beyond the mask itself.
 */
static uint32_t
bs_super_max_used_cluster_mask_len(const struct spdk_bs_super_block *super)
{
	if (super->used_blobid_mask_len == 0) {
		return super->used_cluster_mask_len;
	}

	return super->used_blobid_mask_start - super->used_cluster_mask_start;
}

static uint64_t bs_md_mask_pages(uint64_t bits, uint32_t md_page_size);

/*
 * The layout a super block names, checked before a load, a grow or a dump divides by,
 * multiplies with or allocates from its fields: the regions in the order spdk_bs_init() lays
 * them out (super block, used-page mask, used-cluster mask with its room, used-blobid mask,
 * md pages), each mask long enough for what it tracks, the md pages inside the store, and every
 * page number within 32 bits. Each rule holds for every layout spdk_bs_init() and the grows
 * write: a length is checked as "at least", never "equal", so that a store this code wrote
 * always passes. The defaults of a field written as 0 are computed here as
 * bs_super_set_defaults_if_unset() and bs_parse_super() apply them later; nothing is changed.
 * Returns -EILSEQ, the answer for a super block that names no usable store.
 */
static int
bs_super_check_layout(const struct spdk_bs_super_block *super, const struct spdk_bs_dev *dev)
{
	uint64_t page_size, io_unit_size, size, cluster_size, clusters;
	uint64_t cluster_mask_limit, md_end;

	page_size = super->md_page_size != 0 ? super->md_page_size : SPDK_BS_PAGE_SIZE;
	io_unit_size = super->io_unit_size != 0 ? super->io_unit_size : SPDK_BS_PAGE_SIZE;
	size = super->size != 0 ? super->size : dev->blockcnt * dev->blocklen;
	cluster_size = super->cluster_size;

	/* A divisor of the size and of the per-cluster fields, and a multiple of a block */
	if (cluster_size == 0 || cluster_size % SPDK_BS_PAGE_SIZE != 0 ||
	    cluster_size < dev->blocklen) {
		SPDK_NOTICELOG("Super block layout: cluster_size %" PRIu64 " is not a non-zero multiple "
			       "of %u of at least the block length %" PRIu32 "\n",
			       cluster_size, SPDK_BS_PAGE_SIZE, dev->blocklen);
		return -EILSEQ;
	}

	/* An md page holds a 4 KiB page structure, and pages_per_cluster is a divisor */
	if (page_size < SPDK_BS_PAGE_SIZE || page_size > cluster_size) {
		SPDK_NOTICELOG("Super block layout: md_page_size %" PRIu64 " is not between %u and the "
			       "cluster size %" PRIu64 "\n", page_size, SPDK_BS_PAGE_SIZE, cluster_size);
		return -EILSEQ;
	}

	/* io_units_per_cluster is a divisor */
	if (io_unit_size > cluster_size) {
		SPDK_NOTICELOG("Super block layout: io_unit_size %" PRIu64 " is more than the cluster "
			       "size %" PRIu64 "\n", io_unit_size, cluster_size);
		return -EILSEQ;
	}

	/* The cluster bit arrays count in 32 bits */
	clusters = size / cluster_size;
	if (clusters == 0 || clusters > UINT32_MAX) {
		SPDK_NOTICELOG("Super block layout: size %" PRIu64 " makes %" PRIu64 " clusters of %"
			       PRIu64 ", not between 1 and %" PRIu32 "\n",
			       size, clusters, cluster_size, UINT32_MAX);
		return -EILSEQ;
	}

	if (super->md_len == 0) {
		SPDK_NOTICELOG("Super block layout: md_len is 0\n");
		return -EILSEQ;
	}

	/* The used-page mask: after the super block, md_len bits, before the used-cluster mask */
	if (super->used_page_mask_start == 0 ||
	    super->used_page_mask_len < bs_md_mask_pages(super->md_len, page_size) ||
	    (uint64_t)super->used_page_mask_start + super->used_page_mask_len >
	    super->used_cluster_mask_start) {
		SPDK_NOTICELOG("Super block layout: used_page_mask_start %" PRIu32 ", used_page_mask_len %"
			       PRIu32 " do not hold %" PRIu32 " md pages before used_cluster_mask_start %"
			       PRIu32 "\n", super->used_page_mask_start, super->used_page_mask_len,
			       super->md_len, super->used_cluster_mask_start);
		return -EILSEQ;
	}

	/* The used-cluster mask: a bit per cluster, inside its room (up to the used-blobid mask,
	 * or the md pages when a version 2 super block has none) */
	cluster_mask_limit = super->used_blobid_mask_len != 0 ? super->used_blobid_mask_start :
			     super->md_start;
	if (super->used_cluster_mask_len < bs_md_mask_pages(clusters, page_size) ||
	    (uint64_t)super->used_cluster_mask_start + super->used_cluster_mask_len >
	    cluster_mask_limit) {
		SPDK_NOTICELOG("Super block layout: used_cluster_mask_start %" PRIu32
			       ", used_cluster_mask_len %" PRIu32 " do not hold %" PRIu64
			       " clusters before page %" PRIu64 "\n", super->used_cluster_mask_start,
			       super->used_cluster_mask_len, clusters, cluster_mask_limit);
		return -EILSEQ;
	}

	/* The used-blobid mask: md_len bits, before the md pages */
	if (super->used_blobid_mask_len != 0 &&
	    (super->used_blobid_mask_len < bs_md_mask_pages(super->md_len, page_size) ||
	     (uint64_t)super->used_blobid_mask_start + super->used_blobid_mask_len >
	     super->md_start)) {
		SPDK_NOTICELOG("Super block layout: used_blobid_mask_start %" PRIu32
			       ", used_blobid_mask_len %" PRIu32 " do not hold %" PRIu32
			       " md pages before md_start %" PRIu32 "\n", super->used_blobid_mask_start,
			       super->used_blobid_mask_len, super->md_len, super->md_start);
		return -EILSEQ;
	}

	/* The md pages: 32-bit page numbers, inside the store's clusters */
	md_end = (uint64_t)super->md_start + super->md_len;
	if (md_end > UINT32_MAX ||
	    spdk_divide_round_up(md_end, cluster_size / page_size) > clusters) {
		SPDK_NOTICELOG("Super block layout: md_start %" PRIu32 ", md_len %" PRIu32
			       " end past the store's %" PRIu64 " clusters or page %" PRIu32 "\n",
			       super->md_start, super->md_len, clusters, UINT32_MAX);
		return -EILSEQ;
	}

	return 0;
}

static int
bs_super_validate(struct spdk_bs_super_block *super, struct spdk_blob_store *bs)
{
	uint32_t	crc;
	static const char zeros[SPDK_BLOBSTORE_TYPE_LENGTH];

	if (super->version > SPDK_BS_VERSION ||
	    super->version < SPDK_BS_INITIAL_VERSION) {
		return -EILSEQ;
	}

	if (memcmp(super->signature, SPDK_BS_SUPER_BLOCK_SIG,
		   sizeof(super->signature)) != 0) {
		return -EILSEQ;
	}

	crc = blob_md_page_calc_crc(super);
	if (crc != super->crc) {
		return -EILSEQ;
	}

	if (memcmp(&bs->bstype, &super->bstype, SPDK_BLOBSTORE_TYPE_LENGTH) == 0) {
		SPDK_DEBUGLOG(blob, "Bstype matched - loading blobstore\n");
	} else if (memcmp(&bs->bstype, zeros, SPDK_BLOBSTORE_TYPE_LENGTH) == 0) {
		SPDK_DEBUGLOG(blob, "Bstype wildcard used - loading blobstore regardless bstype\n");
	} else {
		SPDK_DEBUGLOG(blob, "Unexpected bstype\n");
		SPDK_LOGDUMP(blob, "Expected:", bs->bstype.bstype, SPDK_BLOBSTORE_TYPE_LENGTH);
		SPDK_LOGDUMP(blob, "Found:", super->bstype.bstype, SPDK_BLOBSTORE_TYPE_LENGTH);
		return -ENXIO;
	}

	if (super->size > bs->dev->blockcnt * bs->dev->blocklen) {
		SPDK_NOTICELOG("Size mismatch, dev size: %" PRIu64 ", blobstore size: %" PRIu64 "\n",
			       bs->dev->blockcnt * bs->dev->blocklen, super->size);
		return -EILSEQ;
	}

	return bs_super_check_layout(super, bs->dev);
}

static void bs_mark_dirty(spdk_bs_sequence_t *seq, struct spdk_blob_store *bs,
			  spdk_bs_sequence_cpl cb_fn, void *cb_arg);

static void
blob_persist_complete_cb(void *arg)
{
	struct spdk_blob_persist_ctx *ctx = arg;

	/* Call user callback */
	ctx->cb_fn(ctx->seq, ctx->cb_arg, ctx->bserrno);

	/* Free the memory */
	spdk_free(ctx->pages);
	free(ctx);
}

static void blob_persist_start(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno);

/*
 * A persist failed. The blob stays DIRTY (blob_persist_generate_new_md() marked
 * it CLEAN before writing), so a later sync or close writes it again instead of
 * returning success with the change still not on disk. Its md pages are left so
 * that this retry neither leaks pages nor releases one twice:
 * - before the root page write was submitted, nothing on disk points at the
 *   new pages: release them;
 * - once it was submitted, the root page on disk may point at the old pages or
 *   at the new ones: keep both in clean.pages, which the next persist zeroes
 *   and releases once it has written its own root page;
 * - once the old pages were released, only the new ones are left.
 */
static void
blob_persist_failed(struct spdk_blob_persist_ctx *ctx)
{
	struct spdk_blob	*blob = ctx->blob;
	struct spdk_blob_store	*bs = blob->bs;
	uint32_t		*pages, base, num_new, i;

	blob->state = SPDK_BLOB_STATE_DIRTY;
	/* Until a persist succeeds: a later failure that stops before its own
	 * root write leaves this root page on disk. */
	if (ctx->md_step >= BLOB_PERSIST_MD_ROOT_SUBMITTED) {
		blob->md_root_may_be_new = true;
	}

	switch (ctx->md_step) {
	case BLOB_PERSIST_MD_NONE:
		return;
	case BLOB_PERSIST_MD_CLAIMED:
		spdk_spin_lock(&bs->used_lock);
		for (i = 1; i < blob->active.num_pages; i++) {
			bs_release_md_page(bs, blob->active.pages[i]);
		}
		spdk_spin_unlock(&bs->used_lock);
		return;
	case BLOB_PERSIST_MD_OLD_RELEASED:
		blob->clean.num_pages = spdk_min(blob->clean.num_pages, 1);
	/* fallthrough */
	case BLOB_PERSIST_MD_ROOT_SUBMITTED:
		if (blob->active.num_pages <= 1) {
			return;
		}
		/* Entry 0 is the root page, which is never released by a persist. */
		base = spdk_max(blob->clean.num_pages, 1);
		num_new = blob->active.num_pages - 1;
		pages = realloc(blob->clean.pages, (base + num_new) * sizeof(*pages));
		if (pages == NULL) {
			SPDK_ERRLOG("blob 0x%" PRIx64 ": %" PRIu32 " md pages stay in use until a dirty "
				    "load rebuilds the md page mask\n", blob->id, num_new);
			return;
		}
		pages[0] = bs_blobid_to_page(blob->id);
		memcpy(&pages[base], &blob->active.pages[1], num_new * sizeof(*pages));
		blob->clean.pages = pages;
		blob->clean.num_pages = base + num_new;
		return;
	}
}

static void
blob_persist_start_next(void *arg)
{
	struct spdk_blob_persist_ctx *ctx = arg;

	bs_mark_dirty(ctx->seq, ctx->blob->bs, blob_persist_start, ctx);
}

static void
blob_persist_complete(spdk_bs_sequence_t *seq, struct spdk_blob_persist_ctx *ctx, int bserrno)
{
	struct spdk_blob_persist_ctx	*next_persist, *tmp;
	struct spdk_blob		*blob = ctx->blob;

	if (bserrno == 0) {
		blob_mark_clean(blob);
		blob->md_root_may_be_new = false;
	} else {
		blob_persist_failed(ctx);
	}

	assert(ctx == TAILQ_FIRST(&blob->persists_to_complete));

	/* Complete all persists that were pending when the current persist started.
	 * Each gets the result: only the first one's sequence carried the I/O, and
	 * an error without I/O (e.g. no free md page) reaches no sequence. */
	TAILQ_FOREACH_SAFE(next_persist, &blob->persists_to_complete, link, tmp) {
		TAILQ_REMOVE(&blob->persists_to_complete, next_persist, link);
		next_persist->bserrno = bserrno;
		spdk_thread_send_msg(spdk_get_thread(), blob_persist_complete_cb, next_persist);
	}

	if (TAILQ_EMPTY(&blob->pending_persists)) {
		return;
	}

	/* Queue up all pending persists for completion and start blob persist with first one */
	TAILQ_SWAP(&blob->persists_to_complete, &blob->pending_persists, spdk_blob_persist_ctx, link);
	next_persist = TAILQ_FIRST(&blob->persists_to_complete);

	blob->state = SPDK_BLOB_STATE_DIRTY;
	if (bserrno != 0) {
		/* After the completions queued above: a waiter undoes the in-memory
		 * change of its failed persist in its completion (a failed insert
		 * clears its extent table entry, blob_insert_cluster_undo()), and the
		 * next persist must not write that change. */
		spdk_thread_send_msg(spdk_get_thread(), blob_persist_start_next, next_persist);
		return;
	}
	/* On the next persist's own sequence: seq is finished by the completion
	 * queued above, and may be reused while this persist still does I/O. */
	bs_mark_dirty(next_persist->seq, blob->bs, blob_persist_start, next_persist);
}

static void
blob_persist_clear_extents_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_persist_ctx	*ctx = cb_arg;
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_blob_store		*bs = blob->bs;
	size_t				i;

	if (bserrno != 0) {
		blob_persist_complete(seq, ctx, bserrno);
		return;
	}

	spdk_spin_lock(&bs->used_lock);

	/* Release all extent_pages that were truncated */
	for (i = blob->active.num_extent_pages; i < blob->active.extent_pages_array_size; i++) {
		/* Nothing to release if it was not allocated */
		if (blob->active.extent_pages[i] != 0) {
			bs_release_md_page(bs, blob->active.extent_pages[i]);
		}
	}

	spdk_spin_unlock(&bs->used_lock);

	if (blob->active.num_extent_pages == 0) {
		free(blob->active.extent_pages);
		blob->active.extent_pages = NULL;
		blob->active.extent_pages_array_size = 0;
	} else if (blob->active.num_extent_pages != blob->active.extent_pages_array_size) {
#ifndef __clang_analyzer__
		void *tmp;

		/* scan-build really can't figure reallocs, workaround it */
		tmp = realloc(blob->active.extent_pages, sizeof(uint32_t) * blob->active.num_extent_pages);
		assert(tmp != NULL);
		blob->active.extent_pages = tmp;
#endif
		blob->active.extent_pages_array_size = blob->active.num_extent_pages;
	}

	blob_persist_complete(seq, ctx, bserrno);
}

static void
blob_persist_clear_extents(spdk_bs_sequence_t *seq, struct spdk_blob_persist_ctx *ctx)
{
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_blob_store		*bs = blob->bs;
	size_t				i;
	uint64_t                        lba;
	uint64_t                        lba_count;
	spdk_bs_batch_t                 *batch;

	batch = bs_sequence_to_batch(seq, blob_persist_clear_extents_cpl, ctx);
	lba_count = bs_byte_to_lba(bs, bs->md_page_size);

	/* Clear all extent_pages that were truncated */
	for (i = blob->active.num_extent_pages; i < blob->active.extent_pages_array_size; i++) {
		/* Nothing to clear if it was not allocated */
		if (blob->active.extent_pages[i] != 0) {
			lba = bs_md_page_to_lba(bs, blob->active.extent_pages[i]);
			bs_batch_write_zeroes_dev(batch, lba, lba_count);
		}
	}

	bs_batch_close(batch);
}

static void
blob_persist_clear_clusters_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_persist_ctx	*ctx = cb_arg;
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_blob_store		*bs = blob->bs;
	size_t				i;

	if (bserrno != 0) {
		blob_persist_complete(seq, ctx, bserrno);
		return;
	}

	spdk_spin_lock(&bs->used_lock);
	/* Release all clusters that were truncated */
	for (i = blob->active.num_clusters; i < blob->active.cluster_array_size; i++) {
		uint32_t cluster_num = bs_lba_to_cluster(bs, blob->active.clusters[i]);

		/* Nothing to release if it was not allocated */
		if (blob->active.clusters[i] != 0) {
			bs_release_cluster(bs, cluster_num);
		}
	}
	spdk_spin_unlock(&bs->used_lock);

	if (blob->active.num_clusters == 0) {
		free(blob->active.clusters);
		blob->active.clusters = NULL;
		blob->active.cluster_array_size = 0;
	} else if (blob->active.num_clusters != blob->active.cluster_array_size) {
#ifndef __clang_analyzer__
		void *tmp;

		/* scan-build really can't figure reallocs, workaround it */
		tmp = realloc(blob->active.clusters, sizeof(*blob->active.clusters) * blob->active.num_clusters);
		assert(tmp != NULL);
		blob->active.clusters = tmp;

#endif
		blob->active.cluster_array_size = blob->active.num_clusters;
	}

	/* Move on to clearing extent pages */
	blob_persist_clear_extents(seq, ctx);
}

static int
lba_cmp(const void *a, const void *b)
{
	uint64_t ua = *(const uint64_t *)a;
	uint64_t ub = *(const uint64_t *)b;

	if (ua < ub) {
		return -1;
	}
	if (ua > ub) {
		return 1;
	}
	return 0;
}

static void
blob_persist_clear_clusters(spdk_bs_sequence_t *seq, struct spdk_blob_persist_ctx *ctx)
{
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_blob_store		*bs = blob->bs;
	spdk_bs_batch_t			*batch;
	size_t				i;
	uint64_t			lba;
	uint64_t			lba_count;

	/* Clusters don't move around in blobs. The list shrinks or grows
	 * at the end, but no changes ever occur in the middle of the list.
	 */

	batch = bs_sequence_to_batch(seq, blob_persist_clear_clusters_cpl, ctx);

	/* Clear all clusters that were truncated */
	lba = 0;
	lba_count = 0;

	if (blob->active.cluster_array_size > blob->active.num_clusters) {
		qsort(&blob->active.clusters[blob->active.num_clusters],
		      blob->active.cluster_array_size - blob->active.num_clusters, sizeof(uint64_t), lba_cmp);
	}
	for (i = blob->active.num_clusters; i < blob->active.cluster_array_size; i++) {
		uint64_t next_lba = blob->active.clusters[i];
		uint64_t next_lba_count = bs_cluster_to_lba(bs, 1);

		if (next_lba > 0 && (lba + lba_count) == next_lba) {
			/* This cluster is contiguous with the previous one. */
			lba_count += next_lba_count;
			continue;
		} else if (next_lba == 0) {
			continue;
		}

		/* This cluster is not contiguous with the previous one. */

		/* If a run of LBAs previously existing, clear them now */
		if (lba_count > 0) {
			bs_batch_clear_dev(ctx->blob, batch, lba, lba_count);
		}

		/* Start building the next batch */
		lba = next_lba;
		if (next_lba > 0) {
			lba_count = next_lba_count;
		} else {
			lba_count = 0;
		}
	}

	/* If we ended with a contiguous set of LBAs, clear them now */
	if (lba_count > 0) {
		bs_batch_clear_dev(ctx->blob, batch, lba, lba_count);
	}

	bs_batch_close(batch);
}

static void
blob_persist_zero_pages_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_persist_ctx	*ctx = cb_arg;
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_blob_store		*bs = blob->bs;
	size_t				i;

	if (bserrno != 0) {
		blob_persist_complete(seq, ctx, bserrno);
		return;
	}

	spdk_spin_lock(&bs->used_lock);

	/* This loop starts at 1 because the first page is special and handled
	 * below. The pages (except the first) are never written in place,
	 * so any pages in the clean list must be zeroed.
	 */
	for (i = 1; i < blob->clean.num_pages; i++) {
		bs_release_md_page(bs, blob->clean.pages[i]);
	}

	if (blob->active.num_pages == 0) {
		uint32_t page_num;

		page_num = bs_blobid_to_page(blob->id);
		bs_release_md_page(bs, page_num);
	}

	spdk_spin_unlock(&bs->used_lock);

	if (ctx->md_step == BLOB_PERSIST_MD_ROOT_SUBMITTED) {
		ctx->md_step = BLOB_PERSIST_MD_OLD_RELEASED;
	}

	/* Move on to clearing clusters */
	blob_persist_clear_clusters(seq, ctx);
}

static void
blob_persist_zero_pages(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_persist_ctx	*ctx = cb_arg;
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_blob_store		*bs = blob->bs;
	uint64_t			lba;
	uint64_t			lba_count;
	spdk_bs_batch_t			*batch;
	size_t				i;

	if (bserrno != 0) {
		blob_persist_complete(seq, ctx, bserrno);
		return;
	}

	batch = bs_sequence_to_batch(seq, blob_persist_zero_pages_cpl, ctx);

	lba_count = bs_byte_to_lba(bs, bs->md_page_size);

	/* This loop starts at 1 because the first page is special: it is
	 * written in place, and zeroed only by a delete, before this step
	 * (blob_persist_zero_root_page()). The pages (except the first) are
	 * never written in place, so any pages in the clean list must be zeroed.
	 */
	for (i = 1; i < blob->clean.num_pages; i++) {
		lba = bs_md_page_to_lba(bs, blob->clean.pages[i]);

		bs_batch_write_zeroes_dev(batch, lba, lba_count);
	}

	bs_batch_close(batch);
}

/*
 * A delete zeroes the root page first, and the other pages of its chain only
 * once that write completed. Zeroing them all at once would let a crash or a
 * failed write leave a valid root page pointing at a zeroed chain page, which
 * the next dirty load rejects with -EILSEQ (bs_load_replay_md_cpl()): one
 * interrupted delete would make the whole blobstore fail to load. With the
 * root page zeroed first, a crash leaves at most chain and extent pages that
 * no root page references, which recovery ignores and frees.
 */
static void
blob_persist_zero_root_page(spdk_bs_sequence_t *seq, struct spdk_blob_persist_ctx *ctx)
{
	struct spdk_blob	*blob = ctx->blob;
	struct spdk_blob_store	*bs = blob->bs;

	assert(blob->active.num_pages == 0);
	/* The first page in the metadata goes where the blobid indicates */
	bs_sequence_write_zeroes_dev(seq, bs_md_page_to_lba(bs, bs_blobid_to_page(blob->id)),
				     bs_byte_to_lba(bs, bs->md_page_size),
				     blob_persist_zero_pages, ctx);
}

static void
blob_persist_write_page_root(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_persist_ctx	*ctx = cb_arg;
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_blob_store		*bs = blob->bs;
	uint64_t			lba;
	uint32_t			lba_count;
	struct spdk_blob_md_page	*page;

	if (bserrno != 0) {
		blob_persist_complete(seq, ctx, bserrno);
		return;
	}

	if (blob->active.num_pages == 0) {
		/* Move on to the next step */
		blob_persist_zero_root_page(seq, ctx);
		return;
	}

	lba_count = bs_byte_to_lba(bs, bs->md_page_size);

	page = &ctx->pages[0];
	/* The first page in the metadata goes where the blobid indicates */
	lba = bs_md_page_to_lba(bs, bs_blobid_to_page(blob->id));

	ctx->md_step = BLOB_PERSIST_MD_ROOT_SUBMITTED;
	bs_sequence_write_dev(seq, page, lba, lba_count,
			      blob_persist_zero_pages, ctx);
}

static void
blob_persist_write_page_chain(spdk_bs_sequence_t *seq, struct spdk_blob_persist_ctx *ctx)
{
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_blob_store		*bs = blob->bs;
	uint64_t			lba;
	uint32_t			lba_count;
	struct spdk_blob_md_page	*page;
	spdk_bs_batch_t			*batch;
	size_t				i;

	/* Clusters don't move around in blobs. The list shrinks or grows
	 * at the end, but no changes ever occur in the middle of the list.
	 */

	lba_count = bs_byte_to_lba(bs, sizeof(*page));

	batch = bs_sequence_to_batch(seq, blob_persist_write_page_root, ctx);

	/* This starts at 1. The root page is not written until
	 * all of the others are finished
	 */
	for (i = 1; i < blob->active.num_pages; i++) {
		page = &ctx->pages[i];
		assert(page->sequence_num == i);

		lba = bs_md_page_to_lba(bs, blob->active.pages[i]);

		bs_batch_write_dev(batch, page, lba, lba_count);
	}

	bs_batch_close(batch);
}

static int
blob_resize(struct spdk_blob *blob, uint64_t sz)
{
	uint64_t	i;
	uint64_t	*tmp;
	uint64_t	cluster;
	uint32_t	lfmd; /*  lowest free md page */
	uint64_t	num_clusters;
	uint32_t	*ep_tmp;
	uint64_t	new_num_ep = 0, current_num_ep = 0;
	struct spdk_blob_store *bs;
	int		rc;

	bs = blob->bs;

	blob_verify_md_op(blob);

	if (blob->active.num_clusters == sz) {
		return 0;
	}

	if (blob->active.num_clusters < blob->active.cluster_array_size) {
		/* If this blob was resized to be larger, then smaller, then
		 * larger without syncing, then the cluster array already
		 * contains spare assigned clusters we can use.
		 */
		num_clusters = spdk_min(blob->active.cluster_array_size,
					sz);
	} else {
		num_clusters = blob->active.num_clusters;
	}

	if (blob->use_extent_table) {
		/* Round up since every cluster beyond current Extent Table size,
		 * requires new extent page. */
		new_num_ep = spdk_divide_round_up(sz, SPDK_EXTENTS_PER_EP);
		current_num_ep = spdk_divide_round_up(num_clusters, SPDK_EXTENTS_PER_EP);
	}

	assert(!spdk_spin_held(&bs->used_lock));

	/* Check first that we have enough clusters and md pages before we start claiming them.
	 * bs->used_lock is held to ensure that clusters we think are free are still free when we go
	 * to claim them later in this function.
	 */
	if (sz > num_clusters && spdk_blob_is_thin_provisioned(blob) == false) {
		spdk_spin_lock(&bs->used_lock);
		if ((sz - num_clusters) > bs->num_free_clusters) {
			rc = -ENOSPC;
			goto out;
		}
		lfmd = 0;
		for (i = current_num_ep; i < new_num_ep ; i++) {
			lfmd = spdk_bit_array_find_first_clear(blob->bs->used_md_pages, lfmd);
			if (lfmd == UINT32_MAX) {
				/* No more free md pages. Cannot satisfy the request */
				rc = -ENOSPC;
				goto out;
			}
		}
	}

	if (sz > num_clusters) {
		/* Expand the cluster array if necessary.
		 * We only shrink the array when persisting.
		 */
		tmp = realloc(blob->active.clusters, sizeof(*blob->active.clusters) * sz);
		if (sz > 0 && tmp == NULL) {
			rc = -ENOMEM;
			goto out;
		}
		memset(tmp + blob->active.cluster_array_size, 0,
		       sizeof(*blob->active.clusters) * (sz - blob->active.cluster_array_size));
		blob->active.clusters = tmp;
		blob->active.cluster_array_size = sz;

		/* Expand the extents table, only if enough clusters were added */
		if (new_num_ep > current_num_ep && blob->use_extent_table) {
			ep_tmp = realloc(blob->active.extent_pages, sizeof(*blob->active.extent_pages) * new_num_ep);
			if (new_num_ep > 0 && ep_tmp == NULL) {
				rc = -ENOMEM;
				goto out;
			}
			memset(ep_tmp + blob->active.extent_pages_array_size, 0,
			       sizeof(*blob->active.extent_pages) * (new_num_ep - blob->active.extent_pages_array_size));
			blob->active.extent_pages = ep_tmp;
			blob->active.extent_pages_array_size = new_num_ep;
		}
	}

	blob->state = SPDK_BLOB_STATE_DIRTY;

	if (spdk_blob_is_thin_provisioned(blob) == false) {
		cluster = 0;
		lfmd = 0;
		for (i = num_clusters; i < sz; i++) {
			bs_allocate_cluster(blob, i, &cluster, &lfmd, true);
			/* Do not increment lfmd here.  lfmd will get updated
			 * to the md_page allocated (if any) when a new extent
			 * page is needed.  Just pass that value again,
			 * bs_allocate_cluster will just start at that index
			 * to find the next free md_page when needed.
			 */
		}
	}

	/* If we are shrinking the blob, we must adjust num_allocated_clusters */
	for (i = sz; i < num_clusters; i++) {
		if (blob->active.clusters[i] != 0) {
			blob->active.num_allocated_clusters--;
		}
	}

	blob->active.num_clusters = sz;
	blob->active.num_extent_pages = new_num_ep;

	rc = 0;
out:
	if (spdk_spin_held(&bs->used_lock)) {
		spdk_spin_unlock(&bs->used_lock);
	}

	return rc;
}

static void
blob_persist_generate_new_md(struct spdk_blob_persist_ctx *ctx)
{
	spdk_bs_sequence_t *seq = ctx->seq;
	struct spdk_blob *blob = ctx->blob;
	struct spdk_blob_store *bs = blob->bs;
	uint64_t i;
	uint32_t page_num, num_pages;
	void *tmp;
	int rc;

	/* Generate the new metadata. Into a local count: blob_serialize() sets it
	 * to 0 before its first allocation, and a failure must not leave
	 * active.num_pages at 0, which means that the blob is being deleted (the
	 * next persist would delete it). */
	rc = blob_serialize(blob, &ctx->pages, &num_pages);
	if (rc < 0) {
		blob_persist_complete(seq, ctx, rc);
		return;
	}

	assert(num_pages >= 1);

	/* Resize the cache of page indices */
	tmp = realloc(blob->active.pages, num_pages * sizeof(*blob->active.pages));
	if (!tmp) {
		blob_persist_complete(seq, ctx, -ENOMEM);
		return;
	}
	blob->active.pages = tmp;
	blob->active.num_pages = num_pages;

	/* Assign this metadata to pages. This requires two passes - one to verify that there are
	 * enough pages and a second to actually claim them. The used_lock is held across
	 * both passes to ensure things don't change in the middle.
	 */
	spdk_spin_lock(&bs->used_lock);
	page_num = 0;
	/* Note that this loop starts at one. The first page location is fixed by the blobid. */
	for (i = 1; i < blob->active.num_pages; i++) {
		page_num = spdk_bit_array_find_first_clear(bs->used_md_pages, page_num);
		if (page_num == UINT32_MAX) {
			spdk_spin_unlock(&bs->used_lock);
			/* Out of md pages: the metadata region is full. Not -ENOMEM,
			 * which the bdev layer retries without end. */
			blob_persist_complete(seq, ctx, -ENOSPC);
			return;
		}
		page_num++;
	}

	page_num = 0;
	blob->active.pages[0] = bs_blobid_to_page(blob->id);
	for (i = 1; i < blob->active.num_pages; i++) {
		page_num = spdk_bit_array_find_first_clear(bs->used_md_pages, page_num);
		ctx->pages[i - 1].next = page_num;
		/* Now that previous metadata page is complete, calculate the crc for it. */
		ctx->pages[i - 1].crc = blob_md_page_calc_crc(&ctx->pages[i - 1]);
		blob->active.pages[i] = page_num;
		bs_claim_md_page(bs, page_num);
		SPDK_DEBUGLOG(blob, "Claiming page %u for blob 0x%" PRIx64 "\n", page_num,
			      blob->id);
		page_num++;
	}
	spdk_spin_unlock(&bs->used_lock);
	ctx->md_step = BLOB_PERSIST_MD_CLAIMED;
	ctx->pages[i - 1].crc = blob_md_page_calc_crc(&ctx->pages[i - 1]);
	/* Start writing the metadata from last page to first */
	blob->state = SPDK_BLOB_STATE_CLEAN;
	blob_persist_write_page_chain(seq, ctx);
}

static void
blob_persist_write_extent_pages(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_persist_ctx	*ctx = cb_arg;
	struct spdk_blob		*blob = ctx->blob;
	size_t				i;
	uint32_t			extent_page_id;
	uint32_t                        page_count = 0;
	int				rc;

	if (ctx->extent_page != NULL) {
		spdk_free(ctx->extent_page);
		ctx->extent_page = NULL;
	}

	if (bserrno != 0) {
		blob_persist_complete(seq, ctx, bserrno);
		return;
	}

	/* Only write out Extent Pages when blob was resized. */
	for (i = ctx->next_extent_page; i < blob->active.extent_pages_array_size; i++) {
		extent_page_id = blob->active.extent_pages[i];
		if (extent_page_id == 0) {
			/* No Extent Page to persist */
			assert(spdk_blob_is_thin_provisioned(blob));
			continue;
		}
		assert(spdk_bit_array_get(blob->bs->used_md_pages, extent_page_id));
		ctx->next_extent_page = i + 1;
		rc = blob_serialize_add_page(ctx->blob, &ctx->extent_page, &page_count, &ctx->extent_page);
		if (rc < 0) {
			blob_persist_complete(seq, ctx, rc);
			return;
		}

		blob->state = SPDK_BLOB_STATE_DIRTY;
		blob_serialize_extent_page(blob, i * SPDK_EXTENTS_PER_EP, ctx->extent_page);

		ctx->extent_page->crc = blob_md_page_calc_crc(ctx->extent_page);

		bs_sequence_write_dev(seq, ctx->extent_page, bs_md_page_to_lba(blob->bs, extent_page_id),
				      bs_byte_to_lba(blob->bs, blob->bs->md_page_size),
				      blob_persist_write_extent_pages, ctx);
		return;
	}

	blob_persist_generate_new_md(ctx);
}

static void
blob_persist_start(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_persist_ctx *ctx = cb_arg;
	struct spdk_blob *blob = ctx->blob;

	if (bserrno != 0) {
		blob_persist_complete(seq, ctx, bserrno);
		return;
	}

	if (blob->active.num_pages == 0) {
		/* This is the signal that the blob should be deleted.
		 * Immediately jump to the clean up routine. */
		assert(blob->clean.num_pages > 0);
		blob->state = SPDK_BLOB_STATE_CLEAN;
		blob_persist_zero_root_page(seq, ctx);
		return;

	}

	if (blob->clean.num_clusters < blob->active.num_clusters) {
		/* Blob was resized up */
		assert(blob->clean.num_extent_pages <= blob->active.num_extent_pages);
		ctx->next_extent_page = spdk_max(1, blob->clean.num_extent_pages) - 1;
	} else if (blob->active.num_clusters < blob->active.cluster_array_size) {
		/* Blob was resized down */
		assert(blob->clean.num_extent_pages >= blob->active.num_extent_pages);
		ctx->next_extent_page = spdk_max(1, blob->active.num_extent_pages) - 1;
	} else {
		/* No change in size occurred */
		blob_persist_generate_new_md(ctx);
		return;
	}

	blob_persist_write_extent_pages(seq, ctx, 0);
}

struct spdk_bs_mark_dirty {
	struct spdk_blob_store		*bs;
	struct spdk_bs_super_block	*super;
	spdk_bs_sequence_cpl		cb_fn;
	void				*cb_arg;
};

static void
bs_mark_dirty_write_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_mark_dirty *ctx = cb_arg;

	if (bserrno == 0) {
		ctx->bs->clean = 0;
	}

	ctx->cb_fn(seq, ctx->cb_arg, bserrno);

	spdk_free(ctx->super);
	free(ctx);
}

static void bs_write_super(spdk_bs_sequence_t *seq, struct spdk_blob_store *bs,
			   struct spdk_bs_super_block *super, spdk_bs_sequence_cpl cb_fn, void *cb_arg);


static void
bs_mark_dirty_write(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_mark_dirty *ctx = cb_arg;
	int rc;

	if (bserrno != 0) {
		bs_mark_dirty_write_cpl(seq, ctx, bserrno);
		return;
	}

	rc = bs_super_validate(ctx->super, ctx->bs);
	if (rc != 0) {
		bs_mark_dirty_write_cpl(seq, ctx, rc);
		return;
	}

	ctx->super->clean = 0;
	if (ctx->super->size == 0) {
		ctx->super->size = ctx->bs->dev->blockcnt * ctx->bs->dev->blocklen;
	}

	bs_write_super(seq, ctx->bs, ctx->super, bs_mark_dirty_write_cpl, ctx);
}

static void
bs_mark_dirty(spdk_bs_sequence_t *seq, struct spdk_blob_store *bs,
	      spdk_bs_sequence_cpl cb_fn, void *cb_arg)
{
	struct spdk_bs_mark_dirty *ctx;

	/* Blobstore is already marked dirty */
	if (bs->clean == 0) {
		cb_fn(seq, cb_arg, 0);
		return;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(seq, cb_arg, -ENOMEM);
		return;
	}
	ctx->bs = bs;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;

	ctx->super = spdk_zmalloc(sizeof(*ctx->super), 0x1000, NULL,
				  SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->super) {
		free(ctx);
		cb_fn(seq, cb_arg, -ENOMEM);
		return;
	}

	bs_sequence_read_dev(seq, ctx->super, bs_page_to_lba(bs, 0),
			     bs_byte_to_lba(bs, sizeof(*ctx->super)),
			     bs_mark_dirty_write, ctx);
}

/* Write a blob to disk */
static void
blob_persist(spdk_bs_sequence_t *seq, struct spdk_blob *blob,
	     spdk_bs_sequence_cpl cb_fn, void *cb_arg)
{
	struct spdk_blob_persist_ctx *ctx;

	blob_verify_md_op(blob);

	if (blob->state == SPDK_BLOB_STATE_CLEAN && TAILQ_EMPTY(&blob->persists_to_complete)) {
		cb_fn(seq, cb_arg, 0);
		return;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(seq, cb_arg, -ENOMEM);
		return;
	}
	ctx->blob = blob;
	ctx->seq = seq;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;

	/* Multiple blob persists can affect one another, via blob->state or
	 * blob mutable data changes. To prevent it, queue up the persists. */
	if (!TAILQ_EMPTY(&blob->persists_to_complete)) {
		TAILQ_INSERT_TAIL(&blob->pending_persists, ctx, link);
		return;
	}
	TAILQ_INSERT_HEAD(&blob->persists_to_complete, ctx, link);

	bs_mark_dirty(seq, blob->bs, blob_persist_start, ctx);
}

struct spdk_blob_copy_cluster_ctx {
	struct spdk_blob *blob;
	uint8_t *buf;
	uint64_t io_unit;
	uint64_t new_cluster;
	uint32_t new_extent_page;
	spdk_bs_sequence_t *seq;
	struct spdk_blob_md_page *new_cluster_page;
	/* The error of a failed copy (write or device copy) into new_cluster, which
	 * is cleared before it is released: the sequence finishes with this error,
	 * not with the clear's. */
	int copy_bserrno;
	/* What a failed insert keeps claimed, set by the md thread before the
	 * insert completes (blob_insert_cluster_keep()). */
	enum blob_insert_keep keep;
};

struct spdk_blob_free_cluster_ctx {
	struct spdk_blob *blob;
	uint64_t page;
	struct spdk_blob_md_page *md_page;
	uint64_t cluster_num;
	uint32_t extent_page;
	spdk_bs_sequence_t *seq;
	TAILQ_ENTRY(spdk_blob_free_cluster_ctx) link;
	struct spdk_bs_channel *bs_channel;
	/* in bs_channel->frees_in_flight */
	TAILQ_ENTRY(spdk_blob_free_cluster_ctx) in_flight_link;
};

/* A free is in flight from its submission (the device unmap) until it completes
 * (blob_free_cluster_cpl), wherever it waits meanwhile: for the unmap, behind
 * another free on the channel (pending_free_cluster), or behind another
 * cluster op on the same extent page (cluster_op_queue). */
static bool
bs_channel_freeing(struct spdk_bs_channel *ch, struct spdk_blob *blob)
{
	struct spdk_blob_free_cluster_ctx *ctx;

	TAILQ_FOREACH(ctx, &ch->frees_in_flight, in_flight_link) {
		if (ctx->blob == blob) {
			return true;
		}
	}
	return false;
}

/* The free is over: a freeze of its blob may no longer have to wait. */
static void
bs_channel_free_done(struct spdk_blob_free_cluster_ctx *ctx)
{
	TAILQ_REMOVE(&ctx->bs_channel->frees_in_flight, ctx, in_flight_link);
}

static void
blob_allocate_and_copy_cluster_cpl(void *cb_arg, int bserrno)
{
	struct spdk_blob_copy_cluster_ctx *ctx = cb_arg;
	struct spdk_bs_request_set *set = (struct spdk_bs_request_set *)ctx->seq;
	struct spdk_bs_channel *ch = set->channel;
	TAILQ_HEAD(, spdk_bs_request_set) requests;
	spdk_bs_user_op_t *op;

	/* The allocation is over: ops re-executed below that target this
	 * cluster must now go straight to it, not be queued again. */
	assert(ch->alloc_blob == ctx->blob);
	assert(ch->alloc_cluster_num == bs_io_unit_to_cluster_number(ctx->blob, ctx->io_unit));
	ch->alloc_blob = NULL;

	TAILQ_INIT(&requests);
	TAILQ_SWAP(&ch->need_cluster_alloc, &requests, spdk_bs_request_set, link);

	while (!TAILQ_EMPTY(&requests)) {
		op = TAILQ_FIRST(&requests);
		TAILQ_REMOVE(&requests, op, link);
		if (bserrno == 0) {
			bs_user_op_execute(op);
		} else {
			bs_user_op_abort(op, bserrno);
		}
	}

	bs_channel_continue_freezes(set->channel);

	spdk_free(ctx->buf);
	free(ctx);
}

static void
blob_free_cluster_cpl(void *cb_arg, int bserrno)
{
	struct spdk_blob_free_cluster_ctx *ctx = cb_arg;
	struct spdk_bs_channel *bs_channel = ctx->bs_channel;
	struct spdk_blob_free_cluster_ctx *next;

	/* The head of pending_free_cluster is always the in-flight ctx. */
	assert(TAILQ_FIRST(&bs_channel->pending_free_cluster) == ctx);
	TAILQ_REMOVE(&bs_channel->pending_free_cluster, ctx, link);
	next = TAILQ_FIRST(&bs_channel->pending_free_cluster);
	bs_channel_free_done(ctx);

	bs_sequence_finish(ctx->seq, bserrno);
	free(ctx);

	if (next != NULL) {
		blob_free_cluster_on_md_thread(next->blob, next->cluster_num,
					       next->extent_page, next->md_page,
					       blob_free_cluster_cpl, next);
	}

	bs_channel_continue_freezes(bs_channel);
}

static void
blob_free_cluster_serially(struct spdk_blob_free_cluster_ctx *ctx)
{
	struct spdk_bs_channel *bs_channel = ctx->bs_channel;
	bool was_empty = TAILQ_EMPTY(&bs_channel->pending_free_cluster);

	TAILQ_INSERT_TAIL(&bs_channel->pending_free_cluster, ctx, link);
	if (!was_empty) {
		/* The in-flight head will pick us up from its completion. */
		return;
	}

	blob_free_cluster_on_md_thread(ctx->blob, ctx->cluster_num,
				       ctx->extent_page, ctx->md_page,
				       blob_free_cluster_cpl, ctx);
}

/*
 * Give back what bs_allocate_cluster() claimed for this allocation: the cluster
 * and, if the extent page slot was empty, an md page for the extent page. Every
 * exit after the claim that does not end with the cluster mapped calls this
 * once: a failed copy-on-write read, a failed zeroing write (zero-on-allocate),
 * no request set for the sequence, and a failed insert directly; a failed
 * copy-on-write write or device copy, and the -EEXIST insert, through
 * blob_insert_cluster_clear(), which first clears the data they may have put in
 * the cluster. A failed insert leaves that md page
 * claimed for this, also when another insert wrote the extent page meanwhile
 * (see blob_insert_cluster_msg()). Not releasing them leaks them for good: a
 * clean unload writes the in-memory masks.
 *
 * Except what a failed insert keeps (ctx->keep, blob_insert_cluster_keep()):
 * the md on disk may map it, so it stays claimed until a load that runs
 * recovery rebuilds the masks from the md.
 */
static void
blob_insert_cluster_revert(struct spdk_blob_copy_cluster_ctx *ctx)
{
	spdk_spin_lock(&ctx->blob->bs->used_lock);
	if (ctx->keep == BLOB_INSERT_KEEP_NONE) {
		bs_release_cluster(ctx->blob->bs, ctx->new_cluster);
	}
	if (ctx->new_extent_page != 0 && ctx->keep != BLOB_INSERT_KEEP_CLUSTER_AND_EP) {
		bs_release_md_page(ctx->blob->bs, ctx->new_extent_page);
	}
	spdk_spin_unlock(&ctx->blob->bs->used_lock);
}

static void
blob_insert_cluster_clear_cpl(void *cb_arg, int bserrno)
{
	struct spdk_blob_copy_cluster_ctx *ctx = cb_arg;

	if (bserrno) {
		SPDK_WARNLOG("Failed to clear cluster: %d\n", bserrno);
	}

	blob_insert_cluster_revert(ctx);
	/* After a failed copy the op fails with the copy's error, whatever the
	 * clear returned. After -EEXIST it fails only if the clear failed. */
	bs_sequence_finish(ctx->seq, ctx->copy_bserrno != 0 ? ctx->copy_bserrno : bserrno);
}

static void
blob_insert_cluster_clear(struct spdk_blob_copy_cluster_ctx *ctx)
{
	struct spdk_bs_cpl cpl;
	spdk_bs_batch_t *batch;
	struct spdk_io_channel *ch = spdk_io_channel_from_ctx(ctx->seq->channel);

	/*
	 * We allocated a cluster and we copied data to it. But now, we realized that we don't need
	 * this cluster and we want to release it. We must ensure that we clear the data on this
	 * cluster. The same holds when the copy failed: it may have written part of the data.
	 * The cluster may later be re-allocated by a thick-provisioned blob for example. When
	 * reading from this thick-provisioned blob before writing data, we should read zeroes.
	 */

	cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	cpl.u.blob_basic.cb_fn = blob_insert_cluster_clear_cpl;
	cpl.u.blob_basic.cb_arg = ctx;

	batch = bs_batch_open(ch, &cpl, ctx->blob);
	if (!batch) {
		blob_insert_cluster_clear_cpl(ctx, -ENOMEM);
		return;
	}

	bs_batch_clear_dev(ctx->blob, batch, bs_cluster_to_lba(ctx->blob->bs, ctx->new_cluster),
			   bs_cluster_to_lba(ctx->blob->bs, 1));
	bs_batch_close(batch);
}

static void
blob_insert_cluster_cpl(void *cb_arg, int bserrno)
{
	struct spdk_blob_copy_cluster_ctx *ctx = cb_arg;

	if (bserrno) {
		if (bserrno == -EEXIST) {
			/* The metadata insert failed because another thread
			 * allocated the cluster first. Clear and free our cluster
			 * but continue without error. */
			blob_insert_cluster_clear(ctx);
			return;
		}

		blob_insert_cluster_revert(ctx);
	}

	bs_sequence_finish(ctx->seq, bserrno);
}

static void
blob_write_copy_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_copy_cluster_ctx *ctx = cb_arg;
	uint32_t cluster_number;

	if (bserrno) {
		/* The write (or the device copy) failed, and may have put part of
		 * the parent's data in the new cluster: clear it as the -EEXIST
		 * path does, give the claim back, and finish with this error
		 * (blob_insert_cluster_clear_cpl()). The final completion handler
		 * frees ctx. */
		ctx->copy_bserrno = bserrno;
		blob_insert_cluster_clear(ctx);
		return;
	}

	cluster_number = bs_io_unit_to_cluster(ctx->blob->bs, ctx->io_unit);

	blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster,
					 ctx->new_extent_page, ctx->new_cluster_page, &ctx->keep,
					 blob_insert_cluster_cpl, ctx);
}

/*
 * The new cluster of a thin blob was zeroed (zero-on-allocate) before it is
 * mapped: the zeros land before the insert publishes the mapping, so whoever
 * sees the mapping, the -EEXIST loser on another channel included, sees a
 * zeroed cluster. The order per cluster stays: zero, persist the mapping, then
 * the data write (the op re-executed by blob_allocate_and_copy_cluster_cpl()).
 */
static void
blob_zero_cluster_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_copy_cluster_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		/* Only zeros were written to the cluster, and maybe not all of
		 * them: no blob's data is in it, unlike after a failed copy, so it
		 * is given back as it is, without a clear (which would be another
		 * IO to a device that just failed one). The final completion
		 * handler frees ctx. */
		blob_insert_cluster_revert(ctx);
		bs_sequence_finish(seq, bserrno);
		return;
	}

	blob_write_copy_cpl(seq, ctx, 0);
}

static void
blob_write_copy(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_copy_cluster_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		/* The read failed, and nothing was written to the new cluster: give
		 * the claim back, and jump to the final completion handler, which
		 * frees ctx. */
		blob_insert_cluster_revert(ctx);
		bs_sequence_finish(seq, bserrno);
		return;
	}

	/* Write whole cluster */
	bs_sequence_write_dev(seq, ctx->buf,
			      bs_cluster_to_lba(ctx->blob->bs, ctx->new_cluster),
			      bs_cluster_to_lba(ctx->blob->bs, 1),
			      blob_write_copy_cpl, ctx);
}

static bool
blob_can_copy(struct spdk_blob *blob, uint64_t cluster_start_io_unit, uint64_t *base_lba)
{
	uint64_t lba = bs_dev_io_unit_to_lba(blob, blob->back_bs_dev, cluster_start_io_unit);

	return (!blob_is_esnap_clone(blob) && blob->bs->dev->copy != NULL) &&
	       blob->back_bs_dev->translate_lba(blob->back_bs_dev, lba, base_lba);
}

static void
blob_copy(struct spdk_blob_copy_cluster_ctx *ctx, spdk_bs_user_op_t *op, uint64_t src_lba)
{
	struct spdk_blob *blob = ctx->blob;
	uint64_t lba_count = bs_dev_byte_to_lba(blob->back_bs_dev, blob->bs->cluster_sz);

	bs_sequence_copy_dev(ctx->seq,
			     bs_cluster_to_lba(blob->bs, ctx->new_cluster),
			     src_lba,
			     lba_count,
			     blob_write_copy_cpl, ctx);
}

static void
bs_allocate_and_copy_cluster(struct spdk_blob *blob,
			     struct spdk_io_channel *_ch,
			     uint64_t io_unit, spdk_bs_user_op_t *op)
{
	struct spdk_bs_cpl cpl;
	struct spdk_bs_channel *ch;
	struct spdk_blob_copy_cluster_ctx *ctx;
	uint64_t cluster_start_io_unit;
	uint32_t cluster_number;
	bool is_zeroes;
	bool can_copy;
	bool is_valid_range;
	uint64_t copy_src_lba;
	int rc;

	ch = spdk_io_channel_get_ctx(_ch);

	if (!TAILQ_EMPTY(&ch->need_cluster_alloc)) {
		/* There are already operations pending. Queue this user op
		 * and return because it will be re-executed when the outstanding
		 * cluster allocation completes. */
		TAILQ_INSERT_TAIL(&ch->need_cluster_alloc, op, link);
		return;
	}

	/* Round the io_unit offset down to the first io_unit in the cluster */
	cluster_start_io_unit = bs_io_unit_to_cluster_start(blob, io_unit);

	/* Calculate which index in the metadata cluster array the corresponding
	 * cluster is supposed to be at. */
	cluster_number = bs_io_unit_to_cluster_number(blob, io_unit);

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		bs_user_op_abort(op, -ENOMEM);
		return;
	}

	assert(blob->bs->cluster_sz % blob->back_bs_dev->blocklen == 0);

	ctx->blob = blob;
	ctx->io_unit = cluster_start_io_unit;
	ctx->new_cluster_page = ch->new_cluster_page;

	/* Check if the cluster that we intend to do CoW for is valid for
	 * the backing dev. For zeroes backing dev, it'll be always valid.
	 * For other backing dev e.g. a snapshot, it could be invalid if
	 * the blob has been resized after snapshot was taken. */
	is_valid_range = blob->back_bs_dev->is_range_valid(blob->back_bs_dev,
			 bs_dev_io_unit_to_lba(blob, blob->back_bs_dev, cluster_start_io_unit),
			 bs_dev_byte_to_lba(blob->back_bs_dev, blob->bs->cluster_sz));

	can_copy = is_valid_range && blob_can_copy(blob, cluster_start_io_unit, &copy_src_lba);

	is_zeroes = is_valid_range && blob->back_bs_dev->is_zeroes(blob->back_bs_dev,
			bs_dev_io_unit_to_lba(blob, blob->back_bs_dev, cluster_start_io_unit),
			bs_dev_byte_to_lba(blob->back_bs_dev, blob->bs->cluster_sz));
	if (blob->parent_id != SPDK_BLOBID_INVALID && !is_zeroes && !can_copy) {
		ctx->buf = spdk_malloc(blob->bs->cluster_sz, blob->back_bs_dev->blocklen,
				       NULL, SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
		if (!ctx->buf) {
			SPDK_ERRLOG("DMA allocation for cluster of size = %" PRIu32 " failed.\n",
				    blob->bs->cluster_sz);
			free(ctx);
			bs_user_op_abort(op, -ENOMEM);
			return;
		}
	}

	spdk_spin_lock(&blob->bs->used_lock);
	rc = bs_allocate_cluster(blob, cluster_number, &ctx->new_cluster, &ctx->new_extent_page,
				 false);
	spdk_spin_unlock(&blob->bs->used_lock);
	if (rc != 0) {
		spdk_free(ctx->buf);
		free(ctx);
		bs_user_op_abort(op, rc);
		return;
	}

	cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	cpl.u.blob_basic.cb_fn = blob_allocate_and_copy_cluster_cpl;
	cpl.u.blob_basic.cb_arg = ctx;

	ctx->seq = bs_sequence_start_blob(_ch, &cpl, blob);
	if (!ctx->seq) {
		blob_insert_cluster_revert(ctx);
		spdk_free(ctx->buf);
		free(ctx);
		bs_user_op_abort(op, -ENOMEM);
		return;
	}

	/* Queue the user op to block other incoming operations */
	TAILQ_INSERT_TAIL(&ch->need_cluster_alloc, op, link);
	ch->alloc_blob = blob;
	ch->alloc_cluster_num = cluster_number;

	if (blob->parent_id != SPDK_BLOBID_INVALID && !is_zeroes) {
		if (can_copy) {
			blob_copy(ctx, op, copy_src_lba);
		} else {
			/* Read cluster from backing device */
			bs_sequence_read_bs_dev(ctx->seq, blob->back_bs_dev, ctx->buf,
						bs_dev_io_unit_to_lba(blob, blob->back_bs_dev, cluster_start_io_unit),
						bs_dev_byte_to_lba(blob->back_bs_dev, blob->bs->cluster_sz),
						blob_write_copy, ctx);
		}

	} else if (blob->bs->zero_on_alloc) {
		/* Nothing is copied into the cluster: zero it before it is mapped,
		 * so that it does not show what a deleted blob left there. */
		bs_sequence_write_zeroes_dev(ctx->seq,
					     bs_cluster_to_lba(blob->bs, ctx->new_cluster),
					     bs_cluster_to_lba(blob->bs, 1),
					     blob_zero_cluster_cpl, ctx);
	} else {
		blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster,
						 ctx->new_extent_page, ctx->new_cluster_page, &ctx->keep,
						 blob_insert_cluster_cpl, ctx);
	}
}

/*
 * The ops queued for a cluster allocation, starting with the one that
 * triggered it, are re-executed only when the allocation's completion reaches
 * this channel, after the insert has mapped the cluster. Without an extent
 * table the insert maps it before the blob md is persisted; with one, once the
 * extent page is persisted, and the completion then still has to reach this
 * channel. An op on this channel that targets the cluster in between sees it
 * allocated. Going straight to the device, it would be executed ahead of the
 * ops queued before it, and without an extent table it would complete before
 * the cluster mapping is persisted. Queue it behind the allocation instead, so
 * it completes only after the mapping is persisted and the queued ops are
 * re-executed in arrival order.
 *
 * Returns true if the op was queued (or failed), false if the caller should
 * submit it.
 */
static bool
bs_queue_behind_cluster_alloc(struct spdk_io_channel *_ch, struct spdk_bs_cpl *cpl,
			      enum spdk_blob_op_type op_type, struct spdk_blob *blob,
			      void *payload, int iovcnt, uint64_t offset, uint64_t length,
			      struct spdk_blob_ext_io_opts *ext_io_opts)
{
	struct spdk_bs_channel *ch = spdk_io_channel_get_ctx(_ch);
	spdk_bs_user_op_t *op;

	if (spdk_likely(ch->alloc_blob != blob) ||
	    ch->alloc_cluster_num != bs_io_unit_to_cluster_number(blob, offset)) {
		return false;
	}

	assert(!TAILQ_EMPTY(&ch->need_cluster_alloc));

	op = bs_user_op_alloc(_ch, cpl, op_type, blob, payload, iovcnt, offset, length);
	if (!op) {
		cpl->u.blob_basic.cb_fn(cpl->u.blob_basic.cb_arg, -ENOMEM);
		return true;
	}
	op->ext_io_opts = ext_io_opts;

	SPDK_DEBUGLOG(blob, "Queueing op %d on cluster %" PRIu32 " of blob 0x%" PRIx64
		      " behind its allocation\n", op_type, ch->alloc_cluster_num, blob->id);
	TAILQ_INSERT_TAIL(&ch->need_cluster_alloc, op, link);
	return true;
}

static inline bool
blob_calculate_lba_and_lba_count(struct spdk_blob *blob, uint64_t io_unit, uint64_t length,
				 uint64_t *lba,	uint64_t *lba_count)
{
	*lba_count = length;

	if (!bs_io_unit_is_allocated(blob, io_unit)) {
		assert(blob->back_bs_dev != NULL);
		*lba = bs_io_unit_to_back_dev_lba(blob, io_unit);
		*lba_count = bs_io_unit_to_back_dev_lba(blob, *lba_count);
		return false;
	} else {
		*lba = bs_blob_io_unit_to_lba(blob, io_unit);
		return true;
	}
}

struct op_split_ctx {
	struct spdk_blob *blob;
	struct spdk_io_channel *channel;
	uint64_t io_unit_offset;
	uint64_t io_units_remaining;
	void *curr_payload;
	enum spdk_blob_op_type op_type;
	spdk_bs_sequence_t *seq;
	bool in_submit_ctx;
	bool completed_in_submit_ctx;
	bool done;
};

static void
blob_request_submit_op_split_next(void *cb_arg, int bserrno)
{
	struct op_split_ctx	*ctx = cb_arg;
	struct spdk_blob	*blob = ctx->blob;
	struct spdk_io_channel	*ch = ctx->channel;
	enum spdk_blob_op_type	op_type = ctx->op_type;
	uint8_t			*buf;
	uint64_t		offset;
	uint64_t		length;
	uint64_t		op_length;

	if (bserrno != 0 || ctx->io_units_remaining == 0) {
		bs_sequence_finish(ctx->seq, bserrno);
		if (ctx->in_submit_ctx) {
			/* Defer freeing of the ctx object, since it will be
			 * accessed when this unwinds back to the submission
			 * context.
			 */
			ctx->done = true;
		} else {
			free(ctx);
		}
		return;
	}

	if (ctx->in_submit_ctx) {
		/* If this split operation completed in the context
		 * of its submission, mark the flag and return immediately
		 * to avoid recursion.
		 */
		ctx->completed_in_submit_ctx = true;
		return;
	}

	while (true) {
		ctx->completed_in_submit_ctx = false;

		offset = ctx->io_unit_offset;
		length = ctx->io_units_remaining;
		buf = ctx->curr_payload;
		op_length = spdk_min(length, bs_num_io_units_to_cluster_boundary(blob,
				     offset));

		/* Update length and payload for next operation */
		ctx->io_units_remaining -= op_length;
		ctx->io_unit_offset += op_length;
		if (op_type == SPDK_BLOB_WRITE || op_type == SPDK_BLOB_READ) {
			ctx->curr_payload += op_length * blob->bs->io_unit_size;
		}

		assert(!ctx->in_submit_ctx);
		ctx->in_submit_ctx = true;

		switch (op_type) {
		case SPDK_BLOB_READ:
			spdk_blob_io_read(blob, ch, buf, offset, op_length,
					  blob_request_submit_op_split_next, ctx);
			break;
		case SPDK_BLOB_WRITE:
			spdk_blob_io_write(blob, ch, buf, offset, op_length,
					   blob_request_submit_op_split_next, ctx);
			break;
		case SPDK_BLOB_UNMAP:
			spdk_blob_io_unmap(blob, ch, offset, op_length,
					   blob_request_submit_op_split_next, ctx);
			break;
		case SPDK_BLOB_WRITE_ZEROES:
			spdk_blob_io_write_zeroes(blob, ch, offset, op_length,
						  blob_request_submit_op_split_next, ctx);
			break;
		case SPDK_BLOB_READV:
		case SPDK_BLOB_WRITEV:
			SPDK_ERRLOG("readv/write not valid\n");
			bs_sequence_finish(ctx->seq, -EINVAL);
			free(ctx);
			return;
		}

#ifndef __clang_analyzer__
		/* scan-build reports a false positive around accessing the ctx here. It
		 * forms a path that recursively calls this function, but then says
		 * "assuming ctx->in_submit_ctx is false", when that isn't possible.
		 * This path does free(ctx), returns to here, and reports a use-after-free
		 * bug.  Wrapping this bit of code so that scan-build doesn't see it
		 * works around the scan-build bug.
		 */
		assert(ctx->in_submit_ctx);
		ctx->in_submit_ctx = false;

		/* If the operation completed immediately, loop back and submit the
		 * next operation.  Otherwise we can return and the next split
		 * operation will get submitted when this current operation is
		 * later completed asynchronously.
		 */
		if (ctx->completed_in_submit_ctx) {
			continue;
		} else if (ctx->done) {
			free(ctx);
		}
#endif
		break;
	}
}

static void
blob_request_submit_op_split(struct spdk_io_channel *ch, struct spdk_blob *blob,
			     void *payload, uint64_t offset, uint64_t length,
			     spdk_blob_op_complete cb_fn, void *cb_arg, enum spdk_blob_op_type op_type)
{
	struct op_split_ctx *ctx;
	spdk_bs_sequence_t *seq;
	struct spdk_bs_cpl cpl;

	assert(blob != NULL);

	ctx = calloc(1, sizeof(struct op_split_ctx));
	if (ctx == NULL) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	cpl.u.blob_basic.cb_fn = cb_fn;
	cpl.u.blob_basic.cb_arg = cb_arg;

	seq = bs_sequence_start_blob(ch, &cpl, blob);
	if (!seq) {
		free(ctx);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->blob = blob;
	ctx->channel = ch;
	ctx->curr_payload = payload;
	ctx->io_unit_offset = offset;
	ctx->io_units_remaining = length;
	ctx->op_type = op_type;
	ctx->seq = seq;

	blob_request_submit_op_split_next(ctx, 0);
}

static void
spdk_free_cluster_unmap_complete(void *cb_arg, int bserrno)
{
	struct spdk_blob_free_cluster_ctx *ctx = cb_arg;
	struct spdk_bs_channel *bs_channel = ctx->bs_channel;

	if (bserrno) {
		bs_channel_free_done(ctx);
		bs_sequence_finish(ctx->seq, bserrno);
		free(ctx);
		bs_channel_continue_freezes(bs_channel);
		return;
	}

	blob_free_cluster_serially(ctx);
}

/*
 * With zero-on-allocate, a Write Zeroes to a cluster of a thin blob that is not
 * allocated has nothing to do when the cluster reads zeros from the back device
 * (no parent, or a parent chain with no data there): it reads zeros already, and
 * an allocation would zero it before mapping it. It completes without
 * allocating. The test of the back device is the one bs_allocate_and_copy_cluster()
 * uses to choose between copying and not copying.
 *
 * Not while this channel has an allocation in flight (need_cluster_alloc is not
 * empty): the op then takes the unallocated path, which queues it behind the
 * allocation like every op for an unallocated cluster, and it is decided again
 * when it is re-executed. So it still lands after the ops of this channel sent
 * before it: a write to this cluster that started its allocation (29556's
 * ch->alloc_blob/alloc_cluster_num), and a write to this cluster that waits
 * behind the allocation of another one and will allocate this cluster when it
 * is re-executed. (bs_queue_behind_cluster_alloc() covers the ops that see the
 * cluster allocated already.) An allocation of the cluster on another channel
 * is concurrent IO: completing first is a valid order. A Write Zeroes issued
 * after that allocation's write completed sees the cluster allocated.
 */
static bool
blob_write_zeroes_unallocated_is_noop(struct spdk_io_channel *_ch, struct spdk_blob *blob,
				      uint64_t io_unit)
{
	struct spdk_bs_channel *ch = spdk_io_channel_get_ctx(_ch);
	uint64_t cluster_start_io_unit, lba, lba_count;

	if (!blob->bs->zero_on_alloc || !spdk_blob_is_thin_provisioned(blob)) {
		return false;
	}

	if (!TAILQ_EMPTY(&ch->need_cluster_alloc)) {
		return false;
	}

	cluster_start_io_unit = bs_io_unit_to_cluster_start(blob, io_unit);
	lba = bs_dev_io_unit_to_lba(blob, blob->back_bs_dev, cluster_start_io_unit);
	lba_count = bs_dev_byte_to_lba(blob->back_bs_dev, blob->bs->cluster_sz);

	return blob->back_bs_dev->is_range_valid(blob->back_bs_dev, lba, lba_count) &&
	       blob->back_bs_dev->is_zeroes(blob->back_bs_dev, lba, lba_count);
}

static void
blob_request_submit_op_single(struct spdk_io_channel *_ch, struct spdk_blob *blob,
			      void *payload, uint64_t offset, uint64_t length,
			      spdk_blob_op_complete cb_fn, void *cb_arg, enum spdk_blob_op_type op_type)
{
	struct spdk_bs_cpl cpl;
	uint64_t lba;
	uint64_t lba_count;
	bool is_allocated;

	assert(blob != NULL);

	cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	cpl.u.blob_basic.cb_fn = cb_fn;
	cpl.u.blob_basic.cb_arg = cb_arg;

	if (blob->frozen_refcnt) {
		/* This blob I/O is frozen */
		spdk_bs_user_op_t *op;
		struct spdk_bs_channel *bs_channel = spdk_io_channel_get_ctx(_ch);

		op = bs_user_op_alloc(_ch, &cpl, op_type, blob, payload, 0, offset, length);
		if (!op) {
			cb_fn(cb_arg, -ENOMEM);
			return;
		}

		TAILQ_INSERT_TAIL(&bs_channel->queued_io, op, link);

		return;
	}

	is_allocated = blob_calculate_lba_and_lba_count(blob, offset, length, &lba, &lba_count);

	switch (op_type) {
	case SPDK_BLOB_READ: {
		spdk_bs_batch_t *batch;

		batch = bs_batch_open(_ch, &cpl, blob);
		if (!batch) {
			cb_fn(cb_arg, -ENOMEM);
			return;
		}

		if (is_allocated) {
			/* Read from the blob */
			bs_batch_read_dev(batch, payload, lba, lba_count);
		} else {
			/* Read from the backing block device */
			bs_batch_read_bs_dev(batch, blob->back_bs_dev, payload, lba, lba_count);
		}

		bs_batch_close(batch);
		break;
	}
	case SPDK_BLOB_WRITE:
	case SPDK_BLOB_WRITE_ZEROES: {
		if (is_allocated &&
		    bs_queue_behind_cluster_alloc(_ch, &cpl, op_type, blob, payload, 0, offset, length, NULL)) {
			return;
		}

		if (is_allocated) {
			/* Write to the blob */
			spdk_bs_batch_t *batch;

			if (lba_count == 0) {
				cb_fn(cb_arg, 0);
				return;
			}

			batch = bs_batch_open(_ch, &cpl, blob);
			if (!batch) {
				cb_fn(cb_arg, -ENOMEM);
				return;
			}

			if (op_type == SPDK_BLOB_WRITE) {
				bs_batch_write_dev(batch, payload, lba, lba_count);
			} else {
				bs_batch_write_zeroes_dev(batch, lba, lba_count);
			}

			bs_batch_close(batch);
		} else if (op_type == SPDK_BLOB_WRITE_ZEROES &&
			   blob_write_zeroes_unallocated_is_noop(_ch, blob, offset)) {
			cb_fn(cb_arg, 0);
		} else {
			/* Queue this operation and allocate the cluster */
			spdk_bs_user_op_t *op;

			op = bs_user_op_alloc(_ch, &cpl, op_type, blob, payload, 0, offset, length);
			if (!op) {
				cb_fn(cb_arg, -ENOMEM);
				return;
			}

			bs_allocate_and_copy_cluster(blob, _ch, offset, op);
		}
		break;
	}
	case SPDK_BLOB_UNMAP: {
		struct spdk_blob_free_cluster_ctx *ctx = NULL;
		spdk_bs_batch_t *batch;

		if (is_allocated &&
		    bs_queue_behind_cluster_alloc(_ch, &cpl, op_type, blob, NULL, 0, offset, length, NULL)) {
			return;
		}

		/* if aligned with cluster release cluster,
		 * but if blob locked_operation_in_progress has been set
		 * because of some specical cases, such as doing inflate,
		 * we should skip the operation of release cluster.
		 */
		if (spdk_blob_is_thin_provisioned(blob) && is_allocated &&
		    (!blob->locked_operation_in_progress) &&
		    blob_backed_with_zeroes_dev(blob) &&
		    bs_io_units_per_cluster(blob) == length) {
			struct spdk_bs_channel *bs_channel = spdk_io_channel_get_ctx(_ch);
			uint64_t cluster_start_page;
			uint32_t cluster_number;

			assert(offset % bs_io_units_per_cluster(blob) == 0);

			/* Round the io_unit offset down to the first page in the cluster */
			cluster_start_page = bs_io_unit_to_cluster_start(blob, offset);

			/* Calculate which index in the metadata cluster array the corresponding
			 * cluster is supposed to be at. */
			cluster_number = bs_io_unit_to_cluster_number(blob, offset);

			ctx = calloc(1, sizeof(*ctx));
			if (!ctx) {
				cb_fn(cb_arg, -ENOMEM);
				return;
			}
			/* When freeing a cluster the flow should be (in order):
			 * 1. Unmap the underlying area (so if the cluster is reclaimed in the future, it won't leak
			 * old data)
			 * 2. Once the unmap completes (to avoid any races with incoming writes that may claim the
			 * cluster), update and sync metadata freeing the cluster
			 * 3. Once metadata update is done, complete the user unmap request
			 */
			ctx->blob = blob;
			ctx->page = cluster_start_page;
			ctx->cluster_num = cluster_number;
			ctx->md_page = bs_channel->release_cluster_page;
			ctx->bs_channel = bs_channel;
			ctx->seq = bs_sequence_start_bs(_ch, &cpl);
			if (!ctx->seq) {
				free(ctx);
				cb_fn(cb_arg, -ENOMEM);
				return;
			}

			if (blob->use_extent_table) {
				ctx->extent_page = *bs_cluster_to_extent_page(blob, cluster_number);
			}

			cpl.u.blob_basic.cb_fn = spdk_free_cluster_unmap_complete;
			cpl.u.blob_basic.cb_arg = ctx;
		}

		batch = bs_batch_open(_ch, &cpl, blob);
		if (!batch) {
			if (ctx != NULL) {
				assert(ctx->seq != NULL);
				/* Finish the sequence allocated for metadata update */
				bs_sequence_finish(ctx->seq, -ENOMEM);
			} else {
				cb_fn(cb_arg, -ENOMEM);
			}
			free(ctx);
			return;
		}

		if (ctx != NULL) {
			/* A freeze of the blob now waits for this free (blob_io_sync). */
			TAILQ_INSERT_TAIL(&ctx->bs_channel->frees_in_flight, ctx, in_flight_link);
		}

		if (is_allocated) {
			bs_batch_unmap_dev(batch, lba, lba_count);
		}

		bs_batch_close(batch);
		break;
	}
	case SPDK_BLOB_READV:
	case SPDK_BLOB_WRITEV:
		SPDK_ERRLOG("readv/write not valid\n");
		cb_fn(cb_arg, -EINVAL);
		break;
	}
}

static void
blob_request_submit_op(struct spdk_blob *blob, struct spdk_io_channel *_channel,
		       void *payload, uint64_t offset, uint64_t length,
		       spdk_blob_op_complete cb_fn, void *cb_arg, enum spdk_blob_op_type op_type)
{
	assert(blob != NULL);

	if (blob->data_ro && op_type != SPDK_BLOB_READ) {
		cb_fn(cb_arg, -EPERM);
		return;
	}

	if (length == 0) {
		cb_fn(cb_arg, 0);
		return;
	}

	if (offset + length > bs_cluster_to_lba(blob->bs, blob->active.num_clusters)) {
		cb_fn(cb_arg, -EINVAL);
		return;
	}
	if (length <= bs_num_io_units_to_cluster_boundary(blob, offset)) {
		blob_request_submit_op_single(_channel, blob, payload, offset, length,
					      cb_fn, cb_arg, op_type);
	} else {
		blob_request_submit_op_split(_channel, blob, payload, offset, length,
					     cb_fn, cb_arg, op_type);
	}
}

struct rw_iov_ctx {
	struct spdk_blob *blob;
	struct spdk_io_channel *channel;
	spdk_blob_op_complete cb_fn;
	void *cb_arg;
	bool read;
	int iovcnt;
	struct iovec *orig_iov;
	uint64_t io_unit_offset;
	uint64_t io_units_remaining;
	uint64_t io_units_done;
	struct spdk_blob_ext_io_opts *ext_io_opts;
	struct iovec iov[0];
};

static void
rw_iov_done(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	assert(cb_arg == NULL);
	bs_sequence_finish(seq, bserrno);
}

static void
rw_iov_split_next(void *cb_arg, int bserrno)
{
	struct rw_iov_ctx *ctx = cb_arg;
	struct spdk_blob *blob = ctx->blob;
	struct iovec *iov, *orig_iov;
	int iovcnt;
	size_t orig_iovoff;
	uint64_t io_units_count, io_units_to_boundary, io_unit_offset;
	uint64_t byte_count;

	if (bserrno != 0 || ctx->io_units_remaining == 0) {
		ctx->cb_fn(ctx->cb_arg, bserrno);
		free(ctx);
		return;
	}

	io_unit_offset = ctx->io_unit_offset;
	io_units_to_boundary = bs_num_io_units_to_cluster_boundary(blob, io_unit_offset);
	io_units_count = spdk_min(ctx->io_units_remaining, io_units_to_boundary);
	/*
	 * Get index and offset into the original iov array for our current position in the I/O sequence.
	 *  byte_count will keep track of how many bytes remaining until orig_iov and orig_iovoff will
	 *  point to the current position in the I/O sequence.
	 */
	byte_count = ctx->io_units_done * blob->bs->io_unit_size;
	orig_iov = &ctx->orig_iov[0];
	orig_iovoff = 0;
	while (byte_count > 0) {
		if (byte_count >= orig_iov->iov_len) {
			byte_count -= orig_iov->iov_len;
			orig_iov++;
		} else {
			orig_iovoff = byte_count;
			byte_count = 0;
		}
	}

	/*
	 * Build an iov array for the next I/O in the sequence.  byte_count will keep track of how many
	 *  bytes of this next I/O remain to be accounted for in the new iov array.
	 */
	byte_count = io_units_count * blob->bs->io_unit_size;
	iov = &ctx->iov[0];
	iovcnt = 0;
	while (byte_count > 0) {
		assert(iovcnt < ctx->iovcnt);
		iov->iov_len = spdk_min(byte_count, orig_iov->iov_len - orig_iovoff);
		iov->iov_base = orig_iov->iov_base + orig_iovoff;
		byte_count -= iov->iov_len;
		orig_iovoff = 0;
		orig_iov++;
		iov++;
		iovcnt++;
	}

	ctx->io_unit_offset += io_units_count;
	ctx->io_units_remaining -= io_units_count;
	ctx->io_units_done += io_units_count;
	iov = &ctx->iov[0];

	if (ctx->read) {
		spdk_blob_io_readv_ext(ctx->blob, ctx->channel, iov, iovcnt, io_unit_offset,
				       io_units_count, rw_iov_split_next, ctx, ctx->ext_io_opts);
	} else {
		spdk_blob_io_writev_ext(ctx->blob, ctx->channel, iov, iovcnt, io_unit_offset,
					io_units_count, rw_iov_split_next, ctx, ctx->ext_io_opts);
	}
}

static void
blob_request_submit_rw_iov(struct spdk_blob *blob, struct spdk_io_channel *_channel,
			   struct iovec *iov, int iovcnt,
			   uint64_t offset, uint64_t length, spdk_blob_op_complete cb_fn, void *cb_arg, bool read,
			   struct spdk_blob_ext_io_opts *ext_io_opts)
{
	struct spdk_bs_cpl	cpl;

	assert(blob != NULL);

	if (!read && blob->data_ro) {
		cb_fn(cb_arg, -EPERM);
		return;
	}

	if (length == 0) {
		cb_fn(cb_arg, 0);
		return;
	}

	if (offset + length > bs_cluster_to_lba(blob->bs, blob->active.num_clusters)) {
		cb_fn(cb_arg, -EINVAL);
		return;
	}

	/*
	 * For now, we implement readv/writev using a sequence (instead of a batch) to account for having
	 *  to split a request that spans a cluster boundary.  For I/O that do not span a cluster boundary,
	 *  there will be no noticeable difference compared to using a batch.  For I/O that do span a cluster
	 *  boundary, the target LBAs (after blob offset to LBA translation) may not be contiguous, so we need
	 *  to allocate a separate iov array and split the I/O such that none of the resulting
	 *  smaller I/O cross a cluster boundary.  These smaller I/O will be issued in sequence (not in parallel)
	 *  but since this case happens very infrequently, any performance impact will be negligible.
	 *
	 * This could be optimized in the future to allocate a big enough iov array to account for all of the iovs
	 *  for all of the smaller I/Os, pre-build all of the iov arrays for the smaller I/Os, then issue them
	 *  in a batch.  That would also require creating an intermediate spdk_bs_cpl that would get called
	 *  when the batch was completed, to allow for freeing the memory for the iov arrays.
	 */
	if (spdk_likely(length <= bs_num_io_units_to_cluster_boundary(blob, offset))) {
		uint64_t lba_count;
		uint64_t lba;
		bool is_allocated;

		cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
		cpl.u.blob_basic.cb_fn = cb_fn;
		cpl.u.blob_basic.cb_arg = cb_arg;

		if (blob->frozen_refcnt) {
			/* This blob I/O is frozen */
			enum spdk_blob_op_type op_type;
			spdk_bs_user_op_t *op;
			struct spdk_bs_channel *bs_channel = spdk_io_channel_get_ctx(_channel);

			op_type = read ? SPDK_BLOB_READV : SPDK_BLOB_WRITEV;
			op = bs_user_op_alloc(_channel, &cpl, op_type, blob, iov, iovcnt, offset, length);
			if (!op) {
				cb_fn(cb_arg, -ENOMEM);
				return;
			}

			TAILQ_INSERT_TAIL(&bs_channel->queued_io, op, link);

			return;
		}

		is_allocated = blob_calculate_lba_and_lba_count(blob, offset, length, &lba, &lba_count);

		if (read) {
			spdk_bs_sequence_t *seq;

			seq = bs_sequence_start_blob(_channel, &cpl, blob);
			if (!seq) {
				cb_fn(cb_arg, -ENOMEM);
				return;
			}

			seq->ext_io_opts = ext_io_opts;

			if (is_allocated) {
				bs_sequence_readv_dev(seq, iov, iovcnt, lba, lba_count, rw_iov_done, NULL);
			} else {
				bs_sequence_readv_bs_dev(seq, blob->back_bs_dev, iov, iovcnt, lba, lba_count,
							 rw_iov_done, NULL);
			}
		} else {
			if (is_allocated &&
			    bs_queue_behind_cluster_alloc(_channel, &cpl, SPDK_BLOB_WRITEV, blob, iov, iovcnt,
							  offset, length, ext_io_opts)) {
				return;
			}

			if (is_allocated) {
				spdk_bs_sequence_t *seq;

				seq = bs_sequence_start_blob(_channel, &cpl, blob);
				if (!seq) {
					cb_fn(cb_arg, -ENOMEM);
					return;
				}

				seq->ext_io_opts = ext_io_opts;

				bs_sequence_writev_dev(seq, iov, iovcnt, lba, lba_count, rw_iov_done, NULL);
			} else {
				/* Queue this operation and allocate the cluster */
				spdk_bs_user_op_t *op;

				op = bs_user_op_alloc(_channel, &cpl, SPDK_BLOB_WRITEV, blob, iov, iovcnt, offset,
						      length);
				if (!op) {
					cb_fn(cb_arg, -ENOMEM);
					return;
				}

				op->ext_io_opts = ext_io_opts;

				bs_allocate_and_copy_cluster(blob, _channel, offset, op);
			}
		}
	} else {
		struct rw_iov_ctx *ctx;

		ctx = calloc(1, sizeof(struct rw_iov_ctx) + iovcnt * sizeof(struct iovec));
		if (ctx == NULL) {
			cb_fn(cb_arg, -ENOMEM);
			return;
		}

		ctx->blob = blob;
		ctx->channel = _channel;
		ctx->cb_fn = cb_fn;
		ctx->cb_arg = cb_arg;
		ctx->read = read;
		ctx->orig_iov = iov;
		ctx->iovcnt = iovcnt;
		ctx->io_unit_offset = offset;
		ctx->io_units_remaining = length;
		ctx->io_units_done = 0;
		ctx->ext_io_opts = ext_io_opts;

		rw_iov_split_next(ctx, 0);
	}
}

static struct spdk_blob *
blob_lookup(struct spdk_blob_store *bs, spdk_blob_id blobid)
{
	struct spdk_blob find;

	if (spdk_bit_array_get(bs->open_blobids, blobid) == 0) {
		return NULL;
	}

	find.id = blobid;
	return RB_FIND(spdk_blob_tree, &bs->open_blobs, &find);
}

static void
blob_get_snapshot_and_clone_entries(struct spdk_blob *blob,
				    struct spdk_blob_list **snapshot_entry, struct spdk_blob_list **clone_entry)
{
	assert(blob != NULL);
	*snapshot_entry = NULL;
	*clone_entry = NULL;

	if (blob->parent_id == SPDK_BLOBID_INVALID) {
		return;
	}

	TAILQ_FOREACH(*snapshot_entry, &blob->bs->snapshots, link) {
		if ((*snapshot_entry)->id == blob->parent_id) {
			break;
		}
	}

	if (*snapshot_entry != NULL) {
		TAILQ_FOREACH(*clone_entry, &(*snapshot_entry)->clones, link) {
			if ((*clone_entry)->id == blob->id) {
				break;
			}
		}

		assert(*clone_entry != NULL);
	}
}

static int
bs_channel_create(void *io_device, void *ctx_buf)
{
	struct spdk_blob_store		*bs = io_device;
	struct spdk_bs_channel		*channel = ctx_buf;
	struct spdk_bs_dev		*dev;
	uint32_t			max_ops = bs->max_channel_ops;
	uint32_t			i;

	dev = bs->dev;

	channel->req_mem = calloc(max_ops, sizeof(struct spdk_bs_request_set));
	if (!channel->req_mem) {
		return -1;
	}

	TAILQ_INIT(&channel->reqs);

	for (i = 0; i < max_ops; i++) {
		TAILQ_INSERT_TAIL(&channel->reqs, &channel->req_mem[i], link);
	}

	channel->bs = bs;
	channel->dev = dev;
	channel->dev_channel = dev->create_channel(dev);

	if (!channel->dev_channel) {
		SPDK_ERRLOG("Failed to create device channel.\n");
		free(channel->req_mem);
		return -1;
	}

	channel->new_cluster_page = spdk_zmalloc(bs->md_page_size, 0, NULL, SPDK_ENV_NUMA_ID_ANY,
				    SPDK_MALLOC_DMA);
	if (!channel->new_cluster_page) {
		SPDK_ERRLOG("Failed to allocate new cluster page\n");
		free(channel->req_mem);
		channel->dev->destroy_channel(channel->dev, channel->dev_channel);
		return -1;
	}

	channel->release_cluster_page = spdk_zmalloc(bs->md_page_size, 0, NULL, SPDK_ENV_NUMA_ID_ANY,
					SPDK_MALLOC_DMA);
	if (!channel->release_cluster_page) {
		SPDK_ERRLOG("Failed to allocate release cluster page\n");
		spdk_free(channel->new_cluster_page);
		free(channel->req_mem);
		channel->dev->destroy_channel(channel->dev, channel->dev_channel);
		return -1;
	}

	TAILQ_INIT(&channel->need_cluster_alloc);
	TAILQ_INIT(&channel->freeze_waits);
	channel->alloc_blob = NULL;
	TAILQ_INIT(&channel->queued_io);
	TAILQ_INIT(&channel->pending_free_cluster);
	TAILQ_INIT(&channel->frees_in_flight);

	RB_INIT(&channel->esnap_channels);

	return 0;
}

static void
bs_channel_destroy(void *io_device, void *ctx_buf)
{
	struct spdk_bs_channel *channel = ctx_buf;
	spdk_bs_user_op_t *op;

	while (!TAILQ_EMPTY(&channel->need_cluster_alloc)) {
		op = TAILQ_FIRST(&channel->need_cluster_alloc);
		TAILQ_REMOVE(&channel->need_cluster_alloc, op, link);
		bs_user_op_abort(op, -EIO);
	}

	while (!TAILQ_EMPTY(&channel->queued_io)) {
		op = TAILQ_FIRST(&channel->queued_io);
		TAILQ_REMOVE(&channel->queued_io, op, link);
		bs_user_op_abort(op, -EIO);
	}

	blob_esnap_destroy_bs_channel(channel);

	/* need_cluster_alloc is empty, and no cluster free is in flight (a channel
	 * is not destroyed with I/O outstanding): no freeze has anything left to
	 * wait for. */
	assert(TAILQ_EMPTY(&channel->frees_in_flight));
	bs_channel_continue_freezes(channel);
	assert(TAILQ_EMPTY(&channel->freeze_waits));

	free(channel->req_mem);
	spdk_free(channel->new_cluster_page);
	spdk_free(channel->release_cluster_page);
	assert(TAILQ_EMPTY(&channel->pending_free_cluster));
	channel->dev->destroy_channel(channel->dev, channel->dev_channel);
}

static void
bs_dev_destroy(void *io_device)
{
	struct spdk_blob_store *bs = io_device;
	struct spdk_blob	*blob, *blob_tmp;

	bs->dev->destroy(bs->dev);

	RB_FOREACH_SAFE(blob, spdk_blob_tree, &bs->open_blobs, blob_tmp) {
		RB_REMOVE(spdk_blob_tree, &bs->open_blobs, blob);
		spdk_bit_array_clear(bs->open_blobids, blob->id);
		/*
		 * Blobs are open here only after a load whose blob iteration failed: an unload and a
		 * destroy refuse while one is open. A clone holds its snapshot open through its
		 * back_bs_dev, whose destroy closes the snapshot: that close would start md I/O on
		 * bs->md_channel, released by now, for a snapshot that this loop frees too, maybe
		 * first. Free such a device without the close. A zeroes or an external snapshot
		 * device is destroyed with its blob.
		 */
		if (blob->back_bs_dev != NULL && blob_bs_dev_free_unclosed(blob->back_bs_dev)) {
			blob->back_bs_dev = NULL;
		}
		blob_free(blob);
	}

	spdk_spin_destroy(&bs->used_lock);

	spdk_bit_array_free(&bs->open_blobids);
	spdk_bit_array_free(&bs->used_blobids);
	spdk_bit_array_free(&bs->used_md_pages);
	spdk_bit_pool_free(&bs->used_clusters);
	/*
	 * If this function is called for any reason except a successful unload,
	 * the unload_cpl type will be NONE and this will be a nop.
	 */
	bs_call_cpl(&bs->unload_cpl, bs->unload_err);

	free(bs);
}

static int
bs_blob_list_add(struct spdk_blob *blob)
{
	spdk_blob_id snapshot_id;
	struct spdk_blob_list *snapshot_entry = NULL;
	struct spdk_blob_list *clone_entry = NULL;

	assert(blob != NULL);

	snapshot_id = blob->parent_id;
	if (snapshot_id == SPDK_BLOBID_INVALID ||
	    snapshot_id == SPDK_BLOBID_EXTERNAL_SNAPSHOT) {
		return 0;
	}

	snapshot_entry = bs_get_snapshot_entry(blob->bs, snapshot_id);
	if (snapshot_entry == NULL) {
		/* Snapshot not found */
		snapshot_entry = calloc(1, sizeof(struct spdk_blob_list));
		if (snapshot_entry == NULL) {
			return -ENOMEM;
		}
		snapshot_entry->id = snapshot_id;
		TAILQ_INIT(&snapshot_entry->clones);
		TAILQ_INSERT_TAIL(&blob->bs->snapshots, snapshot_entry, link);
	} else {
		TAILQ_FOREACH(clone_entry, &snapshot_entry->clones, link) {
			if (clone_entry->id == blob->id) {
				break;
			}
		}
	}

	if (clone_entry == NULL) {
		/* Clone not found */
		clone_entry = calloc(1, sizeof(struct spdk_blob_list));
		if (clone_entry == NULL) {
			return -ENOMEM;
		}
		clone_entry->id = blob->id;
		TAILQ_INIT(&clone_entry->clones);
		TAILQ_INSERT_TAIL(&snapshot_entry->clones, clone_entry, link);
		snapshot_entry->clone_count++;
	}

	return 0;
}

static void
bs_blob_list_remove(struct spdk_blob *blob)
{
	struct spdk_blob_list *snapshot_entry = NULL;
	struct spdk_blob_list *clone_entry = NULL;

	blob_get_snapshot_and_clone_entries(blob, &snapshot_entry, &clone_entry);

	if (snapshot_entry == NULL) {
		return;
	}

	blob->parent_id = SPDK_BLOBID_INVALID;
	TAILQ_REMOVE(&snapshot_entry->clones, clone_entry, link);
	free(clone_entry);

	snapshot_entry->clone_count--;
}

static int
bs_blob_list_free(struct spdk_blob_store *bs)
{
	struct spdk_blob_list *snapshot_entry;
	struct spdk_blob_list *snapshot_entry_tmp;
	struct spdk_blob_list *clone_entry;
	struct spdk_blob_list *clone_entry_tmp;

	TAILQ_FOREACH_SAFE(snapshot_entry, &bs->snapshots, link, snapshot_entry_tmp) {
		TAILQ_FOREACH_SAFE(clone_entry, &snapshot_entry->clones, link, clone_entry_tmp) {
			TAILQ_REMOVE(&snapshot_entry->clones, clone_entry, link);
			free(clone_entry);
		}
		TAILQ_REMOVE(&bs->snapshots, snapshot_entry, link);
		free(snapshot_entry);
	}

	return 0;
}

static void
bs_free(struct spdk_blob_store *bs)
{
	bs_blob_list_free(bs);

	bs_unregister_md_thread(bs);
	spdk_io_device_unregister(bs, bs_dev_destroy);
}

void
spdk_bs_opts_init(struct spdk_bs_opts *opts, size_t opts_size)
{

	if (!opts) {
		SPDK_ERRLOG("opts should not be NULL\n");
		return;
	}

	if (!opts_size) {
		SPDK_ERRLOG("opts_size should not be zero value\n");
		return;
	}

	memset(opts, 0, opts_size);
	opts->opts_size = opts_size;

#define FIELD_OK(field) \
	offsetof(struct spdk_bs_opts, field) + sizeof(opts->field) <= opts_size

#define SET_FIELD(field, value) \
	if (FIELD_OK(field)) { \
		opts->field = value; \
	} \

	SET_FIELD(cluster_sz, SPDK_BLOB_OPTS_CLUSTER_SZ);
	SET_FIELD(num_md_pages, SPDK_BLOB_OPTS_NUM_MD_PAGES);
	SET_FIELD(max_md_ops, SPDK_BLOB_OPTS_NUM_MD_PAGES);
	SET_FIELD(max_channel_ops, SPDK_BLOB_OPTS_DEFAULT_CHANNEL_OPS);
	SET_FIELD(clear_method,  BS_CLEAR_WITH_UNMAP);

	if (FIELD_OK(bstype)) {
		memset(&opts->bstype, 0, sizeof(opts->bstype));
	}

	SET_FIELD(iter_cb_fn, NULL);
	SET_FIELD(iter_cb_arg, NULL);
	SET_FIELD(force_recover, false);
	SET_FIELD(esnap_bs_dev_create, NULL);
	SET_FIELD(esnap_ctx, NULL);
	SET_FIELD(zero_on_alloc, false);
	SET_FIELD(max_growable_clusters, 0);
	SET_FIELD(md_size, 0);
	SET_FIELD(recovery_qd, 0);

#undef FIELD_OK
#undef SET_FIELD
}

static int
bs_opts_verify(struct spdk_bs_opts *opts)
{
	if (opts->cluster_sz == 0 || opts->num_md_pages == 0 || opts->max_md_ops == 0 ||
	    opts->max_channel_ops == 0) {
		SPDK_ERRLOG("Blobstore options cannot be set to 0\n");
		return -1;
	}

	if ((opts->cluster_sz % SPDK_BS_PAGE_SIZE) != 0) {
		SPDK_ERRLOG("Cluster size %" PRIu32 " is not an integral multiple of blocklen %" PRIu32"\n",
			    opts->cluster_sz, SPDK_BS_PAGE_SIZE);
		return -1;
	}

	/* The used-cluster bit pool and the mask's length on disk are 32-bit. */
	if (opts->max_growable_clusters > UINT32_MAX) {
		SPDK_ERRLOG("max_growable_clusters %" PRIu64 " is more than %" PRIu32 "\n",
			    opts->max_growable_clusters, UINT32_MAX);
		return -1;
	}

	/* The md region ends on a cluster boundary, and its size replaces num_md_pages. */
	if (opts->md_size != 0) {
		if (opts->md_size % opts->cluster_sz != 0) {
			SPDK_ERRLOG("md_size %" PRIu64 " is not a multiple of the cluster size %"
				    PRIu32 "\n", opts->md_size, opts->cluster_sz);
			return -1;
		}
		if (opts->num_md_pages != SPDK_BLOB_OPTS_NUM_MD_PAGES) {
			SPDK_ERRLOG("md_size and num_md_pages cannot both be set\n");
			return -1;
		}
	}

	return 0;
}

/* START spdk_bs_load */

/* spdk_bs_load_ctx is used for init, load, unload and dump code paths. */

struct spdk_bs_load_ctx {
	struct spdk_blob_store		*bs;
	struct spdk_bs_super_block	*super;

	struct spdk_bs_md_mask		*mask;
	bool				in_page_chain;
	uint32_t			page_index;
	uint32_t			cur_page;
	uint32_t			page_sequence_num;
	struct spdk_blob_md_page	*page;

	uint64_t			num_extent_pages;
	uint32_t			*extent_page_num;
	struct spdk_blob_md_page	*extent_pages;
	struct spdk_bit_array		*used_clusters;

	spdk_bs_sequence_t			*seq;
	spdk_blob_op_with_handle_complete	iter_cb_fn;
	void					*iter_cb_arg;
	struct spdk_blob			*blob;
	spdk_blob_id				blobid;
	/* The recovery of an interrupted snapshot delete has cleared from the snapshot's maps
	 * what its clone maps (bs_examine_clone()): the rest is the snapshot's own, written to
	 * its extent pages with unshare_page before its delete. */
	bool					snapshot_unshared;
	uint64_t				unshare_next_extent_page;
	struct spdk_blob_md_page		*unshare_page;

	bool					force_recover;
	uint32_t				recovery_qd;

	/* These fields are used in the spdk_bs_dump path. */
	bool					dumping;
	FILE					*fp;
	spdk_bs_dump_print_xattr		print_xattr_fn;
	char					xattr_name[4096];
};

static void
bs_init_per_cluster_fields(struct spdk_blob_store *bs)
{
	/* Called again when a load reads the super block: a shift of the options' sizes must not
	 * stay when the store's are not a power of two (0 selects the division). */
	bs->pages_per_cluster = bs->cluster_sz / bs->md_page_size;
	if (spdk_u32_is_pow2(bs->pages_per_cluster)) {
		bs->pages_per_cluster_shift = spdk_u32log2(bs->pages_per_cluster);
	} else {
		bs->pages_per_cluster_shift = 0;
	}
	bs->io_units_per_cluster = bs->cluster_sz / bs->io_unit_size;
	if (spdk_u32_is_pow2(bs->io_units_per_cluster)) {
		bs->io_units_per_cluster_shift = spdk_u32log2(bs->io_units_per_cluster);
	} else {
		bs->io_units_per_cluster_shift = 0;
	}
}

static int
bs_alloc(struct spdk_bs_dev *dev, struct spdk_bs_opts *opts, struct spdk_blob_store **_bs,
	 struct spdk_bs_load_ctx **_ctx)
{
	struct spdk_blob_store	*bs;
	struct spdk_bs_load_ctx	*ctx;
	uint64_t dev_size;
	uint32_t md_page_size;
	int rc;

	dev_size = dev->blocklen * dev->blockcnt;
	if (dev_size < opts->cluster_sz) {
		/* Device size cannot be smaller than cluster size of blobstore */
		SPDK_INFOLOG(blob, "Device size %" PRIu64 " is smaller than cluster size %" PRIu32 "\n",
			     dev_size, opts->cluster_sz);
		return -ENOSPC;
	}

	md_page_size = spdk_max(spdk_max(dev->phys_blocklen, SPDK_BS_PAGE_SIZE),
				opts->md_page_size);
	if (opts->cluster_sz < md_page_size) {
		/* Cluster size cannot be smaller than page size */
		SPDK_ERRLOG("Cluster size %" PRIu32 " is smaller than page size %d\n",
			    opts->cluster_sz, md_page_size);
		return -EINVAL;
	}
	bs = calloc(1, sizeof(struct spdk_blob_store));
	if (!bs) {
		return -ENOMEM;
	}

	ctx = calloc(1, sizeof(struct spdk_bs_load_ctx));
	if (!ctx) {
		free(bs);
		return -ENOMEM;
	}

	ctx->bs = bs;
	ctx->iter_cb_fn = opts->iter_cb_fn;
	ctx->iter_cb_arg = opts->iter_cb_arg;
	ctx->force_recover = opts->force_recover;
	ctx->recovery_qd = opts->recovery_qd;

	ctx->super = spdk_zmalloc(sizeof(*ctx->super), 0x1000, NULL,
				  SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->super) {
		free(ctx);
		free(bs);
		return -ENOMEM;
	}

	RB_INIT(&bs->open_blobs);
	TAILQ_INIT(&bs->snapshots);
	bs->dev = dev;
	bs->md_page_size = md_page_size;
	bs->md_thread = spdk_get_thread();
	assert(bs->md_thread != NULL);

	/*
	 * Do not use bs_lba_to_cluster() here since blockcnt may not be an
	 *  even multiple of the cluster size.
	 */
	bs->cluster_sz = opts->cluster_sz;
	bs->total_clusters = dev->blockcnt / (bs->cluster_sz / dev->blocklen);
	ctx->used_clusters = spdk_bit_array_create(bs->total_clusters);
	if (!ctx->used_clusters) {
		spdk_free(ctx->super);
		free(ctx);
		free(bs);
		return -ENOMEM;
	}

	bs->num_free_clusters = bs->total_clusters;
	bs->io_unit_size = dev->blocklen;
	bs_init_per_cluster_fields(bs);

	bs->max_channel_ops = opts->max_channel_ops;
	bs->super_blob = SPDK_BLOBID_INVALID;
	memcpy(&bs->bstype, &opts->bstype, sizeof(opts->bstype));
	bs->esnap_bs_dev_create = opts->esnap_bs_dev_create;
	bs->esnap_ctx = opts->esnap_ctx;
	bs->zero_on_alloc = opts->zero_on_alloc != 0;

	/* The metadata is assumed to be at least 1 page */
	bs->used_md_pages = spdk_bit_array_create(1);
	bs->used_blobids = spdk_bit_array_create(0);
	bs->open_blobids = spdk_bit_array_create(0);

	spdk_spin_init(&bs->used_lock);

	spdk_io_device_register(bs, bs_channel_create, bs_channel_destroy,
				sizeof(struct spdk_bs_channel), "blobstore");
	rc = bs_register_md_thread(bs);
	if (rc == -1) {
		spdk_io_device_unregister(bs, NULL);
		spdk_spin_destroy(&bs->used_lock);
		spdk_bit_array_free(&bs->open_blobids);
		spdk_bit_array_free(&bs->used_blobids);
		spdk_bit_array_free(&bs->used_md_pages);
		spdk_bit_array_free(&ctx->used_clusters);
		spdk_free(ctx->super);
		free(ctx);
		free(bs);
		/* FIXME: this is a lie but don't know how to get a proper error code here */
		return -ENOMEM;
	}

	*_ctx = ctx;
	*_bs = bs;
	return 0;
}

static void
bs_write_super(spdk_bs_sequence_t *seq, struct spdk_blob_store *bs,
	       struct spdk_bs_super_block *super, spdk_bs_sequence_cpl cb_fn, void *cb_arg)
{
	/* Update the values in the super block */
	super->super_blob = bs->super_blob;
	memcpy(&super->bstype, &bs->bstype, sizeof(bs->bstype));
	super->crc = blob_md_page_calc_crc(super);
	bs_sequence_write_dev(seq, super, bs_page_to_lba(bs, 0),
			      bs_byte_to_lba(bs, sizeof(*super)),
			      cb_fn, cb_arg);
}

static void
bs_write_used_clusters(spdk_bs_sequence_t *seq, void *arg, spdk_bs_sequence_cpl cb_fn)
{
	struct spdk_bs_load_ctx	*ctx = arg;
	uint64_t	mask_size, lba, lba_count;

	/* Write out the used clusters mask */
	mask_size = (uint64_t)ctx->super->used_cluster_mask_len * ctx->bs->md_page_size;
	ctx->mask = spdk_zmalloc(mask_size, 0x1000, NULL,
				 SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->mask) {
		cb_fn(seq, arg, -ENOMEM);
		return;
	}

	ctx->mask->type = SPDK_MD_MASK_TYPE_USED_CLUSTERS;
	ctx->mask->length = ctx->bs->total_clusters;
	/* We could get here through the normal unload path, or through dirty
	 * shutdown recovery.  For the normal unload path, we use the mask from
	 * the bit pool.  For dirty shutdown recovery, we don't have a bit pool yet -
	 * only the bit array from the load ctx.
	 */
	if (ctx->bs->used_clusters) {
		assert(ctx->mask->length == spdk_bit_pool_capacity(ctx->bs->used_clusters));
		spdk_bit_pool_store_mask(ctx->bs->used_clusters, ctx->mask->mask);
	} else {
		assert(ctx->mask->length == spdk_bit_array_capacity(ctx->used_clusters));
		spdk_bit_array_store_mask(ctx->used_clusters, ctx->mask->mask);
	}
	lba = bs_page_to_lba(ctx->bs, ctx->super->used_cluster_mask_start);
	lba_count = bs_page_to_lba(ctx->bs, ctx->super->used_cluster_mask_len);
	bs_sequence_write_dev(seq, ctx->mask, lba, lba_count, cb_fn, arg);
}

static void
bs_write_used_md(spdk_bs_sequence_t *seq, void *arg, spdk_bs_sequence_cpl cb_fn)
{
	struct spdk_bs_load_ctx	*ctx = arg;
	uint64_t	mask_size, lba, lba_count;

	mask_size = (uint64_t)ctx->super->used_page_mask_len * ctx->bs->md_page_size;
	ctx->mask = spdk_zmalloc(mask_size, 0x1000, NULL,
				 SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->mask) {
		cb_fn(seq, arg, -ENOMEM);
		return;
	}

	ctx->mask->type = SPDK_MD_MASK_TYPE_USED_PAGES;
	ctx->mask->length = ctx->super->md_len;
	assert(ctx->mask->length == spdk_bit_array_capacity(ctx->bs->used_md_pages));

	spdk_bit_array_store_mask(ctx->bs->used_md_pages, ctx->mask->mask);
	lba = bs_page_to_lba(ctx->bs, ctx->super->used_page_mask_start);
	lba_count = bs_page_to_lba(ctx->bs, ctx->super->used_page_mask_len);
	bs_sequence_write_dev(seq, ctx->mask, lba, lba_count, cb_fn, arg);
}

static void
bs_write_used_blobids(spdk_bs_sequence_t *seq, void *arg, spdk_bs_sequence_cpl cb_fn)
{
	struct spdk_bs_load_ctx	*ctx = arg;
	uint64_t	mask_size, lba, lba_count;

	if (ctx->super->used_blobid_mask_len == 0) {
		/*
		 * This is a pre-v3 on-disk format where the blobid mask does not get
		 *  written to disk.
		 */
		cb_fn(seq, arg, 0);
		return;
	}

	mask_size = (uint64_t)ctx->super->used_blobid_mask_len * ctx->bs->md_page_size;
	ctx->mask = spdk_zmalloc(mask_size, 0x1000, NULL, SPDK_ENV_NUMA_ID_ANY,
				 SPDK_MALLOC_DMA);
	if (!ctx->mask) {
		cb_fn(seq, arg, -ENOMEM);
		return;
	}

	ctx->mask->type = SPDK_MD_MASK_TYPE_USED_BLOBIDS;
	ctx->mask->length = ctx->super->md_len;
	assert(ctx->mask->length == spdk_bit_array_capacity(ctx->bs->used_blobids));

	spdk_bit_array_store_mask(ctx->bs->used_blobids, ctx->mask->mask);
	lba = bs_page_to_lba(ctx->bs, ctx->super->used_blobid_mask_start);
	lba_count = bs_page_to_lba(ctx->bs, ctx->super->used_blobid_mask_len);
	bs_sequence_write_dev(seq, ctx->mask, lba, lba_count, cb_fn, arg);
}

static void
blob_set_thin_provision(struct spdk_blob *blob)
{
	blob_verify_md_op(blob);
	blob->invalid_flags |= SPDK_BLOB_THIN_PROV;
	blob->state = SPDK_BLOB_STATE_DIRTY;
}

static void
blob_set_clear_method(struct spdk_blob *blob, enum blob_clear_method clear_method)
{
	blob_verify_md_op(blob);
	blob->clear_method = clear_method;
	blob->md_ro_flags |= (clear_method << SPDK_BLOB_CLEAR_METHOD_SHIFT);
	blob->state = SPDK_BLOB_STATE_DIRTY;
}

static void bs_load_iter(void *arg, struct spdk_blob *blob, int bserrno);

static void
bs_delete_corrupted_blob_cpl(void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	spdk_blob_id id;
	int64_t page_num;

	/* Iterate to next blob (we can't use spdk_bs_iter_next function as our
	 * last blob has been removed */
	page_num = bs_blobid_to_page(ctx->blobid);
	page_num++;
	page_num = spdk_bit_array_find_first_set(ctx->bs->used_blobids, page_num);
	if (page_num >= spdk_bit_array_capacity(ctx->bs->used_blobids)) {
		bs_load_iter(ctx, NULL, -ENOENT);
		return;
	}

	id = bs_page_to_blobid(page_num);

	spdk_bs_open_blob(ctx->bs, id, bs_load_iter, ctx);
}

static void
bs_delete_corrupted_close_cb(void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("Failed to close corrupted blob\n");
		spdk_bs_iter_next(ctx->bs, ctx->blob, bs_load_iter, ctx);
		return;
	}

	spdk_bs_delete_blob(ctx->bs, ctx->blobid, bs_delete_corrupted_blob_cpl, ctx);
}

/* The snapshot and its clone have the same copy of the cluster map and extent pages: clear both
 * for the snapshot, so that they are not freed for the clone when the snapshot is removed. */
static void
bs_delete_corrupted_blob_clear_maps(struct spdk_blob *blob)
{
	uint64_t i;

	for (i = 0; i < blob->active.num_clusters; i++) {
		blob->active.clusters[i] = 0;
	}
	for (i = 0; i < blob->active.num_extent_pages; i++) {
		blob->active.extent_pages[i] = 0;
	}

	blob->active.num_allocated_clusters = 0;
}

static void
bs_delete_corrupted_blob_close(struct spdk_bs_load_ctx *ctx)
{
	spdk_free(ctx->unshare_page);
	ctx->unshare_page = NULL;
	ctx->snapshot_unshared = false;

	ctx->blob->md_ro = false;

	/* The snapshot is in no clone list (bs_load_iter() lists only blobs that
	 * are not corrupted), and deleting it would look for it in its parent's:
	 * detach it from its parent. */
	if (ctx->blob->parent_id != SPDK_BLOBID_INVALID &&
	    ctx->blob->parent_id != SPDK_BLOBID_EXTERNAL_SNAPSHOT) {
		blob_remove_xattr(ctx->blob, BLOB_SNAPSHOT, true);
		ctx->blob->parent_id = SPDK_BLOBID_INVALID;
	}

	/* Also set thin provision to pass data corruption check */
	blob_set_thin_provision(ctx->blob);

	ctx->blobid = ctx->blob->id;

	spdk_blob_close(ctx->blob, bs_delete_corrupted_close_cb, ctx);
}

/*
 * An interrupted snapshot delete, with an extent table: the snapshot's extent pages that the
 * clone does not share still list the clusters bs_examine_clone() cleared, and the delete reads
 * them again (the close frees the snapshot, and a persist writes extent pages only on a resize).
 * Write each with what the snapshot has left, its own clusters. If one write fails, clear the
 * snapshot's maps as for a snapshot create: its own clusters stay in use until a dirty load, but
 * none of the clone's is freed.
 */
static void
bs_delete_corrupted_rewrite_extent_pages(void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	struct spdk_blob *snapshot = ctx->blob;
	uint64_t i;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 ": cannot rewrite an extent page of the snapshot being "
			    "deleted: %d; its clusters stay in use until a dirty load\n", snapshot->id,
			    bserrno);
		bs_delete_corrupted_blob_clear_maps(snapshot);
		bs_delete_corrupted_blob_close(ctx);
		return;
	}

	for (i = ctx->unshare_next_extent_page; i < snapshot->active.num_extent_pages; i++) {
		if (snapshot->active.extent_pages[i] != 0) {
			ctx->unshare_next_extent_page = i + 1;
			blob_write_extent_page(snapshot, snapshot->active.extent_pages[i],
					       i * SPDK_EXTENTS_PER_EP, ctx->unshare_page,
					       bs_delete_corrupted_rewrite_extent_pages, ctx);
			return;
		}
	}

	bs_delete_corrupted_blob_close(ctx);
}

static void
bs_delete_corrupted_blob(void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("Failed to close clone of a corrupted blob\n");
		ctx->snapshot_unshared = false;
		spdk_bs_iter_next(ctx->bs, ctx->blob, bs_load_iter, ctx);
		return;
	}

	if (!ctx->snapshot_unshared) {
		/* An interrupted snapshot create, or a delete after which the store went on */
		bs_delete_corrupted_blob_clear_maps(ctx->blob);
		bs_delete_corrupted_blob_close(ctx);
		return;
	}

	/* An interrupted snapshot delete: bs_examine_clone() cleared from the snapshot's maps what
	 * the clone maps; what is left is the snapshot's own, and its delete frees it. */
	if (!ctx->blob->use_extent_table) {
		/* The close writes the cluster map, in the md pages */
		bs_delete_corrupted_blob_close(ctx);
		return;
	}

	ctx->unshare_page = spdk_zmalloc(ctx->bs->md_page_size, 0, NULL, SPDK_ENV_NUMA_ID_ANY,
					 SPDK_MALLOC_DMA);
	if (ctx->unshare_page == NULL) {
		bs_delete_corrupted_rewrite_extent_pages(ctx, -ENOMEM);
		return;
	}
	ctx->unshare_next_extent_page = 0;
	bs_delete_corrupted_rewrite_extent_pages(ctx, 0);
}

static void
bs_update_corrupted_blob(void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("Failed to close clone of a corrupted blob\n");
		spdk_bs_iter_next(ctx->bs, ctx->blob, bs_load_iter, ctx);
		return;
	}

	ctx->blob->md_ro = false;
	blob_remove_xattr(ctx->blob, SNAPSHOT_PENDING_REMOVAL, true);
	blob_remove_xattr(ctx->blob, SNAPSHOT_IN_PROGRESS, true);
	spdk_blob_set_read_only(ctx->blob);

	if (ctx->iter_cb_fn) {
		ctx->iter_cb_fn(ctx->iter_cb_arg, ctx->blob, 0);
	}
	bs_blob_list_add(ctx->blob);

	spdk_bs_iter_next(ctx->bs, ctx->blob, bs_load_iter, ctx);
}

static bool
bs_blob_pending_removal(struct spdk_blob *blob)
{
	const void *value;
	size_t len;

	return blob_get_xattr_value(blob, SNAPSHOT_PENDING_REMOVAL, &value, &len, true) == 0;
}

/*
 * A snapshot delete interrupted after the clone's md sync: the clone maps the snapshot's clusters
 * and extent pages where it had none, and its own elsewhere. Clear from the snapshot's maps the
 * entries the clone maps, as the delete does once the clone's md is synced
 * (delete_snapshot_sync_clone_cpl()): the snapshot's delete then frees only its own clusters and
 * extent pages, and none of them is left in use, mapped by no blob.
 *
 * Only while the clone is as that sync left it: the snapshot's parent, and a cluster at every
 * index the snapshot maps; and only if no cluster the snapshot keeps is anywhere in the clone's
 * map. Otherwise the store went on after the interrupted delete (two failed md writes in a delete
 * drop the snapshot from memory and leave it on disk; the clone may since have been snapshotted,
 * unmapped or rewritten), what the clone maps no longer tells what was the snapshot's own, and
 * nothing is cleared here: the caller clears the snapshot's whole maps, a leak, not a double use.
 * Returns whether the maps were cleared.
 */
static bool
bs_unshare_snapshot_with_clone(struct spdk_blob *snapshot, struct spdk_blob *clone)
{
	struct spdk_blob_store *bs = snapshot->bs;
	struct spdk_bit_array *clone_clusters;
	uint64_t i;
	bool ok = true;

	if (clone->parent_id != snapshot->parent_id) {
		return false;
	}
	for (i = 0; i < snapshot->active.num_clusters; i++) {
		if (snapshot->active.clusters[i] != 0 &&
		    (i >= clone->active.num_clusters || clone->active.clusters[i] == 0)) {
			return false;
		}
	}

	clone_clusters = spdk_bit_array_create(bs->total_clusters);
	if (clone_clusters == NULL) {
		return false;
	}
	for (i = 0; i < clone->active.num_clusters; i++) {
		if (clone->active.clusters[i] != 0) {
			spdk_bit_array_set(clone_clusters, bs_lba_to_cluster(bs, clone->active.clusters[i]));
		}
	}
	for (i = 0; i < snapshot->active.num_clusters && ok; i++) {
		if (snapshot->active.clusters[i] != 0 &&
		    snapshot->active.clusters[i] != clone->active.clusters[i] &&
		    spdk_bit_array_get(clone_clusters,
				       bs_lba_to_cluster(bs, snapshot->active.clusters[i]))) {
			ok = false;
		}
	}
	spdk_bit_array_free(&clone_clusters);
	if (!ok) {
		return false;
	}

	for (i = 0; i < snapshot->active.num_clusters; i++) {
		if (snapshot->active.clusters[i] != 0 &&
		    snapshot->active.clusters[i] == clone->active.clusters[i]) {
			snapshot->active.clusters[i] = 0;
			snapshot->active.num_allocated_clusters--;
		}
	}
	for (i = 0; i < snapshot->active.num_extent_pages && i < clone->active.num_extent_pages; i++) {
		if (snapshot->active.extent_pages[i] == clone->active.extent_pages[i]) {
			snapshot->active.extent_pages[i] = 0;
		}
	}
	return true;
}

static void
bs_examine_clone(void *cb_arg, struct spdk_blob *blob, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("Failed to open clone of a corrupted blob\n");
		spdk_bs_iter_next(ctx->bs, ctx->blob, bs_load_iter, ctx);
		return;
	}

	if (blob->parent_id == ctx->blob->id) {
		/* Power failure occurred before updating clone (snapshot delete case)
		 * or after updating clone (creating snapshot case) - keep snapshot */
		spdk_blob_close(blob, bs_update_corrupted_blob, ctx);
	} else {
		/* Power failure occurred after updating clone (snapshot delete case)
		 * or before updating clone (creating snapshot case) - remove snapshot */
		if (bs_blob_pending_removal(ctx->blob)) {
			ctx->snapshot_unshared = bs_unshare_snapshot_with_clone(ctx->blob, blob);
		}
		spdk_blob_close(blob, bs_delete_corrupted_blob, ctx);
	}
}

static void
bs_load_iter(void *arg, struct spdk_blob *blob, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = arg;
	struct spdk_blob_store *bs = ctx->bs;
	const void *value;
	size_t len;
	int rc = 0;

	if (bserrno == 0) {
		/* Examine blob if it is corrupted after power failure. Fix
		 * the ones that can be fixed and remove any other corrupted
		 * ones. If it is not corrupted just process it */
		rc = blob_get_xattr_value(blob, SNAPSHOT_PENDING_REMOVAL, &value, &len, true);
		if (rc != 0) {
			rc = blob_get_xattr_value(blob, SNAPSHOT_IN_PROGRESS, &value, &len, true);
			if (rc != 0) {
				/* Not corrupted - process it and continue with iterating through blobs */
				if (ctx->iter_cb_fn) {
					ctx->iter_cb_fn(ctx->iter_cb_arg, blob, 0);
				}
				bs_blob_list_add(blob);
				spdk_bs_iter_next(ctx->bs, blob, bs_load_iter, ctx);
				return;
			}

		}

		assert(len == sizeof(spdk_blob_id));

		ctx->blob = blob;

		/* Open clone to check if we are able to fix this blob or should we remove it */
		spdk_bs_open_blob(ctx->bs, *(spdk_blob_id *)value, bs_examine_clone, ctx);
		return;
	} else if (bserrno == -ENOENT) {
		bserrno = 0;
	} else {
		/*
		 * This case needs to be looked at further.  Same problem
		 *  exists with applications that rely on explicit blob
		 *  iteration.  We should just skip the blob that failed
		 *  to load and continue on to the next one.
		 */
		SPDK_ERRLOG("Error in iterating blobs\n");
	}

	ctx->iter_cb_fn = NULL;

	spdk_free(ctx->super);
	bs_sequence_finish(ctx->seq, bserrno);
	/* The caller of a failed load gets no handle: free the store as bs_load_ctx_fail() does.
	 * bs_dev_destroy() then frees every blob left open without closing it (among them the
	 * blob the iteration holds and each snapshot a clone holds through its back device) and
	 * destroys the device. The used-cluster array belongs to bs->used_clusters by now
	 * (bs_load_complete()). */
	if (bserrno != 0) {
		bs_free(bs);
	}
	free(ctx);
}

static void
bs_load_ctx_fail(struct spdk_bs_load_ctx *ctx, int bserrno)
{
	assert(bserrno != 0);

	/* Release recovery buffers here for both serial and batched failure paths. */
	spdk_free(ctx->page);
	spdk_free(ctx->extent_pages);
	free(ctx->extent_page_num);
	spdk_free(ctx->mask);
	spdk_free(ctx->super);
	bs_sequence_finish(ctx->seq, bserrno);
	bs_free(ctx->bs);
	spdk_bit_array_free(&ctx->used_clusters);
	free(ctx);
}

static void bs_dump_read_md_page(spdk_bs_sequence_t *seq, void *cb_arg);

static void
bs_load_complete(struct spdk_bs_load_ctx *ctx)
{
	ctx->bs->used_clusters = spdk_bit_pool_create_from_array(ctx->used_clusters);
	if (ctx->bs->used_clusters == NULL) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}
	if (ctx->dumping) {
		bs_dump_read_md_page(ctx->seq, ctx);
		return;
	}
	spdk_bs_iter_first(ctx->bs, bs_load_iter, ctx);
}

static void
bs_load_used_blobids_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	int rc;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}

	/* The type must be correct, and the length of the mask must be exactly equal to the size
	 * (in pages) of the metadata region */
	if (ctx->mask->type != SPDK_MD_MASK_TYPE_USED_BLOBIDS ||
	    ctx->mask->length != ctx->super->md_len) {
		SPDK_NOTICELOG("Used blobid mask: type %" PRIu8 ", length %" PRIu32
			       "; md_len %" PRIu32 "\n",
			       ctx->mask->type, ctx->mask->length, ctx->super->md_len);
		bs_load_ctx_fail(ctx, -EILSEQ);
		return;
	}

	/* The length of the mask (in bits) is not greater than the length of the buffer (converted
	 * to bits): bs_super_check_layout() made the buffer hold md_len bits */
	assert(ctx->mask->length <= ((uint64_t)ctx->super->used_blobid_mask_len *
				     ctx->super->md_page_size * 8));

	rc = spdk_bit_array_resize(&ctx->bs->used_blobids, ctx->mask->length);
	if (rc < 0) {
		bs_load_ctx_fail(ctx, rc);
		return;
	}

	spdk_bit_array_load_mask(ctx->bs->used_blobids, ctx->mask->mask);
	spdk_free(ctx->mask);
	ctx->mask = NULL;

	bs_load_complete(ctx);
}

static void
bs_load_used_clusters_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	uint64_t		lba, lba_count, mask_size;
	int			rc;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}

	/* The type must be correct */
	if (ctx->mask->type != SPDK_MD_MASK_TYPE_USED_CLUSTERS) {
		SPDK_NOTICELOG("Used cluster mask: type %" PRIu8 "\n", ctx->mask->type);
		bs_load_ctx_fail(ctx, -EILSEQ);
		return;
	}
	/*
	 * The length of the mask must be equal to or larger than the total number of clusters. It may be
	 * larger than the total number of clusters due to a failure spdk_bs_grow.
	 */
	if (ctx->mask->length > ctx->bs->total_clusters) {
		SPDK_WARNLOG("Shrink the used_custers mask length to total_clusters");
		ctx->mask->length = ctx->bs->total_clusters;
	}
	if (ctx->mask->length < ctx->bs->total_clusters) {
		SPDK_NOTICELOG("Used cluster mask: length %" PRIu32 " is less than the store's %"
			       PRIu64 " clusters\n", ctx->mask->length, ctx->bs->total_clusters);
		bs_load_ctx_fail(ctx, -EILSEQ);
		return;
	}
	/* The length of the mask (in bits) is not greater than the length of the buffer (converted
	 * to bits): bs_super_check_layout() made the buffer hold total_clusters bits */
	assert(ctx->mask->length <= ((uint64_t)ctx->super->used_cluster_mask_len *
				     ctx->super->md_page_size * 8));

	rc = spdk_bit_array_resize(&ctx->used_clusters, ctx->mask->length);
	if (rc < 0) {
		bs_load_ctx_fail(ctx, rc);
		return;
	}

	spdk_bit_array_load_mask(ctx->used_clusters, ctx->mask->mask);
	ctx->bs->num_free_clusters = spdk_bit_array_count_clear(ctx->used_clusters);
	assert(ctx->bs->num_free_clusters <= ctx->bs->total_clusters);

	spdk_free(ctx->mask);

	/* Read the used blobids mask */
	mask_size = (uint64_t)ctx->super->used_blobid_mask_len * ctx->super->md_page_size;
	ctx->mask = spdk_zmalloc(mask_size, 0x1000, NULL, SPDK_ENV_NUMA_ID_ANY,
				 SPDK_MALLOC_DMA);
	if (!ctx->mask) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}
	lba = bs_page_to_lba(ctx->bs, ctx->super->used_blobid_mask_start);
	lba_count = bs_page_to_lba(ctx->bs, ctx->super->used_blobid_mask_len);
	bs_sequence_read_dev(seq, ctx->mask, lba, lba_count,
			     bs_load_used_blobids_cpl, ctx);
}

static void
bs_load_used_pages_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	uint64_t		lba, lba_count, mask_size;
	int			rc;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}

	/* The type must be correct, and the length of the mask must be exactly equal to the size
	 * (in pages) of the metadata region */
	if (ctx->mask->type != SPDK_MD_MASK_TYPE_USED_PAGES ||
	    ctx->mask->length != ctx->super->md_len) {
		SPDK_NOTICELOG("Used page mask: type %" PRIu8 ", length %" PRIu32
			       "; md_len %" PRIu32 "\n",
			       ctx->mask->type, ctx->mask->length, ctx->super->md_len);
		bs_load_ctx_fail(ctx, -EILSEQ);
		return;
	}
	/* The length of the mask (in bits) is not greater than the length of the buffer (converted
	 * to bits): bs_super_check_layout() made the buffer hold md_len bits */
	assert(ctx->mask->length <= ((uint64_t)ctx->super->used_page_mask_len *
				     ctx->super->md_page_size * 8));

	rc = spdk_bit_array_resize(&ctx->bs->used_md_pages, ctx->mask->length);
	if (rc < 0) {
		bs_load_ctx_fail(ctx, rc);
		return;
	}

	spdk_bit_array_load_mask(ctx->bs->used_md_pages, ctx->mask->mask);
	spdk_free(ctx->mask);

	/* Read the used clusters mask */
	mask_size = (uint64_t)ctx->super->used_cluster_mask_len * ctx->super->md_page_size;
	ctx->mask = spdk_zmalloc(mask_size, 0x1000, NULL, SPDK_ENV_NUMA_ID_ANY,
				 SPDK_MALLOC_DMA);
	if (!ctx->mask) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}
	lba = bs_page_to_lba(ctx->bs, ctx->super->used_cluster_mask_start);
	lba_count = bs_page_to_lba(ctx->bs, ctx->super->used_cluster_mask_len);
	bs_sequence_read_dev(seq, ctx->mask, lba, lba_count,
			     bs_load_used_clusters_cpl, ctx);
}

static void
bs_load_read_used_pages(struct spdk_bs_load_ctx *ctx)
{
	uint64_t lba, lba_count, mask_size;

	/* Read the used pages mask */
	mask_size = (uint64_t)ctx->super->used_page_mask_len * ctx->super->md_page_size;
	ctx->mask = spdk_zmalloc(mask_size, 0x1000, NULL,
				 SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->mask) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}

	lba = bs_page_to_lba(ctx->bs, ctx->super->used_page_mask_start);
	lba_count = bs_page_to_lba(ctx->bs, ctx->super->used_page_mask_len);
	bs_sequence_read_dev(ctx->seq, ctx->mask, lba, lba_count,
			     bs_load_used_pages_cpl, ctx);
}

static struct spdk_blob_md_page *
bs_load_md_page_at(void *pages, struct spdk_bs_load_ctx *ctx, uint32_t index)
{
	/* DMA buffers use the on-disk stride; saved chain pages contain only the 4 KiB payload. */
	return (struct spdk_blob_md_page *)((uintptr_t)pages + (uint64_t)index * ctx->bs->md_page_size);
}

#ifdef SPDK_UNIT_TEST
static uint32_t g_bs_recovery_parse_page_fail_after;
static int g_bs_recovery_parse_page_fail_rc = -EINVAL;
static uint32_t g_bs_recovery_batched_fallback_count;
#endif

static int
bs_load_replay_cluster(struct spdk_bs_load_ctx *ctx, uint32_t cluster_idx)
{
	/* Zero denotes an unallocated cluster. Snapshot operations interrupted by a
	 * crash may reference the same physical cluster from more than one blob.
	 */
	if (cluster_idx == 0 || spdk_bit_array_get(ctx->used_clusters, cluster_idx)) {
		return 0;
	}
	if (spdk_bit_array_set(ctx->used_clusters, cluster_idx) != 0) {
		return -EINVAL;
	}
	if (ctx->bs->num_free_clusters == 0) {
		return -ENOSPC;
	}
	ctx->bs->num_free_clusters--;
	return 0;
}

static int
bs_load_replay_md_parse_page(struct spdk_bs_load_ctx *ctx, struct spdk_blob_md_page *page)
{
	struct spdk_blob_store *bs = ctx->bs;
	struct spdk_blob_md_descriptor *desc;
	size_t	cur_desc = 0;
	int rc;

#ifdef SPDK_UNIT_TEST
	if (g_bs_recovery_parse_page_fail_after != 0 &&
	    --g_bs_recovery_parse_page_fail_after == 0) {
		return g_bs_recovery_parse_page_fail_rc;
	}
#endif

	desc = (struct spdk_blob_md_descriptor *)page->descriptors;
	while (cur_desc < sizeof(page->descriptors)) {
		/* CRC validity does not make a descriptor length safe to dereference. */
		if (desc->length > sizeof(page->descriptors) - cur_desc - sizeof(*desc)) {
			return -EINVAL;
		}
		if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_PADDING) {
			if (desc->length == 0) {
				/* If padding and length are 0, this terminates the page */
				break;
			}
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_EXTENT_RLE) {
			struct spdk_blob_md_descriptor_extent_rle	*desc_extent_rle;
			unsigned int				i, j;
			unsigned int				cluster_count = 0;
			uint32_t				cluster_idx;

			desc_extent_rle = (struct spdk_blob_md_descriptor_extent_rle *)desc;
			if (desc_extent_rle->length == 0 ||
			    desc_extent_rle->length % sizeof(desc_extent_rle->extents[0]) != 0) {
				return -EINVAL;
			}

			for (i = 0; i < desc_extent_rle->length / sizeof(desc_extent_rle->extents[0]); i++) {
				cluster_idx = desc_extent_rle->extents[i].cluster_idx;
				if (cluster_idx != 0 &&
				    (cluster_idx >= bs->total_clusters ||
				     desc_extent_rle->extents[i].length > bs->total_clusters - cluster_idx)) {
					return -EINVAL;
				}
				for (j = 0; j < desc_extent_rle->extents[i].length; j++) {
					/*
					 * cluster_idx = 0 means an unallocated cluster - don't mark that
					 * in the used cluster map.
					 */
					if (cluster_idx != 0) {
						SPDK_NOTICELOG("Recover: cluster %" PRIu32 "\n", cluster_idx + j);
						rc = bs_load_replay_cluster(ctx, cluster_idx + j);
						if (rc != 0) {
							return rc;
						}
					}
					cluster_count++;
				}
			}
			if (cluster_count == 0) {
				return -EINVAL;
			}
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_EXTENT_PAGE) {
			struct spdk_blob_md_descriptor_extent_page	*desc_extent;
			uint32_t					i;
			uint32_t					cluster_count = 0;
			uint32_t					cluster_idx;
			size_t						cluster_idx_length;

			desc_extent = (struct spdk_blob_md_descriptor_extent_page *)desc;
			cluster_idx_length = desc_extent->length - sizeof(desc_extent->start_cluster_idx);

			if (desc_extent->length <= sizeof(desc_extent->start_cluster_idx) ||
			    (cluster_idx_length % sizeof(desc_extent->cluster_idx[0]) != 0)) {
				return -EINVAL;
			}

			for (i = 0; i < cluster_idx_length / sizeof(desc_extent->cluster_idx[0]); i++) {
				cluster_idx = desc_extent->cluster_idx[i];
				/*
				 * cluster_idx = 0 means an unallocated cluster - don't mark that
				 * in the used cluster map.
				 */
				if (cluster_idx != 0) {
					rc = bs_load_replay_cluster(ctx, cluster_idx);
					if (rc != 0) {
						return rc;
					}
				}
				cluster_count++;
			}

			if (cluster_count == 0) {
				return -EINVAL;
			}
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_XATTR) {
			/* Skip this item */
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_XATTR_INTERNAL) {
			/* Skip this item */
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_FLAGS) {
			/* Skip this item */
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_EXTENT_TABLE) {
			struct spdk_blob_md_descriptor_extent_table *desc_extent_table;
			uint32_t num_extent_pages = ctx->num_extent_pages;
			uint32_t i;
			size_t extent_pages_length;
			void *tmp;

			desc_extent_table = (struct spdk_blob_md_descriptor_extent_table *)desc;
			extent_pages_length = desc_extent_table->length - sizeof(desc_extent_table->num_clusters);

			if (desc_extent_table->length == 0 ||
			    (extent_pages_length % sizeof(desc_extent_table->extent_page[0]) != 0)) {
				return -EINVAL;
			}

			for (i = 0; i < extent_pages_length / sizeof(desc_extent_table->extent_page[0]); i++) {
				if (desc_extent_table->extent_page[i].page_idx != 0) {
					if (desc_extent_table->extent_page[i].num_pages != 1) {
						return -EINVAL;
					}
					num_extent_pages += 1;
				}
			}

			if (num_extent_pages > 0) {
				tmp = realloc(ctx->extent_page_num, num_extent_pages * sizeof(uint32_t));
				if (tmp == NULL) {
					return -ENOMEM;
				}
				ctx->extent_page_num = tmp;

				/* Extent table entries contain md page numbers for extent pages.
				 * Zeroes represent unallocated extent pages, those are run-length-encoded.
				 */
				for (i = 0; i < extent_pages_length / sizeof(desc_extent_table->extent_page[0]); i++) {
					if (desc_extent_table->extent_page[i].page_idx != 0) {
						ctx->extent_page_num[ctx->num_extent_pages] = desc_extent_table->extent_page[i].page_idx;
						ctx->num_extent_pages += 1;
					}
				}
			}
		} else {
			/* Error */
			return -EINVAL;
		}
		/* Advance to the next descriptor */
		cur_desc += sizeof(*desc) + desc->length;
		if (cur_desc + sizeof(*desc) > sizeof(page->descriptors)) {
			break;
		}
		desc = (struct spdk_blob_md_descriptor *)((uintptr_t)page->descriptors + cur_desc);
	}
	return 0;
}

static bool
bs_load_cur_extent_page_valid(struct spdk_blob_md_page *page)
{
	uint32_t crc;
	struct spdk_blob_md_descriptor *desc = (struct spdk_blob_md_descriptor *)page->descriptors;
	size_t desc_len;

	crc = blob_md_page_calc_crc(page);
	if (crc != page->crc) {
		return false;
	}

	/* Extent page should always be of sequence num 0. */
	if (page->sequence_num != 0) {
		return false;
	}

	/* Descriptor type must be EXTENT_PAGE. */
	if (desc->type != SPDK_MD_DESCRIPTOR_TYPE_EXTENT_PAGE) {
		return false;
	}

	/* Descriptor length cannot exceed the page. */
	desc_len = sizeof(*desc) + desc->length;
	if (desc_len > sizeof(page->descriptors)) {
		return false;
	}

	/* It has to be the only descriptor in the page. */
	if (desc_len + sizeof(*desc) <= sizeof(page->descriptors)) {
		desc = (struct spdk_blob_md_descriptor *)((uintptr_t)page->descriptors + desc_len);
		if (desc->length != 0) {
			return false;
		}
	}

	return true;
}

static bool
bs_load_cur_md_page_valid(struct spdk_bs_load_ctx *ctx)
{
	uint32_t crc;
	struct spdk_blob_md_page *page = ctx->page;

	crc = blob_md_page_calc_crc(page);
	if (crc != page->crc) {
		return false;
	}

	/* First page of a sequence should match the blobid. */
	if (page->sequence_num == 0 &&
	    bs_page_to_blobid(ctx->cur_page) != page->id) {
		return false;
	}
	return !bs_load_cur_extent_page_valid(page);
}

static void bs_load_replay_cur_md_page(struct spdk_bs_load_ctx *ctx);

static void
bs_load_write_used_clusters_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx	*ctx = cb_arg;

	spdk_free(ctx->mask);
	ctx->mask = NULL;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}

	bs_load_complete(ctx);
}

static void
bs_load_write_used_blobids_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx	*ctx = cb_arg;

	spdk_free(ctx->mask);
	ctx->mask = NULL;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}

	bs_write_used_clusters(seq, ctx, bs_load_write_used_clusters_cpl);
}

static void
bs_load_write_used_pages_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx	*ctx = cb_arg;

	spdk_free(ctx->mask);
	ctx->mask = NULL;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}

	bs_write_used_blobids(seq, ctx, bs_load_write_used_blobids_cpl);
}

static void
bs_load_recovery_super_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}
	bs_write_used_md(seq, ctx, bs_load_write_used_pages_cpl);
}

static void
bs_load_write_used_md(struct spdk_bs_load_ctx *ctx)
{
	uint64_t num_md_clusters, i;

	/* Apply the same final checks to batched recovery and its serial fallback. */
	num_md_clusters = spdk_divide_round_up((uint64_t)ctx->super->md_start + ctx->super->md_len,
					       ctx->bs->pages_per_cluster);
	for (i = 0; i < num_md_clusters; i++) {
		if (spdk_bit_array_get(ctx->used_clusters, i) ||
		    ctx->bs->num_free_clusters == 0 ||
		    spdk_bit_array_set(ctx->used_clusters, i) != 0) {
			/* Blob data may not claim the clusters backing metadata. */
			bs_load_ctx_fail(ctx, -EILSEQ);
			return;
		}
		ctx->bs->num_free_clusters--;
	}

	/* force_recover may start with a clean superblock. Mark it dirty before the
	 * first mask write, so a crash or write failure makes the next load replay
	 * metadata instead of trusting a partially rewritten set of masks.
	 */
	if (ctx->super->clean != 0) {
		ctx->super->clean = 0;
		bs_write_super(ctx->seq, ctx->bs, ctx->super, bs_load_recovery_super_cpl, ctx);
		return;
	}
	bs_write_used_md(ctx->seq, ctx, bs_load_write_used_pages_cpl);
}

static void
bs_load_replay_md_chain_cpl(struct spdk_bs_load_ctx *ctx)
{
	ctx->in_page_chain = false;

	do {
		ctx->page_index++;
	} while (spdk_bit_array_get(ctx->bs->used_md_pages, ctx->page_index) == true);

	if (ctx->page_index < ctx->super->md_len) {
		ctx->cur_page = ctx->page_index;
		bs_load_replay_cur_md_page(ctx);
	} else {
		spdk_free(ctx->page);
		ctx->page = NULL;
		bs_load_write_used_md(ctx);
	}
}

static void
bs_load_replay_extent_page_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	struct spdk_blob_md_page *page;
	uint32_t page_num;
	uint64_t i;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}

	for (i = 0; i < ctx->num_extent_pages; i++) {
		/* Extent pages are only read when present within in chain md.
		 * Integrity of md is not right if that page was not a valid extent page. */
		page = bs_load_md_page_at(ctx->extent_pages, ctx, i);
		if (!bs_load_cur_extent_page_valid(page)) {
			bs_load_ctx_fail(ctx, -EILSEQ);
			return;
		}

		page_num = ctx->extent_page_num[i];
		spdk_bit_array_set(ctx->bs->used_md_pages, page_num);
		if (bs_load_replay_md_parse_page(ctx, page)) {
			bs_load_ctx_fail(ctx, -EILSEQ);
			return;
		}
	}

	spdk_free(ctx->extent_pages);
	ctx->extent_pages = NULL;
	free(ctx->extent_page_num);
	ctx->extent_page_num = NULL;
	ctx->num_extent_pages = 0;

	bs_load_replay_md_chain_cpl(ctx);
}

static void
bs_load_replay_extent_pages(struct spdk_bs_load_ctx *ctx)
{
	spdk_bs_batch_t *batch;
	uint32_t page;
	uint64_t lba;
	uint64_t i;

	ctx->extent_pages = spdk_zmalloc(ctx->super->md_page_size * ctx->num_extent_pages, 0,
					 NULL, SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->extent_pages) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}

	/* Validate every reference before submitting the batch. */
	for (i = 0; i < ctx->num_extent_pages; i++) {
		if (ctx->extent_page_num[i] >= ctx->super->md_len) {
			bs_load_ctx_fail(ctx, -EILSEQ);
			return;
		}
	}

	batch = bs_sequence_to_batch(ctx->seq, bs_load_replay_extent_page_cpl, ctx);

	for (i = 0; i < ctx->num_extent_pages; i++) {
		page = ctx->extent_page_num[i];
		assert(page < ctx->super->md_len);
		lba = bs_md_page_to_lba(ctx->bs, page);
		bs_batch_read_dev(batch, bs_load_md_page_at(ctx->extent_pages, ctx, i), lba,
				  bs_byte_to_lba(ctx->bs, ctx->super->md_page_size));
	}

	bs_batch_close(batch);
}

static void
bs_load_replay_md_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	uint32_t page_num;
	struct spdk_blob_md_page *page;
	bool valid;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}

	page_num = ctx->cur_page;
	page = ctx->page;
	valid = bs_load_cur_md_page_valid(ctx);
	/* Unused pages may be invalid. A page referenced by a live chain may not:
	 * this path also serves as the fallback when batched allocation fails.
	 */
	if (ctx->in_page_chain &&
	    (!valid || page->id != ctx->blobid || page->sequence_num != ctx->page_sequence_num)) {
		bs_load_ctx_fail(ctx, -EILSEQ);
		return;
	}
	if (valid) {
		if (page->sequence_num == 0 || ctx->in_page_chain == true) {
			spdk_spin_lock(&ctx->bs->used_lock);
			bs_claim_md_page(ctx->bs, page_num);
			spdk_spin_unlock(&ctx->bs->used_lock);
			if (page->sequence_num == 0) {
				ctx->blobid = page->id;
				SPDK_NOTICELOG("Recover: blob 0x%" PRIx32 "\n", page_num);
				spdk_bit_array_set(ctx->bs->used_blobids, page_num);
			}
			if (bs_load_replay_md_parse_page(ctx, page)) {
				bs_load_ctx_fail(ctx, -EILSEQ);
				return;
			}
			if (page->next != SPDK_INVALID_MD_PAGE) {
				if (page->next >= ctx->super->md_len ||
				    spdk_bit_array_get(ctx->bs->used_md_pages, page->next)) {
					bs_load_ctx_fail(ctx, -EILSEQ);
					return;
				}
				ctx->page_sequence_num = page->sequence_num + 1;
				ctx->in_page_chain = true;
				ctx->cur_page = page->next;
				bs_load_replay_cur_md_page(ctx);
				return;
			}
			if (ctx->num_extent_pages != 0) {
				bs_load_replay_extent_pages(ctx);
				return;
			}
		}
	}
	bs_load_replay_md_chain_cpl(ctx);
}

static void
bs_load_replay_cur_md_page(struct spdk_bs_load_ctx *ctx)
{
	uint64_t lba;

	assert(ctx->cur_page < ctx->super->md_len);
	lba = bs_md_page_to_lba(ctx->bs, ctx->cur_page);
	bs_sequence_read_dev(ctx->seq, ctx->page, lba,
			     bs_byte_to_lba(ctx->bs, ctx->super->md_page_size),
			     bs_load_replay_md_cpl, ctx);
}

static void
bs_load_replay_md(struct spdk_bs_load_ctx *ctx)
{
	ctx->page_index = 0;
	ctx->cur_page = 0;
	ctx->page = spdk_zmalloc(ctx->bs->md_page_size, 0,
				 NULL, SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->page) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}
	bs_load_replay_cur_md_page(ctx);
}

/* Recovery has three stages: discover roots, read their chains, then build used masks.
 * Reads may run in parallel, but mask updates follow root-page order. Nothing is
 * written until every discovered chain and its extent pages have been validated.
 *
 * Allocation failures can fall back to serial recovery after clearing partial masks.
 * Failed scan reads are retried one page at a time. A failed retry or a replay
 * read/validation error aborts the load. Both replay paths require complete chains
 * and share the final checks and mask-write ordering.
 */
struct bs_recovery_chain {
	uint32_t				current_page;
	uint32_t				*page_nums;
	/* Owns 4 KiB page copies until the batched context is released. QD bounds
	 * concurrent reads, not the total memory retained across all chains.
	 */
	struct spdk_blob_md_page		*pages;
	uint32_t				page_count;
	uint32_t				page_cap;
	bool					active;
};

struct bs_recovery_replay_slot {
	uint32_t				chain_idx;
	uint32_t				page_num;
};

struct bs_recovery_scan_slot {
	uint32_t				start_page;
	uint32_t				page_count;
};

struct bs_recovery_summary_slot {
	uint32_t				chain_idx;
	uint32_t				page_idx;
	uint32_t				page_count;
};

/* Hints for planning reads only; replay rereads and validates the full metadata pages. */
struct bs_recovery_page_summary {
	spdk_blob_id				id;
	uint32_t				sequence_num;
	uint32_t				next;
	bool					valid;
};

/* Number of contiguous metadata pages to read per scan I/O. */
#define BS_RECOVERY_SCAN_CHUNK_PAGES			256
/* Initial root-page list capacity; grows as needed for blobstores with more blobs. */
#define BS_RECOVERY_ROOT_PAGES_INITIAL_CAP		64
/* Initial per-chain page capacity; most blob metadata chains are short. */
#define BS_RECOVERY_CHAIN_PAGES_INITIAL_CAP		4

struct bs_recovery_batched_ctx {
	struct spdk_bs_load_ctx			*load_ctx;
	uint32_t				scan_qd;
	uint32_t				scan_pages_per_io;
	uint32_t				replay_qd;

	struct spdk_blob_md_page		*scan_pages;
	struct bs_recovery_scan_slot		*scan_slots;
	struct bs_recovery_page_summary		*page_summaries;
	uint32_t				scan_io_count;
	uint32_t				next_scan_page;
	uint32_t				scan_retry_slot;
	uint32_t				scan_retry_page_offset;

	uint32_t				*root_pages;
	uint32_t				root_count;
	uint32_t				root_cap;

	struct bs_recovery_chain		*chains;
	uint32_t				chain_count;
	uint32_t				next_chain_idx;
	uint32_t				active_chains;

	struct spdk_blob_md_page		*replay_pages;
	struct bs_recovery_replay_slot		*replay_slots;
	uint32_t				replay_count;
	struct bs_recovery_summary_slot		*summary_slots;
	uint32_t				summary_replay_chain_idx;
	uint32_t				summary_replay_page_idx;
	uint32_t				summary_replay_count;

	uint32_t				commit_idx;
};

static void bs_recovery_commit_next_chain(struct bs_recovery_batched_ctx *bctx);
static void bs_recovery_scan_submit(struct bs_recovery_batched_ctx *bctx);
static void bs_recovery_start_replay(struct bs_recovery_batched_ctx *bctx);

static uint32_t
bs_recovery_qd(uint32_t configured_qd, uint32_t item_count)
{
	assert(item_count > 0);

	return spdk_min(configured_qd, item_count);
}

static void
bs_recovery_batched_free(struct bs_recovery_batched_ctx *bctx)
{
	uint32_t i;

	if (bctx == NULL) {
		return;
	}

	if (bctx->chains != NULL) {
		for (i = 0; i < bctx->chain_count; i++) {
			free(bctx->chains[i].page_nums);
			free(bctx->chains[i].pages);
		}
	}

	free(bctx->chains);
	free(bctx->root_pages);
	free(bctx->page_summaries);
	spdk_free(bctx->scan_pages);
	free(bctx->scan_slots);
	spdk_free(bctx->replay_pages);
	free(bctx->replay_slots);
	free(bctx->summary_slots);
	free(bctx);
}

static bool
bs_recovery_pages_size_valid(uint64_t page_count, uint32_t md_page_size)
{
	return md_page_size != 0 && page_count <= SIZE_MAX / md_page_size;
}

static bool
bs_recovery_array_size_valid(uint32_t count, size_t elem_size)
{
	return elem_size != 0 && count <= SIZE_MAX / elem_size;
}

static bool
bs_recovery_chain_page_valid(struct bs_recovery_chain *chain, struct spdk_blob_md_page *page,
			     uint32_t page_num)
{
	uint32_t crc;

	crc = blob_md_page_calc_crc(page);
	if (crc != page->crc) {
		return false;
	}

	if (bs_load_cur_extent_page_valid(page)) {
		return false;
	}

	if (page->sequence_num != chain->page_count) {
		return false;
	}

	if (chain->page_count == 0 && page->id != bs_page_to_blobid(page_num)) {
		return false;
	}

	if (chain->page_count != 0 && page->id != chain->pages[0].id) {
		return false;
	}

	return true;
}

static int
bs_recovery_add_root(struct bs_recovery_batched_ctx *bctx, uint32_t root_page)
{
	void *tmp;

	if (bctx->root_count == bctx->root_cap) {
		uint32_t new_cap;

		if (bctx->root_cap > UINT32_MAX / 2) {
			return -ENOMEM;
		}
		new_cap = bctx->root_cap == 0 ? BS_RECOVERY_ROOT_PAGES_INITIAL_CAP :
			  bctx->root_cap * 2;
		if (!bs_recovery_array_size_valid(new_cap, sizeof(*bctx->root_pages))) {
			return -ENOMEM;
		}

		tmp = realloc(bctx->root_pages, new_cap * sizeof(*bctx->root_pages));
		if (tmp == NULL) {
			return -ENOMEM;
		}
		bctx->root_pages = tmp;
		bctx->root_cap = new_cap;
	}

	bctx->root_pages[bctx->root_count++] = root_page;
	return 0;
}

static int
bs_recovery_chain_append_page(struct bs_recovery_chain *chain, struct spdk_blob_md_page *page,
			      uint32_t page_num)
{
	uint32_t *new_page_nums;
	struct spdk_blob_md_page *new_pages;

	if (chain->page_count == chain->page_cap) {
		uint32_t new_cap;

		if (chain->page_cap > UINT32_MAX / 2) {
			return -ENOMEM;
		}
		new_cap = chain->page_cap == 0 ? BS_RECOVERY_CHAIN_PAGES_INITIAL_CAP :
			  chain->page_cap * 2;
		if (!bs_recovery_array_size_valid(new_cap, sizeof(*chain->page_nums)) ||
		    !bs_recovery_array_size_valid(new_cap, sizeof(*chain->pages))) {
			return -ENOMEM;
		}

		new_page_nums = malloc(new_cap * sizeof(*new_page_nums));
		if (new_page_nums == NULL) {
			return -ENOMEM;
		}

		new_pages = malloc(new_cap * sizeof(*new_pages));
		if (new_pages == NULL) {
			free(new_page_nums);
			return -ENOMEM;
		}

		if (chain->page_count != 0) {
			memcpy(new_page_nums, chain->page_nums, chain->page_count * sizeof(*chain->page_nums));
			memcpy(new_pages, chain->pages, chain->page_count * sizeof(*chain->pages));
		}
		free(chain->page_nums);
		free(chain->pages);
		chain->page_nums = new_page_nums;
		chain->pages = new_pages;
		chain->page_cap = new_cap;
	}

	chain->page_nums[chain->page_count] = page_num;
	memcpy(&chain->pages[chain->page_count], page, sizeof(*page));
	chain->page_count++;
	return 0;
}

static void
bs_recovery_batched_fail(struct bs_recovery_batched_ctx *bctx, int bserrno, const char *reason)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;

	SPDK_ERRLOG("Batched blobstore recovery failed: %s (%d)\n", reason, bserrno);
	/* Called after all submitted reads complete, so their buffers can be freed. */
	bs_recovery_batched_free(bctx);
	bs_load_ctx_fail(ctx, bserrno);
}

/* Restart serial recovery for resource failures, not unreadable or invalid metadata.
 * Call only when no reads are outstanding. This releases bctx, and serial recovery
 * may complete inline and release ctx too; callers must return without accessing either.
 */
static void
bs_recovery_batched_fallback(struct bs_recovery_batched_ctx *bctx, const char *reason)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;

	SPDK_WARNLOG("Falling back to serial blobstore recovery: %s\n", reason);

#ifdef SPDK_UNIT_TEST
	g_bs_recovery_batched_fallback_count++;
#endif

	/* Batched recovery may have partially populated masks. Reset them before serial replay. */
	spdk_bit_array_clear_mask(ctx->bs->used_md_pages);
	spdk_bit_array_clear_mask(ctx->bs->used_blobids);
	spdk_bit_array_clear_mask(ctx->used_clusters);
	ctx->bs->num_free_clusters = ctx->bs->total_clusters;
	ctx->num_extent_pages = 0;
	free(ctx->extent_page_num);
	ctx->extent_page_num = NULL;
	spdk_free(ctx->extent_pages);
	ctx->extent_pages = NULL;

	bs_recovery_batched_free(bctx);
	bs_load_replay_md(ctx);
}

static bool
bs_recovery_scan_record_root(struct bs_recovery_batched_ctx *bctx,
			     struct spdk_blob_md_page *page, uint32_t page_num)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	uint32_t crc;

	crc = blob_md_page_calc_crc(page);
	/* Discovery also reads unused pages. Only valid metadata pages provide hints;
	 * pages referenced by a discovered chain must still pass replay validation.
	 */
	if (crc != page->crc || bs_load_cur_extent_page_valid(page)) {
		return true;
	}

	if (bctx->page_summaries != NULL) {
		bctx->page_summaries[page_num].id = page->id;
		bctx->page_summaries[page_num].sequence_num = page->sequence_num;
		bctx->page_summaries[page_num].next = page->next;
		bctx->page_summaries[page_num].valid = true;
	}

	if (page->sequence_num == 0 && page->id == bs_page_to_blobid(page_num)) {
		if (bctx->root_count >= ctx->super->md_len) {
			bs_recovery_batched_fail(bctx, -EILSEQ, "excessive root pages detected");
			return false;
		}
		if (bs_recovery_add_root(bctx, page_num) != 0) {
			bs_recovery_batched_fallback(bctx, "failed to record root page");
			return false;
		}
	}

	return true;
}

static void
bs_recovery_scan_continue(struct bs_recovery_batched_ctx *bctx)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;

	if (bctx->next_scan_page >= ctx->super->md_len) {
		SPDK_NOTICELOG("Batched blobstore recovery discovered %" PRIu32 " root pages\n",
			       bctx->root_count);
		bs_recovery_start_replay(bctx);
		return;
	}

	bs_recovery_scan_submit(bctx);
}

static void
bs_recovery_finish(struct bs_recovery_batched_ctx *bctx)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;

	SPDK_NOTICELOG("Batched blobstore recovery completed: roots=%" PRIu32 "\n",
		       bctx->root_count);
	bs_recovery_batched_free(bctx);
	bs_load_write_used_md(ctx);
}

static void
bs_recovery_commit_extent_pages_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct bs_recovery_batched_ctx *bctx = cb_arg;
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	struct spdk_blob_md_page *page;
	uint32_t page_num;
	uint64_t i;
	int rc;

	/* This is the completion of the closed batch, not an individual extent read.
	 * All reads have finished, so failure or fallback can safely release their buffers.
	 */
	if (bserrno != 0) {
		bs_recovery_batched_fail(bctx, bserrno, "extent page read failed");
		return;
	}

	for (i = 0; i < ctx->num_extent_pages; i++) {
		page = bs_load_md_page_at(ctx->extent_pages, ctx, i);
		if (!bs_load_cur_extent_page_valid(page)) {
			bs_recovery_batched_fail(bctx, -EILSEQ, "invalid extent page");
			return;
		}

		page_num = ctx->extent_page_num[i];
		if (spdk_bit_array_get(ctx->bs->used_md_pages, page_num)) {
			/* An interrupted snapshot operation can leave two roots sharing an
			 * extent page. Its clusters are already accounted for; bs_load_iter()
			 * will finish the snapshot repair after recovery.
			 */
			continue;
		}
		spdk_bit_array_set(ctx->bs->used_md_pages, page_num);
		rc = bs_load_replay_md_parse_page(ctx, page);
		if (rc != 0) {
			if (rc == -ENOMEM) {
				bs_recovery_batched_fallback(bctx, "failed to parse extent page");
			} else {
				bs_recovery_batched_fail(bctx, -EILSEQ, "failed to parse extent page");
			}
			return;
		}
	}

	spdk_free(ctx->extent_pages);
	ctx->extent_pages = NULL;
	free(ctx->extent_page_num);
	ctx->extent_page_num = NULL;
	ctx->num_extent_pages = 0;

	bctx->commit_idx++;
	bs_recovery_commit_next_chain(bctx);
}

static void
bs_recovery_read_extent_pages(struct bs_recovery_batched_ctx *bctx)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	spdk_bs_batch_t *batch;
	uint64_t i, lba;
	uint32_t page;

	for (i = 0; i < ctx->num_extent_pages; i++) {
		page = ctx->extent_page_num[i];
		if (page >= ctx->super->md_len) {
			bs_recovery_batched_fail(bctx, -EILSEQ, "extent page out of range");
			return;
		}
	}

	if (!bs_recovery_pages_size_valid(ctx->num_extent_pages, ctx->super->md_page_size)) {
		bs_recovery_batched_fallback(bctx, "extent page buffer size overflow");
		return;
	}

	ctx->extent_pages = spdk_zmalloc(ctx->super->md_page_size * ctx->num_extent_pages, 0,
					 NULL, SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (ctx->extent_pages == NULL) {
		bs_recovery_batched_fallback(bctx, "failed to allocate extent page buffer");
		return;
	}

	/* Commit waits for all extent pages of this chain before advancing to the next.
	 * These reads form one batch; recovery_qd only limits scan and chain replay.
	 */
	batch = bs_sequence_to_batch(ctx->seq, bs_recovery_commit_extent_pages_cpl, bctx);
	for (i = 0; i < ctx->num_extent_pages; i++) {
		page = ctx->extent_page_num[i];
		lba = bs_md_page_to_lba(ctx->bs, page);
		bs_batch_read_dev(batch, bs_load_md_page_at(ctx->extent_pages, ctx, i), lba,
				  bs_byte_to_lba(ctx->bs, ctx->super->md_page_size));
	}
	bs_batch_close(batch);
}

static void
bs_recovery_commit_next_chain(struct bs_recovery_batched_ctx *bctx)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	struct bs_recovery_chain *chain;
	uint32_t i, page_num, blob_page;
	int rc;

	/* Commit follows root-page order. Updates remain in memory until all chains
	 * pass validation, so allocation fallback can discard the partial masks and restart.
	 */
	while (bctx->commit_idx < bctx->chain_count) {
		chain = &bctx->chains[bctx->commit_idx];
		if (chain->page_count == 0) {
			bctx->commit_idx++;
			continue;
		}

		blob_page = bs_blobid_to_page(chain->pages[0].id);
		if (blob_page >= ctx->super->md_len ||
		    spdk_bit_array_get(ctx->bs->used_blobids, blob_page)) {
			bs_recovery_batched_fail(bctx, -EILSEQ, "duplicate blobid");
			return;
		}

		for (i = 0; i < chain->page_count; i++) {
			page_num = chain->page_nums[i];
			if (page_num >= ctx->super->md_len ||
			    spdk_bit_array_get(ctx->bs->used_md_pages, page_num)) {
				bs_recovery_batched_fail(bctx, -EILSEQ, "duplicate metadata page");
				return;
			}
		}

		spdk_spin_lock(&ctx->bs->used_lock);
		for (i = 0; i < chain->page_count; i++) {
			bs_claim_md_page(ctx->bs, chain->page_nums[i]);
		}
		spdk_spin_unlock(&ctx->bs->used_lock);
		SPDK_NOTICELOG("Recover: blob 0x%" PRIx32 "\n", blob_page);
		spdk_bit_array_set(ctx->bs->used_blobids, blob_page);

		for (i = 0; i < chain->page_count; i++) {
			rc = bs_load_replay_md_parse_page(ctx, &chain->pages[i]);
			if (rc != 0) {
				if (rc == -ENOMEM) {
					bs_recovery_batched_fallback(bctx, "failed to parse metadata chain");
				} else {
					bs_recovery_batched_fail(bctx, -EILSEQ, "failed to parse metadata chain");
				}
				return;
			}
		}

		if (ctx->num_extent_pages != 0) {
			bs_recovery_read_extent_pages(bctx);
			return;
		}

		bctx->commit_idx++;
	}

	bs_recovery_finish(bctx);
}

static void bs_recovery_replay_submit(struct bs_recovery_batched_ctx *bctx);

static void
bs_recovery_chain_reset(struct bs_recovery_chain *chain)
{
	free(chain->page_nums);
	free(chain->pages);
	memset(chain, 0, sizeof(*chain));
}

static int
bs_recovery_chain_append_page_num(struct bs_recovery_chain *chain, uint32_t page_num)
{
	uint32_t *new_page_nums;
	uint32_t new_cap;

	if (chain->page_count == chain->page_cap) {
		if (chain->page_cap > UINT32_MAX / 2) {
			return -ENOMEM;
		}
		new_cap = chain->page_cap == 0 ? BS_RECOVERY_CHAIN_PAGES_INITIAL_CAP :
			  chain->page_cap * 2;
		if (!bs_recovery_array_size_valid(new_cap, sizeof(*chain->page_nums))) {
			return -ENOMEM;
		}

		new_page_nums = realloc(chain->page_nums, new_cap * sizeof(*new_page_nums));
		if (new_page_nums == NULL) {
			return -ENOMEM;
		}
		chain->page_nums = new_page_nums;
		chain->page_cap = new_cap;
	}

	chain->page_nums[chain->page_count++] = page_num;
	return 0;
}

static bool
bs_recovery_build_chain_from_summary(struct bs_recovery_batched_ctx *bctx,
				     struct bs_recovery_chain *chain, uint32_t root_page)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	struct bs_recovery_page_summary *summary;
	spdk_blob_id root_id = SPDK_BLOBID_INVALID;
	uint32_t page_num, sequence_num;

	page_num = root_page;
	sequence_num = 0;
	while (page_num != SPDK_INVALID_MD_PAGE) {
		if (page_num >= ctx->super->md_len || sequence_num >= ctx->super->md_len) {
			return false;
		}

		summary = &bctx->page_summaries[page_num];
		if (!summary->valid || summary->sequence_num != sequence_num) {
			return false;
		}

		if (sequence_num == 0) {
			if (summary->id != bs_page_to_blobid(page_num)) {
				return false;
			}
			root_id = summary->id;
		} else if (summary->id != root_id) {
			return false;
		}

		if (bs_recovery_chain_append_page_num(chain, page_num) != 0) {
			return false;
		}

		if (summary->next != SPDK_INVALID_MD_PAGE && summary->next >= ctx->super->md_len) {
			return false;
		}
		page_num = summary->next;
		sequence_num++;
	}

	if (chain->page_count == 0 ||
	    !bs_recovery_pages_size_valid(chain->page_count, ctx->super->md_page_size)) {
		return false;
	}

	chain->pages = calloc(chain->page_count, sizeof(*chain->pages));
	if (chain->pages == NULL) {
		return false;
	}

	return true;
}

static void
bs_recovery_reset_chains_for_standard_replay(struct bs_recovery_batched_ctx *bctx)
{
	uint32_t i;

	for (i = 0; i < bctx->chain_count; i++) {
		bs_recovery_chain_reset(&bctx->chains[i]);
		bctx->chains[i].current_page = bctx->root_pages[i];
	}

	bctx->next_chain_idx = 0;
	bctx->active_chains = 0;
	bctx->replay_count = 0;
}

static void
bs_recovery_start_standard_replay(struct bs_recovery_batched_ctx *bctx)
{
	bctx->replay_qd = bs_recovery_qd(bctx->load_ctx->recovery_qd,
					 bctx->chain_count);
	SPDK_NOTICELOG("Batched blobstore recovery starting replay: chains=%" PRIu32
		       " qd=%" PRIu32 "\n", bctx->chain_count, bctx->replay_qd);

	if (!bs_recovery_pages_size_valid(bctx->replay_qd, bctx->load_ctx->super->md_page_size)) {
		bs_recovery_batched_fallback(bctx, "replay buffer size overflow");
		return;
	}

	bctx->replay_pages = spdk_zmalloc((uint64_t)bctx->replay_qd * bctx->load_ctx->super->md_page_size,
					  0, NULL, SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	bctx->replay_slots = calloc(bctx->replay_qd, sizeof(*bctx->replay_slots));
	if (bctx->replay_pages == NULL || bctx->replay_slots == NULL) {
		bs_recovery_batched_fallback(bctx, "failed to allocate replay buffers");
		return;
	}

	bs_recovery_replay_submit(bctx);
}

static bool
bs_recovery_summary_page_valid(struct bs_recovery_chain *chain, struct spdk_blob_md_page *page,
			       uint32_t page_idx)
{
	uint32_t page_num, next_page;
	uint32_t crc;

	page_num = chain->page_nums[page_idx];
	crc = blob_md_page_calc_crc(page);
	if (crc != page->crc || bs_load_cur_extent_page_valid(page)) {
		return false;
	}

	if (page->sequence_num != page_idx) {
		return false;
	}

	if (page_idx == 0) {
		if (page->id != bs_page_to_blobid(page_num)) {
			return false;
		}
	} else if (page->id != chain->pages[0].id) {
		return false;
	}

	next_page = page_idx + 1 < chain->page_count ? chain->page_nums[page_idx + 1] :
		    SPDK_INVALID_MD_PAGE;
	return page->next == next_page;
}

static void bs_recovery_summary_replay_submit(struct bs_recovery_batched_ctx *bctx);

static void
bs_recovery_summary_replay_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct bs_recovery_batched_ctx *bctx = cb_arg;
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	struct bs_recovery_chain *chain;
	struct bs_recovery_summary_slot *slot;
	struct spdk_blob_md_page *page;
	uint32_t i, j, page_idx;

	if (bserrno != 0) {
		bs_recovery_batched_fail(bctx, bserrno, "summary replay read failed");
		return;
	}

	for (i = 0; i < bctx->summary_replay_count; i++) {
		slot = &bctx->summary_slots[i];
		chain = &bctx->chains[slot->chain_idx];
		for (j = 0; j < slot->page_count; j++) {
			page_idx = slot->page_idx + j;
			page = bs_load_md_page_at(bctx->scan_pages, ctx,
						  i * bctx->scan_pages_per_io + j);
			if (!bs_recovery_summary_page_valid(chain, page, page_idx)) {
				/* A discovered chain must still match the data read from disk. */
				bs_recovery_batched_fail(bctx, -EILSEQ, "invalid summary replay page");
				return;
			}
			memcpy(&chain->pages[page_idx], page, sizeof(*page));
		}
	}

	bs_recovery_summary_replay_submit(bctx);
}

static void
bs_recovery_summary_replay_submit(struct bs_recovery_batched_ctx *bctx)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	struct bs_recovery_chain *chain;
	spdk_bs_batch_t *batch;
	uint32_t page_idx, page_count, start_page;
	uint64_t lba, byte_count;

	while (bctx->summary_replay_chain_idx < bctx->chain_count) {
		chain = &bctx->chains[bctx->summary_replay_chain_idx];
		if (bctx->summary_replay_page_idx < chain->page_count) {
			break;
		}
		bctx->summary_replay_chain_idx++;
		bctx->summary_replay_page_idx = 0;
	}

	if (bctx->summary_replay_chain_idx >= bctx->chain_count) {
		SPDK_NOTICELOG("Batched blobstore recovery summary replay completed: chains=%" PRIu32 "\n",
			       bctx->chain_count);
		bctx->commit_idx = 0;
		bs_recovery_commit_next_chain(bctx);
		return;
	}

	bctx->summary_replay_count = 0;
	batch = bs_sequence_to_batch(ctx->seq, bs_recovery_summary_replay_cpl, bctx);
	while (bctx->summary_replay_count < bctx->scan_qd &&
	       bctx->summary_replay_chain_idx < bctx->chain_count) {
		chain = &bctx->chains[bctx->summary_replay_chain_idx];
		if (bctx->summary_replay_page_idx >= chain->page_count) {
			bctx->summary_replay_chain_idx++;
			bctx->summary_replay_page_idx = 0;
			continue;
		}

		page_idx = bctx->summary_replay_page_idx;
		start_page = chain->page_nums[page_idx];
		page_count = 1;
		/* Merge adjacent disk pages while preserving the chain's linked-list order. */
		while (page_idx + page_count < chain->page_count &&
		       page_count < bctx->scan_pages_per_io &&
		       chain->page_nums[page_idx + page_count] == start_page + page_count) {
			page_count++;
		}

		bctx->summary_slots[bctx->summary_replay_count].chain_idx =
			bctx->summary_replay_chain_idx;
		bctx->summary_slots[bctx->summary_replay_count].page_idx = page_idx;
		bctx->summary_slots[bctx->summary_replay_count].page_count = page_count;

		lba = bs_md_page_to_lba(ctx->bs, start_page);
		byte_count = (uint64_t)page_count * ctx->super->md_page_size;
		/* Use fixed-size per-slot buffers. This may waste memory for 1-page ranges,
		 * but keeps completion bookkeeping simple and bounded by the scan buffer size.
		 */
		bs_batch_read_dev(batch,
				  bs_load_md_page_at(bctx->scan_pages, ctx,
						     bctx->summary_replay_count *
						     bctx->scan_pages_per_io),
				  lba, bs_byte_to_lba(ctx->bs, byte_count));
		bctx->summary_replay_page_idx += page_count;
		bctx->summary_replay_count++;
	}
	assert(bctx->summary_replay_count > 0);

	bs_batch_close(batch);
}

static bool
bs_recovery_try_summary_replay(struct bs_recovery_batched_ctx *bctx)
{
	uint32_t i;

	if (bctx->page_summaries == NULL) {
		return false;
	}

	for (i = 0; i < bctx->chain_count; i++) {
		if (!bs_recovery_build_chain_from_summary(bctx, &bctx->chains[i],
				bctx->root_pages[i])) {
			/* No replay reads or mask updates have started. Discard these page lists
			 * but keep the discovered roots for standard batched replay. Actual replay
			 * read/validation failures abort the load instead of taking this path.
			 */
			bs_recovery_reset_chains_for_standard_replay(bctx);
			return false;
		}
	}

	bctx->summary_slots = calloc(bctx->scan_qd, sizeof(*bctx->summary_slots));
	if (bctx->summary_slots == NULL) {
		bs_recovery_reset_chains_for_standard_replay(bctx);
		return false;
	}

	SPDK_NOTICELOG("Batched blobstore recovery using summary replay: chains=%" PRIu32 "\n",
		       bctx->chain_count);
	bctx->summary_replay_chain_idx = 0;
	bctx->summary_replay_page_idx = 0;
	bctx->summary_replay_count = 0;
	bs_recovery_summary_replay_submit(bctx);
	return true;
}

static void
bs_recovery_replay_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct bs_recovery_batched_ctx *bctx = cb_arg;
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	struct bs_recovery_chain *chain;
	struct spdk_blob_md_page *page;
	uint32_t i;

	if (bserrno != 0) {
		bs_recovery_batched_fail(bctx, bserrno, "chain page read failed");
		return;
	}

	for (i = 0; i < bctx->replay_count; i++) {
		chain = &bctx->chains[bctx->replay_slots[i].chain_idx];
		page = bs_load_md_page_at(bctx->replay_pages, ctx, i);
		if (!bs_recovery_chain_page_valid(chain, page, bctx->replay_slots[i].page_num)) {
			bs_recovery_batched_fail(bctx, -EILSEQ, "invalid chain page");
			return;
		}
		if (bs_recovery_chain_append_page(chain, page, bctx->replay_slots[i].page_num) != 0) {
			bs_recovery_batched_fallback(bctx, "failed to append chain page");
			return;
		}
		if (page->next == SPDK_INVALID_MD_PAGE) {
			chain->active = false;
			bctx->active_chains--;
		} else if (page->next >= ctx->super->md_len) {
			bs_recovery_batched_fail(bctx, -EILSEQ, "next metadata page out of range");
			return;
		} else {
			chain->current_page = page->next;
		}
	}

	bs_recovery_replay_submit(bctx);
}

static void
bs_recovery_replay_submit(struct bs_recovery_batched_ctx *bctx)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	spdk_bs_batch_t *batch;
	uint32_t i;
	uint64_t lba;

	/* Keep at most replay_qd chains active, reading one metadata page per active chain. */
	while (bctx->active_chains < bctx->replay_qd && bctx->next_chain_idx < bctx->chain_count) {
		bctx->chains[bctx->next_chain_idx].active = true;
		bctx->active_chains++;
		bctx->next_chain_idx++;
	}

	if (bctx->active_chains == 0) {
		SPDK_NOTICELOG("Batched blobstore recovery replay completed: chains=%" PRIu32 "\n",
			       bctx->chain_count);
		bctx->commit_idx = 0;
		bs_recovery_commit_next_chain(bctx);
		return;
	}

	bctx->replay_count = 0;
	batch = bs_sequence_to_batch(ctx->seq, bs_recovery_replay_cpl, bctx);
	for (i = 0; i < bctx->chain_count && bctx->replay_count < bctx->replay_qd; i++) {
		if (!bctx->chains[i].active) {
			continue;
		}
		bctx->replay_slots[bctx->replay_count].chain_idx = i;
		bctx->replay_slots[bctx->replay_count].page_num = bctx->chains[i].current_page;
		lba = bs_md_page_to_lba(ctx->bs, bctx->chains[i].current_page);
		bs_batch_read_dev(batch, bs_load_md_page_at(bctx->replay_pages, ctx, bctx->replay_count),
				  lba, bs_byte_to_lba(ctx->bs, ctx->super->md_page_size));
		bctx->replay_count++;
	}
	assert(bctx->replay_count > 0);
	bs_batch_close(batch);
}

static void
bs_recovery_start_replay(struct bs_recovery_batched_ctx *bctx)
{
	uint32_t i;

	/* Phase 2: replay each discovered root chain with bounded concurrency. */
	bctx->chain_count = bctx->root_count;
	if (bctx->chain_count == 0) {
		bs_recovery_finish(bctx);
		return;
	}

	bctx->chains = calloc(bctx->chain_count, sizeof(*bctx->chains));
	if (bctx->chains == NULL) {
		bs_recovery_batched_fallback(bctx, "failed to allocate recovery chains");
		return;
	}

	for (i = 0; i < bctx->chain_count; i++) {
		bctx->chains[i].current_page = bctx->root_pages[i];
	}

	if (bs_recovery_try_summary_replay(bctx)) {
		return;
	}

	bs_recovery_start_standard_replay(bctx);
}

static void bs_recovery_scan_retry_submit(struct bs_recovery_batched_ctx *bctx);

static bool
bs_recovery_scan_retry_advance(struct bs_recovery_batched_ctx *bctx)
{
	while (bctx->scan_retry_slot < bctx->scan_io_count) {
		if (bctx->scan_retry_page_offset <
		    bctx->scan_slots[bctx->scan_retry_slot].page_count) {
			return true;
		}

		bctx->scan_retry_slot++;
		bctx->scan_retry_page_offset = 0;
	}

	return false;
}

static void
bs_recovery_scan_retry_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct bs_recovery_batched_ctx *bctx = cb_arg;
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	struct spdk_blob_md_page *page;
	uint32_t page_num, page_index;

	if (bserrno != 0) {
		/* Root discovery is incomplete. Never persist masks after a failed retry. */
		bs_recovery_batched_fail(bctx, bserrno, "root discovery page retry failed");
		return;
	}

	page_num = bctx->scan_slots[bctx->scan_retry_slot].start_page +
		   bctx->scan_retry_page_offset;
	page_index = bctx->scan_retry_slot * bctx->scan_pages_per_io +
		     bctx->scan_retry_page_offset;
	page = bs_load_md_page_at(bctx->scan_pages, ctx, page_index);
	if (!bs_recovery_scan_record_root(bctx, page, page_num)) {
		return;
	}

	bctx->scan_retry_page_offset++;
	if (bs_recovery_scan_retry_advance(bctx)) {
		bs_recovery_scan_retry_submit(bctx);
		return;
	}

	bs_recovery_scan_continue(bctx);
}

static void
bs_recovery_scan_retry_submit(struct bs_recovery_batched_ctx *bctx)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	uint32_t page_num, page_index;
	uint64_t lba;

	if (!bs_recovery_scan_retry_advance(bctx)) {
		bs_recovery_scan_continue(bctx);
		return;
	}

	page_num = bctx->scan_slots[bctx->scan_retry_slot].start_page +
		   bctx->scan_retry_page_offset;
	page_index = bctx->scan_retry_slot * bctx->scan_pages_per_io +
		     bctx->scan_retry_page_offset;
	lba = bs_md_page_to_lba(ctx->bs, page_num);
	bs_sequence_read_dev(ctx->seq, bs_load_md_page_at(bctx->scan_pages, ctx, page_index), lba,
			     bs_byte_to_lba(ctx->bs, ctx->super->md_page_size),
			     bs_recovery_scan_retry_cpl, bctx);
}

static void
bs_recovery_scan_retry_start(struct bs_recovery_batched_ctx *bctx)
{
	uint32_t i, pages;

	pages = 0;
	for (i = 0; i < bctx->scan_io_count; i++) {
		pages += bctx->scan_slots[i].page_count;
	}

	SPDK_NOTICELOG("Batched blobstore recovery scan chunk read failed; retrying %" PRIu32
		       " pages with single-page reads\n", pages);
	bctx->scan_retry_slot = 0;
	bctx->scan_retry_page_offset = 0;
	bs_recovery_scan_retry_submit(bctx);
}

static void
bs_recovery_scan_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct bs_recovery_batched_ctx *bctx = cb_arg;
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	struct spdk_blob_md_page *page;
	uint32_t i, j, page_num, page_index;

	if (bserrno != 0) {
		/* Retry the whole failed batch: the batch API does not identify which
		 * chunks failed. Do not inspect any of its buffers before successful reads.
		 */
		bs_recovery_scan_retry_start(bctx);
		return;
	}

	for (i = 0; i < bctx->scan_io_count; i++) {
		for (j = 0; j < bctx->scan_slots[i].page_count; j++) {
			page_num = bctx->scan_slots[i].start_page + j;
			page_index = i * bctx->scan_pages_per_io + j;
			page = bs_load_md_page_at(bctx->scan_pages, ctx, page_index);
			if (!bs_recovery_scan_record_root(bctx, page, page_num)) {
				return;
			}
		}
	}

	bs_recovery_scan_continue(bctx);
}

static void
bs_recovery_scan_submit(struct bs_recovery_batched_ctx *bctx)
{
	struct spdk_bs_load_ctx *ctx = bctx->load_ctx;
	spdk_bs_batch_t *batch;
	uint32_t i, page_count, page_index;
	uint64_t lba, byte_count;

	/* The super block defines metadata as the contiguous range
	 * [md_start, md_start + md_len). Phase 1 can read larger ranges and
	 * validate individual metadata pages in memory.
	 */
	bctx->scan_io_count = 0;
	batch = bs_sequence_to_batch(ctx->seq, bs_recovery_scan_cpl, bctx);
	for (i = 0; i < bctx->scan_qd && bctx->next_scan_page < ctx->super->md_len; i++) {
		page_count = spdk_min(bctx->scan_pages_per_io,
				      ctx->super->md_len - bctx->next_scan_page);
		bctx->scan_slots[i].start_page = bctx->next_scan_page;
		bctx->scan_slots[i].page_count = page_count;
		page_index = i * bctx->scan_pages_per_io;
		lba = bs_md_page_to_lba(ctx->bs, bctx->next_scan_page);
		byte_count = (uint64_t)page_count * ctx->super->md_page_size;
		bs_batch_read_dev(batch, bs_load_md_page_at(bctx->scan_pages, ctx, page_index), lba,
				  bs_byte_to_lba(ctx->bs, byte_count));
		bctx->next_scan_page += page_count;
		bctx->scan_io_count++;
	}
	assert(bctx->scan_io_count > 0);
	bs_batch_close(batch);
}

static void
bs_load_replay_md_batched(struct spdk_bs_load_ctx *ctx)
{
	struct bs_recovery_batched_ctx *bctx;

	/* Dirty recovery fast path:
	 * 1. Batch scan the metadata region to discover root pages.
	 * 2. Replay root chains with bounded concurrency, keeping pages local.
	 * 3. Serially commit parsed chains and reuse the existing used-mask write path.
	 * Allocation failures fall back to serial recovery; unreadable or invalid
	 * referenced metadata fails the load without writing masks.
	 */
	bctx = calloc(1, sizeof(*bctx));
	if (bctx == NULL) {
		bs_load_replay_md(ctx);
		return;
	}

	bctx->load_ctx = ctx;
	/* bs_recover() selects this path only when batched recovery is enabled. */
	assert(ctx->recovery_qd > 1);
	if (ctx->super->md_len == 0) {
		bs_recovery_batched_free(bctx);
		bs_load_replay_md(ctx);
		return;
	}

	bctx->scan_pages_per_io = spdk_min((uint32_t)BS_RECOVERY_SCAN_CHUNK_PAGES,
					   ctx->super->md_len);
	bctx->scan_qd = bs_recovery_qd(ctx->recovery_qd,
				       spdk_divide_round_up(ctx->super->md_len,
						       bctx->scan_pages_per_io));

	if (!bs_recovery_pages_size_valid((uint64_t)bctx->scan_qd * bctx->scan_pages_per_io,
					  ctx->super->md_page_size)) {
		bs_recovery_batched_free(bctx);
		bs_load_replay_md(ctx);
		return;
	}
	bctx->scan_pages = spdk_zmalloc((uint64_t)bctx->scan_qd * bctx->scan_pages_per_io *
					ctx->super->md_page_size, 0, NULL, SPDK_ENV_NUMA_ID_ANY,
					SPDK_MALLOC_DMA);
	bctx->scan_slots = calloc(bctx->scan_qd, sizeof(*bctx->scan_slots));
	if (bctx->scan_pages == NULL || bctx->scan_slots == NULL) {
		bs_recovery_batched_free(bctx);
		bs_load_replay_md(ctx);
		return;
	}
	bctx->page_summaries = calloc(ctx->super->md_len, sizeof(*bctx->page_summaries));
	if (bctx->page_summaries == NULL) {
		SPDK_NOTICELOG("Batched blobstore recovery summary replay disabled: "
			       "failed to allocate page summaries\n");
	}

	SPDK_NOTICELOG("Starting batched blobstore recovery: md_len=%" PRIu32
		       " recovery_qd=%" PRIu32 " scan_qd=%" PRIu32
		       " scan_pages_per_io=%" PRIu32 "\n",
		       ctx->super->md_len, ctx->recovery_qd, bctx->scan_qd,
		       bctx->scan_pages_per_io);
	bs_recovery_scan_submit(bctx);
}

static void
bs_recover(struct spdk_bs_load_ctx *ctx)
{
	int		rc;

	SPDK_NOTICELOG("Performing recovery on blobstore: clean=%" PRIu32
		       " used_blobid_mask_len=%" PRIu32 " force_recover=%d recovery_qd=%" PRIu32 "\n",
		       ctx->super->clean, ctx->super->used_blobid_mask_len,
		       ctx->force_recover, ctx->recovery_qd);
	rc = spdk_bit_array_resize(&ctx->bs->used_md_pages, ctx->super->md_len);
	if (rc < 0) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}

	rc = spdk_bit_array_resize(&ctx->bs->used_blobids, ctx->super->md_len);
	if (rc < 0) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}

	rc = spdk_bit_array_resize(&ctx->used_clusters, ctx->bs->total_clusters);
	if (rc < 0) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}

	rc = spdk_bit_array_resize(&ctx->bs->open_blobids, ctx->super->md_len);
	if (rc < 0) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}

	ctx->bs->num_free_clusters = ctx->bs->total_clusters;
	if (ctx->recovery_qd > 1) {
		bs_load_replay_md_batched(ctx);
	} else {
		bs_load_replay_md(ctx);
	}
}

static int
bs_parse_super(struct spdk_bs_load_ctx *ctx)
{
	int rc;

	bs_super_set_defaults_if_unset(ctx->super);

	if (ctx->super->size == 0) {
		ctx->super->size = ctx->bs->dev->blockcnt * ctx->bs->dev->blocklen;
	}

	ctx->bs->clean = 1;
	ctx->bs->cluster_sz = ctx->super->cluster_size;
	ctx->bs->total_clusters = ctx->super->size / ctx->super->cluster_size;
	ctx->bs->io_unit_size = ctx->super->io_unit_size;
	ctx->bs->md_page_size = ctx->super->md_page_size;
	bs_init_per_cluster_fields(ctx->bs);
	rc = spdk_bit_array_resize(&ctx->used_clusters, ctx->bs->total_clusters);
	if (rc < 0) {
		return -ENOMEM;
	}
	ctx->bs->md_start = ctx->super->md_start;
	ctx->bs->md_len = ctx->super->md_len;
	ctx->bs->max_used_cluster_mask_len = bs_super_max_used_cluster_mask_len(ctx->super);
	rc = spdk_bit_array_resize(&ctx->bs->open_blobids, ctx->bs->md_len);
	if (rc < 0) {
		return -ENOMEM;
	}

	ctx->bs->total_data_clusters = ctx->bs->total_clusters - spdk_divide_round_up(
					       ctx->bs->md_start + ctx->bs->md_len, ctx->bs->pages_per_cluster);
	ctx->bs->super_blob = ctx->super->super_blob;
	memcpy(&ctx->bs->bstype, &ctx->super->bstype, sizeof(ctx->super->bstype));

	return 0;
}

static void
bs_load_super_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	int rc;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}

	rc = bs_super_validate(ctx->super, ctx->bs);
	if (rc != 0) {
		bs_load_ctx_fail(ctx, rc);
		return;
	}

	rc = bs_parse_super(ctx);
	if (rc < 0) {
		bs_load_ctx_fail(ctx, rc);
		return;
	}

	if (ctx->super->used_blobid_mask_len == 0 || ctx->super->clean == 0 || ctx->force_recover) {
		bs_recover(ctx);
	} else {
		bs_load_read_used_pages(ctx);
	}
}

static inline int
bs_opts_copy(struct spdk_bs_opts *src, struct spdk_bs_opts *dst)
{

	if (!src->opts_size) {
		SPDK_ERRLOG("opts_size should not be zero value\n");
		return -1;
	}

#define FIELD_OK(field) \
        offsetof(struct spdk_bs_opts, field) + sizeof(src->field) <= src->opts_size

#define SET_FIELD(field) \
        if (FIELD_OK(field)) { \
                dst->field = src->field; \
        } \

	SET_FIELD(cluster_sz);
	SET_FIELD(num_md_pages);
	SET_FIELD(max_md_ops);
	SET_FIELD(max_channel_ops);
	SET_FIELD(clear_method);

	if (FIELD_OK(bstype)) {
		memcpy(&dst->bstype, &src->bstype, sizeof(dst->bstype));
	}
	SET_FIELD(md_page_size);
	SET_FIELD(iter_cb_fn);
	SET_FIELD(iter_cb_arg);
	SET_FIELD(force_recover);
	SET_FIELD(esnap_bs_dev_create);
	SET_FIELD(esnap_ctx);
	SET_FIELD(zero_on_alloc);
	SET_FIELD(max_growable_clusters);
	SET_FIELD(md_size);
	SET_FIELD(recovery_qd);

	dst->opts_size = src->opts_size;

	/* You should not remove this statement, but need to update the assert statement
	 * if you add a new field, and also add a corresponding SET_FIELD statement */
	SPDK_STATIC_ASSERT(sizeof(struct spdk_bs_opts) == 116, "Incorrect size");

#undef FIELD_OK
#undef SET_FIELD

	return 0;
}

void
spdk_bs_load(struct spdk_bs_dev *dev, struct spdk_bs_opts *o,
	     spdk_bs_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_blob_store	*bs;
	struct spdk_bs_cpl	cpl;
	struct spdk_bs_load_ctx *ctx;
	struct spdk_bs_opts	opts = {};
	int err;

	SPDK_DEBUGLOG(blob, "Loading blobstore from dev %p\n", dev);

	if ((dev->phys_blocklen % dev->blocklen) != 0) {
		SPDK_DEBUGLOG(blob, "unsupported dev block length of %d\n", dev->blocklen);
		dev->destroy(dev);
		cb_fn(cb_arg, NULL, -EINVAL);
		return;
	}

	spdk_bs_opts_init(&opts, sizeof(opts));
	if (o) {
		if (bs_opts_copy(o, &opts)) {
			dev->destroy(dev);
			cb_fn(cb_arg, NULL, -EINVAL);
			return;
		}
	}

	if (opts.max_md_ops == 0 || opts.max_channel_ops == 0) {
		dev->destroy(dev);
		cb_fn(cb_arg, NULL, -EINVAL);
		return;
	}

	err = bs_alloc(dev, &opts, &bs, &ctx);
	if (err) {
		dev->destroy(dev);
		cb_fn(cb_arg, NULL, err);
		return;
	}

	cpl.type = SPDK_BS_CPL_TYPE_BS_HANDLE;
	cpl.u.bs_handle.cb_fn = cb_fn;
	cpl.u.bs_handle.cb_arg = cb_arg;
	cpl.u.bs_handle.bs = bs;

	ctx->seq = bs_sequence_start_bs(bs->md_channel, &cpl);
	if (!ctx->seq) {
		spdk_free(ctx->super);
		free(ctx);
		bs_free(bs);
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	/* Read the super block */
	bs_sequence_read_dev(ctx->seq, ctx->super, bs_page_to_lba(bs, 0),
			     bs_byte_to_lba(bs, sizeof(*ctx->super)),
			     bs_load_super_cpl, ctx);
}

/* END spdk_bs_load */

/* START spdk_bs_dump */

static void
bs_dump_finish(spdk_bs_sequence_t *seq, struct spdk_bs_load_ctx *ctx, int bserrno)
{
	spdk_free(ctx->super);

	/*
	 * We need to defer calling bs_call_cpl() until after
	 * dev destruction, so tuck these away for later use.
	 */
	ctx->bs->unload_err = bserrno;
	memcpy(&ctx->bs->unload_cpl, &seq->cpl, sizeof(struct spdk_bs_cpl));
	seq->cpl.type = SPDK_BS_CPL_TYPE_NONE;

	bs_sequence_finish(seq, 0);
	bs_free(ctx->bs);
	free(ctx);
}

static void
bs_dump_print_xattr(struct spdk_bs_load_ctx *ctx, struct spdk_blob_md_descriptor *desc)
{
	struct spdk_blob_md_descriptor_xattr *desc_xattr;
	uint32_t i;
	const char *type;

	desc_xattr = (struct spdk_blob_md_descriptor_xattr *)desc;

	if (desc_xattr->length !=
	    sizeof(desc_xattr->name_length) + sizeof(desc_xattr->value_length) +
	    desc_xattr->name_length + desc_xattr->value_length) {
	}

	memcpy(ctx->xattr_name, desc_xattr->name, desc_xattr->name_length);
	ctx->xattr_name[desc_xattr->name_length] = '\0';
	if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_XATTR) {
		type = "XATTR";
	} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_XATTR_INTERNAL) {
		type = "XATTR_INTERNAL";
	} else {
		assert(false);
		type = "XATTR_?";
	}
	fprintf(ctx->fp, "%s: name = \"%s\"\n", type, ctx->xattr_name);
	fprintf(ctx->fp, "       value = \"");
	ctx->print_xattr_fn(ctx->fp, ctx->super->bstype.bstype, ctx->xattr_name,
			    (void *)((uintptr_t)desc_xattr->name + desc_xattr->name_length),
			    desc_xattr->value_length);
	fprintf(ctx->fp, "\"\n");
	for (i = 0; i < desc_xattr->value_length; i++) {
		if (i % 16 == 0) {
			fprintf(ctx->fp, "               ");
		}
		fprintf(ctx->fp, "%02" PRIx8 " ", *((uint8_t *)desc_xattr->name + desc_xattr->name_length + i));
		if ((i + 1) % 16 == 0) {
			fprintf(ctx->fp, "\n");
		}
	}
	if (i % 16 != 0) {
		fprintf(ctx->fp, "\n");
	}
}

struct type_flag_desc {
	uint64_t mask;
	uint64_t val;
	const char *name;
};

static void
bs_dump_print_type_bits(struct spdk_bs_load_ctx *ctx, uint64_t flags,
			struct type_flag_desc *desc, size_t numflags)
{
	uint64_t covered = 0;
	size_t i;

	for (i = 0; i < numflags; i++) {
		if ((desc[i].mask & flags) != desc[i].val) {
			continue;
		}
		fprintf(ctx->fp, "\t\t 0x%016" PRIx64 " %s", desc[i].val, desc[i].name);
		if (desc[i].mask != desc[i].val) {
			fprintf(ctx->fp, " (mask 0x%" PRIx64 " value 0x%" PRIx64 ")",
				desc[i].mask, desc[i].val);
		}
		fprintf(ctx->fp, "\n");
		covered |= desc[i].mask;
	}
	if ((flags & ~covered) != 0) {
		fprintf(ctx->fp, "\t\t 0x%016" PRIx64 " Unknown\n", flags & ~covered);
	}
}

static void
bs_dump_print_type_flags(struct spdk_bs_load_ctx *ctx, struct spdk_blob_md_descriptor *desc)
{
	struct spdk_blob_md_descriptor_flags *type_desc;
#define ADD_FLAG(f) { f, f, #f }
#define ADD_MASK_VAL(m, v) { m, v, #v }
	static struct type_flag_desc invalid[] = {
		ADD_FLAG(SPDK_BLOB_THIN_PROV),
		ADD_FLAG(SPDK_BLOB_INTERNAL_XATTR),
		ADD_FLAG(SPDK_BLOB_EXTENT_TABLE),
	};
	static struct type_flag_desc data_ro[] = {
		ADD_FLAG(SPDK_BLOB_READ_ONLY),
	};
	static struct type_flag_desc md_ro[] = {
		ADD_MASK_VAL(SPDK_BLOB_MD_RO_FLAGS_MASK, BLOB_CLEAR_WITH_DEFAULT),
		ADD_MASK_VAL(SPDK_BLOB_MD_RO_FLAGS_MASK, BLOB_CLEAR_WITH_NONE),
		ADD_MASK_VAL(SPDK_BLOB_MD_RO_FLAGS_MASK, BLOB_CLEAR_WITH_UNMAP),
		ADD_MASK_VAL(SPDK_BLOB_MD_RO_FLAGS_MASK, BLOB_CLEAR_WITH_WRITE_ZEROES),
	};
#undef ADD_FLAG
#undef ADD_MASK_VAL

	type_desc = (struct spdk_blob_md_descriptor_flags *)desc;
	fprintf(ctx->fp, "Flags:\n");
	fprintf(ctx->fp, "\tinvalid: 0x%016" PRIx64 "\n", type_desc->invalid_flags);
	bs_dump_print_type_bits(ctx, type_desc->invalid_flags, invalid,
				SPDK_COUNTOF(invalid));
	fprintf(ctx->fp, "\tdata_ro: 0x%016" PRIx64 "\n", type_desc->data_ro_flags);
	bs_dump_print_type_bits(ctx, type_desc->data_ro_flags, data_ro,
				SPDK_COUNTOF(data_ro));
	fprintf(ctx->fp, "\t  md_ro: 0x%016" PRIx64 "\n", type_desc->md_ro_flags);
	bs_dump_print_type_bits(ctx, type_desc->md_ro_flags, md_ro,
				SPDK_COUNTOF(md_ro));
}

static void
bs_dump_print_extent_table(struct spdk_bs_load_ctx *ctx, struct spdk_blob_md_descriptor *desc)
{
	struct spdk_blob_md_descriptor_extent_table *et_desc;
	uint64_t num_extent_pages;
	uint32_t et_idx;

	et_desc = (struct spdk_blob_md_descriptor_extent_table *)desc;
	num_extent_pages = (et_desc->length - sizeof(et_desc->num_clusters)) /
			   sizeof(et_desc->extent_page[0]);

	fprintf(ctx->fp, "Extent table:\n");
	for (et_idx = 0; et_idx < num_extent_pages; et_idx++) {
		if (et_desc->extent_page[et_idx].page_idx == 0) {
			/* Zeroes represent unallocated extent pages. */
			continue;
		}
		fprintf(ctx->fp, "\tExtent page: %5" PRIu32 " length %3" PRIu32
			" at LBA %" PRIu64 "\n", et_desc->extent_page[et_idx].page_idx,
			et_desc->extent_page[et_idx].num_pages,
			bs_md_page_to_lba(ctx->bs, et_desc->extent_page[et_idx].page_idx));
	}
}

static void
bs_dump_print_md_page(struct spdk_bs_load_ctx *ctx)
{
	uint32_t page_idx = ctx->cur_page;
	struct spdk_blob_md_page *page = ctx->page;
	struct spdk_blob_md_descriptor *desc;
	size_t cur_desc = 0;
	uint32_t crc;

	fprintf(ctx->fp, "=========\n");
	fprintf(ctx->fp, "Metadata Page Index: %" PRIu32 " (0x%" PRIx32 ")\n", page_idx, page_idx);
	fprintf(ctx->fp, "Start LBA: %" PRIu64 "\n", bs_md_page_to_lba(ctx->bs, page_idx));
	fprintf(ctx->fp, "Blob ID: 0x%" PRIx64 "\n", page->id);
	fprintf(ctx->fp, "Sequence: %" PRIu32 "\n", page->sequence_num);
	if (page->next == SPDK_INVALID_MD_PAGE) {
		fprintf(ctx->fp, "Next: None\n");
	} else {
		fprintf(ctx->fp, "Next: %" PRIu32 "\n", page->next);
	}
	fprintf(ctx->fp, "In used bit array%s:", ctx->super->clean ? "" : " (not clean: dubious)");
	if (spdk_bit_array_get(ctx->bs->used_md_pages, page_idx)) {
		fprintf(ctx->fp, " md");
	}
	if (spdk_bit_array_get(ctx->bs->used_blobids, page_idx)) {
		fprintf(ctx->fp, " blob");
	}
	fprintf(ctx->fp, "\n");

	crc = blob_md_page_calc_crc(page);
	fprintf(ctx->fp, "CRC: 0x%" PRIx32 " (%s)\n", page->crc, crc == page->crc ? "OK" : "Mismatch");

	desc = (struct spdk_blob_md_descriptor *)page->descriptors;
	while (cur_desc < sizeof(page->descriptors)) {
		if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_PADDING) {
			if (desc->length == 0) {
				/* If padding and length are 0, this terminates the page */
				break;
			}
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_EXTENT_RLE) {
			struct spdk_blob_md_descriptor_extent_rle	*desc_extent_rle;
			unsigned int				i;

			desc_extent_rle = (struct spdk_blob_md_descriptor_extent_rle *)desc;

			for (i = 0; i < desc_extent_rle->length / sizeof(desc_extent_rle->extents[0]); i++) {
				if (desc_extent_rle->extents[i].cluster_idx != 0) {
					fprintf(ctx->fp, "Allocated Extent - Start: %" PRIu32,
						desc_extent_rle->extents[i].cluster_idx);
				} else {
					fprintf(ctx->fp, "Unallocated Extent - ");
				}
				fprintf(ctx->fp, " Length: %" PRIu32, desc_extent_rle->extents[i].length);
				fprintf(ctx->fp, "\n");
			}
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_EXTENT_PAGE) {
			struct spdk_blob_md_descriptor_extent_page	*desc_extent;
			unsigned int					i;

			desc_extent = (struct spdk_blob_md_descriptor_extent_page *)desc;

			for (i = 0;
			     i < (desc_extent->length - sizeof(desc_extent->start_cluster_idx)) / sizeof(
				     desc_extent->cluster_idx[0]); i++) {
				if (desc_extent->cluster_idx[i] != 0) {
					fprintf(ctx->fp, "Allocated Extent - Start: %" PRIu32,
						desc_extent->cluster_idx[i]);
				} else {
					fprintf(ctx->fp, "Unallocated Extent");
				}
				fprintf(ctx->fp, "\n");
			}
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_XATTR) {
			bs_dump_print_xattr(ctx, desc);
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_XATTR_INTERNAL) {
			bs_dump_print_xattr(ctx, desc);
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_FLAGS) {
			bs_dump_print_type_flags(ctx, desc);
		} else if (desc->type == SPDK_MD_DESCRIPTOR_TYPE_EXTENT_TABLE) {
			bs_dump_print_extent_table(ctx, desc);
		} else {
			/* Error */
			fprintf(ctx->fp, "Unknown descriptor type %" PRIu8 "\n", desc->type);
		}
		/* Advance to the next descriptor */
		cur_desc += sizeof(*desc) + desc->length;
		if (cur_desc + sizeof(*desc) > sizeof(page->descriptors)) {
			break;
		}
		desc = (struct spdk_blob_md_descriptor *)((uintptr_t)page->descriptors + cur_desc);
	}
}

static void
bs_dump_read_md_page_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		bs_dump_finish(seq, ctx, bserrno);
		return;
	}

	if (ctx->page->id != 0) {
		bs_dump_print_md_page(ctx);
	}

	ctx->cur_page++;

	if (ctx->cur_page < ctx->super->md_len) {
		bs_dump_read_md_page(seq, ctx);
	} else {
		spdk_free(ctx->page);
		bs_dump_finish(seq, ctx, 0);
	}
}

static void
bs_dump_read_md_page(spdk_bs_sequence_t *seq, void *cb_arg)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	uint64_t lba;

	assert(ctx->cur_page < ctx->super->md_len);
	lba = bs_page_to_lba(ctx->bs, ctx->super->md_start + ctx->cur_page);
	bs_sequence_read_dev(seq, ctx->page, lba,
			     bs_byte_to_lba(ctx->bs, ctx->super->md_page_size),
			     bs_dump_read_md_page_cpl, ctx);
}

static void
bs_dump_super_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	int rc;

	if (bserrno != 0) {
		bs_dump_finish(seq, ctx, bserrno);
		return;
	}

	fprintf(ctx->fp, "Signature: \"%.8s\" ", ctx->super->signature);
	if (memcmp(ctx->super->signature, SPDK_BS_SUPER_BLOCK_SIG,
		   sizeof(ctx->super->signature)) != 0) {
		fprintf(ctx->fp, "(Mismatch)\n");
		bs_dump_finish(seq, ctx, -EILSEQ);
		return;
	} else {
		fprintf(ctx->fp, "(OK)\n");
	}
	fprintf(ctx->fp, "Version: %" PRIu32 "\n", ctx->super->version);
	fprintf(ctx->fp, "CRC: 0x%x (%s)\n", ctx->super->crc,
		(ctx->super->crc == blob_md_page_calc_crc(ctx->super)) ? "OK" : "Mismatch");
	fprintf(ctx->fp, "Blobstore Type: %.*s\n", SPDK_BLOBSTORE_TYPE_LENGTH, ctx->super->bstype.bstype);
	fprintf(ctx->fp, "Cluster Size: %" PRIu32 "\n", ctx->super->cluster_size);
	fprintf(ctx->fp, "Super Blob ID: ");
	if (ctx->super->super_blob == SPDK_BLOBID_INVALID) {
		fprintf(ctx->fp, "(None)\n");
	} else {
		fprintf(ctx->fp, "0x%" PRIx64 "\n", ctx->super->super_blob);
	}
	fprintf(ctx->fp, "Clean: %" PRIu32 "\n", ctx->super->clean);
	fprintf(ctx->fp, "Used Metadata Page Mask Start: %" PRIu32 "\n", ctx->super->used_page_mask_start);
	fprintf(ctx->fp, "Used Metadata Page Mask Length: %" PRIu32 "\n", ctx->super->used_page_mask_len);
	fprintf(ctx->fp, "Used Cluster Mask Start: %" PRIu32 "\n", ctx->super->used_cluster_mask_start);
	fprintf(ctx->fp, "Used Cluster Mask Length: %" PRIu32 "\n", ctx->super->used_cluster_mask_len);
	fprintf(ctx->fp, "Used Blob ID Mask Start: %" PRIu32 "\n", ctx->super->used_blobid_mask_start);
	fprintf(ctx->fp, "Used Blob ID Mask Length: %" PRIu32 "\n", ctx->super->used_blobid_mask_len);
	fprintf(ctx->fp, "Metadata Start: %" PRIu32 "\n", ctx->super->md_start);
	fprintf(ctx->fp, "Metadata Length: %" PRIu32 "\n", ctx->super->md_len);

	/* bs_parse_super() divides by and allocates from these fields */
	rc = bs_super_check_layout(ctx->super, ctx->bs->dev);
	if (rc != 0) {
		/* No bit pool owns the used-cluster array yet (bs_load_complete()) */
		spdk_bit_array_free(&ctx->used_clusters);
		bs_dump_finish(seq, ctx, rc);
		return;
	}

	ctx->cur_page = 0;
	ctx->page = spdk_zmalloc(ctx->super->md_page_size, 0,
				 NULL, SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->page) {
		bs_dump_finish(seq, ctx, -ENOMEM);
		return;
	}

	rc = bs_parse_super(ctx);
	if (rc < 0) {
		bs_load_ctx_fail(ctx, rc);
		return;
	}

	bs_load_read_used_pages(ctx);
}

void
spdk_bs_dump(struct spdk_bs_dev *dev, FILE *fp, spdk_bs_dump_print_xattr print_xattr_fn,
	     spdk_bs_op_complete cb_fn, void *cb_arg)
{
	struct spdk_blob_store	*bs;
	struct spdk_bs_cpl	cpl;
	struct spdk_bs_load_ctx *ctx;
	struct spdk_bs_opts	opts = {};
	int err;

	SPDK_DEBUGLOG(blob, "Dumping blobstore from dev %p\n", dev);

	spdk_bs_opts_init(&opts, sizeof(opts));

	err = bs_alloc(dev, &opts, &bs, &ctx);
	if (err) {
		dev->destroy(dev);
		cb_fn(cb_arg, err);
		return;
	}

	ctx->dumping = true;
	ctx->fp = fp;
	ctx->print_xattr_fn = print_xattr_fn;

	cpl.type = SPDK_BS_CPL_TYPE_BS_BASIC;
	cpl.u.bs_basic.cb_fn = cb_fn;
	cpl.u.bs_basic.cb_arg = cb_arg;

	ctx->seq = bs_sequence_start_bs(bs->md_channel, &cpl);
	if (!ctx->seq) {
		spdk_free(ctx->super);
		free(ctx);
		bs_free(bs);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	/* Read the super block */
	bs_sequence_read_dev(ctx->seq, ctx->super, bs_page_to_lba(bs, 0),
			     bs_byte_to_lba(bs, sizeof(*ctx->super)),
			     bs_dump_super_cpl, ctx);
}

/* END spdk_bs_dump */

/* START spdk_bs_init */

static void
bs_init_persist_super_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;

	ctx->bs->used_clusters = spdk_bit_pool_create_from_array(ctx->used_clusters);
	spdk_free(ctx->super);
	free(ctx);

	bs_sequence_finish(seq, bserrno);
}

static void
bs_init_trim_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;

	/* Write super block */
	bs_sequence_write_dev(seq, ctx->super, bs_page_to_lba(ctx->bs, 0),
			      bs_byte_to_lba(ctx->bs, sizeof(*ctx->super)),
			      bs_init_persist_super_cpl, ctx);
}

/* The md pages of a mask of `bits` bits, as spdk_bs_init() lays out the three masks. */
static uint64_t
bs_md_mask_pages(uint64_t bits, uint32_t md_page_size)
{
	return spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) + spdk_divide_round_up(bits, 8),
				    md_page_size);
}

/*
 * The md pages spdk_bs_init() lays out for md_len md pages (md_start + md_len): the super
 * block, the used-page mask, the room for the used-cluster mask (for the larger of md_len,
 * the clusters at creation and the reserve), the used-blobid mask and the md pages.
 */
static uint64_t
bs_md_area_pages(uint64_t md_len, uint64_t total_clusters, uint64_t reserve_clusters,
		 uint32_t md_page_size)
{
	uint64_t len_mask = bs_md_mask_pages(md_len, md_page_size);
	uint64_t room;

	room = spdk_max(spdk_max(len_mask, bs_md_mask_pages(total_clusters, md_page_size)),
			bs_md_mask_pages(reserve_clusters, md_page_size));

	return 1 + len_mask + room + len_mask + md_len;
}

/*
 * The md_len of an md region of md_clusters clusters (spdk_bs_opts.md_size): the largest md_len
 * whose md area fits in the region, if that area also ends in the region's last cluster. Every
 * load and grow counts the md clusters as ceil((md_start + md_len) / pages_per_cluster), from
 * the super block, so they all find data at cluster md_clusters. The area is also kept within
 * UINT32_MAX pages: md_start and md_len are 32-bit in the super block, and their sum is taken
 * in 32 bits in places (stock SPDK's dirty load, bs_dump_read_md_page()). Since the area is
 * larger than md_len, md_len stays below UINT32_MAX, the num_md_pages default.
 * The caller makes sure that md_clusters is at most the device's clusters, so
 * md_clusters * pages_per_cluster does not overflow. Returns -EINVAL if there is no md_len.
 */
static int
bs_md_len_for_md_clusters(uint64_t md_clusters, uint64_t pages_per_cluster, uint32_t md_page_size,
			  uint64_t total_clusters, uint64_t reserve_clusters, uint32_t *md_len)
{
	uint64_t limit, lo, hi, mid, area;

	limit = spdk_min(md_clusters * pages_per_cluster, UINT32_MAX);
	/* The area grows with md_len: the largest md_len in [0, limit] whose area fits */
	lo = 0;
	hi = limit;
	while (lo < hi) {
		mid = lo + (hi - lo + 1) / 2;
		if (bs_md_area_pages(mid, total_clusters, reserve_clusters, md_page_size) <= limit) {
			lo = mid;
		} else {
			hi = mid - 1;
		}
	}

	/* Not even one md page fits */
	if (lo == 0) {
		return -EINVAL;
	}
	/* The area ends before the region's last cluster, so data would start before md_size: one
	 * md page more would cross the region's end, as the masks grow by a page at once (possible
	 * with fewer than 4 md pages per cluster, and at the UINT32_MAX bound) */
	area = bs_md_area_pages(lo, total_clusters, reserve_clusters, md_page_size);
	if (spdk_divide_round_up(area, pages_per_cluster) != md_clusters) {
		return -EINVAL;
	}

	*md_len = lo;
	return 0;
}

void
spdk_bs_init(struct spdk_bs_dev *dev, struct spdk_bs_opts *o,
	     spdk_bs_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_bs_load_ctx *ctx;
	struct spdk_blob_store	*bs;
	struct spdk_bs_cpl	cpl;
	spdk_bs_sequence_t	*seq;
	spdk_bs_batch_t		*batch;
	uint64_t		num_md_lba;
	uint64_t		num_md_pages;
	uint64_t		num_md_clusters;
	uint64_t		max_used_cluster_mask_len;
	uint64_t		reserved_mask_len;
	uint64_t		md_clusters;
	uint32_t		i;
	struct spdk_bs_opts	opts = {};
	int			rc;
	uint64_t		lba, lba_count;

	SPDK_DEBUGLOG(blob, "Initializing blobstore on dev %p\n", dev);
	if ((dev->phys_blocklen % dev->blocklen) != 0) {
		SPDK_ERRLOG("unsupported dev block length of %d\n",
			    dev->blocklen);
		dev->destroy(dev);
		cb_fn(cb_arg, NULL, -EINVAL);
		return;
	}

	spdk_bs_opts_init(&opts, sizeof(opts));
	if (o) {
		if (bs_opts_copy(o, &opts)) {
			dev->destroy(dev);
			cb_fn(cb_arg, NULL, -EINVAL);
			return;
		}
	}

	if (bs_opts_verify(&opts) != 0) {
		dev->destroy(dev);
		cb_fn(cb_arg, NULL, -EINVAL);
		return;
	}

	rc = bs_alloc(dev, &opts, &bs, &ctx);
	if (rc) {
		dev->destroy(dev);
		cb_fn(cb_arg, NULL, rc);
		return;
	}

	if (opts.md_size != 0) {
		/* As many md pages as fit in md_size, with data right after it */
		md_clusters = opts.md_size / bs->cluster_sz;
		if (md_clusters > bs->total_clusters) {
			SPDK_ERRLOG("md_size %" PRIu64 " is more than the device's %" PRIu64
				    " clusters\n", opts.md_size, bs->total_clusters);
			rc = -EINVAL;
		} else {
			rc = bs_md_len_for_md_clusters(md_clusters, bs->pages_per_cluster,
						       bs->md_page_size, bs->total_clusters,
						       opts.max_growable_clusters, &bs->md_len);
			if (rc != 0) {
				SPDK_ERRLOG("md_size %" PRIu64 " cannot hold the super block, the "
					    "masks and at least one metadata page ending in its "
					    "last cluster\n", opts.md_size);
			}
		}
		if (rc != 0) {
			spdk_free(ctx->super);
			spdk_bit_array_free(&ctx->used_clusters);
			free(ctx);
			bs_free(bs);
			cb_fn(cb_arg, NULL, rc);
			return;
		}
	} else if (opts.num_md_pages == SPDK_BLOB_OPTS_NUM_MD_PAGES) {
		/* By default, allocate 1 page per cluster.
		 * Technically, this over-allocates metadata
		 * because more metadata will reduce the number
		 * of usable clusters. This can be addressed with
		 * more complex math in the future.
		 */
		bs->md_len = bs->total_clusters;
	} else {
		bs->md_len = opts.num_md_pages;
	}
	rc = spdk_bit_array_resize(&bs->used_md_pages, bs->md_len);
	if (rc < 0) {
		spdk_free(ctx->super);
		free(ctx);
		bs_free(bs);
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	rc = spdk_bit_array_resize(&bs->used_blobids, bs->md_len);
	if (rc < 0) {
		spdk_free(ctx->super);
		free(ctx);
		bs_free(bs);
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	rc = spdk_bit_array_resize(&bs->open_blobids, bs->md_len);
	if (rc < 0) {
		spdk_free(ctx->super);
		free(ctx);
		bs_free(bs);
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	memcpy(ctx->super->signature, SPDK_BS_SUPER_BLOCK_SIG,
	       sizeof(ctx->super->signature));
	ctx->super->version = SPDK_BS_VERSION;
	ctx->super->length = sizeof(*ctx->super);
	ctx->super->super_blob = bs->super_blob;
	ctx->super->clean = 0;
	ctx->super->cluster_size = bs->cluster_sz;
	ctx->super->io_unit_size = bs->io_unit_size;
	ctx->super->md_page_size = bs->md_page_size;
	memcpy(&ctx->super->bstype, &bs->bstype, sizeof(bs->bstype));

	/* Calculate how many pages the metadata consumes at the front
	 * of the disk.
	 */

	/* The super block uses 1 page */
	num_md_pages = 1;

	/* The used_md_pages mask requires 1 bit per metadata page, rounded
	 * up to the nearest page, plus a header.
	 */
	ctx->super->used_page_mask_start = num_md_pages;
	ctx->super->used_page_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
					 spdk_divide_round_up(bs->md_len, 8),
					 ctx->super->md_page_size);
	num_md_pages += ctx->super->used_page_mask_len;

	/* The used_clusters mask requires 1 bit per cluster, rounded
	 * up to the nearest page, plus a header.
	 */
	ctx->super->used_cluster_mask_start = num_md_pages;
	ctx->super->used_cluster_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
					    spdk_divide_round_up(bs->total_clusters, 8),
					    ctx->super->md_page_size);
	/* The blobstore might be extended, then the used_cluster bitmap will need more space.
	 * Here we calculate the max clusters we can support according to the
	 * num_md_pages (bs->md_len), the current size, and the clusters the caller asked
	 * to be able to grow to (opts.max_growable_clusters).
	 */
	max_used_cluster_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
				    spdk_divide_round_up(bs->md_len, 8),
				    ctx->super->md_page_size);
	max_used_cluster_mask_len = spdk_max(max_used_cluster_mask_len,
					     ctx->super->used_cluster_mask_len);
	reserved_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
			    spdk_divide_round_up(opts.max_growable_clusters, 8),
			    ctx->super->md_page_size);
	max_used_cluster_mask_len = spdk_max(max_used_cluster_mask_len, reserved_mask_len);
	num_md_pages += max_used_cluster_mask_len;
	bs->max_used_cluster_mask_len = max_used_cluster_mask_len;

	/* The used_blobids mask requires 1 bit per metadata page, rounded
	 * up to the nearest page, plus a header.
	 */
	ctx->super->used_blobid_mask_start = num_md_pages;
	ctx->super->used_blobid_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
					   spdk_divide_round_up(bs->md_len, 8),
					   ctx->super->md_page_size);
	num_md_pages += ctx->super->used_blobid_mask_len;

	/* The metadata region size was chosen above */
	ctx->super->md_start = bs->md_start = num_md_pages;
	ctx->super->md_len = bs->md_len;
	num_md_pages += bs->md_len;

	num_md_lba = bs_page_to_lba(bs, num_md_pages);

	ctx->super->size = dev->blockcnt * dev->blocklen;

	ctx->super->crc = blob_md_page_calc_crc(ctx->super);

	num_md_clusters = spdk_divide_round_up(num_md_pages, bs->pages_per_cluster);
	if (num_md_clusters > bs->total_clusters) {
		SPDK_ERRLOG("Blobstore metadata cannot use more clusters than is available, "
			    "please decrease number of pages reserved for metadata "
			    "or increase cluster size.\n");
		spdk_free(ctx->super);
		spdk_bit_array_free(&ctx->used_clusters);
		free(ctx);
		bs_free(bs);
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}
	if (opts.md_size != 0) {
		/* The layout above is what bs_md_len_for_md_clusters() computed */
		assert(num_md_pages == bs_md_area_pages(bs->md_len, bs->total_clusters,
							opts.max_growable_clusters,
							bs->md_page_size));
		assert(num_md_clusters * bs->cluster_sz == opts.md_size);
		/* Zero the whole region, including what the md area leaves of its last cluster, and
		 * clear the data from the first data cluster on: no write of the init crosses it. */
		num_md_lba = bs_cluster_to_lba(bs, num_md_clusters);
	}
	/* Claim all of the clusters used by the metadata */
	for (i = 0; i < num_md_clusters; i++) {
		spdk_bit_array_set(ctx->used_clusters, i);
	}

	bs->num_free_clusters -= num_md_clusters;
	bs->total_data_clusters = bs->num_free_clusters;

	cpl.type = SPDK_BS_CPL_TYPE_BS_HANDLE;
	cpl.u.bs_handle.cb_fn = cb_fn;
	cpl.u.bs_handle.cb_arg = cb_arg;
	cpl.u.bs_handle.bs = bs;

	seq = bs_sequence_start_bs(bs->md_channel, &cpl);
	if (!seq) {
		spdk_free(ctx->super);
		free(ctx);
		bs_free(bs);
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	batch = bs_sequence_to_batch(seq, bs_init_trim_cpl, ctx);

	/* Clear metadata space */
	bs_batch_write_zeroes_dev(batch, 0, num_md_lba);

	lba = num_md_lba;
	lba_count = ctx->bs->dev->blockcnt - lba;
	if (lba_count == 0) {
		/* The md region is the whole device (md_size): no data to clear */
		opts.clear_method = BS_CLEAR_WITH_NONE;
	}
	switch (opts.clear_method) {
	case BS_CLEAR_WITH_UNMAP:
		/* Trim data clusters */
		bs_batch_unmap_dev(batch, lba, lba_count);
		break;
	case BS_CLEAR_WITH_WRITE_ZEROES:
		/* Write_zeroes to data clusters */
		bs_batch_write_zeroes_dev(batch, lba, lba_count);
		break;
	case BS_CLEAR_WITH_NONE:
	default:
		break;
	}

	bs_batch_close(batch);
}

/* END spdk_bs_init */

/* START spdk_bs_destroy */

static void
bs_destroy_trim_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	struct spdk_blob_store *bs = ctx->bs;

	free(ctx);

	if (bserrno != 0) {
		bs_sequence_finish(seq, bserrno);
		return;
	}

	/*
	 * We need to defer calling bs_call_cpl() until after
	 * dev destruction, so tuck these away for later use.
	 */
	bs->unload_err = bserrno;
	memcpy(&bs->unload_cpl, &seq->cpl, sizeof(struct spdk_bs_cpl));
	seq->cpl.type = SPDK_BS_CPL_TYPE_NONE;
	bs_sequence_finish(seq, bserrno);

	bs_free(bs);
}

void
spdk_bs_destroy(struct spdk_blob_store *bs, spdk_bs_op_complete cb_fn,
		void *cb_arg)
{
	struct spdk_bs_cpl	cpl;
	spdk_bs_sequence_t	*seq;
	struct spdk_bs_load_ctx *ctx;

	SPDK_DEBUGLOG(blob, "Destroying blobstore\n");

	if (!RB_EMPTY(&bs->open_blobs)) {
		SPDK_ERRLOG("Blobstore still has open blobs\n");
		cb_fn(cb_arg, -EBUSY);
		return;
	}

	cpl.type = SPDK_BS_CPL_TYPE_BS_BASIC;
	cpl.u.bs_basic.cb_fn = cb_fn;
	cpl.u.bs_basic.cb_arg = cb_arg;

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->bs = bs;

	seq = bs_sequence_start_bs(bs->md_channel, &cpl);
	if (!seq) {
		free(ctx);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	/* Write zeroes to the super block */
	bs_sequence_write_zeroes_dev(seq,
				     bs_page_to_lba(bs, 0),
				     bs_byte_to_lba(bs, sizeof(struct spdk_bs_super_block)),
				     bs_destroy_trim_cpl, ctx);
}

/* END spdk_bs_destroy */

/* START spdk_bs_unload */

static void
bs_unload_finish(struct spdk_bs_load_ctx *ctx, int bserrno)
{
	spdk_bs_sequence_t *seq = ctx->seq;
	struct spdk_blob_store *bs = ctx->bs;

	spdk_free(ctx->super);
	free(ctx);

	/*
	 * Exception for EIO is made for hot-remove cases where the underlying
	 * block device is no longer available.
	 */
	if (bserrno != 0 && bserrno != -EIO) {
		bs_sequence_finish(seq, bserrno);
		return;
	}

	/*
	 * We need to defer calling bs_call_cpl() until after
	 * dev destruction, so tuck these away for later use.
	 */
	bs->unload_err = bserrno;
	memcpy(&bs->unload_cpl, &seq->cpl, sizeof(struct spdk_bs_cpl));
	seq->cpl.type = SPDK_BS_CPL_TYPE_NONE;
	bs_sequence_finish(seq, bserrno);

	bs_free(bs);
}

static void
bs_unload_write_super_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx	*ctx = cb_arg;

	bs_unload_finish(ctx, bserrno);
}

static void
bs_unload_write_used_clusters_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx	*ctx = cb_arg;

	spdk_free(ctx->mask);
	ctx->mask = NULL;

	if (bserrno != 0) {
		bs_unload_finish(ctx, bserrno);
		return;
	}

	ctx->super->clean = 1;

	bs_write_super(seq, ctx->bs, ctx->super, bs_unload_write_super_cpl, ctx);
}

static void
bs_unload_write_used_blobids_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx	*ctx = cb_arg;

	spdk_free(ctx->mask);
	ctx->mask = NULL;

	if (bserrno != 0) {
		bs_unload_finish(ctx, bserrno);
		return;
	}

	bs_write_used_clusters(seq, ctx, bs_unload_write_used_clusters_cpl);
}

static void
bs_unload_write_used_pages_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx	*ctx = cb_arg;

	spdk_free(ctx->mask);
	ctx->mask = NULL;

	if (bserrno != 0) {
		bs_unload_finish(ctx, bserrno);
		return;
	}

	bs_write_used_blobids(seq, ctx, bs_unload_write_used_blobids_cpl);
}

static void
bs_unload_read_super_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx	*ctx = cb_arg;
	int rc;

	if (bserrno != 0) {
		bs_unload_finish(ctx, bserrno);
		return;
	}

	rc = bs_super_validate(ctx->super, ctx->bs);
	if (rc != 0) {
		bs_unload_finish(ctx, rc);
		return;
	}

	bs_write_used_md(seq, cb_arg, bs_unload_write_used_pages_cpl);
}

void
spdk_bs_unload(struct spdk_blob_store *bs, spdk_bs_op_complete cb_fn, void *cb_arg)
{
	struct spdk_bs_cpl	cpl;
	struct spdk_bs_load_ctx *ctx;

	SPDK_DEBUGLOG(blob, "Syncing blobstore\n");

	/*
	 * If external snapshot channels are being destroyed while the blobstore is unloaded, the
	 * unload is deferred until after the channel destruction completes.
	 */
	if (bs->esnap_channels_unloading != 0) {
		if (bs->esnap_unload_cb_fn != NULL) {
			SPDK_ERRLOG("Blobstore unload in progress\n");
			cb_fn(cb_arg, -EBUSY);
			return;
		}
		SPDK_DEBUGLOG(blob_esnap, "Blobstore unload deferred: %" PRIu32
			      " esnap clones are unloading\n", bs->esnap_channels_unloading);
		bs->esnap_unload_cb_fn = cb_fn;
		bs->esnap_unload_cb_arg = cb_arg;
		return;
	}
	if (bs->esnap_unload_cb_fn != NULL) {
		SPDK_DEBUGLOG(blob_esnap, "Blobstore deferred unload progressing\n");
		assert(bs->esnap_unload_cb_fn == cb_fn);
		assert(bs->esnap_unload_cb_arg == cb_arg);
		bs->esnap_unload_cb_fn = NULL;
		bs->esnap_unload_cb_arg = NULL;
	}

	if (!RB_EMPTY(&bs->open_blobs)) {
		SPDK_ERRLOG("Blobstore still has open blobs\n");
		cb_fn(cb_arg, -EBUSY);
		return;
	}

	if (bs_is_abandoned(bs)) {
		/*
		 * Read and write nothing: no masks, no clean flag. As bs_unload_finish() does,
		 * call back only from bs_dev_destroy(), once every channel is released and the
		 * device is destroyed.
		 */
		SPDK_NOTICELOG("Unloading abandoned blobstore: nothing is written to its device\n");
		bs->unload_cpl.type = SPDK_BS_CPL_TYPE_BS_BASIC;
		bs->unload_cpl.u.bs_basic.cb_fn = cb_fn;
		bs->unload_cpl.u.bs_basic.cb_arg = cb_arg;
		bs->unload_err = 0;
		bs_free(bs);
		return;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->bs = bs;

	ctx->super = spdk_zmalloc(sizeof(*ctx->super), 0x1000, NULL,
				  SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->super) {
		free(ctx);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	cpl.type = SPDK_BS_CPL_TYPE_BS_BASIC;
	cpl.u.bs_basic.cb_fn = cb_fn;
	cpl.u.bs_basic.cb_arg = cb_arg;

	ctx->seq = bs_sequence_start_bs(bs->md_channel, &cpl);
	if (!ctx->seq) {
		spdk_free(ctx->super);
		free(ctx);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	/* Read super block */
	bs_sequence_read_dev(ctx->seq, ctx->super, bs_page_to_lba(bs, 0),
			     bs_byte_to_lba(bs, sizeof(*ctx->super)),
			     bs_unload_read_super_cpl, ctx);
}

/* END spdk_bs_unload */

/* START spdk_bs_set_abandoned */

void
spdk_bs_set_abandoned(struct spdk_blob_store *bs)
{
	assert(spdk_get_thread() == bs->md_thread);

	if (bs_is_abandoned(bs)) {
		return;
	}

	SPDK_NOTICELOG("Blobstore abandoned: nothing more is written to its device\n");
	__atomic_store_n(&bs->abandoned, true, __ATOMIC_RELAXED);
}

bool
spdk_bs_is_abandoned(struct spdk_blob_store *bs)
{
	return bs_is_abandoned(bs);
}

/* END spdk_bs_set_abandoned */

/* START spdk_bs_set_super */

struct spdk_bs_set_super_ctx {
	struct spdk_blob_store		*bs;
	struct spdk_bs_super_block	*super;
};

static void
bs_set_super_write_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_set_super_ctx	*ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("Unable to write to super block of blobstore\n");
	}

	spdk_free(ctx->super);

	bs_sequence_finish(seq, bserrno);

	free(ctx);
}

static void
bs_set_super_read_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_set_super_ctx	*ctx = cb_arg;
	int rc;

	if (bserrno != 0) {
		SPDK_ERRLOG("Unable to read super block of blobstore\n");
		spdk_free(ctx->super);
		bs_sequence_finish(seq, bserrno);
		free(ctx);
		return;
	}

	rc = bs_super_validate(ctx->super, ctx->bs);
	if (rc != 0) {
		SPDK_ERRLOG("Not a valid super block\n");
		spdk_free(ctx->super);
		bs_sequence_finish(seq, rc);
		free(ctx);
		return;
	}

	bs_write_super(seq, ctx->bs, ctx->super, bs_set_super_write_cpl, ctx);
}

void
spdk_bs_set_super(struct spdk_blob_store *bs, spdk_blob_id blobid,
		  spdk_bs_op_complete cb_fn, void *cb_arg)
{
	struct spdk_bs_cpl		cpl;
	spdk_bs_sequence_t		*seq;
	struct spdk_bs_set_super_ctx	*ctx;

	SPDK_DEBUGLOG(blob, "Setting super blob id on blobstore\n");

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->bs = bs;

	ctx->super = spdk_zmalloc(sizeof(*ctx->super), 0x1000, NULL,
				  SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->super) {
		free(ctx);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	cpl.type = SPDK_BS_CPL_TYPE_BS_BASIC;
	cpl.u.bs_basic.cb_fn = cb_fn;
	cpl.u.bs_basic.cb_arg = cb_arg;

	seq = bs_sequence_start_bs(bs->md_channel, &cpl);
	if (!seq) {
		spdk_free(ctx->super);
		free(ctx);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	bs->super_blob = blobid;

	/* Read super block */
	bs_sequence_read_dev(seq, ctx->super, bs_page_to_lba(bs, 0),
			     bs_byte_to_lba(bs, sizeof(*ctx->super)),
			     bs_set_super_read_cpl, ctx);
}

/* END spdk_bs_set_super */

void
spdk_bs_get_super(struct spdk_blob_store *bs,
		  spdk_blob_op_with_id_complete cb_fn, void *cb_arg)
{
	if (bs->super_blob == SPDK_BLOBID_INVALID) {
		cb_fn(cb_arg, SPDK_BLOBID_INVALID, -ENOENT);
	} else {
		cb_fn(cb_arg, bs->super_blob, 0);
	}
}

uint64_t
spdk_bs_get_cluster_size(struct spdk_blob_store *bs)
{
	return bs->cluster_sz;
}

uint64_t
spdk_bs_get_page_size(struct spdk_blob_store *bs)
{
	return bs->md_page_size;
}

uint64_t
spdk_bs_get_max_growable_size(struct spdk_blob_store *bs)
{
	uint64_t max_number_of_clusters;

	/* The pages reserved for used_cluster_mask at creation, the limit both grow paths check.
	 * This is immutable. */
	if (bs->max_used_cluster_mask_len == 0) {
		return 0;
	}
	/* In used_cluster_mask, It takes 1 bit to track a cluster. */
	max_number_of_clusters = (((uint64_t)bs->max_used_cluster_mask_len *
				   spdk_bs_get_page_size(bs)) - sizeof(struct spdk_bs_md_mask)) * 8;
	/* The bit pool counts clusters in 32 bits; both grow paths stop there too. */
	max_number_of_clusters = spdk_min(max_number_of_clusters, UINT32_MAX);

	return max_number_of_clusters * bs->cluster_sz;
}

uint64_t
spdk_bs_get_io_unit_size(struct spdk_blob_store *bs)
{
	return bs->io_unit_size;
}

uint64_t
spdk_bs_free_cluster_count(struct spdk_blob_store *bs)
{
	return bs->num_free_clusters;
}

uint64_t
spdk_bs_total_data_cluster_count(struct spdk_blob_store *bs)
{
	return bs->total_data_clusters;
}

uint64_t
spdk_bs_total_md_page_count(struct spdk_blob_store *bs)
{
	return bs->md_len;
}

uint64_t
spdk_bs_used_md_page_count(struct spdk_blob_store *bs)
{
	uint64_t used;

	/* IO threads claim md pages for extent pages under used_lock (bs_allocate_cluster()).
	 * A popcount over 64-bit words: cheap even for millions of md pages. */
	spdk_spin_lock(&bs->used_lock);
	used = spdk_bit_array_count_set(bs->used_md_pages);
	spdk_spin_unlock(&bs->used_lock);

	return used;
}

uint64_t
spdk_bs_get_md_size(struct spdk_blob_store *bs)
{
	/* The md clusters, as every load and grow counts them (total_clusters minus
	 * total_data_clusters) */
	return spdk_divide_round_up(bs->md_start + bs->md_len, bs->pages_per_cluster) *
	       bs->cluster_sz;
}

int
spdk_bs_get_used_clusters(struct spdk_blob_store *bs, struct spdk_bit_array **_clusters)
{
	struct spdk_bit_array *clusters;
	uint8_t *mask;
	uint32_t num_clusters;

	assert(spdk_get_thread() == bs->md_thread);

	/* Only the md thread replaces the pool (bs_grow_live_super_write_cpl()), so its length
	 * holds until the copy below. The allocations stay out of the spinlock. */
	num_clusters = spdk_bit_pool_capacity(bs->used_clusters);
	mask = calloc(1, spdk_divide_round_up(num_clusters, 8));
	clusters = spdk_bit_array_create(num_clusters);
	if (mask == NULL || clusters == NULL) {
		free(mask);
		spdk_bit_array_free(&clusters);
		return -ENOMEM;
	}

	/* IO threads claim clusters (bs_allocate_and_copy_cluster()) and release failed claims
	 * (blob_insert_cluster_revert()) under used_lock, as the md thread does its claims and
	 * releases: one copy under it is the set at one instant. */
	spdk_spin_lock(&bs->used_lock);
	assert(spdk_bit_pool_capacity(bs->used_clusters) == num_clusters);
	spdk_bit_pool_store_mask(bs->used_clusters, mask);
	spdk_spin_unlock(&bs->used_lock);

	spdk_bit_array_load_mask(clusters, mask);
	free(mask);
	*_clusters = clusters;
	return 0;
}

static int
bs_register_md_thread(struct spdk_blob_store *bs)
{
	bs->md_channel = spdk_get_io_channel(bs);
	if (!bs->md_channel) {
		SPDK_ERRLOG("Failed to get IO channel.\n");
		return -1;
	}

	return 0;
}

static int
bs_unregister_md_thread(struct spdk_blob_store *bs)
{
	spdk_put_io_channel(bs->md_channel);

	return 0;
}

spdk_blob_id
spdk_blob_get_id(struct spdk_blob *blob)
{
	assert(blob != NULL);

	return blob->id;
}

uint64_t
spdk_blob_get_num_io_units(struct spdk_blob *blob)
{
	assert(blob != NULL);

	return bs_cluster_to_io_unit(blob->bs, blob->active.num_clusters);
}

uint64_t
spdk_blob_get_num_clusters(struct spdk_blob *blob)
{
	assert(blob != NULL);

	return blob->active.num_clusters;
}

uint64_t
spdk_blob_get_num_allocated_clusters(struct spdk_blob *blob)
{
	assert(blob != NULL);

	return blob->active.num_allocated_clusters;
}

static uint64_t
blob_find_io_unit(struct spdk_blob *blob, uint64_t offset, bool is_allocated)
{
	uint64_t blob_io_unit_num = spdk_blob_get_num_io_units(blob);

	while (offset < blob_io_unit_num) {
		if (bs_io_unit_is_allocated(blob, offset) == is_allocated) {
			return offset;
		}

		offset += bs_num_io_units_to_cluster_boundary(blob, offset);
	}

	return UINT64_MAX;
}

uint64_t
spdk_blob_get_next_allocated_io_unit(struct spdk_blob *blob, uint64_t offset)
{
	return blob_find_io_unit(blob, offset, true);
}

uint64_t
spdk_blob_get_next_unallocated_io_unit(struct spdk_blob *blob, uint64_t offset)
{
	return blob_find_io_unit(blob, offset, false);
}

static inline bool
blob_has_parent_snapshot(const struct spdk_blob *blob)
{
	return blob->parent_id != SPDK_BLOBID_INVALID &&
	       blob->parent_id != SPDK_BLOBID_EXTERNAL_SNAPSHOT;
}

/*
 * The snapshot a clone reads through: its back_bs_dev is a blob_bs_dev of that snapshot
 * (blob_load_snapshot_cpl(), bs_snapshot_newblob_sync_cpl(), bs_inflate_blob_set_parent_cpl(),
 * bs_set_parent_snapshot_open_cpl(), delete_snapshot_update_extent_pages_cpl()), as
 * bs_cluster_needs_allocation() uses it. NULL if the blob has no parent snapshot, or while an
 * operation has taken the back_bs_dev away.
 */
static struct spdk_blob *
blob_get_parent_snapshot_blob(struct spdk_blob *blob)
{
	struct spdk_blob *parent;

	if (!blob_has_parent_snapshot(blob) || blob->back_bs_dev == NULL) {
		return NULL;
	}
	parent = ((struct spdk_blob_bs_dev *)blob->back_bs_dev)->blob;
	assert(parent != NULL && parent->id == blob->parent_id);

	return parent;
}

int
spdk_blob_get_allocated_clusters(struct spdk_blob *blob, struct spdk_bit_array **_clusters,
				 const void **_esnap_id, size_t *_esnap_id_len)
{
	struct spdk_bit_array *clusters;
	struct spdk_blob *b, *last = blob;
	const void *esnap_id = NULL;
	size_t esnap_id_len = 0;
	uint64_t num_clusters, i;
	int rc;

	blob_verify_md_op(blob);

	/*
	 * The cluster maps, the parents and the flag below change only on this thread, so the walk
	 * sees one state. That state can be half done: a snapshot moves the blob's clusters to the
	 * new snapshot (bs_snapshot_freeze_cpl()) one md write before it makes the blob a clone of
	 * it (bs_snapshot_newblob_sync_cpl()), and a delete of a snapshot moves its clusters into
	 * its clone before it changes the clone's parent. Every operation that changes the maps or
	 * the parents of a blob holds locked_operation_in_progress on it until it is done: none may
	 * run anywhere in the chain. A clone without its back_bs_dev would end the walk early; no
	 * operation leaves one between two messages today (the delete of a snapshot clears it only
	 * within one), so it is refused as busy too.
	 */
	for (b = blob; b != NULL; b = blob_get_parent_snapshot_blob(b)) {
		if (b->locked_operation_in_progress ||
		    (blob_has_parent_snapshot(b) && b->back_bs_dev == NULL)) {
			return -EBUSY;
		}
		last = b;
	}

	num_clusters = blob->active.num_clusters;
	if (num_clusters >= UINT32_MAX) {
		return -EOVERFLOW;
	}
	if (blob_is_esnap_clone(last)) {
		rc = spdk_blob_get_esnap_id(last, &esnap_id, &esnap_id_len);
		if (rc != 0) {
			return rc;
		}
	}
	clusters = spdk_bit_array_create((uint32_t)num_clusters);
	if (clusters == NULL) {
		return -ENOMEM;
	}

	/*
	 * The maps only, never a back_bs_dev's callbacks: a missing external snapshot's device (the
	 * lvol module's degraded one) asserts in is_zeroes(). A clone reads zeroes past its
	 * parent's size (blob_bs_dev.c, zero_trailing_bytes()), so each ancestor counts below the
	 * smallest size on the way to it, and active.clusters is never read past a blob's
	 * num_clusters.
	 */
	for (b = blob; b != NULL; b = blob_get_parent_snapshot_blob(b)) {
		num_clusters = spdk_min(num_clusters, b->active.num_clusters);
		for (i = 0; i < num_clusters; i++) {
			if (b->active.clusters[i] != 0) {
				spdk_bit_array_set(clusters, (uint32_t)i);
			}
		}
	}

	*_clusters = clusters;
	*_esnap_id = esnap_id;
	*_esnap_id_len = esnap_id_len;
	return 0;
}

/* START spdk_bs_create_blob */

/* Release the clusters and extent pages that blob_resize() claimed for a thick
 * blob being created. */
static void
bs_create_blob_release_clusters(struct spdk_blob *blob)
{
	struct spdk_blob_store *bs = blob->bs;
	uint64_t i;

	assert(spdk_spin_held(&bs->used_lock));

	for (i = 0; i < blob->active.num_clusters; i++) {
		if (blob->active.clusters[i] != 0) {
			bs_release_cluster(bs, bs_lba_to_cluster(bs, blob->active.clusters[i]));
		}
	}
	for (i = 0; i < blob->active.num_extent_pages; i++) {
		if (blob->active.extent_pages[i] != 0) {
			bs_release_md_page(bs, blob->active.extent_pages[i]);
		}
	}
}

static void
bs_create_blob_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob *blob = cb_arg;
	uint32_t page_idx = bs_blobid_to_page(blob->id);

	if (bserrno != 0) {
		spdk_spin_lock(&blob->bs->used_lock);
		spdk_bit_array_clear(blob->bs->used_blobids, page_idx);
		bs_release_md_page(blob->bs, page_idx);
		/* If the root page may be on disk, so may be the blob, and with it the
		 * clusters it maps: keep them in use until a dirty load rebuilds the
		 * masks from what is on disk. A leak is safe, a double use is not. */
		if (!blob->md_root_may_be_new) {
			bs_create_blob_release_clusters(blob);
		} else if (blob->active.num_allocated_clusters != 0) {
			SPDK_NOTICELOG("blob 0x%" PRIx64 ": the clusters of a failed create stay in use "
				       "until a dirty load\n", blob->id);
		}
		spdk_spin_unlock(&blob->bs->used_lock);
	}

	blob_free(blob);

	bs_sequence_finish(seq, bserrno);
}

static int
blob_set_xattrs(struct spdk_blob *blob, const struct spdk_blob_xattr_opts *xattrs,
		bool internal)
{
	uint64_t i;
	size_t value_len = 0;
	int rc;
	const void *value = NULL;
	if (xattrs->count > 0 && xattrs->get_value == NULL) {
		return -EINVAL;
	}
	for (i = 0; i < xattrs->count; i++) {
		xattrs->get_value(xattrs->ctx, xattrs->names[i], &value, &value_len);
		if (value == NULL || value_len == 0) {
			return -EINVAL;
		}
		rc = blob_set_xattr(blob, xattrs->names[i], value, value_len, internal);
		if (rc < 0) {
			return rc;
		}
	}
	return 0;
}

static void
blob_opts_copy(const struct spdk_blob_opts *src, struct spdk_blob_opts *dst)
{
#define FIELD_OK(field) \
        offsetof(struct spdk_blob_opts, field) + sizeof(src->field) <= src->opts_size

#define SET_FIELD(field) \
        if (FIELD_OK(field)) { \
                dst->field = src->field; \
        } \

	SET_FIELD(num_clusters);
	SET_FIELD(thin_provision);
	SET_FIELD(clear_method);

	if (FIELD_OK(xattrs)) {
		memcpy(&dst->xattrs, &src->xattrs, sizeof(src->xattrs));
	}

	SET_FIELD(use_extent_table);
	SET_FIELD(esnap_id);
	SET_FIELD(esnap_id_len);

	dst->opts_size = src->opts_size;

	/* You should not remove this statement, but need to update the assert statement
	 * if you add a new field, and also add a corresponding SET_FIELD statement */
	SPDK_STATIC_ASSERT(sizeof(struct spdk_blob_opts) == 80, "Incorrect size");

#undef FIELD_OK
#undef SET_FIELD
}

static void
bs_create_blob(struct spdk_blob_store *bs,
	       const struct spdk_blob_opts *opts,
	       const struct spdk_blob_xattr_opts *internal_xattrs,
	       spdk_blob_op_with_id_complete cb_fn, void *cb_arg)
{
	struct spdk_blob	*blob;
	uint32_t		page_idx;
	struct spdk_bs_cpl	cpl;
	struct spdk_blob_opts	opts_local;
	struct spdk_blob_xattr_opts internal_xattrs_default;
	spdk_bs_sequence_t	*seq;
	spdk_blob_id		id;
	int rc;

	assert(spdk_get_thread() == bs->md_thread);

	spdk_spin_lock(&bs->used_lock);
	page_idx = spdk_bit_array_find_first_clear(bs->used_md_pages, 0);
	if (page_idx == UINT32_MAX) {
		spdk_spin_unlock(&bs->used_lock);
		cb_fn(cb_arg, 0, -ENOMEM);
		return;
	}
	spdk_bit_array_set(bs->used_blobids, page_idx);
	bs_claim_md_page(bs, page_idx);
	spdk_spin_unlock(&bs->used_lock);

	id = bs_page_to_blobid(page_idx);

	SPDK_DEBUGLOG(blob, "Creating blob with id 0x%" PRIx64 " at page %u\n", id, page_idx);

	spdk_blob_opts_init(&opts_local, sizeof(opts_local));
	if (opts) {
		blob_opts_copy(opts, &opts_local);
	}

	blob = blob_alloc(bs, id);
	if (!blob) {
		rc = -ENOMEM;
		goto error;
	}

	blob->use_extent_table = opts_local.use_extent_table;
	if (blob->use_extent_table) {
		blob->invalid_flags |= SPDK_BLOB_EXTENT_TABLE;
	}

	if (!internal_xattrs) {
		blob_xattrs_init(&internal_xattrs_default);
		internal_xattrs = &internal_xattrs_default;
	}

	rc = blob_set_xattrs(blob, &opts_local.xattrs, false);
	if (rc < 0) {
		goto error;
	}

	rc = blob_set_xattrs(blob, internal_xattrs, true);
	if (rc < 0) {
		goto error;
	}

	if (opts_local.thin_provision) {
		blob_set_thin_provision(blob);
	}

	blob_set_clear_method(blob, opts_local.clear_method);

	if (opts_local.esnap_id != NULL) {
		if (opts_local.esnap_id_len > UINT16_MAX) {
			SPDK_ERRLOG("esnap id length %" PRIu64 "is too long\n",
				    opts_local.esnap_id_len);
			rc = -EINVAL;
			goto error;

		}
		blob_set_thin_provision(blob);
		blob->invalid_flags |= SPDK_BLOB_EXTERNAL_SNAPSHOT;
		rc = blob_set_xattr(blob, BLOB_EXTERNAL_SNAPSHOT_ID,
				    opts_local.esnap_id, opts_local.esnap_id_len, true);
		if (rc != 0) {
			goto error;
		}
	}

	rc = blob_resize(blob, opts_local.num_clusters);
	if (rc < 0) {
		goto error;
	}
	cpl.type = SPDK_BS_CPL_TYPE_BLOBID;
	cpl.u.blobid.cb_fn = cb_fn;
	cpl.u.blobid.cb_arg = cb_arg;
	cpl.u.blobid.blobid = blob->id;

	seq = bs_sequence_start_bs(bs->md_channel, &cpl);
	if (!seq) {
		rc = -ENOMEM;
		goto error;
	}

	blob_persist(seq, blob, bs_create_blob_cpl, blob);
	return;

error:
	SPDK_ERRLOG("Failed to create blob: %s, size in clusters/size: %lu (clusters)\n",
		    spdk_strerror(rc), opts_local.num_clusters);
	spdk_spin_lock(&bs->used_lock);
	if (blob != NULL) {
		/* Nothing was written: release what blob_resize() claimed. */
		bs_create_blob_release_clusters(blob);
	}
	spdk_bit_array_clear(bs->used_blobids, page_idx);
	bs_release_md_page(bs, page_idx);
	spdk_spin_unlock(&bs->used_lock);
	if (blob != NULL) {
		blob_free(blob);
	}
	cb_fn(cb_arg, 0, rc);
}

void
spdk_bs_create_blob(struct spdk_blob_store *bs,
		    spdk_blob_op_with_id_complete cb_fn, void *cb_arg)
{
	bs_create_blob(bs, NULL, NULL, cb_fn, cb_arg);
}

void
spdk_bs_create_blob_ext(struct spdk_blob_store *bs, const struct spdk_blob_opts *opts,
			spdk_blob_op_with_id_complete cb_fn, void *cb_arg)
{
	bs_create_blob(bs, opts, NULL, cb_fn, cb_arg);
}

/* END spdk_bs_create_blob */

/* START blob_cleanup */

struct spdk_clone_snapshot_ctx {
	struct spdk_bs_cpl      cpl;
	int bserrno;
	bool frozen;

	struct spdk_io_channel *channel;

	/* Current cluster for inflate operation */
	uint64_t cluster;

	/* End of the range of a hydrate operation (exclusive) */
	uint64_t end_cluster;

	/* For inflation force allocation of all unallocated clusters and remove
	 * thin-provisioning. Otherwise only decouple parent and keep clone thin. */
	bool allocate_all;

	struct {
		spdk_blob_id id;
		struct spdk_blob *blob;
		bool md_ro;
	} original;
	struct {
		spdk_blob_id id;
		struct spdk_blob *blob;
	} new;

	/* xattrs specified for snapshot/clones only. They have no impact on
	 * the original blobs xattrs. */
	const struct spdk_blob_xattr_opts *xattrs;
};

static void
bs_clone_snapshot_cleanup_finish(void *cb_arg, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = cb_arg;
	struct spdk_bs_cpl *cpl = &ctx->cpl;

	if (bserrno != 0) {
		if (ctx->bserrno != 0) {
			SPDK_ERRLOG("Cleanup error %d\n", bserrno);
		} else {
			ctx->bserrno = bserrno;
		}
	}

	switch (cpl->type) {
	case SPDK_BS_CPL_TYPE_BLOBID:
		cpl->u.blobid.cb_fn(cpl->u.blobid.cb_arg, cpl->u.blobid.blobid, ctx->bserrno);
		break;
	case SPDK_BS_CPL_TYPE_BLOB_BASIC:
		cpl->u.blob_basic.cb_fn(cpl->u.blob_basic.cb_arg, ctx->bserrno);
		break;
	default:
		SPDK_UNREACHABLE();
		break;
	}

	free(ctx);
}

static void
bs_snapshot_unfreeze_cpl(void *cb_arg, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob *origblob = ctx->original.blob;

	if (bserrno != 0) {
		if (ctx->bserrno != 0) {
			SPDK_ERRLOG("Unfreeze error %d\n", bserrno);
		} else {
			ctx->bserrno = bserrno;
		}
	}

	ctx->original.id = origblob->id;
	origblob->locked_operation_in_progress = false;

	/* Revert md_ro to original state */
	origblob->md_ro = ctx->original.md_ro;

	spdk_blob_close(origblob, bs_clone_snapshot_cleanup_finish, ctx);
}

static void
bs_clone_snapshot_origblob_cleanup(void *cb_arg, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob *origblob = ctx->original.blob;

	if (bserrno != 0) {
		if (ctx->bserrno != 0) {
			SPDK_ERRLOG("Cleanup error %d\n", bserrno);
		} else {
			ctx->bserrno = bserrno;
		}
	}

	if (ctx->frozen) {
		/* Unfreeze any outstanding I/O */
		blob_unfreeze_io(origblob, bs_snapshot_unfreeze_cpl, ctx);
	} else {
		bs_snapshot_unfreeze_cpl(ctx, 0);
	}

}

static void
bs_clone_snapshot_newblob_cleanup(struct spdk_clone_snapshot_ctx *ctx, int bserrno)
{
	struct spdk_blob *newblob = ctx->new.blob;

	if (bserrno != 0) {
		if (ctx->bserrno != 0) {
			SPDK_ERRLOG("Cleanup error %d\n", bserrno);
		} else {
			ctx->bserrno = bserrno;
		}
	}

	ctx->new.id = newblob->id;
	spdk_blob_close(newblob, bs_clone_snapshot_origblob_cleanup, ctx);
}

/* END blob_cleanup */

/* START spdk_bs_create_snapshot */

static void
bs_snapshot_swap_cluster_maps(struct spdk_blob *blob1, struct spdk_blob *blob2)
{
	uint64_t *cluster_temp;
	uint64_t num_allocated_clusters_temp;
	uint32_t *extent_page_temp;

	cluster_temp = blob1->active.clusters;
	blob1->active.clusters = blob2->active.clusters;
	blob2->active.clusters = cluster_temp;

	num_allocated_clusters_temp = blob1->active.num_allocated_clusters;
	blob1->active.num_allocated_clusters = blob2->active.num_allocated_clusters;
	blob2->active.num_allocated_clusters = num_allocated_clusters_temp;

	extent_page_temp = blob1->active.extent_pages;
	blob1->active.extent_pages = blob2->active.extent_pages;
	blob2->active.extent_pages = extent_page_temp;
}

/* Copies an internal xattr */
static int
bs_snapshot_copy_xattr(struct spdk_blob *toblob, struct spdk_blob *fromblob, const char *name)
{
	const void	*val = NULL;
	size_t		len;
	int		bserrno;

	bserrno = blob_get_xattr_value(fromblob, name, &val, &len, true);
	if (bserrno != 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 " missing %s XATTR\n", fromblob->id, name);
		return bserrno;
	}

	bserrno = blob_set_xattr(toblob, name, val, len, true);
	if (bserrno != 0) {
		SPDK_ERRLOG("could not set %s XATTR on blob 0x%" PRIx64 "\n",
			    name, toblob->id);
		return bserrno;
	}
	return 0;
}

/*
 * origblob's md sync failed: the snapshot fails. Whatever is in memory reaches
 * the disk at origblob's next md write. That must be origblob as it was before
 * the snapshot, not a clone of the new snapshot that maps its own clusters
 * again: on disk the snapshot (still marked SNAPSHOT_IN_PROGRESS) maps the same
 * clusters, and a load keeps it when origblob's parent is the snapshot
 * (bs_examine_clone()), so both would map them. Give origblob back its cluster
 * map and what the snapshot inherited from it in bs_snapshot_freeze_cpl(): its
 * parent (id, xattr, place in the blob list, back_bs_dev) and its thin flag,
 * and mark it dirty, so that its next persist (at the latest its close) writes
 * it. Nothing here allocates. The snapshot is closed: its bs_dev in origblob
 * held the reference from its open. It stays on disk marked
 * SNAPSHOT_IN_PROGRESS. A load normally removes it, but it still names
 * origblob's extent pages: once origblob frees or rewrites them, a dirty load
 * fails (not fixed here).
 */
static void
bs_snapshot_origblob_revert(struct spdk_clone_snapshot_ctx *ctx)
{
	struct spdk_blob *origblob = ctx->original.blob;
	struct spdk_blob *newblob = ctx->new.blob;
	struct spdk_blob_list *snapshot_entry, *clone_entry;
	struct spdk_bs_dev *snapshot_dev;
	struct spdk_xattr *xattr = NULL;

	bs_snapshot_swap_cluster_maps(newblob, origblob);

	/* In the parent's clone list, newblob took origblob's place. */
	blob_get_snapshot_and_clone_entries(newblob, &snapshot_entry, &clone_entry);
	if (clone_entry != NULL) {
		clone_entry->id = origblob->id;
	}
	origblob->parent_id = newblob->parent_id;
	newblob->parent_id = SPDK_BLOBID_INVALID;

	blob_remove_xattr(origblob, BLOB_SNAPSHOT, true);
	switch (origblob->parent_id) {
	case SPDK_BLOBID_INVALID:
		break;
	case SPDK_BLOBID_EXTERNAL_SNAPSHOT:
		xattr = blob_xattr_internal_detach(newblob, BLOB_EXTERNAL_SNAPSHOT_ID);
		origblob->invalid_flags |= SPDK_BLOB_EXTERNAL_SNAPSHOT;
		break;
	default:
		xattr = blob_xattr_internal_detach(newblob, BLOB_SNAPSHOT);
		break;
	}
	if (xattr != NULL) {
		blob_xattr_internal_attach(origblob, xattr);
	} else if (origblob->parent_id != SPDK_BLOBID_INVALID) {
		SPDK_ERRLOG("snapshot 0x%" PRIx64 " has no parent xattr to give back to blob 0x%"
			    PRIx64 "\n", newblob->id, origblob->id);
		assert(false);
	}

	if (!(newblob->invalid_flags & SPDK_BLOB_THIN_PROV)) {
		origblob->invalid_flags &= ~SPDK_BLOB_THIN_PROV;
	}

	/* I/O to origblob is frozen, so nothing read through the snapshot: it has
	 * no esnap channels to destroy. */
	snapshot_dev = origblob->back_bs_dev;
	origblob->back_bs_dev = newblob->back_bs_dev;
	newblob->back_bs_dev = NULL;
	origblob->state = SPDK_BLOB_STATE_DIRTY;
	snapshot_dev->destroy(snapshot_dev);
}

static void
bs_snapshot_origblob_sync_cpl(void *cb_arg, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob *newblob = ctx->new.blob;

	if (bserrno != 0) {
		bs_snapshot_origblob_revert(ctx);
		bs_clone_snapshot_origblob_cleanup(ctx, bserrno);
		return;
	}

	/* Remove metadata descriptor SNAPSHOT_IN_PROGRESS */
	bserrno = blob_remove_xattr(newblob, SNAPSHOT_IN_PROGRESS, true);
	if (bserrno != 0) {
		bs_clone_snapshot_origblob_cleanup(ctx, bserrno);
		return;
	}

	bs_blob_list_add(ctx->original.blob);

	spdk_blob_set_read_only(newblob);

	/* sync snapshot metadata */
	spdk_blob_sync_md(newblob, bs_clone_snapshot_origblob_cleanup, ctx);
}

/*
 * The new snapshot's md sync failed, or a step after it that comes before
 * origblob is switched to the snapshot: the snapshot fails. Give origblob back
 * its cluster map. Newblob needs to be reverted to thin_provisioned state at
 * creation to properly close; its close writes it, still SNAPSHOT_IN_PROGRESS,
 * and a load removes it. bs_snapshot_freeze_cpl() made newblob share
 * origblob's back_bs_dev: take it out of newblob, or newblob's cleanup close
 * would destroy it (blob_free()) while origblob still reads through it.
 */
static void
bs_snapshot_newblob_failed(struct spdk_clone_snapshot_ctx *ctx, int bserrno)
{
	struct spdk_blob *origblob = ctx->original.blob;
	struct spdk_blob *newblob = ctx->new.blob;

	/* return cluster map back to original */
	bs_snapshot_swap_cluster_maps(newblob, origblob);

	/* Valid clusters are only present in origblob. Since I/O is frozen on
	 * origblob, no changes to the zeroed out cluster map should have occurred. */
	blob_set_thin_provision(newblob);
	assert(spdk_mem_all_zero(newblob->active.clusters,
				 newblob->active.num_clusters * sizeof(*newblob->active.clusters)));
	assert(spdk_mem_all_zero(newblob->active.extent_pages,
				 newblob->active.num_extent_pages * sizeof(*newblob->active.extent_pages)));

	assert(origblob->back_bs_dev == newblob->back_bs_dev);
	newblob->back_bs_dev = NULL;

	bs_clone_snapshot_newblob_cleanup(ctx, bserrno);
}

static void
bs_snapshot_newblob_sync_cpl(void *cb_arg, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob *origblob = ctx->original.blob;
	struct spdk_blob *newblob = ctx->new.blob;
	struct spdk_xattr *xattr;

	if (bserrno != 0) {
		bs_snapshot_newblob_failed(ctx, bserrno);
		return;
	}

	/* Set internal xattr for snapshot id */
	bserrno = blob_set_xattr(origblob, BLOB_SNAPSHOT, &newblob->id, sizeof(spdk_blob_id), true);
	if (bserrno != 0) {
		bs_snapshot_newblob_failed(ctx, bserrno);
		return;
	}

	/* Create new back_bs_dev for snapshot */
	origblob->back_bs_dev = bs_create_blob_bs_dev(newblob);
	if (origblob->back_bs_dev == NULL) {
		/* Give origblob back its back_bs_dev, which newblob shares, and its
		 * BLOB_SNAPSHOT xattr from before the set above: none, or its
		 * parent's id, which newblob has too (moved back: nothing allocates). */
		origblob->back_bs_dev = newblob->back_bs_dev;
		blob_remove_xattr(origblob, BLOB_SNAPSHOT, true);
		if (origblob->parent_id != SPDK_BLOBID_INVALID &&
		    origblob->parent_id != SPDK_BLOBID_EXTERNAL_SNAPSHOT) {
			xattr = blob_xattr_internal_detach(newblob, BLOB_SNAPSHOT);
			assert(xattr != NULL);
			if (xattr != NULL) {
				blob_xattr_internal_attach(origblob, xattr);
			}
			newblob->parent_id = SPDK_BLOBID_INVALID;
		}
		bs_snapshot_newblob_failed(ctx, -EINVAL);
		return;
	}

	/* Remove the xattr that references an external snapshot */
	if (blob_is_esnap_clone(origblob)) {
		origblob->invalid_flags &= ~SPDK_BLOB_EXTERNAL_SNAPSHOT;
		bserrno = blob_remove_xattr(origblob, BLOB_EXTERNAL_SNAPSHOT_ID, true);
		if (bserrno != 0) {
			if (bserrno == -ENOENT) {
				SPDK_ERRLOG("blob 0x%" PRIx64 " has no " BLOB_EXTERNAL_SNAPSHOT_ID
					    " xattr to remove\n", origblob->id);
				assert(false);
			} else {
				/* return cluster map back to original */
				bs_snapshot_swap_cluster_maps(newblob, origblob);
				blob_set_thin_provision(newblob);
				bs_clone_snapshot_newblob_cleanup(ctx, bserrno);
				return;
			}
		}
	}

	bs_blob_list_remove(origblob);
	origblob->parent_id = newblob->id;
	/* set clone blob as thin provisioned */
	blob_set_thin_provision(origblob);

	bs_blob_list_add(newblob);

	/* sync clone metadata */
	spdk_blob_sync_md(origblob, bs_snapshot_origblob_sync_cpl, ctx);
}

static void
bs_snapshot_freeze_cpl(void *cb_arg, int rc)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob *origblob = ctx->original.blob;
	struct spdk_blob *newblob = ctx->new.blob;
	int bserrno;

	if (rc != 0) {
		bs_clone_snapshot_newblob_cleanup(ctx, rc);
		return;
	}

	ctx->frozen = true;

	if (blob_is_esnap_clone(origblob)) {
		/* Clean up any channels associated with the original blob id because future IO will
		 * perform IO using the snapshot blob_id.
		 */
		blob_esnap_destroy_bs_dev_channels(origblob, false, NULL, NULL);
	}
	if (newblob->back_bs_dev) {
		blob_back_bs_destroy(newblob);
	}
	/* set new back_bs_dev for snapshot */
	newblob->back_bs_dev = origblob->back_bs_dev;
	/* Set invalid flags from origblob */
	newblob->invalid_flags = origblob->invalid_flags;

	/* inherit parent from original blob if set */
	newblob->parent_id = origblob->parent_id;
	switch (origblob->parent_id) {
	case SPDK_BLOBID_EXTERNAL_SNAPSHOT:
		bserrno = bs_snapshot_copy_xattr(newblob, origblob, BLOB_EXTERNAL_SNAPSHOT_ID);
		if (bserrno != 0) {
			/* origblob's: see bs_snapshot_newblob_failed() */
			newblob->back_bs_dev = NULL;
			bs_clone_snapshot_newblob_cleanup(ctx, bserrno);
			return;
		}
		break;
	case SPDK_BLOBID_INVALID:
		break;
	default:
		/* Set internal xattr for snapshot id */
		bserrno = blob_set_xattr(newblob, BLOB_SNAPSHOT,
					 &origblob->parent_id, sizeof(spdk_blob_id), true);
		if (bserrno != 0) {
			/* origblob's: see bs_snapshot_newblob_failed() */
			newblob->back_bs_dev = NULL;
			bs_clone_snapshot_newblob_cleanup(ctx, bserrno);
			return;
		}
	}

	/* swap cluster maps */
	bs_snapshot_swap_cluster_maps(newblob, origblob);

	/* Set the clear method on the new blob to match the original. */
	blob_set_clear_method(newblob, origblob->clear_method);

	/* sync snapshot metadata */
	spdk_blob_sync_md(newblob, bs_snapshot_newblob_sync_cpl, ctx);
}

static void
bs_snapshot_newblob_open_cpl(void *cb_arg, struct spdk_blob *_blob, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob *origblob = ctx->original.blob;
	struct spdk_blob *newblob = _blob;

	if (bserrno != 0) {
		bs_clone_snapshot_origblob_cleanup(ctx, bserrno);
		return;
	}

	ctx->new.blob = newblob;
	assert(spdk_blob_is_thin_provisioned(newblob));
	assert(spdk_mem_all_zero(newblob->active.clusters,
				 newblob->active.num_clusters * sizeof(*newblob->active.clusters)));
	assert(spdk_mem_all_zero(newblob->active.extent_pages,
				 newblob->active.num_extent_pages * sizeof(*newblob->active.extent_pages)));

	blob_freeze_io(origblob, bs_snapshot_freeze_cpl, ctx);
}

static void
bs_snapshot_newblob_create_cpl(void *cb_arg, spdk_blob_id blobid, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob *origblob = ctx->original.blob;

	if (bserrno != 0) {
		bs_clone_snapshot_origblob_cleanup(ctx, bserrno);
		return;
	}

	ctx->new.id = blobid;
	ctx->cpl.u.blobid.blobid = blobid;

	spdk_bs_open_blob(origblob->bs, ctx->new.id, bs_snapshot_newblob_open_cpl, ctx);
}


static void
bs_xattr_snapshot(void *arg, const char *name,
		  const void **value, size_t *value_len)
{
	assert(strncmp(name, SNAPSHOT_IN_PROGRESS, sizeof(SNAPSHOT_IN_PROGRESS)) == 0);

	struct spdk_blob *blob = (struct spdk_blob *)arg;
	*value = &blob->id;
	*value_len = sizeof(blob->id);
}

static void
bs_snapshot_origblob_open_cpl(void *cb_arg, struct spdk_blob *_blob, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob_opts opts;
	struct spdk_blob_xattr_opts internal_xattrs;
	char *xattrs_names[] = { SNAPSHOT_IN_PROGRESS };

	if (bserrno != 0) {
		bs_clone_snapshot_cleanup_finish(ctx, bserrno);
		return;
	}

	ctx->original.blob = _blob;

	if (_blob->data_ro || _blob->md_ro) {
		SPDK_DEBUGLOG(blob, "Cannot create snapshot from read only blob with id 0x%"
			      PRIx64 "\n", _blob->id);
		ctx->bserrno = -EINVAL;
		spdk_blob_close(_blob, bs_clone_snapshot_cleanup_finish, ctx);
		return;
	}

	if (_blob->locked_operation_in_progress) {
		SPDK_DEBUGLOG(blob, "Cannot create snapshot - another operation in progress\n");
		ctx->bserrno = -EBUSY;
		spdk_blob_close(_blob, bs_clone_snapshot_cleanup_finish, ctx);
		return;
	}

	_blob->locked_operation_in_progress = true;

	spdk_blob_opts_init(&opts, sizeof(opts));
	blob_xattrs_init(&internal_xattrs);

	/* Change the size of new blob to the same as in original blob,
	 * but do not allocate clusters */
	opts.thin_provision = true;
	opts.num_clusters = spdk_blob_get_num_clusters(_blob);
	opts.use_extent_table = _blob->use_extent_table;

	/* If there are any xattrs specified for snapshot, set them now */
	if (ctx->xattrs) {
		memcpy(&opts.xattrs, ctx->xattrs, sizeof(*ctx->xattrs));
	}
	/* Set internal xattr SNAPSHOT_IN_PROGRESS */
	internal_xattrs.count = 1;
	internal_xattrs.ctx = _blob;
	internal_xattrs.names = xattrs_names;
	internal_xattrs.get_value = bs_xattr_snapshot;

	bs_create_blob(_blob->bs, &opts, &internal_xattrs,
		       bs_snapshot_newblob_create_cpl, ctx);
}

void
spdk_bs_create_snapshot(struct spdk_blob_store *bs, spdk_blob_id blobid,
			const struct spdk_blob_xattr_opts *snapshot_xattrs,
			spdk_blob_op_with_id_complete cb_fn, void *cb_arg)
{
	struct spdk_clone_snapshot_ctx *ctx = calloc(1, sizeof(*ctx));

	if (!ctx) {
		cb_fn(cb_arg, SPDK_BLOBID_INVALID, -ENOMEM);
		return;
	}
	ctx->cpl.type = SPDK_BS_CPL_TYPE_BLOBID;
	ctx->cpl.u.blobid.cb_fn = cb_fn;
	ctx->cpl.u.blobid.cb_arg = cb_arg;
	ctx->cpl.u.blobid.blobid = SPDK_BLOBID_INVALID;
	ctx->bserrno = 0;
	ctx->frozen = false;
	ctx->original.id = blobid;
	ctx->xattrs = snapshot_xattrs;

	spdk_bs_open_blob(bs, ctx->original.id, bs_snapshot_origblob_open_cpl, ctx);
}
/* END spdk_bs_create_snapshot */

/* START spdk_bs_create_clone */

static void
bs_xattr_clone(void *arg, const char *name,
	       const void **value, size_t *value_len)
{
	assert(strncmp(name, BLOB_SNAPSHOT, sizeof(BLOB_SNAPSHOT)) == 0);

	struct spdk_blob *blob = (struct spdk_blob *)arg;
	*value = &blob->id;
	*value_len = sizeof(blob->id);
}

static void
bs_clone_newblob_open_cpl(void *cb_arg, struct spdk_blob *_blob, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob *clone = _blob;

	if (bserrno != 0) {
		/*
		 * The clone is on disk, but not in the snapshot's list of clones: fail the call
		 * and release the snapshot. The next load lists the clone.
		 */
		SPDK_ERRLOG("Cannot open the new clone 0x%" PRIx64 ": %d\n", ctx->new.id, bserrno);
		bs_clone_snapshot_origblob_cleanup(ctx, bserrno);
		return;
	}

	ctx->new.blob = clone;
	bs_blob_list_add(clone);

	spdk_blob_close(clone, bs_clone_snapshot_origblob_cleanup, ctx);
}

static void
bs_clone_newblob_create_cpl(void *cb_arg, spdk_blob_id blobid, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;

	if (bserrno != 0) {
		/* bs_create_blob() gave the id and its md page back: no clone, no id */
		bs_clone_snapshot_origblob_cleanup(ctx, bserrno);
		return;
	}

	ctx->new.id = blobid;
	ctx->cpl.u.blobid.blobid = blobid;
	spdk_bs_open_blob(ctx->original.blob->bs, blobid, bs_clone_newblob_open_cpl, ctx);
}

static void
bs_clone_origblob_open_cpl(void *cb_arg, struct spdk_blob *_blob, int bserrno)
{
	struct spdk_clone_snapshot_ctx	*ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob_opts		opts;
	struct spdk_blob_xattr_opts internal_xattrs;
	char *xattr_names[] = { BLOB_SNAPSHOT };

	if (bserrno != 0) {
		bs_clone_snapshot_cleanup_finish(ctx, bserrno);
		return;
	}

	ctx->original.blob = _blob;
	ctx->original.md_ro = _blob->md_ro;

	if (!_blob->data_ro || !_blob->md_ro) {
		SPDK_DEBUGLOG(blob, "Clone not from read-only blob\n");
		ctx->bserrno = -EINVAL;
		spdk_blob_close(_blob, bs_clone_snapshot_cleanup_finish, ctx);
		return;
	}

	if (_blob->locked_operation_in_progress) {
		SPDK_DEBUGLOG(blob, "Cannot create clone - another operation in progress\n");
		ctx->bserrno = -EBUSY;
		spdk_blob_close(_blob, bs_clone_snapshot_cleanup_finish, ctx);
		return;
	}

	_blob->locked_operation_in_progress = true;

	spdk_blob_opts_init(&opts, sizeof(opts));
	blob_xattrs_init(&internal_xattrs);

	opts.thin_provision = true;
	opts.num_clusters = spdk_blob_get_num_clusters(_blob);
	opts.use_extent_table = _blob->use_extent_table;
	if (ctx->xattrs) {
		memcpy(&opts.xattrs, ctx->xattrs, sizeof(*ctx->xattrs));
	}

	/* Set internal xattr BLOB_SNAPSHOT */
	internal_xattrs.count = 1;
	internal_xattrs.ctx = _blob;
	internal_xattrs.names = xattr_names;
	internal_xattrs.get_value = bs_xattr_clone;

	bs_create_blob(_blob->bs, &opts, &internal_xattrs,
		       bs_clone_newblob_create_cpl, ctx);
}

void
spdk_bs_create_clone(struct spdk_blob_store *bs, spdk_blob_id blobid,
		     const struct spdk_blob_xattr_opts *clone_xattrs,
		     spdk_blob_op_with_id_complete cb_fn, void *cb_arg)
{
	struct spdk_clone_snapshot_ctx	*ctx = calloc(1, sizeof(*ctx));

	if (!ctx) {
		cb_fn(cb_arg, SPDK_BLOBID_INVALID, -ENOMEM);
		return;
	}

	ctx->cpl.type = SPDK_BS_CPL_TYPE_BLOBID;
	ctx->cpl.u.blobid.cb_fn = cb_fn;
	ctx->cpl.u.blobid.cb_arg = cb_arg;
	ctx->cpl.u.blobid.blobid = SPDK_BLOBID_INVALID;
	ctx->bserrno = 0;
	ctx->xattrs = clone_xattrs;
	ctx->original.id = blobid;

	spdk_bs_open_blob(bs, ctx->original.id, bs_clone_origblob_open_cpl, ctx);
}

/* END spdk_bs_create_clone */

/* START spdk_bs_inflate_blob */

static void
bs_inflate_blob_set_parent_cpl(void *cb_arg, struct spdk_blob *_parent, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob *_blob = ctx->original.blob;

	if (bserrno != 0) {
		bs_clone_snapshot_origblob_cleanup(ctx, bserrno);
		return;
	}

	/* Temporarily override md_ro flag for MD modification */
	_blob->md_ro = false;

	bserrno = blob_set_xattr(_blob, BLOB_SNAPSHOT, &_parent->id, sizeof(spdk_blob_id), true);
	if (bserrno != 0) {
		bs_clone_snapshot_origblob_cleanup(ctx, bserrno);
		return;
	}

	assert(_parent != NULL);

	bs_blob_list_remove(_blob);
	_blob->parent_id = _parent->id;

	blob_back_bs_destroy(_blob);
	_blob->back_bs_dev = bs_create_blob_bs_dev(_parent);
	bs_blob_list_add(_blob);

	spdk_blob_sync_md(_blob, bs_clone_snapshot_origblob_cleanup, ctx);
}

static void
bs_inflate_blob_done(struct spdk_clone_snapshot_ctx *ctx)
{
	struct spdk_blob *_blob = ctx->original.blob;
	struct spdk_blob *_parent;

	if (ctx->allocate_all) {
		/* remove thin provisioning */
		bs_blob_list_remove(_blob);
		if (_blob->parent_id == SPDK_BLOBID_EXTERNAL_SNAPSHOT) {
			blob_remove_xattr(_blob, BLOB_EXTERNAL_SNAPSHOT_ID, true);
			_blob->invalid_flags &= ~SPDK_BLOB_EXTERNAL_SNAPSHOT;
		} else {
			blob_remove_xattr(_blob, BLOB_SNAPSHOT, true);
		}
		_blob->invalid_flags = _blob->invalid_flags & ~SPDK_BLOB_THIN_PROV;
		blob_back_bs_destroy(_blob);
		_blob->parent_id = SPDK_BLOBID_INVALID;
	} else {
		/* For now, esnap clones always have allocate_all set. */
		assert(!blob_is_esnap_clone(_blob));

		_parent = ((struct spdk_blob_bs_dev *)(_blob->back_bs_dev))->blob;
		if (_parent->parent_id != SPDK_BLOBID_INVALID) {
			/* We must change the parent of the inflated blob */
			spdk_bs_open_blob(_blob->bs, _parent->parent_id,
					  bs_inflate_blob_set_parent_cpl, ctx);
			return;
		}

		bs_blob_list_remove(_blob);
		_blob->parent_id = SPDK_BLOBID_INVALID;
		blob_back_bs_destroy(_blob);
		_blob->back_bs_dev = bs_create_zeroes_dev();
	}

	/* Temporarily override md_ro flag for MD modification */
	_blob->md_ro = false;
	blob_remove_xattr(_blob, BLOB_SNAPSHOT, true);
	_blob->state = SPDK_BLOB_STATE_DIRTY;

	spdk_blob_sync_md(_blob, bs_clone_snapshot_origblob_cleanup, ctx);
}

/* Check if cluster needs allocation */
static inline bool
bs_cluster_needs_allocation(struct spdk_blob *blob, uint64_t cluster, bool allocate_all)
{
	struct spdk_blob_bs_dev *b;

	assert(blob != NULL);

	if (blob->active.clusters[cluster] != 0) {
		/* Cluster is already allocated */
		return false;
	}

	if (blob->parent_id == SPDK_BLOBID_INVALID) {
		/* Blob have no parent blob */
		return allocate_all;
	}

	if (blob->parent_id == SPDK_BLOBID_EXTERNAL_SNAPSHOT) {
		return true;
	}

	b = (struct spdk_blob_bs_dev *)blob->back_bs_dev;
	return (allocate_all || b->blob->active.clusters[cluster] != 0);
}

static void
bs_inflate_blob_touch_next(void *cb_arg, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	struct spdk_blob *_blob = ctx->original.blob;
	struct spdk_bs_cpl cpl;
	spdk_bs_user_op_t *op;
	uint64_t offset;

	if (bserrno != 0) {
		bs_clone_snapshot_origblob_cleanup(ctx, bserrno);
		return;
	}

	for (; ctx->cluster < _blob->active.num_clusters; ctx->cluster++) {
		if (bs_cluster_needs_allocation(_blob, ctx->cluster, ctx->allocate_all)) {
			break;
		}
	}

	if (ctx->cluster < _blob->active.num_clusters) {
		offset = bs_cluster_to_lba(_blob->bs, ctx->cluster);

		/* We may safely increment a cluster before copying */
		ctx->cluster++;

		/* Use a dummy 0B read as a context for cluster copy */
		cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
		cpl.u.blob_basic.cb_fn = bs_inflate_blob_touch_next;
		cpl.u.blob_basic.cb_arg = ctx;

		op = bs_user_op_alloc(ctx->channel, &cpl, SPDK_BLOB_READ, _blob,
				      NULL, 0, offset, 0);
		if (!op) {
			bs_clone_snapshot_origblob_cleanup(ctx, -ENOMEM);
			return;
		}

		bs_allocate_and_copy_cluster(_blob, ctx->channel, offset, op);
	} else {
		bs_inflate_blob_done(ctx);
	}
}

static void
bs_inflate_blob_open_cpl(void *cb_arg, struct spdk_blob *_blob, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = (struct spdk_clone_snapshot_ctx *)cb_arg;
	uint64_t clusters_needed;
	uint64_t i;

	if (bserrno != 0) {
		bs_clone_snapshot_cleanup_finish(ctx, bserrno);
		return;
	}

	ctx->original.blob = _blob;
	ctx->original.md_ro = _blob->md_ro;

	if (_blob->locked_operation_in_progress) {
		SPDK_DEBUGLOG(blob, "Cannot inflate blob - another operation in progress\n");
		ctx->bserrno = -EBUSY;
		spdk_blob_close(_blob, bs_clone_snapshot_cleanup_finish, ctx);
		return;
	}

	_blob->locked_operation_in_progress = true;

	switch (_blob->parent_id) {
	case SPDK_BLOBID_INVALID:
		if (!ctx->allocate_all) {
			/* This blob has no parent, so we cannot decouple it. */
			SPDK_ERRLOG("Cannot decouple parent of blob with no parent.\n");
			bs_clone_snapshot_origblob_cleanup(ctx, -EINVAL);
			return;
		}
		break;
	case SPDK_BLOBID_EXTERNAL_SNAPSHOT:
		/*
		 * It would be better to rely on back_bs_dev->is_zeroes(), to determine which
		 * clusters require allocation. Until there is a blobstore consumer that
		 * uses esnaps with an spdk_bs_dev that implements a useful is_zeroes() it is not
		 * worth the effort.
		 */
		ctx->allocate_all = true;
		break;
	default:
		break;
	}

	if (spdk_blob_is_thin_provisioned(_blob) == false) {
		/* This is not thin provisioned blob. No need to inflate. */
		bs_clone_snapshot_origblob_cleanup(ctx, 0);
		return;
	}

	/* Do two passes - one to verify that we can obtain enough clusters
	 * and another to actually claim them.
	 */
	clusters_needed = 0;
	for (i = 0; i < _blob->active.num_clusters; i++) {
		if (bs_cluster_needs_allocation(_blob, i, ctx->allocate_all)) {
			clusters_needed++;
		}
	}

	if (clusters_needed > _blob->bs->num_free_clusters) {
		/* Not enough free clusters. Cannot satisfy the request. */
		bs_clone_snapshot_origblob_cleanup(ctx, -ENOSPC);
		return;
	}

	ctx->cluster = 0;
	bs_inflate_blob_touch_next(ctx, 0);
}

static void
bs_inflate_blob(struct spdk_blob_store *bs, struct spdk_io_channel *channel,
		spdk_blob_id blobid, bool allocate_all, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct spdk_clone_snapshot_ctx *ctx = calloc(1, sizeof(*ctx));

	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}
	ctx->cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	ctx->cpl.u.bs_basic.cb_fn = cb_fn;
	ctx->cpl.u.bs_basic.cb_arg = cb_arg;
	ctx->bserrno = 0;
	ctx->original.id = blobid;
	ctx->channel = channel;
	ctx->allocate_all = allocate_all;

	spdk_bs_open_blob(bs, ctx->original.id, bs_inflate_blob_open_cpl, ctx);
}

void
spdk_bs_inflate_blob(struct spdk_blob_store *bs, struct spdk_io_channel *channel,
		     spdk_blob_id blobid, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	bs_inflate_blob(bs, channel, blobid, true, cb_fn, cb_arg);
}

void
spdk_bs_blob_decouple_parent(struct spdk_blob_store *bs, struct spdk_io_channel *channel,
			     spdk_blob_id blobid, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	bs_inflate_blob(bs, channel, blobid, false, cb_fn, cb_arg);
}
/* END spdk_bs_inflate_blob */

/* START spdk_bs_blob_hydrate_range */

/*
 * Whether hydrating cluster `cluster` of `blob` allocates it: the blob does not map it, and the
 * parent range it reads is valid and not zeroes. This is the test bs_allocate_and_copy_cluster()
 * makes between copying the parent's data and not copying: a cluster whose parent range reads
 * zeroes is left unallocated, so that hydration never maps a cluster without filling it (without
 * zero-on-allocate it would show what a deleted blob left there). An external snapshot over a
 * bdev never reports zeroes (bdev_blob_is_zeroes()), so every unmapped cluster of an esnap
 * clone qualifies.
 */
static bool
bs_cluster_needs_hydration(struct spdk_blob *blob, uint64_t cluster)
{
	struct spdk_bs_dev *back_bs_dev = blob->back_bs_dev;
	uint64_t lba, lba_count;

	if (blob->active.clusters[cluster] != 0) {
		return false;
	}

	lba = bs_dev_io_unit_to_lba(blob, back_bs_dev, cluster * bs_io_units_per_cluster(blob));
	lba_count = bs_dev_byte_to_lba(back_bs_dev, blob->bs->cluster_sz);

	return back_bs_dev->is_range_valid(back_bs_dev, lba, lba_count) &&
	       !back_bs_dev->is_zeroes(back_bs_dev, lba, lba_count);
}

/*
 * One step of a hydrate: find the next cluster of the range that needs hydration, and hand a
 * 0-byte read op for it to bs_allocate_and_copy_cluster(), as inflate does
 * (bs_inflate_blob_touch_next()). It allocates a cluster, copies the parent's data into it, and
 * maps it with the conditional insert a first write uses, so a concurrent write to the same
 * cluster, on any channel and in either order, is never lost: the loser of the insert gives its
 * cluster back, and a write that loses is re-executed on the winner's cluster.
 *
 * Unlike inflate, ctx->cluster is not advanced before the step. When the channel already has an
 * allocation in flight, bs_allocate_and_copy_cluster() queues the op in need_cluster_alloc, and
 * when the op is re-executed it is a plain read of length 0, which blob_request_submit_op()
 * completes at once without allocating. Inflate then goes on with the next cluster and leaves
 * this one unmapped. Here the next step looks at the same cluster again: mapped (by this step,
 * or by a write that won the insert), or still unmapped and tried again. Nothing unmaps a
 * cluster of the blob while the operation lock is held (an unmap does not free clusters then),
 * so every step that comes back maps its cluster, or waited behind an allocation or a freeze
 * that has ended since. The op's completion, bs_hydrate_blob_step_done(), takes the next step
 * only after the ops queued behind it.
 */
static void bs_hydrate_blob_step_done(void *cb_arg, int bserrno);

static void
bs_hydrate_blob_next(void *cb_arg, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = cb_arg;
	struct spdk_blob *blob = ctx->original.blob;
	struct spdk_bs_channel *ch = spdk_io_channel_get_ctx(ctx->channel);
	struct spdk_bs_cpl cpl;
	spdk_bs_user_op_t *op;
	uint64_t offset;

	if (bserrno != 0) {
		bs_clone_snapshot_origblob_cleanup(ctx, bserrno);
		return;
	}

	while (ctx->cluster < ctx->end_cluster && !bs_cluster_needs_hydration(blob, ctx->cluster)) {
		ctx->cluster++;
	}
	if (ctx->cluster == ctx->end_cluster) {
		bs_clone_snapshot_origblob_cleanup(ctx, 0);
		return;
	}

	offset = ctx->cluster * bs_io_units_per_cluster(blob);

	/* Use a dummy 0B read as a context for cluster copy */
	cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	cpl.u.blob_basic.cb_fn = bs_hydrate_blob_step_done;
	cpl.u.blob_basic.cb_arg = ctx;

	op = bs_user_op_alloc(ctx->channel, &cpl, SPDK_BLOB_READ, blob, NULL, 0, offset, 0);
	if (op == NULL) {
		bs_clone_snapshot_origblob_cleanup(ctx, -ENOMEM);
		return;
	}

	if (blob->frozen_refcnt) {
		/*
		 * No allocation may start on a frozen blob: queue the step as
		 * blob_request_submit_op_single() queues a write. The unfreeze re-executes it, a
		 * read of length 0, and the next step looks at the cluster again. The operation
		 * lock excludes every freeze but that of spdk_blob_set_esnap_bs_dev().
		 */
		TAILQ_INSERT_TAIL(&ch->queued_io, op, link);
		return;
	}

	bs_allocate_and_copy_cluster(blob, ctx->channel, offset, op);
}

static void
bs_hydrate_blob_next_msg(void *cb_arg)
{
	bs_hydrate_blob_next(cb_arg, 0);
}

/*
 * The completion of a step's op. The op that started an allocation is the head of the channel's
 * need_cluster_alloc, and when the allocation ends, blob_allocate_and_copy_cluster_cpl()
 * re-executes it first, then the ops queued behind it (a queued_io op is likewise re-executed
 * first at an unfreeze when it came first); re-executed, the step's op is a read of length 0
 * and completes at once, from that loop. Were the next step taken here, it would start the next
 * allocation before the loop reached the other ops, and each of them that needs an allocation
 * of its own (a write to an unmapped cluster, outside the range or ahead of the hydrate in it)
 * would queue behind that allocation again, and so on until the whole range was done: every
 * such write on the hydrate's channel would wait for the whole hydrate (a write on another
 * thread has a channel of its own). So the next step is a message to this thread, taken after
 * the loop: it queues behind the allocation of the first of those ops, if any, and the hydrate
 * and the writes take turns.
 */
static void
bs_hydrate_blob_step_done(void *cb_arg, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		bs_hydrate_blob_next(ctx, bserrno);
		return;
	}

	/* spdk_thread_send_msg() aborts rather than fail */
	spdk_thread_send_msg(spdk_get_thread(), bs_hydrate_blob_next_msg, ctx);
}

static void
bs_hydrate_blob_open_cpl(void *cb_arg, struct spdk_blob *blob, int bserrno)
{
	struct spdk_clone_snapshot_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		bs_clone_snapshot_cleanup_finish(ctx, bserrno);
		return;
	}

	assert(spdk_io_channel_get_thread(ctx->channel) == spdk_get_thread());

	ctx->original.blob = blob;
	ctx->original.md_ro = blob->md_ro;

	if (blob->locked_operation_in_progress) {
		SPDK_DEBUGLOG(blob, "Cannot hydrate blob 0x%" PRIx64
			      " - another operation in progress\n", blob->id);
		ctx->bserrno = -EBUSY;
	} else if (blob->parent_id == SPDK_BLOBID_INVALID) {
		SPDK_DEBUGLOG(blob, "Cannot hydrate blob 0x%" PRIx64 " - it has no parent\n",
			      blob->id);
		ctx->bserrno = -EINVAL;
	} else if (blob->data_ro) {
		SPDK_DEBUGLOG(blob, "Cannot hydrate blob 0x%" PRIx64 " - it is read-only\n",
			      blob->id);
		ctx->bserrno = -EPERM;
	} else if (blob->back_bs_dev == NULL || spdk_blob_is_degraded(blob)) {
		SPDK_DEBUGLOG(blob, "Cannot hydrate blob 0x%" PRIx64 " - its parent is missing\n",
			      blob->id);
		ctx->bserrno = -ENODEV;
	} else if (ctx->end_cluster > blob->active.num_clusters) {
		SPDK_DEBUGLOG(blob, "Cannot hydrate blob 0x%" PRIx64 " - range past its end\n",
			      blob->id);
		ctx->bserrno = -EINVAL;
	}
	if (ctx->bserrno != 0) {
		/* Refused before the lock is taken: bs_clone_snapshot_origblob_cleanup() would
		 * clear the lock of the operation that holds it. */
		spdk_blob_close(blob, bs_clone_snapshot_cleanup_finish, ctx);
		return;
	}

	blob->locked_operation_in_progress = true;
	bs_hydrate_blob_next(ctx, 0);
}

void
spdk_bs_blob_hydrate_range(struct spdk_blob_store *bs, struct spdk_io_channel *channel,
			   spdk_blob_id blobid, uint64_t start_cluster, uint64_t num_clusters,
			   spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct spdk_clone_snapshot_ctx *ctx;

	if (num_clusters == 0 || start_cluster + num_clusters < start_cluster) {
		cb_fn(cb_arg, -EINVAL);
		return;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}
	ctx->cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	ctx->cpl.u.blob_basic.cb_fn = cb_fn;
	ctx->cpl.u.blob_basic.cb_arg = cb_arg;
	ctx->bserrno = 0;
	ctx->original.id = blobid;
	ctx->channel = channel;
	ctx->cluster = start_cluster;
	ctx->end_cluster = start_cluster + num_clusters;

	spdk_bs_open_blob(bs, ctx->original.id, bs_hydrate_blob_open_cpl, ctx);
}
/* END spdk_bs_blob_hydrate_range */

/* START spdk_bs_blob_shallow_copy */

struct shallow_copy_ctx {
	struct spdk_bs_cpl cpl;
	int bserrno;

	/* Blob source for copy */
	struct spdk_blob_store *bs;
	spdk_blob_id blobid;
	struct spdk_blob *blob;
	struct spdk_io_channel *blob_channel;

	/* Destination device for copy */
	struct spdk_bs_dev *ext_dev;
	struct spdk_io_channel *ext_channel;

	/* Current cluster for copy operation */
	uint64_t cluster;

	/* Buffer for blob reading */
	uint8_t *read_buff;

	/* Struct for external device writing */
	struct spdk_bs_dev_cb_args ext_args;

	/* Actual number of copied clusters */
	uint64_t copied_clusters_count;

	/* Status callback for updates about the ongoing operation */
	spdk_blob_shallow_copy_status status_cb;

	/* Argument passed to function status_cb */
	void *status_cb_arg;
};

static void
bs_shallow_copy_cleanup_finish(void *cb_arg, int bserrno)
{
	struct shallow_copy_ctx *ctx = cb_arg;
	struct spdk_bs_cpl *cpl = &ctx->cpl;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 " shallow copy, cleanup error %d\n", ctx->blob->id, bserrno);
		ctx->bserrno = bserrno;
	}

	ctx->ext_dev->destroy_channel(ctx->ext_dev, ctx->ext_channel);
	spdk_free(ctx->read_buff);

	cpl->u.blob_basic.cb_fn(cpl->u.blob_basic.cb_arg, ctx->bserrno);

	free(ctx);
}

static void
bs_shallow_copy_bdev_write_cpl(struct spdk_io_channel *channel, void *cb_arg, int bserrno)
{
	struct shallow_copy_ctx *ctx = cb_arg;
	struct spdk_blob *_blob = ctx->blob;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 " shallow copy, ext dev write error %d\n", ctx->blob->id, bserrno);
		ctx->bserrno = bserrno;
		_blob->locked_operation_in_progress = false;
		spdk_blob_close(_blob, bs_shallow_copy_cleanup_finish, ctx);
		return;
	}

	ctx->cluster++;
	if (ctx->status_cb) {
		ctx->copied_clusters_count++;
		ctx->status_cb(ctx->copied_clusters_count, ctx->status_cb_arg);
	}

	bs_shallow_copy_cluster_find_next(ctx);
}

static void
bs_shallow_copy_blob_read_cpl(void *cb_arg, int bserrno)
{
	struct shallow_copy_ctx *ctx = cb_arg;
	struct spdk_bs_dev *ext_dev = ctx->ext_dev;
	struct spdk_blob *_blob = ctx->blob;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 " shallow copy, blob read error %d\n", ctx->blob->id, bserrno);
		ctx->bserrno = bserrno;
		_blob->locked_operation_in_progress = false;
		spdk_blob_close(_blob, bs_shallow_copy_cleanup_finish, ctx);
		return;
	}

	ctx->ext_args.channel = ctx->ext_channel;
	ctx->ext_args.cb_fn = bs_shallow_copy_bdev_write_cpl;
	ctx->ext_args.cb_arg = ctx;

	ext_dev->write(ext_dev, ctx->ext_channel, ctx->read_buff,
		       bs_cluster_to_lba(_blob->bs, ctx->cluster),
		       bs_dev_byte_to_lba(_blob->bs->dev, _blob->bs->cluster_sz),
		       &ctx->ext_args);
}

static void
bs_shallow_copy_cluster_find_next(void *cb_arg)
{
	struct shallow_copy_ctx *ctx = cb_arg;
	struct spdk_blob *_blob = ctx->blob;

	while (ctx->cluster < _blob->active.num_clusters) {
		if (_blob->active.clusters[ctx->cluster] != 0) {
			break;
		}

		ctx->cluster++;
	}

	if (ctx->cluster < _blob->active.num_clusters) {
		blob_request_submit_op_single(ctx->blob_channel, _blob, ctx->read_buff,
					      bs_cluster_to_lba(_blob->bs, ctx->cluster),
					      bs_dev_byte_to_lba(_blob->bs->dev, _blob->bs->cluster_sz),
					      bs_shallow_copy_blob_read_cpl, ctx, SPDK_BLOB_READ);
	} else {
		_blob->locked_operation_in_progress = false;
		spdk_blob_close(_blob, bs_shallow_copy_cleanup_finish, ctx);
	}
}

static void
bs_shallow_copy_blob_open_cpl(void *cb_arg, struct spdk_blob *_blob, int bserrno)
{
	struct shallow_copy_ctx *ctx = cb_arg;
	struct spdk_bs_dev *ext_dev = ctx->ext_dev;
	uint32_t blob_block_size;
	uint64_t blob_total_size;

	if (bserrno != 0) {
		SPDK_ERRLOG("Shallow copy blob open error %d\n", bserrno);
		ctx->bserrno = bserrno;
		bs_shallow_copy_cleanup_finish(ctx, 0);
		return;
	}

	if (!spdk_blob_is_read_only(_blob)) {
		SPDK_ERRLOG("blob 0x%" PRIx64 " shallow copy, blob must be read only\n", _blob->id);
		ctx->bserrno = -EPERM;
		spdk_blob_close(_blob, bs_shallow_copy_cleanup_finish, ctx);
		return;
	}

	blob_block_size = _blob->bs->dev->blocklen;
	blob_total_size = spdk_blob_get_num_clusters(_blob) * spdk_bs_get_cluster_size(_blob->bs);

	if (blob_total_size > ext_dev->blockcnt * ext_dev->blocklen) {
		SPDK_ERRLOG("blob 0x%" PRIx64 " shallow copy, external device must have at least blob size\n",
			    _blob->id);
		ctx->bserrno = -EINVAL;
		spdk_blob_close(_blob, bs_shallow_copy_cleanup_finish, ctx);
		return;
	}

	if (blob_block_size % ext_dev->blocklen != 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 " shallow copy, external device block size is not compatible with \
blobstore block size\n", _blob->id);
		ctx->bserrno = -EINVAL;
		spdk_blob_close(_blob, bs_shallow_copy_cleanup_finish, ctx);
		return;
	}

	ctx->blob = _blob;

	if (_blob->locked_operation_in_progress) {
		SPDK_DEBUGLOG(blob, "blob 0x%" PRIx64 " shallow copy - another operation in progress\n", _blob->id);
		ctx->bserrno = -EBUSY;
		spdk_blob_close(_blob, bs_shallow_copy_cleanup_finish, ctx);
		return;
	}

	_blob->locked_operation_in_progress = true;

	ctx->cluster = 0;
	bs_shallow_copy_cluster_find_next(ctx);
}

int
spdk_bs_blob_shallow_copy(struct spdk_blob_store *bs, struct spdk_io_channel *channel,
			  spdk_blob_id blobid, struct spdk_bs_dev *ext_dev,
			  spdk_blob_shallow_copy_status status_cb_fn, void *status_cb_arg,
			  spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct shallow_copy_ctx *ctx;
	struct spdk_io_channel *ext_channel;

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		return -ENOMEM;
	}

	ctx->bs = bs;
	ctx->blobid = blobid;
	ctx->cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	ctx->cpl.u.bs_basic.cb_fn = cb_fn;
	ctx->cpl.u.bs_basic.cb_arg = cb_arg;
	ctx->bserrno = 0;
	ctx->blob_channel = channel;
	ctx->status_cb = status_cb_fn;
	ctx->status_cb_arg = status_cb_arg;
	ctx->read_buff = spdk_malloc(bs->cluster_sz, bs->dev->blocklen, NULL,
				     SPDK_ENV_LCORE_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->read_buff) {
		free(ctx);
		return -ENOMEM;
	}

	ext_channel = ext_dev->create_channel(ext_dev);
	if (!ext_channel) {
		spdk_free(ctx->read_buff);
		free(ctx);
		return -ENOMEM;
	}
	ctx->ext_dev = ext_dev;
	ctx->ext_channel = ext_channel;

	spdk_bs_open_blob(ctx->bs, ctx->blobid, bs_shallow_copy_blob_open_cpl, ctx);

	return 0;
}
/* END spdk_bs_blob_shallow_copy */

/* START spdk_bs_blob_set_parent */

struct set_parent_ctx {
	struct spdk_blob_store *bs;
	int			bserrno;
	spdk_bs_op_complete	cb_fn;
	void			*cb_arg;

	struct spdk_blob	*blob;
	bool			blob_md_ro;

	struct blob_parent	parent;
};

static void
bs_set_parent_cleanup_finish(void *cb_arg, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;

	assert(ctx != NULL);

	if (bserrno != 0) {
		SPDK_ERRLOG("blob set parent finish error %d\n", bserrno);
		if (ctx->bserrno == 0) {
			ctx->bserrno = bserrno;
		}
	}

	ctx->cb_fn(ctx->cb_arg, ctx->bserrno);

	free(ctx);
}

static void
bs_set_parent_close_snapshot(void *cb_arg, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;

	if (ctx->bserrno != 0) {
		spdk_blob_close(ctx->parent.u.snapshot.blob, bs_set_parent_cleanup_finish, ctx);
		return;
	}

	if (bserrno != 0) {
		SPDK_ERRLOG("blob close error %d\n", bserrno);
		ctx->bserrno = bserrno;
	}

	bs_set_parent_cleanup_finish(ctx, ctx->bserrno);
}

static void
bs_set_parent_close_blob(void *cb_arg, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;
	struct spdk_blob *blob = ctx->blob;
	struct spdk_blob *snapshot = ctx->parent.u.snapshot.blob;

	if (bserrno != 0 && ctx->bserrno == 0) {
		SPDK_ERRLOG("error %d in metadata sync\n", bserrno);
		ctx->bserrno = bserrno;
	}

	/* Revert md_ro to original state */
	blob->md_ro = ctx->blob_md_ro;

	blob->locked_operation_in_progress = false;
	snapshot->locked_operation_in_progress = false;

	spdk_blob_close(blob, bs_set_parent_close_snapshot, ctx);
}

static void
bs_set_parent_set_back_bs_dev_done(void *cb_arg, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;
	struct spdk_blob *blob = ctx->blob;

	if (bserrno != 0) {
		SPDK_ERRLOG("error %d setting back_bs_dev\n", bserrno);
		ctx->bserrno = bserrno;
		bs_set_parent_close_blob(ctx, bserrno);
		return;
	}

	spdk_blob_sync_md(blob, bs_set_parent_close_blob, ctx);
}

static int
bs_set_parent_refs(struct spdk_blob *blob, struct blob_parent *parent)
{
	int rc;

	bs_blob_list_remove(blob);

	rc = blob_set_xattr(blob, BLOB_SNAPSHOT, &parent->u.snapshot.id, sizeof(spdk_blob_id), true);
	if (rc != 0) {
		SPDK_ERRLOG("error %d setting snapshot xattr\n", rc);
		return rc;
	}
	blob->parent_id = parent->u.snapshot.id;

	if (blob_is_esnap_clone(blob)) {
		/* Remove the xattr that references the external snapshot */
		blob->invalid_flags &= ~SPDK_BLOB_EXTERNAL_SNAPSHOT;
		blob_remove_xattr(blob, BLOB_EXTERNAL_SNAPSHOT_ID, true);
	}

	bs_blob_list_add(blob);

	return 0;
}

static void
bs_set_parent_snapshot_open_cpl(void *cb_arg, struct spdk_blob *snapshot, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;
	struct spdk_blob *blob = ctx->blob;
	struct spdk_bs_dev *back_bs_dev;

	if (bserrno != 0) {
		SPDK_ERRLOG("snapshot open error %d\n", bserrno);
		ctx->bserrno = bserrno;
		spdk_blob_close(blob, bs_set_parent_cleanup_finish, ctx);
		return;
	}

	ctx->parent.u.snapshot.blob = snapshot;
	ctx->parent.u.snapshot.id = snapshot->id;

	if (!spdk_blob_is_snapshot(snapshot)) {
		SPDK_ERRLOG("parent blob is not a snapshot\n");
		ctx->bserrno = -EINVAL;
		spdk_blob_close(blob, bs_set_parent_close_snapshot, ctx);
		return;
	}

	if (blob->active.num_clusters != snapshot->active.num_clusters) {
		SPDK_ERRLOG("parent blob has a number of clusters different from child's ones\n");
		ctx->bserrno = -EINVAL;
		spdk_blob_close(blob, bs_set_parent_close_snapshot, ctx);
		return;
	}

	if (blob->locked_operation_in_progress || snapshot->locked_operation_in_progress) {
		SPDK_ERRLOG("cannot set parent of blob, another operation in progress\n");
		ctx->bserrno = -EBUSY;
		spdk_blob_close(blob, bs_set_parent_close_snapshot, ctx);
		return;
	}

	blob->locked_operation_in_progress = true;
	snapshot->locked_operation_in_progress = true;

	/* Temporarily override md_ro flag for MD modification */
	blob->md_ro = false;

	back_bs_dev = bs_create_blob_bs_dev(snapshot);

	blob_set_back_bs_dev(blob, back_bs_dev, bs_set_parent_refs, &ctx->parent,
			     bs_set_parent_set_back_bs_dev_done,
			     ctx);
}

static void
bs_set_parent_blob_open_cpl(void *cb_arg, struct spdk_blob *blob, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob open error %d\n", bserrno);
		ctx->bserrno = bserrno;
		bs_set_parent_cleanup_finish(ctx, 0);
		return;
	}

	if (!spdk_blob_is_thin_provisioned(blob)) {
		SPDK_ERRLOG("blob is not thin-provisioned\n");
		ctx->bserrno = -EINVAL;
		spdk_blob_close(blob, bs_set_parent_cleanup_finish, ctx);
		return;
	}

	ctx->blob = blob;
	ctx->blob_md_ro = blob->md_ro;

	spdk_bs_open_blob(ctx->bs, ctx->parent.u.snapshot.id, bs_set_parent_snapshot_open_cpl, ctx);
}

void
spdk_bs_blob_set_parent(struct spdk_blob_store *bs, spdk_blob_id blob_id,
			spdk_blob_id snapshot_id, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct set_parent_ctx *ctx;

	if (snapshot_id == SPDK_BLOBID_INVALID) {
		SPDK_ERRLOG("snapshot id not valid\n");
		cb_fn(cb_arg, -EINVAL);
		return;
	}

	if (blob_id == snapshot_id) {
		SPDK_ERRLOG("blob id and snapshot id cannot be the same\n");
		cb_fn(cb_arg, -EINVAL);
		return;
	}

	if (spdk_blob_get_parent_snapshot(bs, blob_id) == snapshot_id) {
		SPDK_NOTICELOG("snapshot is already the parent of blob\n");
		cb_fn(cb_arg, -EEXIST);
		return;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->bs = bs;
	ctx->parent.u.snapshot.id = snapshot_id;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->bserrno = 0;

	spdk_bs_open_blob(bs, blob_id, bs_set_parent_blob_open_cpl, ctx);
}
/* END spdk_bs_blob_set_parent */

/* START spdk_bs_blob_set_external_parent */

static void
bs_set_external_parent_cleanup_finish(void *cb_arg, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob set external parent finish error %d\n", bserrno);
		if (ctx->bserrno == 0) {
			ctx->bserrno = bserrno;
		}
	}

	ctx->cb_fn(ctx->cb_arg, ctx->bserrno);

	free(ctx->parent.u.esnap.id);
	free(ctx);
}

static void
bs_set_external_parent_close_blob(void *cb_arg, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;
	struct spdk_blob *blob = ctx->blob;

	if (bserrno != 0 && ctx->bserrno == 0) {
		SPDK_ERRLOG("error %d in metadata sync\n", bserrno);
		ctx->bserrno = bserrno;
	}

	/* Revert md_ro to original state */
	blob->md_ro = ctx->blob_md_ro;

	blob->locked_operation_in_progress = false;

	spdk_blob_close(blob, bs_set_external_parent_cleanup_finish, ctx);
}

static void
bs_set_external_parent_unfrozen(void *cb_arg, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;
	struct spdk_blob *blob = ctx->blob;

	if (bserrno != 0) {
		SPDK_ERRLOG("error %d setting back_bs_dev\n", bserrno);
		ctx->bserrno = bserrno;
		bs_set_external_parent_close_blob(ctx, bserrno);
		return;
	}

	spdk_blob_sync_md(blob, bs_set_external_parent_close_blob, ctx);
}

static int
bs_set_external_parent_refs(struct spdk_blob *blob, struct blob_parent *parent)
{
	int rc;

	bs_blob_list_remove(blob);

	if (spdk_blob_is_clone(blob)) {
		/* Remove the xattr that references the snapshot */
		blob->parent_id = SPDK_BLOBID_INVALID;
		blob_remove_xattr(blob, BLOB_SNAPSHOT, true);
	}

	rc = blob_set_xattr(blob, BLOB_EXTERNAL_SNAPSHOT_ID, parent->u.esnap.id,
			    parent->u.esnap.id_len, true);
	if (rc != 0) {
		SPDK_ERRLOG("error %d setting external snapshot xattr\n", rc);
		return rc;
	}
	blob->invalid_flags |= SPDK_BLOB_EXTERNAL_SNAPSHOT;
	blob->parent_id = SPDK_BLOBID_EXTERNAL_SNAPSHOT;

	bs_blob_list_add(blob);

	return 0;
}

static void
bs_set_external_parent_blob_open_cpl(void *cb_arg, struct spdk_blob *blob, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;
	const void *esnap_id;
	size_t esnap_id_len;
	int rc;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob open error %d\n", bserrno);
		ctx->bserrno = bserrno;
		bs_set_parent_cleanup_finish(ctx, 0);
		return;
	}

	ctx->blob = blob;
	ctx->blob_md_ro = blob->md_ro;

	rc = spdk_blob_get_esnap_id(blob, &esnap_id, &esnap_id_len);
	if (rc == 0 && esnap_id != NULL && esnap_id_len == ctx->parent.u.esnap.id_len &&
	    memcmp(esnap_id, ctx->parent.u.esnap.id, esnap_id_len) == 0) {
		SPDK_ERRLOG("external snapshot is already the parent of blob\n");
		ctx->bserrno = -EEXIST;
		goto error;
	}

	if (!spdk_blob_is_thin_provisioned(blob)) {
		SPDK_ERRLOG("blob is not thin-provisioned\n");
		ctx->bserrno = -EINVAL;
		goto error;
	}

	if (blob->locked_operation_in_progress) {
		SPDK_ERRLOG("cannot set external parent of blob, another operation in progress\n");
		ctx->bserrno = -EBUSY;
		goto error;
	}

	blob->locked_operation_in_progress = true;

	/* Temporarily override md_ro flag for MD modification */
	blob->md_ro = false;

	blob_set_back_bs_dev(blob, ctx->parent.u.esnap.back_bs_dev, bs_set_external_parent_refs,
			     &ctx->parent, bs_set_external_parent_unfrozen, ctx);
	return;

error:
	spdk_blob_close(blob, bs_set_external_parent_cleanup_finish, ctx);
}

void
spdk_bs_blob_set_external_parent(struct spdk_blob_store *bs, spdk_blob_id blob_id,
				 struct spdk_bs_dev *esnap_bs_dev, const void *esnap_id,
				 uint32_t esnap_id_len, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct set_parent_ctx *ctx;
	uint64_t esnap_dev_size, cluster_sz;

	if (sizeof(blob_id) == esnap_id_len && memcmp(&blob_id, esnap_id, sizeof(blob_id)) == 0) {
		SPDK_ERRLOG("blob id and external snapshot id cannot be the same\n");
		cb_fn(cb_arg, -EINVAL);
		return;
	}

	esnap_dev_size = esnap_bs_dev->blockcnt * esnap_bs_dev->blocklen;
	cluster_sz = spdk_bs_get_cluster_size(bs);
	if ((esnap_dev_size % cluster_sz) != 0) {
		SPDK_ERRLOG("Esnap device size %" PRIu64 " is not an integer multiple of "
			    "cluster size %" PRIu64 "\n", esnap_dev_size, cluster_sz);
		cb_fn(cb_arg, -EINVAL);
		return;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->parent.u.esnap.id = calloc(1, esnap_id_len);
	if (!ctx->parent.u.esnap.id) {
		free(ctx);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->bs = bs;
	ctx->parent.u.esnap.back_bs_dev = esnap_bs_dev;
	memcpy(ctx->parent.u.esnap.id, esnap_id, esnap_id_len);
	ctx->parent.u.esnap.id_len = esnap_id_len;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->bserrno = 0;

	spdk_bs_open_blob(bs, blob_id, bs_set_external_parent_blob_open_cpl, ctx);
}
/* END spdk_bs_blob_set_external_parent */

/* START spdk_blob_resize */
struct spdk_bs_resize_ctx {
	spdk_blob_op_complete cb_fn;
	void *cb_arg;
	struct spdk_blob *blob;
	uint64_t sz;
	int rc;
};

static void
bs_resize_unfreeze_cpl(void *cb_arg, int rc)
{
	struct spdk_bs_resize_ctx *ctx = (struct spdk_bs_resize_ctx *)cb_arg;

	if (rc != 0) {
		SPDK_ERRLOG("Unfreeze failed, rc=%d\n", rc);
	}

	if (ctx->rc != 0) {
		SPDK_ERRLOG("Unfreeze failed, ctx->rc=%d\n", ctx->rc);
		rc = ctx->rc;
	}

	ctx->blob->locked_operation_in_progress = false;

	ctx->cb_fn(ctx->cb_arg, rc);
	free(ctx);
}

static void
bs_resize_freeze_cpl(void *cb_arg, int rc)
{
	struct spdk_bs_resize_ctx *ctx = (struct spdk_bs_resize_ctx *)cb_arg;

	if (rc != 0) {
		ctx->blob->locked_operation_in_progress = false;
		ctx->cb_fn(ctx->cb_arg, rc);
		free(ctx);
		return;
	}

	ctx->rc = blob_resize(ctx->blob, ctx->sz);

	blob_unfreeze_io(ctx->blob, bs_resize_unfreeze_cpl, ctx);
}

void
spdk_blob_resize(struct spdk_blob *blob, uint64_t sz, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct spdk_bs_resize_ctx *ctx;

	blob_verify_md_op(blob);

	SPDK_DEBUGLOG(blob, "Resizing blob 0x%" PRIx64 " to %" PRIu64 " clusters\n", blob->id, sz);

	if (blob->md_ro) {
		cb_fn(cb_arg, -EPERM);
		return;
	}

	if (sz == blob->active.num_clusters) {
		cb_fn(cb_arg, 0);
		return;
	}

	if (blob->locked_operation_in_progress) {
		cb_fn(cb_arg, -EBUSY);
		return;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	blob->locked_operation_in_progress = true;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->blob = blob;
	ctx->sz = sz;
	blob_freeze_io(blob, bs_resize_freeze_cpl, ctx);
}

/* END spdk_blob_resize */


/* START spdk_bs_delete_blob */

static void
bs_delete_close_cpl(void *cb_arg, int bserrno)
{
	spdk_bs_sequence_t *seq = cb_arg;

	bs_sequence_finish(seq, bserrno);
}

static void
bs_delete_persist_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob *blob = cb_arg;

	if (bserrno != 0) {
		/*
		 * We already removed this blob from the blobstore tailq, so
		 *  we need to free it here since this is the last reference
		 *  to it.
		 */
		blob_free(blob);
		bs_delete_close_cpl(seq, bserrno);
		return;
	}

	/*
	 * This will immediately decrement the ref_count and call
	 *  the completion routine since the metadata state is clean.
	 *  By calling spdk_blob_close, we reduce the number of call
	 *  points into code that touches the blob->open_ref count
	 *  and the blobstore's blob list.
	 */
	spdk_blob_close(blob, bs_delete_close_cpl, seq);
}

struct delete_snapshot_ctx {
	struct spdk_blob_list *parent_snapshot_entry;
	struct spdk_blob *snapshot;
	struct spdk_blob_md_page *page;
	bool snapshot_md_ro;
	struct spdk_blob *clone;
	bool clone_md_ro;
	/* I/O to the clone is frozen by this delete. */
	bool clone_frozen;
	/* The clone's back_bs_dev (reading through the snapshot) and BLOB_SNAPSHOT
	 * xattr from before its parent was switched, kept until the clone's md is
	 * synced so that a failure can put them back: delete_snapshot_revert_clone(). */
	struct spdk_bs_dev *clone_back_bs_dev;
	struct spdk_xattr *clone_snapshot_xattr;
	spdk_blob_op_with_handle_complete cb_fn;
	void *cb_arg;
	int bserrno;
	uint32_t next_extent_page;
};

static void
delete_blob_cleanup_finish(void *cb_arg, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("Snapshot cleanup error %d\n", bserrno);
	}

	assert(ctx != NULL);

	if (bserrno != 0 && ctx->bserrno == 0) {
		ctx->bserrno = bserrno;
	}

	assert(ctx->clone_back_bs_dev == NULL);
	if (ctx->clone_snapshot_xattr != NULL) {
		xattr_free(ctx->clone_snapshot_xattr);
	}
	ctx->cb_fn(ctx->cb_arg, ctx->snapshot, ctx->bserrno);
	spdk_free(ctx->page);
	free(ctx);
}

static void
delete_snapshot_cleanup_snapshot(void *cb_arg, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		ctx->bserrno = bserrno;
		SPDK_ERRLOG("Clone cleanup error %d\n", bserrno);
	}

	if (ctx->bserrno != 0) {
		assert(blob_lookup(ctx->snapshot->bs, ctx->snapshot->id) == NULL);
		RB_INSERT(spdk_blob_tree, &ctx->snapshot->bs->open_blobs, ctx->snapshot);
		spdk_bit_array_set(ctx->snapshot->bs->open_blobids, ctx->snapshot->id);
	}

	ctx->snapshot->locked_operation_in_progress = false;
	ctx->snapshot->md_ro = ctx->snapshot_md_ro;

	spdk_blob_close(ctx->snapshot, delete_blob_cleanup_finish, ctx);
}

static void
delete_snapshot_cleanup_clone_unfrozen(void *cb_arg, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("Failed to unfreeze I/O on clone 0x%" PRIx64 ": %d\n", ctx->clone->id, bserrno);
	}

	ctx->clone->locked_operation_in_progress = false;
	ctx->clone->md_ro = ctx->clone_md_ro;

	spdk_blob_close(ctx->clone, delete_snapshot_cleanup_snapshot, ctx);
}

static void
delete_snapshot_cleanup_clone(void *cb_arg, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;

	if (ctx->clone_frozen) {
		/* The delete failed: let the I/O held by the freeze go on. */
		ctx->clone_frozen = false;
		blob_unfreeze_io(ctx->clone, delete_snapshot_cleanup_clone_unfrozen, ctx);
		return;
	}

	delete_snapshot_cleanup_clone_unfrozen(ctx, 0);
}

static void
delete_snapshot_unfreeze_cpl(void *cb_arg, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;

	if (bserrno) {
		ctx->bserrno = bserrno;
		delete_snapshot_cleanup_clone(ctx, 0);
		return;
	}

	ctx->clone->locked_operation_in_progress = false;
	spdk_blob_close(ctx->clone, delete_blob_cleanup_finish, ctx);
}

static void
delete_snapshot_sync_snapshot_cpl(void *cb_arg, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;
	struct spdk_blob_list *parent_snapshot_entry = NULL;
	struct spdk_blob_list *snapshot_entry = NULL;
	struct spdk_blob_list *clone_entry = NULL;
	struct spdk_blob_list *snapshot_clone_entry = NULL;

	if (bserrno) {
		/*
		 * The clone's md, with its new parent, is on disk, and so is the
		 * snapshot's SNAPSHOT_PENDING_REMOVAL. Whether or not this sync
		 * reached the disk, a load deletes the snapshot, its cluster map
		 * cleared (bs_examine_clone(), bs_delete_corrupted_blob()), so the
		 * delete goes on: the clone lists must follow the clone's parent,
		 * and the delete of the snapshot (bs_delete_blob_finish()) decides
		 * the result. If that fails too, the snapshot is gone from memory, as
		 * after any failed delete, but its root page may stay on disk with its
		 * old map, which names clusters and extent pages the clone now owns.
		 * A dirty load removes it only while the clone exists: if the clone
		 * is deleted first, that load fails with -EILSEQ (extent table) or
		 * may keep the snapshot.
		 */
		SPDK_ERRLOG("Failed to sync MD on snapshot 0x%" PRIx64 " being deleted: %d, "
			    "deleting it anyway\n", ctx->snapshot->id, bserrno);
	}

	/* Get snapshot entry for the snapshot we want to remove */
	snapshot_entry = bs_get_snapshot_entry(ctx->snapshot->bs, ctx->snapshot->id);

	assert(snapshot_entry != NULL);

	/* Remove clone entry in this snapshot (at this point there can be only one clone) */
	clone_entry = TAILQ_FIRST(&snapshot_entry->clones);
	assert(clone_entry != NULL);
	TAILQ_REMOVE(&snapshot_entry->clones, clone_entry, link);
	snapshot_entry->clone_count--;
	assert(TAILQ_EMPTY(&snapshot_entry->clones));

	switch (ctx->snapshot->parent_id) {
	case SPDK_BLOBID_INVALID:
	case SPDK_BLOBID_EXTERNAL_SNAPSHOT:
		/* No parent snapshot - just remove clone entry */
		free(clone_entry);
		break;
	default:
		/* This snapshot is at the same time a clone of another snapshot - we need to
		 * update parent snapshot (remove current clone, add new one inherited from
		 * the snapshot that is being removed) */

		/* Get snapshot entry for parent snapshot and clone entry within that snapshot for
		 * snapshot that we are removing */
		blob_get_snapshot_and_clone_entries(ctx->snapshot, &parent_snapshot_entry,
						    &snapshot_clone_entry);

		/* Switch clone entry in parent snapshot */
		TAILQ_INSERT_TAIL(&parent_snapshot_entry->clones, clone_entry, link);
		TAILQ_REMOVE(&parent_snapshot_entry->clones, snapshot_clone_entry, link);
		free(snapshot_clone_entry);
	}

	/* Restore md_ro flags */
	ctx->clone->md_ro = ctx->clone_md_ro;
	ctx->snapshot->md_ro = ctx->snapshot_md_ro;

	ctx->clone_frozen = false;
	blob_unfreeze_io(ctx->clone, delete_snapshot_unfreeze_cpl, ctx);
}

/*
 * Undo what deleting the snapshot changed in the clone: the snapshot's clusters
 * and extent pages copied into the clone's map, and the switch of the clone's
 * parent to the snapshot's parent. Whatever is in memory reaches the disk at
 * the clone's next md write; with the snapshot kept, that must not be a clone
 * that maps the snapshot's clusters without having it as its parent. Once the
 * parent was switched, putting the parent xattr back
 * (blob_xattr_internal_attach(), or blob_remove_xattr() of the esnap xattr)
 * marks the clone dirty, so the sync in delete_snapshot_clone_failed() writes
 * the reverted clone. Nothing here allocates.
 *
 * Not undone: an extent page that both blobs had, which
 * delete_snapshot_update_extent_pages() rewrote in place with the clusters of
 * both, keeps the snapshot's clusters on disk.
 */
static void
delete_snapshot_revert_clone(struct delete_snapshot_ctx *ctx)
{
	struct spdk_blob *clone = ctx->clone;
	struct spdk_blob *snapshot = ctx->snapshot;
	uint64_t i;

	for (i = 0; i < snapshot->active.num_clusters && i < clone->active.num_clusters; i++) {
		if (clone->active.clusters[i] != 0 &&
		    clone->active.clusters[i] == snapshot->active.clusters[i]) {
			clone->active.clusters[i] = 0;
			assert(clone->active.num_allocated_clusters > 0);
			clone->active.num_allocated_clusters--;
		}
	}
	for (i = 0; i < snapshot->active.num_extent_pages && i < clone->active.num_extent_pages; i++) {
		if (clone->active.extent_pages[i] != 0 &&
		    clone->active.extent_pages[i] == snapshot->active.extent_pages[i]) {
			clone->active.extent_pages[i] = 0;
		}
	}

	/* The bs_dev of the snapshot's parent: the snapshot keeps it. */
	if (clone->back_bs_dev != NULL) {
		switch (clone->parent_id) {
		case SPDK_BLOBID_EXTERNAL_SNAPSHOT:
			snapshot->back_bs_dev = clone->back_bs_dev;
			clone->invalid_flags &= ~SPDK_BLOB_EXTERNAL_SNAPSHOT;
			blob_remove_xattr(clone, BLOB_EXTERNAL_SNAPSHOT_ID, true);
			break;
		case SPDK_BLOBID_INVALID:
			/* The zeroes device */
			clone->back_bs_dev->destroy(clone->back_bs_dev);
			break;
		default:
			/* Shared with the snapshot */
			break;
		}
	}

	assert(ctx->clone_back_bs_dev != NULL);
	clone->back_bs_dev = ctx->clone_back_bs_dev;
	ctx->clone_back_bs_dev = NULL;
	clone->parent_id = snapshot->id;
	if (ctx->clone_snapshot_xattr != NULL) {
		blob_xattr_internal_attach(clone, ctx->clone_snapshot_xattr);
		ctx->clone_snapshot_xattr = NULL;
	}
}

static void
delete_snapshot_clone_reverted(void *cb_arg, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		/* The clone on disk may have either parent. The snapshot keeps
		 * SNAPSHOT_PENDING_REMOVAL, so the next load keeps or removes it to
		 * match (bs_examine_clone()). */
		SPDK_ERRLOG("Failed to sync MD on clone 0x%" PRIx64 " after a failed delete of "
			    "snapshot 0x%" PRIx64 ": %d\n", ctx->clone->id, ctx->snapshot->id, bserrno);
		delete_snapshot_cleanup_clone(ctx, 0);
		return;
	}

	/* Restore snapshot to previous state */
	ctx->snapshot->md_ro = false;
	bserrno = blob_remove_xattr(ctx->snapshot, SNAPSHOT_PENDING_REMOVAL, true);
	if (bserrno != 0) {
		delete_snapshot_cleanup_clone(ctx, bserrno);
		return;
	}

	spdk_blob_sync_md(ctx->snapshot, delete_snapshot_cleanup_clone, ctx);
}

/*
 * The clone could not be given the snapshot's parent, or its md sync failed:
 * the delete fails and the snapshot stays. Put the clone back, and write it
 * before the snapshot loses SNAPSHOT_PENDING_REMOVAL: a failed sync may still
 * have reached the disk, and without the mark a crash would leave a clone that
 * maps the snapshot's clusters next to the snapshot.
 */
static void
delete_snapshot_clone_failed(struct delete_snapshot_ctx *ctx, int bserrno)
{
	ctx->bserrno = bserrno;
	delete_snapshot_revert_clone(ctx);
	spdk_blob_sync_md(ctx->clone, delete_snapshot_clone_reverted, ctx);
}

static void
delete_snapshot_sync_clone_cpl(void *cb_arg, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;
	uint64_t i;

	ctx->snapshot->md_ro = false;

	if (bserrno) {
		SPDK_ERRLOG("Failed to sync MD on clone\n");
		delete_snapshot_clone_failed(ctx, bserrno);
		return;
	}

	/* The clone's md no longer points at the snapshot: drop the bs_dev that
	 * read through it, with its reference to the snapshot. */
	ctx->clone_back_bs_dev->destroy(ctx->clone_back_bs_dev);
	ctx->clone_back_bs_dev = NULL;
	if (ctx->clone_snapshot_xattr != NULL) {
		xattr_free(ctx->clone_snapshot_xattr);
		ctx->clone_snapshot_xattr = NULL;
	}

	/* Clear cluster map entries for snapshot */
	for (i = 0; i < ctx->snapshot->active.num_clusters && i < ctx->clone->active.num_clusters; i++) {
		if (ctx->clone->active.clusters[i] == ctx->snapshot->active.clusters[i]) {
			if (ctx->snapshot->active.clusters[i] != 0) {
				ctx->snapshot->active.num_allocated_clusters--;
			}
			ctx->snapshot->active.clusters[i] = 0;
		}
	}
	for (i = 0; i < ctx->snapshot->active.num_extent_pages &&
	     i < ctx->clone->active.num_extent_pages; i++) {
		if (ctx->clone->active.extent_pages[i] == ctx->snapshot->active.extent_pages[i]) {
			ctx->snapshot->active.extent_pages[i] = 0;
		}
	}

	blob_set_thin_provision(ctx->snapshot);
	ctx->snapshot->state = SPDK_BLOB_STATE_DIRTY;

	if (ctx->parent_snapshot_entry != NULL) {
		ctx->snapshot->back_bs_dev = NULL;
	}

	spdk_blob_sync_md(ctx->snapshot, delete_snapshot_sync_snapshot_cpl, ctx);
}

static void
delete_snapshot_update_extent_pages_cpl(struct delete_snapshot_ctx *ctx)
{
	int bserrno;

	/* Keep the clone's backing bs_dev (the snapshot that will be removed) and
	 * its BLOB_SNAPSHOT xattr until its md is synced: if that fails, they are
	 * put back. Its parent is the snapshot, so it has no esnap channels. */
	assert(!blob_is_esnap_clone(ctx->clone));
	ctx->clone_back_bs_dev = ctx->clone->back_bs_dev;
	ctx->clone->back_bs_dev = NULL;

	/* Set/remove snapshot xattr and switch parent ID and backing bs_dev on clone... */
	if (ctx->snapshot->parent_id == SPDK_BLOBID_EXTERNAL_SNAPSHOT) {
		bserrno = bs_snapshot_copy_xattr(ctx->clone, ctx->snapshot,
						 BLOB_EXTERNAL_SNAPSHOT_ID);
		if (bserrno != 0) {
			delete_snapshot_clone_failed(ctx, bserrno);
			return;
		}
		ctx->clone->parent_id = SPDK_BLOBID_EXTERNAL_SNAPSHOT;
		ctx->clone->back_bs_dev = ctx->snapshot->back_bs_dev;
		/* Do not delete the external snapshot along with this snapshot */
		ctx->snapshot->back_bs_dev = NULL;
		ctx->clone->invalid_flags |= SPDK_BLOB_EXTERNAL_SNAPSHOT;
	} else if (ctx->parent_snapshot_entry != NULL) {
		/* ...to parent snapshot */
		ctx->clone_snapshot_xattr = blob_xattr_internal_detach(ctx->clone, BLOB_SNAPSHOT);
		bserrno = blob_set_xattr(ctx->clone, BLOB_SNAPSHOT, &ctx->parent_snapshot_entry->id,
					 sizeof(spdk_blob_id), true);
		if (bserrno != 0) {
			delete_snapshot_clone_failed(ctx, bserrno);
			return;
		}
		ctx->clone->parent_id = ctx->parent_snapshot_entry->id;
		ctx->clone->back_bs_dev = ctx->snapshot->back_bs_dev;
	} else {
		/* ...to blobid invalid and zeroes dev */
		ctx->clone->parent_id = SPDK_BLOBID_INVALID;
		ctx->clone->back_bs_dev = bs_create_zeroes_dev();
		ctx->clone_snapshot_xattr = blob_xattr_internal_detach(ctx->clone, BLOB_SNAPSHOT);
		ctx->clone->state = SPDK_BLOB_STATE_DIRTY;
	}

	spdk_blob_sync_md(ctx->clone, delete_snapshot_sync_clone_cpl, ctx);
}

static void
delete_snapshot_update_extent_pages(void *cb_arg, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;
	uint32_t *extent_page;
	uint64_t i;

	for (i = ctx->next_extent_page; i < ctx->snapshot->active.num_extent_pages &&
	     i < ctx->clone->active.num_extent_pages; i++) {
		if (ctx->snapshot->active.extent_pages[i] == 0) {
			/* No extent page to use from snapshot */
			continue;
		}

		extent_page = &ctx->clone->active.extent_pages[i];
		if (*extent_page == 0) {
			/* Copy extent page from snapshot when clone did not have a matching one */
			*extent_page = ctx->snapshot->active.extent_pages[i];
			continue;
		}

		/* Clone and snapshot both contain partially filled matching extent pages.
		 * Update the clone extent page in place with cluster map containing the mix of both. */
		ctx->next_extent_page = i + 1;

		blob_write_extent_page(ctx->clone, *extent_page, i * SPDK_EXTENTS_PER_EP, ctx->page,
				       delete_snapshot_update_extent_pages, ctx);
		return;
	}
	delete_snapshot_update_extent_pages_cpl(ctx);
}

static void
delete_snapshot_sync_snapshot_xattr_cpl(void *cb_arg, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;
	uint64_t i;

	/* Temporarily override md_ro flag for clone for MD modification */
	ctx->clone_md_ro = ctx->clone->md_ro;
	ctx->clone->md_ro = false;

	if (bserrno) {
		SPDK_ERRLOG("Failed to sync MD with xattr on blob\n");
		ctx->bserrno = bserrno;
		delete_snapshot_cleanup_clone(ctx, 0);
		return;
	}

	/* Copy snapshot map to clone map (only unallocated clusters in clone) */
	for (i = 0; i < ctx->snapshot->active.num_clusters && i < ctx->clone->active.num_clusters; i++) {
		if (ctx->clone->active.clusters[i] == 0) {
			ctx->clone->active.clusters[i] = ctx->snapshot->active.clusters[i];
			if (ctx->clone->active.clusters[i] != 0) {
				ctx->clone->active.num_allocated_clusters++;
			}
		}
	}
	ctx->next_extent_page = 0;
	delete_snapshot_update_extent_pages(ctx, 0);
}

static void
delete_snapshot_esnap_channels_destroyed_cb(void *cb_arg, struct spdk_blob *blob, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 ": failed to destroy esnap channels: %d\n",
			    blob->id, bserrno);
		/* That error should not stop us from syncing metadata. */
	}

	spdk_blob_sync_md(ctx->snapshot, delete_snapshot_sync_snapshot_xattr_cpl, ctx);
}

static void
delete_snapshot_freeze_io_cb(void *cb_arg, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;

	if (bserrno) {
		SPDK_ERRLOG("Failed to freeze I/O on clone\n");
		ctx->bserrno = bserrno;
		delete_snapshot_cleanup_clone(ctx, 0);
		return;
	}
	ctx->clone_frozen = true;

	/* Temporarily override md_ro flag for snapshot for MD modification */
	ctx->snapshot_md_ro = ctx->snapshot->md_ro;
	ctx->snapshot->md_ro = false;

	/* Mark blob as pending for removal for power failure safety, use clone id for recovery */
	ctx->bserrno = blob_set_xattr(ctx->snapshot, SNAPSHOT_PENDING_REMOVAL, &ctx->clone->id,
				      sizeof(spdk_blob_id), true);
	if (ctx->bserrno != 0) {
		delete_snapshot_cleanup_clone(ctx, 0);
		return;
	}

	if (blob_is_esnap_clone(ctx->snapshot)) {
		blob_esnap_destroy_bs_dev_channels(ctx->snapshot, false,
						   delete_snapshot_esnap_channels_destroyed_cb,
						   ctx);
		return;
	}

	spdk_blob_sync_md(ctx->snapshot, delete_snapshot_sync_snapshot_xattr_cpl, ctx);
}

static void
delete_snapshot_open_clone_cb(void *cb_arg, struct spdk_blob *clone, int bserrno)
{
	struct delete_snapshot_ctx *ctx = cb_arg;

	if (bserrno) {
		SPDK_ERRLOG("Failed to open clone\n");
		ctx->bserrno = bserrno;
		delete_snapshot_cleanup_snapshot(ctx, 0);
		return;
	}

	ctx->clone = clone;

	if (clone->locked_operation_in_progress) {
		SPDK_DEBUGLOG(blob, "Cannot remove blob - another operation in progress on its clone\n");
		ctx->bserrno = -EBUSY;
		spdk_blob_close(ctx->clone, delete_snapshot_cleanup_snapshot, ctx);
		return;
	}

	clone->locked_operation_in_progress = true;

	blob_freeze_io(clone, delete_snapshot_freeze_io_cb, ctx);
}

static void
update_clone_on_snapshot_deletion(struct spdk_blob *snapshot, struct delete_snapshot_ctx *ctx)
{
	struct spdk_blob_list *snapshot_entry = NULL;
	struct spdk_blob_list *clone_entry = NULL;
	struct spdk_blob_list *snapshot_clone_entry = NULL;

	/* Get snapshot entry for the snapshot we want to remove */
	snapshot_entry = bs_get_snapshot_entry(snapshot->bs, snapshot->id);

	assert(snapshot_entry != NULL);

	/* Get clone of the snapshot (at this point there can be only one clone) */
	clone_entry = TAILQ_FIRST(&snapshot_entry->clones);
	assert(snapshot_entry->clone_count == 1);
	assert(clone_entry != NULL);

	/* Get snapshot entry for parent snapshot and clone entry within that snapshot for
	 * snapshot that we are removing */
	blob_get_snapshot_and_clone_entries(snapshot, &ctx->parent_snapshot_entry,
					    &snapshot_clone_entry);

	spdk_bs_open_blob(snapshot->bs, clone_entry->id, delete_snapshot_open_clone_cb, ctx);
}

static void
bs_delete_blob_finish(void *cb_arg, struct spdk_blob *blob, int bserrno)
{
	spdk_bs_sequence_t *seq = cb_arg;
	struct spdk_blob_list *snapshot_entry = NULL;
	uint32_t page_num;

	if (bserrno) {
		SPDK_ERRLOG("Failed to remove blob\n");
		bs_sequence_finish(seq, bserrno);
		return;
	}

	/* Remove snapshot from the list */
	snapshot_entry = bs_get_snapshot_entry(blob->bs, blob->id);
	if (snapshot_entry != NULL) {
		TAILQ_REMOVE(&blob->bs->snapshots, snapshot_entry, link);
		free(snapshot_entry);
	}

	page_num = bs_blobid_to_page(blob->id);
	spdk_bit_array_clear(blob->bs->used_blobids, page_num);
	blob->state = SPDK_BLOB_STATE_DIRTY;
	blob->active.num_pages = 0;
	blob_resize(blob, 0);

	blob_persist(seq, blob, bs_delete_persist_cpl, blob);
}

static int
bs_is_blob_deletable(struct spdk_blob *blob, bool *update_clone)
{
	struct spdk_blob_list *snapshot_entry = NULL;
	struct spdk_blob_list *clone_entry = NULL;
	struct spdk_blob *clone = NULL;
	bool has_one_clone = false;

	/* Check if this is a snapshot with clones */
	snapshot_entry = bs_get_snapshot_entry(blob->bs, blob->id);
	if (snapshot_entry != NULL) {
		if (snapshot_entry->clone_count > 1) {
			SPDK_ERRLOG("Cannot remove snapshot with more than one clone\n");
			return -EBUSY;
		} else if (snapshot_entry->clone_count == 1) {
			has_one_clone = true;
		}
	}

	/* Check if someone has this blob open (besides this delete context):
	 * - open_ref = 1 - only this context opened blob, so it is ok to remove it
	 * - open_ref <= 2 && has_one_clone = true - clone is holding snapshot
	 *	and that is ok, because we will update it accordingly */
	if (blob->open_ref <= 2 && has_one_clone) {
		clone_entry = TAILQ_FIRST(&snapshot_entry->clones);
		assert(clone_entry != NULL);
		clone = blob_lookup(blob->bs, clone_entry->id);

		if (blob->open_ref == 2 && clone == NULL) {
			/* Clone is closed and someone else opened this blob */
			SPDK_ERRLOG("Cannot remove snapshot because it is open\n");
			return -EBUSY;
		}

		*update_clone = true;
		return 0;
	}

	if (blob->open_ref > 1) {
		SPDK_ERRLOG("Cannot remove snapshot because it is open\n");
		return -EBUSY;
	}

	assert(has_one_clone == false);
	*update_clone = false;
	return 0;
}

static void
bs_delete_enomem_close_cpl(void *cb_arg, int bserrno)
{
	spdk_bs_sequence_t *seq = cb_arg;

	bs_sequence_finish(seq, -ENOMEM);
}

static void
bs_delete_open_cpl(void *cb_arg, struct spdk_blob *blob, int bserrno)
{
	spdk_bs_sequence_t *seq = cb_arg;
	struct delete_snapshot_ctx *ctx;
	bool update_clone = false;

	if (bserrno != 0) {
		bs_sequence_finish(seq, bserrno);
		return;
	}

	blob_verify_md_op(blob);

	ctx = calloc(1, sizeof(*ctx));
	if (ctx == NULL) {
		spdk_blob_close(blob, bs_delete_enomem_close_cpl, seq);
		return;
	}

	ctx->snapshot = blob;
	ctx->cb_fn = bs_delete_blob_finish;
	ctx->cb_arg = seq;

	/* Check if blob can be removed and if it is a snapshot with clone on top of it */
	ctx->bserrno = bs_is_blob_deletable(blob, &update_clone);
	if (ctx->bserrno) {
		spdk_blob_close(blob, delete_blob_cleanup_finish, ctx);
		return;
	}

	if (blob->locked_operation_in_progress) {
		SPDK_DEBUGLOG(blob, "Cannot remove blob - another operation in progress\n");
		ctx->bserrno = -EBUSY;
		spdk_blob_close(blob, delete_blob_cleanup_finish, ctx);
		return;
	}

	blob->locked_operation_in_progress = true;

	/*
	 * Remove the blob from the blob_store list now, to ensure it does not
	 *  get returned after this point by blob_lookup().
	 */
	spdk_bit_array_clear(blob->bs->open_blobids, blob->id);
	RB_REMOVE(spdk_blob_tree, &blob->bs->open_blobs, blob);

	if (update_clone) {
		ctx->page = spdk_zmalloc(blob->bs->md_page_size, 0, NULL, SPDK_ENV_NUMA_ID_ANY,
					 SPDK_MALLOC_DMA);
		if (!ctx->page) {
			ctx->bserrno = -ENOMEM;
			spdk_blob_close(blob, delete_blob_cleanup_finish, ctx);
			return;
		}
		/* This blob is a snapshot with active clone - update clone first */
		update_clone_on_snapshot_deletion(blob, ctx);
	} else {
		/* This blob does not have any clones - just remove it */
		bs_blob_list_remove(blob);
		bs_delete_blob_finish(seq, blob, 0);
		free(ctx);
	}
}

void
spdk_bs_delete_blob(struct spdk_blob_store *bs, spdk_blob_id blobid,
		    spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct spdk_bs_cpl	cpl;
	spdk_bs_sequence_t	*seq;

	SPDK_DEBUGLOG(blob, "Deleting blob 0x%" PRIx64 "\n", blobid);

	assert(spdk_get_thread() == bs->md_thread);

	cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	cpl.u.blob_basic.cb_fn = cb_fn;
	cpl.u.blob_basic.cb_arg = cb_arg;

	seq = bs_sequence_start_bs(bs->md_channel, &cpl);
	if (!seq) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	spdk_bs_open_blob(bs, blobid, bs_delete_open_cpl, seq);
}

/* END spdk_bs_delete_blob */

/* START spdk_bs_open_blob */

static void
bs_open_blob_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob *blob = cb_arg;
	struct spdk_blob *existing;

	if (bserrno != 0) {
		blob_free(blob);
		seq->cpl.u.blob_handle.blob = NULL;
		bs_sequence_finish(seq, bserrno);
		return;
	}

	existing = blob_lookup(blob->bs, blob->id);
	if (existing) {
		blob_free(blob);
		existing->open_ref++;
		seq->cpl.u.blob_handle.blob = existing;
		bs_sequence_finish(seq, 0);
		return;
	}

	blob->open_ref++;

	spdk_bit_array_set(blob->bs->open_blobids, blob->id);
	RB_INSERT(spdk_blob_tree, &blob->bs->open_blobs, blob);

	bs_sequence_finish(seq, bserrno);
}

static inline void
blob_open_opts_copy(const struct spdk_blob_open_opts *src, struct spdk_blob_open_opts *dst)
{
#define FIELD_OK(field) \
        offsetof(struct spdk_blob_open_opts, field) + sizeof(src->field) <= src->opts_size

#define SET_FIELD(field) \
        if (FIELD_OK(field)) { \
                dst->field = src->field; \
        } \

	SET_FIELD(clear_method);
	SET_FIELD(esnap_ctx);

	dst->opts_size = src->opts_size;

	/* You should not remove this statement, but need to update the assert statement
	 * if you add a new field, and also add a corresponding SET_FIELD statement */
	SPDK_STATIC_ASSERT(sizeof(struct spdk_blob_open_opts) == 24, "Incorrect size");

#undef FIELD_OK
#undef SET_FIELD
}

static void
bs_open_blob(struct spdk_blob_store *bs,
	     spdk_blob_id blobid,
	     struct spdk_blob_open_opts *opts,
	     spdk_blob_op_with_handle_complete cb_fn,
	     void *cb_arg)
{
	struct spdk_blob		*blob;
	struct spdk_bs_cpl		cpl;
	struct spdk_blob_open_opts	opts_local;
	spdk_bs_sequence_t		*seq;
	uint32_t			page_num;

	SPDK_DEBUGLOG(blob, "Opening blob 0x%" PRIx64 "\n", blobid);
	assert(spdk_get_thread() == bs->md_thread);

	page_num = bs_blobid_to_page(blobid);
	if (spdk_bit_array_get(bs->used_blobids, page_num) == false) {
		/* Invalid blobid */
		cb_fn(cb_arg, NULL, -ENOENT);
		return;
	}

	blob = blob_lookup(bs, blobid);
	if (blob) {
		blob->open_ref++;
		cb_fn(cb_arg, blob, 0);
		return;
	}

	blob = blob_alloc(bs, blobid);
	if (!blob) {
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	spdk_blob_open_opts_init(&opts_local, sizeof(opts_local));
	if (opts) {
		blob_open_opts_copy(opts, &opts_local);
	}

	blob->clear_method = opts_local.clear_method;

	cpl.type = SPDK_BS_CPL_TYPE_BLOB_HANDLE;
	cpl.u.blob_handle.cb_fn = cb_fn;
	cpl.u.blob_handle.cb_arg = cb_arg;
	cpl.u.blob_handle.blob = blob;
	cpl.u.blob_handle.esnap_ctx = opts_local.esnap_ctx;

	seq = bs_sequence_start_bs(bs->md_channel, &cpl);
	if (!seq) {
		blob_free(blob);
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	blob_load(seq, blob, bs_open_blob_cpl, blob);
}

void
spdk_bs_open_blob(struct spdk_blob_store *bs, spdk_blob_id blobid,
		  spdk_blob_op_with_handle_complete cb_fn, void *cb_arg)
{
	bs_open_blob(bs, blobid, NULL, cb_fn, cb_arg);
}

void
spdk_bs_open_blob_ext(struct spdk_blob_store *bs, spdk_blob_id blobid,
		      struct spdk_blob_open_opts *opts, spdk_blob_op_with_handle_complete cb_fn, void *cb_arg)
{
	bs_open_blob(bs, blobid, opts, cb_fn, cb_arg);
}

/* END spdk_bs_open_blob */

/* START spdk_blob_set_read_only */
int
spdk_blob_set_read_only(struct spdk_blob *blob)
{
	blob_verify_md_op(blob);

	blob->data_ro_flags |= SPDK_BLOB_READ_ONLY;

	blob->state = SPDK_BLOB_STATE_DIRTY;
	return 0;
}
/* END spdk_blob_set_read_only */

/* START spdk_blob_sync_md */

static void
blob_sync_md_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob *blob = cb_arg;

	if (bserrno == 0 && (blob->data_ro_flags & SPDK_BLOB_READ_ONLY)) {
		blob->data_ro = true;
		blob->md_ro = true;
	}

	bs_sequence_finish(seq, bserrno);
}

static void
blob_sync_md(struct spdk_blob *blob, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct spdk_bs_cpl	cpl;
	spdk_bs_sequence_t	*seq;

	cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	cpl.u.blob_basic.cb_fn = cb_fn;
	cpl.u.blob_basic.cb_arg = cb_arg;

	seq = bs_sequence_start_bs(blob->bs->md_channel, &cpl);
	if (!seq) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	blob_persist(seq, blob, blob_sync_md_cpl, blob);
}

void
spdk_blob_sync_md(struct spdk_blob *blob, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	blob_verify_md_op(blob);

	SPDK_DEBUGLOG(blob, "Syncing blob 0x%" PRIx64 "\n", blob->id);

	if (blob->md_ro) {
		assert(blob->state == SPDK_BLOB_STATE_CLEAN);
		cb_fn(cb_arg, 0);
		return;
	}

	blob_sync_md(blob, cb_fn, cb_arg);
}

/* END spdk_blob_sync_md */

struct spdk_blob_cluster_op_ctx {
	struct spdk_thread	*thread;
	struct spdk_blob	*blob;
	uint32_t		cluster_num;	/* cluster index in blob */
	uint32_t		cluster;	/* cluster on disk */
	uint32_t		extent_page;	/* extent page on disk */
	struct spdk_blob_md_page *page; /* preallocated extent page */
	int			rc;
	spdk_blob_op_complete	cb_fn;
	void			*cb_arg;

	/* for serializing concurrent cluster alloc/release operations on the same extent page */
	spdk_msg_fn		msg_fn;
	TAILQ_ENTRY(spdk_blob_cluster_op_ctx) link;

	/* extent_page was claimed by blob_insert_cluster_msg on the md thread (not by
	 * the allocating thread), so this ctx releases it if the insert fails (unless
	 * the insert keeps it). */
	bool			extent_page_claimed_on_md;
	/* This insert pointed the extent table at its new extent page. */
	bool			extent_table_set;
	/* The md page the allocating thread claimed for the extent page, which
	 * another insert has written meanwhile: released here once the insert
	 * succeeded; if it fails, the caller's revert releases it. */
	uint32_t		spare_extent_page;
	/* The write of the extent page that the blob's md already points at was
	 * submitted (blob_write_extent_page_ready()). */
	bool			ep_write_submitted;
	/* What a failed insert keeps claimed (blob_insert_cluster_keep()), and where
	 * the caller wants it: copied there on the caller's thread before cb_fn. */
	enum blob_insert_keep	keep;
	enum blob_insert_keep	*keep_out;
};

static void
blob_op_cluster_msg_cpl(void *arg)
{
	struct spdk_blob_cluster_op_ctx *ctx = arg;

	if (ctx->keep_out != NULL) {
		*ctx->keep_out = ctx->keep;
	}
	ctx->cb_fn(ctx->cb_arg, ctx->rc);
	free(ctx);
}

static void
_blob_cluster_op(void *arg)
{
	struct spdk_blob_cluster_op_ctx *ctx = arg;
	struct spdk_blob *blob = ctx->blob;
	struct spdk_blob_cluster_op_ctx *tmp;
	uint32_t table_id = bs_cluster_to_extent_table_id(ctx->cluster_num);
	bool queued = false;

	if (!blob->use_extent_table) {
		ctx->msg_fn(ctx);
		return;
	}

	TAILQ_FOREACH(tmp, &blob->cluster_op_queue, link) {
		if (tmp == ctx) {
			/* this cluster op already in the queue, means it is triggered by
			 * previous cluster op on the same extent table id,
			 * and it should be the first one about this extent table id
			 * in the queue */
			assert(bs_cluster_to_extent_table_id(tmp->cluster_num) == table_id);
			assert(queued == false);
			ctx->msg_fn(ctx);
			return;
		}
		if (bs_cluster_to_extent_table_id(tmp->cluster_num) == table_id) {
			/* there is another cluster op on the same extent table id, need queue.
			 * We continue scanning the queue after set `queued` to ensure that
			 * there is no duplicated cluster op on the same extent table id in the queue. */
			queued = true;
		}
	}
	TAILQ_INSERT_TAIL(&blob->cluster_op_queue, ctx, link);

	if (!queued) {
		ctx->msg_fn(ctx);
	}
}

static void
blob_op_cluster_rm_and_trigger(struct spdk_blob_cluster_op_ctx *ctx)
{
	struct spdk_blob *blob = ctx->blob;
	struct spdk_blob_cluster_op_ctx *next, *tmp, *ctx_to_trigger = NULL;
	uint32_t idx = 0;
	uint32_t table_id = bs_cluster_to_extent_table_id(ctx->cluster_num);

	assert(spdk_get_thread() == blob->bs->md_thread && blob->use_extent_table);

	TAILQ_FOREACH_SAFE(tmp, &blob->cluster_op_queue, link, next) {
		if (bs_cluster_to_extent_table_id(tmp->cluster_num) == table_id) {
			if (idx == 0) {
				/* first matching entry is the one being removed */
				TAILQ_REMOVE(&blob->cluster_op_queue, tmp, link);
				assert(tmp == ctx);
				idx++;
			} else {
				/* second matching entry is the next to trigger
				 * don't remove it from the queue yet
				 * as it will be removed when its operation completes
				 */
				ctx_to_trigger = tmp;
				break;
			}
		}
	}

	if (ctx_to_trigger) {
		spdk_thread_send_msg(blob->bs->md_thread, _blob_cluster_op, ctx_to_trigger);
	}
}

static void
blob_op_cluster_msg_cb(void *arg, int bserrno)
{
	struct spdk_blob_cluster_op_ctx *ctx = arg;

	if (ctx->blob->use_extent_table) {
		blob_op_cluster_rm_and_trigger(ctx);
	}

	ctx->rc = bserrno;
	spdk_thread_send_msg(ctx->thread, blob_op_cluster_msg_cpl, ctx);
}

/*
 * An insert failed (bserrno): decide what stays claimed, for this ctx's undo and
 * the caller's blob_insert_cluster_revert() (ctx->keep). A failed write may still
 * have reached the disk, and a cluster released while the md on disk maps it can
 * be given to another blob: after a reload both map it. So what the md on disk
 * may map stays in use, mapped by no blob in memory, until a load that runs
 * recovery (a dirty load, or force_recover) rebuilds the masks from the md. A
 * leak is safe, a double use is not, as for a failed create (bs_create_blob_cpl())
 * and a failed free (blob_free_cluster_msg_cb()). Kept:
 * - the cluster, once the write of the extent page that the blob's md already
 *   points at was submitted (ep_write_submitted): that page may map it now;
 * - the cluster and the new extent page, when the md sync that points the extent
 *   table at that page succeeded (md_written) or failed after its root page
 *   write was submitted (md_root_may_be_new): the root page on disk may point at
 *   the extent page, which maps the cluster;
 * - without an extent table, the cluster, when the md sync that maps it failed
 *   after its root page write was submitted;
 * - either of the last two also when an earlier persist that succeeded wrote the
 *   insert's extent table entry (without an extent table, its mapping): it ran
 *   while the insert's own sync waited behind it, and serialized the md after the
 *   insert had set the entry. blob->clean is the md that persist wrote.
 * Otherwise no write that maps the cluster was submitted, and all is released.
 * Called on the md thread when the write or the sync completes: a later persist
 * that succeeds clears md_root_may_be_new, maybe before the caller's completion
 * runs. md_root_may_be_new may also stand for the root page of an earlier failed
 * persist, which does not map this cluster: then the claim leaks.
 * An abandoned blobstore (spdk_bs_set_abandoned()) keeps nothing, as before: it
 * fails its writes without submitting them, and nothing it holds in memory
 * reaches the disk; a write in flight when it was abandoned marked the store
 * dirty on disk first, so the next load runs recovery.
 */
static void
blob_insert_cluster_keep(struct spdk_blob_cluster_op_ctx *ctx, bool md_written, int bserrno)
{
	struct spdk_blob *blob = ctx->blob;
	uint32_t table_id = bs_cluster_to_extent_table_id(ctx->cluster_num);

	if (bs_is_abandoned(blob->bs)) {
		return;
	}
	if (!blob->use_extent_table) {
		if (blob->md_root_may_be_new ||
		    (ctx->cluster_num < blob->clean.num_clusters &&
		     blob->clean.clusters[ctx->cluster_num] == bs_cluster_to_lba(blob->bs, ctx->cluster))) {
			ctx->keep = BLOB_INSERT_KEEP_CLUSTER;
		}
	} else if (ctx->extent_table_set) {
		if (md_written || blob->md_root_may_be_new ||
		    (table_id < blob->clean.num_extent_pages &&
		     blob->clean.extent_pages[table_id] == ctx->extent_page)) {
			ctx->keep = BLOB_INSERT_KEEP_CLUSTER_AND_EP;
		}
	} else if (ctx->ep_write_submitted) {
		ctx->keep = BLOB_INSERT_KEEP_CLUSTER;
	}

	if (ctx->keep == BLOB_INSERT_KEEP_CLUSTER_AND_EP) {
		SPDK_NOTICELOG("blob 0x%" PRIx64 ": inserting cluster %" PRIu32 " (cluster %" PRIu32
			       " of the blob) failed: %d; it and extent page %" PRIu32 " stay in use "
			       "until a dirty load\n", blob->id, ctx->cluster, ctx->cluster_num, bserrno,
			       ctx->extent_page);
	} else if (ctx->keep == BLOB_INSERT_KEEP_CLUSTER) {
		SPDK_NOTICELOG("blob 0x%" PRIx64 ": inserting cluster %" PRIu32 " (cluster %" PRIu32
			       " of the blob) failed: %d; it stays in use until a dirty load\n",
			       blob->id, ctx->cluster, ctx->cluster_num, bserrno);
	}
}

/* Undo an insert (extent table) that failed. The cluster was not mapped yet
 * (blob_insert_cluster_persisted() maps it), so the caller
 * (blob_insert_cluster_cpl -> blob_insert_cluster_revert) can release it, unless
 * the insert keeps it (blob_insert_cluster_keep()). A new extent page whose md
 * sync failed must not stay in the extent table: the caller's revert releases a
 * page the allocating thread claimed, and this the one claimed on the md thread,
 * unless the insert keeps it. */
static void
blob_insert_cluster_undo(struct spdk_blob_cluster_op_ctx *ctx)
{
	uint32_t *extent_page;

	if (ctx->extent_table_set) {
		extent_page = bs_cluster_to_extent_page(ctx->blob, ctx->cluster_num);
		if (*extent_page == ctx->extent_page) {
			*extent_page = 0;
		}
		ctx->extent_table_set = false;
	}
	if (ctx->extent_page_claimed_on_md) {
		if (ctx->keep != BLOB_INSERT_KEEP_CLUSTER_AND_EP) {
			spdk_spin_lock(&ctx->blob->bs->used_lock);
			bs_release_md_page(ctx->blob->bs, ctx->extent_page);
			spdk_spin_unlock(&ctx->blob->bs->used_lock);
		}
		ctx->extent_page_claimed_on_md = false;
	}
	ctx->extent_page = 0;
}

/* Without an extent table the insert maps the cluster first and then syncs
 * the blob md. If the sync fails, the caller (blob_insert_cluster_cpl ->
 * blob_insert_cluster_revert) releases the cluster, unless the insert keeps it
 * (blob_insert_cluster_keep()), so the blob must not keep mapping it. */
static void
blob_insert_cluster_rle_synced(void *arg, int bserrno)
{
	struct spdk_blob_cluster_op_ctx *ctx = arg;

	if (bserrno != 0) {
		blob_insert_cluster_keep(ctx, false, bserrno);
	}
	if (bserrno != 0 &&
	    ctx->blob->active.clusters[ctx->cluster_num] == bs_cluster_to_lba(ctx->blob->bs, ctx->cluster)) {
		ctx->blob->active.clusters[ctx->cluster_num] = 0;
		assert(ctx->blob->active.num_allocated_clusters > 0);
		ctx->blob->active.num_allocated_clusters--;
	}
	blob_op_cluster_msg_cb(ctx, bserrno);
}

/* The insert's mapping is on disk (bserrno == 0), or the insert failed: map
 * the cluster now, or undo the insert. See blob_insert_cluster_msg(). */
static void
blob_insert_cluster_persisted(void *arg, int bserrno)
{
	struct spdk_blob_cluster_op_ctx *ctx = arg;
	bool md_written = bserrno == 0;

	if (bserrno == 0) {
		/* Cluster ops on one extent page are serialized, and a freeze waits
		 * for cluster allocations in flight: nothing mapped the slot since
		 * blob_insert_cluster_msg() found it empty. */
		bserrno = blob_insert_cluster(ctx->blob, ctx->cluster_num, ctx->cluster);
		if (bserrno != 0) {
			SPDK_ERRLOG("Cluster %" PRIu32 " of blob 0x%" PRIx64 " was mapped while its "
				    "insert was in flight\n", ctx->cluster_num, ctx->blob->id);
			assert(false);
		}
	}
	if (bserrno != 0) {
		blob_insert_cluster_keep(ctx, md_written, bserrno);
		blob_insert_cluster_undo(ctx);
	} else if (ctx->spare_extent_page != 0) {
		spdk_spin_lock(&ctx->blob->bs->used_lock);
		bs_release_md_page(ctx->blob->bs, ctx->spare_extent_page);
		spdk_spin_unlock(&ctx->blob->bs->used_lock);
		ctx->spare_extent_page = 0;
	}
	blob_op_cluster_msg_cb(ctx, bserrno);
}

static void
blob_insert_new_ep_cb(void *arg, int bserrno)
{
	struct spdk_blob_cluster_op_ctx *ctx = arg;
	uint32_t *extent_page;

	if (bserrno != 0) {
		/* The extent page was not written (or was refused), or its failed
		 * write reached the disk, where nothing points at it: do not point
		 * the extent table at it. The caller's revert releases the cluster,
		 * which no md on disk maps, and a page the allocating thread
		 * claimed; the undo releases one claimed here. */
		blob_insert_cluster_undo(ctx);
		blob_op_cluster_msg_cb(ctx, bserrno);
		return;
	}

	extent_page = bs_cluster_to_extent_page(ctx->blob, ctx->cluster_num);
	*extent_page = ctx->extent_page;
	ctx->extent_table_set = true;
	ctx->blob->state = SPDK_BLOB_STATE_DIRTY;
	blob_sync_md(ctx->blob, blob_insert_cluster_persisted, ctx);
}

static void
blob_insert_existing_ep_cb(void *arg, int bserrno)
{
	blob_insert_cluster_persisted(arg, bserrno);
}

struct spdk_blob_write_extent_page_ctx {
	struct spdk_blob_store		*bs;

	uint32_t			extent;
	struct spdk_blob_md_page	*page;
	/* Set once the write is submitted, if not NULL */
	bool				*submitted;
};

/* The extent page that frees the cluster is written (bserrno == 0), or not. */
static void
blob_free_cluster_msg_cb(void *arg, int bserrno)
{
	struct spdk_blob_cluster_op_ctx *ctx = arg;
	struct spdk_blob *blob = ctx->blob;

	if (bserrno == 0) {
		spdk_spin_lock(&blob->bs->used_lock);
		bs_release_cluster(blob->bs, ctx->cluster);
		spdk_spin_unlock(&blob->bs->used_lock);
	} else {
		/* The extent page on disk may still map the cluster, or not: a
		 * failed write may still have reached the disk. Keep the cluster in
		 * use: released while the disk maps it, it could be given to another
		 * blob. It leaks until a dirty load rebuilds the masks. Leave the
		 * slot unmapped, as blob_free_cluster_msg() left it: mapped again, a
		 * later write would go to a cluster that the extent page on disk may
		 * no longer map, with nothing to rewrite that page (the blob is not
		 * dirty), and the acknowledged data would be gone after a reload.
		 * Unmapped, the next write to the slot allocates a new cluster.
		 * Disk and memory agree again once the extent page is next written
		 * from memory (an insert or a free in its range, such as that
		 * write). Until then, if the failed write did not land, the extent
		 * page on disk still maps the cluster: a retried unmap of the slot
		 * completes without I/O, and a reload maps the cluster again, with
		 * whatever the device's unmap left in it. The unmap fails. */
		SPDK_NOTICELOG("blob 0x%" PRIx64 ": freeing cluster %" PRIu32 " (cluster %" PRIu32
			       " of the blob) failed: %d; it stays in use until a dirty load\n",
			       blob->id, ctx->cluster, ctx->cluster_num, bserrno);
	}

	if (ctx->blob->use_extent_table) {
		blob_op_cluster_rm_and_trigger(ctx);
	}

	ctx->rc = bserrno;
	spdk_thread_send_msg(ctx->thread, blob_op_cluster_msg_cpl, ctx);
}

static void
blob_free_cluster_update_ep_cb(void *arg, int bserrno)
{
	struct spdk_blob_cluster_op_ctx *ctx = arg;

	if (bserrno != 0 || ctx->blob->bs->clean == 0) {
		blob_free_cluster_msg_cb(ctx, bserrno);
		return;
	}

	ctx->blob->state = SPDK_BLOB_STATE_DIRTY;
	blob_sync_md(ctx->blob, blob_free_cluster_msg_cb, ctx);
}

static void
blob_persist_extent_page_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_write_extent_page_ctx *ctx = cb_arg;

	free(ctx);
	bs_sequence_finish(seq, bserrno);
}

static void
blob_write_extent_page_ready(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob_write_extent_page_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		blob_persist_extent_page_cpl(seq, ctx, bserrno);
		return;
	}
	if (ctx->submitted != NULL) {
		*ctx->submitted = true;
	}
	bs_sequence_write_dev(seq, ctx->page, bs_md_page_to_lba(ctx->bs, ctx->extent),
			      bs_byte_to_lba(ctx->bs, ctx->bs->md_page_size),
			      blob_persist_extent_page_cpl, ctx);
}

static void
blob_write_extent_page_with(struct spdk_blob *blob, uint32_t extent, uint64_t cluster_num,
			    uint64_t add_lba, struct spdk_blob_md_page *page, bool *submitted,
			    spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct spdk_blob_write_extent_page_ctx	*ctx;
	spdk_bs_sequence_t			*seq;
	struct spdk_bs_cpl			cpl;

	/* md page 0 is never an extent page: it holds the metadata of the first
	 * blob (e.g. the lvolstore super blob). Overwriting it makes the
	 * blobstore fail to load. Refuse with an error rather than rely on an
	 * assert, which is compiled out of release builds. */
	if (extent == 0) {
		SPDK_ERRLOG("Refusing to write an extent page of blob 0x%" PRIx64
			    " to md page 0\n", blob->id);
		cb_fn(cb_arg, -EINVAL);
		return;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}
	ctx->bs = blob->bs;
	ctx->extent = extent;
	ctx->page = page;
	ctx->submitted = submitted;
	memset(ctx->page, 0, blob->bs->md_page_size);

	cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	cpl.u.blob_basic.cb_fn = cb_fn;
	cpl.u.blob_basic.cb_arg = cb_arg;

	seq = bs_sequence_start_bs(blob->bs->md_channel, &cpl);
	if (!seq) {
		free(ctx);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	assert(page);
	page->next = SPDK_INVALID_MD_PAGE;
	page->id = blob->id;
	page->sequence_num = 0;

	blob_serialize_extent_page_with(blob, cluster_num, page, cluster_num, add_lba);

	page->crc = blob_md_page_calc_crc(page);

	assert(spdk_bit_array_get(blob->bs->used_md_pages, extent) == true);

	bs_mark_dirty(seq, blob->bs, blob_write_extent_page_ready, ctx);
}

static void
blob_write_extent_page(struct spdk_blob *blob, uint32_t extent, uint64_t cluster_num,
		       struct spdk_blob_md_page *page, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	blob_write_extent_page_with(blob, extent, cluster_num, 0, page, NULL, cb_fn, cb_arg);
}

static void
blob_insert_cluster_msg(void *arg)
{
	struct spdk_blob_cluster_op_ctx *ctx = arg;
	uint32_t *extent_page;
	uint64_t lba = bs_cluster_to_lba(ctx->blob->bs, ctx->cluster);
	int rc;

	if (ctx->blob->use_extent_table == false) {
		rc = blob_insert_cluster(ctx->blob, ctx->cluster_num, ctx->cluster);
		if (rc != 0) {
			blob_op_cluster_msg_cb(ctx, rc);
			return;
		}
		/* Extent table is not used, proceed with sync of md that will only use extents_rle. */
		ctx->blob->state = SPDK_BLOB_STATE_DIRTY;
		blob_sync_md(ctx->blob, blob_insert_cluster_rle_synced, ctx);
		return;
	}

	/*
	 * The cluster is mapped only once its extent page, and for a new extent
	 * page the extent table that points at it, is on disk: see
	 * blob_insert_cluster_persisted(). Mapped earlier, it is visible to every
	 * channel while the extent page write is in flight, and an op on another
	 * channel than the allocating one goes to the device and completes before
	 * the mapping it depends on is persisted. Not yet mapped, such an op
	 * allocates a cluster of its own; its insert, queued behind this one on
	 * the same extent page (cluster_op_queue), finds the cluster mapped and
	 * fails with -EEXIST, and the op is re-executed on this cluster.
	 */
	if (ctx->blob->active.clusters[ctx->cluster_num] != 0) {
		blob_op_cluster_msg_cb(ctx, -EEXIST);
		return;
	}

	extent_page = bs_cluster_to_extent_page(ctx->blob, ctx->cluster_num);
	if (*extent_page == 0) {
		/* Extent page requires allocation.
		 * Usually it was already claimed in the used_md_pages map and placed in ctx.
		 *
		 * But bs_allocate_cluster() claims one only if the extent page slot
		 * was 0 when the allocating thread looked at it. If a snapshot was
		 * created while this allocation was in flight (blob_freeze_io() does
		 * not wait for cluster allocations already in progress),
		 * bs_snapshot_swap_cluster_maps() gave the blob an empty extent table,
		 * so the slot is 0 now while ctx->extent_page is 0 too. Writing the
		 * extent page there would overwrite md page 0. Claim a page here, on
		 * the md thread, where the slot cannot change under us. */
		if (ctx->extent_page == 0) {
			spdk_spin_lock(&ctx->blob->bs->used_lock);
			/* Extent page shall never occupy md_page 0, so search from 1 */
			ctx->extent_page = spdk_bit_array_find_first_clear(ctx->blob->bs->used_md_pages, 1);
			if (ctx->extent_page == UINT32_MAX) {
				spdk_spin_unlock(&ctx->blob->bs->used_lock);
				ctx->extent_page = 0;
				blob_insert_cluster_undo(ctx);
				blob_op_cluster_msg_cb(ctx, -ENOSPC);
				return;
			}
			bs_claim_md_page(ctx->blob->bs, ctx->extent_page);
			spdk_spin_unlock(&ctx->blob->bs->used_lock);
			ctx->extent_page_claimed_on_md = true;
		}
		assert(ctx->extent_page != 0);
		assert(spdk_bit_array_get(ctx->blob->bs->used_md_pages, ctx->extent_page) == true);
		blob_write_extent_page_with(ctx->blob, ctx->extent_page, ctx->cluster_num, lba,
					    ctx->page, NULL, blob_insert_new_ep_cb, ctx);
	} else {
		/* It is possible for original thread to allocate extent page for
		 * different cluster in the same extent page. In such case proceed with
		 * updating the existing extent page, but release the additional one,
		 * once the insert succeeded (blob_insert_cluster_persisted()). If it
		 * fails, the caller's blob_insert_cluster_revert() releases it: it
		 * must still be claimed then, or it is released twice, possibly after
		 * someone else claimed it meanwhile. */
		if (ctx->extent_page != 0) {
			assert(spdk_bit_array_get(ctx->blob->bs->used_md_pages, ctx->extent_page) == true);
			ctx->spare_extent_page = ctx->extent_page;
			ctx->extent_page = 0;
		}
		/* Extent page already allocated.
		 * Every cluster allocation, requires just an update of single extent page. */
		blob_write_extent_page_with(ctx->blob, *extent_page, ctx->cluster_num, lba,
					    ctx->page, &ctx->ep_write_submitted,
					    blob_insert_existing_ep_cb, ctx);
	}
}

/* If the insert fails, *keep (if keep is not NULL) says what it keeps claimed,
 * set before cb_fn runs: see blob_insert_cluster_keep(). */
static void
blob_insert_cluster_on_md_thread(struct spdk_blob *blob, uint32_t cluster_num,
				 uint64_t cluster, uint32_t extent_page, struct spdk_blob_md_page *page,
				 enum blob_insert_keep *keep, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct spdk_blob_cluster_op_ctx *ctx;

	ctx = calloc(1, sizeof(*ctx));
	if (ctx == NULL) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->thread = spdk_get_thread();
	ctx->blob = blob;
	ctx->cluster_num = cluster_num;
	ctx->cluster = cluster;
	ctx->extent_page = extent_page;
	ctx->page = page;
	ctx->keep_out = keep;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->msg_fn = blob_insert_cluster_msg;

	spdk_thread_send_msg(blob->bs->md_thread, _blob_cluster_op, ctx);
}

static void
blob_free_cluster_msg(void *arg)
{
	struct spdk_blob_cluster_op_ctx *ctx = arg;
	uint32_t *extent_page;

	ctx->cluster = bs_lba_to_cluster(ctx->blob->bs, ctx->blob->active.clusters[ctx->cluster_num]);

	/* There were concurrent unmaps to the same cluster, only release the cluster on the first one */
	if (ctx->cluster == 0) {
		blob_op_cluster_msg_cb(ctx, 0);
		return;
	}

	ctx->blob->active.clusters[ctx->cluster_num] = 0;
	if (ctx->cluster != 0) {
		ctx->blob->active.num_allocated_clusters--;
	}

	if (ctx->blob->use_extent_table == false) {
		/* Extent table is not used, proceed with sync of md that will only use extents_rle. */
		spdk_spin_lock(&ctx->blob->bs->used_lock);
		bs_release_cluster(ctx->blob->bs, ctx->cluster);
		spdk_spin_unlock(&ctx->blob->bs->used_lock);
		ctx->blob->state = SPDK_BLOB_STATE_DIRTY;
		blob_sync_md(ctx->blob, blob_op_cluster_msg_cb, ctx);
		return;
	}

	extent_page = bs_cluster_to_extent_page(ctx->blob, ctx->cluster_num);

	/* There shouldn't be parallel release operations on same cluster */
	assert(*extent_page == ctx->extent_page);

	blob_write_extent_page(ctx->blob, *extent_page, ctx->cluster_num, ctx->page,
			       blob_free_cluster_update_ep_cb, ctx);
}


static void
blob_free_cluster_on_md_thread(struct spdk_blob *blob, uint32_t cluster_num, uint32_t extent_page,
			       struct spdk_blob_md_page *page, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct spdk_blob_cluster_op_ctx *ctx;

	ctx = calloc(1, sizeof(*ctx));
	if (ctx == NULL) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->thread = spdk_get_thread();
	ctx->blob = blob;
	ctx->cluster_num = cluster_num;
	ctx->extent_page = extent_page;
	ctx->page = page;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->msg_fn = blob_free_cluster_msg;

	spdk_thread_send_msg(blob->bs->md_thread, _blob_cluster_op, ctx);
}

/* START spdk_blob_close */

static void
blob_close_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_blob *blob = cb_arg;

	/*
	 * On any error except -ENOMEM the metadata could not be written and will
	 * not be retried by close; the blob is closed anyway so that teardown on a
	 * failing base completes. -ENOMEM means an allocation failed, normally
	 * before the blob's md pages were written (the super block or extent
	 * pages may have been; a bs_dev may also complete an I/O with -ENOMEM);
	 * the blob stays open and dirty, and a retry is safe at any step
	 * (blob_persist_failed()).
	 */
	if (bserrno != -ENOMEM) {
		blob->open_ref--;
		if (blob->open_ref == 0) {
			/*
			 * Blobs with active.num_pages == 0 are deleted blobs.
			 *  these blobs are removed from the blob_store list
			 *  when the deletion process starts - so don't try to
			 *  remove them again.
			 */
			if (blob->active.num_pages > 0) {
				spdk_bit_array_clear(blob->bs->open_blobids, blob->id);
				RB_REMOVE(spdk_blob_tree, &blob->bs->open_blobs, blob);
			}
			blob_free(blob);
		}
	}

	bs_sequence_finish(seq, bserrno);
}

/*
 * Write the blob's metadata if it is dirty, then close it. An abandoned blobstore
 * (spdk_bs_set_abandoned()) writes nothing: the blob is closed without its md save,
 * and the close succeeds. Not while a persist of the blob is in flight, though: that
 * persist still uses the blob, so freeing it now would be a use after free. The close
 * then queues behind it as usual, its own persist fails at the write guard (request.c)
 * with -EIO, and blob_close_cpl() closes the blob anyway.
 */
static void
blob_close_persist(spdk_bs_sequence_t *seq, struct spdk_blob *blob)
{
	if (bs_is_abandoned(blob->bs) && TAILQ_EMPTY(&blob->persists_to_complete)) {
		SPDK_DEBUGLOG(blob, "blob 0x%" PRIx64 ": abandoned blobstore, no md save at close\n",
			      blob->id);
		blob_close_cpl(seq, blob, 0);
		return;
	}

	/* Sync metadata */
	blob_persist(seq, blob, blob_close_cpl, blob);
}

static void
blob_close_esnap_done(void *cb_arg, struct spdk_blob *blob, int bserrno)
{
	spdk_bs_sequence_t	*seq = cb_arg;

	if (bserrno != 0) {
		SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64 ": close failed with error %d\n",
			      blob->id, bserrno);
		/*
		 * The blob stays open: its esnap channels were not destroyed. Keep
		 * the rule of blob_close_cpl() that a close leaves a blob open only
		 * with -ENOMEM. The only other error, -ENODEV from
		 * spdk_for_each_channel() (io_device gone or being unregistered),
		 * cannot happen while a blob is open, as spdk_bs_unload() refuses
		 * to unload then. In both cases nothing of the close was attempted
		 * yet.
		 */
		if (bserrno != -ENOMEM) {
			SPDK_ERRLOG("blob 0x%" PRIx64 ": destroying esnap channels failed: %d\n",
				    blob->id, bserrno);
			bserrno = -ENOMEM;
		}
		bs_sequence_finish(seq, bserrno);
		return;
	}

	SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64 ": closed, syncing metadata on thread %s\n",
		      blob->id, spdk_thread_get_name(spdk_get_thread()));

	blob_close_persist(seq, blob);
}

void
spdk_blob_close(struct spdk_blob *blob, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct spdk_bs_cpl	cpl;
	spdk_bs_sequence_t	*seq;

	blob_verify_md_op(blob);

	SPDK_DEBUGLOG(blob, "Closing blob 0x%" PRIx64 "\n", blob->id);

	if (blob->open_ref == 0) {
		cb_fn(cb_arg, -EBADF);
		return;
	}

	cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
	cpl.u.blob_basic.cb_fn = cb_fn;
	cpl.u.blob_basic.cb_arg = cb_arg;

	seq = bs_sequence_start_bs(blob->bs->md_channel, &cpl);
	if (!seq) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	if (blob->open_ref == 1 && blob_is_esnap_clone(blob)) {
		blob_esnap_destroy_bs_dev_channels(blob, false, blob_close_esnap_done, seq);
		return;
	}

	blob_close_persist(seq, blob);
}

/* END spdk_blob_close */

struct spdk_io_channel *spdk_bs_alloc_io_channel(struct spdk_blob_store *bs)
{
	return spdk_get_io_channel(bs);
}

void
spdk_bs_free_io_channel(struct spdk_io_channel *channel)
{
	blob_esnap_destroy_bs_channel(spdk_io_channel_get_ctx(channel));
	spdk_put_io_channel(channel);
}

void
spdk_blob_io_unmap(struct spdk_blob *blob, struct spdk_io_channel *channel,
		   uint64_t offset, uint64_t length, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	blob_request_submit_op(blob, channel, NULL, offset, length, cb_fn, cb_arg,
			       SPDK_BLOB_UNMAP);
}

void
spdk_blob_io_write_zeroes(struct spdk_blob *blob, struct spdk_io_channel *channel,
			  uint64_t offset, uint64_t length, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	blob_request_submit_op(blob, channel, NULL, offset, length, cb_fn, cb_arg,
			       SPDK_BLOB_WRITE_ZEROES);
}

void
spdk_blob_io_write(struct spdk_blob *blob, struct spdk_io_channel *channel,
		   void *payload, uint64_t offset, uint64_t length,
		   spdk_blob_op_complete cb_fn, void *cb_arg)
{
	blob_request_submit_op(blob, channel, payload, offset, length, cb_fn, cb_arg,
			       SPDK_BLOB_WRITE);
}

void
spdk_blob_io_read(struct spdk_blob *blob, struct spdk_io_channel *channel,
		  void *payload, uint64_t offset, uint64_t length,
		  spdk_blob_op_complete cb_fn, void *cb_arg)
{
	blob_request_submit_op(blob, channel, payload, offset, length, cb_fn, cb_arg,
			       SPDK_BLOB_READ);
}

void
spdk_blob_io_writev(struct spdk_blob *blob, struct spdk_io_channel *channel,
		    struct iovec *iov, int iovcnt, uint64_t offset, uint64_t length,
		    spdk_blob_op_complete cb_fn, void *cb_arg)
{
	blob_request_submit_rw_iov(blob, channel, iov, iovcnt, offset, length, cb_fn, cb_arg, false, NULL);
}

void
spdk_blob_io_readv(struct spdk_blob *blob, struct spdk_io_channel *channel,
		   struct iovec *iov, int iovcnt, uint64_t offset, uint64_t length,
		   spdk_blob_op_complete cb_fn, void *cb_arg)
{
	blob_request_submit_rw_iov(blob, channel, iov, iovcnt, offset, length, cb_fn, cb_arg, true, NULL);
}

void
spdk_blob_io_writev_ext(struct spdk_blob *blob, struct spdk_io_channel *channel,
			struct iovec *iov, int iovcnt, uint64_t offset, uint64_t length,
			spdk_blob_op_complete cb_fn, void *cb_arg, struct spdk_blob_ext_io_opts *io_opts)
{
	blob_request_submit_rw_iov(blob, channel, iov, iovcnt, offset, length, cb_fn, cb_arg, false,
				   io_opts);
}

void
spdk_blob_io_readv_ext(struct spdk_blob *blob, struct spdk_io_channel *channel,
		       struct iovec *iov, int iovcnt, uint64_t offset, uint64_t length,
		       spdk_blob_op_complete cb_fn, void *cb_arg, struct spdk_blob_ext_io_opts *io_opts)
{
	blob_request_submit_rw_iov(blob, channel, iov, iovcnt, offset, length, cb_fn, cb_arg, true,
				   io_opts);
}

struct spdk_bs_iter_ctx {
	int64_t page_num;
	struct spdk_blob_store *bs;

	spdk_blob_op_with_handle_complete cb_fn;
	void *cb_arg;
};

static void
bs_iter_cpl(void *cb_arg, struct spdk_blob *_blob, int bserrno)
{
	struct spdk_bs_iter_ctx *ctx = cb_arg;
	struct spdk_blob_store *bs = ctx->bs;
	spdk_blob_id id;

	if (bserrno == 0) {
		ctx->cb_fn(ctx->cb_arg, _blob, bserrno);
		free(ctx);
		return;
	}

	ctx->page_num++;
	ctx->page_num = spdk_bit_array_find_first_set(bs->used_blobids, ctx->page_num);
	if (ctx->page_num >= spdk_bit_array_capacity(bs->used_blobids)) {
		ctx->cb_fn(ctx->cb_arg, NULL, -ENOENT);
		free(ctx);
		return;
	}

	id = bs_page_to_blobid(ctx->page_num);

	spdk_bs_open_blob(bs, id, bs_iter_cpl, ctx);
}

void
spdk_bs_iter_first(struct spdk_blob_store *bs,
		   spdk_blob_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_bs_iter_ctx *ctx;

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	ctx->page_num = -1;
	ctx->bs = bs;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;

	bs_iter_cpl(ctx, NULL, -1);
}

static void
bs_iter_close_cpl(void *cb_arg, int bserrno)
{
	struct spdk_bs_iter_ctx *ctx = cb_arg;

	bs_iter_cpl(ctx, NULL, -1);
}

void
spdk_bs_iter_next(struct spdk_blob_store *bs, struct spdk_blob *blob,
		  spdk_blob_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_bs_iter_ctx *ctx;

	assert(blob != NULL);

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	ctx->page_num = bs_blobid_to_page(blob->id);
	ctx->bs = bs;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;

	/* Close the existing blob */
	spdk_blob_close(blob, bs_iter_close_cpl, ctx);
}

static int
blob_set_xattr(struct spdk_blob *blob, const char *name, const void *value,
	       uint16_t value_len, bool internal)
{
	struct spdk_xattr_tailq *xattrs;
	struct spdk_xattr	*xattr;
	size_t			desc_size;
	void			*tmp;

	blob_verify_md_op(blob);

	if (blob->md_ro) {
		return -EPERM;
	}

	desc_size = sizeof(struct spdk_blob_md_descriptor_xattr) + strlen(name) + value_len;
	if (desc_size > SPDK_BS_MAX_DESC_SIZE) {
		SPDK_DEBUGLOG(blob, "Xattr '%s' of size %zu does not fix into single page %zu\n", name,
			      desc_size, SPDK_BS_MAX_DESC_SIZE);
		return -ENOMEM;
	}

	if (internal) {
		xattrs = &blob->xattrs_internal;
		blob->invalid_flags |= SPDK_BLOB_INTERNAL_XATTR;
	} else {
		xattrs = &blob->xattrs;
	}

	TAILQ_FOREACH(xattr, xattrs, link) {
		if (!strcmp(name, xattr->name)) {
			tmp = malloc(value_len);
			if (!tmp) {
				return -ENOMEM;
			}

			free(xattr->value);
			xattr->value_len = value_len;
			xattr->value = tmp;
			memcpy(xattr->value, value, value_len);

			blob->state = SPDK_BLOB_STATE_DIRTY;

			return 0;
		}
	}

	xattr = calloc(1, sizeof(*xattr));
	if (!xattr) {
		return -ENOMEM;
	}

	xattr->name = strdup(name);
	if (!xattr->name) {
		free(xattr);
		return -ENOMEM;
	}

	xattr->value_len = value_len;
	xattr->value = malloc(value_len);
	if (!xattr->value) {
		free(xattr->name);
		free(xattr);
		return -ENOMEM;
	}
	memcpy(xattr->value, value, value_len);
	TAILQ_INSERT_TAIL(xattrs, xattr, link);

	blob->state = SPDK_BLOB_STATE_DIRTY;

	return 0;
}

int
spdk_blob_set_xattr(struct spdk_blob *blob, const char *name, const void *value,
		    uint16_t value_len)
{
	return blob_set_xattr(blob, name, value, value_len, false);
}

static int
blob_remove_xattr(struct spdk_blob *blob, const char *name, bool internal)
{
	struct spdk_xattr_tailq *xattrs;
	struct spdk_xattr	*xattr;

	blob_verify_md_op(blob);

	if (blob->md_ro) {
		return -EPERM;
	}
	xattrs = internal ? &blob->xattrs_internal : &blob->xattrs;

	TAILQ_FOREACH(xattr, xattrs, link) {
		if (!strcmp(name, xattr->name)) {
			TAILQ_REMOVE(xattrs, xattr, link);
			free(xattr->value);
			free(xattr->name);
			free(xattr);

			if (internal && TAILQ_EMPTY(&blob->xattrs_internal)) {
				blob->invalid_flags &= ~SPDK_BLOB_INTERNAL_XATTR;
			}
			blob->state = SPDK_BLOB_STATE_DIRTY;

			return 0;
		}
	}

	return -ENOENT;
}

int
spdk_blob_remove_xattr(struct spdk_blob *blob, const char *name)
{
	return blob_remove_xattr(blob, name, false);
}

static int
blob_get_xattr_value(struct spdk_blob *blob, const char *name,
		     const void **value, size_t *value_len, bool internal)
{
	struct spdk_xattr	*xattr;
	struct spdk_xattr_tailq *xattrs;

	xattrs = internal ? &blob->xattrs_internal : &blob->xattrs;

	TAILQ_FOREACH(xattr, xattrs, link) {
		if (!strcmp(name, xattr->name)) {
			*value = xattr->value;
			*value_len = xattr->value_len;
			return 0;
		}
	}
	return -ENOENT;
}

int
spdk_blob_get_xattr_value(struct spdk_blob *blob, const char *name,
			  const void **value, size_t *value_len)
{
	blob_verify_md_op(blob);

	return blob_get_xattr_value(blob, name, value, value_len, false);
}

struct spdk_xattr_names {
	uint32_t	count;
	const char	*names[0];
};

static int
blob_get_xattr_names(struct spdk_xattr_tailq *xattrs, struct spdk_xattr_names **names)
{
	struct spdk_xattr	*xattr;
	int			count = 0;

	TAILQ_FOREACH(xattr, xattrs, link) {
		count++;
	}

	*names = calloc(1, sizeof(struct spdk_xattr_names) + count * sizeof(char *));
	if (*names == NULL) {
		return -ENOMEM;
	}

	TAILQ_FOREACH(xattr, xattrs, link) {
		(*names)->names[(*names)->count++] = xattr->name;
	}

	return 0;
}

int
spdk_blob_get_xattr_names(struct spdk_blob *blob, struct spdk_xattr_names **names)
{
	blob_verify_md_op(blob);

	return blob_get_xattr_names(&blob->xattrs, names);
}

uint32_t
spdk_xattr_names_get_count(struct spdk_xattr_names *names)
{
	assert(names != NULL);

	return names->count;
}

const char *
spdk_xattr_names_get_name(struct spdk_xattr_names *names, uint32_t index)
{
	if (index >= names->count) {
		return NULL;
	}

	return names->names[index];
}

void
spdk_xattr_names_free(struct spdk_xattr_names *names)
{
	free(names);
}

struct spdk_bs_type
spdk_bs_get_bstype(struct spdk_blob_store *bs)
{
	return bs->bstype;
}

void
spdk_bs_set_bstype(struct spdk_blob_store *bs, struct spdk_bs_type bstype)
{
	memcpy(&bs->bstype, &bstype, sizeof(bstype));
}

bool
spdk_blob_is_read_only(struct spdk_blob *blob)
{
	assert(blob != NULL);
	return (blob->data_ro || blob->md_ro);
}

bool
spdk_blob_is_snapshot(struct spdk_blob *blob)
{
	struct spdk_blob_list *snapshot_entry;

	assert(blob != NULL);

	snapshot_entry = bs_get_snapshot_entry(blob->bs, blob->id);
	if (snapshot_entry == NULL) {
		return false;
	}

	return true;
}

bool
spdk_blob_is_clone(struct spdk_blob *blob)
{
	assert(blob != NULL);

	if (blob->parent_id != SPDK_BLOBID_INVALID &&
	    blob->parent_id != SPDK_BLOBID_EXTERNAL_SNAPSHOT) {
		assert(spdk_blob_is_thin_provisioned(blob));
		return true;
	}

	return false;
}

bool
spdk_blob_is_thin_provisioned(struct spdk_blob *blob)
{
	assert(blob != NULL);
	return !!(blob->invalid_flags & SPDK_BLOB_THIN_PROV);
}

bool
spdk_blob_is_esnap_clone(const struct spdk_blob *blob)
{
	return blob_is_esnap_clone(blob);
}

static void
blob_update_clear_method(struct spdk_blob *blob)
{
	enum blob_clear_method stored_cm;

	assert(blob != NULL);

	/* If BLOB_CLEAR_WITH_DEFAULT was passed in, use the setting stored
	 * in metadata previously.  If something other than the default was
	 * specified, ignore stored value and used what was passed in.
	 */
	stored_cm = ((blob->md_ro_flags & SPDK_BLOB_CLEAR_METHOD) >> SPDK_BLOB_CLEAR_METHOD_SHIFT);

	if (blob->clear_method == BLOB_CLEAR_WITH_DEFAULT) {
		blob->clear_method = stored_cm;
	} else if (blob->clear_method != stored_cm) {
		SPDK_WARNLOG("Using passed in clear method 0x%x instead of stored value of 0x%x\n",
			     blob->clear_method, stored_cm);
	}
}

spdk_blob_id
spdk_blob_get_parent_snapshot(struct spdk_blob_store *bs, spdk_blob_id blob_id)
{
	struct spdk_blob_list *snapshot_entry = NULL;
	struct spdk_blob_list *clone_entry = NULL;

	TAILQ_FOREACH(snapshot_entry, &bs->snapshots, link) {
		TAILQ_FOREACH(clone_entry, &snapshot_entry->clones, link) {
			if (clone_entry->id == blob_id) {
				return snapshot_entry->id;
			}
		}
	}

	return SPDK_BLOBID_INVALID;
}

int
spdk_blob_get_clones(struct spdk_blob_store *bs, spdk_blob_id blobid, spdk_blob_id *ids,
		     size_t *count)
{
	struct spdk_blob_list *snapshot_entry, *clone_entry;
	size_t n;

	snapshot_entry = bs_get_snapshot_entry(bs, blobid);
	if (snapshot_entry == NULL) {
		*count = 0;
		return 0;
	}

	if (ids == NULL || *count < snapshot_entry->clone_count) {
		*count = snapshot_entry->clone_count;
		return -ENOMEM;
	}
	*count = snapshot_entry->clone_count;

	n = 0;
	TAILQ_FOREACH(clone_entry, &snapshot_entry->clones, link) {
		ids[n++] = clone_entry->id;
	}

	return 0;
}

static void
bs_load_grow_continue(struct spdk_bs_load_ctx *ctx)
{
	int rc;

	if (ctx->super->size == 0) {
		ctx->super->size = ctx->bs->dev->blockcnt * ctx->bs->dev->blocklen;
	}

	/* Parse the super block */
	ctx->bs->clean = 1;
	ctx->bs->cluster_sz = ctx->super->cluster_size;
	ctx->bs->total_clusters = ctx->super->size / ctx->super->cluster_size;
	ctx->bs->md_page_size = ctx->super->md_page_size;
	ctx->bs->io_unit_size = ctx->super->io_unit_size;
	bs_init_per_cluster_fields(ctx->bs);
	rc = spdk_bit_array_resize(&ctx->used_clusters, ctx->bs->total_clusters);
	if (rc < 0) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}
	ctx->bs->md_start = ctx->super->md_start;
	ctx->bs->md_len = ctx->super->md_len;
	ctx->bs->max_used_cluster_mask_len = bs_super_max_used_cluster_mask_len(ctx->super);
	rc = spdk_bit_array_resize(&ctx->bs->open_blobids, ctx->bs->md_len);
	if (rc < 0) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}

	ctx->bs->total_data_clusters = ctx->bs->total_clusters - spdk_divide_round_up(
					       ctx->bs->md_start + ctx->bs->md_len, ctx->bs->pages_per_cluster);
	ctx->bs->super_blob = ctx->super->super_blob;
	memcpy(&ctx->bs->bstype, &ctx->super->bstype, sizeof(ctx->super->bstype));

	if (ctx->super->used_blobid_mask_len == 0 || ctx->super->clean == 0) {
		SPDK_ERRLOG("Can not grow an unclean blobstore, please load it normally to clean it.\n");
		bs_load_ctx_fail(ctx, -EIO);
		return;
	} else {
		bs_load_read_used_pages(ctx);
	}
}

static void
bs_load_grow_super_write_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx	*ctx = cb_arg;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}
	bs_load_grow_continue(ctx);
}

static void
bs_load_grow_used_clusters_write_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx	*ctx = cb_arg;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}

	spdk_free(ctx->mask);
	/* bs_load_grow_continue() may still fail the load, which frees ctx->mask. */
	ctx->mask = NULL;

	bs_sequence_write_dev(ctx->seq, ctx->super, bs_page_to_lba(ctx->bs, 0),
			      bs_byte_to_lba(ctx->bs, sizeof(*ctx->super)),
			      bs_load_grow_super_write_cpl, ctx);
}

static void
bs_load_grow_used_clusters_read_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	uint64_t		lba, lba_count;
	uint64_t		dev_size;
	uint64_t		total_clusters;

	if (bserrno != 0) {
		bs_load_ctx_fail(ctx, bserrno);
		return;
	}

	/* The type must be correct; the length is set below, before anything is written */
	if (ctx->mask->type != SPDK_MD_MASK_TYPE_USED_CLUSTERS) {
		SPDK_NOTICELOG("Used cluster mask: type %" PRIu8 "\n", ctx->mask->type);
		bs_load_ctx_fail(ctx, -EILSEQ);
		return;
	}
	dev_size = ctx->bs->dev->blockcnt * ctx->bs->dev->blocklen;
	total_clusters = dev_size / ctx->super->cluster_size;
	ctx->mask->length = total_clusters;

	lba = bs_page_to_lba(ctx->bs, ctx->super->used_cluster_mask_start);
	lba_count = bs_page_to_lba(ctx->bs, ctx->super->used_cluster_mask_len);
	bs_sequence_write_dev(ctx->seq, ctx->mask, lba, lba_count,
			      bs_load_grow_used_clusters_write_cpl, ctx);
}

static void
bs_load_try_to_grow(struct spdk_bs_load_ctx *ctx)
{
	uint64_t dev_size, total_clusters, used_cluster_mask_len, max_used_cluster_mask;
	uint64_t lba, lba_count, mask_size;

	dev_size = ctx->bs->dev->blockcnt * ctx->bs->dev->blocklen;
	total_clusters = dev_size / ctx->super->cluster_size;
	used_cluster_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
				spdk_divide_round_up(total_clusters, 8),
				ctx->super->md_page_size);
	max_used_cluster_mask = bs_super_max_used_cluster_mask_len(ctx->super);
	/* No necessary to grow or no space to grow (the bit pool counts clusters in 32 bits) */
	if (ctx->super->size >= dev_size || used_cluster_mask_len > max_used_cluster_mask ||
	    total_clusters > UINT32_MAX) {
		SPDK_DEBUGLOG(blob, "No grow\n");
		bs_load_grow_continue(ctx);
		return;
	}

	SPDK_DEBUGLOG(blob, "Resize blobstore\n");

	ctx->super->size = dev_size;
	ctx->super->used_cluster_mask_len = used_cluster_mask_len;
	ctx->super->crc = blob_md_page_calc_crc(ctx->super);

	mask_size = used_cluster_mask_len * ctx->super->md_page_size;
	ctx->mask = spdk_zmalloc(mask_size, 0x1000, NULL, SPDK_ENV_NUMA_ID_ANY,
				 SPDK_MALLOC_DMA);
	if (!ctx->mask) {
		bs_load_ctx_fail(ctx, -ENOMEM);
		return;
	}
	lba = bs_page_to_lba(ctx->bs, ctx->super->used_cluster_mask_start);
	lba_count = bs_page_to_lba(ctx->bs, ctx->super->used_cluster_mask_len);
	bs_sequence_read_dev(ctx->seq, ctx->mask, lba, lba_count,
			     bs_load_grow_used_clusters_read_cpl, ctx);
}

static void
bs_grow_load_super_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_load_ctx *ctx = cb_arg;
	int rc;

	rc = bs_super_validate(ctx->super, ctx->bs);
	if (rc != 0) {
		bs_load_ctx_fail(ctx, rc);
		return;
	}

	bs_super_set_defaults_if_unset(ctx->super);

	bs_load_try_to_grow(ctx);
}

struct spdk_bs_grow_ctx {
	struct spdk_blob_store		*bs;
	struct spdk_bs_super_block	*super;

	struct spdk_bit_pool		*new_used_clusters;
	struct spdk_bs_md_mask		*new_used_clusters_mask;

	spdk_bs_sequence_t		*seq;
};

static void
bs_grow_live_done(struct spdk_bs_grow_ctx *ctx, int bserrno)
{
	if (bserrno != 0) {
		spdk_bit_pool_free(&ctx->new_used_clusters);
	}

	bs_sequence_finish(ctx->seq, bserrno);
	free(ctx->new_used_clusters_mask);
	spdk_free(ctx->super);
	free(ctx);
}

static void
bs_grow_live_super_write_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_grow_ctx	*ctx = cb_arg;
	struct spdk_blob_store *bs = ctx->bs;
	uint64_t total_clusters;

	if (bserrno != 0) {
		bs_grow_live_done(ctx, bserrno);
		return;
	}

	/*
	 * Blobstore is not clean until unload, for now only the super block is up to date.
	 * This is similar to state right after blobstore init, when bs_write_used_md() didn't
	 * yet execute.
	 * When cleanly unloaded, the used md pages will be written out.
	 * In case of unclean shutdown, loading blobstore will go through recovery path correctly
	 * filling out the used_clusters with new size and writing it out.
	 */
	bs->clean = 0;

	/* Reverting the super->size past this point is complex, avoid any error paths
	 * that require to do so. */
	spdk_spin_lock(&bs->used_lock);

	total_clusters = ctx->super->size / ctx->super->cluster_size;

	assert(total_clusters >= spdk_bit_pool_capacity(bs->used_clusters));
	spdk_bit_pool_store_mask(bs->used_clusters, ctx->new_used_clusters_mask);

	assert(total_clusters == spdk_bit_pool_capacity(ctx->new_used_clusters));
	spdk_bit_pool_load_mask(ctx->new_used_clusters, ctx->new_used_clusters_mask);

	spdk_bit_pool_free(&bs->used_clusters);
	bs->used_clusters = ctx->new_used_clusters;

	bs->total_clusters = total_clusters;
	bs->total_data_clusters = bs->total_clusters - spdk_divide_round_up(
					  bs->md_start + bs->md_len, bs->pages_per_cluster);

	bs->num_free_clusters = spdk_bit_pool_count_free(bs->used_clusters);
	assert(ctx->bs->num_free_clusters <= ctx->bs->total_clusters);
	spdk_spin_unlock(&bs->used_lock);

	bs_grow_live_done(ctx, 0);
}

static void
bs_grow_live_load_super_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
{
	struct spdk_bs_grow_ctx *ctx = cb_arg;
	uint64_t dev_size, total_clusters, used_cluster_mask_len, max_used_cluster_mask;
	int rc;

	if (bserrno != 0) {
		bs_grow_live_done(ctx, bserrno);
		return;
	}

	rc = bs_super_validate(ctx->super, ctx->bs);
	if (rc != 0) {
		bs_grow_live_done(ctx, rc);
		return;
	}

	bs_super_set_defaults_if_unset(ctx->super);

	dev_size = ctx->bs->dev->blockcnt * ctx->bs->dev->blocklen;
	total_clusters = dev_size / ctx->super->cluster_size;
	used_cluster_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
				spdk_divide_round_up(total_clusters, 8),
				ctx->super->md_page_size);
	max_used_cluster_mask = bs_super_max_used_cluster_mask_len(ctx->super);
	/* Only checking dev_size. Since it can change, but total_clusters remain the same. */
	if (dev_size == ctx->super->size) {
		SPDK_DEBUGLOG(blob, "No need to grow blobstore\n");
		bs_grow_live_done(ctx, 0);
		return;
	}
	/*
	 * Blobstore cannot be shrunk, so check before if:
	 * - new size of the device is smaller than size in super_block
	 * - new total number of clusters is smaller than used_clusters bit_pool
	 * - there is enough space in metadata for used_cluster_mask to be written out
	 * - the new total number of clusters fits the bit pool, which counts in 32 bits
	 */
	if (dev_size < ctx->super->size ||
	    total_clusters < spdk_bit_pool_capacity(ctx->bs->used_clusters) ||
	    used_cluster_mask_len > max_used_cluster_mask ||
	    total_clusters > UINT32_MAX) {
		SPDK_DEBUGLOG(blob, "No space to grow blobstore\n");
		bs_grow_live_done(ctx, -ENOSPC);
		return;
	}

	SPDK_DEBUGLOG(blob, "Resizing blobstore\n");

	ctx->new_used_clusters_mask = calloc(1, total_clusters);
	if (!ctx->new_used_clusters_mask) {
		bs_grow_live_done(ctx, -ENOMEM);
		return;
	}
	ctx->new_used_clusters = spdk_bit_pool_create(total_clusters);
	if (!ctx->new_used_clusters) {
		bs_grow_live_done(ctx, -ENOMEM);
		return;
	}

	ctx->super->clean = 0;
	ctx->super->size = dev_size;
	ctx->super->used_cluster_mask_len = used_cluster_mask_len;
	bs_write_super(seq, ctx->bs, ctx->super, bs_grow_live_super_write_cpl, ctx);
}

void
spdk_bs_grow_live(struct spdk_blob_store *bs,
		  spdk_bs_op_complete cb_fn, void *cb_arg)
{
	struct spdk_bs_cpl	cpl;
	struct spdk_bs_grow_ctx *ctx;

	assert(spdk_get_thread() == bs->md_thread);

	SPDK_DEBUGLOG(blob, "Growing blobstore on dev %p\n", bs->dev);

	cpl.type = SPDK_BS_CPL_TYPE_BS_BASIC;
	cpl.u.bs_basic.cb_fn = cb_fn;
	cpl.u.bs_basic.cb_arg = cb_arg;

	ctx = calloc(1, sizeof(struct spdk_bs_grow_ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}
	ctx->bs = bs;

	ctx->super = spdk_zmalloc(sizeof(*ctx->super), 0x1000, NULL,
				  SPDK_ENV_NUMA_ID_ANY, SPDK_MALLOC_DMA);
	if (!ctx->super) {
		free(ctx);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->seq = bs_sequence_start_bs(bs->md_channel, &cpl);
	if (!ctx->seq) {
		spdk_free(ctx->super);
		free(ctx);
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	/* Read the super block */
	bs_sequence_read_dev(ctx->seq, ctx->super, bs_page_to_lba(bs, 0),
			     bs_byte_to_lba(bs, sizeof(*ctx->super)),
			     bs_grow_live_load_super_cpl, ctx);
}

void
spdk_bs_grow(struct spdk_bs_dev *dev, struct spdk_bs_opts *o,
	     spdk_bs_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_blob_store	*bs;
	struct spdk_bs_cpl	cpl;
	struct spdk_bs_load_ctx *ctx;
	struct spdk_bs_opts	opts = {};
	int err;

	SPDK_DEBUGLOG(blob, "Loading blobstore from dev %p\n", dev);

	if ((dev->phys_blocklen % dev->blocklen) != 0) {
		SPDK_DEBUGLOG(blob, "unsupported dev block length of %d\n", dev->blocklen);
		dev->destroy(dev);
		cb_fn(cb_arg, NULL, -EINVAL);
		return;
	}

	spdk_bs_opts_init(&opts, sizeof(opts));
	if (o) {
		if (bs_opts_copy(o, &opts)) {
			dev->destroy(dev);
			cb_fn(cb_arg, NULL, -EINVAL);
			return;
		}
	}

	if (opts.max_md_ops == 0 || opts.max_channel_ops == 0) {
		dev->destroy(dev);
		cb_fn(cb_arg, NULL, -EINVAL);
		return;
	}

	err = bs_alloc(dev, &opts, &bs, &ctx);
	if (err) {
		dev->destroy(dev);
		cb_fn(cb_arg, NULL, err);
		return;
	}

	cpl.type = SPDK_BS_CPL_TYPE_BS_HANDLE;
	cpl.u.bs_handle.cb_fn = cb_fn;
	cpl.u.bs_handle.cb_arg = cb_arg;
	cpl.u.bs_handle.bs = bs;

	ctx->seq = bs_sequence_start_bs(bs->md_channel, &cpl);
	if (!ctx->seq) {
		spdk_free(ctx->super);
		free(ctx);
		bs_free(bs);
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	/* Read the super block */
	bs_sequence_read_dev(ctx->seq, ctx->super, bs_page_to_lba(bs, 0),
			     bs_byte_to_lba(bs, sizeof(*ctx->super)),
			     bs_grow_load_super_cpl, ctx);
}

int
spdk_blob_get_esnap_id(struct spdk_blob *blob, const void **id, size_t *len)
{
	if (!blob_is_esnap_clone(blob)) {
		return -EINVAL;
	}

	return blob_get_xattr_value(blob, BLOB_EXTERNAL_SNAPSHOT_ID, id, len, true);
}

struct spdk_io_channel *
blob_esnap_get_io_channel(struct spdk_io_channel *ch, struct spdk_blob *blob)
{
	struct spdk_bs_channel		*bs_channel = spdk_io_channel_get_ctx(ch);
	struct spdk_bs_dev		*bs_dev = blob->back_bs_dev;
	struct blob_esnap_channel	find = {};
	struct blob_esnap_channel	*esnap_channel, *existing;

	find.blob_id = blob->id;
	esnap_channel = RB_FIND(blob_esnap_channel_tree, &bs_channel->esnap_channels, &find);
	if (spdk_likely(esnap_channel != NULL)) {
		SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64 ": using cached channel on thread %s\n",
			      blob->id, spdk_thread_get_name(spdk_get_thread()));
		return esnap_channel->channel;
	}

	SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64 ": allocating channel on thread %s\n",
		      blob->id, spdk_thread_get_name(spdk_get_thread()));

	esnap_channel = calloc(1, sizeof(*esnap_channel));
	if (esnap_channel == NULL) {
		SPDK_NOTICELOG("blob 0x%" PRIx64 " channel allocation failed: no memory\n",
			       find.blob_id);
		return NULL;
	}
	esnap_channel->channel = bs_dev->create_channel(bs_dev);
	if (esnap_channel->channel == NULL) {
		SPDK_NOTICELOG("blob 0x%" PRIx64 " back channel allocation failed\n", blob->id);
		free(esnap_channel);
		return NULL;
	}
	esnap_channel->blob_id = find.blob_id;
	esnap_channel->bs_dev = bs_dev;
	existing = RB_INSERT(blob_esnap_channel_tree, &bs_channel->esnap_channels, esnap_channel);
	if (spdk_unlikely(existing != NULL)) {
		/*
		 * This should be unreachable: all modifications to this tree happen on this thread.
		 */
		SPDK_ERRLOG("blob 0x%" PRIx64 "lost race to allocate a channel\n", find.blob_id);
		assert(false);

		bs_dev->destroy_channel(bs_dev, esnap_channel->channel);
		free(esnap_channel);

		return existing->channel;
	}

	return esnap_channel->channel;
}

static int
blob_esnap_channel_compare(struct blob_esnap_channel *c1, struct blob_esnap_channel *c2)
{
	return (c1->blob_id < c2->blob_id ? -1 : c1->blob_id > c2->blob_id);
}

struct blob_esnap_destroy_ctx {
	spdk_blob_op_with_handle_complete	cb_fn;
	void					*cb_arg;
	struct spdk_blob			*blob;
	struct spdk_bs_dev			*back_bs_dev;
	bool					abort_io;
};

static void
blob_esnap_destroy_channels_done(struct spdk_io_channel_iter *i, int status)
{
	struct blob_esnap_destroy_ctx	*ctx = spdk_io_channel_iter_get_ctx(i);
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_blob_store		*bs = blob->bs;

	SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64 ": done destroying channels for this blob\n",
		      blob->id);

	if (ctx->cb_fn != NULL) {
		ctx->cb_fn(ctx->cb_arg, blob, status);
	}
	free(ctx);

	bs->esnap_channels_unloading--;
	if (bs->esnap_channels_unloading == 0 && bs->esnap_unload_cb_fn != NULL) {
		spdk_bs_unload(bs, bs->esnap_unload_cb_fn, bs->esnap_unload_cb_arg);
	}
}

static void
blob_esnap_destroy_one_channel(struct spdk_io_channel_iter *i)
{
	struct blob_esnap_destroy_ctx	*ctx = spdk_io_channel_iter_get_ctx(i);
	struct spdk_blob		*blob = ctx->blob;
	struct spdk_bs_dev		*bs_dev = ctx->back_bs_dev;
	struct spdk_io_channel		*channel = spdk_io_channel_iter_get_channel(i);
	struct spdk_bs_channel		*bs_channel = spdk_io_channel_get_ctx(channel);
	struct blob_esnap_channel	*esnap_channel;
	struct blob_esnap_channel	find = {};

	assert(spdk_get_thread() == spdk_io_channel_get_thread(channel));

	find.blob_id = blob->id;
	esnap_channel = RB_FIND(blob_esnap_channel_tree, &bs_channel->esnap_channels, &find);
	if (esnap_channel != NULL) {
		SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64 ": destroying channel on thread %s\n",
			      blob->id, spdk_thread_get_name(spdk_get_thread()));
		RB_REMOVE(blob_esnap_channel_tree, &bs_channel->esnap_channels, esnap_channel);

		if (ctx->abort_io) {
			spdk_bs_user_op_t *op, *tmp;

			TAILQ_FOREACH_SAFE(op, &bs_channel->queued_io, link, tmp) {
				if (op->back_channel == esnap_channel->channel) {
					TAILQ_REMOVE(&bs_channel->queued_io, op, link);
					bs_user_op_abort(op, -EIO);
				}
			}
		}

		bs_dev->destroy_channel(bs_dev, esnap_channel->channel);
		free(esnap_channel);
	}

	spdk_for_each_channel_continue(i, 0);
}

/*
 * Destroy the channels of bs_dev for a specific blob on each thread with a blobstore channel.
 * bs_dev is the blob's external snapshot, or the one it had until a detach.
 */
static void
blob_esnap_destroy_dev_channels(struct spdk_blob *blob, struct spdk_bs_dev *bs_dev, bool abort_io,
				spdk_blob_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct blob_esnap_destroy_ctx	*ctx;

	ctx = calloc(1, sizeof(*ctx));
	if (ctx == NULL) {
		if (cb_fn != NULL) {
			cb_fn(cb_arg, blob, -ENOMEM);
		}
		return;
	}
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->blob = blob;
	ctx->back_bs_dev = bs_dev;
	ctx->abort_io = abort_io;

	SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64 ": destroying channels for this blob\n",
		      blob->id);

	blob->bs->esnap_channels_unloading++;
	spdk_for_each_channel(blob->bs, blob_esnap_destroy_one_channel, ctx,
			      blob_esnap_destroy_channels_done);
}

/*
 * Destroy the channels for a specific blob on each thread with a blobstore channel. This should be
 * used when closing an esnap clone blob and after decoupling from the parent.
 */
static void
blob_esnap_destroy_bs_dev_channels(struct spdk_blob *blob, bool abort_io,
				   spdk_blob_op_with_handle_complete cb_fn, void *cb_arg)
{
	if (!blob_is_esnap_clone(blob) || blob->back_bs_dev == NULL) {
		if (cb_fn != NULL) {
			cb_fn(cb_arg, blob, 0);
		}
		return;
	}

	blob_esnap_destroy_dev_channels(blob, blob->back_bs_dev, abort_io, cb_fn, cb_arg);
}

/*
 * Destroy all bs_dev channels on a specific blobstore channel. This should be used when a
 * bs_channel is destroyed. Each goes back through the destroy_channel() of the device that made
 * it, as the per-blob sweep's do: spdk_put_io_channel() alone left a bdev device's channel count
 * above zero, and the device was never freed.
 */
static void
blob_esnap_destroy_bs_channel(struct spdk_bs_channel *ch)
{
	struct blob_esnap_channel *esnap_channel, *esnap_channel_tmp;

	assert(spdk_get_thread() == spdk_io_channel_get_thread(spdk_io_channel_from_ctx(ch)));

	SPDK_DEBUGLOG(blob_esnap, "destroying channels on thread %s\n",
		      spdk_thread_get_name(spdk_get_thread()));
	RB_FOREACH_SAFE(esnap_channel, blob_esnap_channel_tree, &ch->esnap_channels,
			esnap_channel_tmp) {
		SPDK_DEBUGLOG(blob_esnap, "blob 0x%" PRIx64
			      ": destroying one channel in thread %s\n",
			      esnap_channel->blob_id, spdk_thread_get_name(spdk_get_thread()));
		RB_REMOVE(blob_esnap_channel_tree, &ch->esnap_channels, esnap_channel);
		esnap_channel->bs_dev->destroy_channel(esnap_channel->bs_dev, esnap_channel->channel);
		free(esnap_channel);
	}
	SPDK_DEBUGLOG(blob_esnap, "done destroying channels on thread %s\n",
		      spdk_thread_get_name(spdk_get_thread()));
}

static void
blob_set_back_bs_dev_done(void *_ctx, int bserrno)
{
	struct set_bs_dev_ctx	*ctx = _ctx;

	if (bserrno != 0) {
		/* Even though the unfreeze failed, the update may have succeed. */
		SPDK_ERRLOG("blob 0x%" PRIx64 ": unfreeze failed with error %d\n", ctx->blob->id,
			    bserrno);
	}
	ctx->cb_fn(ctx->cb_arg, ctx->bserrno);
	free(ctx);
}

static void
blob_frozen_set_back_bs_dev(void *_ctx, struct spdk_blob *blob, int bserrno)
{
	struct set_bs_dev_ctx	*ctx = _ctx;
	int rc;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 ": failed to release old back_bs_dev with error %d\n",
			    blob->id, bserrno);
		ctx->bserrno = bserrno;
		blob_unfreeze_io(blob, blob_set_back_bs_dev_done, ctx);
		return;
	}

	if (blob->back_bs_dev != NULL) {
		blob_unref_back_bs_dev(blob);
	}

	if (ctx->parent_refs_cb_fn) {
		rc = ctx->parent_refs_cb_fn(blob, ctx->parent_refs_cb_arg);
		if (rc != 0) {
			ctx->bserrno = rc;
			blob_unfreeze_io(blob, blob_set_back_bs_dev_done, ctx);
			return;
		}
	}

	SPDK_NOTICELOG("blob 0x%" PRIx64 ": hotplugged back_bs_dev\n", blob->id);
	blob->back_bs_dev = ctx->back_bs_dev;
	ctx->bserrno = 0;

	blob_unfreeze_io(blob, blob_set_back_bs_dev_done, ctx);
}

static void
blob_set_back_bs_dev_frozen(void *_ctx, int bserrno)
{
	struct set_bs_dev_ctx	*ctx = _ctx;
	struct spdk_blob	*blob = ctx->blob;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 ": failed to freeze with error %d\n", blob->id,
			    bserrno);
		ctx->cb_fn(ctx->cb_arg, bserrno);
		free(ctx);
		return;
	}

	/*
	 * This does not prevent future reads from the esnap device because any future IO will
	 * lazily create a new esnap IO channel.
	 */
	blob_esnap_destroy_bs_dev_channels(blob, true, blob_frozen_set_back_bs_dev, ctx);
}

void
spdk_blob_set_esnap_bs_dev(struct spdk_blob *blob, struct spdk_bs_dev *back_bs_dev,
			   spdk_blob_op_complete cb_fn, void *cb_arg)
{
	if (!blob_is_esnap_clone(blob)) {
		SPDK_ERRLOG("blob 0x%" PRIx64 ": not an esnap clone\n", blob->id);
		cb_fn(cb_arg, -EINVAL);
		return;
	}

	blob_set_back_bs_dev(blob, back_bs_dev, NULL, NULL, cb_fn, cb_arg);
}

/* START spdk_bs_blob_detach_external_parent */

static void
bs_detach_external_parent_finish(void *cb_arg, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob detach external parent finish error %d\n", bserrno);
		if (ctx->bserrno == 0) {
			ctx->bserrno = bserrno;
		}
	}

	ctx->cb_fn(ctx->cb_arg, ctx->bserrno);
	free(ctx);
}

static void
bs_detach_external_parent_close_blob(void *cb_arg, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;
	struct spdk_blob *blob = ctx->blob;

	if (bserrno != 0 && ctx->bserrno == 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 ": error %d in metadata sync\n", blob->id, bserrno);
		ctx->bserrno = bserrno;
	}

	/* Revert md_ro to original state */
	blob->md_ro = ctx->blob_md_ro;
	blob->locked_operation_in_progress = false;

	spdk_blob_close(blob, bs_detach_external_parent_finish, ctx);
}

static void
bs_detach_external_parent_unfrozen(void *cb_arg, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;
	struct spdk_blob *blob = ctx->blob;

	if (bserrno != 0 && ctx->bserrno == 0) {
		SPDK_ERRLOG("blob 0x%" PRIx64 ": error %d unfreezing\n", blob->id, bserrno);
		ctx->bserrno = bserrno;
	}
	if (ctx->bserrno != 0) {
		bs_detach_external_parent_close_blob(ctx, 0);
		return;
	}

	spdk_blob_sync_md(blob, bs_detach_external_parent_close_blob, ctx);
}

/*
 * Every thread has seen the external snapshot flag cleared, and the blob has no channel to the
 * external snapshot left on any thread: make the zeroes device the back device, destroy the
 * external snapshot's device (for a bdev, this closes its descriptor and so releases its claim),
 * and remove the rest of the reference.
 */
static void
bs_detach_external_parent_channels_destroyed(void *cb_arg, struct spdk_blob *blob, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;
	struct spdk_bs_dev *esnap_bs_dev = ctx->parent.u.esnap.back_bs_dev;
	int rc;

	if (bserrno != 0) {
		/* Only the sweep's context could not be allocated: no thread was visited. */
		SPDK_ERRLOG("blob 0x%" PRIx64 ": error %d destroying the external snapshot's "
			    "channels\n", blob->id, bserrno);
		blob->invalid_flags |= SPDK_BLOB_EXTERNAL_SNAPSHOT;
		ctx->bserrno = bserrno;
		blob_unfreeze_io(blob, bs_detach_external_parent_unfrozen, ctx);
		return;
	}

	assert(blob->back_bs_dev == esnap_bs_dev);
	blob->back_bs_dev = bs_create_zeroes_dev();
	esnap_bs_dev->destroy(esnap_bs_dev);
	ctx->parent.u.esnap.back_bs_dev = NULL;

	rc = blob_remove_xattr(blob, BLOB_EXTERNAL_SNAPSHOT_ID, true);
	if (rc != 0) {
		/* A blob loads as an esnap clone only with the xattr; without the flag, a stray one
		 * would be ignored. */
		SPDK_ERRLOG("blob 0x%" PRIx64 ": error %d removing the " BLOB_EXTERNAL_SNAPSHOT_ID
			    " xattr\n", blob->id, rc);
	}
	blob->parent_id = SPDK_BLOBID_INVALID;
	/* blob_remove_xattr() marks the blob dirty only when it removed the xattr: the flag must
	 * reach the disk in any case. */
	blob->state = SPDK_BLOB_STATE_DIRTY;

	blob_unfreeze_io(blob, bs_detach_external_parent_unfrozen, ctx);
}

/*
 * The blob is frozen: no cluster allocation or free of the blob is in flight on any channel, and
 * every op submitted to the blob from now on is queued (queued_io) until the unfreeze, with one
 * exception. blob_request_submit_op_split() (an op that crosses a cluster boundary, as a
 * discard or a Write Zeroes from vbdev_lvol may) starts its sequence before its pieces meet the
 * freeze, and bs_sequence_start_blob() takes the blob's channel to the external snapshot,
 * creating it if the thread has none. So the flag is cleared first, and only then are the
 * channels destroyed: a thread creates no channel to the external snapshot once it has seen the
 * flag cleared, and it has seen it by the time the sweep visits it (the sweep's message comes
 * after the store); a channel created before that is in the thread's tree when the sweep visits
 * it, and is destroyed. The external snapshot stays the back device until the sweep is over, so
 * that a thread that still sees the flag set creates the channel on a device that is alive.
 * (blob_set_back_bs_dev() destroys the channels first and clears the flag afterwards: a split op
 * in between leaves a channel on the destroyed device that nothing destroys.)
 *
 * Not covered: a read of a hole that was in flight to the external snapshot when the freeze
 * started still uses its channel; a freeze does not wait for reads.
 */
static void
bs_detach_external_parent_frozen(void *cb_arg, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;
	struct spdk_blob *blob = ctx->blob;

	if (bserrno != 0) {
		/* blob_freeze_io() failed before it froze anything */
		SPDK_ERRLOG("blob 0x%" PRIx64 ": error %d freezing\n", blob->id, bserrno);
		ctx->bserrno = bserrno;
		bs_detach_external_parent_close_blob(ctx, 0);
		return;
	}

	ctx->parent.u.esnap.back_bs_dev = blob->back_bs_dev;
	blob->invalid_flags &= ~SPDK_BLOB_EXTERNAL_SNAPSHOT;
	blob_esnap_destroy_dev_channels(blob, ctx->parent.u.esnap.back_bs_dev, false,
					bs_detach_external_parent_channels_destroyed, ctx);
}

static void
bs_detach_external_parent_blob_open_cpl(void *cb_arg, struct spdk_blob *blob, int bserrno)
{
	struct set_parent_ctx *ctx = cb_arg;

	if (bserrno != 0) {
		SPDK_ERRLOG("blob open error %d\n", bserrno);
		ctx->bserrno = bserrno;
		bs_detach_external_parent_finish(ctx, 0);
		return;
	}

	ctx->blob = blob;
	ctx->blob_md_ro = blob->md_ro;

	if (blob->locked_operation_in_progress) {
		SPDK_DEBUGLOG(blob, "Cannot detach blob 0x%" PRIx64
			      " - another operation in progress\n", blob->id);
		ctx->bserrno = -EBUSY;
		goto error;
	}

	if (!blob_is_esnap_clone(blob)) {
		if (blob->parent_id == SPDK_BLOBID_INVALID && spdk_blob_is_thin_provisioned(blob)) {
			/*
			 * Detached already. After a detach whose md writes failed (its sync's, and
			 * the close's, which writes a dirty blob again), the change is in memory
			 * only and the blob dirty (blob_persist_failed()): write it, under the
			 * lock. md_ro is cleared as for the detach itself: the sync of an md_ro
			 * blob writes nothing.
			 */
			blob->locked_operation_in_progress = true;
			blob->md_ro = false;
			spdk_blob_sync_md(blob, bs_detach_external_parent_close_blob, ctx);
			return;
		}
		SPDK_ERRLOG("blob 0x%" PRIx64 " is not an esnap clone\n", blob->id);
		ctx->bserrno = -EINVAL;
		goto error;
	}

	if (blob->back_bs_dev == NULL || spdk_blob_is_degraded(blob)) {
		SPDK_ERRLOG("blob 0x%" PRIx64 ": its external snapshot is missing\n", blob->id);
		ctx->bserrno = -ENODEV;
		goto error;
	}

	blob->locked_operation_in_progress = true;

	/* Temporarily override md_ro flag for MD modification */
	blob->md_ro = false;

	blob_freeze_io(blob, bs_detach_external_parent_frozen, ctx);
	return;

error:
	spdk_blob_close(blob, bs_detach_external_parent_finish, ctx);
}

void
spdk_bs_blob_detach_external_parent(struct spdk_blob_store *bs, spdk_blob_id blob_id,
				    spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct set_parent_ctx *ctx;

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->bs = bs;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;
	ctx->bserrno = 0;

	spdk_bs_open_blob(bs, blob_id, bs_detach_external_parent_blob_open_cpl, ctx);
}
/* END spdk_bs_blob_detach_external_parent */

struct spdk_bs_dev *
spdk_blob_get_esnap_bs_dev(const struct spdk_blob *blob)
{
	if (!blob_is_esnap_clone(blob)) {
		SPDK_ERRLOG("blob 0x%" PRIx64 ": not an esnap clone\n", blob->id);
		return NULL;
	}

	return blob->back_bs_dev;
}

bool
spdk_blob_is_degraded(const struct spdk_blob *blob)
{
	if (blob->bs->dev->is_degraded != NULL && blob->bs->dev->is_degraded(blob->bs->dev)) {
		return true;
	}
	if (blob->back_bs_dev == NULL || blob->back_bs_dev->is_degraded == NULL) {
		return false;
	}

	return blob->back_bs_dev->is_degraded(blob->back_bs_dev);
}

SPDK_LOG_REGISTER_COMPONENT(blob)
SPDK_LOG_REGISTER_COMPONENT(blob_esnap)

static void
blob_trace(void)
{
	struct spdk_trace_tpoint_opts opts[] = {
		{
			"BLOB_REQ_SET_START", TRACE_BLOB_REQ_SET_START,
			OWNER_TYPE_NONE, OBJECT_BLOB_CB_ARG, 1,
			{
				{ "ctx", SPDK_TRACE_ARG_TYPE_PTR, 8 }
			}
		},
		{
			"BLOB_REQ_SET_COMPLETE", TRACE_BLOB_REQ_SET_COMPLETE,
			OWNER_TYPE_NONE, OBJECT_BLOB_CB_ARG, 0,
			{
				{ "ctx", SPDK_TRACE_ARG_TYPE_PTR, 8 }
			}
		},
	};

	spdk_trace_register_object(OBJECT_BLOB_CB_ARG, 'a');
	spdk_trace_register_description_ext(opts, SPDK_COUNTOF(opts));
	spdk_trace_tpoint_register_relation(TRACE_BDEV_IO_START, OBJECT_BLOB_CB_ARG, 1);
	spdk_trace_tpoint_register_relation(TRACE_BDEV_IO_DONE, OBJECT_BLOB_CB_ARG, 0);
}
SPDK_TRACE_REGISTER_FN(blob_trace, "blob", TRACE_GROUP_BLOB)
