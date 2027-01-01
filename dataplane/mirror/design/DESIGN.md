# The dnv mirror: design

This is the design of `dnv_mirror`, a RAID1 bdev module for dnv's SPDK data
plane. `REQUIREMENTS.md` says what it must do, `DECISIONS.md` why, and
`CONTRACTS.md` what the parts around it must provide. Every SPDK statement
cites the SPDK 26.09 tree as `spdk-26.09/<path>:<line>`, relative to the
`dataplane` folder that holds `mirror/design/`; `CITATIONS.md` has the
quote for each one and `tools/check_citations.py` checks them. Numbers
marked "default" are settable.

## 0. In short

- A mirror has 1 to 3 legs (4 slots, so a replace can run with one extra).
  A write is acknowledged when every healthy leg has it.
- Each leg starts with a **superblock** in two alternating 4 KiB slots. It
  records the term, a random instance, a generation, and the state of every
  slot (healthy, out, removed). That is all the mirror keeps on disk while
  it runs.
- When a leg fails, the mirror writes the new healthy set to the remaining
  healthy legs before the write that saw the failure completes. It goes on
  down to one leg. The last healthy leg is never failed.
- While it runs, the mirror keeps in memory, for each leg that is out, a
  bitmap of the regions that leg missed. A returning leg gets those regions
  copied. The maps are saved to disk only at an orderly stop.
- A start takes the newest superblock among the legs the agent passes; every
  leg it calls healthy must be among them, or the start is refused (md's
  rule). A start is all or nothing.
- After an unclean stop the mirror compares every region that holds data
  (the agent says which) across the healthy legs, and makes a region equal
  before any read of it completes.
- A pool-wide lease freezes a primary that can neither reach nor drop a
  healthy leg. A frozen mirror writes nothing.
- The agent drives every membership change through RPCs and decides when a
  failed leg comes back.

## 1. Names

| Word | Meaning |
|---|---|
| leg | One copy of the mirror's data: a bdev, normally a bdev_nvme namespace on a DN |
| slot | One of the 4 places for a leg in the superblock's member table |
| healthy | A leg that holds every acknowledged write; the healthy set is in the superblock |
| out | A member leg that is not healthy and receives nothing |
| filling | An out leg being brought back: it receives every write while a copy or compare runs |
| removed | A former member; its own superblock says so |
| region | The unit of copying, comparing and marking. Its size is given at create |
| superblock | The 4 KiB record at the head of each leg (section 3) |
| term | The owner's number from etcd, passed in by the agent |
| instance | A random id chosen at every start |
| generation | A counter that grows by one at every superblock change |
| key | (term, generation); a larger key is newer |
| missed map | In memory: for one out leg, the regions it did not get |
| data bitmap | From the agent: the regions that hold data |
| unverified | In memory: regions that may differ across the healthy legs |
| owner thread | The SPDK thread that runs a mirror's control work |
| lease group | The mirrors of one pool, which keep or lose the lease together |

A slice grows by appending a new mirror to its concat. A mirror never
changes size, and a new mirror needs no first sync (section 7.1).

## 2. Where it sits, and what SPDK gives it

