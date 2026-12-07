# Ticket-based stale-write protection for a chained SPDK NVMe-oF setup

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../README.md).

| | |
|---|---|
| Document type | Design specification and implementation guide |
| Audience | An engineer or an LLM coding agent with no prior context |
| Status | Design only. Nothing here has been built or tested. |
| Verified facts | Items marked "verified" were read in source code. See section 18. |

## 0. How to read this document

- **MUST / MUST NOT**: required for data safety. **SHOULD**: recommended. **MAY**: optional.
- "Host" always means server A. "Target" means the SPDK NVMe-oF target code on B, C or D.
- Section 1 is the summary. Sections 2–5 explain what and why. Sections 6–12 give exact rules and algorithms. Section 13 maps the rules to SPDK code. Sections 14–19 give examples, tests, pitfalls, limits and a work order.
- A ticket is written as `epoch:counter`, for example `7:98`.

## 1. Summary

- There are four servers. A is a customer Linux host and cannot be changed. B, C and D are ours and run SPDK.
- A reaches one disk on D through two NVMe-oF paths: `A → B → D` and `A → C → B → D`. A uses both paths at once (multipath, round robin).
- **Problem:** a write can be delayed on one path. A gives up on it, sends it again on the other path, and then writes newer data to the same blocks. The delayed copy arrives later and overwrites the newer data. This is a *stale write*. It corrupts data silently.
- **Solution:** B numbers every accepted write with a counter. Every write carries a *ticket*: an older value of B's counter that provably predates the moment the host sent that write. B refuses a write if any write to the same blocks was accepted after the ticket value. Accepted writes to the same blocks go to D one at a time, in counter order.
- **Why it works:** the ticket rests on one NVMe rule. A host cannot reuse a command identifier (CID) on a queue before it has received the completion of the previous command with that CID.
- **Properties:** no timers, no fencing of C, no change on A, no dependence on how A times out or retries.
- **Cost:** B may refuse a good write whose ticket is old. The host must then resend it. With an unknown host this can end as an I/O error. It never ends as wrong data.

## 2. System context

```
Path 1:  A ──► B ──► D
Path 2:  A ──► C ──► B ──► D
```

| Server | Role | Control |
|---|---|---|
| A | Host. Linux, native NVMe multipath, round robin over both paths. | None. Standard NVMe-oF only. |
| B | **Admission node.** Target for A and C. Initiator to D. Every write passes through B. | Full (config and SPDK source) |
| C | **Relay node.** Target for A. Initiator to B. | Full |
| D | **Disk node.** Target for B. Owns the local disk. | Full |

Stock SPDK data path on each node: NVMe-oF target (`lib/nvmf`) → bdev layer → `bdev_nvme` initiator (B, C) or local disk (D). Nothing is cached on B or C.

## 3. The problem in detail

Timeline of a stale write (W1 and W2 target the same blocks):

1. A sends W1 through C. W1 is delayed inside C, on the C–B link, or anywhere before B applies it.
2. A gives up on W1 (I/O timeout, keep-alive timeout, connection error, reset). A sends the same data again through B (call it W1-copy). W1-copy succeeds.
3. A sends W2 with newer data through B. W2 succeeds.
4. The delayed W1 reaches B and D. The disk now holds W1's old data. A believes it holds W2's data.

The same can happen with the roles of the paths swapped (W1 delayed on the direct A–B connection, the retry going through C).

Why existing mechanisms do not prevent it:

- Linux fails over to the other path immediately. It does not wait for the first path to quiesce (verified).
- SPDK's target does not cancel in-flight I/O when a host disconnects. It lets the I/O finish (verified).
- SPDK's `bdev_nvme` initiator resends failed I/O after reconnect by default (verified).
- Timer-based fencing cannot bound a stall of C or of the network.
- NVMe has no field that identifies "the same write" on two paths. The CID is per queue and changes on retry.

## 4. Requirements

**Safety (MUST hold always).** Let X and Y be two writes to overlapping blocks. Say Y *supersedes* X when the host sent Y after it was finished with X (X completed, or the host gave up on X). Then X MUST NOT be applied to the disk after Y.

**Fail closed.** When B lacks the information to decide, it MUST refuse or hold the write. It MUST NOT accept.

**Standard host.** A sees only standard NVMe-oF. The core mechanism MUST be safe with any host that follows the NVMe rule in section 6.1.

