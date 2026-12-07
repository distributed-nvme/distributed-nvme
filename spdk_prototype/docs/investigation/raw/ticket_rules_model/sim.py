#!/usr/bin/env python3
# Carried 2026-12-06 with the investigation record (see the note atop docs/investigation/README.md): paths rewritten mechanically, nothing else changed.
"""
Discrete-event model of the ticket-admission spec in the plan's topology:
3 controller nodes (CN0..CN2), all ANA optimized, Linux host with native
multipath.  Each block belongs to one slice owner (raid0 strip mapping).
A write reaches the owner directly (path == owner) or relayed.

Modelled (from the spec):
  - slot proof: ticket = current value stored at the previous completion on the
    same (queue, slot key).  On a relay the current value is last_seen[owner].
  - profiles: linux (key = 12-bit tag), standard (key = 16-bit cid = gen|tag)
  - optional sources: R2T (large writes only), TCP ACK
  - admission: refuse when newest seq on the block > ticket
  - refusal status: ACRE (same request retried, same tag, max 5 retries) or
    PATH (failover: bio requeued, new request, path chosen again)
Modelled (Linux host, from memory + sbitmap.h comments):
  - blk-mq tag allocation with deferred clear: a freed tag is only reusable
    after its bitmap word is exhausted; lowest free bit of the hinted word.
  - CID = 4-bit generation (advances at each completion) | 12-bit tag
  - round-robin path selector; after a failover the current path is cleared
    and the first path in the list is taken.
Not modelled: floor/eviction (index unbounded), epoch changes, timeouts.
"""
import heapq, random, sys, itertools
from collections import defaultdict

NPATH = 3

class TagMap:
    """sbitmap as blk-mq uses it (non round-robin), one per (path, hw queue)."""
    def __init__(self, depth=126, rng=None):
        self.depth = depth
        shift = 6
        if depth >= 4:
            while (4 << shift) > depth:
                shift -= 1
        self.shift = shift
        self.bpw = 1 << shift
        self.nwords = (depth + self.bpw - 1) // self.bpw
        self.word = [0] * self.nwords
        self.cleared = [0] * self.nwords
        self.hint = (rng or random).randrange(depth)
    def _wdepth(self, i):
        if i == self.nwords - 1:
            return self.depth - i * self.bpw
        return self.bpw
    def alloc(self):
        idx = self.hint >> self.shift
        for _ in range(self.nwords):
            d = self._wdepth(idx)
            while True:
                w = self.word[idx]
                nr = -1
                for b in range(d):
                    if not (w >> b) & 1:
                        nr = b
                        break
                if nr >= 0:
                    self.word[idx] |= (1 << nr)
                    tag = (idx << self.shift) + nr
                    if tag == self.hint:
                        h = tag + 1
                        if h >= self.depth - 1:
                            h = 0
                        self.hint = h
                    return tag
                if self.cleared[idx]:
                    self.word[idx] &= ~self.cleared[idx]
                    self.cleared[idx] = 0
                    continue
                break
            idx = (idx + 1) % self.nwords
        return -1
    def free(self, tag):
        idx = tag >> self.shift
        self.cleared[idx] |= 1 << (tag & (self.bpw - 1))
        self.hint = tag

class LifoTagMap:
    """hypothetical allocator that hands out the most recently freed tag."""
    def __init__(self, depth=126, rng=None):
        self.free_list = list(range(depth - 1, -1, -1))
    def alloc(self):
        return self.free_list.pop() if self.free_list else -1
    def free(self, tag):
        self.free_list.append(tag)

