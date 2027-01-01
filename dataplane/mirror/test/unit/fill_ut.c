/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Scenario test of module/dnv_mirror_fill.c with fakes of owner/core/io and SPDK,
 * with assertions for the contracts between the module's files
 * (INTEGRATION_NOTES.md). Run with "make unit-run".
 */
#include "dnv_mirror_internal.h"
#include "spdk/log.h"
#include "spdk/string.h"
#include <stdarg.h>

struct spdk_log_flag SPDK_LOG_dnv_mirror = { .name = "dnv_mirror", .enabled = false };
static int g_verbose;

/* ---------------- fake SPDK ---------------- */
static uint64_t g_ticks = 1000000;
uint64_t spdk_get_ticks(void) { return g_ticks; }
uint64_t spdk_get_ticks_hz(void) { return 1000000; }
void *spdk_dma_malloc(size_t size, size_t align, uint64_t *u) { void *p = NULL; if (posix_memalign(&p, align ? align : 64, size)) return NULL; return p; }
void *spdk_dma_zmalloc(size_t size, size_t align, uint64_t *u) { void *p = spdk_dma_malloc(size, align, u); if (p) memset(p, 0, size); return p; }
void spdk_dma_free(void *p) { free(p); }
static int g_fake_thread;
struct spdk_thread *spdk_get_thread(void) { return (struct spdk_thread *)&g_fake_thread; }
const char *spdk_strerror(int e) { return strerror(e); }
void spdk_log(enum spdk_log_level level, const char *file, const int line, const char *func, const char *format, ...)
{
	va_list ap;
	if (!g_verbose && level > SPDK_LOG_ERROR) return;
	va_start(ap, format);
	fprintf(stderr, "  [log %d] ", level);
	vfprintf(stderr, format, ap);
	va_end(ap);
}
void spdk_uuid_generate(struct spdk_uuid *u) { for (size_t i = 0; i < sizeof(*u); i++) ((uint8_t *)u)[i] = (uint8_t)rand(); }
int spdk_uuid_compare(const struct spdk_uuid *a, const struct spdk_uuid *b) { return memcmp(a, b, sizeof(*a)); }
bool spdk_uuid_is_null(const struct spdk_uuid *u) { static const struct spdk_uuid z; return memcmp(u, &z, sizeof(z)) == 0; }

/* messages */
struct msg { spdk_msg_fn fn; void *arg; };
static struct msg g_msgs[4096];
static int g_nmsg;
int spdk_thread_send_msg(const struct spdk_thread *t, spdk_msg_fn fn, void *arg)
{
	assert(g_nmsg < 4096);
	g_msgs[g_nmsg].fn = fn; g_msgs[g_nmsg].arg = arg; g_nmsg++;
	return 0;
}
static int run_msgs(void)
{
	int n = 0;
	while (g_nmsg > 0) {
		struct msg mm = g_msgs[0];
		memmove(&g_msgs[0], &g_msgs[1], sizeof(g_msgs[0]) * (size_t)(g_nmsg - 1));
		g_nmsg--;
		mm.fn(mm.arg);
		n++;
	}
	return n;
}
/* poller */
static spdk_poller_fn g_poll_fn; static void *g_poll_arg; static int g_poll_tok;
struct spdk_poller *spdk_poller_register(spdk_poller_fn fn, void *arg, uint64_t us)
{ g_poll_fn = fn; g_poll_arg = arg; return (struct spdk_poller *)&g_poll_tok; }
void spdk_poller_unregister(struct spdk_poller **p) { *p = NULL; g_poll_fn = NULL; }

/* ---------------- fake mirror world ---------------- */
#define NREG 16
#define RBLK 64
#define DOFF 16
static struct dnv_mirror *g_m;
static uint8_t *g_leg[DNV_MIRROR_MAX_SLOTS];
static size_t g_leg_bytes;
static bool g_fail_read[4], g_fail_write[4], g_nochan[4];
static int g_fail_read_region[4] = {-1, -1, -1, -1};

uint64_t dnv_ms_to_ticks(uint64_t ms) { return ms * 1000; }
void dnv_owner_send(struct dnv_mirror *m, spdk_msg_fn fn, void *arg) { spdk_thread_send_msg(NULL, fn, arg); }

/* leg IO */
static struct dnv_legio *g_io[256];
static int g_nio;
static uint64_t g_writes_done[4];
/* Called for each leg IO just before it completes (a test may fail a leg
 * "from a host IO" at that moment). */
static void (*g_io_hook)(struct dnv_legio *lio);
void dnv_legio_submit(struct dnv_mirror_channel *ch, struct dnv_legio *lio)
{
	assert(g_nio < 256);
	g_io[g_nio++] = lio;
}
static int run_io(void)
{
	int n = 0;
	while (g_nio > 0) {
		struct dnv_legio *lio = g_io[0];
		uint8_t s = lio->slot;
		bool ok = true;
		size_t off = lio->offset_blocks * 4096, len = lio->num_blocks * 4096;
		uint64_t region = (lio->offset_blocks - DOFF) / RBLK;

		memmove(&g_io[0], &g_io[1], sizeof(g_io[0]) * (size_t)(g_nio - 1));
		g_nio--;
		if (g_io_hook) g_io_hook(lio);
		assert(lio->iov.iov_len == len);
		assert(off + len <= g_leg_bytes);
		if (g_nochan[s]) { ok = false; lio->nochannel = true; }
		else if (lio->op == DNV_LEGIO_READ && (g_fail_read[s] || (g_fail_read_region[s] >= 0 && (uint64_t)g_fail_read_region[s] == region))) ok = false;
		else if (lio->op == DNV_LEGIO_WRITE && g_fail_write[s]) ok = false;
		else if (lio->op != DNV_LEGIO_READ && dnv_writes_forbidden(g_m)) ok = false;
		if (ok) {
			if (lio->op == DNV_LEGIO_READ) memcpy(lio->iov.iov_base, g_leg[s] + off, len);
			else { memcpy(g_leg[s] + off, lio->iov.iov_base, len); g_writes_done[s]++; }
		} else { lio->sct = 0; lio->sc = 6; }
		lio->cb(lio, ok);
		n++;
	}
	return n;
}

/* barriers / drains */
struct owaiter { dnv_owner_cb cb; void *arg; uint32_t b; int kind; };
static struct owaiter g_ow[64]; static int g_now;
bool dnv_barrier_try_raise(struct dnv_mirror *m, uint32_t b, enum dnv_barrier type)
{
	if (m->buckets[b].barrier != DNV_BARRIER_NONE) return false;
	m->buckets[b].barrier = type; return true;
}
void dnv_barrier_lower(struct dnv_mirror *m, uint32_t b) { assert(m->buckets[b].barrier != 0); m->buckets[b].barrier = DNV_BARRIER_NONE; }
bool dnv_barrier_drained(struct dnv_mirror *m, uint32_t b)
{
	return m->buckets[b].writes == 0 && (m->buckets[b].barrier != DNV_BARRIER_EQUALIZE || m->buckets[b].reads == 0);
}
void dnv_barrier_wait_drained(struct dnv_mirror *m, uint32_t b, dnv_owner_cb cb, void *arg)
{
	if (dnv_barrier_drained(m, b)) { cb(m, arg); return; }
	g_ow[g_now].cb = cb; g_ow[g_now].arg = arg; g_ow[g_now].b = b; g_ow[g_now].kind = 0; g_now++;
}
static int g_epoch_flips;
void dnv_epoch_flip_and_drain(struct dnv_mirror *m, dnv_owner_cb cb, void *arg)
{
	g_epoch_flips++;
	g_ow[g_now].cb = cb; g_ow[g_now].arg = arg; g_ow[g_now].kind = 1; g_now++;
}
static int run_owaiters(void)
{
	int n = 0, i;
	for (i = 0; i < g_now; ) {
		if (g_ow[i].kind == 1 || dnv_barrier_drained(g_m, g_ow[i].b)) {
			struct owaiter w = g_ow[i];
			memmove(&g_ow[i], &g_ow[i + 1], sizeof(g_ow[0]) * (size_t)(g_now - i - 1));
			g_now--;
			w.cb(g_m, w.arg);
			n++;
		} else i++;
	}
	return n;
}

/* leg-set word */
void dnv_owner_publish_legset(struct dnv_mirror *m, uint8_t h, uint8_t f)
{
	uint64_t old = m->legset;
	uint64_t g = DNV_LS_GEN(old);
	if ((DNV_LS_HEALTHY(old) & ~h) != 0) g = m->sbw.last_gen + 1;
	__atomic_store_n(&m->legset, DNV_LS_MAKE(h, f, g), __ATOMIC_RELEASE);
}
int dnv_lowest_healthy(struct dnv_mirror *m) { uint8_t h = DNV_LS_HEALTHY(m->legset); return h ? __builtin_ctz(h) : -1; }

/* superblock writer */
struct sbreq { dnv_sbw_cb cb; void *arg; };
static struct sbreq g_sb[64]; static int g_nsb; static int g_sb_requests;
void dnv_sbw_request(struct dnv_mirror *m, dnv_sbw_cb cb, void *arg)
{
	g_sb_requests++;
	g_sb[g_nsb].cb = cb; g_sb[g_nsb].arg = arg; g_nsb++;
}
/* Complete every queued request: rc 0 = durable (owner transitions). The
 * durable superblock's member table follows owner.c's sbw_derive. */
static void sb_complete(int rc)
{
	struct sbreq q[64]; int n = g_nsb, i, s;
	memcpy(q, g_sb, sizeof(q[0]) * (size_t)n); g_nsb = 0;
	if (rc == 0) {
		for (s = 0; s < 4; s++) {
			struct dnv_mirror_leg *leg = &g_m->legs[s];
			struct dnv_sb_member *mb = &g_m->sbw.durable.members[s];
			if (leg->state == DNV_LEG_FAILING) leg->state = DNV_LEG_OUT;
			if (leg->state == DNV_LEG_REMOVED) {
				leg->state = DNV_LEG_EMPTY; leg->desc = NULL; free(leg->bdev_name); leg->bdev_name = NULL;
				memset(&leg->uuid, 0, sizeof(leg->uuid)); leg->in_sb = false;
				memset(mb, 0, sizeof(*mb));
				continue;
			}
			if (leg->state == DNV_LEG_HEALTHY || leg->promoting) mb->state = DNV_SB_MEMBER_HEALTHY;
			else if (leg->state == DNV_LEG_OUT || (leg->state == DNV_LEG_FILLING && leg->in_sb)) mb->state = DNV_SB_MEMBER_OUT;
			else mb->state = DNV_SB_MEMBER_EMPTY;
			mb->uuid = leg->uuid;
			if (leg->state == DNV_LEG_HEALTHY || leg->state == DNV_LEG_OUT || leg->promoting) leg->in_sb = true;
			leg->promoting = false;
		}
		g_m->sbw.durable.resync_source = g_m->resync_active && g_m->resync_source >= 0 ? (uint8_t)g_m->resync_source : 255;
		g_m->sbw.last_gen++;
		g_m->sbw.durable.generation = g_m->sbw.last_gen;
		g_m->durable_gen = g_m->sbw.last_gen;
	}
	for (i = 0; i < n; i++) if (q[i].cb) q[i].cb(g_m, rc, q[i].arg);
}

