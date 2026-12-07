# Corrections: statements that later checks changed

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](README.md).

The evidence files under `evidence/` are a record of what each reader said on a day. They are
not edited. This file lists every statement that a later check changed, so that nobody builds
on the first version. The briefs under `topics/` are meant to state the corrected facts; where
a brief still shows a first version, this file and the evidence win.

How to use it: before you rely on a finding from an evidence file or from one of the two
opinions, search this file for its subject. Parts A to D list statements that were wrong or
incomplete. Part E lists points where readers disagree and nothing settles it. Part F lists the
conditions and details that the re-checks, and a few later checks, added to claims they
confirmed. Part G lists premises in the author's own messages that the investigation found do
not hold as stated.

Part H, added on 2026-12-05, lists earlier statements that round 5 changed. Its short names are
explained at its start.

Part I, added on 2026-12-06, lists statements that the blobstore prototype's tests changed.
Unlike parts A to H, its rows rest on tests (unit tests on the desktop), not on reading, so the
sentence below that nothing was built or run does not cover part I. Its start says which tests
ran and where their results are.

Short names: "re-check" means a round 2 file under `evidence/round2_verification/`; "round 3"
means a file under `evidence/round3_custom_modules/`; "round 4" and "spot check S1 to S3" mean
`evidence/round4_closing_checks/reviewer_spot_checks.md`. A round 1 short name such as
`lvol-core` is a file under `evidence/round1_spdk_source/` or `evidence/round1_context/`. "The
check of the briefs" means the checking round of 2026-12-04 whose results are in
`raw/record_making/check_briefs_result.json`; a point it found is listed here only after it was
read again in the evidence or in the SPDK tree. The author's second custom module is called the
suspend module, the gate, the switch, the pass-through or `dnv_switch` in the evidence; all
these names mean the same module.

Nothing was built or run. A correction below is a reading of code or documents, not a test.
Row numbers are stable: new rows get the next free number.

## A. Round 1 findings corrected by the round 2 re-checks

