package nodecheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// The node's files of dnv_tgt as the kit installs them (dataplane.md DP6,
// DP7, DP8): the settings directory, the program, and each role's socket.
const (
	// DefaultEtcDir holds each role's settings (dnv-tgt-<role>.env), its
	// start-up config (dnv-tgt-<role>.json) and the node preparation's
	// settings (node.env).
	DefaultEtcDir = "/etc/dnv"
	// DefaultTgtBinary is the program the role's unit starts.
	DefaultTgtBinary = "/usr/local/bin/dnv_tgt"
)

// DefaultTgtSocket is the RPC socket of a role's dnv_tgt, in the runtime
// directory of the role's instance of the unit.
func DefaultTgtSocket(role string) string {
	return "/run/dnv-tgt-" + role + "/tgt.sock"
}

// tgtEnvName and tgtConfigName are a role's settings file and start-up
// config in the settings directory; nodeEnvName is the node preparation's
// settings file there.
func tgtEnvName(role string) string    { return "dnv-tgt-" + role + ".env" }
func tgtConfigName(role string) string { return "dnv-tgt-" + role + ".json" }

const nodeEnvName = "node.env"

// The settings the node check reads: a role's core mask, hugepage memory in
// MiB and PCI devices (the unit's -m, -s and DNV_TGT_PCI words), and the
// node preparation's hugepage count and pcie drives.
const (
	envCpuMask    = "DNV_TGT_CPUMASK"
	envMemMb      = "DNV_TGT_MEM_MB"
	envPci        = "DNV_TGT_PCI"
	envHugepages  = "DNV_HUGEPAGES"
	envPcieDrives = "DNV_PCIE_DRIVES"
)

// The words of DNV_TGT_PCI, and of a running dnv_tgt's command line, that
// the check reads: no PCI device at all, or one allowed device each, in
// SPDK's short and long spelling.
const (
	argNoPci        = "--no-pci"
	argPciAllowed   = "-A"
	argPciAllowedLn = "--pci-allowed"
	argCpuMask      = "-m"
	argCpuMaskLn    = "--cpumask"
	argMemSize      = "-s"
	argMemSizeLn    = "--mem-size"
)

// maxCores is the most cores a core mask may name: SPDK's cpuset holds
// 1024.
const maxCores = 1024

