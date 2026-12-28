# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Status readers and predicates over them. Reads only: nothing here changes a target.

Readers take a client (rpc.RecordingClient or dnv_rpc.Client) and return dicts keyed by name.
Predicates take status objects and return a list of problems (strings; empty = as wanted), so
that a check can name what is wrong. pool_sound(w, pool) checks that a pool is sound over
every node of a World; nothing_left(w) is the end of every case: no dnv object of
the World's cluster on any node and every DN store back to all free. They read the nodes' dnv_tgt
directly (checks), never an agent.

Status fields read (the modules' and SPDK's): dnv_mirror_get[].state, .term, .legs[].state,
.legs[].fill, .resync.active, .lease.held, .data_bitmap; dnv_concat_get[].state,
.members[].bdev/.state/.offset/.size/.errors; dnv_stripe_get[].state, .unit, .size,
.members[].index/.bdev/.state; bdev_lvol_get_lvstores[].md_size,
.free_clusters, .total_data_clusters, .used_md_pages, .total_md_pages, .cluster_size,
.max_growable_size; dnv_gate_get[].state, .mode.mode, .queued, .lease.lost, .base;
nvmf_subsystem_get_listeners[].address, .ana_states[].ana_group/.ana_state;
nvmf_get_subsystems[].hosts[].nqn, .namespaces[], .model_number; nvmf_subsystem_get_controllers
[].hostnqn.
"""

from . import names, pbconv, rpc, stripes as lstripes

GATE_MODE_OF_LEVEL = {'readwrite': 'pass', 'readonly': 'fail_writes', 'no_clone': 'fail_writes'}
MD_MARK_PCT = 80


# -- readers ------------------------------------------------------------------------------------

def _list(res):
    if res is None:
        return []
    return res if isinstance(res, list) else [res]


def _by(items, key='name'):
    return {x.get(key): x for x in _list(items)}


def mirrors(c):
    """{name: status} of every dnv_mirror."""
    return _by(c.call('dnv_mirror_get'))


def concats(c):
    """{name: status} of every dnv_concat."""
    return _by(c.call('dnv_concat_get'))


def gates(c):
    """{name: status} of every dnv_gate."""
    return _by(c.call('dnv_gate_get'))


def stripes(c):
    """{name: status} of every dnv_stripe."""
    return _by(c.call('dnv_stripe_get'))


def lvstores(c):
    """{name: store} of every listed lvol store."""
    return _by(c.call('bdev_lvol_get_lvstores'))


def lvols(c, lvs_name=None):
    """{alias: lvol} of the lvols (of one store if lvs_name; {} if that store is not listed)."""
    try:
        res = c.call('bdev_lvol_get_lvols', {'lvs_name': lvs_name} if lvs_name else None)
    except rpc.RpcError as e:
        if lvs_name and rpc.is_not_found(e):
            return {}
        raise
    return _by(res, 'alias')


def bdevs(c):
    """{name: bdev} of every bdev."""
    return _by(c.call('bdev_get_bdevs'))


def aliases(c):
    """{alias: bdev} of every aliased bdev (an lvol's "<store>/<lvol>")."""
    out = {}
    for b in _list(c.call('bdev_get_bdevs')):
        for a in b.get('aliases') or ():
            out[a] = b
    return out


def subsystems(c):
    """{nqn: subsystem} of every NVMe-oF subsystem (the discovery subsystem left out)."""
    return {s['nqn']: s for s in _list(c.call('nvmf_get_subsystems'))
            if s.get('subtype') != 'Discovery'}


def nvme_controllers(c):
    """{name: entry} of every bdev_nvme controller."""
    return _by(c.call('bdev_nvme_get_controllers'))


def hosts_of(sub):
    """The host NQNs of a subsystem object."""
    return [h.get('nqn') for h in sub.get('hosts') or ()]


def controllers(c, nqn):
    return _list(c.call('nvmf_subsystem_get_controllers', {'nqn': nqn}))


def listeners(c, nqn):
    return _list(c.call('nvmf_subsystem_get_listeners', {'nqn': nqn}))


def ana_states(listener_list, addr, port):
    """{ana group: ana state} of the listener at addr:port, or None if there is none."""
    for ls in listener_list:
        a = ls.get('address') or {}
        if a.get('traddr') == addr and str(a.get('trsvcid')) == str(port):
            return {int(x['ana_group']): x.get('ana_state') for x in ls.get('ana_states') or ()}
    return None


# -- predicates ---------------------------------------------------------------------------------

def _legs(st):
    return [lg for lg in st.get('legs', []) if lg.get('state') != 'empty' or lg.get('bdev')]


def mirror_problems(st, term=None, legs=None):
    """A mirror that is not running, fully redundant, resynced, holding its lease at term."""
    if st is None:
        return ['missing']
    p = []
    if st.get('state') != 'running':
        p.append('state %s' % st.get('state'))
    if term is not None and st.get('term') != term:
        p.append('term %s, want %s' % (st.get('term'), term))
    ls = _legs(st)
    bad = ['%s %s' % (lg.get('bdev'), lg.get('state')) for lg in ls if lg.get('state') != 'healthy']
    if bad:
        p.append('legs not healthy: %s' % ', '.join(bad))
    if legs is not None and len(ls) != legs:
        p.append('%d legs, want %d' % (len(ls), legs))
    if any(lg.get('fill') for lg in ls):
        p.append('a fill runs')
    if (st.get('resync') or {}).get('active'):
        p.append('resync active')
    if not (st.get('lease') or {}).get('held'):
        p.append('lease not held')
    return p


def concat_problems(st, members=None):
    """A concat that is not online with every member present, error-free, in this order."""
    if st is None:
        return ['missing']
    p = []
    if st.get('state') != 'online':
        p.append('state %s' % st.get('state'))
    ms = sorted(st.get('members', []), key=lambda m: m.get('index', 0))
    for m in ms:
        if m.get('state') != 'present':
            p.append('member %s %s' % (m.get('bdev'), m.get('state')))
        if m.get('errors'):
            p.append('member %s errors %s' % (m.get('bdev'), m.get('errors')))
    if members is not None and [m.get('bdev') for m in ms] != list(members):
        p.append('members %s, want %s' % ([m.get('bdev') for m in ms], list(members)))
    return p


def store_problems(st, md_size=None, data_groups=None, sizes=None, md_mark_pct=MD_MARK_PCT):
    """A store that is not listed, has no free cluster, has used its metadata pages past the
    mark, or does not have the sizes the lab gave it."""
    if st is None:
        return ['missing']
    p = []
    if not st.get('free_clusters'):
        p.append('no free cluster')
    total_md = st.get('total_md_pages') or 0
    if total_md and st.get('used_md_pages', 0) * 100 >= md_mark_pct * total_md:
        p.append('metadata pages %s of %s used' % (st.get('used_md_pages'), total_md))
    if md_size is not None and st.get('md_size') != md_size:
        p.append('md_size %s, want %s' % (st.get('md_size'), md_size))
    if sizes is not None:
        if st.get('cluster_size') != sizes.cluster_size:
            p.append('cluster_size %s' % st.get('cluster_size'))
        if (st.get('max_growable_size') or 0) < sizes.max_growable_size:
            p.append('max_growable_size %s below %s' % (st.get('max_growable_size'),
                                                         sizes.max_growable_size))
        if data_groups is not None and \
                st.get('total_data_clusters') != sizes.total_data_clusters(data_groups):
            p.append('total_data_clusters %s, want %s' % (st.get('total_data_clusters'),
                                                          sizes.total_data_clusters(data_groups)))
    return p


def stripe_problems(st, members, unit, size):
    """A volume's stripe that is not online with the record's members in slice order,
    each present, and the record's unit and size (stripe/design/DESIGN.md 11, "Status"). Member
    errors are not problems: a full slice's Capacity Exceeded counts as one."""
    if st is None:
        return ['missing']
    p = []
    if st.get('state') != 'online':
        p.append('state %s' % st.get('state'))
    return p + lstripes.status_problems(st, members, unit, size)


def gate_released(st):
    """True if a gate (dnv_gate_get's entry) has no base: state no_base, or a released gate
    before its deadline: suspended with its base closed and mode fail_all, nothing queued (a
    handover's HOLD suspends with a fail action and a 20 s deadline, its FLIP fails the queue
    by the mode, and only the deadline ends the state: gate DESIGN 5.5, no RPC does)."""
    if st is None:
        return False
    if st.get('state') == 'no_base':
        return True
    return st.get('state') == 'suspended' and not st.get('base') and \
        (st.get('mode') or {}).get('mode') == 'fail_all' and not st.get('queued')


def gate_problems(st, role, level='readwrite', num_blocks=None, uuid=None, parked=False,
                  transfer=False):
    """A gate not as its role and level want it: on the primary active, in the level's mode
    (fail_all if its namespace is parked, whatever the level; fail_writes for a transfer's
    export, whose base is read-only), nothing queued, its lease not lost; on a standby
    with no base (gate_released)."""
    if st is None:
        return ['missing']
    p = []
    if num_blocks is not None and st.get('num_blocks') != num_blocks:
        p.append('num_blocks %s, want %s' % (st.get('num_blocks'), num_blocks))
    if uuid is not None and (st.get('uuid') or '').lower() != uuid.lower():
        p.append('uuid %s, want %s' % (st.get('uuid'), uuid))
    if role == 'primary':
        if st.get('state') != 'active':
            p.append('state %s' % st.get('state'))
        want = 'fail_all' if parked else GATE_MODE_OF_LEVEL.get(level, 'pass')
        if transfer and not parked:
            want = 'fail_writes'
            base = st.get('base')
            if isinstance(base, dict) and not base.get('read_only'):
                p.append('base not read-only')
        mode = (st.get('mode') or {}).get('mode')
        if mode != want:
            p.append('mode %s, want %s' % (mode, want))
        if st.get('queued'):
            p.append('queued %s' % st.get('queued'))
        if (st.get('lease') or {}).get('lost'):
            p.append('lease lost')
    elif not gate_released(st):
        p.append('state %s (mode %s), want no_base' % (st.get('state'),
                                                       (st.get('mode') or {}).get('mode')))
    return p


def ana_problems(states, groups, want):
    """Listener ANA states ({group: state}) not `want` for every group in groups."""
    if states is None:
        return ['no listener']
    return ['group %d %s, want %s' % (g, states.get(g), want) for g in groups
            if states.get(g) != want]


def dn_host_problems(sub, host):
    """A leg subsystem that admits anything but host (the primary cntlr's host NQN of the
    pool's term, the fence the DN confirmed)."""
    if sub is None:
        return ['missing']
    p = []
    if sub.get('allow_any_host'):
        p.append('allow_any_host')
    hs = hosts_of(sub)
    if hs != ([host] if host else []):
        p.append('hosts %s, want %s' % (hs, [host] if host else []))
    return p


# -- the pool sound check ----------------------------------------------------------------

def _with_client(w, node_name, fn):
    c = w.client(node_name, actor=rpc.TEST)
    try:
        return fn(c)
    finally:
        c.close()


def pool_sound(w, pool, md_mark_pct=MD_MARK_PCT):
    """Problems of a pool across the World's nodes ([] = sound): every mirror on the primary
    running, every leg healthy, no resync or fill, lease held at the pool's term; each slice's
    concat online with its mirrors in order, error-free; each store with free clusters, its
    metadata pages below the mark, md_size and sizes as given; every gate active in the level's
    mode with nothing queued on the primary and with no base on the standbys; over several
    slices every volume created in every slice has its stripe online on the primary, members,
    unit and size as the record's, every member present, and the gates of its namespaces on
    it; listeners optimized on the primary and inaccessible on the standbys for every
    namespace's group (a parked namespace: its gate fail_all and its group inaccessible on the
    primary too); the DNs admitting only the primary cntlr's host NQN of the pool's term (the
    fence, pbconv.primary_host_nqn) on every leg subsystem. Legs count by role: the mirror holds
    exactly the group's member legs, and no leg is joining or leaving."""
    r = w.record
    p = r.pool(pool)
    c = r.cluster
    sp = p.id
    sizes = r.sizes(p)
    out = []
    prim = r.primary(p)
    if prim is None:
        return ['pool %s has no primary' % p.name]
    pcn = r.cn(prim.cn)

    def primary_checks(cl):
        ms = mirrors(cl)
        cs = concats(cl)
        ss = lvstores(cl)
        for s in p.slices:
            for g in s.groups():
                name = names.group_mirror(c, pcn.id, sp, g.id)
                members = [lg for lg in g.legs if getattr(lg, 'role', 'member') == 'member']
                for x in mirror_problems(ms.get(name), p.term, len(members)):
                    out.append('%s: mirror %s (%s): %s' % (pcn.name, names.hex16(g.id), g.kind, x))
                for lg in g.legs:
                    # a leg change not finished (a joining or leaving leg in the record)
                    if getattr(lg, 'role', 'member') != 'member':
                        out.append('%s: mirror %s (%s): leg %s %s' % (
                            pcn.name, names.hex16(g.id), g.kind, names.hex16(lg.id), lg.role))
            cname = names.slice_concat(c, pcn.id, sp, s.id)
            want = [names.group_mirror(c, pcn.id, sp, g.id) for g in s.groups()]
            for x in concat_problems(cs.get(cname), want):
                out.append('%s: concat of slice %d: %s' % (pcn.name, s.idx, x))
            lvs = names.slice_store(c, sp, s.id)
            for x in store_problems(ss.get(lvs), p.md_size, len(s.data_groups), sizes,
                                    md_mark_pct):
                out.append('%s: store of slice %d: %s' % (pcn.name, s.idx, x))
        if len(p.slices) > 1:
            st = stripes(cl)
            for v in p.volumes:
                if not r.volume_created(v):
                    continue
                name = names.stripe(c, pcn.id, sp, v.id)
                members = [names.volume_alias(c, sp, x.id, v.id) for x in p.slices]
                for x in stripe_problems(st.get(name), members, p.stripe_unit, v.size):
                    out.append('%s: stripe of volume %s: %s' % (pcn.name, v.name, x))

    _with_client(w, pcn.name, primary_checks)

    for ct in p.cntlrs:
        cn = r.cn(ct.cn)
        role = 'primary' if ct is prim else 'standby'

        def cntlr_checks(cl, cn=cn, role=role):
            gs = gates(cl)
            for ss, ns in r.namespaces(p):
                v = r.volume(p, ns.td)
                gname = names.gate_of(c, cn.id, sp, ss, ns)
                guuid = names.xfer_gate_uuid(c, sp, ss.id) if ss.transfer is not None \
                    else ns.uuid
                for x in gate_problems(gs.get(gname), role, p.level, v.size // 4096, guuid,
                                       parked=getattr(ns, 'parked', False),
                                       transfer=ss.transfer is not None):
                    out.append('%s: gate of namespace %d: %s' % (cn.name, ns.idx, x))
                if role == 'primary' and len(p.slices) > 1 and gs.get(gname):
                    # over several slices the gate's base is the volume's stripe
                    want = names.stripe(c, cn.id, sp, v.id)
                    base = (gs[gname].get('base') or {})
                    base = base.get('name') if isinstance(base, dict) else base
                    if base != want:
                        out.append('%s: gate of namespace %d: base %s, want the stripe %s'
                                   % (cn.name, ns.idx, base, want))
            for ss in p.subsystems:
                if not ss.namespaces:
                    continue
                st = ana_states(listeners(cl, ss.nqn), cn.addr, cn.port)
                live = [n.idx for n in ss.namespaces
                        if role == 'primary' and not getattr(n, 'parked', False)]
                dark = [n.idx for n in ss.namespaces if n.idx not in live]
                probs = ['no listener'] if st is None else (
                    ana_problems(st, live, 'optimized') + ana_problems(st, dark, 'inaccessible'))
                for x in probs:
                    out.append('%s: listener of %s: %s' % (cn.name, ss.nqn, x))

        _with_client(w, cn.name, cntlr_checks)

    host = pbconv.primary_host_nqn(r, p)
    for d in r.dns_of(p):
        if not w.alive(d.name):
            # a DN down (a takeover served without it) is named, not a connection error
            out.append('%s: not running (its leg exports not read)' % d.name)
            continue

        def dn_checks(cl, d=d):
            subs = subsystems(cl)
            for _, _, lg in r.legs(p):
                if lg.side.dn != d.id:
                    continue
                nqn = names.leg_nqn(c, sp, lg.id)
                for x in dn_host_problems(subs.get(nqn), host):
                    out.append('%s: leg %s: %s' % (d.name, names.hex16(lg.id), x))

        _with_client(w, d.name, dn_checks)
    return out


def assert_pool_sound(w, pool, **kw):
    import common  # the harness's (on the lane)
    probs = pool_sound(w, pool, **kw)
    common.check(not probs, 'pool %s is not sound: %s' % (w.record.pool(pool).name,
                                                         '; '.join(probs)))


# -- nothing left ------------------------------------------------------------------------

def _ours(w, name):
    """True if a bdev, controller, mirror, concat or gate name decodes to the World's cluster."""
    b = names.parse_bdev(name)
    return b is not None and b.cluster == w.c


def shared_stores(w, dn):
    """The DN stores of the World's other DN nodes whose agents share DN node dn's dnv_tgt
    (--dn-shared: one DN process per machine); each is checked as its own node's."""
    tgt_of = getattr(w, 'tgt_of', None)
    nodes_of = getattr(w, 'nodes_of', None)
    if tgt_of is None or nodes_of is None:
        return set()
    out = set()
    for n in nodes_of(tgt_of(dn)):
        if n != dn and n in set(w.dn_names()):
            out.add(names.dn_store(w.c, w.record.dn(n).id))
    return out


def nothing_left(w, cn_names=None, dn_names=None):
    """Problems: any object of the World's cluster left on a CN (bdev, bdev_nvme controller,
    mirror, concat, gate, store, host-facing subsystem with model dnv) or on a DN (leg
    subsystem, side lvol, a store other than the DN's own, a DN store not all free). A stripe
    or a member view is a bdev of a name the cluster's (dnv-{c}-{cn}-c4-... and -cd-...):
    the bdev listing names it. DN nodes whose agents share one dnv_tgt each check their own
    store; another's is no leftover."""
    out = []
    for cn in (cn_names or w.cn_names()):
        if not w.alive(cn):
            continue

        def cn_checks(cl, cn=cn):
            for name in bdevs(cl):
                if _ours(w, name):
                    out.append('%s: bdev %s' % (cn, name))
            for name in nvme_controllers(cl):
                if _ours(w, name):
                    out.append('%s: bdev_nvme controller %s' % (cn, name))
            for fn, what in ((mirrors, 'mirror'), (concats, 'concat'), (gates, 'gate')):
                try:
                    objs = fn(cl)
                except Exception as e:  # noqa: BLE001
                    if rpc.is_method_missing(e):
                        continue
                    raise
                for name in objs:
                    if _ours(w, name):
                        out.append('%s: %s %s' % (cn, what, name))
            for name in lvstores(cl):
                st = names.parse_store(name)
                if st is not None and st.cluster == w.c:
                    out.append('%s: lvol store %s' % (cn, name))
            for nqn, sub in subsystems(cl).items():
                if sub.get('model_number') == names.MODEL or names.is_dnv_nqn(nqn):
                    out.append('%s: subsystem %s' % (cn, nqn))

        _with_client(w, cn, cn_checks)
    for dn in (dn_names or w.dn_names()):
        if not w.alive(dn):
            continue
        d = w.record.dn(dn)
        own = names.dn_store(w.c, d.id)
        others = shared_stores(w, dn)

        def dn_checks(cl, dn=dn, own=own, others=others):
            for nqn in subsystems(cl):
                n = names.parse_nqn(nqn)
                if n is not None and n.kind == names.NQN_LEG and n.ids[0] == w.c:
                    out.append('%s: leg subsystem %s' % (dn, nqn))
            for name, st in lvstores(cl).items():
                if name in others:
                    continue
                if name != own:
                    out.append('%s: lvol store %s' % (dn, name))
                    continue
                if st.get('free_clusters') != st.get('total_data_clusters'):
                    out.append('%s: store %s has %s of %s clusters free'
                               % (dn, name, st.get('free_clusters'),
                                  st.get('total_data_clusters')))
                for alias in lvols(cl, name):
                    out.append('%s: lvol %s' % (dn, alias))

        _with_client(w, dn, dn_checks)
    return out


def assert_nothing_left(w, **kw):
    import common
    probs = nothing_left(w, **kw)
    common.check(not probs, 'objects left: %s' % '; '.join(probs))
