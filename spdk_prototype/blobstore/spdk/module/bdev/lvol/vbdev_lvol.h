/*   SPDX-License-Identifier: BSD-3-Clause
 *   Copyright (C) 2017 Intel Corporation.
 *   All rights reserved.
 *   Copyright (c) 2022-2023 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 */

#ifndef SPDK_VBDEV_LVOL_H
#define SPDK_VBDEV_LVOL_H

#include "spdk/lvol.h"
#include "spdk/bdev_module.h"
#include "spdk/blob_bdev.h"

#include "spdk_internal/lvolstore.h"

struct lvol_store_bdev {
	struct spdk_lvol_store	*lvs;
	struct spdk_bdev	*bdev;
	struct spdk_lvs_req	*req;
	/*
	 * An unload or destroy of the store is in progress: lib/lvol may free lvs at any time
	 * from then on. A refused unload or destroy clears it (the store is still loaded).
	 */
	bool			removal_in_progress;
	/* The base bdev is being removed: a refused unload is retried until the store is gone */
	bool			base_removed;
	/* The removal goes through the lvols: their closes must not unload the store under it */
	bool			closing_lvols;
	/*
	 * Pending look, during an unload, at the lvols still open: it retries the closes that
	 * failed with -ENOMEM, and notices the end of the closes and bdev unregisters that the
	 * removal did not start. Cancelled when the removal unloads the store or is refused.
	 */
	struct spdk_poller	*close_retry_poller;
	/* During a destroy, the blob id of the lvol being deleted */
	spdk_blob_id		destroy_blob_id;
	/* Pending retry of an unload refused after the base went away */
	struct spdk_poller	*unload_retry_poller;

	TAILQ_ENTRY(lvol_store_bdev)	lvol_stores;
};

struct lvol_bdev {
	struct spdk_bdev	bdev;
	struct spdk_lvol	*lvol;
	struct lvol_store_bdev	*lvs_bdev;
};

/* Options of the lvol bdev module (RPC bdev_lvol_set_options). */
struct vbdev_lvol_opts {
	/*
	 * Every lvol store the module creates or loads zeroes a new cluster of a thin lvol before
	 * mapping it, and completes a Write Zeroes to never-written space of a thin lvol without
	 * allocating (spdk_lvs_opts.zero_on_alloc). Thick lvols are not zeroed. Default: false.
	 */
	bool zero_on_allocate;
};

void vbdev_lvol_get_opts(struct vbdev_lvol_opts *opts);

/*
 * Set the module options. They apply to the lvol stores created or loaded afterwards, so that
 * all the stores of the process agree: a change is refused with -EBUSY while an lvol store
 * exists or is being created or loaded. Setting the current values always succeeds.
 */
int vbdev_lvol_set_opts(const struct vbdev_lvol_opts *opts);

int vbdev_lvs_create(const char *base_bdev_name, const char *name, uint32_t cluster_sz,
		     enum lvs_clear_method clear_method, uint32_t num_md_pages_per_cluster_ratio,
		     spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg);
/*
 * max_growable_size: the size in bytes the lvol store must be able to grow to
 * (spdk_lvs_opts.max_growable_size); 0 for the default.
 *
 * vbdev_lvs_create() and vbdev_lvs_create_ext() refuse with -EBUSY, before opening the bdev, a
 * bdev on which another create is in progress (the new store would be written over the one
 * being created). On a bdev whose store a load is still reading (examine, with auto examine on
 * also the short examine of a bdev just registered, or vbdev_lvs_load_bdev(); before the load
 * claims the bdev), the create returns 0 and waits, with nothing opened, until the load is over
 * (and any other load of the bdev that starts before the create does). It then starts as if
 * called then: cb_fn gets -EPERM if the load left a store holding the bdev, -ENODEV if the bdev
 * is being removed or is gone (even if another bdev has its name by then), and -ESHUTDOWN if
 * module fini has started; otherwise the create goes ahead, also over a store that the load read
 * but could not use, as a create called after the load would. Once the load has claimed the
 * bdev, a create fails at once, as before (the open: -EPERM).
 *
 * If the bdev is hot-removed while spdk_lvs_init() runs, the new store is unloaded instead of
 * listed, and cb_fn gets -ENODEV once the bdev is released; or, if spdk_lvs_init() itself
 * failed, its own error (lib/lvol then destroys the blobstore after calling back, so the bdev
 * may still be open, and stays open if that destroy fails).
 */
int vbdev_lvs_create_ext(const char *base_bdev_name, const char *name, uint32_t cluster_sz,
			 enum lvs_clear_method clear_method, uint32_t num_md_pages_per_cluster_ratio,
			 uint32_t md_page_size, uint64_t max_growable_size,
			 spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg);
