package nodecheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// The rows of a disk node's disk: for a pcie disk the IOMMU and the drive's
// binding to vfio-pci, which dnv-node-prep.sh makes (dataplane.md DP8), and
// for every disk the block size rule the disk node agent holds the disk to
// (dnagent.md DN28): 4096-byte blocks, or 512-byte ones under --blk4k; and
// the disk's volatile write cache (wcache.go).

// pcieAddr is the --disk of a pcie disk in its full form; ok is false when
// it is no PCI address.
func (c *checker) pcieAddr() (string, bool) {
	return common.CanonPciAddr(c.opts.Disk)
}

func devDir(bdf string) string { return pciDevicesDir + "/" + bdf }

// iommuRow is the IOMMU, which vfio-pci needs: on, with the drive in an
// IOMMU group.
func (c *checker) iommuRow(ctx context.Context) Result {
	res := Result{Name: iommuName}
	fixOn := "turn the IOMMU on in the firmware (VT-d or AMD-Vi) and on " +
		"the kernel's command line (intel_iommu=on or amd_iommu=on), then " +
		"reboot: vfio-pci needs it"
	groups, there, err := c.readDir(ctx, iommuGroupsDir)
	switch {
	case err != nil:
		res.Level, res.Detail = LevelWarn, "not read: "+err.Error()
		res.Fix = "list " + iommuGroupsDir + " by hand"
		return res
	case !there || len(groups) == 0:
		res.Level = LevelFail
		res.Detail = "off: " + iommuGroupsDir + " holds no group"
		res.Fix = fixOn
		return res
	}
	bdf, ok := c.pcieAddr()
	if !ok {
		res.Level = LevelWarn
		res.Detail = fmt.Sprintf("not read: --disk %q is no PCI address "+
			"(%s); %d IOMMU groups", c.opts.Disk, vfioName, len(groups))
		res.Fix = "name the drive by its PCI address in --disk"
		return res
	}
	members, there, err := c.readDir(ctx, devDir(bdf)+"/iommu_group/devices")
	if err == nil && !there {
		_, devThere, devErr := c.readDir(ctx, devDir(bdf))
		switch {
		case devErr != nil:
			err = devErr
		case !devThere:
			res.Level = LevelWarn
			res.Detail = fmt.Sprintf("not read: no PCI device %s (%s); "+
				"%d IOMMU groups", bdf, vfioName, len(groups))
			res.Fix = "name a drive of this machine in --disk"
			return res
		default:
			res.Level = LevelFail
			res.Detail = fmt.Sprintf("%s is in no IOMMU group", bdf)
			res.Fix = fixOn
			return res
		}
	}
	if err != nil {
		res.Level, res.Detail = LevelWarn, "not read: "+err.Error()
		res.Fix = "list " + devDir(bdf) + "/iommu_group/devices by hand"
		return res
	}
	others := slices.DeleteFunc(slices.Clone(members),
		func(m string) bool { return m == bdf })
	group := "alone in its IOMMU group"
	if len(others) > 0 {
		group = "in an IOMMU group with " + strings.Join(others, ", ")
	}
	res.Level = LevelOk
	res.Detail = fmt.Sprintf("on, %d IOMMU groups; %s is %s", len(groups),
		bdf, group)
	return res
}

