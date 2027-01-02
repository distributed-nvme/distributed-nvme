package csi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/distributed-nvme/distributed-nvme/common"
)

// fakeNode is the node plugin's scripted node (csi.md, Integration test
// plan): a fake OS client over an in-memory sysfs, mount table, by-id
// directory and command table. nvme-cli's commands move controllers and
// links in the maps; the mount tools move the mount table.
type fakeNode struct {
	mu       sync.Mutex
	files    map[string]string     // ReadFile answers beyond sysfs and mountinfo
	dirs     map[string]bool       // directories mkdir made
	ctrls    map[string]ctrl       // controller name -> controller
	nextCtrl int                   // next controller number
	links    map[string]bool       // by-id links present (ReadDevNo answers)
	uuidOf   map[string]string     // subsystem NQN -> namespace uuid, for the link
	mounts   []mountEntry          // the mount table
	fsOf     map[string]string     // blkid's answer per device
	ptOf     map[string]string     // blkid's partition table per device
	blkidErr map[string]string     // blkid's complaint per device it cannot read
	logs     map[string][]logEntry // discovery log per cdc endpoint
	logFail  map[string]bool       // cdcs whose log read fails
	noSelf   map[string]bool       // cdcs whose log lacks the cdc's own record
	emptyLog map[string]bool       // cdcs whose log is an empty list
	lossTmo  map[string]string     // controller name -> ctrl_loss_tmo; "off" when unset
	discFail map[string]bool       // cdcs a discovery connect fails to
	refuse   map[string]int        // endpoint -> connects still refused
	noNs     map[string]bool       // endpoints whose paths show no namespace yet
	sizes    map[string]uint64     // blockdev --getsize64 per device
	startOf  map[string][]byte     // a device's first bytes; zeros after them
	readErr  map[string]error      // the direct read of a device fails
	reads    []string              // every direct read, "<path> <offset> <length>"
	mountErr bool                  // a mount of a device fails
	calls    []string              // every command, joined
	statLine string                // stat -f's answer
	// optimized, when set, is the one endpoint whose path makes the
	// device link appear, as the path to the primary does.
	optimized string
	// connectErr makes every connect to an endpoint fail with nvme-cli's
	// message, whatever the node holds.
	connectErr map[string]string
	// remountFail is how many read-only remounts still fail.
	remountFail int
	// readFail makes ReadFile of a path fail with an error that is not
	// "not there"; writeFail makes WriteFileDirect of a path fail.
	readFail  map[string]error
	writeFail map[string]error
	// disconnectFail makes the disconnect of a controller fail, by name,
	// and leaves the controller in place.
	disconnectFail map[string]bool
	// deadlines holds, for every nvme command, the call and how long its
	// ctx had left, or "none" for a ctx without a deadline.
	deadlines []string
	// onCommand, when set, runs before every command, outside the lock,
	// so a test can act in the middle of an operation.
	onCommand func(name string, args []string)
}

const (
	fakeCdcA = "10.0.0.78:18030"
	fakeCdcB = "10.0.0.79:18030"
	fakeCn0  = "10.0.0.125:4300"
	fakeCn1  = "10.0.0.229:4300"
	fakeCn2  = "10.0.0.77:4300"
)

func newFakeNode() *fakeNode {
	f := &fakeNode{
		files: map[string]string{
			DefaultHostNqnPath: testNodeA + "\n",
			DefaultHostIdPath:  "1a788e0a-02bd-4ae9-9a4b-e4aad8b04c26\n",
			// A kernel the node plugin serves on (csi.md CSI13).
			multipathParam: "Y\n",
			fabricsDevice:  "10:122\n",
		},
		dirs:     map[string]bool{nvmeCoreModule: true},
		ctrls:    map[string]ctrl{},
		links:    map[string]bool{},
		uuidOf:   map[string]string{},
		fsOf:     map[string]string{},
		ptOf:     map[string]string{},
		blkidErr: map[string]string{},
		logs:     map[string][]logEntry{},
		logFail:  map[string]bool{},
		noSelf:   map[string]bool{},
		emptyLog: map[string]bool{},
		lossTmo:  map[string]string{},
		discFail: map[string]bool{},
		refuse:   map[string]int{},
		noNs:     map[string]bool{},
		sizes:    map[string]uint64{},
		startOf:  map[string][]byte{},
		readErr:  map[string]error{},
		statLine: "4096 1000 500 400 100 50",

		connectErr:     map[string]string{},
		readFail:       map[string]error{},
		writeFail:      map[string]error{},
		disconnectFail: map[string]bool{},
	}
	return f
}

// addCtrl plants a controller under the node's host NQN; a path to a
// subsystem with a known uuid also makes the device link appear, as a live
// optimized path does.
func (f *fakeNode) addCtrl(subNqn string, ep endpoint) string {
	return f.addCtrlAs(subNqn, ep, testNodeA)
}

// addCtrlAs plants a controller made under a given host NQN.
func (f *fakeNode) addCtrlAs(subNqn string, ep endpoint, hostNqn string) string {
	name := fmt.Sprintf("nvme%d", f.nextCtrl)
	f.nextCtrl++
	f.ctrls[name] = ctrl{name: name, subNqn: subNqn, trAddr: ep.trAddr,
		trSvcId: ep.trSvcId, state: "live", hostNqn: hostNqn}
	if uuid, ok := f.uuidOf[subNqn]; ok && (f.optimized == "" || f.optimized == ep.String()) {
		f.links[devicePath(uuid)] = true
	}
	return name
}

// dropCtrl removes a controller; the last path of a subsystem takes the
// device link with it.
func (f *fakeNode) dropCtrl(name string) {
	c, ok := f.ctrls[name]
	if !ok {
		return
	}
	delete(f.ctrls, name)
	for _, other := range f.ctrls {
		if other.subNqn == c.subNqn {
			return
		}
	}
	if uuid, ok := f.uuidOf[c.subNqn]; ok {
		delete(f.links, devicePath(uuid))
	}
}

func (f *fakeNode) ctrlNames() []string {
	names := make([]string, 0, len(f.ctrls))
	for name := range f.ctrls {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// paths lists the endpoints the node holds a path to for a subsystem.
func (f *fakeNode) paths(subNqn string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.ctrls {
		if c.subNqn == subNqn {
			out = append(out, c.key())
		}
	}
	sort.Strings(out)
	return out
}

func (f *fakeNode) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeNode) mounted(target string) *mountEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.mounts {
		if f.mounts[i].target == target {
			return &f.mounts[i]
		}
	}
	return nil
}

func notExist(path string) error {
	return fmt.Errorf("%s: %w", path, fs.ErrNotExist)
}

// argument reads the value after a flag in an argument list.
func argument(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func (f *fakeNode) client() common.OsClient {
	return &common.FakeOsClient{
		RunCommandFn: f.runCommand,
		ReadFileFn: func(ctx context.Context, path string) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if err := f.readFail[path]; err != nil {
				return "", err
			}
			if path == mountInfoPath {
				var b strings.Builder
				for i, m := range f.mounts {
					opts := "rw,relatime"
					if m.readOnly {
						opts = "ro,relatime"
					}
					fmt.Fprintf(&b, "%d 1 0:1 / %s %s - %s %s rw\n", 100+i,
						m.target, opts, m.fsType, m.source)
				}
				return b.String(), nil
			}
			if strings.HasPrefix(path, sysClassNvme+"/") {
				rest := strings.TrimPrefix(path, sysClassNvme+"/")
				name, attr, _ := strings.Cut(rest, "/")
				c, ok := f.ctrls[name]
				if !ok {
					return "", notExist(path)
				}
				switch attr {
				case "subsysnqn":
					return c.subNqn + "\n", nil
				case "address":
					return "traddr=" + c.trAddr + ",trsvcid=" + c.trSvcId +
						",src_addr=10.0.0.193\n", nil
				case "state":
					return c.state + "\n", nil
				case "hostnqn":
					if c.hostNqn != "" {
						return c.hostNqn + "\n", nil
					}
				case "ctrl_loss_tmo":
					if tmo := f.lossTmo[name]; tmo != "" {
						return tmo + "\n", nil
					}
					return lossTmoOff + "\n", nil
				}
				return "", notExist(path)
			}
			if data, ok := f.files[path]; ok {
				return data, nil
			}
			return "", notExist(path)
		},
		ReadDirFn: func(ctx context.Context, path string) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if path == sysClassNvme {
				return f.ctrlNames(), nil
			}
			if name, ok := strings.CutPrefix(path, sysClassNvme+"/"); ok {
				c, ok := f.ctrls[name]
				if !ok {
					return nil, notExist(path)
				}
				entries := []string{"address", "state", "subsysnqn"}
				// A path of a volume's subsystem shows its namespace once
				// the kernel's scan has run, which noNs holds back.
				if _, vol := f.uuidOf[c.subNqn]; vol && !f.noNs[c.key()] {
					entries = append(entries,
						"nvme0c"+strings.TrimPrefix(name, "nvme")+"n1")
				}
				return entries, nil
			}
			if f.dirs[path] {
				return nil, nil
			}
			if _, ok := f.files[path]; ok {
				return nil, errors.New("not a directory")
			}
			return nil, notExist(path)
		},
		ReadDevNoFn: func(ctx context.Context, path string) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.links[path] {
				return "259:1", nil
			}
			return "", notExist(path)
		},
		WriteFileFn: func(ctx context.Context, path string, data string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.dirs[path] {
				return errors.New("is a directory")
			}
			// sysfs lets no file be created, so the atomic replace fails
			// there, as the real client's does.
			if strings.HasPrefix(path, sysClassNvme+"/") {
				return fmt.Errorf("create temp file next to %s: %w", path,
					fs.ErrPermission)
			}
			f.files[path] = data
			return nil
		},
		// A controller's ctrl_loss_tmo takes a negative number as no limit,
		// as the kernel's does; writeFail makes a write fail.
		WriteFileDirectFn: func(ctx context.Context, path string, data string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			rest, ok := strings.CutPrefix(path, sysClassNvme+"/")
			if !ok {
				return notExist(path)
			}
			name, attr, _ := strings.Cut(rest, "/")
			if _, ok := f.ctrls[name]; !ok || attr != "ctrl_loss_tmo" {
				return notExist(path)
			}
			if err := f.writeFail[path]; err != nil {
				return err
			}
			if strings.HasPrefix(data, "-") {
				f.lossTmo[name] = lossTmoOff
			} else {
				f.lossTmo[name] = data
			}
			return nil
		},
		// A direct read answers what the device holds: startOf's bytes,
		// zeros after them, and a short read past the device's size is an
		// error, as ReadBlockDirectAt's is.
		ReadBlockDirectFn: func(ctx context.Context, path string, offset uint64,
			length uint64) ([]byte, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.reads = append(f.reads, fmt.Sprintf("%s %d %d", path, offset, length))
			if err := f.readErr[path]; err != nil {
				return nil, err
			}
			if offset+length > f.sizes[path] {
				return nil, fmt.Errorf("read block direct: %s: short read", path)
			}
			data := make([]byte, length)
			if start := f.startOf[path]; uint64(len(start)) > offset {
				copy(data, start[offset:])
			}
			return data, nil
		},
	}
}

