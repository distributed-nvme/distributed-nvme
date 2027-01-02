//go:build dnvtest

package dnagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"sync"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The test hook of the dnvtest build (DN49; CM7): a wrap
// file, read at the start of every converge, maps a side's alias to {"kind":
// "error"} or {"kind": "delay"}, and "disk" to {"kind": "error"}. Before a
// side's export, the converge makes the side's wrapper over its lvol if it is
// absent, an error bdev (bdev_error_create, named EE_<alias>) or a delay bdev
// of every latency 0 (bdev_delay_create, named dnv-{c}-{dn}-dl-{sp}-{side}),
// and exports the wrapper instead; before the side's lvol is deleted, its
// wrapper is. The disk's error bdev goes over the store base, the disk bdev
// or under --blk4k its adapter: the store is looked for, loaded and made on
// EE_<store base>. A wrapper over a side
// is made again after a restart of dnv_tgt, once the store is loaded; the test
// drives its faults with the test build's own calls (bdev_error_inject_error,
// bdev_delay_update_latency). The product build has none of this
// (testhooks_off.go).

// The kinds of a wrap file's entry, and its key for the disk.
const (
	wrapKindError = "error"
	wrapKindDelay = "delay"
	wrapKeyDisk   = "disk"
)

// wrapSpec is one entry of the wrap file.
type wrapSpec struct {
	Kind string `json:"kind"`
}

// testHooks are the dnvtest build's hooks: the wrap file and what its last
// read found.
type testHooks struct {
	wrapFile string
	mu       sync.Mutex
	wraps    map[string]wrapSpec
}

// SetTestWrapFile names the wrap file (--test-wrap-file); "" turns the hook
// off.
func (s *DnAgentServer) SetTestWrapFile(path string) {
	s.hooks.mu.Lock()
	defer s.hooks.mu.Unlock()
	s.hooks.wrapFile = path
}

// msgWrapFileUnread is the record of a wrap file that does not read or
// decode: the converge keeps the entries of the last one that did.
const msgWrapFileUnread = "dn test wrap file unread"

// readTestHooks reads the wrap file; one that is absent holds no entry.
func (s *DnAgentServer) readTestHooks(ctx context.Context) {
	s.hooks.mu.Lock()
	path := s.hooks.wrapFile
	s.hooks.mu.Unlock()
	if path == "" {
		return
	}
	cctx, cancel := agent.CmdCtx(ctx)
	data, err := s.oc.ReadFile(cctx, path)
	cancel()
	wraps := map[string]wrapSpec{}
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		slog.WarnContext(ctx, msgWrapFileUnread, slog.String("path", path),
			slog.String("error", err.Error()))
		return
	case strings.TrimSpace(data) != "":
		if err := json.Unmarshal([]byte(data), &wraps); err != nil {
			slog.WarnContext(ctx, msgWrapFileUnread,
				slog.String("path", path), slog.String("error", err.Error()))
			return
		}
	}
	s.hooks.mu.Lock()
	s.hooks.wraps = wraps
	s.hooks.mu.Unlock()
}

// wrapOf is the wrap file's entry for key.
func (s *DnAgentServer) wrapOf(key string) (wrapSpec, bool) {
	s.hooks.mu.Lock()
	defer s.hooks.mu.Unlock()
	spec, ok := s.hooks.wraps[key]
	return spec, ok
}

// delayWrapName is the delay bdev over a side.
func delayWrapName(d dnIds, spId, sideId uint64) string {
	return fmt.Sprintf("%s-%016x-%016x-dl-%016x-%016x", common.DnvPrefix,
		d.c, d.dn, spId, sideId)
}

// wrapBaseOf is the side alias a wrapper bdev of the disk node d is made
// over, when name is one.
func wrapBaseOf(d dnIds, name string) (string, bool) {
	if base, ok := strings.CutPrefix(name, tgt.ErrorBdevPrefix); ok &&
		strings.HasPrefix(base, d.storeName()+"/") {
		return base, true
	}
	var c, dn, spId, sideId uint64
	if n, err := fmt.Sscanf(name, common.DnvPrefix+"-%016x-%016x-dl-%016x-%016x",
		&c, &dn, &spId, &sideId); err == nil && n == 4 && c == d.c &&
		dn == d.dn && delayWrapName(d, spId, sideId) == name {
		return d.sideAlias(spId, sideId), true
	}
	return "", false
}

