/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_mirror internal interfaces shared by the module's source files.
 *
 *   dnv_mirror_format.c  on-disk format, start rule, saved maps (pure)
 *   dnv_mirror_io.c      bdev IO path, mirror IO channels, leg IO submit and
 *                        tracking, deadline poller, parked IO
 *   dnv_mirror_owner.c   owner-side leg failure, leg-set word, superblock
 *                        writer, barriers and epoch drains, leg resets,
 *                        REMOVE events
 *   dnv_mirror_core.c    module, owner threads, mirror registry, create /
 *                        start / forced start / stop / freeze / delete, bdev
 *                        register and destruct, leg open/close, lease check
 *                        and lease loss, status snapshot, saved maps at
 *                        start and stop
 *   dnv_mirror_lease.c   lease objects and their flag (pure: no SPDK thread
 *                        or bdev)
 *   dnv_mirror_fill.c    equalize, resync, fill (catch-up/compare/copy),
 *                        promotion, add / re-add / replace / remove, data
 *                        bitmap requests, scrub, rate limiter
 *   dnv_mirror_rpc.c     JSON-RPC decoders and handlers, status JSON
 *
 * Section references ("DESIGN 5.2") are to
 * dataplane/mirror/design/DESIGN.md. mirror/docs/ARCHITECTURE.md
 * explains the choices made where the design leaves room.
 *
 * Threads:
 *  - "app thread": SPDK's app thread; RPC handlers run there; bdev
 *    register/unregister must run there (lib/bdev/bdev.c asserts it).
 *  - "owner thread": one of the module's owner threads, fixed per mirror;
 *    runs every control step of the mirror (DESIGN 6.1). Leg descriptors are
 *    opened and closed on it, so REMOVE events arrive on it.
 *  - "channel thread": any thread with a mirror IO channel (including the
 *    owner thread, which holds one for its own leg IO).
 * Each function says which thread may call it.
 */
#ifndef DNV_MIRROR_INTERNAL_H
#define DNV_MIRROR_INTERNAL_H

#include "spdk/stdinc.h"
#include "spdk/bdev.h"
#include "spdk/bdev_module.h"
#include "spdk/thread.h"
#include "spdk/queue.h"
#include "spdk/uuid.h"
#include "spdk/log.h"
#include "spdk/env.h"

#include "dnv_mirror_format.h"
#include "dnv_bitmap.h"
#include "include/dnv_mirror.h"

#ifdef __cplusplus
extern "C" {
#endif

/* Log component, registered in dnv_mirror_core.c with
 * SPDK_LOG_REGISTER_COMPONENT(dnv_mirror). */
extern struct spdk_log_flag SPDK_LOG_dnv_mirror;

/* ------------------------------------------------------------------ */
/* Defaults (DESIGN numbers marked "default")                          */
/* ------------------------------------------------------------------ */
#define DNV_DEFAULT_OWNER_THREADS	2
#define DNV_DEFAULT_BUCKETS		1024
#define DNV_DEFAULT_DEADLINE_MS		3000
#define DNV_DEFAULT_LEASE_MS		10000
#define DNV_PARK_POLL_US		50		/* channel parked-IO poller (5.2 step 2) */
#define DNV_DEADLINE_POLL_US		100000		/* channel deadline poller (5.7) */
#define DNV_CH_RETRY_MS			1000		/* retry a missing leg channel (5.9) */
#define DNV_OWNER_POLL_US		100		/* owner housekeeping poller */
#define DNV_SB_RETRY_MS			1000		/* retry a superblock nobody can drop legs from */
#define DNV_COPY_PIECE_BYTES		(128u * 1024u)	/* copy/compare piece (8.1) */
#define DNV_SCRUB_MAX_RECORDED		1024		/* recorded mismatch regions (12) */
#define DNV_MAX_NAME			128

/* The start of every error message of dnv_mirror_start for a call that
 * submitted no superblock write (DESIGN 13): what the agent reads to know
 * that the call changed no leg. */
#define DNV_START_UNWRITTEN		"nothing written: "

/* ------------------------------------------------------------------ */
/* Enumerations                                                        */
/* ------------------------------------------------------------------ */

/* m->run_state, read by the IO path with __atomic_load_n(ACQUIRE). Host IO
 * is admitted only in RUNNING (DESIGN 5.2 step 1, 5.3 step 1). */
enum dnv_run_state {
	DNV_RUN_STARTING = 0,	/* create/start in progress, bdev not registered */
	DNV_RUN_RUNNING,
	DNV_RUN_STOPPING,	/* orderly stop in progress (10) */
	DNV_RUN_FROZEN,		/* lease lost or dnv_mirror_freeze (11.3): writes nothing */
	DNV_RUN_DELETING,	/* delete / destruct in progress: writes nothing */
	DNV_RUN_STOPPED,	/* orderly stop finished; legs closing; writes nothing
				 * (dnv_writes_forbidden, DESIGN 10 step 5) */
};

/* In-memory leg state, owner thread only (status reads a snapshot). */
enum dnv_leg_state {
	DNV_LEG_EMPTY = 0,	/* slot free */
	DNV_LEG_HEALTHY,	/* in the healthy set of the durable superblock */
	DNV_LEG_FAILING,	/* dropped from the leg-set word; exclusion sb not yet durable */
	DNV_LEG_OUT,		/* member, not healthy, receives nothing */
	DNV_LEG_FILLING,	/* receives every write while its copy/compare runs (9.2) */
	DNV_LEG_REMOVED,	/* being removed (9.5); becomes EMPTY once the remove
				 * superblock is durable on H - X, X's own "removed" copy
				 * was attempted and X was closed (DESIGN_ISSUES.md 11) */
};

enum dnv_fill_mode {
	DNV_FILL_NONE = 0,
	DNV_FILL_CATCHUP = 1,	/* copy the regions of the missed map (9.3 with map) */
	DNV_FILL_COMPARE = 2,	/* compare the regions of the data bitmap (9.3 without map) */
	DNV_FILL_COPY = 3,	/* copy the regions of the data bitmap (9.4 new leg) */
};

enum dnv_fail_reason {
	DNV_FAIL_NONE = 0,
	DNV_FAIL_WRITE_ERROR,
	DNV_FAIL_READ_ERROR,
	DNV_FAIL_DEADLINE,
	DNV_FAIL_REMOVE_EVENT,
	DNV_FAIL_NO_CHANNEL,
	DNV_FAIL_RPC,
	DNV_FAIL_SB_WRITE,
	DNV_FAIL_PROBE,
	DNV_FAIL_FILL_IO,		/* the copy/compare/equalize/scrub loop's IO failed */
	DNV_FAIL_LEASE,			/* no contact for a lease, excludable */
	DNV_FAIL_FORCED_OUT,		/* left out by a forced start */
	DNV_FAIL_ABSENT_AT_START,	/* member that S calls out, or given out leg */
};
const char *dnv_fail_reason_str(enum dnv_fail_reason r);

/* Outcome the owner returns for a leg failure (DESIGN 5.2 step 7). */
enum dnv_fail_outcome {
	DNV_FAIL_OUTCOME_EXCLUDING = 1,	/* leg excluded (or already not healthy): wait for gen */
	DNV_FAIL_OUTCOME_REFUSED = 2,	/* last healthy leg: stays healthy; fail upward */
};

/* Bucket barrier word values (DESIGN 4, 14 rule 1). */
enum dnv_barrier {
	DNV_BARRIER_NONE = 0,
	DNV_BARRIER_COPY = 1,		/* writes park; reads go on */
	DNV_BARRIER_EQUALIZE = 2,	/* writes and reads park */
	DNV_BARRIER_SCRUB = 3,		/* writes park; reads go on */
};

/* ------------------------------------------------------------------ */
/* Leg-set word (DESIGN 4): healthy mask bits 0-3, filling mask 4-7,   */
/* decided generation bits 16-63.                                      */
/* ------------------------------------------------------------------ */
#define DNV_LS_HEALTHY(w)	((uint8_t)((w) & 0xFu))
#define DNV_LS_FILLING(w)	((uint8_t)(((w) >> 4) & 0xFu))
#define DNV_LS_GEN(w)		((uint64_t)(w) >> 16)
#define DNV_LS_MAKE(h, f, g)	(((uint64_t)(g) << 16) | ((uint64_t)((f) & 0xFu) << 4) | \
				 (uint64_t)((h) & 0xFu))

