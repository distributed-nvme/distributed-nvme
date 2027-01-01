package nodecheck

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
)

// gatherTree is a node for the gather: its versions, its kernel log and a
// local store.
func gatherTree() *tree {
	t := nodeTree()
	t.cmd("dmesg", "[    0.000000] Linux version 7.0.0\n", "", 0)
	t.files["/var/lib/dnv/cn-0000000000000001-0000000000000011"] = "proto"
	return t
}

// unpack reads the archive the gather wrote, member name to text.
func unpack(t *testing.T, data string) map[string]string {
	t.Helper()
	zr, err := gzip.NewReader(strings.NewReader(data))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	tr := tar.NewReader(zr)
	out := map[string]string{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		out[strings.TrimPrefix(hdr.Name, "dnv-collect/")] = string(body)
	}
	return out
}

func gather(t *testing.T, tr *tree, opts GatherOptions) (*Gathered,
	map[string]string, time.Duration) {
	t.Helper()
	if opts.Deadline == 0 {
		opts.Deadline = 200 * time.Millisecond
	}
	if opts.LocalStore == "" {
		opts.LocalStore = "/var/lib/dnv"
	}
	start := time.Now()
	g, err := Gather(context.Background(), tr.env(), opts)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	tr.mu.Lock()
	data, ok := tr.written[g.Path]
	tr.mu.Unlock()
	if !ok {
		t.Fatalf("no archive written at %s: %v", g.Path, tr.written)
	}
	return g, unpack(t, data), took
}

// The archive holds every member in order, the warning first, and the
// gather prints where it wrote it and the warning.
func TestGatherArchive(t *testing.T) {
	tr := gatherTree()
	tr.files["/var/log/dnv-cn.log"] = `{"msg":"agent started"}` + "\n"
	g, files, _ := gather(t, tr, GatherOptions{LogFile: "/var/log/dnv-cn.log"})
	if g.Path != "dnv-collect-cn2-20260102T030405Z.tar.gz" {
		t.Errorf("default path = %s", g.Path)
	}
	// The archive is its owner's alone before it reaches its path: written
	// into a private directory, made 0600 there, then moved.
	if tr.modes[g.Path] != "0600" || len(tr.writtenAt) != 1 ||
		tr.writtenAt[0] != ".dnv-collect.abc123/"+g.Path {
		t.Errorf("archive mode %q, written at %v", tr.modes[g.Path],
			tr.writtenAt)
	}
	// The log is its tail, by tail, never read whole in process.
	tail := fmt.Sprintf("tail -c %d /var/log/dnv-cn.log", gatherLogBytes)
	found := false
	for _, line := range tr.commands {
		found = found || line == tail
	}
	if !found {
		t.Errorf("no %q: %v", tail, tr.commands)
	}
	for _, read := range tr.reads {
		if strings.Contains(read, "/var/log/dnv-cn.log") {
			t.Errorf("the log was read whole in process: %q", read)
		}
	}
	for name, want := range map[string]string{
		"README.txt":   gatherWarning,
		"versions.txt": "kernel: " + labRelease,
		"dmesg.txt":    "Linux version",
		"agent.log":    "agent started",
		"store.txt":    "cn-0000000000000001-0000000000000011 5 ",
	} {
		if !strings.Contains(files[name], want) {
			t.Errorf("%s = %q, want it to hold %q", name, files[name], want)
		}
	}
	if !strings.Contains(files["versions.txt"], "Ubuntu 26.04") ||
		!strings.Contains(files["versions.txt"], "[dnv-agent]") {
		t.Errorf("versions.txt = %q, want the distribution and the build",
			files["versions.txt"])
	}
	if strings.Contains(files["store.txt"], "proto") {
		t.Error("the archive holds a store file's contents")
	}
	var out bytes.Buffer
	tr = gatherTree()
	err := RunGather(context.Background(), tr.env(), GatherOptions{
		Deadline: time.Second, LocalStore: "/var/lib/dnv",
		Out: "/tmp/x.tar.gz"}, &out)
	if err != nil {
		t.Fatalf("RunGather: %v", err)
	}
	if !strings.Contains(out.String(), "wrote /tmp/x.tar.gz\n"+gatherWarning) {
		t.Errorf("printed %q", out.String())
	}
	files = unpack(t, tr.written["/tmp/x.tar.gz"])
	if !strings.Contains(files["reads.txt"], "agent log: not gathered") {
		t.Errorf("reads.txt does not say the log was not gathered:\n%s",
			files["reads.txt"])
	}
	if tr.writtenAt[0] != "/tmp/.dnv-collect.abc123/x.tar.gz" {
		t.Errorf("written at %v, want a private directory beside --out",
			tr.writtenAt)
	}

	// A journal unit's log is its most recent records, newest first.
	tr = gatherTree()
	tr.cmd(journalLine, "the latest record\n", "", 0)
	_, files, _ = gather(t, tr, GatherOptions{JournalUnit: "dnv-cn"})
	if files["agent-journal.log"] != "the latest record\n" {
		t.Errorf("agent-journal.log = %q, want the bounded journal read",
			files["agent-journal.log"])
	}
}

