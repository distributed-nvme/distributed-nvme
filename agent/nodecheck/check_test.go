package nodecheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
)

var both = []string{RoleDn, RoleCn}

func resultNamed(rep *Report, name string) (Result, bool) {
	for _, res := range rep.Results {
		if res.Name == name {
			return res, true
		}
	}
	return Result{}, false
}

// The rows every role reads, and those of a disk node alone and of its
// pcie disk alone, in the order of the report.
var (
	commonRows = []string{settingsName, hugepagesName, coreMaskName,
		memlockName, binaryName, processName, capsName}
	pcieRows = []string{iommuName, vfioName}
	diskRows = []string{blockName, wcacheName}
)

// A node prepared as the kit and the node preparation leave it, with the
// kit's settings, passes every read with no warning, for each role alone,
// for a disk node of a pcie drive, and for both roles on one machine; each
// role reads its rows alone, in order.
func TestPreparedNodePasses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pcie  bool
		roles []string
		check string
		rows  []string
	}{
		{"dn", false, []string{RoleDn}, RoleDn,
			append(append([]string{}, commonRows...), diskRows...)},
		{"dn pcie", true, []string{RoleDn}, RoleDn,
			append(append(append([]string{}, commonRows...),
				pcieRows...), diskRows...)},
		{"cn", false, []string{RoleCn}, RoleCn, commonRows},
		{"both, check dn", false, both, RoleDn,
			append(append([]string{}, commonRows...), diskRows...)},
		{"both, check cn", false, both, RoleCn, commonRows},
	} {
		n := newNode(t, tc.pcie, tc.roles...)
		rep := n.check(tc.check)
		var names []string
		for _, res := range rep.Results {
			names = append(names, res.Name)
			if res.Level != LevelOk {
				t.Errorf("%s: %s is %s: %s (fix: %s)", tc.name, res.Name,
					res.Level, res.Detail, res.Fix)
			}
		}
		if strings.Join(names, "|") != strings.Join(tc.rows, "|") {
			t.Errorf("%s: rows %v, want %v", tc.name, names, tc.rows)
		}
		if rep.Failures != 0 || rep.Warnings != 0 {
			t.Errorf("%s: %d failures, %d warnings", tc.name, rep.Failures,
				rep.Warnings)
		}
	}
}

// rowCase is one read of the node check at one level: the node changed so,
// a check of role reads the row at the level, its detail holding detail.
type rowCase struct {
	name   string
	pcie   bool
	roles  []string
	role   string
	change func(*node)
	row    string
	level  Level
	detail string
}

// testBuildLevel and testBuildDetail are the process row of a dnv_tgt of
// the test build with the role's settings: a failure that names the build
// where the agent runs on the product build alone, ok and naming the build
// where it runs on the test build too (agent.TakesTestBuild).
var testBuildLevel, testBuildDetail = func() (Level, string) {
	if agent.TakesTestBuild {
		return LevelOk, "(api_version 2, SPDK v26.09, test build), instance"
	}
	return LevelFail, `answers build "test"; this agent runs on the ` +
		"product build alone"
}()

func setFile(path, data string) func(*node) {
	return func(n *node) { n.tree.files[path] = data }
}

func dropFile(path string) func(*node) {
	return func(n *node) { delete(n.tree.files, path) }
}

func all(changes ...func(*node)) func(*node) {
	return func(n *node) {
		for _, c := range changes {
			c(n)
		}
	}
}

// roleEnv changes one setting of a role's settings file.
func roleEnv(role, key, value string) func(*node) {
	return func(n *node) {
		p := DefaultEtcDir + "/" + tgtEnvName(role)
		n.tree.files[p] = setEnv(n.tree.files[p], key, value)
	}
}

// procFile sets a file of a role's process under /proc.
func procFile(role, name, data string) func(*node) {
	return func(n *node) {
		n.tree.files[fmt.Sprintf("/proc/%d/%s", n.pid(role), name)] = data
	}
}

// exe is what readlink answers for a role's process's program.
func exe(role, target string) func(*node) {
	return func(n *node) {
		n.tree.cmd(fmt.Sprintf("readlink /proc/%d/exe", n.pid(role)),
			target+"\n", "", 0)
	}
}

// restartWith starts a role's fake again on a start-up config the change
// makes of the role's.
func restartWith(role string, change func(*tgtfake.Config),
	opts tgtfake.Options) func(*node) {
	return func(n *node) {
		n.fakes[role].Close()
		cfg := tgtfake.RoleConfig(tgtfake.Role(role))
		if change != nil {
			change(cfg)
		}
		opts.Name, opts.Config, opts.Media = role, cfg, n.media
		f := tgtfake.New(opts)
		if err := f.Start(n.dir); err != nil {
			n.t.Fatal(err)
		}
		n.t.Cleanup(func() { f.Close() })
		n.fakes[role] = f
	}
}

// maxSubsystems sets the nvmf_set_max_subsystems of a start-up config.
func maxSubsystems(v int) func(*tgtfake.Config) {
	return func(c *tgtfake.Config) {
		for i := range c.Subsystems {
			for j, e := range c.Subsystems[i].Config {
				if e.Method != tgt.MethodNvmfSetMaxSubsystems {
					continue
				}
				b, err := json.Marshal(map[string]any{"max_subsystems": v})
				if err != nil {
					panic(err)
				}
				c.Subsystems[i].Config[j].Params = b
			}
		}
	}
}

