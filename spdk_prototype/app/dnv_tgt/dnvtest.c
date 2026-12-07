/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnvtest: test-only RPCs of dnv_tgt (see dnvtest.h for the RPCs, the block
 * pattern, the journal and the checking rules). Everything here runs on the
 * app thread: RPC handlers, descriptors (opened there, so their events come
 * there), IO channels and completions.
 *
 * Lifetimes: every context that has IO in flight (or queued for -ENOMEM)
 * holds a reference on the descriptor it used and stays allocated until
 * that IO ends, whatever happened meanwhile (RPC answered on timeout, load
 * stopped, bdev removed). A descriptor that is retired (REMOVE event,
 * reopened for writing, dnvtest_close, shutdown) is closed when its last IO
 * ends.
 */

#include "spdk/stdinc.h"
#include "spdk/base64.h"
#include "spdk/bdev.h"
#include "spdk/crc32.h"
#include "spdk/endian.h"
#include "spdk/env.h"
#include "spdk/json.h"
#include "spdk/jsonrpc.h"
#include "spdk/log.h"
#include "spdk/nvme_spec.h"
#include "spdk/queue.h"
#include "spdk/rpc.h"
#include "spdk/string.h"
#include "spdk/thread.h"
#include "spdk/util.h"

#include "dnvtest.h"

SPDK_LOG_REGISTER_COMPONENT(dnvtest)

#define DNVTEST_MAGIC			"DNVTSTBK"
#define DNVTEST_SEED_MAX		((uint64_t)INT64_MAX)
#define DNVTEST_MAX_IO_BLOCKS		1024u
#define DNVTEST_MAX_LOAD_QD		128u
#define DNVTEST_MAX_LOAD_IO_BLOCKS	32u
#define DNVTEST_MAX_RANGE_BLOCKS	(1ULL << 25)	/* 128 GiB; 56 bytes of state per block */
#define DNVTEST_MAX_SAMPLES		100u
#define DNVTEST_DEFAULT_TIMEOUT_MS	60000u
#define DNVTEST_VERIFY_TIMEOUT_MS	600000u
#define DNVTEST_MAX_TIMEOUT_MS		(24ULL * 3600 * 1000)
#define DNVTEST_VERIFY_CHUNK		256u		/* blocks per verify read (1 MiB) */
#define DNVTEST_LOAD_POLL_US		100u
#define DNVTEST_LOAD_FAIL_BACKOFF_US	10000u		/* no new load IO for 10 ms after a failure */
#define DNVTEST_REOPEN_RETRY_US		1000000u
#define DNVTEST_LOAD_PICK_TRIES		16u
#define DNVTEST_LOG_VIOLATIONS		10u
#define DNVTEST_MAX_RAW_BLOCKS		16u		/* dnvtest_read_raw */
#define DNVTEST_LINE_MAX		64u		/* longest journal line, with room */
#define DNVTEST_TORN_MARK		'!'		/* ends a cut line that a recording verify
							 * closed (dnvtest.h "Journal") */

static bool g_dnvtest_shutdown;

/* ------------------------------------------------------------------ */
/* Block pattern                                                       */
/* ------------------------------------------------------------------ */

static inline uint64_t
dnvtest_splitmix64(uint64_t *state)
{
	uint64_t z = (*state += 0x9E3779B97F4A7C15ULL);

	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9ULL;
	z = (z ^ (z >> 27)) * 0x94D049BB133111EBULL;
	return z ^ (z >> 31);
}

void
dnvtest_pattern_fill(void *block, uint64_t lba, uint64_t seed)
{
	uint8_t *b = block;
	uint64_t state = seed * 0x9E3779B97F4A7C15ULL + lba * 0xC2B2AE3D27D4EB4FULL;
	uint32_t off, crc;

	memcpy(b, DNVTEST_MAGIC, 8);
	to_le64(b + 8, lba);
	to_le64(b + 16, seed);
	to_le32(b + 24, 0);
	for (off = 28; off + 8 <= DNVTEST_BLOCK_SIZE; off += 8) {
		to_le64(b + off, dnvtest_splitmix64(&state));
	}
	/* 4068 stream bytes: 508 whole outputs and 4 bytes of the 509th. */
	to_le32(b + off, (uint32_t)dnvtest_splitmix64(&state));
	crc = spdk_crc32c_update(b, DNVTEST_BLOCK_SIZE, ~0u) ^ ~0u;
	to_le32(b + 24, crc);
}

static bool
dnvtest_block_is_zero(const uint8_t *b)
{
	return b[0] == 0 && memcmp(b, b + 1, DNVTEST_BLOCK_SIZE - 1) == 0;
}

int64_t
dnvtest_pattern_decode(const void *block, uint64_t lba)
{
	const uint8_t *b = block;
	uint8_t expect[DNVTEST_BLOCK_SIZE];
	uint64_t seed;

	if (memcmp(b, DNVTEST_MAGIC, 8) != 0) {
		return dnvtest_block_is_zero(b) ? 0 : -1;
	}
	if (from_le64(b + 8) != lba) {
		return -1;
	}
	seed = from_le64(b + 16);
	if (seed == 0 || seed > DNVTEST_SEED_MAX) {
		return -1;
	}
	/* Rebuilding the block checks the CRC and the stream at once. */
	dnvtest_pattern_fill(expect, lba, seed);
	if (memcmp(expect, b, DNVTEST_BLOCK_SIZE) != 0) {
		return -1;
	}
	return (int64_t)seed;
}

/* ------------------------------------------------------------------ */
/* Checking one block (dnvtest.h)                                      */
/* ------------------------------------------------------------------ */

enum dnvtest_kind {
	DNVTEST_OK = 0,
	DNVTEST_GARBAGE,
	DNVTEST_BACK_IN_TIME,
	DNVTEST_LOST,
	DNVTEST_UNEXPECTED,
	DNVTEST_KIND_COUNT,
};

static const char *const g_dnvtest_kind_names[DNVTEST_KIND_COUNT] = {
	"ok", "garbage", "back_in_time", "lost", "unexpected",
};

/* What a write-class IO does to a block (journal "I ... [z|u]"). */
enum dnvtest_wkind {
	DNVTEST_WK_WRITE,	/* the pattern of its seed */
	DNVTEST_WK_ZERO,	/* Write Zeroes: zeros, with its seed as version */
	DNVTEST_WK_UNMAP,	/* Unmap: undefined content (DESIGN 5.4) */
};

#define DNVTEST_BLK_INFLIGHT		0x1	/* a load IO covers this block */
#define DNVTEST_BLK_KNOWN		0x2	/* acked and the ACKED_* flags give the block's
						 * acknowledged state; else its content from
						 * before the journal is unknown */
#define DNVTEST_BLK_ACKED_ZERO		0x4	/* that state is zeros: a Write Zeroes, or
						 * assume_zero (acked 0) */
#define DNVTEST_BLK_ACKED_UNMAP		0x8	/* that state is undefined: an Unmap */

/*
 * What a load (live) or a journal replay (verify) knows about one block.
 * Versions are seeds: unique per write-class IO and growing over time, so
 * "older" is "smaller"; 0 is the content from before any journaled IO.
 */
struct dnvtest_blk {
	uint64_t	acked;		/* seed of the last acknowledged write, Write Zeroes or
					 * Unmap; 0 = none */
	uint64_t	issued_max;	/* largest seed issued to this block; 0 = none */
	uint64_t	zero_max;	/* largest Write Zeroes seed issued (valid if > acked) */
	uint64_t	unmap_max;	/* largest Unmap seed issued (valid if > acked) */
	uint64_t	floor;		/* version of the newest fixed read; 0 = none */
	int64_t		last_read;	/* value of the last read checked */
	uint8_t		flags;
};

struct dnvtest_sample {
	uint64_t		lba;
	enum dnvtest_kind	kind;
	int64_t			seed;
	uint64_t		acked;
	int64_t			last_read;
	uint64_t		floor;
	uint64_t		line;	/* journal line of an R line; 0 = a read of this call */
};

/*
 * A set of seeds (never 0): open addressing with linear probing. Seeds are
 * unique per IO, so the failed ones identify failed writes (finding
 * verify-cannot-detect-post-crash-back-in-time: "keep a set of failed
 * seeds").
 */
struct dnvtest_seedset {
	uint64_t	*slots;		/* 0 = empty */
	uint64_t	cap;		/* 0 or a power of two */
	uint64_t	n;
};

static inline uint64_t
dnvtest_seed_hash(uint64_t s)
{
	s ^= s >> 33;
	s *= 0xFF51AFD7ED558CCDULL;
	s ^= s >> 33;
	return s;
}

static bool
dnvtest_seedset_has(const struct dnvtest_seedset *set, uint64_t seed)
{
	uint64_t i;

	if (set->cap == 0) {
		return false;
	}
	for (i = dnvtest_seed_hash(seed) & (set->cap - 1); set->slots[i] != 0;
	     i = (i + 1) & (set->cap - 1)) {
		if (set->slots[i] == seed) {
			return true;
		}
	}
	return false;
}

static void
dnvtest_seedset_put(uint64_t *slots, uint64_t cap, uint64_t seed)
{
	uint64_t i = dnvtest_seed_hash(seed) & (cap - 1);

	while (slots[i] != 0) {
		i = (i + 1) & (cap - 1);
	}
	slots[i] = seed;
}

static int
dnvtest_seedset_add(struct dnvtest_seedset *set, uint64_t seed)
{
	uint64_t *slots, cap, i;

	assert(seed != 0);
	if (dnvtest_seedset_has(set, seed)) {
		return 0;
	}
	if ((set->n + 1) * 2 > set->cap) {
		cap = set->cap != 0 ? set->cap * 2 : 64;
		slots = calloc(cap, sizeof(*slots));
		if (slots == NULL) {
			return -ENOMEM;
		}
		for (i = 0; i < set->cap; i++) {
			if (set->slots[i] != 0) {
				dnvtest_seedset_put(slots, cap, set->slots[i]);
			}
		}
		free(set->slots);
		set->slots = slots;
		set->cap = cap;
	}
	dnvtest_seedset_put(set->slots, set->cap, seed);
	set->n++;
	return 0;
}

static void
dnvtest_seedset_clear(struct dnvtest_seedset *set)
{
	free(set->slots);
	memset(set, 0, sizeof(*set));
}

/* How the reads of one checker are judged (dnvtest.h "Checking"). */
struct dnvtest_rules {
	uint64_t			min_seed;	/* seeds the writer issued are > min_seed */
	uint64_t			init_max;	/* a seed <= init_max may be content from
							 * before the journal (unknown blocks) */
	const struct dnvtest_seedset	*failed;	/* failed seeds; NULL: every seed issued
							 * after the ack failed (live load: it
							 * never reads a block with IO in flight) */
	bool				all_fixed;	/* every read is a floor, even of a failed
							 * seed (V lines, verify reads: no writer) */
};

static bool
dnvtest_seed_fixed(const struct dnvtest_rules *r, uint64_t seed)
{
	/* DESIGN_ISSUES 8: a failed write seen by a read concurrent with it may
	 * be lost later, so a read of a failed seed is no floor. A seed pending
	 * at a crash that was read is one (REQUIREMENTS F2). */
	return r->all_fixed || (r->failed != NULL && !dnvtest_seedset_has(r->failed, seed));
}

/* The versions that can explain one read value (dnvtest_classify). */
struct dnvtest_expl {
	uint64_t	floor;		/* the block's floor */
	uint64_t	guarantee;	/* smallest version an admissible explanation proves */
	bool		any;		/* some explanation, admissible or not */
	bool		admissible;	/* some explanation at or above the floor */
};

static void
dnvtest_expl_add(struct dnvtest_expl *e, uint64_t version, bool fixed)
{
	e->any = true;
	if (version < e->floor) {
		return;
	}
	e->admissible = true;
	/* An explanation that is no floor (failed seed, undefined content)
	 * proves nothing beyond the current floor. */
	e->guarantee = spdk_min(e->guarantee, fixed ? version : e->floor);
}

/*
 * Classifies read value s (seed >= 1, 0 zeros, -1 garbage) of blk (rules in
 * dnvtest.h "Checking"). On DNVTEST_OK, *floor_out (if not NULL) gets the
 * block's floor after this read. Every explanation of s is a version: the
 * acknowledged state, the content from before the journal (unknown blocks),
 * or an IO issued after the ack (pending, crashed or failed). s is ok if an
 * explanation is at or above the floor (finding
 * verify-cannot-detect-post-crash-back-in-time: the back-in-time test comes
 * before the ok cases).
 */
