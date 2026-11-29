package dnagent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// fakeNode is an in-memory model of the slice of the OS the dn agent drives:
// the raw disk's [D13] metadata regions, device-mapper, the nvmet configfs
// tree, the nvme host and the local store. It backs common.FakeOsClient, records every call, and lets tests
// assert command sequences, probe-first idempotency and teardown order
// without root or real devices.
type fakeNode struct {
	mu sync.Mutex

	calls []string
	// traced is every command, listing, mtime read, device-number read,
	// file read and block read keyed by the trace id of the ctx it ran on:
	// the trace_id its `os command` / `os read dir` / `os read mtime` / `os
	// read devno` / `os read file` / `os read block` record carries in
	// production (log.md R5); "" for a ctx without one.
	traced map[string][]string

	// block devices, by /dev path. A device-number read answers devNo, and
	// the files sysfs keeps under that number answer from devSize, in
	// 512-byte sectors, devLbs and partOf (sysBlockAttr).
	devSize   map[string]uint64
	devNo     map[string]string
	nextMinor int
	// devLbs is a device's logical block size, common.DnLogicalBlockSize
	// when it holds none.
	devLbs map[string]uint64
	// devStat is the text of a device's sysfs "stat" file, by its /dev
	// path: its counters (sysBlockAttr). A device it lacks has no stat
	// file.
	devStat map[string]string
	// partOf makes a device a partition, of the disk it names: its sysfs
	// directory holds a "partition" file and no queue/, and its logical
	// block size is its disk's.
	partOf map[string]string

	// raw-device metadata regions ([D13]). A sparse overlay, never a flat
	// buffer: the data area alone is hundreds of MiB.
	blocks map[string][]fakeSegment
	// pageCache is the kernel's page cache of a device, by path, as a test
	// leaves it when the device under the path changes while a side holds
	// it open: a buffered read (readBlock) of a path that has one answers
	// from it, a direct read (readBlockDirect) from blocks, and a write goes
	// to both, as a buffered write lands in the cache. None by default.
	pageCache map[string][]fakeSegment

	// device-mapper
	dms map[string]*fakeDm
	// lsGhosts are names `dmsetup ls` reports that no longer exist. The
	// listing is an inherently stale snapshot — a converge can remove a
	// wrapper between the `ls` and the probe of that one name — and this is
	// how the suite reproduces that window deterministically.
	lsGhosts []string
	// wedgedDisables names every nvmet namespace disable — an `enable` = 0
	// write — issued while the dm device backing the namespace was suspended.
	// That write first waits for every request in flight on the namespace,
	// and one whose bio a suspended dm target holds never completes — the
	// cutover window (architecture.md, Migration, src step 2) holds exactly
	// those — so the agent would sit in D state
	// with its locks held. The fake models no in-flight IO and cannot hang a
	// test, so every such write lands and is named here instead.
	wedgedDisables []string
	// releasedOnto is, per dm device, the table live at each resume of it
	// while it was suspended: what the bios it deferred were released
	// against. [D12]'s property is that a fenced linear's go to its
	// dm-error, never back onto the side's data — unless a request ends the
	// source role, which resumes it onto its pre-fence table first.
	releasedOnto map[string][]string

	// configfs / directories
	dirs  map[string]bool
	files map[string]string
	links map[string]string
	// subsysGhosts are names the listing of the nvmet subsystems directory
	// reports that no longer exist: an export removed between the listing
	// and the reads of it that follow, as a sibling agent's removal does in
	// a burst. Like lsGhosts, the deterministic form of a stale snapshot.
	subsysGhosts []string
	// mtimes is each directory's mtime in whole seconds, what an mtime read
	// answers (DN6's orphan age). cmdMkdir stamps a directory it creates
	// with the fake's clock, and — as a kernel that stamps the parent on an
	// attribute lookup does — a read or a write of one of a subsystem's own
	// `attr_*` files stamps that subsystem's directory again (configfs
	// instantiates the attribute's inode on every lookup, and such a kernel
	// stamps the parent when it does). A directory
	// with no entry, which is how a test seeds one straight into dirs, reads
	// as created "now": YOUNG. A fixture that means an old one says so with
	// ageDir.
	mtimes map[string]int64
	// clock is the fake's own "now" for those stamps; time.Now unless a test
	// hands it the server's fake clock.
	clock func() time.Time

	// local store (WriteProto/ReadProto)
	protos map[string][]byte
	// failProtoRead holds, by local store path, how many of its next
	// readProto calls fail with an I/O error, the file left as it is: a read
	// of the store disk that failed, not a file that does not decode (exact
	// path match).
	failProtoRead map[string]int

	// nvme host connections, keyed by subsystem nqn
	conns map[string]*fakeConn
	// nsMisses defers a connection's namespace node, keyed by NQN: the
	// connect that creates the subsystem adds its controller, and the
	// namespace node (and its block device) appear only after that many
	// listings of the subsystem directory have missed it — the kernel's
	// namespace scan, which `nvme connect` only queues.
	nsMisses map[string]int
	// pendingNs are the namespaces nsMisses deferred, keyed by the
	// subsystem's sysfs directory.
	pendingNs map[string]*pendingNs
	// ngMisses defers a namespace head's ng device, keyed by NQN: the
	// kernel adds it last, after the node (nvmehost.go, SubsysRead.NgListed),
	// and it appears only after that many listings of the subsystem
	// directory have found the node without it. pendingNg are the ng
	// devices it deferred, keyed by the subsystem's sysfs directory.
	ngMisses  map[string]int
	pendingNg map[string]*pendingNs
	// lostAfterConnect, keyed by NQN, makes the next connect that joins a
	// subsystem the kernel kept (dropCtrlsWhileHeld) answer success and then
	// lose the controller and the head it added before anything reads it;
	// the held head keeps the subsystem's directory (dropHeld). It fires
	// once.
	lostAfterConnect map[string]bool
	// listedAfterDisconnect, keyed by NQN, makes the next
	// `nvme disconnect --nqn` of it leave each controller it deletes listed
	// in the subsystem, with nothing of it left to read, as the kernel does
	// until the last reference to a deleted controller drops; those
	// references keep the subsystem's directory (dropHeld, with listed). It
	// fires once.
	listedAfterDisconnect map[string]bool
	// nextSubsys and nextCtrl are monotonic and never reused. An index sized
	// off len(conns) would let a disconnect hand the next connect an index a
	// live subsystem still uses, so two subsystems would collide on one
	// /sys/class/nvme-subsystem path and the sysfs walk would see one of
	// them twice.
	nextSubsys int
	nextCtrl   int

	// failBlockWrite fails every WriteBlock at this offset (0 disables it),
	// so a test can build the crash windows of the [D13] save protocol.
	failBlockWrite uint64
	failBlockSet   bool

	// dispatchStderr lets one command answer with the stderr the kernel
	// really prints — the EBUSY of a `dmsetup remove` on a device something
	// above it still maps.
	dispatchStderr string

	// failCmd fails the first matching command with the given stderr;
	// failCmdAlways fails every matching command, for the persistent
	// failures a single converge pass is supposed to survive. Both model
	// "the tool ran and answered no": exit code 1, a non-nil error, and no
	// dispatch, so the fake's state is left exactly as a refused ioctl
	// leaves the node. These and the kill hooks below also match a listing
	// in the agent's own process by its line, "list <path>", an mtime read
	// by its line, "mtime <path>", and a device-number read by its line,
	// "devno <path>", which neither half answers as absent
	// (inProcessHookErr).
	failCmd       map[string]string
	failCmdAlways map[string]string
	// cloneHydrated is the hydrated region count a dm-clone's status
	// prints, by dm name, capped at its region total (setCloneHydrated);
	// zero, a copy that has not begun, when unset.
	cloneHydrated map[string]uint64
	// failCmdLeft, when set for a failCmd key, is how many matching
	// commands that key fails before it is spent; a key it does not name
	// fails one (takeFailCmd).
	failCmdLeft map[string]int
	// killCmd / killCmdAlways model the OTHER half of agent.Reported: a
	// command that never answered — exit code -1 with a non-nil error, what
	// common.OsClient.RunCommand returns when the SH15 soft timeout killed
	// the child. These two DISPATCH first: the signal reaches the tool, but
	// the ioctl it had already issued completes in the kernel regardless, so
	// the node changed and the agent was told nothing.
	killCmd       map[string]bool
	killCmdAlways map[string]bool
	// killCmdNoEffect / killCmdNoEffectAlways are the same answer with the
	// opposite truth underneath: killed before the tool touched anything.
	//
	// Both halves exist because a sweep must be INDIFFERENT to which one
	// happened. It cannot tell them apart — that is the whole content of
	// "did not answer" — so the only correct behaviour is to re-enumerate
	// and act on what it then finds. A test that only ever kills one half
	// would pass against an agent that quietly assumed the other.
	killCmdNoEffect       map[string]bool
	killCmdNoEffectAlways map[string]bool
	// killCmdNoEffectNth kills, with no effect, the n-th command that
	// matches a key, counting from 1, and then drops the key: a test walks
	// each read of a pass in turn by raising n until no command is killed
	// (takeKillNth).
	killCmdNoEffectNth map[string]int
	// failRead / killRead are the ReadFile counterparts, matched on a
	// substring of the path. failRead* returns an error that is NOT
	// fs.ErrNotExist (an unreadable attribute), killRead* returns
	// context.DeadlineExceeded (a sysfs read the soft timeout cut off).
	// Neither may ever read as "absent": agent.readAttrStrict, which the
	// nvme host walk reads through, tests for fs.ErrNotExist and nothing
	// else. ReadBlock and ReadBlockDirect go through the same hooks, matched
	// on their recorded lines (`readblock <dev> off=<o> len=<n>`,
	// `readblockdirect <dev> off=<o> len=<n>`), so a test can cut off the
	// 4 KiB header read and leave the volume-table slots readable.
	failRead       map[string]bool
	failReadAlways map[string]bool
	killRead       map[string]bool
	killReadAlways map[string]bool
	// gate blocks a command until the channel is closed (lock tests).
	gate map[string]chan struct{}
	// hardGate blocks a command until the channel is closed and — unlike gate
	// — ignores ctx cancellation, modelling the real child of
	// common/osclient.go: a cancelled RunCommand SIGTERMs the process and only
	// SIGKILLs it CmdHardTimeout−CmdSoftTimeout later, so `cmd.Run` can return
	// seconds after the cancel while the child still holds its fds open. That
	// gap is exactly what makes the DN9 cancel-**and-wait** different from a
	// bare cancel, so a test that pins the wait cannot use the ctx-aware gate.
	hardGate map[string]chan struct{}
	// cancelCmd models a caller whose ctx is cancelled while a matching
	// command runs — a client that went away, a syncup that cancels a read.
	// The first match calls its cancel func; the command has dispatched, as
	// killCmd's does, and answers what exec answers for a child killed on a
	// done ctx: exit code -1 with ctx.Err(). A listing, an mtime read or a
	// device-number read in the agent's own process matches it as the other
	// command hooks do (inProcessHookErr) and answers context.Canceled.
	// Everything the caller runs afterwards on that ctx fails the fake's ctx
	// check, as it does in the production client. The cn twin of this fake
	// carries the same knob for commands.
	cancelCmd map[string]context.CancelFunc
}

