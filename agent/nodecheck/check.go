package nodecheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// The roles the node check checks a node for: the disk node's and the
// controller node's agent.
const (
	RoleDn = "dn"
	RoleCn = "cn"
)

// The kinds of a disk node agent's disk, as its --disk-kind names them: a
// file or a block device dnv_tgt opens through aio, or an NVMe drive at a
// PCI address that dnv_tgt drives in user space through vfio-pci.
const (
	DiskKindAio  = "aio"
	DiskKindPcie = "pcie"
)

// Env is what the node check and the gather read the node through: the
// process's one OsClient, the effective user id, and the clock. Each reads
// the node's dnv_tgt through a client of agent/tgt of its own, on the
// socket its options name.
type Env struct {
	Oc   common.OsClient
	Euid func() int
	Now  func() time.Time
}

// CheckOptions are what a node check is asked for: the role; the disk node
// agent's --disk, --disk-kind and --blk4k; the controller node agent's
// --leg-src-addr ("" for none); the role's dnv_tgt socket (--tgt-socket;
// "" for DefaultTgtSocket); the program the role's unit starts ("" for
// DefaultTgtBinary); the directory of the node's settings files of dnv_tgt
// ("" for DefaultEtcDir); and, on a disk node, --ignore-write-cache, which
// passes a disk that reports a volatile write cache with a warning.
type CheckOptions struct {
	Role             string
	Disk             string
	DiskKind         string
	Blk4k            bool
	LegSrcAddr       string
	TgtSocket        string
	TgtBinary        string
	EtcDir           string
	IgnoreWriteCache bool
}

// withDefaults is opts with every value left empty given its default: the
// role's socket, the program and the settings directory as the kit installs
// them, and on a disk node an aio disk.
func (opts CheckOptions) withDefaults() CheckOptions {
	if opts.TgtSocket == "" {
		opts.TgtSocket = DefaultTgtSocket(opts.Role)
	}
	if opts.TgtBinary == "" {
		opts.TgtBinary = DefaultTgtBinary
	}
	if opts.EtcDir == "" {
		opts.EtcDir = DefaultEtcDir
	}
	if opts.Role == RoleDn && opts.DiskKind == "" {
		opts.DiskKind = DiskKindAio
	}
	return opts
}

// checkTgtTimeout bounds each call the node check makes to dnv_tgt, but the
// probe of a drive's namespace, which takes tgt.ProbeTimeout of its own.
const checkTgtTimeout = 10 * time.Second

// The threads of a controller node's dnv_tgt that do IO through one
// controller besides the poll-group thread of each core of its mask, each
// on an IO queue pair of its own (dataplane.md, Known limits): through a
// leg's controller, the app thread, which loads the slice stores, and the
// mirror's two owner threads; through a clone's source controller, the app
// thread, which copies the clone's clusters. A target refuses the queue
// pairs above its transport's max_io_qpairs_per_ctrlr, and the thread's IO
// through that controller fails.
const (
	cnLegIoExtraThreads   = 3
	cnCloneIoExtraThreads = 1
)

// The node's files the check reads besides the settings: the pool of 2 MiB
// hugepages, the kernel's memory summary, the online cores, and the PCI
// devices, drivers and IOMMU groups.
const (
	hugepagesDir   = "/sys/kernel/mm/hugepages/hugepages-2048kB"
	hugepageMb     = 2
	hugepageKb     = 2048
	meminfoPath    = "/proc/meminfo"
	cpuOnlinePath  = "/sys/devices/system/cpu/online"
	pciDevicesDir  = "/sys/bus/pci/devices"
	pciDriversDir  = "/sys/bus/pci/drivers"
	iommuGroupsDir = "/sys/kernel/iommu_groups"
	vfioDriver     = "vfio-pci"
)

// RunCheck is `dnv-agent check dn|cn` (dnagent.md CM5): it runs the check,
// prints the report on w in the form output names, and returns nil when
// nothing failed, an ExitError of ExitFailed when a result failed, and one
// of ExitNotRun when the check could not run.
func RunCheck(
	ctx context.Context,
	env Env,
	opts CheckOptions,
	output string,
	w io.Writer,
) error {
	if output != OutputText && output != OutputJson {
		return notRun("--output must be %s or %s, got %q", OutputText,
			OutputJson, output)
	}
	rep, err := Check(ctx, env, opts)
	if err != nil {
		return &ExitError{Code: ExitNotRun, Err: err}
	}
	if err := rep.write(w, output); err != nil {
		return &ExitError{Code: ExitNotRun, Err: err}
	}
	if code := rep.exitCode(); code != ExitOk {
		return &ExitError{Code: code}
	}
	return nil
}

