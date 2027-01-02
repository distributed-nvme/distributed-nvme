# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The lab's JSON-RPC client: python/dnv_rpc.py's Client, with every call recorded.

RecordingClient(sock, node, log) is a dnv_rpc.Client (so it has the dnv_mirror_* and
dnv_concat_* calls) whose call() records every request in the node's RpcLog: one JSON line per
call in <case>/rpc-<node>.jsonl, with the time, the node, the actor (who issued it: the
worker, a check, a process start-up), the method, the params (bitmaps elided), the result or
the error, and the duration. These files hold the lab's own calls; the agents' calls, from which
their RPC sequences and the takeover timings are read, are the "tgt rpc" records of the agents'
logs.

Read-only mode. READ_METHODS are the methods that change nothing. In a client's read-only
mode (`with client.reads_only(): ...`) any other method is refused before it is sent: the call
raises WriteRefused and is recorded with "refused": true, so a check that must only read cannot
write. RpcLog.mark() and RpcLog.writes_since(mark) tell after the fact whether a client wrote.

Twins. A client is used by one thread at a time. For a step that overlaps several RPCs over
one client (helper threads, one per slice, say), each helper thread wraps its work in
`with client.twinned(unlock=lock): ...`: in that thread every call of the client goes over a
twin, a second connection to the same socket with the same node, log, actor, timeout and
read-only mode, which releases `lock` while it waits for an answer (so that the helpers run
their own code one at a time, under the lock, and only their RPCs overlap).

