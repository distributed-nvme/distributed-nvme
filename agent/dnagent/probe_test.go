package dnagent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// recCapture keeps the messages and attributes of the records the default
// logger writes at Info and above.
type recCapture struct {
	mu   sync.Mutex
	recs []map[string]string
}

func (c *recCapture) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }
func (c *recCapture) Handle(_ context.Context, r slog.Record) error {
	m := map[string]string{"msg": r.Message, "level": r.Level.String()}
	r.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.String()
		return true
	})
	c.mu.Lock()
	c.recs = append(c.recs, m)
	c.mu.Unlock()
	return nil
}
func (c *recCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *recCapture) WithGroup(string) slog.Handler      { return c }

// of lists the records of message msg, in order.
func (c *recCapture) of(msg string) []map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]string
	for _, r := range c.recs {
		if r["msg"] == msg {
			out = append(out, r)
		}
	}
	return out
}

// captureRecs makes the default logger keep its records for the test's
// length.
func captureRecs(t *testing.T) *recCapture {
	c := &recCapture{}
	old := slog.Default()
	slog.SetDefault(slog.New(c))
	t.Cleanup(func() { slog.SetDefault(old) })
	return c
}

// probeHarness is a harness whose read passes probe the disk, on a clock
// the test moves (advance), with a disk node whose store stands.
func probeHarness(t *testing.T, ho harnessOpts) (*harness, *atomic.Int64) {
	t.Helper()
	h := newHarness(t, ho)
	h.srv.probes = true
	shift := &atomic.Int64{}
	h.srv.now = func() time.Time { return time.Now().Add(time.Duration(shift.Load())) }
	h.syncupDn(false, 0)
	h.syncupDn(true, 0)
	return h, shift
}

// probesSince lists the params of each dnv_tgt_probe_bdev call since mark,
// in order.
func (h *harness) probesSince(mark int) []string {
	var out []string
	for _, c := range h.fake.Calls()[mark:] {
		if c.Method == tgt.MethodDnvTgtProbeBdev {
			out = append(out, string(c.Params))
		}
	}
	return out
}

// probeRecord is the disk node's probe record.
func (h *harness) probeRecord() diskProbe {
	st := h.srv.getDn(h.dkey())
	h.srv.mu.Lock()
	defer h.srv.mu.Unlock()
	return st.probe
}

// diskRow is the disk row of the disk node's latest observation.
func (h *harness) diskRow() *pb.ResInfo { return h.dnInfo().GetDnInfo().GetDiskInfo() }

// wantDiskRow fails the test unless row has status and its details start
// with prefix.
func wantDiskRow(t *testing.T, what string, row *pb.ResInfo, status pb.ResStatus, prefix string) {
	t.Helper()
	if row.GetStatus() != status || !strings.HasPrefix(row.GetDetails(), prefix) {
		t.Fatalf("%s: disk row %v, want %v with %q", what, row, status, prefix)
	}
}

// The agent's defaults: read passes probe, at most once per
// DnDiskProbeInterval, giving dnv_tgt DnDiskProbeTimeoutMs.
func TestProbeDefaults(t *testing.T) {
	s := NewDnAgentServer(Options{Oc: common.NewLimitedOsClient(0),
		LocalStore: t.TempDir()})
	if !s.probes || s.probeInterval != common.DnDiskProbeInterval ||
		s.probeTimeoutMs != common.DnDiskProbeTimeoutMs {
		t.Errorf("probes %v, interval %v, timeout %d", s.probes, s.probeInterval, s.probeTimeoutMs)
	}
}