// vfioRow is the drive's binding to vfio-pci, the role's settings allowing
// dnv_tgt to take it (DNV_TGT_PCI), and node.env listing it, so that the
// node preparation binds it again at the next boot (DNV_PCIE_DRIVES).
func (c *checker) vfioRow(ctx context.Context) Result {
	res := Result{Name: vfioName}
	bdf, ok := c.pcieAddr()
	if !ok {
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("--disk %q is no PCI address, which a "+
			"pcie disk needs", c.opts.Disk)
		res.Fix = "name the drive by its PCI address, such as " +
			"0000:01:00.0, in the disk node agent's --disk"
		return res
	}
	_, there, err := c.readDir(ctx, devDir(bdf))
	if err == nil && !there {
		res.Level, res.Detail = LevelFail, "no PCI device "+bdf
		res.Fix = "name a drive of this machine (lspci -D lists them) in " +
			"--disk"
		return res
	}
	var bound []string
	if err == nil {
		bound, _, err = c.readDir(ctx, pciDriversDir+"/"+vfioDriver)
	}
	if err != nil {
		res.Level, res.Detail = LevelWarn, "not read: "+err.Error()
		res.Fix = "list " + pciDriversDir + "/" + vfioDriver + " by hand"
		return res
	}
	nodeEnv := c.node.path
	if !slices.Contains(bound, bdf) {
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s is bound to %s, not %s", bdf,
			c.driverOf(ctx, bdf), vfioDriver)
		res.Fix = fmt.Sprintf("list it in %s of %s and run systemctl "+
			"restart dnv-node-prep", envPcieDrives, nodeEnv)
		return res
	}
	if c.own.set == nil {
		r := c.notReadSettings(res.Name)
		r.Detail += "; " + bdf + " is bound to " + vfioDriver
		return r
	}
	if !slices.Contains(c.own.set.allowed, bdf) {
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s is bound to %s, but %s of %s does "+
			"not allow it: dnv_tgt does not take it", bdf, vfioDriver,
			envPci, c.own.env.path)
		res.Fix = fmt.Sprintf("add %s %s to %s of %s and %s", argPciAllowed,
			bdf, envPci, c.own.env.path, c.restartAdvice())
		return res
	}
	res.Level = LevelOk
	res.Detail = fmt.Sprintf("%s is bound to %s, and %s allows it", bdf,
		vfioDriver, envPci)
	listed := false
	if c.node.err == nil && c.node.there {
		for _, word := range strings.Fields(c.node.values[envPcieDrives]) {
			if canon, ok := common.CanonPciAddr(word); ok && canon == bdf {
				listed = true
			}
		}
	}
	if !listed {
		res.Level = LevelWarn
		res.Detail = fmt.Sprintf("%s does not list it in %s: the next "+
			"boot leaves it to the nvme driver; %s", nodeEnv, envPcieDrives,
			res.Detail)
		res.Fix = fmt.Sprintf("add %s to %s of %s", bdf, envPcieDrives,
			nodeEnv)
	}
	return res
}

// driverOf names the driver a PCI device is bound to, by the driver whose
// directory lists it, or says it has none.
func (c *checker) driverOf(ctx context.Context, bdf string) string {
	drivers, _, err := c.readDir(ctx, pciDriversDir)
	if err != nil {
		return "a driver not read (" + err.Error() + ")"
	}
	for _, d := range drivers {
		if d == vfioDriver {
			continue
		}
		devs, _, err := c.readDir(ctx, pciDriversDir+"/"+d)
		if err == nil && slices.Contains(devs, bdf) {
			return d
		}
	}
	return "no driver"
}

// blockRow is the disk's block size against the rule the disk node agent
// holds it to: for an aio block device its logical block size from sysfs;
// for an aio file, which the agent opens with the block size it takes, no
// rule but that it is a file; for a pcie drive its namespace's block size
// from dnv_tgt when a controller of the drive is attached there, else from
// the kernel's namespace while the nvme driver drives it.
func (c *checker) blockRow(ctx context.Context) Result {
	if res, bad := c.diskOptsRow(blockName); bad {
		return res
	}
	if c.opts.DiskKind == DiskKindPcie {
		return c.pcieBlockRow(ctx)
	}
	return c.aioBlockRow(ctx)
}

