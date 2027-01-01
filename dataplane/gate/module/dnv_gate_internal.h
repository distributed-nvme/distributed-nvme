/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_gate internal interfaces shared by the module's source files.
 *
 *   dnv_gate.c      bdev module, registry, create, attach and its checks,
 *                   the states (suspend, hold on error, resume and replay,
 *                   deadlines, release, base removal), delete, destruct,
 *                   set_mode, set_lease, set_options, shutdown
 *   dnv_gate_io.c   channels, the IO path, the walks over the channels,
 *                   the channel side of a replay, the age cap, reset
 *   dnv_gate_rpc.c  JSON-RPC decoders and handlers, the status JSON,
 *                   dnv_gate_rpc_shutdown()
 *
 * Section references ("DESIGN 5.3") are to gate/design/DESIGN.md.
 *
 * Threads (DESIGN 3):
 *  - "gate thread": SPDK's app thread. RPC handlers, base events (bases are
 *    opened there), the gate poller, every state change, destruct and the
 *    status JSON run there.
 *  - "channel thread": any thread with a gate IO channel. It changes only
 *    its own channel. It reads the gate's published record under the gate's
 *    spinlock (a channel create and every walk visit copy it) and touches
 *    the gate only through atomics and messages to the gate thread.
 */
#ifndef DNV_GATE_INTERNAL_H
#define DNV_GATE_INTERNAL_H

#include "spdk/stdinc.h"
#include "spdk/bdev.h"
#include "spdk/bdev_module.h"
#include "spdk/thread.h"
#include "spdk/queue.h"
#include "spdk/uuid.h"
#include "spdk/json.h"
#include "spdk/log.h"
#include "spdk/nvme_spec.h"

#ifdef __cplusplus
extern "C" {
#endif

/* Log component, registered in dnv_gate.c with
 * SPDK_LOG_REGISTER_COMPONENT(dnv_gate). */
extern struct spdk_log_flag SPDK_LOG_dnv_gate;

#define DNV_GATE_MSG_LEN		256

/* DESIGN 1.11, 15 point 6. */
#define DNV_GATE_SUSPEND_MAX_MS		20000u
#define DNV_GATE_HOLD_MAX_MS		19000u
#define DNV_GATE_HOLD_DEFAULT_MS	10000u
#define DNV_GATE_AGE_CAP_MS		20000u
/* DESIGN 5.7. */
#define DNV_GATE_QUEUE_LIMIT_DEFAULT	1024u
#define DNV_GATE_QUEUE_LIMIT_MAX	65535u
/* DESIGN 5.4: the gate poller and the channels' age pollers. */
#define DNV_GATE_POLL_US		10000u
#define DNV_GATE_AGE_POLL_US		100000u

#define DNV_GATE_BLOCK_SIZE_DEFAULT	4096u

/* DESIGN 6: the key of the READ_MANY_WRITE_SHARED claim every read-write
 * gate takes on its base, the bytes of "dnv_gate". Any non-zero value is a
 * key, and no other module of dnv_tgt takes a shared claim, so gates share
 * a base with each other only. */
#define DNV_GATE_SHARED_CLAIM_KEY	0x646e765f67617465ULL

#define DNV_GATE_ASSERT_APP()		assert(spdk_thread_is_app_thread(NULL))

/* An NVMe status, type and code, in one word (DESIGN 7). */
#define DNV_GATE_ST(sct, sc)		((uint16_t)((((unsigned)(sct)) & 0xffu) << 8 | (((unsigned)(sc)) & 0xffu)))
#define DNV_GATE_SCT(st)		((int)(((unsigned)(st)) >> 8))
#define DNV_GATE_SC(st)			((int)(((unsigned)(st)) & 0xffu))
#define DNV_GATE_ST_ANA_INACCESSIBLE	DNV_GATE_ST(SPDK_NVME_SCT_PATH, \
					    SPDK_NVME_SC_ASYMMETRIC_ACCESS_INACCESSIBLE)