// Check reads the node for the role opts names (dnagent.md CM5): the role's
// settings file and the running process's command line against it, the
// hugepages, the core mask, the memlock limit, the program, the process on
// the role's socket (agent.CheckDataPlane), the transport caps, on a
// controller node given a leg source address that address, and on a disk
// node the IOMMU and the vfio-pci binding of a pcie disk, the disk's block
// size and its volatile write cache. Every call to dnv_tgt is a read. It returns an error,
// and no report, only when it cannot run: not root, or a role it does not
// know. A read that fails is a result, never the check's error.
func Check(ctx context.Context, env Env, opts CheckOptions) (*Report, error) {
	if opts.Role != RoleDn && opts.Role != RoleCn {
		return nil, fmt.Errorf("no node check for role %q", opts.Role)
	}
	if env.Euid() != 0 {
		return nil, errors.New("the node check runs as root: the socket " +
			"of dnv_tgt and several of its reads are root's alone")
	}
	opts = opts.withDefaults()
	c := &checker{env: env, opts: opts, cmd: agent.NewCmd(env.Oc),
		rep: &Report{Role: opts.Role}}
	c.client = tgt.New(opts.TgtSocket, tgt.Options{Conns: 1,
		Timeout: checkTgtTimeout})
	defer c.client.Close()
	c.read(ctx)
	c.rep.add(c.settingsRow(ctx))
	c.rep.add(c.hugepagesRow(ctx))
	c.rep.add(c.coreMaskRow(ctx))
	c.rep.add(c.memlockRow(ctx))
	c.rep.add(c.binaryRow(ctx))
	c.rep.add(c.processRow())
	c.rep.add(c.capsRow())
	if opts.Role == RoleCn && opts.LegSrcAddr != "" {
		c.rep.add(c.legSrcRow(ctx))
	}
	if opts.Role == RoleDn {
		if opts.DiskKind == DiskKindPcie {
			c.rep.add(c.iommuRow(ctx))
			c.rep.add(c.vfioRow(ctx))
		}
		c.rep.add(c.blockRow(ctx))
		c.rep.add(c.wcacheRow(ctx))
	}
	return c.rep, nil
}

// checker is one node check: what it reads through, what it was asked, the
// files and the process it read first, and the report it builds.
type checker struct {
	env    Env
	opts   CheckOptions
	cmd    *agent.Cmd
	rep    *Report
	client *tgt.Client

	// own is the role's files, peer the other role's, which a machine that
	// runs both roles holds too; node is the node preparation's settings.
	own, peer roleFiles
	node      envRead
	// info is what the role's dnv_tgt says of itself, nil when it did not
	// answer; refusal is agent.CheckDataPlane's, tgtErr a read of it that
	// failed.
	info    *tgt.TgtInfo
	refusal string
	tgtErr  error
}

// envRead is one settings file: there is false when the file is not there,
// err a read or a line that failed, values its settings.
type envRead struct {
	path   string
	there  bool
	values map[string]string
	err    error
}

// roleFiles are a role's files in the settings directory: its settings,
// read into set when they mean something to dnv_tgt (else setErr says
// why), and its start-up config.
type roleFiles struct {
	role   string
	env    envRead
	set    *tgtSettings
	setErr error
	// cfgPath is the start-up config, cfg its reading, nil when cfgThere is
	// false or cfgErr says why it could not be read.
	cfgPath  string
	cfgThere bool
	cfg      *startupConfig
	cfgErr   error
}

// settingsBroken says why the role's settings are not known: "" when they
// are.
func (r *roleFiles) settingsBroken() string {
	switch {
	case r.set != nil:
		return ""
	case r.env.err != nil:
		return r.env.err.Error()
	case !r.env.there:
		return r.env.path + " is not there"
	}
	return r.setErr.Error()
}

// read reads what several rows judge: both roles' files, the node
// preparation's settings, and the role's process.
func (c *checker) read(ctx context.Context) {
	c.own = c.readRole(ctx, c.opts.Role)
	c.peer = c.readRole(ctx, otherRole(c.opts.Role))
	c.node = c.readEnv(ctx, path.Join(c.opts.EtcDir, nodeEnvName))
	role := agent.DataPlaneCn
	if c.opts.Role == RoleDn {
		role = agent.DataPlaneDn
	}
	c.info, c.refusal, c.tgtErr = agent.CheckDataPlane(ctx, c.client, role)
}

func otherRole(role string) string {
	if role == RoleDn {
		return RoleCn
	}
	return RoleDn
}

func (c *checker) readRole(ctx context.Context, role string) roleFiles {
	r := roleFiles{role: role,
		env:     c.readEnv(ctx, path.Join(c.opts.EtcDir, tgtEnvName(role))),
		cfgPath: path.Join(c.opts.EtcDir, tgtConfigName(role))}
	if r.env.there && r.env.err == nil {
		r.set, r.setErr = parseTgtSettings(r.env.values)
	}
	text, there, err := c.readFile(ctx, r.cfgPath)
	r.cfgThere = there
	switch {
	case err != nil:
		r.cfgErr = err
	case there:
		r.cfg, r.cfgErr = parseStartupConfig(text)
	}
	return r
}

