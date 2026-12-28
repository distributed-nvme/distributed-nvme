package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// cntlrOverrides are syncup-cntlr's flags that make a pool's record one
// cntlr's request, as the sp worker builds it for that cntlr: the cntlr's
// pointer, slot and listener, its role, the pool's term, the request's
// revision and level, a standby's release, and a primary's relayed
// confirmations. A flag that is not given leaves the file's field as it is.
type cntlrOverrides struct {
	set             map[string]bool
	sp, cntlr       hexUint
	slot            uint
	trAddr, trSvcId string
	role            string
	term, revision  hexUint
	release         string
	level           string
	fenceLegs       idList
	fenceTerm       hexUint
	fenceHost       string
	resendFor       float64
	sentPath        string
	reqPath         string
	clusterId, cnId uint64
	addrPort        string
}

// bind registers the overrides on fs.
func (o *cntlrOverrides) bind(fs *flag.FlagSet) {
	fs.StringVar(&o.reqPath, "req", "",
		"path to the pool's record or a whole SyncupCntlrRequest, as "+
			"protojson (required)")
	fs.Var(&o.sp, "sp", "storage pool id of the cntlr pointer")
	fs.Var(&o.cntlr, "cntlr", "cntlr id of the cntlr pointer")
	fs.UintVar(&o.slot, "slot", 0, "the cntlr's cntlid slot")
	fs.StringVar(&o.trAddr, "tr-addr", "",
		"the cntlr's host-facing listener address (with --tr-svc-id)")
	fs.StringVar(&o.trSvcId, "tr-svc-id", "",
		"the cntlr's host-facing listener port (with --tr-addr)")
	fs.StringVar(&o.role, "role", "", "primary or standby")
	fs.Var(&o.term, "term",
		"the pool's term: the primary_revision of its current primary")
	fs.Var(&o.revision, "revision", "the request's revision")
	fs.StringVar(&o.release, "release", "",
		"a standby's release in a planned handover: none, hold or flip")
	fs.StringVar(&o.level, "sp-level", "", "the pool's level name")
	fs.Var(&o.fenceLegs, "fence-legs",
		"a primary's legs whose sides confirmed the fence, comma-separated "+
			"(empty: none); each is relayed as {--fence-term, --fence-host}")
	fs.Var(&o.fenceTerm, "fence-term",
		"the term the sides reported their fence confirmed at")
	fs.StringVar(&o.fenceHost, "fence-host", "",
		"the host NQN the sides reported their fence confirmed for")
	fs.Float64Var(&o.resendFor, "resend-for", 0,
		"seconds to send the request again, every second, while the "+
			"agent answers that removals are left (code 4), as the worker "+
			"does")
	fs.StringVar(&o.sentPath, "sent", "",
		"write the request as sent to this path, one line of JSON")
}

// releaseModes are the --release words.
var releaseModes = map[string]pb.ReleaseMode{
	"none": pb.ReleaseMode_RELEASE_MODE_NONE,
	"hold": pb.ReleaseMode_RELEASE_MODE_HOLD,
	"flip": pb.ReleaseMode_RELEASE_MODE_FLIP,
}

// requestLegs are the ids of every leg a request names: its groups' legs,
// its repairs' new legs and its migrations' new legs.
func requestLegs(req *pb.SyncupCntlrRequest) map[uint64]bool {
	out := map[uint64]bool{}
	for _, slice := range req.GetIdToSlice() {
		for _, list := range [][]*pb.Group{slice.GetMetaGrpList(),
			slice.GetDataGrpList()} {
			for _, g := range list {
				for _, l := range g.GetLegList() {
					out[l.GetLegId()] = true
				}
			}
		}
	}
	for _, r := range req.GetNameToRepair() {
		for _, l := range r.GetNewLegList() {
			out[l.GetLegId()] = true
		}
	}
	for _, m := range req.GetNameToMigration() {
		if id := m.GetNewLeg().GetLegId(); id != 0 {
			out[id] = true
		}
	}
	return out
}

