package cnagent

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// Probe (cnagent.md CN28) is what one pass reads of the node's dnv_tgt with
// read methods only: dnv_tgt_get_info and the listings of every object kind
// the agent builds (bdev_get_bdevs, bdev_nvme_get_controllers, dnv_mirror_get,
// dnv_concat_get, bdev_lvol_get_lvstores, dnv_gate_get, nvmf_get_subsystems,
// dnv_stripe_get, dnv_stripe_view_get), read at once when the pass begins,
// and, as a step asks, the lvols of a store and the listeners of a subsystem.
// A step that changes an object reads it again (Refresh*) or notes what the
// call answered (Note*, Forget*), so the probe follows the pass.
//
// A listing that did not answer is recorded and never read as empty: a
// lookup in it answers known false, and a sweep removes nothing on it
// (Failures). Safe for concurrent use: the slices of a pool build at once.
type Probe struct {
	c   *tgt.Client
	ctx context.Context

	// Info is dnv_tgt_get_info's answer, nil with InfoErr when it did not
	// answer.
	Info    *tgt.TgtInfo
	InfoErr error

	mu         sync.Mutex
	bdevs      listing[tgt.Bdev]
	aliases    map[string]string
	ctrlrs     listing[tgt.NvmeController]
	mirrors    listing[tgt.MirrorStatus]
	concats    listing[tgt.ConcatStatus]
	stores     listing[tgt.Lvstore]
	gates      listing[tgt.GateStatus]
	subsystems listing[tgt.NvmfSubsystem]
	stripes    listing[tgt.StripeStatus]
	views      listing[tgt.StripeStatus]
	lvols      map[string]*listing[tgt.Lvol]
	listeners  map[string]*listing[tgt.NvmfListener]
}

// listing is one listing of a probe: its objects by name, or the error of
// the call that did not answer.
type listing[T any] struct {
	what   string
	byName map[string]*T
	err    error
}

func newListing[T any](what string, list []T, err error,
	name func(*T) string) listing[T] {
	l := listing[T]{what: what, err: err}
	if err != nil {
		return l
	}
	l.byName = make(map[string]*T, len(list))
	for i := range list {
		l.byName[name(&list[i])] = &list[i]
	}
	return l
}

// get is the named object and whether the listing answered.
func (l *listing[T]) get(name string) (*T, bool) {
	if l.err != nil {
		return nil, false
	}
	return l.byName[name], true
}

