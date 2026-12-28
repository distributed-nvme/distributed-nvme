# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The leg faults of the leg-operation cases, next to faults.py (the failover cases' faults),
which they use. Test tools (actor test), run only on the lane; the pure parameters are tested
in lab/tests/unit/test_legflows.py.

  wrap_sides(w, pool, legs, kind)   each leg's DN agent asked, through its wrap file, for an
                                    error or delay bdev over the leg's side, made before its
                                    export and again after a restart (the test build's
                                    --test-wrap-file; a create_pool prefill or new_leg_side)
  inject(w, pool, leg, io_type, error_type, num=1, ...)
                                    bdev_error_inject_error {name: EE_<side>, io_type,
                                    error_type, num, corrupt_offset, corrupt_value}
  clear(w, pool, leg)               bdev_error_inject_error {name, io_type: "clear",
                                    error_type: "failure"}
  set_delay(w, pool, leg, write_us=0, read_us=0)
                                    bdev_delay_update_latency, avg and p99 of each (IO already
                                    outstanding keeps its latency)
  kill_dn(w, dn), restart_dn(w, dn) kill -9 of the DN's machine (faults.kill); its machine
                                    started again (faults.restart): the DN agent's startup pass
                                    converges from its local store (the store's dirty load, the
                                    sides, the wrappers, the exports admitting only the stored
                                    host), then its rows read back (CheckDn and CheckSide)
  drop_dn(w, dn), restore(w)        nftables: every packet to and from the DN's leg listener
                                    (its address and port) dropped (cut from both CNs and
                                    nothing else); the table deleted
  remove_listener(w, pool, leg)     nvmf_subsystem_remove_listener of the leg's export on its
                                    DN; its next converge adds it back
  rogue_lineage(w, pool, leg)       a forced start at term 1000 of a mirror over the leg's
                                    side alone, on its DN, then deleted: the side's superblock
                                    is now another lineage's
"""

import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import faults, goagents, names, pbconv
from . import rpc as lrpc
from common import check, log  # noqa: E402  (mirror/test/harness)

ROGUE_MIRROR = 'dnvlab-rogue'
ROGUE_TERM = 1000
LATENCY_TYPES = ('avg', 'p99')


# -- pure ----------------------------------------------------------------------------------------

def inject_params(name, io_type='write', error_type='failure', num=1, corrupt_offset=None,
                  corrupt_value=None, nvme_sct=None, nvme_sc=None):
    """bdev_error_inject_error's parameters (io_type "clear" ends every injection)."""
    if io_type not in faults.IO_TYPES + ('clear',):
        raise ValueError('io_type %r' % (io_type,))
    if error_type not in faults.ERROR_TYPES + ('nvme_failure',):
        raise ValueError('error_type %r' % (error_type,))
    p = {'name': name, 'io_type': io_type, 'error_type': error_type, 'num': int(num)}
    for k, v in (('corrupt_offset', corrupt_offset), ('corrupt_value', corrupt_value),
                 ('nvme_sct', nvme_sct), ('nvme_sc', nvme_sc)):
        if v is not None:
            p[k] = int(v)
    return p


def delay_updates(name, write_us=0, read_us=0):
    """bdev_delay_update_latency calls ([params]) setting avg and p99 of reads and writes."""
    out = []
    for kind, us in (('write', write_us), ('read', read_us)):
        for t in LATENCY_TYPES:
            out.append({'delay_bdev_name': name, 'latency_type': '%s_%s' % (t, kind),
                        'latency_us': int(us)})
    return out


def rogue_params(alias, term=ROGUE_TERM, name=ROGUE_MIRROR):
    """The forced start of another lineage on a side alone."""
    return {'name': name, 'legs': [alias], 'term': int(term), 'lease_group': name,
            'force': True}


# -- the sides -----------------------------------------------------------------------------------

def side(w, pool, leg):
    """(DN name, side alias, leg) of a leg (a Leg or a leg id)."""
    r = w.record
    p = r.pool(pool)
    lg = r.leg(p, getattr(leg, 'id', leg))
    d = r.dn(lg.side.dn)
    return d.name, names.side_alias(r.cluster, d.id, p.id, lg.side.id), lg


def wrapper(w, pool, leg):
    """(DN name, the wrapper bdev) of a leg whose side its DN's wrap file wraps."""
    dname, alias, lg = side(w, pool, leg)
    tw = w.wraps(dname).get(alias)
    check(tw is not None, 'leg %s: its side %s on %s has no test wrapper'
          % (names.hex16(lg.id), alias, dname))
    return dname, faults.wrap_bdev(w, pool, lg, tw['kind'])


def wrap_sides(w, pool, legs, kind):
    """Ask each leg's DN agent for a test wrapper of kind ('error', 'delay') over the leg's
    side (its wrap file): call it before the side's first export (a create_pool prefill,
    new_leg_side)."""
    out = {}
    by_dn = {}
    for leg in legs:
        dname, alias, lg = side(w, pool, leg)
        by_dn.setdefault(dname, {})[alias] = {'kind': kind}
        out[names.hex16(lg.id)] = (dname, alias)
    for dname, entries in sorted(by_dn.items()):
        have = dict(w.wraps(dname))
        have.update(entries)
        w.set_wraps(dname, have)
    log('test wrappers (%s) asked for over %d sides', kind, len(out))
    return out


