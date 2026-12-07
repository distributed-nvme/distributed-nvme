#!/usr/bin/env python3
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
# Desktop-side: parse the M2/M3 run directories (run.sh output dirs) and print markdown tables.
# Usage: summarize.py --m3 RUNDIR [--m3 RUNDIR ...] --m2 RUNDIR [--m2 RUNDIR ...]
# Several --m2 dirs = repeated rounds of the same matrix: the tables show the median and, in
# brackets, min-max over rounds.

import argparse
import glob
import json
import os
import re
import statistics

LABEL = "VM-only, emulated devices, prototype"


def kv(line):
    d = {}
    for tok in line.split()[1:]:
        if "=" in tok:
            k, v = tok.split("=", 1)
            d[k] = v
    return d


def lines(rundir, prefix):
    out = []
    with open(os.path.join(rundir, "out.log"), errors="replace") as f:
        for ln in f:
            if ln.startswith(prefix + " "):
                out.append(kv(ln))
    return out


def num(x):
    try:
        return float(str(x).rstrip("us").rstrip("s"))
    except (TypeError, ValueError):
        return None


def fmt(v, nd=1):
    if v is None:
        return "?"
    if abs(v) >= 1000:
        return "{:,.0f}".format(v)
    return ("{:.%df}" % nd).format(v)


def agg(vals, nd=1):
    vals = [v for v in vals if v is not None]
    if not vals:
        return "?"
    if len(vals) == 1:
        return fmt(vals[0], nd)
    return "%s [%s-%s]" % (fmt(statistics.median(vals), nd), fmt(min(vals), nd), fmt(max(vals), nd))


KIND_DESC = {
    "local-falloc": "aio --fallocate, local (sparse file; steady state = unwritten extents)",
    "tcp-falloc": "DN aio --fallocate over NVMe/TCP loopback",
    "local-nofalloc": "aio without --fallocate, local, through a passthru (bdev-layer emulation)",
    "tcp-nofalloc": "DN aio without --fallocate over NVMe/TCP (WZ crosses the wire, DN emulates)",
}


def m3_tables(dirs):
    rows = {}
    for d in dirs:
        for r in lines(d, "M3"):
            if "FAILED" in r:
                continue
            rows.setdefault((r["kind"], int(r["size"])), []).append(r)
    out = []
    out.append("| Base (bdevperf, QD1, write_zeroes) | Size | t (s) | IOPS | MiB/s zeroed | mean lat = 1/IOPS (us) | p50 (us) | p99 (us) | p99.9 (us) | max (us) | data bytes written on the wire / base per zeroed byte | passes over the 4 GiB file |")
    out.append("|---|---|---|---|---|---|---|---|---|---|---|---|")
    order = ["local-falloc", "tcp-falloc", "local-nofalloc", "tcp-nofalloc"]
    for kind in order:
        for size in (1 << 20, 4 << 20, 16 << 20):
            rs = rows.get((kind, size))
            if not rs:
                continue
            p = [x["p50_p99_p999_us"].split(",") for x in rs]

            def ratio(x, key):
                v = x.get(key, "-:-,-:-").split(",")
                try:
                    b0 = float(v[0].split(":")[1])
                    b1 = float(v[1].split(":")[1])
                except (ValueError, IndexError):
                    return None
                zeroed = float(x["iops"]) * float(x["runtime"]) * size
                return (b1 - b0) / zeroed if zeroed else None

            wire = [ratio(x, "bdev_writes_before_after") for x in rs]
            base = [ratio(x, "base_writes_before_after") for x in rs]
            out.append("| %s | %d MiB | %s | %s | %s | %s | %s | %s | %s | %s | %s / %s | %s |" % (
                KIND_DESC.get(kind, kind), size >> 20, rs[0]["t"],
                agg([num(x["iops"]) for x in rs], 0), agg([num(x["mibps"]) for x in rs], 0),
                agg([1e6 / num(x["iops"]) for x in rs], 1), agg([num(a[0]) for a in p]),
                agg([num(a[1]) for a in p]), agg([num(a[2]) for a in p]),
                agg([num(x["max_us"]) for x in rs]),
                agg(wire, 2) if "tcp" in kind else "n/a", agg(base, 2),
                agg([num(x["passes"]) for x in rs], 2)))
    return "\n".join(out)


