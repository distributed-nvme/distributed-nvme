/*   SPDX-License-Identifier: BSD-3-Clause
 *   Copyright (C) 2017 Intel Corporation.
 *   All rights reserved.
 *   Copyright (c) 2022-2023 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 */

#include "spdk_internal/cunit.h"
#include "spdk/blob.h"
#include "spdk/util.h"

#include "spdk/bdev_module.h"
#include "thread/thread_internal.h"

#include "common/lib/ut_multithread.c"
#include "lvol/lvol.c"

#define DEV_BUFFER_SIZE (64 * 1024 * 1024)
#define DEV_BUFFER_BLOCKLEN (4096)
#define DEV_BUFFER_BLOCKCNT (DEV_BUFFER_SIZE / DEV_BUFFER_BLOCKLEN)
#define BS_CLUSTER_SIZE (1024 * 1024)
#define BS_FREE_CLUSTERS (DEV_BUFFER_SIZE / BS_CLUSTER_SIZE)
#define BS_PAGE_SIZE (4096)

#define SPDK_BLOB_OPTS_CLUSTER_SZ (1024 * 1024)
#define SPDK_BLOB_OPTS_NUM_MD_PAGES UINT32_MAX
#define SPDK_BLOB_OPTS_MAX_MD_OPS 32
#define SPDK_BLOB_OPTS_MAX_CHANNEL_OPS 512

#define SPDK_BLOB_THIN_PROV (1ULL << 0)


DEFINE_STUB(spdk_bdev_get_name, const char *, (const struct spdk_bdev *bdev), NULL);
DEFINE_STUB(spdk_bdev_get_by_name, struct spdk_bdev *, (const char *name), NULL);
DEFINE_STUB(spdk_bdev_create_bs_dev_ro, int,
	    (const char *bdev_name, spdk_bdev_event_cb_t event_cb, void *event_ctx,
	     struct spdk_bs_dev **bs_dev), -ENOTSUP);
DEFINE_STUB(spdk_blob_is_esnap_clone, bool, (const struct spdk_blob *blob), false);
DEFINE_STUB(spdk_blob_is_degraded, bool, (const struct spdk_blob *blob), false);
DEFINE_STUB_V(spdk_bs_grow_live,
	      (struct spdk_blob_store *bs, spdk_bs_op_complete cb_fn, void *cb_arg));


const char *uuid = "828d9766-ae50-11e7-bd8d-001e67edf350";

struct spdk_blob {
	spdk_blob_id		id;
	uint32_t		ref;
	struct spdk_blob_store *bs;
	int			close_status;
	int			open_status;
	int			load_status;
	TAILQ_ENTRY(spdk_blob)	link;
	char			uuid[SPDK_UUID_STRING_LEN];
	char			name[SPDK_LVS_NAME_MAX];
	bool			thin_provisioned;
	struct spdk_bs_dev	*back_bs_dev;
	uint64_t		num_clusters;
};

int g_lvserrno;
int g_close_super_status;
int g_resize_rc;
int g_inflate_rc;
int g_remove_rc;
bool g_lvs_rename_blob_open_error = false;
bool g_blob_read_only = false;
bool g_blob_is_snapshot = false;
struct spdk_lvol_store *g_lvol_store;
struct spdk_lvol *g_lvol;
spdk_blob_id g_blobid = 1;
struct spdk_io_channel *g_io_channel;
struct lvol_ut_bs_dev g_esnap_dev;

struct spdk_blob_store {
	struct spdk_bs_opts	bs_opts;
	spdk_blob_id		super_blobid;
	TAILQ_HEAD(, spdk_blob)	blobs;
	int			get_super_status;
	spdk_bs_esnap_dev_create esnap_bs_dev_create;
	/* spdk_bs_set_abandoned() was called */
	bool			abandoned;
};

struct lvol_ut_bs_dev {
	struct spdk_bs_dev	bs_dev;
	int			init_status;
	int			load_status;
	struct spdk_blob_store	*bs;
};

struct ut_cb_res {
	void *data;
	int err;
};

void
spdk_bs_inflate_blob(struct spdk_blob_store *bs, struct spdk_io_channel *channel,
		     spdk_blob_id blobid, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	cb_fn(cb_arg, g_inflate_rc);
}

void
spdk_bs_blob_decouple_parent(struct spdk_blob_store *bs, struct spdk_io_channel *channel,
			     spdk_blob_id blobid, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	cb_fn(cb_arg, g_inflate_rc);
}

/*
 * A spdk_bs_blob_hydrate_range() or spdk_bs_blob_detach_external_parent() call, held until
 * ut_held_blob_op_complete() (the blobstore operation is in flight)
 */
struct ut_held_blob_op {
	int			calls;
	struct spdk_blob_store	*bs;
	struct spdk_io_channel	*channel;
	spdk_blob_id		blobid;
	uint64_t		start_cluster;
	uint64_t		num_clusters;
	spdk_blob_op_complete	cb_fn;
	void			*cb_arg;
};
static struct ut_held_blob_op g_hydrate_op;
static struct ut_held_blob_op g_detach_op;

void
spdk_bs_blob_hydrate_range(struct spdk_blob_store *bs, struct spdk_io_channel *channel,
			   spdk_blob_id blobid, uint64_t start_cluster, uint64_t num_clusters,
			   spdk_blob_op_complete cb_fn, void *cb_arg)
{
	SPDK_CU_ASSERT_FATAL(g_hydrate_op.cb_fn == NULL);
	g_hydrate_op.calls++;
	g_hydrate_op.bs = bs;
	g_hydrate_op.channel = channel;
	g_hydrate_op.blobid = blobid;
	g_hydrate_op.start_cluster = start_cluster;
	g_hydrate_op.num_clusters = num_clusters;
	g_hydrate_op.cb_fn = cb_fn;
	g_hydrate_op.cb_arg = cb_arg;
}

void
spdk_bs_blob_detach_external_parent(struct spdk_blob_store *bs, spdk_blob_id blob_id,
				    spdk_blob_op_complete cb_fn, void *cb_arg)
{
	SPDK_CU_ASSERT_FATAL(g_detach_op.cb_fn == NULL);
	g_detach_op.calls++;
	g_detach_op.bs = bs;
	g_detach_op.blobid = blob_id;
	g_detach_op.cb_fn = cb_fn;
	g_detach_op.cb_arg = cb_arg;
}

/* The held blobstore operation completes with rc */
static void
ut_held_blob_op_complete(struct ut_held_blob_op *op, int rc)
{
	spdk_blob_op_complete cb_fn = op->cb_fn;

	SPDK_CU_ASSERT_FATAL(cb_fn != NULL);
	op->cb_fn = NULL;
	cb_fn(op->cb_arg, rc);
}

void
spdk_bs_iter_next(struct spdk_blob_store *bs, struct spdk_blob *b,
		  spdk_blob_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_blob *next;
	int _errno = 0;

	next = TAILQ_NEXT(b, link);
	if (next == NULL) {
		_errno = -ENOENT;
	} else if (next->load_status != 0) {
		_errno = next->load_status;
	}

	cb_fn(cb_arg, next, _errno);
}

void
spdk_bs_iter_first(struct spdk_blob_store *bs,
		   spdk_blob_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_blob *first;
	int _errno = 0;

	first = TAILQ_FIRST(&bs->blobs);
	if (first == NULL) {
		_errno = -ENOENT;
	} else if (first->load_status != 0) {
		_errno = first->load_status;
	}

	cb_fn(cb_arg, first, _errno);
}

uint64_t
spdk_blob_get_num_clusters(struct spdk_blob *blob)
{
	return blob->num_clusters;
}

void
spdk_bs_get_super(struct spdk_blob_store *bs,
		  spdk_blob_op_with_id_complete cb_fn, void *cb_arg)
{
	if (bs->get_super_status != 0) {
		cb_fn(cb_arg, 0, bs->get_super_status);
	} else {
		cb_fn(cb_arg, bs->super_blobid, 0);
	}
}

void
spdk_bs_set_super(struct spdk_blob_store *bs, spdk_blob_id blobid,
		  spdk_bs_op_complete cb_fn, void *cb_arg)
{
	bs->super_blobid = blobid;
	cb_fn(cb_arg, 0);
}

/* The options of the last spdk_bs_load() */
static struct spdk_bs_opts g_bs_load_opts;

void
spdk_bs_load(struct spdk_bs_dev *dev, struct spdk_bs_opts *opts,
	     spdk_bs_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct lvol_ut_bs_dev *ut_dev = SPDK_CONTAINEROF(dev, struct lvol_ut_bs_dev, bs_dev);
	struct spdk_blob_store *bs = NULL;

	SPDK_CU_ASSERT_FATAL(opts != NULL);
	memcpy(&g_bs_load_opts, opts, sizeof(g_bs_load_opts));

	if (ut_dev->load_status == 0) {
		bs = ut_dev->bs;
	}

	cb_fn(cb_arg, bs, ut_dev->load_status);
}

void
spdk_bs_grow(struct spdk_bs_dev *dev, struct spdk_bs_opts *o,
	     spdk_bs_op_with_handle_complete cb_fn, void *cb_arg)
{
	cb_fn(cb_arg, NULL, -EINVAL);
}

/*
 * When set, spdk_bs_alloc_io_channel() hands out a real channel of the blobstore, as the
 * blobstore does (spdk_get_io_channel() of the blobstore, which ut_bs_real_channels_start()
 * registered as an io_device), instead of the fake g_io_channel: spdk_put_io_channel() can give
 * it back. g_bs_real_channels_open counts the real channels created and not destroyed yet.
 */
static bool g_bs_real_channels;
static int g_bs_real_channels_open;
/* spdk_bs_free_io_channel() calls with a real channel */
static int g_bs_free_real_channel_count;
/* When set, spdk_bs_alloc_io_channel() fails (NULL) */
static bool g_bs_alloc_io_channel_fail;

static int
ut_bs_channel_create(void *io_device, void *ctx_buf)
{
	g_bs_real_channels_open++;
	return 0;
}

static void
ut_bs_channel_destroy(void *io_device, void *ctx_buf)
{
	g_bs_real_channels_open--;
}

static void
ut_bs_real_channels_start(struct spdk_blob_store *bs)
{
	spdk_io_device_register(bs, ut_bs_channel_create, ut_bs_channel_destroy, 0, "ut_bs");
	g_bs_real_channels = true;
	g_bs_real_channels_open = 0;
	g_bs_free_real_channel_count = 0;
}

static void
ut_bs_real_channels_stop(struct spdk_blob_store *bs)
{
	poll_threads();
	CU_ASSERT(g_bs_real_channels_open == 0);
	spdk_io_device_unregister(bs, NULL);
	poll_threads();
	g_bs_real_channels = false;
}

struct spdk_io_channel *spdk_bs_alloc_io_channel(struct spdk_blob_store *bs)
{
	if (g_bs_alloc_io_channel_fail) {
		return NULL;
	}
	if (g_bs_real_channels) {
		return spdk_get_io_channel(bs);
	}
	if (g_io_channel == NULL) {
		g_io_channel = calloc(1, sizeof(struct spdk_io_channel));
		SPDK_CU_ASSERT_FATAL(g_io_channel != NULL);
	}
	g_io_channel->ref++;
	return g_io_channel;
}

void
spdk_bs_free_io_channel(struct spdk_io_channel *channel)
{
	if (channel != g_io_channel) {
		/* A real channel: the blobstore's function also drops the thread's esnap channels */
		g_bs_free_real_channel_count++;
		spdk_put_io_channel(channel);
		return;
	}
	g_io_channel->ref--;
	if (g_io_channel->ref == 0) {
		free(g_io_channel);
		g_io_channel = NULL;
	}
	return;
}

int
spdk_blob_set_xattr(struct spdk_blob *blob, const char *name, const void *value,
		    uint16_t value_len)
{
	if (!strcmp(name, "uuid")) {
		CU_ASSERT(value_len == SPDK_UUID_STRING_LEN);
		memcpy(blob->uuid, value, SPDK_UUID_STRING_LEN);
	} else if (!strcmp(name, "name")) {
		CU_ASSERT(value_len <= SPDK_LVS_NAME_MAX);
		memcpy(blob->name, value, value_len);
	}

	return 0;
}

int
spdk_blob_get_xattr_value(struct spdk_blob *blob, const char *name,
			  const void **value, size_t *value_len)
{
	if (!strcmp(name, "uuid") && strnlen(blob->uuid, SPDK_UUID_STRING_LEN) != 0) {
		CU_ASSERT(strnlen(blob->uuid, SPDK_UUID_STRING_LEN) == (SPDK_UUID_STRING_LEN - 1));
		*value = blob->uuid;
		*value_len = SPDK_UUID_STRING_LEN;
		return 0;
	} else if (!strcmp(name, "name") && strnlen(blob->name, SPDK_LVS_NAME_MAX) != 0) {
		*value = blob->name;
		*value_len = strnlen(blob->name, SPDK_LVS_NAME_MAX) + 1;
		return 0;
	}

	return -ENOENT;
}

void
spdk_blob_set_esnap_bs_dev(struct spdk_blob *blob, struct spdk_bs_dev *back_bs_dev,
			   spdk_blob_op_complete cb_fn, void *cb_arg)
{
	blob->back_bs_dev = back_bs_dev;
	cb_fn(cb_arg, 0);
}

bool
spdk_blob_is_thin_provisioned(struct spdk_blob *blob)
{
	return blob->thin_provisioned;
}

int
spdk_bs_blob_shallow_copy(struct spdk_blob_store *bs, struct spdk_io_channel *channel,
			  spdk_blob_id blobid, struct spdk_bs_dev *ext_dev,
			  spdk_blob_shallow_copy_status status_cb_fn, void *status_cb_arg,
			  spdk_blob_op_complete cb_fn, void *cb_arg)
{
	cb_fn(cb_arg, 0);
	return 0;
}

bool
spdk_blob_is_snapshot(struct spdk_blob *blob)
{
	return g_blob_is_snapshot;
}

void
spdk_bs_blob_set_parent(struct spdk_blob_store *bs, spdk_blob_id blob_id,
			spdk_blob_id snapshot_id, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	cb_fn(cb_arg, 0);
}

void
spdk_bs_blob_set_external_parent(struct spdk_blob_store *bs, spdk_blob_id blob_id,
				 struct spdk_bs_dev *back_bs_dev, const void *esnap_id,
				 uint32_t id_len, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	cb_fn(cb_arg, 0);
}

int
spdk_bdev_notify_blockcnt_change(struct spdk_bdev *bdev, uint64_t size)
{
	bdev->blockcnt = size;
	return 0;
}

const struct spdk_uuid *
spdk_bdev_get_uuid(const struct spdk_bdev *bdev)
{
	return &bdev->uuid;
}

uint64_t
spdk_bdev_get_num_blocks(const struct spdk_bdev *bdev)
{
	return bdev->blockcnt;
}

uint32_t
spdk_bdev_get_block_size(const struct spdk_bdev *bdev)
{
	return bdev->blocklen;
}

static void
init_dev(struct lvol_ut_bs_dev *dev)
{
	memset(dev, 0, sizeof(*dev));
	dev->bs_dev.blockcnt = DEV_BUFFER_BLOCKCNT;
	dev->bs_dev.blocklen = DEV_BUFFER_BLOCKLEN;
}

static void
free_dev(struct lvol_ut_bs_dev *dev)
{
	struct spdk_blob_store *bs = dev->bs;
	struct spdk_blob *blob, *tmp;

	if (bs == NULL) {
		return;
	}

	TAILQ_FOREACH_SAFE(blob, &bs->blobs, link, tmp) {
		TAILQ_REMOVE(&bs->blobs, blob, link);
		free(blob);
	}

	free(bs);
	dev->bs = NULL;
}

static void
init_bdev(struct spdk_bdev *bdev, char *name, size_t size)
{
	memset(bdev, 0, sizeof(*bdev));
	bdev->name = name;
	spdk_uuid_generate(&bdev->uuid);
	bdev->blocklen = BS_PAGE_SIZE;
	bdev->phys_blocklen = BS_PAGE_SIZE;
	bdev->blockcnt = size / BS_PAGE_SIZE;
}

void
spdk_bs_init(struct spdk_bs_dev *dev, struct spdk_bs_opts *o,
	     spdk_bs_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct lvol_ut_bs_dev *ut_dev = SPDK_CONTAINEROF(dev, struct lvol_ut_bs_dev, bs_dev);
	struct spdk_blob_store *bs;

	bs = calloc(1, sizeof(*bs));
	SPDK_CU_ASSERT_FATAL(bs != NULL);

	TAILQ_INIT(&bs->blobs);

	ut_dev->bs = bs;
	bs->esnap_bs_dev_create = o->esnap_bs_dev_create;

	memcpy(&bs->bs_opts, o, sizeof(struct spdk_bs_opts));

	cb_fn(cb_arg, bs, 0);
}

/* spdk_bs_unload() calls, and those of them on an abandoned blobstore */
static int g_bs_unload_count;
static int g_bs_unload_abandoned_count;
/*
 * Results of the next spdk_bs_unload() calls, in order (ut_bs_unload_rc_queue()); 0 once the
 * queue is used up. The stub never frees the blobstore: free_dev() does.
 */
#define UT_BS_UNLOAD_RC_MAX 8
static int g_bs_unload_rc[UT_BS_UNLOAD_RC_MAX];
static int g_bs_unload_rc_count;
static int g_bs_unload_rc_next;

static void
ut_bs_unload_rc_queue(int rc)
{
	SPDK_CU_ASSERT_FATAL(g_bs_unload_rc_count < UT_BS_UNLOAD_RC_MAX);
	g_bs_unload_rc[g_bs_unload_rc_count++] = rc;
}

static void
ut_bs_unload_rc_reset(void)
{
	g_bs_unload_rc_count = 0;
	g_bs_unload_rc_next = 0;
	g_bs_unload_count = 0;
	g_bs_unload_abandoned_count = 0;
}

void
spdk_bs_unload(struct spdk_blob_store *bs, spdk_bs_op_complete cb_fn, void *cb_arg)
{
	int rc = 0;

	g_bs_unload_count++;
	if (bs->abandoned) {
		g_bs_unload_abandoned_count++;
	}
	if (g_bs_unload_rc_next < g_bs_unload_rc_count) {
		rc = g_bs_unload_rc[g_bs_unload_rc_next++];
	}
	cb_fn(cb_arg, rc);
}

void
spdk_bs_set_abandoned(struct spdk_blob_store *bs)
{
	bs->abandoned = true;
}

/* spdk_bs_destroy() calls */
static int g_bs_destroy_count;
/*
 * When not 0, spdk_bs_destroy() fails with it and, as the blobstore does on every error, keeps
 * the blobstore (free_dev() frees it then).
 */
static int g_bs_destroy_rc;

void
spdk_bs_destroy(struct spdk_blob_store *bs, spdk_bs_op_complete cb_fn,
		void *cb_arg)
{
	g_bs_destroy_count++;
	if (g_bs_destroy_rc != 0) {
		cb_fn(cb_arg, g_bs_destroy_rc);
		return;
	}

	free(bs);

	cb_fn(cb_arg, 0);
}

void
spdk_bs_delete_blob(struct spdk_blob_store *bs, spdk_blob_id blobid,
		    spdk_blob_op_complete cb_fn, void *cb_arg)
{
	struct spdk_blob *blob;

	TAILQ_FOREACH(blob, &bs->blobs, link) {
		if (blob->id == blobid) {
			TAILQ_REMOVE(&bs->blobs, blob, link);
			free(blob);
			break;
		}
	}

	cb_fn(cb_arg, g_remove_rc);
}

spdk_blob_id
spdk_blob_get_id(struct spdk_blob *blob)
{
	return blob->id;
}

void
spdk_bs_opts_init(struct spdk_bs_opts *opts, size_t opts_size)
{
	memset(opts, 0, sizeof(*opts));
	opts->opts_size = opts_size;
	opts->cluster_sz = SPDK_BLOB_OPTS_CLUSTER_SZ;
	opts->num_md_pages = SPDK_BLOB_OPTS_NUM_MD_PAGES;
	opts->max_md_ops = SPDK_BLOB_OPTS_MAX_MD_OPS;
	opts->max_channel_ops = SPDK_BLOB_OPTS_MAX_CHANNEL_OPS;
}

DEFINE_STUB(spdk_bs_get_cluster_size, uint64_t, (struct spdk_blob_store *bs), BS_CLUSTER_SIZE);

/* The next g_blob_close_enomem_count spdk_blob_close() calls, of any blob, fail with -ENOMEM */
static int g_blob_close_enomem_count;

/*
 * As the blobstore does, the close drops the blob's reference on every error except -ENOMEM,
 * which leaves the blob open (and a retry legal).
 */
void
spdk_blob_close(struct spdk_blob *b, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	int rc = b->close_status;

	if (g_blob_close_enomem_count > 0) {
		g_blob_close_enomem_count--;
		rc = -ENOMEM;
	}
	if (rc != -ENOMEM) {
		b->ref--;
	}

	cb_fn(cb_arg, rc);
}