/* ------------------------------------------------------------------ */
/* Buckets (DESIGN 4, 14 rule 1)                                       */
/* ------------------------------------------------------------------ */
/*
 * Implementation choice (ARCHITECTURE.md "Buckets"): the design's single
 * count of IOs in flight is kept as two counts, writes and reads, so that a
 * copy or scrub barrier (which lets reads go on) waits only for writes and
 * cannot be starved by a stream of reads. An equalize barrier waits for
 * both. All four fields are accessed only with __atomic builtins, SEQ_CST.
 * "Writes" covers write, Write Zeroes and Unmap pieces.
 */
struct dnv_bucket {
	uint32_t	writes;
	uint32_t	reads;
	uint32_t	barrier;	/* enum dnv_barrier; set/cleared by the owner only */
	uint32_t	pad;
};

static inline uint32_t
dnv_bucket_of(uint32_t nbuckets, uint64_t region)
{
	return (uint32_t)(region % nbuckets);
}

/* ------------------------------------------------------------------ */
/* Leg IO: every IO to a leg goes through dnv_legio_submit()           */
/* ------------------------------------------------------------------ */
struct dnv_mirror;
struct dnv_mirror_channel;
struct dnv_legio;
struct dnv_piece;	/* private to dnv_mirror_io.c */

enum dnv_legio_op {
	DNV_LEGIO_READ = 0,
	DNV_LEGIO_WRITE,
	DNV_LEGIO_WRITE_ZEROES,
	DNV_LEGIO_UNMAP,
};

typedef void (*dnv_legio_cb)(struct dnv_legio *lio, bool success);

struct dnv_legio {
	/* Set by the caller before dnv_legio_submit(). */
	uint8_t			slot;
	uint8_t			op;		/* enum dnv_legio_op */
	struct iovec		*iovs;		/* READ/WRITE: buffers; if NULL, &iov is used */
	int			iovcnt;
	struct iovec		iov;		/* single-buffer convenience */
	uint64_t		offset_blocks;	/* LEG-ABSOLUTE block (data IO: data_offset + mirror block) */
	uint64_t		num_blocks;
	dnv_legio_cb		cb;
	void			*cb_arg;

	/* Filled before cb runs. */
	int			sct;		/* NVMe status of a failed IO, 0/0 if none or unknown */
	int			sc;
	bool			nochannel;	/* failed because the leg had no channel here (5.9) */

	/* Private to dnv_mirror_io.c. */
	struct dnv_mirror_channel	*ch;
	uint64_t			submit_tick;	/* when it was sent (the last send after -ENOMEM) */
	bool				tracked;
	TAILQ_ENTRY(dnv_legio)		link;
	struct spdk_bdev_io_wait_entry	wait;
};

/*
 * Channel thread (the calling thread must own ch). Submits lio to leg
 * lio->slot through ch's channel for that leg, tracks it for the deadline
 * (5.7), retries -ENOMEM with spdk_bdev_queue_io_wait (5.8), and on
 * completion records the NVMe status (spdk_bdev_io_get_nvme_status, 5.10),
 * on success advances the leg's contact to the tick at which the IO was
 * sent (11.1: never the tick of the completion), frees the bdev_io and
 * calls lio->cb.
 *
 * Never calls cb synchronously: an immediate failure is delivered through
 * spdk_thread_send_msg to the current thread. Fails the IO (cb with
 * success = false) without submitting when: the leg has no channel on this
 * thread (lio->nochannel = true), the leg is detaching, the submit returns
 * an error other than -ENOMEM, or op is not READ and dnv_writes_forbidden(m)
 * (FROZEN, DELETING or STOPPED; DESIGN 11.3: a frozen mirror writes nothing,
 * 10 step 5: nothing after a stop; this is the module's single write guard).
 */
void dnv_legio_submit(struct dnv_mirror_channel *ch, struct dnv_legio *lio);

/* ------------------------------------------------------------------ */
/* Mirror IO channel (DESIGN 4 "per thread", 5.9)                      */
/* ------------------------------------------------------------------ */
struct dnv_ch_leg {
	struct spdk_io_channel	*ch;		/* NULL: missing (5.9), detached, or slot unused */
	uint64_t		retry_tick;	/* next spdk_bdev_get_io_channel attempt */
	TAILQ_HEAD(, dnv_legio)	inflight;	/* submit order, head = oldest */
	uint32_t		n_inflight;
	uint32_t		n_reads;	/* host reads in flight (read balancing, 5.3 step 3) */
	bool			detaching;	/* put ch when n_inflight reaches 0, then continue iter */
	struct spdk_io_channel_iter *detach_iter;
	bool			deadline_reported;
	uint64_t		reset_seq_seen;	/* m->legs[slot].reset_seq when deadline_reported was set */
};

struct dnv_mirror_channel {
	struct dnv_mirror		*m;
	struct spdk_thread		*thread;
	struct dnv_ch_leg		legs[DNV_MIRROR_MAX_SLOTS];
	TAILQ_HEAD(, dnv_piece)		park_barrier;	/* pieces parked on a bucket barrier */
	TAILQ_HEAD(, dnv_piece)		park_durable;	/* writes waiting for owner replies / durable gen */
	TAILQ_HEAD(, dnv_piece)		park_equalize;	/* reads waiting for their region to be equalized */
	struct spdk_poller		*park_poller;
	struct spdk_poller		*deadline_poller;
};

/* ------------------------------------------------------------------ */
/* Legs (DESIGN 4)                                                      */
/* ------------------------------------------------------------------ */
struct dnv_leg_failure {
	enum dnv_fail_reason	reason;
	int			sct;
	int			sc;
	uint64_t		wall_ms;	/* CLOCK_REALTIME ms at the failure */
};

struct dnv_mirror_leg {
	uint8_t			slot;
	enum dnv_leg_state	state;		/* owner only */
	bool			in_sb;		/* owner: a member in the durable superblock */
	struct spdk_uuid	uuid;		/* member uuid (zero for an empty slot) */
	char			*bdev_name;	/* attached bdev, or NULL */
	struct spdk_bdev_desc	*desc;		/* opened + claimed on the owner thread; NULL = not attached.
						 * Stored with RELEASE (dnv_leg_install/_close), loaded by
						 * channel threads with ACQUIRE (io.c dnv_leg_desc) */
	struct spdk_bdev	*bdev;
	bool			ch_detaching;	/* atomic: channels must not take a leg channel (14, 5.9) */

	/*
	 * Todo bitmap (DESIGN 4): the missed map while out, the regions still to
	 * copy/compare while filling, NULL for a leg whose history is unknown.
	 * Published by the owner with __atomic_store_n(RELEASE) BEFORE it
	 * publishes a leg-set word that marks the leg out (14 rule 3); read by
	 * channels with __atomic_load_n(ACQUIRE) after their ACQUIRE load of
	 * the leg-set word. Freed by the owner only after an epoch drain or an
	 * all-bucket barrier guarantees no write still holds the pointer.
	 */
	struct dnv_bitmap	*todo;
	bool			todo_known;	/* owner: todo is a real missed map (false = unknown history) */
	/*
	 * Owner: when set, a todo_known map is valid for this leg only if the
	 * leg's own superblock key (term, generation) is smaller than this
	 * bound. core.c sets it to the saved-map record's key for maps loaded
	 * at a clean start; a re-add whose probed superblock is not below it
	 * must treat the leg's history as unknown (compare), because another
	 * lineage (for example a forced start) wrote the leg after the orderly
	 * stop (DESIGN_ISSUES.md 16). fill.c clears it when the saved map is
	 * used up or the slot changes hands: promotion, remove, emptying the
	 * slot, install of a new leg; so it never covers a missed map made by
	 * this instance.
	 */
	struct {
		bool		set;
		uint64_t	term;
		uint64_t	generation;
	} map_bound;

	/* Fill state (owner; fill.c owns the loop, others only read). */
	enum dnv_fill_mode	fill_mode;
	uint64_t		fill_pos;
	uint64_t		fill_done;
	uint64_t		fill_total;
	bool			promoting;	/* owner: the next superblock names this filling leg healthy */

