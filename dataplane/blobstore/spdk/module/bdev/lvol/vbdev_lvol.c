/*   SPDX-License-Identifier: BSD-3-Clause
 *   Copyright (C) 2017 Intel Corporation.
 *   All rights reserved.
 *   Copyright (c) 2022-2023 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 */

#include "spdk/rpc.h"
#include "spdk/bdev_module.h"
#include "spdk/log.h"
#include "spdk/string.h"
#include "spdk/uuid.h"
#include "spdk/blob.h"
#include "spdk/thread.h"

#include "vbdev_lvol.h"

/* Retry interval of a refused lvol store unload and of a failed (-ENOMEM) lvol close */
#define VBDEV_LVOL_RETRY_US	(10 * 1000)

struct vbdev_lvol_io {
	struct spdk_blob_ext_io_opts ext_io_opts;
};

static TAILQ_HEAD(, lvol_store_bdev) g_spdk_lvol_pairs = TAILQ_HEAD_INITIALIZER(
			g_spdk_lvol_pairs);

/*
 * Set by bdev_lvol_set_options, which may run before framework init. vbdev_lvs_init() runs at
 * framework init, after the startup RPCs, so it must not reset this.
 */
static struct vbdev_lvol_opts g_vbdev_lvol_opts = {
	.zero_on_allocate = false,
};

/*
 * lvol store creates and loads in progress: started, and not yet in g_spdk_lvol_pairs or
 * failed. Each one has taken the module options already, so they may not change meanwhile.
 */
static uint32_t g_lvs_inflight;

/*
 * A load of an lvol store in progress (examine or vbdev_lvs_load_bdev()): from
 * _vbdev_lvs_examine() until _vbdev_lvs_examine_done(), on every path, the opens of its lvols
 * included.
 */
struct vbdev_lvs_load {
	struct spdk_bdev		*bdev;
	/* The store, once lib/lvol has loaded it */
	struct spdk_lvol_store		*lvs;
	/* lvs is in g_spdk_lvol_pairs and its lvols are opening: it cannot be removed */
	bool				opening;
	/*
	 * The base bdev was hot-removed during the load: the store is unloaded, abandoned, once
	 * lib/lvol has loaded it and every lvol open is over, and the load fails with -ENODEV.
	 */
	bool				remove_pending;
	/* The lvols lib/lvol found, before their opens */
	int				lvols_found;
	/* Opens of its lvols started (or about to be) and not completed yet */
	int				opens_in_flight;
	/*
	 * Opens again an lvol whose open failed with -ENOMEM while no other open was in flight
	 * (otherwise the next completion opens it again).
	 */
	struct spdk_poller		*open_retry_poller;
	/* The error to report once a store that cannot be used is unloaded */
	int				lvserrno;
	vbdev_lvs_load_cb		cb_fn;
	void				*cb_arg;
	TAILQ_ENTRY(vbdev_lvs_load)	link;
};

static TAILQ_HEAD(, vbdev_lvs_load) g_lvs_loads = TAILQ_HEAD_INITIALIZER(g_lvs_loads);

/*
 * A create of an lvol store in progress: from vbdev_lvs_create_ext() until the store is in
 * g_spdk_lvol_pairs, or until the create has failed (a store that spdk_lvs_init() made but that
 * cannot be used is unloaded first). From vbdev_lvs_create_start() on, its descriptor of the base
 * is open for writing. If spdk_lvs_init() itself fails after the blobstore was initialized,
 * lib/lvol reports the failure before it destroys that blobstore, and the descriptor may still
 * be open (or, if that destroy fails, stay open) when the create is over.
 */
struct vbdev_lvs_create {
	/* The context of spdk_lvs_init(); req.base_bdev is the base */
	struct spdk_lvs_with_handle_req	req;
	/*
	 * Sent while a load of the bdev was reading its store: waits, with nothing opened, until
	 * that load (and any other load of req.base_bdev started meanwhile) is over, then starts
	 * (vbdev_lvs_create_resume()), as if it had been sent then. Until it starts, req.base_bdev
	 * only identifies the bdev (it may be gone): it is compared, never dereferenced.
	 */
	bool				waiting;
	/* vbdev_lvs_create_resume() is on its way, from a message */
	bool				resume_posted;
	/* For a waiting create: the base's name as the caller gave it, and the store's options */
	char				*base_bdev_name;
	struct spdk_lvs_opts		opts;
	/*
	 * The base bdev was hot-removed while spdk_lvs_init() ran: once it is over, the new store
	 * is unloaded instead of claimed and listed, and the create fails with -ENODEV. (A waiting
	 * create is never marked: lib/bdev refuses its open when it starts.)
	 */
	bool				remove_pending;
	TAILQ_ENTRY(vbdev_lvs_create)	link;
};

static TAILQ_HEAD(, vbdev_lvs_create) g_lvs_creates = TAILQ_HEAD_INITIALIZER(g_lvs_creates);

/* Module fini waits for the loads in progress to end (see vbdev_lvs_fini_start()) */
static bool g_lvs_fini_start_pending;

static struct vbdev_lvs_load *
vbdev_lvs_load_find(const struct spdk_bdev *bdev)
{
	struct vbdev_lvs_load *load;

	TAILQ_FOREACH(load, &g_lvs_loads, link) {
		if (load->bdev == bdev) {
			return load;
		}
	}
	return NULL;
}

static struct vbdev_lvs_create *
vbdev_lvs_create_find(const struct spdk_bdev *bdev)
{
	struct vbdev_lvs_create *create;

	TAILQ_FOREACH(create, &g_lvs_creates, link) {
		if (create->req.base_bdev == bdev) {
			return create;
		}
	}
	return NULL;
}

/*
 * A load, or a create that has started, is in progress on bdev. Its descriptor of the bdev is
 * open for writing and the bdev is not claimed yet (or no more), so a load would write to the
 * bdev, or read a store being written, before either claim could fail. A create waiting for a
 * load does not count: it has nothing open, and it also waits for a load that starts before it
 * does (vbdev_lvs_create_resume()).
 */
static bool
vbdev_lvs_base_busy(const struct spdk_bdev *bdev)
{
	struct vbdev_lvs_create *create = vbdev_lvs_create_find(bdev);

	return vbdev_lvs_load_find(bdev) != NULL || (create != NULL && !create->waiting);
}

/* A hydrate or detach of one of the store's lvols is in flight (lib/lvol holds the lvol) */
static bool
vbdev_lvs_parent_op_in_progress(const struct spdk_lvol_store *lvs)
{
	struct spdk_lvol *lvol;

	TAILQ_FOREACH(lvol, &lvs->lvols, link) {
		if (lvol->parent_op_in_progress) {
			return true;
		}
	}
	return false;
}

/* The store is in g_spdk_lvol_pairs, but its load is still opening its lvols */
static bool
vbdev_lvs_lvols_opening(const struct spdk_lvol_store *lvs)
{
	struct vbdev_lvs_load *load;

	TAILQ_FOREACH(load, &g_lvs_loads, link) {
		if (load->lvs == lvs && load->opening) {
			return true;
		}
	}
	return false;
}

static int vbdev_lvs_init(void);
static void vbdev_lvs_fini_start(void);
static int vbdev_lvs_get_ctx_size(void);
static void vbdev_lvs_examine_config(struct spdk_bdev *bdev);
static void vbdev_lvs_examine_disk(struct spdk_bdev *bdev);
static int vbdev_lvol_config_json(struct spdk_json_write_ctx *w);
static bool g_shutdown_started = false;

static struct spdk_bdev_module g_lvol_if = {
	.name = "lvol",
	.module_init = vbdev_lvs_init,
	.fini_start = vbdev_lvs_fini_start,
	.async_fini_start = true,
	.config_json = vbdev_lvol_config_json,
	.examine_config = vbdev_lvs_examine_config,
	.examine_disk = vbdev_lvs_examine_disk,
	.get_ctx_size = vbdev_lvs_get_ctx_size,

};

SPDK_BDEV_MODULE_REGISTER(lvol, &g_lvol_if)

static void _vbdev_lvol_destroy(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg);
static void vbdev_lvs_hotremove_unload_cb(void *cb_arg, int lvserrno);

/* spdk_lvs_unload() refused (-EBUSY or -ENOMEM): the store is still loaded */
static inline bool
vbdev_lvs_unload_refused(int lvserrno)
{
	return lvserrno == -EBUSY || lvserrno == -ENOMEM;
}

struct vbdev_lvs_unload_retry {
	struct spdk_lvol_store	*lvs;
	spdk_lvs_op_complete	cb_fn;
	void			*cb_arg;
	struct spdk_poller	*poller;
};

static int
vbdev_lvs_unload_retry_poll(void *arg)
{
	struct vbdev_lvs_unload_retry *retry = arg;

	spdk_poller_unregister(&retry->poller);
	spdk_lvs_unload(retry->lvs, retry->cb_fn, retry->cb_arg);
	free(retry);

	return SPDK_POLLER_BUSY;
}

/*
 * Call spdk_lvs_unload(lvs, cb_fn, cb_arg) again in VBDEV_LVOL_RETRY_US, after a refusal. For
 * callers that keep the store away from everyone else meanwhile (it is marked as being removed,
 * or it is not in g_spdk_lvol_pairs at all).
 */
static void
vbdev_lvs_unload_retry_later(struct spdk_lvol_store *lvs, spdk_lvs_op_complete cb_fn,
			     void *cb_arg)
{
	struct vbdev_lvs_unload_retry *retry;

	SPDK_INFOLOG(vbdev_lvol, "lvol store %s: unload refused, retrying in %d ms\n", lvs->name,
		     VBDEV_LVOL_RETRY_US / 1000);
	retry = calloc(1, sizeof(*retry));
	if (retry != NULL) {
		retry->lvs = lvs;
		retry->cb_fn = cb_fn;
		retry->cb_arg = cb_arg;
		retry->poller = SPDK_POLLER_REGISTER(vbdev_lvs_unload_retry_poll, retry,
						     VBDEV_LVOL_RETRY_US);
	}
	if (retry == NULL || retry->poller == NULL) {
		/* Out of memory twice in a row: the store stays loaded, and the caller waits. */
		SPDK_ERRLOG("lvol store %s: cannot schedule the retry of its unload\n", lvs->name);
		free(retry);
	}
}

/* The store is gone: forget it, and any retry still pending for it */
static void
vbdev_lvs_bdev_free(struct lvol_store_bdev *lvs_bdev)
{
	TAILQ_REMOVE(&g_spdk_lvol_pairs, lvs_bdev, lvol_stores);
	spdk_poller_unregister(&lvs_bdev->close_retry_poller);
	spdk_poller_unregister(&lvs_bdev->unload_retry_poller);
	free(lvs_bdev);
}

static int
vbdev_lvs_hotremove_retry(void *arg)
{
	struct lvol_store_bdev *lvs_bdev = arg;

	spdk_poller_unregister(&lvs_bdev->unload_retry_poller);
	/* A removal that started meanwhile retries by itself if it is refused too. */
	if (!lvs_bdev->removal_in_progress) {
		SPDK_INFOLOG(vbdev_lvol, "bdev %s being removed: retrying the unload of lvstore "
			     "%s\n", spdk_bdev_get_name(lvs_bdev->bdev), lvs_bdev->lvs->name);
		vbdev_lvs_unload(lvs_bdev->lvs, vbdev_lvs_hotremove_unload_cb, NULL);
	}

	return SPDK_POLLER_BUSY;
}

/*
 * A removal of the store was refused (or could not start), and the store is still loaded. If
 * its base bdev is going away, the base must be released: unload again in a while.
 */
static void
vbdev_lvs_removal_refused(struct lvol_store_bdev *lvs_bdev)
{
	if (!lvs_bdev->base_removed || lvs_bdev->unload_retry_poller != NULL) {
		return;
	}
	lvs_bdev->unload_retry_poller = SPDK_POLLER_REGISTER(vbdev_lvs_hotremove_retry, lvs_bdev,
					VBDEV_LVOL_RETRY_US);
	if (lvs_bdev->unload_retry_poller == NULL) {
		SPDK_ERRLOG("lvol store %s: cannot schedule the retry of its unload\n",
			    lvs_bdev->lvs->name);
	}
}

void
vbdev_lvol_get_opts(struct vbdev_lvol_opts *opts)
{
	*opts = g_vbdev_lvol_opts;
}

int
vbdev_lvol_set_opts(const struct vbdev_lvol_opts *opts)
{
	if (opts->zero_on_allocate != g_vbdev_lvol_opts.zero_on_allocate &&
	    (!TAILQ_EMPTY(&g_spdk_lvol_pairs) || g_lvs_inflight != 0)) {
		SPDK_ERRLOG("Cannot change zero_on_allocate while an lvol store exists or is being "
			    "created or loaded\n");
		return -EBUSY;
	}

	g_vbdev_lvol_opts = *opts;

	return 0;
}

static int
vbdev_lvol_config_json(struct spdk_json_write_ctx *w)
{
	spdk_json_write_object_begin(w);

	spdk_json_write_named_string(w, "method", "bdev_lvol_set_options");

	spdk_json_write_named_object_begin(w, "params");
	spdk_json_write_named_bool(w, "zero_on_allocate", g_vbdev_lvol_opts.zero_on_allocate);
	spdk_json_write_object_end(w);

	spdk_json_write_object_end(w);

	return 0;
}

struct lvol_store_bdev *
vbdev_get_lvs_bdev_by_lvs(struct spdk_lvol_store *lvs_orig)
{
	struct spdk_lvol_store *lvs = NULL;
	struct lvol_store_bdev *lvs_bdev = vbdev_lvol_store_first();

	while (lvs_bdev != NULL) {
		lvs = lvs_bdev->lvs;
		if (lvs == lvs_orig) {
			if (lvs_bdev->removal_in_progress) {
				/* We do not allow access to lvs that are being unloaded or
				 * destroyed */
				SPDK_DEBUGLOG(vbdev_lvol, "lvs %s: removal in progress\n",
					      lvs_orig->name);
				return NULL;
			} else {
				return lvs_bdev;
			}
		}
		lvs_bdev = vbdev_lvol_store_next(lvs_bdev);
	}

	return NULL;
}

static int
_vbdev_lvol_change_bdev_alias(struct spdk_lvol *lvol, const char *new_lvol_name)
{
	struct spdk_bdev_alias *tmp;
	char *old_alias;
	char *alias;
	int rc;
	int alias_number = 0;

	/* bdev representing lvols have only one alias,
	 * while we changed lvs name earlier, we have to iterate alias list to get one,
	 * and check if there is only one alias */

	TAILQ_FOREACH(tmp, spdk_bdev_get_aliases(lvol->bdev), tailq) {
		if (++alias_number > 1) {
			SPDK_ERRLOG("There is more than 1 alias in bdev %s\n", lvol->bdev->name);
			return -EINVAL;
		}

		old_alias = tmp->alias.name;
	}

	if (alias_number == 0) {
		SPDK_ERRLOG("There are no aliases in bdev %s\n", lvol->bdev->name);
		return -EINVAL;
	}

	alias = spdk_sprintf_alloc("%s/%s", lvol->lvol_store->name, new_lvol_name);
	if (alias == NULL) {
		SPDK_ERRLOG("Cannot alloc memory for alias\n");
		return -ENOMEM;
	}

	rc = spdk_bdev_alias_add(lvol->bdev, alias);
	if (rc != 0) {
		SPDK_ERRLOG("cannot add alias '%s'\n", alias);
		free(alias);
		return rc;
	}
	free(alias);

	rc = spdk_bdev_alias_del(lvol->bdev, old_alias);
	if (rc != 0) {
		SPDK_ERRLOG("cannot remove alias '%s'\n", old_alias);
		return rc;
	}

	return 0;
}

static void
vbdev_lvs_hotremove_unload_cb(void *cb_arg, int lvserrno)
{
	if (vbdev_lvs_unload_refused(lvserrno)) {
		/* vbdev_lvs_removal_refused() retries: the store has base_removed set. */
		SPDK_INFOLOG(vbdev_lvol, "unload after a hot-remove refused (%d), will retry\n",
			     lvserrno);
	} else if (lvserrno != 0) {
		SPDK_NOTICELOG("lvol store of a removed bdev unloaded with error %d\n", lvserrno);
	}
}

