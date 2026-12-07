#!/usr/bin/env python3
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
#  SPDX-License-Identifier: BSD-3-Clause
#
# M2 part 2: throughput until a fresh thin lvol is fully allocated.
# Starts fio (randwrite 4 KiB, direct, libaio, QD given, random map on: no block written twice) on the
# host block device of the lvol, and polls the CN over its RPC socket (one request pair per poll: the
# lvol bdev's num_allocated_clusters and its num_write_ops). When every cluster is allocated it
# sends SIGINT to fio. The "until full" figures use the CN's own counters: writes completed by the
# lvol bdev between the first poll that saw a write and the first poll that saw all clusters
# allocated (poll period about 8-9 ms: two pipelined RPCs, SPDK RPC server poll interval 4 ms).
# Rates to 50% / 90% use the same window start: (w50 - w_first) / (t50 - t_first). fio's own report
# covers its whole run until SIGINT (a few ms of extra overwrites after full allocation), so its
# percentiles mix allocating writes, overwrites and that tail. Label: VM-only, emulated devices,
# prototype.
#
# Usage: m2_fill.py --sock S --lvol LVS/LVOL --clusters N --dev /dev/nvmeXnY --qd Q --out OUT.json
#                   [--fio-out FIO.json] [--cpu 7] [--cap 300]

import argparse
import json
import os
import signal
import socket
import subprocess
import sys
import time