	/* Failure, contact, resets. */
	struct dnv_leg_failure	failure;	/* last failure (status) */
	uint64_t		excl_gen;	/* owner: planned generation of its latest exclusion */
	uint64_t		last_contact;	/* atomic: submit tick of the newest successful leg IO
						 * (11.1, 14 rule 7); only moves forward */
	bool			probing;	/* owner: a lease probe is in flight */
	bool			resetting;	/* owner: spdk_bdev_reset in flight */
	uint64_t		reset_seq;	/* atomic: bumped when a reset completes */

	/* Counters (atomic, relaxed). */
	uint64_t		ios;
	uint64_t		errors;
	uint64_t		resets;

	/*
	 * 8 KiB DMA buffer (from the probe). Used ONLY by the superblock writer
	 * (and by core.c for the create/start superblocks before the writer is
	 * initialized). Never read into: lease probes, dnv_leg_read_sb and
	 * saved-map IO use their own buffers, so that no read can overwrite a
	 * superblock while it is being written.
	 */
	void			*sb_buf;
	struct dnv_leg_evctx	*evctx;		/* routes descriptor events to this slot */
};

/*
 * Event context of a leg descriptor (created by dnv_leg_probe, freed by
 * dnv_leg_close / dnv_leg_probe_discard). slot is -1 while the descriptor is
 * only probed; dnv_leg_install sets it.
 */
struct dnv_leg_evctx {
	struct dnv_mirror	*m;
	int			slot;
	struct dnv_leg_probe	*probe;		/* while slot == -1 */
};

/* ------------------------------------------------------------------ */
/* Superblock writer state (dnv_mirror_owner.c, owner thread)          */
/* ------------------------------------------------------------------ */
typedef void (*dnv_sbw_cb)(struct dnv_mirror *m, int rc, void *arg);

struct dnv_sbw_req;	/* private to dnv_mirror_owner.c */

struct dnv_sbw {
	struct dnv_sb		durable;	/* last durable superblock (leg_uuid unused) */
	uint64_t		last_gen;	/* highest generation ever attempted by this instance */
	bool			busy;		/* a write is in flight */
	uint64_t		busy_since;	/* tick when the write in flight started (lease check) */
	bool			dirty;		/* state changed since the last write started */
	bool			stuck;		/* no anchored leg left to write to (6.4, 6.5) */
	uint64_t		stuck_since;	/* tick */
	uint64_t		retry_tick;	/* stuck: next retry */
	uint64_t		writes;		/* counters */
	uint64_t		failures;
	TAILQ_HEAD(, dnv_sbw_req) reqs;		/* requests waiting for the next durable write */
	TAILQ_HEAD(, dnv_sbw_req) inflight_reqs; /* requests covered by the write in flight */
	void			*priv;		/* owner.c private */
};

/* ------------------------------------------------------------------ */
/* Lease (DESIGN 11, dnv_mirror_lease.c)                               */
/* ------------------------------------------------------------------ */
struct dnv_lease {
	char			*group;
	uint64_t		term;
	/* DNV_MIRROR_LEASE_* (include/dnv_mirror.h): 0 held and a mirror of
	 * this object RUNNING; 1 lost, never cleared; 2 held and none RUNNING
	 * (the value of a new object). 0 <-> 2 only under the unit's mutex,
	 * with running, by compare-and-swap; 1 by exchange, from any value. */
	volatile int		flag;
	/* The lease's expiry (DESIGN 11.2), a tick of spdk_get_ticks(): the
	 * submit tick of the newest successful leg IO of a healthy leg of a
	 * RUNNING mirror of this object, plus that mirror's lease; 0 in a new
	 * object. Only moves forward (dnv_lease_extend). Beside the flag, so
	 * that the gate reads both from one cache line. */
	volatile uint64_t	valid_until;
	uint32_t		running;	/* mirrors counted RUNNING (under the mutex) */
	TAILQ_ENTRY(dnv_lease)	link;		/* never freed */
};

/*
 * Any thread: move the tick *t forward to v, never back (DESIGN 11.1, 14
 * rule 7). A compare-and-swap loop, so that two threads that complete IO
 * of one leg, or two mirrors of one lease object, cannot store an older
 * tick over a newer one. True if *t moved.
 */
static inline bool
dnv_tick_advance(volatile uint64_t *t, uint64_t v)
{
	uint64_t cur = __atomic_load_n(t, __ATOMIC_RELAXED);

	while (cur < v) {
		if (__atomic_compare_exchange_n(t, &cur, v, true, __ATOMIC_SEQ_CST,
						__ATOMIC_RELAXED)) {
			return true;
		}
	}
	return false;
}

/*
 * The last fill of this instance that stopped because no healthy leg could
 * be read in a region (DESIGN 9.3; dnv_mirror_get's fill_stop). Owner thread
 * only; set by fill.c, never cleared within the instance.
 */
struct dnv_fill_stop {
	bool		set;
	char		target[DNV_MAX_NAME];	/* bdev of the leg that was being filled */
	int		source_slot;		/* the healthy leg whose read failed, -1 none */
	uint64_t	region;
	uint64_t	wall_ms;		/* ms since the Unix epoch */
	uint64_t	count;			/* such stops of this instance */
};

/* ------------------------------------------------------------------ */
/* Status snapshot (built on the owner thread, read on the app thread) */
/* ------------------------------------------------------------------ */
struct dnv_leg_status {
	int			slot;
	char			uuid[SPDK_UUID_STRING_LEN];
	char			bdev[DNV_MAX_NAME];
	const char		*state;		/* healthy, failing, out, filling, removed, empty */
	bool			has_failure;
	struct dnv_leg_failure	failure;
	bool			missed_known;
	uint64_t		missed_regions;
	enum dnv_fill_mode	fill_mode;
	uint64_t		fill_done;
	uint64_t		fill_total;
	int64_t			ms_since_contact;	/* -1 if not attached */
	uint64_t		ios, errors, resets;
};

struct dnv_mirror_status {
	char			name[DNV_MAX_NAME];
	char			uuid[SPDK_UUID_STRING_LEN];
	const char		*state;		/* starting, running, stopping, frozen, deleting, stopped */
	uint64_t		term;
	char			instance[SPDK_UUID_STRING_LEN];
	uint64_t		generation;		/* last generation attempted */
	uint64_t		durable_generation;
	uint64_t		region_size;		/* bytes */
	uint64_t		region_count;
	uint32_t		block_size;
	uint64_t		size;			/* bytes */
	uint64_t		data_offset;		/* bytes */
	bool			forced;
	bool			clean_start;	/* dnv_mirror.clean_start */
	bool			no_orderly;
	bool			sb_stuck;	/* writer stuck (6.4), or no progress past the
						 * deadline: a write in flight, or writes held over
						 * the durable generation (DESIGN_ISSUES.md 17) */
	struct dnv_leg_status	legs[DNV_MIRROR_MAX_SLOTS];
	struct {
		bool		active;
		int		source_slot;	/* -1 none */
		uint64_t	unverified;
		uint64_t	total;
		uint64_t	position;
	} resync;
	struct {
		bool		wanted;
		uint64_t	token;
		bool		given;
	} data_bitmap;
	struct {
		bool		active;
		uint64_t	done;
		uint64_t	total;
		uint64_t	mismatches;
		uint32_t	nrecorded;
		uint64_t	recorded[DNV_SCRUB_MAX_RECORDED];
	} scrub;
	struct dnv_fill_stop	fill_stop;	/* copy of the mirror's */
	struct {
		char		group[DNV_MAX_NAME];
		uint64_t	term;
		bool		held;		/* the flag is not 1 (not lost) */
		bool		serving;	/* the flag is 0 (a mirror of it RUNNING) */
		bool		has_expiry;	/* a mirror of it ran: valid_for_ms is set */
		int64_t		valid_for_ms;	/* ms until the lease's expiry, < 0 once past */
		uint32_t	lease_ms;
	} lease;
	struct {
		uint64_t	reads, writes, write_zeroes, unmaps;
		uint64_t	read_errors, write_errors, read_retries;
		uint64_t	failed_up;	/* host IO failed upward */
		uint64_t	parked_durable, parked_barrier;
		uint64_t	equalized_regions, equalize_writes;
		uint64_t	copied_regions, compared_regions;
		uint64_t	resets, sb_writes, sb_failures;
	} counters;
	uint32_t		deadline_ms;
	uint64_t		rate_mib_s;
};