static void
vbdev_lvs_hotremove_cb(struct spdk_bdev *bdev)
{
	struct lvol_store_bdev *lvs_bdev;
	struct vbdev_lvs_load *load;
	struct vbdev_lvs_create *create;

	/*
	 * A load in progress first, even if its store is in g_spdk_lvol_pairs already (its lvols
	 * are opening): unloading the store now would free lvols under their opens, or, before
	 * lib/lvol has loaded it, find nothing to unload, and the load would then keep the base for
	 * ever. The load unloads the store itself once it is over.
	 *
	 * No other store of this module is on the bdev meanwhile. The load's descriptor of the base
	 * is open for writing from its start until its end, so the read-many-write-one claim of a
	 * store created on the bdev would fail (and a create sent while the load reads the store
	 * waits for the load anyway), and the load could not open a bdev that a store had claimed.
	 */
	load = vbdev_lvs_load_find(bdev);
	if (load != NULL) {
		SPDK_NOTICELOG("bdev %s being removed: its lvstore is still loading, and is unloaded "
			       "(abandoned) once the load is over\n", spdk_bdev_get_name(bdev));
		load->remove_pending = true;
		return;
	}

	/*
	 * Likewise a create in progress: the event would be dropped (no lvs_bdev yet), and the
	 * create would then claim the base and keep it for ever. The create unloads its store
	 * instead, once spdk_lvs_init() is over. No other store is on the bdev, for the same
	 * reasons. A create waiting for a load has nothing open and is left alone: when it starts,
	 * lib/bdev refuses to open a bdev being removed (-ENODEV), and the create does not open a
	 * bdev that is gone, or another bdev that took its name (vbdev_lvs_create_resume()). The
	 * event is for the load, or, once the load is over, for the store it listed (below).
	 */
	create = vbdev_lvs_create_find(bdev);
	if (create != NULL && !create->waiting) {
		SPDK_NOTICELOG("bdev %s being removed: an lvstore is being created on it, and is "
			       "unloaded once created\n", spdk_bdev_get_name(bdev));
		create->remove_pending = true;
		return;
	}

	/* Stores being removed too: their removal, if refused, must then be retried. */
	TAILQ_FOREACH(lvs_bdev, &g_spdk_lvol_pairs, lvol_stores) {
		if (lvs_bdev->bdev == bdev) {
			break;
		}
	}
	if (lvs_bdev == NULL) {
		return;
	}

	/*
	 * The base is going away and must be released: from now on, a refused unload of the
	 * store (-EBUSY or -ENOMEM) is retried until the store is gone.
	 */
	lvs_bdev->base_removed = true;
	if (lvs_bdev->removal_in_progress) {
		SPDK_NOTICELOG("bdev %s being removed: its lvstore is being removed already\n",
			       spdk_bdev_get_name(bdev));
		return;
	}

	SPDK_NOTICELOG("bdev %s being removed: closing lvstore %s\n",
		       spdk_bdev_get_name(bdev), lvs_bdev->lvs->name);
	vbdev_lvs_unload(lvs_bdev->lvs, vbdev_lvs_hotremove_unload_cb, NULL);
}

static void
vbdev_lvs_base_bdev_event_cb(enum spdk_bdev_event_type type, struct spdk_bdev *bdev,
			     void *event_ctx)
{
	switch (type) {
	case SPDK_BDEV_EVENT_REMOVE:
		vbdev_lvs_hotremove_cb(bdev);
		break;
	default:
		SPDK_NOTICELOG("Unsupported bdev event: type %d\n", type);
		break;
	}
}

/* The unload of a store whose create failed after spdk_lvs_init() succeeded */
static void
_vbdev_lvs_create_unload_cb(void *cb_arg, int lvserrno)
{
	struct spdk_lvs_with_handle_req *req = cb_arg;
	struct vbdev_lvs_create *create = SPDK_CONTAINEROF(req, struct vbdev_lvs_create, req);

	if (vbdev_lvs_unload_refused(lvserrno)) {
		vbdev_lvs_unload_retry_later(req->lvol_store, _vbdev_lvs_create_unload_cb, req);
		return;
	}
	if (lvserrno != 0) {
		SPDK_ERRLOG("Lvol store of a failed create unloaded with error %d\n", lvserrno);
	}

	/* The base is released: the create is over. */
	TAILQ_REMOVE(&g_lvs_creates, create, link);
	req->cb_fn(req->cb_arg, NULL, req->lvserrno);
	free(create);
}

static void
_vbdev_lvs_create_cb(void *cb_arg, struct spdk_lvol_store *lvs, int lvserrno)
{
	struct spdk_lvs_with_handle_req *req = cb_arg;
	struct vbdev_lvs_create *create = SPDK_CONTAINEROF(req, struct vbdev_lvs_create, req);
	struct lvol_store_bdev *lvs_bdev;
	struct spdk_bdev *bdev = req->base_bdev;
	struct spdk_bs_dev *bs_dev = req->bs_dev;

	if (lvserrno != 0) {
		assert(lvs == NULL);
		SPDK_ERRLOG("Cannot create lvol store bdev\n");
		goto end;
	}

	assert(lvs != NULL);

	if (create->remove_pending) {
		/*
		 * The base went away during the create: the REMOVE event will not come again, so a
		 * store claimed and listed now would keep the base for ever. Unload it instead.
		 */
		SPDK_NOTICELOG("bdev %s was removed during the create of lvstore %s: unloading the "
			       "store\n", spdk_bdev_get_name(bdev), lvs->name);
		lvserrno = -ENODEV;
		goto unload;
	}

	lvserrno = spdk_bs_bdev_claim(bs_dev, &g_lvol_if);
	if (lvserrno != 0) {
		SPDK_INFOLOG(vbdev_lvol, "Lvol store base bdev already claimed by another bdev\n");
		goto unload;
	}

	lvs_bdev = calloc(1, sizeof(*lvs_bdev));
	if (!lvs_bdev) {
		lvserrno = -ENOMEM;
		goto unload;
	}
	lvs_bdev->lvs = lvs;
	lvs_bdev->bdev = bdev;
	lvs_bdev->req = NULL;

	TAILQ_INSERT_TAIL(&g_spdk_lvol_pairs, lvs_bdev, lvol_stores);
	SPDK_INFOLOG(vbdev_lvol, "Lvol store bdev inserted\n");

end:
	/* The create is over: the store is in g_spdk_lvol_pairs, or it failed. */
	TAILQ_REMOVE(&g_lvs_creates, create, link);
	assert(g_lvs_inflight > 0);
	g_lvs_inflight--;
	req->cb_fn(req->cb_arg, lvs, lvserrno);
	free(create);

	return;

unload:
	/*
	 * The store exists and is loaded, but cannot be used: unload it, a normal unload (this
	 * process created it). Its blobstore destroys bs_dev, which closes the base's descriptor;
	 * destroying bs_dev here, under the live blobstore, would be a use after free. The create
	 * fails with the original error once the unload is over, and stays in g_lvs_creates until
	 * then (the base is still open). As for a failed examine, the store no longer counts as in
	 * flight: it serves no IO.
	 */
	assert(g_lvs_inflight > 0);
	g_lvs_inflight--;
	req->lvserrno = lvserrno;
	req->lvol_store = lvs;
	spdk_lvs_unload(lvs, _vbdev_lvs_create_unload_cb, req);
}

/*
 * Open the base and start spdk_lvs_init(). The create is in g_lvs_creates and counted in
 * g_lvs_inflight. On an error returned here, _vbdev_lvs_create_cb() is not called and nothing of
 * the base is open: the caller drops the create.
 */
static int
vbdev_lvs_create_start(struct vbdev_lvs_create *create, const char *base_bdev_name)
{
	struct spdk_lvs_with_handle_req *lvs_req = &create->req;
	struct spdk_bs_dev *bs_dev;
	int rc;

	rc = spdk_bdev_create_bs_dev_ext(base_bdev_name, vbdev_lvs_base_bdev_event_cb,
					 NULL, &bs_dev);
	if (rc < 0) {
		SPDK_ERRLOG("Cannot create blobstore device\n");
		return rc;
	}

	if (create->opts.md_page_size > bs_dev->phys_blocklen) {
		SPDK_WARNLOG("Metadata page size is greater than physical block length\n");
	}

	lvs_req->bs_dev = bs_dev;
	lvs_req->base_bdev = bs_dev->get_base_bdev(bs_dev);

	/* spdk_lvs_init() may call back at once: create may be freed when it returns 0. */
	rc = spdk_lvs_init(bs_dev, &create->opts, _vbdev_lvs_create_cb, lvs_req);
	if (rc < 0) {
		bs_dev->destroy(bs_dev);
		return rc;
	}

	return 0;
}

/* The create is over, and nothing of the base was opened (or it is closed again): forget it */
static void
vbdev_lvs_create_drop(struct vbdev_lvs_create *create)
{
	TAILQ_REMOVE(&g_lvs_creates, create, link);
	assert(g_lvs_inflight > 0);
	g_lvs_inflight--;
	free(create->base_bdev_name);
	free(create);
}

/*
 * A create that waited for the load of its base starts now that the load is over, as if it had
 * been sent now: lib/bdev then refuses to open the base if the load left a store on it (claimed,
 * -EPERM) or if the base is being removed (-ENODEV).
 */
static void
vbdev_lvs_create_resume(void *ctx)
{
	struct vbdev_lvs_create *create = ctx;
	spdk_lvs_op_with_handle_complete cb_fn = create->req.cb_fn;
	void *cb_arg = create->req.cb_arg;
	char *base_bdev_name;
	int rc;

	assert(create->waiting);
	create->resume_posted = false;
	if (vbdev_lvs_load_find(create->req.base_bdev) != NULL) {
		/*
		 * Another load of the bdev started after the first one was over, before this
		 * message (a create that waits does not hold loads off): wait for it too. Its end
		 * resumes this create.
		 */
		return;
	}

	create->waiting = false;
	if (spdk_bdev_get_by_name(create->base_bdev_name) != create->req.base_bdev) {
		/*
		 * The bdev waited for is gone: unregistered after its removal (its name is free,
		 * or another bdev has it by now, whose examine this create did not hold off).
		 */
		SPDK_NOTICELOG("bdev %s was removed during the load that the create of lvol store "
			       "%s waited for\n", create->base_bdev_name, create->opts.name);
		rc = -ENODEV;
	} else if (g_shutdown_started) {
		SPDK_NOTICELOG("lvol store %s not created on bdev %s: the module is shutting "
			       "down\n", create->opts.name, create->base_bdev_name);
		rc = -ESHUTDOWN;
	} else {
		SPDK_INFOLOG(vbdev_lvol, "bdev %s: the load is over, creating lvol store %s\n",
			     create->base_bdev_name, create->opts.name);
		/* create may be freed before vbdev_lvs_create_start() returns */
		base_bdev_name = create->base_bdev_name;
		create->base_bdev_name = NULL;
		rc = vbdev_lvs_create_start(create, base_bdev_name);
		free(base_bdev_name);
		if (rc == 0) {
			return;
		}
	}

	vbdev_lvs_create_drop(create);
	cb_fn(cb_arg, NULL, rc);
}

/*
 * The load of bdev is over: a create that waited for it starts, from a message, once lib/lvol
 * and the blobstore are off the stack. (A failed load's blobstore may still close its descriptor
 * of the base a few messages later, as in stock, where a create could overlap that descriptor
 * too: the create claims the base only after spdk_lvs_init()'s writes.)
 */
static void
vbdev_lvs_create_resume_later(struct spdk_bdev *bdev)
{
	struct vbdev_lvs_create *create = vbdev_lvs_create_find(bdev);

	/* Once: a load that starts and ends before the message runs posts no second one */
	if (create == NULL || !create->waiting || create->resume_posted) {
		return;
	}
	create->resume_posted = true;
	/* spdk_thread_send_msg() aborts rather than fail, as lib/bdev relies on */
	spdk_thread_send_msg(spdk_get_thread(), vbdev_lvs_create_resume, create);
}

int
vbdev_lvs_create_ext(const char *base_bdev_name, const char *name, uint32_t cluster_sz,
		     enum lvs_clear_method clear_method, uint32_t num_md_pages_per_cluster_ratio,
		     uint32_t md_page_size, uint64_t max_growable_size, uint64_t md_size,
		     spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_bdev *bdev;
	struct vbdev_lvs_create *create;
	struct vbdev_lvs_load *load;
	struct spdk_lvs_opts opts;
	int rc;
	int len;

	if (base_bdev_name == NULL) {
		SPDK_ERRLOG("missing base_bdev_name param\n");
		return -EINVAL;
	}

	spdk_lvs_opts_init(&opts);
	if (cluster_sz != 0) {
		opts.cluster_sz = cluster_sz;
	}

	if (clear_method != 0) {
		opts.clear_method = clear_method;
	}

	if (num_md_pages_per_cluster_ratio != 0) {
		opts.num_md_pages_per_cluster_ratio = num_md_pages_per_cluster_ratio;
	}

	if (name == NULL) {
		SPDK_ERRLOG("missing name param\n");
		return -EINVAL;
	}

	len = strnlen(name, SPDK_LVS_NAME_MAX);

	if (len == 0 || len == SPDK_LVS_NAME_MAX) {
		SPDK_ERRLOG("name must be between 1 and %d characters\n", SPDK_LVS_NAME_MAX - 1);
		return -EINVAL;
	}
	snprintf(opts.name, sizeof(opts.name), "%s", name);
	opts.esnap_bs_dev_create = vbdev_lvol_esnap_dev_create;

	if (md_page_size != 0 && (md_page_size < 4096 || md_page_size > 65536)) {
		SPDK_ERRLOG("Invalid metadata page size %" PRIu32 " (must be between 4096B and 65536B).\n",
			    md_page_size);
		return -EINVAL;
	}

	if (md_page_size != 0 && (!spdk_u32_is_pow2(md_page_size))) {
		SPDK_ERRLOG("Invalid metadata page size %" PRIu32 " (must be a power of 2.)\n", md_page_size);
		return -EINVAL;
	}

	/* md_size sizes the md pages: a ratio cannot be honored with it */
	if (md_size != 0 && num_md_pages_per_cluster_ratio != 0) {
		SPDK_ERRLOG("md_size and num_md_pages_per_cluster_ratio cannot both be set\n");
		return -EINVAL;
	}

	opts.md_page_size = md_page_size;
	opts.max_growable_size = max_growable_size;
	opts.md_size = md_size;
	opts.zero_on_alloc = g_vbdev_lvol_opts.zero_on_allocate;

	/*
	 * Another create on the bdev has it open for writing, not claimed yet (or waits to):
	 * spdk_lvs_init() would write a new store over the one being created before either claim
	 * could fail.
	 */
	bdev = spdk_bdev_get_by_name(base_bdev_name);
	if (bdev != NULL && vbdev_lvs_create_find(bdev) != NULL) {
		SPDK_ERRLOG("bdev %s: an lvol store create is in progress on it\n", base_bdev_name);
		return -EBUSY;
	}

	create = calloc(1, sizeof(*create));
	if (!create) {
		SPDK_ERRLOG("Cannot alloc memory for vbdev lvol store request pointer\n");
		return -ENOMEM;
	}
	create->req.base_bdev = bdev;
	create->req.cb_fn = cb_fn;
	create->req.cb_arg = cb_arg;
	create->opts = opts;

	/*
	 * A load of the bdev is reading its store (lib/lvol has not loaded it yet): it has the
	 * bdev open for writing, not claimed, and a store spdk_lvs_init() wrote now would go over
	 * the one being loaded. With auto examine on, this is also the examine of a bdev just
	 * registered, even an empty one, whose load ends after one read. Wait until the load is
	 * over, then start as if sent then: the open fails if the load left a store holding the
	 * bdev (-EPERM), and the create goes ahead otherwise. Once lib/lvol has loaded the store,
	 * the load has claimed the bdev, or is unloading a store it could not use from a bdev that
	 * is claimed or being removed: the open below fails at once, as in stock. The module
	 * options are taken now: the create counts as in flight from now on.
	 */
	load = bdev != NULL ? vbdev_lvs_load_find(bdev) : NULL;
	if (load != NULL && load->lvs == NULL) {
		create->base_bdev_name = strdup(base_bdev_name);
		if (create->base_bdev_name == NULL) {
			free(create);
			return -ENOMEM;
		}
		create->waiting = true;
		g_lvs_inflight++;
		TAILQ_INSERT_TAIL(&g_lvs_creates, create, link);
		SPDK_NOTICELOG("bdev %s: an lvol store load is in progress on it; the create of "
			       "lvol store %s waits for it\n", base_bdev_name, name);
		return 0;
	}

	/* Until _vbdev_lvs_create_cb(), or a failure here that does not call it. */
	g_lvs_inflight++;
	/* Before spdk_lvs_init(), which may call back at once. */
	TAILQ_INSERT_TAIL(&g_lvs_creates, create, link);
	rc = vbdev_lvs_create_start(create, base_bdev_name);
	if (rc < 0) {
		vbdev_lvs_create_drop(create);
		return rc;
	}

	return 0;
}

