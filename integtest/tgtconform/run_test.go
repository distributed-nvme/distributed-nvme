package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
)

// scripted is a Target whose answers a test writes: answer gets every call
// but the residue check's listings, which answer empty unless left says
// otherwise.
type scripted struct {
	mu     sync.Mutex
	calls  []string
	params []json.RawMessage
	answer func(method string, params json.RawMessage, n int) (string, error)
	left   map[string]string
}

func (s *scripted) CallRaw(_ context.Context, method string, params any) (json.RawMessage, error) {
	var p json.RawMessage
	if params != nil {
		p = params.(json.RawMessage)
	}
	s.mu.Lock()
	s.calls = append(s.calls, method)
	s.params = append(s.params, p)
	n := 0
	for _, c := range s.calls {
		if c == method {
			n++
		}
	}
	s.mu.Unlock()
	switch method {
	case tgt.MethodBdevGetBdevs, tgt.MethodBdevLvolGetLvstores, tgt.MethodBdevNvmeGetControllers,
		tgt.MethodNvmfGetSubsystems:
		if p == nil {
			if l, ok := s.left[method]; ok {
				return json.RawMessage(l), nil
			}
			return json.RawMessage(`[]`), nil
		}
	}
	out, err := s.answer(method, p, n)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(out), nil
}

func (s *scripted) methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func refusal(method string, code int, msg string) error {
	return &tgt.Error{Method: method, Code: code, Message: msg}
}

// memFiles records the files a runner makes.
type memFiles struct {
	mu   sync.Mutex
	made map[string]uint64
}

func (m *memFiles) Create(role, p string, size uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.made[role+":"+p] = size
	return nil
}

func (m *memFiles) Remove(role, p string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.made, role+":"+p)
	return nil
}

func runner(targets map[string]Target, out *bytes.Buffer) *Runner {
	return &Runner{Targets: targets, Build: buildTest, Work: "/w", Addr: "127.0.0.1", Port: 4520,
		Files: &memFiles{made: map[string]uint64{}}, Out: out}
}

func mustParse(t *testing.T, s string) *Script {
	t.Helper()
	sc, err := ParseScript([]byte(s))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return sc
}