void
spdk_blob_resize(struct spdk_blob *blob, uint64_t sz, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	if (g_resize_rc != 0) {
		return cb_fn(cb_arg, g_resize_rc);
	} else if (sz > DEV_BUFFER_SIZE / BS_CLUSTER_SIZE) {
		return cb_fn(cb_arg, -ENOMEM);
	}
	cb_fn(cb_arg, 0);
}

DEFINE_STUB(spdk_blob_set_read_only, int, (struct spdk_blob *blob), 0);

static int g_blob_sync_md_rc;

void
spdk_blob_sync_md(struct spdk_blob *blob, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	cb_fn(cb_arg, g_blob_sync_md_rc);
}

void
spdk_bs_open_blob_ext(struct spdk_blob_store *bs, spdk_blob_id blobid,
		      struct spdk_blob_open_opts *opts, spdk_blob_op_with_handle_complete cb_fn, void *cb_arg)
{
	spdk_bs_open_blob(bs, blobid, cb_fn, cb_arg);
}

void
spdk_bs_open_blob(struct spdk_blob_store *bs, spdk_blob_id blobid,
		  spdk_blob_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_blob *blob;

	if (!g_lvs_rename_blob_open_error) {
		TAILQ_FOREACH(blob, &bs->blobs, link) {
			if (blob->id == blobid) {
				blob->ref++;
				cb_fn(cb_arg, blob, blob->open_status);
				return;
			}
		}
	}

	cb_fn(cb_arg, NULL, -ENOENT);
}

DEFINE_STUB(spdk_bs_free_cluster_count, uint64_t, (struct spdk_blob_store *bs), BS_FREE_CLUSTERS);

void
spdk_blob_opts_init(struct spdk_blob_opts *opts, size_t opts_size)
{
	opts->opts_size = opts_size;
	opts->num_clusters = 0;
	opts->thin_provision = false;
	opts->xattrs.count = 0;
	opts->xattrs.names = NULL;
	opts->xattrs.ctx = NULL;
	opts->xattrs.get_value = NULL;
}

void
spdk_blob_open_opts_init(struct spdk_blob_open_opts *opts, size_t opts_size)
{
	opts->opts_size = opts_size;
	opts->clear_method = BLOB_CLEAR_WITH_DEFAULT;
}

bool
spdk_blob_is_read_only(struct spdk_blob *blob)
{
	return g_blob_read_only;
}

void
spdk_bs_create_blob(struct spdk_blob_store *bs,
		    spdk_blob_op_with_id_complete cb_fn, void *cb_arg)
{
	spdk_bs_create_blob_ext(bs, NULL, cb_fn, cb_arg);
}

void
spdk_bs_create_blob_ext(struct spdk_blob_store *bs, const struct spdk_blob_opts *opts,
			spdk_blob_op_with_id_complete cb_fn, void *cb_arg)
{
	struct spdk_blob *b;

	if (opts && opts->num_clusters > DEV_BUFFER_SIZE / BS_CLUSTER_SIZE) {
		cb_fn(cb_arg, 0, -1);
		return;
	}

	b = calloc(1, sizeof(*b));
	SPDK_CU_ASSERT_FATAL(b != NULL);

	b->id = g_blobid++;
	if (opts != NULL && opts->thin_provision) {
		b->thin_provisioned = true;
	}
	b->bs = bs;

	if (opts != NULL) {
		b->num_clusters = opts->num_clusters;
	} else {
		b->num_clusters = 1;
	}

	TAILQ_INSERT_TAIL(&bs->blobs, b, link);
	cb_fn(cb_arg, b->id, 0);
}

void
spdk_bs_create_snapshot(struct spdk_blob_store *bs, spdk_blob_id blobid,
			const struct spdk_blob_xattr_opts *snapshot_xattrs,
			spdk_blob_op_with_id_complete cb_fn, void *cb_arg)
{
	spdk_bs_create_blob_ext(bs, NULL, cb_fn, cb_arg);
}

void
spdk_bs_create_clone(struct spdk_blob_store *bs, spdk_blob_id blobid,
		     const struct spdk_blob_xattr_opts *clone_xattrs,
		     spdk_blob_op_with_id_complete cb_fn, void *cb_arg)
{
	spdk_bs_create_blob_ext(bs, NULL, cb_fn, cb_arg);
}

static int g_spdk_blob_get_esnap_id_errno;
static bool g_spdk_blob_get_esnap_id_called;
static void *g_spdk_blob_get_esnap_id;
static size_t g_spdk_blob_get_esnap_id_len;
int
spdk_blob_get_esnap_id(struct spdk_blob *blob, const void **id, size_t *len)
{
	g_spdk_blob_get_esnap_id_called = true;
	if (g_spdk_blob_get_esnap_id_errno == 0) {
		*id = g_spdk_blob_get_esnap_id;
		*len = g_spdk_blob_get_esnap_id_len;
	}
	return g_spdk_blob_get_esnap_id_errno;
}

static spdk_blob_id g_spdk_blob_get_clones_snap_id = 0xbad;
static size_t g_spdk_blob_get_clones_count;
static spdk_blob_id *g_spdk_blob_get_clones_ids;
int
spdk_blob_get_clones(struct spdk_blob_store *bs, spdk_blob_id blob_id, spdk_blob_id *ids,
		     size_t *count)
{
	if (blob_id != g_spdk_blob_get_clones_snap_id) {
		*count = 0;
		return 0;
	}
	if (ids == NULL || *count < g_spdk_blob_get_clones_count) {
		*count = g_spdk_blob_get_clones_count;
		return -ENOMEM;
	}
	memcpy(ids, g_spdk_blob_get_clones_ids, g_spdk_blob_get_clones_count * sizeof(*ids));
	return 0;
}

static void
lvol_store_op_with_handle_complete(void *cb_arg, struct spdk_lvol_store *lvol_store, int lvserrno)
{
	g_lvol_store = lvol_store;
	g_lvserrno = lvserrno;
	if (cb_arg != NULL) {
		struct ut_cb_res *res = cb_arg;

		res->data = lvol_store;
		res->err = lvserrno;
	}
}

static void
lvol_op_with_handle_complete(void *cb_arg, struct spdk_lvol *lvol, int lvserrno)
{
	g_lvol = lvol;
	g_lvserrno = lvserrno;
	if (cb_arg != NULL) {
		struct ut_cb_res *res = cb_arg;

		res->data = lvol;
		res->err = lvserrno;
	}
}

/* op_complete() calls, for the tests that check a callback comes exactly once */
static int g_op_complete_count;

static void
op_complete(void *cb_arg, int lvserrno)
{
	g_op_complete_count++;
	g_lvserrno = lvserrno;
	if (cb_arg != NULL) {
		struct ut_cb_res *res = cb_arg;

		res->err = lvserrno;
	}
}

static struct ut_cb_res *
ut_cb_res_clear(struct ut_cb_res *res)
{
	memset(res, 0, sizeof(*res));
	res->data = (void *)(uintptr_t)(-1);
	res->err = 0xbad;
	return res;
}

static bool
ut_cb_res_untouched(const struct ut_cb_res *res)
{
	struct ut_cb_res pristine;

	ut_cb_res_clear(&pristine);
	return !memcmp(&pristine, res, sizeof(pristine));
}

struct count_clones_ctx {
	struct spdk_lvol *stop_on_lvol;
	int stop_errno;
	int count;
};

static int
count_clones(void *_ctx, struct spdk_lvol *lvol)
{
	struct count_clones_ctx *ctx = _ctx;

	if (ctx->stop_on_lvol == lvol) {
		return ctx->stop_errno;
	}
	ctx->count++;
	return 0;
}

static void
lvs_init_unload_success(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;

	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(!TAILQ_EMPTY(&g_lvol_stores));

	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	/* Lvol store has an open lvol, this unload should fail. */
	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == -EBUSY);
	CU_ASSERT(g_lvserrno == -EBUSY);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(!TAILQ_EMPTY(&g_lvol_stores));

	/* Lvol has to be closed (or destroyed) before unloading lvol store. */
	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	free_dev(&dev);
}

static void
lvs_init_destroy_success(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;

	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	/* Lvol store contains one lvol, this destroy should fail. */
	g_lvserrno = -1;
	rc = spdk_lvs_destroy(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == -EBUSY);
	CU_ASSERT(g_lvserrno == -EBUSY);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	spdk_lvol_destroy(g_lvol, op_complete, NULL);

	g_lvserrno = -1;
	rc = spdk_lvs_destroy(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
}

static void
lvs_init_opts_success(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	g_lvserrno = -1;

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	opts.cluster_sz = 8192;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(dev.bs->bs_opts.cluster_sz == opts.cluster_sz);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

/*
 * A caller built against an older struct spdk_lvs_opts passes a smaller opts_size. The fields
 * beyond it are not the caller's, so spdk_lvs_init must take their defaults, not whatever bytes
 * follow the caller's struct.
 */
static void
lvs_init_short_opts(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts defaults;
	struct spdk_lvs_opts *opts;
	uint8_t buf[sizeof(struct spdk_lvs_opts) + 64];
	const size_t fields_end[] = {
		offsetof(struct spdk_lvs_opts, md_size),
		offsetof(struct spdk_lvs_opts, max_growable_size),
		offsetof(struct spdk_lvs_opts, zero_on_alloc),
		offsetof(struct spdk_lvs_opts, md_page_size),
		offsetof(struct spdk_lvs_opts, esnap_bs_dev_create),
	};
	size_t i;
	int rc;

	spdk_lvs_opts_init(&defaults);

	for (i = 0; i < SPDK_COUNTOF(fields_end); i++) {
		init_dev(&dev);

		memset(buf, 0xFF, sizeof(buf));
		opts = (struct spdk_lvs_opts *)buf;
		spdk_lvs_opts_init(opts);
		snprintf(opts->name, sizeof(opts->name), "lvs");
		opts->cluster_sz = 8192;
		opts->opts_size = fields_end[i];
		/* Everything from the first field the caller doesn't know about on is garbage. */
		memset(buf + fields_end[i], 0xA5, sizeof(buf) - fields_end[i]);

		g_lvserrno = -1;
		g_lvol_store = NULL;
		rc = spdk_lvs_init(&dev.bs_dev, opts, lvol_store_op_with_handle_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
		SPDK_CU_ASSERT_FATAL(dev.bs != NULL);

		/* The fields within opts_size are honored... */
		CU_ASSERT(dev.bs->bs_opts.cluster_sz == 8192);
		/* ...and the ones beyond it get their defaults, not the garbage. */
		CU_ASSERT(dev.bs->bs_opts.md_page_size == defaults.md_page_size);
		CU_ASSERT(dev.bs->bs_opts.esnap_bs_dev_create == NULL);
		CU_ASSERT(dev.bs->esnap_bs_dev_create == NULL);
		CU_ASSERT(dev.bs->bs_opts.zero_on_alloc == 0);
		CU_ASSERT(dev.bs->bs_opts.max_growable_clusters == 0);
		/* md_size 0: the md pages follow the ratio (100) of 8192 clusters of 8 KiB */
		CU_ASSERT(dev.bs->bs_opts.md_size == 0);
		CU_ASSERT(dev.bs->bs_opts.num_md_pages == DEV_BUFFER_SIZE / 8192);

		g_lvserrno = -1;
		rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		g_lvol_store = NULL;

		free_dev(&dev);
	}
}

/* spdk_lvs_init passes zero_on_alloc to the blobstore; it is off by default. */
static void
lvs_init_zero_on_alloc(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	const bool values[] = { false, true };
	size_t i;
	int rc;

	spdk_lvs_opts_init(&opts);
	CU_ASSERT(opts.zero_on_alloc == false);

	for (i = 0; i < SPDK_COUNTOF(values); i++) {
		init_dev(&dev);
		spdk_lvs_opts_init(&opts);
		snprintf(opts.name, sizeof(opts.name), "lvs");
		opts.zero_on_alloc = values[i];

		g_lvserrno = -1;
		g_lvol_store = NULL;
		rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
		SPDK_CU_ASSERT_FATAL(dev.bs != NULL);
		CU_ASSERT(dev.bs->bs_opts.zero_on_alloc == values[i]);

		g_lvserrno = -1;
		rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		g_lvol_store = NULL;

		free_dev(&dev);
	}
}

/*
 * spdk_lvs_init passes max_growable_size (bytes) to the blobstore as max_growable_clusters,
 * rounded up to whole clusters; it is 0 by default. A size of more than UINT32_MAX clusters is
 * refused with -EINVAL before anything is created (no callback, the name stays free).
 */
static void
lvs_init_max_growable_size(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	const uint64_t cs = 1024 * 1024;
	const struct {
		uint64_t size;
		uint64_t clusters;
	} ok[] = {
		{ 0, 0 },
		{ 1, 1 },
		{ 10 * cs, 10 },
		{ 10 * cs + 1, 11 },
		{ 64ULL << 30, 65536 },
		{ (uint64_t)UINT32_MAX * cs, UINT32_MAX },
	};
	const uint64_t bad[] = { (uint64_t)UINT32_MAX * cs + 1, UINT64_MAX };
	size_t i;
	int rc;

	spdk_lvs_opts_init(&opts);
	CU_ASSERT(opts.max_growable_size == 0);

	for (i = 0; i < SPDK_COUNTOF(ok); i++) {
		init_dev(&dev);
		spdk_lvs_opts_init(&opts);
		snprintf(opts.name, sizeof(opts.name), "lvs");
		opts.cluster_sz = cs;
		opts.max_growable_size = ok[i].size;

		g_lvserrno = -1;
		g_lvol_store = NULL;
		rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
		SPDK_CU_ASSERT_FATAL(dev.bs != NULL);
		CU_ASSERT(dev.bs->bs_opts.max_growable_clusters == ok[i].clusters);

		g_lvserrno = -1;
		rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		g_lvol_store = NULL;

		free_dev(&dev);
	}

	for (i = 0; i < SPDK_COUNTOF(bad); i++) {
		init_dev(&dev);
		spdk_lvs_opts_init(&opts);
		snprintf(opts.name, sizeof(opts.name), "lvs");
		opts.cluster_sz = cs;
		opts.max_growable_size = bad[i];

		g_lvserrno = -1;
		g_lvol_store = NULL;
		rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
		CU_ASSERT(rc == -EINVAL);
		CU_ASSERT(g_lvserrno == -1);
		CU_ASSERT(g_lvol_store == NULL);
		CU_ASSERT(dev.bs == NULL);
		if (rc == 0 && g_lvol_store != NULL) {
			/* Created by mistake: unload it, or it stays registered under its name
			 * and the failure shows up in the tests after this one. */
			spdk_lvs_unload(g_lvol_store, op_complete, NULL);
			g_lvol_store = NULL;
		}
		free_dev(&dev);
	}

	/* The refused inits left nothing behind: the name is free. */
	init_dev(&dev);
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
	free_dev(&dev);
}

/*
 * spdk_lvs_init sizes the md area as ratio * clusters / 100 md pages. Both the cluster count and
 * the product are 64-bit: ratio 800 with 6,000,000 clusters is 48,000,000 pages (32-bit
 * arithmetic wrapped that to 5,050,327, and truncated 2^32 + 1 clusters to 1). More clusters than
 * UINT32_MAX, or an md page count of UINT32_MAX (the "default" sentinel) or more, is refused with
 * -EINVAL before anything is created (no callback, the name stays free). The stub spdk_bs_init
 * does no IO, so blockcnt may be far beyond the 64 MiB buffer.
 */
static void
lvs_init_md_pages_64bit(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	const uint64_t cs = 1024 * 1024;
	const uint64_t blocks_per_cluster = cs / DEV_BUFFER_BLOCKLEN;
	const struct {
		uint32_t ratio;
		uint64_t clusters;
		uint32_t md_pages;
	} ok[] = {
		{ 100, DEV_BUFFER_SIZE / cs, DEV_BUFFER_SIZE / cs },
		{ 800, 6000000, 48000000 },
		{ 800, 5368709, 42949672 },
		{ 800, 5368710, 42949680 },
		{ 100, 42949673, 42949673 },
		{ 100, (uint64_t)UINT32_MAX - 1, UINT32_MAX - 1 },
		{ 1, UINT32_MAX, UINT32_MAX / 100 },
	};
	const struct {
		uint32_t ratio;
		uint64_t clusters;
	} bad[] = {
		/* more clusters than 32 bits count */
		{ 100, (uint64_t)UINT32_MAX + 1 },
		{ 100, (1ULL << 32) + 1 },
		{ 1, 1ULL << 40 },
		/* md pages: UINT32_MAX is the "default" sentinel, more does not fit */
		{ 100, UINT32_MAX },
		{ 800, 600000000 },
		{ UINT32_MAX, UINT32_MAX },
	};
	size_t i;
	int rc;

	for (i = 0; i < SPDK_COUNTOF(ok); i++) {
		init_dev(&dev);
		dev.bs_dev.blockcnt = ok[i].clusters * blocks_per_cluster;
		spdk_lvs_opts_init(&opts);
		snprintf(opts.name, sizeof(opts.name), "lvs");
		opts.cluster_sz = cs;
		opts.num_md_pages_per_cluster_ratio = ok[i].ratio;

		g_lvserrno = -1;
		g_lvol_store = NULL;
		rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
		SPDK_CU_ASSERT_FATAL(dev.bs != NULL);
		CU_ASSERT(dev.bs->bs_opts.num_md_pages == ok[i].md_pages);
		if (dev.bs->bs_opts.num_md_pages != ok[i].md_pages) {
			fprintf(stderr, "ratio %" PRIu32 ", %" PRIu64 " clusters: %" PRIu32
				" md pages, want %" PRIu32 "\n", ok[i].ratio, ok[i].clusters,
				dev.bs->bs_opts.num_md_pages, ok[i].md_pages);
		}

		g_lvserrno = -1;
		rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		g_lvol_store = NULL;

		free_dev(&dev);
	}

	for (i = 0; i < SPDK_COUNTOF(bad); i++) {
		init_dev(&dev);
		dev.bs_dev.blockcnt = bad[i].clusters * blocks_per_cluster;
		spdk_lvs_opts_init(&opts);
		snprintf(opts.name, sizeof(opts.name), "lvs");
		opts.cluster_sz = cs;
		opts.num_md_pages_per_cluster_ratio = bad[i].ratio;

		g_lvserrno = -1;
		g_lvol_store = NULL;
		rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
		CU_ASSERT(rc == -EINVAL);
		CU_ASSERT(g_lvserrno == -1);
		CU_ASSERT(g_lvol_store == NULL);
		CU_ASSERT(dev.bs == NULL);
		if (rc == 0 && g_lvol_store != NULL) {
			fprintf(stderr, "ratio %" PRIu32 ", %" PRIu64 " clusters: accepted with %" PRIu32
				" md pages\n", bad[i].ratio, bad[i].clusters,
				dev.bs != NULL ? dev.bs->bs_opts.num_md_pages : 0);
			/* Created by mistake: unload it, or it stays registered under its name
			 * and the failure shows up in the tests after this one. */
			spdk_lvs_unload(g_lvol_store, op_complete, NULL);
			g_lvol_store = NULL;
		}
		free_dev(&dev);
	}

	/* The refused inits left nothing behind: the name is free. */
	init_dev(&dev);
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
	free_dev(&dev);
}

/*
 * spdk_lvs_init passes md_size (bytes) to the blobstore, which then sizes the md pages from it:
 * num_md_pages stays the blobstore's default, and num_md_pages_per_cluster_ratio is not used,
 * not even checked (a ratio that is refused without md_size). md_size is 0 by default. A size
 * that is not a whole number of clusters, or more than the device's clusters, is refused with
 * -EINVAL before anything is created (no callback, the name stays free); so is a device of more
 * than UINT32_MAX clusters, as without md_size.
 */
static void
lvs_init_md_size(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	const uint64_t cs = 1024 * 1024;
	const uint64_t blocks_per_cluster = cs / DEV_BUFFER_BLOCKLEN;
	const struct {
		uint64_t md_size;
		uint64_t clusters;
		uint32_t ratio;
		uint64_t max_growable_size;
	} ok[] = {
		{ cs, DEV_BUFFER_SIZE / cs, 100, 0 },
		{ 8 * cs, DEV_BUFFER_SIZE / cs, 100, 0 },
		{ DEV_BUFFER_SIZE, DEV_BUFFER_SIZE / cs, 100, 0 },
		{ 8 * cs, DEV_BUFFER_SIZE / cs, 100, 64ULL << 30 },
		/* ratio 100 of UINT32_MAX clusters is refused without md_size */
		{ 8 * cs, UINT32_MAX, 100, 0 },
		{ 8 * cs, DEV_BUFFER_SIZE / cs, UINT32_MAX, 0 },
	};
	const struct {
		uint64_t md_size;
		uint64_t clusters;
	} bad[] = {
		/* not whole clusters */
		{ cs + 4096, DEV_BUFFER_SIZE / cs },
		{ cs / 2, DEV_BUFFER_SIZE / cs },
		/* more than the device */
		{ DEV_BUFFER_SIZE + cs, DEV_BUFFER_SIZE / cs },
		{ 1ULL << 63, DEV_BUFFER_SIZE / cs },
		{ UINT64_MAX, DEV_BUFFER_SIZE / cs },
		/* more clusters than 32 bits count, with md_size as without */
		{ 8 * cs, (uint64_t)UINT32_MAX + 1 },
	};
	size_t i;
	int rc;

	spdk_lvs_opts_init(&opts);
	CU_ASSERT(opts.md_size == 0);

	for (i = 0; i < SPDK_COUNTOF(ok); i++) {
		init_dev(&dev);
		dev.bs_dev.blockcnt = ok[i].clusters * blocks_per_cluster;
		spdk_lvs_opts_init(&opts);
		snprintf(opts.name, sizeof(opts.name), "lvs");
		opts.cluster_sz = cs;
		opts.md_size = ok[i].md_size;
		opts.num_md_pages_per_cluster_ratio = ok[i].ratio;
		opts.max_growable_size = ok[i].max_growable_size;

		g_lvserrno = -1;
		g_lvol_store = NULL;
		rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
		SPDK_CU_ASSERT_FATAL(dev.bs != NULL);
		CU_ASSERT(dev.bs->bs_opts.md_size == ok[i].md_size);
		CU_ASSERT(dev.bs->bs_opts.num_md_pages == SPDK_BLOB_OPTS_NUM_MD_PAGES);
		CU_ASSERT(dev.bs->bs_opts.cluster_sz == cs);
		CU_ASSERT(dev.bs->bs_opts.max_growable_clusters == ok[i].max_growable_size / cs);

		g_lvserrno = -1;
		rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		g_lvol_store = NULL;

		free_dev(&dev);
	}

	for (i = 0; i < SPDK_COUNTOF(bad); i++) {
		init_dev(&dev);
		dev.bs_dev.blockcnt = bad[i].clusters * blocks_per_cluster;
		spdk_lvs_opts_init(&opts);
		snprintf(opts.name, sizeof(opts.name), "lvs");
		opts.cluster_sz = cs;
		opts.md_size = bad[i].md_size;

		g_lvserrno = -1;
		g_lvol_store = NULL;
		rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
		CU_ASSERT(rc == -EINVAL);
		CU_ASSERT(g_lvserrno == -1);
		CU_ASSERT(g_lvol_store == NULL);
		CU_ASSERT(dev.bs == NULL);
		if (rc == 0 && g_lvol_store != NULL) {
			/* Created by mistake: unload it, or it stays registered under its name
			 * and the failure shows up in the tests after this one. */
			spdk_lvs_unload(g_lvol_store, op_complete, NULL);
			g_lvol_store = NULL;
		}
		free_dev(&dev);
	}

	/* The refused inits left nothing behind: the name is free. Without md_size, the ratio
	 * (100) gives the md pages. */
	init_dev(&dev);
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	opts.cluster_sz = cs;
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	SPDK_CU_ASSERT_FATAL(dev.bs != NULL);
	CU_ASSERT(dev.bs->bs_opts.md_size == 0);
	CU_ASSERT(dev.bs->bs_opts.num_md_pages == DEV_BUFFER_SIZE / cs);
	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
	free_dev(&dev);
}

static void
lvs_unload_lvs_is_null_fail(void)
{
	int rc = 0;

	/* The callback is called on every exit, this one too */
	g_lvserrno = -1;
	g_op_complete_count = 0;
	rc = spdk_lvs_unload(NULL, op_complete, NULL);
	CU_ASSERT(rc == -ENODEV);
	CU_ASSERT(g_lvserrno == -ENODEV);
	CU_ASSERT(g_op_complete_count == 1);

	/* ... if there is one */
	rc = spdk_lvs_unload(NULL, NULL, NULL);
	CU_ASSERT(rc == -ENODEV);
	CU_ASSERT(g_op_complete_count == 1);
}

/* A store "lvs" on dev with one closed lvol; returns the store */
static struct spdk_lvol_store *
ut_lvs_with_closed_lvol(struct lvol_ut_bs_dev *dev, struct spdk_lvol **lvol)
{
	struct spdk_lvs_opts opts;
	struct ut_cb_res cb_res;
	struct spdk_lvol_store *lvs;
	int rc;

	init_dev(dev);
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	rc = spdk_lvs_init(&dev->bs_dev, &opts, lvol_store_op_with_handle_complete,
			   ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	lvs = cb_res.data;
	/* Other tests expect it NULL; the store is unloaded by the caller */
	g_lvol_store = NULL;

	spdk_lvol_create(lvs, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	*lvol = cb_res.data;
	g_lvol = NULL;
	spdk_lvol_close(*lvol, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	CU_ASSERT((*lvol)->ref_count == 0);

	return lvs;
}

/*
 * spdk_lvs_unload() refuses before touching the store when it cannot allocate its request:
 * the callback gets -ENOMEM, and the store and its lvols are still there to retry with.
 */
static void
lvs_unload_enomem(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct ut_cb_res cb_res;
	int rc;

	lvs = ut_lvs_with_closed_lvol(&dev, &lvol);
	ut_bs_unload_rc_reset();

	g_op_complete_count = 0;
	MOCK_SET(calloc, NULL);
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	MOCK_CLEAR(calloc);
	CU_ASSERT(rc == -ENOMEM);
	CU_ASSERT(cb_res.err == -ENOMEM);
	CU_ASSERT(g_op_complete_count == 1);
	CU_ASSERT(g_bs_unload_count == 0);
	/* Still loaded, lvol included */
	CU_ASSERT(TAILQ_FIRST(&g_lvol_stores) == lvs);
	CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol);
	CU_ASSERT(spdk_lvol_get_by_names("lvs", "lvol") == lvol);

	g_op_complete_count = 0;
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);
	CU_ASSERT(g_op_complete_count == 1);
	CU_ASSERT(g_bs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	free_dev(&dev);
}

/* 0 and -EIO from the blobstore unload are final: the store is unloaded, the result reported */
static void
lvs_unload_bs_result(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct ut_cb_res cb_res;
	const int results[] = { 0, -EIO };
	size_t i;
	int rc;

	for (i = 0; i < SPDK_COUNTOF(results); i++) {
		lvs = ut_lvs_with_closed_lvol(&dev, &lvol);
		ut_bs_unload_rc_reset();
		ut_bs_unload_rc_queue(results[i]);

		g_op_complete_count = 0;
		rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
		CU_ASSERT(rc == 0);
		CU_ASSERT(cb_res.err == results[i]);
		CU_ASSERT(g_op_complete_count == 1);
		CU_ASSERT(g_bs_unload_count == 1);
		CU_ASSERT(g_bs_unload_abandoned_count == 0);
		CU_ASSERT(!dev.bs->abandoned);
		CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

		free_dev(&dev);
	}
	ut_bs_unload_rc_reset();
}

/*
 * Any other blobstore unload error leaves the blobstore allocated, holding its device, while the
 * lvol store is gone already: spdk_lvs_unload() abandons the blobstore and unloads it again,
 * which writes nothing, and reports -EIO (unloaded, clean state not written).
 */
static void
lvs_unload_bs_error_abandons(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct ut_cb_res cb_res;
	int rc;

	lvs = ut_lvs_with_closed_lvol(&dev, &lvol);
	ut_bs_unload_rc_reset();
	ut_bs_unload_rc_queue(-EINVAL);

	g_op_complete_count = 0;
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == -EIO);
	CU_ASSERT(g_op_complete_count == 1);
	CU_ASSERT(g_bs_unload_count == 2);
	CU_ASSERT(g_bs_unload_abandoned_count == 1);
	CU_ASSERT(dev.bs->abandoned);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	free_dev(&dev);

	/* The same when the abandoned unload is refused for a while first */
	lvs = ut_lvs_with_closed_lvol(&dev, &lvol);
	ut_bs_unload_rc_reset();
	ut_bs_unload_rc_queue(-ENOMEM);
	ut_bs_unload_rc_queue(-EBUSY);

	g_op_complete_count = 0;
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0xbad);
	CU_ASSERT(g_op_complete_count == 0);
	CU_ASSERT(g_bs_unload_count == 2);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(cb_res.err == -EIO);
	CU_ASSERT(g_op_complete_count == 1);
	CU_ASSERT(g_bs_unload_count == 3);
	CU_ASSERT(g_bs_unload_abandoned_count == 2);

	free_dev(&dev);
	ut_bs_unload_rc_reset();
}

/*
 * -EBUSY from the blobstore unload (a blobstore operation still holds a blob open) is waited
 * for: the unload is retried every 10 ms until it goes through, and only then called back.
 */
static void
lvs_unload_bs_busy_retry(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct ut_cb_res cb_res;
	int rc;

	lvs = ut_lvs_with_closed_lvol(&dev, &lvol);
	ut_bs_unload_rc_reset();
	ut_bs_unload_rc_queue(-EBUSY);
	ut_bs_unload_rc_queue(-EBUSY);
	ut_bs_unload_rc_queue(-EIO);

	g_op_complete_count = 0;
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_bs_unload_count == 1);
	/* Not reported yet; the lvol store itself is gone already */
	CU_ASSERT(cb_res.err == 0xbad);
	CU_ASSERT(g_op_complete_count == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* Nothing before the retry is due */
	poll_threads();
	CU_ASSERT(g_bs_unload_count == 1);
	spdk_delay_us(5 * 1000);
	poll_threads();
	CU_ASSERT(g_bs_unload_count == 1);

	spdk_delay_us(5 * 1000);
	poll_threads();
	CU_ASSERT(g_bs_unload_count == 2);
	CU_ASSERT(cb_res.err == 0xbad);
	CU_ASSERT(g_op_complete_count == 0);

	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_bs_unload_count == 3);
	CU_ASSERT(cb_res.err == -EIO);
	CU_ASSERT(g_op_complete_count == 1);
	/* Waited, never abandoned */
	CU_ASSERT(g_bs_unload_abandoned_count == 0);
	CU_ASSERT(!dev.bs->abandoned);

	/* Called back once: nothing more happens */
	spdk_delay_us(100 * 1000);
	poll_threads();
	CU_ASSERT(g_bs_unload_count == 3);
	CU_ASSERT(g_op_complete_count == 1);

	free_dev(&dev);
	ut_bs_unload_rc_reset();
}

/*
 * spdk_lvs_unload() refuses with -EBUSY, before touching the store, while an lvol has an
 * operation in progress (a close or a destroy in flight), even when every lvol is closed.
 */
static void
lvs_unload_lvol_busy(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct ut_cb_res cb_res;
	int rc;

	lvs = ut_lvs_with_closed_lvol(&dev, &lvol);
	ut_bs_unload_rc_reset();
	lvol->action_in_progress = true;

	g_op_complete_count = 0;
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == -EBUSY);
	CU_ASSERT(cb_res.err == -EBUSY);
	CU_ASSERT(g_op_complete_count == 1);
	CU_ASSERT(g_bs_unload_count == 0);
	CU_ASSERT(TAILQ_FIRST(&g_lvol_stores) == lvs);
	CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol);

	lvol->action_in_progress = false;
	g_op_complete_count = 0;
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);
	CU_ASSERT(g_op_complete_count == 1);
	CU_ASSERT(g_bs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	free_dev(&dev);
	ut_bs_unload_rc_reset();
}

