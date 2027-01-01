package tgtfake

import (
	"encoding/json"
	"maps"
	"slices"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// ioOp is the kind of an abstract IO that resolves a bdev to its Medium.
type ioOp int

const (
	ioRead ioOp = iota
	ioWrite
	// ioZero is a Write Zeroes: a write to every bdev but an error bdev,
	// which hands it on unfailed to a base that has Write Zeroes of its
	// own (SPDK's error bdev injects into reads, writes, unmaps and
	// flushes only), and fails it as a write over a base whose zeros the
	// bdev layer writes (zeroesByWrites).
	ioZero
)

// IoStat are a bdev's IO counters, as bdev_get_iostat reports them: the
// byte and operation counts, the latencies in ticks (tickRate per second)
// with each kind's largest and smallest, the smallest 0 while no IO of the
// kind ran, and the failed IOs by SPDK's status name.
type IoStat struct {
	BytesRead            uint64
	NumReadOps           uint64
	BytesWritten         uint64
	NumWriteOps          uint64
	BytesUnmapped        uint64
	NumUnmapOps          uint64
	BytesCopied          uint64
	NumCopyOps           uint64
	ReadLatencyTicks     uint64
	MaxReadLatencyTicks  uint64
	MinReadLatencyTicks  uint64
	WriteLatencyTicks    uint64
	MaxWriteLatencyTicks uint64
	MinWriteLatencyTicks uint64
	UnmapLatencyTicks    uint64
	MaxUnmapLatencyTicks uint64
	MinUnmapLatencyTicks uint64
	CopyLatencyTicks     uint64
	MaxCopyLatencyTicks  uint64
	MinCopyLatencyTicks  uint64
	IoError              map[string]uint32
}

// add adds d's IO to the counters: the counts and the latencies summed, a
// maximum taking the larger value and a minimum the smaller one that is
// not 0, the failed IOs summed by status.
func (s *IoStat) add(d IoStat) {
	s.BytesRead += d.BytesRead
	s.NumReadOps += d.NumReadOps
	s.BytesWritten += d.BytesWritten
	s.NumWriteOps += d.NumWriteOps
	s.BytesUnmapped += d.BytesUnmapped
	s.NumUnmapOps += d.NumUnmapOps
	s.BytesCopied += d.BytesCopied
	s.NumCopyOps += d.NumCopyOps
	s.ReadLatencyTicks += d.ReadLatencyTicks
	s.WriteLatencyTicks += d.WriteLatencyTicks
	s.UnmapLatencyTicks += d.UnmapLatencyTicks
	s.CopyLatencyTicks += d.CopyLatencyTicks
	s.MaxReadLatencyTicks = max(s.MaxReadLatencyTicks, d.MaxReadLatencyTicks)
	s.MaxWriteLatencyTicks = max(s.MaxWriteLatencyTicks, d.MaxWriteLatencyTicks)
	s.MaxUnmapLatencyTicks = max(s.MaxUnmapLatencyTicks, d.MaxUnmapLatencyTicks)
	s.MaxCopyLatencyTicks = max(s.MaxCopyLatencyTicks, d.MaxCopyLatencyTicks)
	s.MinReadLatencyTicks = minRan(s.MinReadLatencyTicks, d.MinReadLatencyTicks)
	s.MinWriteLatencyTicks = minRan(s.MinWriteLatencyTicks, d.MinWriteLatencyTicks)
	s.MinUnmapLatencyTicks = minRan(s.MinUnmapLatencyTicks, d.MinUnmapLatencyTicks)
	s.MinCopyLatencyTicks = minRan(s.MinCopyLatencyTicks, d.MinCopyLatencyTicks)
	for status, n := range d.IoError {
		if n == 0 {
			continue
		}
		if s.IoError == nil {
			s.IoError = map[string]uint32{}
		}
		s.IoError[status] += n
	}
}

// minRan is the smaller of two minimum latencies, 0 standing for none ran.
func minRan(a, b uint64) uint64 {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	}
	return min(a, b)
}

// reset clears the counters as bdev_get_iostat's reset_mode does after the
// read (spdk_bdev_reset_io_stat): "error" the failed IOs; "maxmin" each
// maximum and minimum; "all" both and every count and latency sum.
func (s *IoStat) reset(mode string) {
	switch mode {
	case "all":
		*s = IoStat{}
	case "error":
		s.IoError = nil
	case "maxmin":
		s.MaxReadLatencyTicks, s.MinReadLatencyTicks = 0, 0
		s.MaxWriteLatencyTicks, s.MinWriteLatencyTicks = 0, 0
		s.MaxUnmapLatencyTicks, s.MinUnmapLatencyTicks = 0, 0
		s.MaxCopyLatencyTicks, s.MinCopyLatencyTicks = 0, 0
	}
}

// The claim types of SPDK's bdev layer, as bdev_get_bdevs names them.
const (
	claimExclWrite           = "exclusive_write"
	claimReadManyWriteOne    = "read_many_write_one"
	claimReadManyWriteNone   = "read_many_write_none"
	claimReadManyWriteShared = "read_many_write_shared"
)

// bdev is one bdev of an instance's registry. The module that registers it
// fills the first group of fields before registerBdev; the registry keeps
// the rest.
type bdev struct {
	name string
	// aliases are the module's own; registerBdev puts the UUID first.
	aliases     []string
	uuid        string // "": a random one at registration
	productName string
	// module is the registering module's name, which unregisterBdevByName
	// compares, as spdk_bdev_unregister_by_name does.
	module    string
	blockSize uint32
	numBlocks uint64
	// writeCache is spdk_bdev's write_cache, what spdk_bdev_has_write_cache
	// answers: the bdev reports a volatile write cache. The module sets it
	// as SPDK's does: an aio bdev 1 (bdev_aio.c), an NVMe namespace the
	// controller's VWC (bdev_nvme.c), the error, delay and passthru bdevs
	// and dnv_blk4k their base's, an lvol and dnv's mirror, concat, gate
	// and stripe 0. bdev_get_bdevs does not list it (rpc_dump_bdev_info
	// writes no such field), nor does the fake.
	writeCache bool
	// ioTypes is supported_io_types; nil: defaultIoTypes.
	ioTypes map[string]bool
	// zeroesByWrites says the bdev has no Write Zeroes of its own, so that
	// SPDK's bdev layer makes a Write Zeroes sent to it of writes of its
	// zero buffer (supported_io_types still lists write_zeroes, as
	// spdk_bdev_io_type_supported counts that): an aio bdev made without
	// fallocate (bdev_aio_io_type_supported), and an error bdev over such a
	// bdev, whose types are its base's own (bdev_part_io_type_supported).
	zeroesByWrites bool
	// info is driver_specific's content, an object keyed by the module
	// (nil: an empty object); it runs under the lock at each listing.
	info func() any
	// config is the bdev's entries of framework_get_config bdev (nil:
	// none), in the bdevs' registration order.
	config func() []configEntry
	// Where data written at offset 0 of the bdev lands (mediumOf): backing
	// when set, else medium, else the bdev named under, whose blocks it
	// maps one to one.
	backing func(f *Fake, op ioOp) (*Medium, error)
	medium  *Medium
	under   string
	// destruct runs once when the bdev is unregistered, after every opener
	// had its onRemove: the module closes what it holds open and forgets
	// the bdev.
	destruct func(f *Fake)

	claimType string
	claimMod  string
	claimName string
	// claimKey is the key of a read_many_write_shared claim, 0 for any
	// other claim or none.
	claimKey uint64
	descs    []*desc
	stat     IoStat
	removing bool
	// readFails are the reads of the bdev's data still to fail
	// (FailBdevReads).
	readFails int
}