func hugepages(total, free string) func(*node) {
	return all(setFile(hugepagesDir+"/nr_hugepages", total+"\n"),
		setFile(hugepagesDir+"/free_hugepages", free+"\n"))
}

var dnOnly = []string{RoleDn}
var cnOnly = []string{RoleCn}

var rowCases = []rowCase{
	// The settings file.
	{"no settings file", false, dnOnly, RoleDn,
		dropFile(DefaultEtcDir + "/dnv-tgt-dn.env"), settingsName,
		LevelFail, "/etc/dnv/dnv-tgt-dn.env is not there"},
	{"no mask", false, cnOnly, RoleCn,
		roleEnv(RoleCn, envCpuMask, `""`), settingsName, LevelFail,
		"DNV_TGT_CPUMASK"},
	{"a word of no meaning", false, dnOnly, RoleDn,
		roleEnv(RoleDn, envPci, `"--iova-mode va"`), settingsName,
		LevelFail, `"--iova-mode" is neither --no-pci nor -A`},
	{"a line that is no setting", false, cnOnly, RoleCn,
		setFile(DefaultEtcDir+"/dnv-tgt-cn.env", "DNV_TGT_CPUMASK 0x1\n"),
		settingsName, LevelFail, "line 1 is no NAME=value setting"},
	{"settings unread warn the rows that judge by them", false, cnOnly,
		RoleCn, dropFile(DefaultEtcDir + "/dnv-tgt-cn.env"), coreMaskName,
		LevelWarn, "not read: the role's settings"},
	{"running with another mask", false, dnOnly, RoleDn,
		roleEnv(RoleDn, envCpuMask, `"0x4"`), settingsName, LevelWarn,
		"runs with -m 0x2 instead"},
	{"running with another memory", false, cnOnly, RoleCn,
		roleEnv(RoleCn, envMemMb, `"2048"`), settingsName, LevelWarn,
		"runs with -s 4096 instead"},
	{"a stopped process is not compared", false, dnOnly, RoleDn,
		all(roleEnv(RoleDn, envCpuMask, `"0x4"`),
			func(n *node) { n.stop(RoleDn) }), settingsName, LevelOk,
		"-m 0x4 -s 2048 --no-pci"},

	// The hugepages.
	{"no hugepages", false, dnOnly, RoleDn,
		all(hugepages("0", "0"), func(n *node) { n.stop(RoleDn) }),
		hugepagesName, LevelFail, "0 x 2 MiB (0 MiB) reserved, 0 free, " +
			"below the dn role's 2048 MiB"},
	{"no hugepages, no settings", false, cnOnly, RoleCn,
		all(hugepages("0", "0"),
			dropFile(DefaultEtcDir+"/dnv-tgt-cn.env")),
		hugepagesName, LevelFail, "0 x 2 MiB reserved"},
	{"a pool below both roles", false, both, RoleCn,
		hugepages("2048", "0"), hugepagesName, LevelFail,
		"below the 6144 MiB of both roles (cn 4096, dn 2048)"},
	{"a start finds too few free pages", false, dnOnly, RoleDn,
		all(hugepages("3072", "100"), func(n *node) { n.stop(RoleDn) }),
		hugepagesName, LevelFail, "does not run, and its start takes " +
			"2048 MiB"},
	{"a running process holds its pages", false, dnOnly, RoleDn,
		hugepages("1024", "0"), hugepagesName, LevelWarn,
		"/etc/dnv/node.env asks DNV_HUGEPAGES=3072"},
	{"no pool of 2 MiB pages", false, cnOnly, RoleCn,
		all(dropFile(hugepagesDir+"/nr_hugepages"),
			dropFile(hugepagesDir+"/free_hugepages")),
		hugepagesName, LevelFail, "no pool of 2 MiB hugepages"},
	{"a default page size of 1 GiB", false, cnOnly, RoleCn,
		setFile(meminfoPath, "Hugepagesize:    1048576 kB\n"),
		hugepagesName, LevelWarn, "default hugepage size is 1048576 kB"},
	{"no node preparation", false, dnOnly, RoleDn,
		dropFile(DefaultEtcDir + "/node.env"), hugepagesName, LevelWarn,
		"no node preparation reserves the pool"},

	// The core mask.
	{"a core not online", false, cnOnly, RoleCn,
		roleEnv(RoleCn, envCpuMask, `"0x101"`), coreMaskName, LevelFail,
		"0x101 names core 8, not online here (online: 0-7)"},
	{"a core list", false, cnOnly, RoleCn,
		all(roleEnv(RoleCn, envCpuMask, `"[0-1]"`),
			func(n *node) { n.stop(RoleCn) }), coreMaskName, LevelOk,
		"[0-1]: cores 0-1, online"},
	{"masks that share a core", false, both, RoleDn,
		roleEnv(RoleCn, envCpuMask, `"0x3"`), coreMaskName, LevelFail,
		"0x2 shares core 1 with the cn role's mask 0x3"},
	{"the online cores unread", false, dnOnly, RoleDn,
		dropFile(cpuOnlinePath), coreMaskName, LevelWarn,
		"not read: the online cores"},

	// The memlock limit.
	{"pcie under a low limit without the capability", true, dnOnly, RoleDn,
		procFile(RoleDn, "status", "CapEff:\t0000000000000000\n"),
		memlockName, LevelFail, "runs without CAP_IPC_LOCK under a limit " +
			"of locked memory of 8388608 bytes, below its 2048 MiB"},
	{"pcie, unlimited", true, dnOnly, RoleDn,
		all(procFile(RoleDn, "status", "CapEff:\t0000000000000000\n"),
			procFile(RoleDn, "limits", limitsText("unlimited"))),
		memlockName, LevelOk, "unlimited"},
	{"aio under a low limit without the capability", false, dnOnly, RoleDn,
		procFile(RoleDn, "status", "CapEff:\t0000000000000000\n"),
		memlockName, LevelOk, "this one takes none"},
	{"the limits unread", false, cnOnly, RoleCn,
		procFile(RoleCn, "limits", "Max open files 1024 1024 files\n"),
		memlockName, LevelWarn, "not read: the limits of dnv_tgt"},
	{"no process", false, cnOnly, RoleCn,
		func(n *node) { n.stop(RoleCn) }, memlockName, LevelWarn,
		"not read: the role's dnv_tgt does not answer"},

	// The program.
	{"no program", false, dnOnly, RoleDn,
		func(n *node) {
			n.tree.cmd("stat -L -c %F|%a "+DefaultTgtBinary, "",
				"stat: cannot statx '/usr/local/bin/dnv_tgt': No such "+
					"file or directory\n", 1)
		}, binaryName, LevelFail, "No such file or directory"},
	{"a program no one may run", false, cnOnly, RoleCn,
		func(n *node) {
			n.tree.cmd("stat -L -c %F|%a "+DefaultTgtBinary,
				"regular file|644\n", "", 0)
		}, binaryName, LevelFail, "has mode 644: no one may run it"},
	{"a program replaced since the start", false, dnOnly, RoleDn,
		exe(RoleDn, DefaultTgtBinary+" (deleted)"), binaryName, LevelWarn,
		"replaced since its start"},
	{"another program", false, cnOnly, RoleCn,
		exe(RoleCn, "/opt/dnv/dnv_tgt"), binaryName, LevelWarn,
		"runs /opt/dnv/dnv_tgt, another file"},

	// The process.
	{"no answer", false, dnOnly, RoleDn,
		func(n *node) { n.stop(RoleDn) }, processName, LevelFail,
		"no answer on"},
	{"the other role's process", false, cnOnly, RoleCn,
		restartWith(RoleCn, func(c *tgtfake.Config) {
			*c = *tgtfake.RoleConfig(tgtfake.RoleDN)
		}, tgtfake.Options{}), processName, LevelFail,
		"zero_on_allocate is not true"},
	{"another API version", false, dnOnly, RoleDn,
		restartWith(RoleDn, nil, tgtfake.Options{APIVersion: 3}),
		processName, LevelFail, "answers api_version 3"},
	{"a raised subsystem limit", false, dnOnly, RoleDn,
		restartWith(RoleDn, maxSubsystems(8192), tgtfake.Options{}),
		processName, LevelOk, "the dn role's settings"},
	{"a subsystem limit below the role's", false, dnOnly, RoleDn,
		restartWith(RoleDn, maxSubsystems(2048), tgtfake.Options{}),
		processName, LevelFail, "max_subsystems is 2048, below 4096"},
	{"the test build", false, dnOnly, RoleDn,
		restartWith(RoleDn, nil, tgtfake.Options{Build: tgtfake.BuildTest}),
		processName, testBuildLevel, testBuildDetail},
	{"the product build", false, cnOnly, RoleCn,
		restartWith(RoleCn, nil, tgtfake.Options{Build: tgtfake.BuildProduct}),
		processName, LevelOk,
		"(api_version 2, SPDK v26.09, product build), instance"},

	// The transport caps.
	{"no start-up config", false, dnOnly, RoleDn,
		dropFile(DefaultEtcDir + "/dnv-tgt-dn.json"), capsName, LevelFail,
		"/etc/dnv/dnv-tgt-dn.json is not there"},
	{"a start-up config of another cap", false, cnOnly, RoleCn,
		setFile(DefaultEtcDir+"/dnv-tgt-cn.json", `{"subsystems": [
			{"subsystem": "nvmf", "config": [{"method":
			"nvmf_create_transport", "params": {"trtype": "TCP",
			"max_io_qpairs_per_ctrlr": 32}}]}]}`), capsName, LevelFail,
		"max_io_qpairs_per_ctrlr 32; the cn role's is 8"},
	{"a start-up config with no TCP transport", false, dnOnly, RoleDn,
		setFile(DefaultEtcDir+"/dnv-tgt-dn.json", `{"subsystems": []}`),
		capsName, LevelFail, "makes no TCP transport"},
	{"a controller node of eight cores", false, cnOnly, RoleCn,
		roleEnv(RoleCn, envCpuMask, `"0xff"`), capsName, LevelFail,
		"a clone's source controller opens 9 IO queue pairs, more than " +
			"the controller node role's cap of 8"},
	{"a controller node of seven cores", false, cnOnly, RoleCn,
		roleEnv(RoleCn, envCpuMask, `"0x7f"`), capsName, LevelOk,
		"7 cores open 10 IO queue pairs to a leg"},
	{"a disk node beside too wide a controller node", false, both, RoleDn,
		all(setFile(cpuOnlinePath, "0-63\n"),
			roleEnv(RoleDn, envCpuMask, `"0x8000000000000000"`),
			roleEnv(RoleCn, envCpuMask, `"0x3fffffff"`)), capsName,
		LevelFail, "a leg's controller opens 33 IO queue pairs, more than " +
			"the disk node role's cap of 32"},
	{"a disk node alone", false, dnOnly, RoleDn, nil, capsName, LevelOk,
		"no controller node role on this machine"},

	// The leg source address of a controller node.
	{"a leg source address of this machine", false, cnOnly, RoleCn,
		legSrc("192.0.2.31", nil), legSrcName, LevelOk,
		"192.0.2.31: an address of this machine"},
	{"a leg source address the machine does not hold", false, cnOnly,
		RoleCn, func(n *node) { n.legSrc = "192.0.2.33" }, legSrcName,
		LevelFail, "192.0.2.33 is no address of this machine"},
	{"a bind refused otherwise", false, cnOnly, RoleCn,
		legSrc("192.0.2.34", syscall.EACCES), legSrcName, LevelWarn,
		"not read: permission denied"},
	{"a leg source address that is no IP address", false, cnOnly, RoleCn,
		func(n *node) { n.legSrc = "cn0" }, legSrcName, LevelFail,
		`--leg-src-addr "cn0" is no IPv4 or IPv6 address`},

	// A pcie disk.
	{"the IOMMU off", true, dnOnly, RoleDn,
		func(n *node) {
			for p := range n.tree.files {
				if strings.HasPrefix(p, iommuGroupsDir) ||
					strings.Contains(p, "/iommu_group/") {
					delete(n.tree.files, p)
				}
			}
		}, iommuName, LevelFail, "off: /sys/kernel/iommu_groups holds no group"},
	{"a drive in no group", true, dnOnly, RoleDn,
		dropFile(devDir(labDrive) + "/iommu_group/devices/" + labDrive),
		iommuName, LevelFail, "0000:01:00.0 is in no IOMMU group"},
	{"a drive in a shared group", true, dnOnly, RoleDn,
		setFile(devDir(labDrive)+"/iommu_group/devices/0000:01:00.1", ""),
		iommuName, LevelOk, "in an IOMMU group with 0000:01:00.1"},
	{"a drive bound to nvme", true, dnOnly, RoleDn,
		all(dropFile(pciDriversDir+"/"+vfioDriver+"/"+labDrive),
			setFile(pciDriversDir+"/nvme/"+labDrive, "")),
		vfioName, LevelFail, "0000:01:00.0 is bound to nvme, not vfio-pci"},
	{"a drive bound to no driver", true, dnOnly, RoleDn,
		dropFile(pciDriversDir + "/" + vfioDriver + "/" + labDrive),
		vfioName, LevelFail, "bound to no driver"},
	{"a drive dnv_tgt does not take", true, dnOnly, RoleDn,
		roleEnv(RoleDn, envPci, `"-A 0000:02:00.0"`), vfioName, LevelFail,
		"DNV_TGT_PCI of /etc/dnv/dnv-tgt-dn.env does not allow it"},
	{"a drive the next boot does not bind", true, dnOnly, RoleDn,
		func(n *node) {
			p := DefaultEtcDir + "/" + nodeEnvName
			n.tree.files[p] = setEnv(n.tree.files[p], envPcieDrives, `""`)
		}, vfioName, LevelWarn, "the next boot leaves it to the nvme driver"},
	{"a drive not there", true, dnOnly, RoleDn,
		func(n *node) {
			for p := range n.tree.files {
				if strings.Contains(p, labDrive) {
					delete(n.tree.files, p)
				}
			}
		}, vfioName, LevelFail, "no PCI device 0000:01:00.0"},

	// The block size.
	{"an aio disk of 512-byte blocks", false, dnOnly, RoleDn,
		setFile("/sys/dev/block/"+labDevNo+"/queue/logical_block_size",
			"512\n"), blockName, LevelFail,
		"has 512-byte blocks, which take --blk4k"},
	{"an aio disk not there", false, dnOnly, RoleDn,
		func(n *node) { delete(n.tree.devNos, labDisk) }, blockName,
		LevelFail, labDisk + " is not there"},
	{"an aio file", false, dnOnly, RoleDn,
		func(n *node) {
			delete(n.tree.devNos, labDisk)
			n.tree.files[labDisk] = ""
			n.tree.cmd("stat -L -c %s|%F "+labDisk,
				"1073741824|regular file\n", "", 0)
		}, blockName, LevelOk, "a file of 1073741824 bytes, which the " +
			"agent opens with 4096-byte blocks"},
	{"a pcie drive of 512-byte blocks", true, dnOnly, RoleDn,
		func(n *node) {
			n.invoke(RoleDn, tgt.MethodBdevNvmeDetachController,
				map[string]any{"name": "lab-drive"})
			n.media.AddDrive(labDrive, 1<<30, 512)
			n.invoke(RoleDn, tgt.MethodBdevNvmeAttachController,
				map[string]any{"name": "lab-drive", "trtype": "PCIe",
					"traddr": labDrive})
		}, blockName, LevelFail, "0000:01:00.0 (bdev lab-driven1) has " +
			"512-byte blocks"},
	{"a pcie drive the kernel drives", true, dnOnly, RoleDn,
		all(func(n *node) {
			n.invoke(RoleDn, tgt.MethodBdevNvmeDetachController,
				map[string]any{"name": "lab-drive"})
		}, setFile(devDir(labDrive)+"/nvme/nvme0/nvme0c0n1/queue/"+
			"logical_block_size", "4096\n")), blockName, LevelOk,
		"namespace nvme0c0n1 of the nvme driver"},
	{"a pcie drive no one drives", true, dnOnly, RoleDn,
		func(n *node) {
			n.invoke(RoleDn, tgt.MethodBdevNvmeDetachController,
				map[string]any{"name": "lab-drive"})
		}, blockName, LevelWarn, "not read: dnv_tgt has no controller of " +
			"0000:01:00.0 attached"},

	// The write cache.
	{"an aio disk that writes back", false, dnOnly, RoleDn,
		setFile("/sys/dev/block/"+labDevNo+"/queue/write_cache",
			"write back\n"), wcacheName, LevelFail,
		labDisk + " reports a volatile write cache: dnv sends no flush"},
	{"an aio disk that writes through", false, dnOnly, RoleDn, nil,
		wcacheName, LevelOk, labDisk + ": no volatile write cache"},
	{"an aio disk with no write_cache file", false, dnOnly, RoleDn,
		dropFile("/sys/dev/block/" + labDevNo + "/queue/write_cache"),
		wcacheName, LevelWarn, "not read: block device " + labDisk +
			" (259:0) has no"},
	{"an aio disk not there", false, dnOnly, RoleDn,
		func(n *node) { delete(n.tree.devNos, labDisk) }, wcacheName,
		LevelFail, labDisk + " is not there"},
	{"an aio file", false, dnOnly, RoleDn,
		func(n *node) {
			delete(n.tree.devNos, labDisk)
			n.tree.files[labDisk] = ""
			n.tree.cmd("stat -L -c %s|%F "+labDisk,
				"1073741824|regular file\n", "", 0)
		}, wcacheName, LevelWarn, labDisk + " is a file: the file system " +
			"and the device under it are not checked"},
	{"a pcie drive with no volatile write cache", true, dnOnly, RoleDn,
		nil, wcacheName, LevelOk,
		"0000:01:00.0 (bdev lab-driven1): no volatile write cache"},
	{"a pcie drive that reports a volatile write cache", true, dnOnly,
		RoleDn, func(n *node) {
			n.invoke(RoleDn, tgt.MethodBdevNvmeDetachController,
				map[string]any{"name": "lab-drive"})
			n.media.AddDrive(labDrive, 1<<30, 4096).WriteCache = true
			n.invoke(RoleDn, tgt.MethodBdevNvmeAttachController,
				map[string]any{"name": "lab-drive", "trtype": "PCIe",
					"traddr": labDrive})
		}, wcacheName, LevelFail, "0000:01:00.0 (bdev lab-driven1) " +
			"reports a volatile write cache"},
	{"a pcie drive the kernel drives, writing back", true, dnOnly, RoleDn,
		all(func(n *node) {
			n.invoke(RoleDn, tgt.MethodBdevNvmeDetachController,
				map[string]any{"name": "lab-drive"})
		}, setFile(devDir(labDrive)+"/nvme/nvme0/nvme0c0n1/queue/"+
			"write_cache", "write back\n")), wcacheName, LevelFail,
		"0000:01:00.0 (namespace nvme0c0n1 of the nvme driver) reports a " +
			"volatile write cache"},
	{"a pcie drive the kernel drives, writing through", true, dnOnly,
		RoleDn, all(func(n *node) {
			n.invoke(RoleDn, tgt.MethodBdevNvmeDetachController,
				map[string]any{"name": "lab-drive"})
		}, setFile(devDir(labDrive)+"/nvme/nvme0/nvme0c0n1/queue/"+
			"write_cache", "write through\n")), wcacheName, LevelOk,
		"0000:01:00.0 (namespace nvme0c0n1 of the nvme driver): no " +
			"volatile write cache"},
	{"a pcie drive no one drives, its write cache", true, dnOnly, RoleDn,
		func(n *node) {
			n.invoke(RoleDn, tgt.MethodBdevNvmeDetachController,
				map[string]any{"name": "lab-drive"})
		}, wcacheName, LevelWarn, "not read: dnv_tgt has no controller of " +
			"0000:01:00.0 attached, and the nvme driver does not drive it"},
	{"a pcie drive whose probe is busy", true, dnOnly, RoleDn,
		func(n *node) {
			n.fakes[RoleDn].AddFault(tgtfake.Fault{
				Method: tgt.MethodDnvTgtProbeBdev, Code: -int(syscall.EBUSY)})
		}, wcacheName, LevelWarn, "not read: dnv_tgt_probe_bdev: Device " +
			"or resource busy"},
}

