#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Stand-in for the parts the mirror treats as contracts (CONTRACTS.md 3-5).

This is the simplest agent that meets the contracts, for tests only:

DN side (CONTRACTS.md 3):
  - the target starts with dup_host_policy restrict_per_listener (set
    before framework_start_init) and every subsystem has allow_any_host off;
  - each primary (cntlr) uses its own host NQN; its Host ID is the one its
    SPDK process generated at start, the same across reconnects;
  - a fence for term t stores t (in a JSON file standing in for the DN
    agent's durable store), adds the new host, removes every old host with
    nvmf_subsystem_remove_host and confirms only when no controller of an
    old host is listed (after a removal timeout it keeps polling);
  - after a DN restart only the host of the stored term is allowed.

Primary side (CONTRACTS.md 4): bdev_nvme_set_options with timeout_us 0,
action_on_timeout none, bdev_retry_count 0 before any attach; each
controller attached with ctrlr_loss_timeout_sec 30, reconnect_delay_sec 1,
fast_io_fail_timeout_sec 0, a numeric IP address and the primary's host NQN.

CN agent (CONTRACTS.md 5): fence before start, start with the fenced legs
and the term, report a refused start with the missing leg UUIDs, wait one
lease (+ margin) after the last fence confirmation before opening the gate,
give data bitmaps (token 0 after a start, and whenever a mirror asks), and
re-add failed legs on request.

The stand-in's data map is "the regions the test has written" (or all
regions) - there is no lvol store in these tests.
"""

import sys
sys.dont_write_bytecode = True

import json
import os
import re
import threading
import time

import common
from common import TestFail, check, log
import spdk_proc

NQN_PREFIX = 'nqn.2026-12.io.dnv'
LOCALHOST = '127.0.0.1'
UUID_RE = re.compile(r'[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}')
MISSING_MARK = 'healthy legs missing:'

# CONTRACTS.md 4
NVME_GLOBAL_OPTS = {'timeout_us': 0, 'action_on_timeout': 'none', 'bdev_retry_count': 0}
NVME_CTRLR_OPTS = {'ctrlr_loss_timeout_sec': 30, 'reconnect_delay_sec': 1,
                   'fast_io_fail_timeout_sec': 0}


def host_nqn(primary_name):
    return '%s:host.%s' % (NQN_PREFIX, primary_name)


def leg_nqn(dn_name, leg_name):
    return '%s:%s.%s' % (NQN_PREFIX, dn_name, leg_name)


class FenceError(TestFail):
    pass


class StartRefused(TestFail):
    """dnv_mirror_start refused; missing = leg UUIDs named by the error."""

    def __init__(self, message, missing):
        TestFail.__init__(self, 'start refused: %s' % message)
        self.rpc_message = message
        self.missing = missing


# ---------------------------------------------------------------------------
# DN (target process + DN agent)
# ---------------------------------------------------------------------------

class LegSpec:
    """One namespace a DN exports: malloc or aio (file) base, optionally under an error bdev."""

    def __init__(self, name, size_mb=64, error=False, backend='malloc', path=None):
        self.name = name
        self.size_mb = size_mb
        self.error = error
        self.backend = backend
        self.path = path


class DN:
    def __init__(self, name, proc, port, state_dir):
        self.name = name
        self.proc = proc
        self.port = port
        self.legs = {}           # leg name -> {'nqn', 'base', 'bdev', 'spec'}
        self.specs = []
        self.stored_term = 0
        self.allowed_host = None
        self.last_confirm = None
        self.state_file = os.path.join(state_dir, '%s.dn_state.json' % name)

    def client(self, timeout=60.0):
        return self.proc.client(timeout)

    # -- durable state of the DN agent (CONTRACTS.md 3, items 3 and 4) -------

    def _save_state(self):
        os.makedirs(os.path.dirname(self.state_file), exist_ok=True)
        tmp = self.state_file + '.tmp'
        with open(tmp, 'w') as f:
            json.dump({'term': self.stored_term, 'host': self.allowed_host}, f)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, self.state_file)

    def _load_state(self):
        try:
            with open(self.state_file) as f:
                d = json.load(f)
            self.stored_term = int(d.get('term', 0))
            self.allowed_host = d.get('host')
        except (OSError, ValueError):
            pass

    # -- set-up ----------------------------------------------------------------

    def setup(self, legs, host, term):
        """First boot: target with restrict_per_listener, transport, legs, allowed host."""
        self.specs = list(legs)
        self.stored_term = term
        self.allowed_host = host
        self._save_state()
        self._boot()

    def restart_setup(self):
        """After the target process restarted: same legs, only the stored term's host."""
        self._load_state()
        log('%s restarted: stored term %d, allowing only %s', self.name, self.stored_term,
            self.allowed_host)
        self.legs = {}
        self._boot()

    def _boot(self):
        c = self.client()
        spdk_proc.init_framework(c, nvmf_restrict=True)
        c.call('nvmf_create_transport', {'trtype': 'TCP'})
        for spec in self.specs:
            self._create_leg(c, spec)
        log('%s exports %s on %s:%d (host %s, term %d)', self.name,
            ', '.join('%s=%s' % (k, v['bdev']) for k, v in self.legs.items()),
            LOCALHOST, self.port, self.allowed_host, self.stored_term)

    def _create_leg(self, c, spec):
        base = '%s_%s' % (self.name, spec.name)
        nblocks = spec.size_mb * common.MiB // common.LEG_BLOCK_SIZE
        if spec.backend == 'aio':
            check(spec.path, 'aio leg %s needs a file path' % base)
            os.makedirs(os.path.dirname(spec.path), exist_ok=True)
            if not os.path.exists(spec.path):
                with open(spec.path, 'wb') as f:
                    f.truncate(spec.size_mb * common.MiB)
            c.call('bdev_aio_create', {'name': base, 'filename': spec.path,
                                       'block_size': common.LEG_BLOCK_SIZE})
        else:
            c.call('bdev_malloc_create', {'name': base, 'num_blocks': nblocks,
                                          'block_size': common.LEG_BLOCK_SIZE})
        bdev = base
        if spec.error:
            c.call('bdev_error_create', {'base_name': base})
            bdev = 'EE_' + base
        nqn = leg_nqn(self.name, spec.name)
        c.call('nvmf_create_subsystem', {'nqn': nqn, 'allow_any_host': False,
                                         'serial_number': ('DNV%s%s' % (self.name, spec.name))[:20],
                                         'model_number': 'dnv test leg'})
        # Namespaces before any host may connect (CONTRACTS.md 6.2).
        c.call('nvmf_subsystem_add_ns', {'nqn': nqn, 'namespace': {'bdev_name': bdev}})
        c.call('nvmf_subsystem_add_listener', {'nqn': nqn, 'listen_address': {
            'trtype': 'tcp', 'adrfam': 'ipv4', 'traddr': LOCALHOST, 'trsvcid': str(self.port)}})
        if self.allowed_host:
            c.call('nvmf_subsystem_add_host', {'nqn': nqn, 'host': self.allowed_host})
        self.legs[spec.name] = {'nqn': nqn, 'base': base, 'bdev': bdev, 'spec': spec}

    # -- queries ---------------------------------------------------------------

    def nqn(self, leg):
        return self.legs[leg]['nqn']

    def ns_bdev(self, leg):
        return self.legs[leg]['bdev']

    def hosts(self, nqn, c=None):
        c = c or self.client()
        subs = c.call('nvmf_get_subsystems', {'nqn': nqn})
        if not subs:
            return []
        return [h.get('nqn') for h in subs[0].get('hosts', [])]

    def controllers(self, nqn, host=None, c=None):
        c = c or self.client()
        ctrls = c.call('nvmf_subsystem_get_controllers', {'nqn': nqn})
        if host is None:
            return ctrls
        return [x for x in ctrls if x.get('hostnqn') == host]

    def write_counts(self, legs=None):
        names = [self.legs[lg]['bdev'] for lg in (legs or self.legs)]
        return common.write_counts(self.client(), names)

    # -- fence (CONTRACTS.md 3, item 3) --------------------------------------

    def fence(self, term, new_host, old_hosts, remove_timeout_ms=15000, timeout_s=120.0,
              rpc_timeout=60.0):
        """Store the term, allow new_host, remove old_hosts; return the confirmation time.

        Confirms only when no controller of an old host is listed on any leg
        subsystem (G1). A removal that times out is followed by polling.
        """
        if term < self.stored_term:
            raise FenceError('%s refuses a fence for term %d: it stored term %d'
                             % (self.name, term, self.stored_term))
        c = self.client(timeout=max(rpc_timeout, remove_timeout_ms / 1000.0 + 10))
        self.stored_term = term
        self.allowed_host = new_host
        self._save_state()
        t_begin = time.monotonic()
        deadline = t_begin + timeout_s
        for leg, info in self.legs.items():
            nqn = info['nqn']
            if new_host not in self.hosts(nqn, c):
                c.call('nvmf_subsystem_add_host', {'nqn': nqn, 'host': new_host})
            for old in old_hosts:
                if old == new_host:
                    continue
                self._remove_host(c, nqn, old, remove_timeout_ms)
                while True:
                    left = self.controllers(nqn, old, c)
                    if not left:
                        break
                    if time.monotonic() >= deadline:
                        raise FenceError('%s: host %s still has controllers %s on %s after %.0f s'
                                         % (self.name, old, [x.get('cntlid') for x in left], nqn,
                                            timeout_s))
                    time.sleep(0.1)
        self.last_confirm = time.monotonic()
        log('%s fenced for term %d: allowed %s, removed %s (%.2f s)', self.name, term, new_host,
            ','.join(h for h in old_hosts if h != new_host) or '-', self.last_confirm - t_begin)
        return self.last_confirm

    def _remove_host(self, c, nqn, host, remove_timeout_ms):
        if host not in self.hosts(nqn, c):
            # Already removed (an earlier fence, or never allowed): its
            # controllers, if any, were disconnected then and are draining;
            # the caller polls until they are gone. The host is never added
            # back, so it cannot reconnect meanwhile.
            return
        try:
            c.call('nvmf_subsystem_remove_host', {'nqn': nqn, 'host': host,
                                                  'timeout_ms': int(remove_timeout_ms)})
        except Exception as e:  # noqa: BLE001
            if not common.is_rpc_error(e):
                raise
            msg = common.err_text(e)
            if 'imeout' in msg:
                log('%s: removal of %s from %s timed out; polling its controllers', self.name, host,
                    nqn)
            elif host not in self.hosts(nqn, c):
                log('%s: remove_host %s on %s returned %s; host is gone, polling controllers',
                    self.name, host, nqn, msg)
            else:
                raise FenceError('%s: nvmf_subsystem_remove_host %s on %s failed: %s'
                                 % (self.name, host, nqn, msg))