int
vbdev_lvs_create(const char *base_bdev_name, const char *name, uint32_t cluster_sz,
		 enum lvs_clear_method clear_method, uint32_t num_md_pages_per_cluster_ratio,
		 spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg)
{
	uint32_t md_page_size = 0;
	uint64_t max_growable_size = 0;
	uint64_t md_size = 0;

	return vbdev_lvs_create_ext(base_bdev_name, name, cluster_sz, clear_method,
				    num_md_pages_per_cluster_ratio, md_page_size, max_growable_size,
				    md_size, cb_fn, cb_arg);
}

static void
_vbdev_lvs_rename_cb(void *cb_arg, int lvserrno)
{
	struct spdk_lvs_req *req = cb_arg;
	struct spdk_lvol *tmp;

	if (lvserrno != 0) {
		SPDK_INFOLOG(vbdev_lvol, "Lvol store rename failed\n");
	} else {
		TAILQ_FOREACH(tmp, &req->lvol_store->lvols, link) {
			/*
			 * An lvol without a bdev has no alias to change: a degraded lvol, or one
			 * closed by a removal of the store that was refused afterwards.
			 */
			if (tmp->bdev == NULL) {
				continue;
			}
			/* We have to pass current lvol name, since only lvs name changed */
			_vbdev_lvol_change_bdev_alias(tmp, tmp->name);
		}
	}

	req->cb_fn(req->cb_arg, lvserrno);
	free(req);
}

void
vbdev_lvs_rename(struct spdk_lvol_store *lvs, const char *new_lvs_name,
		 spdk_lvs_op_complete cb_fn, void *cb_arg)
{
	struct lvol_store_bdev *lvs_bdev;

	struct spdk_lvs_req *req;

	lvs_bdev = vbdev_get_lvs_bdev_by_lvs(lvs);
	if (!lvs_bdev) {
		SPDK_ERRLOG("No such lvol store found\n");
		cb_fn(cb_arg, -ENODEV);
		return;
	}

	req = calloc(1, sizeof(*req));
	if (!req) {
		SPDK_ERRLOG("Cannot alloc memory for vbdev lvol store request pointer\n");
		cb_fn(cb_arg, -ENOMEM);
		return;
	}
	req->cb_fn = cb_fn;
	req->cb_arg = cb_arg;
	req->lvol_store = lvs;

	spdk_lvs_rename(lvs, new_lvs_name, _vbdev_lvs_rename_cb, req);
}

/*
 * The removal of the store was refused before lib/lvol touched the store: it is still loaded
 * (its lvol bdevs may be unregistered already, so it serves nothing). Keep it, visible again,
 * and report the refusal. If its base is going away, the unload is retried.
 */
static void
_vbdev_lvs_remove_refused(struct lvol_store_bdev *lvs_bdev, int lvserrno)
{
	struct spdk_lvs_req *req = lvs_bdev->req;

	SPDK_NOTICELOG("lvol store %s: removal refused (%d); the store is still loaded\n",
		       lvs_bdev->lvs->name, lvserrno);
	/* The removal is over: it looks at the lvols no more. */
	spdk_poller_unregister(&lvs_bdev->close_retry_poller);
	lvs_bdev->removal_in_progress = false;
	lvs_bdev->req = NULL;
	vbdev_lvs_removal_refused(lvs_bdev);
	if (req->cb_fn != NULL) {
		req->cb_fn(req->cb_arg, lvserrno);
	}
	free(req);
}

/* The store is gone: unloaded or destroyed, possibly with an error */
static void
_vbdev_lvs_remove_done(struct lvol_store_bdev *lvs_bdev, int lvserrno)
{
	struct spdk_lvs_req *req = lvs_bdev->req;

	if (lvserrno != 0) {
		SPDK_INFOLOG(vbdev_lvol, "Lvol store removed with error: %d.\n", lvserrno);
	}

	vbdev_lvs_bdev_free(lvs_bdev);

	if (req->cb_fn != NULL) {
		req->cb_fn(req->cb_arg, lvserrno);
	}
	free(req);
}

/*
 * Completion of spdk_lvs_unload() and spdk_lvs_destroy(): -EBUSY and -ENOMEM are refusals made
 * before lib/lvol touched the store, which is still loaded. Any other result is final: the
 * store is gone and its base released (-EIO: not cleanly, or not destroyed on the device).
 */
static void
_vbdev_lvs_remove_cb(void *cb_arg, int lvserrno)
{
	struct lvol_store_bdev *lvs_bdev = cb_arg;

	if (vbdev_lvs_unload_refused(lvserrno)) {
		_vbdev_lvs_remove_refused(lvs_bdev, lvserrno);
		return;
	}

	_vbdev_lvs_remove_done(lvs_bdev, lvserrno);
}

/*
 * The removal unloads or destroys the store. lib/lvol may free lvs from the call on (refusals
 * aside), so the removal must not look at the lvols again: its close retry, if pending, goes.
 * Like spdk_lvs_unload(), spdk_lvs_destroy() refuses (-EBUSY, the store untouched) while an lvol
 * is open or has an operation in progress, and reports every exit through its callback.
 */
static void
_vbdev_lvs_remove_store(struct lvol_store_bdev *lvs_bdev, bool destroy)
{
	spdk_poller_unregister(&lvs_bdev->close_retry_poller);
	if (destroy) {
		spdk_lvs_destroy(lvs_bdev->lvs, _vbdev_lvs_remove_cb, lvs_bdev);
	} else {
		spdk_lvs_unload(lvs_bdev->lvs, _vbdev_lvs_remove_cb, lvs_bdev);
	}
}

static struct spdk_lvol *
_vbdev_lvs_get_lvol_by_blob_id(struct spdk_lvol_store *lvs, spdk_blob_id blob_id)
{
	struct spdk_lvol *lvol;

	TAILQ_FOREACH(lvol, &lvs->lvols, link) {
		if (lvol->blob_id == blob_id) {
			return lvol;
		}
	}
	return NULL;
}

/*
 * The store destroy deletes the lvols one by one, then destroys the store. lvolerrno is the
 * result of the delete of the lvol whose blob id is lvs_bdev->destroy_blob_id (none at the
 * start).
 */
static void
_vbdev_lvs_remove_lvol_cb(void *cb_arg, int lvolerrno)
{
	struct lvol_store_bdev *lvs_bdev = cb_arg;
	struct spdk_lvol_store *lvs = lvs_bdev->lvs;
	struct spdk_lvol *lvol;
	bool busy = false;

	if (lvolerrno != 0) {
		SPDK_DEBUGLOG(vbdev_lvol, "Lvol removed with errno %d\n", lvolerrno);
		if (_vbdev_lvs_get_lvol_by_blob_id(lvs, lvs_bdev->destroy_blob_id) != NULL) {
			/*
			 * Its delete failed and left it in the store: its bdev is being
			 * unregistered already, by a bdev_lvol_delete that has not reached its
			 * destruct yet (spdk_bdev_unregister() answers -EBUSY at once), or no
			 * memory. The next pick would be the same lvol, failing the same way
			 * without end. The store is still loaded. (A delete that fails in lib/lvol
			 * removes the lvol anyway, forced: then the destroy goes on with the next
			 * one.)
			 */
			_vbdev_lvs_remove_refused(lvs_bdev, lvolerrno);
			return;
		}
	}

	if (TAILQ_EMPTY(&lvs->lvols)) {
		_vbdev_lvs_remove_store(lvs_bdev, true);
		return;
	}

	lvol = TAILQ_FIRST(&lvs->lvols);
	while (lvol != NULL) {
		if (lvol->action_in_progress) {
			/*
			 * A close or delete of it is in flight (a bdev_lvol_delete started before
			 * this destroy): _vbdev_lvol_destroy() would refuse it.
			 */
			busy = true;
		} else if (spdk_lvol_deletable(lvol)) {
			lvs_bdev->destroy_blob_id = lvol->blob_id;
			_vbdev_lvol_destroy(lvol, _vbdev_lvs_remove_lvol_cb, lvs_bdev);
			return;
		}
		lvol = TAILQ_NEXT(lvol, link);
	}

	if (busy) {
		/* Only lvols with an operation in flight are left: the store is still loaded */
		_vbdev_lvs_remove_refused(lvs_bdev, -EBUSY);
		return;
	}

	/* If no lvol is deletable, that means there is circular dependency. */
	SPDK_ERRLOG("Lvols left in lvs, but unable to delete.\n");
	assert(false);
}

static bool
_vbdev_lvs_are_lvols_closed(struct spdk_lvol_store *lvs)
{
	struct spdk_lvol *lvol;

	TAILQ_FOREACH(lvol, &lvs->lvols, link) {
		if (lvol->ref_count != 0) {
			return false;
		}
	}
	return true;
}

static int vbdev_lvs_close_retry(void *arg);

static void
_vbdev_lvs_remove_bdev_unregistered_cb(void *cb_arg, int bdeverrno)
{
	struct lvol_store_bdev *lvs_bdev = cb_arg;
	struct spdk_lvol_store *lvs = lvs_bdev->lvs;

	if (bdeverrno != 0) {
		SPDK_DEBUGLOG(vbdev_lvol, "Lvol unregistered with errno %d\n", bdeverrno);
	}

	if (lvs_bdev->closing_lvols) {
		/* _vbdev_lvs_close_lvols() checks once it has gone through every lvol. */
		return;
	}

	/* Lvol store can be unloaded once all lvols are closed. */
	if (_vbdev_lvs_are_lvols_closed(lvs)) {
		_vbdev_lvs_remove_store(lvs_bdev, false);
		return;
	}

	/*
	 * Look again in a while, until every lvol is closed. Not every close ends in a call of
	 * this function: an lvol whose close failed with -ENOMEM stays open, without a bdev, and
	 * nothing closes it again; the end of a close, or of a bdev unregister, that the removal
	 * did not start (a bdev_lvol_delete's: spdk_bdev_unregister() answers the removal's own
	 * call with -EBUSY at once) is reported to that delete only.
	 */
	if (lvs_bdev->close_retry_poller == NULL) {
		lvs_bdev->close_retry_poller = SPDK_POLLER_REGISTER(vbdev_lvs_close_retry, lvs_bdev,
					       VBDEV_LVOL_RETRY_US);
		if (lvs_bdev->close_retry_poller == NULL) {
			SPDK_ERRLOG("lvol store %s: cannot schedule the retry of an lvol close\n",
				    lvs->name);
		}
	}
}

/*
 * Close the store's open lvols for its removal: unregister the bdev of those that have one (its
 * destruct closes the lvol), close the others. With retry, close only the lvols that a close
 * failing with -ENOMEM left open without a bdev (a bdev still there is being unregistered,
 * by the removal or by someone else). Either way, an lvol without a bdev whose close (or
 * delete) is in flight already is left to it: a second spdk_lvol_close() would close its blob
 * twice. Then unload the store if every lvol is closed, or look again in a while.
 */
static void
_vbdev_lvs_close_lvols(struct lvol_store_bdev *lvs_bdev, bool retry)
{
	struct spdk_lvol *lvol, *tmp;

	/*
	 * A close or unregister that completes before it returns calls
	 * _vbdev_lvs_remove_bdev_unregistered_cb(), which must not unload the store (and free the
	 * lvols) under this loop.
	 */
	lvs_bdev->closing_lvols = true;
	TAILQ_FOREACH_SAFE(lvol, &lvs_bdev->lvs->lvols, link, tmp) {
		if (lvol->ref_count == 0) {
			/* Closed already; its bdev, if it had one, is gone. */
			continue;
		}
		if (lvol->bdev == NULL) {
			if (lvol->action_in_progress) {
				continue;
			}
			spdk_lvol_close(lvol, _vbdev_lvs_remove_bdev_unregistered_cb, lvs_bdev);
			continue;
		}
		if (!retry) {
			spdk_bdev_unregister(lvol->bdev, _vbdev_lvs_remove_bdev_unregistered_cb,
					     lvs_bdev);
		}
	}
	lvs_bdev->closing_lvols = false;

	_vbdev_lvs_remove_bdev_unregistered_cb(lvs_bdev, 0);
}

static int
vbdev_lvs_close_retry(void *arg)
{
	struct lvol_store_bdev *lvs_bdev = arg;

	/* The removal cancels it when it unloads the store or is refused */
	assert(lvs_bdev->removal_in_progress && lvs_bdev->req != NULL);
	spdk_poller_unregister(&lvs_bdev->close_retry_poller);
	SPDK_INFOLOG(vbdev_lvol, "lvol store %s: looking again at the lvols still open\n",
		     lvs_bdev->lvs->name);
	_vbdev_lvs_close_lvols(lvs_bdev, true);

	return SPDK_POLLER_BUSY;
}

static void
_vbdev_lvs_remove(struct spdk_lvol_store *lvs, spdk_lvs_op_complete cb_fn, void *cb_arg,
		  bool destroy, bool abandon)
{
	struct spdk_lvs_req *req;
	struct lvol_store_bdev *lvs_bdev;

	lvs_bdev = vbdev_get_lvs_bdev_by_lvs(lvs);
	if (!lvs_bdev) {
		SPDK_ERRLOG("No such lvol store found\n");
		if (cb_fn != NULL) {
			cb_fn(cb_arg, -ENODEV);
		}
		return;
	}

	/*
	 * Abandon first, before anything can refuse the unload: from now on nothing more is written
	 * to the base, while the lvol bdevs are unregistered and the lvols closed, and also if the
	 * unload is refused below or by lib/lvol (the store then stays loaded, abandoned). A node
	 * that is losing the store must stop writing to it whatever happens to its unload.
	 */
	if (abandon) {
		spdk_lvs_set_abandoned(lvs);
	}

	if (vbdev_lvs_lvols_opening(lvs)) {
		/*
		 * An lvol still opening is not open yet (ref_count 0, no action in progress), so
		 * lib/lvol would unload or destroy the store and free that lvol under its open.
		 */
		SPDK_ERRLOG("lvol store %s: its lvols are still opening (load in progress); try "
			    "again once the load is over\n", lvs->name);
		if (cb_fn != NULL) {
			cb_fn(cb_arg, -EBUSY);
		}
		return;
	}

	if (vbdev_lvs_parent_op_in_progress(lvs)) {
		/*
		 * A hydrate or detach of one of its lvols is in flight: lib/lvol would refuse to
		 * unload or destroy the store only after the lvol bdevs were unregistered, leaving a
		 * store that serves nothing. Refused before anything is touched; if the base is going
		 * away, the unload is retried until it goes through.
		 */
		SPDK_ERRLOG("lvol store %s: a hydrate or detach of one of its lvols is in progress; "
			    "try again once it is over\n", lvs->name);
		vbdev_lvs_removal_refused(lvs_bdev);
		if (cb_fn != NULL) {
			cb_fn(cb_arg, -EBUSY);
		}
		return;
	}

	req = calloc(1, sizeof(*req));
	if (!req) {
		SPDK_ERRLOG("Cannot alloc memory for vbdev lvol store request pointer\n");
		vbdev_lvs_removal_refused(lvs_bdev);
		if (cb_fn != NULL) {
			cb_fn(cb_arg, -ENOMEM);
		}
		return;
	}

	lvs_bdev->removal_in_progress = true;

	req->cb_fn = cb_fn;
	req->cb_arg = cb_arg;
	lvs_bdev->req = req;

	if (_vbdev_lvs_are_lvols_closed(lvs)) {
		_vbdev_lvs_remove_store(lvs_bdev, destroy);
		return;
	}
	if (destroy) {
		lvs_bdev->destroy_blob_id = SPDK_BLOBID_INVALID;
		_vbdev_lvs_remove_lvol_cb(lvs_bdev, 0);
		return;
	}
	_vbdev_lvs_close_lvols(lvs_bdev, false);
}

void
vbdev_lvs_unload_ext(struct spdk_lvol_store *lvs, bool abandon, spdk_lvs_op_complete cb_fn,
		     void *cb_arg)
{
	/*
	 * _vbdev_lvs_remove() abandons the store first, even if the unload is then refused (-EBUSY
	 * while its lvols are opening, -ENOMEM, or a refusal of lib/lvol): only a store of this
	 * module that is not already being removed (vbdev_get_lvs_bdev_by_lvs() returns NULL for
	 * both; for any other it answers -ENODEV without touching it). A store being removed may
	 * already be freed, so an abandon that comes during a normal unload or a hot-remove of the
	 * same store is refused with -ENODEV, and that unload still writes its clean state.
	 */
	_vbdev_lvs_remove(lvs, cb_fn, cb_arg, false, abandon);
}

