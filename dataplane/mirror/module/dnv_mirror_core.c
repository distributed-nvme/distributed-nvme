/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_mirror core: the bdev module and its owner threads (DESIGN 6.1), the
 * mirror registry and the app <-> owner API plumbing, leg probe / install /
 * close, create (7.1), start and forced start (7.2-7.4), the orderly stop
 * with its saved maps (3.4, 10), freeze (11.3), delete and destruct, the
 * lease check and lease loss (11; the lease objects are in
 * dnv_mirror_lease.c), status snapshots (13) and the superblock read of
 * any bdev (13, dnv_mirror_read_superblock).
 *
 * Teardown and memory: a mirror is freed only on the app thread, after it
 * left the registry AND a message sent to its owner thread after that came
 * back ("flush"). Every message another thread sends to a mirror it found in
 * the registry (lease loss, dnv_api_freeze, fini_start), and every message
 * the app thread sends to an owner before returning to its poll loop, is
 * therefore processed before the mirror is freed (an SPDK thread's message
 * ring is FIFO). Status gathering, which spans several poll-loop
 * iterations, pins the mirrors it visits.
 */

#include "dnv_mirror_internal.h"

#include "spdk/json.h"
#include "spdk/string.h"
#include "spdk/util.h"

#include <pthread.h>

SPDK_LOG_REGISTER_COMPONENT(dnv_mirror)

#define DNV_CORE_POLL_US	1000u	/* core waits: stop phases, teardown */
#define DNV_MAP_IO_BLOCKS	32u	/* saved-map IO: up to 128 KiB per leg IO */
#define DNV_STOP_MAX_ROUNDS	16	/* saved maps + orderly superblock attempts */
#define DNV_LEASE_MIN_POLL_MS	10u
#define DNV_PROBE_BYTES		(2u * DNV_MIRROR_SB_SIZE)	/* both superblock slots */
#define DNV_PROBE_BLOCKS	(DNV_PROBE_BYTES / DNV_MIRROR_BLOCK_SIZE)
#define DNV_MAP_AREA_BLOCK0	(DNV_MIRROR_MAP_AREA_OFFSET / DNV_MIRROR_BLOCK_SIZE)
#define DNV_MAP_POSITIONS_RUN	DNV_MIRROR_MAP_COUNT	/* run index of the positions block */

#define DNV_ASSERT_OWNER(m)	assert(spdk_get_thread() == (m)->owner_thread)
#define DNV_ASSERT_APP()	assert(spdk_thread_is_app_thread(NULL))

/* ------------------------------------------------------------------ */
/* Private state                                                        */
/* ------------------------------------------------------------------ */

/* Saved-map read at a clean start (DESIGN 3.4, 7.2 step 8). */
struct dnv_mapread {
	struct dnv_map_key	key;
	uint8_t			maps_present;
	uint8_t			slot;		/* healthy leg read from */
	uint64_t		bpm;		/* blocks per map */
	void			*buf;
	int			run;		/* 0..4 maps, 5 positions */
	uint64_t		blk;
	uint64_t		n;
	struct dnv_bitmap	*maps[DNV_MIRROR_MAP_COUNT];
};

/* A create or start in progress (app -> owner -> app). */
struct dnv_cs_ctx {
	struct dnv_mirror		*m;
	bool				is_start;
	struct dnv_create_req		creq;
	struct dnv_start_req		sreq;
	dnv_api_cb			cb;
	void				*cb_arg;
	int				nlegs;
	int				next;
	const char			*leg_names[DNV_MIRROR_MAX_SLOTS];
	struct dnv_leg_probe		*probes[DNV_MIRROR_MAX_SLOTS];
	int				rc;
	char				msg[512];
	bool				has_okmsg;
	char				okmsg[512];
	/* A start submitted a superblock write (set just before its first
	 * dnv_batch_go, nowhere else): its error answers then lack
	 * DNV_START_UNWRITTEN. */
	bool				wrote;

	/* create */
	struct dnv_sb			sb;

	/* start */
	struct dnv_start_leg		sl[DNV_MIRROR_MAX_SLOTS];
	struct dnv_start_result		res;
	bool				full_resync;
	bool				resume_resync;
	bool				resync_if_no_maps;
	uint64_t			resync_from;
	int				resync_source;
	bool				have_pos;
	struct dnv_map_positions	pos;
	struct dnv_mapread		*mr;
};

/* An orderly stop in progress (DESIGN 10), owner thread. */
struct dnv_stop_ctx {
	struct dnv_mirror		*m;
	struct dnv_api_op		*op;
	struct spdk_poller		*poller;
	void				(*idle_next)(struct dnv_stop_ctx *sc);
	int				rounds;
	void				*buf;
	size_t				buf_align;
	struct dnv_map_key		key;
	uint8_t				maps_present;
	uint8_t				targets;
	uint64_t			bpm;
	struct dnv_map_positions	pos;
	int				run;
	uint64_t			blk;
	uint64_t			n;
};

/* Lease probe buffer of one slot (DESIGN 11.1). Never leg->sb_buf. */
struct dnv_lprobe {
	void		*buf;
	size_t		align;
};

struct dnv_core {
	struct dnv_mirror	*m;

	/* App thread only. */
	bool			in_registry;
	bool			visible;	/* registered: dnv_mirror_find may return it */
	bool			torn_down;	/* delete / stop-unregister / destruct started */
	bool			destructing;	/* bdev destruct called: destruct_done owed */
	bool			released;	/* teardown done; freed when unpinned */
	int			pins;		/* status gathering in progress */

	/* Handed between app and owner by messages (never used concurrently). */
	struct dnv_cs_ctx	*cctx;		/* create/start whose reply is pending */

	/* Owner thread only. */
	bool			owner_inited;
	bool			fill_inited;
	bool			sbw_inited;
	bool			teardown;
	uint8_t			required_alignment;
	uint64_t		lease_ticks;
	bool			lease_counted;	/* in m->lease's running count (dnv_run_state_set) */
	uint32_t		core_ios;	/* core leg IO in flight on the owner channel */
	uint64_t		stuck_seen;	/* tick the lease check first saw sbw.stuck */
	/* A writer that makes no progress (dnv_sb_busy_ticks/_held_ticks). */
	uint64_t		busy_seen;	/* fallback start tick of the write in flight */
	uint64_t		busy_seen_writes; /* m->sbw.writes when busy_seen was taken */
	uint64_t		held_since;	/* tick decided gen was first seen > durable gen */
	uint64_t		held_durable;	/* durable gen at held_since */
	struct spdk_poller	*lease_poller;
	struct spdk_poller	*td_poller;
	struct dnv_stop_ctx	*stop;
	struct dnv_lprobe	lprobe[DNV_MIRROR_MAX_SLOTS];
};

static inline struct dnv_core *
dnv_core(const struct dnv_mirror *m)
{
	return m->core_priv;
}

/* Registry of every mirror object, created until freed. */
static pthread_mutex_t g_registry_mutex = PTHREAD_MUTEX_INITIALIZER;
static TAILQ_HEAD(, dnv_mirror) g_mirrors = TAILQ_HEAD_INITIALIZER(g_mirrors);

/* Owner threads (DESIGN 6.1). */
static struct spdk_thread *g_owner_threads[DNV_DEFAULT_OWNER_THREADS];
static int g_num_owner_threads;
static uint32_t g_next_owner;

/* App thread: mirror objects allocated and not yet freed, and whether
 * module_fini waits for them (async_fini) before the owner threads exit. */
static uint32_t g_live_mirrors;
static bool g_fini_pending;

static void dnv_module_maybe_fini_done(void);

static char g_product_name[] = "dnv_mirror";

static const struct spdk_bdev_fn_table g_dnv_fn_table;

/* ------------------------------------------------------------------ */
/* Small helpers                                                        */
/* ------------------------------------------------------------------ */

static uint64_t
dnv_wall_ms(void)
{
	struct timespec ts;

	clock_gettime(CLOCK_REALTIME, &ts);
	return (uint64_t)ts.tv_sec * 1000u + (uint64_t)ts.tv_nsec / 1000000u;
}

/* Run fn(arg) from the current thread's message loop (synchronously only if
 * the message cannot be queued). */
static void
dnv_defer(spdk_msg_fn fn, void *arg)
{
	if (spdk_thread_send_msg(spdk_get_thread(), fn, arg) != 0) {
		fn(arg);
	}
}

static void
dnv_send_app(spdk_msg_fn fn, void *arg)
{
	int rc = spdk_thread_send_msg(spdk_thread_get_app_thread(), fn, arg);

	if (rc != 0) {
		SPDK_ERRLOG("cannot message the app thread: %s\n", spdk_strerror(-rc));
	}
}

void
dnv_owner_send(struct dnv_mirror *m, spdk_msg_fn fn, void *arg)
{
	int rc = spdk_thread_send_msg(m->owner_thread, fn, arg);

	if (rc != 0) {
		SPDK_ERRLOG("mirror %s: cannot message its owner thread: %s\n", m->name,
			    spdk_strerror(-rc));
	}
}

uint64_t
dnv_ms_to_ticks(uint64_t ms)
{
	uint64_t hz = spdk_get_ticks_hz();

	if (hz != 0 && ms > UINT64_MAX / hz) {
		return UINT64_MAX;
	}
	return ms * hz / 1000u;
}

static uint64_t
dnv_ticks_to_ms(uint64_t ticks)
{
	uint64_t hz = spdk_get_ticks_hz();

	if (hz == 0) {
		return 0;
	}
	if (ticks > UINT64_MAX / 1000u) {
		return ticks / hz * 1000u;
	}
	return ticks * 1000u / hz;
}

static const char *const g_fail_reason_str[] = {
	[DNV_FAIL_NONE] = "none",
	[DNV_FAIL_WRITE_ERROR] = "write_error",
	[DNV_FAIL_READ_ERROR] = "read_error",
	[DNV_FAIL_DEADLINE] = "deadline",
	[DNV_FAIL_REMOVE_EVENT] = "remove_event",
	[DNV_FAIL_NO_CHANNEL] = "no_channel",
	[DNV_FAIL_RPC] = "rpc",
	[DNV_FAIL_SB_WRITE] = "sb_write",
	[DNV_FAIL_PROBE] = "probe",
	[DNV_FAIL_FILL_IO] = "fill_io",
	[DNV_FAIL_LEASE] = "lease",
	[DNV_FAIL_FORCED_OUT] = "forced_out",
	[DNV_FAIL_ABSENT_AT_START] = "absent_at_start",
};

const char *
dnv_fail_reason_str(enum dnv_fail_reason r)
{
	if ((size_t)r >= SPDK_COUNTOF(g_fail_reason_str) || g_fail_reason_str[r] == NULL) {
		return "unknown";
	}
	return g_fail_reason_str[r];
}

static const char *
dnv_run_state_str(int s)
{
	switch (s) {
	case DNV_RUN_STARTING:
		return "starting";
	case DNV_RUN_RUNNING:
		return "running";
	case DNV_RUN_STOPPING:
		return "stopping";
	case DNV_RUN_FROZEN:
		return "frozen";
	case DNV_RUN_DELETING:
		return "deleting";
	case DNV_RUN_STOPPED:
		return "stopped";
	default:
		return "unknown";
	}
}

static const char *
dnv_leg_state_str(enum dnv_leg_state s)
{
	switch (s) {
	case DNV_LEG_EMPTY:
		return "empty";
	case DNV_LEG_HEALTHY:
		return "healthy";
	case DNV_LEG_FAILING:
		return "failing";
	case DNV_LEG_OUT:
		return "out";
	case DNV_LEG_FILLING:
		return "filling";
	case DNV_LEG_REMOVED:
		return "removed";
	default:
		return "unknown";
	}
}

static const char *
dnv_leg_label(const struct dnv_mirror_leg *leg)
{
	return leg->bdev_name != NULL ? leg->bdev_name : "(detached)";
}

static int
dnv_check_str(const char *s, size_t max)
{
	size_t len;

	if (s == NULL) {
		return -EINVAL;
	}
	len = strnlen(s, max);
	if (len == 0 || len >= max) {
		return -EINVAL;
	}
	return 0;
}

static int
dnv_first_slot(uint8_t mask)
{
	return mask != 0 ? __builtin_ctz(mask) : -1;
}

/* Buffer alignment for IO to the legs in mask: at least 4 KiB. */
static size_t
dnv_buf_align(const struct dnv_mirror *m, uint8_t mask)
{
	size_t align = DNV_MIRROR_BLOCK_SIZE;
	int s;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if ((mask & (1u << s)) != 0 && m->legs[s].bdev != NULL) {
			align = spdk_max(align, spdk_bdev_get_buf_align(m->legs[s].bdev));
		}
	}
	return align;
}

/* Comma-separated uuids of the member slots in mask, from sb's table. */
static void
dnv_fmt_uuids(const struct dnv_sb *sb, uint8_t mask, char *out, size_t len)
{
	char u[SPDK_UUID_STRING_LEN];
	size_t used = 0;
	int s;

	out[0] = '\0';
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if ((mask & (1u << s)) == 0) {
			continue;
		}
		spdk_uuid_fmt_lower(u, sizeof(u), &sb->members[s].uuid);
		used += (size_t)snprintf(out + used, used < len ? len - used : 0, "%s%s",
					 used > 0 ? "," : "", u);
		if (used >= len) {
			break;
		}
	}
}

/* ------------------------------------------------------------------ */
/* Registry                                                             */
/* ------------------------------------------------------------------ */

/*
 * App thread: join the registry, unless the mirror's lease is lost
 * (-EPERM, nothing inserted). DESIGN 11.1: the flag is read under
 * g_registry_mutex, and dnv_lease_lose / dnv_api_freeze set it before they
 * take that mutex to walk the registry. So either this check sees the flag,
 * or their walk sees the new mirror and sends it a freeze message; a
 * create/start cannot slip between the two.
 */
static int
dnv_registry_add(struct dnv_mirror *m)
{
	DNV_ASSERT_APP();
	pthread_mutex_lock(&g_registry_mutex);
	if (dnv_lease_lost(m->lease)) {
		pthread_mutex_unlock(&g_registry_mutex);
		return -EPERM;
	}
	TAILQ_INSERT_TAIL(&g_mirrors, m, link);
	dnv_core(m)->in_registry = true;
	pthread_mutex_unlock(&g_registry_mutex);
	return 0;
}

static void
dnv_registry_remove(struct dnv_mirror *m)
{
	DNV_ASSERT_APP();
	pthread_mutex_lock(&g_registry_mutex);
	if (dnv_core(m)->in_registry) {
		TAILQ_REMOVE(&g_mirrors, m, link);
		dnv_core(m)->in_registry = false;
	}
	pthread_mutex_unlock(&g_registry_mutex);
}

static bool
dnv_registry_has_name(const char *name)
{
	struct dnv_mirror *m;
	bool found = false;

	pthread_mutex_lock(&g_registry_mutex);
	TAILQ_FOREACH(m, &g_mirrors, link) {
		if (strcmp(m->name, name) == 0) {
			found = true;
			break;
		}
	}
	pthread_mutex_unlock(&g_registry_mutex);
	return found;
}

struct dnv_mirror *
dnv_mirror_find(const char *name)
{
	struct dnv_mirror *m, *found = NULL;

	DNV_ASSERT_APP();
	if (name == NULL) {
		return NULL;
	}
	pthread_mutex_lock(&g_registry_mutex);
	TAILQ_FOREACH(m, &g_mirrors, link) {
		if (strcmp(m->name, name) == 0 && dnv_core(m)->visible && !dnv_core(m)->torn_down) {
			found = m;
			break;
		}
	}
	pthread_mutex_unlock(&g_registry_mutex);
	return found;
}

static void dnv_mirror_free(struct dnv_mirror *m);

static void
dnv_core_pin(struct dnv_mirror *m)
{
	DNV_ASSERT_APP();
	dnv_core(m)->pins++;
}

static void
dnv_core_unpin(struct dnv_mirror *m)
{
	struct dnv_core *cp = dnv_core(m);

	DNV_ASSERT_APP();
	assert(cp->pins > 0);
	if (--cp->pins == 0 && cp->released) {
		dnv_mirror_free(m);
	}
}

/* ------------------------------------------------------------------ */
/* App -> owner -> app operations                                       */
/* ------------------------------------------------------------------ */

static void
dnv_api_reply_app(void *arg)
{
	struct dnv_api_op *op = arg;

	op->cb(op->cb_arg, op->rc, op->msg[0] != '\0' ? op->msg : NULL);
	free(op->data);
	free(op);
}

void
dnv_api_done(struct dnv_api_op *op, int rc, const char *fmt, ...)
{
	va_list ap;
	int src;

	op->rc = rc;
	op->msg[0] = '\0';
	if (fmt != NULL) {
		va_start(ap, fmt);
		vsnprintf(op->msg, sizeof(op->msg), fmt, ap);
		va_end(ap);
	}
	if (rc != 0 && op->msg[0] == '\0') {
		snprintf(op->msg, sizeof(op->msg), "%s", spdk_strerror(-rc));
	}
	src = spdk_thread_send_msg(op->caller, dnv_api_reply_app, op);
	if (src != 0) {
		SPDK_ERRLOG("cannot deliver an API result: %s\n", spdk_strerror(-src));
	}
}

static void
dnv_api_run_owner(void *arg)
{
	struct dnv_api_op *op = arg;
	struct dnv_mirror *m = op->m;

	DNV_ASSERT_OWNER(m);
	if (dnv_core(m)->teardown) {
		dnv_api_done(op, -ENODEV, "mirror %s is being torn down", m->name);
		return;
	}
	op->fn(m, op);
}

struct dnv_api_op *
dnv_api_dispatch(const char *name, dnv_api_owner_fn fn, dnv_api_cb cb, void *cb_arg,
		 void (*fill)(struct dnv_api_op *op, void *ctx), void *ctx)
{
	struct dnv_mirror *m;
	struct dnv_api_op *op;
	char msg[DNV_MAX_NAME + 32];
	int rc;

	DNV_ASSERT_APP();
	m = dnv_mirror_find(name);
	if (m == NULL) {
		snprintf(msg, sizeof(msg), "mirror %s not found", name != NULL ? name : "(null)");
		cb(cb_arg, -ENODEV, msg);
		return NULL;
	}
	op = calloc(1, sizeof(*op));
	if (op == NULL) {
		cb(cb_arg, -ENOMEM, "out of memory");
		return NULL;
	}
	op->m = m;
	op->fn = fn;
	op->cb = cb;
	op->cb_arg = cb_arg;
	op->caller = spdk_get_thread();
	if (fill != NULL) {
		fill(op, ctx);
	}
	rc = spdk_thread_send_msg(m->owner_thread, dnv_api_run_owner, op);
	if (rc != 0) {
		free(op->data);
		free(op);
		cb(cb_arg, rc, "cannot reach the mirror's owner thread");
		return NULL;
	}
	return op;
}

int
dnv_mirror_find_leg(struct dnv_mirror *m, const char *leg)
{
	struct spdk_uuid u;
	int s;

	DNV_ASSERT_OWNER(m);
	if (leg == NULL || leg[0] == '\0') {
		return -1;
	}
	if (spdk_uuid_parse(&u, leg) == 0 && !spdk_uuid_is_null(&u)) {
		for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
			if (m->legs[s].state != DNV_LEG_EMPTY &&
			    spdk_uuid_compare(&m->legs[s].uuid, &u) == 0) {
				return s;
			}
		}
	}
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (m->legs[s].bdev_name != NULL && strcmp(m->legs[s].bdev_name, leg) == 0) {
			return s;
		}
	}
	return -1;
}

int
dnv_lowest_healthy(struct dnv_mirror *m)
{
	uint64_t w = __atomic_load_n(&m->legset, __ATOMIC_ACQUIRE);

	return dnv_first_slot(DNV_LS_HEALTHY(w));
}

/* ------------------------------------------------------------------ */
/* Leg probe (DESIGN 2, 7.1 step 1, 7.2 step 1)                         */
/* ------------------------------------------------------------------ */

struct dnv_probe_ctx {
	struct dnv_mirror		*m;
	struct dnv_leg_probe		*p;
	dnv_leg_probe_cb		cb;
	void				*cb_arg;
	int				rc;
	struct spdk_io_channel		*ch;
	struct spdk_poller		*timer;
	struct spdk_bdev_io_wait_entry	wait;
	int				slot;		/* superblock slot being read: 0 A, 1 B */
	uint32_t			deadline_ms;
	bool				read_outstanding;
	bool				reset_outstanding;
	bool				timed_out;
};

static void
dnv_probe_release(struct dnv_leg_probe *p)
{
	if (p->desc != NULL) {
		spdk_bdev_close(p->desc);	/* also releases the claim */
		p->desc = NULL;
	}
	free(p->evctx);
	if (p->buf != NULL) {
		spdk_dma_free(p->buf);
	}
	free(p);
}

static void
dnv_probe_deliver(void *arg)
{
	struct dnv_probe_ctx *pc = arg;

	pc->cb(pc->m, pc->rc == 0 ? pc->p : NULL, pc->rc, pc->cb_arg);
	free(pc);
}

static void
dnv_probe_fail(struct dnv_probe_ctx *pc, int rc)
{
	if (pc->p != NULL) {
		dnv_probe_release(pc->p);
		pc->p = NULL;
	}
	pc->rc = rc;
	dnv_defer(dnv_probe_deliver, pc);
}

static void
dnv_probe_maybe_finish(struct dnv_probe_ctx *pc)
{
	if (pc->read_outstanding || pc->reset_outstanding) {
		return;
	}
	spdk_poller_unregister(&pc->timer);
	if (pc->ch != NULL) {
		spdk_put_io_channel(pc->ch);
		pc->ch = NULL;
	}
	pc->rc = 0;
	dnv_defer(dnv_probe_deliver, pc);
}

static int dnv_probe_timer(void *arg);
static void dnv_probe_submit(void *arg);

static void
dnv_probe_read_done(struct spdk_bdev_io *bdev_io, bool success, void *cb_arg)
{
	struct dnv_probe_ctx *pc = cb_arg;
	struct dnv_leg_probe *p = pc->p;

	spdk_bdev_free_io(bdev_io);
	pc->read_outstanding = false;
	if (pc->timed_out) {
		/* DESIGN 5.7: past the deadline the leg was reset; no second
		 * read. */
		p->read_rc = -ETIMEDOUT;
		dnv_probe_maybe_finish(pc);
		return;
	}
	p->slot_rc[pc->slot] = success ? 0 : -EIO;
	if (!success) {
		SPDK_WARNLOG("mirror %s: superblock slot %c of leg %s could not be read\n",
			     pc->m->name, pc->slot == 0 ? 'A' : 'B', p->bdev_name);
	}
	if (pc->slot == 0) {
		/* DESIGN 7.2 step 1: slot B with a read of its own, and a
		 * deadline of its own. */
		pc->slot = 1;
		spdk_poller_unregister(&pc->timer);
		pc->timer = SPDK_POLLER_REGISTER(dnv_probe_timer, pc,
						 (uint64_t)pc->deadline_ms * 1000u);
		if (pc->timer == NULL) {
			/* No leg IO without its deadline (DESIGN 5.7). */
			p->read_rc = -ENOMEM;
			dnv_probe_maybe_finish(pc);
			return;
		}
		pc->read_outstanding = true;
		dnv_probe_submit(pc);
		return;
	}
	/* DESIGN 3.2, DESIGN_ISSUES.md 25: a slot that was not read counts as
	 * no superblock; the leg is unread only when neither slot was read. */
	p->read_rc = p->slot_rc[0] != 0 && p->slot_rc[1] != 0 ? -EIO : 0;
	p->slot_unread = p->read_rc == 0 && (p->slot_rc[0] != 0 || p->slot_rc[1] != 0);
	if (p->read_rc == 0) {
		p->pick_rc = dnv_sb_pick_slots(p->buf, p->slot_rc, &p->sb);
	}
	dnv_probe_maybe_finish(pc);
}

