#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Run the module mutants against the VM tests that should catch them.

Like the model's mutants (mirror/design/model/README.md): each mutant is a
dnv_tgt whose module breaks exactly one rule of the design, built on the
build host with `make mutants` as build/mutants/dnv_tgt_<name> from the
`#ifdef DNV_MUTANT_<NAME>` blocks in mirror/module/*.c (a dnv stage carries
them as dnv/build/mutants/; DNV_MUTANTS_DIR overrides the folder). For each
mutant this script runs its catcher tests (test_module.py / test_nvmf.py
--only <test> --binary <mutant>), one fresh suite process per run:

  CAUGHT   at least one run of a catcher failed (or timed out: the test
           cannot finish against the mutant)
  MISSED   every run of every catcher passed: the tests cannot tell this
           broken mirror from the real one
  ERROR    no catcher failed, and some run could not be judged (the suite
           crashed or wrote no result)

A mutant may be marked expected-equivalent (its `equivalent` reason, shown
by --list): the rule it breaks changes nothing observable in this
implementation, so MISSED is the expected verdict. Its catchers still run.

With --repeat K a mutant counts as caught if any repetition of any catcher
fails; once caught, no further repetition runs (unless --all-runs). With
--baseline each catcher test first runs once against build/bin/dnv_tgt
(DNV_TGT); a catch by a test that failed its baseline is marked suspect.

Results: <results>/mutants_<timestamp>/summary.json (rewritten after every
run; <results> is DNV_RESULTS_DIR, default results/vm under the dnv root;
binary and run folder paths in it are relative to the stage when inside it),
one folder per run with the suite's own results and logs
(<mutant>/<suite>.<test>.r<k>/, suite.out = the suite's output), and a table
at the end. The "expected" column is a prediction from reading the code, not
a VM result. Exit status 0 only if every mutant run was CAUGHT, or MISSED
and marked expected-equivalent.

Runs ON THE VM as root (re-executes itself with sudo), like the suites:
    python3 -B run_mutants.py --list
    python3 -B run_mutants.py [--only NAME[,NAME...]] [--repeat K] [--baseline]
    python3 -B run_mutants.py --only early_ack --repeat 5 --nvmf-args "--lease-ms 5000"
"""

import sys
sys.dont_write_bytecode = True

import argparse
import datetime
import json
import os
import shlex
import signal
import subprocess
import threading
import time

import common
import spdk_proc

SUITES = {'module': 'test_module.py', 'nvmf': 'test_nvmf.py'}


class Mutant:
    def __init__(self, name, rule, catchers, expected, added=(), equivalent=None):
        self.name = name
        self.define = 'DNV_MUTANT_' + name.upper()
        self.rule = rule
        # (suite, test) pairs; `added` lists those not in the task's catcher
        # list, chosen from reading the tests (--listed-only skips them).
        self.catchers = list(catchers)
        self.added = set(added)
        self.expected = expected
        # Why the mutant is expected to be equivalent (no test can catch it,
        # since the broken rule changes nothing in this implementation), or
        # None. Its catchers still run; a MISSED verdict does not fail the run.
        self.equivalent = equivalent

    @property
    def binary(self):
        return os.path.join(spdk_proc.MUTANTS_DIR, 'dnv_tgt_' + self.name)


# Order and names match DNV_MUTANTS_ALL in the top Makefile.
MUTANTS = [
    Mutant('no_equalize',
           'DESIGN 8.3: a read of an unverified region parks until the region is equalized',
           [('nvmf', 'primary_crash'), ('module', 'unclean_start')],
           'CAUGHT: unclean_start reads region 50 (legs differ, unverified) and compares the legs; '
           'primary_crash requires every load region to be equalized by the first verify'),
    Mutant('early_ack',
           'DESIGN 5.2 step 7: a write that failed on some healthy legs is acknowledged only once '
           'their exclusion superblock is durable',
           [('module', 'ack_waits_for_exclusion'), ('module', 'write_failure_one_leg'),
            ('nvmf', 'deposed_primary')],
           'CAUGHT by ack_waits_for_exclusion: the surviving leg is a delay bdev (400 ms per write), '
           'so the real mirror completes the failed write after the data write and then the '
           'exclusion superblock write to that leg (>= 800 ms; the failure is reported only once '
           'every leg IO of the piece ended), the mutant after the data write alone (about 400 ms; '
           'the test asks >= 720 ms). MISSED by write_failure_one_leg (its superblock read comes at '
           'least one RPC poll, milliseconds, after the ack; malloc legs make the exclusion durable '
           'within microseconds: INTEGRATION_NOTES "Known limits"); deposed_primary may catch it '
           '(timing): writes acked on dn2 alone between the two fences are lost when p2 '
           'equalizes from slot 0',
           added=[('nvmf', 'deposed_primary')]),
    Mutant('no_anchor',
           'DESIGN 6.4: the anchor rule (an add superblock that fails on all of H never '
           'promotes the joining leg alone)',
           [('module', 'anchor_rule')],
           'CAUGHT: anchor_rule sees the returning leg healthy and a superblock naming it the '
           'only healthy leg'),
    Mutant('start_retry',
           'DESIGN 7.2 step 7: a start whose superblock fails on a leg fails (never retried '
           'with fewer legs)',
           [('module', 'start_superblock_failure')],
           'CAUGHT: the start succeeds instead of being refused'),
    Mutant('any_start',
           'DESIGN 7.2 step 4: the start rule (every healthy leg of S must be given)',
           [('nvmf', 'takeover_dn_down'), ('module', 'refused_and_forced_start')],
           'CAUGHT: the start with a healthy leg missing succeeds instead of being refused'),
    Mutant('no_todo_mark',
           'DESIGN 5.2 step 4: writes mark their region in the todo bitmap of every out leg',
           [('module', 'readd_with_map'), ('module', 'load_with_faults')],
           'CAUGHT: readd_with_map counts the missed regions (0 instead of 8); load_with_faults '
           'compares the legs after its catch-ups'),
    Mutant('no_epoch_drain',
           'DESIGN 9.2 step 2: a fill waits for the epoch drain after publishing the filling bit',
           [('module', 'load_with_faults')],
           'MISSED: expected-equivalent (reason below); load_with_faults still runs as a check that '
           'the mutant breaks nothing else',
           equivalent='the fill\'s per-region COPY barrier drains every in-flight write of the region '
           'before it is copied, and the todo bitmap is published before the filling bit, so removing '
           'the epoch drain does not change what a promoted leg holds in this implementation'),
    Mutant('no_freeze_guard',
           'DESIGN 11.3: a frozen mirror writes nothing (leg write guard) and fails parked IO '
           'at once',
           [('module', 'freeze'), ('module', 'lease_loss'), ('nvmf', 'deposed_primary')],
           'MISSED by freeze and lease_loss: nothing is parked at their freezes, and the '
           'superblock writer, new host IO and parked-write retries refuse a frozen mirror '
           'before they reach the leg guard; deposed_primary may catch it: p1\'s partly failed '
           'writes are parked on the stuck exclusion when the lease freezes it, never complete, '
           'and hold its shutdown',
           added=[('nvmf', 'deposed_primary')]),
    Mutant('no_exclude_sb',
           'DESIGN 9.1 step 3, 6.3: a failed leg is excluded by a durable superblock before the '
           'writes that failed on it complete',
           [('module', 'write_failure_one_leg'), ('module', 'superblock_targets')],
           'CAUGHT: the superblocks read from the legs still name the failed leg healthy'),
    Mutant('equalize_no_todo',
           'DESIGN_ISSUES 1(a), 13: equalizing a region marks it in the todo of every '
           'non-healthy leg that has one',
           [('module', 'equalize_marks_out_leg'), ('module', 'unclean_start'),
            ('module', 'superblock_targets'), ('module', 'orderly_stop_clean_start')],
           'CAUGHT by equalize_marks_out_leg: after an unclean start it fails leg B (empty known '
           'missed map) while region R, where B differs, is unverified, and reads R, which '
           'equalizes it from A alone; the mutant does not set R in B\'s todo (its missed map stays '
           'empty), so the catch-up leaves B\'s old data in R. The other catchers MISSED it: none '
           'fails a leg that differs in a still unverified region and then re-adds it with a '
           'catch-up (unclean_start fails the source, whose data equals the other healthy leg)',
           added=[('module', 'orderly_stop_clean_start')]),
    Mutant('tombstone_first',
           'DESIGN_ISSUES 11: the removed leg gets its own "removed" copy only after the remove '
           'superblock is durable on H - X',
           [('module', 'remove'), ('module', 'superblock_targets')],
           'CAUGHT by superblock_targets (step f holds the remove superblock on one leg and '
           'checks the removed leg meanwhile); remove only checks the final superblocks'),
]
BY_NAME = dict((mu.name, mu) for mu in MUTANTS)


def log(msg, *args):
    if args:
        msg = msg % args
    print('[%s] %s' % (time.strftime('%H:%M:%S'), msg), flush=True)


# ---------------------------------------------------------------------------
# One run of one catcher test in a fresh suite process
# ---------------------------------------------------------------------------

class Runner:
    def __init__(self, args):
        self.args = args
        self.extra = {'module': shlex.split(args.module_args or ''),
                      'nvmf': shlex.split(args.nvmf_args or '')}
        self.child = None

    def run(self, suite, test, binary, rdir):
        """Run `suite --only test` against binary in rdir; return a result dict."""
        os.makedirs(rdir, exist_ok=True)
        cmd = [sys.executable, '-B', os.path.join(common.HARNESS_DIR, SUITES[suite]),
               '--only', test, '--repeat', '1', '--run-dir', rdir, '--binary', binary] + self.extra[suite]
        env = dict(os.environ)
        env['PYTHONDONTWRITEBYTECODE'] = '1'
        out_path = os.path.join(rdir, 'suite.out')
        t0 = time.monotonic()
        timed_out = False
        with open(out_path, 'w', buffering=1) as out:
            out.write('$ %s\n' % ' '.join(shlex.quote(c) for c in cmd))
            # Its own session: a timeout can stop the suite without stopping us.
            self.child = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                          stdin=subprocess.DEVNULL, env=env, cwd=common.HARNESS_DIR,
                                          start_new_session=True, universal_newlines=True,
                                          errors='replace')
            reader = threading.Thread(target=self._pump, args=(self.child, out), daemon=True)
            reader.start()
            try:
                rc = self.child.wait(timeout=self.args.timeout)
            except subprocess.TimeoutExpired:
                timed_out = True
                log('  %s.%s did not finish within %d s: stopping it', suite, test, self.args.timeout)
                rc = self.stop_child()
            reader.join(10)
        self.child = None
        seconds = time.monotonic() - t0
        row = self._result_row(rdir, suite, test)
        res = {'suite': suite, 'test': test, 'seconds': round(seconds, 1), 'rc': rc,
               'run_dir': common.display_path(rdir), 'reason': ''}
        if timed_out:
            res['result'] = 'TIMEOUT'
            res['reason'] = 'no result within %d s (%s)' % (
                self.args.timeout, row['reason'] if row and row.get('reason') else 'stopped')
        elif row is not None and row.get('result') == 'FAIL':
            res['result'] = 'FAIL'
            res['reason'] = row.get('reason', '')
        elif row is not None and row.get('result') == 'PASS' and rc == 0:
            res['result'] = 'PASS'
        else:
            res['result'] = 'ERROR'
            res['reason'] = ('suite exited with %s and wrote %s; see %s'
                             % (rc, 'result %r' % row.get('result') if row else 'no result', out_path))
        return res

    def _pump(self, child, out):
        for line in child.stdout:
            out.write(line)
            if self.args.verbose or line.startswith('RESULT '):
                print('    ' + line.rstrip('\n'), flush=True)

    @staticmethod
    def _result_row(rdir, suite, test):
        path = os.path.join(rdir, '%s_results.json' % suite)
        try:
            with open(path) as f:
                rows = json.load(f)
        except (OSError, ValueError):
            return None
        rows = [r for r in rows if r.get('test') == test]
        if not rows:
            return None
        bad = [r for r in rows if r.get('result') != 'PASS']
        return bad[0] if bad else rows[-1]

    def stop_child(self):
        """SIGINT (the suite records 'interrupted' and stops its processes), then SIGKILL;
        then kill leftover dnv_tgt processes (they run in sessions of their own)."""
        child = self.child
        if child is None:
            return None
        rc = child.poll()
        if rc is None:
            for sig, wait in ((signal.SIGINT, 120), (signal.SIGKILL, 15)):
                try:
                    os.killpg(child.pid, sig)
                except OSError:
                    pass
                try:
                    rc = child.wait(timeout=wait)
                    break
                except subprocess.TimeoutExpired:
                    pass
        spdk_proc.cleanup_stale()
        return rc


# ---------------------------------------------------------------------------
# Summary
# ---------------------------------------------------------------------------

def tag(r):
    return {'PASS': 'pass', 'FAIL': 'FAIL', 'TIMEOUT': 'TIMEOUT', 'ERROR': 'error'}.get(r['result'], '?')


def verdict(runs):
    if any(r['result'] in ('FAIL', 'TIMEOUT') for r in runs):
        return 'CAUGHT'
    if runs and all(r['result'] == 'PASS' for r in runs):
        return 'MISSED'
    return 'ERROR'


def mutant_record(mu, catchers, runs, baseline):
    caught_by = sorted(set('%s.%s' % (r['suite'], r['test']) for r in runs
                           if r['result'] in ('FAIL', 'TIMEOUT')))
    suspect = sorted(k for k in caught_by if baseline is not None and
                     baseline.get(k, {}).get('result') not in (None, 'PASS'))
    return {'name': mu.name, 'define': mu.define, 'binary': common.display_path(mu.binary),
            'rule': mu.rule,
            'catchers': ['%s.%s' % c for c in catchers],
            'added_catchers': ['%s.%s' % c for c in catchers if c in mu.added],
            'expected': mu.expected, 'equivalent': mu.equivalent,
            'verdict': verdict(runs) if runs else 'NOT RUN',
            'caught_by': caught_by, 'suspect': suspect, 'runs': runs}


def record_ok(rec):
    """The run is fine for this mutant: caught, or missed as its expected equivalence says."""
    return rec['verdict'] == 'CAUGHT' or (rec['verdict'] == 'MISSED' and bool(rec.get('equivalent')))


def write_summary(path, info, records, baseline):
    doc = dict(info)
    doc['updated'] = datetime.datetime.now().isoformat(timespec='seconds')
    doc['baseline'] = baseline
    doc['mutants'] = records
    doc['counts'] = dict((v, sum(1 for r in records if r['verdict'] == v))
                         for v in ('CAUGHT', 'MISSED', 'ERROR', 'NOT RUN'))
    doc['counts']['MISSED_EXPECTED_EQUIVALENT'] = sum(1 for r in records if r['verdict'] == 'MISSED'
                                                      and r.get('equivalent'))
    with open(path + '.tmp', 'w') as f:
        json.dump(doc, f, indent=1)
    os.replace(path + '.tmp', path)


def print_table(records, baseline):
    print('')
    if baseline is not None:
        print('baseline (build/bin/dnv_tgt): %s' % ', '.join(
            '%s %s' % (k, v['result']) for k, v in sorted(baseline.items())))
        print('')
    w = max([len(r['name']) for r in records] + [6])
    print('%-*s  %-7s  %s' % (w, 'mutant', 'verdict', 'runs (r<k>: result)'))
    print('%s  %s  %s' % ('-' * w, '-' * 7, '-' * 60))
    for rec in records:
        runs = ' '.join('%s.%s/r%d:%s' % (r['suite'], r['test'], r['rep'], tag(r)) for r in rec['runs'])
        extra = ''
        if rec['suspect']:
            extra = '  [suspect: %s failed its baseline]' % ', '.join(rec['suspect'])
        if rec.get('equivalent'):
            extra += '  [expected equivalent]'
        print('%-*s  %-7s  %s%s' % (w, rec['name'], rec['verdict'], runs or '-', extra))
    print('')
    for rec in records:
        print('%s: %s%s' % (rec['name'], rec['verdict'],
                            ' (expected equivalent)' if rec.get('equivalent') else ''))
        print('    rule:     %s' % rec['rule'])
        print('    expected: %s' % rec['expected'])
        if rec.get('equivalent'):
            print('    equivalent because: %s' % rec['equivalent'])
        for r in rec['runs']:
            if r['result'] != 'PASS':
                reason = r['reason'] if len(r['reason']) <= 300 else r['reason'][:297] + '...'
                print('    %s.%s r%d %s: %s' % (r['suite'], r['test'], r['rep'], r['result'], reason))
    n = dict((v, sum(1 for r in records if r['verdict'] == v)) for v in ('CAUGHT', 'MISSED', 'ERROR'))
    neq = sum(1 for r in records if r['verdict'] == 'MISSED' and r.get('equivalent'))
    print('\n%d caught, %d missed (%d of them expected equivalent), %d error, %d mutants'
          % (n['CAUGHT'], n['MISSED'], neq, n['ERROR'], len(records)))


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------

def select(only):
    if not only:
        return list(MUTANTS)
    want = [t.strip() for t in only.split(',') if t.strip()]
    unknown = [t for t in want if t.lower() not in BY_NAME]
    if unknown:
        raise SystemExit('unknown mutant(s) %s; have: %s' % (', '.join(unknown), ', '.join(BY_NAME)))
    return [BY_NAME[t.lower()] for t in want]


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument('--only', help='comma-separated mutant names (default: all)')
    ap.add_argument('--repeat', type=int, default=1, help='repetitions of every catcher (default 1)')
    ap.add_argument('--all-runs', action='store_true',
                    help='run every repetition even after the mutant was caught')
    ap.add_argument('--listed-only', action='store_true',
                    help="skip the catchers added beyond the task's list (marked + in --list)")
    ap.add_argument('--baseline', action='store_true',
                    help='first run each catcher test once against build/bin/dnv_tgt')
    ap.add_argument('--timeout', type=int, default=2400, help='seconds per suite run (default 2400)')
    ap.add_argument('--module-args', default='', help='extra arguments for test_module.py')
    ap.add_argument('--nvmf-args', default='', help='extra arguments for test_nvmf.py')
    ap.add_argument('--run-dir', help='results folder (default <results>/mutants_<timestamp>, <results> = '
                    'DNV_RESULTS_DIR or results/vm under the dnv root)')
    ap.add_argument('--verbose', action='store_true', help="echo the suites' whole output")
    ap.add_argument('--list', action='store_true', help='list the mutants and their catchers')
    args = ap.parse_args()
    sel = select(args.only)
    if args.repeat < 1:
        raise SystemExit('--repeat must be at least 1')

    def catchers_of(mu):
        return [c for c in mu.catchers if not (args.listed_only and c in mu.added)]

    if args.list:
        for mu in sel:
            print('%-17s %s' % (mu.name, mu.define))
            print('    rule:     %s' % mu.rule)
            print('    catchers: %s' % ', '.join('%s.%s%s' % (c[0], c[1], '+' if c in mu.added else '')
                                                 for c in catchers_of(mu)))
            print('    expected: %s' % mu.expected)
            if mu.equivalent:
                print('    equivalent because: %s' % mu.equivalent)
        print('\n+ = added from reading the tests (not in the task\'s catcher list); --listed-only skips them')
        return 0

    common.ensure_root()
    missing = [mu.binary for mu in sel if not os.access(mu.binary, os.X_OK)]
    if missing:
        raise SystemExit('missing mutant binaries (build them on the build host with "make mutants" and '
                         'deploy a dnv stage, or set DNV_MUTANTS_DIR: mirror/test/harness/README.md):\n  '
                         + '\n  '.join(missing))
    if args.baseline and not os.access(spdk_proc.DEFAULT_BIN, os.X_OK):
        raise SystemExit('--baseline needs %s' % spdk_proc.DEFAULT_BIN)

    ts = datetime.datetime.now().strftime('%Y%m%d-%H%M%S')
    root = os.path.abspath(args.run_dir or os.path.join(common.RESULTS_ROOT, 'mutants_' + ts))
    os.makedirs(root, exist_ok=True)
    summary_path = os.path.join(root, 'summary.json')
    info = {'started': datetime.datetime.now().isoformat(timespec='seconds'),
            'kernel': os.uname().release, 'source': common.SOURCE,
            'run_dir': common.display_path(root), 'repeat': args.repeat, 'all_runs': args.all_runs,
            'listed_only': args.listed_only, 'module_args': args.module_args,
            'nvmf_args': args.nvmf_args, 'timeout_s': args.timeout,
            'binaries': dict((mu.name, time.strftime('%Y-%m-%d %H:%M:%S',
                                                     time.localtime(os.path.getmtime(mu.binary))))
                             for mu in sel)}
    runner = Runner(args)
    records = [mutant_record(mu, catchers_of(mu), [], None) for mu in sel]
    baseline = None
    log('mutants %s, repeat %d, results in %s', [mu.name for mu in sel], args.repeat, root)
    spdk_proc.cleanup_stale()
    try:
        if args.baseline:
            baseline = {}
            tests = []
            for mu in sel:
                for c in catchers_of(mu):
                    if c not in tests:
                        tests.append(c)
            for suite, test in tests:
                key = '%s.%s' % (suite, test)
                log('baseline %s against %s', key, spdk_proc.DEFAULT_BIN)
                r = runner.run(suite, test, spdk_proc.DEFAULT_BIN,
                               os.path.join(root, 'baseline', '%s.%s' % (suite, test)))
                baseline[key] = {'result': r['result'], 'seconds': r['seconds'], 'reason': r['reason'],
                                 'run_dir': r['run_dir']}
                log('baseline %s: %s (%.0f s)', key, r['result'], r['seconds'])
                write_summary(summary_path, info, records, baseline)
        for i, mu in enumerate(sel):
            runs = []
            cats = catchers_of(mu)
            log('=== mutant %s (%s): %s', mu.name, mu.define, ', '.join('%s.%s' % c for c in cats))
            for rep in range(1, args.repeat + 1):
                for suite, test in cats:
                    rdir = os.path.join(root, mu.name, '%s.%s.r%d' % (suite, test, rep))
                    r = runner.run(suite, test, mu.binary, rdir)
                    r['rep'] = rep
                    r['added'] = (suite, test) in mu.added
                    runs.append(r)
                    log('  %s %s.%s r%d: %s (%.0f s)%s', mu.name, suite, test, rep, r['result'],
                        r['seconds'], (': ' + r['reason'][:200]) if r['reason'] else '')
                    records[i] = mutant_record(mu, cats, runs, baseline)
                    write_summary(summary_path, info, records, baseline)
                if records[i]['verdict'] == 'CAUGHT' and not args.all_runs:
                    break
            log('mutant %s: %s%s', mu.name, records[i]['verdict'],
                (' by ' + ', '.join(records[i]['caught_by'])) if records[i]['caught_by'] else '')
    except KeyboardInterrupt:
        log('interrupted')
        runner.stop_child()
    finally:
        info['finished'] = datetime.datetime.now().isoformat(timespec='seconds')
        write_summary(summary_path, info, records, baseline)
        print_table(records, baseline)
        print('\nsummary: %s' % summary_path)
        common.chown_tree(root)
    return 0 if records and all(record_ok(r) for r in records) else 1


if __name__ == '__main__':
    sys.exit(main())
