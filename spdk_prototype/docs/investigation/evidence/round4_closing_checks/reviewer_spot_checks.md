# Three spot checks made while this record was put together

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 4: closing checks |
| Produced | 2026-12-04, by the reviewer (the AI session that ran the investigation), by reading the code directly |
| Why | The writers of the briefs pointed out three loose ends that a few lines of code could settle |
| Trees | SPDK 26.09.0 at `spdk-26.09`; the author's Linux 7.3 tree at `linux-7.3` (its Makefile says 7.3.0) |

Nothing was built or run. Each check is a reading of the lines quoted.

## S1. Creating a raid reads block 0 of every new member for a raid superblock, whatever the superblock option says

**Question.** One round 1 reader said this with medium confidence
(`evidence/round1_spdk_source/raid0-shared.md`, X1-lba0-probe). Round 2 did not re-check it.
It matters for a raid0 without superblock that holds a tenant's volume: the tenant's block 0
is block 0 of the first member.

**Answer: confirmed.** When a bdev is added to a raid as a new member, the raid module always
loads a superblock from it first. The call is not inside any test of the superblock option.

- `module/bdev/raid/bdev_raid.c` lines 3597-3602

  ~~~
  if (existing) {
  	raid_bdev_configure_base_bdev_cont(base_info);
  } else {
  	/* check for existing superblock when using a new bdev */
  	rc = raid_bdev_load_base_bdev_superblock(desc, base_info->app_thread_ch,
  			raid_bdev_configure_base_bdev_check_sb_cb, base_info);
  ~~~

What happens with the result:

- `module/bdev/raid/bdev_raid.c` lines 3396-3413

  ~~~
  case 0:
  	/* valid superblock found */
  	if (spdk_uuid_compare(&base_info->raid_bdev->bdev.uuid, &sb->uuid) == 0) {
  	...
  	SPDK_ERRLOG("Superblock of a different raid bdev found on bdev %s\n", base_info->name);
  	status = -EEXIST;
  	break;
  case -EINVAL:
  	/* no valid superblock */
  	raid_bdev_configure_base_bdev_cont(base_info);
  ~~~

So a valid SPDK raid superblock at block 0 of a member makes the create fail with `-EEXIST`
when it belongs to another raid, and sends it down the examine path when its UUID equals this
raid's. Only "no valid superblock" lets the create go on.

Without the superblock option the data offset stays 0, so a member's block 0 is data:

- `module/bdev/raid/bdev_raid.c` lines 3514-3534: `base_info->data_offset` is set only inside
  `if (raid_bdev->superblock_enabled) { ... }`.

**What it means.** A tenant who writes a valid SPDK raid superblock at the start of a volume
(a tenant who runs SPDK raid with superblocks on dnv volumes does exactly that) can make the
stock raid0 of that volume impossible to create again after a restart or a failover. This is
one more reason for dnv's own stripe module, or for a small patch that skips the probe when
the superblock option is off. The tenant case itself was not run.

## S2. A Connect that the duplicate-host policy refuses carries no do-not-retry bit, so a Linux host keeps trying

**Question.** `topics/03` noted that no evidence file says whether the refusal carries the
do-not-retry bit. It matters if the policy is also set on the host-facing target: Linux stops
reconnecting, and deletes the controller, when a Connect fails with that bit.

**Answer: over NVMe/TCP the refusal carries status "Internal Device Error" with the bit
clear.**

The refusal sets only the status code:

- `lib/nvmf/ctrlr.c` lines 460-466

  ~~~
  if (nvmf_subsystem_add_ctrlr(ctrlr->subsys, ctrlr)) {
  	SPDK_ERRLOG("Unable to add controller to subsystem\n");
  	nvmf_ctrlr_cleanup(ctrlr);
  	qpair->ctrlr = NULL;
  	rsp->status.sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  	spdk_nvmf_request_complete(req);
  ~~~

The policy check that leads there:

- `lib/nvmf/subsystem.c` lines 3011-3017

  ~~~
  if (tmp_ctrlr->listener == ctrlr->listener &&
      spdk_uuid_compare(&tmp_ctrlr->hostid, &ctrlr->hostid) == 0) {
  	SPDK_ERRLOG("Host ID is already attached to a different controller id 0x%04x\n",
  		    tmp_ctrlr->cntlid);
  	return -EEXIST;
  ~~~

The TCP transport zeroes a request's response before use, so no bit is left over:

- `lib/nvmf/tcp.c` line 459

  ~~~
  memset(&tcp_req->rsp, 0, sizeof(tcp_req->rsp));
  ~~~

The other places in `lib/nvmf/ctrlr.c` that set the bit (lines 5143, 5237, 5353, 5643, 5658)
are not on this path.

On the host side, Linux 7.3 gives up reconnecting only for a status with the bit set, or for
key errors, or when the reconnect count is used up:

- `linux-7.3:drivers/nvme/host/fabrics.c` lines 590-602

  ~~~
  bool nvmf_should_reconnect(struct nvme_ctrl *ctrl, int status)
  {
  	if (status > 0 && (status & NVME_STATUS_DNR))
  		return false;
  ~~~

**What it means.** A host whose reconnect is refused because its old controller still exists
tries again after each reconnect delay (10 s by default) and gets in once the old controller
is gone. It is not thrown away. Only the TCP transport was read; the refusal was not run
against a real host.

## S3. Linux 7.3 still queues IO when every path is ANA-blocked and the controllers are live

**Question.** The re-checks found that Linux 7.0 queues IO without limit in that state and
that mainline at 7.4-rc5 (read on 2026-12-04) fails it at once. `topics/05` noted that the
author's local 7.3 tree could tell in which release the rule changed.

**Answer: 7.3 has the old rule.** A controller that is live, resetting or connecting counts
as an available path, with no look at the ANA state:

- `linux-7.3:drivers/nvme/host/multipath.c` lines 499-519

  ~~~
  static bool nvme_available_path(struct nvme_ns_head *head)
  ...
  		switch (nvme_ctrl_state(ns->ctrl)) {
  		case NVME_CTRL_LIVE:
  		case NVME_CTRL_RESETTING:
  		case NVME_CTRL_CONNECTING:
  			return true;
  ~~~

**What it means.** The change came after 7.3. Hosts on 7.0 and on 7.3 wait during a planned
handover in which every path is inaccessible; a host with the rule seen in 7.4-rc5 gets IO
errors. Which released kernel first carries the new rule is still not known.
