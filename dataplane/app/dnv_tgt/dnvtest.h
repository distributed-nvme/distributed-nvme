/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnvtest: test-only RPCs of dnv_tgt that run IO on the app thread and check
 * data (TEST_PLAN.md 4, 5 and 8; its section 7: "the data checker never
 * reports a lost acknowledged write or a read going back in time").
 *
 * Block pattern (one 4096-byte block written by dnvtest):
 *   bytes  0-7     "DNVTSTBK"
 *   bytes  8-15    LBA, uint64 little-endian: the LBA within the bdev the
 *                  block was written to
 *   bytes 16-23    seed, uint64 little-endian, 1..INT64_MAX
 *   bytes 24-27    CRC32C (Castagnoli, init ~0, final xor ~0, i.e. the
 *                  usual crc32c) of all 4096 bytes with this field zero,
 *                  uint32 little-endian
 *   bytes 28-4095  stream: the little-endian bytes of successive
 *                  splitmix64 outputs, state0 = seed * 0x9E3779B97F4A7C15 +
 *                  LBA * 0xC2B2AE3D27D4EB4F (mod 2^64); the 509th output
 *                  gives only its 4 low bytes
 * Decoding a block at LBA x yields its seed (>= 1) if magic, LBA, seed
 * range, CRC and stream all match; 0 if all 4096 bytes are zero; -1
 * ("garbage") otherwise.
 *
 * RPCs (all run on the app thread; every bdev must have 4096-byte blocks):
 *
 *  dnvtest_io {bdev, op: "read"|"write"|"write_zeroes"|"unmap"|"reset",
 *              offset_blocks, num_blocks (1..1024), seed (write: required),
 *              async (false), timeout_ms (60000; 0 = none),
 *              lba_offset (0; <= offset_blocks)}
 *    reset: spdk_bdev_reset of the bdev through a read-only descriptor
 *    (or the cached one); offset_blocks and num_blocks are checked as for
 *    a read and not used.
 *    lba_offset: a read decodes the block at bdev LBA L as the pattern of
 *    LBA L - lba_offset (runs stay keyed by the read LBA), and a write
 *    stamps L - lba_offset. A mirror leg holds mirror block x at leg LBA
 *    data_offset + x, so lba_offset = data_offset reads a leg as mirror
 *    blocks.
 *    sync:  {"status":"success"|"failed","nvme_sct","nvme_sc"[,"errno"]
 *            [,"runs":[[start_lba,count,seed],...]]} (runs for a
 *            successful read; seed 0 zero, -1 garbage), or
 *            {"status":"timeout"} after timeout_ms (the IO keeps running;
 *            its completion is dropped). "errno" is set when the bdev layer
 *            refused the submission, or (ENOMEM) when dnvtest had no
 *            memory for a read's result.
 *    async: {"id":n} at once.
 *  dnvtest_io_status {id} -> {"done":false} or the sync result with
 *    "done":true; a finished result is returned once, then forgotten.
 *  dnvtest_close {bdev} -> true: closes dnvtest's cached descriptor of that
 *    bdev (after its IO ends); false when it holds none. A write descriptor
 *    held by dnvtest blocks a read-many-write-one claim, so close a bdev
 *    before a mirror takes it as a leg.
 *
 *  dnvtest_read_raw {bdev, offset_blocks, num_blocks (1..16),
 *              timeout_ms (60000; 0 = none)}
 *    -> {"status":"success"|"failed","nvme_sct","nvme_sc"[,"errno"]
 *        [,"data": base64 of the raw blocks, on success]}, or
 *       {"status":"timeout"}. Reads through dnvtest's cached descriptor of
 *    the bdev, opened read-only when there is none (a cached read-write one
 *    is used as is).
 *
 *  dnvtest_load_start {name, bdev, offset_blocks, num_blocks, qd (1..128),
 *              write_pct (0..100), seed_base, io_blocks (1; 1..32),
 *              journal (optional path), wz_pct (0), unmap_pct (0),
 *              assume_zero (false), append (false)} -> true
 *    Random IO of io_blocks blocks in [offset, offset+num), never two IOs in
 *    flight on one block. write_pct percent of the IOs are write-class:
 *    wz_pct percent of all IOs are Write Zeroes and unmap_pct percent are
 *    Unmaps, taken out of that share (wz_pct + unmap_pct <= write_pct; the
 *    bdev must support them), the rest plain writes. The n-th write-class
 *    IO (n from 1) uses seed seed_base + n. Every read block is checked
 *    against what the load knows of it (see "Checking").
 *    assume_zero: the range was zeroed before the load, so a block with no
 *    write reads as zeros (version 0): garbage or any seed there is a
 *    violation. The journal gets an "A" line first.
 *    append: keep the journal's earlier lines; by default the journal is
 *    truncated when the load starts.
 *  dnvtest_load_status {name} -> stats
 *  dnvtest_load_stop {name, timeout_ms (60000; 0 = wait forever)} -> stats
 *    after the IO in flight ended, or after timeout_ms with "stuck":true.
 *    stats: {"name","bdev","state","ios","writes","write_zeroes","unmaps",
 *            "reads","write_failures","read_failures","submit_failures",
 *            "inflight","last_seed","violations","violation_samples":
 *            [sample, ...] (first 100),"journal_errors"[,"open_errno"]
 *            [,"stuck"]}
 *    "writes" counts every write-class IO that ended ("write_zeroes" and
 *    "unmaps" are parts of it); "write_failures" any of them that failed.
 *    sample: {"lba","kind","seed" (the value read),"acked","last_read"
 *             (the value read before),"floor"[,"line"]}
 *
 *  dnvtest_verify {bdev, offset_blocks, num_blocks, journal,
 *              timeout_ms (600000; 0 = none), record (false)}
 *    Replays the journal (checking its "R" lines on the way), then reads
 *    every block of the range once and checks it.
 *    record: after checking each chunk of reads, append one "V" line per
 *    block read to the journal (one write(2) per chunk), so that a later
 *    verify of the same journal holds these values as floors. Use it only
 *    while nothing else writes the range or the journal.
 *    -> {"status":"success"|"failed"|"timeout"|"shutdown","checked","ok",
 *        "lost","back_in_time","garbage","unexpected","read_failures",
 *        "unreadable","journal_lines","journal_bad_lines",
 *        "journal_partial_tail","journal_torn_lines","failed_seeds",
 *        "journal_violations","journal_violation_samples":[sample, ...],
 *        "recorded","journal_errors"[,"errno"],"samples":[sample, ...]}
 *    The counts from "checked" to "unexpected" and "samples" are about this
 *    call's reads. "journal_violations" counts "R" lines that broke the
 *    rules at their point of the replay (a violation the load's live
 *    checker saw, found even if the load's process died); their samples
 *    carry the journal "line". "journal_partial_tail": the journal ended
 *    with an unterminated line, which was ignored. "recorded" and
 *    "journal_errors": "V" lines written and not written (record).
 *
 * Journal: text, one event per line, each line written by one write(2) on
 * an O_APPEND descriptor. A SIGKILL can cut the last line short (the kernel
 * may stop a write(2) at a page boundary), never lose an earlier complete
 * line.
 *   "A <lba> <count>"           assume_zero: these blocks were zeroed before
 *                               the load (version 0); what the journal said
 *                               of them before no longer counts
 *   "I <lba> <count> <seed>[ z| u]"
 *                               before a write-class IO is submitted; " z"
 *                               marks a Write Zeroes, " u" an Unmap
 *   "W <lba> <count> <seed>"    after a write succeeded
 *   "Z <lba> <count> <seed>"    after a Write Zeroes succeeded: the blocks
 *                               hold zeros with version seed
 *   "U <lba> <count> <seed>"    after an Unmap succeeded: their content is
 *                               undefined (DESIGN 5.4) until the next
 *                               acknowledged write or Write Zeroes
 *   "F <lba> <count> <seed>"    after a write-class IO failed
 *   "R <lba> <value>"           for each block of a load's successful read
 *   "V <lba> <value>"           for each block a recording dnvtest_verify read
 * <value> is the decoded block: a seed, 0 for zeros, -1 for garbage. A
 * line that does not end in a newline (only possible at the end of the
 * file) is never parsed. A line ending in "!" is such a cut line that a
 * recording verify closed before appending; it is skipped too.
 *
 * Checking. Versions are seeds: unique per write-class IO and growing over
 * time (the harness keeps them so across loads), so "older" is "smaller";
 * version 0 is content from before the journal. For each block the checker
 * knows (live, or replayed from the journal in file order):
 *   acked      version of the last acknowledged write-class IO, and what it
 *              left: a pattern (W), zeros (Z, or A with version 0), or
 *              undefined content (U); or nothing known (no ack, no A)
 *   issued     write-class IOs issued after that ack: pending, cut off by a
 *              crash (an "I" line without "W"/"Z"/"U"/"F"), or failed
 *   failed     seeds of "F" lines (a failed IO stays indeterminate,
 *              DESIGN_ISSUES 8)
 *   floor      version of the newest fixed read
 * A value read is explained by every version that could have left it:
 *   - the acked state: its seed (W), zeros (Z, A), anything but a seed at
 *     or above the Unmap's (U); with nothing known, zeros, or a seed older
 *     than the journal's seeds (live: <= seed_base). Garbage is never
 *     content a test writer left.
 *   - an issued write with that seed (acked < seed <= the largest seed
 *     issued to the block; live: also > seed_base), an issued Write Zeroes
 *     for zeros, an issued Unmap for anything but a seed at or above its
 *     own.
 * The read is ok if some explanation is at or above the floor. It then
 * raises the floor to the smallest such version (the read is "fixed"),
 * unless one of them is undefined content (an Unmap) or, in a load's read
 * ("R" line), a failed IO: then the floor stays. So a read of the acked
 * state or of an IO cut off by a crash is fixed (REQUIREMENTS F2: a write
 * seen once must not be lost later), a load's read of a failed seed is not
 * (DESIGN_ISSUES 8), and a "V" line or verify read (no writer runs, so
 * what it saw stays) is fixed even for a failed seed. Otherwise the read
 * is (checked in this order):
 *   back_in_time  explained only by versions below the floor, or older
 *                 than the floor
 *   garbage       -1
 *   lost          older than the acked version (including zeros)
 *   unexpected    anything else (a seed never issued to this block)
 * The live load applies the same rules; it never reads a block with IO in
 * flight, so every IO issued after an ack has failed when it reads.
 */
#ifndef DNVTEST_H
#define DNVTEST_H

#include "spdk/stdinc.h"

#ifdef __cplusplus
extern "C" {
#endif

#define DNVTEST_BLOCK_SIZE	4096u

/* Writes the pattern of (lba, seed) into one 4096-byte block. */
void dnvtest_pattern_fill(void *block, uint64_t lba, uint64_t seed);

/* Decodes one 4096-byte block read at lba: seed (>= 1), 0 (all zero) or -1. */
int64_t dnvtest_pattern_decode(const void *block, uint64_t lba);

/* App thread, from the app's shutdown callback, before spdk_app_stop():
 * answers every dnvtest request still waiting (the RPC server frees its
 * connections once the app stops): sync dnvtest_io with an -ESHUTDOWN
 * error, dnvtest_verify with "status":"shutdown", a waiting
 * dnvtest_load_stop with its stats. Stops every load, refuses new dnvtest
 * IO, load and verify calls, and retires every descriptor (each closes when
 * its IO ends). */
void dnvtest_shutdown(void);

#ifdef __cplusplus
}
#endif

#endif /* DNVTEST_H */
