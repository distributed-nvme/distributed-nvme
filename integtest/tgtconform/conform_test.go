package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
)

// fakeGaps are the steps where the fake answers otherwise than dnv_tgt
// does, by SPDK's or a module's source, until the fake is fixed: each names
// the fix the fake needs. A listed step that passes fails the test, so the
// list never outlives the gap; what the gaps keep the fake's run from
// holding the fake to is fakeOwes (coverage_test.go).
var fakeGaps = map[string]string{
	"dn_test_wrappers#17": fixDnvtest,
	"dn_test_wrappers#18": fixDnvtest,
	"dn_test_wrappers#19": fixDnvtest,
}

// fakeSkips are the scripts the fake cannot run yet, each with the fake
// feature it needs: they hold a call in flight for a while, which a model
// without a data path or time does not, or they drive IO through the test
// build's loads. The test still runs each against a fake of its own and
// fails when it passes there, so the list never outlives the gap.
var fakeSkips = map[string]string{
	"cn_fence_timeout": fixTimedIO,
	"cn_gate_hold":     fixGateIO,
	"cn_gate_timeout":  fixTimedIO,
	"dn_store_busy":    fixSlowLoad,
	"dn_test_loads":    fixLoads,
}

// fixTimedIO is the fake fix the scripts that hold a write in flight wait
// for.
const fixTimedIO = "the fake needs dnvtest_io (async writes, with dnvtest_io_status) whose write " +
	"stays in flight while a delay bdev under it has write latency: a gate's suspend then drains " +
	"past its deadline (-ETIMEDOUT, then no_base once the write ends), and a remote namespace's " +
	"write keeps the host's controller at the DN, so nvmf_subsystem_remove_host answers -32603 " +
	"\"Timeout reached during host removal\" and the controller goes once the write ends"

// fixGateIO is the fake fix the script of a gate's holds on the real gate
// waits for.
const fixGateIO = "the fake needs dnvtest_io through a gate over an error bdev: a write the " +
	"error bdev fails starts the gate's hold, as FailGateIO does"

// fixDnvtest is the fake fix the dnvtest steps wait for.
const fixDnvtest = "the fake's test build registers no dnvtest RPC: it needs dnvtest_read_raw " +
	"(bdev, offset_blocks, num_blocks 1 to 16, timeout_ms; -32602 \"num_blocks must be 1 to 16\"; " +
	"the answer {status, nvme_sct, nvme_sc, data: base64}, zeros for content it does not model) " +
	"and dnvtest_close (true when a descriptor was cached), as dataplane/app/dnv_tgt/dnvtest.c"

// fixSlowLoad is the fake fix the script of a busy store load waits for.
const fixSlowLoad = "the fake's bdev_lvol_load_lvstore completes at once: it needs a load that " +
	"lasts while a delay bdev under the disk has read latency, during which another load of the " +
	"same disk answers -EBUSY \"Device or resource busy\", as the fork's vbdev_lvs_load_bdev " +
	"refuses a load while another load or a create of the same base runs"

// fixLoads is the fake fix the script of the test build's loads waits for.
const fixLoads = "the fake's test build needs the journaled loads of dataplane/app/dnv_tgt/" +
	"dnvtest.c: dnvtest_load_start (-32602 for a bad qd, -EEXIST \"load NAME is running\"), " +
	"dnvtest_load_status and dnvtest_load_stop (counters that grow while it runs; the stop " +
	"answers state stopped, stuck false; an unknown name -ENOENT \"no load NAME\"), and " +
	"dnvtest_verify of the load's journal (every block checked and ok)"

// heldByTheFake says whether the fake's run holds the fake to step i of s:
// the fake runs the script, and the step is no known gap.
func heldByTheFake(s *Script, i int) bool {
	_, skipped := fakeSkips[s.Name]
	_, gap := fakeGaps[stepID(s, i)]
	return !skipped && !gap
}

// stepID names step i of s as the runner's output and fakeGaps do.
func stepID(s *Script, i int) string { return s.Name + "#" + itoa(i+1) }

// fakeFiles registers a script's aio files with the Media of the fake of
// the role, as a disk the fake's bdev_aio_create opens by path.
type fakeFiles map[string]*tgtfake.Media

func (m fakeFiles) Create(role, path string, size uint64) error {
	m[role].AddFile(path, size, 0)
	return nil
}

func (m fakeFiles) Remove(role, path string) error {
	m[role].RemoveFile(path)
	return nil
}

// fakeProcs restarts the fakes of a pair by role, as the end of an instance
// (a kill, or with clean an orderly stop) and a boot: Stop and Boot.
type fakeProcs map[string]*tgtfake.Fake

