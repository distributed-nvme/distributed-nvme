package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ReadBdevIoStat reads one bdev's IO counters from dnv_tgt at the call
// (bdev_get_iostat), for an inspect: every counter the answer carries for
// the bdev, the tick rate of its latencies, and its failed IOs by status. A
// read that fails, and an answer that does not list the bdev, carry the
// error, cut (CutIoStatError), and no counter: a counter never reads 0 for
// a read that did not answer.
func ReadBdevIoStat(ctx context.Context, c *tgt.Client,
	bdev string) *pb.BdevIoStat {
	out := &pb.BdevIoStat{BdevName: bdev}
	ans, err := c.BdevGetIostat(ctx, bdev)
	if err != nil {
		out.ReadError = CutIoStatError(err.Error())
		return out
	}
	var b *tgt.BdevIoCounters
	for i := range ans.Bdevs {
		if ans.Bdevs[i].Name == bdev {
			b = &ans.Bdevs[i]
		}
	}
	if b == nil {
		out.ReadError = CutIoStatError(fmt.Sprintf("%s does not list "+
			"bdev %s", tgt.MethodBdevGetIostat, bdev))
		return out
	}
	out.TickRate = ans.TickRate
	out.BytesRead, out.NumReadOps = b.BytesRead, b.NumReadOps
	out.BytesWritten, out.NumWriteOps = b.BytesWritten, b.NumWriteOps
	out.BytesUnmapped, out.NumUnmapOps = b.BytesUnmapped, b.NumUnmapOps
	out.BytesCopied, out.NumCopyOps = b.BytesCopied, b.NumCopyOps
	out.ReadLatencyTicks = b.ReadLatencyTicks
	out.MaxReadLatencyTicks = b.MaxReadLatencyTicks
	out.MinReadLatencyTicks = b.MinReadLatencyTicks
	out.WriteLatencyTicks = b.WriteLatencyTicks
	out.MaxWriteLatencyTicks = b.MaxWriteLatencyTicks
	out.MinWriteLatencyTicks = b.MinWriteLatencyTicks
	out.UnmapLatencyTicks = b.UnmapLatencyTicks
	out.MaxUnmapLatencyTicks = b.MaxUnmapLatencyTicks
	out.MinUnmapLatencyTicks = b.MinUnmapLatencyTicks
	out.CopyLatencyTicks = b.CopyLatencyTicks
	out.MaxCopyLatencyTicks = b.MaxCopyLatencyTicks
	out.MinCopyLatencyTicks = b.MinCopyLatencyTicks
	if len(b.IoError) > 0 {
		var errs map[string]uint32
		if json.Unmarshal(b.IoError, &errs) == nil && len(errs) > 0 {
			out.IoError = errs
		}
	}
	return out
}
