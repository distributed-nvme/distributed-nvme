package nodecheck

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
)

// The prepared node of the node check's tests: a machine set up as the kit
// and the node preparation leave it, with the kit's own settings files
// (deploy/dnv), and each role it runs served by a fake dnv_tgt of the role
// on a socket of the test's own.

// The node's disk: an aio block device by its link, and a pcie drive.
const (
	labDisk  = "/dev/disk/by-id/lab-disk"
	labDevNo = "259:0"
	labDrive = "0000:01:00.0"
)

// shipped reads a settings file of the kit.
func shipped(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "dnv", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// setEnv sets one setting of a settings file's text, in place of its line.
func setEnv(text, key, value string) string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, key+"=") {
			line = key + "=" + value
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// node is the prepared node: its tree, and the fake dnv_tgt of each role it
// runs.
type node struct {
	t     *testing.T
	tree  *tree
	dir   string
	pcie  bool
	media *tgtfake.Media
	fakes map[string]*tgtfake.Fake
	// legSrc is the controller node agent's --leg-src-addr the check is
	// given, "" for none.
	legSrc string
}

// newNode prepares a machine of roles, its disk node's disk a pcie drive
// when pcie, else the aio block device labDisk, and starts each role's
// fake dnv_tgt. A second role's fake is started twice, so that its pid is
// another than the first's.
func newNode(t *testing.T, pcie bool, roles ...string) *node {
	t.Helper()
	dir, err := os.MkdirTemp("", "nck")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	n := &node{t: t, tree: nodeTree(), dir: dir, pcie: pcie,
		media: tgtfake.NewMedia(), fakes: map[string]*tgtfake.Fake{}}
	tr := n.tree
	nodeEnv := shipped(t, nodeEnvName)
	if pcie {
		nodeEnv = setEnv(nodeEnv, envPcieDrives, `"`+labDrive+`"`)
	}
	tr.files[DefaultEtcDir+"/"+nodeEnvName] = nodeEnv
	tr.files[meminfoPath] = "MemTotal:       65536000 kB\n" +
		"HugePages_Total:    3072\nHugePages_Free:     3072\n" +
		"Hugepagesize:       2048 kB\n"
	tr.files[hugepagesDir+"/nr_hugepages"] = "3072\n"
	tr.files[cpuOnlinePath] = "0-7\n"
	tr.cmd("stat -L -c %F|%a "+DefaultTgtBinary, "regular file|755\n", "", 0)
	tr.cmd("readlink -f "+DefaultTgtBinary, DefaultTgtBinary+"\n", "", 0)
	free := 3072
	for i, role := range roles {
		env := shipped(t, tgtEnvName(role))
		if role == RoleDn && pcie {
			env = setEnv(env, envPci, `"-A `+labDrive+`"`)
		}
		tr.files[DefaultEtcDir+"/"+tgtEnvName(role)] = env
		tr.files[DefaultEtcDir+"/"+tgtConfigName(role)] =
			shipped(t, tgtConfigName(role))
		f := tgtfake.New(tgtfake.Options{Name: role, Media: n.media,
			Role: tgtfake.Role(role)})
		if err := f.Start(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		if i > 0 {
			if err := f.Restart(); err != nil {
				t.Fatal(err)
			}
		}
		n.fakes[role] = f
		set := n.settings(role)
		free -= int(set.memMb / hugepageMb)
		argv := []string{DefaultTgtBinary, "--json",
			DefaultEtcDir + "/" + tgtConfigName(role), "-r",
			DefaultTgtSocket(role), argCpuMask, set.mask, argMemSize,
			fmt.Sprint(set.memMb)}
		argv = append(argv, strings.Fields(set.pci)...)
		pid := n.pid(role)
		tr.files[fmt.Sprintf("/proc/%d/cmdline", pid)] =
			strings.Join(argv, "\x00") + "\x00"
		tr.files[fmt.Sprintf("/proc/%d/status", pid)] =
			"Name:\tdnv_tgt\nCapInh:\t0000000000000000\n" +
				"CapEff:\t000001ffffffffff\n"
		tr.files[fmt.Sprintf("/proc/%d/limits", pid)] = limitsText("8388608")
		tr.cmd(fmt.Sprintf("readlink /proc/%d/exe", pid),
			DefaultTgtBinary+"\n", "", 0)
	}
	tr.files[hugepagesDir+"/free_hugepages"] = fmt.Sprintf("%d\n", free)
	// The disk: an aio block device of 4096-byte blocks with no volatile
	// write cache, or a pcie drive with none, bound to vfio-pci in an IOMMU
	// group of its own, which the disk node's dnv_tgt drives.
	tr.devNos[labDisk] = labDevNo
	tr.files["/sys/dev/block/"+labDevNo+"/size"] = "2097152\n"
	tr.files["/sys/dev/block/"+labDevNo+"/queue/logical_block_size"] =
		"4096\n"
	tr.files["/sys/dev/block/"+labDevNo+"/queue/write_cache"] =
		"write through\n"
	if pcie {
		tr.files[iommuGroupsDir+"/0/devices/0000:00:00.0"] = ""
		tr.files[iommuGroupsDir+"/7/devices/"+labDrive] = ""
		tr.files[devDir(labDrive)+"/class"] = "0x010802\n"
		tr.files[devDir(labDrive)+"/iommu_group/devices/"+labDrive] = ""
		tr.files[pciDriversDir+"/"+vfioDriver+"/"+labDrive] = ""
		tr.dirs[pciDriversDir+"/nvme"] = true
		n.media.AddDrive(labDrive, 1<<30, 4096)
		if f := n.fakes[RoleDn]; f != nil {
			n.invoke(RoleDn, tgt.MethodBdevNvmeAttachController,
				map[string]any{"name": "lab-drive", "trtype": "PCIe",
					"traddr": labDrive})
		}
	}
	return n
}

// limitsText is a /proc/<pid>/limits whose limit of locked memory is soft.
func limitsText(soft string) string {
	return "Limit                     Soft Limit           Hard Limit" +
		"           Units     \n" +
		"Max open files            1048576              1048576" +
		"              files     \n" +
		fmt.Sprintf("Max locked memory         %-20s %-20s bytes     \n",
			soft, soft)
}

// settings are a role's settings as the node's file holds them.
func (n *node) settings(role string) *tgtSettings {
	n.t.Helper()
	env, err := parseEnvFile(n.tree.files[DefaultEtcDir+"/"+tgtEnvName(role)])
	if err != nil {
		n.t.Fatal(err)
	}
	set, err := parseTgtSettings(env)
	if err != nil {
		n.t.Fatal(err)
	}
	return set
}

// invoke calls a role's fake directly, as the test's hand.
func (n *node) invoke(role, method string, params any) json.RawMessage {
	n.t.Helper()
	raw, err := n.fakes[role].Invoke(method, params)
	if err != nil {
		n.t.Fatalf("%s %s: %v", role, method, err)
	}
	return raw
}

// pid is the pid a role's fake answers.
func (n *node) pid(role string) int {
	n.t.Helper()
	var info tgt.TgtInfo
	if err := json.Unmarshal(n.invoke(role, tgt.MethodDnvTgtGetInfo, nil),
		&info); err != nil {
		n.t.Fatal(err)
	}
	return info.Pid
}

// opts are the options of a check of role on the node.
func (n *node) opts(role string) CheckOptions {
	opts := CheckOptions{Role: role,
		TgtSocket: filepath.Join(n.dir, role+".sock")}
	if role == RoleDn {
		opts.Disk, opts.DiskKind = labDisk, DiskKindAio
		if n.pcie {
			opts.Disk, opts.DiskKind = labDrive, DiskKindPcie
		}
	}
	if role == RoleCn {
		opts.LegSrcAddr = n.legSrc
	}
	return opts
}

// check runs the node check of role on the node.
func (n *node) check(role string) *Report {
	n.t.Helper()
	rep, err := Check(context.Background(), n.tree.env(), n.opts(role))
	if err != nil {
		n.t.Fatalf("Check: %v", err)
	}
	return rep
}

// stop stops a role's fake: its socket answers nothing.
func (n *node) stop(role string) {
	n.fakes[role].Stop(false)
}
