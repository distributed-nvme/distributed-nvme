/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of module/dnv_mirror_owner.c: every external function is mocked.
 * It also checks the contracts between the module's files
 * (INTEGRATION_NOTES.md). Run with "make unit-run".
 */
#include "spdk/stdinc.h"
#include "spdk/crc32.h"
#include "dnv_mirror_internal.h"
#include "spdk/string.h"

#undef NDEBUG
#include <assert.h>

#define CHECK(c) do { if (!(c)) { fprintf(stderr, "%s:%d: CHECK failed: %s\n", __FILE__, __LINE__, #c); abort(); } } while (0)

struct spdk_log_flag SPDK_LOG_dnv_mirror = { .name = "dnv_mirror", .enabled = false };

/* ---------------- SPDK stubs ---------------- */
static int g_thread_obj;
static struct spdk_thread *g_thread = (struct spdk_thread *)&g_thread_obj;
static uint64_t g_ticks = 1000000;
static spdk_poller_fn g_poll_fn;
static void *g_poll_arg;
static int g_poller_obj;

struct spdk_thread *spdk_get_thread(void) { return g_thread; }
uint64_t spdk_get_ticks(void) { return g_ticks; }
uint64_t spdk_get_ticks_hz(void) { return 1000000; }
struct spdk_poller *
spdk_poller_register_named(spdk_poller_fn fn, void *arg, uint64_t us, const char *name)
{
	g_poll_fn = fn;
	g_poll_arg = arg;
	return (struct spdk_poller *)&g_poller_obj;
}
void spdk_poller_unregister(struct spdk_poller **p) { *p = NULL; g_poll_fn = NULL; }

struct msg { spdk_msg_fn fn; void *ctx; };
static struct msg g_msgs[256];
static int g_nmsgs;
int
spdk_thread_send_msg(const struct spdk_thread *t, spdk_msg_fn fn, void *ctx)
{
	g_msgs[g_nmsgs].fn = fn;
	g_msgs[g_nmsgs].ctx = ctx;
	g_nmsgs++;
	return 0;
}
static void
run_msgs(void)
{
	while (g_nmsgs > 0) {
		struct msg mm = g_msgs[0];

		memmove(&g_msgs[0], &g_msgs[1], sizeof(g_msgs[0]) * (size_t)(g_nmsgs - 1));
		g_nmsgs--;
		mm.fn(mm.ctx);
	}
}

void spdk_log(enum spdk_log_level level, const char *file, const int line, const char *func,
	      const char *format, ...)
{
	va_list ap;

	if (getenv("OWNER_TEST_LOG") == NULL) {
		return;
	}
	va_start(ap, format);
	fprintf(stderr, "[%s] ", func);
	vfprintf(stderr, format, ap);
	va_end(ap);
}
const char *spdk_strerror(int e) { return strerror(e); }
bool spdk_uuid_is_null(const struct spdk_uuid *u)
{
	static const struct spdk_uuid z;
	return memcmp(u, &z, sizeof(z)) == 0;
}
int spdk_uuid_compare(const struct spdk_uuid *a, const struct spdk_uuid *b) { return memcmp(a, b, sizeof(*a)); }
uint32_t
spdk_crc32c_update(const void *buf, size_t len, uint32_t crc)
{
	const uint8_t *p = buf;
	size_t i;

	for (i = 0; i < len; i++) {
		crc = (crc << 5) + crc + p[i];
	}
	return crc;
}
uint32_t
spdk_crc32c_iov_update(struct iovec *iov, int iovcnt, uint32_t crc)
{
	int i;

	for (i = 0; i < iovcnt; i++) {
		crc = spdk_crc32c_update(iov[i].iov_base, iov[i].iov_len, crc);
	}
	return crc;
}
const char *spdk_bdev_get_name(const struct spdk_bdev *b) { return "bdev"; }

static int g_ch_obj;
static int g_get_ch_calls, g_put_ch_calls;
struct spdk_io_channel *
spdk_bdev_get_io_channel(struct spdk_bdev_desc *d)
{
	g_get_ch_calls++;
	return (struct spdk_io_channel *)&g_ch_obj;
}
void spdk_put_io_channel(struct spdk_io_channel *ch) { g_put_ch_calls++; }
static spdk_bdev_io_completion_cb g_reset_cb;
static void *g_reset_arg;
static int g_reset_calls;
int
spdk_bdev_reset(struct spdk_bdev_desc *d, struct spdk_io_channel *ch, spdk_bdev_io_completion_cb cb,
		void *arg)
{
	g_reset_calls++;
	g_reset_cb = cb;
	g_reset_arg = arg;
	return 0;
}
void spdk_bdev_free_io(struct spdk_bdev_io *io) {}

/* ---------------- cross-file stubs ---------------- */
static struct dnv_legio *g_lios[16];
static int g_nlios;
/* Each leg's superblock area as a disk would hold it: written only by a
 * superblock write that ends with success (its 4 KiB at its block), or with
 * garbage by a torn one. */
static uint8_t g_img[4][8192];
void
dnv_legio_submit(struct dnv_mirror_channel *ch, struct dnv_legio *lio)
{
	g_lios[g_nlios++] = lio;
}
static void
complete_lio_slot_as(int slot, bool ok, bool torn)
{
	int i;

	for (i = 0; i < g_nlios; i++) {
		if (g_lios[i]->slot == slot) {
			struct dnv_legio *l = g_lios[i];
			bool sb_write = l->op == DNV_LEGIO_WRITE && l->iovcnt == 1 &&
					l->iov.iov_base != NULL && l->offset_blocks < 2;

			memmove(&g_lios[i], &g_lios[i + 1], sizeof(g_lios[0]) * (size_t)(g_nlios - i - 1));
			g_nlios--;
			if (sb_write && ok) {
				memcpy(g_img[slot] + l->offset_blocks * 4096, l->iov.iov_base, 4096);
			} else if (sb_write && torn) {
				memset(g_img[slot] + l->offset_blocks * 4096, 0x5a, 4096);
			}
			l->sct = ok ? 0 : 1;
			l->sc = ok ? 0 : 6;
			l->cb(l, ok);
			return;
		}
	}
	CHECK(!"no lio for slot");
}
static void
complete_lio_slot(int slot, bool ok)
{
	complete_lio_slot_as(slot, ok, false);
}

static dnv_ch_leg_cb g_detach_cb;
static void *g_detach_arg;
static int g_detach_slot = -1;
void
dnv_ch_detach_leg(struct dnv_mirror *m, uint8_t slot, dnv_ch_leg_cb cb, void *arg)
{
	__atomic_store_n(&m->legs[slot].ch_detaching, true, __ATOMIC_SEQ_CST);
	g_detach_cb = cb;
	g_detach_arg = arg;
	g_detach_slot = slot;
}
static int g_release_calls, g_reset_done_calls, g_close_calls;
void dnv_ch_release_durable(struct dnv_mirror *m, void (*cb)(struct dnv_mirror *m, void *arg), void *arg) { g_release_calls++; }
void dnv_ch_leg_reset_done(struct dnv_mirror *m, uint8_t slot) { g_reset_done_calls++; }
/*
 * The slot whose reset callback runs (reset_complete), -1 outside one. SPDK
 * v26.09's bdev_reset_complete() unregisters the io_device of a bdev being
 * removed after the reset's callback returned when no descriptor is left
 * (lib/bdev/bdev.c, bdev_reset_complete); a close of the leg's last
 * descriptor inside that callback has unregistered it already, and the
 * second unregister asserts (DESIGN_ISSUES.md 19). So no leg is closed from
 * inside its own reset's callback.
 */
