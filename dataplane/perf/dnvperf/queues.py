# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""fio's CPUs, one per hardware queue of the kernel host's head (perf/README.md, working choice
36). Pure.

The kernel host connects with --nr-io-queues=len(fio.cpus): k NVMe/TCP IO queues, one TCP
connection each, which the target places on its poll groups in turn. blk-mq maps every
CPU of the box onto those k hardware queues in groups (blk_mq_map_queues, group_cpus_evenly: by
NUMA node, then runs of cores with their sibling threads), and an IO goes out on the queue of the
CPU that submits it. fio's CPUs as the layout names them can therefore share a queue (the lane:
groups 0-3 and 4-7, fio on 1 and 3, both on queue 0: one connection, one poll group of the CN).
The kit wants each fio job on a CPU and a queue of its own (QD 128 = 4 jobs x 32 on 4 host CPUs
and 4 queues), so after each connect the runner reads the head's groups (runner.head_info) and
choose() picks fio's CPUs for that connection: k CPUs, one in the group of each queue. Since the
groups are per NUMA node, the k CPUs are on every node the groups span, the drives' and the CNs'
included, whatever node the layout put fio on.

The layout's fio CPUs come first: each takes its queue unless an earlier one of them took it, or
it is one fio may not take (below). Each queue left without a fio CPU then takes, in this order
(the lowest CPU id first within a rule):

  1  a CPU of the layout's fio.cpus in the queue's group (the step above)
  2  a CPU of the group that no process of the layout uses (its processes' cores and the CN
     core sweep's) and that spdk_nvme_perf does not use
  3  a CPU of the group that only spdk_nvme_perf uses: it never runs while fio does (the runner
     waits for every spdk_nvme_perf run to exit before it goes on, and no fio load runs in the
     background then)
  4  only under the lane checks (the layout's checks "lane": layout.checks_of), and only while
     the lab's host process does not run (the kit never starts it: perf/README.md, working
     choice 22): a CPU of the group that only the host process (and spdk_nvme_perf) uses

Fio may never take a CPU of a CN or a DN (the CN core sweep's included), the layout's own fio
CPUs included, nor CPU 0 unless the layout's own fio.cpus hold it. Under the full checks (the
layout's checks "full", the default where its numbers are reported) the unit is the physical core
(the machine's topology, lscpu; the kit's addition to working choice 36's rule, which counts
CPUs): a CPU counts as used when any hardware thread of its core is, CPU 0's core is left alone,
and two of fio's CPUs never share a core, as layout.resolve gives each process whole physical
cores. Under the lane checks each CPU counts alone (by physical core the lane would have no CPU
for queue 1: 7 is the sibling of the DNs' 6).

fio's jobs take the chosen CPUs in this order: the layout's own that kept a queue (in the
layout's order), then the others in the order they were picked; a point of j jobs runs on the
first j (workloads.job_cpus), so that a one-job point runs on the layout's first fio CPU when it
has a queue of its own.

The queue groups are the head's own (no native multipath), else its paths' (native multipath:
the head is bio-based, and an IO goes out on the queue of its submitting CPU on the path it
takes). With several paths (x_failover) every path must have the same groups (the same partition
of the CPUs, whatever the queues' numbers; the record numbers them as the first path does,
"numbering"), so that each fio CPU has a queue of its own on whichever path carries its IO; a
head whose queues cannot be read, or whose paths' groups differ, leaves fio on the layout's CPUs,
with a problem.

A queue that gets no CPU leaves a slot on the layout's CPU, which then shares a queue with
another fio CPU or is one fio may not take: a problem ("kind": KINDS), whose message names the
queue groups, why no CPU of the empty groups could be taken, and what the owner can change
(OWNER_CHOICES). Under the full checks the problem is a refusal ("refused": the runner stops the
case before any point on that connection, so that no number comes from shared queues); under the
lane checks the case runs on the CPUs as they are and fails on the problem. The full checks also
need as many fio CPUs as the most jobs of a point of the matrix (jobs_problem: checked before the
run), or the jobs share queues. Which checks run is the layout's "checks"; whether its numbers may
be quoted is its "numbers" alone (a rehearsal layout makes the full checks and discards its
numbers).
"""

import collections

from . import layout as playout
from . import matrix
from . import workloads as wl

SWEEP = 'cn_core_sweep'
NVME_PERF = 'nvme_perf'
OWNER_CHOICES = ('the owner can change fio.cpus (one CPU in the group of each queue), the cores '
                 'of the processes that hold a group\'s CPUs, or the number of fio CPUs (the '
                 'queue count; under the full checks never below the most fio jobs of a point '
                 'of the matrix: 8 with the per-core sweep\'s QD 256), or have '
                 'the kernel host open a queue per CPU of the box (perf/README.md, working '
                 'choice 36, option (a))')
WHY = {
    1: 'the layout\'s fio CPU',
    2: 'used by no process of the layout and not by spdk_nvme_perf',
    3: 'used only by spdk_nvme_perf, which never runs while fio does',
    4: 'the host process\'s, which does not run in this case (the lane checks)',
}
# a choice's problem ("kind"): what a refused row and the table's header say of it
KINDS = {
    'share': 'fio\'s CPUs would share a hardware queue of the kernel host',
    'groups': 'fio\'s CPUs may share a hardware queue of the kernel host (its queue groups are '
              'not known)',
    'taken': 'fio would run on a CPU it may not take (a CN\'s, a DN\'s or CPU 0\'s)',
    'topology': 'fio\'s CPUs were not checked by physical core (the machine\'s topology was not '
                'read)',
}


def parse_cpu_list(text):
    """CPU ids of a kernel CPU list ("0-3,6", or blk-mq's "0, 1, 2"). ValueError if it does not
    parse."""
    out = []
    for part in (text or '').strip().split(','):
        part = part.strip()
        if not part:
            continue
        if '-' in part:
            a, b = part.split('-', 1)
            out += list(range(int(a), int(b) + 1))
        else:
            out.append(int(part))
    return out


def cpu_list_text(cpus):
    """The kernel's short form of CPU ids: sorted, runs as ranges ("0-15,64-79")."""
    ids = sorted(set(cpus))
    out = []
    i = 0
    while i < len(ids):
        j = i
        while j + 1 < len(ids) and ids[j + 1] == ids[j] + 1:
            j += 1
        out.append(str(ids[i]) if i == j else '%d-%d' % (ids[i], ids[j]))
        i = j + 1
    return ','.join(out)


def fio_queue_map(mq, cpus):
    """{fio's CPU: the blk-mq hardware queue it submits on (None: no queue lists it)} from
    {queue: CPU list} (/sys/block/<dev>/mq/<queue>/cpu_list)."""
    owner = {}
    for q, text in mq.items():
        for c in parse_cpu_list(text):
            owner[c] = q
    return {c: owner.get(c) for c in cpus}


def _qkey(q):
    q = str(q)
    return (0, int(q), '') if q.isdigit() else (1, 0, q)


def groups_text(groups):
    """"queue 0: 0-3; queue 1: 4-7" of {queue: CPU ids or a CPU list}."""
    return '; '.join('queue %s: %s' % (q, cpu_list_text(c) if not isinstance(c, str) else c)
                     for q, c in sorted(groups.items(), key=lambda kv: _qkey(kv[0])))


def topology(lscpu_rows):
    """{CPU: its physical core (socket, core)} of layout.parse_lscpu's rows."""
    return {r['cpu']: (r['socket'], r['core']) for r in lscpu_rows}


def layout_procs(*lays):
    """{name: (role, CPU ids)} of the processes of resolved layouts, merged (a process's CPUs
    are its cores in any of them: the CN core sweep runs the CN on sub-layouts), and the CN core
    sweep's CPUs as the CN "cn_core_sweep". spdk_nvme_perf and fio are not in it."""
    out = {}
    for lay in lays:
        for n, p in sorted((lay.get('processes') or {}).items()):
            role, have = out.get(n, (p.get('role'), []))
            out[n] = (role, sorted(set(have) | set(playout.cores_of(p['cores'])[0])))
        counts, ids = playout.sweep(lay)
        if counts:
            out[SWEEP] = ('cn', sorted(set(out.get(SWEEP, ('cn', []))[1]) | set(ids)))
    return out


def mqs_of(head):
    """{name: {queue: CPU list}} of a head as runner.head_info read it: its paths' queues under
    native multipath ("paths"), else its own ("mq")."""
    if head.get('paths'):
        return dict(head['paths'])
    return {head.get('dev') or 'head': head.get('mq') or {}}


def _partition(groups):
    return sorted(tuple(sorted(c)) for c in groups.values())


def queue_groups(mqs):
    """(groups, problem) of {name: {queue: CPU list}}: groups {queue: CPU ids} in queue order,
    the same for every name (a path), or None and why not (no queue, a list that does not parse,
    a CPU in two queues, paths with other groups)."""
    if not mqs:
        return None, 'the head shows no hardware queue (no mq of its own, no path)'
    parsed = {}
    for name in sorted(mqs):
        mq = mqs[name] or {}
        if not mq:
            return None, '%s shows no hardware queue' % name
        try:
            g = {str(q): parse_cpu_list(t) for q, t in mq.items()}
        except ValueError:
            return None, '%s: a CPU list that does not parse (%s)' % (name, mq)
        seen = {}
        for q in sorted(g, key=_qkey):
            for c in g[q]:
                if c in seen:
                    return None, ('%s: CPU %d is in queues %s and %s (the groups are not one '
                                  'partition of the CPUs)' % (name, c, seen[c], q))
                seen[c] = q
        parsed[name] = g
    names = sorted(parsed)
    first = parsed[names[0]]
    for n in names[1:]:
        if _partition(parsed[n]) != _partition(first):
            return None, ('the paths\' queue groups differ (%s): a fio CPU\'s queue would depend '
                          'on the path its IO takes' % '; '.join(
                              '%s: %s' % (x, groups_text(parsed[x])) for x in names))
    return collections.OrderedDict((q, first[q]) for q in sorted(first, key=_qkey)), None


def is_full(checks):
    """True for the full checks: checks is a layout's checks ("full" or "lane",
    layout.checks_of), or a numbers value read as the checks it defaults to ("report": full,
    "discard": lane). ValueError otherwise."""
    if checks in ('full', 'report'):
        return True
    if checks in ('lane', 'discard'):
        return False
    raise ValueError('checks %r (full or lane)' % (checks,))


def choose(mqs, layout_cpus, procs, nvp_cpus, checks, host_running=False, topology=None):
    """fio's CPUs for one connection (the module docstring). mqs: {head or path: {queue: CPU
    list}} (mqs_of); layout_cpus: the layout's fio.cpus (k, the queue count asked for); procs:
    {name: (role, CPU ids)} (layout_procs); nvp_cpus: spdk_nvme_perf's; checks: the layout's
    ("full" or "lane", layout.checks_of; is_full); host_running: the lab's host process runs in
    this case; topology: {CPU: physical core} (used under the full checks; without it CPUs count
    alone).

    {layout_cpus, cpus (what fio runs on, in the order its jobs take them), slots [{slot,
    layout_cpu, cpu, queue, rule (1-4, or "kept": the layout's CPU, no queue could take its
    place), why}] (one per CPU of the layout's), queues {cpu: queue} of the chosen,
    layout_queues {cpu: queue} of the layout's, groups {queue: CPU list}, numbering (the head or
    path whose queue numbers these are), unit ("CPU" or "physical core"), problem (None, or why
    fio's CPUs are not one per queue on CPUs it may take), kind (the problem's: KINDS), refused
    (the problem under the full checks)}."""
    layout_cpus = list(layout_cpus)
    k = len(layout_cpus)
    report = is_full(checks)
    physical = report and bool(topology)
    groups, gprob = queue_groups(mqs)
    out = {'layout_cpus': layout_cpus, 'cpus': list(layout_cpus), 'slots': [],
           'groups': {q: cpu_list_text(c) for q, c in (groups or {}).items()},
           'numbering': sorted(mqs)[0] if groups else None,
           'unit': 'physical core' if physical else 'CPU', 'queues': {}, 'layout_queues': {},
           'problem': None, 'kind': None, 'refused': False}
    if groups is None:
        out['slots'] = [{'slot': i, 'layout_cpu': c, 'cpu': c, 'queue': None, 'rule': 'kept',
                         'why': 'the layout\'s: the head\'s queue groups are not known'}
                        for i, c in enumerate(layout_cpus)]
        out['problem'] = ('%s; fio runs on the layout\'s CPUs %s, which may share a queue; %s'
                          % (gprob, cpu_list_text(layout_cpus), OWNER_CHOICES))
        out['kind'] = 'groups'
        out['refused'] = report
        return out
    queue_of = {c: q for q, cs in groups.items() for c in cs}
    users = collections.defaultdict(dict)          # CPU -> {user: role}
    for n, (role, ids) in procs.items():
        for c in ids:
            users[c][n] = role
    for c in nvp_cpus:
        users[c][NVME_PERF] = NVME_PERF

    def unit(c):
        return (topology.get(c, ('cpu', c)) if physical else ('cpu', c))
    on_unit = collections.defaultdict(set)
    for c in set(queue_of) | set(users) | set(layout_cpus) | (set(topology) if physical
                                                               else set()):
        on_unit[unit(c)].add(c)
    zero = unit(0)
    chosen = [None] * k
    rule = [None] * k
    why = [None] * k
    taken = {}                                     # queue -> slot
    order = []                                     # slots, in the order fio's jobs take them
    passed = {}                                    # slot -> why fio may not take its layout CPU

    def who_of(c):
        who = {}
        for x in on_unit[unit(c)]:
            who.update(users.get(x, {}))
        return who

    def cn_dn(who):
        bad = sorted(n for n, r in who.items() if r in ('cn', 'dn'))
        return ('a CN\'s or a DN\'s (%s)' % ', '.join(bad)) if bad else None

    def shares_core(c):
        return physical and any(x in chosen for x in on_unit[unit(c)] if x != c)

    for i, c in enumerate(layout_cpus):
        q = queue_of.get(c)
        if q is None or q in taken:
            continue
        if unit(c) == zero and 0 not in layout_cpus:
            passed[i] = 'CPU 0\'s core'
        elif shares_core(c):
            passed[i] = 'the core of a chosen fio CPU'
        else:
            passed[i] = cn_dn(who_of(c))
        if passed[i]:
            continue
        del passed[i]
        chosen[i], rule[i], taken[q] = c, 1, i
        why[i] = '%s (queue %s)' % (WHY[1], q)
        order.append(i)

    def candidate(c):
        """(rule, why) of a CPU of an open queue's group, or (None, why not)."""
        if c in chosen:
            return None, 'taken by fio'
        if unit(c) == zero:
            return None, 'CPU 0\'s core' if physical else 'CPU 0'
        if shares_core(c):
            return None, 'the core of a chosen fio CPU'
        who = who_of(c)
        roles = set(who.values())
        if cn_dn(who):
            return None, cn_dn(who)
        if not who:
            return 2, WHY[2] + (' (its physical core)' if physical else '')
        if roles == {NVME_PERF}:
            return 3, WHY[3]
        if roles <= {'host', NVME_PERF}:
            if report:
                return None, 'the host process\'s (taken only under the lane checks)'
            if host_running:
                return None, 'the host process\'s, which runs in this case'
            return 4, WHY[4] + ('; spdk_nvme_perf\'s too, which never runs while fio does'
                                if NVME_PERF in roles else '')
        return None, 'used by %s' % ', '.join(sorted(who))

    free = [i for i in range(k) if chosen[i] is None]
    open_q = [q for q in groups if q not in taken]
    while free and open_q:
        best = None
        for q in open_q:
            for c in groups[q]:
                r, w = candidate(c)
                if r is not None and (best is None or (r, _qkey(q), c) < best[0]):
                    best = ((r, _qkey(q), c), q, c, r, w)
        if best is None:
            break
        _, q, c, r, w = best
        i = free.pop(0)
        chosen[i], rule[i], taken[q] = c, r, i
        head, _, tail = w.partition('; ')
        why[i] = '%s (queue %s)%s%s' % (head, q, ('; ' + tail) if tail else '',
                                        ('; in place of the layout\'s %d: %s'
                                         % (layout_cpus[i], passed[i])) if i in passed else '')
        order.append(i)
        open_q.remove(q)
    empty = []                                     # why no CPU of each queue left open
    for q in open_q:
        if not groups[q]:
            empty.append('queue %s lists no CPU' % q)
            continue
        nots = collections.OrderedDict()
        for c in groups[q]:
            nots.setdefault(candidate(c)[1], []).append(c)
        empty.append('queue %s (%s) has no CPU fio may take%s: %s' % (
            q, cpu_list_text(groups[q]), ' (by physical core)' if physical else '',
            '; '.join('%s: %s' % (cpu_list_text(cs), w) for w, cs in nots.items())))
    for i in free:
        c = layout_cpus[i]
        chosen[i], rule[i] = c, 'kept'
        q = queue_of.get(c)
        bits = []
        if q is None:
            bits.append('no hardware queue lists it')
        else:
            bits.append('no queue without a fio CPU could take its place')
            if q in taken:
                bits.append('it shares queue %s with fio CPU %d' % (q, chosen[taken[q]]))
            else:
                taken[q] = i
        if i in passed:
            bits.append('it is %s' % passed[i])
        why[i] = 'the layout\'s: %s' % '; '.join(bits)
        order.append(i)
    out['cpus'] = [chosen[i] for i in order]
    out['slots'] = [{'slot': i, 'layout_cpu': layout_cpus[i], 'cpu': chosen[i],
                     'queue': queue_of.get(chosen[i]), 'rule': rule[i], 'why': why[i]}
                    for i in range(k)]
    out['queues'] = {c: queue_of.get(c) for c in out['cpus']}
    out['layout_queues'] = {c: queue_of.get(c) for c in layout_cpus}
    if free:
        qs = [queue_of.get(c) for c in chosen]
        share = None in qs or len(set(qs)) < k
        parts = []
        if len(groups) < k:
            parts.append('the head has %d hardware queue(s) for %d fio CPUs' % (len(groups), k))
        for i in free:
            if i in passed:
                parts.append('the layout\'s CPU %d is %s' % (layout_cpus[i], passed[i]))
        parts += empty
        out['problem'] = (
            'fio\'s CPUs %s %s: the kernel host has %d queue(s) for the layout\'s %d fio CPUs %s '
            '(--nr-io-queues=len(fio.cpus)), whose CPU groups are %s; %s; %s' % (
                cpu_list_text(chosen), 'share hardware queues' if share else
                'include one fio may not take', len(groups), k, cpu_list_text(layout_cpus),
                groups_text(groups), '; '.join(parts), OWNER_CHOICES))
        out['kind'] = 'share' if share else 'taken'
        out['refused'] = report
    return out


def without_topology(choice):
    """choice under the full checks when the machine's topology could not be read: fio's CPUs
    were counted alone (they could be sibling threads of a CN's, a DN's or CPU 0's core), so the
    choice is refused (kind "topology", unless it had a problem already)."""
    why = ('the machine\'s topology (lscpu) was not read, so fio\'s CPUs could not be checked '
           'by physical core, as the full checks need')
    out = dict(choice)
    out['problem'] = why + ('; ' + choice['problem'] if choice.get('problem') else '')
    out['kind'] = choice.get('kind') or 'topology'
    out['refused'] = True
    return out


def kind_of(choice):
    """The kind of a choice's problem (KINDS; None: no problem); a choice recorded without one
    (a record with no "kind"): "share" when its groups were read, else "groups"."""
    if not choice or not choice.get('problem'):
        return None
    return choice.get('kind') or ('share' if choice.get('groups') else 'groups')


def status(choice):
    """What the table's header says of a choice (report.fio_lines)."""
    kind = kind_of(choice)
    if kind is None:
        return 'one per hardware queue of the head'
    if choice.get('refused'):
        return 'REFUSED, no point on this connection: %s' % KINDS[kind]
    return {'share': 'SHARE a hardware queue of the head',
            'groups': 'may share a hardware queue of the head (its queue groups are not known)',
            'taken': 'include a CPU fio may not take (a CN\'s, a DN\'s or CPU 0\'s)',
            'topology': 'were not checked by physical core'}[kind]


def jobs_problem(lay, matrix_name, only=None):
    """Why a layout with the full checks (layout.checks_of) cannot give every fio point of the
    matrix's cases (only: those named) a CPU and a hardware queue per job (fewer fio CPUs, so
    fewer queues, than a point has jobs puts jobs on one queue), or None. The runner
    checks it before the run (run_perf.py)."""
    if not playout.full_checks(lay):
        return None
    ids, auto = playout.cores_of(playout.section(lay, 'fio')['cpus'])
    k = len(ids) or auto
    counts = (lay.get('cn_core_sweep') or {}).get('counts') or ()     # none: no sweep's rows
    jobs, qd = 0, None
    for c in matrix.cases(matrix_name):
        if only and c.name not in only:
            continue
        for r in matrix.expected_rows(c, matrix_name, counts):
            if r.host == 'fio' and r.qd in wl.FIO_QD and wl.FIO_QD[r.qd][0] > jobs:
                jobs, qd = wl.FIO_QD[r.qd][0], r.qd
    if k >= jobs:
        return None
    return ('fio.cpus: %d CPU(s), so %d hardware queue(s) of the kernel host, for points of up '
            'to %d fio jobs (QD %d) in matrix %s: under the full checks each job needs a CPU '
            'and a queue of its own (design 6.1); give fio at least %d CPUs, or run fewer cases '
            '(--only)' % (k, k, jobs, qd, matrix_name, jobs))
