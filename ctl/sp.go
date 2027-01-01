// The storage-pool group of dnvctl (dnvctl.md, `sp` — `ctl/sp.go`). Six
// commands are the pool object's own RPCs — create, delete, get, list,
// set-level, inspect — and the other five are the RPCs that dnvctl.md,
// Conventions, homes here rather than giving each a group of its own:
// UpdateStoragePoolCntlidSlotList, FindStoragePoolNames, GrowSlice,
// WithdrawGrow and InspectSide. Everything else under an SP (cntlr, td, ss, ns, clone, xfer,
// migr, repair, group) is its own group file.
//
// Three group-wide notes:
//
//   - `sp_name` is never a local flag here. It is one of the field→flag
//     exceptions of dnvctl.md, Conventions: the global --sp fills it on every
//     request that carries it, `sp create` included. `sp list` and
//     `sp find-names` have no sp_name field at all, so for those two the
//     global flag is simply ignored.
//   - Five commands carry a token: delete, set-cntlid-slots, set-level,
//     grow-slice and withdraw-grow call spRev. The five reads carry none, and neither does
//     `sp create` — there is no SP yet to have a revision. `sp get` is where
//     the operator read the number they pass back as --rev (CT3).
//   - The helpers below are prefixed `sp` because ctl/ is a single
//     package and the fourteen group files must not collide (dnvctl.md,
//     Files).

package ctl

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// spLevels maps the short --level spellings onto the enum. The full
// `SP_LEVEL_*` spelling reaches the same entries because spParseLevel strips
// that prefix before the lookup. The enum numbers step by 16, so the gaps
// between them are not levels — but see spParseLevel on why dnvctl does not
// say so.
var spLevels = map[string]pb.SpLevel{
	"READWRITE":    pb.SpLevel_SP_LEVEL_READWRITE,
	"READONLY":     pb.SpLevel_SP_LEVEL_READONLY,
	"NO_CLONE":     pb.SpLevel_SP_LEVEL_NO_CLONE,
	"NO_STORE":     pb.SpLevel_SP_LEVEL_NO_STORE,
	"NO_MIRROR":    pb.SpLevel_SP_LEVEL_NO_MIRROR,
	"NO_MIGRATION": pb.SpLevel_SP_LEVEL_NO_MIGRATION,
	"NO_SIDE":      pb.SpLevel_SP_LEVEL_NO_SIDE,
	"DISABLE":      pb.SpLevel_SP_LEVEL_DISABLE,
}

// spParseLevel turns --level into an SpLevel (dnvctl.md, `sp` — `ctl/sp.go`).
// It accepts a short name, the full enum name (both case-insensitive) and a
// RAW NUMBER — the last of those is not a convenience but CT8: dnvctl must
// not second-guess an enum, so `--level 17`, a value the enum does not
// declare, is forwarded as typed and the gateway's validateSpLevel is the one
// that refuses it. The number is spelled as every whole number dnvctl sends
// (numberSyntax), save that the enum is an int32, so one minus may lead it.
// Only a spelling that is neither a known name nor such a number fails to
// parse (exit 2).
func spParseLevel(spec string) (pb.SpLevel, error) {
	text := strings.TrimSpace(spec)
	if level, ok := spLevels[strings.TrimPrefix(
		strings.ToUpper(text), "SP_LEVEL_")]; ok {
		return level, nil
	}
	if !numberSyntax.MatchString(strings.TrimPrefix(text, "-")) {
		return 0, fmt.Errorf("invalid --level: unknown sp_level %q: a "+
			"name, or a number in decimal or in hex after 0x", spec)
	}
	value, err := strconv.ParseInt(text, 0, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid --level: %w", err)
	}
	return pb.SpLevel(value), nil
}

