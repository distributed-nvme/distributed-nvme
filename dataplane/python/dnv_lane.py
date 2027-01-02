# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Runner of the lane tests of dnv's bdev modules besides the mirror, and of the lab.

A suite is one Python file. It puts this folder on sys.path, makes a Suite, declares its cases in
order and calls main():

    import os
    import sys
    sys.dont_write_bytecode = True
    sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..',
                                    'python'))
    import dnv_lane                       # noqa: E402
    from dnv_lane import check, log       # noqa: E402

    S = dnv_lane.Suite('concat', __doc__)

    @S.case('create_status')
    def create_status(ctx):               # its docstring is the case's description (--list)
        c = ctx.start('mod')              # one dnv_tgt with the lane layout's cores and memory
        ...
        check(cond, 'what went wrong')

    if __name__ == '__main__':
        sys.exit(S.main())

Reused unchanged from the mirror harness (mirror/test/harness/): common.py, for the marker guard
and root (ensure_root refuses to run without /etc/dnv-test-vm and re-executes under sudo), the
repository and stage layouts with their DNV_* overrides, the log, waits, and Results
(<run_dir>/<suite>_results.json, which run_mutants.py reads); spdk_proc.py, for the dnv_tgt
processes (core mask, hugepage memory, --wait-for-rpc, --huge-unlink, --no-pci, a log file each,
the sanitizer scan, --binary for a mutant). Added here:

- the arguments of every suite: --only NAME[,NAME...] --repeat K --run-dir DIR --binary FILE
  --log-flag FLAG --stop-on-fail --list (a suite adds its own with Suite.main(extra_args=fn));
- one context per case and repetition (its own folder and processes); after the case every
  process is stopped, and an unexpected exit (also one before a restart), a sanitizer report or
  a failed assert() fails the case (spdk_proc.stop_all; a planned kill -9 or SIGSTOP of a process
  that is not running fails it at once);
- at the end one line per selected case, in declaration order,
      DNV-RESULT <suite>.<case> PASS|FAIL reps=<K> failed=<n>
  (PASS only if every repetition ran and passed; scripts/vm-run.sh compares these lines with the
  recorded cases), then the table, also written to <run_dir>/summary.txt.

