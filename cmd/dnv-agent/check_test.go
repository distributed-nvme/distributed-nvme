package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/distributed-nvme/distributed-nvme/agent/cnagent"
	"github.com/distributed-nvme/distributed-nvme/agent/dnagent"
	"github.com/distributed-nvme/distributed-nvme/agent/nodecheck"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
)

// The node check's defaults are the roles' own: the socket each role's
// agent calls, and the disk kinds of the dn role's --disk-kind.
func TestCheckDefaultsAreTheRoles(t *testing.T) {
	if got := nodecheck.DefaultTgtSocket(nodecheck.RoleDn); got !=
		dnagent.DefaultTgtSocket {
		t.Errorf("dn socket %s, the agent's %s", got, dnagent.DefaultTgtSocket)
	}
	if got := nodecheck.DefaultTgtSocket(nodecheck.RoleCn); got !=
		cnagent.DefaultTgtSocket {
		t.Errorf("cn socket %s, the agent's %s", got, cnagent.DefaultTgtSocket)
	}
	if nodecheck.DiskKindAio != dnagent.DiskKindAio ||
		nodecheck.DiskKindPcie != dnagent.DiskKindPcie {
		t.Errorf("disk kinds %s %s, the agent's %s %s",
			nodecheck.DiskKindAio, nodecheck.DiskKindPcie,
			dnagent.DiskKindAio, dnagent.DiskKindPcie)
	}
	root := newRootCmd()
	for _, role := range []string{"dn", "cn"} {
		cmd, _, _ := root.Find([]string{"check", role})
		for flag, want := range map[string]string{
			"tgt-binary": nodecheck.DefaultTgtBinary,
			"etc-dir":    nodecheck.DefaultEtcDir,
			"tgt-socket": nodecheck.DefaultTgtSocket(role),
		} {
			if f := cmd.Flags().Lookup(flag); f == nil || f.DefValue != want {
				t.Errorf("check %s --%s: %v, want default %s", role, flag,
					f, want)
			}
		}
	}
}

// checkJSON runs a node check on the command line, on a node whose every
// read answers empty, and reads its JSON report.
func checkJSON(t *testing.T, args ...string) nodecheck.Report {
	t.Helper()
	oldEnv := nodeEnv
	t.Cleanup(func() { nodeEnv = oldEnv; viper.Reset() })
	nodeEnv = func() nodecheck.Env {
		return nodeTestEnv(t, map[string]string{})
	}
	var out strings.Builder
	err := executeRoot(append(args, "--output", "json"), &out)
	var exit *nodecheck.ExitError
	if err != nil && (!errors.As(err, &exit) ||
		exit.Code != nodecheck.ExitFailed) {
		t.Fatalf("%v: %v\n%s", args, err, out.String())
	}
	var rep nodecheck.Report
	if err := json.Unmarshal([]byte(out.String()), &rep); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out.String())
	}
	return rep
}

func detailOf(rep nodecheck.Report, name string) string {
	for _, res := range rep.Results {
		if res.Name == name {
			return res.Detail
		}
	}
	return ""
}

// The node check takes its role's socket, the program, the settings
// directory, a controller node's leg source address, and a disk node's disk
// and its kind from its flags, as the role's agent takes them, and a disk
// node's --ignore-write-cache, which check cn does not take.
func TestCheckTakesItsFlags(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "x.sock")
	rep := checkJSON(t, "check", "cn", "--tgt-socket", sock,
		"--tgt-binary", "/opt/dnv/dnv_tgt", "--etc-dir", "/srv/dnv",
		"--leg-src-addr", "127.0.0.1")
	for name, want := range map[string]string{
		"dnv_tgt process":    "no answer on " + sock,
		"dnv_tgt binary":     "/opt/dnv/dnv_tgt",
		"dnv_tgt settings":   "/srv/dnv/dnv-tgt-cn.env",
		"leg source address": "127.0.0.1: an address of this machine",
	} {
		if !strings.Contains(detailOf(rep, name), want) {
			t.Errorf("%s: %q, want it to hold %q", name, detailOf(rep, name),
				want)
		}
	}
	rep = checkJSON(t, "check", "dn", "--tgt-socket", sock, "--disk",
		"0000:01:00.0", "--disk-kind", "pcie")
	var names []string
	for _, res := range rep.Results {
		names = append(names, res.Name)
	}
	if !strings.Contains(strings.Join(names, "|"),
		"IOMMU|vfio-pci binding|disk block size|disk write cache") {
		t.Errorf("a pcie disk's check reads %v", names)
	}
	if !strings.Contains(detailOf(rep, "vfio-pci binding"), "0000:01:00.0") {
		t.Errorf("vfio-pci binding: %q", detailOf(rep, "vfio-pci binding"))
	}
	// --ignore-write-cache, of check dn alone, passes an aio block device
	// whose queue/write_cache reads "write back" with a warning.
	for _, ignore := range []bool{false, true} {
		args := []string{"check", "dn", "--tgt-socket", sock, "--disk",
			"/dev/sdx", "--disk-kind", "aio"}
		want := "/dev/sdx reports a volatile write cache: dnv sends no flush"
		if ignore {
			args = append(args, "--ignore-write-cache")
			want = "/dev/sdx reports a volatile write cache, passed by " +
				"--ignore-write-cache"
		}
		rep = writeBackCheck(t, args...)
		if got := detailOf(rep, "disk write cache"); !strings.Contains(got,
			want) {
			t.Errorf("ignore %v: disk write cache %q, want it to hold %q",
				ignore, got, want)
		}
	}
	err := executeRoot([]string{"check", "cn", "--tgt-socket", sock,
		"--ignore-write-cache"}, &strings.Builder{})
	var exit *nodecheck.ExitError
	if !errors.As(err, &exit) || exit.Code != nodecheck.ExitNotRun {
		t.Errorf("check cn --ignore-write-cache: %v", err)
	}
}

