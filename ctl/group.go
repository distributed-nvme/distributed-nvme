// group.go is dnvctl.md, `group` — `ctl/group.go`: the three RPCs of a raid1
// group itself, ForceStartGroup, the forced start of the group's array,
// UpdateGroupOperatorInCharge, the operator's take-over of the group's repair
// from the sp worker, and InspectGroup, the primary's read of the group's
// members with the forced start's dry run (architecture.md, Repairs).
//
// ForceStartGroup writes a mark on the group record that names one leg, and
// the group's primary starts the array from that leg alone while the group's
// array does not run (a running array makes the mark wait): it stops an array
// that exists but does not run, zeroes the md superblock of every other leg
// the forced start keeps (the legs of its leg list, and the new leg of its
// open repair unless that repair is CREATED with its abort flag set), that
// repair's bad leg excepted, and md copies each of them whole from the named
// leg (architecture.md, Repair, Forced start). The mark is a field of the
// group record, so `sp get` shows a slice group's and `clone get` a clone meta
// group's (CT4); the sp worker clears it once the primary reports that it
// acted on the mark and that the array runs with a member in sync on a leg
// whose own row reads OK (dnv-worker.md AR13). A start from an older copy restores the group alone,
// not the pool, whose other groups keep their newer state
// (architecture.md, Known limits).
//
// UpdateGroupOperatorInCharge sets or clears the group's operator_in_charge
// flag. While it is set the sp worker creates no repair of the group, so the
// operator can abort and cancel the worker's repair and run their own while
// the pool's IO goes on (architecture.md, Repairs). The flag is a field of
// the group record too, so `sp get` and `clone get` show it as they show the
// mark (CT4).
//
// The identity flag is `--grp`, the group's grp_id, and the leg is `--leg`,
// both read through hexOf like every id (CT8). `group force-start` keeps its
// RPC's verb, and `group set-operator-in-charge` is the `set-` leaf of an
// update RPC (dnvctl.md, Conventions).
package ctl

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// groupOverrideWords are the words of --override, each naming one kind of
// forced-start refusal the start passes (cnagent.md CN12): an older named
// leg, a bad-block list on the named leg, a named new leg of the open repair
// that carries one, and a partial taken-back leg.
var groupOverrideWords = map[string]pb.ForcedStartOverride{
	"older-leg":   pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
	"bad-blocks":  pb.ForcedStartOverride_FORCED_START_OVERRIDE_BAD_BLOCKS,
	"partial":     pb.ForcedStartOverride_FORCED_START_OVERRIDE_PARTIAL,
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
				"list of older-leg, bad-blocks, partial and copy-target", item)
		}
		out = append(out, override)
	}
	return out, nil
}

// groupOverrideHelp is the help of --override on both leaves.
const groupOverrideHelp = "comma list of the forced-start refusals to " +
	"pass, override_list: older-leg, a member the start overwrites, or the " +
	"open repair's bad leg, which it leaves out of the array, holds a " +
	"higher md change count of the same array, so newer data, which is " +
	"lost or left out; bad-blocks, the named leg carries a bad-block list, " +
	"which the start drops, so md serves the listed regions as written; " +
	"partial, the named leg is a taken-back leg md once wrote onto; " +
	"copy-target, the named leg is a new leg of the open repair, which md " +
	"copies onto, and carries a bad-block list, which can name regions md " +
	"never copied (such a start needs bad-blocks too). A start passes only " +
	"the kinds named"

// registerGroup adds the `group` noun to the root. The two writes carry an
// `sp_rev` token when --rev is given (CT3); the inspect, a read, carries
// none.
func registerGroup(root *cobra.Command) {
	root.AddCommand(group(
		"group",
		"groups — the groups of legs a pool's slices and clones hold "+
			"(architecture.md, Repairs)",
		groupForceStartCmd(),
		groupSetOperatorInChargeCmd(),
		groupInspectCmd(),
	))
}

// groupInspectCmd is InspectGroup: the group's primary reads each member
// the group keeps — its md superblock, md's view of it, its leg's row and
// health — so an operator can choose the leg of a forced start; with --leg
// the reply also says what a forced start from that leg would do, passing
// the refusals --override names as `group force-start --override` would,
// lists every refusal an override passes that the start meets, and runs
// nothing (the dry run). It writes nothing and recommends no leg. dnvctl
// checks nothing but the words of --override (CT8).
func groupInspectCmd() *cobra.Command {
	cmd := leaf(
		"inspect",
		"InspectGroup: read every member of a raid1 group through its "+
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
			overrides, err := groupOverridesOf()
			if err != nil {
				return nil, err
			}
			req := &pb.InspectGroupRequest{
				ClusterName:  clusterOf(),
				SpName:       spOf(),
				GrpId:        grpId,
				LegId:        legId,
				OverrideList: overrides,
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
	flags.String("override", "", "the dry run's "+groupOverrideHelp)
	return cmd
}

// groupForceStartCmd is ForceStartGroup.
//
// --grp is the group, which the gateway looks up among the slices and then
// the clones, as it does a repair's, so the leaf takes no parent. --leg is
// the leg the array starts from: a leg of the group's leg list other than
// the bad leg of a started repair, or the new leg of its open repair while
// that repair is created or started, as the gateway's refusal says. --cancel withdraws the group's mark instead of
// writing one. --override names the refusals the start passes, each by its
// word (groupOverrideWords): older-leg, a named leg whose md change count is
// below that of a full member of the same array the start would zero, or of
// the open repair's bad leg, which the start leaves out of the array;
// bad-blocks, a named leg that carries a bad-block list, which the start
// drops (cnagent.md CN12); copy-target, a named new leg of the open repair
// that carries one, which so needs bad-blocks too; partial, a taken-back leg
// that carries the partial mark (architecture.md, Retired legs). A start passes a refusal
// only when its word is named, so an override given for one passes no
// other. dnvctl checks the words alone and none of the pairings: a
// --cancel with a non-zero --leg or with --override, a word typed twice and
// a write with no --leg are forwarded, and the gateway refuses them (CT8).
//
// The forced start destroys what every other leg the forced start keeps
// holds, an open repair's bad leg excepted, and dnvctl asks for no
// confirmation: the leaf's name and its help say so, as a delete leaf's do,
// and the help names both kinds of leg it overwrites and that a start from
// an older copy restores the group alone.
func groupForceStartCmd() *cobra.Command {
	cmd := leaf(
		"force-start",
		"ForceStartGroup: start a group's array from one leg alone; every "+
			"other leg the forced start keeps (a leg of its leg list, or the "+
			"new leg of its open repair unless that repair is created with "+
			"its abort flag set), the open repair's bad leg excepted, loses "+
			"its md superblock and is overwritten by a full copy; a start "+
			"from an older copy restores this group alone, not the pool",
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
			overrides, err := groupOverridesOf()
			if err != nil {
				return nil, err
			}
			req := &pb.ForceStartGroupRequest{
				ClusterName:  clusterOf(),
				SpName:       spOf(),
				SpRev:        rev,
				GrpId:        grpId,
				LegId:        legId,
				Cancel:       boolOf("cancel"),
				OverrideList: overrides,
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
		"leg_id of the leg the array starts from alone (decimal, or hex "+
			"after 0x; none with --cancel)")
	flags.Bool("cancel", false,
		"withdraw the group's forced-start mark instead of writing one")
	flags.String("override", "", groupOverrideHelp)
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
// is the gateway's no-write. dnvctl checks nothing (CT8): a RedundNone pool,
// an unknown group or a clone being deleted reach the gateway, which refuses
// them.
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