static void
dnv_probe_submit(void *arg)
{
	struct dnv_probe_ctx *pc = arg;
	struct dnv_leg_probe *p = pc->p;
	int rc;

	/* One 4 KiB read of slot pc->slot (leg block pc->slot). */
	rc = spdk_bdev_read_blocks(p->desc, pc->ch,
				   (uint8_t *)p->buf + (size_t)pc->slot * DNV_MIRROR_SB_SIZE,
				   (uint64_t)pc->slot, DNV_MIRROR_SB_SIZE / DNV_MIRROR_BLOCK_SIZE,
				   dnv_probe_read_done, pc);
	if (rc == -ENOMEM) {
		/* DESIGN 5.8 */
		pc->wait.bdev = p->bdev;
		pc->wait.cb_fn = dnv_probe_submit;
		pc->wait.cb_arg = pc;
		rc = spdk_bdev_queue_io_wait(p->bdev, pc->ch, &pc->wait);
		if (rc == 0) {
			return;
		}
	}
	if (rc != 0) {
		p->read_rc = rc;
		pc->read_outstanding = false;
		dnv_probe_maybe_finish(pc);
	}
}

static void
dnv_probe_reset_done(struct spdk_bdev_io *bdev_io, bool success, void *cb_arg)
{
	struct dnv_probe_ctx *pc = cb_arg;

	spdk_bdev_free_io(bdev_io);
	pc->reset_outstanding = false;
	dnv_probe_maybe_finish(pc);
}

/* DESIGN 5.7: the probe read has the leg deadline; on expiry reset the leg
 * (never NVMe Abort) and report -ETIMEDOUT once the read has ended. */
static int
dnv_probe_timer(void *arg)
{
	struct dnv_probe_ctx *pc = arg;
	int rc;

	if (!pc->read_outstanding || pc->reset_outstanding) {
		spdk_poller_unregister(&pc->timer);
		return SPDK_POLLER_IDLE;
	}
	pc->timed_out = true;
	SPDK_WARNLOG("mirror %s: superblock read of leg %s passed its deadline; resetting it\n",
		     pc->m->name, pc->p->bdev_name);
	rc = spdk_bdev_reset(pc->p->desc, pc->ch, dnv_probe_reset_done, pc);
	if (rc == 0) {
		pc->reset_outstanding = true;
		spdk_poller_unregister(&pc->timer);
	} else {
		SPDK_ERRLOG("mirror %s: reset of leg %s failed to start (%s); retrying\n",
			    pc->m->name, pc->p->bdev_name, spdk_strerror(-rc));
	}
	return SPDK_POLLER_BUSY;
}

void
dnv_leg_probe(struct dnv_mirror *m, const char *bdev_name, dnv_leg_probe_cb cb, void *arg)
{
	struct dnv_probe_ctx *pc;
	struct dnv_leg_probe *p;
	struct dnv_leg_evctx *ev;
	struct spdk_bdev_claim_opts opts;
	uint32_t deadline_ms;
	size_t align;
	int rc;

	DNV_ASSERT_OWNER(m);
	pc = calloc(1, sizeof(*pc));
	if (pc == NULL) {
		SPDK_ERRLOG("mirror %s: out of memory probing a leg\n", m->name);
		cb(m, NULL, -ENOMEM, arg);
		return;
	}
	pc->m = m;
	pc->cb = cb;
	pc->cb_arg = arg;

	p = calloc(1, sizeof(*p));
	ev = calloc(1, sizeof(*ev));
	if (p == NULL || ev == NULL) {
		free(p);
		free(ev);
		dnv_probe_fail(pc, -ENOMEM);
		return;
	}
	pc->p = p;
	p->evctx = ev;
	ev->m = m;
	ev->slot = -1;
	ev->probe = p;
	p->read_rc = -EIO;
	p->pick_rc = -ENOENT;

	if (dnv_check_str(bdev_name, DNV_MAX_NAME) != 0) {
		dnv_probe_fail(pc, -EINVAL);
		return;
	}
	snprintf(p->bdev_name, sizeof(p->bdev_name), "%s", bdev_name);

	/* DESIGN 2: open for write; events reach the owner through ev. */
	rc = spdk_bdev_open_ext(bdev_name, true, dnv_leg_event_cb, ev, &p->desc);
	if (rc != 0) {
		SPDK_ERRLOG("mirror %s: cannot open leg %s: %s\n", m->name, bdev_name,
			    spdk_strerror(-rc));
		p->desc = NULL;
		dnv_probe_fail(pc, rc);
		return;
	}
	p->bdev = spdk_bdev_desc_get_bdev(p->desc);

	/* DESIGN 2: claim READ_MANY_WRITE_ONE; released when the desc closes. */
	spdk_bdev_claim_opts_init(&opts, sizeof(opts));
	snprintf(opts.name, sizeof(opts.name), "dnv_mirror %s", m->name);
	rc = spdk_bdev_module_claim_bdev_desc(p->desc, SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE, &opts,
					      &dnv_mirror_if);
	if (rc != 0) {
		SPDK_ERRLOG("mirror %s: cannot claim leg %s: %s\n", m->name, bdev_name,
			    spdk_strerror(-rc));
		dnv_probe_fail(pc, rc);
		return;
	}

	/* DESIGN_ISSUES 4: every leg has 4096-byte blocks. */
	if (spdk_bdev_get_block_size(p->bdev) != DNV_MIRROR_BLOCK_SIZE) {
		SPDK_ERRLOG("mirror %s: leg %s has %u-byte blocks; only %u is accepted\n", m->name,
			    bdev_name, spdk_bdev_get_block_size(p->bdev), DNV_MIRROR_BLOCK_SIZE);
		dnv_probe_fail(pc, -EINVAL);
		return;
	}
	if (spdk_bdev_get_md_size(p->bdev) != 0) {
		SPDK_ERRLOG("mirror %s: leg %s has per-block metadata, which the mirror does "
			    "not carry\n", m->name, bdev_name);
		dnv_probe_fail(pc, -ENOTSUP);
		return;
	}
	p->block_size = DNV_MIRROR_BLOCK_SIZE;
	p->num_blocks = spdk_bdev_get_num_blocks(p->bdev);
	p->required_alignment = p->bdev->required_alignment;
	if (p->num_blocks < DNV_PROBE_BLOCKS) {
		SPDK_ERRLOG("mirror %s: leg %s is too small\n", m->name, bdev_name);
		dnv_probe_fail(pc, -ENOSPC);
		return;
	}

	align = spdk_max(spdk_bdev_get_buf_align(p->bdev), (size_t)DNV_MIRROR_BLOCK_SIZE);
	p->buf = spdk_dma_zmalloc(DNV_PROBE_BYTES, align, NULL);
	if (p->buf == NULL) {
		dnv_probe_fail(pc, -ENOMEM);
		return;
	}

	/* One 4 KiB read per slot, A then B, through a temporary channel. */
	pc->ch = spdk_bdev_get_io_channel(p->desc);
	if (pc->ch == NULL) {
		SPDK_ERRLOG("mirror %s: no IO channel for leg %s\n", m->name, bdev_name);
		p->read_rc = -EIO;
		dnv_probe_maybe_finish(pc);
		return;
	}
	deadline_ms = m->deadline_ms != 0 ? m->deadline_ms : DNV_DEFAULT_DEADLINE_MS;
	pc->deadline_ms = deadline_ms;
	pc->slot = 0;
	pc->timer = SPDK_POLLER_REGISTER(dnv_probe_timer, pc, (uint64_t)deadline_ms * 1000u);
	if (pc->timer == NULL) {
		/* No leg IO without its deadline (DESIGN 5.7). */
		p->read_rc = -ENOMEM;
		dnv_probe_maybe_finish(pc);
		return;
	}
	pc->read_outstanding = true;
	dnv_probe_submit(pc);
}

void
dnv_leg_install(struct dnv_mirror *m, uint8_t slot, struct dnv_leg_probe *p)
{
	struct dnv_mirror_leg *leg;
	struct dnv_leg_evctx *ev;

	DNV_ASSERT_OWNER(m);
	assert(slot < DNV_MIRROR_MAX_SLOTS);
	assert(p != NULL && p->desc != NULL);
	leg = &m->legs[slot];
	assert(leg->desc == NULL);

	free(leg->bdev_name);
	leg->bdev_name = strdup(p->bdev_name);
	if (leg->bdev_name == NULL) {
		SPDK_WARNLOG("mirror %s: out of memory for the name of leg %s\n", m->name,
			     p->bdev_name);
	}
	if (leg->sb_buf != NULL) {
		spdk_dma_free(leg->sb_buf);
	}
	free(leg->evctx);

	ev = p->evctx;
	ev->slot = slot;
	ev->probe = NULL;
	leg->evctx = ev;
	leg->bdev = p->bdev;
	leg->sb_buf = p->buf;
	leg->probing = false;
	/* DESIGN 14, 5.9: the descriptor itself is published with a RELEASE
	 * store, last, so a channel thread whose ACQUIRE load (dnv_ch_leg_take)
	 * sees it also sees everything spdk_bdev_open_ext initialized. The
	 * ch_detaching store below does not do that for a slot that was never
	 * detached: its value is already false, so a reader may read the
	 * initial false, which synchronizes with nothing. */
	__atomic_store_n(&leg->desc, p->desc, __ATOMIC_RELEASE);
	__atomic_store_n(&leg->ch_detaching, false, __ATOMIC_RELEASE);
	free(p);
}

void
dnv_leg_probe_discard(struct dnv_mirror *m, struct dnv_leg_probe *p)
{
	DNV_ASSERT_OWNER(m);
	if (p != NULL) {
		dnv_probe_release(p);
	}
}

void
dnv_leg_close(struct dnv_mirror *m, uint8_t slot)
{
	struct dnv_mirror_leg *leg;

	DNV_ASSERT_OWNER(m);
	assert(slot < DNV_MIRROR_MAX_SLOTS);
	leg = &m->legs[slot];
	if (leg->desc != NULL) {
		struct spdk_bdev_desc *desc = leg->desc;

		/* Unpublished atomically (channel threads load it with ACQUIRE);
		 * by the contract above no channel holds a channel of it any
		 * more. */
		__atomic_store_n(&leg->desc, NULL, __ATOMIC_RELEASE);
		spdk_bdev_close(desc);	/* releases the claim (DESIGN 2) */
	}
	leg->bdev = NULL;
	free(leg->evctx);
	leg->evctx = NULL;
	free(leg->bdev_name);
	leg->bdev_name = NULL;
	if (leg->sb_buf != NULL) {
		spdk_dma_free(leg->sb_buf);
		leg->sb_buf = NULL;
	}
	leg->probing = false;
}

/* ------------------------------------------------------------------ */
/* Superblock-area reads of attached legs (owner channel)               */
/* ------------------------------------------------------------------ */

/* Internal callback: also gets the leg IO (status, nochannel); lio is NULL
 * when nothing was submitted (rc -ENOMEM). */
typedef void (*dnv_rsb_cb)(struct dnv_mirror *m, uint8_t slot, const struct dnv_legio *lio,
			   int rc, void *arg);

struct dnv_rsb_ctx {
	struct dnv_legio	lio;
	struct dnv_mirror	*m;
	dnv_rsb_cb		cb;		/* internal callback, or NULL */
	dnv_leg_read_sb_cb	ucb;		/* public callback, or NULL */
	void			*cb_arg;
};

static void
dnv_rsb_done(struct dnv_legio *lio, bool success)
{
	struct dnv_rsb_ctx *ctx = SPDK_CONTAINEROF(lio, struct dnv_rsb_ctx, lio);
	struct dnv_mirror *m = ctx->m;
	struct dnv_core *cp = dnv_core(m);

	assert(cp->core_ios > 0);
	cp->core_ios--;
	if (ctx->cb != NULL) {
		ctx->cb(m, lio->slot, lio, success ? 0 : -EIO, ctx->cb_arg);
	} else {
		ctx->ucb(m, lio->slot, success ? 0 : -EIO, ctx->cb_arg);
	}
	free(ctx);
}

/*
 * Read both superblock slots of slot into buf (never leg->sb_buf, which the
 * superblock writer owns). The internal callback also gets the leg IO
 * (status, nochannel); dnv_leg_read_sb is the header's form.
 */
static void
dnv_leg_read_sb_into(struct dnv_mirror *m, uint8_t slot, void *buf, dnv_rsb_cb cb,
		     dnv_leg_read_sb_cb ucb, void *arg)
{
	struct dnv_rsb_ctx *ctx;

	DNV_ASSERT_OWNER(m);
	ctx = (m->owner_ch != NULL && buf != NULL) ? calloc(1, sizeof(*ctx)) : NULL;
	if (ctx == NULL) {
		if (cb != NULL) {
			cb(m, slot, NULL, -ENOMEM, arg);
		} else {
			ucb(m, slot, -EIO, arg);
		}
		return;
	}
	ctx->m = m;
	ctx->cb = cb;
	ctx->ucb = ucb;
	ctx->cb_arg = arg;
	ctx->lio.slot = slot;
	ctx->lio.op = DNV_LEGIO_READ;
	ctx->lio.iovs = NULL;
	ctx->lio.iov.iov_base = buf;
	ctx->lio.iov.iov_len = DNV_PROBE_BYTES;
	ctx->lio.iovcnt = 1;
	ctx->lio.offset_blocks = 0;
	ctx->lio.num_blocks = DNV_PROBE_BLOCKS;
	ctx->lio.cb = dnv_rsb_done;
	ctx->lio.cb_arg = ctx;
	dnv_core(m)->core_ios++;
	dnv_legio_submit(m->owner_ch, &ctx->lio);	/* with the deadline (5.7) */
}

void
dnv_leg_read_sb(struct dnv_mirror *m, uint8_t slot, void *buf8k, dnv_leg_read_sb_cb cb, void *arg)
{
	assert(slot < DNV_MIRROR_MAX_SLOTS);
	dnv_leg_read_sb_into(m, slot, buf8k, NULL, cb, arg);
}

/* ------------------------------------------------------------------ */
/* Batched leg IO through the owner channel (at most one IO per slot)   */
/* ------------------------------------------------------------------ */

struct dnv_batch;
typedef void (*dnv_batch_cb)(struct dnv_batch *b);

struct dnv_batch_io {
	struct dnv_legio	lio;
	struct dnv_batch	*b;
	bool			used;
};

struct dnv_batch {
	struct dnv_mirror	*m;
	dnv_batch_cb		cb;
	void			*arg;
	int			outstanding;
	uint8_t			failed_mask;
	struct dnv_batch_io	io[DNV_MIRROR_MAX_SLOTS];
};

static struct dnv_batch *
dnv_batch_alloc(struct dnv_mirror *m, dnv_batch_cb cb, void *arg)
{
	struct dnv_batch *b = calloc(1, sizeof(*b));

	if (b != NULL) {
		b->m = m;
		b->cb = cb;
		b->arg = arg;
	}
	return b;
}

static void dnv_batch_io_done(struct dnv_legio *lio, bool success);

static void
dnv_batch_add(struct dnv_batch *b, uint8_t slot, enum dnv_legio_op op, void *buf,
	      uint64_t offset_blocks, uint64_t num_blocks)
{
	struct dnv_batch_io *bio;
	struct dnv_legio *lio;

	assert(slot < DNV_MIRROR_MAX_SLOTS);
	bio = &b->io[slot];
	assert(!bio->used);
	lio = &bio->lio;
	memset(lio, 0, sizeof(*lio));
	bio->b = b;
	bio->used = true;
	lio->slot = slot;
	lio->op = (uint8_t)op;
	lio->iovs = NULL;
	lio->iov.iov_base = buf;
	lio->iov.iov_len = num_blocks * DNV_MIRROR_BLOCK_SIZE;
	lio->iovcnt = 1;
	lio->offset_blocks = offset_blocks;	/* leg-absolute */
	lio->num_blocks = num_blocks;
	lio->cb = dnv_batch_io_done;
	lio->cb_arg = bio;
}

static void
dnv_batch_complete(struct dnv_batch *b)
{
	b->cb(b);
	free(b);
}

static void
dnv_batch_io_done(struct dnv_legio *lio, bool success)
{
	struct dnv_batch_io *bio = lio->cb_arg;
	struct dnv_batch *b = bio->b;
	struct dnv_core *cp = dnv_core(b->m);

	assert(cp->core_ios > 0);
	cp->core_ios--;
	if (!success) {
		b->failed_mask |= (uint8_t)(1u << lio->slot);
	}
	if (--b->outstanding == 0) {
		dnv_batch_complete(b);
	}
}

static void
dnv_batch_complete_msg(void *arg)
{
	dnv_batch_complete(arg);
}

/* Submit every added IO; b->cb runs (asynchronously) once all ended. */
static void
dnv_batch_go(struct dnv_batch *b)
{
	struct dnv_mirror *m = b->m;
	struct dnv_core *cp = dnv_core(m);
	int s, n = 0;

	DNV_ASSERT_OWNER(m);
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (b->io[s].used) {
			n++;
		}
	}
	if (n == 0 || m->owner_ch == NULL) {
		for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
			if (b->io[s].used) {
				b->failed_mask |= (uint8_t)(1u << s);
			}
		}
		dnv_defer(dnv_batch_complete_msg, b);
		return;
	}
	/* One extra count so that no completion can end the batch mid-loop. */
	b->outstanding = n + 1;
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (b->io[s].used) {
			cp->core_ios++;
			dnv_legio_submit(m->owner_ch, &b->io[s].lio);
		}
	}
	if (--b->outstanding == 0) {
		dnv_batch_complete(b);
	}
}

/* ------------------------------------------------------------------ */
/* Mirror object                                                        */
/* ------------------------------------------------------------------ */

static void
dnv_mirror_free(struct dnv_mirror *m)
{
	int s;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		struct dnv_mirror_leg *leg = &m->legs[s];

		assert(leg->desc == NULL);
		dnv_bitmap_free(leg->todo);
		free(leg->bdev_name);
		if (leg->sb_buf != NULL) {
			spdk_dma_free(leg->sb_buf);
		}
		free(leg->evctx);
	}
	dnv_bitmap_free(m->unverified);
	dnv_bitmap_free(m->failmark);
	dnv_bitmap_free(m->data_bitmap);
	free(m->buckets);
	free(m->core_priv);
	free(m->name);
	free(m);
	assert(g_live_mirrors > 0);
	g_live_mirrors--;
	dnv_module_maybe_fini_done();
}

/* App thread: a new mirror object with no geometry yet, in STARTING. */
static struct dnv_mirror *
dnv_mirror_alloc(const char *name, uint64_t term, struct dnv_lease *lease, uint32_t lease_ms,
		 uint32_t deadline_ms, uint64_t rate_mib_s)
{
	struct dnv_mirror *m;
	struct dnv_core *cp;
	int s;

	m = calloc(1, sizeof(*m));
	cp = calloc(1, sizeof(*cp));
	if (m == NULL || cp == NULL) {
		free(m);
		free(cp);
		return NULL;
	}
	m->name = strdup(name);
	if (m->name == NULL) {
		free(m);
		free(cp);
		return NULL;
	}
	m->core_priv = cp;
	cp->m = m;
	m->bdev.name = m->name;
	m->term = term;
	m->lease = lease;
	m->lease_ms = lease_ms != 0 ? lease_ms : DNV_DEFAULT_LEASE_MS;
	m->deadline_ms = deadline_ms != 0 ? deadline_ms : DNV_DEFAULT_DEADLINE_MS;
	m->deadline_ticks = dnv_ms_to_ticks(m->deadline_ms);
	cp->lease_ticks = dnv_ms_to_ticks(m->lease_ms);
	m->rate_mib_s = rate_mib_s;
	m->nbuckets = DNV_DEFAULT_BUCKETS;
	m->block_size = DNV_MIRROR_BLOCK_SIZE;
	m->resync_source = -1;
	m->run_state = DNV_RUN_STARTING;
	spdk_uuid_generate(&m->instance);	/* DESIGN 3.2: random per start */
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		m->legs[s].slot = (uint8_t)s;
	}
	/* DESIGN 6.1: each mirror gets one owner thread, round robin. */
	m->owner_thread = g_owner_threads[g_next_owner++ % (uint32_t)g_num_owner_threads];
	g_live_mirrors++;
	return m;
}

/* Owner thread: per-geometry state (DESIGN 4). */
static int
dnv_mirror_alloc_state(struct dnv_mirror *m)
{
	m->buckets = calloc(m->nbuckets, sizeof(*m->buckets));
	m->unverified = dnv_bitmap_alloc(m->region_count);
	m->failmark = dnv_bitmap_alloc(m->region_count);
	if (m->buckets == NULL || m->unverified == NULL || m->failmark == NULL) {
		return -ENOMEM;	/* whatever was allocated goes with the mirror */
	}
	return 0;
}

/* ------------------------------------------------------------------ */
/* Run state                                                            */
/* ------------------------------------------------------------------ */

/*
 * Owner thread: store a run state (every store after the allocation's
 * STARTING goes through here). The mirror counts in its lease object's
 * running count while it is RUNNING (dnv_mirror_lease.c): counted after
 * the store of RUNNING, uncounted before the store of any other state
 * (STOPPING, STOPPED, FROZEN, DELETING), so that the lease flag reads 2,
 * not serving, before an orderly stop writes anything, and a gate over the
 * group fails its IO once no mirror of the group runs. cp->lease_counted
 * makes both idempotent: DELETING is stored from any state, also by a
 * create or start that failed before or after it went RUNNING.
 */
static void
dnv_run_state_set(struct dnv_mirror *m, int s)
{
	struct dnv_core *cp = dnv_core(m);

	DNV_ASSERT_OWNER(m);
	if (s != DNV_RUN_RUNNING) {
		dnv_lease_run_leave(m->lease, &cp->lease_counted);
	}
	__atomic_store_n(&m->run_state, s, __ATOMIC_SEQ_CST);
	if (s == DNV_RUN_RUNNING) {
		dnv_lease_run_enter(m->lease, &cp->lease_counted);
	}
}

/* ------------------------------------------------------------------ */
/* Freeze (DESIGN 11.3) and lease loss (11.1)                           */
/* ------------------------------------------------------------------ */

static void
dnv_noop_owner_cb(struct dnv_mirror *m, void *arg)
{
}

void
dnv_mirror_freeze_owner(struct dnv_mirror *m, const char *why)
{
	struct dnv_core *cp = dnv_core(m);
	int s;

	DNV_ASSERT_OWNER(m);
	s = dnv_run_state(m);
	if (cp->teardown || s == DNV_RUN_FROZEN || s == DNV_RUN_DELETING || s == DNV_RUN_STOPPED) {
		return;	/* idempotent; nothing writes in those states */
	}
	/* DESIGN 11.3: from now on the mirror writes nothing at all. */
	dnv_run_state_set(m, DNV_RUN_FROZEN);
	SPDK_WARNLOG("mirror %s frozen: %s\n", m->name, why != NULL ? why : "requested");
	/* Fail all new and parked IO at once. */
#ifdef DNV_MUTANT_NO_FREEZE_GUARD
	/* MUTANT NO_FREEZE_GUARD (breaks DESIGN 11.3): the freeze leaves parked
	 * IO parked. */
#else
	if (m->io_device_registered) {
		dnv_ch_fail_parked(m, NULL, NULL);
	}
#endif
	/* Not even a superblock. */
	if (cp->owner_inited) {
		dnv_sbw_cancel_all(m);
	}
	/* Stop copy, resync and scrub. Probes stop by themselves: the lease
	 * check does nothing while frozen, and a probe in flight is a read whose
	 * result is ignored. */
	if (cp->fill_inited) {
		dnv_fill_stop_all(m, dnv_noop_owner_cb, NULL);
	}
}