// parseEnvFile reads a settings file as systemd's EnvironmentFile= reads the
// lines the kit writes: NAME=value, the value bare or in double or single
// quotes, and lines that start with # or ; as comments. A line that is no
// setting, or a name set twice, is an error naming its line.
func parseEnvFile(text string) (map[string]string, error) {
	out := map[string]string{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || !validEnvName(key) {
			return nil, fmt.Errorf("line %d is no NAME=value setting: %q",
				i+1, line)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("line %d sets %s a second time", i+1, key)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') &&
			value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		out[key] = value
	}
	return out, nil
}

// validEnvName says whether name is a shell variable name.
func validEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// tgtSettings are a role's settings file as the role's unit starts dnv_tgt
// with them: the core mask as written and its cores, the hugepage memory in
// MiB, and the PCI words, with the devices they allow in their full form.
type tgtSettings struct {
	mask    string
	cores   []int
	memMb   uint64
	pci     string
	allowed []string
}

// args is the settings as the unit's command line gives them.
func (s *tgtSettings) args() string {
	return fmt.Sprintf("%s %s %s %d %s", argCpuMask, s.mask, argMemSize,
		s.memMb, s.pci)
}

// parseTgtSettings reads a role's settings from its file's values; a setting
// missing or of no meaning to dnv_tgt is an error naming it.
func parseTgtSettings(env map[string]string) (*tgtSettings, error) {
	for _, key := range []string{envCpuMask, envMemMb, envPci} {
		if _, ok := env[key]; !ok {
			return nil, fmt.Errorf("sets no %s", key)
		}
	}
	s := &tgtSettings{mask: env[envCpuMask], pci: env[envPci]}
	cores, err := parseCoreMask(s.mask)
	if err != nil {
		return nil, fmt.Errorf("%s=%q: %w", envCpuMask, s.mask, err)
	}
	s.cores = cores
	mem, err := strconv.ParseUint(env[envMemMb], 10, 64)
	if err != nil || mem == 0 {
		return nil, fmt.Errorf("%s=%q is no size in MiB", envMemMb,
			env[envMemMb])
	}
	s.memMb = mem
	allowed, noPci, err := pciWords(strings.Fields(s.pci))
	if err != nil {
		return nil, fmt.Errorf("%s=%q: %w", envPci, s.pci, err)
	}
	if noPci == (len(allowed) > 0) {
		return nil, fmt.Errorf("%s=%q: give either %s or one %s <PCI "+
			"address> for each pcie drive", envPci, s.pci, argNoPci,
			argPciAllowed)
	}
	s.allowed = allowed
	return s, nil
}

// pciWords reads PCI words: --no-pci, and -A <address> or --pci-allowed
// <address> (also --pci-allowed=<address>), the addresses in their full
// form. Any other word is an error.
func pciWords(words []string) (allowed []string, noPci bool, err error) {
	for i := 0; i < len(words); i++ {
		word := words[i]
		var addr string
		switch {
		case word == argNoPci:
			noPci = true
			continue
		case word == argPciAllowed || word == argPciAllowedLn:
			if i+1 == len(words) {
				return nil, false, fmt.Errorf("%s names no PCI address",
					word)
			}
			i++
			addr = words[i]
		case strings.HasPrefix(word, argPciAllowedLn+"="):
			addr = strings.TrimPrefix(word, argPciAllowedLn+"=")
		default:
			return nil, false, fmt.Errorf("%q is neither %s nor %s <PCI "+
				"address>", word, argNoPci, argPciAllowed)
		}
		canon, ok := common.CanonPciAddr(addr)
		if !ok {
			return nil, false, fmt.Errorf("%q is no PCI address", addr)
		}
		if !slices.Contains(allowed, canon) {
			allowed = append(allowed, canon)
		}
	}
	slices.Sort(allowed)
	return allowed, noPci, nil
}

// tgtArgs are the settings a running dnv_tgt was started with, read from its
// command line: the core mask, the memory size and the PCI words, each ""
// or nil when the line gives none.
type tgtArgs struct {
	mask    string
	mem     string
	allowed []string
	noPci   bool
}

// parseTgtArgs reads a dnv_tgt command line, the program first, for the
// settings the unit gives it; it skips every other option.
func parseTgtArgs(argv []string) tgtArgs {
	var a tgtArgs
	if len(argv) > 0 {
		argv = argv[1:]
	}
	value := func(i int, word, short, long string) (string, int, bool) {
		switch {
		case word == short || word == long:
			if i+1 < len(argv) {
				return argv[i+1], i + 1, true
			}
			return "", i, true
		case strings.HasPrefix(word, long+"="):
			return strings.TrimPrefix(word, long+"="), i, true
		}
		return "", i, false
	}
	var pci []string
	for i := 0; i < len(argv); i++ {
		word := argv[i]
		if v, next, ok := value(i, word, argCpuMask, argCpuMaskLn); ok {
			a.mask, i = v, next
			continue
		}
		if v, next, ok := value(i, word, argMemSize, argMemSizeLn); ok {
			a.mem, i = v, next
			continue
		}
		if v, next, ok := value(i, word, argPciAllowed,
			argPciAllowedLn); ok {
			pci, i = append(pci, argPciAllowed, v), next
			continue
		}
		if word == argNoPci {
			a.noPci = true
		}
	}
	a.allowed, _, _ = pciWords(pci)
	return a
}

// differences names each setting of s the running process a does not run
// with, "" when it runs with all of them.
func (s *tgtSettings) differences(a tgtArgs) string {
	var out []string
	if cores, err := parseCoreMask(a.mask); err != nil ||
		!slices.Equal(cores, s.cores) {
		out = append(out, fmt.Sprintf("%s %s", argCpuMask, orNone(a.mask)))
	}
	if mem, err := strconv.ParseUint(a.mem, 10, 64); err != nil ||
		mem != s.memMb {
		out = append(out, fmt.Sprintf("%s %s", argMemSize, orNone(a.mem)))
	}
	if !slices.Equal(a.allowed, s.allowed) || a.noPci != (len(s.allowed) == 0) {
		words := []string{}
		if a.noPci {
			words = append(words, argNoPci)
		}
		for _, addr := range a.allowed {
			words = append(words, argPciAllowed, addr)
		}
		if len(words) == 0 {
			words = append(words, "no PCI word")
		}
		out = append(out, strings.Join(words, " "))
	}
	return strings.Join(out, ", ")
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// parseCoreMask reads a core mask as dnv_tgt's -m takes it: a hexadecimal
// mask, with or without 0x, or a list of cores and ranges of cores in
// brackets, such as [0,2-3]. It answers the cores in order; a mask that
// names no core, or a core above maxCores, is an error.
func parseCoreMask(mask string) ([]int, error) {
	var cores []int
	if inner, ok := strings.CutPrefix(mask, "["); ok {
		inner, ok = strings.CutSuffix(inner, "]")
		if !ok {
			return nil, fmt.Errorf("a core list in brackets has no ]")
		}
		list, err := parseCPUList(inner)
		if err != nil {
			return nil, err
		}
		cores = list
	} else {
		digits := strings.TrimPrefix(strings.TrimPrefix(mask, "0x"), "0X")
		if digits == "" {
			return nil, fmt.Errorf("no hexadecimal core mask")
		}
		for i := len(digits) - 1; i >= 0; i-- {
			v, err := strconv.ParseUint(digits[i:i+1], 16, 8)
			if err != nil {
				return nil, fmt.Errorf("no hexadecimal core mask")
			}
			for bit := 0; bit < 4; bit++ {
				if v&(1<<bit) != 0 {
					cores = append(cores, (len(digits)-1-i)*4+bit)
				}
			}
		}
	}
	if len(cores) == 0 {
		return nil, fmt.Errorf("names no core")
	}
	if last := cores[len(cores)-1]; last >= maxCores {
		return nil, fmt.Errorf("names core %d, above the %d cores dnv_tgt "+
			"takes", last, maxCores)
	}
	return cores, nil
}

// parseCPUList reads a list of cores as the kernel writes one
// (/sys/devices/system/cpu/online) and a bracketed core mask holds one:
// numbers and ranges separated by commas, such as 0-3,5. It answers the
// cores in order, each once.
func parseCPUList(list string) ([]int, error) {
	var cores []int
	for _, part := range strings.Split(strings.TrimSpace(list), ",") {
		part = strings.TrimSpace(part)
		lo, hi, isRange := strings.Cut(part, "-")
		first, err := strconv.Atoi(lo)
		last := first
		if err == nil && isRange {
			last, err = strconv.Atoi(hi)
		}
		if err != nil || first < 0 || last < first || last >= maxCores {
			return nil, fmt.Errorf("%q is no core or range of cores", part)
		}
		for core := first; core <= last; core++ {
			cores = append(cores, core)
		}
	}
	slices.Sort(cores)
	return slices.Compact(cores), nil
}

// coresText writes cores as a list of numbers and ranges, such as 0-3,5.
func coresText(cores []int) string {
	var parts []string
	for i := 0; i < len(cores); {
		j := i
		for j+1 < len(cores) && cores[j+1] == cores[j]+1 {
			j++
		}
		if j == i {
			parts = append(parts, strconv.Itoa(cores[i]))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", cores[i], cores[j]))
		}
		i = j + 1
	}
	return strings.Join(parts, ",")
}

// startupConfig is a start-up config in SPDK's --json format.
type startupConfig struct {
	Subsystems []struct {
		Subsystem string            `json:"subsystem"`
		Config    []tgt.ConfigEntry `json:"config"`
	} `json:"subsystems"`
}

// parseStartupConfig reads a start-up config; one that is no JSON object of
// subsystems is an error.
func parseStartupConfig(text string) (*startupConfig, error) {
	var c startupConfig
	dec := json.NewDecoder(bytes.NewReader([]byte(text)))
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("no start-up config: %w", err)
	}
	return &c, nil
}

// tcpIoQpairs is max_io_qpairs_per_ctrlr of the config's TCP transport; an
// error when the config makes no TCP transport or names no number of queue
// pairs for it.
func (c *startupConfig) tcpIoQpairs() (uint64, error) {
	for _, sub := range c.Subsystems {
		for _, e := range sub.Config {
			if e.Method != tgt.MethodNvmfCreateTransport {
				continue
			}
			var p struct {
				Trtype  string  `json:"trtype"`
				IoPairs *uint64 `json:"max_io_qpairs_per_ctrlr"`
			}
			if err := json.Unmarshal(e.Params, &p); err != nil {
				return 0, fmt.Errorf("%s: %w", e.Method, err)
			}
			if !strings.EqualFold(p.Trtype, "TCP") {
				continue
			}
			if p.IoPairs == nil {
				return 0, fmt.Errorf("its TCP transport names no " +
					"max_io_qpairs_per_ctrlr")
			}
			return *p.IoPairs, nil
		}
	}
	return 0, fmt.Errorf("it makes no TCP transport (%s)",
		tgt.MethodNvmfCreateTransport)
}

// meminfoValue is one number of /proc/meminfo, by its name: a count, or a
// size in kB.
func meminfoValue(text, name string) (uint64, bool) {
	for _, line := range strings.Split(text, "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(key) != name {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, false
		}
		v, err := strconv.ParseUint(fields[0], 10, 64)
		return v, err == nil
	}
	return 0, false
}

