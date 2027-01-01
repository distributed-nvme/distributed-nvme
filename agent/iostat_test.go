package agent

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ReadBdevIoStat answers every counter bdev_get_iostat writes for the bdev:
// the counts, the copies, each latency with its maximum and minimum, the
// tick rate and the failed IOs by status. A bdev that is not there, and an
// answer that does not list the bdev, carry the error and no counter.
func TestReadBdevIoStat(t *testing.T) {
	dir, err := os.MkdirTemp("", "ios")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	f := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN})
	f.Media().AddFile("/disk", 64<<20, 4096)
	if err := f.Start(dir); err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c := tgt.New(f.Socket(), tgt.Options{})
	defer c.Close()
	ctx := context.Background()
	if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "dk",
		Filename: "/disk"}); err != nil {
		t.Fatal(err)
	}
	// No IO yet: every counter 0, no failed IO.
	if got := ReadBdevIoStat(ctx, c, "dk"); got.GetReadError() != "" ||
		got.GetTickRate() == 0 || got.GetNumReadOps() != 0 ||
		len(got.GetIoError()) != 0 {
		t.Errorf("no IO: %v", got)
	}
	if err := f.AddIO("dk", tgtfake.IoStat{
		BytesRead: 8192, NumReadOps: 2, BytesWritten: 4096, NumWriteOps: 1,
		BytesUnmapped: 1 << 20, NumUnmapOps: 1, BytesCopied: 4096,
		NumCopyOps: 1, ReadLatencyTicks: 30, MaxReadLatencyTicks: 20,
		MinReadLatencyTicks: 10, WriteLatencyTicks: 7,
		MaxWriteLatencyTicks: 7, MinWriteLatencyTicks: 7,
		UnmapLatencyTicks: 5, MaxUnmapLatencyTicks: 5,
		MinUnmapLatencyTicks: 5, CopyLatencyTicks: 3,
		MaxCopyLatencyTicks: 3, MinCopyLatencyTicks: 3,
		IoError: map[string]uint32{"failed": 2}}); err != nil {
		t.Fatal(err)
	}
	got := ReadBdevIoStat(ctx, c, "dk")
	want := &pb.BdevIoStat{BdevName: "dk", TickRate: got.GetTickRate(),
		BytesRead: 8192, NumReadOps: 2, BytesWritten: 4096, NumWriteOps: 1,
		BytesUnmapped: 1 << 20, NumUnmapOps: 1, BytesCopied: 4096,
		NumCopyOps: 1, ReadLatencyTicks: 30, MaxReadLatencyTicks: 20,
		MinReadLatencyTicks: 10, WriteLatencyTicks: 7,
		MaxWriteLatencyTicks: 7, MinWriteLatencyTicks: 7,
		UnmapLatencyTicks: 5, MaxUnmapLatencyTicks: 5,
		MinUnmapLatencyTicks: 5, CopyLatencyTicks: 3,
		MaxCopyLatencyTicks: 3, MinCopyLatencyTicks: 3,
		IoError: map[string]uint32{"failed": 2}}
	if got.GetTickRate() == 0 || !proto.Equal(got, want) {
		t.Errorf("counters %v, want %v", got, want)
	}
	gone := ReadBdevIoStat(ctx, c, "nosuch")
	if gone.GetBdevName() != "nosuch" || gone.GetReadError() == "" ||
		gone.GetTickRate() != 0 || gone.GetNumReadOps() != 0 {
		t.Errorf("a bdev that is not there: %v", gone)
	}

	// An answer that lists another bdev: an error, never zeros.
	sock := filepath.Join(dir, "other.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			if json.NewDecoder(conn).Decode(&req) == nil {
				ans := map[string]any{"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{"tick_rate": 1000, "ticks": 1,
						"bdevs": []map[string]any{{"name": "other",
							"num_read_ops": 5}}}}
				b, _ := json.Marshal(ans)
				_, _ = conn.Write(append(b, '\n'))
			}
			conn.Close()
		}
	}()
	other := tgt.New(sock, tgt.Options{})
	defer other.Close()
	unlisted := ReadBdevIoStat(ctx, other, "dk")
	if !strings.Contains(unlisted.GetReadError(),
		"bdev_get_iostat does not list bdev dk") ||
		unlisted.GetTickRate() != 0 || unlisted.GetNumReadOps() != 0 {
		t.Errorf("a bdev the answer does not list: %v", unlisted)
	}
}
