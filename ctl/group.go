// group.go is dnvctl.md, `group` — `ctl/group.go`: the four RPCs of a group
// itself, ForceStartGroup, the forced start of the group's mirror,
// UpdateGroupOperatorInCharge, the operator's take-over of the group's repair
// from the sp worker, ConfirmLegWipe, a person's confirmation that a leg the
// lineage rule holds may be wiped, and InspectGroup, the primary's read of
// the group's legs with the forced start's dry run (architecture.md,
// Repairs).
//
// ForceStartGroup writes a mark on the group record that names one leg, and
// any further legs, and re-promotes the pool's primary under a new term; the
// primary then starts the group's mirror from the legs the mark gives, while
// no mirror of the group runs, once per group and term once a call may have
// written (a refusal that wrote nothing is tried again). The mirror keeps
// healthy those legs its newest superblock calls healthy and leaves every
// other leg out, to be brought back from them, so a write only a left-out
// leg holds is lost. The mark is a field of the group record, so `sp get`
// shows it (CT4), and the sp worker clears it once the primary reports the
// forced start at the mark's term (grp_id_to_forced_term), whatever the
// mirror does since. A forced start carries the pool's other standing marks
// to its term (architecture.md, Repairs). A start from an older copy
// restores the group alone, not the pool, whose other groups keep their
// newer state (architecture.md, Known limits).
//
// UpdateGroupOperatorInCharge sets or clears the group's operator_in_charge
// flag. While it is set the sp worker creates no repair of the group, so the
// operator can abort and cancel the worker's repair and run their own while
// the pool's IO goes on (architecture.md, Repairs). The flag is a field of
// the group record too, so `sp get` shows it as it shows the mark (CT4).
//
// The identity flag is `--grp`, the group's grp_id, and the leg is `--leg`,
// both read through hexOf like every id (CT8). `group force-start` and
// `group confirm-wipe` keep their RPC's verb, and
// `group set-operator-in-charge` is the `set-` leaf of an update RPC
// (dnvctl.md, Conventions).
package ctl

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// groupOverrideWords are the words of --override, each naming one kind of
// forced-start refusal the start passes: a leg the start leaves out that is
// newer than every leg it is given, and a given leg that is the new leg of
// the group's open repair or migration.
var groupOverrideWords = map[string]pb.ForcedStartOverride{
	"older-leg":   pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
	"copy-target": pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET,
}

// groupOverridesOf is --override, a comma-split list of groupOverrideWords
// sent as override_list in the order typed. An empty flag is an empty list;
// an item that is no word, an empty one included, is a usage error (exit 2,
// CT5): the flag has no number form, so a kind the enum does not declare
// cannot be typed here, the one exception to CT8's forwarding of unknown
// enum numbers. A word typed twice is sent twice, for the gateway to refuse
// (CT8).
func groupOverridesOf() ([]pb.ForcedStartOverride, error) {
	raw := strOf("override")
	if raw == "" {
		return nil, nil
	}
	var out []pb.ForcedStartOverride
	for _, item := range strings.Split(raw, ",") {
		override, ok := groupOverrideWords[strings.TrimSpace(item)]
		if !ok {
			return nil, fmt.Errorf("invalid --override %q: want a comma "+
				"list of older-leg and copy-target", item)
		}
		out = append(out, override)
	}
	return out, nil
}

// groupOverrideHelp is the help of --override on both leaves.
const groupOverrideHelp = "comma list of the forced-start refusals to " +
	"pass, override_list: older-leg, a leg the start leaves out holds a " +
	"newer superblock than every leg it is given, or cannot be read and " +
	"was healthy while a given leg was out, so writes acknowledged on it " +
	"are lost; copy-target, a leg the start is given is the new leg of the " +
	"group's open repair or migration, whose copy may not have ended. A " +
	"start passes only the kinds named"

// groupExtraLegsHelp is the help of --extra-legs on both leaves.
const groupExtraLegsHelp = "comma-separated extra_leg_id_list, the further " +
	"legs the start is given beside --leg (each in decimal, or in hex " +
	"after 0x; empty for a start from --leg alone)"

// registerGroup adds the `group` noun to the root. The three writes carry an
// `sp_rev` token when --rev is given (CT3); the inspect, a read, carries
// none.
func registerGroup(root *cobra.Command) {
	root.AddCommand(group(
		"group",
		"groups — the mirrors of legs a pool's slices hold "+
			"(architecture.md, Repairs)",
		groupForceStartCmd(),
		groupSetOperatorInChargeCmd(),
		groupConfirmWipeCmd(),
		groupInspectCmd(),
	))
}