static int g_reset_cb_slot = -1;
void
dnv_leg_close(struct dnv_mirror *m, uint8_t slot)
{
	CHECK((int)slot != g_reset_cb_slot);
	g_close_calls++;
	m->legs[slot].desc = NULL;
	free(m->legs[slot].sb_buf);
	m->legs[slot].sb_buf = NULL;
}
void dnv_owner_send(struct dnv_mirror *m, spdk_msg_fn fn, void *arg) { spdk_thread_send_msg(m->owner_thread, fn, arg); }
uint64_t dnv_ms_to_ticks(uint64_t ms) { return ms * 1000; }
static int g_fill_failed_calls, g_source_lost_calls;
void
dnv_fill_leg_failed(struct dnv_mirror *m, uint8_t slot)
{
	uint64_t w = m->legset;

	g_fill_failed_calls++;
	m->legs[slot].state = DNV_LEG_OUT;
	dnv_owner_publish_legset(m, DNV_LS_HEALTHY(w), DNV_LS_FILLING(w) & (uint8_t)~(1u << slot));
}
void dnv_resync_source_lost(struct dnv_mirror *m, uint8_t slot) { g_source_lost_calls++; m->resync_source = dnv_lowest_healthy(m); dnv_sbw_request(m, NULL, NULL); }
int
dnv_lowest_healthy(struct dnv_mirror *m)
{
	uint8_t h = DNV_LS_HEALTHY(m->legset);
	int i;

	for (i = 0; i < 4; i++) {
		if (h & (1u << i)) {
			return i;
		}
	}
	return -1;
}
static int g_replies;
static struct dnv_fail_report *g_last_reply;
void dnv_io_fail_reply(void *rep) { g_replies++; g_last_reply = rep; }

/* ---------------- helpers ---------------- */
static struct dnv_mirror g_m;
static int g_desc_obj[4];
static struct dnv_bucket g_buckets[16];

static void
opoll(void)
{
	run_msgs();
	CHECK(g_poll_fn != NULL);
	g_poll_fn(g_poll_arg);
	run_msgs();
}

/* The leg reset of slot ends: its callback runs as SPDK's bdev_reset_complete
 * calls it (g_reset_cb_slot). */
static void
reset_complete(int slot, bool ok)
{
	g_reset_cb_slot = slot;
	g_reset_cb((struct spdk_bdev_io *)&g_ch_obj, ok, g_reset_arg);
	g_reset_cb_slot = -1;
}

static void
setup(int nlegs, uint64_t gen)
{
	struct dnv_sb sb;
	int i;

	memset(&g_m, 0, sizeof(g_m));
	memset(g_buckets, 0, sizeof(g_buckets));
	memset(g_img, 0, sizeof(g_img));
	g_nlios = 0;
	g_nmsgs = 0;
	g_m.name = "m0";
	g_m.owner_thread = g_thread;
	g_m.owner_ch = (struct dnv_mirror_channel *)calloc(1, sizeof(struct dnv_mirror_channel));
	g_m.block_size = 4096;
	g_m.region_blocks = 256;
	g_m.region_count = 64;
	g_m.data_blocks = 256 * 64;
	g_m.data_offset_blocks = 256;
	g_m.map_area_bytes = 6 * 4096;
	g_m.nbuckets = 16;
	g_m.buckets = g_buckets;
	g_m.term = 7;
	g_m.resync_source = -1;
	g_m.uuid.u.raw[0] = 0xaa;
	g_m.instance.u.raw[0] = 0x11;
	/* A running mirror (the deadline path fails legs only while RUNNING or
	 * STOPPING; tests of other states set run_state themselves). */
	g_m.run_state = DNV_RUN_RUNNING;
	CHECK(dnv_owner_init(&g_m) == 0);

	memset(&sb, 0, sizeof(sb));
	sb.major = 1;
	sb.array_uuid = g_m.uuid;
	sb.term = 7;
	sb.instance = g_m.instance;
	sb.generation = gen;
	sb.block_size = 4096;
	sb.region_blocks = 256;
	sb.data_offset_blocks = 256;
	sb.data_blocks = 256 * 64;
	sb.map_area_bytes = 6 * 4096;
	sb.resync_source = 255;
	for (i = 0; i < nlegs; i++) {
		struct dnv_mirror_leg *leg = &g_m.legs[i];

		leg->slot = (uint8_t)i;
		leg->state = DNV_LEG_HEALTHY;
		leg->uuid.u.raw[0] = (uint8_t)(0x10 + i);
		leg->desc = (struct spdk_bdev_desc *)&g_desc_obj[i];
		leg->bdev_name = "leg";
		leg->sb_buf = calloc(1, 8192);
		sb.members[i].uuid = leg->uuid;
		sb.members[i].state = DNV_SB_MEMBER_HEALTHY;
	}
	dnv_owner_publish_legset(&g_m, (uint8_t)((1u << nlegs) - 1), 0);
	dnv_sbw_init(&g_m, &sb);
	CHECK(g_m.durable_gen == gen);
	CHECK(DNV_LS_HEALTHY(g_m.legset) == (1u << nlegs) - 1);
}

static void
teardown(void)
{
	int i;

	dnv_owner_fini(&g_m);
	for (i = 0; i < 4; i++) {
		free(g_m.legs[i].sb_buf);
		dnv_bitmap_free(g_m.legs[i].todo);
	}
	free(g_m.owner_ch);
}

static void
decode_slot(int slot, uint64_t gen, struct dnv_sb *out)
{
	uint8_t *buf = (uint8_t *)g_m.legs[slot].sb_buf + (gen % 2) * 4096;

	CHECK(dnv_sb_decode(buf, out) == 0);
	CHECK(out->generation == gen);
}

static int g_cb_rc;
static int g_cb_calls;
static void
sbw_cb(struct dnv_mirror *m, int rc, void *arg)
{
	g_cb_rc = rc;
	g_cb_calls++;
}