// desc is an open descriptor of a bdev: an opener, possibly its claimer.
type desc struct {
	b       *bdev
	write   bool
	module  string
	claimed bool
	closed  bool
	// onRemove is the opener's hot-remove event: the bdev is being
	// unregistered. It should close the descriptor (and may unregister
	// the opener's own bdev, as a vbdev goes with its base); the registry
	// closes it anyway afterwards.
	onRemove func(f *Fake)
}

// defaultIoTypes are the IO types of a bdev that names none.
var defaultIoTypes = map[string]bool{
	"read": true, "write": true, "unmap": true, "flush": true, "reset": true,
	"nvme_admin": false, "nvme_io": false, "nvme_io_md": false, "write_zeroes": true,
	"zcopy": false, "get_zone_info": false, "zone_management": false, "zone_append": false,
	"compare": false, "compare_and_write": false, "abort": false, "seek_hole": false,
	"seek_data": false, "copy": false, "nvme_iov_md": false, "nvme_nssr": false,
}

// bdevList is the registered bdevs in registration order (being removed
// excluded).
func (f *Fake) bdevList() []*bdev {
	out := make([]*bdev, 0, len(f.st.bdevs))
	for _, b := range f.st.bdevs {
		if !b.removing {
			out = append(out, b)
		}
	}
	return out
}

// lookupBdev is the bdev named or aliased name, as spdk_bdev_get_by_name
// finds it: names compare exactly, so a UUID is found in lower case only,
// as the bdev's name or its UUID alias. It answers nil when there is none.
// It reads the index of every registered bdev's names (state.bdevNames),
// a bdev being removed among them: no two bdevs share a name or an alias.
func (f *Fake) lookupBdev(name string) *bdev {
	if name == "" {
		return nil
	}
	return f.st.bdevNames[name]
}

// nameTaken says whether a bdev holds name as its name or an alias.
func (f *Fake) nameTaken(name string) bool { return f.lookupBdev(name) != nil }

// registerBdev adds a bdev, as spdk_bdev_register does: an empty UUID gets
// a random one, the UUID in lower case becomes the first alias unless it is
// the name (an lvol's), and -EEXIST answers a name or alias taken.
func (f *Fake) registerBdev(b *bdev) error {
	if b.uuid == "" {
		b.uuid = newUUID()
	}
	if u, ok := canonUUID(b.uuid); ok {
		b.uuid = u
	}
	names := []string{b.name}
	aliases := b.aliases
	if b.uuid != b.name {
		aliases = append([]string{b.uuid}, b.aliases...)
	}
	seen := map[string]bool{}
	for _, n := range append(names, aliases...) {
		if seen[n] || f.nameTaken(n) {
			return errno(syscall.EEXIST)
		}
		seen[n] = true
	}
	b.aliases = aliases
	f.st.bdevs = append(f.st.bdevs, b)
	for n := range seen {
		f.st.bdevNames[n] = b
	}
	return nil
}

// addAlias gives b one more alias; -EEXIST when it is taken.
func (f *Fake) addAlias(b *bdev, alias string) error {
	if f.nameTaken(alias) {
		return errno(syscall.EEXIST)
	}
	b.aliases = append(b.aliases, alias)
	f.st.bdevNames[alias] = b
	return nil
}

// dropBdev takes b out of the registered bdevs, its name and aliases out
// of the index; a bdev not registered changes nothing.
func (f *Fake) dropBdev(b *bdev) {
	i := slices.Index(f.st.bdevs, b)
	if i < 0 {
		return
	}
	f.st.bdevs = append(f.st.bdevs[:i:i], f.st.bdevs[i+1:]...)
	for _, n := range append([]string{b.name}, b.aliases...) {
		if f.st.bdevNames[n] == b {
			delete(f.st.bdevNames, n)
		}
	}
}

// openBdev opens a descriptor of the bdev name for module: -ENODEV when there
// is none or it is being removed, -EPERM for a write open of a claimed bdev.
func (f *Fake) openBdev(name string, write bool, module string, onRemove func(f *Fake)) (*desc, error) {
	b := f.lookupBdev(name)
	if b == nil || b.removing {
		return nil, errno(syscall.ENODEV)
	}
	if write && b.claimType != "" {
		return nil, errno(syscall.EPERM)
	}
	d := &desc{b: b, write: write, module: module, onRemove: onRemove}
	b.descs = append(b.descs, d)
	return d, nil
}

// claim makes d's module the claimer of its bdev with claim typ, named
// name, as SPDK's claims do: -EPERM when another claim holds it (claims of
// read_many_write_none share it), when d claimed already, or, for
// read_many_write_one, while another descriptor is open for writing;
// -EINVAL for read_many_write_none on a write descriptor. A
// read_many_write_shared claim is claimShared's.
func (d *desc) claim(typ, name string) error {
	b := d.b
	if d.claimed {
		return errno(syscall.EPERM)
	}
	switch typ {
	case claimExclWrite, claimReadManyWriteOne:
		if b.claimType != "" {
			return errno(syscall.EPERM)
		}
	case claimReadManyWriteNone:
		if b.claimType != "" && b.claimType != typ {
			return errno(syscall.EPERM)
		}
		if d.write {
			return errno(syscall.EINVAL)
		}
	default:
		return errno(syscall.EINVAL)
	}
	if typ != claimExclWrite {
		for _, o := range b.descs {
			if o != d && o.write && !o.claimed {
				return errno(syscall.EPERM)
			}
		}
	}
	if typ == claimExclWrite {
		d.write = true
	}
	d.claimed = true
	b.claimType, b.claimMod, b.claimName = typ, d.module, name
	return nil
}

// claimShared makes d one of the claimers of its bdev's read_many_write_shared
// claim of key, named name, as spdk_bdev_module_claim_bdev_desc does, in its
// order: -EPERM when the bdev holds a claim of another type or d claimed
// already; -EINVAL for key 0; -EPERM, on an unclaimed bdev, while another
// descriptor is open for writing, and, on a claimed one, for another key.
// The claim makes d a writer: a later writer opens read-only and claims.
func (d *desc) claimShared(key uint64, name string) error {
	b := d.b
	switch {
	case b.claimType != "" && b.claimType != claimReadManyWriteShared, d.claimed:
		return errno(syscall.EPERM)
	case key == 0:
		return errno(syscall.EINVAL)
	case b.claimType == "":
		for _, o := range b.descs {
			if o != d && o.write {
				return errno(syscall.EPERM)
			}
		}
	case key != b.claimKey:
		return errno(syscall.EPERM)
	}
	d.claimed, d.write = true, true
	if b.claimType == "" {
		b.claimType, b.claimMod, b.claimName, b.claimKey = claimReadManyWriteShared, d.module, name, key
	}
	return nil
}