static enum dnvtest_kind
dnvtest_classify(int64_t s, const struct dnvtest_blk *blk, const struct dnvtest_rules *r,
		 uint64_t *floor_out)
{
	struct dnvtest_expl e = { .floor = blk->floor, .guarantee = UINT64_MAX };
	uint64_t u = s > 0 ? (uint64_t)s : 0;

	if (blk->flags & DNVTEST_BLK_KNOWN) {
		if (blk->flags & DNVTEST_BLK_ACKED_UNMAP) {
			/* Undefined after an Unmap: zeros, garbage or an older seed. */
			if (s <= 0 || u < blk->acked) {
				dnvtest_expl_add(&e, blk->acked, false);
			}
		} else if (blk->flags & DNVTEST_BLK_ACKED_ZERO) {
			if (s == 0) {
				dnvtest_expl_add(&e, blk->acked, true);
			}
		} else if (s > 0 && u == blk->acked) {
			dnvtest_expl_add(&e, blk->acked, true);
		}
	} else if (s == 0) {
		/* Unknown block: zeros from before the journal. */
		dnvtest_expl_add(&e, 0, true);
	} else if (s > 0 && u <= r->init_max) {
		/* Unknown block: a pattern written before the journal. Garbage
		 * is never content a test writer left (finding
		 * verify-unknown-acked-hides-garbage). */
		dnvtest_expl_add(&e, u, true);
	}
	/* IOs issued after the ack. A valid pattern names its own block and
	 * seeds are unique and grow, so a seed in (acked, issued_max] was
	 * issued to this block after the ack. */
	if (s > 0 && u > blk->acked && u <= blk->issued_max && u > r->min_seed) {
		dnvtest_expl_add(&e, u, dnvtest_seed_fixed(r, u));
	}
	if (s == 0 && blk->zero_max > blk->acked) {
		dnvtest_expl_add(&e, blk->zero_max, dnvtest_seed_fixed(r, blk->zero_max));
	}
	if (blk->unmap_max > blk->acked && (s <= 0 || u < blk->unmap_max)) {
		dnvtest_expl_add(&e, blk->unmap_max, false);
	}

	if (e.admissible) {
		if (floor_out != NULL) {
			*floor_out = spdk_max(blk->floor, e.guarantee);
		}
		return DNVTEST_OK;
	}
	if (e.any) {
		return DNVTEST_BACK_IN_TIME;	/* explained only by versions below the floor */
	}
	if (s < 0) {
		return DNVTEST_GARBAGE;
	}
	if (u < blk->floor) {
		return DNVTEST_BACK_IN_TIME;
	}
	if ((blk->flags & DNVTEST_BLK_KNOWN) && u < blk->acked) {
		return DNVTEST_LOST;
	}
	return DNVTEST_UNEXPECTED;
}

/* Makes s the block's last read; floor is from dnvtest_classify (unchanged
 * after a violation). */
static void
dnvtest_note_read(struct dnvtest_blk *blk, int64_t s, uint64_t floor)
{
	blk->last_read = s;
	blk->floor = floor;
}

/* A write-class IO with this seed was issued to blk. */
static void
dnvtest_blk_issue(struct dnvtest_blk *blk, uint64_t seed, enum dnvtest_wkind wk)
{
	blk->issued_max = spdk_max(blk->issued_max, seed);
	if (wk == DNVTEST_WK_ZERO) {
		blk->zero_max = spdk_max(blk->zero_max, seed);
	} else if (wk == DNVTEST_WK_UNMAP) {
		blk->unmap_max = spdk_max(blk->unmap_max, seed);
	}
}

/* A write-class IO with this seed was acknowledged on blk. Older seeds that
 * were issued and not acknowledged count no more (they are < acked). */
static void
dnvtest_blk_ack(struct dnvtest_blk *blk, uint64_t seed, enum dnvtest_wkind wk)
{
	dnvtest_blk_issue(blk, seed, wk);
	blk->acked = seed;
	blk->flags &= (uint8_t)~(DNVTEST_BLK_ACKED_ZERO | DNVTEST_BLK_ACKED_UNMAP);
	blk->flags |= DNVTEST_BLK_KNOWN;
	if (wk == DNVTEST_WK_ZERO) {
		blk->flags |= DNVTEST_BLK_ACKED_ZERO;
	} else if (wk == DNVTEST_WK_UNMAP) {
		blk->flags |= DNVTEST_BLK_ACKED_UNMAP;
	}
}

/* The block was zeroed outside the journal (assume_zero, journal "A"): it
 * holds zeros, version 0, and nothing journaled before counts. */
static void
dnvtest_blk_assume_zero(struct dnvtest_blk *blk)
{
	uint8_t inflight = blk->flags & DNVTEST_BLK_INFLIGHT;

	memset(blk, 0, sizeof(*blk));
	blk->flags = inflight | DNVTEST_BLK_KNOWN | DNVTEST_BLK_ACKED_ZERO;
}

static void
dnvtest_sample_set(struct dnvtest_sample *sample, uint64_t lba, enum dnvtest_kind kind, int64_t s,
		   const struct dnvtest_blk *blk, uint64_t line)
{
	sample->lba = lba;
	sample->kind = kind;
	sample->seed = s;
	sample->acked = blk->acked;
	sample->last_read = blk->last_read;
	sample->floor = blk->floor;
	sample->line = line;
}

static void
dnvtest_write_samples(struct spdk_json_write_ctx *w, const char *name,
		      const struct dnvtest_sample *samples, uint32_t n)
{
	uint32_t i;

	spdk_json_write_named_array_begin(w, name);
	for (i = 0; i < n; i++) {
		spdk_json_write_object_begin(w);
		spdk_json_write_named_uint64(w, "lba", samples[i].lba);
		spdk_json_write_named_string(w, "kind", g_dnvtest_kind_names[samples[i].kind]);
		spdk_json_write_named_int64(w, "seed", samples[i].seed);
		spdk_json_write_named_uint64(w, "acked", samples[i].acked);
		spdk_json_write_named_int64(w, "last_read", samples[i].last_read);
		spdk_json_write_named_uint64(w, "floor", samples[i].floor);
		if (samples[i].line != 0) {
			spdk_json_write_named_uint64(w, "line", samples[i].line);
		}
		spdk_json_write_object_end(w);
	}
	spdk_json_write_array_end(w);
}

/* One journal append: one write(2) on an O_APPEND descriptor (dnvtest.h
 * "Journal"). Returns 0 or -errno. */
static int
dnvtest_journal_append(int fd, const char *buf, size_t len)
{
	ssize_t rc;

	while (len > 0) {
		rc = write(fd, buf, len);
		if (rc < 0) {
			if (errno == EINTR) {
				continue;
			}
			return -errno;
		}
		buf += rc;
		len -= (size_t)rc;
	}
	return 0;
}

/* ------------------------------------------------------------------ */
/* Descriptors: one per bdev name, one channel on the app thread       */
/* ------------------------------------------------------------------ */

struct dnvtest_bdev {
	char				*name;
	struct spdk_bdev_desc		*desc;
	struct spdk_io_channel		*ch;
	bool				write;
	bool				retired;
	uint64_t			inflight;	/* IOs (and -ENOMEM waits) using it */
	TAILQ_ENTRY(dnvtest_bdev)	link;		/* g_bdevs, or g_retired_bdevs */
};

static TAILQ_HEAD(, dnvtest_bdev) g_bdevs = TAILQ_HEAD_INITIALIZER(g_bdevs);
static TAILQ_HEAD(, dnvtest_bdev) g_retired_bdevs = TAILQ_HEAD_INITIALIZER(g_retired_bdevs);

static struct dnvtest_bdev *
dnvtest_bdev_find(const char *name)
{
	struct dnvtest_bdev *h;

	TAILQ_FOREACH(h, &g_bdevs, link) {
		if (strcmp(h->name, name) == 0) {
			return h;
		}
	}
	return NULL;
}

static void
dnvtest_bdev_close(struct dnvtest_bdev *h)
{
	assert(h->retired && h->inflight == 0);
	TAILQ_REMOVE(&g_retired_bdevs, h, link);
	SPDK_DEBUGLOG(dnvtest, "closing %s (%s)\n", h->name, h->write ? "read-write" : "read-only");
	spdk_put_io_channel(h->ch);
	spdk_bdev_close(h->desc);
	free(h->name);
	free(h);
}

/* Takes the descriptor out of use; it closes when its last IO ends. */
static void
dnvtest_bdev_retire(struct dnvtest_bdev *h)
{
	if (!h->retired) {
		TAILQ_REMOVE(&g_bdevs, h, link);
		TAILQ_INSERT_TAIL(&g_retired_bdevs, h, link);
		h->retired = true;
		if (h->inflight == 0) {
			dnvtest_bdev_close(h);
		}
	}
	/* Already retired: it has IO in flight (else it would be closed). */
}

static void
dnvtest_bdev_put(struct dnvtest_bdev *h)
{
	assert(h->inflight > 0);
	h->inflight--;
	if (h->retired && h->inflight == 0) {
		dnvtest_bdev_close(h);
	}
}

static void
dnvtest_bdev_event_cb(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *ctx)
{
	struct dnvtest_bdev *h = ctx;

	switch (type) {
	case SPDK_BDEV_EVENT_REMOVE:
		/* bdev.h: the descriptor must be closed by its owner. */
		SPDK_NOTICELOG("bdev %s is being removed: dnvtest closes its descriptor%s\n", h->name,
			       h->inflight > 0 ? " after its IO ends" : "");
		dnvtest_bdev_retire(h);
		break;
	default:
		SPDK_DEBUGLOG(dnvtest, "bdev %s: event %d ignored\n", h->name, (int)type);
		break;
	}
}

/*
 * Returns the current descriptor of a bdev, opened read-only unless write
 * is asked; a read-only descriptor is replaced by a read-write one when a
 * write is asked (the old one closes when its IO ends).
 */
static int
dnvtest_bdev_get(const char *name, bool write, struct dnvtest_bdev **out)
{
	struct dnvtest_bdev *cur, *h;
	int rc;

	cur = dnvtest_bdev_find(name);
	if (cur != NULL && (cur->write || !write)) {
		*out = cur;
		return 0;
	}

	h = calloc(1, sizeof(*h));
	if (h == NULL) {
		return -ENOMEM;
	}
	h->name = strdup(name);
	if (h->name == NULL) {
		free(h);
		return -ENOMEM;
	}
	rc = spdk_bdev_open_ext(name, write, dnvtest_bdev_event_cb, h, &h->desc);
	if (rc != 0) {
		free(h->name);
		free(h);
		return rc;
	}
	h->ch = spdk_bdev_get_io_channel(h->desc);
	if (h->ch == NULL) {
		spdk_bdev_close(h->desc);
		free(h->name);
		free(h);
		return -ENOMEM;
	}
	h->write = write;
	if (cur != NULL) {
		dnvtest_bdev_retire(cur);
	}
	TAILQ_INSERT_TAIL(&g_bdevs, h, link);
	SPDK_DEBUGLOG(dnvtest, "opened %s (%s)\n", name, write ? "read-write" : "read-only");
	*out = h;
	return 0;
}

/* RPC helpers: on failure they answer the request and return NULL. */
static struct dnvtest_bdev *
dnvtest_bdev_get_rpc(struct spdk_jsonrpc_request *request, const char *name, bool write)
{
	struct dnvtest_bdev *h;
	int rc;

	rc = dnvtest_bdev_get(name, write, &h);
	if (rc != 0) {
		spdk_jsonrpc_send_error_response_fmt(request, rc, "cannot open bdev %s%s: %s", name,
						     write ? " for writing" : "", spdk_strerror(-rc));
		return NULL;
	}
	return h;
}

static struct spdk_bdev *
dnvtest_bdev_check_rpc(struct spdk_jsonrpc_request *request, struct dnvtest_bdev *h,
		       uint64_t offset, uint64_t num)
{
	struct spdk_bdev *bdev = spdk_bdev_desc_get_bdev(h->desc);
	uint64_t blocks = spdk_bdev_get_num_blocks(bdev);

	if (spdk_bdev_get_block_size(bdev) != DNVTEST_BLOCK_SIZE) {
		spdk_jsonrpc_send_error_response_fmt(request, -EINVAL,
						     "bdev %s has %" PRIu32 "-byte blocks; dnvtest needs %u",
						     h->name, spdk_bdev_get_block_size(bdev), DNVTEST_BLOCK_SIZE);
		return NULL;
	}
	if (num == 0 || offset > blocks || num > blocks - offset) {
		spdk_jsonrpc_send_error_response_fmt(request, -ERANGE,
						     "blocks %" PRIu64 "+%" PRIu64 " are outside bdev %s (%" PRIu64 " blocks)",
						     offset, num, h->name, blocks);
		return NULL;
	}
	return bdev;
}

static void *
dnvtest_buf_alloc(struct spdk_bdev *bdev, uint64_t blocks)
{
	size_t align = spdk_max(spdk_bdev_get_buf_align(bdev), (size_t)DNVTEST_BLOCK_SIZE);

	return spdk_dma_zmalloc(blocks * DNVTEST_BLOCK_SIZE, align, NULL);
}

static bool
dnvtest_refuse_rpc(struct spdk_jsonrpc_request *request)
{
	if (!g_dnvtest_shutdown) {
		return false;
	}
	spdk_jsonrpc_send_error_response(request, -ESHUTDOWN, "dnv_tgt is shutting down");
	return true;
}

static bool
dnvtest_timeout_ok_rpc(struct spdk_jsonrpc_request *request, uint64_t timeout_ms)
{
	if (timeout_ms <= DNVTEST_MAX_TIMEOUT_MS) {
		return true;
	}
	spdk_jsonrpc_send_error_response_fmt(request, -EINVAL, "timeout_ms must be at most %" PRIu64,
					     (uint64_t)DNVTEST_MAX_TIMEOUT_MS);
	return false;
}

/* ------------------------------------------------------------------ */
/* Submitting                                                          */
/* ------------------------------------------------------------------ */

enum dnvtest_op {
	DNVTEST_OP_READ,
	DNVTEST_OP_WRITE,
	DNVTEST_OP_WRITE_ZEROES,
	DNVTEST_OP_UNMAP,
};