#define DNV_GATE_ST_INTERNAL_ERROR	DNV_GATE_ST(SPDK_NVME_SCT_GENERIC, \
					    SPDK_NVME_SC_INTERNAL_DEVICE_ERROR)
#define DNV_GATE_ST_SUCCESS		DNV_GATE_ST(SPDK_NVME_SCT_GENERIC, SPDK_NVME_SC_SUCCESS)
/* What a hold on no-space fails its queue with at its deadline (DESIGN 5.2). */
#define DNV_GATE_ST_CAPACITY_EXCEEDED	DNV_GATE_ST(SPDK_NVME_SCT_GENERIC, \
					    SPDK_NVME_SC_CAPACITY_EXCEEDED)

/* ------------------------------------------------------------------ */
/* Objects (DESIGN 3)                                                  */
/* ------------------------------------------------------------------ */

/* DESIGN 5. */
enum dnv_gate_state {
	DNV_GATE_NO_BASE = 0,
	DNV_GATE_ACTIVE,
	DNV_GATE_HELD,
	DNV_GATE_SUSPENDING,
	DNV_GATE_SUSPENDED,
	DNV_GATE_RESUMING,
	DNV_GATE_RELEASING,
};

/* DESIGN 1.7. */
enum dnv_gate_mode {
	DNV_GATE_MODE_PASS = 0,
	DNV_GATE_MODE_FAIL_ALL,
	DNV_GATE_MODE_FAIL_WRITES,
};

/* DESIGN 3: what a channel does with an IO that passed the lease and the
 * mode. */
enum dnv_gate_admit {
	DNV_GATE_ADMIT_PASS = 0,
	DNV_GATE_ADMIT_QUEUE,
};

/* DESIGN 1.5. */
enum dnv_gate_action {
	DNV_GATE_ACTION_RESUME = 0,
	DNV_GATE_ACTION_FAIL,
};

enum dnv_gate_reason {
	DNV_GATE_REASON_SUSPEND = 0,
	DNV_GATE_REASON_ERROR,
	DNV_GATE_REASON_BASE_REMOVED,
	DNV_GATE_REASON_NO_SPACE,
};

/*
 * The published record (DESIGN 3): written by the gate thread under the
 * gate's spinlock, copied by a channel at its create and at every walk
 * visit. A channel never reads the gate's copy outside the lock.
 */
struct dnv_gate_pub {
	struct spdk_bdev_desc	*desc;		/* the base for new base channels, or NULL */
	struct spdk_bdev	*bdev;
	uint32_t		admit;		/* enum dnv_gate_admit */
	uint32_t		mode;		/* enum dnv_gate_mode */
	uint16_t		mode_st;	/* the mode's status (fail_all, fail_writes) */
	uint16_t		end_st;		/* a base error with hold_ok clear (DESIGN 4) */
	uint16_t		over_st;	/* the hold's fail status (DESIGN 5.7) */
	bool			hold_ok;
	bool			hold_on_error;
	bool			hold_on_no_space;
	uint32_t		queue_limit;
	const volatile int	*lease;		/* NULL: no lease */
	const volatile uint64_t	*lease_until;	/* the lease's expiry; NULL when lease is */
	/* The generation of the last resume's R1, published when R1 starts;
	 * a channel copies it at its create only (DESIGN 5.2). */
	uint64_t		r1_gen;
};

/* An open base (DESIGN 6). The address is the event context of its
 * descriptor; it is freed right after the close. */
struct dnv_gate_base {
	struct dnv_gate		*g;
	struct spdk_bdev_desc	*desc;
	struct spdk_bdev	*bdev;
	char			*name;
	struct spdk_uuid	uuid;
	bool			read_only;
	bool			removed;	/* REMOVE seen */
};

/* The first base error of a hold and how many followed (DESIGN 5.2, 8). */
struct dnv_gate_error {
	bool			valid;
	int			status;		/* enum spdk_bdev_io_status */
	uint8_t			sct;
	uint8_t			sc;
	uint8_t			io_type;
	uint64_t		offset_blocks;
	uint64_t		num_blocks;
	uint64_t		count;
};