// overrideFlags are the flags that make a record a cntlr's request; with
// none of them given, the file is a whole request and goes as it is.
var overrideFlags = []string{"sp", "cntlr", "slot", "tr-addr", "tr-svc-id",
	"role", "term", "revision", "release", "sp-level", "fence-legs",
	"fence-term", "fence-host"}

// anyOverride says whether a flag of overrideFlags is given.
func (o *cntlrOverrides) anyOverride() bool {
	for _, name := range overrideFlags {
		if o.set[name] {
			return true
		}
	}
	return false
}

// applyCntlr makes req the request of the cntlr o names on the CN of the
// globals: the file's cluster_id and cn_id, when set, must be the globals'
// (which catches a file aimed at the wrong node), and are the globals'
// otherwise. With no override given (anyOverride) the request is otherwise
// sent as the file holds it. Else every override given replaces its field,
// a cntlr record the file lacks is made, with the agent's endpoint as its
// addr_port, and a primary's record carries the term as its
// primary_revision; the request must name its cntlr and a term, a release
// is a standby's and relayed confirmations a primary's: either on the other
// role is refused, as is a confirmation of a leg the request does not name.
func applyCntlr(req *pb.SyncupCntlrRequest, o *cntlrOverrides) error {
	switch req.GetClusterId() {
	case 0:
		req.ClusterId = o.clusterId
	case o.clusterId:
	default:
		return fmt.Errorf("cluster_id is %#x, want %#x", req.GetClusterId(),
			o.clusterId)
	}
	switch req.GetCnId() {
	case 0:
		req.CnId = o.cnId
	case o.cnId:
	default:
		return fmt.Errorf("cn_id is %#x, want %#x", req.GetCnId(), o.cnId)
	}
	if !o.anyOverride() {
		return nil
	}
	if req.CntlrPointer == nil {
		req.CntlrPointer = &pb.CntlrPointer{}
	}
	ptr := req.CntlrPointer
	for _, id := range []struct {
		name  string
		field *uint64
		value uint64
	}{
		{"sp", &ptr.SpId, uint64(o.sp)},
		{"cntlr", &ptr.CntlrId, uint64(o.cntlr)},
	} {
		if !o.set[id.name] {
			continue
		}
		if *id.field != 0 && *id.field != id.value {
			return fmt.Errorf("the request's %s id is %#x, --%s %#x",
				id.name, *id.field, id.name, id.value)
		}
		*id.field = id.value
	}
	if ptr.GetSpId() == 0 || ptr.GetCntlrId() == 0 {
		return fmt.Errorf("the request names no cntlr: give --sp and --cntlr")
	}
	if req.Cntlr == nil {
		req.Cntlr = &pb.Cntlr{AddrPort: o.addrPort}
	}
	c := req.Cntlr
	if o.set["slot"] {
		c.CntlidSlot = uint32(o.slot)
	}
	if o.set["tr-addr"] || o.set["tr-svc-id"] {
		if o.trAddr == "" || o.trSvcId == "" {
			return fmt.Errorf("--tr-addr and --tr-svc-id go together")
		}
		c.NvmeTrConf = &pb.NvmeTrConf{
			TrType:  common.NvmeTrTypeTcp,
			AdrFam:  "ipv4",
			TrAddr:  o.trAddr,
			TrSvcId: o.trSvcId,
		}
	}
	if o.set["role"] {
		switch o.role {
		case "primary":
			c.Primary = true
		case "standby":
			c.Primary = false
		default:
			return fmt.Errorf("--role %q: want primary or standby", o.role)
		}
	}
	if o.set["term"] {
		req.Term = uint64(o.term)
	}
	if o.set["role"] || o.set["term"] {
		if c.GetPrimary() {
			c.PrimaryRevision = req.GetTerm()
		} else {
			c.PrimaryRevision = 0
		}
	}
	if o.set["revision"] {
		req.Revision = uint64(o.revision)
	}
	if o.set["sp-level"] {
		level, err := parseSpLevel(o.level)
		if err != nil {
			return err
		}
		req.SpLevel = level
	}
	if o.set["release"] {
		mode, ok := releaseModes[o.release]
		if !ok {
			return fmt.Errorf("--release %q: want none, hold or flip",
				o.release)
		}
		req.Release = mode
	}
	if c.GetPrimary() && req.GetRelease() != pb.ReleaseMode_RELEASE_MODE_NONE {
		return fmt.Errorf("a release in %s is a standby's, and the request "+
			"is a primary's", req.GetRelease())
	}
	if o.set["fence-legs"] {
		req.LegIdToFence = nil
		if len(o.fenceLegs) > 0 {
			if !c.GetPrimary() {
				return fmt.Errorf("relayed confirmations are a primary's, " +
					"and the request is a standby's")
			}
			if o.fenceTerm == 0 || o.fenceHost == "" {
				return fmt.Errorf("--fence-legs needs --fence-term and " +
					"--fence-host: what the sides reported")
			}
			legs := requestLegs(req)
			req.LegIdToFence = map[uint64]*pb.Fence{}
			for _, id := range o.fenceLegs {
				if !legs[id] {
					return fmt.Errorf("--fence-legs: the request names no "+
						"leg %#x", id)
				}
				req.LegIdToFence[id] = &pb.Fence{Term: uint64(o.fenceTerm),
					HostNqn: o.fenceHost}
			}
		}
	} else if o.set["fence-term"] || o.set["fence-host"] {
		return fmt.Errorf("--fence-term and --fence-host go with --fence-legs")
	}
	if req.GetTerm() == 0 {
		return fmt.Errorf("the request carries no term: give --term")
	}
	return nil
}

