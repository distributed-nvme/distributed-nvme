<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# nvme: a host's Namespace Attribute Changed notice waits for its log page on the polling thread

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** nvme: the host handles a Namespace Attribute Changed AER by polling the admin queue for
its Get Log Page (or its Identify) until `admin_timeout_ms`, on the thread that polls the admin
queue; a host connected to a target of its own process on that thread stops it for 30 s

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master's lib/nvme was not compared (last
section).

**Component:** lib/nvme (the notice is sent by lib/nvmf)

### What happens

1. A namespace of an NVMe-oF subsystem is added or removed.
   `spdk_nvmf_subsystem_remove_ns()` (`spdk-26.09/lib/nvmf/subsystem.c:2240-2297`) notes the nsid
   on each controller of the subsystem (`nvmf_subsystem_ns_changed()`, `:2203-2211`). When the
   paused subsystem resumes, `nvmf_poll_group_update_subsystem()` sends each of those controllers
   a Namespace Attribute Changed notice (`nvmf_ctrlr_async_event_ns_notice()`,
   `spdk-26.09/lib/nvmf/nvmf.c:1887-1906`).
2. An SPDK host gets the AER's completion while it processes its admin queue and calls
   `nvme_ctrlr_process_async_event_ns_attr_changed()`
   (`spdk-26.09/lib/nvme/nvme_ctrlr.c:3722-3731`). With the default options it calls
   `nvme_ctrlr_aer_get_changed_ns_log()` (`:3590-3646`), which sends Get Log Page for the Changed
   Namespace List (log id 04h, 4 KiB) with a completion callback, and then waits for it:
   `nvme_wait_for_adminq_completion(ctrlr, ctx->status, false)` (`:3638`). That function loops
   on `nvme_wait_for_completion_poll()` until the command completes or `admin_timeout_ms` passes
   (`spdk-26.09/lib/nvme/nvme.c:300-316`); the default is `NVME_MAX_ADMIN_TIMEOUT_IN_SECS`, 30 s
   (`spdk-26.09/lib/nvme/nvme_internal.h:190`, `nvme_ctrlr.c:208`). On a timeout it frees the
   event and returns, with no log line (`:3639-3642`).
3. With `disable_read_changed_ns_list_log_page` set, the same notice goes to
   `nvme_ctrlr_aer_identify_active_ns()` (`:3685-3700`), whose `nvme_ctrlr_identify_active_ns()`
   waits the same way (`:2774`).
4. The wait runs on the thread that processes the host's admin queue: in bdev_nvme, the
   controller's admin poller. Nothing else of that thread runs until the answer comes or the
   timeout passes: no other poller, no IO, no keep-alive, no RPC.

When the host and the target of the subsystem run in one process, as when an NVMe-oF target
attaches a subsystem of its own over a loopback path, the target's poll group that must answer
the Get Log Page runs on that thread too in a single-core process, so it is never answered: every
namespace change of that subsystem stops the process for 30 s. With a remote target, the host's
thread waits as long as that target takes to answer, up to 30 s when it stops answering right
after it sent the notice.

An ANA change notice does not wait: bdev_nvme turns the driver's own ANA read off
(`disable_read_ana_log_page = true`, `spdk-26.09/module/bdev/nvme/bdev_nvme.c:7012`) and reads the
ANA log page itself with a callback (`:5742-5757`).

### How to reproduce

By reading the code, and seen in an application built on v26.09 (below); not run on a stock
`spdk_tgt`. With `rpc.py` against one `spdk_tgt -m 0x1`:

1. `nvmf_create_transport -t tcp`; `bdev_malloc_create -b m0 64 4096`;
   `nvmf_create_subsystem nqn.2016-06.io.spdk:self -a`; `nvmf_subsystem_add_ns
   nqn.2016-06.io.spdk:self m0`; `nvmf_subsystem_add_listener nqn.2016-06.io.spdk:self -t tcp -a
   127.0.0.1 -s 4420`;
2. `bdev_nvme_attach_controller -b self -t tcp -a 127.0.0.1 -s 4420 -f ipv4 -n
   nqn.2016-06.io.spdk:self` (the process attaches its own subsystem);
3. `bdev_malloc_create -b m1 64 4096`; `nvmf_subsystem_add_ns nqn.2016-06.io.spdk:self m1`, then
   at once `bdev_get_bdevs`: the add answers, and `bdev_get_bdevs` answers only about 30 s later;
   the log is silent meanwhile.

In the application, a process removed a namespace of a subsystem that a bdev_nvme controller of the
same process read over the process's own listener: the process logged nothing for 30.0 s, and
when that connection went, the aborted command was `GET LOG PAGE (02) qid:0 cid:4 nsid:4294967295
cdw10:03ff0004`, the Changed Namespace List read of step 2. The same removal with no such
controller did not stop it, nor did an ANA change of that subsystem with the controller attached.

### Impact

A process that is both host and target of one subsystem stops for `admin_timeout_ms` at every
namespace change of it: its IO stalls, its other controllers' keep-alives lapse and their targets
drop them, and its RPCs wait. A host whose remote target stops answering right after a namespace
change stops the same way, for every controller on that thread.

Handling the changed-namespace log and the identify fallback without waiting would close it:
`nvme_ctrlr_aer_get_changed_ns_log_cb()` (`:3558`) already runs when the log page completes, and
could finish the event (`nvme_ctrlr_aer_handle_changed_ns_log()`) there, with the identify of the
active namespaces made asynchronous the same way (`nvme_ctrlr_identify_active_ns_async()` exists,
`:2654`, and `nvme_ctrlr_identify_active_ns()`, `:2750-2786`, only waits for it).

### Upstream master

Not established: lib/nvme of master was not read against v26.09.

---

## Notes (not for posting)

- Found by the lab's case `clone_force_delete` on the lane: a controller node that read a transfer
  of its own process through its own listener, as a clone does whose source pool has a cntlr on
  the clone's primary's node, removed that transfer's namespace and stopped for 30 s, so that the
  lease of a pool it served was lost and it was deposed.
- Kept, not fixed: the fork carries lib/blob, lib/lvol and the lvol bdev module only, not lib/nvme
  (`mk/fork.mk`). The repository's CN agent keeps every namespace change away from it: it changes
  no namespace of a subsystem while a controller of its own process reads that subsystem through
  its own listener, detaching such a path first; a transfer subsystem gets its listener and its
  hosts only once its namespace stands, and goes by its subsystem's delete, which disconnects every
  controller before it drops the namespace (`spdk-26.09/lib/nvmf/subsystem.c:564-577`), so no
  controller of any node gets this notice from a transfer (the repository's `doc/llm/cnagent.md`
  CN16 and CN17). A clone whose source is any other subsystem, another cluster's host-facing
  subsystem or a target outside dnv, still gets it whenever that target changes a namespace, and a
  target that stops answering right after stops the destination's node for up to 30 s: that is
  [open_questions.md](../../open_questions.md) B34, and a Known limit of the repository's CN agent
  (`doc/llm/cnagent.md`).
- What was shown and what was read: the 30 s stop and the aborted command were seen in the lane's
  logs of `clone_force_delete` at one slice and at four; the path through lib/nvme and lib/nvmf
  is this draft's reading of v26.09; the reproduction with `spdk_tgt` was not run.
