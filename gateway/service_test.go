package gateway

import (
	"context"
	"slices"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// TestServerOverridesEveryRpc pins Server's claim that it overrides each of
// the 71 methods of service Gateway, so the embedded
// pb.UnimplementedGatewayServer never answers a request: a handler that is
// missing compiles and answers UNIMPLEMENTED. Each method's generated handler
// is called with an empty request under a context cancelled before the call,
// so no handler gets past its pure checks or its first read of etcd, and
// none may answer UNIMPLEMENTED; the store's revision shows that nothing was
// written. AppendMigrationBitmap, GetLegBitmap and the retired-leg calls
// (ListRetiredLegs, DeleteRetiredLeg, UpdateRetiredLegKeep) are no methods of
// the service, so gRPC answers a caller of any of them UNIMPLEMENTED.
func TestServerOverridesEveryRpc(t *testing.T) {
	srv := newTestServer(t)
	_, storeBefore, err := srv.cli.Range(context.Background(),
		common.DnvPrefix)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	methods := pb.Gateway_ServiceDesc.Methods
	if len(methods) != 71 {
		t.Fatalf("service Gateway has %d methods, want 71", len(methods))
	}
	for _, method := range methods {
		switch method.MethodName {
		case "AppendMigrationBitmap", "GetLegBitmap", "ListRetiredLegs",
			"DeleteRetiredLeg", "UpdateRetiredLegKeep":
			t.Errorf("service Gateway still has the removed %s",
				method.MethodName)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	empty := func(any) error { return nil }
	for _, method := range methods {
		_, err := method.Handler(srv, ctx, empty, nil)
		if status.Code(err) == codes.Unimplemented {
			t.Errorf("%s answers UNIMPLEMENTED: %v", method.MethodName, err)
		}
	}
	_, storeAfter, err := srv.cli.Range(context.Background(),
		common.DnvPrefix)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if storeAfter != storeBefore {
		t.Errorf("the calls wrote: store revision %d, want %d", storeAfter,
			storeBefore)
	}
}

// TestOnlyTheCreatesCarryALeaseConf pins that a pool's lease and timers are
// fixed at its creation: of the
// requests of service Gateway, only CreateCluster's and CreateStoragePool's
// reach a LeaseConf through any field, so no RPC changes the timers of a
// pool that exists. It walks the request messages' descriptors, so a field
// added to any request is held to the rule too.
func TestOnlyTheCreatesCarryALeaseConf(t *testing.T) {
	lease := (&pb.LeaseConf{}).ProtoReflect().Descriptor().FullName()
	var reaches func(msg protoreflect.MessageDescriptor,
		seen map[protoreflect.FullName]bool) bool
	reaches = func(msg protoreflect.MessageDescriptor,
		seen map[protoreflect.FullName]bool) bool {
		if msg.FullName() == lease {
			return true
		}
		if seen[msg.FullName()] {
			return false
		}
		seen[msg.FullName()] = true
		fields := msg.Fields()
		for idx := 0; idx < fields.Len(); idx++ {
			field := fields.Get(idx)
			if field.Message() != nil &&
				reaches(field.Message(), seen) {
				return true
			}
		}
		return false
	}
	service := pb.File_pb_schema_proto.Services().ByName("Gateway")
	if service == nil {
		t.Fatalf("the schema has no service Gateway")
	}
	var got []string
	methods := service.Methods()
	for idx := 0; idx < methods.Len(); idx++ {
		method := methods.Get(idx)
		if reaches(method.Input(),
			map[protoreflect.FullName]bool{}) {
			got = append(got, string(method.Name()))
		}
	}
	slices.Sort(got)
	if want := []string{"CreateCluster", "CreateStoragePool"}; !slices.Equal(
		got, want) {
		t.Errorf("the requests that carry a LeaseConf: got %v, want %v",
			got, want)
	}
}
