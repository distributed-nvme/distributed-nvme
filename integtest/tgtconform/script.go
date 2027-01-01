package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The roles of a dnv_tgt process a script runs against.
const (
	roleDN = "dn"
	roleCN = "cn"
)

// The builds of dnv_tgt: the product build, and the test build, which adds
// the fault bdevs and the dnvtest RPCs. A script names the one it needs, or
// none.
const (
	buildTest    = "test"
	buildProduct = "product"
)

// Script is one conformance script: a sequence of steps against a DN-role
// dnv_tgt or a CN-role one, the latter with the DN-role process of the same
// run as its peer when the script attaches legs.
type Script struct {
	// Name is the file's base name without ".json".
	Name string `json:"name"`
	// Doc says what the script holds the target to.
	Doc string `json:"doc"`
	// Role is the role of the process the steps go to by default.
	Role string `json:"role"`
	// Build is the build the script needs, or "" for either.
	Build string `json:"build,omitempty"`
	// Setup is what the driver prepares before the first step.
	Setup Setup `json:"setup"`
	// Steps run in order; the first that fails ends the script.
	Steps []Step `json:"steps"`
	// Cleanup runs after the steps, also after a failed one, and its
	// errors are not compared: it removes what the steps made, so that the
	// residue check after it finds the processes as the script found them.
	Cleanup []Step `json:"cleanup,omitempty"`
}

// Setup is what a script needs besides its process.
type Setup struct {
	// Files are the aio files the driver makes before the steps and
	// removes after the cleanup.
	Files []File `json:"files,omitempty"`
	// Peer says that the steps also talk to the DN-role process ("on":
	// "dn"), which a CN script needs to attach legs.
	Peer bool `json:"peer,omitempty"`
}

// File is an aio file of SizeMiB MiB, zero filled, on the machine of the
// process On (default: the script's role). Steps name its path ${file.NAME}.
type File struct {
	Name    string `json:"name"`
	SizeMiB uint64 `json:"size_mib"`
	On      string `json:"on,omitempty"`
}

// Step is one call and its expectation, a pause (SleepMs, no Method), or the
// end of a process and its start again (Restart, no Method).
type Step struct {
	// Note says what the step shows; it is printed with the step.
	Note string `json:"note,omitempty"`
	// Restart ends the process of this role ("dn" or "cn") and starts it
	// again with the same role config, socket, core mask and memory; the
	// steps after it go to the new instance. The aio files stay: they are
	// the disks. A step with it has nothing else but Clean and Note.
	Restart string `json:"restart,omitempty"`
	// Clean ends the process with SIGTERM and wants its exit status 0;
	// without it the process is killed (SIGKILL), as a crash ends it.
	Clean bool `json:"clean,omitempty"`
	// On is the process the call goes to: "dn" or "cn", default the role.
	On string `json:"on,omitempty"`
	// Method and Params are the call; Params absent sends no params member.
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	// Expect is what the answer must be; empty: any success.
	Expect Expect `json:"expect"`
	// Save binds variables to members of a successful result, by path
	// ("uuid", "[0].name", "slots[1].term"; "" is the whole result), for
	// later steps to use as ${NAME}.
	Save map[string]string `json:"save,omitempty"`
	// WaitMs repeats a read until its expectation holds, for at most this
	// many milliseconds: the target settles some state in the background.
	WaitMs int `json:"wait_ms,omitempty"`
	// WithinMs bounds each try's answer: a call answered after this many
	// milliseconds fails the step, whatever the answer, so that a target
	// that stalls (its reactor waiting on itself) fails a script whose
	// client would wait for it.
	WithinMs int `json:"within_ms,omitempty"`
	// SleepMs pauses the script; a step with it has no Method.
	SleepMs int `json:"sleep_ms,omitempty"`
	// Background sends the call and goes on without its answer, which a
	// later step with Join of the same tag waits for and judges: a call
	// that holds dnv_tgt (a hydrate over a slow source) while other steps
	// call. A step with it has no expectation.
	Background string `json:"background,omitempty"`
	// Join waits for the answer of the earlier Background call of this tag
	// and judges it by Expect and Save; a step with it has no Method.
	Join string `json:"join,omitempty"`
}