/* A hold (DESIGN 5.2, 5.4): every hold has a deadline and an action. */
struct dnv_gate_hold {
	bool			active;
	enum dnv_gate_reason	reason;
	uint64_t		since;		/* ticks */
	uint64_t		deadline;	/* ticks */
	enum dnv_gate_action	action;
	uint16_t		fail_st;	/* action fail: the status */
	bool			fired;		/* the deadline's action ran */
	struct dnv_gate_error	error;
};

/* Status counters (DESIGN 8): relaxed atomics, any thread. */
struct dnv_gate_counters {
	uint64_t		suspends;
	uint64_t		holds;
	uint64_t		holds_no_space;
	uint64_t		replayed;
	uint64_t		failed_deadline;
	uint64_t		failed_age;
	uint64_t		failed_reset;
	uint64_t		failed_lease;
	uint64_t		failed_release;
	uint64_t		overflowed;
};

struct dnv_gate_walk;
struct dnv_gate_rsm;

/* Result of an operation for its caller (the RPC layer). */
struct dnv_gate_answer {
	uint64_t		queued;		/* suspend */
	uint64_t		drain_ms;	/* suspend */
	uint64_t		replayed;	/* resume */
	bool			lost;		/* set_lease */
};

/*
 * Callback of every asynchronous call (attach, suspend, resume, set_mode,
 * set_lease, set_options, delete), on the gate thread, exactly once,
 * possibly before the call returns. msg: NULL or a text for an error; it
 * lives only during the call. ans: the result, NULL on error.
 */
typedef void (*dnv_gate_cb)(void *cb_arg, int rc, const char *msg,
			    const struct dnv_gate_answer *ans);

/* A delete that waits for the gate to be gone (DESIGN 5.5). */
struct dnv_gate_waiter {
	dnv_gate_cb			cb;
	void				*cb_arg;
	TAILQ_ENTRY(dnv_gate_waiter)	link;
};

/* ------------------------------------------------------------------ */
/* Walks (dnv_gate_io.c; DESIGN 3 "Publish, then walk")                 */
/* ------------------------------------------------------------------ */

enum dnv_gate_walk_kind {
	DNV_GATE_WALK_SYNC = 0,	/* copy the published record only */
	DNV_GATE_WALK_BASE,	/* take a base channel where there is none (attach, R0, call-off) */
	DNV_GATE_WALK_DRAIN,	/* put the base channel once the IO at the base ended (5.1) */
	DNV_GATE_WALK_R1,	/* collect the held IO for a replay (5.3) */
	DNV_GATE_WALK_R3,	/* end a replay: re-admit what queued since R1 */
	DNV_GATE_WALK_FAIL,	/* fail held IO with a status */
	DNV_GATE_WALK_RELEASE,	/* fail held IO with a status, then drain (5.5) */
	DNV_GATE_WALK_RESET,	/* fail held IO with ABORTED (5.6) */
	DNV_GATE_WALK_MODE,	/* fail the held IO the mode fails (set_mode) */
	DNV_GATE_WALK_COUNT,	/* sum the IO in flight (get) */
};

struct dnv_gate_walk;
typedef void (*dnv_gate_walk_done)(struct dnv_gate_walk *w);

/*
 * A walk over every channel of a gate. A transition's walks are parts of
 * the gate (a drain's, a release's, a hold deadline's fail walk) or of the
 * running resume (R0, R1, R3, the call-off), so that no transition
 * allocates memory once it has started (DESIGN 3); such an object is
 * embedded, and busy from its start to its end. Every other walk is
 * allocated and freed at its end.
 */
