package agentfake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Observation stamps (dnagent.md SH28)
// ---------------------------------------------------------------------------

// observation is one object's latest observation (dnagent.md SH28): when it
// ended, the trace id it was made under, and what a reply that answers from
// it carries — the code, the revision and the *Info — so that a reply that
// repeats it repeats all of it, as an agent whose reads stall does
// (Object.ObsAge). Once stored it is never changed.
type observation struct {
	time     time.Time
	traceId  string
	code     uint32
	details  string
	revision uint64
	info     proto.Message
}

// answer is what one reply carries about its object: the code, the
// revision, the *Info, nil for none, and the stamp.
type answer struct {
	code     uint32
	details  string
	revision uint64
	info     proto.Message
	stamp    *pb.ObsStamp
	// noObs marks a round that answers from no observation (Object.ObsNone,
	// Object.Starting): its stream's change-only rule passes it by, as an
	// agent's stream compares the *Info it carries against the last one it
	// sent (dnagent.md SH26).
	noObs bool
}

// observeLocked stores a new observation of an object, made at t under
// traceId and carrying what ans carries, and returns its time: t, moved
// later than the object's previous observation and than after, so that two
// observations never share a time and equal times keep meaning the same
// observation.
func (a *Agent) observeLocked(
	key, traceId string, t, after time.Time, ans *answer,
) time.Time {
	t = t.Round(0)
	if last := a.observed[key]; last != nil && !t.After(last.time) {
		t = last.time.Add(time.Nanosecond)
	}
	if !t.After(after) {
		t = after.Add(time.Nanosecond)
	}
	a.observed[key] = &observation{
		time:     t,
		traceId:  traceId,
		code:     ans.code,
		details:  ans.details,
		revision: ans.revision,
		info:     ans.info,
	}
	return t
}

// obsStamp is the ObsStamp of a reply about the object at key that answers
// at answer from the observation made at obs under traceId: the answer time
// never before the observation's, and no observation for a zero obs.
func (a *Agent) obsStamp(
	key string, obs time.Time, traceId string, answer time.Time,
) *pb.ObsStamp {
	if answer.Before(obs) {
		answer = obs
	}
	// Every reply stamps the agent's start, as a real agent's does
	// (dnagent.md SH33): the fake's creation; and whether the node's data
	// plane restarted (Object.DataPlaneRestarted).
	stamp := &pb.ObsStamp{
		AnswerTime:         agent.Timestamp(answer),
		AgentStartTime:     agent.Timestamp(a.started),
		DataPlaneRestarted: a.planeOfLocked(key).Restarted,
	}
	if !obs.IsZero() {
		stamp.ObsTime = agent.Timestamp(obs)
		stamp.ObsTraceId = traceId
	}
	return stamp
}

// readLocked answers one Check round (round) or one info read of an object
// under traceId and the observation levers. listed is whether the object's
// parent lists it, true for a node, and info derives the object's *Info,
// nil for none; it is called only for an object the reply knows.
//
// The Starting lever answers first, as an agent whose startup pass runs
// answers every round and info read (dnagent.md SH33). Save that, a reply
// refuses its object as unknown (knownLocked) as an agent that holds no
// request for it does (dnagent.md SH25): code ReplyCodeUnknownObject,
// revision zero, no *Info and no observation, whatever the other levers
// say. For an object it knows, ObsNone answers as an
// agent that holds the object and no observation of it yet (dnagent.md
// SH28): code zero, revision zero, no *Info and the answer time alone.
// ObsAge answers from a new observation that ended that long before the
// answer, or, while that would reach back past the latest observation the
// fake gave of the object, repeats that one whole — its time, trace id,
// code, revision and *Info — and spends no leftover round, since the agent
// read nothing. Every other answer is a new observation made now, and a
// later repeat repeats it. A round of an object whose read leftover is set
// answers as an agent's round does instead (readRoundLocked).
func (a *Agent) readLocked(
	key string, listed, round bool, traceId string,
	info func() proto.Message,
) answer {
	now := time.Now().Round(0)
	ob := a.objLocked(key)
	obsAt := now
	if ob != nil && !ob.Starting.IsZero() {
		stamp, _ := a.startingStampLocked(key)
		return answer{
			code:    common.ReplyCodeStarting,
			details: detailsStarting,
			stamp:   stamp,
			noObs:   true,
		}
	}
	if known, details := a.knownLocked(key, listed); !known {
		return answer{
			code:    common.ReplyCodeUnknownObject,
			details: details,
			stamp:   a.obsStamp(key, time.Time{}, "", now),
		}
	}
	if ob != nil {
		if ob.ObsNone {
			return answer{
				stamp: a.obsStamp(key, time.Time{}, "", now),
				noObs: true,
			}
		}
		if round && ob.ReadLeftover != 0 {
			return a.readRoundLocked(key, traceId, now, info)
		}
		if ob.ObsAge > 0 {
			obsAt = now.Add(-ob.ObsAge)
			if last := a.observed[key]; last != nil &&
				!obsAt.After(last.time) {
				return answer{
					code:     last.code,
					details:  last.details,
					revision: last.revision,
					info:     last.info,
					stamp:    a.obsStamp(key, last.time, last.traceId, now),
				}
			}
		}
	}
	var ans answer
	if round {
		result := a.checkGateLocked(key)
		ans.code, ans.details, ans.revision =
			result.code, result.details, result.revision
	} else {
		ans.code, ans.details = a.infoCodeLocked(key)
		ans.revision = a.revisionLocked(key)
	}
	ans.info = info()
	obs := a.observeLocked(key, traceId, obsAt, time.Time{}, &ans)
	ans.stamp = a.obsStamp(key, obs, traceId, now)
	return ans
}

// pendingRead is the read an object's round started under the read leftover
// (Object.ReadLeftover): it ended at once, at at, under the round's trace
// id, with what its observation carries.
type pendingRead struct {
	at      time.Time
	traceId string
	ans     answer
}

// readRoundLocked answers one Check round of an object whose read leftover
// is set as an agent's round does (dnagent.md SH29, SH30): the read the
// object's last round started, unless an accepted Syncup* cancelled it,
// becomes the latest observation; the round answers from the latest
// observation, repeating it whole; and the round starts a read of its own,
// which ends at once and which the next round answers from. An object with
// no observation yet is read at once, and the round answers from that read.
func (a *Agent) readRoundLocked(
	key, traceId string, now time.Time, info func() proto.Message,
) answer {
	if rd := a.reads[key]; rd != nil {
		delete(a.reads, key)
		a.observeLocked(key, rd.traceId, rd.at, time.Time{}, &rd.ans)
	}
	var ans answer
	if last := a.observed[key]; last != nil {
		ans = answer{
			code:     last.code,
			details:  last.details,
			revision: last.revision,
			info:     last.info,
			stamp:    a.obsStamp(key, last.time, last.traceId, now),
		}
	} else {
		ans = a.readAnswerLocked(key, info)
		obs := a.observeLocked(key, traceId, now, time.Time{}, &ans)
		ans.stamp = a.obsStamp(key, obs, traceId, now)
	}
	a.reads[key] = &pendingRead{
		at: now, traceId: traceId, ans: a.readAnswerLocked(key, info),
	}
	return ans
}