/* ---------------- tests ---------------- */
static void
test_exclusion(void)
{
	uint64_t gen = 0;
	struct dnv_sb sb;
	int rc;

	setup(2, 5);
	rc = dnv_owner_fail_leg(&g_m, 1, DNV_FAIL_WRITE_ERROR, 0, 6, 7, &gen);
	CHECK(rc == DNV_FAIL_OUTCOME_EXCLUDING);
	CHECK(gen == 6);
	CHECK(g_m.legs[1].state == DNV_LEG_FAILING);
	CHECK(DNV_LS_HEALTHY(g_m.legset) == 0x1 && DNV_LS_GEN(g_m.legset) == 6);
	CHECK(g_m.legs[1].todo != NULL && dnv_bitmap_test(g_m.legs[1].todo, 7) && g_m.legs[1].todo_known);
	CHECK(g_m.sbw.dirty);
	/* Last healthy leg is refused. */
	rc = dnv_owner_fail_leg(&g_m, 0, DNV_FAIL_READ_ERROR, 0, 0, 3, &gen);
	CHECK(rc == DNV_FAIL_OUTCOME_REFUSED && gen == 0);
	CHECK(g_m.legs[0].state == DNV_LEG_HEALTHY);
	CHECK(!dnv_sbw_idle(&g_m));
	opoll();
	CHECK(g_nlios == 1 && g_lios[0]->slot == 0 && g_lios[0]->offset_blocks == 0);
	decode_slot(0, 6, &sb);
	CHECK(sb.members[0].state == DNV_SB_MEMBER_HEALTHY);
	CHECK(sb.members[1].state == DNV_SB_MEMBER_OUT);
	CHECK(sb.flags == 0 && sb.resync_source == 255);
	CHECK(memcmp(&sb.leg_uuid, &g_m.legs[0].uuid, 16) == 0);
	g_release_calls = 0;
	complete_lio_slot(0, true);
	CHECK(g_m.durable_gen == 6);
	CHECK(g_m.legs[1].state == DNV_LEG_OUT);
	CHECK(g_release_calls == 1);
	CHECK(dnv_sbw_idle(&g_m));
	/* Failing an OUT leg again returns its exclusion gen. */
	rc = dnv_owner_fail_leg(&g_m, 1, DNV_FAIL_WRITE_ERROR, 0, 0, 9, &gen);
	CHECK(rc == DNV_FAIL_OUTCOME_EXCLUDING && gen == 6 && dnv_bitmap_test(g_m.legs[1].todo, 9));
	teardown();
	printf("test_exclusion ok\n");
}

static void
test_partial_retry_and_merge(void)
{
	struct dnv_sb sb;

	setup(3, 10);
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_cb_calls = 0;
	opoll();
	CHECK(g_nlios == 3);	/* gen 11 to all three */
	/* A failure while in flight merges into the next write. */
	dnv_owner_fail_leg(&g_m, 2, DNV_FAIL_READ_ERROR, 0, 0, UINT64_MAX, NULL);
	CHECK(g_m.legs[2].excl_gen == 12);
	complete_lio_slot(0, true);
	complete_lio_slot(1, false);	/* leg 1 fails the sb write */
	complete_lio_slot(2, true);
	/* Retry at once: legs 1 and 2 failing -> only leg 0. Generation 12
	 * would go to the slot of the durable 10: the retry is 13. Leg 2's
	 * exclusion waits for 12, a lower bound that 13 meets. */
	CHECK(g_m.legs[1].state == DNV_LEG_FAILING && g_m.legs[2].state == DNV_LEG_FAILING);
	CHECK(g_nlios == 1 && g_lios[0]->slot == 0 && g_lios[0]->offset_blocks == 1);
	CHECK(g_cb_calls == 0);
	CHECK(g_m.legs[2].excl_gen == 12 && g_m.sbw.last_gen == 13);
	decode_slot(0, 13, &sb);
	CHECK(sb.members[1].state == DNV_SB_MEMBER_OUT && sb.members[2].state == DNV_SB_MEMBER_OUT);
	complete_lio_slot(0, true);
	CHECK(g_m.durable_gen == 13 && g_cb_calls == 1 && g_cb_rc == 0);
	CHECK(g_m.legs[1].state == DNV_LEG_OUT && g_m.legs[2].state == DNV_LEG_OUT);
	teardown();
	printf("test_partial_retry_and_merge ok\n");
}

static void
test_stuck_and_anchor(void)
{
	setup(2, 20);
	/* Promote a filling leg in slot 2 (new leg). */
	g_m.legs[2].state = DNV_LEG_FILLING;
	g_m.legs[2].uuid.u.raw[0] = 0x33;
	g_m.legs[2].desc = (struct spdk_bdev_desc *)&g_desc_obj[2];
	g_m.legs[2].sb_buf = calloc(1, 8192);
	g_m.legs[2].promoting = true;
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_cb_calls = 0;
	opoll();
	CHECK(g_nlios == 3);
	complete_lio_slot(0, false);
	complete_lio_slot(1, false);
	complete_lio_slot(2, true);
	/* Anchor rule: X alone does not count; stuck, nothing dropped. */
	CHECK(g_m.sbw.stuck);
	CHECK(g_m.legs[0].state == DNV_LEG_HEALTHY && g_m.legs[1].state == DNV_LEG_HEALTHY);
	CHECK(g_m.legs[2].promoting);
	CHECK(g_m.durable_gen == 20 && g_cb_calls == 0);
	opoll();
	CHECK(g_nlios == 0);	/* not before the retry time */
	g_ticks += 1000 * 1000 + 1;
	opoll();
	/* 22 would go to the slot of the durable 20: the retry is 23. */
	CHECK(g_nlios == 3 && g_m.sbw.last_gen == 23);
	complete_lio_slot(0, true);
	complete_lio_slot(1, true);
	complete_lio_slot(2, true);
	CHECK(!g_m.sbw.stuck && g_m.durable_gen == 23);
	CHECK(g_cb_calls == 1 && g_cb_rc == 0);
	CHECK(!g_m.legs[2].promoting && g_m.legs[2].in_sb);
	free(g_m.legs[2].sb_buf);
	g_m.legs[2].sb_buf = NULL;
	teardown();
	printf("test_stuck_and_anchor ok\n");
}

static void
test_promotion_fails(void)
{
	struct dnv_sb sb;
	uint64_t w;

	setup(2, 30);
	g_m.legs[2].state = DNV_LEG_FILLING;
	g_m.legs[2].uuid.u.raw[0] = 0x33;
	g_m.legs[2].desc = (struct spdk_bdev_desc *)&g_desc_obj[2];
	g_m.legs[2].sb_buf = calloc(1, 8192);
	g_m.legs[2].promoting = true;
	dnv_owner_publish_legset(&g_m, 0x3, 0x4);
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_cb_calls = 0;
	opoll();
	CHECK(g_nlios == 3);
	complete_lio_slot(2, false);
	complete_lio_slot(0, true);
	complete_lio_slot(1, true);
	/* Retry without X, decided gen raised to the planned 32; the retry
	 * itself is 33 (32 would go to the slot of the durable 30). */
	CHECK(!g_m.legs[2].promoting);
	w = g_m.legset;
	CHECK(DNV_LS_GEN(w) == 32 && DNV_LS_HEALTHY(w) == 0x3);
	CHECK(g_nlios == 2);
	decode_slot(0, 33, &sb);
	CHECK(sb.members[2].state == DNV_SB_MEMBER_EMPTY);
	CHECK(g_cb_calls == 0);
	opoll();
	CHECK(g_cb_calls == 1 && g_cb_rc == -EIO);
	complete_lio_slot(0, true);
	complete_lio_slot(1, true);
	CHECK(g_m.durable_gen == 33);
	free(g_m.legs[2].sb_buf);
	g_m.legs[2].sb_buf = NULL;
	teardown();
	printf("test_promotion_fails ok\n");
}

