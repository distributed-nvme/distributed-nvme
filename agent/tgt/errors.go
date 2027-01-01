package tgt

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
)

// The JSON-RPC 2.0 codes dnv_tgt answers besides a negative errno.
const (
	// CodeWrongState is SPDK's answer to a method called in the wrong phase:
	// a start-up-only method once the framework runs, or a runtime method
	// before. It is -EPERM's value, and Errno reads it as EPERM.
	CodeWrongState = -1
	// CodeParseError and CodeInvalidRequest answer a request the server
	// could not read.
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	// CodeMethodNotFound answers a method this dnv_tgt does not register (a
	// module not linked into this build).
	CodeMethodNotFound = -32601
	// CodeInvalidParams answers parameters that do not decode; SPDK and the
	// fork also answer some failures with it and strerror text.
	CodeInvalidParams = -32602
	// CodeInternalError answers a failure without an errno; the fork's
	// bdev_lvol_delete and nvmf_subsystem_remove_host's timeout use it.
	CodeInternalError = -32603
)

// Error is an error answer of dnv_tgt: the JSON-RPC error's code and message,
// and the method it answered. The call reached dnv_tgt and was refused, so,
// unlike ErrNoAnswer, it says what dnv_tgt did: the classes below read it.
type Error struct {
	Method  string
	Code    int
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s (code %d)", e.Method, e.Message, e.Code)
}

// Errno is the errno the answer carries, or 0. SPDK, the fork and the dnv
// modules answer most failures with the negative errno as the code, so a code
// from -4095 to -1 is that errno (CodeWrongState, -1, is EPERM); an answer
// coded CodeInvalidParams or CodeInternalError whose message is the text of
// an errno, as strerror writes it ("Operation not permitted", "Device or
// resource busy", "No such device"), carries that errno. The text is compared
// ignoring case and the space around it.
func (e *Error) Errno() syscall.Errno {
	if e.Code < 0 && e.Code > -4096 {
		return syscall.Errno(-e.Code)
	}
	if e.Code == CodeInvalidParams || e.Code == CodeInternalError {
		return errnoByText[strings.ToLower(strings.TrimSpace(e.Message))]
	}
	return 0
}

// errnoByText maps the text of every errno, lower case, to the lowest errno
// that has it. Go's texts of the Linux errnos are the C library's, but for
// the case of their first letter.
var errnoByText = func() map[string]syscall.Errno {
	m := map[string]syscall.Errno{}
	for i := 1; i < 4096; i++ {
		s := syscall.Errno(i).Error()
		if strings.HasPrefix(s, "errno ") {
			continue
		}
		s = strings.ToLower(s)
		if _, ok := m[s]; !ok {
			m[s] = syscall.Errno(i)
		}
	}
	return m
}()

// ErrNoAnswer is the class of a call dnv_tgt did not answer: the call's
// timeout or the caller's context ran out, or the connection broke or could
// not be made, before the answer came. A call that was sent may have been
// applied, so a caller never reads it as "absent" or "refused": it probes the
// object again. The error the client returns names the method and wraps the
// cause, so errors.Is(err, ErrNoAnswer) and errors.Is(err,
// context.DeadlineExceeded) can both hold.
var ErrNoAnswer = errors.New("dnv_tgt did not answer")

// noAnswerError is a call's ErrNoAnswer with its method and its cause.
type noAnswerError struct {
	method string
	cause  error
}

func (e *noAnswerError) Error() string {
	return fmt.Sprintf("%s: %v (it may have applied): %v", e.method, ErrNoAnswer, e.cause)
}

func (e *noAnswerError) Is(target error) bool { return target == ErrNoAnswer }

func (e *noAnswerError) Unwrap() error { return e.cause }

func noAnswer(method string, cause error) error {
	return &noAnswerError{method: method, cause: cause}
}

// IsNoAnswer says whether err is of the class ErrNoAnswer.
func IsNoAnswer(err error) bool { return errors.Is(err, ErrNoAnswer) }

