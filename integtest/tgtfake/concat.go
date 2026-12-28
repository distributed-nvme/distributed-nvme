package tgtfake

import (
	"encoding/json"
	"math"
	"syscall"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The dnv_concat module (dataplane/concat): a bdev that lays its members
// end to end, each a whole number of the alignment, and grows by appending
// one. The RPCs, their checks, error codes and texts follow
// dataplane/concat/module/dnv_concat_rpc.c and dnv_concat.c. A member's
// hot-remove closes it at once (the module marks it removed, then its
// detach closes it); the concat stays, with that member's range failing
// IO. An abstract IO at offset 0 lands on member 0.

const (
	modConcat = "dnv_concat"

	concatMaxMembers = 256

	concatPresent = "present"
	concatClosed  = "closed"
)

type concatModule struct {
	byName map[string]*concat
	order  []*concat
}

func (f *Fake) concats() *concatModule { return moduleState[*concatModule](f, modConcat) }

// concat is one concat.
type concat struct {
	name        string
	b           *bdev
	blockSize   uint32
	alignBlocks uint64
	sizeBlocks  uint64
	members     []*concatMember
	deleting    bool
}

// concatMember is a member in its slot.
type concatMember struct {
	bdev         string
	b            *bdev
	d            *desc
	state        string
	offsetBlocks uint64
	numBlocks    uint64
}

func init() {
	register(tgt.MethodDnvConcatCreate, dnvConcatCreate)
	register(tgt.MethodDnvConcatAppend, dnvConcatAppend)
	register(tgt.MethodDnvConcatDelete, dnvConcatDelete)
	register(tgt.MethodDnvConcatGet, dnvConcatGet)
	registerModule(modConcat, func(*Fake) any { return &concatModule{byName: map[string]*concat{}} })
}

// concatOpenMember opens, claims and checks bdev name as member s of c, as
// dnv_concat_member_open does; at create, member 0 sets the block size and
// the alignment in blocks.
func (f *Fake) concatOpenMember(c *concat, s int, name string, alignment uint64, atCreate bool) (*concatMember, error) {
	if name == "" {
		return nil, errnof(syscall.EINVAL, "member %d has no bdev name", s)
	}
	bd := f.lookupBdev(name)
	if bd == nil || bd.removing {
		return nil, errnof(syscall.ENODEV, "no bdev named %s", name)
	}
	if bd.module == modConcat {
		return nil, errnof(syscall.EINVAL, "%s is a dnv_concat; a concat cannot be a member", name)
	}
	for i, o := range c.members {
		if o.state != concatClosed && o.b == bd {
			return nil, errnof(syscall.EINVAL, "%s is already member %d of concat %s", name, i, c.name)
		}
	}
	m := &concatMember{bdev: name, state: concatPresent}
	d, err := f.openBdev(name, true, modConcat, func(f *Fake) { m.closed() })
	if err != nil {
		e := mirrorErrno(err)
		return nil, errnof(e, "cannot open %s for writing: %s", name, strerror(e))
	}
	fail := func(err error) (*concatMember, error) {
		d.close()
		return nil, err
	}
	if err := d.claim(claimReadManyWriteOne, "dnv_concat "+c.name); err != nil {
		e := mirrorErrno(err)
		return fail(errnof(e, "cannot claim %s: %s", name, strerror(e)))
	}
	bs, num := d.b.blockSize, d.b.numBlocks
	if atCreate && s == 0 {
		var ab uint64
		if bs != 0 {
			ab = alignment / uint64(bs)
		}
		if bs == 0 || alignment%uint64(bs) != 0 || ab == 0 || ab > math.MaxUint32 {
			return fail(errnof(syscall.EINVAL, "alignment %d must be a non-zero multiple of the block size "+
				"%d, at most %d blocks", alignment, bs, uint64(math.MaxUint32)))
		}
		c.blockSize, c.alignBlocks = bs, ab
	}
	switch {
	case bs != c.blockSize:
		return fail(errnof(syscall.EINVAL, "%s has %d-byte blocks, the concat %d", name, bs, c.blockSize))
	case d.b.writeCache:
		// The concat reports no write cache and offers no flush (concat
		// DESIGN 1.8, 13 point 6), at a create and at an append.
		return fail(errnof(syscall.EINVAL, "%s has a volatile write cache, and a concat offers no flush", name))
	case num == 0 || num%c.alignBlocks != 0:
		return fail(errnof(syscall.EINVAL, "the size of %s (%d blocks) is not a non-zero multiple of the "+
			"alignment (%d blocks)", name, num, c.alignBlocks))
	case num > math.MaxUint64-c.sizeBlocks:
		return fail(errnof(syscall.EINVAL, "%s would make the concat too large", name))
	case !bdevSupports(d.b, "read") || !bdevSupports(d.b, "write") || !bdevSupports(d.b, "unmap") ||
		!bdevSupports(d.b, "write_zeroes"):
		return fail(errnof(syscall.ENOTSUP, "%s lacks native read, write, Unmap or Write Zeroes", name))
	}
	m.b, m.d, m.numBlocks = d.b, d, num
	return m, nil
}

// closed is a member's hot-remove: its range fails IO, its descriptor
// closes.
func (m *concatMember) closed() {
	m.state = concatClosed
	if m.d != nil {
		m.d.close()
	}
}

func dnvConcatCreate(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name      string    `json:"name"`
		Members   []*string `json:"members"`
		Alignment uint64    `json:"alignment"`
		UUID      *string   `json:"uuid"`
	}
	members, ok := []string(nil), decodeParams(params, &p, "name", "members", "alignment")
	if ok {
		members, ok = mirrorStrList(p.Members)
	}
	if !ok {
		return nil, errCode(codeInvalidParams, "expected name (string), members (array of bdev names), "+
			"alignment (bytes) and an optional uuid")
	}
	uuid := ""
	if p.UUID != nil {
		u, ok := canonUUID(*p.UUID)
		if !ok {
			return nil, errCode(codeInvalidParams, "uuid is not a UUID")
		}
		uuid = u
	}
	switch {
	case p.Name == "":
		return nil, errnof(syscall.EINVAL, "a concat needs a name")
	case len(members) == 0:
		return nil, errnof(syscall.EINVAL, "a concat needs at least one member")
	case len(members) > concatMaxMembers:
		return nil, errnof(syscall.E2BIG, "a concat takes at most %d members (got %d)", concatMaxMembers,
			len(members))
	case p.Alignment == 0:
		return nil, errnof(syscall.EINVAL, "the alignment must not be 0")
	}
	cm := f.concats()
	if cm.byName[p.Name] != nil || f.nameTaken(p.Name) {
		return nil, errnof(syscall.EEXIST, "a bdev named %s exists", p.Name)
	}
	c := &concat{name: p.Name}
	for i, name := range members {
		m, err := f.concatOpenMember(c, i, name, p.Alignment, true)
		if err != nil {
			c.closeAll()
			return nil, err
		}
		m.offsetBlocks = c.sizeBlocks
		c.sizeBlocks += m.numBlocks
		c.members = append(c.members, m)
	}
	c.b = &bdev{name: c.name, uuid: uuid, productName: "dnv_concat", module: modConcat,
		blockSize: c.blockSize, numBlocks: c.sizeBlocks,
		ioTypes: ioTypesWith("read", "write", "unmap", "write_zeroes", "reset")}
	c.b.info = func() any { return map[string]any{"dnv_concat": c.status()} }
	c.b.backing = func(f *Fake, op ioOp) (*Medium, error) {
		if len(c.members) == 0 || c.members[0].state != concatPresent {
			return nil, errno(syscall.EIO)
		}
		return f.mediumOf(c.members[0].bdev, op)
	}
	c.b.destruct = func(f *Fake) { f.concatDestruct(c) }
	if err := f.registerBdev(c.b); err != nil {
		c.closeAll()
		return nil, errnof(syscall.EEXIST, "cannot register bdev %s: %s", c.name, strerror(syscall.EEXIST))
	}
	cm.byName[c.name] = c
	cm.order = append(cm.order, c)
	return c.status(), nil
}