void vbdev_lvs_destruct(struct spdk_lvol_store *lvs, spdk_lvs_op_complete cb_fn, void *cb_arg);
void vbdev_lvs_unload(struct spdk_lvol_store *lvs, spdk_lvs_op_complete cb_fn, void *cb_arg);
/*
 * Unload the lvol store: unregister its lvol bdevs, close its lvols, unload it. With abandon,
 * spdk_lvs_set_abandoned() first: from then on nothing more is written to the base, host
 * writes to its lvol bdevs fail with -EIO, and the unload writes neither the used masks nor
 * the clean flag. The store is abandoned before anything can refuse the unload, so a refused
 * unload with abandon (-EBUSY, -ENOMEM) leaves it loaded but abandoned, and the caller retries
 * until the unload goes through. A store that is not loaded, or that is already being removed
 * (a normal unload or a hot-remove in progress), gets -ENODEV and is not abandoned. A store
 * whose load is still opening its lvols gets -EBUSY (vbdev_lvs_destruct() refuses it with
 * -EBUSY too). vbdev_lvs_unload() is vbdev_lvs_unload_ext() without abandon.
 *
 * cb_fn gets the result of spdk_lvs_unload(): 0 or -EIO once the store is unloaded and its base
 * released; -EBUSY or -ENOMEM when the unload was refused and the store is still loaded (its
 * lvol bdevs may be unregistered already), listed again, and may be unloaded later. Until
 * every lvol is closed, the unload looks again every 10 ms: an lvol close that fails with
 * -ENOMEM on the way is retried, and an lvol whose close or bdev unregister was started by
 * someone else (a bdev_lvol_delete in flight) is waited for (if the look cannot be scheduled,
 * for lack of memory, the error is logged and cb_fn waits).
 *
 * vbdev_lvs_destruct() reports the same way (spdk_lvs_destroy() has the same contract; -EIO:
 * the store is gone and its base released, but it was not destroyed on the device). It also
 * refuses, and keeps the store (loaded and listed again, some of its lvols possibly deleted
 * already), while an lvol of the store has an operation in progress, such as a
 * bdev_lvol_delete in flight (-EBUSY), and when the delete of one of its lvols fails and
 * leaves the lvol in the store (that delete's error, such as -EBUSY when a bdev_lvol_delete
 * is unregistering the lvol's bdev already).
 */
void vbdev_lvs_unload_ext(struct spdk_lvol_store *lvs, bool abandon, spdk_lvs_op_complete cb_fn,
			  void *cb_arg);

/*
 * Completion of vbdev_lvs_load_bdev(): the store (NULL on error), the number of lvols lib/lvol
 * found in it, the number opened (with a bdev, or with its bdev deferred because it is a degraded
 * esnap clone), and the result.
 */
typedef void (*vbdev_lvs_load_cb)(void *cb_arg, struct spdk_lvol_store *lvs, int lvols_found,
				  int lvols_opened, int lvserrno);

#define VBDEV_LVS_LOAD_AUTO_EXAMINE_MSG \
	"bdev_lvol_load_lvstore requires auto examine to be disabled (bdev_set_options --no-auto-examine)"

/*
 * Load the lvol store on the bdev named base_bdev_name (bdev_lvol_load_lvstore), as examine
 * does, then open its lvols and register their bdevs. With force_recover, the blobstore is
 * recovered even if it was unloaded cleanly (spdk_lvs_opts.force_recover). zero_on_allocate of
 * the module options applies.
 *
 * Returns 0 if the load started: cb_fn is then called exactly once, after the load and every lvol
 * open are over. Errors that cb_fn gets include those of lib/lvol and the blobstore (-EILSEQ for
 * bad metadata found by recovery, -EEXIST for a store whose name is taken), of the base's open
 * and claim (-EPERM: claimed by another module), and -ENODEV when the base was hot-removed during
 * the load: the store is then abandoned and unloaded before cb_fn is called, except when the base
 * was removed while the lvols opened and lib/lvol refuses that unload (-EBUSY, -ENOMEM): cb_fn
 * then gets -ENODEV at once, and the abandoned store, still listed, is unloaded by the retries of
 * the hot-remove until it is gone (its base is held until then). Some failures inside
 * the blobstore call back before the base's descriptor is closed, so a retry right after one can
 * fail for a moment, typically with -EPERM (the base cannot be claimed while it is open).
 *
 * Returns a negative errno, and does not call cb_fn, if the load is refused. The checks, in order:
 * -EPERM: auto examine is on (examine loads the stores itself; VBDEV_LVS_LOAD_AUTO_EXAMINE_MSG);
 * -ENODEV: no such bdev; -EINVAL: the bdev has metadata; -EEXIST: the bdev holds a listed store
 * (loaded, still opening its lvols, or being removed); -EBUSY: a load of the bdev that has not
 * listed a store (still reading it, or unloading one it could not use), or a create of a store
 * on it, is in progress (a create waiting for a load does not count: it waits for this load too).
 */
