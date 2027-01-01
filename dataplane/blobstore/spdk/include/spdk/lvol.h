/*   SPDX-License-Identifier: BSD-3-Clause
 *   Copyright (C) 2017 Intel Corporation.
 *   All rights reserved.
 *   Copyright (c) 2022-2023 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 */

/** \file
 * Logical Volume Interface
 */

#ifndef SPDK_LVOL_H
#define SPDK_LVOL_H

#include "spdk/stdinc.h"
#include "spdk/blob.h"
#include "spdk/uuid.h"

#ifdef __cplusplus
extern "C" {
#endif

struct spdk_bs_dev;
struct spdk_lvol_store;
struct spdk_lvol;

enum lvol_clear_method {
	LVOL_CLEAR_WITH_DEFAULT = BLOB_CLEAR_WITH_DEFAULT,
	LVOL_CLEAR_WITH_NONE = BLOB_CLEAR_WITH_NONE,
	LVOL_CLEAR_WITH_UNMAP = BLOB_CLEAR_WITH_UNMAP,
	LVOL_CLEAR_WITH_WRITE_ZEROES = BLOB_CLEAR_WITH_WRITE_ZEROES,
};

enum lvs_clear_method {
	LVS_CLEAR_WITH_UNMAP = BS_CLEAR_WITH_UNMAP,
	LVS_CLEAR_WITH_WRITE_ZEROES = BS_CLEAR_WITH_WRITE_ZEROES,
	LVS_CLEAR_WITH_NONE = BS_CLEAR_WITH_NONE,
};

/* Must include null terminator. */
#define SPDK_LVS_NAME_MAX	64
#define SPDK_LVOL_NAME_MAX	64

/**
 * Parameters for lvolstore initialization.
 */
struct spdk_lvs_opts {
	/** Size of cluster in bytes. Must be multiple of 4KiB page size. */
	uint32_t		cluster_sz;

	/** Clear method */
	enum lvs_clear_method	clear_method;

	/** Name of the lvolstore */
	char			name[SPDK_LVS_NAME_MAX];

	/**
	 * num_md_pages_per_cluster_ratio = 100 means 1 page per cluster. spdk_lvs_init() gives
	 * the blobstore ratio * clusters / 100 metadata pages, computed in 64 bits, and fails with
	 * -EINVAL if the device has more than UINT32_MAX clusters or that count is UINT32_MAX or
	 * more. Not used when md_size is set.
	 */
	uint32_t		num_md_pages_per_cluster_ratio;

	/**
	 * The size of spdk_lvol_opts according to the caller of this library is used for ABI
	 * compatibility. The library uses this field to know how many fields in this
	 * structure are valid. And the library will populate any remaining fields with default
	 * values. After that, new added fields should be put in the end of the struct.
	 */
	uint32_t		opts_size;

	/**
	 * A function to be called to load external snapshots. If this is NULL while the lvolstore
	 * is being loaded, the lvolstore will not support external snapshots.
	 */
	spdk_bs_esnap_dev_create esnap_bs_dev_create;

	/** Metadata page size */
	uint32_t                md_page_size;

	/**
	 * Zero a newly allocated cluster of a thin lvol before it is mapped, when no data is
	 * copied into it from a snapshot; a Write Zeroes to never-written space of a thin lvol
	 * then completes without allocating (spdk_bs_opts.zero_on_alloc). Thick lvols are not
	 * zeroed. Applies to spdk_lvs_init() and spdk_lvs_load_ext(); it is not stored on disk,
	 * so every load must pass it again. Default: false.
	 */
	bool			zero_on_alloc;

	/**
	 * Used by spdk_lvs_init() only: the size in bytes the lvolstore must be able to grow to
	 * (spdk_lvs_grow_live()), rounded up to whole clusters
	 * (spdk_bs_opts.max_growable_clusters). The room for the used-cluster mask is otherwise
	 * sized for the larger of the metadata pages (num_md_pages_per_cluster_ratio) and the size
	 * at creation; a smaller value changes nothing. Metadata pages for lvols are not added:
	 * they still follow num_md_pages_per_cluster_ratio and the size at creation.
	 * spdk_lvs_init() fails with -EINVAL if the size is more than UINT32_MAX clusters; its
	 * callback gets -ENOMEM if the metadata area no longer fits on the device, or, with
	 * md_size set, -EINVAL if the room leaves no metadata page in md_size. The room is part of
	 * the existing on-disk layout, so loads keep it without being told. Default: 0.
	 */
	uint64_t		max_growable_size;

	/**
	 * Used by spdk_lvs_load_ext() only: recover the blobstore, that is rebuild its used masks
	 * by scanning every metadata page, even if its super block says it was unloaded cleanly
	 * (spdk_bs_opts.force_recover). Default: false.
	 */
	bool			force_recover;

	/**
	 * Used by spdk_lvs_init() only: the size in bytes of the metadata region at the start of
	 * the device (spdk_bs_opts.md_size; not per-block metadata). Data clusters start at byte
	 * md_size, and the blobstore takes as many metadata pages as fit in the region with its
	 * masks (including the room for max_growable_size). 0 sizes the metadata by
	 * num_md_pages_per_cluster_ratio, which is not used otherwise. spdk_lvs_init() fails with
	 * -EINVAL, before it creates anything, if md_size is not a whole number of clusters or is
	 * more than the device's clusters; its callback gets -EINVAL if md_size cannot hold the
	 * masks and one metadata page. Nothing new is stored on disk: loads find the same region
	 * without being told, and spdk_bs_get_md_size() reports it. Default: 0.
	 */
	uint64_t		md_size;
} __attribute__((packed));
SPDK_STATIC_ASSERT(sizeof(struct spdk_lvs_opts) == 110, "Incorrect size");

/**
 * Initialize an spdk_lvs_opts structure to the defaults.
 *
 * \param opts Pointer to the spdk_lvs_opts structure to initialize.
 */
void spdk_lvs_opts_init(struct spdk_lvs_opts *opts);

/**
 * Callback definition for lvolstore operations, including handle to lvs.
 *
 * \param cb_arg Custom arguments
 * \param lvol_store Handle to lvol_store or NULL when lvserrno is set
 * \param lvserrno Error
 */
typedef void (*spdk_lvs_op_with_handle_complete)(void *cb_arg, struct spdk_lvol_store *lvol_store,
		int lvserrno);

/**
 * Callback definition for lvolstore operations without handle.
 *
 * \param cb_arg Custom arguments
 * \param lvserrno Error
 */
typedef void (*spdk_lvs_op_complete)(void *cb_arg, int lvserrno);


/**
 * Callback definition for lvol operations with handle to lvol.
 *
 * \param cb_arg Custom arguments
 * \param lvol Handle to lvol or NULL when lvserrno is set
 * \param lvolerrno Error
 */
typedef void (*spdk_lvol_op_with_handle_complete)(void *cb_arg, struct spdk_lvol *lvol,
		int lvolerrno);

/**
 * Callback definition for lvol operations without handle to lvol.
 *
 * \param cb_arg Custom arguments
 * \param lvolerrno Error
 */
typedef void (*spdk_lvol_op_complete)(void *cb_arg, int lvolerrno);

/**
 * Callback definition for spdk_lvol_iter_clones.
 *
 * \param lvol An iterated lvol.
 * \param cb_arg Opaque context passed to spdk_lvol_iter_clone().
 * \return 0 to continue iterating, any other value to stop iterating.
 */
typedef int (*spdk_lvol_iter_cb)(void *cb_arg, struct spdk_lvol *lvol);

/**
 * Initialize lvolstore on given bs_bdev.
 *
 * \param bs_dev This is created on the given bdev by using spdk_bdev_create_bs_dev()
 * beforehand.
 * \param o Options for lvolstore.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 *
 * \return 0 on success, negative errno on failure.
 */
int spdk_lvs_init(struct spdk_bs_dev *bs_dev, struct spdk_lvs_opts *o,
		  spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg);

/**
 * Rename the given lvolstore.
 *
 * \param lvs Pointer to lvolstore.
 * \param new_name New name of lvs.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 */
void spdk_lvs_rename(struct spdk_lvol_store *lvs, const char *new_name,
		     spdk_lvs_op_complete cb_fn, void *cb_arg);

/**
 * Unload lvolstore.
 *
 * All lvols have to be closed beforehand, when doing unload.
 *
 * cb_fn is called exactly once, on every exit (possibly before this function returns), with:
 * - 0: the lvolstore is unloaded and its base device released (the blobstore's device is
 *   destroyed: for a bdev, its descriptor is closed and its claim released). The clean state
 *   (used masks, clean flag) was written, or the store was abandoned on request
 *   (spdk_lvs_set_abandoned()) and nothing was written.
 * - -EIO: unloaded and released, but the clean state was not written: the base device failed,
 *   or the blobstore unload failed in another way, and the blobstore was then abandoned and
 *   unloaded without writing anything. The next load recovers the store.
 * - -EBUSY or -ENOMEM: refused before the store was touched (an lvol is open or has an
 *   operation in progress, or no memory). The lvolstore is still loaded and the handle valid:
 *   retry later.
 * - -ENODEV: lvol_store is NULL. Only then may cb_fn be NULL.
 *
 * Once the unload has started (return value 0), the lvolstore handle and its lvols are invalid,
 * even before cb_fn runs. While a blobstore operation still holds a blob open (the blobstore
 * unload answers -EBUSY, for example during a snapshot), the blobstore unload is retried every
 * 10 ms until it goes through; cb_fn runs after that. Nothing bounds that wait: cb_fn waits
 * for as long as a blob of the store stays open (for example behind an operation on a base
 * device that hangs). The one exception to "exactly once": if such a retry cannot be scheduled
 * (no memory for its poller), the error is logged, the blobstore stays loaded, and cb_fn is
 * never called.
 *
 * \param lvol_store Handle to lvolstore.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 *
 * \return 0 if the unload started, or the negative errno that cb_fn got (-ENODEV, -EBUSY,
 * -ENOMEM). The return value is kept for compatibility: rely on cb_fn.
 */
int spdk_lvs_unload(struct spdk_lvol_store *lvol_store,
		    spdk_lvs_op_complete cb_fn, void *cb_arg);

/**
 * Abandon the lvolstore: its blobstore writes nothing more to the base device
 * (spdk_bs_set_abandoned()).
 *
 * Closing an lvol then writes no metadata, every write to an lvol of the store fails with
 * -EIO, and spdk_lvs_unload() writes neither the used masks nor the clean flag: a store that
 * is dirty on the device is recovered by its next load. There is no way back: an abandoned
 * lvolstore is meant to be unloaded. For a store that this process must stop writing to, for
 * example because another process took it over.
 *
 * A load (spdk_lvs_load(), spdk_lvs_load_ext(), spdk_lvs_grow()) that fails after the
 * blobstore loaded abandons it before unloading it, so a failed load writes nothing that
 * says the store was shut down cleanly.
 *
 * Call it on the thread that loaded or created the lvolstore.
 *
 * \param lvs Handle to lvolstore.
 */
void spdk_lvs_set_abandoned(struct spdk_lvol_store *lvs);

/**
 * Destroy lvolstore.
 *
 * All lvols have to be closed beforehand, when doing destroy.
 *
 * cb_fn is called exactly once, on every exit (possibly before this function returns), with:
 * - 0: the lvolstore is destroyed (its blobstore's super block is zeroed) and its base device
 *   released.
 * - -EIO: the lvolstore is gone and its base device released, but the destroy on the device
 *   failed: the blobstore could not be destroyed (the base device failed, for example), so it
 *   was abandoned and unloaded without writing anything. The store may still be found on the
 *   device by a later load.
 * - -EBUSY or -ENOMEM: refused before the store was touched (an lvol is open or has an
 *   operation in progress, or no memory). The lvolstore is still loaded and the handle valid.
 * - -ENODEV: lvol_store is NULL. Only then may cb_fn be NULL.
 *
 * Once the destroy has started (return value 0), the lvolstore handle and its lvols are
 * invalid, even before cb_fn runs. The unload that follows a failed blobstore destroy waits
 * for open blobs, and has the same one exception to "exactly once", as spdk_lvs_unload().
 *
 * \param lvol_store Handle to lvolstore.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 *
 * \return 0 if the destroy started, or the negative errno that cb_fn got (-ENODEV, -EBUSY,
 * -ENOMEM). The return value is kept for compatibility: rely on cb_fn.
 */
int spdk_lvs_destroy(struct spdk_lvol_store *lvol_store,
		     spdk_lvs_op_complete cb_fn, void *cb_arg);

/**
 * Create lvol on given lvolstore with specified size.
 *
 * \param lvs Handle to lvolstore.
 * \param name Name of lvol.
 * \param sz size of lvol in bytes.
 * \param thin_provisioned Enables thin provisioning.
 * \param clear_method Changes default data clusters clear method
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 *
 * \return 0 on success, negative errno on failure.
 */
int spdk_lvol_create(struct spdk_lvol_store *lvs, const char *name, uint64_t sz,
		     bool thin_provisioned, enum lvol_clear_method clear_method,
		     spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg);
/**
 * Create snapshot of given lvol.
 *
 * \param lvol Handle to lvol.
 * \param snapshot_name Name of created snapshot.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 */
void spdk_lvol_create_snapshot(struct spdk_lvol *lvol, const char *snapshot_name,
			       spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg);

/**
 * Create clone of given snapshot.
 *
 * \param lvol Handle to lvol snapshot.
 * \param clone_name Name of created clone.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 */
void spdk_lvol_create_clone(struct spdk_lvol *lvol, const char *clone_name,
			    spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg);

/**
 * Create clone of given non-lvol device.
 *
 * The bdev that is being cloned is commonly called an external snapshot or esnap. The clone is
 * commonly called an esnap clone.
 *
 * \param esnap_id The identifier that will be passed to the spdk_bs_esnap_dev_create callback.
 * \param id_len The length of esnap_id, in bytes.
 * \param size_bytes The size of the external snapshot device, in bytes. This must be an integer
 * multiple of the lvolstore's cluster size. See \c cluster_sz in \struct spdk_lvs_opts.
 * \param lvs Handle to lvolstore.
 * \param clone_name Name of created clone.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 * \return 0 if parameters pass verification checks and the esnap creation is started, in which case
 * the \c cb_fn will be used to report the completion status. If an error is encountered, a negative
 * errno will be returned and \c cb_fn will not be called.
 */
int spdk_lvol_create_esnap_clone(const void *esnap_id, uint32_t id_len, uint64_t size_bytes,
				 struct spdk_lvol_store *lvs, const char *clone_name,
				 spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg);

/**
 * Rename lvol with new_name.
 *
 * \param lvol Handle to lvol.
 * \param new_name new name for lvol.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 */
void
spdk_lvol_rename(struct spdk_lvol *lvol, const char *new_name,
		 spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * \brief Returns if it is possible to delete an lvol (i.e. lvol is not a snapshot that have at least one clone).
 * \param lvol Handle to lvol
 */
bool spdk_lvol_deletable(struct spdk_lvol *lvol);

/**
 * Close lvol and remove information about lvol from its lvolstore.
 *
 * \param lvol Handle to lvol.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 */
void spdk_lvol_destroy(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * Close lvol, but information is kept on lvolstore.
 *
 * A close that fails still closes the lvol (it is no longer open, and its blob handle is gone),
 * except when it fails with -ENOMEM: the lvol then stays open, and the close may be retried.
 * The error goes to cb_fn either way. The blobstore follows the same rule for the blob close,
 * for example when the metadata of a dirty blob cannot be written to a failing device.
 *
 * \param lvol Handle to lvol.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 */
void spdk_lvol_close(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * Iterate clones of an lvol.
 *
 * Iteration stops if cb_fn(cb_arg, clone_lvol) returns non-zero.
 *
 * \param lvol Handle to lvol.
 * \param cb_fn Function to call for each lvol that clones this lvol.
 * \param cb_arg Context to pass with cb_fn.
 * \return -ENOMEM if memory allocation failed, non-zero return from cb_fn(), or 0.
 */
int spdk_lvol_iter_immediate_clones(struct spdk_lvol *lvol, spdk_lvol_iter_cb cb_fn, void *cb_arg);

/**
 * Get the lvol that has a particular UUID.
 *
 * \param uuid The lvol's UUID.
 * \return A pointer to the requested lvol on success, else NULL.
 */
struct spdk_lvol *spdk_lvol_get_by_uuid(const struct spdk_uuid *uuid);

/**
 * Get the lvol that has the specified name in the specified lvolstore.
 *
 * \param lvs_name Name of the lvolstore.
 * \param lvol_name Name of the lvol.
 * \return A pointer to the requested lvol on success, else NULL.
 */
struct spdk_lvol *spdk_lvol_get_by_names(const char *lvs_name, const char *lvol_name);

/**
 * Get I/O channel of bdev associated with specified lvol.
 *
 * \param lvol Handle to lvol.
 *
 * \return a pointer to the I/O channel.
 */
struct spdk_io_channel *spdk_lvol_get_io_channel(struct spdk_lvol *lvol);

/**
 * Load lvolstore from the given blobstore device.
 *
 * Besides the errors of the blobstore's load (-EILSEQ for a device without a valid blobstore,
 * -ENXIO for a blobstore of another bstype), cb_fn gets -EILSEQ when the blobstore names no super
 * blob or the super blob has no uuid: a create of the lvolstore that never completed, which holds
 * no lvol. It gets -ENODEV when the super blob does not open, whatever the open's errno, or does
 * not close; -EINVAL for a uuid of the wrong length or one that does not parse, and for a name
 * that is absent or too long; -EEXIST when a loaded lvolstore has the name. A load that fails
 * after the blobstore loaded abandons the blobstore before it unloads it, so that it writes
 * nothing to the device.
 *
 * \param bs_dev Pointer to the blobstore device.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 */
void spdk_lvs_load(struct spdk_bs_dev *bs_dev, spdk_lvs_op_with_handle_complete cb_fn,
		   void *cb_arg);

/**
 * Load lvolstore from the given blobstore device with options.
 *
 * If lvs_opts is not NULL, it should be initialized with spdk_lvs_opts_init().
 *
 * \param bs_dev Pointer to the blobstore device.
 * \param lvs_opts lvolstore options.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 * blobstore.
 */
void spdk_lvs_load_ext(struct spdk_bs_dev *bs_dev, const struct spdk_lvs_opts *lvs_opts,
		       spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg);

/**
 * Grow a lvstore to fill the underlying device.
 * Cannot be used on loaded lvstore.
 *
 * \param bs_dev Pointer to the blobstore device.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 */
void spdk_lvs_grow(struct spdk_bs_dev *bs_dev, spdk_lvs_op_with_handle_complete cb_fn,
		   void *cb_arg);

/**
 * Grow a loaded lvstore to fill the underlying device.
 *
 * \param lvs Pointer to lvolstore.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 */
void spdk_lvs_grow_live(struct spdk_lvol_store *lvs, spdk_lvs_op_complete cb_fn, void *cb_arg);

/**
 * Open a lvol.
 *
 * \param lvol Handle to lvol.
 * \param cb_fn Completion callback.
 * \param cb_arg Completion callback custom arguments.
 */
void spdk_lvol_open(struct spdk_lvol *lvol, spdk_lvol_op_with_handle_complete cb_fn, void *cb_arg);

/**
 * Inflate lvol
 *
 * \param lvol Handle to lvol
 * \param cb_fn Completion callback
 * \param cb_arg Completion callback custom arguments
 */
void spdk_lvol_inflate(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * Decouple parent of lvol
 *
 * \param lvol Handle to lvol
 * \param cb_fn Completion callback
 * \param cb_arg Completion callback custom arguments
 */
void spdk_lvol_decouple_parent(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * Determine if an lvol is degraded. A degraded lvol cannot perform IO.
 *
 * \param lvol Handle to lvol
 * \return true if the lvol has no open blob or the lvol's blob is degraded, else false.
 */
bool spdk_lvol_is_degraded(const struct spdk_lvol *lvol);

/**
 * Make a shallow copy of lvol on given bs_dev.
 *
 * Lvol must be read only and lvol size must be less or equal than bs_dev size.
 *
 * \param lvol Handle to lvol
 * \param ext_dev The bs_dev to copy on. This is created on the given bdev by using
 * spdk_bdev_create_bs_dev_ext() beforehand
 * \param status_cb_fn Called repeatedly during operation with status updates
 * \param status_cb_arg Argument passed to function status_cb_fn.
 * \param cb_fn Completion callback
 * \param cb_arg Completion callback custom arguments
 *
 * \return 0 if operation starts correctly, negative errno on failure.
 */
int spdk_lvol_shallow_copy(struct spdk_lvol *lvol, struct spdk_bs_dev *ext_dev,
			   spdk_blob_shallow_copy_status status_cb_fn, void *status_cb_arg,
			   spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * Set a snapshot as the parent of a lvol
 *
 * This call set a snapshot as the parent of a lvol, making the lvol a clone of this snapshot.
 * The previous parent of the lvol, if any, can be another snapshot or an external snapshot; if
 * the lvol is not a clone, it must be thin-provisioned.
 * Lvol and parent snapshot must have the same size and must belong to the same lvol store.
 *
 * \param lvol Handle to lvol
 * \param snapshot Handle to the parent snapshot
 * \param cb_fn Completion callback
 * \param cb_arg Completion callback custom arguments
 */
void spdk_lvol_set_parent(struct spdk_lvol *lvol, struct spdk_lvol *snapshot,
			  spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * Set an external snapshot as the parent of a lvol
 *
 * This call set an external snapshot as the parent of a lvol, making the lvol a clone of this
 * external snapshot.
 * The previous parent of the lvol, if any, can be another external snapshot or a snapshot; if
 * the lvol is not a clone, it must be thin-provisioned.
 * The size of the external snapshot device must be an integer multiple of cluster size of
 * lvol's lvolstore.
 *
 * \param lvol Handle to lvol
 * \param esnap_id The identifier of the external snapshot.
 * \param esnap_id_len The length of esnap_id, in bytes.
 * \param cb_fn Completion callback
 * \param cb_arg Completion callback custom arguments
 */
void spdk_lvol_set_external_parent(struct spdk_lvol *lvol, const void *esnap_id,
				   uint32_t esnap_id_len,
				   spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * Hydrate a range of a clone's clusters: spdk_bs_blob_hydrate_range() of the lvol's blob, on an
 * I/O channel of the calling thread that the call takes and gives back.
 *
 * Every cluster of the range that the lvol does not map, and whose range in the parent does not
 * read zeroes, is allocated and filled with the parent's data; the lvol keeps its parent. For an
 * esnap clone every cluster of the range is mapped when cb_fn reports 0. Host I/O to the lvol may
 * go on meanwhile. Until cb_fn is called, the lvol cannot be destroyed and its lvol store cannot
 * be unloaded or destroyed (-EBUSY); the lvol may be closed.
 *
 * Must be called on the lvol store's thread.
 *
 * \param lvol Handle to lvol.
 * \param start_cluster The first cluster of the range.
 * \param num_clusters The number of clusters in the range, at least 1.
 * \param cb_fn Completion callback: 0; -ENODEV if there is no lvol, it is not open, or it is
 * degraded (its external snapshot missing); -EBUSY if a close, a delete, a hydrate or a detach of
 * the lvol is in progress, or another operation holds its blob's lock (snapshot, clone, resize,
 * inflate, decouple, set parent, shallow copy); or spdk_bs_blob_hydrate_range()'s errors:
 * -EINVAL (no parent, an empty range, a range past the end), -EPERM (read-only), -ENOSPC,
 * -ENOMEM, -EIO. On an error, the clusters hydrated before it stay hydrated.
 * \param cb_arg Completion callback custom arguments.
 */
void spdk_lvol_hydrate_range(struct spdk_lvol *lvol, uint64_t start_cluster, uint64_t num_clusters,
			     spdk_lvol_op_complete cb_fn, void *cb_arg);

/**
 * Detach an esnap clone from its external snapshot: spdk_bs_blob_detach_external_parent() of the
 * lvol's blob.
 *
 * The lvol becomes a thin lvol without a parent: it keeps every cluster it maps, and its other
 * clusters read zeroes. The caller guarantees that those clusters read zeroes in the external
 * snapshot (every cluster that holds data in it was hydrated first, spdk_lvol_hydrate_range()),
 * and that no read of the external snapshot through the lvol is in flight: the call does not wait
 * for such reads. The external snapshot's device, and with it the claim on its bdev, is released
 * by the blobstore before cb_fn is called. Until then, the lvol cannot be destroyed and its lvol
 * store cannot be unloaded or destroyed (-EBUSY). A thin lvol without a parent (detached already)
 * is accepted: its metadata is written and 0 reported.
 *
 * Must be called on the lvol store's thread.
 *
 * \param lvol Handle to lvol.
 * \param cb_fn Completion callback: 0; -ENODEV if there is no lvol, it is not open, or it is
 * degraded; -EBUSY if a close, a delete, a hydrate or a detach of the lvol is in progress, or
 * another operation holds its blob's lock; -EINVAL if the lvol is not an esnap clone (a clone of
 * a snapshot, or a thick lvol); -ENOMEM; -EIO if the metadata write failed (the lvol is detached
 * in memory, and a retry writes it).
 * \param cb_arg Completion callback custom arguments.
 */
void spdk_lvol_detach_external_parent(struct spdk_lvol *lvol, spdk_lvol_op_complete cb_fn,
				      void *cb_arg);

#ifdef __cplusplus
}
#endif

#endif  /* SPDK_LVOL_H */