# ---------------------------------------------------------------------------
# Primary (CN process with the mirror)
# ---------------------------------------------------------------------------

class Primary:
    def __init__(self, name, proc, term):
        self.name = name
        self.proc = proc
        self.term = term
        self.hostnqn = host_nqn(name)
        self.attached = {}       # controller name -> (dn, leg)

    def client(self, timeout=60.0):
        return self.proc.client(timeout)

    def setup(self):
        c = self.client()
        spdk_proc.init_framework(c, nvmf_restrict=False)
        # CONTRACTS.md 4: before any controller is attached.
        c.call('bdev_nvme_set_options', dict(NVME_GLOBAL_OPTS))
        log('%s (term %d, host %s) ready; bdev_nvme options %s', self.name, self.term,
            self.hostnqn, NVME_GLOBAL_OPTS)

    @staticmethod
    def ctrl_name(dn, leg):
        return '%s_%s' % (dn.name, leg)

    def attach(self, dn, leg, timeout=60.0):
        """Attach the leg's subsystem; return the leg bdev name."""
        name = self.ctrl_name(dn, leg)
        params = {'name': name, 'trtype': 'tcp', 'adrfam': 'ipv4', 'traddr': LOCALHOST,
                  'trsvcid': str(dn.port), 'subnqn': dn.nqn(leg), 'hostnqn': self.hostnqn}
        params.update(NVME_CTRLR_OPTS)
        res = self.client(timeout).call('bdev_nvme_attach_controller', params)
        check(isinstance(res, list) and res, 'bdev_nvme_attach_controller %s returned %r' % (name, res))
        self.attached[name] = (dn, leg)
        log('%s attached %s -> %s', self.name, name, res[0])
        return res[0]

    def detach(self, dn, leg):
        name = self.ctrl_name(dn, leg)
        try:
            self.client().call('bdev_nvme_detach_controller', {'name': name})
        except Exception as e:  # noqa: BLE001
            log('%s: detach %s: %s', self.name, name, common.err_text(e))
        self.attached.pop(name, None)

    def leg_bdev(self, dn, leg):
        return self.ctrl_name(dn, leg) + 'n1'

    def ctrl_states(self, dn, leg):
        """bdev_nvme controller states of one leg controller ([] if it does not exist)."""
        try:
            res = self.client(10.0).call('bdev_nvme_get_controllers',
                                         {'name': self.ctrl_name(dn, leg)})
        except Exception:  # noqa: BLE001
            return []
        out = []
        for ent in res:
            for ctrlr in ent.get('ctrlrs', []):
                out.append(ctrlr.get('state'))
        return out

    def bdev_exists(self, bdev):
        try:
            res = self.client(10.0).call('bdev_get_bdevs', {'name': bdev})
            return bool(res)
        except Exception:  # noqa: BLE001
            return False

    def ensure_attached(self, dn, leg, timeout=60.0, stable_s=None):
        """The leg bdev exists and its controller is enabled (re-attach after a controller loss).

        "Enabled" must hold at every probe for stable_s seconds (default: one
        reconnect delay plus half a second). A single reading is not enough:
        after a failed reconnect, bdev_nvme disconnects the controller again
        and reports it "enabled" until that disconnect is done, about a
        millisecond, before it reports "reconnect_is_delayed" for the next
        reconnect_delay_sec. A probe that lands in that window would let the
        caller re-add a leg whose path is still down.
        """
        bdev = self.leg_bdev(dn, leg)
        if stable_s is None:
            stable_s = NVME_CTRLR_OPTS['reconnect_delay_sec'] + 0.5
        since = {'t': None}

        def ready():
            if not self.bdev_exists(bdev):
                since['t'] = None
                states = self.ctrl_states(dn, leg)
                if not states:
                    log('%s: leg bdev %s is gone; attaching its controller again', self.name, bdev)
                    try:
                        self.attach(dn, leg)
                    except Exception as e:  # noqa: BLE001
                        log('%s: attach %s failed: %s', self.name, bdev, common.err_text(e))
                return False
            states = self.ctrl_states(dn, leg)
            if not (states and all(s == 'enabled' for s in states)):
                since['t'] = None
                return False
            now = time.monotonic()
            if since['t'] is None:
                since['t'] = now
            return now - since['t'] >= stable_s
        common.wait_until(ready, timeout, 0.25, 'leg %s on %s to be attached and enabled for %.1f s'
                          % (bdev, self.name, stable_s))
        return bdev


