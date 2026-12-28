// Tests of the library's helpers that need no etcd: the transport record
// and the namespace identity it plants, the sub-object id rules, where the
// epoch setters find their object, and what a clone's spec refuses before
// any etcd call.
package plant

import (
	"errors"
	"math"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

func TestNvmeTrConfOf(t *testing.T) {
	conf := nvmeTrConfOf("192.168.10.20:29600")
	if conf.GetTrAddr() != "192.168.10.20" {
		t.Fatalf("tr_addr = %q", conf.GetTrAddr())
	}
	// The node's own port, so two nodes on one host get distinct
	// NvmeTrConfs and a CdcEntry's transport list stays attributable
	// (worker_test.sh case D step 3).
	if conf.GetTrSvcId() != "29600" {
		t.Fatalf("tr_svc_id = %q, want %q", conf.GetTrSvcId(), "29600")
	}
	if other := nvmeTrConfOf("192.168.10.20:29700"); other.GetTrSvcId() ==
		conf.GetTrSvcId() {
		t.Fatalf("two nodes on one host share an NvmeTrConf")
	}
	// An address with no port still yields a usable default.
	if bare := nvmeTrConfOf("192.168.10.20"); bare.GetTrSvcId() != nvmeTrSvcId {
		t.Fatalf("bare addr tr_svc_id = %q", bare.GetTrSvcId())
	}
	if conf.GetTrType() != "tcp" || conf.GetAdrFam() != "ipv4" {
		t.Fatalf("tr_type/adr_fam = %q/%q",
			conf.GetTrType(), conf.GetAdrFam())
	}
}

func TestNsIdentityIsDeterministic(t *testing.T) {
	uuid, nguid := nsIdentity(1, 2, 3)
	again, againNguid := nsIdentity(1, 2, 3)
	if uuid != again || nguid != againNguid {
		t.Fatalf("nsIdentity is not deterministic")
	}
	other, _ := nsIdentity(1, 2, 4)
	if uuid == other {
		t.Fatalf("two namespaces share one uuid")
	}
	if len(nguid) != 32 {
		t.Fatalf("nguid %q is not 16 bytes of hex", nguid)
	}
	if len(uuid) != 36 || strings.Count(uuid, "-") != 4 {
		t.Fatalf("uuid %q is not RFC 4122 shaped", uuid)
	}
	if uuid[14] != '4' {
		t.Fatalf("uuid %q is not version 4", uuid)
	}
}

func TestContainsNameAndAdvanceNextId(t *testing.T) {
	if !containsName([]string{"a", "b"}, "b") {
		t.Fatalf("containsName missed an entry")
	}
	if containsName([]string{"a", "b"}, "c") {
		t.Fatalf("containsName invented an entry")
	}
	conf := &pb.SpConf{NextId: 5}
	advanceNextId(conf, 3)
	if conf.NextId != 5 {
		t.Fatalf("next_id went backwards to %d", conf.NextId)
	}
	advanceNextId(conf, 5, 9)
	if conf.NextId != 10 {
		t.Fatalf("next_id = %d, want 10", conf.NextId)
	}
}

// TestSetSliceEpoch pins where SetLegEpoch and SetSideEpoch find a leg or a
// side: in either group list and on any leg of a group, as the health ops
// do, touching that one object and nothing else.
func TestSetSliceEpoch(t *testing.T) {
	newSlice := func() *pb.Slice {
		return &pb.Slice{
			MetaGrpList: []*pb.Group{{
				GrpId: 1,
				LegList: []*pb.Leg{{
					LegId: 1, SideList: []*pb.Side{{SideId: 11}},
				}, {
					LegId: 2, ErrEpoch: 7,
					SideList: []*pb.Side{{SideId: 12, ErrEpoch: 8}},
				}},
			}},
			DataGrpList: []*pb.Group{{
				GrpId: 2,
				LegList: []*pb.Leg{{
					LegId: 3, SideList: []*pb.Side{{SideId: 13}},
				}},
			}},
		}
	}
	cases := []struct {
		kind  string
		id    uint64
		old   uint64
		found bool
		// read returns the epoch the case set, from a fresh walk.
		read func(*pb.Slice) uint64
	}{
		{"leg", 2, 7, true, func(s *pb.Slice) uint64 {
			return s.GetMetaGrpList()[0].GetLegList()[1].GetErrEpoch()
		}},
		{"leg", 3, 0, true, func(s *pb.Slice) uint64 {
			return s.GetDataGrpList()[0].GetLegList()[0].GetErrEpoch()
		}},
		{"side", 12, 8, true, func(s *pb.Slice) uint64 {
			return s.GetMetaGrpList()[0].GetLegList()[1].
				GetSideList()[0].GetErrEpoch()
		}},
		{"side", 13, 0, true, func(s *pb.Slice) uint64 {
			return s.GetDataGrpList()[0].GetLegList()[0].
				GetSideList()[0].GetErrEpoch()
		}},
		{"leg", 11, 0, false, nil},
		{"side", 3, 0, false, nil},
		{"cntlr", 1, 0, false, nil},
	}
	for _, tc := range cases {
		slice := newSlice()
		old, found := setSliceEpoch(slice, tc.kind, tc.id, 42)
		if found != tc.found || old != tc.old {
			t.Errorf("setSliceEpoch(%s %d) = %d, %v; want %d, %v",
				tc.kind, tc.id, old, found, tc.old, tc.found)
			continue
		}
		if !found {
			if !proto.Equal(slice, newSlice()) {
				t.Errorf("setSliceEpoch(%s %d) found nothing and still "+
					"changed the slice: %v", tc.kind, tc.id, slice)
			}
			continue
		}
		if got := tc.read(slice); got != 42 {
			t.Errorf("setSliceEpoch(%s %d) left %d, want 42",
				tc.kind, tc.id, got)
		}
		// Undo the one write: what remains must be the fixture.
		setSliceEpoch(slice, tc.kind, tc.id, tc.old)
		if !proto.Equal(slice, newSlice()) {
			t.Errorf("setSliceEpoch(%s %d) changed more than its object: %v",
				tc.kind, tc.id, slice)
		}
	}
}

// TestTakeId pins how a sub-object gets its id: a given one is kept, 0 takes
// the pool's next free one through model.TakeSpIds, and next_id moves past
// either; a counter with no id left refuses a 0 and is left as it was.
func TestTakeId(t *testing.T) {
	take := func(conf *pb.SpConf, id uint64) uint64 {
		t.Helper()
		got, err := takeId(conf, "TestTakeId", id)
		if err != nil {
			t.Fatalf("takeId(%d): %v", id, err)
		}
		return got
	}
	conf := &pb.SpConf{NextId: 7}
	if got := take(conf, 0); got != 7 || conf.NextId != 8 {
		t.Fatalf("takeId(0) = %d, next_id %d; want 7, 8", got, conf.NextId)
	}
	if got := take(conf, 3); got != 3 || conf.NextId != 8 {
		t.Fatalf("takeId(3) = %d, next_id %d; want 3, 8", got, conf.NextId)
	}
	if got := take(conf, 20); got != 20 || conf.NextId != 21 {
		t.Fatalf("takeId(20) = %d, next_id %d; want 20, 21", got,
			conf.NextId)
	}
	// A pool whose next_id was never set starts at model.SpFirstId.
	fresh := &pb.SpConf{}
	if got := take(fresh, 0); got != model.SpFirstId ||
		fresh.NextId != model.SpFirstId+1 {
		t.Fatalf("takeId(0) on a fresh pool = %d, next_id %d; want %d, %d",
			got, fresh.NextId, model.SpFirstId, model.SpFirstId+1)
	}
	// The last id a counter hands out is the one below the largest value;
	// at the largest value it has none left.
	top := &pb.SpConf{NextId: math.MaxUint64 - 1}
	if got := take(top, 0); got != math.MaxUint64-1 ||
		top.NextId != math.MaxUint64 {
		t.Fatalf("takeId(0) one below the top = %d, next_id %d", got,
			top.NextId)
	}
	got, err := takeId(top, "TestTakeId", 0)
	var refusal *model.ErrPrecondition
	if !errors.As(err, &refusal) || refusal.Reason != model.ReasonNoIdLeft ||
		top.NextId != math.MaxUint64 {
		t.Fatalf("takeId(0) at the top = %d, %v, next_id %d; want a %q "+
			"refusal and the counter as it was", got, err, top.NextId,
			model.ReasonNoIdLeft)
	}
}

// TestSetGroupEpoch pins the group walk the clone setters share with
// setSliceEpoch: a leg or a side of any leg of the group, the old value
// returned and nothing else touched; and a nil group holds no object.
func TestSetGroupEpoch(t *testing.T) {
	newGrp := func() *pb.Group {
		return &pb.Group{
			GrpId: 61,
			LegList: []*pb.Leg{{
				LegId: 62, SideList: []*pb.Side{{SideId: 63}},
			}, {
				LegId: 64, ErrEpoch: 5,
				SideList: []*pb.Side{{SideId: 65, ErrEpoch: 6}},
			}},
		}
	}
	cases := []struct {
		kind  string
		id    uint64
		old   uint64
		found bool
	}{
		{"leg", 62, 0, true},
		{"leg", 64, 5, true},
		{"side", 63, 0, true},
		{"side", 65, 6, true},
		{"leg", 63, 0, false},
		{"side", 61, 0, false},
	}
	for _, tc := range cases {
		grp := newGrp()
		old, found := setGroupEpoch(grp, tc.kind, tc.id, 42)
		if found != tc.found || old != tc.old {
			t.Errorf("setGroupEpoch(%s %d) = %d, %v; want %d, %v",
				tc.kind, tc.id, old, found, tc.old, tc.found)
			continue
		}
		if found {
			// Undo the one write: what remains must be the fixture.
			setGroupEpoch(grp, tc.kind, tc.id, tc.old)
		}
		if !proto.Equal(grp, newGrp()) {
			t.Errorf("setGroupEpoch(%s %d) changed more than its object: %v",
				tc.kind, tc.id, grp)
		}
	}
	if old, found := setGroupEpoch(nil, "leg", 62, 42); found || old != 0 {
		t.Errorf("setGroupEpoch on no group = %d, %v; want nothing found",
			old, found)
	}
}

// TestCloneSpecCheck pins what CloneSpec.Check refuses before any etcd
// call: a clone with no name or no destination.
func TestCloneSpecCheck(t *testing.T) {
	if err := (CloneSpec{Name: "c0", DstTd: "td0"}).Check(); err != nil {
		t.Errorf("a named clone with a destination: %v", err)
	}
	for _, tc := range []struct {
		spec CloneSpec
		want string
	}{
		{CloneSpec{DstTd: "td0"}, "name is empty"},
		{CloneSpec{Name: "c0"}, "not named"},
	} {
		err := tc.spec.Check()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Check(%+v) = %v, want a refusal naming %q",
				tc.spec, err, tc.want)
		}
	}
}
