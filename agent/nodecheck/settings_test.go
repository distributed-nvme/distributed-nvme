package nodecheck

import (
	"slices"
	"strings"
	"testing"
)

// A settings file reads as systemd's EnvironmentFile= reads the kit's:
// comments and blank lines left out, values bare or quoted; a line that is
// no setting, or a name set twice, is refused naming its line.
func TestParseEnvFile(t *testing.T) {
	got, err := parseEnvFile("# a comment\n; another\n\nA=1\n B = \"two words\" \n" +
		"C='x'\nD=\nE=\"\"\n")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"A": "1", "B": "two words", "C": "x", "D": "",
		"E": ""}
	if len(got) != len(want) {
		t.Errorf("parseEnvFile = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for text, says := range map[string]string{
		"A 1\n":        "line 1 is no NAME=value",
		"A=1\nA=2\n":   "line 2 sets A a second time",
		"\n1A=x\n":     "line 2 is no NAME=value",
		"A-B=x\n":      "line 1 is no NAME=value",
		"export A=1\n": "line 1 is no NAME=value",
	} {
		if _, err := parseEnvFile(text); err == nil ||
			!strings.Contains(err.Error(), says) {
			t.Errorf("%q: %v, want %q", text, err, says)
		}
	}
}

// A role's settings: the three the unit takes, each refused when it means
// nothing to dnv_tgt.
func TestParseTgtSettings(t *testing.T) {
	ok := map[string]string{envCpuMask: "0x6", envMemMb: "2048",
		envPci: "-A 1:0.0 --pci-allowed 0000:02:00.0 --pci-allowed=3:0.0"}
	s, err := parseTgtSettings(ok)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.cores, []int{1, 2}) || s.memMb != 2048 ||
		!slices.Equal(s.allowed, []string{"0000:01:00.0", "0000:02:00.0",
			"0000:03:00.0"}) {
		t.Errorf("settings %+v", s)
	}
	if s.args() != "-m 0x6 -s 2048 -A 1:0.0 --pci-allowed 0000:02:00.0 "+
		"--pci-allowed=3:0.0" {
		t.Errorf("args %q", s.args())
	}
	for _, tc := range []struct {
		key, value, says string
	}{
		{envCpuMask, "", "no hexadecimal core mask"},
		{envCpuMask, "0x0", "names no core"},
		{envCpuMask, "0xg", "no hexadecimal core mask"},
		{envMemMb, "2G", "is no size in MiB"},
		{envMemMb, "0", "is no size in MiB"},
		{envPci, "", "give either --no-pci or one -A"},
		{envPci, "--no-pci -A 0000:01:00.0", "give either --no-pci or one -A"},
		{envPci, "-A", "-A names no PCI address"},
		{envPci, "-A 0000:01:00", `"0000:01:00" is no PCI address`},
		{envPci, "-B 0000:01:00.0", `"-B" is neither --no-pci nor -A`},
	} {
		env := map[string]string{}
		for k, v := range ok {
			env[k] = v
		}
		env[tc.key] = tc.value
		if _, err := parseTgtSettings(env); err == nil ||
			!strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s=%q: %v, want %q", tc.key, tc.value, err, tc.says)
		}
	}
	delete(ok, envMemMb)
	if _, err := parseTgtSettings(ok); err == nil ||
		err.Error() != "sets no DNV_TGT_MEM_MB" {
		t.Errorf("a setting missing: %v", err)
	}
}

// A core mask as dnv_tgt's -m takes it: hexadecimal with or without 0x, of
// any width, or a bracketed list of cores and ranges.
func TestParseCoreMask(t *testing.T) {
	for mask, want := range map[string][]int{
		"0x1":                 {0},
		"0X2":                 {1},
		"f0":                  {4, 5, 6, 7},
		"0x10000000000000001": {0, 64},
		"[0,2-3]":             {0, 2, 3},
		"[5]":                 {5},
		"0x8000000000000000":  {63},
	} {
		got, err := parseCoreMask(mask)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %v %v, want %v", mask, got, err, want)
		}
	}
	for _, mask := range []string{"", "0x", "0x0", "zz", "[0-", "[3-1]",
		"[a]", "[1024]", "0x" + strings.Repeat("f", 257)} {
		if got, err := parseCoreMask(mask); err == nil {
			t.Errorf("%q: %v, want an error", mask, got)
		}
	}
	if coresText([]int{0, 1, 2, 5, 7, 8}) != "0-2,5,7-8" {
		t.Errorf("coresText = %s", coresText([]int{0, 1, 2, 5, 7, 8}))
	}
	if got, err := parseCPUList("0-3,2,8\n"); err != nil ||
		!slices.Equal(got, []int{0, 1, 2, 3, 8}) {
		t.Errorf("parseCPUList: %v %v", got, err)
	}
}

