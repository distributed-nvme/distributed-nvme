# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""spdk_nvme_perf, the userspace NVMe host of the SPDK stacks: its output parser (pure) and its
runs (on a marked test machine only, as root: it takes hugepages).

The program is SPDK v26.09's (the dnv stage's perf/bin/spdk_nvme_perf, scripts/stage-files.txt);
its report (app/spdk_nvme_perf/perf.c, print_performance) is, after "Initialization complete.":

  ========================================================
                                                     Latency(us)
  Device Information                     :       IOPS      MiB/s    Average        min        max
  TCP (addr:A subnqn:N) NSID 1 from core  7:   41234.56     161.07     775.43     102.11    5432.10
  ========================================================
  Total                                  :   41234.56     161.07     775.43     102.11    5432.10

and with -L, per core, "Summary latency data for <name> from core <n>:" followed by lines
"  50.00000% :   250.123us" (the cutoffs 1, 10, 25, 50, 75, 90, 95, 98, 99, 99.5, 99.9, 99.99 ...
percent). With TCP targets only it runs with no PCI access (env no_pci); with a PCIe target (the
device floor) it takes that drive.
"""

import os
import re
import subprocess
import time

from .. import PYTHON_DIR  # noqa: F401  (sets sys.path)

_ROW_RE = re.compile(r'^(?P<name>.*?)\s+from core\s+(?P<core>\d+):\s+(?P<iops>[\d.]+)\s+'
                     r'(?P<mib>[\d.]+)\s+(?P<avg>[\d.]+)\s+(?P<min>[\d.]+)\s+(?P<max>[\d.]+)\s*$')
_TOTAL_RE = re.compile(r'^Total\s*:\s+(?P<iops>[\d.]+)\s+(?P<mib>[\d.]+)\s+(?P<avg>[\d.]+)\s+'
                       r'(?P<min>[\d.]+)\s+(?P<max>[\d.]+)\s*$')
_SUMMARY_RE = re.compile(r'^Summary latency data for .* from core (?P<core>\d+):\s*$')
_PCT_RE = re.compile(r'^\s*(?P<pct>[\d.]+)%\s*:\s*(?P<us>[\d.]+)us\s*$')
_ERROR_RE = re.compile(r'(?i)\b(error|failed|failure)\b')
# The line SPDK v26.09 logs when spdk_nvme_perf frees a TCP IO qpair after its run
# (cleanup_ns_worker_ctx -> spdk_nvme_ctrlr_free_io_qpair, lib/nvme/nvme_ctrlr.c): the function
# polls the qpair it is disconnecting until it is DISCONNECTED; the poll that gets there fails
# its read of the closed socket, completes the disconnect and returns -ENXIO, and
# spdk_nvme_qpair_process_completions (lib/nvme/nvme_qpair.c) forgives -ENXIO only while the
# state is still DISCONNECTING, so it logs it. One line per IO qpair at the end of every run,
# with exit status 0. A qpair lost during the run may log the same line, but there the poll group
# hands the error on to spdk_nvme_perf (nvme_check_io: "NVMe io qpair process completion error";
# perf_disconnect_cb), whose exit status is then 1, and its IOs in flight complete with errors.
_TEARDOWN_RE = re.compile(r'spdk_nvme_qpair_process_completions: \*ERROR\*: '
                          r'\[[^\]]*,DISCONNECTED\] CQ transport error -6 '
                          r'\(No such device or address\)\s*$')


class NvmePerfError(Exception):
    pass


def parse(text):
    """{iops, mib_s, avg_us, min_us, max_us, cores: {core: {iops, ...}}, percentiles: {core:
    {pct: us}}, p50_us, p99_us, p999_us, errors: [lines], teardown: [the qpairs' teardown
    lines, _TEARDOWN_RE]}; the percentiles of the table are the largest per-core value (QD 128
    runs on several cores). NvmePerfError without a Total line."""
    out = {'cores': {}, 'percentiles': {}, 'errors': [], 'teardown': []}
    core = None
    for raw in (text or '').splitlines():
        line = raw.rstrip()
        m = _TOTAL_RE.match(line.strip())
        if m:
            out.update({'iops': float(m.group('iops')), 'mib_s': float(m.group('mib')),
                        'avg_us': float(m.group('avg')), 'min_us': float(m.group('min')),
                        'max_us': float(m.group('max'))})
            core = None
            continue
        m = _ROW_RE.match(line.strip())
        if m and not line.strip().startswith('Total'):
            out['cores'][int(m.group('core'))] = {
                'device': m.group('name').strip(), 'iops': float(m.group('iops')),
                'mib_s': float(m.group('mib')), 'avg_us': float(m.group('avg')),
                'min_us': float(m.group('min')), 'max_us': float(m.group('max'))}
            continue
        m = _SUMMARY_RE.match(line.strip())
        if m:
            core = int(m.group('core'))
            out['percentiles'][core] = {}
            continue
        m = _PCT_RE.match(line)
        if m and core is not None:
            out['percentiles'][core][float(m.group('pct'))] = float(m.group('us'))
            continue
        if _TEARDOWN_RE.search(line):
            out['teardown'].append(line.strip())
            continue
        if _ERROR_RE.search(line) and 'Latency' not in line:
            out['errors'].append(line.strip())
    if 'iops' not in out:
        if len(out['cores']) == 1:          # one namespace on one core: no Total line is printed
            only = list(out['cores'].values())[0]
            out.update({k: only[k] for k in ('iops', 'mib_s', 'avg_us', 'min_us', 'max_us')})
        else:
            raise NvmePerfError('no "Total" line in spdk_nvme_perf output')
    for key, pct in (('p50_us', 50.0), ('p99_us', 99.0), ('p999_us', 99.9)):
        vals = [p[pct] for p in out['percentiles'].values() if pct in p]
        out[key] = max(vals) if vals else None
    out['iops'] = round(out['iops'], 2)
    return out


def io_qpairs(args):
    """The IO qpairs of a spdk_nvme_perf argv: the cores of -c times -P (1 by default), per
    namespace (the kit's runs have one); None if args is not given."""
    if not args:
        return None
    a = list(args)
    mask = int(a[a.index('-c') + 1], 0) if '-c' in a else 1
    per = int(a[a.index('-P') + 1]) if '-P' in a else 1
    return bin(mask).count('1') * per


def result_problems(res, rc):
    """What makes a run fail its sanity checks: a non-zero exit, no IO, an error line; the
    qpairs' teardown lines (_TEARDOWN_RE) only after a non-zero exit, or more of them than the
    run had IO qpairs."""
    out = []
    if rc != 0:
        out.append('spdk_nvme_perf rc %d' % rc)
    if not res.get('iops'):
        out.append('no IO (IOPS 0)')
    if res.get('errors'):
        out.append('errors: %s' % '; '.join(res['errors'][:3]))
    down = res.get('teardown') or []
    n = io_qpairs(res.get('args'))
    if down and (rc != 0 or (n is not None and len(down) > n)):
        out.append('qpair teardown lines (%d, %s IO qpairs): %s' % (len(down), n,
                                                                    '; '.join(down[:3])))
    return out


def env():
    """The environment of an SPDK program of the stage (spdk_proc.SpdkProc's: the stage's
    libraries first, the sanitizer options)."""
    import spdk_proc   # noqa: E402  (mirror/test/harness)
    e = dict(os.environ)
    if spdk_proc.LIB_DIR:
        old = e.get('LD_LIBRARY_PATH', '')
        e['LD_LIBRARY_PATH'] = spdk_proc.LIB_DIR + (':' + old if old else '')
    e['ASAN_OPTIONS'] = spdk_proc.ASAN_OPTIONS
    e['UBSAN_OPTIONS'] = spdk_proc.UBSAN_OPTIONS
    return e


def sanitizer_lines(text):
    import spdk_proc   # noqa: E402
    return [ln.strip() for ln in (text or '').splitlines()
            if spdk_proc.problem_line(ln)]


def _guard(args):
    import common   # noqa: E402  (mirror/test/harness)
    refusal = common.marker_refusal()
    if refusal:
        raise NvmePerfError(refusal)
    if os.geteuid() != 0:
        raise NvmePerfError('spdk_nvme_perf must run as root (hugepages)')
    if not os.access(args[0], os.X_OK):
        raise NvmePerfError('%s is missing or not executable (a dnv stage carries it: '
                            'perf/bin/spdk_nvme_perf)' % args[0])


def start(args, out_path):
    """Start spdk_nvme_perf in the background (its output to out_path, a file of its own: the
    report is parsed from it by finish())."""
    _guard(args)
    f = open(out_path + '.out', 'w')
    p = subprocess.Popen(args, stdout=f, stderr=subprocess.STDOUT, stdin=subprocess.DEVNULL,
                         env=env(), start_new_session=True)
    p._dnvperf_out = f
    p._dnvperf_t0 = time.monotonic()
    p._dnvperf_args = args
    return p


def finish(p, out_path, timeout):
    """Wait for a spdk_nvme_perf of start() (killed after timeout); the parsed result with rc,
    seconds and any sanitizer line, its output written to out_path. NvmePerfError if it did not
    report."""
    try:
        rc = p.wait(timeout=timeout)
    except subprocess.TimeoutExpired:
        p.kill()
        p.wait(10)
        rc = 124
    finally:
        p._dnvperf_out.close()
    secs = round(time.monotonic() - p._dnvperf_t0, 3)
    with open(out_path + '.out') as f:
        out = f.read()
    os.unlink(out_path + '.out')
    args = p._dnvperf_args
    with open(out_path, 'w') as f:
        f.write('$ %s\n%s\n(rc %d, %.1f s)\n' % (' '.join(args), out, rc, secs))
    try:
        res = parse(out)
    except NvmePerfError as e:
        raise NvmePerfError('rc %d: %s; output: %s' % (rc, e, out[-800:]))
    res.update({'rc': rc, 'seconds': secs, 'args': args, 'sanitizer': sanitizer_lines(out)})
    return res


def run(args, out_path, timeout):
    """Run spdk_nvme_perf (argv args) on the test machine; its output to out_path; the parsed
    result with rc, seconds and any sanitizer line. NvmePerfError if it did not report."""
    return finish(start(args, out_path), out_path, timeout)