// spBdevConf builds `sp create`'s bdev_conf from its flags. redund_conf, whose
// one arm is the mirror, is always sent, carrying --legs, whose default is
// dnvctl's own (dnvctl.md, Conventions: the legs of a pool that names
// none), and --region-size as typed, so the bdev_conf is never nil. The
// other members follow the "not given" convention (dnvctl.md,
// Conventions): store_conf only when --store-cluster-size, --md-ratio,
// --low-water-mark-pct or --max-data-groups is non-zero; stripe_conf only
// for a non-zero --stripe-size; lease_conf only when one of the four timer
// flags is; fill_rate_mib_s as typed. The gateway fills each zero member
// from the cluster's stored conf, else from its default (architecture.md,
// Storage pools), a typed --legs 0 included. Every value is sent as typed,
// a leg count past three and timers that break the timer rule included:
// the gateway's validation answers (CT8).
func spBdevConf() *pb.BdevConf {
	conf := &pb.BdevConf{
		RedundConf: &pb.RedundConf{
			RedundKind: &pb.RedundConf_RedundMirror{
				RedundMirror: &pb.RedundMirror{
					LegCnt:     u32Of("legs"),
					RegionSize: u64Of("region-size"),
				},
			},
		},
		FillRateMibS: u32Of("fill-rate-mib-s"),
	}
	clusterSize := u64Of("store-cluster-size")
	mdRatio := u32Of("md-ratio")
	lowWaterMark := u32Of("low-water-mark-pct")
	maxDataGroups := u32Of("max-data-groups")
	if clusterSize != 0 || mdRatio != 0 || lowWaterMark != 0 ||
		maxDataGroups != 0 {
		conf.StoreConf = &pb.StoreConf{
			ClusterSize:     clusterSize,
			MdRatio:         mdRatio,
			LowWaterMarkPct: lowWaterMark,
			MaxDataGroups:   maxDataGroups,
		}
	}
	if unit := u64Of("stripe-size"); unit != 0 {
		conf.StripeConf = &pb.StripeConf{Unit: unit}
	}
	lease := u32Of("lease-ms")
	deadline := u32Of("deadline-ms")
	margin := u32Of("margin-ms")
	hold := u32Of("hold-ms")
	if lease != 0 || deadline != 0 || margin != 0 || hold != 0 {
		conf.LeaseConf = &pb.LeaseConf{
			LeaseMs:    lease,
			DeadlineMs: deadline,
			MarginMs:   margin,
			HoldMs:     hold,
		}
	}
	return conf
}

// registerSp adds the `sp` group and its eleven leaves
// (dnvctl.md, `sp` — `ctl/sp.go`).
func registerSp(root *cobra.Command) {
	root.AddCommand(group("sp", "storage pools",
		spCreateCmd(),
		spDeleteCmd(),
		spGetCmd(),
		spListCmd(),
		spSetCntlidSlotsCmd(),
		spSetLevelCmd(),
		spFindNamesCmd(),
		spGrowSliceCmd(),
		spWithdrawGrowCmd(),
		spInspectSideCmd(),
		spInspectCmd(),
	))
}