Exit status: 0 when every selected case passed, 1 otherwise, 2 on wrong arguments.
"""

import sys
sys.dont_write_bytecode = True

import argparse
import contextlib
import os

_PYTHON_DIR = os.path.dirname(os.path.abspath(__file__))
# <root>/python and <root>/mirror/test/harness, in the repository and in a stage (<stage>/dnv/...)
HARNESS_DIR = os.path.join(os.path.dirname(_PYTHON_DIR), 'mirror', 'test', 'harness')
if HARNESS_DIR not in sys.path:
    sys.path.insert(0, HARNESS_DIR)

import common  # noqa: E402
import spdk_proc  # noqa: E402
from common import MiB, TestFail, check, log, wait_until  # noqa: E402,F401

# The lane's layout (8 vCPUs, 4096 x 2 MiB hugepages): process name -> (core mask, hugepage MB,
# NVMe/TCP port). A module suite runs one process, "mod", with the mirror's module tests' cores
# and memory. The other names are the lab's processes (two CNs, three DNs and a host-side load
# process, 5120 MB in all), which the lab starts from its own layout (lab/dnvlab/world.py,
# LAYOUT); core 7 ("host") is left to host tools.
LAYOUT = {
    'mod': ('0x3', 1536, 4420),
    'cn_a': ('0x3', 1024, 4420),
    'cn_b': ('0xc', 1024, 4430),
    'dn1': ('0x10', 768, 4421),
    'dn2': ('0x20', 768, 4422),
    'dn3': ('0x40', 768, 4423),
    'host': ('0x80', 768, None),
}
LOCALHOST = '127.0.0.1'


def bsinspect_path():
    """The fork's bsinspect.py (a stage carries the fork's test/lvol/dnv/ at its root)."""
    if common.STAGE_DIR:
        return os.path.join(common.STAGE_DIR, 'test', 'lvol', 'dnv', 'bsinspect.py')
    return os.path.join(common.DNV_ROOT, 'blobstore', 'spdk', 'test', 'lvol', 'dnv', 'bsinspect.py')


class Ctx:
    """The world of one case and repetition: its folder and its dnv_tgt processes."""

    def __init__(self, suite, tdir, args):
        self.suite = suite
        self.tdir = tdir
        self.args = args
        self.procs = {}

    def start(self, name, dn=False, auto_examine=False, cores=None, mem_mb=None, extra_args=()):
        """Start (or restart) dnv_tgt `name` (socket /var/tmp/dnv_<name>.sock, log
        <tdir>/<name>.log) with the layout's core mask and memory unless given, finish its
        start-up (auto-examine off; a DN with dup_host_policy restrict_per_listener) and
        return its RPC client."""
        p = self.procs.get(name)
        if p is None:
            lc, lm, _ = LAYOUT.get(name, LAYOUT['mod'])
            p = spdk_proc.SpdkProc(name, cores=cores or lc, mem_mb=mem_mb or lm, wait_for_rpc=True,
                                   log_dir=self.tdir, log_flags=self.args.log_flag,
                                   extra_args=extra_args)
            self.procs[name] = p
        p.start()
        c = p.client()
        spdk_proc.init_framework(c, nvmf_restrict=dn, auto_examine=auto_examine)
        return c

    def proc(self, name):
        return self.procs[name]

    @staticmethod
    def port(name):
        return LAYOUT[name][2]

    def close(self):
        """Stop every process; return the problems found (unexpected exits, sanitizer reports)."""
        return spdk_proc.stop_all(list(self.procs.values()))


class _Stop(Exception):
    pass


class Suite:
    """The cases of one lane suite, in declaration order."""

    def __init__(self, name, doc=None):
        self.name = name
        self.doc = doc or ''
        self.cases = []

    def case(self, name):
        """Decorator: declare a case (lower case letters, digits and '_'; unique in the suite)."""
        def deco(fn):
            if not name or name != name.lower() or not name.replace('_', '').isalnum():
                raise ValueError('bad case name %r' % name)
            if any(n == name for n, _ in self.cases):
                raise ValueError('case %r declared twice' % name)
            self.cases.append((name, fn))
            return fn
        return deco

    def select(self, only):
        if not only:
            return list(self.cases)
        want = [t.strip() for t in only.split(',') if t.strip()]
        known = [n for n, _ in self.cases]
        unknown = [t for t in want if t not in known]
        if unknown:
            sys.stderr.write('no case %s in %s (have: %s)\n' % (', '.join(unknown), self.name,
                                                               ', '.join(known)))
            sys.exit(2)
        return [(n, fn) for n, fn in self.cases if n in want]

    def _run_case(self, fn, tdir, args):
        ctx = Ctx(self.name, tdir, args)
        try:
            fn(ctx)
        except BaseException:
            problems = ctx.close()
            if problems:
                log('process problems after the failure: %s', '; '.join(problems[:10]))
            raise
        problems = ctx.close()
        check(not problems, 'process problems: %s' % '; '.join(problems[:5]))

    def report(self, sel, results, run_dir, reps):
        """Print the DNV-RESULT lines and the table; return True if every case passed."""
        lines = []
        for name, _ in sel:
            rows = [r for r in results.rows if r['test'] == name]
            failed = sum(1 for r in rows if r['result'] != 'PASS')
            ok = len(rows) == reps and failed == 0
            lines.append('DNV-RESULT %s.%s %s reps=%d failed=%d'
                         % (self.name, name, 'PASS' if ok else 'FAIL', len(rows), failed))
        log.raw('')
        for ln in lines:
            log.raw(ln)
        results.print_table()
        with open(os.path.join(run_dir, 'summary.txt'), 'w') as f, contextlib.redirect_stdout(f):
            common.print_table(results.rows)
        return all(ln.split()[2] == 'PASS' for ln in lines)

    def main(self, argv=None, extra_args=None):
        ap = argparse.ArgumentParser(description=self.doc,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
        ap.add_argument('--only', help='comma-separated case names (default: all, in order)')
        ap.add_argument('--repeat', type=int, default=1, help='repetitions of every case (default 1)')
        ap.add_argument('--run-dir', help='results folder (default <results>/<timestamp>/%s, '
                        '<results> = DNV_RESULTS_DIR or results/vm under the dnv root)' % self.name)
        ap.add_argument('--binary', help='dnv_tgt to run instead of build/bin/dnv_tgt (a module '
                        'mutant: mirror/test/harness/run_mutants.py)')
        ap.add_argument('--log-flag', action='append', default=[], help='SPDK -L flag (repeatable)')
        ap.add_argument('--stop-on-fail', action='store_true')
        ap.add_argument('--list', action='store_true', help='list the cases and exit')
        if extra_args:
            extra_args(ap)
        args = ap.parse_args(argv)
        if args.repeat < 1:
            ap.error('--repeat must be at least 1')
        sel = self.select(args.only)
        if args.list:
            for n, fn in self.cases:
                print('%-28s %s' % (n, ' '.join((fn.__doc__ or '').split())[:100]))
            return 0
        common.ensure_root()
        common.rpc()
        if args.binary:
            spdk_proc.set_binary(args.binary)
            if not os.access(spdk_proc.BIN, os.X_OK):
                sys.stderr.write('--binary %s is missing or not executable\n' % spdk_proc.BIN)
                return 2
            log('dnv_tgt binary: %s', spdk_proc.BIN)
        run_dir = os.path.abspath(args.run_dir or common.new_run_dir(self.name))
        os.makedirs(run_dir, exist_ok=True)
        results = common.Results(self.name, run_dir)
        spdk_proc.cleanup_stale()
        log('%s: cases %s, %d repeat(s), results in %s', self.name, [n for n, _ in sel],
            args.repeat, common.display_path(run_dir))
        passed = False
        try:
            for rep in range(1, args.repeat + 1):
                for name, fn in sel:
                    tdir = os.path.join(run_dir, name + ('_r%d' % rep if args.repeat > 1 else ''))
                    log.set_file(os.path.join(tdir, 'test.log'))
                    log('=== %s.%s (rep %d): %s', self.name, name, rep,
                        ' '.join((fn.__doc__ or '').split()))
                    ok = common.run_test(results, name, rep, self._run_case, fn, tdir, args)
                    log.close()
                    if not ok and args.stop_on_fail:
                        raise _Stop()
        except _Stop:
            pass
        finally:
            log.close()
            passed = self.report(sel, results, run_dir, args.repeat)
            common.chown_tree(run_dir)
        return 0 if passed else 1
