// The storage pool and controller subcommands of gatewayctl (gateway.md,
// Integration test plan, The driver, `gatewayctl`): the nine SP-scoped RPCs
// of gateway.md, Storage pools and GrowSlice, including GrowSlice
// (architecture.md, GrowSlice), and the six RPCs of gateway.md, Cntlrs and
// inspects, including the three inspects.
//
// Every setup here obeys the main.go contract: it registers its own flags on
// the flag set it is handed and returns the job closure that reads the flag
// POINTERS, never a value — setup runs before Parse, and `race` parses the
// very same set a second time from a JSON params object.
//
// The token convention is uniform across the group: an SP-scoped mutator
// spells its token `--rev <n>` as a hexUint and sends
// `SpRev{Revision: n}` with sp_name left empty, because the handler matches
// on the revision alone. An omitted `--rev` therefore sends a zero token
// deliberately rather than "no token" — and GW6 is presence-based, so that
// choice is load-bearing, not incidental: a PRESENT zero token is refused,
// while an absent message passes through unchecked. This driver never sends
// an absent one, which is what
// keeps the contention case's B4 stage a refusal. dnvctl deliberately does
// the opposite (dnvctl.md CT3) — do not port this pattern there.

package main

import (
	"context"
	"flag"
	"fmt"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// spSelectorFlags registers one NodeSelector as a `--<prefix>-black` /
// `--<prefix>-white` pair and returns the accessor that builds the message,
// the way main.go's trConfFlags does for an NvmeTrConf. Both lists empty
// yields nil, so an unmentioned selector reaches the gateway as an absent
// message ("no preference") rather than as an empty black list.
func spSelectorFlags(fs *flag.FlagSet, prefix string) func() *pb.NodeSelector {
	var black, white stringList
	fs.Var(&black, prefix+"-black",
		"comma-separated addr_port values to exclude from the "+prefix+
			" candidates")
	fs.Var(&white, prefix+"-white",
		"comma-separated addr_port values to restrict the "+prefix+
			" candidates to")
	return func() *pb.NodeSelector {
		if len(black) == 0 && len(white) == 0 {
			return nil
		}
		return &pb.NodeSelector{BlackList: black, WhiteList: white}
	}
}

// bdevConfFlags registers create-sp's BdevConf flags and returns the
// accessor that builds the message: --legs and --region-size fill
// redund_conf.redund_mirror; --store-cluster-size, --md-ratio,
// --max-data-groups and --low-water-mark-pct fill store_conf; --stripe-size
// fills stripe_conf.unit; --lease-ms, --deadline-ms, --margin-ms and
// --hold-ms fill lease_conf; --fill-rate-mib-s fills fill_rate_mib_s. A
// sub-message is built only when one of its flags is non-zero, and the
// BdevConf only when one of its parts is, so an unmentioned part reaches
// the gateway as an absent message (its cluster's value) rather than as an
// explicit zero.
func bdevConfFlags(fs *flag.FlagSet) func() *pb.BdevConf {
	legs := fs.Uint("legs", 0,
		"bdev_conf.redund_conf.redund_mirror.leg_cnt, 1 to 3")
	regionSize := fs.Uint64("region-size", 0,
		"bdev_conf.redund_conf.redund_mirror.region_size in bytes")
	clusterSize := fs.Uint64("store-cluster-size", 0,
		"bdev_conf.store_conf.cluster_size in bytes")
	mdRatio := fs.Uint("md-ratio", 0, "bdev_conf.store_conf.md_ratio")
	maxDataGroups := fs.Uint("max-data-groups", 0,
		"bdev_conf.store_conf.max_data_groups")
	lowWaterMarkPct := fs.Uint("low-water-mark-pct", 0,
		"bdev_conf.store_conf.low_water_mark_pct")
	stripeSize := fs.Uint64("stripe-size", 0,
		"bdev_conf.stripe_conf.unit in bytes")
	leaseMs := fs.Uint("lease-ms", 0, "bdev_conf.lease_conf.lease_ms")
	deadlineMs := fs.Uint("deadline-ms", 0, "bdev_conf.lease_conf.deadline_ms")
	marginMs := fs.Uint("margin-ms", 0, "bdev_conf.lease_conf.margin_ms")
	holdMs := fs.Uint("hold-ms", 0, "bdev_conf.lease_conf.hold_ms")
	fillRate := fs.Uint("fill-rate-mib-s", 0, "bdev_conf.fill_rate_mib_s")
	return func() *pb.BdevConf {
		conf := &pb.BdevConf{FillRateMibS: uint32(*fillRate)}
		set := *fillRate != 0
		if *legs != 0 || *regionSize != 0 {
			conf.RedundConf = &pb.RedundConf{
				RedundKind: &pb.RedundConf_RedundMirror{
					RedundMirror: &pb.RedundMirror{
						LegCnt:     uint32(*legs),
						RegionSize: *regionSize,
					},
				},
			}
			set = true
		}
		if *clusterSize != 0 || *mdRatio != 0 || *maxDataGroups != 0 ||
			*lowWaterMarkPct != 0 {
			conf.StoreConf = &pb.StoreConf{
				ClusterSize:     *clusterSize,
				MdRatio:         uint32(*mdRatio),
				MaxDataGroups:   uint32(*maxDataGroups),
				LowWaterMarkPct: uint32(*lowWaterMarkPct),
			}
			set = true
		}
		if *stripeSize != 0 {
			conf.StripeConf = &pb.StripeConf{Unit: *stripeSize}
			set = true
		}
		if *leaseMs != 0 || *deadlineMs != 0 || *marginMs != 0 ||
			*holdMs != 0 {
			conf.LeaseConf = &pb.LeaseConf{
				LeaseMs:    uint32(*leaseMs),
				DeadlineMs: uint32(*deadlineMs),
				MarginMs:   uint32(*marginMs),
				HoldMs:     uint32(*holdMs),
			}
			set = true
		}
		if !set {
			return nil
		}
		return conf
	}
}

// setupCreateSp drives CreateStoragePool (gateway.md, Storage pools and
// GrowSlice).
//
// --cntlr-cnt, --slice-cnt, --init-ext-cnt and --slots are the test-time
// fixture knobs that shape the SP. Every numeric defaults to 0 and an empty
// --slots leaves cntlid_slot_list empty, so the script names only what it
// cares about: gateway.md, Storage pools and GrowSlice, substitutes
// DefaultCntlrCntPerSp for a zero cntlr_cnt, DefaultSliceCntPerSp for a zero
// slice_cnt and [0..7] for an empty slot list (the `Defaults:` line of
// CreateStoragePool in architecture.md, Storage pools). A zero init_ext_cnt
// is the exception — the same section answers INVALID_ARGUMENT to it — so a
// script that wants an SP must pass that one.
//
// The bdev_conf flags (bdevConfFlags) are each sent only when non-zero, so
// the default request carries no bdev_conf at all and the pool takes its
// cluster's conf; the gateway judges every value against its bounds and the
// geometry and timer rules (validateBdevConf).
//
// The four --thr-* flags fill EventThreshold, where 0 again means "use the
// default", so the message is sent only when at least one is set. The four
// selector lists fill the CN and DN NodeSelectors through spSelectorFlags.
func setupCreateSp(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool to create")
	cntlrCnt := fs.Uint("cntlr-cnt", 0,
		"cntlr_cnt — how many controllers to allocate (0 = the default)")
	sliceCnt := fs.Uint("slice-cnt", 0,
		fmt.Sprintf("slice_cnt — how many slices the SP has (0 = the "+
			"gateway default, %d)", common.DefaultSliceCntPerSp))
	initExtCnt := fs.Uint64("init-ext-cnt", 0,
		"init_ext_cnt — DN extents per data group (required; 0 is refused)")
	var slots u32List
	fs.Var(&slots, "slots",
		"cntlid_slot_list; empty lets the gateway default it to [0..7]")
	bdevConf := bdevConfFlags(fs)
	thrPrimary := fs.Uint("thr-primary", 0,
		"event_threshold.primary_unhealthy in seconds")
	thrCntlr := fs.Uint("thr-cntlr", 0,
		"event_threshold.cntlr_unhealthy in seconds")
	thrSide := fs.Uint("thr-side", 0,
		"event_threshold.side_unhealthy in seconds")
	thrLeg := fs.Uint("thr-leg", 0,
		"event_threshold.leg_unhealthy in seconds")
	dnSelector := spSelectorFlags(fs, "dn")
	cnSelector := spSelectorFlags(fs, "cn")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		req := &pb.CreateStoragePoolRequest{
			ClusterName:    g.cluster,
			SpName:         *spName,
			CntlrCnt:       uint32(*cntlrCnt),
			SliceCnt:       uint32(*sliceCnt),
			InitExtCnt:     *initExtCnt,
			CntlidSlotList: slots,
			CnSelector:     cnSelector(),
			DnSelector:     dnSelector(),
		}
		req.BdevConf = bdevConf()
		if *thrPrimary != 0 || *thrCntlr != 0 ||
			*thrSide != 0 || *thrLeg != 0 {
			req.EventThreshold = &pb.EventThreshold{
				PrimaryUnhealthy: uint32(*thrPrimary),
				CntlrUnhealthy:   uint32(*thrCntlr),
				SideUnhealthy:    uint32(*thrSide),
				LegUnhealthy:     uint32(*thrLeg),
			}
		}
		return client.CreateStoragePool(ctx, req)
	}
}