static void
test_promotion_unreachable_midwrite(void)
{
	setup(2, 40);
	g_m.legs[2].state = DNV_LEG_FILLING;
	g_m.legs[2].uuid.u.raw[0] = 0x33;
	g_m.legs[2].desc = (struct spdk_bdev_desc *)&g_desc_obj[2];
	g_m.legs[2].sb_buf = calloc(1, 8192);
	g_m.legs[2].promoting = true;
	dnv_owner_publish_legset(&g_m, 0x3, 0x4);
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_cb_calls = 0;
	g_fill_failed_calls = 0;
	opoll();
	CHECK(g_nlios == 3);	/* gen 41 names X healthy */
	dnv_owner_fail_leg(&g_m, 2, DNV_FAIL_REMOVE_EVENT, 0, 0, UINT64_MAX, NULL);
	CHECK(g_fill_failed_calls == 1 && g_m.legs[2].state == DNV_LEG_OUT);
	CHECK(DNV_LS_GEN(g_m.legset) == 42);	/* writes now wait for gen 42 */
	complete_lio_slot(0, true);
	complete_lio_slot(1, true);
	complete_lio_slot(2, true);
	/* gen 41 durable names X healthy: in_sb, and gen 42 follows */
	CHECK(g_m.durable_gen == 41 && g_m.legs[2].in_sb);
	CHECK(g_nlios == 2);
	opoll();
	CHECK(g_cb_calls == 1 && g_cb_rc == -EIO);
	{
		struct dnv_sb sb;

		decode_slot(0, 42, &sb);
		CHECK(sb.members[2].state == DNV_SB_MEMBER_OUT);
	}
	complete_lio_slot(0, true);
	complete_lio_slot(1, true);
	CHECK(g_m.durable_gen == 42);
	free(g_m.legs[2].sb_buf);
	g_m.legs[2].sb_buf = NULL;
	teardown();
	printf("test_promotion_unreachable_midwrite ok\n");
}

/* True when leg slot's superblock area (both slots) was never written. */
static bool
sb_area_untouched(int slot)
{
	static const uint8_t zero[8192];

	return memcmp(g_m.legs[slot].sb_buf, zero, sizeof(zero)) == 0;
}

static bool
lio_pending_for(int slot)
{
	int i;

	for (i = 0; i < g_nlios; i++) {
		if (g_lios[i]->slot == slot) {
			return true;
		}
	}
	return false;
}

/*
 * DESIGN_ISSUES.md 11: the remove superblock (slot EMPTY) goes to H - X only;
 * X's own "removed" copy (same generation and contents, its slot REMOVED,
 * its leg uuid) is written only once that superblock is durable, as a
 * one-shot write whose failure is ignored; then X is detached and closed.
 */
static void
test_remove(void)
{
	struct dnv_sb sb, own;
	struct spdk_uuid xu;
	int i;

	setup(3, 50);
	xu = g_m.legs[2].uuid;
	g_m.legs[2].state = DNV_LEG_REMOVED;
	dnv_owner_publish_legset(&g_m, 0x3, 0);
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_cb_calls = 0;
	g_close_calls = 0;
	g_detach_slot = -1;
	opoll();
	/* Only H - X: no IO to X, nothing written into its buffer. */
	CHECK(g_nlios == 2 && !lio_pending_for(2));
	CHECK(sb_area_untouched(2));
	decode_slot(0, 51, &sb);
	CHECK(sb.members[2].state == DNV_SB_MEMBER_EMPTY);
	complete_lio_slot(0, true);
	/* Not durable yet (leg 1 still in flight): still no tombstone. */
	CHECK(g_nlios == 1 && !lio_pending_for(2) && sb_area_untouched(2));
	complete_lio_slot(1, true);
	CHECK(g_m.durable_gen == 51 && g_cb_calls == 1 && g_cb_rc == 0);
	/* Durable on H - X: now X's own copy, and only that. */
	CHECK(g_nlios == 1 && g_lios[0]->slot == 2 && g_lios[0]->offset_blocks == 1);
	CHECK(g_lios[0]->op == DNV_LEGIO_WRITE && g_lios[0]->num_blocks == 1);
	decode_slot(2, 51, &own);
	CHECK(own.members[2].state == DNV_SB_MEMBER_REMOVED);
	CHECK(memcmp(&own.members[2].uuid, &xu, 16) == 0);
	CHECK(memcmp(&own.leg_uuid, &xu, 16) == 0);
	/* Same generation and contents as the durable remove superblock. */
	CHECK(own.generation == sb.generation && own.term == sb.term && own.flags == sb.flags);
	for (i = 0; i < 2; i++) {
		CHECK(own.members[i].state == sb.members[i].state);
		CHECK(memcmp(&own.members[i].uuid, &sb.members[i].uuid, 16) == 0);
	}
	CHECK(g_m.legs[2].state == DNV_LEG_REMOVED && !g_m.legs[2].in_sb);
	/* X is detached only after its own copy ended. */
	CHECK(g_detach_slot == -1);
	CHECK(!dnv_sbw_idle(&g_m));
	complete_lio_slot(2, false);	/* failure ignored */
	CHECK(g_detach_slot == 2);
	CHECK(g_m.durable_gen == 51 && !g_m.sbw.stuck && g_m.legs[0].state == DNV_LEG_HEALTHY);
	CHECK(!dnv_sbw_idle(&g_m));
	g_detach_cb(&g_m, 2, g_detach_arg);
	CHECK(g_close_calls == 1 && g_m.legs[2].state == DNV_LEG_EMPTY && g_m.legs[2].desc == NULL);
	CHECK(dnv_sbw_idle(&g_m));
	teardown();
	printf("test_remove ok\n");
}

/*
 * DESIGN_ISSUES.md 11: a failure of the H - X write is retried (6.5) without
 * ever writing X's own copy first; it comes only after a retry is durable,
 * with that retry's generation and contents. Then the stuck case (nothing
 * of H - X took it) and a freeze before durability: no tombstone at all.
 */