/*
 * spdk_lvs_destroy() calls back on every exit: -ENODEV for a NULL store; -EBUSY (an lvol with
 * an operation in progress) and -ENOMEM (no request) refuse before the store is touched, so
 * the store and its lvols are still there to retry with.
 */
static void
lvs_destroy_refused(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct ut_cb_res cb_res;
	int rc;

	g_op_complete_count = 0;
	rc = spdk_lvs_destroy(NULL, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == -ENODEV);
	CU_ASSERT(cb_res.err == -ENODEV);
	CU_ASSERT(g_op_complete_count == 1);
	rc = spdk_lvs_destroy(NULL, NULL, NULL);
	CU_ASSERT(rc == -ENODEV);
	CU_ASSERT(g_op_complete_count == 1);

	lvs = ut_lvs_with_closed_lvol(&dev, &lvol);
	g_bs_destroy_count = 0;

	lvol->action_in_progress = true;
	g_op_complete_count = 0;
	rc = spdk_lvs_destroy(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == -EBUSY);
	CU_ASSERT(cb_res.err == -EBUSY);
	CU_ASSERT(g_op_complete_count == 1);
	lvol->action_in_progress = false;

	g_op_complete_count = 0;
	MOCK_SET(calloc, NULL);
	rc = spdk_lvs_destroy(lvs, op_complete, ut_cb_res_clear(&cb_res));
	MOCK_CLEAR(calloc);
	CU_ASSERT(rc == -ENOMEM);
	CU_ASSERT(cb_res.err == -ENOMEM);
	CU_ASSERT(g_op_complete_count == 1);
	CU_ASSERT(g_bs_destroy_count == 0);
	/* Still loaded, lvol included */
	CU_ASSERT(TAILQ_FIRST(&g_lvol_stores) == lvs);
	CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol);
	CU_ASSERT(spdk_lvol_get_by_names("lvs", "lvol") == lvol);

	/* (the stub of the blobstore destroy frees the blobstore, not its blobs) */
	spdk_lvol_destroy(lvol, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	g_op_complete_count = 0;
	rc = spdk_lvs_destroy(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);
	CU_ASSERT(g_op_complete_count == 1);
	CU_ASSERT(g_bs_destroy_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));
	dev.bs = NULL;
}

/*
 * A blobstore destroy that fails leaves the blobstore allocated, holding its device, while the
 * lvol store is gone already: spdk_lvs_destroy() abandons the blobstore and unloads it, which
 * writes nothing and releases the device, waits while that unload is refused with -EBUSY, and
 * reports -EIO once.
 */
static void
lvs_destroy_bs_error_releases(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct ut_cb_res cb_res;
	const int errors[] = { -EIO, -EBUSY, -ENOMEM };
	size_t i;
	int rc;

	for (i = 0; i < SPDK_COUNTOF(errors); i++) {
		lvs = ut_lvs_with_closed_lvol(&dev, &lvol);
		ut_bs_unload_rc_reset();
		g_bs_destroy_count = 0;
		g_bs_destroy_rc = errors[i];

		g_op_complete_count = 0;
		rc = spdk_lvs_destroy(lvs, op_complete, ut_cb_res_clear(&cb_res));
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_bs_destroy_count == 1);
		CU_ASSERT(cb_res.err == -EIO);
		CU_ASSERT(g_op_complete_count == 1);
		CU_ASSERT(g_bs_unload_count == 1);
		CU_ASSERT(g_bs_unload_abandoned_count == 1);
		CU_ASSERT(dev.bs->abandoned);
		CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

		free_dev(&dev);
	}

	/* The fallback unload is refused for a while (a blob still open) */
	lvs = ut_lvs_with_closed_lvol(&dev, &lvol);
	ut_bs_unload_rc_reset();
	ut_bs_unload_rc_queue(-EBUSY);
	g_bs_destroy_rc = -EIO;

	g_op_complete_count = 0;
	rc = spdk_lvs_destroy(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0xbad);
	CU_ASSERT(g_op_complete_count == 0);
	CU_ASSERT(g_bs_unload_count == 1);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(cb_res.err == -EIO);
	CU_ASSERT(g_op_complete_count == 1);
	CU_ASSERT(g_bs_unload_count == 2);
	CU_ASSERT(g_bs_unload_abandoned_count == 2);

	free_dev(&dev);
	g_bs_destroy_rc = 0;
	ut_bs_unload_rc_reset();
}

/*
 * A super blob close that fails with -ENOMEM leaves the super blob open (the blobstore keeps a
 * blob open on -ENOMEM), and an open super blob would make every later unload of the blobstore
 * fail with -EBUSY. lib/lvol retries such a close every 10 ms: in spdk_lvs_init(), in
 * spdk_lvs_rename(), and in spdk_lvs_load(), both on success and on a load failure.
 */
static void
lvs_super_blob_close_enomem(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	struct spdk_bs_opts bs_opts = {};
	struct spdk_lvol_store *lvs;
	struct spdk_blob *super_blob;
	struct ut_cb_res cb_res;
	int rc;

	/* spdk_lvs_init() */
	init_dev(&dev);
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	g_blob_close_enomem_count = 1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete,
			   ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(ut_cb_res_untouched(&cb_res));
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	lvs = cb_res.data;
	g_lvol_store = NULL;
	SPDK_CU_ASSERT_FATAL(dev.bs != NULL);
	super_blob = TAILQ_FIRST(&dev.bs->blobs);
	SPDK_CU_ASSERT_FATAL(super_blob != NULL);
	CU_ASSERT(super_blob->ref == 0);

	/* spdk_lvs_rename(): the rename completes once the close went through */
	g_blob_close_enomem_count = 2;
	g_op_complete_count = 0;
	spdk_lvs_rename(lvs, "new_lvs_name", op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(g_op_complete_count == 0);
	CU_ASSERT(super_blob->ref == 1);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_op_complete_count == 0);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_op_complete_count == 1);
	CU_ASSERT(cb_res.err == 0);
	CU_ASSERT_STRING_EQUAL(lvs->name, "new_lvs_name");
	CU_ASSERT(super_blob->ref == 0);

	ut_bs_unload_rc_reset();
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* spdk_lvs_load() of that store: the load goes on once the close went through */
	snprintf(bs_opts.bstype.bstype, sizeof(bs_opts.bstype.bstype), "LVOLSTORE");
	dev.bs->super_blobid = super_blob->id;
	g_blob_close_enomem_count = 1;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(ut_cb_res_untouched(&cb_res));
	CU_ASSERT(super_blob->ref == 1);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	lvs = cb_res.data;
	g_lvol_store = NULL;
	CU_ASSERT(super_blob->ref == 0);
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);

	/*
	 * A load that fails (an invalid uuid): the abandoned blobstore unload comes only once the
	 * super blob is closed.
	 */
	spdk_blob_set_xattr(super_blob, "uuid", "zzzzzzzz-zzzz-zzzz-zzzz-zzzzzzzzzzzz",
			    SPDK_UUID_STRING_LEN);
	ut_bs_unload_rc_reset();
	g_blob_close_enomem_count = 1;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(ut_cb_res_untouched(&cb_res));
	CU_ASSERT(g_bs_unload_count == 0);
	CU_ASSERT(super_blob->ref == 1);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(cb_res.err == -EINVAL);
	CU_ASSERT(cb_res.data == NULL);
	CU_ASSERT(super_blob->ref == 0);
	CU_ASSERT(g_bs_unload_count == 1);
	CU_ASSERT(g_bs_unload_abandoned_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	g_blob_close_enomem_count = 0;
	g_lvol_store = NULL;
	ut_bs_unload_rc_reset();
	free_dev(&dev);
}