// runCommand is the command table.
func (f *fakeNode) runCommand(
	ctx context.Context, name string, args []string, stdin string,
) (string, string, int, error) {
	if f.onCommand != nil {
		f.onCommand(name, args)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	fail := func(code int, msg string) (string, string, int, error) {
		return "", msg, code, fmt.Errorf("exit %d", code)
	}
	switch name {
	case nvmeBin:
		left := "none"
		if d, ok := ctx.Deadline(); ok {
			left = time.Until(d).String()
		}
		f.deadlines = append(f.deadlines, strings.Join(args, " ")+" | "+left)
		switch args[0] {
		case "connect":
			ep := endpoint{trAddr: argument(args, "-a"), trSvcId: argument(args, "-s")}
			if argument(args, "--hostnqn") != testNodeA || argument(args, "--hostid") == "" {
				return fail(1, "the connect carries no node identity")
			}
			if msg := f.connectErr[ep.String()]; msg != "" {
				return fail(1, msg)
			}
			if f.refuse[ep.String()] > 0 {
				f.refuse[ep.String()]--
				return fail(1, "Failed to write to /dev/nvme-fabrics: Connection refused")
			}
			nqn := argument(args, "-n")
			for _, c := range f.ctrls {
				if c.subNqn == nqn && c.key() == ep.String() {
					return fail(1, "already connected")
				}
			}
			f.addCtrl(nqn, ep)
			return "", "", 0, nil
		case "discover":
			if dev := argument(args, "-d"); dev != "" {
				c, ok := f.ctrls[dev]
				if !ok {
					return fail(1, "no such device")
				}
				if f.logFail[c.key()] {
					return fail(1, "discovery failed")
				}
				if f.emptyLog[c.key()] {
					return `{"device":"` + dev + `","genctr":1,"records":[]}`, "", 0, nil
				}
				var records []map[string]string
				// A dnv cdc lists itself first (cdc.md DS12).
				if !f.noSelf[c.key()] {
					records = append(records, map[string]string{
						"trtype": "tcp", "adrfam": "ipv4",
						"subtype": "current discovery subsystem",
						"trsvcid": c.trSvcId, "traddr": c.trAddr,
						"subnqn": common.NvmeDiscoveryNqn,
					})
				}
				for _, e := range f.logs[c.key()] {
					records = append(records, map[string]string{
						"trtype": "tcp", "adrfam": "ipv4", "subtype": "nvme subsystem",
						"trsvcid": e.ep.trSvcId, "traddr": e.ep.trAddr, "subnqn": e.subNqn,
					})
				}
				records = append(records, map[string]string{
					"trtype": "tcp", "subtype": "discovery subsystem referral",
					"trsvcid": "8009", "traddr": "10.0.0.1",
					"subnqn": common.NvmeDiscoveryNqn,
				})
				doc, _ := json.Marshal(map[string]any{"device": dev, "records": records})
				return string(doc), "", 0, nil
			}
			ep := endpoint{trAddr: argument(args, "-a"), trSvcId: argument(args, "-s")}
			if f.discFail[ep.String()] {
				return fail(1, "Failed to write to /dev/nvme-fabrics: Connection refused")
			}
			f.addCtrlAs(common.NvmeDiscoveryNqn, ep, argument(args, "--hostnqn"))
			return "", "", 0, nil
		case "disconnect":
			if dev := argument(args, "-d"); dev != "" {
				if f.disconnectFail[dev] {
					return fail(1, "signal: terminated")
				}
				f.dropCtrl(dev)
				return "", "", 0, nil
			}
			nqn := argument(args, "-n")
			for _, name := range f.ctrlNames() {
				if f.ctrls[name].subNqn == nqn {
					f.dropCtrl(name)
				}
			}
			return "", "", 0, nil
		}
	case "blkid":
		dev := args[len(args)-1]
		if msg := f.blkidErr[dev]; msg != "" {
			return fail(2, msg)
		}
		var out string
		if fs := f.fsOf[dev]; fs != "" {
			out += "TYPE=" + fs + "\n"
		}
		if pt := f.ptOf[dev]; pt != "" {
			out += "PTTYPE=" + pt + "\n"
		}
		if out == "" {
			return fail(2, "")
		}
		return "DEVNAME=" + dev + "\n" + out, "", 0, nil
	case "mkfs.ext4", "mkfs.xfs":
		f.fsOf[args[len(args)-1]] = strings.TrimPrefix(name, "mkfs.")
		return "", "", 0, nil
	case "mkdir":
		f.dirs[args[len(args)-1]] = true
		return "", "", 0, nil
	case "mount":
		switch {
		case args[0] == "--bind":
			// A bind mount takes the source mount's read-only flag.
			bind := mountEntry{target: args[2], source: args[1], fsType: "bind"}
			for _, m := range f.mounts {
				if m.target == args[1] {
					bind.readOnly = m.readOnly
				}
			}
			f.mounts = append(f.mounts, bind)
		case args[0] == "-o" && strings.HasPrefix(args[1], "remount"):
			if f.remountFail > 0 {
				f.remountFail--
				return fail(32, "mount: "+args[2]+": cannot remount read-only")
			}
			for i := len(f.mounts) - 1; i >= 0; i-- {
				if f.mounts[i].target == args[2] {
					f.mounts[i].readOnly = strings.HasSuffix(args[1], ",ro")
					break
				}
			}
		case f.mountErr:
			return fail(32, "mount: wrong fs type, bad option")
		default:
			f.mounts = append(f.mounts, mountEntry{
				target: args[len(args)-1], source: args[len(args)-2],
				fsType:   argument(args, "-t"),
				readOnly: slices.Contains(strings.Split(argument(args, "-o"), ","), "ro"),
			})
		}
		return "", "", 0, nil
	case "umount":
		for i, m := range f.mounts {
			if m.target == args[0] {
				f.mounts = append(f.mounts[:i], f.mounts[i+1:]...)
				return "", "", 0, nil
			}
		}
		return fail(32, "not mounted")
	case "rmdir":
		delete(f.dirs, args[0])
		return "", "", 0, nil
	case "rm":
		delete(f.files, args[len(args)-1])
		return "", "", 0, nil
	case "stat":
		return f.statLine + "\n", "", 0, nil
	case "blockdev":
		return fmt.Sprintf("%d\n", f.sizes[args[len(args)-1]]), "", 0, nil
	}
	return fail(127, "unknown command "+name)
}

// newTestNode builds a node plugin over a fake node whose cdc, the one its
// configuration names, lists the test volume on two cntlrs.
func newTestNode(t *testing.T) (*node, *fakeNode) {
	t.Helper()
	f := newFakeNode()
	nqn := subsystemNqnOf(testVolume)
	uuid := namespaceUuidOf(testVolume)
	f.uuidOf[nqn] = uuid
	f.logs[fakeCdcA] = []logEntry{
		{subNqn: nqn, ep: mustEndpoint(fakeCn0)},
		{subNqn: nqn, ep: mustEndpoint(fakeCn1)},
	}
	f.sizes[devicePath(uuid)] = 10 << 30
	oc := f.client()
	id, err := readIdentity(t.Context(), oc, DefaultHostNqnPath, DefaultHostIdPath)
	if err != nil {
		t.Fatal(err)
	}
	host := &nvmeHost{oc: oc, id: id}
	n := &node{
		id:         id,
		host:       host,
		follow:     newFollower(host, time.Hour, []endpoint{mustEndpoint(fakeCdcA)}),
		mnt:        &mounter{oc: oc},
		deviceWait: 3 * time.Second,
	}
	return n, f
}

// syncDrained runs one follower sync and waits for the path drops it began,
// which run outside the follower's lock.
func syncDrained(ctx context.Context, n *node) error {
	err := n.follow.sync(ctx)
	if werr := n.follow.waitDrops(ctx, ""); werr != nil {
		return werr
	}
	return err
}

func mustEndpoint(s string) endpoint {
	ep, err := parseEndpoint(s)
	if err != nil {
		panic(err)
	}
	return ep
}

// stageReq is the stage of the test volume, made by the driver: its
// context carries the mark CreateVolume writes for a filesystem volume.
func stageReq(cap *csi.VolumeCapability) *csi.NodeStageVolumeRequest {
	return &csi.NodeStageVolumeRequest{
		VolumeId:          fakeClusterOne + "/" + testVolume,
		StagingTargetPath: "/var/lib/kubelet/plugins/kubernetes.io/csi/staging/" + testVolume,
		VolumeCapability:  cap,
		VolumeContext: map[string]string{
			ctxNqn:       subsystemNqnOf(testVolume),
			ctxUuid:      namespaceUuidOf(testVolume),
			ctxMayFormat: ctxMayFormatYes,
		},
		PublishContext: map[string]string{
			ctxNqn:  subsystemNqnOf(testVolume),
			ctxUuid: namespaceUuidOf(testVolume),
			ctxCdc:  fakeCdcA,
		},
	}
}

// TestReadIdentity pins csi.md CSI13: both files present and well-formed,
// or no start.
func TestReadIdentity(t *testing.T) {
	ctx := t.Context()
	f := newFakeNode()
	id, err := readIdentity(ctx, f.client(), DefaultHostNqnPath, DefaultHostIdPath)
	if err != nil || id.hostNqn != testNodeA || id.hostId == "" {
		t.Fatalf("readIdentity = %+v, %v", id, err)
	}
	delete(f.files, DefaultHostIdPath)
	if _, err := readIdentity(ctx, f.client(), DefaultHostNqnPath, DefaultHostIdPath); err == nil ||
		!strings.Contains(err.Error(), DefaultHostIdPath) {
		t.Errorf("a missing host id file: %v", err)
	}
	f.files[DefaultHostIdPath] = "\n"
	if _, err := readIdentity(ctx, f.client(), DefaultHostNqnPath, DefaultHostIdPath); err == nil ||
		!strings.Contains(err.Error(), "empty") {
		t.Errorf("an empty host id file: %v", err)
	}
	f.files[DefaultHostIdPath] = "x"
	f.files[DefaultHostNqnPath] = "not-an-nqn"
	// Each refusal names the file and both fixes: the identity the node's
	// connections carry, and the commands that generate a new pair.
	if _, err := readIdentity(ctx, f.client(), DefaultHostNqnPath, DefaultHostIdPath); err == nil ||
		!strings.Contains(err.Error(), "host NQN") ||
		!strings.Contains(err.Error(), DefaultHostNqnPath) ||
		!strings.Contains(err.Error(), "/sys/class/nvme/nvme*/hostnqn") ||
		!strings.Contains(err.Error(), "nvme gen-hostnqn") ||
		!strings.Contains(err.Error(), "uuidgen") {
		t.Errorf("a host NQN file without an NQN: %v", err)
	}
}

// TestNodeStageMountsAFilesystemVolume pins csi.md CSI14 and CSI17: the
// discovery connection, a path to each listed cntlr, the wait for the
// link, the format of a blank device, the mount, and a repeat that does
// nothing twice.
func TestNodeStageMountsAFilesystemVolume(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	req := stageReq(mountCap(fsExt4, rwo))
	_, err := n.NodeStageVolume(ctx, req)
	wantCode(t, err, codes.OK, "stage")
	nqn := subsystemNqnOf(testVolume)
	if got := f.paths(nqn); strings.Join(got, " ") != fakeCn0+" "+fakeCn1 {
		t.Errorf("paths %v, want both cntlrs", got)
	}
	if got := f.paths(common.NvmeDiscoveryNqn); strings.Join(got, " ") != fakeCdcA {
		t.Errorf("discovery connections %v, want the cdc", got)
	}
	if f.count("mkfs.ext4") != 1 {
		t.Errorf("mkfs.ext4 ran %d times, want 1", f.count("mkfs.ext4"))
	}
	m := f.mounted(req.GetStagingTargetPath())
	if m == nil || m.fsType != fsExt4 || m.source != devicePath(namespaceUuidOf(testVolume)) {
		t.Errorf("staging mount %+v", m)
	}
	connects := f.count(nvmeBin + " connect")
	_, err = n.NodeStageVolume(ctx, req)
	wantCode(t, err, codes.OK, "stage again")
	if f.count("mkfs.ext4") != 1 || f.count("mount") != 1 || f.count(nvmeBin+" connect") != connects {
		t.Errorf("the repeat did work twice: %v", f.calls)
	}
}

// TestNodeStageRetriesARefusedConnect pins the retry of csi.md CSI14: a
// cntlr that has not built the subsystem refuses the connect, and the
// stage tries again within its wait.
func TestNodeStageRetriesARefusedConnect(t *testing.T) {
	n, f := newTestNode(t)
	f.refuse[fakeCn0] = 1
	f.refuse[fakeCn1] = 1
	_, err := n.NodeStageVolume(t.Context(), stageReq(blockCap(rwo)))
	wantCode(t, err, codes.OK, "stage with a refused first connect")
	if got := f.paths(subsystemNqnOf(testVolume)); len(got) != 2 {
		t.Errorf("paths %v, want both cntlrs after the retry", got)
	}
	if f.count("mkfs") != 0 || f.count("mount") != 0 {
		t.Errorf("a block volume was formatted or mounted: %v", f.calls)
	}
}

// TestNodeStageRefuses pins the stage's refusals.
func TestNodeStageRefuses(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	noId := stageReq(mountCap(fsExt4, rwo))
	noId.VolumeId = ""
	_, err := n.NodeStageVolume(ctx, noId)
	wantCode(t, err, codes.InvalidArgument, "no volume id")
	noPath := stageReq(mountCap(fsExt4, rwo))
	noPath.StagingTargetPath = ""
	_, err = n.NodeStageVolume(ctx, noPath)
	wantCode(t, err, codes.InvalidArgument, "no staging path")
	noCap := stageReq(nil)
	_, err = n.NodeStageVolume(ctx, noCap)
	wantCode(t, err, codes.InvalidArgument, "no capability")
	_, err = n.NodeStageVolume(ctx, stageReq(mountCap(fsExt4,
		csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER)))
	wantCode(t, err, codes.FailedPrecondition, "a multi-node mode")
	noNqn := stageReq(mountCap(fsExt4, rwo))
	noNqn.PublishContext = map[string]string{ctxUuid: "y", ctxCdc: fakeCdcA}
	_, err = n.NodeStageVolume(ctx, noNqn)
	wantCode(t, err, codes.InvalidArgument, "no subsystem NQN")
	// The device carries another filesystem: never reformatted.
	f.fsOf[devicePath(namespaceUuidOf(testVolume))] = fsXfs
	_, err = n.NodeStageVolume(ctx, stageReq(mountCap(fsExt4, rwo)))
	wantCode(t, err, codes.FailedPrecondition, "a device with another filesystem")
	if f.count("mkfs") != 0 {
		t.Error("a device with a filesystem was reformatted")
	}
	// blkid cannot open the device: no answer, so no format.
	f.blkidErr[devicePath(namespaceUuidOf(testVolume))] = "error: " +
		devicePath(namespaceUuidOf(testVolume)) + ": Input/output error"
	_, err = n.NodeStageVolume(ctx, stageReq(mountCap(fsExt4, rwo)))
	wantCode(t, err, codes.Internal, "a device blkid cannot open")
	if f.count("mkfs") != 0 {
		t.Error("a device blkid could not open was formatted")
	}
	f.blkidErr = map[string]string{}
	// The device carries a partition table and no filesystem: not blank.
	f.fsOf[devicePath(namespaceUuidOf(testVolume))] = ""
	f.ptOf[devicePath(namespaceUuidOf(testVolume))] = "gpt"
	_, err = n.NodeStageVolume(ctx, stageReq(mountCap(fsExt4, rwo)))
	wantCode(t, err, codes.FailedPrecondition, "a device with a partition table")
	if f.count("mkfs") != 0 {
		t.Error("a device with a partition table was formatted")
	}
	// No cdc lists the volume: the link never comes.
	f.logs[fakeCdcA] = nil
	other := stageReq(mountCap(fsExt4, rwo))
	other.VolumeId = fakeClusterOne + "/pvc-other"
	other.PublishContext[ctxNqn] = subsystemNqnOf("pvc-other")
	other.PublishContext[ctxUuid] = namespaceUuidOf("pvc-other")
	n.deviceWait = time.Second
	_, err = n.NodeStageVolume(ctx, other)
	wantCode(t, err, codes.Unavailable, "a volume no cdc lists")
}

// TestNodeStageFormatsOnlyAVolumeTheDriverMade pins csi.md CSI17's mark: a
// blank device of a volume whose context lacks the driver's may-format mark,
// as a volume record written by hand, is refused FAILED_PRECONDITION with
// the way to write the record again with the mark, and nothing past blkid's
// probe is read and nothing formatted; one whose
// device carries the volume's filesystem already mounts without the mark.
func TestNodeStageFormatsOnlyAVolumeTheDriverMade(t *testing.T) {
	n, f := newTestNode(t)
	req := stageReq(mountCap(fsExt4, rwo))
	delete(req.VolumeContext, ctxMayFormat)
	_, err := n.NodeStageVolume(t.Context(), req)
	wantCode(t, err, codes.FailedPrecondition, "stage of an unmarked volume")
	for _, want := range []string{ctxMayFormat, "volumeAttributes",
		"will not format"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal %q does not name %q", err, want)
		}
	}
	if f.count("mkfs.ext4") != 0 || len(f.reads) != 0 {
		t.Errorf("an unmarked volume was read or formatted: %v, %v", f.calls,
			f.reads)
	}
	// A final code: the stage is forgotten, its paths with it (CSI16).
	if got := f.paths(subsystemNqnOf(testVolume)); len(got) != 0 {
		t.Errorf("paths %v after the refusal, want none", got)
	}

	n, f = newTestNode(t)
	f.fsOf[devicePath(namespaceUuidOf(testVolume))] = fsExt4
	_, err = n.NodeStageVolume(t.Context(), req)
	wantCode(t, err, codes.OK, "stage of an unmarked volume with a filesystem")
	if f.count("mkfs.ext4") != 0 ||
		f.mounted(req.GetStagingTargetPath()) == nil {
		t.Errorf("the volume with a filesystem was formatted or not mounted: "+
			"%v", f.calls)
	}
}