// Expect is a step's expectation: Result for a success, Error for a refusal.
type Expect struct {
	// Result is a pattern (match.go) the result must match; absent: any.
	Result json.RawMessage `json:"result,omitempty"`
	// Error, when set, wants an error answer.
	Error *ErrorExpect `json:"error,omitempty"`
}

// ErrorExpect describes the error answer a step wants; every field given
// must hold, and an empty one accepts any error answer (never a call that
// went unanswered).
type ErrorExpect struct {
	// Code is the JSON-RPC error code.
	Code *int `json:"code,omitempty"`
	// Errno is the errno the answer carries as agent/tgt reads it
	// (Error.Errno): "EBUSY", "ENODEV", ...
	Errno string `json:"errno,omitempty"`
	// Class is an error class of agent/tgt the agents tell apart.
	Class string `json:"class,omitempty"`
	// Contains is text the message holds; Message the whole message.
	Contains string `json:"contains,omitempty"`
	Message  string `json:"message,omitempty"`
}

// The error classes of agent/tgt a script can name.
var errorClasses = map[string]func(error) bool{
	"not_found":           tgt.IsNotFound,
	"remove_host_timeout": tgt.IsRemoveHostTimeout,
	"method_missing":      tgt.IsMethodMissing,
	"wrong_state":         tgt.IsWrongState,
}

// errnoNames are the errnos a script can name.
var errnoNames = map[string]syscall.Errno{
	"EPERM": syscall.EPERM, "ENOENT": syscall.ENOENT, "EIO": syscall.EIO,
	"ENXIO": syscall.ENXIO, "E2BIG": syscall.E2BIG, "EAGAIN": syscall.EAGAIN,
	"ENOMEM": syscall.ENOMEM, "EACCES": syscall.EACCES, "EFAULT": syscall.EFAULT,
	"EBUSY": syscall.EBUSY, "EEXIST": syscall.EEXIST, "ENODEV": syscall.ENODEV,
	"EINVAL": syscall.EINVAL, "EFBIG": syscall.EFBIG, "ENOSPC": syscall.ENOSPC,
	"EROFS": syscall.EROFS, "ERANGE": syscall.ERANGE, "EILSEQ": syscall.EILSEQ,
	"ENOTSUP": syscall.ENOTSUP, "ETIMEDOUT": syscall.ETIMEDOUT,
	"EALREADY": syscall.EALREADY, "ESTALE": syscall.ESTALE,
	"ECANCELED": syscall.ECANCELED, "ENOKEY": syscall.ENOKEY,
	"ESHUTDOWN": syscall.ESHUTDOWN, "ENOTEMPTY": syscall.ENOTEMPTY,
	"EBADF": syscall.EBADF, "ENOTCONN": syscall.ENOTCONN, "ENOTBLK": syscall.ENOTBLK,
}

var nameRE = regexp.MustCompile(`^[a-z0-9_]+$`)

