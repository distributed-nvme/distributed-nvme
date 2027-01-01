package dnagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The disk (DN28). An aio disk is a file or a block device that
// bdev_aio_create opens with the agent's block size and, for an image file
// only, fallocate (so that an unmap punches a hole); a pcie disk is the
// namespace 1 of a drive that bdev_nvme_attach_controller attaches by its PCI
// address. The disk's block size is 4096 bytes, or 512 under --blk4k, which
// puts dnv_blk4k's adapter of 4096-byte blocks between the disk and the store;
// any other block size is the disk row's error and nothing is made on the
// disk. A read pass also probes the disk bdev (probeDisk, DN50).

// ResTracker keys of a disk node's rows.
const (
	resKeyDisk     = "disk"
	resKeyLvstore  = "lvstore"
	resKeyListener = "listener"
)

// diskFacts are what the OS says of an aio disk.
type diskFacts struct {
	// bytes is its size.
	bytes uint64
	// block is a block device's logical block size; 0 for a file.
	block uint32
	// blockDev says it is a block device.
	blockDev bool
}

// readAioDisk (DN26, DN28) reads the --disk of an aio disk in the agent's own
// process: a block device's size and logical block size from sysfs, a file's
// size by stat. A read that did not answer is an error, never a size.
func (s *DnAgentServer) readAioDisk(ctx context.Context) (diskFacts, error) {
	cctx, cancel := agent.CmdCtx(ctx)
	_, err := s.oc.ReadDevNo(cctx, s.disk)
	cancel()
	if err == nil {
		sizes, err := s.cmd.DiskSizes(ctx, s.disk)
		if err != nil {
			return diskFacts{}, err
		}
		return diskFacts{bytes: sizes.Bytes,
			block: uint32(sizes.LogicalBlock), blockDev: true}, nil
	}
	if !errors.Is(err, syscall.ENOTBLK) {
		return diskFacts{}, fmt.Errorf("disk %s: %w", s.disk, err)
	}
	stdout, stderr, _, err := s.cmd.Run(ctx, "stat", "-L", "-c", "%s %F",
		s.disk)
	if err != nil {
		return diskFacts{}, fmt.Errorf("stat %s: %w: %s", s.disk, err,
			strings.TrimSpace(stderr))
	}
	fields := strings.SplitN(strings.TrimSpace(stdout), " ", 2)
	size, perr := strconv.ParseUint(fields[0], 10, 64)
	if perr != nil || len(fields) != 2 || fields[1] != "regular file" {
		return diskFacts{}, fmt.Errorf("disk %s is neither a block device "+
			"nor a file: stat answers %q", s.disk, strings.TrimSpace(stdout))
	}
	return diskFacts{bytes: size}, nil
}

// wantBlock is the block size the disk bdev must have: 512 under --blk4k,
// 4096 otherwise.
func (s *DnAgentServer) wantBlock() uint32 {
	if s.blk4k {
		return common.DnBlk4kDiskBlockSize
	}
	return common.BlockSize
}

// blockRefusal (DN28) says why a disk of block-byte blocks is refused, "" when
// it is not.
func (s *DnAgentServer) blockRefusal(block uint32) string {
	switch {
	case block == s.wantBlock():
		return ""
	case s.blk4k && block == common.BlockSize:
		return fmt.Sprintf("disk %s has %d-byte blocks: --blk4k is for a "+
			"disk of %d-byte blocks", s.disk, block,
			common.DnBlk4kDiskBlockSize)
	case !s.blk4k && block == common.DnBlk4kDiskBlockSize:
		return fmt.Sprintf("disk %s has %d-byte blocks: a disk of %d-byte "+
			"blocks takes --blk4k, the adapter of %d-byte blocks between "+
			"the disk and the store", s.disk, block,
			common.DnBlk4kDiskBlockSize, common.BlockSize)
	}
	return fmt.Sprintf("disk %s has %d-byte blocks: a disk node needs %d",
		s.disk, block, s.wantBlock())
}

// pcieAddr is the --disk of a pcie disk in its full form.
func (s *DnAgentServer) pcieAddr() string {
	if canon, ok := common.CanonPciAddr(s.disk); ok {
		return canon
	}
	return s.disk
}