struct dnv_gate_walk {
	struct dnv_gate			*g;
	enum dnv_gate_walk_kind		kind;
	bool				embedded;	/* part of the gate or of its resume */
	bool				busy;		/* embedded: started and not yet ended */
	uint16_t			st;		/* FAIL, RELEASE: the status */
	uint64_t			*counter;	/* FAIL, RELEASE: counted failures */
	uint64_t			drain_id;	/* DRAIN, RELEASE */
	bool				drain;		/* RELEASE: drain too */
	uint64_t			sum;		/* COUNT */
	uint64_t			last_seq;	/* a replay run */
	struct spdk_bdev_io		*reset_io;	/* RESET: the reset */
	struct spdk_thread		*reset_thread;
	dnv_gate_walk_done		done;
	void				*arg;
	dnv_gate_cb			cb;		/* for the caller of the walk */
	void				*cb_arg;
};

struct dnv_gate {
	struct spdk_bdev		bdev;		/* ctxt = this; the io_device is this */
	char				*name;
	uint32_t			block_size;
	uint64_t			num_blocks;

	/* Gate thread only. */
	enum dnv_gate_state		state;
	bool				attaching;	/* an attach's walk runs */
	/* A hold message during the attach's walk, acted on at its end
	 * (DESIGN 5.2): an error other than no-space seen (attach_kept_error,
	 * its first in attach_error) begins a hold on error, else the no-space
	 * one (attach_no_space_error) a hold on no-space. */
	bool				attach_kept;
	bool				attach_kept_error;
	struct dnv_gate_error		attach_error;
	struct dnv_gate_error		attach_no_space_error;
	bool				deleting;	/* delete or destruct started */
	bool				destructing;	/* the bdev layer called destruct */
	bool				unregistering;	/* spdk_bdev_unregister called */
	bool				io_device_gone;
	bool				release_pending;	/* delete or shutdown during a transition */
	bool				remove_pending;	/* REMOVE of the base during a transition */
	struct dnv_gate_base		*base;		/* the open base, or NULL */
	struct dnv_gate_base		*old;		/* resuming: the old base being drained */
	/* The base a suspended gate closed (DESIGN 5.3, 5.4): reopened by name,
	 * with the same UUID. */
	char				*last_name;
	struct spdk_uuid		last_uuid;
	bool				last_read_only;

	uint32_t			mode;
	uint16_t			mode_st;
	bool				mode_by_deadline;	/* DESIGN 5.4, the held row */
	uint32_t			mode_before;	/* restored when the deadline's mode ends */
	uint16_t			mode_st_before;

	bool				hold_on_error;
	bool				hold_on_no_space;	/* DESIGN 1.9 */
	uint32_t			hold_deadline_ms;
	uint8_t				hold_sc;
	uint32_t			queue_limit;

	char				*lease_group;
	uint64_t			lease_term;
	const volatile int		*lease;
	const volatile uint64_t		*lease_until;	/* the lease's expiry (DESIGN 4) */
	bool				lease_walked;	/* the held IO got 3/0x02 (DESIGN 5.4) */

	struct dnv_gate_hold		hold;
	struct spdk_poller		*poller;	/* the gate poller (DESIGN 5.4) */

	/* The drain of 5.1. */
	bool				drain_running;
	uint32_t			drain_id;
	void				(*drain_done)(struct dnv_gate *g);

	/* A suspend waiting for its drain (DESIGN 5.1). */
	dnv_gate_cb			suspend_cb;
	void				*suspend_arg;
	uint64_t			suspend_start;

	struct dnv_gate_rsm		*rsm;		/* the running resume (DESIGN 5.3) */
	uint64_t			resume_gen;	/* one more for each resume's R1 */
	void				(*release_walked)(struct dnv_gate *g);	/* delete */

	uint32_t			walks;		/* walks running */
	/* The walks of a drain, of a release and of a hold deadline's fail
	 * (DESIGN 3). One of a kind runs at a time but for a race a destroyed
	 * channel allows (dnv_gate.c, gate_walk_obj): a site that finds its
	 * object busy allocates one instead. */
	struct dnv_gate_walk		drain_walk;
	struct dnv_gate_walk		release_walk;
	struct dnv_gate_walk		deadline_walk;
	TAILQ_HEAD(, dnv_gate_waiter)	delete_waiters;
	TAILQ_ENTRY(dnv_gate)		link;

