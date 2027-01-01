package tgt

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"
)

// TestErrno: a negative code is its errno, the wrong-state code is EPERM, and
// CodeInvalidParams and CodeInternalError answers whose message is strerror
// text carry that errno, the text compared ignoring case and space.
func TestErrno(t *testing.T) {
	for _, tc := range []struct {
		code int
		msg  string
		want syscall.Errno
	}{
		{-19, "no mirror named m", syscall.ENODEV},
		{-16, "Device or resource busy", syscall.EBUSY},
		{-110, "the deadline came first", syscall.ETIMEDOUT},
		{CodeWrongState, "Method may only be called before framework is initialized.", syscall.EPERM},
		{CodeInternalError, "Operation not permitted", syscall.EPERM},
		{CodeInternalError, "Device or resource busy", syscall.EBUSY},
		{CodeInvalidParams, "No such device", syscall.ENODEV},
		{CodeInvalidParams, "File exists", syscall.EEXIST},
		{CodeInvalidParams, " invalid ARGUMENT\n", syscall.EINVAL},
		{CodeInvalidParams, "Invalid or incomplete multibyte or wide character", syscall.EILSEQ},
		{CodeInvalidParams, "Operation not supported", syscall.EOPNOTSUPP},
		{CodeInternalError, "Stale file handle", syscall.ESTALE},
		{CodeInvalidParams, "Invalid parameters", 0},
		{CodeInternalError, "Internal error", 0},
		{CodeInternalError, "Timeout reached during host removal", 0},
		{CodeMethodNotFound, "No such device", 0},
		{CodeParseError, "Parse error", 0},
		{0, "", 0},
		{5, "Input/output error", 0},
	} {
		e := &Error{Method: "m", Code: tc.code, Message: tc.msg}
		if got := e.Errno(); got != tc.want {
			t.Errorf("code %d %q: errno %d (%v), want %d (%v)", tc.code, tc.msg, got, got, tc.want, tc.want)
		}
		wrapped := fmt.Errorf("step: %w", e)
		if ErrnoOf(wrapped) != tc.want {
			t.Errorf("ErrnoOf(wrapped %d %q) = %v", tc.code, tc.msg, ErrnoOf(wrapped))
		}
		if tc.want != 0 && (!IsErrno(wrapped, syscall.E2BIG, tc.want) || IsErrno(wrapped, syscall.E2BIG)) {
			t.Errorf("IsErrno(%d %q)", tc.code, tc.msg)
		}
	}
	if IsErrno(errors.New("x"), syscall.EIO) || ErrnoOf(nil) != 0 || IsErrno(nil, syscall.EIO) {
		t.Error("an error without an answer carries an errno")
	}
}

// TestStartRefusal: a dnv_mirror_start answer that begins with
// MirrorNothingWritten loses the prefix and says so; one without it keeps its
// message; an error that is no answer is its text, never unwritten.
func TestStartRefusal(t *testing.T) {
	for _, tc := range []struct {
		err       error
		text      string
		unwritten bool
	}{
		{fmt.Errorf("start: %w", &Error{Method: MethodDnvMirrorStart, Code: -2,
			Message: "nothing written: start refused: leg was removed from the array: leg a"}),
			"start refused: leg was removed from the array: leg a", true},
		{&Error{Method: MethodDnvMirrorStart, Code: -5,
			Message: "start failed: the start superblock could not be written to leg x"},
			"start failed: the start superblock could not be written to leg x", false},
		{&Error{Method: MethodDnvMirrorStart, Code: -5, Message: "a note: nothing written: x"},
			"a note: nothing written: x", false},
		{noAnswer(MethodDnvMirrorStart, context.DeadlineExceeded), "", false},
		{errors.New("nothing written: not an answer"), "nothing written: not an answer", false},
	} {
		text, unwritten := StartRefusal(tc.err)
		if tc.text == "" {
			tc.text = tc.err.Error()
		}
		if text != tc.text || unwritten != tc.unwritten {
			t.Errorf("%v: %q %v, want %q %v", tc.err, text, unwritten, tc.text, tc.unwritten)
		}
	}
}