// --ignore-write-cache turns the failure of a disk that reports a volatile
// write cache into a warning, so that the check exits 0 when nothing else
// failed; without it the check exits 1.
func TestCheckIgnoreWriteCache(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		n := newNode(t, false, RoleDn)
		n.tree.files["/sys/dev/block/"+labDevNo+"/queue/write_cache"] =
			"write back\n"
		opts := n.opts(RoleDn)
		opts.IgnoreWriteCache = ignore
		rep, err := Check(context.Background(), n.tree.env(), opts)
		if err != nil {
			t.Fatal(err)
		}
		res, _ := resultNamed(rep, wcacheName)
		level, code, says := LevelFail, ExitFailed, "dnv sends no flush"
		if ignore {
			level, code, says = LevelWarn, ExitOk, "passed by "+
				"--ignore-write-cache: a power cut can lose writes"
		}
		if res.Level != level || !strings.Contains(res.Detail, says) ||
			!strings.Contains(res.Fix, "--ignore-write-cache turns this "+
				"failure into a warning") {
			t.Errorf("ignore %v: %s %q (fix %q), want %s holding %q",
				ignore, res.Level, res.Detail, res.Fix, level, says)
		}
		if rep.exitCode() != code || rep.Failures != code {
			t.Errorf("ignore %v: exit %d with %d failures, want %d",
				ignore, rep.exitCode(), rep.Failures, code)
		}
	}
}

