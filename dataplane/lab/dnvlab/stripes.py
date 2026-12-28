# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The stripe's pure rules (stripe/design/DESIGN.md 2 and 11), which the flows and the checks rest
on.

A volume of a pool of N > 1 slices is, per slice, a thin lvol in the slice's store, and one
dnv_stripe over those lvols in slice-index order, with the pool's stripe unit U (dnv's
FitStripe: sizes.fit_stripe); the CN agent makes it (agent/cnagent) and the volume's gate sits
on it. A volume of one slice has no stripe: its gate sits on the lvol (DESIGN 15, point 2).

The pure maps (DESIGN 2.2, 2.3, 2.5), in units of the caller's choice (blocks, or bytes with u
in bytes: the map is linear inside a unit): member_of(x, n, u) -> (i, m), stripe_block(i, m, n,
u) -> x, below(x, i, n, u) = F_i(x), share(a, b, i, n, u) -> (first, count), view_block(m, i,
n, u). Over bytes: locate(offset, n, unit), touched_clusters(offset, length, n, unit, cluster)
and freed_clusters(...) (DESIGN 2.4: a member's share frees its whole clusters only). The flows
use only these to predict which member, and which member cluster, a volume byte lands on.
geometry_problem() is the module's refusals of DESIGN 2.1; status_problems() the record against
dnv_stripe_get (DESIGN 11, "Bring-up"; status.py's checks). They are tested in
lab/tests/unit/test_stripes.py, against brute force over small geometries (the properties of
the module's unit tests 1, 2 and 11).
"""

import errno

from . import sizes as sz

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
    differs. The stripe's state is the caller's to judge (status.stripe_problems wants it
    online)."""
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
