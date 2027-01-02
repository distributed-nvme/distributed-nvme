package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is the package's one etcd server (dnv-worker.md MD9, EU7), the one
// in-process fake agent (gateway.md AG1 to AG4), and the handful of helpers
// every other gateway/*_test.go builds its fixture out of. Nothing here tests a
// handler beyond what it takes to prove the fixture itself is sound.
//
// The etcd half is the shape of model/etcdenv_test.go copied verbatim,
// deliberately duplicated rather than factored into a package of its own
// (MD9/EU7): it is a test fixture, and a shared one would put a third package
// between gateway and etcdutil for no gain. Everything goes through etcdutil,
// so the gateway's tests import no etcd client either (layout.md, Dependency
// rules).
//
// CONTRACT for the rest of the package — these names and signatures are what
// the other test files are written against:
//
//	newTestClient(t) *etcdutil.Client
//	newTestServer(t) *Server
//	testCid(t) uint64
//	mustPut(t, cli, key, msg)
//	mustCluster(t, s, name) uint64
//	testStoredClusterConf(epoch, extentSize, clusterSize) *pb.ClusterConf
//	mustDn(t, s, cluster, addr, loc, size) uint64
//	mustCn(t, s, cluster, addr, loc, size) uint64
//	dnTok(t, s, cluster, addrPort) uint64
//	cnTok(t, s, cluster, addrPort) uint64
//	wantCode(t, err, code, label)
//	fakeAddrPort(t, name) string
//	startFakeAgent(t, addrPort, size) *fakeAgent
//
// One rule the signatures do not show: `addr` is a real dial target, because
// CreateDiskNode/CreateControllerNode reach the agent at exactly the
// `addr_port` they store (AG1), and every later RPC addresses the node by that
// same string. Callers therefore take it from fakeAddrPort(t, name) — a unix
// socket, so there is no port to race over and no listener to leak — and never
// from a made-up "dn-a:9000".
//
// This file OWNS the fake agent (fakeAgent, startFakeAgent): mustDn/mustCn are
// part of the contract above and cannot start one they do not define.

// ---------------------------------------------------------------------------
// A real etcd server, shared by every test that needs one (MD9, EU7)
// ---------------------------------------------------------------------------

// testEndpoint is the client address of the etcd TestMain starts before any
// test runs.
var testEndpoint string

// findEtcdBin returns the etcd binary ETCD_BIN names, or the one on PATH when
// ETCD_BIN is empty or unset. When ETCD_BIN names no readable file, or is
// empty with no etcd on PATH, it exits the test binary with failure before any
// test runs: a run that skipped the etcd-backed tests would print ok while
// testing nothing (dnv-worker.md EU7).
func findEtcdBin() string {
	if bin := os.Getenv("ETCD_BIN"); bin != "" {
		info, err := os.Stat(bin)
		if err != nil || info.IsDir() {
			fmt.Fprintf(
				os.Stderr,
				"ETCD_BIN=%q is not a readable file\n",
				bin,
			)
			os.Exit(1)
		}
		return bin
	}
	bin, err := exec.LookPath("etcd")
	if err != nil {
		fmt.Fprintln(os.Stderr, noEtcdMsg)
		os.Exit(1)
	}
	return bin
}

// noEtcdMsg is what a test binary prints when it finds no etcd binary.
const noEtcdMsg = "no etcd binary: set ETCD_BIN or put etcd on PATH; " +
	"`make test` also finds the one `make fetch-etcd` fetches into " +
	"integtest/bin/cache"

// freePort returns a currently free localhost port.
func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

// etcdDirPrefix starts the name of every data directory startEtcd makes in
// the temporary directory, and the pid of the test binary follows it, so
// that reclaimEtcdDirs can tell the directory of a binary that died from one
// of a binary that runs.
const etcdDirPrefix = "dnv-gateway-"

// etcdStartTries is how many etcds startEtcd starts before it gives up.
const etcdStartTries = 3

// etcdStderrCap is how much of what etcd writes to its standard error a
// start keeps for its error.
const etcdStderrCap = 8 << 10

// startEtcd runs a single-node etcd on free localhost ports with a temporary
// data dir and waits until it serves. A port is free when freePort picks it
// and taken only when etcd binds it, so another process can take it in
// between. An etcd that cannot bind its ports exits at start, before it
// writes its WAL; that start then fails, instead of handing back an endpoint
// another process's etcd serves, and startEtcd starts another, up to
// etcdStartTries in all.
func startEtcd(bin string) (string, func(), error) {
	var errs []error
	for range etcdStartTries {
		endpoint, stop, err := startEtcdOnce(bin)
		if err == nil {
			return endpoint, stop, nil
		}
		errs = append(errs, err)
	}
	return "", nil, errors.Join(errs...)
}

// startEtcdOnce is one start of startEtcd.
func startEtcdOnce(bin string) (string, func(), error) {
	dir, err := os.MkdirTemp(
		"", fmt.Sprintf("%s%d-", etcdDirPrefix, os.Getpid()),
	)
	if err != nil {
		return "", nil, err
	}
	cleanupDir := func() { os.RemoveAll(dir) }
	clientPort, err := freePort()
	if err != nil {
		cleanupDir()
		return "", nil, err
	}
	peerPort, err := freePort()
	if err != nil {
		cleanupDir()
		return "", nil, err
	}
	clientUrl := fmt.Sprintf("http://127.0.0.1:%d", clientPort)
	peerUrl := fmt.Sprintf("http://127.0.0.1:%d", peerPort)
	name := "dnv-gateway-test"
	cmd := exec.Command(
		bin,
		"--name", name,
		"--data-dir", filepath.Join(dir, "data"),
		"--listen-client-urls", clientUrl,
		"--advertise-client-urls", clientUrl,
		"--listen-peer-urls", peerUrl,
		"--initial-advertise-peer-urls", peerUrl,
		"--initial-cluster", name+"="+peerUrl,
		"--initial-cluster-token", name,
		// The deployment requirement of gateway.md, Constants this
		// document owns, not a tuning knob: CreateStoragePool's maximum
		// shape — the transaction the number is SIZED by — the sp drain's
		// D2 batch (SPD13) and repair batch (SPD15), a created-flip
		// transaction of MaxFlipCreatedPerTxn tds (RW19) and the cntlr
		// transactions that bump the pools linked to theirs (GW21) all
		// exceed etcd's default cap
		// (gateway/txnbudget_test.go derives their compare counts), so a
		// test etcd without the flag would fail transactions the deployment
		// runs fine; the clone drain's batches fit the default. COMMITTED
		// against a real etcd are the create, in this package's
		// TestCreateStoragePoolAtTheCeiling, the sp batches, in model's
		// TestDrainSpSliceAtTheCeiling and TestDrainSpRepairsAtTheCeiling,
		// the created flip, in model's TestFlipCreatedAtTheTdCeiling, and the
		// cntlr replacement, in model's TestReplaceCntlrAtTheCeiling.
		"--max-txn-ops", strconv.Itoa(common.EtcdMaxTxnOps),
		// The request-size requirement of dnv-worker.md, Constants this
		// document owns, passed for the same reason: the server's own
		// default is below the provisioned flip over every slice of a pool
		// at the widest shape, which model's
		// TestFlipProvisionedAtTheSliceCeiling commits.
		"--max-request-bytes", strconv.Itoa(common.EtcdMaxRequestBytes),
		"--log-level", "error",
		"--log-outputs", "stderr",
	)
	// etcd's output reaches no stream of the test binary: its standard
	// output goes nowhere, and its standard error only into the error of a
	// start that fails.
	stderr := &etcdStderr{}
	cmd.Stderr = stderr
	// The kernel kills etcd when the test binary dies, however it dies: a
	// kill, the panic of the test timeout or a lost pipe, none of which runs
	// a cleanup. It sends the signal when the thread that started etcd
	// exits; the Go runtime ends a thread only when a goroutine locked to it
	// exits without unlocking it, and no goroutine of this binary does, so
	// that thread lives as long as the binary.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		cleanupDir()
		return "", nil, err
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	stop := func() {
		_ = cmd.Process.Kill()
		<-exited
		cleanupDir()
	}
	endpoint := fmt.Sprintf("127.0.0.1:%d", clientPort)
	if err := waitForEtcd(endpoint, exited); err != nil {
		stop()
		return "", nil, stderr.wrap(err)
	}
	// The endpoint answers. It is this etcd's only if this etcd bound both its
	// ports, which it has once it wrote its WAL and while it still runs.
	_, err = os.Stat(filepath.Join(dir, "data", "member", "wal"))
	select {
	case <-exited:
		err = errors.New("it exited")
	default:
	}
	if err != nil {
		stop()
		return "", nil, stderr.wrap(fmt.Errorf(
			"etcd at %s is not the one started: %w", endpoint, err))
	}
	return endpoint, stop, nil
}