	/* The published record (DESIGN 3). */
	struct spdk_spinlock		lock;
	struct dnv_gate_pub		pub;

	/* Atomics shared by all threads (DESIGN 3). */
	uint64_t			next_seq;
	uint32_t			queued;
	/* The drain's id (bits 32-63, the low bits of drain_id) and count
	 * (bits 0-31): a channel counts itself in only while the id is the
	 * running drain's, so a "drained" of an abandoned drain is ignored
	 * (DESIGN 5.1). */
	uint64_t			drain_word;
	struct dnv_gate_counters	cnt;
};

/* Where a gate IO is (dnv_gate_io.where). */
enum dnv_gate_where {
	DNV_GATE_IO_NONE = 0,
	DNV_GATE_IO_BASE,	/* at the base */
	DNV_GATE_IO_RETRY,	/* waiting for a base bdev_io (-ENOMEM) */
	DNV_GATE_IO_QUEUE,	/* held, in the channel's queue */
	DNV_GATE_IO_REPLAY,	/* held, collected by a resume (R1) */
};

/* Per gate IO (driver_ctx; DESIGN 3: far smaller than the mirror's). */
struct dnv_gate_io {
	struct dnv_gate_channel		*ch;
	uint64_t			seq;		/* arrival order of held IO */
	uint64_t			arrival;	/* ticks, kept through every hold */
	TAILQ_ENTRY(dnv_gate_io)	link;
	uint8_t				where;		/* enum dnv_gate_where */
};

TAILQ_HEAD(dnv_gate_io_list, dnv_gate_io);

/* A gate IO channel (DESIGN 3). Only its own thread touches it. */
struct dnv_gate_channel {
	struct dnv_gate			*g;
	struct dnv_gate_pub		pub;		/* the copy */
	struct spdk_io_channel		*base_ch;	/* NULL without a base */
	struct spdk_bdev_desc		*base_desc;	/* the descriptor base_ch belongs to */
	struct spdk_bdev		*base_bdev;
	uint64_t			inflight;	/* at the base, retry included */
	bool				self_hold;	/* a base error queued here (DESIGN 4, step 5) */
	bool				draining;
	uint64_t			drain_id;
	bool				replaying;	/* between the visits of R1 and R3 */
	/* resume_gen of the last R1 that visited it, or, for a channel created
	 * later, the one published at its create (DESIGN 5.2). */
	uint64_t			r1_gen;
	bool				wait_queued;
	struct spdk_bdev_io_wait_entry	wait;		/* one per channel (DESIGN 3) */
	struct dnv_gate_io_list		retry;
	struct dnv_gate_io_list		queue;
	struct dnv_gate_io_list		replay;
	uint32_t			nheld;		/* queue + replay */
	struct spdk_io_channel		*r1_ref;	/* R1's reference (DESIGN 5.3) */
	struct dnv_gate_walk		*run_ack;	/* a replay run whose ack waits */
	struct spdk_poller		*age_poller;
	/* A hold message that could not be allocated (DESIGN 3): its error,
	 * the channel's r1_gen and its kind, sent again by the age poller
	 * while the channel holds IO. */
	bool				hold_unsent;
	struct dnv_gate_error		unsent_error;
	uint64_t			unsent_gen;
	bool				unsent_no_space;
};

/* ------------------------------------------------------------------ */
/* Resume and replay (DESIGN 5.3)                                       */
/* ------------------------------------------------------------------ */

/* A replay run (DESIGN 5.3, R2): consecutive seq on one channel. */
struct dnv_gate_run_ent {
	uint64_t		seq;
	struct spdk_io_channel	*ch;
};

