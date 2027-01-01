package gateway

import (
	"context"
	"fmt"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is architecture.md, Migrations / gateway.md, Migrations: the four
// RPCs that move one leg of a group to another disk node while the volume
// keeps serving (architecture.md, Migration).
//
// A migration is a repair of a healthy leg: it carries a new leg, with its
// own leg id and its one side on the destination disk node, which the
// primary puts in the old leg's place by the mirror's replace, the copy
// running through the primary. The sp worker records the outcome it reads
// from the primary's report in the record's state: WHOLE once the new leg is
// a healthy member and the old leg has left the mirror, ABORTED once a
// cancel's flag made the primary drop a new leg that still filled. The
// gateway writes the record and reads it back, through the migration
// operations of model, behind planning snapshots that give the refusals
// their codes.

// whatMigrDst leads CreateMigration's capacity refusals (pickDns), so they
// name the object that found no room.
const whatMigrDst = "migration destination"

// migrCntBelowCeiling is CreateMigration's count ceiling: a pool whose
// migr_name_list already holds MaxMigrCntPerSp migrations starts no other
// (architecture.md, Migrations). The planning read runs it, and
// model.ReasonMigrationCeiling from the deciding STM is answered with the
// same words.
func migrCntBelowCeiling(conf *pb.SpConf, spName string) error {
	if len(conf.GetMigrNameList()) >= common.MaxMigrCntPerSp {
		return errMigrCeiling(spName, len(conf.GetMigrNameList()))
	}
	return nil
}

// errMigrCeiling is the RESOURCE_EXHAUSTED of a pool at MaxMigrCntPerSp
// migrations.
func errMigrCeiling(spName string, cnt int) error {
	return errExhausted(
		"storage pool %q already has %d migrations, the maximum is %d",
		spName, cnt, common.MaxMigrCntPerSp)
}

// errMigrExists is CreateMigration's ALREADY_EXISTS, answered for
// model.ReasonMigrationExists too.
func errMigrExists(migrName string) error {
	return errExists("migration %q already exists", migrName)
}

// errMigrNotFound is the NOT_FOUND of a migration name the pool does not
// list, answered for model.ReasonMigrationNotFound too.
func errMigrNotFound(migrName string) error {
	return errNotFound("migration %q not found", migrName)
}

// migrPoolChecks is what CreateMigration answers from the pool's own record,
// in its order, behind the resolution and the token check openSp makes: the
// MaxMigrCntPerSp ceiling, ahead of the name so a pool at the ceiling hears
// the ceiling (GW9); the name free, so a re-send of a created migration
// hears ALREADY_EXISTS; and a level below SP_LEVEL_NO_MIRROR: a migration
// runs by the primary's mirror replace, and from SP_LEVEL_NO_MIRROR up no
// mirror is built, so a migration created there would never copy and a
// cancel without force would never end it (model.CreateMigration refuses it
// too).
func migrPoolChecks(conf *pb.SpConf, spName string, migrName string) error {
	if err := migrCntBelowCeiling(conf, spName); err != nil {
		return err
	}
	if containsName(conf.GetMigrNameList(), migrName) {
		return errMigrExists(migrName)
	}
	if level := conf.GetSpLevel(); level >= pb.SpLevel_SP_LEVEL_NO_MIRROR {
		return errPrecondition(
			"storage pool %q is at %s, where no mirror is built",
			spName, level)
	}
	return nil
}

// getMigration reads one migration of the SP by name inside the caller's
// transaction; an absent record is NOT_FOUND (GW7).
//
// The record and its migr_name_list entry are written and deleted in the same
// transaction, so either one answers "does it exist". The calls that address
// an existing migration read the record because they need its fields;
// CreateMigration tests the list instead, because that is also what the
// MaxMigrCntPerSp ceiling counts.
func getMigration(
	stm etcdutil.STM,
	sc *spScope,
	migrName string,
) (*pb.Migration, error) {
	migr := &pb.Migration{}
	if !stm.Get(model.MigrationKey(sc.Cid, sc.SpId(), migrName), migr) {
		return nil, errMigrNotFound(migrName)
	}
	return migr, nil
}

// migrSrcChecks locates a CreateMigration source side and refuses it in the
// order of architecture.md, Migrations: a side no leg of a slice holds is
// NOT_FOUND (a repair's or a migration's new leg is no leg of its group
// before its finish), and a group whose legs a repair or a migration already
// changes is FAILED_PRECONDITION (errGrpLegsChanging). The deciding STM,
// model.CreateMigration, makes the same checks again.
func migrSrcChecks(
	stm etcdutil.STM,
	sc *spScope,
	spName string,
	srcSideId uint64,
) (sliceLocation, error) {
	slices, err := loadSlices(stm, sc.Cid, sc.Conf)
	if err != nil {
		return sliceLocation{}, err
	}
	loc, ok := findSide(sc.Conf, slices, srcSideId)
	if !ok {
		return sliceLocation{}, errNotFound(
			"side %d is not in any leg of storage pool %q", srcSideId, spName)
	}
	if repName := loc.Grp.GetRepName(); repName != "" {
		return sliceLocation{}, errGrpLegsChanging(
			loc.Grp.GetGrpId(), "repair", repName)
	}
	migrName, _, err := grpMigration(stm, sc, loc.Grp)
	if err != nil {
		return sliceLocation{}, err
	}
	if migrName != "" {
		return sliceLocation{}, errGrpLegsChanging(
			loc.Grp.GetGrpId(), "migration", migrName)
	}
	if n := len(loc.Leg.GetSideList()); n != 1 {
		return sliceLocation{}, errAborted(
			"leg %d of group %d has %d sides", loc.Leg.GetLegId(),
			loc.Grp.GetGrpId(), n)
	}
	return loc, nil
}

// CreateMigration is the CreateMigration of architecture.md, Migrations: it
// allocates one new leg on a destination disk node for the leg whose side is
// src_side_id, which the primary puts in that leg's place by the mirror's
// replace once the new side is ready.
//
// The new leg's side is written `provisioned: false` ([D15]): the sp worker
// flips it once the destination's agent reports the side's lvol ready
// (architecture.md, Side provisioning protocol), and only then does the
// primary attach the new leg and start the replace. That is why this RPC
// allocates and writes but starts no data movement.
//
// Shape (gateway.md, Migrations): the GW9 candidate unit, each round of which
// plans from a read-only snapshot — the pool's checks (migrPoolChecks), the
// source side (migrSrcChecks), the group's ext_cnt and its DN set — scans,
// and decides in model.CreateMigration, which re-locates the side, re-checks
// the pick's capacity and refuses as candidate changed a group that gained a
// DN since the plan. The destination is placed as a repair's new leg is
// (architecture.md, Per-operation allocation): the group's DN set as the
// black list, their locations as tier 1, one DN of room for the group's
// ext_cnt.
func (s *Server) CreateMigration(
	ctx context.Context,
	req *pb.CreateMigrationRequest,
) (*pb.CreateMigrationReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("migr_name", req.GetMigrName()); err != nil {
		return nil, err
	}
	if err := validateNodeSelector(
		"dn_selector", req.GetDnSelector(),
	); err != nil {
		return nil, err
	}
	var migrId, newLegId uint64
	err := candidateUnit(ctx, func() error {
		migrId, newLegId = 0, 0
		var sc *spScope
		var loc sliceLocation
		err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
			var err error
			// openSp, not openSpRead: this is a MUTATOR's planning read, so
			// GW6 wants the token — when one was sent — checked before any
			// other state check (AG4: the deciding STM checks it again).
			sc, err = openSp(stm, req.GetClusterName(), req.GetSpName(),
				req.GetSpRev())
			if err != nil {
				return err
			}
			if err := migrPoolChecks(
				sc.Conf, req.GetSpName(), req.GetMigrName(),
			); err != nil {
				return err
			}
			loc, err = migrSrcChecks(
				stm, sc, req.GetSpName(), req.GetSrcSideId())
			return err
		})
		if err != nil {
			return mapStmErr(err)
		}
		// The group has no repair and no migration, the snapshot's
		// refusals, so its DN set is its legs'. Its locations are read
		// outside the snapshot, at no cost in coherence: a location cannot
		// change (architecture.md, Disk nodes).
		grpAddrs := grpDnAddrs(loc.Grp)
		excludeLocs, err := grpDnLocations(ctx, s.cli, sc.Cid, grpAddrs)
		if err != nil {
			return err
		}
		picks, err := pickDns(
			ctx, s.cli, sc.Cid, sc.Cc,
			dnPickPlan{
				ExtCnt:      loc.Grp.GetExtCnt(),
				Legs:        1,
				ExcludeLocs: excludeLocs,
			},
			req.GetDnSelector(), grpAddrs, whatMigrDst,
		)
		if err != nil {
			return err
		}
		gotMigr, gotLeg, err := model.CreateMigration(
			ctx, s.cli, sc.Cid, sc.Shard(), sc.SpId(), req.GetSpName(),
			req.GetSpRev().GetRevision(), req.GetMigrName(),
			req.GetSrcSideId(),
			model.NewLegPick{Dn: picks[0], GrpDnAddrs: grpAddrs}, sc.Cc,
		)
		switch modelReason(err) {
		case model.ReasonMigrationExists:
			return errMigrExists(req.GetMigrName())
		case model.ReasonMigrationCeiling:
			return errMigrCeiling(req.GetSpName(), common.MaxMigrCntPerSp)
		}
		if err != nil {
			return mapModelErr(err)
		}
		migrId, newLegId = gotMigr, gotLeg
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.CreateMigrationReply{MigrId: migrId, NewLegId: newLegId}, nil
}

// migrOpenChecks is the planning read FinishMigration and CancelMigration
// share: openSp — the resolution, the deleting gate and the token (GW5, GW6)
// — the stored ClusterConf's gate, since both give a side back to its DN
// (releaseConfGate), and the migration (getMigration). It returns the scope
// and the record. With finish set, the same snapshot also reads what
// FinishMigration's proof and the forced cancel's proof need
// (migrFinishRead).
func (s *Server) migrOpenChecks(
	ctx context.Context,
	clusterName string,
	spName string,
	tok *pb.SpRev,
	migrName string,
	finish *migrFinishRead,
) (*spScope, *pb.Migration, error) {
	var sc *spScope
	var migr *pb.Migration
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		var err error
		sc, err = openSp(stm, clusterName, spName, tok)
		if err != nil {
			return err
		}
		if err := releaseConfGate(sc); err != nil {
			return err
		}
		migr, err = getMigration(stm, sc, migrName)
		if err != nil || finish == nil {
			return err
		}
		*finish = migrFinishRead{}
		slices, err := loadSlices(stm, sc.Cid, sc.Conf)
		if err != nil {
			return err
		}
		if loc, ok := findSide(sc.Conf, slices,
			migr.GetSrcSideId()); ok {
			finish.grpId = loc.Grp.GetGrpId()
			finish.oldLegId = loc.Leg.GetLegId()
		}
		finish.tgt, finish.hasPrimary, err = primaryTarget(stm, sc)
		return err
	})
	if err != nil {
		return nil, nil, mapStmErr(err)
	}
	return sc, migr, nil
}