// journalLine is the gather's read of the journal unit dnv-cn.
var journalLine = "journalctl --unit dnv-cn --no-pager --output " +
	"short-iso-precise --reverse --lines " + strconv.Itoa(gatherJournalLines)

// A log read its bound cut keeps what it printed, the newest records first,
// and the member says it was cut.
func TestGatherMarksACutLog(t *testing.T) {
	tr := gatherTree()
	tr.cmd(journalLine, "the latest record\n", "", -1)
	_, files, _ := gather(t, tr, GatherOptions{JournalUnit: "dnv-cn"})
	got := files["agent-journal.log"]
	if !strings.HasPrefix(got, "the latest record\n") ||
		!strings.Contains(got, "[cut at the bound") {
		t.Errorf("agent-journal.log = %q, want the newest record and the "+
			"cut's mark", got)
	}
	tr = gatherTree()
	tr.cmd(journalLine, "the latest record\n", "", 0)
	_, files, _ = gather(t, tr, GatherOptions{JournalUnit: "dnv-cn"})
	if strings.Contains(files["agent-journal.log"], "[cut at the bound") {
		t.Error("a read that ended by itself is marked cut")
	}
	// A journalctl that is not installed is no cut read: the read list
	// names the failure, and the member carries no cut's mark.
	tr = gatherTree()
	_, files, _ = gather(t, tr, GatherOptions{JournalUnit: "dnv-cn"})
	if strings.Contains(files["agent-journal.log"], "[cut at the bound") {
		t.Errorf("a missing journalctl is marked cut: %q",
			files["agent-journal.log"])
	}
	if !strings.Contains(files["reads.txt"], journalLine+": failed") {
		t.Errorf("reads.txt does not name the failed journal read:\n%s",
			files["reads.txt"])
	}
}

// An --out that names a directory, or a link to one, which a listing
// follows, is refused before the gather reads anything.
func TestGatherRefusesADirectoryOutFirst(t *testing.T) {
	tr := gatherTree()
	tr.dirs["/root/reports"] = true
	_, err := Gather(context.Background(), tr.env(), GatherOptions{
		Deadline: time.Second, LocalStore: "/var/lib/dnv",
		Out: "/root/reports"})
	if err == nil {
		t.Fatal("an --out that is a directory was taken")
	}
	if len(tr.commands)+len(tr.written) != 0 || len(tr.reads) != 1 {
		t.Errorf("the gather read the node before refusing: %v %v %v",
			tr.reads, tr.commands, tr.written)
	}
}

