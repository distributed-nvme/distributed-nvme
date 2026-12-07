#!/usr/bin/env python3
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
# Desktop-side summarizer for the v2 M2/M3 runs (round_v2.sh). Each --m3 / --m2 argument is one
# run.sh output directory holding ONE round. Prints markdown.
#   summarize_v2.py --m3 R1 --m3 R2 --m3 R3 --m2 R1 --m2 R2 --m2 R3 [--compact]
# Every number: VM-only, emulated devices, prototype.
# M2 latencies are exact order statistics of fio's per-IO latency logs (<phase>_lat.1.log, ns),
# not fio's binned JSON percentiles (bins about 8.2 us wide between 524 and 1049 us).

import argparse
import glob
import json
import os
import statistics

LABEL = "VM-only, emulated devices, prototype"
MIB = 1 << 20


def kv(line):
    d = {}
    for tok in line.split()[1:]:
        if "=" in tok:
            k, v = tok.split("=", 1)
            d[k] = v
    return d


def parse_out(rundir):
    """Result lines of out.log in order, each with the SETTLE line that preceded it."""
    res = []
    settle = None
    with open(os.path.join(rundir, "out.log"), errors="replace") as f:
        for ln in f:
            tag = ln.split(" ", 1)[0]
            if tag == "SETTLE":
                settle = kv(ln)
            elif tag in ("M3", "M2", "M2-FILL", "M3-MICRO", "M3-MICRO-BASE"):
                d = kv(ln)
                d["_tag"] = tag
                d["_settle"] = settle
                res.append(d)
                settle = None
    return res


def settle_s(st):
    """sync + FLUSH CACHE time of a SETTLE line (the global sync already flushes the disk)"""
    if not st:
        return None
    a, b = num(st.get("sync_s")), num(st.get("flush_s"))
    return None if a is None or b is None else a + b


def num(x):
    if x is None:
        return None
    try:
        return float(str(x).rstrip("us").rstrip("s"))
    except ValueError:
        return None


def fmt(v, nd=1):
    if v is None:
        return "?"
    if abs(v) >= 10000:
        return "{:,.0f}".format(v)
    if abs(v) >= 1000:
        return "{:,.0f}".format(v)
    return ("{:.%df}" % nd).format(v)


def med(vals):
    v = [x for x in vals if x is not None]
    return statistics.median(v) if v else None


def mmm(vals, nd=1, sep="-"):
    """median [min-max]"""
    v = [x for x in vals if x is not None]
    if not v:
        return "?"
    if len(v) == 1:
        return fmt(v[0], nd)
    return "%s [%s%s%s]" % (fmt(statistics.median(v), nd), fmt(min(v), nd), sep, fmt(max(v), nd))


def runs_list(vals, nd=1):
    return " / ".join(fmt(x, nd) for x in vals)