# ---------------------------------------------------------------------------
# Data bitmap answers (CONTRACTS.md 5.7, DESIGN.md 9.2)
# ---------------------------------------------------------------------------

def give_bitmap(client, name, token, region_count, regions):
    bm = common.rpc().bitmap_from_regions(region_count, sorted(set(regions)))
    return client.dnv_mirror_set_data_regions(name, token, region_count, bm)


class BitmapResponder(threading.Thread):
    """Polls a mirror's status and answers every data-bitmap request.

    provider(status) returns the regions that hold data. Each answered
    request is recorded with the leg states seen when it was asked for, so
    a test can check the request came after the leg became filling (9.2).
    """

    def __init__(self, sock, name, provider, interval=0.1):
        threading.Thread.__init__(self, daemon=True, name='bitmap-%s' % name)
        self.sock = sock
        self.mirror = name
        self.provider = provider
        self.interval = interval
        self.requests = []
        self.errors = []
        self._stop_ev = threading.Event()
        self._answered = set()

    def run(self):
        client = None
        while not self._stop_ev.is_set():
            try:
                if client is None:
                    client = common.rpc().Client(self.sock, timeout=10.0)
                st = common.mirror_status(client, self.mirror)
                db = st.get('data_bitmap') or {}
                token = db.get('token')
                if db.get('wanted') and token and token not in self._answered:
                    regions = list(self.provider(st))
                    rc = int(st['region_count'])
                    legs = [(lg.get('slot'), lg.get('bdev'), lg.get('state'),
                             (lg.get('fill') or {}).get('mode')) for lg in st.get('legs', [])]
                    give_bitmap(client, self.mirror, token, rc, regions)
                    self._answered.add(token)
                    self.requests.append({'token': token, 'time': time.monotonic(),
                                          'legs': legs, 'regions': len(regions)})
                    log('agent: gave %s data bitmap token %s (%d of %d regions); legs %s',
                        self.mirror, token, len(regions), rc, legs)
            except Exception as e:  # noqa: BLE001 - keep answering; a test checks errors
                msg = common.err_text(e)
                if not self.errors or self.errors[-1] != msg:
                    self.errors.append(msg)
                if not common.is_rpc_error(e):
                    client = None
            self._stop_ev.wait(self.interval)

    def stop(self):
        self._stop_ev.set()
        self.join(5.0)