/* ------------------------------------------------------------------ */
/* The mirror (DESIGN 4)                                               */
/* ------------------------------------------------------------------ */
struct dnv_counters {
	uint64_t	reads, writes, write_zeroes, unmaps;
	uint64_t	read_errors, write_errors, read_retries;
	uint64_t	failed_up;
	uint64_t	parked_durable, parked_barrier;
	uint64_t	equalized_regions, equalize_writes;
	uint64_t	copied_regions, compared_regions;
	uint64_t	resets;
};

struct dnv_mirror {
	struct spdk_bdev	bdev;		/* bdev.ctxt = this */
	char			*name;
	struct spdk_uuid	uuid;		/* array uuid = bdev uuid */

	/* Geometry, fixed at create (DESIGN 3.1). */
	uint32_t		block_size;		/* 4096 */
	uint64_t		region_blocks;
	uint64_t		region_count;
	uint64_t		data_blocks;
	uint64_t		data_offset_blocks;
	uint64_t		map_area_bytes;
	uint32_t		nbuckets;

	/* Threads. */
	struct spdk_thread	*owner_thread;
	struct spdk_io_channel	*owner_io_ch;	/* owner's own mirror channel (spdk_get_io_channel(m)) */
	struct dnv_mirror_channel *owner_ch;	/* spdk_io_channel_get_ctx(owner_io_ch) */
	bool			io_device_registered;

	/* Identity of this start (DESIGN 3.2). */
	uint64_t		term;
	struct spdk_uuid	instance;
	bool			forced;
	/* The start decided clean (DESIGN 7.2 step 5: S has ORDERLY_STOP and
	 * every healthy leg's own superblock has S's key), kept for the life of
	 * the instance: the evidence that the instance before it stopped in
	 * order. False for a create, an unclean start and a forced start. */
	bool			clean_start;

	/* Lifecycle. */
	int			run_state;	/* atomic enum dnv_run_state */
	bool			registered;	/* bdev registered */
	bool			no_orderly;	/* atomic: set by an IO that failed on every healthy leg (5.2 step 8) */
	bool			stop_requested;	/* owner: loops must stop at a region boundary */

	/* Legs. */
	struct dnv_mirror_leg	legs[DNV_MIRROR_MAX_SLOTS];

	/* Words shared with the IO path (atomics, DESIGN 14). */
	uint64_t		legset;		/* leg-set word */
	uint64_t		durable_gen;	/* 14 rule 4: stored RELEASE before parked writes are released */
	uint64_t		epoch;		/* 14 rule 2 */
	uint64_t		epoch_count[2];
	struct dnv_bucket	*buckets;	/* nbuckets entries */
	uint64_t		pieces_inflight; /* host pieces admitted and not yet completed upward */

	/*
	 * Unverified regions (DESIGN 4, 8). Implementation choice
	 * (ARCHITECTURE.md "Unverified"): kept as two bitmaps so that narrowing
	 * by the data bitmap never races a channel's mark:
	 *  - unverified: set entirely by the owner at an unclean start (or from
	 *    the saved map), narrowed by the owner with the data bitmap, cleared
	 *    by the owner under the equalize barrier. Channels only read it.
	 *  - failmark: set by channels (atomic OR) for a region whose write failed
	 *    on every healthy leg (5.2 step 8); cleared by the owner only under
	 *    the equalize barrier. Never narrowed.
	 * A region "is unverified" when its bit is set in either.
	 */
	struct dnv_bitmap	*unverified;
	struct dnv_bitmap	*failmark;
	struct dnv_bitmap	*data_bitmap;	/* owner only; NULL until the agent gives one */
	bool			data_wanted;	/* owner: status asks for a data bitmap (9.2 step 3) */
	uint64_t		data_token;	/* owner: token of that request, never 0 */

	/* Options. */
	uint32_t		deadline_ms;
	uint64_t		deadline_ticks;
	uint32_t		lease_ms;
	uint64_t		rate_mib_s;	/* 0 = unlimited */

	/* Superblock writer (owner). */
	struct dnv_sbw		sbw;

	/* Resync status (owner; fill.c runs it, others read). */
	bool			resync_active;
	int			resync_source;	/* slot, or -1 */
	uint64_t		resync_pos;

	/* Scrub status (owner; fill.c runs it). */
	bool			scrub_active;
	uint64_t		scrub_done, scrub_total, scrub_mismatches;
	uint32_t		scrub_nrecorded;
	uint64_t		scrub_recorded[DNV_SCRUB_MAX_RECORDED];

	/* The last fill stopped for want of a readable source (owner). */
	struct dnv_fill_stop	fill_stop;

	/* Lease (DESIGN 11). */
	struct dnv_lease	*lease;

	/* Counters (atomic, relaxed). */
	struct dnv_counters	cnt;

	/* Private state of the source files. */
	void			*owner_priv;	/* dnv_mirror_owner.c */
	void			*fill_priv;	/* dnv_mirror_fill.c */
	void			*core_priv;	/* dnv_mirror_core.c */

	TAILQ_ENTRY(dnv_mirror)	link;		/* global registry (core.c) */
};

/* ================================================================== */
/* dnv_mirror_core.c                                                   */
/* ================================================================== */

extern struct spdk_bdev_module dnv_mirror_if;

/* Any thread: run fn(arg) on m's owner thread (spdk_thread_send_msg). In
 * SPDK 26.09 sending never fails: a message that cannot be allocated or
 * queued aborts the process inside SPDK (include/spdk/thread.h, "errors are
 * handled internally and are fatal"), so no message is ever dropped. */
void dnv_owner_send(struct dnv_mirror *m, spdk_msg_fn fn, void *arg);

/* Any thread: ticks of the monotonic counter for ms milliseconds. */
uint64_t dnv_ms_to_ticks(uint64_t ms);

/* Current run state (ACQUIRE). */
static inline int
dnv_run_state(const struct dnv_mirror *m)
{
	return __atomic_load_n(&m->run_state, __ATOMIC_ACQUIRE);
}

/* Any thread: true when the mirror must not write anything (11.3). */
static inline bool
dnv_writes_forbidden(const struct dnv_mirror *m)
{
	int s = dnv_run_state(m);

	/* STOPPED too: nothing is written after an orderly (or no_orderly) stop
	 * (DESIGN 10 step 5; DESIGN_ISSUES.md 18). */
	return s == DNV_RUN_FROZEN || s == DNV_RUN_DELETING || s == DNV_RUN_STOPPED;
}

/*
 * Leg probe (owner thread): open bdev_name for write with spdk_bdev_open_ext
 * (event callback dnv_leg_event_cb, event ctx owned by core.c), claim it
 * READ_MANY_WRITE_ONE for dnv_mirror_if (DESIGN 2), check block size 4096,
 * then read its two superblock slots, one 4 KiB read each (slot A, then
 * slot B), through a temporary channel, each read with m's deadline (on
 * expiry: spdk_bdev_reset of that descriptor, then read_rc = -ETIMEDOUT and
 * no further read). Used by create, start, add, re-add and replace, before
 * the leg's slot is known.
 */
struct dnv_leg_probe {
	char			bdev_name[DNV_MAX_NAME];
	struct spdk_bdev_desc	*desc;
	struct spdk_bdev	*bdev;
	void			*evctx;		/* core.c private: routes events to (m, slot) */
	void			*buf;		/* 8 KiB DMA buffer: slot A then slot B */
	int			read_rc;	/* 0; -EIO when both slot reads failed; -ETIMEDOUT
						 * or another -errno that ended the reads */
	int			slot_rc[2];	/* 0 or -EIO of each slot's read */
	bool			slot_unread;	/* exactly one slot's read failed (DESIGN_ISSUES.md
						 * 25): every user but the start refuses the leg */
	int			pick_rc;	/* dnv_sb_pick_slots() result (valid when read_rc == 0) */
	struct dnv_sb		sb;		/* valid when read_rc == 0 && pick_rc == 0 */
	uint64_t		num_blocks;
	uint32_t		block_size;
	uint8_t			required_alignment;
	bool			removed;	/* a REMOVE event arrived while probed */
};
/* rc 0: opened, claimed, read attempted (see read_rc/pick_rc); rc < 0: open,
 * claim or block size failed and nothing is held (p is NULL). */