// diskOptsRow is the failure of the disk row name when the options name no
// disk, or a kind that is neither aio nor pcie; bad is false when they name
// both.
func (c *checker) diskOptsRow(name string) (Result, bool) {
	res := Result{Name: name}
	switch {
	case c.opts.Disk == "":
		res.Level, res.Detail = LevelFail, "no disk named"
		res.Fix = "pass the disk node agent's --disk, or its --config"
	case c.opts.DiskKind != DiskKindAio && c.opts.DiskKind != DiskKindPcie:
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("--disk-kind %q: the kinds are %s and %s",
			c.opts.DiskKind, DiskKindAio, DiskKindPcie)
		res.Fix = "pass the disk node agent's --disk-kind"
	default:
		return res, false
	}
	return res, true
}

// wantBlock is the block size the disk must have: 512 bytes under --blk4k,
// 4096 otherwise.
func (c *checker) wantBlock() uint64 {
	if c.opts.Blk4k {
		return common.DnBlk4kDiskBlockSize
	}
	return common.BlockSize
}

// judgeBlock is the block size row of a disk, what names, of block-byte
// blocks.
func (c *checker) judgeBlock(what string, block uint64) Result {
	res := Result{Name: blockName}
	switch want := c.wantBlock(); {
	case block == want && c.opts.Blk4k:
		res.Level = LevelOk
		res.Detail = fmt.Sprintf("%s: %d-byte blocks, under --blk4k's "+
			"adapter of %d-byte blocks", what, block, common.BlockSize)
	case block == want:
		res.Level = LevelOk
		res.Detail = fmt.Sprintf("%s: %d-byte blocks", what, block)
	case c.opts.Blk4k && block == common.BlockSize:
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s has %d-byte blocks: --blk4k is for a "+
			"disk of %d-byte blocks", what, block,
			common.DnBlk4kDiskBlockSize)
		res.Fix = "drop the disk node agent's --blk4k"
	case !c.opts.Blk4k && block == common.DnBlk4kDiskBlockSize:
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s has %d-byte blocks, which take "+
			"--blk4k, the adapter of %d-byte blocks between the disk and "+
			"the store", what, block, common.BlockSize)
		res.Fix = "give the disk node agent --blk4k"
	default:
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s has %d-byte blocks: a disk node "+
			"takes %d, or %d under --blk4k", what, block, common.BlockSize,
			common.DnBlk4kDiskBlockSize)
		res.Fix = fmt.Sprintf("use a disk of %d-byte blocks (nvme format "+
			"sets a drive's), or of %d-byte blocks with --blk4k",
			common.BlockSize, common.DnBlk4kDiskBlockSize)
	}
	return res
}

func (c *checker) aioBlockRow(ctx context.Context) Result {
	res := Result{Name: blockName}
	disk := c.opts.Disk
	cctx, cancel := agent.CmdCtx(ctx)
	_, err := c.env.Oc.ReadDevNo(cctx, disk)
	cancel()
	switch {
	case err == nil:
		sizes, err := c.cmd.DiskSizes(ctx, disk)
		if sizes.LogicalBlock == 0 {
			res.Level, res.Detail = LevelWarn, "not read: "+errText(err)
			res.Fix = "read the disk's queue/logical_block_size by hand"
			return res
		}
		return c.judgeBlock(disk, sizes.LogicalBlock)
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
	stdout, stderr, _, err := c.cmd.Run(ctx, "stat", "-L", "-c", "%s|%F",
		disk)
	if err != nil {
		res.Level = LevelWarn
		res.Detail = "not read: stat " + disk + ": " +
			strings.TrimSpace(stderr+" "+err.Error())
		res.Fix = "check " + disk + " by hand"
		return res
	}
	size, kind, _ := strings.Cut(strings.TrimSpace(stdout), "|")
	if kind != "regular file" {
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s is neither a block device nor a "+
			"file: a %s", disk, kind)
		res.Fix = "name a block device or a file in --disk"
		return res
	}
	res.Level = LevelOk
	res.Detail = fmt.Sprintf("%s: a file of %s bytes, which the agent "+
		"opens with %d-byte blocks", disk, size, c.wantBlock())
	return res
}

// nvmeNsInfo is the part of an NVMe namespace bdev's driver_specific the
// check reads: the PCI address of each path.
type nvmeNsInfo struct {
	Nvme []struct {
		PciAddress string `json:"pci_address"`
	} `json:"nvme"`
}