class Rpc:
    def __init__(self, path):
        self.s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.s.connect(path)
        self.buf = ""
        self.id = 0
        self.dec = json.JSONDecoder()

    def calls(self, reqs):
        out = []
        for method, params in reqs:
            self.id += 1
            out.append(json.dumps({"jsonrpc": "2.0", "method": method, "id": self.id, "params": params}))
        self.s.sendall("\n".join(out).encode())
        res = []
        while len(res) < len(reqs):
            b = self.buf.lstrip()
            try:
                obj, idx = self.dec.raw_decode(b)
                self.buf = b[idx:]
                if "error" in obj:
                    raise RuntimeError("RPC error: %s" % obj["error"])
                res.append(obj["result"])
                continue
            except ValueError:
                pass
            data = self.s.recv(65536)
            if not data:
                raise RuntimeError("RPC connection closed")
            self.buf += data.decode()
        return res


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--sock", required=True)
    p.add_argument("--lvol", required=True)
    p.add_argument("--clusters", type=int, required=True)
    p.add_argument("--dev", required=True)
    p.add_argument("--qd", type=int, required=True)
    p.add_argument("--out", required=True)
    p.add_argument("--fio-out")
    p.add_argument("--cpu", default="7")
    p.add_argument("--cap", type=int, default=300)
    a = p.parse_args()
    fio_out = a.fio_out or a.out + ".fio.json"

    rpc = Rpc(a.sock)

    def poll():
        bd, st = rpc.calls([("bdev_get_bdevs", {"name": a.lvol}), ("bdev_get_iostat", {"names": [a.lvol]})])
        return bd[0]["driver_specific"]["lvol"]["num_allocated_clusters"], st["bdevs"][0]["num_write_ops"]

    a0, w0 = poll()
    if a0 != 0:
        print("M2-FILL-ERROR lvol %s already has %d allocated clusters" % (a.lvol, a0))
        sys.exit(2)
    fio = ["fio", "--name=fill", "--filename=" + a.dev, "--ioengine=libaio", "--direct=1",
           "--iodepth=%d" % a.qd, "--rw=randwrite", "--bs=4k", "--runtime=%d" % a.cap, "--randseed=4242",
           "--lat_percentiles=1", "--percentile_list=50:90:99:99.9", "--cpus_allowed=" + a.cpu,
           "--output-format=json", "--output=" + fio_out]
    t_start = time.monotonic()
    proc = subprocess.Popen(fio, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
    timeline = []
    marks = {}
    t_first = None
    w_first = None
    last = None
    polls = 0
    status = "full"
    while True:
        t = time.monotonic()
        alloc, w = poll()
        polls += 1
        if (alloc, w) != last:
            timeline.append([round(t - t_start, 4), alloc, w - w0])
            last = (alloc, w)
        if t_first is None and (w > w0 or alloc > 0):
            t_first, w_first = t, w
        for frac in (0.5, 0.9, 1.0):
            if frac not in marks and alloc >= frac * a.clusters:
                marks[frac] = (t, w)
        if alloc >= a.clusters:
            break
        if proc.poll() is not None:
            status = "fio-ended-before-full"
            break
        if t - t_start > a.cap + 30:
            status = "timeout"
            break
        time.sleep(0.0005)
    if proc.poll() is None:
        proc.send_signal(signal.SIGINT)
    try:
        _, err = proc.communicate(timeout=120)
    except subprocess.TimeoutExpired:
        proc.kill()
        _, err = proc.communicate()
    alloc_end, w_end = poll()

    res = {"lvol": a.lvol, "clusters": a.clusters, "qd": a.qd, "status": status, "polls": polls,
           "poll_period_ms": round((time.monotonic() - t_start) / max(polls, 1) * 1000, 2),
           "fio_cmd": " ".join(fio), "fio_rc": proc.returncode,
           "fio_stderr": err.decode(errors="replace")[-2000:]}
    if t_first is not None:
        res["w_first"] = w_first - w0
        for frac, key in ((0.5, "t50"), (0.9, "t90"), (1.0, "t100")):
            if frac in marks:
                dt = marks[frac][0] - t_first
                res[key + "_s"] = round(dt, 4)
                res[key + "_writes"] = marks[frac][1] - w0
                if frac < 1.0 and dt > 0:
                    res[key + "_mibps"] = round((marks[frac][1] - w_first) * 4096 / (1 << 20) / dt, 2)
        if 1.0 in marks:
            dt = marks[1.0][0] - t_first
            nw = marks[1.0][1] - w_first
            res["until_full_iops"] = round(nw / dt, 1) if dt > 0 else None
            res["until_full_mibps"] = round(nw * 4096 / (1 << 20) / dt, 2) if dt > 0 else None
            res["until_full_writes"] = marks[1.0][1] - w0
    res["writes_total_cn"] = w_end - w0
    res["alloc_end"] = alloc_end
    try:
        txt = open(fio_out).read()
        j = json.loads(txt[txt.index("{"):])
        job = j["jobs"][0]
        wr = job["write"]
        pct = wr["lat_ns"].get("percentile", {})
        res["fio"] = {
            "runtime_ms": wr["runtime"], "total_ios": wr["total_ios"], "io_bytes": wr["io_bytes"],
            "iops": round(wr["iops"], 1), "mibps": round(wr["bw_bytes"] / (1 << 20), 2),
            "lat_mean_us": round(wr["lat_ns"]["mean"] / 1000, 1),
            "lat_p50_us": round(pct.get("50.000000", 0) / 1000, 1),
            "lat_p90_us": round(pct.get("90.000000", 0) / 1000, 1),
            "lat_p99_us": round(pct.get("99.000000", 0) / 1000, 1),
            "lat_p999_us": round(pct.get("99.900000", 0) / 1000, 1),
            "lat_max_us": round(wr["lat_ns"]["max"] / 1000, 1),
        }
    except Exception as e:  # noqa: BLE001
        res["fio_parse_error"] = repr(e)
    res["timeline"] = timeline
    with open(a.out, "w") as f:
        json.dump(res, f, indent=1)
    f = res.get("fio", {})
    print("M2-FILL lvol=%s qd=%d clusters=%d status=%s w_first=%s t50=%ss w50=%s mibps50=%s t90=%ss w90=%s t100=%ss "
          "until_full_writes=%s "
          "until_full_iops=%s until_full_mibps=%s fio_runtime_ms=%s fio_ios=%s fio_mibps=%s fio_p50=%sus "
          "fio_p99=%sus poll_ms=%s"
          % (a.lvol, a.qd, a.clusters, status, res.get("w_first"), res.get("t50_s"), res.get("t50_writes"),
             res.get("t50_mibps"), res.get("t90_s"), res.get("t90_writes"), res.get("t100_s"),
             res.get("until_full_writes"), res.get("until_full_iops"), res.get("until_full_mibps"),
             f.get("runtime_ms"), f.get("total_ios"), f.get("mibps"), f.get("lat_p50_us"),
             f.get("lat_p99_us"), res["poll_period_ms"]))
    sys.exit(0 if status == "full" else 1)


if __name__ == "__main__":
    main()