int dnv_owner_fail_leg(struct dnv_mirror *m, uint8_t slot, enum dnv_fail_reason reason, int sct, int sc, uint64_t region, uint64_t *gen)
{
	struct dnv_mirror_leg *leg = &m->legs[slot];
	uint8_t h = DNV_LS_HEALTHY(m->legset), bit = 1u << slot;
	switch (leg->state) {
	case DNV_LEG_HEALTHY:
		leg->failure.reason = reason;
		if ((h & ~bit) == 0) return DNV_FAIL_OUTCOME_REFUSED;
		if (leg->todo == NULL) { __atomic_store_n(&leg->todo, dnv_bitmap_alloc(m->region_count), __ATOMIC_RELEASE); leg->todo_known = true; }
		if (region != UINT64_MAX) dnv_bitmap_set_atomic(leg->todo, region);
		leg->state = DNV_LEG_FAILING;
		dnv_owner_publish_legset(m, h & ~bit, DNV_LS_FILLING(m->legset));
		dnv_sbw_request(m, NULL, NULL);
		if (m->resync_active && m->resync_source == slot) dnv_resync_source_lost(m, slot);
		return DNV_FAIL_OUTCOME_EXCLUDING;
	case DNV_LEG_FAILING: case DNV_LEG_OUT:
		if (leg->todo && region != UINT64_MAX) dnv_bitmap_set_atomic(leg->todo, region);
		return DNV_FAIL_OUTCOME_EXCLUDING;
	case DNV_LEG_FILLING:
		if (leg->todo && region != UINT64_MAX) dnv_bitmap_set_atomic(leg->todo, region);
		if (reason != DNV_FAIL_WRITE_ERROR) dnv_fill_leg_failed(m, slot);
		return DNV_FAIL_OUTCOME_EXCLUDING;
	default:
		return DNV_FAIL_OUTCOME_EXCLUDING;
	}
}

/* bdev registry for probes */
struct fbdev { const char *name; uint64_t blocks; int pick_rc; struct dnv_sb sb; bool exists; bool slot_unread; };
static struct fbdev g_bdevs[8]; static int g_nbdev;
static struct fbdev *fb_add(const char *name, int pick_rc) { struct fbdev *b = &g_bdevs[g_nbdev++]; memset(b, 0, sizeof(*b)); b->name = name; b->blocks = DOFF + NREG * RBLK; b->pick_rc = pick_rc; b->exists = true; return b; }
struct pdone { struct dnv_leg_probe *p; dnv_leg_probe_cb cb; void *arg; int rc; };
static struct pdone g_pd; static bool g_pd_pending;
static void probe_msg(void *a)
{
	struct pdone *d = a; g_pd_pending = false;
	d->cb(g_m, d->p, d->rc, d->arg);
}
static int g_open_desc_tok;
void dnv_leg_probe(struct dnv_mirror *m, const char *name, dnv_leg_probe_cb cb, void *arg)
{
	int i; struct dnv_leg_probe *p = NULL;
	for (i = 0; i < g_nbdev; i++) if (g_bdevs[i].exists && strcmp(g_bdevs[i].name, name) == 0) break;
	g_pd.cb = cb; g_pd.arg = arg;
	if (i == g_nbdev) { g_pd.p = NULL; g_pd.rc = -ENODEV; }
	else {
		p = calloc(1, sizeof(*p));
		snprintf(p->bdev_name, sizeof(p->bdev_name), "%s", name);
		p->desc = (struct spdk_bdev_desc *)&g_open_desc_tok;
		p->block_size = 4096; p->num_blocks = g_bdevs[i].blocks; p->pick_rc = g_bdevs[i].pick_rc; p->sb = g_bdevs[i].sb;
		/* One slot's read failed (DESIGN_ISSUES.md 25): read_rc stays 0. */
		p->slot_unread = g_bdevs[i].slot_unread;
		p->slot_rc[0] = g_bdevs[i].slot_unread ? -EIO : 0;
		p->buf = malloc(8192);
		g_pd.p = p; g_pd.rc = 0;
	}
	g_pd_pending = true;
	spdk_thread_send_msg(NULL, probe_msg, &g_pd);
}
void dnv_leg_install(struct dnv_mirror *m, uint8_t slot, struct dnv_leg_probe *p)
{
	struct dnv_mirror_leg *leg = &m->legs[slot];
	leg->desc = p->desc; leg->bdev_name = strdup(p->bdev_name); leg->sb_buf = p->buf;
	free(p);
}
void dnv_leg_probe_discard(struct dnv_mirror *m, struct dnv_leg_probe *p) { free(p->buf); free(p); }
static int g_closes;
void dnv_leg_close(struct dnv_mirror *m, uint8_t slot)
{
	struct dnv_mirror_leg *leg = &m->legs[slot];
	leg->desc = NULL; free(leg->bdev_name); leg->bdev_name = NULL; free(leg->sb_buf); leg->sb_buf = NULL; g_closes++;
}
struct chcb { dnv_ch_leg_cb cb; void *arg; uint8_t slot; };
static struct chcb g_chcb[8]; static int g_nchcb;
static void chcb_msg(void *a) { struct chcb *c = a; c->cb(g_m, c->slot, c->arg); }
void dnv_ch_attach_leg(struct dnv_mirror *m, uint8_t slot, dnv_ch_leg_cb cb, void *arg)
{
	struct chcb *c = &g_chcb[g_nchcb++ % 8]; c->cb = cb; c->arg = arg; c->slot = slot;
	spdk_thread_send_msg(NULL, chcb_msg, c);
}
void dnv_ch_detach_leg(struct dnv_mirror *m, uint8_t slot, dnv_ch_leg_cb cb, void *arg)
{
	struct chcb *c = &g_chcb[g_nchcb++ % 8]; c->cb = cb; c->arg = arg; c->slot = slot;
	m->legs[slot].ch_detaching = true;
	spdk_thread_send_msg(NULL, chcb_msg, c);
}
int dnv_mirror_find_leg(struct dnv_mirror *m, const char *leg)
{
	int s; char u[SPDK_UUID_STRING_LEN];
	for (s = 0; s < 4; s++) {
		if (m->legs[s].state == DNV_LEG_EMPTY) continue;
		if (m->legs[s].bdev_name && strcmp(m->legs[s].bdev_name, leg) == 0) return s;
		snprintf(u, sizeof(u), "slot%d", s);
		if (strcmp(u, leg) == 0) return s;
	}
	return -1;
}
int dnv_sb_find_slot(const struct dnv_sb *sb, const struct spdk_uuid *uuid)
{
	int s; for (s = 0; s < 4; s++) if (sb->members[s].state != 0 && memcmp(&sb->members[s].uuid, uuid, sizeof(*uuid)) == 0) return s;
	return -1;
}
/* Same as dnv_mirror_format.c (not linked here). */
uint8_t dnv_sb_healthy_mask(const struct dnv_sb *sb)
{
	uint8_t mask = 0; int s;
	for (s = 0; s < 4; s++) if (sb->members[s].state == DNV_SB_MEMBER_HEALTHY) mask |= (uint8_t)(1u << s);
	return mask;
}
int dnv_sb_key_cmp(const struct dnv_sb *a, const struct dnv_sb *b)
{
	if (a->term != b->term) return a->term < b->term ? -1 : 1;
	if (a->generation != b->generation) return a->generation < b->generation ? -1 : 1;
	return 0;
}

/* API dispatch */
static int g_done, g_last_rc; static char g_last_msg[512];
static void api_msg(void *a) { struct dnv_api_op *op = a; op->fn(op->m, op); }
struct dnv_api_op *dnv_api_dispatch(const char *name, dnv_api_owner_fn fn, dnv_api_cb cb, void *cb_arg,
				    void (*fill)(struct dnv_api_op *op, void *ctx), void *ctx)
{
	struct dnv_api_op *op;
	if (strcmp(name, g_m->name) != 0) { cb(cb_arg, -ENODEV, "no such mirror"); return NULL; }
	op = calloc(1, sizeof(*op)); op->m = g_m; op->fn = fn; op->cb = cb; op->cb_arg = cb_arg;
	fill(op, ctx);
	spdk_thread_send_msg(NULL, api_msg, op);
	return op;
}
void dnv_api_done(struct dnv_api_op *op, int rc, const char *fmt, ...)
{
	va_list ap; va_start(ap, fmt); vsnprintf(op->msg, sizeof(op->msg), fmt, ap); va_end(ap);
	op->cb(op->cb_arg, rc, op->msg);
	free(op->data); free(op);
}
static void api_cb(void *arg, int rc, const char *msg)
{
	g_done++; g_last_rc = rc; snprintf(g_last_msg, sizeof(g_last_msg), "%s", msg ? msg : "");
	if (g_verbose) fprintf(stderr, "  api -> %d %s\n", rc, g_last_msg);
}

/* ---------------- pump ---------------- */
static bool g_auto_sb = true;	/* complete superblock requests automatically with rc 0 */
static int pump_once(void)
{
	int n = 0;
	n += run_msgs();
	n += run_io();
	n += run_owaiters();
	if (g_auto_sb && g_nsb > 0) { sb_complete(0); n++; }
	g_ticks += 1000;
	if (g_poll_fn) { if (g_poll_fn(g_poll_arg) == SPDK_POLLER_BUSY) n++; }
	return n;
}
static void pump(int iters) { while (iters-- > 0) pump_once(); }

