# Opinion 2: the custom mirror and the suspend module (given 2026-12-04)

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../README.md).

This is the answer that was given to the author's follow-up (`context/author_messages.md`,
message 2), copied word for word. It rests on round 3 of the investigation
(`evidence/round3_custom_modules/`). The fuller, corrected design notes behind it are in
`topics/08_custom_mirror_gate_and_layering.md`.

---

## Opinion

**Yes to both modules, with two corrections, and one decision to settle before either.** A custom out-of-tree mirror is the right call. The suspend/resume pass-through is a good idea, but not as a bare "suspend, then do things, then resume". A small SPDK branch is still needed if an lvol store sits on the mirror.

How this was checked: four readers went through SPDK 26.09 and the kernel's md and dm sources, then three skeptics attacked my own draft design. Nothing was built or run.

### The custom mirror
- **It can live out of tree.** Everything a mirror needs is in SPDK's public headers. You link it into your own application and write the RPC decoders by hand, since the 26.09 example uses a generated internal header. The cost is a rebuild and a few small edits per SPDK release.
- **"dm raid1" and "the lockless way" are two different things.** The lockless bitmap belongs to md raid1, arrived in Linux 6.18, is still marked experimental, and got a fix for stale mirror data in August 2026. Your shape (fixed leg set, failed writes held, reconfigured from outside under suspend) is the old device-mapper mirror target.
- **What to take.**
  - From the lockless bitmap: one state byte per region with an "unwritten" state, the region marked dirty on every in-sync leg before the data write, and no cleaning while a leg is out.
  - From the dm mirror: one owner thread for state changes, and reads from one fixed leg while a region is not in sync.
- **What not to take.** md decides membership from the freshest superblock it can reach, which is unsafe when another node assembles after a failover. Those kernel files are GPL-2.0 and dnv is MIT, so write from design notes with a new on-disk format.
- **A stuck leg write can only be ended by a controller reset**, which fails every leg on that DN. So the mirror needs a persistent dirty-region log from the first version, and one `bdev_nvme` controller per CN–DN pair.

The hard part is the protocol, not the data path. A skeptic broke my draft protocol with twelve schedules (lost acknowledged writes, legs that differ unseen, stale reads). With these rules added, the skeptic's small model found no loss; it covers the label rules only:
1. Acknowledge a write only when every in-sync leg took it. Record a failed leg on the remaining legs before the acknowledgement.
2. Never acknowledge on one leg without a grant recorded in etcd first.
3. Complete a write only after every leg IO issued for it has ended.
4. Use a leg again only after its DN shows the old connection gone (a fixed Host ID plus `dup_host_policy`). Otherwise a late write lands after the catch-up.
5. Make label keys unique (term, instance, generation), and never write a label that names fewer than two in-sync legs.
6. In the region map, the writer raises its count before it reads the state; the cleaner marks, visits every thread, then clears. The kernel's lockless bitmap had this order wrong at 7.0.
7. After an unclean stop, make a region equal on all legs before any read of it completes.
8. The DN stores the admitted term on disk before it confirms a fence.

### The suspend module
SPDK's own raid already quiesces, drops its base on every thread, and opens another base, so the mechanism exists. Two corrections:
- **Every hold needs a deadline and an action at the deadline.** `spdk_bdev_quiesce()` has no timeout and no cancel, and the IO it parks cannot be failed. If the agent dies between suspend and resume, IO waits forever.
- **Under an lvol store a hold can only wait.** The blobstore has no timeout and any error from below leaves the store untrustworthy. So do not replace the mirror there with separate suspend, destroy, create and resume calls. Let the mirror reconfigure itself in one RPC: quiesce its own bdev, write the label, swap the leg table, resume, and roll back on failure.

Offline replacement removes the online membership code, but the copy to a new leg must still run online, because hosts time out after 30 s.

The module is most useful on top of each volume: as the snapshot barrier across slices, to hold writes while a store is full, and to turn failures from below into a path status.

### Clone features
Keep them out of the mirror. A block copy made under the lvol store carries the source store's name and UUIDs.
- **Leg migration** is a mirror rebuild onto the new leg: copy first, switch after.
- **Clone and transfer** fit a separate small module above the lvols, with dm-clone's behaviour and two fixes: a discard waits for a copy in flight, and a region's bit is durable before the write that depends on it is acknowledged.

### The branch
"No custom branch" is not reachable with an lvol store on the mirror. The unavoidable patches are a few hundred lines by the readers' estimate, all in `lib/blob` and the lvol module:
- zero a new cluster before its mapping is used;
- do not acknowledge a write into a new cluster before its mapping is durable (open upstream review 29556);
- a distinct no-space status;
- a growth reserve independent of the metadata ratio;
- a close that tolerates a failing base, or a deposed CN cannot release a slice without a process restart.

Nothing is needed in the NVMe-oF target, the bdev layer or `bdev_nvme`.

### The decision: where thin provisioning lives
| | Thin above the mirror (your plan) | Thin under the mirror (Mayastor, Longhorn) |
|---|---|---|
| Failover | Unclean load of every slice's store, all on one thread | Nothing to load on the CN |
| A blobstore fault | Costs the volume on all legs | Costs one replica; the mirror heals it |
| Below two legs | Can only hold | Can answer a path status and continue in place |
| Your suspend idea | Unsafe under the store | Fits directly |
| Snapshots | One step, three copies for free | One per replica; a rebuilt leg must reproduce them |
| Space | Reserved per pool | Per disk, over-committed |
| SPDK patches | Five, on the CN allocation path | Two, on the DN |

I lean to thin under the mirror, unless snapshots with three copies are needed in the first release. In that case keep your layering and accept the patch list and the "hold only" rule. The two modules are the same either way.

### Smaller points
- **Slices.** With one CN serving the volume, several slices buy allocation concurrency and spread over DNs. They cost N times the mirrors, stores and fences, and a snapshot in N steps that can tear at a crash.
- **Drives.** "No cache" is not enough: the stack also needs 4 KiB atomic writes and a native Write Zeroes.
- **Base release.** 26.09 is not an LTS, and the fence calls arrived in 26.05. Pin 27.01 when it is out.

### Order of work
1. Write the mirror's rules as a state machine and check them with a model before any code.
2. Build the top gate and the stripe, then the mirror with its region log.
3. Test first:
   - kill the CN under writes and compare the legs;
   - tear down a deposed CN under faults without a process restart;
   - time a whole-node takeover.

The readers' notes are in `<scratch>/digest2` (session scratch, not kept) and the skeptic's model is `<scratch>/review2/mirror-protocol-breaker/model.py` (session scratch, not kept); both are temporary. I can save them somewhere durable, or write the mirror rules up as a spec.

---

Note added when this folder was made: the temporary notes named in the last paragraph are now in
this folder: the reports under `evidence/round3_custom_modules/`, the model under
`raw/mirror_label_model/`.
