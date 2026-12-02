// Command cnagentctl is the gRPC driver of the cn-agent integration test
// (cnagent_integtest.md, The driver: `cnagentctl`). The agent serves
// plaintext gRPC without
// server reflection, so grpcurl cannot drive it; this binary speaks the
// generated ControllerNodeAgent client instead and prints every reply as
// protojson (proto field names) on stdout for the test script to parse with
// jq.
//
// It exits non-zero on a gRPC error or when agent_reply.code differs from
// --expect-code (default 0), so the caller's `set -e` catches both.
//
// The agent answers a check round and an info read from its latest
// observation of the object (dnagent.md SH28), and only a round starts a read
// of the node (dnagent.md SH29). The info reads here stay plain memory reads;
// check-cn and check-cntlr --fresh, and wait-hydrated, send rounds until one
// carries an observation read after the command began (fresh.go).
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Flag value types. Every id flag accepts decimal or 0x hex
// (cnagent_integtest.md, The driver: `cnagentctl`).
// ---------------------------------------------------------------------------

type hexUint uint64

func (h *hexUint) String() string { return fmt.Sprintf("%#x", uint64(*h)) }

func (h *hexUint) Set(s string) error {
	value, err := strconv.ParseUint(strings.TrimSpace(s), 0, 64)
	if err != nil {
		return err
	}
	*h = hexUint(value)
	return nil
}

// overrideList is a forced start's comma list of refusals to pass, each by
// dnvctl's word (older-leg, bad-blocks, partial, copy-target), as
// InspectGrp's override_list (cnagent.md CN31); an unknown word is a parse
// error.
type overrideList []pb.ForcedStartOverride

func (o *overrideList) String() string { return fmt.Sprint([]pb.ForcedStartOverride(*o)) }

func (o *overrideList) Set(s string) error {
	words := map[string]pb.ForcedStartOverride{
		"older-leg":   pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
		"bad-blocks":  pb.ForcedStartOverride_FORCED_START_OVERRIDE_BAD_BLOCKS,
		"partial":     pb.ForcedStartOverride_FORCED_START_OVERRIDE_PARTIAL,
		"copy-target": pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET,
	}
	*o = nil
	for _, item := range strings.Split(s, ",") {
		override, ok := words[strings.TrimSpace(item)]
		if !ok {
			return fmt.Errorf("%q is no override word", item)
		}
		*o = append(*o, override)
	}
	return nil
}

// cntlrPtrList collects repeated --cntlr sp:cntlr flags into the declarative
// full list SyncupCn expects.
type cntlrPtrList []*pb.CntlrPointer

func (l *cntlrPtrList) String() string { return fmt.Sprintf("%d cntlrs", len(*l)) }

func (l *cntlrPtrList) Set(s string) error {
	ptr, err := parseCntlrPointer(s)
	if err != nil {
		return err
	}
	*l = append(*l, ptr)
	return nil
}

func parseCntlrPointer(s string) (*pb.CntlrPointer, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return nil, fmt.Errorf("want sp:cntlr, got %q", s)
	}
	ids := make([]uint64, 2)
	for i, part := range parts {
		value, err := strconv.ParseUint(strings.TrimSpace(part), 0, 64)
		if err != nil {
			return nil, fmt.Errorf("%q in %q: %w", part, s, err)
		}
		ids[i] = value
	}
	return &pb.CntlrPointer{SpId: ids[0], CntlrId: ids[1]}, nil
}

// ---------------------------------------------------------------------------
// Globals, dialing and output
// ---------------------------------------------------------------------------

type globals struct {
	addr       string
	cluster    hexUint
	cn         hexUint
	traceId    string
	timeout    float64
	expectCode uint
}

