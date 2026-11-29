package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/distributed-nvme/distributed-nvme/common"
)

// ---------------------------------------------------------------------------
// The store's two states: the latest save failed, and the disk refused a
// write (dnagent.md SH4, SH30, DN18)
// ---------------------------------------------------------------------------

// scriptedWrites is a store whose writes answer the errors of next in turn,
// nil for a write that holds, and record the paths written.
type scriptedWrites struct {
	next  []error
	paths []string
	msgs  []proto.Message
	// removed lists the paths each rm named, one rm a line.
	removed []string
}

func (w *scriptedWrites) store() *Store {
	oc := &common.FakeOsClient{
		WriteProtoFn: func(
			ctx context.Context, path string, msg proto.Message,
		) error {
			w.paths = append(w.paths, path)
			w.msgs = append(w.msgs, msg)
			if len(w.next) == 0 {
				return nil
			}
			err := w.next[0]
			w.next = w.next[1:]
			return err
		},
		RunCommandFn: func(
			ctx context.Context, name string, args []string, stdin string,
		) (string, string, int, error) {
			if name == "rm" {
				w.removed = append(w.removed, strings.Join(args, " "))
			}
			return "", "", 0, nil
		},
	}
	return NewStore(oc, "/srv/store")
}

// assertStates checks both states of s: SaveFailing, and Refusal with its
// text when wantText is not empty.
func assertStates(
	t *testing.T,
	label string,
	s *Store,
	wantFailing bool,
	wantText string,
) {
	t.Helper()
	if got := s.SaveFailing(); got != wantFailing {
		t.Errorf("%s: SaveFailing %v, want %v", label, got, wantFailing)
	}
	text, refused := s.Refusal()
	if refused != (wantText != "") || text != wantText {
		t.Errorf("%s: Refusal (%q, %v), want (%q, %v)", label, text,
			refused, wantText, wantText != "")
	}
}

// TestStoreRefusalFollowsTheDiskErrors: a save that fails with an error of
// the write itself sets both states and keeps the error's text; a later
// one refreshes the text; a save cut off by its ctx sets the first state
// only and leaves the second as it is; a save that holds clears both.
func TestStoreRefusalFollowsTheDiskErrors(t *testing.T) {
	noSpace := fmt.Errorf("write /srv/store/dn-1: %w", syscall.ENOSPC)
	readOnly := fmt.Errorf("write /srv/store/dn-1: %w", syscall.EROFS)
	cutOff := fmt.Errorf("save: %w", context.DeadlineExceeded)
	w := &scriptedWrites{next: []error{
		cutOff, nil, noSpace, cutOff, context.Canceled, readOnly, nil,
	}}
	s := w.store()
	ctx := context.Background()
	msg := wrapperspb.String("request")

	assertStates(t, "a new store", s, false, "")
	steps := []struct {
		label       string
		wantFailing bool
		wantText    string
	}{
		{"a cut-off save on a healthy store", true, ""},
		{"a save that holds", false, ""},
		{"a save the disk refused", true, noSpace.Error()},
		{"a cut-off save after the refusal", true, noSpace.Error()},
		{"a cancelled save after the refusal", true, noSpace.Error()},
		{"a second refusal", true, readOnly.Error()},
		{"a save that holds after the refusals", false, ""},
	}
	for _, step := range steps {
		_ = s.Save(ctx, "/srv/store/dn-1", msg)
		assertStates(t, step.label, s, step.wantFailing, step.wantText)
	}
}