// TestNodeStageFormatsADeviceWhoseStartIsZero pins csi.md CSI17's proof of
// a blank device: blkid finds nothing, and the first MiB of the device, read
// past the page cache, is all zero, so the device is formatted.
func TestNodeStageFormatsADeviceWhoseStartIsZero(t *testing.T) {
	n, f := newTestNode(t)
	dev := devicePath(namespaceUuidOf(testVolume))
	_, err := n.NodeStageVolume(t.Context(), stageReq(mountCap(fsExt4, rwo)))
	wantCode(t, err, codes.OK, "stage of a device whose start is zero")
	if f.count("mkfs.ext4") != 1 {
		t.Errorf("mkfs.ext4 ran %d times, want 1", f.count("mkfs.ext4"))
	}
	if want := dev + " 0 1048576"; strings.Join(f.reads, ";") != want {
		t.Errorf("direct reads %q, want %q: the first MiB, before the format",
			f.reads, want)
	}
}

// TestNodeStageReadsASmallDeviceWhole pins the size of CSI17's read: a
// device smaller than a MiB is read whole, in whole 4 KiB blocks, since a
// direct read past its end fails.
func TestNodeStageReadsASmallDeviceWhole(t *testing.T) {
	n, f := newTestNode(t)
	dev := devicePath(namespaceUuidOf(testVolume))
	f.sizes[dev] = 512<<10 + 100
	_, err := n.NodeStageVolume(t.Context(), stageReq(mountCap(fsExt4, rwo)))
	wantCode(t, err, codes.OK, "stage of a small device")
	if want := dev + " 0 524288"; strings.Join(f.reads, ";") != want {
		t.Errorf("direct reads %q, want %q", f.reads, want)
	}
	if f.count("mkfs.ext4") != 1 {
		t.Errorf("mkfs.ext4 ran %d times, want 1", f.count("mkfs.ext4"))
	}
}