// spCreateCmd is CreateStoragePool, the widest request in the service.
//
// bdev_conf is spBdevConf's, always sent with its redund_conf, its other
// members only on demand; event_threshold is built only when at least one
// of the four --thr-* values is non-zero: an all-zero EventThreshold would
// say "default everything" the long way. A pool's lease timers are fixed at its
// creation, since no RPC changes them, so --lease-ms, --deadline-ms,
// --margin-ms and --hold-ms are the only place they are set.
//
// CreateStoragePool carries no token — there is no SP yet to have a revision —
// so a typed --rev is a usage error here.
func spCreateCmd() *cobra.Command {
	cmd := leaf("create", "create a storage pool (CreateStoragePool)",
		func() (job, error) {
			slots, err := u32ListOf("slots")
			if err != nil {
				return nil, err
			}
			req := &pb.CreateStoragePoolRequest{
				ClusterName:    clusterOf(),
				SpName:         spOf(),
				BdevConf:       spBdevConf(),
				CntlidSlotList: slots,
				CntlrCnt:       u32Of("cntlr-cnt"),
				SliceCnt:       u32Of("slice-cnt"),
				InitExtCnt:     u64Of("init-ext-cnt"),
				CnSelector:     selectorOf("cn"),
				DnSelector:     selectorOf("dn"),
			}
			primary := u32Of("thr-primary")
			cntlr := u32Of("thr-cntlr")
			side := u32Of("thr-side")
			leg := u32Of("thr-leg")
			if primary != 0 || cntlr != 0 || side != 0 || leg != 0 {
				req.EventThreshold = &pb.EventThreshold{
					PrimaryUnhealthy: primary,
					CntlrUnhealthy:   cntlr,
					SideUnhealthy:    side,
					LegUnhealthy:     leg,
				}
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.CreateStoragePool(ctx, req)
			}, nil
		})
	flags := cmd.Flags()
	flags.Uint32("cntlr-cnt", 0,
		"cntlr_cnt — controllers to allocate (0 = the gateway default)")
	// The defaults are INTERPOLATED from the constants of common, not typed
	// out: `--help` is where an operator learns what a zero buys them, so
	// the number has to be the gateway's own and has to move with it.
	// init_ext_cnt has no default at all — CreateStoragePool refuses a zero
	// (gateway/storagepool.go; architecture.md, Storage pools) — so its help
	// says so rather than promising one. A zero of a bdev_conf member takes
	// the cluster's stored value first and the constant only when that is
	// zero too (architecture.md, Storage pools; architecture.md, Common
	// validation).
	flags.Uint32("slice-cnt", 0,
		fmt.Sprintf("slice_cnt — slices the SP has (0 = the gateway "+
			"default, %d)", common.DefaultSliceCntPerSp))
	flags.Uint64("init-ext-cnt", 0,
		"init_ext_cnt — DN extents per data group (required; 0 is refused)")
	flags.String("slots", "",
		"comma-separated cntlid_slot_list (empty = the gateway default)")
	flags.Uint32("legs", common.DefaultLegCntPerGrp,
		fmt.Sprintf("bdev_conf.redund_conf.redund_mirror.leg_cnt, the legs "+
			"of each group's mirror, %d to %d, one being no redundancy (0 "+
			"= the cluster's legs)", common.MinLegCntPerGrp,
			common.MaxLegCntPerGrp))
	flags.Uint64("region-size", 0,
		fmt.Sprintf("bdev_conf.redund_conf.redund_mirror.region_size in "+
			"bytes, the unit of a mirror's resync, fill and scrub (0 = not "+
			"sent: the cluster's, else %d)", common.DefaultMirrorRegionSize))
	flags.Uint64("store-cluster-size", 0,
		fmt.Sprintf("bdev_conf.store_conf.cluster_size in bytes, the unit "+
			"of a slice store's allocation and of a volume's size (0 = not "+
			"sent: the cluster's, else %d)", common.DefaultStoreClusterSize))
	flags.Uint32("md-ratio", 0,
		fmt.Sprintf("bdev_conf.store_conf.md_ratio, a slice store's "+
			"metadata pages per 100 clusters (0 = not sent: the "+
			"cluster's, else %d)", common.DefaultMdRatio))
	flags.Uint32("max-data-groups", 0,
		fmt.Sprintf("bdev_conf.store_conf.max_data_groups, the most data "+
			"groups a slice grows to (0 = not sent: the cluster's, else "+
			"%d)", common.DefaultMaxDataGroups))
	flags.Uint32("low-water-mark-pct", 0,
		fmt.Sprintf("bdev_conf.store_conf.low_water_mark_pct (0 = not "+
			"sent: the cluster's mark, else %d; above 100 turns the "+
			"pool's auto-grow off)", common.DefaultPoolLowWatermarkPct))
	flags.Uint64("stripe-size", 0,
		fmt.Sprintf("bdev_conf.stripe_conf.unit, the stripe unit in bytes "+
			"(0 = not sent: the cluster's, else %d, narrowed to fit the "+
			"slice count)", common.DefaultStripeUnit))
	flags.Uint32("lease-ms", 0,
		fmt.Sprintf("bdev_conf.lease_conf.lease_ms, the mirrors' lease, "+
			"fixed for the pool's life, %d to %d (0 = not sent: the "+
			"cluster's, else %d)", common.MinLeaseMs, common.MaxLeaseMs,
			common.DefaultLeaseMs))
	flags.Uint32("deadline-ms", 0,
		fmt.Sprintf("bdev_conf.lease_conf.deadline_ms, the mirrors' leg "+
			"deadline, at least %d and below 11/16 of the lease less %d "+
			"(0 = not sent: the cluster's, else %d)", common.MinDeadlineMs,
			common.LegDeadlinePollMs, common.DefaultDeadlineMs))
	flags.Uint32("margin-ms", 0,
		fmt.Sprintf("bdev_conf.lease_conf.margin_ms, what a new primary "+
			"waits beyond the lease, at least the leg deadline and a "+
			"sixteenth of the lease plus %d, at most %d (0 = not sent: the "+
			"cluster's, else %d)", common.MinLeaseMarginMs,
			common.MaxMarginMs, common.DefaultMarginMs))
	flags.Uint32("hold-ms", 0,
		fmt.Sprintf("bdev_conf.lease_conf.hold_ms, how long a gate holds "+
			"an IO that failed below it, %d to %d, and below %d less the "+
			"lease (0 = not sent: the cluster's, else %d)",
			common.MinGateHoldMs, common.MaxGateHoldMs,
			common.HostIoTimeoutMs, common.DefaultHoldMs))
	flags.Uint32("fill-rate-mib-s", 0,
		"bdev_conf.fill_rate_mib_s, the cap of each mirror's fill and "+
			"scrub in MiB/s (0 = not sent: the cluster's, else no cap)")
	flags.Uint32("thr-primary", 0,
		"event_threshold.primary_unhealthy in seconds")
	flags.Uint32("thr-cntlr", 0,
		"event_threshold.cntlr_unhealthy in seconds")
	flags.Uint32("thr-side", 0,
		"event_threshold.side_unhealthy in seconds")
	flags.Uint32("thr-leg", 0,
		"event_threshold.leg_unhealthy in seconds")
	selectorFlags(flags, "dn")
	selectorFlags(flags, "cn")
	return cmd
}

