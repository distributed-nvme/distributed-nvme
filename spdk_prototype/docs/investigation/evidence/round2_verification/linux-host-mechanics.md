# Re-check: Linux NVMe host driver and block layer (tags, command identifiers, retries)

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

Linux mainline tag v7.0 (its Makefile says 7.0.0), fetched just now from the kernel.googlesource.com mirror of torvalds/linux. raw.githubusercontent.com answered HTTP 429 and git.kernel.org sits behind a bot check, so neither was used. Files read, saved under <scratch>/review/linux-v7.0/ (session scratch, not kept): drivers/nvme/host/{core.c,nvme.h,multipath.c,tcp.c,fabrics.c,fabrics.h}; block/{blk-mq.c,blk-mq.h,blk-mq-tag.c,blk-flush.c,elevator.c,blk-sysfs.c,genhd.c,blk-core.c}; lib/sbitmap.c; include/linux/{sbitmap.h,blk-mq.h,blkdev.h,nvme.h}. Cross-checks: the same files at stable tag v7.0.14 (the base of this machine's Ubuntu 7.0.0-44 kernel) and at master (v7.4-rc5, the tree the ticket spec cites); /boot/config-7.0.0-44-generic and /sys/module/nvme_core/parameters on this machine; SPDK 26.09 lib/nvmf in spdk-26.09 for target defaults; the ticket spec itself. Nothing was built or run from the trees. I ran one small model of the tag allocator that I wrote myself from the v7.0 code (<scratch>/review/h2-sim/sbsim.py (session scratch, not kept)); it is a model, not a measurement on a running kernel.

## Verdicts

### H1: partly_correct (confidence high)

**Claim as tested.** The command identifier Linux puts in an NVMe command is a 4-bit generation counter in the upper bits plus the 12-bit block-layer tag, and the generation counter changes for every submission of a request. So when one request is retried it keeps its tag (if it keeps its tag at all, see H3) but gets a different 16-bit CID.

**Correction or qualification.** The layout is right: bits 15-12 are the low 4 bits of a generation counter, bits 11-0 the driver tag. The counter does not change at submission. nvme_try_complete_req() adds 1 each time a completion for the request is processed (a CQE from the target, or a completion nvme-tcp raises itself). It sits in the preallocated request structure (one per tag with scheduler none) and is never reset, so it also advances between different requests that reuse a tag. A retry after an error completion from the target therefore carries the same tag (scheduler none) and generation + 1, as claimed. The counter stays unchanged when the host cancels a request (nvme_cancel_request(), timeout), when blk-mq requeues it without a completion, and always under quirk NVME_QUIRK_SKIP_CID_GEN.

**Evidence.**

- `drivers/nvme/host/nvme.h (v7.0), comment above nvme_genctr_mask()` (read)

  ~~~
   * nvme command_id is constructed as such:
   * | xxxx | xxxxxxxxxxxx |
   *   gen    request tag
  ~~~

- `drivers/nvme/host/nvme.h, nvme_cid()` (read)

  ~~~
  return nvme_cid_install_genctr(nvme_req(rq)->genctr) | rq->tag;
  ~~~

- `drivers/nvme/host/nvme.h, nvme_try_complete_req() (the only place that writes genctr, by grep over nvme.h, core.c, tcp.c, fabrics.c, multipath.c)` (read)

  ~~~
  if (!(ctrl->quirks & NVME_QUIRK_SKIP_CID_GEN))
  		rq->genctr++;
  ~~~

- `drivers/nvme/host/core.c, nvme_setup_cmd()` (read)

  ~~~
  cmd->common.command_id = nvme_cid(req);
  ~~~

- `drivers/nvme/host/core.c, nvme_cancel_request() (no genctr change on host-side cancel)` (read)

  ~~~
  nvme_req(req)->status = NVME_SC_HOST_ABORTED_CMD;
  	nvme_req(req)->flags |= NVME_REQ_CANCELLED;
  	blk_mq_complete_request(req);
  ~~~

- `block/blk-mq.c, blk_mq_rq_ctx_init() (request structure, and so the counter, belongs to the tag)` (read)

  ~~~
  struct request *rq = tags->static_rqs[tag];
  ~~~


### H2: confirmed (confidence high)

**Claim as tested.** The block layer's tag allocator (sbitmap) does not hand back a tag that was just freed: freed bits are recorded in a separate "cleared" mask and only folded back when the word looks full, so at queue depth 1 successive requests on one hardware queue walk through the tags of one sbitmap word and a given tag comes round again only after that many requests. Work out how many tags one word holds for an NVMe/TCP controller at the default queue size, and say what the per-CPU allocation hint does on free. Consequence claimed: even on a single path, at queue depth 1, the slot (queue, tag) that a write uses was last completed many writes ago, not by the previous write.

**Correction or qualification.** No correction for NVMe/TCP. Worked values: default queue_size 128 gives sqsize 127 and a tag set of 127; one tag is reserved for Connect, 126 remain; sbitmap then uses 16 bits per word: 7 words of 16 tags and one of 14. At queue depth 1 from one CPU a tag recurs every 16 commands on that queue (14 in the last word), the full 16-bit CID every 256. On free, the hint of the CPU that allocated the request is set to the freed tag. The next allocation uses the hint only to choose the word and searches from bit 0; the freed bit is still set, so the next tag is taken. Limit of scope: the batched free path (used by nvme-pci, not nvme-tcp) clears bits at once.

**Evidence.**

- `include/linux/sbitmap.h, sbitmap_deferred_clear_bit(); called from lib/sbitmap.c sbitmap_queue_clear()` (read)

  ~~~
  unsigned long *addr = &sb->map[SB_NR_TO_INDEX(sb, bitnr)].cleared;
  
  	set_bit(SB_NR_TO_BIT(sb, bitnr), addr);
  ~~~

- `lib/sbitmap.c, sbitmap_find_bit_in_word() (cleared mask is folded only after the word search fails)` (read)

  ~~~
  if (nr != -1)
  			break;
  		if (!sbitmap_deferred_clear(map, depth, alloc_hint, wrap))
  ~~~

- `lib/sbitmap.c, __sbitmap_get() (hint only picks the word when not round robin)` (read)

  ~~~
  if (sb->round_robin)
  		alloc_hint = SB_NR_TO_BIT(sb, alloc_hint);
  	else
  		alloc_hint = 0;
  ~~~

- `lib/sbitmap.c, sbitmap_update_cpu_hint(), called at the end of sbitmap_queue_clear(sbq, nr, cpu); block/blk-mq-tag.c blk_mq_put_tag() passes ctx->cpu` (read)

  ~~~
  if (likely(!sb->round_robin && tag < sb->depth))
  		data_race(*per_cpu_ptr(sb->alloc_hint, cpu) = tag);
  ~~~

- `include/linux/sbitmap.h, sbitmap_calculate_shift() (depth 126 gives shift 4)` (read)

  ~~~
  if (depth >= 4) {
  		while ((4U << shift) > depth)
  			shift--;
  ~~~

- `drivers/nvme/host/core.c, nvme_alloc_io_tag_set(); drivers/nvme/host/tcp.c nvme_tcp_alloc_ctrl() has 'ctrl->ctrl.sqsize = opts->queue_size - 1;'; fabrics.h has '#define NVMF_DEF_QUEUE_SIZE 128'` (read)

  ~~~
  set->queue_depth = min_t(unsigned, ctrl->sqsize, BLK_MQ_MAX_DEPTH - 1);
  ...
  		set->reserved_tags = 1;
  ~~~

- `block/blk-mq-tag.c, blk_mq_init_tags() (nvme sets no BLK_MQ_F_TAG_RR)` (read)

  ~~~
  unsigned int depth = total_tags - reserved_tags;
  	bool round_robin = flags & BLK_MQ_F_TAG_RR;
  ~~~

- `lib/sbitmap.c, sbitmap_queue_clear_batch() (the exception; drivers/nvme/host/tcp.c has no batch completion call, only an unused iob parameter in nvme_tcp_poll())` (read)

  ~~~
  /* since we're clearing a batch, skip the deferred map */
  ~~~

- `SPDK 26.09 lib/nvmf/ctrlr.c and lib/nvmf/tcp.c (target does not clamp the default: MQES 127, MAXCMD 128)` (read)

  ~~~
  ctrlr->vcprop.cap.bits.mqes = transport->opts.max_queue_depth -
  				      1; /* max queue depth */
  #define SPDK_NVMF_TCP_DEFAULT_MAX_IO_QUEUE_DEPTH 128
  ~~~

- `Output of my own model of the v7.0 allocator, scratchpad/review/h2-sim/sbsim.py` (read)

  ~~~
  depth 126 bits/word 16 words 8 last word bits 14
  depth 126: set of QD1 reuse distances over 200 seeds: [14, 16]
  ~~~


### H3: confirmed (confidence high)

**Claim as tested.** For a command that completes with a retryable status that is not path-related and has no Do Not Retry bit (for example Command Interrupted, generic 21h), Linux retries the same request up to nvme_core.max_retries times (default 5); the retry is a requeue of the same request on the same path; with the "none" I/O scheduler the request keeps its driver tag across the requeue, so the retry uses the same hardware queue and the same tag; the delay before the retry comes from the CRD field of the completion and the controller's CRDT values (zero delay when CRD is 0); Linux enables Advanced Command Retry only when the controller reports a non-zero CRDT1.

**Correction or qualification.** No correction. Details: the retry rule does not look at ACRE; any status without DNR that is not path-related is retried. Default 5 retries means at most 6 transmissions. Requests with a fail-fast flag (passthrough ioctls, readahead) are not retried. The delay is CRDT[CRD-1] x 100 ms and is applied by re-arming one requeue timer per path device, so a later retry with CRD 0 on the same device also releases earlier requests that were still waiting.

**Evidence.**

- `drivers/nvme/host/core.c, module parameter (this machine, kernel 7.0.0-44: /sys/module/nvme_core/parameters/max_retries reads 5)` (read)

  ~~~
  static u8 nvme_max_retries = 5;
  module_param_named(max_retries, nvme_max_retries, byte, 0644);
  ~~~

- `drivers/nvme/host/core.c, nvme_decide_disposition()` (read)

  ~~~
  if (blk_noretry_request(req) ||
  	    (nvme_req(req)->status & NVME_STATUS_DNR) ||
  	    nvme_req(req)->retries >= nvme_max_retries)
  ~~~

- `drivers/nvme/host/core.c, nvme_retry_req() (delay)` (read)

  ~~~
  crd = (nvme_req(req)->status & NVME_STATUS_CRD) >> 11;
  	if (crd)
  		delay = nvme_req(req)->ctrl->crdt[crd - 1] * 100;
  ~~~

- `drivers/nvme/host/core.c, nvme_retry_req() (requeue on the same request queue)` (read)

  ~~~
  nvme_req(req)->retries++;
  	blk_mq_requeue_request(req, false);
  	blk_mq_delay_kick_requeue_list(req->q, delay);
  ~~~

- `block/blk-mq.h, blk_mq_put_driver_tag(), called by __blk_mq_requeue_request() (no scheduler: internal_tag is BLK_MQ_NO_TAG, tag kept)` (read)

  ~~~
  if (rq->tag == BLK_MQ_NO_TAG || rq->internal_tag == BLK_MQ_NO_TAG)
  		return;
  ~~~

- `block/blk-mq.c, blk_mq_requeue_work() and blk_mq_request_bypass_insert() (nvme sets RQF_DONTPREP; request goes back to its own hctx)` (read)

  ~~~
  if (rq->rq_flags & RQF_DONTPREP)
  			blk_mq_request_bypass_insert(rq, 0);
  ...	struct blk_mq_hw_ctx *hctx = rq->mq_hctx;
  ~~~

- `drivers/nvme/host/core.c, nvme_configure_host_options()` (read)

  ~~~
  /* Don't bother enabling the feature if retry delay is not reported */
  	if (ctrl->crdt[0])
  		acre = NVME_ENABLE_ACRE;
  ~~~


### H4: partly_correct (confidence high)

**Claim as tested.** For a completion with a path-related status (status code type 3h), on a multipath namespace, Linux does not retry the request on the same path: it moves the bios back to the multipath head's requeue list, completes the request, and resubmits the bios at once through the path selector, which creates a new request with a new tag on whatever path is chosen. This is not counted against max_retries and has no delay, so an error that every path keeps returning makes the IO loop without limit.

**Correction or qualification.** Failover needs the first test of nvme_decide_disposition() to pass: no DNR bit, no fail-fast flag, retry count below max_retries. A path-related status with DNR set is not failed over; the I/O ends with an error. Otherwise the claim is right: the bios go to the head's requeue list, the request is ended, a kblockd work resubmits them at once through the path selector as a new request with a new tag; CRD is ignored, nothing is counted, there is no loop limit. The selector does not avoid the path that returned the error. Only an ANA status (path disabled until the ANA log is re-read) or a controller that is not live removes a path, so the bio can return to the same path, and with one path it always does.

**Evidence.**

- `drivers/nvme/host/core.c, nvme_decide_disposition() (this test comes after the DNR / fail-fast / max_retries test quoted under H3)` (read)

  ~~~
  if (req->cmd_flags & REQ_NVME_MPATH) {
  		if (nvme_is_path_error(nvme_req(req)->status) ||
  		    blk_queue_dying(req->q))
  ~~~

- `drivers/nvme/host/nvme.h, nvme_is_path_error()` (read)

  ~~~
  return (status & NVME_SCT_MASK) == NVME_SCT_PATH;
  ~~~

- `drivers/nvme/host/multipath.c, nvme_failover_req()` (read)

  ~~~
  blk_steal_bios(&ns->head->requeue_list, req);
  ...	nvme_req(req)->status = 0;
  	nvme_end_req(req);
  	kblockd_schedule_work(&ns->head->requeue_work);
  ~~~

- `drivers/nvme/host/multipath.c, nvme_requeue_work() and nvme_ns_head_submit_bio()` (read)

  ~~~
  submit_bio_noacct(bio);
  ...	ns = nvme_find_path(head);
  ~~~

- `drivers/nvme/host/multipath.c, nvme_path_is_disabled() (the only reasons a path is skipped)` (read)

  ~~~
  if (state != NVME_CTRL_LIVE && state != NVME_CTRL_DELETING)
  		return true;
  	if (test_bit(NVME_NS_ANA_PENDING, &ns->flags) ||
  ~~~

- `drivers/nvme/host/multipath.c, nvme_round_robin_path() (single path: same path again)` (read)

  ~~~
  if (list_is_singular(&head->list)) {
  		if (nvme_path_is_disabled(old))
  			return NULL;
  		return old;
  ~~~

- `drivers/nvme/host/multipath.c, nvme_failover_req() (ANA case only)` (read)

  ~~~
  if (nvme_is_ana_error(status) && ns->ctrl->ana_log_buf) {
  		set_bit(NVME_NS_ANA_PENDING, &ns->flags);
  		queue_work(nvme_wq, &ns->ctrl->ana_work);
  ~~~


### H5: confirmed (confidence high)

**Claim as tested.** When a command times out on NVMe/TCP, Linux does not send an NVMe Abort; it starts error recovery, tears the controller's queues down, and the outstanding requests are failed over to another path and resubmitted at once. Mainline has no wait for the old path to quiesce (no Command Quiesce Time or similar hold from NVMe TP4129 / TP8028).

**Correction or qualification.** No correction. Details: the handler starts recovery only while the controller is LIVE; in other states it stops that queue and completes the request with Host Aborted Command. Recovery covers the admin queue and all I/O queues of the controller: sockets are shut down first, then every in-flight request is cancelled with Host Aborted Command (path-related), which multipath fails over at once. With no other usable path the bios wait on the head's requeue list. Default I/O timeout is 30 s. I found no Abort command in the TCP or fabrics code and no CQT, CCR or fencing code in the host driver at v7.0, v7.0.14 or v7.4-rc5.

**Evidence.**

- `drivers/nvme/host/tcp.c, nvme_tcp_timeout()` (read)

  ~~~
  nvme_tcp_error_recovery(ctrl);
  	return BLK_EH_RESET_TIMER;
  ~~~

- `drivers/nvme/host/tcp.c, nvme_tcp_error_recovery_work()` (read)

  ~~~
  nvme_tcp_teardown_io_queues(ctrl, false);
  	/* unquiesce to fail fast pending requests */
  	nvme_unquiesce_io_queues(ctrl);
  ~~~

- `drivers/nvme/host/tcp.c, nvme_tcp_teardown_io_queues() (stop queues = kernel_sock_shutdown(SHUT_RDWR) in __nvme_tcp_stop_queue(), before the cancel)` (read)

  ~~~
  nvme_sync_io_queues(ctrl);
  	nvme_tcp_stop_io_queues(ctrl);
  	nvme_cancel_tagset(ctrl);
  ~~~

- `drivers/nvme/host/core.c, nvme_cancel_request(); include/linux/nvme.h has NVME_SC_HOST_ABORTED_CMD = 0x371 (status type 3h)` (read)

  ~~~
  nvme_req(req)->status = NVME_SC_HOST_ABORTED_CMD;
  ~~~

- `grep -i for 'cqt', 'fencing', 'ccr', 'quiesce time', 'TP4129', 'TP8028' in core.c, nvme.h, tcp.c, fabrics.c, multipath.c and include/linux/nvme.h at v7.0 and at master (v7.4-rc5); grep -i 'abort' in tcp.c and fabrics.c` (read)

  ~~~
  no match for the first group; for 'abort' only fabrics.h:208 (status NVME_SC_HOST_ABORTED_CMD) and a comment in tcp.c
  ~~~

- `drivers/nvme/host/core.c, module parameter (this machine: /sys/module/nvme_core/parameters/io_timeout reads 30)` (read)

  ~~~
  unsigned int nvme_io_timeout = 30;
  module_param_named(io_timeout, nvme_io_timeout, uint, 0644);
  ~~~


### H6: confirmed (confidence high)

**Claim as tested.** Which I/O scheduler an NVMe path device gets by default: "none" when the device has more than one hardware queue, and mq-deadline when it has exactly one. (Relevance: with a scheduler a requeued request gives its driver tag back, so the retry of H3 would land on another tag.)

**Correction or qualification.** No correction. Conditions in elevator_set_default(): mq-deadline must be built in or loaded (CONFIG_MQ_IOSCHED_DEADLINE=y on the Ubuntu 7.0.0-44 kernel of this machine) and the tag set must not have BLK_MQ_F_NO_SCHED_BY_DEFAULT (the NVMe host driver does not set it). The count is the controller's total number of I/O queues. The rule also applies to the hidden per-path devices under a multipath head. NVMe/TCP asks for one I/O queue per online CPU by default, so a 1-CPU host, or a connect with nr_io_queues=1, gets mq-deadline on the path device; the retry of H3 then takes a new driver tag.

**Evidence.**

- `block/elevator.c, elevator_set_default() (ctx.name is "mq-deadline")` (read)

  ~~~
  if ((q->nr_hw_queues == 1 ||
  			blk_mq_is_shared_tags(q->tag_set->flags))) {
  		err = elevator_change(q, &ctx);
  ~~~

- `block/elevator.c, elevator_set_default()` (read)

  ~~~
  if (q->tag_set->flags & BLK_MQ_F_NO_SCHED_BY_DEFAULT)
  		return;
  ~~~

- `block/blk-sysfs.c, blk_register_queue(); block/genhd.c __add_disk() calls blk_register_queue(disk) outside the GENHD_FL_HIDDEN tests` (read)

  ~~~
  if (queue_is_mq(q))
  		elevator_set_default(q);
  ~~~

- `drivers/nvme/host/fabrics.c, nvmf_parse_options() defaults; core.c nvme_alloc_io_tag_set() has 'set->nr_hw_queues = ctrl->queue_count - 1;'` (read)

  ~~~
  opts->queue_size = NVMF_DEF_QUEUE_SIZE;
  	opts->nr_io_queues = num_online_cpus();
  ~~~

- `block/blk-mq.h, __blk_mq_put_driver_tag() (with a scheduler the requeue gives the driver tag back); block/blk-mq.c __blk_mq_alloc_driver_tag() takes a new one with __sbitmap_queue_get()` (read)

  ~~~
  blk_mq_put_tag(hctx->tags, rq->mq_ctx, rq->tag);
  	rq->tag = BLK_MQ_NO_TAG;
  ~~~

- `/boot/config-7.0.0-44-generic on this machine; grep for 'elevator', 'NO_SCHED', 'scheduler' in nvme core.c, multipath.c, tcp.c finds nothing` (read)

  ~~~
  CONFIG_MQ_IOSCHED_DEADLINE=y
  ~~~


### H7: partly_correct (confidence high)

**Claim as tested.** For a retryable non-path error on a multipath namespace, is the retry of H3 really on the same path, or can the multipath code send it elsewhere? Read nvme_decide_disposition(), nvme_retry_req(), nvme_failover_req() and nvme_complete_rq() and state the exact rules, including what a status with the DNR bit does, what "Command Interrupted" maps to, and what error the application finally sees after the retries are used up.

**Correction or qualification.** Order of tests in nvme_decide_disposition(): (1) status 0: done. (2) Fail-fast flag, DNR bit, or retries >= max_retries: complete with error; DNR therefore stops both retry and failover, even for path-related statuses. (3) Authentication required: re-authenticate and retry. (4) Multipath bio: path-related status or dying queue: failover; anything else: retry on the same path queue (same request; same tag with scheduler none). (5) Non-multipath: dying queue: error; else retry. The retried request still leaves its path if the controller is not ready when it is dispatched again (it becomes Host Path Error and is failed over) or if a later attempt returns a path-related status. Command Interrupted is generic, so it is retried; when retries run out it maps to BLK_STS_TARGET, errno EREMOTEIO, not EIO.

**Evidence.**

- `drivers/nvme/host/core.c, nvme_decide_disposition() (end of function)` (read)

  ~~~
  } else {
  		if (blk_queue_dying(req->q))
  			return COMPLETE;
  	}
  
  	return RETRY;
  ~~~

- `drivers/nvme/host/core.c, nvme_complete_rq()` (read)

  ~~~
  case RETRY:
  		nvme_retry_req(req);
  		return;
  	case FAILOVER:
  		nvme_failover_req(req);
  ~~~

- `drivers/nvme/host/core.c, nvme_error_status(); include/linux/nvme.h has NVME_SC_CMD_INTERRUPTED = 0x21` (read)

  ~~~
  case NVME_SC_LBA_RANGE:
  	case NVME_SC_CMD_INTERRUPTED:
  	case NVME_SC_NS_NOT_READY:
  		return BLK_STS_TARGET;
  ~~~

- `block/blk-core.c, blk_errors[]` (read)

  ~~~
  [BLK_STS_TARGET]	= { -EREMOTEIO,	"critical target" },
  ...
  	[BLK_STS_IOERR]		= { -EIO,	"I/O" },
  ~~~

- `drivers/nvme/host/core.c, nvme_fail_nonready_command() (called from nvme_tcp_queue_rq() when nvme_check_ready() fails)` (read)

  ~~~
  !blk_noretry_request(rq) && !(rq->cmd_flags & REQ_NVME_MPATH))
  		return BLK_STS_RESOURCE;
  ...	return nvme_host_path_error(rq);
  ~~~

- `drivers/nvme/host/core.c, nvme_host_path_error()` (read)

  ~~~
  nvme_req(req)->status = NVME_SC_HOST_PATH_ERROR;
  	blk_mq_set_request_complete(req);
  	nvme_complete_rq(req);
  ~~~

- `include/linux/blkdev.h, blk_noretry_request(); block/blk-mq.c blk_mq_bio_to_request() sets REQ_FAILFAST_MASK for REQ_RAHEAD; core.c nvme_init_request() sets REQ_FAILFAST_DRIVER for passthrough` (read)

  ~~~
  #define blk_noretry_request(rq) \
  	((rq)->cmd_flags & (REQ_FAILFAST_DEV|REQ_FAILFAST_TRANSPORT| \
  			     REQ_FAILFAST_DRIVER))
  ~~~


## Other findings of this reader

- Kernel versions: the Ubuntu 7.0.0-44 headers on this machine say 7.0.14. I compared the files I used between v7.0, stable v7.0.14 and master (v7.4-rc5, the tree the ticket spec cites). nvme.h, multipath.c, fabrics.c, sbitmap.c, sbitmap.h, blk-mq-tag.c, blk-mq.h, elevator.c, blk-flush.c and genhd.c are byte-identical in v7.0.14; core.c, tcp.c, blk-mq.c and blk-sysfs.c differ only in unrelated lines. In v7.4-rc5 the functions quoted here have the same logic (counters and annotations were added). Ubuntu-only patches could not be checked: there is no kernel source on this machine.
- Ticket age. Spec section 6.2 says the linux slot key gives 'Fresh tickets on Linux' and section 10.4 says 'a ticket is normally milliseconds old'. The tag allocator does not support this. With the 12-bit key, the slot a command lands on was last completed 16 commands earlier on that CPU's queue of that path (times the number of paths under round robin). A slot that is not revisited keeps its old value, or the Connect-time start ticket, for any length of time: at low queue depth a CPU uses only one 16-tag word out of 126 tags. With the full 16-bit key the distance is 256 commands. For a low-queue-depth workload that rewrites blocks, a first refusal is the normal case, not a rare one.
- Derived from H2, H3, H6 and the spec's admission rule; not tested. Case: one thread rewriting one block, linux key, refusal as Command Interrupted with CRD 0. With scheduler none every write needs two transmissions: the refusal refreshes the slot and the retry reuses the same tag. With mq-deadline (the default when the path device has exactly one I/O queue) every retry takes the next tag, whose slot is stale: after one accepted write the next 15 commands on that queue are refused, and with 6 transmissions per write about two of three writes end as EREMOTEIO. Spec section 11 ('the host's retry finds a fresh ticket') therefore needs 'scheduler none on every path device' as a stated host requirement. This conflicts with 'no change on A'.
- Refusal as Internal Path Error (spec section 11, row 'Otherwise'): Linux resubmits the bio as a new request on the next tag, on a path the selector chooses, which can be the path that just refused it. It does not reuse the slot that the refusal refreshed, there is no delay and no limit. By my reading a rewrite then needs roughly 16 immediate round trips per path queue before it lands on a refreshed slot. The spec's words 'Linux multipath resubmits on another path' are too strong.
- DNR: Linux tests the DNR bit before it looks at the status type. Any status that reaches the host with DNR set, including path-related and ANA statuses, ends the I/O with an error at once, with no retry and no failover.
- Error seen by the application: Command Interrupted after exhausted retries is BLK_STS_TARGET, errno EREMOTEIO; most other statuses give EIO. From memory, not read now: ext4 and XFS shut the file system down or go read-only after a failed journal write, so the spec's 'I/O errors are acceptable in rare cases' has a high price on such hosts.
- Round robin is not the default path policy. multipath.c has 'static int iopolicy = NVME_IOPOLICY_NUMA;' and this machine shows nvme_core.iopolicy = numa. Each host must be switched to round-robin (module parameter or the subsystem's sysfs file) for the plan's assumption to hold. max_retries is one module-wide parameter that applies to every NVMe device of a host, local disks included.
- A point in favour of the design: with scheduler none, the Flush that the block layer issues for a write carrying PREFLUSH borrows that write's tag (block/blk-flush.c, blk_kick_flush(): 'flush_rq->tag = first_rq->tag;'). The write that follows therefore uses a slot completed a moment earlier by its own Flush and gets a fresh ticket. Journal commit writes benefit from this; ordinary writes do not.
- Premise of the linux slot key ('a tag is reused only after the target completed the earlier command on it'): true in every path I read except one. After a send error nvme_tcp_try_send() fails the request locally with Host Path Error (nvme_tcp_fail_request()), which frees the tag, and does not itself stop the queue. In practice a send error means the socket is dead, so I rate this theoretical, but the code does not enforce it.
- Files I created, all under the allowed notes folder: <scratch>/review/linux-v7.0/ (session scratch, not kept) (v7.0 sources), <scratch>/review/linux-v7.0.14-check/ (session scratch, not kept) and <scratch>/review/linux-master-check/ (session scratch, not kept) (comparison copies), <scratch>/review/h2-sim/sbsim.py (session scratch, not kept) (my allocator model). Two older folders there (linux-host-mechanics-kernel-v7.0, linux-host-multipath-src) hold the same v7.0 files byte for byte.
