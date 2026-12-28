# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The CPU frequency governor of a run (perf/README.md; decision row 48): every run records
each CPU's frequency driver and governor (and its energy-performance preference, EPP, where the
driver shows one); a layout whose cpufreq.governor is "performance" has every CPU
set to it at the run's start, read back and recorded again. Both records go into the table's
header and perf.json's meta (runner.meta, report.header).

  /sys/devices/system/cpu/online                         the CPUs read (else every cpu<N>)
  /sys/devices/system/cpu/cpu<N>/cpufreq/scaling_driver  e.g. intel_pstate, acpi-cpufreq
  .../scaling_governor                                   the governor in use (written to set it)
  .../scaling_available_governors                        what the driver offers
  .../energy_performance_preference                      EPP (intel_pstate's active mode)

A CPU without a cpufreq folder has no frequency control the kernel shows (a virtual instance,
WSL2): a machine where no CPU has one is recorded as such, and the run goes on, whatever the
layout asks. On a layout that asks, a CPU with frequency control that does not end on the
governor (the write refused, the driver not offering it) is a problem (problem()): the runner
refuses the run's first case and every later one before anything starts (runner.Run.resolve).
Nothing else is changed (no EPP written: intel_pstate sets its own with the performance
governor, which the "after" record shows; no idle states, no interrupts), and nothing is set
back at the end. Pure apart from the sysfs reads and the writes apply() makes through its
writer."""

import os

from .queues import cpu_list_text, parse_cpu_list

WANT = 'performance'
GOVERNORS = (None, WANT)            # the layout's cpufreq.governor


def cpu_dir(sysfs='/sys'):
    return os.path.join(sysfs, 'devices', 'system', 'cpu')


def online_cpus(sysfs='/sys'):
    """The online CPUs (devices/system/cpu/online; else every cpu<N> folder), in order."""
    base = cpu_dir(sysfs)
    try:
        with open(os.path.join(base, 'online')) as f:
            return sorted(set(parse_cpu_list(f.read())))
    except (OSError, ValueError):
        pass
    out = []
    for name in os.listdir(base) if os.path.isdir(base) else []:
        if name.startswith('cpu') and name[3:].isdigit():
            out.append(int(name[3:]))
    return sorted(out)


def _rd(path):
    try:
        with open(path) as f:
            return f.read().strip()
    except OSError:
        return None


def read_state(sysfs='/sys'):
    """{CPU: None (no cpufreq folder: no frequency control shown) or {driver, governor,
    available: [governors], epp (None when the driver shows none)}} of every online CPU. Reads
    only."""
    out = {}
    for c in online_cpus(sysfs):
        d = os.path.join(cpu_dir(sysfs), 'cpu%d' % c, 'cpufreq')
        if not os.path.isdir(d):
            out[c] = None
            continue
        out[c] = {'driver': _rd(os.path.join(d, 'scaling_driver')),
                  'governor': _rd(os.path.join(d, 'scaling_governor')),
                  'available': (_rd(os.path.join(d, 'scaling_available_governors')) or
                                '').split(),
                  'epp': _rd(os.path.join(d, 'energy_performance_preference'))}
    return out


def _write(path, text):
    with open(path, 'w') as f:
        f.write(text)


def apply(want, sysfs='/sys', write=None, dry=False):
    """The run's governor record: {want (the layout's cpufreq.governor), control (some CPU shows
    frequency control), before (read_state), after (read_state after the writes; None when
    nothing was to be set), errors ({CPU: why its write failed}), dry, problem (problem())}.
    With want and control, each CPU with cpufreq whose governor is not want gets want written
    to its scaling_governor (write(path, text), default a plain file write; an OSError is kept
    in errors and the next CPU goes on). dry (run_perf.py --resolve-only): read only, nothing
    set, no problem."""
    before = read_state(sysfs)
    rec = {'want': want, 'control': any(v is not None for v in before.values()),
           'before': before, 'after': None, 'errors': {}, 'dry': bool(dry), 'problem': None}
    if not want or not rec['control'] or dry:
        return rec
    write = write or _write
    for c, st in sorted(before.items()):
        if st is None or st.get('governor') == want:
            continue
        path = os.path.join(cpu_dir(sysfs), 'cpu%d' % c, 'cpufreq', 'scaling_governor')
        try:
            write(path, want)
        except OSError as e:
            rec['errors'][c] = '%s: %s' % (type(e).__name__, e.strerror or e)
    rec['after'] = read_state(sysfs)
    rec['problem'] = problem(rec)
    return rec


def _items(state):
    """(CPU, state) pairs of a record's state in CPU order: perf.json turns the CPU keys into
    strings."""
    return sorted(((int(k), v) for k, v in (state or {}).items()), key=lambda kv: kv[0])


def problem(rec):
    """Why the layout's governor did not hold (a CPU with frequency control that is not on it
    after the run's writes: its error, or its governor and what the driver offers), or None
    (not asked, no frequency control at all, every CPU on it, a dry record). Pure."""
    if not rec or not rec.get('want') or not rec.get('control') or rec.get('dry'):
        return None
    want = rec['want']
    errors = {int(k): v for k, v in (rec.get('errors') or {}).items()}
    bad = []
    for c, st in _items(rec.get('after') if rec.get('after') is not None else rec.get('before')):
        if st is None or st.get('governor') == want:
            continue
        why = errors.get(c) or ('governor %s' % st.get('governor'))
        if want not in (st.get('available') or []):
            why += '; the driver %s offers %s' % (st.get('driver'),
                                                 ' '.join(st.get('available') or []) or 'none')
        bad.append((c, why))
    if not bad:
        return None
    groups = {}
    for c, why in bad:
        groups.setdefault(why, []).append(c)
    return ('CPU(s) %s did not take the "%s" frequency governor (%s): the layout asks for it '
            '(cpufreq.governor), on every CPU before any number' % (
                cpu_list_text([c for c, _ in bad]), want,
                '; '.join('CPUs %s: %s' % (cpu_list_text(cs), w) for w, cs in groups.items())))


def _summary(state, with_driver=True):
    """"driver intel_pstate: governor powersave (EPP balance_performance) on CPUs 0-127" of a
    state, its CPUs grouped by (driver, governor, EPP); CPUs without control said so."""
    groups = {}
    none = []
    for c, st in _items(state):
        if st is None:
            none.append(c)
            continue
        key = (st.get('driver'), st.get('governor'), st.get('epp'))
        groups.setdefault(key, []).append(c)
    parts = []
    for (drv, gov, epp), cs in sorted(groups.items(), key=lambda kv: kv[1][0]):
        parts.append('%sgovernor %s%s on CPUs %s' % (
            ('driver %s, ' % drv) if with_driver else '', gov,
            (' (EPP %s)' % epp) if epp else '', cpu_list_text(cs)))
    if none:
        parts.append('no frequency control on CPUs %s' % cpu_list_text(none))
    return '; '.join(parts) or 'no CPU read'


def lines(rec):
    """The table header's lines of a governor record (pure; a record read back from perf.json
    too, its CPU keys strings)."""
    if not rec:
        return []
    if not rec.get('control'):
        return ['CPU frequency: no frequency control (no cpufreq on any CPU: a virtual machine '
                'or WSL2); nothing set%s' % ((' (the layout asks for %s)' % rec['want'])
                                             if rec.get('want') else '')]
    want = rec.get('want')
    if not want or rec.get('after') is None:
        why = ('the layout does not ask' if not want else
               '--resolve-only sets nothing; the layout asks for %s at the run\'s start' % want
               if rec.get('dry') else 'every CPU on %s already' % want)
        return ['CPU frequency: %s; not changed (%s)' % (_summary(rec.get('before')), why)]
    out = ['CPU frequency before: %s' % _summary(rec.get('before')),
           'CPU frequency after: %s (the layout asks for %s)' % (
               _summary(rec.get('after'), with_driver=False), want)]
    why = problem(rec)
    if why:
        out.append('CPU frequency: REFUSED: %s' % why)
    return out