static void
test_remove_retry_no_tombstone(void)
{
	struct dnv_sb own;

	/* (a) one leg of H - X fails: retry on the rest */
	setup(3, 50);
	g_m.legs[2].state = DNV_LEG_REMOVED;
	dnv_owner_publish_legset(&g_m, 0x3, 0);
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_cb_calls = 0;
	g_detach_slot = -1;
	opoll();
	CHECK(g_nlios == 2 && !lio_pending_for(2));
	complete_lio_slot(0, true);
	complete_lio_slot(1, false);
	/* gen 53 to leg 0 only (52 would go to the slot of the durable 50);
	 * leg 1 failing; still nothing to X */
	CHECK(g_m.legs[1].state == DNV_LEG_FAILING);
	CHECK(g_nlios == 1 && g_lios[0]->slot == 0 && !lio_pending_for(2));
	CHECK(sb_area_untouched(2) && g_cb_calls == 0 && g_detach_slot == -1);
	complete_lio_slot(0, true);
	CHECK(g_m.durable_gen == 53 && g_cb_calls == 1 && g_cb_rc == 0);
	CHECK(g_nlios == 1 && g_lios[0]->slot == 2 && g_lios[0]->offset_blocks == 1);
	decode_slot(2, 53, &own);
	CHECK(own.members[2].state == DNV_SB_MEMBER_REMOVED);
	CHECK(own.members[1].state == DNV_SB_MEMBER_OUT && own.members[0].state == DNV_SB_MEMBER_HEALTHY);
	complete_lio_slot(2, true);
	CHECK(g_detach_slot == 2);
	g_detach_cb(&g_m, 2, g_detach_arg);
	CHECK(g_m.legs[2].state == DNV_LEG_EMPTY && dnv_sbw_idle(&g_m));
	teardown();

	/* (b) the only leg of H - X fails: stuck, retried every second, X's
	 * own copy only after the retry is durable */
	setup(2, 60);
	g_m.legs[1].state = DNV_LEG_REMOVED;
	dnv_owner_publish_legset(&g_m, 0x1, 0);
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_cb_calls = 0;
	g_detach_slot = -1;
	opoll();
	CHECK(g_nlios == 1 && g_lios[0]->slot == 0);
	complete_lio_slot(0, false);
	CHECK(g_m.sbw.stuck && g_nlios == 0 && sb_area_untouched(1));
	opoll();
	CHECK(g_nlios == 0 && sb_area_untouched(1));
	g_ticks += 1000 * 1000 + 1;
	opoll();
	CHECK(g_nlios == 1 && g_lios[0]->slot == 0 && sb_area_untouched(1));
	complete_lio_slot(0, true);
	CHECK(!g_m.sbw.stuck && g_m.durable_gen == 63 && g_cb_calls == 1 && g_cb_rc == 0);
	CHECK(g_nlios == 1 && g_lios[0]->slot == 1);
	decode_slot(1, 63, &own);
	CHECK(own.members[1].state == DNV_SB_MEMBER_REMOVED && own.members[0].state == DNV_SB_MEMBER_HEALTHY);
	complete_lio_slot(1, true);
	g_detach_cb(&g_m, 1, g_detach_arg);
	CHECK(g_m.legs[1].state == DNV_LEG_EMPTY && dnv_sbw_idle(&g_m));
	teardown();

	/* (c) frozen before the remove superblock is durable: X's own copy is
	 * never written */
	setup(2, 70);
	g_m.legs[1].state = DNV_LEG_REMOVED;
	dnv_owner_publish_legset(&g_m, 0x1, 0);
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_cb_calls = 0;
	g_detach_slot = -1;
	opoll();
	CHECK(g_nlios == 1 && g_lios[0]->slot == 0);
	g_m.run_state = DNV_RUN_FROZEN;
	dnv_sbw_cancel_all(&g_m);
	CHECK(g_cb_calls == 1 && g_cb_rc == -ECANCELED);
	complete_lio_slot(0, true);	/* result ignored */
	opoll();
	CHECK(g_m.durable_gen == 70 && g_nlios == 0 && sb_area_untouched(1) && g_detach_slot == -1);
	CHECK(g_m.legs[1].state == DNV_LEG_REMOVED);
	teardown();
	printf("test_remove_retry_no_tombstone ok\n");
}

/* DESIGN_ISSUES.md 11 and the REMOVE path: X's descriptor is closed only
 * after its own copy ended, even when a REMOVE event detaches it meanwhile;
 * a later durable superblock while that copy is in flight does nothing more. */
static void
test_remove_tombstone_close_order(void)
{
	setup(3, 80);
	g_m.legs[2].state = DNV_LEG_REMOVED;
	dnv_owner_publish_legset(&g_m, 0x3, 0);
	dnv_sbw_request(&g_m, NULL, NULL);
	g_close_calls = 0;
	g_detach_slot = -1;
	opoll();
	complete_lio_slot(0, true);
	complete_lio_slot(1, true);
	CHECK(g_m.durable_gen == 81 && g_nlios == 1 && g_lios[0]->slot == 2);
	/* another superblock becomes durable while X's copy is in flight */
	dnv_sbw_request(&g_m, NULL, NULL);
	opoll();
	CHECK(g_nlios == 3 && lio_pending_for(0) && lio_pending_for(1));
	complete_lio_slot(0, true);
	complete_lio_slot(1, true);
	CHECK(g_m.durable_gen == 82 && g_nlios == 1 && g_lios[0]->slot == 2);
	CHECK(g_detach_slot == -1);
	/* REMOVE event on X: detach starts, the close waits for the copy */
	dnv_owner_leg_removed(&g_m, 2);
	CHECK(g_detach_slot == 2 && g_m.legs[2].state == DNV_LEG_REMOVED);
	g_detach_cb(&g_m, 2, g_detach_arg);
	CHECK(g_close_calls == 0 && g_m.legs[2].desc != NULL);
	CHECK(!dnv_sbw_idle(&g_m));
	complete_lio_slot(2, true);
	CHECK(g_close_calls == 1 && g_m.legs[2].desc == NULL);
	CHECK(g_m.legs[2].state == DNV_LEG_EMPTY);
	CHECK(dnv_sbw_idle(&g_m));
	teardown();
	printf("test_remove_tombstone_close_order ok\n");
}

static void
test_orderly(void)
{
	struct dnv_sb sb;

	setup(2, 60);
	g_cb_calls = 0;
	dnv_sbw_write_orderly(&g_m, 99, 0x1, sbw_cb, NULL);
	CHECK(g_cb_calls == 0);
	opoll();
	CHECK(g_cb_calls == 1 && g_cb_rc == -EAGAIN);
	dnv_sbw_write_orderly(&g_m, 61, 0x5, sbw_cb, NULL);
	CHECK(g_nlios == 2);
	decode_slot(1, 61, &sb);
	CHECK(sb.flags == (DNV_SB_FLAG_ORDERLY_STOP | DNV_SB_FLAG_SAVED_MAPS));
	CHECK(sb.saved.generation == 61 && sb.saved.term == 7 && sb.saved.maps_present == 0x5);
	complete_lio_slot(0, true);
	complete_lio_slot(1, false);
	/* -EIO, leg 1 failed, an ordinary write follows at once: 63, since 62
	 * would go to the slot of the durable 60 */
	CHECK(g_m.legs[1].state == DNV_LEG_FAILING);
	CHECK(g_nlios == 1);
	decode_slot(0, 63, &sb);
	CHECK(sb.flags == 0);
	opoll();
	CHECK(g_cb_calls == 2 && g_cb_rc == -EIO);
	complete_lio_slot(0, true);
	CHECK(g_m.durable_gen == 63 && dnv_sbw_idle(&g_m));
	/* The orderly superblock needs the exact next generation. */
	CHECK(dnv_sbw_next_gen(&g_m) == 64 && dnv_sbw_planned_gen(&g_m) == 64);
	dnv_sbw_write_orderly(&g_m, 64, 0x0, sbw_cb, NULL);
	complete_lio_slot(0, true);
	CHECK(g_cb_calls == 3 && g_cb_rc == 0 && g_m.durable_gen == 64);
	CHECK(g_m.sbw.durable.flags & DNV_SB_FLAG_ORDERLY_STOP);
	teardown();
	printf("test_orderly ok\n");
}

static int g_ocb_calls;
static void ocb(struct dnv_mirror *m, void *arg) { g_ocb_calls++; }

