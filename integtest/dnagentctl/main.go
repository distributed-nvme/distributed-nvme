// Command dnagentctl is a gRPC driver of one dn agent, for the dn agent's
// checks on the lane and by hand. The agent serves plaintext gRPC without
// server reflection, so grpcurl cannot drive it; this binary speaks the
// generated DiskNodeAgent client instead and prints every reply as protojson
// (proto field names) on stdout for a script to parse with jq.
//
// It exits non-zero on a gRPC error or when agent_reply.code differs from
// --expect-code (default 0), so the caller's `set -e` catches both.
//
// The agent answers a check round and an info read from its latest
// observation of the object (dnagent.md SH28), and only a round starts a read
// of the node (SH29). The info reads here stay plain memory reads; check-dn
// and check-side --fresh, and the wait-ready and wait-export pollers, send
// rounds until one carries an observation read after the command began
// (fresh.go).
package main

import (
	"context"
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

type hexUintList []uint64

func (l *hexUintList) String() string {
	parts := make([]string, 0, len(*l))
	for _, value := range *l {
		parts = append(parts, fmt.Sprintf("%#x", value))
	}
	return strings.Join(parts, ",")
}

func (l *hexUintList) Set(s string) error {
	value, err := strconv.ParseUint(strings.TrimSpace(s), 0, 64)
	if err != nil {
		return err
	}
	*l = append(*l, value)
	return nil
}

// sidePtrList collects repeated --side sp:leg:side flags into the declarative
// full list SyncupDn expects.
type sidePtrList []*pb.SidePointer

func (l *sidePtrList) String() string { return fmt.Sprintf("%d sides", len(*l)) }

func (l *sidePtrList) Set(s string) error {
	ptr, err := parseSidePointer(s)
	if err != nil {
		return err
	}
	*l = append(*l, ptr)
	return nil
}

func parseSidePointer(s string) (*pb.SidePointer, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 3 {
		return nil, fmt.Errorf("want sp:leg:side, got %q", s)
	}
	ids := make([]uint64, 3)
	for i, part := range parts {
		value, err := strconv.ParseUint(strings.TrimSpace(part), 0, 64)
		if err != nil {
			return nil, fmt.Errorf("%q in %q: %w", part, s, err)
		}
		ids[i] = value
	}
	return &pb.SidePointer{SpId: ids[0], LegId: ids[1], SideId: ids[2]}, nil
}

var spLevels = map[string]pb.SpLevel{
	"readwrite":    pb.SpLevel_SP_LEVEL_READWRITE,
	"readonly":     pb.SpLevel_SP_LEVEL_READONLY,
	"no_clone":     pb.SpLevel_SP_LEVEL_NO_CLONE,
	"no_store":     pb.SpLevel_SP_LEVEL_NO_STORE,
	"no_mirror":    pb.SpLevel_SP_LEVEL_NO_MIRROR,
	"no_migration": pb.SpLevel_SP_LEVEL_NO_MIGRATION,
	"no_side":      pb.SpLevel_SP_LEVEL_NO_SIDE,
	"disable":      pb.SpLevel_SP_LEVEL_DISABLE,
}

func parseSpLevel(s string) (pb.SpLevel, error) {
	level, ok := spLevels[strings.ToLower(strings.TrimSpace(s))]
	if !ok {
		return 0, fmt.Errorf("unknown --sp-level %q", s)
	}
	return level, nil
}

// ---------------------------------------------------------------------------
// Globals, dialing and output
// ---------------------------------------------------------------------------

type globals struct {
	addr       string
	cluster    hexUint
	dn         hexUint
	traceId    string
	timeout    float64
	expectCode uint
}

// bind registers the global flags on a subcommand's flag set, so they may
// be given in any order after the subcommand name. The pollers (wait-ready,
// wait-export) bind with withTimeout = false and spend --timeout on their own
// polling budget instead.
func (g *globals) bind(fs *flag.FlagSet, withTimeout bool) {
	fs.StringVar(&g.addr, "addr", "", "agent gRPC endpoint ip:port (required)")
	g.cluster = 1
	fs.Var(&g.cluster, "cluster", "cluster id")
	fs.Var(&g.dn, "dn", "disk node id")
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

// dial opens one connection to a dn agent, with no interceptors but with the
// message limit (grpc.md, Drivers and fakes), so the driver takes any reply
// the agent sends.
func (g *globals) dial() (*grpc.ClientConn, pb.DiskNodeAgentClient, error) {
	if g.addr == "" {
		return nil, nil, fmt.Errorf("--addr is required")
	}
	conn, err := grpc.NewClient(g.addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		common.GrpcClientMsgOption())
	if err != nil {
		return nil, nil, err
	}
	return conn, pb.NewDiskNodeAgentClient(conn), nil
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

// emit prints a reply as one line of JSON. protojson deliberately varies its
// whitespace, so the result is re-marshaled through encoding/json (sorted
// keys, stable spacing) to stay diffable, so two snapshots compare.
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

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "dnagentctl: "+format+"\n", args...)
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
	{"get-dn-size", cmdGetDnSize},
	{"syncup-dn", cmdSyncupDn},
	{"syncup-side", cmdSyncupSide},
	{"get-dn-info", cmdGetDnInfo},
	{"get-side-info", cmdGetSideInfo},
	{"check-dn", cmdCheckDn},
	{"check-side", cmdCheckSide},
	{"wait-ready", cmdWaitReady},
	{"wait-export", cmdWaitExport},
	{"ns-id", cmdNsId},
	{"host-nqn", cmdHostNqn},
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
		"usage: dnagentctl <%s> [flags]\n", strings.Join(names, "|"))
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
		fmt.Fprintf(os.Stderr, "dnagentctl: %v\n", err)
		os.Exit(2)
	}
}