def m3_micro(dirs):
    out = ["| Size | Extent state of the range | run | calls | p50 (us) | p99 (us) | mean (us) | max (us) | MiB/s at QD1 |",
           "|---|---|---|---|---|---|---|---|---|"]
    found = False
    rows = []
    for i, d in enumerate(dirs):
        for f in glob.glob(os.path.join(d, "logs", "m3", "micro", "micro.json")):
            j = json.load(open(f))
            for k, r in enumerate(j["results"]):
                found = True
                rows.append((r["size"], k % 3, i, "| %d MiB | %s | %d | %d | %s | %s | %s | %s | %s |" % (
                    r["size"] >> 20, r["state"], i + 1, r["n"], fmt(r["p50_us"]), fmt(r["p99_us"]),
                    fmt(r["mean_us"]), fmt(r["max_us"]), fmt(r["mib_per_s_at_qd1"]))))
    out += [x[3] for x in sorted(rows)]
    return "\n".join(out) if found else "(no micro results)"


def m2_tables(dirs):
    fw, fill = {}, {}
    for d in dirs:
        for r in lines(d, "M2"):
            fw.setdefault((r["cfg"], r["phase"]), []).append(r)
        for r in lines(d, "M2-FILL"):
            fill.setdefault((r["cfg"], int(r["qd"])), []).append(r)
    cfgs = []
    for c in ["zoa0-c1-falloc", "zoa1-c1-falloc", "zoa0-c1-nofalloc", "zoa1-c1-nofalloc",
              "zoa0-c4-falloc", "zoa1-c4-falloc", "zoa0-c4-nofalloc", "zoa1-c4-nofalloc"]:
        if (c, "first_write") in fw:
            cfgs.append(c)

    def desc(c):
        m = re.match(r"zoa([01])-c(\d+)-(\w+)", c)
        return "%s | %s MiB | %s" % ("on" if m.group(1) == "1" else "off", m.group(2),
                                     "native WZ (aio --fallocate)" if m.group(3) == "falloc"
                                     else "emulated WZ (aio, no fallocate)")

    t1 = ["| zero-on-allocate | cluster | DN base | write | IOPS | mean (us) | p50 (us) | p99 (us) | p99.9 (us) | max (us) | allocated |",
          "|---|---|---|---|---|---|---|---|---|---|---|"]
    for c in cfgs:
        for ph, name in (("first_write", "first write (new cluster)"), ("overwrite", "overwrite (allocated)")):
            rs = fw.get((c, ph), [])
            if not rs:
                continue
            v = [x["ios_iops_mean_p50_p90_p99_p999_max"].split(",") for x in rs]
            t1.append("| %s | %s | %s | %s | %s | %s | %s | %s | %s |" % (
                desc(c), name, agg([num(a[1]) for a in v], 0), agg([num(a[2]) for a in v]),
                agg([num(a[3]) for a in v]), agg([num(a[5]) for a in v]), agg([num(a[6]) for a in v]),
                agg([num(a[7]) for a in v]), rs[0]["lvA_allocated"]))
    t2 = ["| zero-on-allocate | cluster | DN base | QD | clusters | to 50%: s | to 50%: MiB/s | to 90%: s | to 100%: s | writes until full | IOPS until full | MiB/s until full | fio p50 (us) | fio p99 (us) |",
          "|---|---|---|---|---|---|---|---|---|---|---|---|---|---|"]
    for c in cfgs:
        for qd in (1, 32):
            rs = fill.get((c, qd), [])
            if not rs:
                continue
            def m50(x):
                t, w = num(x.get("t50")), num(x.get("w50"))
                return w * 4096 / 1048576 / t if t and w is not None else None
            t2.append("| %s | %d | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |" % (
                desc(c), qd, rs[0]["clusters"], agg([num(x["t50"]) for x in rs], 2),
                agg([m50(x) for x in rs], 1),
                agg([num(x["t90"]) for x in rs], 2), agg([num(x["t100"]) for x in rs], 2),
                agg([num(x["until_full_writes"]) for x in rs], 0),
                agg([num(x["until_full_iops"]) for x in rs], 0),
                agg([num(x["until_full_mibps"]) for x in rs], 2),
                agg([num(x["fio_p50"]) for x in rs]), agg([num(x["fio_p99"]) for x in rs])))
    extra = ["| zero-on-allocate | cluster | DN base | DN file bytes allocated by the first-write pass | CN DN1n1 write ops / bytes in that pass |",
             "|---|---|---|---|---|"]
    for c in cfgs:
        rs = fw.get((c, "first_write"), [])
        if rs:
            extra.append("| %s | %s | %s |" % (desc(c), " / ".join(x["dn_file_bytes_delta"] for x in rs),
                                               " / ".join(x["DN1n1_write_ops_bytes_delta"] for x in rs)))
    return "\n".join(t1), "\n".join(t2), "\n".join(extra)


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--m3", action="append", default=[])
    p.add_argument("--m2", action="append", default=[])
    p.add_argument("--compact", action="store_true")
    a = p.parse_args()
    if a.compact:
        print(compact(a.m3, a.m2))
        return
    if a.m3:
        print("### M3 bdevperf (%s)\n" % LABEL)
        print(m3_tables(a.m3))
        print("\n### M3 fallocate(ZERO_RANGE) syscall alone (%s)\n" % LABEL)
        print(m3_micro(a.m3))
    if a.m2:
        t1, t2, extra = m2_tables(a.m2)
        print("\n### M2 latency per 4 KiB write, QD1 (%s)\n" % LABEL)
        print(t1)
        print("\n### M2 throughput until fully allocated, randwrite 4 KiB (%s)\n" % LABEL)
        print(t2)
        print("\n### M2 zeroing evidence (%s)\n" % LABEL)
        print(extra)



