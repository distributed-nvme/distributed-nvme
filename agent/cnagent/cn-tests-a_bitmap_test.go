package cnagent

import (
	"encoding/base64"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Token 0 of a mirror started in a pass is its data bitmap from the store:
// a region is set where a used cluster of the store lies in the mirror's
// part of the concat (the metadata mirror's part ends where the data
// mirror's begins); the regions of a fresh store's data mirror are clear,
// and a mirror that runs on gets no token 0 again.
func TestCtaToken0FromTheStore(t *testing.T) {
	const term = 5
	const (
		cluster = 1 << 20
		region  = 8 << 20
		mdSize  = 16 << 20
		data    = 64 << 20
	)
	n := ctaNamesOf()
	w := ctaNew(t, term)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	tokens := func(mirror string) []map[string]any {
		return ctaCalls(t, w.harness, tgt.MethodDnvMirrorSetDataRegions,
			map[string]any{"name": mirror, "token": 0})
	}
	first := tokens(n.data)
	if len(first) != 1 || first[0]["bitmap"] != base64.StdEncoding.EncodeToString(
		[]byte{0}) || first[0]["region_count"] != float64(data/region) {
		t.Fatalf("a fresh store's data token 0: %v", first)
	}
	if md := tokens(n.md); len(md) != 1 || md[0]["bitmap"] !=
		base64.StdEncoding.EncodeToString([]byte{0x03}) {
		t.Fatalf("the metadata mirror's token 0: %v", md)
	}

	if err := w.fake.WriteClusters(n.lvol, 0, 9, 40, 63); err != nil {
		t.Fatal(err)
	}
	used, err := w.client.BdevLvolGetLvstoreUsedClusters(w.ctx,
		tgt.BdevLvolGetLvstoreUsedClustersParams{LvsName: n.store})
	if err != nil || used.More {
		t.Fatal(used, err)
	}
	want := make([]byte, data/region/8)
	for _, r := range used.Ranges {
		for c := r.First(); c < r.First()+r.Count(); c++ {
			off := c * cluster
			if off < mdSize || off >= mdSize+data {
				continue
			}
			k := (off - mdSize) / region
			want[k/8] |= 1 << (k % 8)
		}
	}
	if want[0] == 0 {
		t.Fatalf("no data region used: %v", used.Ranges)
	}

	// The data mirror goes and is started again: its token 0 holds the
	// regions of the used clusters; the metadata mirror runs on.
	w.deleteMirrors(n.data)
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, fenceAll(cntlrReq(3, term, true)))
	got := tokens(n.data)
	if len(got) != 1 || got[0]["bitmap"] != base64.StdEncoding.EncodeToString(want) {
		t.Fatalf("token 0 %v, want %x", got, want)
	}
	if md := tokens(n.md); len(md) != 0 {
		t.Fatalf("a running mirror's token 0 again: %v", md)
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, fenceAll(cntlrReq(4, term, true)))
	if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorSetDataRegions,
		map[string]any{"token": 0}); len(c) != 0 {
		t.Fatalf("token 0 on a pass that started nothing: %v", c)
	}
}

// GetThinDeviceBm: refused while a namespace of the volume serves (not
// parked, or parked and not drained) and on a cntlr that is no primary;
// once every namespace of the volume is parked and drained, bit k is set
// where cluster k of the slice's lvol holds no data, and clear where it
// holds some.
func TestCtaThinDeviceBitmap(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	if err := w.fake.WriteClusters(n.lvol, 0, 9, 40, 63); err != nil {
		t.Fatal(err)
	}
	ask := func() (*pb.GetThinDeviceBmReply, error) {
		return w.s.GetThinDeviceBm(w.ctx, &pb.GetThinDeviceBmRequest{
			ClusterId: testCluster, CnId: testCn, SpId: testSp,
			CntlrId: testCntlr, TdId: testTd, SliceIdx: 0})
	}
	refused := func(what string) {
		t.Helper()
		r, err := ask()
		if err == nil {
			t.Fatalf("%s: answered %x", what, r.GetBitmap())
		}
		if c := status.Code(err); c != codes.FailedPrecondition {
			t.Fatalf("%s: %v", what, err)
		}
	}
	refused("serving")

	parked := fenceAll(cntlrReq(3, term, true))
	parked.NqnToSubsystem[testNqn].NsList[0].Suspended = true
	r := ctaSyncup(t, w.harness, parked)
	if !r.GetCntlrInfo().GetNsIdToGateInfo()[testNs].GetParkedDrained() {
		t.Fatal("not parked and drained")
	}
	bm, err := ask()
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0xfe, 0xfd, 0xff, 0xff, 0xff, 0xfe, 0xff, 0x7f}
	if string(bm.GetBitmap()) != string(want) {
		t.Fatalf("bitmap %x, want %x", bm.GetBitmap(), want)
	}

	// The gate opened again by hand (its mode back to pass) is not
	// drained: refused.
	if err := w.client.DnvGateSetMode(w.ctx, tgt.DnvGateSetModeParams{
		Name: n.gate, Mode: "pass"}); err != nil {
		t.Fatal(err)
	}
	refused("a parked gate open again")

	// A standby's cntlr is refused.
	h := ctaHarness(t)
	ctaSyncup(t, h, cntlrReq(2, term, false))
	if _, err := h.s.GetThinDeviceBm(h.ctx, &pb.GetThinDeviceBmRequest{
		ClusterId: testCluster, CnId: testCn, SpId: testSp, CntlrId: testCntlr,
		TdId: testTd}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a standby's read: %v", err)
	}
}

// GetThinDeviceBm's window: start_cluster and cluster_cnt clusters of the
// slice's part of the volume, bit k for cluster start_cluster+k, set where
// it holds no data, the pad bits clear; a window past the part's end is
// refused.
func TestCtaThinDeviceBitmapWindow(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	if err := w.fake.WriteClusters(n.lvol, 0, 9, 40, 63); err != nil {
		t.Fatal(err)
	}
	parked := fenceAll(cntlrReq(3, term, true))
	parked.NqnToSubsystem[testNqn].NsList[0].Suspended = true
	ctaSyncup(t, w.harness, parked)
	ask := func(start, cnt uint64) (*pb.GetThinDeviceBmReply, error) {
		return w.s.GetThinDeviceBm(w.ctx, &pb.GetThinDeviceBmRequest{
			ClusterId: testCluster, CnId: testCn, SpId: testSp,
			CntlrId: testCntlr, TdId: testTd, StartCluster: start,
			ClusterCnt: cnt})
	}
	bm, err := ask(8, 36)
	if err != nil {
		t.Fatal(err)
	}
	// clusters 9 and 40 of the window [8, 44) hold data: bits 1 and 32
	// clear, the window's other bits set; 36 bits in 5 bytes, the last 4
	// bits clear.
	want := []byte{0xfd, 0xff, 0xff, 0xff, 0x0e}
	if string(bm.GetBitmap()) != string(want) {
		t.Fatalf("window bitmap %x, want %x", bm.GetBitmap(), want)
	}
	if _, err := ask(60, 8); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a window past the end: %v", err)
	}
}