// spDeleteCmd is DeleteStoragePool. It takes no flag of its own: the SP is
// named by the global --sp and the optional token by the global --rev.
func spDeleteCmd() *cobra.Command {
	return leaf("delete", "delete a storage pool (DeleteStoragePool)",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			req := &pb.DeleteStoragePoolRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
				SpRev:       rev,
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.DeleteStoragePool(ctx, req)
			}, nil
		})
}

// spGetCmd is GetStoragePool — the SpRev token source (CT3). Its reply carries
// sp_rev.revision, which is the number an operator feeds back as --rev on the
// SP-scoped mutators.
func spGetCmd() *cobra.Command {
	return leaf("get", "read a storage pool (GetStoragePool)",
		func() (job, error) {
			req := &pb.GetStoragePoolRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.GetStoragePool(ctx, req)
			}, nil
		})
}

// spListCmd is ListStoragePools. The request has no sp_name field, so the
// global --sp is ignored; --count 0 asks for the server's own page size, which
// dnvctl does not substitute (CT8).
func spListCmd() *cobra.Command {
	cmd := leaf("list", "list storage pool names (ListStoragePools)",
		func() (job, error) {
			req := &pb.ListStoragePoolsRequest{
				ClusterName: clusterOf(),
				Count:       u32Of("count"),
				PageToken:   strOf("page-token"),
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.ListStoragePools(ctx, req)
			}, nil
		})
	pageFlags(cmd.Flags())
	return cmd
}

// spSetCntlidSlotsCmd is UpdateStoragePoolCntlidSlotList: --slots replaces the
// whole list. Unlike `sp create`'s --slots, an EMPTY list here is not "let the
// gateway default it" — it is sent as-is and refused server-side, because
// validateCntlidSlotList is called with allowEmpty=false on this path and
// with allowEmpty=true on create's. u32ListOf yields a nil slice for an empty
// flag, which is the same empty repeated field on the wire as a zero-length
// one; what matters is that dnvctl neither suppresses the field nor
// substitutes a list of its own (CT8).
func spSetCntlidSlotsCmd() *cobra.Command {
	cmd := leaf("set-cntlid-slots",
		"replace the cntlid slot list (UpdateStoragePoolCntlidSlotList)",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			slots, err := u32ListOf("slots")
			if err != nil {
				return nil, err
			}
			req := &pb.UpdateStoragePoolCntlidSlotListRequest{
				ClusterName:    clusterOf(),
				SpName:         spOf(),
				SpRev:          rev,
				CntlidSlotList: slots,
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.UpdateStoragePoolCntlidSlotList(ctx, req)
			}, nil
		})
	cmd.Flags().String("slots", "",
		"the full new cntlid_slot_list, comma-separated")
	return cmd
}

// spSetLevelCmd is UpdateStoragePoolLevel. --level defaults to READWRITE, the
// enum's zero value, so the flag's default and the field's default agree and
// omitting it sends no surprise. See spParseLevel for the accepted spellings.
func spSetLevelCmd() *cobra.Command {
	cmd := leaf("set-level",
		"set the storage pool level (UpdateStoragePoolLevel)",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			level, err := spParseLevel(strOf("level"))
			if err != nil {
				return nil, err
			}
			req := &pb.UpdateStoragePoolLevelRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
				SpRev:       rev,
				SpLevel:     level,
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.UpdateStoragePoolLevel(ctx, req)
			}, nil
		})
	cmd.Flags().String("level", "READWRITE",
		"sp_level: a short name, an SP_LEVEL_* name, or a raw number")
	return cmd
}

