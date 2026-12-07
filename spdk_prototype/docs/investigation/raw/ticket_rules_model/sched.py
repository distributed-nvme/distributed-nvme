#!/usr/bin/env python3
# Carried 2026-12-06 with the investigation record (see the note atop docs/investigation/README.md): paths rewritten mechanically, nothing else changed.
"""ACRE retry when the path device has an I/O scheduler: the requeue releases
the driver tag, so the retry takes the next tag of the walk (not the refreshed slot)."""
import sys, random
sys.path.insert(0, "<scratch>/ticket-liveness-sim")
from sim import Sim, Thread, run_case

class SchedSim(Sim):
    def host_cpl(self, io, ok):
        p, cpu, tag = io["path"], io["cpu"], io["tag"]
        self.gen[(p, cpu, tag)] += 1
        if ok:
            self.finish(io, True); return
        self.st["refusals"] += 1
        if io["attempts"] == 1:
            self.st["first_refused"] += 1
        io["retries"] += 1
        if io["retries"] > self.max_retries:
            self.finish(io, False); return
        tm = self.tm(p, cpu)
        tm.free(tag)                 # blk_mq_put_driver_tag on requeue
        io["tag"] = tm.alloc()       # new driver tag at re-dispatch
        self.send(io)

def run(name, n, threads_fn, **kw):
    sim = SchedSim(**kw)
    for th in threads_fn(sim):
        th.start(sim)
    sim.run(n)
    from sim import report
    report(name, sim, n)

X = 5
same = lambda sim: [Thread(0, lambda: X, 1)]
run("(i) 3 paths RR, linux, ACRE, scheduler on path device", 3000, same)
run("(i) 1 path, linux, ACRE, scheduler on path device", 3000, same, npath=1)
r = random.Random(13)
run("(iv) T=1cpu QD16 H=4096, scheduler on path device", 20000, lambda sim: [Thread(0, lambda: r.randrange(4096), 16)])