// sidePointerFlags registers the --sp/--leg/--side triple of the object-scoped
// RPCs.
func sidePointerFlags(fs *flag.FlagSet) (*hexUint, *hexUint, *hexUint) {
	var sp, leg, side hexUint
	fs.Var(&sp, "sp", "storage pool id")
	fs.Var(&leg, "leg", "leg id")
	fs.Var(&side, "side", "side id")
	return &sp, &leg, &side
}

func sidePointerOf(sp, leg, side *hexUint) *pb.SidePointer {
	return &pb.SidePointer{
		SpId:   uint64(*sp),
		LegId:  uint64(*leg),
		SideId: uint64(*side),
	}
}

// cmdGetDnSize doubles as the agent liveness probe: GetDnSize takes no lock
// on an aio disk (a pcie disk's read takes the node read lock), so --wait
// retries it until the freshly started agent answers. The gRPC
// listener opens before the startup pass (dnagent.md SH33), so --wait then
// also waits, within the same deadline, until GetDnInfo no longer answers
// that the agent is starting: a check that goes on reads the agent as its
// pass left it.
func cmdGetDnSize(args []string) {
	var g globals
	fs := newFlagSet("get-dn-size", &g)
	wait := fs.Float64("wait", 0, "seconds to retry until the agent answers")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()

	deadline := time.Now().Add(time.Duration(*wait * float64(time.Second)))
	req := &pb.GetDnSizeRequest{
		ClusterId: uint64(g.cluster), DnId: uint64(g.dn)}
	for attempt := 1; ; attempt++ {
		ctx, cancel := g.rpcCtx()
		reply, err := client.GetDnSize(ctx, req)
		cancel()
		if err == nil {
			if *wait > 0 {
				waitStarted(&g, client, deadline)
			}
			emit(reply)
			return
		}
		if time.Now().After(deadline) {
			die("GetDnSize failed after %d attempts: %v", attempt, err)
		}
		fmt.Fprintf(os.Stderr,
			"dnagentctl: waiting for %s (attempt %d): %v\n",
			g.addr, attempt, err)
		time.Sleep(500 * time.Millisecond)
	}
}