def _call(w, node, method, params):
    c = w.client(node, actor=lrpc.TEST)
    try:
        return c.call(method, params)
    finally:
        c.close()


def inject(w, pool, leg, io_type='write', error_type='failure', num=1, **kw):
    """One injection into the error bdev over leg's side; the time."""
    dname, bdev = wrapper(w, pool, leg)
    _call(w, dname, 'bdev_error_inject_error',
          inject_params(bdev, io_type, error_type, num, **kw))
    return faults.event(w, 'inject', node=dname, bdev=bdev, io_type=io_type,
                        error_type=error_type, num=num)


def clear(w, pool, leg):
    dname, bdev = wrapper(w, pool, leg)
    _call(w, dname, 'bdev_error_inject_error', inject_params(bdev, 'clear', 'failure', 0))


def set_delay(w, pool, leg, write_us=0, read_us=0):
    """The delay bdev over leg's side: every write (read) takes write_us (read_us); the time."""
    dname, bdev = wrapper(w, pool, leg)
    for prm in delay_updates(bdev, write_us, read_us):
        _call(w, dname, 'bdev_delay_update_latency', prm)
    return faults.event(w, 'delay', node=dname, bdev=bdev, write_us=write_us, read_us=read_us)


# -- DNs -----------------------------------------------------------------------------------------

def kill_dn(w, name):
    """kill -9 of DN process name; the time."""
    return faults.kill(w, name)


def dn_rows(w, name):
    """The DN's rows as its agent reads them now: one CheckDn round and one CheckSide round of
    each of its sides (goagents.Rows)."""
    r = w.record
    c = w.agent_client(name)
    rows = goagents.Rows()
    rows.add_reply(c.check('CheckDn', pbconv.check_dn(r, name)), name)
    relay = goagents.relay_of(w)
    for p, lg, _req in pbconv.syncup_sides(r, name, relay):
        rep = c.check('CheckSide', pbconv.check_side(r, p, lg))
        rows.add_reply(rep, name)
        goagents.apply_side_reply(r, relay, p, lg, rep)
    return rows


def restart_dn(w, name, converge=True):
    """Start DN name's machine again (its agent over its local store and wrap file): the
    agent's startup pass converges from its own files, without a syncup (the dirty store load,
    the sides, the wrappers, the exports admitting only the stored host). With converge, its
    rows then (dn_rows), else None."""
    s = faults.restart(w, name)
    log('%s started again in %.1f s', name, s)
    if not converge:
        return None
    return dn_rows(w, name)


def _firewall(w):
    fw = getattr(w, '_m6_firewall', None)
    if fw is None:
        fw = faults.Firewall.for_world(w)
        w._m6_firewall = fw
    return fw


def drop_dn(w, name):
    """Drop every packet to and from DN name's leg listener, its address and port (cut from
    both CNs; faults.listener_rules: no other address's packets of that port, which the sibling
    distros and the build host share on the WSL2 network stack); the time."""
    addr, port = w.listen(name)
    _firewall(w).drop_listener(addr, port)
    return faults.event(w, 'fault', kind='drop', node=name, addr=addr, port=port)


def restore(w):
    """Delete the nftables table (every drop gone); the time. A table it made that is still
    listed after the delete (faults.Firewall.restore's problems) fails the case here, as
    takeover (d) checks it: its drops would stay on the whole VM."""
    probs = _firewall(w).restore()
    check(not probs, 'the drops not restored: %s' % '; '.join(probs))
    return faults.event(w, 'restore')


def remove_listener(w, pool, leg):
    """nvmf_subsystem_remove_listener of leg's export on its DN (the controller's qpairs drop;
    the DN's next converge adds the listener back); the time."""
    r = w.record
    p = r.pool(pool)
    dname, _alias, lg = side(w, p, leg)
    d = r.dn(dname)
    c = w.client(dname, actor=lrpc.TEST)
    try:
        c.nvmf_subsystem_remove_listener(names.leg_nqn(r.cluster, p.id, lg.id), d.addr, d.port)
    finally:
        c.close()
    return faults.event(w, 'fault', kind='remove_listener', node=dname, leg=names.hex16(lg.id))


def rogue_lineage(w, pool, leg, term=ROGUE_TERM):
    """On leg's DN, a forced start of a mirror over the leg's side
    alone at term, then its delete (writes nothing): the side's newest superblock is then of
    term, another lineage's. The side must be unclaimed (its export deleted). The start's
    answer."""
    dname, alias, _lg = side(w, pool, leg)
    c = w.client(dname, actor=lrpc.TEST)
    try:
        res = c.call('dnv_mirror_start', rogue_params(alias, term))
        c.dnv_mirror_delete(ROGUE_MIRROR)
        deadline = time.monotonic() + 30.0
        while c.get_mirror(ROGUE_MIRROR) is not None:
            check(time.monotonic() < deadline, 'the rogue mirror on %s did not go' % dname)
            time.sleep(0.1)
    finally:
        c.close()
    faults.event(w, 'rogue_lineage', node=dname, side=alias, term=term)
    return res
