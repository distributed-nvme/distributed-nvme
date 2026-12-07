# Re-check: Linux native NVMe multipath and connection handling

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 2: second verification (Linux host source, design attack, prior art) |
| Produced | 2026-12-04, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-verify-2-wf_1aee24e7-e82.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

Verdict words: `confirmed` = the code establishes the claim as worded; `partly_correct` = true in part, the correction says what is wrong or missing; `refuted` = the code shows otherwise; `cannot_tell` = could not be established either way. A second, independent reader produced each verdict by reading the code again and trying to refute the claim.

## What this reader read

Linux mainline tag v7.0 (its Makefile says 7.0.0). The WebFetch tool refused to return verbatim code, so I downloaded the same raw URLs (raw.githubusercontent.com/torvalds/linux/v7.0/...) with curl into <scratch>/review/verify-mpath-v7.0/ (session scratch, not kept) and read them there: drivers/nvme/host/{core.c, multipath.c, nvme.h, tcp.c, fabrics.c, fabrics.h, sysfs.c, Makefile}, include/linux/{nvme.h, blkdev.h, blk_types.h}, block/{blk-core.c, blk-flush.c, blk-mq.c, blk-mq.h, blk-settings.c, blk-sysfs.c, blk-merge.c, elevator.c, fops.c}, Documentation/admin-guide/nvme-multipath.rst. These files are byte-identical to the copies the earlier analysts left in the review folder. Cross-checks: (1) stable branch linux-7.0.y at 7.0.14 (gregkh/linux): multipath.c, fabrics.c, nvme.h identical to v7.0; core.c and tcp.c differ by one unrelated line each (<scratch>/review/verify-mpath-stable70/ (session scratch, not kept)). (2) torvalds master, which is v7.4-rc5 today (<scratch>/review/verify-mpath-master/ (session scratch, not kept)). (3) The nvme-core module installed on this machine (kernel 7.0.0-44-generic): its /sys/module/nvme_core/parameters, its strings, and objdump of three functions on a copy in <scratch>/review/verify-mpath-ubuntu/ (session scratch, not kept). (4) libnvme master src/nvme/fabrics.c. I also read the ticket spec in full. Nothing was built or run from the trees; no git, VM or libvirt state was touched.

## Verdicts

### M1: confirmed (confidence high)