static void
dnv_freeze_msg_lease(void *arg)
{
	dnv_mirror_freeze_owner(arg, "the lease of its group is lost");
}

static void
dnv_freeze_msg_shutdown(void *arg)
{
	dnv_mirror_freeze_owner(arg, "application shutdown during create/start");
}

void
dnv_lease_lose(struct dnv_mirror *m, const char *why)
{
	struct dnv_lease *lease = m->lease;
	struct dnv_mirror *o;

	DNV_ASSERT_OWNER(m);
	/* DESIGN 11.1: the flag is set and never clears. */
	if (dnv_lease_set_lost(lease)) {
		SPDK_ERRLOG("lease of group %s term %" PRIu64 " lost by mirror %s: %s\n",
			    lease->group, lease->term, m->name, why != NULL ? why : "");
	}
	/* Every mirror of the group freezes, each on its own owner thread. */
	dnv_mirror_freeze_owner(m, why);
	if (lease == NULL) {
		return;
	}
	pthread_mutex_lock(&g_registry_mutex);
	TAILQ_FOREACH(o, &g_mirrors, link) {
		if (o != m && o->lease == lease) {
			dnv_owner_send(o, dnv_freeze_msg_lease, o);
		}
	}
	pthread_mutex_unlock(&g_registry_mutex);
}

/* ------------------------------------------------------------------ */
/* Teardown: owner side, then app (delete, destruct, failed start)      */
/* ------------------------------------------------------------------ */

static void dnv_core_final(void *arg);
static void dnv_core_release(void *arg);
static void dnv_cs_discard_probes(struct dnv_cs_ctx *ctx);
static void dnv_cs_ctx_free_app(struct dnv_cs_ctx *ctx);

static bool
dnv_td_quiesced(struct dnv_mirror *m)
{
	struct dnv_core *cp = dnv_core(m);
	int s;

	if (cp->stop != NULL || cp->core_ios != 0) {
		return false;
	}
	/* Host IO admitted before DELETING ends quickly (parked IO fails, owner
	 * replies are REFUSED, leg IO is bounded by the deadline), but it may
	 * still call into fill.c (dnv_equalize_request) and owner.c (reports):
	 * their state is freed only after it ended. */
	if (__atomic_load_n(&m->pieces_inflight, __ATOMIC_SEQ_CST) != 0) {
		return false;
	}
	if (cp->owner_inited && !dnv_sbw_idle(m)) {
		return false;
	}
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (m->legs[s].resetting) {
			return false;
		}
	}
	return true;
}

static void
dnv_td_io_device_gone(void *io_device)
{
	struct dnv_mirror *m = io_device;
	struct dnv_core *cp = dnv_core(m);
	int s;

	DNV_ASSERT_OWNER(m);
	m->io_device_registered = false;
	/* No channel holds a leg channel any more: close every descriptor on
	 * the thread that opened it. */
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (m->legs[s].desc != NULL) {
			dnv_leg_close(m, (uint8_t)s);
		}
		if (cp->lprobe[s].buf != NULL) {
			spdk_dma_free(cp->lprobe[s].buf);
			cp->lprobe[s].buf = NULL;
		}
	}
	if (cp->cctx != NULL) {
		dnv_cs_discard_probes(cp->cctx);
	}
	dnv_send_app(dnv_core_final, m);
}

static void
dnv_td_continue(struct dnv_mirror *m)
{
	struct dnv_core *cp = dnv_core(m);

	DNV_ASSERT_OWNER(m);
	if (cp->fill_inited) {
		dnv_fill_fini(m);
		cp->fill_inited = false;
	}
	if (cp->owner_inited) {
		dnv_owner_fini(m);
		cp->owner_inited = false;
	}
	if (m->owner_io_ch != NULL) {
		spdk_put_io_channel(m->owner_io_ch);
		m->owner_io_ch = NULL;
		m->owner_ch = NULL;
	}
	if (m->io_device_registered) {
		spdk_io_device_unregister(m, dnv_td_io_device_gone);
	} else {
		dnv_td_io_device_gone(m);
	}
}

static int
dnv_td_poll(void *arg)
{
	struct dnv_mirror *m = arg;
	struct dnv_core *cp = dnv_core(m);

	if (!dnv_td_quiesced(m)) {
		return SPDK_POLLER_IDLE;
	}
	spdk_poller_unregister(&cp->td_poller);
	dnv_td_continue(m);
	return SPDK_POLLER_BUSY;
}

static void dnv_td_loops_stopped(struct dnv_mirror *m, void *arg);

static void
dnv_td_retry_msg(void *arg)
{
	dnv_td_loops_stopped(arg, NULL);
}

static void
dnv_td_loops_stopped(struct dnv_mirror *m, void *arg)
{
	struct dnv_core *cp = dnv_core(m);

	if (dnv_td_quiesced(m)) {
		dnv_td_continue(m);
		return;
	}
	cp->td_poller = SPDK_POLLER_REGISTER(dnv_td_poll, m, DNV_CORE_POLL_US);
	if (cp->td_poller == NULL) {
		SPDK_ERRLOG("mirror %s: cannot register the teardown poller; retrying\n", m->name);
		dnv_defer(dnv_td_retry_msg, m);
	}
}

/*
 * Owner thread: tear the mirror down without writing anything (11.3): stop
 * every loop, wait for the core's and the writer's IO in flight, release
 * owner/fill state and the owner channel, unregister the io_device, close
 * the legs, then finish on the app thread (dnv_core_final).
 */
static void
dnv_teardown_start(struct dnv_mirror *m)
{
	struct dnv_core *cp = dnv_core(m);

	DNV_ASSERT_OWNER(m);
	if (cp->teardown) {
		return;
	}
	cp->teardown = true;
	dnv_run_state_set(m, DNV_RUN_DELETING);
	spdk_poller_unregister(&cp->lease_poller);
	if (cp->owner_inited) {
		dnv_sbw_cancel_all(m);
	}
	if (cp->fill_inited) {
		dnv_fill_stop_all(m, dnv_td_loops_stopped, NULL);
	} else {
		dnv_td_loops_stopped(m, NULL);
	}
}

static void
dnv_teardown_msg(void *arg)
{
	dnv_teardown_start(arg);
}

static void
dnv_core_flush(void *arg)
{
	dnv_send_app(dnv_core_release, arg);
}

/* App thread: leave the registry, then one round trip through the owner
 * thread before the memory goes (see the comment at the top). */
static void
dnv_core_final(void *arg)
{
	struct dnv_mirror *m = arg;
	struct dnv_core *cp = dnv_core(m);

	DNV_ASSERT_APP();
	cp->torn_down = true;
	cp->visible = false;
	dnv_registry_remove(m);
	if (spdk_thread_send_msg(m->owner_thread, dnv_core_flush, m) != 0) {
		dnv_core_release(m);
	}
}

static void
dnv_core_release(void *arg)
{
	struct dnv_mirror *m = arg;
	struct dnv_core *cp = dnv_core(m);
	struct dnv_cs_ctx *ctx;
	int rc;

	DNV_ASSERT_APP();
	if (cp->destructing) {
		cp->destructing = false;
		SPDK_NOTICELOG("mirror %s destroyed\n", m->name);
		spdk_bdev_destruct_done(&m->bdev, 0);
	}
	ctx = cp->cctx;
	if (ctx != NULL) {
		/* A create/start that failed: reply now that the legs are closed.
		 * DESIGN 13: a start that wrote nothing says so first. */
		char text[sizeof(ctx->msg) + sizeof(DNV_START_UNWRITTEN)];
		const char *msg;

		cp->cctx = NULL;
		rc = ctx->rc != 0 ? ctx->rc : -EIO;
		msg = ctx->msg[0] != '\0' ? ctx->msg : spdk_strerror(-rc);
		if (ctx->is_start && !ctx->wrote) {
			snprintf(text, sizeof(text), "%s%s", DNV_START_UNWRITTEN, msg);
			msg = text;
		}
		ctx->cb(ctx->cb_arg, rc, msg);
		dnv_cs_ctx_free_app(ctx);
	}
	cp->released = true;
	if (cp->pins == 0) {
		dnv_mirror_free(m);
	}
}

/* ------------------------------------------------------------------ */
/* Lease check and probes (DESIGN 11.1)                                 */
/* ------------------------------------------------------------------ */

static void
dnv_lease_probe_done(struct dnv_mirror *m, uint8_t slot, const struct dnv_legio *lio, int rc,
		     void *arg)
{
	struct dnv_mirror_leg *leg = &m->legs[slot];
	int s;

	leg->probing = false;
	if (rc == 0 || lio == NULL) {
		return;	/* the IO path updated the contact tick; or nothing was sent */
	}
	s = dnv_run_state(m);
	if (dnv_core(m)->teardown || (s != DNV_RUN_RUNNING && s != DNV_RUN_STOPPING)) {
		return;	/* frozen or going away: the result is ignored (11.3) */
	}
	if (leg->state == DNV_LEG_HEALTHY) {
		/* DESIGN 5.10: every error fails the leg (the last one never). */
		SPDK_WARNLOG("mirror %s: lease probe of leg %s (slot %u) failed\n", m->name,
			     dnv_leg_label(leg), slot);
		dnv_owner_fail_leg(m, slot, lio->nochannel ? DNV_FAIL_NO_CHANNEL : DNV_FAIL_PROBE,
				   lio->sct, lio->sc, UINT64_MAX, NULL);
	}
}

/* DESIGN 11.1: read the leg's superblock slots as a probe, own buffer. */
static void
dnv_lease_probe(struct dnv_mirror *m, uint8_t slot)
{
	struct dnv_core *cp = dnv_core(m);
	struct dnv_lprobe *lp = &cp->lprobe[slot];
	struct dnv_mirror_leg *leg = &m->legs[slot];
	size_t align = dnv_buf_align(m, (uint8_t)(1u << slot));

	if (lp->buf != NULL && lp->align < align) {
		spdk_dma_free(lp->buf);
		lp->buf = NULL;
	}
	if (lp->buf == NULL) {
		lp->buf = spdk_dma_zmalloc(DNV_PROBE_BYTES, align, NULL);
		if (lp->buf == NULL) {
			SPDK_WARNLOG("mirror %s: no memory for a lease probe of slot %u\n", m->name,
				     slot);
			return;
		}
		lp->align = align;
	}
	leg->probing = true;
	SPDK_DEBUGLOG(dnv_mirror, "mirror %s: lease probe of leg %s (slot %u)\n", m->name,
		      dnv_leg_label(leg), slot);
	dnv_leg_read_sb_into(m, slot, lp->buf, dnv_lease_probe_done, NULL, NULL);
}

/*
 * DESIGN 6.5, 11.1, DESIGN_ISSUES.md 17: "the mirror holds its writes and its
 * lease runs out" must also hold when nothing failed but nothing can be
 * recorded, e.g. a superblock IO whose reset never completes keeps the writer
 * busy forever. Owner thread.
 *
 * Ticks the superblock write in flight has lasted, 0 if none. owner.c
 * stamps sbw.busy_since when it starts a write; if it is 0 the write is
 * timed from the first check that saw it (sbw.writes counts every write
 * started, so a new write is never taken for the old one).
 */
static uint64_t
dnv_sb_busy_ticks(struct dnv_mirror *m, uint64_t now)
{
	struct dnv_core *cp = dnv_core(m);
	uint64_t since;

	if (!m->sbw.busy) {
		cp->busy_seen = 0;
		return 0;
	}
	since = m->sbw.busy_since;
	if (since == 0) {
		if (cp->busy_seen == 0 || cp->busy_seen_writes != m->sbw.writes) {
			cp->busy_seen = now;
			cp->busy_seen_writes = m->sbw.writes;
		}
		since = cp->busy_seen;
	}
	return now > since ? now - since : 0;
}

/*
 * Ticks the leg-set word's decided generation has stayed above the durable
 * generation with no superblock becoming durable meanwhile (writes held,
 * nothing recorded), 0 if not. Timed from the first check that saw it.
 */
static uint64_t
dnv_sb_held_ticks(struct dnv_mirror *m, uint64_t now)
{
	struct dnv_core *cp = dnv_core(m);
	uint64_t decided = DNV_LS_GEN(__atomic_load_n(&m->legset, __ATOMIC_ACQUIRE));
	uint64_t durable = __atomic_load_n(&m->durable_gen, __ATOMIC_ACQUIRE);

	if (decided <= durable) {
		cp->held_since = 0;
		return 0;
	}
	if (cp->held_since == 0 || cp->held_durable != durable) {
		/* Newly held, or a superblock became durable since: progress. */
		cp->held_since = now;
		cp->held_durable = durable;
		return 0;
	}
	return now > cp->held_since ? now - cp->held_since : 0;
}

/*
 * DESIGN 11.2: the lease's expiry from this mirror's healthy legs: the
 * newest contact (the submit tick of a successful leg IO) plus the lease.
 * Forward only, and shared with the other mirrors of the lease object.
 * Owner thread, while the mirror is RUNNING or about to enter it.
 */
static void
dnv_lease_publish(struct dnv_mirror *m)
{
	uint64_t newest = 0, last;
	int s;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (m->legs[s].state != DNV_LEG_HEALTHY) {
			continue;
		}
		last = __atomic_load_n(&m->legs[s].last_contact, __ATOMIC_RELAXED);
		newest = spdk_max(newest, last);
	}
	if (newest != 0) {
		dnv_lease_extend(m->lease, newest + dnv_core(m)->lease_ticks);
	}
}

/* Owner poller, every lease/16 (at least 10 ms). */
static int
dnv_lease_poll(void *arg)
{
	struct dnv_mirror *m = arg;
	struct dnv_core *cp = dnv_core(m);
	uint64_t now, lease, quarter, last, age, w;
	uint8_t others;
	int s, state;

	state = dnv_run_state(m);
	/* No lease checks (and no probes) before RUNNING, nor once frozen,
	 * deleting or stopped: those states write nothing (11.3, 10 step 5). */
	if (cp->teardown || (state != DNV_RUN_RUNNING && state != DNV_RUN_STOPPING)) {
		return SPDK_POLLER_IDLE;
	}
	/* Another mirror of the group lost the lease (backs up its message). */
	if (dnv_lease_lost(m->lease)) {
		dnv_mirror_freeze_owner(m, "the lease of its group is lost");
		return SPDK_POLLER_BUSY;
	}
	now = spdk_get_ticks();
	lease = cp->lease_ticks;
	quarter = lease / 4;

	/* DESIGN 6.5: a writer that can record nothing holds its writes until
	 * its lease runs out (timed from when this check first saw it stuck). */
	if (!m->sbw.stuck) {
		cp->stuck_seen = 0;
	} else if (cp->stuck_seen == 0) {
		cp->stuck_seen = now;
	} else if (now - cp->stuck_seen >= lease) {
		dnv_lease_lose(m, "no superblock could be written for a whole lease");
		return SPDK_POLLER_BUSY;
	}
	/* DESIGN 6.5, 11.1: the same when the writer never gets a result. A
	 * superblock IO ends within the deadline (its reset aborts it), so a
	 * write in flight for a lease plus the deadline is wedged; and writes
	 * held over the durable generation for a whole lease, with nothing
	 * recorded meanwhile, lose the lease whatever holds them. */
	if (dnv_sb_busy_ticks(m, now) >= lease + m->deadline_ticks) {
		dnv_lease_lose(m, "a superblock write has not ended for a whole lease");
		return SPDK_POLLER_BUSY;
	}
	if (dnv_sb_held_ticks(m, now) >= lease) {
		dnv_lease_lose(m, "writes were held for a whole lease and no superblock became "
			       "durable");
		return SPDK_POLLER_BUSY;
	}

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		struct dnv_mirror_leg *leg = &m->legs[s];

		if (leg->state != DNV_LEG_HEALTHY) {
			continue;
		}
		last = __atomic_load_n(&leg->last_contact, __ATOMIC_RELAXED);	/* 14 rule 7 */
		age = now > last ? now - last : 0;
		if (age >= lease) {
			w = __atomic_load_n(&m->legset, __ATOMIC_ACQUIRE);
			others = (uint8_t)(DNV_LS_HEALTHY(w) & ~(1u << s));
			if (others != 0 && !m->sbw.stuck) {
				/* Excludable: not the last healthy leg, writer not stuck. */
				SPDK_WARNLOG("mirror %s: leg %s (slot %d) had no contact for %"
					     PRIu64 " ms; excluding it\n", m->name,
					     dnv_leg_label(leg), s, dnv_ticks_to_ms(age));
				dnv_owner_fail_leg(m, (uint8_t)s, DNV_FAIL_LEASE, 0, 0, UINT64_MAX,
						   NULL);
				continue;
			}
			/* DESIGN 11.1: a healthy leg it cannot exclude: lease lost. */
			SPDK_ERRLOG("mirror %s: leg %s (slot %d) had no contact for %" PRIu64
				    " ms and cannot be excluded\n", m->name, dnv_leg_label(leg), s,
				    dnv_ticks_to_ms(age));
			dnv_lease_lose(m, "a healthy leg it cannot exclude had no contact for a "
				       "whole lease");
			return SPDK_POLLER_BUSY;
		}
		if (age >= quarter && !leg->probing && leg->desc != NULL) {
			dnv_lease_probe(m, (uint8_t)s);
		}
	}
	/* DESIGN 11.2: a RUNNING mirror moves the lease's expiry forward from
	 * the contact of the legs that are still healthy; a stopping one adds
	 * nothing (it no longer serves). */
	if (state == DNV_RUN_RUNNING) {
		dnv_lease_publish(m);
	}
	return SPDK_POLLER_BUSY;
}

/* ------------------------------------------------------------------ */
/* Saved-map area iteration (DESIGN 3.4)                                */
/* ------------------------------------------------------------------ */

/* Next IO (up to DNV_MAP_IO_BLOCKS blocks) in area order: the present maps,
 * then the positions block. False when done. */
static bool
dnv_maparea_next(uint8_t maps_present, uint64_t bpm, int *run, uint64_t *blk, uint64_t *n)
{
	while (*run < DNV_MIRROR_MAP_COUNT) {
		if ((maps_present & (1u << *run)) != 0 && *blk < bpm) {
			*n = spdk_min(bpm - *blk, (uint64_t)DNV_MAP_IO_BLOCKS);
			return true;
		}
		(*run)++;
		*blk = 0;
	}
	if (*run == DNV_MAP_POSITIONS_RUN && *blk == 0) {
		*n = 1;
		return true;
	}
	return false;
}

static void
dnv_maparea_advance(uint64_t bpm, int *run, uint64_t *blk, uint64_t n)
{
	*blk += n;
	if (*run < DNV_MIRROR_MAP_COUNT && *blk >= bpm) {
		(*run)++;
		*blk = 0;
	}
}

/* Leg-absolute block of map run, block blk (positions: run 5, blk 0). */
static uint64_t
dnv_maparea_block(uint64_t bpm, int run, uint64_t blk)
{
	return DNV_MAP_AREA_BLOCK0 + (uint64_t)run * bpm + blk;
}

/* ------------------------------------------------------------------ */
/* Create and start (DESIGN 7.1-7.4)                                    */
/* ------------------------------------------------------------------ */

static void
dnv_mapread_free(struct dnv_mapread *mr)
{
	int i;

	if (mr == NULL) {
		return;
	}
	for (i = 0; i < DNV_MIRROR_MAP_COUNT; i++) {
		dnv_bitmap_free(mr->maps[i]);
	}
	if (mr->buf != NULL) {
		spdk_dma_free(mr->buf);
	}
	free(mr);
}

/* App thread (probes were already discarded on the owner thread). */
static void
dnv_cs_ctx_free_app(struct dnv_cs_ctx *ctx)
{
	assert(ctx->probes[0] == NULL && ctx->probes[1] == NULL &&
	       ctx->probes[2] == NULL && ctx->probes[3] == NULL);
	dnv_mapread_free(ctx->mr);
	free(ctx);
}

/* Owner thread: release probes that were never installed. */
static void
dnv_cs_discard_probes(struct dnv_cs_ctx *ctx)
{
	int i;

	for (i = 0; i < DNV_MIRROR_MAX_SLOTS; i++) {
		if (ctx->probes[i] != NULL) {
			dnv_leg_probe_discard(ctx->m, ctx->probes[i]);
			ctx->probes[i] = NULL;
		}
	}
}

static const char *
dnv_cs_what(const struct dnv_cs_ctx *ctx)
{
	return ctx->is_start ? "start" : "create";
}

static void dnv_cs_fail(struct dnv_cs_ctx *ctx, int rc, const char *fmt, ...)
__attribute__((format(printf, 3, 4)));

static void
dnv_cs_fail(struct dnv_cs_ctx *ctx, int rc, const char *fmt, ...)
{
	va_list ap;

	if (rc >= 0) {
		rc = -EIO;
	}
	if (ctx->rc == 0) {
		ctx->rc = rc;
		va_start(ap, fmt);
		vsnprintf(ctx->msg, sizeof(ctx->msg), fmt, ap);
		va_end(ap);
	}
	SPDK_ERRLOG("mirror %s: %s failed: %s\n", ctx->m->name, dnv_cs_what(ctx), ctx->msg);
	/* DESIGN 7.1 step 3, 7.2 step 7: close every leg, register nothing.
	 * The reply goes out once the legs are closed (dnv_core_release). */
	dnv_teardown_start(ctx->m);
}

/*
 * Owner thread. DESIGN 11.1: the lease flag is read again right before the
 * create/start writes (a create's zeroing of the start of the data area and
 * its slot-A zeros, the first superblock), after each of those
 * writes, and before it goes RUNNING. If the group lost its lease meanwhile,
 * the create/start fails with -EPERM (also when the freeze message got here
 * first) and nothing more is written. Once RUNNING, the lease check
 * (dnv_lease_poll) and the freeze message freeze it. Returns false when it
 * failed the create/start.
 */
static bool
dnv_cs_lease_held(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;

	if (!dnv_lease_lost(m->lease)) {
		return true;
	}
	dnv_cs_fail(ctx, -EPERM, "the lease of group %s term %" PRIu64 " was lost during the %s; "
		    "a %s needs a new term", m->lease->group, m->lease->term, dnv_cs_what(ctx),
		    dnv_cs_what(ctx));
	return false;
}

static void dnv_cs_probe_next(struct dnv_cs_ctx *ctx);
static void dnv_create_probed(struct dnv_cs_ctx *ctx);
static void dnv_start_probed(struct dnv_cs_ctx *ctx);

static void
dnv_cs_probe_done(struct dnv_mirror *m, struct dnv_leg_probe *p, int rc, void *arg)
{
	struct dnv_cs_ctx *ctx = arg;
	const char *name = ctx->leg_names[ctx->next];

	if (rc != 0) {
		dnv_cs_fail(ctx, rc, "cannot open and claim leg %s: %s", name, spdk_strerror(-rc));
		return;
	}
	ctx->probes[ctx->next++] = p;
	if (dnv_run_state(m) != DNV_RUN_STARTING) {
		dnv_cs_fail(ctx, -ECANCELED, "mirror frozen while its legs were probed");
		return;
	}
	dnv_cs_probe_next(ctx);
}

