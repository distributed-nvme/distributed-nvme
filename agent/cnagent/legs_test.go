package cnagent

import (
	"context"
	"encoding/json"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// legsWorld is a cn agent harness whose legs a fake DN-role dnv_tgt of the
// same network exports, at the address the harness's requests give every
// leg (127.0.0.1:4421): one leg subsystem per leg the world exports, over
// an aio bdev of its own, admitting the host NQNs the test lets in. Steps
// 5 to 7 run on passes of the harness's cntlr whose request the world
// holds without a converge (hold), so that a test drives the steps alone.
type legsWorld struct {
	*harness
	dn *tgtfake.Fake
	dc *tgt.Client
}

// legsLegSize is the size of each exported leg: room for the harness's
// groups' data and the mirror's head.
const legsLegSize = 128 << 20

// newLegsWorld starts the DN fake and the agent, exports the harness's
// legs (testLegs) and further ones (extra), and admits the cntlr's host NQN
// of term on each.
func newLegsWorld(t *testing.T, term uint64, extra ...uint64) *legsWorld {
	t.Helper()
	return newLegsWorldFrom(t, "", term, extra...)
}

// newLegsWorldFrom is newLegsWorld with an agent whose leg source address
// is legSrc ("" for none).
func newLegsWorldFrom(t *testing.T, legSrc string, term uint64,
	extra ...uint64) *legsWorld {
	t.Helper()
	n := tgtfake.NewNetwork()
	dn := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN, Network: n,
		Name: "dn"})
	if err := dn.Start(shortDir(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dn.Close() })
	dc := tgt.New(dn.Socket(), tgt.Options{Timeout: 5 * time.Second})
	t.Cleanup(func() { dc.Close() })
	h := newHarness(t, harnessOpts{fake: tgtfake.Options{
		Role: tgtfake.RoleCN, Network: n, Name: "cn"}, legSrc: legSrc})
	w := &legsWorld{harness: h, dn: dn, dc: dc}
	for _, legs := range testLegs {
		for _, id := range legs {
			w.export(id)
		}
	}
	for _, id := range extra {
		w.export(id)
	}
	w.admit(term)
	return w
}

// legsNqn is a leg's subsystem NQN.
func legsNqn(id uint64) string {
	return common.NewNameFmt("").LegNqn(testCluster, testSp, id)
}

// legsHost is the harness cntlr's host NQN of term.
func legsHost(term uint64) string {
	return common.NewNameFmt("").CntlrHostNqn(testCluster, testSp, testCntlr,
		term)
}

// export makes leg id's subsystem on the DN.
func (w *legsWorld) export(id uint64) {
	w.t.Helper()
	ctx := context.Background()
	bdev := "dk" + idKey(id)
	w.dn.Media().AddFile("/"+bdev, legsLegSize, 4096)
	if _, err := w.dc.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: bdev,
		Filename: "/" + bdev}); err != nil {
		w.t.Fatal(err)
	}
	nqn := legsNqn(id)
	if err := w.dc.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{
		NQN: nqn, SerialNumber: idKey(id), ModelNumber: common.NvmeModel,
		MinCntlid: 10000, MaxCntlid: 14999, MaxNamespaces: 1}); err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.dc.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{
		NQN: nqn, Namespace: tgt.NvmfNamespaceParams{BdevName: bdev,
			Nsid: 1}}); err != nil {
		w.t.Fatal(err)
	}
	if err := w.dc.NvmfSubsystemAddListener(ctx,
		tgt.NvmfSubsystemAddListenerParams{NQN: nqn, ListenAddress: tgt.ListenAddress{
			Trtype: "TCP", Adrfam: "IPv4", Traddr: "127.0.0.1",
			Trsvcid: "4421"}}); err != nil {
		w.t.Fatal(err)
	}
}

// admit lets the cntlr's host NQN of term in on every exported leg.
func (w *legsWorld) admit(term uint64) {
	w.t.Helper()
	subs, err := w.dc.NvmfGetSubsystems(context.Background(), "")
	if err != nil {
		w.t.Fatal(err)
	}
	for _, s := range subs {
		if !strings.Contains(s.NQN, ":5:") {
			continue
		}
		if err := w.dc.NvmfSubsystemAddHost(context.Background(), s.NQN,
			legsHost(term)); err != nil {
			w.t.Fatal(err)
		}
	}
}

// hold makes req the cntlr's held request without a converge.
func (w *legsWorld) hold(req *pb.SyncupCntlrRequest) *cntlrState {
	st := w.held()
	if st == nil {
		st = newCntlrState(req)
	}
	st.req.Store(req)
	w.s.putCntlr(testKey, st)
	return st
}