static int
dnvtest_parse_op(const char *s, enum dnvtest_op *op)
{
	if (strcmp(s, "read") == 0) {
		*op = DNVTEST_OP_READ;
	} else if (strcmp(s, "write") == 0) {
		*op = DNVTEST_OP_WRITE;
	} else if (strcmp(s, "write_zeroes") == 0) {
		*op = DNVTEST_OP_WRITE_ZEROES;
	} else if (strcmp(s, "unmap") == 0) {
		*op = DNVTEST_OP_UNMAP;
	} else {
		return -EINVAL;
	}
	return 0;
}

static int
dnvtest_submit(struct dnvtest_bdev *h, enum dnvtest_op op, void *buf, uint64_t lba, uint64_t num,
	       spdk_bdev_io_completion_cb cb, void *cb_arg)
{
	switch (op) {
	case DNVTEST_OP_READ:
		return spdk_bdev_read_blocks(h->desc, h->ch, buf, lba, num, cb, cb_arg);
	case DNVTEST_OP_WRITE:
		return spdk_bdev_write_blocks(h->desc, h->ch, buf, lba, num, cb, cb_arg);
	case DNVTEST_OP_WRITE_ZEROES:
		return spdk_bdev_write_zeroes_blocks(h->desc, h->ch, lba, num, cb, cb_arg);
	case DNVTEST_OP_UNMAP:
		return spdk_bdev_unmap_blocks(h->desc, h->ch, lba, num, cb, cb_arg);
	}
	return -EINVAL;
}

/* After -ENOMEM from a submit, right away (bdev.h): retry when a bdev_io
 * is free. Returns 0 or the error that keeps it from being queued. */
static int
dnvtest_queue_retry(struct dnvtest_bdev *h, struct spdk_bdev_io_wait_entry *wait,
		    spdk_bdev_io_wait_cb fn, void *arg)
{
	wait->bdev = spdk_bdev_desc_get_bdev(h->desc);
	wait->cb_fn = fn;
	wait->cb_arg = arg;
	wait->dep_unblock = false;
	return spdk_bdev_queue_io_wait(wait->bdev, h->ch, wait);
}

/* ------------------------------------------------------------------ */
/* dnvtest_io, dnvtest_io_status                                       */
/* ------------------------------------------------------------------ */

struct dnvtest_run {
	uint64_t	lba;
	uint64_t	count;
	int64_t		seed;
};

struct dnvtest_result {
	bool			success;
	bool			is_read;
	int			sct;
	int			sc;
	int			err;	/* > 0: dnvtest or the bdev layer refused the IO */
	bool			raw;	/* dnvtest_read_raw: data instead of runs */
	struct dnvtest_run	*runs;
	uint64_t		nruns;
	char			*data;	/* raw: base64 of the blocks read */
};

struct dnvtest_job {
	uint64_t		id;
	bool			done;
	struct dnvtest_result	res;
	TAILQ_ENTRY(dnvtest_job) link;
};

static TAILQ_HEAD(, dnvtest_job) g_jobs = TAILQ_HEAD_INITIALIZER(g_jobs);
static uint64_t g_next_job_id;

struct dnvtest_io {
	struct dnvtest_bdev		*h;
	enum dnvtest_op			op;
	uint64_t			lba;
	uint64_t			num;
	uint64_t			pat_off;	/* lba_offset: blocks decode/stamp as lba - pat_off */
	uint8_t				*buf;
	struct spdk_bdev_io_wait_entry	wait;
	struct spdk_jsonrpc_request	*request;	/* sync, until answered */
	struct spdk_poller		*timer;		/* sync timeout */
	struct dnvtest_job		*job;		/* async */
	struct dnvtest_result		res;
	TAILQ_ENTRY(dnvtest_io)		link;		/* g_sync_ios while request is set */
};

/* Sync calls not answered yet: dnvtest_shutdown() answers them, because the
 * RPC server frees its connections once the app stops. */
static TAILQ_HEAD(, dnvtest_io) g_sync_ios = TAILQ_HEAD_INITIALIZER(g_sync_ios);

/* Takes the pending request out of io; the caller answers it at once. */
static struct spdk_jsonrpc_request *
dnvtest_io_take_request(struct dnvtest_io *io)
{
	struct spdk_jsonrpc_request *request = io->request;

	if (request != NULL) {
		TAILQ_REMOVE(&g_sync_ios, io, link);
		io->request = NULL;
	}
	return request;
}

static void
dnvtest_result_clear(struct dnvtest_result *res)
{
	free(res->runs);
	res->runs = NULL;
	res->nruns = 0;
	free(res->data);
	res->data = NULL;
}

/* Runs are keyed by the read LBA; each block decodes as the pattern of
 * (read LBA - pat_off) (dnvtest_io "lba_offset"). */
static int
dnvtest_build_runs(struct dnvtest_result *res, const uint8_t *buf, uint64_t lba, uint64_t num,
		   uint64_t pat_off)
{
	struct dnvtest_run *r;
	uint64_t i;
	int64_t s;

	res->runs = calloc(num, sizeof(*res->runs));
	if (res->runs == NULL) {
		return -ENOMEM;
	}
	for (i = 0; i < num; i++) {
		s = dnvtest_pattern_decode(buf + i * DNVTEST_BLOCK_SIZE, lba + i - pat_off);
		if (res->nruns > 0 && res->runs[res->nruns - 1].seed == s) {
			res->runs[res->nruns - 1].count++;
			continue;
		}
		r = &res->runs[res->nruns++];
		r->lba = lba + i;
		r->count = 1;
		r->seed = s;
	}
	return 0;
}

/* dnvtest_read_raw: the blocks read, in base64. */
static int
dnvtest_build_raw(struct dnvtest_result *res, const uint8_t *buf, uint64_t num)
{
	size_t len = (size_t)num * DNVTEST_BLOCK_SIZE;

	res->data = malloc(spdk_base64_get_encoded_strlen(len) + 1);
	if (res->data == NULL) {
		return -ENOMEM;
	}
	return spdk_base64_encode(res->data, buf, len);
}

static void
dnvtest_write_result(struct spdk_json_write_ctx *w, const struct dnvtest_result *res, bool done)
{
	uint64_t i;

	spdk_json_write_object_begin(w);
	if (done) {
		spdk_json_write_named_bool(w, "done", true);
	}
	spdk_json_write_named_string(w, "status", res->success ? "success" : "failed");
	spdk_json_write_named_int32(w, "nvme_sct", res->sct);
	spdk_json_write_named_int32(w, "nvme_sc", res->sc);
	if (res->err != 0) {
		spdk_json_write_named_int32(w, "errno", res->err);
	}
	if (res->raw && res->success) {
		spdk_json_write_named_string(w, "data", res->data);
	} else if (res->is_read && res->success) {
		spdk_json_write_named_array_begin(w, "runs");
		for (i = 0; i < res->nruns; i++) {
			spdk_json_write_array_begin(w);
			spdk_json_write_uint64(w, res->runs[i].lba);
			spdk_json_write_uint64(w, res->runs[i].count);
			spdk_json_write_int64(w, res->runs[i].seed);
			spdk_json_write_array_end(w);
		}
		spdk_json_write_array_end(w);
	}
	spdk_json_write_object_end(w);
}

static void
dnvtest_io_free(struct dnvtest_io *io)
{
	assert(io->h == NULL && io->timer == NULL);
	spdk_dma_free(io->buf);
	dnvtest_result_clear(&io->res);
	free(io);
}

/* The IO ended (or was refused): deliver the result, then free. */
static void
dnvtest_io_finish(struct dnvtest_io *io)
{
	struct spdk_jsonrpc_request *request;
	struct spdk_json_write_ctx *w;

	dnvtest_bdev_put(io->h);
	io->h = NULL;
	spdk_poller_unregister(&io->timer);
	request = dnvtest_io_take_request(io);
	if (request != NULL) {
		w = spdk_jsonrpc_begin_result(request);
		dnvtest_write_result(w, &io->res, false);
		spdk_jsonrpc_end_result(request, w);
	} else if (io->job != NULL) {
		io->job->res = io->res;		/* the job takes the runs */
		memset(&io->res, 0, sizeof(io->res));
		io->job->done = true;
	}
	/* else: a sync call already answered "timeout"; the result is dropped. */
	dnvtest_io_free(io);
}

static void
dnvtest_io_done(struct spdk_bdev_io *bdev_io, bool success, void *arg)
{
	struct dnvtest_io *io = arg;
	uint32_t cdw0;

	spdk_bdev_io_get_nvme_status(bdev_io, &cdw0, &io->res.sct, &io->res.sc);
	spdk_bdev_free_io(bdev_io);
	io->res.success = success;
	if (success && io->op == DNVTEST_OP_READ &&
	    (io->res.raw ? dnvtest_build_raw(&io->res, io->buf, io->num) :
	     dnvtest_build_runs(&io->res, io->buf, io->lba, io->num, io->pat_off)) != 0) {
		io->res.success = false;
		io->res.err = ENOMEM;
	}
	dnvtest_io_finish(io);
}

static void
dnvtest_io_submit(void *arg)
{
	struct dnvtest_io *io = arg;
	int rc;

	rc = dnvtest_submit(io->h, io->op, io->buf, io->lba, io->num, dnvtest_io_done, io);
	if (rc == -ENOMEM) {
		rc = dnvtest_queue_retry(io->h, &io->wait, dnvtest_io_submit, io);
	}
	if (rc != 0) {
		SPDK_ERRLOG("dnvtest_io on %s: submit failed: %s\n", io->h->name, spdk_strerror(-rc));
		io->res.success = false;
		io->res.sct = SPDK_NVME_SCT_GENERIC;
		io->res.sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
		io->res.err = -rc;
		dnvtest_io_finish(io);
	}
}

static int
dnvtest_io_timeout(void *arg)
{
	struct dnvtest_io *io = arg;
	struct spdk_jsonrpc_request *request;
	struct spdk_json_write_ctx *w;

	spdk_poller_unregister(&io->timer);
	request = dnvtest_io_take_request(io);
	if (request != NULL) {
		SPDK_WARNLOG("dnvtest_io on %s at %" PRIu64 "+%" PRIu64 ": timeout, IO still in flight\n",
			     io->h->name, io->lba, io->num);
		w = spdk_jsonrpc_begin_result(request);
		spdk_json_write_object_begin(w);
		spdk_json_write_named_string(w, "status", "timeout");
		spdk_json_write_object_end(w);
		spdk_jsonrpc_end_result(request, w);
	}
	/* io stays until its IO ends (dnvtest_io_finish). */
	return SPDK_POLLER_BUSY;
}

/* Starts a sync IO: the request is answered with its result, or "timeout"
 * after timeout_ms (0 = none). */
static void
dnvtest_io_start_sync(struct dnvtest_io *io, struct dnvtest_bdev *h,
		      struct spdk_jsonrpc_request *request, uint64_t timeout_ms)
{
	io->request = request;
	TAILQ_INSERT_TAIL(&g_sync_ios, io, link);
	if (timeout_ms > 0) {
		io->timer = spdk_poller_register(dnvtest_io_timeout, io, timeout_ms * 1000);
		if (io->timer == NULL) {
			SPDK_WARNLOG("dnvtest: no timer; waiting for the IO without timeout\n");
		}
	}
	h->inflight++;
	io->h = h;
	/* A refused submit finishes io at once and answers the call. */
	dnvtest_io_submit(io);
}

struct rpc_dnvtest_io {
	char		*bdev;
	char		*op;
	uint64_t	offset_blocks;
	uint64_t	num_blocks;
	uint64_t	seed;
	bool		async;
	uint64_t	timeout_ms;
	uint64_t	lba_offset;
};

static const struct spdk_json_object_decoder rpc_dnvtest_io_decoders[] = {
	{"bdev", offsetof(struct rpc_dnvtest_io, bdev), spdk_json_decode_string},
	{"op", offsetof(struct rpc_dnvtest_io, op), spdk_json_decode_string},
	{"offset_blocks", offsetof(struct rpc_dnvtest_io, offset_blocks), spdk_json_decode_uint64},
	{"num_blocks", offsetof(struct rpc_dnvtest_io, num_blocks), spdk_json_decode_uint64},
	{"seed", offsetof(struct rpc_dnvtest_io, seed), spdk_json_decode_uint64, true},
	{"async", offsetof(struct rpc_dnvtest_io, async), spdk_json_decode_bool, true},
	{"timeout_ms", offsetof(struct rpc_dnvtest_io, timeout_ms), spdk_json_decode_uint64, true},
	{"lba_offset", offsetof(struct rpc_dnvtest_io, lba_offset), spdk_json_decode_uint64, true},
};