**Liveness (best effort).** A refused write returns a retryable status. Progress then depends on the host retrying. I/O errors are acceptable in rare cases. Wrong data is not.

**Non-goals.** Protecting reads. Protecting against bugs in B, C or D code. Reservation handling. Path identity, error mapping and flush handling (listed in section 17 because a working system needs them).

## 5. Core idea

- B owns a **counter**. It increases by 1 for each accepted write.
- An accepted write receives the new counter value as its **seq**.
- Every write carries a **ticket**: a counter value, plus B's epoch.
- **Ticket validity (the key property):** B's counter reached the ticket value *before* the host sent the write. Any valid ticket is safe. A larger valid ticket causes fewer refusals.
- **Admission rule:** B looks up the newest seq among accepted writes that overlap the blocks of this write. If that seq is greater than the ticket, B refuses. Otherwise B accepts.
- **Order rule:** B sends an accepted write to D only after every earlier accepted write on the same blocks has a known result.

### 5.1 Correctness argument

Let Y supersede X.

1. The host sent Y after it finished with X, and it finished with X after it sent X.
2. `ticket(X)` is a counter value from before the host sent X (ticket validity).
3. `seq(Y)` is assigned when B accepts Y, which is after the host sent Y. The counter only grows. So `seq(Y) > ticket(X)`.
4. If X reaches the admission check after Y was accepted, B finds `seq(Y)` (or a floor above it) on X's blocks. `seq(Y) > ticket(X)`, so B refuses X.
5. If X is accepted before Y, then `seq(X) < seq(Y)`. The order rule sends Y to D only after X has a known result. D has a single writer. So Y lands last.

Steps 1–5 never mention how the host detects failure, how long anything stalls, or whether a copy is a retry. That is why timers and fencing of C are not needed.

## 6. Ticket sources

A ticket source is a proof that a counter value predates the sending of a command. The final ticket of a command is the **maximum** over all enabled, valid sources.

### 6.1 Slot proof (mandatory, standard-only)

NVMe rule relied on: on one queue, a CID identifies one outstanding command. A host must not send a command with CID x while an earlier command with CID x on that queue is still outstanding, that is, before it received that command's completion.

Consequence: when the target sends a completion for CID x at counter value v, the next command that arrives with CID x on that queue was sent after v. So v is a valid ticket for that next command.

For the first use of a slot on a queue, the valid ticket is the counter value at the time the target sent the Connect response for that queue. A host cannot send I/O on a queue before that response.

The slot proof needs nothing about data transfer. It covers commands with in-capsule data, commands with R2T, and commands without data.

### 6.2 Slot key and host profiles

The slot table is indexed by a **slot key** derived from the CID.

| Profile | Slot key | Safe for | Effect |
|---|---|---|---|
| `standard` (default) | Full 16-bit CID | Every NVMe host | Always safe. Tickets can be old on hosts that rarely reuse the exact CID. |
| `linux` | `cid & 0x0FFF` | Linux hosts only | Fresh tickets on Linux. **Unsafe** for hosts with another CID layout. |

Linux builds the CID as a 4-bit generation counter (upper bits) plus the 12-bit block-layer tag (verified). The generation changes on every use, so the exact 16-bit CID repeats only every 16th use of a tag. Linux never has two outstanding commands with the same tag on a queue, so the 12-bit key satisfies the same rule as section 6.1.

The profile is chosen per host NQN. It MUST default to `standard`. The `linux` profile MUST be enabled only for hosts known to run the Linux NVMe host driver.

### 6.3 Optional sources (Linux hosts only, off by default)

Both give fresher tickets and so fewer refusals. Both depend on host behaviour the NVMe standard does not guarantee for hosts older than NVMe 2.1. Both are verified only for Linux (section 18).

**R2T source** (TCP, writes larger than the in-capsule data size):
- When the target sends the R2T for a write, sample `v = current_value()`.
- When all data of that write has arrived, `ticket = max(ticket, v)`.
- Required host behaviour: the host sends write data only for a command it has not given up, and it stops sending on a connection before it re-issues that command elsewhere.

**TCP ACK source:**
- Per host connection, keep a ring of `(bytes_sent_total, value)`. Record an entry at each socket write. Sample the value before the write.
- When taking a command, read the number of bytes the host has acknowledged (`TCP_INFO`, field `tcpi_bytes_acked`). Find the newest ring entry with `bytes_sent_total ≤ bytes_acked`. `ticket = max(ticket, that value)`.
- Required host behaviour: the host's TCP stack does not acknowledge new data after the NVMe driver gave up the connection.
- Treat `bytes_acked` conservatively (it may be off by one for the SYN). SPDK's sock layer has no API for this today.

