#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Shared helpers for the dnv_mirror VM test harness.

Paths, logging, PASS/FAIL bookkeeping, waits with timeouts and small
helpers around the dnv_mirror status (DESIGN.md 13). Everything here is
plain Python 3 standard library plus python/dnv_rpc.py.

Run as a script to print the summary of a results folder:
    python3 -B common.py summarize <run_dir>
"""

import sys
sys.dont_write_bytecode = True

import datetime
import json
import os
import time
import traceback

REPO = '/home/yupeng/tasks/dnv/mirror'
HARNESS_DIR = os.path.dirname(os.path.abspath(__file__))
PYTHON_DIR = os.path.join(REPO, 'python')
RESULTS_ROOT = os.path.join(REPO, 'results', 'vm')

MiB = 1024 * 1024
LEG_BLOCK_SIZE = 4096

if PYTHON_DIR not in sys.path:
    sys.path.insert(0, PYTHON_DIR)

try:
    import dnv_rpc  # noqa: E402  (written by another agent: python/dnv_rpc.py)
    _DNV_RPC_IMPORT_ERROR = None
except Exception as _e:  # pragma: no cover - reported at first use
    dnv_rpc = None
    _DNV_RPC_IMPORT_ERROR = _e


def rpc():
    """The dnv_rpc module, or a clear error if it cannot be imported."""
    if dnv_rpc is None:
        raise RuntimeError('cannot import %s/dnv_rpc.py: %r' % (PYTHON_DIR, _DNV_RPC_IMPORT_ERROR))
    return dnv_rpc


def RpcError():
    """The RpcError class of dnv_rpc (a function so import errors surface late)."""
    return rpc().RpcError


def is_rpc_error(exc):
    return dnv_rpc is not None and isinstance(exc, dnv_rpc.RpcError)


def err_text(exc):
    """Message of an RpcError (or str() of anything else)."""
    msg = getattr(exc, 'message', None)
    if msg is None:
        return str(exc)
    return '%s (code %s)' % (msg, getattr(exc, 'code', '?'))


# ---------------------------------------------------------------------------
# Failures and logging
# ---------------------------------------------------------------------------

class TestFail(Exception):
    """A test assertion failed (the message says what and why)."""


def check(cond, msg):
    if not cond:
        raise TestFail(msg)


class Log:
    """Prints to stdout and appends to the current test's log file."""

    def __init__(self):
        self._f = None
        self._t0 = time.monotonic()

    def set_file(self, path):
        self.close()
        if path:
            os.makedirs(os.path.dirname(path), exist_ok=True)
            self._f = open(path, 'a', buffering=1)
        self._t0 = time.monotonic()

    def close(self):
        if self._f:
            self._f.close()
            self._f = None

    def __call__(self, msg, *args):
        if args:
            msg = msg % args
        line = '[%7.2f] %s' % (time.monotonic() - self._t0, msg)
        print(line, flush=True)
        if self._f:
            self._f.write(line + '\n')

    def raw(self, text):
        print(text, flush=True)
        if self._f:
            self._f.write(text + '\n')


log = Log()


def wait_until(fn, timeout, interval=0.1, desc='condition'):
    """Call fn until it returns something truthy; return that value.

    Exceptions from fn other than TestFail are remembered and retried (an RPC
    may fail transiently while a process starts). On timeout, raise TestFail
    naming desc, the last value and the last exception.
    """
    deadline = time.monotonic() + timeout
    last = None
    last_exc = None
    while True:
        try:
            last = fn()
            last_exc = None
        except TestFail:
            raise
        except Exception as e:  # noqa: BLE001 - retried, reported on timeout
            last = None
            last_exc = e
        if last:
            return last
        if time.monotonic() >= deadline:
            extra = ''
            if last_exc is not None:
                extra = '; last error: %s' % err_text(last_exc)
            raise TestFail('timed out after %.1f s waiting for %s (last value %r%s)'
                           % (timeout, desc, last, extra))
        time.sleep(interval)


def sleep_log(seconds, why):
    log('sleeping %.1f s: %s', seconds, why)
    time.sleep(seconds)


# ---------------------------------------------------------------------------
# Processes run as root (SPDK needs hugepages; nft needs root)
# ---------------------------------------------------------------------------

def ensure_root():
    """Re-execute this script under sudo if not root."""
    if os.geteuid() == 0:
        return
    args = ['sudo', '-E', sys.executable, '-B'] + sys.argv
    print('re-executing under sudo: %s' % ' '.join(args), flush=True)
    os.execvp('sudo', args)


def owner_ids():
    """uid/gid of the user who ran sudo (to hand result files back)."""
    try:
        return int(os.environ['SUDO_UID']), int(os.environ['SUDO_GID'])
    except (KeyError, ValueError):
        return None