// LoadScripts reads every *.json file of fsys's top folder, in name order,
// and checks each (check).
func LoadScripts(fsys fs.FS) ([]*Script, error) {
	names, err := fs.Glob(fsys, "*.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	var out []*Script
	for _, n := range names {
		b, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, err
		}
		s, err := ParseScript(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		if want := strings.TrimSuffix(path.Base(n), ".json"); s.Name != want {
			return nil, fmt.Errorf("%s: name %q, want the file's name %q", n, s.Name, want)
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no script (*.json) found")
	}
	return out, nil
}

// ParseScript decodes one script strictly (an unknown member is an error)
// and checks it.
func ParseScript(b []byte) (*Script, error) {
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	var s Script
	if err := d.Decode(&s); err != nil {
		return nil, err
	}
	if d.More() {
		return nil, fmt.Errorf("more than one JSON value")
	}
	if err := s.check(); err != nil {
		return nil, err
	}
	return &s, nil
}

// check holds a script to the rules its fields' comments state.
func (s *Script) check() error {
	if !nameRE.MatchString(s.Name) {
		return fmt.Errorf("name %q: lower-case letters, digits and _ only", s.Name)
	}
	if s.Doc == "" {
		return fmt.Errorf("no doc")
	}
	if s.Role != roleDN && s.Role != roleCN {
		return fmt.Errorf("role %q, want dn or cn", s.Role)
	}
	if s.Build != "" && s.Build != buildTest && s.Build != buildProduct {
		return fmt.Errorf("build %q, want test, product or none", s.Build)
	}
	if s.Setup.Peer && s.Role != roleCN {
		return fmt.Errorf("a peer is the DN-role process of a cn script")
	}
	files := map[string]bool{}
	for _, f := range s.Setup.Files {
		if !nameRE.MatchString(f.Name) || files[f.Name] {
			return fmt.Errorf("file %q: a name of its own, of lower-case letters, digits and _", f.Name)
		}
		files[f.Name] = true
		if f.SizeMiB == 0 {
			return fmt.Errorf("file %s: no size", f.Name)
		}
		if err := s.checkOn(f.On); err != nil {
			return fmt.Errorf("file %s: %w", f.Name, err)
		}
	}
	if len(s.Steps) == 0 {
		return fmt.Errorf("no steps")
	}
	tags := map[string]bool{}
	for i := range s.Steps {
		if err := s.checkStep(&s.Steps[i], false, tags); err != nil {
			return fmt.Errorf("step %d: %w", i+1, err)
		}
	}
	if len(tags) > 0 {
		return fmt.Errorf("background calls %s have no join", strings.Join(sortedKeys(tags), ", "))
	}
	for i := range s.Cleanup {
		if err := s.checkStep(&s.Cleanup[i], true, tags); err != nil {
			return fmt.Errorf("cleanup step %d: %w", i+1, err)
		}
	}
	return nil
}

func (s *Script) checkOn(on string) error {
	switch on {
	case "", s.Role:
		return nil
	case roleDN:
		if s.Setup.Peer {
			return nil
		}
		return fmt.Errorf("on dn needs setup.peer")
	}
	return fmt.Errorf("on %q: the script's role, or dn with setup.peer", on)
}

func (s *Script) checkStep(st *Step, cleanup bool, tags map[string]bool) error {
	if st.Restart != "" || st.Clean {
		return s.checkRestart(st, cleanup, tags)
	}
	if err := s.checkOn(st.On); err != nil {
		return err
	}
	if st.Join != "" {
		if cleanup || st.Method != "" || st.SleepMs != 0 || len(st.Params) > 0 || st.WaitMs != 0 ||
			st.WithinMs != 0 || st.Background != "" || st.On != "" {
			return fmt.Errorf("a join step has no method, params, on, wait, bound or sleep")
		}
		if !tags[st.Join] {
			return fmt.Errorf("join %q names no earlier background call", st.Join)
		}
		delete(tags, st.Join)
		return s.checkExpect(st)
	}
	if st.Method == "" {
		if st.SleepMs <= 0 || len(st.Params) > 0 || st.Expect.Result != nil ||
			st.Expect.Error != nil || st.WaitMs != 0 || st.WithinMs != 0 || len(st.Save) > 0 ||
			st.Background != "" {
			return fmt.Errorf("a step without a method is a sleep_ms or a join and nothing else")
		}
		return nil
	}
	if st.SleepMs != 0 {
		return fmt.Errorf("sleep_ms with a method")
	}
	if st.Background != "" {
		if cleanup || st.Expect.Result != nil || st.Expect.Error != nil || len(st.Save) > 0 ||
			st.WaitMs != 0 || st.WithinMs != 0 {
			return fmt.Errorf("a background call has no expectation, save, wait or bound: its join has")
		}
		if !nameRE.MatchString(st.Background) || tags[st.Background] {
			return fmt.Errorf("background %q: a tag of its own, of lower-case letters, digits and _",
				st.Background)
		}
		tags[st.Background] = true
	}
	if len(st.Params) > 0 {
		v, err := decode(st.Params)
		if err != nil {
			return fmt.Errorf("params: %w", err)
		}
		if _, ok := v.(map[string]any); !ok {
			return fmt.Errorf("params must be an object")
		}
	}
	if cleanup {
		if st.Expect.Result != nil || st.Expect.Error != nil || len(st.Save) > 0 || st.WaitMs != 0 ||
			st.WithinMs != 0 {
			return fmt.Errorf("a cleanup step has no expectation, save, wait or bound")
		}
		return nil
	}
	if st.WithinMs < 0 {
		return fmt.Errorf("within_ms %d: a bound is positive", st.WithinMs)
	}
	if st.WaitMs < 0 || st.WaitMs > 0 && !pollable(st.Method) {
		return fmt.Errorf("wait_ms repeats reads only, and %s is no read", st.Method)
	}
	return s.checkExpect(st)
}

// checkRestart holds a restart step to its rules: a step of its own, never in
// the cleanup, never while a background call waits for its join (the end of
// the process would drop that call), and of a process the script talks to.
func (s *Script) checkRestart(st *Step, cleanup bool, tags map[string]bool) error {
	switch {
	case st.Restart == "":
		return fmt.Errorf("clean belongs to a restart step")
	case cleanup:
		return fmt.Errorf("a restart is no cleanup step")
	case st.Method != "" || len(st.Params) > 0 || st.Expect.Result != nil || st.Expect.Error != nil ||
		len(st.Save) > 0 || st.WaitMs != 0 || st.WithinMs != 0 || st.SleepMs != 0 ||
		st.Background != "" || st.Join != "" || st.On != "":
		return fmt.Errorf("a restart step has no method, params, on, expectation, save, wait, " +
			"bound, sleep, background or join")
	case len(tags) > 0:
		return fmt.Errorf("a restart while background calls %s wait for their join",
			strings.Join(sortedKeys(tags), ", "))
	}
	if st.Restart != s.Role && (st.Restart != roleDN || !s.Setup.Peer) {
		return fmt.Errorf("restart %q: the script's role, or dn with setup.peer", st.Restart)
	}
	return nil
}

// hasRestart says whether a step of the script ends and starts a process.
func (s *Script) hasRestart() bool {
	for _, st := range s.Steps {
		if st.Restart != "" {
			return true
		}
	}
	return false
}

// pollable says whether a step may repeat its call until the answer
// matches: a read (agent/tgt IsRead), or the status of a test IO or load,
// which changes nothing but the record of a result it hands back once.
func pollable(method string) bool {
	return tgt.IsRead(method) || method == tgt.MethodDnvtestIoStatus ||
		method == tgt.MethodDnvtestLoadStatus
}

// checkExpect checks a step's expectation and saves.
func (s *Script) checkExpect(st *Step) error {
	if st.Expect.Result != nil && st.Expect.Error != nil {
		return fmt.Errorf("both a result and an error expected")
	}
	if st.Expect.Result != nil {
		p, err := decode(st.Expect.Result)
		if err != nil {
			return fmt.Errorf("expect.result: %w", err)
		}
		if err := checkPattern(p); err != nil {
			return fmt.Errorf("expect.result: %w", err)
		}
	}
	if e := st.Expect.Error; e != nil {
		if e.Class != "" && errorClasses[e.Class] == nil {
			return fmt.Errorf("expect.error.class %q, want one of %s", e.Class,
				strings.Join(sortedKeys(errorClasses), ", "))
		}
		if e.Errno != "" && errnoNames[e.Errno] == 0 {
			return fmt.Errorf("expect.error.errno %q is not one of %s", e.Errno,
				strings.Join(sortedKeys(errnoNames), ", "))
		}
		if len(st.Save) > 0 {
			return fmt.Errorf("save with an error expected")
		}
	}
	for k := range st.Save {
		if !nameRE.MatchString(k) {
			return fmt.Errorf("save %q: lower-case letters, digits and _ only", k)
		}
	}
	return nil
}

// methods lists the methods the script's steps call, cleanup left out.
func (s *Script) methods() []string {
	seen := map[string]bool{}
	var out []string
	for _, st := range s.Steps {
		if st.Method != "" && !seen[st.Method] {
			seen[st.Method] = true
			out = append(out, st.Method)
		}
	}
	return out
}