// bind registers the driver's global flags (cnagent_integtest.md,
// The driver: `cnagentctl`) on a subcommand's flag set, so they may
// be given in any order after the subcommand name. wait-hydrated binds with
// withTimeout = false and spends --timeout on its own polling budget.
func (g *globals) bind(fs *flag.FlagSet, withTimeout bool) {
	fs.StringVar(&g.addr, "addr", "", "agent gRPC endpoint ip:port (required)")
	g.cluster = 1
	fs.Var(&g.cluster, "cluster", "cluster id")
	fs.Var(&g.cn, "cn", "controller node id")
	fs.StringVar(&g.traceId, "trace-id", "",
		"value of the trace_id gRPC metadata key and of a check-* request")
	g.timeout = 10
	if withTimeout {
		fs.Float64Var(&g.timeout, "timeout", 10,
			"timeout in seconds of the call, or of a --fresh command's "+
				"whole stream")
	}
	fs.UintVar(&g.expectCode, "expect-code", 0,
		"the AgentReply.code the call must return")
}

// dial opens one connection to a cn agent, with no interceptors but with the
// message limit (grpc.md, Drivers and fakes), so the driver takes any reply
// the agent sends.
func (g *globals) dial() (*grpc.ClientConn, pb.ControllerNodeAgentClient, error) {
	if g.addr == "" {
		return nil, nil, fmt.Errorf("--addr is required")
	}
	conn, err := grpc.NewClient(g.addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		common.GrpcClientMsgOption())
	if err != nil {
		return nil, nil, err
	}
	return conn, pb.NewControllerNodeAgentClient(conn), nil
}

// rpcCtx carries the trace id as gRPC metadata so the driver's call, both
// agents' handlers and every os command they run share one id in the logs.
// Its deadline is --timeout.
func (g *globals) rpcCtx() (context.Context, context.CancelFunc) {
	return g.ctxFor(g.timeout)
}

// ctxFor is rpcCtx with a deadline of seconds: a poller's stream lives for
// its whole polling budget.
func (g *globals) ctxFor(seconds float64) (context.Context, context.CancelFunc) {
	ctx := context.Background()
	if g.traceId != "" {
		ctx = metadata.AppendToOutgoingContext(
			ctx, common.TraceIdMetadataKey, g.traceId)
	}
	return context.WithTimeout(
		ctx, time.Duration(seconds*float64(time.Second)))
}

// emit prints a reply as one line of JSON. protojson deliberately varies its
// whitespace, so the result is re-marshaled through encoding/json (sorted
// keys, stable spacing) to stay diffable — case D compares snapshots.
func emit(msg proto.Message) {
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(msg)
	if err != nil {
		die("marshaling the reply failed: %v", err)
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		die("re-parsing the reply failed: %v", err)
	}
	out, err := json.Marshal(value)
	if err != nil {
		die("re-marshaling the reply failed: %v", err)
	}
	fmt.Println(string(out))
}

// emitBitmap prints a bitmap reply: the raw bytes as lowercase hex on the
// first line, the bit count on the second. The bitmap RPCs carry no
// AgentReply, and their protojson would render the bytes as base64 — the
// script asserts the hex string itself (cnagent_integtest.md, Cases, thinbm
// and clone_xfer).
func emitBitmap(bitmap []byte) {
	fmt.Println(hex.EncodeToString(bitmap))
	fmt.Printf("bits=%d\n", len(bitmap)*8)
}

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "cnagentctl: "+format+"\n", args...)
	os.Exit(1)
}

// checkReply enforces the expected AgentReply.code; the reply itself has
// already been printed, so a failure leaves the details on stdout.
func (g *globals) checkReply(reply *pb.AgentReply) {
	if uint(reply.GetCode()) != g.expectCode {
		die("agent_reply.code = %d (%s), want %d",
			reply.GetCode(), reply.GetDetails(), g.expectCode)
	}
}

// ---------------------------------------------------------------------------
// Subcommands
// ---------------------------------------------------------------------------

type command struct {
	name string
	run  func(args []string)
}

var commands = []command{
	{"get-cn-size", cmdGetCnSize},
	{"syncup-cn", cmdSyncupCn},
	{"syncup-cntlr", cmdSyncupCntlr},
	{"push-clone-bm", cmdPushCloneBm},
	{"get-cn-info", cmdGetCnInfo},
	{"get-cntlr-info", cmdGetCntlrInfo},
	{"check-cn", cmdCheckCn},
	{"check-cntlr", cmdCheckCntlr},
	{"get-td-bm", cmdGetTdBm},
	{"get-leg-bm", cmdGetLegBm},
	{"inspect-grp", cmdInspectGrp},
	{"get-cn-store", cmdGetCnStore},
	{"wait-hydrated", cmdWaitHydrated},
	{"md-name", cmdMdName},
	{"host-id", cmdHostId},
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	for _, cmd := range commands {
		if cmd.name == os.Args[1] {
			cmd.run(os.Args[2:])
			return
		}
	}
	usage()
}

