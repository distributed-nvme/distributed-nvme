# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Faults for the failover cases: a process killed, stopped and continued, started again;
packets dropped between named endpoints; error, delay and holding bdevs over a node's bdev.
Test tools, run only on the lane; the pure parts (the nftables rules, the bdev RPCs'
parameters, the worker's timeline) are tested in lab/tests/unit/test_faults.py.

Processes (the machines of the World: a node's dnv_tgt and the Go agents beside it):

  kill(w, name)       kill -9 of node name's machine (a crash or a power loss): its agents, then
                      its dnv_tgt (World.kill); the flows' clients of it dropped; the worker's
                      timeline gets "fault"
  stop(w, name)       SIGSTOP of the machine, its agents and its dnv_tgt: they answer nothing
                      and keep their sockets open, so the kernel keeps buffering for them (a hung
                      node, not a dead one)
  cont(w, name)       SIGCONT, dnv_tgt first
  restart(w, name)    the machine started again (World.start: dnv_tgt with its role's start-up
                      config, then its agents over their local stores, each waited for)

Packets (nftables, the table "inet dnvtest" of the mirror harness's Firewall, which
scripts/vm/clean.sh deletes after an aborted run): one chain on the input hook, priority -10;
on the loopback every packet passes it once.

  Firewall.drop_port(p)          tcp dport p drop; tcp sport p drop (every peer of a listener,
                                 on every address of the VM: a caller without --addrs)
  Firewall.drop_listener(a, p)   ip daddr a tcp dport p drop; ip saddr a tcp sport p drop: the
                                 listener at a:p cut from every peer, and nothing else on the
                                 VM that uses port p (takeover d, whose world has --addrs)
  Firewall.drop_pair(a, p)       ip saddr a tcp dport p counter drop; ip daddr a tcp sport p
                                 counter drop: the node at address a cut from the listener at
                                 port p only, both ways; needs --addrs (one loopback address
                                 per process: a CN agent's legs then leave from its own
                                 address, World.agent_command), else every process shares
                                 127.0.0.1 and the rule cuts them all
  Firewall.hits()                {rule: packets} of every counting rule (drop_pair's), from
                                 one listing of the table (rule_hits): a rule that matched
                                 nothing shows 0
  Firewall.restore()             delete the table (also at World.close); a table it made that
                                 is still listed after the delete is a problem it returns

The table acts on the whole VM (one network stack for every host, process and distro on the
lane): a case adds rules only between its own ports and addresses and restores at its end.

Bdevs (test tools, actor "test"; the lab never deletes a foreign bdev it did not make):

  wrap_side(w, pool, leg, kind)  the leg's DN agent asked, through its wrap file (the test
                                 hook --test-wrap-file), for an error bdev (EE_<side alias>)
                                 or a delay bdev (dnv-{c}-{dn}-dl-{sp}-{side}, every latency 0)
                                 over the side: the agent makes it before the side's export,
                                 again after a restart, and exports it in the side's place. Ask
                                 before the side's first export (a create_pool prefill);
                                 unwrap_side() takes the entry out of the file (a wrapper that
                                 stands stays until the side goes)
  wrap_bdev(w, pool, leg, kind)  that wrapper's name
  inject_error(...)              bdev_error_inject_error {name, io_type, error_type, num}
  set_delay(...)                 bdev_delay_update_latency per latency type
  hold_bdev(w, node, base)       bdev_passthru_create {base_bdev_name, name: "labhold"}: a
                                 claim from outside the lab (teardown_ladder part c)
  release_hold(w, node)          bdev_passthru_delete {name}

Connections (host_cut (d)):

  kernel_conns(kh, addr, port)   the local ports of the kernel NVMe/TCP host's established
                                 connections to addr:port (ss: sockets no process owns)
  reset_kernel_conns(kh, a, p)   ss -K of exactly those sockets: each is aborted with a TCP
                                 reset, so the kernel host loses its controller to a:p at once
                                 and reconnects after its reconnect delay (a connection lost
                                 without a controller reset: an nvme reset first disables the
                                 controller, which the target completes only once its IO
                                 drained); the lab's own host and CN port only
  reset_process_conns(w, n, a, p)  ss -K of process n's own connections to a:p (takeover d:
                                 the host process's paths to a CN whose packets are dropped,
                                 at its keep-alive timeout, which SPDK's initiator does not act
                                 on by itself; with state syn-sent, once the drops end, its
                                 connects still backing off from the cut)

Worker timeline (the "fault", "promote", "fence_begin" ... events): event(w, name, **kw)
appends {event, mono, t, ...} to w.worker_timeline. The CN agents' own timelines are their logs'
"cn timeline" records: agent_events(w, node, since) reads them from a mark (World.agent_mark) as
the same events, {event, mono, t, sp, term, ...}: t the record's wall time and mono that time on
the lab's monotonic clock (one machine: the failover timings merge them with the worker's
timeline); agent_rpcs(w, node, since) reads its "tgt rpc" records (its dnv_tgt calls, each
written once answered). EventHold(w, node, event, fn) is a hold of a CN agent at a timeline
event (its test hooks' hold folder, World.hold): once the agent reached it, fn() runs, then
the agent goes on, so that a case acts at exactly that point of a converge.
"""

import datetime
import re
import shutil
import subprocess
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import names
from . import rpc as lrpc
import common  # noqa: E402  (mirror/test/harness)
from common import TestFail, log  # noqa: E402

NFT = 'nft'
SS = 'ss'
FAMILY = 'inet'
TABLE = 'dnvtest'           # mirror/test/harness/test_nvmf.py's Firewall; scripts/vm/clean.sh
CHAIN = 'input'
CHAIN_PRIORITY = -10

HOLD_BDEV = 'labhold'       # teardown_ladder (c): a passthru made by hand over a leg bdev
DELAY_PREFIX = 'labdelay-'
ERROR_PREFIX = 'EE_'        # bdev_error_create names its bdev EE_<base> (vbdev_error.c)
LATENCY_TYPES = ('avg_read', 'avg_write', 'p99_read', 'p99_write')
ERROR_TYPES = ('failure', 'pending', 'corrupt_data', 'nomem')
IO_TYPES = ('read', 'write', 'unmap', 'flush', 'write_zeroes', 'reset', 'all')


# -- the worker's timeline (pure) ----------------------------------------------------------------

def timeline(w):
    """The worker's timeline of World w (made on first use)."""
    tl = getattr(w, 'worker_timeline', None)
    if tl is None:
        tl = []
        w.worker_timeline = tl
    return tl


def event(w, name, mono=None, **kw):
    """Append event name to the worker's timeline; its monotonic time."""
    e = {'event': name, 'mono': round(time.monotonic() if mono is None else mono, 6),
         't': round(time.time(), 6), 'actor': 'worker'}
    e.update(kw)
    timeline(w).append(e)
    return e['mono']


MSG_TIMELINE = 'cn timeline'    # the CN agent's record of a timeline event (agent/cnagent)


def record_wall(rec):
    """The wall time (seconds) of an agent log record's "time" (RFC 3339, as slog writes it),
    or None."""
    t = rec.get('time')
    if not isinstance(t, str) or not t:
        return None
    m = re.match(r'^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(\.\d+)?(Z|[+-]\d\d:\d\d)$', t)
    if m is None:
        return None
    tz = '+00:00' if m.group(3) == 'Z' else m.group(3)
    base = datetime.datetime.fromisoformat(m.group(1) + tz)
    return base.timestamp() + (float(m.group(2)) if m.group(2) else 0.0)


def timeline_events(records, offset=None):
    """The timeline events of an agent's log records ("cn timeline"): {event, t, mono, sp,
    cntlr, term, actor: 'agent', ...the record's other attributes}; mono = t - offset (offset:
    wall minus monotonic time on this machine, now by default). Pure."""
    if offset is None:
        offset = time.time() - time.monotonic()
    out = []
    for rec in records:
        if rec.get('msg') != MSG_TIMELINE or not rec.get('event'):
            continue
        t = record_wall(rec)
        if t is None:
            continue
        e = {k: v for k, v in rec.items() if k not in ('time', 'level', 'msg', 'sp_id',
                                                        'cntlr_id')}
        e.update(event=rec['event'], t=round(t, 6), mono=round(t - offset, 6), actor='agent',
                 sp=rec.get('sp_id'), cntlr=rec.get('cntlr_id'))
        out.append(e)
    return out


def agent_events(w, node, since=0, sp=None):
    """The CN agent's timeline events from its log's mark since (World.agent_mark) on, of pool
    sp (an id or a hex16 key) or of every pool."""
    evs = timeline_events(w.agent_records(node, since))
    if sp is not None:
        key = names.hex16(sp) if isinstance(sp, int) else str(sp)
        evs = [e for e in evs if e.get('sp') == key]
    return evs


_CODE = re.compile(r'\(code (-?\d+)\)\s*$')


def error_of(text):
    """{'message', 'code'} of an agent's record of a failed dnv_tgt call (agent/tgt's error
    text "<method>: <message> (code <n>)"; code None when the text names none: a call that did
    not answer)."""
    m = _CODE.search(str(text or ''))
    return {'message': str(text or ''), 'code': int(m.group(1)) if m else None}


def records_between(w, node, since=0, until=None):
    """The JSON records of node's agent log from mark since up to mark until (World.agent_mark;
    None: its end)."""
    if until is None:
        return w.agent_records(node, since)
    from . import world as world_mod
    try:
        with open(w.agent_log_path(node), 'rb') as f:
            f.seek(since or 0)
            data = f.read(max(0, int(until) - int(since or 0)))
    except OSError:
        return []
    return world_mod.log_records(data.decode(errors='replace'))


def agent_rpcs(w, node, since=0, methods=None, until=None):
    """The agent's dnv_tgt calls from its log's mark since on (up to mark until: None, its end)
    ("tgt rpc" records: a mutating call at the info level, a read only when it failed):
    [{method, params, error, ms, t}], of methods only when given. A call's record is written
    once it is answered."""
    out = []
    for rec in records_between(w, node, since, until):
        if rec.get('msg') != 'tgt rpc':
            continue
        if methods is not None and rec.get('method') not in methods:
            continue
        x = {'method': rec.get('method'), 'params': rec.get('params') or {},
             'ms': rec.get('duration_ms'), 't': record_wall(rec)}
        if rec.get('error'):
            x['error'] = error_of(rec.get('error'))
        if 'result' in rec:
            x['result'] = rec.get('result')
        out.append(x)
    return out


class EventHold(threading.Thread):
    """A hold of CN node's agent at timeline event (World.hold: its hold folder) for pool sp:
    once the agent reached it, fn() runs (its answer in .result, its exception in .error), then
    the agent goes on (World.unhold). settle_s: a pause between the reach and fn(), for the
    other slices of the pool to reach the same event."""

    def __init__(self, w, node, event, fn, sp=None, timeout=120.0, settle_s=0.0):
        threading.Thread.__init__(self, name='hold-%s-%s' % (node, event), daemon=True)
        self.w, self.node, self.event, self.fn = w, node, event, fn
        self.sp, self.timeout, self.settle_s = sp, timeout, settle_s
        self.reached = None
        self.result = None
        self.error = None
        w.hold(node, event)

    def run(self):
        try:
            self.w.wait_reached(self.node, self.event, sp=self.sp, timeout=self.timeout)
            self.reached = time.monotonic()
            if self.settle_s:
                time.sleep(self.settle_s)
            self.result = self.fn()
        except BaseException as e:  # noqa: BLE001 - read by the caller
            self.error = e
        finally:
            self.w.unhold(self.node, self.event)

    def release(self):
        """Let the agent go on (the hold not reached, or the case ending)."""
        self.w.unhold(self.node, self.event)


# -- nftables rules (pure) -----------------------------------------------------------------------

def port_rules(port):
    """The rules that drop every TCP packet to or from port."""
    port = int(port)
    return ['tcp dport %d drop' % port, 'tcp sport %d drop' % port]


def listener_rules(addr, port):
    """The rules that drop every TCP packet to or from the listener at addr:port, in both
    directions, and no other packet of that port (another address's listener on it, a peer's
    connection from it)."""
    _check_addr(addr)
    port = int(port)
    return ['ip daddr %s tcp dport %d drop' % (addr, port),
            'ip saddr %s tcp sport %d drop' % (addr, port)]


def pair_rules(addr, port):
    """The rules that drop the TCP packets between address addr and the listener at port, in
    both directions (a node cut from one listener only). Both count what they drop
    (Firewall.hits), so that a case tells a rule that matched from one that matched nothing."""
    _check_addr(addr)
    port = int(port)
    return ['ip saddr %s tcp dport %d counter drop' % (addr, port),
            'ip daddr %s tcp sport %d counter drop' % (addr, port)]


_HANDLE = re.compile(r'\s+# handle \d+$')


def rule_hits(listing, rule):
    """The packets the counting rule dropped, read from listing, the text of `nft list table`
    (or of `nft -a list table`), which lists the rule's word "counter" as "counter packets N
    bytes M" and nothing else of it changed: N, summed over every line that lists the rule.
    None when the rule has no counter or the listing does not hold it. Pure."""
    words = str(rule).split()
    if words.count('counter') != 1:
        return None
    i = words.index('counter')
    head, tail = ' '.join(words[:i]), ' '.join(words[i + 1:])
    pat = re.compile('^%scounter packets (\\d+) bytes \\d+%s$'
                     % (re.escape(head + ' ') if head else '',
                        re.escape(' ' + tail) if tail else ''))
    total = None
    for ln in (listing or '').splitlines():
        m = pat.match(_HANDLE.sub('', ' '.join(ln.split())))
        if m:
            total = (total or 0) + int(m.group(1))
    return total


def _check_addr(addr):
    parts = str(addr).split('.')
    if len(parts) != 4 or not all(p.isdigit() and 0 <= int(p) <= 255 for p in parts):
        raise ValueError('not an IPv4 address: %r' % (addr,))


def setup_cmds(family=FAMILY, table=TABLE, chain=CHAIN, priority=CHAIN_PRIORITY):
    """The nft commands that make the table and its input chain (each argv, as the harness's)."""
    return [[NFT, 'add table %s %s' % (family, table)],
            [NFT, 'add chain %s %s %s { type filter hook input priority %d ; policy accept ; }'
             % (family, table, chain, priority)]]


def rule_cmd(rule, family=FAMILY, table=TABLE, chain=CHAIN):
    return [NFT, 'add rule %s %s %s %s' % (family, table, chain, rule)]


def delete_cmd(family=FAMILY, table=TABLE):
    return [NFT, 'delete table %s %s' % (family, table)]


def list_cmd(family=FAMILY, table=TABLE):
    return [NFT, 'list table %s %s' % (family, table)]


def _run(argv, check_rc=True):
    r = subprocess.run(argv, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    if check_rc and r.returncode != 0:
        raise TestFail('%s failed (%d): %s' % (' '.join(argv), r.returncode, r.stdout.strip()))
    return r


class Firewall:
    """Drops by nftables rules in the table inet dnvtest (see the module's docstring)."""

    def __init__(self, run=_run):
        self._run = run
        self.rules = []
        self.made = False

    @classmethod
    def for_world(cls, w):
        """A Firewall that restores at w.close(), after removing what an aborted run left."""
        w.require_test_vm()
        if shutil.which(NFT) is None:
            raise TestFail('nft is not installed on the lane (scripts/vm-setup.sh installs '
                           'nftables)')
        fw = cls()
        fw.restore()
        w.on_close(fw.restore, 'firewall: restore')
        return fw

    def _ensure(self):
        if not self.made:
            for argv in setup_cmds():
                self._run(argv)
            self.made = True

    def _add(self, rules, what):
        self._ensure()
        for rule in rules:
            self._run(rule_cmd(rule))
            self.rules.append(rule)
        log('firewall: %s (%s)', what, '; '.join(rules))

    def drop_port(self, port):
        self._add(port_rules(port), 'dropping every packet of tcp port %d' % int(port))

    def drop_listener(self, addr, port):
        self._add(listener_rules(addr, port), 'dropping every packet of the listener %s:%d'
                  % (addr, int(port)))

    def drop_pair(self, addr, port):
        self._add(pair_rules(addr, port), 'dropping the packets between %s and port %d'
                  % (addr, int(port)))

    def hits(self):
        """{rule: packets} for every rule of this Firewall that counts, from one listing of the
        table (rule_hits); packets None for a rule the listing does not hold (the table gone,
        or a listing that failed). {} and no listing when no rule counts."""
        counting = [r for r in self.rules if 'counter' in r.split()]
        if not counting:
            return {}
        r = self._run(list_cmd(), check_rc=False)
        listing = (getattr(r, 'stdout', '') or '') if getattr(r, 'returncode', 1) == 0 else ''
        return {rule: rule_hits(listing, rule) for rule in counting}

    def restore(self):
        """Delete the table (nothing if it is not there: the first call of for_world, after a
        run that left none). The problems ([] when restored): a table this Firewall made that
        the delete did not remove (still listed after it) would keep its drops on the whole VM
        for the rest of the suite, so World.close and the caller report it."""
        r = self._run(delete_cmd(), check_rc=False)
        had = list(self.rules)
        out = []
        if self.made or had:
            rc = getattr(r, 'returncode', 0)
            if rc != 0:
                left = self._run(list_cmd(), check_rc=False)
                if getattr(left, 'returncode', 1) == 0:
                    out.append('%s failed (%d): %s; the table is still there with %d rules (%s)'
                               % (' '.join(delete_cmd()), rc,
                                  (getattr(r, 'stdout', '') or '').strip(), len(had),
                                  '; '.join(had)))
        if out:
            log('firewall: NOT restored: %s', out[0])
            return out
        if had:
            log('firewall: restored (%d rules removed)', len(had))
        self.rules = []
        self.made = False
        return out


# -- the kernel host's connections (ss) -----------------------------------------------------------

_ENDPOINT = re.compile(r'^(\[?[0-9A-Fa-f.:]+\]?):(\d+)$')


def kernel_sockets(ss_text, addr, port):
    """[(local address, local port)] of the sockets in `ss -tnpH state established` output
    that go to addr:port and that no process owns (no users: field: sockets the kernel made for
    itself, as its NVMe/TCP host does for each queue of a controller). A process's socket (the
    host process's, a CN's) carries its users:(...) and is never listed."""
    out = []
    for ln in (ss_text or '').splitlines():
        if 'users:' in ln:
            continue
        eps = [m for m in (_ENDPOINT.match(t) for t in ln.split()) if m]
        if len(eps) < 2:
            continue
        local, peer = eps[0], eps[1]
        if peer.group(1).strip('[]') == str(addr) and int(peer.group(2)) == int(port):
            out.append((local.group(1).strip('[]'), int(local.group(2))))
    return sorted(set(out))


_PID = re.compile(r'\bpid=(\d+)\b')


def process_sockets(ss_text, addr, port, pid):
    """[(local address, local port)] of the sockets in `ss -tnpH state established` output that
    go to addr:port and that process pid owns (pid=<pid> in its users:(...) field): the host
    process's connections to a CN's listener, say. The kernel's own sockets (no users: field)
    and every other process's are never listed."""
    out = []
    for ln in (ss_text or '').splitlines():
        if 'users:' not in ln or int(pid) not in [int(x) for x in _PID.findall(ln)]:
            continue
        eps = [m for m in (_ENDPOINT.match(t) for t in ln.split()) if m]
        if len(eps) < 2:
            continue
        local, peer = eps[0], eps[1]
        if peer.group(1).strip('[]') == str(addr) and int(peer.group(2)) == int(port):
            out.append((local.group(1).strip('[]'), int(local.group(2))))
    return sorted(set(out))


def kernel_socket_ports(ss_text, addr, port):
    """The local ports of kernel_sockets()."""
    return sorted(lp for _la, lp in kernel_sockets(ss_text, addr, port))


def kill_cmd(addr, port, local_port, local_addr=None, state='established'):
    """ss -K of the one TCP socket local_addr:local_port -> addr:port in state (an ss state
    name: established, syn-sent...)."""
    return [SS, '-K', '-t', '-n', 'state', state,
            'src', '%s:%d' % (local_addr or addr, int(local_port)),
            'dst', '%s:%d' % (addr, int(port))]


def kernel_conns(kh, addr, port):
    """[(local address, local port)] of the kernel host's connections to addr:port (see the
    docstring)."""
    res = kh.run([SS, '-t', '-n', '-p', '-H', 'state', 'established'], quiet=True)
    return kernel_sockets(res.out, addr, port)


def reset_kernel_conns(kh, addr, port):
    """Abort every connection of the kernel host to addr:port with a TCP reset (ss -K, one
    socket at a time, each named by both ends): the local ports reset and the time. TestFail
    if there was none, or one is left."""
    socks = kernel_conns(kh, addr, port)
    if not socks:
        raise TestFail('no kernel connection to %s:%s to reset' % (addr, port))
    t = time.monotonic()
    for la, lp in socks:
        kh.run(kill_cmd(addr, port, lp, la), quiet=True)
    left = [x for x in kernel_conns(kh, addr, port) if x in socks]
    if left:
        raise TestFail('kernel connections to %s:%s still established after ss -K: %s'
                       % (addr, port, left))
    log('fault: %d kernel connections to %s:%s reset (ss -K)', len(socks), addr, port)
    return {'ports': sorted(lp for _la, lp in socks), 'mono': t}


def reset_process_conns(w, name, addr, port, state='established', run=_run):
    """Abort every connection of process name to addr:port in state (established, or syn-sent:
    its connects still waiting for an answer) with ss -K, one socket at a time, each named by
    both ends: {'ports', 'mono'}. The process sees its socket fail at once, as if the peer had
    reset it. TestFail if one is left; none at all is not a failure (the process had no such
    connection)."""
    pid = w.proc(name).pid if w.proc(name) is not None else None
    if pid is None:
        raise TestFail('%s: no process to reset the connections of' % name)
    listing = [SS, '-t', '-n', '-p', '-H', 'state', state]
    socks = process_sockets(run(listing).stdout, addr, port, pid)
    t = time.monotonic()
    for la, lp in socks:
        run(kill_cmd(addr, port, lp, la, state), check_rc=False)
    left = [x for x in process_sockets(run(listing).stdout, addr, port, pid) if x in socks]
    if left:
        raise TestFail('%s: connections to %s:%s still %s after ss -K: %s'
                       % (name, addr, port, state, left))
    log('fault: %d %s connections of %s to %s:%s reset (ss -K)', len(socks), state, name,
        addr, port)
    return {'ports': sorted(lp for _la, lp in socks), 'mono': t}


# -- processes ---------------------------------------------------------------------------------

def _forget_clients(w, name):
    """Drop the flows' clients of node name (their connections died with the process)."""
    for reg in (getattr(w, '_flow_clients', None) or {}).values():
        reg.reset(name)


def _machine_nodes(w, name):
    """The nodes whose agents run beside node name's dnv_tgt (its machine)."""
    nodes_of = getattr(w, 'nodes_of', None)
    tgt_of = getattr(w, 'tgt_of', None)
    if nodes_of is None or tgt_of is None:
        return [name]
    return list(nodes_of(tgt_of(name)))


def kill(w, name, kind='kill', tgt_first=False):
    """kill -9 of node name's machine, its agents and then its dnv_tgt (World.kill; tgt_first:
    its dnv_tgt first, for a kill timed inside one of its RPCs); the time of the fault (worker
    timeline "fault")."""
    t = event(w, 'fault', kind=kind, node=name)
    if tgt_first:
        w.kill(name, tgt_first=True)
    else:
        w.kill(name)
    _forget_clients(w, name)
    log('fault: %s killed (kill -9 of %s)', name,
        'its dnv_tgt and then its agents' if tgt_first else 'its agents and its dnv_tgt')
    return t


def stop(w, name, agents=True):
    """SIGSTOP of node name's machine (hung, its sockets open): its agents (agents True), then
    its dnv_tgt; the time of the fault. A SIGCONT is also registered for w.close(): registered
    after the hosts' cleanups, it runs before them, so that a case failing while the machine is
    stopped does not leave the kernel host's disconnect (and the host process's detach) waiting
    on a stopped target."""
    t = event(w, 'fault', kind='stop', node=name)
    nodes = [n for n in (_machine_nodes(w, name) if agents and hasattr(w, 'pause_agent')
                         else ()) if w.agent_alive(n)]
    for n in nodes:
        w.pause_agent(n)
    w.pause(name)
    w.on_close(lambda: _cont_quietly(w, name, nodes), 'SIGCONT %s' % name)
    log('fault: %s stopped (SIGSTOP%s)', name, ' with its agents' if nodes else '')
    return t


def _cont_quietly(w, name, nodes=()):
    """SIGCONT at close (a running or gone process: nothing to do); never a close problem."""
    try:
        w.resume(name)
    except OSError:
        pass
    for n in nodes:
        try:
            w.resume_agent(n)
        except OSError:
            pass
    return []


def cont(w, name, agents=True):
    """SIGCONT of node name's machine: its dnv_tgt, then its agents; the time."""
    w.resume(name)
    if agents and hasattr(w, 'resume_agent'):
        for n in _machine_nodes(w, name):
            w.resume_agent(n)
    t = event(w, 'cont', node=name)
    log('fault: %s continued (SIGCONT)', name)
    return t


def restart(w, name):
    """Start node name's machine again (World.start: dnv_tgt with its role's start-up config,
    then its agents over their local stores, each waited for until its startup pass is over);
    the seconds the start took."""
    _forget_clients(w, name)
    t0 = time.monotonic()
    w.start(name)
    event(w, 'restart', node=name)
    return time.monotonic() - t0


# -- bdevs over a node's bdev (pure parameters, then the calls) ------------------------------------

def error_create_params(base):
    return {'base_name': base}


def error_bdev_name(base):
    return ERROR_PREFIX + base


def error_inject_params(name, io_type='write', error_type='failure', num=1, nvme_sct=None,
                        nvme_sc=None):
    if io_type not in IO_TYPES:
        raise ValueError('io_type %r' % (io_type,))
    if error_type not in ERROR_TYPES:
        raise ValueError('error_type %r' % (error_type,))
    p = {'name': name, 'io_type': io_type, 'error_type': error_type, 'num': int(num)}
    if nvme_sct is not None:
        p['nvme_sct'] = int(nvme_sct)
    if nvme_sc is not None:
        p['nvme_sc'] = int(nvme_sc)
    return p


def delay_create_params(base, name, read_us=0, write_us=0):
    """bdev_delay_create's parameters (microseconds; p99 = avg)."""
    return {'base_bdev_name': base, 'name': name, 'avg_read_latency': int(read_us),
            'p99_read_latency': int(read_us), 'avg_write_latency': int(write_us),
            'p99_write_latency': int(write_us)}


def delay_update_params(name, latency_type, latency_us):
    if latency_type not in LATENCY_TYPES:
        raise ValueError('latency_type %r' % (latency_type,))
    return {'delay_bdev_name': name, 'latency_type': latency_type,
            'latency_us': int(latency_us)}


def passthru_params(base, name=HOLD_BDEV):
    return {'base_bdev_name': base, 'name': name}


def _client(w, node):
    return w.client(node, actor=lrpc.TEST)


def _call(w, node, method, params):
    c = _client(w, node)
    try:
        return c.call(method, params)
    finally:
        c.close()


def delay_bdev_name(c, dn, sp, side):
    """The DN agent's delay wrapper over a side: dnv-{c}-{dn}-dl-{sp}-{side}."""
    return '%s-%s-%s-dl-%s-%s' % (names.DM_PREFIX, names.hex16(c), names.hex16(dn),
                                  names.hex16(sp), names.hex16(side))


def _side_of(w, pool, leg):
    r = w.record
    p = r.pool(pool)
    lg = r.leg(p, getattr(leg, 'id', leg))
    d = r.dn(lg.side.dn)
    return r, p, lg, d, names.side_alias(r.cluster, d.id, p.id, lg.side.id)


def wrap_bdev(w, pool, leg, kind):
    """The name of the DN agent's wrapper of kind ('error', 'delay') over leg's side."""
    r, p, lg, d, alias = _side_of(w, pool, leg)
    if kind == 'error':
        return error_bdev_name(alias)
    if kind == 'delay':
        return delay_bdev_name(r.cluster, d.id, p.id, lg.side.id)
    raise ValueError('kind %r' % (kind,))


def wrap_side(w, pool, leg, kind='delay', read_us=0, write_us=0):
    """Ask leg's DN agent, through its wrap file, for a wrapper of kind ('error', 'delay') over
    the side: made at its next converge before the side's export, and exported in its place.
    Ask before the side's first export (a delay wrapper starts at latency 0: set_delay once it
    stands, read_us and write_us included). (DN name, side alias, wrapping bdev)."""
    r, p, lg, d, alias = _side_of(w, pool, leg)
    bdev = wrap_bdev(w, p, lg, kind)
    entries = dict(w.wraps(d.name))
    entries[alias] = {'kind': kind}
    w.set_wraps(d.name, entries)
    if read_us or write_us:
        log('%s: the delay of %s (read %d us, write %d us) is set once the wrapper stands',
            d.name, bdev, read_us, write_us)
    log('%s: side %s asked to be exported through %s bdev %s', d.name, alias, kind, bdev)
    return d.name, alias, bdev


def unwrap_side(w, dname, alias, bdev=None, kind='delay'):
    """Take side alias's entry out of DN dname's wrap file: a wrapper made since stays until the
    side is deleted (the agent deletes it before the side's lvol)."""
    entries = dict(w.wraps(dname))
    if entries.pop(alias, None) is not None:
        w.set_wraps(dname, entries)


def inject_error(w, node, bdev, io_type='write', error_type='failure', num=1, **kw):
    return _call(w, node, 'bdev_error_inject_error',
                 error_inject_params(bdev, io_type, error_type, num, **kw))


def set_delay(w, node, bdev, latency_us, types=('avg_write', 'p99_write')):
    for t in types:
        _call(w, node, 'bdev_delay_update_latency', delay_update_params(bdev, t, latency_us))


def hold_bdev(w, node, base, name=HOLD_BDEV):
    """A passthru made by hand over bdev base on node (it claims base: a mirror cannot open
    it for writing); its name."""
    _call(w, node, 'bdev_passthru_create', passthru_params(base, name))
    event(w, 'hold_bdev', node=node, base=base, bdev=name)
    return name


def release_hold(w, node, name=HOLD_BDEV):
    """Delete the hand-made passthru (gone already is fine)."""
    try:
        _call(w, node, 'bdev_passthru_delete', {'name': name})
    except lrpc.RpcError as e:
        if not lrpc.is_not_found(e):
            raise


def wait_gone(w, node, bdev, timeout=30.0):
    """Wait until bdev is no longer listed on node."""
    c = _client(w, node)
    try:
        common.wait_until(lambda: c.get_bdev(bdev) is None, timeout, 0.2,
                          'bdev %s on %s to go' % (bdev, node))
    finally:
        c.close()