// legSrc gives the controller node's check the leg source address addr,
// whose bind answers err.
func legSrc(addr string, err error) func(*node) {
	return func(n *node) {
		n.legSrc = addr
		n.tree.binds[addr] = err
	}
}

func TestCheckRows(t *testing.T) {
	for _, tc := range rowCases {
		n := newNode(t, tc.pcie, tc.roles...)
		if tc.change != nil {
			tc.change(n)
		}
		rep := n.check(tc.role)
		res, ok := resultNamed(rep, tc.row)
		if !ok {
			t.Errorf("%s: no %s row", tc.name, tc.row)
			continue
		}
		if res.Level != tc.level || !strings.Contains(res.Detail, tc.detail) {
			t.Errorf("%s: %s is %s: %q (fix %q), want %s holding %q",
				tc.name, tc.row, res.Level, res.Detail, res.Fix, tc.level,
				tc.detail)
		}
		if res.Level != LevelOk && res.Fix == "" {
			t.Errorf("%s: %s is %s with no fix", tc.name, tc.row, res.Level)
		}
	}
}

// A dnv_tgt of the test build fails the process row with a fix that names
// the product build, the file a release ships, and the role's unit, where
// the agent runs on the product build alone, whatever its settings; where
// it runs on the test build too (agent.TakesTestBuild), the test build of
// the role's settings is ok and one below the role's least max_subsystems
// keeps the settings' fix. One of the product build below that least
// keeps the settings' fix.
func TestProcessRowFixOfABuild(t *testing.T) {
	buildFix := "install the product build of dnv_tgt, the file a release " +
		"ships, and restart dnv-tgt@dn"
	settingsFix := "start it with the role's start-up config"
	testFix, testBelowFix := buildFix, buildFix
	if agent.TakesTestBuild {
		testFix, testBelowFix = "", settingsFix
	}
	for _, tc := range []struct {
		name  string
		opts  tgtfake.Options
		cfg   func(*tgtfake.Config)
		level Level
		fix   string
	}{
		{"test build", tgtfake.Options{Build: tgtfake.BuildTest}, nil,
			testBuildLevel, testFix},
		{"test build, below the limit",
			tgtfake.Options{Build: tgtfake.BuildTest}, maxSubsystems(1),
			LevelFail, testBelowFix},
		{"product build, below the limit",
			tgtfake.Options{Build: tgtfake.BuildProduct}, maxSubsystems(1),
			LevelFail, settingsFix},
	} {
		n := newNode(t, false, RoleDn)
		restartWith(RoleDn, tc.cfg, tc.opts)(n)
		res, ok := resultNamed(n.check(RoleDn), processName)
		fixOk := strings.HasPrefix(res.Fix, tc.fix)
		if tc.fix == "" {
			fixOk = res.Fix == ""
		}
		if !ok || res.Level != tc.level || !fixOk {
			t.Errorf("%s: %s is %s: %q, fix %q, want %s with fix %q",
				tc.name, processName, res.Level, res.Detail, res.Fix,
				tc.level, tc.fix)
		}
	}
}