// TestNodeStageRefusesAFailedStartRead pins CSI17's answer to a read of the
// device's start that fails: no format, and UNAVAILABLE, so the kubelet
// stages the volume again and the follower keeps its paths (CSI16); the
// next stage whose read works formats the device.
func TestNodeStageRefusesAFailedStartRead(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	dev := devicePath(namespaceUuidOf(testVolume))
	nqn := subsystemNqnOf(testVolume)
	f.readErr[dev] = fmt.Errorf("read %s: input/output error", dev)
	_, err := n.NodeStageVolume(ctx, stageReq(mountCap(fsExt4, rwo)))
	wantCode(t, err, codes.Unavailable, "a stage whose start read fails")
	if f.count("mkfs") != 0 || f.count("mount") != 0 {
		t.Errorf("a device whose start could not be read was formatted or "+
			"mounted: %v", f.calls)
	}
	if !n.follow.staged[nqn] || len(f.paths(nqn)) != 2 {
		t.Errorf("staged %v, paths %v: the stage the kubelet repeats lost "+
			"its paths", n.follow.staged, f.paths(nqn))
	}
	delete(f.readErr, dev)
	_, err = n.NodeStageVolume(ctx, stageReq(mountCap(fsExt4, rwo)))
	wantCode(t, err, codes.OK, "the stage once the read works")
	if f.count("mkfs.ext4") != 1 {
		t.Errorf("mkfs.ext4 ran %d times, want 1", f.count("mkfs.ext4"))
	}
}

// TestNodeStageRefusesDataAtTheStart pins CSI17's other refusal: a device
// whose start holds a byte that is not zero, where blkid finds nothing, is
// FAILED_PRECONDITION and never formatted, wherever in the first MiB the
// byte is.
func TestNodeStageRefusesDataAtTheStart(t *testing.T) {
	for _, at := range []int{0, 4096, 1<<20 - 1} {
		t.Run(fmt.Sprintf("byte %d", at), func(t *testing.T) {
			n, f := newTestNode(t)
			dev := devicePath(namespaceUuidOf(testVolume))
			start := make([]byte, at+1)
			start[at] = 0x5a
			f.startOf[dev] = start
			_, err := n.NodeStageVolume(t.Context(),
				stageReq(mountCap(fsExt4, rwo)))
			wantCode(t, err, codes.FailedPrecondition,
				"a device with data at its start")
			if f.count("mkfs") != 0 || f.count("mount") != 0 {
				t.Errorf("a device with data was formatted or mounted: %v",
					f.calls)
			}
		})
	}
}

// TestNodePublishAndUnpublish pins csi.md CSI17 for a filesystem and a
// block volume, read-only included, each repeated, and the unpublish.
func TestNodePublishAndUnpublish(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	fsReq := stageReq(mountCap(fsExt4, rwo))
	_, err := n.NodeStageVolume(ctx, fsReq)
	wantCode(t, err, codes.OK, "stage")
	target := "/var/lib/kubelet/pods/p1/volumes/kubernetes.io~csi/" + testVolume + "/mount"
	pub := &csi.NodePublishVolumeRequest{
		VolumeId:          fsReq.GetVolumeId(),
		StagingTargetPath: fsReq.GetStagingTargetPath(),
		TargetPath:        target,
		VolumeCapability:  fsReq.GetVolumeCapability(),
		PublishContext:    fsReq.GetPublishContext(),
		Readonly:          true,
	}
	_, err = n.NodePublishVolume(ctx, pub)
	wantCode(t, err, codes.OK, "publish read-only")
	if m := f.mounted(target); m == nil || m.source != fsReq.GetStagingTargetPath() {
		t.Errorf("target mount %+v", m)
	}
	if f.count("mount -o remount,bind,ro") != 1 {
		t.Errorf("the read-only remount ran %d times", f.count("mount -o remount,bind,ro"))
	}
	binds := f.count("mount --bind")
	_, err = n.NodePublishVolume(ctx, pub)
	wantCode(t, err, codes.OK, "publish again")
	if f.count("mount --bind") != binds {
		t.Error("the repeat mounted again")
	}
	_, err = n.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
		VolumeId: pub.GetVolumeId(), TargetPath: target,
	})
	wantCode(t, err, codes.OK, "unpublish")
	if f.mounted(target) != nil || f.dirs[target] {
		t.Error("the target is still there after the unpublish")
	}
	_, err = n.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
		VolumeId: pub.GetVolumeId(), TargetPath: target,
	})
	wantCode(t, err, codes.OK, "unpublish again")

	t.Run("block", func(t *testing.T) {
		n, f := newTestNode(t)
		blk := stageReq(blockCap(rwo))
		_, err := n.NodeStageVolume(ctx, blk)
		wantCode(t, err, codes.OK, "stage a block volume")
		target := "/var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/" + testVolume + "/p1"
		pub := &csi.NodePublishVolumeRequest{
			VolumeId:          blk.GetVolumeId(),
			StagingTargetPath: blk.GetStagingTargetPath(),
			TargetPath:        target,
			VolumeCapability:  blk.GetVolumeCapability(),
			PublishContext:    blk.GetPublishContext(),
		}
		_, err = n.NodePublishVolume(ctx, pub)
		wantCode(t, err, codes.OK, "publish a block volume")
		m := f.mounted(target)
		if m == nil || m.source != devicePath(namespaceUuidOf(testVolume)) {
			t.Errorf("block target mount %+v", m)
		}
		if _, ok := f.files[target]; !ok {
			t.Error("no file was made at the block target")
		}
		_, err = n.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
			VolumeId: pub.GetVolumeId(), TargetPath: target,
		})
		wantCode(t, err, codes.OK, "unpublish a block volume")
		if _, ok := f.files[target]; ok || f.mounted(target) != nil {
			t.Error("the block target is still there")
		}
	})

	t.Run("refusals", func(t *testing.T) {
		_, err := n.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
			VolumeId: pub.GetVolumeId(), TargetPath: target,
			VolumeCapability: pub.GetVolumeCapability(),
		})
		wantCode(t, err, codes.FailedPrecondition, "publish without a staging path")
		_, err = n.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
			VolumeId: pub.GetVolumeId(), TargetPath: target,
			StagingTargetPath: pub.GetStagingTargetPath(),
		})
		wantCode(t, err, codes.InvalidArgument, "publish without a capability")
		_, err = n.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
			VolumeId: pub.GetVolumeId(), StagingTargetPath: pub.GetStagingTargetPath(),
			VolumeCapability: pub.GetVolumeCapability(),
		})
		wantCode(t, err, codes.InvalidArgument, "publish without a target")
	})
}