func (c *checker) readEnv(ctx context.Context, p string) envRead {
	e := envRead{path: p}
	text, there, err := c.readFile(ctx, p)
	e.there = there
	switch {
	case err != nil:
		e.err = err
	case there:
		e.values, e.err = parseEnvFile(text)
	}
	return e
}

// readFile reads a file in the check's own process under the soft timeout
// (dnagent.md SH15). there is false only for a file that does not exist.
func (c *checker) readFile(
	ctx context.Context,
	p string,
) (string, bool, error) {
	cctx, cancel := agent.CmdCtx(ctx)
	defer cancel()
	data, err := c.env.Oc.ReadFile(cctx, p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read %s: %w", p, err)
	}
	return data, true, nil
}

// readDir lists a directory in the check's own process under the soft
// timeout. there is false only for a directory that does not exist.
func (c *checker) readDir(
	ctx context.Context,
	p string,
) ([]string, bool, error) {
	cctx, cancel := agent.CmdCtx(ctx)
	defer cancel()
	names, err := c.env.Oc.ReadDir(cctx, p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("list %s: %w", p, err)
	}
	return names, true, nil
}

// unit is the role's instance of the dnv_tgt unit.
func (c *checker) unit() string { return "dnv-tgt@" + c.opts.Role }

// restartAdvice is how a role's dnv_tgt is restarted without loss
// (dataplane.md DP5).
func (c *checker) restartAdvice() string {
	if c.opts.Role == RoleDn {
		return "restart " + c.unit() + " one disk node machine at a " +
			"time, so that no mirror loses two legs"
	}
	return "hand this controller node's primaries over, then restart " +
		c.unit()
}

// notReadSettings is the warning of a row that judges by the role's
// settings when they are not known.
func (c *checker) notReadSettings(name string) Result {
	return Result{Name: name, Level: LevelWarn,
		Detail: "not read: the role's settings are not known (" +
			settingsName + ")",
		Fix: "correct the settings, then check again"}
}

// notRunning is the warning of a row that reads the role's process when it
// did not answer.
func (c *checker) notRunning(name string) Result {
	return Result{Name: name, Level: LevelWarn,
		Detail: "not read: the role's dnv_tgt does not answer (" +
			processName + ")",
		Fix: "start it, then check again"}
}

// The rows' names.
const (
	settingsName  = "dnv_tgt settings"
	hugepagesName = "hugepages"
	coreMaskName  = "core mask"
	memlockName   = "memlock limit"
	binaryName    = "dnv_tgt binary"
	processName   = "dnv_tgt process"
	capsName      = "transport caps"
	legSrcName    = "leg source address"
	iommuName     = "IOMMU"
	vfioName      = "vfio-pci binding"
	blockName     = "disk block size"
	wcacheName    = "disk write cache"
)

// settingsRow is the role's settings file, which the role's unit starts
// dnv_tgt with (dataplane.md DP6), and, when the role's process runs, its
// command line against it: a process started with other settings warns,
// since its next start takes the file's.
func (c *checker) settingsRow(ctx context.Context) Result {
	res := Result{Name: settingsName}
	o := &c.own
	shipped := "deploy/dnv/" + tgtEnvName(o.role)
	switch {
	case o.env.err == nil && !o.env.there:
		res.Level, res.Detail = LevelFail, o.env.path+" is not there"
		res.Fix = "install " + shipped + " as " + o.env.path + ", with " +
			"this machine's core mask, memory and PCI devices"
		return res
	case o.set == nil:
		res.Level = LevelFail
		res.Detail = o.env.path + ": " + o.settingsBroken()
		res.Fix = "correct " + o.env.path + ": NAME=value lines that set " +
			envCpuMask + ", " + envMemMb + " and " + envPci + ", as " +
			shipped + " shows"
		return res
	}
	file := o.env.path + ": " + o.set.args()
	if c.info == nil {
		res.Level, res.Detail = LevelOk, file
		return res
	}
	cmdline := fmt.Sprintf("/proc/%d/cmdline", c.info.Pid)
	text, there, err := c.readFile(ctx, cmdline)
	if err == nil && !there {
		err = fmt.Errorf("%s is not there", cmdline)
	}
	if err != nil {
		res.Level = LevelWarn
		res.Detail = fmt.Sprintf("not read: the command line of the "+
			"running dnv_tgt (pid %d): %v; %s", c.info.Pid, err, file)
		res.Fix = "read " + cmdline + " by hand and compare it with " +
			o.env.path
		return res
	}
	argv := strings.Split(strings.TrimRight(text, "\x00"), "\x00")
	if diff := o.set.differences(parseTgtArgs(argv)); diff != "" {
		res.Level = LevelWarn
		res.Detail = fmt.Sprintf("%s; the running dnv_tgt (pid %d) runs "+
			"with %s instead: its next start takes the file's", file,
			c.info.Pid, diff)
		res.Fix = c.restartAdvice() + ", or put the running values " +
			"back in " + o.env.path
		return res
	}
	res.Level = LevelOk
	res.Detail = fmt.Sprintf("%s, as the running dnv_tgt (pid %d) runs",
		file, c.info.Pid)
	return res
}