// migrFinishRead is what FinishMigration's planning snapshot reads beside
// the record for the finish's proof (migrFinishProof), and the forced
// cancel's for its proof (forceCancelProof): the group whose leg the
// migration moves and that leg, the old leg, zeros when no leg of the pool
// holds the source side; and the pool's primary, whose report proves the
// finish or judges the cancel, with whether the pool has one.
type migrFinishRead struct {
	grpId      uint64
	oldLegId   uint64
	tgt        grpReportTarget
	hasPrimary bool
}

// migrFinishProof is FinishMigration's proof of a WHOLE migration from the
// primary's latest report, outside any STM (AG1, AG3): it says whether a
// report was read, and refuses, FAILED_PRECONDITION, a finish the report
// does not prove safe. With no primary nothing is read and the stored state
// decides. A primary that does not answer refuses, as does an agent that
// answers a code other than 0 or holds no observation of the cntlr. A
// report with no mirror of the group, or one that is stopped or being
// deleted, lets the stored state decide: no mirror runs on the legs. A
// report of a revision below the pool's (spRev) asks again, since it may
// describe the mirror from before the pool's last change. A mirror that is
// listed and does not run (starting, stopping, frozen) asks again too, never
// read as gone. A running mirror proves the finish when it holds the new leg
// HEALTHY and no slot holds the old leg; else the finish would free a leg
// the mirror uses, as after a forced start from the old leg.
func migrFinishProof(
	ctx context.Context,
	migrName string,
	read migrFinishRead,
	newLegId uint64,
	spRev uint64,
) (bool, error) {
	if !read.hasPrimary {
		return false, nil
	}
	tgt := read.tgt
	unproven := func(why string, args ...any) error {
		return errPrecondition("migration %q: the finish is not proven "+
			"safe, controller node %q "+why,
			append([]any{migrName, tgt.AddrPort}, args...)...)
	}
	report, err := readCntlrInfo(ctx, tgt)
	if err != nil {
		return true, unproven("did not answer: %v", err)
	}
	if code := report.GetAgentReply().GetCode(); code != 0 {
		return true, unproven("answers code %d: %s", code,
			common.CutRowText(report.GetAgentReply().GetDetails()))
	}
	if report.GetObsStamp().GetObsTime() == nil {
		return true, unproven("holds no observation of the cntlr yet")
	}
	mirror := report.GetCntlrInfo().GetGrpIdToMirrorInfo()[read.grpId]
	if !mirrorPresent(mirror) {
		return true, nil
	}
	if report.GetRevision() < spRev {
		return true, errPrecondition("migration %q: the primary's report "+
			"answers revision %d, behind the pool's %d: ask again", migrName,
			report.GetRevision(), spRev)
	}
	if state := mirror.GetState(); state !=
		pb.MirrorState_MIRROR_STATE_RUNNING {
		return true, errPrecondition("migration %q: the primary's mirror of "+
			"group %d is %s: ask again", migrName, read.grpId, state)
	}
	newSlot := migrSlotWords(mirror, newLegId)
	oldSlot := migrSlotWords(mirror, read.oldLegId)
	if newSlot == pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY.String() &&
		oldSlot == migrNoSlot {
		return true, nil
	}
	return true, errPrecondition("migration %q is recorded whole, but the "+
		"primary's mirror holds the new leg %d %s and the old leg %d %s: "+
		"the finish would free a leg the mirror uses", migrName, newLegId,
		newSlot, read.oldLegId, oldSlot)
}

