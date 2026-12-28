# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The table: perf_table.md and perf_table.tsv, one row per (case, host, metric, QD,
variant), and perf.json with every sample. Pure (write() writes the files it is given).

Columns:

  stack          raw, stock, dnv, kernel (stacks 1 to 4)
  config         the case (matrix.py): dnv_base, dnv_zoa_off, ...
  host           fio (the kernel NVMe/TCP host), spdk (spdk_nvme_perf over NVMe/TCP), spdk-pcie and
                 fio-dev (the device floors), "-" (a time: bring-up, a copy, a load)
  metric         the workload or event (workloads.py, matrix.extended_rows)
  QD             IOs in flight in total
  IOPS, MiB/s    the median over the repetitions
  p50/p99/p99.9  completion latency percentiles in microseconds (fio's clat; spdk_nvme_perf's
                 -L summary, the largest per-core value)
  seconds        a time metric: bring-up, teardown, a copy, a resync, a load, a pause, the
                 seconds to 90 % of the overwrite rate after a snapshot
  CN busy        the primary CN's reactors' busy cores during the point (cpu.py)
  IOPS/CN core   the window's IO rate / CN busy (cpu.window_rate: IOs per busy CN core-second)
  CPU us/IO      the whole box's busy CPU microseconds per IO (cpu.py)
  n              repetitions folded into the row
  note           the variant (CN cores, fill, ratio, rate, blk4k), the spread (min-max of IOPS or
                 seconds when n > 1), "DN-bound" when a DN reactor was above 90 % busy,
                 "host-bound" when fio's CPUs were above 90 % busy, a failover row's lease
                 phase (lease_note: "lease wait skipped" when the new primary opened on the
                 evidence of its mirrors' clean starts, "lease waited" when it waited one lease
                 and the margin; the CN agent's serve step), or why the row has no numbers
                 ("n/a: lane ...", "n/a: needs M<k>", what the stack cannot do)

On a layout whose numbers are discarded the first line of every output is its banner
(dnvperf.discard_banner: NUMBERS DISCARDED: lane run, not a measurement on the lane; another
layout's name in place of "lane"). The header's layout line names the numbers and the checks the
run made (layout.checks_of); after the CPU line come the CPU frequency governor's records of the
run's start, before and after it was set (cpufreq.lines). The header also names the CPUs fio ran on, per
connection of the kernel host (samples.json "head"/"heads": "fio", runner.pick_fio_cpus): the
picked ones in the order fio's jobs take them (one per hardware queue of the head), the
layout's fio CPUs, the queue groups, and the cases; a line says so when fio's CPUs shared a
queue (or may have: groups not read), when one was a CPU fio may not take, and when the
connection was refused (no point on it).
"""

import json
import os
import statistics

from . import cpufreq, queues

COLUMNS = ('stack', 'config', 'host', 'metric', 'QD', 'IOPS', 'MiB/s', 'p50 us', 'p99 us',
           'p99.9 us', 'seconds', 'CN busy', 'IOPS/CN core', 'CPU us/IO', 'n', 'note')
_FIELDS = (('IOPS', 'iops'), ('MiB/s', 'mib_s'), ('p50 us', 'p50_us'), ('p99 us', 'p99_us'),
           ('p99.9 us', 'p999_us'), ('seconds', 'seconds'))
_CPU = (('CN busy', 'cn_busy'), ('IOPS/CN core', 'iops_per_cn_core'),
        ('CPU us/IO', 'box_us_per_io'))


def key_of(p):
    """The row key of a point or an n/a entry: (metric, host, qd, variant)."""
    return (p.get('metric'), p.get('host') or '-', p.get('qd'), p.get('variant') or '')


def _fmt(v):
    if v is None:
        return '-'
    if isinstance(v, float):
        if v >= 1000:
            return '%.0f' % v
        if v >= 10:
            return '%.1f' % v
        return '%.3g' % v
    return str(v)


def _median(vals):
    vals = [v for v in vals if isinstance(v, (int, float)) and not isinstance(v, bool)]
    return statistics.median(vals) if vals else None


def lease_phase(p):
    """Step 13's phase in a failover point (its "failover" summary, extended.failover_summary):
    'skipped' (the new primary's timeline has lease_skipped: it opened without the lease wait),
    'waited' (lease_waited) or None. Its "lease", else the phases of its timing's steps."""
    fo = p.get('failover')
    if not isinstance(fo, dict):
        return None
    if fo.get('lease') in ('skipped', 'waited'):
        return fo['lease']
    steps = (fo.get('timing') or {}).get('steps') or {}
    if 'lease_skipped' in steps:
        return 'skipped'
    if 'lease_waited' in steps:
        return 'waited'
    return None


def lease_note(points):
    """A failover row's note of step 13 over its repetitions: "lease wait skipped" or "lease
    waited" when each did the same, else how many did which ("lease wait: skipped 2, waited 1
    of 3"); None for a row with no failover point."""
    phases = [lease_phase(p) for p in points if isinstance(p.get('failover'), dict)]
    if not phases:
        return None
    n = len(phases)
    if phases.count('skipped') == n:
        return 'lease wait skipped'
    if phases.count('waited') == n:
        return 'lease waited'
    parts = ['%s %d' % (k, phases.count(v)) for k, v in (('skipped', 'skipped'),
                                                         ('waited', 'waited'),
                                                         ('neither', None))
             if phases.count(v)]
    return 'lease wait: %s of %d' % (', '.join(parts), n)


def fold(points):
    """One row's numbers from the points of every repetition: medians, n, spread notes."""
    out = {}
    for col, f in _FIELDS:
        out[col] = _median([p.get(f) for p in points])
    for col, f in _CPU:
        out[col] = _median([(p.get('cpu') or {}).get(f) for p in points])
    notes = []
    for f, what in (('iops', 'IOPS'), ('seconds', 's')):
        vals = [p.get(f) for p in points if isinstance(p.get(f), (int, float))]
        if len(vals) > 1:
            notes.append('%s %s-%s' % (what, _fmt(min(vals)), _fmt(max(vals))))
    if any((p.get('cpu') or {}).get('dn_bound') for p in points):
        notes.append('DN-bound')
    if any((p.get('cpu') or {}).get('host_bound') for p in points):
        notes.append('host-bound')
    lease = lease_note(points)
    if lease:
        notes.append(lease)
    for p in points:
        if p.get('note') and p['note'] not in notes:
            notes.append(p['note'])
    out['n'] = len(points)
    out['notes'] = notes
    return out


def build_rows(docs, expected):
    """The table's rows. docs: every case's samples.json (repetitions of a case may be several
    docs); expected: [(case name, stack, [matrix.Row])] in matrix order. A row with points gets
    their fold; a row with an n/a entry its reason; a row with neither "n/a: not run (the case
    stopped before it)". Points of a key no expected row names are appended after their case's
    rows."""
    by_case = {}
    for d in docs:
        by_case.setdefault(d['case'], []).append(d)
    rows = []
    for case, stack, exp in expected:
        ds = by_case.get(case, [])
        pts, nas = {}, {}
        for d in ds:
            for p in d.get('points') or []:
                pts.setdefault(key_of(p), []).append(p)
            for p in d.get('na') or []:
                nas.setdefault(key_of(p), p.get('reason'))
        keys = [(r.metric, r.host, r.qd, r.variant) for r in exp]
        keys += [k for k in pts if k not in keys]
        for k in keys:
            row = {'stack': stack, 'config': case, 'host': k[1], 'metric': k[0],
                   'QD': k[2] if k[2] is not None else '-', 'variant': k[3]}
            if k in pts:
                f = fold(pts[k])
                row.update({c: f[c] for c in COLUMNS if c in f})
                row['n'] = f['n']
                notes = ([k[3]] if k[3] else []) + f['notes']
            else:
                for c in COLUMNS[5:15]:
                    row[c] = None
                row['n'] = 0
                why = nas.get(k) or ('n/a: not run (the case stopped before it)' if ds
                                     else 'n/a: not run (no result of the case)')
                notes = ([k[3]] if k[3] else []) + [why]
            row['note'] = '; '.join(notes)
            rows.append(row)
    return rows


def fio_lines(docs):
    """The header's lines of fio's CPUs: one per distinct choice of the heads of docs
    (samples.json "head" and "heads": "fio"), with the cases that had it."""
    seen = {}
    for d in docs or []:
        heads = ([d['head']] if d.get('head') else []) + list((d.get('heads') or {}).values())
        for h in heads:
            ch = (h or {}).get('fio')
            if not ch:
                continue
            groups = queues.groups_text(ch.get('groups') or {})
            key = (tuple(ch.get('cpus') or ()), tuple(ch.get('layout_cpus') or ()), groups,
                   queues.status(ch), ch.get('unit'))
            cases = seen.setdefault(key, [])
            if d.get('case') not in cases:
                cases.append(d.get('case'))
    out = []
    for (cpus, lcpus, groups, status, unit), cases in seen.items():
        out.append('fio CPUs %s (the layout\'s %s; by %s) %s (%s): %s' % (
            ','.join(str(c) for c in cpus), ','.join(str(c) for c in lcpus), unit, status,
            groups or 'queues not read', ', '.join(str(c) for c in cases)))
    return out


def header(meta, banner=None, docs=None):
    """The table's header lines: the layout (its numbers and checks), CPU, kernel,
    the CPU frequency governor before and after the run's start (cpufreq.lines of meta's
    record), drives, source, variant, date, fio's CPUs (fio_lines of docs); on a layout whose
    numbers are discarded the banner first."""
    out = []
    if banner:
        out.append(banner)
    out.append('layout %s (numbers: %s%s), matrix %s' % (
        meta.get('layout_name'), meta.get('numbers'),
        ('; checks: %s' % meta['checks']) if meta.get('checks') else '', meta.get('matrix')))
    out.append('CPU %s; %s CPUs; kernel %s' % (meta.get('cpu_model'), meta.get('cpus'),
                                              meta.get('kernel')))
    out += cpufreq.lines(meta.get('cpufreq'))
    drives = meta.get('drives') or []
    out.append('drives: %s' % ('; '.join('%s (firmware %s)' % (d.get('model'), d.get('firmware'))
                                         for d in drives) or 'none (image files)'))
    out.append('source %s; date %s' % (meta.get('source'), meta.get('date')))
    out += fio_lines(docs)
    return out


def table_md(rows, head):
    lines = ['%s  ' % h for h in head]
    lines.append('')
    lines.append('| ' + ' | '.join(COLUMNS) + ' |')
    lines.append('|' + '---|' * len(COLUMNS))
    for r in rows:
        lines.append('| ' + ' | '.join(_fmt(r.get(c)) if c not in ('note', 'variant')
                                       else (r.get(c) or '').replace('|', '/')
                                       for c in COLUMNS) + ' |')
    return '\n'.join(lines) + '\n'


def table_tsv(rows, head):
    lines = ['# %s' % h for h in head]
    lines.append('\t'.join(COLUMNS))
    for r in rows:
        lines.append('\t'.join('' if r.get(c) is None else str(r.get(c)).replace('\t', ' ')
                               for c in COLUMNS))
    return '\n'.join(lines) + '\n'


def write(run_dir, docs, expected, meta, banner=None):
    """Write perf_table.md, perf_table.tsv and perf.json into run_dir; return (rows, paths)."""
    rows = build_rows(docs, expected)
    head = header(meta, banner, docs)
    paths = {}
    for name, text in (('perf_table.md', table_md(rows, head)),
                       ('perf_table.tsv', table_tsv(rows, head))):
        p = os.path.join(run_dir, name)
        with open(p, 'w') as f:
            f.write(text)
        paths[name] = p
    doc = {'banner': banner, 'numbers': meta.get('numbers'), 'meta': meta, 'rows': rows,
           'cases': docs}
    p = os.path.join(run_dir, 'perf.json')
    with open(p, 'w') as f:
        json.dump(doc, f, indent=1, sort_keys=True, default=str)
    paths['perf.json'] = p
    return rows, paths


def read_docs(run_dir):
    """Every samples.json below run_dir (one per case folder, with --repeat one per
    repetition), in folder order."""
    out = []
    for name in sorted(os.listdir(run_dir)) if os.path.isdir(run_dir) else []:
        p = os.path.join(run_dir, name, 'samples.json')
        if os.path.isfile(p):
            with open(p) as f:
                out.append(json.load(f))
    return out