// An --out that names a directory fails the gather, rather than putting the
// archive inside it while the gather says it wrote --out, also when the
// move is the one that meets it (mv -T).
func TestGatherRefusesADirectoryOut(t *testing.T) {
	tr := gatherTree()
	tr.dirs["/var/tmp"] = true
	_, err := Gather(context.Background(), tr.env(), GatherOptions{
		Deadline: time.Second, LocalStore: "/var/lib/dnv",
		Out: "/var/tmp/"})
	if err == nil {
		t.Fatalf("an --out that is a directory was written: %v",
			tr.written)
	}
	for path := range tr.written {
		if strings.HasPrefix(path, "/var/tmp/") &&
			!strings.HasPrefix(path, "/var/tmp/.dnv-collect.") {
			t.Errorf("the archive was put inside the directory at %s", path)
		}
	}
}

// The gather runs as root alone, and reads nothing otherwise.
func TestGatherNotRoot(t *testing.T) {
	tr := gatherTree()
	tr.euid = 1000
	err := RunGather(context.Background(), tr.env(),
		GatherOptions{Deadline: time.Second}, io.Discard)
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != ExitNotRun {
		t.Errorf("not root: %v, want exit %d", err, ExitNotRun)
	}
	if len(tr.reads)+len(tr.commands) != 0 {
		t.Errorf("read the node: %v %v", tr.reads, tr.commands)
	}
}

// tgtFolder is the archive's folder of the dumps of the dnv_tgt on sock.
func tgtFolder(sock string) string {
	return "tgt" + strings.ReplaceAll(sock, "/", "_") + "/"
}