// TestRunnerStopsAtADifferenceAndCleansUp ends a script at its first
// difference, still runs its cleanup and its residue check, and fails it.
func TestRunnerStopsAtADifferenceAndCleansUp(t *testing.T) {
	target := &scripted{answer: func(method string, _ json.RawMessage, _ int) (string, error) {
		switch method {
		case "a":
			return `{"x": 1}`, nil
		case "b":
			return `{"x": 2}`, nil
		}
		return `true`, nil
	}}
	s := mustParse(t, `{"name": "s", "doc": "d", "role": "dn", "setup": {}, "steps": [
		{"method": "a", "expect": {"result": {"x": 1}}},
		{"method": "b", "expect": {"result": {"x": 1}}},
		{"method": "c"}
	], "cleanup": [{"method": "undo"}]}`)
	var out bytes.Buffer
	res := runner(map[string]Target{roleDN: target}, &out).RunScript(context.Background(), s)
	if res.ok || res.steps != 2 || res.failedSteps != 1 {
		t.Errorf("result %+v, want a failure at step 2 of 2 run", res)
	}
	got := strings.Join(target.methods(), " ")
	if !strings.HasPrefix(got, "a b undo ") || strings.Contains(got, " c ") {
		t.Errorf("calls %q, want a, b, the cleanup and the residue listings", got)
	}
	for _, want := range []string{"ok   s#1 dn a", "FAIL s#2 dn b: result.x: 2, want 1", "SCRIPT s FAIL"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

// TestRunnerJudgesErrorsAsTheClientReadsThem matches an error expectation by
// the code, the errno agent/tgt reads (strerror text of -32603 included), the
// client's classes and the message.
func TestRunnerJudgesErrorsAsTheClientReadsThem(t *testing.T) {
	target := &scripted{answer: func(method string, _ json.RawMessage, _ int) (string, error) {
		switch method {
		case tgt.MethodBdevLvolDelete:
			return "", refusal(method, -32603, "Device or resource busy")
		case tgt.MethodNvmfDeleteSubsystem:
			return "", refusal(method, -32602, "Subsystem with NQN 'n' not found")
		case tgt.MethodBdevNvmeGetControllers:
			return "", refusal(method, -22, "Controller c does not exist")
		case tgt.MethodNvmfSubsystemRemoveHost:
			return "", refusal(method, -32603, "Timeout reached during host removal")
		case tgt.MethodBdevSetOptions:
			return "", refusal(method, -1, "Method may only be called before framework is initialized.")
		case "gone":
			return "", errors.New("dial: no such file")
		}
		return `true`, nil
	}}
	for _, c := range []struct {
		method, expect string
		ok             bool
	}{
		{tgt.MethodBdevLvolDelete, `{"code": -32603, "errno": "EBUSY", "message": "Device or resource busy"}`, true},
		{tgt.MethodBdevLvolDelete, `{"errno": "EPERM"}`, false},
		{tgt.MethodBdevLvolDelete, `{"class": "not_found"}`, false},
		{tgt.MethodNvmfDeleteSubsystem, `{"code": -32602, "class": "not_found", "contains": "not found"}`, true},
		{tgt.MethodNvmfDeleteSubsystem, `{"code": -19}`, false},
		{tgt.MethodBdevNvmeGetControllers, `{"code": -22, "errno": "EINVAL", "class": "not_found"}`, true},
		{tgt.MethodNvmfSubsystemRemoveHost, `{"class": "remove_host_timeout"}`, true},
		{tgt.MethodBdevSetOptions, `{"code": -1, "class": "wrong_state", "errno": "EPERM"}`, true},
		{tgt.MethodBdevSetOptions, `{}`, true},
		{"gone", `{}`, false},
		{"ok", `{}`, false},
	} {
		s := mustParse(t, `{"name": "s", "doc": "d", "role": "dn", "setup": {}, "steps": [
			{"method": "`+c.method+`", "params": {"name": "n"}, "expect": {"error": `+c.expect+`}}]}`)
		var out bytes.Buffer
		res := runner(map[string]Target{roleDN: target}, &out).RunScript(context.Background(), s)
		if res.ok != c.ok {
			t.Errorf("%s against %s: ok %t, want %t:\n%s", c.method, c.expect, res.ok, c.ok, out.String())
		}
	}
}

// TestRunnerVariablesFilesAndWaits binds a saved value, the files' paths and
// the ports into later steps, and repeats a read until it matches.
func TestRunnerVariablesFilesAndWaits(t *testing.T) {
	target := &scripted{answer: func(method string, p json.RawMessage, n int) (string, error) {
		switch method {
		case "make":
			return `{"uuid": "1b4e28ba-2fa1-41d2-883f-0016d3cca427", "count": 3}`, nil
		case "state_get":
			if n < 3 {
				return `[{"state": "filling"}]`, nil
			}
			return `[{"state": "healthy"}]`, nil
		}
		return string(p), nil
	}}
	s := mustParse(t, `{"name": "v", "doc": "d", "role": "cn", "setup": {"files": [{"name": "leg", "size_mib": 2}]},
	"steps": [
		{"method": "make", "expect": {"result": {"uuid": {"$type": "uuid"}}}, "save": {"u": "uuid", "n": "count"}},
		{"method": "echo", "params": {"id": "${u}", "n": "${n}", "file": "${file.leg}", "at": "${addr}:${port}/${port2}/${port3}"},
		 "expect": {"result": {"id": "1b4e28ba-2fa1-41d2-883f-0016d3cca427", "n": 3, "file": "/w/v-leg.img",
		   "at": "127.0.0.1:4520/4521/4522"}}},
		{"method": "echo", "params": {"n": 2}, "expect": {"result": {"n": {"$lt": "${n}"}}}},
		{"method": "state_get", "expect": {"result": [{"state": "healthy"}]}, "wait_ms": 5000}
	]}`)
	var out bytes.Buffer
	r := runner(map[string]Target{roleCN: target}, &out)
	files := r.Files.(*memFiles)
	res := r.RunScript(context.Background(), s)
	if !res.ok {
		t.Fatalf("script fails:\n%s", out.String())
	}
	if len(files.made) != 0 {
		t.Errorf("files left: %v", files.made)
	}
	n := 0
	for _, m := range target.methods() {
		if m == "state_get" {
			n++
		}
	}
	if n != 3 {
		t.Errorf("state_get called %d times, want 3", n)
	}
}

// TestRunnerWaitEnds gives up on a read that never matches once its
// wait_ms is over.
func TestRunnerWaitEnds(t *testing.T) {
	target := &scripted{answer: func(string, json.RawMessage, int) (string, error) {
		return `[{"state": "filling"}]`, nil
	}}
	s := mustParse(t, `{"name": "w", "doc": "d", "role": "cn", "setup": {}, "steps": [
		{"method": "dnv_mirror_get", "expect": {"result": [{"state": "healthy"}]}, "wait_ms": 300}]}`)
	var out bytes.Buffer
	start := time.Now()
	res := runner(map[string]Target{roleCN: target}, &out).RunScript(context.Background(), s)
	if res.ok || !strings.Contains(out.String(), "still after 300 ms") {
		t.Errorf("a wait that never matches passes:\n%s", out.String())
	}
	if d := time.Since(start); d < 300*time.Millisecond || d > 5*time.Second {
		t.Errorf("the wait took %v", d)
	}
}

// TestRunnerWithinBoundsAnAnswer fails a step whose call answers later than
// its within_ms, though the answer matches, and passes one that answers in
// time.
func TestRunnerWithinBoundsAnAnswer(t *testing.T) {
	target := &scripted{answer: func(method string, _ json.RawMessage, _ int) (string, error) {
		if method == "slow_get" {
			time.Sleep(200 * time.Millisecond)
		}
		return `true`, nil
	}}
	for _, c := range []struct {
		within int
		ok     bool
	}{{50, false}, {5000, true}} {
		s := mustParse(t, `{"name": "b", "doc": "d", "role": "cn", "setup": {}, "steps": [
			{"method": "slow_get", "expect": {"result": true}, "within_ms": `+itoa(c.within)+`}]}`)
		var out bytes.Buffer
		res := runner(map[string]Target{roleCN: target}, &out).RunScript(context.Background(), s)
		if res.ok != c.ok || !c.ok && !strings.Contains(out.String(),
			"want within 50 ms") {
			t.Errorf("within_ms %d: ok %t, want %t:\n%s", c.within, res.ok, c.ok, out.String())
		}
	}
}

// TestRunnerBackgroundAndJoin lets steps run while a background call is held,
// and judges its answer at the join.
func TestRunnerBackgroundAndJoin(t *testing.T) {
	release := make(chan struct{})
	target := &scripted{answer: func(method string, _ json.RawMessage, _ int) (string, error) {
		switch method {
		case "slow":
			<-release
			return `{"done": 4}`, nil
		case "during":
			close(release)
			return "", refusal(method, -16, "Device or resource busy")
		}
		return `true`, nil
	}}
	s := mustParse(t, `{"name": "b", "doc": "d", "role": "cn", "setup": {}, "steps": [
		{"method": "slow", "background": "h"},
		{"method": "during", "expect": {"error": {"errno": "EBUSY"}}},
		{"join": "h", "expect": {"result": {"done": 4}}, "save": {"d": "done"}},
		{"method": "echo", "params": {"d": "${d}"}}
	]}`)
	var out bytes.Buffer
	res := runner(map[string]Target{roleCN: target}, &out).RunScript(context.Background(), s)
	if !res.ok {
		t.Fatalf("script fails:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "join h") {
		t.Errorf("no join line:\n%s", out.String())
	}
}

// TestRunnerGaps reports a known gap's difference without failing, and fails
// a listed gap that passes.
func TestRunnerGaps(t *testing.T) {
	target := &scripted{answer: func(method string, _ json.RawMessage, _ int) (string, error) {
		if method == "missing" {
			return "", refusal(method, -32601, "Method not found")
		}
		return `true`, nil
	}}
	s := mustParse(t, `{"name": "g", "doc": "d", "role": "dn", "setup": {}, "steps": [
		{"method": "missing", "expect": {"result": true}},
		{"method": "fine", "expect": {"result": true}}
	]}`)
	var out bytes.Buffer
	r := runner(map[string]Target{roleDN: target}, &out)
	r.Gaps = map[string]string{"g#1": "the fake lacks it"}
	if res := r.RunScript(context.Background(), s); !res.ok || res.gaps != 1 {
		t.Errorf("a known gap fails the script (%+v):\n%s", res, out.String())
	}
	out.Reset()
	r.Gaps = map[string]string{"g#2": "stale"}
	if res := r.RunScript(context.Background(), s); res.ok {
		t.Errorf("a stale gap passes:\n%s", out.String())
	}
}

// TestRunnerResidueFailsTheScript fails a script whose cleanup leaves an
// object behind, and ignores the discovery subsystem.
func TestRunnerResidueFailsTheScript(t *testing.T) {
	s := mustParse(t, `{"name": "r", "doc": "d", "role": "dn", "setup": {}, "steps": [{"method": "x"}]}`)
	for _, c := range []struct {
		left map[string]string
		ok   bool
	}{
		{map[string]string{tgt.MethodNvmfGetSubsystems: `[{"nqn": "nqn.2014-08.org.nvmexpress.discovery", "subtype": "Discovery"}]`}, true},
		{map[string]string{tgt.MethodBdevGetBdevs: `[{"name": "leftover"}]`}, false},
		{map[string]string{tgt.MethodNvmfGetSubsystems: `[{"nqn": "nqn.x", "subtype": "NVMe"}]`}, false},
	} {
		target := &scripted{left: c.left, answer: func(string, json.RawMessage, int) (string, error) {
			return `true`, nil
		}}
		var out bytes.Buffer
		res := runner(map[string]Target{roleDN: target}, &out).RunScript(context.Background(), s)
		if res.ok != c.ok {
			t.Errorf("residue %v: ok %t, want %t:\n%s", c.left, res.ok, c.ok, out.String())
		}
	}
}

// failingRemove is a Files whose removal fails.
type failingRemove struct{ memFiles }

func (f *failingRemove) Remove(string, string) error { return errors.New("read-only file system") }

// TestRunnerFileRemovalFailsTheScript fails a script whose file the runner
// cannot remove, in its result and in the run's summary.
func TestRunnerFileRemovalFailsTheScript(t *testing.T) {
	target := &scripted{answer: func(string, json.RawMessage, int) (string, error) { return `true`, nil }}
	s := mustParse(t, `{"name": "f", "doc": "d", "role": "dn", "setup": {"files": [{"name": "disk", "size_mib": 1}]},
		"steps": [{"method": "x"}]}`)
	var out bytes.Buffer
	r := runner(map[string]Target{roleDN: target}, &out)
	r.Files = &failingRemove{memFiles{made: map[string]uint64{}}}
	if res := r.RunScript(context.Background(), s); res.ok {
		t.Errorf("a script whose file stays passes:\n%s", out.String())
	}
	out.Reset()
	if sum := r.Run(context.Background(), []*Script{s}); sum.OK() || sum.Failed != 1 || sum.Passed != 0 {
		t.Errorf("summary %+v, want the script failed:\n%s", sum, out.String())
	}
	if !strings.Contains(out.String(), "FAIL f: remove file disk: read-only file system") {
		t.Errorf("no removal failure in the output:\n%s", out.String())
	}
}

// stubProcs is a Procs that records each restart and answers err.
type stubProcs struct {
	mu   sync.Mutex
	seen []string
	err  error
}

func (p *stubProcs) Restart(_ context.Context, role string, clean bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = append(p.seen, fmt.Sprintf("%s %t", role, clean))
	return p.err
}

// TestRunnerRestartsThroughProcs runs a restart step through Procs with the
// role and the mode it names, then asks the new process's framework_wait_init
// until it answers true; a restart that fails, or a process that does not
// come back, fails the step, and the cleanup still runs.
func TestRunnerRestartsThroughProcs(t *testing.T) {
	waits := 0
	answer := func(method string, _ json.RawMessage, n int) (string, error) {
		if method == tgt.MethodFrameworkWaitInit {
			waits++
			if n < 3 {
				return "", errors.New("dial unix: connection refused")
			}
		}
		return `true`, nil
	}
	cn := &scripted{answer: answer}
	dn := &scripted{answer: func(string, json.RawMessage, int) (string, error) { return `true`, nil }}
	s := mustParse(t, `{"name": "r", "doc": "d", "role": "cn", "setup": {"peer": true}, "steps": [
		{"method": "a"},
		{"restart": "cn"},
		{"restart": "dn", "clean": true, "note": "the peer"},
		{"method": "b"}
	], "cleanup": [{"method": "undo"}]}`)
	var out bytes.Buffer
	r := runner(map[string]Target{roleCN: cn, roleDN: dn}, &out)
	procs := &stubProcs{}
	r.Procs = procs
	if res := r.RunScript(context.Background(), s); !res.ok || res.steps != 4 {
		t.Fatalf("result %+v:\n%s", res, out.String())
	}
	if got := strings.Join(procs.seen, ", "); got != "cn false, dn true" {
		t.Errorf("restarts %q, want cn killed, then dn stopped in order", got)
	}
	if waits != 3 {
		t.Errorf("framework_wait_init asked %d times on cn, want 3 (two refused, then true)", waits)
	}
	for _, want := range []string{"ok   r#2 cn restart cn kill", "ok   r#3 dn restart dn term (the peer)",
		"ok   r#4 cn b"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	// A restart that fails: the step fails, the steps after it do not run,
	// the cleanup does.
	cn = &scripted{answer: answer}
	out.Reset()
	r = runner(map[string]Target{roleCN: cn, roleDN: dn}, &out)
	r.Procs = &stubProcs{err: errors.New("exit status 3")}
	if res := r.RunScript(context.Background(), s); res.ok || res.failedSteps != 1 {
		t.Errorf("a failed restart passes (%+v):\n%s", res, out.String())
	}
	calls := strings.Join(cn.methods(), " ")
	if strings.Contains(calls, " b ") || !strings.Contains(calls, "a undo ") {
		t.Errorf("calls %q, want a, then the cleanup", calls)
	}
	if !strings.Contains(out.String(), "FAIL r#2 cn restart cn kill: restart: exit status 3") {
		t.Errorf("no failed restart line:\n%s", out.String())
	}

	// A process that never answers framework_wait_init true.
	defer func(d time.Duration) { restartReady = d }(restartReady)
	restartReady = 300 * time.Millisecond
	cn = &scripted{answer: func(method string, _ json.RawMessage, _ int) (string, error) {
		if method == tgt.MethodFrameworkWaitInit {
			return "", errors.New("dial unix: no such file or directory")
		}
		return `true`, nil
	}}
	out.Reset()
	r = runner(map[string]Target{roleCN: cn, roleDN: dn}, &out)
	r.Procs = &stubProcs{}
	if res := r.RunScript(context.Background(), s); res.ok {
		t.Errorf("a process that does not come back passes:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "framework_wait_init after the restart: dial unix") {
		t.Errorf("no wait failure:\n%s", out.String())
	}
}

// TestRunnerSkipsARestartWithoutProcs skips a script with a restart step in a
// run that cannot restart a process, and runs the others.
func TestRunnerSkipsARestartWithoutProcs(t *testing.T) {
	target := &scripted{answer: func(string, json.RawMessage, int) (string, error) { return `true`, nil }}
	scripts := []*Script{
		mustParse(t, `{"name": "r", "doc": "d", "role": "dn", "setup": {}, "steps": [{"method": "x"}, {"restart": "dn"}]}`),
		mustParse(t, `{"name": "p", "doc": "d", "role": "dn", "setup": {}, "steps": [{"method": "x"}]}`),
	}
	var out bytes.Buffer
	sum := runner(map[string]Target{roleDN: target}, &out).Run(context.Background(), scripts)
	if sum.Skipped != 1 || sum.Passed != 1 || !sum.OK() {
		t.Errorf("summary %+v:\n%s", sum, out.String())
	}
	if !strings.Contains(out.String(), "SKIP r: needs a restart, which this run cannot make") {
		t.Errorf("no skip line:\n%s", out.String())
	}
	if strings.Count(strings.Join(target.methods(), " "), "x") != 1 {
		t.Errorf("calls %v: the skipped script ran", target.methods())
	}
}

// TestRunnerSkips skips a script whose build or processes this run lacks.
func TestRunnerSkips(t *testing.T) {
	target := &scripted{answer: func(string, json.RawMessage, int) (string, error) { return `true`, nil }}
	scripts := []*Script{
		mustParse(t, `{"name": "p", "doc": "d", "role": "dn", "build": "product", "setup": {}, "steps": [{"method": "x"}]}`),
		mustParse(t, `{"name": "c", "doc": "d", "role": "cn", "setup": {}, "steps": [{"method": "x"}]}`),
		mustParse(t, `{"name": "d", "doc": "d", "role": "dn", "setup": {}, "steps": [{"method": "x"}]}`),
	}
	var out bytes.Buffer
	sum := runner(map[string]Target{roleDN: target}, &out).Run(context.Background(), scripts)
	if sum.Skipped != 2 || sum.Passed != 1 || !sum.OK() {
		t.Errorf("summary %+v:\n%s", sum, out.String())
	}
	if !strings.Contains(out.String(), "SUMMARY build=test scripts=3 passed=1 failed=0 skipped=2") {
		t.Errorf("no summary line:\n%s", out.String())
	}
}

// TestParseScriptRefusals keeps a malformed script from loading.
func TestParseScriptRefusals(t *testing.T) {
	head := `{"name": "s", "doc": "d", "role": "dn", "setup": {}, "steps": `
	for _, c := range []string{
		`{"name": "S", "doc": "d", "role": "dn", "setup": {}, "steps": [{"method": "x"}]}`,
		`{"name": "s", "role": "dn", "setup": {}, "steps": [{"method": "x"}]}`,
		`{"name": "s", "doc": "d", "role": "host", "setup": {}, "steps": [{"method": "x"}]}`,
		`{"name": "s", "doc": "d", "role": "dn", "build": "debug", "setup": {}, "steps": [{"method": "x"}]}`,
		`{"name": "s", "doc": "d", "role": "dn", "setup": {"peer": true}, "steps": [{"method": "x"}]}`,
		`{"name": "s", "doc": "d", "role": "dn", "setup": {}, "steps": []}`,
		`{"name": "s", "doc": "d", "role": "dn", "setup": {}, "steps": [{"method": "x"}], "extra": 1}`,
		`{"name": "s", "doc": "d", "role": "dn", "setup": {"files": [{"name": "f", "size_mib": 0}]}, "steps": [{"method": "x"}]}`,
		head + `[{"method": "x", "on": "cn"}]}`,
		head + `[{"method": "x", "params": [1]}]}`,
		head + `[{"method": "x", "expect": {"result": 1, "error": {}}}]}`,
		head + `[{"method": "x", "expect": {"error": {"class": "busy"}}}]}`,
		head + `[{"method": "x", "expect": {"error": {"errno": "EWHAT"}}}]}`,
		head + `[{"method": "x", "expect": {"error": {}}, "save": {"a": "b"}}]}`,
		head + `[{"method": "bdev_lvol_create", "wait_ms": 100}]}`,
		head + `[{"method": "x", "sleep_ms": 1}]}`,
		head + `[{"note": "nothing"}]}`,
		head + `[{"join": "h"}]}`,
		head + `[{"method": "x", "background": "h"}]}`,
		head + `[{"method": "x", "background": "h", "expect": {"result": true}}, {"join": "h"}]}`,
		head + `[{"method": "x", "expect": {"result": {"$bad": 1}}}]}`,
		head + `[{"method": "x"}], "cleanup": [{"method": "y", "expect": {"result": true}}]}`,
		head + `[{"method": "x", "within_ms": -1}]}`,
		head + `[{"sleep_ms": 5, "within_ms": 5}]}`,
		head + `[{"method": "x", "background": "h", "within_ms": 5}, {"join": "h"}]}`,
		head + `[{"method": "x", "background": "h"}, {"join": "h", "within_ms": 5}]}`,
		head + `[{"method": "x"}], "cleanup": [{"method": "y", "within_ms": 5}]}`,
		head + `[{"restart": "dn", "method": "x"}]}`,
		head + `[{"restart": "dn", "params": {"a": 1}}]}`,
		head + `[{"restart": "dn", "expect": {"result": true}}]}`,
		head + `[{"restart": "dn", "expect": {"error": {}}}]}`,
		head + `[{"restart": "dn", "save": {"a": "b"}}]}`,
		head + `[{"restart": "dn", "wait_ms": 100}]}`,
		head + `[{"restart": "dn", "within_ms": 100}]}`,
		head + `[{"restart": "dn", "sleep_ms": 100}]}`,
		head + `[{"restart": "dn", "background": "h"}]}`,
		head + `[{"restart": "dn", "join": "h"}]}`,
		head + `[{"restart": "dn", "on": "dn"}]}`,
		head + `[{"restart": "cn"}]}`,
		head + `[{"restart": "host"}]}`,
		head + `[{"clean": true}]}`,
		head + `[{"method": "x", "clean": true}]}`,
		head + `[{"method": "x"}], "cleanup": [{"restart": "dn"}]}`,
		head + `[{"method": "x", "background": "h"}, {"restart": "dn"}, {"join": "h"}]}`,
		`{"name": "s", "doc": "d", "role": "cn", "setup": {}, "steps": [{"restart": "dn"}]}`,
	} {
		if _, err := ParseScript([]byte(c)); err == nil {
			t.Errorf("loads: %s", c)
		}
	}
	for _, c := range []string{
		head + `[{"method": "dnvtest_io_status", "params": {"id": 1}, "wait_ms": 100}]}`,
		head + `[{"method": "nvmf_get_subsystems", "wait_ms": 100, "within_ms": 50}]}`,
		head + `[{"method": "x", "background": "h"}, {"sleep_ms": 5}, {"join": "h", "expect": {"error": {}}}]}`,
		head + `[{"restart": "dn"}, {"restart": "dn", "clean": true, "note": "an orderly stop"}]}`,
		head + `[{"method": "x", "background": "h"}, {"join": "h"}, {"restart": "dn"}]}`,
		`{"name": "s", "doc": "d", "role": "cn", "setup": {"peer": true}, "steps": [{"restart": "dn"}, {"restart": "cn"}]}`,
	} {
		if _, err := ParseScript([]byte(c)); err != nil {
			t.Errorf("refused: %s: %v", c, err)
		}
	}
}

// TestLoadScriptsWantsTheFileName ties a script's name to its file.
func TestLoadScriptsWantsTheFileName(t *testing.T) {
	dir := t.TempDir()
	body := `{"name": "one", "doc": "d", "role": "dn", "setup": {}, "steps": [{"method": "x"}]}`
	if err := os.WriteFile(filepath.Join(dir, "two.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadScripts(os.DirFS(dir)); err == nil || !strings.Contains(err.Error(), "two") {
		t.Errorf("a script named apart from its file loads: %v", err)
	}
	if _, err := LoadScripts(os.DirFS(t.TempDir())); err == nil {
		t.Errorf("an empty folder loads")
	}
}

// TestRunUsage refuses wrong use with status 2, and lists the scripts.
func TestRunUsage(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"-build", "debug", "-dn", "x"},
		{"-build", "test"},
		{"-build", "test", "-dn", "x", "extra"},
		{"-nosuch"},
		{"-build", "test", "-dn", "x", "-run", "("},
		{"-build", "test", "-dn", "x", "-run", "^nosuch$"},
		{"-build", "test", "-dn", "x", "-log-level", "loud"},
		{"-build", "test", "-dn", "x", "-scripts", "/nonexistent"},
	} {
		var stdout, stderr bytes.Buffer
		if rc := run(args, &stdout, &stderr); rc != 2 {
			t.Errorf("run %v: status %d, want 2 (%s)", args, rc, stderr.String())
		}
	}
	var stdout, stderr bytes.Buffer
	if rc := run([]string{"-build", "test", "-dn", "x", "-restart-cmd"}, &stdout, &stderr); rc != 2 ||
		!strings.Contains(stderr.String(), "flag needs an argument: -restart-cmd") {
		t.Errorf("-restart-cmd without its command: status %d, want 2 and the flag named (%s)",
			rc, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if rc := run([]string{"-list"}, &stdout, &stderr); rc != 0 ||
		!strings.Contains(stdout.String(), "cn_mirror role=cn build=any peer=false") {
		t.Errorf("-list: status %d:\n%s%s", rc, stdout.String(), stderr.String())
	}
}

// TestProgramRunsAgainstSockets runs the program as the lane does, against
// the sockets of a DN-role and a CN-role fake, and refuses a -build that the
// processes are not.
func TestProgramRunsAgainstSockets(t *testing.T) {
	dir := t.TempDir()
	socks := map[tgtfake.Role]string{}
	for _, role := range []tgtfake.Role{tgtfake.RoleDN, tgtfake.RoleCN} {
		f := tgtfake.New(tgtfake.Options{Role: role, Build: tgtfake.BuildProduct})
		if err := f.Start(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		socks[role] = f.Socket()
	}
	var stdout, stderr bytes.Buffer
	rc := run([]string{"-build", "product", "-dn", socks[tgtfake.RoleDN], "-cn", socks[tgtfake.RoleCN],
		"-run", "^(dn_startup|cn_startup|product_build|dn_test_wrappers)$"}, &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("status %d:\n%s%s", rc, stdout.String(), stderr.String())
	}
	for _, want := range []string{"SCRIPT dn_startup PASS", "SCRIPT cn_startup PASS", "SCRIPT product_build PASS",
		"SKIP dn_test_wrappers: needs the test build", "verdict=PASS"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, stdout.String())
		}
	}
	stdout.Reset()
	stderr.Reset()
	if rc := run([]string{"-build", "test", "-dn", socks[tgtfake.RoleDN]}, &stdout, &stderr); rc != 2 ||
		!strings.Contains(stderr.String(), "not a test build") {
		t.Errorf("a test run against a product build: status %d: %s", rc, stderr.String())
	}
	if rc := run([]string{"-build", "product", "-dn", filepath.Join(dir, "none.sock")}, &stdout, &stderr); rc != 2 {
		t.Errorf("a socket nobody serves: status %d", rc)
	}

	// -restart-cmd: a restart step runs the command's words with the role
	// and the mode, its output in the driver's; a script with a restart step
	// is skipped without it, and a command that fails fails the step.
	scripts := t.TempDir()
	body := `{"name": "restarts", "doc": "d", "role": "dn", "setup": {}, "steps": [
		{"method": "framework_wait_init", "expect": {"result": true}},
		{"restart": "dn"},
		{"restart": "dn", "clean": true},
		{"method": "framework_wait_init", "expect": {"result": true}}]}`
	if err := os.WriteFile(filepath.Join(scripts, "restarts.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := filepath.Join(scripts, "restart.sh")
	args := cmd + ".args"
	if err := os.WriteFile(cmd, []byte("echo \"restart-cmd: $*\"\necho \"$*\" >> \"$0.args\"\nexit ${RC:-0}\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	base := []string{"-build", "product", "-dn", socks[tgtfake.RoleDN], "-scripts", scripts}
	stdout.Reset()
	if rc := run(append(base, "-restart-cmd", "sh "+cmd), &stdout, &stderr); rc != 0 {
		t.Fatalf("status %d:\n%s%s", rc, stdout.String(), stderr.String())
	}
	for _, want := range []string{"restart-cmd: dn kill", "ok   restarts#2 dn restart dn kill",
		"restart-cmd: dn term", "ok   restarts#3 dn restart dn term", "SCRIPT restarts PASS"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, stdout.String())
		}
	}
	if b, err := os.ReadFile(args); err != nil || string(b) != "dn kill\ndn term\n" {
		t.Errorf("the command got %q (%v), want dn kill, then dn term", b, err)
	}
	stdout.Reset()
	if rc := run(base, &stdout, &stderr); rc != 0 ||
		!strings.Contains(stdout.String(), "SKIP restarts: needs a restart, which this run cannot make") {
		t.Errorf("without -restart-cmd: status %d:\n%s", rc, stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if rc := run(append(base, "-restart-cmd", " "), &stdout, &stderr); rc != 2 ||
		!strings.Contains(stderr.String(), "-restart-cmd names no command") || stdout.Len() != 0 {
		t.Errorf("a blank -restart-cmd against served sockets: status %d:\n%s%s", rc, stdout.String(),
			stderr.String())
	}
	stdout.Reset()
	t.Setenv("RC", "3")
	if rc := run(append(base, "-restart-cmd", "sh "+cmd), &stdout, &stderr); rc != 1 ||
		!strings.Contains(stdout.String(), "FAIL restarts#2 dn restart dn kill: restart: sh "+cmd+
			" dn kill: exit status 3") {
		t.Errorf("a failing command: status %d:\n%s", rc, stdout.String())
	}
}
