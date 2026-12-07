#!/usr/bin/env python3
# Carried 2026-12-06 with the investigation record (see the note atop docs/investigation/README.md): paths rewritten mechanically, nothing else changed.
"""ticket age (owner counter - ticket) at admission, per owner counter units."""
import random, itertools, sys, statistics
sys.path.insert(0, "<scratch>/ticket-liveness-sim")
from sim import Sim, Thread

class AgeSim(Sim):
    def __init__(self, **kw):
        super().__init__(**kw)
        self.ages = []
    def admit(self, io):
        o = io["owner"]
        if io["attempts"] == 1:
            self.ages.append(self.counter[o] - io["ticket"])
        super().admit(io)

def run(name, n, threads_fn, **kw):
    sim = AgeSim(**kw)
    for th in threads_fn(sim):
        th.start(sim)
    sim.run(n)
    a = sorted(sim.ages[len(sim.ages)//5:])     # skip warm-up
    q = lambda p: a[min(len(a)-1, int(len(a)*p))]
    print(f"{name:<52s} first-attempt ticket age in the owner's counter: mean {statistics.mean(a):8.1f}  p50 {q(.5):6d}  p90 {q(.9):6d}  p99 {q(.99):6d}   (x3 = age in all writes)")

N = 30000
V = 10**7
def wl(T, qd):
    def f(sim):
        r = random.Random(5)
        return [Thread(c, lambda: r.randrange(V), qd) for c in range(T)]
    return f
for T, qd in ((1, 1), (1, 8), (1, 32), (1, 96), (4, 1), (8, 4), (16, 1), (32, 1), (32, 4)):
    run(f"{T} CPUs x QD{qd}, linux, slot only", N, wl(T, qd))
for T, qd in ((1, 32), (8, 4), (16, 1), (32, 1)):
    run(f"{T} CPUs x QD{qd}, linux, +ACK", N, wl(T, qd), src_ack=True)
for T, qd in ((1, 32), (16, 1)):
    run(f"{T} CPUs x QD{qd}, linux, +R2T large", N, wl(T, qd), src_r2t=True, large=True)
for T, qd in ((1, 1), (1, 32), (16, 1)):
    run(f"{T} CPUs x QD{qd}, standard, slot only", N, wl(T, qd), profile="standard")
for T, qd in ((1, 1), (16, 1)):
    run(f"{T} CPUs x QD{qd}, linux, slot only, depth 1023", N, wl(T, qd), depth=1023)
