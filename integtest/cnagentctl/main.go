// Command cnagentctl is a gRPC driver of one cn agent, for the cn agent's
// checks on the lane and by hand, and their host-id helper. The
// agent serves plaintext gRPC without server reflection, so grpcurl cannot
// drive it; this binary speaks the generated ControllerNodeAgent client
// instead and prints every reply as protojson (proto field names) on stdout
// for a script to parse with jq.
//
// It also lets a script play a minimal worker: pool-req writes a pool's
// record as a SyncupCntlrRequest that names no cntlr (pool.go),
// syncup-cntlr sends it to one cntlr with that cntlr's role, the pool's
// term, a standby's release and a primary's relayed confirmations
// (cntlr.go), apply-report writes into the record what a primary's report
// shows created (record.go), and wait-cntlr polls a cntlr until its report
// shows the term served, the term released or its gates with no base
// (wait.go).
//
// It exits non-zero on a gRPC error or when agent_reply.code differs from
// --expect-code (default 0), so the caller's `set -e` catches both.
//
// The agent answers a check round and an info read from its latest
// observation of the object (dnagent.md SH28), and only a round starts a read
// of the node (dnagent.md SH29). The info reads here stay plain memory reads;
// check-cn and check-cntlr --fresh, wait-hydrated and wait-cntlr send rounds
// until one carries an observation read after the command began (fresh.go).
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
// Flag value types. Every id flag accepts decimal or 0x hex.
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
// dnvctl's word (older-leg, copy-target), as InspectGrp's override_list; an
// unknown word is a parse error.
type overrideList []pb.ForcedStartOverride

func (o *overrideList) String() string { return fmt.Sprint([]pb.ForcedStartOverride(*o)) }