// legsPass is a pass of the held request through steps 5 and 6.
func (w *legsWorld) legsPass() *pass {
	w.t.Helper()
	p := w.pass()
	p.fence()
	p.attachLegs()
	return p
}

// legsSlice is the pass's build of the harness's slice, as buildSlices
// makes it.
func legsSlice(p *pass) *sliceBuild {
	slice := sliceOf(p.req, testSlice)
	b := &sliceBuild{id: testSlice, slice: slice, groups: groupsOf(slice)}
	for _, g := range b.groups {
		b.mirrors = append(b.mirrors,
			p.nf.MirrorName(p.ids.c, p.ids.cn, p.ids.sp, g.GetGrpId()))
	}
	p.slices[testSlice] = b
	return b
}

// mirrorsPass is a pass through steps 5 to 7 of the harness's slice: the
// pass, its slice build, and its info.
func (w *legsWorld) mirrorsPass() (*pass, *sliceBuild, *pb.CntlrInfo) {
	w.t.Helper()
	p := w.legsPass()
	b := legsSlice(p)
	p.mirrors(b)
	b.runLegSteps()
	return p, b, p.finish()
}

// calls are the fake's calls of method since the last reset.
func (w *legsWorld) calls(method string) []tgtfake.Call {
	var out []tgtfake.Call
	for _, c := range w.fake.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// legsParams decodes a call's params.
func legsParams(t *testing.T, c tgtfake.Call) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal(c.Params, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// legRow is the info's Leg row of id.
func legRow(info *pb.CntlrInfo, id uint64) *pb.ResInfo {
	return info.GetLegIdToLeg()[id]
}

// fenceLegs is req with the legs ids confirmed at its term for the cntlr's
// host NQN of the term, and no other leg.
func fenceLegs(req *pb.SyncupCntlrRequest, ids ...uint64) *pb.SyncupCntlrRequest {
	req.LegIdToFence = map[uint64]*pb.Fence{}
	for _, id := range ids {
		req.LegIdToFence[id] = &pb.Fence{Term: req.GetTerm(),
			HostNqn: legsHost(req.GetTerm())}
	}
	return req
}

// A leg is confirmed iff the request relays its fence at the request's
// term for this cntlr's host NQN of that term; the fence makes no call,
// and a leg it does not confirm, or whose side is not provisioned, is
// never attached.
func TestLegsFenceConfirmsTheTermsHostOnly(t *testing.T) {
	const term = 6
	cases := []struct {
		name    string
		fence   *pb.Fence
		unprov  bool
		confirm bool
		status  pb.ResStatus
	}{
		{"no fence", nil, false, false, pb.ResStatus_RES_STATUS_PENDING},
		{"an older term", &pb.Fence{Term: term - 1, HostNqn: legsHost(term - 1)},
			false, false, pb.ResStatus_RES_STATUS_PENDING},
		{"the term's number with an older host", &pb.Fence{Term: term,
			HostNqn: legsHost(term - 1)}, false, false,
			pb.ResStatus_RES_STATUS_PENDING},
		{"another cntlr's host", &pb.Fence{Term: term,
			HostNqn: common.NewNameFmt("").CntlrHostNqn(testCluster, testSp,
				testCntlr+1, term)}, false, false,
			pb.ResStatus_RES_STATUS_PENDING},
		{"a newer term", &pb.Fence{Term: term + 1, HostNqn: legsHost(term + 1)},
			false, false, pb.ResStatus_RES_STATUS_PENDING},
		{"confirmed", &pb.Fence{Term: term, HostNqn: legsHost(term)}, false,
			true, pb.ResStatus_RES_STATUS_OK},
		{"confirmed, side not provisioned", &pb.Fence{Term: term,
			HostNqn: legsHost(term)}, true, true,
			pb.ResStatus_RES_STATUS_PROVISIONING},
	}
	w := newLegsWorld(t, term)
	const leg = 0x21
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := cntlrReq(2, term, true)
			req.LegIdToFence = map[uint64]*pb.Fence{}
			if c.fence != nil {
				req.LegIdToFence[leg] = c.fence
			}
			if c.unprov {
				req.GetIdToSlice()[idKey(testSlice)].GetMetaGrpList()[0].
					GetLegList()[0].GetSideList()[0].Provisioned = false
			}
			w.hold(req)
			w.fake.ResetCalls()
			p := w.pass()
			p.fence()
			if m := w.fake.Mutations(); len(m) != 0 {
				t.Fatalf("the fence called %v", tgtfake.Methods(m))
			}
			if p.confirmed[leg] != c.confirm {
				t.Fatalf("confirmed %v, want %v", p.confirmed[leg], c.confirm)
			}
			p.attachLegs()
			_, attached := p.legBdevs[leg]
			if attached != (c.confirm && !c.unprov) {
				t.Fatalf("attached %v", attached)
			}
			info := p.finish()
			if got := legRow(info, leg).GetStatus(); got != c.status {
				t.Fatalf("leg row %v (%s), want %v", got,
					legRow(info, leg).GetDetails(), c.status)
			}
			if attached {
				if !p.detachCtrlr(p.legCtrl(leg)) {
					t.Fatal("not detached")
				}
			}
		})
	}
}