func usage() {
	names := make([]string, 0, len(commands))
	for _, cmd := range commands {
		names = append(names, cmd.name)
	}
	fmt.Fprintf(os.Stderr,
		"usage: cnagentctl <%s> [flags]\n", strings.Join(names, "|"))
	os.Exit(2)
}

func newFlagSet(name string, g *globals) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	g.bind(fs, true)
	return fs
}

// parseArgs parses one subcommand's flags and refuses a word left after
// them: Go's flag package reads `--fresh false` as `--fresh` alone and stops
// at `false`, so the word, and every flag after it, would go unread, and the
// default-false flag would read true. No subcommand takes a positional word.
func parseArgs(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%s: unexpected argument %q after the flags; a "+
			"boolean flag is written --flag or --flag=false", fs.Name(),
			fs.Arg(0))
	}
	return nil
}

// parseFlags is every subcommand's parse of its flags (parseArgs): a
// refusal exits 2, as a usage error does.
func parseFlags(fs *flag.FlagSet, args []string) {
	if err := parseArgs(fs, args); err != nil {
		fmt.Fprintf(os.Stderr, "cnagentctl: %v\n", err)
		os.Exit(2)
	}
}

// cntlrPointerFlags registers the --sp/--cntlr pair of the object-scoped
// RPCs.
func cntlrPointerFlags(fs *flag.FlagSet) (*hexUint, *hexUint) {
	var sp, cntlr hexUint
	fs.Var(&sp, "sp", "storage pool id")
	fs.Var(&cntlr, "cntlr", "controller id")
	return &sp, &cntlr
}

func cntlrPointerOf(sp, cntlr *hexUint) *pb.CntlrPointer {
	return &pb.CntlrPointer{
		SpId:    uint64(*sp),
		CntlrId: uint64(*cntlr),
	}
}

// cmdGetCnSize doubles as the agent liveness probe: GetCnSize takes no lock,
// so --wait retries it until the freshly started agent answers
// (cnagent_integtest.md, Cases, the setup paragraph). The gRPC listener
// opens before the startup pass (dnagent.md SH33), so --wait then also
// waits, within the same deadline, until GetCnInfo no longer answers that
// the agent is starting: a case that goes on reads the agent as its pass
// left it.
func cmdGetCnSize(args []string) {
	var g globals
	fs := newFlagSet("get-cn-size", &g)
	wait := fs.Float64("wait", 0, "seconds to retry until the agent answers")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()

	deadline := time.Now().Add(time.Duration(*wait * float64(time.Second)))
	req := &pb.GetCnSizeRequest{
		ClusterId: uint64(g.cluster), CnId: uint64(g.cn)}
	for attempt := 1; ; attempt++ {
		ctx, cancel := g.rpcCtx()
		reply, err := client.GetCnSize(ctx, req)
		cancel()
		if err == nil {
			if *wait > 0 {
				waitStarted(&g, client, deadline)
			}
			emit(reply)
			return
		}
		if time.Now().After(deadline) {
			die("GetCnSize failed after %d attempts: %v", attempt, err)
		}
		fmt.Fprintf(os.Stderr,
			"cnagentctl: waiting for %s (attempt %d): %v\n",
			g.addr, attempt, err)
		time.Sleep(500 * time.Millisecond)
	}
}