def compact(m3dirs, m2dirs):
    """Short tables (medians over rounds) for the summary head."""
    med = lambda v: statistics.median([x for x in v if x is not None]) if any(x is not None for x in v) else None  # noqa: E731
    out = []
    rows = {}
    for d in m3dirs:
        for r in lines(d, "M3"):
            if "FAILED" not in r:
                rows.setdefault((r["kind"], int(r["size"])), []).append(r)
    if rows:
        out.append("M3, bdevperf QD1 write_zeroes, -t 15 per cell, medians of 2 runs (%s)\n" % LABEL)
        out.append("| Base | Size | WZ/s | MiB/s zeroed | p50 lat (us) | p99 lat (us) | max (us) |")
        out.append("|---|---|---|---|---|---|---|")
        names = {"local-falloc": "local aio --fallocate (native: fallocate ZERO_RANGE)",
                 "tcp-falloc": "NVMe/TCP to DN, aio --fallocate (native end to end)",
                 "local-nofalloc": "local aio, no fallocate (bdev-layer emulation, via passthru)",
                 "tcp-nofalloc": "NVMe/TCP to DN, aio no fallocate (WZ on the wire, DN emulates)"}
        for kind in ("local-falloc", "tcp-falloc", "local-nofalloc", "tcp-nofalloc"):
            for size in (1 << 20, 4 << 20, 16 << 20):
                rs = rows.get((kind, size))
                if not rs:
                    continue
                p = [x["p50_p99_p999_us"].split(",") for x in rs]
                out.append("| %s | %d MiB | %s | %s | %s | %s | %s |" % (
                    names[kind], size >> 20, fmt(med([num(x["iops"]) for x in rs]), 0),
                    fmt(med([num(x["mibps"]) for x in rs]), 0), fmt(med([num(a[0]) for a in p])),
                    fmt(med([num(a[1]) for a in p])), fmt(med([num(x["max_us"]) for x in rs]))))
    fw, fill = {}, {}
    for d in m2dirs:
        for r in lines(d, "M2"):
            fw.setdefault((r["cfg"], r["phase"]), []).append(r)
        for r in lines(d, "M2-FILL"):
            fill.setdefault((r["cfg"], int(r["qd"])), []).append(r)
    if fw:
        out.append("\nM2 (1), 4 KiB writes at QD1 from the kernel NVMe/TCP host, 512 per run, medians of 3 runs (%s)\n" % LABEL)
        out.append("| Cluster | DN base | zero-on-allocate | first write p50 / p99 / mean (us) | overwrite p50 / p99 (us) | first write IOPS | p50 cost of zeroing (on - off, us) |")
        out.append("|---|---|---|---|---|---|---|")
        for cm in ("1", "4"):
            for base, bname in (("falloc", "aio --fallocate (native WZ)"), ("nofalloc", "aio, no fallocate (DN emulates WZ)")):
                off_p50 = None
                for z in ("0", "1"):
                    c = "zoa%s-c%s-%s" % (z, cm, base)
                    a = [x["ios_iops_mean_p50_p90_p99_p999_max"].split(",") for x in fw.get((c, "first_write"), [])]
                    b = [x["ios_iops_mean_p50_p90_p99_p999_max"].split(",") for x in fw.get((c, "overwrite"), [])]
                    if not a:
                        continue
                    p50 = med([num(v[3]) for v in a])
                    if z == "0":
                        off_p50 = p50
                    out.append("| %s MiB | %s | %s | %s / %s / %s | %s / %s | %s | %s |" % (
                        cm, bname, "on" if z == "1" else "off", fmt(p50), fmt(med([num(v[5]) for v in a])),
                        fmt(med([num(v[2]) for v in a])), fmt(med([num(v[3]) for v in b])),
                        fmt(med([num(v[5]) for v in b])), fmt(med([num(v[1]) for v in a]), 0),
                        fmt(p50 - off_p50) if z == "1" and off_p50 is not None else "-"))
    if fill:
        out.append("\nM2 (2), fio randwrite 4 KiB on a fresh 2 GiB thin lvol until every cluster is allocated, medians of 3 runs (%s)\n" % LABEL)
        out.append("| Cluster | DN base | zero-on-allocate | QD1: s to full / MiB/s until full / MiB/s to 50% | QD32: s to full / MiB/s until full / MiB/s to 50% | QD32 fio p50 / p99 (us) |")
        out.append("|---|---|---|---|---|---|")
        for cm in ("1", "4"):
            for base, bname in (("falloc", "aio --fallocate (native WZ)"), ("nofalloc", "aio, no fallocate (DN emulates WZ)")):
                for z in ("0", "1"):
                    c = "zoa%s-c%s-%s" % (z, cm, base)
                    cells = []
                    for qd in (1, 32):
                        rs = fill.get((c, qd), [])
                        m50 = [num(x["w50"]) * 4096 / 1048576 / num(x["t50"]) if num(x.get("t50")) and num(x.get("w50")) is not None else None for x in rs]
                        cells.append("%s / %s / %s" % (fmt(med([num(x["t100"]) for x in rs]), 2),
                                                       fmt(med([num(x["until_full_mibps"]) for x in rs]), 2),
                                                       fmt(med(m50), 1)))
                    rs = fill.get((c, 32), [])
                    out.append("| %s MiB | %s | %s | %s | %s | %s / %s |" % (
                        cm, bname, "on" if z == "1" else "off", cells[0], cells[1],
                        fmt(med([num(x["fio_p50"]) for x in rs]), 0), fmt(med([num(x["fio_p99"]) for x in rs]), 0)))
    return "\n".join(out)


if __name__ == "__main__":
    main()