static void
dnv_cs_probe_next(struct dnv_cs_ctx *ctx)
{
	if (ctx->next < ctx->nlegs) {
		dnv_leg_probe(ctx->m, ctx->leg_names[ctx->next], dnv_cs_probe_done, ctx);
		return;
	}
	if (ctx->is_start) {
		dnv_start_probed(ctx);
	} else {
		dnv_create_probed(ctx);
	}
}

static void
dnv_cs_owner_begin(void *arg)
{
	struct dnv_cs_ctx *ctx = arg;

	DNV_ASSERT_OWNER(ctx->m);
	ctx->next = 0;
	dnv_cs_probe_next(ctx);
}

/* Owner thread: io_device, owner channel, owner.c and fill.c state.
 * Returns 0, or fails the create/start and returns < 0. */
static int
dnv_cs_setup_io(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_core *cp = dnv_core(m);
	int rc;

	/* DESIGN 5.9: the mirror is an IO device. */
	spdk_io_device_register(m, dnv_ch_create, dnv_ch_destroy, sizeof(struct dnv_mirror_channel),
				m->name);
	m->io_device_registered = true;
	/* ARCHITECTURE "Threads": the owner does its own leg IO through a
	 * channel of its own, with the same deadline tracking. */
	m->owner_io_ch = spdk_get_io_channel(m);
	if (m->owner_io_ch == NULL) {
		dnv_cs_fail(ctx, -ENOMEM, "cannot create the owner thread's channel");
		return -ENOMEM;
	}
	m->owner_ch = spdk_io_channel_get_ctx(m->owner_io_ch);
	rc = dnv_owner_init(m);
	if (rc != 0) {
		dnv_cs_fail(ctx, rc, "owner state setup failed: %s", spdk_strerror(-rc));
		return rc;
	}
	cp->owner_inited = true;
	rc = dnv_fill_init(m);
	if (rc != 0) {
		dnv_cs_fail(ctx, rc, "fill state setup failed: %s", spdk_strerror(-rc));
		return rc;
	}
	cp->fill_inited = true;
	return 0;
}

static void dnv_cs_register_app(void *arg);

/* Owner thread, start only, once RUNNING: the resync and saved fills. */
static void
dnv_start_running(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;
	int src;

	if (ctx->full_resync || ctx->resume_resync) {
		src = ctx->resync_source;
		if (src < 0 || src >= DNV_MIRROR_MAX_SLOTS ||
		    m->legs[src].state != DNV_LEG_HEALTHY) {
			src = dnv_lowest_healthy(m);
		}
		m->resync_source = src;
		/* DESIGN 8.2: at once, from region 0 in address order (or, 10,
		 * from the saved position of an unfinished resync). */
		dnv_resync_start(m, ctx->full_resync ? 0 : ctx->resync_from);
		if (src >= 0 && (uint8_t)src != ctx->res.start_sb.resync_source) {
			/* R6: the resync source is recorded in the superblock. */
			dnv_sbw_request(m, NULL, NULL);
		}
		SPDK_NOTICELOG("mirror %s: resync %s from region %" PRIu64 ", source slot %d\n",
			       m->name, ctx->full_resync ? "started" : "resumed",
			       ctx->full_resync ? 0 : ctx->resync_from, src);
	}
	if (ctx->have_pos) {
		/* DESIGN 10: resume fills from the saved positions. */
		dnv_fill_resume_saved(m, &ctx->pos);
	}
}

/* Owner thread: RUNNING, the lease check, then register on the app thread. */
static void
dnv_cs_go_running(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_core *cp = dnv_core(m);
	uint64_t period_ms;

	if (!dnv_cs_lease_held(ctx)) {
		return;	/* never RUNNING without the lease */
	}
	if (dnv_run_state(m) != DNV_RUN_STARTING) {
		dnv_cs_fail(ctx, -ECANCELED, "mirror frozen while it was starting");
		return;
	}
	if (ctx->full_resync) {
		/* DESIGN 7.2 step 9: every region unverified, before any read. */
		dnv_bitmap_set_all(m->unverified);
	}

	/* DESIGN 11.1: the lease check, every lease/16 (at least 10 ms). */
	period_ms = spdk_max((uint64_t)m->lease_ms / 16u, (uint64_t)DNV_LEASE_MIN_POLL_MS);
	cp->lease_poller = SPDK_POLLER_REGISTER(dnv_lease_poll, m, period_ms * 1000u);
	if (cp->lease_poller == NULL) {
		dnv_cs_fail(ctx, -ENOMEM, "cannot register the lease poller");
		return;
	}
	/* DESIGN 11.1: the first superblock just reached every healthy leg, so
	 * each has the contact of that write, the tick at which it was sent; no
	 * later tick is taken for it. 11.2: the lease's expiry is set from it
	 * before the flag can read 0, so a gate that sees 0 sees the expiry. */
	dnv_lease_publish(m);
	/* The lease flag reads 0 from here on (if the lease is not lost); the
	 * bdev is registered next, on the app thread. */
	dnv_run_state_set(m, DNV_RUN_RUNNING);
	if (ctx->is_start) {
		dnv_start_running(ctx);
	}
	dnv_send_app(dnv_cs_register_app, ctx);
}

static void dnv_start_after_sb(struct dnv_cs_ctx *ctx);

/* Owner thread: the first superblock is on every target leg. */
static void
dnv_cs_written(struct dnv_cs_ctx *ctx, const struct dnv_sb *sb)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_sb durable = *sb;
	uint8_t healthy;

	if (!dnv_cs_lease_held(ctx)) {
		return;	/* lease lost: the create/start failed */
	}
	if (dnv_run_state(m) != DNV_RUN_STARTING) {
		dnv_cs_fail(ctx, -ECANCELED, "mirror frozen while its first superblock was "
			    "written");
		return;
	}
	spdk_uuid_set_null(&durable.leg_uuid);
	healthy = dnv_sb_healthy_mask(&durable);
	/* DESIGN 4: the leg-set word (healthy set, decided generation), before
	 * any IO can arrive. */
	__atomic_store_n(&m->legset, DNV_LS_MAKE(healthy, 0, durable.generation), __ATOMIC_RELEASE);
	dnv_sbw_init(m, &durable);
	dnv_core(m)->sbw_inited = true;
	if (ctx->is_start) {
		dnv_start_after_sb(ctx);
	} else {
		dnv_cs_go_running(ctx);
	}
}

/* --- create (DESIGN 7.1) --- */

static void dnv_create_write_sb(struct dnv_cs_ctx *ctx);

static void
dnv_create_sb_done(struct dnv_batch *b)
{
	struct dnv_cs_ctx *ctx = b->arg;
	int s;

	if (b->failed_mask != 0) {
		s = dnv_first_slot(b->failed_mask);
		/* DESIGN 7.1 step 3: all must succeed, or nothing is registered. */
		dnv_cs_fail(ctx, -EIO, "writing the first superblock failed on leg %s",
			    dnv_leg_label(&ctx->m->legs[s]));
		return;
	}
	dnv_cs_written(ctx, &ctx->sb);
}

static void
dnv_create_zero_done(struct dnv_batch *b)
{
	struct dnv_cs_ctx *ctx = b->arg;
	int s;

	if (!dnv_cs_lease_held(ctx)) {
		return;	/* lease lost: no first superblock */
	}
	if (dnv_run_state(ctx->m) != DNV_RUN_STARTING) {
		dnv_cs_fail(ctx, -ECANCELED, "mirror frozen during the create");
		return;
	}
	if (b->failed_mask != 0) {
		s = dnv_first_slot(b->failed_mask);
		dnv_cs_fail(ctx, -EIO, "zeroing superblock slot A failed on leg %s",
			    dnv_leg_label(&ctx->m->legs[s]));
		return;
	}
	dnv_create_write_sb(ctx);
}

/* DESIGN_ISSUES 5: zero slot A of every leg before generation 1 goes to
 * slot B, so that an old superblock left there (wipe) can never be taken
 * for the leg's own. */
static void
dnv_create_write_zero(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_batch *b;
	int i;

	if (!dnv_cs_lease_held(ctx)) {
		return;	/* lease lost: no superblock slot written */
	}
	b = dnv_batch_alloc(m, dnv_create_zero_done, ctx);
	if (b == NULL) {
		dnv_cs_fail(ctx, -ENOMEM, "out of memory");
		return;
	}
	for (i = 0; i < ctx->nlegs; i++) {
		memset(m->legs[i].sb_buf, 0, DNV_MIRROR_SB_SIZE);
		dnv_batch_add(b, (uint8_t)i, DNV_LEGIO_WRITE, m->legs[i].sb_buf, 0 /* slot A */, 1);
	}
	dnv_batch_go(b);
}

static void
dnv_create_zero_data_done(struct dnv_batch *b)
{
	struct dnv_cs_ctx *ctx = b->arg;
	int s;

	if (!dnv_cs_lease_held(ctx)) {
		return;	/* lease lost: no superblock written */
	}
	if (dnv_run_state(ctx->m) != DNV_RUN_STARTING) {
		dnv_cs_fail(ctx, -ECANCELED, "mirror frozen during the create");
		return;
	}
	if (b->failed_mask != 0) {
		s = dnv_first_slot(b->failed_mask);
		/* DESIGN 7.1 step 3: no superblock slot of any leg is written yet. */
		dnv_cs_fail(ctx, -EIO, "zeroing the start of the data area failed on leg %s",
			    dnv_leg_label(&ctx->m->legs[s]));
		return;
	}
	dnv_create_write_zero(ctx);
}

/* DESIGN 7.1 step 3, DESIGN_ISSUES 27: the create's first write zeroes the
 * start of the data area of every leg (one Write Zeroes each), so that the
 * layer above reads no bytes the legs held before where it puts its own
 * record. It goes first: a leg that carries this array's superblock proves
 * that the zeroing ended on every leg. */
static void
dnv_create_zero_data(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_batch *b;
	int i;

	if (!dnv_cs_lease_held(ctx)) {
		return;	/* lease lost: the create writes nothing */
	}
	b = dnv_batch_alloc(m, dnv_create_zero_data_done, ctx);
	if (b == NULL) {
		dnv_cs_fail(ctx, -ENOMEM, "out of memory");
		return;
	}
	for (i = 0; i < ctx->nlegs; i++) {
		/* A Write Zeroes carries no buffer (dnv_legio_issue). */
		dnv_batch_add(b, (uint8_t)i, DNV_LEGIO_WRITE_ZEROES, NULL, m->data_offset_blocks,
			      dnv_create_zero_blocks(m->data_blocks));
	}
	dnv_batch_go(b);
}

/* DESIGN 7.1 step 3: generation 1 (slot B), every leg healthy, to every leg. */
static void
dnv_create_write_sb(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_sb *sb = &ctx->sb;
	struct dnv_sb leg_sb;
	struct dnv_batch *b;
	int i;

	memset(sb, 0, sizeof(*sb));
	sb->major = DNV_MIRROR_MAJOR;
	sb->minor = DNV_MIRROR_MINOR;
	spdk_uuid_copy(&sb->array_uuid, &m->uuid);
	sb->term = m->term;
	spdk_uuid_copy(&sb->instance, &m->instance);
	sb->generation = 1;
	sb->flags = 0;
	sb->block_size = m->block_size;
	sb->region_blocks = m->region_blocks;
	sb->data_offset_blocks = m->data_offset_blocks;
	sb->data_blocks = m->data_blocks;
	sb->map_area_bytes = m->map_area_bytes;
	sb->resync_source = DNV_MIRROR_NO_SOURCE;
	for (i = 0; i < ctx->nlegs; i++) {
		spdk_uuid_copy(&sb->members[i].uuid, &m->legs[i].uuid);
		sb->members[i].state = DNV_SB_MEMBER_HEALTHY;
	}

	b = dnv_batch_alloc(m, dnv_create_sb_done, ctx);
	if (b == NULL) {
		dnv_cs_fail(ctx, -ENOMEM, "out of memory");
		return;
	}
	for (i = 0; i < ctx->nlegs; i++) {
		leg_sb = *sb;
		spdk_uuid_copy(&leg_sb.leg_uuid, &m->legs[i].uuid);
		dnv_sb_encode(&leg_sb, m->legs[i].sb_buf);
		dnv_batch_add(b, (uint8_t)i, DNV_LEGIO_WRITE, m->legs[i].sb_buf,
			      dnv_sb_slot_of_gen(sb->generation), 1);
	}
	dnv_batch_go(b);
}

static void
dnv_create_probed(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_core *cp = dnv_core(m);
	struct dnv_layout lay;
	uint64_t min_blocks = UINT64_MAX;
	uint8_t align = 0;
	int i, rc;

	for (i = 0; i < ctx->nlegs; i++) {
		struct dnv_leg_probe *p = ctx->probes[i];

		if (p->removed) {
			dnv_cs_fail(ctx, -ENODEV, "leg %s was removed during the create",
				    p->bdev_name);
			return;
		}
		if (p->read_rc != 0) {
			dnv_cs_fail(ctx, p->read_rc == -ETIMEDOUT ? -ETIMEDOUT : -EIO,
				    "cannot read the superblock area of leg %s: %s", p->bdev_name,
				    spdk_strerror(-p->read_rc));
			return;
		}
		/* DESIGN 7.1 step 1, DESIGN_ISSUES.md 25: a slot that was not read
		 * may hold a superblock; the leg is refused as one that cannot be
		 * read, wipe or not. */
		if (p->slot_unread) {
			dnv_cs_fail(ctx, -EIO, "cannot read the superblock area of leg %s: a "
				    "superblock slot could not be read", p->bdev_name);
			return;
		}
		/* DESIGN 7.1 step 1: no valid superblock, unless wipe. */
		if (!ctx->creq.wipe && p->pick_rc != -ENOENT) {
			dnv_cs_fail(ctx, -EEXIST, "leg %s holds a dnv_mirror superblock; pass "
				    "wipe to overwrite it", p->bdev_name);
			return;
		}
		min_blocks = spdk_min(min_blocks, p->num_blocks);
		align = spdk_max(align, p->required_alignment);
	}

	/* DESIGN 7.1 step 2: layout over the smallest leg. */
	rc = dnv_layout_compute(min_blocks, ctx->creq.region_size, ctx->creq.size, &lay);
	if (rc != 0) {
		dnv_cs_fail(ctx, rc, "the legs cannot hold the layout (region_size %" PRIu64
			    ", size %" PRIu64 ", smallest leg %" PRIu64 " blocks): %s",
			    ctx->creq.region_size, ctx->creq.size, min_blocks, spdk_strerror(-rc));
		return;
	}
	if (lay.region_blocks == 0 || lay.region_blocks > UINT32_MAX) {
		dnv_cs_fail(ctx, -EINVAL, "region_size out of range");
		return;
	}
	m->block_size = lay.block_size;
	m->region_blocks = lay.region_blocks;
	m->region_count = lay.region_count;
	m->data_blocks = lay.data_blocks;
	m->data_offset_blocks = lay.data_offset_blocks;
	m->map_area_bytes = lay.map_area_bytes;
	if (ctx->creq.has_uuid) {
		spdk_uuid_copy(&m->uuid, &ctx->creq.uuid);
	} else {
		spdk_uuid_generate(&m->uuid);
	}
	rc = dnv_mirror_alloc_state(m);
	if (rc != 0) {
		dnv_cs_fail(ctx, rc, "out of memory for %" PRIu64 " regions", m->region_count);
		return;
	}
	cp->required_alignment = align;

	/* Legs in slots 0..n-1, each with a new random leg UUID, all healthy. */
	for (i = 0; i < ctx->nlegs; i++) {
		struct dnv_mirror_leg *leg = &m->legs[i];

		dnv_leg_install(m, (uint8_t)i, ctx->probes[i]);
		ctx->probes[i] = NULL;
		spdk_uuid_generate(&leg->uuid);
		leg->state = DNV_LEG_HEALTHY;
		leg->in_sb = true;
	}
	if (dnv_cs_setup_io(ctx) != 0) {
		return;
	}
	dnv_create_zero_data(ctx);
}

/* --- start (DESIGN 7.2-7.4) --- */

static void dnv_start_maps_done(struct dnv_cs_ctx *ctx, bool ok);
static void dnv_start_maps_read_next(struct dnv_cs_ctx *ctx);

static void
dnv_start_maps_read_done(struct dnv_batch *b)
{
	struct dnv_cs_ctx *ctx = b->arg;
	struct dnv_mirror *m = ctx->m;
	struct dnv_mapread *mr = ctx->mr;
	const struct dnv_legio *lio = &b->io[mr->slot].lio;
	enum dnv_fail_reason reason;
	const uint8_t *blk;
	uint64_t i;
	int rc = 0;

	if (b->failed_mask != 0) {
		SPDK_WARNLOG("mirror %s: reading the saved maps from leg %s failed; ignoring "
			     "them\n", m->name, dnv_leg_label(&m->legs[mr->slot]));
		if (dnv_run_state(m) == DNV_RUN_STARTING) {
			/* DESIGN 5.10: the error fails the leg (never the last one). */
			reason = lio->nochannel ? DNV_FAIL_NO_CHANNEL : DNV_FAIL_READ_ERROR;
			dnv_owner_fail_leg(m, mr->slot, reason, lio->sct, lio->sc, UINT64_MAX,
					   NULL);
		}
		dnv_start_maps_done(ctx, false);
		return;
	}
	for (i = 0; i < mr->n && rc == 0; i++) {
		blk = (const uint8_t *)mr->buf + i * DNV_MIRROR_BLOCK_SIZE;
		if (mr->run < DNV_MIRROR_MAP_COUNT) {
			rc = dnv_map_decode_block(&mr->key, (uint16_t)mr->run,
						  (uint32_t)(mr->blk + i), m->region_count, blk,
						  mr->maps[mr->run]->words);
		} else {
			rc = dnv_map_decode_positions(&mr->key, blk, &ctx->pos);
			if (rc == 0 && ctx->pos.maps_present != mr->maps_present) {
				rc = -EINVAL;
			}
		}
	}
	if (rc != 0) {
		/* DESIGN 3.4: anything off -> ignore every saved map. */
		SPDK_WARNLOG("mirror %s: saved-map block %" PRIu64 " of %s %d does not match; "
			     "ignoring the saved maps\n", m->name, mr->blk + i - 1,
			     mr->run < DNV_MIRROR_MAP_COUNT ? "map" : "positions", mr->run);
		dnv_start_maps_done(ctx, false);
		return;
	}
	dnv_maparea_advance(mr->bpm, &mr->run, &mr->blk, mr->n);
	dnv_start_maps_read_next(ctx);
}

static void
dnv_start_maps_read_next(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_mapread *mr = ctx->mr;
	struct dnv_batch *b;

	if (!dnv_maparea_next(mr->maps_present, mr->bpm, &mr->run, &mr->blk, &mr->n)) {
		dnv_start_maps_done(ctx, true);
		return;
	}
	b = dnv_batch_alloc(m, dnv_start_maps_read_done, ctx);
	if (b == NULL) {
		dnv_start_maps_done(ctx, false);
		return;
	}
	dnv_batch_add(b, mr->slot, DNV_LEGIO_READ, mr->buf,
		      dnv_maparea_block(mr->bpm, mr->run, mr->blk), mr->n);
	dnv_batch_go(b);
}

/*
 * DESIGN 3.4, 7.2 step 8, 9.3, DESIGN_ISSUES.md 16, 25: true when slot is one
 * of the legs given to this start and its history after the orderly stop that
 * saved its map, of key (term, generation), is not known to be empty: its own
 * superblock's key is not below that key (another lineage wrote it after that
 * stop), or one of its slots could not be read (that slot may hold such a
 * superblock: a forced start from the leg alone writes it to that leg only).
 * A given leg is re-added without a new probe, so this is its only check.
 * Legs not given are checked at re-add against leg->map_bound.
 */
static bool
dnv_start_given_history_unknown(const struct dnv_cs_ctx *ctx, int slot, uint64_t term,
				uint64_t generation)
{
	const struct dnv_sb *own;
	int i;

	for (i = 0; i < ctx->nlegs; i++) {
		if (ctx->res.leg_slot[i] != slot) {
			continue;
		}
		if (ctx->sl[i].slot_unread) {
			return true;
		}
		own = &ctx->sl[i].sb;
		return own->term > term || (own->term == term && own->generation >= generation);
	}
	return false;
}

/*
 * R6, DESIGN 8.4, 10: the resync source a clean start resumes with: the
 * one the orderly stop recorded (positions block when it was read, else the
 * orderly superblock S), if that slot is healthy now; else the lowest
 * healthy slot.
 */
static int
dnv_start_saved_source(struct dnv_cs_ctx *ctx, bool use_pos)
{
	struct dnv_mirror *m = ctx->m;
	int src = -1;

	if (use_pos && ctx->pos.resync_active) {
		src = ctx->pos.resync_source;
	}
	if (src < 0 || src >= DNV_MIRROR_MAX_SLOTS || m->legs[src].state != DNV_LEG_HEALTHY) {
		src = ctx->res.S.resync_source;	/* DNV_MIRROR_NO_SOURCE if none */
	}
	if (src < 0 || src >= DNV_MIRROR_MAX_SLOTS || m->legs[src].state != DNV_LEG_HEALTHY) {
		src = dnv_lowest_healthy(m);
	}
	return src;
}

/* Owner thread: apply (or ignore) the saved maps, then go RUNNING. */
static void
dnv_start_maps_done(struct dnv_cs_ctx *ctx, bool ok)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_mapread *mr = ctx->mr;
	struct dnv_bitmap *map;
	int s;

	if (ok && mr != NULL) {
		for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
			struct dnv_mirror_leg *leg = &m->legs[s];

			map = mr->maps[s];
			if (map == NULL || leg->state != DNV_LEG_OUT || !leg->in_sb ||
			    leg->todo != NULL) {
				continue;
			}
			if (dnv_start_given_history_unknown(ctx, s, mr->key.term,
							    mr->key.generation)) {
				/* Written by another lineage, or a slot not read:
				 * history unknown, so no map (a compare at re-add). */
				SPDK_WARNLOG("mirror %s: slot %d may have been written after the "
					     "orderly stop that saved its map; ignoring that map\n",
					     m->name, s);
				continue;
			}
			/* DESIGN 7.2 step 8: missed maps become the todo bitmaps of
			 * their out legs (14 rule 3: published before any IO). */
			leg->todo_known = true;
			/* DESIGN 3.4, 9.3, DESIGN_ISSUES.md 16: the map holds
			 * only while the leg's own superblock is older than the
			 * orderly stop that saved it (S.saved = S's key,
			 * checked in dnv_start_after_sb); the re-add checks the
			 * probed superblock against this bound. */
			leg->map_bound.set = true;
			leg->map_bound.term = mr->key.term;
			leg->map_bound.generation = mr->key.generation;
			__atomic_store_n(&leg->todo, map, __ATOMIC_RELEASE);
			mr->maps[s] = NULL;
			SPDK_NOTICELOG("mirror %s: slot %d resumes with a saved missed map of %"
				       PRIu64 " regions\n", m->name, s, dnv_bitmap_count(map));
		}
		map = mr->maps[DNV_MIRROR_MAP_UNVERIFIED];
		if (map != NULL) {
			/* An unfinished resync's map becomes the unverified bitmap. */
			dnv_bitmap_or(m->unverified, map);
			ctx->resume_resync = !dnv_bitmap_empty(m->unverified);
			ctx->resync_from = ctx->pos.resync_pos < m->region_count ?
					   ctx->pos.resync_pos : 0;
		}
		ctx->have_pos = true;
		/* A resumed resync keeps the source the orderly stop recorded
		 * while it is healthy (R6, 8.4). */
		ctx->resync_source = dnv_start_saved_source(ctx, true);
	} else if (ctx->resync_if_no_maps) {
		/* DESIGN 3.4: maps ignored -> the resync starts over (from the
		 * source S recorded, if healthy: R6; the positions block is not
		 * trusted here). */
		SPDK_WARNLOG("mirror %s: saved maps not used; every region will be compared\n",
			     m->name);
		ctx->full_resync = true;
		ctx->resync_source = dnv_start_saved_source(ctx, false);
	}
	dnv_mapread_free(mr);
	ctx->mr = NULL;
	dnv_cs_go_running(ctx);
}

