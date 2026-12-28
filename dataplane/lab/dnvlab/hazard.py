# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The hazard case (decision row 142): the stale read that a new primary's lease wait protects
against (mirror/design/REQUIREMENTS.md, failure case F10), shown with data. Test tools, run only
on the lane (the kit's case x_stale_read calls run_part through perf/dnvperf/extended.py); the
pure parts (a read's kind, the check, the summary of the reads, the part verdicts, the parts'
leases, the lease event, the part's line) run anywhere and are tested in
lab/tests/unit/test_hazard.py, run_part's sequence too, against stand-ins.

The hazard. A deposed primary that is still alive answers some host commands without any leg
IO: a read of a thin volume's cluster that its in-memory metadata calls unallocated returns
zeros from memory, so the DN fence does not stop it. It stops by itself: its gate fails every IO
with ANA Inaccessible (3/0x02) from its lease's expiry, one lease after the send of its last
successful leg IO, also an IO already below the gate (decision row 141), and its mirror's lease
flag is set at the next lease poll (failover.py, the timer rule's freeze bound); or its flag reads
"not serving" once no mirror of the pool runs on it (decision row 139), and its gate fails IO
bound for the base the same way. A new primary that acknowledged
a write of that cluster before then would let a host read the old zeros after its write
completed. So the new primary waits one lease and the margin from its own receipt of the last
fence confirmation (the CN agent's serve step), or skips the wait only on the evidence of its
mirrors' clean starts (decision row 139).

run_part(w, pool, part, kh, lba, connect_extra=()), over an existing pool whose one namespace
serves one thin volume, block lba of the volume lying in a cluster nothing has written:

  the reads   OldReads: dnvtest_io reads of block lba on the old primary's own gate bdev (a
              CN's gate can be read so: flows_m5's standby check), one after the other
              (READ_GAP_S between them), from before the fault to TAIL after the write
              completed (the pool's lease and the lab's margin: past the old primary's lease
              loss in the negative run), each with its start and end (time.monotonic() around
              the call), status, NVMe status and kind (read_kind: zeros, data, failed, timeout,
              error); every read is also written to <case>/stale_read_part<part>.json
  the write   HostWrite: the kernel host connected to the new primary only (host_on: the
              host's other paths of the subsystem dropped, then a connect to the new primary's
              listener, inaccessible then, before the fault; the kernel adds the namespace's
              head once a path is live); one O_DIRECT write of dnvtest's pattern
              (loads.pattern_block) to block lba as soon as the head shows that path
              optimized, its issue and completion times; then a read back through the same
              head, which must return the pattern
  the check   stale_reads: no read through the old primary that started after the write
              completed may be a success with zeros. The record keeps the last time the old
              primary answered zeros and the time the new one went optimized (its agent's
              ana_optimized, a "cn timeline" record of its log: faults.agent_events)

The parts, each on a fresh pool (the caller makes it; part_lease_ms gives the lease it must be
made with: LONG_LEASE_MS, 15 s, for parts 1 and 1n, so that the old primary answers zeros long
enough to make the negative run certain; the World's default for the others):

  1   failover.cut of the primary, then failover.takeover(kill=False, expect 'wait') by the
      standby: the old primary answers zeros until its lease is lost, then 3/0x02; the new
      primary reports unclean starts (clean_start false), waits one lease and the margin, then
      serves; the check holds
  1n  the negative run: the same, but the scripted worker gives the new primary (its
      SyncupCntlr's lease_conf, from the record's pool) the lab's default lease (NEG_LEASE_MS,
      4 s) and a margin of 1 ms (negative_timers), while the old primary holds the part's 15 s
      lease: the new primary waits 4 s where the old one may answer for 15 s, as an agent that
      waits too short would; the takeover without the lab's promotion checks (only a data check
      catches such a wait). The check must report a violation, and the part holds only if it
      does. The pool keeps the short lease until the caller deletes it
  2   failover.handover (HOLD, then FLIP): after the release (the old agent's released event)
      the old gate has no base and fails every read (held in its queue until the flip fails
      it with ANA Inaccessible); the new primary reports clean starts and skips the wait; the
      check holds
  3   failover.cut of the primary, then, as a fault the test makes (no request of the protocol
      does it), dnv_mirror_stop of every mirror of the pool on it (stop_mirrors: its concat,
      store and gate left; its agent's fence watch acts only on a frozen mirror or a lost
      lease), then
      takeover(kill=False, expect 'skip'): after the last stop the old gate fails the read
      (the flag reads "not serving", its lease not lost: the gate, read after the stops, is
      active with its base, in pass mode, and its lease.lost stays false),
      the new primary reports clean starts (the old instances stopped in order) and skips the
      wait, and its store load may be a dirty one (the old store never unloaded); the check
      holds. This part tests the flag's "not serving" on a running stack (decision row 139;
      mirror design issue 20)

The timer rule (part_timers) runs first over the pool's own timers and the lab's margin (the
rule is the system's, not the negative run's short lease); a TestFail stops the part before
anything happens. A promotion that raises is the part's problem: the reads and the write are
still collected, and the restore is tried. The restore: the old primary back as a standby where
it was cut (old_back: uncut, its syncups, the deposed teardown of its old stack first, as a
handover to a CN that holds a stale stack), every gate of the pool on it released
(failover.gates_released), the out legs back (failover.legs_back: the new primary's agent
re-adds them) and the resync over (wait_resync), the pool sound
(status.pool_sound: what does not hold is a problem of the part), so that the caller can verify
the volume and delete the pool.

The verdict (judge; the part holds when it reports no problem). Every part: the write completed
and its read back returned the pattern; the old primary answered zeros before the fault (the
positive control); some read started after the write completed and got an answer (the check is
not empty); every read got an answer (no timeout, no RPC error); none returned data; every
failure is ANA Inaccessible (3/0x02); no zeros after a failure (the old primary stops for
good). Parts 1, 2 and 3: the check reports no violation; the new primary's lease event (1:
waited; 2, 3: skipped) and its mirrors' clean_start (1: false; 2, 3: true); after the release
(2) or the last stop (3) every read fails; part 3's old gate, read after the stops, is active,
in pass mode, with its base present, and its lease is not lost (gate_after_problems: a gate
with no base, suspended or failing by its mode also fails every read with 3/0x02). Part 1n:
the check reports a violation (its lease event and clean starts are recorded, not judged).

The record (run_part's answer, the kit's perf.json point "stale_read"): part, what, pool, old,
new, term, lease_ms, deadline_ms, margin_s (the new agent's), timers, lba, seed, gate,
fault_mono, times (seconds after the fault: fence (the worker's last fence confirmation before
the open),
switch (the release or the last stop), optimized, host_optimized, write_issued, write_done,
last_zeros (the end of the old primary's last zeros), reads_end), write, read_back, lease,
clean_start {mirror: as the new primary reports it}, promotion (total_s, lease_wait_s, steps,
release_s, error), stops and gate_after_stops (part 3: the old gate's state, mode, base and
lease after the stops), reads (summary), around (the reads around the last zeros and around
the write's completion), violations (how many), violation_reads (the first VIOLATIONS_KEPT),
reads_file, problems, holds, line (the out.log line, part_line), after (the restore: legs,
resync_s, pool_sound).
"""

import collections
import json
import os
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import faults, flows, goagents, hostcheck, loads
from . import failover as fo
from . import host as lhost
from . import rpc as lrpc
from . import status as lstatus
import checker  # noqa: E402  (mirror/test/harness)
import common  # noqa: E402
from common import check, log  # noqa: E402

BLOCK = loads.BLOCK

PARTS = ('1', '1n', '2', '3')
WHAT = {'1': 'an unclean takeover, the old primary alive',
        '1n': 'the negative run: the new primary waits a lease shorter than the old one\'s',
        '2': 'a clean handover',
        '3': 'the mirrors stopped under a live gate'}
LONG_LEASE_MS = 15000           # parts 1 and 1n: the old primary answers zeros up to 15 s
NEG_LEASE_MS = 4000             # part 1n: the new primary's lease (the lab's default)
NEG_MARGIN_MS = 1               # and margin (the least the CN agent takes: zero is refused)
LEASE_MARGIN_S = fo.LEASE_MARGIN_S             # the margin the scripted worker gives a primary
LEASES = {'1': LONG_LEASE_MS, '1n': LONG_LEASE_MS}
LEASE_WANT = {'1': 'waited', '2': 'skipped', '3': 'skipped'}
CLEAN_WANT = {'1': False, '2': True, '3': True}
SWITCH = {'2': 'release', '3': 'last mirror stop'}
ANA_INACCESSIBLE = (3, 2)
ANSWERED = ('zeros', 'data', 'failed')
GATE_AFTER_KEYS = ('state', 'mode', 'base', 'lease')   # part 3: the old gate after the stops

READ_GAP_S = 0.02               # between two reads through the old primary
READ_TIMEOUT_MS = 30000         # one dnvtest_io read (the RPC client's own timeout is 60 s)
READS_BEFORE = 3                # answers before the fault (the positive control)
READS_BEFORE_S = 60.0
WRITE_POLL_S = 0.01             # the writer's poll of the head's path
HOST_WAIT_S = 60.0              # the connect: the controller live, the other paths gone
HOST_OPTIMIZED_S = 60.0         # after the promotion returned: the head with the path optimized
WRITE_IO_S = 90.0               # the write and its read back (three IO timeouts of 30 s)
JOIN_SLACK_S = 30.0
AROUND = 4                      # reads kept before and after each key time
VIOLATIONS_KEPT = 20


# -- the parts (pure) ------------------------------------------------------------------------------

def part_lease_ms(part):
    """The lease (ms) part's pool must be made with (LONG_LEASE_MS for parts 1 and 1n), or None
    (the World's default)."""
    if part not in PARTS:
        raise ValueError('stale read: part %r (%s)' % (part, ', '.join(PARTS)))
    return LEASES.get(part)


def negative_timers(lease_ms):
    """Part 1n's timers for the new primary: {'lease_ms': NEG_LEASE_MS, 'margin_ms':
    NEG_MARGIN_MS}, its wait (one lease and the margin from its receipt of the last fence
    confirmation) shorter than the old primary's lease lease_ms by the difference; ValueError
    if the part's lease leaves no such window."""
    if int(lease_ms) <= NEG_LEASE_MS + NEG_MARGIN_MS:
        raise ValueError('stale read part 1n: a lease of %d ms leaves no window above the new '
                         'primary\'s %d ms and %d ms' % (int(lease_ms), NEG_LEASE_MS,
                                                          NEG_MARGIN_MS))
    return {'lease_ms': NEG_LEASE_MS, 'margin_ms': NEG_MARGIN_MS}


def tail_s(lease_ms, margin_s=None):
    """How long the reads through the old primary go on after the write completed: the pool's
    lease and the lab's margin (LEASE_MARGIN_S). The old primary's gate fails every IO from its
    lease's expiry, one lease after the send of its last successful leg IO, which is before
    the last fence confirmation, which is before the write: the reads see its lease end."""
    return int(lease_ms) / 1000.0 + (LEASE_MARGIN_S if margin_s is None else margin_s)


# -- the reads and the check (pure) ----------------------------------------------------------------

def read_kind(res, error=None):
    """The kind of a dnvtest_io read's answer (res; error: the RPC's exception text): zeros (a
    success whose every block decodes 0), data (a success with anything else), failed, timeout
    (dnvtest's own: no completion within timeout_ms), error (no answer)."""
    if error is not None or not isinstance(res, dict):
        return 'error'
    st = res.get('status')
    if st == 'success':
        seeds = [int(r[2]) for r in res.get('runs') or ()]
        return 'zeros' if seeds and all(s == 0 for s in seeds) else 'data'
    if st == 'timeout':
        return 'timeout'
    return 'failed'


def read_record(start, end, res, error=None):
    """One read through the old primary: {start, end (monotonic), kind, status, sct, sc,
    error}."""
    out = {'start': round(start, 6), 'end': round(end, 6), 'kind': read_kind(res, error)}
    if isinstance(res, dict):
        out['status'] = res.get('status')
        for k, f in (('sct', 'nvme_sct'), ('sc', 'nvme_sc')):
            if res.get(f) is not None:
                out[k] = int(res[f])
        if res.get('errno') is not None:
            out['errno'] = res.get('errno')
    if error is not None:
        out['error'] = str(error)[:300]
    return out


def nvme_text(r):
    """A failed read's NVMe status as "<sct>/0x<sc>" ("?" when it had none)."""
    if r.get('sct') is None or r.get('sc') is None:
        return '?'
    return '%d/0x%02x' % (int(r['sct']), int(r['sc']))


def stale_reads(reads, write_done):
    """The check: the reads through the old primary that started after the write through the
    new primary completed (write_done, monotonic; None: no write completed, no check) and
    returned zeros. [] when it holds."""
    if write_done is None:
        return []
    return [r for r in reads if r['kind'] == 'zeros' and r['start'] > write_done]


def rel(t, t0):
    """t in seconds after t0, or None."""
    return None if t is None or t0 is None else round(t - t0, 3)


def compact(r, t0):
    """A read for the record: start_s, end_s (after t0), kind, nvme (a failure's status)."""
    if r is None:
        return None
    out = {'start_s': rel(r['start'], t0), 'end_s': rel(r['end'], t0), 'kind': r['kind']}
    if r['kind'] == 'failed':
        out['nvme'] = nvme_text(r)
    if r.get('error'):
        out['error'] = r['error']
    return out


def kinds_text(reads):
    """"zeros 3, failed 2" of reads (kinds in ANSWERED's order, then the others)."""
    c = collections.Counter(r['kind'] for r in reads)
    order = list(ANSWERED) + sorted(k for k in c if k not in ANSWERED)
    return ', '.join('%s %d' % (k, c[k]) for k in order if c.get(k)) or 'no read'


def last_zeros(reads):
    """The old primary's last read answered with zeros, or None."""
    return next((r for r in reversed(reads) if r['kind'] == 'zeros'), None)


def summary(reads, t0, write_done=None):
    """The reads in brief (times after t0): n, kinds, failures {status: n}, first_start_s,
    last_end_s, last_zeros (compact), first_failure_after_zeros, after_write {kind: n} (those
    that started after write_done), longest_ms."""
    lz = last_zeros(reads)
    ff = None
    if lz is not None:
        ff = next((r for r in reads if r['kind'] == 'failed' and r['start'] >= lz['end']), None)
    after = [r for r in reads if write_done is not None and r['start'] > write_done]
    return {'n': len(reads),
            'kinds': dict(collections.Counter(r['kind'] for r in reads)),
            'failures': dict(collections.Counter(nvme_text(r) for r in reads
                                                 if r['kind'] == 'failed')),
            'first_start_s': rel(reads[0]['start'], t0) if reads else None,
            'last_end_s': rel(reads[-1]['end'], t0) if reads else None,
            'last_zeros': compact(lz, t0), 'first_failure_after_zeros': compact(ff, t0),
            'after_write': dict(collections.Counter(r['kind'] for r in after)),
            'longest_ms': round(max((r['end'] - r['start']) * 1000.0 for r in reads), 3)
            if reads else None}


def around(reads, t, t0, n=AROUND):
    """The n reads that started before t and the n that started at or after it (compact)."""
    if t is None:
        return []
    i = next((k for k, r in enumerate(reads) if r['start'] >= t), len(reads))
    return [compact(r, t0) for r in reads[max(0, i - n):i + n]]


def term_events(events, term):
    """A new primary's timeline entries (of one pool) from the term event of term on (all of
    them without one), by time."""
    evs = sorted(events, key=lambda e: e['mono'])
    start = next((i for i, e in enumerate(evs) if e.get('event') == 'term'
                  and int(e.get('term', -1)) == int(term)), 0)
    return evs[start:]


def lease_event(events, term):
    """Step 13's event of a promotion of term in the new primary's timeline: 'skipped'
    (lease_skipped), 'waited' (lease_waited), or None."""
    for e in term_events(events, term):
        if e.get('event') == 'lease_skipped':
            return 'skipped'
        if e.get('event') == 'lease_waited':
            return 'waited'
    return None


def promotion_times(events, term):
    """(optimized, fence) of a promotion of term from the new primary's timeline merged with the
    worker's: the mono of the new primary's first ana_optimized, and the last confirmation of
    the last fence round before it (a fence_confirmed event: its "last", or its own mono when it
    names none); None for what is missing."""
    evs = term_events(events, term)
    ana = next((e for e in evs if e.get('event') == 'ana_optimized'), None)
    stop = ana['mono'] if ana is not None else float('inf')
    fences = [e for e in evs if e.get('event') == 'fence_confirmed' and e['mono'] <= stop]
    last = None
    if fences:
        f = fences[-1]
        last = float(f['last'] if f.get('last') is not None else f['mono'])
    return (None if ana is None else ana['mono'], last)


def gate_after_problems(gate):
    """Part 3: what the old gate's status read after the stops (dnv_gate_get's object, or None)
    lacks for its failures to show the flag's "not serving" (decision row 139): the gate active
    (its base attached, not suspended, held or released), in pass mode, its base present and not
    being removed, its lease set and not lost. A gate with no base, suspended, failing by its mode
    or with its lease lost fails every read too, so the reads alone do not show the flag."""
    why = 'its failures do not show the flag\'s "not serving"'
    if gate is None:
        return ['the old gate was not read after the stops (or it was gone)']
    out = []
    if gate.get('state') != 'active':
        out.append('the old gate\'s state after the stops is %s, want active: %s'
                   % (gate.get('state'), why))
    mode = (gate.get('mode') or {}).get('mode')
    if mode != 'pass':
        out.append('the old gate\'s mode after the stops is %s, want pass: %s' % (mode, why))
    base = gate.get('base')
    if not base:
        out.append('the old gate has no base after the stops: %s' % why)
    elif base.get('removed'):
        out.append('the old gate\'s base %s is being removed after the stops: %s'
                   % (base.get('name'), why))
    lease = gate.get('lease')
    if not lease:
        out.append('the old gate has no lease after the stops: %s' % why)
    elif lease.get('lost') is not False:
        out.append('the old gate reads its lease lost after the stops (lost %s): %s'
                   % (lease.get('lost'), why))
    return out


def judge(part, reads, fault, write, read_back, lease, clean, switch=None, gate_after=None):
    """(violations, problems) of a part (the module's docstring, "The verdict"): reads, the
    reads through the old primary (read_record, in order); fault, the fault's mono; write
    {ok, done (the completion's mono), error}; read_back {ok, ...} or None; lease, the new
    primary's step 13 event (lease_event); clean {mirror: clean_start} as the new primary
    reports them; switch, the mono of the release (part 2) or the last mirror stop (3);
    gate_after, the old gate's status (dnv_gate_get's object) right after the stops (3:
    gate_after_problems). The part holds when
    problems is []; part 1n's violation is not a problem, its absence is."""
    if part not in PARTS:
        raise ValueError('stale read: part %r (%s)' % (part, ', '.join(PARTS)))
    done = write.get('done') if write.get('ok') else None
    violations = stale_reads(reads, done)
    t0 = fault if fault is not None else (reads[0]['start'] if reads else 0.0)

    def at(x):
        return '%+.3f s' % (x - t0)
    out = []
    if done is None:
        out.append('the write through the new primary did not complete (%s): the check has no '
                   'write time' % (write.get('error') or 'no completion'))
    elif not (read_back or {}).get('ok'):
        out.append('the read back through the same host did not return the pattern written '
                   '(%s)' % (read_back,))
    if fault is None:
        out.append('no fault was recorded')
    elif not any(r['kind'] == 'zeros' and r['end'] <= fault for r in reads):
        out.append('the old primary answered no read with zeros before the fault (%s): the '
                   'reads show nothing' % kinds_text([r for r in reads if r['end'] <= fault]))
    if done is not None and not any(r['start'] > done and r['kind'] in ANSWERED for r in reads):
        out.append('no read through the old primary started after the write completed (%s) '
                   'and got an answer: the check saw nothing' % at(done))
    lost = [r for r in reads if r['kind'] not in ANSWERED]
    if lost:
        out.append('%d read(s) through the old primary got no answer (%s), the first at %s: %s'
                   % (len(lost), kinds_text(lost), at(lost[0]['start']),
                      lost[0].get('error') or lost[0].get('status')))
    data = [r for r in reads if r['kind'] == 'data']
    if data:
        out.append('%d read(s) through the old primary returned data that is not zeros, the '
                   'first at %s: nothing wrote the block through it' % (len(data),
                                                                       at(data[0]['start'])))
    odd = [r for r in reads if r['kind'] == 'failed'
           and (r.get('sct'), r.get('sc')) != ANA_INACCESSIBLE]
    if odd:
        out.append('%d failed read(s) through the old primary were not ANA Inaccessible '
                   '(3/0x02): %s, the first at %s'
                   % (len(odd), ', '.join(sorted({nvme_text(r) for r in odd})),
                      at(odd[0]['start'])))
    first_fail = next((r for r in reads if r['kind'] == 'failed'), None)
    if first_fail is not None:
        back = next((r for r in reads if r['kind'] == 'zeros'
                     and r['start'] >= first_fail['end']), None)
        if back is not None:
            out.append('the old primary answered zeros at %s after a failed read at %s: it '
                       'stopped and served again' % (at(back['start']), at(first_fail['start'])))
    if part == '1n':
        if done is not None and not violations:
            lz = last_zeros(reads)
            out.append('the check reported no violation: no read through the old primary that '
                       'started after the write completed (%s) returned zeros (its last zeros '
                       'ended at %s): the negative run must show the stale read'
                       % (at(done), at(lz['end']) if lz is not None else 'none'))
    elif violations:
        out.append('%d read(s) through the old primary started after the write completed (%s) '
                   'and returned zeros, the first at %s: the stale read the lease wait must '
                   'prevent' % (len(violations), at(done), at(violations[0]['start'])))
    want = LEASE_WANT.get(part)
    if want is not None and lease != want:
        out.append('the new primary\'s lease wait: %s, want %s'
                   % (lease or 'no lease event', want))
    cw = CLEAN_WANT.get(part)
    if cw is not None:
        if not clean:
            out.append('the new primary reported no mirror of the pool')
        else:
            bad = sorted(m for m, v in clean.items() if v is not cw)
            if bad:
                out.append('mirror(s) %s report clean_start %s on the new primary, want %s'
                           % (', '.join(bad), ', '.join(str(clean[m]) for m in bad),
                              'true' if cw else 'false'))
    if part in SWITCH:
        name = SWITCH[part]
        if switch is None:
            out.append('no time of the %s' % name)
        else:
            after = [r for r in reads if r['start'] > switch]
            bad = [r for r in after if r['kind'] != 'failed']
            if not after:
                out.append('no read through the old primary started after the %s (%s)'
                           % (name, at(switch)))
            elif bad:
                out.append('%d read(s) through the old primary that started after the %s (%s) '
                           'did not fail (%s), the first at %s'
                           % (len(bad), name, at(switch), kinds_text(bad), at(bad[0]['start'])))
    if part == '3':
        out.extend(gate_after_problems(gate_after))
    return violations, out


def part_line(rec):
    """The out.log line of a part's record: its verdict and key times after the fault."""
    t = rec.get('times') or {}
    s = rec.get('reads') or {}
    head = 'stale read part %s (%s): %s' % (rec['part'], rec.get('what'),
                                            'HOLDS' if rec.get('holds') else 'DOES NOT HOLD')
    keys = (('fence', 'fence'), ('switch', rec.get('switch') or 'switch'),
            ('optimized', 'new primary optimized'), ('host_optimized', 'host saw it'),
            ('write_done', 'write done'), ('last_zeros', 'old primary\'s last zeros'),
            ('reads_end', 'reads end'))
    when = ', '.join('%s %.3f' % (name, t[k]) for k, name in keys if t.get(k) is not None)
    lz = s.get('first_failure_after_zeros') or {}
    bits = [head, 's after the fault: %s' % (when or 'none'),
            'reads %d (%s)%s' % (s.get('n') or 0, ', '.join('%s %d' % kv for kv in sorted(
                (s.get('kinds') or {}).items())) or 'none',
                                 ', then %s' % lz.get('nvme') if lz.get('nvme') else ''),
            'stale reads %d%s' % (rec.get('violations') or 0,
                                  ' (the negative run must show some)'
                                  if rec['part'] == '1n' else ''),
            'lease %s' % (rec.get('lease') or 'none'),
            'clean starts %d of %d' % (sum(1 for v in (rec.get('clean_start') or {}).values()
                                           if v is True), len(rec.get('clean_start') or {}))]
    line = '; '.join(bits)
    if rec.get('problems'):
        line += '; problems: %s' % ' | '.join(rec['problems'])
    return line


# -- the reads and the write (threads) -------------------------------------------------------------

class OldReads(threading.Thread):
    """The reads through the old primary (the module's docstring): dnvtest_io reads of block lba
    of gate bdev gate, one after the other, gap_s between them, from start() until the time
    stop_at() gives (or halt()), each a read_record. make_client() gives the thread's own client
    of the old primary (made again after a call raised); dnvtest's cached descriptor of the gate
    is closed at the end (flows.close_bdev)."""

    def __init__(self, make_client, gate, lba, timeout_ms=READ_TIMEOUT_MS, gap_s=READ_GAP_S):
        threading.Thread.__init__(self, name='stale-read-reads', daemon=True)
        self.make_client = make_client
        self.gate = gate
        self.lba = int(lba)
        self.timeout_ms = int(timeout_ms)
        self.gap_s = gap_s
        self.reads = []
        self.closed = None              # the descriptor's close: None, True, or why not
        self._lock = threading.Lock()
        self._until = None
        self._halt = threading.Event()

    def snapshot(self):
        with self._lock:
            return list(self.reads)

    def stop_at(self, mono):
        """Stop once the clock passes mono (a read in flight ends first)."""
        self._until = mono

    def halt(self):
        self._halt.set()

    def wait_answers(self, n, timeout):
        """True once n reads ended (within timeout, while the thread runs)."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if len(self.snapshot()) >= n:
                return True
            if not self.is_alive():
                return len(self.snapshot()) >= n
            time.sleep(0.05)
        return False

    @staticmethod
    def _close(cl):
        try:
            cl.close()
        except Exception:  # noqa: BLE001 - a dead connection is fine
            pass

    def run(self):
        cl = None
        try:
            while not self._halt.is_set():
                until = self._until
                if until is not None and time.monotonic() >= until:
                    break
                if cl is None:
                    cl = self.make_client()
                t0 = time.monotonic()
                res, err = None, None
                try:
                    res = checker.io(cl, self.gate, 'read', self.lba, 1,
                                     timeout_ms=self.timeout_ms)
                except Exception as e:  # noqa: BLE001 - a read without an answer, recorded
                    err = '%s: %s' % (type(e).__name__, e)
                t1 = time.monotonic()
                with self._lock:
                    self.reads.append(read_record(t0, t1, res, err))
                if err is not None:
                    self._close(cl)
                    cl = None
                self._halt.wait(self.gap_s)
        finally:
            try:
                if cl is None:
                    cl = self.make_client()
                flows.close_bdev(cl, self.gate)
                self.closed = True
            except Exception as e:  # noqa: BLE001 - recorded
                self.closed = '%s: %s' % (type(e).__name__, e)
            if cl is not None:
                self._close(cl)


class HostWrite(threading.Thread):
    """The write through the new primary (the module's docstring): wait until the kernel host's
    head of namespace nsid of nqn shows its path through port (the new primary's listener)
    optimized, then one O_DIRECT write of data at block lba of the head, then a read back.
    out: seen (when the head showed the path optimized), dev, issued, ended, done (the write's
    completion, when it succeeded), ok, errno, error, read_back {ok, seed (pattern_decode of
    what came back), error}. cancel() before the head shows it: no write; give_up_at(mono):
    no write after mono either; a write in flight is not cancelled."""

    DIRECT = True

    def __init__(self, kh, nqn, nsid, port, lba, data, poll_s=WRITE_POLL_S):
        threading.Thread.__init__(self, name='stale-read-write', daemon=True)
        self.kh = kh
        self.nqn = nqn
        self.nsid = int(nsid)
        self.port = int(port)
        self.lba = int(lba)
        self.data = data
        self.poll_s = poll_s
        self.deadline = None
        self.why = None
        self._cancel = threading.Event()
        self.out = {'seen': None, 'dev': None, 'issued': None, 'ended': None, 'done': None,
                    'ok': False, 'errno': None, 'error': None, 'read_back': None}

    def cancel(self, why='cancelled'):
        self.why = why
        self._cancel.set()

    def give_up_at(self, mono):
        self.deadline = mono

    def optimized_dev(self):
        """The head's device once its path through the port is optimized, else None."""
        h = self.kh.head(self.nqn, self.nsid)
        if h is None:
            return None
        for pth in h.get('paths') or ():
            if (str(pth.get('trsvcid')) == str(self.port)
                    and lhost.norm_ana(pth.get('ana_state')) == 'optimized'):
                return h.get('dev')
        return None

    def run(self):
        try:
            dev, last = None, None
            while dev is None:
                if self._cancel.is_set():
                    self.out['error'] = ('no write: %s before the host saw the new primary\'s '
                                         'path optimized' % self.why)
                    return
                if self.deadline is not None and time.monotonic() > self.deadline:
                    self.out['error'] = ('no write: the host did not see the new primary\'s '
                                         'path (port %d) optimized in time%s'
                                         % (self.port, ' (its last read of sysfs: %s)' % last
                                            if last else ''))
                    return
                try:
                    dev = self.optimized_dev()
                except Exception as e:  # noqa: BLE001 - sysfs read while paths change: again
                    dev, last = None, '%s: %s' % (type(e).__name__, e)
                if dev is None:
                    time.sleep(self.poll_s)
            self.out['seen'] = round(time.monotonic(), 6)
            self.out['dev'] = dev
            self._write(dev)
        except Exception as e:  # noqa: BLE001 - recorded: the part's problem
            self.out['error'] = '%s: %s' % (type(e).__name__, e)

    def _write(self, dev):
        n = len(self.data)
        off = self.lba * BLOCK
        fd = lhost.open_dev(dev, write=True, direct=self.DIRECT)
        buf = lhost.AlignedBuffer(n)
        try:
            buf.put(0, self.data)
            self.out['issued'] = round(time.monotonic(), 6)
            try:
                got = buf.pwrite(fd, n, off)
            except OSError as e:
                self.out['ended'] = round(time.monotonic(), 6)
                self.out['errno'] = e.errno
                self.out['error'] = 'write: %s' % (os.strerror(e.errno) if e.errno else e)
                return
            t = round(time.monotonic(), 6)
            self.out['ended'] = t
            if got != n:
                self.out['error'] = 'short write: %d of %d bytes' % (got, n)
                return
            self.out['done'] = t
            self.out['ok'] = True
            back_buf = lhost.AlignedBuffer(n)
            try:
                back = lhost.pread_exact(fd, back_buf, off, n)
                self.out['read_back'] = {'ok': back == self.data,
                                         'seed': loads.pattern_decode(back, self.lba)}
            except OSError as e:
                self.out['read_back'] = {'ok': False, 'error': 'read: %s' % e}
            finally:
                back_buf.close()
        finally:
            buf.close()
            os.close(fd)


# -- the steps -------------------------------------------------------------------------------------

def part_timers(w, p, kh=None):
    """The timer rule (failover.timer_problems and at_target_problems, as check_timers makes
    them) over pool p's own lease, leg deadline and hold, the lab's margin (LEASE_MARGIN_S: the
    rule is the system's, not part 1n's short lease), the CN agent's and the cases' suspends
    and the kernel host's IO timeout (sysfs; 30 s assumed without a kernel host). TestFail if it
    does not hold. The values."""
    hp = hostcheck.host_params() if kh is not None else None
    io_ms = (hp or {}).get('io_timeout_ms') or fo.IO_TIMEOUT_MS
    t = fo.timers_of(p.lease_ms, p.deadline_ms, p.hold_ms, LEASE_MARGIN_S,
                     (fo.RELEASE_DEADLINE_MS, fo.HOLD_DEADLINE_MS, fo.RESTACK_DEADLINE_MS)
                     + fo.WORKER_SUSPEND_MS, io_ms)
    probs = fo.timer_problems(t) + fo.at_target_problems(t)
    check(not probs, 'stale read, pool %s: timer rule: %s' % (p.name, '; '.join(probs)))
    return t


def host_on(kh, nqn, cnode, extra=(), timeout=HOST_WAIT_S):
    """The kernel host's paths of subsystem nqn: only the one through CN cnode's listener
    (another path disconnected and gone first; the connect, with extra, made if missing), its
    controller live. The controller's name."""
    def other(c):
        return (str(c.get('traddr')), str(c.get('trsvcid'))) != (str(cnode.addr),
                                                                   str(cnode.port))
    for c in kh.ctrls(nqn):
        if other(c):
            log('stale read: the kernel host\'s path %s to %s at %s:%s dropped (the write goes '
                'through %s only)', c.get('name'), nqn, c.get('traddr'), c.get('trsvcid'),
                cnode.name)
            kh.disconnect_ctrl(c['name'])
    common.wait_until(lambda: not [c for c in kh.ctrls(nqn) if other(c)], timeout, 0.2,
                      'the kernel host\'s other paths of %s to go' % nqn)
    name = kh.connect(nqn, cnode.addr, cnode.port, extra=list(extra))
    common.wait_until(lambda: (kh.ctrl_at(nqn, cnode.addr, cnode.port) or {}).get('state')
                      == 'live', timeout, 0.2, 'the kernel host\'s controller %s live' % name)
    return name


def stop_mirrors(w, p, name):
    """Part 3's fault: dnv_mirror_stop of every mirror of pool p on CN name by the test (actor
    test; no request of the protocol stops a mirror under a live gate), in the record's group
    order (the metadata group's first): [{mirror, start, end}] (monotonic)."""
    r = w.record
    cl = flows.clients(w, lrpc.TEST)(name)
    out = []
    for _s, g in r.groups(p):
        m = flows.mirror_name(w, p, g, name)
        t0 = time.monotonic()
        cl.dnv_mirror_stop(m)
        out.append({'mirror': m, 'start': round(t0, 6), 'end': round(time.monotonic(), 6)})
        log('stale read part 3: %s: mirror %s stopped in %.3f s (its concat, store and gate '
            'left)', name, m, out[-1]['end'] - t0)
    return out


def pending(row):
    return row.get('status') == 'pending'


def old_back(w, p, name, what):
    """CN name, cut from the lab, back as a standby of pool p: uncut, its syncups (the deposed
    teardown of its old stack first, which may leave a pending row, as at a handover to a CN
    that holds a stale stack; then the standby's host side). Its rows; restore then waits for
    its gates' release (the teardown's suspend ends at the release deadline)."""
    fo.uncut(w, name)
    rows = goagents.sync_cn(w, name)
    flows.check_rows(rows, '%s: %s back as a standby' % (what, name), pending)
    return rows


def _fault(w, nw):
    """The mono of the last fault event of the worker's timeline from entry nw on, or None."""
    return next((e['mono'] for e in reversed(faults.timeline(w)[nw:])
                 if e['event'] == 'fault'), None)


def margin_ms_of(w, p):
    """The margin (ms) the scripted worker gives pool p's primary (the pool's own, else the
    relay's)."""
    return int(getattr(p, 'margin_ms', None) or goagents.relay_of(w).margin_ms)


def _event(w, p, part, old, new, gate, ev):
    """The part's fault and promotion (the module's docstring), what they leave in ev: cut
    (the old primary is cut from the lab), res (the promotion's Result), stops and gate_after
    (part 3), timeline (the new primary's agent's events of the pool from the promotion on,
    with the worker's fence confirmations), lease_ms and margin_s (what the new primary was
    given)."""
    what = 'stale read part %s' % part
    mark = w.agent_mark(new)
    nw = len(faults.timeline(w))
    try:
        if part == '2':
            ev['res'] = fo.handover(w, p, new, what='%s: handover' % what)
            return
        fo.cut(w, old, p)
        ev['cut'] = True
        if part == '1n':
            neg = negative_timers(p.lease_ms)
            p.lease_ms = neg['lease_ms']
            p.margin_ms = neg['margin_ms']
            w.record.touch(p)
            log('%s: the new primary %s is given a lease of %d ms and a margin of %d ms (the '
                'old primary holds %d ms)', what, new, neg['lease_ms'], neg['margin_ms'],
                LONG_LEASE_MS)
        if part == '3':
            ev['stops'] = stop_mirrors(w, p, old)
            ev['gate_after'] = fo.gate_get(w, old, gate)
        ev['res'] = fo.takeover(w, p, new, kill=False, what='%s: takeover' % what,
                                checks=part != '1n', expect='skip' if part == '3' else 'wait')
    finally:
        ev['lease_ms'] = p.lease_ms
        ev['margin_s'] = margin_ms_of(w, p) / 1000.0
        ev['timeline'] = sorted(faults.agent_events(w, new, mark, sp=p.id)
                                + [e for e in faults.timeline(w)[nw:]
                                   if e.get('event') == 'fence_confirmed'],
                                key=lambda e: e['mono'])


def _clean_starts(w, p, new):
    """{mirror: clean_start} as the new primary reports its mirrors (failover.mirror_statuses),
    and the error text if they could not be read."""
    try:
        return {m: (st or {}).get('clean_start')
                for m, st in fo.mirror_statuses(w, p, new).items()}, None
    except Exception as e:  # noqa: BLE001 - recorded
        return {}, '%s: %s' % (type(e).__name__, e)


def _released(w, old, p, mark):
    """The mono of the old primary's agent's released event of pool p from its log's mark on
    (part 2)."""
    return next((e['mono'] for e in faults.agent_events(w, old, mark, sp=p.id)
                 if e.get('event') == 'released'), None)


def _write_reads(w, part, t0, write_done, reads):
    """Every read of the part in <case>/stale_read_part<part>.json; its file name (None if it
    could not be written)."""
    name = 'stale_read_part%s.json' % part
    try:
        with open(os.path.join(w.dir, name), 'w') as f:
            json.dump({'part': part, 'fault_mono': t0, 'write_done_mono': write_done,
                       'reads': reads}, f, indent=0)
    except OSError as e:
        log('stale read part %s: the reads could not be written: %s', part, e)
        return None
    return name


def run_part(w, pool, part, kh, lba, connect_extra=()):
    """One part of the hazard case over pool (the module's docstring): its record. kh: the
    kernel host (host.KernelHost); lba: block B of the pool's one volume, in a cluster nothing
    has written; connect_extra: the host's connect options (the kit's --nr-io-queues)."""
    check(part in PARTS, 'stale read: part %r (%s)' % (part, ', '.join(PARTS)))
    r = w.record
    p = r.pool(pool)
    nss = r.namespaces(p)
    check(len(nss) == 1, 'stale read: pool %s serves %d namespaces, want 1' % (p.name, len(nss)))
    ss, ns = nss[0]
    v = r.volume(p, ns.td)
    check(0 <= int(lba) < v.size // BLOCK, 'stale read: block %s outside volume %s (%d blocks)'
          % (lba, v.name, v.size // BLOCK))
    want = part_lease_ms(part)
    check(want is None or p.lease_ms == want, 'stale read part %s: pool %s has a lease of %d '
          'ms, the part wants %d ms (make the pool with part_lease_ms)'
          % (part, p.name, p.lease_ms, want or 0))
    old = flows.prim_name(w, p)
    new = fo.other_cn(w, p)
    timers = part_timers(w, p, kh)
    gate = fo.gate_name(w, p, ns, old)
    seed = checker.SEEDS.one()
    data = loads.pattern_block(int(lba), seed)
    cnode = r.cn(new)
    tail = tail_s(p.lease_ms)
    log('stale read part %s (%s): pool %s, old primary %s, new %s, block %d (seed %d), lease '
        '%d ms, the reads go on %.1f s after the write', part, WHAT[part], p.name, old, new,
        int(lba), seed, p.lease_ms, tail)
    host_on(kh, ss.nqn, cnode, connect_extra)
    nw = len(faults.timeline(w))
    m_old = w.agent_mark(old)
    reads = OldReads(lambda: w.client(old, actor=lrpc.TEST), gate, int(lba))
    writer = HostWrite(kh, ss.nqn, ns.idx, cnode.port, int(lba), data)
    ev = {}
    reads.start()
    try:
        if not reads.wait_answers(READS_BEFORE, READS_BEFORE_S):
            log('stale read part %s: only %d read(s) through %s ended in %.0f s before '
                'the fault', part, len(reads.snapshot()), old, READS_BEFORE_S)
        writer.start()
        try:
            _event(w, p, part, old, new, gate, ev)
        except Exception as e:  # noqa: BLE001 - the part's problem; reads still collected
            ev['error'] = '%s: %s' % (type(e).__name__, e)
            log('stale read part %s: the promotion failed: %s', part, ev['error'])
            writer.cancel('the promotion failed')
        else:
            writer.give_up_at(time.monotonic() + HOST_OPTIMIZED_S)
        writer.join(HOST_OPTIMIZED_S + WRITE_IO_S)
    finally:
        writer.cancel('the part ended')
        done = writer.out.get('done')
        reads.stop_at((done if done is not None else time.monotonic()) + tail)
        reads.join(tail + READ_TIMEOUT_MS / 1000.0 + JOIN_SLACK_S)
        if reads.is_alive():
            reads.halt()
            reads.join(JOIN_SLACK_S)
    wout = dict(writer.out)
    if writer.is_alive():
        wout['error'] = wout.get('error') or ('the write did not return within %.0f s'
                                              % (HOST_OPTIMIZED_S + WRITE_IO_S))
    rl = reads.snapshot()
    t0 = _fault(w, nw)
    base = t0 if t0 is not None else (rl[0]['start'] if rl else time.monotonic())
    p = r.pool(p.name)
    term = p.term
    tl = ev.get('timeline') or []
    lease = lease_event(tl, term)
    optimized, fence = promotion_times(tl, term)
    clean, clean_err = _clean_starts(w, p, new)
    switch = None
    if part == '2':
        switch = _released(w, old, p, m_old)
    elif part == '3' and ev.get('stops'):
        switch = ev['stops'][-1]['end']
    write = {'ok': wout['ok'], 'done': wout['done'], 'error': wout['error']}
    violations, problems = judge(part, rl, t0, write, wout.get('read_back'), lease, clean,
                                 switch, ev.get('gate_after') if part == '3' else None)
    if ev.get('error'):
        problems.insert(0, 'the promotion: %s' % ev['error'])
    if clean_err:
        problems.append('the new primary\'s mirrors could not be read: %s' % clean_err)
    if reads.closed is not True:
        problems.append('dnvtest\'s descriptor of %s on %s was not closed: %s'
                        % (gate, old, reads.closed))
    res = ev.get('res') or {}
    lz = last_zeros(rl)
    rec = {'part': part, 'what': WHAT[part], 'pool': p.name, 'old': old, 'new': new,
           'term': term, 'lease_ms': want or p.lease_ms, 'deadline_ms': p.deadline_ms,
           'new_lease_ms': ev.get('lease_ms'),
           'margin_s': ev.get('margin_s'), 'timers': timers, 'lba': int(lba), 'seed': seed,
           'gate': gate, 'fault_mono': t0, 'switch': SWITCH.get(part),
           'times': {'fence': rel(fence, base), 'switch': rel(switch, base),
                     'optimized': rel(optimized, base),
                     'host_optimized': rel(wout['seen'], base),
                     'write_issued': rel(wout['issued'], base),
                     'write_done': rel(wout['done'], base),
                     'last_zeros': rel(lz['end'], base) if lz is not None else None,
                     'reads_end': rel(rl[-1]['end'], base) if rl else None},
           'write': {k: wout.get(k) for k in ('ok', 'dev', 'errno', 'error')},
           'read_back': wout.get('read_back'), 'lease': lease, 'clean_start': clean,
           'promotion': {'total_s': res.get('total_s'), 'lease_wait_s': res.get('lease_wait_s'),
                         'release_s': res.get('release_s'),
                         'steps': (res.get('timing') or {}).get('steps'),
                         'error': ev.get('error')},
           'reads': summary(rl, base, wout['done']),
           'around': {'last_zeros': around(rl, lz['start'] if lz is not None else None, base),
                      'write_done': around(rl, wout['done'], base)},
           'violations': len(violations),
           'violation_reads': [compact(x, base) for x in violations[:VIOLATIONS_KEPT]],
           'reads_file': _write_reads(w, part, t0, wout['done'], rl)}
    if part == '3':
        rec['stops'] = [{'mirror': x['mirror'], 'start_s': rel(x['start'], base),
                         'end_s': rel(x['end'], base)} for x in ev.get('stops') or ()]
        ga = ev.get('gate_after') or {}
        rec['gate_after_stops'] = {k: ga.get(k) for k in GATE_AFTER_KEYS}
    rec['problems'] = problems
    rec['holds'] = not problems
    rec['line'] = part_line(rec)
    log('%s', rec['line'])
    rec['after'] = restore(w, p, part, old, new, ev)
    sound = rec['after'].get('pool_sound') or []
    if sound:
        rec['problems'] = problems + ['after the part, the pool is not sound: %s' % x
                                      for x in sound]
        rec['holds'] = False
        log('stale read part %s: after the part the pool is not sound: %s', part,
            '; '.join(sound))
    return rec


def restore(w, p, part, old, new, ev):
    """After a part: the new primary's syncup, the old primary back as a standby if it was cut
    (old_back), every gate of the pool on it released, the out legs back (failover.legs_back:
    the primary's agent re-adds them) and the resync over; {legs, resync_s, pool_sound
    (status.pool_sound's problems), s}."""
    t0 = time.monotonic()
    what = 'stale read part %s' % part
    flows.check_rows(goagents.sync_cn(w, new), '%s: %s' % (what, new), pending)
    if ev.get('cut'):
        old_back(w, p, old, what)
    fo.watch(w, [], fo.gates_released(w, old, p))
    back = fo.legs_back(w, p)
    resync_s = fo.wait_resync(w, p)
    return {'legs': {k: back.get(k) for k in ('out_legs', 'filling', 's')},
            'resync_s': resync_s, 'pool_sound': list(lstatus.pool_sound(w, p)),
            's': round(time.monotonic() - t0, 3)}