// cmdSyncupCntlr sends one cntlr its SyncupCntlr: the request file (a
// pool's record that pool-req wrote, or a whole request), made that cntlr's
// by the overrides (applyCntlr). The message is far too deep for flags, so
// the file holds the pool and the flags what the worker changes from one
// send to the next. With --resend-for it sends the same request again,
// every second, while the agent answers that removals are left (the
// verdict's code 4, which the worker answers by sending again), and prints
// the last reply.
func cmdSyncupCntlr(args []string) {
	var g globals
	fs := newFlagSet("syncup-cntlr", &g)
	var o cntlrOverrides
	o.bind(fs)
	parseFlags(fs, args)
	o.set = flagsSet(fs)
	o.clusterId, o.cnId, o.addrPort = uint64(g.cluster), uint64(g.cn), g.addr

	if o.reqPath == "" {
		die("--req is required")
	}
	req, err := readRequest(o.reqPath)
	if err != nil {
		die("--req: %v", err)
	}
	if err := applyCntlr(req, &o); err != nil {
		die("--req %s: %v", o.reqPath, err)
	}
	if o.sentPath != "" {
		if err := writeMessage(o.sentPath, req); err != nil {
			die("--sent: %v", err)
		}
	}

	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()

	deadline := time.Now().Add(time.Duration(o.resendFor * float64(time.Second)))
	for attempt := 1; ; attempt++ {
		ctx, cancel := g.rpcCtx()
		reply, err := client.SyncupCntlr(ctx, req)
		cancel()
		if err != nil {
			die("SyncupCntlr failed: %v", err)
		}
		code := reply.GetAgentReply().GetCode()
		if code == common.ReplyCodeLeftover && time.Now().Before(deadline) {
			fmt.Fprintf(os.Stderr, "cnagentctl: SyncupCntlr attempt %d: "+
				"code %d (%s); sending again\n", attempt, code,
				oneLine(reply.GetAgentReply().GetDetails()))
			time.Sleep(time.Second)
			continue
		}
		emit(reply)
		g.checkReply(reply.GetAgentReply())
		return
	}
}

// oneLine is text on one line, for a note on stderr.
func oneLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
