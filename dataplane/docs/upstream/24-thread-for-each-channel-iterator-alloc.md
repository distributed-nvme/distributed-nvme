<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# thread: spdk_for_each_channel() that cannot allocate its iterator never calls its completion

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** thread: `spdk_for_each_channel()` that cannot allocate its iterator logs, asserts and
returns without calling `cpl`; the caller cannot tell, and in a release build waits for the
completion for good

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code in lib/thread
(last section).

**Component:** lib/thread (and `spdk_bdev_for_each_channel()` in lib/bdev, which has the same
pattern)

### What happens

`spdk_for_each_channel()` allocates its iterator with `calloc()`. When that fails it logs "Unable
to allocate iterator", asserts, and returns (`spdk-26.09/lib/thread/thread.c:2682-2687`). The
function returns `void` (`spdk-26.09/include/spdk/thread.h:798-799`), and its documentation says
that `cpl` is called on the calling thread once `fn` has been called on each channel
(`spdk-26.09/include/spdk/thread.h:795-796`). So a caller cannot learn that the iteration never
started: in a build without assertions neither `fn` nor `cpl` is ever called.

Every other way the iteration can fail ends with the completion. A device that is not registered
(also an assert) and a device with a pending unregister set the status to -ENODEV and send the
completion to the calling thread (`spdk-26.09/lib/thread/thread.c:2697-2713`, `:2724-2727`).

`spdk_bdev_for_each_channel()` allocates an iterator of its own first and fails the same way
(`spdk-26.09/lib/bdev/bdev.c:11417-11422`) before it calls `spdk_for_each_channel()`, so its users
inherit both cases.

A caller that keeps state until the completion runs keeps it for good. In SPDK itself, a bdev reset
records itself as the reset in progress and then freezes the channels through
`spdk_bdev_for_each_channel()` (`spdk-26.09/lib/bdev/bdev.c:7236-7247`): when the iteration does
not start, the reset never reaches the module and never completes, and every later reset of the
bdev queues behind it. A module that runs its own state changes through channel iterations (a
suspend that waits for each channel to drain, for example) stays in the middle of such a change,
with no callback to retry from.

### How to reproduce

As a unit test in `test/unit/lib/thread/thread.c/thread_ut.c`, with the file's helpers: register
an io_device, get a channel of it on one thread, then `MOCK_SET(calloc, NULL)`, call
`spdk_for_each_channel()` with an `fn` and a `cpl` that each set a flag, `MOCK_CLEAR(calloc)` and
`poll_threads()`. Built without assertions (`NDEBUG`), neither flag is set (expected: `cpl` called,
with an error status, as for an unknown device). A debug build stops at the assert,
`spdk-26.09/lib/thread/thread.c:2685`.

### Impact

Only when an allocation of the calling thread fails, which in practice means a process that is out
of memory and fails in other places as well. But then a debug build aborts, and a release build
leaves the caller waiting with nothing to tell it: a bdev reset that never completes, or a module's
operation that never ends. Calling `cpl` with -ENOMEM, as the -ENODEV paths do, would let a caller
handle it (retry later, or fail the operation).

### Upstream master

`lib/thread/` of master at `b46ac3316ae3373bf557a20ff31be2b720a61998` (27.01-pre) is
byte-identical to v26.09, so the lines of `thread.c` above are master's too. **Still present.**
`lib/bdev/bdev.c` differs from v26.09 in master; whether `spdk_bdev_for_each_channel()` is still
the same there was not checked.

---

## Notes (not for posting)

- Kept, not fixed: the fork carries lib/blob, lib/lvol and the lvol bdev module only, not
  lib/thread. Where it stands, what it does to a gate in each state and the options for a change
  are in [open_questions.md](../../open_questions.md) B33; the gate's design states it in
  [gate/design/DESIGN.md](../../gate/design/DESIGN.md), section 3 ("No allocation in a
  transition"). The gate, the concat, the stripe and the mirror all run their walks through
  `spdk_for_each_channel()`.
- The gate's own allocations are kept out of its transitions, but in the race in which a drain or
  a release finds its walk busy and allocates one (DESIGN section 3); its unit tests fail them
  through a counter of the module's own (`g_dnv_gate_ut_alloc_fail`), since a mocked `calloc` would
  reach this iterator and stop the test at its assert.
- What was shown and what was read: nothing in this draft was run. The behaviour, the reset's path
  and the reproduction are from reading the code of v26.09.