/* A running resume (DESIGN 5.3). */
struct dnv_gate_rsm {
	dnv_gate_cb		cb;
	void			*cb_arg;
	struct dnv_gate_run_ent	*ents;		/* R1's collection, sorted for R2 */
	size_t			nents;
	size_t			cap;
	size_t			pos;		/* R2: the next run starts here */
	uint64_t		replayed;
	bool			alloc_failed;
	bool			r1_started;	/* R1's generation is published (DESIGN 5.2) */
	bool			kept_hold;	/* a hold message during the replay */
	bool			kept_error_seen;	/* one of an error other than no-space */
	struct dnv_gate_error	kept_error;
	struct dnv_gate_error	kept_no_space_error;
	bool			draining_old;	/* the old base drains (a deadline applies) */
	bool			from_suspending;	/* a call-off: the suspend already answered */
	/* The walk of R0, R1, R3 and the call-off: they run one after the
	 * other, each started in the done of the one before it or first. */
	struct dnv_gate_walk	walk;
};

/* Gate thread. A walk of kind over every channel of g (NULL without
 * memory); the caller fills its other fields, then starts it. done(w) runs
 * on the gate thread at its end, then w is freed. The published record is
 * written before the start. */
struct dnv_gate_walk *dnv_gate_walk_new(struct dnv_gate *g, enum dnv_gate_walk_kind kind,
					dnv_gate_walk_done done);
/* Gate thread. The same on an embedded object, which must not be busy:
 * zeroed and set; busy until its end, which does not free it. done(w) may
 * start the same object again or free what holds it: nothing touches w
 * after done. */
void dnv_gate_walk_init(struct dnv_gate_walk *w, struct dnv_gate *g, enum dnv_gate_walk_kind kind,
			dnv_gate_walk_done done);
void dnv_gate_walk_start(struct dnv_gate_walk *w);

/* calloc(1, size), for the module's walks, resumes and messages. */
void *dnv_gate_zalloc(size_t size);
#ifdef SPDK_UNIT_TEST
/* Unit tests only: the next that many calls of dnv_gate_zalloc answer NULL. */
extern int g_dnv_gate_ut_alloc_fail;
#endif

/* Gate thread. R2: send the run starting at rsm->pos to its channel's
 * thread; the ack calls dnv_gate_run_acked(g) on the gate thread. */
int dnv_gate_run_send(struct dnv_gate *g, uint64_t last_seq, struct spdk_io_channel *ch);
void dnv_gate_run_acked(struct dnv_gate *g);

/* Channel thread -> gate thread messages (dnv_gate.c). */
struct dnv_gate_hold_msg {
	struct dnv_gate		*g;
	struct dnv_gate_error	error;
	uint64_t		r1_gen;		/* the channel's r1_gen when the IO failed */
	bool			no_space;	/* the base answered no-space (DESIGN 5.2) */
};
void dnv_gate_on_hold(void *arg);		/* struct dnv_gate_hold_msg, freed there */
void dnv_gate_drain_msg(void *arg);		/* the gate: a drain's count reached 0 */
void dnv_gate_walk_finished(struct dnv_gate *g);

/* The drain word (any thread). ref: count one more in drain id, false if
 * that drain is no longer the running one. unref: one less; true when the
 * count reached 0. */
static inline bool
dnv_gate_drain_ref(struct dnv_gate *g, uint32_t id)
{
	uint64_t w = __atomic_load_n(&g->drain_word, __ATOMIC_ACQUIRE);

	do {
		if ((uint32_t)(w >> 32) != id) {
			return false;
		}
	} while (!__atomic_compare_exchange_n(&g->drain_word, &w, w + 1, false, __ATOMIC_ACQ_REL,
					      __ATOMIC_ACQUIRE));
	return true;
}