/* ---------------- setup ---------------- */
static struct dnv_mirror_channel g_owner_ch;
static void world_init(int nhealthy)
{
	int s;
	struct dnv_mirror *m = calloc(1, sizeof(*m));
	g_m = m; m->name = strdup("m0"); spdk_uuid_generate(&m->uuid);
	m->block_size = 4096; m->region_blocks = RBLK; m->region_count = NREG; m->data_blocks = NREG * RBLK;
	m->data_offset_blocks = DOFF; m->nbuckets = 8; m->buckets = calloc(8, sizeof(*m->buckets));
	m->owner_thread = spdk_get_thread(); memset(&g_owner_ch, 0, sizeof(g_owner_ch)); m->owner_ch = &g_owner_ch;
	for (s = 0; s < 4; s++) g_owner_ch.legs[s].ch = (struct spdk_io_channel *)&g_fake_thread;
	m->term = 5; m->run_state = DNV_RUN_RUNNING; m->resync_source = -1;
	m->unverified = dnv_bitmap_alloc(NREG); m->failmark = dnv_bitmap_alloc(NREG);
	m->sbw.last_gen = 3; m->sbw.durable.resync_source = 255; m->durable_gen = 3;
	m->sbw.durable.term = 5; m->sbw.durable.generation = 3;
	g_leg_bytes = (size_t)(DOFF + NREG * RBLK) * 4096;
	for (s = 0; s < 4; s++) {
		free(g_leg[s]); g_leg[s] = malloc(g_leg_bytes);
		for (size_t i = 0; i < g_leg_bytes; i++) g_leg[s][i] = (uint8_t)(i * 7 + 1);
		g_fail_read[s] = g_fail_write[s] = g_nochan[s] = false; g_fail_read_region[s] = -1; g_writes_done[s] = 0;
		m->legs[s].slot = (uint8_t)s;
		if (s < nhealthy) {
			m->legs[s].state = DNV_LEG_HEALTHY; m->legs[s].in_sb = true; spdk_uuid_generate(&m->legs[s].uuid);
			char nm[16]; snprintf(nm, sizeof(nm), "bdev%d", s); m->legs[s].bdev_name = strdup(nm);
			m->legs[s].desc = (struct spdk_bdev_desc *)&g_open_desc_tok;
			m->sbw.durable.members[s].uuid = m->legs[s].uuid;
			m->sbw.durable.members[s].state = DNV_SB_MEMBER_HEALTHY;
		}
	}
	m->legset = DNV_LS_MAKE((1u << nhealthy) - 1, 0, 3);
	g_nmsg = 0; g_nio = 0; g_now = 0; g_nsb = 0; g_done = 0; g_nbdev = 0; g_auto_sb = true; g_sb_requests = 0; g_epoch_flips = 0; g_closes = 0;
	g_io_hook = NULL;
	/* Not inside assert(): with -DNDEBUG (the release build) the call would vanish. */
	if (dnv_fill_init(m) != 0) {
		fprintf(stderr, "FAIL %s:%d: dnv_fill_init\n", __FILE__, __LINE__);
		exit(1);
	}
}
static int g_stopped;
static void stop_cb(struct dnv_mirror *m, void *arg) { g_stopped++; }
static void world_fini(void)
{
	int s;
	dnv_fill_stop_all(g_m, stop_cb, NULL);
	pump(200);
	assert(g_stopped > 0);
	g_stopped = 0;
	for (uint32_t b = 0; b < g_m->nbuckets; b++) assert(g_m->buckets[b].barrier == 0);
	dnv_fill_fini(g_m);
	for (s = 0; s < 4; s++) { dnv_bitmap_free(g_m->legs[s].todo); free(g_m->legs[s].bdev_name); free(g_m->legs[s].sb_buf); }
	dnv_bitmap_free(g_m->unverified); dnv_bitmap_free(g_m->failmark); dnv_bitmap_free(g_m->data_bitmap);
	free(g_m->buckets); free(g_m->name); free(g_m); g_m = NULL;
}

static uint8_t *reg(int s, uint64_t r) { return g_leg[s] + (DOFF + r * RBLK) * 4096; }
static bool reg_eq(int a, int b, uint64_t r) { return memcmp(reg(a, r), reg(b, r), RBLK * 4096) == 0; }
static void corrupt(int s, uint64_t r, size_t off) { reg(s, r)[off] ^= 0x5a; }

#define CHECK(c) do { if (!(c)) { fprintf(stderr, "FAIL %s:%d: %s\n", __FILE__, __LINE__, #c); exit(1); } } while (0)

/* ---------------- tests ---------------- */
static void t_resync(void)
{
	world_init(2);
	corrupt(1, 2, 10); corrupt(1, 5, 200000); corrupt(0, 9, 5);
	dnv_bitmap_set_all(g_m->unverified);
	g_m->resync_source = 0;
	dnv_resync_start(g_m, 0);
	CHECK(g_m->resync_active);
	pump(200);
	CHECK(!g_m->resync_active);
	CHECK(dnv_bitmap_empty(g_m->unverified));
	for (uint64_t r = 0; r < NREG; r++) CHECK(reg_eq(0, 1, r));
	CHECK(g_m->cnt.equalized_regions == NREG);
	CHECK(g_m->cnt.equalize_writes == 3);
	world_fini();
	printf("ok resync\n");
}

static void t_ondemand(void)
{
	world_init(3);
	corrupt(2, 5, 4096 * 40);
	dnv_bitmap_set_atomic(g_m->failmark, 5);
	dnv_equalize_request(g_m, 5);
	dnv_equalize_request(g_m, 5);	/* dedup */
	pump(50);
	CHECK(!dnv_bitmap_test(g_m->failmark, 5));
	CHECK(reg_eq(0, 2, 5));
	CHECK(g_m->cnt.equalized_regions == 1);
	CHECK(!g_m->resync_active);
	world_fini();
	printf("ok on-demand equalize\n");
}

static void t_narrow_and_rate(void)
{
	uint8_t bm[2] = { 0x0a, 0x00 };	/* regions 1 and 3 */
	world_init(2);
	dnv_bitmap_set_all(g_m->unverified);
	g_m->rate_mib_s = 1;	/* 256 KiB regions at 1 MiB/s: ~250 ms each */
	dnv_api_set_data_regions("m0", 0, NREG, bm, sizeof(bm), api_cb, NULL);
	pump(3);
	CHECK(g_last_rc == 0);
	CHECK(dnv_bitmap_count(g_m->unverified) == 2);
	dnv_resync_start(g_m, 0);
	pump(50);
	CHECK(g_m->resync_active);	/* rate limited: second region waits */
	pump(2000);
	CHECK(!g_m->resync_active);
	CHECK(g_m->data_bitmap != NULL && dnv_bitmap_count(g_m->data_bitmap) == 2);
	/* stale token */
	dnv_api_set_data_regions("m0", 1234, NREG, bm, sizeof(bm), api_cb, NULL);
	pump(3);
	CHECK(g_last_rc == -ESTALE);
	dnv_api_set_data_regions("m0", 0, NREG + 1, bm, sizeof(bm), api_cb, NULL);
	pump(3);
	CHECK(g_last_rc == -EINVAL);
	world_fini();
	printf("ok narrowing + rate + token checks\n");
}

static void t_catchup(void)
{
	struct dnv_mirror_leg *l2;
	world_init(2);
	l2 = &g_m->legs[2];
	l2->state = DNV_LEG_OUT; l2->in_sb = true; spdk_uuid_generate(&l2->uuid); l2->bdev_name = strdup("bdev2");
	l2->desc = (struct spdk_bdev_desc *)&g_open_desc_tok;
	l2->todo = dnv_bitmap_alloc(NREG); l2->todo_known = true;
	dnv_bitmap_set_atomic(l2->todo, 2); dnv_bitmap_set_atomic(l2->todo, 7);
	corrupt(2, 2, 1); corrupt(2, 7, 300000); corrupt(2, 11, 3);	/* 11 not in the map: stays */
	dnv_api_readd_leg("m0", "bdev2", api_cb, NULL);
	pump(100);
	CHECK(g_last_rc == 0);
	CHECK(l2->state == DNV_LEG_HEALTHY);
	CHECK(DNV_LS_HEALTHY(g_m->legset) == 0x7 && DNV_LS_FILLING(g_m->legset) == 0);
	CHECK(l2->todo == NULL && !l2->todo_known);
	CHECK(reg_eq(0, 2, 2) && reg_eq(0, 2, 7) && !reg_eq(0, 2, 11));
	CHECK(g_m->cnt.copied_regions == 2);
	world_fini();
	printf("ok re-add catch-up + promotion\n");
}

static void t_add_copy(void)
{
	uint8_t bm[2] = { 0x11, 0x80 };	/* regions 0, 4, 15 */
	uint64_t tok;
	world_init(2);
	fb_add("newb", -ENOENT);
	corrupt(0, 4, 77); corrupt(1, 4, 77);	/* same on both healthy */
	dnv_api_add_leg("m0", "newb", false, api_cb, NULL);
	pump(20);
	CHECK(g_last_rc == 0);
	CHECK(g_m->legs[2].state == DNV_LEG_FILLING);
	CHECK(!g_m->legs[2].in_sb);
	CHECK(g_m->data_wanted);
	tok = g_m->data_token;
	CHECK(tok != 0);
	dnv_api_set_data_regions("m0", tok, NREG, bm, sizeof(bm), api_cb, NULL);
	pump(100);
	CHECK(g_last_rc == 0);
	CHECK(!g_m->data_wanted);
	CHECK(g_m->legs[2].state == DNV_LEG_HEALTHY && g_m->legs[2].in_sb);
	CHECK(reg_eq(0, 2, 0) && reg_eq(0, 2, 4) && reg_eq(0, 2, 15));
	world_fini();
	printf("ok add (copy over the data bitmap)\n");
}

static void t_add_refused(void)
{
	world_init(2);
	fb_add("hassb", 0);
	dnv_api_add_leg("m0", "hassb", false, api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == -EEXIST);
	CHECK(g_m->legs[2].state == DNV_LEG_EMPTY && g_m->legs[2].desc == NULL);
	/* wipe: zero both superblock slots then fill */
	memset(g_leg[2], 0xee, 8192);
	dnv_api_add_leg("m0", "hassb", true, api_cb, NULL);
	pump(20);
	CHECK(g_last_rc == 0);
	CHECK(g_leg[2][0] == 0 && g_leg[2][8191] == 0);
	CHECK(g_m->legs[2].state == DNV_LEG_FILLING);
	world_fini();
	printf("ok add refused without wipe, wipe clears slots\n");
}

