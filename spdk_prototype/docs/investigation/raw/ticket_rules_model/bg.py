#!/usr/bin/env python3
# Carried 2026-12-06 with the investigation record (see the note atop docs/investigation/README.md): paths rewritten mechanically, nothing else changed.
"""Workload (i) (one thread rewriting one block) with background traffic from other
CPUs through the same relays. Does background traffic make the optional sources fresh?"""
import sys, random
sys.path.insert(0, "<scratch>/ticket-liveness-sim")
from sim import Sim, Thread

class S2(Sim):
    def __init__(self, **kw):
        super().__init__(**kw)
        self.rw_first = 0; self.rw_first_ref = 0; self.rw_first_ref_relay = 0; self.rw_first_relay = 0
    def host_cpl(self, io, ok):
        if io["th"].tagged and io["attempts"] == 1:
            self.rw_first += 1
            relay = io["path"] != io["owner"]
            self.rw_first_relay += relay
            if not ok:
                self.rw_first_ref += 1
                self.rw_first_ref_relay += relay
        super().host_cpl(io, ok)

def run(name, nbg, bgqd, same_cpu=False, **kw):
    sim = S2(**kw)
    r = random.Random(3)
    t0 = Thread(0, lambda: 5, 1); t0.tagged = True
    ths = [t0]
    for c in range(nbg):
        t = Thread(0 if same_cpu else c + 1, lambda: 1000 + r.randrange(10**7), bgqd); t.tagged = False
        ths.append(t)
    for t in ths: t.start(sim)
    # run until the rewrite thread did 2000 writes
    import heapq
    while sim.q and sim.rw_first < 2000:
        tt, _, fn, a = heapq.heappop(sim.q); sim.now = tt; fn(*a)
    print(f"{name:<66s} rewrite first-try refused: all {100*sim.rw_first_ref/sim.rw_first:6.2f}%   "
          f"on relays {100*sim.rw_first_ref_relay/max(1,sim.rw_first_relay):6.2f}%")

for nbg, qd in ((0, 1), (2, 1), (8, 1), (8, 8)):
    run(f"4K in-capsule, slot only, bg {nbg} CPUs x QD{qd}", nbg, qd)
    run(f"4K in-capsule, +ACK, bg {nbg} CPUs x QD{qd} (other CPUs)", nbg, qd, src_ack=True)
    run(f"4K in-capsule, +ACK, bg {nbg} thr x QD{qd} on the SAME CPU", nbg, qd, same_cpu=True, src_ack=True)
    run(f">4K (R2T), +R2T, bg {nbg} CPUs x QD{qd}", nbg, qd, src_r2t=True, large=True)