// readAnswerLocked is what one read of an object under the read leftover
// finds: a forced reply_code, or ReplyCodeLeftover while the leftover has
// re-sends left, or code zero; the stored revision; and the *Info, with the
// read rows applied while the leftover stands.
func (a *Agent) readAnswerLocked(
	key string, info func() proto.Message,
) answer {
	ans := answer{revision: a.revisionLocked(key)}
	switch {
	case a.forcedCodeLocked(key) != 0:
		ans.code, ans.details = a.forcedCodeLocked(key), detailsForcedCode
	case a.readLeft[key] != 0:
		ans.code, ans.details = common.ReplyCodeLeftover, detailsReadLeftover
	case a.rebuildDue[key]:
		ans.code, ans.details = common.ReplyCodeLeftover, detailsRebuildDue
	}
	a.readingKey = key
	ans.info = info()
	a.readingKey = ""
	return ans
}

// syncupStampLocked is the stamp of a Syncup* reply under ctx's trace id,
// with the save time: saved is whether the call saved the request, and the
// save time it returns is when, unset otherwise. A reply whose code refuses
// the request carries neither, as a live agent's does (architecture.md,
// Live-state reporting): a code the worker reads as accepted is zero or
// ReplyCodeLeftover (dnagent.md SH9), which the reply_code lever can force
// without the fake saving anything. An accepted reply's converge makes a new
// observation, after the save, whatever the observation levers say; it
// carries the reply's code and *Info and the stored revision, what a round
// that answers from it carries.
func (a *Agent) syncupStampLocked(
	ctx context.Context, key string, code uint32, details string,
	info proto.Message, saved bool,
) (*pb.ObsStamp, *timestamppb.Timestamp) {
	if refusesSyncup(code) {
		return nil, nil
	}
	now := time.Now().Round(0)
	var saveAt time.Time
	if saved {
		saveAt = now
	}
	if ob := a.objLocked(key); ob != nil && ob.ReadLeftover != 0 {
		// The converge cancels the read the round before it started
		// (dnagent.md SH30), and one that applied its request spends one of
		// the read leftover's re-sends.
		delete(a.reads, key)
		if saved && a.readLeft[key] != 0 {
			a.readLeft[key]--
		}
	}
	traceId := callTraceId(ctx)
	obs := a.observeLocked(key, traceId, now, saveAt, &answer{
		code:     code,
		details:  details,
		revision: a.revisionLocked(key),
		info:     info,
	})
	return a.obsStamp(key, obs, traceId, time.Now().Round(0)),
		agent.Timestamp(saveAt)
}

// startingStampLocked is the stamp of an answer while the object's Starting
// lever is set, as an agent whose startup pass runs answers (dnagent.md
// SH33): the answer time and the lever's start, and no observation; ok is
// false when the lever is unset.
func (a *Agent) startingStampLocked(key string) (*pb.ObsStamp, bool) {
	ob := a.objLocked(key)
	if ob == nil || ob.Starting.IsZero() {
		return nil, false
	}
	return &pb.ObsStamp{
		AnswerTime:         agent.Timestamp(time.Now().Round(0)),
		AgentStartTime:     agent.Timestamp(ob.Starting),
		DataPlaneRestarted: a.planeOfLocked(key).Restarted,
	}, true
}