// migrNoSlot is migrSlotWords' answer for a leg no slot holds.
const migrNoSlot = "in no slot"

// migrSlotWords is the state of the slot of a mirror reading that holds
// legId, by its enum name, or migrNoSlot.
func migrSlotWords(mirror *pb.MirrorInfo, legId uint64) string {
	for _, slot := range mirror.GetSlotList() {
		if legId != 0 && slot.GetLegId() == legId {
			return slot.GetState().String()
		}
	}
	return migrNoSlot
}

// migrModelErr maps the migration operations' exported reasons onto their
// codes (GW7): a name the pool no longer lists is NOT_FOUND, a record that
// another migration took the name of since the planning read is ABORTED, and
// every other error goes through mapModelErr.
func migrModelErr(err error, migrName string) error {
	switch modelReason(err) {
	case model.ReasonMigrationNotFound:
		return errMigrNotFound(migrName)
	case model.ReasonMigrationGone:
		return errAborted("migration %q is another migration than the one "+
			"the first read found: run the call again", migrName)
	}
	return mapModelErr(err)
}

// FinishMigration is the FinishMigration of architecture.md, Migrations: the
// new leg takes the old leg's place in its group, and the old leg's side goes
// back to its disk node.
//
// It is refused until the migration is WHOLE: the sp worker writes that state
// only from a report of the primary whose running mirror holds the new leg
// HEALTHY and the old leg in no slot (MirrorInfo), which is the copy's proof.
// There is no forced finish. The planning snapshot (migrOpenChecks) answers
// the state with its code, FAILED_PRECONDITION naming what the migration
// waits for, and reads the group, the old leg and the pool's primary.
//
// It is two-phase (AG4) when the pool has a primary: the stored state
// trails the mirror, and a forced start from the old leg after the state
// became WHOLE runs the mirror on the old leg alone, so outside any STM the
// primary's latest report must prove the finish again (migrFinishProof): a
// running mirror of the group holds the new leg HEALTHY and the old leg in
// no slot. So a finish never frees a copy the mirror still needs. A report
// with no running mirror of the group leaves the stored state to decide.
// model.FinishMigration, the deciding STM, checks the state again and that
// the record is the one the snapshot read (model.ReasonMigrationGone), so a
// migration made again under the name in between is never ended on the old
// one's proof; when a report was read it is held to the planning snapshot's
// revision, token or not, since the report judged the pool of that
// snapshot: a token-less request whose pool moved is ABORTED in the
// gateway's words, one with a token the stale revision of GW6.
func (s *Server) FinishMigration(
	ctx context.Context,
	req *pb.FinishMigrationRequest,
) (*pb.FinishMigrationReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("migr_name", req.GetMigrName()); err != nil {
		return nil, err
	}
	var read migrFinishRead
	sc, migr, err := s.migrOpenChecks(ctx, req.GetClusterName(),
		req.GetSpName(), req.GetSpRev(), req.GetMigrName(), &read)
	if err != nil {
		return nil, err
	}
	switch migr.GetState() {
	case pb.MigrState_MIGR_STATE_WHOLE:
	case pb.MigrState_MIGR_STATE_ABORTED:
		return nil, errPrecondition(
			"migration %q is aborted: its new leg left the mirror; cancel "+
				"it to give its side back", req.GetMigrName())
	default:
		return nil, errPrecondition(
			"migration %q is not whole yet: its new leg is not yet a "+
				"healthy member of the mirror, or the old leg has not left "+
				"it; GetMigration shows the copy", req.GetMigrName())
	}
	reported, err := migrFinishProof(ctx, req.GetMigrName(), read,
		migr.GetNewLeg().GetLegId(), sc.Rev.GetRevision())
	if err != nil {
		return nil, err
	}
	expectRev := req.GetSpRev().GetRevision()
	if reported {
		expectRev = sc.Rev.GetRevision()
	}
	migrId, err := model.FinishMigration(
		ctx, s.cli, sc.Cid, sc.Shard(), sc.SpId(), req.GetSpName(),
		expectRev, req.GetMigrName(), migr.GetMigrId(), sc.Cc,
	)
	if modelReason(err) == model.ReasonStaleRevision &&
		req.GetSpRev() == nil {
		return nil, errAborted("storage pool %q changed after the finish "+
			"read the primary's report: ask again", req.GetSpName())
	}
	if err != nil {
		return nil, migrModelErr(err, req.GetMigrName())
	}
	return &pb.FinishMigrationReply{MigrId: migrId}, nil
}

