<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# bdev_nvme: after a failed reset, bdev_nvme_get_controllers reports "enabled" until the delayed reconnect is set

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

**Not to post as a bug report:** upstream master reports `reconnect_is_delayed` in this window
(last section). At most it is a note for whoever maintains a v26.09 branch.

---

**Title:** bdev_nvme (v26.09): after a failed reset, a controller reads "enabled" in
bdev_nvme_get_controllers until its delayed reconnect is scheduled

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Master differs (last section).

**Component:** module/bdev/nvme

### What happens

`nvme_ctrlr_get_state_str()`, the `state` of `bdev_nvme_get_controllers`
(`spdk-26.09/module/bdev/nvme/bdev_nvme.c:4085-4101`, written at `:4114`), answers in this
order: `destruct`, `spdk_nvme_ctrlr_is_failed()`, `resetting`, `reconnect_is_delayed`,
`disabled`, else "enabled".

When a reset fails and `reconnect_delay_sec` is set, `bdev_nvme_reset_ctrlr_complete()`
(`:2376-2462`) clears `resetting` (`:2426`) and, for `OP_DELAYED_RECONNECT`, starts a disconnect
whose callback sets the delay (`nvme_ctrlr_disconnect(nvme_ctrlr,
bdev_nvme_start_reconnect_delay_timer)`, `:2451-2453`). `spdk_nvme_ctrlr_disconnect()` clears the
controller's failed flag at once (`ctrlr->is_failed = false`,
`spdk-26.09/lib/nvme/nvme_ctrlr.c:1764-1779`), and the disconnect completes asynchronously: the
callback runs from the admin queue poller once the disconnect is over
(`spdk-26.09/module/bdev/nvme/bdev_nvme.c:2002-2029`). Only then does
`bdev_nvme_start_reconnect_delay_timer()` set `reconnect_is_delayed`
(`:2360-2372`, the flag at `:2366`).

Between the start of that disconnect and its callback, every flag the state reads is clear, and
`bdev_nvme_get_controllers` reports the controller as "enabled", although its last reset failed
and it is being disconnected for a delayed reconnect.

### How to reproduce

By reading the code; the window lasts until the admin queue poller sees the disconnect complete.

1. `bdev_nvme_attach_controller ... --reconnect-delay-sec 1 --ctrlr-loss-timeout-sec 30` to a TCP
   target;
2. make the target unreachable without closing the connection (for example stop the target
   process with SIGSTOP), so that a reset is started and its reconnect fails;
3. bring it back while polling `bdev_nvme_get_controllers` in a tight loop: right after a failed
   reset, a read can return `"state": "enabled"` before `"reconnect_is_delayed"`.

### Impact

A management client that waits for "enabled" before it uses the controller (for example, before
it adds the controller's namespace to a RAID or mirror and starts a resync) can act on a
controller that is just being disconnected; its first I/O then fails. No data is at risk in SPDK
itself.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `module/bdev/nvme/bdev_nvme.c`
changed. `nvme_ctrlr_get_state_str()` (`module/bdev/nvme/bdev_nvme.c:4144-4160`) tests
`nvme_ctrlr_has_sched_reconnect()` (`:1220-1225`), which is true also while
`disconnected_cb == bdev_nvme_ctrlr_register_reconnect_timer`, the disconnect that
`bdev_nvme_reset_ctrlr_complete()` starts for `OP_SCHED_RECONNECT` (`:2550-2557`). The window
above reads "reconnect_is_delayed" in master. **Changed: fixed in master** (the commit was not
identified: the clone has no history).

---

## Notes (not for posting)

- Found by the lab case `lab.leg_deadline` part (e): the lab's leg step read the controller of a DN
  that had just come back as `enabled` 1.2 s after its return, re-added the leg, and the fill
  failed at its first write; two later passes read the controller reconnecting and waited, the
  third re-added it, 3.5 s after the first re-add, the data intact. Seen once. The lab's handling:
  [docs/fullstack/FEATURE_MAP.md](../fullstack/FEATURE_MAP.md) section 5, working choice 8 of the
  leg cases; the probe stays as designed (decision row 94 of [docs/DECISIONS.md](../DECISIONS.md);
  a known limit: [open_questions.md](../../open_questions.md) B8).
- What was seen is only that the controller read `enabled` in that window; the code path above is
  this draft's reading of v26.09. The reproduction steps were not run.
- With the prototype on SPDK 27.01, this window goes away, if 27.01 keeps master's code (the
  rebase: [open_questions.md](../../open_questions.md) C13).
