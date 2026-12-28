package agentfake

import (
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// The fake against the real agents (dnv-worker.md, Integration test plan,
// The fake against the real agents)
// ---------------------------------------------------------------------------

// RealDiff is one way the fake may answer otherwise than a real agent in
// the comparison tests of agent/cnagent and agent/dnagent, which drive a
// real agent and the fake through the same syncups and rounds: a row only
// one of them reports, or a row both report with another status or reason,
// each named with the exact status and reason of each row that is there; or
// a code the real agent answers a syncup with where the fake answers zero.
// Each holds only in the request state its When names, and carries the rule
// by which a worker test run on the fake stays true despite it. Only the
// ResInfo rows, the codes and the revisions are compared: a field that is no
// row, such as a mirror reading's slots, is not.
type RealDiff struct {
	// Info is the message the difference is in: "CntlrInfo", "CnInfo",
	// "SideInfo" or "DnInfo" for a row, or a reply's message name for a
	// code.
	Info string
	// Rows are the rows' fields, the first part of each key (RowsOf); none
	// for a code.
	Rows []string
	// When are the states of the object's last accepted request in which
	// the entry holds, every one of them (Conds); none is every state.
	When []Cond
	// Real and Fake are the status and reason of the real agent's row and
	// of the fake's; nil is no row.
	Real, Fake *RowState
	// Code is the code the real agent answers where the fake answers zero.
	Code uint32
	// Rule is why the difference changes no verdict a worker test reads.
	Rule string
}

// RowState is a row's status and reason.
type RowState struct {
	Status pb.ResStatus
	Reason pb.ResReason
}

// Cond is one state of an object's request that an entry of RealDiffs may
// hold in.
type Cond string

const (
	// CondPrimary and CondStandby: the cntlr's request makes it the primary
	// (cntlr.primary set, disabled or not), or not.
	CondPrimary Cond = "primary"
	CondStandby Cond = "standby"
	// CondLevelHoldsClone: the cntlr's request carries a clone at a level
	// at or above SP_LEVEL_NO_CLONE.
	CondLevelHoldsClone Cond = "level holds a clone"
	// CondUnflipped: the side's request says it is not provisioned yet
	// (architecture.md, Side provisioning protocol).
	CondUnflipped Cond = "unflipped"
)

// Conds are the states an object's last accepted request is in.
type Conds map[Cond]bool

// CntlrConds are the states of a cntlr's request.
func CntlrConds(req *pb.SyncupCntlrRequest) Conds {
	conds := Conds{CondStandby: true}
	if req.GetCntlr().GetPrimary() {
		conds = Conds{CondPrimary: true}
	}
	if len(req.GetCloneList()) > 0 &&
		req.GetSpLevel() >= pb.SpLevel_SP_LEVEL_NO_CLONE {
		conds[CondLevelHoldsClone] = true
	}
	return conds
}

// SideConds are the states of a side's request.
func SideConds(req *pb.SyncupSideRequest) Conds {
	conds := Conds{}
	if !req.GetSideConf().GetProvisioned() {
		conds[CondUnflipped] = true
	}
	return conds
}

// RealDiffs are the allowed differences. A comparison test fails on a
// difference no entry names, and on an entry of its role that it never
// meets, so the table holds what the fake does. It holds none: the fake
// derives every row the real agents report, as the real agents report it.
var RealDiffs = []RealDiff{}

// RowDiff is one row in which two infos differ: the text that says how, and
// the index in RealDiffs of the entry that allows it, -1 when none does.
type RowDiff struct {
	Text    string
	Allowed int
}

// stateOf is a row's status and reason, nil for no row.
func stateOf(row *pb.ResInfo) *RowState {
	if row == nil {
		return nil
	}
	return &RowState{Status: row.GetStatus(), Reason: row.GetReason()}
}

// sameState reports whether two row states, nil for no row, are equal.
func sameState(a, b *RowState) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// CompareRows compares the rows of the real agent's info and the fake's,
// both of the message infoName names, of an object whose last accepted
// request is in the states conds names, and returns every row they differ
// in, in key order. An entry of RealDiffs allows a row's difference only
// when it names the row's field, holds in every state its When names, and
// gives the exact status and reason of each row that is there.
func CompareRows(infoName string, conds Conds, real, fake any) []RowDiff {
	realRows, fakeRows := RowsOf(real), RowsOf(fake)
	keys := make([]string, 0, len(realRows)+len(fakeRows))
	for key := range realRows {
		keys = append(keys, key)
	}
	for key := range fakeRows {
		if _, ok := realRows[key]; !ok {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	var out []RowDiff
	for _, key := range keys {
		r, f := realRows[key], fakeRows[key]
		rs, fs := stateOf(r), stateOf(f)
		if sameState(rs, fs) {
			continue
		}
		var text string
		switch {
		case f == nil:
			text = fmt.Sprintf("%s %s: the real agent reports %s %s (%q), "+
				"the fake no row", infoName, key, r.GetStatus(),
				r.GetReason(), r.GetDetails())
		case r == nil:
			text = fmt.Sprintf("%s %s: the fake reports %s %s (%q), the "+
				"real agent no row", infoName, key, f.GetStatus(),
				f.GetReason(), f.GetDetails())
		default:
			text = fmt.Sprintf("%s %s: the real agent reports %s %s (%q), the "+
				"fake %s %s (%q)", infoName, key, r.GetStatus(), r.GetReason(),
				r.GetDetails(), f.GetStatus(), f.GetReason(), f.GetDetails())
		}
		field, _, _ := strings.Cut(key, ".")
		allowed := slices.IndexFunc(RealDiffs, func(d RealDiff) bool {
			if d.Info != infoName || !slices.Contains(d.Rows, field) ||
				!sameState(d.Real, rs) || !sameState(d.Fake, fs) {
				return false
			}
			for _, cond := range d.When {
				if !conds[cond] {
					return false
				}
			}
			return true
		})
		out = append(out, RowDiff{Text: text, Allowed: allowed})
	}
	return out
}

// CompareCode compares the code the real agent answered a syncup with,
// whose reply is of the message replyName, with the fake's; ok is false
// when the two are equal.
func CompareCode(replyName string, real, fake uint32) (RowDiff, bool) {
	if real == fake {
		return RowDiff{}, false
	}
	allowed := -1
	if fake == 0 {
		allowed = slices.IndexFunc(RealDiffs, func(d RealDiff) bool {
			return d.Info == replyName && len(d.Rows) == 0 && d.Code == real
		})
	}
	return RowDiff{
		Text: fmt.Sprintf("%s: the real agent answers code %d, the fake %d",
			replyName, real, fake),
		Allowed: allowed,
	}, true
}

// RowsOf is every ResInfo row of an *Info message at any depth, by its key:
// the field's name, and for a map entry the map's key after a dot, as in
// "grp_id_to_mirror.6" or "td_id_to_volume.9.slice_id_to_lvol.2". A nil
// info has no row.
func RowsOf(info any) map[string]*pb.ResInfo {
	out := make(map[string]*pb.ResInfo)
	msg, ok := info.(proto.Message)
	if !ok || msg == nil {
		return out
	}
	if m := msg.ProtoReflect(); m.IsValid() {
		walkRows("", m, out)
	}
	return out
}

func walkRows(prefix string, m protoreflect.Message, out map[string]*pb.ResInfo) {
	if row, ok := m.Interface().(*pb.ResInfo); ok {
		out[prefix] = row
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		name := string(fd.Name())
		if prefix != "" {
			name = prefix + "." + name
		}
		switch {
		case fd.IsMap():
			if fd.MapValue().Message() == nil {
				return true
			}
			v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
				walkRows(name+"."+k.String(), mv.Message(), out)
				return true
			})
		case fd.IsList():
			if fd.Message() == nil {
				return true
			}
			for i := range v.List().Len() {
				walkRows(fmt.Sprintf("%s.%d", name, i), v.List().Get(i).Message(), out)
			}
		case fd.Message() != nil:
			walkRows(name, v.Message(), out)
		}
		return true
	})
}
