# The author's messages, word for word

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../README.md).

These are the three messages from dnv's author that this investigation answers. They are copied
exactly, spelling included, because the reports quote them and because the second one holds
decisions.

## 1. The plan (2026-12-03)

> Show me your opinion about this plan:
> Use spdk to replace the linux kernel as the dataplane.
> Refer this spdk code: spdk-26.09 .
> To use multiple active cntlrs, all active cntlrs report optimized path to a host, so a host could send IOs in round-robin to different CNs. On each cntlr, we create the same raid0 device and export to the same host. E.g. we have cntlr0, cntlr1, cntlr2 on CN0, CN1, CN2. the sp has 3 slices, slice0 on CN0, slice1 on CN1, slice2 on CN2. CN0 exports slice0 to CN1 and CN2, CN1 exports slice1 to CN0 and CN2, CN2 exports slice2 to CN0 and CN1. So the cntlr0, cntlr1, cntlr2 could build the same raid0 device.
> Use this plan to fix the stale write issue in the multiple active cntlrs: docs/investigation/context/ticket-admission-spec.md .
> We could provide 1 or more standby cntlrs, if any active cntlrs fails, promote a standby cntlr to active.
> Use spdk logical volume store and the thin provisoned lvol to replace dm-thinpool.
> Use spdk logical volume store and the thick provisioned lvol to implement the side on DN.
> Use spdk raid1 to replace dm-clone. We may modify the raid1 source code to do that.
> Use the spdk raid1 for the redundancy plan, don't consider the spdk raid5f for keeping it simple. Focus on the 3 devices raid1, the purpose is to provide similar reliability and durability as ceph and openebs 3 replica.
> The major benefit is that we can modify the spdk source code easily and deliever the dataplane app as a part of our project. We don't need to rely on linux kernel, which we can't contorl its source code.

The answer to this message is `opinions/opinion_1_original_plan.md`.

## 2. The follow-up, with decisions (2026-12-04)

> Forget the multi-active for now, we will evaluate it later. We assume the DN drives have no cache at all. We hope to use mroe than one slice per volume in the CSI. About raid1, how about this: do not use the spdk buildin raid1, create a custom mirror bdev, so we maintian an out of tree bdev module, we could avoid maintaining a custom spdk branch. In our custom mirror bdev, we can refer the implement of the linux kernel dm raid1, maybe use the new lockless way. And we could implement the features a clone requires. We may implement another custom bdev module, which works like a paththru, and we can implement the linux kernel dm suspend/resume logic, when we suspend it, it could relese the undelring bdev then we can perform some offline action on it. Such a module might be useful, e.g. our mirror don't need an online replacement, we can put our custom passthru on top if it, suspend the custom passthru, then perform the mirror replacement offline. For other things, if we have to modify the core spdk, we could maintain a custom branch, it is acceptable. The migration effort from the currnet kernel dataplane to the spdk is not a problem, it is not release yet, no user. Now we need choose the most reasonable way to implement it, we can discard all we did current. Let me know your opinion.

The answer to this message is `opinions/opinion_2_custom_modules.md`. The decisions in it are
listed in `DECISIONS.md`.

## 3. The request for this folder (2026-12-04)

> Create a move_to_spdk_investigation folder, put all you found in that folder. In the future we can make decisions on top of what you have investigated and don't need to investigate them again.