// startingErrLocked is the error of a call whose reply carries no code — a
// bitmap read — while the Starting lever of one of keys is set, as the real
// agent's (dnagent.md SH33).
func (a *Agent) startingErrLocked(keys ...string) error {
	for _, key := range keys {
		if ob := a.objLocked(key); ob != nil && !ob.Starting.IsZero() {
			return status.Error(codes.Unavailable,
				"the agent's startup pass still runs")
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// The gates (dnv-worker.md, Integration test plan, The fake agent)
// ---------------------------------------------------------------------------

// The details of the replies whose code a lever gives.
const (
	detailsForcedCode = "behavior.json reply_code"
	detailsLeftover   = "behavior.json leftover_rounds"
	detailsRebuildDue = "the data plane restarted: a new converge builds " +
		"again what its last converge built"
	// detailsReadLeftover is the details of a read that names the read
	// leftover.
	detailsReadLeftover = "behavior.json read_leftover"
	detailsStarting     = "starting"
)

func agentReply(code uint32, details string) *pb.AgentReply {
	return &pb.AgentReply{Code: code, Details: details}
}

// forcedCodeLocked applies the reply_code lever, which forces
// agent_reply.code on an object's replies but where a gate or another lever
// answers first (Object.ReplyCode). A forced non-zero code also
// suppresses the apply: an agent that answers "rejected" must not have
// stored the request, or the worker suite's "clear => the push succeeds"
// would have nothing left to push.
func (a *Agent) forcedCodeLocked(key string) uint32 {
	if ob := a.objLocked(key); ob != nil {
		return ob.ReplyCode
	}
	return 0
}

// knownLocked reports whether a round or an info read knows its object, and
// for one it does not, the details of its refusal. The fake knows an object
// while it holds a request for it, as an agent does — its stored request or
// stored revision, a stored revision with no request being what a state
// file can hold — while its
// parent lists it (listed, true for a node), the fake's ordering rule, which
// only a hand-edited state file can break, and while no reply_code lever
// refuses it as unknown. A side or a cntlr its node's last syncup lists is
// thus unknown until its own Syncup* is applied, though the ordering gate
// admits that Syncup*.
func (a *Agent) knownLocked(key string, listed bool) (bool, string) {
	switch {
	case a.forcedCodeLocked(key) == common.ReplyCodeUnknownObject:
		return false, detailsForcedCode
	case !listed:
		return false, key + " is not in its parent's last pointer list"
	case a.state[key] == nil:
		return false, key + " holds no stored request or revision"
	}
	return true, ""
}

// refusesSyncup reports whether a Syncup* reply's code refuses its request:
// any code but zero and ReplyCodeLeftover, which the worker reads as
// accepted (dnagent.md SH9).
func refusesSyncup(code uint32) bool {
	return code != 0 && code != common.ReplyCodeLeftover
}

// leftoverLocked reports whether the leftover_rounds lever still stands for
// an object: it has rounds left to answer with the leftover code.
func (a *Agent) leftoverLocked(key string) bool {
	return a.leftRounds[key] != 0
}

// gateSyncupLocked is the revision gate: a Syncup* with a revision lower than
// the stored one is ReplyCodeStaleRevision, anything else applies
// (dnv-worker.md, Integration test plan, The fake agent). It returns the
// reply's code and details and whether to apply: a forced code applies
// nothing, and a standing leftover applies the request and answers
// ReplyCodeLeftover, as a real agent's converge that applied the request and
// still holds residue does.
func (a *Agent) gateSyncupLocked(
	key string, revision uint64,
) (uint32, string, bool) {
	if code := a.forcedCodeLocked(key); code != 0 {
		return code, detailsForcedCode, false
	}
	if ob := a.objLocked(key); ob != nil && ob.SyncupCode != 0 {
		return ob.SyncupCode, detailsForcedCode, false
	}
	if obj := a.state[key]; obj != nil && revision < obj.Revision {
		return common.ReplyCodeStaleRevision, fmt.Sprintf(
			"stale revision %d < stored %d", revision, obj.Revision), false
	}
	if a.leftoverLocked(key) {
		return common.ReplyCodeLeftover, detailsLeftover, true
	}
	return 0, "", true
}

// syncupRevisionLocked is the revision of a Syncup* reply: the stored one;
// none for an unknown object, as an agent's refusal of one carries
// (dnagent.md SH28); or for an accepted reply the one the syncup_revision
// lever sets in its place.
func (a *Agent) syncupRevisionLocked(key string, code uint32) uint64 {
	if code == common.ReplyCodeUnknownObject {
		return 0
	}
	if !refusesSyncup(code) {
		if ob := a.objLocked(key); ob != nil && ob.SyncupRevision != nil {
			return *ob.SyncupRevision
		}
	}
	return a.revisionLocked(key)
}

// infoCodeLocked is the code of an info read's reply: the forced one, or
// ReplyCodeLeftover while a leftover stands, which an info read reports
// without spending a round of it.
func (a *Agent) infoCodeLocked(key string) (uint32, string) {
	if code := a.forcedCodeLocked(key); code != 0 {
		return code, ""
	}
	if a.leftoverLocked(key) {
		return common.ReplyCodeLeftover, detailsLeftover
	}
	if a.rebuildDue[key] {
		return common.ReplyCodeLeftover, detailsRebuildDue
	}
	return 0, ""
}

// gatePushLocked is the gate of the Push* RPCs. A push carries no revision:
// its only rejections are the forced code, the starting lever (dnagent.md
// SH33), and an object its node's last syncup does not list or an id the
// object's last request does not name (dnv-worker.md, Integration test plan,
// The fake agent).
func (a *Agent) gatePushLocked(
	key string, resId uint64, known bool,
) (uint32, string) {
	if code := a.forcedCodeLocked(key); code != 0 {
		return code, detailsForcedCode
	}
	if ob := a.objLocked(key); ob != nil && !ob.Starting.IsZero() {
		return common.ReplyCodeStarting, detailsStarting
	}
	if !known {
		return common.ReplyCodeUnknownObject, fmt.Sprintf(
			"id %d is not in %s's last request", resId, key)
	}
	return 0, ""
}

// sideKnownLocked implements the fake's ordering rule (dnv-worker.md,
// Integration test plan, The fake agent): a side pointer absent from the DN's
// last SyncupDn.side_pointer_list is unknown, so its SyncupSide and its
// CheckSide rounds are refused with ReplyCodeUnknownObject. The worker's
// independent dn and sp roles must survive exactly this.
func (a *Agent) sideKnownLocked(ptr *pb.SidePointer) bool {
	req, _ := a.requestLocked(DnKey).(*pb.SyncupDnRequest)
	if req == nil {
		return false
	}
	want := sideObjKey(ptr)
	for _, known := range req.GetSidePointerList() {
		if sideObjKey(known) == want {
			return true
		}
	}
	return false
}

// cntlrKnownLocked is sideKnownLocked's cn twin: a cntlr absent from the CN's
// last SyncupCn.cntlr_pointer_list is unknown.
func (a *Agent) cntlrKnownLocked(ptr *pb.CntlrPointer) bool {
	req, _ := a.requestLocked(CnKey).(*pb.SyncupCnRequest)
	if req == nil {
		return false
	}
	want := cntlrObjKey(ptr)
	for _, known := range req.GetCntlrPointerList() {
		if cntlrObjKey(known) == want {
			return true
		}
	}
	return false
}

// cloneKnownLocked reports whether a clone_id appears in the cntlr's last
// accepted request.
func (a *Agent) cloneKnownLocked(key string, cloneId uint64) bool {
	req, _ := a.requestLocked(key).(*pb.SyncupCntlrRequest)
	if req == nil {
		return false
	}
	for _, clone := range req.GetCloneList() {
		if clone.GetCloneId() == cloneId {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// The Check* streams (dnv-worker.md, Integration test plan, The fake agent;
// architecture.md, Check streams)
// ---------------------------------------------------------------------------

// checkResult is what one Check* round decides under the lock, before the
// handler sends its single reply.
type checkResult struct {
	code     uint32
	details  string
	revision uint64
}

// checkGateLocked resolves a Check* round for one object the round knows
// (knownLocked): the gate's code and the object's stored revision
// (architecture.md, Check streams — a reply whose revision differs from the
// request's is what makes the worker re-issue the object's Syncup*). A round
// answered while a leftover stands answers ReplyCodeLeftover and spends one
// of the leftover's rounds.
func (a *Agent) checkGateLocked(key string) checkResult {
	result := checkResult{revision: a.revisionLocked(key)}
	if code := a.forcedCodeLocked(key); code != 0 {
		result.code = code
		result.details = detailsForcedCode
		return result
	}
	if a.leftoverLocked(key) {
		result.code = common.ReplyCodeLeftover
		result.details = detailsLeftover
		a.leftRounds[key]--
		if a.leftRounds[key] == 0 {
			delete(a.leftRounds, key)
		}
		return result
	}
	if a.rebuildDue[key] {
		result.code = common.ReplyCodeLeftover
		result.details = detailsRebuildDue
	}
	return result
}

// infoTracker implements the change-only delivery of architecture.md, Check
// streams: show_info = true always sends the *Info, show_info = false sends
// it only when it changed since the previous reply ON THIS STREAM, and the
// first reply on a fresh stream always carries it.
type infoTracker struct {
	sent bool
	last []byte
}

func (t *infoTracker) include(showInfo bool, info proto.Message) bool {
	var fingerprint []byte
	if info != nil && info.ProtoReflect().IsValid() {
		fingerprint, _ = proto.MarshalOptions{Deterministic: true}.
			Marshal(info)
	}
	if !t.sent || showInfo || !bytes.Equal(fingerprint, t.last) {
		t.sent = true
		t.last = fingerprint
		return true
	}
	return false
}

// waitForRound applies the stream levers (dnv-worker.md, Integration test
// plan, The fake agent) between a Check* request and its reply, and reports
// whether the stream must be dropped.
//
// hang holds this object's round — and only this object's, the lock is never
// held while waiting — for as long as the lever is set, so the worker misses
// the reply and times the round out. It returns as soon as the stream's
// context is cancelled (the worker closes the stream on that timeout), so no
// goroutine is leaked per round, and it also returns once the lever is
// cleared, so a fake whose stream the worker happens to keep open cannot stay
// wedged: every lever change wakes it (notifyLocked).
//
// hang_rounds is hang counted: each of the next that many rounds of the
// object after the levers are written is held until its stream ends, and the
// rounds after them are answered — so a case misses exactly the rounds it
// asks for, whatever its own polls cost. Clearing the lever does not release
// a round it holds: the worker's round timeout ends it. drop_stream wins over
// both.
//
// delay_rounds_ms answers a round that is neither held nor hung that many
// milliseconds late — a late answer, still in time while the delay stays
// under the worker's round timeout. A stream that ends during the delay gets
// no reply.
func (a *Agent) waitForRound(
	ctx context.Context, key string,
) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		a.mu.Lock()
		hang, drop := false, false
		var delay time.Duration
		if ob := a.objLocked(key); ob != nil {
			hang, drop = ob.Hang, ob.DropStream
			delay = ob.DelayRounds
		}
		held := !drop && a.heldRounds[key] != 0
		if held {
			a.heldRounds[key]--
		}
		changed := a.changed
		a.mu.Unlock()
		if drop {
			return true, nil
		}
		if held {
			<-ctx.Done()
			return false, ctx.Err()
		}
		if !hang {
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return false, ctx.Err()
				case <-timer.C:
				}
			}
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-changed:
		}
	}
}

// hangUnary applies the `hang` lever to a UNARY request, the way waitForRound
// applies it to a Check* round.
//
// It exists for the dnv-gateway integration suite (gateway.md AG2 and AG3):
// the gateway bounds every agent call by common.DefaultGatewayAgentTimeout,
// and the only way to prove that bound is a listening agent that never
// answers — distinct from a closed port, which fails instantly. The worker
// never calls any of the unary RPCs this guards.
//
// The lock is never held while waiting, so one hung request cannot block the
// rest of the agent, and the wait ends as soon as the caller's context does
// (which is what the gateway's timeout cancels) or the lever is cleared.
func (a *Agent) hangUnary(ctx context.Context, key string) error {
	return a.holdUnary(ctx, key, func(ob *Object) bool {
		return ob.Hang
	})
}

// hangSyncup applies the `hang_syncup` lever to one object's Syncup*, the way
// hang holds its Check rounds: an agent that takes the request and never
// answers it, as a stopped cn agent does with the demotion of dnv-worker.md
// RW22. The server interceptor logs the request on arrival, before this runs,
// so its record times it exactly. A held request ends unapplied when the
// caller's context does — the worker's per-call deadline (RW5) — and is
// applied as usual once the lever is cleared. hang alone never holds a
// Syncup*.
func (a *Agent) hangSyncup(ctx context.Context, key string) error {
	return a.holdUnary(ctx, key, func(ob *Object) bool {
		return ob.HangSyncup
	})
}

// holdUnary is the wait of hangUnary and hangSyncup: it holds one unary
// request of an object while lever reports true for the object's levers,
// re-read on every lever change with the lock released. The caller's end
// comes first: a call whose caller gave up, or which a Stop ended, by the
// time its lever is cleared ends as its caller's, never released.
func (a *Agent) holdUnary(
	ctx context.Context, key string, lever func(*Object) bool,
) error {
	for {
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		a.mu.Lock()
		hold := false
		if ob := a.objLocked(key); ob != nil {
			hold = lever(ob)
		}
		changed := a.changed
		a.mu.Unlock()
		if !hold {
			return nil
		}
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-changed:
		}
	}
}

// dropStreamError is what drop_stream closes a Check* stream with.
func dropStreamError() error {
	return status.Error(codes.Unavailable, "behavior.json drop_stream")
}

// ---------------------------------------------------------------------------
// service DiskNodeAgent
// ---------------------------------------------------------------------------

// GetDnSize replies the configured size (the worker never calls it).
func (a *Agent) GetDnSize(
	ctx context.Context, req *pb.GetDnSizeRequest,
) (*pb.GetDnSizeReply, error) {
	gen, err := a.arrive(ctx, MethodGetDnSize, DnKey, recvNone, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangUnary(ctx, DnKey); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	return &pb.GetDnSizeReply{Size: a.sizeLocked()}, nil
}

// SyncupDn implements the revision gate for the "dn" object (dnv-worker.md,
// Integration test plan, The fake agent) and the Full sync rule of
// architecture.md, Common agent rules: side pointers that disappear from the
// list are dropped, as the real agent deletes their local files.
func (a *Agent) SyncupDn(
	ctx context.Context, req *pb.SyncupDnRequest,
) (*pb.SyncupDnReply, error) {
	gen, err := a.arrive(ctx, MethodSyncupDn, DnKey, recvSyncup, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangSyncup(ctx, DnKey); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)

	if stamp, ok := a.startingStampLocked(DnKey); ok {
		// The real agent refuses as starting before any gate, with only
		// its code and its stamp (dnagent.md SH33).
		return &pb.SyncupDnReply{
			AgentReply: agentReply(common.ReplyCodeStarting, detailsStarting),
			ObsStamp:   stamp,
		}, nil
	}
	code, details, apply := a.gateSyncupLocked(DnKey, req.GetRevision())
	if apply {
		a.applyLocked(ctx, DnKey, req.GetRevision(), req)
		keep := make(map[string]bool, len(req.GetSidePointerList()))
		for _, ptr := range req.GetSidePointerList() {
			keep[sideObjKey(ptr)] = true
		}
		a.pruneLocked(sideObjPrefix, keep)
		a.saveStateLocked(ctx)
	}
	if refusesSyncup(code) {
		return &pb.SyncupDnReply{
			AgentReply: agentReply(code, details),
			Revision:   a.syncupRevisionLocked(DnKey, code),
		}, nil
	}
	info := a.dnInfoLocked()
	stamp, saveTime := a.syncupStampLocked(
		ctx, DnKey, code, details, info, apply)
	return &pb.SyncupDnReply{
		AgentReply: agentReply(code, details),
		Revision:   a.syncupRevisionLocked(DnKey, code),
		DnInfo:     info,
		ObsStamp:   stamp,
		SaveTime:   saveTime,
	}, nil
}

// SyncupSide implements the ordering gate (a side pointer absent from the
// last SyncupDn is ReplyCodeUnknownObject) followed by the revision gate
// (dnv-worker.md, Integration test plan, The fake agent). An applied request
// brings the pool's wanted fence, the highest term its held sides carry, to
// the pool's fence record, which refuses an older term and another host at
// the same term with an error row and no change (applyFenceLocked,
// fenceRefusalLocked).
func (a *Agent) SyncupSide(
	ctx context.Context, req *pb.SyncupSideRequest,
) (*pb.SyncupSideReply, error) {
	key := sideObjKey(req.GetSidePointer())
	gen, err := a.arrive(ctx, MethodSyncupSide, key, recvSyncup, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangSyncup(ctx, key); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)

	if stamp, ok := a.startingStampLocked(key); ok {
		return &pb.SyncupSideReply{
			AgentReply: agentReply(common.ReplyCodeStarting, detailsStarting),
			ObsStamp:   stamp,
		}, nil
	}
	if !a.sideKnownLocked(req.GetSidePointer()) {
		return &pb.SyncupSideReply{
			AgentReply: agentReply(common.ReplyCodeUnknownObject,
				key+" is not in the last SyncupDn.side_pointer_list"),
		}, nil
	}
	code, details, apply := a.gateSyncupLocked(key, req.GetRevision())
	if apply {
		a.applyLocked(ctx, key, req.GetRevision(), req)
		a.applyFenceLocked(req.GetSidePointer().GetSpId())
		a.saveStateLocked(ctx)
	}
	if refusesSyncup(code) {
		return &pb.SyncupSideReply{
			AgentReply: agentReply(code, details),
			Revision:   a.syncupRevisionLocked(key, code),
		}, nil
	}
	info := a.sideInfoLocked(key)
	stamp, saveTime := a.syncupStampLocked(
		ctx, key, code, details, info, apply)
	return &pb.SyncupSideReply{
		AgentReply: agentReply(code, details),
		Revision:   a.syncupRevisionLocked(key, code),
		SideInfo:   info,
		ObsStamp:   stamp,
		SaveTime:   saveTime,
	}, nil
}

// GetDnInfo returns the same DnInfo the CheckDn stream reports.
func (a *Agent) GetDnInfo(
	ctx context.Context, req *pb.GetDnInfoRequest,
) (*pb.GetDnInfoReply, error) {
	gen, err := a.arrive(ctx, MethodGetDnInfo, DnKey, recvInfoRead, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangUnary(ctx, DnKey); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)
	ans := a.readLocked(DnKey, true, false, callTraceId(ctx),
		func() proto.Message { return a.dnInfoLocked() })
	info, _ := ans.info.(*pb.DnInfo)
	return &pb.GetDnInfoReply{
		AgentReply: agentReply(ans.code, ans.details),
		Revision:   ans.revision,
		DnInfo:     info,
		ObsStamp:   ans.stamp,
	}, nil
}

// GetSideInfo returns the same SideInfo the CheckSide stream reports.
func (a *Agent) GetSideInfo(
	ctx context.Context, req *pb.GetSideInfoRequest,
) (*pb.GetSideInfoReply, error) {
	key := sideObjKey(req.GetSidePointer())
	gen, err := a.arrive(ctx, MethodGetSideInfo, key, recvInfoRead, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangUnary(ctx, key); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)

	ans := a.readLocked(key, a.sideKnownLocked(req.GetSidePointer()), false,
		callTraceId(ctx),
		func() proto.Message { return a.sideInfoLocked(key) })
	info, _ := ans.info.(*pb.SideInfo)
	return &pb.GetSideInfoReply{
		AgentReply: agentReply(ans.code, ans.details),
		Revision:   ans.revision,
		SideInfo:   info,
		ObsStamp:   ans.stamp,
	}, nil
}

// CheckDn serves the DN health stream: one reply per request, never an
// unsolicited message, with the *Info delivered per the change-only rule of
// architecture.md, Check streams.
func (a *Agent) CheckDn(
	stream grpc.BidiStreamingServer[pb.CheckDnRequest, pb.CheckDnReply],
) error {
	ctx := stream.Context()
	track, err := a.openStream(ctx, MethodCheckDn)
	if err != nil {
		return err
	}
	defer a.endStream(track)
	tracker := &infoTracker{}
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := a.arriveRound(ctx, track, DnKey, req); err != nil {
			return err
		}
		drop, err := a.waitForRound(
			agent.CheckRoundCtx(ctx, req.GetTraceId()), DnKey)
		if err != nil {
			return err
		}
		if drop {
			return dropStreamError()
		}
		a.mu.Lock()
		if err := a.liveLocked(ctx, track.gen); err != nil {
			a.mu.Unlock()
			return err
		}
		a.reloadStateLocked(ctx)
		ans := a.readLocked(DnKey, true, true, req.GetTraceId(),
			func() proto.Message { return a.dnInfoLocked() })
		a.mu.Unlock()

		reply := &pb.CheckDnReply{
			AgentReply: agentReply(ans.code, ans.details),
			Revision:   ans.revision,
			ObsStamp:   ans.stamp,
		}
		info, _ := ans.info.(*pb.DnInfo)
		if !ans.noObs && tracker.include(req.GetShowInfo(), info) {
			reply.DnInfo = info
		}
		if err := stream.Send(reply); err != nil {
			return err
		}
	}
}

// CheckSide serves one side's health stream; a side pointer absent from the
// last SyncupDn is refused with ReplyCodeUnknownObject on every round
// (dnv-worker.md, Integration test plan, The fake agent).
func (a *Agent) CheckSide(
	stream grpc.BidiStreamingServer[pb.CheckSideRequest, pb.CheckSideReply],
) error {
	ctx := stream.Context()
	track, err := a.openStream(ctx, MethodCheckSide)
	if err != nil {
		return err
	}
	defer a.endStream(track)
	tracker := &infoTracker{}
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		key := sideObjKey(req.GetSidePointer())
		if err := a.arriveRound(ctx, track, key, req); err != nil {
			return err
		}
		drop, err := a.waitForRound(
			agent.CheckRoundCtx(ctx, req.GetTraceId()), key)
		if err != nil {
			return err
		}
		if drop {
			return dropStreamError()
		}
		a.mu.Lock()
		if err := a.liveLocked(ctx, track.gen); err != nil {
			a.mu.Unlock()
			return err
		}
		a.reloadStateLocked(ctx)
		ans := a.readLocked(key, a.sideKnownLocked(req.GetSidePointer()), true,
			req.GetTraceId(),
			func() proto.Message { return a.sideInfoLocked(key) })
		a.mu.Unlock()

		reply := &pb.CheckSideReply{
			AgentReply: agentReply(ans.code, ans.details),
			Revision:   ans.revision,
			ObsStamp:   ans.stamp,
		}
		info, _ := ans.info.(*pb.SideInfo)
		if !ans.noObs && tracker.include(req.GetShowInfo(), info) {
			reply.SideInfo = info
		}
		if err := stream.Send(reply); err != nil {
			return err
		}
	}
}