// A confirmed leg is attached with this term's host NQN and the leg
// options, its Fabrics Connect bound the pool's leg deadline; a leg the
// request does not confirm is not, and its row waits.
func TestLegsAttachGivesTheTermsHostAndTheOptions(t *testing.T) {
	const term = 3
	w := newLegsWorld(t, term)
	req := fenceLegs(cntlrReq(2, term, true), testLegs[testMdGrp]...)
	w.hold(req)
	w.fake.ResetCalls()
	p := w.legsPass()
	attaches := w.calls(tgt.MethodBdevNvmeAttachController)
	if len(attaches) != 2 {
		t.Fatalf("%d attaches", len(attaches))
	}
	for _, c := range attaches {
		m := legsParams(t, c)
		name, _ := m["name"].(string)
		var id uint64
		for _, l := range testLegs[testMdGrp] {
			if name == p.legCtrl(l) {
				id = l
			}
		}
		if id == 0 {
			t.Fatalf("attach of %s", name)
		}
		want := map[string]any{"subnqn": legsNqn(id), "hostnqn": legsHost(term),
			"traddr": "127.0.0.1", "trsvcid": "4421",
			"ctrlr_loss_timeout_sec": 30.0, "reconnect_delay_sec": 1.0,
			"fast_io_fail_timeout_sec":   0.0,
			"fabrics_connect_timeout_us": 2000000.0}
		for k, v := range want {
			if m[k] != v {
				t.Errorf("%s: %s %v, want %v", name, k, m[k], v)
			}
		}
		if _, ok := m["hostaddr"]; ok {
			t.Errorf("%s: a hostaddr", name)
		}
	}
	for _, id := range testLegs[testMdGrp] {
		if p.legBdevs[id] != p.nf.LegBdevName(testCluster, testCn, testSp, id) {
			t.Errorf("leg %x bdev %q", id, p.legBdevs[id])
		}
	}
	info := p.finish()
	for _, id := range testLegs[testDataGrp] {
		if _, ok := p.legBdevs[id]; ok {
			t.Errorf("unconfirmed leg %x attached", id)
		}
		if r := legRow(info, id); r.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
			r.GetDetails() != detailsLegUnfenced {
			t.Errorf("leg %x row %v", id, r)
		}
	}
	for _, id := range testLegs[testMdGrp] {
		if r := legRow(info, id); r.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			t.Errorf("leg %x row %v", id, r)
		}
	}
}

// The Fabrics Connect bound of a leg's attach follows the request's leg
// deadline, whatever the build of dnv_tgt.
func TestLegsAttachBoundsTheConnectByTheLegDeadline(t *testing.T) {
	const term = 3
	w := newLegsWorld(t, term)
	req := fenceLegs(cntlrReq(2, term, true), testLegs[testMdGrp]...)
	req.BdevConf.LeaseConf.DeadlineMs = 1500
	w.hold(req)
	w.fake.ResetCalls()
	w.legsPass()
	attaches := w.calls(tgt.MethodBdevNvmeAttachController)
	if len(attaches) != 2 {
		t.Fatalf("%d attaches", len(attaches))
	}
	for _, c := range attaches {
		m := legsParams(t, c)
		if got := m["fabrics_connect_timeout_us"]; got != 1500000.0 {
			t.Errorf("%s: fabrics_connect_timeout_us %v, want 1500000",
				m["name"], got)
		}
	}
}