func (p fakeProcs) Restart(_ context.Context, role string, clean bool) error {
	f := p[role]
	if f == nil {
		return fmt.Errorf("no %s-role fake", role)
	}
	f.Stop(clean)
	return f.Boot()
}

// fakePair starts a DN-role and a CN-role fake of build on one network, each
// on its own media, as two machines, and returns the runner over them, which
// restarts them through fakeProcs.
func fakePair(t *testing.T, build string, out *bytes.Buffer) *Runner {
	t.Helper()
	b := tgtfake.BuildTest
	if build == buildProduct {
		b = tgtfake.BuildProduct
	}
	net := tgtfake.NewNetwork()
	dir := t.TempDir()
	files := fakeFiles{}
	targets := map[string]Target{}
	procs := fakeProcs{}
	for _, role := range []tgtfake.Role{tgtfake.RoleDN, tgtfake.RoleCN} {
		media := tgtfake.NewMedia()
		f := tgtfake.New(tgtfake.Options{Role: role, Build: b, Media: media, Network: net})
		if err := f.Start(dir); err != nil {
			t.Fatalf("start the %s fake: %v", role, err)
		}
		t.Cleanup(func() { f.Close() })
		c := tgt.New(f.Socket(), tgt.Options{Timeout: 30 * time.Second})
		t.Cleanup(func() { c.Close() })
		if err := checkBuild(context.Background(), c, build); err != nil {
			t.Fatalf("the %s fake: %v", role, err)
		}
		files[string(role)] = media
		targets[string(role)] = c
		procs[string(role)] = f
	}
	return &Runner{Targets: targets, Build: build, Work: dir, Addr: "127.0.0.1", Port: 4520,
		Files: files, Out: out, Verbose: true, Gaps: fakeGaps, Procs: procs}
}

// TestScriptsAgainstTheFake runs every script against a DN-role and a
// CN-role fake of each build, in order on the same pair, as the lane runs
// them against the real processes, so that a script's cleanup leaving
// residue shows here too. A script of fakeSkips runs on a pair of its own
// and must differ there.
func TestScriptsAgainstTheFake(t *testing.T) {
	scripts, err := LoadScripts(builtinScripts())
	if err != nil {
		t.Fatal(err)
	}
	for _, build := range []string{buildTest, buildProduct} {
		t.Run(build, func(t *testing.T) {
			var out bytes.Buffer
			r := fakePair(t, build, &out)
			for _, s := range scripts {
				if why := r.skip(s); why != "" {
					continue
				}
				if fix, ok := fakeSkips[s.Name]; ok {
					t.Run(s.Name, func(t *testing.T) {
						t.Parallel()
						var own bytes.Buffer
						if res := fakePair(t, build, &own).RunScript(context.Background(), s); res.ok {
							t.Errorf("script %s passes against the fake, but fakeSkips lists it (%s): "+
								"remove it there:\n%s", s.Name, fix, own.String())
						}
					})
					continue
				}
				t.Run(s.Name, func(t *testing.T) {
					out.Reset()
					res := r.RunScript(context.Background(), s)
					if !res.ok {
						t.Errorf("script %s differs from the fake:\n%s", s.Name, out.String())
					} else if testing.Verbose() {
						t.Log("\n" + out.String())
					}
				})
			}
		})
	}
}

// TestGapsNameScriptSteps keeps the gap list to steps that exist.
func TestGapsNameScriptSteps(t *testing.T) {
	scripts, err := LoadScripts(builtinScripts())
	if err != nil {
		t.Fatal(err)
	}
	steps := map[string]bool{}
	for _, s := range scripts {
		for i := range s.Steps {
			steps[stepID(s, i)] = true
		}
	}
	for id, why := range fakeGaps {
		if !steps[id] {
			t.Errorf("fakeGaps names %s, which is no step", id)
		}
		if strings.TrimSpace(why) == "" {
			t.Errorf("fakeGaps %s names no fix", id)
		}
	}
	names := map[string]bool{}
	for _, s := range scripts {
		names[s.Name] = true
	}
	for name, why := range fakeSkips {
		if !names[name] {
			t.Errorf("fakeSkips names %s, which is no script", name)
		}
		if strings.TrimSpace(why) == "" {
			t.Errorf("fakeSkips %s names no fix", name)
		}
	}
}

func itoa(i int) string {
	var b [20]byte
	n := len(b)
	for {
		n--
		b[n] = byte('0' + i%10)
		i /= 10
		if i == 0 {
			return string(b[n:])
		}
	}
}

// TestMain keeps the client's records of every call out of the test's
// output, as the program does by default.
func TestMain(m *testing.M) {
	common.SetLogLevel(slog.LevelWarn)
	os.Exit(m.Run())
}
