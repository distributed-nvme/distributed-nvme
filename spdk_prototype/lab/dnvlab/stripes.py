# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The CN agent's stripes (stripe/design/DESIGN.md 2 and 11), and the pure rules they and the
flows rest on.

A volume of a pool of N > 1 slices is, per slice, a thin lvol c3-{td} in the slice's store, and
one dnv_stripe dnv-{c}-{cn}-c4-{sp}-{td} over those lvols in slice-index order (members
"<store>/c3-{td}", the aliases), with the pool's stripe unit U (the syncup's stripe_unit, main's
FitStripe: sizes.fit_stripe) and the UUID names.stripe_uuid(c, sp, td); the volume's gate sits
on the stripe. A volume of one slice has no stripe: its gate sits on the lvol (DESIGN 15, point
2). A snapshot volume is a stripe over its clones c3-{v}, with the origin's N and U
(DESIGN 11, "Snapshot"). The stripe holds nothing on disk: it is made again at every bring-up,
by every primary, with the same name and UUID.

The pure maps (DESIGN 2.2, 2.3, 2.5), in units of the caller's choice (blocks, or bytes with u
in bytes: the map is linear inside a unit): member_of(x, n, u) -> (i, m), stripe_block(i, m, n,
u) -> x, below(x, i, n, u) = F_i(x), share(a, b, i, n, u) -> (first, count), view_block(m, i,
n, u). Over bytes: locate(offset, n, unit), touched_clusters(offset, length, n, unit, cluster)
and freed_clusters(...) (DESIGN 2.4: a member's share frees its whole clusters only). The flows
use only these to predict which member, and which member cluster, a volume byte lands on.
geometry_problem() is the module's refusals of DESIGN 2.1; status_problems() the record against
dnv_stripe_get (DESIGN 11, "Bring-up"). They are tested in lab/tests/unit/test_stripes.py,
against brute force over small geometries (the properties of the module's unit tests 1, 2 and
11).

The agent's part (cn.CnAgent calls it; the probe, cn.Probe, lists stripes by the bdev listing
and reads dnv_stripe_get per stripe, so that a target with no stripe costs no call):

  volume_stripe   step 11 (and 11b for a snapshot volume), once the volume's lvol is in every
                  slice's store: dnv_stripe_get; absent: dnv_stripe_create {name, members in
                  slice order, unit, uuid}; present, online, with the record's members, unit
                  and size and every member "present": adopted; another state: a pending row
                  (it is going away); any other difference: an error row naming it, and
                  nothing is deleted (DESIGN 15, point 13: the converge does not heal it).
                  Returns the gate's base (the stripe's name) or None.
  delete          dnv_stripe_delete; -EBUSY (claimed: a gate on it) is a pending row.
  holders         the gates of the target that hold a stripe: on it (any state but no_base),
                  or suspended with the action resume on it as their closed base (its deadline
                  would reopen it). The sweep deletes no stripe they hold.
  held_lvols      {member alias: stripe} of the members "present" in the listed stripes: the
                  sweep deletes no such lvol and unloads no store of one (the fork deletes a
                  claimed lvol, DESIGN 15, point 12: the order, not the stripe, protects it).
  over_store      the stripes with a member in a store (a re-stack of the slice deletes them
                  before its store unloads).

