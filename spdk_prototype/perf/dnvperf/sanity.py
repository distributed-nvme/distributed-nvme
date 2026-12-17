# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""What PASS means for a case of the kit. Pure.

A case passes when it ran to its end with its sanity checks; there is no bar on the numbers
(decision row 22). The checks, over the case's samples.json:

  - the stack came up and was sound after the bring-up (the dnv stack: the lab's pool-sound
    predicate; stock: the raid online with every base, the store listed; kernel: /proc/mdstat
    with every member, the pools neither failed nor out of data space): "up" problems
  - every fio and spdk_nvme_perf run exited 0 with no IO error and IOPS above 0 (a point that
    expects otherwise says so: expect_errors); a sized run did every IO of its region (a first
    write one per cluster, a fill every byte)
  - the drives saw the point's IO (drives.py: the DN disks' or the kernel stack's drives'
    counters around the run; the runner adds its problems to the point's)
  - the verify pass (a crc32c-verified write and a verify-only read, every byte of its length
    written and read back) found nothing; a case that connected the kernel host (a "head" or
    "heads") owes one (x_cores_*: one per CN core count, folded into one)
  - the teardown left nothing (the lab's finish and nothing-left predicates, the kit's
    subsystems, the kernel stack's registry and objects)
  - every point has its CPU sample, every SPDK process of the stack answered it, and the primary
    CN's busy share is there when the stack has one (not across a failover: its processes
    restart)
  - every row the table owes (matrix.expected_rows) has numbers or an n/a reason
  - no unexpected process exit and no sanitizer line (the lane runner's own check, after the
    case: python/dnv_lane.py)
"""

from . import report


def problems(doc, expected_rows):
    """The case's problems ([] = it passes)."""
    out = list(doc.get('problems') or [])
    if doc.get('skipped'):
        return out
    out += ['bring-up: %s' % p for p in doc.get('up_problems') or []]
    for p in doc.get('points') or []:
        if p.get('problems') and not p.get('expect_errors'):
            out.append('%s qd%s %s: %s' % (p.get('metric'), p.get('qd'), p.get('variant') or '',
                                          '; '.join(p['problems'])))
        cpu = p.get('cpu')
        if p.get('host') in ('fio', 'spdk') and cpu is None:
            out.append('%s qd%s: no CPU sample' % (p.get('metric'), p.get('qd')))
        elif cpu and p.get('failover') is None:
            if cpu.get('missing'):
                out.append('%s qd%s: no reactor sample of %s' % (p.get('metric'), p.get('qd'),
                                                                 '; '.join(cpu['missing'])))
            elif cpu.get('expect_cn') and cpu.get('cn_busy') is None:
                out.append('%s qd%s: no busy share of the primary CN' % (p.get('metric'),
                                                                        p.get('qd')))
    v = doc.get('verify')
    if v is not None and not v.get('ok'):
        out.append('verify: %s' % v.get('problems'))
    elif v is None and doc.get('complete') and (doc.get('head') or doc.get('heads')):
        out.append('verify: no verify pass, though the case connected the kernel host')
    out += ['teardown: %s' % p for p in doc.get('leftovers') or []]
    have = {report.key_of(p) for p in (doc.get('points') or []) + (doc.get('na') or [])}
    missing = [r for r in expected_rows if (r.metric, r.host, r.qd, r.variant) not in have]
    if missing and doc.get('complete'):
        out.append('rows without numbers or a reason: %s' % ', '.join(
            '%s %s qd%s %s' % (r.metric, r.host, r.qd, r.variant) for r in missing[:8]))
    if not doc.get('complete'):
        out.append('the case did not run to its end')
    return out