// ---------------------------------------------------------------------------
// service ControllerNodeAgent
// ---------------------------------------------------------------------------

// GetCnSize replies the configured size (the worker never calls it).
func (a *Agent) GetCnSize(
	ctx context.Context, req *pb.GetCnSizeRequest,
) (*pb.GetCnSizeReply, error) {
	gen, err := a.arrive(ctx, MethodGetCnSize, CnKey, recvNone, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangUnary(ctx, CnKey); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	return &pb.GetCnSizeReply{Size: a.sizeLocked()}, nil
}

// SyncupCn implements the revision gate for the "cn" object (dnv-worker.md,
// Integration test plan, The fake agent) and drops the cntlrs that disappeared
// from the pointer list (the Full sync rule of architecture.md, Common agent
// rules).
func (a *Agent) SyncupCn(
	ctx context.Context, req *pb.SyncupCnRequest,
) (*pb.SyncupCnReply, error) {
	gen, err := a.arrive(ctx, MethodSyncupCn, CnKey, recvSyncup, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangSyncup(ctx, CnKey); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)

	if stamp, ok := a.startingStampLocked(CnKey); ok {
		return &pb.SyncupCnReply{
			AgentReply: agentReply(common.ReplyCodeStarting, detailsStarting),
			ObsStamp:   stamp,
		}, nil
	}
	code, details, apply := a.gateSyncupLocked(CnKey, req.GetRevision())
	if apply {
		a.applyLocked(ctx, CnKey, req.GetRevision(), req)
		keep := make(map[string]bool, len(req.GetCntlrPointerList()))
		for _, ptr := range req.GetCntlrPointerList() {
			keep[cntlrObjKey(ptr)] = true
		}
		a.pruneLocked(cntlrObjPrefix, keep)
		a.saveStateLocked(ctx)
	}
	if refusesSyncup(code) {
		return &pb.SyncupCnReply{
			AgentReply: agentReply(code, details),
			Revision:   a.syncupRevisionLocked(CnKey, code),
		}, nil
	}
	info := a.cnInfoLocked()
	stamp, saveTime := a.syncupStampLocked(
		ctx, CnKey, code, details, info, apply)
	return &pb.SyncupCnReply{
		AgentReply: agentReply(code, details),
		Revision:   a.syncupRevisionLocked(CnKey, code),
		CnInfo:     info,
		ObsStamp:   stamp,
		SaveTime:   saveTime,
	}, nil
}

// codeStaleTerm is the code of a SyncupCntlr refused for a term below the
// one the cn holds for the cntlr: the request is older than what the agent
// holds, as for a stale revision.
const codeStaleTerm = common.ReplyCodeStaleTerm

// SyncupCntlr implements the ordering gate (a cntlr absent from the last
// SyncupCn is ReplyCodeUnknownObject), the revision gate (dnv-worker.md,
// Integration test plan, The fake agent) and the term gate: the cn agent
// refuses a request whose term is below the term it holds for the cntlr,
// the highest term an applied request carried, so that it never serves an
// old term again. A request with term zero, which a pool with no primary
// sends, names no term and passes it.
func (a *Agent) SyncupCntlr(
	ctx context.Context, req *pb.SyncupCntlrRequest,
) (*pb.SyncupCntlrReply, error) {
	key := cntlrObjKey(req.GetCntlrPointer())
	gen, err := a.arrive(ctx, MethodSyncupCntlr, key, recvSyncup, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangSyncup(ctx, key); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)

	if stamp, ok := a.startingStampLocked(key); ok {
		return &pb.SyncupCntlrReply{
			AgentReply: agentReply(common.ReplyCodeStarting, detailsStarting),
			ObsStamp:   stamp,
		}, nil
	}
	if !a.cntlrKnownLocked(req.GetCntlrPointer()) {
		return &pb.SyncupCntlrReply{
			AgentReply: agentReply(common.ReplyCodeUnknownObject,
				key+" is not in the last SyncupCn.cntlr_pointer_list"),
		}, nil
	}
	code, details, apply := a.gateSyncupLocked(key, req.GetRevision())
	if held := a.terms[key]; apply && req.GetTerm() != 0 &&
		req.GetTerm() < held {
		code, details, apply = codeStaleTerm, fmt.Sprintf(
			"stale term %d < held term %d", req.GetTerm(), held), false
	}
	if apply {
		a.applyLocked(ctx, key, req.GetRevision(), req)
		a.terms[key] = max(a.terms[key], req.GetTerm())
		a.saveStateLocked(ctx)
	}
	if refusesSyncup(code) {
		return &pb.SyncupCntlrReply{
			AgentReply: agentReply(code, details),
			Revision:   a.syncupRevisionLocked(key, code),
		}, nil
	}
	// The converge of an accepted request builds again what a restart of
	// the data plane took.
	delete(a.rebuildDue, key)
	info := a.cntlrInfoLocked(key)
	stamp, saveTime := a.syncupStampLocked(
		ctx, key, code, details, info, apply)
	return &pb.SyncupCntlrReply{
		AgentReply: agentReply(code, details),
		Revision:   a.syncupRevisionLocked(key, code),
		CntlrInfo:  info,
		BmInfoList: a.cntlrBmInfoListLocked(key),
		ObsStamp:   stamp,
		SaveTime:   saveTime,
	}, nil
}

// PushCloneBitmap records one clone-bitmap chunk behind the push gate
// (dnv-worker.md, Integration test plan, The fake agent), at the
// (src_slice_idx, bm_idx) pair the request addresses it by (architecture.md,
// Bitmap push protocol); the applied set is reported as the chunk_id_list of
// the next SyncupCntlr reply's bm_info_list.
func (a *Agent) PushCloneBitmap(
	ctx context.Context, req *pb.PushCloneBitmapRequest,
) (*pb.PushCloneBitmapReply, error) {
	key := cntlrObjKey(req.GetCntlrPointer())
	gen, err := a.arrive(ctx, MethodPushCloneBitmap, key, recvPush, req)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)

	known := a.cntlrKnownLocked(req.GetCntlrPointer()) &&
		a.cloneKnownLocked(key, req.GetCloneId())
	code, details := a.gatePushLocked(key, req.GetCloneId(), known)
	if code == 0 {
		a.state[key].putChunk(req.GetCloneId(),
			cloneChunkKey(req.GetSrcSliceIdx(), req.GetBmIdx()),
			len(req.GetBitmap()))
		a.saveStateLocked(ctx)
	}
	return &pb.PushCloneBitmapReply{
		AgentReply: agentReply(code, details),
	}, nil
}