// A pool too small for the roles says what to do by what node.env asks:
// when it asks enough pages, the node preparation has not run since, or
// failed, and its restart and its journal are the fix; when it asks too
// few, or is not there or unread, the count to set.
func TestHugepagesFix(t *testing.T) {
	nodeEnvPath := DefaultEtcDir + "/" + nodeEnvName
	asks := func(count string) func(*node) {
		return func(n *node) {
			n.tree.files[nodeEnvPath] = setEnv(n.tree.files[nodeEnvPath],
				envHugepages, count)
		}
	}
	rerun := "/etc/dnv/node.env asks DNV_HUGEPAGES=3072, enough: run " +
		"systemctl restart dnv-node-prep, and journalctl -u dnv-node-prep " +
		"says why its last run did not reserve them"
	for _, tc := range []struct {
		name   string
		roles  []string
		role   string
		change func(*node)
		fix    string
	}{
		{"an empty pool, node.env asks enough", dnOnly, RoleDn,
			hugepages("0", "0"), rerun},
		{"a pool below both roles, node.env asks enough", both, RoleCn,
			hugepages("2048", "0"), rerun},
		{"node.env asks too few for both roles", both, RoleDn,
			all(hugepages("0", "0"), asks(`"2048"`)),
			"set DNV_HUGEPAGES of /etc/dnv/node.env to at least 3072 and " +
				"run systemctl restart dnv-node-prep"},
		{"node.env asks no count", cnOnly, RoleCn,
			all(hugepages("0", "0"), asks(`"many"`)),
			"set DNV_HUGEPAGES of /etc/dnv/node.env to at least 2048"},
		{"no node.env", dnOnly, RoleDn,
			all(hugepages("0", "0"), dropFile(nodeEnvPath)),
			"set DNV_HUGEPAGES of /etc/dnv/node.env to at least 1024"},
		{"settings unknown, node.env asks some", cnOnly, RoleCn,
			all(hugepages("0", "0"),
				dropFile(DefaultEtcDir+"/"+tgtEnvName(RoleCn))), rerun},
		{"settings unknown, node.env asks none", cnOnly, RoleCn,
			all(hugepages("0", "0"), asks(`"0"`),
				dropFile(DefaultEtcDir+"/"+tgtEnvName(RoleCn))),
			"set DNV_HUGEPAGES of /etc/dnv/node.env to at least 1 and run"},
	} {
		n := newNode(t, false, tc.roles...)
		tc.change(n)
		n.stop(tc.role)
		res, _ := resultNamed(n.check(tc.role), hugepagesName)
		if res.Level != LevelFail || !strings.HasPrefix(res.Fix, tc.fix) {
			t.Errorf("%s: %s %q, fix %q, want a failure whose fix starts %q",
				tc.name, res.Level, res.Detail, res.Fix, tc.fix)
		}
	}
}

