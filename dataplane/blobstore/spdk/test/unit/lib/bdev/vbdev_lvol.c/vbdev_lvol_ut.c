/*   SPDX-License-Identifier: BSD-3-Clause
 *   Copyright (C) 2017 Intel Corporation.
 *   All rights reserved.
 *   Copyright (c) 2022-2023 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 */

#include "spdk_internal/cunit.h"
#include "spdk/string.h"

#include "common/lib/ut_multithread.c"
#include "bdev/lvol/vbdev_lvol.c"

#include "unit/lib/json_mock.c"

#define SPDK_BS_PAGE_SIZE 0x1000

int g_lvolerrno;
int g_lvserrno;
int g_cluster_size;
int g_num_clusters = 0;
int g_registered_bdevs;
int g_num_lvols = 0;
int g_lvol_open_enomem = -1;
struct spdk_lvol_store *g_lvs = NULL;
struct spdk_lvol *g_lvol = NULL;
struct lvol_store_bdev *g_lvs_bdev = NULL;
struct spdk_bdev_io *g_io = NULL;
struct spdk_io_channel *g_ch = NULL;

#define DEFAULT_BDEV_NAME "bdev"
#define DEFAULT_BDEV_UUID "a27fd8fe-d4b9-431e-a044-271016228ce4"
static struct spdk_bdev g_bdev = {};
static struct spdk_lvol_store *g_lvol_store = NULL;
bool lvol_store_initialize_fail = false;
bool lvol_store_initialize_cb_fail = false;
bool lvol_already_opened = false;
bool g_examine_done = false;
bool g_bdev_alias_already_exists = false;
bool g_lvs_with_name_already_exists = false;
bool g_ext_api_called;
/* Status that the blob IO stubs used by the lvol bdev's IO path (readv_ext, writev_ext, unmap,
 * write_zeroes) complete with. */
int g_blob_io_rc;
bool g_bdev_is_missing = false;
/* zero_on_alloc of the last spdk_lvs_init() and spdk_lvs_load_ext() */
bool g_lvs_init_zero_on_alloc;
/* max_growable_size of the last spdk_lvs_init() */
uint64_t g_lvs_init_max_growable_size;
/* md_size and num_md_pages_per_cluster_ratio of the last spdk_lvs_init() */
uint64_t g_lvs_init_md_size;
uint32_t g_lvs_init_ratio;
bool g_lvs_load_zero_on_alloc;
/* force_recover of the last spdk_lvs_load_ext() */
bool g_lvs_load_force_recover;
/* bdev_auto_examine that spdk_bdev_get_opts() reports */
bool g_bdev_auto_examine;
/* When set, spdk_lvs_init() and spdk_lvs_load_ext() keep their completion for the test to
 * call, so that the create or load stays in flight. */
bool g_lvs_op_defer;
spdk_lvs_op_with_handle_complete g_lvs_op_deferred_cb;
void *g_lvs_op_deferred_arg;
struct spdk_lvol_store *g_lvs_op_deferred_lvs;

/* spdk_bdev_module_fini_start_done() calls */
int g_fini_start_done_count;

void
spdk_bdev_module_fini_start_done(void)
{
	g_fini_start_done_count++;
}

DEFINE_STUB_V(spdk_bdev_update_bs_blockcnt, (struct spdk_bs_dev *bs_dev));
DEFINE_STUB_V(spdk_lvs_grow_live, (struct spdk_lvol_store *lvs,
				   spdk_lvs_op_complete cb_fn, void *cb_arg));
DEFINE_STUB(spdk_bdev_get_memory_domains, int, (struct spdk_bdev *bdev,
		struct spdk_memory_domain **domains, int array_size), 0);
DEFINE_STUB(spdk_bdev_get_memory_domain_types, int, (struct spdk_bdev *bdev,
		enum spdk_dma_device_type *types, uint32_t array_size), 0);
DEFINE_STUB(spdk_memory_domain_get_dma_device_type, enum spdk_dma_device_type,
	    (struct spdk_memory_domain *domain), SPDK_DMA_DEVICE_TYPE_RDMA);
DEFINE_STUB(spdk_blob_is_esnap_clone, bool, (const struct spdk_blob *blob), false);
DEFINE_STUB(spdk_lvol_iter_immediate_clones, int,
	    (struct spdk_lvol *lvol, spdk_lvol_iter_cb cb_fn, void *cb_arg), -ENOTSUP);
DEFINE_STUB(spdk_lvs_esnap_missing_add, int,
	    (struct spdk_lvol_store *lvs, struct spdk_lvol *lvol, const void *esnap_id,
	     uint32_t id_len), -ENOTSUP);
DEFINE_STUB(spdk_blob_get_esnap_bs_dev, struct spdk_bs_dev *, (const struct spdk_blob *blob), NULL);
DEFINE_STUB(spdk_lvol_is_degraded, bool, (const struct spdk_lvol *lvol), false);
DEFINE_STUB(spdk_blob_get_num_allocated_clusters, uint64_t, (struct spdk_blob *blob), 0);

struct spdk_blob {
	uint64_t	id;
	char		name[32];
};

/* The external snapshot id spdk_blob_get_esnap_id() answers, with its NUL; NULL: -ENOTSUP */
static const char *g_blob_esnap_id;

int
spdk_blob_get_esnap_id(struct spdk_blob *blob, const void **id, size_t *len)
{
	if (g_blob_esnap_id == NULL) {
		return -ENOTSUP;
	}
	*id = g_blob_esnap_id;
	*len = strlen(g_blob_esnap_id) + 1;
	return 0;
}

struct spdk_blob_store {
	spdk_bs_esnap_dev_create esnap_bs_dev_create;
};

const struct spdk_bdev_aliases_list *
spdk_bdev_get_aliases(const struct spdk_bdev *bdev)
{
	return &bdev->aliases;
}

uint32_t
spdk_bdev_get_md_size(const struct spdk_bdev *bdev)
{
	return bdev->md_len;
}

const struct spdk_uuid *
spdk_bdev_get_uuid(const struct spdk_bdev *bdev)
{
	return &bdev->uuid;
}

int
spdk_bdev_alias_add(struct spdk_bdev *bdev, const char *alias)
{
	struct spdk_bdev_alias *tmp;

	CU_ASSERT(alias != NULL);
	CU_ASSERT(bdev != NULL);
	if (g_bdev_alias_already_exists) {
		return -EEXIST;
	}

	tmp = calloc(1, sizeof(*tmp));
	SPDK_CU_ASSERT_FATAL(tmp != NULL);

	tmp->alias.name = strdup(alias);
	SPDK_CU_ASSERT_FATAL(tmp->alias.name != NULL);

	TAILQ_INSERT_TAIL(&bdev->aliases, tmp, tailq);

	return 0;
}

int
spdk_bdev_alias_del(struct spdk_bdev *bdev, const char *alias)
{
	struct spdk_bdev_alias *tmp;

	CU_ASSERT(bdev != NULL);

	TAILQ_FOREACH(tmp, &bdev->aliases, tailq) {
		SPDK_CU_ASSERT_FATAL(alias != NULL);
		if (strncmp(alias, tmp->alias.name, SPDK_LVOL_NAME_MAX) == 0) {
			TAILQ_REMOVE(&bdev->aliases, tmp, tailq);
			free(tmp->alias.name);
			free(tmp);
			return 0;
		}
	}

	return -ENOENT;
}

void
spdk_bdev_alias_del_all(struct spdk_bdev *bdev)
{
	struct spdk_bdev_alias *p, *tmp;

	TAILQ_FOREACH_SAFE(p, &bdev->aliases, tailq, tmp) {
		TAILQ_REMOVE(&bdev->aliases, p, tailq);
		free(p->alias.name);
		free(p);
	}
}

/* The error of the last spdk_bdev_destruct_done(): a failed lvol close passes it on */
int g_destruct_done_rc;
/*
 * The next g_lvol_close_fail_count spdk_lvol_close() calls fail with g_lvol_close_rc. A
 * destruct error is expected only when such a close failure is injected.
 */
int g_lvol_close_rc;
int g_lvol_close_fail_count;

/* The length of the bdev's name, read as lib/bdev reads it after a failed destruct */
size_t g_destruct_done_name_len;

void
spdk_bdev_destruct_done(struct spdk_bdev *bdev, int bdeverrno)
{
	CU_ASSERT(bdeverrno == 0 || g_lvol_close_rc != 0);
	g_destruct_done_rc = bdeverrno;
	if (bdeverrno != 0) {
		/* lib/bdev logs the name of a bdev whose unregister failed (spdk_bdev_finish()) */
		g_destruct_done_name_len = strlen(bdev->name);
	}
	SPDK_CU_ASSERT_FATAL(bdev->internal.unregister_cb != NULL);
	bdev->internal.unregister_cb(bdev->internal.unregister_ctx, bdeverrno);
}

struct ut_bs_dev {
	struct spdk_bs_dev bs_dev;
	struct spdk_bdev *bdev;
};

/* spdk_bdev_create_bs_dev() calls (opens of a base), failed ones included */
int g_create_bs_dev_count;

/* g_bdev is being removed: lib/bdev refuses to open it (-ENODEV), but still finds it by name */
bool g_bdev_removing;

/* bs_dev->destroy() calls */
int g_bs_dev_destroy_count;

static void
ut_bs_dev_destroy(struct spdk_bs_dev *bs_dev)
{
	struct ut_bs_dev *ut_bs_dev = SPDK_CONTAINEROF(bs_dev, struct ut_bs_dev, bs_dev);

	g_bs_dev_destroy_count++;
	free(ut_bs_dev);
}

static struct spdk_bdev *
ut_bs_dev_get_base_bdev(struct spdk_bs_dev *bs_dev)
{
	struct ut_bs_dev *ut_bs_dev = SPDK_CONTAINEROF(bs_dev, struct ut_bs_dev, bs_dev);
	return ut_bs_dev->bdev;
}

int
spdk_bdev_create_bs_dev(const char *bdev_name, bool write,
			struct spdk_bdev_bs_dev_opts *opts, size_t opts_size,
			spdk_bdev_event_cb_t event_cb, void *event_ctx,
			struct spdk_bs_dev **bs_dev)
{
	struct spdk_bdev *bdev;
	struct ut_bs_dev *ut_bs_dev;

	g_create_bs_dev_count++;
	bdev = spdk_bdev_get_by_name(bdev_name);
	if (bdev == NULL || (bdev == &g_bdev && g_bdev_removing)) {
		return -ENODEV;
	}

	if (lvol_already_opened) {
		return -EINVAL;
	}

	ut_bs_dev = calloc(1, sizeof(*ut_bs_dev));
	SPDK_CU_ASSERT_FATAL(ut_bs_dev != NULL);

	ut_bs_dev->bs_dev.blocklen = 4096;
	SPDK_CU_ASSERT_FATAL(SPDK_BS_PAGE_SIZE % ut_bs_dev->bs_dev.blocklen == 0);
	ut_bs_dev->bs_dev.blockcnt = 128;
	ut_bs_dev->bdev = bdev;
	ut_bs_dev->bs_dev.destroy = ut_bs_dev_destroy;
	ut_bs_dev->bs_dev.get_base_bdev = ut_bs_dev_get_base_bdev;
	*bs_dev = &ut_bs_dev->bs_dev;

	g_cluster_size = SPDK_LVS_OPTS_CLUSTER_SZ;
	SPDK_CU_ASSERT_FATAL(g_cluster_size % SPDK_BS_PAGE_SIZE == 0);
	g_num_clusters = spdk_divide_round_up(ut_bs_dev->bs_dev.blockcnt, g_cluster_size);

	return 0;
}

void
spdk_lvs_grow(struct spdk_bs_dev *bs_dev, spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg)
{
	cb_fn(cb_arg, NULL, -EINVAL);
}

void
spdk_lvs_rename(struct spdk_lvol_store *lvs, const char *new_name,
		spdk_lvs_op_complete cb_fn, void *cb_arg)
{
	if (g_lvs_with_name_already_exists) {
		g_lvolerrno = -EEXIST;
	} else {
		snprintf(lvs->name, sizeof(lvs->name), "%s", new_name);
		g_lvolerrno = 0;
	}

	cb_fn(cb_arg, g_lvolerrno);
}

void
spdk_lvol_rename(struct spdk_lvol *lvol, const char *new_name,
		 spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol *tmp;

	if (strncmp(lvol->name, new_name, SPDK_LVOL_NAME_MAX) == 0) {
		cb_fn(cb_arg, 0);
		return;
	}

	TAILQ_FOREACH(tmp, &lvol->lvol_store->lvols, link) {
		if (strncmp(tmp->name, new_name, SPDK_LVOL_NAME_MAX) == 0) {
			SPDK_ERRLOG("Lvol %s already exists in lvol store %s\n", new_name, lvol->lvol_store->name);
			cb_fn(cb_arg, -EEXIST);
			return;
		}
	}

	snprintf(lvol->name, sizeof(lvol->name), "%s", new_name);

	cb_fn(cb_arg, g_lvolerrno);
}

/*
 * When set, spdk_lvol_open() keeps its completions for the test to release, oldest first, with
 * ut_lvol_open_complete_deferred(). Until then the lvol is not open (ref_count 0), as in lib/lvol.
 */
bool g_lvol_open_defer;
#define UT_MAX_DEFERRED_OPENS 8
struct ut_deferred_open {
	struct spdk_lvol			*lvol;
	spdk_lvol_op_with_handle_complete	cb_fn;
	void					*cb_arg;
};
struct ut_deferred_open g_lvol_open_deferred[UT_MAX_DEFERRED_OPENS];
int g_lvol_open_deferred_count;

void
spdk_lvol_open(struct spdk_lvol *lvol, spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg)
{
	int lvolerrno;

	if (g_lvol_open_defer) {
		SPDK_CU_ASSERT_FATAL(g_lvol_open_deferred_count < UT_MAX_DEFERRED_OPENS);
		lvol->ref_count = 0;
		g_lvol_open_deferred[g_lvol_open_deferred_count].lvol = lvol;
		g_lvol_open_deferred[g_lvol_open_deferred_count].cb_fn = cb_fn;
		g_lvol_open_deferred[g_lvol_open_deferred_count].cb_arg = cb_arg;
		g_lvol_open_deferred_count++;
		return;
	}

	if (g_lvol_open_enomem == lvol->lvol_store->lvols_opened) {
		lvolerrno = -ENOMEM;
		g_lvol_open_enomem = -1;
	} else {
		lvolerrno = g_lvolerrno;
	}

	cb_fn(cb_arg, lvol, lvolerrno);
}

/* Complete the oldest open that g_lvol_open_defer kept; with 0, the lvol is open from then on. */
static void
ut_lvol_open_complete_deferred(int lvolerrno)
{
	struct ut_deferred_open open;

	SPDK_CU_ASSERT_FATAL(g_lvol_open_deferred_count > 0);
	open = g_lvol_open_deferred[0];
	g_lvol_open_deferred_count--;
	memmove(&g_lvol_open_deferred[0], &g_lvol_open_deferred[1],
		g_lvol_open_deferred_count * sizeof(g_lvol_open_deferred[0]));
	if (lvolerrno == 0) {
		open.lvol->ref_count++;
	}
	open.cb_fn(open.cb_arg, open.lvol, lvolerrno);
}

uint64_t
spdk_blob_get_num_clusters(struct spdk_blob *b)
{
	return g_num_clusters;
}

/* Simulation of a blob with:
 * - 1 io_unit per cluster
 * - 20 data cluster
 * - only last cluster allocated
 */
uint64_t g_blob_allocated_io_unit_offset = 20;

uint64_t
spdk_blob_get_next_allocated_io_unit(struct spdk_blob *blob, uint64_t offset)
{
	if (offset <= g_blob_allocated_io_unit_offset) {
		return g_blob_allocated_io_unit_offset;
	} else {
		return UINT64_MAX;
	}
}

uint64_t
spdk_blob_get_next_unallocated_io_unit(struct spdk_blob *blob, uint64_t offset)
{
	if (offset < g_blob_allocated_io_unit_offset) {
		return offset;
	} else {
		return UINT64_MAX;
	}
}

int
spdk_blob_get_clones(struct spdk_blob_store *bs, spdk_blob_id blobid, spdk_blob_id *ids,
		     size_t *count)
{
	*count = 0;
	return 0;
}

spdk_blob_id
spdk_blob_get_parent_snapshot(struct spdk_blob_store *bs, spdk_blob_id blobid)
{
	return 0;
}

bool g_blob_is_read_only = false;

bool
spdk_blob_is_read_only(struct spdk_blob *blob)
{
	return g_blob_is_read_only;
}

bool
spdk_blob_is_snapshot(struct spdk_blob *blob)
{
	return false;
}

bool
spdk_blob_is_clone(struct spdk_blob *blob)
{
	return false;
}

bool
spdk_blob_is_thin_provisioned(struct spdk_blob *blob)
{
	return false;
}

static struct spdk_lvol *_lvol_create(struct spdk_lvol_store *lvs);

int
spdk_lvol_create_esnap_clone(const void *esnap_id, uint32_t id_len, uint64_t size_bytes,
			     struct spdk_lvol_store *lvs, const char *clone_name,
			     spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol *lvol;

	lvol = _lvol_create(lvs);
	snprintf(lvol->name, sizeof(lvol->name), "%s", clone_name);

	cb_fn(cb_arg, lvol, 0);
	return 0;
}

/* lvs_load() calls (spdk_lvs_load() and spdk_lvs_load_ext()) */
int g_lvs_load_count;

static void
lvs_load(struct spdk_bs_dev *dev, const struct spdk_lvs_opts *lvs_opts,
	 spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol_store *lvs = NULL;
	int i;
	int lvserrno = g_lvserrno;

	g_lvs_load_count++;

	if (lvserrno != 0) {
		/* On error blobstore destroys bs_dev itself,
		 * by puttin back io channels.
		 * This operation is asynchronous, and completed
		 * after calling the callback for lvol. */
		cb_fn(cb_arg, g_lvol_store, lvserrno);
		dev->destroy(dev);
		return;
	}

	g_lvs_load_zero_on_alloc = lvs_opts->zero_on_alloc;
	g_lvs_load_force_recover = lvs_opts->force_recover;
	lvs = calloc(1, sizeof(*lvs));
	SPDK_CU_ASSERT_FATAL(lvs != NULL);
	lvs->blobstore = calloc(1, sizeof(*lvs->blobstore));
	lvs->blobstore->esnap_bs_dev_create = lvs_opts->esnap_bs_dev_create;
	SPDK_CU_ASSERT_FATAL(lvs->blobstore != NULL);
	TAILQ_INIT(&lvs->lvols);
	TAILQ_INIT(&lvs->pending_lvols);
	TAILQ_INIT(&lvs->retry_open_lvols);
	spdk_uuid_generate(&lvs->uuid);
	lvs->bs_dev = dev;
	for (i = 0; i < g_num_lvols; i++) {
		_lvol_create(lvs);
		lvs->lvol_count++;
	}

	if (g_lvs_op_defer) {
		g_lvs_op_deferred_cb = cb_fn;
		g_lvs_op_deferred_arg = cb_arg;
		g_lvs_op_deferred_lvs = lvs;
		return;
	}

	cb_fn(cb_arg, lvs, lvserrno);
}

void
spdk_lvs_load(struct spdk_bs_dev *dev,
	      spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg)
{
	lvs_load(dev, NULL, cb_fn, cb_arg);
}

void
spdk_lvs_load_ext(struct spdk_bs_dev *bs_dev, const struct spdk_lvs_opts *lvs_opts,
		  spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg)
{
	lvs_load(bs_dev, lvs_opts, cb_fn, cb_arg);
}

/* When not 0, spdk_bs_bdev_claim() fails with it (another module claimed the base) */
int g_bs_bdev_claim_rc;

int
spdk_bs_bdev_claim(struct spdk_bs_dev *bs_dev, struct spdk_bdev_module *module)
{
	if (g_bs_bdev_claim_rc != 0) {
		return g_bs_bdev_claim_rc;
	}

	if (lvol_already_opened == true) {
		return -EPERM;
	}

	lvol_already_opened = true;

	return 0;
}

static void
_spdk_bdev_unregister_cb(void *cb_arg, int rc)
{
	CU_ASSERT(rc == 0);
}

/*
 * When set, spdk_bdev_unregister() answers -EBUSY at once for a bdev that is being unregistered
 * already, as lib/bdev does (g_bdev_unregister_busy_count counts those answers).
 */
bool g_bdev_unregister_model_busy;
int g_bdev_unregister_busy_count;
/*
 * When set, spdk_bdev_unregister() keeps the bdev's destruct for ut_bdev_unregister_resume(),
 * as lib/bdev waits for the bdev's descriptors (an NVMe-oF namespace, say) to close first.
 */
bool g_bdev_unregister_defer;
struct spdk_bdev *g_bdev_unregister_deferred;

void
spdk_bdev_unregister(struct spdk_bdev *vbdev, spdk_bdev_unregister_cb cb_fn, void *cb_arg)
{
	int rc;

	SPDK_CU_ASSERT_FATAL(vbdev != NULL);
	if (g_bdev_unregister_model_busy) {
		if (vbdev->internal.status == SPDK_BDEV_STATUS_UNREGISTERING) {
			g_bdev_unregister_busy_count++;
			/* Bounded, so that a loop on it fails instead of overflowing the stack */
			SPDK_CU_ASSERT_FATAL(g_bdev_unregister_busy_count < 1000);
			if (cb_fn != NULL) {
				cb_fn(cb_arg, -EBUSY);
			}
			return;
		}
		vbdev->internal.status = SPDK_BDEV_STATUS_UNREGISTERING;
	}
	vbdev->internal.unregister_cb = cb_fn;
	vbdev->internal.unregister_ctx = cb_arg;

	if (g_bdev_unregister_defer) {
		SPDK_CU_ASSERT_FATAL(g_bdev_unregister_deferred == NULL);
		g_bdev_unregister_deferred = vbdev;
		return;
	}

	spdk_bdev_alias_del_all(vbdev);
	rc = vbdev->fn_table->destruct(vbdev->ctxt);
	CU_ASSERT(rc == 1);
}

/* The destruct of the bdev whose unregister was deferred */
static void
ut_bdev_unregister_resume(void)
{
	struct spdk_bdev *vbdev = g_bdev_unregister_deferred;
	int rc;

	SPDK_CU_ASSERT_FATAL(vbdev != NULL);
	g_bdev_unregister_deferred = NULL;
	spdk_bdev_alias_del_all(vbdev);
	rc = vbdev->fn_table->destruct(vbdev->ctxt);
	CU_ASSERT(rc == 1);
}

uint64_t
spdk_bs_get_page_size(struct spdk_blob_store *bs)
{
	return SPDK_BS_PAGE_SIZE;
}

uint64_t
spdk_bs_get_io_unit_size(struct spdk_blob_store *bs)
{
	return SPDK_BS_PAGE_SIZE;
}

int
spdk_bdev_create_bs_dev_ext(const char *bdev_name, spdk_bdev_event_cb_t event_cb,
			    void *event_ctx, struct spdk_bs_dev **_bs_dev)
{
	struct spdk_bdev_bs_dev_opts opts = {};

	return spdk_bdev_create_bs_dev(bdev_name, true, &opts, sizeof(opts), event_cb, event_ctx, _bs_dev);
}

void
spdk_lvs_opts_init(struct spdk_lvs_opts *opts)
{
	opts->cluster_sz = SPDK_LVS_OPTS_CLUSTER_SZ;
	opts->clear_method = LVS_CLEAR_WITH_UNMAP;
	opts->num_md_pages_per_cluster_ratio = 100;
	memset(opts->name, 0, sizeof(opts->name));
	opts->zero_on_alloc = false;
	opts->max_growable_size = 0;
	opts->force_recover = false;
	opts->md_size = 0;
}

void
spdk_bdev_get_opts(struct spdk_bdev_opts *opts, size_t opts_size)
{
	SPDK_CU_ASSERT_FATAL(opts_size >= offsetof(struct spdk_bdev_opts, bdev_auto_examine) +
			     sizeof(opts->bdev_auto_examine));
	opts->opts_size = opts_size;
	opts->bdev_auto_examine = g_bdev_auto_examine;
}

/* spdk_lvs_init() calls */
int g_lvs_init_count;

int
spdk_lvs_init(struct spdk_bs_dev *bs_dev, struct spdk_lvs_opts *o,
	      spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol_store *lvs;
	int error = 0;

	g_lvs_init_count++;
	if (lvol_store_initialize_fail) {
		return -1;
	}

	g_lvs_init_zero_on_alloc = o->zero_on_alloc;
	g_lvs_init_max_growable_size = o->max_growable_size;
	g_lvs_init_md_size = o->md_size;
	g_lvs_init_ratio = o->num_md_pages_per_cluster_ratio;

	if (lvol_store_initialize_cb_fail) {
		bs_dev->destroy(bs_dev);
		lvs = NULL;
		error = -1;
	} else {
		lvs = calloc(1, sizeof(*lvs));
		SPDK_CU_ASSERT_FATAL(lvs != NULL);
		TAILQ_INIT(&lvs->lvols);
		TAILQ_INIT(&lvs->pending_lvols);
		spdk_uuid_generate(&lvs->uuid);
		snprintf(lvs->name, sizeof(lvs->name), "%s", o->name);
		lvs->bs_dev = bs_dev;
		error = 0;
	}
	if (g_lvs_op_defer) {
		g_lvs_op_deferred_cb = cb_fn;
		g_lvs_op_deferred_arg = cb_arg;
		g_lvs_op_deferred_lvs = lvs;
		return 0;
	}
	cb_fn(cb_arg, lvs, error);

	return 0;
}

/* spdk_lvs_set_abandoned() calls, and the store of the last call until it is unloaded */
int g_lvs_set_abandoned_count;
struct spdk_lvol_store *g_lvs_abandoned;
/* The last spdk_lvs_unload() unloaded an abandoned store */
bool g_lvs_unload_abandoned;
/* spdk_lvol_close() calls, and whether the last one closed an lvol of an abandoned store */
int g_lvol_close_count;
bool g_lvol_close_abandoned;

void
spdk_lvs_set_abandoned(struct spdk_lvol_store *lvs)
{
	g_lvs_set_abandoned_count++;
	g_lvs_abandoned = lvs;
}

/* spdk_lvs_unload() calls, and g_bs_dev_destroy_count when the last one started */
int g_lvs_unload_count;
int g_lvs_unload_bs_dev_destroys;
/*
 * The next g_lvs_unload_refuse_count spdk_lvs_unload() calls are refused with
 * g_lvs_unload_refuse_rc (-EBUSY or -ENOMEM), as lib/lvol refuses: the store stays loaded.
 */
int g_lvs_unload_refuse_rc;
int g_lvs_unload_refuse_count;
/* When set, spdk_lvs_unload() refuses with -EBUSY while an lvol is open or busy, as lib/lvol */
bool g_lvs_unload_precheck;
/*
 * When set, spdk_lvs_unload() frees the lvols and the lvs, as lib/lvol does before the
 * blobstore unload, and keeps the rest (the blobstore unload and the callback) for
 * ut_lvs_unload_complete(): the blobstore unload is in flight.
 */
bool g_lvs_unload_defer;
/*
 * When not 0, the result spdk_lvs_unload() reports once it has freed the store: lib/lvol reports
 * -EIO when the blobstore's clean state was not written (it releases the base all the same).
 */
int g_lvs_unload_rc;
struct spdk_bs_dev *g_lvs_unload_deferred_bs_dev;
struct spdk_blob_store *g_lvs_unload_deferred_bs;
spdk_lvs_op_complete g_lvs_unload_deferred_cb;
void *g_lvs_unload_deferred_arg;