// GetCnInfo returns the same CnInfo the CheckCn stream reports.
func (a *Agent) GetCnInfo(
	ctx context.Context, req *pb.GetCnInfoRequest,
) (*pb.GetCnInfoReply, error) {
	gen, err := a.arrive(ctx, MethodGetCnInfo, CnKey, recvInfoRead, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangUnary(ctx, CnKey); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)
	ans := a.readLocked(CnKey, true, false, callTraceId(ctx),
		func() proto.Message { return a.cnInfoLocked() })
	info, _ := ans.info.(*pb.CnInfo)
	return &pb.GetCnInfoReply{
		AgentReply: agentReply(ans.code, ans.details),
		Revision:   ans.revision,
		CnInfo:     info,
		ObsStamp:   ans.stamp,
	}, nil
}

// GetCntlrInfo returns the same CntlrInfo the CheckCntlr stream reports.
func (a *Agent) GetCntlrInfo(
	ctx context.Context, req *pb.GetCntlrInfoRequest,
) (*pb.GetCntlrInfoReply, error) {
	key := cntlrObjKey(req.GetCntlrPointer())
	gen, err := a.arrive(ctx, MethodGetCntlrInfo, key, recvInfoRead, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangUnary(ctx, key); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)

	ans := a.readLocked(key, a.cntlrKnownLocked(req.GetCntlrPointer()),
		false, callTraceId(ctx),
		func() proto.Message { return a.cntlrInfoLocked(key) })
	info, _ := ans.info.(*pb.CntlrInfo)
	return &pb.GetCntlrInfoReply{
		AgentReply: agentReply(ans.code, ans.details),
		Revision:   ans.revision,
		CntlrInfo:  info,
		ObsStamp:   ans.stamp,
	}, nil
}