// An agent with a leg source address attaches every leg of its address's
// family from it, and the controller lists it as its source; an agent whose
// address is of the other family passes none, since SPDK parses the
// address in the destination's family.
func TestLegsAttachCarriesTheLegSourceAddress(t *testing.T) {
	const term = 3
	for _, tc := range []struct {
		legSrc, want string
	}{
		{"192.0.2.31", "192.0.2.31"},
		{"fd00::31", ""},
	} {
		t.Run(tc.legSrc, func(t *testing.T) {
			w := newLegsWorldFrom(t, tc.legSrc, term)
			w.hold(fenceLegs(cntlrReq(2, term, true), testLegs[testMdGrp]...))
			w.fake.ResetCalls()
			p := w.legsPass()
			attaches := w.calls(tgt.MethodBdevNvmeAttachController)
			if len(attaches) != 2 {
				t.Fatalf("%d attaches", len(attaches))
			}
			for _, c := range attaches {
				m := legsParams(t, c)
				got, has := m["hostaddr"]
				if (tc.want == "") == has || (has && got != tc.want) {
					t.Errorf("%s: hostaddr %v (present %v), want %q",
						m["name"], got, has, tc.want)
				}
				if _, ok := m["hostsvcid"]; ok {
					t.Errorf("%s: a hostsvcid", m["name"])
				}
			}
			for _, id := range testLegs[testMdGrp] {
				c, err := w.client.GetNvmeController(w.ctx, p.legCtrl(id))
				if err != nil || c == nil || len(c.Ctrlrs) != 1 {
					t.Fatalf("leg %x controller %v, %v", id, c, err)
				}
				if got := c.Ctrlrs[0].Host.Addr; got != tc.want {
					t.Errorf("leg %x controller's host.addr %q, want %q", id,
						got, tc.want)
				}
			}
			info := p.finish()
			for _, id := range testLegs[testMdGrp] {
				if r := legRow(info, id); r.GetStatus() != pb.ResStatus_RES_STATUS_OK {
					t.Errorf("leg %x row %v", id, r)
				}
			}
		})
	}
}

// A listed controller of the leg is kept whatever its source address: an
// agent started with a leg source address over controllers attached with
// none neither attaches nor detaches a leg, and its legs' rows read OK.
func TestLegsKeepAControllerWhateverItsSource(t *testing.T) {
	const term = 3
	w := newLegsWorld(t, term)
	req := fenceLegs(cntlrReq(2, term, true), testLegs[testMdGrp]...)
	w.hold(req)
	p := w.legsPass()
	p.finish()
	for _, id := range testLegs[testMdGrp] {
		if _, ok := p.legBdevs[id]; !ok {
			t.Fatalf("leg %x not attached", id)
		}
	}
	w.stop()
	w.fake.ResetCalls()
	w2 := &legsWorld{harness: newHarness(t, harnessOpts{dir: w.dir,
		reuse: w.fake, legSrc: "127.0.0.2"}), dn: w.dn, dc: w.dc}
	w2.hold(req)
	p2 := w2.legsPass()
	info := p2.finish()
	for _, method := range []string{tgt.MethodBdevNvmeAttachController,
		tgt.MethodBdevNvmeDetachController} {
		if got := w2.calls(method); len(got) != 0 {
			t.Errorf("the agent with a leg source address sent %d %s", len(got),
				method)
		}
	}
	for _, id := range testLegs[testMdGrp] {
		if r := legRow(info, id); r.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			t.Errorf("leg %x row %v", id, r)
		}
		if p2.legBdevs[id] == "" {
			t.Errorf("leg %x not kept", id)
		}
	}
}