// closeAll closes every member.
func (c *concat) closeAll() {
	for _, m := range c.members {
		if m.d != nil {
			m.d.close()
		}
	}
}

// concatDestruct is the bdev's destruct: the members close, the concat
// goes.
func (f *Fake) concatDestruct(c *concat) {
	c.deleting = true
	for _, m := range c.members {
		m.closed()
	}
	cm := f.concats()
	if cm.byName[c.name] == c {
		delete(cm.byName, c.name)
	}
	for i, o := range cm.order {
		if o == c {
			cm.order = append(cm.order[:i:i], cm.order[i+1:]...)
			break
		}
	}
}

func dnvConcatAppend(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name   string `json:"name"`
		Member string `json:"member"`
	}
	if !decodeParams(params, &p, "name", "member") {
		return nil, errCode(codeInvalidParams, "expected name and member (strings)")
	}
	c := f.concats().byName[p.Name]
	if c == nil {
		return nil, errnof(syscall.ENODEV, "no concat named %s", p.Name)
	}
	if p.Member == "" {
		return nil, errnof(syscall.EINVAL, "the member has no bdev name")
	}
	if c.deleting {
		return nil, errnof(syscall.ENODEV, "concat %s is being deleted", c.name)
	}
	if len(c.members) >= concatMaxMembers {
		return nil, errnof(syscall.E2BIG, "concat %s has %d members, the most it takes", c.name, len(c.members))
	}
	m, err := f.concatOpenMember(c, len(c.members), p.Member, 0, false)
	if err != nil {
		return nil, err
	}
	m.offsetBlocks = c.sizeBlocks
	c.sizeBlocks += m.numBlocks
	c.members = append(c.members, m)
	c.b.numBlocks = c.sizeBlocks
	return c.status(), nil
}