// A disk node's block size under --blk4k: 512-byte blocks pass, 4096-byte
// ones fail; and a disk of another size fails either way.
func TestCheckBlockSizeRule(t *testing.T) {
	for _, tc := range []struct {
		block string
		blk4k bool
		level Level
		says  string
	}{
		{"4096", false, LevelOk, "4096-byte blocks"},
		{"512", true, LevelOk, "512-byte blocks, under --blk4k's adapter"},
		{"4096", true, LevelFail, "--blk4k is for a disk of 512-byte blocks"},
		{"512", false, LevelFail, "which take --blk4k"},
		{"8192", false, LevelFail, "a disk node takes 4096, or 512 under " +
			"--blk4k"},
	} {
		n := newNode(t, false, RoleDn)
		n.tree.files["/sys/dev/block/"+labDevNo+"/queue/logical_block_size"] =
			tc.block + "\n"
		opts := n.opts(RoleDn)
		opts.Blk4k = tc.blk4k
		rep, err := Check(context.Background(), n.tree.env(), opts)
		if err != nil {
			t.Fatal(err)
		}
		res, _ := resultNamed(rep, blockName)
		if res.Level != tc.level || !strings.Contains(res.Detail, tc.says) {
			t.Errorf("%s bytes, blk4k %v: %s %q, want %s holding %q",
				tc.block, tc.blk4k, res.Level, res.Detail, tc.level, tc.says)
		}
	}
	// No disk named, and a kind no agent takes.
	n := newNode(t, false, RoleDn)
	opts := n.opts(RoleDn)
	opts.Disk = ""
	rep, _ := Check(context.Background(), n.tree.env(), opts)
	if res, _ := resultNamed(rep, blockName); res.Level != LevelFail ||
		res.Detail != "no disk named" {
		t.Errorf("no disk: %+v", res)
	}
	opts = n.opts(RoleDn)
	opts.DiskKind = "nbd"
	rep, _ = Check(context.Background(), n.tree.env(), opts)
	if res, _ := resultNamed(rep, blockName); res.Level != LevelFail ||
		!strings.Contains(res.Detail, `--disk-kind "nbd"`) {
		t.Errorf("an unknown kind: %+v", res)
	}
}