// CancelMigration is the CancelMigration of architecture.md, Migrations, in
// two steps, as a repair's abort is. On a COPYING migration it sets the abort
// flag: the primary then fails the new leg while it still fills, and the sp
// worker moves the migration to ABORTED once the primary's report shows the
// new leg in no slot of the running mirror; a new leg the replace has already
// made healthy stays, and the migration ends WHOLE, for FinishMigration. On
// an ABORTED migration it deletes the record and gives the new leg's side
// back to its disk node, the write the sp worker's pass makes too. A WHOLE
// migration is refused: its old leg has left the mirror, so only the finish
// ends it. Reason: the record trails the mirror, so a cancel judged from the
// record alone could free the only up-to-date copy.
//
// The planning snapshot (migrOpenChecks) answers a WHOLE migration with its
// code; model.CancelMigration, the deciding STM, makes every check again,
// and a flag already set is answered OK with no write and no bump. This
// path calls no agent.
//
// With force the request goes to forceCancelMigration, which ends a COPYING
// migration whose group's mirror does not run, where neither WHOLE nor
// ABORTED can ever be written.
func (s *Server) CancelMigration(
	ctx context.Context,
	req *pb.CancelMigrationRequest,
) (*pb.CancelMigrationReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("migr_name", req.GetMigrName()); err != nil {
		return nil, err
	}
	if req.GetForce() {
		return s.forceCancelMigration(ctx, req)
	}
	sc, migr, err := s.migrOpenChecks(ctx, req.GetClusterName(),
		req.GetSpName(), req.GetSpRev(), req.GetMigrName(), nil)
	if err != nil {
		return nil, err
	}
	if migr.GetState() == pb.MigrState_MIGR_STATE_WHOLE {
		return nil, errMigrWhole(req.GetMigrName())
	}
	migrId, _, err := model.CancelMigration(
		ctx, s.cli, sc.Cid, sc.Shard(), sc.SpId(), req.GetSpName(),
		req.GetSpRev().GetRevision(), req.GetMigrName(), migr.GetMigrId(),
		sc.Cc,
	)
	if modelReason(err) == model.ReasonMigrationWhole {
		return nil, errMigrWhole(req.GetMigrName())
	}
	if err != nil {
		return nil, migrModelErr(err, req.GetMigrName())
	}
	return &pb.CancelMigrationReply{MigrId: migrId}, nil
}