// waitForEtcd polls the server until one point read succeeds, and gives up
// once the etcd process has exited.
func waitForEtcd(endpoint string, exited <-chan struct{}) error {
	cli, err := etcdutil.New(
		context.Background(),
		[]string{endpoint},
		time.Second,
	)
	if err != nil {
		return err
	}
	defer cli.Close()
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return errors.New("etcd exited before it served")
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, lastErr = cli.Get(ctx, "dnv-gateway-probe", &pb.SpName{})
		cancel()
		if lastErr == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("etcd did not come up: %w", lastErr)
}

// etcdStderr keeps the first etcdStderrCap bytes etcd writes to its standard
// error. It takes every write whole, so etcd never sees a write to its
// standard error fail.
type etcdStderr struct {
	mu  sync.Mutex
	buf []byte
}

func (s *etcdStderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if room := etcdStderrCap - len(s.buf); room > 0 {
		s.buf = append(s.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// wrap returns err with what etcd wrote to its standard error, if anything.
func (s *etcdStderr) wrap(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) == 0 {
		return err
	}
	return fmt.Errorf("%w (etcd stderr: %q)", err, s.buf)
}

// reclaimEtcdDirs removes the data directories startEtcd made for a test
// binary that no longer runs: a binary that was killed, or whose test timed
// out, removes none of its own. The pid in a directory's name says whose it
// is; the directories of a binary that runs, this one's or a sibling's, stay,
// and so does every name of another shape.
func reclaimEtcdDirs() {
	tmp := os.TempDir()
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return
	}
	for _, entry := range entries {
		rest, ok := strings.CutPrefix(entry.Name(), etcdDirPrefix)
		if !ok || !entry.IsDir() {
			continue
		}
		pidText, _, ok := strings.Cut(rest, "-")
		if !ok {
			continue
		}
		pid, err := strconv.Atoi(pidText)
		if err != nil || pid <= 0 || pidRuns(pid) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(tmp, entry.Name()))
	}
}

// pidRuns reports whether a process with the pid exists: every answer of the
// kernel but "no such process", a refusal included, counts as one.
func pidRuns(pid int) bool {
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// testSockDir is the directory fakeAddrPort puts its unix sockets in, made by
// TestMain so that every socket of the run dies with the run. It is short on
// purpose: a unix socket path is capped at ~104 bytes by the kernel and an
// addr_port at common.MaxStrSize (64) by architecture.md, Common validation,
// and both caps apply to the whole "unix://" target the gateway dials.
var testSockDir string

func TestMain(m *testing.M) {
	// The interceptor chains log every RPC and etcdutil every call (LG1;
	// log.md, etcd). The tests assert behavior, not logs, so the records go
	// nowhere and keep the test output readable.
	slog.SetDefault(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if os.Getenv(etcdChildEnv) == "1" {
		runEtcdChild()
	}
	// findEtcdBin first, because a run without a usable binary exits before
	// anything else exists and must not leave a socket dir behind.
	bin := findEtcdBin()
	reclaimEtcdDirs()
	dir, err := os.MkdirTemp("", "dnv-gw-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot make a socket dir: %v\n", err)
		os.Exit(1)
	}
	testSockDir = dir
	endpoint, stop, err := startEtcd(bin)
	if err != nil {
		os.RemoveAll(dir)
		fmt.Fprintf(os.Stderr, "cannot start etcd: %v\n", err)
		os.Exit(1)
	}
	testEndpoint = endpoint
	code := m.Run()
	stop()
	os.RemoveAll(dir)
	os.Exit(code)
}

// newTestClient returns a Client against the shared etcd (EU7).
func newTestClient(t *testing.T) *etcdutil.Client {
	t.Helper()
	cli, err := etcdutil.New(
		context.Background(),
		[]string{testEndpoint},
		time.Second,
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := cli.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return cli
}

// testCid gives each test its own cluster id, so that the shared etcd needs no
// cleanup between tests: two clusters never share a key (architecture.md,
// cluster_id derivation). It is for tests that write keys of architecture.md,
// etcd data model, directly; a test that goes through CreateCluster
// gets the same isolation from a per-test cluster NAME, because the handler
// folds a fresh creation_epoch into the id it mints.
func testCid(t *testing.T) uint64 {
	t.Helper()
	// The creation epoch is a per-invocation counter, not 0: ClusterId folds
	// it in (architecture.md, cluster_id derivation), so every call — including
	// the second and third iteration of the same test under `go test -count=3`,
	// and two tests running in parallel — gets its own key space.
	return model.ClusterId(t.Name(), testCidSeq.Add(1))
}

// testCidSeq numbers the key spaces testCid hands out; testSeq numbers
// everything else this file has to keep unique across a whole run.
var (
	testCidSeq atomic.Uint64
	testSeq    atomic.Uint64
)

// mustPut writes one message or fails the test.
func mustPut(
	t *testing.T,
	cli *etcdutil.Client,
	key string,
	msg proto.Message,
) {
	t.Helper()
	if err := cli.Put(context.Background(), key, msg); err != nil {
		t.Fatalf("Put %s: %v", key, err)
	}
}

// ---------------------------------------------------------------------------
// The in-process agent (AG1 to AG4)
// ---------------------------------------------------------------------------
//
// One fake serves BOTH generated agent services on one listener, because the
// two halves of the gateway's agent surface (AG1/AG2) are configured and
// asserted the same way and a test that needs a DN and a CN should not need
// two vocabularies. Only the methods the gateway actually calls are
// overridden; anything else stays UNIMPLEMENTED, so an RPC that reaches for a
// call it is not supposed to make fails loudly instead of getting a zero
// value.

// fakeAgent is one fake node: the knobs a test turns and the record of what
// the gateway asked it. Every field is behind mu because the gateway dials it
// over a real connection and the handler goroutine is not the test's (-race
// would see the write otherwise).
type fakeAgent struct {
	// AddrPort is the target the gateway dials, i.e. the addr_port the node
	// is registered under.
	AddrPort string

	mu   sync.Mutex
	size uint64
	// hostName is the machine name both size calls report, which a node
	// created with no location takes as its location (architecture.md, Disk
	// nodes). It starts as AddrPort, so every fixture node created with no
	// location keeps a location of its own; a test sets another with
	// setHostName.
	hostName string
	fail     error
	block    chan struct{}
	// blockOn, when set, limits block to the one method it names, so a test
	// can hold an info read while the same node answers its size calls.
	blockOn   string
	calls     []string
	traceIds  []string
	dnInfo    *pb.DnInfo
	sideInfo  *pb.SideInfo
	cnInfo    *pb.CnInfo
	cntlrInfo *pb.CntlrInfo
	// cntlrInfoReqs is every GetCntlrInfo request, in call order, so a test
	// can check which cntlr the gateway asked about.
	cntlrInfoReqs []*pb.GetCntlrInfoRequest
	// cntlrReply is the AgentReply every GetCntlrInfo reply carries, nil for
	// none, which reads as code OK: the ReplyCodeUnknownObject refusal of an
	// agent that does not hold the cntlr is one a test installs.
	cntlrReply *pb.AgentReply
	// cntlrRevision is the revision every GetCntlrInfo reply carries,
	// fakeAgentRevision while zero.
	cntlrRevision uint64
	// sideReply is the AgentReply every GetSideInfo reply carries, nil for
	// none, as cntlrReply is GetCntlrInfo's.
	sideReply *pb.AgentReply
	// stamp is the ObsStamp every *Info reply carries: the agent answers
	// from its latest observation (architecture.md, Live-state reporting),
	// and every Inspect* reply passes the stamp on with its age.
	stamp *pb.ObsStamp
	// inspectGrp is the reply every InspectGrp call gets, but for a group
	// inspectGrpBy holds a reply of its own for, and inspectReqs every
	// InspectGrp request, in call order.
	inspectGrp   *pb.InspectGrpReply
	inspectGrpBy map[uint64]*pb.InspectGrpReply
	inspectReqs  []*pb.InspectGrpRequest
	// nodeReply and nodeRevision are the AgentReply and the revision the
	// node's own info reads (GetDnInfo, GetCnInfo) carry: nil, which reads
	// as code OK, and fakeAgentRevision until a test sets others
	// (setNodeAnswer), and dnInfoReqs and cnInfoReqs every request of the
	// two, in call order. A node delete holds the answer to the node's
	// stored revision (architecture.md, Disk nodes).
	nodeReply    *pb.AgentReply
	nodeRevision uint64
	dnInfoReqs   []*pb.GetDnInfoRequest
	cnInfoReqs   []*pb.GetCnInfoRequest
	// cnStore is the reply every GetCnStore call gets, an unknown-object
	// answer while nil, and cnStoreReqs every GetCnStore request, in call
	// order (the restore check, architecture.md, Controller nodes).
	cnStore     *pb.GetCnStoreReply
	cnStoreReqs []*pb.GetCnStoreRequest
}

// enter is what every fake method runs first: it records the call and the T3
// trace id the gateway's client interceptor forwarded, then applies the two
// failure knobs. The block knob returns the ctx error rather than nil, which
// is what a real hung agent looks like once the caller's
// DefaultGatewayAgentTimeout budget expires (AG3).
func (f *fakeAgent) enter(ctx context.Context, method string) error {
	f.mu.Lock()
	f.calls = append(f.calls, method)
	traceId, _ := common.TraceIdFromCtx(ctx)
	f.traceIds = append(f.traceIds, traceId)
	fail, block := f.fail, f.block
	if f.blockOn != "" && f.blockOn != method {
		block = nil
	}
	f.mu.Unlock()
	if fail != nil {
		return fail
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// setFail makes every method answer err, which is how a test drives AG3's
// "non-OK status" arm without killing the listener.
func (f *fakeAgent) setFail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = err
}

// setHostName fixes the host name both size calls report from now on.
func (f *fakeAgent) setHostName(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hostName = name
}

// setBlock makes every method hang until the returned func is called or the
// caller's deadline expires — the agent timeout path (AG2, AG3). The unblock
// func is idempotent so a test can defer it and still call it explicitly.
func (f *fakeAgent) setBlock() func() {
	block := make(chan struct{})
	f.mu.Lock()
	f.block = block
	f.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(block) }) }
}