// A running dnv_tgt's command line, read for the settings its unit gives
// it, and compared with the file's.
func TestTgtArgsAgainstSettings(t *testing.T) {
	set, err := parseTgtSettings(map[string]string{envCpuMask: "0x2",
		envMemMb: "2048", envPci: "-A 0000:01:00.0"})
	if err != nil {
		t.Fatal(err)
	}
	same := []string{"/usr/local/bin/dnv_tgt", "--json", "/etc/dnv/x.json",
		"-r", "/run/s", "-m", "0x2", "-s", "2048", "-A", "1:0.0"}
	if d := set.differences(parseTgtArgs(same)); d != "" {
		t.Errorf("the same settings differ: %s", d)
	}
	long := []string{"dnv_tgt", "--cpumask=[1]", "--mem-size", "2048",
		"--pci-allowed=0000:01:00.0"}
	if d := set.differences(parseTgtArgs(long)); d != "" {
		t.Errorf("the long spelling differs: %s", d)
	}
	other := []string{"dnv_tgt", "-m", "0x3", "-s", "1024", "--no-pci"}
	if d := set.differences(parseTgtArgs(other)); d != "-m 0x3, -s 1024, "+
		"--no-pci" {
		t.Errorf("differences = %q", d)
	}
	if d := set.differences(parseTgtArgs([]string{"dnv_tgt"})); d !=
		"-m (none), -s (none), no PCI word" {
		t.Errorf("an empty line: %q", d)
	}
}

// The start-up config's TCP queue pairs per controller, and the reads of
// /proc's memory summary, limits and capabilities.
func TestConfigAndProcReads(t *testing.T) {
	cfg, err := parseStartupConfig(`{"subsystems": [{"subsystem": "nvmf",
		"config": [{"method": "nvmf_create_transport", "params":
		{"trtype": "RDMA", "max_io_qpairs_per_ctrlr": 4}}, {"method":
		"nvmf_create_transport", "params": {"trtype": "tcp",
		"max_io_qpairs_per_ctrlr": 32}}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := cfg.tcpIoQpairs(); err != nil || v != 32 {
		t.Errorf("tcpIoQpairs = %d %v", v, err)
	}
	cfg, _ = parseStartupConfig(`{"subsystems": [{"subsystem": "nvmf",
		"config": [{"method": "nvmf_create_transport", "params":
		{"trtype": "TCP"}}]}]}`)
	if _, err := cfg.tcpIoQpairs(); err == nil ||
		!strings.Contains(err.Error(), "names no max_io_qpairs_per_ctrlr") {
		t.Errorf("no cap: %v", err)
	}
	if _, err := parseStartupConfig("not json"); err == nil {
		t.Error("a config that is no JSON was read")
	}
	if v, ok := meminfoValue("MemTotal: 1 kB\nHugepagesize:    2048 kB\n",
		"Hugepagesize"); !ok || v != 2048 {
		t.Errorf("Hugepagesize = %d %v", v, ok)
	}
	if _, ok := meminfoValue("MemTotal: 1 kB\n", "Hugepagesize"); ok {
		t.Error("a value not there was read")
	}
	for text, want := range map[string]uint64{
		limitsText("65536"):     65536,
		limitsText("unlimited"): 0,
	} {
		v, unlimited, err := memlockLimit(text)
		if err != nil || v != want ||
			unlimited != strings.Contains(text, "unlimited") {
			t.Errorf("memlockLimit: %d %v %v", v, unlimited, err)
		}
	}
	if _, _, err := memlockLimit("Max open files 1 1 files\n"); err == nil {
		t.Error("limits with no locked memory row were read")
	}
	for status, want := range map[string]bool{
		"CapEff:\t000001ffffffffff\n": true,
		"CapEff:\t0000000000004000\n": true,
		"CapEff:\t0000000000003fff\n": false,
	} {
		if got, err := hasCapIpcLock(status); err != nil || got != want {
			t.Errorf("%q: %v %v, want %v", status, got, err, want)
		}
	}
	if _, err := hasCapIpcLock("Name: x\n"); err == nil {
		t.Error("a status with no CapEff was read")
	}
}