// close closes the descriptor, releasing its claim when it was the last
// claimer.
func (d *desc) close() {
	if d.closed {
		return
	}
	d.closed = true
	b := d.b
	for i, o := range b.descs {
		if o == d {
			b.descs = append(b.descs[:i:i], b.descs[i+1:]...)
			break
		}
	}
	if d.claimed {
		d.claimed = false
		for _, o := range b.descs {
			if o.claimed {
				return
			}
		}
		b.claimType, b.claimMod, b.claimName, b.claimKey = "", "", "", 0
	}
}

// unregisterBdev removes a bdev as spdk_bdev_unregister does: every opener
// gets its hot-remove event, every descriptor still open is closed, the
// module destructs it, and its names are free.
func (f *Fake) unregisterBdev(b *bdev) {
	if b.removing {
		return
	}
	b.removing = true
	for _, d := range append([]*desc(nil), b.descs...) {
		if !d.closed && d.onRemove != nil {
			d.onRemove(f)
		}
	}
	for _, d := range append([]*desc(nil), b.descs...) {
		d.close()
	}
	if b.destruct != nil {
		b.destruct(f)
	}
	f.dropBdev(b)
}

// unregisterBdevByName unregisters the bdev name of module, as
// spdk_bdev_unregister_by_name does: -ENODEV when there is none, it is
// being removed, or another module registered it.
func (f *Fake) unregisterBdevByName(name, module string) error {
	b := f.lookupBdev(name)
	if b == nil || b.removing || b.module != module {
		return errno(syscall.ENODEV)
	}
	f.unregisterBdev(b)
	return nil
}

// teardownBdevs unregisters every bdev at an orderly stop, as SPDK's bdev
// layer does at its fini: repeatedly the last registered bdev nobody claims,
// and, when every one left is claimed, the last one.
func (f *Fake) teardownBdevs() {
	for len(f.st.bdevs) > 0 {
		var pick *bdev
		for i := len(f.st.bdevs) - 1; i >= 0; i-- {
			if f.st.bdevs[i].claimType == "" {
				pick = f.st.bdevs[i]
				break
			}
		}
		if pick == nil {
			pick = f.st.bdevs[len(f.st.bdevs)-1]
		}
		f.unregisterBdev(pick)
		// A bdev a hook up the stack was removing already is left
		// registered by unregisterBdev.
		f.dropBdev(pick)
	}
}

// mediumOf resolves bdev name to the Medium its offset 0 lands on, for an
// abstract IO op: through each bdev's backing, medium or under. -ENODEV when
// there is no such bdev; -EIO when a bdev on the way fails the IO or has no
// storage (a base gone, an injected error, a pulled disk).
func (f *Fake) mediumOf(name string, op ioOp) (*Medium, error) {
	b := f.lookupBdev(name)
	if b == nil || b.removing {
		return nil, errno(syscall.ENODEV)
	}
	if op == ioRead && b.readFails > 0 {
		b.readFails--
		return nil, errno(syscall.EIO)
	}
	for range 64 {
		switch {
		case b.backing != nil:
			return b.backing(f, op)
		case b.medium != nil:
			return b.medium, nil
		case b.under == "":
			return nil, errno(syscall.EIO)
		}
		if b = f.lookupBdev(b.under); b == nil || b.removing {
			return nil, errno(syscall.EIO)
		}
	}
	return nil, errno(syscall.ELOOP)
}

// FailBdevReads makes the next n reads of bdev name's data fail with an IO
// error, as reads armed on an error bdev fail, on any bdev of the instance
// (a leg's NVMe bdev too): a superblock read of a mirror leg reads each slot
// with one read, so n 1 fails slot A alone.
func (f *Fake) FailBdevReads(name string, n int) error {
	return f.lever("FailBdevReads", true, func() error {
		b := f.lookupBdev(name)
		if b == nil || b.removing {
			return errnof(syscall.ENODEV, "no bdev named %s", name)
		}
		b.readFails = n
		return nil
	})
}

// countIO adds s to the counters of bdev name, if it exists.
func (f *Fake) countIO(name string, s IoStat) {
	if b := f.lookupBdev(name); b != nil {
		b.stat.add(s)
	}
}

// readStack is the bdevs of this instance a read of b's data passes, b
// first: each vbdev's base (under) and a member view's source, down to the
// bdev that holds the data or reads it elsewhere (a disk, a namespace, a
// mirror). SPDK's bdev layer counts the read on each of them.
func (f *Fake) readStack(b *bdev) []*bdev {
	var out []*bdev
	for range 64 {
		if b == nil || b.removing {
			break
		}
		out = append(out, b)
		next := b.under
		if v := f.stripes().byName[b.name]; next == "" && v != nil && v.b == b &&
			v.kind == stripeKindView && len(v.members) > 0 {
			next = v.members[0].bdev
		}
		if next == "" {
			break
		}
		b = f.lookupBdev(next)
	}
	return out
}

// readLatency is how long a read through stack takes: the sum of the
// average read latencies of the delay bdevs in it.
func (f *Fake) readLatency(stack []*bdev) time.Duration {
	var us uint64
	for _, b := range stack {
		if dl := f.delayBdevs().assoc[b.name]; b.module == modDelay && dl != nil && dl.b == b {
			us += dl.latency["avg_read"]
		}
	}
	return time.Duration(us) * time.Microsecond
}

// countReads counts n completed reads of size bytes each on every bdev of
// stack.
func countReads(stack []*bdev, n, size uint64) {
	for _, b := range stack {
		b.stat.add(IoStat{NumReadOps: n, BytesRead: n * size})
	}
}

// rateLimits is a bdev's assigned_rate_limits, none set.
type rateLimits struct {
	RwIosPerSec    uint64 `json:"rw_ios_per_sec"`
	RwMbytesPerSec uint64 `json:"rw_mbytes_per_sec"`
	RMbytesPerSec  uint64 `json:"r_mbytes_per_sec"`
	WMbytesPerSec  uint64 `json:"w_mbytes_per_sec"`
}

// bdevInfo is one entry of bdev_get_bdevs, as rpc_dump_bdev_info writes it.
type bdevInfo struct {
	Name               string          `json:"name"`
	Aliases            []string        `json:"aliases"`
	ProductName        string          `json:"product_name"`
	BlockSize          uint32          `json:"block_size"`
	NumBlocks          uint64          `json:"num_blocks"`
	UUID               string          `json:"uuid"`
	AssignedRateLimits rateLimits      `json:"assigned_rate_limits"`
	Claimed            bool            `json:"claimed"`
	ClaimType          string          `json:"claim_type,omitempty"`
	Zoned              bool            `json:"zoned"`
	SupportedIoTypes   map[string]bool `json:"supported_io_types"`
	DriverSpecific     any             `json:"driver_specific"`
}