typedef void (*dnv_leg_probe_cb)(struct dnv_mirror *m, struct dnv_leg_probe *p, int rc,
				 void *arg);
void dnv_leg_probe(struct dnv_mirror *m, const char *bdev_name, dnv_leg_probe_cb cb, void *arg);

/* Owner thread: move a probed descriptor into slot (leg->desc, bdev,
 * bdev_name, sb_buf = p->buf; event ctx now routes to the slot), free p.
 * leg->desc is published last with a RELEASE store (channel threads load it
 * with ACQUIRE), then leg->ch_detaching is cleared (RELEASE). Channels are not
 * attached: the caller calls dnv_ch_attach_leg (or, before the io_device
 * exists, core.c creates the owner channel afterwards). Once the io_device
 * exists, an installed leg may be taken by any channel (dnv_ch_create, the
 * park poller's 5.9 retry) even if dnv_ch_attach_leg was never called, so it
 * must be closed only as dnv_leg_close says. */
void dnv_leg_install(struct dnv_mirror *m, uint8_t slot, struct dnv_leg_probe *p);

/* Owner thread: release the claim, close and free a probe never installed. */
void dnv_leg_probe_discard(struct dnv_mirror *m, struct dnv_leg_probe *p);

/* Owner thread: release the claim and close an installed leg's descriptor
 * (only after dnv_ch_detach_leg completed, or before the io_device existed,
 * or after its unregister callback ran); free bdev_name and sb_buf;
 * leg->desc = NULL. Leg state is not changed. */
void dnv_leg_close(struct dnv_mirror *m, uint8_t slot);

/* Owner thread: read both superblock slots of an attached leg (8 KiB at
 * leg block 0) into buf8k through the owner channel, with the deadline.
 * buf8k is an 8 KiB DMA buffer of the caller (aligned for the leg), never
 * leg->sb_buf (the superblock writer's). cb gets rc = 0 with the 8 KiB in
 * buf8k, or -EIO (synchronously only when nothing could be submitted: no
 * memory, no owner channel or buf8k NULL). */
typedef void (*dnv_leg_read_sb_cb)(struct dnv_mirror *m, uint8_t slot, int rc, void *arg);
void dnv_leg_read_sb(struct dnv_mirror *m, uint8_t slot, void *buf8k, dnv_leg_read_sb_cb cb,
		     void *arg);

/* Owner thread: freeze the mirror (11.3). Idempotent. Sets run state
 * FROZEN, fails every parked host IO (dnv_ch_fail_parked), stops every
 * loop (dnv_fill_stop_all), stops probes. */
void dnv_mirror_freeze_owner(struct dnv_mirror *m, const char *why);

/* Owner thread: the lease of m's group is lost; set the flag and freeze
 * every mirror of the group (each on its own owner thread). */
void dnv_lease_lose(struct dnv_mirror *m, const char *why);

/* Owner thread: build a status snapshot of m into *st. */
void dnv_mirror_status_fill(struct dnv_mirror *m, struct dnv_mirror_status *st);

/* --- API used by dnv_mirror_rpc.c (app thread; callbacks on the app thread) --- */
typedef void (*dnv_api_cb)(void *cb_arg, int rc, const char *msg);

struct dnv_create_req {
	char		name[DNV_MAX_NAME];
	char		legs[DNV_MIRROR_MAX_LEGS][DNV_MAX_NAME];
	int		nlegs;
	uint64_t	region_size;		/* bytes */
	uint64_t	term;
	char		lease_group[DNV_MAX_NAME];
	bool		has_uuid;
	struct spdk_uuid uuid;
	uint64_t	size;			/* bytes, 0 = largest */
	bool		wipe;
	uint32_t	lease_ms;		/* 0 = default */
	uint32_t	deadline_ms;		/* 0 = default */
	uint64_t	rate_mib_s;		/* 0 = unlimited */
};

struct dnv_start_req {
	char		name[DNV_MAX_NAME];
	char		legs[DNV_MIRROR_MAX_SLOTS][DNV_MAX_NAME];
	int		nlegs;
	uint64_t	term;
	char		lease_group[DNV_MAX_NAME];
	bool		force;
	uint32_t	lease_ms;
	uint32_t	deadline_ms;
	uint64_t	rate_mib_s;
	bool		has_uuid;		/* the expected array UUID (DESIGN 7.2 step 2) */
	struct spdk_uuid uuid;
	uint64_t	min_term;		/* the floor of an ordinary start, 0 = none */
	bool		dry_run;		/* dnv_api_start_dry_run, never dnv_api_start */
};

/* Create and start fail with -EPERM (and tear down) when the lease of their
 * (group, term) is lost before the mirror is RUNNING; nothing is written
 * after that. */
void dnv_api_create(const struct dnv_create_req *req, dnv_api_cb cb, void *cb_arg);
/* A refused start: rc = -EAGAIN and msg lists the missing leg UUIDs as
 * "start refused: healthy legs missing: <uuid>[,<uuid>...]" (DESIGN 7.2 step 4).
 * Other refusals: msg names the verdict and the leg. A forced start must
 * carry a fresh term, larger than every term on its legs (else -ESTALE;
 * DESIGN_ISSUES.md 15). A forced start's success msg warns that writes
 * acknowledged only on the left-out legs may be lost (7.4). Every error msg
 * of a start that submitted no superblock write begins with
 * DNV_START_UNWRITTEN; one after a write was submitted never does. */
void dnv_api_start(const struct dnv_start_req *req, dnv_api_cb cb, void *cb_arg);

/*
 * What dnv_mirror_start would decide (DESIGN 7.2, 13: its dry run), for the
 * callback of dnv_api_start_dry_run. legs[] are in the order given.
 */
struct dnv_dry_leg {
	char			bdev[DNV_MAX_NAME];
	/* "ok", "slot_unread", "unread", "none", "unsupported", "fork" (both
	 * slots hold one key) or "open_failed" */
	const char		*read;
	bool			has_sb;		/* sb read: leg_uuid, term, generation */
	struct spdk_uuid	leg_uuid;
	uint64_t		term;
	uint64_t		generation;
	int			slot;		/* its slot in S, -1 unless would_start */
	const char		*state;		/* "healthy", "out", NULL unless would_start */
};

struct dnv_dry_result {
	char			name[DNV_MAX_NAME];
	bool			force;
	uint64_t		term;
	bool			would_start;
	int			rc;		/* the refusal's negative errno, 0 none */
	const char		*verdict;	/* dnv_start_verdict_str of a start-rule refusal */
	int			bad_leg;	/* index of the leg the refusal names, -1 none */
	char			message[512];	/* the refusal's message, without the prefix */
	bool			has_s;		/* S was found: */
	struct spdk_uuid	array_uuid;	/* S's array */
	int			s_leg;		/* the given leg that holds S */
	uint64_t		s_term;
	uint64_t		s_generation;
	bool			clean;
	int			nlegs;
	struct dnv_dry_leg	legs[DNV_MIRROR_MAX_SLOTS];
	int			nleft_out;	/* S's healthy slots that are not given */
	struct spdk_uuid	left_out[DNV_MIRROR_MAX_SLOTS];
};
typedef void (*dnv_api_dry_cb)(void *cb_arg, const struct dnv_dry_result *r);

/*
 * App thread: the dry run of dnv_api_start (DESIGN 7.2, 13). It makes the
 * start's own checks of its parameters and its name, opens every leg
 * read-only with no claim, makes the probe's checks, reads both slots of each
 * leg (one read per slot, req->deadline_ms or DNV_DEFAULT_DEADLINE_MS each,
 * never reset; a descriptor closes once its read ends), then runs
 * dnv_start_decide and dnv_start_layout_check as the start does. It makes no
 * lease object, registers nothing and writes nothing. cb runs exactly once,
 * possibly before the call returns.
 */