// TestNodePublishFinishesAReadOnlyRemount pins csi.md CSI17: a read-only
// publish binds and then remounts read-only, so a remount that failed left
// a read-write bind, which the repeat finishes; a read-only target is done
// for a repeat; and a read-write publish over a staging mount that is
// read-only, which the bind copies, is done for its repeat too.
func TestNodePublishFinishesAReadOnlyRemount(t *testing.T) {
	const remount = "mount -o remount,bind,ro"
	publish := func(t *testing.T, n *node, req *csi.NodeStageVolumeRequest,
		target string, readOnly bool) error {
		t.Helper()
		_, err := n.NodePublishVolume(t.Context(), &csi.NodePublishVolumeRequest{
			VolumeId:          req.GetVolumeId(),
			StagingTargetPath: req.GetStagingTargetPath(),
			TargetPath:        target,
			VolumeCapability:  req.GetVolumeCapability(),
			PublishContext:    req.GetPublishContext(),
			Readonly:          readOnly,
		})
		return err
	}
	for _, cap := range []*csi.VolumeCapability{mountCap(fsExt4, rwo), blockCap(rwo)} {
		_, block := cap.GetAccessType().(*csi.VolumeCapability_Block)
		name := map[bool]string{false: "filesystem", true: "block"}[block]
		t.Run(name, func(t *testing.T) {
			n, f := newTestNode(t)
			req := stageReq(cap)
			_, err := n.NodeStageVolume(t.Context(), req)
			wantCode(t, err, codes.OK, "stage")
			target := "/var/lib/kubelet/pods/p1/volumes/kubernetes.io~csi/" + testVolume + "/mount"
			f.mu.Lock()
			f.remountFail = 1
			f.mu.Unlock()
			wantCode(t, publish(t, n, req, target, true), codes.Internal,
				"a read-only publish whose remount fails")
			if m := f.mounted(target); m == nil || m.readOnly {
				t.Fatalf("target %+v, want the read-write bind the failed remount left", m)
			}
			wantCode(t, publish(t, n, req, target, true), codes.OK, "the repeat")
			if m := f.mounted(target); m == nil || !m.readOnly {
				t.Errorf("target %+v after the repeat, want read-only", m)
			}
			if got := f.count(remount); got != 2 {
				t.Errorf("%d remounts, want 2: the failed one and the repeat's", got)
			}
			wantCode(t, publish(t, n, req, target, true), codes.OK, "a repeat over a read-only target")
			if got := f.count(remount) + f.count("mount --bind"); got != 3 {
				t.Errorf("%d binds and remounts, want 3: the repeat over a read-only "+
					"target did work again", got)
			}
		})
	}
	t.Run("read-write over a read-only staging mount", func(t *testing.T) {
		n, f := newTestNode(t)
		cap := mountCap(fsExt4, rwo)
		cap.GetMount().MountFlags = []string{"ro"}
		req := stageReq(cap)
		_, err := n.NodeStageVolume(t.Context(), req)
		wantCode(t, err, codes.OK, "a read-only stage")
		target := "/var/lib/kubelet/pods/p2/volumes/kubernetes.io~csi/" + testVolume + "/mount"
		wantCode(t, publish(t, n, req, target, false), codes.OK, "a read-write publish")
		if m := f.mounted(target); m == nil || !m.readOnly {
			t.Fatalf("target %+v, want the bind read-only as its source", m)
		}
		wantCode(t, publish(t, n, req, target, false), codes.OK, "its repeat")
	})
}

// TestNodeStageFormatsXfsForTheKernelFloor pins csi.md CSI17: xfs is made
// with the maker's profile of the oldest kernel series a node may run, and
// ext4 with the maker's defaults.
func TestNodeStageFormatsXfsForTheKernelFloor(t *testing.T) {
	dev := devicePath(namespaceUuidOf(testVolume))
	for fs, want := range map[string]string{
		fsXfs:  "mkfs.xfs -q -f -c options=" + xfsProfile + " " + dev,
		fsExt4: "mkfs.ext4 -q -F " + dev,
	} {
		t.Run(fs, func(t *testing.T) {
			n, f := newTestNode(t)
			_, err := n.NodeStageVolume(t.Context(), stageReq(mountCap(fs, rwo)))
			wantCode(t, err, codes.OK, "stage")
			f.mu.Lock()
			defer f.mu.Unlock()
			var got []string
			for _, call := range f.calls {
				if strings.HasPrefix(call, "mkfs") {
					got = append(got, call)
				}
			}
			if len(got) != 1 || got[0] != want {
				t.Errorf("formats %q, want %q", got, want)
			}
		})
	}
}

// TestTheImageCarriesTheXfsProfile holds the image to the profile the node
// plugin names (csi.md CSI17): its build fails on a base without it.
func TestTheImageCarriesTheXfsProfile(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "deploy", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "\nRUN test -f "+xfsProfile+"\n") {
		t.Errorf("deploy/Dockerfile does not check for %s", xfsProfile)
	}
}

// TestNodeUnstage pins csi.md CSI16: the unmount, the drop of every path,
// the drop of the discovery connections once nothing is staged, and a
// repeat that is done.
func TestNodeUnstage(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	req := stageReq(mountCap(fsExt4, rwo))
	_, err := n.NodeStageVolume(ctx, req)
	wantCode(t, err, codes.OK, "stage")
	unstage := &csi.NodeUnstageVolumeRequest{
		VolumeId: req.GetVolumeId(), StagingTargetPath: req.GetStagingTargetPath(),
	}
	_, err = n.NodeUnstageVolume(ctx, unstage)
	wantCode(t, err, codes.OK, "unstage")
	if f.mounted(req.GetStagingTargetPath()) != nil {
		t.Error("the staging path is still mounted")
	}
	if len(f.paths(subsystemNqnOf(testVolume))) != 0 {
		t.Error("the volume's paths are still there")
	}
	if len(f.paths(common.NvmeDiscoveryNqn)) != 0 {
		t.Error("the discovery connection outlived the last volume")
	}
	_, err = n.NodeUnstageVolume(ctx, unstage)
	wantCode(t, err, codes.OK, "unstage again")
	_, err = n.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId: "not-an-id", StagingTargetPath: "/x",
	})
	wantCode(t, err, codes.NotFound, "unstage of an id of another form")
}

// TestFollowerFollowsTheCdc pins csi.md CSI15: a cntlr that appears in the
// log gains a path, a cntlr the log withdraws loses its path, a log that
// cannot be read holds every drop off, and the union of the configured
// cdcs counts.
func TestFollowerFollowsTheCdc(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	nqn := subsystemNqnOf(testVolume)
	n.follow = newFollower(n.host, time.Hour,
		[]endpoint{mustEndpoint(fakeCdcA), mustEndpoint(fakeCdcB)})
	// both sets the log of the two cdcs alike.
	both := func(entries ...logEntry) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.logs[fakeCdcA] = entries
		f.logs[fakeCdcB] = entries
	}
	both(f.logs[fakeCdcA]...)
	_, err := n.NodeStageVolume(ctx, stageReq(blockCap(rwo)))
	wantCode(t, err, codes.OK, "stage")
	if got := f.paths(common.NvmeDiscoveryNqn); len(got) != 2 {
		t.Errorf("discovery connections %v, want both configured cdcs", got)
	}

	// A cntlr replacement: cn2 listed instead of cn0.
	both(logEntry{subNqn: nqn, ep: mustEndpoint(fakeCn1)},
		logEntry{subNqn: nqn, ep: mustEndpoint(fakeCn2)})
	if err := syncDrained(ctx, n); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := f.paths(nqn); strings.Join(got, " ") != fakeCn1+" "+fakeCn2 {
		t.Errorf("paths %v after the cdc moved, want cn1 and cn2", got)
	}

	// A cdc that does not answer holds the drops off.
	both(logEntry{subNqn: nqn, ep: mustEndpoint(fakeCn2)})
	f.mu.Lock()
	f.logFail[fakeCdcA] = true
	f.mu.Unlock()
	_ = syncDrained(ctx, n)
	if got := f.paths(nqn); len(got) != 2 {
		t.Errorf("paths %v after an unreadable log, want both kept", got)
	}
	f.mu.Lock()
	f.logFail[fakeCdcA] = false
	f.mu.Unlock()
	if err := syncDrained(ctx, n); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := f.paths(nqn); strings.Join(got, " ") != fakeCn2 {
		t.Errorf("paths %v after the log shrank, want cn2 alone", got)
	}

	// The second cdc lists cn1 as well: the union keeps both.
	f.mu.Lock()
	f.logs[fakeCdcB] = []logEntry{{subNqn: nqn, ep: mustEndpoint(fakeCn1)}}
	f.mu.Unlock()
	if err := syncDrained(ctx, n); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := f.paths(nqn); strings.Join(got, " ") != fakeCn1+" "+fakeCn2 {
		t.Errorf("paths %v with two cdcs, want cn1 and cn2", got)
	}
	if got := f.paths(common.NvmeDiscoveryNqn); len(got) != 2 {
		t.Errorf("discovery connections %v, want both cdcs", got)
	}
}

