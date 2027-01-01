package tgtfake

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
)

// Media is the persistent side of a node: its disks, which outlive every
// restart of its dnv_tgt. A test registers each disk before the agent uses
// it: a file (or block device) that bdev_aio_create opens by path, or an NVMe
// drive that bdev_nvme_attach_controller attaches by PCI address (its
// namespace 1). Fakes that play two dnv_tgt processes of one machine share a
// Media through Options.Media; the content of its disks changes under the
// lock of a Network, so a Media serves the fakes of one Network, the one the
// first New given it binds it to. Media is safe for concurrent use.
type Media struct {
	mu     sync.Mutex
	files  map[string]*Disk
	drives map[string]*Disk
	net    *Network
}

// bind ties m to the Network n of a fake New makes: n nil takes m's Network,
// or a new one when m has none yet. It answers the Network, and an error
// when m serves another.
func (m *Media) bind(n *Network) (*Network, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case n == nil && m.net != nil:
		return m.net, nil
	case n == nil:
		n = NewNetwork()
	case m.net != nil && m.net != n:
		return nil, errors.New("tgtfake: a Media serves the fakes of one Network")
	}
	m.net = n
	return n, nil
}

// NewMedia is an empty Media.
func NewMedia() *Media {
	return &Media{files: map[string]*Disk{}, drives: map[string]*Disk{}}
}

// Disk is one disk of a Media: a file at Path or a drive at PCI address BDF,
// of Size bytes in blocks of BlockSize bytes, and its stored content. A
// drive's WriteCache is its Identify Controller VWC.present, which its
// namespace bdev reports as a volatile write cache; false, the default, is
// the drive dnv requires (decision row 2). A file has no such bit: an aio
// bdev always reports a write cache, as SPDK's does.
type Disk struct {
	Path       string
	BDF        string
	Size       uint64
	BlockSize  uint32
	WriteCache bool
	medium     *Medium
	// failReads says every read of the disk fails (FailReads).
	failReads atomic.Bool
}

// Medium is what the disk stores.
func (d *Disk) Medium() *Medium { return d.medium }

// FailReads makes every read of the disk fail with an IO error while on is
// true, through an aio bdev over the file and the namespace bdev of the
// drive alike, as a disk whose backing device fails its reads; writes are
// not failed. Unlike RemoveFile it is undone: FailReads(false) makes the
// disk read again, its content kept.
func (d *Disk) FailReads(on bool) { d.failReads.Store(on) }

// readsFail says whether FailReads is on.
func (d *Disk) readsFail() bool { return d.failReads.Load() }

// AddFile registers a file of size bytes that an aio bdev opens with
// blockSize-byte blocks unless its call names another block size; a file
// already registered at path is replaced, its content lost.
func (m *Media) AddFile(path string, size uint64, blockSize uint32) *Disk {
	d := &Disk{Path: path, Size: size, BlockSize: blockSize, medium: NewMedium("file " + path)}
	m.mu.Lock()
	m.files[path] = d
	m.mu.Unlock()
	return d
}

// AddDrive registers an NVMe drive at PCI address bdf whose namespace 1 holds
// size bytes in blockSize-byte blocks; a drive already at bdf is replaced.
func (m *Media) AddDrive(bdf string, size uint64, blockSize uint32) *Disk {
	d := &Disk{BDF: bdf, Size: size, BlockSize: blockSize, medium: NewMedium("drive " + bdf)}
	m.mu.Lock()
	m.drives[bdf] = d
	m.mu.Unlock()
	return d
}

// File is the file at path, or nil.
func (m *Media) File(path string) *Disk {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.files[path]
}

// Drive is the drive at bdf, or nil.
func (m *Media) Drive(bdf string) *Disk {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.drives[bdf]
}

// RemoveFile takes the file at path away, as a pulled disk: a bdev over it
// stays registered, and its IO fails.
func (m *Media) RemoveFile(path string) {
	m.mu.Lock()
	delete(m.files, path)
	m.mu.Unlock()
}

// RemoveDrive takes the drive at bdf away.
func (m *Media) RemoveDrive(bdf string) {
	m.mu.Lock()
	delete(m.drives, bdf)
	m.mu.Unlock()
}