- Above the mirror is dnv's concat, and above that the lvol bdevs of one
  lvol store. The lvol bdev turns every error into a plain failure
  (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:871-872`) and fails a reset
  instead of passing it down
  (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:958-961`). So the status a host
  sees is decided by the gate, not by the mirror. The lvol bdev offers no
  FLUSH (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:857-858`).
- Below the mirror are the legs. The mirror opens each with
  `spdk_bdev_open_ext` (`spdk-26.09/include/spdk/bdev.h:502`) and claims it
  with `spdk_bdev_module_claim_bdev_desc`
  (`spdk-26.09/include/spdk/bdev_module.h:254`) using
  `SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE`, the claim type the header asks new
  code to use (`spdk-26.09/include/spdk/bdev_module.h:181`); this claim is
  released when the descriptor closes
  (`spdk-26.09/lib/bdev/bdev.c:9375-9376`).
- When a leg bdev is unregistered, the bdev layer sends REMOVE to every open
  descriptor (`spdk-26.09/lib/bdev/bdev.c:8682`), and the descriptor must be
  closed by its owner (`spdk-26.09/include/spdk/bdev.h:494-497`). The mirror
  treats REMOVE as a failure of that leg, then closes the descriptor.
- dnv's SPDK application runs with auto-examine off. Auto-examine is on by
  default (`spdk-26.09/lib/bdev/bdev.c:45`) and is switched off by
  `bdev_set_options` at startup only (`spdk-26.09/lib/bdev/bdev_rpc.c:78`),
  so nothing assembles itself when a bdev appears. The agent examines
  nothing: it loads each slice's store by name, with the fork's
  `bdev_lvol_load_lvstore` on the slice's concat
  ([blobstore/README.md](../../blobstore/README.md), fork change 28). The
  mirror has no examine callbacks, so it never assembles itself; a module
  that has them must call `spdk_bdev_module_examine_done`
  (`spdk-26.09/include/spdk/bdev_module.h:109`).
- The mirror reports no write cache (`write_cache = 0`,
  `spdk-26.09/include/spdk/bdev_module.h:441`). What hosts are told is set
  per NVMe-oF subsystem from all its namespaces
  (`spdk-26.09/lib/nvmf/subsystem.c:2228-2229`); `CONTRACTS.md` section 5
  says what the gate and agent must do about that.

## 3. On disk

### 3.1 Leg layout

| Leg bytes | Content |
|---|---|
| 0 to 4095 | Superblock slot A (even generations) |
| 4096 to 8191 | Superblock slot B (odd generations) |
| 8192 to the data offset | Saved-map area (section 3.4), written only at an orderly stop |
| data offset to end | Mirror data: mirror block x is at leg byte data offset + x × block size |

- The data offset is the end of the saved-map area rounded up to 1 MiB.
- Every leg has a 4096-byte block size; a leg with any other block size is
  refused. The superblock relies on a 4 KiB write being atomic, which a leg
  with 512-byte blocks does not promise.
- All legs of a mirror have the same region size, the same data offset and
  the same data size; create fixes them and they never change.
- The data size is a whole number of regions. The agent chooses the region
  size (for example the store's cluster size or a multiple of it) and the
  data size, so that the concat's members are whole numbers of clusters.

### 3.2 Superblock

Little-endian, 4096 bytes, written in one 4 KiB write (the drives write
4 KiB atomically).

| Offset | Size | Field |
|---|---|---|
| 0 | 8 | Magic `DNVMIRSB` |
| 8 | 2 | Major version (1); a mirror refuses a larger major version |
| 10 | 2 | Minor version (0) |
| 12 | 4 | CRC32C of the 4096 bytes with this field set to 0 |
| 16 | 16 | Array UUID (also the mirror bdev's UUID) |
| 32 | 16 | This leg's UUID |
| 48 | 8 | Term |
| 56 | 16 | Instance (random per start) |
| 72 | 8 | Generation |
| 80 | 4 | Flags: bit 0 ORDERLY_STOP, bit 1 SAVED_MAPS, bit 2 FORCED |
| 84 | 4 | Block size in bytes |
| 88 | 8 | Region size in blocks |
| 96 | 8 | Data offset in blocks |
| 104 | 8 | Data size in blocks |
| 112 | 8 | Saved-map area size in bytes |
| 120 | 1 | Resync source slot (255 = none) |
| 121 | 7 | Reserved |
| 128 | 4 × 32 | Member table, one entry per slot: leg UUID (16), state (1: 0 empty, 1 healthy, 2 out, 3 removed), reserved (15) |
| 256 | 32 | Forced-start record: term (8), generation (8), mask of the healthy slots it left out (1), reserved (15) |
| 288 | 48 | Saved-map record: key and instance of the orderly stop that wrote the maps (8 + 16 + 8), a mask of the maps present (1), reserved (15) |
| 336 | 3760 | Reserved, zero |

- Generation g goes to slot g mod 2, so the previous superblock is never
  overwritten by the next. A write that is tried again after a failed
  attempt skips a generation rather than write the slot of the last
  durable superblock (6.2, 6.5; `mirror/docs/DESIGN_ISSUES.md` 26).
- A slot is valid if its magic, major version and CRC are right. A leg's
  superblock is its valid slot with the larger key. A leg with no valid
  slot has no superblock. Each slot is read with a read of its own: a slot
  whose read fails is unread and counts as a slot with no valid superblock,
  but a leg with an unread slot is refused by every operation that probes
  it, except a start that marks it out, a forced start from it alone
  (7.2, 7.4; `DESIGN_ISSUES.md` 25) and `dnv_mirror_read_superblock`,
  which answers it (13). A given leg the start marks out stays attached:
  its re-add probes nothing and compares every region (3.4, 9.3).
- The superblock is the same on every leg it is written to, except the
  leg-UUID field, and except that a removed leg's own copy marks its slot
  removed (section 9.5); in the copies on the other legs that slot is
  empty.
- Keys are compared by term, then generation. Two different superblocks
  with the same key (they would differ in instance) mean a fork; the start
  refuses them and needs an operator. The random instance keeps keys unique
  even when the same term starts a mirror twice.

### 3.3 What the superblock is used for

- The healthy set: the slots in state healthy. Every superblock is written
  to every leg it names healthy, and counts only once it is on all of them
  (section 6).
- The start rule (section 7.2) reads nothing else from etcd: the term comes
  in the start call, and the leg list is what the agent passes.
- The member table also lets the mirror refuse a leg that belongs to
  another array or was removed.

### 3.4 Saved-map area

Written only by an orderly stop (section 10), to every healthy leg, before
the superblock that says so.

- It is a sequence of 4 KiB blocks. Each block has a 64-byte header (magic
  `DNVMIRMP`, the key and instance of the orderly stop, the map number, the
  block number, the number of regions it covers, CRC32C of the block) and
  4032 bytes of bitmap (32,256 regions).
- Maps 0 to 3 are the missed or still-to-fill maps of slots 0 to 3. Map 4
  is the unverified map of an unfinished resync. A last block holds the
  positions of any copy or resync and the resync source.
- Size: for N regions, 5 × ceil(N / 32256) + 1 blocks. Example: a 4 TiB
  mirror with 1 MiB regions has 4,194,304 regions, 131 blocks per map, 656
  blocks (2.6 MiB) in all, so its data offset is 3 MiB. With 4 MiB regions
  it is 1 MiB.
- A start uses the maps only if the superblock it starts from has
  ORDERLY_STOP and SAVED_MAPS, every healthy leg's superblock has that same
  key, and every block it reads has the same key and a good CRC. If
  anything is off, it ignores the maps: out legs then get a full compare
  and the resync starts over. That is slower, never wrong.
- A saved missed map is used for an out leg only if that leg's own
  superblock is older than the orderly stop's key. A newer one means
  another lineage has written the leg since the stop (for example a forced
  start from it), so its history is unknown and it gets a full compare
  (F20). A leg given to the start with a slot that could not be read (3.2)
  gets no map either: that slot may hold such a superblock, which a forced
  start from the leg alone writes to that leg only (`DESIGN_ISSUES.md` 25).

## 4. In memory

Per mirror (`struct dnv_mirror`):

- The legs (`struct dnv_mirror_leg`, one per slot): UUID, bdev name,
  descriptor, state (empty, healthy, failing, out, filling, removed), its
  **todo bitmap** (the missed map while out; the regions still to copy or
  compare while filling; none for an out leg whose history is unknown),
  copy position, last failure (reason, NVMe status, time), and the time of
  the last successful IO, kept as an atomic tick count.
- The **leg-set word**: one atomic 64-bit value with the healthy mask (bits
  0 to 3), the filling mask (bits 4 to 7) and the decided generation (bits
  16 to 63). A write reads it once and gets a consistent view.
- The **durable generation** (atomic): the generation of the newest
  superblock that is on every leg it names healthy.
- The last durable superblock, and a queue of superblock changes waiting to
  be written.
- The **unverified bitmap**: regions that may differ across the healthy
  legs because the start was unclean. The start sets every bit; the data
  bitmap narrows it (8.2).
- The **failed-write bitmap**: regions whose write failed on every healthy
  leg (5.2 step 8). It is kept apart from the unverified bitmap because
  narrowing clears many bits without taking each region's barrier, and must
  never clear a bit that a failing write has just set (14, rule 5). A
  region is **unverified** if it is set in either bitmap.
- The **data bitmap** from the agent, when it has given one.
- The **barrier table**: 1024 buckets (default), each with two atomic counts
  of IOs in flight, one for writes and one for reads, and an atomic barrier
  word (none, copy, equalize, scrub). A region uses bucket region mod 1024.
  Copy and scrub barriers wait only for the write count, since reads go on
  under them; with one shared count, a steady stream of reads could keep
  such a barrier waiting for ever. An equalize waits for both counts.
- Two atomic **epoch counters** and an epoch number, used to wait until the
  writes issued before a leg-set change have ended (section 14).
- Resync state (on, position, source slot, waiting for a data bitmap),
  scrub state, options (deadline, rate), the lease group, and the
  `no_orderly` flag.

Per thread (`struct dnv_mirror_channel`, the mirror's IO channel): a
channel for each leg (it may be missing, section 5.9), the IOs parked on a
barrier, the writes parked until a superblock is durable, per-leg counts of
IOs in flight with their start ticks, and two pollers (deadline, parked
IO).

Memory: each bitmap is N/8 bytes. A 4 TiB mirror with 1 MiB regions has
512 KiB per bitmap, so at most about 3 MiB for its maps.

## 5. The IO path

### 5.1 Splitting at region boundaries

- Reads and writes are split at region boundaries by the bdev layer: the
  mirror sets `optimal_io_boundary` to the region size in blocks
  (`spdk-26.09/include/spdk/bdev_module.h:531-534`) and
  `split_on_optimal_io_boundary`
  (`spdk-26.09/include/spdk/bdev_module.h:471-479`), and the layer splits an
  IO that crosses a boundary (`spdk-26.09/lib/bdev/bdev.c:3123`).
- That flag cannot split Unmap or Write Zeroes
  (`spdk-26.09/include/spdk/bdev_module.h:476-477`); the bdev layer splits
  those only by size (`spdk-26.09/lib/bdev/bdev.c:3170-3174`,
  `spdk-26.09/lib/bdev/bdev.c:3156-3160`). So the mirror cuts them at region
  boundaries itself and completes the parent when every piece has ended.
- Each piece then touches one region, which is what the barrier, the missed
  maps and the unverified map work on.

### 5.2 Writes

For one piece of a write, in region R, on the caller's thread:

1. If the mirror is not running (frozen, stopping), fail it at once.
2. Count it in the epoch counter (section 14), then in bucket(R)'s write
   count. If that bucket has a barrier, undo both counts and park the
   piece; the channel's parked-IO poller (every 50 µs, default) tries it
   again from this step, so it reads the epoch and the leg-set word afresh.
   A parked piece holds no count, so it never holds up an epoch drain or
   another barrier (14, rule 10).
3. Read the leg-set word. The targets are the healthy and the filling legs.
   The piece remembers the decided generation it saw.
4. For every out leg that has a todo bitmap, set bit R in it (atomic OR)
   before the piece can complete.
5. Send the piece to every target leg and record its start time for the
   deadline (section 5.7).
6. When a leg IO fails:
   - on a filling leg: set bit R in that leg's todo bitmap; the piece does
     not wait for anything more because of it;
   - on a healthy leg: set bit R in that leg's todo bitmap if it has one,
     and send the failure (leg, region, status) to the owner thread.
7. When every leg IO has ended:
   - if every healthy target succeeded, drop the bucket count and the epoch
     count; then complete the piece if the durable generation is at least
     the decided generation it saw, or park it until the owner announces
     that generation;
   - if a healthy target failed, keep both counts until the owner has
     handled the failure: either it has taken those legs out of the leg-set
     word (and set R in their missed maps), then drop the counts and park
     the piece until that exclusion superblock is durable, then complete
     it; or no healthy leg would remain, then drop the counts and fail it
     upward, as in step 8. Until the owner has taken it out, a failed leg
     still counts as healthy, and an equalize or copy of R could read it and
     write its old data over this write; the counts hold off any equalize or
     copy of R until then (14, rule 8).
8. When a piece failed on every healthy leg at once, the owner does not
   fail those legs (the last healthy leg is never failed). The piece fails
   upward, region R is set in the failed-write bitmap so that it is made
   equal before the next read, and `no_orderly` is set, so this instance
   never writes the orderly-stop flag.

A write therefore completes only after every leg IO it issued has ended,
and is acknowledged only when every healthy leg has it, or when a
superblock that no longer calls the missing legs healthy is durable.

### 5.3 Reads

1. If the mirror is not running, fail the read.
2. Count it in bucket(R)'s read count. If R is unverified (section 4),
   undo the count, ask the owner to make R equal (section 8.3), and park
   the read until it is done. If bucket(R) has an equalize barrier, undo
   the count and park the read. A parked read must not keep its count: the
   equalize it waits for waits until that count is zero. A parked read
   starts again from this step. Copy and scrub barriers do not stop reads:
   those only write to legs that are not healthy, or do not write.
3. Pick a healthy leg that has a channel on this thread, with the fewest
   reads in flight.
4. If the read fails, send the failure to the owner (the leg is failed as
   in section 6, unless it is the last healthy leg), set bit R in that
   leg's todo bitmap once it has one, and send the read to another healthy
   leg that has not been tried. The host sees an error only when no healthy
   leg is left to try.

The store above never retries a read
(`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:871-872` turns the error into a
failure), so the retry inside the mirror matters.

### 5.4 Write Zeroes and Unmap

- Both go to every healthy and filling leg as commands, one piece per
  region, under the same rules as writes (barrier, todo bits, completion).
- The mirror says it supports both. If a leg did not support Write Zeroes,
  the bdev layer would emulate it with ordinary writes from a zero buffer
  (`spdk-26.09/lib/bdev/bdev.c:4137-4139`,
  `spdk-26.09/lib/bdev/bdev.c:6937`); dnv requires native Write Zeroes on
  every hop, so this costs only speed if it is ever missing.
- What a leg returns after an Unmap is not defined. The store above zeroes a
  cluster before it first uses it (`CONTRACTS.md` 1), so it never reads
  space it unmapped, and legs may differ there without harm.

### 5.5 Reset from above

- The mirror sets `reset_io_drain_timeout` to
  `SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE`
  (`spdk-26.09/include/spdk/bdev_module.h:37`). The bdev layer then aborts
  its own queued IO (`spdk-26.09/lib/bdev/bdev.c:7209`), waits up to that
  many seconds for the IO in flight, and skips the reset if it drained
  (`spdk-26.09/include/spdk/bdev_module.h:662-664`,
  `spdk-26.09/lib/bdev/bdev.c:7132-7137`); otherwise the reset reaches the
  mirror (`spdk-26.09/lib/bdev/bdev.c:7120-7124`).
- When it does, the mirror waits until its IO in flight has ended (each leg
  IO is bounded by the deadline) and completes the reset. It never resets a
  leg because the layer above asked.

### 5.6 No flush

The mirror does not offer FLUSH and reports no write cache. dnv's drives
have no volatile cache, and nothing above sends a flush.

### 5.7 The leg deadline

- Every leg IO, superblock writes and probes included, has a deadline: 3 s
  by default. Each channel's deadline poller (every 100 ms) looks at the
  oldest IO in flight on each leg.
- When an IO is past its deadline, the channel tells the owner, and the
  owner calls `spdk_bdev_reset` on that leg
  (`spdk-26.09/include/spdk/bdev.h:2032`). For a bdev_nvme leg this resets
  the controller (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:3430`,
  `spdk-26.09/module/bdev/nvme/bdev_nvme.c:3226`). IO on the wire is then
  completed as aborted by SQ deletion, and new IO to the bdev being reset
  is aborted (`spdk-26.09/lib/bdev/bdev.c:3745-3746`). On a multipath leg
  the reset walks every path's controller in turn
  (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:3100-3116`).
- A controller can carry several legs (of other mirrors), and every bdev of
  a controller on one thread shares its queue pair
  (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:977`). So one reset can fail
  legs of many mirrors at once. Each of them is handled as an ordinary
  failure; the agent re-adds them later.