// TestFollowerRefusesConnectionsOfAnotherHostNqn pins csi.md CSI13 and
// CSI15: a restart over connections of the driver's volumes made under
// another host NQN than the node's identity files, as after the files were
// changed on a node that holds volumes, refuses the start and drops
// nothing, since the cdcs, which list a subsystem only to the hosts on its
// list, would answer the plugin with no path of those volumes. Any state
// the kernel still counts as a path refuses; a controller being deleted or
// dead, one that shows no host NQN, one of a subsystem outside the driver's
// prefix and one under the plugin's own host NQN refuse nothing, and only
// the last two kinds stage their subsystem.
func TestFollowerRefusesConnectionsOfAnotherHostNqn(t *testing.T) {
	nqn := subsystemNqnOf(testVolume)
	withState := func(f *fakeNode, name, state string) {
		c := f.ctrls[name]
		c.state = state
		f.ctrls[name] = c
	}
	for _, state := range []string{"live", "connecting", "resetting"} {
		t.Run("refused when "+state, func(t *testing.T) {
			n, f := newTestNode(t)
			n.follow = newFollower(n.host, time.Hour,
				[]endpoint{mustEndpoint(fakeCdcA)})
			f.mu.Lock()
			first := f.addCtrlAs(nqn, mustEndpoint(fakeCn0), testNodeB)
			withState(f, first, state)
			f.addCtrlAs(nqn, mustEndpoint(fakeCn1), testNodeB)
			f.mu.Unlock()
			err := n.follow.recover(t.Context())
			if err == nil {
				t.Fatal("recover returned no error over connections of " +
					"another host NQN")
			}
			for _, want := range []string{testNodeA, testNodeB, first, nqn,
				"/sys/class/nvme/nvme*/hostnqn"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal %q does not name %q", err, want)
				}
			}
			if got := f.paths(nqn); len(got) != 2 {
				t.Errorf("paths %v after the refusal, want both kept", got)
			}
			if got := f.count(nvmeBin); got != 0 {
				t.Errorf("%d nvme commands ran, want none", got)
			}
		})
	}
	t.Run("a bounded list", func(t *testing.T) {
		n, f := newTestNode(t)
		n.follow = newFollower(n.host, time.Hour,
			[]endpoint{mustEndpoint(fakeCdcA)})
		f.mu.Lock()
		for i := 0; i < otherIdentityShown+2; i++ {
			f.addCtrlAs(subsystemNqnOf(fmt.Sprintf("vol-%d", i)),
				mustEndpoint(fakeCn0), testNodeB)
		}
		f.mu.Unlock()
		err := n.follow.recover(t.Context())
		if err == nil || !strings.Contains(err.Error(), ", and 2 more") {
			t.Fatalf("recover returned %v, want a refusal naming %d "+
				"connections and two more", err, otherIdentityShown)
		}
	})
	t.Run("not refused", func(t *testing.T) {
		n, f := newTestNode(t)
		n.follow = newFollower(n.host, time.Hour,
			[]endpoint{mustEndpoint(fakeCdcA)})
		gone := subsystemNqnOf("gone")
		unnamed := subsystemNqnOf("unnamed")
		f.mu.Lock()
		for _, state := range []string{ctrlStateDeleting,
			ctrlStateDeletingNoIo, ctrlStateDead} {
			withState(f, f.addCtrlAs(gone, mustEndpoint(fakeCn0),
				testNodeB), state)
		}
		f.addCtrlAs(unnamed, mustEndpoint(fakeCn0), "")
		f.addCtrlAs("nqn.2024-01.io.dnv-it:e2e:ss0", mustEndpoint(fakeCn1),
			testNodeB)
		f.addCtrl(nqn, mustEndpoint(fakeCn1))
		f.mu.Unlock()
		if err := n.follow.recover(t.Context()); err != nil {
			t.Fatalf("recover: %v", err)
		}
		if !n.follow.staged[nqn] || !n.follow.staged[unnamed] ||
			len(n.follow.staged) != 2 {
			t.Errorf("staged %v, want the volume's subsystem and the one "+
				"of no host NQN alone", n.follow.staged)
		}
	})
}