// writeBackCheck runs a node check on the command line, on a node whose
// every block device is 8:0, which reports a volatile write cache, and
// reads its JSON report.
func writeBackCheck(t *testing.T, args ...string) nodecheck.Report {
	t.Helper()
	oldEnv := nodeEnv
	t.Cleanup(func() { nodeEnv = oldEnv; viper.Reset() })
	nodeEnv = func() nodecheck.Env {
		env := nodeTestEnv(t, map[string]string{})
		oc := env.Oc.(*common.FakeOsClient)
		oc.ReadDevNoFn = func(context.Context, string) (string, error) {
			return "8:0", nil
		}
		oc.ReadFileFn = func(_ context.Context, path string) (string,
			error) {
			if path == "/sys/dev/block/8:0/queue/write_cache" {
				return "write back\n", nil
			}
			return "", &fs.PathError{Op: "open", Path: path,
				Err: fs.ErrNotExist}
		}
		return env
	}
	var out strings.Builder
	err := executeRoot(append(args, "--output", "json"), &out)
	var exit *nodecheck.ExitError
	if err != nil && (!errors.As(err, &exit) ||
		exit.Code != nodecheck.ExitFailed) {
		t.Fatalf("%v: %v\n%s", args, err, out.String())
	}
	var rep nodecheck.Report
	if err := json.Unmarshal([]byte(out.String()), &rep); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out.String())
	}
	return rep
}

// The gather dumps the dnv_tgt on each --tgt-socket into its archive, and
// reads each --tgt-unit's journal.
func TestCollectTakesItsFlags(t *testing.T) {
	dir, err := os.MkdirTemp("", "cck")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleCN})
	if err := f.Start(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	oldEnv := nodeEnv
	t.Cleanup(func() { nodeEnv = oldEnv; viper.Reset() })
	written := map[string]string{}
	nodeEnv = func() nodecheck.Env { return nodeTestEnv(t, written) }
	out := filepath.Join(t.TempDir(), "c.tar.gz")
	var printed strings.Builder
	if err := executeRoot([]string{"collect", "--out", out, "--tgt-socket",
		f.Socket(), "--tgt-unit", "dnv-tgt@cn", "--tgt-timeout", "1s"},
		&printed); err != nil {
		t.Fatalf("collect: %v\n%s", err, printed.String())
	}
	members := map[string]string{}
	zr, err := gzip.NewReader(strings.NewReader(written[out]))
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		members[strings.TrimPrefix(hdr.Name, "dnv-collect/")] = string(body)
	}
	info := "tgt" + strings.ReplaceAll(f.Socket(), "/", "_") +
		"/dnv_tgt_get_info.json"
	if !strings.Contains(members[info], f.Instance()) {
		t.Errorf("%s = %q, want the instance %s", info, members[info],
			f.Instance())
	}
	if _, ok := members["journal-dnv-tgt@cn.log"]; !ok {
		t.Errorf("no journal of dnv-tgt@cn: %v", keysOf(members))
	}
	for _, args := range [][]string{
		{"collect", "--tgt-timeout", "0s"},
		{"collect", "--tgt-timeout", "soon"},
	} {
		var printed strings.Builder
		err := executeRoot(args, &printed)
		var exit *nodecheck.ExitError
		if !errors.As(err, &exit) || exit.Code != nodecheck.ExitNotRun {
			t.Errorf("%v: %v, want exit %d", args, err, nodecheck.ExitNotRun)
		}
	}
}

func keysOf(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