// hugepagesRow is the pool of 2 MiB hugepages against the hugepage memory
// of the roles this machine runs (DNV_TGT_MEM_MB of each role's settings):
// a pool below their sum fails, and so does, while the role's process does
// not run, a pool whose free pages its start would not find. A default
// hugepage size other than 2 MiB, and a pool other than node.env's count,
// warn.
func (c *checker) hugepagesRow(ctx context.Context) Result {
	res := Result{Name: hugepagesName}
	nodeEnv := c.node.path
	readCount := func(name string) (uint64, Result, bool) {
		p := hugepagesDir + "/" + name
		text, there, err := c.readFile(ctx, p)
		switch {
		case err != nil:
			return 0, Result{Name: res.Name, Level: LevelWarn,
				Detail: "not read: " + err.Error(),
				Fix:    "read " + p + " by hand"}, false
		case !there:
			return 0, Result{Name: res.Name, Level: LevelFail,
				Detail: "this kernel has no pool of 2 MiB hugepages (" +
					hugepagesDir + ")",
				Fix: "run a kernel with hugetlbfs and 2 MiB hugepages"}, false
		}
		v, perr := strconv.ParseUint(strings.TrimSpace(text), 10, 64)
		if perr != nil {
			return 0, Result{Name: res.Name, Level: LevelWarn,
				Detail: fmt.Sprintf("not read: %s reads %q", p,
					strings.TrimSpace(text)),
				Fix: "read " + p + " by hand"}, false
		}
		return v, Result{}, true
	}
	pages, bad, ok := readCount("nr_hugepages")
	if !ok {
		return bad
	}
	free, bad, ok := readCount("free_hugepages")
	if !ok {
		return bad
	}
	// poolFix is the fix of a pool below wantPages: when node.env asks
	// that many already, the node preparation has not run since, or
	// failed; else node.env asks too few.
	poolFix := func(wantPages uint64) string {
		asked, err := strconv.ParseUint(
			strings.TrimSpace(c.node.values[envHugepages]), 10, 64)
		if c.node.err == nil && err == nil && asked >= wantPages {
			return fmt.Sprintf("%s asks %s=%d, enough: run systemctl "+
				"restart dnv-node-prep, and journalctl -u "+
				"dnv-node-prep says why its last run did not reserve "+
				"them", nodeEnv, envHugepages, asked)
		}
		return fmt.Sprintf("set %s of %s to at least %d and run "+
			"systemctl restart dnv-node-prep", envHugepages, nodeEnv,
			wantPages)
	}
	pool := fmt.Sprintf("%d x 2 MiB (%d MiB) reserved, %d free", pages,
		pages*hugepageMb, free)
	if c.own.set == nil {
		if pages == 0 {
			res.Level = LevelFail
			res.Detail = "0 x 2 MiB reserved: dnv_tgt takes its memory " +
				"from them"
			res.Fix = poolFix(1)
			return res
		}
		r := c.notReadSettings(res.Name)
		r.Detail += "; " + pool
		return r
	}
	need := c.own.set.memMb
	roles := fmt.Sprintf("the %s role's %d MiB", c.own.role, need)
	if c.peer.set != nil {
		need += c.peer.set.memMb
		roles = fmt.Sprintf("the %d MiB of both roles (%s %d, %s %d)",
			need, c.own.role, c.own.set.memMb, c.peer.role,
			c.peer.set.memMb)
	}
	if pages*hugepageMb < need {
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s, below %s (%s)", pool, roles, envMemMb)
		res.Fix = poolFix((need + hugepageMb - 1) / hugepageMb)
		return res
	}
	if c.info == nil && free*hugepageMb < c.own.set.memMb {
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s: the %s role's dnv_tgt does not "+
			"run, and its start takes %d MiB", pool, c.own.role,
			c.own.set.memMb)
		res.Fix = fmt.Sprintf("free the pages another process holds "+
			"(an SPDK process left behind among them), or raise %s of "+
			"%s and run systemctl restart dnv-node-prep", envHugepages,
			nodeEnv)
		return res
	}
	res.Level, res.Detail = LevelOk, pool+"; it holds "+roles
	var warns, fixes []string
	meminfo, there, err := c.readFile(ctx, meminfoPath)
	size, sizeOk := meminfoValue(meminfo, "Hugepagesize")
	switch {
	case err != nil || !there || !sizeOk:
		warns = append(warns, "not read: the default hugepage size of "+
			meminfoPath)
		fixes = append(fixes, "read Hugepagesize of "+meminfoPath+
			" by hand")
	case size != hugepageKb:
		warns = append(warns, fmt.Sprintf("the kernel's default hugepage "+
			"size is %d kB, and dnv_tgt takes its memory from a hugetlbfs "+
			"mount of 2 MiB pages", size))
		fixes = append(fixes, "boot with default_hugepagesz=2M, or mount "+
			"a hugetlbfs with pagesize=2M")
	}
	switch want, ok := c.node.values[envHugepages]; {
	case c.node.err != nil || c.node.there && !ok:
		warns = append(warns, "not read: "+envHugepages+" of "+nodeEnv)
		fixes = append(fixes, "correct "+nodeEnv+", as deploy/dnv/"+
			nodeEnvName+" shows")
	case !c.node.there:
		warns = append(warns, nodeEnv+" is not there: no node "+
			"preparation reserves the pool at the next boot")
		fixes = append(fixes, "install deploy/dnv/"+nodeEnvName+" as "+
			nodeEnv+" and enable dnv-node-prep")
	case strings.TrimSpace(want) != strconv.FormatUint(pages, 10):
		warns = append(warns, fmt.Sprintf("%s asks %s=%s: the node "+
			"preparation has not run since it changed, or failed",
			nodeEnv, envHugepages, want))
		fixes = append(fixes, "systemctl restart dnv-node-prep; "+
			"journalctl -u dnv-node-prep says why it failed")
	}
	if len(warns) > 0 {
		res.Level = LevelWarn
		res.Detail = strings.Join(warns, "; ") + "; " + res.Detail
		res.Fix = strings.Join(fixes, "; ")
	}
	return res
}

