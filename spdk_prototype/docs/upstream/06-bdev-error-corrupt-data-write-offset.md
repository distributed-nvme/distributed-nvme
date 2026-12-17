<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# bdev/error: `corrupt_data` on a write writes the corrupted copy at byte 0 of the base bdev

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** bdev/error: an injected `corrupt_data` write goes to offset 0 of the base bdev instead
of the write's own offset

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** module/bdev/error (`bdev_error_inject_error ... write corrupt_data`)

### What happens

For a write with `corrupt_data` injected, `vbdev_error_submit_request()` copies the payload into
a bounce buffer, XORs `corrupt_value` into byte `corrupt_offset` of the copy, and writes the copy
to the base bdev (`spdk-26.09/module/bdev/error/vbdev_error.c:384-408`). The write is

```
spdk_bdev_write(spdk_bdev_part_base_get_desc(...), ch->part_ch.base_ch,
                error_io->corruption_buf, 0, error_io->corruption_buf_size, ...)
```

(`spdk-26.09/module/bdev/error/vbdev_error.c:398-400`): the offset argument is the constant 0 (in
bytes), not the original IO's `offset_blocks`. So:

- the block the host addressed is not written at all: it keeps its old content;
- the corrupted copy overwrites the start of the base bdev (byte 0 to the write's length), which
  often holds the metadata of whatever sits on top (a blobstore's super block, a partition
  table, a RAID superblock);
- the original IO completes with the status of that write, so the host sees success.

The read side is right: `corrupt_data` on reads flips the byte in the data returned for the
read's own range (`vbdev_error_complete_request()`, `:325-331`).

A second, smaller point on the same path: `vbdev_error_complete_corruption_write_request()`
completes the original IO with `spdk_bdev_io_complete(orig_bdev_io, success)` (`:350`), passing
the `bool` as an `enum spdk_bdev_io_status`. `true` is `SPDK_BDEV_IO_STATUS_SUCCESS` (1), but
`false` is `SPDK_BDEV_IO_STATUS_PENDING` (0), not `SPDK_BDEV_IO_STATUS_FAILED` (-1)
(`spdk-26.09/include/spdk/bdev_module.h:392-394`), so a failed base write is not completed as
failed (by reading the code; not run).

### How to reproduce

With rpc.py and an nbd device:

```
scripts/rpc.py bdev_malloc_create -b Malloc0 16 4096      # zero-filled, 4 KiB blocks
scripts/rpc.py bdev_error_create Malloc0                  # EE_Malloc0
scripts/rpc.py nbd_start_disk EE_Malloc0 /dev/nbd0
scripts/rpc.py bdev_error_inject_error EE_Malloc0 write corrupt_data -n 1 -o 100 -v 255
printf '\x5a%.0s' $(seq 4096) | dd of=/dev/nbd0 bs=4096 seek=10 count=1 oflag=direct
dd if=/dev/nbd0 bs=4096 skip=10 count=1 iflag=direct | od -An -v -tx1 | head -1   # block 10
dd if=/dev/nbd0 bs=4096 skip=0  count=1 iflag=direct | od -An -v -tx1 | sed -n '1p;7p'  # block 0
```

Expected: block 10 holds 0x5a with byte 100 flipped to 0xa5; block 0 stays zero. Observed with the
code above: block 10 stays zero, and block 0 holds 0x5a with byte 100 at 0xa5. (If anything else
writes to the nbd device before `dd`, the injection hits that write instead; `-n 1` counts one
write.)

### Impact

The tool is for tests, so the impact is on tests: an injected write corruption does not corrupt
the addressed block but silently destroys the first blocks of the base bdev, which can make a
test pass or fail for the wrong reason, and a stack under test can lose its metadata.
`rpc.py bdev_error_inject_error` offers `corrupt_data` with io type `write` ("the offset in bytes
to xor with corrupt_value"), with no hint of this effect, and no SPDK test uses `corrupt_data`
(a grep of master's `test/` finds none), so nothing catches it.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14):
`module/bdev/error/vbdev_error.c` is byte-identical to v26.09; the write is at
`module/bdev/error/vbdev_error.c:398-400`, the completion at `:350`, and the status values at
`include/spdk/bdev_module.h:392-394` are unchanged. **Still present.**

---

## Notes (not for posting)

- The fork's F-suite and the mirror harness do not use `corrupt_data` on writes: the harness makes
  legs differ by writing a leg directly while no mirror holds it
  ([mirror/test/harness/README.md](../../mirror/test/harness/README.md)).
- Shown by the lab case `lab.scrub` part (b): one write with `corrupt_data` (`corrupt_offset` 100,
  `corrupt_value` 255) under a mirror leg; the leg misses the write and its superblock slot A (at
  byte 0) holds exactly the host's block with byte 100 flipped
  ([docs/fullstack/FEATURE_MAP.md](../fullstack/FEATURE_MAP.md), section 6.28 `lab.scrub`;
  section 5, working choice 27 of the leg cases). The lab keeps the injection and checks both
  effects.
- The error bdev, a test tool, is not changed in the fork (a known limit:
  [open_questions.md](../../open_questions.md) B7); the defect is reported as this draft (decision
  rows 78 and 116 of [docs/DECISIONS.md](../DECISIONS.md)). The nbd sequence above was not run;
  the status-type point is from reading the code only.