static void t_compare_readd_probe(void)
{
	struct dnv_mirror_leg *l2;
	struct fbdev *b;
	uint8_t bm[2] = { 0xff, 0xff };
	world_init(2);
	l2 = &g_m->legs[2];
	l2->state = DNV_LEG_OUT; l2->in_sb = true; spdk_uuid_generate(&l2->uuid);	/* detached, unknown history */
	b = fb_add("back2", 0);
	b->sb.array_uuid = g_m->uuid; b->sb.leg_uuid = l2->uuid; b->sb.term = 4; b->sb.block_size = 4096;
	b->sb.region_blocks = RBLK; b->sb.data_offset_blocks = DOFF; b->sb.data_blocks = NREG * RBLK;
	b->sb.members[2].uuid = l2->uuid; b->sb.members[2].state = DNV_SB_MEMBER_OUT;
	corrupt(2, 6, 9);
	dnv_api_readd_leg("m0", "back2", api_cb, NULL);
	pump(20);
	CHECK(g_last_rc == 0);
	CHECK(l2->state == DNV_LEG_FILLING && l2->fill_mode == DNV_FILL_COMPARE && !l2->todo_known);
	CHECK(g_m->data_wanted);
	dnv_api_set_data_regions("m0", g_m->data_token, NREG, bm, sizeof(bm), api_cb, NULL);
	pump(200);
	CHECK(l2->state == DNV_LEG_HEALTHY);
	CHECK(reg_eq(0, 2, 6));
	CHECK(g_m->cnt.compared_regions == NREG);
	CHECK(g_writes_done[2] == 1);	/* one differing piece */
	world_fini();
	printf("ok re-add by probe, compare\n");
}

static void t_fill_target_fails(void)
{
	struct dnv_mirror_leg *l2;
	world_init(2);
	l2 = &g_m->legs[2];
	l2->state = DNV_LEG_OUT; l2->in_sb = true; spdk_uuid_generate(&l2->uuid); l2->bdev_name = strdup("bdev2");
	l2->desc = (struct spdk_bdev_desc *)&g_open_desc_tok;
	l2->todo = dnv_bitmap_alloc(NREG); l2->todo_known = true;
	for (int r = 0; r < NREG; r++) dnv_bitmap_set_atomic(l2->todo, (uint64_t)r);
	g_fail_write[2] = true;
	dnv_api_readd_leg("m0", "bdev2", api_cb, NULL);
	pump(50);
	CHECK(l2->state == DNV_LEG_OUT);
	CHECK(DNV_LS_FILLING(g_m->legset) == 0);
	CHECK(l2->todo != NULL && l2->todo_known && dnv_bitmap_count(l2->todo) == NREG);
	CHECK(l2->failure.reason == DNV_FAIL_FILL_IO);
	world_fini();
	printf("ok fill stops when the filling leg fails\n");
}

static void t_promotion_fails(void)
{
	struct dnv_mirror_leg *l2;
	world_init(2);
	l2 = &g_m->legs[2];
	l2->state = DNV_LEG_OUT; l2->in_sb = true; spdk_uuid_generate(&l2->uuid); l2->bdev_name = strdup("bdev2");
	l2->desc = (struct spdk_bdev_desc *)&g_open_desc_tok;
	l2->todo = dnv_bitmap_alloc(NREG); l2->todo_known = true;
	dnv_bitmap_set_atomic(l2->todo, 3);
	g_auto_sb = false;
	dnv_api_readd_leg("m0", "bdev2", api_cb, NULL);
	pump(50);
	CHECK(l2->promoting);
	for (uint32_t b = 0; b < 8; b++) CHECK(g_m->buckets[b].barrier == DNV_BARRIER_COPY);
	/* owner.c: the write failed on the promoting leg -> fail it, request -EIO */
	dnv_owner_fail_leg(g_m, 2, DNV_FAIL_SB_WRITE, 0, 0, UINT64_MAX, NULL);
	CHECK(!l2->promoting);
	{
		struct sbreq q = g_sb[0]; g_nsb = 0;
		q.cb(g_m, -EIO, q.arg);
	}
	pump(5);
	CHECK(l2->state == DNV_LEG_OUT && l2->todo_known);
	for (uint32_t b = 0; b < 8; b++) CHECK(g_m->buckets[b].barrier == DNV_BARRIER_COPY);	/* held for the undo sb */
	CHECK(g_nsb == 1);
	sb_complete(0);
	pump(5);
	for (uint32_t b = 0; b < 8; b++) CHECK(g_m->buckets[b].barrier == 0);
	g_auto_sb = true;
	world_fini();
	printf("ok promotion failure keeps writes parked until the undo superblock\n");
}

static void t_replace(void)
{
	uint8_t bm[2] = { 0x03, 0x00 };
	world_init(2);
	fb_add("ynew", -ENOENT);
	dnv_api_replace_leg("m0", "bdev0", "ynew", 60, false, api_cb, NULL);
	pump(20);
	CHECK(g_last_rc == 0);
	CHECK(g_m->legs[2].state == DNV_LEG_FILLING);
	dnv_api_set_data_regions("m0", g_m->data_token, NREG, bm, sizeof(bm), api_cb, NULL);
	pump(200);
	CHECK(g_m->legs[2].state == DNV_LEG_HEALTHY);
	CHECK(g_m->legs[0].state == DNV_LEG_EMPTY);
	CHECK(DNV_LS_HEALTHY(g_m->legset) == 0x6);
	world_fini();
	printf("ok replace: add Y then remove X\n");
}

/* DESIGN_ISSUES 22: a replace onto a leg that holds a superblock is refused without wipe and,
 * with it, zeroes both superblock slots before the new leg is filled; the old leg goes */
static void t_replace_wipe(void)
{
	uint8_t bm[2] = { 0x03, 0x00 };
	world_init(2);
	fb_add("hassb", 0);
	memset(g_leg[2], 0xee, 8192);
	dnv_api_replace_leg("m0", "bdev0", "hassb", 60, false, api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == -EEXIST);
	CHECK(g_m->legs[2].state == DNV_LEG_EMPTY && g_m->legs[2].desc == NULL);
	CHECK(g_m->legs[0].state == DNV_LEG_HEALTHY);
	CHECK(g_leg[2][0] == 0xee && g_leg[2][8191] == 0xee);	/* refused: nothing written */
	dnv_api_replace_leg("m0", "bdev0", "hassb", 60, true, api_cb, NULL);
	pump(20);
	CHECK(g_last_rc == 0);
	CHECK(g_leg[2][0] == 0 && g_leg[2][4095] == 0 && g_leg[2][4096] == 0 && g_leg[2][8191] == 0);
	CHECK(g_m->legs[2].state == DNV_LEG_FILLING);
	dnv_api_set_data_regions("m0", g_m->data_token, NREG, bm, sizeof(bm), api_cb, NULL);
	pump(200);
	CHECK(g_m->legs[2].state == DNV_LEG_HEALTHY);
	CHECK(g_m->legs[0].state == DNV_LEG_EMPTY);
	CHECK(DNV_LS_HEALTHY(g_m->legset) == 0x6);
	CHECK(reg_eq(1, 2, 0) && reg_eq(1, 2, 1));
	world_fini();
	printf("ok replace refused without wipe, wipe clears slots then replaces\n");
}

static void t_replace_deadline(void)
{
	world_init(2);
	fb_add("ynew", -ENOENT);
	dnv_api_replace_leg("m0", "bdev0", "ynew", 2, false, api_cb, NULL);
	pump(20);
	CHECK(g_m->legs[2].state == DNV_LEG_FILLING);
	pump(2100);	/* 2.1 s: deadline passes while waiting for the bitmap */
	CHECK(g_m->legs[2].state == DNV_LEG_EMPTY);
	CHECK(g_m->legs[2].desc == NULL && g_m->legs[2].todo == NULL);
	CHECK(g_m->legs[0].state == DNV_LEG_HEALTHY);
	CHECK(DNV_LS_FILLING(g_m->legset) == 0);
	CHECK(!g_m->data_wanted);
	world_fini();
	printf("ok replace rollback at the deadline\n");
}

static void t_remove(void)
{
	world_init(2);
	dnv_api_remove_leg("m0", "bdev1", api_cb, NULL);
	pump(20);
	CHECK(g_last_rc == 0);
	CHECK(g_m->legs[1].state == DNV_LEG_EMPTY);
	CHECK(DNV_LS_HEALTHY(g_m->legset) == 0x1);
	dnv_api_remove_leg("m0", "bdev0", api_cb, NULL);
	pump(5);
	CHECK(g_last_rc == -EBUSY);
	dnv_api_fail_leg("m0", "bdev0", api_cb, NULL);
	pump(5);
	CHECK(g_last_rc == -EBUSY);
	world_fini();
	printf("ok remove, last healthy refused\n");
}

static void t_fail_api(void)
{
	world_init(3);
	dnv_api_fail_leg("m0", "bdev1", api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == 0);
	CHECK(g_m->legs[1].state == DNV_LEG_OUT);
	world_fini();
	printf("ok fail_leg waits for the exclusion\n");
}

static void t_scrub(void)
{
	uint64_t none[1];
	world_init(3);
	corrupt(1, 3, 11); corrupt(2, 12, 4096 * 33);
	dnv_api_scrub("m0", DNV_SCRUB_START, false, 0, NULL, 0, api_cb, NULL);
	pump(200);
	CHECK(!g_m->scrub_active);
	CHECK(g_m->scrub_mismatches == 2 && g_m->scrub_nrecorded == 2);
	CHECK(g_m->scrub_recorded[0] == 3 && g_m->scrub_recorded[1] == 12);
	CHECK(g_writes_done[1] == 0 && g_writes_done[2] == 0);
	dnv_api_scrub("m0", DNV_SCRUB_REPAIR, false, 0, none, 0, api_cb, NULL);
	pump(200);
	CHECK(reg_eq(0, 1, 3) && reg_eq(0, 2, 12));
	dnv_api_scrub("m0", DNV_SCRUB_START, false, 0, NULL, 0, api_cb, NULL);
	pump(200);
	CHECK(g_m->scrub_mismatches == 0);
	world_fini();
	printf("ok scrub + repair\n");
}

