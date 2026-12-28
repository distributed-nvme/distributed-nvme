package common

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// The tests of the logging helpers and of the proto file IO use messages of
// no dnv schema: TestMsg, a message of every shape they render or store,
// built at run time. Its fields:
//
//	uint64 cluster_id = 1; bytes bitmap = 2; TestMsg child = 3;
//	TestLevel level = 4; repeated uint64 id_list = 5;
//	repeated TestMsg child_list = 6; map<uint64, TestMsg> id_to_child = 7;
//	string text = 8; uint32 bm_idx = 9;
//
// with TestLevel the enum TEST_LEVEL_UNSET, TEST_LEVEL_READONLY,
// TEST_LEVEL_ERROR.
var testMsgDesc = func() protoreflect.MessageDescriptor {
	field := func(name string, num int32,
		typ descriptorpb.FieldDescriptorProto_Type,
		label descriptorpb.FieldDescriptorProto_Label,
		typeName string) *descriptorpb.FieldDescriptorProto {
		f := &descriptorpb.FieldDescriptorProto{
			Name:     proto.String(name),
			JsonName: proto.String(name),
			Number:   proto.Int32(num),
			Type:     typ.Enum(),
			Label:    label.Enum(),
		}
		if typeName != "" {
			f.TypeName = proto.String(typeName)
		}
		return f
	}
	const (
		opt = descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
		rep = descriptorpb.FieldDescriptorProto_LABEL_REPEATED
	)
	file := &descriptorpb.FileDescriptorProto{
		Name:   proto.String("common_test_msg.proto"),
		Syntax: proto.String("proto3"),
		EnumType: []*descriptorpb.EnumDescriptorProto{{
			Name: proto.String("TestLevel"),
			Value: []*descriptorpb.EnumValueDescriptorProto{
				{Name: proto.String("TEST_LEVEL_UNSET"), Number: proto.Int32(0)},
				{Name: proto.String("TEST_LEVEL_READONLY"), Number: proto.Int32(1)},
				{Name: proto.String("TEST_LEVEL_ERROR"), Number: proto.Int32(2)},
			},
		}},
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("TestMsg"),
			Field: []*descriptorpb.FieldDescriptorProto{
				field("cluster_id", 1,
					descriptorpb.FieldDescriptorProto_TYPE_UINT64, opt, ""),
				field("bitmap", 2,
					descriptorpb.FieldDescriptorProto_TYPE_BYTES, opt, ""),
				field("child", 3,
					descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, opt,
					".TestMsg"),
				field("level", 4,
					descriptorpb.FieldDescriptorProto_TYPE_ENUM, opt,
					".TestLevel"),
				field("id_list", 5,
					descriptorpb.FieldDescriptorProto_TYPE_UINT64, rep, ""),
				field("child_list", 6,
					descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, rep,
					".TestMsg"),
				field("id_to_child", 7,
					descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, rep,
					".TestMsg.IdToChildEntry"),
				field("text", 8,
					descriptorpb.FieldDescriptorProto_TYPE_STRING, opt, ""),
				field("bm_idx", 9,
					descriptorpb.FieldDescriptorProto_TYPE_UINT32, opt, ""),
			},
			NestedType: []*descriptorpb.DescriptorProto{{
				Name: proto.String("IdToChildEntry"),
				Field: []*descriptorpb.FieldDescriptorProto{
					field("key", 1,
						descriptorpb.FieldDescriptorProto_TYPE_UINT64, opt, ""),
					field("value", 2,
						descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, opt,
						".TestMsg"),
				},
				Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)},
			}},
		}},
	}
	fd, err := protodesc.NewFile(file, new(protoregistry.Files))
	if err != nil {
		panic(err)
	}
	return fd.Messages().ByName("TestMsg")
}()

// newTestMsg is an empty TestMsg.
func newTestMsg() *dynamicpb.Message {
	return dynamicpb.NewMessage(testMsgDesc)
}

// testMsg is the TestMsg the text format text describes.
func testMsg(t testing.TB, text string) *dynamicpb.Message {
	t.Helper()
	m := newTestMsg()
	if err := prototext.Unmarshal([]byte(text), m); err != nil {
		t.Fatalf("test message %q: %v", text, err)
	}
	return m
}

// testMsgField is field name of m, as protoreflect holds it.
func testMsgField(m *dynamicpb.Message, name string) protoreflect.Value {
	return m.Get(testMsgDesc.Fields().ByName(protoreflect.Name(name)))
}

// The test's own unary method, beside the stub agent's: it takes a
// BytesValue and answers an Empty, so the bytes rules of the interceptors
// and the message limit are tested on a message of no dnv schema.
const (
	pushBytesService = "CommonTest"
	pushBytesMethod  = "/" + pushBytesService + "/PushBytes"
)

// pushBytesDesc is the service of pushBytesMethod, registered by hand on
// the stub server: its handler takes whatever arrives.
var pushBytesDesc = grpc.ServiceDesc{
	ServiceName: pushBytesService,
	HandlerType: (*any)(nil),
	Methods: []grpc.MethodDesc{{
		MethodName: "PushBytes",
		Handler: func(srv any, ctx context.Context, dec func(any) error,
			interceptor grpc.UnaryServerInterceptor) (any, error) {
			in := &wrapperspb.BytesValue{}
			if err := dec(in); err != nil {
				return nil, err
			}
			handler := func(context.Context, any) (any, error) {
				return &emptypb.Empty{}, nil
			}
			if interceptor == nil {
				return handler(ctx, in)
			}
			return interceptor(ctx, in, &grpc.UnaryServerInfo{
				Server: srv, FullMethod: pushBytesMethod}, handler)
		},
	}},
}

// pushBytes calls pushBytesMethod over conn.
func pushBytes(ctx context.Context, conn grpc.ClientConnInterface,
	in *wrapperspb.BytesValue) (*emptypb.Empty, error) {
	out := &emptypb.Empty{}
	if err := conn.Invoke(ctx, pushBytesMethod, in, out); err != nil {
		return nil, err
	}
	return out, nil
}