// errMigrWhole is CancelMigration's refusal of a WHOLE migration.
func errMigrWhole(migrName string) error {
	return errPrecondition(
		"migration %q is whole: the old leg has left the mirror, so only "+
			"FinishMigration ends it", migrName)
}

// lossForcedCancel leads CancelMigrationReply.loss of a forced cancel that
// ended a COPYING migration: the risk the cancel took. When the copy had
// ended, the new leg held every write since, and the group then starts only
// by a forced start from an older leg.
const lossForcedCancel = "the new leg may hold the only whole copy of the " +
	"group"

// forceCancelMigration is CancelMigration with force (architecture.md,
// Migrations, CancelMigration): it ends a COPYING migration whose group's
// mirror does not run, freeing the new leg's side with no word from the
// mirror, and ends an ABORTED one as the unforced cancel does. A WHOLE one
// stays refused: WHOLE is written only from a report of the running mirror
// that holds the new leg healthy and the old leg in no slot, so the new leg
// is a member a cancel would free, and the finish ends it.
//
// It is two-phase (AG4). The planning snapshot is migrOpenChecks' with the
// finish's reads: the token (GW6), the stored conf's gate, the record, the
// group of its moved side and the pool's primary. For a COPYING migration,
// outside any STM (AG1), forceCancelProof reads the primary's report and
// lets the cancel through when the pool has no primary, when the primary
// gives no reading, or when its report answers a request at or past the
// pool's revision and shows the group's mirror not running; it refuses
// while the report shows the mirror starting, running or stopping
// (mirrorRuns), and while it shows it not running at a revision below the
// pool's. Silence allows here, where the proofs of AG3 refuse on it: a
// primary that gives no reading cannot be shown to run the mirror, and
// waiting for it is what leaves the migration open for ever.
// model.ForceCancelMigration, the deciding STM, checks the state again,
// refuses a COPYING migration whose group's forced-start mark names the new
// leg, and is held to the planning snapshot's revision, token or not: a
// token-less request whose pool moved is ABORTED in the gateway's words,
// whatever the state and whether or not a report was read, one with a
// token the stale revision of GW6. The reply of an ended COPYING migration
// carries the loss: its fixed lead and the condition that let the cancel
// through.
//
// The read and the write are not atomic: a mirror can start between them
// without a bump of the pool, the window being the read's round trip, and
// the cancel is refused whenever the report shows the mirror starting. The
// primary then holds a slot of the freed leg, which its leg step removes
// once the request no longer names the leg (cnagent.md CN43).
func (s *Server) forceCancelMigration(
	ctx context.Context,
	req *pb.CancelMigrationRequest,
) (*pb.CancelMigrationReply, error) {
	migrName := req.GetMigrName()
	var read migrFinishRead
	sc, migr, err := s.migrOpenChecks(ctx, req.GetClusterName(),
		req.GetSpName(), req.GetSpRev(), migrName, &read)
	if err != nil {
		return nil, err
	}
	if migr.GetState() == pb.MigrState_MIGR_STATE_WHOLE {
		return nil, errMigrWhole(migrName)
	}
	if read.grpId == 0 {
		return nil, errAborted("migration %q: its moved side %d is in no leg",
			migrName, migr.GetSrcSideId())
	}
	planRev := sc.Rev.GetRevision()
	loss := ""
	if migr.GetState() == pb.MigrState_MIGR_STATE_COPYING {
		reason, err := forceCancelProof(ctx, migrName, read, planRev)
		if err != nil {
			return nil, err
		}
		loss = lossForcedCancel + ": " + reason
	}
	migrId, err := model.ForceCancelMigration(
		ctx, s.cli, sc.Cid, sc.Shard(), sc.SpId(), req.GetSpName(),
		planRev, migrName, migr.GetMigrId(), sc.Cc,
	)
	switch modelReason(err) {
	case model.ReasonStaleRevision:
		if req.GetSpRev() == nil {
			return nil, errAborted("storage pool %q changed after the "+
				"forced cancel of migration %q read it: ask again",
				req.GetSpName(), migrName)
		}
	case model.ReasonMigrationWhole:
		return nil, errMigrWhole(migrName)
	}
	if err != nil {
		return nil, migrModelErr(err, migrName)
	}
	return &pb.CancelMigrationReply{MigrId: migrId, Loss: loss}, nil
}