// coreMaskRow is the role's core mask (DNV_TGT_CPUMASK): every core online,
// and on a machine that runs both roles, no core of the other role's mask,
// since each reactor polls its core all the time.
func (c *checker) coreMaskRow(ctx context.Context) Result {
	res := Result{Name: coreMaskName}
	if c.own.set == nil {
		return c.notReadSettings(res.Name)
	}
	mask, cores := c.own.set.mask, c.own.set.cores
	text, there, err := c.readFile(ctx, cpuOnlinePath)
	if err == nil && !there {
		err = fmt.Errorf("%s is not there", cpuOnlinePath)
	}
	var online []int
	if err == nil {
		online, err = parseCPUList(text)
	}
	if err != nil {
		res.Level, res.Detail = LevelWarn, "not read: the online cores: "+
			err.Error()
		res.Fix = "read " + cpuOnlinePath + " by hand"
		return res
	}
	var offline []int
	for _, core := range cores {
		if !containsInt(online, core) {
			offline = append(offline, core)
		}
	}
	if len(offline) > 0 {
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s names %s %s, not online here "+
			"(online: %s)", mask, plural(len(offline), "core"),
			coresText(offline), coresText(online))
		res.Fix = "name online cores in " + envCpuMask + " of " +
			c.own.env.path
		return res
	}
	res.Level = LevelOk
	res.Detail = fmt.Sprintf("%s: %s %s, online", mask,
		plural(len(cores), "core"), coresText(cores))
	if c.peer.set == nil {
		return res
	}
	var shared []int
	for _, core := range cores {
		if containsInt(c.peer.set.cores, core) {
			shared = append(shared, core)
		}
	}
	if len(shared) > 0 {
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s shares %s %s with the %s role's "+
			"mask %s (%s): the two processes' reactors poll one core",
			mask, plural(len(shared), "core"), coresText(shared),
			c.peer.role, c.peer.set.mask, c.peer.env.path)
		res.Fix = "give each role's " + envCpuMask + " cores of its own"
		return res
	}
	res.Detail += fmt.Sprintf(", apart from the %s role's mask %s",
		c.peer.role, c.peer.set.mask)
	return res
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// memlockRow is the limit of locked memory of the role's running process:
// vfio-pci pins the memory a pcie drive's DMA reaches, which a process
// without CAP_IPC_LOCK may lock only up to its limit, so a process that
// takes pcie drives fails below its hugepage memory. Root's process holds
// the capability, as the kit's unit runs it.
func (c *checker) memlockRow(ctx context.Context) Result {
	res := Result{Name: memlockName}
	if c.info == nil {
		return c.notRunning(res.Name)
	}
	pid := c.info.Pid
	statusPath := fmt.Sprintf("/proc/%d/status", pid)
	limitsPath := fmt.Sprintf("/proc/%d/limits", pid)
	status, there, err := c.readFile(ctx, statusPath)
	var capLock bool
	if err == nil && there {
		capLock, err = hasCapIpcLock(status)
	}
	var limit uint64
	var unlimited bool
	if err == nil && there {
		var limits string
		limits, there, err = c.readFile(ctx, limitsPath)
		if err == nil && there {
			limit, unlimited, err = memlockLimit(limits)
		}
	}
	if err == nil && !there {
		err = fmt.Errorf("pid %d has gone", pid)
	}
	if err != nil {
		res.Level = LevelWarn
		res.Detail = fmt.Sprintf("not read: the limits of dnv_tgt (pid "+
			"%d): %v", pid, err)
		res.Fix = "read " + statusPath + " and " + limitsPath + " by hand"
		return res
	}
	limitText := fmt.Sprintf("%d bytes", limit)
	if unlimited {
		limitText = "unlimited"
	}
	switch {
	case capLock:
		res.Level = LevelOk
		res.Detail = fmt.Sprintf("dnv_tgt (pid %d) holds CAP_IPC_LOCK: "+
			"no limit of locked memory binds it (limit %s)", pid, limitText)
		return res
	case unlimited:
		res.Level = LevelOk
		res.Detail = fmt.Sprintf("dnv_tgt (pid %d): unlimited", pid)
		return res
	case c.own.set == nil:
		r := c.notReadSettings(res.Name)
		r.Detail += fmt.Sprintf("; dnv_tgt (pid %d) runs without "+
			"CAP_IPC_LOCK under a limit of %s", pid, limitText)
		return r
	}
	mem := c.own.set.memMb << 20
	switch {
	case limit >= mem:
		res.Level = LevelOk
		res.Detail = fmt.Sprintf("dnv_tgt (pid %d): %s, not below its "+
			"%d MiB", pid, limitText, c.own.set.memMb)
	case len(c.own.set.allowed) > 0:
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("dnv_tgt (pid %d) runs without "+
			"CAP_IPC_LOCK under a limit of locked memory of %s, below its "+
			"%d MiB: vfio-pci pins the memory its pcie drives reach",
			pid, limitText, c.own.set.memMb)
		res.Fix = "run dnv_tgt as root, as the kit's unit does, or set " +
			"LimitMEMLOCK=infinity in its unit"
	default:
		res.Level = LevelOk
		res.Detail = fmt.Sprintf("dnv_tgt (pid %d): %s without "+
			"CAP_IPC_LOCK, which binds only a process that takes pcie "+
			"drives, and this one takes none", pid, limitText)
	}
	return res
}