// setupDeleteSp drives DeleteStoragePool
// (gateway.md, Storage pools and GrowSlice), the one SP-scoped mutator the
// `deleting` gate does not apply to. It refuses an SP that still owns a td,
// nqn, clone or xfer, which is the case C precondition the suite asserts, so
// the script tears those down first; a migration does not block it, since
// the drain deletes it with the pool.
func setupDeleteSp(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool to delete")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev.revision token")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.DeleteStoragePool(ctx, &pb.DeleteStoragePoolRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
		})
	}
}

// setupGetSp drives GetStoragePool (gateway.md, Storage pools and GrowSlice).
// Besides being the state assertion of every stage, its reply is the token
// source: `race`'s stale-revision retry re-reads sp_rev.revision through this
// very RPC (refreshToken).
func setupGetSp(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool to read")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.GetStoragePool(ctx, &pb.GetStoragePoolRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
		})
	}
}

// setupListSps drives ListStoragePools
// (gateway.md, Storage pools and GrowSlice). --count is the page size that
// the clamp of architecture.md, Common validation, turns into DefaultListCnt
// when it is 0 and refuses above MaxListCnt, and --page-token continues a
// previous page. The
// suite's list-sps reads send neither flag (case C probes a bad count and a
// bad token on list-clusters instead), and TestListStoragePools pins both
// refusals for ListStoragePools.
func setupListSps(fs *flag.FlagSet) job {
	count := fs.Uint("count", 0, "page size; 0 asks for the default of 64")
	pageToken := fs.String("page-token", "",
		"page_token returned by the previous page")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.ListStoragePools(ctx, &pb.ListStoragePoolsRequest{
			ClusterName: g.cluster,
			Count:       uint32(*count),
			PageToken:   *pageToken,
		})
	}
}