Teardown order (DESIGN 11): gates released, stripes deleted, lvols, then the stores unloaded
and the concats deleted (cn.CnAgent._teardown, _remove, _restack_begin). A deposed primary
deletes its stripes after its gates' release; a stripe whose gate could not be released stays,
and the abandoned unload still ends (the stripe lets its members go, DESIGN 7), writing nothing.
That teardown is then not done: the stripe, its members closed, which volume_stripe would never
adopt nor delete, is part of the pool's old stack (cn.CnAgent._old_stack), so the next converge
under a new term, or as a standby, runs the deposed teardown again (the gate's release, the
stripe's delete) before anything is built; once the pool is gone, the sweep deletes it.
"""

import errno

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import names
from . import rpc as lrpc
from . import sizes as sz
import dnv_rpc  # noqa: E402

RpcError = dnv_rpc.RpcError

PRODUCT = 'dnv_stripe'              # bdev_get_bdevs product_name of a stripe (a view's differs)
MIN_MEMBERS = 2
MAX_MEMBERS = sz.MAX_SLICES


# -- the maps (DESIGN 2.2, 2.3, 2.5) ------------------------------------------------------------

def member_of(x, n, u):
    """DESIGN 2.2: (member i, member position m) of stripe position x: unit s = x / u, i = s mod
    n, m = (s / n) u + x mod u."""
    s = x // u
    return s % n, (s // n) * u + x % u


def stripe_block(i, m, n, u):
    """DESIGN 2.2, the inverse: the stripe position of member i's position m."""
    return ((m // u) * n + i) * u + m % u


def below(x, i, n, u):
    """DESIGN 2.3: F_i(x), the number of member i's positions below stripe position x:
    (x / R) u + min(max((x mod R) - i u, 0), u), with R = n u."""
    row = n * u
    r = x % row
    lo = i * u
    inside = r - lo if r > lo else 0
    return (x // row) * u + min(inside, u)


def share(a, b, i, n, u):
    """DESIGN 2.3: member i's share of the stripe range [a, b), a <= b: (first, count), one
    contiguous member range [first, first + count); count 0: no share."""
    lo = below(a, i, n, u)
    return lo, below(b, i, n, u) - lo


def view_block(m, i, n, u):
    """DESIGN 2.5: the source position of view i's position m (the inverse map of member i)."""
    return stripe_block(i, m, n, u)


# -- bytes of a volume ------------------------------------------------------------------------

def locate(offset, n, unit):
    """(slice index, byte offset in that slice's lvol) of volume byte offset."""
    return member_of(offset, n, unit)


def touched_clusters(offset, length, n, unit, cluster=sz.CLUSTER_SIZE):
    """{slice index: sorted member clusters} that the volume bytes [offset, offset + length)
    touch (a write allocates them)."""
    out = {}
    for i in range(n):
        first, count = share(offset, offset + length, i, n, unit)
        if count:
            out[i] = list(range(first // cluster, (first + count - 1) // cluster + 1))
    return out


def freed_clusters(offset, length, n, unit, cluster=sz.CLUSTER_SIZE):
    """{slice index: sorted member clusters} wholly inside the slice's share of the volume
    bytes [offset, offset + length): what a discard of them frees in each lvol (DESIGN 2.4: one
    piece per member, and the blobstore frees a cluster only for a piece that covers it)."""
    out = {}
    for i in range(n):
        first, count = share(offset, offset + length, i, n, unit)
        lo = -(-first // cluster)
        hi = (first + count) // cluster
        if hi > lo:
            out[i] = list(range(lo, hi))
    return out


# -- the module's refusals (DESIGN 2.1) and the record's comparison (DESIGN 11) ------------------

def geometry_problem(n, unit, member_size=None, block_size=sz.BLOCK_SIZE):
    """(errno, text) of the refusal dnv_stripe_create gives a stripe of n members of
    member_size bytes with unit `unit`, or None (DESIGN 2.1 and 9)."""
    if n < MIN_MEMBERS:
        return errno.EINVAL, 'a stripe needs %d to %d members (got %d)' % (MIN_MEMBERS,
                                                                          MAX_MEMBERS, n)
    if n > MAX_MEMBERS:
        return errno.E2BIG, 'a stripe takes at most %d members (got %d)' % (MAX_MEMBERS, n)
    if not sz.STRIPE_MIN_UNIT <= unit <= sz.STRIPE_MAX_UNIT or unit & (unit - 1):
        return errno.EINVAL, 'the unit %d is not a power of two from %d to %d bytes' % (
            unit, sz.STRIPE_MIN_UNIT, sz.STRIPE_MAX_UNIT)
    if unit * n > sz.STRIPE_MAX_ROW:
        return errno.EINVAL, 'unit %d x %d members is above %d bytes' % (unit, n,
                                                                         sz.STRIPE_MAX_ROW)
    if unit % block_size or (unit // block_size) & (unit // block_size - 1):
        return errno.EINVAL, 'the unit %d is not a power-of-two multiple of the block size %d' \
            % (unit, block_size)
    if member_size is not None and (member_size < unit or member_size % unit):
        return errno.EINVAL, 'a member of %d bytes is not a non-zero multiple of the unit %d' \
            % (member_size, unit)
    return None


def status_problems(st, members, unit, size):
    """[] if st (a dnv_stripe_get object) is the record's stripe: members (their bdev names as
    given at create) in this order, each "present", the unit and the size in bytes; else what
    differs. The state is the caller's (a stripe being deleted is not adopted)."""
    p = []
    ms = sorted(st.get('members') or (), key=lambda m: m.get('index', 0))
    have = [m.get('bdev') for m in ms]
    if have != list(members):
        p.append('members %s, want %s' % (have, list(members)))
    for m in ms:
        if m.get('state') != 'present':
            p.append('member %s (%s) %s' % (m.get('index'), m.get('bdev'), m.get('state')))
    if st.get('unit') != unit:
        p.append('unit %s, want %d' % (st.get('unit'), unit))
    if st.get('size') != size:
        p.append('size %s, want %d' % (st.get('size'), size))
    return p


def is_stripe_bdev(b):
    """True if a bdev_get_bdevs entry is a dnv_stripe (not a member view): by its product name,
    or by a name that decodes as a lab stripe."""
    if b.get('product_name') == PRODUCT:
        return True
    d = names.parse_dm(b.get('name'))
    return d is not None and d.kind == names.KIND_STRIPE


def _gate_base_name(b):
    return b.get('name') if isinstance(b, dict) else b


# -- reads over the probe -----------------------------------------------------------------------

def holders(P, name):
    """[gate] of the target whose base is stripe `name` (any state but no_base), or which is
    suspended with the action resume and holds it as its closed base (its deadline would reopen
    it): a stripe they hold is not deleted."""
    out = []
    for g in sorted(P.gates):
        st = P.gates.get(g) or {}
        state = st.get('state')
        if state == 'no_base':
            continue
        if _gate_base_name(st.get('base')) == name:
            out.append(g)
        elif state == 'suspended' and _gate_base_name(st.get('closed_base')) == name and \
                (st.get('hold') or {}).get('action') == 'resume':
            out.append(g)
    return out


def held_lvols(P):
    """{member bdev name (an lvol's alias): stripe} of every member "present" in a stripe the
    probe lists."""
    out = {}
    for name in P.stripe_names():
        for m in (P.stripe(name) or {}).get('members') or ():
            if m.get('state') == 'present' and m.get('bdev'):
                out[m['bdev']] = name
    return out


def over_store(P, lvs):
    """[stripe] the probe lists with a member (in any state) in store lvs."""
    out = []
    for name in P.stripe_names():
        ms = (P.stripe(name) or {}).get('members') or ()
        if any((m.get('bdev') or '').split('/', 1)[0] == lvs for m in ms):
            out.append(name)
    return out


# -- the agent's steps ----------------------------------------------------------------------------

def volume_stripe(agent, s, P, rows, v, slices):
    """Volume v's stripe (a syncup volume of syncup s, its lvol in every slice of slices): made,
    adopted, or refused with a row. Returns the gate's base (the stripe's name) or None."""
    c, sp, td = agent.cluster, s['sp'], v['id']
    name = names.stripe(c, agent.cn, sp, td)
    members = [names.volume_alias(c, sp, x['id'], td) for x in slices]
    unit = s.get('stripe_unit')
    if not unit:
        rows.error(name, 'the syncup names no stripe unit for a pool of %d slices: no stripe, '
                   'no base' % len(slices))
        return None
    size = int(v['size'])
    st = P.stripe(name)
    if st is None:
        uuid = names.stripe_uuid(c, sp, td)
        try:
            res = agent.c.dnv_stripe_create(name, members, unit=unit, uuid=uuid)
        except RpcError as e:
            rows.error(name, 'create over %s (unit %d): %s' % (', '.join(members), unit,
                                                               lrpc.err_text(e)))
            return None
        P.bdev(name, refresh=True)
        if isinstance(res, dict) and res.get('name') == name:
            P.note_stripe(name, res)
        else:
            P.stripe(name, refresh=True)
        agent._event(sp, 'stripe_created', stripe=name, v=td, members=len(members))
        rows.ok(name, 'created over %d lvols in slice order (unit %d, %d bytes, uuid %s)'
                % (len(members), unit, size, uuid))
        return name
    if st.get('state') != 'online':
        rows.pending(name, 'state %s (operation %s): not adopted' % (st.get('state'),
                                                                    st.get('operation')))
        return None
    probs = status_problems(st, members, unit, size)
    if probs:
        rows.error(name, 'not the record\'s stripe (%s): not adopted, nothing deleted'
                   % '; '.join(probs))
        return None
    rows.ok(name, 'present (%d members, unit %d)' % (len(members), unit))
    return name


def delete(agent, name, P, rows):
    """dnv_stripe_delete; True once it is gone. -EBUSY (a gate claims it) is a pending row."""
    try:
        agent.c.dnv_stripe_delete(name)
    except RpcError as e:
        if not lrpc.is_not_found(e):
            if lrpc.is_errno(e, errno.EBUSY):
                rows.pending(name, 'not deleted: %s' % lrpc.err_text(e))
            else:
                rows.error(name, 'delete: %s' % lrpc.err_text(e))
            P.stripe(name, refresh=True)
            return False
    P.forget_stripe(name)
    rows.ok(name, 'deleted')
    return True
