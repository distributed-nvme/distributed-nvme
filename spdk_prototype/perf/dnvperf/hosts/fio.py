# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""fio on the kernel NVMe/TCP host's head device: its JSON and log parsers (pure) and its runs
(on a marked test machine only).

The JSON (--output-format=json --group_reporting) has one entry in "jobs" with a "read", a
"write" and a "trim" part; each has io_bytes, bw_bytes, iops, total_ios, short_ios, drop_ios and
clat_ns {min, max, mean, percentile {"50.000000": ns, ...}}; the job has error, total_err (with
continue_on_error), elapsed, job_runtime, usr_cpu, sys_cpu. fio may print warnings before the
JSON when it writes to stdout; the kit writes the JSON to a file (--output), and parse() takes
the first "{" on.

Logs (--write_lat_log / --write_iops_log, one file per job <prefix>_lat.<n>.log): lines "time
(ms), value, direction, block size, offset[, priority]"; a latency in ns (fio 3), IOPS per
log_avg_msec window.
"""

import glob
import json
import os
import subprocess
import time

from .. import PYTHON_DIR  # noqa: F401  (sets sys.path)

FIO = 'fio'


class FioError(Exception):
    pass


def _pct(clat, p):
    """The percentile p (50.0, 99.0, 99.9) of a clat_ns object in microseconds, or None."""
    pct = (clat or {}).get('percentile') or {}
    for k, v in pct.items():
        try:
            if abs(float(k) - p) < 1e-6:
                return round(float(v) / 1000.0, 3)
        except ValueError:
            continue
    return None


def _part(d):
    clat = d.get('clat_ns') or {}
    return {'iops': float(d.get('iops') or 0.0), 'bw_bytes': float(d.get('bw_bytes') or 0.0),
            'io_bytes': int(d.get('io_bytes') or 0), 'total_ios': int(d.get('total_ios') or 0),
            'short_ios': int(d.get('short_ios') or 0), 'drop_ios': int(d.get('drop_ios') or 0),
            'runtime_ms': int(d.get('runtime') or 0),
            'mean_us': round(float(clat.get('mean') or 0.0) / 1000.0, 3),
            'max_us': round(float(clat.get('max') or 0.0) / 1000.0, 3),
            'p50_us': _pct(clat, 50.0), 'p99_us': _pct(clat, 99.0), 'p999_us': _pct(clat, 99.9)}


def parse(text):
    """The result of one fio JSON report: {version, jobs, error, total_err, read, write, trim,
    direction, iops, mib_s, p50_us, p99_us, p999_us, ios, usr_cpu, sys_cpu}; direction is the
    part that did the IO (write wins a tie), and the top-level figures are that part's.
    FioError if there is no JSON report."""
    i = (text or '').find('{')
    if i < 0:
        raise FioError('no JSON report in fio output (%d bytes)' % len(text or ''))
    try:
        doc = json.loads(text[i:])
    except ValueError as e:
        raise FioError('fio JSON report does not parse: %s' % e)
    jobs = doc.get('jobs') or []
    if not jobs:
        raise FioError('fio JSON report has no job')
    j = jobs[0]
    parts = {k: _part(j.get(k) or {}) for k in ('read', 'write', 'trim')}
    errors = int(j.get('error') or 0)
    total_err = int(j.get('total_err') or 0)
    for extra in jobs[1:]:          # without group_reporting: add the other jobs' IO and errors
        errors = errors or int(extra.get('error') or 0)
        total_err += int(extra.get('total_err') or 0)
        for k in ('read', 'write', 'trim'):
            e = _part(extra.get(k) or {})
            for f in ('iops', 'bw_bytes', 'io_bytes', 'total_ios'):
                parts[k][f] += e[f]
    d = 'write' if parts['write']['total_ios'] >= parts['read']['total_ios'] else 'read'
    if parts['write']['total_ios'] == 0 and parts['read']['total_ios'] == 0:
        d = 'trim' if parts['trim']['total_ios'] else 'write'
    top = parts[d]
    return {'version': doc.get('fio version'), 'jobs': len(jobs), 'error': errors,
            'total_err': total_err, 'read': parts['read'], 'write': parts['write'],
            'trim': parts['trim'], 'direction': d, 'iops': round(top['iops'], 2),
            'mib_s': round(top['bw_bytes'] / (1024.0 * 1024.0), 2), 'p50_us': top['p50_us'],
            'p99_us': top['p99_us'], 'p999_us': top['p999_us'], 'ios': top['total_ios'],
            'usr_cpu': j.get('usr_cpu'), 'sys_cpu': j.get('sys_cpu'),
            'elapsed_s': j.get('elapsed'), 'disk_util': doc.get('disk_util')}


def result_problems(res, expect_io=True, expect_ios=None, expect_bytes=None):
    """What makes a run fail its sanity checks: an error, IO errors, no IO; for a
    sized run, fewer (or more) IOs than its region asks: expect_ios (a first write: one per
    cluster), expect_bytes (a fill: the region's length), both of the run's direction."""
    out = []
    if res.get('error'):
        out.append('fio error %s' % res['error'])
    if res.get('total_err'):
        out.append('%d IO errors' % res['total_err'])
    if expect_io and not res.get('iops'):
        out.append('no IO (IOPS 0)')
    for d in ('read', 'write'):
        if (res.get(d) or {}).get('short_ios') or (res.get(d) or {}).get('drop_ios'):
            out.append('%s: short or dropped IOs' % d)
    part = res.get(res.get('direction') or 'write') or {}
    if expect_ios is not None and part.get('total_ios') != expect_ios:
        out.append('%s IOs done, the region asks %d' % (part.get('total_ios'), expect_ios))
    if expect_bytes is not None and part.get('io_bytes') != expect_bytes:
        out.append('%s bytes done, the region is %d' % (part.get('io_bytes'), expect_bytes))
    return out


def verify_problems(res, length, verify_only=False):
    """The verify pass's problems: result_problems, and every byte of the length
    written (the write pass) and read back for the check (both passes: fio counts the verify's
    reads as reads)."""
    out = result_problems(res, expect_io=False)
    if not verify_only and (res.get('write') or {}).get('io_bytes', 0) < length:
        out.append('%s bytes written of %d' % ((res.get('write') or {}).get('io_bytes'), length))
    if (res.get('read') or {}).get('io_bytes', 0) < length:
        out.append('%s bytes read back of %d' % ((res.get('read') or {}).get('io_bytes'), length))
    return out


def parse_log(text):
    """A fio log as [(time_ms, value, direction)] (direction 0 read, 1 write, 2 trim)."""
    out = []
    for line in (text or '').splitlines():
        f = [x.strip() for x in line.split(',')]
        if len(f) < 3:
            continue
        try:
            out.append((int(f[0]), int(f[1]), int(f[2])))
        except ValueError:
            continue
    return out


def longest_latency_ms(entries):
    """The longest single IO of a latency log (ns values) in ms, and the time it ended (ms after
    the job's start): (ms, at_ms); (None, None) for an empty log."""
    if not entries:
        return None, None
    t, v, _ = max(entries, key=lambda e: e[1])
    return round(v / 1e6, 3), t


def iops_series(entries):
    """IOPS per log window of an IOPS log (summed over directions and jobs at equal times):
    [(time_ms, iops)] in time order."""
    acc = {}
    for t, v, _ in entries:
        acc[t] = acc.get(t, 0) + v
    return sorted(acc.items())


def recovery(series, target, first_s=5):
    """Of an IOPS series after an event: {first_s_iops (the mean of the first first_s windows),
    first_n (how many windows that mean has: fewer than first_s in a shorter run), to_90_s
    (seconds until a window reaches 90 % of target; None if none), run_s (the series' last
    window's end, in seconds from its start), mean}."""
    if not series:
        return {'first_s_iops': None, 'first_n': 0, 'to_90_s': None, 'run_s': None,
                'mean': None}
    vals = [v for _, v in series]
    t0 = series[0][0] - 1000 if series[0][0] >= 1000 else 0
    to90 = None
    if target:
        for t, v in series:
            if v >= 0.9 * target:
                to90 = round((t - t0) / 1000.0, 3)
                break
    head = vals[:first_s]
    return {'first_s_iops': round(sum(head) / float(len(head)), 1), 'first_n': len(head),
            'to_90_s': to90, 'run_s': round((series[-1][0] - t0) / 1000.0, 3),
            'mean': round(sum(vals) / float(len(vals)), 1)}


def read_logs(prefix, kind):
    """Entries of every per-job log <prefix>_<kind>.<n>.log, merged."""
    out = []
    for path in sorted(glob.glob('%s_%s.*.log' % (prefix, kind))):
        with open(path) as f:
            out += parse_log(f.read())
    return sorted(out)


# -- runs (test machine only) ---------------------------------------------------------------------

def _guard():
    import common   # noqa: E402  (mirror/test/harness)
    common.require_test_vm()


def run(args, out_json, timeout, log_path=None):
    """Run fio (argv args, JSON to out_json) and parse its report; the result carries rc and
    the argv. FioError if it did not write a report."""
    _guard()
    t0 = time.monotonic()
    try:
        p = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                           timeout=timeout)
        rc, out = p.returncode, p.stdout or ''
    except subprocess.TimeoutExpired as e:
        o = e.stdout
        rc, out = 124, o.decode('utf-8', 'replace') if isinstance(o, bytes) else (o or '')
    secs = round(time.monotonic() - t0, 3)
    if log_path:
        with open(log_path, 'a') as f:
            f.write('$ %s\n%s\n(rc %d, %.1f s)\n' % (' '.join(args), out, rc, secs))
    text = ''
    if os.path.exists(out_json):
        with open(out_json) as f:
            text = f.read()
    try:
        res = parse(text)
    except FioError as e:
        raise FioError('fio rc %d: %s; output: %s' % (rc, e, out[-800:]))
    res['rc'] = rc
    res['seconds'] = secs
    res['args'] = args
    if rc != 0 and not res['error']:
        res['error'] = 'rc %d' % rc
    return res


def start(args, log_path):
    """Start fio in the background (a run across an event); a Popen whose output goes to
    log_path."""
    _guard()
    f = open(log_path, 'a')
    f.write('$ %s\n' % ' '.join(args))
    f.flush()
    p = subprocess.Popen(args, stdout=f, stderr=subprocess.STDOUT, stdin=subprocess.DEVNULL)
    p._dnvperf_log = f
    return p


def finish(p, out_json, timeout):
    """Wait for a background fio (killed after timeout) and parse its report."""
    try:
        rc = p.wait(timeout=timeout)
    except subprocess.TimeoutExpired:
        p.kill()
        rc = p.wait(10)
    finally:
        p._dnvperf_log.close()
    text = ''
    if os.path.exists(out_json):
        with open(out_json) as f:
            text = f.read()
    try:
        res = parse(text)
    except FioError as e:
        raise FioError('fio rc %d: %s (its output: %s)' % (rc, e, p._dnvperf_log.name))
    res['rc'] = rc
    if rc != 0 and not res['error']:
        res['error'] = 'rc %d' % rc
    return res


def version():
    """fio --version (for perf.json), or None."""
    try:
        return subprocess.run([FIO, '--version'], stdout=subprocess.PIPE, text=True,
                              timeout=10).stdout.strip() or None
    except (OSError, subprocess.SubprocessError):
        return None