void dnv_api_start_dry_run(const struct dnv_start_req *req, dnv_api_dry_cb cb, void *cb_arg);
void dnv_api_stop(const char *name, dnv_api_cb cb, void *cb_arg);
/* by_group: freeze every mirror of (group, term) and mark that lease lost. */
void dnv_api_freeze(const char *name, const char *group, uint64_t term, bool by_group,
		    dnv_api_cb cb, void *cb_arg);
void dnv_api_delete(const char *name, dnv_api_cb cb, void *cb_arg);
/* name NULL = every mirror. cb gets an array (freed by the caller of cb's
 * return, i.e. by core after cb returns). */
typedef void (*dnv_api_status_cb)(void *cb_arg, int rc, const struct dnv_mirror_status *st,
				  int count);
void dnv_api_get(const char *name, dnv_api_status_cb cb, void *cb_arg);
void dnv_api_set_options(const char *name, bool has_rate, uint64_t rate_mib_s,
			 bool has_deadline, uint32_t deadline_ms, dnv_api_cb cb, void *cb_arg);

/*
 * Read the two superblock slots (the first 8 KiB) of any bdev, a mirror's
 * leg or not (DESIGN 13, dnv_mirror_read_superblock): open it read-only
 * without a claim, read each slot with a read of its own through an IO
 * channel of the app thread, close it. cb gets rc 0 and the 8 KiB in buf8k
 * (valid only during the call) with bit i of unread_mask set for a slot
 * whose read failed, or a negative errno and a message (buf8k NULL):
 * -ENODEV no such bdev, -EINVAL a block size that does not divide 4 KiB or
 * a bdev smaller than 8 KiB, -ENOMEM, -EIO both reads failed, -ETIMEDOUT a
 * read that did not end within DNV_DEFAULT_DEADLINE_MS (never reset: the
 * bdev stays open until the read ends, then closes). cb runs exactly once,
 * possibly before the call returns.
 */
typedef void (*dnv_api_sb_cb)(void *cb_arg, int rc, const char *msg, const void *buf8k,
			      uint8_t unread_mask);
void dnv_api_read_superblock(const char *bdev, dnv_api_sb_cb cb, void *cb_arg);

/* ================================================================== */
/* dnv_mirror_lease.c                                                  */
/* ================================================================== */

/* Any thread: the lease object of (group, term), created on first use with
 * the flag 2, not serving (DESIGN 11.2); never freed. NULL if group is NULL
 * or memory runs out. dnv_mirror_lease_flag (include/dnv_mirror.h) gives
 * its flag. */
struct dnv_lease *dnv_lease_get(const char *group, uint64_t term);

/* Any thread: the lease is lost, the flag is 1 (false for NULL). A lease
 * that is held but not serving (2) is not lost: creates and starts in its
 * group and term go on. */
bool dnv_lease_lost(const struct dnv_lease *l);

/* Any thread: the status's two answers about the lease, from one read of
 * the flag (DNV_MIRROR_LEASE_*, include/dnv_mirror.h): *held, the flag is
 * not 1, and *serving, the flag is 0; both false for NULL. So the pair is
 * always one a value gives: (true, true) for 0, (true, false) for 2,
 * (false, false) for 1. Two reads could straddle a loss on the other owner
 * thread and report held but not serving, 2, from a flag that went
 * 0 -> 1. */
void dnv_lease_status(const struct dnv_lease *l, bool *held, bool *serving);

/* Any thread: mark the lease lost, from 0 or 2; the flag never clears
 * (DESIGN 11.1). True if this call lost it (it was not 1 before).
 * dnv_lease_lose (core.c) also freezes every mirror of the group. */
bool dnv_lease_set_lost(struct dnv_lease *l);

/* Any thread: move the lease's expiry forward to until (a tick), never
 * back (DESIGN 11.2). A RUNNING mirror calls it with the submit tick of its
 * healthy legs' newest successful IO plus its lease: before it enters
 * RUNNING (so the expiry is set before the flag can read 0) and at each
 * lease check. Nothing for NULL. True if the expiry moved. */
bool dnv_lease_extend(struct dnv_lease *l, uint64_t until);

/* Any thread: the lease's expiry (0 for NULL). */
uint64_t dnv_lease_valid_until(const struct dnv_lease *l);

/*
 * The running count. A mirror counts in its lease object while it is
 * RUNNING, so that the flag reads 2 while no mirror of the object runs:
 * 2 -> 0 when the first one enters RUNNING, 0 -> 2 when the last one leaves
 * it for any other state; never from 1. *counted is the mirror's own mark,
 * read and written only on its owner thread: each call is idempotent, so
 * that leave may be called for every state a mirror stores (DELETING is
 * stored from any state). The count and the flag change together under
 * the unit's mutex (the mirrors of one object sit on two owner threads).
 */
void dnv_lease_run_enter(struct dnv_lease *l, bool *counted);
void dnv_lease_run_leave(struct dnv_lease *l, bool *counted);

/* ================================================================== */
/* dnv_mirror_io.c                                                     */
/* ================================================================== */

/* bdev fn_table entry points (core.c puts them in the fn table). */
void dnv_io_submit_request(struct spdk_io_channel *ch, struct spdk_bdev_io *bdev_io);
bool dnv_io_type_supported(void *ctx, enum spdk_bdev_io_type type);
struct spdk_io_channel *dnv_io_get_io_channel(void *ctx);
int dnv_io_get_ctx_size(void);	/* per-bdev_io driver context */

/* io_device callbacks: core.c calls spdk_io_device_register(m, dnv_ch_create,
 * dnv_ch_destroy, sizeof(struct dnv_mirror_channel), m->name). ch_create
 * takes a leg channel for every attached leg that is not ch_detaching
 * (may be NULL, 5.9) and starts the two pollers; ch_destroy fails nothing
 * (no IO can be in flight then) and puts every leg channel. */
int dnv_ch_create(void *io_device, void *ctx_buf);
void dnv_ch_destroy(void *io_device, void *ctx_buf);

/*
 * Owner thread. Visit every mirror channel and give it a channel for leg
 * slot (leg->desc must be set and leg->ch_detaching cleared before). cb
 * runs on the owner thread when every channel was visited; a channel whose
 * spdk_bdev_get_io_channel fails keeps NULL and retries (5.9).
 */
typedef void (*dnv_ch_leg_cb)(struct dnv_mirror *m, uint8_t slot, void *arg);
void dnv_ch_attach_leg(struct dnv_mirror *m, uint8_t slot, dnv_ch_leg_cb cb, void *arg);

/*
 * Owner thread. Set leg->ch_detaching, then visit every channel: new leg IO
 * to slot fails at once, and the channel puts its leg channel once its leg
 * IO in flight has ended (the iteration waits for that). cb runs on the
 * owner thread when no channel holds a channel of that leg; then the desc
 * may be closed.
 */
void dnv_ch_detach_leg(struct dnv_mirror *m, uint8_t slot, dnv_ch_leg_cb cb, void *arg);

/* Owner thread. Visit every channel and complete the parked writes whose
 * conditions now hold (DESIGN 5.2 step 7, 14 rule 4). Called by the
 * superblock writer after it stored the new durable generation. cb may be
 * NULL. */
void dnv_ch_release_durable(struct dnv_mirror *m, void (*cb)(struct dnv_mirror *m, void *arg),
			    void *arg);

/* Owner thread. Visit every channel and fail every parked piece upward
 * (freeze, delete, stop). cb may be NULL. */
void dnv_ch_fail_parked(struct dnv_mirror *m, void (*cb)(struct dnv_mirror *m, void *arg),
			void *arg);

/* Owner thread. A leg's reset completed: let channels report its deadline
 * again (bumps leg->reset_seq). */
void dnv_ch_leg_reset_done(struct dnv_mirror *m, uint8_t slot);

/* ================================================================== */
/* dnv_mirror_owner.c                                                  */
/* ================================================================== */

/*
 * A leg failure report from a channel thread to the owner (DESIGN 5.2 step
 * 6, 5.3 step 4, 9.1). Two kinds:
 *  - fire-and-forget (piece == NULL): allocated by the sender with
 *    dnv_fail_report_alloc(), freed by the owner;
 *  - with reply (piece != NULL): embedded in the piece; the owner fills
 *    outcome and gen, then calls spdk_thread_send_msg(reply_thread,
 *    dnv_io_fail_reply, rep). Exactly one reply per report.
 * no_exclude (fire-and-forget only): status only, the owner must not fail
 * the leg. io.c sets it on the reports of a write piece that failed on every
 * healthy leg at once (DESIGN 5.2 step 8: the last healthy leg is never
 * failed). Every other report fails the leg as dnv_owner_fail_leg says.
 */