int
spdk_lvs_unload(struct spdk_lvol_store *lvs, spdk_lvs_op_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol *lvol, *tmp;

	g_lvs_unload_count++;
	g_lvs_unload_bs_dev_destroys = g_bs_dev_destroy_count;
	if (g_lvs_unload_refuse_count > 0) {
		g_lvs_unload_refuse_count--;
		SPDK_CU_ASSERT_FATAL(cb_fn != NULL);
		cb_fn(cb_arg, g_lvs_unload_refuse_rc);
		return g_lvs_unload_refuse_rc;
	}

	if (g_lvs_unload_precheck) {
		/* As lib/lvol does: refused, and nothing touched */
		TAILQ_FOREACH(lvol, &lvs->lvols, link) {
			if (lvol->action_in_progress || lvol->parent_op_in_progress ||
			    lvol->ref_count != 0) {
				SPDK_CU_ASSERT_FATAL(cb_fn != NULL);
				cb_fn(cb_arg, -EBUSY);
				return -EBUSY;
			}
		}
	}

	g_lvs_unload_abandoned = (lvs == g_lvs_abandoned);
	if (lvs == g_lvs_abandoned) {
		g_lvs_abandoned = NULL;
	}

	TAILQ_FOREACH_SAFE(lvol, &lvs->lvols, link, tmp) {
		TAILQ_REMOVE(&lvs->lvols, lvol, link);
		free(lvol);
	}
	g_lvol_store = NULL;

	if (g_lvs_unload_defer) {
		SPDK_CU_ASSERT_FATAL(g_lvs_unload_deferred_cb == NULL);
		g_lvs_unload_deferred_bs_dev = lvs->bs_dev;
		g_lvs_unload_deferred_bs = lvs->blobstore;
		g_lvs_unload_deferred_cb = cb_fn;
		g_lvs_unload_deferred_arg = cb_arg;
		free(lvs);
		return 0;
	}

	lvs->bs_dev->destroy(lvs->bs_dev);
	free(lvs->blobstore);
	free(lvs);

	if (cb_fn != NULL) {
		cb_fn(cb_arg, g_lvs_unload_rc);
	}

	return 0;
}

/* The deferred blobstore unload completes: the base is released */
static void
ut_lvs_unload_complete(void)
{
	spdk_lvs_op_complete cb_fn = g_lvs_unload_deferred_cb;

	SPDK_CU_ASSERT_FATAL(cb_fn != NULL);
	g_lvs_unload_deferred_cb = NULL;
	g_lvs_unload_deferred_bs_dev->destroy(g_lvs_unload_deferred_bs_dev);
	free(g_lvs_unload_deferred_bs);
	cb_fn(g_lvs_unload_deferred_arg, g_lvs_unload_rc);
}

/* spdk_lvs_destroy() calls */
int g_lvs_destroy_count;
/*
 * When not 0, the result spdk_lvs_destroy() reports once it has freed the store: lib/lvol
 * reports -EIO when the blobstore destroy failed (it unloads the blobstore then, releasing the
 * base).
 */
int g_lvs_destroy_rc;
/* The next g_lvs_destroy_refuse_count calls refuse with -ENOMEM, as lib/lvol does: untouched */
int g_lvs_destroy_refuse_count;

int
spdk_lvs_destroy(struct spdk_lvol_store *lvs, spdk_lvs_op_complete cb_fn,
		 void *cb_arg)
{
	struct spdk_lvol *lvol, *tmp;
	char *alias;

	g_lvs_destroy_count++;

	if (g_lvs_destroy_refuse_count > 0) {
		g_lvs_destroy_refuse_count--;
		SPDK_CU_ASSERT_FATAL(cb_fn != NULL);
		cb_fn(cb_arg, -ENOMEM);
		return -ENOMEM;
	}

	/* As lib/lvol does: refused, and nothing touched */
	TAILQ_FOREACH(lvol, &lvs->lvols, link) {
		if (lvol->action_in_progress || lvol->parent_op_in_progress || lvol->ref_count != 0) {
			SPDK_CU_ASSERT_FATAL(cb_fn != NULL);
			cb_fn(cb_arg, -EBUSY);
			return -EBUSY;
		}
	}

	TAILQ_FOREACH_SAFE(lvol, &lvs->lvols, link, tmp) {
		TAILQ_REMOVE(&lvs->lvols, lvol, link);

		alias = spdk_sprintf_alloc("%s/%s", lvs->name, lvol->name);
		if (alias == NULL) {
			SPDK_ERRLOG("Cannot alloc memory for alias\n");
			return -1;
		}
		/* A closed lvol has no bdev anymore */
		if (lvol->bdev != NULL) {
			spdk_bdev_alias_del(lvol->bdev, alias);
		}

		free(alias);
		free(lvol);
	}
	g_lvol_store = NULL;

	lvs->bs_dev->destroy(lvs->bs_dev);
	free(lvs->blobstore);

	if (g_lvs_destroy_rc != 0) {
		/* lib/lvol frees the lvs once spdk_bs_destroy() has called back with the error */
		if (cb_fn != NULL) {
			cb_fn(cb_arg, g_lvs_destroy_rc);
		}
		free(lvs);
		return 0;
	}

	free(lvs);

	if (cb_fn != NULL) {
		cb_fn(cb_arg, 0);
	}

	return 0;
}

void
spdk_lvol_resize(struct spdk_lvol *lvol, size_t sz,  spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	g_num_clusters = spdk_divide_round_up(sz, spdk_bs_get_cluster_size(lvol->lvol_store->blobstore));
	cb_fn(cb_arg, 0);
}

void
spdk_lvol_set_read_only(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	cb_fn(cb_arg, 0);
}

int
spdk_bdev_notify_blockcnt_change(struct spdk_bdev *bdev, uint64_t size)
{
	bdev->blockcnt = size;
	return 0;
}

uint64_t
spdk_bs_get_cluster_size(struct spdk_blob_store *bs)
{
	return g_cluster_size;
}

/*
 * g_bdev is unregistered (its name is free), and maybe another bdev registered under that name
 * since (g_bdev_takeover)
 */
bool g_bdev_unregistered;
struct spdk_bdev *g_bdev_takeover;

struct spdk_bdev *
spdk_bdev_get_by_name(const char *bdev_name)
{
	struct spdk_uuid uuid;
	int rc;

	if (g_bdev_takeover != NULL && !strcmp(g_bdev_takeover->name, bdev_name)) {
		return g_bdev_takeover;
	}
	if (g_bdev_unregistered) {
		return NULL;
	}

	if (g_bdev.name != NULL && !strcmp(g_bdev.name, bdev_name)) {
		return &g_bdev;
	}

	rc = spdk_uuid_parse(&uuid, bdev_name);
	if (rc == 0 && spdk_uuid_compare(&uuid, &g_bdev.uuid) == 0) {
		return &g_bdev;
	}

	return NULL;
}

struct spdk_bdev_desc {
	struct spdk_bdev *bdev;
};

int
spdk_bdev_open_ext(const char *bdev_name, bool write, spdk_bdev_event_cb_t event_cb,
		   void *event_ctx, struct spdk_bdev_desc **_desc)
{
	struct spdk_bdev_desc *desc;
	struct spdk_bdev *bdev;

	bdev = spdk_bdev_get_by_name(bdev_name);
	if (bdev == NULL) {
		return -ENODEV;
	}

	desc = calloc(1, sizeof(*desc));
	if (desc == NULL) {
		return -ENOMEM;
	}

	desc->bdev = bdev;
	*_desc = desc;
	return 0;
}

void
spdk_bdev_close(struct spdk_bdev_desc *desc)
{
	free(desc);
}

struct spdk_bdev *
spdk_bdev_desc_get_bdev(struct spdk_bdev_desc *desc)
{
	return desc->bdev;
}

struct ut_lvol_op {
	struct spdk_lvol	*lvol;
	spdk_lvol_op_complete	cb_fn;
	void			*cb_arg;
};

/*
 * When set, spdk_lvol_close() of an open lvol keeps its completion for ut_lvol_close_complete()
 * (the blob close is in flight), with action_in_progress set, as lib/lvol sets it.
 */
bool g_lvol_close_defer;
#define UT_LVOL_CLOSES_MAX 4
struct ut_lvol_op g_lvol_closes_deferred[UT_LVOL_CLOSES_MAX];
int g_lvol_closes_deferred_count;

void
spdk_lvol_close(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	int rc = 0;

	SPDK_CU_ASSERT_FATAL(cb_fn != NULL);
	g_lvol_close_count++;
	g_lvol_close_abandoned = (lvol->lvol_store == g_lvs_abandoned);

	/* As lib/lvol does */
	if (lvol->ref_count == 0) {
		cb_fn(cb_arg, -EINVAL);
		return;
	}
	if (g_lvol_close_defer) {
		SPDK_CU_ASSERT_FATAL(g_lvol_closes_deferred_count < UT_LVOL_CLOSES_MAX);
		lvol->action_in_progress = true;
		g_lvol_closes_deferred[g_lvol_closes_deferred_count].lvol = lvol;
		g_lvol_closes_deferred[g_lvol_closes_deferred_count].cb_fn = cb_fn;
		g_lvol_closes_deferred[g_lvol_closes_deferred_count].cb_arg = cb_arg;
		g_lvol_closes_deferred_count++;
		return;
	}
	if (g_lvol_close_fail_count > 0) {
		g_lvol_close_fail_count--;
		rc = g_lvol_close_rc;
	}
	/* A failed close closes the lvol anyway, except on -ENOMEM */
	if (rc != -ENOMEM) {
		lvol->ref_count--;
	}

	cb_fn(cb_arg, rc);
}

/* The deferred close of lvol completes with rc, as lib/lvol's lvol_close_blob_cb() does */
static void
ut_lvol_close_complete(struct spdk_lvol *lvol, int rc)
{
	struct ut_lvol_op op;
	int i;

	for (i = 0; i < g_lvol_closes_deferred_count; i++) {
		if (g_lvol_closes_deferred[i].lvol == lvol) {
			break;
		}
	}
	SPDK_CU_ASSERT_FATAL(i < g_lvol_closes_deferred_count);
	op = g_lvol_closes_deferred[i];
	g_lvol_closes_deferred_count--;
	memmove(&g_lvol_closes_deferred[i], &g_lvol_closes_deferred[i + 1],
		(g_lvol_closes_deferred_count - i) * sizeof(g_lvol_closes_deferred[0]));
	if (rc != -ENOMEM) {
		lvol->ref_count--;
	}
	lvol->action_in_progress = false;
	op.cb_fn(op.cb_arg, rc);
}

bool
spdk_lvol_deletable(struct spdk_lvol *lvol)
{
	return true;
}

/*
 * A spdk_lvol_hydrate_range() or spdk_lvol_detach_external_parent() call, held until
 * ut_lvol_parent_op_complete(), with parent_op_in_progress set meanwhile, as lib/lvol sets it
 */
struct ut_lvol_parent_op {
	int			calls;
	struct spdk_lvol	*lvol;
	uint64_t		start_cluster;
	uint64_t		num_clusters;
	spdk_lvol_op_complete	cb_fn;
	void			*cb_arg;
};
static struct ut_lvol_parent_op g_lvol_hydrate_op;
static struct ut_lvol_parent_op g_lvol_detach_op;

static void
ut_lvol_parent_op_hold(struct ut_lvol_parent_op *op, struct spdk_lvol *lvol,
		       spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	SPDK_CU_ASSERT_FATAL(op->cb_fn == NULL);
	SPDK_CU_ASSERT_FATAL(!lvol->parent_op_in_progress);
	op->calls++;
	op->lvol = lvol;
	op->cb_fn = cb_fn;
	op->cb_arg = cb_arg;
	lvol->parent_op_in_progress = true;
}

void
spdk_lvol_hydrate_range(struct spdk_lvol *lvol, uint64_t start_cluster, uint64_t num_clusters,
			spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	ut_lvol_parent_op_hold(&g_lvol_hydrate_op, lvol, cb_fn, cb_arg);
	g_lvol_hydrate_op.start_cluster = start_cluster;
	g_lvol_hydrate_op.num_clusters = num_clusters;
}

void
spdk_lvol_detach_external_parent(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn,
				 void *cb_arg)
{
	ut_lvol_parent_op_hold(&g_lvol_detach_op, lvol, cb_fn, cb_arg);
}

/* The held operation completes with rc */
static void
ut_lvol_parent_op_complete(struct ut_lvol_parent_op *op, int rc)
{
	spdk_lvol_op_complete cb_fn = op->cb_fn;

	SPDK_CU_ASSERT_FATAL(cb_fn != NULL);
	op->cb_fn = NULL;
	op->lvol->parent_op_in_progress = false;
	cb_fn(op->cb_arg, rc);
}

/*
 * When set, spdk_lvol_destroy() keeps its completion for ut_lvol_destroy_complete() (the blob
 * delete is in flight), with action_in_progress set, as lib/lvol sets it.
 */
bool g_lvol_destroy_defer;
struct ut_lvol_op g_lvol_destroy_deferred;
/*
 * The result spdk_lvol_destroy() reports. Not 0: the blob delete failed, and lib/lvol removed
 * the lvol anyway (forced removal).
 */
int g_lvol_destroy_rc;

void
spdk_lvol_destroy(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	if (lvol->ref_count != 0) {
		cb_fn(cb_arg, -ENODEV);
	}

	if (g_lvol_destroy_defer) {
		SPDK_CU_ASSERT_FATAL(g_lvol_destroy_deferred.lvol == NULL);
		lvol->action_in_progress = true;
		g_lvol_destroy_deferred.lvol = lvol;
		g_lvol_destroy_deferred.cb_fn = cb_fn;
		g_lvol_destroy_deferred.cb_arg = cb_arg;
		return;
	}

	TAILQ_REMOVE(&lvol->lvol_store->lvols, lvol, link);

	SPDK_CU_ASSERT_FATAL(cb_fn != NULL);
	cb_fn(cb_arg, g_lvol_destroy_rc);

	g_lvol = NULL;
	free(lvol);
}

/* The deferred destroy completes: the lvol is removed and freed */
static void
ut_lvol_destroy_complete(void)
{
	struct ut_lvol_op op = g_lvol_destroy_deferred;

	SPDK_CU_ASSERT_FATAL(op.lvol != NULL);
	memset(&g_lvol_destroy_deferred, 0, sizeof(g_lvol_destroy_deferred));
	TAILQ_REMOVE(&op.lvol->lvol_store->lvols, op.lvol, link);
	free(op.lvol);
	op.cb_fn(op.cb_arg, 0);
}

void
spdk_bdev_io_complete(struct spdk_bdev_io *bdev_io, enum spdk_bdev_io_status status)
{
	bdev_io->internal.status = status;
}

void
spdk_bdev_io_complete_nvme_status(struct spdk_bdev_io *bdev_io, uint32_t cdw0, int sct, int sc)
{
	bdev_io->internal.status = SPDK_BDEV_IO_STATUS_NVME_ERROR;
	bdev_io->internal.error.nvme.cdw0 = cdw0;
	bdev_io->internal.error.nvme.sct = sct;
	bdev_io->internal.error.nvme.sc = sc;
}

struct spdk_io_channel *spdk_lvol_get_io_channel(struct spdk_lvol *lvol)
{
	CU_ASSERT(lvol == g_lvol);
	return g_ch;
}

void
spdk_bdev_io_get_buf(struct spdk_bdev_io *bdev_io, spdk_bdev_io_get_buf_cb cb, uint64_t len)
{
	CU_ASSERT(cb == lvol_get_buf_cb);
}

void
spdk_blob_io_read(struct spdk_blob *blob, struct spdk_io_channel *channel,
		  void *payload, uint64_t offset, uint64_t length,
		  spdk_blob_op_complete cb_fn, void *cb_arg)
{
	CU_ASSERT(blob == NULL);
	CU_ASSERT(channel == g_ch);
	CU_ASSERT(offset == g_io->u.bdev.offset_blocks);
	CU_ASSERT(length == g_io->u.bdev.num_blocks);
	cb_fn(cb_arg, 0);
}

void
spdk_blob_io_write(struct spdk_blob *blob, struct spdk_io_channel *channel,
		   void *payload, uint64_t offset, uint64_t length,
		   spdk_blob_op_complete cb_fn, void *cb_arg)
{
	CU_ASSERT(blob == NULL);
	CU_ASSERT(channel == g_ch);
	CU_ASSERT(offset == g_io->u.bdev.offset_blocks);
	CU_ASSERT(length == g_io->u.bdev.num_blocks);
	cb_fn(cb_arg, 0);
}

void
spdk_blob_io_unmap(struct spdk_blob *blob, struct spdk_io_channel *channel,
		   uint64_t offset, uint64_t length, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	CU_ASSERT(blob == NULL);
	CU_ASSERT(channel == g_ch);
	CU_ASSERT(offset == g_io->u.bdev.offset_blocks);
	CU_ASSERT(length == g_io->u.bdev.num_blocks);
	cb_fn(cb_arg, g_blob_io_rc);
}

void
spdk_blob_io_write_zeroes(struct spdk_blob *blob, struct spdk_io_channel *channel,
			  uint64_t offset, uint64_t length, spdk_blob_op_complete cb_fn, void *cb_arg)
{
	CU_ASSERT(blob == NULL);
	CU_ASSERT(channel == g_ch);
	CU_ASSERT(offset == g_io->u.bdev.offset_blocks);
	CU_ASSERT(length == g_io->u.bdev.num_blocks);
	cb_fn(cb_arg, g_blob_io_rc);
}

void
spdk_blob_io_writev(struct spdk_blob *blob, struct spdk_io_channel *channel,
		    struct iovec *iov, int iovcnt, uint64_t offset, uint64_t length,
		    spdk_blob_op_complete cb_fn, void *cb_arg)
{
	CU_ASSERT(blob == NULL);
	CU_ASSERT(channel == g_ch);
	CU_ASSERT(offset == g_io->u.bdev.offset_blocks);
	CU_ASSERT(length == g_io->u.bdev.num_blocks);
	cb_fn(cb_arg, 0);
}

void
spdk_blob_io_writev_ext(struct spdk_blob *blob, struct spdk_io_channel *channel,
			struct iovec *iov, int iovcnt, uint64_t offset, uint64_t length,
			spdk_blob_op_complete cb_fn, void *cb_arg,
			struct spdk_blob_ext_io_opts *io_opts)
{
	struct vbdev_lvol_io *lvol_io = (struct vbdev_lvol_io *)g_io->driver_ctx;

	CU_ASSERT(blob == NULL);
	CU_ASSERT(channel == g_ch);
	CU_ASSERT(offset == g_io->u.bdev.offset_blocks);
	CU_ASSERT(length == g_io->u.bdev.num_blocks);
	CU_ASSERT(io_opts == &lvol_io->ext_io_opts);
	g_ext_api_called = true;
	cb_fn(cb_arg, g_blob_io_rc);
}

void
spdk_blob_io_readv(struct spdk_blob *blob, struct spdk_io_channel *channel,
		   struct iovec *iov, int iovcnt, uint64_t offset, uint64_t length,
		   spdk_blob_op_complete cb_fn, void *cb_arg)
{
	CU_ASSERT(blob == NULL);
	CU_ASSERT(channel == g_ch);
	CU_ASSERT(offset == g_io->u.bdev.offset_blocks);
	CU_ASSERT(length == g_io->u.bdev.num_blocks);
	cb_fn(cb_arg, 0);
}

void
spdk_blob_io_readv_ext(struct spdk_blob *blob, struct spdk_io_channel *channel,
		       struct iovec *iov, int iovcnt, uint64_t offset, uint64_t length,
		       spdk_blob_op_complete cb_fn, void *cb_arg,
		       struct spdk_blob_ext_io_opts *io_opts)
{
	struct vbdev_lvol_io *lvol_io = (struct vbdev_lvol_io *)g_io->driver_ctx;

	CU_ASSERT(blob == NULL);
	CU_ASSERT(channel == g_ch);
	CU_ASSERT(offset == g_io->u.bdev.offset_blocks);
	CU_ASSERT(length == g_io->u.bdev.num_blocks);
	CU_ASSERT(io_opts == &lvol_io->ext_io_opts);
	g_ext_api_called = true;
	cb_fn(cb_arg, g_blob_io_rc);
}

void
spdk_bdev_module_list_add(struct spdk_bdev_module *bdev_module)
{
}

const char *
spdk_bdev_get_name(const struct spdk_bdev *bdev)
{
	return bdev->name;
}

uint32_t
spdk_bdev_get_block_size(const struct spdk_bdev *bdev)
{
	return bdev->blocklen;
}

uint64_t
spdk_bdev_get_num_blocks(const struct spdk_bdev *bdev)
{
	return bdev->blockcnt;
}

int
spdk_bdev_register(struct spdk_bdev *vbdev)
{
	TAILQ_INIT(&vbdev->aliases);

	g_registered_bdevs++;
	return 0;
}

void
spdk_bdev_module_examine_done(struct spdk_bdev_module *module)
{
	SPDK_CU_ASSERT_FATAL(g_examine_done != true);
	g_examine_done = true;
}

/* Blob ids of the lvols, unique as the blobstore's are */
static spdk_blob_id g_lvol_blob_id = 1;

static struct spdk_lvol *
_lvol_create(struct spdk_lvol_store *lvs)
{
	struct spdk_lvol *lvol = calloc(1, sizeof(*lvol));

	SPDK_CU_ASSERT_FATAL(lvol != NULL);

	lvol->lvol_store = lvs;
	lvol->blob_id = g_lvol_blob_id++;
	lvol->ref_count++;
	snprintf(lvol->unique_id, sizeof(lvol->unique_id), "%s", "UNIT_TEST_UUID");

	TAILQ_INSERT_TAIL(&lvol->lvol_store->lvols, lvol, link);

	return lvol;
}

int
spdk_lvol_create(struct spdk_lvol_store *lvs, const char *name, size_t sz,
		 bool thin_provision, enum lvol_clear_method clear_method, spdk_lvol_op_with_handle_complete cb_fn,
		 void *cb_arg)
{
	struct spdk_lvol *lvol;

	lvol = _lvol_create(lvs);
	snprintf(lvol->name, sizeof(lvol->name), "%s", name);
	g_num_clusters = spdk_divide_round_up(sz, spdk_bs_get_cluster_size(lvol->lvol_store->blobstore));
	cb_fn(cb_arg, lvol, 0);

	return 0;
}

void
spdk_lvol_create_snapshot(struct spdk_lvol *lvol, const char *snapshot_name,
			  spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol *snap;

	snap = _lvol_create(lvol->lvol_store);
	snprintf(snap->name, sizeof(snap->name), "%s", snapshot_name);
	cb_fn(cb_arg, snap, 0);
}

void
spdk_lvol_create_clone(struct spdk_lvol *lvol, const char *clone_name,
		       spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol *clone;

	clone = _lvol_create(lvol->lvol_store);
	snprintf(clone->name, sizeof(clone->name), "%s", clone_name);
	cb_fn(cb_arg, clone, 0);
}

bool
spdk_lvs_notify_hotplug(const void *esnap_id, uint32_t id_len,
			spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_uuid uuid = { 0 };
	char uuid_str[SPDK_UUID_STRING_LEN] = "bad";

	CU_ASSERT(id_len == SPDK_UUID_STRING_LEN);
	CU_ASSERT(spdk_uuid_parse(&uuid, esnap_id) == 0);
	CU_ASSERT(spdk_uuid_fmt_lower(uuid_str, sizeof(uuid_str), &uuid) == 0);
	CU_ASSERT(strcmp(esnap_id, uuid_str) == 0);

	return g_bdev_is_missing;
}

int
spdk_lvol_shallow_copy(struct spdk_lvol *lvol, struct spdk_bs_dev *ext_dev,
		       spdk_blob_shallow_copy_status status_cb_fn, void *status_cb_arg,
		       spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	if (lvol == NULL) {
		return -ENODEV;
	}

	if (ext_dev == NULL) {
		return -ENODEV;
	}

	cb_fn(cb_arg, 0);
	return 0;
}

void
spdk_lvol_set_external_parent(struct spdk_lvol *lvol, const void *esnap_id, uint32_t id_len,
			      spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	cb_fn(cb_arg, 0);
}

static void
lvol_store_op_complete(void *cb_arg, int lvserrno)
{
	g_lvserrno = lvserrno;
	return;
}

static void
lvol_store_op_with_handle_complete(void *cb_arg, struct spdk_lvol_store *lvs, int lvserrno)
{
	g_lvserrno = lvserrno;
	g_lvol_store = lvs;
	return;
}

static void
vbdev_lvol_create_complete(void *cb_arg, struct spdk_lvol *lvol, int lvolerrno)
{
	g_lvolerrno = lvolerrno;
	g_lvol = lvol;
}

static void
vbdev_lvol_resize_complete(void *cb_arg, int lvolerrno)
{
	g_lvolerrno = lvolerrno;
}

static void
vbdev_lvol_set_read_only_complete(void *cb_arg, int lvolerrno)
{
	g_lvolerrno = lvolerrno;
}

static void
vbdev_lvol_rename_complete(void *cb_arg, int lvolerrno)
{
	g_lvolerrno = lvolerrno;
}

static int
ut_init_bdev(char *bdev_name, const char *uuid_str)
{
	memset(&g_bdev, 0, sizeof(g_bdev));
	g_bdev.name = bdev_name;
	SPDK_CU_ASSERT_FATAL(spdk_uuid_parse(&g_bdev.uuid, uuid_str) == 0);
	lvol_already_opened = false;
	return 0;
}

static void
vbdev_lvol_shallow_copy_complete(void *cb_arg, int lvolerrno)
{
	g_lvolerrno = lvolerrno;
}

static void
vbdev_lvol_op_complete(void *cb_arg, int lvolerrno)
{
	g_lvolerrno = lvolerrno;
}

static void
ut_lvs_destroy(void)
{
	int rc = 0;
	int sz = 10;
	struct spdk_lvol_store *lvs;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);

	lvs = g_lvol_store;
	g_lvol_store = NULL;

	spdk_uuid_generate(&lvs->uuid);

	/* Successfully create lvol, which should be unloaded with lvs later */
	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol", sz, false, LVOL_CLEAR_WITH_DEFAULT, vbdev_lvol_create_complete,
			       NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvolerrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	/* Unload lvol store */
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
}

static void
assert_blockcnt(struct spdk_lvol *lvol, int sz)
{
	CU_ASSERT(lvol->bdev->blockcnt == spdk_divide_round_up(sz, g_cluster_size) *
		  (g_cluster_size / lvol->bdev->blocklen));
}

static void
ut_lvol_init(void)
{
	struct spdk_lvol_store *lvs;
	int sz = 10;
	int rc;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);
	lvs = g_lvol_store;

	/* Successful lvol create */
	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol", sz, false, LVOL_CLEAR_WITH_DEFAULT, vbdev_lvol_create_complete,
			       NULL);
	SPDK_CU_ASSERT_FATAL(rc == 0);
	CU_ASSERT(g_lvol != NULL);
	CU_ASSERT(g_lvol->bdev != NULL);
	CU_ASSERT(g_lvolerrno == 0);
	assert_blockcnt(g_lvol, sz);

	/* Successful lvol destroy */
	vbdev_lvol_destroy(g_lvol, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);

	/* Destroy lvol store */
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
}

static void
ut_lvol_snapshot(void)
{
	struct spdk_lvol_store *lvs;
	int sz = 10;
	int rc;
	struct spdk_lvol *lvol = NULL;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);
	lvs = g_lvol_store;

	/* Successful lvol create */
	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol", sz, false, LVOL_CLEAR_WITH_DEFAULT, vbdev_lvol_create_complete,
			       NULL);
	SPDK_CU_ASSERT_FATAL(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT(g_lvolerrno == 0);

	lvol = g_lvol;

	/* Successful snap create */
	vbdev_lvol_create_snapshot(lvol, "snap", vbdev_lvol_create_complete, NULL);
	SPDK_CU_ASSERT_FATAL(rc == 0);
	CU_ASSERT(g_lvol != NULL);
	CU_ASSERT(g_lvolerrno == 0);

	/* Successful lvol destroy */
	vbdev_lvol_destroy(g_lvol, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);

	/* Successful snap destroy */
	g_lvol = lvol;
	vbdev_lvol_destroy(g_lvol, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);

	/* Destroy lvol store */
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
}

