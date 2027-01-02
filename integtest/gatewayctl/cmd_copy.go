// The copy half of the driver's subcommand table: clones, migrations and the
// bitmap read (architecture.md, Clones, Migrations and Bitmap reads).
//
// Everything here is SP-scoped, so every mutator carries the SP's revision
// token as `--rev` and every reader carries none — the read RPCs take no token
// at all (gateway.md GW6). `--rev 0` is a legal, deliberate
// value: a zero token is the "I did not read first" case the B4 stage sends on
// purpose, so no subcommand of this file second-guesses it.
//
// The bitmap read is the one place where a job returns something other
// than its reply message: protojson would print the `bitmap` bytes as base64,
// and this driver prints bitmaps as hex, so it returns a plain map that
// resultToAny passes through untouched.
package main

import (
	"context"
	"encoding/hex"
	"flag"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Shared flag shapes of this group
// ---------------------------------------------------------------------------

// hydrateConfFlags registers CreateClone's two hydration knobs and returns
// their accessor. An untouched pair sends NO HydrateConf at all rather than
// an empty one, the same "not given" convention trConfFlags uses: an absent
// conf asks for the defaults (CreateCloneRequest.hydrate_conf), so the
// record the script then reads back through get-clone holds what the
// gateway made of exactly what the caller asked for.
func hydrateConfFlags(fs *flag.FlagSet) func() *pb.HydrateConf {
	batch := fs.Uint("hydrate-batch", 0,
		"hydrate_conf.batch, clusters per copy call (0 = not given)")
	pauseMs := fs.Uint("hydrate-pause-ms", 0,
		"hydrate_conf.pause_ms, milliseconds between two copy calls "+
			"(0 = not given)")
	return func() *pb.HydrateConf {
		if *batch == 0 && *pauseMs == 0 {
			return nil
		}
		return &pb.HydrateConf{
			Batch:   uint32(*batch),
			PauseMs: uint32(*pauseMs),
		}
	}
}

// dnSelectorFlags registers the NodeSelector of the two RPCs that allocate a
// fresh DN side — CreateMigration's destination and CreateRepair's fresh new
// leg — and returns their accessor. Both lists are comma-separated addr:port
// lists (architecture.md, Finding DN candidates). An entirely empty selector
// is sent as nil, so "no preference" and "an empty black list" stay the same
// request the gateway's own callers make.
func dnSelectorFlags(fs *flag.FlagSet) func() *pb.NodeSelector {
	var black, white stringList
	fs.Var(&black, "dn-black",
		"dn_selector.black_list, comma-separated addr:port")
	fs.Var(&white, "dn-white",
		"dn_selector.white_list, comma-separated addr:port")
	return func() *pb.NodeSelector {
		if len(black) == 0 && len(white) == 0 {
			return nil
		}
		return &pb.NodeSelector{BlackList: black, WhiteList: white}
	}
}

// bitmapArg turns a --bm-hex value into the bytes the AppendCloneBitmap request
// carries.
//
// An empty value is deliberately NOT a driver error. parseHexBitmap refuses
// it, but "bitmap must not be empty" is a refusal the gateway owns
// (validateBitmap), so an empty --bm-hex travels to the gateway as an empty
// bitmap and comes back as INVALID_ARGUMENT from there; no suite stage sends
// one, and TestValidateBitmap pins that refusal. Anything else that fails to
// decode is a mistake in the script itself and is a usage error.
func bitmapArg(spec string) []byte {
	bitmap, err := parseHexBitmap(spec)
	if err == nil {
		return bitmap
	}
	if strings.TrimPrefix(strings.TrimSpace(spec), "0x") != "" {
		usageDie("--bm-hex %q: %v", spec, err)
	}
	return nil
}

// hexBitmapResult reshapes a bitmap reply for the script, which gets bitmaps
// printed as hex. protojson renders a bytes field as base64, which is not
// what the assertions quote, so the read returns this plain map instead of
// its reply message; resultToAny prints a non-proto result as it is.
// byte_cnt travels with it so a length assertion needs no jq string
// arithmetic.
func hexBitmapResult(bitmap []byte) map[string]any {
	return map[string]any{
		"bitmap_hex": hex.EncodeToString(bitmap),
		"byte_cnt":   len(bitmap),
	}
}

// ---------------------------------------------------------------------------
// clone (architecture.md, Clones)
// ---------------------------------------------------------------------------

// setupCreateClone drives CreateClone: it names one thin device of this SP as
// the destination of a clone whose source is a namespace somewhere else.
//
// The source geometry flags are separate because the gateway checks each of
// them on its own (validateCloneGeometry): --src-slices is the source SP's
// slice count, --src-stripe its stripe unit and --src-cluster its store's
// cluster size, the bytes one bit of the has-data bitmap covers. Case S
// stage 13 sends the slice count at its ceiling, the widest stripe unit whose
// row stays within the bound and the default store cluster, after a stripe
// unit of twice that width, which the gateway refuses;
// TestValidateCloneGeometry pins the other refusals.
//
// The source transport is registered through trConfFlags under the `src-`
// prefix and becomes the single entry of the repeated src_tr_conf. When all
// four parts are given as empty strings the accessor returns nil and the
// request carries an EMPTY list, which the gateway refuses ("src_tr_conf must
// not be empty"); no suite stage sends one, and TestValidateTrConfList pins
// that refusal.
func setupCreateClone(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	cloneName := fs.String("name", "", "clone_name")
	dstTd := fs.String("dst-td", "", "dst_td_name, the destination thin device")
	srcNqn := fs.String("src-nqn", "", "src_nqn")
	srcIdx := fs.Uint("src-idx", 0, "src_ns_idx")
	srcSlices := fs.Uint("src-slices", 0, "src_slice_cnt")
	srcStripe := fs.Uint64("src-stripe", 0, "src_stripe_unit in bytes")
	srcCluster := fs.Uint64("src-cluster", 0, "src_cluster_size in bytes")
	srcTrConf := trConfFlags(fs, "src-", "tcp", "ipv4", "127.0.0.1", "4420")
	autoResume := fs.Bool("auto-resume", false,
		"auto_resume — let the destination's namespaces serve while the "+
			"copy runs, even while stored suspended or named by an "+
			"auto_suspend transfer")
	hydrateConf := hydrateConfFlags(fs)
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		var trConfList []*pb.NvmeTrConf
		if conf := srcTrConf(); conf != nil {
			trConfList = append(trConfList, conf)
		}
		return client.CreateClone(ctx, &pb.CreateCloneRequest{
			ClusterName:    g.cluster,
			SpName:         *spName,
			SpRev:          &pb.SpRev{Revision: uint64(rev)},
			CloneName:      *cloneName,
			SrcTrConf:      trConfList,
			SrcNqn:         *srcNqn,
			SrcNsIdx:       uint32(*srcIdx),
			SrcSliceCnt:    uint32(*srcSlices),
			SrcStripeUnit:  *srcStripe,
			SrcClusterSize: *srcCluster,
			DstTdName:      *dstTd,
			HydrateConf:    hydrateConf(),
			AutoResume:     *autoResume,
		})
	}
}