// setBlockOn is setBlock for the one method named: every other method
// answers as before.
func (f *fakeAgent) setBlockOn(method string) func() {
	unblock := f.setBlock()
	f.mu.Lock()
	f.blockOn = method
	f.mu.Unlock()
	return unblock
}

// setNodeAnswer installs the AgentReply (nil reads as code OK) and the
// revision the node's info reads carry from now on.
func (f *fakeAgent) setNodeAnswer(reply *pb.AgentReply, revision uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodeReply = reply
	f.nodeRevision = revision
}

// setCnStore installs the reply the GetCnStore calls get from now on.
func (f *fakeAgent) setCnStore(reply *pb.GetCnStoreReply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cnStore = reply
}

// cnStoreReqList is every GetCnStore request the fake answered, in call
// order.
func (f *fakeAgent) cnStoreReqList() []*pb.GetCnStoreRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*pb.GetCnStoreRequest(nil), f.cnStoreReqs...)
}

// dnInfoReqList and cnInfoReqList are every GetDnInfo and GetCnInfo request
// the fake answered, in call order.
func (f *fakeAgent) dnInfoReqList() []*pb.GetDnInfoRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*pb.GetDnInfoRequest(nil), f.dnInfoReqs...)
}

func (f *fakeAgent) cnInfoReqList() []*pb.GetCnInfoRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*pb.GetCnInfoRequest(nil), f.cnInfoReqs...)
}

// setInfo installs the *Info messages the Inspect* RPCs must pass through
// unchanged. A nil argument leaves that one alone.
func (f *fakeAgent) setInfo(
	dnInfo *pb.DnInfo,
	sideInfo *pb.SideInfo,
	cnInfo *pb.CnInfo,
	cntlrInfo *pb.CntlrInfo,
) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if dnInfo != nil {
		f.dnInfo = dnInfo
	}
	if sideInfo != nil {
		f.sideInfo = sideInfo
	}
	if cnInfo != nil {
		f.cnInfo = cnInfo
	}
	if cntlrInfo != nil {
		f.cntlrInfo = cntlrInfo
	}
}

// setCntlrReply installs the AgentReply the GetCntlrInfo replies carry from
// now on.
func (f *fakeAgent) setCntlrReply(reply *pb.AgentReply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cntlrReply = reply
}

// setSideReply installs the AgentReply the GetSideInfo replies carry from
// now on.
func (f *fakeAgent) setSideReply(reply *pb.AgentReply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sideReply = reply
}

// setStamp installs the ObsStamp the *Info replies carry from now on.
func (f *fakeAgent) setStamp(stamp *pb.ObsStamp) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stamp = stamp
}

// setCntlrRevision installs the revision the GetCntlrInfo replies carry
// from now on, fakeAgentRevision for zero.
func (f *fakeAgent) setCntlrRevision(revision uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cntlrRevision = revision
}

// callCount is how many times one method was called — the count, not the
// order, because a handler is allowed to retry its candidate unit (GW9) and a
// test that asserted an exact sequence would be pinning the retry, not the
// rule.
func (f *fakeAgent) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, call := range f.calls {
		if call == method {
			count++
		}
	}
	return count
}

// callList is every method the fake was called by, in call order, so a test
// can pin that a path makes no agent call of any method.
func (f *fakeAgent) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// cntlrInfoReqList is every GetCntlrInfo request the fake answered, in call
// order.
func (f *fakeAgent) cntlrInfoReqList() []*pb.GetCntlrInfoRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*pb.GetCntlrInfoRequest(nil), f.cntlrInfoReqs...)
}

// traceIdList is every trace id the fake saw, in call order (T3).
func (f *fakeAgent) traceIdList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.traceIds...)
}

// fakeDnServer is the DiskNodeAgent half of a fakeAgent. It is a separate
// type from the CN half rather than one struct embedding both Unimplemented
// servers: those two carry the same unexported testEmbeddedByValue marker, and
// embedding both would make it ambiguous and silently drop the check
// RegisterXServer does.
type fakeDnServer struct {
	pb.UnimplementedDiskNodeAgentServer

	agent *fakeAgent
}

func (f *fakeDnServer) GetDnSize(
	ctx context.Context,
	req *pb.GetDnSizeRequest,
) (*pb.GetDnSizeReply, error) {
	if err := f.agent.enter(ctx, "GetDnSize"); err != nil {
		return nil, err
	}
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	return &pb.GetDnSizeReply{
		Size:     f.agent.size,
		HostName: f.agent.hostName,
	}, nil
}

func (f *fakeDnServer) GetDnInfo(
	ctx context.Context,
	req *pb.GetDnInfoRequest,
) (*pb.GetDnInfoReply, error) {
	if err := f.agent.enter(ctx, "GetDnInfo"); err != nil {
		return nil, err
	}
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	f.agent.dnInfoReqs = append(f.agent.dnInfoReqs, req)
	// The revision the agent reports is the one every Inspect* reply MUST
	// carry back to the client (architecture.md, Disk nodes); it is a
	// distinctive number here, until a test sets another, so that a handler
	// which regressed to the stored rev key would be caught.
	return &pb.GetDnInfoReply{
		AgentReply: f.agent.nodeReply,
		Revision:   f.agent.nodeRevision,
		DnInfo:     f.agent.dnInfo,
		ObsStamp:   f.agent.stamp,
	}, nil
}

func (f *fakeDnServer) GetSideInfo(
	ctx context.Context,
	req *pb.GetSideInfoRequest,
) (*pb.GetSideInfoReply, error) {
	if err := f.agent.enter(ctx, "GetSideInfo"); err != nil {
		return nil, err
	}
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	return &pb.GetSideInfoReply{
		AgentReply: f.agent.sideReply,
		Revision:   fakeAgentRevision,
		SideInfo:   f.agent.sideInfo,
		ObsStamp:   f.agent.stamp,
	}, nil
}

// fakeCnServer is the ControllerNodeAgent half of a fakeAgent.
type fakeCnServer struct {
	pb.UnimplementedControllerNodeAgentServer

	agent *fakeAgent
}

func (f *fakeCnServer) GetCnSize(
	ctx context.Context,
	req *pb.GetCnSizeRequest,
) (*pb.GetCnSizeReply, error) {
	if err := f.agent.enter(ctx, "GetCnSize"); err != nil {
		return nil, err
	}
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	return &pb.GetCnSizeReply{
		Size:     f.agent.size,
		HostName: f.agent.hostName,
	}, nil
}

func (f *fakeCnServer) GetCnInfo(
	ctx context.Context,
	req *pb.GetCnInfoRequest,
) (*pb.GetCnInfoReply, error) {
	if err := f.agent.enter(ctx, "GetCnInfo"); err != nil {
		return nil, err
	}
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	f.agent.cnInfoReqs = append(f.agent.cnInfoReqs, req)
	return &pb.GetCnInfoReply{
		AgentReply: f.agent.nodeReply,
		Revision:   f.agent.nodeRevision,
		CnInfo:     f.agent.cnInfo,
		ObsStamp:   f.agent.stamp,
	}, nil
}

func (f *fakeCnServer) GetCntlrInfo(
	ctx context.Context,
	req *pb.GetCntlrInfoRequest,
) (*pb.GetCntlrInfoReply, error) {
	if err := f.agent.enter(ctx, "GetCntlrInfo"); err != nil {
		return nil, err
	}
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	f.agent.cntlrInfoReqs = append(f.agent.cntlrInfoReqs, req)
	revision := fakeAgentRevision
	if f.agent.cntlrRevision != 0 {
		revision = f.agent.cntlrRevision
	}
	return &pb.GetCntlrInfoReply{
		AgentReply: f.agent.cntlrReply,
		Revision:   revision,
		CntlrInfo:  f.agent.cntlrInfo,
		ObsStamp:   f.agent.stamp,
	}, nil
}