// waitStarted retries GetCnInfo until the agent no longer answers that its
// startup pass runs (dnagent.md SH33), and dies past deadline.
func waitStarted(g *globals, client pb.ControllerNodeAgentClient, deadline time.Time) {
	req := &pb.GetCnInfoRequest{
		ClusterId: uint64(g.cluster), CnId: uint64(g.cn)}
	for attempt := 1; ; attempt++ {
		ctx, cancel := g.rpcCtx()
		reply, err := client.GetCnInfo(ctx, req)
		cancel()
		if err == nil &&
			reply.GetAgentReply().GetCode() != common.ReplyCodeStarting {
			return
		}
		if time.Now().After(deadline) {
			die("the agent at %s still starts after %d attempts: %v",
				g.addr, attempt, err)
		}
		fmt.Fprintf(os.Stderr,
			"cnagentctl: waiting for %s to start (attempt %d)\n",
			g.addr, attempt)
		time.Sleep(500 * time.Millisecond)
	}
}

// cmdSyncupCn sends the full desired cntlr pointer list every call — the RPC
// is declarative. qos_ratio is deliberately never set (deferred, cnagent.md
// CN6).
func cmdSyncupCn(args []string) {
	var g globals
	fs := newFlagSet("syncup-cn", &g)
	var revision hexUint
	var cntlrs cntlrPtrList
	fs.Var(&revision, "revision", "request revision")
	fs.Var(&cntlrs, "cntlr",
		"sp:cntlr, repeatable — the full desired cntlr list")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.SyncupCn(ctx, &pb.SyncupCnRequest{
		ClusterId:        uint64(g.cluster),
		CnId:             uint64(g.cn),
		Revision:         uint64(revision),
		CntlrPointerList: cntlrs,
	})
	if err != nil {
		die("SyncupCn failed: %v", err)
	}
	emit(reply)
	g.checkReply(reply.GetAgentReply())
}

// cmdSyncupCntlr reads one complete SyncupCntlrRequest as protojson: the
// message is far too deep for flags, so the script generates it as a file and
// edits only the fields that change between steps (cnagent_integtest.md,
// The driver: `cnagentctl`). The ids are
// cross-checked against the globals, which is what catches a request file
// aimed at the wrong node.
func cmdSyncupCntlr(args []string) {
	var g globals
	fs := newFlagSet("syncup-cntlr", &g)
	reqPath := fs.String("req", "",
		"path to the SyncupCntlrRequest as protojson (required)")
	parseFlags(fs, args)

	if *reqPath == "" {
		die("--req is required")
	}
	raw, err := os.ReadFile(*reqPath)
	if err != nil {
		die("--req: %v", err)
	}
	req := &pb.SyncupCntlrRequest{}
	if err := protojson.Unmarshal(raw, req); err != nil {
		die("--req %s: %v", *reqPath, err)
	}
	if req.GetClusterId() != uint64(g.cluster) {
		die("--req %s: cluster_id is %#x, want %#x",
			*reqPath, req.GetClusterId(), uint64(g.cluster))
	}
	if req.GetCnId() != uint64(g.cn) {
		die("--req %s: cn_id is %#x, want %#x",
			*reqPath, req.GetCnId(), uint64(g.cn))
	}

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.SyncupCntlr(ctx, req)
	if err != nil {
		die("SyncupCntlr failed: %v", err)
	}
	emit(reply)
	g.checkReply(reply.GetAgentReply())
}

func cmdPushCloneBm(args []string) {
	var g globals
	fs := newFlagSet("push-clone-bm", &g)
	sp, cntlr := cntlrPointerFlags(fs)
	var clone hexUint
	fs.Var(&clone, "clone", "clone id")
	srcSliceIdx := fs.Uint("src-slice-idx", 0,
		"src_slice_idx the chunk describes")
	bmIdx := fs.Uint("bm-idx", 0,
		"chunk index within that slice's bitmap")
	bitmapHex := fs.String("bitmap-hex", "", "chunk bytes as hex")
	parseFlags(fs, args)

	bitmap, err := hex.DecodeString(strings.TrimSpace(*bitmapHex))
	if err != nil {
		die("--bitmap-hex: %v", err)
	}

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.PushCloneBitmap(ctx, &pb.PushCloneBitmapRequest{
		ClusterId:    uint64(g.cluster),
		CnId:         uint64(g.cn),
		CntlrPointer: cntlrPointerOf(sp, cntlr),
		CloneId:      uint64(clone),
		SrcSliceIdx:  uint32(*srcSliceIdx),
		BmIdx:        uint32(*bmIdx),
		Bitmap:       bitmap,
	})
	if err != nil {
		die("PushCloneBitmap failed: %v", err)
	}
	emit(reply)
	g.checkReply(reply.GetAgentReply())
}