// startTgt starts a fake dnv_tgt of role in dir, closed at the test's end.
func startTgt(t *testing.T, dir string, role tgtfake.Role,
	media *tgtfake.Media) *tgtfake.Fake {
	t.Helper()
	f := tgtfake.New(tgtfake.Options{Role: role, Media: media})
	if err := f.Start(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// The gather dumps each dnv_tgt as JSON, every read of the list and those
// made per subsystem, and the node's memory and settings files of dnv_tgt;
// a socket that answers nothing is read once, its other reads skipped and
// noted; and nothing in dnv_tgt changes.
func TestGatherDumpsTgt(t *testing.T) {
	dir, err := os.MkdirTemp("", "gck")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	media := tgtfake.NewMedia()
	media.AddFile("/var/lib/dnv-disk.img", 64<<20, 4096)
	dn := startTgt(t, dir, tgtfake.RoleDN, media)
	cn := startTgt(t, dir, tgtfake.RoleCN, nil)
	const nqn = "nqn.2016-06.io.spdk:gather"
	for _, call := range []struct {
		method string
		params any
	}{
		{tgt.MethodBdevAioCreate, map[string]any{"name": "aio0",
			"filename": "/var/lib/dnv-disk.img"}},
		{tgt.MethodNvmfCreateSubsystem, map[string]any{"nqn": nqn}},
	} {
		if _, err := dn.Invoke(call.method, call.params); err != nil {
			t.Fatalf("%s: %v", call.method, err)
		}
	}
	// A subsystem of the controller node that reports ANA, with a listener
	// whose state the test sets: the gather records it.
	const anaNqn = "nqn.2016-06.io.spdk:gather-ana"
	listen := map[string]any{"trtype": "TCP", "adrfam": "IPv4",
		"traddr": "127.0.0.1", "trsvcid": "4420"}
	for _, call := range []struct {
		method string
		params any
	}{
		{tgt.MethodNvmfCreateSubsystem, map[string]any{"nqn": anaNqn,
			"ana_reporting": true}},
		{tgt.MethodNvmfSubsystemAddListener, map[string]any{"nqn": anaNqn,
			"listen_address": listen}},
		{tgt.MethodNvmfSubsystemListenerSetAnaState, map[string]any{
			"nqn": anaNqn, "listen_address": listen,
			"ana_state": tgt.AnaInaccessible}},
	} {
		if _, err := cn.Invoke(call.method, call.params); err != nil {
			t.Fatalf("%s: %v", call.method, err)
		}
	}
	none := filepath.Join(dir, "none.sock")
	tr := gatherTree()
	tr.files[meminfoPath] = "Hugepagesize:       2048 kB\n"
	tr.files[DefaultEtcDir+"/dnv-tgt-dn.env"] = "DNV_TGT_CPUMASK=\"0x2\"\n"
	tr.cmd(strings.Replace(journalLine, "dnv-cn", "dnv-tgt@dn", 1),
		"the target's newest record\n", "", 0)
	_, files, _ := gather(t, tr, GatherOptions{
		TgtSockets: []string{dn.Socket(), "", cn.Socket(), none},
		TgtUnits:   []string{"dnv-tgt@dn"}})

	for _, f := range []*tgtfake.Fake{dn, cn} {
		folder := tgtFolder(f.Socket())
		for _, method := range append(slices.Clone(tgtReads),
			tgt.MethodFrameworkGetConfig,
			tgt.MethodNvmfSubsystemGetControllers,
			tgt.MethodNvmfSubsystemGetListeners) {
			body, ok := files[folder+method+".json"]
			if !ok || !json.Valid([]byte(body)) {
				t.Errorf("%s%s.json: %v %q", folder, method, ok, body)
			}
		}
		if m := f.Mutations(); len(m) != 0 {
			t.Errorf("the gather changed %s: %v", f.Name(),
				tgtfake.Methods(m))
		}
		var configs map[string]json.RawMessage
		if err := json.Unmarshal([]byte(files[folder+
			tgt.MethodFrameworkGetConfig+".json"]), &configs); err != nil ||
			configs["bdev"] == nil || configs["nvmf"] == nil {
			t.Errorf("%s: framework_get_config per subsystem: %v %v",
				f.Name(), configs, err)
		}
	}
	dnFolder := tgtFolder(dn.Socket())
	if !strings.Contains(files[dnFolder+"bdev_get_bdevs.json"], `"aio0"`) {
		t.Errorf("bdev_get_bdevs.json = %s", files[dnFolder+"bdev_get_bdevs.json"])
	}
	var ctrls map[string]json.RawMessage
	if err := json.Unmarshal([]byte(files[dnFolder+
		tgt.MethodNvmfSubsystemGetControllers+".json"]), &ctrls); err != nil ||
		ctrls[nqn] == nil {
		t.Errorf("nvmf_subsystem_get_controllers per subsystem: %v %v",
			ctrls, err)
	}
	// The listeners of each subsystem by its NQN, with the ANA state of
	// each group where the subsystem reports ANA.
	var listeners map[string][]tgt.NvmfListener
	cnListeners := files[tgtFolder(cn.Socket())+
		tgt.MethodNvmfSubsystemGetListeners+".json"]
	if err := json.Unmarshal([]byte(cnListeners), &listeners); err != nil ||
		len(listeners[anaNqn]) != 1 ||
		len(listeners[anaNqn][0].AnaStates) == 0 ||
		listeners[anaNqn][0].AnaStates[0].AnaState != tgt.AnaInaccessible ||
		listeners[anaNqn][0].Address.Trsvcid != "4420" ||
		!strings.Contains(cnListeners, `"ana_state"`) {
		t.Errorf("nvmf_subsystem_get_listeners per subsystem: %s %v",
			cnListeners, err)
	}
	var dnListeners map[string][]tgt.NvmfListener
	if err := json.Unmarshal([]byte(files[dnFolder+
		tgt.MethodNvmfSubsystemGetListeners+".json"]), &dnListeners); err != nil ||
		dnListeners[nqn] == nil {
		t.Errorf("nvmf_subsystem_get_listeners of a subsystem with no "+
			"listener: %v %v", dnListeners, err)
	}
	if !strings.Contains(files[dnFolder+"dnv_tgt_get_info.json"],
		`"api_version": 2`) {
		t.Errorf("dnv_tgt_get_info.json = %s",
			files[dnFolder+"dnv_tgt_get_info.json"])
	}
	// The socket that answers nothing: one read, failed, the rest skipped.
	reads := files["reads.txt"]
	if !strings.Contains(reads, "dnv_tgt_get_info on "+none+": failed: ") ||
		!strings.Contains(reads, "bdev_get_bdevs on "+none+": skipped: "+
			"dnv_tgt did not answer dnv_tgt_get_info") {
		t.Errorf("reads.txt does not say the silent socket's reads:\n%s",
			reads)
	}
	for name := range files {
		if strings.HasPrefix(name, tgtFolder(none)) &&
			name != tgtFolder(none)+"dnv_tgt_get_info.json" {
			t.Errorf("a skipped read has a member: %s", name)
		}
	}
	if !strings.Contains(files[tgtFolder(none)+"dnv_tgt_get_info.json"],
		`"error"`) {
		t.Errorf("the failed read's member: %q",
			files[tgtFolder(none)+"dnv_tgt_get_info.json"])
	}
	if files["journal-dnv-tgt@dn.log"] != "the target's newest record\n" {
		t.Errorf("journal-dnv-tgt@dn.log = %q",
			files["journal-dnv-tgt@dn.log"])
	}
	node := files["node.txt"]
	for _, want := range []string{"[/proc/meminfo]\nHugepagesize:",
		"[/etc/dnv/dnv-tgt-dn.env]\nDNV_TGT_CPUMASK=\"0x2\""} {
		if !strings.Contains(node, want) {
			t.Errorf("node.txt lacks %q:\n%s", want, node)
		}
	}
}

// Each call to a dnv_tgt has a bound of its own: a call held past it ends
// the reads of that process, the gather goes on, and an error answer is
// kept and the reads go on.
func TestGatherTgtBounds(t *testing.T) {
	dir, err := os.MkdirTemp("", "gck")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := startTgt(t, dir, tgtfake.RoleCN, nil)
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	f.AddFault(tgtfake.Fault{Method: tgt.MethodBdevGetIostat, Hold: hold})
	f.AddFault(tgtfake.Fault{Method: tgt.MethodBdevGetBdevs, Code: -5})
	start := time.Now()
	_, files, _ := gather(t, gatherTree(), GatherOptions{
		TgtSockets: []string{f.Socket()},
		TgtTimeout: 200 * time.Millisecond})
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the gather took %s", took)
	}
	folder := tgtFolder(f.Socket())
	if !strings.Contains(files[folder+"bdev_get_bdevs.json"], `"error"`) {
		t.Errorf("an error answer is not kept: %q",
			files[folder+"bdev_get_bdevs.json"])
	}
	reads := files["reads.txt"]
	for _, want := range []string{
		"bdev_get_bdevs on " + f.Socket() + ": failed: ",
		"bdev_get_iostat on " + f.Socket() + ": failed: ",
		"bdev_lvol_get_lvstores on " + f.Socket() + ": skipped: dnv_tgt " +
			"did not answer bdev_get_iostat",
		"local store /var/lib/dnv: done",
	} {
		if !strings.Contains(reads, want) {
			t.Errorf("reads.txt lacks %q:\n%s", want, reads)
		}
	}
	if _, ok := files[folder+"bdev_lvol_get_lvstores.json"]; ok {
		t.Error("a read after the silent one was made")
	}
	if !strings.Contains(files["store.txt"], "cn-0000000000000001") {
		t.Errorf("the gather did not go on: store.txt = %q",
			files["store.txt"])
	}
	var exit *ExitError
	err = RunGather(context.Background(), gatherTree().env(),
		GatherOptions{Deadline: time.Second, TgtTimeout: -time.Second},
		io.Discard)
	if !errors.As(err, &exit) || exit.Code != ExitNotRun {
		t.Errorf("a negative --tgt-timeout: %v", err)
	}
}
