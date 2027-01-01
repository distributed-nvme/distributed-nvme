package nodecheck

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"syscall"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// The disk's volatile write cache (dnagent.md CM5). dnv sends no flush, so a
// write a host saw complete rests on drives that hold nothing in a volatile
// cache: the row fails a disk that reports one, unless --ignore-write-cache
// passes it with a warning. It reads what the kernel or the drive's
// controller reports: an aio block device's queue/write_cache, a pcie
// drive's VWC bit through dnv_tgt (dnv_tgt_probe_bdev's write_cache) or the
// kernel's namespace while the nvme driver drives it. A file is not judged:
// the device under its file system is not read.

// wcacheRow is the row of the disk's volatile write cache, for either kind.
func (c *checker) wcacheRow(ctx context.Context) Result {
	if res, bad := c.diskOptsRow(wcacheName); bad {
		return res
	}
	if c.opts.DiskKind == DiskKindPcie {
		return c.pcieWcacheRow(ctx)
	}
	return c.aioWcacheRow(ctx)
}

// judgeWcache is the row of a disk, what names, that reports a volatile
// write cache (back) or none.
func (c *checker) judgeWcache(what string, back bool) Result {
	res := Result{Name: wcacheName}
	switch {
	case !back:
		res.Level, res.Detail = LevelOk, what+": no volatile write cache"
		return res
	case c.opts.IgnoreWriteCache:
		res.Level = LevelWarn
		res.Detail = what + " reports a volatile write cache, passed by " +
			"--ignore-write-cache: a power cut can lose writes a host saw " +
			"complete"
	default:
		res.Level = LevelFail
		res.Detail = what + " reports a volatile write cache: dnv sends no " +
			"flush, so a power cut can lose writes a host saw complete"
	}
	res.Fix = "use a drive with no volatile write cache, or one with " +
		"power-loss protection that reports none; --ignore-write-cache " +
		"turns this failure into a warning"
	return res
}

// aioWcacheRow reads an aio disk's write cache: a block device's
// queue/write_cache (agent.Cmd.WriteCache); a file warns.
func (c *checker) aioWcacheRow(ctx context.Context) Result {
	res := Result{Name: wcacheName}
	disk := c.opts.Disk
	cctx, cancel := agent.CmdCtx(ctx)
	_, err := c.env.Oc.ReadDevNo(cctx, disk)
	cancel()
	switch {
	case err == nil:
		wc, err := c.cmd.WriteCache(ctx, disk)
		if err != nil {
			res.Level, res.Detail = LevelWarn, "not read: "+err.Error()
			res.Fix = "read the disk's queue/write_cache by hand"
			return res
		}
		return c.judgeWcache(disk, wc == agent.WriteCacheBack)
	case errors.Is(err, fs.ErrNotExist):
		res.Level, res.Detail = LevelFail, disk+" is not there"
		res.Fix = "name the disk node's block device, by a link under " +
			"/dev/disk/by-id/, or its file, in --disk"
		return res
	case !errors.Is(err, syscall.ENOTBLK):
		res.Level, res.Detail = LevelWarn, "not read: "+err.Error()
		res.Fix = "check " + disk + " by hand"
		return res
	}
	res.Level = LevelWarn
	res.Detail = disk + " is a file: the file system and the device under " +
		"it are not checked"
	res.Fix = "an image file is for tests; for a file on a real disk, read " +
		"the write cache of the device under its file system by hand"
	return res
}

// pcieWcacheRow reads a pcie drive's write cache from three sources in turn:
// the VWC bit of its controller attached in the role's dnv_tgt, read by a
// probe of its namespace bdev; else the kernel's namespace while the nvme
// driver drives it; else none, and the row names the check by hand. A
// drive bound to vfio-pci and attached nowhere, as on a new node before its
// disk node is created, is read by no source.
func (c *checker) pcieWcacheRow(ctx context.Context) Result {
	res := Result{Name: wcacheName}
	bdf, ok := c.pcieAddr()
	if !ok {
		res.Level = LevelWarn
		res.Detail = fmt.Sprintf("not read: --disk %q is no PCI address "+
			"(%s)", c.opts.Disk, vfioName)
		res.Fix = "name the drive by its PCI address in --disk"
		return res
	}
	if c.info != nil {
		b, err := c.pcieBdev(ctx, bdf)
		if err != nil {
			res.Level = LevelWarn
			res.Detail = "not read: " + err.Error()
			res.Fix = "run the check again"
			return res
		}
		if b != nil {
			probe, err := c.client.DnvTgtProbeBdev(ctx,
				tgt.DnvTgtProbeBdevParams{Name: b.Name,
					TimeoutMs: common.DnDiskProbeTimeoutMs})
			if err != nil {
				res.Level = LevelWarn
				// The client's errors name the method: "not read:
				// dnv_tgt_probe_bdev: ...".
				res.Detail = "not read: " + err.Error()
				res.Fix = "run the check again"
				return res
			}
			return c.judgeWcache(fmt.Sprintf("%s (bdev %s)", bdf, b.Name),
				probe.WriteCache)
		}
	}
	if text, ns, ok := c.kernelNsQueue(ctx, bdf, "write_cache",
		func(text string) bool {
			return text == agent.WriteCacheBack ||
				text == agent.WriteCacheThrough
		}); ok {
		return c.judgeWcache(fmt.Sprintf("%s (namespace %s of the nvme "+
			"driver)", bdf, ns), text == agent.WriteCacheBack)
	}
	res.Level = LevelWarn
	res.Detail = fmt.Sprintf("not read: dnv_tgt has no controller of %s "+
		"attached, and the nvme driver does not drive it", bdf)
	res.Fix = "read the drive's volatile write cache by hand before the " +
		"node preparation binds it (nvme id-ctrl, the vwc field), or run " +
		"the check again once the disk node is created"
	return res
}
