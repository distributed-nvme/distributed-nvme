package agent

import "sync"

// LockSet is the node/object lock hierarchy (dnagent.md SH10-SH13). Lock order
// is always node before object. Obj creates an object's lock, and a caller
// asks for it only once it has found, under the node read lock, that the agent
// holds the object, or once the object's gates have admitted its syncup, so a
// call its gates refuse leaves no entry, and one they admit whose save then
// fails leaves the entry it created (dnagent.md, Concurrency — `locks.go`;
// SH5). An entry is dropped only while the node write lock is held: by the
// teardown of an object the agent holds, which on a cn is the parent's
// pointer diff for each held cntlr whose pointer left the list, and for no
// other (dropRemovedCntlrs (agent/cnagent/intake.go)), and on a dn a held
// side's removal (DN32) and, with a pool's last side, the pool's fence
// entry; and on a dn by the parent's pointer diff for each pointer that left
// the list whose side the agent does not hold
// (dropLeftPointerLocks (agent/dnagent/syncup_dn.go)).
//
// Node write lock: the startup reconcile, the node-level syncup and the dn
// role's rebuild (SH10); a cn's SyncupCn that only adds cntlrs takes the
// node read lock and the CN's object lock (cnagent.md CN1).
// Node read lock + the object lock: every object-scoped RPC and every
// background converge attempt (SH11). Node read lock alone: node-scoped
// reads (SH12). Object locks are never nested (SH13), save one: the dn
// role's fence lock of a pool on a disk node (DN44), an entry of its own,
// which a side's converge takes inside the side's object lock and a fence's
// background waiter under the node read lock alone. Nothing takes a lock
// inside the fence lock, so the order is node, side, fence.
type LockSet struct {
	node sync.RWMutex

	mu   sync.Mutex
	objs map[string]*sync.Mutex
}

func NewLockSet() *LockSet {
	return &LockSet{objs: make(map[string]*sync.Mutex)}
}

// Node returns the node-level lock. Callers take it for writing around
// operations that may tear objects down, for reading around everything else.
func (l *LockSet) Node() *sync.RWMutex {
	return &l.node
}

// Obj returns the lock of one object, creating it when the set holds none. A
// lock it creates stays in the set until DropObj, so callers ask only for an
// object the agent holds or whose gates have admitted the request (SH11).
func (l *LockSet) Obj(key string) *sync.Mutex {
	l.mu.Lock()
	defer l.mu.Unlock()
	lock, ok := l.objs[key]
	if !ok {
		lock = &sync.Mutex{}
		l.objs[key] = lock
	}
	return lock
}

// DropObj forgets an object's lock. Only legal with the node write lock
// held, at a teardown or in the parent's pointer diff — otherwise a
// concurrent holder would be dropped.
func (l *LockSet) DropObj(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.objs, key)
}

// ObjCount is the number of object locks the set holds: the entries Obj
// created that DropObj has not forgotten. The role packages' tests read it
// before and after a refused call, to show that a call refused for an
// unknown object leaves no entry behind (SH11).
func (l *LockSet) ObjCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.objs)
}