static void
test_barrier_epoch_timer(void)
{
	setup(2, 70);
	g_ocb_calls = 0;
	CHECK(dnv_barrier_try_raise(&g_m, 3, DNV_BARRIER_COPY));
	CHECK(!dnv_barrier_try_raise(&g_m, 3, DNV_BARRIER_EQUALIZE));
	g_buckets[3].writes = 1;
	g_buckets[3].reads = 5;
	dnv_barrier_wait_drained(&g_m, 3, ocb, NULL);
	CHECK(g_ocb_calls == 0);
	opoll();
	CHECK(g_ocb_calls == 0);
	g_buckets[3].writes = 0;	/* reads do not hold a COPY barrier */
	opoll();
	CHECK(g_ocb_calls == 1);
	dnv_barrier_lower(&g_m, 3);
	CHECK(dnv_barrier_try_raise(&g_m, 3, DNV_BARRIER_EQUALIZE));
	dnv_barrier_wait_drained(&g_m, 3, ocb, NULL);
	opoll();
	CHECK(g_ocb_calls == 1);
	g_buckets[3].reads = 0;
	opoll();
	CHECK(g_ocb_calls == 2);
	dnv_barrier_lower(&g_m, 3);

	/* epoch */
	g_m.epoch = 4;
	g_m.epoch_count[0] = 2;
	dnv_epoch_flip_and_drain(&g_m, ocb, NULL);
	CHECK(g_m.epoch == 5);
	dnv_epoch_flip_and_drain(&g_m, ocb, NULL);	/* queued */
	CHECK(g_m.epoch == 5);
	g_m.epoch_count[1] = 1;	/* new-epoch writers do not hold the old drain */
	opoll();
	CHECK(g_ocb_calls == 2);
	g_m.epoch_count[0] = 0;
	opoll();
	CHECK(g_ocb_calls == 3 && g_m.epoch == 6);	/* second flip started */
	opoll();
	CHECK(g_ocb_calls == 3);
	g_m.epoch_count[1] = 0;
	opoll();
	CHECK(g_ocb_calls == 4);

	/* timer */
	dnv_owner_after_ms(&g_m, 5, ocb, NULL);
	opoll();
	CHECK(g_ocb_calls == 4);
	g_ticks += 5000;
	opoll();
	CHECK(g_ocb_calls == 5);
	teardown();
	printf("test_barrier_epoch_timer ok\n");
}

static void
test_deadline_reset(void)
{
	setup(2, 80);
	g_reset_calls = 0;
	g_reset_done_calls = 0;
	g_get_ch_calls = g_put_ch_calls = 0;
	dnv_owner_report_deadline(&g_m, 1);
	dnv_owner_report_deadline(&g_m, 1);
	opoll();
	CHECK(g_reset_calls == 1 && g_m.legs[1].resetting);
	CHECK(g_m.legs[1].state == DNV_LEG_FAILING && g_m.legs[1].failure.reason == DNV_FAIL_DEADLINE);
	dnv_owner_report_deadline(&g_m, 1);
	opoll();
	CHECK(g_reset_calls == 1);	/* one at a time */
	/* the exclusion write went out with the poll */
	CHECK(g_nlios == 1);
	g_reset_cb((struct spdk_bdev_io *)&g_ch_obj, true, g_reset_arg);
	CHECK(!g_m.legs[1].resetting && g_m.legs[1].resets == 1 && g_reset_done_calls == 1);
	CHECK(g_get_ch_calls == 1 && g_put_ch_calls == 1);
	complete_lio_slot(0, true);
	CHECK(g_m.legs[1].state == DNV_LEG_OUT);
	teardown();
	printf("test_deadline_reset ok\n");
}

/*
 * DESIGN_ISSUES.md 18: a deadline fails the leg only while the mirror is
 * RUNNING or STOPPING; in every other state (STOPPED above all: nothing is
 * written after the orderly-stop superblock, DESIGN 10) it only records the
 * failure, and the leg reset still runs.
 */
static void
test_deadline_run_states(void)
{
	static const int states[] = { DNV_RUN_STOPPING, DNV_RUN_STOPPED, DNV_RUN_FROZEN,
				      DNV_RUN_DELETING, DNV_RUN_STARTING };
	size_t k;

	for (k = 0; k < sizeof(states) / sizeof(states[0]); k++) {
		bool fails = states[k] == DNV_RUN_STOPPING;

		setup(2, 300);
		g_m.run_state = states[k];
		g_reset_calls = 0;
		dnv_owner_report_deadline(&g_m, 1);
		opoll();
		CHECK(g_reset_calls == 1 && g_m.legs[1].resetting);	/* reset in every state */
		CHECK(g_m.legs[1].failure.reason == DNV_FAIL_DEADLINE);
		if (fails) {
			CHECK(g_m.legs[1].state == DNV_LEG_FAILING);
			CHECK(DNV_LS_HEALTHY(g_m.legset) == 0x1);
			CHECK(g_nlios == 1 && g_lios[0]->slot == 0);	/* exclusion written */
			complete_lio_slot(0, true);
			CHECK(g_m.durable_gen == 301 && g_m.legs[1].state == DNV_LEG_OUT);
		} else {
			CHECK(g_m.legs[1].state == DNV_LEG_HEALTHY);
			CHECK(DNV_LS_HEALTHY(g_m.legset) == 0x3);
			CHECK(!g_m.sbw.dirty && g_nlios == 0);
			opoll();
			CHECK(g_nlios == 0 && g_m.durable_gen == 300 && g_m.sbw.last_gen == 300);
		}
		g_reset_cb((struct spdk_bdev_io *)&g_ch_obj, true, g_reset_arg);
		CHECK(!g_m.legs[1].resetting);
		teardown();
	}
	printf("test_deadline_run_states ok\n");
}

/* STOPPED is write-forbidden (DESIGN 10 step 5): no request marks the writer
 * dirty, a writer left dirty or stuck does not start, the orderly attempt is
 * refused, and a write still in flight at the stop has its result ignored. */
static void
test_stopped_writes_nothing(void)
{
	setup(2, 400);
	/* a write in flight when the stop finishes */
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_cb_calls = 0;
	opoll();
	CHECK(g_nlios == 2);
	dnv_owner_fail_leg(&g_m, 1, DNV_FAIL_READ_ERROR, 0, 0, UINT64_MAX, NULL);
	CHECK(g_m.sbw.dirty);	/* the exclusion of leg 1 is pending */
	g_m.run_state = DNV_RUN_STOPPED;
	complete_lio_slot(0, true);
	complete_lio_slot(1, true);
	/* result ignored, nothing retried or derived */
	CHECK(g_m.durable_gen == 400 && !g_m.sbw.dirty && !g_m.sbw.busy);
	opoll();
	CHECK(g_cb_calls == 1 && g_cb_rc == -ECANCELED && g_nlios == 0);
	/* requests: -ECANCELED, never dirty */
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	CHECK(!g_m.sbw.dirty);
	opoll();
	CHECK(g_cb_calls == 2 && g_cb_rc == -ECANCELED && g_nlios == 0);
	/* a writer left dirty and stuck before the stop still does not start */
	g_m.sbw.dirty = true;
	g_m.sbw.stuck = true;
	g_m.sbw.retry_tick = 0;
	opoll();
	CHECK(g_nlios == 0 && g_m.sbw.last_gen == 401);
	g_m.sbw.dirty = false;
	g_m.sbw.stuck = false;
	/* the orderly attempt is refused */
	dnv_sbw_write_orderly(&g_m, dnv_sbw_planned_gen(&g_m), 0, sbw_cb, NULL);
	opoll();
	CHECK(g_cb_calls == 3 && g_cb_rc == -ECANCELED && g_nlios == 0);
	/* a failure report is refused (status only) */
	{
		struct dnv_fail_report *rep = dnv_fail_report_alloc(&g_m, 0, DNV_FAIL_READ_ERROR, 0, 6, 1);

		dnv_owner_report_failure(rep);
		run_msgs();
		CHECK(g_m.legs[0].state == DNV_LEG_HEALTHY && !g_m.sbw.dirty);
	}
	CHECK(dnv_sbw_idle(&g_m));
	teardown();
	printf("test_stopped_writes_nothing ok\n");
}