func (f *fakeCnServer) InspectGrp(
	ctx context.Context,
	req *pb.InspectGrpRequest,
) (*pb.InspectGrpReply, error) {
	if err := f.agent.enter(ctx, "InspectGrp"); err != nil {
		return nil, err
	}
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	f.agent.inspectReqs = append(f.agent.inspectReqs, req)
	if reply, ok := f.agent.inspectGrpBy[req.GetGrpId()]; ok {
		return reply, nil
	}
	if f.agent.inspectGrp == nil {
		return &pb.InspectGrpReply{}, nil
	}
	return f.agent.inspectGrp, nil
}

func (f *fakeCnServer) GetCnStore(
	ctx context.Context,
	req *pb.GetCnStoreRequest,
) (*pb.GetCnStoreReply, error) {
	if err := f.agent.enter(ctx, "GetCnStore"); err != nil {
		return nil, err
	}
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	f.agent.cnStoreReqs = append(f.agent.cnStoreReqs, req)
	if f.agent.cnStore == nil {
		return &pb.GetCnStoreReply{AgentReply: &pb.AgentReply{
			Code: common.ReplyCodeUnknownObject}}, nil
	}
	return f.agent.cnStore, nil
}

func (f *fakeCnServer) GetThinDeviceBm(
	ctx context.Context,
	req *pb.GetThinDeviceBmRequest,
) (*pb.GetThinDeviceBmReply, error) {
	if err := f.agent.enter(ctx, "GetThinDeviceBm"); err != nil {
		return nil, err
	}
	return &pb.GetThinDeviceBmReply{}, nil
}

// fakeAgentRevision is the `revision` every fake *Info reply carries, the
// node's own info reads until a test sets another (setNodeAnswer), and —
// architecture.md, Disk nodes and Cntlrs — the number every Inspect* reply
// MUST carry back as its `applied_revision`. A rev key starts at 1 and is
// bumped one at a time, so a value no plausible bump sequence reaches makes
// a handler that regressed to the stored revision unmistakable.
const fakeAgentRevision = uint64(0xfa5e)

// fakeAgentObsAge is the age of the observation fakeAgentStamp describes:
// the agent answers that long after the reading of it ended.
const fakeAgentObsAge = 1500 * time.Millisecond

// fakeAgentStamp is the ObsStamp a fake answers with until a test sets
// another: an observation fakeAgentObsAge old when the agent answers, made
// under a trace id of its own while a converge of the object is in flight,
// so every field of the observation is set and a handler that dropped one
// is caught; the agent's start time and data plane restart mark stay unset.
func fakeAgentStamp() *pb.ObsStamp {
	obsTime := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.UTC)
	return &pb.ObsStamp{
		ObsTime:       timestamppb.New(obsTime),
		ObsTraceId:    "fake-agent-observation",
		AnswerTime:    timestamppb.New(obsTime.Add(fakeAgentObsAge)),
		ConvergeStart: timestamppb.New(obsTime.Add(time.Second)),
	}
}

// fakeAgentNoObsStamp is the ObsStamp of an object the agent holds no
// observation of yet: the agent's answer time alone (dnagent.md SH28).
func fakeAgentNoObsStamp() *pb.ObsStamp {
	answerTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return &pb.ObsStamp{AnswerTime: timestamppb.New(answerTime)}
}

// wantInspectObs checks the observation an Inspect* reply passes on
// (architecture.md, Live-state reporting): the agent's stamp verbatim, and the
// age the gateway derives from it, wantAge, or unset when wantAge is nil. An
// age of zero is not an unset one: a zero would read as a fresh observation.
func wantInspectObs(
	t *testing.T,
	what string,
	gotStamp *pb.ObsStamp,
	gotAge *durationpb.Duration,
	wantStamp *pb.ObsStamp,
	wantAge *durationpb.Duration,
) {
	t.Helper()
	if !proto.Equal(gotStamp, wantStamp) {
		t.Errorf("%s: obs_stamp = %v, want the agent's %v",
			what, gotStamp, wantStamp)
	}
	switch {
	case wantAge == nil && gotAge != nil:
		t.Errorf("%s: obs_age = %v, want it unset",
			what, gotAge.AsDuration())
	case wantAge != nil && gotAge == nil:
		t.Errorf("%s: obs_age unset, want %v", what, wantAge.AsDuration())
	case wantAge != nil && !proto.Equal(gotAge, wantAge):
		t.Errorf("%s: obs_age = %v, want %v",
			what, gotAge.AsDuration(), wantAge.AsDuration())
	}
}

// fakeAddrPort returns an addr_port a fake agent can bind and the gateway can
// dial, built from a name the test chooses so a failure message says which
// node it was.
//
// It is a unix socket, not a loopback port: the gateway stores addr_port as
// the node's identity and reaches the agent at exactly that string (AG1), so
// the address has to be real, and a "pick a free port, close it, hope" dance
// would race every other test in the package. A per-run counter keeps two
// tests that pick the same name apart.
func fakeAddrPort(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(
		testSockDir, fmt.Sprintf("%s-%d.sock", name, testSeq.Add(1)))
	addrPort := "unix://" + path
	if len(addrPort) > common.MaxStrSize {
		t.Fatalf(
			"addr_port %q is %d bytes, over the maximum of %d "+
				"(architecture.md, Common validation): "+
				"set TMPDIR to something shorter",
			addrPort, len(addrPort), common.MaxStrSize)
	}
	return addrPort
}

// startFakeAgent serves both agent services on addrPort until the test ends.
//
// The network is read off the target the same way grpc.NewClient reads it, so
// the fake listens on exactly what withAgentConn will dial: a "unix://" target
// is a socket path, anything else a host:port. A target that cannot be bound —
// a made-up "dn-a:9000", say — is a fixture mistake and fails here rather than
// as an inscrutable ABORTED out of the handler under test.
//
// Both interceptor chains are wired exactly as agent/agent.go wires them: they
// are what extracts the trace id the gateway's client chain sent (T3), and a
// fake without them could not tell a test whether the gateway forwarded one.
func startFakeAgent(t *testing.T, addrPort string, size uint64) *fakeAgent {
	t.Helper()
	network, target := "tcp", addrPort
	if path, ok := strings.CutPrefix(addrPort, "unix://"); ok {
		network, target = "unix", path
	}
	lis, err := net.Listen(network, target)
	if err != nil {
		t.Fatalf(
			"listen %s %s: %v (take addr_port from fakeAddrPort)",
			network, target, err)
	}
	agent := &fakeAgent{
		AddrPort:     addrPort,
		size:         size,
		hostName:     addrPort,
		stamp:        fakeAgentStamp(),
		nodeRevision: fakeAgentRevision,
	}
	server := grpc.NewServer(
		grpc.ChainUnaryInterceptor(common.GrpcUnaryServerInterceptor()),
		grpc.ChainStreamInterceptor(common.GrpcStreamServerInterceptor()),
	)
	pb.RegisterDiskNodeAgentServer(server, &fakeDnServer{agent: agent})
	pb.RegisterControllerNodeAgentServer(server, &fakeCnServer{agent: agent})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(lis)
	}()
	fakeAgents.Store(addrPort, agent)
	t.Cleanup(func() {
		fakeAgents.Delete(addrPort)
		// Stop, not GracefulStop: a test that left the fake blocked would
		// otherwise wait for a call that is never coming back.
		server.Stop()
		<-done
	})
	return agent
}

// fakeAgents is every running fake by its addr_port, so a test that made
// its nodes through mustDn or mustCn can still turn their fakes' knobs
// (fakeAgentOf). fakeAddrPort never hands one addr_port out twice in a run.
var fakeAgents sync.Map

// fakeAgentOf is the running fake at addrPort.
func fakeAgentOf(t *testing.T, addrPort string) *fakeAgent {
	t.Helper()
	agent, ok := fakeAgents.Load(addrPort)
	if !ok {
		t.Fatalf("no fake agent runs at %q", addrPort)
	}
	return agent.(*fakeAgent)
}

// plantCleanDn makes the fake at addrPort answer a disk node delete's proof
// (architecture.md, Disk nodes): code OK, an observation, the node's stored
// revision as GetDiskNode reads it, and the counts of an empty store over
// the node's own total_ext_cnt.
func plantCleanDn(t *testing.T, s *Server, cluster string, addrPort string) {
	t.Helper()
	reply, err := s.GetDiskNode(context.Background(),
		&pb.GetDiskNodeRequest{ClusterName: cluster, AddrPort: addrPort})
	if err != nil {
		t.Fatalf("GetDiskNode %q: %v", addrPort, err)
	}
	agent := fakeAgentOf(t, addrPort)
	agent.setNodeAnswer(nil, reply.GetDnRev().GetRevision())
	agent.setInfo(&pb.DnInfo{DiskCounts: cleanDiskCounts(
		reply.GetDnConf().GetTotalExtCnt())}, nil, nil, nil)
}