static void
ut_lvol_clone(void)
{
	struct spdk_lvol_store *lvs;
	int sz = 10;
	int rc;
	struct spdk_lvol *lvol = NULL;
	struct spdk_lvol *snap = NULL;
	struct spdk_lvol *clone = NULL;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);
	lvs = g_lvol_store;

	/* Successful lvol create */
	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol", sz, false, LVOL_CLEAR_WITH_DEFAULT, vbdev_lvol_create_complete,
			       NULL);
	SPDK_CU_ASSERT_FATAL(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT(g_lvolerrno == 0);

	lvol = g_lvol;

	/* Successful snap create */
	vbdev_lvol_create_snapshot(lvol, "snap", vbdev_lvol_create_complete, NULL);
	SPDK_CU_ASSERT_FATAL(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT(g_lvolerrno == 0);

	snap = g_lvol;

	/* Successful clone create */
	vbdev_lvol_create_clone(snap, "clone", vbdev_lvol_create_complete, NULL);

	SPDK_CU_ASSERT_FATAL(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT(g_lvolerrno == 0);

	clone = g_lvol;

	/* Successful lvol destroy */
	g_lvol = lvol;
	vbdev_lvol_destroy(g_lvol, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);

	/* Successful clone destroy */
	g_lvol = clone;
	vbdev_lvol_destroy(g_lvol, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);

	/* Successful lvol destroy */
	g_lvol = snap;
	vbdev_lvol_destroy(g_lvol, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);

	/* Destroy lvol store */
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
}

static void
ut_lvol_hotremove(void)
{
	int rc = 0;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	lvol_store_initialize_fail = false;
	lvol_store_initialize_cb_fail = false;
	lvol_already_opened = false;

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);

	/* Hot remove callback with NULL - stability check */
	vbdev_lvs_hotremove_cb(NULL);

	/* Hot remove lvs on bdev removal */
	vbdev_lvs_hotremove_cb(&g_bdev);

	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

}

static void
ut_lvol_examine_config(void)
{
	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* No esnap clone needs the bdev. */
	g_bdev_is_missing = false;
	g_examine_done = false;
	vbdev_lvs_examine_config(&g_bdev);
	CU_ASSERT(g_examine_done);

	g_bdev_is_missing = true;
	g_examine_done = false;
	vbdev_lvs_examine_config(&g_bdev);
	CU_ASSERT(g_examine_done);

	g_examine_done = false;
}

static void
ut_lvs_examine_check(bool success)
{
	struct lvol_store_bdev *lvs_bdev;

	/* Examine was finished regardless of result */
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;

	if (success) {
		SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_spdk_lvol_pairs));
		lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
		SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
		g_lvol_store = lvs_bdev->lvs;
		SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
		SPDK_CU_ASSERT_FATAL(g_lvol_store->blobstore != NULL);
		CU_ASSERT(g_lvol_store->blobstore->esnap_bs_dev_create != NULL);
		CU_ASSERT(g_lvol_store->bs_dev != NULL);
		CU_ASSERT(g_lvol_store->lvols_opened == spdk_min(g_num_lvols, g_registered_bdevs));
	} else {
		SPDK_CU_ASSERT_FATAL(TAILQ_EMPTY(&g_spdk_lvol_pairs));
		g_lvol_store = NULL;
	}
}

static void
ut_lvol_examine_disk(void)
{
	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Examine unsuccessfully - bdev already opened */
	g_lvserrno = -1;
	lvol_already_opened = true;
	vbdev_lvs_examine_disk(&g_bdev);
	ut_lvs_examine_check(false);

	/* Examine unsuccessfully - fail on lvol store */
	g_lvserrno = -1;
	lvol_already_opened = false;
	vbdev_lvs_examine_disk(&g_bdev);
	ut_lvs_examine_check(false);

	/* Examine successfully
	 * - one lvol fails to load
	 * - lvs is loaded with no lvols present */
	g_lvserrno = 0;
	g_lvolerrno = -1;
	g_num_lvols = 1;
	lvol_already_opened = false;
	g_registered_bdevs = 0;
	vbdev_lvs_examine_disk(&g_bdev);
	ut_lvs_examine_check(true);
	CU_ASSERT(g_registered_bdevs == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_lvol_store->lvols));
	vbdev_lvs_destruct(g_lvol_store, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);

	/* Examine successfully */
	g_lvserrno = 0;
	g_lvolerrno = 0;
	g_registered_bdevs = 0;
	lvol_already_opened = false;
	vbdev_lvs_examine_disk(&g_bdev);
	ut_lvs_examine_check(true);
	CU_ASSERT(g_registered_bdevs != 0);
	SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvol_store->lvols));
	vbdev_lvs_destruct(g_lvol_store, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	/* Examine multiple lvols successfully */
	g_num_lvols = 4;
	g_registered_bdevs = 0;
	lvol_already_opened = false;
	vbdev_lvs_examine_disk(&g_bdev);
	ut_lvs_examine_check(true);
	CU_ASSERT(g_registered_bdevs == g_num_lvols);
	SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvol_store->lvols));
	vbdev_lvs_destruct(g_lvol_store, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);

	/* Examine multiple lvols successfully - fail one with -ENOMEM on lvol open */
	g_num_lvols = 4;
	g_lvol_open_enomem = 2;
	g_registered_bdevs = 0;
	lvol_already_opened = false;
	vbdev_lvs_examine_disk(&g_bdev);
	ut_lvs_examine_check(true);
	CU_ASSERT(g_registered_bdevs == g_num_lvols);
	SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvol_store->lvols));
	vbdev_lvs_destruct(g_lvol_store, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
}

static void
ut_lvol_rename(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct spdk_lvol *lvol2;
	int sz = 10;
	int rc;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);
	lvs = g_lvol_store;

	/* Successful lvols create */
	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol", sz, false, LVOL_CLEAR_WITH_DEFAULT, vbdev_lvol_create_complete,
			       NULL);
	SPDK_CU_ASSERT_FATAL(rc == 0);
	CU_ASSERT(g_lvol != NULL);
	CU_ASSERT(g_lvolerrno == 0);
	lvol = g_lvol;

	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol2", sz, false, LVOL_CLEAR_WITH_DEFAULT, vbdev_lvol_create_complete,
			       NULL);
	SPDK_CU_ASSERT_FATAL(rc == 0);
	CU_ASSERT(g_lvol != NULL);
	CU_ASSERT(g_lvolerrno == 0);
	lvol2 = g_lvol;

	/* Successful rename lvol */
	vbdev_lvol_rename(lvol, "new_lvol_name", vbdev_lvol_rename_complete, NULL);
	SPDK_CU_ASSERT_FATAL(g_lvolerrno == 0);
	CU_ASSERT_STRING_EQUAL(lvol->name, "new_lvol_name");

	/* Renaming lvol with name already existing */
	g_bdev_alias_already_exists = true;
	vbdev_lvol_rename(lvol2, "new_lvol_name", vbdev_lvol_rename_complete, NULL);
	g_bdev_alias_already_exists = false;
	SPDK_CU_ASSERT_FATAL(g_lvolerrno != 0);
	CU_ASSERT_STRING_NOT_EQUAL(lvol2->name, "new_lvol_name");

	/* Renaming lvol with it's own name */
	vbdev_lvol_rename(lvol, "new_lvol_name", vbdev_lvol_rename_complete, NULL);
	SPDK_CU_ASSERT_FATAL(g_lvolerrno == 0);
	CU_ASSERT_STRING_EQUAL(lvol->name, "new_lvol_name");

	/* Successful lvols destroy */
	vbdev_lvol_destroy(lvol, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);

	vbdev_lvol_destroy(lvol2, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);

	/* Destroy lvol store */
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
}

static void
ut_bdev_finish(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct spdk_lvol *lvol2;
	int sz = 10;
	int rc;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Scenario 1
	 * Test unload of lvs with no lvols during bdev finish. */

	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs = g_lvol_store;

	/* Start bdev finish */
	vbdev_lvs_fini_start();
	CU_ASSERT(g_shutdown_started == true);

	/* During shutdown, lvs with no lvols should be unloaded */
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/* Revert module state back to normal */
	g_shutdown_started = false;
	lvol_already_opened = false;

	/* Scenario 2
	 * Test creating lvs with two lvols. Delete first lvol explicitly,
	 * then start bdev finish. This should unload the remaining lvol and
	 * lvol store. */

	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs = g_lvol_store;

	rc = vbdev_lvol_create(lvs, "lvol", sz, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	SPDK_CU_ASSERT_FATAL(rc == 0);
	CU_ASSERT(g_lvol != NULL);
	CU_ASSERT(g_lvolerrno == 0);
	lvol = g_lvol;

	rc = vbdev_lvol_create(lvs, "lvol2", sz, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	SPDK_CU_ASSERT_FATAL(rc == 0);
	CU_ASSERT(g_lvol != NULL);
	CU_ASSERT(g_lvolerrno == 0);
	lvol2 = g_lvol;

	/* Destroy explicitly first lvol */
	vbdev_lvol_destroy(lvol, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);
	CU_ASSERT(g_lvolerrno == 0);

	/* Start bdev finish and unregister remaining lvol */
	vbdev_lvs_fini_start();
	CU_ASSERT(g_shutdown_started == true);
	spdk_bdev_unregister(lvol2->bdev, _spdk_bdev_unregister_cb, NULL);

	/* During shutdown, removal of last lvol should unload lvs */
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/* Revert module state back to normal */
	g_shutdown_started = false;
}

static void
ut_lvol_resize(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	int sz = 10;
	int rc = 0;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);
	lvs = g_lvol_store;

	/* Successful lvol create */
	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol", sz, false, LVOL_CLEAR_WITH_DEFAULT, vbdev_lvol_create_complete,
			       NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvolerrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol = g_lvol;

	/* Successful lvol resize */
	g_lvolerrno = -1;
	sz = 20 * g_cluster_size;
	vbdev_lvol_resize(lvol, sz, vbdev_lvol_resize_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);
	assert_blockcnt(g_lvol, sz);

	/* Resize with NULL lvol */
	vbdev_lvol_resize(NULL, 34 * g_cluster_size, vbdev_lvol_resize_complete, NULL);
	CU_ASSERT(g_lvolerrno != 0);
	assert_blockcnt(g_lvol, sz);

	/* Successful lvol destroy */
	vbdev_lvol_destroy(lvol, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);

	/* Destroy lvol store */
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
}

static void
ut_lvol_set_read_only(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	int sz = 10;
	int rc = 0;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);
	lvs = g_lvol_store;

	/* Successful lvol create */
	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol", sz, false, LVOL_CLEAR_WITH_DEFAULT, vbdev_lvol_create_complete,
			       NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvolerrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol = g_lvol;

	/* Successful set lvol as read only */
	g_lvolerrno = -1;
	vbdev_lvol_set_read_only(lvol, vbdev_lvol_set_read_only_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);

	/* Successful lvol destroy */
	vbdev_lvol_destroy(lvol, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);

	/* Destroy lvol store */
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
}

static void
ut_lvs_unload(void)
{
	int rc = 0;
	int sz = 10;
	struct spdk_lvol_store *lvs;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);

	lvs = g_lvol_store;
	g_lvol_store = NULL;

	spdk_uuid_generate(&lvs->uuid);

	/* Successfully create lvol, which should be destroyed with lvs later */
	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol", sz, false, LVOL_CLEAR_WITH_DEFAULT, vbdev_lvol_create_complete,
			       NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvolerrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	/* Unload lvol store */
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(g_lvol != NULL);
}

static void
ut_lvs_init(void)
{
	int rc = 0;
	struct spdk_lvol_store *lvs;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* spdk_lvs_init() fails */
	lvol_store_initialize_fail = true;

	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc != 0);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);

	lvol_store_initialize_fail = false;

	/* spdk_lvs_init_cb() fails */
	lvol_store_initialize_cb_fail = true;

	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno != 0);
	CU_ASSERT(g_lvol_store == NULL);

	lvol_store_initialize_cb_fail = false;

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);

	lvs = g_lvol_store;
	g_lvol_store = NULL;

	/* Bdev with lvol store already claimed */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc != 0);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);

	/* Destruct lvol store */
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
}

static void
ut_vbdev_lvol_get_io_channel(void)
{
	struct spdk_io_channel *ch;

	g_lvol = calloc(1, sizeof(struct spdk_lvol));
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	ch = vbdev_lvol_get_io_channel(g_lvol);
	CU_ASSERT(ch == g_ch);

	free(g_lvol);
}

static void
ut_vbdev_lvol_io_type_supported(void)
{
	struct spdk_lvol *lvol;
	bool ret;

	lvol = calloc(1, sizeof(struct spdk_lvol));
	SPDK_CU_ASSERT_FATAL(lvol != NULL);

	g_blob_is_read_only = false;

	/* Supported types */
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_READ);
	CU_ASSERT(ret == true);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_WRITE);
	CU_ASSERT(ret == true);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_RESET);
	CU_ASSERT(ret == true);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_UNMAP);
	CU_ASSERT(ret == true);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_WRITE_ZEROES);
	CU_ASSERT(ret == true);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_SEEK_DATA);
	CU_ASSERT(ret == true);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_SEEK_HOLE);
	CU_ASSERT(ret == true);

	/* Unsupported types */
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_FLUSH);
	CU_ASSERT(ret == false);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_NVME_ADMIN);
	CU_ASSERT(ret == false);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_NVME_IO);
	CU_ASSERT(ret == false);

	g_blob_is_read_only = true;

	/* Supported types */
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_READ);
	CU_ASSERT(ret == true);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_RESET);
	CU_ASSERT(ret == true);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_SEEK_DATA);
	CU_ASSERT(ret == true);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_SEEK_HOLE);
	CU_ASSERT(ret == true);

	/* Unsupported types */
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_WRITE);
	CU_ASSERT(ret == false);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_UNMAP);
	CU_ASSERT(ret == false);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_WRITE_ZEROES);
	CU_ASSERT(ret == false);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_FLUSH);
	CU_ASSERT(ret == false);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_NVME_ADMIN);
	CU_ASSERT(ret == false);
	ret = vbdev_lvol_io_type_supported(lvol, SPDK_BDEV_IO_TYPE_NVME_IO);
	CU_ASSERT(ret == false);

	free(lvol);
}

static void
ut_lvol_read_write(void)
{
	g_io = calloc(1, sizeof(struct spdk_bdev_io) + vbdev_lvs_get_ctx_size());
	SPDK_CU_ASSERT_FATAL(g_io != NULL);
	g_lvol = calloc(1, sizeof(struct spdk_lvol));
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	g_io->bdev = &g_bdev;
	g_io->bdev->ctxt = g_lvol;
	g_io->u.bdev.offset_blocks = 20;
	g_io->u.bdev.num_blocks = 20;

	lvol_read(g_ch, g_io);
	CU_ASSERT(g_io->internal.status == SPDK_BDEV_IO_STATUS_SUCCESS);

	lvol_write(g_lvol, g_ch, g_io);
	CU_ASSERT(g_io->internal.status == SPDK_BDEV_IO_STATUS_SUCCESS);

	g_ext_api_called = false;
	lvol_read(g_ch, g_io);
	CU_ASSERT(g_io->internal.status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(g_ext_api_called == true);
	g_ext_api_called = false;

	lvol_write(g_lvol, g_ch, g_io);
	CU_ASSERT(g_io->internal.status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(g_ext_api_called == true);
	g_ext_api_called = false;

	free(g_io);
	free(g_lvol);
}

/* Submit one IO of the given type to the lvol bdev's IO path, with the blob IO completing with
 * rc, and return the status the bdev_io was completed with. */
static enum spdk_bdev_io_status
ut_lvol_io_status(enum spdk_bdev_io_type type, int rc)
{
	g_io->type = type;
	g_io->internal.status = SPDK_BDEV_IO_STATUS_PENDING;
	memset(&g_io->internal.error, 0xff, sizeof(g_io->internal.error));
	g_blob_io_rc = rc;

	switch (type) {
	case SPDK_BDEV_IO_TYPE_READ:
		lvol_read(g_ch, g_io);
		break;
	case SPDK_BDEV_IO_TYPE_WRITE:
		lvol_write(g_lvol, g_ch, g_io);
		break;
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		lvol_write_zeroes(g_lvol, g_ch, g_io);
		break;
	case SPDK_BDEV_IO_TYPE_UNMAP:
		lvol_unmap(g_lvol, g_ch, g_io);
		break;
	default:
		CU_ASSERT(false);
	}

	g_blob_io_rc = 0;
	return g_io->internal.status;
}

/*
 * The blobstore fails a write or Write Zeroes that needs a cluster or an md page it does not have
 * with -ENOSPC. The lvol bdev completes it with the NVMe status Capacity Exceeded (generic status
 * code type), which the NVMe-oF target passes to the host, so that a full store is not reported as
 * a device error. Other errors keep their status: -ENOMEM is NOMEM (the bdev layer retries it),
 * anything else FAILED. Reads never get -ENOSPC and complete as before. Unmaps complete as before,
 * and get -ENOSPC only on a blob without an extent table (from an SPDK older than v20.01), whose
 * cluster free can need a new md page: the mapping has no IO type check, so such an unmap also
 * completes as Capacity Exceeded.
 */
static void
ut_lvol_io_enospc(void)
{
	static const enum spdk_bdev_io_type alloc_types[] = {
		SPDK_BDEV_IO_TYPE_WRITE, SPDK_BDEV_IO_TYPE_WRITE_ZEROES,
	};
	static const enum spdk_bdev_io_type other_types[] = {
		SPDK_BDEV_IO_TYPE_READ, SPDK_BDEV_IO_TYPE_UNMAP,
	};
	enum spdk_bdev_io_type type;
	size_t i;

	g_io = calloc(1, sizeof(struct spdk_bdev_io) + vbdev_lvs_get_ctx_size());
	SPDK_CU_ASSERT_FATAL(g_io != NULL);
	g_lvol = calloc(1, sizeof(struct spdk_lvol));
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	g_io->bdev = &g_bdev;
	g_io->bdev->ctxt = g_lvol;
	g_io->u.bdev.offset_blocks = 20;
	g_io->u.bdev.num_blocks = 20;

	for (i = 0; i < SPDK_COUNTOF(alloc_types); i++) {
		type = alloc_types[i];

		CU_ASSERT(ut_lvol_io_status(type, -ENOSPC) == SPDK_BDEV_IO_STATUS_NVME_ERROR);
		CU_ASSERT(g_io->internal.error.nvme.cdw0 == 0);
		CU_ASSERT(g_io->internal.error.nvme.sct == SPDK_NVME_SCT_GENERIC);
		CU_ASSERT(g_io->internal.error.nvme.sc == SPDK_NVME_SC_CAPACITY_EXCEEDED);

		CU_ASSERT(ut_lvol_io_status(type, -EIO) == SPDK_BDEV_IO_STATUS_FAILED);
		CU_ASSERT(ut_lvol_io_status(type, -EINVAL) == SPDK_BDEV_IO_STATUS_FAILED);
		CU_ASSERT(ut_lvol_io_status(type, -ENOMEM) == SPDK_BDEV_IO_STATUS_NOMEM);
		CU_ASSERT(ut_lvol_io_status(type, 0) == SPDK_BDEV_IO_STATUS_SUCCESS);
	}

	for (i = 0; i < SPDK_COUNTOF(other_types); i++) {
		type = other_types[i];

		CU_ASSERT(ut_lvol_io_status(type, -EIO) == SPDK_BDEV_IO_STATUS_FAILED);
		CU_ASSERT(ut_lvol_io_status(type, -ENOMEM) == SPDK_BDEV_IO_STATUS_NOMEM);
		CU_ASSERT(ut_lvol_io_status(type, 0) == SPDK_BDEV_IO_STATUS_SUCCESS);
	}

	CU_ASSERT(ut_lvol_io_status(SPDK_BDEV_IO_TYPE_UNMAP, -ENOSPC) ==
		  SPDK_BDEV_IO_STATUS_NVME_ERROR);
	CU_ASSERT(g_io->internal.error.nvme.cdw0 == 0);
	CU_ASSERT(g_io->internal.error.nvme.sct == SPDK_NVME_SCT_GENERIC);
	CU_ASSERT(g_io->internal.error.nvme.sc == SPDK_NVME_SC_CAPACITY_EXCEEDED);

	free(g_io);
	g_io = NULL;
	free(g_lvol);
	g_lvol = NULL;
}

static void
ut_vbdev_lvol_submit_request(void)
{
	struct spdk_lvol request_lvol = {};
	g_io = calloc(1, sizeof(struct spdk_bdev_io));
	SPDK_CU_ASSERT_FATAL(g_io != NULL);
	g_io->bdev = &g_bdev;

	g_io->type = SPDK_BDEV_IO_TYPE_READ;
	g_bdev.ctxt = &request_lvol;
	vbdev_lvol_submit_request(g_ch, g_io);

	free(g_io);
}

static void
ut_lvs_rename(void)
{
	int rc = 0;
	int sz = 10;
	struct spdk_lvol_store *lvs;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "old_lvs_name", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);

	lvs = g_lvol_store;
	g_lvol_store = NULL;

	/* Successfully create lvol, which should be destroyed with lvs later */
	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol", sz, false, LVOL_CLEAR_WITH_DEFAULT, vbdev_lvol_create_complete,
			       NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvolerrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	/* Trying to rename lvs with lvols created */
	vbdev_lvs_rename(lvs, "new_lvs_name", lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT_STRING_EQUAL(lvs->name, "new_lvs_name");
	CU_ASSERT_STRING_EQUAL(TAILQ_FIRST(&g_lvol->bdev->aliases)->alias.name, "new_lvs_name/lvol");

	/* Trying to rename lvs with name already used by another lvs */
	/* This is a bdev_lvol test, so g_lvs_with_name_already_exists simulates
	 * existing lvs with name 'another_new_lvs_name' and this name in fact is not compared */
	g_lvs_with_name_already_exists = true;
	vbdev_lvs_rename(lvs, "another_new_lvs_name", lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EEXIST);
	CU_ASSERT_STRING_EQUAL(lvs->name, "new_lvs_name");
	CU_ASSERT_STRING_EQUAL(TAILQ_FIRST(&g_lvol->bdev->aliases)->alias.name, "new_lvs_name/lvol");
	g_lvs_with_name_already_exists = false;

	/* Unload lvol store */
	g_lvol_store = lvs;
	vbdev_lvs_destruct(g_lvol_store, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
}

static void
ut_lvol_seek(void)
{
	g_io = calloc(1, sizeof(struct spdk_bdev_io) + vbdev_lvs_get_ctx_size());
	SPDK_CU_ASSERT_FATAL(g_io != NULL);
	g_lvol = calloc(1, sizeof(struct spdk_lvol));
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	g_io->bdev = &g_bdev;
	g_io->bdev->ctxt = g_lvol;

	/* Data found */
	g_io->u.bdev.offset_blocks = 10;
	lvol_seek_data(g_lvol, g_io);
	CU_ASSERT(g_io->internal.status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(g_io->u.bdev.seek.offset == g_blob_allocated_io_unit_offset);

	/* Data not found */
	g_io->u.bdev.offset_blocks = 30;
	lvol_seek_data(g_lvol, g_io);
	CU_ASSERT(g_io->internal.status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(g_io->u.bdev.seek.offset == UINT64_MAX);

	/* Hole found */
	g_io->u.bdev.offset_blocks = 10;
	lvol_seek_hole(g_lvol, g_io);
	CU_ASSERT(g_io->internal.status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(g_io->u.bdev.seek.offset == 10);

	/* Hole not found */
	g_io->u.bdev.offset_blocks = 30;
	lvol_seek_hole(g_lvol, g_io);
	CU_ASSERT(g_io->internal.status == SPDK_BDEV_IO_STATUS_SUCCESS);
	CU_ASSERT(g_io->u.bdev.seek.offset == UINT64_MAX);

	free(g_io);
	free(g_lvol);
}

static void
ut_esnap_dev_create(void)
{
	struct spdk_lvol_store lvs = { 0 };
	struct spdk_lvol lvol = { 0 };
	struct spdk_blob blob = { 0 };
	const char uuid_str[SPDK_UUID_STRING_LEN] = "a27fd8fe-d4b9-431e-a044-271016228ce4";
	char bad_uuid_str[SPDK_UUID_STRING_LEN] = "a27fd8fe-d4b9-431e-a044-271016228ce4";
	char *unterminated;
	size_t len;
	struct spdk_bs_dev *bs_dev = NULL;
	int rc;

	ut_init_bdev("bdev0", uuid_str);

	/* NULL esnap_id */
	rc = vbdev_lvol_esnap_dev_create(&lvs, &lvol, &blob, NULL, 0, &bs_dev);
	CU_ASSERT(rc == -EINVAL);
	CU_ASSERT(bs_dev == NULL);

	/* Unterminated UUID: asan should catch reads past end of allocated buffer. */
	len = strlen(uuid_str);
	unterminated = calloc(1, len);
	SPDK_CU_ASSERT_FATAL(unterminated != NULL);
	memcpy(unterminated, uuid_str, len);
	rc = vbdev_lvol_esnap_dev_create(&lvs, &lvol, &blob, unterminated, len, &bs_dev);
	CU_ASSERT(rc == -EINVAL);
	CU_ASSERT(bs_dev == NULL);

	/* Invalid UUID but the right length is invalid */
	bad_uuid_str[2] = 'z';
	rc = vbdev_lvol_esnap_dev_create(&lvs, &lvol, &blob, bad_uuid_str, sizeof(uuid_str),
					 &bs_dev);
	CU_ASSERT(rc == -EINVAL);
	CU_ASSERT(bs_dev == NULL);

	/* Bdev not found */
	bad_uuid_str[2] = 'c';
	MOCK_SET(spdk_lvol_is_degraded, true);
	rc = vbdev_lvol_esnap_dev_create(&lvs, &lvol, &blob, bad_uuid_str, sizeof(uuid_str), &bs_dev);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(bs_dev != NULL);
	CU_ASSERT(bs_dev->destroy == bs_dev_degraded_destroy);
	bs_dev->destroy(bs_dev);

	/* Cannot get a claim */
	/* TODO: This suggests we need a way to wait for a claim to be available. */
	lvol_already_opened = true;
	MOCK_SET(spdk_lvol_is_degraded, true);
	rc = vbdev_lvol_esnap_dev_create(&lvs, &lvol, &blob, uuid_str, sizeof(uuid_str), &bs_dev);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(bs_dev != NULL);
	CU_ASSERT(bs_dev->destroy == bs_dev_degraded_destroy);
	bs_dev->destroy(bs_dev);

	/* Happy path */
	lvol_already_opened = false;
	MOCK_SET(spdk_lvol_is_degraded, false);
	rc = vbdev_lvol_esnap_dev_create(&lvs, &lvol, &blob, uuid_str, sizeof(uuid_str), &bs_dev);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(bs_dev != NULL);
	CU_ASSERT(bs_dev->destroy == ut_bs_dev_destroy);
	bs_dev->destroy(bs_dev);

	lvol_already_opened = false;
	free(unterminated);
	MOCK_CLEAR(spdk_lvol_is_degraded);
}

static void
ut_lvol_esnap_clone_bad_args(void)
{
	struct spdk_lvol_store *lvs;
	const char *esnap_uuid = "255f4236-9427-42d0-a9d1-aa17f37dd8db";
	const char *other_uuid = "255f4236-9427-42d0-a9f1-aa17f37dd8db";
	char *esnap_name = "esnap1";
	int rc;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);
	lvs = g_lvol_store;

	rc = spdk_uuid_parse(&g_bdev.uuid, esnap_uuid);
	CU_ASSERT(rc == 0);
	g_bdev.name = esnap_name;
	g_bdev.blocklen = 512;
	SPDK_CU_ASSERT_FATAL(SPDK_BS_PAGE_SIZE % g_bdev.blocklen == 0);
	g_bdev.blockcnt = 8192;

	/* Error when lvs is NULL */
	g_lvolerrno = 0xbad;
	vbdev_lvol_create_bdev_clone(esnap_uuid, NULL, "clone1", vbdev_lvol_create_complete, NULL);
	CU_ASSERT(g_lvolerrno == -EINVAL);

	/* Error when the bdev does not exist */
	g_lvolerrno = 0xbad;
	vbdev_lvol_create_bdev_clone(other_uuid, lvs, "clone1", vbdev_lvol_create_complete, NULL);
	CU_ASSERT(g_lvolerrno == -ENODEV);

	/* Success when creating by bdev UUID */
	g_lvolerrno = 0xbad;
	vbdev_lvol_create_bdev_clone(esnap_uuid, lvs, "clone1", vbdev_lvol_create_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);

	/* Success when creating by bdev name */
	g_lvolerrno = 0xbad;
	vbdev_lvol_create_bdev_clone(esnap_name, lvs, "clone2", vbdev_lvol_create_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);

	g_lvol_store = lvs;
	vbdev_lvs_destruct(g_lvol_store, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
}

static void
ut_lvol_shallow_copy(void)
{
	struct spdk_lvol_store *lvs;
	int sz = 10;
	int rc;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* Lvol store is successfully created */
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvol_store->bs_dev != NULL);
	lvs = g_lvol_store;

	/* Successful lvol create */
	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol_sc", sz, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete,
			       NULL);
	SPDK_CU_ASSERT_FATAL(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	CU_ASSERT(g_lvolerrno == 0);

	/* Shallow copy error with NULL lvol */
	rc = vbdev_lvol_shallow_copy(NULL, "", NULL, NULL, vbdev_lvol_shallow_copy_complete, NULL);
	CU_ASSERT(rc == -EINVAL);

	/* Shallow copy error with NULL bdev name */
	rc = vbdev_lvol_shallow_copy(g_lvol, NULL, NULL, NULL, vbdev_lvol_shallow_copy_complete, NULL);
	CU_ASSERT(rc == -EINVAL);

	/* Successful shallow copy */
	g_lvolerrno = -1;
	lvol_already_opened = false;
	rc = vbdev_lvol_shallow_copy(g_lvol, DEFAULT_BDEV_NAME, NULL, NULL,
				     vbdev_lvol_shallow_copy_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvolerrno == 0);

	/* Successful lvol destroy */
	vbdev_lvol_destroy(g_lvol, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol == NULL);

	/* Destroy lvol store */
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store == NULL);
}

static void
ut_lvol_set_external_parent(void)
{
	struct spdk_lvol_store lvs = { 0 };
	struct spdk_lvol lvol = { 0 };
	const char *esnap_uuid = "255f4236-9427-42d0-a9d1-aa17f37dd8db";
	const char *other_uuid = "255f4236-9427-42d0-a9f1-aa17f37dd8db";
	char *esnap_name = "esnap1";

	lvol.lvol_store = &lvs;

	ut_init_bdev(esnap_name, esnap_uuid);
	g_bdev.blocklen = 512;
	g_bdev.blockcnt = 8192;

	/* Error when the bdev does not exist */
	g_lvolerrno = 0xbad;
	vbdev_lvol_set_external_parent(&lvol, other_uuid, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -ENODEV);

	/* Success when setting parent by bdev UUID */
	g_lvolerrno = 0xbad;
	vbdev_lvol_set_external_parent(&lvol, esnap_uuid, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);

	/* Success when setting parent by bdev name */
	g_lvolerrno = 0xbad;
	vbdev_lvol_set_external_parent(&lvol, esnap_name, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);
}

/* Complete the create or load that g_lvs_op_defer kept in flight. */
static void
ut_lvs_op_complete_deferred(int lvserrno)
{
	spdk_lvs_op_with_handle_complete cb_fn = g_lvs_op_deferred_cb;

	SPDK_CU_ASSERT_FATAL(cb_fn != NULL);
	g_lvs_op_defer = false;
	g_lvs_op_deferred_cb = NULL;
	cb_fn(g_lvs_op_deferred_arg, g_lvs_op_deferred_lvs, lvserrno);
}

static void
ut_lvs_destruct_first(void)
{
	struct lvol_store_bdev *lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);

	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs_bdev->lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	g_lvol_store = NULL;
}

static void
ut_set_zero_on_allocate(bool value, int want_rc)
{
	struct vbdev_lvol_opts opts, cur;
	bool before;

	vbdev_lvol_get_opts(&cur);
	before = cur.zero_on_allocate;
	opts.zero_on_allocate = value;
	CU_ASSERT(vbdev_lvol_set_opts(&opts) == want_rc);
	vbdev_lvol_get_opts(&cur);
	CU_ASSERT(cur.zero_on_allocate == (want_rc == 0 ? value : before));
}

/*
 * zero_on_allocate applies to every store the module creates or loads, so a change is refused
 * with -EBUSY while a store exists, or a create or a load is in flight; setting the current
 * value is always accepted. Create and load (examine) pass the value to lib/lvol, and every
 * exit of a create or a load ends its "in flight" state.
 */
static void
ut_lvol_set_opts(void)
{
	struct vbdev_lvol_opts cur;
	int rc;

	vbdev_lvol_get_opts(&cur);
	CU_ASSERT(cur.zero_on_allocate == false);
	SPDK_CU_ASSERT_FATAL(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 0);
	g_num_lvols = 0;

	/* No store: changes are accepted. */
	ut_set_zero_on_allocate(true, 0);
	ut_set_zero_on_allocate(false, 0);
	ut_set_zero_on_allocate(true, 0);

	/* Create passes the value; with the store present only the same value is accepted. */
	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_lvs_init_zero_on_alloc = false;
	g_lvol_store = NULL;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvs_init_zero_on_alloc == true);
	CU_ASSERT(g_lvs_inflight == 0);
	ut_set_zero_on_allocate(false, -EBUSY);
	ut_set_zero_on_allocate(true, 0);
	ut_lvs_destruct_first();
	ut_set_zero_on_allocate(false, 0);

	/* A create in flight. */
	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_lvs_op_defer = true;
	g_lvs_init_zero_on_alloc = true;
	g_lvol_store = NULL;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(g_lvs_init_zero_on_alloc == false);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 1);
	ut_set_zero_on_allocate(true, -EBUSY);
	ut_set_zero_on_allocate(false, 0);
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(!TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 0);
	ut_set_zero_on_allocate(true, -EBUSY);
	ut_lvs_destruct_first();

	/* Creates that fail, before and in their completion, leave nothing in flight. */
	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	lvol_store_initialize_fail = true;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc != 0);
	lvol_store_initialize_fail = false;
	CU_ASSERT(g_lvs_inflight == 0);
	lvol_store_initialize_cb_fail = true;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno != 0);
	lvol_store_initialize_cb_fail = false;
	CU_ASSERT(g_lvs_inflight == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	ut_set_zero_on_allocate(true, 0);

	/* A load (examine) in flight; the load passes the value. */
	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_lvs_op_defer = true;
	g_lvs_load_zero_on_alloc = false;
	g_lvserrno = 0;
	g_examine_done = false;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvs_load_zero_on_alloc == true);
	CU_ASSERT(g_examine_done == false);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 1);
	ut_set_zero_on_allocate(false, -EBUSY);
	ut_set_zero_on_allocate(true, 0);
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;
	CU_ASSERT(!TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 0);
	ut_set_zero_on_allocate(false, -EBUSY);
	ut_lvs_destruct_first();

	/* Loads that fail, in lib/lvol or on the claim, leave nothing in flight. */
	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_lvserrno = -1;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;
	CU_ASSERT(g_lvs_inflight == 0);
	g_lvserrno = 0;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvs_inflight == 1);
	lvol_already_opened = true;
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 0);
	lvol_already_opened = false;

	ut_set_zero_on_allocate(false, 0);
	g_lvol_store = NULL;
}