void
vbdev_lvs_unload(struct spdk_lvol_store *lvs, spdk_lvs_op_complete cb_fn, void *cb_arg)
{
	vbdev_lvs_unload_ext(lvs, false, cb_fn, cb_arg);
}

void
vbdev_lvs_destruct(struct spdk_lvol_store *lvs, spdk_lvs_op_complete cb_fn, void *cb_arg)
{
	_vbdev_lvs_remove(lvs, cb_fn, cb_arg, true, false);
}

/*
 * lvs_bdev, or the first store after it, that is not being removed. lib/lvol frees the lvs of a
 * store being unloaded before the blobstore unload completes (and that can take a while: a
 * refused blobstore unload is retried), so a store being removed must not be looked at.
 */
static struct lvol_store_bdev *
vbdev_lvs_skip_removals(struct lvol_store_bdev *lvs_bdev)
{
	while (lvs_bdev != NULL && lvs_bdev->removal_in_progress) {
		lvs_bdev = TAILQ_NEXT(lvs_bdev, lvol_stores);
	}
	return lvs_bdev;
}

struct lvol_store_bdev *
vbdev_lvol_store_first(void)
{
	struct lvol_store_bdev *lvs_bdev;

	lvs_bdev = vbdev_lvs_skip_removals(TAILQ_FIRST(&g_spdk_lvol_pairs));
	if (lvs_bdev) {
		SPDK_INFOLOG(vbdev_lvol, "Starting lvolstore iteration at %p\n", lvs_bdev->lvs);
	}

	return lvs_bdev;
}

struct lvol_store_bdev *
vbdev_lvol_store_next(struct lvol_store_bdev *prev)
{
	struct lvol_store_bdev *lvs_bdev;

	if (prev == NULL) {
		SPDK_ERRLOG("prev argument cannot be NULL\n");
		return NULL;
	}

	lvs_bdev = vbdev_lvs_skip_removals(TAILQ_NEXT(prev, lvol_stores));
	if (lvs_bdev) {
		SPDK_INFOLOG(vbdev_lvol, "Continuing lvolstore iteration at %p\n", lvs_bdev->lvs);
	}

	return lvs_bdev;
}

static struct spdk_lvol_store *
_vbdev_get_lvol_store_by_uuid(const struct spdk_uuid *uuid)
{
	struct spdk_lvol_store *lvs = NULL;
	struct lvol_store_bdev *lvs_bdev = vbdev_lvol_store_first();

	while (lvs_bdev != NULL) {
		lvs = lvs_bdev->lvs;
		if (spdk_uuid_compare(&lvs->uuid, uuid) == 0) {
			return lvs;
		}
		lvs_bdev = vbdev_lvol_store_next(lvs_bdev);
	}
	return NULL;
}

struct spdk_lvol_store *
vbdev_get_lvol_store_by_uuid(const char *uuid_str)
{
	struct spdk_uuid uuid;

	if (spdk_uuid_parse(&uuid, uuid_str)) {
		return NULL;
	}

	return _vbdev_get_lvol_store_by_uuid(&uuid);
}

struct spdk_lvol_store *
vbdev_get_lvol_store_by_name(const char *name)
{
	struct spdk_lvol_store *lvs = NULL;
	struct lvol_store_bdev *lvs_bdev = vbdev_lvol_store_first();

	while (lvs_bdev != NULL) {
		lvs = lvs_bdev->lvs;
		if (strncmp(lvs->name, name, sizeof(lvs->name)) == 0) {
			return lvs;
		}
		lvs_bdev = vbdev_lvol_store_next(lvs_bdev);
	}
	return NULL;
}

struct vbdev_lvol_destroy_ctx {
	struct spdk_lvol *lvol;
	spdk_lvol_op_complete cb_fn;
	void *cb_arg;
};

static void
_vbdev_lvol_unregister_unload_lvs(void *cb_arg, int lvserrno)
{
	struct lvol_bdev *lvol_bdev = cb_arg;
	struct lvol_store_bdev *lvs_bdev = lvol_bdev->lvs_bdev;

	if (vbdev_lvs_unload_refused(lvserrno)) {
		/* Still loaded, and still marked as being removed: try again in a while. */
		vbdev_lvs_unload_retry_later(lvs_bdev->lvs, _vbdev_lvol_unregister_unload_lvs,
					     lvol_bdev);
		return;
	}

	if (lvserrno != 0) {
		SPDK_NOTICELOG("lvol store unloaded at shutdown with error %d\n", lvserrno);
	}

	vbdev_lvs_bdev_free(lvs_bdev);

	/*
	 * The bdev is unregistered and its lvol closed, whatever the unload's result (-EIO: the
	 * store's clean state was not written), so its destruct succeeded. Passing the unload's
	 * error would have lib/bdev log the bdev's name, which is the lvol's unique_id, freed by
	 * spdk_lvs_unload() before it called back (and spdk_bdev_finish() would remove the bdev
	 * from its list a second time).
	 */
	spdk_bdev_destruct_done(&lvol_bdev->bdev, 0);
	free(lvol_bdev);
}

static void
_vbdev_lvol_unregister_cb(void *ctx, int lvolerrno)
{
	struct lvol_bdev *lvol_bdev = ctx;
	struct lvol_store_bdev *lvs_bdev = lvol_bdev->lvs_bdev;

	/*
	 * The bdev is freed below whatever the result of the close, and nothing else clears this
	 * pointer. A close that failed (not with -ENOMEM) closed the lvol anyway; after -ENOMEM
	 * the lvol is still open, without a bdev now (a store removal retries its close).
	 */
	lvol_bdev->lvol->bdev = NULL;

	/*
	 * During shutdown, the close of the last lvol unloads its store, unless a removal of the
	 * store is in progress already: that removal unloads it. Not while a load (one that started
	 * after module fini) still opens lvols of the store: they are not open yet, and the unload
	 * would free them under their opens. The close of the last lvol bdev after the load, or the
	 * removal of the base, unloads the store then.
	 */
	if (g_shutdown_started && !lvs_bdev->removal_in_progress &&
	    !vbdev_lvs_lvols_opening(lvs_bdev->lvs) &&
	    _vbdev_lvs_are_lvols_closed(lvs_bdev->lvs)) {
		lvs_bdev->removal_in_progress = true;
		spdk_lvs_unload(lvs_bdev->lvs, _vbdev_lvol_unregister_unload_lvs, lvol_bdev);
		return;
	}

	/*
	 * During shutdown, a close that failed with anything but -ENOMEM closed the lvol all the
	 * same, and the bdev is unregistered: its destruct succeeded. spdk_bdev_finish() takes a
	 * destruct error for an unregister that failed and removes the bdev from its list a second
	 * time, through links that other bdevs, registered or unregistered while the close did its
	 * metadata IO, may have made stale. Outside shutdown the error goes on to the unregister's
	 * caller (_vbdev_lvol_destroy_cb() decides on it).
	 */
	if (g_shutdown_started && lvolerrno != 0 && lvolerrno != -ENOMEM) {
		SPDK_NOTICELOG("lvol %s closed at shutdown with error %d\n",
			       lvol_bdev->lvol->unique_id, lvolerrno);
		lvolerrno = 0;
	}

	spdk_bdev_destruct_done(&lvol_bdev->bdev, lvolerrno);
	free(lvol_bdev);
}

static int
vbdev_lvol_unregister(void *ctx)
{
	struct spdk_lvol *lvol = ctx;
	struct lvol_bdev *lvol_bdev;

	assert(lvol != NULL);
	lvol_bdev = SPDK_CONTAINEROF(lvol->bdev, struct lvol_bdev, bdev);

	spdk_lvol_close(lvol, _vbdev_lvol_unregister_cb, lvol_bdev);

	/* return 1 to indicate we have an operation that must finish asynchronously before the
	 *  lvol is closed
	 */
	return 1;
}

static void
_vbdev_lvol_destroy_cb(void *cb_arg, int bdeverrno)
{
	struct vbdev_lvol_destroy_ctx *ctx = cb_arg;
	struct spdk_lvol *lvol = ctx->lvol;

	if (bdeverrno < 0) {
		if (lvol->ref_count != 0 || lvol->action_in_progress) {
			SPDK_INFOLOG(vbdev_lvol,
				     "Could not unregister bdev during lvol (%s) destroy\n",
				     lvol->unique_id);
			ctx->cb_fn(ctx->cb_arg, bdeverrno);
			free(ctx);
			return;
		}
		/*
		 * The close failed, but it closed the lvol (lib/lvol closes it on every error but
		 * -ENOMEM), and its bdev is gone: delete it. On a failing base its blob delete
		 * fails too, and lib/lvol then removes the lvol anyway (forced removal). Not when
		 * an operation on the lvol is in progress (another delete of it, say): that one
		 * owns it.
		 */
		SPDK_ERRLOG("lvol %s: close failed (%d) during destroy; deleting it anyway\n",
			    lvol->unique_id, bdeverrno);
	}

	spdk_lvol_destroy(lvol, ctx->cb_fn, ctx->cb_arg);
	free(ctx);
}

static void
_vbdev_lvol_destroy(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct vbdev_lvol_destroy_ctx *ctx;
	size_t count;

	assert(lvol != NULL);
	assert(cb_fn != NULL);

	/* Callers other than _vbdev_lvs_remove() must ensure the lvstore is not being removed. */
	assert(cb_fn == _vbdev_lvs_remove_lvol_cb ||
	       vbdev_get_lvs_bdev_by_lvs(lvol->lvol_store) != NULL);

	/*
	 * A close or a delete of the lvol is in flight already: a retried bdev_lvol_delete whose
	 * first call is still running. The first call's bdev is gone and its lvol closed, so a
	 * second destroy would get as far as spdk_lvol_destroy() and delete the blob twice; a
	 * second close of an lvol whose close is in flight would close its blob twice.
	 */
	if (lvol->action_in_progress) {
		SPDK_INFOLOG(vbdev_lvol, "lvol %s: an operation is in progress, cannot delete it\n",
			     lvol->unique_id);
		cb_fn(cb_arg, -EBUSY);
		return;
	}

	/*
	 * A hydrate or detach of it is in flight: lib/lvol would refuse the delete only after the
	 * bdev was unregistered. Refused before anything is touched.
	 */
	if (lvol->parent_op_in_progress) {
		SPDK_ERRLOG("lvol %s: a hydrate or detach of it is in progress, cannot delete it\n",
			    lvol->unique_id);
		cb_fn(cb_arg, -EBUSY);
		return;
	}

	/* Check if it is possible to delete lvol */
	spdk_blob_get_clones(lvol->lvol_store->blobstore, lvol->blob_id, NULL, &count);
	if (count > 1) {
		/* throw an error */
		SPDK_ERRLOG("Cannot delete lvol\n");
		cb_fn(cb_arg, -EPERM);
		return;
	}

	ctx = calloc(1, sizeof(*ctx));
	if (!ctx) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	ctx->lvol = lvol;
	ctx->cb_fn = cb_fn;
	ctx->cb_arg = cb_arg;

	/*
	 * No bdev: a degraded lvol, or one whose bdev went away when its close failed (with
	 * -ENOMEM it is still open; otherwise this close finds it closed and fails, and the
	 * destroy goes on).
	 */
	if (spdk_lvol_is_degraded(lvol) || lvol->bdev == NULL) {
		spdk_lvol_close(lvol, _vbdev_lvol_destroy_cb, ctx);
		return;
	}

	spdk_bdev_unregister(lvol->bdev, _vbdev_lvol_destroy_cb, ctx);
}

void
vbdev_lvol_destroy(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct lvol_store_bdev *lvs_bdev;

	/*
	 * During destruction of an lvolstore, _vbdev_lvs_unload() iterates through lvols until they
	 * are all deleted. There may be some IO required
	 */
	lvs_bdev = vbdev_get_lvs_bdev_by_lvs(lvol->lvol_store);
	if (lvs_bdev == NULL) {
		SPDK_DEBUGLOG(vbdev_lvol, "lvol %s: lvolstore is being removed\n",
			      lvol->unique_id);
		cb_fn(cb_arg, -ENODEV);
		return;
	}

	/*
	 * The module is shutting down (the RPC server still answers until the subsystems' fini is
	 * over). The delete's bdev unregister would close the lvol, and when it was the last open
	 * lvol of its store, that close unloads the store (_vbdev_lvol_unregister_cb), which frees
	 * every lvol of the store before _vbdev_lvol_destroy_cb() runs on this one. Refused, as a
	 * store create is.
	 */
	if (g_shutdown_started) {
		SPDK_NOTICELOG("lvol %s not deleted: the module is shutting down\n", lvol->unique_id);
		cb_fn(cb_arg, -ESHUTDOWN);
		return;
	}

	/*
	 * The load of the store is still opening its lvols. An lvol still opening has no bdev and
	 * ref_count 0 (a bdev_lvol_delete finds it by its UUID or lvs/lvol name): its close would
	 * fail, the destroy would go on and free the lvol under its open. Refuse every delete in
	 * the store until the load is over.
	 */
	if (vbdev_lvs_lvols_opening(lvol->lvol_store)) {
		SPDK_ERRLOG("lvol %s: the lvols of its store are still opening (load in progress); "
			    "try again once the load is over\n", lvol->unique_id);
		cb_fn(cb_arg, -EBUSY);
		return;
	}

	_vbdev_lvol_destroy(lvol, cb_fn, cb_arg);
}

static char *
vbdev_lvol_find_name(struct spdk_lvol *lvol, spdk_blob_id blob_id)
{
	struct spdk_lvol_store *lvs;
	struct spdk_lvol *_lvol;

	assert(lvol != NULL);

	lvs = lvol->lvol_store;

	assert(lvs);

	TAILQ_FOREACH(_lvol, &lvs->lvols, link) {
		if (_lvol->blob_id == blob_id) {
			return _lvol->name;
		}
	}

	return NULL;
}

static int
vbdev_lvol_dump_info_json(void *ctx, struct spdk_json_write_ctx *w)
{
	struct spdk_lvol *lvol = ctx;
	struct lvol_store_bdev *lvs_bdev;
	struct spdk_bdev *bdev;
	struct spdk_blob *blob;
	spdk_blob_id *ids = NULL;
	size_t count, i;
	char *name;
	int rc = 0;

	spdk_json_write_named_object_begin(w, "lvol");

	lvs_bdev = vbdev_get_lvs_bdev_by_lvs(lvol->lvol_store);
	if (!lvs_bdev) {
		SPDK_ERRLOG("No such lvol store found\n");
		rc = -ENODEV;
		goto end;
	}

	bdev = lvs_bdev->bdev;

	spdk_json_write_named_uuid(w, "lvol_store_uuid", &lvol->lvol_store->uuid);

	spdk_json_write_named_string(w, "base_bdev", spdk_bdev_get_name(bdev));

	blob = lvol->blob;

	spdk_json_write_named_bool(w, "thin_provision", spdk_blob_is_thin_provisioned(blob));

	spdk_json_write_named_uint64(w, "num_allocated_clusters",
				     spdk_blob_get_num_allocated_clusters(blob));

	spdk_json_write_named_bool(w, "snapshot", spdk_blob_is_snapshot(blob));

	spdk_json_write_named_bool(w, "clone", spdk_blob_is_clone(blob));

	if (spdk_blob_is_clone(blob)) {
		spdk_blob_id snapshotid = spdk_blob_get_parent_snapshot(lvol->lvol_store->blobstore, lvol->blob_id);
		if (snapshotid != SPDK_BLOBID_INVALID) {
			name = vbdev_lvol_find_name(lvol, snapshotid);
			if (name != NULL) {
				spdk_json_write_named_string(w, "base_snapshot", name);
			} else {
				SPDK_ERRLOG("Cannot obtain snapshots name\n");
			}
		}
	}

	if (spdk_blob_is_snapshot(blob)) {
		/* Take a number of clones */
		rc = spdk_blob_get_clones(lvol->lvol_store->blobstore, lvol->blob_id, NULL, &count);
		if (rc == -ENOMEM && count > 0) {
			ids = malloc(sizeof(spdk_blob_id) * count);
			if (ids == NULL) {
				SPDK_ERRLOG("Cannot allocate memory\n");
				rc = -ENOMEM;
				goto end;
			}

			rc = spdk_blob_get_clones(lvol->lvol_store->blobstore, lvol->blob_id, ids, &count);
			if (rc == 0) {
				spdk_json_write_named_array_begin(w, "clones");
				for (i = 0; i < count; i++) {
					name = vbdev_lvol_find_name(lvol, ids[i]);
					if (name != NULL) {
						spdk_json_write_string(w, name);
					} else {
						SPDK_ERRLOG("Cannot obtain clone name\n");
					}

				}
				spdk_json_write_array_end(w);
			}
			free(ids);
		}

	}

	spdk_json_write_named_bool(w, "esnap_clone", spdk_blob_is_esnap_clone(blob));

	if (spdk_blob_is_esnap_clone(blob)) {
		const char *name;
		size_t name_len;

		rc = spdk_blob_get_esnap_id(blob, (const void **)&name, &name_len);
		if (rc == 0 && name != NULL && strnlen(name, name_len) + 1 == name_len) {
			spdk_json_write_named_string(w, "external_snapshot_name", name);
		}
	}

end:
	spdk_json_write_object_end(w);

	return rc;
}

