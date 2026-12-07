# The ticket design and multi-active: refusals, retries, latency, host behaviour

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 1: context and design analysis |
| Produced | 2026-12-03, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-context-wf_949e6d11-227.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |
| Note | This is about serving one volume from several controller nodes at once. The author set that aside on 2026-12-04; the analysis is kept for when it is taken up again. |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The reader's summary

The ticket scheme's cost falls on the most latency-sensitive IO. With three optimized paths and round robin, a sync rewrite of one block (a database log's tail block) is refused once on every write, on relays and on the owner; the section 6.3 sources do not change that on an idle system. It recovers cleanly in one configuration only: Linux slot profile, ACRE status with CRD forced to 0, no I/O scheduler on the host. Then every such write costs two round trips. The mandated default profile (standard) ends in IO errors, and the path-error status in refusal storms. Random and sequential writes that do not revisit a block are almost never refused.

The layout: two thirds of all IO takes a relay hop (+33 % CPU per write, +67 % per read, one more round trip). One deep-queue volume gains at most about 2x over one node; the same nodes with one primary per volume carry more in total. Multi-active does not remove the failover pause, because every volume needs every slice owner, and the spec's epoch rule makes all other nodes drop all hosts when one owner restarts. With stock raid0 and bdev_retry_count = 0 a relay can neither pass the refusal status nor hold IO, so an owner outage surfaces as host IO errors.

Limits of this analysis: no Linux source is on this machine, so host behaviour is from memory plus kernel header comments. Refusal rates come from my own model, not a measurement. A short host test would settle them.

## Issues

### TL-01. A sync rewrite of the same block is refused once on every write

**Severity:** major. **Kind:** performance. **Basis:** `inferred_from_source`.

**Analysis.** With round robin over P >= 2 paths the slot ticket on the next path dates from at least P writes back, so it predates the previous write and the owner refuses (the spec forbids using the value at arrival). Linux also does not hand back the tag it just freed: a freed tag returns only when its bitmap word is exhausted (16 tags at the default queue size, 64 for large queues), so even one path refuses. My model: 99.97 % of first attempts refused, 2.00 attempts per write; 380 us per write against 200 us for a single primary (assumed delays). This is the commit path of databases that rewrite the log's tail block. Writes that do not return to a block within about 16 x CPUs x paths writes are not refused.

**Fix, rule or lesson.** Treat it as a fixed cost of two optimized paths per namespace, or avoid cross-path alternation: one optimized path per volume. If multi-active stays: queue-depth policy plus the ACK source (0 % in the model). Measure with count_only on real commit workloads first.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 241

  ~~~
  The ticket of a command MUST come from the slot table (or an enabled source from section 6.3). It MUST NOT be "the current value at arrival".
  ~~~

- `/usr/src/linux-hwe-7.0-headers-7.0.0-44/include/linux/sbitmap.h` lines 312-315

  ~~~
  sets the corresponding bit in the ->cleared mask instead. Paired with the caller doing sbitmap_deferred_clear() if a given index is full
  ~~~

- `scratchpad/review/ticket-liveness.md` lines section 2.1

  ~~~
  3 paths RR, linux, ACRE | 99.97 % | 2.00 | 0 | 380 us avg (2632 IOPS)
  ~~~


### TL-02. The standard profile, the mandated default, turns rewrites into IO errors on Linux

**Severity:** major. **Kind:** availability. **Basis:** `inferred_from_source`.

**Analysis.** Linux changes the 4-bit generation at each completion, so the retry of a refused write carries another 16-bit CID and finds an older or never-used slot. The spec's example E4 already ends in an IO error. In my model the QD1 rewrite loop loses 99 % of its writes; uniform random writes over 100 000 blocks lose 0.47 %; 16 threads on 4096 hot blocks lose 39 %. Ticket age is 16 times the linux profile's (256 against 16 writes at one CPU). For dnv, whose hosts are Linux, the default is safe but not usable. Only the ACK source rescues it in the model, and that source is Linux-only too.

**Fix, rule or lesson.** For dnv: use the linux profile for every host identified as Linux; give a host on the standard profile one optimized path only, never multi-active.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 120

  ~~~
  The profile is chosen per host NQN. It MUST default to `standard`.
  ~~~

- `new-repo/ticket-admission-spec.md` lines 460

  ~~~
  Different 16-bit key, old ticket, refused again. After 5 retries A reports an I/O error. Data stays correct.
  ~~~