// GetThinDeviceBm answers the bitmap read of one volume in one slice as
// the cn agent does, from the cntlr's last accepted request (the worker
// never calls it): bit k of the window is set where cluster
// start_cluster+k of the slice's part of the volume holds no data and clear
// where it holds some, LSB first, the pad bits clear (architecture.md,
// Has-data bitmap math); a cluster_cnt of zero reads to the end of the
// part, the volume's size over the slice count in the pool's store
// clusters. No cluster holds data unless the thin_bms lever's Allocated
// names it. A read is refused, FAILED_PRECONDITION, as the cn agent's
// volumeQuiet refuses it, unless the cntlr serves as the primary, every
// namespace of the volume is parked and drained, and no clone of the
// request copies into the volume (none names it its destination, or its
// clones lever says Detached), or when the lever's Refusal says so; an
// unknown cntlr, volume or slice is NOT_FOUND and a window past the part
// INVALID_ARGUMENT. The cn's hang lever holds the call and the Starting
// lever of the cn or the cntlr fails it Unavailable (dnagent.md SH33).
func (a *Agent) GetThinDeviceBm(
	ctx context.Context, req *pb.GetThinDeviceBmRequest,
) (*pb.GetThinDeviceBmReply, error) {
	gen, err := a.arrive(ctx, MethodGetThinDeviceBm, CnKey, recvNone, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangUnary(ctx, CnKey); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)
	key := CntlrKey(req.GetSpId(), req.GetCntlrId())
	if err := a.startingErrLocked(CnKey, key); err != nil {
		return nil, err
	}
	bitmap, err := a.thinDeviceBmLocked(key, req)
	if err != nil {
		return nil, err
	}
	return &pb.GetThinDeviceBmReply{Bitmap: bitmap}, nil
}