static void
vbdev_lvol_write_config_json(struct spdk_bdev *bdev, struct spdk_json_write_ctx *w)
{
	/* Nothing to dump as lvol configuration is saved on physical device. */
}

static struct spdk_io_channel *
vbdev_lvol_get_io_channel(void *ctx)
{
	struct spdk_lvol *lvol = ctx;

	return spdk_lvol_get_io_channel(lvol);
}

static bool
vbdev_lvol_io_type_supported(void *ctx, enum spdk_bdev_io_type io_type)
{
	struct spdk_lvol *lvol = ctx;

	switch (io_type) {
	case SPDK_BDEV_IO_TYPE_WRITE:
	case SPDK_BDEV_IO_TYPE_UNMAP:
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		return !spdk_blob_is_read_only(lvol->blob);
	case SPDK_BDEV_IO_TYPE_RESET:
	case SPDK_BDEV_IO_TYPE_READ:
	case SPDK_BDEV_IO_TYPE_SEEK_DATA:
	case SPDK_BDEV_IO_TYPE_SEEK_HOLE:
		return true;
	default:
		return false;
	}
}

static void
lvol_op_comp(void *cb_arg, int bserrno)
{
	struct spdk_bdev_io *bdev_io = cb_arg;
	enum spdk_bdev_io_status status = SPDK_BDEV_IO_STATUS_SUCCESS;

	if (bserrno == -ENOSPC) {
		/* The lvol store is full: no free cluster, or no free md page for
		 * the metadata that maps a new cluster. With an extent table (lib/lvol
		 * creates every blob with one) only an allocation, by a write or a
		 * Write Zeroes to an unallocated cluster, fails this way; without one
		 * (a blob from an SPDK older than v20.01) an unmap that frees a
		 * cluster can too, and it gets the same status. Tell the host that
		 * the store is full, not that the device failed. */
		spdk_bdev_io_complete_nvme_status(bdev_io, 0, SPDK_NVME_SCT_GENERIC,
						  SPDK_NVME_SC_CAPACITY_EXCEEDED);
		return;
	}

	if (bserrno != 0) {
		if (bserrno == -ENOMEM) {
			status = SPDK_BDEV_IO_STATUS_NOMEM;
		} else {
			status = SPDK_BDEV_IO_STATUS_FAILED;
		}
	}

	spdk_bdev_io_complete(bdev_io, status);
}

static void
lvol_unmap(struct spdk_lvol *lvol, struct spdk_io_channel *ch, struct spdk_bdev_io *bdev_io)
{
	uint64_t start_page, num_pages;
	struct spdk_blob *blob = lvol->blob;

	start_page = bdev_io->u.bdev.offset_blocks;
	num_pages = bdev_io->u.bdev.num_blocks;

	spdk_blob_io_unmap(blob, ch, start_page, num_pages, lvol_op_comp, bdev_io);
}

static void
lvol_seek_data(struct spdk_lvol *lvol, struct spdk_bdev_io *bdev_io)
{
	bdev_io->u.bdev.seek.offset = spdk_blob_get_next_allocated_io_unit(lvol->blob,
				      bdev_io->u.bdev.offset_blocks);

	spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_SUCCESS);
}

static void
lvol_seek_hole(struct spdk_lvol *lvol, struct spdk_bdev_io *bdev_io)
{
	bdev_io->u.bdev.seek.offset = spdk_blob_get_next_unallocated_io_unit(lvol->blob,
				      bdev_io->u.bdev.offset_blocks);

	spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_SUCCESS);
}

static void
lvol_write_zeroes(struct spdk_lvol *lvol, struct spdk_io_channel *ch, struct spdk_bdev_io *bdev_io)
{
	uint64_t start_page, num_pages;
	struct spdk_blob *blob = lvol->blob;

	start_page = bdev_io->u.bdev.offset_blocks;
	num_pages = bdev_io->u.bdev.num_blocks;

	spdk_blob_io_write_zeroes(blob, ch, start_page, num_pages, lvol_op_comp, bdev_io);
}

static void
lvol_read(struct spdk_io_channel *ch, struct spdk_bdev_io *bdev_io)
{
	uint64_t start_page, num_pages;
	struct spdk_lvol *lvol = bdev_io->bdev->ctxt;
	struct spdk_blob *blob = lvol->blob;
	struct vbdev_lvol_io *lvol_io = (struct vbdev_lvol_io *)bdev_io->driver_ctx;

	start_page = bdev_io->u.bdev.offset_blocks;
	num_pages = bdev_io->u.bdev.num_blocks;

	lvol_io->ext_io_opts.size = sizeof(lvol_io->ext_io_opts);
	lvol_io->ext_io_opts.memory_domain = bdev_io->u.bdev.memory_domain;
	lvol_io->ext_io_opts.memory_domain_ctx = bdev_io->u.bdev.memory_domain_ctx;

	spdk_blob_io_readv_ext(blob, ch, bdev_io->u.bdev.iovs, bdev_io->u.bdev.iovcnt, start_page,
			       num_pages, lvol_op_comp, bdev_io, &lvol_io->ext_io_opts);
}

static void
lvol_write(struct spdk_lvol *lvol, struct spdk_io_channel *ch, struct spdk_bdev_io *bdev_io)
{
	uint64_t start_page, num_pages;
	struct spdk_blob *blob = lvol->blob;
	struct vbdev_lvol_io *lvol_io = (struct vbdev_lvol_io *)bdev_io->driver_ctx;

	start_page = bdev_io->u.bdev.offset_blocks;
	num_pages = bdev_io->u.bdev.num_blocks;

	lvol_io->ext_io_opts.size = sizeof(lvol_io->ext_io_opts);
	lvol_io->ext_io_opts.memory_domain = bdev_io->u.bdev.memory_domain;
	lvol_io->ext_io_opts.memory_domain_ctx = bdev_io->u.bdev.memory_domain_ctx;

	spdk_blob_io_writev_ext(blob, ch, bdev_io->u.bdev.iovs, bdev_io->u.bdev.iovcnt, start_page,
				num_pages, lvol_op_comp, bdev_io, &lvol_io->ext_io_opts);
}

static int
lvol_reset(struct spdk_bdev_io *bdev_io)
{
	spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);

	return 0;
}

static void
lvol_get_buf_cb(struct spdk_io_channel *ch, struct spdk_bdev_io *bdev_io, bool success)
{
	if (!success) {
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}

	lvol_read(ch, bdev_io);
}

static void
vbdev_lvol_submit_request(struct spdk_io_channel *ch, struct spdk_bdev_io *bdev_io)
{
	struct spdk_lvol *lvol = bdev_io->bdev->ctxt;

	switch (bdev_io->type) {
	case SPDK_BDEV_IO_TYPE_READ:
		spdk_bdev_io_get_buf(bdev_io, lvol_get_buf_cb,
				     bdev_io->u.bdev.num_blocks * bdev_io->bdev->blocklen);
		break;
	case SPDK_BDEV_IO_TYPE_WRITE:
		lvol_write(lvol, ch, bdev_io);
		break;
	case SPDK_BDEV_IO_TYPE_RESET:
		lvol_reset(bdev_io);
		break;
	case SPDK_BDEV_IO_TYPE_UNMAP:
		lvol_unmap(lvol, ch, bdev_io);
		break;
	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
		lvol_write_zeroes(lvol, ch, bdev_io);
		break;
	case SPDK_BDEV_IO_TYPE_SEEK_DATA:
		lvol_seek_data(lvol, bdev_io);
		break;
	case SPDK_BDEV_IO_TYPE_SEEK_HOLE:
		lvol_seek_hole(lvol, bdev_io);
		break;
	default:
		SPDK_INFOLOG(vbdev_lvol, "lvol: unsupported I/O type %d\n", bdev_io->type);
		spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
		return;
	}
	return;
}

static int
vbdev_lvol_get_memory_domains(void *ctx, struct spdk_memory_domain **domains, int array_size)
{
	struct spdk_lvol *lvol = ctx;
	struct spdk_bdev *base_bdev, *esnap_bdev;
	struct spdk_bs_dev *bs_dev;
	struct spdk_lvol_store *lvs;
	int base_cnt, esnap_cnt;

	lvs = lvol->lvol_store;
	base_bdev = lvs->bs_dev->get_base_bdev(lvol->lvol_store->bs_dev);

	base_cnt = spdk_bdev_get_memory_domains(base_bdev, domains, array_size);
	if (base_cnt < 0) {
		return base_cnt;
	}

	if (lvol->blob == NULL) {
		/*
		 * This is probably called due to an open happening during blobstore load. Another
		 * open will follow shortly that has lvol->blob set.
		 */
		return -EAGAIN;
	}

	if (!spdk_blob_is_esnap_clone(lvol->blob)) {
		return base_cnt;
	}

	bs_dev = spdk_blob_get_esnap_bs_dev(lvol->blob);
	if (bs_dev == NULL) {
		assert(false);
		SPDK_ERRLOG("lvol %s is an esnap clone but has no esnap device\n", lvol->unique_id);
		return base_cnt;
	}

	if (bs_dev->get_base_bdev == NULL) {
		/*
		 * If this were a blob_bdev, we wouldn't be here. We are probably here because an
		 * lvol bdev is being registered with spdk_bdev_register() before the external
		 * snapshot bdev is loaded. Ideally, the load of a missing esnap would trigger an
		 * event that causes the lvol bdev's memory domain information to be updated.
		 */
		return base_cnt;
	}

	esnap_bdev = bs_dev->get_base_bdev(bs_dev);
	if (esnap_bdev == NULL) {
		/*
		 * The esnap bdev has not yet been loaded. Anyone that has opened at this point may
		 * miss out on using memory domains if base_cnt is zero.
		 */
		SPDK_NOTICELOG("lvol %s reporting %d memory domains, not including missing esnap\n",
			       lvol->unique_id, base_cnt);
		return base_cnt;
	}

	if (base_cnt < array_size) {
		array_size -= base_cnt;
		domains += base_cnt;
	} else {
		array_size = 0;
		domains = NULL;
	}

	esnap_cnt = spdk_bdev_get_memory_domains(esnap_bdev, domains, array_size);
	if (esnap_cnt <= 0) {
		return base_cnt;
	}

	return base_cnt + esnap_cnt;
}

/* TODO: when get_memory_domains() logic is removed, fix get_memory_domain_types() here
 * to only report the types supported by both the base bdev and its esnap parent (if it
 * exists).
 */
static int
vbdev_lvol_get_memory_domain_types(void *ctx, enum spdk_dma_device_type *types, uint32_t array_size)
{
	struct spdk_memory_domain *domains[16] = {};
	uint32_t i;
	int rc;

	rc = vbdev_lvol_get_memory_domains(ctx, domains, SPDK_COUNTOF(domains));
	if (rc <= 0) {
		return rc;
	}

	for (i = 0; i < spdk_min((uint32_t)rc, array_size); i++) {
		types[i] = spdk_memory_domain_get_dma_device_type(domains[i]);
	}

	return rc;
}

static struct spdk_bdev_fn_table vbdev_lvol_fn_table = {
	.destruct		= vbdev_lvol_unregister,
	.io_type_supported	= vbdev_lvol_io_type_supported,
	.submit_request		= vbdev_lvol_submit_request,
	.get_io_channel		= vbdev_lvol_get_io_channel,
	.dump_info_json		= vbdev_lvol_dump_info_json,
	.write_config_json	= vbdev_lvol_write_config_json,
	.get_memory_domains	= vbdev_lvol_get_memory_domains,
	.get_memory_domain_types = vbdev_lvol_get_memory_domain_types,
};

static void
lvol_destroy_cb(void *cb_arg, int bdeverrno)
{
}

static void
_create_lvol_disk_destroy_cb(void *cb_arg, int bdeverrno)
{
	struct spdk_lvol *lvol = cb_arg;

	if (bdeverrno < 0) {
		SPDK_ERRLOG("Could not unregister bdev for lvol %s\n",
			    lvol->unique_id);
		return;
	}

	spdk_lvol_destroy(lvol, lvol_destroy_cb, NULL);
}

static void
_create_lvol_disk_unload_cb(void *cb_arg, int bdeverrno)
{
	struct spdk_lvol *lvol = cb_arg;

	if (bdeverrno < 0) {
		SPDK_ERRLOG("Could not unregister bdev for lvol %s\n",
			    lvol->unique_id);
		return;
	}

	TAILQ_REMOVE(&lvol->lvol_store->lvols, lvol, link);
	free(lvol);
}

static int
_create_lvol_disk(struct spdk_lvol *lvol, bool destroy)
{
	struct spdk_bdev *bdev;
	struct lvol_bdev *lvol_bdev;
	struct lvol_store_bdev *lvs_bdev;
	uint64_t total_size;
	unsigned char *alias;
	int rc;

	if (spdk_lvol_is_degraded(lvol)) {
		SPDK_NOTICELOG("lvol %s: blob is degraded: deferring bdev creation\n",
			       lvol->unique_id);
		return 0;
	}

	lvs_bdev = vbdev_get_lvs_bdev_by_lvs(lvol->lvol_store);
	if (lvs_bdev == NULL) {
		SPDK_ERRLOG("No spdk lvs-bdev pair found for lvol %s\n", lvol->unique_id);
		assert(false);
		return -ENODEV;
	}

	lvol_bdev = calloc(1, sizeof(struct lvol_bdev));
	if (!lvol_bdev) {
		SPDK_ERRLOG("Cannot alloc memory for lvol bdev\n");
		return -ENOMEM;
	}

	lvol_bdev->lvol = lvol;
	lvol_bdev->lvs_bdev = lvs_bdev;

	bdev = &lvol_bdev->bdev;
	bdev->name = lvol->unique_id;
	bdev->product_name = "Logical Volume";
	bdev->blocklen = spdk_bs_get_io_unit_size(lvol->lvol_store->blobstore);
	total_size = spdk_blob_get_num_clusters(lvol->blob) *
		     spdk_bs_get_cluster_size(lvol->lvol_store->blobstore);
	assert((total_size % bdev->blocklen) == 0);
	bdev->blockcnt = total_size / bdev->blocklen;
	bdev->uuid = lvol->uuid;
	bdev->required_alignment = lvs_bdev->bdev->required_alignment;
	bdev->split_on_optimal_io_boundary = true;
	bdev->optimal_io_boundary = spdk_bs_get_cluster_size(lvol->lvol_store->blobstore) / bdev->blocklen;

	bdev->ctxt = lvol;
	bdev->fn_table = &vbdev_lvol_fn_table;
	bdev->module = &g_lvol_if;
	bdev->phys_blocklen = lvol->lvol_store->bs_dev->phys_blocklen;

	bdev->numa = lvs_bdev->bdev->numa;

	/* Set default bdev reset waiting time. This value indicates how much
	 * time a reset should wait before forcing a reset down to the underlying
	 * bdev module.
	 * Setting this parameter is mainly to avoid "empty" resets to a shared
	 * bdev that may be used by multiple lvols. */
	bdev->reset_io_drain_timeout = SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE;

	rc = spdk_bdev_register(bdev);
	if (rc) {
		free(lvol_bdev);
		return rc;
	}
	lvol->bdev = bdev;

	alias = spdk_sprintf_alloc("%s/%s", lvs_bdev->lvs->name, lvol->name);
	if (alias == NULL) {
		SPDK_ERRLOG("Cannot alloc memory for alias\n");
		spdk_bdev_unregister(lvol->bdev, (destroy ? _create_lvol_disk_destroy_cb :
						  _create_lvol_disk_unload_cb), lvol);
		return -ENOMEM;
	}

	rc = spdk_bdev_alias_add(bdev, alias);
	if (rc != 0) {
		SPDK_ERRLOG("Cannot add alias to lvol bdev\n");
		spdk_bdev_unregister(lvol->bdev, (destroy ? _create_lvol_disk_destroy_cb :
						  _create_lvol_disk_unload_cb), lvol);
	}
	free(alias);

	return rc;
}