// asError is the *Error in err's chain, or nil.
func asError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return nil
}

// ErrnoOf is the errno of the *Error in err's chain (Error.Errno), or 0 when
// err holds no answer of dnv_tgt.
func ErrnoOf(err error) syscall.Errno {
	if e := asError(err); e != nil {
		return e.Errno()
	}
	return 0
}

// IsErrno says whether err holds an answer of dnv_tgt that carries one of
// errnos (Error.Errno). An error of the client's own, such as a dial that
// found no socket, never matches.
func IsErrno(err error, errnos ...syscall.Errno) bool {
	n := ErrnoOf(err)
	if n == 0 {
		return false
	}
	for _, want := range errnos {
		if n == want {
			return true
		}
	}
	return false
}

// IsNotFound says whether err is dnv_tgt's answer to a lookup of an object it
// does not have: ENODEV or ENOENT (Error.Errno); CodeInvalidParams with a
// message holding "not found", "does not exist" or "no such" (NVMe-oF's
// "Subsystem with NQN ... not found"); and, for bdev_nvme_get_controllers
// alone, -EINVAL with "does not exist" ("Controller <name> does not exist"),
// which everywhere else is a refusal. Every text is compared ignoring case.
func IsNotFound(err error) bool {
	e := asError(err)
	if e == nil {
		return false
	}
	if n := e.Errno(); n == syscall.ENODEV || n == syscall.ENOENT {
		return true
	}
	msg := strings.ToLower(e.Message)
	if e.Code == CodeInvalidParams && (strings.Contains(msg, "not found") ||
		strings.Contains(msg, "does not exist") || strings.Contains(msg, "no such")) {
		return true
	}
	return e.Method == MethodBdevNvmeGetControllers && e.Code == -int(syscall.EINVAL) &&
		strings.Contains(msg, "does not exist")
}

// IsRemoveHostTimeout says whether err is nvmf_subsystem_remove_host's answer
// when its timeout_ms ran out before every controller of the host was gone:
// CodeInternalError with a message holding "timeout", ignoring case ("Timeout
// reached during host removal"). The host is off the subsystem's list by
// then; the caller polls the controllers. Any other CodeInternalError of
// nvmf_subsystem_remove_host leaves the list unknown: the caller reads it
// again.
func IsRemoveHostTimeout(err error) bool {
	e := asError(err)
	return e != nil && e.Code == CodeInternalError &&
		strings.Contains(strings.ToLower(e.Message), "timeout")
}

// MirrorNothingWritten begins the message of every error answer of
// dnv_mirror_start for a call that wrote nothing (but the RPC's own refusal
// of its params): a forced start so refused may be tried again at its term.
const MirrorNothingWritten = "nothing written: "

// StartRefusal is a dnv_mirror_start error's message with
// MirrorNothingWritten cut, and whether it was there; for an error that is
// no answer of dnv_tgt, its text and false.
func StartRefusal(err error) (text string, unwritten bool) {
	e := asError(err)
	if e == nil {
		return err.Error(), false
	}
	if rest, ok := strings.CutPrefix(e.Message, MirrorNothingWritten); ok {
		return rest, true
	}
	return e.Message, false
}

// IsMethodMissing says whether err is the answer to a method this dnv_tgt
// does not register (CodeMethodNotFound): a module not linked into its build.
func IsMethodMissing(err error) bool {
	e := asError(err)
	return e != nil && e.Code == CodeMethodNotFound
}

// IsWrongState says whether err is the answer to a method called in the wrong
// phase of dnv_tgt's start (CodeWrongState with SPDK's "Method may only be
// called ..." text), as a start-up-only method is once the framework runs.
func IsWrongState(err error) bool {
	e := asError(err)
	return e != nil && e.Code == CodeWrongState &&
		strings.Contains(strings.ToLower(e.Message), "may only be called")
}