// cmdGetCnInfo and cmdGetCntlrInfo are info reads: the agent answers from
// memory and starts no read (dnagent.md SH28), so they show the observation
// the last converge or read stored, and the stage that needs the node as it
// is now uses a check command's --fresh instead. get-cntlr-info's --io-stats
// asks for what InspectCntlr asks for: the legs' and namespace devices'
// counters, read at the call, and the legs' probe times (cnagent.md CN23).
func cmdGetCnInfo(args []string) {
	var g globals
	fs := newFlagSet("get-cn-info", &g)
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.GetCnInfo(ctx, &pb.GetCnInfoRequest{
		ClusterId: uint64(g.cluster), CnId: uint64(g.cn)})
	if err != nil {
		die("GetCnInfo failed: %v", err)
	}
	emit(reply)
	noteStamp("GetCnInfo", reply.GetObsStamp())
	g.checkReply(reply.GetAgentReply())
}

// cmdGetCnStore reads the desired state the agent holds (cnagent.md CN32):
// the --cn node of the --cluster, every node of it the agent holds when
// --cn is 0.
func cmdGetCnStore(args []string) {
	var g globals
	fs := newFlagSet("get-cn-store", &g)
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.GetCnStore(ctx, &pb.GetCnStoreRequest{
		ClusterId: uint64(g.cluster), CnId: uint64(g.cn)})
	if err != nil {
		die("GetCnStore failed: %v", err)
	}
	emit(reply)
	g.checkReply(reply.GetAgentReply())
}

func cmdGetCntlrInfo(args []string) {
	var g globals
	fs := newFlagSet("get-cntlr-info", &g)
	sp, cntlr := cntlrPointerFlags(fs)
	ioStats := fs.Bool("io-stats", false,
		"read the devices' counters and the probe times at the call")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.GetCntlrInfo(ctx, &pb.GetCntlrInfoRequest{
		ClusterId:    uint64(g.cluster),
		CnId:         uint64(g.cn),
		CntlrPointer: cntlrPointerOf(sp, cntlr),
		ReadIoStats:  *ioStats,
	})
	if err != nil {
		die("GetCntlrInfo failed: %v", err)
	}
	emit(reply)
	noteStamp("GetCntlrInfo", reply.GetObsStamp())
	g.checkReply(reply.GetAgentReply())
}

// cmdCheckCn sends worker-style rounds on one bidi stream (dnagent.md SH24)
// and closes it. Without --fresh it sends one round, which answers from the
// agent's latest observation and starts a read of the node when none runs
// (dnagent.md SH25, SH29). With --fresh it sends a round every 100 ms, each
// asking for the info, until the reply answers from an observation read after
// the command began with no converge running (fresh.go), all within
// --timeout; only that reply is printed and checked against --expect-code.
func cmdCheckCn(args []string) {
	var g globals
	fs := newFlagSet("check-cn", &g)
	var revision hexUint
	fs.Var(&revision, "revision", "the revision the worker believes is current")
	showInfo := fs.Bool("show-info", false, "ask for the info on every reply")
	fresh := fs.Bool("fresh", false,
		"send rounds until one answers from an observation read after "+
			"the command began")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	stream, err := client.CheckCn(ctx)
	if err != nil {
		die("CheckCn failed: %v", err)
	}
	round := streamRounds(stream, &pb.CheckCnRequest{
		ClusterId: uint64(g.cluster),
		CnId:      uint64(g.cn),
		Revision:  uint64(revision),
		ShowInfo:  *showInfo || *fresh,
		TraceId:   g.traceId,
	})
	g.runCheck(ctx, "CheckCn", round, stream.CloseSend, *fresh)
}