// thinDeviceBmLocked is GetThinDeviceBm's read under the lock.
func (a *Agent) thinDeviceBmLocked(
	key string, req *pb.GetThinDeviceBmRequest,
) ([]byte, error) {
	ptr := &pb.CntlrPointer{SpId: req.GetSpId(), CntlrId: req.GetCntlrId()}
	var r *cntlrReading
	if a.cntlrKnownLocked(ptr) {
		r = a.cntlrReadingLocked(key)
	}
	if r == nil {
		return nil, status.Errorf(codes.NotFound,
			"%s holds no stored request", key)
	}
	if !r.serving {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s does not serve as the primary", key)
	}
	var td *pb.ThinDevice
	for _, candidate := range r.req.GetTdList() {
		if candidate.GetTdId() == req.GetTdId() {
			td = candidate
		}
	}
	sliceCnt := uint64(len(r.req.GetIdToSlice()))
	if td == nil || uint64(req.GetSliceIdx()) >= sliceCnt {
		return nil, status.Errorf(codes.NotFound,
			"%s holds no thin device %d with a slice %d", key,
			req.GetTdId(), req.GetSliceIdx())
	}
	for nsId, ns := range r.namespacesOf(td.GetTdId()) {
		if !r.info.GetNsIdToGateInfo()[nsId].GetParkedDrained() {
			return nil, status.Errorf(codes.FailedPrecondition,
				"namespace %d (index %d) of thin device %d is not parked "+
					"and drained", nsId, ns.GetNsIdx(), td.GetTdId())
		}
	}
	for _, clone := range r.req.GetCloneList() {
		if clone.GetDstTdId() != td.GetTdId() {
			continue
		}
		if r.ob == nil || !r.ob.Clones[clone.GetCloneId()].Detached {
			return nil, status.Errorf(codes.FailedPrecondition,
				"thin device %d: clone %d still copies into the volume",
				td.GetTdId(), clone.GetCloneId())
		}
	}
	var lever ThinBmLever
	if r.ob != nil {
		lever = r.ob.ThinBms[td.GetTdId()]
	}
	if lever.Refusal != "" {
		return nil, status.Error(codes.FailedPrecondition, lever.Refusal)
	}
	end := td.GetSize() / sliceCnt / r.clusterSize()
	start := req.GetStartCluster()
	if start > end {
		return nil, status.Errorf(codes.InvalidArgument,
			"start_cluster %d is past the slice's %d clusters", start, end)
	}
	cnt := req.GetClusterCnt()
	if cnt == 0 {
		cnt = end - start
	}
	if cnt > end-start {
		return nil, status.Errorf(codes.InvalidArgument,
			"cluster_cnt %d from %d is past the slice's %d clusters", cnt,
			start, end)
	}
	bitmap := make([]byte, (cnt+7)/8)
	for k := range cnt {
		bitmap[k/8] |= 1 << (k % 8)
	}
	for _, cluster := range lever.Allocated {
		if cluster >= start && cluster-start < cnt {
			k := cluster - start
			bitmap[k/8] &^= 1 << (k % 8)
		}
	}
	return bitmap, nil
}

// GetCnStore answers the desired state the fake holds, as the cn agent does:
// its node's last accepted SyncupCnRequest, when it is of
// the asked cluster and, for a non-zero cn_id, of that node, with a summary
// of each cntlr its pointer list names that holds a request; any other ask
// is an unknown object. The node's Starting lever answers the starting
// code and its reply_code lever forces the code, with no node, and its hang
// lever holds the call. The call is recorded as an info read of the node.
func (a *Agent) GetCnStore(
	ctx context.Context, req *pb.GetCnStoreRequest,
) (*pb.GetCnStoreReply, error) {
	gen, err := a.arrive(ctx, MethodGetCnStore, CnKey, recvInfoRead, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangUnary(ctx, CnKey); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)
	if _, ok := a.startingStampLocked(CnKey); ok {
		return &pb.GetCnStoreReply{AgentReply: agentReply(
			common.ReplyCodeStarting, detailsStarting)}, nil
	}
	if code := a.forcedCodeLocked(CnKey); code != 0 {
		return &pb.GetCnStoreReply{
			AgentReply: agentReply(code, detailsForcedCode)}, nil
	}
	cnReq, _ := a.requestLocked(CnKey).(*pb.SyncupCnRequest)
	if cnReq == nil || cnReq.GetClusterId() != req.GetClusterId() ||
		(req.GetCnId() != 0 && cnReq.GetCnId() != req.GetCnId()) {
		return &pb.GetCnStoreReply{AgentReply: agentReply(
			common.ReplyCodeUnknownObject, fmt.Sprintf(
				"no cn of cluster %d held", req.GetClusterId()))}, nil
	}
	stored := &pb.GetCnStoreReply_StoredCn{
		CnId:             cnReq.GetCnId(),
		Revision:         cnReq.GetRevision(),
		CntlrPointerList: cnReq.GetCntlrPointerList(),
	}
	for _, ptr := range cnReq.GetCntlrPointerList() {
		cntlrReq, _ := a.requestLocked(cntlrObjKey(ptr)).(*pb.SyncupCntlrRequest)
		if cntlrReq != nil {
			stored.CntlrList = append(stored.CntlrList,
				storedCntlrOf(cntlrReq))
		}
	}
	return &pb.GetCnStoreReply{
		AgentReply: agentReply(0, ""),
		CnList:     []*pb.GetCnStoreReply_StoredCn{stored},
	}, nil
}