// names lists every name, sorted, or the listing's error.
func (l *listing[T]) names() ([]string, error) {
	if l.err != nil {
		return nil, l.err
	}
	out := make([]string, 0, len(l.byName))
	for name := range l.byName {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// set notes an object, or its absence for nil; a listing that did not
// answer stays unanswered.
func (l *listing[T]) set(name string, obj *T) {
	if l.err != nil {
		return
	}
	if obj == nil {
		delete(l.byName, name)
		return
	}
	l.byName[name] = obj
}

// Listing names, as the probe's failures and the sweep's verdict name them.
const (
	ListingInfo       = tgt.MethodDnvTgtGetInfo
	ListingBdevs      = tgt.MethodBdevGetBdevs
	ListingCtrlrs     = tgt.MethodBdevNvmeGetControllers
	ListingMirrors    = tgt.MethodDnvMirrorGet
	ListingConcats    = tgt.MethodDnvConcatGet
	ListingStores     = tgt.MethodBdevLvolGetLvstores
	ListingGates      = tgt.MethodDnvGateGet
	ListingSubsystems = tgt.MethodNvmfGetSubsystems
	ListingStripes    = tgt.MethodDnvStripeGet
	ListingViews      = tgt.MethodDnvStripeViewGet
)

// NewProbe reads the node: dnv_tgt_get_info and every listing, at once, on
// ctx, which is a pass's ctx for dnv_tgt (never a gRPC call's).
func NewProbe(ctx context.Context, c *tgt.Client) *Probe {
	p := &Probe{c: c, ctx: ctx}
	p.read()
	return p
}

// read makes every listing again, in parallel: the client carries
// concurrent calls.
func (p *Probe) read() {
	var wg sync.WaitGroup
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f()
		}()
	}
	var (
		info       *tgt.TgtInfo
		infoErr    error
		bdevs      []tgt.Bdev
		bdevsErr   error
		ctrlrs     []tgt.NvmeController
		ctrlrsErr  error
		mirrors    []tgt.MirrorStatus
		mirrorsErr error
		concats    []tgt.ConcatStatus
		concatsErr error
		stores     []tgt.Lvstore
		storesErr  error
		gates      []tgt.GateStatus
		gatesErr   error
		subs       []tgt.NvmfSubsystem
		subsErr    error
		stripes    []tgt.StripeStatus
		stripesErr error
		views      []tgt.StripeStatus
		viewsErr   error
	)
	ctx, c := p.ctx, p.c
	run(func() { info, infoErr = c.DnvTgtGetInfo(ctx) })
	run(func() { bdevs, bdevsErr = c.BdevGetBdevs(ctx, "") })
	run(func() { ctrlrs, ctrlrsErr = c.BdevNvmeGetControllers(ctx, "") })
	run(func() { mirrors, mirrorsErr = c.DnvMirrorGet(ctx, "") })
	run(func() { concats, concatsErr = c.DnvConcatGet(ctx, "") })
	run(func() { stores, storesErr = c.BdevLvolGetLvstores(ctx, tgt.LvstoreRef{}) })
	run(func() { gates, gatesErr = c.DnvGateGet(ctx, "") })
	run(func() { subs, subsErr = c.NvmfGetSubsystems(ctx, "") })
	run(func() { stripes, stripesErr = c.DnvStripeGet(ctx, "") })
	run(func() { views, viewsErr = c.DnvStripeViewGet(ctx, "") })
	wg.Wait()

	p.mu.Lock()
	defer p.mu.Unlock()
	p.Info, p.InfoErr = info, infoErr
	p.bdevs = newListing(ListingBdevs, bdevs, bdevsErr,
		func(b *tgt.Bdev) string { return b.Name })
	p.aliases = map[string]string{}
	for _, b := range p.bdevs.byName {
		for _, a := range b.Aliases {
			p.aliases[a] = b.Name
		}
	}
	p.ctrlrs = newListing(ListingCtrlrs, ctrlrs, ctrlrsErr,
		func(c *tgt.NvmeController) string { return c.Name })
	p.mirrors = newListing(ListingMirrors, mirrors, mirrorsErr,
		func(m *tgt.MirrorStatus) string { return m.Name })
	p.concats = newListing(ListingConcats, concats, concatsErr,
		func(c *tgt.ConcatStatus) string { return c.Name })
	p.stores = newListing(ListingStores, stores, storesErr,
		func(s *tgt.Lvstore) string { return s.Name })
	p.gates = newListing(ListingGates, gates, gatesErr,
		func(g *tgt.GateStatus) string { return g.Name })
	p.subsystems = newListing(ListingSubsystems, subs, subsErr,
		func(s *tgt.NvmfSubsystem) string { return s.NQN })
	p.stripes = newListing(ListingStripes, stripes, stripesErr,
		func(s *tgt.StripeStatus) string { return s.Name })
	p.views = newListing(ListingViews, views, viewsErr,
		func(s *tgt.StripeStatus) string { return s.Name })
	p.lvols = map[string]*listing[tgt.Lvol]{}
	p.listeners = map[string]*listing[tgt.NvmfListener]{}
}

// Refresh reads every listing again.
func (p *Probe) Refresh() { p.read() }

// ok reports whether dnv_tgt answered dnv_tgt_get_info: a pass whose probe
// it did not answer builds nothing.
func (p *Probe) ok() bool { return p.InfoErr == nil && p.Info != nil }