// TestStoreProbeWritesOnlyWhileRefused: the probe writes nothing on a store
// whose disk took its latest write, cut-off saves included; while the disk
// refuses writes it writes one probe file per call at the path given, of
// random bytes at least as many as the refused save wrote; a refused probe
// keeps the refusal with the probe's error; a probe that holds clears the
// refusal alone, leaving the latest save failed until a save holds (SH30),
// after which the probe writes nothing again.
func TestStoreProbeWritesOnlyWhileRefused(t *testing.T) {
	noSpace := fmt.Errorf("write a: %w", syscall.ENOSPC)
	ioErr := fmt.Errorf("write b: %w", syscall.EIO)
	w := &scriptedWrites{}
	s := w.store()
	ctx := context.Background()
	const probe = "/srv/store/probe-dn-1"

	if err := s.Probe(ctx, probe); err != nil {
		t.Fatalf("a probe on a new store: %v", err)
	}
	w.next = []error{context.DeadlineExceeded}
	_ = s.Save(ctx, "/srv/store/dn-1", wrapperspb.String("request"))
	if err := s.Probe(ctx, probe); err != nil {
		t.Fatalf("a probe after a cut-off save: %v", err)
	}
	if len(w.paths) != 1 {
		t.Fatalf("%d writes, want only the cut-off save's: %q",
			len(w.paths), w.paths)
	}

	// A large chunk refused: the probes write at least as much.
	chunk := wrapperspb.Bytes(make([]byte, 10000))
	w.next = []error{noSpace, ioErr, context.Canceled, nil}
	_ = s.Save(ctx, "/srv/store/migr-bm-1", chunk)
	if err := s.Probe(ctx, probe); !errors.Is(err, syscall.EIO) {
		t.Fatalf("a refused probe returned %v, want its write's error", err)
	}
	assertStates(t, "a refused probe", s, true, ioErr.Error())
	_ = s.Probe(ctx, probe)
	assertStates(t, "a cut-off probe", s, true, ioErr.Error())
	if len(w.removed) != 0 {
		t.Fatalf("refused probes removed %q, want nothing", w.removed)
	}
	if err := s.Probe(ctx, probe); err != nil {
		t.Fatalf("a probe that holds returned %v", err)
	}
	assertStates(t, "a probe that holds", s, true, "")
	if len(w.removed) != 1 || w.removed[0] != "-f "+probe {
		t.Fatalf("the probe that held removed %q, want its file alone",
			w.removed)
	}
	if err := s.Probe(ctx, probe); err != nil {
		t.Fatalf("a probe on a healed store: %v", err)
	}
	_ = s.Save(ctx, "/srv/store/dn-1", wrapperspb.String("request"))
	assertStates(t, "a save after the probe", s, false, "")

	if len(w.paths) != 6 {
		t.Fatalf("%d writes, want 6, three of them probes: %q",
			len(w.paths), w.paths)
	}
	for i := 2; i < 5; i++ {
		if w.paths[i] != probe {
			t.Errorf("write %d went to %s, want the probe file %s", i,
				w.paths[i], probe)
			continue
		}
		if size := proto.Size(w.msgs[i]); size < proto.Size(chunk) {
			t.Errorf("probe %d wrote %d bytes, want at least the refused "+
				"chunk's %d", i, size, proto.Size(chunk))
		}
		value := w.msgs[i].(*wrapperspb.BytesValue).GetValue()
		if bytes.Count(value, []byte{0}) > len(value)/16 {
			t.Errorf("probe %d wrote %d zero bytes of %d, want random "+
				"bytes", i, bytes.Count(value, []byte{0}), len(value))
		}
	}
}

// TestStoreProbeKeepsANewerRefusal: a save the disk refuses while a probe is
// writing keeps the refusal, though the probe's own write holds: the probe
// proved room for the earlier save, not for this one.
func TestStoreProbeKeepsANewerRefusal(t *testing.T) {
	noSpace := fmt.Errorf("write a: %w", syscall.ENOSPC)
	newer := fmt.Errorf("write c: %w", syscall.ENOSPC)
	var s *Store
	ctx := context.Background()
	oc := &common.FakeOsClient{
		WriteProtoFn: func(
			ctx context.Context, path string, msg proto.Message,
		) error {
			switch path {
			case "/srv/store/side-1":
				return noSpace
			case "/srv/store/side-2":
				return newer
			case "/srv/store/probe-dn-1":
				_ = s.Save(ctx, "/srv/store/side-2",
					wrapperspb.String("request"))
			}
			return nil
		},
	}
	s = NewStore(oc, "/srv/store")
	_ = s.Save(ctx, "/srv/store/side-1", wrapperspb.String("request"))
	if err := s.Probe(ctx, "/srv/store/probe-dn-1"); err != nil {
		t.Fatalf("the probe returned %v", err)
	}
	assertStates(t, "a probe beside a newer refusal", s, true, newer.Error())
}