/* Owner thread: the start superblock is durable; saved maps or resync. */
static void
dnv_start_after_sb(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_start_result *res = &ctx->res;
	const struct dnv_sb *S = &res->S;
	struct dnv_mapread *mr;
	bool record_ok;
	int i;

	ctx->resync_source = res->start_sb.resync_source != DNV_MIRROR_NO_SOURCE ?
			     res->start_sb.resync_source : dnv_lowest_healthy(m);
	if (!res->clean) {
		/* DESIGN 7.2 step 9; DESIGN_ISSUES 2: a forced start is never clean. */
		ctx->full_resync = true;
		dnv_cs_go_running(ctx);
		return;
	}

	/* DESIGN 3.4: S has ORDERLY_STOP and SAVED_MAPS, every healthy leg's
	 * superblock has S's key (res->clean), and the saved record carries the
	 * orderly stop's own key (DESIGN 10 step 4). */
	record_ok = (S->flags & DNV_SB_FLAG_ORDERLY_STOP) != 0 &&
		    (S->flags & DNV_SB_FLAG_SAVED_MAPS) != 0 &&
		    S->saved.term == S->term &&
		    spdk_uuid_compare(&S->saved.instance, &S->instance) == 0 &&
		    S->saved.generation == S->generation;
	/* Without usable maps, the resync starts over if one was unfinished, or
	 * if that cannot be known. */
	ctx->resync_if_no_maps = !record_ok ||
				 (S->saved.maps_present & (1u << DNV_MIRROR_MAP_UNVERIFIED)) != 0;
	if (!record_ok) {
		SPDK_WARNLOG("mirror %s: clean start without a usable saved-map record\n", m->name);
		dnv_start_maps_done(ctx, false);
		return;
	}
	if ((S->saved.maps_present & ((1u << DNV_MIRROR_MAP_COUNT) - 1)) == 0) {
		dnv_start_maps_done(ctx, false);	/* nothing was saved, nothing to resume */
		return;
	}

	mr = calloc(1, sizeof(*mr));
	if (mr == NULL) {
		dnv_start_maps_done(ctx, false);
		return;
	}
	ctx->mr = mr;
	mr->key.term = S->saved.term;
	spdk_uuid_copy(&mr->key.instance, &S->saved.instance);
	mr->key.generation = S->saved.generation;
	mr->maps_present = S->saved.maps_present;
	mr->slot = (uint8_t)dnv_first_slot(res->healthy_mask);	/* one healthy leg */
	mr->bpm = dnv_map_blocks_per_map(m->region_count);
	if (dnv_maparea_block(mr->bpm, DNV_MAP_POSITIONS_RUN, 0) >= m->data_offset_blocks) {
		dnv_start_maps_done(ctx, false);
		return;
	}
	for (i = 0; i < DNV_MIRROR_MAP_COUNT; i++) {
		if ((mr->maps_present & (1u << i)) != 0) {
			mr->maps[i] = dnv_bitmap_alloc(m->region_count);
			if (mr->maps[i] == NULL) {
				dnv_start_maps_done(ctx, false);
				return;
			}
		}
	}
	mr->buf = spdk_dma_zmalloc((size_t)DNV_MAP_IO_BLOCKS * DNV_MIRROR_BLOCK_SIZE,
				   dnv_buf_align(m, (uint8_t)(1u << mr->slot)), NULL);
	if (mr->buf == NULL) {
		dnv_start_maps_done(ctx, false);
		return;
	}
	mr->run = 0;
	mr->blk = 0;
	dnv_start_maps_read_next(ctx);
}

#ifdef DNV_MUTANT_START_RETRY
static void dnv_start_write_sb(struct dnv_cs_ctx *ctx);

#endif
static void
dnv_start_sb_done(struct dnv_batch *b)
{
	struct dnv_cs_ctx *ctx = b->arg;
	int s;

	if (!dnv_cs_lease_held(ctx)) {
		return;	/* lease lost: the start failed */
	}
	if (dnv_run_state(ctx->m) != DNV_RUN_STARTING) {
		dnv_cs_fail(ctx, -ECANCELED, "mirror frozen during the start");
		return;
	}
	if (b->failed_mask != 0) {
#ifdef DNV_MUTANT_START_RETRY
		/*
		 * MUTANT START_RETRY (breaks DESIGN 7.2 step 7, model mutant
		 * start-retry): the legs the start superblock failed on are dropped
		 * (out) and the start superblock is written again, generation + 1,
		 * to the rest, as long as one is left.
		 */
		uint8_t rest = (uint8_t)(ctx->res.healthy_mask & ~b->failed_mask);

		if (rest != 0) {
			struct dnv_sb *ssb = &ctx->res.start_sb;

			for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
				if ((b->failed_mask & (1u << s)) != 0) {
					ssb->members[s].state = DNV_SB_MEMBER_OUT;
					ctx->m->legs[s].state = DNV_LEG_OUT;
					ctx->m->legs[s].failure.reason = DNV_FAIL_SB_WRITE;
					ctx->m->legs[s].failure.wall_ms = dnv_wall_ms();
				}
			}
			ctx->res.healthy_mask = rest;
			ssb->generation++;
			if (ssb->resync_source != DNV_MIRROR_NO_SOURCE &&
			    (rest & (1u << ssb->resync_source)) == 0) {
				ssb->resync_source = (uint8_t)dnv_first_slot(rest);
			}
			SPDK_ERRLOG("mutant START_RETRY: mirror %s: start superblock failed on legs "
				    "0x%x; retrying with legs 0x%x at generation %" PRIu64 "\n",
				    ctx->m->name, b->failed_mask, rest, ssb->generation);
			dnv_start_write_sb(ctx);
			return;
		}
#endif
		s = dnv_first_slot(b->failed_mask);
		/* DESIGN 7.2 step 7: any failure fails the start; it is never
		 * retried with fewer legs (model mutant start-retry). */
		dnv_cs_fail(ctx, -EIO, "start failed: the start superblock could not be written to "
			    "leg %s; the whole start may be retried",
			    dnv_leg_label(&ctx->m->legs[s]));
		return;
	}
	dnv_cs_written(ctx, &ctx->res.start_sb);
}

/* DESIGN 6.3 "Start": written to every leg S calls healthy. */
static void
dnv_start_write_sb(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_sb *ssb = &ctx->res.start_sb;
	struct dnv_sb leg_sb;
	struct dnv_batch *b;
	int s;

	if (!dnv_cs_lease_held(ctx)) {
		return;	/* lease lost: no start superblock */
	}
	ssb->major = DNV_MIRROR_MAJOR;
	ssb->minor = DNV_MIRROR_MINOR;
	b = dnv_batch_alloc(m, dnv_start_sb_done, ctx);
	if (b == NULL) {
		dnv_cs_fail(ctx, -ENOMEM, "out of memory");
		return;
	}
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if ((ctx->res.healthy_mask & (1u << s)) == 0) {
			continue;
		}
		leg_sb = *ssb;
		spdk_uuid_copy(&leg_sb.leg_uuid, &m->legs[s].uuid);
		dnv_sb_encode(&leg_sb, m->legs[s].sb_buf);
		dnv_batch_add(b, (uint8_t)s, DNV_LEGIO_WRITE, m->legs[s].sb_buf,
			      dnv_sb_slot_of_gen(ssb->generation), 1);
	}
	/* From here on a leg may hold the start superblock: no error answer of
	 * this start says "nothing written" (DESIGN 13). */
	ctx->wrote = true;
	dnv_batch_go(b);
}

/*
 * The answer of a start that dnv_start_decide refused (DESIGN 7.2 steps 2-4,
 * 7.4), shared by the start and its dry run: writes the message (without
 * DNV_START_UNWRITTEN) and returns the errno. rc is dnv_start_decide's.
 */
static int
dnv_start_refusal(const struct dnv_start_result *res, int rc, const struct dnv_start_leg *sl,
		  int nlegs, bool force, uint64_t term, uint64_t min_term, char *msg, size_t len)
{
	char list[DNV_MIRROR_MAX_SLOTS * SPDK_UUID_STRING_LEN + 8];
	char u[SPDK_UUID_STRING_LEN];
	size_t used = 0;
	int i;

	if (rc == 0) {
		rc = -EINVAL;
	}
	if (res->verdict == DNV_START_REFUSE_MISSING) {
		list[0] = '\0';
		for (i = 0; i < res->nmissing && i < DNV_MIRROR_MAX_SLOTS && used < sizeof(list);
		     i++) {
			spdk_uuid_fmt_lower(u, sizeof(u), &res->missing_uuids[i]);
			used += (size_t)snprintf(list + used, sizeof(list) - used, "%s%s",
						 i > 0 ? "," : "", u);
		}
		/* DESIGN 7.2 step 4: refuse, naming the missing leg UUIDs. */
		snprintf(msg, len, "start refused: healthy legs missing: %s", list);
		return -EAGAIN;
	}
	if (res->verdict == DNV_START_REFUSE_TERM && force && res->bad_leg >= 0 &&
	    res->bad_leg < nlegs) {
		/* DESIGN 7.4, 3.2, DESIGN_ISSUES.md 15: say what the agent must do. */
		snprintf(msg, len, "start refused: a forced start needs a fresh term, larger than "
			 "every term on its legs (and taken from etcd, larger than any term ever "
			 "used): term %" PRIu64 " given, leg %s holds term %" PRIu64, term,
			 sl[res->bad_leg].bdev_name, sl[res->bad_leg].sb.term);
		return rc;
	}
	if (res->verdict == DNV_START_REFUSE_FLOOR) {
		/* DESIGN 7.2 step 3a: name both terms. */
		snprintf(msg, len, "start refused: the newest superblock among the given legs is of "
			 "term %" PRIu64 ", below the group's forced-start term %" PRIu64,
			 res->S.term, min_term);
		return rc;
	}
	if (res->bad_leg >= 0 && res->bad_leg < nlegs) {
		snprintf(msg, len, "start refused: %s: leg %s", dnv_start_verdict_str(res->verdict),
			 sl[res->bad_leg].bdev_name);
	} else {
		snprintf(msg, len, "start refused: %s", dnv_start_verdict_str(res->verdict));
	}
	return rc;
}

static void
dnv_start_refused(struct dnv_cs_ctx *ctx, int rc)
{
	char msg[sizeof(ctx->msg)];

	rc = dnv_start_refusal(&ctx->res, rc, ctx->sl, ctx->nlegs, ctx->sreq.force, ctx->m->term,
			       ctx->sreq.min_term, msg, sizeof(msg));
	dnv_cs_fail(ctx, rc, "%s", msg);
}

static void
dnv_start_probed(struct dnv_cs_ctx *ctx)
{
	struct dnv_mirror *m = ctx->m;
	struct dnv_core *cp = dnv_core(m);
	struct dnv_start_result *res = &ctx->res;
	struct dnv_start_input in;
	const struct dnv_sb *S;
	char lost[DNV_MIRROR_MAX_SLOTS * SPDK_UUID_STRING_LEN + 8];
	char msg[256];
	uint64_t leg_blocks[DNV_MIRROR_MAX_SLOTS], now_ms;
	const char *leg_names[DNV_MIRROR_MAX_SLOTS];
	uint8_t align = 0, left_out;
	int i, s, rc, bad;

	for (i = 0; i < ctx->nlegs; i++) {
		struct dnv_leg_probe *p = ctx->probes[i];

		if (p->removed) {
			dnv_cs_fail(ctx, -ENODEV, "leg %s was removed during the start",
				    p->bdev_name);
			return;
		}
		ctx->sl[i].bdev_name = p->bdev_name;
		ctx->sl[i].read_rc = p->read_rc;
		ctx->sl[i].pick_rc = p->pick_rc;
		ctx->sl[i].slot_unread = p->slot_unread;
		ctx->sl[i].sb = p->sb;
		leg_blocks[i] = p->num_blocks;
		leg_names[i] = p->bdev_name;
	}
	memset(&in, 0, sizeof(in));
	in.legs = ctx->sl;
	in.nlegs = ctx->nlegs;
	in.term = m->term;
	in.force = ctx->sreq.force;
	spdk_uuid_copy(&in.new_instance, &m->instance);	/* 7.2 step 6: a new instance */
	in.has_uuid = ctx->sreq.has_uuid;
	spdk_uuid_copy(&in.uuid, &ctx->sreq.uuid);
	in.min_term = ctx->sreq.min_term;

	/* DESIGN 7.2 steps 2-6, 7.4; DESIGN_ISSUES 2, 3. */
	rc = dnv_start_decide(&in, res);
	if (rc != 0 || res->verdict != DNV_START_OK) {
		dnv_start_refused(ctx, rc != 0 ? rc : -EINVAL);
		return;
	}

	/* Geometry from S (DESIGN 3.1), the saved-map area, each leg's slot and
	 * size: the checks the dry run makes too. */
	rc = dnv_start_layout_check(res, leg_blocks, leg_names, ctx->nlegs, &bad, msg,
				    sizeof(msg));
	if (rc != 0) {
		dnv_cs_fail(ctx, rc, "%s", msg);
		return;
	}
	S = &res->S;
	m->block_size = S->block_size;
	m->region_blocks = S->region_blocks;
	m->data_blocks = S->data_blocks;
	m->region_count = S->data_blocks / S->region_blocks;
	m->data_offset_blocks = S->data_offset_blocks;
	m->map_area_bytes = S->map_area_bytes;
	assert(dnv_maparea_block(dnv_map_blocks_per_map(m->region_count), DNV_MAP_POSITIONS_RUN, 0) <
	       m->data_offset_blocks);
	for (i = 0; i < ctx->nlegs; i++) {
		align = spdk_max(align, ctx->probes[i]->required_alignment);
	}
	spdk_uuid_copy(&m->uuid, &S->array_uuid);
	m->forced = ctx->sreq.force;
	/* The start's decision, kept for the status (a forced start is never
	 * clean: dnv_start_decide, DESIGN_ISSUES 2). */
	m->clean_start = res->clean && !m->forced;
	rc = dnv_mirror_alloc_state(m);
	if (rc != 0) {
		dnv_cs_fail(ctx, rc, "out of memory for %" PRIu64 " regions", m->region_count);
		return;
	}
	cp->required_alignment = align;

	/* Slots from the start superblock's member table (7.2 steps 6, 10;
	 * 7.4): healthy; out (given but not healthy in S, members S calls out,
	 * slots a forced start left out); empty. */
	left_out = m->forced ? res->start_sb.forced.left_out_mask : 0;
	now_ms = dnv_wall_ms();
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		const struct dnv_sb_member *mb = &res->start_sb.members[s];
		struct dnv_mirror_leg *leg = &m->legs[s];

		switch (mb->state) {
		case DNV_SB_MEMBER_HEALTHY:
			spdk_uuid_copy(&leg->uuid, &mb->uuid);
			leg->state = DNV_LEG_HEALTHY;
			leg->in_sb = true;
			break;
		case DNV_SB_MEMBER_OUT:
			/* No saved map (yet): history unknown, full compare (7.2 step 10). */
			spdk_uuid_copy(&leg->uuid, &mb->uuid);
			leg->state = DNV_LEG_OUT;
			leg->in_sb = true;
			leg->todo = NULL;
			leg->todo_known = false;
			leg->failure.reason = (left_out & (1u << s)) != 0 ? DNV_FAIL_FORCED_OUT :
					      DNV_FAIL_ABSENT_AT_START;
			leg->failure.sct = 0;
			leg->failure.sc = 0;
			leg->failure.wall_ms = now_ms;
			break;
		default:
			spdk_uuid_set_null(&leg->uuid);
			leg->state = DNV_LEG_EMPTY;
			leg->in_sb = false;
			break;
		}
	}
	/* Install each given leg in its slot of S. */
	for (i = 0; i < ctx->nlegs; i++) {
		dnv_leg_install(m, (uint8_t)res->leg_slot[i], ctx->probes[i]);
		ctx->probes[i] = NULL;
	}
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if ((res->healthy_mask & (1u << s)) != 0 &&
		    (m->legs[s].desc == NULL || m->legs[s].state != DNV_LEG_HEALTHY)) {
			dnv_cs_fail(ctx, -EINVAL, "start refused: healthy slot %d has no leg", s);
			return;
		}
	}
	if (m->forced) {
		/* DESIGN 7.4: the reply says what a forced start can lose. */
		dnv_fmt_uuids(&res->start_sb, res->start_sb.forced.left_out_mask, lost,
			      sizeof(lost));
		ctx->has_okmsg = true;
		/* A forced start always takes a fresh term (checked in
		 * dnv_start_decide). */
		snprintf(ctx->okmsg, sizeof(ctx->okmsg), "forced start at fresh term %" PRIu64
			 " (a forced start always needs a fresh term, larger than every term on "
			 "its legs): writes acknowledged only on the legs left out (%s) may be "
			 "lost; those legs need a full compare", m->term,
			 lost[0] != '\0' ? lost : "none");
	}
	if (dnv_cs_setup_io(ctx) != 0) {
		return;
	}
	dnv_start_write_sb(ctx);
}

/* --- app side --- */

static void
dnv_bdev_fill(struct dnv_mirror *m)
{
	struct spdk_bdev *b = &m->bdev;

	/* DESIGN 7.2 step 11, 5.1, 5.5, 2. */
	b->name = m->name;
	b->product_name = g_product_name;
	b->write_cache = 0;
	b->blocklen = m->block_size;
	b->blockcnt = m->data_blocks;
	b->optimal_io_boundary = (uint32_t)m->region_blocks;
	b->split_on_optimal_io_boundary = true;
	spdk_uuid_copy(&b->uuid, &m->uuid);
	b->reset_io_drain_timeout = SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE;
	b->required_alignment = dnv_core(m)->required_alignment;
	b->ctxt = m;
	b->fn_table = &g_dnv_fn_table;
	b->module = &dnv_mirror_if;
}

static void
dnv_cs_register_app(void *arg)
{
	struct dnv_cs_ctx *ctx = arg;
	struct dnv_mirror *m = ctx->m;
	struct dnv_core *cp = dnv_core(m);
	int rc;

	DNV_ASSERT_APP();
	if (dnv_lease_lost(m->lease)) {
		/* The group lost its lease after the owner's last check; its
		 * freeze is on the way, so register nothing and fail the
		 * create/start. */
		ctx->rc = -EPERM;
		snprintf(ctx->msg, sizeof(ctx->msg), "the lease of group %s term %" PRIu64 " was "
			 "lost during the %s; a %s needs a new term", m->lease->group,
			 m->lease->term, dnv_cs_what(ctx), dnv_cs_what(ctx));
		dnv_owner_send(m, dnv_teardown_msg, m);
		return;
	}
	if (dnv_run_state(m) != DNV_RUN_RUNNING) {
		ctx->rc = -ECANCELED;
		snprintf(ctx->msg, sizeof(ctx->msg), "mirror %s was frozen before its bdev was "
			 "registered", m->name);
		dnv_owner_send(m, dnv_teardown_msg, m);
		return;
	}
	dnv_bdev_fill(m);
	rc = spdk_bdev_register(&m->bdev);
	if (rc != 0) {
		ctx->rc = rc;
		snprintf(ctx->msg, sizeof(ctx->msg), "cannot register bdev %s: %s", m->name,
			 spdk_strerror(-rc));
		SPDK_ERRLOG("mirror %s: %s\n", m->name, ctx->msg);
		if (spdk_bdev_get_by_name(m->name) == &m->bdev) {
			/* Registered, then unregistered by the bdev layer itself: its
			 * destruct call tears the mirror down and sends the reply. */
			m->registered = true;
			return;
		}
		dnv_owner_send(m, dnv_teardown_msg, m);
		return;
	}
	m->registered = true;
	cp->visible = true;
	cp->cctx = NULL;
	SPDK_NOTICELOG("mirror %s %s: %" PRIu64 " blocks of %u bytes, %" PRIu64 " regions of %"
		       PRIu64 " blocks, data offset %" PRIu64 " blocks\n", m->name,
		       ctx->is_start ? (m->forced ? "force-started" : "started") : "created",
		       m->data_blocks, m->block_size, m->region_count, m->region_blocks,
		       m->data_offset_blocks);
	ctx->cb(ctx->cb_arg, 0, ctx->has_okmsg ? ctx->okmsg : NULL);
	dnv_cs_ctx_free_app(ctx);
}

static int
dnv_cs_check_legs(const char *name, const char (*legs)[DNV_MAX_NAME], int nlegs, int max,
		  char *msg, size_t len)
{
	int i, j;

	if (nlegs < 1 || nlegs > max) {
		snprintf(msg, len, "a mirror takes 1 to %d legs (got %d)", max, nlegs);
		return -EINVAL;
	}
	for (i = 0; i < nlegs; i++) {
		if (dnv_check_str(legs[i], DNV_MAX_NAME) != 0) {
			snprintf(msg, len, "leg %d has no valid bdev name", i);
			return -EINVAL;
		}
		if (strcmp(legs[i], name) == 0) {
			snprintf(msg, len, "leg %s is the mirror itself", legs[i]);
			return -EINVAL;
		}
		for (j = 0; j < i; j++) {
			if (strcmp(legs[i], legs[j]) == 0) {
				snprintf(msg, len, "leg %s is given twice", legs[i]);
				return -EINVAL;
			}
		}
	}
	return 0;
}

/* App thread: the checks dnv_cs_begin makes before it opens anything. */
static int
dnv_cs_check_name(const char *name, const char *group, char *msg, size_t len)
{
	if (g_num_owner_threads == 0) {
		snprintf(msg, len, "the dnv_mirror module is not initialized");
		return -ENODEV;
	}
	if (dnv_check_str(group, DNV_MAX_NAME) != 0) {
		snprintf(msg, len, "lease_group is required");
		return -EINVAL;
	}
	if (dnv_registry_has_name(name) || spdk_bdev_get_by_name(name) != NULL) {
		snprintf(msg, len, "a bdev or mirror named %s already exists", name);
		return -EEXIST;
	}
	return 0;
}