// setupSetCntlidSlots drives UpdateStoragePoolCntlidSlotList (gateway.md,
// Storage pools and GrowSlice). Unlike create-sp's --slots, an empty list
// here is a refusal the gateway owns (an SP with no slot can take no
// cntlr), so the flag is sent exactly as given.
func setupSetCntlidSlots(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev.revision token")
	var slots u32List
	fs.Var(&slots, "slots", "the full new cntlid_slot_list")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.UpdateStoragePoolCntlidSlotList(ctx,
			&pb.UpdateStoragePoolCntlidSlotListRequest{
				ClusterName:    g.cluster,
				SpName:         *spName,
				SpRev:          &pb.SpRev{Revision: uint64(rev)},
				CntlidSlotList: slots,
			})
	}
}

// setupSetSpLevel drives UpdateStoragePoolLevel
// (gateway.md, Storage pools and GrowSlice). --level goes through main.go's
// parseSpLevel, which also accepts a raw number, so a level the enum does
// not declare reaches the gateway and is refused there (validateSpLevel); no
// suite stage sends one, and TestValidateSpLevel pins that refusal. The parse
// happens inside the job, not in setup, because setup runs before Parse.
func setupSetSpLevel(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev.revision token")
	level := fs.String("level", "READWRITE",
		"sp_level name, full enum name or raw number")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		spLevel, err := parseSpLevel(*level)
		if err != nil {
			return nil, err
		}
		return client.UpdateStoragePoolLevel(ctx,
			&pb.UpdateStoragePoolLevelRequest{
				ClusterName: g.cluster,
				SpName:      *spName,
				SpRev:       &pb.SpRev{Revision: uint64(rev)},
				SpLevel:     spLevel,
			})
	}
}

// setupFindSpNames drives FindStoragePoolNames
// (gateway.md, Storage pools and GrowSlice), the snapshot read that maps
// sp_ids back to names. Unknown ids are omitted from the reply map rather
// than being an error, which is what the suite asserts by asking for a mix of
// live and dead ids in one --ids list.
func setupFindSpNames(fs *flag.FlagSet) job {
	var ids idList
	fs.Var(&ids, "ids", "comma-separated sp_id_list, decimal or 0x hex")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.FindStoragePoolNames(ctx,
			&pb.FindStoragePoolNamesRequest{
				ClusterName: g.cluster,
				SpIdList:    ids,
			})
	}
}