// TestStoreTestRecordsARefusal is the store test's write (Store.Test;
// dnagent.md DN18, The store test): a write the disk refuses sets the
// refusal, as a refused save does, but never the failed-save state; a
// cut-off write sets nothing; a write that holds removes its file; while a
// refusal holds the test writes nothing.
func TestStoreTestRecordsARefusal(t *testing.T) {
	ctx := context.Background()
	const path = "/srv/store/probe-dn-1"
	var writeErr error
	var writes, removes int
	oc := &common.FakeOsClient{
		WriteProtoFn: func(
			ctx context.Context, p string, msg proto.Message,
		) error {
			writes++
			return writeErr
		},
		RunCommandFn: func(
			ctx context.Context, name string, args []string, stdin string,
		) (string, string, int, error) {
			if name == "rm" {
				removes++
			}
			return "", "", 0, nil
		},
	}
	s := NewStore(oc, "/srv/store")

	if err := s.Test(ctx, path, 4096); err != nil {
		t.Fatalf("a test that holds: %v", err)
	}
	if writes != 1 || removes != 1 {
		t.Fatalf("a test that holds made %d writes and %d removals, want 1 "+
			"and 1", writes, removes)
	}
	assertStates(t, "a test that held", s, false, "")

	writeErr = fmt.Errorf("write probe: %w", context.DeadlineExceeded)
	_ = s.Test(ctx, path, 4096)
	assertStates(t, "a cut-off test", s, false, "")

	noSpace := fmt.Errorf("write probe: %w", syscall.ENOSPC)
	writeErr = noSpace
	if err := s.Test(ctx, path, 4096); err == nil {
		t.Fatal("a refused test returned no error")
	}
	if s.SaveFailing() {
		t.Error("a refused test set the failed-save state")
	}
	if text, refused := s.Refusal(); !refused || text != noSpace.Error() {
		t.Fatalf("the refusal after a refused test is %q/%v, want %q", text,
			refused, noSpace.Error())
	}
	before := writes
	_ = s.Test(ctx, path, 4096)
	if writes != before {
		t.Errorf("the test wrote while a refusal held")
	}
}

// ---------------------------------------------------------------------------
// The start's reads (LoadAtStart; dnagent.md SH6)
// ---------------------------------------------------------------------------

// startReads is a store whose reads answer the errors of next in turn, then
// decode raw, and whose sleep records each wait. One store serves every load
// of a test, as one serves a whole start.
type startReads struct {
	next   []error
	raw    []byte
	reads  int
	sleeps []time.Duration
	st     *Store
}

func (r *startReads) load(ctx context.Context) error {
	if r.st == nil {
		r.st = NewStore(&common.FakeOsClient{
			ReadProtoFn: func(
				ctx context.Context, path string, msg proto.Message,
			) error {
				r.reads++
				if len(r.next) > 0 {
					err := r.next[0]
					r.next = r.next[1:]
					return err
				}
				return common.UnmarshalProto(r.raw, msg)
			},
		}, "/store")
	}
	sleep := func(ctx context.Context, d time.Duration) error {
		r.sleeps = append(r.sleeps, d)
		return ctx.Err()
	}
	return r.st.LoadAtStart(ctx, "/store/side-x",
		&wrapperspb.StringValue{}, sleep)
}