// setupDeleteClone drives DeleteClone, the two-phase RPC of AG4.
//
// --force is the whole point of the subcommand: without it the gateway must
// PROVE from the primary's CN that the clone is detached before it removes
// the clone, and an unreachable agent is a refusal rather than a pass; with
// it the proof is skipped, which is how case S stage 13 abandons a clone
// whose source never existed.
func setupDeleteClone(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	cloneName := fs.String("name", "", "clone_name")
	force := fs.Bool("force", false,
		"force — skip the \"clone detached\" proof on the primary's CN")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.DeleteClone(ctx, &pb.DeleteCloneRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			CloneName:   *cloneName,
			Force:       *force,
		})
	}
}

// setupGetClone drives GetClone. It is a pure read, so it carries no token.
func setupGetClone(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	cloneName := fs.String("name", "", "clone_name")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.GetClone(ctx, &pb.GetCloneRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			CloneName:   *cloneName,
		})
	}
}

// setupSetCloneTr drives UpdateCloneTrConf, the RPC that re-points a stored
// clone at a moved source. The transport flags are the same `src-` prefixed
// set CreateClone registers, so the same spelling that created a clone
// updates it, and an all-empty set again sends an empty list, which the
// gateway refuses ("src_tr_conf must not be empty"); no suite stage sends
// one, and TestValidateTrConfList pins that refusal.
func setupSetCloneTr(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	cloneName := fs.String("name", "", "clone_name")
	srcTrConf := trConfFlags(fs, "src-", "tcp", "ipv4", "127.0.0.1", "4420")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		var trConfList []*pb.NvmeTrConf
		if conf := srcTrConf(); conf != nil {
			trConfList = append(trConfList, conf)
		}
		return client.UpdateCloneTrConf(ctx, &pb.UpdateCloneTrConfRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			CloneName:   *cloneName,
			SrcTrConf:   trConfList,
		})
	}
}