| # | First said | Corrected to | Where |
|---|---|---|---|
| A1 | SPDK raid1 has no way to start when a member that its superblock expects is missing (`raid-assembly-rebuild` Q2-online, `raid1-io` X-assembly). | No supported way: no timer, no force-start RPC. Two stock workarounds follow from the code (read, not run), both unsafe if anything reads the array meanwhile: add a stand-in bdev that carries the missing member's UUID (it is counted as in sync), or delete with `--clear-sb` and create a new array over the survivors. | re-check `spdk_raid-assembly.md` R2.1 |
| A2 | After a restart a raid1 rebuild never restarts by itself (`raid-assembly-rebuild` Q5-scope). The opposite, too broad: a member that returns "is re-added by itself at examine and rebuilt whole" (`dnv-arch` 4). | True for a new replacement bdev. A former member whose bdev registers again while the array is online is re-added and rebuilt in full with no RPC, when auto-examine is on; that path has no guard against a rebuild that is already running (R1.6). With bdev_nvme's default `ctrlr_loss_timeout_sec` of 0 a lost connection does not unregister the member bdev, so a failed member whose bdev stays registered comes back only through `bdev_raid_add_base_bdev`; re-attaching its controller registers the bdev again and enters the examine path. A new target that received a superblock copy during an interrupted rebuild is refused until that superblock is wiped. | re-check `spdk_raid-assembly.md` R2.2 and other findings; `spdk_raid1-durability.md` R1.6 and other findings |
| A3 | A thin lvol never acknowledges the write that triggers an allocation before its mapping is on the device (`lvol-core` Q1a). | True when the metadata writes succeed. On error paths it does not hold: a failed write of a new extent page is ignored by the next step, and a failed metadata sync reports its error only to its first waiter. | re-check `spdk_lvol-write-path.md` L1.1 |
| A4 | A successful `nvmf_subsystem_remove_host` means no write of that host is in flight or can arrive (`nvmf-target` Q3-remove-host); it "removes the host and then disconnects its controllers" (`dnv-arch` 12). | True under two conditions the first report left out: the subsystem must not allow any host, and the NQN must be on the list. After a timeout (15 s by default) the RPC returns an error, the NQN stays off the list, and a second call fails at once without waiting for anything. The caller must then poll `nvmf_subsystem_get_controllers`. The guarantee holds only inside the SPDK process that ran the call: an SPDK initiator that loses its connection completes its own outstanding requests as aborted, so a fence on a CN can succeed while a write that the CN passed on still runs on a DN. | re-check `spdk_nvmf-fence-and-errors.md` N1.1 and other findings |
| A5 | Only five bdev_nvme settings are per controller (`bdev-nvme` X1-global-options). | The six process-wide options are right. The per-controller list is longer (digests, connect timeout, queue count, keys, host address, and more). The three per-controller timeouts can be set at attach only. Multipath policy, selector and min_io are fixed at creation and must be equal for all paths under one name. | re-check `spdk_bdev-nvme.md` B1.4 |
| A6 | The target never touches IO that is already in the bdev layer when a host goes away (the ticket spec's statement, as `ticket-map` A-q read it); it has no check for a command identifier that is still outstanding (`ticket-map` A-p). | True for a plain disconnect. But when a host resets or shuts down its controller, the IO queues have not drained after 10 s and the admin queue is still connected, the target sends a bdev reset to every namespace bdev (`nvmf-target` Q4-teardown had named this path). There is no command-identifier check, but a queue id cannot be used again while its old commands are outstanding. | re-check `spdk_ticket-plumbing.md` T1.5 |
| A7 | A controller node must busy-poll on every core because the NVMe/TCP initiator has no interrupt mode (`nvmf-target` Q11-threading-interrupt). | The initiator limit is confirmed. "Every core" is too strong: with the dynamic scheduler at least the main core spins, not necessarily every core. SPDK's scheduler page, which covers that switching, calls it experimental (`ops-engineering` OPS-07). | re-check `spdk_nvmf-fence-and-errors.md` N1.6 |
| A8 | Linux changes the generation part of the command identifier at every submission of a request (the reviewer's own wording of claim H1, from memory). | It advances when a completion for the request is processed, not at submission, as the ticket spec's section 18 already says. It does not advance when the host cancels a request. | re-check `linux-host-mechanics.md` H1 |
| A9 | On a path error Linux resubmits on another path (the ticket spec, section 11; the claim as put to the re-check). | It resubmits through the path selector at once, with no delay and no limit, but the selector does not avoid the path that returned the error; only an ANA status or a controller that is not live removes a path. Failover needs a status without the do-not-retry bit, a request without a fail-fast flag, and a retry count below the limit: a path status with the do-not-retry bit is not failed over at all, and the IO ends with an error. | re-check `linux-host-mechanics.md` H4, H7 |
| A10 | Round robin alternates a single thread's writes strictly over the paths (the claim as put to the re-check; `ticket-liveness` TL-01 assumes it). | It picks the next path for every bio, and flush bios count. With exactly two paths and a write-cache flag, a write-then-fsync loop puts every write on one path. In the plan's stack hosts see no write cache, so flush bios do not move the cursor. Split writes, a failover (which clears the cursor) and other IO on the same NUMA node still move it, so strict alternation is not assured. | re-check `linux-host-multipath.md` M2 |
| A11 | When no path is usable, Linux queues IO only if a controller may come back (the claim as put to the re-check). Two round 1 statements rest on what the host does when no path is usable: `ticket-safety` all-paths-drop, from memory ("Linux then queues I/O while a controller is reconnecting"), and `ticket-liveness` TL-07 with its notes (`raw/reader_notes/round1/ticket-liveness.md`, section 8), whose owner-loss rule has the host wait quietly while every path is ANA inaccessible. | On 7.0 live controllers count too, so IO waits without limit when every path is only ANA-blocked. Linux 7.3 has the same rule (spot check S3, read in the author's 7.3 tree). Mainline at 7.4-rc5, read on 2026-12-04, fails such IO at once. Which release first carries the new rule is not known. So TL-07's owner-loss rule holds on 7.0 and 7.3, not on a host with the 7.4-rc5 rule (C17). The case of all-paths-drop, a controller that is reconnecting, counts on 7.0 while `fast_io_fail_tmo` is off, the default. | re-check `linux-host-multipath.md` M3; round 3 `attack_spdk-integration-skeptic.md` ana-kernel-dependent; round 4 S3 |
| A12 | A path in ANA "change" is used again when the transition time has passed (the claim as put to the re-check). | Never because time passed. After twice the transition time the host resets that controller. The path is used again only when a log read shows optimized or non-optimized. An ANA status that carries the do-not-retry bit is not failed over. | re-check `linux-host-multipath.md` M5 |
| A13 | SPDK publishes three releases a year and the January one is the LTS (`ops-engineering` OPS-05; repeated without the 2025 exception in round 3 `attack_spdk-integration-skeptic.md` lts-pin: "only January releases are"). | The policy is as stated. Practice differed in 2025: there was no v25.01 and v25.05 served as the LTS. The LTS on 2026-12-04 was v26.01. v26.09 is not an LTS; its support ends when v27.01 appears. | re-check `prior-art-recheck.md` P9 |
| A14 | The first cost analysis of the ticket design (`ticket-liveness`) rested partly on memory of the Linux host. The ticket spec itself describes the `linux` slot key with "Fresh tickets on Linux" (section 6.2), and says that "a ticket is normally milliseconds old" (10.4) and that "the host's retry finds a fresh ticket" (11). | Its main claim held (a synchronous rewrite of one block is refused once per write). The Linux details were re-read in source: a tag comes round every 16 commands per queue at queue depth 1; a path device with one hardware queue gets the mq-deadline scheduler, and then a retry lands on another tag. So a slot was last completed 16 commands earlier on that queue, or long ago if it was not visited again, and the spec's retry needs "no IO scheduler on every path device" as a stated host requirement. All rates in that report are from a model, not measured. | re-check `linux-host-mechanics.md` H2, H6 and other findings |
| A15 | Reset on an lvol always fails (`lvol-features` Q11c, X1 and its summary; repeated in round 3 `facts_blobstore-patches.md` C9-other). | The bdev layer completes the reset as success without calling the lvol module if no IO is outstanding, at once or within 5 s; only if IO is still outstanding after 5 s does the lvol handler fail it. Neither path reaches the lvol store's base, and the blobstore's device interface has no reset. | re-check `spdk_ticket-plumbing.md` T1.4 |
| A16 | Free clusters read zeros if the clear method is "write zeroes" or if unmap returns zeros all the way down, so that keeps the tenant promise (`lvol-features` Q11d; `ops-engineering` OPS-10, whose rule is "create lvstores and lvols with clear_method=write_zeroes, or prove ... that unmap returns zeros"). | Not complete. A whole-cluster host unmap of a thin lvol releases the cluster after a device unmap only, whatever the clear method; an unmap "clear" on a base without unmap does nothing and reports success; a failed clear at creation is not reported; clusters freed after a failed allocation are not cleared. Round 3 lists six paths that free a cluster uncleared, among them crashes during a delete and after a copy-on-write copy, and growth. | re-check `spdk_lvol-write-path.md` L1.3; round 3 `facts_blobstore-patches.md` C1-no-patch-alternative |
| A17 | "bdev_nvme does not reconnect by default" (`ops-engineering` OPS-03, from the schema text "0 means no reconnect"). | Wrong. With the defaults a failed controller is never deleted and is retried again and again without back-off: after a failed reconnect the admin poller starts the next reset as soon as it sees the error again. IO is not held during a reset. The schema text does not describe the code. Set `reconnect_delay_sec` above 0 to avoid the tight loop. | `bdev-nvme` Q2-defaults-first-disconnect; re-check `spdk_bdev-nvme.md` other findings (with B1.2) |
| A18 | With defaults only the kernel's TCP retransmission limit ends the connection to a silent target, after roughly 15 minutes (`bdev-nvme` Q1-defaults-keepalive and Q11-stall; the 15 minutes from memory). | Only when sent data stays unacknowledged (a dead host or a cut network). SPDK sets no TCP keepalive, and TCP_USER_TIMEOUT only when `transport_ack_timeout` is set. If the target's kernel keeps acknowledging while the target's SPDK process hangs, nothing ends the connection. | re-check `spdk_bdev-nvme.md` B1.1 |
| A19 | What Linux compares to accept a second path: subsystem NQN, a controller ID not yet used, the multi-controller bit, the NSID and UUID, NGUID and EUI64 (`nvmf-target` Q1-identity, from memory). | Right but not complete (v7.0). The command set identifier must be equal too, and the subsystem NQN compared is the SUBNQN of Identify Controller. A duplicate controller ID or a missing multi-controller bit fails the whole connect; the controller-ID check runs at the first connect only. If the identifiers differ for the same NSID, the new controller stays connected without a path; if they change on an existing path at a rescan, that path is removed. | re-check `linux-host-multipath.md` M4 |
| A20 | The host reads the write-cache bit from Identify Controller when it connects or rescans (the claim as put to the re-check; `dnv-scope` 10 reports the same from dnv's docs). | The controller's bit is read only when the controller is set up (connect, reset, reconnect); a rescan applies the stored bit again. A path gets the write-cache flag only if that bit is set and the namespace does not report that no volatile write cache is present (a bit read for NVMe 2.0 and later). The multipath node takes the flag from its paths by OR and never clears it. | re-check `linux-host-multipath.md` M6 |
| A21 | The Linux fix series for the ghost write (TP8028 cross-controller reset, TP4129 hold as fallback) "reached v5 on 2026-07-11", with no later version found (`prior-art` d1). | v6 (2026-09-20) and v7 (2026-11-13) followed, with review mail still arriving on 2026-12-03; nothing was merged by 2026-12-04. TP4129 is part of NVMe Base 2.1; TP8028 is a separate proposal, part of Base 2.3. | re-check `prior-art-recheck.md` P7 |
| A22 | The ticket-safety reader's amended rules make the ticket spec safe in the plan's topology: one ticket component per owner, the slice's ownership term as epoch, a floor set above every earlier counter value, per-slot invalidation instead of dropping host associations, a fence with drain, an in-sync set in etcd, a resync after an owner change (`ticket-safety` recommendations; the rules A1 to A11 as put to the breaker). | Not sufficient as worded: nine schedules still lose or corrupt data, three with high confidence. D1: term and floor close the owner-change hole only if they are created after the old owner can no longer acknowledge, and only if the stored epoch names the counter space it came from. D2: the term must change in etcd before the cut, so that the old owner's shrink of the in-sync set fails; the cut must reach every earlier term and include a confirmed leg of the recorded in-sync set; "a quorum of confirmed legs" is the wrong test; a deposed owner still writes to uncut legs and serves reads from them. D3: per-slot invalidation is safe on two conditions: on a term change a relay replaces its last-seen value instead of taking the larger one, and start tickets are invalidated too; "refused once" fails while the new owner is not yet serving, and a same-slot retry needs no IO scheduler on the host. D5: per-owner tickets keep the argument only inside one ownership term and one block-to-slice layout. Multi-active is set aside (decision 1). | re-check `ticket-design-breaker.md` D1, D2, D3, D5, its schedules and its rules (a) to (j) |
| A23 | bdev_nvme resends failed IO after a reconnect by default (the ticket spec, section 3, marked "verified"; repeated in `prior-art` d2: "bdev_nvme resends by default (retry count 3 in 26.09)"). | Only under conditions. With the default retry count, IO that failed with a path error, or was aborted by an unexpected disconnect, is queued again. A reset that bdev_nvme starts itself (timeout action, bdev reset, reset RPC) fails the in-flight IO with the do-not-retry bit. With the default `reconnect_delay_sec` of 0, a write on a single path is sent again only if the reconnect has ended when the retry fires; with a delay above 0, or a second connected path, it is always sent again. With a retry count of 0 nothing is sent again. | re-check `spdk_bdev-nvme.md` B1.2 and other findings |
| A24 | Set `enable_flush` on B, C and D, because bdev_nvme completes a Flush locally unless it is set (the ticket spec, section 17). | In the plan's stack the setting changes nothing. No Flush passes an lvol: the lvol bdev does not support FLUSH, a raid reports it only if every member does, and the target answers a host Flush with success when the namespace bdev lacks it. Hosts are told there is no write cache, so they normally send no Flush (part F, L1.4). Even with `enable_flush`, bdev_nvme sends a FLUSH only if the remote namespace reports a cache. The author's decision 2 (no drive cache) leaves flush out of the design (D3). | `ticket-safety` flush-stops-at-lvol; `lvol-features` Q11c; re-check `spdk_ticket-plumbing.md` other findings; `spdk_lvol-write-path.md` L1.4 |
| A25 | A thin lvol updates its metadata before the first write into a cluster completes, "which closes dm-thin's commit window" (`ops-engineering` OPS-10; its claim check 1 says the same). | Not fully. When the metadata writes succeed, the write that triggers an allocation waits for its mapping. A second write into the same new cluster, from any thread, can be acknowledged before the mapping is durable. The window lasts until every metadata write of that allocation has completed, and a crash then loses that write (upstream issue 2144, closed without a fix; open review 29556 maps the cluster only after the page is written). On error paths a write can be acknowledged with no mapping on the device (A3). Opinion 1 said the same (D9). | re-check `spdk_lvol-write-path.md` L1.1, L1.2; round 3 `facts_blobstore-patches.md` C9-allocation-window |
| A26 | Use the external-snapshot clone plus `bdev_lvol_inflate` for clone, transfer and side migration; check first whether unwritten ranges can be skipped (`prior-art` g1 and its recommendations). `dnv-arch` 11 named these RPCs as pieces to check, without reading what they do. | Nothing can be skipped. For an external-snapshot clone, inflate and decouple read and write every cluster that the lvol has not allocated itself, holes included, because a bdev-backed device always answers "not zeroes". The lvol ends thick. The copy runs one cluster at a time, with no throttle, cancel or progress report. Opinion 2 advises a separate clone module (D11). | re-check `spdk_lvol-load-growth-snapshot.md` L2.4; `lvol-features` Q4-inflate-decouple, Q7-dm-clone-comparison |
| A27 | After an owner crash the unclean scan can read a cluster as free from one leg while the blob's open reads it as owned from another; the cluster "is later given to a second volume" (`lvol-features` Q11e). Round 3 said instead that such a blob ends the whole load with "Error in iterating blobs" (`attack_layering-and-shape-skeptic.md`, schedule "The resync source changes while the lvstore loads"). | Neither, as stated. In 26.09 the blob's open fails, because its extent page names a cluster that is not in the used-cluster map, and the load skips that blob and goes on. The store loads without that lvol. Two owners of one cluster arise only if the store then serves writes, gives that cluster to another blob, and a later load reads the page version that names it; recovery marks the cluster used without a check. The rule that both attacks ask for stands: resync the lvol store's metadata area before the load (B15, C7). | re-check `spdk_lvol-load-growth-snapshot.md` other findings (the first, on a stale clean flag); round 3 `attack_mirror-protocol-breaker.md` schedule 9; checked in the SPDK tree: `lib/blob/blobstore.c` lines 864-867 (the open check) and 9407-9431 (the iterator skips a blob that fails to open) |

## B. Earlier statements corrected by round 3, round 4 or the check of the briefs

| # | First said | Corrected to | Where |
|---|---|---|---|
| B1 | Several lvol stores load side by side, so many small slices cost only the time of the largest one (`facts_blobstore-patches` C2-read-counts; "loads run side by side" also in `attack_layering-and-shape-skeptic.md`, could-not-break). | All lvol stores of a process load on the one app thread. The reads of the scans overlap, but the work per page queues on that thread, so the time of a whole-node takeover is nearer the sum over all slices. The time per page rests on assumptions that differ: 2 to 5 microseconds of app-thread work per page (the integration skeptic; the layering skeptic used 3 to 5), 100 microseconds per serial read (round 3 facts), 0.2 to 0.3 ms per read (round 1, `prior-art` f2). All are computed; none was measured. | round 3 `attack_spdk-integration-skeptic.md` scan-sum-on-app-thread; `attack_layering-and-shape-skeptic.md` L4 |
| B2 | SPDK's in-tree raid and passthru modules use only public headers (the reviewer's own check, repeated as an "established fact" in the round 3 questions). | Their data paths do. Their RPC files include a header that the SPDK build generates and does not install, and raid includes an internal trace header. An out-of-tree module writes its RPC decoders by hand. | round 3 `facts_module-api-and-suspend.md` Q1-internal-headers |
| B3 | A bdev takes one exclusive write claim, so one bdev cannot serve two users (the round 3 questions, "established fact" 2; opinion 1: "SPDK lets a bdev be claimed once"). | True for the claims that the raid module and the NVMe-oF target take. The bdev layer also has keyed shared-writer claims; no module in the tree uses them (`raid0-shared` X2-claims had named the shared type as a patch route). | round 3 `facts_module-api-and-suspend.md` Q2-facilities-1; re-check `spdk_nvmf-fence-and-errors.md` N1.5 |
| B4 | Set bdev_nvme's `timeout_us` with action `reset` to bound a leg's IO to 2 or 3 seconds (`bdev-nvme` Q11-stall and its advice). `raid1-io` Q4 and its work list also have the agent set bdev_nvme timeouts on every leg, `timeout_us` and an action among them. | That path first reads a controller register with a synchronous admin command on the IO thread. Against a target that answers nothing, the thread can spin for up to the admin timeout (30 s by default, and no bdev_nvme RPC sets it). Bound a leg with `transport_ack_timeout` plus the mirror's own deadline and `spdk_bdev_reset()`, or attach legs through the C API with a short admin timeout. Not run. | round 3 `facts_mirror-needs.md` Q2-settings; re-check `spdk_bdev-nvme.md`, other findings |
| B5 | md records a member's failure before it acknowledges the write that found it (said from memory in `raid-assembly-rebuild` Q4-ack-before-record; "the failure record before the ack" as part of parity with md in `prior-art` e2). | Only without failfast. With failfast, which dnv sets on every member, the failing request completes without waiting for the superblock update; only new writes wait for it. | round 3 `facts_kernel-raid-designs.md` Q4-write-failure |
| B6 | A mirror can end a stuck leg write with abort (`bdev-nvme` Q1-timeout-action lists abort as an option); a mirror can "bound leg IO with its own timeout, abort it" (round 3 `facts_module-api-and-suspend.md` Q2-facilities-2, from the round 3 questions' fact 2); bound a suspend's drain with "leg timeouts and abort below" (`facts_kernel-raid-designs.md` X-dm-suspend); bound a quiesce with "the module's own spdk_bdev_set_timeout plus abort or reset of the base" (`facts_module-api-and-suspend.md` Q3-drain). | Abort cancels nothing when the remote namespace is an lvol: the answer is "not aborted". The only call that forces completion is a reset of the leg's controller, and that fails the in-flight IO of every leg on that controller (every leg on that disk node with one controller per disk node). `spdk_bdev_set_timeout()` counts whole seconds and only reports; it completes nothing. | round 3 `facts_mirror-needs.md` Q2-abort, Q2-reset, Q2-set-timeout; re-check `spdk_bdev-nvme.md` B1.6 |
| B7 | One page of the lvol store's used-cluster bitmap covers 32,768 clusters (re-check `spdk_lvol-load-growth-snapshot.md` L2.2: "the next 32,768-cluster mask page"), or "about 32,700" (`lvol-features` Q9a; round 3 `facts_blobstore-patches.md` C8). | 32,728 clusters: a 4,096-byte page less the 5-byte header of the packed mask structure, times 8 bits. L2.2's own formula, 8 x (M x 4096 - 5), gives the same. Checked for this file in `lib/blob/blobstore.h` lines 262 to 272 (the structure is packed). | round 3 `attack_layering-and-shape-skeptic.md` L10 |
| B8 | The default leaves "about 2 to 12 percent" of room to grow (`lvol-core` risks); "a few percent to 12% by default" (opinion 1). | Right for large stores only (1 TiB: 12.5 % at 4 MiB clusters, 3.1 % at 1 MiB; 500 GiB at 4 MiB: 2.4 %). The room is the rest of the last reserved bitmap page, so a store of fewer than 32,728 clusters can grow to 32,728 clusters from any start: about 32 GiB at 1 MiB clusters, 128 GiB at 4 MiB. | re-check `spdk_lvol-load-growth-snapshot.md` L2.2; round 3 `attack_layering-and-shape-skeptic.md` L10 |
| B9 | Reserve metadata at creation for the largest size, because "a grow past the reserve fails" (`dnv-arch` 6); "the lvstore's metadata reserve is chosen at creation for the largest planned size" (draft R8). | Stock code has no separate growth reserve. The room follows from the metadata page count, that is from the ratio, so room for N times the size needs ratio 100 x N, and the store carries the metadata region and the unclean scan of its final size from the first day. The ways out: a growth-reserve option (about 60 to 70 lines by one reader's estimate, no change of the on-disk format) or a limit of 32,728 clusters per slice. | round 3 `attack_layering-and-shape-skeptic.md` L10; `facts_blobstore-patches.md` C8; `attack_spdk-integration-skeptic.md` scan-sum-on-app-thread |
| B10 | Each NVMe/TCP connection pins "roughly 1.5 MiB per leg connection" on the target (`ops-engineering` OPS-08). | An estimate of 0.65 to 0.9 MiB per queue pair (one TCP connection) at default queue sizes, from structure sizes; 512 KiB of it is the 128 in-capsule buffers of 4,096 bytes. The 1.5 MiB counts two queue pairs, the admin queue and one IO queue (the ops reader's notes, `raw/reader_notes/round1/ops-engineering.md`, section 1). Not measured. | `nvmf-target` Q11-limits-memory (about 0.9 MiB); round 3 `attack_layering-and-shape-skeptic.md` L5 and `attack_spdk-integration-skeptic.md` channels-and-connections (20 and 27 GiB on the DNs for 30,720 connections, about 0.65 and 0.9 MiB each) |
| B11 | A caller can tell a local path loss, a path or ANA status and a target-reported error apart with `spdk_bdev_io_get_nvme_status()` (`bdev-nvme` Q10-error-map). | Only partly. The public call maps a plain failure (the IO was never sent) to the same Internal Device Error as a fault inside the DN; the DN's lvol flattens media errors to that status; the do-not-retry bit is not kept; a fence by host removal looks like a lost connection, and only namespace masking can be told apart. Who is fenced must come from the control plane. | round 3 `facts_mirror-needs.md` Q3-tell-apart, Q3-status |
| B12 | A tolerant close and an abandon-unload are optional patches (round 3 `facts_blobstore-patches.md` LIST; C7: "Carry the small lvol fix, or accept a process restart in the dirty-blob case"). On hot-remove of the base the store is unloaded and the unload's failed writes are tolerated (`lvol-core` Q9a). | Unavoidable unless a process restart is the accepted way to drop one slice. If a blob is dirty when the base fails, its close reports an error, the lvol stays counted as open, the store is never unloaded and the legs stay claimed until the process restarts, which fails over every pool on the node. Only -EIO is tolerated; other errors also leave the store loaded. | round 3 `attack_spdk-integration-skeptic.md` teardown-dirty-blob, patch-list-incomplete; `facts_blobstore-patches.md` C7 |
| B13 | The pass-through belongs directly above the mirror and below the lvol store, so that re-creating the mirror does not unload the store (round 3 `facts_kernel-raid-designs.md` X-offline-replacement); it holds IO there for mirror replacement (`facts_blobstore-patches.md` advice); it is needed between store and mirror to keep the store loaded while the mirror is rebuilt (`facts_mirror-needs.md` Q9-bdev-layer-rules). | Under an lvol store a hold can only wait (nothing has a timeout, and an error harms the store), and a hold that spans several RPCs has no way back if the agent dies in between. A membership change is one RPC inside the mirror, or one in-process swap RPC while the volume is held at the top. See C11 and C12 for the draft's version. | round 3 `attack_spdk-integration-skeptic.md` lower-hold; `attack_layering-and-shape-skeptic.md` L8 and schedule "A grow or a leg re-admission stops half-way"; `attack_mirror-protocol-breaker.md` O4; `facts_module-api-and-suspend.md` Q5-lvstore |
| B14 | Take lazy cleaning with whole-block dirtying from md's lockless bitmap (round 3 `facts_kernel-raid-designs.md` advice, Q2-fastpath-clean); "Dirty bits are cleared lazily" (draft R4). | Lazy cleaning is safe at a crash, but every failover is an unclean stop, so everything recently dirtied is resynced. Keep the needs-sync set small: clean promptly and do not dirty whole map blocks. With whole-block marking one touched 512-byte map block can mean 32 MiB or more to resync (computed). The kernel code comment that Q2-fastpath-clean quotes (md-llbitmap.c lines 409-411, v7.0) says the whole block is marked only when bits of it change within the idle time `barrier_idle`. | round 3 `attack_mirror-protocol-breaker.md` O6, could-not-break; `facts_kernel-raid-designs.md` Q2-fastpath-clean |
| B15 | After an unclean start, read a region that is not yet resynced only from the resync source, as md does (round 3 `facts_kernel-raid-designs.md` Q4-reads, advice; the draft's version is C7). | Not enough when the source can fail or a later start can pick another leg with the same label. Make a needs-sync region equal on all in-sync legs before any read of it completes, resync the lvol store's metadata region before the load, and record the source. | round 3 `attack_mirror-protocol-breaker.md` O6, schedule 9; `attack_layering-and-shape-skeptic.md` schedule "The resync source changes while the lvstore loads" |
| B16 | Reads are fenced if every leg the old owner can reach is cut before the new owner's first acknowledgement, or by a lease, or by a majority check per read (re-check `ticket-design-breaker.md`, rule (b) and the schedule "Stale read from a deposed owner"). | Cutting legs does not fence the reads that a thin lvol answers from memory: a deposed primary returns zeros for unallocated clusters with no leg IO, even when every leg is fenced. A lease is needed, as one verdict for the whole primary applied at the top of each volume, and the new primary always waits one lease after its last fence (see C8). | round 3 `attack_mirror-protocol-breaker.md` O7, schedule 10 |
| B17 | bdev_nvme must be patched: the retry count and the timeout action made per controller, because legs under raid1 and slice imports under raid0 need different settings (`bdev-nvme` X1-global-options and its work list), and a Host ID added to the attach RPC (`bdev-nvme` Q5-hostid-rpc and its work list). | No bdev_nvme patch is forced. With one active cntlr (decision 1) every bdev_nvme controller on a CN is a leg, so the process-wide options are enough. A fixed Host ID and a short admin timeout can be set by own code that attaches the legs through `spdk_bdev_nvme_create()` (part F, B1.5). | round 3 `facts_mirror-needs.md` Q2-settings; `attack_spdk-integration-skeptic.md`, what it could not break, and its corrected patch list; re-check `spdk_bdev-nvme.md` B1.5 |
| B18 | Stopping host IO at the top of a volume idles every layer below it, the lvol store's metadata IO included, so a swap lower down holds nothing (round 3 `facts_module-api-and-suspend.md`, advice list and Q5-lvstore). | True for host IO and the cluster allocations it causes. Writers below the top hold keep running: a clone module's copier still allocates clusters, the lvol store's unload still writes three bitmaps and the super block with clean=1, and the mirror writes labels, map updates, resync and rebuild data by itself. A hold for a snapshot must also pause and drain such writers (C16), and a demotion must freeze the mirror first (C13). | round 3 `attack_spdk-integration-skeptic.md` snapshot-vs-clone-writer, demotion-still-writes, and what it could not break |
| B19 | When its base is removed, an lvol store is unloaded and "left unclean" (round 3 `facts_mirror-needs.md` Q1-errors). | Only if the base fails the unload's writes; then -EIO is tolerated and the store is freed. A base that still takes writes gets the three bitmaps and the super block with clean=1, as at an orderly stop. If a blob is dirty, the store is not unloaded at all (B12). | round 3 `facts_blobstore-patches.md` C7; `attack_spdk-integration-skeptic.md` demotion-still-writes, teardown-dirty-blob |
| B20 | An IO that crosses a strip is guarded only by an assert, so in a release build it is undefined behaviour (`raid0-shared`, risk list). | raid0 logs an error and fails that IO; the assert fires only in a debug build. The same report's Q3a says so. Such an IO should not reach raid0 at all, because the bdev layer splits reads and writes at strip boundaries first (Q3a). The risk line's other example, adding a member to an offline raid0, was not read again. | `raid0-shared` Q3a; found by the check of the briefs (`topics/01`); checked in the SPDK tree: `module/bdev/raid/raid0.c` lines 95-99, in `raid0_submit_rw_request` |
| B21 | Of the eight open ("fix later") data-loss defects in section 5 of dnv's scope page, the three with no dnv-side fix are all kernel pieces: dm-thin, md RAID1 and dm-clone (`dnv-scope` summary; the reader's notes, `raw/reader_notes/round1/dnv-scope.md`, section 2). | A fourth open entry has no known fix either: a Kubernetes entry of section 5.4, "no way to fix it is known, since a detach names only the volume and the machine" (scope.md lines 861-862, quoted in the same report's finding 18). What holds: the three whose fix the page puts in the kernel, or for which it knows no cheap fix, are kernel pieces. | `dnv-scope` 18; the reader's notes, section 2, which list line 861 among the eight; found by the check of the briefs (`topics/06`) |
| B22 | "Mayastor's documentation says snapshots are not reconstructable after a node failure", and a restore needs every replica cloned from the snapshot (round 3 `attack_layering-and-shape-skeptic.md` L14). | The two pages quoted are DataCore Puls8 documentation (docs.datacore.com), read through a fetch tool. The readers took Puls8 as Mayastor's product documentation: round 1 used it for Mayastor's rebuild too (`prior-art` a5), and that reader's notes call it "Mayastor product docs". No evidence file quotes an OpenEBS page for these two points. | L14's own evidence lines; `raw/reader_notes/round1/prior-art.md` lines 206-207; found by the check of the briefs (`topics/08`) |

## C. The reviewer's draft design "R" of round 3, corrected by the three attacks

The draft is in `evidence/round3_custom_modules/draft_recommendation_R_as_attacked.md`. It was
never sent to the author. Opinion 2 and `topics/08_custom_mirror_gate_and_layering.md` carry
the corrected design.

| # | The draft said | Corrected to | Where |
|---|---|---|---|
| C1 | Start the mirror from any two fenced legs; the in-sync leg with the highest label is the source, because every in-sync set ever recorded has two of three legs (R4). | That premise is false in three places the draft itself creates: a start that finds one in-sync leg, the grant to run on one leg, and four legs during a migration. Corrected rules: only array labels rank; never write a label with fewer than two in-sync legs unless a grant covers it; with n legs and a floor of m, a start needs n-m+1 fenced legs; the grant is an etcd record. The layering skeptic counts the voters another way; see part E. | `attack_mirror-protocol-breaker.md` O1, schedules 1 to 3; `attack_layering-and-shape-skeptic.md` L11 |
| C2 | Labels are ordered by (term, generation) (R4). | Inside one term that key is not unique after a re-creation. Use (term, instance, generation), or never reuse a generation that was attempted. | `attack_mirror-protocol-breaker.md` O4, schedule 6 |
| C3 | A write is acknowledged when every in-sync leg succeeded (R4). | Complete a write only after every leg IO issued for it has ended, including the copy to a rebuilding leg and a leg past its deadline. The target frees the data buffers at completion. | `attack_mirror-protocol-breaker.md` O3, schedule 5 |
| C4 | A leg that failed can be retried and caught up inside the same term (implied by R4 and R5). | Only after its disk node shows no controller of the earlier connection. Otherwise a late write lands after the catch-up. Use the duplicate-host policy with a fixed Host ID and one listener per leg, or a new host NQN for every re-admission, removed with drain as at a change of term. The rule was written with one listener per leg; nobody fitted it to one controller per pair of CN and DN (D12). | `attack_mirror-protocol-breaker.md` O2, schedule 4 |
| C5 | One state byte per region; bits are never cleared while a leg is out; the bitmap is the rebuild progress (R4). | These cannot all hold when two legs are out at different times. Keep staleness per leg per region, or clear nothing (progress included) while any leg is not in sync and keep progress per leg. Add a "cleaned since" generation. | `attack_mirror-protocol-breaker.md` O5, schedule 7 |
| C6 | Lock-free fast path: read the region state with one atomic load, count in-flight writes per thread (R4). | The order matters: the writer raises its count before it reads the state; the cleaner marks the region, visits every thread, then clears. The kernel's lockless bitmap had this order wrong at v7.0. | `attack_mirror-protocol-breaker.md` O5, schedule 8 |
| C7 | After an unclean start, resync runs in the background, reads of regions that need sync go to the source, and the lvol stores are loaded meanwhile (R4, R5; the read rule came from the kernel-designs reader, see B15). | Make a region equal on all in-sync legs before any read of it completes, and resync the lvol store's metadata area before the load. Record the source; if it is lost, fail that start. | `attack_mirror-protocol-breaker.md` O6, schedule 9; `attack_layering-and-shape-skeptic.md` third schedule |
| C8 | A read lease inside the mirror, and the new primary waits only if a leg could not be fenced (R5). | A thin lvol answers reads of unallocated clusters from memory, without leg IO, so the lease must be one verdict for the whole primary, applied on top of each volume. The new primary always waits one lease after its last fence confirmation. | `attack_mirror-protocol-breaker.md` O7, schedule 10 |
| C9 | If the in-sync set would fall below two, IO is held and after a bound it fails (R4). | When a held write fails, its region must first be marked "needs sync" durably, and that mirror instance must never write a clean-stop flag. Under an lvol store a failure also leaves the store untrustworthy, so the path must be defined end to end. | `attack_mirror-protocol-breaker.md` schedule 11; `attack_layering-and-shape-skeptic.md` L2 |
| C10 | The disk node admits one term per side by its allowed host NQN (R5). | The admitted term must be stored on the disk node durably before the fence is confirmed, and a restarted disk node must admit nobody until it has read it. A per-slice term in the host NQN also means one controller per leg; one controller per pair of CN and DN with namespace masking avoids that. | `attack_mirror-protocol-breaker.md` schedule 12; `attack_spdk-integration-skeptic.md` channels-and-connections |
| C11 | The suspend module is built on `spdk_bdev_quiesce()` of its own bdev, with RPCs hold, attach, resume and set error (R3). | A quiesce cannot be bounded, cancelled or failed, and cannot hold IO that already failed below. On top of a volume the module needs a queue of its own, and every hold takes a deadline and an action. Under an lvol store there is no hold RPC: one in-process swap with checks and rollback. | `attack_spdk-integration-skeptic.md` quiesce-top-switch, lower-hold; `facts_module-api-and-suspend.md` |
| C12 | Membership changes are done by re-creating the mirror under a hold of the switch above it (R1, R4, R8, R9). | One RPC inside the mirror: quiesce its own bdev, write the label, swap the leg table, resume, roll back on failure. A hold that spans several RPCs under an lvol store has no way back if the agent dies in between. | `attack_mirror-protocol-breaker.md` O4; `attack_layering-and-shape-skeptic.md` L8 and second schedule |
| C13 | Demotion: set the top switch to error mode first, then tear down, so a deposed primary never writes (R3). | False as written. The lvol store's unload still writes its masks and a clean flag, and the mirror writes labels and map updates by itself. Give the mirror a frozen state that stops every leg write, and demote from the bottom up. Only the fence at the disk nodes makes "never writes" true. | `attack_spdk-integration-skeptic.md` demotion-still-writes |
| C14 | Zero a new cluster, but skip the zeroing when the first write covers the whole cluster (R6; proposed first in the `lvol-core` work list). | The skip is unsafe: the blobstore persists the mapping before the data, so a crash leaves a mapped cluster with old bytes. Drop the skip, or do it in dm-thin's order (data first, mapping after), which is a larger change. Without the skip the patch is about 30 lines in the blobstore plus about 40 of option plumbing, plus tests (one reader's estimate). At 1 MiB clusters the skip would never fire anyway, because the target's largest IO is 128 KiB by default. | `attack_mirror-protocol-breaker.md` O8; `attack_spdk-integration-skeptic.md` zero-skip-unsafe; `facts_blobstore-patches.md` C1-zero-on-allocate, C1-cost-and-interactions |
| C15 | The patch list: zero-on-allocate, a large-read recovery scan, a fail-stop flag, a no-space status (R7). | Missing: the allocation-window fix, a growth reserve independent of the metadata ratio, and a close that tolerates a failing base. Also strongly advised: the snapshot-race guard (review 29555) and a load RPC outside examine. The fail-stop flag is not needed if the layer under the store fails everything after its first error. The large-read scan is needed only if measured takeover time demands it; for pools of one volume a ratio of 10 to 25 cuts the pages with no patch. | `attack_spdk-integration-skeptic.md` patch-list-incomplete and its corrected list; `attack_layering-and-shape-skeptic.md` L4; `facts_blobstore-patches.md` LIST |
| C16 | The snapshot race is avoided by holding and draining the volume at its top switch (R7; `facts_blobstore-patches.md` C5). | True for host IO. A writer below that switch, such as the clone module's copier, still allocates. The hold must also pause and drain it, and the upstream guard (review 29555) should be carried. | `attack_spdk-integration-skeptic.md` snapshot-vs-clone-writer |
| C17 | For long work, set the namespace ANA inaccessible so that the host queues (R3). | That depends on the host kernel: 7.0 queues without limit, and 7.3 has the same rule (spot check S3); mainline at 7.4-rc5, read on 2026-12-04, fails the IO at once; which release first carries the new rule is not known. The state that makes such a host wait is ANA "change", which SPDK's target refuses to set. Remedies named: a few-line target patch that accepts "change", or removing the hosts on the demoting cntlr so that their controllers are reconnecting. IO already held gains nothing from the flip, because the target checks ANA only when a command enters. | `attack_spdk-integration-skeptic.md` ana-kernel-dependent; round 4 S3 |
| C18 | A slice grows by enlarging its legs and re-creating the mirror at the larger size under a hold (R8). | No hold is needed: a bdev may grow while open, and `bdev_lvol_grow_lvstore` works with IO running. Reserve the mirror's map area for the largest size at creation. Legs enlarged in place tie a slice to free space on its three disks; the other way appends mirrors through a linear map under the store. R8's "metadata reserve is chosen at creation" is the ratio in stock code (B9). | `attack_spdk-integration-skeptic.md` growth-needs-no-hold; `attack_layering-and-shape-skeptic.md` L9, L10 |
| C19 | Thin above the mirror is kept from dnv, with no comparison (R2). | Two shapes are workable. The comparison and the conditions for each are now part of the advice. | `attack_layering-and-shape-skeptic.md` L1 and its ranking |
| C20 | Load the lvol store with `bdev_examine` (implied by R1, R5; "loading by bdev_examine" needs no patch, `facts_blobstore-patches.md` C6 and LIST). | It works, but it returns before the load ends, reports no result, works once per bdev registration, passes no options, and while any load runs other bdevs cannot finish unregistering and the stock attach RPC does not answer. A load RPC in the lvol module is advised. | `attack_spdk-integration-skeptic.md` load-via-examine |
| C21 | Link a pinned SPDK LTS release (R1; also `facts_module-api-and-suspend.md` Q1-stability: "Pin an LTS release if point-release ABI stability matters"). | 26.09, on which every fact was read, is not an LTS. The last LTS, 26.01, lacks the host removal that waits and the duplicate-host policy; both arrived in 26.05. Develop on 26.09, pin 27.01 when it appears and check the facts again there. | `attack_spdk-integration-skeptic.md` lts-pin; re-check `prior-art-recheck.md` P9 |
| C22 | Nothing assembles by itself: every object is made by an RPC that carries its full configuration (R1). | bdev_nvme and lvol create bdevs on their own. A module also cannot load or unload an lvol store, give a store options, see which host sent an IO, set the do-not-retry bit, change its IO types or shrink after registration, or set ANA "change". | `attack_spdk-integration-skeptic.md` module-limits |
| C23 | The switch has the states active, held and error; standbys hold no mirror and no lvol store (R2, R3). | A namespace needs a bdev. If standbys show the namespace, the top switch needs a state with no base, whose size, block size, UUID and IO types come from its create RPC. A resize must reach the switch on every cntlr, and the block count may change only while it is not quiesced. A base with another block size, metadata format or IO types is refused. | `attack_spdk-integration-skeptic.md` standby-geometry |
| C24 | The agent sets the switch's error state by RPC (R3). | Too late: with default settings a Linux host gives up after five same-path retries within milliseconds. The rule belongs inside the top switch: on a failed completion from below, hold that IO and all later IO, report, and wait with a deadline for the control plane. Set the target's retry delay (`nvmf_set_crdt`) so that host retries are spaced. | `attack_spdk-integration-skeptic.md` auto-park |
| C25 | Check an "expected label generation" at start; a new term at every restart of the data-plane program; growth enlarges all three legs first; the label as one area (R4, R5, R8). | At takeover treat etcd's generation as a lower bound; keep equality for changes the live owner makes. A new term at every restart makes a crashed process wait for the worker, etcd and three DN agents; a fixed Host ID, the duplicate-host policy and a counter kept on the node might avoid it (not checked). Let a slice grow on two legs and enlarge the third before it rejoins. Two label slots with a checksum, and room for the largest map. | `attack_mirror-protocol-breaker.md` O9 |
| C26 | Clone and transfer use a separate `dnv_clone` module that fills a thin lvol, with its region map in a small lvol of the same store; a leg moves by mirror re-creation, copy first and switch after (R9). | The separate module and "copy first, switch after" stand. Costs not stated: a clone fill through a thin lvol writes every cluster twice (zeros, then data); the map lvol must be thick and zeroed at creation; each map update is one more durable write before the acknowledgement that depends on it. A leg move copies through the CN, where today DNs copy between themselves, and host writes wait for the rebuilding leg, so the leg deadline must cover it. | `attack_spdk-integration-skeptic.md` clone-costs; `attack_layering-and-shape-skeptic.md` L12, could-not-break |
| C27 | Order of work: switch and stripe first, then the mirror, then the takeover, clone last (R10). | Decide first where thin provisioning and a CSI clone live: with one pool per CSI volume every CSI clone is a full copy between pools. Opinion 2's order replaces R10. | `attack_layering-and-shape-skeptic.md` L13; `opinions/opinion_2_custom_modules.md` |

## D. Notes on the two opinions as they were sent

| # | The opinion said | Note |
|---|---|---|
| D1 | Opinion 1: an unclean lvol store load costs "roughly a minute per TiB over the network". | An estimate for the default settings (one metadata page per 4 MiB cluster, 0.2 to 0.3 ms per read, round 1, `prior-art` f2: 50 to 80 s for a 1 TiB slice). With a ratio of 10 it is a tenth. Round 3 assumed 100 microseconds per read (26 s per TiB at the defaults). With many stores the app thread's work per page, assumed at 2 to 5 microseconds, adds up over all stores (B1). No single time is a fact: nothing was measured. |
| D2 | Opinion 1: "Thick lvol as the side on a DN: Good". | Stands for the shape with thin above the mirror. Opinion 2 leans to thin lvols on the disk nodes instead (DECISIONS.md, O1). |
| D3 | Opinion 1: flush needs "drives with power-loss protection, or a flush path you add". | Settled by the author's decision 2: drives have no cache. That is an assumption; no drive was checked, and it does not give the 4 KiB atomic writes and the native Write Zeroes that the stack also needs (`TO_MEASURE.md`, item 5). |
| D4 | Opinion 1: the order of work under "What I would do". | Replaced by the order in opinion 2. |
| D5 | Opinion 1: with one active CN "a host's reconnect can be held until its old connection has drained (`dup_host_policy`)". | Reasoning from the code, not tested. It needs the host's Host ID to be stable and one listener per path. A hold longer than the host's 30 s timeout makes the host reconnect; see `topics/04`. Spot check S2: over NVMe/TCP the refused Connect carries Internal Device Error with the do-not-retry bit clear, so a Linux host tries again after each reconnect delay (10 s by default) and gets in once the old controller is gone. Read in code; not run against a host. |
| D6 | Opinion 2, rule 5: "never write a label that names fewer than two in-sync legs". | The exact rule adds: unless a grant recorded in etcd covers it. |
| D7 | Opinion 2: "The unavoidable patches are a few hundred lines". | The readers' estimate, about 350 lines plus the close fix, without tests. The upstream reviews named there were read on the web on 2026-12-04. |
| D8 | Opinion 2: "Nothing is needed in the NVMe-oF target, the bdev layer or `bdev_nvme`." | True for `bdev_nvme`. The integration skeptic's corrected list names two conditional exceptions: the target accepting the ANA state "change" (only for hosts with the 7.4-rc5 rule, if cutting the hosts is not wanted), and two small quiesce fixes in the bdev layer (only if quiesce is used under live IO). A module also cannot set the do-not-retry bit or pass a status up through an lvol; those would be core patches if the design wanted them (`facts_module-api-and-suspend.md` Q2-missing, questions). |
| D9 | Opinion 1: "No commit window. A thin lvol writes its allocation metadata before it submits the data write." | True for the first write into a new cluster when the metadata writes succeed. A second write into the same new cluster can be acknowledged before the mapping is durable (re-check L1.2; open upstream review 29556), and on error paths a write can be acknowledged with no mapping on the base (A3). |
| D10 | Opinion 1: an lvol store grows only into space reserved at creation, "a few percent to 12% by default". | Right for large stores; a store of fewer than 32,728 clusters can grow to 32,728 clusters (B8). |
| D11 | Opinion 1: for clone and transfer "the external-snapshot clone (`bdev_lvol_clone_bdev`) is the closer fit". | Inflate and decouple copy every cluster the lvol does not own, holes included, one at a time, with no throttle, cancel or progress report, and the lvol ends thick (re-check L2.4). Opinion 2 advises a separate clone module instead. |
| D12 | Opinion 2: rule 4 ("Use a leg again only after its DN shows the old connection gone (a fixed Host ID plus `dup_host_policy`).") together with "one `bdev_nvme` controller per CN–DN pair". | Rule 4 was written with one listener per leg (`attack_mirror-protocol-breaker.md` O2, schedule 4). The duplicate-host policy compares only the Host ID and the listener (re-check N1.2), so with one controller per pair of CN and DN it would act on all legs of that DN at once. Nobody fitted the rule to that; it is open (DECISIONS.md, O4). |
| D13 | Opinion 1: "A real fence. `nvmf_subsystem_remove_host` disconnects a host and waits until its IO has drained." | With the conditions of A4: "allow any host" off and the NQN on the list; an error after 15 s by default, after which the call cannot be repeated; and the guarantee holds only inside the one SPDK process. No fence call cancels IO that is stuck below the target. |
| D14 | Opinion 2's table: thin under the mirror needs "SPDK patches: Two, on the DN". | The readers' count, not a worked list: zero-on-allocate and a no-space status on the disk node (`attack_layering-and-shape-skeptic.md` L14). The same skeptic's effort estimate says "two or three small patches on the disk node" (L15). Nobody examined whether the disk node also needs the fix for a second write into a new cluster, or the close fix (DECISIONS.md, O1). |
| D15 | Opinion 2's table names thin under the mirror after "Mayastor, Longhorn"; the layering skeptic calls it the peers' shape (L1, L15). | For Mayastor the re-check confirmed it: thin provisioning and snapshots are features of each replica lvol, and a volume's replicas are all thick or all thin (P1). For Longhorn the re-check confirmed only a raid1 over replica lvols reached over NVMe-oF (P5); round 1 adds that its lvol stores sit on the disks under the raid1 and that it rebuilds with snapshots, shallow copy and set-parent (`prior-art` a1, g1). That Longhorn's replica lvols are thin was not read. |

## E. Points where readers disagree and nothing settles it yet

- **A gate bdev on the disk node.** One reader advises the suspend module in front of each
  side on the disk node, as today's per-cntlr dm-linear and dm-error fence
  (`facts_mirror-needs.md`, advice). Another points out that a bdev module cannot see which
  host sent an IO, so a per-CN fence on a disk node must be the target's host list or
  namespace masking, not the gate (`attack_spdk-integration-skeptic.md`, module-limits). A
  gate bdev for each CN on one side would get round that, but needs keyed shared claims,
  which no in-tree module uses and upstream tests only in unit tests
  (`facts_module-api-and-suspend.md` Q2-facilities-1). Both ways work on paper. Not decided.
- **The time of a whole-node takeover.** Round 3 settled the form (B1): the reads of the
  stores overlap and the app thread's work per page adds up over all stores. The time per
  page rests on three assumptions that nothing settles: 0.2 to 0.3 ms per read (round 1,
  `prior-art` f2, which gives 50 to 80 s for a 1 TiB slice), 100 microseconds per read
  (`facts_blobstore-patches.md` C2-read-counts), 2 to 5 microseconds of app-thread work per
  page (`attack_spdk-integration-skeptic.md` scan-sum-on-app-thread; 3 to 5 in
  `attack_layering-and-shape-skeptic.md` L4). It needs a measurement (`TO_MEASURE.md`, item 3).
- **Where the truth about leg membership lives.** The draft and opinion 2 keep the in-sync
  set in the labels on the legs, so a leg failure does not wait for etcd; etcd holds the
  term, the leg list and the one-leg grant (draft R5; `attack_mirror-protocol-breaker.md`,
  changes). The kernel-designs reader advises the membership truth in etcd, changed only by
  the worker, with the leg headers as a cross-check (`facts_kernel-raid-designs.md`
  Q9-assembly-remote, advice), and names the price: a leg failure stalls writes while the
  control plane is slow or down (risks). The ticket-design breaker also wanted the control
  plane's set to override what the legs record (`ticket-design-breaker.md`, rule (f)), and
  named the same price: with the set in etcd, an etcd outage plus one leg failure stalls the
  slice (other findings).
  Mayastor writes a replica's fault to etcd before it acknowledges (`prior-art-recheck.md`
  P3). Not decided (DECISIONS.md, O3).
- **The order of labels and etcd when the leg list changes.** The protocol skeptic: label on
  the legs first, etcd after (`attack_mirror-protocol-breaker.md`, changes). The layering
  skeptic: etcd first, in two phases; a start between the phases needs two of the old three
  legs and two of the new three (`attack_layering-and-shape-skeptic.md` L11). Both ask for
  one fixed order. Not decided (DECISIONS.md, O3).
- **Which legs count toward a start while a fourth leg exists.** The protocol skeptic counts
  fenced legs over all configured legs: with n configured legs and a minimum in-sync size of
  m, a start needs n-m+1 fenced legs; in the four-leg window of a move, 3 of 4 fenced, or a
  minimum of 3 in sync (`attack_mirror-protocol-breaker.md`, changes). The layering skeptic
  lets only the legs that the committed configuration lists as in sync count toward the two,
  and during a change of the three asks for two of the old and two of the new
  (`attack_layering-and-shape-skeptic.md` L11). Nobody wrote how the two rules fit together
  while a fourth leg exists. C1 states the first rule.
- **A leg that fails a read.** The draft keeps the leg and repairs the range under a range
  lock (draft R4). The kernel-designs reader would exclude the leg and catch it up from the
  region map, because over NVMe/TCP a leg read error is nearly always a path fault
  (`facts_kernel-raid-designs.md` Q4-reads). The readers agree only that a failed read is
  retried on another leg inside the mirror, because the blobstore never retries
  (`facts_mirror-needs.md` Q8-read-after-partial-failure). No attack settled it.
- **A leg that fails an unmap.** The kernel-designs reader: treat unmap as a write, so every
  in-sync leg takes it or is excluded (`facts_kernel-raid-designs.md` X-discard-semantics).
  The mirror-needs reader: an unmap error from one leg must not count as a leg failure
  (`facts_mirror-needs.md` Q5-unmap). It depends on whether the mirror relies on what the
  legs hold after an unmap.
- **Whether a gate under the lvol store is kept at all.** The layering skeptic and the
  blobstore-patches reader keep a module there as the store's load and unload handle, the
  latch on a first error, a teardown without writes and, if mirrors are appended, the linear
  map (`attack_layering-and-shape-skeptic.md` L8; `facts_blobstore-patches.md` C6, advice).
  The integration skeptic reduces it to one in-process swap RPC and asks for a load RPC in
  the lvol module (`attack_spdk-integration-skeptic.md` lower-hold, load-via-examine).
  Opinion 2 lets the mirror change its own legs, and the mirror-needs reader notes that the
  mirror can quiesce itself (`facts_mirror-needs.md` Q9-bdev-layer-rules).
- **Estimates that differ, with no measurement to settle them.** Memory for 30,720 TCP
  connections: 8 or 9 GiB on the CN, 20 or 27 GiB on the DNs
  (`attack_layering-and-shape-skeptic.md` L5; `attack_spdk-integration-skeptic.md`
  channels-and-connections). Memory of one lvol store channel: 92 or 96 KiB (L6;
  channels-and-connections).

The size of the zero-on-allocate patch, listed here before, is not a disagreement: without
the whole-cluster skip it is about 30 lines plus plumbing, and the skip in dm-thin's order
would be a larger change (C14).

## F. Refinements that the re-checks added to confirmed claims

A "confirmed" verdict of round 2 often adds a condition or a detail. Each line names the
claim's subject, the round 1 place that first said it where one is known, what the re-check
added, and its place. Round 4's spot checks S1 and S2, and one detail that the check of the
briefs found in the SPDK tree (R2.4), are listed with the claims they settle. The briefs carry
these details in their facts.

`evidence/round2_verification/spdk_raid1-durability.md`:

- R1.1, raid1's write rule (`raid1-io` Q1; `raid-assembly-rebuild` Q4-ack-before-record): a
  member is failed only when its write completes with an error; a submit error other than
  -ENOMEM counts that member and all later ones as failed without failing them, so a write
  can return FAILED with healthy members left. A write split at the rebuild offset needs one
  success per part. SUCCESS carries no sign that a member was lost.
- R1.2, failure recorded after the acknowledgement (`raid1-io` Q2-crash): a stale member looks
  in sync only if it is present at the next start (otherwise the array stays "configuring")
  and no survivor received the newer superblock; with the superblock off, the default,
  nothing is recorded.
- R1.3, no resync (`raid-assembly-rebuild` Q4: two reads of one block can differ): the
  superblock's state and flags fields are never used; reads go per channel to the member with
  the fewest outstanding read blocks, so differences show under concurrent reads, on another
  thread or after a member drops out; the only repair follows a read error.
- R1.4, the array left quiesced (`raid-assembly-rebuild` X-sb-write-fail-hang said it takes a
  second member failing the superblock write): easier to reach than that. While the array is
  quiesced the superblock write is the only IO to the other members, so a second member that
  fails it during the first one's removal hangs the array instead of degrading it; early
  errors inside the superblock write call (-ENOMEM, -EINVAL) take the same path; later
  removals queue behind it, and a clean shutdown probably hangs too (read, not run).
- R1.5, the invalid pointer during a rebuild (`raid1-io` X-rebuild-error-path: "probably a
  crash"): the outcome is undefined, not a certain crash; a failed member may stay in the
  mirror, or the failure handler may run on garbage; it applies to write, unmap and flush
  errors on any member, the rebuild target included, and to the second part of a write split
  at the rebuild offset; the unit test stubs the lookup.
- R1.6, the unguarded examine re-add (`raid1-io` Q9-one-rebuild): a release build starts a
  second rebuild that overwrites the first one's state; the add RPC's refusal has a small
  window; only turning auto-examine off stops the examine path.

`evidence/round2_verification/spdk_raid-assembly.md`:

- R2.3, member slots (`raid1-io` Q6-thresholds; `raid-assembly-rebuild` Q7-grow-replace): the
  one-rebuild limit is enforced only by the add RPC; "two members" means two slots at
  creation; no raid grow RPC exists.
- R2.4, no owner record (`raid-assembly-rebuild` Q10-ownership): a degraded array is assembled
  too; the claim is per process; a second assembler leaves only a warning; with auto-examine
  off nothing assembles until `bdev_examine`, which then pulls in by UUID only the other
  members that are already registered. A member that registers later is examined only if a
  `bdev_examine` call names it (found by the check of the briefs; checked in the SPDK tree:
  `module/bdev/raid/bdev_raid.c` lines 3784-3824 and 3915-3921, `lib/bdev/bdev.c` lines
  714-729 and 837-871; the integration skeptic read the same allowlist rule, "what it could
  not break").
- R2.5, raid0 losing a member (`raid-assembly-rebuild` X-raid0-member-loss): the raid0 is not
  freed; it stays "offline" with its claims, must be deleted before it is created again, and
  its namespace added again; with a superblock the returning member is rejected as "not a
  member".

`evidence/round2_verification/spdk_lvol-write-path.md`:

- L1.2, the second-write window: it lasts until every metadata write of that allocation
  completes (extent page, blob metadata for a new extent page, super block if the store was
  clean); a slow leg stretches it; it applies on every thread; if the metadata write then
  fails, the second write stays acknowledged.
- L1.3, no zeroing of a new cluster: the earlier clearing has gaps (see A16); one small write
  can expose almost 4 MiB of old bytes at the default cluster size.
- L1.4, no flush: the target reports a volatile write cache only if some namespace bdev has
  one, or if the subsystem has no namespace yet, and it refreshes that bit only while no
  controller is attached (`nvmf-target` Q10-flush; `lib/nvmf/subsystem.c` lines 448-454,
  2236 and 2286-2288). So namespaces must be added before hosts connect. lvol and raid
  have no write cache, so hosts normally send no Flush; bdev_nvme completes a FLUSH without
  sending it unless `enable_flush` is set and the namespace reports a cache; so in the plan's
  stack no Flush reaches the media. The code comment "SPDK always set volatile write cache bit
  to 1" is stale (`ops-engineering` OPS-01 quotes it as evidence). So "a host flush ends at
  the first lvol" (`dnv-arch` 8) is true only for a host that sends one.
- L1.5, no fail-stop: after the failure later writes go to a cluster that the allocator may
  give to another blob; writes queued behind the failed allocation fail too; an unwritten
  new extent page makes the blob fail to open and an unclean load fail.

`evidence/round2_verification/spdk_lvol-load-growth-snapshot.md`:

- L2.1, the unclean scan (`lvol-core` Q4a; `lvol-features` Q8c and its summary: one serial
  read per page, and every failover an unclean load): pages in a blob's extent table are read
  as one batch per blob, some pages twice, so the scan is at least one read per page; clean=0
  is written at creation, by the first metadata write after each load and by a grow; clean=1
  only by an unload; a recovery load does not rewrite the super block. So a failover is an
  unclean load unless the store was loaded clean and its metadata has not changed since.
- L2.2, growth: the exact formula and examples (1 TiB at 4 MiB clusters to 1,151.8 GiB, at
  1 MiB to 1,056.0 GiB; 500 GiB at 4 MiB to 511.8 GiB; at ratio 200 the first store can reach
  about 2.125 TiB). One bitmap page is 32,728 clusters (B7).
- L2.3, the snapshot race (`lvol-features` Q2a-freeze-does-not-drain had named "a volume that
  already has a parent, or two threads allocating in the same 512-cluster range"): reachable
  in two ways, both with an extent page that already existed: copy-on-write on a clone or an
  external-snapshot clone (one thread is enough, so any second or later snapshot under write
  load) or an insert queued behind another operation on the same extent page (two IO threads,
  or a write and an unmap); a plain allocation with no copy and no queueing is safe.
- L2.4, inflate of an external-snapshot clone: every cluster the lvol does not own is copied,
  because a bdev-backed device always answers "not zeroes"; the call first checks for enough
  free clusters; the schema text of `bdev_lvol_decouple_parent` is wrong for such clones.
- L2.5, no owner record: the automatic load needs an unclaimed bdev with a valid lvol store
  super block; a name clash makes it fail; every load also deletes or rewrites blobs that
  carry an unfinished snapshot marker; auto-examine can be turned off only at startup.

`evidence/round2_verification/spdk_nvmf-fence-and-errors.md`:

- N1.2, the duplicate-host policy: it compares only the Host ID and the listener, not the
  host NQN; it covers NVMe subsystems only; it acts at the admin Connect, which is answered
  with Internal Device Error; a restarted SPDK initiator has a new random Host ID, so the
  policy does not hold it back. Round 4, spot check S2: over NVMe/TCP that refusal has the
  do-not-retry bit clear, so a Linux host (read in 7.3) tries again after each reconnect
  delay and gets in once the old controller is gone; not run against a host.
- N1.3, namespace masking (`nvmf-target` Q3-ns-masking): the drain covers every host's IO on
  that namespace and every admin command of the subsystem, Keep Alive included, and new
  connects wait too, with no timeout, so a drain longer than the keep-alive timeout can
  disconnect every host of the subsystem; afterwards the host gets Invalid Namespace with the
  do-not-retry bit and a namespace-changed event, and an SPDK initiator then unregisters the
  leg bdev, so a raid member is hot-removed, not only failed; the host is matched by NQN; the
  code needs `no_auto_visible` true, where the schema text says false.
- N1.4, Internal Device Error: the same mapping covers every bdev status but success, NVMe
  error, aborted and miscompare; with ACRE the target sets CRD to 1; raid0 does the same for
  flush and unmap.
- N1.5, claims: both use the old exclusive-write claim; a keyed shared claim exists in the
  bdev library and no module uses it; read-only opens still succeed; the limit is per process.
- N1.6, interrupt mode: bdev_nvme refuses TCP by transport type before it connects; the TCP
  target's interrupt mode needs the POSIX socket layer, not uring (busy cores: A7).

`evidence/round2_verification/spdk_bdev-nvme.md`:

- B1.1, a silent target: an unanswered Keep Alive leads to a reset only with `timeout_us`
  above 0 and action reset or abort (the 15-minute point: A18).
- B1.2, re-sends: only aborts from an unexpected disconnect are queued again; resets that
  bdev_nvme starts itself fail in-flight IO with the do-not-retry bit; with
  `reconnect_delay_sec` 0 a single-path write is sent again only if the reconnect has ended
  when the retry fires; "at most once" holds for TCP and RDMA; a retry count of 0 also stops
  in-flight IO from moving to another path.
- B1.3, a second path at run time: it needs the same NSID and identifiers, multi-controller
  support, a shareable namespace, and the same host NQN, multipath mode and policy; on a
  namespace mismatch the attach still answers success without adding a path; detaching a
  path aborts its in-flight IO.
- B1.5, the Host ID: only the RPC lacks a Host ID parameter; a program that calls
  `spdk_bdev_nvme_create()` can set it, so no SPDK patch is needed; the default host NQN comes
  from the same random UUID. Round 1 had asked for a patch in three places: `bdev-nvme`
  Q5-hostid-rpc and its work list; `ticket-map` A-n ("one new RPC parameter: about 30 lines
  plus the schema"); `ticket-safety` leg-single-writer ("a fixed host ID per owner (new
  code)"), whose summary counts the fixed Host ID among what SPDK lacks. See also B17.
- B1.6, a late write: with action abort the target answers "not aborted" for a write in an
  lvol and bdev_nvme then resets; only a write still waiting for a buffer in the target can
  be aborted; the reset fails in-flight IO with the do-not-retry bit and reconnects at once,
  while the target lets the old queues' IO run.

`evidence/round2_verification/spdk_ticket-plumbing.md`:

- T1.1, the passthrough option: the check is on the bdev's nsid field, which in the tree only
  bdev_nvme sets, so an out-of-tree module could pass; unhandled IO opcodes also go raw to a
  bdev that reports NVMe IO, which raid does not.
- T1.2, per-write side data: with the namespace directly on bdev_nvme a write carries the
  directive type and CDW13 out; lvol and raid1 drop them like raid0.
- T1.3, completion status: no bdev carries the do-not-retry bit or CRD upward; lvol reduces
  every result to success, no memory or failed; only a namespace directly on bdev_nvme
  returns the remote status.
- T1.4, reset on an lvol: see A15.
- T1.6, the spec's code points: two of them are internal, so changing them patches the
  library; the only public command hook is per admin opcode; SPDK's own initiator never
  enables ACRE, so an SPDK relay gets no CRD.

`evidence/round2_verification/linux-host-mechanics.md`:

- H2, the tag allocator: at the default queue size an NVMe/TCP path has 126 tags in words of
  16 (one of 14), so at queue depth 1 a tag comes round every 16 commands per queue and a
  whole CID every 256; the batched free path of nvme-pci is the exception.
- H3, same-path retries: the rule ignores ACRE; 5 retries mean at most 6 sends; fail-fast
  requests are not retried; the delay is CRDT[CRD-1] x 100 ms on one timer per path device.
- H5, a timeout on NVMe/TCP: recovery covers every queue of the controller, shuts the sockets
  first, then cancels each request with a path status that multipath fails over at once; no
  Abort, quiesce-time or cross-controller-reset code exists in v7.0, 7.0.14 or 7.4-rc5.
- H6, the default scheduler: mq-deadline needs to be built in or loaded; the count is the
  controller's IO queues; it applies to the hidden path devices; a host with one CPU or with
  `nr_io_queues=1` gets mq-deadline.

`evidence/round2_verification/linux-host-multipath.md`:

- M1, the numa policy (`ticket-liveness` TL-12: numa "sends a NUMA node's IO down one path"):
  NVMe/TCP controllers have no NUMA node, so the whole host uses one path; the module
  parameter sets the policy only for subsystems created later.
- M7, keep-alive: sent every 2.5 s with a 5 s timeout, so a silent target is noticed after
  about 5 to 7.5 s; a Keep Alive that ends with an error only stops further keep-alives.
- M8, a dropped association: any socket closing starts recovery of the whole controller;
  in-flight commands end with Host Aborted Command, unsent ones with Host Pathing Error; the
  first reconnect waits 10 s; a reconnect builds a new controller.

`evidence/round2_verification/prior-art-recheck.md`:

- P1, Mayastor's nexus: an experimental LVM pool backend exists without thin provisioning or
  snapshots; two nexus objects can exist briefly, never two serving ones; a snapshot is one
  lvol snapshot per replica. This confirms a round 1 statement made from memory.
- P2, Mayastor's fence: reservations are one of several layers (shutdown of the old nexus,
  a self-shutdown mark in etcd, host lists, self-shutdown on a reservation conflict).
- P3, Mayastor's fault record (`prior-art` a4 gave the one-replica rule after an unclean stop
  with no condition): the io-engine writes the fault to etcd itself and shuts the nexus down
  if that write fails; the last healthy child's fault is not recorded; "unclean" means no
  clean-shutdown mark and a nexus recorded as shared, and a nexus recorded as not shared is
  trusted with all healthy replicas (develop branch only).
- P4, Mayastor's partial rebuild (`prior-art` a2 and a5: an "I/O log"): the "log" is an
  in-memory bitmap of dirty segments, kept per core, not an ordered log; it dies with the
  nexus process or when the nexus is created again, and then only a full rebuild is possible;
  a faulted replica gets 10 minutes by default.
- P5, Longhorn's fork: the engine code attaches every replica over NVMe-oF, though the 2023
  design that `prior-art` a1 quotes allows a local lvol as a member; the delta bitmap
  lives in memory and is deleted when a timer expires; the fork is based on 26.05. This
  confirms a round 1 statement made from memory.
- P6, the Ceph gateway (`prior-art` c1): the failed gateway's RADOS clients are blocklisted;
  the new one waits for the OSD map, with a 30 s timer; two code paths skip the wait: a
  failed gateway that was only in the "Created" state, and one with no client addresses
  recorded.
- P7, the ghost write: TP4129 is in NVMe Base 2.1, TP8028 in Base 2.3; the TP8028 series
  leaves cases uncovered even after a merge (the version count: A21).
- P8, Mayastor's import time: "about three minutes" was measured at 32 MiB clusters on
  devices up to 20 TiB on a fast cloud disk; the page gives no figure for 4 MiB.
- P10, several active nodes per namespace (`prior-art` summary, item 1): no current
  open-source example was found, which cannot be proven exhaustively; one past exception:
  ceph-nvmeof 1.0.0, which made HA optional per subsystem, so that the gateways of a group
  could export one image with every path optimized; later versions forbid it.

`evidence/round2_verification/ticket-design-breaker.md`:

- D4, the 32-bit counter rebuild: the spec's prose forbids the update that its pseudo-code
  makes, and max() never undoes the jump; such tickets later pass as valid, a safety hole and
  not only a burst of refusals.

`evidence/round4_closing_checks/reviewer_spot_checks.md`:

- S1, the read of block 0 at raid create (`raid0-shared` X1-lba0-probe, one reader, not
  re-checked in round 2): confirmed. Creating a raid always loads a superblock from each new
  member, whatever the superblock option says; another raid's valid superblock makes the
  create fail; without the superblock option a member's block 0 is data. So two readers read
  it. The tenant case was not run.
- S2: see N1.2. S3: see A11 and C17.

## G. Premises in the author's messages that the investigation found do not hold as stated

The author's messages (`context/author_messages.md`) carry assumptions as well as decisions.
These rows list the assumptions that the investigation found do not hold as written, so that
nobody reads them in the messages and builds on them. The decisions themselves are in
`DECISIONS.md` and are not questioned here.

| # | The message said | What was found | Where |
|---|---|---|---|
| G1 | Message 1: "we can modify the spdk source code easily and deliever the dataplane app as a part of our project". | True about control: dnv can change what it ships. Not true about ease: SPDK promises no stable internal interface between releases, a branch must be carried across three releases a year, and the data path dnv would own is C code in SPDK's threading model. | `evidence/round1_context/ops-engineering.md` claim check 1; `topics/04` |
| G2 | Message 1: SPDK raid1 with three legs can "provide similar reliability and durability as ceph and openebs 3 replica". | Not as shipped. Stock raid1 acknowledges a write that one leg took, records a failed leg after the acknowledgement, and has no bitmap, resync or scrub. Ceph and Mayastor both rest on a failure record written before the acknowledgement, a crash rule and incremental recovery. | `evidence/round1_context/prior-art.md` e1 and claim check 2 (refuted); re-check `prior-art-recheck.md` P3; `topics/01`, `topics/06` |
| G3 | Message 1: "Use spdk raid1 to replace dm-clone. We may modify the raid1 source code to do that." | raid1 fits only leg migration, and only with a replace operation, because its member slots are fixed. It does not fit clone and transfer: it writes every member, so it would write into the read-only source. | `evidence/round1_spdk_source/raid-assembly-rebuild.md` Q9-case-a, Q9-case-b; `topics/08` |
| G4 | Message 1: the ticket spec fixes "the stale write issue in the multiple active cntlrs". | The spec's argument holds in its own model with one node that admits writes. It does not fit the plan's layout as written: it needs one ticket per slice-holding CN, an epoch per change of holder, admission below the stripe and new plumbing through the bdev stack. Tickets also do not cover the takeover itself. | `evidence/round1_context/ticket-safety.md`; `evidence/round2_verification/ticket-design-breaker.md`; `topics/07` |
| G5 | Message 1: "CN0 exports slice0 to CN1 and CN2 ... So the cntlr0, cntlr1, cntlr2 could build the same raid0 device." | Not with stock code: one bdev cannot be both a member of the local raid0 and an exported namespace, because both take an exclusive write claim. | re-check `spdk_nvmf-fence-and-errors.md` N1.5; `topics/07` |
| G6 | Message 2: an out-of-tree mirror lets dnv "avoid maintaining a custom spdk branch". | True for the mirror and the suspend module themselves. Not reachable while an lvol store is used anywhere: the changes it needs are inside static functions of the blobstore and the lvol module, with no hook. With thin above the mirror the CN's lvol store needs five patches; with thin under the mirror the DNs' lvol stores still need at least zero-on-allocate and a no-space status (D14). | `evidence/round3_custom_modules/facts_blobstore-patches.md` FORK-boundary; `attack_layering-and-shape-skeptic.md` L14, L15; `topics/02`, `topics/08`; `DECISIONS.md` part 1, row 6 |
| G7 | Message 2: "we can refer the implement of the linux kernel dm raid1, maybe use the new lockless way". | These are two different sources. The lockless bitmap belongs to md raid1 (Linux 6.18 and later, still marked experimental) and refuses dm-raid. The device-mapper mirror target has no lockless path. | `evidence/round3_custom_modules/facts_kernel-raid-designs.md` Q1-lockless, Q1-barrier-and-dm-raid1; `topics/05`; `DECISIONS.md` O15 |
| G8 | Message 2: "our mirror don't need an online replacement ... suspend the custom passthru, then perform the mirror replacement offline". | A membership change can be made while IO is held. The copy onto a new or returning leg cannot: hosts time out IO after 30 s, so the copy must run while IO flows. Under an lvol store a hold can only wait, never fail, so the change should be one in-process step of the mirror with a deadline and a rollback, not separate suspend and resume calls. | `facts_kernel-raid-designs.md` X-offline-replacement; `attack_spdk-integration-skeptic.md` lower-hold; `attack_layering-and-shape-skeptic.md` L8 |
| G9 | Message 2: "We assume the DN drives have no cache at all" (taken as enough for durability). | It settles flush. It does not give two other things the stack needs from a drive: 4 KiB atomic writes (the blobstore's metadata pages need them) and a native Write Zeroes command (zero-on-allocate needs it to be cheap). | `facts_blobstore-patches.md` C9-other; `attack_spdk-integration-skeptic.md` zero-cost; `topics/08` |

## H. Earlier statements corrected by round 5

Round 5 (2026-12-05) read the SPDK 26.09.0 tree again, and six upstream reviews, for the
blobstore prototype. Nothing was built or run. Its files are in
`evidence/round5_blobstore_prototype/`, whose `README.md` says what each file is. Short names:
"round 5 R1" to "round 5 R4" are its four reports (`R1_allocation_path.md`,
`R2_teardown_snapshot_load.md`, `R3_upstream.md`, `R4_build_and_test_infra.md`); "grilling Q22"
is question 22 in its `grilling_rounds.md`. "Checked by the round 5 main session" means that the
session that ran round 5 read the lines named itself; that README lists them. Findings of round 5
that change nothing the record said are in the same README, under "New findings".

| # | First said | Corrected to | Where |
|---|---|---|---|
| H1 | A store that runs out of metadata pages fails the write with the same no-space error as a full store (round 3 `facts_blobstore-patches.md` C2-batched-scan, C4 and its risk list; repeated in `topics/02` and `topics/08`). | True only when the missing page is for a new extent page, which is claimed together with the cluster. A blob's metadata chain takes its pages when the blob is saved, and if none is free the save fails with -ENOMEM. A save passes success to every waiter: only the waiter whose own request carried a failed IO sees an error, and a failure with no failed IO, such as this -ENOMEM, reaches no one. So a first write into a new 512-cluster range, whose metadata save then finds no free page, can be acknowledged while its mapping never reaches the disk; after a restart the data is gone. Round 2 had noted that a non-IO failure such as "no free metadata page" reports success (re-check `spdk_lvol-write-path.md`, other findings); it did not name the lost write. Review 29556 does not change this. | round 5 R1 P2.1, P3.5 (item 6) and its list "Where the code disagrees with the investigation", item 3; grilling Q22; checked in the SPDK tree by the round 5 main session: `lib/blob/blobstore.c` lines 1883-1894 (the save's completion always passes 0) and 2425-2429 (the -ENOMEM) |
| H2 | When a dirty blob's close fails, lib/lvol keeps the lvol counted as open, and the store is never unloaded (round 3 `facts_blobstore-patches.md` C7, which adds that the blobstore does close the blob; `attack_spdk-integration-skeptic.md` teardown-dirty-blob; B12). | True, and worse. The blobstore has freed the blob: the metadata save reports success to the close even when its IO failed, so the close frees the blob, and the IO error reaches the caller only through the request. lib/lvol then keeps its count and its pointer to the freed blob, so a retried close, or `bdev_lvol_get_lvols` with no arguments, reads freed memory. Only lib/lvol's count blocks the unload. | round 5 R2 section 0 (items 1 and 2), 2.1, 2.4 and section 6, item 1; grilling Q26; checked in the SPDK tree by the round 5 main session: `lib/blob/blobstore.c` lines 9239-9262, `lib/lvol/lvol.c` lines 983-1002 |
| H3 | A blob is left dirty, and so blocks the unload, by a first write into a fresh 512-cluster range, a snapshot or a resize that fails as the base starts to fail (round 3 `attack_spdk-integration-skeptic.md` teardown-dirty-blob and its schedule "Demotion with a dirty blob"; `topics/02`, `topics/08`). | Narrower. The blobstore marks a blob saved before it writes the blob's page chain, so in steady state a failed first write into a fresh range, or a failed snapshot, leaves no dirty blob. A blob stays dirty in three cases: the base fails before the store's first successful metadata write since it was loaded, which is a takeover followed by a quick failure; the extent-page step of a resize fails; or -ENOMEM occurs before the pages are generated. Round 3's facts reader had named only the first case ("after a metadata change that failed right after a load", `facts_blobstore-patches.md` C7). With review 29555 a failed first write into a fresh range leaves no dirty blob in any case. | round 5 R2 2.3 and section 6, item 2 |
| H4 | Only the error EIO is tolerated: an unload that fails with any other error leaves the store loaded (round 3 `facts_blobstore-patches.md` C7; B12; `topics/02`). | It leaves the store orphaned, not loaded. lib/lvol frees its lvols and its record of the store before it learns the result, and the lvol module frees its own record (`lvs_bdev`); the blobstore keeps the base's descriptor and claim, and nothing is left to retry with. One such error is the -EBUSY that `spdk_bs_unload` returns while a blobstore operation, such as a snapshot in flight, still holds a blob open. The early exits of `spdk_lvs_unload` are no better: when it cannot allocate its request it returns -ENOMEM and never calls back, and its own -EBUSY answer makes the lvol module free `lvs_bdev` while the store stays alive. | round 5 R2 2.5 and section 6, items 3 and 5; grilling Q26 |
| H5 | An lvol store's growth limit is reported as `max_growable_size` in `bdev_lvol_get_lvstores` (the claim as put to re-check `spdk_lvol-load-growth-snapshot.md` L2.2; `topics/02`). | The grow checks use the bitmap room on disk, so the limit's formula holds. The reported value is computed from the metadata page count alone. At ratio 100 or more the two agree; below it the report is too low, even below the store's own size: a 1 TiB store at 4 MiB clusters and ratio 10 reports about 128 GiB, though it can grow to about 1.125 TiB. A growth reserve would widen the gap. The 60 to 70 lines estimated for the reserve (B9) do not include fixing the report; that fix needs no format change either. | round 5 R1 P4.3 and its list "Where the code disagrees with the investigation", item 1; grilling Q25 |
| H6 | The fix for the allocation window (review 29556) and the guard for the snapshot race (review 29555) are separate patches: the first is needed if acknowledged means durable, the second is advised (C15; the patch lists in `topics/02` and `topics/08`). | 29556 is built on 29555. Alone it does not apply to 26.09: 5 of its 20 hunks in `blobstore.c` fail, as do hunks in `blobstore.h` and `blob_ut.c`, because they build on what 29555 adds. On top of 29555 it applies with no offsets. Taking 29556 therefore means taking 29555, or rewriting 29556. | round 5 R3 Summary, 1.0 and 2.2; grilling Q13 |
| H7 | A distinct no-space status: Capacity Exceeded, which Linux maps to its no-space error (round 3 `facts_blobstore-patches.md` C4; `topics/02`; `topics/08`, section 6, patch 4). | Linux maps it so only after retries. A bdev module cannot set the do-not-retry bit, so a Linux host, read in 7.3, retries the write up to 5 times on the same path and then returns its no-space error (BLK_STS_NOSPC). | round 5 R1 P2.3 and its list "Where the code disagrees with the investigation", item 6 |

## I. Statements changed by the blobstore prototype's tests (2026-12-06)

Parts A to H rest on reading: nothing was built or run for them. The rows of this part, added
on 2026-12-06, rest on tests that the blobstore prototype ran on 2026-12-05 and 2026-12-06. Its
plan is `blobstore/docs/blobstore_prototype_plan.md`; its status file
`PROGRESS.md` and its result folders `results/` are in
`blobstore-prototype/`, and the folders named below are
under that `results/`. Every row of this part rests on CUnit unit tests (`blob_ut`, on SPDK's
simulated device) that ran on the desktop, on SPDK v26.09 with some of the prototype's patches,
as each row says; where a row adds something only read or computed, it says so. None rests on a
VM test, and nothing ran on real drives; they are prototype results. The prototype's VM tests
(VM-only, prototype) reproduced each defect they aimed at as this record predicted, so they
correct nothing here: their results are in `TO_MEASURE.md` (items 2, 4, 5, 14, 16 and 19) or
stay in the prototype's `PROGRESS.md`. Short names are those of part H; "patch 3a", "patch 4"
and "patch 13" are the prototype's patches with those numbers.

| # | First said | Corrected to | Where |
|---|---|---|---|
| I1 | Review 29555's freeze may not wait for unmap frees already in flight, so a late free could release a cluster that the clone allocated right after the snapshot; called narrow, inferred and not reproduced (round 5 R2 section 0, item 8, and 3.5, "Unmap frees in flight"; new finding 11 of `evidence/round5_blobstore_prototype/README.md`). | Reproduced, on v26.09 with 29522, 29555 and 29556, each time with one held IO. A snapshot does not wait for a free of the blob whose device unmap is still running, or that waits behind another blob's free on the same thread; the free then runs after the swap. With extent pages a debug build stops on the assert in `blob_free_cluster_msg`; without them the clone loses the cluster that holds an acknowledged write, before and after a reload. A resize that shrinks the blob has the same gap: ASAN reports a heap overflow in `blob_free_cluster_msg`. Release builds were not run. Unit tests on the desktop (`blob_snapshot_waits_for_cluster_free`, `blob_resize_waits_for_cluster_free`, all five configurations); prototype. | round 5 R2 section 0 (item 8), 3.5, 3.8; `evidence/round5_blobstore_prototype/README.md`, new finding 11; prototype patch 3a: `20261205-2007-p3a-freeze-unmap-free/` (`notes.md`, `red/`) |
| I2 | To cover unmap frees, "also wait while the head of `ch->pending_free_cluster` is for the blob, and resume from `blob_free_cluster_cpl`" (round 5 R2 3.8, "Not covered by 29555's wait"). | Not enough: built and run, it fails the same tests as no fix. While its device unmap runs, a free is not in `pending_free_cluster` at all; behind another blob's free it is not the head, and a queued free is started by the completion of the one ahead of it, with no freeze check. What fixed both: a per-channel list of the frees in flight, from submission until the free completes or its unmap fails, and a freeze that waits while the channel has an allocation or a free of the blob in flight. Like 29555 it has no timeout. Inflate, decouple and shallow copy, which lock the blob but do not freeze it, still do not wait for frees; not tested. Unit tests on the desktop, on the same base as I1 (v26.09 with 29522, 29555 and 29556); prototype. | round 5 R2 3.8; prototype patch 3a: `20261205-2007-p3a-freeze-unmap-free/` (`notes.md`, `plan-head-only-fix/`, `green/`) |
| I3 | Review 29523 makes an unclean load fail with -EILSEQ where stock silently cuts a blob's page chain short, so that "a takeover fails loudly instead of quietly losing a volume's data"; worth carrying (grilling Q15 and Q33; round 5 R3 1.4 and section 5, item 2; new finding 8 of `evidence/round5_blobstore_prototype/README.md`). | It also fails loads in which stock loses no data. A blob delete zeroes the blob's root md page and its other md pages in one batch, so a crash, or a failed write, can leave a valid root page whose next page is already zero. Without 29523 the unclean load succeeds and only leaks that root page and the blob id. With 29523 the unclean load of the whole store fails with -EILSEQ; the state stays on disk, and `force_recover` does not help, as it runs the same replay (read, not tested). Any blob whose metadata spans two or more pages is exposed: an lvol with about 500 extent pages or more (computed: about 1 TiB written at 4 MiB clusters, 256 GiB at 1 MiB, sooner when fragmented), or one with large xattrs; the unit tests used a blob whose metadata spans two pages because of one large xattr. A fix that zeroes the root page before the others is drafted, not committed; the author has not decided. Unit tests on the desktop, on the prototype series with and without 29523; prototype. | grilling Q15, Q33; round 5 R3 1.4, section 5 (item 2); `evidence/round5_blobstore_prototype/README.md`, new finding 8; prototype patch 13: `20261206-0234-p13-29523/` (`notes.md`, `fixer/`); the one batch: `lib/blob/blobstore.c` lines 2170-2195 of the v26.09 tree |
| I4 | A crash in the middle of a snapshot creation is repaired at the next load (`lvol-features` Q1a; `topics/02`, "Snapshots and clones"). | Not when the lvol already has a snapshot. The load deletes the unfinished snapshot, and that delete looks for it in its parent snapshot's clone list, where the load never put it. When the parent is already listed, as in the test, a debug build stops on the assert `*clone_entry != NULL` (`blob_get_snapshot_and_clone_entries`, called from `bs_blob_list_remove`), and a release build would dereference NULL (read, not run). Seen in unit tests (the configurations with extent pages) on v26.09 with the prototype's patches 1 to 3a, after a failed metadata write of the lvol during a snapshot and a reload; a crash between the same two writes leads the load to the same cleanup (read, not tested). The prototype fixes it in a commit beyond its plan that awaits the author's approval. Unit tests on the desktop; prototype. | `evidence/round1_spdk_source/lvol-features.md` Q1a; `topics/02`, "Snapshots and clones"; prototype patch 4: `20261205-2039-p4-persist-errors/notes.md`, `20261205-2232-p4-rework/` (`notes.md`, `red-a-tests-on-87b21f300/`); read again in the v26.09 tree on 2026-12-06: `lib/blob/blobstore.c` lines 4343-4367 (a blob marked as an unfinished snapshot is not put in the clone lists) and 3636-3661 (the assert) |