// waitStarted retries GetDnInfo until the agent no longer answers that its
// startup pass runs (dnagent.md SH33), and dies past deadline.
func waitStarted(g *globals, client pb.DiskNodeAgentClient, deadline time.Time) {
	req := &pb.GetDnInfoRequest{
		ClusterId: uint64(g.cluster), DnId: uint64(g.dn)}
	for attempt := 1; ; attempt++ {
		ctx, cancel := g.rpcCtx()
		reply, err := client.GetDnInfo(ctx, req)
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
			"dnagentctl: waiting for %s to start (attempt %d)\n",
			g.addr, attempt)
		time.Sleep(500 * time.Millisecond)
	}
}

// cmdSyncupDn sends the DN's whole request: the extent size (the DN store's
// cluster size), the listener the agent's leg subsystems listen at, the
// store's formatted mark (DnConf.formatted: the DN reported its store once;
// the agent creates a store only while it is unset) and the full side list.
func cmdSyncupDn(args []string) {
	var g globals
	fs := newFlagSet("syncup-dn", &g)
	var revision, extentSize hexUint
	var sides sidePtrList
	fs.Var(&revision, "revision", "request revision")
	fs.Var(&extentSize, "extent-size",
		"DN extent size in bytes, the DN store's cluster size")
	formatted := fs.Bool("formatted", false,
		"formatted — the DN reported its store once; write --formatted, "+
			"never --formatted true")
	trConf := trConfFlags(fs)
	fs.Var(&sides, "side",
		"sp:leg:side, repeatable — the full desired side list")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.SyncupDn(ctx, &pb.SyncupDnRequest{
		ClusterId:       uint64(g.cluster),
		DnId:            uint64(g.dn),
		Revision:        uint64(revision),
		SidePointerList: sides,
		ExtentSize:      uint64(extentSize),
		Formatted:       *formatted,
		NvmeTrConf:      trConf(),
	})
	if err != nil {
		die("SyncupDn failed: %v", err)
	}
	emit(reply)
	g.checkReply(reply.GetAgentReply())
}

// trConfFlags registers the DN's NVMe/TCP listener as --tr-addr and
// --tr-svc-id, and returns the accessor that builds it; the transport is
// always tcp over ipv4. Both empty sends no listener.
func trConfFlags(fs *flag.FlagSet) func() *pb.NvmeTrConf {
	trAddr := fs.String("tr-addr", "", "the listener's address")
	trSvcId := fs.String("tr-svc-id", "", "the listener's port")
	return func() *pb.NvmeTrConf {
		if *trAddr == "" && *trSvcId == "" {
			return nil
		}
		return &pb.NvmeTrConf{
			TrType:  common.NvmeTrTypeTcp,
			AdrFam:  "ipv4",
			TrAddr:  *trAddr,
			TrSvcId: *trSvcId,
		}
	}
}