// storeBaseOf is the bdev the store sits on under the wrap file's "disk"
// entry: the error bdev over base, made if absent. An error bdev over base
// left from an earlier entry stays the store's base.
func (s *DnAgentServer) storeBaseOf(
	ctx context.Context,
	_ dnIds,
	l *listing,
	base string,
	mutate bool,
) (string, string) {
	name := tgt.ErrorBdevPrefix + base
	if l.bdevs[name] != nil {
		return name, ""
	}
	spec, ok := s.wrapOf(wrapKeyDisk)
	if !ok {
		return base, ""
	}
	if spec.Kind != wrapKindError {
		return "", fmt.Sprintf("the wrap file's %q entry is of kind %q: "+
			"the disk takes %q", wrapKeyDisk, spec.Kind, wrapKindError)
	}
	if !mutate {
		return "", "the disk's error bdev " + name + " is not made"
	}
	if err := s.tgt.BdevErrorCreate(ctx,
		tgt.BdevErrorCreateParams{BaseName: base}); err != nil {
		return "", fmt.Sprintf("bdev_error_create over %s: %v", base, err)
	}
	s.listBdevs(ctx, l)
	if l.bdevs[name] == nil {
		return "", name + " made, but not listed"
	}
	return name, ""
}

// storeBaseAccepted takes, as the bdev the disk node's store lies on, its
// store base or the disk's error bdev over it.
func storeBaseAccepted(d dnIds, base string) bool {
	return base == d.storeBase() || base == tgt.ErrorBdevPrefix+d.storeBase()
}

// wrapSide is the bdev the side's namespace is: its wrapper when one stands
// or the wrap file names one (made if absent), else its alias.
func (s *DnAgentServer) wrapSide(
	ctx context.Context,
	d dnIds,
	l *listing,
	req *pb.SyncupSideRequest,
	_ *tgt.Lvol,
	mutate bool,
) (string, error) {
	spId, _, sideId := sideIds(req)
	alias := d.sideAlias(spId, sideId)
	errName := tgt.ErrorBdevPrefix + alias
	delayName := delayWrapName(d, spId, sideId)
	for _, name := range []string{errName, delayName} {
		if l.bdevs[name] != nil {
			return name, nil
		}
	}
	spec, ok := s.wrapOf(alias)
	if !ok || !mutate {
		return alias, nil
	}
	var err error
	name := errName
	switch spec.Kind {
	case wrapKindError:
		err = s.tgt.BdevErrorCreate(ctx,
			tgt.BdevErrorCreateParams{BaseName: alias})
	case wrapKindDelay:
		name = delayName
		_, err = s.tgt.BdevDelayCreate(ctx, tgt.BdevDelayCreateParams{
			Name: delayName, BaseBdevName: alias})
	default:
		return "", fmt.Errorf("the wrap file's entry for %s is of kind %q: "+
			"the kinds are %q and %q", alias, spec.Kind, wrapKindError,
			wrapKindDelay)
	}
	if err != nil {
		return "", fmt.Errorf("test wrapper %s over %s: %w", name, alias, err)
	}
	s.listBdevs(ctx, l)
	if l.bdevs[name] == nil {
		return "", fmt.Errorf("test wrapper %s made, but not listed", name)
	}
	slog.InfoContext(ctx, "dn test wrapper made", slog.String("bdev", name),
		slog.String("side", alias))
	return name, nil
}

// unwrapSide deletes the wrappers over a side, before its lvol goes. One
// that is gone already counts as deleted.
func (s *DnAgentServer) unwrapSide(
	ctx context.Context,
	d dnIds,
	l *listing,
	spId, sideId uint64,
) error {
	alias := d.sideAlias(spId, sideId)
	if name := tgt.ErrorBdevPrefix + alias; l.bdevs[name] != nil {
		if err := s.tgt.BdevErrorDelete(ctx, name); err != nil &&
			!tgt.IsNotFound(err) {
			return fmt.Errorf("bdev_error_delete %s: %w", name, err)
		}
		delete(l.bdevs, name)
	}
	if name := delayWrapName(d, spId, sideId); l.bdevs[name] != nil {
		if err := s.tgt.BdevDelayDelete(ctx, name); err != nil &&
			!tgt.IsNotFound(err) {
			return fmt.Errorf("bdev_delay_delete %s: %w", name, err)
		}
		delete(l.bdevs, name)
	}
	return nil
}