// binaryRow is the program the role's unit starts: a file someone may run,
// and, while the role's process runs, the file that process runs and the
// version it answers. A process whose file was replaced since its start (an
// upgrade not yet applied), or that runs another file, warns.
func (c *checker) binaryRow(ctx context.Context) Result {
	res := Result{Name: binaryName}
	bin := c.opts.TgtBinary
	stdout, stderr, exitCode, err := c.cmd.Run(ctx, "stat", "-L", "-c",
		"%F|%a", bin)
	if err != nil {
		text := strings.TrimSpace(stderr)
		if text == "" {
			text = err.Error()
		}
		if exitCode == -1 {
			res.Level, res.Detail = LevelWarn, "not read: stat "+bin+": "+text
			res.Fix = "check " + bin + " by hand"
			return res
		}
		res.Level, res.Detail = LevelFail, text
		res.Fix = "install the release's dnv_tgt as " + bin + ", mode 0755"
		return res
	}
	kind, mode, _ := strings.Cut(strings.TrimSpace(stdout), "|")
	perm, perr := strconv.ParseUint(mode, 8, 32)
	switch {
	case kind != "regular file":
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s is a %s, not a program", bin, kind)
		res.Fix = "install the release's dnv_tgt as " + bin + ", mode 0755"
		return res
	case perr != nil || perm&0o111 == 0:
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s has mode %s: no one may run it", bin,
			mode)
		res.Fix = "chmod 0755 " + bin
		return res
	}
	detail := fmt.Sprintf("%s, mode %s", bin, mode)
	if c.info == nil {
		res.Level, res.Detail = LevelOk, detail
		return res
	}
	pid := c.info.Pid
	exePath := fmt.Sprintf("/proc/%d/exe", pid)
	exe, _, _, err := c.cmd.Run(ctx, "readlink", exePath)
	var want string
	if err == nil {
		want, _, _, err = c.cmd.Run(ctx, "readlink", "-f", bin)
	}
	if err != nil {
		res.Level = LevelWarn
		res.Detail = fmt.Sprintf("not read: the file the running dnv_tgt "+
			"(pid %d) runs: %v; %s", pid, err, detail)
		res.Fix = "compare readlink " + exePath + " with " + bin + " by hand"
		return res
	}
	exe, want = strings.TrimSpace(exe), strings.TrimSpace(want)
	switch {
	case exe == want+" (deleted)":
		res.Level = LevelWarn
		res.Detail = fmt.Sprintf("%s; the running dnv_tgt (pid %d) runs "+
			"the file %s replaced since its start: its next start runs "+
			"the new one", detail, pid, bin)
		res.Fix = c.restartAdvice()
	case exe != want:
		res.Level = LevelWarn
		res.Detail = fmt.Sprintf("%s; the running dnv_tgt (pid %d) runs "+
			"%s, another file", detail, pid, exe)
		res.Fix = "start the role's dnv_tgt from " + bin + ", the " +
			"program its unit starts"
	default:
		res.Level = LevelOk
		res.Detail = fmt.Sprintf("%s, which the running dnv_tgt (pid %d) "+
			"runs, version %s", detail, pid, c.info.Version)
	}
	return res
}

