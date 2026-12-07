#!/usr/bin/env python3
# Carried 2026-12-06 with the investigation record (see the note atop docs/investigation/README.md): paths rewritten mechanically, nothing else changed.
import random, itertools, sys
sys.path.insert(0, "<scratch>/ticket-liveness-sim")
from sim import Sim, Thread, run_case

X = 5
same = lambda sim: [Thread(0, lambda: X, 1)]
print("== (i) extra cases ==")
run_case("2 paths RR, linux, ACRE", 3000, same, npath=2)
run_case("2 paths RR, linux, ACRE, +ACK", 3000, same, npath=2, src_ack=True)
run_case("3 paths RR, linux, ACRE, depth 1023 (64-bit words)", 3000, same, depth=1023)
run_case("3 paths RR, linux, PATH, depth 1023 (64-bit words)", 3000, same, depth=1023, status="PATH")
run_case("3 paths RR, standard, ACRE, +ACK +R2T large", 3000, same, profile="standard", src_ack=True, src_r2t=True, large=True)
run_case("3 paths RR, linux, ACRE, max_retries=5, block owned by CN1", 3000, lambda sim: [Thread(0, lambda: 256+5, 1)])

print("== table: profile x sources, N=20000 writes each ==")
N = 20000
def wl_ii(V):
    def f(sim):
        r = random.Random(11)
        return [Thread(0, lambda: r.randrange(V), 32)]
    return f
def wl_iii(region, qd):
    def f(sim):
        c = itertools.count()
        return [Thread(0, lambda: next(c) % region, qd)]
    return f
def wl_iv(T, H):
    def f(sim):
        r = random.Random(13)
        return [Thread(c, lambda: r.randrange(H), 1) for c in range(T)]
    return f
cfgs = [
    ("linux    none          ", dict(profile="linux")),
    ("linux    ACK (4K)      ", dict(profile="linux", src_ack=True)),
    ("linux    ACK+R2T large ", dict(profile="linux", src_ack=True, src_r2t=True, large=True)),
    ("standard none          ", dict(profile="standard")),
    ("standard ACK (4K)      ", dict(profile="standard", src_ack=True)),
    ("standard ACK+R2T large ", dict(profile="standard", src_ack=True, src_r2t=True, large=True)),
]
for wname, wl in [("(i) same block QD1", same),
                  ("(ii) random QD32 V=1e5", wl_ii(10**5)),
                  ("(iii) sequential QD8 region 1e6", wl_iii(10**6, 8)),
                  ("(iv) T=16 H=4096", wl_iv(16, 4096)),
                  ("(iv) T=16 H=256", wl_iv(16, 256))]:
    for cname, kw in cfgs:
        run_case(f"{wname:<32s} {cname}", N if wname[1] != 'i' or wname.startswith('(ii') or wname.startswith('(iv') else 3000, wl, **kw)

print("== (iv) under queue-depth policy ==")
for H in (256, 4096):
    run_case(f"T=16 H={H} linux ACRE queue-depth", N, wl_iv(16, H), policy="qd")
    run_case(f"T=16 H={H} linux ACRE queue-depth +ACK", N, wl_iv(16, H), policy="qd", src_ack=True)
print("== (iv) many writers, one block: error rate vs retry limit ==")
for T in (2, 4, 8):
    run_case(f"T={T} H=1 linux ACRE", N, wl_iv(T, 1))