- The mirror does not rely on bdev_nvme's own IO timeout: with it off
  (`timeout_us = 0`, the default, `spdk-26.09/module/bdev/nvme/bdev_nvme.c:274`)
  no timeout callback is registered
  (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:6152`), and with it on, the
  callback first reads the controller status register
  (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:4985`), which over NVMe-oF is a
  synchronous admin command (`spdk-26.09/lib/nvme/nvme_fabric.c:146`,
  `spdk-26.09/lib/nvme/nvme.c:316`) and can stall the thread.
  `CONTRACTS.md` section 4 lists the bdev_nvme settings.

### 5.8 Out of memory

When a leg submit returns -ENOMEM, the mirror queues a retry with
`spdk_bdev_queue_io_wait` (`spdk-26.09/include/spdk/bdev.h:2297`), which
must be called right after that failure
(`spdk-26.09/include/spdk/bdev.h:2280-2284`). The mirror never completes a
RESET with the NOMEM status, which the bdev layer forbids
(`spdk-26.09/include/spdk/bdev_module.h:384-389`).

### 5.9 Channels, and legs that cannot be reached

- The mirror is an IO device (`spdk-26.09/include/spdk/thread.h:688`). Its
  channel create callback asks each leg for a channel with
  `spdk_bdev_get_io_channel` (`spdk-26.09/include/spdk/bdev.h:1181-1183`).
- That can fail: bdev_nvme cannot create a queue pair while the connection
  is down (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:3719-3721`) and then
  refuses the channel when `reconnect_delay_sec` or `bdev_retry_count` is 0
  (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:3728`).
- So the mirror's channel opens even if some legs have no channel. A
  healthy leg without a channel on a thread counts as a failed IO for every
  write sent from that thread, and is never picked for a read there. The
  channel tries again to get it at most once a second (default).

### 5.10 What each status means to the mirror

The mirror reads a failed leg IO's NVMe status with
`spdk_bdev_io_get_nvme_status` (`spdk-26.09/include/spdk/bdev.h:2335`) for
the status report only. Every error fails the leg; the status does not
change what the mirror does, because on lvol-backed legs a media error and
a path error look alike (the DN's lvol reports every error as a failure,
`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:871-872`, which the DN's target
sends as Internal Device Error,
`spdk-26.09/include/spdk/nvme_spec.h:1615`). The statuses the mirror will
mostly see:

| Status as read | Usual cause |
|---|---|
| Aborted, SQ deletion (`spdk-26.09/include/spdk/nvme_spec.h:1617`) | The leg's controller was reset, or its connection dropped |
| Aborted by request (`spdk-26.09/include/spdk/nvme_spec.h:1616`) | New IO to a leg bdev that is being reset |
| Internal Device Error | Any error on the DN's lvol; also a plain failure on the CN with no NVMe status (no path, controller failed, bdev going away), which the bdev layer reports this way |

## 6. The owner thread and superblock changes

### 6.1 Owner threads

The module creates a small fixed set of SPDK threads at init (2 by
default) with `spdk_thread_create` (`spdk-26.09/include/spdk/thread.h:234`)
and gives each mirror one of them. The owner thread runs every control step
of that mirror: superblock writes, exclusions, copies, compares, the
resync, the scrub, probes and the lease check. Channel threads talk to it
with `spdk_thread_send_msg` (`spdk-26.09/include/spdk/thread.h:513`), and it
reaches every channel with `spdk_for_each_channel`
(`spdk-26.09/include/spdk/thread.h:798`). Periodic work uses pollers
(`spdk-26.09/include/spdk/thread.h:605`).

- The owner thread opens and closes its mirror's legs: SPDK requires a
  descriptor to be closed on the thread that opened it
  (`spdk-26.09/lib/bdev/bdev.c:9419`), and sends the descriptor's events,
  REMOVE among them, to that thread (`spdk-26.09/lib/bdev/bdev.c:5776`).
- The mirror bdev is registered and unregistered on the application
  thread, which SPDK requires (`spdk-26.09/lib/bdev/bdev.c:9461`,
  `spdk-26.09/lib/bdev/bdev.c:8799`); so are the RPC handlers.
- The owner holds a mirror channel of its own and sends all its leg IO
  through it, so that its superblock writes, copies and probes get the same
  deadline handling as host IO (5.7).
- A message between threads cannot fail: SPDK treats every error of
  `spdk_thread_send_msg` as fatal
  (`spdk-26.09/include/spdk/thread.h:504`). The owner threads must
  therefore outlive every mirror, since a message to a thread that has
  exited ends the process; the module finishes asynchronously
  (`spdk-26.09/include/spdk/bdev_module.h:136`), only after its last mirror
  is gone.

### 6.2 Writing a superblock

1. Changes queue on the owner and are written one superblock at a time; the
   changes queued meanwhile are merged into the next one.
2. The new superblock is the last durable one with the change applied, the
   instance's term and instance, and the next generation: the lowest above
   every generation this instance has tried whose slot is not the slot of
   the last durable superblock. Without a failed attempt that is generation
   + 1; after one it can skip a generation (3.2, 6.5).
3. It is written to its target legs (6.3) at slot generation mod 2, from
   the owner's own channels, each write with the leg deadline.
4. When every write has ended:
   - if it reached every target it names healthy, it is **durable**: the
     owner stores the durable generation, updates the leg-set word, and
     visits every channel to release the writes parked on it (5.2);
   - otherwise the failed legs are handled as in 6.5.

### 6.3 Kinds of change

| Change | New healthy set | Written to | If a leg named healthy fails |
|---|---|---|---|
| Start (7.2) | the healthy set of the superblock started from | that set | the start fails (7.2) |
| Exclude failed legs F | H − F (never empty) | H − F | retry without the newly failed legs |
| Add leg X (9) | H + X | H + X | retry without the failed legs, under the anchor rule (6.4) |
| Remove healthy leg X (9.5) | H − X | H − X; once that is durable, X gets its own copy with its own slot marked removed | a failure of X's own copy is ignored; others: retry without them |
| Change the resync source (8.4) | H | H | retry without the failed legs |
| Orderly stop (10) | H, with ORDERLY_STOP and SAVED_MAPS | H | retry without the failed legs |
| Forced start (7.4) | the legs given that S calls healthy | those legs | the start fails |

H is the healthy set of the last durable superblock. Every superblock goes
to every leg it names healthy, and counts only once it is on all of them.
In the copies on the remaining legs, a removed leg's slot is empty. A leg
that has never been a member (a new leg whose add superblock is not yet
durable) is written as an empty slot, never as out.

### 6.4 The anchor rule

Every new healthy set shares at least one leg with the healthy set of the
last durable superblock. Exclusions, removals, source changes and orderly
stops only take legs away, so they keep it as long as the result is not
empty. An add is the one change that brings a leg in. If the superblock
that adds X fails on every leg of H, X is not promoted: retrying with X
alone would leave a healthy set that no old leg records, and a start from
the old legs could not see it. The mirror then has no reachable healthy
leg, holds its writes, and loses the lease (section 11). The model checks
this case (`model/README.md`, mutant `no-anchor`).

Why the rules are enough, in short: take the newest superblock S among the
legs a start can read. If some older primary had gone on to a newer
superblock T, the chain from S to T is a sequence of durable superblocks,
each sharing a leg with the one before and each on all the legs it names
healthy. Its first step after S shares a leg with S's healthy set, and the
start has all of those legs, so that step would be visible to the start,
which contradicts S being the newest it saw. So a start that passes the
rule sees the latest durable superblock, and since every leg it names
healthy is fenced, no older primary can write another one. The model checks
this, with partial writes, crashes, fences and returning legs.

### 6.5 When a superblock write fails on a leg

- The failed legs that the superblock named healthy are dropped and the
  superblock is written again, under the same change, with the next
  generation (6.2 step 2), never in the slot of the last durable
  superblock: the failed attempt may have reached no leg, and a retry torn
  in that slot would leave such a leg with an older superblock than the
  durable one.
- An exclusion whose result would be empty is not written: those writes
  fail upward instead (5.2, step 8).
- For a start or a forced start, any failure fails the start (7.2).
- If no leg of H is left to write to, nothing can be recorded. The mirror
  holds its writes and its lease runs out (section 11). Meanwhile the
  writer tries again every second (default), on the same set of legs and
  never on fewer: a retry to the same set is as safe as the first try, and
  lets a short error clear before the lease runs out.

## 7. Create, start, forced start, takeover

### 7.1 Create

`dnv_mirror_create` (section 13) takes the legs (1 to 3 bdev names), the
region size, the term, the lease group, and optionally the data size and
the array UUID.

1. Open and claim every leg. Every leg must have a 4096-byte block size
   (3.1) and no valid superblock, unless the call says `wipe`. A leg with a
   superblock slot that cannot be read (3.2) is refused, `wipe` or not.
2. Compute the saved-map area, the data offset and the data size (the
   largest whole number of regions that fits on the smallest leg, or the
   size given if it fits).