// processRow is the role's process on its socket (dataplane.md DP18, DP19):
// it answers dnv_tgt_get_info with an API version the agent is built for
// and a build the agent of this binary runs on (agent.BuildRefusal), and
// carries the role's settings, as the agent requires before it trusts it
// (agent.CheckDataPlane). Its version is the version of the program it
// runs, and its detail names its build.
func (c *checker) processRow() Result {
	res := Result{Name: processName}
	sock, unit := c.opts.TgtSocket, c.unit()
	switch {
	case c.info == nil:
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("no answer on %s: %v", sock, c.tgtErr)
		res.Fix = "start it: systemctl start " + unit + "; journalctl -u " +
			unit + " says why it does not run"
	case c.tgtErr != nil:
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("dnv_tgt %s answers on %s, but not the "+
			"read of its settings: %v", c.info.Version, sock, c.tgtErr)
		res.Fix = "journalctl -u " + unit + " says what it does"
	case c.refusal != "" && !tgt.APIVersionSupported(c.info.APIVersion):
		res.Level, res.Detail = LevelFail, c.refusal
		res.Fix = "install the dnv_tgt and the dnv-agent of one release"
	case c.refusal != "" && agent.BuildRefusal(c.info) != "":
		res.Level, res.Detail = LevelFail, c.refusal
		res.Fix = "install the product build of dnv_tgt, the file a " +
			"release ships, and restart " + unit
	case c.refusal != "":
		res.Level, res.Detail = LevelFail, c.refusal
		res.Fix = "start it with the role's start-up config, " +
			c.own.cfgPath + " as deploy/dnv/" + tgtConfigName(c.opts.Role) +
			" ships it, on the role's socket"
	default:
		res.Level = LevelOk
		res.Detail = fmt.Sprintf("dnv_tgt %s (api_version %d, %s, %s "+
			"build), instance %s, pid %d, on %s: the %s role's settings",
			c.info.Version, c.info.APIVersion, c.info.SpdkVersion,
			c.info.Build, c.info.Instance, c.info.Pid, sock, c.opts.Role)
	}
	return res
}

// roleIoQpairs is a role's max_io_qpairs_per_ctrlr, as its start-up config
// ships it and its agents require it of the process (agent.DataPlaneRole).
func roleIoQpairs(role string) uint64 {
	if role == RoleDn {
		return agent.DataPlaneDn.MaxIoQpairs
	}
	return agent.DataPlaneCn.MaxIoQpairs
}

