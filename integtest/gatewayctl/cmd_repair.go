// The repair half of the driver's subcommand table: repairs
// (architecture.md, Repairs), the forced start of a group, the wipe
// confirmation of a leg the lineage rule holds, and the group's
// operator_in_charge flag.
//
// Every RPC here is SP-scoped, so each subcommand has the shape of
// cmd_vol.go's: `--sp` names the pool, every mutator carries the `--rev`
// token, always sent (a present zero when omitted, GW6's always-stale
// probe), and the readers carry none. `--name` is rep_name, and `--leg` the
// leg force-start-grp starts the group's mirror from, or the leg
// confirm-leg-wipe confirms. abort-repair drives TryToAbortRepair, the
// spelling dnvctl gives the same call (`repair abort`). All are pure etcd
// but finish-repair, inspect-grp, force-start-grp and confirm-leg-wipe,
// whose gateway calls the primary's agent on the way (gateway.md AG1).
package main

import (
	"context"
	"flag"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// setupCreateRepair drives CreateRepair. --bad-legs is the bad_leg_id_list,
// sent as typed so the suite can send a count other than one; the selector
// steers the new leg's DN.
func setupCreateRepair(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	repName := fs.String("name", "", "rep_name")
	var grp hexUint
	fs.Var(&grp, "grp", "grp_id of the group repaired")
	var badLegs idList
	fs.Var(&badLegs, "bad-legs", "bad_leg_id_list, comma-separated")
	dnSelector := dnSelectorFlags(fs)
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.CreateRepair(ctx, &pb.CreateRepairRequest{
			ClusterName:  g.cluster,
			SpName:       *spName,
			SpRev:        &pb.SpRev{Revision: uint64(rev)},
			RepName:      *repName,
			GrpId:        uint64(grp),
			BadLegIdList: badLegs,
			DnSelector:   dnSelector(),
		})
	}
}

// setupFinishRepair drives FinishRepair.
func setupFinishRepair(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	repName := fs.String("name", "", "rep_name")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.FinishRepair(ctx, &pb.FinishRepairRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			RepName:     *repName,
		})
	}
}

// setupCancelRepair drives CancelRepair.
func setupCancelRepair(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	repName := fs.String("name", "", "rep_name")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.CancelRepair(ctx, &pb.CancelRepairRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			RepName:     *repName,
		})
	}
}

// setupAbortRepair drives TryToAbortRepair.
func setupAbortRepair(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	repName := fs.String("name", "", "rep_name")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.TryToAbortRepair(ctx, &pb.TryToAbortRepairRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			RepName:     *repName,
		})
	}
}

// setupGetRepair drives GetRepair. Read-only, no token.
func setupGetRepair(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	repName := fs.String("name", "", "rep_name")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.GetRepair(ctx, &pb.GetRepairRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			RepName:     *repName,
		})
	}
}

// setupListRepairs drives ListRepairs. Read-only, no token, not paged.
func setupListRepairs(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.ListRepairs(ctx, &pb.ListRepairsRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
		})
	}
}

// setupInspectGrp drives InspectGroup. --grp is the group's grp_id; --leg,
// when given, asks for the forced start's dry run from that leg and the legs
// --extra-legs names beside it, passing the refusals --override names
// (overrideList).
func setupInspectGrp(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var grp, leg hexUint
	fs.Var(&grp, "grp", "grp_id of the group")
	fs.Var(&leg, "leg", "leg_id of the dry run's named leg (optional)")
	var extraLegs idList
	fs.Var(&extraLegs, "extra-legs",
		"extra_leg_id_list: further legs the dry run's start is given")
	var overrides overrideList
	fs.Var(&overrides, "override",
		"override_list: older-leg,copy-target or raw numbers")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.InspectGroup(ctx, &pb.InspectGroupRequest{
			ClusterName:    g.cluster,
			SpName:         *spName,
			GrpId:          uint64(grp),
			LegId:          uint64(leg),
			OverrideList:   overrides,
			ExtraLegIdList: extraLegs,
		})
	}
}

// setupForceStartGrp drives ForceStartGroup. --grp is the group's grp_id,
// --leg the leg its mirror starts from and --extra-legs the further legs the
// start is given; --cancel withdraws the group's mark instead and is sent
// with --leg as typed, so the suite can send a leg with a cancel and see it
// refused; --override is the refusals the start passes (overrideList), sent
// as typed.
func setupForceStartGrp(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	var grp, leg hexUint
	fs.Var(&grp, "grp", "grp_id of the group")
	fs.Var(&leg, "leg",
		"leg_id the group's mirror starts from (0 with --cancel)")
	var extraLegs idList
	fs.Var(&extraLegs, "extra-legs",
		"extra_leg_id_list: further legs the start is given")
	cancel := fs.Bool("cancel", false,
		"cancel — withdraw the group's forced-start mark")
	var overrides overrideList
	fs.Var(&overrides, "override",
		"override_list: older-leg,copy-target or raw numbers")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.ForceStartGroup(ctx, &pb.ForceStartGroupRequest{
			ClusterName:    g.cluster,
			SpName:         *spName,
			SpRev:          &pb.SpRev{Revision: uint64(rev)},
			GrpId:          uint64(grp),
			LegId:          uint64(leg),
			Cancel:         *cancel,
			OverrideList:   overrides,
			ExtraLegIdList: extraLegs,
		})
	}
}

// setupConfirmLegWipe drives ConfirmLegWipe: a person's confirmation that
// the leg --leg of the group --grp, which the primary reports held by the
// lineage rule under the forced start --forced-term / --forced-generation,
// may be wiped and added again. Every value is sent as typed, so the suite
// can name a record the primary does not report and see it refused.
func setupConfirmLegWipe(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	var grp, leg, forcedTerm, forcedGeneration hexUint
	fs.Var(&grp, "grp", "grp_id of the group")
	fs.Var(&leg, "leg", "leg_id of the held leg")
	fs.Var(&forcedTerm, "forced-term",
		"forced_term of the forced start the leg is held by")
	fs.Var(&forcedGeneration, "forced-generation",
		"forced_generation of the forced start the leg is held by")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.ConfirmLegWipe(ctx, &pb.ConfirmLegWipeRequest{
			ClusterName:      g.cluster,
			SpName:           *spName,
			SpRev:            &pb.SpRev{Revision: uint64(rev)},
			GrpId:            uint64(grp),
			LegId:            uint64(leg),
			ForcedTerm:       uint64(forcedTerm),
			ForcedGeneration: uint64(forcedGeneration),
		})
	}
}

// setupSetGrpOperatorInCharge drives UpdateGroupOperatorInCharge. --grp is
// the group's grp_id. --operator-in-charge defaults to true, as dnvctl's
// does, because the set is the deliberate act and the clear the undo; the
// clear is written `--operator-in-charge=false`, since parseArgs refuses the
// word a separate `false` would leave.
func setupSetGrpOperatorInCharge(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	var grp hexUint
	fs.Var(&grp, "grp", "grp_id of the group")
	on := fs.Bool("operator-in-charge", true,
		"the value the group's flag takes; write --operator-in-charge=false "+
			"to clear it")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.UpdateGroupOperatorInCharge(ctx,
			&pb.UpdateGroupOperatorInChargeRequest{
				ClusterName:      g.cluster,
				SpName:           *spName,
				SpRev:            &pb.SpRev{Revision: uint64(rev)},
				GrpId:            uint64(grp),
				OperatorInCharge: *on,
			})
	}
}