/* App thread: new mirror object, registry, then probe on the owner. */
static int
dnv_cs_begin(struct dnv_cs_ctx *ctx, const char *name, uint64_t term, const char *group,
	     uint32_t lease_ms, uint32_t deadline_ms, uint64_t rate_mib_s, char *msg, size_t len)
{
	struct dnv_lease *lease;
	struct dnv_mirror *m;
	int rc;

	rc = dnv_cs_check_name(name, group, msg, len);
	if (rc != 0) {
		return rc;
	}
	lease = dnv_lease_get(group, term);
	if (lease == NULL) {
		snprintf(msg, len, "out of memory");
		return -ENOMEM;
	}
	if (dnv_lease_lost(lease)) {
		/* DESIGN 11.1: the flag never clears; a new term is needed. */
		snprintf(msg, len, "the lease of group %s term %" PRIu64 " is lost; a start "
			 "needs a new term", group, term);
		return -EPERM;
	}
	m = dnv_mirror_alloc(name, term, lease, lease_ms, deadline_ms, rate_mib_s);
	if (m == NULL) {
		snprintf(msg, len, "out of memory");
		return -ENOMEM;
	}
	ctx->m = m;
	dnv_core(m)->cctx = ctx;
	rc = dnv_registry_add(m);
	if (rc != 0) {
		/* Never in the registry: no message can have been sent to it. */
		dnv_mirror_free(m);
		ctx->m = NULL;
		snprintf(msg, len, "the lease of group %s term %" PRIu64 " is lost; a start "
			 "needs a new term", group, term);
		return rc;
	}
	rc = spdk_thread_send_msg(m->owner_thread, dnv_cs_owner_begin, ctx);
	if (rc != 0) {
		dnv_registry_remove(m);
		dnv_mirror_free(m);
		ctx->m = NULL;
		snprintf(msg, len, "cannot reach an owner thread");
		return rc;
	}
	return 0;
}

void
dnv_api_create(const struct dnv_create_req *req, dnv_api_cb cb, void *cb_arg)
{
	struct dnv_cs_ctx *ctx;
	char msg[256];
	int rc = 0, i;

	DNV_ASSERT_APP();
	msg[0] = '\0';
	if (dnv_check_str(req->name, DNV_MAX_NAME) != 0) {
		snprintf(msg, sizeof(msg), "invalid mirror name");
		rc = -EINVAL;
	}
	if (rc == 0) {
		rc = dnv_cs_check_legs(req->name, req->legs, req->nlegs, DNV_MIRROR_MAX_LEGS, msg,
				       sizeof(msg));
	}
	if (rc == 0 && (req->region_size == 0 || req->region_size % DNV_MIRROR_BLOCK_SIZE != 0 ||
			req->region_size / DNV_MIRROR_BLOCK_SIZE > UINT32_MAX)) {
		snprintf(msg, sizeof(msg), "region_size must be a non-zero multiple of %u bytes",
			 DNV_MIRROR_BLOCK_SIZE);
		rc = -EINVAL;
	}
	if (rc == 0 && req->size != 0 && req->size % req->region_size != 0) {
		snprintf(msg, sizeof(msg), "size must be a whole number of regions");
		rc = -EINVAL;
	}
	if (rc == 0 && req->has_uuid && spdk_uuid_is_null(&req->uuid)) {
		snprintf(msg, sizeof(msg), "uuid must not be the null uuid");
		rc = -EINVAL;
	}
	if (rc != 0) {
		cb(cb_arg, rc, msg);
		return;
	}
	ctx = calloc(1, sizeof(*ctx));
	if (ctx == NULL) {
		cb(cb_arg, -ENOMEM, "out of memory");
		return;
	}
	ctx->is_start = false;
	ctx->creq = *req;
	ctx->nlegs = req->nlegs;
	ctx->cb = cb;
	ctx->cb_arg = cb_arg;
	for (i = 0; i < ctx->nlegs; i++) {
		ctx->leg_names[i] = ctx->creq.legs[i];
	}
	rc = dnv_cs_begin(ctx, ctx->creq.name, req->term, ctx->creq.lease_group, req->lease_ms,
			  req->deadline_ms, req->rate_mib_s, msg, sizeof(msg));
	if (rc != 0) {
		free(ctx);
		cb(cb_arg, rc, msg);
	}
}

/* An answer of dnv_api_start before anything was opened: DESIGN 13, it
 * says that nothing was written. */
static void
dnv_start_answer_unwritten(dnv_api_cb cb, void *cb_arg, int rc, const char *msg)
{
	char text[256 + sizeof(DNV_START_UNWRITTEN)];

	snprintf(text, sizeof(text), "%s%s", DNV_START_UNWRITTEN, msg);
	cb(cb_arg, rc, text);
}

/* App thread: the checks of a start's parameters that need no leg (the
 * start and its dry run). Returns 0 or -EINVAL with msg. */
static int
dnv_start_check_req(const struct dnv_start_req *req, char *msg, size_t len)
{
	int rc;

	if (dnv_check_str(req->name, DNV_MAX_NAME) != 0) {
		snprintf(msg, len, "invalid mirror name");
		return -EINVAL;
	}
	rc = dnv_cs_check_legs(req->name, req->legs, req->nlegs, DNV_MIRROR_MAX_SLOTS, msg, len);
	if (rc != 0) {
		return rc;
	}
	if (req->has_uuid && spdk_uuid_is_null(&req->uuid)) {
		snprintf(msg, len, "uuid must not be the null uuid");
		return -EINVAL;
	}
	return 0;
}

void
dnv_api_start(const struct dnv_start_req *req, dnv_api_cb cb, void *cb_arg)
{
	struct dnv_cs_ctx *ctx;
	char msg[256];
	int rc = 0, i;

	DNV_ASSERT_APP();
	msg[0] = '\0';
	rc = dnv_start_check_req(req, msg, sizeof(msg));
	if (rc != 0) {
		dnv_start_answer_unwritten(cb, cb_arg, rc, msg);
		return;
	}
	ctx = calloc(1, sizeof(*ctx));
	if (ctx == NULL) {
		dnv_start_answer_unwritten(cb, cb_arg, -ENOMEM, "out of memory");
		return;
	}
	ctx->is_start = true;
	ctx->sreq = *req;
	ctx->nlegs = req->nlegs;
	ctx->cb = cb;
	ctx->cb_arg = cb_arg;
	ctx->resync_source = -1;
	for (i = 0; i < ctx->nlegs; i++) {
		ctx->leg_names[i] = ctx->sreq.legs[i];
	}
	if (req->force) {
		SPDK_WARNLOG("mirror %s: forced start requested (DESIGN 7.4)\n", req->name);
	}
	rc = dnv_cs_begin(ctx, ctx->sreq.name, req->term, ctx->sreq.lease_group, req->lease_ms,
			  req->deadline_ms, req->rate_mib_s, msg, sizeof(msg));
	if (rc != 0) {
		free(ctx);
		dnv_start_answer_unwritten(cb, cb_arg, rc, msg);
	}
}

/* ------------------------------------------------------------------ */
/* Orderly stop (DESIGN 10)                                             */
/* ------------------------------------------------------------------ */

struct dnv_stop_app {
	struct dnv_mirror	*m;
	dnv_api_cb		cb;
	void			*cb_arg;
	int			rc;
	char			msg[512];
};

static bool
dnv_stop_aborted(struct dnv_stop_ctx *sc)
{
	return dnv_core(sc->m)->teardown || dnv_run_state(sc->m) != DNV_RUN_STOPPING;
}

static void
dnv_stop_cleanup(struct dnv_stop_ctx *sc)
{
	spdk_poller_unregister(&sc->poller);
	if (sc->buf != NULL) {
		spdk_dma_free(sc->buf);
	}
	dnv_core(sc->m)->stop = NULL;
	free(sc);
}

static void
dnv_stop_abort(struct dnv_stop_ctx *sc)
{
	struct dnv_mirror *m = sc->m;
	struct dnv_api_op *op = sc->op;

	dnv_stop_cleanup(sc);
	SPDK_WARNLOG("mirror %s: stop interrupted (%s)\n", m->name,
		     dnv_run_state_str(dnv_run_state(m)));
	dnv_api_done(op, -ECANCELED, "stop of mirror %s interrupted: the mirror is %s", m->name,
		     dnv_run_state_str(dnv_run_state(m)));
}

static void
dnv_stop_finish(struct dnv_stop_ctx *sc, bool orderly, const char *why)
{
	struct dnv_mirror *m = sc->m;
	struct dnv_api_op *op = sc->op;

	/* DESIGN 10 step 5, DESIGN_ISSUES.md 18: nothing is written after the
	 * stop. STOPPED is write-forbidden (dnv_writes_forbidden), so it is set
	 * BEFORE the writer is cancelled: a request made by a cancelled
	 * callback is then refused, a write still in flight (an early,
	 * non-orderly finish) has its result ignored, and a later deadline
	 * exclusion records nothing. core.c itself writes nothing after this
	 * point: the lease check and its probes stop at STOPPED
	 * (dnv_lease_poll, dnv_lease_probe_done), and what follows is the
	 * unregister and the teardown, which write nothing. */
	dnv_run_state_set(m, DNV_RUN_STOPPED);
	if (dnv_core(m)->owner_inited) {
		dnv_sbw_cancel_all(m);
	}
	dnv_stop_cleanup(sc);
	if (orderly) {
		SPDK_NOTICELOG("mirror %s stopped in order\n", m->name);
		dnv_api_done(op, 0, NULL);
	} else {
		SPDK_WARNLOG("mirror %s stopped without the orderly-stop flag: %s\n", m->name, why);
		dnv_api_done(op, 0, "mirror %s stopped without the orderly-stop flag (%s); its "
			     "next start resyncs", m->name, why);
	}
}

static int
dnv_stop_idle_poll(void *arg)
{
	struct dnv_stop_ctx *sc = arg;

	if (dnv_stop_aborted(sc)) {
		dnv_stop_abort(sc);
		return SPDK_POLLER_BUSY;
	}
	if (!dnv_sbw_idle(sc->m)) {
		return SPDK_POLLER_IDLE;
	}
	spdk_poller_unregister(&sc->poller);
	sc->idle_next(sc);
	return SPDK_POLLER_BUSY;
}

/* Run next once the superblock writer is idle. */
static void
dnv_stop_wait_idle(struct dnv_stop_ctx *sc, void (*next)(struct dnv_stop_ctx *sc))
{
	if (dnv_stop_aborted(sc)) {
		dnv_stop_abort(sc);
		return;
	}
	if (dnv_sbw_idle(sc->m)) {
		next(sc);
		return;
	}
	sc->idle_next = next;
	sc->poller = SPDK_POLLER_REGISTER(dnv_stop_idle_poll, sc, DNV_CORE_POLL_US);
	if (sc->poller == NULL) {
		dnv_stop_finish(sc, false, "out of memory");
	}
}

static void dnv_stop_round(struct dnv_stop_ctx *sc);
static void dnv_stop_write_next(struct dnv_stop_ctx *sc);

static void
dnv_stop_orderly_done(struct dnv_mirror *m, int rc, void *arg)
{
	struct dnv_stop_ctx *sc = arg;

	if (dnv_stop_aborted(sc)) {
		dnv_stop_abort(sc);
		return;
	}
	if (rc == 0) {
		dnv_stop_finish(sc, true, NULL);
		return;
	}
	if (rc == -EAGAIN || rc == -EIO) {
		/* DESIGN 10: a failed leg is excluded with the next superblock and
		 * the step is repeated on the rest, with the new key. */
		dnv_stop_wait_idle(sc, dnv_stop_round);
		return;
	}
	dnv_stop_finish(sc, false, "the orderly-stop superblock could not be written");
}

static void
dnv_stop_write_done(struct dnv_batch *b)
{
	struct dnv_stop_ctx *sc = b->arg;
	struct dnv_mirror *m = sc->m;
	const struct dnv_legio *lio;
	enum dnv_fail_reason reason;
	bool refused = false;
	int s, out;

	if (dnv_stop_aborted(sc)) {
		dnv_stop_abort(sc);
		return;
	}
	if (b->failed_mask != 0) {
		for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
			if ((b->failed_mask & (1u << s)) == 0) {
				continue;
			}
			lio = &b->io[s].lio;
			SPDK_WARNLOG("mirror %s: saved-map write failed on leg %s (slot %d)\n",
				     m->name, dnv_leg_label(&m->legs[s]), s);
			/* DESIGN 10: a failure in step 3 fails that leg. */
			reason = lio->nochannel ? DNV_FAIL_NO_CHANNEL : DNV_FAIL_WRITE_ERROR;
			out = dnv_owner_fail_leg(m, (uint8_t)s, reason, lio->sct, lio->sc,
						 UINT64_MAX, NULL);
			if (out == DNV_FAIL_OUTCOME_REFUSED) {
				refused = true;
			}
		}
		if (refused) {
			dnv_stop_finish(sc, false, "a saved-map write failed on the last healthy "
					"leg");
			return;
		}
		dnv_stop_wait_idle(sc, dnv_stop_round);
		return;
	}
	dnv_maparea_advance(sc->bpm, &sc->run, &sc->blk, sc->n);
	dnv_stop_write_next(sc);
}

static const uint64_t *
dnv_stop_map_words(struct dnv_stop_ctx *sc, int map)
{
	struct dnv_mirror *m = sc->m;

	if (map == DNV_MIRROR_MAP_UNVERIFIED) {
		return m->unverified->words;
	}
	return m->legs[map].todo->words;
}

static void
dnv_stop_write_next(struct dnv_stop_ctx *sc)
{
	struct dnv_mirror *m = sc->m;
	struct dnv_batch *b;
	uint8_t *blk;
	uint64_t i;
	int s;

	if (dnv_stop_aborted(sc)) {
		dnv_stop_abort(sc);
		return;
	}
	if (!dnv_maparea_next(sc->maps_present, sc->bpm, &sc->run, &sc->blk, &sc->n)) {
		/* DESIGN 10 step 4: then the orderly-stop superblock. */
		dnv_sbw_write_orderly(m, sc->key.generation, sc->maps_present,
				      dnv_stop_orderly_done, sc);
		return;
	}
	for (i = 0; i < sc->n; i++) {
		blk = (uint8_t *)sc->buf + i * DNV_MIRROR_BLOCK_SIZE;
		if (sc->run < DNV_MIRROR_MAP_COUNT) {
			dnv_map_encode_block(&sc->key, (uint16_t)sc->run, (uint32_t)(sc->blk + i),
					     m->region_count, dnv_stop_map_words(sc, sc->run), blk);
		} else {
			dnv_map_encode_positions(&sc->key, &sc->pos, blk);
		}
	}
	b = dnv_batch_alloc(m, dnv_stop_write_done, sc);
	if (b == NULL) {
		dnv_stop_finish(sc, false, "out of memory");
		return;
	}
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if ((sc->targets & (1u << s)) != 0) {
			dnv_batch_add(b, (uint8_t)s, DNV_LEGIO_WRITE, sc->buf,
				      dnv_maparea_block(sc->bpm, sc->run, sc->blk), sc->n);
		}
	}
	dnv_batch_go(b);
}

/* One attempt: saved maps to every healthy leg, then the orderly superblock. */
static void
dnv_stop_round(struct dnv_stop_ctx *sc)
{
	struct dnv_mirror *m = sc->m;
	uint8_t healthy;
	size_t align;
	int s;

	if (dnv_stop_aborted(sc)) {
		dnv_stop_abort(sc);
		return;
	}
	/* DESIGN 10 step 2: no_orderly -> write nothing more. */
	if (__atomic_load_n(&m->no_orderly, __ATOMIC_SEQ_CST)) {
		dnv_stop_finish(sc, false, "a write failed on every healthy leg in this instance");
		return;
	}
	if (++sc->rounds > DNV_STOP_MAX_ROUNDS) {
		dnv_stop_finish(sc, false, "the saved maps could not be written");
		return;
	}
	healthy = DNV_LS_HEALTHY(__atomic_load_n(&m->legset, __ATOMIC_ACQUIRE));
	sc->targets = 0;
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		if (m->legs[s].state == DNV_LEG_HEALTHY && m->legs[s].desc != NULL) {
			sc->targets |= (uint8_t)(1u << s);
		}
	}
	if (sc->targets == 0 || sc->targets != healthy) {
		dnv_stop_finish(sc, false, "a healthy leg cannot be reached");
		return;
	}

	/* DESIGN 3.4: the key of the orderly superblock that will follow. */
	sc->key.term = m->term;
	spdk_uuid_copy(&sc->key.instance, &m->instance);
	sc->key.generation = dnv_sbw_next_gen(m);

	/* DESIGN 10 step 3: the todo bitmap of each out or filling member that
	 * has one (DESIGN_ISSUES 10: members only), the unverified bitmap if a
	 * resync is unfinished, and the positions. Only a todo that is a real
	 * missed map (todo_known) is saved: a todo still waiting for its data
	 * bitmap would claim the leg missed nothing. Without a map the leg gets
	 * a full compare, which is slower and never wrong (3.4). */
	memset(&sc->pos, 0, sizeof(sc->pos));
	sc->maps_present = 0;
	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		struct dnv_mirror_leg *leg = &m->legs[s];

		sc->pos.fill_pos[s] = leg->fill_pos;
		sc->pos.fill_mode[s] = (uint8_t)leg->fill_mode;
		if (leg->in_sb && leg->state != DNV_LEG_HEALTHY && leg->state != DNV_LEG_EMPTY &&
		    leg->todo != NULL && leg->todo_known) {
			sc->maps_present |= (uint8_t)(1u << s);
		}
	}
	if (!dnv_bitmap_empty(m->unverified)) {
		sc->maps_present |= (uint8_t)(1u << DNV_MIRROR_MAP_UNVERIFIED);
		sc->pos.resync_active = 1;
	}
	sc->pos.resync_source = m->resync_source >= 0 ? (uint8_t)m->resync_source :
				DNV_MIRROR_NO_SOURCE;
	sc->pos.resync_pos = m->resync_pos;
	sc->pos.maps_present = sc->maps_present;

	sc->bpm = dnv_map_blocks_per_map(m->region_count);
	if (dnv_maparea_block(sc->bpm, DNV_MAP_POSITIONS_RUN, 0) >= m->data_offset_blocks) {
		dnv_stop_finish(sc, false, "the saved-map area is too small");
		return;
	}
	align = dnv_buf_align(m, sc->targets);
	if (sc->buf != NULL && sc->buf_align < align) {
		spdk_dma_free(sc->buf);
		sc->buf = NULL;
	}
	if (sc->buf == NULL) {
		sc->buf = spdk_dma_zmalloc((size_t)DNV_MAP_IO_BLOCKS * DNV_MIRROR_BLOCK_SIZE, align,
					   NULL);
		if (sc->buf == NULL) {
			dnv_stop_finish(sc, false, "out of memory");
			return;
		}
		sc->buf_align = align;
	}
	SPDK_DEBUGLOG(dnv_mirror, "mirror %s: saving maps 0x%x with generation %" PRIu64
		      " to legs 0x%x\n", m->name, sc->maps_present, sc->key.generation,
		      sc->targets);
	sc->run = 0;
	sc->blk = 0;
	dnv_stop_write_next(sc);
}

static void
dnv_stop_loops_done(struct dnv_mirror *m, void *arg)
{
	struct dnv_stop_ctx *sc = arg;

	dnv_stop_wait_idle(sc, dnv_stop_round);
}

/* DESIGN 10 step 1: wait for the IO in flight, then stop the loops. */
static int
dnv_stop_io_poll(void *arg)
{
	struct dnv_stop_ctx *sc = arg;
	struct dnv_mirror *m = sc->m;

	if (dnv_stop_aborted(sc)) {
		dnv_stop_abort(sc);
		return SPDK_POLLER_BUSY;
	}
	if (__atomic_load_n(&m->pieces_inflight, __ATOMIC_SEQ_CST) != 0) {
		return SPDK_POLLER_IDLE;
	}
	spdk_poller_unregister(&sc->poller);
	if (dnv_core(m)->fill_inited) {
		dnv_fill_stop_all(m, dnv_stop_loops_done, sc);
	} else {
		dnv_stop_loops_done(m, sc);
	}
	return SPDK_POLLER_BUSY;
}

static void
dnv_stop_owner(struct dnv_mirror *m, struct dnv_api_op *op)
{
	struct dnv_core *cp = dnv_core(m);
	struct dnv_stop_ctx *sc;
	int s = dnv_run_state(m);

	if (s != DNV_RUN_RUNNING || cp->stop != NULL) {
		dnv_api_done(op, s == DNV_RUN_FROZEN ? -EPERM : -EBUSY,
			     "mirror %s is %s; only a running mirror can be stopped%s", m->name,
			     dnv_run_state_str(s),
			     s == DNV_RUN_FROZEN ? " (a frozen one is deleted)" : "");
		return;
	}
	sc = calloc(1, sizeof(*sc));
	if (sc == NULL) {
		dnv_api_done(op, -ENOMEM, NULL);
		return;
	}
	sc->m = m;
	sc->op = op;
	sc->poller = SPDK_POLLER_REGISTER(dnv_stop_io_poll, sc, DNV_CORE_POLL_US);
	if (sc->poller == NULL) {
		free(sc);
		dnv_api_done(op, -ENOMEM, NULL);
		return;
	}
	cp->stop = sc;
	/* DESIGN 10 step 1: stop taking IO (new IO fails). If no other mirror
	 * of the group runs, the lease flag reads 2 from here on, before the
	 * stop writes its saved maps and its superblock. */
	dnv_run_state_set(m, DNV_RUN_STOPPING);
	SPDK_NOTICELOG("mirror %s: orderly stop\n", m->name);
}

static void
dnv_stop_unreg_done(void *arg, int rc)
{
	struct dnv_stop_app *sa = arg;

	if (rc != 0 && rc != -EBUSY) {
		sa->cb(sa->cb_arg, rc, "the bdev could not be unregistered");
	} else {
		sa->cb(sa->cb_arg, 0, sa->msg[0] != '\0' ? sa->msg : NULL);
	}
	free(sa);
}

static void
dnv_stop_app_cb(void *cb_arg, int rc, const char *msg)
{
	struct dnv_stop_app *sa = cb_arg;
	struct dnv_mirror *m = sa->m;
	struct dnv_core *cp;

	if (rc != 0 || m == NULL) {
		sa->cb(sa->cb_arg, rc, msg);
		free(sa);
		return;
	}
	snprintf(sa->msg, sizeof(sa->msg), "%s", msg != NULL ? msg : "");
	cp = dnv_core(m);
	if (cp->torn_down || !m->registered) {
		/* Someone else (delete, shutdown) unregisters it. */
		dnv_stop_unreg_done(sa, 0);
		return;
	}
	/* DESIGN 10 step 5: unregister; destruct closes the legs. */
	cp->torn_down = true;
	spdk_bdev_unregister(&m->bdev, dnv_stop_unreg_done, sa);
}

void
dnv_api_stop(const char *name, dnv_api_cb cb, void *cb_arg)
{
	struct dnv_stop_app *sa;

	DNV_ASSERT_APP();
	sa = calloc(1, sizeof(*sa));
	if (sa == NULL) {
		cb(cb_arg, -ENOMEM, "out of memory");
		return;
	}
	sa->cb = cb;
	sa->cb_arg = cb_arg;
	sa->m = dnv_mirror_find(name);
	/* On a lookup failure dnv_api_dispatch calls dnv_stop_app_cb with an
	 * error, which frees sa. */
	dnv_api_dispatch(name, dnv_stop_owner, dnv_stop_app_cb, sa, NULL, NULL);
}

/* ------------------------------------------------------------------ */
/* Delete and destruct (DESIGN 11.3, 13)                                */
/* ------------------------------------------------------------------ */

struct dnv_del_app {
	struct dnv_mirror	*m;
	dnv_api_cb		cb;
	void			*cb_arg;
};

static void
dnv_delete_loops_done(struct dnv_mirror *m, void *arg)
{
	dnv_api_done(arg, 0, NULL);
}