func dnvConcatDelete(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name string `json:"name"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errCode(codeInvalidParams, "expected name (string)")
	}
	c := f.concats().byName[p.Name]
	if c == nil {
		return nil, errnof(syscall.ENODEV, "no concat named %s", p.Name)
	}
	if c.b.claimType != "" {
		return nil, errnof(syscall.EBUSY, "concat %s is claimed (an lvol store is on it); unload the store first",
			c.name)
	}
	f.unregisterBdev(c.b)
	return true, nil
}

func dnvConcatGet(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name *string `json:"name"`
	}
	if params != nil && !decodeParams(params, &p) {
		return nil, errCode(codeInvalidParams, "expected an optional name (string)")
	}
	cm := f.concats()
	out := []tgt.ConcatStatus{}
	if p.Name != nil {
		c := cm.byName[*p.Name]
		if c == nil {
			return nil, errnof(syscall.ENODEV, "no concat named %s", *p.Name)
		}
		return append(out, c.status()), nil
	}
	for _, c := range cm.order {
		out = append(out, c.status())
	}
	return out, nil
}

// status is the concat's status object.
func (c *concat) status() tgt.ConcatStatus {
	st := tgt.ConcatStatus{Name: c.name, UUID: c.b.uuid, State: "online", BlockSize: c.blockSize,
		Size: c.sizeBlocks * uint64(c.blockSize), Alignment: c.alignBlocks * uint64(c.blockSize),
		Members: []tgt.ConcatMember{}}
	if c.deleting {
		st.State, st.Operation = "deleting", tgt.Ptr("delete")
	}
	for i, m := range c.members {
		st.Members = append(st.Members, tgt.ConcatMember{Index: uint32(i), Bdev: m.bdev, State: m.state,
			Offset: m.offsetBlocks * uint64(c.blockSize), Size: m.numBlocks * uint64(c.blockSize)})
	}
	return st
}