**Claim as tested.** The default multipath I/O policy is "numa", not round robin; round-robin and queue-depth policies exist and must be chosen by the administrator (module parameter nvme_core.iopolicy or the subsystem's sysfs attribute). With all paths ANA optimized, the numa policy sends the IO of one NUMA node down one path.

**Correction or qualification.** No correction. Two points to carry along. (1) NVMe/TCP controllers have no NUMA node (numa_node stays NUMA_NO_NODE), so under 'numa' every node picks the same path: the first usable optimized one in list order. One CN then carries all IO of that host for the namespace and the others idle. (2) The module parameter only sets the policy of subsystems created after it is set. An existing subsystem needs its own sysfs attribute, and that setting is lost when the subsystem object is destroyed (all its controllers removed); the next connect starts from the module default again.

**Evidence.**

- `linux v7.0 drivers/nvme/host/multipath.c:74 and :97-100 (module parameter iopolicy)` (read)

  ~~~
  static int iopolicy = NVME_IOPOLICY_NUMA;
  "Default multipath I/O policy; 'numa' (default), 'round-robin' or 'queue-depth'"
  ~~~

- `linux v7.0 multipath.c nvme_numa_path() :455-463` (read)

  ~~~
  ns = srcu_dereference(head->current_path[node], &head->srcu);
  if (unlikely(!ns))
  	return __nvme_find_path(head, node);
  ~~~

- `linux v7.0 multipath.c __nvme_find_path() :321-325; core.c nvme_init_ctrl() :5096 (tcp.c never sets numa_node)` (read)

  ~~~
  if (ns->ctrl->numa_node != NUMA_NO_NODE && READ_ONCE(head->subsys->iopolicy) == NVME_IOPOLICY_NUMA) ... else distance = LOCAL_DISTANCE;
  ctrl->numa_node = NUMA_NO_NODE;
  ~~~

- `linux v7.0 multipath.c :102-105 and :1070; sysfs.c :942; core.c nvme_init_subsystem() :3236` (read)

  ~~~
  subsys->iopolicy = iopolicy;
  SUBSYS_ATTR_RW(iopolicy, S_IRUGO | S_IWUSR,
  nvme_mpath_default_iopolicy(subsys);
  ~~~

- `linux v7.0 Documentation/admin-guide/nvme-multipath.rst :30-32` (read)

  ~~~
  1. echo -n "round-robin" > /sys/module/nvme_core/parameters/iopolicy
  2. or add the "nvme_core.iopolicy=round-robin" to cmdline.
  ~~~

- `this machine, kernel 7.0.0-44-generic: /sys/module/nvme_core/parameters/iopolicy and multipath` (read)

  ~~~
  iopolicy = numa
  multipath = Y
  ~~~


### M2: partly_correct (confidence high)

**Claim as tested.** Round robin picks the next usable optimized path for each bio, so a single thread that issues one write at a time alternates over the paths.

**Correction or qualification.** The selection rule is right: for every bio that reaches the multipath node, round robin takes the next usable optimized path after the one used last. The cursor is kept per NUMA node and shared by all submitters on that node. Strict alternation of one thread's writes does not follow from this. Every bio moves the cursor, flush bios too: with exactly two paths and the write-cache flag set on the multipath node, a write-then-fsync loop sends every write down one path and every Flush down the other. A write larger than the node's IO limit is split and its pieces take different paths. After a failover the cursor is cleared and selection restarts at the first usable optimized path in list order. Other IO on the same node also shifts the sequence.

**Evidence.**

- `linux v7.0 multipath.c nvme_round_robin_path() :365-406` (read)

  ~~~
  int node = numa_node_id();
  for (ns = nvme_next_ns(head, old); ns && ns != old; ns = nvme_next_ns(head, ns)) {
  if (ns->ana_state == NVME_ANA_OPTIMIZED) { found = ns; goto out; }
  ~~~

- `linux v7.0 multipath.c nvme_ns_head_submit_bio() :523-528` (read)

  ~~~
  bio = bio_split_to_limits(bio);
  ...
  ns = nvme_find_path(head);
  ~~~

- `linux v7.0 block/blk-flush.c blkdev_issue_flush() :474-475 (a flush is an empty bio sent through the same submit path)` (read)

  ~~~
  bio_init(&bio, bdev, NULL, 0, REQ_OP_WRITE | REQ_PREFLUSH);
  return submit_bio_wait(&bio);
  ~~~

- `linux v7.0 block/blk-merge.c bio_submit_split_bioset() :113-137` (read)

  ~~~
  The original bio is modified to contain the remaining sectors and submitted.
  ...
  submit_bio_noacct_nocheck(bio, true);
  ~~~

- `linux v7.0 multipath.c nvme_failover_req() :144 and nvme_round_robin_path() :369-370` (read)

  ~~~
  nvme_mpath_clear_current_path(ns);
  if (unlikely(!old))
  	return __nvme_find_path(head, node);
  ~~~


### M3: partly_correct (confidence high)

**Claim as tested.** When no path is usable for a bio: if some controller of the subsystem may still come back (for example it is reconnecting), the bio is queued and waits; otherwise it fails. State the exact condition (nvme_available_path or its current form), and the default values and meaning of ctrl_loss_tmo, reconnect_delay and fast_io_fail_tmo for NVMe/TCP.

**Correction or qualification.** v7.0 nvme_available_path(): the bio is queued when the head disk is live and some path of this namespace sits on a controller in state LIVE, RESETTING or CONNECTING whose fast_io_fail timer has not expired; else it fails with EIO, unless the head's delayed_removal_secs is non-zero (default 0). So LIVE controllers count too: if all paths are only ANA-blocked, bios wait without limit. (v7.4-rc5 changed that.) Defaults: reconnect_delay 10 s, the wait before every reconnect attempt, also the first; ctrl_loss_tmo 600 s, used as 600/10 = 60 attempts, after which the controller is deleted (negative: retry forever; a Connect refused with DNR deletes it at once); fast_io_fail_tmo -1 = off; if set, that many seconds in CONNECTING make the controller stop counting and its requests fail.

**Evidence.**

- `linux v7.0 multipath.c nvme_available_path() :482-508` (read)

  ~~~
  if (test_bit(NVME_CTRL_FAILFAST_EXPIRED, &ns->ctrl->flags)) continue;
  case NVME_CTRL_LIVE: case NVME_CTRL_RESETTING: case NVME_CTRL_CONNECTING: return true;
  return nvme_mpath_queue_if_no_path(head);
  ~~~

- `linux v7.0 multipath.c nvme_ns_head_submit_bio() :535-544` (read)

  ~~~
  } else if (nvme_available_path(head)) {
  "no usable path - requeuing I/O\n"
  "no available path - failing I/O\n" ... bio_io_error(bio);
  ~~~

- `linux v7.0 drivers/nvme/host/fabrics.h :15-19` (read)

  ~~~
  #define NVMF_DEF_RECONNECT_DELAY	10
  #define NVMF_DEF_CTRL_LOSS_TMO		600
  #define NVMF_DEF_FAIL_FAST_TMO		-1
  ~~~

- `linux v7.0 fabrics.c nvmf_parse_options() :1084-1088 and nvmf_should_reconnect() :592-599` (read)

  ~~~
  opts->max_reconnects = DIV_ROUND_UP(ctrl_loss_tmo, opts->reconnect_delay);
  if (status > 0 && (status & NVME_STATUS_DNR)) return false;
  ctrl->nr_reconnects < ctrl->opts->max_reconnects
  ~~~

- `linux v7.0 tcp.c nvme_tcp_reconnect_or_remove() :2332-2340 (called from nvme_tcp_error_recovery_work() :2500)` (read)

  ~~~
  queue_delayed_work(nvme_wq, &to_tcp_ctrl(ctrl)->connect_work, ctrl->opts->reconnect_delay * HZ);
  } else { ... "Removing controller (%d)...\n" ... nvme_delete_ctrl(ctrl);
  ~~~

- `linux v7.0 core.c nvme_failfast_work() :188-193 and nvme_change_ctrl_state() :644-646` (read)

  ~~~
  if (nvme_ctrl_state(ctrl) != NVME_CTRL_CONNECTING) return;
  set_bit(NVME_CTRL_FAILFAST_EXPIRED, &ctrl->flags);
  nvme_kick_requeue_lists(ctrl);
  ~~~

- `linux master (v7.4-rc5) multipath.c nvme_available_path() :535-545` (read)

  ~~~
  case NVME_CTRL_LIVE:
  	if (!nvme_state_is_live(ns->ana_state) && ns->ana_state != NVME_ANA_CHANGE)
  		continue;
  ~~~

- `installed nvme-core.ko of 7.0.0-44-generic, objdump of nvme_ns_head_submit_bio (nvme_available_path inlined) at 0x136be-0x136c7` (read)

  ~~~
  mov 0x4(%rdx),%edx ; sub $0x1,%edx ; cmp $0x2,%edx ; jbe <requeue>   (state in LIVE..CONNECTING; no ANA test: same as v7.0)
  ~~~


### M4: partly_correct (confidence high)

**Claim as tested.** Linux accepts a new controller as another path to an existing namespace when: the subsystem NQN matches an existing subsystem, the controller ID is not already used in that subsystem (a duplicate cntlid is rejected), the namespace ID matches and the namespace identifiers (NGUID, EUI64, UUID) are equal, and the multi-controller capability and shared-namespace bits are set. State what happens when identifiers differ.

**Correction or qualification.** The listed conditions are right; three are missing and the consequence was not stated (v7.0 core.c). The command set identifier (CSI) must also be equal. The subsystem NQN compared is the SUBNQN field of Identify Controller. The multipath node exists only if the first controller reported the multi-controller bit and nvme_core.multipath is Y. A duplicate cntlid or a missing multi-controller bit fails the whole connect. If UUID, NGUID, EUI64 or CSI differ for the same NSID: "IDs don't match for shared namespace", the namespace is not created on the new controller, which stays connected without a path. If they change on an existing path at rescan, that path is removed. Equal IDs under another subsystem NQN are refused too. The cntlid check runs only at first connect, not at reconnect.

**Evidence.**

- `linux v7.0 core.c nvme_init_subsystem() :3245-3252 and nvme_init_subnqn() :3074-3077` (read)

  ~~~
  found = __nvme_find_get_subsystem(subsys->subnqn);
  if (!nvme_validate_cntlid(subsys, ctrl, id)) { ret = -EINVAL;
  strscpy(subsys->subnqn, id->subnqn, NVMF_NQN_SIZE);
  ~~~

- `linux v7.0 core.c nvme_validate_cntlid() :3179-3196` (read)

  ~~~
  if (nvme_state_terminal(tmp)) continue;
  "Duplicate cntlid %u with %s, subsys %s, rejecting\n"
  "Subsystem does not support multiple controllers\n"
  ~~~

- `linux v7.0 core.c nvme_init_ns_head() :4027-4038` (read)

  ~~~
  if ((!info->is_shared || !head->shared) && !list_empty(&head->list)) { ... "Duplicate unshared namespace %d\n"
  if (!nvme_ns_ids_equal(&head->ids, &info->ids)) { ... "IDs don't match for shared namespace %d\n"
  ~~~

- `linux v7.0 core.c nvme_ns_ids_equal() :1906-1912` (read)

  ~~~
  return uuid_equal(&a->uuid, &b->uuid) &&
  	memcmp(&a->nguid, &b->nguid, sizeof(a->nguid)) == 0 &&
  	memcmp(&a->eui64, &b->eui64, sizeof(a->eui64)) == 0 && a->csi == b->csi;
  ~~~

- `linux v7.0 core.c nvme_find_ns_head() :3781; nvme_alloc_ns() :4133-4134` (read)

  ~~~
  if (h->ns_id != nsid || !nvme_is_unique_nsid(ctrl, h)) continue;
  if (nvme_init_ns_head(ns, info))
  	goto out_cleanup_disk;
  ~~~

- `linux v7.0 core.c nvme_validate_ns() :4283-4298` (read)

  ~~~
  "identifiers changed for nsid %d\n"
  if (ret > 0 && (ret & NVME_STATUS_DNR))
  	nvme_ns_remove(ns);
  ~~~

- `linux v7.0 core.c nvme_init_ns_head() :3991-3997 (same IDs seen in another subsystem)` (read)

  ~~~
  if ((ns->ctrl->ops->flags & NVME_F_FABRICS) || /* !PCIe */ ...
  "ignoring nsid %d because of duplicate IDs\n"
  return ret;
  ~~~

- `linux v7.0 multipath.c nvme_mpath_alloc_disk() :738-742; core.c nvme_init_identify() :3534-3550 and nvme_check_ctrl_fabric_info() :3481-3485` (read)

  ~~~
  if (!(ctrl->subsys->cmic & NVME_CTRL_CMIC_MULTI_CTRL) || !multipath) return 0;
  if (!ctrl->identified) { ... ret = nvme_init_subsystem(ctrl, id);
  "Mismatching cntlid: Connect %u vs Identify %u, rejecting\n"
  ~~~


### M5: partly_correct (confidence high)

**Claim as tested.** ANA handling: an IO that completes with an ANA status (inaccessible, persistent loss, transition) is failed over to another path and the ANA log is read again; a namespace whose ANA state is "change" is not used until the state settles or the ANA transition time passes. Linux uses only optimized paths while one exists, and non-optimized otherwise.

**Correction or qualification.** First and last sentences hold (v7.0), with one condition: the status must not carry the DNR bit, else the IO ends with an error and is not failed over. On an ANA status the path is marked ANA-pending (unusable), the bios go back through the path selector, and the ANA log is read. Wrong part: a path in "change" is never used because time passed. If a group is still "change" 2 x ANATT seconds after the last log read, the host resets that controller ("ANATT timeout, resetting controller"), reconnects and reads the log again. The path is used again only when a log read shows optimized or non-optimized; log reads follow an ANA-change AEN, a namespace scan, an ANA error or a reconnect.

**Evidence.**

- `linux v7.0 multipath.c nvme_failover_req() :151-154` (read)

  ~~~
  if (nvme_is_ana_error(status) && ns->ctrl->ana_log_buf) {
  	set_bit(NVME_NS_ANA_PENDING, &ns->flags);
  	queue_work(nvme_wq, &ns->ctrl->ana_work);
  ~~~

- `linux v7.0 drivers/nvme/host/nvme.h nvme_is_ana_error() :767-771` (read)

  ~~~
  case NVME_SC_ANA_TRANSITION:
  case NVME_SC_ANA_INACCESSIBLE:
  case NVME_SC_ANA_PERSISTENT_LOSS: return true;
  ~~~

- `linux v7.0 core.c nvme_decide_disposition() :404-415` (read)

  ~~~
  if (blk_noretry_request(req) || (nvme_req(req)->status & NVME_STATUS_DNR) || nvme_req(req)->retries >= nvme_max_retries) return COMPLETE;
  if (nvme_is_path_error(nvme_req(req)->status) || blk_queue_dying(req->q)) return FAILOVER;
  ~~~

- `linux v7.0 multipath.c nvme_read_ana_log() :970-973` (read)

  ~~~
  if (nr_change_groups)
  	mod_timer(&ctrl->anatt_timer, ctrl->anatt * HZ * 2 + jiffies);
  else timer_delete_sync(&ctrl->anatt_timer);
  ~~~

- `linux v7.0 multipath.c nvme_anatt_timeout() :1005-1006; same call sequence seen in objdump of the installed 7.0.0-44 module` (read)

  ~~~
  dev_info(ctrl->device, "ANATT timeout, resetting controller.\n");
  nvme_reset_ctrl(ctrl);
  ~~~

- `linux v7.0 multipath.c __nvme_find_path() :327-346, nvme_queue_depth_path() :444, nvme_path_is_disabled() :305-307` (read)

  ~~~
  case NVME_ANA_OPTIMIZED: ... found = ns;  case NVME_ANA_NONOPTIMIZED: ... fallback = ns;
  if (!found) found = fallback;
  return best_opt ? best_opt : best_nonopt;
  ~~~

- `linux v7.0 core.c nvme_handle_aen_notice() :4772-4775 and nvme_scan_work() :4536-4538` (read)

  ~~~
  case NVME_AER_NOTICE_ANA: ... queue_work(nvme_wq, &ctrl->ana_work);
  /* Re-read the ANA log page to not miss updates */
  ~~~


### M6: partly_correct (confidence high)

**Claim as tested.** The host learns whether a namespace has a volatile write cache from Identify Controller (VWC bit) when it connects or rescans, and sets the block queue's write-cache flag from it; when the flag says there is no write cache, a flush request (for example from fsync) is completed by the block layer without sending an NVMe Flush command to that path.

**Correction or qualification.** The substance holds (v7.0); three points need fixing. (1) The VWC bit is read from Identify Controller only when the controller is initialized (connect, reset, reconnect). A namespace rescan re-applies the cached bit; it does not read it again. (2) The path queue gets write cache and FUA only if VWC is set and the namespace does not report "volatile write cache not present" (NSFEAT bit 5, read for NVMe 2.0+ controllers). (3) With multipath there are two queues: the multipath node inherits the flag from its paths by OR and never clears it; a flush is filtered at the node and again at the chosen path. Without the flag an empty flush ends with success in submit_bio_noacct() and FUA is dropped. With it, Flush goes to one path only.

**Evidence.**

- `linux v7.0 core.c nvme_init_identify() :3578 (the only assignment of ctrl->vwc); nvme_scan_work() :4505` (read)

  ~~~
  ctrl->vwc = id->vwc;
  ret = nvme_init_non_mdts_limits(ctrl);
  ~~~

- `linux v7.0 core.c nvme_update_ns_info_block() :2392-2395` (read)

  ~~~
  if ((ns->ctrl->vwc & NVME_CTRL_VWC_PRESENT) && !info->no_vwc)
  	lim.features |= BLK_FEAT_WRITE_CACHE | BLK_FEAT_FUA;
  else lim.features &= ~(BLK_FEAT_WRITE_CACHE | BLK_FEAT_FUA);
  ~~~

- `linux v7.0 core.c nvme_ns_info_from_id_cs_indep() :1677 and nvme_scan_ns() :4321-4324` (read)

  ~~~
  info->no_vwc = id->nsfeat & NVME_NS_VWC_NOT_PRESENT;
  if ((ctrl->cap & NVME_CAP_CRMS_CRIMS) || ... || ctrl->vs >= NVME_VS(2, 0, 0))
  ~~~

- `linux v7.0 block/blk-core.c submit_bio_noacct() :821-826` (read)

  ~~~
  if (!bdev_write_cache(bdev)) {
  	bio->bi_opf &= ~(REQ_PREFLUSH | REQ_FUA);
  	if (!bio_sectors(bio)) { status = BLK_STS_OK; goto end_io; }
  ~~~

- `linux v7.0 block/blk-flush.c blk_insert_flush() :423-431` (read)

  ~~~
  An empty flush handed down from a stacking driver may translate into nothing if the underlying device does not advertise a write-back cache.  In this case, simply complete the request.
  ~~~

- `linux v7.0 block/blk-settings.c blk_stack_limits() :799; core.c nvme_update_ns_info() :2493 and :2514` (read)

  ~~~
  t->features |= (b->features & BLK_FEAT_INHERIT_MASK);
  lim = queue_limits_start_update(ns->head->disk->queue);
  queue_limits_stack_bdev(&lim, ns->disk->part0, 0, ns->head->disk->disk_name);
  ~~~

- `linux v7.0 core.c nvme_setup_cmd() :1094-1095 and nvme_setup_flush() :820; block/fops.c blkdev_fsync() :628` (read)

  ~~~
  case REQ_OP_FLUSH: nvme_setup_flush(ns, cmd);
  cmnd->common.opcode = nvme_cmd_flush;
  error = blkdev_issue_flush(bdev);
  ~~~


### M7: confirmed (confidence high)

**Claim as tested.** The host's default keep-alive timeout for NVMe-oF is 5 seconds (NVME_DEFAULT_KATO), and a keep-alive that is not answered in time starts error recovery on that controller.

**Correction or qualification.** No correction. Precision: 5 s applies to I/O controllers when userspace passes no keep_alive_tmo (libnvme master passes none by default). The Keep Alive command is sent every KATO/2 = 2.5 s and has a request timeout of KATO; on timeout nvme_tcp_timeout() starts error recovery. A silent target is therefore noticed about 5 to 7.5 s after it stops answering. A Keep Alive that completes with an error status only stops further keep-alives; it does not start recovery by itself. The host also sends KATO = 5000 ms to the target in the Connect command.

**Evidence.**

- `linux v7.0 drivers/nvme/host/nvme.h :31` (read)

  ~~~
  #define NVME_DEFAULT_KATO	5
  ~~~

- `linux v7.0 fabrics.c nvmf_parse_options() :731 and :1080-1082; tcp.c nvme_tcp_alloc_ctrl() :2904` (read)

  ~~~
  opts->kato = 0;
  } else { if (!opts->kato) opts->kato = NVME_DEFAULT_KATO; }
  ctrl->ctrl.kato = opts->kato;
  ~~~

- `linux v7.0 core.c nvme_keep_alive_work_period() :1308 and nvme_keep_alive_work() :1399` (read)

  ~~~
  unsigned long delay = ctrl->kato * HZ / 2;
  rq->timeout = ctrl->kato * HZ;
  ~~~

- `linux v7.0 tcp.c nvme_tcp_timeout() :2671-2676; nvme_tcp_admin_mq_ops :2853` (read)

  ~~~
  nvme_tcp_error_recovery(ctrl);
  return BLK_EH_RESET_TIMER;
  .timeout	= nvme_tcp_timeout,
  ~~~

- `linux v7.0 core.c nvme_keep_alive_end_io() :1358-1362` (read)

  ~~~
  if (status) {
  	dev_err(ctrl->device, "failed nvme_keep_alive_end_io error=%d\n", status);
  	return RQ_END_IO_NONE;
  ~~~

- `linux v7.0 fabrics.c nvmf_connect_cmd_prep() :426` (read)

  ~~~
  cmd->connect.kato = cpu_to_le32(ctrl->kato * 1000);
  ~~~

- `libnvme master src/nvme/fabrics.c :698-699 (option added only when non-zero)` (read)

  ~~~
  add_int_argument(r, argstr, keep_alive_tmo,
  		 cfg->keep_alive_tmo, false) ||
  ~~~


### M8: confirmed (confidence high)

**Claim as tested.** When the target drops an established association (closes the TCP connection) and the host reconnects, the host creates new queues; commands that were outstanding on the old queues are completed with a host-side path error and failed over or retried; the host does not learn whether the target executed them.

**Correction or qualification.** No correction. Precision from v7.0: any queue's socket closing starts recovery of the whole controller. The sockets are shut down first; then in-flight commands are ended with Host Aborted Command (371h) and not-yet-sent ones with Host Pathing Error (370h). Multipath IO is handed back to the path selector at once, with no wait and no retry limit; non-multipath IO waits and is re-sent after reconnect (up to 5 retries). The first reconnect attempt starts reconnect_delay (10 s) later. Reconnect opens new TCP connections and sends Connect with controller ID FFFFh, so the target builds a new controller; the host keeps its tag set. No command-quiesce-time or cross-controller-reset code exists in v7.0 or in v7.4-rc5.

**Evidence.**

- `linux v7.0 tcp.c nvme_tcp_state_change() :1102-1108` (read)

  ~~~
  case TCP_CLOSE:
  case TCP_CLOSE_WAIT: ...
  	nvme_tcp_error_recovery(&queue->ctrl->ctrl);
  ~~~

- `linux v7.0 tcp.c nvme_tcp_error_recovery_work() :2484-2500 and nvme_tcp_teardown_io_queues() :2310-2313` (read)

  ~~~
  nvme_tcp_teardown_io_queues(ctrl, false);
  /* unquiesce to fail fast pending requests */
  nvme_tcp_stop_io_queues(ctrl); nvme_cancel_tagset(ctrl);
  ~~~

- `linux v7.0 core.c nvme_cancel_request() :530-532` (read)

  ~~~
  nvme_req(req)->status = NVME_SC_HOST_ABORTED_CMD;
  nvme_req(req)->flags |= NVME_REQ_CANCELLED;
  blk_mq_complete_request(req);
  ~~~

- `linux v7.0 include/linux/nvme.h :2216-2223; drivers/nvme/host/nvme.h nvme_is_path_error() :780` (read)

  ~~~
  NVME_SC_HOST_PATH_ERROR		= 0x370,
  NVME_SC_HOST_ABORTED_CMD	= 0x371,
  return (status & NVME_SCT_MASK) == NVME_SCT_PATH;
  ~~~

- `linux v7.0 multipath.c nvme_failover_req() :172-177` (read)

  ~~~
  blk_steal_bios(&ns->head->requeue_list, req);
  nvme_req(req)->status = 0; nvme_end_req(req);
  kblockd_schedule_work(&ns->head->requeue_work);
  ~~~

- `linux v7.0 core.c nvme_fail_nonready_command() :761-771 and nvme_decide_disposition() :412-421` (read)

  ~~~
  !blk_noretry_request(rq) && !(rq->cmd_flags & REQ_NVME_MPATH)) return BLK_STS_RESOURCE;
  return nvme_host_path_error(rq);
  return RETRY;
  ~~~

- `linux v7.0 fabrics.c nvmf_connect_admin_queue() :457 and :473; tcp.c nvme_tcp_configure_io_queues() :2171-2176` (read)

  ~~~
  data = nvmf_connect_data_prep(ctrl, 0xffff);
  ctrl->cntlid = result & 0xFFFF;
  if (new) { ret = nvme_alloc_io_tag_set(ctrl, &to_tcp_ctrl(ctrl)->tag_set,
  ~~~

- `linux v7.0 tcp.c __nvme_tcp_stop_queue() :1927; nvme_tcp_reconnect_or_remove() :2333-2336` (read)

  ~~~
  kernel_sock_shutdown(queue->sock, SHUT_RDWR);
  "Reconnecting in %d seconds...\n"
  ctrl->opts->reconnect_delay * HZ);
  ~~~

- `grep -i for cqt, ccr, fenc, 'quiesce time' over core.c, tcp.c, multipath.c, nvme.h, fabrics.c at v7.0 and at master (v7.4-rc5)` (read)

  ~~~
  no match in either tree
  ~~~


## Other findings of this reader

- Flush reaches one CN only. A flush is an empty bio that goes through the same path selector as a write (blk-flush.c:474, multipath.c:528). With round robin, exactly two paths and the write-cache flag on the multipath node, a write-then-fsync loop puts every write on one CN and every Flush on the other, so the Flush never reaches the CN that took the write. Test T8 of the ticket spec (single thread rewriting one block over both paths) would not cross paths at all if it syncs after each write. If the node has no write-cache flag, flush bios end before the driver and do not move the cursor.
- The spec's refusal status (section 11, Internal Path Error) does not guarantee 'another path'. Only ANA statuses mark the path unusable (multipath.c:151-154). For other path statuses the bio returns to the selector at once and can land on the same path again: after the cursor is cleared the selector takes the first usable optimized path in list order (multipath.c:144, 369-370, 329-332). Failover has no retry limit and no delay (the request is new each time, core.c:412-415), so a write that keeps being refused loops at full speed and never ends in an error.
- Linux tests the DNR bit before the path status (core.c:404-407). A path-related or ANA status with DNR set is returned to the caller as an IO error and is not failed over. Any status a CN sends to make the host try again must have DNR clear. A non-path status without DNR is retried on the same path up to 5 times and then reported; it is never moved to another path.
- On 7.0, if every path's controller is LIVE but no path is usable (ANA inaccessible, change or persistent loss, ANA-pending, or namespace not ready), host IO waits without any time limit and without an error. I confirmed this in the v7.0 source and in the disassembly of the installed 7.0.0-44 module. Mainline v7.4-rc5 behaves differently: a LIVE controller counts only if the path is optimized, non-optimized or change, and there is a new per-namespace fail_on_ctrl_loss attribute. Host behaviour during a CN-wide ANA block therefore depends on the host kernel version.
- Timing with default host settings. A CN that closes the connection: in-flight IO moves to another path immediately, but that path stays away at least 10 s, because the first reconnect attempt is delayed by reconnect_delay (tcp.c:2333-2336). A CN that goes silent without closing TCP: IO on that path stalls about 5 to 7.5 s until the keep-alive times out (I/O timeout itself is 30 s). A CN unreachable for 60 attempts (10 minutes or more) is deleted from the host and comes back only through a new connect from userspace.
- Under the queue-depth policy a single thread issuing one IO at a time always uses the first-listed optimized path: the selector returns the first optimized path whose in-flight count is 0 (multipath.c:440-441). Paths are mixed only under concurrency. So the three policies give three different patterns for a light sequential writer: numa = one path for the whole host on TCP, queue-depth = first path, round-robin = cycling per bio.
- Paths whose size differs from the multipath node are switched off: nvme_mpath_revalidate_paths() clears the ready flag of every path whose capacity differs from the node's (multipath.c:284-285), and the node takes the size of the path revalidated last (core.c:2524-2526). A volume resize must therefore reach all CNs, and each CN must send its own namespace-changed AEN; until then paths drop out.
- The nvme-core module installed here (7.0.0-44-generic, distro HWE build) is not byte-for-byte mainline v7.0: several messages use %u where v7.0 and 7.0.14 have %d, so it carries extra patches. I checked by disassembly that nvme_ns_head_submit_bio (with nvme_available_path inlined), nvme_numa_path and nvme_anatt_timeout have the v7.0 logic, and it has none of the v7.4 additions (no fail_on_ctrl_loss, no iopolicies attribute). I could not read the distro source (its git server returned errors). Where the opinion hinges on one exact host behaviour, test it on a lab host.
- The spec's host facts (section 18) were checked by its authors on v7.4-rc5, not on 7.0. For 7.0 I compared function bodies: nvme_decide_disposition, nvme_cancel_request, nvme_fail_nonready_command, nvme_keep_alive_work, the TCP error-recovery, timeout, reconnect and state-change functions, and the ANA timer are identical in v7.0 and master; the path selectors differ only by lock annotations. nvme_available_path differs in substance (see above). The defaults (numa, KATO 5, reconnect 10, ctrl loss 600, fail fast off) are the same in both.
- Outside my group, but read in v7.0 and relevant to the spec's 'linux' slot profile (sections 6.2, 11, E4): the CID is a 4-bit generation plus the 12-bit tag (nvme.h:650-657); the generation advances only when a completion is received (nvme.h:795-796), not when the host cancels a request. A same-path retry keeps its tag only if the path queue has no IO scheduler (blk-mq.h:362-368). Controllers with a single IO queue (one CPU, or nr_io_queues=1) default to mq-deadline (elevator.c:743-753), and then the tag can change on retry. Check queue/scheduler of the nvmeXcYnZ devices on the lab hosts.
