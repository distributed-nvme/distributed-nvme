// Package cdc is dnv-cdc's engine (cdc.md): the etcd watcher over the
// {p} cdc keys (WV1 to WV7), the per-active-host view registry (DS1 to DS11)
// and the NVMe/TCP discovery controller that answers hosts on the well-known
// discovery NQN (NP1 to NP14), every log page it serves beginning with the
// record of the cdc itself (DS12).
//
// It reads etcd through etcdutil and NEVER writes it (WV6), serves and dials
// no dnv-internal gRPC (grpc.md, Wiring), and never calls a dnv_tgt: it is
// dnv's own discovery controller, served straight from etcd, which gives each
// host a log filtered for that host, where a hub of referrals to the
// controller nodes could only redirect (cdc.md, Scope and placement).
package cdc

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
)

// The normative msg strings of cdc.md, Log records. The cdc suite (cdc.md,
// Integration test plan) greps them, so they are constants and never
// formatted.
const (
	msgCdcStarting     = "cdc starting"
	msgScanComplete    = "cdc scan complete"
	msgWatchRestarting = "cdc watch restarting"
	msgEntryApplied    = "cdc entry applied"
	msgEntrySkipped    = "cdc entry skipped"

	msgHostConnected    = "host connected"
	msgHostDisconnected = "host disconnected"
	msgViewChanged      = "view changed"
	msgAenSent          = "aen sent"
	msgPduError         = "pdu error"

	msgCdcStopping = "cdc stopping"
)

// The `cdc entry skipped` reasons of cdc.md, Log records.
const (
	skipMalformedKey   = "malformed_key"
	skipMalformedValue = "malformed_value"
	skipForeignTrType  = "foreign_tr_type"
	skipForeignAdrFam  = "foreign_adr_fam"
)

// The `host disconnected` reasons of cdc.md, Log records.
const (
	reasonClosed    = "closed"
	reasonKeepAlive = "keep_alive"
	reasonPduError  = "pdu_error"
	reasonShutdown  = "shutdown"
)

// ---------------------------------------------------------------------------
// Configuration (CM1)
// ---------------------------------------------------------------------------

// Config is everything cmd/dnv-cdc passes to Run. Every value is already
// validated there (CM2); this package trusts it.
type Config struct {
	// Ranges are the --range digits, each claiming the sixteen shard codes
	// h0…hf (DS2). Non-empty and duplicate-free.
	Ranges []uint32
	// TrType, AdrFam, TrAddr and TrSvcId are the listen endpoint. TrType is
	// always common.DefaultCdcTrType (CM2). AdrFam is reported in no
	// discovery log entry: it describes the LISTEN address, while an entry's
	// record carries the address family of the CN port it names (DS3), and
	// the record of the cdc itself the family of the address its connection
	// reached (DS12).
	TrType  string
	AdrFam  string
	TrAddr  string
	TrSvcId string
	// Endpoints are the etcd endpoints the client was built with. dnv-cdc
	// never dials them itself; they exist for the `cdc starting` record.
	Endpoints []string
	// RescanInterval overrides common.DefaultCdcRescanInterval (WV5). Zero
	// means the default; only the unit tests set it.
	RescanInterval time.Duration
	// FullReadInterval overrides common.DefaultCdcFullReadInterval (WV7).
	// Zero means the default; only the unit tests set it.
	FullReadInterval time.Duration
}

// listenAddr is the (TrAddr, TrSvcId) pair as a dial string.
func (c Config) listenAddr() string {
	return net.JoinHostPort(c.TrAddr, c.TrSvcId)
}

// rescanInterval is WV5's retry cadence.
func (c Config) rescanInterval() time.Duration {
	if c.RescanInterval > 0 {
		return c.RescanInterval
	}
	return common.DefaultCdcRescanInterval * time.Second
}

// fullReadInterval is WV7's cadence.
func (c Config) fullReadInterval() time.Duration {
	if c.FullReadInterval > 0 {
		return c.FullReadInterval
	}
	return common.DefaultCdcFullReadInterval * time.Second
}

// rangeStrings renders the owned ranges for the `cdc starting` record, in the
// hex spelling --range uses.
func (c Config) rangeStrings() []string {
	out := make([]string, 0, len(c.Ranges))
	for _, digit := range c.Ranges {
		out = append(out, fmt.Sprintf("%x", digit))
	}
	return out
}

// ---------------------------------------------------------------------------
// Clock (testability)
// ---------------------------------------------------------------------------

// clock is the package's source of time for every timer the unit tests drive:
// the pre-Connect and keep-alive deadlines of NP10, the rescan cadence of WV5,
// the full-read cadence of WV7 and the one-minute timer of CM4's first-scan
// wait all go through it, so those tests drive them without sleeping. NP1's
// acceptRetryDelay pause and NP13's socketWriteTimeout deadline call time
// directly (NP1, NP13). timer is after with a stop, for a timer whose wait
// usually ends on something else, as WV7's does at every watch failure.
type clock interface {
	now() time.Time
	after(d time.Duration) <-chan time.Time
	timer(d time.Duration) (<-chan time.Time, func())
}