static void
dnv_delete_parked_done(struct dnv_mirror *m, void *arg)
{
	struct dnv_core *cp = dnv_core(m);

	if (cp->owner_inited) {
		dnv_sbw_cancel_all(m);
	}
	if (cp->fill_inited) {
		dnv_fill_stop_all(m, dnv_delete_loops_done, arg);
	} else {
		dnv_delete_loops_done(m, arg);
	}
}

static void
dnv_delete_owner(struct dnv_mirror *m, struct dnv_api_op *op)
{
	/* DESIGN 11.3: delete writes nothing; fail parked IO, cancel the
	 * writer, stop the loops (a stop in progress sees DELETING and ends). */
	dnv_run_state_set(m, DNV_RUN_DELETING);
	SPDK_NOTICELOG("mirror %s: delete\n", m->name);
	if (m->io_device_registered) {
		dnv_ch_fail_parked(m, dnv_delete_parked_done, op);
	} else {
		dnv_delete_parked_done(m, op);
	}
}

static void
dnv_delete_unreg_done(void *arg, int rc)
{
	struct dnv_del_app *da = arg;

	da->cb(da->cb_arg, rc == -EBUSY ? 0 : rc,
	       (rc != 0 && rc != -EBUSY) ? "the bdev could not be unregistered" : NULL);
	free(da);
}

static void
dnv_delete_app_cb(void *cb_arg, int rc, const char *msg)
{
	struct dnv_del_app *da = cb_arg;
	struct dnv_mirror *m = da->m;

	if (rc != 0 || m == NULL) {
		da->cb(da->cb_arg, rc, msg);
		free(da);
		return;
	}
	if (!m->registered) {
		dnv_delete_unreg_done(da, 0);
		return;
	}
	/* Destruct (below) closes the legs; the reply waits for it. */
	spdk_bdev_unregister(&m->bdev, dnv_delete_unreg_done, da);
}

void
dnv_api_delete(const char *name, dnv_api_cb cb, void *cb_arg)
{
	struct dnv_del_app *da;
	struct dnv_mirror *m;

	DNV_ASSERT_APP();
	da = calloc(1, sizeof(*da));
	if (da == NULL) {
		cb(cb_arg, -ENOMEM, "out of memory");
		return;
	}
	da->cb = cb;
	da->cb_arg = cb_arg;
	m = dnv_mirror_find(name);
	da->m = m;
	if (dnv_api_dispatch(name, dnv_delete_owner, dnv_delete_app_cb, da, NULL, NULL) == NULL) {
		return;	/* dnv_delete_app_cb already replied and freed da */
	}
	/* From now on the mirror cannot be found (a second delete gets ENODEV). */
	dnv_core(m)->torn_down = true;
}

static void
dnv_destruct_parked_done(struct dnv_mirror *m, void *arg)
{
	dnv_teardown_start(m);
}

static void
dnv_destruct_owner(void *arg)
{
	struct dnv_mirror *m = arg;
	struct dnv_core *cp = dnv_core(m);

	DNV_ASSERT_OWNER(m);
	if (cp->teardown) {
		return;	/* a teardown in progress releases the bdev */
	}
	/* At app shutdown too, destruct behaves like delete: write nothing. */
	dnv_run_state_set(m, DNV_RUN_DELETING);
	if (m->io_device_registered) {
		dnv_ch_fail_parked(m, dnv_destruct_parked_done, NULL);
	} else {
		dnv_teardown_start(m);
	}
}

/* bdev fn_table destruct (app thread): asynchronous, returns 1. */
static int
dnv_bdev_destruct(void *ctx)
{
	struct dnv_mirror *m = ctx;
	struct dnv_core *cp = dnv_core(m);
	int rc;

	DNV_ASSERT_APP();
	cp->torn_down = true;
	cp->visible = false;
	cp->destructing = true;
	/* Leave the registry first: see the comment at the top of the file. */
	dnv_registry_remove(m);
	rc = spdk_thread_send_msg(m->owner_thread, dnv_destruct_owner, m);
	if (rc != 0) {
		SPDK_ERRLOG("mirror %s: cannot reach its owner thread to destruct: %s\n", m->name,
			    spdk_strerror(-rc));
		cp->destructing = false;
		return rc;
	}
	return 1;
}

/* ------------------------------------------------------------------ */
/* Freeze API (DESIGN 11.3, 13)                                         */
/* ------------------------------------------------------------------ */

static void
dnv_freeze_one_owner(struct dnv_mirror *m, struct dnv_api_op *op)
{
	dnv_mirror_freeze_owner(m, "dnv_mirror_freeze");
	dnv_api_done(op, 0, NULL);
}

struct dnv_gfreeze_ctx;

struct dnv_gfreeze_item {
	struct dnv_gfreeze_ctx	*ctx;
	struct dnv_mirror	*m;
};

struct dnv_gfreeze_ctx {
	dnv_api_cb		cb;
	void			*cb_arg;
	int			pending;
	int			count;
	char			group[DNV_MAX_NAME];
	uint64_t		term;
	struct dnv_gfreeze_item	items[];
};

static void
dnv_gfreeze_finish(struct dnv_gfreeze_ctx *ctx)
{
	char msg[DNV_MAX_NAME + 96];

	snprintf(msg, sizeof(msg), "lease of group %s term %" PRIu64 " marked lost; %d mirror(s) "
		 "frozen", ctx->group, ctx->term, ctx->count);
	ctx->cb(ctx->cb_arg, 0, msg);
	free(ctx);
}

static void
dnv_gfreeze_back(void *arg)
{
	struct dnv_gfreeze_item *it = arg;
	struct dnv_gfreeze_ctx *ctx = it->ctx;

	if (--ctx->pending == 0) {
		dnv_gfreeze_finish(ctx);
	}
}

static void
dnv_gfreeze_owner(void *arg)
{
	struct dnv_gfreeze_item *it = arg;

	dnv_mirror_freeze_owner(it->m, "its lease group was frozen by dnv_mirror_freeze");
	dnv_send_app(dnv_gfreeze_back, it);
}

void
dnv_api_freeze(const char *name, const char *group, uint64_t term, bool by_group,
	       dnv_api_cb cb, void *cb_arg)
{
	struct dnv_gfreeze_ctx *ctx;
	struct dnv_lease *lease;
	struct dnv_mirror *m;
	int n = 0, i;

	DNV_ASSERT_APP();
	if (!by_group) {
		dnv_api_dispatch(name, dnv_freeze_one_owner, cb, cb_arg, NULL, NULL);
		return;
	}
	if (dnv_check_str(group, DNV_MAX_NAME) != 0) {
		cb(cb_arg, -EINVAL, "lease_group is required");
		return;
	}
	lease = dnv_lease_get(group, term);
	if (lease == NULL) {
		cb(cb_arg, -ENOMEM, "out of memory");
		return;
	}
	/* dnv_lease_lose semantics for the group: the flag first (the gate
	 * stops serving), then every mirror of the group freezes. */
	if (dnv_lease_set_lost(lease)) {
		SPDK_WARNLOG("lease of group %s term %" PRIu64 " marked lost by "
			     "dnv_mirror_freeze\n", group, term);
	}
	pthread_mutex_lock(&g_registry_mutex);
	TAILQ_FOREACH(m, &g_mirrors, link) {
		if (m->lease == lease) {
			n++;
		}
	}
	ctx = calloc(1, sizeof(*ctx) + (size_t)n * sizeof(ctx->items[0]));
	if (ctx != NULL) {
		i = 0;
		TAILQ_FOREACH(m, &g_mirrors, link) {
			if (m->lease == lease && i < n) {
				ctx->items[i].ctx = ctx;
				ctx->items[i].m = m;
				i++;
			}
		}
		ctx->count = i;
	}
	pthread_mutex_unlock(&g_registry_mutex);
	if (ctx == NULL) {
		/* Every lease poller sees the flag and freezes its mirror. */
		cb(cb_arg, -ENOMEM, "out of memory; the lease is marked lost");
		return;
	}
	ctx->cb = cb;
	ctx->cb_arg = cb_arg;
	ctx->term = term;
	snprintf(ctx->group, sizeof(ctx->group), "%s", group);
	ctx->pending = ctx->count;
	for (i = 0; i < ctx->count; i++) {
		/* Sent before the app thread returns to its loop: processed before
		 * any teardown of these mirrors can finish (see the top). */
		if (spdk_thread_send_msg(ctx->items[i].m->owner_thread, dnv_gfreeze_owner,
					 &ctx->items[i]) != 0) {
			SPDK_ERRLOG("mirror %s: cannot reach its owner thread to freeze it\n",
				    ctx->items[i].m->name);
			ctx->pending--;
		}
	}
	if (ctx->pending == 0) {
		dnv_gfreeze_finish(ctx);
	}
}

/* ------------------------------------------------------------------ */
/* Status (DESIGN 13, R15)                                              */
/* ------------------------------------------------------------------ */

static uint64_t
dnv_count_unverified(const struct dnv_mirror *m)
{
	uint64_t i, v, n = 0;

	if (m->unverified == NULL) {
		return 0;
	}
	for (i = 0; i < m->unverified->nwords; i++) {
		v = __atomic_load_n(&m->unverified->words[i], __ATOMIC_RELAXED);
		if (m->failmark != NULL) {
			v |= __atomic_load_n(&m->failmark->words[i], __ATOMIC_RELAXED);
		}
		n += (uint64_t)__builtin_popcountll(v);
	}
	return n;
}

#define DNV_LOAD(x)	__atomic_load_n(&(x), __ATOMIC_RELAXED)

void
dnv_mirror_status_fill(struct dnv_mirror *m, struct dnv_mirror_status *st)
{
	uint64_t now = spdk_get_ticks(), last;
	int s;

	DNV_ASSERT_OWNER(m);
	memset(st, 0, sizeof(*st));
	snprintf(st->name, sizeof(st->name), "%s", m->name);
	spdk_uuid_fmt_lower(st->uuid, sizeof(st->uuid), &m->uuid);
	st->state = dnv_run_state_str(dnv_run_state(m));
	st->term = m->term;
	spdk_uuid_fmt_lower(st->instance, sizeof(st->instance), &m->instance);
	st->generation = m->sbw.last_gen;
	st->durable_generation = __atomic_load_n(&m->durable_gen, __ATOMIC_ACQUIRE);
	st->region_size = m->region_blocks * m->block_size;
	st->region_count = m->region_count;
	st->block_size = m->block_size;
	st->size = m->data_blocks * m->block_size;
	st->data_offset = m->data_offset_blocks * m->block_size;
	st->forced = m->forced;
	st->clean_start = m->clean_start;
	st->no_orderly = __atomic_load_n(&m->no_orderly, __ATOMIC_ACQUIRE);
	/* Also true while the writer makes no progress for longer than the
	 * deadline: a superblock write still in flight past it (its deadline
	 * reset should have ended it), or writes held over the durable
	 * generation past it. The lease check loses the lease once either lasts
	 * a whole lease; it stays true when frozen. */
	st->sb_stuck = m->sbw.stuck || dnv_sb_busy_ticks(m, now) > m->deadline_ticks ||
		       dnv_sb_held_ticks(m, now) > m->deadline_ticks;

	for (s = 0; s < DNV_MIRROR_MAX_SLOTS; s++) {
		struct dnv_mirror_leg *leg = &m->legs[s];
		struct dnv_leg_status *ls = &st->legs[s];
		struct dnv_bitmap *todo = __atomic_load_n(&leg->todo, __ATOMIC_ACQUIRE);

		ls->slot = s;
		if (!spdk_uuid_is_null(&leg->uuid)) {
			spdk_uuid_fmt_lower(ls->uuid, sizeof(ls->uuid), &leg->uuid);
		}
		if (leg->bdev_name != NULL) {
			snprintf(ls->bdev, sizeof(ls->bdev), "%s", leg->bdev_name);
		}
		ls->state = dnv_leg_state_str(leg->state);
		ls->has_failure = leg->failure.reason != DNV_FAIL_NONE;
		ls->failure = leg->failure;
		switch (leg->state) {
		case DNV_LEG_HEALTHY:
		case DNV_LEG_EMPTY:
			ls->missed_known = true;
			ls->missed_regions = 0;
			break;
		default:
			/* "missed_regions (or unknown)": no map = unknown history. */
			ls->missed_known = todo != NULL &&
					   (leg->todo_known || leg->state == DNV_LEG_FILLING);
			ls->missed_regions = todo != NULL ? dnv_bitmap_count(todo) : 0;
			break;
		}
		ls->fill_mode = leg->fill_mode;
		ls->fill_done = leg->fill_done;
		ls->fill_total = leg->fill_total;
		if (leg->desc != NULL) {
			last = __atomic_load_n(&leg->last_contact, __ATOMIC_RELAXED);
			ls->ms_since_contact = (int64_t)dnv_ticks_to_ms(now > last ? now - last :
							0);
		} else {
			ls->ms_since_contact = -1;
		}
		ls->ios = DNV_LOAD(leg->ios);
		ls->errors = DNV_LOAD(leg->errors);
		ls->resets = DNV_LOAD(leg->resets);
	}

	st->resync.active = m->resync_active;
	st->resync.source_slot = m->resync_active ? m->resync_source : -1;
	st->resync.unverified = dnv_count_unverified(m);
	st->resync.total = m->data_bitmap != NULL ? dnv_bitmap_count(m->data_bitmap) :
			   m->region_count;
	st->resync.position = m->resync_pos;

	st->data_bitmap.wanted = m->data_wanted;
	st->data_bitmap.token = m->data_wanted ? m->data_token : 0;
	st->data_bitmap.given = m->data_bitmap != NULL;

	st->scrub.active = m->scrub_active;
	st->scrub.done = m->scrub_done;
	st->scrub.total = m->scrub_total;
	st->scrub.mismatches = m->scrub_mismatches;
	st->scrub.nrecorded = spdk_min(m->scrub_nrecorded, (uint32_t)DNV_SCRUB_MAX_RECORDED);
	memcpy(st->scrub.recorded, m->scrub_recorded,
	       (size_t)st->scrub.nrecorded * sizeof(st->scrub.recorded[0]));
	/* DESIGN 9.3, 13: the last fill stopped for want of a readable source. */
	st->fill_stop = m->fill_stop;

	if (m->lease != NULL) {
		uint64_t until = dnv_lease_valid_until(m->lease);

		snprintf(st->lease.group, sizeof(st->lease.group), "%s", m->lease->group);
		st->lease.term = m->lease->term;
		/* Both from one read of the flag (dnv_mirror_lease.c). */
		dnv_lease_status(m->lease, &st->lease.held, &st->lease.serving);
		/* DESIGN 11.2, 13: the lease's expiry, against the clock. */
		st->lease.has_expiry = until != 0;
		st->lease.valid_for_ms = until >= now ? (int64_t)dnv_ticks_to_ms(until - now) :
					 -(int64_t)dnv_ticks_to_ms(now - until);
	}
	st->lease.lease_ms = m->lease_ms;

	st->counters.reads = DNV_LOAD(m->cnt.reads);
	st->counters.writes = DNV_LOAD(m->cnt.writes);
	st->counters.write_zeroes = DNV_LOAD(m->cnt.write_zeroes);
	st->counters.unmaps = DNV_LOAD(m->cnt.unmaps);
	st->counters.read_errors = DNV_LOAD(m->cnt.read_errors);
	st->counters.write_errors = DNV_LOAD(m->cnt.write_errors);
	st->counters.read_retries = DNV_LOAD(m->cnt.read_retries);
	st->counters.failed_up = DNV_LOAD(m->cnt.failed_up);
	st->counters.parked_durable = DNV_LOAD(m->cnt.parked_durable);
	st->counters.parked_barrier = DNV_LOAD(m->cnt.parked_barrier);
	st->counters.equalized_regions = DNV_LOAD(m->cnt.equalized_regions);
	st->counters.equalize_writes = DNV_LOAD(m->cnt.equalize_writes);
	st->counters.copied_regions = DNV_LOAD(m->cnt.copied_regions);
	st->counters.compared_regions = DNV_LOAD(m->cnt.compared_regions);
	st->counters.resets = DNV_LOAD(m->cnt.resets);
	st->counters.sb_writes = m->sbw.writes;
	st->counters.sb_failures = m->sbw.failures;

	st->deadline_ms = m->deadline_ms;
	st->rate_mib_s = m->rate_mib_s;
}

struct dnv_get_ctx {
	dnv_api_status_cb		cb;
	void				*cb_arg;
	bool				single;
	int				count;
	int				next;
	int				nfilled;
	struct dnv_mirror_status	*st;
	struct dnv_mirror		*mirrors[];
};

static void dnv_get_step(struct dnv_get_ctx *ctx);

static void
dnv_get_back(void *arg)
{
	struct dnv_get_ctx *ctx = arg;

	ctx->nfilled++;
	ctx->next++;
	dnv_get_step(ctx);
}

static void
dnv_get_owner(void *arg)
{
	struct dnv_get_ctx *ctx = arg;

	dnv_mirror_status_fill(ctx->mirrors[ctx->next], &ctx->st[ctx->nfilled]);
	dnv_send_app(dnv_get_back, ctx);
}

/* App thread: visit the mirrors one after another, each on its owner. */
static void
dnv_get_step(struct dnv_get_ctx *ctx)
{
	struct dnv_mirror *m;
	int i;

	while (ctx->next < ctx->count) {
		m = ctx->mirrors[ctx->next];
		if (!dnv_core(m)->torn_down &&
		    spdk_thread_send_msg(m->owner_thread, dnv_get_owner, ctx) == 0) {
			return;
		}
		ctx->next++;
	}
	if (ctx->single && ctx->nfilled == 0) {
		ctx->cb(ctx->cb_arg, -ENODEV, NULL, 0);
	} else {
		ctx->cb(ctx->cb_arg, 0, ctx->st, ctx->nfilled);
	}
	for (i = 0; i < ctx->count; i++) {
		dnv_core_unpin(ctx->mirrors[i]);
	}
	free(ctx->st);
	free(ctx);
}

void
dnv_api_get(const char *name, dnv_api_status_cb cb, void *cb_arg)
{
	struct dnv_get_ctx *ctx;
	struct dnv_mirror *m;
	int n = 0, i;

	DNV_ASSERT_APP();
	if (name != NULL) {
		m = dnv_mirror_find(name);
		if (m == NULL) {
			cb(cb_arg, -ENODEV, NULL, 0);
			return;
		}
		ctx = calloc(1, sizeof(*ctx) + sizeof(ctx->mirrors[0]));
		if (ctx == NULL) {
			cb(cb_arg, -ENOMEM, NULL, 0);
			return;
		}
		ctx->single = true;
		ctx->mirrors[0] = m;
		n = 1;
	} else {
		pthread_mutex_lock(&g_registry_mutex);
		TAILQ_FOREACH(m, &g_mirrors, link) {
			if (dnv_core(m)->visible && !dnv_core(m)->torn_down) {
				n++;
			}
		}
		ctx = calloc(1, sizeof(*ctx) + (size_t)n * sizeof(ctx->mirrors[0]));
		if (ctx != NULL) {
			i = 0;
			TAILQ_FOREACH(m, &g_mirrors, link) {
				if (dnv_core(m)->visible && !dnv_core(m)->torn_down && i < n) {
					ctx->mirrors[i++] = m;
				}
			}
			n = i;
		}
		pthread_mutex_unlock(&g_registry_mutex);
		if (ctx == NULL) {
			cb(cb_arg, -ENOMEM, NULL, 0);
			return;
		}
	}
	if (n > 0) {
		ctx->st = calloc((size_t)n, sizeof(*ctx->st));
		if (ctx->st == NULL) {
			free(ctx);
			cb(cb_arg, -ENOMEM, NULL, 0);
			return;
		}
	}
	ctx->cb = cb;
	ctx->cb_arg = cb_arg;
	ctx->count = n;
	for (i = 0; i < n; i++) {
		dnv_core_pin(ctx->mirrors[i]);
	}
	dnv_get_step(ctx);
}

/* --- options (DESIGN 13) --- */

struct dnv_opts_args {
	bool		has_rate;
	uint64_t	rate_mib_s;
	bool		has_deadline;
	uint32_t	deadline_ms;
};

static void
dnv_opts_fill(struct dnv_api_op *op, void *ctx)
{
	const struct dnv_opts_args *a = ctx;

	op->b1 = a->has_rate;
	op->u1 = a->rate_mib_s;
	op->b2 = a->has_deadline;
	op->u2 = a->deadline_ms;
}

static void
dnv_opts_owner(struct dnv_mirror *m, struct dnv_api_op *op)
{
	if (op->b1) {
		m->rate_mib_s = op->u1;	/* R16: the fill/resync rate limiter reads it */
	}
	if (op->b2) {
		m->deadline_ms = (uint32_t)op->u2;
		/* DESIGN 5.7: channels read the deadline in ticks. */
		__atomic_store_n(&m->deadline_ticks, dnv_ms_to_ticks(op->u2), __ATOMIC_RELAXED);
	}
	dnv_api_done(op, 0, NULL);
}

void
dnv_api_set_options(const char *name, bool has_rate, uint64_t rate_mib_s, bool has_deadline,
		    uint32_t deadline_ms, dnv_api_cb cb, void *cb_arg)
{
	struct dnv_opts_args a = {
		.has_rate = has_rate,
		.rate_mib_s = rate_mib_s,
		.has_deadline = has_deadline,
		.deadline_ms = deadline_ms,
	};

	DNV_ASSERT_APP();
	if (has_deadline && deadline_ms == 0) {
		cb(cb_arg, -EINVAL, "deadline_ms must be greater than 0");
		return;
	}
	dnv_api_dispatch(name, dnv_opts_owner, cb, cb_arg, dnv_opts_fill, &a);
}

/* ------------------------------------------------------------------ */
/* Superblock read of any bdev (DESIGN 13, app thread)                  */
/* ------------------------------------------------------------------ */

struct dnv_sbread;

/*
 * The end of one superblock read: rc 0 with both slots tried (slot_rc of
 * each, the 8 KiB in buf); -EIO both reads failed; -ETIMEDOUT a read passed
 * its deadline; another negative errno with msg when the bdev could not be
 * opened or checked (opened false) or a read not submitted. Runs once; r is
 * valid only during the call.
 */
typedef void (*dnv_sbread_fn)(void *arg, int rc, const char *msg, const struct dnv_sbread *r);

/* One read of a bdev's two superblock slots, a read per slot: its
 * descriptor lives only while its reads run. */
struct dnv_sbread {
	char				bdev_name[DNV_MAX_NAME];
	struct spdk_bdev_desc		*desc;
	struct spdk_bdev		*bdev;
	struct spdk_io_channel		*ch;
	void				*buf;
	uint64_t			slot_blocks;	/* one slot in the bdev's blocks */
	uint64_t			num_blocks;	/* the bdev's size in its blocks */
	uint32_t			block_size;
	uint32_t			deadline_ms;
	int				slot;		/* the slot being read: 0 A, 1 B */
	int				slot_rc[2];
	bool				opened;		/* opened and checked; reads started */
	struct spdk_poller		*timer;
	struct spdk_bdev_io_wait_entry	wait;
	dnv_sbread_fn			fn;
	void				*fn_arg;
	bool				answered;
};

static void
dnv_sbread_event_cb(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
	/* Nothing to do on any event: the descriptor closes as soon as its
	 * reads end, and a removal waits for that. */
	(void)type;
	(void)bdev;
	(void)ctx;
}

static void
dnv_sbread_answer(struct dnv_sbread *r, int rc, const char *msg)
{
	if (r->answered) {
		return;
	}
	r->answered = true;
	r->fn(r->fn_arg, rc, msg, r);
}