// A read of a disk node whose disk fails its reads: the disk row is an
// error whose text starts "probe: " and keeps the disk's own text, the
// store row stays OK with its counts, the reply's code is 0 and names
// nothing, the read sends no mutating call, and one record says it.
func TestProbeFailsTheDiskRow(t *testing.T) {
	h, _ := probeHarness(t, harnessOpts{})
	recs := captureRecs(t)
	h.media.File(h.opts.Disk).FailReads(true)
	mark := h.callMark()
	info := h.readDn()
	wantDiskRow(t, "a failed probe", info.GetDiskInfo(), pb.ResStatus_RES_STATUS_ERROR,
		"probe: dnv_tgt_probe_bdev: the read of block 0 of "+h.ids().diskBdev()+" failed")
	if !strings.Contains(info.GetDiskInfo().GetDetails(), "; aio "+h.opts.Disk) {
		t.Errorf("the row loses the disk's text: %v", info.GetDiskInfo())
	}
	if info.GetLvstoreInfo().GetStatus() != pb.ResStatus_RES_STATUS_OK || info.GetDiskCounts() == nil ||
		info.GetLvstore() == nil {
		t.Errorf("the store: %v, %v", info.GetLvstoreInfo(), info.GetDiskCounts())
	}
	if r := h.dnInfo().GetAgentReply(); r.GetCode() != 0 || r.GetDetails() != "" {
		t.Errorf("the read's verdict: %v", r)
	}
	if m := h.mutationsSince(mark); len(m) != 0 {
		t.Errorf("the read sent %v", m)
	}
	want := fmt.Sprintf(`{"name":"%s","offset_blocks":0,"timeout_ms":%d}`, h.ids().diskBdev(),
		common.DnDiskProbeTimeoutMs)
	if p := h.probesSince(mark); len(p) != 1 || p[0] != want {
		t.Errorf("probes %v, want one %s", p, want)
	}
	rs := recs.of(msgDiskProbeFailed)
	if len(rs) != 1 || rs[0]["level"] != "WARN" || rs[0]["bdev"] != h.ids().diskBdev() ||
		rs[0]["dn_id"] != fmt.Sprint(h.dn) || rs[0]["cluster_id"] != fmt.Sprint(testCluster) ||
		!strings.Contains(rs[0]["error"], "the read of block 0") {
		t.Errorf("records %v", rs)
	}
}

// A disk that reads again: the read past the interval makes the row OK, and
// one record says the probe recovered.
func TestProbeRecovers(t *testing.T) {
	h, shift := probeHarness(t, harnessOpts{})
	recs := captureRecs(t)
	disk := h.media.File(h.opts.Disk)
	disk.FailReads(true)
	wantDiskRow(t, "failing", h.readDn().GetDiskInfo(), pb.ResStatus_RES_STATUS_ERROR, "probe: ")
	disk.FailReads(false)
	shift.Add(int64(h.srv.probeInterval))
	wantDiskRow(t, "recovered", h.readDn().GetDiskInfo(), pb.ResStatus_RES_STATUS_OK, "aio ")
	rs := recs.of(msgDiskProbeRecovered)
	if len(rs) != 1 || rs[0]["level"] != "INFO" || rs[0]["bdev"] != h.ids().diskBdev() {
		t.Errorf("records %v", rs)
	}
	shift.Add(int64(h.srv.probeInterval))
	h.readDn()
	if len(recs.of(msgDiskProbeRecovered)) != 1 || len(recs.of(msgDiskProbeFailed)) != 1 {
		t.Errorf("a verdict that does not change logs again: %v", recs.recs)
	}
}

// Two reads within the interval send one probe; a read past it sends the
// second.
func TestProbeIsRateLimited(t *testing.T) {
	h, shift := probeHarness(t, harnessOpts{})
	mark := h.callMark()
	h.readDn()
	shift.Add(int64(h.srv.probeInterval / 2))
	h.readDn()
	if p := h.probesSince(mark); len(p) != 1 {
		t.Fatalf("two reads within the interval: %v", p)
	}
	shift.Add(int64(h.srv.probeInterval / 2))
	h.readDn()
	if p := h.probesSince(mark); len(p) != 2 {
		t.Fatalf("a read past the interval: %v", p)
	}
}

// A converge never probes: a SyncupDn after a stored failure sends no probe
// and answers the disk row in error from the record, whatever the record's
// age; a converge that makes the disk bdev clears the record.
func TestConvergeNeverProbes(t *testing.T) {
	h, shift := probeHarness(t, harnessOpts{})
	disk := h.media.File(h.opts.Disk)
	disk.FailReads(true)
	h.readDn()
	disk.FailReads(false)
	shift.Add(int64(2 * h.srv.probeInterval))
	mark := h.callMark()
	reply := h.syncupDn(true, 0)
	wantDiskRow(t, "a converge", reply.GetDnInfo().GetDiskInfo(), pb.ResStatus_RES_STATUS_ERROR,
		"probe: dnv_tgt_probe_bdev: the read of block 0")
	if reply.GetDnInfo().GetLvstoreInfo().GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("the store: %v", reply.GetDnInfo().GetLvstoreInfo())
	}
	if p := h.probesSince(mark); len(p) != 0 {
		t.Fatalf("a converge probed: %v", p)
	}
	// A new disk bdev has no verdict.
	if err := h.opts.Tgt.BdevAioDelete(context.Background(), h.ids().diskBdev()); err != nil {
		t.Fatal(err)
	}
	reply = h.syncupDn(true, 0)
	wantDiskRow(t, "a converge that made the disk", reply.GetDnInfo().GetDiskInfo(),
		pb.ResStatus_RES_STATUS_OK, "made: aio ")
	if p := h.probesSince(mark); len(p) != 0 {
		t.Fatalf("a converge probed: %v", p)
	}
	rec := h.probeRecord()
	if rec != (diskProbe{}) {
		t.Errorf("the record stays: %+v", rec)
	}
}