// cmdCheckCntlr is cmdCheckCn for one cntlr.
func cmdCheckCntlr(args []string) {
	var g globals
	fs := newFlagSet("check-cntlr", &g)
	sp, cntlr := cntlrPointerFlags(fs)
	var revision hexUint
	fs.Var(&revision, "revision", "the revision the worker believes is current")
	showInfo := fs.Bool("show-info", false, "ask for the info on every reply")
	fresh := fs.Bool("fresh", false,
		"send rounds until one answers from an observation read after "+
			"the command began")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	stream, err := client.CheckCntlr(ctx)
	if err != nil {
		die("CheckCntlr failed: %v", err)
	}
	round := streamRounds(stream, &pb.CheckCntlrRequest{
		ClusterId:    uint64(g.cluster),
		CnId:         uint64(g.cn),
		CntlrPointer: cntlrPointerOf(sp, cntlr),
		Revision:     uint64(revision),
		ShowInfo:     *showInfo || *fresh,
		TraceId:      g.traceId,
	})
	g.runCheck(ctx, "CheckCntlr", round, stream.CloseSend, *fresh)
}

// cmdGetTdBm reads the thin device's allocation bitmap. GetThinDeviceBmReply
// carries no AgentReply, so there is nothing to check — a refusal arrives as
// a gRPC error.
func cmdGetTdBm(args []string) {
	var g globals
	fs := newFlagSet("get-td-bm", &g)
	sp, cntlr := cntlrPointerFlags(fs)
	var td hexUint
	fs.Var(&td, "td", "thin device id")
	sliceIdx := fs.Uint("slice-idx", 0, "slice index")
	startBlock := fs.Uint64("start-block", 0, "first block of the window")
	blockCnt := fs.Uint64("block-cnt", 0, "window length in blocks, 0 = all")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.GetThinDeviceBm(ctx, &pb.GetThinDeviceBmRequest{
		ClusterId:  uint64(g.cluster),
		CnId:       uint64(g.cn),
		SpId:       uint64(*sp),
		CntlrId:    uint64(*cntlr),
		TdId:       uint64(td),
		SliceIdx:   uint32(*sliceIdx),
		StartBlock: *startBlock,
		BlockCnt:   *blockCnt,
	})
	if err != nil {
		die("GetThinDeviceBm failed: %v", err)
	}
	emitBitmap(reply.GetBitmap())
}

// cmdGetLegBm reads a leg's skip bitmap. GetLegBmReply carries no
// AgentReply either.
func cmdGetLegBm(args []string) {
	var g globals
	fs := newFlagSet("get-leg-bm", &g)
	sp, cntlr := cntlrPointerFlags(fs)
	var leg hexUint
	fs.Var(&leg, "leg", "leg id")
	startBlock := fs.Uint64("start-block", 0, "first block of the window")
	blockCnt := fs.Uint64("block-cnt", 0, "window length in blocks, 0 = all")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.GetLegBm(ctx, &pb.GetLegBmRequest{
		ClusterId:  uint64(g.cluster),
		CnId:       uint64(g.cn),
		SpId:       uint64(*sp),
		CntlrId:    uint64(*cntlr),
		LegId:      uint64(leg),
		StartBlock: *startBlock,
		BlockCnt:   *blockCnt,
	})
	if err != nil {
		die("GetLegBm failed: %v", err)
	}
	emitBitmap(reply.GetBitmap())
}

// cmdInspectGrp reads a group's members through the primary (InspectGrp,
// cnagent.md), with the forced start's dry run from --leg when it is given,
// passing the refusals --override names, and prints the reply as JSON.
func cmdInspectGrp(args []string) {
	var g globals
	fs := newFlagSet("inspect-grp", &g)
	sp, cntlr := cntlrPointerFlags(fs)
	var grp, leg hexUint
	fs.Var(&grp, "grp", "group id")
	fs.Var(&leg, "leg", "the dry run's named leg (optional)")
	var overrides overrideList
	fs.Var(&overrides, "override",
		"the dry run's refusals to pass: older-leg,bad-blocks,partial,copy-target")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.InspectGrp(ctx, &pb.InspectGrpRequest{
		ClusterId:    uint64(g.cluster),
		CnId:         uint64(g.cn),
		SpId:         uint64(*sp),
		CntlrId:      uint64(*cntlr),
		GrpId:        uint64(grp),
		LegId:        uint64(leg),
		OverrideList: overrides,
	})
	if err != nil {
		die("InspectGrp failed: %v", err)
	}
	emit(reply)
}