// cmdSyncupSide sends one side's request: its size in extents, its group,
// the pool's level, the provisioned gate (architecture.md, Side provisioning
// protocol) and the pool's fence. --provisioned defaults to false, which is
// proto3's zero and the value the gateway writes for a brand new side, so
// every steady-state call site passes it; Go's flag package never consumes
// the following argument for a bool, so it is written --provisioned, never
// --provisioned true. The fence {term, host} is sent when either flag is
// given; with neither the request carries none, as while the pool has no
// primary.
func cmdSyncupSide(args []string) {
	var g globals
	fs := newFlagSet("syncup-side", &g)
	sp, leg, side := sidePointerFlags(fs)
	var revision, extCnt, grp, fenceTerm hexUint
	spLevel := fs.String("sp-level", "readwrite", "sp level name")
	provisioned := fs.Bool("provisioned", false,
		"side_conf.provisioned — the CP's export gate; false means "+
			"make the side's lvol only, no leg subsystem")
	fenceHost := fs.String("fence-host", "",
		"side_conf.fence.host_nqn — the one host the leg subsystem admits")
	fs.Var(&revision, "revision", "request revision")
	fs.Var(&extCnt, "ext-cnt", "side size in DN extents")
	fs.Var(&grp, "grp", "group id of the side's leg")
	fs.Var(&fenceTerm, "fence-term", "side_conf.fence.term — the pool's term")
	parseFlags(fs, args)

	level, err := parseSpLevel(*spLevel)
	if err != nil {
		die("%v", err)
	}
	req := &pb.SyncupSideRequest{
		ClusterId:   uint64(g.cluster),
		DnId:        uint64(g.dn),
		SidePointer: sidePointerOf(sp, leg, side),
		Revision:    uint64(revision),
		SideConf: &pb.SyncupSideRequest_SideConf{
			ExtCnt:      uint64(extCnt),
			SpLevel:     level,
			Provisioned: *provisioned,
			GrpId:       uint64(grp),
		},
	}
	if fenceTerm != 0 || *fenceHost != "" {
		req.SideConf.Fence = &pb.Fence{
			Term:    uint64(fenceTerm),
			HostNqn: *fenceHost,
		}
	}

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.SyncupSide(ctx, req)
	if err != nil {
		die("SyncupSide failed: %v", err)
	}
	emit(reply)
	g.checkReply(reply.GetAgentReply())
}

// cmdGetDnInfo and cmdGetSideInfo are info reads: the agent answers from
// memory and starts no read (dnagent.md SH28), so they show the observation
// the last converge or read stored, and the stage that needs the node as it
// is now uses a check command's --fresh instead. --read-io-stats alone makes
// the agent read the node at the call: the disk bdev's counters, into the
// reply's disk_io_stat.
func cmdGetDnInfo(args []string) {
	var g globals
	fs := newFlagSet("get-dn-info", &g)
	readIoStats := fs.Bool("read-io-stats", false,
		"read the disk bdev's counters at the call, into disk_io_stat; "+
			"write --read-io-stats, never --read-io-stats true")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.GetDnInfo(ctx, &pb.GetDnInfoRequest{
		ClusterId:   uint64(g.cluster),
		DnId:        uint64(g.dn),
		ReadIoStats: *readIoStats,
	})
	if err != nil {
		die("GetDnInfo failed: %v", err)
	}
	emit(reply)
	noteStamp("GetDnInfo", reply.GetObsStamp())
	g.checkReply(reply.GetAgentReply())
}

func cmdGetSideInfo(args []string) {
	var g globals
	fs := newFlagSet("get-side-info", &g)
	sp, leg, side := sidePointerFlags(fs)
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()
	ctx, cancel := g.rpcCtx()
	defer cancel()

	reply, err := client.GetSideInfo(ctx, &pb.GetSideInfoRequest{
		ClusterId:   uint64(g.cluster),
		DnId:        uint64(g.dn),
		SidePointer: sidePointerOf(sp, leg, side),
	})
	if err != nil {
		die("GetSideInfo failed: %v", err)
	}
	emit(reply)
	// The observation's age as a human line on **stderr**: stdout stays
	// exactly one protojson line, because every caller parses it with jq.
	noteStamp("GetSideInfo", reply.GetObsStamp())
	g.checkReply(reply.GetAgentReply())
}