// groupInspectCmd is InspectGroup: the group's primary reads the superblock
// of each leg the group keeps, beside the group's mirror as it runs there,
// and the reply adds each leg's row and health, so an operator can choose
// the legs of a forced start; with --leg the reply also says what a forced
// start from that leg and the legs of --extra-legs would do, passing the
// refusals --override names as `group force-start --override` would, lists
// every refusal an override passes that the start meets, and runs nothing
// (the dry run). It writes nothing and recommends no leg. dnvctl checks
// nothing but the words of --override (CT8).
func groupInspectCmd() *cobra.Command {
	cmd := leaf(
		"inspect",
		"InspectGroup: read every leg's superblock of a group through its "+
			"primary; with --leg, say what a forced start from that leg "+
			"would do, running nothing",
		func() (job, error) {
			grpId, err := hexOf("grp")
			if err != nil {
				return nil, err
			}
			legId, err := hexOf("leg")
			if err != nil {
				return nil, err
			}
			extraLegIds, err := idListOf("extra-legs")
			if err != nil {
				return nil, err
			}
			overrides, err := groupOverridesOf()
			if err != nil {
				return nil, err
			}
			req := &pb.InspectGroupRequest{
				ClusterName:    clusterOf(),
				SpName:         spOf(),
				GrpId:          grpId,
				LegId:          legId,
				OverrideList:   overrides,
				ExtraLegIdList: extraLegIds,
			}
			return func(
				ctx context.Context, client pb.GatewayClient,
			) (any, error) {
				return client.InspectGroup(ctx, req)
			}, nil
		})
	flags := cmd.Flags()
	flags.String("grp", "", "grp_id of the group (decimal, or hex after 0x)")
	flags.String("leg", "",
		"leg_id of the leg a forced start would start from; the dry run "+
			"(decimal, or hex after 0x; none for the read alone)")
	flags.String("extra-legs", "", "the dry run's "+groupExtraLegsHelp)
	flags.String("override", "", "the dry run's "+groupOverrideHelp)
	return cmd
}

// groupForceStartCmd is ForceStartGroup.
//
// --grp is the group, which the gateway looks up among the slices, as it
// does a repair's, so the leaf takes no parent. --leg is the named leg the
// mirror starts from and --extra-legs the further legs the start is given:
// legs of the group's leg list, or the new leg of its open repair or
// migration, as the gateway's refusal says. --cancel withdraws the group's
// mark instead of writing one. --override names the refusals the start
// passes, each by its word (groupOverrideWords). A start passes a refusal
// only when its word is named, so an override given for one passes no
// other. dnvctl checks the words alone and none of the pairings: a
// --cancel with a non-zero --leg, with --extra-legs or with --override, a
// word or a leg typed twice and a write with no --leg are forwarded, and the
// gateway refuses them (CT8).
//
// The forced start loses every write that only a leg it leaves out holds,
// and dnvctl asks for no confirmation: the leaf's name and its help say so,
// as a delete leaf's do, and the help says that a start from an older copy
// restores the group alone.
func groupForceStartCmd() *cobra.Command {
	cmd := leaf(
		"force-start",
		"ForceStartGroup: start a group's mirror from the named leg and "+
			"the legs --extra-legs adds, under a new term of the pool; "+
			"every leg the start leaves out is brought back from them and "+
			"loses the writes only it holds; a start from an older copy "+
			"restores this group alone, not the pool",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			grpId, err := hexOf("grp")
			if err != nil {
				return nil, err
			}
			legId, err := hexOf("leg")
			if err != nil {
				return nil, err
			}
			extraLegIds, err := idListOf("extra-legs")
			if err != nil {
				return nil, err
			}
			overrides, err := groupOverridesOf()
			if err != nil {
				return nil, err
			}
			req := &pb.ForceStartGroupRequest{
				ClusterName:    clusterOf(),
				SpName:         spOf(),
				SpRev:          rev,
				GrpId:          grpId,
				LegId:          legId,
				Cancel:         boolOf("cancel"),
				OverrideList:   overrides,
				ExtraLegIdList: extraLegIds,
			}
			return func(
				ctx context.Context, client pb.GatewayClient,
			) (any, error) {
				return client.ForceStartGroup(ctx, req)
			}, nil
		})
	flags := cmd.Flags()
	flags.String("grp", "",
		"grp_id of the group started (decimal, or hex after 0x)")
	flags.String("leg", "",
		"leg_id of the named leg the mirror starts from (decimal, or hex "+
			"after 0x; none with --cancel)")
	flags.String("extra-legs", "", groupExtraLegsHelp)
	flags.Bool("cancel", false,
		"withdraw the group's forced-start mark instead of writing one")
	flags.String("override", "", groupOverrideHelp)
	return cmd
}