// aioInfo is an aio bdev's driver_specific object.
type aioInfo struct {
	Filename  string `json:"filename"`
	Fallocate bool   `json:"fallocate"`
}

// nvmeInfo is one entry of an NVMe namespace bdev's driver_specific list.
type nvmeInfo struct {
	PciAddress string       `json:"pci_address"`
	Trid       tgt.NvmeTrid `json:"trid"`
}

// diskProblems (DN28) says why the bdev b is not the agent's disk: another
// file or drive, or a block size the agent refuses. Empty when it is.
func (s *DnAgentServer) diskProblems(b *tgt.Bdev) []string {
	var out []string
	switch s.diskKind {
	case DiskKindPcie:
		var paths []nvmeInfo
		if !driverSpecific(b, "nvme", &paths) || len(paths) == 0 {
			out = append(out, b.Name+" is no NVMe namespace bdev")
			break
		}
		found := false
		for _, p := range paths {
			addr, _ := common.CanonPciAddr(p.Trid.Traddr)
			if strings.EqualFold(p.Trid.Trtype, "PCIe") &&
				addr == s.pcieAddr() {
				found = true
			}
		}
		if !found {
			out = append(out, fmt.Sprintf("%s is on %s %s, not on PCIe %s",
				b.Name, paths[0].Trid.Trtype, paths[0].Trid.Traddr,
				s.pcieAddr()))
		}
	default:
		var aio aioInfo
		if !driverSpecific(b, "aio", &aio) {
			out = append(out, b.Name+" is no aio bdev")
			break
		}
		if aio.Filename != s.disk {
			out = append(out, fmt.Sprintf("%s is over %s, not over %s",
				b.Name, aio.Filename, s.disk))
		}
	}
	if why := s.blockRefusal(b.BlockSize); why != "" {
		out = append(out, why)
	}
	return out
}

// adapterProblems says why the bdev a is not the blk4k adapter over the
// disk bdev base: another base, other blocks, another size.
func adapterProblems(a *tgt.Bdev, base *tgt.Bdev) []string {
	var st tgt.Blk4kStatus
	if !driverSpecific(a, "dnv_blk4k", &st) {
		return []string{a.Name + " is no dnv_blk4k adapter"}
	}
	var out []string
	if st.Base != base.Name {
		out = append(out, fmt.Sprintf("%s is over %s, not over %s", a.Name,
			st.Base, base.Name))
	}
	if a.BlockSize != common.BlockSize {
		out = append(out, fmt.Sprintf("%s has %d-byte blocks, not %d",
			a.Name, a.BlockSize, common.BlockSize))
	}
	if want := bdevBytes(base) / common.BlockSize; a.NumBlocks != want {
		out = append(out, fmt.Sprintf("%s has %d blocks, not %d", a.Name,
			a.NumBlocks, want))
	}
	return out
}