// capsRow is the TCP transport's queue pairs per controller of the role's
// start-up config, the role's own, and the controller node role's core
// mask against the caps (dataplane.md, Known limits): a leg's controller
// opens one IO queue pair for each core and cnLegIoExtraThreads more, which
// the disk node role's cap must take, and a clone's source controller one
// for each core and cnCloneIoExtraThreads more, which the controller node
// role's cap must take. The controller node role's mask is read on a
// machine that runs that role; the caps are the start-up configs' found in
// the settings directory, else the roles' own, which every agent requires
// of its process.
func (c *checker) capsRow() Result {
	res := Result{Name: capsName}
	o := &c.own
	shipped := "deploy/dnv/" + tgtConfigName(o.role)
	switch {
	case o.cfgErr == nil && !o.cfgThere:
		res.Level, res.Detail = LevelFail, o.cfgPath+" is not there"
		res.Fix = "install " + shipped + " as " + o.cfgPath
		return res
	case o.cfgErr != nil:
		res.Level, res.Detail = LevelFail, o.cfgPath+": "+o.cfgErr.Error()
		res.Fix = "install " + shipped + " as " + o.cfgPath
		return res
	}
	ownCap, err := o.cfg.tcpIoQpairs()
	if err != nil {
		res.Level, res.Detail = LevelFail, o.cfgPath+": "+err.Error()
		res.Fix = "keep the role's settings as " + shipped + " ships them"
		return res
	}
	if want := roleIoQpairs(o.role); ownCap != want {
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("%s gives the TCP transport "+
			"max_io_qpairs_per_ctrlr %d; the %s role's is %d, and its "+
			"agents refuse a process of another", o.cfgPath, ownCap,
			o.role, want)
		res.Fix = "keep the role's settings as " + shipped + " ships them"
		return res
	}
	caps := map[string]uint64{o.role: ownCap}
	peerCap := roleIoQpairs(c.peer.role)
	if c.peer.cfg != nil {
		if v, err := c.peer.cfg.tcpIoQpairs(); err == nil {
			peerCap = v
		}
	}
	caps[c.peer.role] = peerCap
	detail := fmt.Sprintf("TCP max_io_qpairs_per_ctrlr %d (%s)", ownCap,
		o.cfgPath)
	cn := &c.own
	if o.role == RoleDn {
		cn = &c.peer
	}
	if cn.set == nil {
		if o.role == RoleCn || cn.env.there || cn.env.err != nil {
			r := c.notReadSettings(res.Name)
			if o.role == RoleDn {
				r.Detail = "not read: the controller node role's " +
					"settings: " + cn.settingsBroken()
			}
			r.Detail += "; " + detail
			return r
		}
		res.Level = LevelOk
		res.Detail = detail + "; no controller node role on this " +
			"machine: each controller node's check holds its core mask " +
			"to this cap"
		return res
	}
	cores := uint64(len(cn.set.cores))
	legIo := cores + cnLegIoExtraThreads
	cloneIo := cores + cnCloneIoExtraThreads
	switch {
	case legIo > caps[RoleDn]:
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("the controller node role's mask %s has "+
			"%d cores: a leg's controller opens %d IO queue pairs, more "+
			"than the disk node role's cap of %d", cn.set.mask, cores,
			legIo, caps[RoleDn])
		res.Fix = fmt.Sprintf("use at most %d cores in %s of %s",
			coresWithin(caps[RoleDn], cnLegIoExtraThreads), envCpuMask,
			cn.env.path)
	case cloneIo > caps[RoleCn]:
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("the controller node role's mask %s has "+
			"%d cores: a clone's source controller opens %d IO queue "+
			"pairs, more than the controller node role's cap of %d",
			cn.set.mask, cores, cloneIo, caps[RoleCn])
		res.Fix = fmt.Sprintf("use at most %d cores in %s of %s",
			coresWithin(caps[RoleCn], cnCloneIoExtraThreads), envCpuMask,
			cn.env.path)
	default:
		res.Level = LevelOk
		res.Detail = fmt.Sprintf("%s; the controller node role's %d %s "+
			"open %d IO queue pairs to a leg, within the disk node role's "+
			"%d, and %d to a clone's source, within the controller node "+
			"role's %d", detail, cores, plural(int(cores), "core"), legIo,
			caps[RoleDn], cloneIo, caps[RoleCn])
	}
	return res
}

// legSrcRow is the controller node agent's leg source address: an address
// of this machine when the kernel lets a TCP socket bind to it, which
// leaves no socket and sends no packet (OsClient.BindTcp).
func (c *checker) legSrcRow(ctx context.Context) Result {
	res := Result{Name: legSrcName}
	addr := c.opts.LegSrcAddr
	if ip := net.ParseIP(addr); ip == nil || ip.IsUnspecified() {
		res.Level = LevelFail
		res.Detail = fmt.Sprintf("--leg-src-addr %q is no IPv4 or IPv6 "+
			"address", addr)
		res.Fix = "give --leg-src-addr an address of this machine, or " +
			"leave it out"
		return res
	}
	cctx, cancel := agent.CmdCtx(ctx)
	err := c.env.Oc.BindTcp(cctx, addr)
	cancel()
	switch {
	case err == nil:
		res.Level = LevelOk
		res.Detail = addr + ": an address of this machine; the node's " +
			"connections to the legs and to clone sources leave from it"
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		res.Level = LevelFail
		res.Detail = addr + " is no address of this machine: " + err.Error()
		res.Fix = "assign it to an interface, or give --leg-src-addr an " +
			"address the machine holds"
	default:
		res.Level, res.Detail = LevelWarn, "not read: "+err.Error()
		res.Fix = "list the machine's addresses with `ip -brief address` " +
			"and compare"
	}
	return res
}

// coresWithin is the most cores a controller node's mask may hold so that
// the threads of one controller, a poll-group thread for each core and
// extra more, fit a cap of queue pairs.
func coresWithin(cap, extra uint64) uint64 {
	if cap <= extra {
		return 0
	}
	return cap - extra
}