static void
rpc_dnvtest_io(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnvtest_io req = { .timeout_ms = DNVTEST_DEFAULT_TIMEOUT_MS };
	struct spdk_json_write_ctx *w;
	struct dnvtest_bdev *h;
	struct spdk_bdev *bdev;
	struct dnvtest_io *io;
	struct dnvtest_job *job = NULL;
	enum dnvtest_op op;
	uint64_t i;

	if (dnvtest_refuse_rpc(request)) {
		goto out;
	}
	if (params == NULL || spdk_json_decode_object(params, rpc_dnvtest_io_decoders,
			SPDK_COUNTOF(rpc_dnvtest_io_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "invalid parameters");
		goto out;
	}
	if (dnvtest_parse_op(req.op, &op) != 0) {
		spdk_jsonrpc_send_error_response_fmt(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						     "unknown op '%s' (read, write, write_zeroes, unmap)", req.op);
		goto out;
	}
	if (req.num_blocks == 0 || req.num_blocks > DNVTEST_MAX_IO_BLOCKS) {
		spdk_jsonrpc_send_error_response_fmt(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						     "num_blocks must be 1 to %u", DNVTEST_MAX_IO_BLOCKS);
		goto out;
	}
	if (op == DNVTEST_OP_WRITE && (req.seed == 0 || req.seed > DNVTEST_SEED_MAX)) {
		spdk_jsonrpc_send_error_response_fmt(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						     "a write needs a seed from 1 to %" PRIu64, DNVTEST_SEED_MAX);
		goto out;
	}
	if (!dnvtest_timeout_ok_rpc(request, req.timeout_ms)) {
		goto out;
	}
	if (req.lba_offset > req.offset_blocks) {
		spdk_jsonrpc_send_error_response_fmt(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						     "lba_offset %" PRIu64 " is larger than offset_blocks %" PRIu64,
						     req.lba_offset, req.offset_blocks);
		goto out;
	}

	h = dnvtest_bdev_get_rpc(request, req.bdev, op != DNVTEST_OP_READ);
	if (h == NULL) {
		goto out;
	}
	bdev = dnvtest_bdev_check_rpc(request, h, req.offset_blocks, req.num_blocks);
	if (bdev == NULL) {
		goto out;
	}
	if ((op == DNVTEST_OP_WRITE_ZEROES &&
	     !spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_WRITE_ZEROES)) ||
	    (op == DNVTEST_OP_UNMAP && !spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_UNMAP))) {
		spdk_jsonrpc_send_error_response_fmt(request, -ENOTSUP, "bdev %s does not support %s",
						     req.bdev, req.op);
		goto out;
	}

	io = calloc(1, sizeof(*io));
	if (io == NULL) {
		spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
		goto out;
	}
	io->op = op;
	io->lba = req.offset_blocks;
	io->num = req.num_blocks;
	io->pat_off = req.lba_offset;
	io->res.is_read = op == DNVTEST_OP_READ;
	if (op == DNVTEST_OP_READ || op == DNVTEST_OP_WRITE) {
		io->buf = dnvtest_buf_alloc(bdev, req.num_blocks);
		if (io->buf == NULL) {
			dnvtest_io_free(io);
			spdk_jsonrpc_send_error_response(request, -ENOMEM, "cannot allocate the IO buffer");
			goto out;
		}
	}
	if (op == DNVTEST_OP_WRITE) {
		for (i = 0; i < req.num_blocks; i++) {
			dnvtest_pattern_fill(io->buf + i * DNVTEST_BLOCK_SIZE,
					     req.offset_blocks + i - req.lba_offset, req.seed);
		}
	}

	if (req.async) {
		job = calloc(1, sizeof(*job));
		if (job == NULL) {
			dnvtest_io_free(io);
			spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
			goto out;
		}
		job->id = ++g_next_job_id;
		TAILQ_INSERT_TAIL(&g_jobs, job, link);
		io->job = job;
		h->inflight++;
		io->h = h;
		/* A refused submit finishes io at once. */
		dnvtest_io_submit(io);
	} else {
		dnvtest_io_start_sync(io, h, request, req.timeout_ms);
	}

	if (job != NULL) {
		w = spdk_jsonrpc_begin_result(request);
		spdk_json_write_object_begin(w);
		spdk_json_write_named_uint64(w, "id", job->id);
		spdk_json_write_object_end(w);
		spdk_jsonrpc_end_result(request, w);
	}
out:
	free(req.bdev);
	free(req.op);
}
SPDK_RPC_REGISTER("dnvtest_io", rpc_dnvtest_io, SPDK_RPC_RUNTIME)

struct rpc_dnvtest_id {
	uint64_t	id;
};

static const struct spdk_json_object_decoder rpc_dnvtest_id_decoders[] = {
	{"id", offsetof(struct rpc_dnvtest_id, id), spdk_json_decode_uint64},
};