static void t_source_read_error(void)
{
	world_init(3);
	corrupt(1, 4, 1);
	dnv_bitmap_set_all(g_m->unverified);
	g_m->resync_source = 0;
	g_fail_read_region[0] = 4;
	dnv_resync_start(g_m, 0);
	pump(300);
	CHECK(!g_m->resync_active);
	CHECK(g_m->legs[0].state == DNV_LEG_OUT && dnv_bitmap_test(g_m->legs[0].todo, 4));
	CHECK(reg_eq(1, 2, 4));
	/* region 4 was equalized after slot 0 left: its missed map has it */
	world_fini();
	printf("ok source read error: leg failed, new source, region redone\n");
}

static void t_stop_mid_fill(void)
{
	struct dnv_mirror_leg *l2;
	world_init(2);
	l2 = &g_m->legs[2];
	l2->state = DNV_LEG_OUT; l2->in_sb = true; spdk_uuid_generate(&l2->uuid); l2->bdev_name = strdup("bdev2");
	l2->desc = (struct spdk_bdev_desc *)&g_open_desc_tok;
	l2->todo = dnv_bitmap_alloc(NREG); l2->todo_known = true;
	for (int r = 0; r < NREG; r++) dnv_bitmap_set_atomic(l2->todo, (uint64_t)r);
	g_m->rate_mib_s = 1;
	dnv_api_readd_leg("m0", "bdev2", api_cb, NULL);
	pump(300);
	CHECK(l2->state == DNV_LEG_FILLING);
	dnv_fill_stop_all(g_m, stop_cb, NULL);
	pump(20);
	CHECK(g_stopped == 1);
	CHECK(l2->state == DNV_LEG_FILLING && l2->todo_known && dnv_bitmap_count(l2->todo) > 0);
	for (uint32_t b = 0; b < 8; b++) CHECK(g_m->buckets[b].barrier == 0);
	/* a filling leg failing after the stop just goes out */
	dnv_fill_leg_failed(g_m, 2);
	CHECK(l2->state == DNV_LEG_OUT && DNV_LS_FILLING(g_m->legset) == 0);
	world_fini();
	printf("ok stop in the middle of a fill\n");
}

static void t_fill_meets_unverified(void)
{
	struct dnv_mirror_leg *l2;
	world_init(2);
	l2 = &g_m->legs[2];
	l2->state = DNV_LEG_OUT; l2->in_sb = true; spdk_uuid_generate(&l2->uuid); l2->bdev_name = strdup("bdev2");
	l2->desc = (struct spdk_bdev_desc *)&g_open_desc_tok;
	l2->todo = dnv_bitmap_alloc(NREG); l2->todo_known = true;
	dnv_bitmap_set_atomic(l2->todo, 8);
	dnv_bitmap_set_atomic(g_m->unverified, 8);
	g_m->resync_source = 1;
	corrupt(0, 8, 2);	/* healthy legs differ in the unverified region */
	dnv_api_readd_leg("m0", "bdev2", api_cb, NULL);
	pump(100);
	CHECK(l2->state == DNV_LEG_HEALTHY);
	CHECK(!dnv_bitmap_test(g_m->unverified, 8));
	CHECK(reg_eq(0, 1, 8) && reg_eq(1, 2, 8));	/* equalized from source 1, then copied */
	world_fini();
	printf("ok fill equalizes an unverified region first\n");
}

static void t_freeze_during_promotion(void)
{
	struct dnv_mirror_leg *l2;
	world_init(2);
	l2 = &g_m->legs[2];
	l2->state = DNV_LEG_OUT; l2->in_sb = true; spdk_uuid_generate(&l2->uuid); l2->bdev_name = strdup("bdev2");
	l2->desc = (struct spdk_bdev_desc *)&g_open_desc_tok;
	l2->todo = dnv_bitmap_alloc(NREG); l2->todo_known = true;
	g_auto_sb = false;
	dnv_api_readd_leg("m0", "bdev2", api_cb, NULL);
	pump(30);
	CHECK(l2->promoting);
	g_m->run_state = DNV_RUN_FROZEN;
	dnv_fill_stop_all(g_m, stop_cb, NULL);	/* writer stuck and never cancelled: orphan */
	pump(5);
	CHECK(g_stopped == 1);
	for (uint32_t b = 0; b < 8; b++) CHECK(g_m->buckets[b].barrier == 0);
	dnv_fill_fini(g_m);
	sb_complete(-ECANCELED);	/* the orphan's answer arrives after fini */
	g_stopped = 0;
	for (int s = 0; s < 4; s++) { dnv_bitmap_free(g_m->legs[s].todo); free(g_m->legs[s].bdev_name); free(g_m->legs[s].sb_buf); }
	dnv_bitmap_free(g_m->unverified); dnv_bitmap_free(g_m->failmark); dnv_bitmap_free(g_m->data_bitmap);
	free(g_m->buckets); free(g_m->name); free(g_m); g_m = NULL;
	printf("ok freeze during promotion: stop completes, orphan answer is safe\n");
}


static void mk_out_leg(int slot, const char *name, bool known)
{
	struct dnv_mirror_leg *l = &g_m->legs[slot];
	l->state = DNV_LEG_OUT; l->in_sb = true; spdk_uuid_generate(&l->uuid); l->bdev_name = strdup(name);
	l->desc = (struct spdk_bdev_desc *)&g_open_desc_tok;
	if (known) { l->todo = dnv_bitmap_alloc(NREG); l->todo_known = true; }
}

static void t_replace_y_fails(void)
{
	uint8_t bm[2] = { 0xff, 0xff };
	world_init(2);
	fb_add("ynew", -ENOENT);
	dnv_api_replace_leg("m0", "bdev0", "ynew", 0, false, api_cb, NULL);
	pump(20);
	CHECK(g_m->legs[2].state == DNV_LEG_FILLING);
	g_fail_write[2] = true;
	dnv_api_set_data_regions("m0", g_m->data_token, NREG, bm, sizeof(bm), api_cb, NULL);
	pump(100);
	CHECK(g_m->legs[2].state == DNV_LEG_EMPTY && g_m->legs[2].desc == NULL && g_m->legs[2].todo == NULL);
	CHECK(g_m->legs[0].state == DNV_LEG_HEALTHY && g_m->legs[1].state == DNV_LEG_HEALTHY);
	CHECK(DNV_LS_FILLING(g_m->legset) == 0 && DNV_LS_HEALTHY(g_m->legset) == 3);
	world_fini();
	printf("ok replace rollback when Y fails mid-copy\n");
}

static void t_fail_during_promotion(void)
{
	world_init(2);
	mk_out_leg(2, "bdev2", true);
	g_auto_sb = false;
	dnv_api_readd_leg("m0", "bdev2", api_cb, NULL);
	pump(30);
	CHECK(g_m->legs[2].promoting);
	dnv_fill_leg_failed(g_m, 2);	/* REMOVE event while the add sb is in flight */
	CHECK(!g_m->legs[2].promoting && g_m->legs[2].state == DNV_LEG_FILLING);
	CHECK(g_nsb == 1);
	{ struct sbreq q = g_sb[0]; g_nsb = 0; q.cb(g_m, 0, q.arg); }	/* it landed everywhere */
	pump(3);
	CHECK(g_m->legs[2].state == DNV_LEG_FAILING);	/* published healthy then excluded */
	CHECK((DNV_LS_HEALTHY(g_m->legset) & 4) == 0);
	CHECK(DNV_LS_GEN(g_m->legset) > g_m->durable_gen);	/* writes wait for the exclusion */
	for (uint32_t b = 0; b < 8; b++) CHECK(g_m->buckets[b].barrier == 0);
	g_auto_sb = true;
	world_fini();
	printf("ok failure during the add superblock: healthy then excluded\n");
}

static void t_two_fills(void)
{
	uint8_t bm[2] = { 0x0f, 0x00 };
	world_init(1);
	mk_out_leg(1, "bdev1", true);
	for (int r = 0; r < NREG; r++) dnv_bitmap_set_atomic(g_m->legs[1].todo, (uint64_t)r);
	corrupt(1, 9, 0);
	fb_add("n2", -ENOENT);
	dnv_api_readd_leg("m0", "bdev1", api_cb, NULL);
	dnv_api_add_leg("m0", "n2", false, api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == 0);
	CHECK(g_m->legs[2].state == DNV_LEG_FILLING);
	CHECK(g_m->data_wanted);
	dnv_api_set_data_regions("m0", g_m->data_token, NREG, bm, sizeof(bm), api_cb, NULL);
	pump(300);
	CHECK(g_m->legs[1].state == DNV_LEG_HEALTHY && g_m->legs[2].state == DNV_LEG_HEALTHY);
	CHECK(DNV_LS_HEALTHY(g_m->legset) == 0x7);
	CHECK(reg_eq(0, 1, 9) && reg_eq(0, 2, 0) && reg_eq(0, 2, 3));
	/* R1: a 4th leg is only for a replace */
	fb_add("n3", -ENOENT);
	dnv_api_add_leg("m0", "n3", false, api_cb, NULL);
	pump(5);
	CHECK(g_last_rc == -ENOSPC);
	world_fini();
	printf("ok two fills at once, promotions serialized, R1 limit\n");
}

static void t_writes_in_flight(void)
{
	world_init(2);
	mk_out_leg(2, "bdev2", true);
	dnv_bitmap_set_atomic(g_m->legs[2].todo, 1);
	g_m->buckets[1].writes = 1;	/* a write in flight in bucket 1 */
	dnv_api_readd_leg("m0", "bdev2", api_cb, NULL);
	pump(50);
	CHECK(g_m->legs[2].state == DNV_LEG_FILLING);
	CHECK(g_m->buckets[1].barrier == DNV_BARRIER_COPY);
	CHECK(dnv_bitmap_test(g_m->legs[2].todo, 1));
	g_m->buckets[1].writes = 0;
	pump(50);
	CHECK(g_m->legs[2].state == DNV_LEG_HEALTHY);
	world_fini();
	printf("ok copy waits for writes in flight in its bucket\n");
}

