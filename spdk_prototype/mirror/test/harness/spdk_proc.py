#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Start and stop dnv_tgt processes on the test VM.

Each process has a name, a core mask, an RPC socket /var/tmp/dnv_<name>.sock,
a hugepage memory size, optionally --wait-for-rpc, and a log file
<log_dir>/<name>.log (stdout and stderr, so sanitizer reports land there).
The binary is common.DNV_TGT (DNV_TGT; default build/bin/dnv_tgt of the
stage or repository). LD_LIBRARY_PATH starts with common.LIB_DIR
(DNV_LIB_DIR; in a stage build/lib, the build host's ASan/UBSan runtimes,
and dnv/extra-lib when it exists).
No process starts on a machine without the test-VM marker (common.py).

Processes are started directly by this (root) Python process so that kill -9
reaches dnv_tgt itself, not a sudo wrapper. The CLIs re-execute themselves
under sudo (common.ensure_root).

Every process gets:
  --disable-cpumask-locks  two primaries share core 0
  --huge-unlink            hugepages are released even after kill -9
  --no-pci                 the VM's PCI devices are never touched
"""

import sys
sys.dont_write_bytecode = True

import atexit
import errno
import glob
import os
import signal
import socket
import subprocess
import time

import common
from common import log

BIN = common.DNV_TGT
DEFAULT_BIN = BIN
MUTANTS_DIR = common.MUTANTS_DIR   # make mutants: dnv_tgt_<name>
LIB_DIR = common.LIB_DIR           # prepended to LD_LIBRARY_PATH (None: nothing)
SOCK_DIR = '/var/tmp'

ASAN_OPTIONS = 'abort_on_error=1:detect_leaks=1'
UBSAN_OPTIONS = 'halt_on_error=1:print_stacktrace=1'

# Lines that mean a sanitizer found something.
SANITIZER_MARKERS = (
    'ERROR: AddressSanitizer',
    'ERROR: LeakSanitizer',
    'AddressSanitizer:DEADLYSIGNAL',
    'SUMMARY: AddressSanitizer',
    'SUMMARY: UndefinedBehaviorSanitizer',
    'SUMMARY: LeakSanitizer',
    'runtime error:',
)

_LIVE = set()


class ProcError(Exception):
    pass


def sock_path(name):
    return os.path.join(SOCK_DIR, 'dnv_%s.sock' % name)


def set_binary(path):
    """Run every SpdkProc created from now on (without its own binary=) from path,
    e.g. a module mutant build/mutants/dnv_tgt_<name> (the suites' --binary)."""
    global BIN
    BIN = os.path.abspath(path)
    return BIN


def _is_our_binary(path):
    """dnv_tgt of this repository: the default build, the one set_binary chose, or a mutant."""
    return path in (BIN, DEFAULT_BIN) or path.startswith(os.path.join(MUTANTS_DIR, 'dnv_tgt_'))


def _pid_alive(pid):
    try:
        os.kill(pid, 0)
    except OSError as e:
        return e.errno == errno.EPERM
    return True


def cleanup_stale(kill_leftovers=True):
    """Kill dnv_tgt processes left by an earlier run and free their hugepages.

    The VM is a dedicated test machine; every dnv_tgt on it belongs to this
    harness.
    """
    if kill_leftovers:
        for d in glob.glob('/proc/[0-9]*'):
            try:
                with open(os.path.join(d, 'cmdline'), 'rb') as f:
                    cmd = f.read().split(b'\0')
            except OSError:
                continue
            if cmd and _is_our_binary(cmd[0].decode(errors='replace')):
                pid = int(os.path.basename(d))
                log('killing leftover dnv_tgt pid %d', pid)
                try:
                    os.kill(pid, signal.SIGKILL)
                except OSError:
                    pass
        time.sleep(0.2)
    # Hugepage files of dead SPDK processes (only if --huge-unlink was not used).
    for path in glob.glob('/dev/hugepages/spdk_pid*'):
        base = os.path.basename(path)[len('spdk_pid'):]
        digits = ''
        for ch in base:
            if not ch.isdigit():
                break
            digits += ch
        if digits and not _pid_alive(int(digits)):
            try:
                os.unlink(path)
            except OSError:
                pass
    for path in glob.glob(os.path.join(SOCK_DIR, 'dnv_*.sock')):
        if not _sock_listening(path):
            try:
                os.unlink(path)
            except OSError:
                pass


def _sock_listening(path):
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(0.5)
    try:
        s.connect(path)
        return True
    except OSError:
        return False
    finally:
        s.close()


class SpdkProc:
    """One dnv_tgt process."""

    def __init__(self, name, cores='0x1', mem_mb=640, wait_for_rpc=True, log_dir=None,
                 log_flags=(), extra_args=(), binary=None):
        self.name = name
        self.cores = cores
        self.mem_mb = mem_mb
        self.wait_for_rpc = wait_for_rpc
        self.log_dir = log_dir or os.path.join(common.RESULTS_ROOT, 'adhoc')
        self.log_path = os.path.join(self.log_dir, '%s.log' % name)
        self.log_flags = list(log_flags)
        self.extra_args = list(extra_args)
        self.binary = binary or BIN   # BIN read now: set_binary() may have changed it
        self.sock = sock_path(name)
        self.popen = None
        self.log_offset = 0
        self.expected_exit = False
        self.exit_note = ''
        self.starts = 0
        self.findings = []       # sanitizer lines found after exits
        self._scanned = None     # log offset of the run already scanned after its exit

    # -- lifecycle ---------------------------------------------------------

    def command(self):
        cmd = [self.binary, '-m', self.cores, '-r', self.sock,
               '--disable-cpumask-locks', '--huge-unlink', '--no-pci']
        if self.mem_mb:
            cmd += ['-s', str(self.mem_mb)]
        if self.wait_for_rpc:
            cmd.append('--wait-for-rpc')
        for f in self.log_flags:
            cmd += ['-L', f]
        return cmd + self.extra_args

    def env(self):
        env = dict(os.environ)
        if LIB_DIR:
            old = env.get('LD_LIBRARY_PATH', '')
            env['LD_LIBRARY_PATH'] = LIB_DIR + (':' + old if old else '')
        env['ASAN_OPTIONS'] = ASAN_OPTIONS
        env['UBSAN_OPTIONS'] = UBSAN_OPTIONS
        return env

    def start(self, timeout=90.0):
        refusal = common.marker_refusal()
        if refusal:
            raise ProcError(refusal)
        if os.geteuid() != 0:
            raise ProcError('dnv_tgt must be started as root (run the harness with sudo)')
        if not os.access(self.binary, os.X_OK):
            raise ProcError('%s is missing or not executable (build it on the build host and deploy a '
                            'dnv stage, or set DNV_TGT: mirror/test/harness/README.md)' % self.binary)
        if self.alive():
            raise ProcError('%s is already running (pid %d)' % (self.name, self.popen.pid))
        if os.path.exists(self.sock):
            if _sock_listening(self.sock):
                raise ProcError('socket %s is in use by another process' % self.sock)
            os.unlink(self.sock)
        os.makedirs(self.log_dir, exist_ok=True)
        cmd = self.command()
        logf = open(self.log_path, 'ab')
        self.log_offset = logf.tell()
        logf.write(('\n==== %s start #%d at %s: %s\n' % (
            self.name, self.starts + 1, time.strftime('%Y-%m-%d %H:%M:%S'), ' '.join(cmd))).encode())
        logf.flush()
        self.expected_exit = False
        self.exit_note = ''
        try:
            self.popen = subprocess.Popen(cmd, stdout=logf, stderr=subprocess.STDOUT,
                                          stdin=subprocess.DEVNULL, env=self.env(),
                                          start_new_session=True, close_fds=True)
        finally:
            logf.close()
        self.starts += 1
        _LIVE.add(self)
        log('started %s pid %d (cores %s, %s MB, %s%s)', self.name, self.popen.pid, self.cores,
            self.mem_mb, 'wait-for-rpc' if self.wait_for_rpc else 'running',
            '' if self.binary == DEFAULT_BIN else ', binary %s' % self.binary)
        self.wait_for_socket(timeout)
        return self

    def wait_for_socket(self, timeout=90.0):
        deadline = time.monotonic() + timeout
        last = None
        while time.monotonic() < deadline:
            rc = self.popen.poll()
            if rc is not None:
                _LIVE.discard(self)
                self._scan_after_exit()
                raise ProcError('%s exited with %s during start-up; log %s:\n%s'
                                % (self.name, rc, self.log_path, self.log_tail(30)))
            if os.path.exists(self.sock):
                try:
                    c = self.client(timeout=5.0)
                    c.call('rpc_get_methods')
                    log('%s answers on %s', self.name, self.sock)
                    return
                except Exception as e:  # noqa: BLE001 - retried until the timeout
                    last = e
            time.sleep(0.1)
        raise ProcError('%s did not answer on %s within %.0f s (last error %s); log tail:\n%s'
                        % (self.name, self.sock, timeout, last, self.log_tail(30)))

    def client(self, timeout=60.0):
        return common.rpc().Client(self.sock, timeout=timeout)

    def alive(self):
        return self.popen is not None and self.popen.poll() is None

    @property
    def pid(self):
        return self.popen.pid if self.popen else None

    def kill(self):
        """Crash it: SIGKILL (a primary crash or a DN power loss)."""
        if not self.alive():
            log('%s is not running (kill skipped)', self.name)
            return None
        self.expected_exit = True
        self.exit_note = 'killed (SIGKILL)'
        os.kill(self.popen.pid, signal.SIGKILL)
        rc = self._wait(10.0)
        log('killed %s (SIGKILL), rc %s', self.name, rc)
        self._scan_after_exit()
        return rc

    def stop(self, timeout=30.0):
        """Clean stop: SIGTERM, then SIGKILL after timeout. Returns (rc, hung)."""
        if self.popen is None:
            return None, False
        if not self.alive():
            rc = self.popen.returncode
            _LIVE.discard(self)
            self._scan_after_exit()
            return rc, False
        self.expected_exit = True
        self.exit_note = 'stopped (SIGTERM)'
        try:
            os.kill(self.popen.pid, signal.SIGCONT)  # in case it was paused
        except OSError:
            pass
        os.kill(self.popen.pid, signal.SIGTERM)
        rc = self._wait(timeout)
        hung = False
        if rc is None:
            hung = True
            log('%s did not exit within %.0f s of SIGTERM; sending SIGKILL', self.name, timeout)
            os.kill(self.popen.pid, signal.SIGKILL)
            rc = self._wait(10.0)
            self.exit_note = 'hung on SIGTERM, killed'
        log('stopped %s, rc %s', self.name, rc)
        self._scan_after_exit()
        return rc, hung

    def pause(self):
        """SIGSTOP: the process stops answering but keeps its memory and sockets."""
        if self.alive():
            os.kill(self.popen.pid, signal.SIGSTOP)
            log('paused %s (SIGSTOP)', self.name)

    def resume(self):
        if self.alive():
            os.kill(self.popen.pid, signal.SIGCONT)
            log('resumed %s (SIGCONT)', self.name)

    def _wait(self, timeout):
        try:
            rc = self.popen.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            return None
        _LIVE.discard(self)
        return rc

    # -- logs ----------------------------------------------------------------

    def _read_log(self, from_offset=None):
        try:
            with open(self.log_path, 'rb') as f:
                if from_offset:
                    f.seek(from_offset)
                return f.read().decode(errors='replace')
        except OSError:
            return ''

    def log_tail(self, n=40):
        lines = self._read_log(self.log_offset).splitlines()
        return '\n'.join(lines[-n:])

    def grep_log(self, text, whole=False):
        """Lines of this process' current run (or all runs) containing text."""
        data = self._read_log(None if whole else self.log_offset)
        return [ln for ln in data.splitlines() if text in ln]

    def _scan_after_exit(self):
        if self._scanned == self.log_offset:
            return []
        self._scanned = self.log_offset
        data = self._read_log(self.log_offset)
        found = []
        for ln in data.splitlines():
            if any(m in ln for m in SANITIZER_MARKERS):
                found.append(ln.strip())
        if found:
            self.findings.extend('%s: %s' % (self.name, f) for f in found)
            log('SANITIZER REPORT in %s (%s):\n  %s', self.log_path, self.name,
                '\n  '.join(found[:20]))
        return found

    def sanitizer_report(self):
        """Sanitizer lines found after every exit so far (and in the live log)."""
        if self.alive():
            live = []
            for ln in self._read_log(self.log_offset).splitlines():
                if any(m in ln for m in SANITIZER_MARKERS):
                    live.append('%s: %s' % (self.name, ln.strip()))
            return self.findings + live
        return list(self.findings)

    def exit_problem(self):
        """A string if the last exit was unexpected or unclean, else ''."""
        if self.popen is None or self.alive():
            return ''
        rc = self.popen.returncode
        if not self.expected_exit:
            return '%s exited unexpectedly with rc %s' % (self.name, rc)
        if self.exit_note.startswith('stopped') and rc not in (0, None):
            return '%s exited with rc %s after SIGTERM' % (self.name, rc)
        if self.exit_note.startswith('hung'):
            return '%s hung on SIGTERM' % self.name
        return ''


def stop_all(procs, timeout=30.0):
    """Stop every live process (SIGTERM, then SIGKILL); return problems found."""
    problems = []
    for p in procs:
        if p is None:
            continue
        if p.alive():
            p.stop(timeout)
        prob = p.exit_problem()
        if prob:
            problems.append(prob)
        problems.extend(p.sanitizer_report())
    return problems


def init_framework(client, nvmf_restrict=False, auto_examine=False):
    """Finish a --wait-for-rpc start-up.

    dnv's SPDK application runs with auto-examine off, set at start-up
    (DESIGN.md 2, CONTRACTS.md 5.1). A DN target uses the duplicate-host
    policy restrict_per_listener, which can only be set at start-up
    (CONTRACTS.md 3: G2).
    """
    client.call('bdev_set_options', {'bdev_auto_examine': auto_examine})
    if nvmf_restrict:
        client.call('nvmf_set_config', {'dup_host_policy': 'restrict_per_listener'})
    client.call('framework_start_init')
    client.call('framework_wait_init')


def rpc_methods(client):
    try:
        return set(client.call('rpc_get_methods'))
    except Exception:  # noqa: BLE001
        return set()


def _atexit_kill():
    for p in list(_LIVE):
        try:
            if p.alive():
                os.kill(p.popen.pid, signal.SIGKILL)
        except OSError:
            pass


atexit.register(_atexit_kill)