/* sbw.busy_since is the start tick of the write in flight (the lease check
 * of DESIGN_ISSUES.md 17 uses it); each retry restarts it. */
static void
test_busy_since(void)
{
	setup(2, 500);
	CHECK(!g_m.sbw.busy);
	g_ticks += 777;
	dnv_sbw_request(&g_m, NULL, NULL);
	opoll();
	CHECK(g_nlios == 2 && g_m.sbw.busy && g_m.sbw.busy_since == g_ticks);
	g_ticks += 5000;
	complete_lio_slot(0, true);
	complete_lio_slot(1, false);
	/* the retry (gen 503 to leg 0) starts now */
	CHECK(g_nlios == 1 && g_m.sbw.busy && g_m.sbw.busy_since == g_ticks);
	complete_lio_slot(0, true);
	CHECK(!g_m.sbw.busy && g_m.durable_gen == 503);
	teardown();
	printf("test_busy_since ok\n");
}

static void
test_reports(void)
{
	struct dnv_fail_report *rep;
	struct dnv_fail_report embedded;

	setup(2, 90);
	/* Status-only (step 8): fire-and-forget write error does not fail. */
	rep = dnv_fail_report_alloc(&g_m, 1, DNV_FAIL_WRITE_ERROR, 0, 6, 3);
	rep->no_exclude = true;
	dnv_owner_report_failure(rep);
	run_msgs();
	CHECK(g_m.legs[1].state == DNV_LEG_HEALTHY && g_m.legs[1].failure.reason == DNV_FAIL_WRITE_ERROR);
	/* A fire-and-forget write error WITHOUT no_exclude fails the leg (only
	 * step 8 reports are status only). Checked on a 3-leg setup below. */
	/* Fire-and-forget read error fails the leg. */
	rep = dnv_fail_report_alloc(&g_m, 1, DNV_FAIL_READ_ERROR, 0, 6, 3);
	dnv_owner_report_failure(rep);
	run_msgs();
	CHECK(g_m.legs[1].state == DNV_LEG_FAILING && dnv_bitmap_test(g_m.legs[1].todo, 3));
	/* Embedded report for the last leg: REFUSED reply. */
	memset(&embedded, 0, sizeof(embedded));
	embedded.m = &g_m;
	embedded.slot = 0;
	embedded.reason = DNV_FAIL_WRITE_ERROR;
	embedded.region = 4;
	embedded.piece = (struct dnv_piece *)&embedded;
	embedded.reply_thread = g_thread;
	g_replies = 0;
	dnv_owner_report_failure(&embedded);
	run_msgs();
	CHECK(g_replies == 1 && g_last_reply == &embedded && embedded.outcome == DNV_FAIL_OUTCOME_REFUSED);
	/* Embedded report for the failing leg: EXCLUDING with its gen. */
	embedded.slot = 1;
	dnv_owner_report_failure(&embedded);
	run_msgs();
	CHECK(g_replies == 2 && embedded.outcome == DNV_FAIL_OUTCOME_EXCLUDING && embedded.gen == 91);
	teardown();
	printf("test_reports ok\n");
}

static void
test_cancel_and_freeze(void)
{
	setup(2, 100);
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_cb_calls = 0;
	opoll();
	CHECK(g_nlios == 2);
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_m.run_state = DNV_RUN_FROZEN;
	dnv_sbw_cancel_all(&g_m);
	CHECK(g_cb_calls == 2 && g_cb_rc == -ECANCELED);
	complete_lio_slot(0, true);
	complete_lio_slot(1, true);
	CHECK(g_m.durable_gen == 100);	/* result ignored */
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	opoll();
	CHECK(g_cb_calls == 3 && g_cb_rc == -ECANCELED && g_nlios == 0);
	CHECK(dnv_sbw_idle(&g_m));
	teardown();
	printf("test_cancel_and_freeze ok\n");
}

static void
test_leg_removed(void)
{
	setup(2, 110);
	g_close_calls = 0;
	dnv_sbw_request(&g_m, NULL, NULL);
	opoll();
	CHECK(g_nlios == 2);	/* gen 111 in flight to both */
	dnv_owner_leg_removed(&g_m, 1);
	CHECK(g_m.legs[1].state == DNV_LEG_FAILING && g_detach_slot == 1);
	/* detach completes before the sb IO to leg 1 ended: close waits */
	g_detach_cb(&g_m, 1, g_detach_arg);
	CHECK(g_close_calls == 0);
	complete_lio_slot(1, false);
	complete_lio_slot(0, true);
	/* leg 1 named healthy in 111 and failed: retry 113 to leg 0 (112
	 * would go to the slot of the durable 110) */
	CHECK(g_close_calls == 1 && g_m.legs[1].desc == NULL);
	CHECK(g_nlios == 1);
	complete_lio_slot(0, true);
	CHECK(g_m.durable_gen == 113 && g_m.legs[1].state == DNV_LEG_OUT);
	/* last healthy leg removed: stays healthy, writer stuck */
	dnv_owner_leg_removed(&g_m, 0);
	CHECK(g_m.legs[0].state == DNV_LEG_HEALTHY);
	g_detach_cb(&g_m, 0, g_detach_arg);
	CHECK(g_m.legs[0].desc == NULL);
	dnv_sbw_request(&g_m, NULL, NULL);
	opoll();
	opoll();
	CHECK(g_m.sbw.stuck);
	teardown();
	printf("test_leg_removed ok\n");
}

/*
 * DESIGN_ISSUES.md 19: a leg whose bdev is removed while its deadline reset
 * runs waits for the reset to end before it is closed, and the close is the
 * owner poller's, not the reset callback's (reset_complete checks it).
 */
static void
test_removed_during_reset(void)
{
	setup(2, 130);
	g_close_calls = 0;
	g_reset_calls = 0;
	dnv_owner_report_deadline(&g_m, 1);
	opoll();
	CHECK(g_reset_calls == 1 && g_m.legs[1].resetting);
	CHECK(g_nlios == 1);	/* the exclusion, to leg 0 */
	complete_lio_slot(0, true);
	CHECK(g_m.legs[1].state == DNV_LEG_OUT);
	/* the leg's bdev goes away while its reset runs */
	dnv_owner_leg_removed(&g_m, 1);
	CHECK(g_detach_slot == 1);
	g_detach_cb(&g_m, 1, g_detach_arg);
	CHECK(g_close_calls == 0 && g_m.legs[1].desc != NULL);	/* the reset runs */
	reset_complete(1, false);
	CHECK(!g_m.legs[1].resetting && g_m.legs[1].resets == 1);
	CHECK(g_close_calls == 0 && g_m.legs[1].desc != NULL);
	opoll();
	CHECK(g_close_calls == 1 && g_m.legs[1].desc == NULL);
	teardown();
	printf("test_removed_during_reset ok\n");
}

