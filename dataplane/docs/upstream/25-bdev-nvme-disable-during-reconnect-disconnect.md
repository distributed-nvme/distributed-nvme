<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# bdev_nvme: a disable that meets a failed reset's disconnect drops the controller's references down to 0

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** bdev_nvme: `bdev_nvme_disable_controller` sent while a failed reset's disconnect is in
progress completes as a failed reset over and over in one call, dropping a reference each time,
until the controller's count reaches 0 (an assert, or a controller freed while in use)

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Master differs in `module/bdev/nvme/` (last
section).

**Component:** module/bdev/nvme

### What happens

Paths are in `spdk-26.09/module/bdev/nvme/bdev_nvme.c` unless named otherwise. The controller is
an NVMe-oF controller with `reconnect_delay_sec` set and one path (a controller of its own per
path, as in multipath mode).

1. A reset or a reconnect fails. `bdev_nvme_reset_ctrlr_complete(nvme_ctrlr, false)`
   (`:2377-2462`) clears `resetting` (`:2426`), drops the reset's reference (`:2440`), and for
   `OP_DELAYED_RECONNECT` (`bdev_nvme_check_op_after_reset()`, `:2303-2326`) starts a disconnect
   whose callback arms the delay: `nvme_ctrlr_disconnect(nvme_ctrlr,
   bdev_nvme_start_reconnect_delay_timer)` (`:2451-2453`). lib/nvme's `nvme_ctrlr_disconnect()`
   sets `is_resetting` (`spdk-26.09/lib/nvme/nvme_ctrlr.c:1776`), which stays set until the next
   reconnect attempt ends (`spdk_nvme_ctrlr_reconnect_poll_async()`, `nvme_ctrlr.c:1939`). The
   callback, which sets `reconnect_is_delayed` (`:2366`), runs once the admin queue poller sees
   the disconnect complete.
2. `bdev_nvme_disable_controller` arrives before that callback. `bdev_nvme_disable_ctrlr()`
   (`:2861-2895`) finds `resetting` and `reconnect_is_delayed` both clear, takes a reference
   (`:2879`), sets `resetting`, and sends `_bdev_nvme_disconnect_and_disable_ctrlr()`
   (`:2846-2858`) to the app thread. (When the callback runs between that check and the message,
   the message is the same, and the delay timer is armed besides.)
3. For a fabrics controller, the message destroys the qpairs and then calls
   `nvme_ctrlr_disconnect(nvme_ctrlr, bdev_nvme_disable_ctrlr_complete)` (`:2812-2820`). lib/nvme
   answers -EBUSY, as `is_resetting` is still set (`nvme_ctrlr.c:1767-1774`), and bdev_nvme's
   `nvme_ctrlr_disconnect()` takes any failure as a failed reset:
   `bdev_nvme_reset_ctrlr_complete(nvme_ctrlr, false)` (`:2272-2281`).
4. That call answers the disable's RPC with an error (`:2437`, status -1), clears `resetting`,
   drops the disable's reference (`:2440`), and picks `OP_DELAYED_RECONNECT` again: the disable
   set `reset_start_tsc` (`:2890`), so a finite `ctrlr_loss_timeout_sec` is not reached, and -1
   never is. Its `nvme_ctrlr_disconnect()` (`:2452`) gets -EBUSY the same way and calls
   `bdev_nvme_reset_ctrlr_complete(nvme_ctrlr, false)` again, at once and in the same call
   stack, which drops another reference that nothing took for it, and so on.
5. The recursion ends only when `nvme_ctrlr_put_ref()` answers 0 (`:2440-2444`). `destruct` is
   not set, so a debug build stops at `assert(nvme_ctrlr->destruct)` (`:855`); a release build
   unregisters the io_device (`:856`) and frees the controller while its bdevs and channels hold
   it and the first disconnect's callback is still to run.

In v26.09 `bdev_nvme_get_controllers` reports this window as "enabled"
(`nvme_ctrlr_get_state_str()`, `:4086`), so a client cannot see from the listing that a disable
would land in it.

### How to reproduce

By reading the code; not run. With `rpc.py`:

1. `bdev_nvme_attach_controller -b c -t tcp -a <addr> -s <port> -n <nqn> --reconnect-delay-sec 1
   --ctrlr-loss-timeout-sec -1` to a target;
2. remove the target's listener, so that every reconnect is refused at once, and disable the
   controller once (`bdev_nvme_disable_controller c`: outside the window it disables it);
3. repeat: `bdev_nvme_enable_controller c`, whose reconnect fails, so that it answers its error
   from `bdev_nvme_reset_ctrlr_complete()` (`:2437`) just before that function starts the
   disconnect for the delayed reconnect (`:2452`), then at once `bdev_nvme_disable_controller c`.
   A disable that arrives before the admin queue poller has completed that disconnect aborts a
   debug build.

As a unit test in `test/unit/lib/bdev/nvme/bdev_nvme.c/bdev_nvme_ut.c`, the file's stub of
`spdk_nvme_ctrlr_disconnect()` would first have to answer -EBUSY while a disconnect is in
progress, as lib/nvme does; it does not.

### Impact

A debug build aborts. A release build frees a controller that is still in use: its bdevs,
channels and pollers then touch freed memory, and the pending disconnect callback runs on it. The
disable's caller only sees an error answer. The window is short, but it opens after every failed
reconnect of a controller whose target is down, which is when a client most wants to disable it.

A guard in `bdev_nvme_disable_ctrlr()` that answers -EBUSY while lib/nvme's disconnect is in
progress, or a disable path that does not complete as a failed reset when its disconnect is
refused, would close it.

### Upstream master

Not established: `module/bdev/nvme/` of master differs from v26.09, and these paths were not read
there.

---

## Notes (not for posting)

- Found by reading the code, while deciding whether the CN agent may disable an unreachable path
  of a clone's source, so that a new channel to the source skips it (draft 20; the repository's
  `doc/llm/cnagent.md`, Known limits, "One unreachable path of a clone's source can stall its
  slice's IO on a thread"). It may not: dnv's agents never call `bdev_nvme_disable_controller`, so
  this defect leaves nothing in [open_questions.md](../../open_questions.md); the stall it would
  have cured is the repository's recorded limit (`doc/human/scope.md`, section 8).
- What was shown and what was read: nothing was run. The sequence is this draft's reading of
  v26.09's `bdev_nvme.c` and `lib/nvme/nvme_ctrlr.c`.