static void
dnv_sbread_release(struct dnv_sbread *r)
{
	spdk_poller_unregister(&r->timer);
	if (r->ch != NULL) {
		spdk_put_io_channel(r->ch);
	}
	if (r->desc != NULL) {
		spdk_bdev_close(r->desc);
	}
	if (r->buf != NULL) {
		spdk_dma_free(r->buf);
	}
	free(r);
}

static void dnv_sbread_end(struct dnv_sbread *r, int rc, const char *fmt, ...)
__attribute__((format(printf, 3, 4)));

/* Answer (unless answered) with rc and the message, then release. */
static void
dnv_sbread_end(struct dnv_sbread *r, int rc, const char *fmt, ...)
{
	char msg[256];
	va_list ap;

	va_start(ap, fmt);
	vsnprintf(msg, sizeof(msg), fmt, ap);
	va_end(ap);
	dnv_sbread_answer(r, rc, msg);
	dnv_sbread_release(r);
}

static int dnv_sbread_timer(void *arg);
static void dnv_sbread_submit(void *arg);

/* Start the read of slot r->slot, with a deadline of its own. */
static void
dnv_sbread_slot(struct dnv_sbread *r)
{
	spdk_poller_unregister(&r->timer);
	r->timer = SPDK_POLLER_REGISTER(dnv_sbread_timer, r, (uint64_t)r->deadline_ms * 1000u);
	if (r->timer == NULL) {
		dnv_sbread_end(r, -ENOMEM, "no memory to read %s", r->bdev_name);
		return;
	}
	dnv_sbread_submit(r);
}

static void
dnv_sbread_done(struct spdk_bdev_io *bdev_io, bool success, void *arg)
{
	struct dnv_sbread *r = arg;

	spdk_bdev_free_io(bdev_io);
	if (r->answered) {
		/* Answered at the deadline: no further read; close now. */
		dnv_sbread_release(r);
		return;
	}
	r->slot_rc[r->slot] = success ? 0 : -EIO;
	if (r->slot == 0) {
		r->slot = 1;
		dnv_sbread_slot(r);
		return;
	}
	if (r->slot_rc[0] != 0 && r->slot_rc[1] != 0) {
		dnv_sbread_end(r, -EIO, "the reads of both superblock slots of %s failed",
			       r->bdev_name);
		return;
	}
	dnv_sbread_answer(r, 0, NULL);
	dnv_sbread_release(r);
}

/* The deadline: answer now, keep the read (it is never reset, since the
 * bdev may be a running mirror's leg) and close once it ends. */
static int
dnv_sbread_timer(void *arg)
{
	struct dnv_sbread *r = arg;
	char msg[256];

	spdk_poller_unregister(&r->timer);
	snprintf(msg, sizeof(msg), "the read of the superblock slots of %s did not end within "
		 "%u ms", r->bdev_name, (unsigned int)r->deadline_ms);
	SPDK_WARNLOG("%s\n", msg);
	dnv_sbread_answer(r, -ETIMEDOUT, msg);
	return SPDK_POLLER_BUSY;
}

static void
dnv_sbread_submit(void *arg)
{
	struct dnv_sbread *r = arg;
	int rc;

	if (r->answered) {
		/* The deadline passed while the read waited for memory. */
		dnv_sbread_release(r);
		return;
	}
	rc = spdk_bdev_read_blocks(r->desc, r->ch,
				   (uint8_t *)r->buf + (size_t)r->slot * DNV_MIRROR_SB_SIZE,
				   (uint64_t)r->slot * r->slot_blocks, r->slot_blocks,
				   dnv_sbread_done, r);
	if (rc == -ENOMEM) {
		/* DESIGN 5.8 */
		r->wait.bdev = r->bdev;
		r->wait.cb_fn = dnv_sbread_submit;
		r->wait.cb_arg = r;
		rc = spdk_bdev_queue_io_wait(r->bdev, r->ch, &r->wait);
		if (rc == 0) {
			return;
		}
	}
	if (rc != 0) {
		dnv_sbread_end(r, rc, "cannot read the superblock slots of %s: %s", r->bdev_name,
			       spdk_strerror(-rc));
	}
}

/*
 * App thread: open bdev_name read-only and without a claim (any bdev, also
 * one a mirror or another module has claimed: spdk-26.09/lib/bdev/bdev.c:8949),
 * then read slot A, then slot B, each with deadline_ms. leg_checks adds the
 * checks of a leg probe (DESIGN 2, DESIGN_ISSUES 4: 4096-byte blocks, no
 * per-block metadata, room for both slots, with the probe's errnos); without
 * it any block size that divides a slot is read. fn runs exactly once,
 * possibly before the call returns.
 */
static void
dnv_sbread_begin(const char *bdev_name, uint32_t deadline_ms, bool leg_checks, dnv_sbread_fn fn,
		 void *fn_arg)
{
	struct dnv_sbread *r;
	size_t align;
	int rc;

	r = calloc(1, sizeof(*r));
	if (r == NULL) {
		fn(fn_arg, -ENOMEM, spdk_strerror(ENOMEM), NULL);
		return;
	}
	r->fn = fn;
	r->fn_arg = fn_arg;
	r->deadline_ms = deadline_ms != 0 ? deadline_ms : DNV_DEFAULT_DEADLINE_MS;
	if (dnv_check_str(bdev_name, DNV_MAX_NAME) != 0) {
		dnv_sbread_end(r, -EINVAL, "a bdev name of 1 to %d characters is needed",
			       DNV_MAX_NAME - 1);
		return;
	}
	snprintf(r->bdev_name, sizeof(r->bdev_name), "%s", bdev_name);

	rc = spdk_bdev_open_ext(bdev_name, false, dnv_sbread_event_cb, r, &r->desc);
	if (rc != 0) {
		r->desc = NULL;
		if (rc == -ENODEV) {
			dnv_sbread_end(r, rc, "no bdev named %s", bdev_name);
		} else {
			dnv_sbread_end(r, rc, "cannot open %s: %s", bdev_name, spdk_strerror(-rc));
		}
		return;
	}
	r->bdev = spdk_bdev_desc_get_bdev(r->desc);
	r->block_size = spdk_bdev_get_block_size(r->bdev);
	r->num_blocks = spdk_bdev_get_num_blocks(r->bdev);
	if (leg_checks && r->block_size != DNV_MIRROR_BLOCK_SIZE) {
		dnv_sbread_end(r, -EINVAL, "leg %s has %u-byte blocks; only %u is accepted",
			       bdev_name, r->block_size, DNV_MIRROR_BLOCK_SIZE);
		return;
	}
	if (leg_checks && spdk_bdev_get_md_size(r->bdev) != 0) {
		dnv_sbread_end(r, -ENOTSUP, "leg %s has per-block metadata, which the mirror does "
			       "not carry", bdev_name);
		return;
	}
	if (leg_checks && r->num_blocks < DNV_PROBE_BLOCKS) {
		dnv_sbread_end(r, -ENOSPC, "leg %s is too small", bdev_name);
		return;
	}
	if (r->block_size == 0 || DNV_MIRROR_SB_SIZE % r->block_size != 0 ||
	    r->num_blocks < DNV_PROBE_BYTES / r->block_size) {
		dnv_sbread_end(r, -EINVAL, "%s (%" PRIu64 " blocks of %u bytes) cannot hold "
			       "the two %u-byte superblock slots", bdev_name, r->num_blocks,
			       r->block_size, DNV_MIRROR_SB_SIZE);
		return;
	}
	r->slot_blocks = DNV_MIRROR_SB_SIZE / r->block_size;

	align = spdk_max(spdk_bdev_get_buf_align(r->bdev), (size_t)DNV_MIRROR_BLOCK_SIZE);
	r->buf = spdk_dma_zmalloc(DNV_PROBE_BYTES, align, NULL);
	r->ch = r->buf != NULL ? spdk_bdev_get_io_channel(r->desc) : NULL;
	if (r->ch == NULL) {
		dnv_sbread_end(r, -ENOMEM, "no memory or IO channel to read %s", bdev_name);
		return;
	}
	r->opened = true;
	r->slot = 0;
	dnv_sbread_slot(r);
}

/* dnv_api_read_superblock's end of the read. */
static void
dnv_sbread_api_done(void *arg, int rc, const char *msg, const struct dnv_sbread *r)
{
	struct {
		dnv_api_sb_cb	cb;
		void		*cb_arg;
	} *a = arg;
	uint8_t unread = 0;

	if (rc == 0) {
		unread = (uint8_t)((r->slot_rc[0] != 0 ? 1u : 0u) | (r->slot_rc[1] != 0 ? 2u : 0u));
	}
	a->cb(a->cb_arg, rc, msg, rc == 0 ? r->buf : NULL, unread);
	free(a);
}

void
dnv_api_read_superblock(const char *bdev_name, dnv_api_sb_cb cb, void *cb_arg)
{
	struct {
		dnv_api_sb_cb	cb;
		void		*cb_arg;
	} *a;

	DNV_ASSERT_APP();
	a = calloc(1, sizeof(*a));
	if (a == NULL) {
		cb(cb_arg, -ENOMEM, spdk_strerror(ENOMEM), NULL, 0);
		return;
	}
	a->cb = cb;
	a->cb_arg = cb_arg;
	dnv_sbread_begin(bdev_name, DNV_DEFAULT_DEADLINE_MS, false, dnv_sbread_api_done, a);
}

/* ------------------------------------------------------------------ */
/* The dry run of a start (DESIGN 7.2, 13, app thread)                  */
/* ------------------------------------------------------------------ */

/* One leg of a dry run, as its read ended. */
struct dnv_dry_rd {
	struct dnv_dry		*d;
	bool			opened;
	int			rc;		/* the read's end (dnv_sbread_fn) */
	char			msg[256];
	struct dnv_start_leg	sl;
	uint64_t		num_blocks;	/* 4096-byte blocks */
};

struct dnv_dry {
	struct dnv_start_req	req;
	dnv_api_dry_cb		cb;
	void			*cb_arg;
	int			pending;	/* legs whose read has not ended, + 1 */
	int			pre_rc;		/* a refusal before any leg (name, module) */
	char			pre_msg[256];
	struct dnv_dry_rd	rd[DNV_MIRROR_MAX_SLOTS];
	struct dnv_start_result	res;
	struct dnv_dry_result	out;
};

static void
dnv_dry_refuse(struct dnv_dry_result *out, int rc, const char *verdict, int bad_leg,
	       const char *msg)
{
	out->would_start = false;
	out->rc = rc;
	out->verdict = verdict;
	out->bad_leg = bad_leg;
	snprintf(out->message, sizeof(out->message), "%s", msg);
}

/* Every leg's read ended: decide as dnv_start_probed does. */
static void
dnv_dry_finish(struct dnv_dry *d)
{
	struct dnv_dry_result *out = &d->out;
	struct dnv_start_result *res = &d->res;
	struct dnv_start_leg sl[DNV_MIRROR_MAX_SLOTS];
	struct dnv_start_input in;
	uint64_t leg_blocks[DNV_MIRROR_MAX_SLOTS];
	const char *leg_names[DNV_MIRROR_MAX_SLOTS];
	char msg[512];
	int i, rc, bad, slot;

	out->bad_leg = -1;
	out->s_leg = -1;
	for (i = 0; i < d->req.nlegs; i++) {
		struct dnv_dry_rd *rd = &d->rd[i];
		struct dnv_dry_leg *l = &out->legs[i];

		l->slot = -1;
		if (!rd->opened) {
			l->read = "open_failed";
		} else if (rd->sl.read_rc != 0) {
			l->read = "unread";
		} else if (rd->sl.slot_unread) {
			l->read = "slot_unread";
		} else if (rd->sl.pick_rc == 0) {
			l->read = "ok";
		} else if (rd->sl.pick_rc == -ENOTSUP) {
			l->read = "unsupported";
		} else if (rd->sl.pick_rc == -EEXIST) {
			l->read = "fork";
		} else {
			l->read = "none";
		}
		if (rd->opened && rd->sl.read_rc == 0 && rd->sl.pick_rc == 0) {
			l->has_sb = true;
			l->leg_uuid = rd->sl.sb.leg_uuid;
			l->term = rd->sl.sb.term;
			l->generation = rd->sl.sb.generation;
		}
		sl[i] = rd->sl;
		sl[i].bdev_name = d->req.legs[i];
		leg_blocks[i] = rd->num_blocks;
		leg_names[i] = d->req.legs[i];
	}

	/* The refusals in the order the start meets them: its name, then each
	 * leg's probe in the order given, then the start rule, then the
	 * layout. */
	if (d->pre_rc != 0) {
		dnv_dry_refuse(out, d->pre_rc, NULL, -1, d->pre_msg);
		goto done;
	}
	for (i = 0; i < d->req.nlegs; i++) {
		if (!d->rd[i].opened) {
			snprintf(msg, sizeof(msg), "cannot open and claim leg %s: %s", d->req.legs[i],
				 spdk_strerror(-d->rd[i].rc));
			dnv_dry_refuse(out, d->rd[i].rc, NULL, i, msg);
			goto done;
		}
	}
	memset(&in, 0, sizeof(in));
	in.legs = sl;
	in.nlegs = d->req.nlegs;
	in.term = d->req.term;
	in.force = d->req.force;
	in.has_uuid = d->req.has_uuid;
	in.uuid = d->req.uuid;
	in.min_term = d->req.min_term;
	/* new_instance stays zero: nothing is written. */
	rc = dnv_start_decide(&in, res);
	if (res->s_leg >= 0 && res->s_leg < d->req.nlegs) {
		out->has_s = true;
		out->array_uuid = res->S.array_uuid;
		out->s_leg = res->s_leg;
		out->s_term = res->S.term;
		out->s_generation = res->S.generation;
	}
	if (res->verdict == DNV_START_OK || res->verdict == DNV_START_REFUSE_MISSING) {
		for (i = 0; i < res->nmissing && i < DNV_MIRROR_MAX_SLOTS; i++) {
			out->left_out[out->nleft_out++] = res->missing_uuids[i];
		}
	}
	if (rc != 0 || res->verdict != DNV_START_OK) {
		rc = dnv_start_refusal(res, rc, sl, d->req.nlegs, d->req.force, d->req.term,
				       d->req.min_term, msg, sizeof(msg));
		dnv_dry_refuse(out, rc, dnv_start_verdict_str(res->verdict),
			       res->bad_leg >= 0 && res->bad_leg < d->req.nlegs ? res->bad_leg : -1,
			       msg);
		goto done;
	}
	rc = dnv_start_layout_check(res, leg_blocks, leg_names, d->req.nlegs, &bad, msg,
				    sizeof(msg));
	if (rc != 0) {
		dnv_dry_refuse(out, rc, NULL, bad, msg);
		goto done;
	}
	out->would_start = true;
	out->clean = res->clean;
	for (i = 0; i < d->req.nlegs; i++) {
		slot = res->leg_slot[i];
		out->legs[i].slot = slot;
		out->legs[i].state = (res->healthy_mask & (1u << slot)) != 0 ? "healthy" : "out";
	}
done:
	d->cb(d->cb_arg, out);
	free(d);
}

static void
dnv_dry_leg_done(void *arg, int rc, const char *msg, const struct dnv_sbread *r)
{
	struct dnv_dry_rd *rd = arg;
	struct dnv_dry *d = rd->d;
	uint8_t buf[DNV_PROBE_BYTES];

	rd->rc = rc;
	snprintf(rd->msg, sizeof(rd->msg), "%s", msg != NULL ? msg : "");
	rd->opened = r != NULL && r->opened;
	if (rd->opened) {
		rd->num_blocks = r->num_blocks;
		/* As the probe ends (dnv_probe_read_done): the leg is unread
		 * when no slot was read or a read did not end. */
		if (rc != 0) {
			rd->sl.read_rc = rc;
		} else {
			memcpy(buf, r->buf, sizeof(buf));
			rd->sl.read_rc = 0;
			rd->sl.slot_unread = r->slot_rc[0] != 0 || r->slot_rc[1] != 0;
			rd->sl.pick_rc = dnv_sb_pick_slots(buf, r->slot_rc, &rd->sl.sb);
		}
	}
	if (--d->pending == 0) {
		dnv_dry_finish(d);
	}
}

void
dnv_api_start_dry_run(const struct dnv_start_req *req, dnv_api_dry_cb cb, void *cb_arg)
{
	struct dnv_dry *d;
	int i;

	DNV_ASSERT_APP();
	d = calloc(1, sizeof(*d));
	if (d == NULL) {
		struct dnv_dry_result out;

		memset(&out, 0, sizeof(out));
		snprintf(out.name, sizeof(out.name), "%s", req->name);
		out.force = req->force;
		out.term = req->term;
		out.s_leg = -1;
		dnv_dry_refuse(&out, -ENOMEM, NULL, -1, "out of memory");
		cb(cb_arg, &out);
		return;
	}
	d->req = *req;
	d->cb = cb;
	d->cb_arg = cb_arg;
	snprintf(d->out.name, sizeof(d->out.name), "%s", req->name);
	d->out.force = req->force;
	d->out.term = req->term;

	/* The start's parameter checks: nothing is read when they fail. */
	d->pre_rc = dnv_start_check_req(req, d->pre_msg, sizeof(d->pre_msg));
	if (d->pre_rc != 0) {
		d->out.s_leg = -1;
		dnv_dry_refuse(&d->out, d->pre_rc, NULL, -1, d->pre_msg);
		d->cb(d->cb_arg, &d->out);
		free(d);
		return;
	}
	d->out.nlegs = req->nlegs;
	for (i = 0; i < req->nlegs; i++) {
		snprintf(d->out.legs[i].bdev, sizeof(d->out.legs[i].bdev), "%s", req->legs[i]);
		d->rd[i].d = d;
		d->rd[i].sl.read_rc = -EIO;
		d->rd[i].sl.pick_rc = -ENOENT;
	}
	/* The name as dnv_cs_begin checks it; the legs are read all the same,
	 * so that the result shows them. */
	d->pre_rc = dnv_cs_check_name(req->name, req->lease_group, d->pre_msg, sizeof(d->pre_msg));
	d->pending = req->nlegs + 1;
	for (i = 0; i < req->nlegs; i++) {
		dnv_sbread_begin(req->legs[i], req->deadline_ms, true, dnv_dry_leg_done, &d->rd[i]);
	}
	if (--d->pending == 0) {
		dnv_dry_finish(d);
	}
}

/* ------------------------------------------------------------------ */
/* bdev function table and module (DESIGN 2, 16)                        */
/* ------------------------------------------------------------------ */

static int
dnv_bdev_dump_info_json(void *ctx, struct spdk_json_write_ctx *w)
{
	struct dnv_mirror *m = ctx;
	uint64_t ls = __atomic_load_n(&m->legset, __ATOMIC_ACQUIRE);

	/* Only immutable fields and atomics: this runs on any thread. */
	spdk_json_write_named_object_begin(w, "dnv_mirror");
	spdk_json_write_named_uuid(w, "uuid", &m->uuid);
	spdk_json_write_named_string(w, "state", dnv_run_state_str(dnv_run_state(m)));
	spdk_json_write_named_uint64(w, "term", m->term);
	spdk_json_write_named_uint64(w, "region_size", m->region_blocks * m->block_size);
	spdk_json_write_named_uint64(w, "region_count", m->region_count);
	spdk_json_write_named_uint64(w, "data_offset", m->data_offset_blocks * m->block_size);
	spdk_json_write_named_uint32(w, "healthy_mask", DNV_LS_HEALTHY(ls));
	spdk_json_write_named_uint32(w, "filling_mask", DNV_LS_FILLING(ls));
	spdk_json_write_named_uint64(w, "durable_generation",
				     __atomic_load_n(&m->durable_gen, __ATOMIC_ACQUIRE));
	spdk_json_write_named_bool(w, "no_orderly",
				   __atomic_load_n(&m->no_orderly, __ATOMIC_ACQUIRE));
	spdk_json_write_object_end(w);
	return 0;
}

static void
dnv_bdev_write_config_json(struct spdk_bdev *bdev, struct spdk_json_write_ctx *w)
{
	/* Nothing: mirrors are created and started by the agent (R13). */
}

static const struct spdk_bdev_fn_table g_dnv_fn_table = {
	.destruct		= dnv_bdev_destruct,
	.submit_request		= dnv_io_submit_request,
	.io_type_supported	= dnv_io_type_supported,
	.get_io_channel		= dnv_io_get_io_channel,
	.dump_info_json		= dnv_bdev_dump_info_json,
	.write_config_json	= dnv_bdev_write_config_json,
};

static void
dnv_owner_thread_exit(void *arg)
{
	spdk_thread_exit(spdk_get_thread());
}

static void
dnv_owner_threads_exit(void)
{
	int i;

	for (i = 0; i < g_num_owner_threads; i++) {
		if (spdk_thread_send_msg(g_owner_threads[i], dnv_owner_thread_exit, NULL) != 0) {
			SPDK_ERRLOG("cannot stop owner thread %d\n", i);
		}
		g_owner_threads[i] = NULL;
	}
	g_num_owner_threads = 0;
}

static int
dnv_module_init(void)
{
	char name[32];
	struct spdk_thread *t;
	int i;

	/* DESIGN 6.1: a small fixed set of owner threads. */
	for (i = 0; i < DNV_DEFAULT_OWNER_THREADS; i++) {
		snprintf(name, sizeof(name), "dnv_mirror_owner%d", i);
		t = spdk_thread_create(name, NULL);
		if (t == NULL) {
			SPDK_ERRLOG("cannot create owner thread %s\n", name);
			dnv_owner_threads_exit();
			return -ENOMEM;
		}
		g_owner_threads[g_num_owner_threads++] = t;
	}
	return 0;
}

/* Mirrors still being created or started hold claims on their legs but
 * present no bdev: freeze them, so that they fail and release the legs. */
static void
dnv_module_fini_start(void)
{
	struct dnv_mirror *m;

	pthread_mutex_lock(&g_registry_mutex);
	TAILQ_FOREACH(m, &g_mirrors, link) {
		if (!dnv_core(m)->visible && !dnv_core(m)->torn_down) {
			dnv_owner_send(m, dnv_freeze_msg_shutdown, m);
		}
	}
	pthread_mutex_unlock(&g_registry_mutex);
}

/* App thread: finish module_fini once no mirror object is left. A create or
 * start frozen by fini_start is still tearing down through its owner thread
 * (and the app thread's last message to that owner thread would abort the
 * process if the thread had exited), so the owner threads exit only now. */
static void
dnv_module_maybe_fini_done(void)
{
	if (!g_fini_pending || g_live_mirrors != 0) {
		return;
	}
	g_fini_pending = false;
	dnv_owner_threads_exit();
	spdk_bdev_module_fini_done();
}

static void
dnv_module_fini(void)
{
	DNV_ASSERT_APP();
	g_fini_pending = true;
	if (g_live_mirrors != 0) {
		SPDK_NOTICELOG("dnv_mirror: waiting for %u mirror(s) to finish their teardown\n",
			       g_live_mirrors);
	}
	dnv_module_maybe_fini_done();
}

/* R13: no examine callbacks, so the mirror never assembles itself. */
struct spdk_bdev_module dnv_mirror_if = {
	.name		= "dnv_mirror",
	.module_init	= dnv_module_init,
	.fini_start	= dnv_module_fini_start,
	.module_fini	= dnv_module_fini,
	.async_fini	= true,
	.get_ctx_size	= dnv_io_get_ctx_size,
};

SPDK_BDEV_MODULE_REGISTER(dnv_mirror, &dnv_mirror_if)