// fakeTable is one loaded table and its read-only flag.
type fakeTable struct {
	table    string
	readOnly bool
}

// waitingTable is the device's waiting table, "" when none waits.
func (dm *fakeDm) waitingTable() string {
	if dm.waiting == nil {
		return ""
	}
	return dm.waiting.table
}

// fakeSegment is one recorded WriteBlock, in write order: later segments
// overlay earlier ones.
type fakeSegment struct {
	off  uint64
	data []byte
}

type fakeDm struct {
	table string
	// readOnly is the live table's mode, which a load with --readonly sets
	// and a resume onto a read-write table clears; bdevReadOnly is the block
	// layer's own read-only flag of the device, which `blockdev --setro`
	// sets and only `blockdev --setrw` clears, a reload and a resume leaving
	// it as it is. dmsetup reads the device read-only while either is set
	// (readsReadOnly), as kernel 7.0.0-42 does.
	readOnly     bool
	bdevReadOnly bool
	suspended    bool
	// waiting is the table a `dmsetup reload` loaded and no resume has made
	// live yet, nil when none waits: dmsetup's inactive table. A resume
	// makes it live, a `dmsetup clear` drops it, and the attr column shows
	// it in its second place.
	waiting *fakeTable
	// dm-clone bookkeeping
	noHydration       bool
	noDiscardPassdown bool
	threshold         uint32
	batchSize         uint32
	// metaMode, when set, is the metadata mode the status line ends with:
	// "rw", "ro", or "Fail", which the kernel prints alone in place of the
	// line. Unset, the line carries no mode, as the stand-in always printed.
	metaMode string
	// discards holds the metadata-only discards (dm-clone hydration
	// marking, discardRanges); zeroouts holds the DN9 `blkdiscard --zeroout`
	// side-provisioning writes (cmdBlkdiscard). They are deliberately
	// separate: a migration-dst side zeroes its own dm-linear while the
	// dm-clone above it takes hydration discards, and one shared list would
	// make either assertion meaningless.
	discards []string
	zeroouts []string
}

type fakeConn struct {
	device string
	state  string
	// ctrl and subsys are the sysfs names the connection materialises.
	// NvmeHost.ListSubsys reads /sys, not `nvme list-subsys -o json` (which
	// on real nvme-cli lists no namespaces at all), so the fake has to build
	// the same tree a real connect does. ctrl names the FIRST controller
	// still attached to the subsystem.
	ctrl   string
	subsys string
	// nqn keys this connection in f.conns; idx is the monotonic subsystem
	// index its sysfs names are built from.
	nqn string
	idx int
	// head is the instance of the subsystem's multipath head, the n<head> of
	// device and of each controller's path device. kept marks a subsystem
	// whose controllers and namespace node are gone while its directory stays
	// (dropHeld); the next connect joins it with a new head.
	head int
	kept bool
	// ctrls is every controller attached to this subsystem. A subsystem can
	// hold more than one — the two sides of a migrating leg share one NQN
	// ([D1]) — which is exactly why `nvme disconnect --device` exists and
	// why it has to be modelled separately from `--nqn`.
	ctrls []*fakeCtrl
}

// pendingNs is one namespace node the kernel's scan has not added yet.
type pendingNs struct {
	misses int // listings of the subsystem directory still to miss it
	conn   *fakeConn
}

// fakeCtrl is one controller (one path) of a subsystem.
type fakeCtrl struct {
	name    string // "nvme3"
	trAddr  string
	trSvcId string
	trType  string
	state   string
	pathDev string // "nvme0c3n1", the hidden path device carrying ana_state
	// hostNqn is the --hostnqn the connect was made with. The kernel
	// publishes it per controller, and it is the only field that says WHICH
	// agent on a shared kernel opened the connection — a MigrSrcNqn names
	// the source dn, not the connecting one.
	hostNqn string
}

func newFakeNode() *fakeNode {
	return &fakeNode{
		devSize:       make(map[string]uint64),
		devNo:         make(map[string]string),
		devLbs:        make(map[string]uint64),
		devStat:       make(map[string]string),
		partOf:        make(map[string]string),
		nextMinor:     1,
		blocks:        make(map[string][]fakeSegment),
		pageCache:     make(map[string][]fakeSegment),
		dms:           make(map[string]*fakeDm),
		releasedOnto:  make(map[string][]string),
		dirs:          map[string]bool{common.DefaultLocalStorPrefix: true},
		files:         make(map[string]string),
		links:         make(map[string]string),
		mtimes:        make(map[string]int64),
		clock:         time.Now,
		protos:        make(map[string][]byte),
		failProtoRead: make(map[string]int),
		conns:         make(map[string]*fakeConn),
		nsMisses:      make(map[string]int),
		pendingNs:     make(map[string]*pendingNs),
		ngMisses:      make(map[string]int),
		pendingNg:     make(map[string]*pendingNs),
		failCmd:       make(map[string]string),
		failCmdAlways: make(map[string]string),
		cloneHydrated: make(map[string]uint64),
		failCmdLeft:   make(map[string]int),

		killCmd:               make(map[string]bool),
		killCmdAlways:         make(map[string]bool),
		killCmdNoEffect:       make(map[string]bool),
		killCmdNoEffectAlways: make(map[string]bool),
		killCmdNoEffectNth:    make(map[string]int),
		failRead:              make(map[string]bool),
		failReadAlways:        make(map[string]bool),
		killRead:              make(map[string]bool),
		killReadAlways:        make(map[string]bool),

		gate:      make(map[string]chan struct{}),
		hardGate:  make(map[string]chan struct{}),
		cancelCmd: make(map[string]context.CancelFunc),

		lostAfterConnect:      make(map[string]bool),
		listedAfterDisconnect: make(map[string]bool),
	}
}

// blockCmd parks every command whose recorded line contains key until
// releaseCmd, ignoring ctx cancellation (see hardGate).
func (f *fakeNode) blockCmd(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.hardGate[key]; ok {
		return
	}
	f.hardGate[key] = make(chan struct{})
}

// releaseCmd lets a blockCmd'd command finish. It is idempotent, so a test may
// both release it inline and register a cleanup that releases it again — which
// it must, or the server's WaitBackground would never return.
func (f *fakeNode) releaseCmd(key string) {
	f.mu.Lock()
	ch, ok := f.hardGate[key]
	delete(f.hardGate, key)
	f.mu.Unlock()
	if ok {
		close(ch)
	}
}

func (f *fakeNode) osClient() *common.FakeOsClient {
	return &common.FakeOsClient{
		RunCommandFn:      f.runCommand,
		ReadFileFn:        f.readFile,
		ReadDirFn:         f.readDir,
		ReadMtimeFn:       f.readMtime,
		ReadDevNoFn:       f.readDevNo,
		WriteFileFn:       f.writeFile,
		WriteFileDirectFn: f.writeFileDirect,
		ReadBlockFn:       f.readBlock,
		ReadBlockDirectFn: f.readBlockDirect,
		WriteBlockFn:      f.writeBlock,
		DiscardRangesFn:   f.discardRanges,
		ReadProtoFn:       f.readProto,
		WriteProtoFn:      f.writeProto,
	}
}

// ---------------------------------------------------------------------------
// Call recording
// ---------------------------------------------------------------------------

func (f *fakeNode) record(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

// Calls returns every recorded call, in order.
func (f *fakeNode) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// recordTrace files one call under its ctx's trace id (traced). Called with
// f.mu held.
func (f *fakeNode) recordTrace(ctx context.Context, line string) {
	traceId, _ := common.TraceIdFromCtx(ctx)
	if f.traced == nil {
		f.traced = make(map[string][]string)
	}
	f.traced[traceId] = append(f.traced[traceId], line)
}

// Traced returns the calls that ran under traceId, in order.
func (f *fakeNode) Traced(traceId string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.traced[traceId]...)
}

func (f *fakeNode) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
	f.wedgedDisables = nil
	f.releasedOnto = make(map[string][]string)
}

// readOnlyPrefixes are the probes; everything else changes the system.
var readOnlyPrefixes = []string{
	"list ", "mtime ", "devno ", "cmd lsblk ",
	"cmd dmsetup info", "cmd dmsetup table", "cmd dmsetup status",
	// `dmsetup ls` is the root of the sweep's enumeration and changes
	// nothing; without it here every SH16 no-mutation assertion would fail
	// the moment a converge started sweeping.
	"cmd dmsetup ls",
	"cmd nvme list-subsys", "read ", "readproto ", "readblock ",
	"readblockdirect ",
}

// Mutations returns only the calls that change the system.
func (f *fakeNode) Mutations() []string {
	var out []string
	for _, call := range f.Calls() {
		mutating := true
		for _, prefix := range readOnlyPrefixes {
			if strings.HasPrefix(call, prefix) {
				mutating = false
				break
			}
		}
		if mutating {
			out = append(out, call)
		}
	}
	return out
}

func (f *fakeNode) callsMatching(substr string) []string {
	var out []string
	for _, call := range f.Calls() {
		if strings.Contains(call, substr) {
			out = append(out, call)
		}
	}
	return out
}

func (f *fakeNode) hasCall(substr string) bool {
	return len(f.callsMatching(substr)) > 0
}

// indexOfCall returns the position of the first call containing substr, or -1.
func (f *fakeNode) indexOfCall(substr string) int {
	return f.indexOfCallFrom(substr, 0)
}