// Exit statuses: 0 with warnings alone, 1 with a failure, 2 when the check
// could not run; and the two output forms. An unprepared node, with no
// hugepage and no dnv_tgt, fails and says why, in either form.
func TestCheckExitsAndPrints(t *testing.T) {
	run := func(n *node, opts CheckOptions, output string) (string, error) {
		var out bytes.Buffer
		err := RunCheck(context.Background(), n.tree.env(), opts, output,
			&out)
		return out.String(), err
	}
	for _, role := range both {
		n := newNode(t, false, role)
		hugepages("0", "0")(n)
		n.stop(role)
		var exit *ExitError
		out, err := run(n, n.opts(role), OutputText)
		if !errors.As(err, &exit) || exit.Code != ExitFailed {
			t.Errorf("%s: %v, want exit %d", role, err, ExitFailed)
		}
		for _, want := range []string{"dnv-agent check " + role + "\n",
			"FAIL  hugepages: 0 x 2 MiB (0 MiB) reserved",
			"      fix: /etc/dnv/node.env asks DNV_HUGEPAGES=3072, enough: " +
				"run systemctl restart dnv-node-prep",
			"FAIL  dnv_tgt process: no answer on ",
			"WARN  memlock limit: not read",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: text report lacks %q:\n%s", role, want, out)
			}
		}
		out, err = run(n, n.opts(role), OutputJson)
		var rep Report
		if jsonErr := json.Unmarshal([]byte(out), &rep); jsonErr != nil {
			t.Fatalf("%s: json report: %v %v\n%s", role, err, jsonErr, out)
		}
		if !errors.As(err, &exit) || exit.Code != ExitFailed {
			t.Errorf("%s: json: %v, want exit %d", role, err, ExitFailed)
		}
		if rep.Role != role || rep.Failures != 2 {
			t.Errorf("%s: json report: %+v", role, rep)
		}
		// A warning alone exits 0.
		n = newNode(t, false, role)
		dropFile(DefaultEtcDir + "/" + nodeEnvName)(n)
		if _, err := run(n, n.opts(role), OutputText); err != nil {
			t.Errorf("%s: a warning alone: %v", role, err)
		}
	}

	// The report's forms and its exit status, of a report with a warning
	// and of one with a failure.
	warned := &Report{Role: RoleCn}
	warned.add(Result{Name: "a fact", Level: LevelOk, Detail: "as wanted"})
	warned.add(Result{Name: "a setting", Level: LevelWarn,
		Detail: "60 seconds: not the tested 30", Fix: "set it to 30"})
	var text bytes.Buffer
	if err := warned.write(&text, OutputText); err != nil {
		t.Fatal(err)
	}
	want := "dnv-agent check cn\n" +
		"ok    a fact: as wanted\n" +
		"WARN  a setting: 60 seconds: not the tested 30\n" +
		"      fix: set it to 30\n" +
		"0 failures, 1 warning\n"
	if text.String() != want {
		t.Errorf("text report:\n%s\nwant:\n%s", text.String(), want)
	}
	if code := warned.exitCode(); code != ExitOk {
		t.Errorf("a warning alone exits %d, want %d", code, ExitOk)
	}
	failed := &Report{Role: RoleDn}
	failed.add(Result{Name: "a fact", Level: LevelFail, Detail: "missing",
		Fix: "add it"})
	var js bytes.Buffer
	if err := failed.write(&js, OutputJson); err != nil {
		t.Fatal(err)
	}
	var rep Report
	if err := json.Unmarshal(js.Bytes(), &rep); err != nil {
		t.Fatalf("json report: %v\n%s", err, js.String())
	}
	if rep.Role != RoleDn || rep.Failures != 1 || len(rep.Results) != 1 ||
		rep.Results[0].Fix != "add it" {
		t.Errorf("json report: %+v", rep)
	}
	if code := failed.exitCode(); code != ExitFailed {
		t.Errorf("a failure exits %d, want %d", code, ExitFailed)
	}

	var exit *ExitError
	n := newNode(t, false, RoleCn)
	n.tree.euid = 1000
	_, err := run(n, n.opts(RoleCn), OutputText)
	if !errors.As(err, &exit) || exit.Code != ExitNotRun {
		t.Errorf("not root: %v, want exit %d", err, ExitNotRun)
	}
	if len(n.tree.reads)+len(n.tree.commands) != 0 ||
		len(n.fakes[RoleCn].Calls()) != 0 {
		t.Errorf("a check not run as root read the node: %v %v %v",
			n.tree.reads, n.tree.commands, n.fakes[RoleCn].Calls())
	}
	n.tree.euid = 0
	_, err = run(n, n.opts(RoleCn), "yaml")
	if !errors.As(err, &exit) || exit.Code != ExitNotRun {
		t.Errorf("--output yaml: %v, want exit %d", err, ExitNotRun)
	}
	opts := n.opts(RoleCn)
	opts.Role = "host"
	_, err = run(n, opts, OutputText)
	if !errors.As(err, &exit) || exit.Code != ExitNotRun ||
		!strings.Contains(err.Error(), `"host"`) {
		t.Errorf("an unknown role: %v, want exit %d naming it", err,
			ExitNotRun)
	}
}

