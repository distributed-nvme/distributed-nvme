package agent

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// instanceFake is an OsClient whose store files the test sets.
type instanceFake struct {
	files   map[string]string
	saveErr error
	saves   int
	// badFile is a store file that does not load.
	badFile string
}

func (f *instanceFake) client() *common.FakeOsClient {
	return &common.FakeOsClient{
		ReadProtoFn: func(ctx context.Context, path string, msg proto.Message) error {
			if path == f.badFile {
				return errors.New("proto: cannot parse")
			}
			value, ok := f.files[path]
			if !ok {
				return os.ErrNotExist
			}
			msg.(*pb.TgtInstance).Instance = value
			return nil
		},
		WriteProtoFn: func(ctx context.Context, path string, msg proto.Message) error {
			f.saves++
			if f.saveErr != nil {
				return f.saveErr
			}
			f.files[path] = msg.(*pb.TgtInstance).GetInstance()
			return nil
		},
	}
}

// TestReadAndSaveInstance pins SH33's check of the data plane: the first
// start reads no restart and returns the instance to save; a start under the
// saved instance reads none and has nothing to save; one under another reads
// a restart, and so does every start after it until the instance is saved,
// as the end of a start's first complete converge saves it; an empty
// instance reads none, with the error; a file that does not load reads none
// and returns the instance; each role keeps its own file.
func TestReadAndSaveInstance(t *testing.T) {
	ctx := context.Background()
	f := &instanceFake{files: map[string]string{}}
	s := NewStore(f.client(), "/srv/store")
	path := "/srv/store/" + StoreFileTgtDn
	save, restarted, err := s.ReadInstance(ctx, StoreFileTgtDn, "aaaa")
	if err != nil || restarted || save != "aaaa" || f.saves != 0 {
		t.Fatalf("first start: save %q, restarted %v, err %v, saves %d; "+
			"want the instance to save, no restart, no save yet", save,
			restarted, err, f.saves)
	}
	if err := s.SaveInstance(ctx, StoreFileTgtDn, save); err != nil ||
		f.files[path] != "aaaa" {
		t.Fatalf("the save: err %v, file %q", err, f.files[path])
	}
	if save, restarted, err := s.ReadInstance(ctx, StoreFileTgtDn,
		"aaaa"); err != nil || restarted || save != "" {
		t.Fatalf("same instance: save %q, restarted %v, err %v; want "+
			"nothing", save, restarted, err)
	}
	if err := s.SaveInstance(ctx, StoreFileTgtDn, ""); err != nil ||
		f.saves != 1 {
		t.Fatalf("an empty instance saved: err %v, saves %d", err, f.saves)
	}
	for range 2 {
		// The start that dies before its converge ends saves nothing, so
		// the next start reads the restart too.
		if save, restarted, err := s.ReadInstance(ctx, StoreFileTgtDn,
			"bbbb"); err != nil || !restarted || save != "bbbb" {
			t.Fatalf("new instance: save %q, restarted %v, err %v; want a "+
				"restart", save, restarted, err)
		}
	}
	if err := s.SaveInstance(ctx, StoreFileTgtDn, "bbbb"); err != nil {
		t.Fatalf("the save after the restart: %v", err)
	}
	if _, restarted, _ := s.ReadInstance(ctx, StoreFileTgtDn,
		"bbbb"); restarted {
		t.Fatalf("a start after the saved restart read a restart")
	}
	if save, restarted, _ := s.ReadInstance(ctx, StoreFileTgtCn,
		"bbbb"); restarted || save != "bbbb" {
		t.Fatalf("the cn role's first start: save %q, restarted %v; want "+
			"its own file and no restart", save, restarted)
	}
	if save, restarted, err := s.ReadInstance(ctx, StoreFileTgtDn,
		""); err == nil || restarted || save != "" {
		t.Fatalf("an empty instance: save %q, restarted %v, err %v", save,
			restarted, err)
	}
	f.badFile = path
	if save, restarted, err := s.ReadInstance(ctx, StoreFileTgtDn,
		"cccc"); err != nil || restarted || save != "cccc" {
		t.Fatalf("a file that does not load: save %q, restarted %v, err "+
			"%v; want the instance and no restart", save, restarted, err)
	}
}

// TestStartupStampsTheRestart pins the stamp of SH33: every reply carries
// the agent's start and whether its data plane restarted, from the start or
// from a restart the agent saw while it runs.
func TestStartupStampsTheRestart(t *testing.T) {
	at := time.Unix(1_000_000, 0)
	var s Startup
	s.Begin(at, true)
	stamp := s.Stamped(&pb.ObsStamp{})
	if !stamp.GetDataPlaneRestarted() ||
		!stamp.GetAgentStartTime().AsTime().Equal(at) {
		t.Fatalf("stamp %v, want the start and the restart", stamp)
	}
	s.Begin(at, false)
	if s.Stamped(&pb.ObsStamp{}).GetDataPlaneRestarted() {
		t.Fatalf("a start with no restart stamped one")
	}
	s.MarkRestarted()
	if !s.Stamped(&pb.ObsStamp{}).GetDataPlaneRestarted() {
		t.Fatalf("a restart seen while running was not stamped")
	}
	var never Startup
	if stamp := never.Stamped(&pb.ObsStamp{}); stamp.
		GetDataPlaneRestarted() || stamp.GetAgentStartTime() != nil {
		t.Fatalf("a server that never began stamped %v", stamp)
	}
}