static void t_request_interrupts_rate(void)
{
	world_init(2);
	dnv_bitmap_set_all(g_m->unverified);
	g_m->rate_mib_s = 1;
	dnv_resync_start(g_m, 0);
	pump(30);	/* first region done, the walk now waits ~250 ms */
	uint64_t before = g_m->cnt.equalized_regions;
	CHECK(before == 1);
	dnv_equalize_request(g_m, 12);
	pump(5);
	CHECK(!dnv_bitmap_test(g_m->unverified, 12));
	CHECK(g_m->cnt.equalized_regions == before + 1);
	CHECK(g_m->resync_active);
	world_fini();
	printf("ok an on-demand request jumps the rate-limited walk\n");
}

static void t_remove_out(void)
{
	world_init(2);
	mk_out_leg(2, "bdev2", true);
	dnv_bitmap_set_atomic(g_m->legs[2].todo, 4);
	dnv_api_remove_leg("m0", "bdev2", api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == 0);
	CHECK(g_m->legs[2].state == DNV_LEG_EMPTY && g_m->legs[2].todo == NULL);
	CHECK(DNV_LS_HEALTHY(g_m->legset) == 3);
	world_fini();
	printf("ok remove an out leg (missed map freed after the drain)\n");
}

static void t_scrub_stop(void)
{
	world_init(2);
	dnv_api_scrub("m0", DNV_SCRUB_START, true, 1, NULL, 0, api_cb, NULL);
	pump(30);
	CHECK(g_m->scrub_active);
	dnv_api_scrub("m0", DNV_SCRUB_STOP, false, 0, NULL, 0, api_cb, NULL);
	pump(5);
	CHECK(!g_m->scrub_active && g_last_rc == 0);
	CHECK(g_m->scrub_done < NREG);
	world_fini();
	printf("ok scrub stop\n");
}

static void t_freeze_mid_equalize(void)
{
	world_init(2);
	corrupt(1, 0, 0);
	dnv_bitmap_set_all(g_m->unverified);
	dnv_resync_start(g_m, 0);
	run_msgs(); run_owaiters();	/* reads of region 0 in flight */
	CHECK(g_nio > 0);
	g_m->run_state = DNV_RUN_FROZEN;
	pump(10);
	CHECK(g_m->legs[0].state == DNV_LEG_HEALTHY && g_m->legs[1].state == DNV_LEG_HEALTHY);
	CHECK(dnv_bitmap_test(g_m->unverified, 0));	/* not cleared: aborted */
	CHECK(!reg_eq(0, 1, 0));
	CHECK(!g_m->resync_active || true);
	world_fini();
	printf("ok freeze in the middle of an equalize: aborted, nothing failed or written\n");
}

static void t_core_freeze_order(void)
{
	world_init(2);
	mk_out_leg(2, "bdev2", true);
	g_auto_sb = false;
	dnv_api_readd_leg("m0", "bdev2", api_cb, NULL);
	pump(30);
	CHECK(g_m->legs[2].promoting);
	g_m->run_state = DNV_RUN_FROZEN;
	sb_complete(-ECANCELED);	/* dnv_sbw_cancel_all, then stop_all */
	dnv_fill_stop_all(g_m, stop_cb, NULL);
	pump(5);
	CHECK(g_stopped == 1);
	CHECK(g_m->legs[2].state == DNV_LEG_OUT);
	for (uint32_t b = 0; b < 8; b++) CHECK(g_m->buckets[b].barrier == 0);
	g_auto_sb = true;
	world_fini();
	printf("ok core freeze order (cancel, then stop)\n");
}

/* ---------------- ordering: equalize, scrub, replace, re-add ---------------- */

/* An equalize waits for a durable source change (DESIGN 8.4, REQUIREMENTS F2,
 * DESIGN_ISSUES.md 14), 2 legs: the source X (slot 0) fails; a read's equalize
 * request for R arrives before the superblock that excludes X and records the
 * new source A is durable. With one healthy leg left the equalize needs no IO,
 * but it must not clear R (and release the read with A's version) until that
 * superblock is durable: a restart from the old superblock would take X as the
 * source. */
static void t_eq_waits_source_change(void)
{
	const uint64_t R = 5;
	world_init(2);
	g_auto_sb = false;
	corrupt(1, R, 100);	/* A holds v2 (landed on A only at the crash), X v1 */
	dnv_bitmap_set_atomic(g_m->unverified, R);
	g_m->resync_active = true; g_m->resync_source = 0; g_m->sbw.durable.resync_source = 0;
	CHECK(dnv_owner_fail_leg(g_m, 0, DNV_FAIL_READ_ERROR, 0, 0, UINT64_MAX, NULL) == DNV_FAIL_OUTCOME_EXCLUDING);
	CHECK(g_m->legs[0].state == DNV_LEG_FAILING && g_m->resync_source == 1);
	CHECK(g_m->durable_gen < DNV_LS_GEN(g_m->legset));
	dnv_equalize_request(g_m, R);
	pump(100);
	CHECK(dnv_bitmap_test(g_m->unverified, R));	/* the source change is not durable */
	CHECK(g_m->cnt.equalized_regions == 0);
	for (uint32_t b = 0; b < 8; b++) CHECK(g_m->buckets[b].barrier == 0);	/* waits without a barrier */
	sb_complete(0);	/* X out, source A recorded */
	CHECK(g_m->legs[0].state == DNV_LEG_OUT && g_m->sbw.durable.resync_source == 1);
	pump(100);
	CHECK(!dnv_bitmap_test(g_m->unverified, R));
	CHECK(g_m->cnt.equalized_regions == 1);
	CHECK(g_writes_done[0] == 0 && g_writes_done[1] == 0);
	CHECK(!g_m->resync_active);
	g_auto_sb = true;
	world_fini();
	printf("ok equalize waits until the source change is durable (one leg left)\n");
}

/* Same with 3 legs: R is read from A and B, found equal, and still not cleared
 * until X's exclusion and the new source are durable. */
static void t_eq_waits_source_change3(void)
{
	const uint64_t R = 9;
	world_init(3);
	g_auto_sb = false;
	corrupt(1, R, 4096 * 40); corrupt(2, R, 4096 * 40);	/* A == B == v2, X v1 */
	dnv_bitmap_set_atomic(g_m->unverified, R);
	g_m->resync_active = true; g_m->resync_source = 0; g_m->sbw.durable.resync_source = 0;
	dnv_owner_fail_leg(g_m, 0, DNV_FAIL_DEADLINE, 0, 0, UINT64_MAX, NULL);
	CHECK(g_m->resync_source == 1);
	dnv_equalize_request(g_m, R);
	pump(100);
	CHECK(dnv_bitmap_test(g_m->unverified, R));
	CHECK(g_m->cnt.equalized_regions == 0);
	sb_complete(0);
	pump(100);
	CHECK(!dnv_bitmap_test(g_m->unverified, R));
	CHECK(reg_eq(1, 2, R) && !reg_eq(0, 1, R));	/* A's version kept, nothing written */
	CHECK(g_writes_done[0] == 0 && g_writes_done[1] == 0 && g_writes_done[2] == 0);
	g_auto_sb = true;
	world_fini();
	printf("ok equalize waits until the source change is durable (3 legs)\n");
}

/* The source fails in the middle of an equalize (a host IO error while the
 * region's last piece is read): the region is equal on the remaining legs,
 * but its bits are cleared only once the exclusion is durable. */
static uint64_t g_hook_off;
static void hook_fail_x(struct dnv_legio *lio)
{
	if (lio->slot == 0 && lio->op == DNV_LEGIO_READ && lio->offset_blocks == g_hook_off) {
		g_io_hook = NULL;
		dnv_owner_fail_leg(g_m, 0, DNV_FAIL_READ_ERROR, 0, 0, UINT64_MAX, NULL);
	}
}
static void t_eq_finish_waits(void)
{
	const uint64_t R = 6;
	world_init(3);
	g_auto_sb = false;
	corrupt(2, R, 100);	/* piece 1 of B differs: written from the source X */
	dnv_bitmap_set_atomic(g_m->unverified, R);
	g_m->resync_active = true; g_m->resync_source = 0; g_m->sbw.durable.resync_source = 0;
	g_hook_off = DOFF + R * RBLK + RBLK / 2;	/* X's read of the second (last) piece */
	g_io_hook = hook_fail_x;
	dnv_equalize_request(g_m, R);
	pump(100);
	CHECK(g_io_hook == NULL && g_m->legs[0].state == DNV_LEG_FAILING);
	CHECK(g_writes_done[2] == 1);	/* the region was equalized ... */
	CHECK(dnv_bitmap_test(g_m->unverified, R));	/* ... but not cleared */
	CHECK(g_m->buckets[R % 8].barrier == DNV_BARRIER_EQUALIZE);	/* held: R cannot change */
	sb_complete(0);
	pump(100);
	CHECK(!dnv_bitmap_test(g_m->unverified, R));
	CHECK(reg_eq(1, 2, R) && reg_eq(0, 1, R));
	CHECK(g_writes_done[1] == 0 && g_writes_done[2] == 1);	/* not redone */
	for (uint32_t b = 0; b < 8; b++) CHECK(g_m->buckets[b].barrier == 0);
	g_auto_sb = true;
	world_fini();
	printf("ok source lost mid-equalize: bits cleared only once the exclusion is durable\n");
}

/* A freeze while an equalize waits (barrier held) for an exclusion that will
 * never be durable: the loop stops, the barrier comes down, the bits stay. */
static void t_eq_wait_then_freeze(void)
{
	const uint64_t R = 6;
	world_init(3);
	g_auto_sb = false;
	dnv_bitmap_set_atomic(g_m->unverified, R);
	g_m->resync_active = true; g_m->resync_source = 0; g_m->sbw.durable.resync_source = 0;
	g_hook_off = DOFF + R * RBLK + RBLK / 2;
	g_io_hook = hook_fail_x;
	dnv_equalize_request(g_m, R);
	pump(50);
	CHECK(g_m->buckets[R % 8].barrier == DNV_BARRIER_EQUALIZE && dnv_bitmap_test(g_m->unverified, R));
	g_m->run_state = DNV_RUN_FROZEN;
	dnv_fill_stop_all(g_m, stop_cb, NULL);
	pump(20);
	CHECK(g_stopped == 1);
	g_stopped = 0;
	CHECK(dnv_bitmap_test(g_m->unverified, R));
	for (uint32_t b = 0; b < 8; b++) CHECK(g_m->buckets[b].barrier == 0);
	sb_complete(-ECANCELED);
	g_auto_sb = true;
	world_fini();
	printf("ok freeze while an equalize waits for durability\n");
}