int vbdev_lvs_load_bdev(const char *base_bdev_name, bool force_recover, vbdev_lvs_load_cb cb_fn,
			void *cb_arg);

int vbdev_lvol_create(struct spdk_lvol_store *lvs, const char *name, uint64_t sz,
		      bool thin_provisioned, enum lvol_clear_method clear_method,
		      spdk_lvol_op_with_handle_complete cb_fn,
		      void *cb_arg);

void vbdev_lvol_create_snapshot(struct spdk_lvol *lvol, const char *snapshot_name,
				spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg);

void vbdev_lvol_create_clone(struct spdk_lvol *lvol, const char *clone_name,
			     spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg);
void vbdev_lvol_create_bdev_clone(const char *esnap_uuid,
				  struct spdk_lvol_store *lvs, const char *clone_name,
				  spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg);

/**
 * \brief Change size of lvol
 * \param lvol Handle to lvol
 * \param sz Size of lvol to change
 * \param cb_fn Completion callback
 * \param cb_arg Completion callback custom arguments
 * \return error
 */
void vbdev_lvol_resize(struct spdk_lvol *lvol, uint64_t sz, spdk_lvol_op_complete cb_fn,
		       void *cb_arg);

/**
 * \brief Mark lvol as read only
 * \param lvol Handle to lvol
 * \param cb_fn Completion callback
 * \param cb_arg Completion callback custom arguments
 */
void vbdev_lvol_set_read_only(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg);

void vbdev_lvol_rename(struct spdk_lvol *lvol, const char *new_lvol_name,
		       spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * Destroy a logical volume
 *
 * Fails with -EBUSY while a close or a destroy of the lvol is in progress (a delete in flight),
 * and while the load of its store is still opening the store's lvols.
 * When its close fails other than with -ENOMEM, the lvol is closed anyway and the destroy goes
 * on (on a failing base, lib/lvol then removes the lvol even if its blob delete fails).
 *
 * \param lvol Handle to lvol
 * \param cb_fn Completion callback
 * \param cb_arg Completion callback custom arguments
 */
void vbdev_lvol_destroy(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * \brief Renames given lvolstore.
 *
 * \param lvs Pointer to lvolstore
 * \param new_name New name of lvs
 * \param cb_fn Completion callback
 * \param cb_arg Completion callback custom arguments
 */
void vbdev_lvs_rename(struct spdk_lvol_store *lvs, const char *new_lvs_name,
		      spdk_lvs_op_complete cb_fn, void *cb_arg);

/**
 * \brief Search for handle lvolstore
 * \param uuid_str UUID of lvolstore
 * \return Handle to spdk_lvol_store or NULL if not found.
 */
struct spdk_lvol_store *vbdev_get_lvol_store_by_uuid(const char *uuid_str);

/**
 * \brief Search for handle to lvolstore
 * \param name name of lvolstore
 * \return Handle to spdk_lvol_store or NULL if not found.
 */
struct spdk_lvol_store *vbdev_get_lvol_store_by_name(const char *name);

/**
 * \brief Search for handle to lvol_store_bdev
 * \param lvs handle to lvolstore
 * \return Handle to lvol_store_bdev or NULL if not found.
 */
struct lvol_store_bdev *vbdev_get_lvs_bdev_by_lvs(struct spdk_lvol_store *lvs);

struct spdk_lvol *vbdev_lvol_get_from_bdev(struct spdk_bdev *bdev);

int vbdev_lvol_esnap_dev_create(void *bs_ctx, void *blob_ctx, struct spdk_blob *blob,
				const void *esnap_id, uint32_t id_len,
				struct spdk_bs_dev **_bs_dev);

/**
 * \brief Make a shallow copy of lvol over a bdev
 *
 * \param lvol Handle to lvol
 * \param bdev_name Name of the bdev to copy on
 * \param status_cb_fn Called repeatedly during operation with status updates
 * \param status_cb_arg Argument passed to function status_cb_fn.
 * \param cb_fn Completion callback
 * \param cb_arg Completion callback custom arguments
 *
 * \return 0 if operation starts correctly, negative errno on failure.
 */
int vbdev_lvol_shallow_copy(struct spdk_lvol *lvol, const char *bdev_name,
			    spdk_blob_shallow_copy_status status_cb_fn, void *status_cb_arg,
			    spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * \brief Set an external snapshot as the parent of a lvol.
 *
 * \param lvol Handle to lvol
 * \param esnap_name Name of the bdev that acts as external snapshot
 * \param cb_fn Completion callback
 * \param cb_arg Completion callback custom arguments
 */
void vbdev_lvol_set_external_parent(struct spdk_lvol *lvol, const char *esnap_name,
				    spdk_lvol_op_complete cb_fn, void *cb_arg);

#endif /* SPDK_VBDEV_LVOL_H */