### TL-03. Internal Path Error as the refusal status causes refusal storms with no bound

**Severity:** major. **Kind:** performance. **Basis:** `from_memory_unverified`.

**Analysis.** On a path-related status Linux ends the request, requeues the bio at the multipath head and submits it again with a new tag, on a path the selector picks again (after the clear, the first usable path; it can be the same one). The retry almost never lands on the slot the refusal refreshed. Model: 17 attempts per rewrite at queue size 128, 65 at queue size 1024, 257 with the standard profile; 16 threads on 256 hot blocks need 7.4 attempts per write with p99 8 ms. There is no retry limit and no delay, so a cause that persists loops at round-trip pace. The spec's "resubmits on another path" hides this. Linux mechanics here are from memory.

**Fix, rule or lesson.** Never use a path-error status for ticket refusals in multi-active. Require ACRE (CRDT1 != 0 and the host enabling it) before a host gets more than one optimized path.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 369

  ~~~
  Linux multipath resubmits on another path; not counted against the retry limit (verified).
  ~~~

- `scratchpad/review/ticket-liveness.md` lines section 2.1

  ~~~
  3 paths RR, linux, Internal Path Error | 99.97 % | 17.0 | 0 | 1860 us (538 IOPS)
  ~~~


### TL-04. The ACRE retry is fragile: forced CRD, same-tag assumption, five tries

**Severity:** major. **Kind:** availability. **Basis:** `from_memory_unverified`.

**Analysis.** The good case (retry on the same queue and tag, accepted) needs three things. (1) An SPDK patch: the target sets CRD = 1 on every non-DNR error when ACRE is on, so each refusal would cost CRDT1 x 100 ms. (2) No I/O scheduler on the host's path device: with one, the requeue frees the driver tag and the retry takes the next tag (model: 86 % of rewrites end as errors). A single hardware queue gets mq-deadline by default, I believe. (3) Fewer than six refusals in a row: 4 writers on one block lose 17.6 % of writes, 8 lose 45 %; a stale epoch or an unreachable owner mapped to this status burns six tries in a millisecond. A failed journal or log write can take a file system offline.

**Fix, rule or lesson.** Per-status CRD override: CRD 0 for ticket refusals only; a CRD index with a CRDT of seconds for waits (owner down, parked too long). Test one-queue hosts and schedulers. Consider a higher nvme_core.max_retries on managed hosts.