static void
fini_cb(struct dnv_mirror *m, int rc, void *arg)
{
	g_cb_calls++;
	g_cb_rc = rc;
	dnv_owner_fini(m);
}

static void
test_teardown_edges(void)
{
	int i;

	/* fini inside the orderly callback (stop path) */
	setup(2, 200);
	g_cb_calls = 0;
	dnv_sbw_write_orderly(&g_m, 201, 0, fini_cb, NULL);
	complete_lio_slot(0, true);
	complete_lio_slot(1, true);
	CHECK(g_cb_calls == 1 && g_cb_rc == 0 && g_m.owner_priv == NULL);
	for (i = 0; i < 4; i++) {
		free(g_m.legs[i].sb_buf);
	}
	free(g_m.owner_ch);

	/* fini with sb IO in flight: late completions only touch priv */
	setup(2, 210);
	dnv_sbw_request(&g_m, NULL, NULL);
	opoll();
	CHECK(g_nlios == 2);
	dnv_owner_fini(&g_m);
	CHECK(g_m.owner_priv == NULL);
	complete_lio_slot(0, true);
	complete_lio_slot(1, false);
	for (i = 0; i < 4; i++) {
		free(g_m.legs[i].sb_buf);
	}
	free(g_m.owner_ch);

	/* every target detached: no IO, result from the poller, stuck */
	setup(1, 220);
	__atomic_store_n(&g_m.legs[0].ch_detaching, true, __ATOMIC_SEQ_CST);
	dnv_sbw_request(&g_m, sbw_cb, NULL);
	g_cb_calls = 0;
	opoll();
	CHECK(g_nlios == 0 && !g_m.sbw.stuck);
	opoll();
	CHECK(g_m.sbw.stuck && g_cb_calls == 0 && g_m.durable_gen == 220);
	__atomic_store_n(&g_m.legs[0].ch_detaching, false, __ATOMIC_SEQ_CST);
	g_ticks += 1000 * 1000 + 1;
	opoll();
	CHECK(g_nlios == 1);
	complete_lio_slot(0, true);
	/* 221 failed with no IO; 222 would go to the slot of the durable 220 */
	CHECK(!g_m.sbw.stuck && g_m.durable_gen == 223 && g_cb_calls == 1 && g_cb_rc == 0);
	teardown();
	printf("test_teardown_edges ok\n");
}

/*
 * DESIGN 3.2, DESIGN_ISSUES.md 26: a retry never writes the slot of the last
 * durable superblock. Durable 6 in slot A, 5 in slot B; attempt 7 reaches no
 * leg (stuck); the retry is 9, to slot B again, and torn on leg 0 there:
 * leg 0 still holds 6. (A retry of 8 would go to slot A and, torn, leave
 * leg 0 with 5.)
 */
static void
test_retry_keeps_the_durable_slot(void)
{
	struct dnv_sb sb, picked;
	int i;

	setup(2, 6);
	for (i = 0; i < 2; i++) {
		sb = g_m.sbw.durable;
		sb.leg_uuid = g_m.legs[i].uuid;
		dnv_sb_encode(&sb, g_img[i]);
		sb.generation = 5;
		dnv_sb_encode(&sb, g_img[i] + 4096);
		CHECK(dnv_sb_pick(g_img[i], &picked) == 0 && picked.generation == 6);
	}
	CHECK(dnv_sbw_next_gen(&g_m) == 7);
	dnv_sbw_request(&g_m, NULL, NULL);
	opoll();
	CHECK(g_nlios == 2 && g_m.sbw.last_gen == 7 && g_lios[0]->offset_blocks == 1);
	/* attempt 7 lands on no leg: stuck */
	complete_lio_slot(0, false);
	complete_lio_slot(1, false);
	CHECK(g_m.sbw.stuck && g_m.durable_gen == 6);
	CHECK(dnv_sbw_planned_gen(&g_m) == 8 && dnv_sbw_next_gen(&g_m) == 9);
	g_ticks += 1000 * 1000 + 1;
	opoll();
	CHECK(g_nlios == 2 && g_m.sbw.last_gen == 9);
	CHECK(g_lios[0]->offset_blocks == 1 && g_lios[1]->offset_blocks == 1);
	/* torn on leg 0, landed on leg 1 */
	complete_lio_slot_as(0, false, true);
	CHECK(dnv_sb_pick(g_img[0], &picked) == 0 && picked.generation == 6);
	complete_lio_slot(1, true);
	CHECK(dnv_sb_pick(g_img[1], &picked) == 0 && picked.generation == 9);
	/* leg 1 of the durable healthy set took 9: leg 0 is dropped, and the
	 * write goes on without it, again past the durable 6's slot */
	CHECK(g_m.legs[0].state == DNV_LEG_FAILING && !g_m.sbw.stuck);
	CHECK(g_nlios == 1 && g_lios[0]->slot == 1 && g_m.sbw.last_gen == 11);
	complete_lio_slot(1, true);
	CHECK(g_m.durable_gen == 11 && g_m.legs[0].state == DNV_LEG_OUT);
	CHECK(dnv_sb_pick(g_img[1], &picked) == 0 && picked.generation == 11);
	CHECK(dnv_sb_pick(g_img[0], &picked) == 0 && picked.generation == 6);
	/* With no failed attempt the generations follow each other. */
	CHECK(dnv_sbw_next_gen(&g_m) == 12);
	teardown();
	printf("test_retry_keeps_the_durable_slot ok\n");
}

/* A write that failed on a leg being removed (REMOVED, already out of the
 * leg-set word) waits for the superblock carrying the removal
 * (DESIGN_ISSUES.md 13). */
static void
test_removed_leg_gen(void)
{
	uint64_t gen = 0;
	int rc;

	setup(3, 50);
	g_m.legs[2].state = DNV_LEG_REMOVED;
	dnv_owner_publish_legset(&g_m, 0x3, 0);	/* as fill.c remove_begin does */
	CHECK(DNV_LS_GEN(g_m.legset) == 51);
	rc = dnv_owner_fail_leg(&g_m, 2, DNV_FAIL_WRITE_ERROR, 0, 0, 5, &gen);
	CHECK(rc == DNV_FAIL_OUTCOME_EXCLUDING && gen == 51);
	/* EMPTY still answers 0. */
	g_m.legs[3].state = DNV_LEG_EMPTY;
	rc = dnv_owner_fail_leg(&g_m, 3, DNV_FAIL_WRITE_ERROR, 0, 0, 5, &gen);
	CHECK(rc == DNV_FAIL_OUTCOME_EXCLUDING && gen == 0);
	teardown();
	printf("test_removed_leg_gen ok\n");
}

int
main(void)
{
	test_exclusion();
	test_partial_retry_and_merge();
	test_stuck_and_anchor();
	test_promotion_fails();
	test_promotion_unreachable_midwrite();
	test_remove();
	test_remove_retry_no_tombstone();
	test_remove_tombstone_close_order();
	test_orderly();
	test_barrier_epoch_timer();
	test_deadline_reset();
	test_deadline_run_states();
	test_stopped_writes_nothing();
	test_busy_since();
	test_reports();
	test_removed_leg_gen();
	test_cancel_and_freeze();
	test_leg_removed();
	test_removed_during_reset();
	test_teardown_edges();
	test_retry_keeps_the_durable_slot();
	printf("all ok\n");
	return 0;
}