struct dnv_fail_report {
	struct dnv_mirror	*m;
	uint8_t			slot;
	uint8_t			reason;		/* enum dnv_fail_reason */
	bool			no_exclude;	/* status only (5.2 step 8); false from _alloc */
	int			sct;
	int			sc;
	uint64_t		region;		/* UINT64_MAX = none */
	struct dnv_piece	*piece;
	struct spdk_thread	*reply_thread;
	int			outcome;	/* enum dnv_fail_outcome (reply) */
	uint64_t		gen;		/* reply: generation that must be durable */
};

struct dnv_fail_report *dnv_fail_report_alloc(struct dnv_mirror *m, uint8_t slot,
		enum dnv_fail_reason reason, int sct, int sc, uint64_t region);

/* Any thread: deliver rep to the owner thread. */
void dnv_owner_report_failure(struct dnv_fail_report *rep);

/* Implemented in dnv_mirror_io.c; runs on rep->reply_thread. */
void dnv_io_fail_reply(void *rep);

/*
 * Owner thread: fail a leg (DESIGN 9.1).
 *  - HEALTHY and not the last leg of the leg-set word's healthy mask:
 *    allocate its todo bitmap if it has none (todo_known = true), set
 *    region (if not UINT64_MAX), publish todo (RELEASE), state = FAILING,
 *    excl_gen = dnv_sbw_planned_gen(), publish the leg-set word without it
 *    (decided gen = excl_gen), record the failure, request a superblock
 *    write, and ask for a reset if reason is DEADLINE (done by the
 *    caller). Returns EXCLUDING with *gen = excl_gen.
 *  - HEALTHY and the last healthy leg: record the failure only; returns
 *    REFUSED (5.2 step 8, R3).
 *  - FAILING or OUT: set region in its todo if it has one; returns
 *    EXCLUDING with *gen = excl_gen (already planned or durable).
 *  - FILLING: set region in its todo; tells fill.c (dnv_fill_leg_failed)
 *    when reason means the leg is unreachable (anything but WRITE_ERROR
 *    from a channel); returns EXCLUDING with *gen = 0.
 *  - REMOVED (9.5, being removed): returns EXCLUDING with *gen = the
 *    leg-set word's decided generation (the removal raised it to the
 *    generation of the first superblock that carries the removal), so that
 *    a write that still counted the leg healthy is not acknowledged before
 *    that superblock is durable.
 *  - EMPTY: returns EXCLUDING with *gen = 0.
 * gen may be NULL.
 */
int dnv_owner_fail_leg(struct dnv_mirror *m, uint8_t slot, enum dnv_fail_reason reason,
		       int sct, int sc, uint64_t region, uint64_t *gen);

/* Any thread: a channel saw leg IO on slot past the deadline (5.7). The
 * owner resets the leg with spdk_bdev_reset (through the owner channel's
 * leg channel) unless a reset is already in flight, in every run state, so
 * the stuck IO ends and stop/teardown can finish. It fails the leg
 * (DEADLINE) only when the writer is initialized (dnv_sbw_init done) AND the
 * run state is RUNNING or STOPPING; otherwise (create/start writing their
 * first superblock, or frozen, deleting, stopped) it only records the
 * failure for status and resets the leg; an aborted create/start IO then
 * fails the create/start. */
void dnv_owner_report_deadline(struct dnv_mirror *m, uint8_t slot);

/*
 * Owner thread: publish a new leg-set word (RELEASE). If the healthy mask
 * shrinks, the decided generation becomes dnv_sbw_planned_gen(m); if it
 * grows, it becomes max(old, durable gen); otherwise it is kept.
 */
void dnv_owner_publish_legset(struct dnv_mirror *m, uint8_t healthy, uint8_t filling);

/* Owner thread: sbw.last_gen + 1, a lower bound of the generation of the
 * first superblock write that can carry a change made now: every write that
 * starts after the change has this generation or a larger one. Its users
 * compare with "at least" (an exclusion's excl_gen, the leg-set word's
 * decided generation, the wait of a write for its exclusion). */
uint64_t dnv_sbw_planned_gen(struct dnv_mirror *m);

/* Owner thread: the exact generation of the next superblock write
 * (DESIGN 3.2, 6.2 step 2): the lowest generation above sbw.last_gen whose
 * slot is not the slot of the last durable superblock, so that a retry after
 * a failed attempt never overwrites it. Equal to dnv_sbw_planned_gen(m)
 * while no attempt after the durable one failed. */
uint64_t dnv_sbw_next_gen(struct dnv_mirror *m);

/*
 * Owner thread: set up the writer after the create's or start's first
 * superblock is durable on all its targets: durable = *sb, last_gen =
 * sb->generation, durable_gen = sb->generation, leg in_sb flags.
 */
void dnv_sbw_init(struct dnv_mirror *m, const struct dnv_sb *sb);

/*
 * Owner thread: request a superblock write that reflects the current leg
 * states (healthy/failing/out/filling+promoting/removed), resync source and
 * flags. The writer derives every superblock from the in-memory state, so
 * requests merge (DESIGN 6.2 step 1). cb (may be NULL) runs when a
 * superblock started after this request is durable (rc 0), or with rc < 0
 * when the request's own effect was dropped:
 *  - promotion of a filling leg that failed its superblock write (-EIO; the
 *    leg is back to OUT, fill.c decides);
 *  - the mirror froze or is being deleted (-ECANCELED).
 * Failure handling (DESIGN 6.5, 6.4): legs the superblock named healthy
 * that failed its write are failed with dnv_owner_fail_leg(SB_WRITE) and
 * the write is retried, as long as the remaining healthy set shares a leg
 * with the durable healthy set; otherwise the writer is "stuck": nothing is
 * dropped, parked writes stay parked, and the same set is retried every
 * DNV_SB_RETRY_MS until it succeeds or the mirror freezes. Never writes
 * when dnv_writes_forbidden(m).
 * Every request with a cb gets exactly one callback (0, -EIO, -ECANCELED,
 * or -ENODEV before dnv_owner_init / after dnv_owner_fini). A durable
 * result's callbacks run before the next superblock is derived. A promotion
 * request must be made after leg->promoting was set: the first request made
 * after that carries the promotion and is the one that gets -EIO if the
 * promotion is dropped. While the writer is stuck, requests wait (until a
 * retry is durable, or the freeze answers them with -ECANCELED).
 */
void dnv_sbw_request(struct dnv_mirror *m, dnv_sbw_cb cb, void *arg);

/*
 * Owner thread: the orderly-stop superblock (DESIGN 10 step 4), one
 * attempt: only if the writer is idle and dnv_sbw_next_gen(m) ==
 * expected_gen, write the current state with ORDERLY_STOP | SAVED_MAPS and
 * the saved record {term, instance, expected_gen, maps_present}. cb(0) when
 * durable. cb(-EAGAIN) if the writer was busy or the generation moved.
 * cb(-EIO) if it failed on a leg: the failed legs are failed (SB_WRITE) and
 * an ordinary superblock is requested; the caller rewrites the maps on the
 * remaining legs and tries again (10: "the step is repeated on the rest").
 */
void dnv_sbw_write_orderly(struct dnv_mirror *m, uint64_t expected_gen, uint8_t maps_present,
			   dnv_sbw_cb cb, void *arg);

/* Owner thread: true when no superblock write is in flight or pending, the
 * writer is not stuck, no superblock callback is waiting to be delivered,
 * no removed leg's own "removed" copy is being written (its callback closes
 * the leg; DESIGN_ISSUES.md 11), and no leg close of owner.c (REMOVE event,
 * removed leg) is in progress. Stop and teardown wait for it. */
bool dnv_sbw_idle(struct dnv_mirror *m);

/* Owner thread: called by freeze/delete: complete every pending request
 * with -ECANCELED and write nothing more. */
void dnv_sbw_cancel_all(struct dnv_mirror *m);