func TestLoadAtStartReadsAgainAfterAFailedRead(t *testing.T) {
	good, err := proto.Marshal(&wrapperspb.StringValue{Value: "kept"})
	if err != nil {
		t.Fatal(err)
	}
	eio := errors.New("read /store/side-x: input/output error")
	cases := []struct {
		name    string
		next    []error
		raw     []byte
		reads   int
		fails   bool
		decodes bool
	}{
		{name: "the second read answers", next: []error{eio}, raw: good,
			reads: 2},
		{name: "the third read answers", next: []error{eio, eio}, raw: good,
			reads: 3},
		{name: "three failed reads give up",
			next: []error{eio, eio, eio, eio}, raw: good,
			reads: StartReadTries, fails: true},
		{name: "a file that does not decode is not read again",
			raw: []byte{0xff}, reads: 1, fails: true, decodes: true},
		{name: "a decode failure after a failed read ends the reads",
			next: []error{eio}, raw: []byte{0xff}, reads: 2, fails: true,
			decodes: true},
		{name: "a file that is gone is not read again",
			next: []error{&fs.PathError{Op: "open", Path: "/store/side-x",
				Err: fs.ErrNotExist}}, raw: good, reads: 1, fails: true},
		{name: "a folder under a store file's name is not read again",
			next: []error{&fs.PathError{Op: "read", Path: "/store/side-x",
				Err: syscall.EISDIR}}, raw: good, reads: 1, fails: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &startReads{next: tc.next, raw: tc.raw}
			err := r.load(context.Background())
			if (err != nil) != tc.fails {
				t.Fatalf("LoadAtStart = %v, want failure %v", err, tc.fails)
			}
			if r.reads != tc.reads {
				t.Errorf("%d reads, want %d", r.reads, tc.reads)
			}
			if want := tc.reads - 1; len(r.sleeps) != want {
				t.Errorf("%d waits, want %d", len(r.sleeps), want)
			}
			for _, d := range r.sleeps {
				if d != StartReadWait {
					t.Errorf("a wait of %v, want %v", d, StartReadWait)
				}
			}
			if tc.fails && errors.Is(err, common.ErrProtoDecode) !=
				tc.decodes {
				t.Errorf("LoadAtStart = %v, want a decode failure %v",
					err, tc.decodes)
			}
		})
	}
}

// TestLoadAtStartReadsOnceAfterAFileUsedAllItsReads: once one file of the
// start has used all its reads, a later one is read once, so a store disk
// that fails every read costs the start the waits of one file alone.
func TestLoadAtStartReadsOnceAfterAFileUsedAllItsReads(t *testing.T) {
	good, err := proto.Marshal(&wrapperspb.StringValue{Value: "kept"})
	if err != nil {
		t.Fatal(err)
	}
	eio := errors.New("read /store/side-x: input/output error")
	r := &startReads{next: []error{eio, eio, eio, eio}, raw: good}
	if err := r.load(context.Background()); err == nil {
		t.Fatal("the first file loaded after three failed reads")
	}
	if r.reads != StartReadTries || len(r.sleeps) != StartReadTries-1 {
		t.Fatalf("the first file: %d reads and %d waits, want %d and %d",
			r.reads, len(r.sleeps), StartReadTries, StartReadTries-1)
	}
	r.reads, r.sleeps = 0, nil
	if err := r.load(context.Background()); err == nil {
		t.Fatal("the second file loaded though its one read failed")
	}
	if r.reads != 1 || len(r.sleeps) != 0 {
		t.Errorf("the second file: %d reads and %d waits, want 1 and 0",
			r.reads, len(r.sleeps))
	}
	r.reads = 0
	if err := r.load(context.Background()); err != nil {
		t.Errorf("the third file, whose read answers: %v", err)
	}
}

// TestLoadAtStartStopsAtTheAgentsEnd: a read cut off by the end of the
// agent, a cancelled context, is not read again.
func TestLoadAtStartStopsAtTheAgentsEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := &startReads{next: []error{context.Canceled}}
	if err := r.load(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("LoadAtStart = %v, want the cancel", err)
	}
	if r.reads != 1 || len(r.sleeps) != 0 {
		t.Errorf("%d reads and %d waits, want 1 and 0", r.reads,
			len(r.sleeps))
	}
}

// TestStartReadValues pins the start's reads: three, one second apart
// (dnagent.md SH6).
func TestStartReadValues(t *testing.T) {
	if StartReadTries != 3 || StartReadWait != time.Second {
		t.Errorf("StartReadTries %d, StartReadWait %v, want 3 and 1s",
			StartReadTries, StartReadWait)
	}
}