static struct spdk_lvol_store *
ut_lvs_create_with_lvol(void)
{
	struct spdk_lvol_store *lvs;
	int rc;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	lvol_already_opened = false;
	g_lvserrno = -1;
	g_lvol_store = NULL;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	lvs = g_lvol_store;
	g_lvol_store = NULL;

	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvolerrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);

	return lvs;
}

/*
 * vbdev_lvs_unload_ext() with abandon abandons the store first, before its lvol bdev is
 * unregistered and its lvol closed, then unloads it; without abandon, and through
 * vbdev_lvs_unload(), the unload is a normal one. A store that is not loaded, or that is
 * already being removed, is not touched.
 */
static void
ut_lvs_unload_abandon(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol_store unknown = {};
	struct lvol_store_bdev *lvs_bdev;
	int i;

	for (i = 0; i < 3; i++) {
		lvs = ut_lvs_create_with_lvol();
		g_lvs_set_abandoned_count = 0;
		g_lvs_abandoned = NULL;
		g_lvs_unload_abandoned = (i != 0);
		g_lvol_close_count = 0;
		g_lvol_close_abandoned = (i != 0);
		g_lvserrno = -1;
		if (i == 2) {
			vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
		} else {
			vbdev_lvs_unload_ext(lvs, i == 0, lvol_store_op_complete, NULL);
		}
		CU_ASSERT(g_lvserrno == 0);
		CU_ASSERT(g_lvs_set_abandoned_count == (i == 0 ? 1 : 0));
		/* With abandon, the lvol was closed with its store already abandoned. */
		CU_ASSERT(g_lvol_close_count == 1);
		CU_ASSERT(g_lvol_close_abandoned == (i == 0));
		CU_ASSERT(g_lvs_unload_abandoned == (i == 0));
		CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	}

	g_lvs_set_abandoned_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_unload_ext(&unknown, true, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == -ENODEV);
	CU_ASSERT(g_lvs_set_abandoned_count == 0);

	/*
	 * A store whose removal is in progress (a normal unload or a hot-remove that waits for
	 * its lvols to close) gets -ENODEV and is not abandoned: lib/lvol may free it at any
	 * time from then on.
	 */
	lvs = ut_lvs_create_with_lvol();
	lvs_bdev = vbdev_get_lvs_bdev_by_lvs(lvs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	lvs_bdev->removal_in_progress = true;
	g_lvs_set_abandoned_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_unload_ext(lvs, true, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == -ENODEV);
	CU_ASSERT(g_lvs_set_abandoned_count == 0);
	lvs_bdev->removal_in_progress = false;
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * A store that examine loaded but cannot claim or track is abandoned before it is unloaded:
 * this process never used it (and the claim failed because another module claimed the base),
 * so its unload must not write the used masks and clean=1 to it. A load that lib/lvol fails
 * was already abandoned and unloaded there; a successful examine abandons nothing.
 */
static void
ut_lvol_examine_failure_abandons(void)
{
	int num_lvols = g_num_lvols;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_num_lvols = 1;
	g_lvolerrno = 0;
	g_lvol_open_enomem = -1;
	lvol_already_opened = false;
	g_examine_done = false;

	/* The claim fails: the load completes once another module holds the base. */
	g_lvs_set_abandoned_count = 0;
	g_lvs_abandoned = NULL;
	g_lvs_unload_abandoned = false;
	g_lvserrno = 0;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_examine_done == false);
	lvol_already_opened = true;
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;
	CU_ASSERT(g_lvs_set_abandoned_count == 1);
	CU_ASSERT(g_lvs_unload_abandoned);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 0);
	lvol_already_opened = false;

	/* The allocation of the store's lvs_bdev fails, after the claim. */
	g_lvs_set_abandoned_count = 0;
	g_lvs_abandoned = NULL;
	g_lvs_unload_abandoned = false;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_examine_done == false);
	MOCK_SET(calloc, NULL);
	ut_lvs_op_complete_deferred(0);
	MOCK_CLEAR(calloc);
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;
	CU_ASSERT(g_lvs_set_abandoned_count == 1);
	CU_ASSERT(g_lvs_unload_abandoned);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 0);
	lvol_already_opened = false;

	/* lib/lvol fails the load. */
	g_lvs_set_abandoned_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;
	CU_ASSERT(g_lvs_set_abandoned_count == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/* The examine succeeds. */
	g_lvserrno = 0;
	g_registered_bdevs = 0;
	vbdev_lvs_examine_disk(&g_bdev);
	ut_lvs_examine_check(true);
	CU_ASSERT(g_lvs_set_abandoned_count == 0);
	vbdev_lvs_destruct(g_lvol_store, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	g_lvol_store = NULL;
	lvol_already_opened = false;
	g_num_lvols = num_lvols;
}

static void
ut_reset_unload_faults(void)
{
	g_lvol_close_rc = 0;
	g_lvol_close_fail_count = 0;
	g_lvs_unload_refuse_rc = 0;
	g_lvs_unload_refuse_count = 0;
	g_lvs_unload_rc = 0;
	g_bs_bdev_claim_rc = 0;
	g_lvs_destroy_rc = 0;
	g_lvs_destroy_refuse_count = 0;
	g_bdev_unregister_model_busy = false;
	g_bdev_unregister_busy_count = 0;
	g_bdev_unregister_defer = false;
	CU_ASSERT(g_bdev_unregister_deferred == NULL);
	g_lvs_unload_precheck = false;
	g_lvs_unload_defer = false;
	CU_ASSERT(g_lvs_unload_deferred_cb == NULL);
	g_lvol_close_defer = false;
	CU_ASSERT(g_lvol_closes_deferred_count == 0);
	g_lvol_destroy_defer = false;
	CU_ASSERT(g_lvol_destroy_deferred.lvol == NULL);
	g_lvol_destroy_rc = 0;
}

/*
 * The hot-remove of a store's base tears the store down even when the close of its lvol fails
 * (a dirty blob whose md save fails on the failing base): the failed close closed the lvol.
 */
static void
ut_lvol_hotremove_close_fails(void)
{
	struct spdk_lvol *lvol;

	ut_lvs_create_with_lvol();
	lvol = g_lvol;
	SPDK_CU_ASSERT_FATAL(lvol->bdev != NULL);
	g_lvol_close_rc = -EIO;
	g_lvol_close_fail_count = 1;
	g_destruct_done_rc = 0;
	g_lvs_unload_count = 0;

	vbdev_lvs_hotremove_cb(&g_bdev);
	CU_ASSERT(g_destruct_done_rc == -EIO);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_unload_faults();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * An unload that lib/lvol refuses (-EBUSY or -ENOMEM: the store is still loaded) is reported
 * to the caller, and the store stays: its lvs_bdev is kept, no longer marked as being removed,
 * found by the lookups again, and a later unload goes through. Its lvol bdev is gone by then,
 * so a rename of the store changes the alias of the lvols that have a bdev only.
 */
static void
ut_lvs_unload_refused(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol, *lvol2;
	struct lvol_store_bdev *lvs_bdev;
	char uuid_str[SPDK_UUID_STRING_LEN];
	const int refusals[] = { -EBUSY, -ENOMEM };
	size_t i;
	int rc;

	for (i = 0; i < SPDK_COUNTOF(refusals); i++) {
		lvs = ut_lvs_create_with_lvol();
		lvol = g_lvol;
		spdk_uuid_fmt_lower(uuid_str, sizeof(uuid_str), &lvs->uuid);
		g_lvs_unload_refuse_rc = refusals[i];
		g_lvs_unload_refuse_count = 1;
		g_lvs_unload_count = 0;
		g_lvserrno = -1;

		vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
		CU_ASSERT(g_lvserrno == refusals[i]);
		CU_ASSERT(g_lvs_unload_count == 1);
		lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
		SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
		CU_ASSERT(lvs_bdev->lvs == lvs);
		CU_ASSERT(!lvs_bdev->removal_in_progress);
		CU_ASSERT(lvs_bdev->req == NULL);
		CU_ASSERT(vbdev_get_lvs_bdev_by_lvs(lvs) == lvs_bdev);
		CU_ASSERT(vbdev_lvol_store_first() == lvs_bdev);
		CU_ASSERT(vbdev_get_lvol_store_by_name("lvs") == lvs);
		CU_ASSERT(vbdev_get_lvol_store_by_uuid(uuid_str) == lvs);
		CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol);
		CU_ASSERT(lvol->ref_count == 0);
		CU_ASSERT(lvol->bdev == NULL);

		/* A new lvol, with a bdev, next to the closed one; then a rename of the store */
		g_lvolerrno = -1;
		rc = vbdev_lvol_create(lvs, "lvol2", 10, false, LVOL_CLEAR_WITH_DEFAULT,
				       vbdev_lvol_create_complete, NULL);
		CU_ASSERT(rc == 0);
		CU_ASSERT(g_lvolerrno == 0);
		SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
		lvol2 = g_lvol;
		SPDK_CU_ASSERT_FATAL(lvol2->bdev != NULL);
		g_lvserrno = -1;
		vbdev_lvs_rename(lvs, "lvs_renamed", lvol_store_op_complete, NULL);
		CU_ASSERT(g_lvserrno == 0);
		CU_ASSERT_STRING_EQUAL(lvs->name, "lvs_renamed");
		CU_ASSERT_STRING_EQUAL(TAILQ_FIRST(&lvol2->bdev->aliases)->alias.name,
				       "lvs_renamed/lvol2");
		CU_ASSERT(lvol->bdev == NULL);

		g_lvserrno = -1;
		vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
		CU_ASSERT(g_lvserrno == 0);
		CU_ASSERT(g_lvs_unload_count == 2);
		CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	}

	ut_reset_unload_faults();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * A create whose claim of the base fails, or whose lvs_bdev cannot be allocated, unloads the
 * store it just created (a normal unload: this process created it), then fails with the
 * original error and no store. The blobstore's device is destroyed by that unload, not before
 * it under the live store. A refused unload is retried after 10 ms.
 */
static void
ut_lvs_create_claim_fails(void)
{
	int rc;

	/* The claim fails; the unload is refused once */
	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_bs_bdev_claim_rc = -EPERM;
	g_lvs_unload_refuse_rc = -EBUSY;
	g_lvs_unload_refuse_count = 1;
	g_bs_dev_destroy_count = 0;
	g_lvs_unload_count = 0;
	g_lvs_unload_bs_dev_destroys = -1;
	g_lvserrno = -1;
	g_lvol_store = NULL;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvs_unload_bs_dev_destroys == 0);
	CU_ASSERT(g_bs_dev_destroy_count == 0);
	/* Not over before the store is unloaded */
	CU_ASSERT(g_lvserrno == -1);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 2);
	CU_ASSERT(g_lvs_unload_bs_dev_destroys == 0);
	CU_ASSERT(g_bs_dev_destroy_count == 1);
	CU_ASSERT(g_lvserrno == -EPERM);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 0);
	ut_reset_unload_faults();

	/* The allocation of the lvs_bdev fails, after the claim */
	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_bs_dev_destroy_count = 0;
	g_lvs_unload_count = 0;
	g_lvs_unload_bs_dev_destroys = -1;
	g_lvserrno = -1;
	g_lvs_op_defer = true;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	MOCK_SET(calloc, NULL);
	ut_lvs_op_complete_deferred(0);
	MOCK_CLEAR(calloc);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvs_unload_bs_dev_destroys == 0);
	CU_ASSERT(g_bs_dev_destroy_count == 1);
	CU_ASSERT(g_lvserrno == -ENOMEM);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 0);

	lvol_already_opened = false;
}

/*
 * An lvol close that fails with -ENOMEM during an unload leaves the lvol open (lib/lvol keeps
 * it open, and a retry is legal) and its bdev gone: the module retries the close every 10 ms
 * until it succeeds, then unloads the store and calls back.
 */
static void
ut_lvs_unload_close_enomem_retry(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol, *lvol2;
	struct lvol_store_bdev *lvs_bdev;
	int rc;

	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	g_lvol_close_rc = -ENOMEM;
	g_lvol_close_fail_count = 2;
	g_lvol_close_count = 0;
	g_lvs_unload_count = 0;
	g_lvserrno = -1;

	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == -1);
	CU_ASSERT(g_lvol_close_count == 1);
	CU_ASSERT(lvol->ref_count == 1);
	CU_ASSERT(lvol->bdev == NULL);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	CU_ASSERT(lvs_bdev->removal_in_progress);

	/* Nothing before the retry is due */
	poll_threads();
	CU_ASSERT(g_lvol_close_count == 1);

	/* The first retry fails with -ENOMEM again */
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvol_close_count == 2);
	CU_ASSERT(lvol->ref_count == 1);
	CU_ASSERT(g_lvs_unload_count == 0);
	CU_ASSERT(g_lvserrno == -1);

	/* The second closes the lvol, and the store unloads */
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvol_close_count == 3);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/* Nothing left pending */
	spdk_delay_us(100 * 1000);
	poll_threads();
	CU_ASSERT(g_lvol_close_count == 3);

	/* Two lvols whose closes fail: one pending retry for the store closes both */
	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	rc = vbdev_lvol_create(lvs, "lvol2", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol2 = g_lvol;
	g_lvol_close_rc = -ENOMEM;
	g_lvol_close_fail_count = 2;
	g_lvol_close_count = 0;
	g_lvs_unload_count = 0;
	g_lvserrno = -1;

	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol_close_count == 2);
	CU_ASSERT(lvol->ref_count == 1 && lvol->bdev == NULL);
	CU_ASSERT(lvol2->ref_count == 1 && lvol2->bdev == NULL);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	CU_ASSERT(lvs_bdev->close_retry_poller != NULL);
	CU_ASSERT(g_lvserrno == -1);

	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvol_close_count == 4);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	spdk_delay_us(100 * 1000);
	poll_threads();
	CU_ASSERT(g_lvol_close_count == 4);

	ut_reset_unload_faults();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * A store whose removal is in progress may already be freed by lib/lvol (spdk_lvs_unload()
 * frees it before its blobstore unload ends): the store iteration (bdev_lvol_get_lvstores and
 * bdev_lvol_get_lvols list through it) and the lookups by name and uuid skip it.
 */
static void
ut_lvs_removal_hidden(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol_store gone_lvs = {};
	struct lvol_store_bdev gone = {};
	struct lvol_store_bdev *lvs_bdev;
	char uuid_str[SPDK_UUID_STRING_LEN];
	char gone_uuid_str[SPDK_UUID_STRING_LEN];

	lvs = ut_lvs_create_with_lvol();
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	spdk_uuid_fmt_lower(uuid_str, sizeof(uuid_str), &lvs->uuid);

	/* An entry being removed, ahead of the live store, then behind it */
	snprintf(gone_lvs.name, sizeof(gone_lvs.name), "gone");
	spdk_uuid_generate(&gone_lvs.uuid);
	spdk_uuid_fmt_lower(gone_uuid_str, sizeof(gone_uuid_str), &gone_lvs.uuid);
	gone.lvs = &gone_lvs;
	gone.removal_in_progress = true;
	TAILQ_INSERT_HEAD(&g_spdk_lvol_pairs, &gone, lvol_stores);
	CU_ASSERT(vbdev_lvol_store_first() == lvs_bdev);
	CU_ASSERT(vbdev_lvol_store_next(lvs_bdev) == NULL);
	CU_ASSERT(vbdev_get_lvol_store_by_name("gone") == NULL);
	CU_ASSERT(vbdev_get_lvol_store_by_uuid(gone_uuid_str) == NULL);
	CU_ASSERT(vbdev_get_lvol_store_by_name("lvs") == lvs);
	CU_ASSERT(vbdev_get_lvol_store_by_uuid(uuid_str) == lvs);
	TAILQ_REMOVE(&g_spdk_lvol_pairs, &gone, lvol_stores);
	TAILQ_INSERT_TAIL(&g_spdk_lvol_pairs, &gone, lvol_stores);
	CU_ASSERT(vbdev_lvol_store_first() == lvs_bdev);
	CU_ASSERT(vbdev_lvol_store_next(lvs_bdev) == NULL);
	CU_ASSERT(vbdev_get_lvol_store_by_name("gone") == NULL);
	TAILQ_REMOVE(&g_spdk_lvol_pairs, &gone, lvol_stores);

	/* The live store, while its unload waits for the retry of a close */
	g_lvol_close_rc = -ENOMEM;
	g_lvol_close_fail_count = 1;
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(lvs_bdev->removal_in_progress);
	CU_ASSERT(vbdev_lvol_store_first() == NULL);
	CU_ASSERT(vbdev_get_lvol_store_by_name("lvs") == NULL);
	CU_ASSERT(vbdev_get_lvol_store_by_uuid(uuid_str) == NULL);
	CU_ASSERT(vbdev_get_lvs_bdev_by_lvs(lvs) == NULL);

	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_unload_faults();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * A hot-remove of the base retries a refused unload every 10 ms until the store is gone: the
 * base is going away and must be released. That holds also when the refused removal is not
 * the hot-remove's own: here an unload that was in progress when the base went away.
 */
static void
ut_lvol_hotremove_refused_retry(void)
{
	struct spdk_lvol_store *lvs;
	struct lvol_store_bdev *lvs_bdev;

	/* The hot-remove's own unload is refused twice */
	ut_lvs_create_with_lvol();
	g_lvs_unload_refuse_rc = -EBUSY;
	g_lvs_unload_refuse_count = 2;
	g_lvs_unload_count = 0;
	vbdev_lvs_hotremove_cb(&g_bdev);
	CU_ASSERT(g_lvs_unload_count == 1);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	CU_ASSERT(!lvs_bdev->removal_in_progress);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 1);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 2);
	CU_ASSERT(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 3);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	/* Nothing left pending */
	spdk_delay_us(100 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 3);

	/* The base goes away during an unload, which is then refused */
	lvs = ut_lvs_create_with_lvol();
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	g_lvol_close_rc = -ENOMEM;
	g_lvol_close_fail_count = 1;
	g_lvs_unload_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(lvs_bdev->removal_in_progress);
	vbdev_lvs_hotremove_cb(&g_bdev);
	CU_ASSERT(g_lvs_unload_count == 0);
	g_lvs_unload_refuse_rc = -ENOMEM;
	g_lvs_unload_refuse_count = 1;
	spdk_delay_us(10 * 1000);
	poll_threads();
	/* The close retry closed the lvol; the unload was refused, and reported to its caller */
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvserrno == -ENOMEM);
	CU_ASSERT(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 2);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/*
	 * The store is unloaded by another path while the hot-remove's retry is pending: the
	 * retry is cancelled with the store (ASAN reports a use after free otherwise).
	 */
	lvs = ut_lvs_create_with_lvol();
	g_lvs_unload_refuse_rc = -EBUSY;
	g_lvs_unload_refuse_count = 1;
	g_lvs_unload_count = 0;
	vbdev_lvs_hotremove_cb(&g_bdev);
	CU_ASSERT(g_lvs_unload_count == 1);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	CU_ASSERT(lvs_bdev->unload_retry_poller != NULL);
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvs_unload_count == 2);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	spdk_delay_us(100 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 2);

	/*
	 * Out of memory at the hot-remove: neither the removal nor its retry can be allocated.
	 * The store stays loaded and listed, marked as losing its base, and can be unloaded later.
	 */
	lvs = ut_lvs_create_with_lvol();
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	g_lvs_unload_count = 0;
	MOCK_SET(calloc, NULL);
	vbdev_lvs_hotremove_cb(&g_bdev);
	MOCK_CLEAR(calloc);
	CU_ASSERT(g_lvs_unload_count == 0);
	CU_ASSERT(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
	CU_ASSERT(lvs_bdev->base_removed);
	CU_ASSERT(!lvs_bdev->removal_in_progress);
	CU_ASSERT(lvs_bdev->req == NULL);
	CU_ASSERT(lvs_bdev->unload_retry_poller == NULL);
	CU_ASSERT(vbdev_get_lvol_store_by_name("lvs") == lvs);
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_unload_faults();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * bdev_lvol_delete of an lvol whose close fails (not with -ENOMEM) still deletes it: the
 * close closed the lvol and its bdev is gone, so the module goes on with spdk_lvol_destroy()
 * (on a failing base, lib/lvol removes the lvol even when its blob delete fails). A close that
 * fails with -ENOMEM keeps the lvol open, and the delete fails; a retried delete then closes
 * the lvol, which has no bdev anymore, directly.
 */
static void
ut_lvol_destroy_close_fails(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	int rc;

	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	g_lvol_close_rc = -EIO;
	g_lvol_close_fail_count = 1;
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&lvs->lvols));

	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol2", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvolerrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol = g_lvol;
	g_lvol_close_rc = -ENOMEM;
	g_lvol_close_fail_count = 1;
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -ENOMEM);
	CU_ASSERT(lvol->ref_count == 1);
	CU_ASSERT(lvol->bdev == NULL);
	CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol);

	g_lvol_close_count = 0;
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvol_close_count == 1);
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&lvs->lvols));

	ut_lvs_destruct_first();
	ut_reset_unload_faults();
	g_lvol = NULL;
}

/*
 * A store removal skips the lvols that are closed already, such as one whose bdev was
 * unregistered and whose close failed: it is closed, and its bdev is gone.
 */
static void
ut_lvs_remove_skips_closed_lvol(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol1, *lvol2;
	int rc;

	lvs = ut_lvs_create_with_lvol();
	lvol1 = g_lvol;
	rc = vbdev_lvol_create(lvs, "lvol2", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol2 = g_lvol;

	/* lvol1's bdev goes away, and its close fails */
	g_lvol_close_rc = -EIO;
	g_lvol_close_fail_count = 1;
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol1->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -EIO);
	CU_ASSERT(lvol1->ref_count == 0);
	CU_ASSERT(lvol1->bdev == NULL);
	CU_ASSERT(lvol2->ref_count == 1);

	g_lvol_close_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	/* lvol2 only */
	CU_ASSERT(g_lvol_close_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_unload_faults();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * During shutdown, a refused unload (-EBUSY or -ENOMEM) is retried every 10 ms instead of
 * dropping the store: by the module's fini (stores without open lvols), and by the unregister
 * of the last lvol bdev of a store.
 */
static void
ut_bdev_finish_unload_refused(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct lvol_store_bdev *lvs_bdev;
	int rc;

	/* fini, a store without lvols */
	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	g_lvol_store = NULL;
	g_lvs_unload_refuse_rc = -EBUSY;
	g_lvs_unload_refuse_count = 1;
	g_lvs_unload_count = 0;
	g_fini_start_done_count = 0;
	vbdev_lvs_fini_start();
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_fini_start_done_count == 0);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	/* Still being removed: nothing else may start its removal meanwhile */
	CU_ASSERT(lvs_bdev->removal_in_progress);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 2);
	CU_ASSERT(g_fini_start_done_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	g_shutdown_started = false;

	/* The unregister of the last lvol bdev of a store during shutdown */
	ut_lvs_create_with_lvol();
	lvol = g_lvol;
	g_fini_start_done_count = 0;
	vbdev_lvs_fini_start();
	/* Skipped: its lvol is open */
	CU_ASSERT(g_fini_start_done_count == 1);
	g_lvs_unload_refuse_rc = -ENOMEM;
	g_lvs_unload_refuse_count = 1;
	g_lvs_unload_count = 0;
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvolerrno == -1);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	/* Still being removed: nothing else may start its removal meanwhile */
	CU_ASSERT(lvs_bdev->removal_in_progress);
	CU_ASSERT(vbdev_lvol_store_first() == NULL);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 2);
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/*
	 * During shutdown, the close of the last lvol of a store that is being unloaded already
	 * leaves the unload to that removal: one unload, not two.
	 */
	lvs = ut_lvs_create_with_lvol();
	g_lvs_unload_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	g_shutdown_started = false;
	ut_reset_unload_faults();
	g_lvol = NULL;
}

