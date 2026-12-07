#!/usr/bin/env python3
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
#  SPDX-License-Identifier: BSD-3-Clause
#
# M3 supplement (no SPDK): the cost of the system call the aio bdev makes for a Write Zeroes when the
# bdev was created with --fallocate: fallocate(fd, FALLOC_FL_ZERO_RANGE, offset, length) on a file
# opened O_RDWR|O_DIRECT (module/bdev/aio/bdev_aio.c: bdev_aio_write_zeros -> bdev_aio_fallocate, called
# synchronously on the reactor). Three extent states of the target range:
#   hole       never written range of a sparse file (truncate)
#   unwritten  the same range again (ZERO_RANGE left it as unwritten extents)
#   written    a range first filled with data by O_DIRECT pwrite (written extents)
# Each call targets a distinct range (no reuse within a state). Prints one JSON object.
# Every latency includes the Python/ctypes call overhead. To size it, the script also times
# BASE_N calls of a pure user-space libc function through ctypes (labs: call overhead only) and of
# getppid (call overhead + the cheapest real system call), and reports them as "baseline".
# Label: VM-only, emulated devices, prototype.
#
# Usage: m3_falloc_micro.py <file> <out.json>   (run as root in the VM; the file is created and removed)

import ctypes
import json
import mmap
import os
import statistics
import sys
import time

FALLOC_FL_ZERO_RANGE = 0x10
MIB = 1 << 20
SIZES = [(1 * MIB, 256), (4 * MIB, 128), (16 * MIB, 64)]
BASE_N = 4096
LABEL = "VM-only, emulated devices, prototype"
VERSION = 2  # 1 = runs before 2026-12-06 08:37 (no baseline), 2 = with the ctypes baseline

libc = ctypes.CDLL(None, use_errno=True)
libc.fallocate.argtypes = [ctypes.c_int, ctypes.c_int, ctypes.c_int64, ctypes.c_int64]
libc.fallocate.restype = ctypes.c_int
libc.labs.argtypes = [ctypes.c_long]
libc.labs.restype = ctypes.c_long
libc.getppid.argtypes = []
libc.getppid.restype = ctypes.c_int


def time_call(fn, *args):
    t0 = time.perf_counter_ns()
    fn(*args)
    t1 = time.perf_counter_ns()
    return (t1 - t0) / 1000.0


def zero_range(fd, off, length):
    t0 = time.perf_counter_ns()
    rc = libc.fallocate(fd, FALLOC_FL_ZERO_RANGE, off, length)
    t1 = time.perf_counter_ns()
    if rc != 0:
        err = ctypes.get_errno()
        raise OSError(err, os.strerror(err))
    return (t1 - t0) / 1000.0


def prefill(fd, off, length, buf):
    pos = off
    while pos < off + length:
        pos += os.pwritev(fd, [buf], pos)


def summarize(lat_us, size):
    s = sorted(lat_us)
    n = len(s)

    def pct(p):
        return s[min(n - 1, max(0, int(round(p / 100.0 * n + 0.5)) - 1))]

    mean = statistics.fmean(s)
    return {
        "n": n,
        "p50_us": round(pct(50), 2),
        "p99_us": round(pct(99), 2),
        "mean_us": round(mean, 2),
        "min_us": round(s[0], 2),
        "max_us": round(s[-1], 2),
        "mib_per_s_at_qd1": round((size / MIB) / (mean / 1e6), 1),
    }


def main():
    path, out = sys.argv[1], sys.argv[2]
    total = sum(sz * n for sz, n in SIZES) * 2 + 64 * MIB
    if os.path.exists(path):
        os.unlink(path)
    with open(path, "wb") as f:
        f.truncate(total)
    fd = os.open(path, os.O_RDWR | os.O_DIRECT)
    buf = mmap.mmap(-1, MIB)
    buf.write(b"\xa5" * MIB)
    res = {"label": LABEL, "version": VERSION, "file": path, "file_size": total,
           "syscall": "fallocate(FALLOC_FL_ZERO_RANGE)", "open_flags": "O_RDWR|O_DIRECT", "results": []}
    base = {}
    for name, fn, args in (("ctypes_labs", libc.labs, (1,)), ("ctypes_getppid", libc.getppid, ())):
        for _ in range(256):  # warm up
            fn(*args)
        lat = [time_call(fn, *args) for _ in range(BASE_N)]
        base[name] = summarize(lat, MIB)
        del base[name]["mib_per_s_at_qd1"]
    res["baseline"] = base
    cur = 0
    try:
        for size, n in SIZES:
            region_a = cur
            cur += size * n
            region_b = cur
            cur += size * n
            hole = [zero_range(fd, region_a + i * size, size) for i in range(n)]
            unwr = [zero_range(fd, region_a + i * size, size) for i in range(n)]
            t0 = time.perf_counter()
            prefill(fd, region_b, size * n, buf)
            fill_s = time.perf_counter() - t0
            written = [zero_range(fd, region_b + i * size, size) for i in range(n)]
            # check that the zeroed written ranges read back as zeros (first and last 4 KiB of each)
            rbuf = mmap.mmap(-1, 4096)
            nonzero = 0
            for i in range(n):
                for off in (region_b + i * size, region_b + (i + 1) * size - 4096):
                    os.preadv(fd, [rbuf], off)
                    if rbuf[:] != bytes(4096):
                        nonzero += 1
            verified = nonzero == 0
            for state, lat in (("hole", hole), ("unwritten", unwr), ("written", written)):
                r = summarize(lat, size)
                r.update({"size": size, "state": state})
                res["results"].append(r)
            res["results"][-1]["written_ranges_read_back_zero"] = verified
            res["results"][-1]["prefill_seconds"] = round(fill_s, 3)
            res["results"][-1]["prefill_mib_per_s"] = round(size * n / MIB / fill_s, 1)
    finally:
        os.close(fd)
        os.unlink(path)
    with open(out, "w") as f:
        json.dump(res, f, indent=1)
    for name, r in res["baseline"].items():
        print("M3-MICRO-BASE call=%s n=%d p50=%.2fus p99=%.2fus mean=%.2fus label=%s"
              % (name, r["n"], r["p50_us"], r["p99_us"], r["mean_us"], LABEL.replace(" ", "_")))
    for r in res["results"]:
        print("M3-MICRO size=%dMiB state=%s n=%d p50=%.1fus p99=%.1fus mean=%.1fus max=%.1fus MiB/s=%.1f%s"
              % (r["size"] // MIB, r["state"], r["n"], r["p50_us"], r["p99_us"], r["mean_us"],
                 r["max_us"], r["mib_per_s_at_qd1"],
                 (" read_back_zero=%s prefill_MiB/s=%s" % (r["written_ranges_read_back_zero"], r["prefill_mib_per_s"]))
                 if "prefill_seconds" in r else ""))


if __name__ == "__main__":
    main()