// cmdCheckDn sends worker-style rounds on one bidi stream (SH24) and closes
// it. Without --fresh it sends one round, which answers from the agent's
// latest observation and starts a read of the node when none runs (SH25,
// SH29). With --fresh it sends a round every 100 ms, each asking for the info,
// until the reply answers from an observation read after the command began
// with no converge running (fresh.go), all within --timeout; only that reply
// is printed and checked against --expect-code.
func cmdCheckDn(args []string) {
	var g globals
	fs := newFlagSet("check-dn", &g)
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

	stream, err := client.CheckDn(ctx)
	if err != nil {
		die("CheckDn failed: %v", err)
	}
	round := streamRounds(stream, &pb.CheckDnRequest{
		ClusterId: uint64(g.cluster),
		DnId:      uint64(g.dn),
		Revision:  uint64(revision),
		ShowInfo:  *showInfo || *fresh,
		TraceId:   g.traceId,
	})
	g.runCheck(ctx, "CheckDn", round, stream.CloseSend, *fresh)
}

// cmdCheckSide is cmdCheckDn for one side.
func cmdCheckSide(args []string) {
	var g globals
	fs := newFlagSet("check-side", &g)
	sp, leg, side := sidePointerFlags(fs)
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

	stream, err := client.CheckSide(ctx)
	if err != nil {
		die("CheckSide failed: %v", err)
	}
	round := streamRounds(stream, &pb.CheckSideRequest{
		ClusterId:   uint64(g.cluster),
		DnId:        uint64(g.dn),
		SidePointer: sidePointerOf(sp, leg, side),
		Revision:    uint64(revision),
		ShowInfo:    *showInfo || *fresh,
		TraceId:     g.traceId,
	})
	g.runCheck(ctx, "CheckSide", round, stream.CloseSend, *fresh)
}

// sideSampler opens one CheckSide stream for the poller, alive for its whole
// budget of seconds, whose rounds ask for the info every time at revision 0
// — the agent only echoes the revision it stored — under the stage's trace
// id, so the reads they start log under it.
func (g *globals) sideSampler(client pb.DiskNodeAgentClient,
	ptr *pb.SidePointer, seconds, interval float64) (
	*sampler, func()) {
	ctx, cancel := g.ctxFor(seconds)
	stream, err := client.CheckSide(ctx)
	if err != nil {
		cancel()
		die("CheckSide failed: %v", err)
	}
	return &sampler{
		ctx: ctx,
		round: streamRounds(stream, &pb.CheckSideRequest{
			ClusterId:   uint64(g.cluster),
			DnId:        uint64(g.dn),
			SidePointer: ptr,
			ShowInfo:    true,
			TraceId:     g.traceId,
		}),
		interval: time.Duration(interval * float64(time.Second)),
		period:   freshPeriod,
	}, cancel
}

// cmdWaitReady polls the side until it reports its lvol ready (SideInfo.ready:
// the side lvol exists with the requested size, architecture.md, Side
// provisioning protocol). It is the script's stand-in for the sp-worker's
// flip rule: once it returns, the caller re-sends the same SyncupSide at a
// fresh revision with --provisioned. A side's lvol is made inside its
// converge, so the poll samples with check rounds, whose reads report it
// (sampler).
//
// It fails fast on side_info = RES_STATUS_ERROR (a side lvol of another
// shape, a store that is not there): waiting out the whole budget for an
// error row only hides its reason.
func cmdWaitReady(args []string) {
	var g globals
	fs := flag.NewFlagSet("wait-ready", flag.ExitOnError)
	g.bind(fs, false)
	sp, leg, side := sidePointerFlags(fs)
	interval := fs.Float64("interval", 0.5, "seconds between samples")
	limit := fs.Float64("timeout", 120, "seconds to wait for the side's lvol")
	parseFlags(fs, args)

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()

	samples, cancel := g.sideSampler(client,
		sidePointerOf(sp, leg, side), *limit, *interval)
	defer cancel()
	sampleCnt := 0
	for {
		reply, err := samples.next()
		if err != nil {
			if samples.ctx.Err() != nil {
				die("the side's lvol was not ready within %gs (%s)",
					*limit, samples.rule.describe())
			}
			die("CheckSide failed: %v", err)
		}
		if reply.GetAgentReply().GetCode() != 0 {
			die("agent_reply.code = %d (%s)",
				reply.GetAgentReply().GetCode(),
				reply.GetAgentReply().GetDetails())
		}
		info := reply.(*pb.CheckSideReply).GetSideInfo()
		sampleCnt++
		if row := info.GetSideInfo(); row.GetStatus() ==
			pb.ResStatus_RES_STATUS_ERROR {
			die("side_info is ERROR (%s)", row.GetDetails())
		}
		if info.GetReady() {
			out, _ := json.Marshal(map[string]any{
				"ready":   true,
				"samples": sampleCnt,
			})
			fmt.Println(string(out))
			return
		}
	}
}