// realClock is the production clock.
type realClock struct{}

func (realClock) now() time.Time { return time.Now() }

func (realClock) after(d time.Duration) <-chan time.Time { return time.After(d) }

func (realClock) timer(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTimer(d)
	return t.C, func() { t.Stop() }
}

// ---------------------------------------------------------------------------
// Dependencies
// ---------------------------------------------------------------------------

// etcdStore is the etcd surface this package uses (EU2, EU3).
// *etcdutil.Client implements it as-is; the unit tests substitute an in-memory
// fake. There is no write method on purpose: WV6 forbids one.
type etcdStore interface {
	Range(ctx context.Context, prefix string) ([]etcdutil.KV, int64, error)
	Decode(ctx context.Context, kv etcdutil.KV, msg proto.Message) error
	WatchTyped(
		ctx context.Context,
		prefix string,
		fromRev int64,
		newMsg func() proto.Message,
	) (<-chan etcdutil.Event, <-chan error)
}

// deps is what the watcher, the registry and the server share.
type deps struct {
	cfg   Config
	store etcdStore
	clk   clock
}

// ---------------------------------------------------------------------------
// Run (CM3, CM4, CM5)
// ---------------------------------------------------------------------------

// Run starts the three parts of one dnv-cdc instance and blocks until ctx
// ends (CM4): the listener first, so that a busy port fails the process
// before the watcher exists; then the watcher; then, once the watcher's first
// scan has landed, the accept loop. Before that scan the registry holds
// no state at all, and a host answered out of it would be told there are no
// subsystems.
//
// On shutdown it stops accepting, closes every connection, joins the watcher
// and closes the etcd client, then logs `cdc stopping` (CM5) — also when the
// first scan never landed. It returns an error only when the listener could
// not be opened — nothing about a shutdown is an error.
func Run(ctx context.Context, cli *etcdutil.Client, cfg Config) error {
	d := &deps{cfg: cfg, store: cli, clk: realClock{}}
	slog.InfoContext(ctx, msgCdcStarting,
		slog.String("version", common.BuildVersion()),
		slog.Any("ranges", cfg.rangeStrings()),
		slog.Any("endpoints", cfg.Endpoints),
		slog.String("tr_addr", cfg.TrAddr),
		slog.String("tr_svc_id", cfg.TrSvcId),
	)
	reg := newRegistry()
	srv, err := newServer(ctx, d, reg)
	if err != nil {
		// At Info here and at the stop below: a stop-time event dnv-cdc
		// cannot act on (log.md R6).
		if closeErr := cli.Close(); closeErr != nil {
			slog.InfoContext(ctx, "etcd client close failed",
				slog.String("error", closeErr.Error()),
			)
		}
		return err
	}
	runInstance(ctx, srv)

	if err := cli.Close(); err != nil {
		slog.InfoContext(ctx, "etcd client close failed",
			slog.String("error", err.Error()),
		)
	}
	slog.InfoContext(ctx, msgCdcStopping)
	return nil
}

// firstScanLogInterval is how often an instance whose first scan has not
// landed repeats `cdc waiting for first scan` (CM4).
const firstScanLogInterval = time.Minute

// runInstance is Run between opening the listener and closing the etcd
// client: the watcher, and once its first scan has landed the accept loop,
// until ctx ends and both have stopped (CM4). A shutdown before that scan
// closes the listener without ever accepting: the hosts waiting in its
// backlog are dropped unanswered rather than served a log built from nothing.
func runInstance(ctx context.Context, srv *server) {
	w := newWatcher(srv.deps, srv.reg, srv.deps.cfg.Ranges)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		w.run(ctx)
	}()

	if awaitFirstScan(ctx, srv.deps.clk, w.scanned) {
		srv.run(ctx)
	} else {
		_ = srv.ln.Close()
	}
	wg.Wait()
}

// awaitFirstScan blocks until scanned is closed and reports true, or until
// ctx ends and reports false. Every minute it is still waiting it logs `cdc
// waiting for first scan` at Error (CM4): an instance whose etcd does not
// answer serves nobody, and that must not be silent.
func awaitFirstScan(
	ctx context.Context,
	clk clock,
	scanned <-chan struct{},
) bool {
	for {
		select {
		case <-scanned:
			return true
		case <-ctx.Done():
			return false
		case <-clk.after(firstScanLogInterval):
			slog.ErrorContext(ctx, "cdc waiting for first scan")
		}
	}
}

// endpointSerial derives Identify's SN from the listen endpoint (NP7): a
// stable, 16 character hex digest, so two twins of one range are told apart in
// a host's controller listing while one instance keeps the same serial across
// restarts.
func endpointSerial(trAddr string, trSvcId string) string {
	h := fnv.New64a()
	// hash.Hash.Write never returns an error.
	h.Write([]byte(trAddr))
	h.Write([]byte(":"))
	h.Write([]byte(trSvcId))
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], h.Sum64())
	return hex.EncodeToString(raw[:])
}