// plantCleanCn is plantCleanDn for a controller node: code OK, an
// observation and the node's stored revision.
func plantCleanCn(t *testing.T, s *Server, cluster string, addrPort string) {
	t.Helper()
	fakeAgentOf(t, addrPort).setNodeAnswer(nil, cnTok(t, s, cluster, addrPort))
}

// cleanDiskCounts are the counts of an empty store over total extents:
// every extent free.
func cleanDiskCounts(total uint64) *pb.DnInfo_DiskCounts {
	return &pb.DnInfo_DiskCounts{
		TotalExtCnt: total,
		FreeExtCnt:  total,
	}
}

// ---------------------------------------------------------------------------
// Handler-test helpers
// ---------------------------------------------------------------------------

// newTestServer builds a Server over the shared etcd, with no listener: the
// handler tests drive the handlers as plain method calls, so nothing but the
// gRPC interceptors is left out and every assertion is about etcd state and
// the reply message.
func newTestServer(t *testing.T) *Server {
	t.Helper()
	return NewServer(newTestClient(t))
}

// mustCluster creates one cluster and returns its cluster_id.
//
// name is the caller's, not defaulted: the cluster is a test's key space
// (architecture.md, cluster_id derivation), and two tests sharing the literal
// "default" would share every key under it. A test that wants the defaulting
// path exercises it by passing "" to the handler under test, not here.
func mustCluster(t *testing.T, s *Server, name string) uint64 {
	t.Helper()
	reply, err := s.CreateCluster(context.Background(),
		&pb.CreateClusterRequest{ClusterName: name})
	if err != nil {
		t.Fatalf("CreateCluster %q: %v", name, err)
	}
	return reply.GetClusterId()
}

// testStoredClusterConf is the ClusterConf a fixture writes STRAIGHT into etcd
// with mustPut: the message CreateCluster would have STORED, not the request it
// was handed.
//
// Every defaultable member of a stored ClusterConf is concrete
// (architecture.md, Common validation): the
// handler resolves the request once, on the write path, and every reader
// afterwards refuses a zero through model.ValidateClusterConf rather than
// substituting one. A fixture that wrote a sparse conf would therefore not be
// modelling an older gateway — it would be planting corruption, and every RPC
// that computes from the conf would come back ABORTED "invalid stored conf"
// (handler_storedconf_test.go). An RPC that never reads it is unaffected, so a
// sparse fixture would not fail loudly everywhere — it would fail in exactly
// the handlers a test is usually about.
//
// extentSize and clusterSize are the two members a fixture actually chooses:
// the allocation unit every ext_cnt is counted in (architecture.md, Size →
// extents), and the store cluster every group's data size is a whole number
// of (model.SliceGeometryOf). Everything else is the concrete value the
// handler would have resolved (model.ResolveBdevConf), but for scrub_conf
// and start_hold_conf, which the fixture leaves out: their absence reads as
// no scrub and as the default hold (architecture.md, Common validation),
// not as corruption. A caller with no opinion passes common.DefaultDnExtSize
// and common.DefaultStoreClusterSize — there is no "unset" rung left on this
// side of the write, so a zero would be a bad conf rather than a request for
// the default.
func testStoredClusterConf(
	epoch uint64,
	extentSize uint64,
	clusterSize uint64,
) *pb.ClusterConf {
	return &pb.ClusterConf{
		CreationEpoch: epoch,
		BdevConf: model.ResolveBdevConf(&pb.BdevConf{
			StoreConf: &pb.StoreConf{ClusterSize: clusterSize},
		}),
		DnBinConf: &pb.DnBinConf{
			ExtentSize: extentSize,
			Bin0Shift:  common.DefaultDnBin0Shift,
			Bin1Shift:  common.DefaultDnBin1Shift,
			Bin2Shift:  common.DefaultDnBin2Shift,
			Bin3Shift:  common.DefaultDnBin3Shift,
		},
		AllocConf: &pb.AllocConf{
			DnBatchSize: common.DefaultAllocDnBatchSize,
			CnBatchSize: common.DefaultAllocCnBatchSize,
		},
		HealthCheckConf: &pb.HealthCheckConf{
			DnInterval:    common.DefaultHealthCheckInterval,
			CnInterval:    common.DefaultHealthCheckInterval,
			SideInterval:  common.DefaultHealthCheckInterval,
			CntlrInterval: common.DefaultHealthCheckInterval,
		},
	}
}

// testTrConf is the transport conf a fixture node is registered with.
// CreateDiskNode (architecture.md, Disk nodes) refuses an empty one, and
// making it distinct per node is what lets a
// CdcEntry or a Side be checked field by field against the node it names.
func testTrConf(addrPort string) *pb.NvmeTrConf {
	return &pb.NvmeTrConf{
		TrType:  "tcp",
		AdrFam:  "ipv4",
		TrAddr:  addrPort,
		TrSvcId: "4420",
	}
}

// mustDn starts a fake dn agent on addr, registers the node, marks it
// formatted as the dn role does once the node reports its store
// (model.SetDnFormatted), so that it takes sides, and returns its dn_id.
//
// The agent comes first because CreateDiskNode probes GetDnSize before it
// writes anything (AG1): without a listener the RPC is ABORTED and no DnConf
// exists. size is the byte count the fake reports, so a caller sizes a node in
// bytes and lets architecture.md, Size → extents, decide its total_ext_cnt:
// the floor division, less the extent of the store's metadata.
func mustDn(
	t *testing.T,
	s *Server,
	cluster string,
	addr string,
	loc string,
	size uint64,
) uint64 {
	t.Helper()
	startFakeAgent(t, addr, size)
	reply, err := s.CreateDiskNode(context.Background(),
		&pb.CreateDiskNodeRequest{
			ClusterName: cluster,
			AddrPort:    addr,
			NvmeTrConf:  testTrConf(addr),
			Location:    loc,
		})
	if err != nil {
		t.Fatalf("CreateDiskNode %q: %v", addr, err)
	}
	formatDn(t, s, cluster, addr, reply.GetDnId())
	return reply.GetDnId()
}

// formatDn sets formatted on the DN dnId at addr of cluster, the dn role's
// write (model.SetDnFormatted): the DN's capacity key appears and its DnRev
// is bumped.
func formatDn(
	t *testing.T,
	s *Server,
	cluster string,
	addr string,
	dnId uint64,
) {
	t.Helper()
	ctx := context.Background()
	name := clusterNameOf(cluster)
	cc := &pb.ClusterConf{}
	found, err := s.cli.Get(ctx, model.ClusterConfKey(name), cc)
	if err != nil || !found {
		t.Fatalf("read cluster %q: found %v, %v", name, found, err)
	}
	cid := model.ClusterId(name, cc.GetCreationEpoch())
	if _, err := model.SetDnFormatted(
		ctx, s.cli, cid, addr, dnId, cc); err != nil {
		t.Fatalf("SetDnFormatted %q: %v", addr, err)
	}
}

// mustCn is mustDn for a controller node. size is the budget the fake reports
// to GetCnSize, which cnCapBudget replaces with DefaultCnCap below MinCnCap
// and caps at MaxCnCap before architecture.md, Size → extents, divides it —
// so a caller that wants a predictable total_ext_cnt passes something inside
// that window.
func mustCn(
	t *testing.T,
	s *Server,
	cluster string,
	addr string,
	loc string,
	size uint64,
) uint64 {
	t.Helper()
	startFakeAgent(t, addr, size)
	reply, err := s.CreateControllerNode(context.Background(),
		&pb.CreateControllerNodeRequest{
			ClusterName: cluster,
			AddrPort:    addr,
			NvmeTrConf:  testTrConf(addr),
			Location:    loc,
		})
	if err != nil {
		t.Fatalf("CreateControllerNode %q: %v", addr, err)
	}
	return reply.GetCnId()
}

// dnTok is the revision a DN-scoped mutator has to put in its DnRev message
// right now — when it sends one at all. GW6 is presence-based: a request that
// carries no DnRev skips the comparison, and one that carries a DnRev is held
// to exact equality against this number, so a token built out of anything else
// (0 included) is ABORTED "stale revision".
//
// The two tok helpers read through the Get* RPCs rather than off the rev key,
// because that is the only way a client ever learns a token: a test that
// reached into etcd for it could pass while the reply that carries it to a
// real caller was empty.
func dnTok(t *testing.T, s *Server, cluster string, addrPort string) uint64 {
	t.Helper()
	reply, err := s.GetDiskNode(context.Background(),
		&pb.GetDiskNodeRequest{ClusterName: cluster, AddrPort: addrPort})
	if err != nil {
		t.Fatalf("GetDiskNode %q: %v", addrPort, err)
	}
	return reply.GetDnRev().GetRevision()
}