3. First zero the start of the data area of every leg: one Write Zeroes
   per leg, all sent at once, of `DNV_MIRROR_CREATE_ZERO_BYTES` (1 MiB) from
   the data offset, or of the whole data area when it is smaller. A leg that
   fails it fails the create with -EIO, `zeroing the start of the data area
   failed on leg <bdev>`, before any superblock slot of any leg is written
   (the other legs' zeroing may have ended by then). Then write zeros over
   slot A of every leg: an old array's superblock there may have a larger
   key than generation 1, would stay the leg's superblock, and every later
   start would refuse the leg as foreign. Then write the first superblock,
   generation 1 (so slot B), with every leg healthy, to every leg. All
   writes must succeed, or the create fails and nothing is registered. The
   zeroing goes first so that a leg that carries this array's superblock
   proves the zeroing ended on every leg; a create refused before its writes
   (step 1, the layout, a lost lease) writes nothing.
4. Register the bdev (7.2 step 11). No resync and no first copy: the create
   zeroes the first 1 MiB of the data area, so the layer above reads no old
   bytes where its own record goes (the store's super block and its first
   metadata pages; `DESIGN_ISSUES.md` 27), and the rest of the legs' old
   contents never matters, because the store above zeroes each cluster
   before it first uses it and creates its own metadata region with zeros
   (`CONTRACTS.md` 1). A start, an add, a replace and a re-add zero nothing:
   the data exists, or the new leg is filled before it serves a read.

### 7.2 Start

`dnv_mirror_start` takes the legs (bdev names), the term, the lease group
and options; among them the array UUID the start expects (`uuid`), the
floor of the group's last forced start (`min_term`) and `dry_run`. Every
leg the agent passes is fenced at the term: the worker fences each leg at
its DN and relays the confirmations, and the agent attaches and passes only
the legs confirmed at its term (`CONTRACTS.md` 3, and 5 item 3).

1. Open and claim every leg; read its two superblock slots, slot A, then
   slot B, a 4 KiB read each with the leg deadline, on the owner thread. A
   slot whose read fails is unread (3.2); a leg is unreadable when both
   reads fail or a read passes the deadline (no second read then).
2. If any leg is refused, refuse the whole start and name the leg; the
   agent may try again without it. The mirror never picks which legs to
   use, so a start stays all or nothing. A leg is refused if it cannot be
   read, has no valid superblock, belongs to another array, or has a
   superblock that marks its own slot removed, or if two given legs have
   the same leg UUID. Another array is any array but `uuid` when the call
   gives one: the first given leg of another array is named whatever the
   other legs carry; without `uuid` it is any array but the one most given
   legs carry. Refuse the start if the term is smaller than the newest term
   on the legs, or if the lease of its lease group and term is already lost
   (11.1). Once the start knows which legs it would keep healthy (steps 4
   and 6), refuse, naming it, a leg among them with an unread slot: that
   slot may hold the leg's newest superblock, which can have excluded a leg
   the other slot calls healthy (`DESIGN_ISSUES.md` 25). A leg with an
   unread slot that the start marks out is no bar; it gets no saved map
   (step 8).
3. Let S be the superblock with the largest key among the legs. If another
   leg holds a different superblock with the same key, refuse (a fork).
   Refuse a given leg whose UUID is not in S's member table: a former
   member whose own "removed" copy did not land (9.5), or a new leg whose
   add was never durable.

   3a. With `min_term`, refuse the start (naming no leg) when S's term is
   below it. The agent passes the term of the group's last forced start
   that acted: that start wrote a superblock of its term to every leg it
   kept, so S is that old only when no such leg is given, and the legs
   given are the ones the forced start gave up (`CONTRACTS.md` 5 item 4).
   This comes after every refusal that names a leg for its superblock and
   before step 4.
4. **The rule:** every slot that S marks healthy must be one of the legs
   given (matched by leg UUID). If not, refuse, and name the missing leg
   UUIDs in the error. This is md's rule; F1 in `REQUIREMENTS.md` is why.
5. The start is clean if S has ORDERLY_STOP and every healthy leg's own
   superblock has S's key.
6. Choose a new instance. Build the start superblock: the given term, the
   new instance, generation S + 1, S's member table, the given legs that S
   does not call healthy marked out, ORDERLY_STOP and SAVED_MAPS cleared,
   and, if the start is not clean, the resync source (the lowest healthy
   slot).
7. Write it to every leg S calls healthy. **If any write fails, the start
   fails**: close every leg and register nothing. The agent may try the
   whole start again. It is never retried with fewer legs; the model shows
   why (`model/README.md`, mutant `start-retry`).
8. If the start is clean, read the saved maps (3.4). Missed maps become the
   todo bitmaps of their out legs, but never of a given leg with an unread
   slot (3.4); an unfinished resync's map becomes the unverified bitmap.
   That resync resumes with the source recorded at the stop (in the
   positions block, or else in S) if that slot is still healthy, and
   otherwise with the lowest healthy slot; a changed source is recorded with
   a superblock before any region is equalized (8.1).
9. If the start is not clean, set every region unverified and start the
   resync (section 8).
10. Legs that were given but are not healthy stay open as out. Without a
    saved map their history is unknown, so their todo bitmap is empty and
    unused: they need a full compare when the agent re-adds them.
11. Register the bdev with `spdk_bdev_register`: block size, data size,
    `optimal_io_boundary` and `split_on_optimal_io_boundary` (5.1),
    `write_cache = 0`, the array UUID, `reset_io_drain_timeout` (5.5), and
    the largest `required_alignment` of the legs. The module answers
    `io_type_supported` for read, write, Write Zeroes, Unmap and reset; the
    bdev layer asks once at register and keeps the answers
    (`spdk-26.09/lib/bdev/bdev.c:8539-8541`).

Every refusal of steps 1 to 6, the checks of S's layout against the legs,
and a lost lease or a freeze before step 7 come before any leg is written:
the message of such an error begins with `nothing written: `. Once step 7
has submitted a write, no error says so, since a leg may hold the start
superblock. The agent relies on this to tell a forced start that changed
nothing from one that may have (`CONTRACTS.md` 5 item 4). The RPC's own
refusals of its parameters (-32602, section 13) come before anything is
opened and carry no prefix; the agent's calls never meet them.

**The dry run.** With `dry_run: true` the call decides only. It makes the
checks of the call's parameters and its name, opens every leg read-only
with no claim, makes the probe's checks, reads both slots of each leg as
step 1 does (a read past the deadline is not reset; its leg closes once it
ends), and runs steps 2 to 6 and the layout checks with the same code as
the start. It creates no lease object, registers nothing and writes
nothing, and answers a result that says what the same call without
`dry_run` would decide (section 13); it answers an error only for the
RPC's own refusal of its parameters (-32602) or a call the application
cannot take: one that comes while it shuts down (-ESHUTDOWN), or one
whose request context the RPC layer cannot allocate (-ENOMEM). An
allocation failure inside the dry run is a result with a refusal: its
errno -ENOMEM, and for a leg whose read cannot begin the leg's `read` is
`open_failed`. It cannot see what only
the start meets: a leg another writer has claimed, a lost lease, a leg
removed while it is opened, and the superblock writes themselves.

### 7.3 After a start

- A leg that was healthy at an unclean stop but is absent at the start is
  not in the list, so the rule (step 4) refused the start, unless S had
  already marked it out. Either way, when it comes back it is out with no
  map, and gets a full compare (F7).
- A healthy leg may still differ from the others in regions that had
  writes in flight at the crash; the resync handles that.

### 7.4 Forced start

The same call with `force: true`, for the agent or an operator only; dnv
requires a person to confirm it. It skips step 4 and ignores `min_term`
(step 3a); the rest of 7.2 applies, with these differences:

- Its term must be larger than every term on the given legs; the fresh
  term comes with the request that carries the forced-start mark, which the
  control plane writes in etcd when a person confirms the forced start. With the same term, a leg left out
  could hold a superblock of that term with a larger generation than the
  forced lineage ever reaches; a later start would then take that leg's
  superblock as the newest and lose writes the forced start acknowledged
  (F19).
- The new healthy set is the given legs that S calls healthy. S's healthy
  slots that were not given become out, and the start superblock records
  the force (term, generation, and those slots); every later superblock
  carries the FORCED flag and the record. Given legs that S calls out stay
  out, as in step 6: their data is older, and as the lowest healthy slot
  one of them would become the resync source. If no given leg is healthy in
  S, the forced start is refused.
- It is always unclean: it resyncs and ignores saved maps, since the
  superblocks of the legs left out cannot be checked.
- It may keep a leg with an unread slot (3.2) healthy only when that leg is
  the one leg it keeps healthy: a person decided to start from that leg's
  readable superblock. The dry run shows the leg's `read` as `slot_unread`
  with the term and generation of the slot it read;
  `dnv_mirror_read_superblock` names the slot that was not read. Otherwise
  it refuses the leg, as the start does (step 2).
- The mirror never retries it with fewer legs. The agent may give it again
  without a leg it refused as removed from the array or as of another
  array (properties of the superblocks as read), never without a leg it
  could not read; the dry run shows each leg so left out
  (`CONTRACTS.md` 5 item 4).

When a leg left out comes back it gets a full compare, never a catch-up. A
forced start can lose writes that were acknowledged only on the legs left
out, and the call's reply says so.

### 7.5 Takeover

The agent runs it (`CONTRACTS.md` 5); the mirror's part is the start.

1. The control plane makes the new primary, with term t, and records it
   in etcd; the term reaches the agent in the primary's request.
2. The worker fences every leg of every mirror of the pool at its DN, in
   one parallel round, and relays each confirmation to the new primary
   (decision row 149 of [docs/DECISIONS.md](../../docs/DECISIONS.md)).
3. The agent attaches with bdev_nvme only the legs confirmed at its term.
4. It starts each mirror with those legs. A refused start names the legs
   it needs; the agent waits for them, or a person decides on a forced
   start.
5. It creates the concat over the started mirrors and loads the slice's
   store on it with `bdev_lvol_load_lvstore`. If the store was not unloaded
   cleanly, its load reads the whole metadata region, and the mirror makes
   each region equal before those reads complete.
6. Steps 3 to 5 run while the agent waits one lease (plus a margin) from
   its own receipt of the request that completed the confirmations, on its
   own clock (decision row 150). Then it opens the gate.
7. It asks the store for its used clusters, builds each mirror's data
   bitmap, and passes it (section 8.2).

## 8. Resync after an unclean start

### 8.1 What it does

The resync makes every region equal across the healthy legs. For each
region, on the owner thread, under an equalize barrier (section 14):

1. Raise the barrier on bucket(R) and wait until both its counts (writes
   and reads) are zero.
2. Read R from every reachable healthy leg (in pieces of 128 KiB, default).
3. Compare each leg's data with the source leg's. Write the source's data
   to every leg that differs, only in the pieces that differ.
4. Set R in the todo bitmap of every leg that has one (filling, out and
   failing legs). Such a leg may hold a version of R that the equalize did
   not keep, so it must get R again before it can be healthy.
5. Clear R in the unverified and failed-write bitmaps, then lower the
   barrier.

An equalize starts, and clears its bits, only while a restart would agree
with it:

- the durable generation is at least the decided generation in the
  leg-set word, so every leg-set change it can see is durable and the
  healthy set it works on is the one a restart would use; and
- while a resync runs, the source it uses is the one the durable
  superblock records, or else the durable superblock's lowest healthy slot,
  the one a restart would pick (7.2 step 6, 8.4).

Otherwise the equalize waits for the next durable superblock, and the
reads of R stay parked meanwhile: one superblock write, or, if the writer
is stuck, until the lease runs out. The test is "at least", not "equal": a
superblock that changes no leg (a source record, for example) leaves the
durable generation above the decided one.

Comparing reads every healthy leg but writes only where they differ, which
after a crash is a handful of regions. It costs more inbound traffic to the
primary than a copy would, and spares the drives and the outbound link.

### 8.2 Which regions, in which order

- It starts at once, at region 0, in address order, before any data bitmap
  arrives. That makes the start of mirror 0, where the store keeps its
  metadata, equal early, ahead of the store's load.
- When the agent passes the data bitmap (`dnv_mirror_set_data_regions`),
  regions without data are cleared from the unverified bitmap and skipped.
  Their content can differ across legs without harm: the store never reads
  a cluster before it has zeroed it (`CONTRACTS.md` 1).
- The speed is capped by the mirror's rate (default from the agent), one
  budget shared by the resync and the fills; the scrub has its own rate.
  Reads that wait on a region jump the queue, and the equalizes they ask
  for are not held to the rate.

### 8.3 Reads before a region is compared

A read of an unverified region asks the owner to equalize that region
first and waits (5.3). So no read can return a version of a block that a
later read loses (F2, F9). A region whose write failed on every healthy
leg (5.2 step 8) is set in the failed-write bitmap and is handled the same
way.

### 8.4 When the source is lost

If the source leg fails, it is excluded like any failed leg. The owner then
picks the lowest healthy slot as the new source and records it with a
superblock change (6.3). The resync goes on from where it was once that
superblock is durable; no region is equalized from the new source before
then (8.1). This is safe: every region a reader has seen was already equal
on every healthy leg, and every write since the start went to all of them.

Equalizing earlier would not be safe. After a crash before the change is
durable, the next start still calls the old source healthy, makes it the
source again (the lowest healthy slot, 7.2 step 6), and equalizes a region
back to a version older than one a reader has seen (F2, F17). The same
holds for the exclusion or removal of any leg in a lower slot than the
source.

### 8.5 When it ends

When no region is unverified, the resync is done. A crash before then
starts it over at the next start; an orderly stop saves it (section 10).
While a resync runs, every superblock carries its source slot; after it
ends, they carry 255. No superblock is written only because the resync
ended.

## 9. Membership changes

The agent drives every change. It reads the mirror's status, tests a failed
leg however it likes, and decides when to bring it back. The mirror never
re-adds a leg by itself.

### 9.1 Failing a leg

A leg is failed by any leg IO error, by its deadline, by a REMOVE event, by
a missing channel (5.9), or by `dnv_mirror_fail_leg`. The owner:

1. allocates the leg's todo bitmap (the missed map) if it has none, and
   sets the regions of the failures it was told about;
2. publishes the leg-set word without the leg and with the next decided
   generation, so new writes skip it and mark its missed map (5.2 step 4);
3. writes the exclusion superblock (6.3); when it is durable, the writes
   parked on it complete.

The last healthy leg is never failed (5.2 step 8).

### 9.2 The two steps before a copy or compare

A leg that comes in (add, re-add, replace) is brought to filling first:

1. The owner publishes the leg-set word with the leg in the filling mask:
   from now on every write goes to it too.
2. It waits until every write issued before step 1 has ended (the epoch
   counters, section 14). After this, a write either reached the leg or was
   counted in the map or bitmap the copy uses.
3. If the copy needs the data bitmap (a full compare or copy), the mirror
   now asks for it in its status (with a token), and the agent asks the
   store for its used clusters and passes the bitmap
   (`dnv_mirror_set_data_regions`). Taking the bitmap after step 2 means a
   cluster allocated before the leg started receiving writes is in the
   bitmap, and one allocated after reaches the leg directly.

### 9.3 Re-add (catch-up or compare)

`dnv_mirror_readd_leg` takes a former member that is out. A leg that is
not attached is probed: both its superblock slots must be read (one that
cannot be read refuses the re-add as a leg whose superblock area cannot be
read, 3.2). An out leg that is still attached (it went out on an IO
error, or a start given it marked it out) is re-added without a probe; a
given leg the start marked out with one of its slots unread has no saved
map (3.4, 7.2 step 8). A probed leg's own
superblock must be older (by key) than the mirror's durable superblock;
otherwise another lineage has written the leg (for example a forced start
from it), and the re-add is refused. The agent then removes the leg and
adds it again as a new one, with `wipe`, unless the leg's superblock
carries a forced-start record or cannot be read: then it holds the leg
until a person confirms the wipe (decision row 90). That rule is both too
broad and too narrow ([open_questions.md](../../open_questions.md) A12).

- **With a missed map** (it went out in this instance, or a saved map was
  loaded at a clean start): the todo bitmap is the missed map. No data
  bitmap is needed.
- **Without one** (its history is unknown): the todo bitmap is the data
  bitmap from step 3, and each region is compared, not copied, because the
  leg most likely holds nearly the same data.

The copy loop, on the owner, for each region set in the todo bitmap, at the
mirror's rate:

1. Raise a copy barrier on bucket(R); wait until its write count is zero.
   Writes park; reads go on, since they never read a filling leg.
2. If R is unverified (a resync is running), turn the barrier into an
   equalize barrier, wait for the read count too, and equalize R first
   (8.1).
3. Read R from a healthy leg; write it to the leg (copy), or read the leg
   too and write only the pieces that differ (compare).
4. Clear R in the todo bitmap, then lower the barrier.

A write that fails on the filling leg sets its region again (5.2 step 6),
and so does an equalize of the region (8.1 step 4), so the loop passes over
the bitmap until it is empty. Without both rules a fill during a resync
could copy R while the healthy legs still differ, the equalize could then
change R on the healthy legs, and the leg would be promoted holding a
version that differs from theirs in a verified region (F15). If the leg
becomes unreachable, the fill stops, the leg goes back to out, and its todo
bitmap is kept as its missed map.

A read of a healthy leg that fails fails that leg and the region is read
from another healthy leg. The last healthy leg is never failed (5.2 step
8), so when it cannot read a region no source is left: the fill stops
there and the leg goes back to out, as when the leg becomes unreachable.
No region is skipped, since that would need a record on disk. The status's
`fill_stop` (section 13) keeps the last such stop of the instance: the leg
being filled, the slot whose read failed, the region, the time and a count
of such stops; the agent backs off before it tries that leg's fill again.

**Promotion.** When the todo bitmap is empty:

1. Raise a copy barrier on every bucket and wait until every write count
   is zero, so no write is in flight.
2. Check that the todo bitmap is still empty (if not, lower the barriers
   and go back to the loop).
3. Write the add superblock (6.3) and wait until it is durable. The anchor
   rule (6.4) applies if it fails.
4. Publish the leg as healthy, free its todo bitmap, and lower the
   barriers.

Writes pause for one superblock write; promotion is rare. If the add
superblock cannot be made durable with the leg (the leg's own write
failed, or the anchor rule stopped it), the barriers stay up until a
superblock without the leg is durable, and the leg goes back to out. The
failed attempt may sit on some legs of H and name the leg healthy; a write
acknowledged before a newer superblock replaces it could be missing from a
leg that a start would call healthy.

### 9.4 Add an empty leg

`dnv_mirror_add_leg` takes a new bdev for an empty slot. Like a re-add
without a map, but every region of the data bitmap is copied rather than
compared. The leg must have no valid superblock (or the call says
`wipe`), and both its superblock slots must be read, `wipe` or not (3.2). Its slot UUID is set in the add superblock. Until that superblock
is durable the leg is not a member: superblocks written meanwhile show its
slot empty, and if the add fails, the slot stays empty on disk. The mirror
keeps the leg open in memory as an out slot that is not a member; the
agent may re-add it or remove it. After a restart the slot is empty.

With `wipe`, the mirror first writes zeros over both superblock slots of
the leg, before the leg receives any write (9.2 step 1). A superblock left
there may be newer than any the mirror will write (a leg whose re-add was
refused, 9.3); it would stay the leg's superblock, and a start given the
leg would take it as S and could start from a half-copied leg. With both
slots zeroed, a start given the leg refuses it until its add superblock
lands (7.2 step 2).

### 9.5 Remove

`dnv_mirror_remove_leg` takes a healthy or out leg X. Never the last
healthy leg, and never a filling leg (refused as busy; a replace drops its
own filling leg itself). A remove is two writes, in this order:

1. The remove superblock (6.3), with X's slot empty, goes to the remaining
   healthy legs H − X, like any superblock.
2. Once it is durable, X gets its own copy: the same generation and
   contents, with its own slot marked removed, so that the leg can never be
   taken for a member again. One attempt; if it fails, the agent's own
   record still knows. Then X is closed and its slot is free.

Before step 1 the owner takes X out of the leg-set word and waits until
every write that may still be sent to X has ended (the epoch drain of
9.2), so no write is in flight to X when it is closed.

The order matters (F16). The other way round, a crash between the two
writes could leave X marked removed while the older superblock on H − X
still names X healthy: a start given X would refuse it, a start without X
would need it, and only a forced start could get out. In this order, a
crash between them leaves X with its older superblock, while S, now on
H − X, no longer lists X; so a start given X refuses it (7.2 step 3), and a
start without X passes. The model shows the "removed" copy is not needed for
safety (`model/README.md`, mutant `remove-no-tombstone`), so writing it
later weakens nothing.

A write that fails on X while the remove is under way waits for the remove
superblock, like any write that waits for an exclusion (5.2 step 7). X's
own copy may still be in flight while the next superblock goes to H − X;
the two never share a leg, and X never gets a later generation (14, rule
6).

### 9.6 Replace

`dnv_mirror_replace_leg` takes the old leg X, the new bdev Y and a deadline
(seconds; 0 for none). Y is refused as in 9.4: a valid superblock without
`wipe`, a superblock slot that cannot be read in any case. It is an add and
a remove, as two superblock writes, never one swap:

1. Add Y as in 9.4. X stays healthy and receives every write meanwhile.
2. When Y is healthy (the add superblock names X and Y), remove X as in 9.5.

If Y fails or the deadline passes before step 2, Y is dropped (its slot
becomes empty) and X stays. The deadline bounds only the copy's length: a
Y dropped at it is handled as one that failed, so safety never needs one.
Without one, a Y that stops answering still fails by its leg deadline
(5.7), and the agent ends a replace it no longer wants by failing Y.
Step 2 waits while X is failing or busy, and removes X only while Y is
healthy. The call answers when the fill starts;
the agent follows the replace in the status. If the mirror stops or
freezes, or Y fails, after Y became healthy but before X is removed, the
replace ends there with both legs still members, and the agent finishes it
(removes X) or undoes it (removes Y). With a single swap, a one-leg mirror X being
replaced by Y could later restart from X alone and lose every write made on
Y (model mutant `single-swap`). Replace is also the mirror's own way to move
a leg to another DN: every copy is kept throughout, and the data passes
through the primary.

## 10. Orderly stop and resume

`dnv_mirror_stop`. The agent calls it only after the gate has drained, the
store above has unloaded cleanly and the concat is gone.

1. The mirror stops taking IO (new IO fails), waits for the IO in flight to
   end, and stops its copy, resync and scrub loops at a region boundary.
2. If `no_orderly` is set (5.2 step 8), it writes nothing more and closes:
   the next start is unclean and resyncs.
3. Otherwise it writes the saved-map area (3.4) to every healthy leg: the
   todo bitmap of each out or filling leg that has one, the unverified
   bitmap if a resync is unfinished, and the positions.
4. Then the orderly-stop superblock (6.3): ORDERLY_STOP, SAVED_MAPS and the
   saved-map record with this superblock's own key.
5. It closes the legs and unregisters the bdev.

A failure in step 3 or 4 fails that leg (excluded with the next
superblock), and steps 3 and 4 are repeated on the rest with the new key,
since every saved-map block must carry the key of the superblock that
announces it. If the failed leg is the last healthy one, it is not failed
(5.2 step 8): the stop ends there without the orderly-stop flag, and the
next start is unclean. At the next start the saved maps are used only
under the conditions in 3.4. While the mirror runs, no map is ever
written.

- Only legs in the durable member table get a saved map. A new leg still
  filling at the stop is not a member, and must be added again.
- A filling leg's remaining todo regions are saved as its missed map, so a
  later re-add copies them (a catch-up), even if the fill was a compare:
  correct, possibly more writes.
- Once stopped, the mirror writes nothing, as when frozen (11.3): a late
  deadline or probe cannot write a superblock over the orderly-stop
  superblock.
- When the application shuts down and tears a mirror down without a stop
  (the bdev's destruct), the mirror behaves as on `dnv_mirror_delete`: it
  writes nothing, and the next start is unclean. An orderly handover calls
  `dnv_mirror_stop` first. A teardown waits until the mirror's own work
  started by host IO (failure reports, equalize requests, parked pieces)
  has ended: the bdev layer calls destruct once every descriptor is closed,
  which says nothing about that work.

## 11. Lease and freeze

### 11.1 The lease

- Mirrors started with the same lease group (the pool) and the same term
  share one lease object. Its length is 10 s by default.
- Each healthy leg's time of last contact is the time at which the newest
  leg IO that succeeded was sent to it, not the time at which its success
  was processed: a success that waited (in a socket nobody read, behind a
  stalled thread) shows only that the leg answered something sent then.
  Contact only moves forward. The first superblock of a create or start
  gives every healthy leg its first contact. When a healthy leg has had no
  contact for a quarter of the lease, the owner reads its superblock slots
  as a probe, with the leg deadline.
- A leg that stops answering normally hits its deadline first, is reset and
  failed, and is excluded, so contact holds with the legs that remain. A
  healthy leg with no contact for a whole lease is failed too, when it can
  be excluded.
- The lease is lost when a mirror has a healthy leg with no contact for a
  whole lease that it cannot exclude: it is the last healthy leg, or no
  exclusion superblock can be written anywhere. A deposed primary whose
  healthy legs have all been fenced is exactly in that state.
- The lease is also lost when a superblock write has been in flight for a
  lease plus a deadline, or when writes have been held behind a superblock
  that is not yet durable (the decided generation above the durable one)
  for a whole lease (F18). A superblock IO normally ends within its
  deadline, because the leg's reset aborts it; one whose reset never ends
  would otherwise hold the writes for ever while every healthy leg still
  answers the probes.
- The owner thread's lease check runs every sixteenth of the lease (at
  least every 10 ms) and applies these rules; the lease's expiry (11.2)
  does not wait for it.
- When the lease is lost, the lease object's flag is set to 1, lost (11.2),
  and every mirror of the group freezes. The flag never clears; a new
  start, with a new term, makes a new lease object. A create or start in a
  lease group and term whose lease is already lost is refused, at every
  step of it, so that a mirror still starting cannot escape a freeze of its
  group.
- Times use the monotonic tick counter (`spdk-26.09/include/spdk/env.h:620`).
  A hypervisor that pauses a machine and gives the counter back as it stood
  when the machine resumes (a virtual machine's snapshot or move) stops the
  lease's time with it: an old primary paused past a takeover holds the
  rest of its lease once it runs again, and only the disk nodes' fence
  keeps it off the legs.

### 11.2 What the gate sees

The module offers two C calls to the gate, in its public header
(`mirror/module/include/dnv_mirror.h`):

```c
/* Returns a pointer to the lease flag of a lease group and term. The
 * pointer stays valid for the life of the process. The flag reads 0
 * while the lease is held and at least one mirror of the group and term
 * is running; 2 while it is held and none is; 1 once the lease is lost,
 * for ever. Only 0 may serve host IO, and only before the expiry. */
const volatile int *dnv_mirror_lease_flag(const char *group, uint64_t term);

/* Returns a pointer to the expiry of the same lease object, a tick of
 * spdk_get_ticks(); it only moves forward. */
const volatile uint64_t *dnv_mirror_lease_valid_until(const char *group, uint64_t term);
```

The lease object is created on first use, by either call or by the first
create or start of the group and term, with the flag at 2 and the expiry at
0, so the gate may ask before or after the mirrors start. Lease objects are
never freed.

| Flag | Name in the header | Meaning |
|---|---|---|
| 0 | `DNV_MIRROR_LEASE_SERVING` | held, and at least one mirror of the group and term is running |
| 1 | `DNV_MIRROR_LEASE_LOST` | lost (11.1); never cleared |
| 2 | `DNV_MIRROR_LEASE_NOT_SERVING` | held, and no mirror of the group and term is running |

- A mirror counts while its run state is running, the one state that takes
  host IO. The flag moves from 2 to 0 when a mirror of the group and term
  enters running, and from 0 to 2 when the last running one leaves running
  for any other state (stopping, stopped, frozen, deleting; a create or
  start that fails ends in deleting). So it reads 2 before an orderly stop
  writes its saved maps and its superblock (section 10). The mirrors of a
  group sit on several owner threads, so the running count and these moves
  change together under one lock; each move is a compare-and-swap from the
  value it expects, so neither starts from 1.
- Losing the lease is an exchange to 1, from 0 or from 2, without that
  lock: it comes before a move's compare-and-swap, which then fails, or
  after it, and the flag ends at 1 either way. A lost lease stays lost.
- Only 1 counts as lost inside the module. A group that is not serving
  takes creates and starts, and the lease check, which also runs while a
  mirror stops, does not freeze a stopping mirror whose group reads 2:
  read as lost, the last mirror of a group to stop would freeze itself and
  never write its orderly-stop superblock.
- A freeze by name (`dnv_mirror_freeze` with `name`) of the only running
  mirror of a group moves the flag to 2; a freeze by group sets it to 1.
- The flag lives in memory only: nothing of it is written to or read from
  a leg. Its third value changes no superblock rule, no start rule and
  nothing in the mirror's IO path.

**The expiry** (`valid_until`). The lease object also holds the time until
which its lease is valid: the send time of the newest successful leg IO
over the healthy legs (excluded ones do not count) of the group's running
mirrors, plus that mirror's lease. A mirror sets it from its legs' contact
(11.1) before it enters running, so that a gate that sees the flag at 0
sees the expiry too, and again at each of its lease checks while it runs.
It only moves forward: mirrors of a group on several owner threads move it
with a compare-and-swap that never stores an older time over a newer one.
A new object's expiry is 0. It lives in memory only, beside the flag.

It is safe for the takeover of `CONTRACTS.md` 5 item 6: every leg the new
primary fences has its last contact with the old primary before the DN
confirms the fence (a confirmation comes only once no controller of the
old host remains, and IO in flight ends before its queue pair goes), the
new primary counts its wait from its own receipt of every confirmation,
and the start rule keeps it off healthy legs that were not fenced (its
start needs every leg the newest superblock calls healthy, 7.2, and it
passes only legs confirmed at its term, `CONTRACTS.md` 5 item 3). So the old
primary's expiry lies at most one lease after a confirmation that the new
primary received before it starts waiting one lease and a margin (the
margin covers the two clocks' rates), whatever the old primary's process
does meanwhile: stalls, late completions and a late lease check move none
of it.

The gate reads the flag and the expiry on every host IO. At 1 it fails host
IO with the ANA Inaccessible path status
(`spdk-26.09/include/spdk/nvme_spec.h:1747-1750`). At 2 it fails with
that status every host IO bound for its base, and checks again, at its
replay, an IO it queues (a suspend, a hold); it passes no new IO to its
base (`CONTRACTS.md` 6). At 0 it compares the clock with the expiry when it
passes an IO to its base, and fails the IO with the same status once the
expiry has come. It checks again when an IO comes back from its base: a
success completes with success only while the flag reads 0 and the expiry
is ahead, else with ANA Inaccessible. So once no mirror of a pool runs on a
node, that pool's gates on that node are silent, whatever the node's agent
did; once the lease is lost, they stay silent for ever; and from the
expiry on, nothing completes with success at them, not even an IO that was
already below the gate (one that needs no leg IO, waiting in the store)
when the lease ended.

A new primary opens its gate one lease (plus a margin) after its own
receipt of the last fence confirmation (`CONTRACTS.md` 5), and by then the old primary's
expiry has passed, so its gates are silent, and it freezes at its next
lease check (F10). In a planned handover the agent may open at once
instead: when every leg of the pool is confirmed at the term in the
request it converges, and every mirror of the pool runs under the new term,
reports `clean_start` (section 13) and was not forced (decision row 139),
the instances that last ran those mirrors stopped them in order,
and with no mirror of the pool running on their node, that node's flag
reads 2. A clean start does not say which node or term last ran the
mirror; the agent never stops a mirror in order under a term it has not
served, so the instance that stopped it had served its term, by when every
older primary had stopped ([docs/DECISIONS.md](../../docs/DECISIONS.md)
row 151).

### 11.3 Freeze

A mirror freezes when its lease group loses the lease, or on
`dnv_mirror_freeze`. A frozen mirror:

- fails all new and parked IO at once;
- stops its copy, resync, scrub and probes;
- writes nothing at all from then on, not even a superblock; leg IO that is
  already in flight is let finish and its result ignored;
- can only be deleted (`dnv_mirror_delete`), which closes the legs and
  unregisters the bdev without writing.

The store above a frozen mirror must be dropped with an unload that writes
nothing (`CONTRACTS.md` 1); the mirror would fail those writes anyway.

## 12. Scrub

`dnv_mirror_scrub` with `start`, `stop` or `repair`.

- `start` walks the regions of the data bitmap (all regions if there is
  none) at the given rate. For each region, under a scrub barrier (writes
  park, reads go on), it reads every healthy leg and compares them.
- A read error fails that leg (9.1) and marks the region in its missed map,
  as for any read error.
- A mismatch is counted and its region is recorded (the first 1024, then
  only counted). Nothing is changed.
- An unverified region is not compared: its legs may differ until it is
  equalized. The scrub checks this under its barrier, after the drain.
- `repair` takes a list of regions and equalizes each from the resync
  source (or the lowest healthy slot), as in 8.1. The module has it, but no
  agent calls it: the product reports a scrub's mismatches and repairs none
  (decision row 157; [open_questions.md](../../open_questions.md) B29).

## 13. RPC interface

The module registers its calls with `SPDK_RPC_REGISTER`
(`spdk-26.09/include/spdk/rpc.h:118-121`) as runtime calls, and decodes
their parameters itself with `spdk_json_decode_object`
(`spdk-26.09/include/spdk/json.h:121-122`) (section 16 says why). Errors go
back through `spdk_jsonrpc_send_error_response`
(`spdk-26.09/include/spdk/jsonrpc.h:198-199`). Sizes are in bytes unless
named otherwise.

| Call | Parameters | Result |
|---|---|---|
| `dnv_mirror_create` | `name`, `legs` (1 to 3 bdev names), `region_size`, `term`, `lease_group`; optional `uuid`, `size`, `wipe`, `lease_ms`, `deadline_ms`, `rate_mib_s` | the mirror's status; -EEXIST naming the leg for a leg that holds a superblock without `wipe`; -EIO `zeroing the start of the data area failed on leg <bdev>` when a leg refuses the zeroing of 7.1 step 3, before any superblock write |
| `dnv_mirror_start` | `name`, `legs` (bdev names, all fenced), `term`, `lease_group`; optional `force`, `lease_ms`, `deadline_ms`, `rate_mib_s`, `uuid` (the array expected, 7.2 step 2), `min_term` (the floor, 7.2 step 3a), `dry_run` (below) | the mirror's status; if refused, an error that names the leg, or lists the missing leg UUIDs, and begins with `nothing written: ` when no leg was written (7.2); with `dry_run`, what the start would decide (below) |
| `dnv_mirror_stop` | `name` | orderly stop (section 10) |
| `dnv_mirror_freeze` | `name`, or `lease_group` and `term` for every mirror of a group | freeze (11.3) |
| `dnv_mirror_delete` | `name` | closes the legs and unregisters; writes nothing |
| `dnv_mirror_get` | optional `name` | status of one mirror or all (below) |
| `dnv_mirror_add_leg` | `name`, `bdev`; optional `wipe` | starts 9.4 |
| `dnv_mirror_readd_leg` | `name`, `bdev` | starts 9.3 |
| `dnv_mirror_replace_leg` | `name`, `old` (leg UUID or bdev name), `new` (bdev name), `deadline_s` (0: none); optional `wipe` | starts 9.6 |
| `dnv_mirror_remove_leg` | `name`, `leg` | 9.5 |
| `dnv_mirror_fail_leg` | `name`, `leg` | 9.1 |
| `dnv_mirror_set_data_regions` | `name`, `token`, `region_count`, `bitmap` (base64, bit i = region i); optional `offset`, `more` (below) | answers a request for the data bitmap (9.2), or narrows the resync (8.2) when `token` is 0 |
| `dnv_mirror_scrub` | `name`, `action` (`start`, `stop`, `repair`); optional `rate_mib_s`, `regions` | section 12 |
| `dnv_mirror_set_options` | `name`; optional `rate_mib_s`, `deadline_ms` | changes them |
| `dnv_mirror_read_superblock` | `bdev` | both superblock slots of any bdev, decoded (below) |

A data bitmap may be too large for one call. SPDK's JSON-RPC server reads
a request into a fixed 256 KiB buffer per connection
(`spdk-26.09/lib/jsonrpc/jsonrpc_internal.h:16`,
`spdk-26.09/lib/jsonrpc/jsonrpc_server_tcp.c:273`) and treats a request with
more than 8192 JSON values as a parse error
(`spdk-26.09/lib/jsonrpc/jsonrpc_internal.h:21`,
`spdk-26.09/lib/jsonrpc/jsonrpc_server.c:564`). A 4 TiB mirror with 1 MiB
regions has a 512 KiB bitmap, 683 KiB in base64. So
`dnv_mirror_set_data_regions` also takes the bitmap in pieces: `offset` is
the byte offset of a piece in the whole bitmap and `more` is true while
pieces follow; the mirror acts only once the whole bitmap is in. An answer
whose token is not the current one is refused, and the agent asks the
store again. A scrub's `regions` list must stay under the value limit too
(about 8000 regions per call).

A mirror that is still being created or started is not registered yet, so
`dnv_mirror_freeze` and `dnv_mirror_delete` cannot reach it by name;
freezing its lease group does, and a create or start otherwise ends by
itself within the leg deadlines. The reply to a forced start carries a
warning that writes may have been lost (7.4).

`dnv_mirror_start` refuses a `uuid` that is not a UUID with -32602, before
anything else, and the null UUID with -EINVAL. Its refusals answer: -EIO
for a leg that cannot be read or has no valid superblock, and for a leg
with an unread slot that the start would keep healthy; -EINVAL for a leg of
another array, two legs with one leg UUID, or an inconsistent geometry;
-ENOENT for a removed leg; -ESTALE for the term; -EEXIST for a fork;
-EAGAIN for missing healthy legs; -ENODEV for a forced start with no
healthy leg; -ERANGE for a newest superblock below `min_term`. A refusal
of the start rule (`dnv_start_decide`) that names a leg ends
`: leg <bdev>`, except a forced start's term refusal, which names the leg
and the term it holds. The other refusals that name a leg name it inside
their text, such as the layout checks (`leg <bdev> has no slot`,
`leg <bdev> is smaller than the mirror's layout`) and a leg that cannot be
opened and claimed.

With `dry_run: true` the answer is a result object (7.2, the dry run):
`dry_run` (true), `name`, `force`, `term`, `would_start`, `refusal` (null,
or `errno`, the negative errno the start would answer, `verdict`, the
start rule's verdict or null, `bdev`, the leg it names or null, and
`message`, the start's message without `nothing written: `), `array_uuid`
(S's, or null), `newest` (null, or the `bdev` that holds S, its `term` and
`generation`), `clean`, `legs` (in the order given: `bdev`, `read` (`ok`,
`slot_unread`, `unread`, `none`, `unsupported`, `fork` for both slots of
one key, or `open_failed`), `leg_uuid`, `term`, `generation`, and, when the
start would run, its `slot` in S and its `state`, `healthy` or `out`;
otherwise null), and `left_out`, the UUIDs of S's healthy slots that are
not given (a forced start makes them out). Only the RPC's own refusals of
its parameters (-32602) and a call the application cannot take (-ESHUTDOWN
while it shuts down, -ENOMEM when the RPC layer cannot allocate the
request's context) answer an error; the call's other checks (the null
UUID, a leg that names the mirror, a name in use) and an allocation
failure inside the dry run (errno -ENOMEM; a leg whose read cannot begin
reads `open_failed`) are the result's refusal.

The status (`dnv_mirror_get`) holds, per mirror:

- `name`, `uuid`, `state` (`running`, `stopping`, `frozen`), `term`,
  `instance`, `generation`, `durable_generation`, `region_size`,
  `region_count`, `block_size`, `size`;
- `forced`, true for an instance started with `force` (7.4), and right
  after it `clean_start`: the decision of 7.2 step 5, kept for the life of
  the instance; true only for an instance whose `dnv_mirror_start` decided
  clean, false after a create, an unclean start and a forced start. Every
  start writes a superblock without ORDERLY_STOP to every healthy leg, or
  fails, so `clean_start` shows that the instance that last ran the mirror
  stopped it in order and that nothing started it since; it does not say
  which node or term that instance had (11.2). The replies of
  `dnv_mirror_create` and `dnv_mirror_start` carry both too;
- `legs`: per slot, `slot`, `uuid`, `bdev`, `state` (`healthy`, `failing`,
  `out`, `filling`, `removed`, `empty`), `failure` (`reason`, `nvme_sct`,
  `nvme_sc`, `time`), `missed_regions` (or `unknown`), `fill` (`mode`,
  `done`, `total`);
- `resync`: `active`, `source_slot`, `unverified`, `total`;
- `data_bitmap`: `wanted` and its `token` (9.2), or `given`;
- `scrub`: `active`, `done`, `total`, `mismatches`, the recorded regions;
- `fill_stop`: null, or the last fill of the instance that stopped because
  no healthy leg could be read in a region (9.3): `target` (the bdev of the
  leg being filled), `source_slot` (the healthy leg whose read failed, -1
  for none), `region`, `time` (milliseconds since the Unix epoch) and
  `count` (such stops of the instance); never cleared while the instance
  runs;
- `lease`: `group`, `term`, `held` (the flag of 11.2 is not 1), `serving`
  (the flag is 0), both from one read of the flag so that the pair never
  shows a value the flag did not have, `valid_for_ms` (the milliseconds
  until the expiry of 11.2, negative once it has passed, null while no
  mirror of the group and term has run), and each healthy leg's
  milliseconds since last contact (since the newest successful leg IO was
  sent, 11.1);
- `no_orderly`, and counters (IO, errors, resets, copies).

`dnv_mirror_read_superblock` reads the two superblock slots (3.1) of any
bdev, a mirror's leg or not, and writes nothing. It opens the bdev
read-only and claims nothing, so it also reads a leg that a running mirror
holds (`spdk-26.09/lib/bdev/bdev.c:8949`); it reads slot A, then slot B,
a read of its own each, through an IO channel of the app thread (for a leg
reached over NVMe-oF, an IO queue pair of the app thread while the reads
run) and closes the bdev when the reads end. The answer is `{"bdev",
"slots"}` with both slots, A then B, each with its `slot` (0 or 1), `valid`
and `unread`:

- a slot that is valid in the sense of 3.2 carries its decoded fields:
  `major`, `minor`, `array_uuid`, `leg_uuid`, the leg's own slot in its
  member table and its state there (`own_slot`, `own_state`; null when the
  table does not name the leg), `term`, `instance`, `generation`, `flags`
  and its three bits (`orderly_stop`, `saved_maps`, `forced`), the geometry
  (`block_size`, `region_blocks`, `data_offset_blocks`, `data_blocks`,
  `map_area_bytes`), `resync_source` (null for none), `members` (per slot:
  `slot`, `uuid`, null for the null UUID, and `state`: `empty`, `healthy`,
  `out`, `removed`, or `unknown` for another value), the forced-start record
  `forced_start` (`term`, `generation`, `left_out_mask`; all 0 when no
  forced start is in the lineage) and the saved-map record `saved`
  (`term`, `instance`, `generation`, `maps_present`);
- any other slot carries `reason` (`no magic`, `bad magic`, `bad CRC
  (stored ..., computed ...)`, `major version <n> > 1`, `major version 0`)
  and `unsupported`, true when only the major version is too large. Such a
  slot may hold the leg's newest superblock, so the leg then has no
  superblock this version can read, as at a start (3.2);
- a slot whose read failed is `{"slot", "valid": false, "reason": "read
  error", "unsupported": false, "unread": true}`; its bytes are not looked
  at. Every other slot carries `"unread": false`. An unread slot may hold
  the leg's newest superblock too (3.2): the other slot is what the leg
  shows, not what it holds.

The caller picks the leg's superblock from the answer as 3.2 does: the
valid slot with the larger key, none when a slot is `unsupported`, when
neither slot is valid, or when both have the same key; an unread slot
counts as one with no valid superblock. Errors: -ENODEV for an unknown
bdev, -EINVAL for a bdev whose block size does not divide 4 KiB or that
holds less than 8 KiB, -EIO when both reads fail, and -ETIMEDOUT for a
read that has not ended after the built-in leg deadline (3 s, 5.7). Such a
read is never reset, since the bdev may be a running mirror's leg; the bdev
closes when it ends. The CN agent reads with this call the superblock of a
leg that another lineage wrote, before it wipes the leg (`CONTRACTS.md` 5,
item 8); the superblocks of a group's attached legs, to decide between a
start and a create (`CONTRACTS.md` 5, item 4; decision row 152); and the
superblock of a joining leg, before it adds or replaces it with `wipe`.

## 14. Concurrency rules

The mirror runs on many SPDK threads at once. These rules are what keep it
right; the implementation should keep them as written.

1. **Writers count before they look.** A write adds itself to its bucket's
   write count (a read to its read count) with a sequentially consistent
   atomic, and only then reads the bucket's barrier word. The owner sets the
   barrier word with a sequentially consistent atomic, and only then reads
   the counts it waits for (the write count for a copy or scrub barrier,
   both for an equalize). So either the owner sees the IO and waits for it,
   or the IO sees the barrier and parks.
2. **Leg-set changes and the epoch.** A write reads the epoch, adds itself
   to that epoch's counter, reads the epoch again (and starts over if it
   changed), and only then reads the leg-set word. The owner stores the new
   leg-set word, then the next epoch, then waits until the old epoch's
   counter is zero. After that wait, every write that saw the old leg set
   has ended (9.2).
3. **Bitmap before mask.** The owner publishes a leg's todo bitmap (release)
   before it publishes a leg-set word that marks the leg out (release), and
   writes read the leg-set word with acquire. A write that sees the leg out
   always finds its bitmap.
4. **Durable before release.** The owner stores the durable generation
   (release) before it visits the channels to release parked writes, and
   the channels read it with acquire.
5. **Only the owner clears.** Channel threads only set bits (atomic OR) in
   todo bitmaps and in the failed-write bitmap. Only the owner clears them,
   and only under the barrier of that region, so a bit set by a failing
   write is never lost. Narrowing by the data bitmap clears bits in bulk,
   and only in the unverified bitmap, which no channel thread sets.
6. **Superblocks are serial.** One superblock write at a time per mirror,
   on its owner thread. The one overlap allowed is a removed leg's own copy
   (9.5), which may still be in flight while the next superblock goes to
   the remaining legs: the two never share a leg.
7. **Contact times and the expiry only move forward.** A leg's contact is
   the tick at which a successful leg IO was sent, and the lease's expiry
   (11.2) a contact plus a lease; each is moved with a compare-and-swap
   that never stores a smaller tick over a larger one, since IO of one leg
   completes on several threads and out of order, and mirrors of a group
   run on several owner threads. Neither may run ahead of a send that
   really succeeded: the gate's check of the expiry relies on it.
8. **A partly failed write keeps its counts.** A write that failed on a
   healthy leg keeps its bucket and epoch counts until the owner has taken
   the failed legs out of the leg-set word (5.2 step 7), so no equalize or
   copy of its region can start while a leg that missed it still counts as
   healthy.
9. **An equalize works on a durable set.** It starts, and clears its bits,
   only while the durable generation is at least the decided generation in
   the leg-set word and, during a resync, its source is the one a restart
   would use (8.1).
10. **Parked IO holds no counts.** A write parked on a barrier gives back
    its bucket and epoch counts, and a read parked on a barrier or on an
    unverified region gives back its read count (5.2 step 2, 5.3 step 2);
    each starts again from the top when it is retried. Otherwise a parked
    read would hold up the very equalize it waits for, and a parked write
    an epoch drain.
11. **One barrier per bucket, and no waiting while holding.** Only one
    barrier is up on a bucket at a time; an owner loop that finds one taken
    tries again later. No loop waits for a barrier while it holds another,
    except promotion, which takes every bucket in turn (9.3); since the
    others never wait while holding, there is no deadlock. A fill that
    meets an unverified region turns its own copy barrier into an equalize
    barrier (9.3 step 2).

## 15. Sizes and threads

- Per mirror: one bitmap of N/8 bytes for each out or filling leg, plus the
  unverified, failed-write and data bitmaps; 1024 buckets of three 32-bit
  atomics (two counts and the barrier word); a superblock buffer per leg.
- Per channel: the leg channels, two parked lists, per-leg counters, two
  pollers.
- Module: the owner threads (2 by default). Buffers for copies and compares
  come from `spdk_malloc` (`spdk-26.09/include/spdk/env.h:104`): the region
  being worked on, in 128 KiB pieces, per running loop.

## 16. Build and packaging

- An out-of-tree static library linked into dnv's SPDK application. The
  module registers itself from a constructor through
  `SPDK_BDEV_MODULE_REGISTER` (`spdk-26.09/include/spdk/bdev_module.h:1974`),
  so the link must keep that object, as SPDK's own guide says
  (`spdk-26.09/doc/pkgconfig.md:23-26`); SPDK's external example links its
  static module with `--whole-archive`
  (`spdk-26.09/test/external_code/hello_world/Makefile:41`).
- It uses only the installed headers under `include/spdk`
  (`spdk-26.09/include/Makefile:9-10`). SPDK's own RPC code includes a
  generated header, `spdk_internal/rpc_autogen.h`, built from the schema
  (`spdk-26.09/include/Makefile:30`) and not installed; SPDK's external
  example includes it too
  (`spdk-26.09/test/external_code/passthru/vbdev_passthru_rpc.c:12`). This
  module writes its own decoders instead (section 13).
- dnv's fork of SPDK's blobstore and lvol code (`blobstore/`) carries
  the blobstore changes (`CONTRACTS.md` 1); the mirror itself needs no
  change to SPDK.

## 17. To measure before trusting the numbers

Each of these needs a measurement on real hardware:

- the compare rate after a crash, for one mirror and for a whole pool at
  once, and how much a read of an unverified region costs;
- how long a takeover takes, including the store's load scan while regions
  are equalized;
- the time from a silent DN to its legs being excluded (deadline, reset,
  superblock), against the lease;
- the pause of a promotion (9.3), and the cost of the barrier counts on the
  write path;
- the copy rate of a replace through the primary.

The mirror harness's `test_speed.py` measures them on a test VM (4 vCPUs,
RAM-backed legs, NVMe-oF over TCP on loopback), which shows the module's
own costs, not a network's or a drive's; the figures, with their
conditions, are in [docs/MEASURED_VALUES.md](../../docs/MEASURED_VALUES.md)
section 5. A takeover with an lvol store on one mirror is measured by the
harness's full-stack stand-in (`IMPLEMENTATION.md` 3), and on the whole
stack in `docs/MEASURED_VALUES.md` section 2. What no setup measures is in
[open_questions.md](../../open_questions.md) C2.
