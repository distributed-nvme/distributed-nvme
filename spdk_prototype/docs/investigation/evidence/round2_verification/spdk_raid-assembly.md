# Re-check: SPDK raid assembly, rebuild and member claims

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 2: adversarial re-check of round 1 claims against SPDK 26.09 source |
| Produced | 2026-12-04, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-verify-wf_0ad4a0ba-950.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

Verdict words: `confirmed` = the code establishes the claim as worded; `partly_correct` = true in part, the correction says what is wrong or missing; `refuted` = the code shows otherwise; `cannot_tell` = could not be established either way. A second, independent reader produced each verdict by reading the code again and trying to refute the claim.

## Verdicts

### R2.1: partly_correct (confidence medium)

**Claim as tested.** A raid1 with a superblock goes online only when the number of discovered members equals the number of members the newest superblock marks CONFIGURED. If one such member never appears, the array stays in "configuring" with no timeout, and stock SPDK offers no way to start it degraded: there is no force-start RPC, and bdev_raid_create over members that carry a superblock is refused. Try hard to find a stock way around it (for example bdev_raid_remove_base_bdev on an array that is still configuring, bdev_raid_delete with or without clear_sb followed by a create, bdev_raid_add_base_bdev, examine options). Pointers: module/bdev/raid/bdev_raid.c:3355-3372, 3700-3715, 3595-3605, 3400-3410, 3850-3860; module/bdev/raid/bdev_raid_rpc.c; test/bdev/bdev_raid.sh:500-620.

**Correction or qualification.** The mechanics are confirmed: online needs as many configured members as the newest superblock seen marks CONFIGURED; nothing times out; there is no force-start RPC; removing a member while 'configuring' does not lower the count; bdev_raid_create over a valid superblock is refused (-EEXIST, or -EINVAL with the same uuid). But 'no way' is too strong. Two stock workarounds follow from the code (read, not run), both unsafe if anything reads the array meanwhile: (1) create a stand-in bdev with the missing member's UUID and bdev_raid_add_base_bdev it; the array goes online counting it as in sync; then remove it and add a real member, which rebuilds. (2) bdev_raid_delete --clear-sb, then bdev_raid_create -s over the survivors: a new array.

