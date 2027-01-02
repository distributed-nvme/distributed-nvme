package agent

import (
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Stored-conf validation (dnagent.md, Shared mechanism — package `agent`;
// architecture.md, Common validation)
// ---------------------------------------------------------------------------
//
// conf.go is a deliberate SECOND copy of model's stored-conf rules, because
// layout.md, Dependency rules, forbids the agent packages from importing model.
// The error
// strings are the contract that keeps the two copies in step: the gateway
// turns model's into an ABORTED message, the agents put these into an
// AgentReply's details, and one grep finds every refusal. So the table below
// pins the whole string, prefix included, with the same literals
// model/capacity_test.go asserts — a change made to one copy and not the
// other goes red here or there.
//
// The defaults themselves stay out of this package: the agent holds no conf
// default of its own and its code names none of the `common.Default*` conf
// constants, because an agent that can name one is an agent that could
// substitute it; the fixtures below therefore carry plain numbers.

// confBdevConf is a stored BdevConf with every member ValidateBdevConf
// requires concrete.
func confBdevConf() *pb.BdevConf {
	return &pb.BdevConf{
		StoreConf: &pb.StoreConf{
			ClusterSize:     1 << 20,
			MdRatio:         10,
			LowWaterMarkPct: 50,
			MaxDataGroups:   4,
		},
		StripeConf: &pb.StripeConf{Unit: 1 << 20},
		RedundConf: &pb.RedundConf{
			RedundKind: &pb.RedundConf_RedundMirror{
				RedundMirror: &pb.RedundMirror{
					LegCnt:     2,
					RegionSize: 8 << 20,
				},
			},
		},
		LeaseConf: &pb.LeaseConf{
			LeaseMs:    4000,
			DeadlineMs: 2000,
			MarginMs:   3000,
			HoldMs:     10000,
		},
	}
}

func TestValidateBdevConf(t *testing.T) {
	// Each case changes exactly the one member it is about.
	with := func(change func(*pb.BdevConf)) *pb.BdevConf {
		conf := confBdevConf()
		change(conf)
		return conf
	}
	cases := []struct {
		name string
		conf *pb.BdevConf
		// wantErr is "" when the conf must be accepted.
		wantErr string
	}{
		{name: "every member concrete", conf: confBdevConf()},
		{
			// Above 100 means "never auto-grow this pool" (architecture.md,
			// Common validation) and is a value, not a fault: this validator
			// checks presence, never range.
			name: "low_water_mark_pct above 100",
			conf: with(func(c *pb.BdevConf) {
				c.StoreConf.LowWaterMarkPct = 4096
			}),
		},
		{
			// A zero fill rate is no cap, a value like any other.
			name: "fill_rate_mib_s zero",
			conf: with(func(c *pb.BdevConf) { c.FillRateMibS = 0 }),
		},
		{
			// One leg is no redundancy, a value like any other.
			name: "a one-leg mirror",
			conf: with(func(c *pb.BdevConf) {
				c.GetRedundConf().GetRedundMirror().LegCnt = 1
			}),
		},
		{
			// A conf missing every member still fails on the first one: the
			// validator names a field, not a list, and nil takes the same
			// path because every getter is nil-safe.
			name: "nil",
			conf: nil,
			wantErr: "invalid stored conf: " +
				"bdev_conf.store_conf.cluster_size is zero",
		},
		{
			name: "cluster_size zero",
			conf: with(func(c *pb.BdevConf) { c.StoreConf.ClusterSize = 0 }),
			wantErr: "invalid stored conf: " +
				"bdev_conf.store_conf.cluster_size is zero",
		},
		{
			name: "md_ratio zero",
			conf: with(func(c *pb.BdevConf) { c.StoreConf.MdRatio = 0 }),
			wantErr: "invalid stored conf: " +
				"bdev_conf.store_conf.md_ratio is zero",
		},
		{
			name: "low_water_mark_pct zero",
			conf: with(func(c *pb.BdevConf) {
				c.StoreConf.LowWaterMarkPct = 0
			}),
			wantErr: "invalid stored conf: " +
				"bdev_conf.store_conf.low_water_mark_pct is zero",
		},
		{
			name: "max_data_groups zero",
			conf: with(func(c *pb.BdevConf) { c.StoreConf.MaxDataGroups = 0 }),
			wantErr: "invalid stored conf: " +
				"bdev_conf.store_conf.max_data_groups is zero",
		},
		{
			name: "stripe unit zero",
			conf: with(func(c *pb.BdevConf) { c.StripeConf = nil }),
			wantErr: "invalid stored conf: " +
				"bdev_conf.stripe_conf.unit is zero",
		},
		{
			name: "no mirror",
			conf: with(func(c *pb.BdevConf) { c.RedundConf = nil }),
			wantErr: "invalid stored conf: " +
				"bdev_conf.redund_conf.redund_mirror is absent",
		},
		{
			name: "leg_cnt zero",
			conf: with(func(c *pb.BdevConf) {
				c.GetRedundConf().GetRedundMirror().LegCnt = 0
			}),
			wantErr: "invalid stored conf: " +
				"bdev_conf.redund_conf.redund_mirror.leg_cnt is zero",
		},
		{
			name: "region_size zero",
			conf: with(func(c *pb.BdevConf) {
				c.GetRedundConf().GetRedundMirror().RegionSize = 0
			}),
			wantErr: "invalid stored conf: " +
				"bdev_conf.redund_conf.redund_mirror.region_size is zero",
		},
		{
			name: "lease_ms zero",
			conf: with(func(c *pb.BdevConf) { c.LeaseConf.LeaseMs = 0 }),
			wantErr: "invalid stored conf: " +
				"bdev_conf.lease_conf.lease_ms is zero",
		},
		{
			name: "deadline_ms zero",
			conf: with(func(c *pb.BdevConf) { c.LeaseConf.DeadlineMs = 0 }),
			wantErr: "invalid stored conf: " +
				"bdev_conf.lease_conf.deadline_ms is zero",
		},
		{
			name: "margin_ms zero",
			conf: with(func(c *pb.BdevConf) { c.LeaseConf.MarginMs = 0 }),
			wantErr: "invalid stored conf: " +
				"bdev_conf.lease_conf.margin_ms is zero",
		},
		{
			name: "hold_ms zero",
			conf: with(func(c *pb.BdevConf) { c.LeaseConf.HoldMs = 0 }),
			wantErr: "invalid stored conf: " +
				"bdev_conf.lease_conf.hold_ms is zero",
		},
	}
	for _, tc := range cases {
		err := ValidateBdevConf(tc.conf)
		if tc.wantErr == "" {
			if err != nil {
				t.Errorf("%s: got %v, want accepted", tc.name, err)
			}
			continue
		}
		if err == nil || err.Error() != tc.wantErr {
			t.Errorf("%s: got %v, want %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestValidateExtentSize(t *testing.T) {
	if err := ValidateExtentSize(0); err == nil ||
		err.Error() !=
			"invalid stored conf: dn_bin_conf.extent_size is zero" {
		t.Errorf("zero: got %v, want the extent_size refusal", err)
	}
	// No range check: a cluster whose DNs made their stores at an unusual
	// extent size must keep working, so presence is all that is asked.
	for _, size := range []uint64{1, 4096, 1 << 20, 1 << 40} {
		if err := ValidateExtentSize(size); err != nil {
			t.Errorf("extent size %d: got %v, want accepted", size, err)
		}
	}
}

// InvalidConfReply is the refusal the validators feed, and its code is the
// one the worker branches on: the object is known and the revision current,
// so neither of the other two reply codes fits.
func TestInvalidConfReply(t *testing.T) {
	reply := InvalidConfReply("%v", ValidateExtentSize(0))
	if reply.GetCode() != common.ReplyCodeInvalidConf {
		t.Errorf("code %d, want %d", reply.GetCode(),
			common.ReplyCodeInvalidConf)
	}
	if reply.GetCode() == common.ReplyCodeStaleRevision ||
		reply.GetCode() == common.ReplyCodeUnknownObject {
		t.Errorf("the refusal reuses another code: %d", reply.GetCode())
	}
	if reply.GetDetails() !=
		"invalid stored conf: dn_bin_conf.extent_size is zero" {
		t.Errorf("details %q, want the validator's own text",
			reply.GetDetails())
	}
}

// TestValidateCntlrNqnsTakesEveryNqnDnvMints holds the NQN gate to the NQNs
// a released gateway stores and dnv mints (architecture.md, Common
// validation): a user subsystem NQN, a cntlr's host NQN of a term, a
// cntlr's clone-source host NQN and a transfer's NQN as a clone's source all
// pass, and so does a request with none; one byte over the length limit, an
// empty host and a "..", each in its own field, are refused naming the
// field.
func TestValidateCntlrNqnsTakesEveryNqnDnvMints(t *testing.T) {
	nf := common.NewNameFmt("")
	host := nf.CntlrHostNqn(1, 0x11, 5, 0x40)
	cloneHost := nf.CloneSrcHostNqn(1, 0x11, 5)
	xfer := nf.XferNqn(1, 0x11, 0x21)
	good := &pb.SyncupCntlrRequest{
		NqnToSubsystem: map[string]*pb.Subsystem{
			"nqn.2024-01.io.example:vol1": {AllowedHosts: []string{
				"nqn.2014-08.org.nvmexpress:uuid:host1"}},
		},
		XferList: []*pb.Transfer{{AllowedHosts: []string{cloneHost}}},
		XferIdToCloneHosts: map[uint64]*pb.HostNqnList{
			0x21: {HostNqnList: []string{cloneHost}},
		},
		LegIdToFence: map[uint64]*pb.Fence{
			0x31: {Term: 0x40, HostNqn: host},
		},
		CloneList: []*pb.Clone{{SrcNqn: xfer},
			{SrcNqn: nf.XferNqn(2, 0x11, 0x21)},
			{SrcNqn: "nqn.2024-01.io.example:vol2"}},
	}
	if err := ValidateCntlrNqns(good); err != nil {
		t.Fatalf("NQNs dnv mints were refused: %v", err)
	}
	if err := ValidateCntlrNqns(&pb.SyncupCntlrRequest{}); err != nil {
		t.Fatalf("a request with no NQN was refused: %v", err)
	}
	long := "nqn.2024-01.io.example:" +
		string(make([]byte, common.MaxNqnLength)) // NUL bytes, over the limit
	for _, tc := range []struct {
		name string
		req  *pb.SyncupCntlrRequest
		want string
	}{
		{"over the limit", &pb.SyncupCntlrRequest{
			NqnToSubsystem: map[string]*pb.Subsystem{long: {}},
		}, "nqn_to_subsystem key is"},
		{"an empty host", &pb.SyncupCntlrRequest{
			XferList: []*pb.Transfer{{AllowedHosts: []string{""}}},
		}, "transfer allowed_hosts is empty"},
		{"an empty clone-source host", &pb.SyncupCntlrRequest{
			XferIdToCloneHosts: map[uint64]*pb.HostNqnList{
				1: {HostNqnList: []string{""}}},
		}, "xfer_id_to_clone_hosts host is empty"},
		{"a fence with no host", &pb.SyncupCntlrRequest{
			LegIdToFence: map[uint64]*pb.Fence{1: {Term: 3}},
		}, "leg_id_to_fence host_nqn is empty"},
		{"a dot-dot fence host", &pb.SyncupCntlrRequest{
			LegIdToFence: map[uint64]*pb.Fence{1: {Term: 3,
				HostNqn: "nqn.2024-01.io.a..b:x"}},
		}, "leg_id_to_fence host_nqn \"nqn.2024-01.io.a..b:x\" contains \"..\""},
		{"a dot-dot source", &pb.SyncupCntlrRequest{
			CloneList: []*pb.Clone{{SrcNqn: "nqn.2024-01.io.a..b:x"}},
		}, "clone src_nqn \"nqn.2024-01.io.a..b:x\" contains \"..\""},
		// A clone's source in the dnv namespace is a transfer.
		{"a dnv source that decodes to nothing", &pb.SyncupCntlrRequest{
			CloneList: []*pb.Clone{{SrcNqn: common.NqnPrefix +
				":legacy-volume"}},
		}, "is no transfer NQN"},
		{"a dnv source of another kind", &pb.SyncupCntlrRequest{
			CloneList: []*pb.Clone{{
				SrcNqn: nf.LegNqn(1, 0x11, 0x21)}},
		}, "is no transfer NQN"},
	} {
		err := ValidateCntlrNqns(tc.req)
		if err == nil || !strings.Contains(err.Error(), tc.want) ||
			!strings.HasPrefix(err.Error(), "invalid stored conf: ") {
			t.Errorf("%s: %v, want an invalid stored conf naming %q",
				tc.name, err, tc.want)
		}
	}
}

// TestValidateSideFenceTakesOnlyThePoolsCntlrHost holds the dn agent's fence
// gate to the fence the worker sends (architecture.md, Common agent rules,
// Conf gate):
// the pool's term and its primary's host NQN of that term. A request with no
// fence passes, and so does one whose host is a cntlr host NQN of the
// request's cluster and pool at the fence's term, whatever cntlr it names.
// Every other fence is refused naming the field: a term of zero, an empty,
// overlong, malformed or dot-dot host, and a host that is a user's NQN, a
// dnv NQN of another kind, or a cntlr host NQN of another cluster, another
// pool or another term.
func TestValidateSideFenceTakesOnlyThePoolsCntlrHost(t *testing.T) {
	nf := common.NewNameFmt("")
	const cluster, sp, cntlr, term = 0x1, 0x11, 0x5, 0x40
	req := func(fence *pb.Fence) *pb.SyncupSideRequest {
		return &pb.SyncupSideRequest{
			ClusterId:   cluster,
			DnId:        0x7,
			SidePointer: &pb.SidePointer{SpId: sp, LegId: 0x31, SideId: 0x41},
			SideConf:    &pb.SyncupSideRequest_SideConf{Fence: fence},
		}
	}
	for _, tc := range []struct {
		name string
		req  *pb.SyncupSideRequest
	}{
		{"no side_conf", &pb.SyncupSideRequest{ClusterId: cluster}},
		{"no fence", req(nil)},
		{"the primary's host", req(&pb.Fence{Term: term,
			HostNqn: nf.CntlrHostNqn(cluster, sp, cntlr, term)})},
		{"another cntlr's host of the term", req(&pb.Fence{Term: term,
			HostNqn: nf.CntlrHostNqn(cluster, sp, cntlr+1, term)})},
	} {
		if err := ValidateSideFence(tc.req); err != nil {
			t.Errorf("%s: refused: %v", tc.name, err)
		}
	}
	long := "nqn.2024-01.io.example:" +
		strings.Repeat("a", common.MaxNqnLength)
	for _, tc := range []struct {
		name  string
		fence *pb.Fence
		want  string
	}{
		{"a term of zero", &pb.Fence{
			HostNqn: nf.CntlrHostNqn(cluster, sp, cntlr, 0)},
			"side_conf.fence.term is zero"},
		{"no host", &pb.Fence{Term: term},
			"side_conf.fence.host_nqn is empty"},
		{"an overlong host", &pb.Fence{Term: term, HostNqn: long},
			"side_conf.fence.host_nqn is"},
		{"a malformed host", &pb.Fence{Term: term, HostNqn: "host 1"},
			"is not a valid NQN"},
		{"a dot-dot host", &pb.Fence{Term: term,
			HostNqn: "nqn.2024-01.io.a..b:x"}, `contains ".."`},
		{"a user's host", &pb.Fence{Term: term,
			HostNqn: "nqn.2014-08.org.nvmexpress:uuid:host1"},
			"is no cntlr host NQN"},
		{"a clone-source host", &pb.Fence{Term: term,
			HostNqn: nf.CloneSrcHostNqn(cluster, sp, cntlr)},
			"is no cntlr host NQN"},
		{"a leg subsystem", &pb.Fence{Term: term,
			HostNqn: nf.LegNqn(cluster, sp, 0x31)},
			"is no cntlr host NQN"},
		{"a dnv host that decodes to nothing", &pb.Fence{Term: term,
			HostNqn: common.NqnPrefix + ":6:host"},
			"is no cntlr host NQN"},
		{"another cluster's host", &pb.Fence{Term: term,
			HostNqn: nf.CntlrHostNqn(cluster+1, sp, cntlr, term)},
			"is no cntlr host NQN"},
		{"another pool's host", &pb.Fence{Term: term,
			HostNqn: nf.CntlrHostNqn(cluster, sp+1, cntlr, term)},
			"is no cntlr host NQN"},
		{"the host of another term", &pb.Fence{Term: term,
			HostNqn: nf.CntlrHostNqn(cluster, sp, cntlr, term-1)},
			"is no cntlr host NQN"},
	} {
		err := ValidateSideFence(req(tc.fence))
		if err == nil || !strings.Contains(err.Error(), tc.want) ||
			!strings.HasPrefix(err.Error(), "invalid stored conf: ") {
			t.Errorf("%s: %v, want an invalid stored conf naming %q",
				tc.name, err, tc.want)
		}
	}
}