func (o *overrideList) Set(s string) error {
	words := map[string]pb.ForcedStartOverride{
		"older-leg":   pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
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

// idList collects a comma list of ids, each decimal or 0x hex.
type idList []uint64

func (l *idList) String() string {
	parts := make([]string, 0, len(*l))
	for _, value := range *l {
		parts = append(parts, fmt.Sprintf("%#x", value))
	}
	return strings.Join(parts, ",")
}

func (l *idList) Set(s string) error {
	*l = nil
	for _, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		value, err := strconv.ParseUint(item, 0, 64)
		if err != nil {
			return err
		}
		*l = append(*l, value)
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

// bind registers the driver's global flags on a subcommand's flag set, so
// they may be given in any order after the subcommand name. wait-hydrated
// binds with withTimeout = false and spends --timeout on its own polling
// budget.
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

// rpcCtx carries the trace id as gRPC metadata so the driver's call, the
// agent's handler and every data-plane call it makes share one id in the
// logs. Its deadline is --timeout.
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

// emit prints a reply as one line of JSON (jsonLine).
func emit(msg proto.Message) {
	line, err := jsonLine(msg)
	if err != nil {
		die("%v", err)
	}
	fmt.Println(string(line))
}

// jsonLine is msg as one line of JSON with proto field names. protojson
// deliberately varies its whitespace, so the result is re-marshaled through
// encoding/json (sorted keys, stable spacing) to stay diffable, so two
// snapshots compare.
func jsonLine(msg proto.Message) ([]byte, error) {
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshaling the message failed: %w", err)
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("re-parsing the message failed: %w", err)
	}
	out, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("re-marshaling the message failed: %w", err)
	}
	return out, nil
}

// emitBitmap prints a bitmap reply: the raw bytes as lowercase hex on the
// first line, the bit count on the second. The bitmap RPC carries no
// AgentReply, and its protojson would render the bytes as base64, while a
// script asserts the hex string itself.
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
	{"pool-req", cmdPoolReq},
	{"apply-report", cmdApplyReport},
	{"wait-cntlr", cmdWaitCntlr},
	{"push-clone-bm", cmdPushCloneBm},
	{"get-cn-info", cmdGetCnInfo},
	{"get-cntlr-info", cmdGetCntlrInfo},
	{"check-cn", cmdCheckCn},
	{"check-cntlr", cmdCheckCntlr},
	{"get-td-bm", cmdGetTdBm},
	{"inspect-grp", cmdInspectGrp},
	{"get-cn-store", cmdGetCnStore},
	{"wait-hydrated", cmdWaitHydrated},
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
// so --wait retries it until the freshly started agent answers. The gRPC
// listener opens before the startup pass (dnagent.md SH33), so --wait then
// also waits, within the same deadline, until GetCnInfo no longer answers
// that the agent is starting: a check that goes on reads the agent as its
// pass left it.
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
// is declarative. qos_ratio is never set. With --resend-for it sends the
// same request again, every second, while the agent answers that removals
// are left (code 4), as the worker does, and prints the last reply.
func cmdSyncupCn(args []string) {
	var g globals
	fs := newFlagSet("syncup-cn", &g)
	var revision hexUint
	var cntlrs cntlrPtrList
	fs.Var(&revision, "revision", "request revision")
	fs.Var(&cntlrs, "cntlr",
		"sp:cntlr, repeatable — the full desired cntlr list")
	resendFor := fs.Float64("resend-for", 0,
		"seconds to send the request again, every second, while the "+
			"agent answers that removals are left (code 4)")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()

	req := &pb.SyncupCnRequest{
		ClusterId:        uint64(g.cluster),
		CnId:             uint64(g.cn),
		Revision:         uint64(revision),
		CntlrPointerList: cntlrs,
	}
	deadline := time.Now().Add(time.Duration(*resendFor * float64(time.Second)))
	for attempt := 1; ; attempt++ {
		ctx, cancel := g.rpcCtx()
		reply, err := client.SyncupCn(ctx, req)
		cancel()
		if err != nil {
			die("SyncupCn failed: %v", err)
		}
		code := reply.GetAgentReply().GetCode()
		if code == common.ReplyCodeLeftover && time.Now().Before(deadline) {
			fmt.Fprintf(os.Stderr, "cnagentctl: SyncupCn attempt %d: code "+
				"%d (%s); sending again\n", attempt, code,
				oneLine(reply.GetAgentReply().GetDetails()))
			time.Sleep(time.Second)
			continue
		}
		emit(reply)
		g.checkReply(reply.GetAgentReply())
		return
	}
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
// asks for what InspectCntlr asks for: the legs' and the namespaces' bdev
// counters, read at the call.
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

// cmdGetCnStore reads the desired state the agent holds: the --cn node of
// the --cluster, every node of it the agent holds when --cn is 0.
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
		"read the legs' and the namespaces' counters at the call")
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

// cmdGetTdBm reads the thin device's has-data bitmap of one slice, one bit
// per store cluster. GetThinDeviceBmReply carries no AgentReply, so there is
// nothing to check — a refusal arrives as a gRPC error.
func cmdGetTdBm(args []string) {
	var g globals
	fs := newFlagSet("get-td-bm", &g)
	sp, cntlr := cntlrPointerFlags(fs)
	var td hexUint
	fs.Var(&td, "td", "thin device id")
	sliceIdx := fs.Uint("slice-idx", 0, "slice index")
	startCluster := fs.Uint64("start-cluster", 0,
		"first cluster of the window")
	clusterCnt := fs.Uint64("cluster-cnt", 0,
		"window length in clusters, 0 = all")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.GetThinDeviceBm(ctx, &pb.GetThinDeviceBmRequest{
		ClusterId:    uint64(g.cluster),
		CnId:         uint64(g.cn),
		SpId:         uint64(*sp),
		CntlrId:      uint64(*cntlr),
		TdId:         uint64(td),
		SliceIdx:     uint32(*sliceIdx),
		StartCluster: *startCluster,
		ClusterCnt:   *clusterCnt,
	})
	if err != nil {
		die("GetThinDeviceBm failed: %v", err)
	}
	emitBitmap(reply.GetBitmap())
}

// cmdInspectGrp reads a group's mirror and its legs' superblocks through the
// primary (InspectGrp), with the forced start's dry run from --leg and the
// legs --extra-legs names beside it when --leg is given, passing the
// refusals --override names, and prints the reply as JSON.
func cmdInspectGrp(args []string) {
	var g globals
	fs := newFlagSet("inspect-grp", &g)
	sp, cntlr := cntlrPointerFlags(fs)
	var grp, leg hexUint
	fs.Var(&grp, "grp", "group id")
	fs.Var(&leg, "leg", "the dry run's named leg (optional)")
	var extraLegs idList
	fs.Var(&extraLegs, "extra-legs",
		"further legs the dry run's start is given, comma-separated")
	var overrides overrideList
	fs.Var(&overrides, "override",
		"the dry run's refusals to pass: older-leg,copy-target")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.InspectGrp(ctx, &pb.InspectGrpRequest{
		ClusterId:      uint64(g.cluster),
		CnId:           uint64(g.cn),
		SpId:           uint64(*sp),
		CntlrId:        uint64(*cntlr),
		GrpId:          uint64(grp),
		LegId:          uint64(leg),
		OverrideList:   overrides,
		ExtraLegIdList: extraLegs,
	})
	if err != nil {
		die("InspectGrp failed: %v", err)
	}
	emit(reply)
}

// hydrationDone is wait-hydrated's end (cmdWaitHydrated): the clone reports
// itself detached, the one proof that the copy ended, since the agent
// detaches a clone only after the hydrator's final check; with untilCount,
// also every cluster of a known total counted hydrated, which a probe of the
// hydrator's progress may stop at before that check.
func hydrationDone(info *pb.CntlrInfo_CloneInfo, untilCount bool) bool {
	if info.GetDetached() {
		return true
	}
	return untilCount && info.GetTotal() != 0 &&
		info.GetHydrated() >= info.GetTotal()
}

// cmdWaitHydrated polls the cntlr until the clone reports itself detached
// (hydrationDone; --until-count also stops at every cluster counted
// hydrated), reading the typed counts of
// cntlr_info.clone_id_to_clone_info[<clone>], and prints each sample's
// counts on stderr. The hydrator moves with no converge, so an info read,
// which answers from memory, would never see it move: the poll samples with
// CheckCntlr rounds on one stream, which start the agent's reads (sampler),
// and its first sample is a fresh one. --min-first asserts a floor on the
// first sample, and --sample-only stops right there, taking exactly one
// sample so a mid-hydration probe never waits for the copy to finish.
func cmdWaitHydrated(args []string) {
	var g globals
	fs := flag.NewFlagSet("wait-hydrated", flag.ExitOnError)
	g.bind(fs, false)
	sp, cntlr := cntlrPointerFlags(fs)
	var clone hexUint
	fs.Var(&clone, "clone", "clone id")
	interval := fs.Float64("interval", 0.5, "seconds between samples")
	limit := fs.Float64("timeout", 120, "seconds to wait for the detach")
	minFirst := fs.Uint64("min-first", 0,
		"the first sample must show at least this many hydrated")
	sampleOnly := fs.Bool("sample-only", false,
		"take exactly one fresh sample, print hydrated/total and exit")
	untilCount := fs.Bool("until-count", false,
		"also stop once every cluster is counted hydrated, before the "+
			"detach that proves the copy")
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
	var first, last *pb.CntlrInfo_CloneInfo
	sampleCnt := 0
	for {
		reply, err := samples.next()
		if err != nil {
			if ctx.Err() != nil {
				die("hydration did not finish within %gs (last %d/%d, "+
					"detached %t, %s)", *limit, last.GetHydrated(),
					last.GetTotal(), last.GetDetached(),
					samples.rule.describe())
			}
			die("CheckCntlr failed: %v", err)
		}
		if reply.GetAgentReply().GetCode() != 0 {
			die("agent_reply.code = %d (%s)",
				reply.GetAgentReply().GetCode(),
				reply.GetAgentReply().GetDetails())
		}
		info, ok := reply.(*pb.CheckCntlrReply).GetCntlrInfo().
			GetCloneIdToCloneInfo()[uint64(clone)]
		if !ok {
			if *sampleOnly {
				die("no clone info for clone %#x", uint64(clone))
			}
			continue
		}
		last = info
		sampleCnt++
		if first == nil {
			first = info
			if *minFirst != 0 && first.GetHydrated() < *minFirst {
				die("first hydration sample is %d/%d, want >= %d",
					first.GetHydrated(), first.GetTotal(), *minFirst)
			}
		}
		fmt.Fprintf(os.Stderr,
			"cnagentctl: hydrated %d/%d, detached %t, degraded %t\n",
			info.GetHydrated(), info.GetTotal(), info.GetDetached(),
			info.GetDegraded())
		if *sampleOnly {
			fmt.Printf("%d/%d\n", info.GetHydrated(), info.GetTotal())
			return
		}
		if hydrationDone(info, *untilCount) {
			out, _ := json.Marshal(map[string]any{
				"hydrated":       info.GetHydrated(),
				"total":          info.GetTotal(),
				"detached":       info.GetDetached(),
				"first_hydrated": first.GetHydrated(),
				"first_total":    first.GetTotal(),
				"samples":        sampleCnt,
			})
			fmt.Println(string(out))
			return
		}
	}
}

// cmdHostId prints the deterministic NVMe host id of a hostnqn. Every
// `nvme connect` an agent smoke issues by hand for a host identity it plays
// must pass it: the kernel allows one hostnqn per hostid, and a machine that
// plays several identities would otherwise have them all collide on the
// node-wide /etc/nvme/hostid (common.NvmeHostId).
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