static void
lvs_names(void)
{
	struct lvol_ut_bs_dev dev_x, dev_y, dev_x2;
	struct spdk_lvs_opts opts_none, opts_x, opts_y, opts_full;
	struct spdk_lvol_store *lvs_x, *lvs_y, *lvs_x2;
	int rc = 0;

	init_dev(&dev_x);
	init_dev(&dev_y);
	init_dev(&dev_x2);

	spdk_lvs_opts_init(&opts_none);
	spdk_lvs_opts_init(&opts_x);
	opts_x.name[0] = 'x';
	spdk_lvs_opts_init(&opts_y);
	opts_y.name[0] = 'y';
	spdk_lvs_opts_init(&opts_full);
	memset(opts_full.name, 'a', sizeof(opts_full.name));

	/* Test that opts with no name fails spdk_lvs_init(). */
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));
	rc = spdk_lvs_init(&dev_x.bs_dev, &opts_none, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc != 0);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* Test that opts with no null terminator for name fails spdk_lvs_init(). */
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));
	rc = spdk_lvs_init(&dev_x.bs_dev, &opts_full, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc != 0);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* Test that we can create an lvolstore with name 'x'. */
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));
	g_lvol_store = NULL;
	rc = spdk_lvs_init(&dev_x.bs_dev, &opts_x, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(!TAILQ_EMPTY(&g_lvol_stores));
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs_x = g_lvol_store;

	/* Test that we can create an lvolstore with name 'y'. */
	g_lvol_store = NULL;
	rc = spdk_lvs_init(&dev_y.bs_dev, &opts_y, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs_y = g_lvol_store;

	/* Test that we cannot create another lvolstore with name 'x'. */
	rc = spdk_lvs_init(&dev_x2.bs_dev, &opts_x, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EEXIST);

	/* Now destroy lvolstore 'x' and then confirm we can create a new lvolstore with name 'x'. */
	g_lvserrno = -1;
	rc = spdk_lvs_destroy(lvs_x, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
	rc = spdk_lvs_init(&dev_x.bs_dev, &opts_x, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs_x = g_lvol_store;

	/*
	 * Unload lvolstore 'x'.  Then we should be able to create another lvolstore with name 'x'.
	 */
	g_lvserrno = -1;
	rc = spdk_lvs_unload(lvs_x, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
	rc = spdk_lvs_init(&dev_x2.bs_dev, &opts_x, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs_x2 = g_lvol_store;

	/* Confirm that we cannot load the first lvolstore 'x'. */
	g_lvserrno = 0;
	spdk_lvs_load(&dev_x.bs_dev, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno != 0);

	/* Destroy the second lvolstore 'x'.  Then we should be able to load the first lvolstore 'x'. */
	g_lvserrno = -1;
	rc = spdk_lvs_destroy(lvs_x2, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = -1;
	spdk_lvs_load(&dev_x.bs_dev, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs_x = g_lvol_store;

	g_lvserrno = -1;
	rc = spdk_lvs_destroy(lvs_x, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_destroy(lvs_y, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
}

static void
lvol_create_destroy_success(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
lvol_create_fail(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvol_store = NULL;
	g_lvserrno = 0;
	rc = spdk_lvs_init(NULL, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc != 0);
	CU_ASSERT(g_lvol_store == NULL);

	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	g_lvol = NULL;
	rc = spdk_lvol_create(NULL, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			      lvol_op_with_handle_complete, NULL);
	CU_ASSERT(rc != 0);
	CU_ASSERT(g_lvol == NULL);

	g_lvol = NULL;
	rc = spdk_lvol_create(g_lvol_store, "lvol", DEV_BUFFER_SIZE + 1, false, LVOL_CLEAR_WITH_DEFAULT,
			      lvol_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno != 0);
	CU_ASSERT(g_lvol == NULL);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
lvol_destroy_fail(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_remove_rc = -1;
	spdk_lvol_destroy(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno != 0);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_store->lvols));
	g_remove_rc = 0;

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
lvol_close(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol *lvol;
	struct spdk_lvol_store *lvs;
	struct spdk_lvs_opts opts;
	struct spdk_blob *blob;
	struct ut_cb_res cb_res;

	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete,
			   ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	lvs = cb_res.data;

	spdk_lvol_create(lvs, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	lvol = cb_res.data;
	CU_ASSERT(lvol->action_in_progress == false);

	/* Fail - lvol does not exist */
	spdk_lvol_close(NULL, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == -ENODEV);
	CU_ASSERT(lvol->action_in_progress == false);

	/* Fail - lvol not open */
	lvol->ref_count = 0;
	spdk_lvol_close(lvol, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == -EINVAL);
	CU_ASSERT(lvol->action_in_progress == false);
	lvol->ref_count = 1;

	/*
	 * Blob close fails (not with -ENOMEM): the blobstore closed the blob anyway, so the lvol
	 * is closed too, and the error is reported. The lvol no longer points at the blob.
	 */
	blob = lvol->blob;
	SPDK_CU_ASSERT_FATAL(blob != NULL);
	blob->close_status = -1;
	spdk_lvol_close(lvol, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == -1);
	CU_ASSERT(lvol->action_in_progress == false);
	CU_ASSERT(lvol->ref_count == 0);
	CU_ASSERT(lvol->blob == NULL);
	blob->close_status = 0;

	/* A second close finds the lvol closed */
	spdk_lvol_close(lvol, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == -EINVAL);
	CU_ASSERT(lvol->action_in_progress == false);

	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);

	free_dev(&dev);
}

/*
 * A blob close that fails with -ENOMEM leaves the blob open in the blobstore: the lvol stays
 * open, keeps its blob, and a retry closes it.
 */
static void
lvol_close_enomem(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol *lvol;
	struct spdk_lvol_store *lvs;
	struct spdk_lvs_opts opts;
	struct spdk_blob *blob;
	struct ut_cb_res cb_res;
	int rc;

	init_dev(&dev);
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete,
			   ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	lvs = cb_res.data;

	spdk_lvol_create(lvs, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	lvol = cb_res.data;
	blob = lvol->blob;
	SPDK_CU_ASSERT_FATAL(blob != NULL);
	CU_ASSERT(blob->ref == 1);

	blob->close_status = -ENOMEM;
	spdk_lvol_close(lvol, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == -ENOMEM);
	CU_ASSERT(lvol->action_in_progress == false);
	CU_ASSERT(lvol->ref_count == 1);
	CU_ASSERT(lvol->blob == blob);
	CU_ASSERT(blob->ref == 1);

	/* Still open: the store refuses to unload */
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == -EBUSY);
	CU_ASSERT(cb_res.err == -EBUSY);

	/* The retry closes it */
	blob->close_status = 0;
	spdk_lvol_close(lvol, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	CU_ASSERT(lvol->ref_count == 0);
	CU_ASSERT(lvol->blob == NULL);
	CU_ASSERT(blob->ref == 0);

	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);

	free_dev(&dev);
}

/*
 * A store with one lvol whose close fails with -EIO (a failing base: the md save of a dirty
 * blob failed) still unloads: the failed close closed the lvol.
 */
static void
lvol_close_error_then_unload(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol *lvol;
	struct spdk_lvol_store *lvs;
	struct spdk_lvs_opts opts;
	struct ut_cb_res cb_res;
	int rc;

	init_dev(&dev);
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete,
			   ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	lvs = cb_res.data;

	spdk_lvol_create(lvs, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	lvol = cb_res.data;
	SPDK_CU_ASSERT_FATAL(lvol->blob != NULL);

	lvol->blob->close_status = -EIO;
	spdk_lvol_close(lvol, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == -EIO);
	CU_ASSERT(lvol->ref_count == 0);
	CU_ASSERT(lvol->blob == NULL);
	CU_ASSERT(lvol->action_in_progress == false);

	g_bs_unload_count = 0;
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == 0);
	CU_ASSERT(cb_res.err == 0);
	CU_ASSERT(g_bs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	free_dev(&dev);
}

static void
lvol_resize(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_resize_rc = 0;
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	/* Resize to same size */
	spdk_lvol_resize(g_lvol, 10, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	/* Resize to smaller size */
	spdk_lvol_resize(g_lvol, 5, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	/* Resize to bigger size */
	spdk_lvol_resize(g_lvol, 15, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	/* Resize to size = 0 */
	spdk_lvol_resize(g_lvol, 0, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	/* Resize to bigger size than available */
	g_lvserrno = 0;
	spdk_lvol_resize(g_lvol, 0xFFFFFFFF, op_complete, NULL);
	CU_ASSERT(g_lvserrno != 0);

	/* Fail resize */
	g_resize_rc = -1;
	g_lvserrno = 0;
	spdk_lvol_resize(g_lvol, 10, op_complete, NULL);
	CU_ASSERT(g_lvserrno != 0);
	g_resize_rc = 0;

	g_resize_rc = 0;
	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
lvol_set_read_only(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;
	struct spdk_lvol *lvol, *clone;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol = g_lvol;

	/* Set lvol as read only */
	spdk_lvol_set_read_only(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	/* Create lvol clone from read only lvol */
	spdk_lvol_create_clone(lvol, "clone", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT_STRING_EQUAL(g_lvol->name, "clone");
	clone = g_lvol;

	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_close(clone, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
null_cb(void *ctx, struct spdk_blob_store *bs, int bserrno)
{
	SPDK_CU_ASSERT_FATAL(bs != NULL);
}

static void
test_lvs_load(void)
{
	int rc = -1;
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_with_handle_req *req;
	struct spdk_bs_opts bs_opts = {};
	struct spdk_blob *super_blob;
	struct spdk_lvs_opts opts = {};

	req = calloc(1, sizeof(*req));
	SPDK_CU_ASSERT_FATAL(req != NULL);

	init_dev(&dev);
	spdk_bs_opts_init(&bs_opts, sizeof(bs_opts));
	snprintf(bs_opts.bstype.bstype, sizeof(bs_opts.bstype.bstype), "LVOLSTORE");
	spdk_bs_init(&dev.bs_dev, &bs_opts, null_cb, NULL);
	SPDK_CU_ASSERT_FATAL(dev.bs != NULL);

	/* Fail on bs load */
	dev.load_status = -1;
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));
	g_bs_load_opts.recovery_qd = 0;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	/* lvstores are loaded with batched dirty recovery enabled. */
	CU_ASSERT(g_bs_load_opts.recovery_qd == SPDK_LVOL_BLOB_OPTS_RECOVERY_QD);
	CU_ASSERT(g_lvserrno != 0);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* Fail on getting super blob */
	dev.load_status = 0;
	dev.bs->get_super_status = -1;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	CU_ASSERT(g_lvserrno == -ENODEV);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* Fail on opening super blob */
	g_lvserrno = 0;
	super_blob = calloc(1, sizeof(*super_blob));
	super_blob->id = 0x100;
	super_blob->open_status = -1;
	TAILQ_INSERT_TAIL(&dev.bs->blobs, super_blob, link);
	dev.bs->super_blobid = 0x100;
	dev.bs->get_super_status = 0;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	CU_ASSERT(g_lvserrno == -ENODEV);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* Fail on getting uuid: the create never completed */
	g_lvserrno = 0;
	super_blob->open_status = 0;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	CU_ASSERT(g_lvserrno == -EILSEQ);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* Fail on getting name */
	g_lvserrno = 0;
	spdk_blob_set_xattr(super_blob, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	CU_ASSERT(g_lvserrno == -EINVAL);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* Fail on closing super blob */
	g_lvserrno = 0;
	spdk_blob_set_xattr(super_blob, "name", "lvs", strlen("lvs") + 1);
	super_blob->close_status = -1;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	CU_ASSERT(g_lvserrno == -ENODEV);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* Fail on invalid options */
	g_lvserrno = -1;
	spdk_lvs_opts_init(&opts);
	opts.opts_size = 0; /* Invalid length */
	spdk_lvs_load_ext(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == -EINVAL);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* Load successfully */
	g_lvserrno = 0;
	super_blob->close_status = 0;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store != NULL);
	CU_ASSERT(!TAILQ_EMPTY(&g_lvol_stores));

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	free(req);
	free_dev(&dev);
}

/*
 * Load dev, which must fail with expected_errno after its blobstore loaded: the blobstore is
 * unloaded once, and abandoned first, so that the failed load writes nothing to the store.
 */
static void
ut_lvs_load_fails_abandoned(struct lvol_ut_bs_dev *dev, int expected_errno)
{
	dev->bs->abandoned = false;
	g_bs_unload_count = 0;
	g_bs_unload_abandoned_count = 0;
	g_lvserrno = 0;
	g_lvol_store = (struct spdk_lvol_store *)0x1;

	spdk_lvs_load(&dev->bs_dev, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == expected_errno);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(g_bs_unload_count == 1);
	CU_ASSERT(g_bs_unload_abandoned_count == 1);
	CU_ASSERT(dev->bs->abandoned);
}

/*
 * Every load failure after the blobstore loaded abandons the blobstore before unloading it:
 * this process never used the store, and another one may own it, so the failed load must not
 * write the used masks and clean=1 to it. A successful load is not abandoned.
 */
static void
lvs_load_failure_abandons(void)
{
	struct lvol_ut_bs_dev dev, dev_other;
	struct spdk_bs_opts bs_opts;
	struct spdk_lvs_opts lvs_opts;
	struct spdk_blob *super_blob, *blob1;
	struct spdk_lvol_store *lvs_other;
	int rc;

	init_dev(&dev);
	spdk_bs_opts_init(&bs_opts, sizeof(bs_opts));
	snprintf(bs_opts.bstype.bstype, sizeof(bs_opts.bstype.bstype), "LVOLSTORE");
	spdk_bs_init(&dev.bs_dev, &bs_opts, null_cb, NULL);
	SPDK_CU_ASSERT_FATAL(dev.bs != NULL);

	/* The blobstore load fails: there is no blobstore to unload. */
	dev.load_status = -1;
	g_bs_unload_count = 0;
	g_lvserrno = 0;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == -1);
	CU_ASSERT(g_bs_unload_count == 0);
	dev.load_status = 0;

	/* No super blob (lvs_open_super()) */
	dev.bs->get_super_status = -1;
	ut_lvs_load_fails_abandoned(&dev, -ENODEV);
	dev.bs->get_super_status = 0;

	/* The super blob does not open (lvs_read_uuid()) */
	super_blob = calloc(1, sizeof(*super_blob));
	SPDK_CU_ASSERT_FATAL(super_blob != NULL);
	super_blob->id = 0x100;
	super_blob->open_status = -1;
	TAILQ_INSERT_TAIL(&dev.bs->blobs, super_blob, link);
	dev.bs->super_blobid = 0x100;
	ut_lvs_load_fails_abandoned(&dev, -ENODEV);
	super_blob->open_status = 0;

	/*
	 * No uuid (a create that never completed), then a uuid that does not parse
	 * (close_super_blob_with_error_cb())
	 */
	ut_lvs_load_fails_abandoned(&dev, -EILSEQ);
	spdk_blob_set_xattr(super_blob, "uuid", "zzzzzzzz-zzzz-zzzz-zzzz-zzzzzzzzzzzz",
			    SPDK_UUID_STRING_LEN);
	ut_lvs_load_fails_abandoned(&dev, -EINVAL);
	spdk_blob_set_xattr(super_blob, "uuid", uuid, SPDK_UUID_STRING_LEN);

	/* No name (close_super_blob_with_error_cb()) */
	ut_lvs_load_fails_abandoned(&dev, -EINVAL);
	spdk_blob_set_xattr(super_blob, "name", "lvs", strlen("lvs") + 1);

	/* The name is taken by a loaded store (close_super_blob_with_error_cb()) */
	init_dev(&dev_other);
	spdk_lvs_opts_init(&lvs_opts);
	snprintf(lvs_opts.name, sizeof(lvs_opts.name), "lvs");
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev_other.bs_dev, &lvs_opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs_other = g_lvol_store;
	ut_lvs_load_fails_abandoned(&dev, -EEXIST);
	CU_ASSERT(!dev_other.bs->abandoned);
	g_lvserrno = -1;
	rc = spdk_lvs_unload(lvs_other, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));
	free_dev(&dev_other);

	/* The super blob does not close (close_super_cb()) */
	super_blob->close_status = -1;
	ut_lvs_load_fails_abandoned(&dev, -ENODEV);
	super_blob->close_status = 0;

	/* An lvol blob fails to load, then one has no name (load_next_lvol()) */
	blob1 = calloc(1, sizeof(*blob1));
	SPDK_CU_ASSERT_FATAL(blob1 != NULL);
	blob1->id = 0x1;
	spdk_blob_set_xattr(blob1, "uuid", uuid, SPDK_UUID_STRING_LEN);
	blob1->load_status = -1;
	TAILQ_INSERT_TAIL(&dev.bs->blobs, blob1, link);
	ut_lvs_load_fails_abandoned(&dev, -1);
	blob1->load_status = 0;
	ut_lvs_load_fails_abandoned(&dev, -EINVAL);
	spdk_blob_set_xattr(blob1, "name", "lvol1", strlen("lvol1") + 1);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* A successful load is not abandoned, and its unload writes as usual. */
	dev.bs->abandoned = false;
	g_bs_unload_count = 0;
	g_bs_unload_abandoned_count = 0;
	g_lvserrno = -1;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->lvol_count == 1);
	CU_ASSERT(!dev.bs->abandoned);
	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_bs_unload_count == 1);
	CU_ASSERT(g_bs_unload_abandoned_count == 0);
	g_lvol_store = NULL;
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	free_dev(&dev);
}

/*
 * A store whose create never completed: the blobstore's super block names no super blob, or
 * the super blob carries neither the uuid nor the name. Its load answers -EILSEQ, as for a
 * base without a valid store, and abandons the blobstore as every failed load does. A super
 * blob that does not open keeps -ENODEV, whatever the open's errno. Once both xattrs are
 * there, the store loads.
 */
static void
lvs_load_create_cut_short(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_bs_opts bs_opts;
	struct spdk_blob *super_blob;
	int rc;

	init_dev(&dev);
	spdk_bs_opts_init(&bs_opts, sizeof(bs_opts));
	snprintf(bs_opts.bstype.bstype, sizeof(bs_opts.bstype.bstype), "LVOLSTORE");
	spdk_bs_init(&dev.bs_dev, &bs_opts, null_cb, NULL);
	SPDK_CU_ASSERT_FATAL(dev.bs != NULL);

	/* The super block names no super blob: spdk_bs_get_super() answers -ENOENT */
	dev.bs->get_super_status = -ENOENT;
	ut_lvs_load_fails_abandoned(&dev, -EILSEQ);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));
	dev.bs->get_super_status = 0;

	/* The super blob is named and carries neither xattr */
	super_blob = calloc(1, sizeof(*super_blob));
	SPDK_CU_ASSERT_FATAL(super_blob != NULL);
	super_blob->id = 0x100;
	TAILQ_INSERT_TAIL(&dev.bs->blobs, super_blob, link);
	dev.bs->super_blobid = 0x100;
	ut_lvs_load_fails_abandoned(&dev, -EILSEQ);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	/* The same super blob does not open, with -ENOENT: a damaged store, not this case */
	super_blob->open_status = -ENOENT;
	ut_lvs_load_fails_abandoned(&dev, -ENODEV);
	super_blob->open_status = 0;

	/* Both xattrs: the store loads */
	spdk_blob_set_xattr(super_blob, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_blob_set_xattr(super_blob, "name", "lvs", strlen("lvs") + 1);
	dev.bs->abandoned = false;
	g_lvserrno = -1;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(!dev.bs->abandoned);
	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	free_dev(&dev);
}

/* spdk_lvs_set_abandoned() abandons the store's blobstore, which spdk_lvs_unload() unloads. */
static void
lvs_set_abandoned(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc;

	init_dev(&dev);
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(!dev.bs->abandoned);

	spdk_lvs_set_abandoned(g_lvol_store);
	CU_ASSERT(dev.bs->abandoned);

	g_bs_unload_count = 0;
	g_bs_unload_abandoned_count = 0;
	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_bs_unload_count == 1);
	CU_ASSERT(g_bs_unload_abandoned_count == 1);
	g_lvol_store = NULL;
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_stores));

	free_dev(&dev);
}

/*
 * spdk_lvs_load_ext passes zero_on_alloc to spdk_bs_load; spdk_lvs_load, which
 * takes no options, loads with it off. It is not on disk: every load says it.
 */
static void
lvs_load_zero_on_alloc(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_bs_opts bs_opts;
	struct spdk_lvs_opts opts;
	struct spdk_blob *super_blob;
	const bool values[] = { true, false, true };
	bool want;
	size_t i;
	int rc;

	init_dev(&dev);
	spdk_bs_opts_init(&bs_opts, sizeof(bs_opts));
	snprintf(bs_opts.bstype.bstype, sizeof(bs_opts.bstype.bstype), "LVOLSTORE");
	spdk_bs_init(&dev.bs_dev, &bs_opts, null_cb, NULL);
	SPDK_CU_ASSERT_FATAL(dev.bs != NULL);
	super_blob = calloc(1, sizeof(*super_blob));
	SPDK_CU_ASSERT_FATAL(super_blob != NULL);
	super_blob->id = 0x100;
	spdk_blob_set_xattr(super_blob, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_blob_set_xattr(super_blob, "name", "lvs", strlen("lvs") + 1);
	TAILQ_INSERT_TAIL(&dev.bs->blobs, super_blob, link);
	dev.bs->super_blobid = 0x100;

	for (i = 0; i <= SPDK_COUNTOF(values); i++) {
		memset(&g_bs_load_opts, 0xA5, sizeof(g_bs_load_opts));
		g_lvserrno = -1;
		g_lvol_store = NULL;
		if (i < SPDK_COUNTOF(values)) {
			want = values[i];
			spdk_lvs_opts_init(&opts);
			opts.zero_on_alloc = want;
			spdk_lvs_load_ext(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete,
					  NULL);
		} else {
			want = false;
			spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, NULL);
		}
		CU_ASSERT(g_lvserrno == 0);
		SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
		CU_ASSERT(g_bs_load_opts.zero_on_alloc == want);

		g_lvserrno = -1;
		rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		g_lvol_store = NULL;
	}

	free_dev(&dev);
}

/*
 * spdk_lvs_load_ext passes force_recover to spdk_bs_load, so that the blobstore scans its
 * metadata even when the super block says it was unloaded cleanly. It is off by default, off
 * through spdk_lvs_load (no options), and off for a caller whose opts_size does not cover it.
 */
static void
lvs_load_force_recover(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_bs_opts bs_opts;
	struct spdk_lvs_opts opts, *short_opts;
	struct spdk_blob *super_blob;
	uint8_t buf[sizeof(struct spdk_lvs_opts) + 64];
	enum { LOAD_EXT_ON, LOAD_EXT_OFF, LOAD_EXT_DEFAULT, LOAD_NO_OPTS, LOAD_SHORT_OPTS, LOAD_END };
	bool want;
	int i, rc;

	spdk_lvs_opts_init(&opts);
	CU_ASSERT(opts.force_recover == false);

	init_dev(&dev);
	spdk_bs_opts_init(&bs_opts, sizeof(bs_opts));
	snprintf(bs_opts.bstype.bstype, sizeof(bs_opts.bstype.bstype), "LVOLSTORE");
	spdk_bs_init(&dev.bs_dev, &bs_opts, null_cb, NULL);
	SPDK_CU_ASSERT_FATAL(dev.bs != NULL);
	super_blob = calloc(1, sizeof(*super_blob));
	SPDK_CU_ASSERT_FATAL(super_blob != NULL);
	super_blob->id = 0x100;
	spdk_blob_set_xattr(super_blob, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_blob_set_xattr(super_blob, "name", "lvs", strlen("lvs") + 1);
	TAILQ_INSERT_TAIL(&dev.bs->blobs, super_blob, link);
	dev.bs->super_blobid = 0x100;

	for (i = 0; i < LOAD_END; i++) {
		memset(&g_bs_load_opts, 0xA5, sizeof(g_bs_load_opts));
		g_lvserrno = -1;
		g_lvol_store = NULL;
		want = false;
		spdk_lvs_opts_init(&opts);
		switch (i) {
		case LOAD_EXT_ON:
			want = true;
			opts.force_recover = true;
			/* Used by spdk_lvs_init() only: a load does not pass it on */
			opts.md_size = 8 * 1024 * 1024;
			spdk_lvs_load_ext(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
			break;
		case LOAD_EXT_OFF:
			opts.force_recover = false;
			spdk_lvs_load_ext(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
			break;
		case LOAD_EXT_DEFAULT:
			spdk_lvs_load_ext(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
			break;
		case LOAD_NO_OPTS:
			spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, NULL);
			break;
		case LOAD_SHORT_OPTS:
			/* A caller built before the field existed: what follows its struct is garbage. */
			memset(buf, 0xA5, sizeof(buf));
			short_opts = (struct spdk_lvs_opts *)buf;
			spdk_lvs_opts_init(short_opts);
			short_opts->opts_size = offsetof(struct spdk_lvs_opts, force_recover);
			memset(buf + short_opts->opts_size, 0xA5, sizeof(buf) - short_opts->opts_size);
			spdk_lvs_load_ext(&dev.bs_dev, short_opts, lvol_store_op_with_handle_complete,
					  NULL);
			break;
		}
		CU_ASSERT(g_lvserrno == 0);
		SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
		CU_ASSERT(g_bs_load_opts.force_recover == want);
		CU_ASSERT(g_bs_load_opts.md_size == 0);

		g_lvserrno = -1;
		rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvserrno == 0);
		g_lvol_store = NULL;
	}

	free_dev(&dev);
}

static void
lvols_load(void)
{
	int rc = -1;
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_with_handle_req *req;
	struct spdk_bs_opts bs_opts;
	struct spdk_blob *super_blob, *blob1, *blob2, *blob3;

	req = calloc(1, sizeof(*req));
	SPDK_CU_ASSERT_FATAL(req != NULL);

	init_dev(&dev);
	spdk_bs_opts_init(&bs_opts, sizeof(bs_opts));
	snprintf(bs_opts.bstype.bstype, sizeof(bs_opts.bstype.bstype), "LVOLSTORE");
	spdk_bs_init(&dev.bs_dev, &bs_opts, null_cb, NULL);
	super_blob = calloc(1, sizeof(*super_blob));
	SPDK_CU_ASSERT_FATAL(super_blob != NULL);
	super_blob->id = 0x100;
	spdk_blob_set_xattr(super_blob, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_blob_set_xattr(super_blob, "name", "lvs", strlen("lvs") + 1);
	TAILQ_INSERT_TAIL(&dev.bs->blobs, super_blob, link);
	dev.bs->super_blobid = 0x100;

	/*
	 * Create 3 blobs, write different char values to the last char in the UUID
	 *  to make sure they are unique.
	 */
	blob1 = calloc(1, sizeof(*blob1));
	SPDK_CU_ASSERT_FATAL(blob1 != NULL);
	blob1->id = 0x1;
	spdk_blob_set_xattr(blob1, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_blob_set_xattr(blob1, "name", "lvol1", strlen("lvol1") + 1);
	blob1->uuid[SPDK_UUID_STRING_LEN - 2] = '1';

	blob2 = calloc(1, sizeof(*blob2));
	SPDK_CU_ASSERT_FATAL(blob2 != NULL);
	blob2->id = 0x2;
	spdk_blob_set_xattr(blob2, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_blob_set_xattr(blob2, "name", "lvol2", strlen("lvol2") + 1);
	blob2->uuid[SPDK_UUID_STRING_LEN - 2] = '2';

	blob3 = calloc(1, sizeof(*blob3));
	SPDK_CU_ASSERT_FATAL(blob3 != NULL);
	blob3->id = 0x3;
	spdk_blob_set_xattr(blob3, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_blob_set_xattr(blob3, "name", "lvol3", strlen("lvol3") + 1);
	blob3->uuid[SPDK_UUID_STRING_LEN - 2] = '3';

	/* Load lvs with 0 blobs */
	g_lvserrno = 0;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store != NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);

	TAILQ_INSERT_TAIL(&dev.bs->blobs, blob1, link);
	TAILQ_INSERT_TAIL(&dev.bs->blobs, blob2, link);
	TAILQ_INSERT_TAIL(&dev.bs->blobs, blob3, link);

	/* Load lvs again with 3 blobs, but fail on 1st one */
	g_lvol_store = NULL;
	g_lvserrno = 0;
	blob1->load_status = -1;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	CU_ASSERT(g_lvserrno != 0);
	CU_ASSERT(g_lvol_store == NULL);

	/* Load lvs again with 3 blobs, but fail on 3rd one */
	g_lvol_store = NULL;
	g_lvserrno = 0;
	blob1->load_status = 0;
	blob2->load_status = 0;
	blob3->load_status = -1;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	CU_ASSERT(g_lvserrno != 0);
	CU_ASSERT(g_lvol_store == NULL);

	/* Load lvs again with 3 blobs, with success */
	g_lvol_store = NULL;
	g_lvserrno = 0;
	blob1->load_status = 0;
	blob2->load_status = 0;
	blob3->load_status = 0;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(!TAILQ_EMPTY(&g_lvol_store->lvols));

	g_lvserrno = -1;
	/* rc = */ spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	/*
	 * Disable these two asserts for now.  lvolstore should allow unload as long
	 *  as the lvols were not opened - but this is coming a future patch.
	 */
	/* CU_ASSERT(rc == 0); */
	/* CU_ASSERT(g_lvserrno == 0); */

	free(req);
	free_dev(&dev);
}

static void
lvol_open(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_with_handle_req *req;
	struct spdk_bs_opts bs_opts;
	struct spdk_blob *super_blob, *blob1, *blob2, *blob3;
	struct spdk_lvol *lvol, *tmp;

	req = calloc(1, sizeof(*req));
	SPDK_CU_ASSERT_FATAL(req != NULL);

	init_dev(&dev);
	spdk_bs_opts_init(&bs_opts, sizeof(bs_opts));
	snprintf(bs_opts.bstype.bstype, sizeof(bs_opts.bstype.bstype), "LVOLSTORE");
	spdk_bs_init(&dev.bs_dev, &bs_opts, null_cb, NULL);
	super_blob = calloc(1, sizeof(*super_blob));
	SPDK_CU_ASSERT_FATAL(super_blob != NULL);
	super_blob->id = 0x100;
	spdk_blob_set_xattr(super_blob, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_blob_set_xattr(super_blob, "name", "lvs", strlen("lvs") + 1);
	TAILQ_INSERT_TAIL(&dev.bs->blobs, super_blob, link);
	dev.bs->super_blobid = 0x100;

	/*
	 * Create 3 blobs, write different char values to the last char in the UUID
	 *  to make sure they are unique.
	 */
	blob1 = calloc(1, sizeof(*blob1));
	SPDK_CU_ASSERT_FATAL(blob1 != NULL);
	blob1->id = 0x1;
	spdk_blob_set_xattr(blob1, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_blob_set_xattr(blob1, "name", "lvol1", strlen("lvol1") + 1);
	blob1->uuid[SPDK_UUID_STRING_LEN - 2] = '1';

	blob2 = calloc(1, sizeof(*blob2));
	SPDK_CU_ASSERT_FATAL(blob2 != NULL);
	blob2->id = 0x2;
	spdk_blob_set_xattr(blob2, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_blob_set_xattr(blob2, "name", "lvol2", strlen("lvol2") + 1);
	blob2->uuid[SPDK_UUID_STRING_LEN - 2] = '2';

	blob3 = calloc(1, sizeof(*blob3));
	SPDK_CU_ASSERT_FATAL(blob3 != NULL);
	blob3->id = 0x2;
	spdk_blob_set_xattr(blob3, "uuid", uuid, SPDK_UUID_STRING_LEN);
	spdk_blob_set_xattr(blob3, "name", "lvol3", strlen("lvol3") + 1);
	blob3->uuid[SPDK_UUID_STRING_LEN - 2] = '3';

	TAILQ_INSERT_TAIL(&dev.bs->blobs, blob1, link);
	TAILQ_INSERT_TAIL(&dev.bs->blobs, blob2, link);
	TAILQ_INSERT_TAIL(&dev.bs->blobs, blob3, link);

	/* Load lvs with 3 blobs */
	g_lvol_store = NULL;
	g_lvserrno = 0;
	spdk_lvs_load(&dev.bs_dev, lvol_store_op_with_handle_complete, req);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvol_stores));

	blob1->open_status = -1;
	blob2->open_status = -1;
	blob3->open_status = -1;

	/* Fail opening all lvols */
	TAILQ_FOREACH_SAFE(lvol, &g_lvol_store->lvols, link, tmp) {
		spdk_lvol_open(lvol, lvol_op_with_handle_complete, NULL);
		CU_ASSERT(g_lvserrno != 0);
	}

	blob1->open_status = 0;
	blob2->open_status = 0;
	blob3->open_status = 0;

	/* Open all lvols */
	TAILQ_FOREACH_SAFE(lvol, &g_lvol_store->lvols, link, tmp) {
		spdk_lvol_open(lvol, lvol_op_with_handle_complete, NULL);
		CU_ASSERT(g_lvserrno == 0);
	}

	/* Close all lvols */
	TAILQ_FOREACH_SAFE(lvol, &g_lvol_store->lvols, link, tmp) {
		spdk_lvol_close(lvol, op_complete, NULL);
		CU_ASSERT(g_lvserrno == 0);
	}

	g_lvserrno = -1;
	spdk_lvs_destroy(g_lvol_store, op_complete, NULL);

	free(req);
	free(blob1);
	free(blob2);
	free(blob3);
}

static void
lvol_snapshot(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol *lvol;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	lvol = g_lvol;

	spdk_lvol_create_snapshot(lvol, "snap", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT_STRING_EQUAL(g_lvol->name, "snap");

	/* Lvol has to be closed (or destroyed) before unloading lvol store. */
	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = -1;

	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = -1;

	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
lvol_snapshot_fail(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol *lvol, *snap;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	lvol = g_lvol;

	spdk_lvol_create_snapshot(NULL, "snap", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno < 0);
	SPDK_CU_ASSERT_FATAL(g_lvol == NULL);

	spdk_lvol_create_snapshot(lvol, "", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno < 0);
	SPDK_CU_ASSERT_FATAL(g_lvol == NULL);

	spdk_lvol_create_snapshot(lvol, NULL, lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno < 0);
	SPDK_CU_ASSERT_FATAL(g_lvol == NULL);

	spdk_lvol_create_snapshot(lvol, "snap", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT_STRING_EQUAL(g_lvol->name, "snap");

	snap = g_lvol;

	spdk_lvol_create_snapshot(lvol, "snap", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno < 0);

	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = -1;

	spdk_lvol_close(snap, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = -1;

	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
lvol_clone(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol *lvol;
	struct spdk_lvol *snap;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	lvol = g_lvol;

	spdk_lvol_create_snapshot(lvol, "snap", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT_STRING_EQUAL(g_lvol->name, "snap");

	snap = g_lvol;

	spdk_lvol_create_clone(snap, "clone", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT_STRING_EQUAL(g_lvol->name, "clone");

	/* Lvol has to be closed (or destroyed) before unloading lvol store. */
	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = -1;

	spdk_lvol_close(snap, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = -1;

	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = -1;

	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
lvol_clone_fail(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol *lvol;
	struct spdk_lvol *snap;
	struct spdk_lvol *clone;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	lvol = g_lvol;

	spdk_lvol_create_snapshot(lvol, "snap", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT_STRING_EQUAL(g_lvol->name, "snap");

	snap = g_lvol;

	spdk_lvol_create_clone(NULL, "clone", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno < 0);

	spdk_lvol_create_clone(snap, "", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno < 0);

	spdk_lvol_create_clone(snap, NULL, lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno < 0);

	spdk_lvol_create_clone(snap, "clone", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT_STRING_EQUAL(g_lvol->name, "clone");

	clone = g_lvol;

	spdk_lvol_create_clone(snap, "clone", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno < 0);

	/* Lvol has to be closed (or destroyed) before unloading lvol store. */
	spdk_lvol_close(clone, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = -1;

	spdk_lvol_close(snap, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = -1;

	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = -1;

	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
lvol_iter_clones(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol *lvol, *snap, *clone;
	struct spdk_lvs_opts opts;
	struct count_clones_ctx ctx = { 0 };
	spdk_blob_id mock_clones[2];
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_spdk_blob_get_clones_ids = mock_clones;

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	/* Create a volume */
	spdk_lvol_create(g_lvol_store, "lvol", 10, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol = g_lvol;

	/* Create a snapshot of the volume */
	spdk_lvol_create_snapshot(lvol, "snap", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT_STRING_EQUAL(g_lvol->name, "snap");
	snap = g_lvol;

	g_spdk_blob_get_clones_snap_id = snap->blob_id;
	g_spdk_blob_get_clones_count = 1;
	mock_clones[0] = lvol->blob_id;

	/* The snapshot turned the lvol into a clone, so the snapshot now has one clone. */
	memset(&ctx, 0, sizeof(ctx));
	rc = spdk_lvol_iter_immediate_clones(snap, count_clones, &ctx);
	CU_ASSERT(rc == 0);
	CU_ASSERT(ctx.count == 1);

	/* The snapshotted volume still has no clones. */
	memset(&ctx, 0, sizeof(ctx));
	rc = spdk_lvol_iter_immediate_clones(lvol, count_clones, &ctx);
	CU_ASSERT(rc == 0);
	CU_ASSERT(ctx.count == 0);

	/* Iteration can be stopped and the return value is propagated. */
	memset(&ctx, 0, sizeof(ctx));
	ctx.stop_on_lvol = lvol;
	ctx.stop_errno = 42;
	rc = spdk_lvol_iter_immediate_clones(snap, count_clones, &ctx);
	CU_ASSERT(rc == 42);
	CU_ASSERT(ctx.count == 0);

	/* Create a clone of the snapshot */
	spdk_lvol_create_clone(snap, "clone", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT_STRING_EQUAL(g_lvol->name, "clone");
	clone = g_lvol;

	g_spdk_blob_get_clones_count = 2;
	mock_clones[1] = clone->blob_id;

	/* The snapshot now has two clones */
	memset(&ctx, 0, sizeof(ctx));
	rc = spdk_lvol_iter_immediate_clones(snap, count_clones, &ctx);
	CU_ASSERT(rc == 0);
	CU_ASSERT(ctx.count == 2);

	/* Cleanup */
	g_spdk_blob_get_clones_snap_id = 0xbad;
	g_spdk_blob_get_clones_count = 0;
	g_spdk_blob_get_clones_ids = NULL;

	spdk_lvol_close(snap, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	spdk_lvol_close(clone, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
	g_lvol = NULL;

	free_dev(&dev);
}

static void
lvol_names(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol, *lvol2;
	char fullname[SPDK_LVOL_NAME_MAX];
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	g_lvol_store = NULL;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs = g_lvol_store;

	rc = spdk_lvol_create(lvs, NULL, 1, false, LVOL_CLEAR_WITH_DEFAULT, lvol_op_with_handle_complete,
			      NULL);
	CU_ASSERT(rc == -EINVAL);

	rc = spdk_lvol_create(lvs, "", 1, false, LVOL_CLEAR_WITH_DEFAULT, lvol_op_with_handle_complete,
			      NULL);
	CU_ASSERT(rc == -EINVAL);

	memset(fullname, 'x', sizeof(fullname));
	rc = spdk_lvol_create(lvs, fullname, 1, false, LVOL_CLEAR_WITH_DEFAULT,
			      lvol_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EINVAL);

	g_lvserrno = -1;
	rc = spdk_lvol_create(lvs, "lvol", 1, false, LVOL_CLEAR_WITH_DEFAULT, lvol_op_with_handle_complete,
			      NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol = g_lvol;

	rc = spdk_lvol_create(lvs, "lvol", 1, false, LVOL_CLEAR_WITH_DEFAULT, lvol_op_with_handle_complete,
			      NULL);
	CU_ASSERT(rc == -EEXIST);

	g_lvserrno = -1;
	rc = spdk_lvol_create(lvs, "lvol2", 1, false, LVOL_CLEAR_WITH_DEFAULT, lvol_op_with_handle_complete,
			      NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol2 = g_lvol;

	spdk_lvol_close(lvol, op_complete, NULL);
	spdk_lvol_destroy(lvol, op_complete, NULL);

	g_lvserrno = -1;
	g_lvol = NULL;
	rc = spdk_lvol_create(lvs, "lvol", 1, false, LVOL_CLEAR_WITH_DEFAULT, lvol_op_with_handle_complete,
			      NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol = g_lvol;

	spdk_lvol_close(lvol, op_complete, NULL);
	spdk_lvol_destroy(lvol, op_complete, NULL);

	spdk_lvol_close(lvol2, op_complete, NULL);
	spdk_lvol_destroy(lvol2, op_complete, NULL);

	/* Simulate creating two lvols with same name simultaneously. */
	lvol = calloc(1, sizeof(*lvol));
	SPDK_CU_ASSERT_FATAL(lvol != NULL);
	snprintf(lvol->name, sizeof(lvol->name), "tmp_name");
	TAILQ_INSERT_TAIL(&lvs->pending_lvols, lvol, link);
	rc = spdk_lvol_create(lvs, "tmp_name", 1, false, LVOL_CLEAR_WITH_DEFAULT,
			      lvol_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EEXIST);

	/* Remove name from temporary list and try again. */
	TAILQ_REMOVE(&lvs->pending_lvols, lvol, link);
	free(lvol);

	rc = spdk_lvol_create(lvs, "tmp_name", 1, false, LVOL_CLEAR_WITH_DEFAULT,
			      lvol_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol = g_lvol;

	spdk_lvol_close(lvol, op_complete, NULL);
	spdk_lvol_destroy(lvol, op_complete, NULL);

	g_lvserrno = -1;
	rc = spdk_lvs_destroy(lvs, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
}

static void
lvol_rename(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol, *lvol2;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	g_lvol_store = NULL;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs = g_lvol_store;

	/* Trying to create new lvol */
	g_lvserrno = -1;
	rc = spdk_lvol_create(lvs, "lvol", 1, false, LVOL_CLEAR_WITH_DEFAULT, lvol_op_with_handle_complete,
			      NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol = g_lvol;

	/* Trying to create second lvol with existing lvol name */
	g_lvserrno = -1;
	g_lvol = NULL;
	rc = spdk_lvol_create(lvs, "lvol", 1, false, LVOL_CLEAR_WITH_DEFAULT, lvol_op_with_handle_complete,
			      NULL);
	CU_ASSERT(rc == -EEXIST);
	CU_ASSERT(g_lvserrno == -1);
	SPDK_CU_ASSERT_FATAL(g_lvol == NULL);

	/* Trying to create second lvol with non existing name */
	g_lvserrno = -1;
	rc = spdk_lvol_create(lvs, "lvol2", 1, false, LVOL_CLEAR_WITH_DEFAULT, lvol_op_with_handle_complete,
			      NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol2 = g_lvol;

	/* Trying to rename lvol with not existing name */
	spdk_lvol_rename(lvol, "lvol_new", op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT_STRING_EQUAL(lvol->name, "lvol_new");

	/* Trying to rename lvol with other lvol name */
	spdk_lvol_rename(lvol2, "lvol_new", op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EEXIST);
	CU_ASSERT_STRING_NOT_EQUAL(lvol2->name, "lvol_new");

	/* The md sync fails: the blob gets its old name back, which a later
	 * md write of the (still dirty) blob writes. */
	g_blob_sync_md_rc = -EIO;
	spdk_lvol_rename(lvol, "lvol_failed", op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EIO);
	CU_ASSERT_STRING_EQUAL(lvol->name, "lvol_new");
	CU_ASSERT_STRING_EQUAL(lvol->blob->name, "lvol_new");
	g_blob_sync_md_rc = 0;

	spdk_lvol_close(lvol, op_complete, NULL);
	spdk_lvol_destroy(lvol, op_complete, NULL);

	spdk_lvol_close(lvol2, op_complete, NULL);
	spdk_lvol_destroy(lvol2, op_complete, NULL);

	g_lvserrno = -1;
	rc = spdk_lvs_destroy(lvs, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
}

static void
lvs_rename(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	struct spdk_lvol_store *lvs, *lvs2;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	g_lvserrno = -1;
	g_lvol_store = NULL;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs = g_lvol_store;

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "unimportant_lvs_name");
	g_lvserrno = -1;
	g_lvol_store = NULL;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs2 = g_lvol_store;

	/* Trying to rename lvs with new name */
	spdk_lvs_rename(lvs, "new_lvs_name", op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT_STRING_EQUAL(lvs->name, "new_lvs_name");

	/* Trying to rename lvs with name lvs already has */
	spdk_lvs_rename(lvs, "new_lvs_name", op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT_STRING_EQUAL(lvs->name, "new_lvs_name");

	/* Trying to rename lvs with name already existing */
	spdk_lvs_rename(lvs2, "new_lvs_name", op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EEXIST);
	CU_ASSERT_STRING_EQUAL(lvs2->name, "unimportant_lvs_name");

	/* Trying to rename lvs with another rename process started with the same name */
	/* Simulate renaming process in progress */
	snprintf(lvs2->new_name, sizeof(lvs2->new_name), "another_new_lvs_name");
	CU_ASSERT_STRING_EQUAL(lvs2->new_name, "another_new_lvs_name");
	/* Start second process */
	spdk_lvs_rename(lvs, "another_new_lvs_name", op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EEXIST);
	CU_ASSERT_STRING_EQUAL(lvs->name, "new_lvs_name");
	/* reverting lvs2 new name to proper value */
	snprintf(lvs2->new_name, sizeof(lvs2->new_name), "unimportant_lvs_name");
	CU_ASSERT_STRING_EQUAL(lvs2->new_name, "unimportant_lvs_name");

	/* The md sync fails: the super blob gets its old name back before its
	 * close, which writes it (the blob is still dirty). */
	g_blob_sync_md_rc = -EIO;
	spdk_lvs_rename(lvs, "failed_lvs_name", op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EIO);
	CU_ASSERT_STRING_EQUAL(lvs->name, "new_lvs_name");
	CU_ASSERT_STRING_EQUAL(lvs->new_name, "new_lvs_name");
	SPDK_CU_ASSERT_FATAL(lvs->super_blob != NULL);
	CU_ASSERT_STRING_EQUAL(lvs->super_blob->name, "new_lvs_name");
	g_blob_sync_md_rc = 0;

	/* Simulate error while lvs rename */
	g_lvs_rename_blob_open_error = true;
	spdk_lvs_rename(lvs, "complete_new_lvs_name", op_complete, NULL);
	CU_ASSERT(g_lvserrno != 0);
	CU_ASSERT_STRING_EQUAL(lvs->name, "new_lvs_name");
	CU_ASSERT_STRING_EQUAL(lvs->new_name, "new_lvs_name");
	g_lvs_rename_blob_open_error = false;

	g_lvserrno = -1;
	rc = spdk_lvs_destroy(lvs, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	g_lvserrno = -1;
	rc = spdk_lvs_destroy(lvs2, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
}
static void
lvol_refcnt(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	struct spdk_lvol *lvol;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);


	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);

	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT(g_lvol->ref_count == 1);

	lvol = g_lvol;
	spdk_lvol_open(g_lvol, lvol_op_with_handle_complete, NULL);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT(lvol->ref_count == 2);

	/* Trying to destroy lvol while its open should fail */
	spdk_lvol_destroy(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno != 0);

	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(lvol->ref_count == 1);
	CU_ASSERT(g_lvserrno == 0);

	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(lvol->ref_count == 0);
	CU_ASSERT(g_lvserrno == 0);

	/* Try to close already closed lvol */
	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(lvol->ref_count == 0);
	CU_ASSERT(g_lvserrno != 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
lvol_create_thin_provisioned(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	CU_ASSERT(g_lvol->blob->thin_provisioned == false);

	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	spdk_lvol_create(g_lvol_store, "lvol", 10, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	CU_ASSERT(g_lvol->blob->thin_provisioned == true);

	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
lvol_inflate(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	g_inflate_rc = -1;
	spdk_lvol_inflate(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno != 0);

	g_inflate_rc = 0;
	spdk_lvol_inflate(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);

	/* Make sure that all references to the io_channel was closed after
	 * inflate call
	 */
	CU_ASSERT(g_io_channel == NULL);
}

static void
lvol_decouple_parent(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	g_inflate_rc = -1;
	spdk_lvol_decouple_parent(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno != 0);

	g_inflate_rc = 0;
	spdk_lvol_decouple_parent(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);

	/* Make sure that all references to the io_channel was closed after
	 * inflate call
	 */
	CU_ASSERT(g_io_channel == NULL);
}

static void
lvol_get_xattr(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	int rc = 0;
	struct spdk_lvol *lvol;
	const char *value = NULL;
	size_t value_len = 0;

	init_dev(&dev);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol = g_lvol;

	/* Should be able to look up name */
	lvol_get_xattr_value(lvol, "name", (const void **)&value, &value_len);
	CU_ASSERT(value != NULL && strcmp(value, "lvol") == 0);
	CU_ASSERT(value_len != 0);

	/* Looking up something that doesn't exist should indicate non-existence */
	lvol_get_xattr_value(lvol, "mumble", (const void **)&value, &value_len);
	CU_ASSERT(value == NULL);
	CU_ASSERT(value_len == 0);

	/* Clean up */
	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

struct spdk_bs_dev *g_esnap_bs_dev;
int g_esnap_bs_dev_errno = -ENOTSUP;

static int
ut_esnap_bs_dev_create(void *bs_ctx, void *blob_ctx, struct spdk_blob *blob,
		       const void *esnap_id, uint32_t id_len,
		       struct spdk_bs_dev **_bs_dev)
{
	*_bs_dev = g_esnap_bs_dev;
	return g_esnap_bs_dev_errno;
}

static void
lvol_esnap_reload(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_with_handle_req *req;
	struct spdk_lvs_opts opts;
	int rc;

	g_esnap_bs_dev = NULL;
	g_esnap_bs_dev_errno = -ENOTSUP;

	req = calloc(1, sizeof(*req));
	SPDK_CU_ASSERT_FATAL(req != NULL);

	init_dev(&dev);

	/* Create an lvstore with external snapshot support */
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	opts.esnap_bs_dev_create = ut_esnap_bs_dev_create;
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(dev.bs->esnap_bs_dev_create == ut_esnap_bs_dev_create);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	/* Unload the lvstore */
	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	/* Load the lvstore with external snapshot support */
	g_lvserrno = -1;
	spdk_lvs_opts_init(&opts);
	opts.esnap_bs_dev_create = ut_esnap_bs_dev_create;
	spdk_lvs_load_ext(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(dev.bs->esnap_bs_dev_create == ut_esnap_bs_dev_create);

	g_lvserrno = -1;
	rc = spdk_lvs_destroy(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free(req);
}

static void
lvol_esnap_create_bad_args(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_bdev esnap_bdev;
	struct spdk_lvs_opts opts;
	char long_name[SPDK_LVOL_NAME_MAX + 1];
	int rc;
	struct ut_cb_res lvres1, lvres2;
	struct spdk_lvol *lvol;
	char uuid_str[SPDK_UUID_STRING_LEN];
	uint64_t block_sz, cluster_sz;

	init_dev(&dev);
	block_sz = dev.bs_dev.blocklen;

	spdk_lvs_opts_init(&opts);
	cluster_sz = opts.cluster_sz;
	snprintf(opts.name, sizeof(opts.name), "lvs");
	opts.esnap_bs_dev_create = ut_esnap_bs_dev_create;
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	init_bdev(&esnap_bdev, "bdev1", BS_CLUSTER_SIZE);
	CU_ASSERT(spdk_uuid_fmt_lower(uuid_str, sizeof(uuid_str), &esnap_bdev.uuid) == 0);
	MOCK_SET(spdk_bdev_get_by_name, &esnap_bdev);

	/* error with lvs == NULL */
	rc = spdk_lvol_create_esnap_clone(uuid_str, strlen(uuid_str), cluster_sz, NULL, "clone1",
					  lvol_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EINVAL);

	/* error with clone name that is too short */
	rc = spdk_lvol_create_esnap_clone(uuid_str, strlen(uuid_str), cluster_sz, g_lvol_store, "",
					  lvol_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EINVAL);

	/* error with clone name that is too long */
	memset(long_name, 'a', sizeof(long_name));
	rc = spdk_lvol_create_esnap_clone(uuid_str, strlen(uuid_str), cluster_sz, g_lvol_store,
					  long_name, lvol_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EINVAL);

	/* error with size that is not a multiple of an integer multiple of cluster_sz */
	CU_ASSERT(((cluster_sz + block_sz) % cluster_sz) != 0);
	rc = spdk_lvol_create_esnap_clone(uuid_str, strlen(uuid_str), cluster_sz + block_sz,
					  g_lvol_store, "clone1",
					  lvol_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EINVAL);

	/* error when an lvol with that name already exists */
	spdk_lvol_create(g_lvol_store, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol = g_lvol;
	rc = spdk_lvol_create_esnap_clone(uuid_str, strlen(uuid_str), cluster_sz, g_lvol_store,
					  "lvol", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EEXIST);
	spdk_lvol_close(lvol, op_complete, ut_cb_res_clear(&lvres1));
	spdk_lvol_destroy(lvol, op_complete, ut_cb_res_clear(&lvres2));
	poll_threads();
	CU_ASSERT(lvres1.err == 0);
	CU_ASSERT(lvres2.err == 0);
	g_lvol = NULL;

	/* error when two clones created at the same time with the same name */
	rc = spdk_lvol_create_esnap_clone(uuid_str, strlen(uuid_str), cluster_sz, g_lvol_store,
					  "clone1", lvol_op_with_handle_complete,
					  ut_cb_res_clear(&lvres1));
	rc = spdk_lvol_create_esnap_clone(uuid_str, strlen(uuid_str), cluster_sz, g_lvol_store,
					  "clone1", lvol_op_with_handle_complete,
					  ut_cb_res_clear(&lvres2));
	CU_ASSERT(rc == -EEXIST);
	poll_threads();
	CU_ASSERT(g_lvol != NULL);
	CU_ASSERT(lvres1.err == 0);
	CU_ASSERT(lvres2.err == 0xbad);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_store->pending_lvols));
	spdk_lvol_close(g_lvol, op_complete, ut_cb_res_clear(&lvres1));
	spdk_lvol_destroy(g_lvol, op_complete, ut_cb_res_clear(&lvres2));
	poll_threads();
	CU_ASSERT(lvres1.err == 0);
	CU_ASSERT(lvres2.err == 0);
	g_lvol = NULL;

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&dev);
}

static void
lvol_esnap_create_delete(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_bdev esnap_bdev;
	struct spdk_lvs_opts opts;
	char uuid_str[SPDK_UUID_STRING_LEN];
	int rc;
	uint64_t cluster_sz;

	init_dev(&dev);
	init_dev(&g_esnap_dev);

	spdk_lvs_opts_init(&opts);
	cluster_sz = opts.cluster_sz;
	snprintf(opts.name, sizeof(opts.name), "lvs");
	opts.esnap_bs_dev_create = ut_esnap_bs_dev_create;
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	g_lvserrno = 0xbad;
	init_bdev(&esnap_bdev, "bdev1", BS_CLUSTER_SIZE);
	CU_ASSERT(spdk_uuid_fmt_lower(uuid_str, sizeof(uuid_str), &esnap_bdev.uuid) == 0);
	MOCK_SET(spdk_bdev_get_by_name, &esnap_bdev);
	rc = spdk_lvol_create_esnap_clone(uuid_str, strlen(uuid_str), cluster_sz, g_lvol_store,
					  "clone1", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	poll_threads();
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	MOCK_CLEAR(spdk_bdev_get_by_name);

	g_lvserrno = 0xbad;
	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvserrno = 0xbad;
	spdk_lvol_destroy(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol = NULL;

	g_lvserrno = -1;
	rc = spdk_lvs_destroy(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
}

static void
lvol_esnap_load_esnaps(void)
{
	struct spdk_blob	blob = { .id = 42 };
	struct spdk_lvol_store	*lvs;
	struct spdk_lvol	*lvol;
	struct spdk_bs_dev	*bs_dev = NULL;
	struct spdk_bs_dev	esnap_bs_dev = { 0 };
	int			rc;
	uint64_t		esnap_id = 42;

	lvs = lvs_alloc();
	SPDK_CU_ASSERT_FATAL(lvs != NULL);
	lvs->esnap_bs_dev_create = ut_esnap_bs_dev_create;
	lvol = lvol_alloc(lvs, __func__, true, LVOL_CLEAR_WITH_DEFAULT);
	SPDK_CU_ASSERT_FATAL(lvol != NULL);

	/* Handle missing bs_ctx and blob_ctx gracefully */
	rc = lvs_esnap_bs_dev_create(NULL, NULL, &blob, &esnap_id, sizeof(esnap_id), &bs_dev);
	CU_ASSERT(rc == -EINVAL);

	/* Do not try to load external snapshot when load_esnaps is false */
	g_spdk_blob_get_esnap_id_called = false;
	bs_dev = NULL;
	rc = lvs_esnap_bs_dev_create(lvs, lvol, &blob, &esnap_id, sizeof(esnap_id), &bs_dev);
	CU_ASSERT(rc == 0);
	CU_ASSERT(bs_dev == NULL);
	CU_ASSERT(!g_spdk_blob_get_esnap_id_called);

	/* Same, with only lvs */
	bs_dev = NULL;
	rc = lvs_esnap_bs_dev_create(lvs, NULL, &blob, &esnap_id, sizeof(esnap_id), &bs_dev);
	CU_ASSERT(rc == 0);
	CU_ASSERT(bs_dev == NULL);
	CU_ASSERT(!g_spdk_blob_get_esnap_id_called);

	/* Same, with only lvol */
	bs_dev = NULL;
	rc = lvs_esnap_bs_dev_create(NULL, lvol, &blob, &esnap_id, sizeof(esnap_id), &bs_dev);
	CU_ASSERT(rc == 0);
	CU_ASSERT(bs_dev == NULL);
	CU_ASSERT(!g_spdk_blob_get_esnap_id_called);

	/* Happy path */
	g_esnap_bs_dev = &esnap_bs_dev;
	g_esnap_bs_dev_errno = 0;

	lvs->load_esnaps = true;
	ut_spdk_bdev_create_bs_dev_ro = 0;
	g_spdk_blob_get_esnap_id_errno = 0;
	bs_dev = NULL;
	rc = lvs_esnap_bs_dev_create(lvs, lvol, &blob, &esnap_id, sizeof(esnap_id), &bs_dev);
	CU_ASSERT(rc == 0);

	/* Clean up */
	lvol_free(lvol);
	lvs_free(lvs);
	g_esnap_bs_dev = NULL;
	g_esnap_bs_dev_errno = -ENOTSUP;
}

struct ut_degraded_dev {
	struct spdk_bs_dev	bs_dev;
	struct spdk_lvol	*lvol;
};

static void
ut_destroy_degraded(struct spdk_bs_dev *ddev)
{
	free(ddev);
}

static int
ut_create_degraded(struct spdk_lvol_store *lvs, struct spdk_lvol *lvol,
		   struct spdk_blob *blob, const char *name, struct spdk_bs_dev **bs_dev)
{
	struct ut_degraded_dev	*ddev;

	ddev = calloc(1, sizeof(*ddev));
	SPDK_CU_ASSERT_FATAL(ddev != NULL);

	ddev->lvol = lvol;
	ddev->bs_dev.destroy = ut_destroy_degraded;
	ddev->bs_dev.blockcnt = UINT64_MAX / 512;
	ddev->bs_dev.blocklen = 512;
	*bs_dev = &ddev->bs_dev;
	return 0;
}

static void
lvol_esnap_missing(void)
{
	struct lvol_ut_bs_dev	dev;
	struct spdk_lvs_opts	opts;
	struct spdk_blob	blob = { .id = 42 };
	struct ut_cb_res	cb_res;
	struct spdk_lvol_store	*lvs;
	struct spdk_lvol	*lvol1, *lvol2;
	struct spdk_bs_dev	*bs_dev;
	struct spdk_bdev	esnap_bdev;
	struct spdk_lvs_degraded_lvol_set *degraded_set;
	const char		*name1 = "lvol1";
	const char		*name2 = "lvol2";
	char			uuid_str[SPDK_UUID_STRING_LEN];
	uint64_t		cluster_sz;
	int			rc;

	/* Create an lvstore */
	init_dev(&dev);
	spdk_lvs_opts_init(&opts);
	cluster_sz = opts.cluster_sz;
	snprintf(opts.name, sizeof(opts.name), "lvs");
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs = g_lvol_store;
	lvs->load_esnaps = true;

	/* Pre-populate the lvstore with a degraded device */
	lvol1 = lvol_alloc(lvs, name1, true, LVOL_CLEAR_WITH_DEFAULT);
	SPDK_CU_ASSERT_FATAL(lvol1 != NULL);
	lvol1->blob_id = blob.id;
	TAILQ_REMOVE(&lvs->pending_lvols, lvol1, link);
	TAILQ_INSERT_TAIL(&lvs->lvols, lvol1, link);
	rc = ut_create_degraded(lvs, lvol1, &blob, name1, &bs_dev);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(bs_dev != NULL);

	/* A clone with a missing external snapshot prevents a conflicting clone's creation */
	init_bdev(&esnap_bdev, "bdev1", BS_CLUSTER_SIZE);
	CU_ASSERT(spdk_uuid_fmt_lower(uuid_str, sizeof(uuid_str), &esnap_bdev.uuid) == 0);
	MOCK_SET(spdk_bdev_get_by_name, &esnap_bdev);
	rc = spdk_lvol_create_esnap_clone(uuid_str, sizeof(uuid_str), cluster_sz, g_lvol_store,
					  name1, lvol_op_with_handle_complete,
					  ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == -EEXIST);
	CU_ASSERT(ut_cb_res_untouched(&cb_res));
	MOCK_CLEAR(spdk_bdev_get_by_name);

	/* A clone with a missing external snapshot prevents a conflicting lvol's creation */
	rc = spdk_lvol_create(lvs, name1, 10, false, LVOL_CLEAR_WITH_DEFAULT,
			      lvol_op_with_handle_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(rc == -EEXIST);
	CU_ASSERT(ut_cb_res_untouched(&cb_res));

	/* Using a unique lvol name allows the clone to be created. */
	MOCK_SET(spdk_bdev_get_by_name, &esnap_bdev);
	MOCK_SET(spdk_blob_is_esnap_clone, true);
	rc = spdk_lvol_create_esnap_clone(uuid_str, sizeof(uuid_str), cluster_sz, g_lvol_store,
					  name2, lvol_op_with_handle_complete,
					  ut_cb_res_clear(&cb_res));
	SPDK_CU_ASSERT_FATAL(rc == 0);
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	lvol2 = cb_res.data;
	CU_ASSERT(lvol2->degraded_set == NULL);
	spdk_lvol_close(lvol2, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	spdk_lvol_destroy(lvol2, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	MOCK_CLEAR(spdk_blob_is_esnap_clone);
	MOCK_CLEAR(spdk_bdev_get_by_name);

	/* Destroying the esnap clone removes it from the degraded_set esnaps tree. */
	spdk_lvol_destroy(lvol1, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	CU_ASSERT(RB_EMPTY(&lvs->degraded_lvol_sets_tree));
	bs_dev->destroy(bs_dev);

	/* Create a missing device again */
	lvol1 = lvol_alloc(lvs, name1, true, LVOL_CLEAR_WITH_DEFAULT);
	SPDK_CU_ASSERT_FATAL(lvol1 != NULL);
	lvol1->blob_id = blob.id;
	TAILQ_REMOVE(&lvs->pending_lvols, lvol1, link);
	TAILQ_INSERT_TAIL(&lvs->lvols, lvol1, link);
	rc = ut_create_degraded(lvs, lvol1, &blob, name1, &bs_dev);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(bs_dev != NULL);
	lvol1->blob = &blob;
	rc = spdk_lvs_esnap_missing_add(lvs, lvol1, esnap_bdev.name, strlen(esnap_bdev.name) + 1);
	CU_ASSERT(rc == 0);
	lvol1->ref_count = 1;

	/*
	 * Creating a snapshot of lvol1 makes lvol1 a clone of the new snapshot. What was a clone of
	 * the external snapshot is now a clone of the snapshot. The snapshot is a clone of the
	 * external snapshot.  Now the snapshot is degraded_set its external snapshot.
	 */
	degraded_set = lvol1->degraded_set;
	CU_ASSERT(degraded_set != NULL);
	spdk_lvol_create_snapshot(lvol1, name2, lvol_op_with_handle_complete,
				  ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	SPDK_CU_ASSERT_FATAL(cb_res.data != NULL);
	lvol2 = cb_res.data;
	CU_ASSERT(lvol1->degraded_set == NULL);
	CU_ASSERT(lvol2->degraded_set == degraded_set);

	/*
	 * Removing the snapshot (lvol2) makes the first lvol (lvol1) back into a clone of an
	 * external snapshot.
	 */
	MOCK_SET(spdk_blob_is_esnap_clone, true);
	g_spdk_blob_get_clones_snap_id = lvol2->blob_id;
	g_spdk_blob_get_clones_ids = &lvol1->blob_id;
	g_spdk_blob_get_clones_count = 1;
	spdk_lvol_close(lvol2, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	spdk_lvol_destroy(lvol2, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	CU_ASSERT(lvol1->degraded_set == degraded_set);
	g_spdk_blob_get_clones_snap_id = 0xbad;
	g_spdk_blob_get_clones_ids = NULL;
	g_spdk_blob_get_clones_count = 0;

	/* Clean up */
	spdk_lvol_close(lvol1, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	spdk_lvol_destroy(lvol1, op_complete, ut_cb_res_clear(&cb_res));
	CU_ASSERT(cb_res.err == 0);
	bs_dev->destroy(bs_dev);
	rc = spdk_lvs_destroy(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	MOCK_CLEAR(spdk_blob_is_esnap_clone);
}

struct hotplug_lvol {
	/*
	 * These fields must be set before calling lvol_esnap_hotplug_scenario().
	 */
	char *lvol_name;
	char *esnap_id;
	/* How many times hotplug is expected to be called, likely 1. */
	int expect_hp_count;
	/* If not 0, return this during hotplug without registering esnap_dev. */
	int hotplug_retval;
	/* If true, call spdk_lvs_esnap_missing_add(), return 0, NULL bs_dev */
	bool register_missing;

	/*
	 * These fields set are set by lvol_esnap_hotplug_scenario().
	 */
	struct spdk_lvol *lvol;
	int id_len;
	int hp_count;
	bool created;
};

struct missing_esnap {
	char *esnap_id;
	struct spdk_bs_dev *esnap_dev;
	int expect_missing_lvol_count_after_create;
	int expect_missing_lvol_count_after_hotplug;
};

/* Arrays. Terminate with a zeroed struct. */
struct hotplug_lvol *g_hotplug_lvols;
struct missing_esnap *g_missing_esnap;

static int
missing_get_lvol_count(struct spdk_lvol_store *lvs, char *esnap_id)
{
	struct spdk_lvs_degraded_lvol_set find = { 0 };
	struct spdk_lvs_degraded_lvol_set *found;
	struct spdk_lvol *lvol;
	int count = 0;

	find.esnap_id = esnap_id;
	find.id_len = strlen(esnap_id) + 1;

	found = RB_FIND(degraded_lvol_sets_tree, &lvs->degraded_lvol_sets_tree, &find);
	if (found == NULL) {
		return 0;
	}
	TAILQ_FOREACH(lvol, &found->lvols, degraded_link) {
		count++;
	}
	return count;
}

static struct missing_esnap *
get_missing_esnap(struct missing_esnap *missing_esnap, const char *esnap_id)
{
	for (; missing_esnap->esnap_id != NULL; missing_esnap++) {
		if (strcmp(missing_esnap->esnap_id, esnap_id) == 0) {
			return missing_esnap;
		}
	}
	return NULL;
}

static int
ut_esnap_hotplug_dev_create(void *bs_ctx, void *blob_ctx, struct spdk_blob *blob,
			    const void *esnap_id, uint32_t id_len, struct spdk_bs_dev **bs_dev)
{
	struct spdk_lvol_store *lvs = bs_ctx;
	struct spdk_lvol *lvol = blob_ctx;
	struct hotplug_lvol *hp_lvol;
	struct missing_esnap *missing_esnap;
	int rc;

	CU_ASSERT(lvs != NULL);
	CU_ASSERT(lvol != NULL);

	for (hp_lvol = g_hotplug_lvols; hp_lvol->lvol != NULL; hp_lvol++) {
		if (hp_lvol->lvol->blob == lvol->blob) {
			break;
		}
	}
	if (hp_lvol->lvol == NULL) {
		return -EINVAL;
	}

	if (!hp_lvol->created) {
		hp_lvol->created = true;
		rc = spdk_lvs_esnap_missing_add(lvs, lvol, hp_lvol->esnap_id, hp_lvol->id_len);
		CU_ASSERT(rc == 0);
		*bs_dev = NULL;
		return 0;
	}

	hp_lvol->hp_count++;

	if (hp_lvol->hotplug_retval != 0) {
		return hp_lvol->hotplug_retval;
	}

	missing_esnap = get_missing_esnap(g_missing_esnap, esnap_id);
	if (missing_esnap == NULL) {
		return -ENODEV;
	}

	if (hp_lvol->register_missing) {
		rc = spdk_lvs_esnap_missing_add(hp_lvol->lvol->lvol_store, hp_lvol->lvol,
						hp_lvol->esnap_id, hp_lvol->id_len);
		CU_ASSERT(rc == 0);
		*bs_dev = NULL;
		return 0;
	}

	*bs_dev = missing_esnap->esnap_dev;
	return 0;
}

/*
 * Creates an lvolstore with the specified esnap clone lvols. They are all initially missing their
 * external snapshots, similar to what would happen if an lvolstore's device is examined before the
 * devices that act as external snapshots. After the lvols are loaded, the blobstore is notified of
 * each missing esnap (degraded_set).
 *
 * @param hotplug_lvols An array of esnap clone lvols to create. The array is terminated by zeroed
 * element.
 * @parm degraded_lvol_sets_tree An array of external snapshots that will be hotplugged. The array is
 * terminated by a zeroed element.
 * @desc Unused, but is very helpful when displaying stack traces in a debugger.
 */
static bool
lvol_esnap_hotplug_scenario(struct hotplug_lvol *hotplug_lvols,
			    struct missing_esnap *degraded_lvol_sets_tree,
			    char *desc)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvs_opts opts;
	struct spdk_lvol_store *lvs;
	struct spdk_lvs_degraded_lvol_set *degraded_set;
	struct hotplug_lvol *hp_lvol;
	struct missing_esnap *m_esnap;
	int count;
	int rc;
	uint32_t num_failures = CU_get_number_of_failures();

	g_hotplug_lvols = hotplug_lvols;
	g_missing_esnap = degraded_lvol_sets_tree;

	/* Create the lvstore */
	init_dev(&dev);
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs = g_lvol_store;
	lvs->esnap_bs_dev_create = ut_esnap_hotplug_dev_create;

	/* Create the lvols */
	for (hp_lvol = hotplug_lvols; hp_lvol->lvol_name != NULL; hp_lvol++) {
		if (hp_lvol->id_len == 0) {
			hp_lvol->id_len = strlen(hp_lvol->esnap_id) + 1;
		}

		g_lvserrno = 0xbad;
		rc = spdk_lvol_create_esnap_clone(hp_lvol->esnap_id, hp_lvol->id_len,
						  opts.cluster_sz, lvs, hp_lvol->lvol_name,
						  lvol_op_with_handle_complete, NULL);
		CU_ASSERT(rc == 0);
		poll_threads();
		CU_ASSERT(g_lvserrno == 0);
		CU_ASSERT(g_lvol != NULL);
		if (g_lvol == NULL) {
			break;
		}
		hp_lvol->lvol = g_lvol;
		/* This is normally triggered by the blobstore in blob_load_esnap(), but that part
		 * of blobstore is not mocked by lvol_ut. Later commits will further exercise
		 * hotplug with a functional blobstore. See test/lvol/esnap/esnap.c and
		 * test/lvol/external_snapshot.sh in later commits.
		 */
		rc = ut_esnap_hotplug_dev_create(lvs, hp_lvol->lvol, hp_lvol->lvol->blob,
						 hp_lvol->esnap_id, hp_lvol->id_len,
						 &hp_lvol->lvol->blob->back_bs_dev);
		CU_ASSERT(rc == 0);
	}

	/* Verify lvol count in lvs->degraded_lvol_sets_tree tree. */
	for (m_esnap = degraded_lvol_sets_tree; m_esnap->esnap_id != NULL; m_esnap++) {
		count = missing_get_lvol_count(lvs, m_esnap->esnap_id);
		CU_ASSERT(m_esnap->expect_missing_lvol_count_after_create == count);
	}

	/* Verify lvs->degraded_lvol_sets_tree tree has nothing extra */
	RB_FOREACH(degraded_set, degraded_lvol_sets_tree, &lvs->degraded_lvol_sets_tree) {
		m_esnap = get_missing_esnap(degraded_lvol_sets_tree, degraded_set->esnap_id);
		CU_ASSERT(m_esnap != NULL);
		if (m_esnap != NULL) {
			count = missing_get_lvol_count(lvs, m_esnap->esnap_id);
			CU_ASSERT(m_esnap->expect_missing_lvol_count_after_create == count);
		}
	}

	/* Perform hotplug */
	for (m_esnap = degraded_lvol_sets_tree; m_esnap->esnap_id != NULL; m_esnap++) {
		spdk_lvs_notify_hotplug(m_esnap->esnap_id, strlen(m_esnap->esnap_id) + 1,
					lvol_op_with_handle_complete, NULL);
	}

	/* Verify lvol->degraded_set and back_bs_dev */
	for (hp_lvol = hotplug_lvols; hp_lvol->lvol != NULL; hp_lvol++) {
		if (hp_lvol->register_missing || hp_lvol->hotplug_retval != 0) {
			CU_ASSERT(hp_lvol->lvol->degraded_set != NULL);
			CU_ASSERT(hp_lvol->lvol->blob->back_bs_dev == NULL);
		} else {
			CU_ASSERT(hp_lvol->lvol->degraded_set == NULL);
			m_esnap = get_missing_esnap(degraded_lvol_sets_tree, hp_lvol->esnap_id);
			CU_ASSERT(m_esnap != NULL);
			if (m_esnap != NULL) {
				CU_ASSERT(hp_lvol->lvol->blob->back_bs_dev == m_esnap->esnap_dev);
			}
		}
	}

	/* Verify hotplug count on lvols */
	for (hp_lvol = hotplug_lvols; hp_lvol->lvol != NULL; hp_lvol++) {
		CU_ASSERT(hp_lvol->hp_count == 1);
	}

	/* Verify lvol count in lvs->degraded_lvol_sets_tree tree. */
	for (m_esnap = degraded_lvol_sets_tree; m_esnap->esnap_id != NULL; m_esnap++) {
		count = missing_get_lvol_count(lvs, m_esnap->esnap_id);
		CU_ASSERT(m_esnap->expect_missing_lvol_count_after_hotplug == count);
	}

	/* Verify lvs->degraded_lvol_sets_tree tree has nothing extra */
	RB_FOREACH(degraded_set, degraded_lvol_sets_tree, &lvs->degraded_lvol_sets_tree) {
		m_esnap = get_missing_esnap(degraded_lvol_sets_tree, degraded_set->esnap_id);
		CU_ASSERT(m_esnap != NULL);
		if (m_esnap != NULL) {
			count = missing_get_lvol_count(lvs, m_esnap->esnap_id);
			CU_ASSERT(m_esnap->expect_missing_lvol_count_after_hotplug == count);
		}
	}

	/* Clean up */
	for (hp_lvol = hotplug_lvols; hp_lvol->lvol != NULL; hp_lvol++) {
		g_lvserrno = 0xbad;
		spdk_lvol_close(hp_lvol->lvol, op_complete, NULL);
		CU_ASSERT(g_lvserrno == 0);
		g_lvserrno = 0xbad;
		spdk_lvol_destroy(hp_lvol->lvol, op_complete, NULL);
		CU_ASSERT(g_lvserrno == 0);
	}
	g_lvserrno = 0xabad;
	rc = spdk_lvs_destroy(g_lvol_store, op_complete, NULL);
	poll_threads();
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol = NULL;
	g_lvol_store = NULL;

	return num_failures == CU_get_number_of_failures();
}

static void
lvol_esnap_hotplug(void)
{
	struct spdk_bs_dev bs_dev = { 0 };
	struct spdk_bs_dev bs_dev2 = { 0 };
	uint64_t i;
	bool ok;
#define HOTPLUG_LVOL(_lvol_name, _esnap_id, _hotplug_retval, _register_missing) { \
	.lvol_name = _lvol_name, \
	.esnap_id = _esnap_id, \
	.hotplug_retval = _hotplug_retval, \
	.register_missing = _register_missing, \
}
#define MISSING_ESNAP(_esnap_id, _esnap_dev, _after_create, _after_hotplug) { \
	.esnap_id = _esnap_id, \
	.esnap_dev = _esnap_dev, \
	.expect_missing_lvol_count_after_create = _after_create, \
	.expect_missing_lvol_count_after_hotplug = _after_hotplug, \
}
	struct {
		char *desc;
		struct hotplug_lvol h[4];
		struct missing_esnap m[3];
	} scenario[] = {
		{
			"one missing, happy path",
			{ HOTPLUG_LVOL("lvol1", "esnap1", 0, false) },
			{ MISSING_ESNAP("esnap1", &bs_dev, 1, 0) }
		},
		{
			"one missing, cb registers degraded_set",
			{ HOTPLUG_LVOL("lvol1", "esnap1", 0, true) },
			{ MISSING_ESNAP("esnap1", &bs_dev, 1, 1) }
		},
		{
			"one missing, cb returns -ENOMEM",
			{ HOTPLUG_LVOL("lvol1", "esnap1", -ENOMEM, true) },
			{ MISSING_ESNAP("esnap1", &bs_dev, 1, 1) }
		},
		{
			"two missing with same esnap, happy path",
			{
				HOTPLUG_LVOL("lvol1", "esnap1", 0, false),
				HOTPLUG_LVOL("lvol2", "esnap1", 0, false)
			},
			{ MISSING_ESNAP("esnap1", &bs_dev, 2, 0) }
		},
		{
			"two missing with same esnap, first -ENOMEM",
			{
				HOTPLUG_LVOL("lvol1", "esnap1", -ENOMEM, false),
				HOTPLUG_LVOL("lvol2", "esnap1", 0, false)
			},
			{ MISSING_ESNAP("esnap1", &bs_dev, 2, 1) }
		},
		{
			"two missing with same esnap, second -ENOMEM",
			{
				HOTPLUG_LVOL("lvol1", "esnap1", 0, false),
				HOTPLUG_LVOL("lvol2", "esnap1", -ENOMEM, false)
			},
			{ MISSING_ESNAP("esnap1", &bs_dev, 2, 1) }
		},
		{
			"two missing with different esnaps, happy path",
			{
				HOTPLUG_LVOL("lvol1", "esnap1", 0, false),
				HOTPLUG_LVOL("lvol2", "esnap2", 0, false)
			},
			{
				MISSING_ESNAP("esnap1", &bs_dev, 1, 0),
				MISSING_ESNAP("esnap2", &bs_dev2, 1, 0)
			}
		},
		{
			"two missing with different esnaps, first still missing",
			{
				HOTPLUG_LVOL("lvol1", "esnap1", 0, true),
				HOTPLUG_LVOL("lvol2", "esnap2", 0, false)
			},
			{
				MISSING_ESNAP("esnap1", &bs_dev, 1, 1),
				MISSING_ESNAP("esnap2", &bs_dev2, 1, 0)
			}
		},
		{
			"three missing with same esnap, happy path",
			{
				HOTPLUG_LVOL("lvol1", "esnap1", 0, false),
				HOTPLUG_LVOL("lvol2", "esnap1", 0, false),
				HOTPLUG_LVOL("lvol3", "esnap1", 0, false)
			},
			{ MISSING_ESNAP("esnap1", &bs_dev, 3, 0) }
		},
		{
			"three missing with same esnap, first still missing",
			{
				HOTPLUG_LVOL("lvol1", "esnap1", 0, true),
				HOTPLUG_LVOL("lvol2", "esnap1", 0, false),
				HOTPLUG_LVOL("lvol3", "esnap1", 0, false)
			},
			{ MISSING_ESNAP("esnap1", &bs_dev, 3, 1) }
		},
		{
			"three missing with same esnap, first two still missing",
			{
				HOTPLUG_LVOL("lvol1", "esnap1", 0, true),
				HOTPLUG_LVOL("lvol2", "esnap1", 0, true),
				HOTPLUG_LVOL("lvol3", "esnap1", 0, false)
			},
			{ MISSING_ESNAP("esnap1", &bs_dev, 3, 2) }
		},
		{
			"three missing with same esnap, middle still missing",
			{
				HOTPLUG_LVOL("lvol1", "esnap1", 0, false),
				HOTPLUG_LVOL("lvol2", "esnap1", 0, true),
				HOTPLUG_LVOL("lvol3", "esnap1", 0, false)
			},
			{ MISSING_ESNAP("esnap1", &bs_dev, 3, 1) }
		},
		{
			"three missing with same esnap, last still missing",
			{
				HOTPLUG_LVOL("lvol1", "esnap1", 0, false),
				HOTPLUG_LVOL("lvol2", "esnap1", 0, false),
				HOTPLUG_LVOL("lvol3", "esnap1", 0, true)
			},
			{ MISSING_ESNAP("esnap1", &bs_dev, 3, 1) }
		},
	};
#undef HOTPLUG_LVOL
#undef MISSING_ESNAP

	printf("\n");
	for (i = 0; i < SPDK_COUNTOF(scenario); i++) {
		ok = lvol_esnap_hotplug_scenario(scenario[i].h, scenario[i].m, scenario[i].desc);
		/* Add markers in the output to help correlate failures to scenarios. */
		CU_ASSERT(ok);
		printf("\t%s scenario %" PRIu64 ": %s - %s\n", __func__, i,
		       ok ? "PASS" : "FAIL", scenario[i].desc);
	}
}

static void
lvol_get_by(void)
{
	struct lvol_ut_bs_dev dev1, dev2;
	struct spdk_lvol_store *lvs1, *lvs2;
	struct spdk_lvol *lvol1, *lvol2, *lvol3;
	struct spdk_lvs_opts opts;
	int rc = 0;
	struct spdk_uuid uuid;

	init_dev(&dev1);

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev1.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs1 = g_lvol_store;

	/* Create lvol name "lvol" */
	spdk_lvol_create(lvs1, "lvol", 10, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol1 = g_lvol;

	/* Should be able to look up lvol1 by its name and UUID */
	CU_ASSERT(spdk_lvol_get_by_names("lvs", "lvol") == lvol1);
	/* Be sure a pointer comparison isn't used. */
	memcpy(&uuid, &lvol1->uuid, sizeof(uuid));
	CU_ASSERT(spdk_lvol_get_by_uuid(&uuid) == lvol1);

	/* Shorter and longer values for lvol_name must not match. */
	CU_ASSERT(spdk_lvol_get_by_names("lvs", "lvoll") == NULL);
	CU_ASSERT(spdk_lvol_get_by_names("lvs", "lvo") == NULL);

	/* Shorter and longer values for lvs_name must not match. */
	CU_ASSERT(spdk_lvol_get_by_names("lvss", "lvol") == NULL);
	CU_ASSERT(spdk_lvol_get_by_names("lv", "lvol") == NULL);

	/* Create lvol name "lvol2" */
	spdk_lvol_create(lvs1, "lvol2", 10, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol2 = g_lvol;

	/* When there are multiple lvols, the right one is found */
	CU_ASSERT(spdk_lvol_get_by_names("lvs", "lvol") == lvol1);
	CU_ASSERT(spdk_lvol_get_by_names("lvs", "lvol2") == lvol2);

	/* Create a second lvolstore */
	init_dev(&dev2);
	snprintf(opts.name, sizeof(opts.name), "lvs2");
	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev2.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs2 = g_lvol_store;

	/* Lookups that worked with one lvstore still work */
	memcpy(&uuid, &lvol1->uuid, sizeof(uuid));
	CU_ASSERT(spdk_lvol_get_by_uuid(&uuid) == lvol1);
	CU_ASSERT(spdk_lvol_get_by_names("lvs", "lvol") == lvol1);
	CU_ASSERT(spdk_lvol_get_by_names("lvs", "lvol2") == lvol2);

	/* Add an lvol name "lvol" in the second lvstore */
	spdk_lvol_create(lvs2, "lvol", 10, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol3 = g_lvol;

	/* Lookups by name find the lvols in the right lvstores */
	CU_ASSERT(spdk_lvol_get_by_names("lvs", "lvol") == lvol1);
	CU_ASSERT(spdk_lvol_get_by_names("lvs", "lvol2") == lvol2);
	CU_ASSERT(spdk_lvol_get_by_names("lvs2", "lvol") == lvol3);

	/* Clean up */
	g_lvserrno = -1;
	spdk_lvol_close(lvol1, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	spdk_lvol_close(lvol2, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	spdk_lvol_close(lvol3, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(lvs1, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(lvs2, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);

	g_lvol_store = NULL;
	g_lvol = NULL;

	free_dev(&dev1);
	free_dev(&dev2);
}

static void
lvol_shallow_copy(void)
{
	struct lvol_ut_bs_dev bs_dev;
	struct spdk_lvs_opts opts;
	struct spdk_bs_dev ext_dev;
	int rc = 0;

	init_dev(&bs_dev);

	ext_dev.blocklen = DEV_BUFFER_BLOCKLEN;
	ext_dev.blockcnt = BS_CLUSTER_SIZE / DEV_BUFFER_BLOCKLEN;

	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&bs_dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	spdk_lvol_create(g_lvol_store, "lvol", BS_CLUSTER_SIZE, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	/* Successful shallow copy */
	g_blob_read_only = true;
	rc = spdk_lvol_shallow_copy(g_lvol, &ext_dev, NULL, NULL, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);

	/* Shallow copy with null lvol */
	rc = spdk_lvol_shallow_copy(NULL, &ext_dev, NULL, NULL, op_complete, NULL);
	CU_ASSERT(rc == -EINVAL);

	/* Shallow copy with null ext_dev */
	rc = spdk_lvol_shallow_copy(g_lvol, NULL, NULL, NULL, op_complete, NULL);
	CU_ASSERT(rc == -EINVAL);

	spdk_lvol_close(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(g_lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;

	free_dev(&bs_dev);

	/* Make sure that all references to the io_channel was closed after
	 * shallow copy call
	 */
	CU_ASSERT(g_io_channel == NULL);
}

static void
lvol_set_parent(void)
{
	struct lvol_ut_bs_dev bs1_dev;
	struct spdk_lvol_store *lvol_store1;
	struct spdk_lvol *lvol1, *lvol2, *snapshot1;
	struct spdk_lvs_opts opts;
	uint64_t cluster_sz = BS_CLUSTER_SIZE;
	int rc = 0;

	init_dev(&bs1_dev);

	/* Create lvol store 1 */
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs1");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&bs1_dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	lvol_store1 = g_lvol_store;

	/* Create lvol1 */
	spdk_lvol_create(lvol_store1, "lvol1", cluster_sz, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	lvol1 = g_lvol;

	/* Create lvol2 with same size of lvol1 */
	spdk_lvol_create(lvol_store1, "lvol2", cluster_sz, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	lvol2 = g_lvol;

	/* Create a snapshot of lvol2 */
	spdk_lvol_create_snapshot(lvol2, "snap1", lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT_STRING_EQUAL(g_lvol->name, "snap1");

	snapshot1 = g_lvol;

	/* Set parent with a NULL lvol */
	g_lvserrno = 0;
	spdk_lvol_set_parent(NULL, snapshot1, op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EINVAL);

	/* Set parent with a NULL parent snapshot */
	g_lvserrno = 0;
	spdk_lvol_set_parent(lvol1, NULL, op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EINVAL);

	/* Set parent successful */
	g_blob_is_snapshot = true;
	g_lvserrno = -1;
	spdk_lvol_set_parent(lvol1, snapshot1, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	/* Clean up */
	spdk_lvol_close(lvol1, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(lvol1, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	spdk_lvol_close(lvol2, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(lvol2, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	spdk_lvol_close(snapshot1, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(snapshot1, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_destroy(lvol_store1, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	lvol_store1 = NULL;
}

static void
lvol_set_external_parent(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol *lvol;
	struct spdk_lvs_opts opts;
	uint64_t cluster_sz;
	int rc;

	g_spdk_blob_get_esnap_id = (void *)uuid;
	g_spdk_blob_get_esnap_id_len = SPDK_UUID_STRING_LEN;
	init_dev(&dev);

	/* Create lvol store */
	spdk_lvs_opts_init(&opts);
	cluster_sz = opts.cluster_sz;
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev.bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);

	/* Create lvol */
	spdk_lvol_create(g_lvol_store, "lvol", cluster_sz, false, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	lvol = g_lvol;

	/* Set external parent with NULL lvol */
	spdk_lvol_set_external_parent(NULL, uuid, SPDK_UUID_STRING_LEN, op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_lvserrno == -EINVAL);

	/* Set external parent with NULL esnap id */
	spdk_lvol_set_external_parent(lvol, NULL, SPDK_UUID_STRING_LEN, op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_lvserrno == -EINVAL);

	/* Set external parent with equal lvol and esnap */
	spdk_lvol_set_external_parent(lvol, lvol->uuid_str, SPDK_UUID_STRING_LEN, op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_lvserrno == -EINVAL);

	/* Set external parent successful */
	spdk_lvol_set_external_parent(lvol, uuid, SPDK_UUID_STRING_LEN, op_complete, NULL);
	poll_threads();
	CU_ASSERT(g_lvserrno == 0);

	/* Clean up */
	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	spdk_lvol_destroy(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_destroy(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
}

/* A store "lvs" with a thin lvol "lvol" of 10 clusters, whose blobstore hands out real channels */
static struct spdk_lvol *
ut_parent_op_setup(struct lvol_ut_bs_dev *dev)
{
	struct spdk_lvs_opts opts;
	int rc;

	init_dev(dev);
	spdk_lvs_opts_init(&opts);
	snprintf(opts.name, sizeof(opts.name), "lvs");

	g_lvserrno = -1;
	rc = spdk_lvs_init(&dev->bs_dev, &opts, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	ut_bs_real_channels_start(g_lvol_store->blobstore);

	g_lvserrno = -1;
	spdk_lvol_create(g_lvol_store, "lvol", 10 * BS_CLUSTER_SIZE, true, LVOL_CLEAR_WITH_DEFAULT,
			 lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	memset(&g_hydrate_op, 0, sizeof(g_hydrate_op));
	memset(&g_detach_op, 0, sizeof(g_detach_op));
	g_op_complete_count = 0;

	return g_lvol;
}

/* Close (if open), destroy the lvol and unload the store */
static void
ut_parent_op_teardown(struct lvol_ut_bs_dev *dev, struct spdk_lvol *lvol)
{
	struct spdk_blob_store *bs = g_lvol_store->blobstore;
	int rc;

	if (lvol->ref_count != 0) {
		g_lvserrno = -1;
		spdk_lvol_close(lvol, op_complete, NULL);
		CU_ASSERT(g_lvserrno == 0);
	}
	g_lvserrno = -1;
	spdk_lvol_destroy(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	g_lvserrno = -1;
	rc = spdk_lvs_unload(g_lvol_store, op_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	g_lvol_store = NULL;
	g_lvol = NULL;

	ut_bs_real_channels_stop(bs);
	free_dev(dev);
}

/* Start a hydrate; returns its result if it completed at once, else 0xbad (res->err) */
static int
ut_lvol_hydrate_start(struct spdk_lvol *lvol, uint64_t start_cluster, uint64_t num_clusters,
		      struct ut_cb_res *res)
{
	spdk_lvol_hydrate_range(lvol, start_cluster, num_clusters, op_complete, ut_cb_res_clear(res));
	return res->err;
}

/* Start a detach; returns its result if it completed at once, else 0xbad (res->err) */
static int
ut_lvol_detach_start(struct spdk_lvol *lvol, struct ut_cb_res *res)
{
	spdk_lvol_detach_external_parent(lvol, op_complete, ut_cb_res_clear(res));
	return res->err;
}

/*
 * While a hydrate or a detach of lvol is in flight (the caller holds it): another hydrate and a
 * detach are refused with -EBUSY without a blobstore call; a close of the lvol goes through; the
 * closed lvol cannot be destroyed, nor its store unloaded or destroyed (-EBUSY, nothing touched:
 * without the refusal these would free the lvol under the operation's completion). The lvol is
 * opened again at the end.
 */
static void
ut_parent_op_blocks(struct spdk_lvol *lvol)
{
	struct spdk_lvol_store *lvs = lvol->lvol_store;
	struct ut_cb_res res;
	int hydrate_calls = g_hydrate_op.calls;
	int detach_calls = g_detach_op.calls;
	int rc;

	CU_ASSERT(ut_lvol_hydrate_start(lvol, 0, 1, &res) == -EBUSY);
	CU_ASSERT(ut_lvol_detach_start(lvol, &res) == -EBUSY);
	CU_ASSERT(g_hydrate_op.calls == hydrate_calls);
	CU_ASSERT(g_detach_op.calls == detach_calls);

	spdk_lvol_close(lvol, op_complete, ut_cb_res_clear(&res));
	CU_ASSERT(res.err == 0);
	CU_ASSERT(lvol->ref_count == 0 && lvol->blob == NULL);

	spdk_lvol_destroy(lvol, op_complete, ut_cb_res_clear(&res));
	CU_ASSERT(res.err == -EBUSY);
	CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol);

	ut_bs_unload_rc_reset();
	rc = spdk_lvs_unload(lvs, op_complete, ut_cb_res_clear(&res));
	CU_ASSERT(rc == -EBUSY && res.err == -EBUSY);
	CU_ASSERT(g_bs_unload_count == 0);

	g_bs_destroy_count = 0;
	rc = spdk_lvs_destroy(lvs, op_complete, ut_cb_res_clear(&res));
	CU_ASSERT(rc == -EBUSY && res.err == -EBUSY);
	CU_ASSERT(g_bs_destroy_count == 0);
	CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol);

	g_lvserrno = -1;
	spdk_lvol_open(lvol, lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(lvol->ref_count == 1 && lvol->blob != NULL);
}

/*
 * spdk_lvol_hydrate_range() refuses with -ENODEV no lvol, a closed lvol and a degraded one, and
 * with -EBUSY an lvol being closed or deleted (action_in_progress), without a blobstore call or
 * a channel. Otherwise it hands the lvol's blob id and the range to spdk_bs_blob_hydrate_range(),
 * with a channel of the blobstore, and holds the lvol meanwhile (ut_parent_op_blocks()). At the
 * completion the channel goes back through spdk_put_io_channel(), not spdk_bs_free_io_channel()
 * (which would drop the esnap channels of other clones on the thread), the result reaches the
 * caller once, and the lvol is free again. The blobstore's errors come through; a failed channel
 * allocation answers -ENOMEM and holds nothing.
 */
static void
lvol_hydrate_range(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol *lvol;
	struct spdk_blob_store *bs;
	struct ut_cb_res res;
	int completions;

	lvol = ut_parent_op_setup(&dev);
	bs = lvol->lvol_store->blobstore;

	/* Refusals before the blobstore */
	CU_ASSERT(ut_lvol_hydrate_start(NULL, 0, 1, &res) == -ENODEV);
	MOCK_SET(spdk_blob_is_degraded, true);
	CU_ASSERT(ut_lvol_hydrate_start(lvol, 0, 1, &res) == -ENODEV);
	MOCK_SET(spdk_blob_is_degraded, false);
	lvol->action_in_progress = true;
	CU_ASSERT(ut_lvol_hydrate_start(lvol, 0, 1, &res) == -EBUSY);
	lvol->action_in_progress = false;
	g_lvserrno = -1;
	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(ut_lvol_hydrate_start(lvol, 0, 1, &res) == -ENODEV);
	g_lvserrno = -1;
	spdk_lvol_open(lvol, lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	g_bs_alloc_io_channel_fail = true;
	CU_ASSERT(ut_lvol_hydrate_start(lvol, 0, 1, &res) == -ENOMEM);
	g_bs_alloc_io_channel_fail = false;
	CU_ASSERT(g_hydrate_op.calls == 0);
	CU_ASSERT(g_bs_real_channels_open == 0);
	CU_ASSERT(!lvol->parent_op_in_progress);

	/* A hydrate in flight: the blob, the range, a real channel of the blobstore */
	CU_ASSERT(ut_lvol_hydrate_start(lvol, 3, 5, &res) == 0xbad);
	CU_ASSERT(g_hydrate_op.calls == 1);
	CU_ASSERT(g_hydrate_op.bs == bs);
	CU_ASSERT(g_hydrate_op.blobid == lvol->blob_id);
	CU_ASSERT(g_hydrate_op.start_cluster == 3 && g_hydrate_op.num_clusters == 5);
	SPDK_CU_ASSERT_FATAL(g_hydrate_op.channel != NULL);
	CU_ASSERT(g_hydrate_op.channel != g_io_channel);
	CU_ASSERT(g_bs_real_channels_open == 1);

	ut_parent_op_blocks(lvol);
	CU_ASSERT(res.err == 0xbad);

	/* It completes: one callback, the channel put back, the lvol free again */
	completions = g_op_complete_count;
	ut_held_blob_op_complete(&g_hydrate_op, 0);
	CU_ASSERT(res.err == 0 && g_op_complete_count == completions + 1);
	poll_threads();
	CU_ASSERT(g_bs_real_channels_open == 0);
	CU_ASSERT(g_bs_free_real_channel_count == 0);
	CU_ASSERT(!lvol->parent_op_in_progress);

	/* The blobstore's error comes through, and the next hydrate starts */
	CU_ASSERT(ut_lvol_hydrate_start(lvol, 0, 10, &res) == 0xbad);
	CU_ASSERT(g_hydrate_op.calls == 2);
	ut_held_blob_op_complete(&g_hydrate_op, -ENOSPC);
	CU_ASSERT(res.err == -ENOSPC);
	poll_threads();
	CU_ASSERT(g_bs_real_channels_open == 0);
	CU_ASSERT(g_bs_free_real_channel_count == 0);
	CU_ASSERT(ut_lvol_hydrate_start(lvol, 9, 1, &res) == 0xbad);
	CU_ASSERT(g_hydrate_op.calls == 3);
	CU_ASSERT(g_hydrate_op.start_cluster == 9 && g_hydrate_op.num_clusters == 1);
	ut_held_blob_op_complete(&g_hydrate_op, 0);
	CU_ASSERT(res.err == 0);
	CU_ASSERT(g_detach_op.calls == 0);

	/* Free again: the lvol can be destroyed and its store unloaded */
	ut_parent_op_teardown(&dev, lvol);
	CU_ASSERT(g_bs_free_real_channel_count == 0);
	MOCK_CLEAR(spdk_blob_is_degraded);
}

/*
 * spdk_lvol_detach_external_parent(): the refusals of a hydrate (-ENODEV, -EBUSY, no blobstore
 * call); otherwise the lvol's blob id goes to spdk_bs_blob_detach_external_parent(), with no
 * channel taken, and the lvol is held until it completes (ut_parent_op_blocks()), also against a
 * hydrate. The result reaches the caller once: an -EIO (metadata write failed), then the 0 of the
 * retry. A detach also refuses while a hydrate is in flight.
 */
static void
lvol_detach_external_parent(void)
{
	struct lvol_ut_bs_dev dev;
	struct spdk_lvol *lvol;
	struct spdk_blob_store *bs;
	struct ut_cb_res res, hres;
	int completions;

	lvol = ut_parent_op_setup(&dev);
	bs = lvol->lvol_store->blobstore;

	/* Refusals before the blobstore */
	CU_ASSERT(ut_lvol_detach_start(NULL, &res) == -ENODEV);
	MOCK_SET(spdk_blob_is_degraded, true);
	CU_ASSERT(ut_lvol_detach_start(lvol, &res) == -ENODEV);
	MOCK_SET(spdk_blob_is_degraded, false);
	lvol->action_in_progress = true;
	CU_ASSERT(ut_lvol_detach_start(lvol, &res) == -EBUSY);
	lvol->action_in_progress = false;
	g_lvserrno = -1;
	spdk_lvol_close(lvol, op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(ut_lvol_detach_start(lvol, &res) == -ENODEV);
	g_lvserrno = -1;
	spdk_lvol_open(lvol, lvol_op_with_handle_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_detach_op.calls == 0);

	/* Refused while a hydrate is in flight */
	CU_ASSERT(ut_lvol_hydrate_start(lvol, 0, 10, &hres) == 0xbad);
	CU_ASSERT(ut_lvol_detach_start(lvol, &res) == -EBUSY);
	CU_ASSERT(g_detach_op.calls == 0);
	ut_held_blob_op_complete(&g_hydrate_op, 0);
	CU_ASSERT(hres.err == 0);
	poll_threads();
	CU_ASSERT(g_bs_real_channels_open == 0);

	/* A detach in flight: the blob, no channel */
	CU_ASSERT(ut_lvol_detach_start(lvol, &res) == 0xbad);
	CU_ASSERT(g_detach_op.calls == 1);
	CU_ASSERT(g_detach_op.bs == bs);
	CU_ASSERT(g_detach_op.blobid == lvol->blob_id);
	CU_ASSERT(g_bs_real_channels_open == 0);

	ut_parent_op_blocks(lvol);
	CU_ASSERT(res.err == 0xbad);

	/* The metadata write failed: -EIO, once; the lvol is free again */
	completions = g_op_complete_count;
	ut_held_blob_op_complete(&g_detach_op, -EIO);
	CU_ASSERT(res.err == -EIO && g_op_complete_count == completions + 1);
	CU_ASSERT(!lvol->parent_op_in_progress);

	/* The retry */
	CU_ASSERT(ut_lvol_detach_start(lvol, &res) == 0xbad);
	CU_ASSERT(g_detach_op.calls == 2);
	CU_ASSERT(g_detach_op.blobid == lvol->blob_id);
	completions = g_op_complete_count;
	ut_held_blob_op_complete(&g_detach_op, 0);
	CU_ASSERT(res.err == 0 && g_op_complete_count == completions + 1);
	CU_ASSERT(g_hydrate_op.calls == 1);

	ut_parent_op_teardown(&dev, lvol);
	CU_ASSERT(g_bs_free_real_channel_count == 0);
	MOCK_CLEAR(spdk_blob_is_degraded);
}

int
main(int argc, char **argv)
{
	CU_pSuite	suite = NULL;
	unsigned int	num_failures;

	CU_initialize_registry();

	suite = CU_add_suite("lvol", NULL, NULL);

	CU_ADD_TEST(suite, lvs_init_unload_success);
	CU_ADD_TEST(suite, lvs_init_destroy_success);
	CU_ADD_TEST(suite, lvs_init_opts_success);
	CU_ADD_TEST(suite, lvs_init_short_opts);
	CU_ADD_TEST(suite, lvs_init_zero_on_alloc);
	CU_ADD_TEST(suite, lvs_init_max_growable_size);
	CU_ADD_TEST(suite, lvs_init_md_pages_64bit);
	CU_ADD_TEST(suite, lvs_init_md_size);
	CU_ADD_TEST(suite, lvs_load_zero_on_alloc);
	CU_ADD_TEST(suite, lvs_load_force_recover);
	CU_ADD_TEST(suite, lvs_unload_lvs_is_null_fail);
	CU_ADD_TEST(suite, lvs_unload_enomem);
	CU_ADD_TEST(suite, lvs_unload_bs_result);
	CU_ADD_TEST(suite, lvs_unload_bs_error_abandons);
	CU_ADD_TEST(suite, lvs_unload_bs_busy_retry);
	CU_ADD_TEST(suite, lvs_unload_lvol_busy);
	CU_ADD_TEST(suite, lvs_destroy_refused);
	CU_ADD_TEST(suite, lvs_destroy_bs_error_releases);
	CU_ADD_TEST(suite, lvs_super_blob_close_enomem);
	CU_ADD_TEST(suite, lvs_names);
	CU_ADD_TEST(suite, lvol_create_destroy_success);
	CU_ADD_TEST(suite, lvol_create_fail);
	CU_ADD_TEST(suite, lvol_destroy_fail);
	CU_ADD_TEST(suite, lvol_close);
	CU_ADD_TEST(suite, lvol_close_enomem);
	CU_ADD_TEST(suite, lvol_close_error_then_unload);
	CU_ADD_TEST(suite, lvol_resize);
	CU_ADD_TEST(suite, lvol_set_read_only);
	CU_ADD_TEST(suite, test_lvs_load);
	CU_ADD_TEST(suite, lvs_load_failure_abandons);
	CU_ADD_TEST(suite, lvs_load_create_cut_short);
	CU_ADD_TEST(suite, lvs_set_abandoned);
	CU_ADD_TEST(suite, lvols_load);
	CU_ADD_TEST(suite, lvol_open);
	CU_ADD_TEST(suite, lvol_snapshot);
	CU_ADD_TEST(suite, lvol_snapshot_fail);
	CU_ADD_TEST(suite, lvol_clone);
	CU_ADD_TEST(suite, lvol_clone_fail);
	CU_ADD_TEST(suite, lvol_iter_clones);
	CU_ADD_TEST(suite, lvol_refcnt);
	CU_ADD_TEST(suite, lvol_names);
	CU_ADD_TEST(suite, lvol_create_thin_provisioned);
	CU_ADD_TEST(suite, lvol_rename);
	CU_ADD_TEST(suite, lvs_rename);
	CU_ADD_TEST(suite, lvol_inflate);
	CU_ADD_TEST(suite, lvol_decouple_parent);
	CU_ADD_TEST(suite, lvol_get_xattr);
	CU_ADD_TEST(suite, lvol_esnap_reload);
	CU_ADD_TEST(suite, lvol_esnap_create_bad_args);
	CU_ADD_TEST(suite, lvol_esnap_create_delete);
	CU_ADD_TEST(suite, lvol_esnap_load_esnaps);
	CU_ADD_TEST(suite, lvol_esnap_missing);
	CU_ADD_TEST(suite, lvol_esnap_hotplug);
	CU_ADD_TEST(suite, lvol_get_by);
	CU_ADD_TEST(suite, lvol_shallow_copy);
	CU_ADD_TEST(suite, lvol_set_parent);
	CU_ADD_TEST(suite, lvol_set_external_parent);
	CU_ADD_TEST(suite, lvol_hydrate_range);
	CU_ADD_TEST(suite, lvol_detach_external_parent);

	allocate_threads(1);
	set_thread(0);

	num_failures = spdk_ut_run_tests(argc, argv, NULL);
	CU_cleanup_registry();

	free_threads();

	return num_failures;
}
