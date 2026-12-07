/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * Unit test of app/dnv_tgt/dnvtest.c (#includes it): pattern, classification, journal.
 * Written by the agent that wrote dnvtest.c while the module was implemented in
 * parallel; moved here by the integration (INTEGRATION_NOTES.md), with
 * assertions for the integrated contracts added. The replay rules of review1
 * (fixed floors, reads cut off by a crash, failed seeds, Write Zeroes and
 * Unmap, cut last lines, offline "R" checks, "V" recording) are covered by
 * test_classify_* and test_replay_* (dnvtest.h "Journal", "Checking").
 * Run with "make unit-run".
 */
#include "spdk/stdinc.h"
#include "spdk_internal/cunit.h"
#include "dnvtest.c"

static uint8_t g_blk[4096];

/* ------------------------------------------------------------------ */
/* Helpers                                                             */
/* ------------------------------------------------------------------ */

/* Live load rules: seeds <= 3 are content from before the load. */
static const struct dnvtest_rules g_live = { .min_seed = 0, .init_max = 3 };

static enum dnvtest_kind
cls(int64_t s, const struct dnvtest_blk *b, const struct dnvtest_rules *r)
{
	return dnvtest_classify(s, b, r, NULL);
}

/* A read that the checker records (classify, then note). */
static enum dnvtest_kind
rd(int64_t s, struct dnvtest_blk *b, const struct dnvtest_rules *r)
{
	uint64_t floor = b->floor;
	enum dnvtest_kind kind = dnvtest_classify(s, b, r, &floor);

	dnvtest_note_read(b, s, floor);
	return kind;
}

static void
journal_path(char *path, size_t len)
{
	int fd;

	snprintf(path, len, "%s/dnvtest_journalXXXXXX",
		 getenv("TMPDIR") != NULL ? getenv("TMPDIR") : "/tmp");
	fd = mkstemp(path);
	CU_ASSERT(fd >= 0);
	if (fd >= 0) {
		close(fd);
	}
}

static void
journal_append(const char *path, const char *text)
{
	int fd = open(path, O_WRONLY | O_APPEND);

	CU_ASSERT(fd >= 0);
	if (fd >= 0) {
		CU_ASSERT(write(fd, text, strlen(text)) == (ssize_t)strlen(text));
		close(fd);
	}
}

static void
verify_init(struct dnvtest_verify *v, struct dnvtest_blk *blks, uint64_t offset, uint64_t num)
{
	memset(v, 0, sizeof(*v));
	memset(blks, 0, num * sizeof(*blks));
	v->offset = offset;
	v->num = num;
	v->blks = blks;
}

static void
verify_fini(struct dnvtest_verify *v)
{
	if (v->record) {
		close(v->record_fd);
		v->record = false;
	}
	free(v->record_buf);
	v->record_buf = NULL;
	dnvtest_seedset_clear(&v->failed);
}

/* Replays the file at path into a fresh v over blocks [offset, offset+num). */
static int
replay_file(struct dnvtest_verify *v, struct dnvtest_blk *blks, uint64_t offset, uint64_t num,
	    const char *path)
{
	verify_init(v, blks, offset, num);
	return dnvtest_verify_replay(v, path);
}

/* Replays text (written to a new journal file) into a fresh v. */
static int
replay_text(struct dnvtest_verify *v, struct dnvtest_blk *blks, uint64_t offset, uint64_t num,
	    const char *text)
{
	char path[PATH_MAX];
	int rc;

	journal_path(path, sizeof(path));
	journal_append(path, text);
	rc = replay_file(v, blks, offset, num, path);
	unlink(path);
	return rc;
}

/* Rules of a verify's own reads after its replay. */
static struct dnvtest_rules
vrules(const struct dnvtest_verify *v)
{
	struct dnvtest_rules r;

	dnvtest_verify_rules(v, true, &r);
	return r;
}

/* ------------------------------------------------------------------ */
/* Pattern                                                             */
/* ------------------------------------------------------------------ */

static void
test_pattern(void)
{
	uint8_t z[4096] = {0};
	FILE *f;

	dnvtest_pattern_fill(g_blk, 77, 12345);
	CU_ASSERT(dnvtest_pattern_decode(g_blk, 77) == 12345);
	CU_ASSERT(dnvtest_pattern_decode(g_blk, 78) == -1);
	CU_ASSERT(dnvtest_pattern_decode(z, 5) == 0);
	g_blk[4095] ^= 1;
	CU_ASSERT(dnvtest_pattern_decode(g_blk, 77) == -1);
	g_blk[4095] ^= 1;
	g_blk[25] ^= 1;	/* crc */
	CU_ASSERT(dnvtest_pattern_decode(g_blk, 77) == -1);
	g_blk[25] ^= 1;
	z[100] = 1;
	CU_ASSERT(dnvtest_pattern_decode(z, 5) == -1);
	dnvtest_pattern_fill(g_blk, 0xFFFFFFFFFFULL, (uint64_t)INT64_MAX);
	CU_ASSERT(dnvtest_pattern_decode(g_blk, 0xFFFFFFFFFFULL) == INT64_MAX);
	dnvtest_pattern_fill(g_blk, 77, 12345);
	/* Optional: the block for an independent decoder's cross-check. */
	if (getenv("DNVTEST_BLOCK_OUT") != NULL) {
		f = fopen(getenv("DNVTEST_BLOCK_OUT"), "w");
		CU_ASSERT(f != NULL && fwrite(g_blk, 4096, 1, f) == 1);
		if (f != NULL) {
			fclose(f);
		}
	}
}

/* integration: lba_offset decodes leg blocks as mirror blocks */
static void
test_lba_offset(void)
{
	static uint8_t buf[4 * 4096];
	struct dnvtest_result res = {0};
	uint64_t i;

	/* mirror blocks 10..13 written with seed 9 land at leg LBA 266..269 */
	for (i = 0; i < 4; i++) {
		dnvtest_pattern_fill(buf + i * 4096, 10 + i, 9);
	}
	CU_ASSERT(dnvtest_build_runs(&res, buf, 266, 4, 256) == 0);
	CU_ASSERT(res.nruns == 1 && res.runs[0].lba == 266 && res.runs[0].count == 4 &&
		  res.runs[0].seed == 9);
	dnvtest_result_clear(&res);
	CU_ASSERT(dnvtest_build_runs(&res, buf, 266, 4, 0) == 0);
	CU_ASSERT(res.nruns == 1 && res.runs[0].seed == -1);
	dnvtest_result_clear(&res);
}

/* dnvtest_read_raw's encoding: base64 of the blocks as read */
static void
test_raw(void)
{
	static uint8_t buf[2 * 4096];
	struct dnvtest_result res = {0};
	uint8_t back[2 * 4096];
	size_t len = 0;

	dnvtest_pattern_fill(buf, 3, 44);
	memset(buf + 4096, 0xA5, 4096);
	CU_ASSERT(dnvtest_build_raw(&res, buf, 2) == 0);
	CU_ASSERT(res.data != NULL && strlen(res.data) == spdk_base64_get_encoded_strlen(sizeof(buf)));
	CU_ASSERT(spdk_base64_decode(back, &len, res.data) == 0);
	CU_ASSERT(len == sizeof(buf) && memcmp(back, buf, sizeof(buf)) == 0);
	dnvtest_result_clear(&res);
	CU_ASSERT(res.data == NULL);
}

static void
test_seedset(void)
{
	struct dnvtest_seedset set = {0};
	uint64_t i;

	CU_ASSERT(!dnvtest_seedset_has(&set, 5));
	for (i = 1; i <= 1000; i++) {
		CU_ASSERT(dnvtest_seedset_add(&set, i * 7919) == 0);
	}
	CU_ASSERT(dnvtest_seedset_add(&set, 7919) == 0);	/* already there */
	CU_ASSERT(set.n == 1000 && set.cap >= 2000);
	for (i = 1; i <= 1000; i++) {
		CU_ASSERT(dnvtest_seedset_has(&set, i * 7919));
		CU_ASSERT(!dnvtest_seedset_has(&set, i * 7919 + 1));
	}
	dnvtest_seedset_clear(&set);
	CU_ASSERT(set.cap == 0 && !dnvtest_seedset_has(&set, 7919));
}

/* ------------------------------------------------------------------ */
/* Classification (live load rules)                                    */
/* ------------------------------------------------------------------ */

static void
test_classify(void)
{
	struct dnvtest_rules r = g_live;
	struct dnvtest_blk b = {0};

	/* Unknown block: zeros or a seed from before the load; garbage is a
	 * violation (finding verify-unknown-acked-hides-garbage). */
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(3, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(4, &b, &r) == DNVTEST_UNEXPECTED);
	CU_ASSERT(cls(-1, &b, &r) == DNVTEST_GARBAGE);
	/* only failed writes 5 and 6 issued */
	dnvtest_blk_issue(&b, 5, DNVTEST_WK_WRITE);
	dnvtest_blk_issue(&b, 6, DNVTEST_WK_WRITE);
	CU_ASSERT(cls(-1, &b, &r) == DNVTEST_GARBAGE);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(5, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(6, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(7, &b, &r) == DNVTEST_UNEXPECTED);

	memset(&b, 0, sizeof(b));
	dnvtest_blk_issue(&b, 10, DNVTEST_WK_WRITE);
	dnvtest_blk_ack(&b, 10, DNVTEST_WK_WRITE);
	CU_ASSERT(cls(10, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(9, &b, &r) == DNVTEST_LOST);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_LOST);
	CU_ASSERT(cls(-1, &b, &r) == DNVTEST_GARBAGE);
	CU_ASSERT(cls(11, &b, &r) == DNVTEST_UNEXPECTED);
	/* failed writes 12, 14 since the ack */
	dnvtest_blk_issue(&b, 12, DNVTEST_WK_WRITE);
	dnvtest_blk_issue(&b, 14, DNVTEST_WK_WRITE);
	CU_ASSERT(cls(12, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(14, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(15, &b, &r) == DNVTEST_UNEXPECTED);
	r.min_seed = 12;	/* the load's seeds are > 12 */
	CU_ASSERT(cls(12, &b, &r) == DNVTEST_UNEXPECTED);
	r.min_seed = 0;
	/* a read of the acked seed is a floor: older is back in time */
	CU_ASSERT(rd(10, &b, &r) == DNVTEST_OK);
	CU_ASSERT(b.floor == 10 && b.last_read == 10);
	CU_ASSERT(cls(9, &b, &r) == DNVTEST_BACK_IN_TIME);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_BACK_IN_TIME);
	CU_ASSERT(cls(-1, &b, &r) == DNVTEST_GARBAGE);
	/* a live read of a failed seed is no floor (DESIGN_ISSUES 8): the
	 * acked seed stays ok; the floor stays */
	CU_ASSERT(rd(14, &b, &r) == DNVTEST_OK);
	CU_ASSERT(b.floor == 10 && b.last_read == 14);
	CU_ASSERT(cls(10, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(12, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(9, &b, &r) == DNVTEST_BACK_IN_TIME);
	/* a violation leaves the floor */
	CU_ASSERT(rd(9, &b, &r) == DNVTEST_BACK_IN_TIME);
	CU_ASSERT(b.floor == 10 && b.last_read == 9);
	/* the next ack: older seeds are lost (not below the floor) */
	dnvtest_blk_issue(&b, 16, DNVTEST_WK_WRITE);
	dnvtest_blk_ack(&b, 16, DNVTEST_WK_WRITE);
	CU_ASSERT(cls(14, &b, &r) == DNVTEST_LOST);
	CU_ASSERT(cls(10, &b, &r) == DNVTEST_LOST);
	CU_ASSERT(cls(16, &b, &r) == DNVTEST_OK);

	/* floor from content older than the load */
	memset(&b, 0, sizeof(b));
	CU_ASSERT(rd(3, &b, &r) == DNVTEST_OK && b.floor == 3);
	CU_ASSERT(cls(2, &b, &r) == DNVTEST_BACK_IN_TIME);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_BACK_IN_TIME);
}

/* assume_zero, Write Zeroes ("Z") and Unmap ("U") (finding
 * no-write-zeroes-unmap-coverage) */
static void
test_classify_zero_unmap(void)
{
	struct dnvtest_rules r = g_live;
	struct dnvtest_blk b = {0};

	/* assume_zero: zeros, version 0; nothing else */
	dnvtest_blk_assume_zero(&b);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(-1, &b, &r) == DNVTEST_GARBAGE);
	CU_ASSERT(cls(2, &b, &r) == DNVTEST_UNEXPECTED);	/* not "older content" */
	CU_ASSERT(cls(5, &b, &r) == DNVTEST_UNEXPECTED);
	/* a failed write 5 */
	dnvtest_blk_issue(&b, 5, DNVTEST_WK_WRITE);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(5, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(-1, &b, &r) == DNVTEST_GARBAGE);

	/* write 6, then Write Zeroes 7: zeros, version 7 */
	dnvtest_blk_issue(&b, 6, DNVTEST_WK_WRITE);
	dnvtest_blk_ack(&b, 6, DNVTEST_WK_WRITE);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_LOST);
	dnvtest_blk_issue(&b, 7, DNVTEST_WK_ZERO);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_OK);	/* Write Zeroes in flight or failed */
	CU_ASSERT(cls(6, &b, &r) == DNVTEST_OK);
	dnvtest_blk_ack(&b, 7, DNVTEST_WK_ZERO);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(6, &b, &r) == DNVTEST_LOST);
	CU_ASSERT(cls(7, &b, &r) == DNVTEST_UNEXPECTED);	/* no pattern carries it */
	CU_ASSERT(cls(-1, &b, &r) == DNVTEST_GARBAGE);
	CU_ASSERT(rd(0, &b, &r) == DNVTEST_OK && b.floor == 7);

	/* a failed Write Zeroes 9 after write 8: zeros allowed, no live floor */
	dnvtest_blk_issue(&b, 8, DNVTEST_WK_WRITE);
	dnvtest_blk_ack(&b, 8, DNVTEST_WK_WRITE);
	dnvtest_blk_issue(&b, 9, DNVTEST_WK_ZERO);
	CU_ASSERT(rd(0, &b, &r) == DNVTEST_OK && b.floor == 7);
	CU_ASSERT(cls(8, &b, &r) == DNVTEST_OK);
	dnvtest_blk_issue(&b, 10, DNVTEST_WK_WRITE);
	dnvtest_blk_ack(&b, 10, DNVTEST_WK_WRITE);
	/* zeros are no version now; below the floor 7 comes before lost */
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_BACK_IN_TIME);
	CU_ASSERT(cls(8, &b, &r) == DNVTEST_LOST);

	/* Unmap 11 acked: zeros, garbage or an older seed until the next ack */
	dnvtest_blk_issue(&b, 11, DNVTEST_WK_UNMAP);
	dnvtest_blk_ack(&b, 11, DNVTEST_WK_UNMAP);
	CU_ASSERT(cls(-1, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(10, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(6, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(11, &b, &r) == DNVTEST_UNEXPECTED);
	CU_ASSERT(cls(12, &b, &r) == DNVTEST_UNEXPECTED);
	/* undefined content is no floor */
	CU_ASSERT(rd(-1, &b, &r) == DNVTEST_OK && b.floor == 7);
	CU_ASSERT(rd(10, &b, &r) == DNVTEST_OK && b.floor == 7);
	CU_ASSERT(rd(0, &b, &r) == DNVTEST_OK && b.floor == 7);
	/* the next acked write ends it */
	dnvtest_blk_issue(&b, 12, DNVTEST_WK_WRITE);
	dnvtest_blk_ack(&b, 12, DNVTEST_WK_WRITE);
	CU_ASSERT(cls(-1, &b, &r) == DNVTEST_GARBAGE);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_BACK_IN_TIME);	/* below the floor 7 */
	CU_ASSERT(cls(10, &b, &r) == DNVTEST_LOST);
	CU_ASSERT(cls(12, &b, &r) == DNVTEST_OK);
	/* a failed Unmap 13: anything older is allowed until the next ack */
	dnvtest_blk_issue(&b, 13, DNVTEST_WK_UNMAP);
	CU_ASSERT(cls(-1, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(3, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(12, &b, &r) == DNVTEST_OK);
	CU_ASSERT(cls(14, &b, &r) == DNVTEST_UNEXPECTED);
	/* the next Write Zeroes ends it */
	dnvtest_blk_issue(&b, 14, DNVTEST_WK_ZERO);
	dnvtest_blk_ack(&b, 14, DNVTEST_WK_ZERO);
	CU_ASSERT(cls(-1, &b, &r) == DNVTEST_GARBAGE);
	CU_ASSERT(cls(12, &b, &r) == DNVTEST_LOST);
	CU_ASSERT(cls(0, &b, &r) == DNVTEST_OK);
}

/* ------------------------------------------------------------------ */
/* Journal replay                                                      */
/* ------------------------------------------------------------------ */

static void
test_replay(void)
{
	struct dnvtest_verify v;
	struct dnvtest_blk blks[8];
	struct dnvtest_rules r;
	const char *j =
		"I 100 4 5\nW 100 4 5\n"	/* blocks 100..103 acked 5 */
		"I 101 2 7\nF 101 2 7\n"	/* 101,102: 7 allowed */
		"I 103 1 9\n"			/* 103: 9 in flight at crash */
		"R 100 5\n"			/* 100 read acked */
		"I 98 4 11\nW 98 4 11\n"	/* 98..101 (98,99 outside) acked 11 */
		"garbage line\nR 104 -1\nW 104 0 3\n";

	CU_ASSERT(replay_text(&v, blks, 100, 8, j) == 0);
	r = vrules(&v);
	CU_ASSERT(v.journal_lines == 11);
	CU_ASSERT(v.journal_bad_lines == 2);	/* "garbage line" and count 0 */
	CU_ASSERT(!v.journal_partial_tail && v.journal_torn_lines == 0);
	CU_ASSERT(v.seed_min == 5 && v.failed.n == 1 && dnvtest_seedset_has(&v.failed, 7));
	CU_ASSERT(blks[0].acked == 11 && blks[0].issued_max == 11);
	CU_ASSERT(blks[0].floor == 5 && blks[0].last_read == 5);
	CU_ASSERT(cls(5, &blks[0], &r) == DNVTEST_LOST);
	CU_ASSERT(cls(4, &blks[0], &r) == DNVTEST_BACK_IN_TIME);
	CU_ASSERT(cls(11, &blks[0], &r) == DNVTEST_OK);
	CU_ASSERT(blks[1].acked == 11);
	CU_ASSERT(cls(7, &blks[1], &r) == DNVTEST_LOST);
	CU_ASSERT(blks[2].acked == 5 && blks[2].issued_max == 7);
	CU_ASSERT(cls(7, &blks[2], &r) == DNVTEST_OK);
	CU_ASSERT(cls(5, &blks[2], &r) == DNVTEST_OK);
	CU_ASSERT(cls(0, &blks[2], &r) == DNVTEST_LOST);
	CU_ASSERT(cls(9, &blks[3], &r) == DNVTEST_OK);
	CU_ASSERT(cls(8, &blks[3], &r) == DNVTEST_OK);
	CU_ASSERT(cls(10, &blks[3], &r) == DNVTEST_UNEXPECTED);
	/* "R 104 -1": garbage on a block the journal knew nothing of is an
	 * offline violation now (finding verify-unknown-acked-hides-garbage) */
	CU_ASSERT(blks[4].acked == 0 && blks[4].last_read == -1);
	CU_ASSERT(cls(-1, &blks[4], &r) == DNVTEST_GARBAGE);
	CU_ASSERT(v.journal_violations == 1 && v.njsamples == 1);
	CU_ASSERT(v.jsamples[0].lba == 104 && v.jsamples[0].kind == DNVTEST_GARBAGE &&
		  v.jsamples[0].seed == -1 && v.jsamples[0].line == 10);
	/* a block never named: zeros or a seed older than the journal's */
	CU_ASSERT(cls(0, &blks[5], &r) == DNVTEST_OK);
	CU_ASSERT(cls(4, &blks[5], &r) == DNVTEST_OK);
	CU_ASSERT(cls(5, &blks[5], &r) == DNVTEST_UNEXPECTED);
	CU_ASSERT(cls(-1, &blks[5], &r) == DNVTEST_GARBAGE);
	verify_fini(&v);
	CU_ASSERT(replay_file(&v, blks, 0, 1, "/nonexistent/dnvtest.journal") == -ENOENT);
	verify_fini(&v);
}

/*
 * Fixed floors across verifies (finding
 * verify-cannot-detect-post-crash-back-in-time): a value read once by a
 * recording verify ("V") stays the floor, including a write cut off by the
 * crash (REQUIREMENTS F2); a load's read ("R") of a failed seed is no floor
 * (DESIGN_ISSUES 8).
 */
static void
test_replay_floor(void)
{
	struct dnvtest_verify v;
	struct dnvtest_blk blks[8];
	struct dnvtest_rules r;
	char path[PATH_MAX];

	journal_path(path, sizeof(path));
	journal_append(path,
		       "A 0 8\n"
		       "I 0 2 5\nW 0 2 5\n"			/* 0,1: acked 5 */
		       "I 0 1 7\n"				/* 0: 7 cut off by the crash */
		       "I 1 1 8\nF 1 1 8\n"			/* 1: 8 failed */
		       "I 2 1 9\nW 2 1 9\nI 2 1 10 z\n"		/* 2: acked 9, Write Zeroes 10 cut off */
		       "I 3 1 11\nW 3 1 11\nI 3 1 12\nF 3 1 12\nR 3 12\n" /* 3: R of failed 12 */
		       "R 4 0\nI 4 1 13\nW 4 1 13\nR 4 13\n"	/* 4: floor 13 */
		       "I 5 1 14 u\nU 5 1 14\nI 5 1 15\n");	/* 5: Unmap, write 15 cut off */

	/* First verify after the crash: everything that may be is ok */
	CU_ASSERT(replay_file(&v, blks, 0, 8, path) == 0);
	r = vrules(&v);
	CU_ASSERT(v.journal_violations == 0 && v.journal_bad_lines == 0);
	CU_ASSERT(v.failed.n == 2);
	CU_ASSERT(cls(7, &blks[0], &r) == DNVTEST_OK);
	CU_ASSERT(cls(5, &blks[0], &r) == DNVTEST_OK);
	CU_ASSERT(cls(0, &blks[0], &r) == DNVTEST_LOST);
	CU_ASSERT(cls(8, &blks[1], &r) == DNVTEST_OK);
	CU_ASSERT(cls(5, &blks[1], &r) == DNVTEST_OK);
	CU_ASSERT(cls(0, &blks[2], &r) == DNVTEST_OK);
	CU_ASSERT(cls(9, &blks[2], &r) == DNVTEST_OK);
	/* failed seed read by the load: indeterminate, no floor */
	CU_ASSERT(blks[3].floor == 0 && blks[3].last_read == 12);
	CU_ASSERT(cls(11, &blks[3], &r) == DNVTEST_OK);
	CU_ASSERT(cls(12, &blks[3], &r) == DNVTEST_OK);
	/* a read of the acked seed by the load is a floor */
	CU_ASSERT(blks[4].floor == 13);
	CU_ASSERT(cls(13, &blks[4], &r) == DNVTEST_OK);
	CU_ASSERT(cls(0, &blks[4], &r) == DNVTEST_BACK_IN_TIME);
	CU_ASSERT(cls(15, &blks[5], &r) == DNVTEST_OK);
	CU_ASSERT(cls(-1, &blks[5], &r) == DNVTEST_OK);
	CU_ASSERT(cls(0, &blks[5], &r) == DNVTEST_OK);
	verify_fini(&v);

	/* What that verify read, recorded */
	journal_append(path, "V 0 7\nV 1 8\nV 2 0\nV 3 12\nV 5 15\nV 6 0\n");
	CU_ASSERT(replay_file(&v, blks, 0, 8, path) == 0);
	r = vrules(&v);
	CU_ASSERT(v.journal_violations == 0 && v.journal_bad_lines == 0);
	/* 7 was pending at the crash and was read: the acked 5 is now back in time */
	CU_ASSERT(blks[0].floor == 7);
	CU_ASSERT(cls(7, &blks[0], &r) == DNVTEST_OK);
	CU_ASSERT(cls(5, &blks[0], &r) == DNVTEST_BACK_IN_TIME);
	CU_ASSERT(cls(0, &blks[0], &r) == DNVTEST_BACK_IN_TIME);
	/* a verify read (no writer) is fixed even for a failed seed */
	CU_ASSERT(blks[1].floor == 8);
	CU_ASSERT(cls(5, &blks[1], &r) == DNVTEST_BACK_IN_TIME);
	/* zeros of the Write Zeroes cut off by the crash, read once */
	CU_ASSERT(blks[2].floor == 10);
	CU_ASSERT(cls(0, &blks[2], &r) == DNVTEST_OK);
	CU_ASSERT(cls(9, &blks[2], &r) == DNVTEST_BACK_IN_TIME);
	CU_ASSERT(blks[3].floor == 12);
	CU_ASSERT(cls(11, &blks[3], &r) == DNVTEST_BACK_IN_TIME);
	/* the write cut off after an Unmap was read: undefined content is now
	 * back in time */
	CU_ASSERT(blks[5].floor == 15);
	CU_ASSERT(cls(15, &blks[5], &r) == DNVTEST_OK);
	CU_ASSERT(cls(-1, &blks[5], &r) == DNVTEST_BACK_IN_TIME);
	CU_ASSERT(cls(0, &blks[5], &r) == DNVTEST_BACK_IN_TIME);
	/* assume_zero block read as zeros: still only zeros */
	CU_ASSERT(cls(0, &blks[6], &r) == DNVTEST_OK);
	CU_ASSERT(cls(-1, &blks[6], &r) == DNVTEST_GARBAGE);
	CU_ASSERT(cls(1, &blks[6], &r) == DNVTEST_UNEXPECTED);
	verify_fini(&v);

	/* A later load appended (seeds grow): its acks rule again */
	journal_append(path, "I 0 1 20\nW 0 1 20\nR 0 20\nI 1 1 21\nW 1 1 21\nR 1 8\n");
	CU_ASSERT(replay_file(&v, blks, 0, 8, path) == 0);
	r = vrules(&v);
	CU_ASSERT(cls(20, &blks[0], &r) == DNVTEST_OK);
	CU_ASSERT(cls(7, &blks[0], &r) == DNVTEST_BACK_IN_TIME);	/* below the floor 20 */
	/* "R 1 8": the load read an old seed after the ack of 21 */
	CU_ASSERT(v.journal_violations == 1 && v.jsamples[0].lba == 1 &&
		  v.jsamples[0].kind == DNVTEST_LOST && v.jsamples[0].acked == 21 &&
		  v.jsamples[0].floor == 8);
	verify_fini(&v);

	/* An "A" line resets what the journal said before */
	journal_append(path, "A 0 1\n");
	CU_ASSERT(replay_file(&v, blks, 0, 8, path) == 0);
	r = vrules(&v);
	CU_ASSERT(blks[0].floor == 0 && blks[0].acked == 0 && blks[0].issued_max == 0);
	CU_ASSERT(cls(0, &blks[0], &r) == DNVTEST_OK);
	CU_ASSERT(cls(20, &blks[0], &r) == DNVTEST_UNEXPECTED);
	verify_fini(&v);
	unlink(path);
}

/* The load's "R" lines are checked offline (finding
 * crash-test-drops-p1-live-violations). */
static void
test_replay_r_lines(void)
{
	struct dnvtest_verify v;
	struct dnvtest_blk blks[4];
	const char *j =
		"A 0 4\n"				/* 1 */
		"R 0 0\n"				/* 2: ok */
		"I 0 1 5\nW 0 1 5\nR 0 5\n"		/* 3-5: ok, floor 5 */
		"R 0 0\n"				/* 6: back_in_time */
		"I 1 1 6\nW 1 1 6\nR 1 0\n"		/* 7-9: lost */
		"R 2 -1\n"				/* 10: garbage */
		"R 3 77\n"				/* 11: unexpected */
		"I 2 1 7\nF 2 1 7\nR 2 7\nR 2 0\n"	/* 12-15: failed 7 seen, then lost: ok */
		"I 3 1 8 u\nU 3 1 8\nR 3 -1\nR 3 0\n"	/* 16-19: undefined after an Unmap: ok */
		"I 3 1 9 z\nZ 3 1 9\nR 3 0\nR 3 -1\n";	/* 20-23: zeros; 23: garbage */

	CU_ASSERT(replay_text(&v, blks, 0, 4, j) == 0);
	CU_ASSERT(v.journal_lines == 23 && v.journal_bad_lines == 0);
	CU_ASSERT(v.journal_violations == 5 && v.njsamples == 5);
	CU_ASSERT(v.jsamples[0].line == 6 && v.jsamples[0].kind == DNVTEST_BACK_IN_TIME &&
		  v.jsamples[0].lba == 0 && v.jsamples[0].floor == 5 && v.jsamples[0].last_read == 5);
	CU_ASSERT(v.jsamples[1].line == 9 && v.jsamples[1].kind == DNVTEST_LOST &&
		  v.jsamples[1].lba == 1 && v.jsamples[1].acked == 6);
	CU_ASSERT(v.jsamples[2].line == 10 && v.jsamples[2].kind == DNVTEST_GARBAGE);
	CU_ASSERT(v.jsamples[3].line == 11 && v.jsamples[3].kind == DNVTEST_UNEXPECTED &&
		  v.jsamples[3].seed == 77);
	CU_ASSERT(v.jsamples[4].line == 23 && v.jsamples[4].kind == DNVTEST_GARBAGE &&
		  v.jsamples[4].lba == 3);
	/* violations leave the floor; fixed reads raise it */
	CU_ASSERT(blks[0].floor == 5 && blks[0].last_read == 0);
	CU_ASSERT(blks[2].floor == 0 && blks[3].floor == 9);
	verify_fini(&v);
}

/* An unterminated last line is never parsed (finding
 * journal-partial-last-line); a cut line closed by a recording verify is
 * skipped. */
static void
test_replay_partial(void)
{
	struct dnvtest_verify v;
	struct dnvtest_blk blks[2];
	struct dnvtest_rules r;

	/* looks whole, but its seed may be cut: an unacknowledged write */
	CU_ASSERT(replay_text(&v, blks, 0, 2, "I 0 1 5\nW 0 1 5\nI 0 1 6\nW 0 1 6") == 0);
	CU_ASSERT(v.journal_partial_tail && v.journal_lines == 3 && v.journal_bad_lines == 0);
	CU_ASSERT(blks[0].acked == 5 && blks[0].issued_max == 6);
	verify_fini(&v);
	/* cut in a number: no bad line, no acked seed */
	CU_ASSERT(replay_text(&v, blks, 0, 2, "I 0 1 1005\nW 0 1 10") == 0);
	CU_ASSERT(v.journal_partial_tail && v.journal_lines == 1 && v.journal_bad_lines == 0);
	CU_ASSERT(blks[0].acked == 0 && blks[0].issued_max == 1005);
	verify_fini(&v);
	CU_ASSERT(replay_text(&v, blks, 0, 2, "I 0 1 5\nW 0 1 ") == 0);
	CU_ASSERT(v.journal_partial_tail && v.journal_bad_lines == 0 && blks[0].acked == 0);
	verify_fini(&v);
	/* a cut line closed with "!" */
	CU_ASSERT(replay_text(&v, blks, 0, 2, "I 0 1 5\nW 0 1 5\nI 0 1 6\nW 0 1 6!\nV 0 6\n") == 0);
	r = vrules(&v);
	CU_ASSERT(!v.journal_partial_tail && v.journal_torn_lines == 1);
	CU_ASSERT(v.journal_lines == 4 && v.journal_bad_lines == 0);
	CU_ASSERT(blks[0].acked == 5 && blks[0].floor == 6);
	CU_ASSERT(cls(5, &blks[0], &r) == DNVTEST_BACK_IN_TIME);
	verify_fini(&v);
	/* empty journal */
	CU_ASSERT(replay_text(&v, blks, 0, 2, "") == 0);
	CU_ASSERT(!v.journal_partial_tail && v.journal_lines == 0);
	verify_fini(&v);
}

static void
test_replay_bad_lines(void)
{
	struct dnvtest_verify v;
	struct dnvtest_blk blks[2];
	const char *j =
		"I 0 1 5 x\n"		/* unknown kind */
		"I 0 1 6z\n"		/* kind needs a blank */
		"I 0 1 7 z z\n"
		"W 0 1 8 z\n"		/* only "I" has a kind */
		"Z 0 1 0\n"		/* seed 0 */
		"U 0 0 9\n"		/* count 0 */
		"A 0 0\n"
		"A 0\n"
		"V 0 -2\n"
		"R 0\n"
		"X 0 1 2\n"
		"I 0 1 10 z\n"		/* ok */
		"I 1 1 11 u \n";	/* ok */

	CU_ASSERT(replay_text(&v, blks, 0, 2, j) == 0);
	CU_ASSERT(v.journal_lines == 13 && v.journal_bad_lines == 11);
	CU_ASSERT(blks[0].issued_max == 10 && blks[0].zero_max == 10 && blks[0].unmap_max == 0);
	CU_ASSERT(blks[1].issued_max == 11 && blks[1].unmap_max == 11 && blks[1].zero_max == 0);
	CU_ASSERT(v.seed_min == 10);
	verify_fini(&v);
}

/* "record": one "V" line per block read, replayed later as floors; a cut
 * last line is closed first. */
static void
test_record(void)
{
	struct dnvtest_verify v;
	struct dnvtest_blk blks[4];
	struct dnvtest_rules r;
	char path[PATH_MAX], text[512];
	uint8_t *buf;
	FILE *f;
	size_t n;

	buf = calloc(4, DNVTEST_BLOCK_SIZE);
	SPDK_CU_ASSERT_FATAL(buf != NULL);
	dnvtest_pattern_fill(buf, 10, 9);			/* 10: seed 9 */
	/* 11: zeros */
	dnvtest_pattern_fill(buf + 2 * DNVTEST_BLOCK_SIZE, 99, 9);	/* 12: garbage */
	dnvtest_pattern_fill(buf + 3 * DNVTEST_BLOCK_SIZE, 13, 10);	/* 13: seed 10 */

	journal_path(path, sizeof(path));
	/* the load's process was killed in the middle of a line */
	journal_append(path, "A 10 4\nI 10 1 9\nW 10 1 9\nI 13 1 10\nW 13 1 1");
	CU_ASSERT(replay_file(&v, blks, 10, 4, path) == 0);
	CU_ASSERT(v.journal_partial_tail && v.journal_lines == 4);
	CU_ASSERT(dnvtest_verify_open_record(&v, path) == 0);
	CU_ASSERT(v.record && v.journal_errors == 0);
	v.buf = buf;
	v.pos = 0;
	v.chunk = 4;
	dnvtest_verify_check_chunk(&v);
	CU_ASSERT(v.checked == 4 && v.kinds[DNVTEST_OK] == 3 && v.kinds[DNVTEST_GARBAGE] == 1);
	CU_ASSERT(v.nsamples == 1 && v.samples[0].lba == 12 && v.samples[0].line == 0);
	CU_ASSERT(v.recorded == 4 && v.journal_errors == 0);
	verify_fini(&v);

	f = fopen(path, "r");
	SPDK_CU_ASSERT_FATAL(f != NULL);
	n = fread(text, 1, sizeof(text) - 1, f);
	fclose(f);
	text[n] = '\0';
	CU_ASSERT(strcmp(text, "A 10 4\nI 10 1 9\nW 10 1 9\nI 13 1 10\nW 13 1 1!\n"
			 "V 10 9\nV 11 0\nV 12 -1\nV 13 10\n") == 0);

	/* the next verify: the cut line is skipped, the reads are floors */
	CU_ASSERT(replay_file(&v, blks, 10, 4, path) == 0);
	r = vrules(&v);
	CU_ASSERT(!v.journal_partial_tail && v.journal_torn_lines == 1);
	CU_ASSERT(v.journal_lines == 8 && v.journal_bad_lines == 0 && v.journal_violations == 0);
	CU_ASSERT(blks[0].floor == 9 && blks[1].floor == 0 && blks[2].floor == 0 &&
		  blks[3].floor == 10);
	/* 13's write was never acknowledged, but it was read */
	CU_ASSERT(blks[3].acked == 0 && cls(0, &blks[3], &r) == DNVTEST_BACK_IN_TIME);
	CU_ASSERT(cls(10, &blks[3], &r) == DNVTEST_OK);
	verify_fini(&v);
	unlink(path);
	free(buf);
}

int
main(int argc, char **argv)
{
	CU_pSuite suite;

	CU_initialize_registry();
	suite = CU_add_suite("dnvtest", NULL, NULL);
	CU_ADD_TEST(suite, test_pattern);
	CU_ADD_TEST(suite, test_lba_offset);
	CU_ADD_TEST(suite, test_raw);
	CU_ADD_TEST(suite, test_seedset);
	CU_ADD_TEST(suite, test_classify);
	CU_ADD_TEST(suite, test_classify_zero_unmap);
	CU_ADD_TEST(suite, test_replay);
	CU_ADD_TEST(suite, test_replay_floor);
	CU_ADD_TEST(suite, test_replay_r_lines);
	CU_ADD_TEST(suite, test_replay_partial);
	CU_ADD_TEST(suite, test_replay_bad_lines);
	CU_ADD_TEST(suite, test_record);
	return spdk_ut_run_tests(argc, argv, NULL);
}