// setupAppendCloneBm drives AppendCloneBitmap: it appends bytes to ONE chunk of
// the source's allocation bitmap, which the primary uses to skip regions the
// source never allocated.
//
// A chunk is addressed by the PAIR --src-slice-idx / --bm-idx: chunk (s, b)
// holds the bytes at offset b*CloneBmChunkBytes of source slice s's bitmap, so
// --bm-idx is the chunk's fixed position WITHIN that one slice and says nothing
// about any other slice. The Clone record carries no chunk count at all — how
// many chunks a clone holds is how many chunk keys it has — which is why
// case S stage 13 asserts the three PAIRS it sent rather than any number on the
// record. --offset, sent only when given, places the page inside its chunk.
func setupAppendCloneBm(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	cloneName := fs.String("name", "", "clone_name")
	srcSliceIdx := fs.Uint("src-slice-idx", 0,
		"src_slice_idx the chunk describes")
	bmIdx := fs.Uint("bm-idx", 0,
		"bm_idx, the chunk's index within that slice's bitmap")
	bmHex := fs.String("bm-hex", "",
		"bitmap as hex; empty sends an empty bitmap on purpose")
	var offset optUint32
	fs.Var(&offset, "offset",
		"the page's byte offset in the chunk; sent only when given")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.AppendCloneBitmap(ctx, &pb.AppendCloneBitmapRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			CloneName:   *cloneName,
			SrcSliceIdx: uint32(*srcSliceIdx),
			BmIdx:       uint32(*bmIdx),
			Bitmap:      bitmapArg(*bmHex),
			Offset:      offset.ptr,
		})
	}
}

// ---------------------------------------------------------------------------
// migration (architecture.md, Migrations)
// ---------------------------------------------------------------------------

// setupCreateMigr drives CreateMigration: it gives the group of one leg a
// new leg on a different DN, which the primary's mirror fills and puts in
// the moved leg's place.
//
// --src-side names the side being moved AWAY from; the new leg's side is
// allocated by the gateway, which is why the only placement input is the
// optional --dn-black / --dn-white selector.
func setupCreateMigr(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	migrName := fs.String("name", "", "migr_name")
	var srcSide hexUint
	fs.Var(&srcSide, "src-side", "src_side_id, the side being moved away from")
	dnSelector := dnSelectorFlags(fs)
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.CreateMigration(ctx, &pb.CreateMigrationRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			MigrName:    *migrName,
			SrcSideId:   uint64(srcSide),
			DnSelector:  dnSelector(),
		})
	}
}

// setupFinishMigr drives FinishMigration, the commit of a WHOLE migration:
// the new leg takes the moved leg's place and the moved leg's side is freed.
func setupFinishMigr(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	migrName := fs.String("name", "", "migr_name")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.FinishMigration(ctx, &pb.FinishMigrationRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			MigrName:    *migrName,
		})
	}
}

// setupCancelMigr drives CancelMigration, the abort in two steps: on a
// COPYING migration it sets the abort flag, on an ABORTED one it deletes the
// record and frees the new leg's side (CancelMigrationRequest). --force is
// sent as typed: the forced cancel ends a COPYING migration whose group's
// mirror does not run, and the reply carries its loss.
func setupCancelMigr(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	var rev hexUint
	fs.Var(&rev, "rev", "sp_rev token")
	migrName := fs.String("name", "", "migr_name")
	force := fs.Bool("force", false,
		"force: end a COPYING migration whose group's mirror does not run")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.CancelMigration(ctx, &pb.CancelMigrationRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			SpRev:       &pb.SpRev{Revision: uint64(rev)},
			MigrName:    *migrName,
			Force:       *force,
		})
	}
}

// setupGetMigr drives GetMigration. A pure read, so no token.
func setupGetMigr(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	migrName := fs.String("name", "", "migr_name")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		return client.GetMigration(ctx, &pb.GetMigrationRequest{
			ClusterName: g.cluster,
			SpName:      *spName,
			MigrName:    *migrName,
		})
	}
}

// ---------------------------------------------------------------------------
// bitmap reads (architecture.md, Bitmap reads)
// ---------------------------------------------------------------------------

// setupGetTdBm drives GetThinDeviceBitmap: the has-data bitmap of one slice
// of one thin device, one bit per store cluster, read on the primary cntlr's
// CN. It is read-only and takes no token.
//
// --start and --cnt are the paging window in clusters; both default to zero,
// which asks the CP for the whole slice. The reply is reshaped into the hex
// map of hexBitmapResult instead of being printed as protojson base64.
func setupGetTdBm(fs *flag.FlagSet) job {
	spName := fs.String("sp", "", "sp_name")
	tdName := fs.String("td", "", "td_name")
	sliceIdx := fs.Uint("slice-idx", 0, "slice_idx within the thin device")
	start := fs.Uint64("start", 0, "start_cluster of the window (0 = from 0)")
	cnt := fs.Uint64("cnt", 0, "cluster_cnt of the window (0 = all)")
	return func(
		ctx context.Context,
		client pb.GatewayClient,
		g *globals,
	) (any, error) {
		reply, err := client.GetThinDeviceBitmap(
			ctx, &pb.GetThinDeviceBitmapRequest{
				ClusterName:  g.cluster,
				SpName:       *spName,
				TdName:       *tdName,
				SliceIdx:     uint32(*sliceIdx),
				StartCluster: *start,
				ClusterCnt:   *cnt,
			})
		if err != nil {
			return nil, err
		}
		return hexBitmapResult(reply.GetBitmap()), nil
	}
}