static void
_vbdev_lvol_create_cb(void *cb_arg, struct spdk_lvol *lvol, int lvolerrno)
{
	struct spdk_lvol_with_handle_req *req = cb_arg;

	if (lvolerrno < 0) {
		goto end;
	}

	lvolerrno = _create_lvol_disk(lvol, true);

end:
	req->cb_fn(req->cb_arg, lvol, lvolerrno);
	free(req);
}

int
vbdev_lvol_create(struct spdk_lvol_store *lvs, const char *name, uint64_t sz,
		  bool thin_provision, enum lvol_clear_method clear_method, spdk_lvol_op_with_handle_complete cb_fn,
		  void *cb_arg)
{
	struct spdk_lvol_with_handle_req *req;
	int rc;

	req = calloc(1, sizeof(*req));
	if (req == NULL) {
		return -ENOMEM;
	}
	req->cb_fn = cb_fn;
	req->cb_arg = cb_arg;

	rc = spdk_lvol_create(lvs, name, sz, thin_provision, clear_method,
			      _vbdev_lvol_create_cb, req);
	if (rc != 0) {
		free(req);
	}

	return rc;
}

void
vbdev_lvol_create_snapshot(struct spdk_lvol *lvol, const char *snapshot_name,
			   spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol_with_handle_req *req;

	req = calloc(1, sizeof(*req));
	if (req == NULL) {
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	req->cb_fn = cb_fn;
	req->cb_arg = cb_arg;

	spdk_lvol_create_snapshot(lvol, snapshot_name, _vbdev_lvol_create_cb, req);
}

void
vbdev_lvol_create_clone(struct spdk_lvol *lvol, const char *clone_name,
			spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol_with_handle_req *req;

	req = calloc(1, sizeof(*req));
	if (req == NULL) {
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	req->cb_fn = cb_fn;
	req->cb_arg = cb_arg;

	spdk_lvol_create_clone(lvol, clone_name, _vbdev_lvol_create_cb, req);
}

static void
ignore_bdev_event_cb(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
}

void
vbdev_lvol_create_bdev_clone(const char *esnap_name,
			     struct spdk_lvol_store *lvs, const char *clone_name,
			     spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol_with_handle_req *req;
	struct spdk_bdev_desc *desc;
	struct spdk_bdev *bdev;
	char bdev_uuid[SPDK_UUID_STRING_LEN];
	uint64_t sz;
	int rc;

	if (lvs == NULL) {
		SPDK_ERRLOG("lvol store not specified\n");
		cb_fn(cb_arg, NULL, -EINVAL);
		return;
	}

	rc = spdk_bdev_open_ext(esnap_name, false, ignore_bdev_event_cb, NULL, &desc);
	if (rc != 0) {
		SPDK_ERRLOG("bdev '%s' could not be opened: error %d\n", esnap_name, rc);
		cb_fn(cb_arg, NULL, rc);
		return;
	}
	bdev = spdk_bdev_desc_get_bdev(desc);

	rc = spdk_uuid_fmt_lower(bdev_uuid, sizeof(bdev_uuid), spdk_bdev_get_uuid(bdev));
	if (rc != 0) {
		spdk_bdev_close(desc);
		SPDK_ERRLOG("bdev %s: unable to parse UUID\n", esnap_name);
		assert(false);
		cb_fn(cb_arg, NULL, -ENODEV);
		return;
	}

	req = calloc(1, sizeof(*req));
	if (req == NULL) {
		spdk_bdev_close(desc);
		cb_fn(cb_arg, NULL, -ENOMEM);
		return;
	}

	req->cb_fn = cb_fn;
	req->cb_arg = cb_arg;

	sz = spdk_bdev_get_num_blocks(bdev) * spdk_bdev_get_block_size(bdev);
	rc = spdk_lvol_create_esnap_clone(bdev_uuid, sizeof(bdev_uuid), sz, lvs, clone_name,
					  _vbdev_lvol_create_cb, req);
	spdk_bdev_close(desc);
	if (rc != 0) {
		cb_fn(cb_arg, NULL, rc);
		free(req);
	}
}

static void
_vbdev_lvol_rename_cb(void *cb_arg, int lvolerrno)
{
	struct spdk_lvol_req *req = cb_arg;

	if (lvolerrno != 0) {
		SPDK_ERRLOG("Renaming lvol failed\n");
	}

	req->cb_fn(req->cb_arg, lvolerrno);
	free(req);
}

void
vbdev_lvol_rename(struct spdk_lvol *lvol, const char *new_lvol_name,
		  spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol_req *req;
	int rc;

	rc = _vbdev_lvol_change_bdev_alias(lvol, new_lvol_name);
	if (rc != 0) {
		SPDK_ERRLOG("renaming lvol to '%s' does not succeed\n", new_lvol_name);
		cb_fn(cb_arg, rc);
		return;
	}

	req = calloc(1, sizeof(*req));
	if (req == NULL) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}
	req->cb_fn = cb_fn;
	req->cb_arg = cb_arg;

	spdk_lvol_rename(lvol, new_lvol_name, _vbdev_lvol_rename_cb, req);
}

static void
_vbdev_lvol_resize_cb(void *cb_arg, int lvolerrno)
{
	struct spdk_lvol_req *req = cb_arg;
	struct spdk_lvol *lvol = req->lvol;
	uint64_t total_size;

	/* change bdev size */
	if (lvolerrno != 0) {
		SPDK_ERRLOG("CB function for bdev lvol %s receive error no: %d.\n", lvol->name, lvolerrno);
		goto finish;
	}

	total_size = spdk_blob_get_num_clusters(lvol->blob) *
		     spdk_bs_get_cluster_size(lvol->lvol_store->blobstore);
	assert((total_size % lvol->bdev->blocklen) == 0);

	lvolerrno = spdk_bdev_notify_blockcnt_change(lvol->bdev, total_size / lvol->bdev->blocklen);
	if (lvolerrno != 0) {
		SPDK_ERRLOG("Could not change num blocks for bdev lvol %s with error no: %d.\n",
			    lvol->name, lvolerrno);
	}

finish:
	req->cb_fn(req->cb_arg, lvolerrno);
	free(req);
}

void
vbdev_lvol_resize(struct spdk_lvol *lvol, uint64_t sz, spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol_req *req;

	if (lvol == NULL) {
		SPDK_ERRLOG("lvol does not exist\n");
		cb_fn(cb_arg, -EINVAL);
		return;
	}

	assert(lvol->bdev != NULL);

	req = calloc(1, sizeof(*req));
	if (req == NULL) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	req->cb_fn = cb_fn;
	req->cb_arg = cb_arg;
	req->sz = sz;
	req->lvol = lvol;

	spdk_lvol_resize(req->lvol, req->sz, _vbdev_lvol_resize_cb, req);
}

static void
_vbdev_lvol_set_read_only_cb(void *cb_arg, int lvolerrno)
{
	struct spdk_lvol_req *req = cb_arg;
	struct spdk_lvol *lvol = req->lvol;

	if (lvolerrno != 0) {
		SPDK_ERRLOG("Could not set bdev lvol %s as read only due to error: %d.\n", lvol->name, lvolerrno);
	}

	req->cb_fn(req->cb_arg, lvolerrno);
	free(req);
}

void
vbdev_lvol_set_read_only(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct spdk_lvol_req *req;

	if (lvol == NULL) {
		SPDK_ERRLOG("lvol does not exist\n");
		cb_fn(cb_arg, -EINVAL);
		return;
	}

	assert(lvol->bdev != NULL);

	req = calloc(1, sizeof(*req));
	if (req == NULL) {
		cb_fn(cb_arg, -ENOMEM);
		return;
	}

	req->cb_fn = cb_fn;
	req->cb_arg = cb_arg;
	req->lvol = lvol;

	spdk_lvol_set_read_only(lvol, _vbdev_lvol_set_read_only_cb, req);
}

static int
vbdev_lvs_init(void)
{
	return 0;
}

static void vbdev_lvs_fini_start_iter(struct lvol_store_bdev *lvs_bdev);

static void
vbdev_lvs_fini_start_unload_cb(void *cb_arg, int lvserrno)
{
	struct lvol_store_bdev *lvs_bdev = cb_arg;
	struct lvol_store_bdev *next_lvs_bdev;

	if (vbdev_lvs_unload_refused(lvserrno)) {
		/* Still loaded, and still marked as being removed: try again in a while. */
		vbdev_lvs_unload_retry_later(lvs_bdev->lvs, vbdev_lvs_fini_start_unload_cb,
					     lvs_bdev);
		return;
	}

	if (lvserrno != 0) {
		SPDK_INFOLOG(vbdev_lvol, "Lvol store removed with error: %d.\n", lvserrno);
	}

	next_lvs_bdev = vbdev_lvol_store_next(lvs_bdev);
	vbdev_lvs_bdev_free(lvs_bdev);

	vbdev_lvs_fini_start_iter(next_lvs_bdev);
}

static void
vbdev_lvs_fini_start_iter(struct lvol_store_bdev *lvs_bdev)
{
	struct spdk_lvol_store *lvs;

	/*
	 * Stores being removed are skipped: their removal releases them. So are stores whose
	 * lvols are still opening (a load that started after fini began): the closes of their lvol
	 * bdevs, or the removal of their base, unload them once the load is over.
	 */
	while (lvs_bdev != NULL) {
		lvs = lvs_bdev->lvs;

		if (!vbdev_lvs_lvols_opening(lvs) && _vbdev_lvs_are_lvols_closed(lvs)) {
			lvs_bdev->removal_in_progress = true;
			spdk_lvs_unload(lvs, vbdev_lvs_fini_start_unload_cb, lvs_bdev);
			return;
		}
		lvs_bdev = vbdev_lvol_store_next(lvs_bdev);
	}

	spdk_bdev_module_fini_start_done();
}

/*
 * A load in progress may be opening the lvols of its store: they are not open yet (ref_count 0),
 * and the unload of the store would free them under their opens. So module fini waits for every
 * load to end; _vbdev_lvs_examine_done() calls this again once the last one is over.
 */
static void
vbdev_lvs_fini_start_continue(void *ctx)
{
	if (!TAILQ_EMPTY(&g_lvs_loads)) {
		g_lvs_fini_start_pending = true;
		return;
	}

	vbdev_lvs_fini_start_iter(vbdev_lvol_store_first());
}

static void
vbdev_lvs_fini_start(void)
{
	g_shutdown_started = true;
	if (!TAILQ_EMPTY(&g_lvs_loads)) {
		SPDK_NOTICELOG("waiting for the lvol store loads in progress to end\n");
	}
	vbdev_lvs_fini_start_continue(NULL);
}

static int
vbdev_lvs_get_ctx_size(void)
{
	return sizeof(struct vbdev_lvol_io);
}

/* The load is over, on every path: report it, and forget it */
static void
_vbdev_lvs_examine_done(struct vbdev_lvs_load *load, int lvserrno)
{
	vbdev_lvs_load_cb cb_fn = load->cb_fn;
	void *cb_arg = load->cb_arg;
	struct spdk_bdev *bdev = load->bdev;
	struct spdk_lvol_store *lvs = NULL;
	int lvols_found = 0, lvols_opened = 0;

	if (lvserrno == 0) {
		lvs = load->lvs;
		lvols_found = load->lvols_found;
		lvols_opened = lvs->lvols_opened;
	}

	TAILQ_REMOVE(&g_lvs_loads, load, link);
	spdk_poller_unregister(&load->open_retry_poller);
	free(load);

	cb_fn(cb_arg, lvs, lvols_found, lvols_opened, lvserrno);

	/* A create of a store on the bdev that waited for this load starts now. */
	vbdev_lvs_create_resume_later(bdev);

	if (g_lvs_fini_start_pending && TAILQ_EMPTY(&g_lvs_loads)) {
		/*
		 * Module fini waited for this load: go on, once lib/lvol is off the stack.
		 * (spdk_thread_send_msg() aborts rather than fail.)
		 */
		g_lvs_fini_start_pending = false;
		spdk_thread_send_msg(spdk_get_thread(), vbdev_lvs_fini_start_continue, NULL);
	}
}

/* Completion of the unload of a store that lib/lvol loaded but that cannot be used */
static void
_vbdev_lvs_examine_failed(void *cb_arg, int lvserrno)
{
	struct vbdev_lvs_load *load = cb_arg;

	if (vbdev_lvs_unload_refused(lvserrno)) {
		/* Still loaded: try again in a while. The load ends with the unload. */
		vbdev_lvs_unload_retry_later(load->lvs, _vbdev_lvs_examine_failed, load);
		return;
	}

	/* The store is gone */
	load->lvs = NULL;
	_vbdev_lvs_examine_done(load, load->lvserrno);
}

/*
 * Completion of the abandon unload of a store whose base was removed while its lvols opened. A
 * refused unload is retried until the store is gone (its lvs_bdev has base_removed set); the
 * load fails either way. The store, and maybe the base bdev, may be freed by now: no names.
 */
static void
_vbdev_lvs_examine_removed_cb(void *cb_arg, int lvserrno)
{
	struct vbdev_lvs_load *load = cb_arg;

	if (vbdev_lvs_unload_refused(lvserrno)) {
		SPDK_NOTICELOG("unload of an lvstore whose base was removed during its load refused "
			       "(%d); retried until the store is gone\n", lvserrno);
	} else if (lvserrno != 0) {
		SPDK_NOTICELOG("lvstore whose base was removed during its load unloaded with error "
			       "%d\n", lvserrno);
	}

	load->lvs = NULL;
	_vbdev_lvs_examine_done(load, -ENODEV);
}

/* Every lvol open of the load is over */
static void
_vbdev_lvs_examine_opened(struct vbdev_lvs_load *load)
{
	struct lvol_store_bdev *lvs_bdev;

	load->opening = false;

	if (load->remove_pending) {
		/*
		 * The base went away during the load: unload the whole store, abandoned (this load
		 * served nothing yet, and the base may be failing), and fail the load. The lvs_bdev
		 * exists, and is not being removed: no removal could start while the lvols opened.
		 */
		SPDK_NOTICELOG("bdev %s was removed during the load of lvstore %s: unloading the "
			       "store (abandoned)\n", spdk_bdev_get_name(load->bdev), load->lvs->name);
		lvs_bdev = vbdev_get_lvs_bdev_by_lvs(load->lvs);
		assert(lvs_bdev != NULL);
		if (lvs_bdev != NULL) {
			lvs_bdev->base_removed = true;
		}
		/*
		 * Abandoned before anything can refuse the unload: if it is refused, its retries
		 * (the hot-remove's, normal unloads) write nothing either.
		 */
		vbdev_lvs_unload_ext(load->lvs, true, _vbdev_lvs_examine_removed_cb, load);
		return;
	}

	SPDK_INFOLOG(vbdev_lvol, "Opening lvols finished\n");
	_vbdev_lvs_examine_done(load, 0);
}

static void _vbdev_lvs_examine_finish(void *cb_arg, struct spdk_lvol *lvol, int lvolerrno);

/* Open again the first lvol whose open failed with -ENOMEM */
static void
_vbdev_lvs_examine_reopen(struct vbdev_lvs_load *load)
{
	struct spdk_lvol_store *lvs = load->lvs;
	struct spdk_lvol *lvol;

	lvol = TAILQ_FIRST(&lvs->retry_open_lvols);
	TAILQ_REMOVE(&lvs->retry_open_lvols, lvol, link);
	TAILQ_INSERT_HEAD(&lvs->lvols, lvol, link);
	load->opens_in_flight++;
	spdk_lvol_open(lvol, _vbdev_lvs_examine_finish, load);
}

static int
_vbdev_lvs_examine_reopen_poll(void *arg)
{
	struct vbdev_lvs_load *load = arg;

	spdk_poller_unregister(&load->open_retry_poller);
	if (!TAILQ_EMPTY(&load->lvs->retry_open_lvols)) {
		_vbdev_lvs_examine_reopen(load);
	}

	return SPDK_POLLER_BUSY;
}

/*
 * An open failed with -ENOMEM and no other open is in flight: no completion will open it again,
 * so the load would never end (nor would a removal of the base that waits for it). Open it again
 * in a while.
 */
static void
_vbdev_lvs_examine_reopen_later(struct vbdev_lvs_load *load)
{
	if (load->open_retry_poller != NULL) {
		return;
	}
	load->open_retry_poller = SPDK_POLLER_REGISTER(_vbdev_lvs_examine_reopen_poll, load,
				  VBDEV_LVOL_RETRY_US);
	if (load->open_retry_poller == NULL) {
		SPDK_ERRLOG("lvol store %s: cannot schedule the retry of an lvol open\n",
			    load->lvs->name);
	}
}

static void
_vbdev_lvs_examine_finish(void *cb_arg, struct spdk_lvol *lvol, int lvolerrno)
{
	struct vbdev_lvs_load *load = cb_arg;
	struct spdk_lvol_store *lvs = load->lvs;

	assert(load->opens_in_flight > 0);
	load->opens_in_flight--;

	if (lvolerrno != 0) {
		TAILQ_REMOVE(&lvs->lvols, lvol, link);
		if (lvolerrno == -ENOMEM) {
			TAILQ_INSERT_TAIL(&lvs->retry_open_lvols, lvol, link);
			/* The completion of another open in flight opens it again. */
			if (load->opens_in_flight == 0) {
				_vbdev_lvs_examine_reopen_later(load);
			}
			return;
		}
		SPDK_ERRLOG("Error opening lvol %s\n", lvol->unique_id);
		lvs->lvol_count--;
		free(lvol);
		goto end;
	}

	if (load->remove_pending) {
		/* The store is unloaded once the opens are over: no bdev for it */
		SPDK_INFOLOG(vbdev_lvol, "lvol %s opened, base bdev removed: no bdev\n",
			     lvol->unique_id);
		lvs->lvols_opened++;
		goto end;
	}

	if (_create_lvol_disk(lvol, false)) {
		SPDK_ERRLOG("Cannot create bdev for lvol %s\n", lvol->unique_id);
		lvs->lvol_count--;
		goto end;
	}

	lvs->lvols_opened++;
	SPDK_INFOLOG(vbdev_lvol, "Opening lvol %s succeeded\n", lvol->unique_id);

end:
	if (!TAILQ_EMPTY(&lvs->retry_open_lvols)) {
		_vbdev_lvs_examine_reopen(load);
		return;
	}
	if (lvs->lvols_opened >= lvs->lvol_count) {
		_vbdev_lvs_examine_opened(load);
	}
}

/* Walks a tree of clones that are no longer degraded to create bdevs. */
static int
create_esnap_clone_lvol_disks(void *ctx, struct spdk_lvol *lvol)
{
	struct spdk_bdev *bdev = ctx;
	int rc;

	rc = _create_lvol_disk(lvol, false);
	if (rc != 0) {
		SPDK_ERRLOG("lvol %s: failed to create bdev after esnap hotplug of %s: %d\n",
			    lvol->unique_id, spdk_bdev_get_name(bdev), rc);
		/* Do not prevent creation of other clones in case of one failure. */
		return 0;
	}

	return spdk_lvol_iter_immediate_clones(lvol, create_esnap_clone_lvol_disks, ctx);
}

static void
vbdev_lvs_hotplug(void *ctx, struct spdk_lvol *lvol, int lvolerrno)
{
	struct spdk_bdev *esnap_clone_bdev = ctx;

	if (lvolerrno != 0) {
		SPDK_ERRLOG("lvol %s: during examine of bdev %s: not creating clone bdev due to "
			    "error %d\n", lvol->unique_id, spdk_bdev_get_name(esnap_clone_bdev),
			    lvolerrno);
		return;
	}
	create_esnap_clone_lvol_disks(esnap_clone_bdev, lvol);
}

static void
vbdev_lvs_examine_config(struct spdk_bdev *bdev)
{
	char uuid_str[SPDK_UUID_STRING_LEN];

	spdk_uuid_fmt_lower(uuid_str, sizeof(uuid_str), &bdev->uuid);

	if (spdk_lvs_notify_hotplug(uuid_str, sizeof(uuid_str), vbdev_lvs_hotplug, bdev)) {
		SPDK_INFOLOG(vbdev_lvol, "bdev %s: claimed by one or more esnap clones\n",
			     uuid_str);
	}
	spdk_bdev_module_examine_done(&g_lvol_if);
}

static void
_vbdev_lvs_examine_cb(void *arg, struct spdk_lvol_store *lvol_store, int lvserrno)
{
	struct lvol_store_bdev *lvs_bdev;
	struct spdk_lvs_with_handle_req *req = (struct spdk_lvs_with_handle_req *)arg;
	struct spdk_lvol *lvol, *tmp;
	struct vbdev_lvs_load *load = req->cb_arg;

	if (lvserrno == -EEXIST) {
		SPDK_INFOLOG(vbdev_lvol,
			     "Name for lvolstore on device %s conflicts with name for already loaded lvs\n",
			     req->base_bdev->name);
		/* On error blobstore destroys bs_dev itself */
		_vbdev_lvs_examine_done(load, lvserrno);
		goto end;
	} else if (lvserrno != 0) {
		SPDK_INFOLOG(vbdev_lvol, "Lvol store not found on %s\n", req->base_bdev->name);
		/* On error blobstore destroys bs_dev itself */
		_vbdev_lvs_examine_done(load, lvserrno);
		goto end;
	}

	load->lvs = lvol_store;

	/*
	 * On the failures below, this process never used the store, and the base may be gone or
	 * held by another module: abandon it before the unload, which then writes nothing to the
	 * base (no used masks, no clean flag on a store that may be dirty).
	 */
	if (load->remove_pending) {
		SPDK_NOTICELOG("bdev %s was removed during the load of lvstore %s: unloading the "
			       "store (abandoned)\n", req->base_bdev->name, lvol_store->name);
		load->lvserrno = -ENODEV;
		spdk_lvs_set_abandoned(lvol_store);
		spdk_lvs_unload(lvol_store, _vbdev_lvs_examine_failed, load);
		goto end;
	}

	lvserrno = spdk_bs_bdev_claim(lvol_store->bs_dev, &g_lvol_if);
	if (lvserrno != 0) {
		SPDK_INFOLOG(vbdev_lvol, "Lvol store base bdev already claimed by another bdev\n");
		load->lvserrno = lvserrno;
		spdk_lvs_set_abandoned(lvol_store);
		spdk_lvs_unload(lvol_store, _vbdev_lvs_examine_failed, load);
		goto end;
	}

	lvs_bdev = calloc(1, sizeof(*lvs_bdev));
	if (!lvs_bdev) {
		SPDK_ERRLOG("Cannot alloc memory for lvs_bdev\n");
		load->lvserrno = -ENOMEM;
		spdk_lvs_set_abandoned(lvol_store);
		spdk_lvs_unload(lvol_store, _vbdev_lvs_examine_failed, load);
		goto end;
	}

	lvs_bdev->lvs = lvol_store;
	lvs_bdev->bdev = req->base_bdev;

	TAILQ_INSERT_TAIL(&g_spdk_lvol_pairs, lvs_bdev, lvol_stores);

	SPDK_INFOLOG(vbdev_lvol, "Lvol store found on %s - begin parsing\n",
		     req->base_bdev->name);

	lvol_store->lvols_opened = 0;
	load->lvols_found = lvol_store->lvol_count;

	if (TAILQ_EMPTY(&lvol_store->lvols)) {
		SPDK_INFOLOG(vbdev_lvol, "Lvol store examination done\n");
		_vbdev_lvs_examine_done(load, 0);
	} else {
		/*
		 * Open all lvols. Until the last open is over, the store cannot be removed. Every
		 * open counts as in flight from the start: one that fails at once with -ENOMEM is
		 * opened again by a later completion.
		 */
		load->opening = true;
		TAILQ_FOREACH(lvol, &lvol_store->lvols, link) {
			load->opens_in_flight++;
		}
		TAILQ_FOREACH_SAFE(lvol, &lvol_store->lvols, link, tmp) {
			spdk_lvol_open(lvol, _vbdev_lvs_examine_finish, load);
		}
	}

end:
	/*
	 * The load is over: the store is in g_spdk_lvol_pairs, or the load failed. A store that
	 * loaded but could not be claimed or tracked is being unloaded, and serves no IO.
	 */
	assert(g_lvs_inflight > 0);
	g_lvs_inflight--;
	free(req);
}

/*
 * Load the store on bdev with action, and report the result to cb_fn. The load is tracked in
 * g_lvs_loads until it is over, its lvol opens included.
 */
static void
_vbdev_lvs_examine(struct spdk_bdev *bdev,
		   void (*action)(struct spdk_bs_dev *bs_dev, spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg),
		   vbdev_lvs_load_cb cb_fn, void *cb_arg)
{
	struct spdk_bs_dev *bs_dev;
	struct spdk_lvs_with_handle_req *req;
	struct vbdev_lvs_load *load;
	int rc;

	load = calloc(1, sizeof(*load));
	if (load == NULL) {
		SPDK_ERRLOG("Cannot alloc memory for vbdev lvol store load\n");
		cb_fn(cb_arg, NULL, 0, 0, -ENOMEM);
		return;
	}
	load->bdev = bdev;
	load->cb_fn = cb_fn;
	load->cb_arg = cb_arg;
	TAILQ_INSERT_TAIL(&g_lvs_loads, load, link);

	req = calloc(1, sizeof(*req));
	if (req == NULL) {
		SPDK_ERRLOG("Cannot alloc memory for vbdev lvol store request pointer\n");
		_vbdev_lvs_examine_done(load, -ENOMEM);
		return;
	}

	rc = spdk_bdev_create_bs_dev_ext(bdev->name, vbdev_lvs_base_bdev_event_cb,
					 NULL, &bs_dev);
	if (rc < 0) {
		SPDK_INFOLOG(vbdev_lvol, "Cannot create bs dev on %s\n", bdev->name);
		free(req);
		_vbdev_lvs_examine_done(load, rc);
		return;
	}

	req->base_bdev = bdev;
	req->cb_arg = load;

	/* Until _vbdev_lvs_examine_cb(), which every load calls. */
	g_lvs_inflight++;
	action(bs_dev, _vbdev_lvs_examine_cb, req);
}

static void
vbdev_lvs_examine_done(void *cb_arg, struct spdk_lvol_store *lvs, int lvols_found,
		       int lvols_opened, int lvserrno)
{
	spdk_bdev_module_examine_done(&g_lvol_if);
}

static void
vbdev_lvs_load(struct spdk_bs_dev *bs_dev, spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg)
{
	struct spdk_lvs_opts lvs_opts;

	spdk_lvs_opts_init(&lvs_opts);
	lvs_opts.esnap_bs_dev_create = vbdev_lvol_esnap_dev_create;
	lvs_opts.zero_on_alloc = g_vbdev_lvol_opts.zero_on_allocate;
	spdk_lvs_load_ext(bs_dev, &lvs_opts, cb_fn, cb_arg);
}

static void
vbdev_lvs_examine_disk(struct spdk_bdev *bdev)
{
	if (spdk_bdev_get_md_size(bdev) != 0) {
		SPDK_INFOLOG(vbdev_lvol, "Cannot create bs dev on %s\n which is formatted with metadata",
			     bdev->name);
		spdk_bdev_module_examine_done(&g_lvol_if);
		return;
	}

	/*
	 * Two loads of one store would both write to it (recovery, unfinished snapshots) before
	 * either claims its base; a load during a create would read a store being written. (A
	 * create that waits for a load has not started: it waits for this load too.)
	 */
	if (vbdev_lvs_base_busy(bdev)) {
		SPDK_INFOLOG(vbdev_lvol, "bdev %s: an lvstore load or create is in progress "
			     "already\n", bdev->name);
		spdk_bdev_module_examine_done(&g_lvol_if);
		return;
	}

	_vbdev_lvs_examine(bdev, vbdev_lvs_load, vbdev_lvs_examine_done, NULL);
}

/* vbdev_lvs_load() with force_recover */
static void
vbdev_lvs_load_recover(struct spdk_bs_dev *bs_dev, spdk_lvs_op_with_handle_complete cb_fn,
		       void *cb_arg)
{
	struct spdk_lvs_opts lvs_opts;

	spdk_lvs_opts_init(&lvs_opts);
	lvs_opts.esnap_bs_dev_create = vbdev_lvol_esnap_dev_create;
	lvs_opts.zero_on_alloc = g_vbdev_lvol_opts.zero_on_allocate;
	lvs_opts.force_recover = true;
	spdk_lvs_load_ext(bs_dev, &lvs_opts, cb_fn, cb_arg);
}

int
vbdev_lvs_load_bdev(const char *base_bdev_name, bool force_recover, vbdev_lvs_load_cb cb_fn,
		    void *cb_arg)
{
	struct spdk_bdev_opts bdev_opts = {};
	struct lvol_store_bdev *lvs_bdev;
	struct spdk_bdev *bdev;

	if (base_bdev_name == NULL || cb_fn == NULL) {
		return -EINVAL;
	}

	/*
	 * With auto examine on, examine loads every store as its base appears, and an explicit
	 * load would race with it.
	 */
	spdk_bdev_get_opts(&bdev_opts, sizeof(bdev_opts));
	if (bdev_opts.bdev_auto_examine) {
		SPDK_ERRLOG("%s\n", VBDEV_LVS_LOAD_AUTO_EXAMINE_MSG);
		return -EPERM;
	}

	bdev = spdk_bdev_get_by_name(base_bdev_name);
	if (bdev == NULL) {
		SPDK_ERRLOG("bdev %s not found\n", base_bdev_name);
		return -ENODEV;
	}

	if (spdk_bdev_get_md_size(bdev) != 0) {
		SPDK_ERRLOG("bdev %s is formatted with metadata: it cannot hold an lvol store\n",
			    base_bdev_name);
		return -EINVAL;
	}

	/* Stores being removed too: the base is still theirs. */
	TAILQ_FOREACH(lvs_bdev, &g_spdk_lvol_pairs, lvol_stores) {
		if (lvs_bdev->bdev != bdev) {
			continue;
		}
		/* lib/lvol may have freed the lvs of a store being removed already. */
		if (lvs_bdev->removal_in_progress) {
			SPDK_ERRLOG("bdev %s holds an lvol store being removed\n", base_bdev_name);
		} else {
			SPDK_ERRLOG("bdev %s holds lvol store %s already\n", base_bdev_name,
				    lvs_bdev->lvs->name);
		}
		return -EEXIST;
	}

	/*
	 * A load would race with the other load (one that has not listed a store: the loop above
	 * found the others), or read a store being created. (A create that waits for a load has
	 * not started: it waits for this load too.)
	 */
	if (vbdev_lvs_base_busy(bdev)) {
		SPDK_ERRLOG("bdev %s: an lvol store load or create is in progress already\n",
			    base_bdev_name);
		return -EBUSY;
	}

	/*
	 * Not examine: the examine counter of the module was not raised for this load, so it must
	 * never call spdk_bdev_module_examine_done().
	 */
	_vbdev_lvs_examine(bdev, force_recover ? vbdev_lvs_load_recover : vbdev_lvs_load, cb_fn,
			   cb_arg);

	return 0;
}

struct spdk_lvol *
vbdev_lvol_get_from_bdev(struct spdk_bdev *bdev)
{
	if (!bdev || bdev->module != &g_lvol_if) {
		return NULL;
	}

	if (bdev->ctxt == NULL) {
		SPDK_ERRLOG("No lvol ctx assigned to bdev %s\n", bdev->name);
		return NULL;
	}

	return (struct spdk_lvol *)bdev->ctxt;
}

/* Begin degraded blobstore device */

/*
 * When an external snapshot is missing, an instance of bs_dev_degraded is used as the blob's
 * back_bs_dev. No bdev is registered, so there should be no IO nor requests for channels. The main
 * purposes of this device are to prevent blobstore from hitting fatal runtime errors and to
 * indicate that the blob is degraded via the is_degraded() callback.
 */

static void
bs_dev_degraded_read(struct spdk_bs_dev *dev, struct spdk_io_channel *channel, void *payload,
		     uint64_t lba, uint32_t lba_count, struct spdk_bs_dev_cb_args *cb_args)
{
	assert(false);
	cb_args->cb_fn(cb_args->channel, cb_args->cb_arg, -EIO);
}

static void
bs_dev_degraded_readv(struct spdk_bs_dev *dev, struct spdk_io_channel *channel,
		      struct iovec *iov, int iovcnt, uint64_t lba, uint32_t lba_count,
		      struct spdk_bs_dev_cb_args *cb_args)
{
	assert(false);
	cb_args->cb_fn(cb_args->channel, cb_args->cb_arg, -EIO);
}

static void
bs_dev_degraded_readv_ext(struct spdk_bs_dev *dev, struct spdk_io_channel *channel,
			  struct iovec *iov, int iovcnt, uint64_t lba, uint32_t lba_count,
			  struct spdk_bs_dev_cb_args *cb_args,
			  struct spdk_blob_ext_io_opts *io_opts)
{
	assert(false);
	cb_args->cb_fn(cb_args->channel, cb_args->cb_arg, -EIO);
}

static bool
bs_dev_degraded_is_zeroes(struct spdk_bs_dev *dev, uint64_t lba, uint64_t lba_count)
{
	assert(false);
	return false;
}

static bool
bs_dev_degraded_is_range_valid(struct spdk_bs_dev *dev, uint64_t lba, uint64_t lba_count)
{
	assert(false);
	return false;
}

static struct spdk_io_channel *
bs_dev_degraded_create_channel(struct spdk_bs_dev *bs_dev)
{
	assert(false);
	return NULL;
}

static void
bs_dev_degraded_destroy_channel(struct spdk_bs_dev *bs_dev, struct spdk_io_channel *channel)
{
	assert(false);
}

static void
bs_dev_degraded_destroy(struct spdk_bs_dev *bs_dev)
{
}

static bool
bs_dev_degraded_is_degraded(struct spdk_bs_dev *bs_dev)
{
	return true;
}

static struct spdk_bs_dev bs_dev_degraded = {
	.create_channel = bs_dev_degraded_create_channel,
	.destroy_channel = bs_dev_degraded_destroy_channel,
	.destroy = bs_dev_degraded_destroy,
	.read = bs_dev_degraded_read,
	.readv = bs_dev_degraded_readv,
	.readv_ext = bs_dev_degraded_readv_ext,
	.is_zeroes = bs_dev_degraded_is_zeroes,
	.is_range_valid = bs_dev_degraded_is_range_valid,
	.is_degraded = bs_dev_degraded_is_degraded,
	/* Make the device as large as possible without risk of uint64 overflow. */
	.blockcnt = UINT64_MAX / 512,
	/* Prevent divide by zero errors calculating LBAs that will never be read. */
	.blocklen = 512,
};

/* End degraded blobstore device */

/* Begin external snapshot support */

static void
vbdev_lvol_esnap_bdev_event_cb(enum spdk_bdev_event_type type, struct spdk_bdev *bdev,
			       void *event_ctx)
{
	SPDK_NOTICELOG("bdev name (%s) received unsupported event type %d\n",
		       spdk_bdev_get_name(bdev), type);
}

int
vbdev_lvol_esnap_dev_create(void *bs_ctx, void *blob_ctx, struct spdk_blob *blob,
			    const void *esnap_id, uint32_t id_len,
			    struct spdk_bs_dev **_bs_dev)
{
	struct spdk_lvol_store	*lvs = bs_ctx;
	struct spdk_lvol	*lvol = blob_ctx;
	struct spdk_bs_dev	*bs_dev = NULL;
	struct spdk_uuid	uuid;
	int			rc;
	char			uuid_str[SPDK_UUID_STRING_LEN] = { 0 };

	if (esnap_id == NULL) {
		SPDK_ERRLOG("lvol %s: NULL esnap ID\n", lvol->unique_id);
		return -EINVAL;
	}

	/* Guard against arbitrary names and unterminated UUID strings */
	if (id_len != SPDK_UUID_STRING_LEN) {
		SPDK_ERRLOG("lvol %s: Invalid esnap ID length (%u)\n", lvol->unique_id, id_len);
		return -EINVAL;
	}

	if (spdk_uuid_parse(&uuid, esnap_id)) {
		SPDK_ERRLOG("lvol %s: Invalid esnap ID: not a UUID\n", lvol->unique_id);
		return -EINVAL;
	}

	/* Format the UUID the same as it is in the bdev names tree. */
	spdk_uuid_fmt_lower(uuid_str, sizeof(uuid_str), &uuid);
	if (strcmp(uuid_str, esnap_id) != 0) {
		SPDK_WARNLOG("lvol %s: esnap_id '%*s' does not match parsed uuid '%s'\n",
			     lvol->unique_id, SPDK_UUID_STRING_LEN, (const char *)esnap_id,
			     uuid_str);
		assert(false);
	}

	rc = spdk_bdev_create_bs_dev(uuid_str, false, NULL, 0,
				     vbdev_lvol_esnap_bdev_event_cb, NULL, &bs_dev);
	if (rc != 0) {
		goto fail;
	}

	rc = spdk_bs_bdev_claim(bs_dev, &g_lvol_if);
	if (rc != 0) {
		SPDK_ERRLOG("lvol %s: unable to claim esnap bdev '%s': %d\n", lvol->unique_id,
			    uuid_str, rc);
		bs_dev->destroy(bs_dev);
		goto fail;
	}

	*_bs_dev = bs_dev;
	return 0;

fail:
	/* Unable to open or claim the bdev. This lvol is degraded. */
	bs_dev = &bs_dev_degraded;
	SPDK_NOTICELOG("lvol %s: bdev %s not available: lvol is degraded\n", lvol->unique_id,
		       uuid_str);

	/*
	 * Be sure not to call spdk_lvs_missing_add() on an lvol that is already degraded. This can
	 * lead to a cycle in the degraded_lvols tailq.
	 */
	if (lvol->degraded_set == NULL) {
		rc = spdk_lvs_esnap_missing_add(lvs, lvol, uuid_str, sizeof(uuid_str));
		if (rc != 0) {
			SPDK_NOTICELOG("lvol %s: unable to register missing esnap device %s: "
				       "it will not be hotplugged if added later\n",
				       lvol->unique_id, uuid_str);
		}
	}

	*_bs_dev = bs_dev;
	return 0;
}

/* End external snapshot support */

static void
_vbdev_lvol_shallow_copy_base_bdev_event_cb(enum spdk_bdev_event_type type, struct spdk_bdev *bdev,
		void *event_ctx)
{
}

static void
_vbdev_lvol_shallow_copy_cb(void *cb_arg, int lvolerrno)
{
	struct spdk_lvol_copy_req *req = cb_arg;
	struct spdk_lvol *lvol = req->lvol;

	if (lvolerrno != 0) {
		SPDK_ERRLOG("Could not make a shallow copy of lvol %s due to error: %d\n",
			    lvol->name, lvolerrno);
	}

	req->ext_dev->destroy(req->ext_dev);
	req->cb_fn(req->cb_arg, lvolerrno);
	free(req);
}

int
vbdev_lvol_shallow_copy(struct spdk_lvol *lvol, const char *bdev_name,
			spdk_blob_shallow_copy_status status_cb_fn, void *status_cb_arg,
			spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct spdk_bs_dev *ext_dev;
	struct spdk_lvol_copy_req *req;
	int rc;

	if (lvol == NULL) {
		SPDK_ERRLOG("lvol must not be NULL\n");
		return -EINVAL;
	}

	if (bdev_name == NULL) {
		SPDK_ERRLOG("lvol %s, bdev name must not be NULL\n", lvol->name);
		return -EINVAL;
	}

	assert(lvol->bdev != NULL);

	req = calloc(1, sizeof(*req));
	if (req == NULL) {
		SPDK_ERRLOG("lvol %s, cannot alloc memory for lvol copy request\n", lvol->name);
		return -ENOMEM;
	}

	rc = spdk_bdev_create_bs_dev_ext(bdev_name, _vbdev_lvol_shallow_copy_base_bdev_event_cb,
					 NULL, &ext_dev);
	if (rc < 0) {
		SPDK_ERRLOG("lvol %s, cannot create blobstore block device from bdev %s\n", lvol->name, bdev_name);
		free(req);
		return rc;
	}

	rc = spdk_bs_bdev_claim(ext_dev, &g_lvol_if);
	if (rc != 0) {
		SPDK_ERRLOG("lvol %s, unable to claim bdev %s, error %d\n", lvol->name, bdev_name, rc);
		ext_dev->destroy(ext_dev);
		free(req);
		return rc;
	}

	req->cb_fn = cb_fn;
	req->cb_arg = cb_arg;
	req->lvol = lvol;
	req->ext_dev = ext_dev;

	rc = spdk_lvol_shallow_copy(lvol, ext_dev, status_cb_fn, status_cb_arg, _vbdev_lvol_shallow_copy_cb,
				    req);

	if (rc < 0) {
		ext_dev->destroy(ext_dev);
		free(req);
	}

	return rc;
}

void
vbdev_lvol_set_external_parent(struct spdk_lvol *lvol, const char *esnap_name,
			       spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	struct spdk_bdev_desc *desc;
	struct spdk_bdev *bdev;
	char bdev_uuid[SPDK_UUID_STRING_LEN];
	int rc;

	rc = spdk_bdev_open_ext(esnap_name, false, ignore_bdev_event_cb, NULL, &desc);
	if (rc != 0) {
		SPDK_ERRLOG("bdev '%s' could not be opened: error %d\n", esnap_name, rc);
		cb_fn(cb_arg, -ENODEV);
		return;
	}
	bdev = spdk_bdev_desc_get_bdev(desc);

	rc = spdk_uuid_fmt_lower(bdev_uuid, sizeof(bdev_uuid), spdk_bdev_get_uuid(bdev));
	if (rc != 0) {
		spdk_bdev_close(desc);
		SPDK_ERRLOG("bdev %s: unable to parse UUID\n", esnap_name);
		assert(false);
		cb_fn(cb_arg, -ENODEV);
		return;
	}

	/*
	 * If lvol store is not loaded from disk, and so vbdev_lvs_load is not called, these
	 * assignments are necessary to let vbdev_lvol_esnap_dev_create be called.
	 */
	lvol->lvol_store->load_esnaps = true;
	lvol->lvol_store->esnap_bs_dev_create = vbdev_lvol_esnap_dev_create;

	spdk_lvol_set_external_parent(lvol, bdev_uuid, sizeof(bdev_uuid), cb_fn, cb_arg);

	spdk_bdev_close(desc);
}

int
vbdev_lvol_cluster_ranges_check(const struct spdk_bit_array *clusters, uint64_t start_cluster,
				uint32_t max_ranges)
{
	if (start_cluster > spdk_bit_array_capacity(clusters) || max_ranges == 0 ||
	    max_ranges > VBDEV_LVOL_CLUSTER_RANGES_MAX) {
		return -EINVAL;
	}

	return 0;
}

int
vbdev_lvol_foreach_cluster_range(const struct spdk_bit_array *clusters, uint64_t start_cluster,
				 uint32_t max_ranges, vbdev_lvol_cluster_range_fn fn, void *ctx,
				 uint64_t *next_cluster, bool *more)
{
	uint32_t capacity = spdk_bit_array_capacity(clusters);
	uint32_t pos, first, end, n;
	int rc;

	rc = vbdev_lvol_cluster_ranges_check(clusters, start_cluster, max_ranges);
	if (rc != 0) {
		return rc;
	}

	/* The find functions return UINT32_MAX when there is no such bit, also from the capacity on */
	pos = (uint32_t)start_cluster;
	for (n = 0; n < max_ranges; n++) {
		first = spdk_bit_array_find_first_set(clusters, pos);
		if (first == UINT32_MAX) {
			*next_cluster = capacity;
			*more = false;
			return 0;
		}
		end = spdk_bit_array_find_first_clear(clusters, first);
		if (end == UINT32_MAX) {
			end = capacity;
		}
		rc = fn(ctx, first, end - first);
		if (rc != 0) {
			return rc;
		}
		pos = end;
	}

	/* The page is full: no empty last page if nothing is left */
	*more = spdk_bit_array_find_first_set(clusters, pos) != UINT32_MAX;
	*next_cluster = *more ? pos : capacity;

	return 0;
}

int
vbdev_lvol_get_allocated_clusters(struct spdk_lvol *lvol, struct spdk_bit_array **clusters,
				  const void **esnap_id, size_t *esnap_id_len)
{
	/* lib/lvol sets lvol->blob when it opens the lvol, and clears it once the close is done */
	if (lvol->ref_count == 0 || lvol->blob == NULL ||
	    vbdev_get_lvs_bdev_by_lvs(lvol->lvol_store) == NULL) {
		return -ENODEV;
	}
	if (lvol->action_in_progress) {
		return -EBUSY;
	}

	return spdk_blob_get_allocated_clusters(lvol->blob, clusters, esnap_id, esnap_id_len);
}

void
vbdev_lvol_hydrate_range(struct spdk_lvol *lvol, uint64_t start_cluster, uint64_t num_clusters,
			 spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	/* A removal of the store is refused during a hydrate, and no hydrate starts during one */
	if (vbdev_get_lvs_bdev_by_lvs(lvol->lvol_store) == NULL) {
		cb_fn(cb_arg, -ENODEV);
		return;
	}

	spdk_lvol_hydrate_range(lvol, start_cluster, num_clusters, cb_fn, cb_arg);
}

int
vbdev_lvol_count_unallocated_clusters(struct spdk_lvol *lvol, uint64_t start_cluster,
				      uint64_t num_clusters, uint64_t *count)
{
	struct spdk_blob *blob = lvol->blob;
	struct spdk_blob_store *bs = lvol->lvol_store->blobstore;
	uint64_t io_units_per_cluster, pos, end, unallocated, allocated;

	/* lib/lvol clears lvol->blob once a close is done */
	if (blob == NULL) {
		return -ENODEV;
	}
	if (start_cluster > spdk_blob_get_num_clusters(blob) ||
	    num_clusters > spdk_blob_get_num_clusters(blob) - start_cluster) {
		return -EINVAL;
	}

	/*
	 * The two lookups go cluster by cluster: from a cluster's first io unit, each returns the
	 * first io unit of a cluster.
	 */
	io_units_per_cluster = spdk_bs_get_cluster_size(bs) / spdk_bs_get_io_unit_size(bs);
	pos = start_cluster * io_units_per_cluster;
	end = (start_cluster + num_clusters) * io_units_per_cluster;
	*count = 0;
	while (pos < end) {
		unallocated = spdk_blob_get_next_unallocated_io_unit(blob, pos);
		if (unallocated >= end) {
			break;
		}
		allocated = spdk_blob_get_next_allocated_io_unit(blob, unallocated);
		if (allocated > end) {
			allocated = end;
		}
		*count += (allocated - unallocated) / io_units_per_cluster;
		pos = allocated;
	}

	return 0;
}

/* Whether parent names the external snapshot id esnap_id (a string; its NUL may be counted) */
static bool
vbdev_lvol_esnap_id_is(const void *esnap_id, size_t esnap_id_len, const char *parent)
{
	size_t len = strnlen(esnap_id, esnap_id_len);

	return strlen(parent) == len && strncasecmp(esnap_id, parent, len) == 0;
}

void
vbdev_lvol_detach_external_parent(struct spdk_lvol *lvol, const char *parent,
				  spdk_lvol_op_complete cb_fn, void *cb_arg)
{
	const void *esnap_id;
	size_t esnap_id_len;
	int rc;

	if (vbdev_get_lvs_bdev_by_lvs(lvol->lvol_store) == NULL) {
		cb_fn(cb_arg, -ENODEV);
		return;
	}

	/*
	 * The guard is compared only on an open esnap clone that is not degraded: lib/lvol refuses
	 * the others with -ENODEV, and the blobstore refuses a clone of a snapshot or a thick lvol
	 * with -EINVAL. A thin lvol without a parent has no id left to compare: the blobstore
	 * accepts it as detached already (a retry whose first answer was lost), whatever parent is.
	 */
	if (parent != NULL && !spdk_lvol_is_degraded(lvol) && spdk_blob_is_esnap_clone(lvol->blob)) {
		rc = spdk_blob_get_esnap_id(lvol->blob, &esnap_id, &esnap_id_len);
		if (rc != 0) {
			cb_fn(cb_arg, rc);
			return;
		}
		if (!vbdev_lvol_esnap_id_is(esnap_id, esnap_id_len, parent)) {
			SPDK_ERRLOG("lvol %s: its external snapshot is %.*s, not %s: not detached\n",
				    lvol->unique_id, (int)strnlen(esnap_id, esnap_id_len),
				    (const char *)esnap_id, parent);
			cb_fn(cb_arg, -EINVAL);
			return;
		}
	}

	spdk_lvol_detach_external_parent(lvol, cb_fn, cb_arg);
}

SPDK_LOG_REGISTER_COMPONENT(vbdev_lvol)