// memlockLimit reads the soft limit of locked memory of /proc/<pid>/limits:
// its bytes, or unlimited.
func memlockLimit(text string) (bytes uint64, unlimited bool, err error) {
	const row = "Max locked memory"
	for _, line := range strings.Split(text, "\n") {
		rest, ok := strings.CutPrefix(line, row)
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			break
		}
		if fields[0] == "unlimited" {
			return 0, true, nil
		}
		v, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("%q is no limit", fields[0])
		}
		return v, false, nil
	}
	return 0, false, fmt.Errorf("no %q row", row)
}

// capIpcLock is the capability that frees a process of the limit of locked
// memory, by its number.
const capIpcLock = 14

// hasCapIpcLock reads whether /proc/<pid>/status gives the process
// CAP_IPC_LOCK among its effective capabilities.
func hasCapIpcLock(text string) (bool, error) {
	for _, line := range strings.Split(text, "\n") {
		rest, ok := strings.CutPrefix(line, "CapEff:")
		if !ok {
			continue
		}
		caps, err := strconv.ParseUint(strings.TrimSpace(rest), 16, 64)
		if err != nil {
			return false, fmt.Errorf("CapEff %q is no capability set",
				strings.TrimSpace(rest))
		}
		return caps&(1<<capIpcLock) != 0, nil
	}
	return false, fmt.Errorf("no CapEff row")
}