// storedCntlrOf sums up one cntlr's last accepted request as the cn agent
// does for GetCnStore: its pointer, revision and role, its thin devices, its
// subsystems' NQNs in order, its namespaces and the parked ones in order,
// and the largest side id and the count of the sides of every leg of the
// slices' groups and of each repair's and each migration's new leg.
func storedCntlrOf(
	req *pb.SyncupCntlrRequest,
) *pb.GetCnStoreReply_StoredCntlr {
	nqns := slices.Sorted(maps.Keys(req.GetNqnToSubsystem()))
	var legs []*pb.Leg
	for _, slice := range req.GetIdToSlice() {
		for _, grp := range slice.GetMetaGrpList() {
			legs = append(legs, grp.GetLegList()...)
		}
		for _, grp := range slice.GetDataGrpList() {
			legs = append(legs, grp.GetLegList()...)
		}
	}
	for _, rep := range req.GetNameToRepair() {
		legs = append(legs, rep.GetNewLegList()...)
	}
	for _, migr := range req.GetNameToMigration() {
		if leg := migr.GetNewLeg(); leg != nil {
			legs = append(legs, leg)
		}
	}
	var maxSideId, sideCnt uint64
	for _, leg := range legs {
		for _, side := range leg.GetSideList() {
			maxSideId = max(maxSideId, side.GetSideId())
			sideCnt++
		}
	}
	var nsIds, parked []uint64
	for _, nqn := range nqns {
		for _, ns := range req.GetNqnToSubsystem()[nqn].GetNsList() {
			nsIds = append(nsIds, ns.GetNsId())
			if nsParkedOf(req, ns) {
				parked = append(parked, ns.GetNsId())
			}
		}
	}
	slices.Sort(nsIds)
	slices.Sort(parked)
	return &pb.GetCnStoreReply_StoredCntlr{
		CntlrPointer:   req.GetCntlrPointer(),
		Revision:       req.GetRevision(),
		Primary:        req.GetCntlr().GetPrimary(),
		TdList:         req.GetTdList(),
		NqnList:        nqns,
		MaxSideId:      maxSideId,
		SideCnt:        sideCnt,
		ParkedNsIdList: parked,
		NsIdList:       nsIds,
	}
}

// nsParkedOf is the park by the records alone, the rule of the cn agent's
// GetCnStore parked list (agent/cnagent nsParked), which a fake cannot
// import, and so of the fake's GetCnStore: a namespace is parked iff its
// flag says so or an auto_suspend transfer names it, unless an auto_resume
// clone that is not deleting fills its volume, parented or not. A deleting
// clone, which the request carries until its record goes (dnv-worker.md
// CLD5, CLD14), unparks nothing: its latch cleared the destination's
// suspended flags already. The fake's readings park by the cn agent's pass
// rule (cntlrReading.parkedNs, cnagent.md CN41), which parks more: an
// auto_resume clone whose copy has not started unparks nothing there.
func nsParkedOf(req *pb.SyncupCntlrRequest, ns *pb.Namespace) bool {
	return nsParkedBy(req, ns, nil)
}

// nsParkedBy is nsParkedOf where an auto_resume clone that is not deleting
// unparks its destination only when unparks says so; nil unparks every such
// clone.
func nsParkedBy(req *pb.SyncupCntlrRequest, ns *pb.Namespace,
	unparks func(*pb.Clone) bool) bool {
	for _, clone := range req.GetCloneList() {
		if clone.GetAutoResume() && !clone.GetDeleting() &&
			clone.GetDstTdId() == ns.GetTdId() &&
			(unparks == nil || unparks(clone)) {
			return false
		}
	}
	if ns.GetSuspended() {
		return true
	}
	for _, xfer := range req.GetXferList() {
		if !xfer.GetAutoSuspend() || xfer.GetOriNsIdx() != ns.GetNsIdx() {
			continue
		}
		for _, candidate := range req.GetNqnToSubsystem()[xfer.GetOriNqn()].
			GetNsList() {
			if candidate.GetNsId() == ns.GetNsId() {
				return true
			}
		}
	}
	return false
}

// CheckCn serves the CN health stream, one reply per request.
func (a *Agent) CheckCn(
	stream grpc.BidiStreamingServer[pb.CheckCnRequest, pb.CheckCnReply],
) error {
	ctx := stream.Context()
	track, err := a.openStream(ctx, MethodCheckCn)
	if err != nil {
		return err
	}
	defer a.endStream(track)
	tracker := &infoTracker{}
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := a.arriveRound(ctx, track, CnKey, req); err != nil {
			return err
		}
		drop, err := a.waitForRound(
			agent.CheckRoundCtx(ctx, req.GetTraceId()), CnKey)
		if err != nil {
			return err
		}
		if drop {
			return dropStreamError()
		}
		a.mu.Lock()
		if err := a.liveLocked(ctx, track.gen); err != nil {
			a.mu.Unlock()
			return err
		}
		a.reloadStateLocked(ctx)
		ans := a.readLocked(CnKey, true, true, req.GetTraceId(),
			func() proto.Message { return a.cnInfoLocked() })
		a.mu.Unlock()

		reply := &pb.CheckCnReply{
			AgentReply: agentReply(ans.code, ans.details),
			Revision:   ans.revision,
			ObsStamp:   ans.stamp,
		}
		info, _ := ans.info.(*pb.CnInfo)
		if !ans.noObs && tracker.include(req.GetShowInfo(), info) {
			reply.CnInfo = info
		}
		if err := stream.Send(reply); err != nil {
			return err
		}
	}
}

// CheckCntlr serves one cntlr's health stream; a cntlr absent from the last
// SyncupCn is refused with ReplyCodeUnknownObject on every round
// (dnv-worker.md, Integration test plan, The fake agent).
func (a *Agent) CheckCntlr(
	stream grpc.BidiStreamingServer[pb.CheckCntlrRequest, pb.CheckCntlrReply],
) error {
	ctx := stream.Context()
	track, err := a.openStream(ctx, MethodCheckCntlr)
	if err != nil {
		return err
	}
	defer a.endStream(track)
	tracker := &infoTracker{}
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		key := cntlrObjKey(req.GetCntlrPointer())
		if err := a.arriveRound(ctx, track, key, req); err != nil {
			return err
		}
		drop, err := a.waitForRound(
			agent.CheckRoundCtx(ctx, req.GetTraceId()), key)
		if err != nil {
			return err
		}
		if drop {
			return dropStreamError()
		}
		a.mu.Lock()
		if err := a.liveLocked(ctx, track.gen); err != nil {
			a.mu.Unlock()
			return err
		}
		a.reloadStateLocked(ctx)
		ans := a.readLocked(key, a.cntlrKnownLocked(req.GetCntlrPointer()), true,
			req.GetTraceId(),
			func() proto.Message { return a.cntlrInfoLocked(key) })
		a.mu.Unlock()

		reply := &pb.CheckCntlrReply{
			AgentReply: agentReply(ans.code, ans.details),
			Revision:   ans.revision,
			ObsStamp:   ans.stamp,
		}
		info, _ := ans.info.(*pb.CntlrInfo)
		if !ans.noObs && tracker.include(req.GetShowInfo(), info) {
			reply.CntlrInfo = info
		}
		if err := stream.Send(reply); err != nil {
			return err
		}
	}
}