// cnTok is dnTok for a CN: the revision a CnRev message has to carry to pass
// GW6, for the requests that carry one.
func cnTok(t *testing.T, s *Server, cluster string, addrPort string) uint64 {
	t.Helper()
	reply, err := s.GetControllerNode(context.Background(),
		&pb.GetControllerNodeRequest{ClusterName: cluster, AddrPort: addrPort})
	if err != nil {
		t.Fatalf("GetControllerNode %q: %v", addrPort, err)
	}
	return reply.GetCnRev().GetRevision()
}

// wantCode asserts the GW7 code of one handler result. label names the case so
// a table-driven test says which row failed.
//
// It is fatal rather than cumulative: a row that got the wrong code has
// usually also got a nil reply, and the assertions after it would panic
// instead of reporting.
func wantCode(t *testing.T, err error, want codes.Code, label string) {
	t.Helper()
	if want == codes.OK {
		if err != nil {
			t.Fatalf("%s: got %v, want OK", label, err)
		}
		return
	}
	if err == nil {
		t.Fatalf("%s: got no error, want %s", label, want)
	}
	st, ok := status.FromError(err)
	if !ok {
		t.Fatalf("%s: %v carries no gRPC status, want %s", label, err, want)
	}
	if st.Code() != want {
		t.Fatalf("%s: got %s (%v), want %s", label, st.Code(), err, want)
	}
}

// ---------------------------------------------------------------------------
// The fixture's own tests
// ---------------------------------------------------------------------------

// TestFakeAgentAnswersAndSeesTheTraceId pins the two properties every
// agent-path test rests on: the fake really serves both generated services
// over a real connection, and the trace id the caller put in its ctx arrives
// at the far end (T3; grpc.md, Wiring). It needs no etcd.
func TestFakeAgentAnswersAndSeesTheTraceId(t *testing.T) {
	addrPort := fakeAddrPort(t, "trace")
	agent := startFakeAgent(t, addrPort, 7<<30)
	ctx := common.WithTraceId(context.Background(), "gw-trace-id")
	var dnSize uint64
	if err := withDnAgent(ctx, addrPort,
		func(ctx context.Context, client pb.DiskNodeAgentClient) error {
			reply, err := client.GetDnSize(ctx, &pb.GetDnSizeRequest{})
			if err != nil {
				return err
			}
			dnSize = reply.GetSize()
			return nil
		}); err != nil {
		t.Fatalf("GetDnSize: %v", err)
	}
	if dnSize != 7<<30 {
		t.Errorf("GetDnSize: got %d, want %d", dnSize, uint64(7)<<30)
	}
	var cnSize uint64
	if err := withCnAgent(ctx, addrPort,
		func(ctx context.Context, client pb.ControllerNodeAgentClient) error {
			reply, err := client.GetCnSize(ctx, &pb.GetCnSizeRequest{})
			if err != nil {
				return err
			}
			cnSize = reply.GetSize()
			return nil
		}); err != nil {
		t.Fatalf("GetCnSize: %v", err)
	}
	if cnSize != 7<<30 {
		t.Errorf("GetCnSize: got %d, want %d", cnSize, uint64(7)<<30)
	}
	if got := agent.callCount("GetDnSize"); got != 1 {
		t.Errorf("GetDnSize call count: got %d, want 1", got)
	}
	traceIds := agent.traceIdList()
	if len(traceIds) != 2 {
		t.Fatalf("trace ids: got %v, want two entries", traceIds)
	}
	for _, traceId := range traceIds {
		if traceId != "gw-trace-id" {
			t.Errorf("trace id: got %q, want %q", traceId, "gw-trace-id")
		}
	}
}

// TestFakeAgentFailurePropagates pins AG3's input side: a non-OK status from
// the agent reaches the caller of withDnAgent as a status error, which is what
// every handler turns into ABORTED. It needs no etcd.
func TestFakeAgentFailurePropagates(t *testing.T) {
	addrPort := fakeAddrPort(t, "fail")
	agent := startFakeAgent(t, addrPort, 1<<30)
	agent.setFail(status.Error(codes.Internal, "disk is on fire"))
	err := withDnAgent(context.Background(), addrPort,
		func(ctx context.Context, client pb.DiskNodeAgentClient) error {
			_, err := client.GetDnSize(ctx, &pb.GetDnSizeRequest{})
			return err
		})
	wantCode(t, err, codes.Internal, "GetDnSize with a failing agent")
}

// TestTestCidIsolatesKeySpaces pins the fixture rule that makes the shared
// etcd need no cleanup: testCid folds a per-invocation counter into the id
// (architecture.md, cluster_id derivation), so two calls — the same test under
// -count=2 included — never share a key prefix. It needs no etcd.
func TestTestCidIsolatesKeySpaces(t *testing.T) {
	first := testCid(t)
	second := testCid(t)
	if first == second {
		t.Errorf("testCid returned %#016x twice", first)
	}
	if model.DnGlobalKey(first) == model.DnGlobalKey(second) {
		t.Errorf("two cids share a key prefix")
	}
}

// TestFixtureBuildsACluster is the fixture end to end: mustCluster,
// mustDn and mustCn must leave exactly the keys (architecture.md, etcd data
// model) CreateCluster, CreateDiskNode and CreateControllerNode are specified
// to write, and the tok
// helpers must return the revisions those RPCs stamped. Everything else in the
// package builds on this, so it is asserted key by key rather than through the
// Get* replies alone.
func TestFixtureBuildsACluster(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	name := fmt.Sprintf("fixture-%d", testSeq.Add(1))
	cid := mustCluster(t, s, name)
	if cid == 0 {
		t.Fatalf("CreateCluster returned cluster_id 0")
	}
	cc := &pb.ClusterConf{}
	found, err := s.cli.Get(ctx, model.ClusterConfKey(name), cc)
	if err != nil {
		t.Fatalf("Get cluster_conf: %v", err)
	}
	if !found {
		t.Fatalf("cluster_conf %q was not written", name)
	}
	if got := model.ClusterId(name, cc.GetCreationEpoch()); got != cid {
		t.Errorf("cluster_id: got %#016x, want %#016x", got, cid)
	}
	// The three globals are CreateCluster's invariant keys: every later mint
	// reads one, and a handler that finds one missing is required to abort
	// rather than invent it.
	dnGlobal := &pb.DnGlobal{}
	if found, err := s.cli.Get(
		ctx, model.DnGlobalKey(cid), dnGlobal,
	); err != nil || !found {
		t.Fatalf("dn_global: found %v, err %v", found, err)
	}
	if dnGlobal.GetNextId() != 1 ||
		len(dnGlobal.GetShardBucket()) != common.ShardBucketSize {
		t.Errorf(
			"dn_global: got next_id %d, bucket len %d, want 1 and %d",
			dnGlobal.GetNextId(), len(dnGlobal.GetShardBucket()),
			common.ShardBucketSize)
	}

	dnAddr := fakeAddrPort(t, "dn")
	// 101 GiB against the default 1 GiB extent is 100 extents beside the
	// one of the store's metadata, and free == total on a node that hosts
	// nothing yet (architecture.md, Disk nodes).
	dnId := mustDn(t, s, name, dnAddr, "rack-1", 101<<30)
	dn := &pb.DnConf{}
	if found, err := s.cli.Get(
		ctx, model.DnConfKey(cid, dnAddr), dn,
	); err != nil || !found {
		t.Fatalf("dn_conf: found %v, err %v", found, err)
	}
	if dn.GetDnId() != dnId {
		t.Errorf("dn_id: stored %d, replied %d", dn.GetDnId(), dnId)
	}
	if dn.GetTotalExtCnt() != 100 || dn.GetFreeExtCnt() != 100 {
		t.Errorf(
			"dn ext counts: got total %d free %d, want 100 and 100",
			dn.GetTotalExtCnt(), dn.GetFreeExtCnt())
	}
	if dn.GetLocation() != "rack-1" {
		t.Errorf("dn location: got %q, want %q", dn.GetLocation(), "rack-1")
	}
	binIdx, ok := model.DnBinIdx(
		dn.GetFreeExtCnt(), cc.GetDnBinConf())
	if !ok {
		t.Fatalf("a 100-extent DN must fall in a bin")
	}
	capKey := model.DnCapacityKey(cid, binIdx, dn.GetFreeExtCnt(), dnAddr)
	if found, err := s.cli.Get(
		ctx, capKey, &pb.DnCapacity{},
	); err != nil || !found {
		t.Fatalf("dn_capacity %s: found %v, err %v", capKey, found, err)
	}
	if got := dnTok(t, s, name, dnAddr); got != 2 {
		t.Errorf("dnTok: got %d, want 2 (a fresh DnRev, bumped once by "+
			"the format mark)", got)
	}

	cnAddr := fakeAddrPort(t, "cn")
	// 1 TiB is inside [MinCnCap, MaxCnCap], so cnCapBudget passes it through
	// and architecture.md, Size → extents, turns it into 1024 extents.
	cnId := mustCn(t, s, name, cnAddr, "rack-2", 1<<40)
	cn := &pb.CnConf{}
	if found, err := s.cli.Get(
		ctx, model.CnConfKey(cid, cnAddr), cn,
	); err != nil || !found {
		t.Fatalf("cn_conf: found %v, err %v", found, err)
	}
	if cn.GetCnId() != cnId {
		t.Errorf("cn_id: stored %d, replied %d", cn.GetCnId(), cnId)
	}
	if cn.GetTotalExtCnt() != 1024 || cn.GetFreeExtCnt() != 1024 {
		t.Errorf(
			"cn ext counts: got total %d free %d, want 1024 and 1024",
			cn.GetTotalExtCnt(), cn.GetFreeExtCnt())
	}
	cnCapKey := model.CnCapacityKey(cid, cn.GetFreeExtCnt(), cnAddr)
	if found, err := s.cli.Get(
		ctx, cnCapKey, &pb.CnCapacity{},
	); err != nil || !found {
		t.Fatalf("cn_capacity %s: found %v, err %v", cnCapKey, found, err)
	}
	if got := cnTok(t, s, name, cnAddr); got != 1 {
		t.Errorf("cnTok: got %d, want 1 (a fresh CnRev)", got)
	}
}

