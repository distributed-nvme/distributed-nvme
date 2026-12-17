# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The lab's user hosts: the lane's kernel NVMe/TCP initiator and the host dnv_tgt process.

Test tools, run only on the lane: every nvme-cli command, block-device open, /dev/kmsg access
and blkdiscard goes through require_lane() first (common.require_test_vm(): the marker
/etc/dnv-test-vm), as the mirror harness does before it starts SPDK. Only the pure parts (the
parsers, the kernel-log classifier, Sysfs over a folder given to it) run on a build host, in
lab/tests/unit/test_host.py.

KernelHost: one host NQN of the lane's kernel initiator, with native multipath (the lane's
kernel has it on: /sys/module/nvme_core/parameters/multipath).

  connect      nvme connect -t tcp -a <cn addr> -s <cn port> -n <nqn> -q <host nqn>
                 -I <host id> --reconnect-delay=1 --ctrl-loss-tmo=600, once per cntlr of the
                 pool (connect_pool: the primary first), so one subsystem has a path through
                 every cntlr and one head device. The host NQN and host id are the record's
                 (model.Record.host('kernel'): main's NvmeHostId as the host id).
  find         by NQN and nsid, from sysfs (field names of nvme-cli's JSON vary with its
               version; sysfs is stable):
                 /sys/class/nvme-subsystem/nvme-subsys<S>/subsysnqn       the subsystem S
                 /sys/class/nvme/nvme<C>/{subsysnqn,address,state,cntlid,serial,model,hostnqn}
                 /sys/block/nvme<S>n<H>/{nsid,uuid,nguid,wwid,size,queue/...}   the head
                 /sys/block/nvme<S>c<C>n<H>/{ana_state,ana_grpid,queue/...}     one path
               (with native multipath the head is named by the subsystem's instance S and a
               head instance H, which is not the nsid: the nsid is read from the head).
  disconnect   nvme disconnect -n <nqn> per NQN this object connected (close(), always, in a
               finally or by World.on_close); never disconnect-all, which acts on the shared
               kernel (the lane's clean step does it between runs). At a case's start,
               clear_leftovers() disconnects (nvme disconnect -d) any controller of this host
               NQN an earlier case of the run left: the host-facing NQN is the same in every
               case, so connect() would take it as its own.
  kernel log   KernelLog: a mark (a /dev/kmsg line "dnvlab mark <token> <text>") before a
               step, then every nvme line since the mark, classified (kernel_findings): no
               space (Capacity Exceeded, "critical space allocation"), path (error recovery,
               reconnects, timeouts, ANA-class statuses, no usable path), I/O errors, removed
               controllers, ANA group changes and plain information.

SpdkHost: the host dnv_tgt process (world: 'host', bdev_nvme_set_options {bdev_retry_count:
3}). attach() makes one bdev_nvme controller "h{sp}{ss}" with a path per cntlr (multipath
"multipath", ctrlr_loss_timeout_sec -1, reconnect_delay_sec 1, hostnqn
nqn.2026-12.io.dnvlab:host.spdk), whose namespace bdevs "h{sp}{ss}n{nsid}" carry the journaled
dnvtest load (loads.SpdkLoad): the process survives a CN or DN fault, so its journal does.

Block-device helpers (O_DIRECT through a page-aligned mmap buffer, the BLK* ioctls),
discard() (blkdiscard, or the BLKDISCARD / BLKZEROOUT ioctl when the tool is missing),
mkfs.ext4, mount, umount and fstrim, for the discard and no-space flows.
"""

import collections
import errno as _errno
import fcntl
import json
import mmap
import os
import re
import shutil
import stat
import struct
import subprocess
import time
import uuid as _uuid

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import model, names
from . import rpc as lrpc
import common  # noqa: E402  (mirror/test/harness)
from common import TestFail, log  # noqa: E402

SYSFS = '/sys'
KMSG = '/dev/kmsg'
NVME_CLI = 'nvme'
BLKDISCARD_CLI = 'blkdiscard'
HOST_PROCESS = 'host'           # world.HOST: the host dnv_tgt process

BLOCK_SIZE = 4096
PAGE_SIZE = mmap.PAGESIZE
MAX_CMD_BYTES = 4 * 1024 * 1024     # main's MaxNvmeTcpCmdBytes (P-47)

# nvme connect: a path that drops reconnects every second for ten minutes (the lab's faults
# end well within that); the kernel queues IO on the head while a path may come back.
CTRL_LOSS_TMO = 600
RECONNECT_DELAY = 1

# SpdkHost: wait for a lost path forever, retry it every second
SPDK_ATTACH_OPTS = {'ctrlr_loss_timeout_sec': -1, 'reconnect_delay_sec': 1}
# bdev_nvme's keep-alive timeout (its default keep_alive_timeout_ms, not overridden): SPDK's
# initiator sends a keep-alive every half of it but acts on no missing answer (a command times
# out only with bdev_nvme_set_options timeout_us, and its reset then fails the IO in flight)
SPDK_KATO_S = 10.0
SPDK_MULTIPATH = 'multipath'
DETACH_GONE_S = 15.0                # a detached controller of the host process to be torn down

# linux/fs.h
BLKSSZGET = 0x1268                  # _IO(0x12, 104): logical block size (int)
BLKDISCARD = 0x1277                 # _IO(0x12, 119): uint64[2] {start, length}
BLKZEROOUT = 0x127f                 # _IO(0x12, 127): uint64[2] {start, length}
BLKGETSIZE64 = 0x80081272           # _IOR(0x12, 114, size_t): size in bytes

# NVMe status of a full pool: generic (sct 0) Capacity Exceeded (sc 0x81)
SCT_GENERIC = 0
SC_CAPACITY_EXCEEDED = 0x81

ANA_STATES = ('optimized', 'non-optimized', 'inaccessible', 'persistent-loss', 'change')

QUEUE_ATTRS = ('logical_block_size', 'physical_block_size', 'minimum_io_size', 'optimal_io_size',
               'max_sectors_kb', 'max_hw_sectors_kb', 'write_cache', 'fua',
               'discard_granularity', 'discard_max_bytes', 'discard_max_hw_bytes',
               'write_zeroes_max_bytes', 'nr_requests', 'rotational')

_STRERROR = {}
for _name in dir(_errno):
    if _name.startswith('E') and isinstance(getattr(_errno, _name), int):
        _STRERROR.setdefault(os.strerror(getattr(_errno, _name)), getattr(_errno, _name))


class HostError(TestFail):
    """A host command or lookup failed (result: the CmdResult, when a command failed)."""

    def __init__(self, msg, result=None):
        TestFail.__init__(self, msg)
        self.result = result


# -- the lane guard ---------------------------------------------------------------------------

_GUARDED = [False]


def require_lane():
    """Exit unless this machine is a marked test VM (once per process)."""
    if not _GUARDED[0]:
        common.require_test_vm()
        _GUARDED[0] = True


def is_block_device(path):
    try:
        return stat.S_ISBLK(os.stat(path).st_mode)
    except OSError:
        return False


def _guard_path(path):
    """The lane guard before touching path, if it is a device (a regular file needs none)."""
    if path.startswith('/dev/') or is_block_device(path):
        require_lane()


# -- commands ---------------------------------------------------------------------------------

class CmdResult(collections.namedtuple('CmdResult', 'cmd rc out err ms')):
    """One host command: argv, exit status (127: not found, 124: timed out), output, time."""

    @property
    def ok(self):
        return self.rc == 0

    @property
    def errno(self):
        """The errno its error text names (strerror), or None."""
        return errno_in_text(self.err) or errno_in_text(self.out)

    def text(self):
        out = (self.err or self.out or '').strip().replace('\n', ' | ')
        return '%s: rc %d%s' % (' '.join(self.cmd), self.rc, (': ' + out[:400]) if out else '')


def errno_in_text(text):
    """The errno whose strerror() appears in text (the longest one), or None."""
    if not text:
        return None
    best = None
    for msg, num in _STRERROR.items():
        if msg in text and (best is None or len(msg) > len(best[0])):
            best = (msg, num)
    return best[1] if best else None


def _append_jsonl(path, obj):
    if not path:
        return
    try:
        with open(path, 'a') as f:
            f.write(json.dumps(obj, sort_keys=True) + '\n')
    except OSError:
        pass


def run(cmd, timeout=60.0, check=True, log_file=None, input_text=None, quiet=False):
    """Run a host tool on the lane (after the guard); a CmdResult. log_file: a JSON-lines
    record of the command (the case's host-<name>.jsonl). check: raise HostError if it
    failed."""
    require_lane()
    cmd = [str(x) for x in cmd]
    t0 = time.monotonic()
    wall = time.time()
    try:
        p = subprocess.run(cmd, input=input_text, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                           timeout=timeout, text=True)
        rc, out, err = p.returncode, p.stdout or '', p.stderr or ''
    except FileNotFoundError as e:
        rc, out, err = 127, '', str(e)
    except subprocess.TimeoutExpired as e:
        out = e.stdout if isinstance(e.stdout, str) else (e.stdout or b'').decode('utf-8',
                                                                                'replace')
        rc, err = 124, 'timed out after %.0f s' % timeout
    ms = round((time.monotonic() - t0) * 1000.0, 3)
    res = CmdResult(cmd, rc, out, err, ms)
    _append_jsonl(log_file, {'t': round(wall, 6), 'mono': round(t0, 6), 'cmd': cmd, 'rc': rc,
                             'ms': ms, 'out': out[-4000:], 'err': err[-4000:]})
    if not quiet or rc != 0:
        log('host: %s', res.text() if rc != 0 else '%s (%.0f ms)' % (' '.join(cmd), ms))
    if check and rc != 0:
        raise HostError(res.text(), res)
    return res


# -- pure parsers -----------------------------------------------------------------------------

_SUBSYS_RE = re.compile(r'^nvme-subsys(\d+)$')
_CTRL_RE = re.compile(r'^nvme(\d+)$')
_HEAD_RE = re.compile(r'^nvme(\d+)n(\d+)$')
_PATH_RE = re.compile(r'^nvme(\d+)c(\d+)n(\d+)$')


def parse_ctrl_name(name):
    """'nvme4' -> 4, else None."""
    m = _CTRL_RE.match(name or '')
    return int(m.group(1)) if m else None


def parse_head_name(name):
    """'nvme3n1' -> (subsystem instance 3, head instance 1), else None (a path name too)."""
    m = _HEAD_RE.match(name or '')
    return (int(m.group(1)), int(m.group(2))) if m else None


def parse_path_name(name):
    """'nvme3c4n1' -> (subsystem 3, controller 4, head 1), else None."""
    m = _PATH_RE.match(name or '')
    return (int(m.group(1)), int(m.group(2)), int(m.group(3))) if m else None


def parse_address(text):
    """A controller's address ('traddr=127.0.0.1,trsvcid=4420,src_addr=127.0.0.1') as a dict;
    commas or blanks separate the fields."""
    out = {}
    for part in re.split(r'[,\s]+', (text or '').strip()):
        if '=' in part:
            k, v = part.split('=', 1)
            out[k.strip()] = v.strip()
    return out


def norm_hex(s):
    """An id (UUID, NGUID, EUI) as lower-case hex digits only, for comparisons."""
    return re.sub(r'[^0-9a-f]', '', (s or '').lower())


def norm_ana(state):
    """An ANA state in the kernel's spelling ('non-optimized'); SPDK's 'non_optimized' too."""
    return (state or '').strip().lower().replace('_', '-')


def _num(v):
    if v is None:
        return None
    try:
        return int(v)
    except ValueError:
        return v


def parse_list_subsys(obj):
    """`nvme list-subsys -o json` as [{nqn, name, paths: [{name, transport, address (dict),
    state, ana_state}]}], for nvme-cli 2.x (a list of hosts, each with "Subsystems") and 1.x
    ({"Subsystems": [...]} with the paths in an entry of their own after the subsystem)."""
    hosts = obj if isinstance(obj, list) else [obj]
    out = []
    for h in hosts:
        if not isinstance(h, dict):
            continue
        subs = h.get('Subsystems') or h.get('subsystems') or []
        cur = None
        for s in subs:
            if not isinstance(s, dict):
                continue
            nqn = s.get('NQN') or s.get('nqn')
            if nqn is not None:
                cur = {'nqn': nqn, 'name': s.get('Name') or s.get('name'),
                       'hostnqn': h.get('HostNQN'), 'paths': []}
                out.append(cur)
            for p in s.get('Paths') or s.get('paths') or []:
                if cur is None:
                    continue
                cur['paths'].append({
                    'name': p.get('Name') or p.get('name'),
                    'transport': p.get('Transport') or p.get('transport'),
                    'address': parse_address(p.get('Address') or p.get('address') or ''),
                    'state': p.get('State') or p.get('state'),
                    'ana_state': norm_ana(p.get('ANAState') or p.get('ana_state')) or None})
    return out


def connect_args(nqn, addr, port, host_nqn, host_id, transport='tcp', host_traddr=None,
                 ctrl_loss_tmo=CTRL_LOSS_TMO, reconnect_delay=RECONNECT_DELAY, extra=()):
    """The argv of one nvme connect."""
    cmd = [NVME_CLI, 'connect', '-t', transport, '-a', str(addr), '-s', str(port), '-n', nqn,
           '-q', host_nqn, '-I', host_id]
    if host_traddr:
        cmd += ['-w', str(host_traddr)]
    if reconnect_delay is not None:
        cmd.append('--reconnect-delay=%d' % int(reconnect_delay))
    if ctrl_loss_tmo is not None:
        cmd.append('--ctrl-loss-tmo=%d' % int(ctrl_loss_tmo))
    cmd += list(extra)
    return cmd


def capacity_exceeded(res):
    """True if a dnvtest_io result is NVMe Capacity Exceeded (generic, 0x81): a full pool."""
    try:
        return (res.get('status') == 'failed'
                and int(res.get('nvme_sct', -1)) == SCT_GENERIC
                and int(res.get('nvme_sc', -1)) == SC_CAPACITY_EXCEEDED)
    except (TypeError, ValueError, AttributeError):
        return False


# -- the kernel log ---------------------------------------------------------------------------

KmsgRecord = collections.namedtuple('KmsgRecord', 'level facility seq usec flags msg')
KernelMark = collections.namedtuple('KernelMark', 'seq token text mono')

KLOG_NO_SPACE = 'no_space'
KLOG_PATH = 'path'
KLOG_IO_ERROR = 'io_error'
KLOG_IO_TIMEOUT = 'io_timeout'
KLOG_REMOVED = 'removed'
KLOG_ANA = 'ana'
KLOG_INFO = 'info'
KLOG_OTHER = 'other'
KLOG_CATEGORIES = (KLOG_NO_SPACE, KLOG_PATH, KLOG_IO_ERROR, KLOG_IO_TIMEOUT, KLOG_REMOVED,
                   KLOG_ANA, KLOG_INFO, KLOG_OTHER)
# findings a clean step must not show
KLOG_ERRORS = (KLOG_PATH, KLOG_IO_ERROR, KLOG_IO_TIMEOUT, KLOG_OTHER)

# Kernel texts (drivers/nvme/host/core.c, tcp.c, multipath.c, constants.c; block/blk-core.c).
# Tried in this order; the first that matches names the line's category.
_KLOG_RULES = (
    (KLOG_NO_SPACE, re.compile(r'capacity exceeded|sct 0x0 / sc 0x81\b|critical space allocation',
                               re.I)),
    # what a connect prints, before the error words below can mistake it ("Shutdown timeout");
    # and printk's rate-limit notice ("nvme_log_error: 6 callbacks suppressed"): the kernel
    # prints it at the first call of that function after an interval in which calls were
    # dropped, however long ago that was, so its count belongs to an earlier time (another
    # case, or another user of the shared kernel), never to the line it precedes; the call
    # that printed it logs its own line next, which is classified on its own
    (KLOG_INFO, re.compile(r'new ctrl: |creating \d+ i/o queues|mapped \d+/\d+/\d+'
                           r'|shutdown timeout set to|: \d+ callbacks suppressed$', re.I)),
    # a command of an IO queue (QID 1 and up) that a target held for the host's io_timeout
    # (nvme_tcp_timeout; PCIe's nvme_timeout prints no "type"): what the timer rule says never
    # happens (failover.budget's time at a target), so not a path line; the admin queue's
    # (QID 0: a keep-alive, an identify on a lost path) stay path lines below
    (KLOG_IO_TIMEOUT, re.compile(r'I/O tag \d+ \(\w+\) (?:type \d+ )?opcode 0x[0-9a-f]+ '
                                 r'\([^)]*\) QID [1-9]\d* timeout', re.I)),
    (KLOG_PATH, re.compile(
        r'error recovery|reconnect|failed to connect|connect command failed|timeout|timed out'
        r'|resetting|reset controller|keep[-_]?alive|no usable path|requeuing|failover'
        r'|sct 0x3\b|ana inaccessible|ana transition|ana persistent|asymmetric access'
        r'|transport error|path error|controller is down|ctrl state|offline'
        # a controller's fast_io_fail_tmo ran out (host_cut): its IO fails from now on, each
        # failed IO with a line of its own below
        r'|failfast expired', re.I)),
    (KLOG_IO_ERROR, re.compile(
        r'i/o error|buffer i/o|critical medium|critical target|i/o cmd|write error|read error'
        r'|error, dev |data transfer error|internal error|unrecovered'
        # the multipath head failing an IO because no path is left (multipath.c)
        r'|no available path - failing i/o', re.I)),
    (KLOG_REMOVED, re.compile(r'removing ctrl|deleting ctrl', re.I)),
    (KLOG_ANA, re.compile(r'ana group \d+:', re.I)),
    (KLOG_INFO, re.compile(r'new ctrl|creating \d+ i/o queues|mapped \d+/\d+/\d+|dnvlab mark'
                           r'|disconnected \d+ controller|identifiers changed|ana log', re.I)),
    (KLOG_OTHER, re.compile(r'error|fail|abort|invalid|warn|denied|refused|reject|lost', re.I)),
)


def parse_kmsg(raw):
    """One /dev/kmsg record ("<pri>,<seq>,<usec>,<flags>[,...];<message>\\n[ KEY=v...]") as a
    KmsgRecord, or None."""
    text = raw.decode('utf-8', 'replace') if isinstance(raw, (bytes, bytearray)) else raw
    head, sep, rest = text.partition(';')
    if not sep:
        return None
    fields = head.split(',')
    if len(fields) < 3:
        return None
    try:
        pri, seq, usec = int(fields[0]), int(fields[1]), int(fields[2])
    except ValueError:
        return None
    flags = fields[3] if len(fields) > 3 else ''
    return KmsgRecord(pri & 7, pri >> 3, seq, usec, flags, rest.split('\n', 1)[0])


# block/blk-core.c's line for a failed request: "I/O error, dev <disk>, sector <s> op 0x<op>:(<NAME>)
# flags 0x<flags> ...". On a path device (nvme<i>c<j>n<k>) a readahead read (REQ_RAHEAD: "can
# fail anytime"; the page cache reads the page again without it) is not failed over by the
# multipath head, so a path lost under a buffered reader prints this for a read no application
# saw fail. REQ_RAHEAD is bit 19 of the flags on the lane's kernel (6.18: REQ_OP_BITS 8, then
# FAILFAST_DEV, _TRANSPORT, _DRIVER, SYNC, META, PRIO, NOMERGE, IDLE, INTEGRITY, FUA, PREFLUSH,
# RAHEAD); readahead also sets the three FAILFAST bits (0x700). Only such a line is a path line;
# any other I/O error line stays one.
_READAHEAD_ON_PATH = re.compile(r'I/O error, dev nvme\d+c\d+n\d+, sector \d+ op 0x0:\(READ\) '
                                r'flags 0x([0-9a-fA-F]+)\b')
REQ_RAHEAD = 1 << 19
REQ_FAILFAST_MASK = 0x700


def readahead_on_path(msg):
    """True for the kernel's I/O error line of a readahead read failed on a path device."""
    m = _READAHEAD_ON_PATH.search(msg or '')
    if m is None:
        return False
    flags = int(m.group(1), 16)
    return bool(flags & REQ_RAHEAD) and flags & REQ_FAILFAST_MASK == REQ_FAILFAST_MASK


def classify_kernel_line(msg):
    """The category of a kernel log message about NVMe (KLOG_*), or None for a line that is
    not about NVMe or says nothing the checks use."""
    if not msg or 'nvme' not in msg.lower():
        return None
    if msg.startswith('dnvlab mark '):
        return KLOG_INFO            # the lab's own marks, whatever their text says
    if readahead_on_path(msg):
        return KLOG_PATH
    for cat, rx in _KLOG_RULES:
        if rx.search(msg):
            return cat
    return None


def kernel_findings(msgs):
    """{category: [message]} over the NVMe messages that classify (every category present)."""
    out = {c: [] for c in KLOG_CATEGORIES}
    for m in msgs:
        cat = classify_kernel_line(m)
        if cat is not None:
            out[cat].append(m)
    return out


def kernel_errors(findings):
    """The findings a clean step must not have: path, I/O error and other error lines."""
    return [m for c in KLOG_ERRORS for m in findings.get(c, [])]


class KernelLog:
    """Marks in the kernel log and the NVMe lines after them (/dev/kmsg; root, on the lane)."""

    def __init__(self, path=KMSG):
        self.path = path
        self.warned = False

    def _warn(self, what, e):
        if not self.warned:
            log('WARNING: kernel log %s: %s: %s (kernel log checks are skipped)', self.path,
                what, e)
            self.warned = True

    def records(self):
        """Every record the kernel log still holds, oldest first."""
        _guard_path(self.path)
        out = []
        try:
            fd = os.open(self.path, os.O_RDONLY | os.O_NONBLOCK)
        except OSError as e:
            self._warn('open', e)
            return out
        try:
            while True:
                try:
                    raw = os.read(fd, 16384)
                except BlockingIOError:
                    break
                except BrokenPipeError:
                    continue            # overwritten while read: go on with the next one
                except OSError as e:
                    if e.errno == _errno.EPIPE:
                        continue
                    if e.errno == _errno.EAGAIN:
                        break
                    self._warn('read', e)
                    break
                if not raw:
                    break
                r = parse_kmsg(raw)
                if r is not None:
                    out.append(r)
        finally:
            os.close(fd)
        return out

    def last_seq(self):
        rs = self.records()
        return rs[-1].seq if rs else -1

    def mark(self, text=''):
        """Write "dnvlab mark <token> <text>" to the kernel log; a KernelMark whose seq is that
        line's (or the last record's if it cannot be found)."""
        _guard_path(self.path)
        token = 'dnvlab-%s' % _uuid.uuid4().hex[:12]
        line = ('dnvlab mark %s %s' % (token, text)).strip()[:900] + '\n'
        try:
            fd = os.open(self.path, os.O_WRONLY)
            try:
                os.write(fd, line.encode('utf-8', 'replace'))
            finally:
                os.close(fd)
        except OSError as e:
            self._warn('write', e)
            return KernelMark(self.last_seq(), None, text, time.monotonic())
        seq = -1
        for r in self.records():
            seq = r.seq
            if token in r.msg:
                break
        return KernelMark(seq, token, text, time.monotonic())

    def since(self, mark):
        """The messages after mark (all held if mark is None)."""
        lo = -1 if mark is None else mark.seq
        return [r.msg for r in self.records() if r.seq > lo]

    def findings(self, mark):
        return kernel_findings(self.since(mark))


# -- sysfs ------------------------------------------------------------------------------------

class Sysfs:
    """The kernel's NVMe objects under root (/sys on the lane; a folder in unit tests)."""

    def __init__(self, root=SYSFS):
        self.root = root

    def _p(self, *parts):
        return os.path.join(self.root, *parts)

    def read(self, *parts, default=None):
        try:
            with open(self._p(*parts)) as f:
                return f.read().strip()
        except OSError:
            return default

    def listdir(self, *parts):
        try:
            return sorted(os.listdir(self._p(*parts)))
        except OSError:
            return []

    def multipath(self):
        """True or False from nvme_core's multipath parameter, None if unknown."""
        v = self.read('module', 'nvme_core', 'parameters', 'multipath')
        return None if v is None else v.strip().upper() in ('Y', '1')

    def subsystems(self):
        out = []
        for e in self.listdir('class', 'nvme-subsystem'):
            m = _SUBSYS_RE.match(e)
            if not m:
                continue
            d = ('class', 'nvme-subsystem', e)
            out.append({'name': e, 'instance': int(m.group(1)), 'nqn': self.read(*d, 'subsysnqn'),
                        'iopolicy': self.read(*d, 'iopolicy'),
                        'ctrls': [x for x in self.listdir(*d) if _CTRL_RE.match(x)]})
        return out

    def subsystem(self, nqn):
        for s in self.subsystems():
            if s['nqn'] == nqn:
                return s
        return None

    def ctrl(self, name):
        """A controller nvme<C> as a dict, or None."""
        inst = parse_ctrl_name(name)
        d = ('class', 'nvme', name)
        if inst is None or not os.path.isdir(self._p(*d)):
            return None
        text = self.read(*d, 'address', default='')
        addr = parse_address(text)
        return {'name': name, 'instance': inst, 'nqn': self.read(*d, 'subsysnqn'),
                'transport': self.read(*d, 'transport'), 'address': addr, 'address_text': text,
                'traddr': addr.get('traddr'), 'trsvcid': _num(addr.get('trsvcid')),
                'state': self.read(*d, 'state'), 'cntlid': _num(self.read(*d, 'cntlid')),
                'serial': self.read(*d, 'serial'), 'model': self.read(*d, 'model'),
                'hostnqn': self.read(*d, 'hostnqn'), 'hostid': self.read(*d, 'hostid')}

    def ctrls(self, nqn=None, hostnqn=None):
        out = []
        for e in self.listdir('class', 'nvme'):
            if parse_ctrl_name(e) is None:
                continue
            c = self.ctrl(e)
            if c is None or (nqn is not None and c['nqn'] != nqn):
                continue
            if hostnqn is not None and c['hostnqn'] not in (None, hostnqn):
                continue
            out.append(c)
        return out

    def queue(self, disk):
        out = {}
        for a in QUEUE_ATTRS:
            v = self.read('block', disk, 'queue', a)
            if v is not None:
                out[a] = _num(v)
        return out

    def disk(self, name):
        """A head or path disk under /sys/block as a dict, or None."""
        if not os.path.isdir(self._p('block', name)):
            return None
        size = _num(self.read('block', name, 'size'))
        return {'name': name, 'nsid': _num(self.read('block', name, 'nsid')),
                'uuid': self.read('block', name, 'uuid'),
                'nguid': self.read('block', name, 'nguid'),
                'wwid': self.read('block', name, 'wwid'), 'eui': self.read('block', name, 'eui'),
                'size_bytes': size * 512 if isinstance(size, int) else None,
                'ro': _num(self.read('block', name, 'ro')),
                'ana_state': norm_ana(self.read('block', name, 'ana_state')) or None,
                'ana_grpid': _num(self.read('block', name, 'ana_grpid')),
                'queue': self.queue(name)}

    def paths_of(self, subsys, head):
        """The path disks nvme<subsys>c<C>n<head>, each with its controller's address and
        state."""
        out = []
        for e in self.listdir('block'):
            p = parse_path_name(e)
            if p is None or p[0] != subsys or p[2] != head:
                continue
            d = self.disk(e)
            if d is None:
                continue
            c = self.ctrl('nvme%d' % p[1]) or {}
            d.update({'ctrl': 'nvme%d' % p[1], 'traddr': c.get('traddr'),
                      'trsvcid': c.get('trsvcid'), 'ctrl_state': c.get('state'),
                      'cntlid': c.get('cntlid'), 'serial': c.get('serial'),
                      'model': c.get('model'), 'hostnqn': c.get('hostnqn')})
            out.append(d)
        return out

    def heads(self, nqn):
        """The head disks of subsystem nqn, each with its paths."""
        s = self.subsystem(nqn)
        if s is None:
            return []
        out = []
        for e in self.listdir('block'):
            h = parse_head_name(e)
            if h is None or h[0] != s['instance']:
                continue
            d = self.disk(e)
            if d is None:
                continue
            d['dev'] = '/dev/' + e
            d['subsys'] = s['name']
            d['paths'] = self.paths_of(h[0], h[1])
            out.append(d)
        return out

    def head(self, nqn, nsid):
        for h in self.heads(nqn):
            if h['nsid'] == int(nsid):
                return h
        return None


# -- block devices ----------------------------------------------------------------------------

class AlignedBuffer:
    """A page-aligned buffer (an anonymous mmap) for O_DIRECT IO."""

    def __init__(self, size):
        self.size = max(PAGE_SIZE, -(-int(size) // PAGE_SIZE) * PAGE_SIZE)
        self.mm = mmap.mmap(-1, self.size)

    def put(self, offset, data):
        self.mm[offset:offset + len(data)] = data

    def get(self, n, offset=0):
        """A copy of n bytes."""
        return self.mm[offset:offset + n]

    def pwrite(self, fd, n, offset):
        """os.pwritev of the first n bytes at offset; the bytes written."""
        mv = memoryview(self.mm)
        try:
            part = mv[:n]
            try:
                return os.pwritev(fd, [part], offset)
            finally:
                part.release()
        finally:
            mv.release()

    def pread(self, fd, n, offset):
        """os.preadv of n bytes at offset into the buffer; the bytes read."""
        mv = memoryview(self.mm)
        try:
            part = mv[:n]
            try:
                return os.preadv(fd, [part], offset)
            finally:
                part.release()
        finally:
            mv.release()

    def close(self):
        self.mm.close()


def open_dev(path, write=True, direct=True):
    """An fd of a block device (O_DIRECT) or file. The lane guard first for a device."""
    _guard_path(path)
    flags = (os.O_RDWR if write else os.O_RDONLY) | getattr(os, 'O_CLOEXEC', 0)
    if direct:
        flags |= os.O_DIRECT
    return os.open(path, flags)


def dev_block_size(fd):
    """The logical block size (BLKSSZGET) of a block device; BLOCK_SIZE for a file."""
    if stat.S_ISBLK(os.fstat(fd).st_mode):
        return struct.unpack('i', fcntl.ioctl(fd, BLKSSZGET, struct.pack('i', 0)))[0]
    return BLOCK_SIZE


def dev_size(fd):
    """The size in bytes (BLKGETSIZE64 for a block device)."""
    if stat.S_ISBLK(os.fstat(fd).st_mode):
        return struct.unpack('Q', fcntl.ioctl(fd, BLKGETSIZE64, struct.pack('Q', 0)))[0]
    return os.fstat(fd).st_size


def ioctl_range(fd, request, offset, length):
    """BLKDISCARD or BLKZEROOUT of [offset, offset + length) bytes (raises OSError)."""
    fcntl.ioctl(fd, request, struct.pack('QQ', int(offset), int(length)))


def pread_exact(fd, buf, offset, length):
    """length bytes at offset through buf (an AlignedBuffer), as bytes; OSError on failure or
    a short read."""
    n = buf.pread(fd, length, offset)
    if n != length:
        raise OSError(_errno.EIO, 'short read: %d of %d bytes at %d' % (n, length, offset))
    return buf.get(length)


def write_probe(dev, offset, data, direct=True, fd=None):
    """One O_DIRECT write of data at byte offset: {ok, errno, error, ms, no_space, offset,
    length}. A full pool answers ENOSPC (Capacity Exceeded: BLK_STS_NOSPC). fd: an open
    descriptor of dev to write through (kept open); else dev is opened and closed for the
    write (each close after a write makes udev probe the device again: its watch rule)."""
    out = {'dev': dev, 'offset': int(offset), 'length': len(data), 'ok': False, 'errno': None,
           'error': None, 'no_space': False, 'mono': round(time.monotonic(), 6)}
    t0 = time.monotonic()
    buf = AlignedBuffer(len(data))
    own = fd is None
    try:
        buf.put(0, data)
        if own:
            fd = open_dev(dev, write=True, direct=direct)
        n = buf.pwrite(fd, len(data), int(offset))
        out['ok'] = n == len(data)
        if not out['ok']:
            out['error'] = 'short write: %d of %d bytes' % (n, len(data))
    except OSError as e:
        out['errno'] = e.errno
        out['error'] = '%s (%s)' % (os.strerror(e.errno) if e.errno else e,
                                   _errno.errorcode.get(e.errno, e.errno))
        out['no_space'] = e.errno == _errno.ENOSPC
    finally:
        if own and fd is not None:
            os.close(fd)
        buf.close()
    out['ms'] = round((time.monotonic() - t0) * 1000.0, 3)
    return out


def discard(dev, offset, length, zeroout=False, tool=True, log_file=None):
    """Discard (or, with zeroout, Write Zeroes) [offset, offset + length) bytes of dev with
    blkdiscard (-z for zeroout; the BLKDISCARD / BLKZEROOUT ioctl if the tool is missing or
    tool is False). {ok, via, errno, error, ms, offset, length, zeroout}."""
    out = {'dev': dev, 'offset': int(offset), 'length': int(length), 'zeroout': bool(zeroout),
           'ok': False, 'errno': None, 'error': None, 'via': None,
           'mono': round(time.monotonic(), 6)}
    t0 = time.monotonic()
    if tool and shutil.which(BLKDISCARD_CLI):
        base = [BLKDISCARD_CLI, '-o', str(int(offset)), '-l', str(int(length))]
        if zeroout:
            base.append('-z')
        res = run(base[:1] + ['--force'] + base[1:] + [dev], check=False, log_file=log_file)
        if res.rc != 0 and ('unrecognized option' in res.err or 'invalid option' in res.err):
            res = run(base + [dev], check=False, log_file=log_file)
        out.update(via=BLKDISCARD_CLI, ok=res.ok, rc=res.rc)
        if not res.ok:
            out['errno'] = res.errno
            out['error'] = res.text()
    else:
        out['via'] = 'ioctl'
        fd = None
        try:
            fd = open_dev(dev, write=True, direct=False)
            ioctl_range(fd, BLKZEROOUT if zeroout else BLKDISCARD, offset, length)
            out['ok'] = True
        except OSError as e:
            out['errno'] = e.errno
            out['error'] = str(e)
        finally:
            if fd is not None:
                os.close(fd)
        _append_jsonl(log_file, {'t': round(time.time(), 6), 'ioctl': 'BLKZEROOUT' if zeroout
                                 else 'BLKDISCARD', 'dev': dev, 'offset': offset,
                                 'length': length, 'ok': out['ok'], 'error': out['error']})
    out['ms'] = round((time.monotonic() - t0) * 1000.0, 3)
    log('host: %s %s [%d, +%d) via %s: %s (%.0f ms)', 'zeroout' if zeroout else 'discard', dev,
        offset, length, out['via'], 'ok' if out['ok'] else out['error'], out['ms'])
    return out


def mkfs_ext4(dev, nodiscard=False, log_file=None, timeout=300.0):
    """mkfs.ext4 of dev (by default it discards the whole device first)."""
    cmd = ['mkfs.ext4', '-F', '-q']
    if nodiscard:
        cmd += ['-E', 'nodiscard']
    return run(cmd + [dev], timeout=timeout, log_file=log_file)


def mount(dev, mnt, opts=None, log_file=None):
    os.makedirs(mnt, exist_ok=True)
    return run(['mount'] + (['-o', opts] if opts else []) + [dev, mnt], log_file=log_file)


def umount(mnt, log_file=None, check=True):
    return run(['umount', mnt], log_file=log_file, check=check)


def fstrim(mnt, log_file=None, timeout=300.0):
    """fstrim -v mnt; the bytes it reports trimmed (None if it says no number)."""
    res = run(['fstrim', '-v', mnt], timeout=timeout, log_file=log_file)
    m = re.search(r'(\d+) bytes', res.out)
    return int(m.group(1)) if m else None


# -- the kernel host --------------------------------------------------------------------------

class KernelHost:
    """One host NQN of the lane's kernel NVMe/TCP initiator (native multipath).

    kh = KernelHost.for_world(w)       (the record's 'kernel' host; disconnects at w.close())
    kh.connect_pool(w.record, pool)    a path through every cntlr's listener
    dev = kh.wait_head(nqn, nsid)['dev']
    ...
    kh.close()                          nvme disconnect -n per NQN it connected
    """

    def __init__(self, nqn=names.KERNEL_HOST_NQN, host_id=None, name='kernel', case_dir=None,
                 sysfs=SYSFS, kmsg=KMSG):
        self.nqn = nqn
        self.host_id = host_id or names.nvme_host_id(nqn)
        self.name = name
        self.sys = Sysfs(sysfs)
        self.klog = KernelLog(kmsg)
        self.log_file = os.path.join(case_dir, 'host-%s.jsonl' % name) if case_dir else None
        self.connected = []         # NQNs, in connect order
        self.closed = False

    @classmethod
    def for_world(cls, w, host='kernel', register=True):
        """The record's host (its NQN and host id), logging to <case>/host-<name>.jsonl;
        register: disconnect at w.close(). The caller clears an earlier case's controllers
        (clear_leftovers) before its first connect, on the lane."""
        h = w.record.host(host)
        kh = cls(h.nqn, h.host_id, name=h.name, case_dir=w.dir)
        if register:
            w.on_close(kh.close, 'kernel host %s: disconnect' % h.name)
        return kh

    def __repr__(self):
        return 'KernelHost(%s)' % self.nqn

    def run(self, cmd, **kw):
        kw.setdefault('log_file', self.log_file)
        return run(cmd, **kw)

    def require_multipath(self):
        if self.sys.multipath() is False:
            raise HostError('native NVMe multipath is off on this kernel '
                            '(/sys/module/nvme_core/parameters/multipath): the lab needs one head '
                            'device over the paths through every cntlr')

    # -- connections --------------------------------------------------------------------------

    def ctrls(self, nqn=None):
        """This host's controllers (of nqn)."""
        return self.sys.ctrls(nqn, hostnqn=self.nqn)

    def ctrl_at(self, nqn, addr, port):
        """This host's controller of nqn through addr:port, or None."""
        for c in self.ctrls(nqn):
            if c['traddr'] == str(addr) and str(c['trsvcid']) == str(port):
                return c
        return None

    def leftovers(self):
        """The kernel's controllers whose host NQN is exactly this host's (sysfs)."""
        return [c for c in self.sys.ctrls(hostnqn=self.nqn) if c.get('hostnqn') == self.nqn]

    def clear_leftovers(self, wait_s=15.0):
        """Before a case's first connect: disconnect every controller of this host NQN that an
        earlier case left (a disconnect that failed). It would keep reconnecting for
        ctrl_loss_tmo, connect() would take it as this case's (same host NQN, subsystem NQN,
        address and port), and the kernel would bring it up on the new case's subsystem.
        Returns the names disconnected; HostError if one stays."""
        require_lane()
        left = self.leftovers()
        for c in left:
            log('host %s: controller %s (%s at %s:%s, %s) left by an earlier case: disconnecting '
                'it', self.name, c['name'], c['nqn'], c['traddr'], c['trsvcid'], c['state'])
            self.disconnect_ctrl(c['name'])
        gone = {c['name'] for c in left}
        if gone:
            try:
                common.wait_until(lambda: not [c for c in self.leftovers() if c['name'] in gone],
                                  wait_s, 0.2, 'controllers %s to go' % sorted(gone))
            except TestFail as e:
                raise HostError('host %s: controllers left by an earlier case stay: %s'
                                % (self.name, e))
        return sorted(gone)

    def connect(self, nqn, addr, port, host_traddr=None, ctrl_loss_tmo=CTRL_LOSS_TMO,
                reconnect_delay=RECONNECT_DELAY, expect_fail=False, timeout=30.0, wait_s=15.0,
                extra=()):
        """nvme connect to nqn at addr:port; the controller's name (nvme<C>). An existing
        controller of this host at that address is returned as is. expect_fail: the target
        must refuse (an admission check): returns the CmdResult, raises HostError if it was
        admitted (after disconnecting that controller)."""
        require_lane()
        self.require_multipath()
        have = self.ctrl_at(nqn, addr, port)
        if have is not None and have['state'] != 'deleting':
            if expect_fail:
                raise HostError('%s is already connected to %s at %s:%s (%s): cannot check a '
                                'refusal' % (self.nqn, nqn, addr, port, have['name']))
            return have['name']
        if nqn not in self.connected:
            self.connected.append(nqn)
        res = self.run(connect_args(nqn, addr, port, self.nqn, self.host_id,
                                    host_traddr=host_traddr, ctrl_loss_tmo=ctrl_loss_tmo,
                                    reconnect_delay=reconnect_delay, extra=extra),
                       check=False, timeout=timeout)
        if expect_fail:
            if res.ok:
                c = self.ctrl_at(nqn, addr, port)
                if c is not None:
                    self.disconnect_ctrl(c['name'])
                raise HostError('the connect of %s to %s at %s:%s was admitted; a refusal was '
                                'expected' % (self.nqn, nqn, addr, port), res)
            log('host %s: connect to %s at %s:%s refused as expected: %s', self.name, nqn, addr,
                port, res.text())
            return res
        if not res.ok:
            raise HostError('nvme connect of %s to %s at %s:%s failed: %s'
                            % (self.nqn, nqn, addr, port, res.text()), res)
        c = common.wait_until(lambda: self.ctrl_at(nqn, addr, port), wait_s, 0.1,
                              'controller of %s at %s:%s in sysfs' % (nqn, addr, port))
        log('host %s: connected to %s at %s:%s as %s (cntlid %s, %s)', self.name, nqn, addr, port,
            c['name'], c['cntlid'], c['state'])
        return c['name']

    def connect_pool(self, record, pool, ss=None, cns=None, **kw):
        """A path to subsystem ss (the pool's only one by default) through every cntlr's
        listener (each cntlr's CN address and port), the primary first. cns: only these CN
        names. {cn name: controller name}."""
        p = record.pool(pool)
        sub = record.subsystem(p, ss)
        cntlrs = sorted(p.cntlrs, key=lambda c: (c.role != model.PRIMARY, c.slot))
        out = {}
        for ct in cntlrs:
            cn = record.cn(ct.cn)
            if cns is not None and cn.name not in cns:
                continue
            out[cn.name] = self.connect(sub.nqn, cn.addr, cn.port, **kw)
        return out

    def disconnect(self, nqn, check=False):
        """nvme disconnect -n nqn (every controller of that NQN)."""
        res = self.run([NVME_CLI, 'disconnect', '-n', nqn], check=check)
        if nqn in self.connected and res.ok:
            self.connected.remove(nqn)
        return res

    def disconnect_ctrl(self, ctrl, check=False):
        """nvme disconnect -d nvme<C> (one path)."""
        return self.run([NVME_CLI, 'disconnect', '-d', ctrl], check=check)

    def close(self):
        """Disconnect every NQN this host connected (each tried); the problems met."""
        problems = []
        for nqn in list(reversed(self.connected)):
            try:
                res = self.disconnect(nqn)
                if not res.ok:
                    problems.append(res.text())
            except Exception as e:  # noqa: BLE001 - every disconnect is tried
                problems.append('disconnect %s: %s' % (nqn, e))
        self.closed = True
        return problems

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()
        return False

    # -- namespaces ---------------------------------------------------------------------------

    def head(self, nqn, nsid):
        """The head disk of namespace nsid of nqn (with its paths), or None."""
        return self.sys.head(nqn, nsid)

    def device(self, nqn, nsid):
        """/dev/nvme<S>n<H> of namespace nsid of nqn; HostError if there is none."""
        h = self.head(nqn, nsid)
        if h is None:
            raise HostError('no head device for %s nsid %s on this kernel' % (nqn, nsid))
        return h['dev']

    def wait_head(self, nqn, nsid, timeout=30.0, size=None, paths=None):
        """The head of namespace nsid once it exists with a non-zero size (size: that size in
        bytes) and, if paths is given, that many paths."""
        def ready():
            h = self.head(nqn, nsid)
            if h is None or not h.get('size_bytes'):
                return None
            if size is not None and h['size_bytes'] != int(size):
                return None
            if paths is not None and len(h['paths']) < paths:
                return None
            return h
        return common.wait_until(ready, timeout, 0.2, 'head of %s nsid %s%s' % (
            nqn, nsid, (' (%d bytes)' % size) if size is not None else ''))

    def wait_no_head(self, nqn, nsid, timeout=30.0):
        common.wait_until(lambda: self.head(nqn, nsid) is None, timeout, 0.2,
                          'head of %s nsid %s to go' % (nqn, nsid))

    def paths(self, nqn, nsid):
        h = self.head(nqn, nsid)
        return h['paths'] if h else []

    def ana(self, nqn, nsid):
        """{(traddr, trsvcid): ana_state} per path of namespace nsid."""
        return {(p['traddr'], p['trsvcid']): p['ana_state'] for p in self.paths(nqn, nsid)}

    def ana_by_port(self, nqn, nsid):
        """{port: ana_state} per path (the CNs' ports differ on the lane)."""
        return {p['trsvcid']: p['ana_state'] for p in self.paths(nqn, nsid)}

    def wait_ana(self, nqn, nsid, want, timeout=30.0):
        """Wait until every port of want ({port: state}) shows that ANA state."""
        want = {int(k): norm_ana(v) for k, v in want.items()}

        def ok():
            have = self.ana_by_port(nqn, nsid)
            return have if all(have.get(k) == v for k, v in want.items()) else None
        return common.wait_until(ok, timeout, 0.2, 'ANA states %s of %s nsid %s'
                                 % (want, nqn, nsid))

    def identity(self, nqn, nsid):
        """What the host reads of a namespace (P-42, P-43, P-47, P-48): the head's nsid, uuid,
        nguid, wwid, size and queue limits, and per path its controller's cntlid, serial,
        model, state, ANA state and group, and queue limits."""
        h = self.head(nqn, nsid)
        if h is None:
            raise HostError('no head device for %s nsid %s' % (nqn, nsid))
        return {'dev': h['dev'], 'nsid': h['nsid'], 'uuid': h['uuid'], 'nguid': h['nguid'],
                'wwid': h['wwid'], 'size_bytes': h['size_bytes'], 'queue': h['queue'],
                'paths': [{k: p.get(k) for k in ('name', 'ctrl', 'traddr', 'trsvcid', 'cntlid',
                                                  'serial', 'model', 'ctrl_state', 'ana_state',
                                                  'ana_grpid', 'queue')}
                          for p in h['paths']]}

    # -- nvme-cli reads (evidence) ----------------------------------------------------------

    def nvme_json(self, args, check=True):
        res = self.run([NVME_CLI] + list(args) + ['-o', 'json'], check=check, quiet=True)
        try:
            return json.loads(res.out) if res.out.strip() else None
        except ValueError:
            return None

    def list_subsys(self):
        """`nvme list-subsys -o json` parsed (parse_list_subsys), and the raw object."""
        raw = self.nvme_json(['list-subsys'], check=False)
        return parse_list_subsys(raw) if raw is not None else [], raw

    def id_ns(self, dev):
        return self.nvme_json(['id-ns', dev])

    def id_ctrl(self, ctrl):
        return self.nvme_json(['id-ctrl', '/dev/' + ctrl if not ctrl.startswith('/') else ctrl])

    def ns_descs(self, dev):
        return self.nvme_json(['ns-descs', dev], check=False)


# -- the SPDK host ----------------------------------------------------------------------------

class SpdkHost:
    """The host dnv_tgt process as a host: one bdev_nvme controller per host-facing subsystem,
    with a path through every cntlr.

    sh = SpdkHost.for_world(w)          (detaches at w.close())
    sh.attach_pool(w.record, pool)      -> 'h{sp}{ss}'; bdevs 'h{sp}{ss}n{nsid}'
    sh.wait_bdev(sp, ss, nsid)
    """

    def __init__(self, client, nqn=names.SPDK_HOST_NQN, name=HOST_PROCESS):
        self.client = client
        self.nqn = nqn
        self.name = name
        self.attached = collections.OrderedDict()    # controller -> {nqn, paths [(addr, port)]}

    @classmethod
    def for_world(cls, w, register=True):
        """The host process's client (actor test) and the record's 'spdk' host NQN; register:
        detach its controllers at w.close() (before the process stops)."""
        sh = cls(w.client(HOST_PROCESS, actor=lrpc.TEST), w.record.host('spdk').nqn)
        if register:
            w.on_close(sh.close, 'spdk host: detach')
        return sh

    def __repr__(self):
        return 'SpdkHost(%s)' % self.nqn

    @staticmethod
    def ctrlr_name(sp, ss):
        return names.spdk_host_ctrlr(sp, ss)

    @staticmethod
    def bdev_name(sp, ss, nsid):
        return names.spdk_host_bdev(sp, ss, nsid)

    def attach(self, sp, ss, nqn, paths, **opts):
        """A path to nqn per (addr, port) of paths, all under controller h{sp}{ss}
        (multipath); the controller's name. opts override SPDK_ATTACH_OPTS. A name already
        attached to another NQN raises HostError (bdev_nvme would take the paths as more paths
        of that controller)."""
        name = self.ctrlr_name(sp, ss)
        o = dict(SPDK_ATTACH_OPTS)
        o.update(opts)
        ent = self.attached.setdefault(name, {'nqn': nqn, 'paths': []})
        if ent['nqn'] != nqn:
            raise HostError('spdk host: controller %s is attached to %s, not %s'
                            % (name, ent['nqn'], nqn))
        for addr, port in paths:
            if (str(addr), int(port)) in ent['paths']:
                continue
            self.client.bdev_nvme_attach_controller(name, addr, port, nqn, hostnqn=self.nqn,
                                                    multipath=SPDK_MULTIPATH, **o)
            ent['paths'].append((str(addr), int(port)))
            log('spdk host: %s attached to %s at %s:%s', name, nqn, addr, port)
        return name

    def attach_pool(self, record, pool, ss=None, cns=None, **opts):
        """attach() through every cntlr's listener of the pool (primary first)."""
        p = record.pool(pool)
        sub = record.subsystem(p, ss)
        cntlrs = sorted(p.cntlrs, key=lambda c: (c.role != model.PRIMARY, c.slot))
        paths = []
        for ct in cntlrs:
            cn = record.cn(ct.cn)
            if cns is None or cn.name in cns:
                paths.append((cn.addr, cn.port))
        return self.attach(p.id, sub.id, sub.nqn, paths, **opts)

    def wait_bdev(self, sp, ss, nsid, timeout=30.0, num_blocks=None):
        """The bdev of namespace nsid once it exists (num_blocks: with that size)."""
        name = self.bdev_name(sp, ss, nsid)

        def ready():
            b = self.client.get_bdev(name)
            if b is None or (num_blocks is not None and int(b.get('num_blocks', 0)) != num_blocks):
                return None
            return b
        return common.wait_until(ready, timeout, 0.2, 'bdev %s on the host process' % name)

    def controllers(self, sp, ss):
        return self.client.bdev_nvme_get_controllers(self.ctrlr_name(sp, ss))

    def io_paths(self, sp=None, ss=None, nsid=None):
        """bdev_nvme_get_io_paths (of one namespace bdev if sp, ss and nsid are given)."""
        params = ({'name': self.bdev_name(sp, ss, nsid)}
                  if sp is not None and ss is not None and nsid is not None else None)
        return self.client.call('bdev_nvme_get_io_paths', params)

    def detach(self, sp, ss, addr=None, port=None):
        """Detach controller h{sp}{ss} (one path if addr and port are given)."""
        name = self.ctrlr_name(sp, ss)
        opts = {}
        if addr is not None:
            opts = {'traddr': str(addr), 'trsvcid': str(port)}
        self.client.bdev_nvme_detach_controller(name, **opts)
        ent = self.attached.get(name)
        if ent is not None:
            if opts:
                ent['paths'] = [x for x in ent['paths'] if x != (str(addr), int(port))]
            if not opts or not ent['paths']:
                self.attached.pop(name, None)

    def close(self, gone_s=DETACH_GONE_S):
        """Detach every controller attached here (each tried; the process may be gone), then
        wait until bdev_nvme lists none of them: a detach answers before its controller is torn
        down, and a host process stopped meanwhile (World.close stops it right after this) can
        abort in its shutdown (an assertion, "spdk_for_each_channel: could not find io_device",
        when it stops 250 ms after a detach)."""
        problems = []
        detached = []
        for name in list(self.attached):
            try:
                self.client.bdev_nvme_detach_controller(name)
                detached.append(name)
            except Exception as e:  # noqa: BLE001
                if not lrpc.is_not_found(e):
                    problems.append('detach %s: %s' % (name, lrpc.err_text(e)))
            self.attached.pop(name, None)
        deadline = time.monotonic() + gone_s
        for name in detached:
            try:
                while self.client.get_nvme_controller(name) is not None:
                    if time.monotonic() >= deadline:
                        problems.append('controller %s still listed %.0f s after its detach'
                                        % (name, gone_s))
                        break
                    time.sleep(0.1)
            except Exception:  # noqa: BLE001 - the process is gone: nothing to wait for
                break
        try:
            self.client.close()
        except Exception:  # noqa: BLE001
            pass
        return problems

    def write(self, bdev, lba, nblocks=1, seed=1, timeout_ms=30000):
        """One dnvtest_io write; the result with 'no_space' (Capacity Exceeded)."""
        res = self.client.call('dnvtest_io', {'bdev': bdev, 'op': 'write',
                                              'offset_blocks': int(lba),
                                              'num_blocks': int(nblocks), 'seed': int(seed),
                                              'timeout_ms': int(timeout_ms)})
        res['no_space'] = capacity_exceeded(res)
        return res