// setupGrowSlice drives GrowSlice (gateway.md, Storage pools and GrowSlice;
// architecture.md, GrowSlice): it appends a data group of --ext extents per
// side to the slice; a zero --ext travels as typed, so the gateway is the
// one that refuses it. --dn-black seeds the black list the placement scan
// grows (architecture.md, Per-operation allocation).
func setupGrowSlice(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev.revision token")
	var slice hexUint
	fs.Var(&slice, "slice", "slice_id to grow")
	extCnt := fs.Uint64("ext", 0, "ext_cnt of each side of the new data group")
	dnSelector := spSelectorFlags(fs, "dn")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.GrowSlice(ctx, &pb.GrowSliceRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			SliceId:     uint64(slice),
			ExtCnt:      *extCnt,
			DnSelector:  dnSelector(),
		})
	}
}

// setupWithdrawGrow drives WithdrawGrow (gateway.md, Storage pools and
// GrowSlice): --grp names the newest grown group of the slice's data list.
func setupWithdrawGrow(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev.revision token")
	var slice hexUint
	fs.Var(&slice, "slice", "slice_id of the group")
	var grp hexUint
	fs.Var(&grp, "grp", "grp_id to take back")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.WithdrawGrow(ctx, &pb.WithdrawGrowRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			SliceId:     uint64(slice),
			GrpId:       uint64(grp),
		})
	}
}

// setupCreateCntlr drives CreateCntlr (gateway.md, Cntlrs and inspects).
// --slot is the cntlid_slot the new controller takes; it must be in the SP's
// cntlid_slot_list and unused, else the gateway refuses the request. Every
// create-cntlr of the gateway suite takes a free slot, and
// TestCreateCntlrRefusals pins both refusals as INVALID_ARGUMENT. --cn-black
// and --cn-white fill cn_selector; the gateway suite passes neither.
func setupCreateCntlr(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev.revision token")
	slot := fs.Uint("slot", 0, "cntlid_slot for the new controller")
	cnSelector := spSelectorFlags(fs, "cn")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.CreateCntlr(ctx, &pb.CreateCntlrRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			CntlidSlot:  uint32(*slot),
			CnSelector:  cnSelector(),
		})
	}
}

// setupDeleteCntlr drives DeleteCntlr (gateway.md, Cntlrs and inspects). --id
// is the cntlr_id; deleting the primary, or an enabled non-primary, is
// refused, which is the pair of FAILED_PRECONDITION rows of case C stage 3.
func setupDeleteCntlr(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev.revision token")
	var id hexUint
	fs.Var(&id, "id", "cntlr_id to delete")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.DeleteCntlr(ctx, &pb.DeleteCntlrRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			CntlrId:     uint64(id),
		})
	}
}

// setupSetCntlrEnabled drives UpdateCntlrEnabled
// (gateway.md, Cntlrs and inspects). --enabled defaults to true because
// disabling is the deliberate act and re-enabling is the undo; the disable
// is written `--enabled=false`, since parseArgs refuses the word a separate
// `false` would leave.
func setupSetCntlrEnabled(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev.revision token")
	var id hexUint
	fs.Var(&id, "id", "cntlr_id to update")
	enabled := fs.Bool("enabled", true,
		"the new enabled state; write --enabled=false to disable")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.UpdateCntlrEnabled(ctx, &pb.UpdateCntlrEnabledRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			CntlrId:     uint64(id),
			Enabled:     *enabled,
		})
	}
}

// setupInspectCntlr drives InspectCntlr (gateway.md, Cntlrs and inspects):
// the gateway asks the CN agent that hosts the controller for the CntlrInfo
// of its latest observation. It is a read, so it takes no token — --id is the
// cntlr_id.
func setupInspectCntlr(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool")
	var id hexUint
	fs.Var(&id, "id", "cntlr_id to inspect")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.InspectCntlr(ctx, &pb.InspectCntlrRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			CntlrId:     uint64(id),
		})
	}
}

// setupInspectSide drives InspectSide (gateway.md, Cntlrs and inspects): the
// DN-side mirror of inspect-cntlr, asking the DN agent that hosts the side for
// the SideInfo of its latest observation. --id is the SIDE_ID here, not a
// cntlr_id — the two inspects share the flag name so the subcommand table
// reads as one row, and the RPC decides what it means.
func setupInspectSide(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool")
	var id hexUint
	fs.Var(&id, "id", "side_id to inspect")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.InspectSide(ctx, &pb.InspectSideRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SideId:      uint64(id),
		})
	}
}

// setupInspectSp drives InspectStoragePool, the read of a pool's space
// (architecture.md, Storage pools): the records' half and the primary's
// typed store fields, read through the primary's CN agent.
func setupInspectSp(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name of the storage pool")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.InspectStoragePool(ctx, &pb.InspectStoragePoolRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
		})
	}
}