**Evidence.**

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3709-3711

  ~~~
  if (sb_base_bdev->state == RAID_SB_BASE_BDEV_CONFIGURED) {
  	spdk_uuid_copy(&base_info->uuid, &sb_base_bdev->uuid);
  	raid_bdev->num_base_bdevs_operational++;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3365-3366

  ~~~
  if (raid_bdev->num_base_bdevs_discovered == raid_bdev->num_base_bdevs_operational) {
  	rc = raid_bdev_configure(raid_bdev, raid_bdev_configure_cb, base_info);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2321-2322

  ~~~
   * Removing a base bdev at this stage does not change the number of operational
   * base bdevs, only the number of discovered base bdevs.
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3407-3408

  ~~~
  SPDK_ERRLOG("Superblock of a different raid bdev found on bdev %s\n", base_info->name);
  status = -EEXIST;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3852-3854

  ~~~
  if (raid_bdev->sb == NULL) {
  	SPDK_WARNLOG("raid superblock is null\n");
  	rc = -EINVAL;
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 521-523

  ~~~
  # Try to create new RAID bdev from malloc bdevs
  # Should fail due to superblock still present on base bdevs
  NOT $rpc_py bdev_raid_create $strip_size_create_arg -r $raid_level -b "'${base_bdevs_malloc[*]}'" -n $raid_bdev_name
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid_rpc.c` lines 67, 145, 222

  ~~~
  SPDK_RPC_REGISTER("bdev_raid_get_bdevs", rpc_bdev_raid_get_bdevs, SPDK_RPC_RUNTIME)
  SPDK_RPC_REGISTER("bdev_raid_create", rpc_bdev_raid_create, SPDK_RPC_RUNTIME)
  SPDK_RPC_REGISTER("bdev_raid_delete", rpc_bdev_raid_delete, SPDK_RPC_RUNTIME)
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid_rpc.c` lines 288, 346, 377

  ~~~
  SPDK_RPC_REGISTER("bdev_raid_add_base_bdev", rpc_bdev_raid_add_base_bdev, SPDK_RPC_RUNTIME)
  SPDK_RPC_REGISTER("bdev_raid_remove_base_bdev", rpc_bdev_raid_remove_base_bdev, SPDK_RPC_RUNTIME)
  SPDK_RPC_REGISTER("bdev_raid_set_options", rpc_bdev_raid_set_options,
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3636-3638

  ~~~
  if (iter->name == NULL &&
      spdk_uuid_compare(&bdev->uuid, &iter->uuid) == 0) {
  	base_info = iter;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3352-3354

  ~~~
  base_info->is_configured = true;
  
  raid_bdev->num_base_bdevs_discovered++;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3729-3730

  ~~~
  if (raid_bdev->state != SPDK_BDEV_RAID_STATE_CONFIGURING || raid_bdev->sb != NULL) {
  	continue;
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 384-386

  ~~~
  $rpc_py bdev_malloc_create 32 $base_blocklen $base_malloc_params -b NewBaseBdev -u "$($rpc_py bdev_raid_get_bdevs all | jq -r '.[0].base_bdevs_list[0].uuid')"
  waitforbdev NewBaseBdev
  verify_raid_bdev_state $raid_bdev_name "online" $raid_level $strip_size $num_base_bdevs
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid_rpc.c` lines 215

  ~~~
  raid_bdev_delete(raid_bdev, ctx->clear_sb, bdev_raid_delete_done, ctx);
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 1179-1180, 1195

  ~~~
  # Delete RAID bdev with clear_sb=true (should clear superblock)
  $rpc_py bdev_raid_delete $raid_bdev_name --clear-sb
  $rpc_py bdev_raid_create $create_arg -r $raid_level -b "'${base_bdevs[*]}'" -n $raid_bdev_name -s
  ~~~


### R2.2: partly_correct (confidence high)

**Claim as tested.** A raid1 rebuild always copies the whole array from block 0 to the end; it has no awareness of unallocated regions; its progress is kept in memory only; after a restart of the process the rebuild target is not a member, nothing resumes by itself, and a new add starts from zero. Pointers: bdev_raid.c:3040-3070, 2715-2730, 1055-1070; test/bdev/bdev_raid.sh:740-760.

**Correction or qualification.** Confirmed: the rebuild runs from block 0 to the end, reads and rewrites every block, keeps its offset only in memory, and the superblock marks the target CONFIGURED only when it finishes, so after a restart the array assembles degraded. Two points are missing. (1) If the target is a former member, whose UUID the superblock still lists as MISSING or FAILED, and its bdev registers after the array is online (auto-examine on), examine re-adds it and starts a new full rebuild with no RPC. A new replacement bdev is never picked up. (2) A new add can be refused: a new target that received a superblock copy during the interrupted rebuild (another member was removed meanwhile) is rejected with -EINVAL until that superblock is wiped.

**Evidence.**

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3245

  ~~~
  process = calloc(1, sizeof(*process));
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3057-3059

  ~~~
  if (process->window_offset == raid_bdev->bdev.blockcnt) {
  	SPDK_DEBUGLOG(bdev_raid, "process completed on %s\n", raid_bdev->bdev.name);
  	raid_bdev_process_finish(process, 0);
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 571-573

  ~~~
  raid_bdev_io_init(raid_io, raid_ch, SPDK_BDEV_IO_TYPE_READ,
  		  process_req->offset_blocks, process_req->num_blocks,
  		  &process_req->iov, 1, process_req->md_buf, NULL, NULL);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2840-2841

  ~~~
  process->window_range_locked = false;
  process->window_offset += process->window_size;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2723-2725

  ~~~
  if (raid_bdev->superblock_enabled) {
  	spdk_thread_send_msg(spdk_thread_get_app_thread(),
  			     raid_bdev_process_finish_write_sb,
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 748-752

  ~~~
  # Check if rebuild is not started
  verify_raid_bdev_process $raid_bdev_name "none" "none"
  # Again, start the rebuild
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3931-3932

  ~~~
  spdk_uuid_copy(&base_info->uuid, &sb_base_bdev->uuid);
  SPDK_NOTICELOG("Re-adding bdev %s to raid bdev %s.\n", bdev->name, raid_bdev->bdev.name);
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 826-831

  ~~~
  # Same as above but re-add through examine
  $rpc_py bdev_passthru_create -b "spare_delay" -p "spare"
  verify_raid_bdev_process $raid_bdev_name "rebuild" "spare"
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid_sb.c` lines 365

  ~~~
  if (!base_info->is_configured || base_info->remove_scheduled) {
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3892-3894

  ~~~
  if (i == sb->base_bdevs_size) {
  	SPDK_DEBUGLOG(bdev_raid, "raid superblock does not contain this bdev's uuid\n");
  	rc = -EINVAL;
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 838, 844

  ~~~
  # Re-adding a base bdev that was replaced (no longer is a member of the array) should not be allowed
  NOT $rpc_py bdev_raid_add_base_bdev $raid_bdev_name ${base_bdevs[0]}
  ~~~


### R2.3: confirmed (confidence high)

**Claim as tested.** The number of member slots of a raid bdev is fixed at creation; raid1 needs at least two members at creation; bdev_raid_add_base_bdev only fills an empty slot; there is no replace operation and no hot spare (the SPARE state is defined but unused); only one rebuild can run per array. Pointers: module/bdev/raid/raid1.c:615-625; bdev_raid.c:1550-1560, 3650-3660; module/bdev/raid/bdev_raid.h:445-456.

**Correction or qualification.** The one-rebuild limit is enforced only in bdev_raid_add_base_bdev (-EPERM). The examine path that re-adds a returning member has no such check, only an assert under a TODO; see other findings. 'Two members' means two slots: the named bdevs need not exist yet. No raid grow RPC exists in this tree.

**Evidence.**

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 1598-1600

  ~~~
  raid_bdev->num_base_bdevs = num_base_bdevs;
  raid_bdev->base_bdev_info = calloc(raid_bdev->num_base_bdevs,
  				   sizeof(struct raid_base_bdev_info));
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 621-622

  ~~~
  .base_bdevs_min = 2,
  .base_bdevs_constraint = {CONSTRAINT_MIN_BASE_BDEVS_OPERATIONAL, 1},
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 1556-1557

  ~~~
  if (num_base_bdevs < module->base_bdevs_min) {
  	SPDK_ERRLOG("At least %u base devices required for %s\n",
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3655-3658

  ~~~
  if (base_info == NULL) {
  	SPDK_ERRLOG("no empty slot found in raid bdev '%s' for new base bdev '%s'\n",
  		    raid_bdev->bdev.name, name);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.h` lines 453

  ~~~
  RAID_SB_BASE_BDEV_SPARE		= 3,
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3626-3629

  ~~~
  if (raid_bdev->process != NULL) {
  	SPDK_ERRLOG("raid bdev '%s' is in process\n",
  	return -EPERM;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3343-3344

  ~~~
  /* TODO: defer if rebuild in progress on another base bdev */
  assert(raid_bdev->process == NULL);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.h` lines 16-20

  ~~~
  enum raid_process_type {
  	RAID_PROCESS_NONE,
  	RAID_PROCESS_REBUILD,
  ~~~


### R2.4: confirmed (confidence high)

**Claim as tested.** Nothing in the raid superblock records an owner. With bdev auto-examine on (the default), any SPDK process that sees all the members assembles the array without being asked and rewrites the superblock with seq_number+1; two processes doing so are not detected. Pointers: bdev_raid.c:3855-3880, 1990-2000; lib/bdev/bdev.c:40-50 and 720-730; module/bdev/raid/bdev_raid_sb.c:425-435.

**Correction or qualification.** 'All the members' means those the newest superblock seen marks CONFIGURED, so a degraded array is assembled too. The claim that protects a member bdev is local to one process. The only trace of a second assembler is a warning (-EBUSY) if a running array later examines a member that carries a higher seq_number. With auto-examine off, nothing is assembled until bdev_examine is called on a member; the other members are then pulled in by UUID.

**Evidence.**

- `spdk-26.09/module/bdev/raid/bdev_raid.h` lines 489-492

  ~~~
  /* unique id of the raid bdev */
  struct spdk_uuid	uuid;
  /* name of the raid bdev */
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.h` lines 503-504

  ~~~
  /* sequence number, incremented on every superblock update */
  uint64_t		seq_number;
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 45

  ~~~
  #define SPDK_BDEV_AUTO_EXAMINE			true
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 724-725

  ~~~
  if (g_bdev_opts.bdev_auto_examine) {
  	return true;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 1497

  ~~~
  .examine_disk = raid_bdev_examine,
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 1998

  ~~~
  raid_bdev_write_superblock(raid_bdev, raid_bdev_configure_write_sb_cb, NULL);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid_sb.c` lines 432

  ~~~
  sb->seq_number++;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3863-3866

  ~~~
  if (raid_bdev->state != SPDK_BDEV_RAID_STATE_CONFIGURING) {
  	SPDK_WARNLOG("Newer version of raid bdev %s superblock found on bdev %s but raid bdev is not in configuring state.\n",
  	rc = -EBUSY;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3494

  ~~~
  rc = spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if);
  ~~~


### R2.5: confirmed (confidence high)

**Claim as tested.** A raid0 does not tolerate the removal of a member bdev: when a member bdev is unregistered (hot-remove), the raid0 is deconfigured and its bdev unregistered, an NVMe-oF namespace on top of it is removed, and the raid0 does not come back by itself when the member reappears (without a superblock, examine only completes arrays in "configuring"). raid0 does not drop a member on IO errors alone. Pointers: bdev_raid.c:2020-2035, 2325-2340, 3725-3735; module/bdev/raid/raid0.c:430-440; lib/nvmf/subsystem.c:2370-2380.

**Correction or qualification.** The raid0 is not freed. It stays listed as 'offline', keeps its name and its claims on the remaining members, and must be removed with bdev_raid_delete before it can be created again; the namespace must then be added to the subsystem again. With a superblock it does not return either: the removed slot's UUID is cleared, so the returning member is rejected as 'not a member' (read from code).

**Evidence.**

- `spdk-26.09/module/bdev/raid/raid0.c` lines 437-439

  ~~~
  static struct raid_bdev_module g_raid0_module = {
  	.level = SPDK_BDEV_RAID_LEVEL_RAID0,
  	.base_bdevs_min = 1,
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 1570, 1576

  ~~~
  case CONSTRAINT_UNSET:
  	min_operational = num_base_bdevs;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2334-2337

  ~~~
  } else if (raid_bdev->min_base_bdevs_operational == raid_bdev->num_base_bdevs) {
  	/* This raid bdev does not tolerate removing a base bdev. */
  	raid_bdev_deconfigure(raid_bdev, cb_fn, cb_ctx);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2028-2031

  ~~~
  raid_bdev->state = SPDK_BDEV_RAID_STATE_OFFLINE;
  spdk_bdev_unregister(&raid_bdev->bdev, cb_fn, cb_arg);
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 2375-2376

  ~~~
  case SPDK_BDEV_EVENT_REMOVE:
  	nvmf_ns_hot_remove(event_ctx);
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 2313

  ~~~
  rc = spdk_nvmf_subsystem_remove_ns(subsystem, nsid);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3729-3730

  ~~~
  if (raid_bdev->state != SPDK_BDEV_RAID_STATE_CONFIGURING || raid_bdev->sb != NULL) {
  	continue;
  ~~~

- `spdk-26.09/module/bdev/raid/raid0.c` lines 49-50

  ~~~
  } else {
  	raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 327-332

  ~~~
  if ! has_redundancy $raid_level; then
  	expected_state="offline"
  verify_raid_bdev_state $raid_bdev_name $expected_state $raid_level $strip_size $((num_base_bdevs - 1))
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 898-903

  ~~~
  if [[ $raid_level = "raid1" && $error_io_type = "write" ]]; then
  	expected_num_base_bdevs=$((num_base_bdevs - 1))
  verify_raid_bdev_state $raid_bdev_name online $raid_level $strip_size $expected_num_base_bdevs
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 500-501

  ~~~
  if (g_shutdown_started || base_info->remove_scheduled == true) {
  	raid_bdev_free_base_bdev_resource(base_info);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 438-439

  ~~~
  if (raid_bdev->state != SPDK_BDEV_RAID_STATE_CONFIGURING) {
  	spdk_uuid_set_null(&base_info->uuid);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3949-3951

  ~~~
  if (base_info == NULL) {
  	SPDK_ERRLOG("Bdev %s is not a member of raid bdev %s\n",
  		    bdev->name, raid_bdev->bdev.name);
  ~~~


## Other findings of this reader

- bdev_raid_add_base_bdev on a superblock array that is still 'configuring' counts the added bdev as an in-sync member: no rebuild, and the array goes online once the count is reached (module/bdev/raid/bdev_raid.c:3632-3653, 3352-3366). This is the workaround for R2.1, and a trap: if the superblock has an empty slot, any blank bdev is taken and then serves reads. Read from code, not run; no upstream test covers it.
- With auto-examine on, a former member (superblock state MISSING or FAILED) that registers again while the array is online is re-added and fully rebuilt with no RPC (bdev_raid.c:3924-3932; test/bdev/bdev_raid.sh:826-831). This path does not check for a running rebuild or an occupied slot; only asserts do (bdev_raid.c:3927-3930, 3343-3345), and release builds drop asserts (mk/spdk.common.mk:309). A second member returning during a rebuild, or a replaced member returning while its replacement rebuilds, aborts a debug build and corrupts raid state in a release build. Read from code, not run.
- If the superblock write that records a member's removal fails on a remaining member, the removal is abandoned without unquiescing the raid bdev (bdev_raid.c:2144-2148; the only unquiesce on this path is at 2126). All I/O on the array then stays held, and the bdev cannot be unregistered (lib/bdev/bdev.c:8766-8770). A 3-member raid1 that loses two members close together can hang this way instead of running on the third. Read from code, not run; no test covers it.
- raid1 has no resync and no write-intent bitmap: rebuild is the only background process (module/bdev/raid/bdev_raid.h:16-20) and the superblock state field is unused (bdev_raid_sb.c:83). One failed write removes a member and marks it FAILED (raid1.c:56-62), which then costs a full rebuild. After a crash the mirrors can differ in blocks that were being written, and reads are spread over the members (raid1.c:227-232).
- A bdev that carries a raid superblock cannot be added to an array: another array's gives -EEXIST (bdev_raid.c:3407-3408); this array's, when it does not list the bdev, gives -EINVAL (3892-3894; bdev_raid.sh:838-844). No RPC wipes the superblock of a single bdev; bdev_raid_delete --clear-sb reaches only the members present. bdev_examine is refused while auto-examine is on (lib/bdev/bdev.c:845-848), so a bdev is examined again only when it is registered again.
- Whether a lost disk node reaches raid as a hot-remove or only as I/O errors is set by bdev_nvme: a lost connection destroys the controller, and so unregisters the member bdev, only when ctrlr_loss_timeout_sec is positive (module/bdev/nvme/bdev_nvme.c:2232-2235, 2447-2448); the default is 0 (line 286). With 0 or -1 the raid0 of R2.5 stays online and its I/O fails or waits, and a raid1 drops the member only on a failed write and does not re-add it by itself, because the bdev is never registered again.