// TestFixtureCodeMapping is wantCode against one refusal of every GW7 class
// the fixture RPCs can raise, which pins both the helper and the mapping the
// rest of the package will assert with it. Each row also proves the GW6
// ordering it belongs to: the ABORTED row sends a dn_rev message that is
// PRESENT and one ahead of the stored revision, because GW6 compares only the
// token a request actually carries. A request that sends no dn_rev at all
// skips the comparison instead of being refused, and is covered — as a
// success — by TestFixtureAbsentTokenSkipsTheRevisionCheck.
func TestFixtureCodeMapping(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	name := fmt.Sprintf("codes-%d", testSeq.Add(1))
	mustCluster(t, s, name)
	dnAddr := fakeAddrPort(t, "dn")
	mustDn(t, s, name, dnAddr, "rack-1", 100<<30)

	// wantMsg, where a row sets it, is the exact status message: the ABORTED
	// row is GW6's, and "stale revision" is the whole of what a token
	// mismatch is allowed to say, so the row asserts the sentence and not only
	// the class.
	for _, tc := range []struct {
		label   string
		call    func() error
		want    codes.Code
		wantMsg string
	}{
		{
			label: "cluster_name that breaks ValidStrPattern",
			call: func() error {
				_, err := s.GetCluster(ctx, &pb.GetClusterRequest{
					ClusterName: "not a name",
				})
				return err
			},
			want: codes.InvalidArgument,
		},
		{
			label: "cluster that was never created",
			call: func() error {
				_, err := s.GetCluster(ctx, &pb.GetClusterRequest{
					ClusterName: name + "-nope",
				})
				return err
			},
			want: codes.NotFound,
		},
		{
			label: "cluster created twice",
			call: func() error {
				_, err := s.CreateCluster(ctx, &pb.CreateClusterRequest{
					ClusterName: name,
				})
				return err
			},
			want: codes.AlreadyExists,
		},
		{
			label: "disk node that was never created",
			call: func() error {
				_, err := s.GetDiskNode(ctx, &pb.GetDiskNodeRequest{
					ClusterName: name,
					AddrPort:    dnAddr + "-nope",
				})
				return err
			},
			want: codes.NotFound,
		},
		{
			label: "UpdateDiskNodeDisabled with a present, stale dn_rev",
			call: func() error {
				_, err := s.UpdateDiskNodeDisabled(
					ctx, &pb.UpdateDiskNodeDisabledRequest{
						ClusterName: name,
						AddrPort:    dnAddr,
						Disabled:    true,
						// One ahead of what GetDiskNode hands out right
						// now: GW6 tests a present token for equality, so
						// a revision on either side of the stored one is
						// the same ABORTED "stale revision".
						DnRev: &pb.DnRev{
							AddrPort: dnAddr,
							Revision: dnTok(t, s, name, dnAddr) + 1,
						},
					})
				return err
			},
			want:    codes.Aborted,
			wantMsg: msgStaleRevision,
		},
		{
			label: "DeleteCluster while the cluster still holds a DN",
			call: func() error {
				_, err := s.DeleteCluster(ctx, &pb.DeleteClusterRequest{
					ClusterName: name,
				})
				return err
			},
			want: codes.FailedPrecondition,
		},
	} {
		err := tc.call()
		wantCode(t, err, tc.want, tc.label)
		if tc.wantMsg != "" {
			if got := status.Convert(err).Message(); got != tc.wantMsg {
				t.Errorf("%s: message %q, want %q",
					tc.label, got, tc.wantMsg)
			}
		}
	}

	// The refusals above wrote nothing: the DN is still there, still enabled
	// and still on revision 2 (the create's 1, bumped once by the format
	// mark). GW6 says a mutator whose present token missed
	// returns before any Put, and an aborted STM commits nothing.
	dn := &pb.DnConf{}
	found, err := s.cli.Get(ctx, model.DnConfKey(
		model.ClusterId(name, testClusterEpoch(t, s, name)), dnAddr), dn)
	if err != nil {
		t.Fatalf("Get dn_conf: %v", err)
	}
	if !found {
		t.Fatalf("dn_conf %q vanished", dnAddr)
	}
	if dn.GetDisabled() {
		t.Errorf("the ABORTED UpdateDiskNodeDisabled must not have written")
	}
	if got := dnTok(t, s, name, dnAddr); got != 2 {
		t.Errorf("dnTok after refusals: got %d, want 2", got)
	}
}

// TestFixtureAbsentTokenSkipsTheRevisionCheck is the other half of GW6 as the
// fixture sees it: the check is keyed on the token MESSAGE being present, not
// on the value it carries.
//
//   - No dn_rev in the request at all: the comparison is skipped, and
//     UpdateDiskNodeDisabled is judged only by its own preconditions — so it
//     succeeds, flips the flag and drops the capacity key (architecture.md,
//     Capacity index keys), while the stored DnRev stays where it was, because
//     Update*Disabled is one of the mutations architecture.md, Revision keys and
//     the sync fan-out, exempts from the bump.
//   - A dn_rev message that IS there but carries revision 0 — whether written
//     out as &pb.DnRev{} or as the echoed addr_port with the revision field
//     left at its zero value — is a real token, not an omission, and is
//     ABORTED "stale revision": stored revisions seed at 1 and never go below
//     it, so 0 matches nothing. These two rows are what separates "presence"
//     from "non-zero"; a check that had merely been relaxed to skip on 0 would
//     let them through.
//   - A present token that does match is unchanged: it goes through.
//
// It builds its own cluster and DN because the bypass really mutates: sharing
// TestFixtureCodeMapping's fixture would leave that test's "the refusals wrote
// nothing" assertions reading a DN somebody else disabled.
func TestFixtureAbsentTokenSkipsTheRevisionCheck(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	name := fmt.Sprintf("gw6-presence-%d", testSeq.Add(1))
	cid := mustCluster(t, s, name)
	dnAddr := fakeAddrPort(t, "dn")
	dnId := mustDn(t, s, name, dnAddr, "rack-1", 100<<30)

	cc := &pb.ClusterConf{}
	if found, err := s.cli.Get(
		ctx, model.ClusterConfKey(name), cc,
	); err != nil || !found {
		t.Fatalf("cluster_conf %q: found %v, err %v", name, found, err)
	}
	binIdx, ok := model.DnBinIdx(100, cc.GetDnBinConf())
	if !ok {
		t.Fatalf("a 100-extent DN must fall in a bin")
	}
	capKey := model.DnCapacityKey(cid, binIdx, 100, dnAddr)

	// The discriminators first, while the DN is still untouched: a present
	// token can only be refused against the revision the fixture stamped.
	for _, tc := range []struct {
		label string
		tok   *pb.DnRev
	}{
		{label: "an empty dn_rev message", tok: &pb.DnRev{}},
		{
			label: "a dn_rev that echoes only addr_port",
			tok:   &pb.DnRev{AddrPort: dnAddr},
		},
	} {
		_, err := s.UpdateDiskNodeDisabled(
			ctx, &pb.UpdateDiskNodeDisabledRequest{
				ClusterName: name,
				AddrPort:    dnAddr,
				Disabled:    true,
				DnRev:       tc.tok,
			})
		wantCode(t, err, codes.Aborted, tc.label)
		if got := status.Convert(err).Message(); got != msgStaleRevision {
			t.Errorf("%s: message %q, want %q",
				tc.label, got, msgStaleRevision)
		}
	}
	dn := &pb.DnConf{}
	if found, err := s.cli.Get(
		ctx, model.DnConfKey(cid, dnAddr), dn,
	); err != nil || !found {
		t.Fatalf("dn_conf after the refusals: found %v, err %v", found, err)
	}
	if dn.GetDisabled() {
		t.Fatalf("a present revision-0 token must not have written")
	}

	// Now the bypass. Same request minus the dn_rev field: OK, and the reply
	// still names the node it mutated.
	reply, err := s.UpdateDiskNodeDisabled(
		ctx, &pb.UpdateDiskNodeDisabledRequest{
			ClusterName: name,
			AddrPort:    dnAddr,
			Disabled:    true,
		})
	wantCode(t, err, codes.OK, "UpdateDiskNodeDisabled with no dn_rev at all")
	if reply.GetDnId() != dnId {
		t.Errorf("reply dn_id: got %d, want %d", reply.GetDnId(), dnId)
	}
	dn = &pb.DnConf{}
	if found, err := s.cli.Get(
		ctx, model.DnConfKey(cid, dnAddr), dn,
	); err != nil || !found {
		t.Fatalf("dn_conf after the bypass: found %v, err %v", found, err)
	}
	if !dn.GetDisabled() {
		t.Errorf("the tokenless UpdateDiskNodeDisabled must have written")
	}
	// A disabled DN implies no capacity key (architecture.md, Capacity index
	// keys), so MaintainDnCapacity deleting it is the second, independent witness
	// that the mutation ran.
	if found, err := s.cli.Get(
		ctx, capKey, &pb.DnCapacity{},
	); err != nil {
		t.Fatalf("Get dn_capacity: %v", err)
	} else if found {
		t.Errorf("dn_capacity %s survived the disable", capKey)
	}
	// Skipping the comparison is not bumping: Update*Disabled never bumps
	// (architecture.md, Revision keys and the sync fan-out), so the token
	// GetDiskNode hands out is still the fixture's 2.
	if got := dnTok(t, s, name, dnAddr); got != 2 {
		t.Errorf("dnTok after the tokenless disable: got %d, want 2", got)
	}

	// And presence still works the moment the value is right: the token the
	// node is actually on re-enables it.
	if _, err := s.UpdateDiskNodeDisabled(
		ctx, &pb.UpdateDiskNodeDisabledRequest{
			ClusterName: name,
			AddrPort:    dnAddr,
			Disabled:    false,
			DnRev: &pb.DnRev{
				AddrPort: dnAddr,
				Revision: dnTok(t, s, name, dnAddr),
			},
		}); err != nil {
		t.Fatalf("UpdateDiskNodeDisabled with the matching dn_rev: %v", err)
	}
	dn = &pb.DnConf{}
	if found, err := s.cli.Get(
		ctx, model.DnConfKey(cid, dnAddr), dn,
	); err != nil || !found {
		t.Fatalf("dn_conf after the re-enable: found %v, err %v", found, err)
	}
	if dn.GetDisabled() {
		t.Errorf("the matching-token UpdateDiskNodeDisabled must have written")
	}
}