Typed calls (each a thin wrapper of call() with SPDK's parameter names) cover the lvol store,
nvmf, bdev_nvme, bdev and dnv_gate methods the lab uses (dnv_stripe's are dnv_rpc.Client's);
get_* helpers answer None for an object that does not exist instead of raising. errno_of() and
is_errno() read the negative errno that SPDK, the fork and dnv's modules put in an error's code
(or, for an answer coded -32602 "invalid params", in its message text).
"""

import collections
import contextlib
import errno
import json
import os
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
import dnv_rpc  # noqa: E402
from dnv_rpc import RpcError  # noqa: E402,F401

# Methods that change nothing in the target. A converge with nothing to do calls only these.
READ_METHODS = frozenset([
    'rpc_get_methods',
    'spdk_get_version',
    'dnv_tgt_get_info',
    'dnv_tgt_probe_bdev',
    'bdev_get_bdevs',
    'bdev_get_iostat',
    'bdev_nvme_get_controllers',
    'bdev_nvme_get_io_paths',
    'bdev_lvol_get_lvstores',
    'bdev_lvol_get_lvols',
    'bdev_lvol_get_lvstore_used_clusters',
    'bdev_lvol_get_allocated_clusters',
    'dnv_mirror_get',
    'dnv_concat_get',
    'dnv_gate_get',
    'dnv_stripe_get',
    'dnv_stripe_view_get',
    'dnv_blk4k_get',
    'nvmf_get_subsystems',
    'nvmf_get_transports',
    'nvmf_subsystem_get_controllers',
    'nvmf_subsystem_get_listeners',
    'nvmf_subsystem_get_qpairs',
])

# Actors (the "actor" field of a record)
AGENT = 'agent'          # the World's own client of a node (World.rpc), as the checks use it
WORKER = 'worker'        # the worker (flows)
START = 'start'          # process start-up (world)
TEST = 'test'            # checks and test tools

JSONRPC_INVALID_PARAMS = -32602
JSONRPC_METHOD_NOT_FOUND = -32601
JSONRPC_INTERNAL_ERROR = -32603

ELIDE_KEYS = frozenset(['bitmap', 'data', 'psk', 'dhchap_key', 'dhchap_ctrlr_key'])
ELIDE_STR_LEN = 512             # a longer string anywhere in params is elided too
RESULT_LOG_MAX = 64 * 1024      # a longer result (as JSON) is logged as its size only
MEMORY_RECORDS = 200000         # records an RpcLog keeps in memory


class WriteRefused(Exception):
    """A non-read method called in a client's read-only mode (not sent)."""

    def __init__(self, node, method):
        Exception.__init__(self, '%s: %s refused: the client is in read-only mode' % (node, method))
        self.node = node
        self.method = method


# -- errno helpers ------------------------------------------------------------------------------

_STRERROR = {}
for _name in dir(errno):
    if _name.startswith('E'):
        _v = getattr(errno, _name)
        if isinstance(_v, int):
            _STRERROR.setdefault(os.strerror(_v), _v)


def errno_of(exc):
    """The positive errno an RPC error carries, or None.

    SPDK and dnv's modules answer most errors with the negative errno as the code; some
    answer -32602 with the errno's text (strerror) as the message."""
    if not isinstance(exc, dnv_rpc.RpcError):
        return None
    code = exc.code
    if isinstance(code, int) and -4096 < code < 0:
        return -code
    if code == JSONRPC_INVALID_PARAMS and exc.message:
        msg = exc.message.strip()
        if msg in _STRERROR:
            return _STRERROR[msg]
    return None


def is_errno(exc, *errnos):
    """True if exc is an RPC error carrying one of errnos (positive values: errno.EBUSY...)."""
    e = errno_of(exc)
    return e is not None and e in errnos


def is_not_found(exc):
    """True for the answers a lookup of a missing object gets: -ENODEV or -ENOENT, or -32602
    with a "not found" text (nvmf: "Subsystem with NQN '...' not found")."""
    if not isinstance(exc, dnv_rpc.RpcError):
        return False
    if is_errno(exc, errno.ENODEV, errno.ENOENT):
        return True
    msg = (exc.message or '').lower()
    return exc.code == JSONRPC_INVALID_PARAMS and (
        'not found' in msg or 'does not exist' in msg or 'no such' in msg)


def is_nvme_controller_missing(exc):
    """True for bdev_nvme_get_controllers' answer to a name it does not know: -EINVAL with
    "Controller <name> does not exist". Only for that lookup: elsewhere -EINVAL refuses."""
    return (is_errno(exc, errno.EINVAL)
            and 'does not exist' in (getattr(exc, 'message', None) or ''))


def is_remove_host_timeout(exc):
    """True for nvmf_subsystem_remove_host's answer when its timeout_ms ran out before the
    host's controllers were gone: -32603 "Timeout reached during host removal"
    (spdk-26.09/lib/nvmf/nvmf_rpc.c). Not an error: the caller polls the controllers."""
    return (isinstance(exc, dnv_rpc.RpcError) and exc.code == JSONRPC_INTERNAL_ERROR
            and 'timeout' in (exc.message or '').lower())


def is_method_missing(exc):
    """True if the target has no such method (a module not linked into this dnv_tgt)."""
    return isinstance(exc, dnv_rpc.RpcError) and exc.code == JSONRPC_METHOD_NOT_FOUND


def err_text(exc):
    if isinstance(exc, dnv_rpc.RpcError):
        return '%s (code %s)' % (exc.message, exc.code)
    return '%s: %s' % (type(exc).__name__, exc)


# -- the log ------------------------------------------------------------------------------------

def _elide(v, key=None):
    if key in ELIDE_KEYS and v is not None:
        return '<elided %d chars>' % len(v) if isinstance(v, str) else '<elided>'
    if isinstance(v, dict):
        return {k: _elide(x, k) for k, x in v.items()}
    if isinstance(v, (list, tuple)):
        return [_elide(x) for x in v]
    if isinstance(v, str) and len(v) > ELIDE_STR_LEN:
        return '<elided %d chars>' % len(v)
    return v


class RpcLog:
    """The RPC record of one node: <path> (JSON lines, appended and flushed per call) and the
    last MEMORY_RECORDS records in memory (without results). Thread-safe: every client of the
    node (the World's, the worker's, a check's) writes to the same RpcLog.

    A record: {"seq", "t" (wall clock, s), "mono" (time.monotonic() at the start), "ms",
    "node", "actor", "method", "params", and "result" or "error" {code, message}, or
    "refused": true}.

    A call is recorded once it is answered. A test that must act while a call is in flight
    (the campaign's kill inside an RPC, timed from its request) adds a send hook (on_send):
    fn(rec, params), run in the calling thread right before every call of any client of the node
    is sent; rec holds its method and mono.
    """

    def __init__(self, path, node):
        self.path = path
        self.node = node
        self._lock = threading.Lock()
        self._seq = 0
        self._f = None
        self.records = collections.deque(maxlen=MEMORY_RECORDS)
        self.send_hooks = []
        if path:
            os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
            self._f = open(path, 'a', buffering=1)

    def close(self):
        with self._lock:
            if self._f:
                self._f.close()
                self._f = None

    def add(self, rec, result=None, with_result=False):
        with self._lock:
            self._seq += 1
            rec['seq'] = self._seq
            rec['node'] = self.node
            self.records.append(dict(rec))
            if self._f:
                line = dict(rec)
                if with_result:
                    try:
                        text = json.dumps(result)
                    except (TypeError, ValueError):
                        text = json.dumps(repr(result))
                    if len(text) > RESULT_LOG_MAX:
                        line['result_elided_bytes'] = len(text)
                    else:
                        line['result'] = result
                self._f.write(json.dumps(line, sort_keys=True) + '\n')
            return self._seq

    def on_send(self, fn):
        """Run fn(rec, params) right before each call is sent (the class's docstring); fn."""
        with self._lock:
            self.send_hooks.append(fn)
        return fn

    def off_send(self, fn):
        with self._lock:
            if fn in self.send_hooks:
                self.send_hooks.remove(fn)

    def sending(self, rec, params):
        with self._lock:
            hooks = list(self.send_hooks)
        for fn in hooks:
            fn(rec, params)

    def mark(self):
        """A position in the record: the sequence number of the last call."""
        with self._lock:
            return self._seq

    def since(self, mark, actor=None):
        """The in-memory records after mark (of one actor if given), in order."""
        with self._lock:
            return [r for r in self.records if r['seq'] > mark
                    and (actor is None or r.get('actor') == actor)]

    def writes_since(self, mark, actor=None):
        """The records after mark whose method is not a read (refused ones included)."""
        return [r for r in self.since(mark, actor) if r['method'] not in READ_METHODS]

    def methods_since(self, mark, actor=None, writes_only=False):
        rs = self.writes_since(mark, actor) if writes_only else self.since(mark, actor)
        return [r['method'] for r in rs]


# -- the client ---------------------------------------------------------------------------------

def _params(**kwargs):
    return {k: v for k, v in kwargs.items() if v is not None}


def listen_address(addr, port, trtype='tcp', adrfam='ipv4'):
    """An nvmf listen address object."""
    return {'trtype': trtype, 'adrfam': adrfam, 'traddr': addr, 'trsvcid': str(port)}


class RecordingClient(dnv_rpc.Client):
    """dnv_rpc.Client of one node whose every call is recorded in an RpcLog.

    node: the node's name ('dn1', 'cn_a', 'host'...); log: its RpcLog (None: a private one in
    memory only); actor: recorded with each call; log_reads: False records only the methods
    that are not reads (a polling thread). Not thread-safe (like dnv_rpc.Client): one per
    thread; the RpcLog may be shared."""

    def __init__(self, sock, node, log=None, timeout=60.0, actor=AGENT, log_reads=True):
        dnv_rpc.Client.__init__(self, sock, timeout)
        self.node = node
        self.log = log if log is not None else RpcLog(None, node)
        self.actor = actor
        self.log_reads = log_reads
        self.read_only = False
        self.unlock = None              # a twin's lock, released while a call waits (twinned)
        self._tl = threading.local()    # the calling thread's twin, if any (twinned)

    def __repr__(self):
        return 'RecordingClient(%s, %s, actor=%s)' % (self.node, self.sock, self.actor)

    def twin(self, unlock=None):
        """A client of its own for a helper thread: another connection to the same socket, with
        this one's node, log, actor, timeout, reads and read-only mode; it releases unlock (a
        lock the helper holds) while a call waits for its answer and is recorded (its 'ms' and
        'seq' never count the wait to take the lock back)."""
        t = RecordingClient(self.sock, self.node, self.log, timeout=self.timeout,
                            actor=self.actor, log_reads=self.log_reads)
        t.read_only = self.read_only
        t.unlock = unlock
        return t

    @contextlib.contextmanager
    def twinned(self, unlock=None):
        """Within the block, in the calling thread only, every call of this client goes over a
        twin (twin(unlock)), closed at the end."""
        t = self.twin(unlock)
        self._tl.twin = t
        try:
            yield t
        finally:
            self._tl.twin = None
            t.close()

    @contextlib.contextmanager
    def timeout_at_least(self, seconds):
        """Within the block, the per-call timeout of the client the calling thread's calls go
        over (its twin within twinned(), else this one) is at least seconds; a client without a
        timeout keeps none."""
        c = getattr(self._tl, 'twin', None) or self
        old = c.timeout
        c.timeout = None if old is None else max(old, seconds)
        try:
            yield self
        finally:
            c.timeout = old

    @contextlib.contextmanager
    def reads_only(self):
        """Within the block, refuse every method that is not in READ_METHODS."""
        old = self.read_only
        self.read_only = True
        try:
            yield self
        finally:
            self.read_only = old

    @contextlib.contextmanager
    def as_actor(self, actor):
        """Within the block, record calls under another actor."""
        old = self.actor
        self.actor = actor
        try:
            yield self
        finally:
            self.actor = old

    def call(self, method, params=None):
        twin = getattr(self._tl, 'twin', None)
        if twin is not None:
            return twin.call(method, params)
        is_read = method in READ_METHODS
        rec = {'t': round(time.time(), 6), 'mono': round(time.monotonic(), 6),
               'actor': self.actor, 'method': method,
               'params': _elide(params) if params is not None else None}
        if self.read_only and not is_read:
            rec['refused'] = True
            rec['ms'] = 0.0
            self.log.add(rec)
            raise WriteRefused(self.node, method)
        record = self.log_reads or not is_read
        if self.log.send_hooks:
            self.log.sending(rec, params)
        if self.unlock is None:
            return self._send(method, params, rec, record)
        # a twin's call: its helper's lock released while the call runs; the call is timed
        # and recorded before the lock is taken back, which may wait for another helper's code
        self.unlock.release()
        try:
            return self._send(method, params, rec, record)
        finally:
            self.unlock.acquire()

    def _send(self, method, params, rec, record):
        """dnv_rpc.Client.call; its duration and answer in rec, added to the log if record."""
        t0 = time.monotonic()
        try:
            result = dnv_rpc.Client.call(self, method, params)
        except dnv_rpc.RpcError as e:
            rec['ms'] = round((time.monotonic() - t0) * 1000.0, 3)
            rec['error'] = {'code': e.code, 'message': e.message}
            if record:
                self.log.add(rec)
            raise
        except BaseException as e:
            rec['ms'] = round((time.monotonic() - t0) * 1000.0, 3)
            rec['error'] = {'code': None, 'message': '%s: %s' % (type(e).__name__, e)}
            if record:
                self.log.add(rec)
            raise
        rec['ms'] = round((time.monotonic() - t0) * 1000.0, 3)
        if record:
            self.log.add(rec, result, with_result=True)
        return result

    # -- lookups that answer None for a missing object ----------------------------------------

    def _get_one(self, method, params):
        try:
            res = self.call(method, params)
        except dnv_rpc.RpcError as e:
            if is_not_found(e):
                return None
            raise
        if isinstance(res, list):
            return res[0] if res else None
        return res

    # -- bdev ---------------------------------------------------------------------------------

    def bdev_get_bdevs(self, name=None, timeout_ms=None):
        return self.call('bdev_get_bdevs', _params(name=name, timeout_ms=timeout_ms) or None)

    def get_bdev(self, name):
        """The bdev named (or aliased) name, or None."""
        return self._get_one('bdev_get_bdevs', {'name': name})

    def bdev_get_iostat(self, name=None):
        """bdev_get_iostat of one bdev (or every bdev): SPDK v26.09 takes {names: [...]}
        (schema.yaml), and refuses {name} with -32603 "spdk_json_decode_object failed"."""
        return self.call('bdev_get_iostat', {'names': [name]} if name is not None else None)

    def bdev_aio_create(self, name, filename, block_size=None, fallocate=None, readonly=None,
                        uuid=None):
        return self.call('bdev_aio_create', _params(name=name, filename=filename,
                                                    block_size=block_size, fallocate=fallocate,
                                                    readonly=readonly, uuid=uuid))

    def bdev_aio_delete(self, name):
        return self.call('bdev_aio_delete', {'name': name})

    # -- lvol (the fork) ----------------------------------------------------------------------

    def bdev_lvol_set_options(self, zero_on_allocate=None):
        return self.call('bdev_lvol_set_options', _params(zero_on_allocate=zero_on_allocate))

    def bdev_lvol_create_lvstore(self, bdev_name, lvs_name, cluster_sz=None, clear_method=None,
                                 md_size=None, max_growable_size=None,
                                 num_md_pages_per_cluster_ratio=None):
        """Returns the new store's UUID."""
        return self.call('bdev_lvol_create_lvstore', _params(
            bdev_name=bdev_name, lvs_name=lvs_name, cluster_sz=cluster_sz,
            clear_method=clear_method, md_size=md_size, max_growable_size=max_growable_size,
            num_md_pages_per_cluster_ratio=num_md_pages_per_cluster_ratio))

    def bdev_lvol_load_lvstore(self, bdev_name, force_recover=None):
        return self.call('bdev_lvol_load_lvstore', _params(bdev_name=bdev_name,
                                                           force_recover=force_recover))

    def bdev_lvol_unload_lvstore(self, lvs_name=None, uuid=None, abandon=None):
        return self.call('bdev_lvol_unload_lvstore', _params(lvs_name=lvs_name, uuid=uuid,
                                                             abandon=abandon))

    def bdev_lvol_delete_lvstore(self, lvs_name=None, uuid=None):
        return self.call('bdev_lvol_delete_lvstore', _params(lvs_name=lvs_name, uuid=uuid))

    def bdev_lvol_get_lvstores(self, lvs_name=None, uuid=None):
        return self.call('bdev_lvol_get_lvstores', _params(lvs_name=lvs_name, uuid=uuid) or None)

    def get_lvstore(self, lvs_name):
        """The listed store named lvs_name, or None."""
        return self._get_one('bdev_lvol_get_lvstores', {'lvs_name': lvs_name})

    def bdev_lvol_get_lvols(self, lvs_name=None, lvs_uuid=None):
        try:
            return self.call('bdev_lvol_get_lvols', _params(lvs_name=lvs_name,
                                                            lvs_uuid=lvs_uuid) or None)
        except dnv_rpc.RpcError as e:
            if (lvs_name or lvs_uuid) and is_not_found(e):
                return []
            raise

    def bdev_lvol_create(self, lvol_name, size_in_mib, lvs_name=None, uuid=None,
                         thin_provision=None, clear_method=None):
        """Returns the new lvol's UUID (also its bdev's name)."""
        return self.call('bdev_lvol_create', _params(
            lvol_name=lvol_name, size_in_mib=size_in_mib, lvs_name=lvs_name, uuid=uuid,
            thin_provision=thin_provision, clear_method=clear_method))

    def bdev_lvol_delete(self, name):
        return self.call('bdev_lvol_delete', {'name': name})

    def bdev_lvol_grow_lvstore(self, lvs_name=None, uuid=None):
        return self.call('bdev_lvol_grow_lvstore', _params(lvs_name=lvs_name, uuid=uuid))

    def bdev_lvol_get_lvstore_used_clusters(self, lvs_name=None, uuid=None, start_cluster=None,
                                            max_ranges=None):
        """One page of the store's used clusters (bitmap.used_clusters pages through all of
        them)."""
        return self.call('bdev_lvol_get_lvstore_used_clusters', _params(
            lvs_name=lvs_name, uuid=uuid, start_cluster=start_cluster, max_ranges=max_ranges))

    def bdev_lvol_get_allocated_clusters(self, name, start_cluster=None, max_ranges=None):
        """One page of the lvol's allocated clusters (bitmap.allocated_clusters pages through
        all of them)."""
        return self.call('bdev_lvol_get_allocated_clusters', _params(
            name=name, start_cluster=start_cluster, max_ranges=max_ranges))

    def bdev_lvol_hydrate(self, name, start_cluster, num_clusters):
        """Copy the parent's data into the clusters of the range the lvol does not map (fork
        changes 52, 53); {cluster_size, start_cluster, num_clusters, unallocated_clusters}."""
        return self.call('bdev_lvol_hydrate', {'name': name, 'start_cluster': start_cluster,
                                               'num_clusters': num_clusters})

    def bdev_lvol_detach_parent_bdev(self, name, parent=None):
        """Make an esnap clone a thin lvol without a parent; parent: the guard (the
        external snapshot's id the caller saw)."""
        return self.call('bdev_lvol_detach_parent_bdev', _params(name=name, parent=parent))

    def bdev_lvol_snapshot(self, lvol_name, snapshot_name):
        return self.call('bdev_lvol_snapshot', {'lvol_name': lvol_name,
                                                'snapshot_name': snapshot_name})

    def bdev_lvol_clone(self, snapshot_name, clone_name):
        return self.call('bdev_lvol_clone', {'snapshot_name': snapshot_name,
                                             'clone_name': clone_name})

    # -- nvmf ---------------------------------------------------------------------------------

    def nvmf_create_transport(self, trtype='TCP', **opts):
        p = {'trtype': trtype}
        p.update(_params(**opts))
        return self.call('nvmf_create_transport', p)

    def nvmf_get_transports(self):
        return self.call('nvmf_get_transports')

    def nvmf_create_subsystem(self, nqn, serial_number=None, model_number=None,
                              allow_any_host=None, ana_reporting=None, min_cntlid=None,
                              max_cntlid=None, max_namespaces=None):
        return self.call('nvmf_create_subsystem', _params(
            nqn=nqn, serial_number=serial_number, model_number=model_number,
            allow_any_host=allow_any_host, ana_reporting=ana_reporting, min_cntlid=min_cntlid,
            max_cntlid=max_cntlid, max_namespaces=max_namespaces))

    def nvmf_delete_subsystem(self, nqn):
        return self.call('nvmf_delete_subsystem', {'nqn': nqn})

    def nvmf_get_subsystems(self, nqn=None):
        return self.call('nvmf_get_subsystems', _params(nqn=nqn) or None)

    def get_subsystem(self, nqn):
        """The subsystem nqn, or None."""
        return self._get_one('nvmf_get_subsystems', {'nqn': nqn})

    def nvmf_subsystem_add_ns(self, nqn, bdev_name, nsid=None, uuid=None, nguid=None,
                              anagrpid=None):
        """Returns the namespace's nsid."""
        return self.call('nvmf_subsystem_add_ns', {'nqn': nqn, 'namespace': _params(
            bdev_name=bdev_name, nsid=nsid, uuid=uuid, nguid=nguid, anagrpid=anagrpid)})

    def nvmf_subsystem_remove_ns(self, nqn, nsid):
        return self.call('nvmf_subsystem_remove_ns', {'nqn': nqn, 'nsid': nsid})

    def nvmf_subsystem_add_listener(self, nqn, addr, port, ana_state=None):
        return self.call('nvmf_subsystem_add_listener', _params(
            nqn=nqn, listen_address=listen_address(addr, port), ana_state=ana_state))

    def nvmf_subsystem_remove_listener(self, nqn, addr, port):
        return self.call('nvmf_subsystem_remove_listener', {
            'nqn': nqn, 'listen_address': listen_address(addr, port)})

    def nvmf_subsystem_listener_set_ana_state(self, nqn, addr, port, ana_state, anagrpid=None):
        return self.call('nvmf_subsystem_listener_set_ana_state', _params(
            nqn=nqn, listen_address=listen_address(addr, port), ana_state=ana_state,
            anagrpid=anagrpid))

    def nvmf_subsystem_add_host(self, nqn, host):
        return self.call('nvmf_subsystem_add_host', {'nqn': nqn, 'host': host})

    def nvmf_subsystem_remove_host(self, nqn, host, timeout_ms=None):
        """Answers once no controller of host is listed, or times out (then poll)."""
        return self.call('nvmf_subsystem_remove_host', _params(nqn=nqn, host=host,
                                                               timeout_ms=timeout_ms))

    def nvmf_subsystem_get_controllers(self, nqn):
        return self.call('nvmf_subsystem_get_controllers', {'nqn': nqn})

    def nvmf_subsystem_get_listeners(self, nqn):
        return self.call('nvmf_subsystem_get_listeners', {'nqn': nqn})

    def nvmf_subsystem_get_qpairs(self, nqn):
        return self.call('nvmf_subsystem_get_qpairs', {'nqn': nqn})

    # -- bdev_nvme ----------------------------------------------------------------------------

    def bdev_nvme_set_options(self, **opts):
        return self.call('bdev_nvme_set_options', _params(**opts))

    def bdev_nvme_attach_controller(self, name, traddr, trsvcid, subnqn, hostnqn=None,
                                    trtype='tcp', adrfam='ipv4', hostaddr=None, multipath=None,
                                    **opts):
        """Returns the list of the namespace bdevs it created."""
        p = _params(name=name, trtype=trtype, adrfam=adrfam, traddr=traddr,
                    trsvcid=str(trsvcid), subnqn=subnqn, hostnqn=hostnqn, hostaddr=hostaddr,
                    multipath=multipath)
        p.update(_params(**opts))
        return self.call('bdev_nvme_attach_controller', p)

    def bdev_nvme_detach_controller(self, name, **opts):
        p = {'name': name}
        p.update(_params(**opts))
        return self.call('bdev_nvme_detach_controller', p)

    def bdev_nvme_get_controllers(self, name=None):
        return self.call('bdev_nvme_get_controllers', _params(name=name) or None)

    def get_nvme_controller(self, name):
        """The bdev_nvme controller entry name, or None.

        bdev_nvme_get_controllers answers a name it does not know with -EINVAL "Controller
        <name> does not exist" (spdk-26.09/module/bdev/nvme/bdev_nvme_rpc.c), which
        is_not_found() does not take (an -EINVAL is a refusal everywhere else): here, and
        only here, that answer means "gone"."""
        try:
            res = self.call('bdev_nvme_get_controllers', {'name': name})
        except dnv_rpc.RpcError as e:
            if is_not_found(e) or is_nvme_controller_missing(e):
                return None
            raise
        if isinstance(res, list):
            return res[0] if res else None
        return res

    # -- dnv_mirror, dnv_concat: dnv_rpc.Client's calls, plus lookups -------------------------

    def get_mirror(self, name):
        """The mirror's status object, or None."""
        return self._get_one('dnv_mirror_get', {'name': name})

    def get_concat(self, name):
        """The concat's status object, or None."""
        return self._get_one('dnv_concat_get', {'name': name})

    def get_blk4k(self, name):
        """The dnv_blk4k adapter's status object (blk4k/design/DESIGN.md), or None."""
        return self._get_one('dnv_blk4k_get', {'name': name})

    # -- dnv_gate (gate/design/DESIGN.md section 8) -------------------------------------------

    def dnv_gate_create(self, name, num_blocks, uuid=None, block_size=None, base=None,
                        hold_on_error=None, hold_deadline_ms=None, hold_sc=None,
                        queue_limit=None, lease_group=None, lease_term=None,
                        hold_on_no_space=None):
        return self.call('dnv_gate_create', _params(
            name=name, num_blocks=num_blocks, uuid=uuid, block_size=block_size, base=base,
            hold_on_error=hold_on_error, hold_deadline_ms=hold_deadline_ms, hold_sc=hold_sc,
            queue_limit=queue_limit, lease_group=lease_group, lease_term=lease_term,
            hold_on_no_space=hold_on_no_space))

    def dnv_gate_delete(self, name):
        return self.call('dnv_gate_delete', {'name': name})

    def dnv_gate_attach(self, name, base, read_only=None):
        return self.call('dnv_gate_attach', _params(name=name, base=base, read_only=read_only))

    def dnv_gate_suspend(self, name, deadline_ms, action, nvme_sct=None, nvme_sc=None):
        """Returns {queued, drain_ms} once the base is closed."""
        return self.call('dnv_gate_suspend', _params(name=name, deadline_ms=deadline_ms,
                                                     action=action, nvme_sct=nvme_sct,
                                                     nvme_sc=nvme_sc))

    def dnv_gate_resume(self, name, base=None, read_only=None):
        """Returns {replayed}."""
        return self.call('dnv_gate_resume', _params(name=name, base=base, read_only=read_only))

    def dnv_gate_set_mode(self, name, mode, nvme_sct=None, nvme_sc=None):
        return self.call('dnv_gate_set_mode', _params(name=name, mode=mode, nvme_sct=nvme_sct,
                                                      nvme_sc=nvme_sc))

    def dnv_gate_set_lease(self, name, lease_group=None, lease_term=None, clear=None):
        """Returns {lost}."""
        return self.call('dnv_gate_set_lease', _params(name=name, lease_group=lease_group,
                                                       lease_term=lease_term, clear=clear))

    def dnv_gate_set_options(self, name, hold_on_error=None, hold_deadline_ms=None,
                             hold_sc=None, queue_limit=None, hold_on_no_space=None):
        return self.call('dnv_gate_set_options', _params(
            name=name, hold_on_error=hold_on_error, hold_deadline_ms=hold_deadline_ms,
            hold_sc=hold_sc, queue_limit=queue_limit, hold_on_no_space=hold_on_no_space))

    def dnv_gate_get(self, name=None):
        return self.call('dnv_gate_get', _params(name=name) or None)

    def get_gate(self, name):
        """The gate's status object, or None."""
        return self._get_one('dnv_gate_get', {'name': name})

    # -- dnv_stripe (stripe/design/DESIGN.md section 10): dnv_rpc.Client's calls, plus a lookup

    def get_stripe(self, name):
        """The stripe's status object, or None (dnv_stripe_get answers an unknown name with
        -ENODEV)."""
        return self._get_one('dnv_stripe_get', {'name': name})