/*
 * During shutdown, the close of the last lvol bdev of a store unloads the store, and lib/lvol
 * frees the store's lvols before it reports the unload's result. An unload that reports -EIO
 * (the clean state was not written: the base failed) does not fail the bdev's destruct: the bdev
 * is unregistered and its lvol closed. lib/bdev reads the name of a bdev whose destruct reports
 * an error, and an lvol bdev's name is its lvol's unique_id, freed by then.
 */
static void
ut_bdev_finish_unload_error(void)
{
	struct spdk_lvol *lvol;

	ut_lvs_create_with_lvol();
	lvol = g_lvol;
	g_fini_start_done_count = 0;
	vbdev_lvs_fini_start();
	/* Skipped: its lvol is open */
	CU_ASSERT(g_fini_start_done_count == 1);
	g_lvs_unload_rc = -EIO;
	g_lvs_unload_count = 0;
	g_destruct_done_rc = -1;
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_destruct_done_rc == 0);
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/* The same with the blobstore unload in flight when the bdev's close completes */
	ut_lvs_create_with_lvol();
	lvol = g_lvol;
	g_lvs_unload_defer = true;
	g_lvs_unload_count = 0;
	g_destruct_done_rc = -1;
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvs_unload_count == 1);
	/* Not before the store is unloaded: its base is still claimed */
	CU_ASSERT(g_lvolerrno == -1);
	ut_lvs_unload_complete();
	CU_ASSERT(g_destruct_done_rc == 0);
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	g_shutdown_started = false;
	ut_reset_unload_faults();
	g_lvol = NULL;
}

/*
 * A delete during shutdown (a bdev_lvol_delete the RPC server answers while the subsystems' fini
 * runs) is refused: its bdev unregister would close the store's last open lvol, that close
 * unloads the store and frees its lvols, and the delete would go on with the freed lvol. The
 * lvol stays; the bdev layer's finish then closes it and unloads the store.
 */
static void
ut_lvol_destroy_at_shutdown(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;

	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	g_fini_start_done_count = 0;
	vbdev_lvs_fini_start();
	/* Skipped: its lvol is open */
	CU_ASSERT(g_fini_start_done_count == 1);
	g_lvs_unload_count = 0;
	g_lvol_close_count = 0;
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -ESHUTDOWN);
	CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol);
	CU_ASSERT(lvol->ref_count == 1);
	SPDK_CU_ASSERT_FATAL(lvol->bdev != NULL);
	CU_ASSERT(g_lvol_close_count == 0);
	CU_ASSERT(g_lvs_unload_count == 0);

	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	g_shutdown_started = false;
	ut_reset_unload_faults();
	g_lvol = NULL;
}

/*
 * During shutdown, the close of an lvol bdev that is not its store's last fails with -EIO (its
 * blob's metadata write failed on a failing base): lib/lvol closed the lvol anyway, and the bdev
 * is unregistered, so its destruct reports 0 (lib/bdev's spdk_bdev_finish() removes a bdev whose
 * destruct failed from its list a second time). After -ENOMEM the lvol is still open: that
 * destruct fails.
 */
static void
ut_bdev_finish_close_error(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol1, *lvol2;
	int rc;

	lvs = ut_lvs_create_with_lvol();
	lvol1 = g_lvol;
	g_lvolerrno = -1;
	rc = vbdev_lvol_create(lvs, "lvol2", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvolerrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol2 = g_lvol;
	g_fini_start_done_count = 0;
	vbdev_lvs_fini_start();
	/* Skipped: its lvols are open */
	CU_ASSERT(g_fini_start_done_count == 1);

	g_lvol_close_rc = -EIO;
	g_lvol_close_fail_count = 1;
	g_lvs_unload_count = 0;
	g_destruct_done_rc = -1;
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol1->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_destruct_done_rc == 0);
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(lvol1->ref_count == 0);
	CU_ASSERT(lvol2->ref_count == 1);
	CU_ASSERT(g_lvs_unload_count == 0);

	g_lvol_close_rc = -ENOMEM;
	g_lvol_close_fail_count = 1;
	g_destruct_done_rc = -1;
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol2->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_destruct_done_rc == -ENOMEM);
	CU_ASSERT(g_lvolerrno == -ENOMEM);
	CU_ASSERT(lvol2->ref_count == 1);
	CU_ASSERT(lvol2->bdev == NULL);
	CU_ASSERT(g_lvs_unload_count == 0);

	/* The store's removal closes lvol2 and unloads it */
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	g_shutdown_started = false;
	ut_reset_unload_faults();
	g_lvol = NULL;
}

/*
 * The unload after a failed examine (here the claim of the base fails) retries a refusal every
 * 10 ms; the examine is over only once the store is unloaded.
 */
static void
ut_lvol_examine_failure_unload_refused(void)
{
	int num_lvols = g_num_lvols;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_num_lvols = 1;
	g_lvolerrno = 0;
	g_lvserrno = 0;
	g_lvol_open_enomem = -1;
	g_examine_done = false;
	g_bs_bdev_claim_rc = -EPERM;
	g_lvs_unload_refuse_rc = -ENOMEM;
	g_lvs_unload_refuse_count = 1;
	g_lvs_unload_count = 0;

	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_examine_done == false);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 2);
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 0);

	g_examine_done = false;
	g_num_lvols = num_lvols;
	ut_reset_unload_faults();
	g_lvol_store = NULL;
}

/*
 * An lvol whose close or delete is in flight already (a retried bdev_lvol_delete whose first
 * call is still running) cannot be deleted again: -EBUSY, with no second close and no second
 * spdk_lvol_destroy() (which would delete its blob twice).
 */
static void
ut_lvol_destroy_in_progress(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol, *lvol2;
	int rc;

	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	rc = vbdev_lvol_create(lvs, "lvol2", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol2 = g_lvol;

	/* lvol: its bdev is gone and it is closed, and its blob delete is in flight */
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(lvol->ref_count == 0 && lvol->bdev == NULL);
	lvol->action_in_progress = true;

	g_lvol_close_count = 0;
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -EBUSY);
	/* Not deleted again: still in the store (the stub of spdk_lvol_destroy() frees it) */
	SPDK_CU_ASSERT_FATAL(TAILQ_FIRST(&lvs->lvols) == lvol);
	CU_ASSERT(g_lvol_close_count == 0);

	/* lvol2: its close failed with -ENOMEM, and a close of it is in flight now */
	g_lvol_close_rc = -ENOMEM;
	g_lvol_close_fail_count = 1;
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol2->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -ENOMEM);
	CU_ASSERT(lvol2->ref_count == 1 && lvol2->bdev == NULL);
	lvol2->action_in_progress = true;

	g_lvol_close_count = 0;
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol2, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -EBUSY);
	CU_ASSERT(g_lvol_close_count == 0);
	CU_ASSERT(lvol2->ref_count == 1);
	SPDK_CU_ASSERT_FATAL(TAILQ_NEXT(lvol, link) == lvol2);

	/* Once those operations are over, both can be deleted */
	lvol->action_in_progress = false;
	lvol2->action_in_progress = false;
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol2, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&lvs->lvols));

	ut_lvs_destruct_first();
	ut_reset_unload_faults();
	g_lvol = NULL;
}

/*
 * vbdev_lvs_destruct() reports as an unload does, spdk_lvs_destroy() having the same contract:
 * -EIO (the blobstore destroy failed after lib/lvol freed the store; the base is released) is
 * final and the store forgotten; a refusal (-ENOMEM, or -EBUSY while an lvol has an operation
 * in flight, a bdev_lvol_delete) keeps the store, loaded and listed again. The destroy's loop
 * over the lvols leaves an lvol with an operation in flight alone.
 */
static void
ut_lvs_destroy_refused_or_final(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol, *lvol2;
	struct lvol_store_bdev *lvs_bdev;
	int rc;

	/* -EIO from lib/lvol, after it freed the store, is final */
	lvs = ut_lvs_create_with_lvol();
	g_lvs_destroy_rc = -EIO;
	g_lvs_destroy_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvs_destroy_count == 1);
	CU_ASSERT(g_lvserrno == -EIO);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	g_lvs_destroy_rc = 0;

	/* -ENOMEM from lib/lvol: refused, the store kept (its lvol was deleted on the way) */
	lvs = ut_lvs_create_with_lvol();
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	g_lvs_destroy_refuse_count = 1;
	g_lvs_destroy_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == -ENOMEM);
	CU_ASSERT(g_lvs_destroy_count == 1);
	SPDK_CU_ASSERT_FATAL(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
	CU_ASSERT(!lvs_bdev->removal_in_progress);
	CU_ASSERT(lvs_bdev->req == NULL);
	CU_ASSERT(vbdev_get_lvol_store_by_name("lvs") == lvs);
	CU_ASSERT(TAILQ_EMPTY(&lvs->lvols));
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvs_destroy_count == 2);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/* Every lvol is closed, but one has a delete in flight: refused, nothing touched */
	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);
	lvol->action_in_progress = true;
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	g_lvs_destroy_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EBUSY);
	/* lib/lvol's own pre-check refused */
	CU_ASSERT(g_lvs_destroy_count == 1);
	SPDK_CU_ASSERT_FATAL(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
	CU_ASSERT(!lvs_bdev->removal_in_progress);
	CU_ASSERT(lvs_bdev->req == NULL);
	CU_ASSERT(vbdev_get_lvol_store_by_name("lvs") == lvs);
	CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol);

	/* The delete is over: the destroy goes through */
	TAILQ_REMOVE(&lvs->lvols, lvol, link);
	free(lvol);
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvs_destroy_count == 2);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/*
	 * An open lvol and a closed one with a delete in flight: the loop deletes the open one,
	 * skips the other, and refuses.
	 */
	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	rc = vbdev_lvol_create(lvs, "lvol2", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol2 = g_lvol;
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol2->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);
	lvol2->action_in_progress = true;
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	g_lvol_close_count = 0;
	g_lvs_destroy_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EBUSY);
	CU_ASSERT(g_lvs_destroy_count == 0);
	/* lvol only */
	CU_ASSERT(g_lvol_close_count == 1);
	SPDK_CU_ASSERT_FATAL(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
	CU_ASSERT(!lvs_bdev->removal_in_progress);
	CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol2);
	CU_ASSERT(TAILQ_NEXT(lvol2, link) == NULL);

	/* The delete of lvol2 is over without removing it (it failed): the destroy goes through */
	lvol2->action_in_progress = false;
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_unload_faults();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * A store unload leaves an lvol without a bdev whose close is in flight already (a retried
 * bdev_lvol_delete's) to that close, instead of closing its blob a second time, and looks again
 * every 10 ms until that close is over.
 */
static void
ut_lvs_unload_close_in_flight(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct lvol_store_bdev *lvs_bdev;

	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	g_lvol_close_rc = -ENOMEM;
	g_lvol_close_fail_count = 1;
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -ENOMEM);
	CU_ASSERT(lvol->ref_count == 1 && lvol->bdev == NULL);
	/* A close of it is in flight */
	lvol->action_in_progress = true;

	g_lvol_close_count = 0;
	g_lvs_unload_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol_close_count == 0);
	CU_ASSERT(g_lvs_unload_count == 0);
	CU_ASSERT(g_lvserrno == -1);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	CU_ASSERT(lvs_bdev->removal_in_progress);

	/* Still in flight at the next look */
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvol_close_count == 0);
	CU_ASSERT(g_lvs_unload_count == 0);
	CU_ASSERT(g_lvserrno == -1);

	/* That close is over: the next look unloads the store */
	lvol->ref_count = 0;
	lvol->action_in_progress = false;
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvol_close_count == 0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_unload_faults();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * The close retry of an unload is cancelled once the removal stops looking at the lvols: when
 * it calls spdk_lvs_unload() (lib/lvol frees the lvs then, before the blobstore unload
 * completes), and when that unload is refused (the removal is over).
 */
static void
ut_lvs_unload_close_retry_cancelled(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol, *lvol2;
	struct lvol_store_bdev *lvs_bdev;
	int destroys, rc;

	/*
	 * lvol is open without a bdev (its close failed with -ENOMEM); the unload's close of it
	 * is in flight when the look is scheduled, and completes before the look is due.
	 */
	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	g_lvol_close_rc = -ENOMEM;
	g_lvol_close_fail_count = 1;
	spdk_bdev_unregister(lvol->bdev, vbdev_lvol_op_complete, NULL);
	SPDK_CU_ASSERT_FATAL(lvol->ref_count == 1 && lvol->bdev == NULL);

	g_lvol_close_defer = true;
	g_lvs_unload_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol_closes_deferred_count == 1);
	CU_ASSERT(lvs_bdev->close_retry_poller != NULL);

	/* The close completes: spdk_lvs_unload() frees the lvs, the blobstore unload is slow */
	g_lvs_unload_defer = true;
	destroys = g_bs_dev_destroy_count;
	ut_lvol_close_complete(lvol, 0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(lvs_bdev->close_retry_poller == NULL);
	CU_ASSERT(g_lvserrno == -1);
	/* Nothing looks at the freed lvs (ASAN would tell) */
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvserrno == -1);
	ut_lvs_unload_complete();
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_bs_dev_destroy_count == destroys + 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	ut_reset_unload_faults();

	/*
	 * lvol2 is open without a bdev, and a bdev_lvol_delete of it is closing it. The unload
	 * unregisters lvol's bdev, whose close is in flight, and schedules a look. The delete's
	 * close completes, its blob delete is in flight; then lvol's close completes, every lvol
	 * is closed, and lib/lvol refuses the unload (lvol2 is busy): the look goes too.
	 */
	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	rc = vbdev_lvol_create(lvs, "lvol2", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol2 = g_lvol;
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	g_lvol_close_rc = -ENOMEM;
	g_lvol_close_fail_count = 1;
	spdk_bdev_unregister(lvol2->bdev, vbdev_lvol_op_complete, NULL);
	SPDK_CU_ASSERT_FATAL(lvol2->ref_count == 1 && lvol2->bdev == NULL);

	g_lvol_close_defer = true;
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol2, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvol_closes_deferred_count == 1);

	g_lvs_unload_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvol_closes_deferred_count == 2);
	CU_ASSERT(lvs_bdev->removal_in_progress);
	CU_ASSERT(lvs_bdev->close_retry_poller != NULL);

	g_lvol_destroy_defer = true;
	ut_lvol_close_complete(lvol2, 0);
	CU_ASSERT(g_lvol_destroy_deferred.lvol == lvol2);

	g_lvs_unload_precheck = true;
	ut_lvol_close_complete(lvol, 0);
	CU_ASSERT(g_lvserrno == -EBUSY);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(!lvs_bdev->removal_in_progress);
	CU_ASSERT(lvs_bdev->req == NULL);
	CU_ASSERT(lvs_bdev->close_retry_poller == NULL);
	/* The removal is over: nothing happens 10 ms later */
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 1);

	/* The delete is over: a new unload goes through */
	ut_lvol_destroy_complete();
	CU_ASSERT(g_lvolerrno == 0);
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_unload_faults();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * An unload or a hot-remove while a bdev_lvol_delete is unregistering an lvol's bdev (lib/bdev
 * waits for the bdev's descriptors to close before its destruct, and answers the removal's own
 * spdk_bdev_unregister() with -EBUSY at once): the removal looks again every 10 ms, and unloads
 * the store once that delete is over, releasing the base.
 */
static void
ut_lvs_unload_lvol_delete_in_flight(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol;
	struct lvol_store_bdev *lvs_bdev;
	int hotremove, destroys;

	for (hotremove = 0; hotremove <= 1; hotremove++) {
		lvs = ut_lvs_create_with_lvol();
		lvol = g_lvol;
		lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
		SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);

		g_bdev_unregister_model_busy = true;
		g_bdev_unregister_defer = true;
		g_lvolerrno = -1;
		vbdev_lvol_destroy(lvol, vbdev_lvol_op_complete, NULL);
		CU_ASSERT(g_bdev_unregister_deferred == lvol->bdev);
		g_bdev_unregister_defer = false;

		destroys = g_bs_dev_destroy_count;
		g_lvs_unload_count = 0;
		g_lvserrno = -1;
		if (hotremove) {
			vbdev_lvs_hotremove_cb(&g_bdev);
			CU_ASSERT(lvs_bdev->base_removed);
		} else {
			vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
		}
		CU_ASSERT(g_bdev_unregister_busy_count == 1);
		CU_ASSERT(lvs_bdev->removal_in_progress);
		CU_ASSERT(lvs_bdev->close_retry_poller != NULL);

		/* Still unregistering at the next look */
		spdk_delay_us(10 * 1000);
		poll_threads();
		CU_ASSERT(g_lvs_unload_count == 0);
		CU_ASSERT(lvs_bdev->close_retry_poller != NULL);

		/* The delete goes on: destruct, close, delete */
		ut_bdev_unregister_resume();
		CU_ASSERT(g_lvolerrno == 0);
		CU_ASSERT(TAILQ_EMPTY(&lvs->lvols));
		CU_ASSERT(g_lvs_unload_count == 0);

		spdk_delay_us(10 * 1000);
		poll_threads();
		CU_ASSERT(g_lvs_unload_count == 1);
		CU_ASSERT(g_bs_dev_destroy_count == destroys + 1);
		CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
		if (!hotremove) {
			CU_ASSERT(g_lvserrno == 0);
		}

		ut_reset_unload_faults();
	}

	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * A store destroy while a bdev_lvol_delete is unregistering an lvol's bdev: the delete of that
 * lvol fails at once (-EBUSY from spdk_bdev_unregister()) and leaves it in the store, so the
 * destroy is refused with -EBUSY, the store kept, instead of picking that lvol again without
 * end. Once that delete is over, the destroy goes through. An lvol delete that fails but
 * removes the lvol (lib/lvol's forced removal) does not stop the destroy.
 */
static void
ut_lvs_destroy_lvol_delete_in_flight(void)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *lvol, *lvol2;
	struct lvol_store_bdev *lvs_bdev;
	int rc;

	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	rc = vbdev_lvol_create(lvs, "lvol2", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	CU_ASSERT(rc == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol != NULL);
	lvol2 = g_lvol;
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);

	g_bdev_unregister_model_busy = true;
	g_bdev_unregister_defer = true;
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_bdev_unregister_deferred == lvol->bdev);
	g_bdev_unregister_defer = false;

	g_lvs_destroy_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EBUSY);
	CU_ASSERT(g_bdev_unregister_busy_count == 1);
	CU_ASSERT(g_lvs_destroy_count == 0);
	SPDK_CU_ASSERT_FATAL(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
	CU_ASSERT(!lvs_bdev->removal_in_progress);
	CU_ASSERT(lvs_bdev->req == NULL);
	CU_ASSERT(vbdev_get_lvol_store_by_name("lvs") == lvs);
	CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol);
	CU_ASSERT(TAILQ_NEXT(lvol, link) == lvol2);

	/* The delete goes on and removes lvol; then the destroy goes through */
	ut_bdev_unregister_resume();
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(TAILQ_FIRST(&lvs->lvols) == lvol2);
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvs_destroy_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	ut_reset_unload_faults();

	/* Every lvol delete fails, but lib/lvol removes the lvol anyway: the destroy goes on */
	lvs = ut_lvs_create_with_lvol();
	rc = vbdev_lvol_create(lvs, "lvol2", 10, false, LVOL_CLEAR_WITH_DEFAULT,
			       vbdev_lvol_create_complete, NULL);
	CU_ASSERT(rc == 0);
	g_lvol_destroy_rc = -EIO;
	g_lvs_destroy_count = 0;
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvs_destroy_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_unload_faults();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/* vbdev_lvs_create_ext() passes max_growable_size to spdk_lvs_init(); vbdev_lvs_create() 0. */
static void
ut_lvs_create_max_growable_size(void)
{
	int rc;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_lvs_init_max_growable_size = 0;
	g_lvol_store = NULL;
	rc = vbdev_lvs_create_ext(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0, 0,
				  64ULL << 30, 0, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvs_init_max_growable_size == 64ULL << 30);
	ut_lvs_destruct_first();

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_lvs_init_max_growable_size = 1;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvs_init_max_growable_size == 0);
	ut_lvs_destruct_first();
}

/*
 * vbdev_lvs_create_ext() passes md_size to spdk_lvs_init(); vbdev_lvs_create() passes 0. md_size
 * together with num_md_pages_per_cluster_ratio is refused with -EINVAL before anything is opened
 * (spdk_lvs_init() is not called, and no create is left in flight on the bdev).
 */
static void
ut_lvs_create_md_size(void)
{
	const uint64_t md_size = 8 * 1024 * 1024;
	int count, rc;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_lvs_init_md_size = 0;
	g_lvol_store = NULL;
	g_lvserrno = -1;
	rc = vbdev_lvs_create_ext(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0, 0, 0,
				  md_size, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvs_init_md_size == md_size);
	ut_lvs_destruct_first();

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	g_lvs_init_md_size = 1;
	g_lvol_store = NULL;
	g_lvserrno = -1;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvs_init_md_size == 0);
	ut_lvs_destruct_first();

	/* With a ratio: refused at once */
	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	count = g_lvs_init_count;
	g_lvol_store = NULL;
	g_lvserrno = 1;
	rc = vbdev_lvs_create_ext(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 100, 0, 0,
				  md_size, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EINVAL);
	CU_ASSERT(g_lvs_init_count == count);
	CU_ASSERT(g_lvserrno == 1);
	CU_ASSERT(g_lvol_store == NULL);

	/* The same bdev then takes a create without the ratio: nothing was left in flight */
	g_lvs_init_md_size = 0;
	g_lvs_init_ratio = 0;
	rc = vbdev_lvs_create_ext(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0, 0, 0,
				  md_size, lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvs_init_count == count + 1);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(g_lvs_init_md_size == md_size);
	/* The ratio left at lib/lvol's default, which lib/lvol does not use with md_size */
	CU_ASSERT(g_lvs_init_ratio == 100);
	ut_lvs_destruct_first();
}

static void
ut_reset_load_state(void)
{
	g_lvs_set_abandoned_count = 0;
	g_lvs_abandoned = NULL;
	g_lvs_unload_abandoned = false;
	g_lvs_unload_count = 0;
	g_lvs_load_count = 0;
	g_lvs_destroy_count = 0;
	g_lvol_close_count = 0;
	g_lvol_close_abandoned = false;
	g_registered_bdevs = 0;
	g_examine_done = false;
	g_lvserrno = 0;
	g_lvolerrno = 0;
	g_lvol_open_enomem = -1;
	lvol_already_opened = false;
	g_bdev_removing = false;
	g_bdev_unregistered = false;
	g_bdev_takeover = NULL;
}

/*
 * The base bdev is removed while lib/lvol loads the store (examine): stock drops the REMOVE event
 * (no lvs_bdev yet), and the load then claims the base and keeps it for ever. Here the event
 * is recorded on the load in progress; once lib/lvol has loaded the store, it is abandoned and
 * unloaded instead of claimed, and the load ends (with -ENODEV). An unload that lib/lvol refuses
 * on the way is retried.
 */
static void
ut_lvol_hotremove_during_lvs_load(void)
{
	int num_lvols = g_num_lvols;
	int i;

	for (i = 0; i < 2; i++) {
		ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
		ut_reset_load_state();
		g_num_lvols = 1;
		g_lvs_op_defer = true;
		vbdev_lvs_examine_disk(&g_bdev);
		CU_ASSERT(g_lvs_load_count == 1);
		CU_ASSERT(g_examine_done == false);
		CU_ASSERT(g_lvs_inflight == 1);

		vbdev_lvs_hotremove_cb(&g_bdev);
		CU_ASSERT(g_lvs_unload_count == 0);
		CU_ASSERT(g_examine_done == false);

		if (i == 1) {
			g_lvs_unload_refuse_rc = -EBUSY;
			g_lvs_unload_refuse_count = 1;
		}
		ut_lvs_op_complete_deferred(0);
		if (i == 1) {
			CU_ASSERT(g_lvs_unload_count == 1);
			CU_ASSERT(g_examine_done == false);
			spdk_delay_us(10 * 1000);
			poll_threads();
		}
		CU_ASSERT(g_lvs_set_abandoned_count == 1);
		CU_ASSERT(g_lvs_unload_count == 1 + i);
		CU_ASSERT(g_lvs_unload_abandoned);
		/* Never claimed, no lvol opened, no bdev registered */
		CU_ASSERT(lvol_already_opened == false);
		CU_ASSERT(g_lvol_close_count == 0);
		CU_ASSERT(g_registered_bdevs == 0);
		CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
		CU_ASSERT(g_examine_done == true);
		CU_ASSERT(g_lvs_inflight == 0);
	}

	ut_reset_unload_faults();
	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
}

/*
 * The base bdev is removed while the lvols of a store that examine loaded are still opening:
 * the store is in g_spdk_lvol_pairs already, and stock's hot-remove unloads it at once,
 * freeing lvols whose opens are in flight. Here nothing is touched until the last open is over;
 * then the whole store is unloaded with abandon (lvols opened after the removal get no bdev),
 * and the load ends (with -ENODEV). With 0 or 1 of the 2 lvols opened at the removal; then with
 * 1 opened and that abandon unload refused once by lib/lvol (-EBUSY): the load ends at once, the
 * store stays listed with base_removed set, and the hot-remove retry unloads it 10 ms later
 * (writing nothing: it is abandoned already). Last, with 1 opened and its bdev held open when
 * the abandon unload unregisters it (lib/bdev waits for its descriptors): the unload looks again
 * every 10 ms, and the load, and module fini started meanwhile, wait until the bdev goes and
 * the store is unloaded; nothing is left pending after that.
 */