// The answers of the probe: -EBUSY and -ESHUTDOWN keep the last verdict,
// its record as old as it was; -ETIMEDOUT, -EIO, -ENODEV and method not
// found are stored, so that the next read within the interval sends none
// and answers it; a call with no answer errs the row for that pass alone
// and stores nothing. A read after a verdict kept or an answer not stored
// probes again, within the interval of the call that got it.
func TestProbeAnswers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fault    tgtfake.Fault
		failBack bool
		// stored says the answer is the record; kept, that the last
		// verdict stays, its record unchanged.
		stored, kept bool
		text         string
	}{
		{name: "busy after a failure", fault: tgtfake.Fault{Code: -int(syscall.EBUSY)}, failBack: true,
			kept: true, text: "probe: dnv_tgt_probe_bdev: the read of block 0"},
		{name: "busy after a success", fault: tgtfake.Fault{Code: -int(syscall.EBUSY)}, kept: true},
		{name: "shutting down", fault: tgtfake.Fault{Code: -int(syscall.ESHUTDOWN)}, failBack: true,
			kept: true, text: "probe: dnv_tgt_probe_bdev: the read of block 0"},
		{name: "timed out", fault: tgtfake.Fault{Code: -int(syscall.ETIMEDOUT),
			Message: "the read of block 0 of x did not end within 2000 ms"}, stored: true,
			text: "probe: dnv_tgt_probe_bdev: the read of block 0 of x did not end within 2000 ms"},
		{name: "an IO error", fault: tgtfake.Fault{Code: -int(syscall.EIO)}, stored: true,
			text: "probe: dnv_tgt_probe_bdev: Input/output error"},
		{name: "no bdev", fault: tgtfake.Fault{Code: -int(syscall.ENODEV)}, stored: true,
			text: "probe: dnv_tgt_probe_bdev: No such device"},
		{name: "a dnv_tgt without the method", fault: tgtfake.Fault{Code: tgt.CodeMethodNotFound},
			stored: true, text: "probe: dnv_tgt_probe_bdev: Method not found"},
		{name: "no answer", fault: tgtfake.Fault{NoAnswer: true}, text: "probe: dnv_tgt_probe_bdev: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, shift := probeHarness(t, harnessOpts{})
			disk := h.media.File(h.opts.Disk)
			disk.FailReads(tc.failBack)
			h.readDn()
			disk.FailReads(false)
			shift.Add(int64(h.srv.probeInterval))
			ft := tc.fault
			ft.Method, ft.Times = tgt.MethodDnvTgtProbeBdev, 1
			ref := h.fake.AddFault(ft)
			mark := h.callMark()
			row := h.readDn().GetDiskInfo()
			if ref.Hits() != 1 {
				t.Fatalf("the read sent no probe")
			}
			switch {
			case tc.text == "":
				wantDiskRow(t, "the answer", row, pb.ResStatus_RES_STATUS_OK, "aio ")
			default:
				wantDiskRow(t, "the answer", row, pb.ResStatus_RES_STATUS_ERROR, tc.text)
			}
			// The next read, within the interval of the faulted one.
			shift.Add(int64(time.Second))
			row = h.readDn().GetDiskInfo()
			probes := len(h.probesSince(mark))
			switch {
			case tc.stored:
				if probes != 1 {
					t.Errorf("the next read probed again: %d probes", probes)
				}
				wantDiskRow(t, "the next read", row, pb.ResStatus_RES_STATUS_ERROR, tc.text)
			default:
				if probes != 2 {
					t.Errorf("the next read did not probe again: %d probes", probes)
				}
				wantDiskRow(t, "the next read", row, pb.ResStatus_RES_STATUS_OK, "aio ")
			}
		})
	}
}