func (b *bdev) dump() bdevInfo {
	al := append([]string{}, b.aliases...)
	io := b.ioTypes
	if io == nil {
		io = defaultIoTypes
	}
	var ds any = map[string]any{}
	if b.info != nil {
		ds = b.info()
	}
	return bdevInfo{Name: b.name, Aliases: al, ProductName: b.productName,
		BlockSize: b.blockSize, NumBlocks: b.numBlocks, UUID: b.uuid,
		Claimed: b.claimType != "", ClaimType: b.claimType, SupportedIoTypes: io,
		DriverSpecific: ds}
}

// iostatInfo is one bdev's entry of bdev_get_iostat.
type iostatInfo struct {
	Name                 string `json:"name"`
	BytesRead            uint64 `json:"bytes_read"`
	NumReadOps           uint64 `json:"num_read_ops"`
	BytesWritten         uint64 `json:"bytes_written"`
	NumWriteOps          uint64 `json:"num_write_ops"`
	BytesUnmapped        uint64 `json:"bytes_unmapped"`
	NumUnmapOps          uint64 `json:"num_unmap_ops"`
	BytesCopied          uint64 `json:"bytes_copied"`
	NumCopyOps           uint64 `json:"num_copy_ops"`
	ReadLatencyTicks     uint64 `json:"read_latency_ticks"`
	MaxReadLatencyTicks  uint64 `json:"max_read_latency_ticks"`
	MinReadLatencyTicks  uint64 `json:"min_read_latency_ticks"`
	WriteLatencyTicks    uint64 `json:"write_latency_ticks"`
	MaxWriteLatencyTicks uint64 `json:"max_write_latency_ticks"`
	MinWriteLatencyTicks uint64 `json:"min_write_latency_ticks"`
	UnmapLatencyTicks    uint64 `json:"unmap_latency_ticks"`
	MaxUnmapLatencyTicks uint64 `json:"max_unmap_latency_ticks"`
	MinUnmapLatencyTicks uint64 `json:"min_unmap_latency_ticks"`
	CopyLatencyTicks     uint64 `json:"copy_latency_ticks"`
	MaxCopyLatencyTicks  uint64 `json:"max_copy_latency_ticks"`
	MinCopyLatencyTicks  uint64 `json:"min_copy_latency_ticks"`
	// IoError is written as an empty object when no IO failed, as SPDK
	// writes the device's counters.
	IoError map[string]uint32 `json:"io_error"`
}

// tickRate is the fake's tick rate: ticks are nanoseconds since New.
const tickRate = uint64(time.Second / time.Nanosecond)

func init() {
	register(tgt.MethodBdevGetBdevs, bdevGetBdevs)
	register(tgt.MethodBdevGetIostat, bdevGetIostat)
	register(tgt.MethodBdevAioCreate, bdevAioCreate)
	register(tgt.MethodBdevAioDelete, bdevAioDelete)
	register(tgt.MethodDnvBlk4kCreate, dnvBlk4kCreate)
	register(tgt.MethodDnvBlk4kDelete, dnvBlk4kDelete)
	register(tgt.MethodDnvBlk4kGet, dnvBlk4kGet)
	register(tgt.MethodBdevErrorCreate, bdevErrorCreate, testBuild)
	register(tgt.MethodBdevErrorDelete, bdevErrorDelete, testBuild)
	register(tgt.MethodBdevErrorInjectError, bdevErrorInjectError, testBuild)
	register(tgt.MethodBdevDelayCreate, bdevDelayCreate, testBuild)
	register(tgt.MethodBdevDelayDelete, bdevDelayDelete, testBuild)
	register(tgt.MethodBdevDelayUpdateLatency, bdevDelayUpdateLatency, testBuild)
	register(tgt.MethodBdevPassthruCreate, bdevPassthruCreate, testBuild)
	register(tgt.MethodBdevPassthruDelete, bdevPassthruDelete, testBuild)

	registerModule(modBlk4k, func(*Fake) any { return &blk4kModule{byName: map[string]*blk4k{}} })
	registerModule(modError, func(*Fake) any {
		return &errorModule{configs: map[string]string{}, disks: map[string]*errorDisk{}}
	})
	registerModule(modDelay, func(*Fake) any {
		return &delayModule{assoc: map[string]*delayBdev{}}
	})
	registerModule(modPassthru, func(*Fake) any {
		return &passthruModule{names: map[string]*passthruBdev{}}
	})
	registerModule(modProbe, func(*Fake) any {
		return &probeModule{reads: map[*bdev]probeRead{}}
	})
}

// bdevGetBdevs lists every bdev, or the one named (by name or alias, the
// UUID one included): -ENODEV "No such device" when it is absent and, with
// a timeout in ms, has not appeared within it.
func bdevGetBdevs(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name    *string `json:"name"`
		Timeout uint64  `json:"timeout"`
	}
	if hasParams(params) && !decodeParams(params, &p) {
		return nil, errDecodeFailed
	}
	if p.Name == nil {
		out := []bdevInfo{}
		for _, b := range f.bdevList() {
			out = append(out, b.dump())
		}
		return out, nil
	}
	name := *p.Name
	find := func(f *Fake) *bdev {
		if b := f.lookupBdev(name); b != nil && !b.removing {
			return b
		}
		return nil
	}
	if b := find(f); b != nil {
		return []bdevInfo{b.dump()}, nil
	}
	if p.Timeout == 0 {
		return nil, errno(syscall.ENODEV)
	}
	return &await{
		cond:    func(f *Fake) bool { return find(f) != nil },
		timeout: time.Duration(p.Timeout) * time.Millisecond,
		done: func(f *Fake, met bool) (any, error) {
			if b := find(f); b != nil {
				return []bdevInfo{b.dump()}, nil
			}
			return nil, errno(syscall.ENODEV)
		},
	}, nil
}

// bdevGetIostat answers the IO counters of the bdevs named, or of every
// bdev: -ENODEV when a name is absent.
func bdevGetIostat(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Names      []string `json:"names"`
		PerChannel bool     `json:"per_channel"`
		ResetMode  string   `json:"reset_mode"`
	}
	if !decodeOptParams(params, &p) {
		return nil, errDecodeFailed
	}
	switch p.ResetMode {
	case "", "all", "maxmin", "error", "none":
	default:
		return nil, errDecodeFailed
	}
	if p.PerChannel && len(p.Names) != 1 {
		return nil, errno(syscall.EINVAL)
	}
	var bs []*bdev
	if p.Names == nil {
		bs = f.bdevList()
	} else {
		for _, n := range p.Names {
			b := f.lookupBdev(n)
			if b == nil || b.removing {
				return nil, errno(syscall.ENODEV)
			}
			bs = append(bs, b)
		}
	}
	out := []iostatInfo{}
	for _, b := range bs {
		s := b.stat
		errs := map[string]uint32{}
		maps.Copy(errs, s.IoError)
		out = append(out, iostatInfo{Name: b.name, BytesRead: s.BytesRead, NumReadOps: s.NumReadOps,
			BytesWritten: s.BytesWritten, NumWriteOps: s.NumWriteOps,
			BytesUnmapped: s.BytesUnmapped, NumUnmapOps: s.NumUnmapOps,
			BytesCopied: s.BytesCopied, NumCopyOps: s.NumCopyOps,
			ReadLatencyTicks: s.ReadLatencyTicks, MaxReadLatencyTicks: s.MaxReadLatencyTicks,
			MinReadLatencyTicks: s.MinReadLatencyTicks, WriteLatencyTicks: s.WriteLatencyTicks,
			MaxWriteLatencyTicks: s.MaxWriteLatencyTicks, MinWriteLatencyTicks: s.MinWriteLatencyTicks,
			UnmapLatencyTicks: s.UnmapLatencyTicks, MaxUnmapLatencyTicks: s.MaxUnmapLatencyTicks,
			MinUnmapLatencyTicks: s.MinUnmapLatencyTicks, CopyLatencyTicks: s.CopyLatencyTicks,
			MaxCopyLatencyTicks: s.MaxCopyLatencyTicks, MinCopyLatencyTicks: s.MinCopyLatencyTicks,
			IoError: errs})
		b.stat.reset(p.ResetMode)
	}
	return map[string]any{
		"tick_rate": tickRate,
		"ticks":     uint64(time.Since(f.epoch)),
		"bdevs":     out,
	}, nil
}