func (c *checker) pcieBlockRow(ctx context.Context) Result {
	res := Result{Name: blockName}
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
			res.Detail = "not read: bdev_get_bdevs: " + err.Error()
			res.Fix = "read the drive's namespace with bdev_get_bdevs by hand"
			return res
		}
		if b != nil {
			return c.judgeBlock(fmt.Sprintf("%s (bdev %s)", bdf, b.Name),
				uint64(b.BlockSize))
		}
	}
	if block, ns, ok := c.kernelNsBlock(ctx, bdf); ok {
		return c.judgeBlock(fmt.Sprintf("%s (namespace %s of the nvme "+
			"driver)", bdf, ns), block)
	}
	res.Level = LevelWarn
	res.Detail = fmt.Sprintf("not read: dnv_tgt has no controller of %s "+
		"attached, and the nvme driver drives none of its namespaces", bdf)
	res.Fix = "the disk node agent refuses a drive of another block size " +
		"when its disk node is created; read the drive's block size by hand"
	return res
}

// pcieBdev is the namespace bdev of the drive at bdf in the role's dnv_tgt:
// the bdev one of whose NVMe paths has that PCI address, nil when none has;
// an error when dnv_tgt's listing failed.
func (c *checker) pcieBdev(ctx context.Context, bdf string) (*tgt.Bdev,
	error) {
	bdevs, err := c.client.BdevGetBdevs(ctx, "")
	if err != nil {
		return nil, err
	}
	for i := range bdevs {
		b := &bdevs[i]
		var info nvmeNsInfo
		if len(b.DriverSpecific) == 0 ||
			json.Unmarshal(b.DriverSpecific, &info) != nil {
			continue
		}
		for _, p := range info.Nvme {
			if canon, ok := common.CanonPciAddr(p.PciAddress); ok &&
				canon == bdf {
				return b, nil
			}
		}
	}
	return nil, nil
}

// kernelNsBlock reads the logical block size of namespace 1 of the drive at
// bdf while the nvme driver drives it (kernelNsQueue).
func (c *checker) kernelNsBlock(ctx context.Context, bdf string) (uint64,
	string, bool) {
	text, ns, ok := c.kernelNsQueue(ctx, bdf, "logical_block_size",
		func(text string) bool {
			block, err := strconv.ParseUint(text, 10, 64)
			return err == nil && block != 0
		})
	if !ok {
		return 0, "", false
	}
	block, _ := strconv.ParseUint(text, 10, 64)
	return block, ns, true
}

// kernelNsQueue reads the file name of the queue/ directory of namespace 1
// of the drive at bdf while the nvme driver drives it: of the first
// namespace 1 among the drive's controllers in sysfs, the visible block
// device (nvme0n1) or its path device under native multipath (nvme0c0n1),
// whose file reads a text, whitespace-stripped, that accept takes. It
// answers the text and the namespace; ok is false when none does.
func (c *checker) kernelNsQueue(
	ctx context.Context,
	bdf string,
	name string,
	accept func(text string) bool,
) (string, string, bool) {
	ctrlDir := devDir(bdf) + "/nvme"
	ctrls, _, err := c.readDir(ctx, ctrlDir)
	if err != nil {
		return "", "", false
	}
	for _, ctrl := range ctrls {
		entries, _, err := c.readDir(ctx, ctrlDir+"/"+ctrl)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasPrefix(e, ctrl) || !strings.HasSuffix(e, "n1") {
				continue
			}
			text, there, err := c.readFile(ctx,
				ctrlDir+"/"+ctrl+"/"+e+"/queue/"+name)
			if err != nil || !there {
				continue
			}
			if text = strings.TrimSpace(text); accept(text) {
				return text, e, true
			}
		}
	}
	return "", "", false
}

func errText(err error) string {
	if err == nil {
		return "no answer"
	}
	return err.Error()
}