static void
rpc_dnvtest_io_status(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnvtest_id req = {};
	struct spdk_json_write_ctx *w;
	struct dnvtest_job *job;

	if (params == NULL || spdk_json_decode_object(params, rpc_dnvtest_id_decoders,
			SPDK_COUNTOF(rpc_dnvtest_id_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "invalid parameters");
		return;
	}
	TAILQ_FOREACH(job, &g_jobs, link) {
		if (job->id == req.id) {
			break;
		}
	}
	if (job == NULL) {
		spdk_jsonrpc_send_error_response_fmt(request, -ENOENT, "no IO with id %" PRIu64
						     " (unknown, or its result was read)", req.id);
		return;
	}
	w = spdk_jsonrpc_begin_result(request);
	if (!job->done) {
		spdk_json_write_object_begin(w);
		spdk_json_write_named_bool(w, "done", false);
		spdk_json_write_object_end(w);
		spdk_jsonrpc_end_result(request, w);
		return;
	}
	dnvtest_write_result(w, &job->res, true);
	spdk_jsonrpc_end_result(request, w);
	TAILQ_REMOVE(&g_jobs, job, link);
	dnvtest_result_clear(&job->res);
	free(job);
}
SPDK_RPC_REGISTER("dnvtest_io_status", rpc_dnvtest_io_status, SPDK_RPC_RUNTIME)

struct rpc_dnvtest_bdev_name {
	char	*bdev;
};

static const struct spdk_json_object_decoder rpc_dnvtest_bdev_name_decoders[] = {
	{"bdev", offsetof(struct rpc_dnvtest_bdev_name, bdev), spdk_json_decode_string},
};

static void
rpc_dnvtest_close(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnvtest_bdev_name req = {};
	struct dnvtest_bdev *h;

	if (params == NULL || spdk_json_decode_object(params, rpc_dnvtest_bdev_name_decoders,
			SPDK_COUNTOF(rpc_dnvtest_bdev_name_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "invalid parameters");
		goto out;
	}
	h = dnvtest_bdev_find(req.bdev);
	if (h != NULL) {
		dnvtest_bdev_retire(h);
	}
	/* false: dnvtest had no descriptor of that bdev. */
	spdk_jsonrpc_send_bool_response(request, h != NULL);
out:
	free(req.bdev);
}
SPDK_RPC_REGISTER("dnvtest_close", rpc_dnvtest_close, SPDK_RPC_RUNTIME)

/* dnvtest_read_raw: the blocks as read, in base64, through the cached
 * descriptor (opened read-only if none), for checks of raw on-disk content
 * such as a leg's own superblock (finding t08-removed-copy-unchecked). */
struct rpc_dnvtest_read_raw {
	char		*bdev;
	uint64_t	offset_blocks;
	uint64_t	num_blocks;
	uint64_t	timeout_ms;
};

static const struct spdk_json_object_decoder rpc_dnvtest_read_raw_decoders[] = {
	{"bdev", offsetof(struct rpc_dnvtest_read_raw, bdev), spdk_json_decode_string},
	{"offset_blocks", offsetof(struct rpc_dnvtest_read_raw, offset_blocks), spdk_json_decode_uint64},
	{"num_blocks", offsetof(struct rpc_dnvtest_read_raw, num_blocks), spdk_json_decode_uint64},
	{"timeout_ms", offsetof(struct rpc_dnvtest_read_raw, timeout_ms), spdk_json_decode_uint64, true},
};

static void
rpc_dnvtest_read_raw(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnvtest_read_raw req = { .timeout_ms = DNVTEST_DEFAULT_TIMEOUT_MS };
	struct dnvtest_bdev *h;
	struct spdk_bdev *bdev;
	struct dnvtest_io *io;

	if (dnvtest_refuse_rpc(request)) {
		goto out;
	}
	if (params == NULL || spdk_json_decode_object(params, rpc_dnvtest_read_raw_decoders,
			SPDK_COUNTOF(rpc_dnvtest_read_raw_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "invalid parameters");
		goto out;
	}
	if (req.num_blocks == 0 || req.num_blocks > DNVTEST_MAX_RAW_BLOCKS) {
		spdk_jsonrpc_send_error_response_fmt(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						     "num_blocks must be 1 to %u", DNVTEST_MAX_RAW_BLOCKS);
		goto out;
	}
	if (!dnvtest_timeout_ok_rpc(request, req.timeout_ms)) {
		goto out;
	}
	h = dnvtest_bdev_get_rpc(request, req.bdev, false);
	if (h == NULL) {
		goto out;
	}
	bdev = dnvtest_bdev_check_rpc(request, h, req.offset_blocks, req.num_blocks);
	if (bdev == NULL) {
		goto out;
	}
	io = calloc(1, sizeof(*io));
	if (io == NULL) {
		spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
		goto out;
	}
	io->op = DNVTEST_OP_READ;
	io->lba = req.offset_blocks;
	io->num = req.num_blocks;
	io->res.is_read = true;
	io->res.raw = true;
	io->buf = dnvtest_buf_alloc(bdev, req.num_blocks);
	if (io->buf == NULL) {
		dnvtest_io_free(io);
		spdk_jsonrpc_send_error_response(request, -ENOMEM, "cannot allocate the IO buffer");
		goto out;
	}
	dnvtest_io_start_sync(io, h, request, req.timeout_ms);
out:
	free(req.bdev);
}
SPDK_RPC_REGISTER("dnvtest_read_raw", rpc_dnvtest_read_raw, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* Loads                                                               */
/* ------------------------------------------------------------------ */

struct dnvtest_load;

struct dnvtest_slot {
	struct dnvtest_load		*load;
	struct dnvtest_bdev		*h;
	bool				busy;
	enum dnvtest_op			op;
	uint64_t			lba;	/* absolute */
	uint32_t			num;
	uint64_t			seed;
	uint8_t				*buf;
	struct spdk_bdev_io_wait_entry	wait;
};

struct dnvtest_load {
	char				*name;
	char				*bdev_name;
	uint64_t			offset;
	uint64_t			num;
	uint32_t			qd;
	uint32_t			write_pct;	/* all write-class IOs */
	uint32_t			wz_pct;		/* Write Zeroes, out of write_pct */
	uint32_t			unmap_pct;	/* Unmaps, out of write_pct */
	uint32_t			io_blocks;
	uint64_t			seed_base;
	struct dnvtest_rules		rules;
	uint64_t			writes_issued;
	uint64_t			ios_issued;
	int				journal_fd;
	struct dnvtest_blk		*blks;
	struct dnvtest_slot		*slots;
	uint32_t			inflight;
	uint64_t			rng;
	struct spdk_poller		*poller;
	bool				stopping;
	bool				listed;		/* in g_loads (found by name) */
	bool				open_failed;
	int				open_errno;
	uint64_t			reopen_tick;	/* no reopen attempt before */
	uint64_t			backoff_tick;	/* no new IO before (after a failure) */

	uint64_t			writes;		/* write-class IOs ended */
	uint64_t			write_zeroes;	/* of which Write Zeroes */
	uint64_t			unmaps;		/* of which Unmaps */
	uint64_t			reads;
	uint64_t			write_failures;
	uint64_t			read_failures;
	uint64_t			submit_failures;
	uint64_t			journal_errors;
	uint64_t			violations;
	uint32_t			nsamples;
	struct dnvtest_sample		samples[DNVTEST_MAX_SAMPLES];

	struct spdk_jsonrpc_request	*stop_request;
	struct spdk_poller		*stop_timer;
	TAILQ_ENTRY(dnvtest_load)	link;
};

static TAILQ_HEAD(, dnvtest_load) g_loads = TAILQ_HEAD_INITIALIZER(g_loads);

static struct dnvtest_load *
dnvtest_load_find(const char *name)
{
	struct dnvtest_load *load;

	TAILQ_FOREACH(load, &g_loads, link) {
		if (strcmp(load->name, name) == 0) {
			return load;
		}
	}
	return NULL;
}

static uint64_t
dnvtest_us_to_ticks(uint64_t us)
{
	return spdk_get_ticks_hz() / 1000000 * us + spdk_get_ticks_hz() % 1000000 * us / 1000000;
}

static void
dnvtest_load_free(struct dnvtest_load *load)
{
	uint32_t i;

	assert(load->inflight == 0);
	if (load->listed) {
		TAILQ_REMOVE(&g_loads, load, link);
		load->listed = false;
	}
	spdk_poller_unregister(&load->poller);
	spdk_poller_unregister(&load->stop_timer);
	if (load->slots != NULL) {
		for (i = 0; i < load->qd; i++) {
			spdk_dma_free(load->slots[i].buf);
		}
		free(load->slots);
	}
	free(load->blks);
	if (load->journal_fd >= 0) {
		close(load->journal_fd);
	}
	free(load->name);
	free(load->bdev_name);
	free(load);
}

/* One event, one write(2) on the O_APPEND descriptor. A SIGKILL can cut
 * the last line short (the kernel may stop a write(2) at a page boundary),
 * never lose an earlier complete one; dnvtest_verify ignores an
 * unterminated last line (finding journal-partial-last-line). */
static void
dnvtest_load_journal(struct dnvtest_load *load, const char *buf, size_t len)
{
	int rc;

	if (load->journal_fd < 0) {
		return;
	}
	rc = dnvtest_journal_append(load->journal_fd, buf, len);
	if (rc != 0 && load->journal_errors++ == 0) {
		SPDK_ERRLOG("load %s: journal write failed: %s\n", load->name, spdk_strerror(-rc));
	}
}

static enum dnvtest_wkind
dnvtest_op_wkind(enum dnvtest_op op)
{
	switch (op) {
	case DNVTEST_OP_WRITE_ZEROES:
		return DNVTEST_WK_ZERO;
	case DNVTEST_OP_UNMAP:
		return DNVTEST_WK_UNMAP;
	default:
		return DNVTEST_WK_WRITE;
	}
}

/* "I", "W", "Z", "U" or "F" line of a slot's write-class IO; an "I" line of
 * a Write Zeroes or Unmap carries " z" or " u" (dnvtest.h "Journal"). */
static void
dnvtest_load_journal_io(struct dnvtest_load *load, char tag, const struct dnvtest_slot *slot)
{
	const char *suffix = "";
	char line[DNVTEST_LINE_MAX];
	int len;

	if (load->journal_fd < 0) {
		return;
	}
	if (tag == 'I' && slot->op == DNVTEST_OP_WRITE_ZEROES) {
		suffix = " z";
	} else if (tag == 'I' && slot->op == DNVTEST_OP_UNMAP) {
		suffix = " u";
	}
	len = snprintf(line, sizeof(line), "%c %" PRIu64 " %" PRIu32 " %" PRIu64 "%s\n", tag,
		       slot->lba, slot->num, slot->seed, suffix);
	dnvtest_load_journal(load, line, (size_t)len);
}

static void
dnvtest_load_violation(struct dnvtest_load *load, uint64_t lba, enum dnvtest_kind kind,
		       int64_t s, const struct dnvtest_blk *blk)
{
	struct dnvtest_sample *sample;

	load->violations++;
	if (load->violations <= DNVTEST_LOG_VIOLATIONS) {
		SPDK_ERRLOG("load %s: %s at lba %" PRIu64 ": read %" PRId64 ", acked %" PRIu64
			    ", last read %" PRId64 ", floor %" PRIu64 "\n", load->name,
			    g_dnvtest_kind_names[kind], lba, s, blk->acked, blk->last_read, blk->floor);
	}
	if (load->nsamples < DNVTEST_MAX_SAMPLES) {
		sample = &load->samples[load->nsamples++];
		dnvtest_sample_set(sample, lba, kind, s, blk, 0);
	}
}

/* Records the end of a slot's IO and frees the slot. Never frees the load. */
static void
dnvtest_load_complete(struct dnvtest_slot *slot, bool success)
{
	struct dnvtest_load *load = slot->load;
	uint64_t idx = slot->lba - load->offset;
	char rbuf[DNVTEST_MAX_LOAD_IO_BLOCKS * DNVTEST_LINE_MAX];
	enum dnvtest_wkind wk = dnvtest_op_wkind(slot->op);
	struct dnvtest_blk *blk;
	enum dnvtest_kind kind;
	size_t rlen = 0;
	uint64_t floor;
	uint32_t i;
	int64_t s;
	int n;

	if (slot->op != DNVTEST_OP_READ) {
		load->writes++;
		load->write_zeroes += slot->op == DNVTEST_OP_WRITE_ZEROES;
		load->unmaps += slot->op == DNVTEST_OP_UNMAP;
		if (success) {
			for (i = 0; i < slot->num; i++) {
				dnvtest_blk_ack(&load->blks[idx + i], slot->seed, wk);
			}
			/* A Write Zeroes journals "Z", an Unmap "U", in place of "W"
			 * (finding no-write-zeroes-unmap-coverage). */
			dnvtest_load_journal_io(load, wk == DNVTEST_WK_ZERO ? 'Z' :
						wk == DNVTEST_WK_UNMAP ? 'U' : 'W', slot);
		} else {
			/* The seed stays allowed (indeterminate) until the next ack:
			 * it is <= issued_max and > acked (for a Write Zeroes,
			 * zeros; for an Unmap, anything older: zero_max and
			 * unmap_max, set at issue). */
			load->write_failures++;
			dnvtest_load_journal_io(load, 'F', slot);
		}
	} else {
		load->reads++;
		if (success) {
			for (i = 0; i < slot->num; i++) {
				blk = &load->blks[idx + i];
				s = dnvtest_pattern_decode(slot->buf + (size_t)i * DNVTEST_BLOCK_SIZE, slot->lba + i);
				floor = blk->floor;
				kind = dnvtest_classify(s, blk, &load->rules, &floor);
				if (kind != DNVTEST_OK) {
					dnvtest_load_violation(load, slot->lba + i, kind, s, blk);
				}
				dnvtest_note_read(blk, s, floor);
				n = snprintf(rbuf + rlen, sizeof(rbuf) - rlen, "R %" PRIu64 " %" PRId64 "\n",
					     slot->lba + i, s);
				if (n > 0 && (size_t)n < sizeof(rbuf) - rlen) {
					rlen += (size_t)n;
				}
			}
			dnvtest_load_journal(load, rbuf, rlen);
		} else {
			load->read_failures++;
		}
	}

	for (i = 0; i < slot->num; i++) {
		load->blks[idx + i].flags &= (uint8_t)~DNVTEST_BLK_INFLIGHT;
	}
	dnvtest_bdev_put(slot->h);
	slot->h = NULL;
	slot->busy = false;
	assert(load->inflight > 0);
	load->inflight--;
	if (!success) {
		load->backoff_tick = spdk_get_ticks() + dnvtest_us_to_ticks(DNVTEST_LOAD_FAIL_BACKOFF_US);
	}
}

static void
dnvtest_load_write_stats(struct spdk_json_write_ctx *w, struct dnvtest_load *load, bool with_stuck)
{
	const char *state = !load->stopping ? "running" : (load->inflight > 0 ? "stopping" : "stopped");

	spdk_json_write_object_begin(w);
	spdk_json_write_named_string(w, "name", load->name);
	spdk_json_write_named_string(w, "bdev", load->bdev_name);
	spdk_json_write_named_string(w, "state", state);
	spdk_json_write_named_uint64(w, "ios", load->writes + load->reads);
	spdk_json_write_named_uint64(w, "writes", load->writes);
	spdk_json_write_named_uint64(w, "write_zeroes", load->write_zeroes);
	spdk_json_write_named_uint64(w, "unmaps", load->unmaps);
	spdk_json_write_named_uint64(w, "reads", load->reads);
	spdk_json_write_named_uint64(w, "write_failures", load->write_failures);
	spdk_json_write_named_uint64(w, "read_failures", load->read_failures);
	spdk_json_write_named_uint64(w, "submit_failures", load->submit_failures);
	spdk_json_write_named_uint32(w, "inflight", load->inflight);
	spdk_json_write_named_uint64(w, "last_seed", load->seed_base + load->writes_issued);
	spdk_json_write_named_uint64(w, "violations", load->violations);
	dnvtest_write_samples(w, "violation_samples", load->samples, load->nsamples);
	spdk_json_write_named_uint64(w, "journal_errors", load->journal_errors);
	if (load->open_failed) {
		spdk_json_write_named_int32(w, "open_errno", load->open_errno);
	}
	if (with_stuck) {
		spdk_json_write_named_bool(w, "stuck", load->inflight > 0);
	}
	spdk_json_write_object_end(w);
}

static void
dnvtest_load_respond_stop(struct dnvtest_load *load)
{
	struct spdk_json_write_ctx *w;

	w = spdk_jsonrpc_begin_result(load->stop_request);
	dnvtest_load_write_stats(w, load, true);
	spdk_jsonrpc_end_result(load->stop_request, w);
	load->stop_request = NULL;
}

/* A stopping load has no IO left: answer a waiting stop, then free it. */
static void
dnvtest_load_stopped(struct dnvtest_load *load)
{
	assert(load->stopping && load->inflight == 0);
	if (load->stop_request != NULL) {
		dnvtest_load_respond_stop(load);
	}
	SPDK_NOTICELOG("load %s stopped: %" PRIu64 " IOs, %" PRIu64 " violations\n", load->name,
		       load->writes + load->reads, load->violations);
	dnvtest_load_free(load);
}

static void dnvtest_load_io_done(struct spdk_bdev_io *bdev_io, bool success, void *arg);

/* Submits a slot's IO; also the -ENOMEM retry callback. */
static void
dnvtest_load_submit(void *arg)
{
	struct dnvtest_slot *slot = arg;
	struct dnvtest_load *load = slot->load;
	int rc;

	rc = dnvtest_submit(slot->h, slot->op, slot->buf, slot->lba, slot->num, dnvtest_load_io_done,
			    slot);
	if (rc == -ENOMEM) {
		rc = dnvtest_queue_retry(slot->h, &slot->wait, dnvtest_load_submit, slot);
	}
	if (rc != 0) {
		if (load->submit_failures++ == 0) {
			SPDK_ERRLOG("load %s: submit failed: %s\n", load->name, spdk_strerror(-rc));
		}
		dnvtest_load_complete(slot, false);
		/* From an -ENOMEM retry, the load may be stopping. */
		if (load->stopping && load->inflight == 0) {
			dnvtest_load_stopped(load);
		}
	}
}

/* Starts one IO if a slot, the descriptor and a free block range allow it. */
static bool
dnvtest_load_issue(struct dnvtest_load *load, uint64_t now)
{
	struct dnvtest_slot *slot = NULL;
	enum dnvtest_op op = DNVTEST_OP_READ;
	struct dnvtest_bdev *h;
	struct spdk_bdev *bdev;
	uint64_t start = 0, span, i;
	uint32_t n, s, attempt, pick;
	bool found = false;
	int rc;

	if (now < load->backoff_tick) {
		return false;
	}
	for (s = 0; s < load->qd; s++) {
		if (!load->slots[s].busy) {
			slot = &load->slots[s];
			break;
		}
	}
	if (slot == NULL) {
		return false;
	}

	if (load->open_failed && now < load->reopen_tick) {
		return false;
	}
	rc = dnvtest_bdev_get(load->bdev_name, load->write_pct > 0, &h);
	if (rc == 0) {
		/* A bdev registered again under the same name may differ. */
		bdev = spdk_bdev_desc_get_bdev(h->desc);
		if (spdk_bdev_get_block_size(bdev) != DNVTEST_BLOCK_SIZE ||
		    spdk_bdev_get_num_blocks(bdev) < load->offset + load->num) {
			rc = -ERANGE;
		}
	}
	if (rc != 0) {
		if (!load->open_failed) {
			SPDK_WARNLOG("load %s: cannot use bdev %s: %s; trying again every second\n",
				     load->name, load->bdev_name, spdk_strerror(-rc));
		}
		load->open_failed = true;
		load->open_errno = -rc;
		load->reopen_tick = now + dnvtest_us_to_ticks(DNVTEST_REOPEN_RETRY_US);
		return false;
	}
	if (load->open_failed) {
		SPDK_NOTICELOG("load %s: bdev %s is back\n", load->name, load->bdev_name);
		load->open_failed = false;
	}

	if (load->write_pct > 0) {
		/* Write Zeroes and Unmaps come out of the write share. */
		pick = (uint32_t)(dnvtest_splitmix64(&load->rng) % 100);
		if (pick < load->wz_pct) {
			op = DNVTEST_OP_WRITE_ZEROES;
		} else if (pick < load->wz_pct + load->unmap_pct) {
			op = DNVTEST_OP_UNMAP;
		} else if (pick < load->write_pct) {
			op = DNVTEST_OP_WRITE;
		}
	}
	if (op != DNVTEST_OP_READ && load->seed_base + load->writes_issued >= DNVTEST_SEED_MAX) {
		op = DNVTEST_OP_READ;	/* seeds used up */
	}

	/* A random range none of whose blocks has IO in flight. */
	n = (uint32_t)spdk_min((uint64_t)load->io_blocks, load->num);
	span = load->num - n + 1;
	for (attempt = 0; attempt < DNVTEST_LOAD_PICK_TRIES && !found; attempt++) {
		start = dnvtest_splitmix64(&load->rng) % span;
		found = true;
		for (i = 0; i < n; i++) {
			if (load->blks[start + i].flags & DNVTEST_BLK_INFLIGHT) {
				found = false;
				break;
			}
		}
	}
	if (!found) {
		return false;
	}

	for (i = 0; i < n; i++) {
		load->blks[start + i].flags |= DNVTEST_BLK_INFLIGHT;
	}
	slot->busy = true;
	slot->op = op;
	slot->lba = load->offset + start;
	slot->num = n;
	slot->seed = 0;
	slot->h = h;
	h->inflight++;
	load->inflight++;
	load->ios_issued++;

	if (op != DNVTEST_OP_READ) {
		slot->seed = load->seed_base + ++load->writes_issued;
		for (i = 0; i < n; i++) {
			dnvtest_blk_issue(&load->blks[start + i], slot->seed, dnvtest_op_wkind(op));
			if (op == DNVTEST_OP_WRITE) {
				dnvtest_pattern_fill(slot->buf + i * DNVTEST_BLOCK_SIZE, slot->lba + i,
						     slot->seed);
			}
		}
		/* Before the IO can reach the bdev. */
		dnvtest_load_journal_io(load, 'I', slot);
	}
	dnvtest_load_submit(slot);
	return true;
}

static void
dnvtest_load_fill(struct dnvtest_load *load)
{
	uint64_t now;

	if (load->stopping) {
		return;
	}
	now = spdk_get_ticks();
	while (load->inflight < load->qd && dnvtest_load_issue(load, now)) {
	}
}

static void
dnvtest_load_io_done(struct spdk_bdev_io *bdev_io, bool success, void *arg)
{
	struct dnvtest_slot *slot = arg;
	struct dnvtest_load *load = slot->load;

	spdk_bdev_free_io(bdev_io);
	dnvtest_load_complete(slot, success);
	if (load->stopping) {
		if (load->inflight == 0) {
			dnvtest_load_stopped(load);
		}
	} else if (success) {
		/* After a failure the poller tops up, after the backoff. */
		dnvtest_load_fill(load);
	}
}

static int
dnvtest_load_poll(void *arg)
{
	struct dnvtest_load *load = arg;
	uint64_t before = load->ios_issued;

	dnvtest_load_fill(load);
	return load->ios_issued != before ? SPDK_POLLER_BUSY : SPDK_POLLER_IDLE;
}

static int
dnvtest_load_stop_timeout(void *arg)
{
	struct dnvtest_load *load = arg;

	spdk_poller_unregister(&load->stop_timer);
	SPDK_WARNLOG("load %s: %" PRIu32 " IOs still in flight at the stop timeout\n", load->name,
		     load->inflight);
	if (load->stop_request != NULL) {
		dnvtest_load_respond_stop(load);
	}
	/* The load lives on until its IO ends, out of the list so that its
	 * name can be used again. */
	if (load->listed) {
		TAILQ_REMOVE(&g_loads, load, link);
		load->listed = false;
	}
	return SPDK_POLLER_BUSY;
}

struct rpc_dnvtest_load_start {
	char		*name;
	char		*bdev;
	uint64_t	offset_blocks;
	uint64_t	num_blocks;
	uint32_t	qd;
	uint32_t	write_pct;
	uint64_t	seed_base;
	char		*journal;
	uint32_t	io_blocks;
	uint32_t	wz_pct;
	uint32_t	unmap_pct;
	bool		assume_zero;
	bool		append;
};

static const struct spdk_json_object_decoder rpc_dnvtest_load_start_decoders[] = {
	{"name", offsetof(struct rpc_dnvtest_load_start, name), spdk_json_decode_string},
	{"bdev", offsetof(struct rpc_dnvtest_load_start, bdev), spdk_json_decode_string},
	{"offset_blocks", offsetof(struct rpc_dnvtest_load_start, offset_blocks), spdk_json_decode_uint64},
	{"num_blocks", offsetof(struct rpc_dnvtest_load_start, num_blocks), spdk_json_decode_uint64},
	{"qd", offsetof(struct rpc_dnvtest_load_start, qd), spdk_json_decode_uint32},
	{"write_pct", offsetof(struct rpc_dnvtest_load_start, write_pct), spdk_json_decode_uint32},
	{"seed_base", offsetof(struct rpc_dnvtest_load_start, seed_base), spdk_json_decode_uint64},
	{"journal", offsetof(struct rpc_dnvtest_load_start, journal), spdk_json_decode_string, true},
	{"io_blocks", offsetof(struct rpc_dnvtest_load_start, io_blocks), spdk_json_decode_uint32, true},
	{"wz_pct", offsetof(struct rpc_dnvtest_load_start, wz_pct), spdk_json_decode_uint32, true},
	{"unmap_pct", offsetof(struct rpc_dnvtest_load_start, unmap_pct), spdk_json_decode_uint32, true},
	{"assume_zero", offsetof(struct rpc_dnvtest_load_start, assume_zero), spdk_json_decode_bool, true},
	{"append", offsetof(struct rpc_dnvtest_load_start, append), spdk_json_decode_bool, true},
};

static void
rpc_dnvtest_load_start(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnvtest_load_start req = { .io_blocks = 1 };
	struct dnvtest_load *load = NULL;
	struct dnvtest_bdev *h;
	struct spdk_bdev *bdev;
	char line[DNVTEST_LINE_MAX];
	uint64_t b;
	uint32_t i;
	int rc, len;

	if (dnvtest_refuse_rpc(request)) {
		goto out;
	}
	if (params == NULL || spdk_json_decode_object(params, rpc_dnvtest_load_start_decoders,
			SPDK_COUNTOF(rpc_dnvtest_load_start_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "invalid parameters");
		goto out;
	}
	if (req.name[0] == '\0' || req.qd == 0 || req.qd > DNVTEST_MAX_LOAD_QD || req.write_pct > 100 ||
	    req.io_blocks == 0 || req.io_blocks > DNVTEST_MAX_LOAD_IO_BLOCKS || req.num_blocks == 0 ||
	    req.num_blocks > DNVTEST_MAX_RANGE_BLOCKS ||
	    (req.write_pct > 0 && req.seed_base >= DNVTEST_SEED_MAX)) {
		spdk_jsonrpc_send_error_response_fmt(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						     "need a name, qd 1..%u, write_pct 0..100, io_blocks 1..%u, "
						     "num_blocks 1..%llu, seed_base < %" PRIu64,
						     DNVTEST_MAX_LOAD_QD, DNVTEST_MAX_LOAD_IO_BLOCKS,
						     DNVTEST_MAX_RANGE_BLOCKS, DNVTEST_SEED_MAX);
		goto out;
	}
	if (req.wz_pct > req.write_pct || req.unmap_pct > req.write_pct - req.wz_pct) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "wz_pct + unmap_pct must be at most write_pct");
		goto out;
	}
	if (dnvtest_load_find(req.name) != NULL) {
		spdk_jsonrpc_send_error_response_fmt(request, -EEXIST, "load %s is running", req.name);
		goto out;
	}
	h = dnvtest_bdev_get_rpc(request, req.bdev, req.write_pct > 0);
	if (h == NULL) {
		goto out;
	}
	bdev = dnvtest_bdev_check_rpc(request, h, req.offset_blocks, req.num_blocks);
	if (bdev == NULL) {
		goto out;
	}
	if (req.wz_pct > 0 && !spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_WRITE_ZEROES)) {
		spdk_jsonrpc_send_error_response_fmt(request, -ENOTSUP, "bdev %s does not support "
						     "write_zeroes", req.bdev);
		goto out;
	}
	if (req.unmap_pct > 0 && !spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_UNMAP)) {
		spdk_jsonrpc_send_error_response_fmt(request, -ENOTSUP, "bdev %s does not support unmap",
						     req.bdev);
		goto out;
	}

	load = calloc(1, sizeof(*load));
	if (load == NULL) {
		spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
		goto out;
	}
	load->journal_fd = -1;
	load->offset = req.offset_blocks;
	load->num = req.num_blocks;
	load->qd = req.qd;
	load->write_pct = req.write_pct;
	load->wz_pct = req.wz_pct;
	load->unmap_pct = req.unmap_pct;
	load->io_blocks = req.io_blocks;
	load->seed_base = req.seed_base;
	/* Live: the load's seeds are > seed_base, older content has smaller
	 * seeds, and every seed issued after an ack failed (no IO in flight on
	 * a block it reads). */
	load->rules.min_seed = req.seed_base;
	load->rules.init_max = req.seed_base;
	load->rng = req.seed_base ^ 0x6A09E667F3BCC909ULL;
	load->name = strdup(req.name);
	load->bdev_name = strdup(req.bdev);
	load->blks = calloc(req.num_blocks, sizeof(*load->blks));
	load->slots = calloc(req.qd, sizeof(*load->slots));
	if (load->name == NULL || load->bdev_name == NULL || load->blks == NULL || load->slots == NULL) {
		spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
		goto fail;
	}
	for (i = 0; i < req.qd; i++) {
		load->slots[i].load = load;
		load->slots[i].buf = dnvtest_buf_alloc(bdev, req.io_blocks);
		if (load->slots[i].buf == NULL) {
			spdk_jsonrpc_send_error_response(request, -ENOMEM, "cannot allocate IO buffers");
			goto fail;
		}
	}
	if (req.journal != NULL) {
		/* Truncated unless "append": lines of an earlier run would mix
		 * into this one's (finding journal-appended-across-runs). */
		load->journal_fd = open(req.journal, O_WRONLY | O_CREAT | O_APPEND | O_CLOEXEC |
					(req.append ? 0 : O_TRUNC), 0644);
		if (load->journal_fd < 0) {
			rc = -errno;
			spdk_jsonrpc_send_error_response_fmt(request, rc, "cannot open journal %s: %s",
							     req.journal, spdk_strerror(-rc));
			goto fail;
		}
	}
	if (req.assume_zero) {
		/* Every block holds zeros, version 0; garbage or a seed never
		 * issued there is a violation (finding
		 * verify-unknown-acked-hides-garbage). The "A" line tells
		 * dnvtest_verify. */
		for (b = 0; b < load->num; b++) {
			dnvtest_blk_assume_zero(&load->blks[b]);
		}
		len = snprintf(line, sizeof(line), "A %" PRIu64 " %" PRIu64 "\n", load->offset, load->num);
		dnvtest_load_journal(load, line, (size_t)len);
	}
	load->poller = spdk_poller_register(dnvtest_load_poll, load, DNVTEST_LOAD_POLL_US);
	if (load->poller == NULL) {
		spdk_jsonrpc_send_error_response(request, -ENOMEM, "cannot register the load poller");
		goto fail;
	}
	TAILQ_INSERT_TAIL(&g_loads, load, link);
	load->listed = true;
	SPDK_NOTICELOG("load %s on %s: blocks %" PRIu64 "+%" PRIu64 ", qd %" PRIu32 ", %" PRIu32
		       "%% writes (%" PRIu32 "%% write zeroes, %" PRIu32 "%% unmaps) of %" PRIu32
		       " blocks, seeds from %" PRIu64 "%s%s%s%s\n", load->name,
		       load->bdev_name, load->offset, load->num, load->qd, load->write_pct,
		       load->wz_pct, load->unmap_pct, load->io_blocks, load->seed_base + 1,
		       req.assume_zero ? ", zeroed range" : "", req.journal ? ", journal " : "",
		       req.journal ? req.journal : "", req.journal && req.append ? " (appended)" : "");
	spdk_jsonrpc_send_bool_response(request, true);
	dnvtest_load_fill(load);
	goto out;

fail:
	dnvtest_load_free(load);
out:
	free(req.name);
	free(req.bdev);
	free(req.journal);
}
SPDK_RPC_REGISTER("dnvtest_load_start", rpc_dnvtest_load_start, SPDK_RPC_RUNTIME)

struct rpc_dnvtest_load_name {
	char		*name;
	uint64_t	timeout_ms;
};

static const struct spdk_json_object_decoder rpc_dnvtest_load_status_decoders[] = {
	{"name", offsetof(struct rpc_dnvtest_load_name, name), spdk_json_decode_string},
};

static const struct spdk_json_object_decoder rpc_dnvtest_load_stop_decoders[] = {
	{"name", offsetof(struct rpc_dnvtest_load_name, name), spdk_json_decode_string},
	{"timeout_ms", offsetof(struct rpc_dnvtest_load_name, timeout_ms), spdk_json_decode_uint64, true},
};

static void
rpc_dnvtest_load_status(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnvtest_load_name req = {};
	struct spdk_json_write_ctx *w;
	struct dnvtest_load *load;

	if (params == NULL || spdk_json_decode_object(params, rpc_dnvtest_load_status_decoders,
			SPDK_COUNTOF(rpc_dnvtest_load_status_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "invalid parameters");
		goto out;
	}
	load = dnvtest_load_find(req.name);
	if (load == NULL) {
		spdk_jsonrpc_send_error_response_fmt(request, -ENOENT, "no load %s", req.name);
		goto out;
	}
	w = spdk_jsonrpc_begin_result(request);
	dnvtest_load_write_stats(w, load, false);
	spdk_jsonrpc_end_result(request, w);
out:
	free(req.name);
}
SPDK_RPC_REGISTER("dnvtest_load_status", rpc_dnvtest_load_status, SPDK_RPC_RUNTIME)

static void
rpc_dnvtest_load_stop(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnvtest_load_name req = { .timeout_ms = DNVTEST_DEFAULT_TIMEOUT_MS };
	struct dnvtest_load *load;

	if (params == NULL || spdk_json_decode_object(params, rpc_dnvtest_load_stop_decoders,
			SPDK_COUNTOF(rpc_dnvtest_load_stop_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "invalid parameters");
		goto out;
	}
	if (!dnvtest_timeout_ok_rpc(request, req.timeout_ms)) {
		goto out;
	}
	load = dnvtest_load_find(req.name);
	if (load == NULL) {
		spdk_jsonrpc_send_error_response_fmt(request, -ENOENT, "no load %s", req.name);
		goto out;
	}
	if (load->stop_request != NULL) {
		spdk_jsonrpc_send_error_response_fmt(request, -EBUSY, "a stop of load %s is waiting",
						     req.name);
		goto out;
	}
	load->stopping = true;
	spdk_poller_unregister(&load->poller);
	load->stop_request = request;
	if (load->inflight == 0) {
		dnvtest_load_stopped(load);
		goto out;
	}
	if (req.timeout_ms > 0) {
		load->stop_timer = spdk_poller_register(dnvtest_load_stop_timeout, load,
							req.timeout_ms * 1000);
		if (load->stop_timer == NULL) {
			SPDK_WARNLOG("load %s: no stop timer; waiting for its IO without timeout\n",
				     load->name);
		}
	}
out:
	free(req.name);
}
SPDK_RPC_REGISTER("dnvtest_load_stop", rpc_dnvtest_load_stop, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* dnvtest_verify                                                      */
/* ------------------------------------------------------------------ */

struct dnvtest_verify {
	struct spdk_jsonrpc_request	*request;	/* until answered */
	struct spdk_poller		*timer;
	char				*bdev_name;
	uint64_t			offset;
	uint64_t			num;
	uint64_t			pos;		/* next block to read, from offset */
	uint64_t			chunk;		/* blocks of the read in flight */
	struct dnvtest_blk		*blks;		/* replayed journal */
	uint8_t				*buf;
	struct dnvtest_bdev		*h;		/* while a read is in flight */
	struct spdk_bdev_io_wait_entry	wait;
	int				err;		/* > 0: stopped early */

	struct dnvtest_seedset		failed;		/* seeds of "F" lines */
	uint64_t			seed_min;	/* smallest seed in the journal; 0 = none */
	bool				record;		/* append "V" lines (dnvtest.h) */
	int				record_fd;	/* if record */
	char				*record_buf;	/* one chunk's "V" lines */

	uint64_t			kinds[DNVTEST_KIND_COUNT];
	uint64_t			checked;
	uint64_t			read_failures;
	uint64_t			unreadable;
	uint64_t			journal_lines;
	uint64_t			journal_bad_lines;
	uint64_t			journal_torn_lines;
	bool				journal_partial_tail;
	uint64_t			journal_violations;	/* "R" lines that were violations */
	uint64_t			journal_errors;		/* "V" lines not written */
	uint64_t			recorded;		/* "V" lines written */
	uint32_t			nsamples;
	uint32_t			njsamples;
	struct dnvtest_sample		samples[DNVTEST_MAX_SAMPLES];
	struct dnvtest_sample		jsamples[DNVTEST_MAX_SAMPLES];
	TAILQ_ENTRY(dnvtest_verify)	link;		/* g_verifies while request is set */
};

/* Verifies not answered yet (for dnvtest_shutdown()). */
static TAILQ_HEAD(, dnvtest_verify) g_verifies = TAILQ_HEAD_INITIALIZER(g_verifies);

static void
dnvtest_verify_free(struct dnvtest_verify *v)
{
	assert(v->h == NULL);
	spdk_poller_unregister(&v->timer);
	if (v->record) {
		close(v->record_fd);
	}
	free(v->record_buf);
	dnvtest_seedset_clear(&v->failed);
	spdk_dma_free(v->buf);
	free(v->blks);
	free(v->bdev_name);
	free(v);
}

/* Rules of a verify (dnvtest.h "Checking"): all_fixed for its own reads and
 * "V" lines (no writer ran), not for the load's "R" lines. */
static void
dnvtest_verify_rules(const struct dnvtest_verify *v, bool all_fixed, struct dnvtest_rules *r)
{
	r->min_seed = 0;
	/* Content from before the journal has seeds below the journal's. */
	r->init_max = v->seed_min > 0 ? v->seed_min - 1 : UINT64_MAX;
	r->failed = &v->failed;
	r->all_fixed = all_fixed;
}

/* Skips blanks; true at the end of the line. */
static bool
dnvtest_line_end(const char *p)
{
	while (*p == ' ' || *p == '\t' || *p == '\r' || *p == '\n') {
		p++;
	}
	return *p == '\0';
}

static int
dnvtest_parse_u64(const char **p, uint64_t *out)
{
	const char *s = *p;
	char *end;

	while (*s == ' ' || *s == '\t') {
		s++;
	}
	if (*s < '0' || *s > '9') {
		return -EINVAL;
	}
	errno = 0;
	*out = strtoull(s, &end, 10);
	if (errno != 0 || end == s) {
		return -EINVAL;
	}
	*p = end;
	return 0;
}

static int
dnvtest_parse_i64(const char **p, int64_t *out)
{
	const char *s = *p;
	char *end;

	while (*s == ' ' || *s == '\t') {
		s++;
	}
	if ((*s < '0' || *s > '9') && *s != '-') {
		return -EINVAL;
	}
	errno = 0;
	*out = strtoll(s, &end, 10);
	if (errno != 0 || end == s) {
		return -EINVAL;
	}
	*p = end;
	return 0;
}

/* After the seed of an "I" line: nothing, or " z" (Write Zeroes) or " u"
 * (Unmap). */
static int
dnvtest_parse_wkind(const char *p, enum dnvtest_wkind *wk)
{
	*wk = DNVTEST_WK_WRITE;
	if (dnvtest_line_end(p)) {
		return 0;
	}
	if (*p != ' ' && *p != '\t') {
		return -EINVAL;
	}
	while (*p == ' ' || *p == '\t') {
		p++;
	}
	if (*p == 'z') {
		*wk = DNVTEST_WK_ZERO;
	} else if (*p == 'u') {
		*wk = DNVTEST_WK_UNMAP;
	} else {
		return -EINVAL;
	}
	return dnvtest_line_end(p + 1) ? 0 : -EINVAL;
}

/* A journaled read ("R" of the load, "V" of a recording verify) of block
 * lba, replayed against the state so far (finding
 * crash-test-drops-p1-live-violations: an "R" line is checked like the
 * load's live checker did, so a violation it saw is found even when the
 * load's process died). */
static void
dnvtest_verify_replay_read(struct dnvtest_verify *v, char tag, uint64_t lba, int64_t s)
{
	struct dnvtest_sample *sample;
	struct dnvtest_rules r;
	struct dnvtest_blk *blk;
	enum dnvtest_kind kind;
	uint64_t floor;

	if (lba < v->offset || lba - v->offset >= v->num) {
		return;
	}
	blk = &v->blks[lba - v->offset];
	floor = blk->floor;
	dnvtest_verify_rules(v, tag == 'V', &r);
	kind = dnvtest_classify(s, blk, &r, &floor);
	/* A "V" line's violation was reported by the verify that read it. */
	if (kind != DNVTEST_OK && tag == 'R') {
		if (v->journal_violations++ < DNVTEST_LOG_VIOLATIONS) {
			SPDK_ERRLOG("journal line %" PRIu64 ": %s at lba %" PRIu64 ": read %" PRId64
				    ", acked %" PRIu64 ", last read %" PRId64 ", floor %" PRIu64 "\n",
				    v->journal_lines, g_dnvtest_kind_names[kind], lba, s, blk->acked,
				    blk->last_read, blk->floor);
		}
		if (v->njsamples < DNVTEST_MAX_SAMPLES) {
			sample = &v->jsamples[v->njsamples++];
			dnvtest_sample_set(sample, lba, kind, s, blk, v->journal_lines);
		}
	}
	dnvtest_note_read(blk, s, floor);
}

/* Returns 0, -EINVAL (bad line, ignored) or -ENOMEM (replay fails). */
static int
dnvtest_verify_replay_line(struct dnvtest_verify *v, const char *line)
{
	const char *p = line + 1;
	enum dnvtest_wkind wk = DNVTEST_WK_WRITE;
	struct dnvtest_blk *blk;
	uint64_t lba, count, seed, lo, hi, b;
	int64_t rseed;

	switch (line[0]) {
	case 'I':
	case 'W':
	case 'Z':
	case 'U':
	case 'F':
		if (dnvtest_parse_u64(&p, &lba) != 0 || dnvtest_parse_u64(&p, &count) != 0 ||
		    dnvtest_parse_u64(&p, &seed) != 0) {
			return -EINVAL;
		}
		if (line[0] == 'I' ? dnvtest_parse_wkind(p, &wk) != 0 : !dnvtest_line_end(p)) {
			return -EINVAL;
		}
		if (count == 0 || count > UINT64_MAX - lba || seed == 0 || seed > DNVTEST_SEED_MAX) {
			return -EINVAL;
		}
		if (v->seed_min == 0 || seed < v->seed_min) {
			v->seed_min = seed;
		}
		if (line[0] == 'F') {
			/* Seeds are unique per IO: the set names failed writes.
			 * Their blocks keep what "I" recorded (indeterminate,
			 * DESIGN_ISSUES 8). */
			return dnvtest_seedset_add(&v->failed, seed);
		}
		lo = spdk_max(lba, v->offset);
		hi = spdk_min(lba + count, v->offset + v->num);
		for (b = lo; b < hi; b++) {
			blk = &v->blks[b - v->offset];
			switch (line[0]) {
			case 'I':
				dnvtest_blk_issue(blk, seed, wk);
				break;
			case 'W':
				dnvtest_blk_ack(blk, seed, DNVTEST_WK_WRITE);	/* the last W */
				break;
			case 'Z':
				dnvtest_blk_ack(blk, seed, DNVTEST_WK_ZERO);
				break;
			default:
				dnvtest_blk_ack(blk, seed, DNVTEST_WK_UNMAP);
				break;
			}
		}
		return 0;
	case 'A':
		if (dnvtest_parse_u64(&p, &lba) != 0 || dnvtest_parse_u64(&p, &count) != 0 ||
		    !dnvtest_line_end(p) || count == 0 || count > UINT64_MAX - lba) {
			return -EINVAL;
		}
		lo = spdk_max(lba, v->offset);
		hi = spdk_min(lba + count, v->offset + v->num);
		for (b = lo; b < hi; b++) {
			dnvtest_blk_assume_zero(&v->blks[b - v->offset]);
		}
		return 0;
	case 'R':
	case 'V':
		if (dnvtest_parse_u64(&p, &lba) != 0 || dnvtest_parse_i64(&p, &rseed) != 0 ||
		    !dnvtest_line_end(p) || rseed < -1) {
			return -EINVAL;
		}
		dnvtest_verify_replay_read(v, line[0], lba, rseed);
		return 0;
	default:
		return -EINVAL;
	}
}

static int
dnvtest_verify_replay(struct dnvtest_verify *v, const char *path)
{
	char *line = NULL;
	size_t cap = 0;
	ssize_t n;
	FILE *f;
	int rc = 0;

	f = fopen(path, "re");
	if (f == NULL) {
		return -errno;
	}
	while ((n = getline(&line, &cap, f)) > 0) {
		if (line[n - 1] != '\n') {
			/* getline returns an unterminated line only at the end: a
			 * SIGKILL cut its write(2) short. Even if it looks whole,
			 * its last number may be cut, so it is never parsed
			 * (finding journal-partial-last-line). Each event is
			 * journaled before or after its IO, so dropping it is safe
			 * (a cut "W" counts as not acknowledged). */
			v->journal_partial_tail = true;
			SPDK_NOTICELOG("journal %s ends with an unterminated line: ignored\n", path);
			break;
		}
		if (n >= 2 && line[n - 2] == DNVTEST_TORN_MARK) {
			/* Such a cut line, closed by a recording verify. */
			v->journal_torn_lines++;
			continue;
		}
		v->journal_lines++;
		rc = dnvtest_verify_replay_line(v, line);
		if (rc == -ENOMEM) {
			break;
		}
		if (rc != 0) {
			rc = 0;
			if (v->journal_bad_lines++ < 5) {
				SPDK_WARNLOG("journal %s line %" PRIu64 " ignored: %s", path, v->journal_lines,
					     line);
			}
		}
	}
	if (rc == 0 && ferror(f)) {
		rc = -EIO;
	}
	free(line);
	fclose(f);
	return rc;
}

static void
dnvtest_verify_respond(struct dnvtest_verify *v, const char *status)
{
	struct spdk_json_write_ctx *w;

	w = spdk_jsonrpc_begin_result(v->request);
	spdk_json_write_object_begin(w);
	spdk_json_write_named_string(w, "status", status);
	spdk_json_write_named_uint64(w, "checked", v->checked);
	spdk_json_write_named_uint64(w, "ok", v->kinds[DNVTEST_OK]);
	spdk_json_write_named_uint64(w, "lost", v->kinds[DNVTEST_LOST]);
	spdk_json_write_named_uint64(w, "back_in_time", v->kinds[DNVTEST_BACK_IN_TIME]);
	spdk_json_write_named_uint64(w, "garbage", v->kinds[DNVTEST_GARBAGE]);
	spdk_json_write_named_uint64(w, "unexpected", v->kinds[DNVTEST_UNEXPECTED]);
	spdk_json_write_named_uint64(w, "read_failures", v->read_failures);
	spdk_json_write_named_uint64(w, "unreadable", v->unreadable);
	spdk_json_write_named_uint64(w, "journal_lines", v->journal_lines);
	spdk_json_write_named_uint64(w, "journal_bad_lines", v->journal_bad_lines);
	spdk_json_write_named_bool(w, "journal_partial_tail", v->journal_partial_tail);
	spdk_json_write_named_uint64(w, "journal_torn_lines", v->journal_torn_lines);
	spdk_json_write_named_uint64(w, "failed_seeds", v->failed.n);
	spdk_json_write_named_uint64(w, "journal_violations", v->journal_violations);
	dnvtest_write_samples(w, "journal_violation_samples", v->jsamples, v->njsamples);
	spdk_json_write_named_uint64(w, "recorded", v->recorded);
	spdk_json_write_named_uint64(w, "journal_errors", v->journal_errors);
	if (v->err != 0) {
		spdk_json_write_named_int32(w, "errno", v->err);
	}
	dnvtest_write_samples(w, "samples", v->samples, v->nsamples);
	spdk_json_write_object_end(w);
	spdk_jsonrpc_end_result(v->request, w);
	TAILQ_REMOVE(&g_verifies, v, link);
	v->request = NULL;
}

static void
dnvtest_verify_finish(struct dnvtest_verify *v)
{
	if (v->request != NULL) {
		if (v->err != 0) {
			v->unreadable += v->num - v->pos;
		}
		dnvtest_verify_respond(v, v->err != 0 ? "failed" : "success");
	}
	dnvtest_verify_free(v);
}

/* After the replay, for "record": opens the journal for "V" lines. Returns
 * 0 or -errno. */
static int
dnvtest_verify_open_record(struct dnvtest_verify *v, const char *path)
{
	static const char torn[2] = { DNVTEST_TORN_MARK, '\n' };

	assert(!v->record);
	if (v->record_buf == NULL) {
		v->record_buf = malloc((size_t)DNVTEST_VERIFY_CHUNK * DNVTEST_LINE_MAX);
		if (v->record_buf == NULL) {
			return -ENOMEM;
		}
	}
	v->record_fd = open(path, O_WRONLY | O_APPEND | O_CLOEXEC);
	if (v->record_fd < 0) {
		return -errno;
	}
	v->record = true;
	if (v->journal_partial_tail &&
	    dnvtest_journal_append(v->record_fd, torn, sizeof(torn)) != 0) {
		/* Close the cut line (finding journal-partial-last-line), so
		 * that it stays one line, marked as cut, and the "V" lines start
		 * on their own. Not closed: the first "V" line merges with it
		 * and a later replay counts one bad line. */
		v->journal_errors++;
	}
	return 0;
}

/* Appends a chunk's "V" lines in one write(2). */
static void
dnvtest_verify_record(struct dnvtest_verify *v, const char *buf, size_t len, uint64_t lines)
{
	int rc;

	rc = dnvtest_journal_append(v->record_fd, buf, len);
	if (rc != 0) {
		if (v->journal_errors == 0) {
			SPDK_ERRLOG("dnvtest_verify of %s: journal write failed: %s\n", v->bdev_name,
				    spdk_strerror(-rc));
		}
		v->journal_errors += lines;
		return;
	}
	v->recorded += lines;
}

static void
dnvtest_verify_check_chunk(struct dnvtest_verify *v)
{
	struct dnvtest_sample *sample;
	struct dnvtest_rules r;
	struct dnvtest_blk *blk;
	enum dnvtest_kind kind;
	uint64_t i, idx, floor;
	size_t len = 0;
	int64_t s;
	int n;

	dnvtest_verify_rules(v, true, &r);
	for (i = 0; i < v->chunk; i++) {
		idx = v->pos + i;
		blk = &v->blks[idx];
		s = dnvtest_pattern_decode(v->buf + i * DNVTEST_BLOCK_SIZE, v->offset + idx);
		floor = blk->floor;
		kind = dnvtest_classify(s, blk, &r, &floor);
		v->kinds[kind]++;
		v->checked++;
		if (kind != DNVTEST_OK && v->nsamples < DNVTEST_MAX_SAMPLES) {
			sample = &v->samples[v->nsamples++];
			dnvtest_sample_set(sample, v->offset + idx, kind, s, blk, 0);
		}
		dnvtest_note_read(blk, s, floor);
		if (v->record) {
			/* A later verify replays this as a fixed floor (finding
			 * verify-cannot-detect-post-crash-back-in-time). */
			n = snprintf(v->record_buf + len, DNVTEST_LINE_MAX, "V %" PRIu64 " %" PRId64 "\n",
				     v->offset + idx, s);
			assert(n > 0 && n < (int)DNVTEST_LINE_MAX);
			len += (size_t)n;
		}
	}
	if (v->record && len > 0) {
		dnvtest_verify_record(v, v->record_buf, len, v->chunk);
	}
}

/* The chunk's read ended (or could not be submitted): account and advance. */
static void
dnvtest_verify_chunk_end(struct dnvtest_verify *v, bool success)
{
	if (success) {
		dnvtest_verify_check_chunk(v);
	} else {
		v->read_failures++;
		v->unreadable += v->chunk;
	}
	dnvtest_bdev_put(v->h);
	v->h = NULL;
	v->pos += v->chunk;
	v->chunk = 0;
}

static void dnvtest_verify_io_done(struct spdk_bdev_io *bdev_io, bool success, void *arg);
static void dnvtest_verify_retry(void *arg);

static int
dnvtest_verify_try_submit(struct dnvtest_verify *v)
{
	int rc;

	rc = dnvtest_submit(v->h, DNVTEST_OP_READ, v->buf, v->offset + v->pos, v->chunk,
			    dnvtest_verify_io_done, v);
	if (rc == -ENOMEM) {
		rc = dnvtest_queue_retry(v->h, &v->wait, dnvtest_verify_retry, v);
	}
	return rc;
}

/* Reads the next chunk, or answers when the range is done. */
static void
dnvtest_verify_next(struct dnvtest_verify *v)
{
	int rc;

	while (v->pos < v->num) {
		rc = dnvtest_bdev_get(v->bdev_name, false, &v->h);
		if (rc != 0) {
			v->h = NULL;
			v->err = -rc;
			break;
		}
		v->h->inflight++;
		v->chunk = spdk_min((uint64_t)DNVTEST_VERIFY_CHUNK, v->num - v->pos);
		if (dnvtest_verify_try_submit(v) == 0) {
			return;
		}
		dnvtest_verify_chunk_end(v, false);
	}
	dnvtest_verify_finish(v);
}

static void
dnvtest_verify_retry(void *arg)
{
	struct dnvtest_verify *v = arg;

	if (v->request == NULL) {
		/* Already answered (timeout): read no more. */
		dnvtest_bdev_put(v->h);
		v->h = NULL;
		dnvtest_verify_free(v);
		return;
	}
	if (dnvtest_verify_try_submit(v) == 0) {
		return;
	}
	dnvtest_verify_chunk_end(v, false);
	dnvtest_verify_next(v);
}

static void
dnvtest_verify_io_done(struct spdk_bdev_io *bdev_io, bool success, void *arg)
{
	struct dnvtest_verify *v = arg;

	spdk_bdev_free_io(bdev_io);
	dnvtest_verify_chunk_end(v, success);
	if (v->request == NULL) {
		dnvtest_verify_free(v);
		return;
	}
	dnvtest_verify_next(v);
}

static int
dnvtest_verify_timeout(void *arg)
{
	struct dnvtest_verify *v = arg;

	spdk_poller_unregister(&v->timer);
	if (v->request != NULL) {
		SPDK_WARNLOG("dnvtest_verify of %s: timeout after %" PRIu64 " of %" PRIu64 " blocks\n",
			     v->bdev_name, v->pos, v->num);
		dnvtest_verify_respond(v, "timeout");
	}
	/* A read is always in flight or queued here; it frees v when it ends. */
	if (v->h == NULL) {
		dnvtest_verify_free(v);
	}
	return SPDK_POLLER_BUSY;
}

struct rpc_dnvtest_verify {
	char		*bdev;
	uint64_t	offset_blocks;
	uint64_t	num_blocks;
	char		*journal;
	uint64_t	timeout_ms;
	bool		record;
};

static const struct spdk_json_object_decoder rpc_dnvtest_verify_decoders[] = {
	{"bdev", offsetof(struct rpc_dnvtest_verify, bdev), spdk_json_decode_string},
	{"offset_blocks", offsetof(struct rpc_dnvtest_verify, offset_blocks), spdk_json_decode_uint64},
	{"num_blocks", offsetof(struct rpc_dnvtest_verify, num_blocks), spdk_json_decode_uint64},
	{"journal", offsetof(struct rpc_dnvtest_verify, journal), spdk_json_decode_string},
	{"timeout_ms", offsetof(struct rpc_dnvtest_verify, timeout_ms), spdk_json_decode_uint64, true},
	{"record", offsetof(struct rpc_dnvtest_verify, record), spdk_json_decode_bool, true},
};

static void
rpc_dnvtest_verify(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct rpc_dnvtest_verify req = { .timeout_ms = DNVTEST_VERIFY_TIMEOUT_MS };
	struct dnvtest_verify *v;
	struct dnvtest_bdev *h;
	struct spdk_bdev *bdev;
	int rc;

	if (dnvtest_refuse_rpc(request)) {
		goto out;
	}
	if (params == NULL || spdk_json_decode_object(params, rpc_dnvtest_verify_decoders,
			SPDK_COUNTOF(rpc_dnvtest_verify_decoders), &req) != 0) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						 "invalid parameters");
		goto out;
	}
	if (req.num_blocks == 0 || req.num_blocks > DNVTEST_MAX_RANGE_BLOCKS) {
		spdk_jsonrpc_send_error_response_fmt(request, SPDK_JSONRPC_ERROR_INVALID_PARAMS,
						     "num_blocks must be 1 to %llu", DNVTEST_MAX_RANGE_BLOCKS);
		goto out;
	}
	if (!dnvtest_timeout_ok_rpc(request, req.timeout_ms)) {
		goto out;
	}
	h = dnvtest_bdev_get_rpc(request, req.bdev, false);
	if (h == NULL) {
		goto out;
	}
	bdev = dnvtest_bdev_check_rpc(request, h, req.offset_blocks, req.num_blocks);
	if (bdev == NULL) {
		goto out;
	}

	v = calloc(1, sizeof(*v));
	if (v == NULL) {
		spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
		goto out;
	}
	v->offset = req.offset_blocks;
	v->num = req.num_blocks;
	v->bdev_name = strdup(req.bdev);
	v->blks = calloc(req.num_blocks, sizeof(*v->blks));
	v->buf = dnvtest_buf_alloc(bdev, DNVTEST_VERIFY_CHUNK);
	if (v->bdev_name == NULL || v->blks == NULL || v->buf == NULL) {
		dnvtest_verify_free(v);
		spdk_jsonrpc_send_error_response(request, -ENOMEM, spdk_strerror(ENOMEM));
		goto out;
	}
	rc = dnvtest_verify_replay(v, req.journal);
	if (rc != 0) {
		dnvtest_verify_free(v);
		spdk_jsonrpc_send_error_response_fmt(request, rc, "cannot read journal %s: %s",
						     req.journal, spdk_strerror(-rc));
		goto out;
	}
	if (req.record) {
		rc = dnvtest_verify_open_record(v, req.journal);
		if (rc != 0) {
			dnvtest_verify_free(v);
			spdk_jsonrpc_send_error_response_fmt(request, rc, "cannot open journal %s for "
							     "recording: %s", req.journal, spdk_strerror(-rc));
			goto out;
		}
	}
	v->request = request;
	TAILQ_INSERT_TAIL(&g_verifies, v, link);
	if (req.timeout_ms > 0) {
		v->timer = spdk_poller_register(dnvtest_verify_timeout, v, req.timeout_ms * 1000);
		if (v->timer == NULL) {
			SPDK_WARNLOG("dnvtest_verify: no timer; reading without timeout\n");
		}
	}
	dnvtest_verify_next(v);
out:
	free(req.bdev);
	free(req.journal);
}
SPDK_RPC_REGISTER("dnvtest_verify", rpc_dnvtest_verify, SPDK_RPC_RUNTIME)

/* ------------------------------------------------------------------ */
/* Shutdown                                                            */
/* ------------------------------------------------------------------ */

/*
 * Runs from the app's shutdown callback, before spdk_app_stop(): once the
 * app stops, the RPC server frees its connections, so every request still
 * waiting here is answered now. IO in flight keeps its context until it
 * ends; nothing answers later.
 */
void
dnvtest_shutdown(void)
{
	struct dnvtest_load *load, *ltmp;
	struct dnvtest_bdev *h, *htmp;
	struct dnvtest_verify *v, *vtmp;
	struct dnvtest_io *io, *iotmp;
	struct spdk_jsonrpc_request *request;

	g_dnvtest_shutdown = true;
	TAILQ_FOREACH_SAFE(io, &g_sync_ios, link, iotmp) {
		spdk_poller_unregister(&io->timer);
		request = dnvtest_io_take_request(io);
		spdk_jsonrpc_send_error_response(request, -ESHUTDOWN, "dnv_tgt is shutting down");
	}
	TAILQ_FOREACH_SAFE(v, &g_verifies, link, vtmp) {
		spdk_poller_unregister(&v->timer);
		dnvtest_verify_respond(v, "shutdown");
		if (v->h == NULL) {
			dnvtest_verify_free(v);
		}
		/* else: the read in flight frees v when it ends. */
	}
	TAILQ_FOREACH_SAFE(load, &g_loads, link, ltmp) {
		load->stopping = true;
		spdk_poller_unregister(&load->poller);
		if (load->inflight == 0) {
			dnvtest_load_stopped(load);
			continue;
		}
		/* Freed when its IO ends. */
		if (load->stop_request != NULL) {
			spdk_poller_unregister(&load->stop_timer);
			dnvtest_load_respond_stop(load);
		}
	}
	TAILQ_FOREACH_SAFE(h, &g_bdevs, link, htmp) {
		dnvtest_bdev_retire(h);
	}
}