// indexOfCallFrom is indexOfCall starting at from — what makes assertOrder a
// subsequence match, so a sequence may name the same call shape twice (two
// volume-table slot writes around a discard, say).
func (f *fakeNode) indexOfCallFrom(substr string, from int) int {
	calls := f.Calls()
	for i := from; i < len(calls); i++ {
		if strings.Contains(calls[i], substr) {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------------------
// OsClient surface
// ---------------------------------------------------------------------------

func (f *fakeNode) readFile(ctx context.Context, path string) (string, error) {
	if err := f.ctxErr(ctx); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("read %s", path)
	f.recordTrace(ctx, "read "+path)
	if err := f.readHookErr(path); err != nil {
		return "", err
	}
	f.touchAttrParent(path)
	if attr, ok := f.sysBlockAttr(path); ok {
		return attr, nil
	}
	data, ok := f.files[path]
	if !ok && strings.HasPrefix(path, "/sys/dev/block/") &&
		strings.HasSuffix(path, "/inflight") {
		// A device's in-flight IO (Dm.InFlight): none, unless a test
		// plants a count.
		return "       0        0\n", nil
	}
	if !ok {
		// The absent-file error MUST wrap fs.ErrNotExist. The production
		// LimitedOsClient returns os.ReadFile's *fs.PathError, and
		// agent.readAttrStrict — which the nvme host walk reads through —
		// tells "absent" from "did not answer" by
		// errors.Is(err, fs.ErrNotExist) and by nothing else. A bare
		// fmt.Errorf here would turn every missing attribute into a stalled
		// read and every enumerator into an error.
		return "", fmt.Errorf("no such file: %s: %w", path, fs.ErrNotExist)
	}
	return data, nil
}

// readHookErr applies the failRead/killRead hooks: the ReadFile and ReadBlock
// half of the same "answered no" / "did not answer" split the command hooks
// model. Both errors are deliberately NOT fs.ErrNotExist — an unreadable
// attribute and a timed-out one are the two ways a read can fail without the
// file being absent, and neither may make a sweep believe an object is gone.
//
// Deleting the matched key inside the range is the one-shot form (deleting
// the current key during a range is defined behaviour in Go).
func (f *fakeNode) readHookErr(path string) error {
	for key := range f.failRead {
		if strings.Contains(path, key) {
			delete(f.failRead, key)
			return errors.New("input/output error")
		}
	}
	for key := range f.failReadAlways {
		if strings.Contains(path, key) {
			return errors.New("input/output error")
		}
	}
	for key := range f.killRead {
		if strings.Contains(path, key) {
			delete(f.killRead, key)
			return context.DeadlineExceeded
		}
	}
	for key := range f.killReadAlways {
		if strings.Contains(path, key) {
			return context.DeadlineExceeded
		}
	}
	return nil
}

// readDir answers OsClient.ReadDir: a listing in the agent's own process,
// of sysfs, of the local store or of the nvmet configfs tree (SH17, SH18),
// from the directory model. It records "list <path>", and the command hooks
// match that line as they match a command line, so a key "list "+X catches
// every listing of a path that starts with X. A fail hook answers an I/O
// error part-way through the listing and a kill hook a listing the soft
// timeout cut off: both are errors, never a missing directory, which only
// the model says. A hooked listing advances no pending namespace. A listing
// of the nvmet subsystems directory also names the subsysGhosts.
func (f *fakeNode) readDir(ctx context.Context, path string) ([]string, error) {
	if err := f.ctxErr(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	line := "list " + path
	f.record("%s", line)
	f.recordTrace(ctx, line)
	if err := f.inProcessHookErr(line, &fs.PathError{
		Op: "readdirent", Path: path, Err: syscall.EIO}); err != nil {
		return nil, err
	}
	if !f.dirs[path] {
		return nil, fmt.Errorf("no such directory: %s: %w", path,
			fs.ErrNotExist)
	}
	if path == agent.NvmetRoot+"/subsystems" && len(f.subsysGhosts) > 0 {
		names := append(f.children(path), f.subsysGhosts...)
		sort.Strings(names)
		return names, nil
	}
	if pending := f.pendingNs[path]; pending != nil {
		if pending.misses > 0 {
			pending.misses--
		} else {
			f.addNsSysfs(pending.conn)
			delete(f.pendingNs, path)
		}
	} else if pending := f.pendingNg[path]; pending != nil {
		if pending.misses > 0 {
			pending.misses--
		} else {
			f.addNgSysfs(pending.conn)
			delete(f.pendingNg, path)
		}
	}
	return f.children(path), nil
}

// readMtime answers OsClient.ReadMtime, an mtime read in the agent's own
// process, for a directory: the time mtimes holds for it, in whole seconds.
// It records "mtime <path>", and the command hooks match that line as they
// match a listing's. A fail hook answers an I/O error and a kill hook a read
// the soft timeout cut off: both did not answer, never a missing directory,
// which only the model says. Looking a subsystem's `attr_*` file up stamps the
// subsystem, as a read of it does (touchAttrParent).
func (f *fakeNode) readMtime(
	ctx context.Context, path string,
) (time.Time, error) {
	if err := f.ctxErr(ctx); err != nil {
		return time.Time{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	line := "mtime " + path
	f.record("%s", line)
	f.recordTrace(ctx, line)
	if err := f.inProcessHookErr(line, &fs.PathError{
		Op: "lstat", Path: path, Err: syscall.EIO}); err != nil {
		return time.Time{}, err
	}
	f.touchAttrParent(path)
	if _, link := f.links[path]; !f.dirs[path] && !link {
		return time.Time{}, &fs.PathError{
			Op: "lstat", Path: path, Err: syscall.ENOENT}
	}
	return time.Unix(f.mtimeOf(path), 0), nil
}

// readDevNo answers OsClient.ReadDevNo, a device-number read in the agent's
// own process, from devNo. It records "devno <path>", and the command hooks
// match that line as they match a listing's: a fail hook answers an I/O
// error and a kill hook a read the soft timeout cut off, both never a
// missing device, which only the model says.
func (f *fakeNode) readDevNo(ctx context.Context, path string) (string, error) {
	if err := f.ctxErr(ctx); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	line := "devno " + path
	f.record("%s", line)
	f.recordTrace(ctx, line)
	if err := f.inProcessHookErr(line, &fs.PathError{
		Op: "stat", Path: path, Err: syscall.EIO}); err != nil {
		return "", err
	}
	devNo, ok := f.devNo[path]
	if !ok {
		return "", &fs.PathError{Op: "stat", Path: path, Err: syscall.ENOENT}
	}
	return devNo, nil
}

// sysBlockAttr answers a read of a file sysfs keeps under a block device's
// number, "/sys/dev/block/<number>/<file>", for the device devNo gives that
// number, as the kernel lays the files out:
//   - "size": its size in 512-byte sectors, for a device of a known size;
//   - "partition": present for a partition (partOf) alone;
//   - "queue/logical_block_size": its logical block size (devLbs), for a
//     whole disk alone, since a partition has no queue/;
//   - "stat": its counters, for a device devStat holds;
//   - "../queue/logical_block_size": a partition's disk's, as the kernel
//     resolves ".." in the disk's directory once it has followed the
//     number's link to the partition's own, which lies there; nothing for a
//     whole disk, whose parent directory holds no queue/. The path comes as
//     the agent joins it: a path cleaned as text matches none of these.
//
// ok is false for any other path, and for a number no such device has,
// which then reads as a file that is not there. Called with f.mu held.
func (f *fakeNode) sysBlockAttr(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/sys/dev/block/")
	if !ok {
		return "", false
	}
	devNo, file, ok := strings.Cut(rest, "/")
	if !ok {
		return "", false
	}
	for dev, no := range f.devNo {
		if no != devNo {
			continue
		}
		disk, partition := f.partOf[dev]
		switch file {
		case "size":
			if size, sized := f.devSize[dev]; sized {
				return fmt.Sprintf("%d\n", size/agent.SectorSize), true
			}
		case "partition":
			if partition {
				return "1\n", true
			}
		case "stat":
			if stat, ok := f.devStat[dev]; ok {
				return stat, true
			}
		case "queue/logical_block_size":
			if !partition {
				return fmt.Sprintf("%d\n", f.logicalBlock(dev)), true
			}
		case "../queue/logical_block_size":
			if partition {
				return fmt.Sprintf("%d\n", f.logicalBlock(disk)), true
			}
		}
	}
	return "", false
}

// logicalBlock is dev's logical block size: devLbs's, or
// common.DnLogicalBlockSize when it holds none. Called with f.mu held.
func (f *fakeNode) logicalBlock(dev string) uint64 {
	if size, ok := f.devLbs[dev]; ok {
		return size
	}
	return common.DnLogicalBlockSize
}

// inProcessHookErr applies the command hooks to the line of a call in the
// agent's own process, a listing, an mtime read or a device-number read, in
// runCommand's order: failCmd* answers failed, the call's own I/O error, and
// killCmd* and killCmdNoEffect* a call the soft timeout cut off — such a
// call changes nothing, so the two kill halves are one. Called with f.mu
// held.
func (f *fakeNode) inProcessHookErr(line string, failed error) error {
	if _, ok := f.takeFailCmd(line); ok {
		return failed
	}
	for key := range f.failCmdAlways {
		if strings.Contains(line, key) {
			return failed
		}
	}
	if takeKill(f.killCmdNoEffect, f.killCmdNoEffectAlways, line) ||
		takeKill(f.killCmd, f.killCmdAlways, line) {
		return context.DeadlineExceeded
	}
	for key, cancel := range f.cancelCmd {
		if strings.Contains(line, key) {
			delete(f.cancelCmd, key)
			cancel()
			return context.Canceled
		}
	}
	return nil
}

// takeKillNth counts line against killCmdNoEffectNth and reports whether
// it is the one to kill. The caller holds f.mu.
func (f *fakeNode) takeKillNth(line string) bool {
	for key, n := range f.killCmdNoEffectNth {
		if !strings.Contains(line, key) {
			continue
		}
		if n <= 1 {
			delete(f.killCmdNoEffectNth, key)
			return true
		}
		f.killCmdNoEffectNth[key] = n - 1
		return false
	}
	return false
}

// takeFailCmd reports whether a failCmd key matches line, with that key's
// stderr, and spends one of the failures the key was armed with
// (failCmdLeft). Called with f.mu held.
func (f *fakeNode) takeFailCmd(line string) (string, bool) {
	for key, stderr := range f.failCmd {
		if !strings.Contains(line, key) {
			continue
		}
		if f.failCmdLeft[key] > 1 {
			f.failCmdLeft[key]--
		} else {
			delete(f.failCmd, key)
			delete(f.failCmdLeft, key)
		}
		return stderr, true
	}
	return "", false
}

func (f *fakeNode) writeFile(
	ctx context.Context, path string, data string,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("write %s=%s", path, data)
	f.files[path] = data
	return nil
}

func (f *fakeNode) writeFileDirect(
	ctx context.Context, path string, data string,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("writedirect %s=%s", path, data)
	if !f.dirs[parentDir(path)] {
		return fmt.Errorf("no such directory: %s", parentDir(path))
	}
	if strings.HasSuffix(path, "/enable") && strings.TrimSpace(data) == "0" {
		dev := strings.TrimSpace(f.files[parentDir(path)+"/device_path"])
		if f.stackSuspended(strings.TrimPrefix(dev, "/dev/mapper/"),
			map[string]bool{}) {
			f.wedgedDisables = append(f.wedgedDisables, path)
		}
	}
	f.touchAttrParent(path)
	if err := f.cntlidRefusal(path, data); err != nil {
		return err
	}
	if err := f.enableRefusal(path, data); err != nil {
		return err
	}
	f.files[path] = configfsNormalize(path, data)
	return nil
}

// enableRefusal models nvmet's enable of a namespace over a read-only
// device: nvmet_bdev_ns_enable opens "device_path" by path for reading and
// writing (bdev_file_open_by_path), which refuses a read-only device with
// EACCES, and the namespace stays disabled. A dm device reads read-only while
// its table's mode or the block layer's own flag says so (readsReadOnly).
func (f *fakeNode) enableRefusal(path, data string) error {
	if !strings.HasSuffix(path, "/enable") || strings.TrimSpace(data) != "1" {
		return nil
	}
	dev := strings.TrimSpace(f.files[parentDir(path)+"/device_path"])
	if !strings.HasPrefix(dev, "/dev/mapper/") {
		return nil
	}
	dm, ok := f.dms[strings.TrimPrefix(dev, "/dev/mapper/")]
	if !ok || !dm.readsReadOnly() {
		return nil
	}
	return &fs.PathError{Op: "write", Path: path, Err: syscall.EACCES}
}

// cntlidRefusal models nvmet's store handlers for a subsystem's cntlid bounds
// (nvmet_subsys_attr_cntlid_{min,max}_store): a bound of 0, an
// attr_cntlid_min above the current attr_cntlid_max, and an attr_cntlid_max
// below the current attr_cntlid_min are refused with EINVAL and change
// nothing, as is a value this fake cannot read as a 16-bit number. A bound
// nothing has written yet holds the kernel's default, NVME_CNTLID_MIN = 1 or
// NVME_CNTLID_MAX = 0xffef. Without this a converge that writes the two
// bounds in an order nvmet refuses passes here and fails on every real node.
// The refused write still stamps the subsystem's mtime above: the kernel
// looks the attribute up before its store handler runs.
func (f *fakeNode) cntlidRefusal(path, data string) error {
	attr := path[strings.LastIndex(path, "/")+1:]
	var other string
	var bound uint64
	switch attr {
	case "attr_cntlid_min":
		other, bound = "attr_cntlid_max", 0xffef
	case "attr_cntlid_max":
		other, bound = "attr_cntlid_min", 1
	default:
		return nil
	}
	refused := &fs.PathError{Op: "write", Path: path, Err: syscall.EINVAL}
	val, err := strconv.ParseUint(strings.TrimSpace(data), 10, 16)
	if err != nil || val == 0 {
		return refused
	}
	if cur, ok := f.files[parentDir(path)+"/"+other]; ok {
		if bound, err = strconv.ParseUint(
			strings.TrimSpace(cur), 10, 16); err != nil {
			return fmt.Errorf("fake: %s holds %q", other, cur)
		}
	}
	if (attr == "attr_cntlid_min" && val > bound) ||
		(attr == "attr_cntlid_max" && val < bound) {
		return refused
	}
	return nil
}

// touchAttrParent is the configfs stamp of a kernel that stamps a directory
// on an attribute lookup: a lookup of one of an nvmet subsystem's own
// attribute files — every read and every write of an `attr_*` directly under
// subsystems/<nqn> — moves that subsystem directory's mtime to now. Namespace
// attributes live one level down and stamp nothing the sweep reads.
func (f *fakeNode) touchAttrParent(path string) {
	rest, ok := strings.CutPrefix(path, agent.NvmetRoot+"/subsystems/")
	if !ok {
		return
	}
	nqn, attr, ok := strings.Cut(rest, "/")
	if !ok || strings.Contains(attr, "/") ||
		!strings.HasPrefix(attr, "attr_") {
		return
	}
	dir := agent.NvmetRoot + "/subsystems/" + nqn
	if f.dirs[dir] {
		f.mtimes[dir] = f.clock().Unix()
	}
}

// ageDir backdates one directory's mtime by d: the only way a fixture gets an
// export OLDER than DnExportOrphanGrace, since every directory the fake
// creates, or a test seeds, starts young.
func (f *fakeNode) ageDir(path string, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mtimes[path] = f.clock().Add(-d).Unix()
}

// mtimeOf is what an mtime read answers for an existing directory.
func (f *fakeNode) mtimeOf(path string) int64 {
	if mtime, ok := f.mtimes[path]; ok {
		return mtime
	}
	return f.clock().Unix()
}

// configfsNormalize models how the nvmet kernel module stores an attribute
// rather than echoing back the bytes written. device_uuid and device_nguid
// both accept a bare 32-hex-digit string and both always read back
// dash-separated, which is what makes a byte-wise idempotency check on the
// nguid rewrite it forever (agent.SameNsId).
func configfsNormalize(path, data string) string {
	base := path[strings.LastIndex(path, "/")+1:]
	if base != "device_uuid" && base != "device_nguid" {
		return data
	}
	hexed := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(data), "-", ""))
	if len(hexed) != 32 {
		return data
	}
	return fmt.Sprintf("%s-%s-%s-%s-%s\n",
		hexed[0:8], hexed[8:12], hexed[12:16], hexed[16:20], hexed[20:32])
}

func (f *fakeNode) readProto(
	ctx context.Context, path string, target proto.Message,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("readproto %s", path)
	if n := f.failProtoRead[path]; n > 0 {
		if n == 1 {
			delete(f.failProtoRead, path)
		} else {
			f.failProtoRead[path] = n - 1
		}
		return fmt.Errorf("read %s: input/output error", path)
	}
	raw, ok := f.protos[path]
	if !ok {
		return fmt.Errorf("no such file: %s", path)
	}
	return common.UnmarshalProto(raw, target)
}

// writeProto refuses a cancelled ctx before it writes or records anything,
// as common.LimitedOsClient.WriteProto does (ctxErr). A store save placed
// after a converge the worker cancelled is refused that way, which is what
// the cut-off tests of SH5's save order rest on: a fake that wrote whatever
// the ctx said would keep the newer request on disk with either order.
func (f *fakeNode) writeProto(
	ctx context.Context, path string, msg proto.Message,
) error {
	if err := f.ctxErr(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("writeproto %s", path)
	raw, err := proto.Marshal(msg)
	if err != nil {
		return err
	}
	f.protos[path] = raw
	return nil
}

// readBlock / writeBlock model the raw --disk device the [D13] metadata lives
// on: a device always exists at its full size, an unwritten region reads as
// zeros, and a read that runs past the end is a short read (an error).
func (f *fakeNode) readBlock(
	ctx context.Context, path string, offset uint64, length uint64,
) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := fmt.Sprintf("readblock %s off=%d len=%d", path, offset, length)
	f.record("%s", line)
	f.recordTrace(ctx, line)
	if err := f.readHookErr(line); err != nil {
		return nil, err
	}
	size, ok := f.devSize[path]
	if !ok {
		return nil, fmt.Errorf("no such device: %s", path)
	}
	if offset+length > size {
		return nil, fmt.Errorf("short read: %s off=%d len=%d size=%d",
			path, offset, length, size)
	}
	segs := f.blocks[path]
	if cached, ok := f.pageCache[path]; ok {
		segs = cached
	}
	out := make([]byte, length)
	for _, seg := range segs {
		lo := max64(seg.off, offset)
		hi := min64(seg.off+uint64(len(seg.data)), offset+length)
		if lo >= hi {
			continue
		}
		copy(out[lo-offset:hi-offset], seg.data[lo-seg.off:hi-seg.off])
	}
	return out, nil
}

// readBlockDirect is readBlock with O_DIRECT: no page cache answers it. Its
// line is `readblockdirect <dev> off=<o> len=<n>`, so a test fails the device
// under direct IO alone (failReadAlways on that line) while a buffered read,
// which the kernel can answer from its cache, still reads.
func (f *fakeNode) readBlockDirect(
	ctx context.Context, path string, offset uint64, length uint64,
) ([]byte, error) {
	f.mu.Lock()
	line := fmt.Sprintf("readblockdirect %s off=%d len=%d", path, offset,
		length)
	f.record("%s", line)
	f.recordTrace(ctx, line)
	err := f.readHookErr(line)
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if offset%4096 != 0 || length%4096 != 0 || length == 0 {
		return nil, fmt.Errorf("unaligned direct read: off=%d len=%d",
			offset, length)
	}
	return f.readBlockQuiet(path, offset, length)
}

// readBlockQuiet is readBlock's answer with no record and no hook.
func (f *fakeNode) readBlockQuiet(
	path string, offset uint64, length uint64,
) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	size, ok := f.devSize[path]
	if !ok {
		return nil, fmt.Errorf("no such device: %s", path)
	}
	if offset+length > size {
		return nil, fmt.Errorf("short read: %s off=%d len=%d size=%d",
			path, offset, length, size)
	}
	out := make([]byte, length)
	for _, seg := range f.blocks[path] {
		lo := max64(seg.off, offset)
		hi := min64(seg.off+uint64(len(seg.data)), offset+length)
		if lo >= hi {
			continue
		}
		copy(out[lo-offset:hi-offset], seg.data[lo-seg.off:hi-seg.off])
	}
	return out, nil
}

func (f *fakeNode) writeBlock(
	ctx context.Context, path string, offset uint64, data []byte,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("writeblock %s off=%d len=%d", path, offset, len(data))
	if f.failBlockSet && offset == f.failBlockWrite {
		return fmt.Errorf("fake: write block at %d failed", offset)
	}
	size, ok := f.devSize[path]
	if !ok {
		return fmt.Errorf("no such device: %s", path)
	}
	if offset+uint64(len(data)) > size {
		return fmt.Errorf("short write: %s off=%d len=%d size=%d",
			path, offset, len(data), size)
	}
	f.blocks[path] = append(f.blocks[path], fakeSegment{
		off: offset, data: append([]byte(nil), data...),
	})
	if cached, ok := f.pageCache[path]; ok {
		f.pageCache[path] = append(cached, fakeSegment{
			off: offset, data: append([]byte(nil), data...),
		})
	}
	return nil
}

// corruptBlock flips bytes behind the agent's back, so tests can build a torn
// slot or a damaged header.
func (f *fakeNode) corruptBlock(path string, offset uint64, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocks[path] = append(f.blocks[path], fakeSegment{
		off: offset, data: append([]byte(nil), data...),
	})
}

func max64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

func min64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

func parentDir(path string) string {
	idx := strings.LastIndex(path, "/")
	if idx <= 0 {
		return "/"
	}
	return path[:idx]
}

// ---------------------------------------------------------------------------
// Command dispatch
// ---------------------------------------------------------------------------

// A CANCELLED CONTEXT FAILS, the way the production client does.
// common/osclient.go runs every command through exec.CommandContext and tests
// ctx.Err() at the head of each file operation, so a converge whose context
// dies part-way stops doing work at that point. A fake that ignored the
// context would be blind to a whole class of bug by construction: a converge
// whose context a cancel ends part-way — a syncup the worker cut off, or the
// DN12 fence timer's converge at shutdown — would run to completion here.
func (f *fakeNode) ctxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func (f *fakeNode) runCommand(
	ctx context.Context,
	name string,
	args []string,
	stdin string,
) (string, string, int, error) {
	if err := f.ctxErr(ctx); err != nil {
		return "", err.Error(), -1, err
	}
	line := "cmd " + name + " " + strings.Join(args, " ")
	if stdin != "" {
		// A multi-line table travels through stdin (dmsetup's --table is
		// single-line only); fold it onto the call string so assertOrder can
		// match on the table the agent actually sent.
		line += " stdin=" + strings.Join(dmTargets(stdin), " | ")
	}

	f.mu.Lock()
	f.record("%s", line)
	f.recordTrace(ctx, line)
	var gate chan struct{}
	for key, ch := range f.gate {
		if strings.Contains(line, key) {
			gate = ch
			break
		}
	}
	var hard chan struct{}
	for key, ch := range f.hardGate {
		if strings.Contains(line, key) {
			hard = ch
			break
		}
	}
	if stderr, ok := f.takeFailCmd(line); ok {
		f.mu.Unlock()
		return "", stderr, 1, fmt.Errorf("exit status 1")
	}
	for key, stderr := range f.failCmdAlways {
		if strings.Contains(line, key) {
			f.mu.Unlock()
			return "", stderr, 1, fmt.Errorf("exit status 1")
		}
	}
	// The kill hooks are checked here, in the same place as the fail hooks,
	// and after them: a key registered in both fails rather than being
	// killed. "No effect" returns before the dispatch; "killed" runs the
	// dispatch and throws the answer away.
	killedNoEffect := takeKill(f.killCmdNoEffect, f.killCmdNoEffectAlways,
		line) || f.takeKillNth(line)
	var killed bool
	if !killedNoEffect {
		killed = takeKill(f.killCmd, f.killCmdAlways, line)
	}
	var cancel context.CancelFunc
	for key, fn := range f.cancelCmd {
		if strings.Contains(line, key) {
			delete(f.cancelCmd, key)
			cancel = fn
			break
		}
	}
	f.mu.Unlock()
	if killedNoEffect {
		return killedCmdResult()
	}

	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return "", "", -1, ctx.Err()
		}
	}
	// No ctx arm: a hard gate is a child that outlives the cancel.
	if hard != nil {
		<-hard
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if name == "ls" {
		// The agent lists every directory in its own process (readDir;
		// SH17, SH18): an `ls` took the wrong path, and it gets the answer
		// of a run that never reported.
		return killedCmdResult()
	}
	f.dispatchStderr = ""
	stdout, code := f.dispatch(name, args, stdin)
	if cancel != nil {
		cancel()
		return "", "signal: killed", -1, ctx.Err()
	}
	if killed {
		// The tool was killed, but the ioctl it had already issued ran to
		// completion in the kernel: the node changed and the agent was told
		// nothing. Whatever the dispatch returned is discarded.
		return killedCmdResult()
	}
	if code != 0 {
		stderr := f.dispatchStderr
		if stderr == "" {
			stderr = "fake: " + name + " failed"
		}
		return stdout, stderr, code, fmt.Errorf("exit status %d", code)
	}
	return stdout, "", 0, nil
}

// takeKill reports whether line matches a one-shot or an always kill hook,
// consuming the one-shot key so it fires exactly once.
func takeKill(oneShot, always map[string]bool, line string) bool {
	for key := range oneShot {
		if strings.Contains(line, key) {
			delete(oneShot, key)
			return true
		}
	}
	for key := range always {
		if strings.Contains(line, key) {
			return true
		}
	}
	return false
}

// killedCmdResult is what common.OsClient.RunCommand returns for a child the
// SH15 soft timeout killed: no output, exit code -1 and a non-nil error —
// exactly the (exitCode, err) pair agent.Reported calls "did not answer",
// and the one thing a `dmsetup info` must never be allowed to read as "the
// device is not there".
func killedCmdResult() (string, string, int, error) {
	return "", "signal: killed", -1, errors.New("signal: killed")
}

func (f *fakeNode) dispatch(
	name string, args []string, stdin string,
) (string, int) {
	switch name {
	case "rm":
		return f.cmdRm(args)
	case "mkdir":
		return f.cmdMkdir(args)
	case "rmdir":
		return f.cmdRmdir(args)
	case "ln":
		return f.cmdLn(args)
	case "lsblk":
		return f.cmdLsblk(args)
	case "blkdiscard":
		return f.cmdBlkdiscard(args)
	case "dmsetup":
		return f.cmdDmsetup(args, stdin)
	case "nvme":
		return f.cmdNvme(args)
	case "blockdev":
		return f.cmdBlockdev(args)
	}
	return "", 127
}

// cmdBlockdev is `blockdev --setro|--setrw <path>` of a dm device: the block
// layer's own read-only flag (fakeDm.bdevReadOnly).
func (f *fakeNode) cmdBlockdev(args []string) (string, int) {
	if len(args) != 2 {
		return "", 1
	}
	dm, ok := f.dms[strings.TrimPrefix(args[1], "/dev/mapper/")]
	if !ok || !strings.HasPrefix(args[1], "/dev/mapper/") {
		f.dispatchStderr = "blockdev: cannot open " + args[1] +
			": No such file or directory"
		return "", 1
	}
	switch args[0] {
	case "--setro":
		dm.bdevReadOnly = true
	case "--setrw":
		dm.bdevReadOnly = false
	default:
		return "", 1
	}
	return "", 0
}

// readsReadOnly says dmsetup reads the device read-only: its live table's
// mode or the block layer's own flag of the device says so, the attr
// column's "r" and the concise listing's "ro".
func (dm *fakeDm) readsReadOnly() bool {
	return dm.readOnly || dm.bdevReadOnly
}

func (f *fakeNode) children(path string) []string {
	seen := make(map[string]struct{})
	for _, set := range []map[string]bool{f.dirs} {
		for entry := range set {
			if child, ok := childOf(path, entry); ok {
				seen[child] = struct{}{}
			}
		}
	}
	for entry := range f.files {
		if child, ok := childOf(path, entry); ok {
			seen[child] = struct{}{}
		}
	}
	for entry := range f.links {
		if child, ok := childOf(path, entry); ok {
			seen[child] = struct{}{}
		}
	}
	if path == common.DefaultLocalStorPrefix {
		for entry := range f.protos {
			if child, ok := childOf(path, entry); ok {
				seen[child] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for child := range seen {
		out = append(out, child)
	}
	sort.Strings(out)
	return out
}

// childOf is the name of entry inside dir when entry is a direct child of
// it. The test of the entry's last slash comes first, read from the end of
// the entry, so a listing that walks every entry of the fake compares dir
// only with the entries whose parent is as long as dir: a node of a thousand
// exports holds tens of thousands of entries that share a long prefix.
func childOf(dir, entry string) (string, bool) {
	if strings.LastIndexByte(entry, '/') != len(dir) ||
		len(entry) == len(dir)+1 || entry[:len(dir)] != dir {
		return "", false
	}
	return entry[len(dir)+1:], true
}

func (f *fakeNode) cmdRm(args []string) (string, int) {
	for _, path := range args {
		if strings.HasPrefix(path, "-") {
			continue
		}
		delete(f.files, path)
		delete(f.links, path)
		delete(f.protos, path)
	}
	return "", 0
}

func (f *fakeNode) cmdMkdir(args []string) (string, int) {
	path := args[len(args)-1]
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	cur := ""
	for _, part := range parts {
		cur += "/" + part
		if !f.dirs[cur] {
			f.dirs[cur] = true
			f.mtimes[cur] = f.clock().Unix()
			f.autoCreate(cur)
		}
	}
	return "", 0
}

// autoCreate mirrors configfs: creating an nvmet port or subsystem directory
// makes the kernel populate its standard subdirectories (a port's
// subsystems/ and ana_groups/1, a subsystem's namespaces/ and
// allowed_hosts/). Attribute files appear only once written, which is what
// makes a fresh node's probes read empty.
func (f *fakeNode) autoCreate(path string) {
	rest, ok := strings.CutPrefix(path, agent.NvmetRoot+"/")
	if !ok {
		return
	}
	parts := strings.Split(rest, "/")
	switch {
	case len(parts) == 2 && parts[0] == "ports":
		for _, child := range []string{
			"subsystems", "referrals", "ana_groups", "ana_groups/1",
		} {
			f.dirs[path+"/"+child] = true
		}
	case len(parts) == 2 && parts[0] == "subsystems":
		for _, child := range []string{"namespaces", "allowed_hosts"} {
			f.dirs[path+"/"+child] = true
		}
	}
}

// cmdRmdir models configfs: removing a directory takes its whole subtree
// (attributes and auto-created children) with it.
func (f *fakeNode) cmdRmdir(args []string) (string, int) {
	path := args[len(args)-1]
	if !f.dirs[path] {
		return "", 1
	}
	prefix := path + "/"
	for _, set := range []map[string]bool{f.dirs} {
		for entry := range set {
			if strings.HasPrefix(entry, prefix) {
				delete(set, entry)
			}
		}
	}
	deleteTree(f.mtimes, path)
	for entry := range f.files {
		if strings.HasPrefix(entry, prefix) {
			delete(f.files, entry)
		}
	}
	for entry := range f.links {
		if strings.HasPrefix(entry, prefix) {
			delete(f.links, entry)
		}
	}
	delete(f.dirs, path)
	return "", 0
}

func (f *fakeNode) cmdLn(args []string) (string, int) {
	target, link := args[len(args)-2], args[len(args)-1]
	if _, ok := f.links[link]; ok {
		return "", 1
	}
	// The kernel's ln fails with ENOENT when the link's directory is not
	// there, as a port's subsystems directory is not while the port is
	// absent.
	if !f.dirs[link[:strings.LastIndex(link, "/")]] {
		return "ln: failed to create symbolic link '" + link +
			"': No such file or directory", 1
	}
	f.links[link] = target
	return "", 0
}

// cmdLsblk answers lsblk as the tool does. The agent runs it only for a
// device's number (Dm.DevNo) and reads the disk's size from sysfs
// (sysBlockSize); a size read by lsblk still answers, so one put back shows
// as the child it is in the cost test (TestNodeSweepCostIsLinearInOwnExports)
// rather than as a disk of no size.
func (f *fakeNode) cmdLsblk(args []string) (string, int) {
	path := args[len(args)-1]
	if contains(args, "SIZE") {
		size, ok := f.devSize[path]
		if !ok {
			return "", 32
		}
		return fmt.Sprintf("%d\n", size), 0
	}
	devNo, ok := f.devNo[path]
	if !ok {
		return "", 32
	}
	return devNo + "  \n", 0
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func (f *fakeNode) newDevNo() string {
	f.nextMinor++
	return fmt.Sprintf("253:%d", f.nextMinor)
}

// fakeLogicalBlock is the alignment the fake holds every discard and zero to:
// 4 KiB, coarser than the logical block of any disk the agent takes
// (common.DnLogicalBlockSize, DN3), so a range the agent's arithmetic leaves
// off the 4 KiB grid that DnZeroAlign promises fails here.
const fakeLogicalBlock = 4096

// discardRanges answers OsClient.DiscardRanges, the agent's in-process
// "mark hydrated" discards: one "discard --offset <o> --length <l> <dev>"
// line per range, in order, each kept in the device's discards list, with
// ctx checked before each range and the in-process hooks matching each line
// (inProcessHookErr), so a test can cut a call off part-way.
func (f *fakeNode) discardRanges(
	ctx context.Context,
	path string,
	ranges []common.DiscardRange,
) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, r := range ranges {
		if err := ctx.Err(); err != nil {
			return i, err
		}
		args := fmt.Sprintf("--offset %d --length %d", r.Offset, r.Length)
		line := "discard " + args + " " + path
		f.record("%s", line)
		f.recordTrace(ctx, line)
		// The kernel refuses a range that does not start and end on the
		// device's logical block, so a range the agent's arithmetic leaves
		// misaligned fails here, on fakeLogicalBlock's grid, rather than
		// only on a lab device of coarser blocks.
		if r.Offset%fakeLogicalBlock != 0 || r.Length%fakeLogicalBlock != 0 {
			return i, fmt.Errorf("BLKDISCARD %s offset=%d length=%d: %w",
				path, r.Offset, r.Length, syscall.EINVAL)
		}
		if err := f.inProcessHookErr(line, fmt.Errorf("BLKDISCARD %s: %w",
			path, syscall.EIO)); err != nil {
			return i, err
		}
		if dm, ok := f.dms[strings.TrimPrefix(path, "/dev/mapper/")]; ok {
			dm.discards = append(dm.discards, args)
		}
	}
	return len(ranges), nil
}

func (f *fakeNode) cmdBlkdiscard(args []string) (string, int) {
	dev := args[len(args)-1]
	// The real tool refuses a range that does not start and end on the
	// device's logical block, in these words, so a byte batch the agent's
	// arithmetic leaves misaligned fails here, on fakeLogicalBlock's grid,
	// rather than only on a lab device of coarser blocks.
	for _, flag := range []string{"--offset", "--length"} {
		value := flagValue(args, flag)
		if value == "" {
			continue
		}
		n, err := strconv.ParseUint(value, 10, 64)
		if err != nil || n%fakeLogicalBlock != 0 {
			f.dispatchStderr = fmt.Sprintf(
				"blkdiscard: %s: %s %s is not aligned to sector size %d",
				dev, strings.TrimPrefix(flag, "--"), value, fakeLogicalBlock)
			return "", 1
		}
	}
	// The agent runs `blkdiscard` only to zero (DN9); its hydration
	// discards run in its own process (discardRanges).
	if !contains(args, "--zeroout") {
		f.dispatchStderr = "blkdiscard without --zeroout: the agent " +
			"discards in its own process"
		return "", 1
	}
	if dm, ok := f.dms[strings.TrimPrefix(dev, "/dev/mapper/")]; ok {
		dm.zeroouts = append(dm.zeroouts,
			strings.Join(args[:len(args)-1], " "))
	}
	return "", 0
}

// rebootKernel drops what a reboot of the node drops: every dm device with its
// device number, the nvmet configfs tree below its three top directories,
// and the nvme host connections with their sysfs entries. The disk's blocks
// and the agent's local files stay.
func (f *fakeNode) rebootKernel() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name := range f.dms {
		delete(f.devNo, "/dev/mapper/"+name)
	}
	f.dms = make(map[string]*fakeDm)
	f.conns = make(map[string]*fakeConn)
	keep := map[string]bool{
		agent.NvmetRoot:                 true,
		agent.NvmetRoot + "/subsystems": true,
		agent.NvmetRoot + "/ports":      true,
		agent.NvmetRoot + "/hosts":      true,
	}
	gone := func(path string) bool {
		return (strings.HasPrefix(path, agent.NvmetRoot+"/") && !keep[path]) ||
			strings.HasPrefix(path, "/sys/class/nvme")
	}
	for path := range f.dirs {
		if gone(path) {
			delete(f.dirs, path)
		}
	}
	for path := range f.files {
		if gone(path) {
			delete(f.files, path)
		}
	}
	for path := range f.links {
		if gone(path) {
			delete(f.links, path)
		}
	}
}

// stackSuspended reports whether name, or any dm device its live table maps
// down to the disk, is suspended: a bio that reached a suspended device
// anywhere below a namespace is held there, and the namespace's disable waits
// for it.
func (f *fakeNode) stackSuspended(name string, seen map[string]bool) bool {
	dm := f.dms[name]
	if dm == nil || seen[name] {
		return false
	}
	seen[name] = true
	if dm.suspended {
		return true
	}
	for _, line := range dmTargets(dm.table) {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		for _, field := range fields[3:] {
			for path, devNo := range f.devNo {
				if devNo == field && strings.HasPrefix(path, "/dev/mapper/") &&
					f.stackSuspended(strings.TrimPrefix(path, "/dev/mapper/"),
						seen) {
					return true
				}
			}
		}
	}
	return false
}

// heldBy reports the dm device whose live table still maps path, i.e.
// whoever holds it open — a migration destination's dm-clone over its side's
// dm-linear, say. dm refuses to release a device something above it still
// references.
func (f *fakeNode) heldBy(path string) string {
	devNo := f.devNo[path]
	if devNo == "" {
		return ""
	}
	for name, dm := range f.dms {
		if f.devNo["/dev/mapper/"+name] == devNo {
			continue
		}
		// A waiting table holds the devices it maps open as the live one
		// does.
		for _, line := range dmTargets(dm.table + "\n" + dm.waitingTable()) {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				continue
			}
			for _, field := range fields[3:] {
				if field == devNo {
					return name
				}
			}
		}
	}
	return ""
}

// flagValue returns the value that follows --flag in an argument list.
func flagValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func (f *fakeNode) cmdDmsetup(args []string, stdin string) (string, int) {
	if len(args) == 0 {
		return "", 3
	}
	switch args[0] {
	case "ls":
		// The real tool prints "{name}\t({major}:{minor})" per device and the
		// literal "No devices found" — still exit 0 — on an empty node. It is
		// the root of the sweep's enumeration: what to remove is what exists
		// minus what is wanted, and nothing else on the node can name a
		// device the agent has no plan for.
		names := make([]string, 0, len(f.dms)+len(f.lsGhosts))
		for name := range f.dms {
			names = append(names, name)
		}
		// A listing may name a device that is already gone (lsGhosts).
		names = append(names, f.lsGhosts...)
		if len(names) == 0 {
			return "No devices found\n", 0
		}
		sort.Strings(names)
		var sb strings.Builder
		for _, name := range names {
			fmt.Fprintf(&sb, "%s\t(%s)\n",
				name, f.devNo["/dev/mapper/"+name])
		}
		return sb.String(), 0
	case "info":
		name := args[len(args)-1]
		if name == "name,major,minor,attr" {
			// The whole-node listing (Dm.ListInfo): one line per device,
			// the name, the major, the minor and the attr column.
			return f.dmInfoListing(), 0
		}
		dm, ok := f.dms[name]
		if !ok {
			// The lab's words for a name no device has, the one failure
			// Dm.Info reads as absent.
			f.dispatchStderr = "Device does not exist.\nCommand failed."
			return "", 1
		}
		// The real four-position attr column: live, inactive-table,
		// suspended, read-only/read-write — e.g. "L--w", "L-sw", "L--r",
		// "LIsw".
		attr := []byte("L---")
		if dm.waiting != nil {
			attr[1] = 'I'
		}
		if dm.suspended {
			attr[2] = 's'
		}
		if dm.readsReadOnly() {
			attr[3] = 'r'
		} else {
			attr[3] = 'w'
		}
		// The per-device read with the number (Dm.InfoDevNo): the name, the
		// major, the minor and the attr column, joined by the separator.
		if slices.Contains(args, "name,major,minor,attr") {
			major, minor, _ := strings.Cut(f.devNo["/dev/mapper/"+name], ":")
			return strings.Join(
				[]string{name, major, minor, string(attr)}, "/") + "\n", 0
		}
		return string(attr) + "\n", 0
	case "table":
		if len(args) == 2 && args[1] == "--concise" {
			return f.dmTableListing()
		}
		if len(args) == 3 && args[1] == "--inactive" {
			dm, ok := f.dms[args[2]]
			if !ok {
				return "", 1
			}
			return strings.Join(dmTargets(dm.waitingTable()), "\n") + "\n", 0
		}
		dm, ok := f.dms[args[1]]
		if !ok {
			return "", 1
		}
		return strings.Join(dmTargets(dm.table), "\n") + "\n", 0
	case "status":
		// `dmsetup status [--noflush] <name>`: a dm-clone's first read
		// carries the flag (Dm.CloneStatus, dnagent.md SH17), as does the
		// read of its copies in flight (agent.ApplySkipRanges).
		if len(args) == 3 && args[1] == "--noflush" {
			return f.dmStatus(args[2])
		}
		return f.dmStatus(args[1])
	case "create":
		return f.dmCreate(args, stdin)
	case "reload":
		return f.dmReload(args, stdin)
	case "suspend", "resume":
		dm, ok := f.dms[args[1]]
		if !ok {
			return "", 1
		}
		if args[0] == "resume" && dm.waiting != nil {
			// A resume makes the waiting table live, and the IO the
			// suspend held then goes to it.
			f.goLive(args[1], dm)
		}
		if args[0] == "resume" && dm.suspended {
			f.releasedOnto[args[1]] = append(f.releasedOnto[args[1]], dm.table)
		}
		dm.suspended = args[0] == "suspend"
		return "", 0
	case "clear":
		dm, ok := f.dms[args[1]]
		if !ok {
			return "", 1
		}
		dm.waiting = nil
		return "", 0
	case "remove":
		name := args[1]
		dm, ok := f.dms[name]
		if !ok {
			return "", 1
		}
		if dm.suspended {
			// `dmsetup remove` does not succeed on a suspended device.
			return "", 1
		}
		if holder := f.heldBy("/dev/mapper/" + name); holder != "" {
			// A device another live table still maps is open, and the
			// kernel refuses to remove it (-EBUSY). Modelling this is what
			// makes a teardown that runs out of order fail a test rather
			// than only a real node — and what lets a sweep test express
			// "this device is pinned" at all.
			f.dispatchStderr = "device-mapper: remove ioctl on " + name +
				" failed: Device or resource busy (held by " + holder + ")"
			return "", 1
		}
		delete(f.dms, name)
		path := "/dev/mapper/" + name
		delete(f.devNo, path)
		delete(f.devSize, path)
		return "", 0
	case "message":
		return f.dmMessage(args)
	}
	return "", 3
}

// parseDmCreateArgs accepts both table forms: the single-line --table option
// and the multi-line stdin form dmsetup reads when --table is absent
// (dnagent.md, OS wrappers — `dm.go`, `nvmet.go`, `nvmehost.go`). The stdin
// table is normalized to one space-
// joined line per target, keeping the parsing below single-line.
func parseDmCreateArgs(args []string, stdin string) (string, string, bool) {
	name := args[1]
	table := ""
	readOnly := false
	hasTableFlag := false
	for i := 2; i < len(args); i++ {
		switch args[i] {
		case "--table":
			i++
			table = args[i]
			hasTableFlag = true
		case "--readonly":
			readOnly = true
		}
	}
	if !hasTableFlag {
		table = strings.TrimRight(stdin, "\n")
	}
	return name, table, readOnly
}

// dmInfoListing answers the whole-node `dmsetup info` of Dm.ListInfo: one
// "name/major/minor/attr" line per device, sorted by name, or the tool's
// "No devices found" line on a node with none.
func (f *fakeNode) dmInfoListing() string {
	if len(f.dms) == 0 {
		return "No devices found\n"
	}
	names := make([]string, 0, len(f.dms))
	for name := range f.dms {
		names = append(names, name)
	}
	sort.Strings(names)
	var sb strings.Builder
	for _, name := range names {
		dm := f.dms[name]
		attr := []byte("L---")
		if dm.waiting != nil {
			attr[1] = 'I'
		}
		if dm.suspended {
			attr[2] = 's'
		}
		if dm.readsReadOnly() {
			attr[3] = 'r'
		} else {
			attr[3] = 'w'
		}
		major, minor, _ := strings.Cut(f.devNo["/dev/mapper/"+name], ":")
		fmt.Fprintf(&sb, "%s/%s/%s/%s\n", name, major, minor, attr)
	}
	return sb.String()
}

// dmTableListing answers `dmsetup table --concise`: one record per device,
// "name,uuid,minor,flags" and then one field per live table line, the
// records joined by ";", as the lab's dmsetup prints them.
func (f *fakeNode) dmTableListing() (string, int) {
	if len(f.dms) == 0 {
		return "No devices found\n", 0
	}
	names := make([]string, 0, len(f.dms))
	for name := range f.dms {
		names = append(names, name)
	}
	sort.Strings(names)
	records := make([]string, 0, len(names))
	for _, name := range names {
		dm := f.dms[name]
		_, minor, _ := strings.Cut(f.devNo["/dev/mapper/"+name], ":")
		flags := "rw"
		if dm.readsReadOnly() {
			flags = "ro"
		}
		fields := []string{name, "", minor, flags}
		for _, target := range dmTargets(dm.table) {
			fields = append(fields, target+" ")
		}
		records = append(records, strings.Join(fields, ","))
	}
	return strings.Join(records, ";") + "\n", 0
}

// dmTargets splits a table into its target lines.
func dmTargets(table string) []string {
	var out []string
	for _, line := range strings.Split(table, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

func (f *fakeNode) dmCreate(args []string, stdin string) (string, int) {
	name, table, readOnly := parseDmCreateArgs(args, stdin)
	if table == "" {
		return "", 3
	}
	if _, exists := f.dms[name]; exists {
		return "", 1
	}
	dm := &fakeDm{table: table, readOnly: readOnly}
	applyCloneTable(dm, table)
	f.dms[name] = dm
	path := "/dev/mapper/" + name
	f.devNo[path] = f.newDevNo()
	f.devSize[path] = tableSectors(table) * 512
	return "", 0
}

func (f *fakeNode) dmReload(args []string, stdin string) (string, int) {
	name, table, readOnly := parseDmCreateArgs(args, stdin)
	if table == "" {
		return "", 3
	}
	dm, ok := f.dms[name]
	if !ok {
		return "", 1
	}
	dm.waiting = &fakeTable{table: table, readOnly: readOnly}
	return "", 0
}

// goLive makes the waiting table of dm, the device name, its live one.
func (f *fakeNode) goLive(name string, dm *fakeDm) {
	dm.table, dm.readOnly = dm.waiting.table, dm.waiting.readOnly
	dm.waiting = nil
	applyCloneTable(dm, dm.table)
	f.devSize["/dev/mapper/"+name] = tableSectors(dm.table) * 512
}

// tableSectors is the device's size: the sum of its targets' lengths.
func tableSectors(table string) uint64 {
	var total uint64
	for _, line := range dmTargets(table) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sectors, _ := strconv.ParseUint(fields[1], 10, 64)
		total += sectors
	}
	return total
}

func applyCloneTable(dm *fakeDm, table string) {
	lines := dmTargets(table)
	if len(lines) != 1 {
		return
	}
	fields := strings.Fields(lines[0])
	if len(fields) < 3 || fields[2] != "clone" {
		return
	}
	dm.noHydration = contains(fields, "no_hydration")
	dm.noDiscardPassdown = contains(fields, "no_discard_passdown")
	for i := 0; i+1 < len(fields); i++ {
		value, err := strconv.ParseUint(fields[i+1], 10, 32)
		if err != nil {
			continue
		}
		switch fields[i] {
		case "hydration_threshold":
			dm.threshold = uint32(value)
		case "hydration_batch_size":
			dm.batchSize = uint32(value)
		}
	}
}

func (f *fakeNode) dmMessage(args []string) (string, int) {
	dm, ok := f.dms[args[1]]
	if !ok {
		return "", 1
	}
	message := strings.Join(args[3:], " ")
	switch {
	case message == "enable_hydration":
		dm.noHydration = false
	case message == "disable_hydration":
		dm.noHydration = true
	case strings.HasPrefix(message, "hydration_threshold "):
		value, _ := strconv.ParseUint(strings.Fields(message)[1], 10, 32)
		dm.threshold = uint32(value)
	case strings.HasPrefix(message, "hydration_batch_size "):
		value, _ := strconv.ParseUint(strings.Fields(message)[1], 10, 32)
		dm.batchSize = uint32(value)
	}
	return "", 0
}

// setCloneHydrated sets the hydrated count a dm-clone's status prints,
// capped at its region total.
func (f *fakeNode) setCloneHydrated(name string, count uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cloneHydrated[name] = count
}

func (f *fakeNode) dmStatus(name string) (string, int) {
	dm, ok := f.dms[name]
	if !ok {
		return "", 1
	}
	lines := dmTargets(dm.table)
	if len(lines) == 0 {
		return "", 1
	}
	if len(lines) > 1 {
		// A multi-segment side device: report each line back. dmsetup
		// status and table agree for a linear target.
		var sb strings.Builder
		for _, line := range lines {
			fields := strings.Fields(line)
			if len(fields) < 5 || fields[2] != "linear" {
				return "", 1
			}
			fmt.Fprintf(&sb, "%s %s linear %s %s\n",
				fields[0], fields[1], fields[3], fields[4])
		}
		return sb.String(), 0
	}
	fields := strings.Fields(lines[0])
	if len(fields) < 3 {
		return "", 1
	}
	sectors := fields[1]
	switch fields[2] {
	case "error":
		return fmt.Sprintf("0 %s error\n", sectors), 0
	case "linear":
		return fmt.Sprintf("0 %s linear %s %s\n",
			sectors, fields[3], fields[4]), 0
	case "clone":
		regionSectors := fields[6]
		regions := tableSectors(dm.table)
		region, _ := strconv.ParseUint(regionSectors, 10, 64)
		if region > 0 {
			regions /= region
		}
		// The kernel prints back the features that are still in force, in
		// table order, with a derived count: a dnv dm-clone starts at
		// `2 no_hydration no_discard_passdown` and drops to
		// `1 no_discard_passdown` once hydration is enabled.
		var names []string
		if dm.noHydration {
			names = append(names, "no_hydration")
		}
		if dm.noDiscardPassdown {
			names = append(names, "no_discard_passdown")
		}
		features := strconv.Itoa(len(names))
		if len(names) > 0 {
			features += " " + strings.Join(names, " ")
		}
		if dm.metaMode == common.CloneMetadataFail {
			return fmt.Sprintf("0 %s clone Fail\n", sectors), 0
		}
		mode := ""
		if dm.metaMode != "" {
			mode = " " + dm.metaMode
		}
		hydrated := min(f.cloneHydrated[name], regions)
		return fmt.Sprintf(
			"0 %s clone 8 1/1024 %s %d/%d 0 %s 4 hydration_threshold %d "+
				"hydration_batch_size %d%s\n",
			sectors, regionSectors, hydrated, regions, features,
			dm.threshold, dm.batchSize, mode), 0
	}
	return "", 1
}

func (f *fakeNode) cmdNvme(args []string) (string, int) {
	switch args[0] {
	case "connect":
		return f.nvmeConnect(args)
	case "disconnect":
		return f.nvmeDisconnect(args)
	}
	return "", 3
}

// nvmeConnect attaches one controller. A second connect to an NQN the host
// already holds adds a PATH to the same subsystem rather than a second
// subsystem — the two sides of a migrating leg share one NQN ([D1]) — and
// every index is drawn from a monotonic counter, so a disconnected
// subsystem's /sys/class/nvme-subsystem path is never handed to a later one.
// A connect to a subsystem the kernel kept with no controller
// (dropCtrlsWhileHeld) joins it with a new head, and when lostAfterConnect
// names the NQN it answers success with what it added already gone again.
func (f *fakeNode) nvmeConnect(args []string) (string, int) {
	nqn := flagValue(args, "--nqn")
	if nqn == "" {
		return "", 3
	}
	conn, ok := f.conns[nqn]
	joined := ok && conn.kept
	switch {
	case !ok:
		idx := f.nextSubsys
		f.nextSubsys++
		conn = &fakeConn{
			device: fmt.Sprintf("nvme%dn1", idx),
			state:  "live",
			subsys: fmt.Sprintf("nvme-subsys%d", idx),
			nqn:    nqn,
			idx:    idx,
			head:   1,
		}
		f.conns[nqn] = conn
		f.addSubsysSysfs(conn)
		f.scanNs(conn)
	case conn.kept:
		// The controller joins the subsystem the kernel kept, and the scan
		// adds a NEW head beside the held one, whose instance and device
		// number its holder keeps taken.
		conn.kept = false
		conn.state = "live"
		conn.head++
		conn.device = fmt.Sprintf("nvme%dn%d", conn.idx, conn.head)
		f.scanNs(conn)
	}
	ctrlName := fmt.Sprintf("nvme%d", f.nextCtrl)
	f.nextCtrl++
	ctrl := &fakeCtrl{
		name:    ctrlName,
		trAddr:  flagValue(args, "--traddr"),
		trSvcId: flagValue(args, "--trsvcid"),
		trType:  flagValue(args, "--transport"),
		state:   conn.state,
		pathDev: fmt.Sprintf("nvme%dc%sn%d", conn.idx,
			strings.TrimPrefix(ctrlName, "nvme"), conn.head),
		hostNqn: flagValue(args, "--hostnqn"),
	}
	conn.ctrls = append(conn.ctrls, ctrl)
	f.addCtrlSysfs(conn, ctrl)
	conn.refresh()
	if joined && f.lostAfterConnect[nqn] {
		delete(f.lostAfterConnect, nqn)
		f.dropHeld(conn, false)
	}
	return "", 0
}

// nvmeDisconnect handles both forms. `--nqn` drops every controller of the
// subsystem, leaving each listed when listedAfterDisconnect names the NQN;
// `--device` drops exactly one, which is the only way to retire the dead side
// of a migrating leg without killing the live one (SH20, cnagent.md,
// `NvmeHost.DisconnectDevice`). Neither is idempotent: nvme-cli exits
// non-zero when it finds nothing to disconnect.
func (f *fakeNode) nvmeDisconnect(args []string) (string, int) {
	if nqn := flagValue(args, "--nqn"); nqn != "" {
		conn, ok := f.conns[nqn]
		if !ok {
			return "", 1
		}
		if f.listedAfterDisconnect[nqn] {
			delete(f.listedAfterDisconnect, nqn)
			f.dropHeld(conn, true)
			return "", 0
		}
		for _, ctrl := range append([]*fakeCtrl(nil), conn.ctrls...) {
			f.dropCtrl(conn, ctrl)
		}
		return "", 0
	}
	dev := flagValue(args, "--device")
	if dev == "" {
		return "", 3
	}
	for _, conn := range f.conns {
		for _, ctrl := range conn.ctrls {
			if ctrl.name == dev {
				f.dropCtrl(conn, ctrl)
				return "", 0
			}
		}
	}
	return "", 1
}

// refresh keeps the single-controller field pointing at the first
// controller the subsystem still holds.
func (c *fakeConn) refresh() {
	c.ctrl = ""
	if len(c.ctrls) > 0 {
		c.ctrl = c.ctrls[0].name
	}
}

// addSubsysSysfs materialises the subsystem half of the /sys tree a real
// `nvme connect` creates: the directory keyed by subsysnqn. Its multipath
// namespace node is addNsSysfs's, which the connect runs at once unless the
// test deferred it (nsMisses).
func (f *fakeNode) addSubsysSysfs(conn *fakeConn) {
	subsysDir := "/sys/class/nvme-subsystem/" + conn.subsys
	f.dirs["/sys/class/nvme-subsystem"] = true
	f.dirs["/sys/class/nvme"] = true
	f.dirs[subsysDir] = true
	f.files[subsysDir+"/subsysnqn"] = conn.nqn + "\n"
}

// addNsSysfs is the kernel's namespace scan landing: the multipath namespace
// node under the subsystem directory, and its block device, then its ng
// device beside it, at once or after the listings ngMisses defers it by.
func (f *fakeNode) addNsSysfs(conn *fakeConn) {
	f.dirs["/sys/class/nvme-subsystem/"+conn.subsys+"/"+conn.device] = true
	f.devNo["/dev/"+conn.device] = f.newDevNo()
	if misses := f.ngMisses[conn.nqn]; misses > 0 {
		f.pendingNg["/sys/class/nvme-subsystem/"+conn.subsys] =
			&pendingNs{misses: misses, conn: conn}
		return
	}
	f.addNgSysfs(conn)
}

// addNgSysfs lists a namespace head's ng device beside its node, the last
// step the kernel takes in adding the head.
func (f *fakeNode) addNgSysfs(conn *fakeConn) {
	f.dirs["/sys/class/nvme-subsystem/"+conn.subsys+"/"+
		ngDevOf(conn.device)] = true
}

// ngDevOf is the ng device the kernel adds beside the multipath namespace
// head nsDev: ng<X>n<Y> for nvme<X>n<Y>.
func ngDevOf(nsDev string) string {
	return "ng" + strings.TrimPrefix(nsDev, "nvme")
}

// scanNs is the namespace scan a connect queues: addNsSysfs at once, or after
// the listings nsMisses defers it by.
func (f *fakeNode) scanNs(conn *fakeConn) {
	if misses := f.nsMisses[conn.nqn]; misses > 0 {
		f.pendingNs["/sys/class/nvme-subsystem/"+conn.subsys] =
			&pendingNs{misses: misses, conn: conn}
		return
	}
	f.addNsSysfs(conn)
}

// addCtrlSysfs materialises one controller: its link under the subsystem, its
// own directory with transport, address and state, and the hidden path device
// that is the only place ana_state lives.
func (f *fakeNode) addCtrlSysfs(conn *fakeConn, ctrl *fakeCtrl) {
	subsysDir := "/sys/class/nvme-subsystem/" + conn.subsys
	ctrlDir := "/sys/class/nvme/" + ctrl.name
	f.dirs[subsysDir+"/"+ctrl.name] = true
	f.dirs[ctrlDir] = true
	f.dirs[ctrlDir+"/"+ctrl.pathDev] = true
	f.files[ctrlDir+"/transport"] = ctrl.trType + "\n"
	f.files[ctrlDir+"/address"] = fmt.Sprintf(
		"traddr=%s,trsvcid=%s\n", ctrl.trAddr, ctrl.trSvcId)
	f.files[ctrlDir+"/state"] = ctrl.state + "\n"
	f.files[ctrlDir+"/hostnqn"] = ctrl.hostNqn + "\n"
	f.files[ctrlDir+"/"+ctrl.pathDev+"/ana_state"] = "optimized\n"
}

// dropCtrl removes one controller, and the subsystem's directory with its
// last one, which is what the kernel does while nothing holds the
// subsystem's multipath head open; while something does, it keeps the
// directory with no controller (architecture.md, Teardown by sweep), which
// dropCtrlsWhileHeld models.
func (f *fakeNode) dropCtrl(conn *fakeConn, ctrl *fakeCtrl) {
	subsysDir := "/sys/class/nvme-subsystem/" + conn.subsys
	ctrlDir := "/sys/class/nvme/" + ctrl.name
	delete(f.dirs, subsysDir+"/"+ctrl.name)
	deleteTree(f.dirs, ctrlDir)
	deleteTree(f.files, ctrlDir)
	var kept []*fakeCtrl
	for _, held := range conn.ctrls {
		if held != ctrl {
			kept = append(kept, held)
		}
	}
	conn.ctrls = kept
	conn.refresh()
	if len(kept) > 0 {
		return
	}
	f.dropSubsysSysfs(conn)
	delete(f.devNo, "/dev/"+conn.device)
	delete(f.conns, conn.nqn)
}

// dropCtrlsWhileHeld is the kernel deleting every controller of a subsystem
// whose multipath head something holds open, as a migration destination's
// dm-clone holds its source's — after a reconnect the target refused with
// DNR, say: the controllers and the head's namespace node, its /dev node
// included, go; the subsystem's directory and its subsysnqn stay. With
// listed, the subsystem still lists each deleted controller, as the kernel
// does until the last reference to it drops, with nothing of it left to
// read. The next connect to the NQN joins that subsystem with a new head
// (nvmeConnect). It returns the device number the dropped node had, "" when
// there was none.
func (f *fakeNode) dropCtrlsWhileHeld(nqn string, listed bool) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	conn, ok := f.conns[nqn]
	if !ok || conn.kept {
		return ""
	}
	return f.dropHeld(conn, listed)
}

// dropHeld is dropCtrlsWhileHeld for a connection already looked up, with
// f.mu held.
func (f *fakeNode) dropHeld(conn *fakeConn, listed bool) string {
	subsysDir := "/sys/class/nvme-subsystem/" + conn.subsys
	for _, ctrl := range conn.ctrls {
		ctrlDir := "/sys/class/nvme/" + ctrl.name
		if !listed {
			delete(f.dirs, subsysDir+"/"+ctrl.name)
		}
		deleteTree(f.dirs, ctrlDir)
		deleteTree(f.files, ctrlDir)
	}
	conn.ctrls = nil
	conn.refresh()
	conn.kept = true
	delete(f.pendingNs, subsysDir)
	delete(f.pendingNg, subsysDir)
	delete(f.dirs, subsysDir+"/"+conn.device)
	delete(f.dirs, subsysDir+"/"+ngDevOf(conn.device))
	devNo := f.devNo["/dev/"+conn.device]
	delete(f.devNo, "/dev/"+conn.device)
	return devNo
}

func (f *fakeNode) dropSubsysSysfs(conn *fakeConn) {
	subsysDir := "/sys/class/nvme-subsystem/" + conn.subsys
	deleteTree(f.dirs, subsysDir)
	deleteTree(f.files, subsysDir)
	delete(f.pendingNs, subsysDir)
	delete(f.pendingNg, subsysDir)
}

// deleteTree drops root and everything under it from a path-keyed map.
func deleteTree[V any](set map[string]V, root string) {
	for path := range set {
		if path == root || strings.HasPrefix(path, root+"/") {
			delete(set, path)
		}
	}
}

// setConnState re-stamps a live connection's controller state, so a test can
// make a path dead without disconnecting it. Every path of the subsystem
// moves together; a single path is aged by dropping its controller.
func (f *fakeNode) setConnState(nqn, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	conn, ok := f.conns[nqn]
	if !ok {
		return
	}
	conn.state = state
	for _, ctrl := range conn.ctrls {
		ctrl.state = state
		f.files["/sys/class/nvme/"+ctrl.name+"/state"] = state + "\n"
	}
}