// TestFollowerRecovers pins the restart (csi.md CSI15): the staged
// subsystems are read back from sysfs, and the follower's discovery
// connections are those under the node's host NQN to the configured cdcs,
// which it knows from the start; a configured cdc that cannot be read holds
// the drops off as before a restart. A discovery connection to an address
// the configuration does not name, one a configuration since changed named
// among them, is another tool's: neither read, nor followed, nor dropped.
func TestFollowerRecovers(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	nqn := subsystemNqnOf(testVolume)
	const (
		foreignCdc = "10.0.0.9:8009"   // another storage's discovery service
		retiredCdc = "10.0.0.10:18030" // a cdc an earlier configuration named
	)
	foreignNqn := "nqn.2024-01.io.dnv-it:e2e:ss0"
	n.follow = newFollower(n.host, time.Hour,
		[]endpoint{mustEndpoint(fakeCdcA), mustEndpoint(fakeCdcB)})
	f.mu.Lock()
	f.addCtrl(common.NvmeDiscoveryNqn, mustEndpoint(fakeCdcA))
	f.addCtrl(common.NvmeDiscoveryNqn, mustEndpoint(fakeCdcB))
	foreign := f.addCtrl(common.NvmeDiscoveryNqn, mustEndpoint(foreignCdc))
	retired := f.addCtrl(common.NvmeDiscoveryNqn, mustEndpoint(retiredCdc))
	f.addCtrlAs(common.NvmeDiscoveryNqn, mustEndpoint(fakeCdcA), testNodeB)
	f.addCtrl(nqn, mustEndpoint(fakeCn0))
	f.addCtrl(nqn, mustEndpoint(fakeCn1))
	f.addCtrl(foreignNqn, mustEndpoint(fakeCn1))
	f.logs[fakeCdcA] = []logEntry{
		{subNqn: nqn, ep: mustEndpoint(fakeCn0)},
		{subNqn: nqn, ep: mustEndpoint(fakeCn2)},
	}
	f.logs[fakeCdcB] = f.logs[fakeCdcA]
	// The retired cdc still lists cn1: followed, it would keep cn1's path.
	f.logs[retiredCdc] = []logEntry{
		{subNqn: nqn, ep: mustEndpoint(fakeCn0)},
		{subNqn: nqn, ep: mustEndpoint(fakeCn1)},
	}
	f.logs[foreignCdc] = []logEntry{{subNqn: foreignNqn, ep: mustEndpoint(fakeCn1)}}
	f.logFail[fakeCdcB] = true
	f.mu.Unlock()
	if err := n.follow.recover(ctx); err != nil {
		t.Fatal(err)
	}
	if !n.follow.staged[nqn] || len(n.follow.staged) != 1 {
		t.Errorf("staged %v, want the driver's subsystem alone", n.follow.staged)
	}
	if len(n.follow.conf) != 2 {
		t.Errorf("cdcs %v, want the two configured alone", n.follow.conf)
	}
	// The second cdc cannot be read: the new cntlr is connected, and cn1,
	// which the readable cdc no longer lists, keeps its path.
	_ = syncDrained(ctx, n)
	if got := f.paths(nqn); strings.Join(got, " ") != fakeCn0+" "+fakeCn1+" "+fakeCn2 {
		t.Errorf("paths %v while a configured cdc is unread, want all three kept", got)
	}
	f.mu.Lock()
	f.logFail[fakeCdcB] = false
	f.mu.Unlock()
	if err := syncDrained(ctx, n); err != nil {
		t.Fatal(err)
	}
	if got := f.paths(nqn); strings.Join(got, " ") != fakeCn0+" "+fakeCn2 {
		t.Errorf("paths %v once both cdcs answer, want cn0 and cn2", got)
	}
	if got := f.paths(foreignNqn); len(got) != 1 {
		t.Errorf("the foreign subsystem's path was touched: %v", got)
	}
	// The last unstage drops the follower's discovery connections and
	// leaves the other tool's, the retired address's and the other host
	// NQN's.
	if err := n.follow.unstage(ctx, nqn); err != nil {
		t.Fatal(err)
	}
	if got := f.paths(common.NvmeDiscoveryNqn); strings.Join(got, " ") !=
		retiredCdc+" "+fakeCdcA+" "+foreignCdc {
		t.Errorf("discovery connections %v after the unstage, want the "+
			"foreign one, the retired one and the other host's", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if call == nvmeBin+" discover -d "+retired+" -o json" ||
			call == nvmeBin+" discover -d "+foreign+" -o json" {
			t.Errorf("the follower read a cdc its configuration does not name: %s", call)
		}
	}
}

// TestFollowerSplitRangesAcrossARestart pins csi.md CSI15 for cdcs that
// split the shard codes: after a restart while the cdc of one range cannot
// be read, a volume only that cdc lists keeps its paths, however the other
// range's cdc answers.
func TestFollowerSplitRangesAcrossARestart(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	one, two := subsystemNqnOf("pvc-one"), subsystemNqnOf("pvc-two")
	n.follow = newFollower(n.host, time.Hour,
		[]endpoint{mustEndpoint(fakeCdcA), mustEndpoint(fakeCdcB)})
	f.mu.Lock()
	f.addCtrl(common.NvmeDiscoveryNqn, mustEndpoint(fakeCdcA))
	f.addCtrl(common.NvmeDiscoveryNqn, mustEndpoint(fakeCdcB))
	f.addCtrl(one, mustEndpoint(fakeCn0))
	f.addCtrl(two, mustEndpoint(fakeCn1))
	f.addCtrl(two, mustEndpoint(fakeCn2))
	f.logs[fakeCdcA] = []logEntry{{subNqn: one, ep: mustEndpoint(fakeCn0)}}
	f.logs[fakeCdcB] = []logEntry{
		{subNqn: two, ep: mustEndpoint(fakeCn1)},
		{subNqn: two, ep: mustEndpoint(fakeCn2)},
	}
	f.logFail[fakeCdcB] = true
	f.mu.Unlock()
	if err := n.follow.recover(ctx); err != nil {
		t.Fatal(err)
	}
	_ = syncDrained(ctx, n)
	if got := f.paths(two); len(got) != 2 {
		t.Errorf("paths %v of the volume the unread cdc lists, want both kept", got)
	}
	if got := f.paths(one); len(got) != 1 {
		t.Errorf("paths %v of the volume the readable cdc lists", got)
	}
}

// TestFollowerHoldsDropsWithoutAnswer pins the rule that a sync hearing from
// no cdc drops nothing (csi.md CSI15): a restart that finds a volume's paths
// and no cdc to follow, and a configured cdc that cannot be reached, both
// leave every path in place.
func TestFollowerHoldsDropsWithoutAnswer(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	nqn := subsystemNqnOf(testVolume)
	n.follow = newFollower(n.host, time.Hour, nil)
	f.mu.Lock()
	f.addCtrl(nqn, mustEndpoint(fakeCn0))
	f.addCtrl(nqn, mustEndpoint(fakeCn1))
	f.mu.Unlock()
	if err := n.follow.recover(ctx); err != nil {
		t.Fatal(err)
	}
	_ = syncDrained(ctx, n)
	if got := f.paths(nqn); len(got) != 2 {
		t.Errorf("paths %v after a sync with no cdc, want both kept", got)
	}
	// The only cdc cannot be reached: still nothing heard.
	f.mu.Lock()
	f.discFail[fakeCdcA] = true
	f.logs[fakeCdcA] = nil
	f.mu.Unlock()
	n.follow = newFollower(n.host, time.Hour, []endpoint{mustEndpoint(fakeCdcA)})
	if err := n.follow.recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := syncDrained(ctx, n); err == nil {
		t.Error("a sync that reached no cdc answered no error")
	}
	if got := f.paths(nqn); len(got) != 2 {
		t.Errorf("paths %v after a sync that reached no cdc, want both kept", got)
	}
}

// TestFollowerUnstageRacesStage pins the one-at-a-time rule of csi.md
// CSI15: the last unstage of one volume, with a stage of another volume
// arriving while it drops the discovery connection, leaves the new volume
// followed, with its paths and its discovery connection.
func TestFollowerUnstageRacesStage(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	const other = "pvc-other"
	otherNqn := subsystemNqnOf(other)
	f.mu.Lock()
	f.uuidOf[otherNqn] = namespaceUuidOf(other)
	f.logs[fakeCdcA] = append(f.logs[fakeCdcA],
		logEntry{subNqn: otherNqn, ep: mustEndpoint(fakeCn0)},
		logEntry{subNqn: otherNqn, ep: mustEndpoint(fakeCn1)})
	f.mu.Unlock()
	req := stageReq(blockCap(rwo))
	_, err := n.NodeStageVolume(ctx, req)
	wantCode(t, err, codes.OK, "stage")

	otherReq := stageReq(blockCap(rwo))
	otherReq.VolumeId = fakeClusterOne + "/" + other
	otherReq.PublishContext[ctxNqn] = otherNqn
	otherReq.PublishContext[ctxUuid] = namespaceUuidOf(other)
	done := make(chan error, 1)
	var once sync.Once
	f.onCommand = func(name string, args []string) {
		if name != nvmeBin || args[0] != "disconnect" || argument(args, "-d") == "" {
			return
		}
		once.Do(func() {
			go func() {
				_, err := n.NodeStageVolume(ctx, otherReq)
				done <- err
			}()
			// The window the stage would have run in.
			time.Sleep(200 * time.Millisecond)
		})
	}
	_, err = n.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId: req.GetVolumeId(), StagingTargetPath: req.GetStagingTargetPath(),
	})
	wantCode(t, err, codes.OK, "unstage")
	wantCode(t, <-done, codes.OK, "the stage that raced the unstage")
	if err := syncDrained(ctx, n); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := f.paths(otherNqn); len(got) != 2 {
		t.Errorf("paths %v of the new volume, want both cntlrs", got)
	}
	if got := f.paths(common.NvmeDiscoveryNqn); strings.Join(got, " ") != fakeCdcA {
		t.Errorf("discovery connections %v, want the cdc", got)
	}
}

// TestFollowerOneCdcDown pins csi.md CSI15 for cdc twins: a cdc that cannot
// be reached leaves the connects to the other and holds the drops off until
// it answers again.
func TestFollowerOneCdcDown(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	nqn := subsystemNqnOf(testVolume)
	n.follow = newFollower(n.host, time.Hour,
		[]endpoint{mustEndpoint(fakeCdcA), mustEndpoint(fakeCdcB)})
	f.mu.Lock()
	f.logs[fakeCdcB] = f.logs[fakeCdcA]
	f.discFail[fakeCdcB] = true
	f.mu.Unlock()
	req := stageReq(blockCap(rwo))
	_, err := n.NodeStageVolume(ctx, req)
	wantCode(t, err, codes.OK, "stage with one cdc down")
	if got := f.paths(nqn); len(got) != 2 {
		t.Errorf("paths %v with one cdc down, want both cntlrs", got)
	}
	// A failover the reachable cdc shows: cn1 is withdrawn, but the other
	// cdc has not answered, so the path stays.
	f.mu.Lock()
	f.logs[fakeCdcA] = []logEntry{{subNqn: nqn, ep: mustEndpoint(fakeCn0)}}
	f.mu.Unlock()
	_ = syncDrained(ctx, n)
	if got := f.paths(nqn); len(got) != 2 {
		t.Errorf("paths %v while a cdc is down, want both kept", got)
	}
	f.mu.Lock()
	f.discFail[fakeCdcB] = false
	f.logs[fakeCdcB] = f.logs[fakeCdcA]
	f.mu.Unlock()
	if err := syncDrained(ctx, n); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := f.paths(nqn); strings.Join(got, " ") != fakeCn0 {
		t.Errorf("paths %v once both cdcs answer, want cn0 alone", got)
	}
}

// TestNodeStageForgetsAFailedStage pins csi.md CSI16: a stage that fails
// for good with nothing mounted leaves no path and no discovery connection,
// since the kubelet never unstages it; a failure over a volume an earlier
// stage mounted keeps everything.
func TestNodeStageForgetsAFailedStage(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	nqn := subsystemNqnOf(testVolume)
	f.mountErr = true
	_, err := n.NodeStageVolume(ctx, stageReq(mountCap(fsExt4, rwo)))
	wantCode(t, err, codes.Internal, "a stage whose mount fails")
	if len(n.follow.staged) != 0 || len(f.paths(nqn)) != 0 ||
		len(f.paths(common.NvmeDiscoveryNqn)) != 0 {
		t.Errorf("staged %v, paths %v, discovery %v after a failed stage",
			n.follow.staged, f.paths(nqn), f.paths(common.NvmeDiscoveryNqn))
	}
	f.mountErr = false
	_, err = n.NodeStageVolume(ctx, stageReq(mountCap(fsExt4, rwo)))
	wantCode(t, err, codes.OK, "the stage once the mount works")
	_, err = n.NodeStageVolume(ctx, stageReq(mountCap(fsXfs, rwo)))
	wantCode(t, err, codes.AlreadyExists, "a stage over another filesystem's mount")
	if !n.follow.staged[nqn] || len(f.paths(nqn)) != 2 {
		t.Errorf("staged %v, paths %v: the mounted volume lost its paths",
			n.follow.staged, f.paths(nqn))
	}
}