// The node check reads; it changes nothing on the node that outlasts it: it
// writes no file, starts no child, runs only stat and readlink, and calls
// dnv_tgt's reads alone; a controller node's leg source address is tested
// by a bind, which leaves nothing behind.
func TestCheckChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		pcie   bool
		role   string
		legSrc string
	}{{false, RoleDn, ""}, {true, RoleDn, ""}, {false, RoleCn, ""},
		{false, RoleCn, "192.0.2.31"}} {
		n := newNode(t, tc.pcie, both...)
		if tc.legSrc != "" {
			legSrc(tc.legSrc, nil)(n)
		}
		for _, f := range n.fakes {
			f.ResetCalls()
		}
		n.check(tc.role)
		tr := n.tree
		if len(tr.written) != 0 {
			t.Errorf("%s: wrote %v", tc.role, tr.written)
		}
		for _, line := range tr.commands {
			if !strings.HasPrefix(line, "stat ") &&
				!strings.HasPrefix(line, "readlink ") {
				t.Errorf("%s: ran %q", tc.role, line)
			}
		}
		for role, f := range n.fakes {
			if m := f.Mutations(); len(m) != 0 {
				t.Errorf("%s: changed the %s dnv_tgt: %v", tc.role, role,
					tgtfake.Methods(m))
			}
			if role != tc.role && len(f.Calls()) != 0 {
				t.Errorf("%s: called the %s dnv_tgt: %v", tc.role, role,
					tgtfake.Methods(f.Calls()))
			}
		}
	}
}

// The defaults of the options: the role's socket, the program and the
// settings directory as the kit installs them, and on a disk node an aio
// disk.
func TestCheckDefaults(t *testing.T) {
	for _, role := range both {
		opts := CheckOptions{Role: role}.withDefaults()
		want := CheckOptions{Role: role,
			TgtSocket: "/run/dnv-tgt-" + role + "/tgt.sock",
			TgtBinary: "/usr/local/bin/dnv_tgt", EtcDir: "/etc/dnv"}
		if role == RoleDn {
			want.DiskKind = DiskKindAio
		}
		if opts != want {
			t.Errorf("%s: %+v, want %+v", role, opts, want)
		}
	}
	given := CheckOptions{Role: RoleDn, DiskKind: DiskKindPcie,
		TgtSocket: "/s", TgtBinary: "/b", EtcDir: "/e"}
	if opts := given.withDefaults(); opts != given {
		t.Errorf("given values: %+v, want %+v", opts, given)
	}
}