// ensureDisk (DN28) is the disk step of a disk node's converge, or with mutate
// false its judge alone: the disk bdev, made if absent, and under --blk4k the
// adapter over it. It answers the disk row and the bdev the store sits on; ok
// is false when no store may be loaded or made this pass. A disk that passes
// every other test is probed (probeDisk, DN50): a failed probe makes the row
// an error and keeps ok true, so that the store is judged, the counts are
// reported and the lvols stay listed as before. A disk bdev made in this pass
// starts with no probe verdict.
func (s *DnAgentServer) ensureDisk(
	ctx context.Context,
	t *agent.ResTracker,
	st *dnState,
	d dnIds,
	l *listing,
	mutate bool,
) (*pb.ResInfo, string, bool) {
	name := d.diskBdev()
	if l.bdevErr != nil {
		return t.Err(resKeyDisk, name, "bdev_get_bdevs: "+
			l.bdevErr.Error()), "", false
	}
	b := l.bdevs[name]
	made := false
	if b == nil {
		if !mutate {
			return t.Missing(resKeyDisk, name, "the disk bdev is not "+
				"made"), "", false
		}
		if why := s.makeDisk(ctx, d); why != "" {
			return t.Err(resKeyDisk, name, why), "", false
		}
		s.listBdevs(ctx, l)
		if l.bdevErr != nil {
			return t.Err(resKeyDisk, name, "bdev_get_bdevs: "+
				l.bdevErr.Error()), "", false
		}
		if b = l.bdevs[name]; b == nil {
			return t.Err(resKeyDisk, name, "made, but not listed"), "",
				false
		}
		made = true
		s.clearProbe(st)
	}
	if problems := s.diskProblems(b); len(problems) > 0 {
		return t.Err(resKeyDisk, name, strings.Join(problems, "; ")+
			"; no store on it"), "", false
	}
	text := fmt.Sprintf("%s %s, %d bytes in %d-byte blocks", s.diskKind,
		s.disk, bdevBytes(b), b.BlockSize)
	if made {
		text = "made: " + text
	}
	base := name
	if s.blk4k {
		adapter, why := s.ensureAdapter(ctx, d, l, b, mutate)
		if why != "" {
			return t.Err(resKeyDisk, d.adapterName(), why+"; no store on "+
				"it"), "", false
		}
		base = adapter
		text += fmt.Sprintf("; adapter %s of %d-byte blocks", adapter,
			common.BlockSize)
	}
	base, why := s.storeBaseOf(ctx, d, l, base, mutate)
	if why != "" {
		return t.Err(resKeyDisk, name, why), "", false
	}
	if failure := s.probeDisk(ctx, st, d, name, mutate); failure != "" {
		return t.Err(resKeyDisk, name, "probe: "+failure+"; "+text), base,
			true
	}
	return t.Ok(resKeyDisk, name, text), base, true
}

// makeDisk (DN28) makes the disk bdev: bdev_aio_create of the agent's block
// size, fallocate for an image file alone, once the block size rule holds for
// a block device; or bdev_nvme_attach_controller of the PCI address. It
// answers why it made none, "" once it made it.
func (s *DnAgentServer) makeDisk(ctx context.Context, d dnIds) string {
	if s.diskKind == DiskKindPcie {
		_, err := s.tgt.BdevNvmeAttachController(ctx,
			tgt.BdevNvmeAttachControllerParams{Name: d.diskName(),
				Trtype: "PCIe", Traddr: s.pcieAddr()})
		if err != nil {
			return fmt.Sprintf("bdev_nvme_attach_controller of PCIe %s: %v",
				s.pcieAddr(), err)
		}
		return ""
	}
	facts, err := s.readAioDisk(ctx)
	if err != nil {
		return err.Error()
	}
	if facts.blockDev {
		if why := s.blockRefusal(facts.block); why != "" {
			return why + "; nothing made"
		}
	}
	_, err = s.tgt.BdevAioCreate(ctx, tgt.BdevAioCreateParams{
		Name: d.diskName(), Filename: s.disk, BlockSize: s.wantBlock(),
		Fallocate: !facts.blockDev})
	if err != nil {
		return fmt.Sprintf("bdev_aio_create of %s (%d bytes, %d-byte "+
			"blocks): %v", s.disk, facts.bytes, s.wantBlock(), err)
	}
	return ""
}

// ensureAdapter (DN28) is the blk4k adapter over the disk bdev base: made if
// absent (dnv_blk4k_create), and checked against it. It answers the adapter's
// name, or why there is none to put a store on.
func (s *DnAgentServer) ensureAdapter(
	ctx context.Context,
	d dnIds,
	l *listing,
	base *tgt.Bdev,
	mutate bool,
) (string, string) {
	name := d.adapterName()
	a := l.bdevs[name]
	if a == nil {
		if !mutate {
			return "", "the adapter " + name + " is not made"
		}
		if _, err := s.tgt.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{
			Name: name, Base: base.Name}); err != nil {
			return "", fmt.Sprintf("dnv_blk4k_create over %s: %v",
				base.Name, err)
		}
		s.listBdevs(ctx, l)
		if l.bdevErr != nil {
			return "", "bdev_get_bdevs: " + l.bdevErr.Error()
		}
		if a = l.bdevs[name]; a == nil {
			return "", name + " made, but not listed"
		}
	}
	if problems := adapterProblems(a, base); len(problems) > 0 {
		return "", strings.Join(problems, "; ")
	}
	return name, ""
}