static void
ut_lvol_hotremove_during_lvol_open(void)
{
	int num_lvols = g_num_lvols;
	struct lvol_store_bdev *lvs_bdev;
	int i, opened;
	bool refuse, held;

	for (i = 0; i < 4; i++) {
		opened = (i == 0) ? 0 : 1;
		refuse = (i == 2);
		held = (i == 3);
		ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
		ut_reset_load_state();
		g_num_lvols = 2;
		g_lvol_open_defer = true;
		vbdev_lvs_examine_disk(&g_bdev);
		CU_ASSERT(g_lvol_open_deferred_count == 2);
		CU_ASSERT(g_examine_done == false);
		lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
		SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
		if (opened == 1) {
			ut_lvol_open_complete_deferred(0);
			CU_ASSERT(g_registered_bdevs == 1);
		}

		vbdev_lvs_hotremove_cb(&g_bdev);
		/* Nothing is freed while an open runs (stock unloads the store here). */
		SPDK_CU_ASSERT_FATAL(g_lvs_unload_count == 0);
		CU_ASSERT(g_lvol_close_count == 0);
		CU_ASSERT(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
		/* Recorded on the load only: the load's end handles the store */
		CU_ASSERT(!lvs_bdev->base_removed);
		CU_ASSERT(g_examine_done == false);

		if (refuse) {
			g_lvs_unload_refuse_rc = -EBUSY;
			g_lvs_unload_refuse_count = 1;
		}
		g_bdev_unregister_defer = held;
		while (g_lvol_open_deferred_count > 0) {
			CU_ASSERT(g_lvs_unload_count == 0);
			ut_lvol_open_complete_deferred(0);
		}
		g_bdev_unregister_defer = false;
		if (held) {
			/* The lvol without a bdev is closed; the other waits for its bdev to go */
			SPDK_CU_ASSERT_FATAL(g_bdev_unregister_deferred != NULL);
			CU_ASSERT(g_lvol_close_count == 1);
			CU_ASSERT(g_lvs_unload_count == 0);
			CU_ASSERT(lvs_bdev->removal_in_progress);
			CU_ASSERT(lvs_bdev->close_retry_poller != NULL);
			CU_ASSERT(g_examine_done == false);
			CU_ASSERT(!TAILQ_EMPTY(&g_lvs_loads));
			g_fini_start_done_count = 0;
			vbdev_lvs_fini_start();
			spdk_delay_us(VBDEV_LVOL_RETRY_US);
			poll_threads();
			CU_ASSERT(g_lvs_unload_count == 0);
			CU_ASSERT(lvs_bdev->close_retry_poller != NULL);
			CU_ASSERT(g_examine_done == false);
			CU_ASSERT(g_fini_start_done_count == 0);
			ut_bdev_unregister_resume();
			CU_ASSERT(g_fini_start_done_count == 0);
			poll_threads();
			CU_ASSERT(g_fini_start_done_count == 1);
			g_shutdown_started = false;
		}
		/* No bdev for the lvols opened after the removal */
		CU_ASSERT(g_registered_bdevs == opened);
		CU_ASSERT(g_lvs_set_abandoned_count == 1);
		CU_ASSERT(g_lvol_close_count == 2);
		CU_ASSERT(g_lvol_close_abandoned);
		CU_ASSERT(g_lvs_unload_count == 1);
		CU_ASSERT(g_examine_done == true);
		CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
		CU_ASSERT(g_lvs_inflight == 0);
		if (refuse) {
			/* Still loaded and listed, its base still held: retried in 10 ms */
			CU_ASSERT(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
			CU_ASSERT(lvs_bdev->base_removed);
			CU_ASSERT(!lvs_bdev->removal_in_progress);
			spdk_delay_us(VBDEV_LVOL_RETRY_US);
			poll_threads();
			CU_ASSERT(g_lvs_unload_count == 2);
			/* Abandoned once, before the first try: the retry writes nothing either */
			CU_ASSERT(g_lvs_set_abandoned_count == 1);
		}
		CU_ASSERT(g_lvs_unload_abandoned);
		CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
		/* Nothing left pending (ASAN reports a poller of a freed store otherwise) */
		spdk_delay_us(10 * VBDEV_LVOL_RETRY_US);
		poll_threads();
		CU_ASSERT(g_lvs_unload_count == (refuse ? 2 : 1));
	}

	g_lvol_open_defer = false;
	ut_reset_unload_faults();
	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
}

/*
 * A second examine of a bdev whose load is in progress is skipped (examine done at once, no
 * second load): two loads of one store would both write to it before either claims it. Once
 * the load is over, the bdev is examined as usual.
 */
static void
ut_lvol_examine_load_in_progress(void)
{
	int num_lvols = g_num_lvols;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	ut_reset_load_state();
	g_num_lvols = 1;

	/* While lib/lvol loads */
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvs_load_count == 1);
	CU_ASSERT(g_examine_done == false);
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvs_load_count == 1);
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;
	CU_ASSERT(!TAILQ_EMPTY(&g_spdk_lvol_pairs));
	ut_lvs_destruct_first();

	/* While its lvols open */
	ut_reset_load_state();
	g_lvol_open_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvs_load_count == 1);
	CU_ASSERT(g_lvol_open_deferred_count == 1);
	CU_ASSERT(g_examine_done == false);
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvs_load_count == 1);
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;
	ut_lvol_open_complete_deferred(0);
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;
	g_lvol_open_defer = false;

	/* The load is over and forgotten: with its base free again, a new examine loads */
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	ut_lvs_destruct_first();
	lvol_already_opened = false;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_examine_done == true);
	g_examine_done = false;
	CU_ASSERT(g_lvs_load_count == 2);
	CU_ASSERT(!TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	ut_lvs_destruct_first();

	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
}

/*
 * A store whose lvols are still opening cannot be unloaded or destroyed: -EBUSY, and nothing is
 * touched (an unload would free the lvols under their opens). With abandon, the store is
 * abandoned all the same (fork change 21: abandon first, so that a deposed node writes nothing
 * more even when its unload is refused). Once the load is over, an unload with abandon refused for
 * lack of memory for its request also leaves the store abandoned, loaded and listed; then the
 * unload goes through.
 */
static void
ut_lvs_remove_during_lvol_open(void)
{
	int num_lvols = g_num_lvols;
	struct lvol_store_bdev *lvs_bdev;
	struct spdk_lvol_store *lvs;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	ut_reset_load_state();
	g_num_lvols = 2;
	g_lvol_open_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvol_open_deferred_count == 2);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	lvs = lvs_bdev->lvs;
	ut_lvol_open_complete_deferred(0);
	CU_ASSERT(g_registered_bdevs == 1);

	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	SPDK_CU_ASSERT_FATAL(g_lvserrno == -EBUSY);
	CU_ASSERT(g_lvs_unload_count == 0);
	CU_ASSERT(g_lvol_close_count == 0);
	CU_ASSERT(!lvs_bdev->removal_in_progress);
	CU_ASSERT(vbdev_get_lvs_bdev_by_lvs(lvs) == lvs_bdev);

	g_lvserrno = -1;
	vbdev_lvs_unload_ext(lvs, true, lvol_store_op_complete, NULL);
	SPDK_CU_ASSERT_FATAL(g_lvserrno == -EBUSY);
	CU_ASSERT(g_lvs_set_abandoned_count == 1);
	CU_ASSERT(g_lvs_abandoned == lvs);
	CU_ASSERT(g_lvs_unload_count == 0);
	CU_ASSERT(g_lvol_close_count == 0);

	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	SPDK_CU_ASSERT_FATAL(g_lvserrno == -EBUSY);
	CU_ASSERT(g_lvs_destroy_count == 0);
	CU_ASSERT(g_lvol_close_count == 0);
	CU_ASSERT(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
	CU_ASSERT(g_examine_done == false);

	ut_lvol_open_complete_deferred(0);
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(g_registered_bdevs == 2);
	g_lvol_open_defer = false;

	/* No memory for the request, with abandon: refused, but abandoned (again) at once */
	g_lvserrno = -1;
	MOCK_SET(calloc, NULL);
	vbdev_lvs_unload_ext(lvs, true, lvol_store_op_complete, NULL);
	MOCK_CLEAR(calloc);
	CU_ASSERT(g_lvserrno == -ENOMEM);
	CU_ASSERT(g_lvs_set_abandoned_count == 2);
	CU_ASSERT(g_lvs_unload_count == 0);
	CU_ASSERT(g_lvol_close_count == 0);
	CU_ASSERT(!lvs_bdev->removal_in_progress);
	CU_ASSERT(vbdev_get_lvs_bdev_by_lvs(lvs) == lvs_bdev);

	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvs_unload_abandoned);
	CU_ASSERT(g_lvol_close_count == 2);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
}

/*
 * bdev_lvol_delete of an lvol of a store whose load still opens its lvols is refused with
 * -EBUSY: an lvol still opening has no bdev and ref_count 0 (it can be found by its UUID or
 * lvs/lvol name), so its close failed with -EINVAL and the destroy went on, freeing the lvol
 * under its open. An lvol of that store opened already is refused too, until the load is over.
 */
static void
ut_lvol_destroy_during_lvol_open(void)
{
	int num_lvols = g_num_lvols;
	struct lvol_store_bdev *lvs_bdev;
	struct spdk_lvol *opened, *opening;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	ut_reset_load_state();
	g_num_lvols = 2;
	g_lvol_open_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvol_open_deferred_count == 2);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	opened = g_lvol_open_deferred[0].lvol;
	opening = g_lvol_open_deferred[1].lvol;
	ut_lvol_open_complete_deferred(0);
	SPDK_CU_ASSERT_FATAL(opened->bdev != NULL);
	CU_ASSERT(opening->bdev == NULL);
	CU_ASSERT(opening->ref_count == 0);

	g_lvolerrno = -1;
	vbdev_lvol_destroy(opening, vbdev_lvol_op_complete, NULL);
	SPDK_CU_ASSERT_FATAL(g_lvolerrno == -EBUSY);
	CU_ASSERT(g_lvol_close_count == 0);
	CU_ASSERT(opening->lvol_store == lvs_bdev->lvs);

	g_lvolerrno = -1;
	vbdev_lvol_destroy(opened, vbdev_lvol_op_complete, NULL);
	SPDK_CU_ASSERT_FATAL(g_lvolerrno == -EBUSY);
	CU_ASSERT(g_lvol_close_count == 0);
	CU_ASSERT(opened->bdev != NULL);

	ut_lvol_open_complete_deferred(0);
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(g_registered_bdevs == 2);
	g_lvol_open_defer = false;

	/* The load is over: the delete goes through */
	g_lvolerrno = -1;
	vbdev_lvol_destroy(opening, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(g_lvol_close_count == 1);

	ut_lvs_destruct_first();
	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * Module fini (shutdown) during a load: a store whose lvols are still opening has ref_count 0
 * on them, so stock fini's unload frees them under their opens. Here fini waits until no load is
 * in progress, then goes on (from a message) as usual. And for a load that starts after fini went
 * through: neither the fini iteration nor the shutdown unload at the close of the last lvol bdev
 * unloads its store while its lvols open; the close of the last lvol bdev after the load does.
 */
static void
ut_bdev_finish_during_load(void)
{
	int num_lvols = g_num_lvols;
	struct lvol_store_bdev *lvs_bdev;
	struct spdk_lvol *lvol, *lvol2;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);

	/* While lib/lvol loads: fini waits, then unloads the store (no lvols) */
	ut_reset_load_state();
	g_num_lvols = 0;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	g_fini_start_done_count = 0;
	vbdev_lvs_fini_start();
	CU_ASSERT(g_shutdown_started == true);
	CU_ASSERT(g_fini_start_done_count == 0);
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(g_lvs_unload_count == 0);
	CU_ASSERT(g_fini_start_done_count == 0);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_fini_start_done_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	if (!TAILQ_EMPTY(&g_spdk_lvol_pairs)) {
		ut_lvs_destruct_first();
	}
	g_shutdown_started = false;

	/* While the lvols open (none open yet): fini waits; then the store is skipped (its lvols
	 * are open) and the close of its last lvol bdev unloads it. */
	ut_reset_load_state();
	g_num_lvols = 2;
	g_lvol_open_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvol_open_deferred_count == 2);
	lvol = g_lvol_open_deferred[0].lvol;
	lvol2 = g_lvol_open_deferred[1].lvol;
	g_fini_start_done_count = 0;
	vbdev_lvs_fini_start();
	SPDK_CU_ASSERT_FATAL(g_lvs_unload_count == 0);
	CU_ASSERT(g_fini_start_done_count == 0);
	ut_lvol_open_complete_deferred(0);
	ut_lvol_open_complete_deferred(0);
	g_lvol_open_defer = false;
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(g_fini_start_done_count == 0);
	poll_threads();
	CU_ASSERT(g_fini_start_done_count == 1);
	CU_ASSERT(g_lvs_unload_count == 0);
	SPDK_CU_ASSERT_FATAL(lvol->bdev != NULL && lvol2->bdev != NULL);
	spdk_bdev_unregister(lvol->bdev, _spdk_bdev_unregister_cb, NULL);
	CU_ASSERT(g_lvs_unload_count == 0);
	spdk_bdev_unregister(lvol2->bdev, _spdk_bdev_unregister_cb, NULL);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/* A load that starts after fini (g_shutdown_started stays set) */
	ut_reset_load_state();
	g_lvol_open_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvol_open_deferred_count == 2);
	lvol = g_lvol_open_deferred[0].lvol;
	lvol2 = g_lvol_open_deferred[1].lvol;
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	g_fini_start_done_count = 0;
	vbdev_lvs_fini_start_iter(vbdev_lvol_store_first());
	SPDK_CU_ASSERT_FATAL(g_lvs_unload_count == 0);
	CU_ASSERT(g_fini_start_done_count == 1);
	CU_ASSERT(!lvs_bdev->removal_in_progress);
	ut_lvol_open_complete_deferred(0);
	SPDK_CU_ASSERT_FATAL(lvol->bdev != NULL);
	spdk_bdev_unregister(lvol->bdev, _spdk_bdev_unregister_cb, NULL);
	SPDK_CU_ASSERT_FATAL(g_lvs_unload_count == 0);
	ut_lvol_open_complete_deferred(0);
	g_lvol_open_defer = false;
	CU_ASSERT(g_examine_done == true);
	SPDK_CU_ASSERT_FATAL(lvol2->bdev != NULL);
	spdk_bdev_unregister(lvol2->bdev, _spdk_bdev_unregister_cb, NULL);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	g_shutdown_started = false;
	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
}

/*
 * An lvol open that fails with -ENOMEM is retried. In stock, only another open's completion
 * retries it; when none is left in flight (it was the last), nothing does and the load never ends
 * (a hot-remove then waits for ever). Here, with none left in flight, a retry runs 10 ms later.
 * With 1 lvol: the retry opens it and the load ends; again with a hot-remove while the open waits
 * for its retry: once it is open, the store is unloaded with abandon. With 2 lvols, one failing
 * while the other is in flight: no timed retry, the other's completion opens it again.
 */
static void
ut_lvol_examine_open_enomem_retry(void)
{
	int num_lvols = g_num_lvols;
	int i;

	for (i = 0; i < 2; i++) {
		ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
		ut_reset_load_state();
		g_num_lvols = 1;
		g_lvol_open_defer = true;
		vbdev_lvs_examine_disk(&g_bdev);
		CU_ASSERT(g_lvol_open_deferred_count == 1);
		ut_lvol_open_complete_deferred(-ENOMEM);
		CU_ASSERT(g_lvol_open_deferred_count == 0);
		CU_ASSERT(g_examine_done == false);
		if (i == 1) {
			vbdev_lvs_hotremove_cb(&g_bdev);
			CU_ASSERT(g_lvs_unload_count == 0);
		}
		spdk_delay_us(VBDEV_LVOL_RETRY_US);
		poll_threads();
		SPDK_CU_ASSERT_FATAL(g_lvol_open_deferred_count == 1);
		CU_ASSERT(g_examine_done == false);
		ut_lvol_open_complete_deferred(0);
		g_lvol_open_defer = false;
		CU_ASSERT(g_examine_done == true);
		CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
		if (i == 0) {
			CU_ASSERT(g_registered_bdevs == 1);
			CU_ASSERT(g_lvs_unload_count == 0);
			ut_lvs_destruct_first();
		} else {
			CU_ASSERT(g_registered_bdevs == 0);
			CU_ASSERT(g_lvs_unload_count == 1);
			CU_ASSERT(g_lvs_unload_abandoned);
			CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
		}
	}

	/* 2 lvols: the first fails while the second is in flight */
	ut_reset_load_state();
	g_num_lvols = 2;
	g_lvol_open_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvol_open_deferred_count == 2);
	ut_lvol_open_complete_deferred(-ENOMEM);
	CU_ASSERT(g_lvol_open_deferred_count == 1);
	spdk_delay_us(VBDEV_LVOL_RETRY_US);
	poll_threads();
	CU_ASSERT(g_lvol_open_deferred_count == 1);
	ut_lvol_open_complete_deferred(0);
	/* That completion opened the first again */
	SPDK_CU_ASSERT_FATAL(g_lvol_open_deferred_count == 1);
	CU_ASSERT(g_examine_done == false);
	ut_lvol_open_complete_deferred(0);
	g_lvol_open_defer = false;
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(g_registered_bdevs == 2);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	spdk_delay_us(VBDEV_LVOL_RETRY_US);
	poll_threads();
	CU_ASSERT(g_lvol_open_deferred_count == 0);
	ut_lvs_destruct_first();

	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
}

/*
 * The load that g_lvs_op_defer kept in flight fails with lvserrno, as lib/lvol and the blobstore
 * fail it (an empty bdev: -EILSEQ): no store, and bs_dev destroyed after the callback.
 */
static void
ut_lvs_load_fail_deferred(int lvserrno)
{
	spdk_lvs_op_with_handle_complete cb_fn = g_lvs_op_deferred_cb;
	struct spdk_lvol_store *lvs = g_lvs_op_deferred_lvs;
	struct spdk_bs_dev *bs_dev;
	struct spdk_lvol *lvol, *tmp;

	SPDK_CU_ASSERT_FATAL(cb_fn != NULL && lvs != NULL);
	g_lvs_op_defer = false;
	g_lvs_op_deferred_cb = NULL;
	bs_dev = lvs->bs_dev;
	TAILQ_FOREACH_SAFE(lvol, &lvs->lvols, link, tmp) {
		TAILQ_REMOVE(&lvs->lvols, lvol, link);
		free(lvol);
	}
	free(lvs->blobstore);
	free(lvs);
	cb_fn(g_lvs_op_deferred_arg, NULL, lvserrno);
	bs_dev->destroy(bs_dev);
}

/*
 * In stock, a create on a bdev whose store is being loaded goes ahead at once: spdk_lvs_init()
 * writes a new store over the one being loaded before either claim can fail. A refusal (-EBUSY)
 * would break stock clients: with auto examine on, every bdev just registered is being loaded
 * until its first read completes, even an empty one, and a create sent right after the
 * registration (a JSON-RPC batch, a slow base) goes through in stock. Here a create sent while
 * lib/lvol reads the store returns 0 and waits, with nothing opened, until the load is over, then
 * starts from a message, as if it had been sent then:
 * - an empty bdev (the load fails, -EILSEQ): the store is created, as in stock; another create
 *   meanwhile is refused (-EBUSY) before opening anything; zero_on_allocate cannot change while
 *   it waits; a load of the bdev that starts before the message runs is not held off, and the
 *   create waits for it too; one that ends at once resumes nothing more;
 * - a store the load read but could not use (its name taken, -EEXIST): the create goes ahead,
 *   as a create sent after the load would;
 * - a bdev with a store (waiting through the lvol opens too): the store holds the bdev, and the
 *   create fails at the open, as a create sent after the load does, without writing;
 * - a create sent once lib/lvol has loaded the store (the lvols opening, or the store being
 *   unloaded after a removal) fails at once at the open, as in stock, without waiting;
 * - the base removed during the load (before or after the create was sent): the load unloads
 *   its store, and lib/bdev refuses the create's open (-ENODEV); also when the removal comes
 *   after the load listed its store but before the create started (the event unloads that
 *   store); the waiting create itself is not marked;
 * - the base unregistered and its name taken by another bdev before the message: -ENODEV,
 *   without opening the other bdev, whose load goes on;
 * - module fini started meanwhile: fini waits for the load; the create then fails with
 *   -ESHUTDOWN without opening the bdev, and fini goes on.
 * Then a create on a bdev with another create in flight is refused with -EBUSY, an examine during
 * a create is skipped, and a create whose claim failed is in progress until the store it made is
 * unloaded. (In lib/bdev the read-many-write-one claim of a second store fails while the first
 * has the bdev open for writing, and a load cannot open a claimed bdev for writing, so two
 * stores of this module never share a base; the stubs here do not model descriptors.)
 */
static void
ut_lvs_create_during_load(void)
{
	struct spdk_bdev bdev2;
	int num_lvols = g_num_lvols;
	int rc, opens, i;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	ut_reset_load_state();
	g_lvs_init_count = 0;
	g_create_bs_dev_count = 0;

	/* An empty bdev: the create waits for examine's load, which finds no store */
	g_num_lvols = 0;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvs_load_count == 1);
	CU_ASSERT(g_create_bs_dev_count == 1);
	g_lvserrno = 1;
	g_lvol_store = NULL;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	/* Waiting: nothing opened, no spdk_lvs_init(), in flight */
	CU_ASSERT(g_create_bs_dev_count == 1);
	CU_ASSERT(g_lvs_init_count == 0);
	SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(TAILQ_FIRST(&g_lvs_creates)->waiting);
	CU_ASSERT(g_lvs_inflight == 2);
	CU_ASSERT(g_lvserrno == 1);
	ut_set_zero_on_allocate(true, -EBUSY);
	/* Another create (by UUID): refused before opening anything */
	rc = vbdev_lvs_create(DEFAULT_BDEV_UUID, "lvs2", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EBUSY);
	CU_ASSERT(g_create_bs_dev_count == 1);
	ut_lvs_load_fail_deferred(-EILSEQ);
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	/*
	 * It starts from a message: before it runs, a load of the bdev starts, and is waited for.
	 * (g_lvserrno is also lvs_load()'s result: 0 for the start of that load.)
	 */
	CU_ASSERT(g_lvs_init_count == 0);
	CU_ASSERT(g_lvserrno == 1);
	g_examine_done = false;
	g_lvs_op_defer = true;
	g_lvserrno = 0;
	vbdev_lvs_examine_disk(&g_bdev);
	g_lvserrno = 1;
	CU_ASSERT(g_lvs_load_count == 2);
	CU_ASSERT(g_create_bs_dev_count == 2);
	CU_ASSERT(!TAILQ_EMPTY(&g_lvs_loads));
	poll_threads();
	CU_ASSERT(g_create_bs_dev_count == 2);
	CU_ASSERT(g_lvs_init_count == 0);
	SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(TAILQ_FIRST(&g_lvs_creates)->waiting);
	CU_ASSERT(g_lvserrno == 1);
	ut_lvs_load_fail_deferred(-EILSEQ);
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(g_lvs_init_count == 0);
	poll_threads();
	CU_ASSERT(g_create_bs_dev_count == 3);
	CU_ASSERT(g_lvs_init_count == 1);
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	CU_ASSERT(strcmp(g_lvol_store->name, "lvs") == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(g_lvs_inflight == 0);
	ut_lvs_destruct_first();

	/*
	 * A load that starts before the message and ends at once (its open fails; the stub
	 * fails it while lvol_already_opened is set) resumes nothing more: the create starts once.
	 */
	ut_reset_load_state();
	g_lvs_init_count = 0;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	g_lvserrno = 1;
	g_lvol_store = NULL;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	ut_lvs_load_fail_deferred(-EILSEQ);
	g_examine_done = false;
	lvol_already_opened = true;
	vbdev_lvs_examine_disk(&g_bdev);
	lvol_already_opened = false;
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	CU_ASSERT(g_lvs_init_count == 0);
	poll_threads();
	CU_ASSERT(g_lvs_init_count == 1);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store != NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(g_lvs_inflight == 0);
	ut_lvs_destruct_first();

	/*
	 * The load read a store but could not use it (its name is taken by a loaded store): the
	 * bdev is free, and the create goes ahead, as a create sent after the load would.
	 */
	ut_reset_load_state();
	g_lvs_init_count = 0;
	g_num_lvols = 1;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	g_lvserrno = 1;
	g_lvol_store = NULL;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	ut_lvs_load_fail_deferred(-EEXIST);
	CU_ASSERT(g_examine_done == true);
	poll_threads();
	CU_ASSERT(g_lvs_init_count == 1);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store != NULL);
	ut_lvs_destruct_first();

	/* A bdev with a store: the create waits through the lvol opens, then fails at the open */
	ut_reset_load_state();
	g_lvs_init_count = 0;
	g_num_lvols = 1;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	opens = g_create_bs_dev_count;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	g_lvol_open_defer = true;
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_lvol_open_deferred_count == 1);
	poll_threads();
	SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(TAILQ_FIRST(&g_lvs_creates)->waiting);
	ut_lvol_open_complete_deferred(0);
	g_lvol_open_defer = false;
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(g_registered_bdevs == 1);
	poll_threads();
	/* The open failed (lib/bdev: -EPERM, the bdev is claimed; the stub: -EINVAL) */
	CU_ASSERT(g_create_bs_dev_count == opens + 1);
	CU_ASSERT(g_lvs_init_count == 0);
	CU_ASSERT(g_lvserrno == -EINVAL);
	CU_ASSERT(g_lvol_store == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(g_lvs_inflight == 0);
	CU_ASSERT(!TAILQ_EMPTY(&g_spdk_lvol_pairs));
	ut_lvs_destruct_first();

	/*
	 * A create sent while the lvols open: the load has claimed the bdev, so the open fails at
	 * once (lib/bdev: -EPERM; the stub: -EINVAL), as in stock: no wait, no callback.
	 */
	ut_reset_load_state();
	g_lvs_init_count = 0;
	g_num_lvols = 1;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	g_lvol_open_defer = true;
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_lvol_open_deferred_count == 1);
	opens = g_create_bs_dev_count;
	g_lvserrno = 1;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EINVAL);
	CU_ASSERT(g_create_bs_dev_count == opens + 1);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(g_lvs_inflight == 0);
	ut_lvol_open_complete_deferred(0);
	g_lvol_open_defer = false;
	CU_ASSERT(g_examine_done == true);
	poll_threads();
	CU_ASSERT(g_lvserrno == 1);
	CU_ASSERT(g_lvs_init_count == 0);
	CU_ASSERT(g_registered_bdevs == 1);
	ut_lvs_destruct_first();

	/*
	 * A create sent while the load unloads the store of a removed base (lib/lvol loaded it):
	 * lib/bdev refuses the open at once (-ENODEV), as in stock.
	 */
	ut_reset_load_state();
	g_num_lvols = 0;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	vbdev_lvs_hotremove_cb(&g_bdev);
	g_bdev_removing = true;
	g_lvs_unload_defer = true;
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(!TAILQ_EMPTY(&g_lvs_loads));
	opens = g_create_bs_dev_count;
	g_lvserrno = 1;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -ENODEV);
	CU_ASSERT(g_create_bs_dev_count == opens + 1);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
	g_lvs_unload_defer = false;
	ut_lvs_unload_complete();
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	poll_threads();
	CU_ASSERT(g_lvserrno == 1);
	CU_ASSERT(g_lvs_inflight == 0);

	/*
	 * The base removed during the load, before or after the create was sent (lib/bdev still
	 * finds a bdev being removed by its name): the waiting create is not marked; the load
	 * unloads its store, and the create's open is then refused (-ENODEV)
	 */
	for (i = 0; i < 2; i++) {
		ut_reset_load_state();
		g_lvs_init_count = 0;
		g_num_lvols = 0;
		g_lvs_op_defer = true;
		vbdev_lvs_examine_disk(&g_bdev);
		opens = g_create_bs_dev_count;
		g_lvserrno = 1;
		if (i == 1) {
			vbdev_lvs_hotremove_cb(&g_bdev);
			g_bdev_removing = true;
		}
		rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
				      lvol_store_op_with_handle_complete, NULL);
		CU_ASSERT(rc == 0);
		if (i == 0) {
			vbdev_lvs_hotremove_cb(&g_bdev);
			g_bdev_removing = true;
		}
		SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvs_loads));
		CU_ASSERT(TAILQ_FIRST(&g_lvs_loads)->remove_pending);
		SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvs_creates));
		CU_ASSERT(TAILQ_FIRST(&g_lvs_creates)->waiting);
		CU_ASSERT(!TAILQ_FIRST(&g_lvs_creates)->remove_pending);
		ut_lvs_op_complete_deferred(0);
		CU_ASSERT(g_lvs_unload_count == 1);
		CU_ASSERT(g_lvs_unload_abandoned);
		CU_ASSERT(g_examine_done == true);
		CU_ASSERT(g_lvserrno == 1);
		poll_threads();
		CU_ASSERT(g_lvserrno == -ENODEV);
		CU_ASSERT(g_create_bs_dev_count == opens + 1);
		CU_ASSERT(g_lvs_init_count == 0);
		CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
		CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
		CU_ASSERT(g_lvs_inflight == 0);
	}

	/* Removed after the load listed its store, before the create started */
	ut_reset_load_state();
	g_lvs_init_count = 0;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	opens = g_create_bs_dev_count;
	g_lvserrno = 1;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(!TAILQ_EMPTY(&g_spdk_lvol_pairs));
	vbdev_lvs_hotremove_cb(&g_bdev);
	g_bdev_removing = true;
	/* The event was for the store: unloaded */
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(!TAILQ_FIRST(&g_lvs_creates)->remove_pending);
	poll_threads();
	CU_ASSERT(g_lvserrno == -ENODEV);
	CU_ASSERT(g_create_bs_dev_count == opens + 1);
	CU_ASSERT(g_lvs_init_count == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(g_lvs_inflight == 0);

	/*
	 * Removed during the load, and unregistered once the load released it: before the message
	 * runs, another bdev registers under the same name and is examined. The create fails with
	 * -ENODEV without opening the other bdev (whose examine it did not hold off), and that
	 * bdev's load goes on.
	 */
	ut_reset_load_state();
	g_lvs_init_count = 0;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	vbdev_lvs_hotremove_cb(&g_bdev);
	g_bdev_removing = true;
	g_lvserrno = 1;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	memset(&bdev2, 0, sizeof(bdev2));
	bdev2.name = DEFAULT_BDEV_NAME;
	SPDK_CU_ASSERT_FATAL(spdk_uuid_parse(&bdev2.uuid,
					     "11111111-2222-3333-4444-555555555555") == 0);
	g_bdev_unregistered = true;
	g_bdev_takeover = &bdev2;
	g_examine_done = false;
	g_lvs_op_defer = true;
	g_lvserrno = 0;
	vbdev_lvs_examine_disk(&bdev2);
	g_lvserrno = 1;
	CU_ASSERT(g_lvs_load_count == 2);
	CU_ASSERT(vbdev_lvs_load_find(&bdev2) != NULL);
	opens = g_create_bs_dev_count;
	g_lvs_op_defer = false;
	poll_threads();
	CU_ASSERT(g_lvserrno == -ENODEV);
	CU_ASSERT(g_create_bs_dev_count == opens);
	CU_ASSERT(g_lvs_init_count == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(vbdev_lvs_load_find(&bdev2) != NULL);
	CU_ASSERT(g_lvs_inflight == 1);
	ut_lvs_load_fail_deferred(-EILSEQ);
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	CU_ASSERT(g_lvs_inflight == 0);
	poll_threads();
	CU_ASSERT(g_lvs_init_count == 0);

	/* Module fini meanwhile: it waits for the load, the create fails, fini goes on */
	ut_reset_load_state();
	g_lvs_init_count = 0;
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	opens = g_create_bs_dev_count;
	g_lvserrno = 1;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	g_fini_start_done_count = 0;
	vbdev_lvs_fini_start();
	CU_ASSERT(g_fini_start_done_count == 0);
	ut_lvs_load_fail_deferred(-EILSEQ);
	CU_ASSERT(g_fini_start_done_count == 0);
	CU_ASSERT(g_lvserrno == 1);
	poll_threads();
	CU_ASSERT(g_lvserrno == -ESHUTDOWN);
	CU_ASSERT(g_create_bs_dev_count == opens);
	CU_ASSERT(g_lvs_init_count == 0);
	CU_ASSERT(g_fini_start_done_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvs_inflight == 0);
	g_shutdown_started = false;
	ut_reset_load_state();
	g_lvs_init_count = 0;
	g_create_bs_dev_count = 0;

	/* No load: a create goes ahead. Another create meanwhile is refused before any open. */
	g_lvs_op_defer = true;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvs_init_count == 1);
	CU_ASSERT(g_create_bs_dev_count == 1);
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs2", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EBUSY);
	CU_ASSERT(g_lvs_init_count == 1);
	CU_ASSERT(g_create_bs_dev_count == 1);
	/* An examine meanwhile is done at once, without a load */
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(g_lvs_load_count == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	g_examine_done = false;
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(g_lvol_store != NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(g_lvs_inflight == 0);
	ut_lvs_destruct_first();
	lvol_already_opened = false;

	/* A create whose claim failed is in progress until its store is unloaded */
	g_bs_bdev_claim_rc = -EPERM;
	g_lvs_unload_refuse_rc = -EBUSY;
	g_lvs_unload_refuse_count = 1;
	g_lvs_unload_count = 0;
	g_lvserrno = 1;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvserrno == 1);
	CU_ASSERT(!TAILQ_EMPTY(&g_lvs_creates));
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs2", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == -EBUSY);
	CU_ASSERT(g_lvs_init_count == 2);
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_examine_done == true);
	CU_ASSERT(g_lvs_load_count == 0);
	g_examine_done = false;
	spdk_delay_us(VBDEV_LVOL_RETRY_US);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 2);
	CU_ASSERT(g_lvserrno == -EPERM);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	ut_reset_unload_faults();

	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
}

