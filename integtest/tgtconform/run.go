package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// Target is one dnv_tgt process: a call and its raw answer. *tgt.Client is
// one (CallRaw), so the conformance runs go through the agents' own client
// and its error classes.
type Target interface {
	CallRaw(ctx context.Context, method string, params any) (json.RawMessage, error)
}

// Files makes and removes a script's aio files on the machine of a role's
// process.
type Files interface {
	Create(role, path string, size uint64) error
	Remove(role, path string) error
}

// Procs ends and starts the dnv_tgt of a role.
type Procs interface {
	// Restart ends the process of role, with SIGTERM and an exit status of 0
	// wanted when clean is true, else with SIGKILL, and starts it again with
	// the same role config, socket, core mask and memory; it returns once the
	// new process serves its socket, or with why it does not.
	Restart(ctx context.Context, role string, clean bool) error
}

// restartReady bounds the wait, after a restart, for the new process's
// framework_wait_init to answer true.
var restartReady = 90 * time.Second

// osFiles makes the files on this machine, where both processes run.
type osFiles struct{}

func (osFiles) Create(_, p string, size uint64) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := f.Truncate(int64(size)); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (osFiles) Remove(_, p string) error {
	err := os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// pollInterval is the gap between two tries of a step with wait_ms.
const pollInterval = 100 * time.Millisecond

// Runner runs scripts against the processes of one build and prints one
// line per step and one per script.
type Runner struct {
	// Targets are the processes by role; a script whose role, or whose
	// peer, has none is skipped.
	Targets map[string]Target
	// Build is the build of every target, "test" or "product".
	Build string
	// Work is the folder of the aio files.
	Work string
	// Addr and Port are the NVMe/TCP listener address and the first of
	// the three ports the scripts use (${addr}, ${port}, ${port2},
	// ${port3}): the DN-role process listens on the first two, the CN-role
	// one on the third, so that the two processes never share a port.
	Addr string
	Port int
	// Files makes the aio files.
	Files Files
	// Out takes the report lines.
	Out io.Writer
	// Verbose also prints the cleanup steps' answers.
	Verbose bool
	// Gaps names steps ("script#n") whose difference is known and
	// recorded elsewhere: their failure is reported as GAP and does not end
	// or fail the script, and their pass is reported as a stale gap, which
	// fails it.
	Gaps map[string]string
	// Procs restarts a role's process for a restart step; nil skips every
	// script that holds one. The targets' clients are kept: a connection the
	// end of a process breaks is closed and never used again, and the next
	// call opens a new one.
	Procs Procs
}

// Summary counts a run's outcome.
type Summary struct {
	Scripts, Passed, Failed, Skipped int
	Steps, FailedSteps, GapSteps     int
	// FailedScripts names the scripts that failed.
	FailedScripts []string
}

// OK says whether nothing failed.
func (s Summary) OK() bool { return s.Failed == 0 }

// Run runs scripts in order and prints the summary line.
func (r *Runner) Run(ctx context.Context, scripts []*Script) Summary {
	var sum Summary
	for _, s := range scripts {
		sum.Scripts++
		if why := r.skip(s); why != "" {
			sum.Skipped++
			fmt.Fprintf(r.Out, "SKIP %s: %s\n", s.Name, why)
			continue
		}
		res := r.RunScript(ctx, s)
		sum.Steps += res.steps
		sum.FailedSteps += res.failedSteps
		sum.GapSteps += res.gaps
		if res.ok {
			sum.Passed++
		} else {
			sum.Failed++
			sum.FailedScripts = append(sum.FailedScripts, s.Name)
		}
	}
	verdict := "PASS"
	if !sum.OK() {
		verdict = "FAIL"
	}
	fmt.Fprintf(r.Out, "SUMMARY build=%s scripts=%d passed=%d failed=%d skipped=%d steps=%d "+
		"failed_steps=%d gaps=%d verdict=%s\n", r.Build, sum.Scripts, sum.Passed, sum.Failed,
		sum.Skipped, sum.Steps, sum.FailedSteps, sum.GapSteps, verdict)
	if len(sum.FailedScripts) > 0 {
		fmt.Fprintf(r.Out, "FAILED %s\n", strings.Join(sum.FailedScripts, " "))
	}
	return sum
}

// skip is why s does not run here, or "".
func (r *Runner) skip(s *Script) string {
	if s.Build != "" && s.Build != r.Build {
		return fmt.Sprintf("needs the %s build, this is the %s build", s.Build, r.Build)
	}
	if r.Targets[s.Role] == nil {
		return fmt.Sprintf("no %s-role process given", s.Role)
	}
	if s.Setup.Peer && r.Targets[roleDN] == nil {
		return "no dn-role process given for the peer"
	}
	if r.Procs == nil && s.hasRestart() {
		return "needs a restart, which this run cannot make"
	}
	return ""
}

// scriptResult is one script's outcome.
type scriptResult struct {
	ok                       bool
	steps, failedSteps, gaps int
}

// RunScript runs one script: its files, its steps up to the first that
// fails, its cleanup, the residue check, and the removal of its files. The
// result is named so that a failure of the deferred removal reaches the
// caller.
func (r *Runner) RunScript(ctx context.Context, s *Script) (res scriptResult) {
	res = scriptResult{ok: true}
	fail := func(format string, a ...any) {
		res.ok = false
		fmt.Fprintf(r.Out, "FAIL %s: %s\n", s.Name, fmt.Sprintf(format, a...))
	}
	vars := map[string]json.RawMessage{}
	setString := func(k, v string) {
		b, _ := json.Marshal(v)
		vars[k] = b
	}
	setString("addr", r.Addr)
	vars["port"] = json.RawMessage(strconv.Quote(strconv.Itoa(r.Port)))
	vars["port2"] = json.RawMessage(strconv.Quote(strconv.Itoa(r.Port + 1)))
	vars["port3"] = json.RawMessage(strconv.Quote(strconv.Itoa(r.Port + 2)))
	setString("script", s.Name)
	setString("work", r.Work)
	var made []File
	defer func() {
		for _, f := range made {
			if err := r.Files.Remove(r.roleOf(s, f.On), r.filePath(s, f)); err != nil {
				fail("remove file %s: %v", f.Name, err)
			}
		}
		verdict := "PASS"
		if !res.ok {
			verdict = "FAIL"
		}
		fmt.Fprintf(r.Out, "SCRIPT %s %s steps=%d failed=%d gaps=%d\n", s.Name, verdict,
			res.steps, res.failedSteps, res.gaps)
	}()
	for _, f := range s.Setup.Files {
		p := r.filePath(s, f)
		if err := r.Files.Create(r.roleOf(s, f.On), p, f.SizeMiB<<20); err != nil {
			fail("make file %s: %v", f.Name, err)
			return res
		}
		made = append(made, f)
		setString("file."+f.Name, p)
	}

	bg := map[string]chan answer{}
	for i := range s.Steps {
		st := &s.Steps[i]
		id := fmt.Sprintf("%s#%d", s.Name, i+1)
		res.steps++
		why := r.runStep(ctx, s, st, vars, bg)
		gap, isGap := r.Gaps[id]
		switch {
		case why == "" && isGap:
			res.failedSteps++
			fmt.Fprintf(r.Out, "FAIL %s %s %s: passes, but is listed as a known gap (%s)\n",
				id, stepRole(s, st), label(st), gap)
			res.ok = false
		case why == "":
			fmt.Fprintf(r.Out, "ok   %s %s %s%s\n", id, stepRole(s, st), label(st), note(st))
		case isGap:
			res.gaps++
			fmt.Fprintf(r.Out, "GAP  %s %s %s: %s [known: %s]\n", id, stepRole(s, st), label(st),
				why, gap)
		default:
			res.failedSteps++
			res.ok = false
			fmt.Fprintf(r.Out, "FAIL %s %s %s%s: %s\n", id, stepRole(s, st), label(st), note(st), why)
		}
		if why != "" && !isGap {
			break
		}
	}
	// A background call the script did not join, as when a step failed
	// before the join, ends before the cleanup starts.
	for _, ch := range bg {
		<-ch
	}

	for i := range s.Cleanup {
		st := &s.Cleanup[i]
		params, err := substitute(st.Params, vars)
		if err != nil {
			if r.Verbose {
				fmt.Fprintf(r.Out, "     %s cleanup#%d %s: %v\n", s.Name, i+1, st.Method, err)
			}
			continue
		}
		if st.Method == "" {
			sleep(ctx, time.Duration(st.SleepMs)*time.Millisecond)
			continue
		}
		_, err = r.Targets[r.roleOf(s, st.On)].CallRaw(ctx, st.Method, rawParams(params))
		if r.Verbose {
			out := "done"
			if err != nil {
				out = err.Error()
			}
			fmt.Fprintf(r.Out, "     %s cleanup#%d %s %s: %s\n", s.Name, i+1, r.roleOf(s, st.On),
				st.Method, out)
		}
	}

	roles := []string{s.Role}
	if s.Setup.Peer {
		roles = append(roles, roleDN)
	}
	for _, role := range roles {
		if left := residue(ctx, r.Targets[role]); left != "" {
			fail("residue on the %s-role process after the cleanup: %s", role, left)
		}
	}
	return res
}

// filePath is the path of a script's aio file.
func (r *Runner) filePath(s *Script, f File) string {
	return filepath.Join(r.Work, s.Name+"-"+f.Name+".img")
}

// roleOf is the role a step or file names, or the script's.
func (r *Runner) roleOf(s *Script, on string) string {
	if on == "" {
		return s.Role
	}
	return on
}

// stepRole is the role of the process a step goes to: the one it restarts,
// the one it names, or the script's.
func stepRole(s *Script, st *Step) string {
	switch {
	case st.Restart != "":
		return st.Restart
	case st.On != "":
		return st.On
	}
	return s.Role
}

func label(st *Step) string {
	switch {
	case st.Restart != "" && st.Clean:
		return "restart " + st.Restart + " term"
	case st.Restart != "":
		return "restart " + st.Restart + " kill"
	case st.Join != "":
		return "join " + st.Join
	case st.Method == "":
		return fmt.Sprintf("sleep %d ms", st.SleepMs)
	case st.Background != "":
		return st.Method + " in the background as " + st.Background
	}
	return st.Method
}

// answer is the answer of a background call.
type answer struct {
	raw json.RawMessage
	err error
}

func note(st *Step) string {
	if st.Note == "" {
		return ""
	}
	return " (" + st.Note + ")"
}

// runStep runs one step and returns "" when its expectation holds, else
// why not. bg holds the background calls not yet joined.
func (r *Runner) runStep(ctx context.Context, s *Script, st *Step, vars map[string]json.RawMessage,
	bg map[string]chan answer) string {
	if st.Restart != "" {
		return r.restart(ctx, st)
	}
	if st.Method == "" && st.Join == "" {
		sleep(ctx, time.Duration(st.SleepMs)*time.Millisecond)
		return ""
	}
	params, err := substitute(st.Params, vars)
	if err != nil {
		return err.Error()
	}
	target := r.Targets[r.roleOf(s, st.On)]
	if st.Background != "" {
		ch := make(chan answer, 1)
		bg[st.Background] = ch
		go func() {
			raw, err := target.CallRaw(ctx, st.Method, rawParams(params))
			ch <- answer{raw, err}
		}()
		return ""
	}
	var pattern value
	if st.Expect.Result != nil {
		raw, err := substitute(st.Expect.Result, vars)
		if err != nil {
			return "expect.result: " + err.Error()
		}
		if pattern, err = decode(raw); err != nil {
			return "expect.result: " + err.Error()
		}
	}
	var errWant *ErrorExpect
	if st.Expect.Error != nil {
		e := *st.Expect.Error
		e.Contains = substituteText(e.Contains, vars)
		e.Message = substituteText(e.Message, vars)
		errWant = &e
	}
	save := func(result value) string {
		for k, p := range st.Save {
			v, err := lookup(result, p)
			if err != nil {
				return "save " + k + ": " + err.Error()
			}
			b, _ := json.Marshal(v)
			vars[k] = b
		}
		return ""
	}
	if st.Join != "" {
		a := <-bg[st.Join]
		delete(bg, st.Join)
		why, result := judge(a.raw, a.err, pattern, errWant)
		if why != "" {
			return why
		}
		return save(result)
	}
	deadline := time.Now().Add(time.Duration(st.WaitMs) * time.Millisecond)
	for {
		start := time.Now()
		raw, callErr := target.CallRaw(ctx, st.Method, rawParams(params))
		took := time.Since(start)
		if bound := time.Duration(st.WithinMs) * time.Millisecond; bound > 0 && took > bound {
			return fmt.Sprintf("answered after %d ms, want within %d ms", took.Milliseconds(),
				st.WithinMs)
		}
		why, result := judge(raw, callErr, pattern, errWant)
		if why == "" {
			return save(result)
		}
		if st.WaitMs == 0 || !time.Now().Before(deadline) || ctx.Err() != nil {
			if st.WaitMs > 0 {
				why += fmt.Sprintf(" (still after %d ms)", st.WaitMs)
			}
			return why
		}
		sleep(ctx, pollInterval)
	}
}

// restart runs a restart step: the role's process ends and starts through
// Procs, then the new process's framework_wait_init is asked until it answers
// true, for restartReady at most. It returns "" once it does, else why not.
func (r *Runner) restart(ctx context.Context, st *Step) string {
	if r.Procs == nil {
		return "no way to restart a process in this run"
	}
	if err := r.Procs.Restart(ctx, st.Restart, st.Clean); err != nil {
		return "restart: " + err.Error()
	}
	target := r.Targets[st.Restart]
	wctx, cancel := context.WithTimeout(ctx, restartReady)
	defer cancel()
	why := "no answer"
	for {
		raw, err := target.CallRaw(wctx, tgt.MethodFrameworkWaitInit, nil)
		if err == nil && strings.TrimSpace(string(raw)) == "true" {
			return ""
		}
		if wctx.Err() != nil {
			return fmt.Sprintf("%s after the restart: %s (still after %s)", tgt.MethodFrameworkWaitInit,
				why, restartReady)
		}
		if err != nil {
			why = err.Error()
		} else {
			why = "answered " + string(raw)
		}
		sleep(wctx, pollInterval)
	}
}

// judge compares one answer with the step's expectation: pattern for a
// result, errWant for an error answer. It returns "" and the decoded result
// when the answer matches.
func judge(raw json.RawMessage, callErr error, pattern value, errWant *ErrorExpect) (string, value) {
	if callErr != nil {
		var te *tgt.Error
		if !errors.As(callErr, &te) {
			return fmt.Sprintf("no answer: %v", callErr), nil
		}
		if errWant == nil {
			return fmt.Sprintf("error %d %q, want a result", te.Code, te.Message), nil
		}
		return judgeError(callErr, te, errWant), nil
	}
	if errWant != nil {
		return fmt.Sprintf("result %s, want an error", show(rawValue(raw))), nil
	}
	v, err := decode(raw)
	if err != nil {
		return fmt.Sprintf("result does not decode: %v", err), nil
	}
	if pattern != nil {
		if why := match(pattern, v, true, ""); why != "" {
			return why, nil
		}
	}
	return "", v
}

// judgeError compares an error answer with what a step wants.
func judgeError(err error, te *tgt.Error, want *ErrorExpect) string {
	got := fmt.Sprintf("error %d %q", te.Code, te.Message)
	if want.Code != nil && te.Code != *want.Code {
		return fmt.Sprintf("%s, want code %d", got, *want.Code)
	}
	if want.Errno != "" && te.Errno() != errnoNames[want.Errno] {
		return fmt.Sprintf("%s (errno %d), want errno %s", got, te.Errno(), want.Errno)
	}
	if want.Class != "" && !errorClasses[want.Class](err) {
		return fmt.Sprintf("%s, want class %s", got, want.Class)
	}
	if want.Contains != "" && !strings.Contains(te.Message, want.Contains) {
		return fmt.Sprintf("%s, want a message holding %q", got, want.Contains)
	}
	if want.Message != "" && te.Message != want.Message {
		return fmt.Sprintf("%s, want message %q", got, want.Message)
	}
	return ""
}

// rawValue is raw decoded for a message, or raw as text when it does not
// decode.
func rawValue(raw json.RawMessage) value {
	v, err := decode(raw)
	if err != nil {
		return string(raw)
	}
	return v
}

// rawParams is a step's params for CallRaw: nil sends no params member.
func rawParams(p json.RawMessage) any {
	if len(p) == 0 {
		return nil
	}
	return p
}

var varRE = regexp.MustCompile(`\$\{([a-z0-9_.]+)\}`)

// substitute replaces every ${NAME} in the strings of raw: a string that is
// one ${NAME} becomes the variable's JSON value, whatever its type, and a
// ${NAME} inside a longer string becomes the variable's text (a string's
// own text, else its JSON).
func substitute(raw json.RawMessage, vars map[string]json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	v, err := decode(raw)
	if err != nil {
		return nil, err
	}
	out, err := substituteValue(v, vars)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func substituteValue(v value, vars map[string]json.RawMessage) (value, error) {
	switch x := v.(type) {
	case string:
		if m := varRE.FindStringSubmatch(x); m != nil && m[0] == x {
			raw, ok := vars[m[1]]
			if !ok {
				return nil, fmt.Errorf("no variable %s", m[1])
			}
			return decode(raw)
		}
		var missing string
		s := varRE.ReplaceAllStringFunc(x, func(ref string) string {
			name := varRE.FindStringSubmatch(ref)[1]
			raw, ok := vars[name]
			if !ok {
				missing = name
				return ref
			}
			return textOf(raw)
		})
		if missing != "" {
			return nil, fmt.Errorf("no variable %s", missing)
		}
		return s, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			s, err := substituteValue(e, vars)
			if err != nil {
				return nil, err
			}
			out[k] = s
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			s, err := substituteValue(e, vars)
			if err != nil {
				return nil, err
			}
			out[i] = s
		}
		return out, nil
	}
	return v, nil
}

// substituteText replaces the ${NAME} references of a plain text, leaving
// unknown ones as they are.
func substituteText(s string, vars map[string]json.RawMessage) string {
	return varRE.ReplaceAllStringFunc(s, func(ref string) string {
		if raw, ok := vars[varRE.FindStringSubmatch(ref)[1]]; ok {
			return textOf(raw)
		}
		return ref
	})
}

// textOf is a variable's text: a string's own text, else its JSON.
func textOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// residue lists what a process holds beyond what it had at its start: any
// bdev, lvol store, NVMe controller, or subsystem but the discovery one.
func residue(ctx context.Context, t Target) string {
	var left []string
	list := func(method string, keep func(map[string]any) bool, key string) {
		raw, err := t.CallRaw(ctx, method, nil)
		if err != nil {
			left = append(left, fmt.Sprintf("%s: %v", method, err))
			return
		}
		v, err := decode(raw)
		if err != nil {
			left = append(left, fmt.Sprintf("%s: %v", method, err))
			return
		}
		arr, _ := v.([]any)
		var names []string
		for _, e := range arr {
			m, _ := e.(map[string]any)
			if keep != nil && keep(m) {
				continue
			}
			names = append(names, fmt.Sprint(m[key]))
		}
		if len(names) > 0 {
			left = append(left, fmt.Sprintf("%s: %s", method, strings.Join(names, ", ")))
		}
	}
	list(tgt.MethodBdevGetBdevs, nil, "name")
	list(tgt.MethodBdevLvolGetLvstores, nil, "name")
	list(tgt.MethodBdevNvmeGetControllers, nil, "name")
	list(tgt.MethodNvmfGetSubsystems, func(m map[string]any) bool {
		return m["subtype"] == "Discovery"
	}, "nqn")
	return strings.Join(left, "; ")
}

// sleep waits d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