// ListingFailure is one listing of a probe that did not answer.
type ListingFailure struct {
	What string
	Err  error
}

// Failures are the listings that did not answer, in a fixed order, the
// lvols of stores and the listeners of subsystems a step read included.
func (p *Probe) Failures() []ListingFailure {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []ListingFailure
	if p.InfoErr != nil {
		out = append(out, ListingFailure{ListingInfo, p.InfoErr})
	}
	for _, e := range []struct {
		what string
		err  error
	}{
		{p.bdevs.what, p.bdevs.err}, {p.ctrlrs.what, p.ctrlrs.err},
		{p.mirrors.what, p.mirrors.err}, {p.concats.what, p.concats.err},
		{p.stores.what, p.stores.err}, {p.gates.what, p.gates.err},
		{p.subsystems.what, p.subsystems.err},
		{p.stripes.what, p.stripes.err}, {p.views.what, p.views.err},
	} {
		if e.err != nil {
			out = append(out, ListingFailure{e.what, e.err})
		}
	}
	for _, name := range sortedKeysOf(p.lvols) {
		if err := p.lvols[name].err; err != nil {
			out = append(out, ListingFailure{
				tgt.MethodBdevLvolGetLvols + " " + name, err})
		}
	}
	for _, nqn := range sortedKeysOf(p.listeners) {
		if err := p.listeners[nqn].err; err != nil {
			out = append(out, ListingFailure{
				tgt.MethodNvmfSubsystemGetListeners + " " + nqn, err})
		}
	}
	return out
}

func sortedKeysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------------
// Lookups: (object, known); known is false when the listing did not answer
// ---------------------------------------------------------------------------

// Bdev is the bdev named or aliased name.
func (p *Probe) Bdev(name string) (*tgt.Bdev, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b, known := p.bdevs.get(name); b != nil || !known {
		return b, known
	}
	if real, ok := p.aliases[name]; ok {
		return p.bdevs.get(real)
	}
	return nil, true
}

func (p *Probe) Ctrlr(name string) (*tgt.NvmeController, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ctrlrs.get(name)
}

func (p *Probe) Mirror(name string) (*tgt.MirrorStatus, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mirrors.get(name)
}

func (p *Probe) Concat(name string) (*tgt.ConcatStatus, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.concats.get(name)
}

func (p *Probe) Store(name string) (*tgt.Lvstore, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stores.get(name)
}

func (p *Probe) Gate(name string) (*tgt.GateStatus, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gates.get(name)
}

func (p *Probe) Subsystem(nqn string) (*tgt.NvmfSubsystem, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.subsystems.get(nqn)
}

func (p *Probe) Stripe(name string) (*tgt.StripeStatus, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stripes.get(name)
}

func (p *Probe) View(name string) (*tgt.StripeStatus, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.views.get(name)
}

// ---------------------------------------------------------------------------
// Name lists, for the sweep and the teardowns: an error when the listing
// did not answer
// ---------------------------------------------------------------------------

func (p *Probe) BdevNames() ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bdevs.names()
}

func (p *Probe) CtrlrNames() ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ctrlrs.names()
}

func (p *Probe) MirrorNames() ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mirrors.names()
}

func (p *Probe) ConcatNames() ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.concats.names()
}

func (p *Probe) StoreNames() ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stores.names()
}

func (p *Probe) GateNames() ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gates.names()
}

func (p *Probe) SubsystemNqns() ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.subsystems.names()
}

func (p *Probe) StripeNames() ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stripes.names()
}

func (p *Probe) ViewNames() ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.views.names()
}

// ---------------------------------------------------------------------------
// Per-object reads made as a step asks
// ---------------------------------------------------------------------------