// cmdWaitExport polls the side until its leg subsystem stands: export_info
// OK in a reply whose code is --expect-code and, with --fence-term, the
// pool's fence on the node confirmed at that term for --fence-host (FenceInfo:
// every other host off the pool's leg subsystems on the node, their
// controllers gone, the host admitted). It prints the reply it stops at, so
// the caller reads its other fields, the stamp's data_plane_restarted among
// them. It samples with check rounds, as wait-ready does: only a round
// starts a read of the node, and a read is what sees a restart of the node's
// dnv_tgt and wakes the agent's rebuild (dataplane.md, Checks at connect), so
// the poll also drives that rebuild while it waits.
//
// A reply of another code, an export row that is not OK and a fence that is
// not yet confirmed are waited out: a node whose dnv_tgt is restarting
// answers with error rows until its objects stand again. --fail-on-error
// fails at the first export row in RES_STATUS_ERROR instead, for a stage
// that expects no error on the way. An unknown side fails at once.
func cmdWaitExport(args []string) {
	var g globals
	fs := flag.NewFlagSet("wait-export", flag.ExitOnError)
	g.bind(fs, false)
	sp, leg, side := sidePointerFlags(fs)
	var fenceTerm hexUint
	fs.Var(&fenceTerm, "fence-term",
		"the term the pool's fence must be confirmed at; 0 asks for no fence")
	fenceHost := fs.String("fence-host", "",
		"the host NQN the confirmed fence must name, with --fence-term")
	failOnError := fs.Bool("fail-on-error", false,
		"fail at the first export row in RES_STATUS_ERROR")
	interval := fs.Float64("interval", 0.5, "seconds between samples")
	limit := fs.Float64("timeout", 120,
		"seconds to wait for the side's export")
	parseFlags(fs, args)

	want := exportWant{code: uint32(g.expectCode),
		fenceTerm: uint64(fenceTerm), fenceHost: *fenceHost}
	if err := want.check(); err != nil {
		die("%v", err)
	}
	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()

	samples, cancel := g.sideSampler(client,
		sidePointerOf(sp, leg, side), *limit, *interval)
	defer cancel()
	why := "no sample yet"
	for {
		reply, err := samples.next()
		if err != nil {
			if samples.ctx.Err() != nil {
				die("the side's export did not stand within %gs: %s (%s)",
					*limit, why, samples.rule.describe())
			}
			die("CheckSide failed: %v", err)
		}
		r := reply.(*pb.CheckSideReply)
		if r.GetAgentReply().GetCode() == common.ReplyCodeUnknownObject {
			emit(r)
			die("the agent holds no such side: %s",
				r.GetAgentReply().GetDetails())
		}
		row := r.GetSideInfo().GetExportInfo()
		if *failOnError && row.GetStatus() == pb.ResStatus_RES_STATUS_ERROR {
			emit(r)
			die("export_info is ERROR (%s)", row.GetDetails())
		}
		var done bool
		done, why = want.judge(r)
		if done {
			emit(r)
			return
		}
	}
}

// exportWant is what wait-export waits for: the reply code, and the fence's
// term and host, a term of 0 asking for no fence.
type exportWant struct {
	code      uint32
	fenceTerm uint64
	fenceHost string
}