static inline bool
dnv_gate_drain_unref(struct dnv_gate *g, uint32_t id)
{
	uint64_t w = __atomic_load_n(&g->drain_word, __ATOMIC_ACQUIRE);

	do {
		if ((uint32_t)(w >> 32) != id || (w & 0xffffffffu) == 0) {
			return false;
		}
	} while (!__atomic_compare_exchange_n(&g->drain_word, &w, w - 1, false, __ATOMIC_ACQ_REL,
					      __ATOMIC_ACQUIRE));
	return ((w - 1) & 0xffffffffu) == 0;
}

/* Channel side (dnv_gate_io.c). */
int dnv_gate_ch_create(void *io_device, void *ctx_buf);
void dnv_gate_ch_destroy(void *io_device, void *ctx_buf);
void dnv_gate_submit_request(struct spdk_io_channel *ch, struct spdk_bdev_io *bdev_io);
bool dnv_gate_io_type_supported(void *ctx, enum spdk_bdev_io_type type);
struct spdk_io_channel *dnv_gate_get_io_channel(void *ctx);
int dnv_gate_get_ctx_size(void);

/* The IO types a mode fails (DESIGN 4 step 3). */
bool dnv_gate_mode_fails(uint32_t mode, enum spdk_bdev_io_type type);

/*
 * The values of the mirror's lease flag (mirror/module/include/dnv_mirror.h):
 * 0 held, and a mirror of the group runs; 1 lost, for ever; 2 held, but no
 * mirror of the group runs ("not serving"). The gate treats any value but 0
 * and 2 as lost. Lost fails every IO with 3/0x02 (DESIGN 4 step 1). Not
 * serving fails with 3/0x02 an IO that would go to the base, as with no base,
 * and leaves an IO that queues queued, to be checked again at its replay; a
 * base error is held as usual; the poller's walk, its latch, the answer of
 * set_lease and the status "lost" act on lost only.
 *
 * The lease's expiry (dnv_mirror_lease_valid_until), a tick: with the flag
 * at 0, an IO bound for the base and an IO that comes back from it fail with
 * 3/0x02 once spdk_get_ticks() reaches it. A success from the base completes
 * with success only while the flag reads 0 and the expiry is ahead (DESIGN
 * 4), so the gate completes no IO with success after the lease ended, nor
 * while the flag reads 1 or 2. With 0 and a live lease the IO path reads the
 * flag, the expiry and the clock.
 */
#define DNV_GATE_LEASE_NOT_SERVING	2

static inline bool
dnv_gate_flag_lost(int v)
{
	return v != 0 && v != DNV_GATE_LEASE_NOT_SERVING;
}

/* The flag's value (0 for a NULL flag: no lease). */
int dnv_gate_lease_read(const volatile int *flag);
/* The lease's expiry has come: spdk_get_ticks() is at or past *until (false
 * for a NULL expiry: no lease). */
bool dnv_gate_lease_expired(const volatile uint64_t *until);
/* The lease is lost (a NULL flag is a held lease). */
bool dnv_gate_lease_lost(const volatile int *flag);

/* Gate thread: publish (under the spinlock). */
void dnv_gate_publish(struct dnv_gate *g);

static inline void
dnv_gate_cnt_inc(uint64_t *c)
{
	__atomic_fetch_add(c, 1, __ATOMIC_RELAXED);
}

static inline uint64_t
dnv_gate_cnt_get(const uint64_t *c)
{
	return __atomic_load_n(c, __ATOMIC_RELAXED);
}

static inline uint32_t
dnv_gate_queued(const struct dnv_gate *g)
{
	return __atomic_load_n(&g->queued, __ATOMIC_RELAXED);
}

/* ------------------------------------------------------------------ */
/* dnv_gate.c                                                          */
/* ------------------------------------------------------------------ */

extern struct spdk_bdev_module dnv_gate_if;

struct dnv_gate_create_args {
	const char		*name;
	uint64_t		num_blocks;
	uint32_t		block_size;	/* 0: 4096 */
	bool			has_uuid;
	struct spdk_uuid	uuid;
	const char		*base;		/* NULL: no base */
	bool			has_hold_on_error;
	bool			hold_on_error;
	bool			has_hold_on_no_space;
	bool			hold_on_no_space;
	uint32_t		hold_deadline_ms;	/* 0: the default */
	bool			has_hold_sc;
	uint32_t		hold_sc;
	uint32_t		queue_limit;	/* 0: the default */
	const char		*lease_group;	/* NULL: no lease */
	uint64_t		lease_term;
};