## 7. Definitions

| Term | Meaning |
|---|---|
| write | Any command that changes data: Write, Write Zeroes, Dataset Management with deallocate. See section 12. |
| epoch | 32-bit value chosen at each start of the B process. MUST differ from every epoch B used before (persisted boot counter, or start time in seconds). |
| counter | 64-bit value on B. One counter for the whole B process, shared by all namespaces. +1 per accepted write. Starts at 0 at process start. Not persisted. |
| seq | The counter value assigned to one accepted write. |
| ticket | `(epoch, counter value)`. |
| slot table | Per host queue: slot key → ticket. |
| start ticket | Per host queue: the ticket for slots never used on this queue. |
| recent-writes index | Per namespace on B: LBA range → seq of the newest accepted write covering it. Bounded in size. |
| floor | Per namespace on B: the index has forgotten every write with `seq ≤ floor`. |
| in-flight set | Per namespace on B: accepted writes whose result at D is not yet known. |
| relay host | A host NQN that B trusts to supply tickets in the command (C's host NQN). |
| current value | On B: `(B.epoch, B.counter)`. On C: `C.last_seen`. |

The counter is B-wide, not per namespace, because one queue can carry commands for several namespaces and a slot holds a single ticket.

## 8. State kept on each node

### 8.1 B

| Item | Scope | Type and content |
|---|---|---|
| `epoch` | process | u32 |
| `counter` | process | u64, atomic |
| `index` | namespace | Interval map `[lba_start, lba_end) → seq` |
| `floor` | namespace | u64 |
| `inflight` | namespace | Interval set of in-flight writes (range(s), seq, state, blockers, dependents, `d_gen`) |
| `lock` | namespace | Protects `index`, `floor`, `inflight` |
| `d_gen` | B–D association | u64, +1 after each successful re-establishment of the association to D |
| `slot[]`, `open[]`, `start_ticket`, `profile` | each host queue | See section 10.1 |
| relay host list | process | Host NQNs allowed to supply tickets |
| statistics | per host NQN | accepted, rejected_newer, rejected_floor, rejected_epoch, held, unknown_results, resets, dup_cid_drops |

### 8.2 C

| Item | Scope | Content |
|---|---|---|
| `last_seen` | process | Newest `(epoch, counter)` received from B |
| `slot[]`, `open[]`, `start_ticket`, `profile` | each host queue | See section 10.1 |

C keeps no write list and no data after a command completes.

### 8.3 D

| Item | Content |
|---|---|
| Allowed hosts | B's host NQN only |
| Live association | At most one association from B at a time |

D keeps nothing per I/O.

## 9. Wire format between C and B

A never sees any of this. B MUST ignore these fields in commands from non-relay hosts.

| Message | Field | Recommended encoding |
|---|---|---|
| Write-type command C → B | ticket counter | `CDW2` = bits 31:0, `CDW3` = bits 63:32 |
| | ticket epoch | `CDW14` |
| Every completion B → C | B's counter | `DW0` = bits 31:0, `DW1` = bits 63:32 |
| Refusal B → C | status | Vendor-specific status type (SCT 7h), one fixed code named `TICKET_REJECTED`, DNR = 1 |
| Sync, C → B (private admin command, vendor opcode) | response data | `epoch` (u32), reserved (u32), `counter` (u64), little-endian |

Notes:

- `CDW2`, `CDW3` and `CDW14` are free in Write, Write Zeroes and Dataset Management when the namespace has no end-to-end protection information. With protection information, define a vendor-specific I/O opcode with its own layout instead.
- SPDK's bdev API returns only `DW0` of a completion (verified). Either extend it to carry `DW1`, or let C rebuild the 64-bit counter from `DW0`: `full = last_seen + (int32)(dw0 − (u32)last_seen)`, and run the sync command periodically.
- DNR = 1 on the refusal stops C's initiator from resending. C replaces the status before answering A (section 11).
- The epoch changes only when B restarts. A restart always breaks the C–B connection. So C learns the epoch with the sync command after every (re)connect.

## 10. Algorithms

### 10.1 Slot handling (B and C, for every queue from A)

```
slot_key(profile, cid):
    standard: return cid              # 16 bits
    linux:    return cid & 0x0FFF     # 12 bits

on_queue_connect_response(q):         # just before the Connect response for q is sent
    q.start_ticket = current_value()
    clear q.slot[], q.open[]

on_command(q, cmd):                   # when the command is taken for execution
    k = slot_key(q.profile, cmd.cid)
    if q.open[k]:
        drop_association(q)           # host broke the CID rule
        return
    q.open[k] = true
    cmd.ticket = q.slot[k] if q.slot[k] is set else q.start_ticket

on_completion(q, cmd):                # before the completion is handed to the transport
    k = slot_key(q.profile, cmd.cid)
    q.slot[k] = current_value()       # sample first, send after
    q.open[k] = false
    send completion
```

Rules:

- The value stored in `q.slot[k]` MUST be sampled no later than the moment the completion is handed to the transport.
- The ticket of a command MUST come from the slot table (or an enabled source from section 6.3). It MUST NOT be "the current value at arrival".
- On C, `current_value()` is `C.last_seen`. C MUST update `last_seen` only from values received from B.
- C MUST NOT accept host connections before its first successful sync with B.

### 10.2 Relay (C)

```
on_host_write(q, cmd):                          # write-type command from A
    forward cmd to B with ticket fields = cmd.ticket
    # exactly once; C never resends

on_b_completion(cmd, cpl):
    C.last_seen.counter = max(C.last_seen.counter, cpl.counter)
    if cpl.status == TICKET_REJECTED:     status = HOST_REJECT        # section 11
    elif cpl is a local failure (link):   status = retryable path-related status
    else:                                 status = cpl.status
    complete cmd to A with status          # runs on_completion(): slot gets the new last_seen

on_reconnect_to_b():
    (epoch, counter) = sync()
    if epoch != C.last_seen.epoch:
        drop all associations with A; clear all slot tables
    C.last_seen = (epoch, counter)
```

- Reads and Flush are forwarded without a ticket. Their completions still update `last_seen`.
- C MUST run with no automatic resend toward B (`bdev_retry_count = 0`). A resend from C would carry the same ticket and be refused again; only a retry from A gets a new ticket.

### 10.3 Admission (B, every write-type command)

Ticket source: for a relay host, the ticket fields of the command. For any other host, `cmd.ticket` from section 10.1.

```
admit(ns, w):                                    # w has its data, range(s) and ticket
    lock(ns.lock)
    if   w.ticket.epoch   != B.epoch:            r = REJECT_EPOCH
    elif w.ticket.counter >  B.counter:          r = REJECT_EPOCH      # impossible value
    elif w.ticket.counter <  ns.floor:           r = REJECT_FLOOR
    else:
        newest = ns.index.max_seq(w.ranges)      # returns ns.floor when nothing overlaps
        if newest > w.ticket.counter:            r = REJECT_NEWER
        else:
            w.seq = ++B.counter
            ns.index.insert(w.ranges, w.seq)     # may evict and raise ns.floor
            for e in ns.inflight overlapping w.ranges:
                e.dependents.add(w); w.blockers += 1
            ns.inflight.add(w)
            r = ACCEPT
    unlock(ns.lock)

    if r != ACCEPT:  complete w with the refusal status (section 11); return
    if w.blockers == 0:  submit_to_D(w)          # else w is parked

resolve(ns, e):                                  # e has a known result, or can never reach D any more
    lock(ns.lock)
    ns.inflight.remove(e)
    ready = [d for d in e.dependents if --d.blockers == 0]
    unlock(ns.lock)
    for d in ready:  on d's own thread: submit_to_D(d)

on_d_completion(w, cpl):
    if cpl is success:
        resolve(ns, w); complete w with success
    else:                                        # any failure: result unknown
        w.state = UNKNOWN                        # stays in ns.inflight, keeps blocking
        start_reset_of_association_to_D()        # once
        complete w with a retryable status

on_reset_to_D_success():
    d_gen += 1
    for every UNKNOWN write e with e.d_gen < d_gen:  resolve(ns, e)
```

Rules:

- The check and the accept branch MUST be one atomic step per namespace.
- **Any** non-success completion of a write from D's direction MUST be treated as "result unknown". The write may still be applied by D. Only a successful re-establishment of the B–D association (section 10.5) makes its fate final.
- `submit_to_D` records `w.d_gen = d_gen`.
- A parked write that waits longer than a configured hold time is completed with a retryable status and resolved (it was never sent).
- When a host queue disconnects, its parked writes are resolved without sending. Its submitted writes stay in the in-flight set until D answers.
- B MUST run with no automatic resend toward D (`bdev_retry_count = 0`).
- B SHOULD set an I/O timeout toward D with a reset action, so a stuck write becomes "unknown" and gets resolved.

### 10.4 Recent-writes index

```
max_seq(ranges):   highest seq among entries overlapping any range; floor when none
insert(ranges, seq):
    remove the overlapped parts of existing entries (trim or split them)
    add ranges → seq; append to the eviction FIFO
    while size > capacity:
        (r, s) = FIFO.pop_oldest()
        floor = max(floor, s)
        drop entries with seq <= floor
```

Invariant: for every block, either the index holds the seq of the newest accepted write on it, or that seq is ≤ `floor`. Together with the `ticket < floor → reject` rule this keeps eviction safe.

Sizing: a ticket is normally milliseconds old. Capacity should cover the writes accepted during the longest ticket age you want to tolerate without refusals (for example a few million entries). An ordered map keyed by start LBA works; SPDK ships red-black tree macros.

### 10.5 B–D link: single writer

- D MUST accept connections from B's host NQN only.
- D MUST NOT accept a new association from B while an older association from B still exists. An old association ends only after all its I/O has finished at D's disk (SPDK already waits for outstanding I/O before it frees a queue and frees the controller after its last queue; verified).
- Therefore: when B's reconnect succeeds, every write B sent on the old association is finished or will never be applied.
- B MUST present a stable host NQN and host ID to D across reconnects and restarts.

### 10.6 Restart of B

- B starts with a new epoch, counter 0, empty index, floor 0.
- B MUST have its association to D before it serves hosts. Section 10.5 then guarantees that writes of the previous B process are finished or dead.
- Tickets from the old epoch are refused by the epoch check. C then drops its host associations (section 10.2).

### 10.7 Modes

| Mode | Behaviour |
|---|---|
| `off` | No bookkeeping. |
| `count_only` | Full bookkeeping and ordering. A refusal decision is counted in statistics and the write is accepted anyway. No protection. For measuring refusal rates on real workloads. |
| `enforce` | As specified. |

## 11. Refusal status toward the host

`HOST_REJECT` is the status B or C returns to A for a refused write. It MUST have Do Not Retry = 0. Nothing is written.

| Condition | Status | Notes |
|---|---|---|
| Host enabled Advanced Command Retry (ACRE) | Command Interrupted (generic, 21h), CRD = 0 | NVMe permits this status only with ACRE enabled. Linux retries the same request on the same path, up to 5 times by default (verified). |
| Otherwise | Internal Path Error (path-related, SCT 3h / SC 00h) | Linux multipath resubmits on another path; not counted against the retry limit (verified). |

- Linux enables ACRE only when the controller reports a non-zero CRDT1 (verified). Set it with the `nvmf_set_crdt` RPC.
- SPDK sets CRD = 1 on every error without DNR when ACRE is on (verified). The refusal path MUST override this to CRD = 0, or each refusal costs CRDT1 × 100 ms.
- The slot update of section 10.1 still happens for a refused command. With a matching profile, the host's retry finds a fresh ticket.

## 12. Command coverage

| Command | Handling |
|---|---|
| Read, Compare, Verify | No ticket check. |
| Flush | No ticket check. |
| Write | Ticket check on `[SLBA, SLBA+NLB]`. |
| Write Zeroes | Same as Write. |
| Dataset Management, deallocate | Ranges come from the data payload. Check all ranges, accept with one seq, or refuse as a whole. |
| Copy, fused Compare-and-Write, Zone commands | Do not advertise. |
| Unknown or vendor I/O opcodes from hosts | Refuse (SPDK transport option `disable_command_passthru`). |
| Reservation commands | Out of scope (section 17). |

## 13. SPDK implementation map

Function names verified at SPDK commit `5e718ba` (v27.01-pre). Re-check them in your tree.

| Need | Where |
|---|---|
| `on_command`: open-slot check and ticket capture | `spdk_nvmf_request_exec()` in `lib/nvmf/ctrlr.c`, where the request joins `qpair->outstanding`. Transport independent. |
| `on_completion`: slot update, start ticket at Connect | `_nvmf_request_complete()` in `lib/nvmf/ctrlr.c`. It sets `rsp->cid` and runs on the queue's thread before the transport sends. Also the place to force CRD = 0 for refusals. |
| Admission on B, ticket attach on C | `nvmf_ctrlr_process_io_cmd()` in `lib/nvmf/ctrlr.c`, after the ANA and reservation checks, before the opcode switch. |
| Write handlers | `nvmf_bdev_ctrlr_write_cmd()`, `nvmf_bdev_ctrlr_write_zeroes_cmd()`, `nvmf_bdev_ctrlr_dsm_cmd()` in `lib/nvmf/ctrlr_bdev.c`. |
| Completion from the next hop | `nvmf_bdev_ctrlr_complete_cmd()` in `lib/nvmf/ctrlr_bdev.c`. On B: `on_d_completion`. On C: read B's counter with `spdk_bdev_io_get_nvme_status()` (returns `cdw0` only), map `TICKET_REJECTED`. |
| Forwarding a raw command C → B | Subsystem option `passthrough` routes I/O through `nvmf_bdev_ctrlr_nvme_passthru_io()`, which forwards `req->cmd->nvme_cmd` unchanged via `spdk_bdev_nvme_iov_passthru_md()`. Set `cdw2`, `cdw3`, `cdw14` before that call. Passthrough does not split large I/O, so C must advertise a transfer limit no larger than B's. Check the other effects of this option first. |
| Reading the ticket on B | `req->cmd->nvme_cmd.cdw2 / cdw3 / cdw14`, only for relay host NQNs. |
| Sync command | Register on B with `spdk_nvmf_set_custom_admin_cmd_hdlr()` (`include/spdk/nvmf_cmd.h`). Send from C with the bdev admin passthrough API. |
| Shared state on B | `struct spdk_spinlock` per namespace, `spdk/tree.h` for interval maps, `spdk_thread_send_msg()` to resume a parked write on its own thread. |
| Reset of the B–D association | `spdk_bdev_reset()` on B's NVMe bdev. `bdev_nvme` disconnects and reconnects the controller and completes queued reset requests with the result. |
| R2T source (optional) | `nvmf_tcp_send_r2t_pdu()` in `lib/nvmf/tcp.c`. |

Required configuration:

| Node | Setting | Reason |
|---|---|---|
| B, C | `bdev_nvme_set_options`: `bdev_retry_count = 0` | No automatic resend. Default is 3, and path errors are resent without counting (verified). |
| B | `bdev_nvme_set_options`: `timeout_us`, `action_on_timeout = reset` | Turn stuck writes into unknown results. |
| B, C | Transport option `zcopy` off | The zero-copy write path bypasses the hook above. |
| B, C | `nvmf_set_crdt` with CRDT1 ≥ 1 | Lets Linux enable ACRE. |
| D | `nvmf_subsystem_add_host` for B only, `allow_any_host` off | Single writer. |
| D | Target option `dup_host_policy = restrict_per_listener` (RPC `nvmf_set_config` or `nvmf_create_target`), one listener for B | Refuses a second controller with the same host ID on a listener until the first is gone. |

Missing in SPDK today, to be written:

- Detection of a reused outstanding CID (none found in the target).
- Slot tables, ticket fields, admission, index, in-flight ordering, sync command, modes, statistics.
- A way to give B a fixed host ID. The initiator generates a random host ID at each process start (verified).
- CRD override for the refusal status.
- Access to `DW1` of a completion through the bdev API (or the 32-bit rebuild from section 9).

## 14. Worked examples

Start values for every example:

| Where | Item | Value |
|---|---|---|
| B | epoch / counter / floor | 7 / 100 / 50 |
| B | queue AB1 (from A), `slot[5]` | 7:98 |
| C | `last_seen` | 7:99 |
| C | queue AC1 (from A), `slot[9]` | 7:99 |

The host reuses the same CID unless stated.

**E1. Normal write through C.** A sends on AC1, CID 9, Write, LBA 2000–2007.
1. C: slot 9 is free. `ticket = slot[9] = 7:99`. C forwards the write with ticket 7:99.
2. B: epoch matches. 99 ≥ floor. No index entry for these blocks, so `newest = 50`. 50 ≤ 99. Accept. Counter 101, seq 101. Index: LBA 2000–2007 → 101.
3. B sends to D. D writes. B answers C with counter 101.
4. C: `last_seen = 7:101`. `slot[9] = 7:101`. C answers A.

**E2. Stale write held in C.** Blocks LBA 3000–3007.
1. A sends W1 ("old") on AC1, CID 9. C assigns ticket 7:99, then stalls.
2. A gives up, closes its connection to C, sends W1-copy ("old") on AB1, CID 5. B: ticket 7:98, `newest = 50`. Accept, seq 101. `slot[5] = 7:101`.
3. A sends W2 ("new") on AB1, CID 5. B: ticket 7:101, `newest = 101`. Accept, seq 102.
4. C resumes and forwards W1 with ticket 7:99. B: `newest = 102 > 99`. **Refuse.** D receives nothing. The disk holds "new".

**E3. Stale write on the direct path.** Blocks LBA 8000–8007.
1. A sends W1 ("old") on AB1, CID 5. The network holds it.
2. A gives up on the B path. W1-copy and W2 ("new") go through C on AC1, CID 9, with tickets 7:99 and 7:101. B accepts them as seq 101 and 102.
3. The network releases W1. B reads it on AB1. `ticket = slot[5] = 7:98`. `newest = 102 > 98`. **Refuse.** The disk holds "new".

**E4. A good write is refused, then retried.** Block LBA 5000.
1. A sends W1 on AB1, CID 5. Accepted as seq 101. A receives success.
2. A sends W2 on AC1. C's ticket for that slot is 7:99 (no completion on it since before W1). B: `newest = 101 > 99`. Refuse. C stores 7:101 in the slot and returns `HOST_REJECT`.
3. Retry:
   - Host reusing CID 9: ticket 7:101, accepted.
   - Linux host, `standard` profile: first try CID `0x1009`, retry CID `0x2009`. Different 16-bit key, old ticket, refused again. After 5 retries A reports an I/O error. Data stays correct.
   - Linux host, `linux` profile: both CIDs map to key `0x009`. The retry gets ticket 7:101 and is accepted.

**E5. Slow link from B to D.** Blocks LBA 6000–6007.
1. W1 is accepted as seq 101 and sent to D. No answer arrives.
2. A retries through C. The copy is accepted as seq 102 and parked, because seq 101 covers the same blocks and is in flight.
3. Outcome a: D answers for 101. B submits 102.
   Outcome b: the link fails. W1 becomes unknown. B resets the association. D admits B again only after the old association and its I/O are gone. B resolves 101 and submits 102.
   Outcome c: nothing resolves within the hold time. B fails 102 with a retryable status. A may see an I/O error. No wrong data.

**E6. B restarts.** C holds W1 with ticket 7:99.
1. B restarts with epoch 8, counter 0. B reconnects to D under rule 10.5.
2. C reconnects and syncs. The epoch changed, so C drops its associations with A and clears its slot tables. If W1 is forwarded anyway, B refuses it on the epoch check.
3. A reconnects. New queues get start tickets in epoch 8.

## 15. Test plan

Data oracle: a writer stores `(block, version)` with a growing version per block, waits for the acknowledgement, and records the last acknowledged version. A checker reads every block and fails if the version is older than the last acknowledged one.

| Test | Fault injected | Expected |
|---|---|---|
| T1 | None, mixed workload on both paths | Oracle passes. Refusals near zero for non-overlapping writes. |
| T2 | Stop the C process longer than the host timeout, then continue it, while the writer rewrites the same blocks | `rejected_newer` grows. Oracle passes. |
| T3 | Drop packets between C and B, then restore | Oracle passes. |
| T4 | Delay or drop packets between A and B, restore before B's keep-alive expiry | Oracle passes. Late writes on the old connection are refused. |
| T5 | Break the B–D link with writes in flight | Overlapping writes are held. Unknown results resolve after reconnect. Oracle passes. |
| T6 | Restart B | Old-epoch tickets refused. C drops host associations. Oracle passes. |
| T7 | Custom initiator sends a CID that is still outstanding | Association dropped. |
| T8 | Single thread rewriting one block, round robin over both paths | Compare refusal and retry counts for `standard` and `linux` profiles. |
| T9 | Very small index capacity | Tickets below the floor are refused. Oracle passes. |
| T10 | `count_only` mode | Statistics only. No refusals returned. |

Unit tests: interval map insert, split, eviction and floor; slot table with both profiles; blocker and dependent accounting.

## 16. Pitfalls

1. Using the counter value at command arrival as the ticket. The ticket is the value stored at the previous completion of that slot.
2. Updating a slot after the completion was sent instead of before.
3. On C, storing a value that did not come from B.
4. Enabling the `linux` slot key for a host that is not Linux.
5. Releasing an in-flight write after a local abort, timeout or any error. Its result is unknown until the B–D association has been re-established.
6. Letting `bdev_nvme` resend on B or C.
7. Accepting a write whose ticket is below the floor, or when the index has no data for the decision.
8. Using one counter per namespace while a queue carries several namespaces.
9. Doing the check and the accept in two separate critical sections.
10. Trusting ticket fields from a host that is not on the relay list.
11. Forgetting that Write Zeroes and deallocate need the same check as Write.
12. Leaving the zero-copy write path enabled without a hook.

## 17. Related requirements outside this mechanism

A working two-path setup also needs the following. They are not part of the ticket design.

- **Same identity on B and C:** same subsystem NQN, serial, namespace ID, NGUID/UUID; disjoint controller ID ranges (`min_cntlid` / `max_cntlid`). Otherwise Linux rejects the second path.
- **Error mapping:** when C loses B, or B loses D, the host should receive a path-related status or an ANA "inaccessible" state, not a generic error. Linux fails over only on path-related status; other errors are retried on the same path and then reported.
- **Flush:** `bdev_nvme` completes Flush locally unless `enable_flush` is set (default off, option added in SPDK v25.09). Set it on B, C and D.
- **Reservations:** SPDK keeps reservation state inside each target process, so B and C would disagree.

## 18. Verified facts and their sources

Linux mainline at commit `0df8958` (v7.4-rc5), `drivers/nvme/host`:

- A request is completed with an error when DNR is set or after `nvme_max_retries` (default 5). With multipath, a path-related status (SCT 3h) causes failover to another path. Any other status causes a retry on the same path.
- Failover resubmits immediately. There is no quiesce wait in this tree.
- NVMe/TCP teardown shuts the socket down first and cancels and requeues requests afterwards. After the shutdown, Linux TCP answers new data with a reset, not an acknowledgement. NVMe/RDMA teardown has the same order.
- CID = 4-bit generation counter + 12-bit tag. The generation advances at each completion.
- ACRE is enabled only when the controller reports a non-zero CRDT1.
- A write is sent in-capsule only when its length is at most the in-capsule size announced by the target.

SPDK at commit `5e718ba` (v27.01-pre):

- `bdev_nvme`: `bdev_retry_count` defaults to 3. Path errors and local aborts are resent without counting while a path may come back. With the count at 0 nothing is resent.
- The target waits for outstanding I/O when a queue disconnects; it does not cancel it. A controller is freed after its last queue.
- TCP in-capsule data size defaults to 4096 bytes.
- With ACRE enabled, the target sets CRD = 1 on every error without DNR.
- No check for a reused outstanding CID was found in the target.
- `spdk_bdev_io_get_nvme_status()` returns `cdw0`, status type and status code only.
- The initiator's default host ID is a random UUID generated at process start.
- `dup_host_policy`, the subsystem `passthrough` option and `spdk_nvmf_set_custom_admin_cmd_hdlr()` exist as described.

Everything else in this document is design, not verified behaviour.

## 19. Limits and suggested order of work

Limits:

- Safety assumes the host obeys the CID rule and the transport delivers each queue's commands reliably and in order (TCP, RDMA).
- Progress after a refusal depends on the host. The `standard` profile on a Linux host can end in I/O errors for workloads that rewrite the same blocks; use the `linux` profile there.
- The `linux` profile and the optional sources were checked against one kernel version only. Check the customer's kernel before enabling them.
- B does extra work per write under a per-namespace lock. Measure it.
- A host that follows NVMe 2.1 communication-loss rules waits before it retries and would not create stale writes. Do not rely on hosts having this.

Order of work:

1. Counter, slot tables, ticket capture, statistics, `count_only` mode, direct path on B only.
2. Recent-writes index and the admission decision, still `count_only`.
3. Relay on C: sync command, `last_seen`, ticket forwarding, relay host list on B.
4. In-flight ordering, unknown-result handling, D configuration, fixed host ID for B.
5. Refusal status, host profiles, `enforce` mode.
6. Fault-injection tests from section 15.
7. Optional Linux-only ticket sources.