// groupConfirmWipeCmd is ConfirmLegWipe: a person's confirmation that the
// leg --leg names, which the lineage rule holds out of the group's mirror,
// may be wiped. --forced-term and --forced-generation are the forced-start
// record its superblock carries, as the primary reports the leg held
// (`group inspect`, `cntlr inspect`); the gateway refuses a confirmation
// that does not match that report. With it the primary removes the leg and
// adds it again with a wipe, so what the leg holds is overwritten by a full
// copy. dnvctl checks nothing (CT8).
func groupConfirmWipeCmd() *cobra.Command {
	cmd := leaf(
		"confirm-wipe",
		"ConfirmLegWipe: confirm that a leg the lineage rule holds may be "+
			"wiped and copied again whole; what the leg holds is lost",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			grpId, err := hexOf("grp")
			if err != nil {
				return nil, err
			}
			legId, err := hexOf("leg")
			if err != nil {
				return nil, err
			}
			req := &pb.ConfirmLegWipeRequest{
				ClusterName:      clusterOf(),
				SpName:           spOf(),
				SpRev:            rev,
				GrpId:            grpId,
				LegId:            legId,
				ForcedTerm:       u64Of("forced-term"),
				ForcedGeneration: u64Of("forced-generation"),
			}
			return func(
				ctx context.Context, client pb.GatewayClient,
			) (any, error) {
				return client.ConfirmLegWipe(ctx, req)
			}, nil
		})
	flags := cmd.Flags()
	flags.String("grp", "",
		"grp_id of the leg's group (decimal, or hex after 0x)")
	flags.String("leg", "",
		"leg_id of the held leg (decimal, or hex after 0x)")
	flags.Uint64("forced-term", 0,
		"forced_term of the forced-start record the leg is held by")
	flags.Uint64("forced-generation", 0,
		"forced_generation of the forced-start record the leg is held by")
	return cmd
}

// groupSetOperatorInChargeCmd is UpdateGroupOperatorInCharge.
//
// --grp is the group, looked up as the forced start's is, so the leaf takes
// no parent. --operator-in-charge defaults to TRUE (dnvctl.md, `group` —
// `ctl/group.go`): taking the group over is the deliberate act and giving it
// back is the undo, the reverse of `cntlr set-enabled`, whose default true is
// the undo. Giving the group back is written --operator-in-charge=false;
// --operator-in-charge false would leave `false` as a positional argument,
// which cobra.NoArgs rejects, so the trap fails loudly rather than setting
// the flag (dnvctl.md, Conventions).
//
// The leaf sends the value given, never a toggle: re-sending the stored value
// is the gateway's no-write. dnvctl checks nothing (CT8): an unknown group
// reaches the gateway, which refuses it.
func groupSetOperatorInChargeCmd() *cobra.Command {
	cmd := leaf(
		"set-operator-in-charge",
		"UpdateGroupOperatorInCharge: set or clear a group's "+
			"operator-in-charge flag; while it is set the sp worker creates "+
			"no repair of the group, and failover and every other reaction "+
			"go on",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			grpId, err := hexOf("grp")
			if err != nil {
				return nil, err
			}
			req := &pb.UpdateGroupOperatorInChargeRequest{
				ClusterName:      clusterOf(),
				SpName:           spOf(),
				SpRev:            rev,
				GrpId:            grpId,
				OperatorInCharge: boolOf("operator-in-charge"),
			}
			return func(
				ctx context.Context, client pb.GatewayClient,
			) (any, error) {
				return client.UpdateGroupOperatorInCharge(ctx, req)
			}, nil
		})
	flags := cmd.Flags()
	flags.String("grp", "",
		"grp_id of the group taken over or given back (decimal, or hex "+
			"after 0x)")
	flags.Bool("operator-in-charge", true,
		"the new operator_in_charge flag; write --operator-in-charge=false "+
			"to give the group back to the sp worker")
	return cmd
}