/*
 * The base bdev is removed while a create of a store on it is in flight (spdk_lvs_init() not
 * over): stock drops the REMOVE event (no lvs_bdev yet), and the create then claims the base
 * and lists the store, which keeps the base for ever. Here the event is recorded on the
 * create in progress; once spdk_lvs_init() is over, the new store is unloaded (normally: this
 * process created it) instead of claimed, and the create fails with -ENODEV once the base is
 * released. Again with that unload refused once (-EBUSY): retried 10 ms later, the create still
 * in progress until then. And with spdk_lvs_init() failing: no store, its own error reported.
 */
static void
ut_lvol_hotremove_during_lvs_create(void)
{
	int rc, i;

	for (i = 0; i < 3; i++) {
		ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
		ut_reset_load_state();
		g_bs_dev_destroy_count = 0;
		g_lvserrno = 1;
		g_lvol_store = NULL;
		g_lvs_op_defer = true;
		lvol_store_initialize_cb_fail = (i == 2);
		rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
				      lvol_store_op_with_handle_complete, NULL);
		CU_ASSERT(rc == 0);
		SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvs_creates));

		vbdev_lvs_hotremove_cb(&g_bdev);
		CU_ASSERT(TAILQ_FIRST(&g_lvs_creates)->remove_pending);
		CU_ASSERT(g_lvs_unload_count == 0);
		CU_ASSERT(g_lvserrno == 1);

		if (i == 2) {
			/* The stub destroyed bs_dev with the failure, as the blobstore does */
			ut_lvs_op_complete_deferred(-1);
			lvol_store_initialize_cb_fail = false;
			CU_ASSERT(g_lvs_unload_count == 0);
			CU_ASSERT(g_lvserrno == -1);
		} else {
			if (i == 1) {
				g_lvs_unload_refuse_rc = -EBUSY;
				g_lvs_unload_refuse_count = 1;
			}
			ut_lvs_op_complete_deferred(0);
			/* Unloaded, normally, instead of claimed */
			CU_ASSERT(g_lvs_unload_count == 1);
			CU_ASSERT(g_lvs_set_abandoned_count == 0);
			CU_ASSERT(!lvol_already_opened);
			CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
			if (i == 1) {
				/* Refused: the base is still open, and the create not over */
				CU_ASSERT(g_bs_dev_destroy_count == 0);
				CU_ASSERT(g_lvserrno == 1);
				CU_ASSERT(!TAILQ_EMPTY(&g_lvs_creates));
				spdk_delay_us(VBDEV_LVOL_RETRY_US);
				poll_threads();
				CU_ASSERT(g_lvs_unload_count == 2);
			}
			CU_ASSERT(g_lvserrno == -ENODEV);
		}
		CU_ASSERT(g_bs_dev_destroy_count == 1);
		CU_ASSERT(g_lvol_store == NULL);
		CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
		CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
		CU_ASSERT(g_lvs_inflight == 0);
		/* Nothing is left pending */
		spdk_delay_us(10 * VBDEV_LVOL_RETRY_US);
		poll_threads();
		CU_ASSERT(g_lvs_unload_count == (i == 2 ? 0 : i + 1));
	}

	ut_reset_unload_faults();
	ut_reset_load_state();
	g_lvol_store = NULL;
}

/*
 * A rename of a store whose lvols are still opening goes through: the lvols with a bdev get
 * the new alias at once, those still opening (no bdev yet) are skipped by the alias update
 * and get the new name's alias when their bdev is registered.
 */
static void
ut_lvs_rename_during_lvol_open(void)
{
	int num_lvols = g_num_lvols;
	struct lvol_store_bdev *lvs_bdev;
	struct spdk_lvol *opened, *opening;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	ut_reset_load_state();
	g_num_lvols = 2;
	g_lvol_open_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvol_open_deferred_count == 2);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	opened = g_lvol_open_deferred[0].lvol;
	opening = g_lvol_open_deferred[1].lvol;
	snprintf(opened->name, sizeof(opened->name), "lvol1");
	snprintf(opening->name, sizeof(opening->name), "lvol2");
	ut_lvol_open_complete_deferred(0);
	SPDK_CU_ASSERT_FATAL(opened->bdev != NULL);
	CU_ASSERT(opening->bdev == NULL);

	g_lvserrno = -1;
	vbdev_lvs_rename(lvs_bdev->lvs, "lvs_renamed", lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT_STRING_EQUAL(TAILQ_FIRST(&opened->bdev->aliases)->alias.name,
			       "lvs_renamed/lvol1");
	CU_ASSERT(opening->bdev == NULL);

	ut_lvol_open_complete_deferred(0);
	g_lvol_open_defer = false;
	CU_ASSERT(g_examine_done == true);
	SPDK_CU_ASSERT_FATAL(opening->bdev != NULL);
	CU_ASSERT_STRING_EQUAL(TAILQ_FIRST(&opening->bdev->aliases)->alias.name,
			       "lvs_renamed/lvol2");

	ut_lvs_destruct_first();
	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
}

/* The last completion of vbdev_lvs_load_bdev() */
int g_load_cb_count;
struct spdk_lvol_store *g_load_lvs;
int g_load_found;
int g_load_opened;
int g_load_rc;

static void
ut_lvs_load_bdev_cb(void *cb_arg, struct spdk_lvol_store *lvs, int lvols_found, int lvols_opened,
		    int lvserrno)
{
	g_load_cb_count++;
	g_load_lvs = lvs;
	g_load_found = lvols_found;
	g_load_opened = lvols_opened;
	g_load_rc = lvserrno;
}

static void
ut_reset_load_cb(void)
{
	g_load_cb_count = 0;
	g_load_lvs = NULL;
	g_load_found = -1;
	g_load_opened = -1;
	g_load_rc = 1;
}

/*
 * vbdev_lvs_load_bdev() (bdev_lvol_load_lvstore) loads the store on a named bdev, and answers once
 * the load and the lvol opens are over: the store, the lvols lib/lvol found, and those opened (with
 * a bdev). force_recover and zero_on_allocate reach spdk_lvs_load_ext(). A failure reports its own
 * error. The examine counter is never touched.
 */
static void
ut_lvs_load_bdev(void)
{
	int num_lvols = g_num_lvols;
	struct lvol_store_bdev *lvs_bdev;
	int rc;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	ut_reset_load_state();
	g_bdev_auto_examine = false;

	/* Four lvols, all opened */
	g_num_lvols = 4;
	ut_reset_load_cb();
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == 0);
	SPDK_CU_ASSERT_FATAL(g_load_lvs != NULL);
	CU_ASSERT(g_load_found == 4);
	CU_ASSERT(g_load_opened == 4);
	CU_ASSERT(g_registered_bdevs == 4);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	CU_ASSERT(lvs_bdev->lvs == g_load_lvs);
	CU_ASSERT(lvs_bdev->bdev == &g_bdev);
	CU_ASSERT(_vbdev_get_lvol_store_by_uuid(&g_load_lvs->uuid) == g_load_lvs);
	CU_ASSERT(g_lvs_load_force_recover == false);
	CU_ASSERT(g_lvs_load_zero_on_alloc == false);
	CU_ASSERT(g_examine_done == false);
	CU_ASSERT(g_lvs_inflight == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	ut_lvs_destruct_first();

	/* An empty store, named by the bdev's UUID; force_recover and zero_on_allocate */
	ut_reset_load_state();
	g_num_lvols = 0;
	ut_set_zero_on_allocate(true, 0);
	ut_reset_load_cb();
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_UUID, true, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == 0);
	CU_ASSERT(g_load_lvs != NULL);
	CU_ASSERT(g_load_found == 0);
	CU_ASSERT(g_load_opened == 0);
	CU_ASSERT(g_lvs_load_force_recover == true);
	CU_ASSERT(g_lvs_load_zero_on_alloc == true);
	CU_ASSERT(g_examine_done == false);
	ut_lvs_destruct_first();
	ut_set_zero_on_allocate(false, 0);

	/*
	 * It answers only after the opens. Of three lvols, one fails to open, and one opens but
	 * gets no bdev (no memory for it): found 3, opened 1.
	 */
	ut_reset_load_state();
	g_num_lvols = 3;
	g_lvol_open_defer = true;
	ut_reset_load_cb();
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvol_open_deferred_count == 3);
	CU_ASSERT(g_load_cb_count == 0);
	ut_lvol_open_complete_deferred(0);
	ut_lvol_open_complete_deferred(-EIO);
	CU_ASSERT(g_load_cb_count == 0);
	MOCK_SET(calloc, NULL);
	ut_lvol_open_complete_deferred(0);
	MOCK_CLEAR(calloc);
	g_lvol_open_defer = false;
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == 0);
	CU_ASSERT(g_load_lvs != NULL);
	CU_ASSERT(g_load_found == 3);
	CU_ASSERT(g_load_opened == 1);
	CU_ASSERT(g_examine_done == false);
	ut_lvs_destruct_first();

	/* lib/lvol fails the load (recovery found bad metadata): its error */
	ut_reset_load_state();
	g_lvserrno = -EILSEQ;
	ut_reset_load_cb();
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == -EILSEQ);
	CU_ASSERT(g_load_lvs == NULL);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	g_lvserrno = 0;

	/* The claim fails: the store is abandoned and unloaded, the error reported */
	ut_reset_load_state();
	g_num_lvols = 1;
	g_bs_bdev_claim_rc = -EPERM;
	ut_reset_load_cb();
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == -EPERM);
	CU_ASSERT(g_load_lvs == NULL);
	CU_ASSERT(g_lvs_unload_abandoned);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	ut_reset_unload_faults();

	/* The base cannot be opened for writing */
	ut_reset_load_state();
	lvol_already_opened = true;
	ut_reset_load_cb();
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == -EINVAL);
	CU_ASSERT(g_lvs_load_count == 0);
	lvol_already_opened = false;

	/* No memory for the load */
	ut_reset_load_state();
	ut_reset_load_cb();
	MOCK_SET(calloc, NULL);
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	MOCK_CLEAR(calloc);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == -ENOMEM);
	CU_ASSERT(g_lvs_load_count == 0);

	CU_ASSERT(g_examine_done == false);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	CU_ASSERT(g_lvs_inflight == 0);
	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
}

/*
 * vbdev_lvs_load_bdev() refuses, without calling back, in this order: auto examine on (-EPERM),
 * no such bdev (-ENODEV), a bdev with metadata (-EINVAL), a store on the bdev already, being
 * removed or not (-EEXIST), a load of the bdev in progress (-EBUSY).
 */
static void
ut_lvs_load_bdev_refused(void)
{
	int num_lvols = g_num_lvols;
	struct lvol_store_bdev *lvs_bdev;
	int rc;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	ut_reset_load_state();
	ut_reset_load_cb();
	g_num_lvols = 1;

	rc = vbdev_lvs_load_bdev(NULL, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EINVAL);
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, NULL, NULL);
	CU_ASSERT(rc == -EINVAL);

	/* Auto examine first, even for a bdev that does not exist */
	g_bdev_auto_examine = true;
	rc = vbdev_lvs_load_bdev("no_such_bdev", false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EPERM);
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EPERM);
	g_bdev_auto_examine = false;

	rc = vbdev_lvs_load_bdev("no_such_bdev", false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -ENODEV);

	g_bdev.md_len = 8;
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EINVAL);
	g_bdev.md_len = 0;
	CU_ASSERT(g_lvs_load_count == 0);

	/* A store on the bdev, whether its removal is in progress or not */
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_load_rc == 0);
	lvs_bdev = TAILQ_FIRST(&g_spdk_lvol_pairs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EEXIST);
	lvs_bdev->removal_in_progress = true;
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EEXIST);
	lvs_bdev->removal_in_progress = false;
	ut_lvs_destruct_first();
	CU_ASSERT(g_lvs_load_count == 1);

	/* A load in progress: examine's, while lib/lvol loads */
	ut_reset_load_state();
	g_lvs_op_defer = true;
	vbdev_lvs_examine_disk(&g_bdev);
	CU_ASSERT(g_lvs_load_count == 1);
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EBUSY);
	CU_ASSERT(g_lvs_load_count == 1);
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_examine_done == true);
	ut_lvs_destruct_first();

	/* The load RPC's own, while lib/lvol loads, then while its lvols open (store listed) */
	ut_reset_load_state();
	ut_reset_load_cb();
	g_lvs_op_defer = true;
	g_lvol_open_defer = true;
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EBUSY);
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_lvol_open_deferred_count == 1);
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EEXIST);
	CU_ASSERT(g_load_cb_count == 0);
	ut_lvol_open_complete_deferred(0);
	g_lvol_open_defer = false;
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == 0);
	CU_ASSERT(g_lvs_load_count == 1);
	ut_lvs_destruct_first();

	/*
	 * A create of a store on the bdev in progress: while spdk_lvs_init() runs, then while the
	 * store it made is unloaded after its claim failed (the base is still open)
	 */
	ut_reset_load_state();
	ut_reset_load_cb();
	g_lvs_op_defer = true;
	g_lvserrno = 1;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EBUSY);
	g_bs_bdev_claim_rc = -EPERM;
	g_lvs_unload_refuse_rc = -EBUSY;
	g_lvs_unload_refuse_count = 1;
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvserrno == 1);
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EBUSY);
	spdk_delay_us(VBDEV_LVOL_RETRY_US);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 2);
	CU_ASSERT(g_lvserrno == -EPERM);
	CU_ASSERT(g_lvs_load_count == 0);
	CU_ASSERT(g_load_cb_count == 0);
	ut_reset_unload_faults();
	/* The create is over: the load goes ahead (g_lvserrno is lvs_load()'s result) */
	g_lvserrno = 0;
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_load_rc == 0);
	CU_ASSERT(g_lvs_load_count == 1);
	ut_lvs_destruct_first();

	/*
	 * A create waiting for the load RPC's load: the load answers first (no store, -EILSEQ);
	 * while the first load runs, a second one is refused (-EBUSY); after it, before the create
	 * has started from a message, a load goes ahead (the waiting create holds nothing), and
	 * the create waits for it too; then the create goes ahead, and the bdev holds its store
	 * (-EEXIST).
	 */
	ut_reset_load_state();
	ut_reset_load_cb();
	g_lvs_op_defer = true;
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	g_lvserrno = 1;
	g_lvol_store = NULL;
	rc = vbdev_lvs_create(DEFAULT_BDEV_NAME, "lvs", 0, LVS_CLEAR_WITH_UNMAP, 0,
			      lvol_store_op_with_handle_complete, NULL);
	CU_ASSERT(rc == 0);
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EBUSY);
	ut_lvs_load_fail_deferred(-EILSEQ);
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == -EILSEQ);
	CU_ASSERT(g_lvserrno == 1);
	g_lvs_op_defer = true;
	g_lvserrno = 0;
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	g_lvserrno = 1;
	CU_ASSERT(rc == 0);
	CU_ASSERT(g_lvs_load_count == 2);
	poll_threads();
	CU_ASSERT(g_lvserrno == 1);
	SPDK_CU_ASSERT_FATAL(!TAILQ_EMPTY(&g_lvs_creates));
	CU_ASSERT(TAILQ_FIRST(&g_lvs_creates)->waiting);
	ut_lvs_load_fail_deferred(-EILSEQ);
	CU_ASSERT(g_load_cb_count == 2);
	CU_ASSERT(g_load_rc == -EILSEQ);
	CU_ASSERT(g_lvserrno == 1);
	poll_threads();
	CU_ASSERT(g_lvserrno == 0);
	SPDK_CU_ASSERT_FATAL(g_lvol_store != NULL);
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == -EEXIST);
	CU_ASSERT(g_lvs_load_count == 2);
	CU_ASSERT(g_load_cb_count == 2);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_creates));
	ut_lvs_destruct_first();

	CU_ASSERT(g_examine_done == false);
	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
}

/*
 * The base bdev is removed during a load by vbdev_lvs_load_bdev(), while lib/lvol loads or while
 * the lvols open: the load fails with -ENODEV once the store is unloaded with abandon. If lib/lvol
 * refuses the unload at the end of the opens, the load fails with -ENODEV at once, and the store,
 * still listed, is unloaded by the hot-remove retry 10 ms later.
 */
static void
ut_lvs_load_bdev_hotremove(void)
{
	int num_lvols = g_num_lvols;
	int rc;

	ut_init_bdev(DEFAULT_BDEV_NAME, DEFAULT_BDEV_UUID);
	ut_reset_load_state();
	g_num_lvols = 1;

	ut_reset_load_cb();
	g_lvs_op_defer = true;
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	vbdev_lvs_hotremove_cb(&g_bdev);
	CU_ASSERT(g_load_cb_count == 0);
	ut_lvs_op_complete_deferred(0);
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == -ENODEV);
	CU_ASSERT(g_load_lvs == NULL);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvs_unload_abandoned);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_load_state();
	ut_reset_load_cb();
	g_lvol_open_defer = true;
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	vbdev_lvs_hotremove_cb(&g_bdev);
	CU_ASSERT(g_lvs_unload_count == 0);
	ut_lvol_open_complete_deferred(0);
	g_lvol_open_defer = false;
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == -ENODEV);
	CU_ASSERT(g_load_lvs == NULL);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvs_unload_abandoned);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_load_state();
	ut_reset_load_cb();
	g_lvol_open_defer = true;
	rc = vbdev_lvs_load_bdev(DEFAULT_BDEV_NAME, false, ut_lvs_load_bdev_cb, NULL);
	CU_ASSERT(rc == 0);
	vbdev_lvs_hotremove_cb(&g_bdev);
	g_lvs_unload_refuse_rc = -EBUSY;
	g_lvs_unload_refuse_count = 1;
	ut_lvol_open_complete_deferred(0);
	g_lvol_open_defer = false;
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_load_rc == -ENODEV);
	CU_ASSERT(g_load_lvs == NULL);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(!TAILQ_EMPTY(&g_spdk_lvol_pairs));
	spdk_delay_us(VBDEV_LVOL_RETRY_US);
	poll_threads();
	CU_ASSERT(g_load_cb_count == 1);
	CU_ASSERT(g_lvs_unload_count == 2);
	CU_ASSERT(g_lvs_unload_abandoned);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	CU_ASSERT(g_examine_done == false);
	CU_ASSERT(TAILQ_EMPTY(&g_lvs_loads));
	ut_reset_unload_faults();
	ut_reset_load_state();
	g_num_lvols = num_lvols;
	g_lvol_store = NULL;
}

/* The completion of an unload as bdev_lvol_unload_lvstore sees it */
int g_unload_cb_count;
int g_unload_rc;
/* g_bs_dev_destroy_count when the unload called back: the base was released before */
int g_unload_cb_bs_dev_destroys;

static void
ut_unload_cb(void *cb_arg, int lvserrno)
{
	g_unload_cb_count++;
	g_unload_rc = lvserrno;
	g_unload_cb_bs_dev_destroys = g_bs_dev_destroy_count;
}

/*
 * What bdev_lvol_unload_lvstore does: find the store by UUID or by name, then
 * vbdev_lvs_unload_ext(lvs, abandon). It answers from the completion only, once the base's
 * bs_dev is destroyed (its descriptor closed, its claim released), and a store that is gone is
 * not found any more (a second unload gets -ENODEV). With abandon, the store is abandoned before
 * its lvol is closed. A refused unload (-EBUSY or -ENOMEM) answers its error and leaves the store
 * loaded and listed: found again, and a later unload goes through. A refused unload with abandon
 * has abandoned the store all the same (it writes nothing more while the agent retries).
 */