// forceCancelProof is the forced cancel's read of the primary's report for
// a COPYING migration (forceCancelMigration), outside any STM (AG1): it
// returns why the cancel may go on, or refuses it FAILED_PRECONDITION. With
// no primary nothing is read. Else one GetCntlrInfo, bounded by
// common.StatusAgentTimeout, the status read's budget, so that a primary
// whose machine is off leaves the write time inside dnvctl's default
// deadline: a call that fails, a reply whose code is neither 0 nor
// common.ReplyCodeLeftover (an agent that is starting among them, whose
// data plane may run the mirror), and a reply that holds no observation
// are no reading, which lets the cancel go on. A report that shows the
// group's mirror running (mirrorRuns) refuses, at any revision; one that
// shows it not running refuses when it answers a request below the pool's
// revision planRev, since it may describe the mirror before the pool's last
// change, and lets the cancel go on otherwise.
func forceCancelProof(
	ctx context.Context,
	migrName string,
	read migrFinishRead,
	planRev uint64,
) (string, error) {
	if !read.hasPrimary {
		return "the pool has no primary", nil
	}
	tgt := read.tgt
	noReading := func(why string) (string, error) {
		return fmt.Sprintf("controller node %q, the primary's, gave no "+
			"reading (%s)", tgt.AddrPort, why), nil
	}
	readCtx, cancel := context.WithTimeout(ctx,
		common.StatusAgentTimeout*time.Second)
	defer cancel()
	report, err := readCntlrInfo(readCtx, tgt)
	if err != nil {
		return noReading(common.CutRowText(err.Error()))
	}
	if code := report.GetAgentReply().GetCode(); code != 0 &&
		code != common.ReplyCodeLeftover {
		return noReading(fmt.Sprintf("it answers code %d: %s", code,
			common.CutRowText(report.GetAgentReply().GetDetails())))
	}
	if report.GetObsStamp().GetObsTime() == nil {
		return noReading("it holds no observation of the cntlr yet")
	}
	mirror := report.GetCntlrInfo().GetGrpIdToMirrorInfo()[read.grpId]
	state := mirror.GetState()
	if mirrorRuns(mirror) {
		return "", errPrecondition("migration %q: the primary reports the "+
			"mirror of group %d %s, so the forced cancel is refused: "+
			"cancel without force, and the primary takes the new leg out "+
			"of the mirror", migrName, read.grpId, state)
	}
	if report.GetRevision() < planRev {
		return "", errPrecondition("migration %q: the primary's agent holds "+
			"the request of revision %d, below the pool's %d, so its report "+
			"does not show the mirror of group %d as it stands: ask again",
			migrName, report.GetRevision(), planRev, read.grpId)
	}
	return fmt.Sprintf("the primary reports the mirror of group %d not "+
		"running (%s)", read.grpId, state), nil
}

