package dnagent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// twoAgents are two disk node agents on one dnv_tgt, each with its own disk,
// store folder, listener and disk node id, both with a side of the test
// pool exported and fenced at term 1.
func twoAgents(t *testing.T) (a, b *harness) {
	t.Helper()
	a = newHarness(t, harnessOpts{disk: "diska", port: "4421", dn: 0xd1})
	b = newHarness(t, harnessOpts{disk: "diskb", port: "4422", dn: 0xd2,
		fake: a.fake, media: a.media, dir: a.dir})
	a.ready(1, 1)
	b.ready(2, 1)
	return a, b
}

// halfBuilt makes, behind the agents' backs, a leg subsystem of leg n with
// no namespace and the harness's listener alone, as the loss of its
// namespace's lvol leaves it: dnv_tgt takes a namespace out with its bdev.
func (h *harness) halfBuilt(n int) string {
	h.t.Helper()
	ctx := context.Background()
	nqn := h.ids().legNqn(testSp, legId(n))
	if err := h.opts.Tgt.NvmfCreateSubsystem(ctx,
		tgt.NvmfCreateSubsystemParams{NQN: nqn,
			SerialNumber: common.NvmeSerial(legId(n)),
			ModelNumber:  common.NvmeModel, MaxNamespaces: 1}); err != nil {
		h.t.Fatal(err)
	}
	if err := h.opts.Tgt.NvmfSubsystemAddListener(ctx,
		tgt.NvmfSubsystemAddListenerParams{NQN: nqn,
			ListenAddress: h.srv.listenAddress()}); err != nil {
		h.t.Fatal(err)
	}
	return nqn
}

// orphanLvol makes, behind the agents' backs, the side lvol of side n in
// the harness's store, as a lost side file leaves it: the file is saved
// before the lvol is made, and dropped after it goes.
func (h *harness) orphanLvol(n int) {
	h.t.Helper()
	if _, err := h.opts.Tgt.BdevLvolCreate(context.Background(),
		tgt.BdevLvolCreateParams{LvolName: h.ids().sideLvol(testSp,
			sideId(n)), SizeInMib: testExtent >> 20,
			LvsName: h.ids().storeName()}); err != nil {
		h.t.Fatal(err)
	}
}

// Two agents on one dnv_tgt each sweep their own orphans and only those: a
// side lvol of one's store that no request names, a half-built leg
// subsystem at one's listener. The other's sweep leaves them, and so does
// each sweep with a leg subsystem at a third listener, which neither can
// attribute.
func TestEachAgentSweepsOnlyItsOwnObjects(t *testing.T) {
	a, b := twoAgents(t)
	a.orphanLvol(7)
	aHalf := a.halfBuilt(7)
	b.orphanLvol(8)
	bHalf := b.halfBuilt(8)
	ctx := context.Background()
	third := a.ids().legNqn(testSp, legId(9))
	if err := a.opts.Tgt.NvmfCreateSubsystem(ctx,
		tgt.NvmfCreateSubsystemParams{NQN: third, MaxNamespaces: 1}); err != nil {
		t.Fatal(err)
	}
	if err := a.opts.Tgt.NvmfSubsystemAddListener(ctx,
		tgt.NvmfSubsystemAddListenerParams{NQN: third,
			ListenAddress: tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPv4",
				Traddr: "127.0.0.1", Trsvcid: "4499"}}); err != nil {
		t.Fatal(err)
	}
	exists := func(nqn string) bool {
		sub, err := a.opts.Tgt.GetSubsystem(ctx, nqn)
		if err != nil {
			t.Fatal(err)
		}
		return sub != nil
	}
	b.syncupDn(true, 0)
	if !exists(aHalf) || !slices.Contains(a.lvols(),
		a.ids().sideLvol(testSp, sideId(7))) {
		t.Error("b's sweep took a's orphans")
	}
	if exists(bHalf) || slices.Contains(b.lvols(),
		b.ids().sideLvol(testSp, sideId(8))) {
		t.Error("b's sweep left its own orphans")
	}
	a.syncupDn(true, 0)
	if exists(aHalf) || slices.Contains(a.lvols(),
		a.ids().sideLvol(testSp, sideId(7))) {
		t.Error("a's sweep left its own orphans")
	}
	if !exists(third) {
		t.Error("a subsystem at another listener was swept")
	}
	if a.sub(1) == nil || b.sub(2) == nil {
		t.Error("a sweep took a held side's export")
	}
}

// One agent's restart over a lost local store leaves the other's objects
// untouched, and so do its start and its first SyncupDn's sweep: it
// changes nothing at all, its own disk, store, side lvol and export adopted
// as they stand.
func TestOneAgentsRestartLeavesTheOtherAlone(t *testing.T) {
	a, b := twoAgents(t)
	b.shutdown()
	for _, name := range b.storeFiles() {
		if err := removeFile(b.opts.LocalStore, name); err != nil {
			t.Fatal(err)
		}
	}
	mark := a.callMark()
	b.start()
	b.dnReq = nil
	b.syncupDn(true, 0)
	for _, c := range a.fake.Calls()[mark:] {
		if c.Mutating() {
			t.Errorf("b's restart sent %s %s", c.Method, c.Params)
		}
	}
	if sub := a.sub(1); sub == nil ||
		!slices.Equal(hostsOf(sub), []string{hostNqn(1)}) {
		t.Errorf("a's export %v", sub)
	}
	if got := a.sideInfo(1); got.GetSideInfo().GetExportInfo().GetStatus() !=
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("a's side %v", got)
	}
}

// Two disk nodes of one dnv_tgt hold legs of the same pool: a fence of a
// new term on one takes no host off the other's leg subsystem, which keeps
// the term it was fenced at until its own SyncupSide brings the new term.
func TestAFenceTouchesOnlyItsOwnDiskNodesLegs(t *testing.T) {
	a, b := twoAgents(t)
	b.connect(2, 1, true)
	mark := a.callMark()
	a.syncupSide(a.sideReq(1, true, 0, 2), 0)
	for _, c := range a.fake.Calls()[mark:] {
		if c.Mutating() && slices.Contains([]string{
			tgt.MethodNvmfSubsystemRemoveHost,
			tgt.MethodNvmfSubsystemAddHost}, c.Method) &&
			strings.Contains(string(c.Params), b.ids().legNqn(testSp,
				legId(2))) {
			t.Errorf("a's fence touched b's leg: %s %s", c.Method, c.Params)
		}
	}
	if hosts := hostsOf(b.sub(2)); !slices.Equal(hosts, []string{hostNqn(1)}) {
		t.Errorf("b's leg admits %v", hosts)
	}
	if !a.fenceRec().GetConfirmed() {
		t.Error("a's fence waited for b's controller")
	}
}