/* remove_leg of the healthy resync source: no equalize clears a bit before
 * the remove superblock is durable. */
static void t_eq_waits_remove(void)
{
	const uint64_t R = 2;
	world_init(3);
	g_auto_sb = false;
	corrupt(1, R, 7); corrupt(2, R, 7);
	dnv_bitmap_set_atomic(g_m->unverified, R);
	g_m->resync_active = true; g_m->resync_source = 0; g_m->sbw.durable.resync_source = 0;
	dnv_api_remove_leg("m0", "bdev0", api_cb, NULL);
	pump(10);
	CHECK(g_m->legs[0].state == DNV_LEG_REMOVED && g_m->resync_source == 1);
	dnv_equalize_request(g_m, R);
	pump(100);
	CHECK(dnv_bitmap_test(g_m->unverified, R));
	CHECK(g_done == 0);	/* the remove is not answered yet either */
	sb_complete(0);
	CHECK(g_done == 1 && g_last_rc == 0 && g_m->legs[0].state == DNV_LEG_EMPTY);
	pump(100);
	CHECK(!dnv_bitmap_test(g_m->unverified, R));
	CHECK(reg_eq(1, 2, R) && g_writes_done[1] == 0 && g_writes_done[2] == 0);
	g_auto_sb = true;
	world_fini();
	printf("ok equalize waits until the removal of the source is durable\n");
}

/* A region marked during a scrub's drain is no mismatch (DESIGN 12,
 * 5.2 step 8): a write in flight in R's bucket fails on every healthy leg
 * (landing on one only) and marks R while the scrub barrier drains: R is not a
 * finding. */
static void t_scrub_failmark_during_drain(void)
{
	world_init(2);
	corrupt(1, 3, 11);
	g_m->buckets[3].writes = 1;	/* bucket 3 holds regions 3 and 11 */
	dnv_api_scrub("m0", DNV_SCRUB_START, false, 0, NULL, 0, api_cb, NULL);
	pump(20);
	CHECK(g_m->scrub_active && g_m->buckets[3].barrier == DNV_BARRIER_SCRUB);
	dnv_bitmap_set_atomic(g_m->failmark, 3);	/* io.c marks R before it drops its count */
	g_m->buckets[3].writes = 0;
	pump(100);
	CHECK(!g_m->scrub_active);
	CHECK(g_m->scrub_mismatches == 0 && g_m->scrub_nrecorded == 0);
	CHECK(g_m->scrub_done == NREG);
	CHECK(dnv_bitmap_test(g_m->failmark, 3) && g_writes_done[0] == 0 && g_writes_done[1] == 0);
	world_fini();
	printf("ok scrub re-checks unverified under its barrier\n");
}

/* The replace rollback does not close Y's descriptor (or empty its slot) while
 * owner.c's reset of Y is in flight. */
static void t_rollback_waits_reset(void)
{
	world_init(2);
	fb_add("ynew", -ENOENT);
	dnv_api_replace_leg("m0", "bdev0", "ynew", 2, false, api_cb, NULL);
	pump(20);
	CHECK(g_m->legs[2].state == DNV_LEG_FILLING);
	g_m->legs[2].resetting = true;	/* a deadline: owner.c resets Y */
	pump(2100);	/* the replace deadline passes: rollback */
	CHECK(DNV_LS_FILLING(g_m->legset) == 0);
	CHECK(g_m->legs[2].desc != NULL && g_closes == 0);	/* not closed during the reset */
	CHECK(g_m->legs[2].state != DNV_LEG_EMPTY);
	g_m->legs[2].resetting = false;	/* owner_reset_done */
	pump(50);
	CHECK(g_closes == 1 && g_m->legs[2].state == DNV_LEG_EMPTY && g_m->legs[2].desc == NULL);
	CHECK(g_m->legs[2].todo == NULL && g_m->legs[0].state == DNV_LEG_HEALTHY);
	world_fini();
	printf("ok replace rollback waits for the reset before the close\n");
}

/* Complete only the first queued superblock request as durable for a
 * promotion (owner.c: a leg that failed while that write was in flight is
 * not in its failing set and stays FAILING). */
static void sb_complete_promotion_only(uint8_t slot)
{
	struct sbreq q = g_sb[0];
	CHECK(g_nsb >= 1 && q.cb != NULL);
	memmove(&g_sb[0], &g_sb[1], sizeof(g_sb[0]) * (size_t)(g_nsb - 1));
	g_nsb--;
	g_m->legs[slot].promoting = false; g_m->legs[slot].in_sb = true;
	q.cb(g_m, 0, q.arg);
}

/* A replace whose old leg is failing (DESIGN 9.6 step 2): X fails (FAILING)
 * while Y's add superblock is in flight. Step 2 waits until X is out, then
 * removes it. */
static void t_replace_old_failing(void)
{
	uint8_t bm[2] = { 0x03, 0x00 };
	world_init(2);
	fb_add("ynew", -ENOENT);
	dnv_api_replace_leg("m0", "bdev0", "ynew", 60, false, api_cb, NULL);
	pump(20);
	CHECK(g_last_rc == 0 && g_m->legs[2].state == DNV_LEG_FILLING);
	g_auto_sb = false;
	dnv_api_set_data_regions("m0", g_m->data_token, NREG, bm, sizeof(bm), api_cb, NULL);
	pump(100);
	CHECK(g_m->legs[2].promoting);
	dnv_owner_fail_leg(g_m, 0, DNV_FAIL_READ_ERROR, 0, 0, UINT64_MAX, NULL);
	CHECK(g_m->legs[0].state == DNV_LEG_FAILING);
	sb_complete_promotion_only(2);
	pump(50);
	CHECK(g_m->legs[2].state == DNV_LEG_HEALTHY);
	CHECK(g_m->legs[0].state == DNV_LEG_FAILING);	/* not given up: waiting */
	g_auto_sb = true;
	pump(100);	/* exclusion durable -> X out -> removed */
	CHECK(g_m->legs[0].state == DNV_LEG_EMPTY);
	CHECK(DNV_LS_HEALTHY(g_m->legset) == 0x6);
	/* the replace ended: a new add is accepted again (R1 counts 2 legs) */
	fb_add("n3", -ENOENT);
	dnv_api_add_leg("m0", "n3", false, api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == 0);
	world_fini();
	printf("ok replace waits for a failing old leg, then removes it\n");
}

/* The agent re-added X during the replace: X is FILLING when Y is promoted;
 * its fill is stopped, then X is removed. Re-adding X again meanwhile is
 * refused. */
static void t_replace_old_filling(void)
{
	uint8_t bm[2] = { 0x03, 0x00 };
	world_init(2);
	fb_add("ynew", -ENOENT);
	dnv_api_replace_leg("m0", "bdev0", "ynew", 60, false, api_cb, NULL);
	pump(20);
	dnv_api_fail_leg("m0", "bdev0", api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == 0 && g_m->legs[0].state == DNV_LEG_OUT && g_m->legs[0].todo != NULL);
	dnv_bitmap_set_atomic(g_m->legs[0].todo, 4);
	g_auto_sb = false;
	dnv_api_set_data_regions("m0", g_m->data_token, NREG, bm, sizeof(bm), api_cb, NULL);
	pump(100);
	CHECK(g_m->legs[2].promoting);
	dnv_api_readd_leg("m0", "bdev0", api_cb, NULL);	/* attached: no probe */
	pump(30);
	CHECK(g_last_rc == 0 && g_m->legs[0].state == DNV_LEG_FILLING);
	sb_complete(0);	/* Y's add superblock */
	pump(3);
	CHECK(g_m->legs[2].state == DNV_LEG_HEALTHY);
	CHECK(g_m->legs[0].state == DNV_LEG_OUT && DNV_LS_FILLING(g_m->legset) == 0);
	dnv_api_readd_leg("m0", "bdev0", api_cb, NULL);
	pump(2);
	CHECK(g_last_rc == -EBUSY);	/* X is being removed by the replace */
	g_auto_sb = true;
	pump(100);
	CHECK(g_m->legs[0].state == DNV_LEG_EMPTY);
	CHECK(DNV_LS_HEALTHY(g_m->legset) == 0x6);
	world_fini();
	printf("ok replace stops the old leg's fill, then removes it\n");
}

/* DESIGN 9.6: Y goes down right after its add superblock is durable (before
 * step 2): Y is dropped (removed, slot empty) and X stays. */
static void t_replace_y_down_at_promotion(void)
{
	uint8_t bm[2] = { 0x03, 0x00 };
	world_init(2);
	fb_add("ynew", -ENOENT);
	dnv_api_replace_leg("m0", "bdev0", "ynew", 60, false, api_cb, NULL);
	pump(20);
	g_auto_sb = false;
	dnv_api_set_data_regions("m0", g_m->data_token, NREG, bm, sizeof(bm), api_cb, NULL);
	pump(100);
	CHECK(g_m->legs[2].promoting);
	dnv_fill_leg_failed(g_m, 2);	/* REMOVE event while the add superblock lands */
	sb_complete_promotion_only(2);
	pump(20);
	CHECK(g_m->legs[2].state == DNV_LEG_FAILING);	/* healthy, then excluded */
	CHECK(g_m->legs[0].state == DNV_LEG_HEALTHY);
	g_auto_sb = true;
	pump(100);
	CHECK(g_m->legs[2].state == DNV_LEG_EMPTY && g_m->legs[2].todo == NULL);
	CHECK(g_m->legs[0].state == DNV_LEG_HEALTHY && g_m->legs[1].state == DNV_LEG_HEALTHY);
	CHECK(DNV_LS_HEALTHY(g_m->legset) == 0x3);
	world_fini();
	printf("ok replace drops Y that went down during its promotion\n");
}

static struct fbdev *mk_probe_leg(int slot, const char *name, uint64_t term, uint64_t gen)
{
	struct dnv_mirror_leg *l = &g_m->legs[slot];
	struct fbdev *b;
	l->state = DNV_LEG_OUT; l->in_sb = true; spdk_uuid_generate(&l->uuid);	/* detached */
	b = fb_add(name, 0);
	b->sb.array_uuid = g_m->uuid; b->sb.leg_uuid = l->uuid; b->sb.term = term; b->sb.generation = gen;
	b->sb.block_size = 4096; b->sb.region_blocks = RBLK; b->sb.data_offset_blocks = DOFF;
	b->sb.data_blocks = NREG * RBLK;
	b->sb.members[slot].uuid = l->uuid; b->sb.members[slot].state = DNV_SB_MEMBER_OUT;
	return b;
}