/* --- barriers and drains (owner thread) --- */

/* Try to raise the barrier of bucket b to type. Returns false if the
 * bucket already has a barrier (any type). SEQ_CST store, 14 rule 1. */
bool dnv_barrier_try_raise(struct dnv_mirror *m, uint32_t b, enum dnv_barrier type);
/* Lower the barrier of bucket b. */
void dnv_barrier_lower(struct dnv_mirror *m, uint32_t b);
/* True when bucket b has drained for its barrier: writes == 0, and also
 * reads == 0 for EQUALIZE. SEQ_CST loads after the raise, 14 rule 1. */
bool dnv_barrier_drained(struct dnv_mirror *m, uint32_t b);

/* Call cb(m, arg) on the owner thread once dnv_barrier_drained(m, b) holds
 * (checked at once and then by the owner poller). */
typedef void (*dnv_owner_cb)(struct dnv_mirror *m, void *arg);
void dnv_barrier_wait_drained(struct dnv_mirror *m, uint32_t b, dnv_owner_cb cb, void *arg);

/* DESIGN 9.2 step 2 / 14 rule 2: advance the epoch and call cb once every
 * write counted in the old epoch has ended. Epoch flips are serialized: a
 * flip requested while another drain runs starts after it. */
void dnv_epoch_flip_and_drain(struct dnv_mirror *m, dnv_owner_cb cb, void *arg);

/* Call cb(m, arg) on the owner thread after ms milliseconds (owner poller). */
void dnv_owner_after_ms(struct dnv_mirror *m, uint64_t ms, dnv_owner_cb cb, void *arg);

/* Owner thread: set up / tear down owner.c state (owner poller, lists).
 * init is called once the owner channel exists; fini after everything
 * stopped (cancels timers and waits, completes nothing). */
int dnv_owner_init(struct dnv_mirror *m);
void dnv_owner_fini(struct dnv_mirror *m);

/* Owner thread: REMOVE (or other) event on a leg descriptor (core.c's
 * dnv_leg_event_cb forwards here). Fails the leg (REMOVE_EVENT), detaches
 * every channel from it, closes the descriptor; the slot stays a member
 * (OUT, or HEALTHY if it was the last healthy leg: then its IO fails and
 * the lease runs out). */
void dnv_owner_leg_removed(struct dnv_mirror *m, uint8_t slot);

/* Event callback given to spdk_bdev_open_ext (owner thread); event_ctx is a
 * struct dnv_leg_evctx. REMOVE on an installed leg -> dnv_owner_leg_removed;
 * REMOVE on a probed descriptor -> probe->removed = true (its user discards
 * it); other events are logged and ignored. */
void dnv_leg_event_cb(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *event_ctx);

/* ================================================================== */
/* dnv_mirror_fill.c                                                   */
/* ================================================================== */

/* Owner thread: set up / tear down fill.c state (buffers are allocated per
 * running loop). */
int dnv_fill_init(struct dnv_mirror *m);
void dnv_fill_fini(struct dnv_mirror *m);

/* Owner thread: start the resync (DESIGN 8) over the regions set in
 * m->unverified | m->failmark, from region 0 (or from_region when resuming
 * a saved resync), with m->resync_source as the source. */
void dnv_resync_start(struct dnv_mirror *m, uint64_t from_region);

/* Any thread: a read found its region unverified; ask the owner to equalize
 * it ahead of the resync (DESIGN 8.3). The read itself is parked by io.c
 * and retried when the region's bits are clear. */
void dnv_equalize_request(struct dnv_mirror *m, uint64_t region);

/* Owner thread: a filling leg became unreachable: stop its fill, put the
 * leg back to OUT (todo kept as its missed map, 9.3), drop the filling bit. */
void dnv_fill_leg_failed(struct dnv_mirror *m, uint8_t slot);

/* Owner thread: the resync source leg slot was excluded; pick the lowest
 * healthy slot as the new source and record it (8.4). */
void dnv_resync_source_lost(struct dnv_mirror *m, uint8_t slot);

/* Owner thread: stop every loop (resync, fills, scrub, equalize) at a
 * region boundary: barriers lowered, IO ended, buffers freed. cb when done. */
void dnv_fill_stop_all(struct dnv_mirror *m, dnv_owner_cb cb, void *arg);

/* Owner thread: resume fills from a clean start's saved positions (10). */
void dnv_fill_resume_saved(struct dnv_mirror *m, const struct dnv_map_positions *pos);

/* --- API used by dnv_mirror_rpc.c (app thread; callbacks on the app thread) --- */
void dnv_api_add_leg(const char *name, const char *bdev, bool wipe, dnv_api_cb cb, void *cb_arg);
void dnv_api_readd_leg(const char *name, const char *bdev, dnv_api_cb cb, void *cb_arg);
void dnv_api_replace_leg(const char *name, const char *old_leg, const char *new_bdev,
			 uint32_t deadline_s, bool wipe, dnv_api_cb cb, void *cb_arg);
void dnv_api_remove_leg(const char *name, const char *leg, dnv_api_cb cb, void *cb_arg);
void dnv_api_fail_leg(const char *name, const char *leg, dnv_api_cb cb, void *cb_arg);
/* token 0: narrow the resync (8.2); otherwise answer the request (9.2).
 * bitmap: region_count bits, bit i = byte i/8 bit i%8 (LSB first). */
void dnv_api_set_data_regions(const char *name, uint64_t token, uint64_t region_count,
			      const uint8_t *bitmap, size_t bitmap_len, dnv_api_cb cb, void *cb_arg);
enum dnv_scrub_action { DNV_SCRUB_START, DNV_SCRUB_STOP, DNV_SCRUB_REPAIR };
void dnv_api_scrub(const char *name, enum dnv_scrub_action action, bool has_rate,
		   uint64_t rate_mib_s, const uint64_t *regions, uint32_t nregions,
		   dnv_api_cb cb, void *cb_arg);

/* ================================================================== */
/* Registry helpers (dnv_mirror_core.c)                                */
/* ================================================================== */

/*
 * App thread: find a mirror by name (NULL if none or being torn down).
 * The pointer stays valid until the app thread returns to its poll loop:
 * a mirror is freed only on the app thread, after a teardown message it
 * sent to the owner came back, so a message the app thread sends to the
 * owner before returning is processed before the teardown (FIFO).
 */
struct dnv_mirror *dnv_mirror_find(const char *name);

/*
 * App thread: run fn on the owner thread of mirror `name`, then deliver
 * (rc, msg) back to the app thread through cb. fn must eventually call
 * dnv_api_done(op, rc, msg) on the owner thread (msg copied).
 */
struct dnv_api_op;
typedef void (*dnv_api_owner_fn)(struct dnv_mirror *m, struct dnv_api_op *op);
struct dnv_api_op {
	struct dnv_mirror	*m;
	dnv_api_owner_fn	fn;
	dnv_api_cb		cb;
	void			*cb_arg;
	struct spdk_thread	*caller;
	int			rc;
	char			msg[512];
	/* request payload, owned by the op, freed after cb */
	char			s1[DNV_MAX_NAME];
	char			s2[DNV_MAX_NAME];
	uint64_t		u1, u2;
	bool			b1, b2;
	void			*data;		/* free()d after cb */
	size_t			data_len;
};
/* Returns the op (already dispatched) or calls cb(-ENODEV) and returns NULL. */
struct dnv_api_op *dnv_api_dispatch(const char *name, dnv_api_owner_fn fn, dnv_api_cb cb,
				    void *cb_arg, void (*fill)(struct dnv_api_op *op, void *ctx),
				    void *ctx);
/* Owner thread: finish an op (sends the result to op->caller). */
void dnv_api_done(struct dnv_api_op *op, int rc, const char *fmt, ...)
__attribute__((format(printf, 3, 4)));

/* Owner thread: slot of a leg named by uuid string or bdev name, or -1. */
int dnv_mirror_find_leg(struct dnv_mirror *m, const char *leg);

/* Owner thread: lowest healthy slot of the leg-set word, or -1. */
int dnv_lowest_healthy(struct dnv_mirror *m);

#ifdef __cplusplus
}
#endif

#endif /* DNV_MIRROR_INTERNAL_H */