// GetDnSize answers the disk's size in bytes and the machine's host name
// (DN26): an aio disk's from the OS, with no call to dnv_tgt; a pcie disk's
// from its controller's namespace if one is attached, else from a probe
// controller attached, read and detached. A disk whose block size breaks the
// block size rule is refused, so that no disk node is created on it. Its
// reply carries no code: a failure is the gRPC status, Unavailable while the
// agent is starting. The gateway turns the size into extents.
func (s *DnAgentServer) GetDnSize(
	ctx context.Context,
	req *pb.GetDnSizeRequest,
) (*pb.GetDnSizeReply, error) {
	if s.starting() {
		return nil, s.startingStatus()
	}
	octx := s.opCtx(ctx)
	var size uint64
	var err error
	if s.diskKind == DiskKindPcie {
		size, err = s.pcieSize(octx, s.idsOf(req.GetClusterId(),
			req.GetDnId()))
	} else {
		var facts diskFacts
		facts, err = s.readAioDisk(octx)
		if err == nil && facts.blockDev {
			if why := s.blockRefusal(facts.block); why != "" {
				err = errors.New(why)
			}
		}
		size = facts.bytes
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.GetDnSizeReply{Size: size,
		HostName: agent.HostName(octx, s.oc)}, nil
}

// pcieSize reads the size of the pcie disk's namespace 1 under the node read
// lock (DN22), so that no converge attaches the disk's controller meanwhile:
// from a controller of the drive's address already attached, the disk's own or
// another's, else from a probe controller attached for the read and detached
// at once. A probe whose detach fails stays for the sweep.
func (s *DnAgentServer) pcieSize(ctx context.Context, d dnIds) (uint64, error) {
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	ctrlrs, err := s.tgt.BdevNvmeGetControllers(ctx, "")
	if err != nil {
		return 0, err
	}
	for _, c := range ctrlrs {
		for _, path := range c.Ctrlrs {
			addr, _ := common.CanonPciAddr(path.Trid.Traddr)
			if strings.EqualFold(path.Trid.Trtype, "PCIe") &&
				addr == s.pcieAddr() {
				return s.nsBytes(ctx, c.Name)
			}
		}
	}
	probe := s.nf.ProbeCtrlrName(s.disk)
	if _, err := s.tgt.BdevNvmeAttachController(ctx,
		tgt.BdevNvmeAttachControllerParams{Name: probe, Trtype: "PCIe",
			Traddr: s.pcieAddr()}); err != nil {
		return 0, fmt.Errorf("bdev_nvme_attach_controller of PCIe %s: %w",
			s.pcieAddr(), err)
	}
	size, err := s.nsBytes(ctx, probe)
	if derr := s.tgt.BdevNvmeDetachController(ctx,
		tgt.BdevNvmeDetachControllerParams{Name: probe}); derr != nil &&
		!tgt.IsNotFound(derr) {
		slog.WarnContext(ctx, msgProbeDetachFailed,
			slog.String("controller", probe),
			slog.String("error", derr.Error()))
	}
	return size, err
}

// msgProbeDetachFailed is the record of a size probe controller whose
// detach failed; the sweep detaches it once its grace has passed.
const msgProbeDetachFailed = "dn size probe detach failed"

// nsBytes (DN26) reads the size of controller ctrlr's namespace 1, refusing a
// block size the block size rule refuses.
func (s *DnAgentServer) nsBytes(ctx context.Context, ctrlr string) (uint64, error) {
	name := common.NvmeNsBdevName(ctrlr, pcieDiskNsid)
	b, err := s.tgt.GetBdev(ctx, name)
	if err != nil {
		return 0, err
	}
	if b == nil {
		return 0, fmt.Errorf("controller %s has no namespace %d", ctrlr,
			pcieDiskNsid)
	}
	if why := s.blockRefusal(b.BlockSize); why != "" {
		return 0, errors.New(why)
	}
	return bdevBytes(b), nil
}