// Files lists the registered files' paths in order.
func (m *Media) Files() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.files))
	for p := range m.files {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Medium is stored content: what a module writes to a bdev that must outlive
// the module's process, as a disk, an lvol's blob or a mirror's data region
// holds it. The content is abstract: each writer keeps a struct of its own
// under a key of its own ("lvstore", "dnv_mirror.sb", ...) and changes it in
// place under the lock of the Network the Media serves, so that the content
// is never bytes and never copied. A bdev reaches its Medium through its stack (Fake.mediumOf), so a
// store written through an adapter, an error bdev or a remote namespace lands
// on the disk under them, and another fake that attaches the namespace reads
// it there. The methods are safe for concurrent use; the stored structs are
// the writers' to guard.
type Medium struct {
	mu    sync.Mutex
	name  string
	items map[string]any
}

// NewMedium is an empty Medium; name says what it is in messages.
func NewMedium(name string) *Medium {
	return &Medium{name: name, items: map[string]any{}}
}

// Name says what the Medium is.
func (m *Medium) Name() string { return m.name }

// Get is the content stored under key, or nil.
func (m *Medium) Get(key string) any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.items[key]
}

// Put stores v under key, replacing what was there.
func (m *Medium) Put(key string, v any) {
	m.mu.Lock()
	m.items[key] = v
	m.mu.Unlock()
}

// Delete removes the content under key.
func (m *Medium) Delete(key string) {
	m.mu.Lock()
	delete(m.items, key)
	m.mu.Unlock()
}

// Keys lists the keys that hold content, in order.
func (m *Medium) Keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.items))
	for k := range m.items {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Wipe removes every content, as zeroes written over the whole device.
func (m *Medium) Wipe() {
	m.mu.Lock()
	m.items = map[string]any{}
	m.mu.Unlock()
}

func (m *Medium) String() string { return m.name }

// mediumItem is the content under key as a T, and whether it is one.
func mediumItem[T any](m *Medium, key string) (T, bool) {
	v, ok := m.Get(key).(T)
	return v, ok
}

// Network links the fakes of one test by listener address, so that a fake
// that plays a CN's dnv_tgt attaches, through bdev_nvme, a subsystem that a
// fake playing a DN's dnv_tgt serves. The fakes of a Network share one lock,
// so that a call on one may read and change another's state; a fake made
// without a Network has one of its own. The NVMe-oF family binds an address
// when its first listener there is added and unbinds it with the last; the
// core unbinds every address of a fake whose instance ends.
type Network struct {
	w         *world
	listeners map[string]*Fake
	fakes     []*Fake
}

// NewNetwork is an empty network.
func NewNetwork() *Network {
	return &Network{w: &world{}, listeners: map[string]*Fake{}}
}

// netAddr is the key of a listener address.
func netAddr(traddr, trsvcid string) string { return traddr + ":" + trsvcid }

// listen binds traddr:trsvcid to f; it fails when another fake holds it.
// The caller holds the lock.
func (n *Network) listen(f *Fake, traddr, trsvcid string) error {
	a := netAddr(traddr, trsvcid)
	if g, ok := n.listeners[a]; ok && g != f {
		return fmt.Errorf("address %s is in use by %s", a, g.name)
	}
	n.listeners[a] = f
	return nil
}

// unlisten frees traddr:trsvcid if f holds it. The caller holds the lock.
func (n *Network) unlisten(f *Fake, traddr, trsvcid string) {
	a := netAddr(traddr, trsvcid)
	if n.listeners[a] == f {
		delete(n.listeners, a)
	}
}

// unlistenAll frees every address f holds. The caller holds the lock.
func (n *Network) unlistenAll(f *Fake) {
	for a, g := range n.listeners {
		if g == f {
			delete(n.listeners, a)
		}
	}
}

// dial is the running fake that listens at traddr:trsvcid, or nil: what a
// connect to that address reaches. The caller holds the lock.
func (n *Network) dial(traddr, trsvcid string) *Fake {
	g := n.listeners[netAddr(traddr, trsvcid)]
	if g == nil || !g.running {
		return nil
	}
	return g
}

// Listeners maps every bound address to the name of the fake that holds it.
func (n *Network) Listeners() map[string]string {
	n.w.mu.Lock()
	defer n.w.mu.Unlock()
	out := map[string]string{}
	for a, f := range n.listeners {
		out[a] = f.name
	}
	return out
}