// check refuses a want that cannot be met: a fence host with no term, or a
// term with no host.
func (w exportWant) check() error {
	if (w.fenceTerm == 0) != (w.fenceHost == "") {
		return fmt.Errorf("--fence-term and --fence-host go together")
	}
	return nil
}

// judge says whether one sample shows the export standing, and if not, why,
// for the message of a poll that ends without it.
func (w exportWant) judge(reply *pb.CheckSideReply) (bool, string) {
	if code := reply.GetAgentReply().GetCode(); code != w.code {
		return false, fmt.Sprintf("agent_reply.code = %d (%s), want %d", code,
			reply.GetAgentReply().GetDetails(), w.code)
	}
	row := reply.GetSideInfo().GetExportInfo()
	if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
		return false, fmt.Sprintf("export_info is %s (%s)", row.GetStatus(),
			row.GetDetails())
	}
	if w.fenceTerm == 0 {
		return true, ""
	}
	fence := reply.GetSideInfo().GetFence()
	if fence.GetTerm() != w.fenceTerm || fence.GetHostNqn() != w.fenceHost ||
		!fence.GetConfirmed() {
		return false, fmt.Sprintf("the fence is {term %d, host %q, "+
			"confirmed %v}, want {term %d, host %q, confirmed true}",
			fence.GetTerm(), fence.GetHostNqn(), fence.GetConfirmed(),
			w.fenceTerm, w.fenceHost)
	}
	return true, ""
}

// cmdNsId prints the deterministic identity of a leg's subsystem on its DN:
// its NQN, its serial and its namespace's uuid and nguid (architecture.md,
// Naming).
func cmdNsId(args []string) {
	var g globals
	fs := newFlagSet("ns-id", &g)
	sp, leg, _ := sidePointerFlags(fs)
	parseFlags(fs, args)

	uuid, nguid := common.DnNsIdentity(
		uint64(g.cluster), uint64(*sp), uint64(*leg))
	nqn := common.NewNameFmt(common.DefaultLocalStorPrefix).LegNqn(
		uint64(g.cluster), uint64(*sp), uint64(*leg))
	out, err := json.Marshal(map[string]string{
		"nqn":    nqn,
		"uuid":   uuid,
		"nguid":  nguid,
		"serial": common.NvmeSerial(uint64(*leg)),
	})
	if err != nil {
		die("%v", err)
	}
	fmt.Println(string(out))
}

// cmdHostNqn prints the host NQN a cntlr attaches its pool's legs by while
// it serves a term (dataplane.md, Names of SPDK objects: one per cntlr and
// term), which is the host a SyncupSide's fence names, and the NVMe host id
// a kernel host's nvme connect passes with it (cmdHostId).
func cmdHostNqn(args []string) {
	var g globals
	fs := newFlagSet("host-nqn", &g)
	var sp, cntlr, term hexUint
	fs.Var(&sp, "sp", "storage pool id")
	fs.Var(&cntlr, "cntlr", "cntlr id")
	fs.Var(&term, "term", "the pool's term the cntlr serves, never 0")
	parseFlags(fs, args)

	nqn, err := cntlrHostNqn(uint64(g.cluster), uint64(sp), uint64(cntlr),
		uint64(term))
	if err != nil {
		die("%v", err)
	}
	out, err := json.Marshal(map[string]string{
		"host_nqn": nqn,
		"host_id":  common.NvmeHostId(nqn),
	})
	if err != nil {
		die("%v", err)
	}
	fmt.Println(string(out))
}

// cntlrHostNqn is the cntlr's host NQN at term, refused at term 0, which no
// fence carries.
func cntlrHostNqn(clusterId, spId, cntlrId, term uint64) (string, error) {
	if term == 0 {
		return "", fmt.Errorf("--term is required: a cntlr serves a " +
			"term from 1 on")
	}
	return common.NewNameFmt(common.DefaultLocalStorPrefix).CntlrHostNqn(
		clusterId, spId, cntlrId, term), nil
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