// A listed controller of the leg is kept, the request confirming its leg
// again or not; one of another subsystem or host is an error row and left
// alone; an attach the DN refuses is an error row.
func TestLegsAttachKeepsTheLegsControllerAndRefusesAnother(t *testing.T) {
	const term = 4
	// 0x29 is no leg of the request: a subsystem of another leg.
	w := newLegsWorld(t, term, 0x29)
	ctx := context.Background()
	other := legsHost(term - 1)
	w.dc.NvmfSubsystemAddHost(ctx, legsNqn(0x23), other)
	// 0x23's controller by another host, 0x24's of another subsystem (a
	// CN's dnv_tgt connects to one subsystem by one host NQN alone).
	nf := common.NewNameFmt("")
	for id, p := range map[uint64]tgt.BdevNvmeAttachControllerParams{
		0x23: {Hostnqn: other, Subnqn: legsNqn(0x23)},
		0x24: {Hostnqn: legsHost(term), Subnqn: legsNqn(0x29)},
	} {
		p.Name = nf.LegCtrlrName(testCluster, testCn, testSp, id)
		p.Trtype, p.Adrfam, p.Traddr, p.Trsvcid = "tcp", "ipv4", "127.0.0.1", "4421"
		if _, err := w.client.BdevNvmeAttachController(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	// 0x22 refuses the term's host.
	if err := w.dc.NvmfSubsystemRemoveHost(ctx, tgt.NvmfSubsystemRemoveHostParams{
		NQN: legsNqn(0x22), Host: legsHost(term)}); err != nil {
		t.Fatal(err)
	}
	req := fenceAll(cntlrReq(2, term, true))
	w.hold(req)
	p := w.legsPass()
	if _, ok := p.legBdevs[0x21]; !ok {
		t.Fatal("0x21 not attached")
	}
	info := p.finish()
	for id, want := range map[uint64]string{0x22: "attach:",
		0x23: "another controller (host " + other,
		0x24: "another controller (subnqn " + legsNqn(0x29)} {
		r := legRow(info, id)
		if r.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
			!strings.HasPrefix(r.GetDetails(), want) {
			t.Errorf("leg %x row %v, want an error %q", id, r, want)
		}
		if _, ok := p.legBdevs[id]; ok {
			t.Errorf("leg %x taken", id)
		}
	}
	for _, id := range []uint64{0x23, 0x24} {
		if c, _ := w.client.GetNvmeController(ctx, p.legCtrl(id)); c == nil {
			t.Errorf("leg %x's controller touched", id)
		}
	}

	// The next request confirms no leg: 0x21's controller is kept, OK.
	w.hold(fenceLegs(cntlrReq(3, term, true)))
	w.fake.ResetCalls()
	p = w.legsPass()
	if _, ok := p.legBdevs[0x21]; !ok {
		t.Fatal("0x21's controller not kept")
	}
	if n := len(w.calls(tgt.MethodBdevNvmeAttachController)); n != 0 {
		t.Errorf("%d attaches with no confirmation", n)
	}
	info = p.finish()
	if r := legRow(info, 0x21); r.GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("kept leg row %v", r)
	}
	if r := legRow(info, 0x22); r.GetStatus() != pb.ResStatus_RES_STATUS_PENDING {
		t.Errorf("unconfirmed leg row %v", r)
	}
}

// An attach that did not answer but applied keeps the controller.
func TestLegsAttachThatDidNotAnswerKeepsWhatApplied(t *testing.T) {
	const term = 2
	w := newLegsWorld(t, term)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevNvmeAttachController,
		Times: 1, NoAnswer: true})
	w.hold(fenceLegs(cntlrReq(2, term, true), 0x21))
	p := w.legsPass()
	if _, ok := p.legBdevs[0x21]; !ok {
		t.Fatal("the applied attach not kept")
	}
	if r := legRow(p.finish(), 0x21); r.GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("row %v", r)
	}
}

// The test build attaches a leg whose hold is set and reports it PENDING;
// the product build ignores the hold.
func TestLegsHoldIsTheTestBuildsAlone(t *testing.T) {
	const term = 2
	w := newLegsWorld(t, term)
	req := fenceAll(cntlrReq(2, term, true))
	req.GetIdToSlice()[idKey(testSlice)].GetMetaGrpList()[0].GetLegList()[0].
		Hold = true
	w.hold(req)
	p := w.legsPass()
	if _, ok := p.legBdevs[0x21]; !ok {
		t.Fatal("a held leg not attached")
	}
	r := legRow(p.finish(), 0x21)
	want := pb.ResStatus_RES_STATUS_OK
	if TestBuild {
		want = pb.ResStatus_RES_STATUS_PENDING
	}
	if r.GetStatus() != want {
		t.Errorf("row %v, want %v", r, want)
	}
}

// detachCtrlr detaches a controller and waits until it is gone; a
// controller not there counts as detached.
func TestLegsDetachCtrlr(t *testing.T) {
	const term = 2
	w := newLegsWorld(t, term)
	w.hold(fenceLegs(cntlrReq(2, term, true), 0x21))
	p := w.legsPass()
	name := p.legCtrl(0x21)
	if !p.detachCtrlr(name) {
		t.Fatal("not detached")
	}
	if c, _ := w.client.GetNvmeController(context.Background(), name); c != nil {
		t.Fatal("still listed")
	}
	if !p.detachCtrlr(name) {
		t.Fatal("a gone controller not detached")
	}
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevNvmeDetachController,
		Code: -int(syscall.EBUSY)})
	w.hold(fenceLegs(cntlrReq(3, term, true), 0x21))
	p = w.legsPass()
	if p.detachCtrlr(name) {
		t.Fatal("a refused detach reported done")
	}
}