// GetMigration is the GetMigration of architecture.md, Migrations: the record
// as stored, its state and abort flag included, and the group's mirror as the
// primary's latest report shows it (MirrorInfo, where the new leg's slot
// shows the fill), with the report's stamp.
//
// One read-only snapshot (architecture.md, STM discipline) reads the SpConf
// that resolves the key and the Migration it addresses at one store
// revision, with the group the migration moves a leg of and the pool's
// primary. It carries no token — a read never needs one. Then, outside the
// snapshot, one GetCntlrInfo to the primary, with no counters. The report
// is the reply's best effort: a pool with no primary, an agent that does not
// answer and a report with no mirror of the group leave the mirror and the
// stamp unset, and the record is answered all the same.
func (s *Server) GetMigration(
	ctx context.Context,
	req *pb.GetMigrationRequest,
) (*pb.GetMigrationReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("migr_name", req.GetMigrName()); err != nil {
		return nil, err
	}
	var (
		migr       *pb.Migration
		grpId      uint64
		tgt        grpReportTarget
		hasPrimary bool
	)
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		migr, grpId, hasPrimary = nil, 0, false
		sc, err := openSpRead(stm, req.GetClusterName(), req.GetSpName())
		if err != nil {
			return err
		}
		migr, err = getMigration(stm, sc, req.GetMigrName())
		if err != nil {
			return err
		}
		slices, err := loadSlices(stm, sc.Cid, sc.Conf)
		if err != nil {
			return err
		}
		if loc, ok := findSide(sc.Conf, slices, migr.GetSrcSideId()); ok {
			grpId = loc.Grp.GetGrpId()
		}
		tgt, hasPrimary, err = primaryTarget(stm, sc)
		return err
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	reply := &pb.GetMigrationReply{Migr: migr}
	if !hasPrimary || grpId == 0 {
		return reply, nil
	}
	if report, err := readCntlrInfo(ctx, tgt); err == nil {
		reply.Mirror = report.GetCntlrInfo().GetGrpIdToMirrorInfo()[grpId]
		reply.ObsStamp = report.GetObsStamp()
	}
	return reply, nil
}
