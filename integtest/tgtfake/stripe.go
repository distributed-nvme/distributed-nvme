package tgtfake

import (
	"encoding/json"
	"math"
	"math/bits"
	"syscall"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The dnv_stripe module (dataplane/stripe): a stripe over 2 to 32 members
// of one size in units of a power of two, and the member views a clone
// reads one member of a source stripe through. The RPCs, their checks,
// error codes and texts follow dataplane/stripe/module/dnv_stripe_rpc.c and
// dnv_stripe.c. A member's hot-remove closes it at once (the module marks it
// removed, then its detach closes it). An abstract IO at offset 0 of a
// stripe lands on member 0; a view reads its source and takes no write.

const (
	modStripe = "dnv_stripe"

	stripeMinMembers  = 2
	stripeMaxMembers  = 32
	stripeMinUnit     = 4096
	stripeMaxUnit     = 1 << 20
	stripeDefaultUnit = 1 << 20
	stripeMaxRow      = 4 << 20

	stripeKindStripe = "stripe"
	stripeKindView   = "view"
)

type stripeModule struct {
	byName map[string]*stripe
	order  []*stripe
}

func (f *Fake) stripes() *stripeModule { return moduleState[*stripeModule](f, modStripe) }

// stripe is a stripe or a member view (kind).
type stripe struct {
	name       string
	kind       string
	b          *bdev
	blockSize  uint32
	unitBlocks uint64
	n          uint32
	index      uint32
	sizeBlocks uint64
	members    []*stripeMember
	deleting   bool
}

// stripeMember is a stripe's member, or a view's source.
type stripeMember struct {
	bdev      string
	d         *desc
	state     string
	numBlocks uint64
}

func init() {
	register(tgt.MethodDnvStripeCreate, dnvStripeCreate)
	register(tgt.MethodDnvStripeDelete, func(f *Fake, p json.RawMessage) (any, error) {
		return dnvStripeDelete(f, p, stripeKindStripe)
	})
	register(tgt.MethodDnvStripeGet, func(f *Fake, p json.RawMessage) (any, error) {
		return dnvStripeGet(f, p, stripeKindStripe)
	})
	register(tgt.MethodDnvStripeViewCreate, dnvStripeViewCreate)
	register(tgt.MethodDnvStripeViewDelete, func(f *Fake, p json.RawMessage) (any, error) {
		return dnvStripeDelete(f, p, stripeKindView)
	})
	register(tgt.MethodDnvStripeViewGet, func(f *Fake, p json.RawMessage) (any, error) {
		return dnvStripeGet(f, p, stripeKindView)
	})
	registerModule(modStripe, func(*Fake) any { return &stripeModule{byName: map[string]*stripe{}} })
}

// product is the bdev's product name, and the key of its driver_specific.
func (s *stripe) product() string {
	if s.kind == stripeKindView {
		return "dnv_stripe_view"
	}
	return "dnv_stripe"
}

// stripeCheckName is dnv_stripe_check_name: a name no stripe, view or bdev
// holds.
func (f *Fake) stripeCheckName(name, kind string) error {
	if name == "" {
		return errnof(syscall.EINVAL, "a %s needs a name", kind)
	}
	if f.stripes().byName[name] != nil || f.nameTaken(name) {
		return errnof(syscall.EEXIST, "a bdev named %s exists", name)
	}
	return nil
}

// stripeCheckGeometry is dnv_stripe_check_geometry: n members (a view's
// count) and the unit.
func stripeCheckGeometry(n uint64, unit uint64) error {
	switch {
	case n < stripeMinMembers:
		return errnof(syscall.EINVAL, "a stripe needs %d to %d members (got %d); with one slice the gate's "+
			"base is the lvol", stripeMinMembers, stripeMaxMembers, n)
	case n > stripeMaxMembers:
		return errnof(syscall.E2BIG, "a stripe takes at most %d members (got %d)", stripeMaxMembers, n)
	case unit < stripeMinUnit || unit > stripeMaxUnit || unit&(unit-1) != 0:
		return errnof(syscall.EINVAL, "the unit %d is not a power of two from %d to %d bytes", unit,
			stripeMinUnit, stripeMaxUnit)
	case unit*n > stripeMaxRow:
		return errnof(syscall.EINVAL, "unit %d x %d members is above %d bytes; narrow the unit", unit, n,
			stripeMaxRow)
	}
	return nil
}

// stripeOpenMember opens, claims and checks bdev name as slot i of s, as
// dnv_stripe_member_open does: a stripe's member for writing,
// read_many_write_one; a view's source read-only, read_many_write_none.
// Slot 0 sets the block size and the unit in blocks.
func (f *Fake) stripeOpenMember(s *stripe, i int, name string, unit uint64) (*stripeMember, error) {
	isStripe := s.kind == stripeKindStripe
	m := &stripeMember{bdev: name, state: concatPresent}
	d, err := f.openBdev(name, isStripe, modStripe, func(f *Fake) { m.closed() })
	if err != nil {
		e := mirrorErrno(err)
		how := "read-only"
		if isStripe {
			how = "for writing"
		}
		return nil, errnof(e, "cannot open %s %s: %s", name, how, strerror(e))
	}
	fail := func(err error) (*stripeMember, error) {
		d.close()
		return nil, err
	}
	typ := claimReadManyWriteNone
	if isStripe {
		typ = claimReadManyWriteOne
	}
	if err := d.claim(typ, s.product()+" "+s.name); err != nil {
		e := mirrorErrno(err)
		return fail(errnof(e, "cannot claim %s: %s", name, strerror(e)))
	}
	bs, num := d.b.blockSize, d.b.numBlocks
	if i == 0 {
		var u uint64
		if bs != 0 {
			u = unit / uint64(bs)
		}
		if bs == 0 || unit%uint64(bs) != 0 || u == 0 || u&(u-1) != 0 {
			return fail(errnof(syscall.EINVAL, "the unit %d is not a power-of-two multiple of the block size "+
				"of %s (%d)", unit, name, bs))
		}
		s.blockSize, s.unitBlocks = bs, u
	}
	u := s.unitBlocks
	if bs != s.blockSize {
		return fail(errnof(syscall.EINVAL, "%s has %d-byte blocks, member 0 %d", name, bs, s.blockSize))
	}
	if isStripe {
		switch {
		case d.b.writeCache:
			// A stripe reports no write cache and offers no flush (stripe
			// DESIGN 1, point 7); a view takes any source.
			return fail(errnof(syscall.EINVAL, "%s has a volatile write cache, and a stripe offers no flush",
				name))
		case i == 0 && (num < u || num%u != 0 || num > math.MaxUint64/uint64(s.n)):
			return fail(errnof(syscall.EINVAL, "the size of %s (%d blocks) is not a non-zero multiple of the "+
				"unit (%d blocks)", name, num, u))
		case i > 0 && num != s.members[0].numBlocks:
			return fail(errnof(syscall.EINVAL, "the size of %s (%d blocks) differs from member 0's (%d blocks)",
				name, num, s.members[0].numBlocks))
		case !bdevSupports(d.b, "read") || !bdevSupports(d.b, "write") || !bdevSupports(d.b, "unmap") ||
			!bdevSupports(d.b, "write_zeroes"):
			return fail(errnof(syscall.ENOTSUP, "%s lacks native read, write, Unmap or Write Zeroes", name))
		}
	} else {
		row := uint64(s.n) << bits.TrailingZeros64(u)
		switch {
		case !bdevSupports(d.b, "read"):
			return fail(errnof(syscall.ENOTSUP, "%s lacks native read", name))
		case num < row || num%row != 0:
			return fail(errnof(syscall.EINVAL, "the size of %s (%d blocks) is not a non-zero multiple of a row "+
				"(%d x %d blocks)", name, num, s.n, u))
		}
	}
	m.d, m.numBlocks = d, num
	return m, nil
}

// closed is a member's hot-remove: its units fail IO, its descriptor
// closes.
func (m *stripeMember) closed() {
	m.state = concatClosed
	if m.d != nil {
		m.d.close()
	}
}

// stripeRegister registers s's bdev with uuid (empty: a random one).
func (f *Fake) stripeRegister(s *stripe, uuid string) error {
	io := ioTypesWith("read", "write", "unmap", "write_zeroes")
	if s.kind == stripeKindView {
		io = ioTypesWith("read")
	}
	s.b = &bdev{name: s.name, uuid: uuid, productName: s.product(), module: modStripe,
		blockSize: s.blockSize, numBlocks: s.sizeBlocks, ioTypes: io}
	s.b.info = func() any { return map[string]any{s.product(): s.status()} }
	s.b.backing = func(f *Fake, op ioOp) (*Medium, error) {
		m := s.members[0]
		if m.state != concatPresent || s.kind == stripeKindView && op != ioRead {
			return nil, errno(syscall.EIO)
		}
		return f.mediumOf(m.bdev, op)
	}
	s.b.destruct = func(f *Fake) { f.stripeDestruct(s) }
	if err := f.registerBdev(s.b); err != nil {
		s.closeAll()
		return errnof(syscall.EEXIST, "cannot register bdev %s: %s", s.name, strerror(syscall.EEXIST))
	}
	sm := f.stripes()
	sm.byName[s.name] = s
	sm.order = append(sm.order, s)
	return nil
}

func (s *stripe) closeAll() {
	for _, m := range s.members {
		if m.d != nil {
			m.d.close()
		}
	}
}

// stripeDestruct is the bdev's destruct: the members close, the stripe or
// view goes.
func (f *Fake) stripeDestruct(s *stripe) {
	s.deleting = true
	for _, m := range s.members {
		m.closed()
	}
	sm := f.stripes()
	if sm.byName[s.name] == s {
		delete(sm.byName, s.name)
	}
	for i, o := range sm.order {
		if o == s {
			sm.order = append(sm.order[:i:i], sm.order[i+1:]...)
			break
		}
	}
}

// SetStripeDeleting lists stripe name in the state deleting (operation
// delete), as dnv_stripe_get shows a stripe whose delete waits for its
// destruct, or online again with on false. Nothing else of the stripe
// changes: its IO, its claims and every other answer stay as they are.
func (f *Fake) SetStripeDeleting(name string, on bool) error {
	return f.lever("SetStripeDeleting", true, func() error {
		s := f.stripes().byName[name]
		if s == nil || s.kind != stripeKindStripe {
			return errnof(syscall.ENODEV, "no stripe named %s", name)
		}
		s.deleting = on
		return nil
	})
}

func dnvStripeCreate(f *Fake, params json.RawMessage) (any, error) {
	p := struct {
		Name    string    `json:"name"`
		Members []*string `json:"members"`
		Unit    uint64    `json:"unit"`
		UUID    *string   `json:"uuid"`
	}{Unit: stripeDefaultUnit}
	members, ok := []string(nil), decodeParams(params, &p, "name", "members")
	if ok {
		members, ok = mirrorStrList(p.Members)
	}
	if !ok {
		return nil, errCode(codeInvalidParams, "expected name (string), members (array of bdev names), an "+
			"optional unit (bytes) and an optional uuid")
	}
	uuid := ""
	if p.UUID != nil {
		u, ok := canonUUID(*p.UUID)
		if !ok {
			return nil, errCode(codeInvalidParams, "uuid is not a UUID")
		}
		uuid = u
	}
	if err := firstErr(f.stripeCheckName(p.Name, stripeKindStripe),
		stripeCheckGeometry(uint64(len(members)), p.Unit)); err != nil {
		return nil, err
	}
	bds := make([]*bdev, len(members))
	for i, name := range members {
		if name == "" {
			return nil, errnof(syscall.EINVAL, "member %d has no bdev name", i)
		}
		bds[i] = f.lookupBdev(name)
		if bds[i] == nil || bds[i].removing {
			return nil, errnof(syscall.ENODEV, "no bdev named %s", name)
		}
		for j := 0; j < i; j++ {
			if bds[j] == bds[i] {
				return nil, errnof(syscall.EINVAL, "members %d (%s) and %d (%s) are the same bdev", j, members[j],
					i, name)
			}
		}
	}
	s := &stripe{name: p.Name, kind: stripeKindStripe, n: uint32(len(members))}
	for i, name := range members {
		m, err := f.stripeOpenMember(s, i, name, p.Unit)
		if err != nil {
			s.closeAll()
			return nil, err
		}
		s.members = append(s.members, m)
	}
	s.sizeBlocks = uint64(s.n) * s.members[0].numBlocks
	if err := f.stripeRegister(s, uuid); err != nil {
		return nil, err
	}
	return s.status(), nil
}

func dnvStripeViewCreate(f *Fake, params json.RawMessage) (any, error) {
	p := struct {
		Name   string  `json:"name"`
		Source string  `json:"source"`
		Count  uint32  `json:"count"`
		Index  uint32  `json:"index"`
		Unit   uint64  `json:"unit"`
		UUID   *string `json:"uuid"`
	}{Unit: stripeDefaultUnit}
	if !decodeParams(params, &p, "name", "source", "count", "index") {
		return nil, errCode(codeInvalidParams, "expected name and source (strings), count and index (numbers), "+
			"an optional unit (bytes) and a uuid")
	}
	uuid := ""
	if p.UUID != nil {
		u, ok := canonUUID(*p.UUID)
		if !ok {
			return nil, errCode(codeInvalidParams, "uuid is not a UUID")
		}
		uuid = u
	}
	if err := firstErr(f.stripeCheckName(p.Name, stripeKindView),
		stripeCheckGeometry(uint64(p.Count), p.Unit)); err != nil {
		return nil, err
	}
	switch {
	case p.Index >= p.Count:
		return nil, errnof(syscall.EINVAL, "index %d is not below the count %d", p.Index, p.Count)
	case uuid == "" || uuid == nullUUID:
		return nil, errnof(syscall.EINVAL, "a view needs a UUID")
	case p.Source == "":
		return nil, errnof(syscall.EINVAL, "a view needs a source bdev")
	}
	if bd := f.lookupBdev(p.Source); bd == nil || bd.removing {
		return nil, errnof(syscall.ENODEV, "no bdev named %s", p.Source)
	}
	s := &stripe{name: p.Name, kind: stripeKindView, n: p.Count, index: p.Index}
	m, err := f.stripeOpenMember(s, 0, p.Source, p.Unit)
	if err != nil {
		return nil, err
	}
	s.members = []*stripeMember{m}
	s.sizeBlocks = m.numBlocks / uint64(s.n)
	if err := f.stripeRegister(s, uuid); err != nil {
		return nil, err
	}
	return s.status(), nil
}

func dnvStripeDelete(f *Fake, params json.RawMessage, kind string) (any, error) {
	var p struct {
		Name string `json:"name"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errCode(codeInvalidParams, "expected name (string)")
	}
	s := f.stripes().byName[p.Name]
	if s == nil || s.kind != kind {
		return nil, errnof(syscall.ENODEV, "no %s named %s", kind, p.Name)
	}
	if s.b.claimType != "" {
		if kind == stripeKindStripe {
			return nil, errnof(syscall.EBUSY, "stripe %s is claimed (a gate is on it); release the gate first",
				s.name)
		}
		return nil, errnof(syscall.EBUSY, "view %s is claimed (a clone uses it); detach or unload the clone "+
			"first", s.name)
	}
	f.unregisterBdev(s.b)
	return true, nil
}

func dnvStripeGet(f *Fake, params json.RawMessage, kind string) (any, error) {
	var p struct {
		Name *string `json:"name"`
	}
	if params != nil && !decodeParams(params, &p) {
		return nil, errCode(codeInvalidParams, "expected an optional name (string)")
	}
	sm := f.stripes()
	out := []stripeStatusJSON{}
	if p.Name != nil {
		s := sm.byName[*p.Name]
		if s == nil || s.kind != kind {
			return nil, errnof(syscall.ENODEV, "no %s named %s", kind, *p.Name)
		}
		return append(out, s.status()), nil
	}
	for _, s := range sm.order {
		if s.kind == kind {
			out = append(out, s.status())
		}
	}
	return out, nil
}

// The status object of a stripe or a view, in the order the module writes
// it: a view has count, index and its source; a stripe its members.
type stripeStatusJSON struct {
	Name      string            `json:"name"`
	UUID      string            `json:"uuid"`
	State     string            `json:"state"`
	BlockSize uint32            `json:"block_size"`
	Size      uint64            `json:"size"`
	Count     *uint32           `json:"count,omitempty"`
	Index     *uint32           `json:"index,omitempty"`
	Unit      uint64            `json:"unit"`
	Operation *string           `json:"operation"`
	Source    *stripeSlotJSON   `json:"source,omitempty"`
	Members   *[]stripeSlotJSON `json:"members,omitempty"`
}

type stripeSlotJSON struct {
	Index       *uint32          `json:"index,omitempty"`
	Bdev        string           `json:"bdev"`
	State       string           `json:"state"`
	Size        uint64           `json:"size"`
	Errors      uint64           `json:"errors"`
	Refused     uint64           `json:"refused"`
	Unmaps      *uint64          `json:"unmaps,omitempty"`
	WriteZeroes *uint64          `json:"write_zeroes,omitempty"`
	LastError   *tgt.MemberError `json:"last_error"`
}

// status is the stripe's or view's status object.
func (s *stripe) status() stripeStatusJSON {
	st := stripeStatusJSON{Name: s.name, UUID: s.b.uuid, State: "online", BlockSize: s.blockSize,
		Size: s.sizeBlocks * uint64(s.blockSize), Unit: s.unitBlocks * uint64(s.blockSize)}
	if s.deleting {
		st.State, st.Operation = "deleting", tgt.Ptr("delete")
	}
	slot := func(i int, m *stripeMember) stripeSlotJSON {
		sj := stripeSlotJSON{Bdev: m.bdev, State: m.state, Size: m.numBlocks * uint64(s.blockSize)}
		if s.kind == stripeKindStripe {
			sj.Index, sj.Unmaps, sj.WriteZeroes = tgt.Ptr(uint32(i)), tgt.Ptr(uint64(0)), tgt.Ptr(uint64(0))
		}
		return sj
	}
	if s.kind == stripeKindView {
		st.Count, st.Index = tgt.Ptr(s.n), tgt.Ptr(s.index)
		src := slot(0, s.members[0])
		st.Source = &src
		return st
	}
	ms := []stripeSlotJSON{}
	for i, m := range s.members {
		ms = append(ms, slot(i, m))
	}
	st.Members = &ms
	return st
}