// cloneSample reads one hydration sample out of the details of a clone's
// clone_id_to_dm_clone row, the raw `dmsetup status` line the agent puts
// there (common.ParseCloneStatus). ok is false while the details hold no line
// that parses, as before the dm-clone is built. A dm-clone whose metadata is
// not in read-write mode — read-only, failed, or a line that shows no mode —
// is an error, naming the mode: the agent serves no namespace through such a
// dm-clone (cnagent.md CN18), so no count it shows is one a stage may take
// for a serving clone's.
func cloneSample(raw string) (*common.CloneStatus, bool, error) {
	if common.CloneFailed(raw) {
		return nil, false, fmt.Errorf("the dm-clone's metadata is in %q mode",
			common.CloneMetadataFail)
	}
	status, ok := common.ParseCloneStatus(raw)
	if !ok {
		return nil, false, nil
	}
	switch status.MetadataMode {
	case common.CloneMetadataReadWrite:
		return status, true, nil
	case "":
		return nil, false, fmt.Errorf("the dm-clone's status shows no " +
			"metadata mode")
	default:
		return nil, false, fmt.Errorf("the dm-clone's metadata is in %q mode",
			status.MetadataMode)
	}
}

// cmdWaitHydrated polls the cntlr until the clone reports every region
// hydrated, parsing the raw `dmsetup status` line the agent puts in
// cntlr_info.clone_id_to_dm_clone[<clone>].details (cloneSample), and prints
// each sample's metadata mode beside its count on stderr. Hydration moves in
// the kernel with no converge, so an info read, which answers from memory,
// would never see it move: the poll samples with CheckCntlr rounds on one
// stream, which start the agent's reads (sampler), and its first sample is a
// fresh one. --min-first asserts the bitmap jump: case C's first sample must
// already show >= 32/64 (cnagent_integtest.md, Cases, clone_xfer), and
// --sample-only stops right there, taking exactly one sample so the
// mid-hydration probe never waits for the copy to finish. A sample whose
// metadata is not in read-write mode ends the command with an error.
func cmdWaitHydrated(args []string) {
	var g globals
	fs := flag.NewFlagSet("wait-hydrated", flag.ExitOnError)
	g.bind(fs, false)
	sp, cntlr := cntlrPointerFlags(fs)
	var clone hexUint
	fs.Var(&clone, "clone", "clone id")
	interval := fs.Float64("interval", 0.5, "seconds between samples")
	limit := fs.Float64("timeout", 120, "seconds to wait for full hydration")
	minFirst := fs.Uint64("min-first", 0,
		"the first parseable sample must show at least this many hydrated")
	sampleOnly := fs.Bool("sample-only", false,
		"take exactly one fresh sample, print hydrated/total and exit")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()

	// One stream for the whole budget, its rounds at revision 0 — the agent
	// only echoes the revision it stored — asking for the info every time,
	// under the stage's trace id, so the reads they start log under it.
	ctx, cancel := g.ctxFor(*limit)
	defer cancel()
	stream, err := client.CheckCntlr(ctx)
	if err != nil {
		die("CheckCntlr failed: %v", err)
	}
	samples := &sampler{
		ctx: ctx,
		round: streamRounds(stream, &pb.CheckCntlrRequest{
			ClusterId:    uint64(g.cluster),
			CnId:         uint64(g.cn),
			CntlrPointer: cntlrPointerOf(sp, cntlr),
			ShowInfo:     true,
			TraceId:      g.traceId,
		}),
		interval: time.Duration(*interval * float64(time.Second)),
		period:   freshPeriod,
	}
	var firstHydrated, firstTotal uint64
	haveFirst := false
	sampleCnt := 0
	raw := ""
	for {
		reply, err := samples.next()
		if err != nil {
			if ctx.Err() != nil {
				die("hydration did not finish within %gs (last status %q, "+
					"%s)", *limit, raw, samples.rule.describe())
			}
			die("CheckCntlr failed: %v", err)
		}
		if reply.GetAgentReply().GetCode() != 0 {
			die("agent_reply.code = %d (%s)",
				reply.GetAgentReply().GetCode(),
				reply.GetAgentReply().GetDetails())
		}
		raw = reply.(*pb.CheckCntlrReply).GetCntlrInfo().
			GetCloneIdToDmClone()[uint64(clone)].GetDetails()
		status, ok, err := cloneSample(raw)
		if err != nil {
			die("clone %#x: %v (details %q)", uint64(clone), err, raw)
		}
		if !ok {
			if *sampleOnly {
				die("no dm-clone status for clone %#x (details %q)",
					uint64(clone), raw)
			}
			continue
		}
		sampleCnt++
		if !haveFirst {
			haveFirst = true
			firstHydrated = status.HydratedRegions
			firstTotal = status.TotalRegions
			if *minFirst != 0 && firstHydrated < *minFirst {
				die("first hydration sample is %d/%d, want >= %d",
					firstHydrated, firstTotal, *minFirst)
			}
		}
		fmt.Fprintf(os.Stderr,
			"cnagentctl: hydrated %d/%d, metadata %s\n",
			status.HydratedRegions, status.TotalRegions,
			status.MetadataMode)
		// --sample-only prints the one sample of each of clone_xfer's
		// one-sample reads (cnagent_integtest.md, Cases, clone_xfer):
		// the bitmap jump, which --min-first asserts and whose ratio
		// the script logs as the read-through window HIT or missed,
		// the counts the case compares while its copy holds and
		// across the restart, the reload and the wipe, and the whole
		// count it reads once the source has lost its namespace again.
		if *sampleOnly {
			fmt.Printf("%d/%d\n",
				status.HydratedRegions, status.TotalRegions)
			return
		}
		if status.TotalRegions != 0 &&
			status.HydratedRegions >= status.TotalRegions {
			out, _ := json.Marshal(map[string]any{
				"hydrated":       status.HydratedRegions,
				"total":          status.TotalRegions,
				"first_hydrated": firstHydrated,
				"first_total":    firstTotal,
				"metadata_mode":  status.MetadataMode,
				"samples":        sampleCnt,
			})
			fmt.Println(string(out))
			return
		}
	}
}