**Evidence.**

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5490-5491

  ~~~
  if (rsp->status.dnr == 0 && qpair->ctrlr->acre_enabled) {
  	rsp->status.crd = 1;
  ~~~

- `/sys/module/nvme_core/parameters/max_retries` lines 1

  ~~~
  5
  ~~~

- `/usr/src/linux-hwe-7.0-headers-7.0.0-44/include/linux/blk-mq.h` lines 705-709

  ~~~
  Select 'none' during queue registration in case of a single hwq or shared hwqs instead of 'mq-deadline'.
  ~~~


### TL-05. On a relay the optional sources are capped by last_seen; they do not help the idle rewrite loop

**Severity:** moderate. **Kind:** spec_gap. **Basis:** `inferred_from_source`.

**Analysis.** On a relay the sampled value is last_seen, which moves only when the relay hears from the owner. 4 KiB writes are in-capsule, so no R2T exists. The ACK source finds the same old completion on that connection. Model, QD1 rewrite: with ACK 100 % still refused on relays; with R2T-sized writes only the direct third passes. With heavy background IO through the relay, R2T leaves about 1 % on relays; ACK helps only if the same host connection carries other IO. Valid fresher proofs: the relay reads the owner's counter BEFORE it sends the R2T (0 % in the model), or the refusal itself. A value learned after an in-capsule command arrived is not valid. The ACK source needs TCP_INFO, which SPDK's sock layer does not expose.

**Fix, rule or lesson.** Add 'sync before R2T' as a relay source. State in the spec that relay sources are bounded by last_seen. Say plainly that for in-capsule writes one extra round trip on the same path is unavoidable with an unchanged host.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 152

  ~~~
  | current value | On B: `(B.epoch, B.counter)`. On C: `C.last_seen`. |
  ~~~

- `spdk-26.09/lib/nvmf/tcp.c` lines 44

  ~~~
  #define SPDK_NVMF_TCP_DEFAULT_IN_CAPSULE_DATA_SIZE 4096
  ~~~

- `spdk-26.09/lib/nvmf/tcp.c` lines 3145

  ~~~
  /* No need to send r2t, contained in the capsuled data */
  ~~~


### TL-06. Through raid0 the relay loses the ticket, the refusal status and the owner's counter

**Severity:** critical. **Kind:** spec_gap. **Basis:** `verified_in_source`.

**Analysis.** The spec's relay forwards the raw command with the subsystem passthrough option. In the plan a raid0 sits between the target and bdev_nvme on every node. SPDK's raid supports only READ, WRITE, FLUSH, RESET and UNMAP, and raid0 completes the parent with SUCCESS or FAILED only. So the ticket cannot go down, and TICKET_REJECTED and the counter in DW0 cannot come up. The target then answers Internal Device Error without DNR; Linux retries on the same path five times and reports an IO error. Also, the owner's own host IO (raid0 to the local lvol) never passes the nvmf hook where the spec puts admission, and a write that crosses a strip is split: one half can be written while the other is refused.

**Fix, rule or lesson.** Carry ticket, refusal status and counter through the bdev layer (ext IO options, raid0, bdev_nvme), or replace the front-end raid0 with a purpose-built striping module. Put admission at the slice lvol so local and relayed writes both pass it.

**Evidence.**

- `spdk-26.09/module/bdev/raid/raid0.c` lines 48-51

  ~~~
  raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_SUCCESS);
  } else {
  	raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 8354-8357

  ~~~
  } else {
  	*sct = SPDK_NVME_SCT_GENERIC;
  	*sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 1054-1070

  ~~~
  case SPDK_BDEV_IO_TYPE_UNMAP:
  	return _raid_bdev_io_type_supported(ctx, io_type);
  default:
  	return false;
  ~~~

- `new-repo/ticket-admission-spec.md` lines 399

  ~~~
  Subsystem option `passthrough` routes I/O through `nvmf_bdev_ctrlr_nvme_passthru_io()`
  ~~~


### TL-07. With bdev_retry_count = 0 a relay cannot hold IO; an owner outage becomes host IO errors

**Severity:** critical. **Kind:** availability. **Basis:** `verified_in_source`.

**Analysis.** The spec requires bdev_retry_count = 0 on relays. With it, bdev_nvme completes every failure at once and does not queue IO while the path to the owner is down. Together with TL-06 the relay answers Internal Device Error for each IO to the lost owner, and the host gives up after five retries: about half a second at CRDT1 = 1. Mapped to a path error instead, the host would loop over three paths that all fail (about 160 000 failed commands a second at depth 32). Defaults give the relay no IO timeout toward the owner, and removing the remote bdev unregisters every raid0 built on it, so the namespace vanishes from the host.

**Fix, rule or lesson.** Owner-loss rule: hold a few seconds (namespace pause), then every node sets the pool's ANA group inaccessible and fails held IO with ANA Inaccessible; back to optimized only after takeover and sync. One persistent relay controller with the standby as alternate address; timeout_us or transport_ack_timeout toward owners.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 267

  ~~~
  C MUST run with no automatic resend toward B (`bdev_retry_count = 0`).
  ~~~

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 1755-1756

  ~~~
  case -ENXIO:
  	if (g_opts.bdev_retry_count == -1 || bio->retry_count < g_opts.bdev_retry_count) {
  ~~~

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 1716-1718

  ~~~
  (g_opts.bdev_retry_count != -1 && bio->retry_count >= g_opts.bdev_retry_count)) {
  	goto complete;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2334-2337

  ~~~
  /* This raid bdev does not tolerate removing a base bdev. */
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5666-5667

  ~~~
  /* The namespace is not currently active. Queue this request. */
  ~~~


### TL-08. An epoch change makes every other controller node drop every host connection

**Severity:** critical. **Kind:** availability. **Basis:** `inferred_from_source`.

**Analysis.** Spec 10.2: a relay that reconnects and sees a new epoch must drop all host associations and clear its slot tables. The epoch changes at each start of the owner process, and a standby that takes over is a new start. In the plan every node relays for every other node, so one restart, crash or takeover makes all other nodes disconnect all hosts. The host loses every path at once and reconnects after its reconnect delay (10 s by default, from memory). Rolling upgrades of the data-plane app, which the plan names as its main benefit, become repeated full outages.

**Fix, rule or lesson.** Keep the associations; mark every slot invalid so the first command on it is refused once and refreshes. A refusal completion is a completion, so the slot proof still holds; have the spec author check this. Keep epochs per slice, not per process.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 261-262

  ~~~
  if epoch != C.last_seen.epoch:
      drop all associations with A; clear all slot tables
  ~~~

- `new-repo/ticket-admission-spec.md` lines 142

  ~~~
  | epoch | 32-bit value chosen at each start of the B process.
  ~~~


### TL-09. Multi-active does not remove the failover pause and widens its reach

**Severity:** major. **Kind:** availability. **Basis:** `inferred_from_source`.

**Analysis.** A slice's lvstore has one owner, and every volume is striped over every slice. Within a few IOs each stream needs the dead owner's slice and stalls on all paths until a standby has fenced, assembled raid1, loaded the lvstore, exported the lvols and the relays have re-attached. That is today's failover sequence for one slice; today's measured pause is 6 to 14 s. Today only the primary's death pauses a pool; in the plan the death of any of the S owners does. On the host, IO already on the dead path waits for the keep-alive, and round robin keeps sending a third of new IO there until then (from memory).

**Fix, rule or lesson.** State the goal honestly: multi-active is for throughput, not availability. If availability is the goal, per-volume primaries limit a node's death to its own volumes.

**Evidence.**

- `dnv/doc/human/core_glossary.md` lines 51

  ~~~
  every thin device is striped across all slices of its pool.
  ~~~

- `dnv/doc/human/introduction.md` lines 672-675

  ~~~
  pools failed over 6.1 to 9.9 s after the cut at 8, 32 and 64 pools, and both hosts saw it served by its new primary at most 13.6 s after the cut
  ~~~

- `dnv/doc/human/introduction.md` lines 213-215

  ~~~
  the host sees a pause, not errors: its IO queues until the new primary moves its namespaces to ANA optimized.
  ~~~


### TL-10. The relay hop taxes two thirds of all IO

**Severity:** major. **Kind:** performance. **Basis:** `inferred_from_source`.

**Analysis.** Round robin ignores the LBA, so (S-1)/S of reads and writes land on a non-owner: 2/3 at three slices. With c the CPU of one NVMe/TCP endpoint operation, a write costs 4c at a single primary and 5.33c on average in the plan (+33 %); a read 2c against 3.33c (+67 %). Each relayed IO adds one node-to-node round trip, tens of microseconds (from memory). One CPU-bound deep-queue volume can reach about 2.25x (writes) or 1.8x (reads) of one node. The same three nodes with one primary per volume carry 33 % more writes and 67 % more reads in total. Sync and low-depth workloads only get slower. This is a cost model, not a measurement.

**Fix, rule or lesson.** Before committing, compare on the same hardware against per-volume primaries and against host-side striping over per-slice namespaces (each optimized only on its owner: no hop, no cross-path race).

**Evidence.**

- `spdk-26.09/module/bdev/raid/raid0.c` lines 103

  ~~~
  pd_idx = start_strip % raid_bdev->num_base_bdevs;
  ~~~

- `dnv/doc/human/scope.md` lines 2771-2774

  ~~~
  One primary per pool bounds a volume's throughput. ... To scale out, spread the pools across controller nodes.
  ~~~


### TL-11. One lock per namespace and a multi-million-entry tree fit neither SPDK nor dnv's volume counts

**Severity:** moderate. **Kind:** performance. **Basis:** `inferred_from_source`.

**Analysis.** Queue pairs are spread round robin over poll groups, so all reactors serve a busy namespace and would take the same spinlock twice per write. Estimate: three descents of a 4 M node tree cost 3 to 4.5 us for random LBAs (0.3 to 0.5 us when hot): a ceiling of 0.2 to 3 M writes/s per namespace, and microseconds of waiting above 100 k writes/s. Memory is the harder limit: about 64 B per entry, 256 MB per namespace at 4 M entries; a namespace here is one volume's lvol in one slice, and dnv allows 1024 volumes per pool. The model's ticket ages are tens to a few thousand writes, so 64 k entries, or one shared pool per node, is enough.

**Fix, rule or lesson.** One owning SPDK thread per slice with message passing (as blobstore does for thin allocation), relay queue pairs pinned to it; or lock striping by LBA region; or a fixed direct-mapped 'bucket -> max seq' table. Bound memory per node, not per namespace.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 339

  ~~~
  (for example a few million entries). An ordered map keyed by start LBA works; SPDK ships red-black tree macros.
  ~~~

- `spdk-26.09/doc/concurrency.md` lines 33-35

  ~~~
  Instead of placing shared data in a global location that all threads access after acquiring a lock, SPDK will often assign that data to a single thread.
  ~~~

- `spdk-26.09/lib/nvmf/nvmf.c` lines 1468-1469

  ~~~
  group = tgt->next_poll_group;
  tgt->next_poll_group = TAILQ_NEXT(group, link);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 9171

  ~~~
  spdk_thread_send_msg(blob->bs->md_thread, _blob_cluster_op, ctx);
  ~~~

- `dnv/common/constants.go` lines 149

  ~~~
  MaxTdCntPerSp        = 1024
  ~~~


### TL-12. The plan depends on host settings the spec says it cannot rely on

**Severity:** moderate. **Kind:** operations. **Basis:** `inferred_from_source`.

**Analysis.** Linux's default multipath policy is numa, which sends a NUMA node's IO down one path. Round robin has to be set on each host; without it the plan pays the relay hop and spreads nothing. Other host knobs decide liveness too: max_retries (5), the I/O scheduler, the reconnect delay, and the queue size (16-bit against 64-bit bitmap words changes ticket age four-fold). The spec assumes the host cannot be changed. In my model the queue-depth policy gives fewer refusals than round robin (62 % against 92 %, 6 % against 17 %) and, with the ACK source, none for the QD1 rewrite, because a low-depth stream stays on one path.

**Fix, rule or lesson.** Decide whether hosts are managed. If they are, set policy, retries and queue options from dnv's host tooling and check them at connect; prefer queue-depth over round robin.

**Evidence.**

- `/sys/module/nvme_core/parameters/iopolicy` lines 1

  ~~~
  numa
  ~~~

- `new-repo/ticket-admission-spec.md` lines 19

  ~~~
  A is a customer Linux host and cannot be changed.
  ~~~


## Claim checks

- **Claim:** With round robin over two or more paths, a loop that rewrites the same block at queue depth 1 has every write refused once, because the ticket in the slot was sampled before the previous write, which went through another path, was accepted; only the retry, which finds the ticket refreshed by the refusal, is accepted.
  **Verdict:** holds.
  **Reasoning.** Holds for the plan's setup (linux profile, ACRE status, 4 KiB writes); I could not refute it. The best ticket on the next path is P writes old; the ACK source finds the same old completion; in-capsule data has no R2T. Model: 99.97 % refused, 2.00 attempts per write. The retry keeps its queue and tag (no I/O scheduler; from memory) and is accepted. Corrections: (1) the cause is wider: Linux does not reuse the tag it just freed, so even one path refuses every such write; (2) 'only the retry is accepted' fails with the standard profile (IO error after 6 attempts), with the path-error status (about 16 more refusals), and probably with an I/O scheduler; (3) for writes above 4 KiB with the R2T source the direct third passes first time; (4) under the queue-depth policy a QD1 loop does not alternate paths.

- **Claim:** Multi-active with a relay hop gives more throughput for one volume than a single active controller node with the same total hardware.
  **Verdict:** partly.
  **Reasoning.** Cost model with c = CPU of one NVMe/TCP endpoint operation and three slices: a write costs 4c on a single primary and 5.33c on average in the plan, 1.78c per node. One CPU-bound volume can therefore reach about 2.25x one node for writes, 1.8x for reads, 1.6x with two slices. True only for deep-queue IO that does not revisit blocks, when a controller node's CPU or NIC is the limit. False for sync or low-depth IO (one more round trip on 2/3 of IOs; rewrites refused once). False for the pool as a whole: the same three nodes with one primary per volume carry 33 % more writes and 67 % more reads. If 'same total hardware' means the same cores in one node, the single node wins, since it pays no relay tax. No measurement exists.

- **Claim:** Multi-active removes the failover pause when a controller node dies.
  **Verdict:** refuted.
  **Reasoning.** A slice's lvstore has one owner and every volume is striped over every slice, so IO for the dead owner's slice stalls on every path until a standby has fenced, assembled, loaded and exported it and the relays have re-attached. That is today's failover sequence, whose measured pause is 6 to 14 s. Streams reach that slice within a few IOs. Any of the S owners' death now pauses the pool; today only the primary's does. The spec's epoch rule adds that every other node drops all host connections when an owner restarts. IO already on the dead path still waits for the host's keep-alive. What does improve: the takeover unit is one slice, and the surviving front ends need no ANA promotion.

- **Claim:** The optional ticket sources of section 6.3 remove most refusals on relays.
  **Verdict:** partly.
  **Reasoning.** Not where it matters most. On an idle system they remove none of the rewrite loop's refusals on relays: 4 KiB writes have no R2T, the relay's R2T sample is last_seen (old), and the ACK source finds the same old completion (model: 100 % still refused on relays). They help once the relay hears from the owner continuously: for writes above 4 KiB the R2T source leaves about 1 % on relays under heavy background IO; the ACK source helps only if the same host connection carries other IO (2.6 % left), otherwise about 64 % remain. For concurrent hot-block writers they cut refusals a lot (17 % to 1.1 % with ACK, 0.27 % with R2T). A valid stronger source for relays is to read the owner's counter before sending the R2T.

## Recommendations (reader's list)

- Run a host test before any design decision: trace nvme_setup_cmd and nvme_complete_rq at QD1 to read the tag walk, then inject status 0x21 and 0x300 (kernel NVMe fault injection, or a small target hack) and record the retry's path, queue, tag, count and the errno. It confirms or kills every from-memory host statement in this review.
- Do not make symmetric multi-active the default layout. Prefer one optimized controller per volume: either with the volume's lvols on that node (no hop, no tickets) or as a single front end over spread slices (hop stays, but one entry point, so no tickets; fence per volume at the slice owner).
- If one volume must scale past one node, evaluate host-side striping over per-slice namespaces, each optimized only on its owner. No relay hop and no cross-path race in steady state; dnv's CSI node plugin controls that host stack.
- If multi-active stays: allow it only for hosts with the linux profile and ACRE; add a per-status CRD override; never return Internal Path Error for a ticket refusal; store one slot value per owner; prefer the queue-depth policy with the ACK source; add 'sync before R2T' on relays.
- Replace 'drop all host associations on epoch change' with slot invalidation, after a safety review by the spec author; keep epochs per slice rather than per process.
- Write an owner-loss protocol: bounded hold, then ANA inaccessible for the pool's group on every node, ANA status for held IO, back to optimized only after takeover and relay sync; one persistent relay controller with the standby as alternate address; IO timeouts toward owners.
- Carry ticket, refusal status and counter through the bdev layer, or replace the front-end raid0 with a purpose-built striping module; put admission at the slice lvol so the owner's local writes pass it too.
- Give each slice one owning SPDK thread for admission (message passing), or shard the index by LBA region; bound index memory per node. The model says 64 k entries per busy namespace is enough.
- Use count_only with shadow evaluation of each source set, ticket-age and slot-reuse histograms and lock timing on real commit workloads; then measure enforce mode and failure drills against single-primary and per-volume baselines on the same hardware. count_only shows first-attempt decisions only, not retry chains, latency or errors.

## Questions the reader could not settle

- Are hosts managed by dnv (multipath policy, max_retries, queue count, reconnect delay, kernel series), or unchangeable as the spec assumes? The plan needs round robin set on each host; the default is numa.
- Which workloads matter most: sync-commit databases that rewrite a log's tail block, or deep-queue bulk IO? That decides whether two round trips per commit is acceptable.
- What is multi-active for: one volume's throughput, the pool's total throughput, or availability? Only the first is served.
- On takeover, is the epoch per process or per slice? If a standby that already serves other slices takes a dead owner's slice, must its own epoch stay unchanged?
- Does Linux keep the driver tag across a requeue on the customers' kernels and queue setups (one IO queue, I/O schedulers)? How does the tag walk look with io_uring batch allocation?
- How long does a standby need to load an lvstore after an unclean stop, and to make the relays re-attach? That bounds the pause for every volume of the pool.
- Which strip size and slice count will the SPDK layout use? Strip-crossing writes are split across owners and can be half accepted.
- Would in_capsule_data_size = 0 (an R2T round trip for every write, no refusals on the owner, and none on relays with sync before R2T) be an acceptable trade against refusal plus retry only for rewrites?