static void
ut_lvs_unload_rpc_path(void)
{
	struct spdk_lvol_store *lvs;
	char uuid_str[SPDK_UUID_STRING_LEN];
	int abandon, destroys;

	for (abandon = 0; abandon < 2; abandon++) {
		lvs = ut_lvs_create_with_lvol();
		ut_reset_load_state();
		spdk_uuid_fmt_lower(uuid_str, sizeof(uuid_str), &lvs->uuid);
		CU_ASSERT(vbdev_get_lvol_store_by_uuid(uuid_str) == lvs);
		SPDK_CU_ASSERT_FATAL(vbdev_get_lvol_store_by_name("lvs") == lvs);

		g_unload_cb_count = 0;
		destroys = g_bs_dev_destroy_count;
		vbdev_lvs_unload_ext(lvs, abandon, ut_unload_cb, NULL);
		CU_ASSERT(g_unload_cb_count == 1);
		CU_ASSERT(g_unload_rc == 0);
		CU_ASSERT(g_unload_cb_bs_dev_destroys == destroys + 1);
		CU_ASSERT(g_lvs_set_abandoned_count == abandon);
		CU_ASSERT(g_lvol_close_count == 1);
		CU_ASSERT(g_lvol_close_abandoned == (abandon == 1));
		CU_ASSERT(g_lvs_unload_abandoned == (abandon == 1));
		CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
		/* A second unload finds nothing (-ENODEV) */
		CU_ASSERT(vbdev_get_lvol_store_by_uuid(uuid_str) == NULL);
		CU_ASSERT(vbdev_get_lvol_store_by_name("lvs") == NULL);
	}

	/* Refused by lib/lvol: the error, and the store stays listed */
	lvs = ut_lvs_create_with_lvol();
	ut_reset_load_state();
	g_lvs_unload_refuse_rc = -EBUSY;
	g_lvs_unload_refuse_count = 1;
	g_unload_cb_count = 0;
	destroys = g_bs_dev_destroy_count;
	vbdev_lvs_unload_ext(lvs, false, ut_unload_cb, NULL);
	CU_ASSERT(g_unload_cb_count == 1);
	CU_ASSERT(g_unload_rc == -EBUSY);
	CU_ASSERT(g_bs_dev_destroy_count == destroys);
	CU_ASSERT(vbdev_get_lvol_store_by_name("lvs") == lvs);
	CU_ASSERT(!TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/* Refused for lack of memory for the request, with abandon: abandoned, still listed */
	g_unload_cb_count = 0;
	MOCK_SET(calloc, NULL);
	vbdev_lvs_unload_ext(lvs, true, ut_unload_cb, NULL);
	MOCK_CLEAR(calloc);
	CU_ASSERT(g_unload_cb_count == 1);
	CU_ASSERT(g_unload_rc == -ENOMEM);
	CU_ASSERT(g_lvs_set_abandoned_count == 1);
	CU_ASSERT(g_lvs_abandoned == lvs);
	CU_ASSERT(g_bs_dev_destroy_count == destroys);
	CU_ASSERT(vbdev_get_lvol_store_by_name("lvs") == lvs);

	/* The retry goes through, with the store abandoned */
	g_unload_cb_count = 0;
	vbdev_lvs_unload_ext(lvs, true, ut_unload_cb, NULL);
	CU_ASSERT(g_unload_cb_count == 1);
	CU_ASSERT(g_unload_rc == 0);
	CU_ASSERT(g_lvs_set_abandoned_count == 2);
	CU_ASSERT(g_lvs_unload_abandoned);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	ut_reset_unload_faults();
	ut_reset_load_state();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/* The ranges vbdev_lvol_foreach_cluster_range() gave, and how it should answer */
#define UT_MAX_RANGES 64
static uint64_t g_ut_ranges[UT_MAX_RANGES][2];
static uint32_t g_ut_range_count;
static uint32_t g_ut_range_fail_at;

static int
ut_record_range(void *ctx, uint64_t first, uint64_t count)
{
	CU_ASSERT(ctx == &g_ut_range_count);
	SPDK_CU_ASSERT_FATAL(g_ut_range_count < UT_MAX_RANGES);
	g_ut_ranges[g_ut_range_count][0] = first;
	g_ut_ranges[g_ut_range_count][1] = count;
	g_ut_range_count++;

	return g_ut_range_count == g_ut_range_fail_at ? -ENOSPC : 0;
}

/* One page from start; *next and *more get UINT64_MAX and true first, to see them set */
static int
ut_range_page(const struct spdk_bit_array *clusters, uint64_t start, uint32_t max,
	      uint64_t *next, bool *more)
{
	g_ut_range_count = 0;
	*next = UINT64_MAX;
	*more = true;
	return vbdev_lvol_foreach_cluster_range(clusters, start, max, ut_record_range,
						&g_ut_range_count, next, more);
}

static bool
ut_range_is(uint32_t i, uint64_t first, uint64_t count)
{
	return i < g_ut_range_count && g_ut_ranges[i][0] == first && g_ut_ranges[i][1] == count;
}

/*
 * vbdev_lvol_foreach_cluster_range() gives the runs of set bits in order, at most max_ranges of
 * them, the first one cut at start_cluster; a page ends at the end of a run, and next_cluster and
 * more lead to the next page, so the pages of one walk give the runs once each. A walk that
 * reaches the end says so with next_cluster at the capacity and more false, also when a full page
 * takes the last run (no empty last page). The page is checked before any run is given: a start
 * past the capacity, max_ranges 0 or more than VBDEV_LVOL_CLUSTER_RANGES_MAX fail with -EINVAL,
 * as vbdev_lvol_cluster_ranges_check() does. An error of the callback stops the walk.
 */
static void
ut_lvol_cluster_ranges(void)
{
	struct spdk_bit_array *clusters;
	uint64_t next;
	bool more;
	uint32_t i;

	CU_ASSERT(VBDEV_LVOL_CLUSTER_RANGES_DEFAULT == 16384);
	CU_ASSERT(VBDEV_LVOL_CLUSTER_RANGES_MAX == 65536);
	g_ut_range_fail_at = 0;
	clusters = spdk_bit_array_create(130);
	SPDK_CU_ASSERT_FATAL(clusters != NULL);

	/* Nothing set: no range, the end */
	CU_ASSERT(ut_range_page(clusters, 0, 16, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 0);
	CU_ASSERT(next == 130 && !more);

	/* {0..4, 10, 12, 13, 129}: four runs, the last one ending at the capacity */
	for (i = 0; i < 5; i++) {
		spdk_bit_array_set(clusters, i);
	}
	spdk_bit_array_set(clusters, 10);
	spdk_bit_array_set(clusters, 12);
	spdk_bit_array_set(clusters, 13);
	spdk_bit_array_set(clusters, 129);
	CU_ASSERT(ut_range_page(clusters, 0, 16, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 4);
	CU_ASSERT(ut_range_is(0, 0, 5) && ut_range_is(1, 10, 1) && ut_range_is(2, 12, 2) &&
		  ut_range_is(3, 129, 1));
	CU_ASSERT(next == 130 && !more);

	/* Pages of 2: the first ends after [10, 1], the second gives the rest and is the last */
	CU_ASSERT(ut_range_page(clusters, 0, 2, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 2);
	CU_ASSERT(ut_range_is(0, 0, 5) && ut_range_is(1, 10, 1));
	CU_ASSERT(next == 11 && more);
	CU_ASSERT(ut_range_page(clusters, next, 2, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 2);
	CU_ASSERT(ut_range_is(0, 12, 2) && ut_range_is(1, 129, 1));
	CU_ASSERT(next == 130 && !more);

	/* Pages of 1: four pages, the last full one is the last page */
	next = 0;
	for (i = 0; i < 4; i++) {
		CU_ASSERT(ut_range_page(clusters, next, 1, &next, &more) == 0);
		CU_ASSERT(g_ut_range_count == 1);
		CU_ASSERT(more == (i < 3));
	}
	CU_ASSERT(ut_range_is(0, 129, 1));
	CU_ASSERT(next == 130);

	/* A start inside a run cuts it; a start in a gap skips to the next run */
	CU_ASSERT(ut_range_page(clusters, 2, 16, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 4 && ut_range_is(0, 2, 3) && ut_range_is(1, 10, 1));
	CU_ASSERT(ut_range_page(clusters, 5, 1, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 1 && ut_range_is(0, 10, 1));
	CU_ASSERT(next == 11 && more);
	CU_ASSERT(ut_range_page(clusters, 14, 16, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 1 && ut_range_is(0, 129, 1));
	CU_ASSERT(next == 130 && !more);

	/* A start at the capacity: an empty last page */
	CU_ASSERT(ut_range_page(clusters, 130, 16, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 0);
	CU_ASSERT(next == 130 && !more);

	/* Refused before any range: start past the capacity, max_ranges 0 or above the limit */
	CU_ASSERT(ut_range_page(clusters, 131, 16, &next, &more) == -EINVAL);
	CU_ASSERT(ut_range_page(clusters, UINT64_MAX, 16, &next, &more) == -EINVAL);
	CU_ASSERT(ut_range_page(clusters, 1ULL << 32, 16, &next, &more) == -EINVAL);
	CU_ASSERT(ut_range_page(clusters, 0, 0, &next, &more) == -EINVAL);
	CU_ASSERT(ut_range_page(clusters, 0, VBDEV_LVOL_CLUSTER_RANGES_MAX + 1, &next,
				&more) == -EINVAL);
	CU_ASSERT(ut_range_page(clusters, 0, UINT32_MAX, &next, &more) == -EINVAL);
	CU_ASSERT(g_ut_range_count == 0);
	CU_ASSERT(next == UINT64_MAX && more);
	CU_ASSERT(vbdev_lvol_cluster_ranges_check(clusters, 130, 1) == 0);
	CU_ASSERT(vbdev_lvol_cluster_ranges_check(clusters, 131, 1) == -EINVAL);
	CU_ASSERT(vbdev_lvol_cluster_ranges_check(clusters, 0, 0) == -EINVAL);
	CU_ASSERT(vbdev_lvol_cluster_ranges_check(clusters, 0, VBDEV_LVOL_CLUSTER_RANGES_MAX) == 0);
	CU_ASSERT(vbdev_lvol_cluster_ranges_check(clusters, 0,
			VBDEV_LVOL_CLUSTER_RANGES_MAX + 1) == -EINVAL);
	CU_ASSERT(ut_range_page(clusters, 0, VBDEV_LVOL_CLUSTER_RANGES_MAX, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 4);

	/* The callback fails on its second range: the walk stops there with its error */
	g_ut_range_fail_at = 2;
	CU_ASSERT(ut_range_page(clusters, 0, 16, &next, &more) == -ENOSPC);
	CU_ASSERT(g_ut_range_count == 2);
	CU_ASSERT(next == UINT64_MAX && more);
	g_ut_range_fail_at = 0;

	/* Everything set: one run of the whole capacity */
	for (i = 0; i < 130; i++) {
		spdk_bit_array_set(clusters, i);
	}
	CU_ASSERT(ut_range_page(clusters, 0, 1, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 1 && ut_range_is(0, 0, 130));
	CU_ASSERT(next == 130 && !more);
	CU_ASSERT(ut_range_page(clusters, 129, 1, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 1 && ut_range_is(0, 129, 1));
	CU_ASSERT(next == 130 && !more);

	/* Alternating bits over more than one word: 65 runs of one, in pages of 64 */
	spdk_bit_array_clear_mask(clusters);
	for (i = 0; i < 130; i += 2) {
		spdk_bit_array_set(clusters, i);
	}
	CU_ASSERT(ut_range_page(clusters, 0, 64, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 64);
	for (i = 0; i < 64; i++) {
		CU_ASSERT(ut_range_is(i, 2 * i, 1));
	}
	CU_ASSERT(next == 127 && more);
	CU_ASSERT(ut_range_page(clusters, next, 64, &next, &more) == 0);
	CU_ASSERT(g_ut_range_count == 1 && ut_range_is(0, 128, 1));
	CU_ASSERT(next == 130 && !more);

	spdk_bit_array_free(&clusters);
}

/* What the fake spdk_blob_get_allocated_clusters() got and answers */
static int g_blob_allocated_clusters_calls;
static struct spdk_blob *g_blob_allocated_clusters_blob;
static int g_blob_allocated_clusters_rc;
static const char g_blob_allocated_clusters_esnap_id[] = DEFAULT_BDEV_UUID;

int
spdk_blob_get_allocated_clusters(struct spdk_blob *blob, struct spdk_bit_array **clusters,
				 const void **esnap_id, size_t *esnap_id_len)
{
	g_blob_allocated_clusters_calls++;
	g_blob_allocated_clusters_blob = blob;
	if (g_blob_allocated_clusters_rc != 0) {
		return g_blob_allocated_clusters_rc;
	}
	*clusters = spdk_bit_array_create(10);
	SPDK_CU_ASSERT_FATAL(*clusters != NULL);
	spdk_bit_array_set(*clusters, 3);
	*esnap_id = g_blob_allocated_clusters_esnap_id;
	*esnap_id_len = sizeof(g_blob_allocated_clusters_esnap_id);
	return 0;
}

/* vbdev_lvol_get_allocated_clusters() of lvol: its value; the outputs untouched unless it is 0 */
static int
ut_lvol_allocated_clusters(struct spdk_lvol *lvol, struct spdk_bit_array **clusters,
			   const void **esnap_id, size_t *esnap_id_len)
{
	int rc;

	*clusters = (struct spdk_bit_array *)&g_blob_allocated_clusters_calls;
	*esnap_id = &g_blob_allocated_clusters_calls;
	*esnap_id_len = SIZE_MAX;
	rc = vbdev_lvol_get_allocated_clusters(lvol, clusters, esnap_id, esnap_id_len);
	if (rc != 0) {
		CU_ASSERT(*clusters == (struct spdk_bit_array *)&g_blob_allocated_clusters_calls);
		CU_ASSERT(*esnap_id == &g_blob_allocated_clusters_calls);
		CU_ASSERT(*esnap_id_len == SIZE_MAX);
	}
	return rc;
}

/*
 * vbdev_lvol_get_allocated_clusters() asks lib/blob for the lvol's blob only while the lvol is
 * open and stays so: -ENODEV for an lvol without a reference or without a blob, and for one of a
 * store being unloaded or destroyed; -EBUSY while lib/lvol closes it. Otherwise it returns what
 * spdk_blob_get_allocated_clusters() of the blob returns, the -EBUSY of an operation in the
 * chain included, and passes the set and the external snapshot's id through.
 */
static void
ut_lvol_get_allocated_clusters(void)
{
	struct spdk_lvol_store *lvs;
	struct lvol_store_bdev *lvs_bdev;
	struct spdk_lvol *lvol;
	struct spdk_bit_array *clusters;
	const void *esnap_id;
	size_t esnap_id_len;
	int blob;

	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	lvs_bdev = vbdev_get_lvs_bdev_by_lvs(lvs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	g_blob_allocated_clusters_calls = 0;
	g_blob_allocated_clusters_rc = 0;

	/* Not open: no blob, or no reference */
	CU_ASSERT(lvol->ref_count == 1 && lvol->blob == NULL);
	CU_ASSERT(ut_lvol_allocated_clusters(lvol, &clusters, &esnap_id, &esnap_id_len) == -ENODEV);
	lvol->blob = (struct spdk_blob *)&blob;
	lvol->ref_count = 0;
	CU_ASSERT(ut_lvol_allocated_clusters(lvol, &clusters, &esnap_id, &esnap_id_len) == -ENODEV);
	lvol->ref_count = 1;

	/* Its store being removed */
	lvs_bdev->removal_in_progress = true;
	CU_ASSERT(ut_lvol_allocated_clusters(lvol, &clusters, &esnap_id, &esnap_id_len) == -ENODEV);
	lvs_bdev->removal_in_progress = false;

	/* Being closed */
	lvol->action_in_progress = true;
	CU_ASSERT(ut_lvol_allocated_clusters(lvol, &clusters, &esnap_id, &esnap_id_len) == -EBUSY);
	lvol->action_in_progress = false;
	CU_ASSERT(g_blob_allocated_clusters_calls == 0);

	/* Open: lib/blob's answer for its blob */
	CU_ASSERT(ut_lvol_allocated_clusters(lvol, &clusters, &esnap_id, &esnap_id_len) == 0);
	CU_ASSERT(g_blob_allocated_clusters_calls == 1);
	CU_ASSERT(g_blob_allocated_clusters_blob == lvol->blob);
	SPDK_CU_ASSERT_FATAL(clusters != NULL);
	CU_ASSERT(spdk_bit_array_capacity(clusters) == 10);
	CU_ASSERT(spdk_bit_array_count_set(clusters) == 1 && spdk_bit_array_get(clusters, 3));
	CU_ASSERT(esnap_id == g_blob_allocated_clusters_esnap_id);
	CU_ASSERT(esnap_id_len == sizeof(g_blob_allocated_clusters_esnap_id));
	spdk_bit_array_free(&clusters);

	/* lib/blob refuses: an operation in the chain */
	g_blob_allocated_clusters_rc = -EBUSY;
	CU_ASSERT(ut_lvol_allocated_clusters(lvol, &clusters, &esnap_id, &esnap_id_len) == -EBUSY);
	CU_ASSERT(g_blob_allocated_clusters_calls == 2);
	CU_ASSERT(g_blob_allocated_clusters_blob == lvol->blob);
	g_blob_allocated_clusters_rc = 0;

	lvol->blob = NULL;
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	g_lvol_store = NULL;
	g_lvol = NULL;
}

/*
 * vbdev_lvol_count_unallocated_clusters(): the clusters of a range that the lvol does not map,
 * with the fake blob whose io units from g_blob_allocated_io_unit_offset (20) on are allocated;
 * -EINVAL for a range past the end, -ENODEV for a closed lvol (no blob).
 */
static void
ut_lvol_count_unallocated(struct spdk_lvol *lvol)
{
	int cluster_size = g_cluster_size;
	int num_clusters = g_num_clusters;
	struct spdk_blob *blob = lvol->blob;
	int fake_blob;
	uint64_t count;

	lvol->blob = (struct spdk_blob *)&fake_blob;
	g_num_clusters = 30;

	/* One io unit per cluster: clusters 0 to 19 unallocated */
	g_cluster_size = SPDK_BS_PAGE_SIZE;
	count = UINT64_MAX;
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 15, 10, &count) == 0 && count == 5);
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 0, 30, &count) == 0 && count == 20);
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 5, 10, &count) == 0 && count == 10);
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 20, 10, &count) == 0 && count == 0);
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 30, 0, &count) == 0 && count == 0);
	count = 77;
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 25, 6, &count) == -EINVAL);
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 31, 0, &count) == -EINVAL);
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 1, UINT64_MAX, &count) == -EINVAL);
	CU_ASSERT(count == 77);

	/* Four io units per cluster: io unit 20 starts cluster 5 */
	g_cluster_size = 4 * SPDK_BS_PAGE_SIZE;
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 0, 8, &count) == 0 && count == 5);
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 3, 1, &count) == 0 && count == 1);
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 5, 25, &count) == 0 && count == 0);

	/* Closed */
	lvol->blob = NULL;
	CU_ASSERT(vbdev_lvol_count_unallocated_clusters(lvol, 0, 1, &count) == -ENODEV);

	lvol->blob = blob;
	g_cluster_size = cluster_size;
	g_num_clusters = num_clusters;
}

/*
 * The detach guard: with parent, an open esnap clone that is not degraded is detached only if
 * parent equals its external snapshot id (the case ignored); otherwise -EINVAL and lib/lvol is
 * not called. Without parent, and on an lvol that is not an esnap clone (a thin lvol without a
 * parent: detached already, the lean of a retried detach) or is degraded, nothing is compared
 * and lib/lvol decides.
 */
static void
ut_lvol_detach_guard(struct spdk_lvol *lvol)
{
	static const char *ids[] = { NULL, DEFAULT_BDEV_UUID, "A27FD8FE-D4B9-431E-A044-271016228CE4" };
	int calls = g_lvol_detach_op.calls;
	size_t i;

	g_blob_esnap_id = DEFAULT_BDEV_UUID;
	MOCK_SET(spdk_blob_is_esnap_clone, true);

	/* A guard that does not match: not the id, a prefix of it, the id and more */
	g_lvolerrno = -1;
	vbdev_lvol_detach_external_parent(lvol, "00000000-0000-0000-0000-000000000000",
					  vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -EINVAL);
	g_lvolerrno = -1;
	vbdev_lvol_detach_external_parent(lvol, "a27fd8fe", vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -EINVAL);
	g_lvolerrno = -1;
	vbdev_lvol_detach_external_parent(lvol, DEFAULT_BDEV_UUID "0", vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -EINVAL);
	CU_ASSERT(g_lvol_detach_op.calls == calls);
	CU_ASSERT(!lvol->parent_op_in_progress);

	/* No guard, the id, the id in upper case: detached */
	for (i = 0; i < SPDK_COUNTOF(ids); i++) {
		g_lvolerrno = -1;
		vbdev_lvol_detach_external_parent(lvol, ids[i], vbdev_lvol_op_complete, NULL);
		CU_ASSERT(g_lvolerrno == -1);
		CU_ASSERT(g_lvol_detach_op.calls == ++calls);
		CU_ASSERT(g_lvol_detach_op.lvol == lvol);
		ut_lvol_parent_op_complete(&g_lvol_detach_op, 0);
		CU_ASSERT(g_lvolerrno == 0);
	}

	/* Not an esnap clone any more (detached, or never one), or degraded: not compared */
	MOCK_SET(spdk_blob_is_esnap_clone, false);
	g_blob_esnap_id = NULL;
	vbdev_lvol_detach_external_parent(lvol, "00000000-0000-0000-0000-000000000000",
					  vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvol_detach_op.calls == ++calls);
	ut_lvol_parent_op_complete(&g_lvol_detach_op, 0);
	CU_ASSERT(g_lvolerrno == 0);
	MOCK_SET(spdk_blob_is_esnap_clone, true);
	g_blob_esnap_id = DEFAULT_BDEV_UUID;
	MOCK_SET(spdk_lvol_is_degraded, true);
	vbdev_lvol_detach_external_parent(lvol, "00000000-0000-0000-0000-000000000000",
					  vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvol_detach_op.calls == ++calls);
	ut_lvol_parent_op_complete(&g_lvol_detach_op, -ENODEV);
	CU_ASSERT(g_lvolerrno == -ENODEV);
	MOCK_SET(spdk_lvol_is_degraded, false);
	MOCK_CLEAR(spdk_lvol_is_degraded);
	MOCK_SET(spdk_blob_is_esnap_clone, false);
	MOCK_CLEAR(spdk_blob_is_esnap_clone);
	g_blob_esnap_id = NULL;
}

/*
 * While a hydrate or a detach of an lvol is in flight (lib/lvol's parent_op_in_progress), the
 * lvol bdev module refuses a delete of the lvol and an unload or a destroy of its store with
 * -EBUSY before it touches anything: the bdev stays registered, the lvol open, the store listed.
 * A removal of the base bdev retries the unload until the operation is over. At shutdown, the
 * unload after the last close is refused by lib/lvol and retried until then. The glue answers
 * -ENODEV, without lib/lvol, for a store being removed, and passes the range and the lvol on.
 */
static void
ut_lvol_hydrate_detach(void)
{
	struct spdk_lvol_store *lvs;
	struct lvol_store_bdev *lvs_bdev;
	struct spdk_lvol *lvol;
	struct spdk_bdev *bdev;

	memset(&g_lvol_hydrate_op, 0, sizeof(g_lvol_hydrate_op));
	memset(&g_lvol_detach_op, 0, sizeof(g_lvol_detach_op));
	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	lvs_bdev = vbdev_get_lvs_bdev_by_lvs(lvs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	bdev = lvol->bdev;
	SPDK_CU_ASSERT_FATAL(bdev != NULL);

	ut_lvol_count_unallocated(lvol);

	/* The store being removed: -ENODEV, lib/lvol not called */
	lvs_bdev->removal_in_progress = true;
	g_lvolerrno = -1;
	vbdev_lvol_hydrate_range(lvol, 0, 1, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -ENODEV);
	g_lvolerrno = -1;
	vbdev_lvol_detach_external_parent(lvol, NULL, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -ENODEV);
	lvs_bdev->removal_in_progress = false;
	CU_ASSERT(g_lvol_hydrate_op.calls == 0 && g_lvol_detach_op.calls == 0);

	ut_lvol_detach_guard(lvol);

	/* A hydrate in flight: the range and the lvol reach lib/lvol */
	g_lvolerrno = -1;
	vbdev_lvol_hydrate_range(lvol, 7, 9, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvol_hydrate_op.calls == 1);
	CU_ASSERT(g_lvol_hydrate_op.lvol == lvol);
	CU_ASSERT(g_lvol_hydrate_op.start_cluster == 7 && g_lvol_hydrate_op.num_clusters == 9);
	CU_ASSERT(g_lvolerrno == -1);

	/* Delete, unload and destroy refused, nothing touched */
	g_lvol_close_count = 0;
	g_lvs_unload_count = 0;
	g_lvs_destroy_count = 0;
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == -EBUSY);
	g_lvserrno = -1;
	vbdev_lvs_unload(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EBUSY);
	g_lvserrno = -1;
	vbdev_lvs_unload_ext(lvs, true, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EBUSY);
	g_lvserrno = -1;
	vbdev_lvs_destruct(lvs, lvol_store_op_complete, NULL);
	CU_ASSERT(g_lvserrno == -EBUSY);
	CU_ASSERT(g_lvol_close_count == 0);
	CU_ASSERT(g_lvs_unload_count == 0 && g_lvs_destroy_count == 0);
	CU_ASSERT(lvol->bdev == bdev && lvol->ref_count == 1);
	CU_ASSERT(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
	CU_ASSERT(!lvs_bdev->removal_in_progress && lvs_bdev->req == NULL);
	CU_ASSERT(vbdev_get_lvol_store_by_name("lvs") == lvs);
	/* The abandon of vbdev_lvs_unload_ext() comes first, also when the unload is refused */
	g_lvs_abandoned = NULL;

	/* It completes; then the delete goes through */
	ut_lvol_parent_op_complete(&g_lvol_hydrate_op, 0);
	CU_ASSERT(g_lvolerrno == 0);
	g_lvolerrno = -1;
	vbdev_lvol_destroy(lvol, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvolerrno == 0);
	CU_ASSERT(TAILQ_EMPTY(&lvs->lvols));
	ut_lvs_destruct_first();

	/* The base bdev goes away during a detach: its unload is retried until the detach is over */
	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	lvs_bdev = vbdev_get_lvs_bdev_by_lvs(lvs);
	SPDK_CU_ASSERT_FATAL(lvs_bdev != NULL);
	vbdev_lvol_detach_external_parent(lvol, NULL, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(g_lvol_detach_op.lvol == lvol && lvol->parent_op_in_progress);
	g_lvs_unload_count = 0;
	g_lvol_close_count = 0;
	vbdev_lvs_hotremove_cb(&g_bdev);
	CU_ASSERT(lvs_bdev->base_removed);
	CU_ASSERT(lvs_bdev->unload_retry_poller != NULL);
	spdk_delay_us(10 * 1000);
	poll_threads();
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvol_close_count == 0 && g_lvs_unload_count == 0);
	CU_ASSERT(TAILQ_FIRST(&g_spdk_lvol_pairs) == lvs_bdev);
	g_lvolerrno = -1;
	ut_lvol_parent_op_complete(&g_lvol_detach_op, 0);
	CU_ASSERT(g_lvolerrno == 0);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvol_close_count == 1 && g_lvs_unload_count == 1);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));

	/*
	 * Shutdown during a hydrate: the last close's unload is refused by lib/lvol (modeled by the
	 * precheck) and retried until the hydrate is over; the close itself is not refused.
	 */
	lvs = ut_lvs_create_with_lvol();
	lvol = g_lvol;
	vbdev_lvol_hydrate_range(lvol, 0, 4, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(lvol->parent_op_in_progress);
	g_lvs_unload_precheck = true;
	g_fini_start_done_count = 0;
	vbdev_lvs_fini_start();
	CU_ASSERT(g_fini_start_done_count == 1);
	g_lvs_unload_count = 0;
	g_lvolerrno = -1;
	spdk_bdev_unregister(lvol->bdev, vbdev_lvol_op_complete, NULL);
	CU_ASSERT(lvol->ref_count == 0);
	CU_ASSERT(g_lvs_unload_count == 1);
	CU_ASSERT(g_lvolerrno == -1);
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 2);
	CU_ASSERT(TAILQ_FIRST(&g_spdk_lvol_pairs) != NULL);
	/* The bdev's destruct waits for the unload */
	CU_ASSERT(g_lvolerrno == -1);
	/* The hydrate's answer comes, with the lvol still there (closed) */
	ut_lvol_parent_op_complete(&g_lvol_hydrate_op, 0);
	CU_ASSERT(g_lvolerrno == 0);
	g_lvolerrno = -1;
	spdk_delay_us(10 * 1000);
	poll_threads();
	CU_ASSERT(g_lvs_unload_count == 3);
	CU_ASSERT(TAILQ_EMPTY(&g_spdk_lvol_pairs));
	CU_ASSERT(g_lvolerrno == 0);
	g_shutdown_started = false;

	ut_reset_unload_faults();
	g_lvol_store = NULL;
	g_lvol = NULL;
}

int
main(int argc, char **argv)
{
	CU_pSuite	suite = NULL;
	unsigned int	num_failures;

	CU_initialize_registry();

	suite = CU_add_suite("lvol", NULL, NULL);

	CU_ADD_TEST(suite, ut_lvs_init);
	CU_ADD_TEST(suite, ut_lvol_init);
	CU_ADD_TEST(suite, ut_lvol_snapshot);
	CU_ADD_TEST(suite, ut_lvol_clone);
	CU_ADD_TEST(suite, ut_lvs_destroy);
	CU_ADD_TEST(suite, ut_lvs_unload);
	CU_ADD_TEST(suite, ut_lvol_resize);
	CU_ADD_TEST(suite, ut_lvol_set_read_only);
	CU_ADD_TEST(suite, ut_lvol_hotremove);
	CU_ADD_TEST(suite, ut_vbdev_lvol_get_io_channel);
	CU_ADD_TEST(suite, ut_vbdev_lvol_io_type_supported);
	CU_ADD_TEST(suite, ut_lvol_read_write);
	CU_ADD_TEST(suite, ut_lvol_io_enospc);
	CU_ADD_TEST(suite, ut_vbdev_lvol_submit_request);
	CU_ADD_TEST(suite, ut_lvol_examine_config);
	CU_ADD_TEST(suite, ut_lvol_examine_disk);
	CU_ADD_TEST(suite, ut_lvol_rename);
	CU_ADD_TEST(suite, ut_bdev_finish);
	CU_ADD_TEST(suite, ut_lvs_rename);
	CU_ADD_TEST(suite, ut_lvol_seek);
	CU_ADD_TEST(suite, ut_esnap_dev_create);
	CU_ADD_TEST(suite, ut_lvol_esnap_clone_bad_args);
	CU_ADD_TEST(suite, ut_lvol_shallow_copy);
	CU_ADD_TEST(suite, ut_lvol_set_external_parent);
	CU_ADD_TEST(suite, ut_lvol_set_opts);
	CU_ADD_TEST(suite, ut_lvs_create_max_growable_size);
	CU_ADD_TEST(suite, ut_lvs_create_md_size);
	CU_ADD_TEST(suite, ut_lvs_unload_abandon);
	CU_ADD_TEST(suite, ut_lvol_examine_failure_abandons);
	CU_ADD_TEST(suite, ut_lvol_hotremove_close_fails);
	CU_ADD_TEST(suite, ut_lvs_unload_refused);
	CU_ADD_TEST(suite, ut_lvs_create_claim_fails);
	CU_ADD_TEST(suite, ut_lvs_unload_close_enomem_retry);
	CU_ADD_TEST(suite, ut_lvs_removal_hidden);
	CU_ADD_TEST(suite, ut_lvol_hotremove_refused_retry);
	CU_ADD_TEST(suite, ut_lvol_destroy_close_fails);
	CU_ADD_TEST(suite, ut_lvs_remove_skips_closed_lvol);
	CU_ADD_TEST(suite, ut_bdev_finish_unload_refused);
	CU_ADD_TEST(suite, ut_bdev_finish_unload_error);
	CU_ADD_TEST(suite, ut_bdev_finish_close_error);
	CU_ADD_TEST(suite, ut_lvol_destroy_at_shutdown);
	CU_ADD_TEST(suite, ut_lvol_examine_failure_unload_refused);
	CU_ADD_TEST(suite, ut_lvol_destroy_in_progress);
	CU_ADD_TEST(suite, ut_lvs_destroy_refused_or_final);
	CU_ADD_TEST(suite, ut_lvs_unload_close_in_flight);
	CU_ADD_TEST(suite, ut_lvs_unload_close_retry_cancelled);
	CU_ADD_TEST(suite, ut_lvs_unload_lvol_delete_in_flight);
	CU_ADD_TEST(suite, ut_lvs_destroy_lvol_delete_in_flight);
	CU_ADD_TEST(suite, ut_lvol_hotremove_during_lvs_load);
	CU_ADD_TEST(suite, ut_lvol_hotremove_during_lvol_open);
	CU_ADD_TEST(suite, ut_lvol_examine_load_in_progress);
	CU_ADD_TEST(suite, ut_lvs_remove_during_lvol_open);
	CU_ADD_TEST(suite, ut_lvol_destroy_during_lvol_open);
	CU_ADD_TEST(suite, ut_bdev_finish_during_load);
	CU_ADD_TEST(suite, ut_lvol_examine_open_enomem_retry);
	CU_ADD_TEST(suite, ut_lvs_create_during_load);
	CU_ADD_TEST(suite, ut_lvol_hotremove_during_lvs_create);
	CU_ADD_TEST(suite, ut_lvs_rename_during_lvol_open);
	CU_ADD_TEST(suite, ut_lvs_load_bdev);
	CU_ADD_TEST(suite, ut_lvs_load_bdev_refused);
	CU_ADD_TEST(suite, ut_lvs_load_bdev_hotremove);
	CU_ADD_TEST(suite, ut_lvs_unload_rpc_path);
	CU_ADD_TEST(suite, ut_lvol_cluster_ranges);
	CU_ADD_TEST(suite, ut_lvol_get_allocated_clusters);
	CU_ADD_TEST(suite, ut_lvol_hydrate_detach);

	allocate_threads(1);
	set_thread(0);

	num_failures = spdk_ut_run_tests(argc, argv, NULL);
	CU_cleanup_registry();

	free_threads();

	return num_failures;
}