// cmdMdName prints the md names of one raid1 group, which is how the test
// finds /dev/md/<dev_name>: the device name folds the cluster and cn ids
// through the package-private fnv getShortId, so it cannot be computed in
// bash (architecture.md, md names).
func cmdMdName(args []string) {
	var g globals
	fs := newFlagSet("md-name", &g)
	var sp hexUint
	fs.Var(&sp, "sp", "storage pool id")
	sliceIdx := fs.Uint("slice-idx", 0, "slice index")
	grpIdx := fs.Uint("grp-idx", 0, "group index")
	isMeta := fs.Bool("meta", false, "the group is a meta group")
	parseFlags(fs, args)

	nf := common.NewNameFmt("")
	devName := nf.CnMdDevName(uint64(g.cluster), uint64(g.cn), uint64(sp),
		uint32(*sliceIdx), uint32(*grpIdx), *isMeta)
	arrayName := nf.CnMdArrayName(uint64(sp),
		uint32(*sliceIdx), uint32(*grpIdx), *isMeta)
	out, err := json.Marshal(map[string]string{
		"dev_name":   devName,
		"array_name": arrayName,
		"dev_path":   "/dev/md/" + devName,
	})
	if err != nil {
		die("%v", err)
	}
	fmt.Println(string(out))
}

// cmdHostId prints the deterministic NVMe host id of a hostnqn. Every
// `nvme connect` the suites issue by hand — the emulated CN and host
// identities — must pass it, for the same reason the agent does: the kernel
// allows one hostnqn per hostid, and a VM that plays several identities
// would otherwise have them all collide on the node-wide /etc/nvme/hostid
// (common.NvmeHostId).
func cmdHostId(args []string) {
	var g globals
	fs := newFlagSet("host-id", &g)
	hostNqn := fs.String("hostnqn", "", "host nqn to derive the id from")
	parseFlags(fs, args)

	if *hostNqn == "" {
		die("--hostnqn is required")
	}
	fmt.Println(common.NvmeHostId(*hostNqn))
}