// isPow2 says whether v is a power of two.
func isPow2(v uint32) bool { return v != 0 && v&(v-1) == 0 }

// bdevAioCreate makes an aio bdev over a file of the media; it answers the
// bdev's name.
func bdevAioCreate(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name      string `json:"name"`
		Filename  string `json:"filename"`
		BlockSize uint32 `json:"block_size"`
		Readonly  bool   `json:"readonly"`
		Fallocate bool   `json:"fallocate"`
		UUID      string `json:"uuid"`
		Nowait    bool   `json:"nowait"`
	}
	if !decodeParams(params, &p, "name", "filename") {
		return nil, errDecodeFailed
	}
	if p.UUID != "" {
		u, ok := canonUUID(p.UUID)
		if !ok {
			return nil, errDecodeFailed
		}
		p.UUID = u
	}
	disk := f.media.File(p.Filename)
	if disk == nil {
		return nil, errno(syscall.ENOENT)
	}
	bs, override := p.BlockSize, p.BlockSize != 0
	if !override {
		bs = disk.BlockSize
	} else if bs < disk.BlockSize {
		return nil, errno(syscall.EINVAL)
	}
	if bs < 512 || !isPow2(bs) || disk.Size%uint64(bs) != 0 {
		return nil, errno(syscall.EINVAL)
	}
	path, readonly := p.Filename, p.Readonly
	b := &bdev{name: p.Name, uuid: p.UUID, productName: "AIO disk", module: modAio,
		blockSize: bs, numBlocks: disk.Size / uint64(bs), writeCache: true,
		zeroesByWrites: !p.Fallocate}
	b.backing = func(f *Fake, op ioOp) (*Medium, error) {
		if f.media.File(path) != disk || readonly && op != ioRead || op == ioRead && disk.readsFail() {
			return nil, errno(syscall.EIO)
		}
		return disk.medium, nil
	}
	b.info = func() any {
		return map[string]any{"aio": map[string]any{"filename": path,
			"block_size_override": override, "readonly": readonly,
			"fallocate": p.Fallocate, "nowait": p.Nowait}}
	}
	b.config = func() []configEntry {
		m := map[string]any{"name": b.name, "filename": path, "readonly": readonly,
			"fallocate": p.Fallocate, "nowait": p.Nowait}
		if override {
			m["block_size"] = bs
		}
		if p.UUID != "" {
			m["uuid"] = b.uuid
		}
		return []configEntry{{Method: tgt.MethodBdevAioCreate, Params: m}}
	}
	if err := f.registerBdev(b); err != nil {
		return nil, err
	}
	return p.Name, nil
}

// bdevAioDelete deletes an aio bdev: -ENODEV when there is none.
func bdevAioDelete(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name string `json:"name"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errDecodeFailed
	}
	if err := f.unregisterBdevByName(p.Name, modAio); err != nil {
		return nil, err
	}
	return true, nil
}

// The modules of this file, by the names their bdevs carry.
const (
	modAio      = "aio"
	modBlk4k    = "dnv_blk4k"
	modError    = "error"
	modDelay    = "delay"
	modPassthru = "passthru"
)

// The dnv_blk4k module: an adapter of 4096-byte blocks over a base of
// 512-byte blocks (dataplane/blk4k/module/dnv_blk4k_rpc.c).
const (
	blk4kBaseBlockSize = 512
	blk4kBlockSize     = 4096
	blk4kFactor        = blk4kBlockSize / blk4kBaseBlockSize
	blk4kNamespaceUUID = "6a0c3e8b-1f5d-4b7a-9e24-d3c1b05f7a92"
)

type blk4kModule struct {
	byName map[string]*blk4k
	order  []*blk4k
}

// blk4k is one adapter.
type blk4k struct {
	name          string
	base          string
	b             *bdev
	d             *desc
	baseBlockSize uint32
	baseNumBlocks uint64
	baseRemoved   bool
	deleting      bool
}

func (f *Fake) blk4ks() *blk4kModule { return moduleState[*blk4kModule](f, modBlk4k) }

// blk4kStatus is an adapter's status object.
type blk4kStatus struct {
	Name          string `json:"name"`
	UUID          string `json:"uuid"`
	State         string `json:"state"`
	Base          string `json:"base"`
	BaseRemoved   bool   `json:"base_removed"`
	BaseBlockSize uint32 `json:"base_block_size"`
	BaseNumBlocks uint64 `json:"base_num_blocks"`
	Factor        uint32 `json:"factor"`
	BlockSize     uint32 `json:"block_size"`
	NumBlocks     uint64 `json:"num_blocks"`
	UnusedBytes   uint64 `json:"unused_bytes"`
	Errors        uint64 `json:"errors"`
	Refused       uint64 `json:"refused"`
}

func (a *blk4k) status() blk4kStatus {
	st := "online"
	if a.deleting {
		st = "deleting"
	}
	baseBytes := a.baseNumBlocks * uint64(a.baseBlockSize)
	bytes := a.b.numBlocks * uint64(a.b.blockSize)
	return blk4kStatus{Name: a.name, UUID: a.b.uuid, State: st, Base: a.base,
		BaseRemoved: a.baseRemoved, BaseBlockSize: a.baseBlockSize,
		BaseNumBlocks: a.baseNumBlocks, Factor: blk4kFactor, BlockSize: a.b.blockSize,
		NumBlocks: a.b.numBlocks, UnusedBytes: baseBytes - bytes}
}

func dnvBlk4kCreate(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name string  `json:"name"`
		Base string  `json:"base"`
		UUID *string `json:"uuid"`
	}
	if !decodeParams(params, &p, "name", "base") {
		return nil, errCode(codeInvalidParams, "expected name and base (strings) and an optional uuid")
	}
	uuid := ""
	if p.UUID != nil {
		u, ok := canonUUID(*p.UUID)
		if !ok {
			return nil, errCode(codeInvalidParams, "uuid is not a UUID")
		}
		uuid = u
	}
	m := f.blk4ks()
	switch {
	case p.Name == "":
		return nil, errnof(syscall.EINVAL, "an adapter needs a name")
	case p.Base == "":
		return nil, errnof(syscall.EINVAL, "an adapter needs a base bdev")
	case m.byName[p.Name] != nil || f.nameTaken(p.Name):
		return nil, errnof(syscall.EEXIST, "a bdev named %s exists", p.Name)
	case f.lookupBdev(p.Base) == nil:
		return nil, errnof(syscall.ENODEV, "no bdev named %s", p.Base)
	}
	a := &blk4k{name: p.Name, base: p.Base}
	d, err := f.openBdev(p.Base, true, modBlk4k, func(f *Fake) { a.baseGone(f) })
	if err != nil {
		e := err.(*rpcErr)
		return nil, errnof(syscall.Errno(-e.code), "cannot open %s for writing: %s", p.Base, e.msg)
	}
	if err := d.claim(claimReadManyWriteOne, "dnv_blk4k "+p.Name); err != nil {
		d.close()
		e := err.(*rpcErr)
		return nil, errnof(syscall.Errno(-e.code), "cannot claim %s: %s", p.Base, e.msg)
	}
	base := d.b
	switch {
	case base.blockSize != blk4kBaseBlockSize:
		d.close()
		return nil, errnof(syscall.EINVAL, "%s has %d-byte blocks; dnv_blk4k takes a base of %d-byte blocks",
			p.Base, base.blockSize, blk4kBaseBlockSize)
	case base.numBlocks < blk4kFactor:
		d.close()
		return nil, errnof(syscall.EINVAL, "%s has %d blocks of %d bytes, less than one block of %d bytes",
			p.Base, base.numBlocks, base.blockSize, blk4kBlockSize)
	}
	if uuid == "" {
		bu, _ := uuidBytes(base.uuid)
		uuid = uuidSHA1(blk4kNamespaceUUID, bu[:])
	}
	a.d, a.baseBlockSize, a.baseNumBlocks = d, base.blockSize, base.numBlocks
	a.b = &bdev{name: p.Name, uuid: uuid, productName: "dnv_blk4k", module: modBlk4k,
		blockSize: blk4kBlockSize, numBlocks: base.numBlocks / blk4kFactor, under: base.name,
		writeCache: base.writeCache}
	a.b.info = func() any { return map[string]any{"dnv_blk4k": a.status()} }
	a.b.destruct = func(f *Fake) {
		a.deleting = true
		a.d.close()
		m := f.blk4ks()
		delete(m.byName, a.name)
		for i, o := range m.order {
			if o == a {
				m.order = append(m.order[:i:i], m.order[i+1:]...)
				break
			}
		}
	}
	if err := f.registerBdev(a.b); err != nil {
		d.close()
		return nil, errnof(syscall.EEXIST, "cannot register bdev %s: %s", p.Name, strerror(syscall.EEXIST))
	}
	m.byName[a.name] = a
	m.order = append(m.order, a)
	return a.status(), nil
}

// baseGone is the adapter's hot-remove event of its base: it goes with it.
func (a *blk4k) baseGone(f *Fake) {
	if a.baseRemoved {
		return
	}
	a.baseRemoved = true
	if !a.deleting {
		a.deleting = true
		f.unregisterBdev(a.b)
	}
}

func dnvBlk4kDelete(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name string `json:"name"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errCode(codeInvalidParams, "expected name (string)")
	}
	a := f.blk4ks().byName[p.Name]
	if a == nil {
		return nil, errnof(syscall.ENODEV, "no adapter named %s", p.Name)
	}
	if a.b.claimType != "" {
		return nil, errnof(syscall.EBUSY, "adapter %s is claimed (an lvol store or another "+
			"module is on it); unload that first", a.name)
	}
	a.deleting = true
	f.unregisterBdev(a.b)
	return true, nil
}

