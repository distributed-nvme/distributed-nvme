// migr.go is dnvctl.md, `migr` — `ctl/migr.go`: the four RPCs of a
// migration, the move of one leg of a group to another DN inside an SP
// (architecture.md, Migrations). The gateway gives the migration a new leg
// with its side on another DN, the primary replaces the moved leg by the new
// one in the group's mirror, copying the data through the primary, and the
// operator ends the migration by committing it once the copy is whole
// (finish) or by abandoning it (cancel).
package ctl

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// registerMigr adds the `migr` group to the root. Identity is the
// group-uniform `--name`; `sp_name`/`cluster_name` come from the global
// flags on all four.
func registerMigr(root *cobra.Command) {
	root.AddCommand(group(
		"migr",
		"migrations — move one leg of a group to another disk node "+
			"(architecture.md, Migrations)",
		migrCreateCmd(),
		migrFinishCmd(),
		migrCancelCmd(),
		migrGetCmd(),
	))
}

// migrCreateCmd is CreateMigration.
//
// --src-side names the side of the leg being moved AWAY; the new leg and its
// side are allocated by the gateway, so the only placement input is the
// optional --dn-black / --dn-white selector (nil when both are empty). The
// reply names the new leg.
func migrCreateCmd() *cobra.Command {
	cmd := leaf(
		"create",
		"CreateMigration: start moving a leg onto a new disk node",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			srcSideId, err := hexOf("src-side")
			if err != nil {
				return nil, err
			}
			req := &pb.CreateMigrationRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
				SpRev:       rev,
				MigrName:    strOf("name"),
				SrcSideId:   srcSideId,
				DnSelector:  selectorOf("dn"),
			}
			return func(
				ctx context.Context, client pb.GatewayClient,
			) (any, error) {
				return client.CreateMigration(ctx, req)
			}, nil
		})
	flags := cmd.Flags()
	flags.String("name", "", "migr_name")
	flags.String("src-side", "",
		"src_side_id, the side of the leg being moved away (decimal, or "+
			"hex after 0x)")
	selectorFlags(flags, "dn")
	return cmd
}

// migrFinishCmd is FinishMigration, the commit: the new leg takes the moved
// leg's place and the moved leg's side is freed. The gateway takes only a
// migration whose copy is whole, the new leg a healthy member of the mirror
// and the moved leg gone from it; any other is its FAILED_PRECONDITION
// (CT8). There is no forced finish.
func migrFinishCmd() *cobra.Command {
	cmd := leaf(
		"finish",
		"FinishMigration: put the new leg in the moved leg's place once "+
			"the copy is whole",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			req := &pb.FinishMigrationRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
				SpRev:       rev,
				MigrName:    strOf("name"),
			}
			return func(
				ctx context.Context, client pb.GatewayClient,
			) (any, error) {
				return client.FinishMigration(ctx, req)
			}, nil
		})
	cmd.Flags().String("name", "", "migr_name")
	return cmd
}

// migrCancelCmd is CancelMigration. On a migration that copies, it sets the
// abort flag: the primary takes the new leg out of the mirror while it
// fills, or keeps it when the copy has already made it healthy, and the
// migration then ends whole, for `migr finish`. On an aborted migration it
// deletes the record and frees the new leg's side. A whole migration is
// refused (architecture.md, Migrations). `migr get` shows the state.
//
// --force sends force: a migration that copies while its group's mirror
// does not run on the primary is ended at once, its new leg's side freed
// with no word from the mirror, and the reply's loss states the risk the
// gateway let through. The gateway decides from the primary's report; the
// tool checks nothing itself (CT8).
func migrCancelCmd() *cobra.Command {
	cmd := leaf(
		"cancel",
		"CancelMigration: abort a migration that copies, or drop an "+
			"aborted one",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			req := &pb.CancelMigrationRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
				SpRev:       rev,
				MigrName:    strOf("name"),
				Force:       boolOf("force"),
			}
			return func(
				ctx context.Context, client pb.GatewayClient,
			) (any, error) {
				return client.CancelMigration(ctx, req)
			}, nil
		})
	flags := cmd.Flags()
	flags.String("name", "", "migr_name")
	flags.Bool("force", false,
		"force — end a migration that copies while its group's mirror "+
			"does not run: its new leg's side is freed, and the new leg "+
			"may hold the only whole copy of the group")
	return cmd
}

// migrGetCmd is GetMigration, a read: no token, so a typed --rev is a usage
// error here (CT3). The reply carries the record as stored, its state
// included (CT4), and the group's mirror as the primary's latest report
// reads it, whose slots show the new leg's fill.
func migrGetCmd() *cobra.Command {
	cmd := leaf(
		"get",
		"GetMigration: read one migration record and its fill",
		func() (job, error) {
			req := &pb.GetMigrationRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
				MigrName:    strOf("name"),
			}
			return func(
				ctx context.Context, client pb.GatewayClient,
			) (any, error) {
				return client.GetMigration(ctx, req)
			}, nil
		})
	cmd.Flags().String("name", "", "migr_name")
	return cmd
}