// Lvols are the lvols of store lvs by alias ("<store>/<lvol>"), read once
// per probe; a store the store listing does not hold has none, with no
// call. An error is a read that did not answer.
func (p *Probe) Lvols(lvs string) (map[string]*tgt.Lvol, error) {
	p.mu.Lock()
	if l, ok := p.lvols[lvs]; ok {
		p.mu.Unlock()
		return l.byName, l.err
	}
	st, known := p.stores.get(lvs)
	p.mu.Unlock()
	if !known {
		return nil, fmt.Errorf("%s did not answer", ListingStores)
	}
	if st == nil {
		return map[string]*tgt.Lvol{}, nil
	}
	return p.RefreshLvols(lvs)
}

// RefreshLvols reads the lvols of store lvs again.
func (p *Probe) RefreshLvols(lvs string) (map[string]*tgt.Lvol, error) {
	list, err := p.c.BdevLvolGetLvols(p.ctx, tgt.BdevLvolGetLvolsParams{LvsName: lvs})
	if err != nil && tgt.IsNotFound(err) {
		list, err = nil, nil
	}
	l := newListing(tgt.MethodBdevLvolGetLvols+" "+lvs, list, err,
		func(v *tgt.Lvol) string {
			if v.Alias != "" {
				return v.Alias
			}
			return lvs + "/" + v.Name
		})
	p.mu.Lock()
	p.lvols[lvs] = &l
	p.mu.Unlock()
	return l.byName, l.err
}

// Listeners are the listeners of subsystem nqn with their ANA states, read
// once per probe; a subsystem the listing does not hold has none.
func (p *Probe) Listeners(nqn string) ([]*tgt.NvmfListener, error) {
	p.mu.Lock()
	if l, ok := p.listeners[nqn]; ok {
		p.mu.Unlock()
		return listenerList(l)
	}
	sub, known := p.subsystems.get(nqn)
	p.mu.Unlock()
	if !known {
		return nil, fmt.Errorf("%s did not answer", ListingSubsystems)
	}
	if sub == nil {
		return nil, nil
	}
	return p.RefreshListeners(nqn)
}

// RefreshListeners reads the listeners of subsystem nqn again.
func (p *Probe) RefreshListeners(nqn string) ([]*tgt.NvmfListener, error) {
	list, err := p.c.NvmfSubsystemGetListeners(p.ctx, nqn)
	if err != nil && tgt.IsNotFound(err) {
		list, err = nil, nil
	}
	l := listing[tgt.NvmfListener]{
		what:   tgt.MethodNvmfSubsystemGetListeners + " " + nqn,
		err:    err,
		byName: map[string]*tgt.NvmfListener{},
	}
	for i := range list {
		a := list[i].Address
		l.byName[strings.Join([]string{a.Trtype, a.Traddr, a.Trsvcid}, " ")] =
			&list[i]
	}
	p.mu.Lock()
	p.listeners[nqn] = &l
	p.mu.Unlock()
	return listenerList(&l)
}

func listenerList(l *listing[tgt.NvmfListener]) ([]*tgt.NvmfListener, error) {
	if l.err != nil {
		return nil, l.err
	}
	keys := sortedKeysOf(l.byName)
	out := make([]*tgt.NvmfListener, 0, len(keys))
	for _, k := range keys {
		out = append(out, l.byName[k])
	}
	return out, nil
}

// refreshOne reads one object of a listing again with its lookup by name
// (nil, nil when dnv_tgt has none) and notes the answer; an error leaves
// the listing as it was.
func refreshOne[T any](p *Probe, l *listing[T], name string,
	get func(context.Context, string) (*T, error)) (*T, error) {
	obj, err := get(p.ctx, name)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	l.set(name, obj)
	p.mu.Unlock()
	return obj, nil
}