class Sim:
    def __init__(self, *, profile="linux", status="ACRE", src_r2t=False, src_ack=False,
                 large=False, sync_r2t=False, npath=NPATH, d_h=50.0, d_c=30.0, t_d=100.0,
                 strip_blocks=256, depth=126, max_retries=5, policy="rr", seed=1,
                 immediate_tag_reuse=False):
        self.profile, self.status = profile, status
        self.src_r2t, self.src_ack, self.large, self.sync_r2t = src_r2t, src_ack, large, sync_r2t
        self.npath, self.d_h, self.d_c, self.t_d = npath, d_h, d_c, t_d
        self.strip_blocks, self.depth, self.max_retries = strip_blocks, depth, max_retries
        self.policy = policy
        self.immediate = immediate_tag_reuse
        self.rng = random.Random(seed)
        self.now = 0.0
        self.q = []
        self.ctr = itertools.count()
        # host
        self.tagmaps = {}
        self.gen = defaultdict(int)          # (path, cpu, tag) -> generation
        self.cur_path = None
        self.nr_active = [0] * npath
        # targets
        self.counter = [0] * NPATH           # as owner
        self.last_seen = [[0] * NPATH for _ in range(NPATH)]   # [cn][owner]
        self.slot = {}                       # (cn, cpu, key) -> tuple per owner
        self.ring = defaultdict(list)        # (cn, cpu) -> [(time, vec)]
        self.index = [dict() for _ in range(NPATH)]
        self.busy = [dict() for _ in range(NPATH)]
        # stats
        self.st = defaultdict(int)
        self.lat = []
    # ---- infrastructure
    def at(self, t, fn, *a):
        heapq.heappush(self.q, (t, next(self.ctr), fn, a))
    def run(self, until_writes):
        while self.q and self.st["done"] + self.st["errors"] < until_writes:
            t, _, fn, a = heapq.heappop(self.q)
            self.now = t
            fn(*a)
    def owner_of(self, block):
        return (block // self.strip_blocks) % NPATH
    def vec(self, cn):
        v = list(self.last_seen[cn])
        v[cn] = self.counter[cn]
        return tuple(v)
    def tm(self, path, cpu):
        k = (path, cpu)
        if k not in self.tagmaps:
            cls = LifoTagMap if self.immediate else TagMap
            self.tagmaps[k] = cls(self.depth, self.rng)
        return self.tagmaps[k]
    # ---- host
    def pick_path(self):
        if self.npath == 1:
            return 0
        if self.policy == "qd":
            best = min(range(self.npath), key=lambda p: (self.nr_active[p], p))
            return best
        if self.cur_path is None:
            self.cur_path = 0
        else:
            self.cur_path = (self.cur_path + 1) % self.npath
        return self.cur_path
    def submit(self, io):
        """new bio from an application thread (or a failover resubmit)."""
        p = self.pick_path()
        tm = self.tm(p, io["cpu"])
        tag = tm.alloc()
        assert tag >= 0
        io.update(path=p, tag=tag, retries=0)
        self.nr_active[p] += 1
        self.send(io)
    def send(self, io):
        io["attempts"] += 1
        self.st["attempts"] += 1
        p, cpu, tag = io["path"], io["cpu"], io["tag"]
        cid_gen = self.gen[(p, cpu, tag)] & 0xF
        io["key"] = tag if self.profile == "linux" else (cid_gen << 12) | tag
        io["t_send"] = self.now
        self.at(self.now + self.d_h, self.tgt_cmd, io)
    def host_cpl(self, io, ok):
        p, cpu, tag = io["path"], io["cpu"], io["tag"]
        self.gen[(p, cpu, tag)] += 1
        if ok:
            self.finish(io, True)
            return
        self.st["refusals"] += 1
        if io["attempts"] == 1:
            self.st["first_refused"] += 1
        if self.status == "ACRE":
            io["retries"] += 1
            if io["retries"] > self.max_retries:
                self.finish(io, False)
                return
            self.send(io)                    # same request, same queue, same tag
        else:                                # path error: failover
            self.release(io)
            if self.cur_path == p:
                self.cur_path = None         # nvme_mpath_clear_current_path
            if io["attempts"] > 2000:
                self.finish(io, False, released=True)
                return
            self.submit(io)
    def release(self, io):
        p = io["path"]
        self.tm(p, io["cpu"]).free(io["tag"])
        self.nr_active[p] -= 1
    def finish(self, io, ok, released=False):
        if not released:
            self.release(io)
        if ok:
            self.st["done"] += 1
        else:
            self.st["errors"] += 1
        self.st["writes"] += 1
        self.lat.append(self.now - io["t0"])
        io["th"].io_done(self, io, ok)
    # ---- target side
    def tgt_cmd(self, io):
        cn, cpu, key = io["path"], io["cpu"], io["key"]
        o = self.owner_of(io["block"])
        io["owner"] = o
        t = self.slot.get((cn, cpu, key), (0,) * NPATH)[o]
        if self.src_ack:
            lim = self.now - 2 * self.d_h    # host had received these before it sent the command
            for (ts, v) in reversed(self.ring[(cn, cpu)]):
                if ts <= lim:
                    t = max(t, v[o])
                    break
        io["ticket"] = t
        if self.large:
            if self.sync_r2t and cn != o:
                # relay asks the owner for its counter before sending R2T
                self.at(self.now + self.d_c, self.sync_at_owner, io)
                return
            if self.src_r2t:
                v = self.counter[o] if cn == o else self.last_seen[cn][o]
                io["ticket"] = max(io["ticket"], v)
            self.at(self.now + 2 * self.d_h, self.tgt_exec, io)   # R2T round trip
        else:
            self.tgt_exec(io)
    def sync_at_owner(self, io):
        v = self.counter[io["owner"]]
        self.at(self.now + self.d_c, self.sync_back, io, v)
    def sync_back(self, io, v):
        cn, o = io["path"], io["owner"]
        self.last_seen[cn][o] = max(self.last_seen[cn][o], v)
        io["ticket"] = max(io["ticket"], v)
        self.at(self.now + 2 * self.d_h, self.tgt_exec, io)
    def tgt_exec(self, io):
        cn, o = io["path"], io["owner"]
        if cn == o:
            self.admit(io)
        else:
            self.st["relayed_attempts"] += 1
            self.at(self.now + self.d_c, self.admit, io)
    def admit(self, io):
        o, b = io["owner"], io["block"]
        newest = self.index[o].get(b, 0)
        if newest > io["ticket"]:
            self.owner_cpl(io, False)
            return
        self.counter[o] += 1
        self.index[o][b] = self.counter[o]
        start = max(self.now, self.busy[o].get(b, 0.0))
        done = start + self.t_d
        self.busy[o][b] = done
        self.at(done, self.owner_cpl, io, True)
    def owner_cpl(self, io, ok):
        cn, o = io["path"], io["owner"]
        cval = self.counter[o]
        if cn == o:
            self.front_cpl(io, ok)
        else:
            self.at(self.now + self.d_c, self.relay_cpl, io, ok, cval)
    def relay_cpl(self, io, ok, cval):
        cn, o = io["path"], io["owner"]
        self.last_seen[cn][o] = max(self.last_seen[cn][o], cval)
        self.front_cpl(io, ok)
    def front_cpl(self, io, ok):
        cn, cpu, key = io["path"], io["cpu"], io["key"]
        v = self.vec(cn)
        self.slot[(cn, cpu, key)] = v
        r = self.ring[(cn, cpu)]
        r.append((self.now, v))
        if len(r) > 4096:
            del r[:2048]
        self.at(self.now + self.d_h, self.host_cpl, io, ok)

class Thread:
    """one submitter on one CPU keeping `qd` writes in flight."""
    def __init__(self, cpu, gen_block, qd=1):
        self.cpu, self.gen_block, self.qd = cpu, gen_block, qd
    def start(self, sim):
        for _ in range(self.qd):
            self.new_io(sim)
    def new_io(self, sim):
        io = dict(th=self, cpu=self.cpu, block=self.gen_block(), attempts=0, t0=sim.now)
        sim.submit(io)
    def io_done(self, sim, io, ok):
        self.new_io(sim)

def report(name, sim, n):
    st = sim.st
    w = max(1, st["writes"])
    lat = sorted(sim.lat)
    p50 = lat[len(lat)//2] if lat else 0
    p99 = lat[int(len(lat)*0.99)] if lat else 0
    print(f"{name:<58s} first-try refused {100.0*st['first_refused']/w:6.2f}%  "
          f"attempts/write {st['attempts']/w:6.2f}  errors {100.0*st['errors']/w:6.2f}%  "
          f"lat p50 {p50:7.0f}us p99 {p99:8.0f}us  IOPS {w/(sim.now/1e6):8.0f}")

def run_case(name, n, threads_fn, **kw):
    sim = Sim(**kw)
    ths = threads_fn(sim)
    for th in ths:
        th.start(sim)
    sim.run(n)
    report(name, sim, n)
    return sim

if __name__ == "__main__":
    rng = random.Random(7)
    N = 20000
    X = 5                      # a block owned by CN0
    same = lambda sim: [Thread(0, lambda: X, 1)]
    print("== (i) one thread rewrites one block, QD1 ==")
    for kw, label in [
        (dict(npath=1), "1 path, linux, ACRE"),
        (dict(npath=1, src_ack=True), "1 path, linux, ACRE, +ACK source"),
        (dict(npath=1, immediate_tag_reuse=True), "1 path, linux, ACRE, (hypothetical: tag reused at once)"),
        (dict(), "3 paths RR, linux, ACRE"),
        (dict(immediate_tag_reuse=True), "3 paths RR, linux, ACRE, (hypothetical: tag reused at once)"),
        (dict(src_ack=True), "3 paths RR, linux, ACRE, +ACK source"),
        (dict(src_ack=True, src_r2t=True), "3 paths RR, linux, ACRE, +ACK +R2T (4K in-capsule)"),
        (dict(src_r2t=True, large=True), "3 paths RR, linux, ACRE, +R2T, large writes"),
        (dict(src_r2t=True, large=True, sync_r2t=True), "3 paths RR, linux, ACRE, sync-before-R2T, large"),
        (dict(profile="standard"), "3 paths RR, standard, ACRE"),
        (dict(status="PATH"), "3 paths RR, linux, PATH error"),
        (dict(status="PATH", profile="standard"), "3 paths RR, standard, PATH error"),
        (dict(policy="qd"), "3 paths queue-depth, linux, ACRE"),
        (dict(policy="qd", src_ack=True), "3 paths queue-depth, linux, ACRE, +ACK source"),
    ]:
        run_case(label, 3000, same, **kw)

    print("== (ii) random 4K writes QD32 from one CPU, with replacement over V blocks ==")
    for V in (10**4, 10**5, 10**6, 26*10**6):
        r = random.Random(11)
        run_case(f"V={V} linux ACRE", N, lambda sim: [Thread(0, lambda: r.randrange(V), 32)])
    r = random.Random(11)
    run_case("V=1e5 standard ACRE", N, lambda sim: [Thread(0, lambda: r.randrange(10**5), 32)], profile="standard")
    r = random.Random(11)
    run_case("V=1e5 linux PATH", N, lambda sim: [Thread(0, lambda: r.randrange(10**5), 32)], status="PATH")
    r = random.Random(11)
    run_case("V=1e5 linux ACRE +ACK", N, lambda sim: [Thread(0, lambda: r.randrange(10**5), 32)], src_ack=True)
    r = random.Random(11)
    run_case("V=1e5, 8 CPUs x QD4, linux ACRE", N, lambda sim: [Thread(c, lambda: r.randrange(10**5), 4) for c in range(8)])

    print("== (iii) sequential overwrite stream ==")
    def seq_gen(region):
        c = itertools.count()
        return lambda: next(c) % region
    run_case("QD1 sequential, region 1e6 blocks, linux ACRE", N, lambda sim: [Thread(0, seq_gen(10**6), 1)])
    run_case("QD8 sequential, region 1e6 blocks, linux ACRE", N, lambda sim: [Thread(0, seq_gen(10**6), 8)])
    run_case("QD1 sequential, ring of 64 blocks, linux ACRE", N, lambda sim: [Thread(0, seq_gen(64), 1)])
    run_case("QD1 sequential, ring of 32 blocks, linux ACRE", N, lambda sim: [Thread(0, seq_gen(32), 1)])
    run_case("QD1 sequential, ring of 1024 blocks, linux ACRE", N, lambda sim: [Thread(0, seq_gen(1024), 1)])
    run_case("QD1 sequential, region 1e6, standard ACRE", N, lambda sim: [Thread(0, seq_gen(10**6), 1)], profile="standard")

    print("== (iv) T threads (one CPU each), QD1 each, uniform over H hot blocks ==")
    for T in (4, 16):
        for H in (1, 16, 256, 4096, 65536):
            r = random.Random(13)
            run_case(f"T={T} H={H} linux ACRE", N, lambda sim: [Thread(c, lambda: r.randrange(H), 1) for c in range(T)])
    for H in (16, 256, 4096):
        r = random.Random(13)
        run_case(f"T=16 H={H} linux ACRE +ACK", N, lambda sim: [Thread(c, lambda: r.randrange(H), 1) for c in range(16)], src_ack=True)
    for H in (16, 256, 4096):
        r = random.Random(13)
        run_case(f"T=16 H={H} linux PATH", N, lambda sim: [Thread(c, lambda: r.randrange(H), 1) for c in range(16)], status="PATH")
    for H in (16, 256, 4096):
        r = random.Random(13)
        run_case(f"T=16 H={H} linux ACRE large +R2T", N, lambda sim: [Thread(c, lambda: r.randrange(H), 1) for c in range(16)], src_r2t=True, large=True)
