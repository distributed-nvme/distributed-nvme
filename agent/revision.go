package agent

import (
	"fmt"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// GateRevision returns nil when the request may be applied (incoming >=
// stored; equal means idempotent re-apply) and a rejection AgentReply for a
// stale revision (SH8).
func GateRevision(stored uint64, incoming uint64) *pb.AgentReply {
	if incoming < stored {
		return &pb.AgentReply{
			Code: common.ReplyCodeStaleRevision,
			Details: fmt.Sprintf(
				"stale revision %d < stored %d", incoming, stored),
		}
	}
	return nil
}

// UnknownObjectReply builds the SH9 rejection for an object the agent does
// not know; details names the missing pointer/id, cut to the row text cap
// (CutAgentText).
func UnknownObjectReply(format string, args ...any) *pb.AgentReply {
	return &pb.AgentReply{
		Code:    common.ReplyCodeUnknownObject,
		Details: CutAgentText(fmt.Sprintf(format, args...)),
	}
}

// SaveFailedReply refuses a request the gates admitted whose save to the
// local store failed (SH5): details carry err, the save's error, cut to the
// row text cap (CutAgentText).
func SaveFailedReply(err error) *pb.AgentReply {
	return &pb.AgentReply{
		Code:    common.ReplyCodeSaveFailed,
		Details: CutAgentText(fmt.Sprintf("saving the request failed: %v", err)),
	}
}

// OkReply is the AgentReply of an accepted request (code 0). Per-resource
// failures never travel here — they ride in the *Info (SH14).
func OkReply() *pb.AgentReply {
	return &pb.AgentReply{}
}

// InvalidConfReply and the codes above refuse a request. LeftoverReply is the
// one AgentReply that does not: the request was applied, the desired state is
// stored and the converge built what it could, but the node still holds objects
// the desired state does not want — or an enumeration of what exists did not
// answer, which is the same thing as far as the caller is concerned, because
// an unanswered enumeration cannot prove the node is clean. An agent also
// reports through it a condition whose remedy is a re-sent Syncup*, so that
// the worker re-sends it (architecture.md, Teardown by sweep); each arrives
// among the failures, rendered like an enumeration that did not answer.
//
// A leftover is the one per-resource outcome that cannot ride in the *Info
// rows (SH14): the rows are keyed by the ids of WANTED objects, and a
// leftover is by definition something nothing wanted names. It is never
// stored as work owed — the agent recomputes it by enumerating the node in
// every converge and every background read, and keeps it only as the code of
// the object's observation (SH28, SH29), so the worker's ordinary "re-sync
// while the code is non-zero" rule is the whole retry machinery for a
// leftover.
//
// details is bounded by its construction, not by the row text cap, so its
// head, "leftover(N): ", and its names stay whole: it names at most
// maxLeftoverNames objects and shows at most as many failure lines, each
// naming what failed whole and its error cut to the row text cap
// (CutAgentText), the rest counted in a tail, so one stuck node cannot
// produce an unbounded reply; the agent log carries every leftover and
// every failure whole every pass (SweepResult.Log).
func LeftoverReply(leftovers []string, failures []SweepFailure) *pb.AgentReply {
	var parts []string
	if len(leftovers) > 0 {
		shown := leftovers
		suffix := ""
		if len(shown) > maxLeftoverNames {
			shown = shown[:maxLeftoverNames]
			suffix = fmt.Sprintf(" [+%d more]",
				len(leftovers)-maxLeftoverNames)
		}
		parts = append(parts, fmt.Sprintf("leftover(%d): %s%s",
			len(leftovers), strings.Join(shown, ", "), suffix))
	}
	for idx, failure := range failures {
		if idx == maxLeftoverNames {
			parts = append(parts, fmt.Sprintf("[+%d more failures]",
				len(failures)-maxLeftoverNames))
			break
		}
		parts = append(parts, "enumeration failed: "+failure.What+": "+
			CutAgentText(failure.Cause))
	}
	return &pb.AgentReply{
		Code:    common.ReplyCodeLeftover,
		Details: strings.Join(parts, "; "),
	}
}

// maxLeftoverNames bounds LeftoverReply's details: the names it shows and
// the failure lines.
const maxLeftoverNames = 8