// TestErrorClasses: IsNotFound, IsRemoveHostTimeout, IsMethodMissing and
// IsWrongState on the answers the agents tell apart.
func TestErrorClasses(t *testing.T) {
	type classes struct{ notFound, removeTimeout, missing, wrongState bool }
	for _, tc := range []struct {
		method string
		code   int
		msg    string
		want   classes
	}{
		{MethodBdevGetBdevs, -19, "No such device", classes{notFound: true}},
		{MethodNvmfSubsystemRemoveHost, -2, "No such file or directory", classes{notFound: true}},
		{MethodNvmfDeleteSubsystem, CodeInvalidParams, "Subsystem with NQN 'nqn.x' not found", classes{notFound: true}},
		{MethodBdevLvolGetLvols, CodeInvalidParams, "lvol store DOES NOT EXIST", classes{notFound: true}},
		{"x_m", CodeInvalidParams, "No such thing here", classes{notFound: true}},
		{MethodBdevLvolSnapshot, CodeInvalidParams, "No such device", classes{notFound: true}},
		{MethodBdevNvmeGetControllers, -22, "Controller dnv-1-c9 does not exist", classes{notFound: true}},
		{MethodBdevNvmeAttachController, -22, "Controller dnv-1-c9 does not exist", classes{}},
		{MethodBdevNvmeGetControllers, -22, "Invalid argument", classes{}},
		{MethodNvmfCreateSubsystem, CodeInternalError, "not found", classes{}},
		{MethodBdevLvolDelete, CodeInternalError, "Operation not permitted", classes{}},
		{MethodNvmfSubsystemRemoveHost, CodeInternalError, "Timeout reached during host removal", classes{removeTimeout: true}},
		{MethodNvmfSubsystemRemoveHost, CodeInternalError, "TIMEOUT", classes{removeTimeout: true}},
		{MethodNvmfSubsystemRemoveHost, CodeInternalError, "Internal error", classes{}},
		{MethodNvmfSubsystemRemoveHost, CodeInvalidParams, "Timeout", classes{}},
		{MethodDnvTgtGetInfo, CodeMethodNotFound, "Method not found", classes{missing: true}},
		{MethodSockImplSetOptions, CodeWrongState, "Method may only be called before framework is initialized. Use --wait-for-rpc", classes{wrongState: true}},
		{MethodDnvMirrorStart, -1, "the legs disagree", classes{}},
	} {
		err := fmt.Errorf("converge: %w", &Error{Method: tc.method, Code: tc.code, Message: tc.msg})
		got := classes{IsNotFound(err), IsRemoveHostTimeout(err), IsMethodMissing(err), IsWrongState(err)}
		if got != tc.want {
			t.Errorf("%s %d %q: %+v, want %+v", tc.method, tc.code, tc.msg, got, tc.want)
		}
		if IsNoAnswer(err) {
			t.Errorf("%s %d %q is an answer", tc.method, tc.code, tc.msg)
		}
	}
	plain := errors.New("not found")
	if IsNotFound(plain) || IsRemoveHostTimeout(plain) || IsMethodMissing(plain) || IsWrongState(plain) {
		t.Error("an error that is no answer of dnv_tgt was classified")
	}
}

// TestErrorAnswersReachTheCaller: an error answer comes back as an *Error
// with its method, code and message, and the connection stays in use.
func TestErrorAnswersReachTheCaller(t *testing.T) {
	s := newTestServer(t, func(r srvReq) srvAnswer {
		switch r.Method {
		case MethodBdevLvolDelete:
			return srvAnswer{Code: CodeInternalError, Message: "Operation not permitted"}
		case MethodBdevGetBdevs:
			return srvAnswer{Code: -19, Message: "No such device"}
		case MethodNvmfSubsystemRemoveHost:
			return srvAnswer{Code: CodeInternalError, Message: "Timeout reached during host removal"}
		case MethodDnvTgtGetInfo:
			return srvAnswer{Code: CodeMethodNotFound, Message: "Method not found"}
		case MethodBdevNvmeGetControllers:
			return srvAnswer{Code: -22, Message: "Controller c does not exist"}
		}
		return srvAnswer{Code: -16, Message: "Device or resource busy"}
	})
	c := New(s.path, Options{})
	defer c.Close()
	ctx := context.Background()

	err := c.BdevLvolDelete(ctx, "l")
	var e *Error
	if !errors.As(err, &e) || e.Method != MethodBdevLvolDelete || e.Code != CodeInternalError ||
		e.Message != "Operation not permitted" || !IsErrno(err, syscall.EPERM) {
		t.Errorf("bdev_lvol_delete: %v", err)
	}
	if b, err := c.GetBdev(ctx, "nope"); b != nil || err != nil {
		t.Errorf("GetBdev of a missing bdev: %v, %v", b, err)
	}
	if err := c.NvmfSubsystemRemoveHost(ctx, NvmfSubsystemRemoveHostParams{NQN: "n", Host: "h"}); !IsRemoveHostTimeout(err) {
		t.Errorf("remove host: %v", err)
	}
	if _, err := c.DnvTgtGetInfo(ctx); !IsMethodMissing(err) {
		t.Errorf("dnv_tgt_get_info: %v", err)
	}
	if n, err := c.GetNvmeController(ctx, "c"); n != nil || err != nil {
		t.Errorf("GetNvmeController of a missing controller: %v, %v", n, err)
	}
	if g, err := c.GetGate(ctx, "g"); g != nil || !IsErrno(err, syscall.EBUSY) {
		t.Errorf("GetGate answered EBUSY: %v, %v", g, err)
	}
	if s.connCount() != 1 {
		t.Errorf("%d connections: an error answer must not cost the connection", s.connCount())
	}
}

// TestLookupNeverReadsNoAnswerAsAbsent: a lookup that is not answered returns
// ErrNoAnswer, never "absent".
func TestLookupNeverReadsNoAnswerAsAbsent(t *testing.T) {
	s := newTestServer(t, func(r srvReq) srvAnswer { return srvAnswer{Drop: true} })
	c := New(s.path, Options{})
	defer c.Close()
	m, err := c.GetMirror(context.Background(), "m")
	if m != nil || !IsNoAnswer(err) {
		t.Errorf("GetMirror without an answer: %v, %v", m, err)
	}
}