// TestNodeGetVolumeStats pins csi.md CSI17's report: a mounted filesystem's
// totals, a block volume's size alone, NOT_FOUND for a path with nothing
// mounted.
func TestNodeGetVolumeStats(t *testing.T) {
	n, f := newTestNode(t)
	ctx := t.Context()
	req := stageReq(mountCap(fsExt4, rwo))
	_, err := n.NodeStageVolume(ctx, req)
	wantCode(t, err, codes.OK, "stage")
	stats, err := n.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{
		VolumeId: req.GetVolumeId(), VolumePath: req.GetStagingTargetPath(),
	})
	wantCode(t, err, codes.OK, "stats of a mounted volume")
	if len(stats.GetUsage()) != 2 || stats.GetUsage()[0].GetTotal() != 4096*1000 ||
		stats.GetUsage()[0].GetUsed() != 4096*500 ||
		stats.GetUsage()[0].GetAvailable() != 4096*400 ||
		stats.GetUsage()[1].GetTotal() != 100 {
		t.Errorf("usage %v", stats.GetUsage())
	}
	_, err = n.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{
		VolumeId: req.GetVolumeId(), VolumePath: "/nowhere",
	})
	wantCode(t, err, codes.NotFound, "stats of a path with nothing mounted")

	// A block volume's target is a device node under a bind mount.
	dev := devicePath(namespaceUuidOf(testVolume))
	target := "/var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/" + testVolume + "/p1"
	f.mu.Lock()
	f.mounts = append(f.mounts, mountEntry{target: target, source: dev, fsType: "bind"})
	f.links[target] = true
	f.sizes[target] = 10 << 30
	f.mu.Unlock()
	stats, err = n.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{
		VolumeId: req.GetVolumeId(), VolumePath: target,
	})
	wantCode(t, err, codes.OK, "stats of a block volume")
	if len(stats.GetUsage()) != 1 || stats.GetUsage()[0].GetTotal() != 10<<30 {
		t.Errorf("block usage %v", stats.GetUsage())
	}
}

// TestParsers pins the three readers of what the node answers: the sysfs
// address, nvme-cli's discovery log and the kernel's mount table.
func TestParsers(t *testing.T) {
	addr, svc := parseAddress("traddr=10.0.0.125,trsvcid=4300,src_addr=10.0.0.193")
	if addr != "10.0.0.125" || svc != "4300" {
		t.Errorf("parseAddress = %q, %q", addr, svc)
	}
	// An IPv6 cdc address comes in brackets and goes to nvme-cli bare; the
	// key of the controller sysfs shows for it is the same address.
	ep, err := parseEndpoint("[fd00::10]:8009")
	if err != nil || ep.trAddr != "fd00::10" || ep.trSvcId != "8009" {
		t.Errorf("parseEndpoint of an IPv6 address = %+v, %v", ep, err)
	}
	addr, svc = parseAddress("traddr=fd00::10,trsvcid=8009,src_addr=fd00::193")
	if c := (ctrl{trAddr: addr, trSvcId: svc}); c.key() != ep.String() ||
		ep.String() != "[fd00::10]:8009" {
		t.Errorf("the controller's key %q, the endpoint %q", c.key(), ep.String())
	}
	if _, err := parseEndpoint("fd00::10:8009"); err == nil {
		t.Error("an IPv6 address without brackets was read as ip:port")
	}
	entries, err := parseDiscoveryLog(`{"device":"nvme0","genctr":3,"records":[
		{"trtype":"tcp","adrfam":"ipv4","subtype":"current discovery subsystem","treq":"not specified",
		 "portid":1,"trsvcid":"18030","subnqn":"nqn.2014-08.org.nvmexpress.discovery","traddr":"10.0.0.78"},
		{"trtype":"tcp","adrfam":"ipv4","subtype":"nvme subsystem","treq":"not specified",
		 "portid":1,"trsvcid":"4300","subnqn":"nqn.2024-01.io.dnv.csi:pvc-1","traddr":"10.0.0.125"},
		{"trtype":"tcp","adrfam":"ipv4","subtype":"discovery subsystem referral",
		 "portid":2,"trsvcid":"8009","subnqn":"nqn.2014-08.org.nvmexpress.discovery","traddr":"10.0.0.79"},
		{"trtype":"rdma","adrfam":"ipv4","subtype":"nvme subsystem",
		 "portid":3,"trsvcid":"4420","subnqn":"nqn.2024-01.io.dnv.csi:pvc-2","traddr":"10.0.0.1"}]}`)
	if err != nil || len(entries) != 1 || entries[0].subNqn != "nqn.2024-01.io.dnv.csi:pvc-1" ||
		entries[0].ep.String() != "10.0.0.125:4300" {
		t.Errorf("parseDiscoveryLog = %v, %v", entries, err)
	}
	// A log that lists nothing is a document whose one record is the cdc
	// itself; an output that is empty, a document without its records, and
	// a list without the cdc's own record, an empty one included, cannot be
	// read (csi.md CSI15; cdc.md DS12).
	if entries, err := parseDiscoveryLog(`{"genctr":4,"records":[
		{"trtype":"tcp","adrfam":"ipv4","subtype":"current discovery subsystem",
		 "trsvcid":"18030","subnqn":"nqn.2014-08.org.nvmexpress.discovery","traddr":"10.0.0.78"}]}`); err != nil ||
		len(entries) != 0 {
		t.Errorf("a log with the cdc's record alone = %v, %v", entries, err)
	}
	for _, out := range []string{"", " \n", `{"genctr":1}`, `{"device":"nvme0"}`,
		`{"genctr":1,"records":null}`, "not json", `{"genctr":4,"records":[]}`,
		`{"genctr":5,"records":[{"trtype":"tcp","subtype":"nvme subsystem",
		 "trsvcid":"4300","subnqn":"nqn.2024-01.io.dnv.csi:pvc-1","traddr":"10.0.0.125"}]}`} {
		if entries, err := parseDiscoveryLog(out); err == nil {
			t.Errorf("parseDiscoveryLog(%q) = %v, nil: taken as a log", out, entries)
		}
	}
	mounts := parseMountInfo("36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext3 /dev/root rw,errors=continue\n" +
		"40 35 0:36 / /var/lib/kubelet/pods/a\\040b/m rw - ext4 /dev/nvme0n1 rw\n" +
		"41 35 0:36 / /pods/p/m ro,relatime shared:3 - ext4 /dev/nvme0n1 rw\n" +
		"42 35 0:36 / /pods/q/m rw,errors=ro - ext4 /dev/nvme0n1 ro\n" +
		"garbage line\n")
	if len(mounts) != 4 || mounts[0].target != "/mnt2" || mounts[0].fsType != "ext3" ||
		mounts[0].source != "/dev/root" || mounts[1].target != "/var/lib/kubelet/pods/a b/m" {
		t.Errorf("parseMountInfo = %+v", mounts)
	}
	// The mount's own options say read-only, an option that holds "ro"
	// and the filesystem's options aside.
	if len(mounts) == 4 && (mounts[0].readOnly || mounts[1].readOnly ||
		!mounts[2].readOnly || mounts[3].readOnly) {
		t.Errorf("parseMountInfo read-only flags = %+v", mounts)
	}
}

// TestRunNodeServesOverTheSocket runs the whole node plugin over a unix
// socket on the fake node: the identity answers without the controller
// capability, the node id is the host NQN, and the stop leaves a node with
// nothing staged without discovery connections.
func TestRunNodeServesOverTheSocket(t *testing.T) {
	f := newFakeNode()
	// A discovery connection of the plugin's, left by an earlier run, and
	// another tool's: the stop with nothing staged drops the first alone.
	const foreignCdc = "10.0.0.9:8009"
	f.addCtrl(common.NvmeDiscoveryNqn, mustEndpoint(fakeCdcA))
	f.addCtrl(common.NvmeDiscoveryNqn, mustEndpoint(foreignCdc))
	dir, err := os.MkdirTemp("", "dnv-csi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	endpoint := filepath.Join(dir, "csi.sock")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- RunNode(ctx, Config{Endpoint: endpoint, OsClient: f.client(),
			CdcAddresses: []string{fakeCdcA}})
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(endpoint); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the node plugin did not listen")
		}
		time.Sleep(20 * time.Millisecond)
	}
	conn, err := grpc.NewClient("unix://"+endpoint,
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	callCtx, callCancel := context.WithTimeout(ctx, 10*time.Second)
	defer callCancel()
	info, err := csi.NewNodeClient(conn).NodeGetInfo(callCtx, &csi.NodeGetInfoRequest{})
	wantCode(t, err, codes.OK, "NodeGetInfo")
	if info.GetNodeId() != testNodeA {
		t.Errorf("node id %q, want the host NQN", info.GetNodeId())
	}
	// The one segment every node reports, the same everywhere.
	if seg := info.GetAccessibleTopology().GetSegments(); len(seg) != 1 ||
		seg[topologyKey] != topologyValue {
		t.Errorf("accessible topology %v, want the one segment", seg)
	}
	caps, err := csi.NewIdentityClient(conn).GetPluginCapabilities(callCtx,
		&csi.GetPluginCapabilitiesRequest{})
	wantCode(t, err, codes.OK, "GetPluginCapabilities")
	// A capability describes the driver, so the node plugin advertises
	// what the controller plugin does.
	wantPluginCapabilities(t, caps)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("RunNode returned %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("RunNode did not stop")
	}
	if got := f.paths(common.NvmeDiscoveryNqn); strings.Join(got, " ") != foreignCdc {
		t.Errorf("discovery connections %v after the stop, want the other tool's alone", got)
	}

	// Without the identity files the plugin refuses to start.
	delete(f.files, DefaultHostNqnPath)
	if err := RunNode(t.Context(), Config{Endpoint: endpoint, OsClient: f.client()}); err == nil {
		t.Error("RunNode started without the node's identity")
	}
}