/* Gate thread. Creates and registers a gate (DESIGN 1.1, 8). On success
 * *out is the gate and 0 is returned; else a negative errno and msg. */
int dnv_gate_create(const struct dnv_gate_create_args *args, struct dnv_gate **out,
		    char *msg, size_t msg_len);

struct dnv_gate_opts {
	bool		has_hold_on_error;
	bool		hold_on_error;
	bool		has_hold_on_no_space;
	bool		hold_on_no_space;
	bool		has_hold_deadline_ms;
	uint32_t	hold_deadline_ms;
	bool		has_hold_sc;
	uint32_t	hold_sc;
	bool		has_queue_limit;
	uint32_t	queue_limit;
};

/* Gate thread; each calls cb exactly once (DESIGN 8). */
void dnv_gate_delete(const char *name, dnv_gate_cb cb, void *cb_arg);
void dnv_gate_attach(const char *name, const char *base, bool read_only, dnv_gate_cb cb,
		     void *cb_arg);
/* has_action false or has_status false where the action needs one: -EINVAL. */
void dnv_gate_suspend(const char *name, uint32_t deadline_ms, bool has_action,
		      enum dnv_gate_action action, bool has_status, uint32_t sct, uint32_t sc,
		      dnv_gate_cb cb, void *cb_arg);
/* base NULL: the old base; read_only < 0: as before. */
void dnv_gate_resume(const char *name, const char *base, int read_only, dnv_gate_cb cb,
		     void *cb_arg);
void dnv_gate_set_mode(const char *name, enum dnv_gate_mode mode, bool has_status, uint32_t sct,
		       uint32_t sc, dnv_gate_cb cb, void *cb_arg);
void dnv_gate_set_lease(const char *name, const char *group, uint64_t term, bool clear,
			dnv_gate_cb cb, void *cb_arg);
void dnv_gate_set_options(const char *name, const struct dnv_gate_opts *opts, dnv_gate_cb cb,
			  void *cb_arg);

/* Gate thread: the IO in flight at the base, summed over the channels by a
 * walk; cb(cb_arg, g, sum) on the gate thread; g is alive during the call.
 * Returns -ENOMEM, or -ENODEV once the gate's io_device is unregistered (a
 * delete's last step), without calling cb. */
typedef void (*dnv_gate_count_cb)(void *cb_arg, struct dnv_gate *g, uint64_t in_flight);
int dnv_gate_count_in_flight(struct dnv_gate *g, dnv_gate_count_cb cb, void *cb_arg);

/* Gate thread: release every gate (DESIGN 5.5, shutdown); no hold starts
 * afterwards. */
void dnv_gate_shutdown_all(void);
bool dnv_gate_shutting_down(void);

struct dnv_gate *dnv_gate_find(const char *name);
struct dnv_gate *dnv_gate_first(void);
struct dnv_gate *dnv_gate_next(struct dnv_gate *g);

const char *dnv_gate_state_str(const struct dnv_gate *g);
const char *dnv_gate_mode_str(uint32_t mode);
const char *dnv_gate_reason_str(enum dnv_gate_reason reason);

/* ------------------------------------------------------------------ */
/* dnv_gate_rpc.c                                                      */
/* ------------------------------------------------------------------ */

/* Gate thread. The fields of the status object (DESIGN 8), written into an
 * object the caller opened; in_flight < 0 writes null. */
void dnv_gate_write_status_fields(struct spdk_json_write_ctx *w, const struct dnv_gate *g,
				  int64_t in_flight);

#ifdef __cplusplus
}
#endif

#endif /* DNV_GATE_INTERNAL_H */