func dnvBlk4kGet(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name *string `json:"name"`
	}
	if !decodeOptParams(params, &p) {
		return nil, errCode(codeInvalidParams, "expected an optional name (string)")
	}
	m := f.blk4ks()
	out := []blk4kStatus{}
	if p.Name != nil {
		a := m.byName[*p.Name]
		if a == nil {
			return nil, errnof(syscall.ENODEV, "no adapter named %s", *p.Name)
		}
		return append(out, a.status()), nil
	}
	for _, a := range m.order {
		out = append(out, a.status())
	}
	return out, nil
}

// The error bdev of the test build: EE_<base> over a base it claims, which
// fails the IO bdev_error_inject_error arms.
type errorModule struct {
	// configs are the bases asked for, with the UUID asked, made or
	// pending.
	configs map[string]string
	disks   map[string]*errorDisk
}

type errorDisk struct {
	base   string
	b      *bdev
	d      *desc
	inject map[string]*errorInject
}

// errorInject is an armed error of one IO type.
type errorInject struct {
	errorType string
	num       uint32
}

func (f *Fake) errorBdevs() *errorModule { return moduleState[*errorModule](f, modError) }

// errorIoTypes are the IO types bdev_error_inject_error arms one by one.
var errorIoTypes = []string{"read", "write", "unmap", "flush"}

func bdevErrorCreate(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		BaseName string `json:"base_name"`
		UUID     string `json:"uuid"`
	}
	if !decodeParams(params, &p, "base_name") {
		return nil, errDecodeFailedParams
	}
	if p.UUID != "" {
		u, ok := canonUUID(p.UUID)
		if !ok {
			return nil, errDecodeFailedParams
		}
		p.UUID = u
	}
	m := f.errorBdevs()
	if _, ok := m.configs[p.BaseName]; ok {
		return nil, errno(syscall.EEXIST)
	}
	m.configs[p.BaseName] = p.UUID
	if f.lookupBdev(p.BaseName) == nil {
		return true, nil
	}
	if err := f.makeErrorDisk(p.BaseName, p.UUID); err != nil {
		delete(m.configs, p.BaseName)
		return nil, err
	}
	return true, nil
}

// makeErrorDisk builds EE_<base>: a part over base, which it claims. A
// failure is answered -1, as spdk_bdev_part_construct's is.
func (f *Fake) makeErrorDisk(base, uuid string) error {
	failed := errCode(-int(syscall.EPERM), strerror(syscall.EPERM))
	e := &errorDisk{base: base, inject: map[string]*errorInject{}}
	d, err := f.openBdev(base, false, modError, func(f *Fake) {
		if e.b != nil {
			f.unregisterBdev(e.b)
		}
	})
	if err != nil {
		return err
	}
	if err := d.claim(claimExclWrite, "error"); err != nil {
		d.close()
		return failed
	}
	baseB := d.b
	e.d = d
	e.b = &bdev{name: tgt.ErrorBdevPrefix + base, uuid: uuid, productName: "Error Injection Disk",
		module: modError, blockSize: baseB.blockSize, numBlocks: baseB.numBlocks, writeCache: baseB.writeCache,
		zeroesByWrites: baseB.zeroesByWrites}
	e.b.info = func() any {
		return map[string]any{"error_disk": map[string]any{"base_bdev": baseB.name}}
	}
	e.b.backing = func(f *Fake, op ioOp) (*Medium, error) {
		t := "read"
		switch {
		case op == ioZero && !e.b.zeroesByWrites:
			// A Write Zeroes goes on to a base that has it, never failed
			// (vbdev_error_get_error_type).
			return f.mediumOf(baseB.name, op)
		case op == ioZero:
			// The bdev layer writes the zeros through the error bdev.
			t, op = "write", ioWrite
		case op == ioWrite:
			t = "write"
		}
		if in := e.inject[t]; in != nil && in.num > 0 && in.errorType != "nomem" {
			in.num--
			return nil, errno(syscall.EIO)
		}
		return f.mediumOf(baseB.name, op)
	}
	e.b.destruct = func(f *Fake) {
		e.d.close()
		m := f.errorBdevs()
		delete(m.configs, base)
		delete(m.disks, e.b.name)
	}
	if err := f.registerBdev(e.b); err != nil {
		d.close()
		return failed
	}
	f.errorBdevs().disks[e.b.name] = e
	return nil
}