# ---------------------------------------------------------------------------
# The CN agent stand-in
# ---------------------------------------------------------------------------

class FenceResult:
    def __init__(self):
        self.started = time.monotonic()
        self.last_confirm = None
        self.fenced = []
        self.failed = {}

    def __repr__(self):
        return 'FenceResult(fenced=%s, failed=%s)' % ([d.name for d in self.fenced], self.failed)


class Agent:
    def __init__(self):
        self.responders = []

    # CONTRACTS.md 5.3
    def fence(self, dns, term, new_host, old_hosts, require_all=True, rpc_timeout=60.0, **kw):
        res = FenceResult()
        for dn in dns:
            try:
                if not dn.proc.alive():
                    raise FenceError('%s is down' % dn.name)
                try:
                    dn.client(3.0).call('rpc_get_methods')
                except Exception as e:  # noqa: BLE001
                    raise FenceError('%s does not answer: %s' % (dn.name, common.err_text(e)))
                t = dn.fence(term, new_host, old_hosts, rpc_timeout=rpc_timeout, **kw)
                res.fenced.append(dn)
                res.last_confirm = t if res.last_confirm is None else max(res.last_confirm, t)
            except Exception as e:  # noqa: BLE001
                res.failed[dn.name] = common.err_text(e)
                log('agent: fence of %s for term %d failed: %s', dn.name, term, common.err_text(e))
        if require_all and res.failed:
            raise FenceError('fence for term %d failed on %s' % (term, res.failed))
        return res

    # CONTRACTS.md 5.4
    def start_mirror(self, client, name, legs, term, group, data_regions=None, **opt):
        """dnv_mirror_start; StartRefused (with missing UUIDs) if refused.

        data_regions: give the token-0 data bitmap after the start
        (CONTRACTS.md 5.7: "pass it after each start").
        """
        log('agent: start %s with %s, term %d, group %s %s', name, legs, term, group, opt or '')
        try:
            st = client.dnv_mirror_start(name, legs, term, group, **opt)
        except Exception as e:  # noqa: BLE001
            if not common.is_rpc_error(e):
                raise
            msg = getattr(e, 'message', str(e))
            missing = parse_missing(msg)
            log('agent: start of %s refused: %s (missing %s)', name, msg, missing)
            raise StartRefused(msg, missing)
        if not isinstance(st, dict) or 'name' not in st:
            st = common.mirror_status(client, name)
        log('agent: started %s: %s', name, common.describe_status(st))
        if data_regions is not None:
            give_bitmap(client, name, 0, int(st['region_count']), data_regions)
            log('agent: narrowed the resync of %s to %d regions (token 0)', name,
                len(set(data_regions)))
        return st

    # CONTRACTS.md 5.6
    def wait_gate(self, last_confirm, lease_ms, margin_s=1.0):
        """Sleep until one lease plus a margin after the last fence confirmation."""
        gate = last_confirm + lease_ms / 1000.0 + margin_s
        now = time.monotonic()
        if gate > now:
            log('agent: waiting %.1f s for the gate (lease %d ms + %.1f s after the last fence)',
                gate - now, lease_ms, margin_s)
            time.sleep(gate - now)
        log('agent: gate open')
        return time.monotonic()

    # CONTRACTS.md 5.7
    def responder(self, sock, name, provider):
        r = BitmapResponder(sock, name, provider)
        r.start()
        self.responders.append(r)
        return r

    def stop_responders(self):
        for r in self.responders:
            r.stop()
        self.responders = []

    # CONTRACTS.md 5.8
    def readd_leg(self, client, name, bdev, timeout=120.0, attempts=10):
        """Re-add an out leg and wait until it is healthy again."""
        for i in range(attempts):
            try:
                client.dnv_mirror_readd_leg(name, bdev)
                break
            except Exception as e:  # noqa: BLE001
                if not common.is_rpc_error(e) or i == attempts - 1:
                    raise
                log('agent: readd of %s to %s failed (%s); retrying', bdev, name, common.err_text(e))
                time.sleep(1.0)
        log('agent: re-adding %s to %s', bdev, name)
        return common.wait_leg_state(client, name, bdev, 'healthy', timeout,
                                     'leg %s of %s to be healthy again' % (bdev, name))


def parse_missing(msg):
    """Leg UUIDs after 'healthy legs missing:' in a refused start's message."""
    if MISSING_MARK not in msg:
        return []
    tail = msg.split(MISSING_MARK, 1)[1]
    return [u.lower() for u in UUID_RE.findall(tail)]