// spFindNamesCmd is FindStoragePoolNames, the id→name snapshot read. The
// request has no sp_name field, so the global --sp is ignored. Ids the cluster
// does not know are omitted from the reply map rather than being an error,
// which is the gateway's business, not dnvctl's.
func spFindNamesCmd() *cobra.Command {
	cmd := leaf("find-names",
		"map sp ids to sp names (FindStoragePoolNames)",
		func() (job, error) {
			ids, err := idListOf("ids")
			if err != nil {
				return nil, err
			}
			req := &pb.FindStoragePoolNamesRequest{
				ClusterName: clusterOf(),
				SpIdList:    ids,
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.FindStoragePoolNames(ctx, req)
			}, nil
		})
	cmd.Flags().String("ids", "",
		"comma-separated sp_id_list (each in decimal, or in hex after 0x)")
	return cmd
}

// spGrowSliceCmd is GrowSlice (dnvctl.md, `sp` — `ctl/sp.go`;
// architecture.md, GrowSlice): it appends a data group to the slice --slice
// names, which always takes the size of the slice's first data group.
// --ext must be non-zero and sizes nothing: a zero is sent as typed, and the
// gateway is the one that refuses it (CT8). --dn-black / --dn-white steer
// the placement scan.
func spGrowSliceCmd() *cobra.Command {
	cmd := leaf("grow-slice", "grow one slice by a data group (GrowSlice)",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			sliceId, err := hexOf("slice")
			if err != nil {
				return nil, err
			}
			req := &pb.GrowSliceRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
				SpRev:       rev,
				SliceId:     sliceId,
				ExtCnt:      u64Of("ext"),
				DnSelector:  selectorOf("dn"),
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.GrowSlice(ctx, req)
			}, nil
		})
	flags := cmd.Flags()
	flags.String("slice", "", "slice_id to grow")
	flags.Uint64("ext", 0,
		"ext_cnt, required non-zero; the new data group always takes the "+
			"size of the slice's first data group")
	selectorFlags(flags, "dn")
	return cmd
}

// spWithdrawGrowCmd is WithdrawGrow (dnvctl.md, `sp` — `ctl/sp.go`;
// architecture.md, WithdrawGrow): it takes back the newest data group of a
// slice while no mirror was ever created from it. --grp names the group,
// the one the status read's row or `sp get` shows, and the gateway refuses
// any but the newest (CT8).
func spWithdrawGrowCmd() *cobra.Command {
	cmd := leaf("withdraw-grow",
		"take back a grown data group no mirror was created from "+
			"(WithdrawGrow)",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			sliceId, err := hexOf("slice")
			if err != nil {
				return nil, err
			}
			grpId, err := hexOf("grp")
			if err != nil {
				return nil, err
			}
			req := &pb.WithdrawGrowRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
				SpRev:       rev,
				SliceId:     sliceId,
				GrpId:       grpId,
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.WithdrawGrow(ctx, req)
			}, nil
		})
	flags := cmd.Flags()
	flags.String("slice", "", "slice_id of the group")
	flags.String("grp", "", "grp_id to take back, the slice's newest data group")
	return cmd
}

// spInspectSideCmd is InspectSide: the gateway asks the DN agent that hosts
// the side for the SideInfo of its latest observation, so this reads past
// etcd. --id is a SIDE id here, spelled the same as `cntlr … --id` on purpose
// (dnvctl.md, Conventions) — the RPC, not the flag name, decides what the id
// means.
func spInspectSideCmd() *cobra.Command {
	cmd := leaf("inspect-side",
		"read a side's latest observation from its DN agent (InspectSide)",
		func() (job, error) {
			sideId, err := hexOf("id")
			if err != nil {
				return nil, err
			}
			req := &pb.InspectSideRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
				SideId:      sideId,
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.InspectSide(ctx, req)
			}, nil
		})
	cmd.Flags().String("id", "", "side_id to inspect")
	return cmd
}

// spInspectCmd is InspectStoragePool: the pool's space, each slice's data
// space from the records and, from the primary's report, how much of each
// slice store is in use, with the pool's thin devices summed against its
// data space (architecture.md, Storage pools). It names the pool by the
// global --sp, takes no flag of its own and carries no token, as every read
// does (CT3).
func spInspectCmd() *cobra.Command {
	return leaf("inspect",
		"read a storage pool's space and its slice stores' use from its "+
			"primary (InspectStoragePool)",
		func() (job, error) {
			req := &pb.InspectStoragePoolRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.InspectStoragePool(ctx, req)
			}, nil
		})
}
