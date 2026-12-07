# ticket-liveness: working notes

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Area: what the ticket design and the multi-active layout cost in refusals, retries,
latency and throughput, and how a Linux host behaves (3 controller nodes, all ANA
optimized, round robin).

Basis tags used below:
- [V] verified_in_source: I read the text or code that decides it.
- [I] inferred_from_source: follows from what I read, with a reasoning step.
- [M] from_memory_unverified: my own knowledge of Linux, not checked here.
- [SIM] result of my own small model (not a measurement). Scripts:
  <scratch>/ticket-liveness-sim/{sim.py,more.py,age.py,sched.py} (session scratch, not kept)

Paths:
- spec = docs/investigation/context/ticket-admission-spec.md
- SPDK = spdk-26.09 (VERSION 26.09.0)
- dnv  = <main-checkout>
- kernel headers only = /usr/src/linux-hwe-7.0-headers-7.0.0-44

## 0. What could and could not be checked

- There is NO Linux kernel source tree on this machine. /usr/src holds only header
  packages (6.14, 7.0); no drivers/nvme/host/*.c, no block/*.c, no lib/sbitmap.c;
  nothing under <home>/tasks either. So every statement about nvme multipath,
  blk-mq requeue and the tag allocator is [M], except these pieces:
  - include/linux/sbitmap.h:311-316 [V]: "This one is special, since it doesn't
    actually clear the bit, rather it sets the corresponding bit in the ->cleared mask
    instead. Paired with the caller doing sbitmap_deferred_clear() if a given index is
    full". So a freed tag is NOT immediately free again.
  - sbitmap.h:79 [V]: "@alloc_hint: Cache of last successfully allocated or freed bit."
  - sbitmap.h:341-357 [V]: sbitmap_calculate_shift(): depth 126/127 -> 16 bits per
    word; 128..255 -> 32; >= 256 -> 64 (computed).
  - blk-mq.h:700-703 [V]: BLK_MQ_F_TAG_RR "Alloc tags on a round-robin base instead of
    the first available one." (default = first available).
  - blk-mq.h:705-709 [V]: BLK_MQ_F_NO_SCHED_BY_DEFAULT "Select 'none' during queue
    registration in case of a single hwq or shared hwqs instead of 'mq-deadline'."
  - nvme.h:2115 NVME_SC_CMD_INTERRUPTED = 0x21; 2217 NVME_SC_INTERNAL_PATH_ERROR =
    0x300; 2219 NVME_SC_ANA_INACCESSIBLE = 0x302; 2229 NVME_STATUS_CRD = 0x1800 [V].
  - running module parameters on this machine (kernel 7.0.0-44) [V]:
    nvme_core max_retries = 5, io_timeout = 30, iopolicy = numa. modinfo: "iopolicy:
    Default multipath I/O policy; 'numa' (default), 'round-robin' or 'queue-depth'".
- The spec's own "verified facts" (section 18) were checked by its author against
  Linux v7.4-rc5 and SPDK v27.01-pre. The plan's tree is SPDK 26.09. I re-checked in
  26.09 the SPDK facts I use (list in section 9).

## 1. Linux host behaviour that decides everything [M unless noted]

1. Tag allocation (blk-mq, sbitmap, not round robin). Free = set the bit in
   `cleared`, set the per-CPU hint to that bit [V header]. Alloc = lowest zero bit of
   `word` in the hinted word; only when that word has no zero bit are the cleared bits
   moved back. Result at queue depth 1 on one CPU: tags walk t, t+1, ... through the
   whole word and only then wrap. With the default NVMe/TCP queue (128, so 126 normal
   tags) a word is 16 bits [V shift function], so a tag is reused every 16th command
   on that queue. With queue size >= 257 it is every 64th.
   Each path (controller) has its own tag set; each hw queue (one per CPU by default)
   its own bitmap. Batched allocation (io_uring with plugging) reuses low bits sooner.
2. CID = 4-bit generation (advances at each completion) | 12-bit tag (spec 6.2, 18).
3. Same-request retry (status without DNR, not path-related): nvme_retry_req ->
   blk_mq_requeue_request. With no I/O scheduler the request keeps its driver tag
   (blk_mq_put_driver_tag returns early when internal_tag is unset), stays on the same
   hw queue, and is re-sent with generation+1. Limit nvme_core.max_retries = 5 [V
   param]. Delay = CRDT[crd-1] * 100 ms, 0 when CRD = 0.
   With an I/O scheduler on the path device the driver tag is released on requeue and
   the retry takes the next tag of the walk. Default elevator is mq-deadline for a
   single hw queue [V header comment for the flag; whether nvme sets the flag: M, I
   believe not]. So a 1-CPU host or `nvme connect -i 1` is the suspect case.
4. Path-related status (SCT 3h) on a multipath request: nvme_failover_req steals the
   bios to the head's requeue list, ends the request (tag freed), clears
   head->current_path if it pointed at this path, kicks requeue work. No counter, no
   delay. The resubmit goes through the path selector again and allocates a NEW tag.
5. Selectors. numa (default): one path per NUMA node, no spreading. round-robin: next
   optimized path after current_path[node], per bio; when current_path is NULL (after
   a failover cleared it) the first usable optimized path in list order. queue-depth:
   optimized path with the fewest in-flight requests, first in list on a tie, so a
   queue-depth-1 stream stays on the first path.
6. ANA inaccessible on every path while controllers stay connected: bios wait on the
   head's requeue list, no spinning, no timer, until an ANA change arrives. dnv's own
   doc states the same from its lab [V dnv doc/human/introduction.md:213-215]: "the
   host sees a pause, not errors: its IO queues until the new primary moves its
   namespaces to ANA optimized."
7. Dead target without TCP reset: detected by keep-alive (kernel default 5 s for IO
   controllers) -> error recovery -> in-flight requests fail over. Reconnect is tried
   after reconnect_delay (default 10 s); controller removed after ctrl_loss_tmo
   (600 s; dnv doc: "reconnects that give up after 600 seconds").
8. IO timeout 30 s [V param] -> for nvme-tcp a timeout on a live controller starts
   error recovery of the whole controller (all queues of that path).

## 2. Model of the ticket rules in the plan's topology [SIM]

3 CNs; block -> owner by raid0 strip (256 blocks of 4 KiB); host with one hw queue per
CPU per path, 126 tags, 16-bit words; slot proof exactly as spec 10.1/10.2 (owner
stores its counter, relay stores last_seen[owner], sampled at the completion); admission
= spec 10.3 without floor/eviction; one-way delays host-CN 50 us, CN-CN 30 us, DN write
100 us. Optional sources as spec 6.3. The refusal percentages for (i) do not depend on
the delays; the latency columns do.

### 2.1 Workload (i): one thread rewrites one block, each write waits for the previous

Timeline (block X owned by CN0; paths P0=CN0 direct, P1, P2 relays; ACRE status, linux
profile; s_n = seq of write n):

```
W1 -> P0 slot a      ticket = CN0 counter at the previous completion on (P0,q,a)
                     = 16 P0-commands ago (48 writes ago).  newest(X) = s0 > ticket
                     -> REFUSE.  Completion stores counter (>= s0) in slot a.
W1 retry, same request, same queue, same tag a, generation+1
                     ticket >= s0 -> ACCEPT, seq s1.
W2 -> P1 slot b      ticket = CN1.last_seen[CN0] sampled 16 P1-commands ago -> B refuses,
                     its completion carries the counter (>= s1) -> CN1.last_seen, slot b.
W2 retry on slot b   ACCEPT, s2.
W3 -> P2             same as W2.
W4 -> P0 slot a+1    slot a+1 was last completed 16 P0-commands ago -> REFUSE ... 
```

| configuration | first try refused | attempts per write | IO errors | per-write time |
|---|---|---|---|---|
| 1 path, linux, ACRE | 99.97 % | 2.00 | 0 | 300 us |
| 1 path, linux, ACRE, + ACK source | 0 % | 1.00 | 0 | 200 us |
| 1 path, hypothetical allocator that reuses the freed tag | 0 % | 1.00 | 0 | 200 us |
| 2 paths RR, linux, ACRE | 99.97 % | 2.00 | 0 | 360 us avg |
| 3 paths RR, linux, ACRE | 99.97 % | 2.00 | 0 | 380 us avg (2632 IOPS) |
| 3 paths RR, linux, ACRE, hypothetical immediate tag reuse | 99.97 % | 2.00 | 0 | same |
| 3 paths RR, linux, ACRE, + ACK | 99.97 % | 2.00 | 0 | same |
| 3 paths RR, linux, ACRE, + ACK + R2T, 4 KiB in-capsule | 99.97 % | 2.00 | 0 | same |
| 3 paths RR, linux, ACRE, + R2T, writes > in-capsule size | 66.67 % | 1.67 | 0 | 513 us avg |
| 3 paths RR, linux, ACRE, relay syncs before R2T (my variant) | 0 % | 1.00 | 0 | 380 us avg |
| 3 paths RR, standard, ACRE | 99.97 % | 5.99 | 98.97 % | - |
| 3 paths RR, standard, ACRE, + ACK | 99.97 % | 2.00 | 0 | 380 us |
| 3 paths RR, linux, Internal Path Error | 99.97 % | 17.0 | 0 | 1860 us (538 IOPS) |
| 3 paths RR, linux, Path Error, queue size 1024 (64-bit words) | 99.97 % | 65.0 | 0 | 6660 us |
| 3 paths RR, standard, Path Error | 99.97 % | 257 | 0 | 25.9 ms |
| 3 paths queue-depth policy, linux, ACRE | 99.97 % | 2.00 | 0 | 300 us |
| 3 paths queue-depth policy, linux, ACRE, + ACK | 0 % | 1.00 | 0 | 200 us |
| 3 paths RR, linux, ACRE, retry gets a new tag (I/O scheduler) | 99.97 % | 5.86 | 85.7 % | - |

Reference without tickets: single primary 200 us (5000 IOPS); multi-active with the
relay hop only 240 us avg (4167 IOPS). So for this loop multi-active + tickets gives
about 53 % of the single-primary rate with these delays (formula: T = 4*d_h +
(8/3)*d_c + t_d against 2*d_h + t_d).

Why it matters: this loop is not exotic. A database that commits synchronously
rewrites the partly filled tail block of its log on every commit (PostgreSQL WAL page,
InnoDB redo block, etcd WAL) [M]. A file system journal mostly appends and is not hit.

### 2.2 Ticket age (first attempt), random non-overlapping writes

Age = owner counter - ticket at admission (multiply by 3 for "writes of the host").

| load | linux, slot only | + ACK | + R2T (large) | standard |
|---|---|---|---|---|
| 1 CPU, QD1 | 16 | | | 256 |
| 1 CPU, QD32 | 13 | 7.5 | 6 | 253 |
| 8 CPUs x QD4 | 124 | 12 | | |
| 16 CPUs x QD1 | 251 | 15 | 3.5 | 3757 |
| 32 CPUs x QD1 | 499 | 29 | | |
| 16 CPUs x QD1, queue size 1024 | 1022 | | | |

Rule of thumb: a write is refused when its block was written within the last
A = (tags per word: 16, or 64 for large queues) x (CPUs doing IO) x (paths) writes.

### 2.3 Workloads (ii), (iii), (iv)

(ii) random 4 KiB writes, QD32, uniform with replacement over V blocks:

| V | linux ACRE | note |
|---|---|---|
| 1e4 | 0.38 % | |
| 1e5 | 0.04 % (8 CPUs x QD4: 0.36 %) | standard: 0.62 % refused, 0.47 % of writes end as IO errors |
| 1e6 | ~0.004 % | |
| 26e6 (100 GiB) | ~0 in 20000 writes; A/V ~ 1.5e-6 | standard by scaling: about one IO error per 55000 writes |

With a random map that never repeats a block within a pass: zero.

(iii) sequential overwrite: 0 % for either profile, QD1 or QD8, as long as the stream
does not return to a block within A writes. A ring of 32 blocks rewritten in a loop at
QD1: 99.8 % refused; a ring of 64: 0 %.

(iv) T threads (one CPU each, QD1), uniform over H hot blocks, first try refused:

| T | H | linux | linux + ACK | linux + R2T (large) | standard | linux, Path Error |
|---|---|---|---|---|---|---|
| 4 | 256 | 52 % | | | | |
| 4 | 4096 | 4.7 % | | | | |
| 16 | 256 | 92 % | 14 % | 3.3 % | 97 % (85 % errors) | 39 %, 7.4 attempts/write, p99 8 ms |
| 16 | 4096 | 17 % | 1.1 % | 0.27 % | 50 % (39 % errors) | 8.6 %, 2.25 attempts/write |
| 16 | 65536 | 1.2 % | | | | |

Fits 1 - exp(-A/H) with A = 48 x T. Under the queue-depth policy: 62 % (H=256), 6 %
(H=4096); with ACK 3.9 % and 0.34 %.

Several writers on ONE block (ACRE, linux): 2 writers 2.67 attempts/write, no error;
4 writers 17.6 % of writes end as IO errors (5 retries used up); 8 writers 45 %.

### 2.4 Workload (i) with background traffic through the same relays (bg.py)

First-try refusals of the rewrite thread only (all paths / relays only):

| background load | slot only | + ACK, bg on other CPUs | + ACK, bg on the SAME CPU | writes > 4 KiB, + R2T |
|---|---|---|---|---|
| none | 100 % / 100 % | 100 % / 100 % | 100 % / 100 % | 67 % / 100 % |
| 2 CPUs x QD1 | 100 % / 100 % | 58 % / 85 % | 36 % / 47 % | 20 % / 34 % |
| 8 CPUs x QD1 | 100 % / 100 % | 64 % / 64 % | 28 % / 40 % | 19 % / 28 % |
| 8 CPUs x QD8 | 100 % / 100 % | 67 % / 67 % | 1.8 % / 2.6 % | 0.8 % / 1.1 % |

Reading: the slot proof alone never recovers. The ACK source helps only when the same
host connection (same CPU, same path) carries other IO; the 58-67 % column is not the
background refreshing anything, it is other threads moving the round-robin pointer so
that a third of the rewrites land on the path of the previous one. The R2T source
(only for writes above the in-capsule size) recovers on a relay once the relay hears
from the owner continuously. On an idle system none of them helps.

## 3. Claim 1 ("every write refused once, only the retry accepted")

Tried to refute it; could not for the plan's configuration.
- With P >= 2 paths the best possible ticket on the next path is from P writes ago,
  older than the previous write. Proven by the rule itself (spec 10.1: "The ticket of
  a command MUST come from the slot table ... It MUST NOT be 'the current value at
  arrival'") [I]; the model gives 99.97 %.
- ACK source: the newest acknowledged socket write on that connection is the same old
  completion. R2T: 4 KiB writes are in-capsule (SPDK tcp.c:44 default 4096; tcp.c:3145
  "No need to send r2t, contained in the capsuled data") [V], so no R2T exists.
- Corrections to the claim's wording:
  1. The cause is wider. Even on ONE path every write is refused once, because Linux
     hands out the next tag of the word, not the one just freed [I from header + M].
  2. "Only the retry is accepted" needs ACRE + the linux profile + a host that keeps
     the tag over a requeue. Standard profile: every retry is refused, IO error after 6
     attempts (spec E4 says so too). Path Error status: about 16 more refusals.
  3. For writes above the in-capsule size with the R2T source, the direct third is
     accepted first time; the two relayed thirds are still refused.
  4. The default Linux policy is numa, not round robin [V param]; under queue-depth a
     QD1 loop stays on one path.

## 4. What the host does on a refusal (spec section 11)

Command Interrupted + ACRE, CRD = 0 [M for Linux, V for SPDK side]:
- same request, same path, same hw queue, same tag (no scheduler), new generation;
  immediate; at most 5 retries, then the bio fails (I believe as BLK_STS_TARGET).
- SPDK today forces CRD = 1 (ctrlr.c:5490-5491 [V]) -> each refusal would cost
  CRDT1 x 100 ms unless patched. Linux enables ACRE only if CRDT1 != 0 (spec, verified
  by its author); nvmf_set_crdt exists in 26.09 (nvmf.c:925 [V]).
- Worst cases: (a) standard profile: IO error on every rewrite; (b) scheduler on the
  path device: 86 % errors in the model; (c) 4+ concurrent writers of one block:
  17-45 % errors; (d) a refusal reason that persists (epoch not yet synced, or "owner
  unreachable" mapped to this status): 6 attempts in about a millisecond, then error.
  (e) An IO error on a journal or log block makes ext4 abort the journal and XFS shut
  down [M]: one exhausted retry can take a mount offline.
- No busy loop: bounded by 5.

Internal Path Error [M]:
- bio requeued at the multipath head, new request, new tag (next of the walk), path
  from the selector (after the clear: first usable path in list order under round
  robin; it may be the same path; the spec's "another path" is not exact). No limit,
  no delay.
- Worst cases: no IO error ever, but a storm: 17 attempts per rewrite (65 with 64-bit
  words, 257 with the standard profile); with hot blocks 2-39 attempts per write. If
  the cause persists (owner down, epoch) each bio loops at round-trip pace for as long
  as it lasts.

## 5. Optional sources on a relay; which fresher proofs are valid

A ticket value v is valid when the relay held v BEFORE it sent the host something the
host must have received before it sent (or kept pursuing) the command.
- slot proof: v = last_seen when the previous completion on the slot was sent.
- ACK source: v = last_seen at the newest socket write the host has acknowledged.
- R2T source: v = last_seen when the R2T was sent.
All three are capped by what the relay had heard from the owner at that earlier moment.
In workload (i) the relay heard nothing since its own last command, so none helps.
Not valid: last_seen (or a sync) taken after an in-capsule command arrived; the owner's
counter at arrival (spec pitfall 1).

What is valid and fresher:
1. Sync before R2T (my proposal): for a write that needs R2T, the relay first reads the
   owner's counter (one CN-CN round trip), then sends the R2T. The value was obtained
   after the command arrived but before the R2T, and the host's data proves it was
   still pursuing the command after the R2T. Same host assumption as the spec's R2T
   source. Model: 0 % refused for (i). Cost: one CN round trip per relayed R2T write;
   works only for writes above the in-capsule size, or for all writes with
   in_capsule_data_size = 0 (tcp.c:1370 handles 0 [I]) at +1 host round trip for every
   small write.
2. The refusal itself: the retry proves the host was alive after the refusal. This is
   what the spec does. For in-capsule writes nothing cheaper exists with an unchanged
   host: one extra round trip on the same path is unavoidable when the previous write
   went through another path.
3. ACK source + a selector that keeps a low-depth stream on one path (queue-depth):
   0 % for (i) in the model. The ACK source turns the per-slot proof into a
   per-connection proof; it also rescues retries that land on another slot of the same
   connection (standard profile + ACK: no errors in the model).
ACK source cost: SPDK has no TCP_INFO access (grep in module/sock: none [V]); it needs a
getsockopt per command or per poll on the hot path, and the kernel TCP socket.

## 6. Cost on the owning node

Spec: counter process-wide atomic; index, floor, in-flight set per namespace under one
spdk_spinlock (8.1, 13); "a few million entries" (10.4).
- SPDK spreads a host's (and a relay's) queue pairs over all poll groups
  (nvmf.c:1458-1469 round robin; tcp.c:1719-1752) [V], and bdev_nvme opens one qpair
  per thread (bdev_nvme.c:2099) [V]. So every reactor takes the same lock for a busy
  namespace, twice per write (admit, resolve).
- SPDK's own design note (doc/concurrency.md:33-36, 146-147) [V]: "SPDK will often
  assign that data to a single thread" and locks "should be limited in favor of the
  message passing interface".
- Hold time (estimate): lookup + insert + evict on a red-black tree of 4 M nodes =
  3 descents of ~22 levels, roughly 12-15 cache misses each for random LBAs -> 3-4.5 us;
  0.3-0.5 us for sequential or hot access. Ceiling 0.2-3 M writes/s per namespace
  whatever the core count. At 100 k writes/s and 3 us hold the mean wait is ~0.6 us; at
  250 k it is ~4.5 us and rising. Not the first bottleneck for ordinary volumes.
- Memory: RB_ENTRY is three pointers (tree.h:319-324 [V]); node = 24 + start 8 + len 4
  + seq 8 + FIFO link 16 = 60 -> 64 B. 4 M entries = 256 MB per namespace. In the plan
  a namespace is one volume's lvol in one slice; dnv allows 1024 volumes per pool
  (common/constants.go:149 [V]) -> 262 GB per pool on each owner. Not feasible as
  written; the bound has to be a shared pool.
- The model's ticket ages are tens to a few thousand writes (2.2). 64 k entries (4 MB)
  per busy namespace, or one shared pool of ~1 M entries per node, is enough; colder
  slots are refused once on the floor rule and refresh.
- Slot tables: linux profile 4096 keys x (epoch+counter) x S owners; size them by the
  negotiated queue size instead (128 entries). Standard profile needs 65536 keys per
  queue.
Better structures:
1. One owning SPDK thread per slice (per lvstore): index, in-flight set and admission
   live there, no lock; other threads send a message. SPDK's blobstore already works
   this way for thin allocation (blobstore.c:9171 "spdk_thread_send_msg(blob->bs->
   md_thread, _blob_cluster_op, ctx)") [V]. Pin the relays' queue pairs for that slice
   to the same poll group so relayed writes need no message.
2. Or lock striping by LBA region (per strip / per MiB), per-region floor.
3. Or drop the interval tree: a fixed direct-mapped table "bucket -> max seq" (8 B per
   bucket, conservative on collision, no eviction, no floor), plus a small in-flight
   set. Collisions only add refusals (about A / buckets).

## 7. The extra hop

Round robin ignores the LBA, so a share (S-1)/S of ALL IOs (reads too) lands on a
non-owner: 2/3 for S = 3, 1/2 for dnv's default of 2 slices, 97 % at 32 slices.
Cost model (c = CPU of one NVMe/TCP endpoint operation; assumed equal for target and
initiator; raid1 write = 3 initiator sends):

| | write CPU | read CPU | hops |
|---|---|---|---|
| (A) one primary per pool (today) | 4c on one node | 2c | host-CN, CN-DN |
| (B) one primary per volume, volume's slices on that node | 4c | 2c | same |
| multi-active, direct (1/S) | 4c | 2c | same |
| multi-active, relayed ((S-1)/S) | 2c relay + 4c owner | 2c + 2c | + CN-CN |
| multi-active average, S = 3 | 5.33c (+33 %) | 3.33c (+67 %) | +0.67 CN round trips |

- Latency: one more SPDK TCP round trip (tens of us, say 30-80 us at QD1 [M]) on 2/3
  of IOs; on a 200-300 us sync write that is +10-25 % on average, before refusals.
- One volume, CPU-bound, N cores per node: single node N/4c; multi-active
  3N/5.33c = 2.25x (writes), 1.8x (reads). For S = 2: 1.6x.
- Whole pool with many volumes on the same three nodes: (B) 3N/4c against multi-active
  3N/5.33c: multi-active is 25 % lower for writes, 40 % lower for reads.
- Network bytes: writes 4.67 against 4 per byte written (+17 %); reads 2.67 against 2
  (+33 %).
- Note on (B): in the plan's structure a slice's lvstore has one owner. (B) avoids the
  hop only if a volume's lvols all live on its primary (volume placed in one node's
  slices). If slices stay spread, a per-volume front end still hops for (S-1)/S of
  IOs, but there is one entry point per volume, so no two-path race and no tickets.
- dnv's own scope page names the limit multi-active aims at (doc/human/scope.md:
  2771-2774 [V]): "One primary per pool bounds a volume's throughput ... To scale
  out, spread the pools across controller nodes."

What multi-active buys: up to ~2x the single-node ceiling for ONE deep-queue volume
when a controller node's CPU or NIC is the limit. Nothing for low-depth or sync
workloads (slower), nothing for total pool throughput (lower), and see section 8 for
availability.

## 8. Failure behaviour seen by the host

Owner dies:
- Every volume is striped over every slice (dnv core_glossary.md:51 [V]), so with
  1 MiB strips a random stream hits the dead slice with probability 1/S per IO; all
  threads are stuck within a handful of IOs, on every path. The pause lasts until a
  standby has fenced, attached the legs, assembled raid1, loaded the lvstore, exported
  the lvols, and the relays have re-attached and synced. Same kind of sequence as
  today's failover; today's measured pause is 6-14 s, 26 s at 64 pools
  (introduction.md:668-674 [V]).
- Exposure grows: in (A) only the primary's death pauses a pool; in the plan any of the
  S owners' death pauses it.
- Host side: 1/S of in-flight IOs sit on the dead path until the host's keep-alive
  expires [M]; round robin keeps sending 1/S of new IOs there meanwhile.

Owner restarts or is replaced (epoch change), per spec 10.2:
`if epoch != C.last_seen.epoch: drop all associations with A; clear all slot tables`.
In the plan every CN is a relay for every other CN. So one SPDK process restart makes
every other CN drop every host connection; the host loses all paths at once and
reconnects after its reconnect delay (10 s by default [M]). A rolling upgrade of the
data-plane app becomes a series of full outages.
Alternative I think is safe (needs the spec author's check): keep the associations,
invalidate every slot (first command per slot is refused once and refreshes). A
refusal completion is a completion, so the slot proof still holds.

What a relay returns when it cannot reach the owner, with stock code + the spec's
required settings:
- bdev_retry_count = 0 means no hold at all: bdev_nvme.c:1717 [V] "(g_opts.bdev_retry_
  count != -1 && bio->retry_count >= g_opts.bdev_retry_count)) { goto complete;" and at
  submit with no path, bdev_nvme.c:1756 [V] queues only "if (g_opts.bdev_retry_count ==
  -1 || bio->retry_count < g_opts.bdev_retry_count)".
- raid0 drops the NVMe status: raid0.c:49-52 [V] completes with SUCCESS or FAILED only;
  bdev.c:8354-8356 [V] maps FAILED to generic / Internal Device Error; DNR is not set.
- Linux then retries on the same path 5 times (each delayed CRDT1 x 100 ms because SPDK
  sets CRD = 1) and returns an IO error [M]. So an owner outage of about half a second
  surfaces as write errors.
- No IO timeout toward the owner by default (bdev_nvme.c:272-289 [V]: timeout_us = 0,
  transport_ack_timeout = 0, ctrlr_loss_timeout_sec = 0, reconnect_delay_sec = 0); a
  silently dead owner can hold relay IOs until TCP gives up. The spec sets a timeout
  only for B toward D.
- If the remote lvol bdev is removed (detach + attach to the new owner), raid0 goes
  offline and is unregistered: bdev_raid.c:2335-2337, 2030-2033 [V] "This raid bdev
  does not tolerate removing a base bdev." The namespace then vanishes from the host.

Every path returns a path error for the same IO: Linux loops without limit or delay,
one round trip per iteration per bio [M]. Not a CPU spin, but a retry storm
(32 in-flight IOs x ~5000 round trips/s = 160 k failed commands/s).

Recommended behaviour:
1. Short blips (owner connection flaps): hold. Stock pieces: pause the host-facing
   namespace (nvmf.h:755 [V] "The namespace to pause. If 0, pause no namespaces";
   ctrlr.c:5666-5667 [V] "The namespace is not currently active. Queue this request.").
   Keep the hold well under the host's 30 s IO timeout, say <= 5-10 s.
2. Owner declared dead: all CNs set the pool's ANA group inaccessible; fail held and
   in-flight IOs with ANA Inaccessible (SCT 3h / 02h), never Internal Device Error,
   never Command Interrupted. SPDK has the state per listener and group (ctrlr.c:
   2562-2574, 5241-5248 [V]), sends change notices, and "ANA Change state is not used"
   (ctrlr.c:3505 [V]), so use inaccessible. The host then waits quietly.
3. Flip back to optimized only after the new owner is up and every relay has synced.
4. Relay keeps ONE persistent bdev_nvme controller per remote slice with the standby as
   an alternate address; never remove the bdev.
5. Parked-write hold timeout (spec 10.3) and "owner slow": do not map to Command
   Interrupted with CRD = 0 (5 quick retries = error). Use a non-zero CRD index with a
   CRDT of seconds, or keep holding.

## 9. SPDK 26.09 facts re-checked [V]

- ctrlr.c:5484-5492 CRD = 1 on any non-DNR error when ACRE is on.
- ctrlr.c:2215-2218 ACRE set by Host Behavior Support; ctrlr.c:3520-3522 CRDT in
  identify; nvmf.c:925 nvmf_set_crdt.
- tcp.c:41,44,45 defaults: queue depth 128, in-capsule 4096, max IO 131072.
- tcp.c:3132-3147 R2T only for data from the pool, not for in-capsule data.
- bdev_nvme.c:285 bdev_retry_count = 3 default; 1700-1730 retry logic.
- raid0.c:391-392 split on strip boundary; bdev_raid.c:1054-1070 raid supports only
  READ, WRITE, FLUSH, RESET, UNMAP: no NVMe passthrough, so the spec's `passthrough`
  relay path (spec 13) cannot carry the ticket through a raid0.
- bdev.h:288-310 spdk_bdev_ext_io_opts has no field for a ticket.
- bdev.c:8325 spdk_bdev_io_get_nvme_status returns cdw0 only (as the spec says).
- nvmf.h:228-229 subsystem `passthrough`; nvmf.h:70-90 dup_host_policy; nvmf_cmd.h:162
  spdk_nvmf_set_custom_admin_cmd_hdlr: all present in 26.09.
- No TCP_INFO anywhere in module/sock.

## 10. Gaps between the spec and the plan's topology (noticed in passing)

1. The spec has one B and one C. In the plan each CN is B for its slice and C for the
   others. A slot must store one value per owner (own counter + last_seen per other
   owner); epochs are per owner; "relay host list" = all other CNs.
2. Admission in nvmf (spec 13) does not see the owner's own host IO, which goes
   raid0 -> local lvol inside the bdev layer. Admission has to sit at the slice lvol.
3. A host write that crosses a strip boundary is split into children for different
   owners. One child can be accepted and written while another is refused; spec 11's
   "Nothing is written" does not hold for such a write (the host's retry repairs it).
4. Flush: bdev_nvme completes flush locally unless enable_flush (bdev_nvme.c:299, 3442).

## 11. Measurement plan

Phase 0, before any SPDK code (answers every [M] above):
- Linux host + any target. Trace nvme_setup_cmd / nvme_complete_rq (qid, cmdid,
  retries, status). QD1 sync writes: read the tag walk period (expect 16 at queue size
  128, 64 at >= 257). Use the kernel's NVMe fault injection to return status 0x21
  (DNR clear) and 0x300 for a chosen command: record path, qid and cmdid of the retry,
  the retry count at failure, the errno the application gets. Repeat with one IO
  queue (check queue/scheduler of the path device), with round-robin and queue-depth,
  on each kernel series customers run.
Phase 1, count_only (spec 10.7; spec work order steps 1-3), extra statistics:
- would-refuse by cause (newer, floor, epoch) x arrival (direct, relayed) x host;
- shadow evaluation of each source set (slot; +ACK; +R2T; +sync-before-R2T) on the
  same command: answers claim 4 from one run;
- histograms: owner counter - ticket; newest - ticket; slot reuse distance per queue;
  relay lag (counter in completion - last_seen); lock wait and hold (TSC); index size,
  evictions.
- Workloads: fio (i) same block sync QD1; (ii) randwrite QD32, libaio and io_uring,
  1 and 8 jobs; (iii) sequential 128 KiB; (iv) 16 jobs zipf on a small range; then
  pgbench with synchronous commit, MySQL with flush at commit, etcd put, fsync-heavy
  fio on ext4 and xfs; mixed read/write. Each with round-robin and queue-depth.
- Limit of count_only: it accepts the write, so it shows first-attempt decisions only.
  It cannot show retry chains, added latency, exhausted retries or storms.
Phase 2, enforce in the lab, four builds on the same hardware: (A) SPDK single
primary; (B) per-volume primary; multi-active with tickets off; multi-active enforce.
QD1 p50/p99 latency, IOPS at QD1/32/128, CPU per IO on relay and owner, host retries
and errors, journal aborts.
Phase 3, failure drills: kill, power-off, freeze 10 s / 40 s, and restart of an owner;
partition relay-owner. Record the longest host write, IO errors, commands per second
during the outage, path resets, time to resume, for each relay behaviour (path error,
hold, ANA inaccessible).
Suggested gates: no IO error in a soak with failovers; sync-commit p99 within an agreed
factor of (A); pause no longer than today's 6-14 s.

## 12. Design changes I would recommend

1. Do not make every controller optimized for one namespace. Pick one of:
   a. per-volume primary with the volume's lvols on that node (no hop, no tickets);
   b. per-volume front end over spread slices (hop stays, single entry, no tickets,
      per-volume fence at the slice owner);
   c. if one volume must scale past one node: export each slice lvol as its own
      namespace, optimized only on its owner, and stripe on the host (dnv's CSI node
      plugin controls the host). No relay hop, no cross-path race in steady state.
2. If multi-active stays: linux profile + ACRE only (reject hosts that do not enable
   ACRE or use one IO queue with a scheduler); CRD override; slot value per owner;
   queue-depth policy + ACK source; sync before R2T; no association drop on epoch
   change; ANA inaccessible + bounded hold on owner loss; owner thread per slice; small
   pooled index; error mapping through raid0.
3. Run phase 0 and phase 1 before deciding.