def chown_tree(path):
    ids = owner_ids()
    if ids is None or not os.path.exists(path):
        return
    for root, dirs, files in os.walk(path):
        for n in dirs + files:
            try:
                os.lchown(os.path.join(root, n), ids[0], ids[1])
            except OSError:
                pass
    try:
        os.lchown(path, ids[0], ids[1])
    except OSError:
        pass


def new_run_dir(suite):
    ts = datetime.datetime.now().strftime('%Y%m%d-%H%M%S')
    path = os.path.join(RESULTS_ROOT, ts, suite)
    os.makedirs(path, exist_ok=True)
    return path


# ---------------------------------------------------------------------------
# Results
# ---------------------------------------------------------------------------

class Results:
    """PASS/FAIL records of one suite run, written as JSON."""

    def __init__(self, suite, run_dir):
        self.suite = suite
        self.run_dir = run_dir
        self.rows = []

    def add(self, test, rep, ok, seconds, reason=''):
        row = {'suite': self.suite, 'test': test, 'rep': rep,
               'result': 'PASS' if ok else 'FAIL', 'seconds': round(seconds, 1),
               'reason': reason}
        self.rows.append(row)
        log.raw('RESULT %s.%s rep %d %s (%.1f s)%s'
                % (self.suite, test, rep, row['result'], seconds,
                   (': ' + reason) if reason else ''))
        self.write()

    def write(self):
        path = os.path.join(self.run_dir, '%s_results.json' % self.suite)
        with open(path + '.tmp', 'w') as f:
            json.dump(self.rows, f, indent=1)
        os.replace(path + '.tmp', path)

    def failures(self):
        return [r for r in self.rows if r['result'] != 'PASS']

    def print_table(self):
        print_table(self.rows)


def print_table(rows):
    if not rows:
        print('(no results)')
        return
    w = max(len('%s.%s' % (r['suite'], r['test'])) for r in rows)
    print('')
    print('%-*s  %4s  %-4s  %8s  %s' % (w, 'test', 'rep', 'res', 'seconds', 'reason'))
    print('%s  %s  %s  %s  %s' % ('-' * w, '-' * 4, '-' * 4, '-' * 8, '-' * 30))
    for r in rows:
        reason = r.get('reason', '')
        if len(reason) > 100:
            reason = reason[:97] + '...'
        print('%-*s  %4d  %-4s  %8.1f  %s' % (w, '%s.%s' % (r['suite'], r['test']), r['rep'],
                                             r['result'], r['seconds'], reason))
    npass = sum(1 for r in rows if r['result'] == 'PASS')
    print('\n%d passed, %d failed, %d total' % (npass, len(rows) - npass, len(rows)))


def summarize(run_dir):
    rows = []
    for root, _dirs, files in os.walk(run_dir):
        for n in sorted(files):
            if n.endswith('_results.json'):
                try:
                    with open(os.path.join(root, n)) as f:
                        rows.extend(json.load(f))
                except (OSError, ValueError) as e:
                    print('cannot read %s: %s' % (os.path.join(root, n), e))
    print_table(rows)
    return sum(1 for r in rows if r['result'] != 'PASS'), len(rows)


def run_test(results, test, rep, fn, *args):
    """Run fn(*args); record PASS, or FAIL with the reason. Returns ok."""
    t0 = time.monotonic()
    ok = False
    reason = ''
    try:
        fn(*args)
        ok = True
    except TestFail as e:
        reason = str(e)
        log('FAIL: %s', reason)
        log.raw(traceback.format_exc())
    except KeyboardInterrupt:
        reason = 'interrupted'
        results.add(test, rep, False, time.monotonic() - t0, reason)
        raise
    except Exception as e:  # noqa: BLE001 - any error fails the test
        reason = '%s: %s' % (type(e).__name__, err_text(e))
        log('ERROR: %s', reason)
        log.raw(traceback.format_exc())
    results.add(test, rep, ok, time.monotonic() - t0, reason)
    return ok


# ---------------------------------------------------------------------------
# dnv_mirror status helpers (DESIGN.md 13)
# ---------------------------------------------------------------------------

class Geometry:
    """Mirror geometry from its status, in blocks."""

    def __init__(self, st):
        self.block_size = int(st['block_size'])
        self.region_size = int(st['region_size'])
        self.rb = self.region_size // self.block_size          # blocks per region
        self.region_count = int(st['region_count'])
        self.num_blocks = int(st['size']) // self.block_size
        self.data_off = int(st['data_offset']) // self.block_size  # leg LBA of mirror block 0

    def region_lba(self, region):
        return region * self.rb

    def __repr__(self):
        return ('Geometry(block %d, region %d blocks, %d regions, %d blocks, data offset %d)'
                % (self.block_size, self.rb, self.region_count, self.num_blocks, self.data_off))


def mirror_status(client, name):
    res = client.dnv_mirror_get(name)
    if isinstance(res, list):
        for st in res:
            if st.get('name') == name:
                return st
        raise TestFail('dnv_mirror_get(%s) returned no status for it: %r' % (name, res))
    return res