func bdevErrorDelete(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name string `json:"name"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errDecodeFailedParams
	}
	if err := f.unregisterBdevByName(p.Name, modError); err != nil {
		return nil, err
	}
	return true, nil
}

func bdevErrorInjectError(f *Fake, params json.RawMessage) (any, error) {
	p := struct {
		Name          string `json:"name"`
		IoType        string `json:"io_type"`
		ErrorType     string `json:"error_type"`
		NvmeSct       uint32 `json:"nvme_sct"`
		NvmeSc        uint32 `json:"nvme_sc"`
		Num           uint32 `json:"num"`
		QueueDepth    uint64 `json:"queue_depth"`
		CorruptOffset uint64 `json:"corrupt_offset"`
		CorruptValue  uint8  `json:"corrupt_value"`
	}{Num: 1}
	if !decodeParams(params, &p, "name", "io_type", "error_type") {
		return nil, errDecodeFailedParams
	}
	switch p.IoType {
	case "clear", "read", "write", "unmap", "flush", "all":
	default:
		return nil, errDecodeFailedParams
	}
	switch p.ErrorType {
	case "failure", "pending", "corrupt_data", "nomem", "nvme_failure":
	default:
		return nil, errDecodeFailedParams
	}
	nvme := p.ErrorType == "nvme_failure"
	if nvme && p.NvmeSct == 0 && p.NvmeSc == 0 || !nvme && (p.NvmeSct != 0 || p.NvmeSc != 0) {
		return nil, errnof(syscall.EINVAL,
			"nvme_sct or nvme_sc should be specified for NVMe error injection")
	}
	if p.ErrorType == "corrupt_data" && p.CorruptValue == 0 {
		return nil, errno(syscall.EINVAL)
	}
	b := f.lookupBdev(p.Name)
	if b == nil || b.removing {
		return nil, errno(syscall.ENODEV)
	}
	e := f.errorBdevs().disks[b.name]
	if e == nil {
		return nil, errno(syscall.ENODEV)
	}
	switch p.IoType {
	case "all":
		for _, t := range errorIoTypes {
			e.inject[t] = &errorInject{errorType: p.ErrorType, num: p.Num}
		}
	case "clear":
		for _, in := range e.inject {
			in.num = 0
		}
	default:
		e.inject[p.IoType] = &errorInject{errorType: p.ErrorType, num: p.Num}
	}
	return true, nil
}

// The delay bdev of the test build: a named bdev over a base it claims, with
// four latencies.
type delayModule struct {
	// assoc are the delay bdevs asked for by name, made or pending; an
	// association stays when its bdev fails to come up, as in SPDK.
	assoc map[string]*delayBdev
}

type delayBdev struct {
	name    string
	base    string
	uuid    string
	latency map[string]uint64
	b       *bdev
	d       *desc
}

func (f *Fake) delayBdevs() *delayModule { return moduleState[*delayModule](f, modDelay) }

// delayLatencies are the latency types, in the order the status writes
// them.
var delayLatencies = []string{"avg_read", "p99_read", "avg_write", "p99_write"}

func bdevDelayCreate(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name            string `json:"name"`
		BaseBdevName    string `json:"base_bdev_name"`
		AvgReadLatency  uint64 `json:"avg_read_latency"`
		P99ReadLatency  uint64 `json:"p99_read_latency"`
		AvgWriteLatency uint64 `json:"avg_write_latency"`
		P99WriteLatency uint64 `json:"p99_write_latency"`
		UUID            string `json:"uuid"`
	}
	if !decodeParams(params, &p, "name", "base_bdev_name", "avg_read_latency",
		"p99_read_latency", "avg_write_latency", "p99_write_latency") {
		return nil, errDecodeFailed
	}
	if p.UUID != "" {
		u, ok := canonUUID(p.UUID)
		if !ok {
			return nil, errDecodeFailed
		}
		p.UUID = u
	}
	if p.P99ReadLatency < p.AvgReadLatency || p.P99WriteLatency < p.AvgWriteLatency {
		return nil, errno(syscall.EINVAL)
	}
	m := f.delayBdevs()
	if m.assoc[p.Name] != nil {
		return nil, errno(syscall.EEXIST)
	}
	dl := &delayBdev{name: p.Name, base: p.BaseBdevName, uuid: p.UUID, latency: map[string]uint64{
		"avg_read": p.AvgReadLatency, "p99_read": p.P99ReadLatency,
		"avg_write": p.AvgWriteLatency, "p99_write": p.P99WriteLatency}}
	m.assoc[p.Name] = dl
	if f.lookupBdev(p.BaseBdevName) == nil {
		return p.Name, nil
	}
	if err := f.makeVbdev(dl.name, dl.base, dl.uuid, modDelay, "delay", &dl.b, &dl.d); err != nil {
		return nil, err
	}
	dl.b.info = func() any {
		m := map[string]any{"name": dl.name, "base_bdev_name": dl.base}
		m["uuid"] = dl.b.uuid
		for _, t := range delayLatencies {
			m[t+"_latency"] = dl.latency[t]
		}
		return map[string]any{"delay": m}
	}
	return p.Name, nil
}

// makeVbdev builds a vbdev of module over base, as the delay and passthru
// modules do: it opens the base for writing and claims it, and goes with it.
func (f *Fake) makeVbdev(name, base, uuid, module, product string, bp **bdev, dp **desc) error {
	var vb *bdev
	d, err := f.openBdev(base, true, module, func(f *Fake) {
		if vb != nil {
			f.unregisterBdev(vb)
		}
	})
	if err != nil {
		return err
	}
	if err := d.claim(claimExclWrite, module); err != nil {
		d.close()
		return err
	}
	baseB := d.b
	vb = &bdev{name: name, uuid: uuid, productName: product, module: module,
		blockSize: baseB.blockSize, numBlocks: baseB.numBlocks, under: baseB.name, writeCache: baseB.writeCache}
	vb.destruct = func(*Fake) { d.close() }
	if err := f.registerBdev(vb); err != nil {
		d.close()
		return err
	}
	*bp, *dp = vb, d
	return nil
}

func bdevDelayDelete(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name string `json:"name"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errDecodeFailed
	}
	if err := f.unregisterBdevByName(p.Name, modDelay); err != nil {
		return nil, err
	}
	delete(f.delayBdevs().assoc, p.Name)
	return true, nil
}

