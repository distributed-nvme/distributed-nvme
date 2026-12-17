<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# bdev_nvme: a process stopped right after bdev_nvme_detach_controller aborts in spdk_for_each_channel()

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

**Not ready to post as it stands:** the text below describes the first hypothesis, a stop right
after a detach. The notes hold the caught stack, which names the caller: a `bdev_nvme_get_io_paths`
RPC that arrives after the module's fini. Rewrite the text around that trigger, and reproduce it
with a stock `spdk_tgt`, before it is posted.

---

**Title:** bdev_nvme: SIGTERM shortly after bdev_nvme_detach_controller answers aborts the process
in its shutdown ("spdk_for_each_channel: could not find io_device")

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`), debug build. Paths below
are in a checkout of that tag, written `spdk-26.09/...`.

**Component:** module/bdev/nvme (suspected), lib/thread

### What happens

An SPDK application used as an NVMe-oF host (bdev_nvme controllers over TCP) was stopped with
SIGTERM 250 ms after `bdev_nvme_detach_controller` had answered for its controller. It exited
with SIGABRT (status -6) during its shutdown. Its log held "spdk_for_each_channel: could not find
io_device" and "Assertion `false' failed" (thread.c:2701).

The assertion is `spdk-26.09/lib/thread/thread.c:2699-2701`: `spdk_for_each_channel()` was
called for an io_device that was no longer registered. A release build would log the error and
complete the iteration with -ENODEV (`:2702`).

`bdev_nvme_detach_controller` answers before the controller is torn down: the controller stays
listed by `bdev_nvme_get_controllers` for a while after the answer. Once the application waited
until the controller was no longer listed before stopping it, the abort was not seen again.

### How to reproduce

Not reduced. The steps that hit it once:

1. start the host application; `bdev_nvme_attach_controller` to a TCP target; I/O through the
   namespace's bdev;
2. `bdev_nvme_detach_controller` of that controller;
3. SIGTERM to the application 250 ms after the detach answered.

Which io_device the iteration was for, and which code called `spdk_for_each_channel()`, was not
captured.

### Impact

A debug build aborts at shutdown; a release build would log an error and go on (by reading
`:2699-2703`). Seen once.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/thread/thread.c` is
byte-identical to v26.09 (the assertion at `lib/thread/thread.c:2699-2701`).
`module/bdev/nvme/bdev_nvme.c` differs from v26.09 in about 900 lines, among them the reset,
reconnect and delete paths. Whether master still has the race was **not established**.

---

## Notes (not for posting)

- First seen in the lab case `lab.host_cut`: the lab's host process (`dnv_tgt` as an NVMe-oF host:
  one bdev_nvme controller per host-facing subsystem, driven by the lab's test RPC `dnvtest_io`,
  whose source, `app/dnv_tgt/dnvtest.c`, calls no `spdk_for_each_channel()`; that no gate, concat
  or stripe bdev, the dnv modules that call it, exists in that process is the lab's design, not
  checked in that run's log) exited with rc -6 after its SIGTERM, 250 ms after `World.close` had
  detached its controller. The case had failed just before, so the process was stopped at once.
  The lab's answer: `SpdkHost.close` waits up to 15 s (`DETACH_GONE_S`) until
  `bdev_nvme_get_controllers` lists none of the controllers it detached before the process is
  stopped (`lab/dnvlab/host.py`, `close()`). SPDK's race is not worked around further (decision
  row 108 of [docs/DECISIONS.md](../DECISIONS.md); [open_questions.md](../../open_questions.md)
  A17).
- Seen twice more on the lab's host process, with that wait in place, each seconds (not 250 ms)
  after its last controller detach, both times with the same low 12 bits in the io_device's
  address (`...aa0`): in the binary of those runs (a PIE `dnv_tgt`), `g_nvme_bdev_ctrlrs` is the
  only io_device at that offset, the poll groups' io_device of `module/bdev/nvme/bdev_nvme.c`, which
  `bdev_nvme_fini_done()` unregisters (spdk-26.09 `bdev_nvme.c:727`) and which only the RPCs
  `bdev_nvme_get_io_paths` and `bdev_nvme_get_transport_statistics` iterate
  (`bdev_nvme_rpc.c:1055`, `:1800`). So the abort is one of those RPCs arriving during the
  shutdown, after the module's fini: the RPC handlers do not check that the module is finishing.
- The stack, caught on the lab's host process (debug build, ASan's `handle_abort=1`,
  `lab/dnvlab/world.py`), with the same "could not find io_device" line before it:
  `spdk_for_each_channel` (`lib/thread/thread.c:2701`) <- `rpc_bdev_nvme_get_io_paths`
  (`module/bdev/nvme/bdev_nvme_rpc.c:1800`) <- `jsonrpc_handler` (`lib/rpc/rpc.c:127`) <-
  `jsonrpc_server_handle_request` <- `spdk_jsonrpc_server_poll` <- `spdk_rpc_server_accept`
  <- `rpc_subsystem_poll_servers` (`lib/init/rpc.c:35`), on the app thread, about 50 ms after the
  application began its shutdown. The RPC came from the lab's own path sampler, which polls
  `bdev_nvme_get_io_paths` every second and, after a failed case, was left running into later
  host processes' stops; the lab now stops it before any process stops
  ([open_questions.md](../../open_questions.md) A17). So the trigger does not need a detach: any
  `bdev_nvme_get_io_paths` (or `bdev_nvme_get_transport_statistics`) that the RPC server still
  serves after `bdev_nvme_fini_done()` asserts. The steps above restate the lab's first steps;
  none of them was run on stock `spdk_tgt`.