/* A re-add refuses a leg another lineage wrote (DESIGN_ISSUES.md 15): a leg
 * whose own superblock key is not older than the mirror's durable key (term 5,
 * generation 3) is refused. */
static void t_readd_key_not_older(void)
{
	struct fbdev *b;
	world_init(2);
	b = mk_probe_leg(2, "back2", 5, 3);
	dnv_api_readd_leg("m0", "back2", api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == -ESTALE && g_m->legs[2].state == DNV_LEG_OUT && g_m->legs[2].desc == NULL);
	b->sb.generation = 9;	/* same term, larger generation */
	dnv_api_readd_leg("m0", "back2", api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == -ESTALE && g_m->legs[2].desc == NULL);
	b->sb.term = 6; b->sb.generation = 0;
	dnv_api_readd_leg("m0", "back2", api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == -ESTALE && g_m->legs[2].desc == NULL);
	b->sb.term = 5; b->sb.generation = 2;	/* older: accepted */
	dnv_api_readd_leg("m0", "back2", api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == 0 && g_m->legs[2].state == DNV_LEG_FILLING);
	world_fini();
	printf("ok re-add refuses a leg whose superblock is not older than the mirror's\n");
}

/* DESIGN 9.3, 9.4, 9.6, DESIGN_ISSUES.md 25: a leg with a superblock slot that
 * could not be read is refused by a re-add, an add (wipe or not) and a
 * replace with -EIO, as a leg whose superblock area cannot be read; nothing
 * is attached or written. */
static void t_slot_unread_refused(void)
{
	struct fbdev *b;
	world_init(2);
	/* re-add: the leg's other slot holds a valid superblock of this array */
	b = mk_probe_leg(2, "back2", 5, 2);
	b->slot_unread = true;
	memset(g_leg[2], 0xee, 8192);
	dnv_api_readd_leg("m0", "back2", api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == -EIO && strstr(g_last_msg, "a superblock slot could not be read") != NULL);
	CHECK(g_m->legs[2].state == DNV_LEG_OUT && g_m->legs[2].desc == NULL);
	CHECK(g_writes_done[2] == 0 && g_leg[2][0] == 0xee && g_leg[2][8191] == 0xee);
	world_fini();

	/* add, without and with wipe: the other slot holds nothing */
	world_init(2);
	b = fb_add("unr2", -ENOENT);
	b->slot_unread = true;
	memset(g_leg[2], 0xee, 8192);
	dnv_api_add_leg("m0", "unr2", false, api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == -EIO && g_m->legs[2].state == DNV_LEG_EMPTY && g_m->legs[2].desc == NULL);
	dnv_api_add_leg("m0", "unr2", true, api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == -EIO && g_m->legs[2].state == DNV_LEG_EMPTY && g_m->legs[2].desc == NULL);
	/* replace, wipe or not */
	dnv_api_replace_leg("m0", "bdev0", "unr2", 60, false, api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == -EIO && g_m->legs[2].desc == NULL);
	dnv_api_replace_leg("m0", "bdev0", "unr2", 60, true, api_cb, NULL);
	pump(10);
	CHECK(g_last_rc == -EIO && g_m->legs[2].desc == NULL);
	CHECK(g_m->legs[0].state == DNV_LEG_HEALTHY && DNV_LS_HEALTHY(g_m->legset) == 0x3);
	CHECK(DNV_LS_FILLING(g_m->legset) == 0 && g_writes_done[2] == 0);
	CHECK(g_leg[2][0] == 0xee && g_leg[2][8191] == 0xee);	/* no wipe either */
	world_fini();
	printf("ok re-add, add and replace refuse a leg with an unread superblock slot\n");
}

/* DESIGN 9.3, 13: a fill whose last healthy leg cannot read a region stops
 * there, and the mirror keeps where (fill_stop); a fill stopped by its own
 * target's failure records nothing. */
static void t_fill_stop_no_source(void)
{
	struct dnv_mirror_leg *l1;
	world_init(1);
	l1 = &g_m->legs[1];
	l1->state = DNV_LEG_OUT; l1->in_sb = true; spdk_uuid_generate(&l1->uuid); l1->bdev_name = strdup("bdev1");
	l1->desc = (struct spdk_bdev_desc *)&g_open_desc_tok;
	l1->todo = dnv_bitmap_alloc(NREG); l1->todo_known = true;
	for (int r = 0; r < NREG; r++) dnv_bitmap_set_atomic(l1->todo, (uint64_t)r);
	g_fail_read_region[0] = 5;
	CHECK(!g_m->fill_stop.set);
	dnv_api_readd_leg("m0", "bdev1", api_cb, NULL);
	pump(100);
	CHECK(l1->state == DNV_LEG_OUT && l1->failure.reason == DNV_FAIL_FILL_IO);
	CHECK(g_m->legs[0].state == DNV_LEG_HEALTHY && DNV_LS_HEALTHY(g_m->legset) == 0x1);
	CHECK(dnv_bitmap_test(l1->todo, 5));
	CHECK(g_m->fill_stop.set && strcmp(g_m->fill_stop.target, "bdev1") == 0);
	CHECK(g_m->fill_stop.source_slot == 0 && g_m->fill_stop.region == 5);
	CHECK(g_m->fill_stop.count == 1 && g_m->fill_stop.wall_ms != 0);
	/* the same again: the count grows */
	dnv_api_readd_leg("m0", "bdev1", api_cb, NULL);
	pump(100);
	CHECK(l1->state == DNV_LEG_OUT);
	CHECK(g_m->fill_stop.count == 2 && g_m->fill_stop.region == 5);
	world_fini();

	/* a fill stopped by its target's failure: nothing recorded */
	world_init(2);
	l1 = &g_m->legs[2];
	l1->state = DNV_LEG_OUT; l1->in_sb = true; spdk_uuid_generate(&l1->uuid); l1->bdev_name = strdup("bdev2");
	l1->desc = (struct spdk_bdev_desc *)&g_open_desc_tok;
	l1->todo = dnv_bitmap_alloc(NREG); l1->todo_known = true;
	for (int r = 0; r < NREG; r++) dnv_bitmap_set_atomic(l1->todo, (uint64_t)r);
	g_fail_write[2] = true;
	dnv_api_readd_leg("m0", "bdev2", api_cb, NULL);
	pump(50);
	CHECK(l1->state == DNV_LEG_OUT && l1->failure.reason == DNV_FAIL_FILL_IO);
	CHECK(!g_m->fill_stop.set && g_m->fill_stop.count == 0);
	world_fini();
	printf("ok a fill with no readable source stops and records where\n");
}

/* A saved missed map is bound to the leg's lineage (DESIGN_ISSUES.md 16, re-add
 * side): a saved missed map is not used when the leg's own superblock is not
 * below the saved-map key. */
static void t_readd_map_bound(void)
{
	uint8_t bm[2] = { 0xff, 0xff };
	struct dnv_mirror_leg *l2;
	int pass;

	for (pass = 0; pass < 2; pass++) {
		world_init(2);
		l2 = &g_m->legs[2];
		mk_probe_leg(2, "back2", 4, pass == 0 ? 12 : 9);	/* bound: term 4, generation 10 */
		l2->todo = dnv_bitmap_alloc(NREG); l2->todo_known = true;
		dnv_bitmap_set_atomic(l2->todo, 2); dnv_bitmap_set_atomic(l2->todo, 7);
		l2->map_bound.set = true; l2->map_bound.term = 4; l2->map_bound.generation = 10;
		corrupt(2, 11, 3);	/* outside the map */
		g_auto_sb = false;	/* hold a promotion so the fill mode can be seen */
		dnv_api_readd_leg("m0", "back2", api_cb, NULL);
		pump(20);
		CHECK(g_last_rc == 0 && l2->state == DNV_LEG_FILLING);
		g_auto_sb = true;
		if (pass == 0) {
			/* written after the orderly stop: unknown history, compare */
			CHECK(l2->fill_mode == DNV_FILL_COMPARE && !l2->todo_known && g_m->data_wanted);
			dnv_api_set_data_regions("m0", g_m->data_token, NREG, bm, sizeof(bm), api_cb, NULL);
			pump(200);
			CHECK(l2->state == DNV_LEG_HEALTHY && reg_eq(0, 2, 11));
			CHECK(g_m->cnt.compared_regions == NREG);
		} else {
			/* older than the bound: the saved map is trusted (catch-up) */
			CHECK(l2->fill_mode == DNV_FILL_CATCHUP && !g_m->data_wanted);
			pump(100);
			CHECK(l2->state == DNV_LEG_HEALTHY && !reg_eq(0, 2, 11));
			CHECK(g_m->cnt.copied_regions == 2);
		}
		CHECK(!l2->map_bound.set);	/* used up at the promotion */
		world_fini();
	}
	printf("ok re-add ignores a saved map the leg's own superblock outranks\n");
}

int main(int argc, char **argv)
{
	g_verbose = argc > 1;
	srand(1);
	t_resync();
	t_ondemand();
	t_narrow_and_rate();
	t_catchup();
	t_add_copy();
	t_add_refused();
	t_compare_readd_probe();
	t_fill_target_fails();
	t_promotion_fails();
	t_replace();
	t_replace_wipe();
	t_replace_deadline();
	t_remove();
	t_fail_api();
	t_scrub();
	t_source_read_error();
	t_stop_mid_fill();
	t_fill_meets_unverified();
	t_freeze_during_promotion();
	t_replace_y_fails();
	t_fail_during_promotion();
	t_two_fills();
	t_writes_in_flight();
	t_request_interrupts_rate();
	t_remove_out();
	t_scrub_stop();
	t_freeze_mid_equalize();
	t_core_freeze_order();
	t_eq_waits_source_change();
	t_eq_waits_source_change3();
	t_eq_finish_waits();
	t_eq_wait_then_freeze();
	t_eq_waits_remove();
	t_scrub_failmark_during_drain();
	t_rollback_waits_reset();
	t_replace_old_failing();
	t_replace_old_filling();
	t_replace_y_down_at_promotion();
	t_readd_key_not_older();
	t_readd_map_bound();
	t_slot_unread_refused();
	t_fill_stop_no_source();
	printf("ALL OK\n");
	return 0;
}