func (p *Probe) RefreshBdev(name string) (*tgt.Bdev, error) {
	b, err := refreshOne(p, &p.bdevs, name, p.c.GetBdev)
	if err == nil && b != nil && b.Name != name {
		p.mu.Lock()
		p.bdevs.set(b.Name, b)
		p.bdevs.set(name, nil)
		for _, a := range b.Aliases {
			p.aliases[a] = b.Name
		}
		p.mu.Unlock()
	}
	return b, err
}

func (p *Probe) RefreshCtrlr(name string) (*tgt.NvmeController, error) {
	return refreshOne(p, &p.ctrlrs, name, p.c.GetNvmeController)
}

func (p *Probe) RefreshMirror(name string) (*tgt.MirrorStatus, error) {
	return refreshOne(p, &p.mirrors, name, p.c.GetMirror)
}

func (p *Probe) RefreshConcat(name string) (*tgt.ConcatStatus, error) {
	return refreshOne(p, &p.concats, name, p.c.GetConcat)
}

func (p *Probe) RefreshStore(name string) (*tgt.Lvstore, error) {
	st, err := refreshOne(p, &p.stores, name, p.c.GetLvstore)
	if err == nil {
		p.mu.Lock()
		delete(p.lvols, name)
		p.mu.Unlock()
	}
	return st, err
}

func (p *Probe) RefreshGate(name string) (*tgt.GateStatus, error) {
	return refreshOne(p, &p.gates, name, p.c.GetGate)
}

func (p *Probe) RefreshSubsystem(nqn string) (*tgt.NvmfSubsystem, error) {
	sub, err := refreshOne(p, &p.subsystems, nqn, p.c.GetSubsystem)
	if err == nil {
		p.mu.Lock()
		delete(p.listeners, nqn)
		p.mu.Unlock()
	}
	return sub, err
}

func (p *Probe) RefreshStripe(name string) (*tgt.StripeStatus, error) {
	return refreshOne(p, &p.stripes, name, p.c.GetStripe)
}

func (p *Probe) RefreshView(name string) (*tgt.StripeStatus, error) {
	return refreshOne(p, &p.views, name, p.c.GetStripeView)
}

// ---------------------------------------------------------------------------
// Notes of what a call answered, so that no read is needed
// ---------------------------------------------------------------------------

func (p *Probe) NoteGate(name string, st *tgt.GateStatus) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gates.set(name, st)
}

func (p *Probe) NoteStore(name string, st *tgt.Lvstore) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stores.set(name, st)
	delete(p.lvols, name)
}

func (p *Probe) NoteSubsystem(nqn string, sub *tgt.NvmfSubsystem) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.subsystems.set(nqn, sub)
	delete(p.listeners, nqn)
}

func (p *Probe) NoteCtrlr(name string, c *tgt.NvmeController) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ctrlrs.set(name, c)
}

func (p *Probe) NoteMirror(name string, st *tgt.MirrorStatus) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mirrors.set(name, st)
}

func (p *Probe) NoteConcat(name string, st *tgt.ConcatStatus) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.concats.set(name, st)
}

func (p *Probe) NoteStripe(name string, st *tgt.StripeStatus) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stripes.set(name, st)
}

func (p *Probe) NoteView(name string, st *tgt.StripeStatus) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.views.set(name, st)
}

// Forget notes an object of a listing gone, by the listing's name.
func (p *Probe) Forget(listingName, name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch listingName {
	case ListingBdevs:
		p.bdevs.set(name, nil)
	case ListingCtrlrs:
		p.ctrlrs.set(name, nil)
	case ListingMirrors:
		p.mirrors.set(name, nil)
	case ListingConcats:
		p.concats.set(name, nil)
	case ListingStores:
		p.stores.set(name, nil)
		delete(p.lvols, name)
	case ListingGates:
		p.gates.set(name, nil)
	case ListingSubsystems:
		p.subsystems.set(name, nil)
		delete(p.listeners, name)
	case ListingStripes:
		p.stripes.set(name, nil)
	case ListingViews:
		p.views.set(name, nil)
	}
}