def pct(sorted_vals, p):
    """nearest-rank percentile"""
    n = len(sorted_vals)
    if n == 0:
        return None
    k = max(1, int(-(-p * n // 100)))  # ceil(p/100*n)
    return sorted_vals[min(n, k) - 1]


def latlog(path):
    """per-IO latencies in us from a fio lat log (value in ns)"""
    out = []
    with open(path) as f:
        for ln in f:
            parts = ln.split(",")
            if len(parts) >= 2:
                out.append(int(parts[1]) / 1000.0)
    return out


def lat_stats(lat):
    s = sorted(lat)
    if not s:
        return None
    p50 = pct(s, 50)
    thr = max(10000.0, 10 * p50)  # a stall: over 10 ms and over 10x the pass's own median
    return {"n": len(s), "p50": p50, "p90": pct(s, 90), "p99": pct(s, 99), "p999": pct(s, 99.9),
            "mean": statistics.fmean(s), "max": s[-1], "n_over_10ms": sum(1 for x in s if x > thr),
            "stall_thr": thr}


# ---------------------------------------------------------------- M3

KINDS = ["local-falloc", "tcp-falloc", "local-nofalloc", "tcp-nofalloc"]
SIZES = [1 * MIB, 4 * MIB, 16 * MIB]
KIND_NAME = {
    "local-falloc": "local aio --fallocate (native: fallocate ZERO_RANGE)",
    "tcp-falloc": "NVMe/TCP to DN, aio --fallocate (native end to end)",
    "local-nofalloc": "local aio, no fallocate (bdev-layer emulation, via passthru)",
    "tcp-nofalloc": "NVMe/TCP to DN, aio no fallocate (WZ crosses without data, DN emulates)",
}


def m3_rows(dirs):
    rows = {}
    for d in dirs:
        for r in parse_out(d):
            if r["_tag"] == "M3" and "FAILED" not in r:
                rows.setdefault((r["kind"], int(r["size"])), []).append(r)
    return rows


def m3_derived(x, size):
    p = x["p50_p99_p999_us"].split(",")
    zeroed_ops = float(x["iops"]) * float(x["runtime"])

    def delta(key):
        v = x.get(key, "-:-,-:-").split(",")
        try:
            o0, b0 = (float(t) for t in v[0].split(":"))
            o1, b1 = (float(t) for t in v[1].split(":"))
        except ValueError:
            return None, None
        return o1 - o0, b1 - b0

    wire_ops, wire_bytes = delta("bdev_writes_before_after")
    base_ops, base_bytes = delta("base_writes_before_after")
    st = x.get("_settle") or {}
    return {
        "iops": num(x["iops"]), "mibps": num(x["mibps"]), "p50": num(p[0]), "p99": num(p[1]),
        "p999": num(p[2]), "max": num(x["max_us"]), "runtime": num(x["runtime"]), "passes": num(x["passes"]),
        "wire_ratio": wire_bytes / (zeroed_ops * size) if wire_bytes is not None and zeroed_ops else None,
        "base_ratio": base_bytes / (zeroed_ops * size) if base_bytes is not None and zeroed_ops else None,
        "base_ops_per_wz": base_ops / zeroed_ops if base_ops is not None and zeroed_ops else None,
        "flush_s": settle_s(st), "host": x.get("host_view", "n/a"),
        "falloc": x.get("aio_fallocate"), "wz": x.get("wz_supported", x.get("wz_native")),
    }


def m3_full(dirs):
    rows = m3_rows(dirs)
    out = ["| Base | Size | runs | WZ/s | MiB/s zeroed | p50 (us) | p99 (us) | p99.9 (us) | max (us) | runtime (s) | base writes per WZ | data bytes per zeroed byte: wire / base | sync+flush before the cell (s) | aio fallocate / wz_supported / host view |",
           "|---|---|---|---|---|---|---|---|---|---|---|---|---|---|"]
    for kind in KINDS:
        for size in SIZES:
            rs = rows.get((kind, size))
            if not rs:
                continue
            dd = [m3_derived(x, size) for x in rs]
            g = lambda k: [d[k] for d in dd]  # noqa: E731
            out.append("| %s | %d MiB | %d | %s | %s | %s | %s | %s | %s | %s | %s | %s / %s | %s | %s / %s / %s |" % (
                KIND_NAME[kind], size >> 20, len(rs), mmm(g("iops"), 0), mmm(g("mibps"), 0), mmm(g("p50")),
                mmm(g("p99")), mmm(g("p999")), mmm(g("max"), 0), mmm(g("runtime"), 2),
                mmm(g("base_ops_per_wz"), 2), mmm(g("wire_ratio"), 2) if kind.startswith("tcp") else "n/a",
                mmm(g("base_ratio"), 2), mmm(g("flush_s"), 2), dd[0]["falloc"], dd[0]["wz"],
                dd[0]["host"].replace(",", " ")))
    return "\n".join(out)


def m3_compact(dirs):
    rows = m3_rows(dirs)
    out = ["| Base | Size | WZ/s | MiB/s zeroed | p50 lat (us) | p99 lat (us) | max (us) |",
           "|---|---|---|---|---|---|---|"]
    for kind in KINDS:
        emu = "nofalloc" in kind
        for size in SIZES:
            rs = rows.get((kind, size))
            if not rs:
                continue
            dd = [m3_derived(x, size) for x in rs]
            g = lambda k: [d[k] for d in dd]  # noqa: E731
            if emu:
                # stall-dominated tails: show the range over the runs, never a single "median"
                p99 = "%s-%s" % (fmt(min(g("p99"))), fmt(max(g("p99"))))
                mx = "%s-%s s (†)" % (fmt(min(g("max")) / 1e6, 2), fmt(max(g("max")) / 1e6, 2))
            else:
                p99 = mmm(g("p99"))
                mx = mmm(g("max"), 0)
            out.append("| %s | %d MiB | %s | %s | %s | %s | %s |" % (
                KIND_NAME[kind], size >> 20, mmm(g("iops"), 0), mmm(g("mibps"), 0), mmm(g("p50")), p99, mx))
    return "\n".join(out)


def m3_micro(dirs):
    out = ["| Size | Extent state | run | calls | p50 (us) | p99 (us) | mean (us) | max (us) |",
           "|---|---|---|---|---|---|---|---|"]
    base = ["| Call through ctypes | run | calls | p50 (us) | p99 (us) | mean (us) |", "|---|---|---|---|---|---|"]
    rows = []
    for i, d in enumerate(dirs):
        for f in glob.glob(os.path.join(d, "logs", "m3", "micro", "micro.json")):
            j = json.load(open(f))
            for k, r in enumerate(j["results"]):
                rows.append((r["size"], k % 3, i, "| %d MiB | %s | %d | %d | %s | %s | %s | %s |" % (
                    r["size"] >> 20, r["state"], i + 1, r["n"], fmt(r["p50_us"], 2), fmt(r["p99_us"], 2),
                    fmt(r["mean_us"], 2), fmt(r["max_us"], 1))))
            for name, r in j.get("baseline", {}).items():
                base.append("| %s | %d | %d | %s | %s | %s |" % (name, i + 1, r["n"], fmt(r["p50_us"], 2),
                                                             fmt(r["p99_us"], 2), fmt(r["mean_us"], 2)))
    out += [x[3] for x in sorted(rows)]
    return "\n".join(base) + "\n\n" + "\n".join(out)


def m3_micro_compact(dirs):
    """p50 per size/state: median over runs [min-max]; baseline"""
    acc, base = {}, {}
    for d in dirs:
        for f in glob.glob(os.path.join(d, "logs", "m3", "micro", "micro.json")):
            j = json.load(open(f))
            for r in j["results"]:
                acc.setdefault((r["size"], r["state"]), []).append(r)
            for name, r in j.get("baseline", {}).items():
                base.setdefault(name, []).append(r)
    if not acc:
        return "(no micro results)"
    out = ["| Size | hole p50 / p99 (us) | unwritten p50 / p99 (us) | written p50 / p99 (us) |", "|---|---|---|---|"]
    for size in SIZES:
        cells = []
        for state in ("hole", "unwritten", "written"):
            rs = acc.get((size, state), [])
            cells.append("%s / %s" % (fmt(med([r["p50_us"] for r in rs]), 1), fmt(med([r["p99_us"] for r in rs]), 1)))
        out.append("| %d MiB | %s |" % (size >> 20, " | ".join(cells)))
    b = "; ".join("%s p50 %s us (runs: %s)" % (n, fmt(med([r["p50_us"] for r in rs]), 2),
                                              runs_list([r["p50_us"] for r in rs], 2)) for n, rs in base.items())
    return "\n".join(out) + "\n\nctypes call overhead in the same script: " + b


# ---------------------------------------------------------------- M2

def cfg_parts(cfg):
    z, c, rest = cfg.split("-", 2)
    return z[3], c[1:], rest


BASE_NAME = {"falloc": "aio --fallocate, sparse file (native WZ)",
             "nofalloc": "aio, no fallocate, sparse file (DN emulates WZ)",
             "falloc-pre": "aio --fallocate, file preallocated (control)",
             "nofalloc-pre": "aio, no fallocate, file preallocated"}


def m2_collect(dirs):
    """{(cfg, qd, phase): [per-round dict]}, {(cfg, qd): [fill lines]}"""
    fw, fill = {}, {}
    for d in dirs:
        for r in parse_out(d):
            if r["_tag"] == "M2":
                cfg, qd, ph = r["cfg"], int(r.get("qd", "1")), r["phase"]
                name = {"first_write": "fw", "overwrite": "ow"}[ph] + ("32" if qd == 32 else "")
                logs = glob.glob(os.path.join(d, "logs", "m2-*", cfg, name + "_lat.1.log"))
                st = lat_stats(latlog(logs[0])) if logs else None
                v = r["ios_iops_mean_p50_p90_p99_p999_max"].split(",")
                r["_fio"] = {"ios": num(v[0]), "iops": num(v[1]), "mean": num(v[2]), "p50": num(v[3]),
                             "p99": num(v[5]), "p999": num(v[6]), "max": num(v[7])}
                r["_lat"] = st
                r["_run"] = d
                fw.setdefault((cfg, qd, ph), []).append(r)
            elif r["_tag"] == "M2-FILL":
                fill.setdefault((r["cfg"], int(r["qd"])), []).append(r)
    return fw, fill


def L(r, k):
    """exact latency stat from the lat log, else fio's binned value"""
    if r.get("_lat"):
        return r["_lat"][k]
    return r["_fio"].get(k)


CFG_ORDER = []
for _c in ("1", "4"):
    for _b in ("falloc", "nofalloc", "falloc-pre", "nofalloc-pre"):
        for _z in ("0", "1"):
            CFG_ORDER.append("zoa%s-c%s-%s" % (_z, _c, _b))


def m2_qd1(fw, compact=False):
    out = ["| Cluster | DN base | zero-on-allocate | N per run | first write p50 / p99 / mean (us) | overwrite p50 / p99 (us) | first-write IOPS | stalled first writes per run (> 10 ms and > 10x p50) |",
           "|---|---|---|---|---|---|---|---|"]
    for cfg in CFG_ORDER:
        a = fw.get((cfg, 1, "first_write"))
        b = fw.get((cfg, 1, "overwrite"))
        if not a:
            continue
        z, c, base = cfg_parts(cfg)
        nd = 1
        out.append("| %s MiB | %s | %s | %d | %s / %s / %s | %s / %s | %s | %s |" % (
            c, BASE_NAME[base], "on" if z == "1" else "off", int(a[0]["_fio"]["ios"]),
            mmm([L(r, "p50") for r in a], nd), mmm([L(r, "p99") for r in a], nd), mmm([L(r, "mean") for r in a], nd),
            mmm([L(r, "p50") for r in b or []], nd), mmm([L(r, "p99") for r in b or []], nd),
            mmm([r["_fio"]["iops"] for r in a], 0),
            " / ".join(str(r["_lat"]["n_over_10ms"]) if r.get("_lat") else "?" for r in a)))
    return "\n".join(out)


def pair_rounds(fw, cfg_off, cfg_on, qd, key):
    """per-round on - off for stat key (rounds matched by run dir order)"""
    off = {r["_run"]: L(r, key) for r in fw.get((cfg_off, qd, "first_write"), [])}
    on = {r["_run"]: L(r, key) for r in fw.get((cfg_on, qd, "first_write"), [])}
    return [on[k] - off[k] for k in sorted(off) if k in on and on[k] is not None and off[k] is not None]


def m2_deltas(fw):
    out = ["| Cluster | DN base | QD | on - off, p50 per round (us) | median | on - off, mean per round (us) | median | on - off, p99 per round (us) |",
           "|---|---|---|---|---|---|---|---|"]
    for c in ("1", "4"):
        for base in ("falloc", "falloc-pre", "nofalloc"):
            for qd in (1, 32):
                off, on = "zoa0-c%s-%s" % (c, base), "zoa1-c%s-%s" % (c, base)
                d50 = pair_rounds(fw, off, on, qd, "p50")
                if not d50:
                    continue
                dm = pair_rounds(fw, off, on, qd, "mean")
                d99 = pair_rounds(fw, off, on, qd, "p99")
                out.append("| %s MiB | %s | %d | %s | %s | %s | %s | %s |" % (
                    c, BASE_NAME[base], qd, runs_list(d50), fmt(med(d50)), runs_list(dm), fmt(med(dm)), runs_list(d99)))
    return "\n".join(out)


def m2_alloc_cost(fw):
    out = ["| Cluster | DN file | off: first write p50 - overwrite p50, per round (us) | median | off: first write mean - overwrite mean, per round (us) |",
           "|---|---|---|---|---|"]
    for c in ("1", "4"):
        for base in ("falloc", "nofalloc", "falloc-pre"):
            cfg = "zoa0-c%s-%s" % (c, base)
            a = {r["_run"]: r for r in fw.get((cfg, 1, "first_write"), [])}
            b = {r["_run"]: r for r in fw.get((cfg, 1, "overwrite"), [])}
            ks = [k for k in sorted(a) if k in b]
            if not ks:
                continue
            d50 = [L(a[k], "p50") - L(b[k], "p50") for k in ks]
            dm = [L(a[k], "mean") - L(b[k], "mean") for k in ks]
            out.append("| %s MiB | %s | %s | %s | %s |" % (c, BASE_NAME[base], runs_list(d50), fmt(med(d50)), runs_list(dm)))
    return "\n".join(out)


def m2_qd32(fw):
    out = ["| Cluster | DN base | zero-on-allocate | N per run | QD32 first write: IOPS / p50 / p99 / mean (us) | QD32 overwrite: IOPS / p50 / p99 (us) | QD1 overwrite IOPS | QD1 first-write IOPS |",
           "|---|---|---|---|---|---|---|---|"]
    for cfg in CFG_ORDER:
        a = fw.get((cfg, 32, "first_write"))
        if not a:
            continue
        b = fw.get((cfg, 32, "overwrite"), [])
        o1 = fw.get((cfg, 1, "overwrite"), [])
        f1 = fw.get((cfg, 1, "first_write"), [])
        z, c, base = cfg_parts(cfg)
        out.append("| %s MiB | %s | %s | %d | %s / %s / %s / %s | %s / %s / %s | %s | %s |" % (
            c, BASE_NAME[base], "on" if z == "1" else "off", int(a[0]["_fio"]["ios"]),
            mmm([r["_fio"]["iops"] for r in a], 0), mmm([L(r, "p50") for r in a], 0), mmm([L(r, "p99") for r in a], 0),
            mmm([L(r, "mean") for r in a], 0),
            mmm([r["_fio"]["iops"] for r in b], 0), mmm([L(r, "p50") for r in b], 0), mmm([L(r, "p99") for r in b], 0),
            mmm([r["_fio"]["iops"] for r in o1], 0), mmm([r["_fio"]["iops"] for r in f1], 0)))
    return "\n".join(out)


def m2_fill(fill, compact=False):
    if compact:
        out = ["| Cluster | DN base | zero-on-allocate | QD1: s to full / MiB/s until full / MiB/s to 50% | QD32: s to full / MiB/s until full / MiB/s to 50% | QD32 fio p50 / p99 over the whole fill (us) |",
               "|---|---|---|---|---|---|"]
    else:
        out = ["| Cluster | DN base | zero-on-allocate | QD | clusters | w_first | to 50%: s | to 50%: MiB/s | to 90%: s | to 100%: s | writes until full | MiB/s until full | fio total IOs | fio p50 (us) | fio p99 (us) | poll (ms) | sync+flush before (s) |",
               "|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|"]
    for cfg in CFG_ORDER:
        if (cfg, 1) not in fill and (cfg, 32) not in fill:
            continue
        z, c, base = cfg_parts(cfg)
        head = "%s MiB | %s | %s" % (c, BASE_NAME[base], "on" if z == "1" else "off")
        if compact:
            cells = []
            for qd in (1, 32):
                rs = fill.get((cfg, qd), [])
                cells.append("%s / %s / %s" % (mmm([num(x["t100"]) for x in rs], 2),
                                               mmm([num(x["until_full_mibps"]) for x in rs], 2),
                                               mmm([num(x.get("mibps50")) for x in rs], 1)))
            rs = fill.get((cfg, 32), [])
            out.append("| %s | %s | %s | %s / %s |" % (head, cells[0], cells[1], mmm([num(x["fio_p50"]) for x in rs], 0),
                                                      mmm([num(x["fio_p99"]) for x in rs], 0)))
        else:
            for qd in (1, 32):
                rs = fill.get((cfg, qd), [])
                if not rs:
                    continue
                out.append("| %s | %d | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |" % (
                    head, qd, rs[0]["clusters"], runs_list([num(x.get("w_first")) for x in rs], 0),
                    mmm([num(x["t50"]) for x in rs], 3), mmm([num(x.get("mibps50")) for x in rs], 2),
                    mmm([num(x["t90"]) for x in rs], 2), mmm([num(x["t100"]) for x in rs], 2),
                    mmm([num(x["until_full_writes"]) for x in rs], 0), mmm([num(x["until_full_mibps"]) for x in rs], 2),
                    mmm([num(x["fio_ios"]) for x in rs], 0), mmm([num(x["fio_p50"]) for x in rs], 0),
                    mmm([num(x["fio_p99"]) for x in rs], 0), mmm([num(x["poll_ms"]) for x in rs], 1),
                    mmm([settle_s(x.get("_settle")) for x in rs], 2)))
    return "\n".join(out)


def m2_evidence(fw):
    out = ["| Cluster | DN base | zero-on-allocate | QD | first writes | DN base (dn1_base) bytes written in the pass | per allocated cluster | CN DN1n1 write ops / bytes | DN file bytes allocated |",
           "|---|---|---|---|---|---|---|---|---|"]
    for cfg in CFG_ORDER:
        for qd in (1, 32):
            rs = fw.get((cfg, qd, "first_write"))
            if not rs:
                continue
            z, c, base = cfg_parts(cfg)
            dnb = [r.get("dn_base_write_ops_bytes_delta", "?,?").split(",")[1] for r in rs]
            n = int(rs[0]["_fio"]["ios"])
            per = [(int(x) - 0) / n if x.lstrip("-").isdigit() else None for x in dnb]
            out.append("| %s MiB | %s | %s | %d | %d | %s | %s | %s | %s |" % (
                c, BASE_NAME[base], "on" if z == "1" else "off", qd, n, " / ".join(dnb),
                " / ".join(fmt(p / 1024, 0) + " KiB" if p is not None else "?" for p in per),
                " / ".join(r["DN1n1_write_ops_bytes_delta"] for r in rs),
                " / ".join(r["dn_file_bytes_delta"] for r in rs)))
    return "\n".join(out)


def m2_stalls(fw):
    out = ["| Config | QD | phase | run | n | p50 (us) | mean (us) | max (us) | stalled IOs (> 10 ms and > 10x p50) | sync+flush before (s) |", "|---|---|---|---|---|---|---|---|---|---|"]
    for cfg in CFG_ORDER:
        for qd in (1, 32):
            for ph in ("first_write", "overwrite"):
                for i, r in enumerate(fw.get((cfg, qd, ph), [])):
                    st = r.get("_lat")
                    if st and st["max"] > st["stall_thr"]:
                        out.append("| %s | %d | %s | %d | %d | %s | %s | %s | %d | %s |" % (
                            cfg, qd, ph, i + 1, st["n"], fmt(st["p50"]), fmt(st["mean"]), fmt(st["max"], 0), st["n_over_10ms"],
                            fmt(settle_s(r.get("_settle")), 2)))
    return "\n".join(out)


def settle_table(dirs):
    acc = {}
    for d in dirs:
        with open(os.path.join(d, "out.log"), errors="replace") as f:
            for ln in f:
                if ln.startswith("SETTLE "):
                    r = kv(ln)
                    w = r["what"]
                    key = w.split("-")[0] if w.startswith("m3") else w.rsplit("-", 1)[-1]
                    acc.setdefault(key, []).append(settle_s(r))
    out = ["| settle before | count | sync + flush time median [min-max] (s) |", "|---|---|---|"]
    for k, v in sorted(acc.items()):
        out.append("| %s | %d | %s |" % (k, len(v), mmm(v, 3)))
    return "\n".join(out)


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--m3", action="append", default=[])
    p.add_argument("--m2", action="append", default=[])
    p.add_argument("--compact", action="store_true")
    a = p.parse_args()
    if a.m3:
        print("### M3 bdevperf QD1 write_zeroes, -t 15 per cell, %d runs: median [min-max] (%s)\n" % (len(a.m3), LABEL))
        print(m3_compact(a.m3) if a.compact else m3_full(a.m3))
        print("\nEmulated rows show p99 and max as min-max over the runs. (†) max of emulated cells: multi-second stalls of the virtual disk inside the cell (each cell writes several GB), a range over the runs, not a typical value; the full table has p99.9 too.\n")
        print("### M3 supplement: fallocate(ZERO_RANGE) syscall alone, O_DIRECT ext4 file, medians of %d runs (%s)\n" % (len(a.m3), LABEL))
        print(m3_micro_compact(a.m3) if a.compact else m3_micro(a.m3))
    if a.m2:
        fw, fill = m2_collect(a.m2)
        print("\n### M2 (1) 4 KiB first writes at QD1, exact percentiles from per-IO logs, %d rounds: median [min-max] (%s)\n" % (len(a.m2), LABEL))
        print(m2_qd1(fw, a.compact))
        print("\n### M2 cost of zero-on-allocate: on - off per round, paired by round (%s)\n" % LABEL)
        print(m2_deltas(fw))
        print("\n### M2 allocation cost without zeroing: first write - overwrite, QD1 (%s)\n" % LABEL)
        print(m2_alloc_cost(fw))
        print("\n### M2 (1b) first writes at QD32 (strided, one per cluster) and the QD1 vs QD32 ceiling (%s)\n" % LABEL)
        print(m2_qd32(fw))
        print("\n### M2 (2) fio randwrite 4 KiB until every cluster of a fresh 2 GiB lvol is allocated (%s)\n" % LABEL)
        print(m2_fill(fill, a.compact))
        if not a.compact:
            print("\n### M2 zeroing evidence, DN side and CN side (%s)\n" % LABEL)
            print(m2_evidence(fw))
            print("\n### M2 passes with stalls (an IO over 10 ms and over 10x the pass median) (%s)\n" % LABEL)
            print(m2_stalls(fw))
    if not a.compact and (a.m2 or a.m3):
        print("\n### Settle steps: time of sync + FLUSH CACHE to the virtual disk before each phase (%s)\n" % LABEL)
        print(settle_table(a.m3 + a.m2))


if __name__ == "__main__":
    main()