// testClusterEpoch reads back one cluster's creation_epoch, which is the only
// stored half of the derived cluster_id
// (architecture.md, cluster_id derivation).
func testClusterEpoch(t *testing.T, s *Server, name string) uint64 {
	t.Helper()
	cc := &pb.ClusterConf{}
	found, err := s.cli.Get(
		context.Background(), model.ClusterConfKey(name), cc)
	if err != nil {
		t.Fatalf("Get cluster_conf %q: %v", name, err)
	}
	if !found {
		t.Fatalf("cluster_conf %q not found", name)
	}
	return cc.GetCreationEpoch()
}

// TestNoEtcdFailsTheRun pins dnv-worker.md EU7's rule for a missing binary:
// the test binary, run again with no ETCD_BIN and a PATH that holds no etcd,
// or with an ETCD_BIN that names no file, exits with failure before any test
// runs and says why, instead of skipping the etcd-backed tests and printing
// ok. The child runs no test (-test.run=^$), so a TestMain that went on
// without an etcd would end it with exit status 0.
func TestNoEtcdFailsTheRun(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "etcd")
	dir := t.TempDir()
	unusable := func(bin string) string {
		return fmt.Sprintf("ETCD_BIN=%q is not a readable file", bin)
	}
	for _, tt := range []struct {
		name    string
		etcdBin string
		want    string
	}{
		{"no binary", "", noEtcdMsg},
		{"ETCD_BIN names no file", missing, unusable(missing)},
		{"ETCD_BIN names a directory", dir, unusable(dir)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := []string{"PATH=" + t.TempDir()}
			for _, kv := range os.Environ() {
				if !strings.HasPrefix(kv, "PATH=") &&
					!strings.HasPrefix(kv, "ETCD_BIN=") {
					env = append(env, kv)
				}
			}
			if tt.etcdBin != "" {
				env = append(env, "ETCD_BIN="+tt.etcdBin)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = env
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			err := cmd.Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("a run without etcd ended with %v, want exit "+
					"status 1 (stderr %q)", err, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.want) {
				t.Fatalf("stderr %q does not say %q", stderr.String(), tt.want)
			}
		})
	}
}

// etcdChildEnv puts the re-executed test binary into the child mode of
// TestEtcdDiesWithTheTestBinary.
const etcdChildEnv = "DNV_GATEWAY_ETCD_CHILD"

// etcdChildReady is the line the child prints once its etcd serves.
const etcdChildReady = "etcd ready"

// runEtcdChild is the child mode of TestEtcdDiesWithTheTestBinary: it starts
// an etcd, prints etcdChildReady, and sleeps until it is killed. It never
// returns.
func runEtcdChild() {
	if _, _, err := startEtcd(findEtcdBin()); err != nil {
		fmt.Fprintf(os.Stderr, "cannot start etcd: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(etcdChildReady)
	time.Sleep(time.Hour)
	os.Exit(1)
}

// etcdPidsOf returns the pids of the processes whose arguments name dataDir,
// the etcd that serves from it. A process that has exited and not yet been
// reaped has no arguments left, so it is not among them.
func etcdPidsOf(t *testing.T, dataDir string) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatalf("read /proc: %v", err)
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		if slices.Contains(strings.Split(string(raw), "\x00"), dataDir) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// TestEtcdDiesWithTheTestBinary: the etcd a launcher started dies with the
// test binary that started it, even when that binary is killed and runs no
// cleanup, and the next binary's TestMain removes the data directory the
// killed one left, while the directory of a binary that runs, this one's,
// stays. The first child is this test binary run again in etcdChildEnv's
// mode, killed with SIGKILL once its etcd serves; the second runs no test,
// so it does no more than TestMain does.
func TestEtcdDiesWithTheTestBinary(t *testing.T) {
	child := exec.Command(os.Args[0], "-test.run=^$")
	child.Env = append(os.Environ(), etcdChildEnv+"=1")
	// A run that fails before it kills the child leaves no child behind.
	child.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	child.Stderr = os.Stderr
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatalf("child stdout: %v", err)
	}
	if err := child.Start(); err != nil {
		t.Fatalf("start the child: %v", err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(out).ReadString('\n')
		ready <- strings.TrimSpace(line)
	}()
	select {
	case line := <-ready:
		if line != etcdChildReady {
			t.Fatalf("the child printed %q, want %q", line, etcdChildReady)
		}
	case <-time.After(60 * time.Second):
		t.Fatalf("the child's etcd did not come up")
	}
	dirs, err := filepath.Glob(filepath.Join(os.TempDir(),
		fmt.Sprintf("%s%d-*", etcdDirPrefix, child.Process.Pid)))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("the child's data directories: %v (err %v), want one",
			dirs, err)
	}
	t.Cleanup(func() { os.RemoveAll(dirs[0]) })
	dataDir := filepath.Join(dirs[0], "data")
	pids := etcdPidsOf(t, dataDir)
	if len(pids) != 1 {
		t.Fatalf("processes serving from %s: %v, want one etcd", dataDir, pids)
	}
	t.Cleanup(func() {
		if len(etcdPidsOf(t, dataDir)) > 0 {
			_ = syscall.Kill(pids[0], syscall.SIGKILL)
		}
	})

	if err := child.Process.Kill(); err != nil {
		t.Fatalf("kill the child: %v", err)
	}
	_ = child.Wait()
	deadline := time.Now().Add(10 * time.Second)
	for len(etcdPidsOf(t, dataDir)) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("etcd %d outlived the test binary that started it",
				pids[0])
		}
		time.Sleep(50 * time.Millisecond)
	}

	next := exec.Command(os.Args[0], "-test.run=^$")
	next.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if output, err := next.CombinedOutput(); err != nil {
		t.Fatalf("the next test binary: %v\n%s", err, output)
	}
	if _, err := os.Stat(dirs[0]); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the killed binary's data directory %s is still there "+
			"after the next binary started (stat: %v)", dirs[0], err)
	}
	own, err := filepath.Glob(filepath.Join(os.TempDir(),
		fmt.Sprintf("%s%d-*", etcdDirPrefix, os.Getpid())))
	if err != nil || len(own) == 0 {
		t.Fatalf("this binary's data directory went with the reclaim "+
			"(err %v)", err)
	}
}