def mirror_names(client):
    res = client.dnv_mirror_get()
    if isinstance(res, dict):
        res = [res]
    return [st.get('name') for st in res]


def mirror_exists(client, name):
    try:
        return name in mirror_names(client)
    except Exception:  # noqa: BLE001
        return False


def legs_of(st):
    return [lg for lg in st.get('legs', []) if lg.get('state') != 'empty' or lg.get('bdev')]


def leg_by_bdev(st, bdev):
    for lg in st.get('legs', []):
        if lg.get('bdev') == bdev and lg.get('state') != 'empty':
            return lg
    return None


def leg_by_uuid(st, uuid):
    want = (uuid or '').lower()
    for lg in st.get('legs', []):
        if want and (lg.get('uuid') or '').lower() == want:
            return lg
    return None


def leg_state(st, bdev):
    lg = leg_by_bdev(st, bdev)
    return lg['state'] if lg else None


def healthy_bdevs(st):
    return [lg['bdev'] for lg in st.get('legs', []) if lg.get('state') == 'healthy']


def counter(st, name, default=None):
    return st.get('counters', {}).get(name, default)


def failure_reason(lg):
    f = lg.get('failure') if lg else None
    if not f:
        return ''
    return str(f.get('reason', ''))


def describe_legs(st):
    parts = []
    for lg in st.get('legs', []):
        if lg.get('state') == 'empty' and not lg.get('bdev'):
            continue
        fill = lg.get('fill')
        parts.append('slot%s %s %s missed=%s%s%s' % (
            lg.get('slot'), lg.get('bdev') or '-', lg.get('state'), lg.get('missed_regions'),
            (' fill=%s %s/%s' % (fill.get('mode'), fill.get('done'), fill.get('total'))) if fill else '',
            (' failure=%s' % failure_reason(lg)) if lg.get('failure') else ''))
    return '; '.join(parts)


def describe_status(st):
    rs = st.get('resync', {})
    db = st.get('data_bitmap', {})
    return ('%s state=%s term=%s gen=%s durable=%s no_orderly=%s forced=%s | %s | resync active=%s '
            'src=%s unverified=%s total=%s pos=%s | bitmap wanted=%s token=%s given=%s | lease held=%s'
            % (st.get('name'), st.get('state'), st.get('term'), st.get('generation'),
               st.get('durable_generation'), st.get('no_orderly'), st.get('forced'),
               describe_legs(st), rs.get('active'), rs.get('source_slot'), rs.get('unverified'),
               rs.get('total'), rs.get('position'), db.get('wanted'), db.get('token'),
               db.get('given'), st.get('lease', {}).get('held')))


def wait_leg_state(client, name, bdev, states, timeout=15.0, desc=None):
    """Wait until leg bdev of mirror name is in one of states; return the status."""
    if isinstance(states, str):
        states = (states,)
    holder = {}

    def probe():
        st = mirror_status(client, name)
        holder['st'] = st
        return st if leg_state(st, bdev) in states else None
    try:
        return wait_until(probe, timeout, 0.1, desc or 'leg %s of %s in %s' % (bdev, name, states))
    except TestFail as e:
        if 'st' in holder:
            raise TestFail('%s; status: %s' % (e, describe_status(holder['st'])))
        raise


def wait_mirror_gone(client, name, timeout=30.0):
    wait_until(lambda: not mirror_exists_strict(client, name), timeout, 0.2,
               'mirror %s to be gone' % name)


def mirror_exists_strict(client, name):
    return name in mirror_names(client)


def wait_resync_done(client, name, timeout=120.0):
    def probe():
        st = mirror_status(client, name)
        rs = st.get('resync', {})
        return st if not rs.get('active') else None
    return wait_until(probe, timeout, 0.2, 'resync of %s to end' % name)


def iostat(client, bdevs):
    """{bdev: (num_write_ops, bytes_written, num_unmap_ops, num_read_ops)}."""
    res = client.call('bdev_get_iostat', {'names': list(bdevs)})
    out = {}
    for b in res.get('bdevs', []):
        out[b['name']] = (b.get('num_write_ops', 0), b.get('bytes_written', 0),
                          b.get('num_unmap_ops', 0), b.get('num_read_ops', 0))
    return out


def write_counts(client, bdevs):
    """{bdev: (num_write_ops, bytes_written, num_unmap_ops)} - what a frozen mirror must not change."""
    return {k: v[:3] for k, v in iostat(client, bdevs).items()}


if __name__ == '__main__':
    if len(sys.argv) == 3 and sys.argv[1] == 'summarize':
        nfail, ntotal = summarize(sys.argv[2])
        sys.exit(1 if nfail or not ntotal else 0)
    print('usage: python3 -B common.py summarize <run_dir>')
    sys.exit(2)