func bdevDelayUpdateLatency(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		DelayBdevName string `json:"delay_bdev_name"`
		LatencyType   string `json:"latency_type"`
		LatencyUs     uint64 `json:"latency_us"`
	}
	if !decodeParams(params, &p, "delay_bdev_name", "latency_type", "latency_us") {
		return nil, errDecodeFailed
	}
	known := false
	for _, t := range delayLatencies {
		known = known || t == p.LatencyType
	}
	if !known {
		return nil, errDecodeFailed
	}
	dl := f.delayBdevs().assoc[p.DelayBdevName]
	if dl == nil || dl.b == nil || dl.b.removing {
		return nil, errCode(codeInvalidParams, "The requested bdev does not exist.")
	}
	dl.latency[p.LatencyType] = p.LatencyUs
	return true, nil
}

// The passthru bdev of the test build: a named bdev over a base it claims,
// which a fault case uses to hold a claim on a bdev.
type passthruModule struct {
	names map[string]*passthruBdev
}

type passthruBdev struct {
	name string
	base string
	b    *bdev
	d    *desc
}

func (f *Fake) passthruBdevs() *passthruModule {
	return moduleState[*passthruModule](f, modPassthru)
}

func bdevPassthruCreate(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name         string `json:"name"`
		BaseBdevName string `json:"base_bdev_name"`
		UUID         string `json:"uuid"`
	}
	if !decodeParams(params, &p, "name", "base_bdev_name") {
		return nil, errDecodeFailed
	}
	if p.UUID != "" {
		u, ok := canonUUID(p.UUID)
		if !ok {
			return nil, errDecodeFailed
		}
		p.UUID = u
	}
	m := f.passthruBdevs()
	if m.names[p.Name] != nil {
		return nil, errno(syscall.EEXIST)
	}
	pt := &passthruBdev{name: p.Name, base: p.BaseBdevName}
	m.names[p.Name] = pt
	if f.lookupBdev(p.BaseBdevName) == nil {
		return p.Name, nil
	}
	if err := f.makeVbdev(pt.name, pt.base, p.UUID, modPassthru, "passthru", &pt.b, &pt.d); err != nil {
		return nil, err
	}
	pt.b.info = func() any {
		return map[string]any{"passthru": map[string]any{"name": pt.name, "base_bdev_name": pt.base}}
	}
	return p.Name, nil
}

func bdevPassthruDelete(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name string `json:"name"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errDecodeFailed
	}
	if err := f.unregisterBdevByName(p.Name, modPassthru); err != nil {
		return nil, err
	}
	delete(f.passthruBdevs().names, p.Name)
	return true, nil
}

// The probe of a bdev, dnv_tgt's own read of one block
// (dataplane/app/dnv_tgt/dnv_tgt_probe.c), served by both builds.
const (
	// modProbe is the name of the probe's state of an instance.
	modProbe = "dnv_tgt_probe"
	// The probe's timeout_ms: its default and its range.
	probeDefaultMs = 2000
	probeMaxMs     = 60000
)

// probeModule is the probe's state of an instance: the read of each bdev
// that a probe began and that has not ended, at most one per bdev, as the
// handler keeps one read in flight for each bdev. The instance's end drops
// it, with the waits of its calls.
type probeModule struct {
	reads map[*bdev]probeRead
}

// probeRead is a probe's read of a bdev: when it began and when it ends.
type probeRead struct {
	start, end time.Time
}

func (f *Fake) probes() *probeModule { return moduleState[*probeModule](f, modProbe) }

// probeResult is dnv_tgt_probe_bdev's answer: the read ended in success,
// and spdk_bdev_has_write_cache of the bdev.
type probeResult struct {
	Ok         bool `json:"ok"`
	WriteCache bool `json:"write_cache"`
}

// dnvTgtProbeBdev reads one block of a bdev (by name or alias) and answers
// probeResult, or the errors of the C handler: -32602 for params that do
// not decode; -EINVAL for a timeout_ms outside 1 to 60000 or a block beyond
// the end; -ENODEV for no such bdev; -EIO when the read fails (mediumOf: a
// gone file or drive, FailReads, an error bdev's injected read failure,
// FailBdevReads); -ETIMEDOUT when it does not end within timeout_ms. A read
// takes the sum of the average read latencies of the delay bdevs it passes
// (readLatency); while one is in flight a call of the same bdev answers at
// once, with no read: -ETIMEDOUT when that read is at least the call's
// timeout_ms old, -EBUSY when it is younger. A read that ends in success
// counts on each bdev it passes.
func dnvTgtProbeBdev(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name         string  `json:"name"`
		OffsetBlocks uint64  `json:"offset_blocks"`
		TimeoutMs    *uint32 `json:"timeout_ms"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errInvalidParams
	}
	timeoutMs := uint32(probeDefaultMs)
	if p.TimeoutMs != nil {
		timeoutMs = *p.TimeoutMs
	}
	if timeoutMs < 1 || timeoutMs > probeMaxMs {
		return nil, errnof(syscall.EINVAL, "timeout_ms must be 1 to %d", probeMaxMs)
	}
	b := f.lookupBdev(p.Name)
	if b == nil || b.removing {
		return nil, errnof(syscall.ENODEV, "no bdev named %s", p.Name)
	}
	if p.OffsetBlocks >= b.numBlocks {
		return nil, errnof(syscall.EINVAL, "block %d is beyond the end of %s (%d blocks)",
			p.OffsetBlocks, p.Name, b.numBlocks)
	}
	timeout := time.Duration(timeoutMs) * time.Millisecond
	now := time.Now()
	m := f.probes()
	if r, ok := m.reads[b]; ok && now.Before(r.end) {
		if age := now.Sub(r.start); age >= timeout {
			return nil, errnof(syscall.ETIMEDOUT, "a probe read of %s begun %d ms ago has not ended",
				p.Name, age.Milliseconds())
		}
		return nil, errnof(syscall.EBUSY, "a probe read of %s is in flight", p.Name)
	}
	writeCache := b.writeCache
	stack := f.readStack(b)
	read := func(f *Fake) (any, error) {
		if _, err := f.mediumOf(b.name, ioRead); err != nil {
			return nil, errnof(syscall.EIO, "the read of block %d of %s failed: nvme status sct %d sc %d, "+
				"aio result %d", p.OffsetBlocks, p.Name, 0, 6, -int(syscall.EIO))
		}
		countReads(stack, 1, uint64(b.blockSize))
		return probeResult{Ok: true, WriteCache: writeCache}, nil
	}
	lat := f.readLatency(stack)
	if lat == 0 {
		return read(f)
	}
	m.reads[b] = probeRead{start: now, end: now.Add(lat)}
	wait := min(lat, timeout)
	return &await{cond: func(*Fake) bool { return !time.Now().Before(now.Add(wait)) },
		done: func(f *Fake, _ bool) (any, error) {
			if lat > timeout {
				return nil, errnof(syscall.ETIMEDOUT, "the read of block %d of %s did not end within %d ms",
					p.OffsetBlocks, p.Name, timeoutMs)
			}
			if r, ok := f.probes().reads[b]; ok && r.start.Equal(now) {
				delete(f.probes().reads, b)
			}
			return read(f)
		}}, nil
}