// The record follows dnv_tgt's instance: after a restart of dnv_tgt the
// first read under the new instance probes, whatever the record's age.
func TestProbeFollowsTheInstance(t *testing.T) {
	h, _ := probeHarness(t, harnessOpts{})
	h.srv.probeInterval = time.Hour
	h.readDn()
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	// The disk bdev stands in the new instance before any converge of the
	// agent makes it, so that no new bdev clears the record.
	if _, err := h.opts.Tgt.BdevAioCreate(context.Background(), tgt.BdevAioCreateParams{
		Name: h.ids().diskBdev(), Filename: h.opts.Disk, BlockSize: common.BlockSize,
		Fallocate: true}); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	h.readDn()
	calls := h.fake.Calls()[mark:]
	n := 0
	for _, c := range calls {
		if c.Method == tgt.MethodDnvTgtProbeBdev {
			n++
			if c.Instance != h.fake.Instance() {
				t.Errorf("a probe under instance %s", c.Instance)
			}
		}
	}
	if n != 1 {
		t.Fatalf("the first read under the new instance sent %d probes", n)
	}
	rec := h.probeRecord()
	if rec.instance != h.fake.Instance() || rec.failure != "" {
		t.Errorf("record %+v", rec)
	}
}

// The probe reads the disk bdev: under --blk4k the disk of 512-byte blocks,
// not the adapter over it; for a pcie disk the drive's namespace bdev.
func TestProbeTargetsTheDiskBdev(t *testing.T) {
	for _, ho := range []harnessOpts{{blk4k: true}, {kind: DiskKindPcie}} {
		t.Run(fmt.Sprintf("%s blk4k %v", ho.kind, ho.blk4k), func(t *testing.T) {
			h, _ := probeHarness(t, ho)
			mark := h.callMark()
			wantDiskRow(t, "a read", h.readDn().GetDiskInfo(), pb.ResStatus_RES_STATUS_OK, "")
			want := fmt.Sprintf(`{"name":"%s","offset_blocks":0,"timeout_ms":%d}`, h.ids().diskBdev(),
				common.DnDiskProbeTimeoutMs)
			if p := h.probesSince(mark); len(p) != 1 || p[0] != want {
				t.Errorf("probes %v, want %s", p, want)
			}
		})
	}
}

// The disk's write cache record (DN51): an aio block device that reports
// "write back" logs it once at the start, one that reports "write through"
// logs none, a file logs none, a read that fails logs that, and the start
// goes on in every case; the probes of an aio disk, whose bdev always
// reports a write cache, log nothing more; a pcie drive that reports a
// volatile write cache logs it at its first successful probe, once in the
// process.
func TestStartWarnsOfAWriteCache(t *testing.T) {
	for _, tc := range []struct {
		name string
		// wc is what the disk's queue/write_cache reads; "" makes the disk
		// a file, "-" a read that fails.
		wc          string
		want, wantR int
	}{
		{name: "write back", wc: agent.WriteCacheBack, want: 1},
		{name: "write through", wc: agent.WriteCacheThrough},
		{name: "a file"},
		{name: "not read", wc: "-", wantR: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{noStart: true})
			oc := h.withFaultOc()
			if tc.wc != "" {
				oc.blockDev(h.opts.Disk, "8:16", tc.wc)
			}
			recs := captureRecs(t)
			h.start()
			h.syncupDn(false, 0)
			h.srv.probes = true
			h.srv.probeInterval = 0
			mark := h.callMark()
			h.readDn()
			h.readDn()
			if p := h.probesSince(mark); len(p) != 2 {
				t.Fatalf("probes %v, want two", p)
			}
			if row := h.diskRow(); row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
				t.Fatalf("the probe fails: %v", row)
			}
			if rs := recs.of(msgDiskWriteCache); len(rs) != tc.want ||
				tc.want == 1 && (rs[0]["disk"] != h.opts.Disk || rs[0]["disk_kind"] != DiskKindAio ||
					rs[0]["level"] != "WARN") {
				t.Errorf("write cache records %v", rs)
			}
			if rs := recs.of(msgDiskWriteCacheNotRead); len(rs) != tc.wantR ||
				tc.wantR == 1 && !strings.Contains(rs[0]["error"], "write_cache") {
				t.Errorf("not-read records %v", rs)
			}
		})
	}
	t.Run("pcie", func(t *testing.T) {
		h := newHarness(t, harnessOpts{kind: DiskKindPcie, noStart: true})
		h.media.Drive(h.opts.Disk).WriteCache = true
		recs := captureRecs(t)
		h.start()
		h.srv.probes = true
		h.srv.probeInterval = 0
		h.syncupDn(false, 0)
		if rs := recs.of(msgDiskWriteCache); len(rs) != 0 {
			t.Fatalf("records before a probe: %v", rs)
		}
		h.readDn()
		h.readDn()
		rs := recs.of(msgDiskWriteCache)
		if len(rs) != 1 || rs[0]["disk"] != h.opts.Disk || rs[0]["disk_kind"] != DiskKindPcie {
			t.Errorf("records %v", rs)
		}
		if row := h.diskRow(); row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			t.Errorf("the record changes the row: %v", row)
		}
	})
}
