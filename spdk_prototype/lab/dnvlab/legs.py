# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The CN agent's leg operations (the feature map's rows R5 "Leg health probe", R7 "Resync after
a crash, re-add", R8 "Repair", R9 "Forced start", R10 "md check", R26 "Leg migration between
DNs"): the leg step of a running mirror, the start's forced and retried forms, the token-0
refresh and the scrub. The worker changes a leg's role in the record (model.py: member, joining,
leaving; a hold; a forced-start confirmation); the primary's converge turns that into the
mirror's RPCs, as main's cn agent does for the worker's repair and migration.

Where it runs. cn.CnAgent's step 7 of a primary converge (cn.py's docstring): 7a start or
create (start(): a forced start when the group's syncup carries a confirmation for this term;
a start refused for a joining or leaving leg tried again without it), 7b the leg step (step())
of every mirror running at the term, 7c the rate (dnv_mirror_set_options {name, rate_mib_s}
when the status differs from the pool's). A mirror whose start is pending skips 7b and 7c.

The leg step (plan(), pure; step() issues it). Per record leg L of the group, S its slot in
dnv_mirror_get's legs[]: the slot whose bdev is L's leg bdev (dnv-{c}-{cn}-c9-{sp}-{leg}n1),
else the one whose uuid is L's reported uuid. "Reachable": bdev_nvme_get_controllers {name:
<L's controller>} lists a controller in state enabled. Errors are matched by code.

  L          S                         RPC                                 then
  held       any                       none                                ok "held"
  member     healthy                   none                                ok
  member     filling                   none                                ok (mode, done/total)
  member     failing, removed          none                                pending
  member     out or none, reachable    dnv_mirror_readd_leg {name, bdev}   ok, event leg_readd;
             (a bdev null after a                                          -EBUSY pending;
             REMOVE: by uuid)                                              -EALREADY ok;
                                                                           -ESTALE: remove
                                                                           {leg: S uuid}, add
                                                                           {bdev, wipe}: event
                                                                           lineage_wiped
                                                                           (CONTRACTS 5 item 8;
                                                                           the add -ENOSPC or
                                                                           -EBUSY after the
                                                                           remove: pending, the
                                                                           next pass adds);
                                                                           -EINVAL "no usable
                                                                           superblock", -ENOTSUP,
                                                                           -EPERM, -ENOENT: the
                                                                           same remove and add;
                                                                           -EINVAL "another
                                                                           array" or geometry:
                                                                           error, nothing written
  member     out or none, unreachable  none                                pending "unreachable"
  member, the target of a joining L'   none                                ok (L' handles it)
  joining    none, < 3 used slots      dnv_mirror_add_leg {bdev, wipe}     ok, event leg_add
  joining    none, 3 used, a leaving   dnv_mirror_remove_leg {leg: X}      the add next pass
             X of the group not healthy
  joining    none, 3 used, no such X   none                                error "a healthy leg
                                                                           leaves only by
                                                                           replace"
  joining    out, reachable            dnv_mirror_remove_leg {leg: S}      the add again next
                                                                           pass (its fill
                                                                           failed)
  joining X' none, X' healthy or out   dnv_mirror_replace_leg {old: X',    ok, event
                                       new, deadline_s: 600, wipe: true}   leg_replace; -EBUSY
                                                                           pending; another
                                                                           refusal: error
  joining X' filling                   none                                ok (mode, done/total)
  joining X' healthy, X' a slot        dnv_mirror_remove_leg {leg: X'}     the replace ended
                                                                           before its step 2
                                                                           (mirror DESIGN 9.6:
                                                                           the agent finishes
                                                                           it)
  joining    healthy, no X' slot       none                                report leg (role
                                                                           member), leg_gone
                                                                           (X')
  leaving    filling                   dnv_mirror_fail_leg {leg: bdev}     a replace drops it;
                                                                           an add leaves an out
                                                                           non-member
  leaving    healthy or out            dnv_mirror_remove_leg {leg}: once   -EBUSY "last
                                       every joining leg of the group is   healthy": error
                                       healthy (add, then remove); at 3
                                       used slots with L not healthy and
                                       a joining leg with no slot, at once
                                       (remove, then add)
  leaving    removed, empty, none      none                                report leg_gone
  a slot no leg names                  none                                pending "stray
                                                                           slot", never removed

Rows are named "<mirror> leg <leg id>"; after the step a report 'leg' per leg whose uuid or
state changed (model.Record.report). Events (cn.CnAgent's timeline, with the monotonic time):
leg_readd, leg_add, leg_replace, leg_remove, leg_fail, lineage_wiped, forced_start; a test's
hook 'before_leg_readd', 'before_leg_add' or 'before_leg_replace' runs right before that RPC
(cn.CnAgent._before; an add after a lineage's remove is a 'leg_add' there). A
row of a fill in progress, or of an RPC that started one, is ok: the agent has done its part
and the worker follows the fill in the mirror's status (the flows of flows.py and flows_m5.py
check that a converge's rows are ok, and a converge re-adds every out leg it can reach); a row
that waits for something outside (an unreachable leg, a busy slot) is pending.

The lineage hold (_lineage_hold): before the remove and add of an -ESTALE leg the agent reads
the leg's superblock (forced_record). A forced-start record that no confirmation of this term
names with that record's term and generation (model.Record.confirm_lineage_wipe, the syncup's
lineage_ok) holds the leg: a pending row naming the record, the event lineage_held (once per
hold), nothing removed or wiped. So does a superblock that cannot be read (failing closed; the
next pass reads it again). A confirmation is used once: the report 'lineage_wiped' drops the
leg's entry when the remove and add are made.

Start (start(), step 7a for a created group):
  - forced: the syncup's group carries force {term, legs} for this term (a person's
    confirmation, model.Record.confirm_forced_start): dnv_mirror_start {name, legs: <the
    confirmed legs' bdevs>, term, lease_group, force: true, lease_ms, deadline_ms, rate_mib_s}.
    Started (the answer's warning and forced true) or refused (an error row with the code):
    report 'forced' either way, one attempt per confirmation. The agent never forces otherwise.
  - else every attached leg of the group; a refusal naming a leg ("start refused: <verdict>:
    leg <bdev>", -EIO, -ENOENT, -EINVAL) whose role is joining or leaving: again without it (at
    most START_RETRIES per pass, CONTRACTS 5 item 4); a member leg refused while joining legs
    were given: once again without every joining leg (a joining side holding another array's
    superblock can win the start's reference-leg choice and make the member look foreign); a
    member leg refused otherwise: an error row, no retry (a person looks). -EAGAIN (healthy
    legs missing): pending (cn.parse_missing names the missing legs).

Worker-called: refresh_bitmaps(agent, sp) gives every mirror of the pool on the primary a token-0
bitmap from F3 now (the metadata mirror every region); scrub(agent, sp, group, action, regions,
rate_mib_s) runs dnv_mirror_scrub, after a refresh of that mirror's bitmap for "start" (the stored
one goes stale as the store allocates).
"""

import collections
import errno
import re

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, names
from . import rpc as lrpc
import dnv_rpc  # noqa: E402
import sbdecode  # noqa: E402  (mirror/test/harness)

RpcError = dnv_rpc.RpcError

MEMBER = 'member'
JOINING = 'joining'
LEAVING = 'leaving'

MAX_LEGS = 3                    # configured legs of a mirror; the 4th slot is a replace's
REPLACE_DEADLINE_S = 600        # above any capped copy with retries; the agent cancels by role
START_RETRIES = 3               # starts again without a refused joining or leaving leg, per pass
EMPTY = 'empty'

_REFUSED_LEG_RE = re.compile(r'start refused: (.+): leg (\S+)\s*$')

Slot = collections.namedtuple('Slot', 'slot uuid bdev state fill missed failure')
# One decision of the leg step: op (ok, pending, error, readd, add, replace, remove, fail,
# member, gone, held, stray), the record leg id (None for a stray slot), the slot, its
# arguments (bdev, old, new, target: the leg id a remove or a gone is about) and the row text.
Decision = collections.namedtuple('Decision', 'op leg slot args text')


# -- pure helpers --------------------------------------------------------------------------------

def parse_refused_leg(msg):
    """(verdict, leg bdev) of a start refusal that names one leg ("start refused: <verdict>:
    leg <bdev>", dnv_mirror_core.c), else None. The forced start's term refusal ("... leg <bdev>
    holds term <t>") is not one: its leg is not at fault."""
    m = _REFUSED_LEG_RE.search(msg or '')
    if m is None:
        return None
    return m.group(1).strip(), m.group(2)


def slots_of(status):
    """The slots of a dnv_mirror_get status that hold a leg (state not empty, or a bdev)."""
    out = []
    for x in (status or {}).get('legs') or ():
        st = x.get('state')
        if st == EMPTY and not x.get('bdev'):
            continue
        out.append(Slot(x.get('slot'), x.get('uuid') or None, x.get('bdev') or None, st,
                        x.get('fill'), x.get('missed_regions'), x.get('failure')))
    return out


def used_slots(status):
    """Slots the mirror counts as used (not empty): an add is refused -ENOSPC at MAX_LEGS."""
    return sum(1 for x in (status or {}).get('legs') or ()
               if x.get('state') not in (None, EMPTY))


def match_slot(slots, bdev, uuid):
    """The slot holding a leg: by its bdev, else by its reported uuid (a slot closed after a
    REMOVE has no bdev); None."""
    for x in slots:
        if bdev and x.bdev == bdev:
            return x
    if uuid:
        u = uuid.lower()
        for x in slots:
            if x.uuid and x.uuid.lower() == u:
                return x
    return None


def slot_ref(slot, bdev=None):
    """How an RPC names a slot's leg: its uuid (also with no bdev), else its bdev."""
    if slot is not None and slot.uuid:
        return slot.uuid
    if slot is not None and slot.bdev:
        return slot.bdev
    return bdev


def fill_text(slot):
    f = slot.fill or {}
    return '%s %s, %s %s/%s' % (slot.bdev or slot.uuid, slot.state, f.get('mode'), f.get('done'),
                                f.get('total'))


def plan(status, legs, bdev_of, attached, reachable):
    """The leg step of one mirror (the table of the module's docstring), pure: the decisions in
    the order they are issued (joining legs first, then members, then leaving legs, then stray
    slots).

    status: its dnv_mirror_get object; legs: the group's syncup legs (dicts: id, role,
    replaces, hold, uuid); bdev_of(leg id): the leg's bdev; attached: the leg ids attached on
    this pass; reachable(leg id): its controller is enabled (asked only for a leg that needs
    it)."""
    slots = slots_of(status)
    used = used_slots(status)
    by = {lg['id']: match_slot(slots, bdev_of(lg['id']), lg.get('uuid')) for lg in legs}
    role = {lg['id']: lg.get('role') or MEMBER for lg in legs}
    joining = [lg for lg in legs if role[lg['id']] == JOINING]
    replaced = {lg.get('replaces'): lg['id'] for lg in joining
                if lg.get('replaces') and not lg.get('hold')}
    pending_join = [lg['id'] for lg in joining
                    if by[lg['id']] is None or by[lg['id']].state != 'healthy']
    # a joining leg that has no slot yet and is not held: it needs a slot freed at 3 legs
    needs_room = any(by[lg['id']] is None and not lg.get('hold') for lg in joining)
    removes = set()             # leg ids a remove is planned for in this pass
    out = []

    def add(op, lid, slot=None, text='', **args):
        out.append(Decision(op, lid, slot, args, text))

    order = ([lg for lg in legs if role[lg['id']] == JOINING]
             + [lg for lg in legs if role[lg['id']] == MEMBER]
             + [lg for lg in legs if role[lg['id']] == LEAVING])
    for lg in order:
        lid = lg['id']
        S = by[lid]
        bdev = bdev_of(lid)
        r = role[lid]
        if lg.get('hold'):
            add('held', lid, S, 'held: left alone (%s)' % (S.state if S else 'no slot'))
            continue
        if r == JOINING:
            X = lg.get('replaces')
            XS = by.get(X) if X else None
            if S is None:
                if lid not in attached:
                    add('pending', lid, None, 'not attached')
                elif X and XS is not None:
                    if XS.state in ('healthy', 'out'):
                        add('replace', lid, None, 'replace of leg %s' % X,
                            old=slot_ref(XS), new=bdev, target=X)
                    else:
                        add('pending', lid, None, 'replace waits: leg %s is %s' % (X, XS.state))
                elif used < MAX_LEGS:
                    add('add', lid, None, 'add', bdev=bdev)
                else:
                    z = next((x['id'] for x in legs if role[x['id']] == LEAVING
                              and not x.get('hold') and by[x['id']] is not None
                              and by[x['id']].state != 'healthy'), None)
                    if z is not None and z not in removes:
                        removes.add(z)
                        add('remove', lid, by[z], 'leg %s removed first (%d legs); the add '
                            'next pass' % (z, used), leg=slot_ref(by[z]), target=z)
                    elif z is not None:
                        add('ok', lid, None, 'waits for the removal of leg %s' % z)
                    else:
                        add('error', lid, None, '%d legs: a healthy leg leaves only by replace'
                            % used)
            elif S.state == 'filling':
                add('ok', lid, S, 'filling: %s' % fill_text(S))
            elif S.state == 'healthy':
                if X and XS is not None:
                    if X not in removes:
                        removes.add(X)
                        add('remove', lid, XS, 'the replace of leg %s finished by its remove'
                            % X, leg=slot_ref(XS), target=X)
                    else:
                        add('ok', lid, S, 'healthy; leg %s being removed' % X)
                else:
                    add('member', lid, S, 'healthy: a member', gone=X)
            elif S.state == 'out':
                if not reachable(lid):
                    add('pending', lid, S, 'out, unreachable')
                elif lid not in removes:
                    removes.add(lid)
                    add('remove', lid, S, 'its fill ended out: removed, added again next pass',
                        leg=slot_ref(S, bdev), target=lid)
                else:
                    add('ok', lid, S, 'being removed')
            else:
                add('pending', lid, S, 'slot %s' % S.state)
        elif r == MEMBER:
            if lid in replaced:
                add('ok', lid, S, 'being replaced by leg %s (%s)' % (
                    replaced[lid], S.state if S else 'no slot'))
            elif S is not None and S.state == 'healthy':
                add('ok', lid, S, 'healthy')
            elif S is not None and S.state == 'filling':
                add('ok', lid, S, 'filling: %s' % fill_text(S))
            elif S is not None and S.state in ('failing', 'removed'):
                add('pending', lid, S, 'slot %s' % S.state)
            elif lid not in attached:
                add('pending', lid, S, '%s, not attached' % (S.state if S else 'no slot'))
            elif not reachable(lid):
                add('pending', lid, S, '%s, unreachable' % (S.state if S else 'no slot'))
            else:
                add('readd', lid, S, 're-add', bdev=bdev)
        else:
            if lid in removes:
                add('ok', lid, S, 'being removed')
            elif S is None or S.state in ('removed', EMPTY):
                add('gone', lid, S, 'gone from the mirror', target=lid)
            elif S.state == 'filling':
                add('fail', lid, S, 'leaving while filling: failed', leg=S.bdev or bdev)
            elif S.state in ('healthy', 'out'):
                if not pending_join or (used >= MAX_LEGS and S.state != 'healthy'
                                        and needs_room):
                    removes.add(lid)
                    add('remove', lid, S, 'leaving: removed', leg=slot_ref(S, bdev),
                        target=lid)
                else:
                    add('pending', lid, S, 'leaving waits for joining legs %s'
                        % ', '.join(str(x) for x in pending_join))
            else:
                add('pending', lid, S, 'leaving, slot %s' % S.state)
    known = {x.slot for x in by.values() if x is not None}
    for x in slots:
        if x.slot not in known:
            add('stray', None, x, 'stray slot %s (%s, %s): no leg of the record; left alone'
                % (x.slot, x.bdev or x.uuid, x.state))
    return out


def state_reports(status, legs, bdev_of):
    """[(leg id, {uuid, state})] of the legs whose reported uuid or state differs from the
    mirror's (state 'absent' for a leg with no slot)."""
    slots = slots_of(status)
    out = []
    for lg in legs:
        S = match_slot(slots, bdev_of(lg['id']), lg.get('uuid'))
        state = S.state if S is not None else 'absent'
        uuid = S.uuid if S is not None else None
        kw = {}
        if state != lg.get('state'):
            kw['state'] = state
        if uuid and uuid != lg.get('uuid'):
            kw['uuid'] = uuid
        if kw:
            out.append((lg['id'], kw))
    return out


def readd_refusal(exc):
    """What a refused dnv_mirror_readd_leg means: 'busy' (try next pass), 'done' (healthy or
    filling already), 'lineage' (-ESTALE: another lineage wrote it), 'new' (no usable
    superblock, removed, not a member: remove and add with wipe), 'foreign' (another array or
    geometry: nothing written), or 'error'."""
    if lrpc.is_errno(exc, errno.EBUSY):
        return 'busy'
    if lrpc.is_errno(exc, errno.EALREADY):
        return 'done'
    if lrpc.is_errno(exc, errno.ESTALE):
        return 'lineage'
    msg = (getattr(exc, 'message', '') or '').lower()
    if lrpc.is_errno(exc, errno.ENOTSUP, errno.EPERM, errno.ENOENT) or (
            lrpc.is_errno(exc, errno.EINVAL) and 'no usable superblock' in msg):
        return 'new'
    if lrpc.is_errno(exc, errno.EINVAL):
        return 'foreign'
    return 'error'


def start_legs(g, leg_bdevs):
    """[(leg id, bdev)] of the group's attached legs, in the record's order."""
    return [(lg['id'], leg_bdevs[lg['id']]) for lg in g['legs'] if lg['id'] in leg_bdevs]


# -- the agent's side ----------------------------------------------------------------------------

def _report(agent, sp, kind, obj_id, **kw):
    """A leg report to the worker (model.Record.report's keywords), counted in agent.reports
    so that cn.sync converges again with the next syncup."""
    agent.reports.append((sp, kind, obj_id, None))
    if agent.report_fn is not None:
        agent.report_fn(names.id_of(sp), kind, names.id_of(obj_id), None, **kw)


def _reachable(agent, sp, P):
    cache = {}

    def fn(lid):
        if lid not in cache:
            e = P.ctrlr(names.leg_ctrlr(agent.cluster, agent.cn, sp, lid), refresh=True)
            states = [x.get('state') for x in (e or {}).get('ctrlrs') or ()]
            cache[lid] = 'enabled' in states
        return cache[lid]
    return fn


def step(agent, s, g, mname, st, P, rows, leg_bdevs):
    """Steps 7b and 7c of the running mirror mname of group g (its syncup dict) at the
    syncup's term: the leg step, the reports, then the rate. Returns the decisions issued."""
    sp = s['sp']
    c, cn = agent.cluster, agent.cn

    def bdev_of(lid):
        return names.leg_bdev(c, cn, sp, lid)

    legs = g['legs']
    by_id = {lg['id']: lg for lg in legs}
    decisions = plan(st, legs, bdev_of, set(leg_bdevs), _reachable(agent, sp, P))
    changed = False
    gone = set()
    for d in decisions:
        label = '%s leg %s' % (mname, d.leg) if d.leg is not None else '%s slot %s' % (
            mname, d.slot.slot)
        if d.op in ('ok', 'held'):
            rows.ok(label, d.text)
        elif d.op in ('pending', 'stray'):
            rows.pending(label, d.text)
        elif d.op == 'error':
            rows.error(label, d.text)
        elif d.op == 'member':
            S = d.slot
            _report(agent, sp, 'leg', d.leg, uuid=S.uuid, state=S.state, role=MEMBER)
            if d.args.get('gone'):
                _report(agent, sp, 'leg_gone', d.args['gone'])
                gone.add(d.args['gone'])
            rows.ok(label, d.text + ('; leg %s gone' % d.args['gone'] if d.args.get('gone')
                                     else ''))
        elif d.op == 'gone':
            _report(agent, sp, 'leg_gone', d.leg)
            gone.add(d.leg)
            rows.ok(label, d.text)
        else:
            changed = _issue(agent, sp, mname, d, label, rows, g, int(s['term'])) or changed
    if changed:
        st = P.mirror(mname, refresh=True) or st
    for lid, kw in state_reports(st, legs, bdev_of):
        if lid in by_id and lid not in gone:
            _report(agent, sp, 'leg', lid, **kw)
    _rate(agent, s, mname, st, P, rows)
    return decisions


def _issue(agent, sp, mname, d, label, rows, g=None, term=None):
    """One RPC decision of the leg step, its refusals handled (module's docstring); True if the
    mirror may have changed. g: the group's syncup (its lineage_ok), term the syncup's."""
    cl = agent.c
    ev = dict(mirror=mname, leg=d.leg)
    if d.op == 'readd':
        agent._before(sp, 'leg_readd', **ev)
        try:
            cl.dnv_mirror_readd_leg(mname, d.args['bdev'])
        except RpcError as e:
            why = readd_refusal(e)
            if why == 'busy':
                rows.pending(label, 're-add: busy (%s)' % lrpc.err_text(e))
                return False
            if why == 'done':
                rows.ok(label, 're-add: %s' % lrpc.err_text(e))
                return False
            used = None
            if why == 'lineage':
                held, used = _lineage_hold(agent, sp, mname, d, label, rows, e, g, term)
                if held:
                    return False
            if why in ('lineage', 'new'):
                return _remove_and_add(agent, sp, mname, d, label, rows, e, why, used)
            rows.error(label, 're-add refused, nothing written: %s' % lrpc.err_text(e))
            return False
        agent._event(sp, 'leg_readd', **ev)
        rows.ok(label, 're-add started')
        return True
    if d.op == 'add':
        agent._before(sp, 'leg_add', **ev)
        try:
            cl.dnv_mirror_add_leg(mname, d.args['bdev'], wipe=True)
        except RpcError as e:
            if lrpc.is_errno(e, errno.EBUSY):
                rows.pending(label, 'add: busy (%s)' % lrpc.err_text(e))
            else:
                rows.error(label, 'add refused: %s' % lrpc.err_text(e))
            return False
        agent._event(sp, 'leg_add', **ev)
        rows.ok(label, 'add (with wipe) started')
        return True
    if d.op == 'replace':
        agent._before(sp, 'leg_replace', **ev)
        try:
            cl.dnv_mirror_replace_leg(mname, d.args['old'], d.args['new'], REPLACE_DEADLINE_S,
                                      wipe=True)
        except RpcError as e:
            if lrpc.is_errno(e, errno.EBUSY):
                rows.pending(label, 'replace: busy (%s)' % lrpc.err_text(e))
            else:
                rows.error(label, 'replace refused: %s' % lrpc.err_text(e))
            return False
        agent._event(sp, 'leg_replace', old=d.args['old'], target=d.args.get('target'), wipe=True,
                     **ev)
        rows.ok(label, 'replace (with wipe) of leg %s started' % d.args.get('target'))
        return True
    if d.op == 'remove':
        return _remove(agent, sp, mname, d.args['leg'], d.args.get('target'), label, rows,
                       d.text)
    if d.op == 'fail':
        try:
            cl.dnv_mirror_fail_leg(mname, d.args['leg'])
        except RpcError as e:
            rows.error(label, 'fail refused: %s' % lrpc.err_text(e))
            return False
        agent._event(sp, 'leg_fail', **ev)
        rows.ok(label, d.text)
        return True
    raise ValueError('leg step op %r' % (d.op,))


def _remove(agent, sp, mname, ref, target, label, rows, text):
    try:
        agent.c.dnv_mirror_remove_leg(mname, ref)
    except RpcError as e:
        if lrpc.is_errno(e, errno.EALREADY, errno.ENOENT):
            rows.ok(label, '%s: %s' % (text, lrpc.err_text(e)))
            return True
        if lrpc.is_errno(e, errno.EBUSY) and 'last healthy' not in (e.message or ''):
            rows.pending(label, 'remove of %s: busy (%s)' % (ref, lrpc.err_text(e)))
            return False
        rows.error(label, 'remove of %s refused: %s' % (ref, lrpc.err_text(e)))
        return False
    agent._event(sp, 'leg_remove', mirror=mname, leg=target, ref=ref)
    rows.ok(label, text)
    return True


class SbUnreadable(Exception):
    """A leg's superblock could not be read or decoded (forced_record)."""


def forced_record(agent, bdev):
    """(term, generation, left-out mask) of the forced-start record in the superblock of leg
    bdev, or None (a superblock read whose record is empty). SbUnreadable when the read fails
    or no slot decodes (the caller fails closed: _lineage_hold). The agent reads its own leg's
    two slots (dnvtest_read_raw here, sbdecode.leg_pick; the Go port reads the leg itself)."""
    try:
        pk = sbdecode.leg_pick(agent.c, bdev)
    except Exception as e:  # noqa: BLE001 - an RPC error, a timeout, a short read
        raise SbUnreadable(lrpc.err_text(e)) from e
    sb = pk.sb
    if sb is None:
        raise SbUnreadable('no valid superblock slot (%s)' % (pk.error,))
    if not int(getattr(sb, 'forced_term', 0) or 0):
        return None
    return (int(sb.forced_term), int(sb.forced_generation), int(sb.forced_left_out_mask))


def lineage_confirmed(g, term, leg, rec):
    """True if the group's syncup g carries, for term, a person's confirmation of the wipe of
    leg (its 16-digit id) holding exactly the forced-start record rec (term, generation)."""
    lo = (g or {}).get('lineage_ok') or {}
    if term is None or int(lo.get('term', -1)) != int(term):
        return False
    return any(x.get('id') == leg and int(x.get('forced_term', -1)) == rec[0]
               and int(x.get('forced_generation', -1)) == rec[1] for x in lo.get('legs') or ())


def _lineage_hold(agent, sp, mname, d, label, rows, exc, g, term):
    """A re-add refused -ESTALE (another lineage wrote the leg). The leg is held (a pending
    row, the event lineage_held; nothing removed or wiped) when its superblock carries a
    forced-start record that no confirmation of this term names with that record's term and
    generation (Record.confirm_lineage_wipe), and, failing closed, when its superblock cannot be
    read (the mirror read it a moment ago: the next pass reads it again). Returns (held, group
    id of the confirmation the wipe uses or None)."""
    try:
        rec = forced_record(agent, d.args['bdev'])
    except SbUnreadable as err:
        _held_event(agent, sp, mname, d.leg, exc, unreadable=str(err))
        rows.pending(label, 're-add refused (%s): another lineage wrote the leg and its '
                     'superblock could not be read (%s): held, not wiped (the next pass reads '
                     'it again)' % (lrpc.err_text(exc), err))
        return True, None
    if rec is None:
        return False, None
    if lineage_confirmed(g, term, d.leg, rec):
        return False, g['id']
    _held_event(agent, sp, mname, d.leg, exc, forced_term=rec[0], forced_generation=rec[1])
    rows.pending(label, 're-add refused (%s): another lineage wrote the leg and its superblock '
                 'carries a forced-start record (term %d, generation %d): its wipe waits for a '
                 'person\'s confirmation of that record' % (lrpc.err_text(exc), rec[0], rec[1]))
    return True, None


def _held_event(agent, sp, mname, leg, exc, **kw):
    """The event lineage_held, once per hold: not again while the leg's last leg event is the
    same hold (a held leg is refused on every pass)."""
    last = next((e for e in reversed(agent.timeline)
                 if e.get('mirror') == mname and e.get('leg') == leg
                 and e.get('event') in ('lineage_held', 'lineage_wiped', 'leg_readd',
                                        'leg_add', 'leg_remove')), None)
    if last is not None and last.get('event') == 'lineage_held' and all(
            last.get(k) == v for k, v in kw.items()):
        return
    agent._event(sp, 'lineage_held', mirror=mname, leg=leg, refusal=exc.message, **kw)


def _remove_and_add(agent, sp, mname, d, label, rows, exc, why, used=None):
    """A re-add refused for a leg another lineage wrote (-ESTALE), or that has no usable
    superblock, was removed, or is no member: its slot removed (if it has one) and the leg
    added again as a new one, with wipe (CONTRACTS 5 item 8; mirror DESIGN 9.3). The mirror
    answers a remove once the remove superblock is durable, before it closes the slot and makes
    it empty (dnv_mirror_fill.c remove_drained_cb), so an add right after it can find the slot
    still counted (-ENOSPC at 3 legs) or busy: the add is then pending, and the next pass
    re-adds the leg (refused again: its slot is gone) and adds it. used: the group whose
    person's confirmation allowed the wipe: reported used ('lineage_wiped') once the slot
    is removed and the add made or due, so that it allows no second wipe."""
    S = d.slot
    removed = False
    if S is not None:
        try:
            agent.c.dnv_mirror_remove_leg(mname, slot_ref(S, d.args['bdev']))
        except RpcError as e:
            if not lrpc.is_errno(e, errno.EALREADY, errno.ENOENT):
                rows.error(label, 're-add refused (%s); the remove of its slot refused: %s'
                           % (lrpc.err_text(exc), lrpc.err_text(e)))
                return True
        agent._event(sp, 'leg_remove', mirror=mname, leg=d.leg, ref=slot_ref(S))
        removed = True
    agent._before(sp, 'leg_add', mirror=mname, leg=d.leg)
    try:
        agent.c.dnv_mirror_add_leg(mname, d.args['bdev'], wipe=True)
    except RpcError as e:
        if lrpc.is_errno(e, errno.EBUSY) or (removed and lrpc.is_errno(e, errno.ENOSPC)):
            if why == 'lineage':
                agent._event(sp, 'lineage_wiped', mirror=mname, leg=d.leg,
                             refusal=exc.message, add='next pass')
                _used(agent, sp, used, d.leg)
            rows.pending(label, 're-add refused (%s): removed; the add next pass (%s)'
                         % (lrpc.err_text(exc), lrpc.err_text(e)))
            return True
        rows.error(label, 're-add refused (%s); removed, then the add refused: %s'
                   % (lrpc.err_text(exc), lrpc.err_text(e)))
        return True
    if why == 'lineage':
        agent._event(sp, 'lineage_wiped', mirror=mname, leg=d.leg, refusal=exc.message)
        _used(agent, sp, used, d.leg)
        rows.ok(label, 'another lineage: removed and added with wipe (%s)%s'
                % (lrpc.err_text(exc), ', as a person confirmed' if used else ''))
    else:
        agent._event(sp, 'leg_add', mirror=mname, leg=d.leg, refusal=exc.message)
        rows.ok(label, 're-add refused (%s): removed and added with wipe' % lrpc.err_text(exc))
    return True


def _used(agent, sp, group, leg):
    """A person's lineage confirmation used for leg: reported (Record.report 'lineage_wiped'
    drops the leg from the group's lineage_ok)."""
    if group is not None:
        _report(agent, sp, 'lineage_wiped', group, leg=names.id_of(leg))


def _rate(agent, s, mname, st, P, rows):
    """Step 7c: the pool's rate cap (MiB/s, 0 none) on the mirror when its status differs."""
    want = int(s.get('rate_mib_s') or 0)
    have = int((st or {}).get('rate_mib_s') or 0)
    if want == have:
        return
    agent.c.dnv_mirror_set_options(mname, rate_mib_s=want)
    P.mirror(mname, refresh=True)
    rows.ok(mname + ' rate', 'rate_mib_s %d (was %d)' % (want, have))


def start(agent, s, g, mname, leg_bdevs, rows, opts):
    """Step 7a's start of a created group (module's docstring): (answer, leg ids given), or
    (None, None) with its row (pending or error)."""
    sp, t = s['sp'], int(s['term'])
    force = g.get('force')
    if force and int(force.get('term', -1)) == t:
        return _forced(agent, s, g, mname, leg_bdevs, rows, opts, force)
    legs = start_legs(g, leg_bdevs)
    roles = {lg['id']: lg.get('role') or MEMBER for lg in g['legs']}
    left_out = []
    joins_dropped = False
    for _ in range(START_RETRIES + 1):
        try:
            res = agent.c.dnv_mirror_start(mname, [b for _, b in legs], t, s['lease_group'],
                                           **opts)
        except RpcError as e:
            msg = e.message or ''
            if lrpc.is_errno(e, errno.EAGAIN) or 'healthy legs missing:' in msg:
                from . import cn as cn_mod
                miss = cn_mod.parse_missing(msg)
                rows.pending(mname, 'start refused: healthy legs missing: %s'
                             % (', '.join(miss) or msg))
                return None, None
            bad = parse_refused_leg(msg)
            lid = next((x for x, b in legs if bad and b == bad[1]), None)
            if (lid is not None and lrpc.is_errno(e, errno.EIO, errno.ENOENT, errno.EINVAL)
                    and roles.get(lid) in (JOINING, LEAVING) and len(left_out) < START_RETRIES):
                left_out.append(lid)
                legs = [(x, b) for x, b in legs if x != lid]
                rows.ok('%s leg %s' % (mname, lid), 'start refused it (%s, %s): started again '
                        'without it' % (bad[0], roles.get(lid)))
                continue
            joins = [x for x, _b in legs if roles.get(x) == JOINING]
            if (lid is not None and lrpc.is_errno(e, errno.EIO, errno.ENOENT, errno.EINVAL)
                    and joins and not joins_dropped):
                # a member refused while joining legs were given: a joining side holding
                # another array's superblock can be the start's reference (the array most
                # given legs hold, a tie by the larger key: dnv_start_ref_leg), and then the
                # member is the "foreign" one. A joining leg is no member of S: once more
                # without every joining leg.
                joins_dropped = True
                left_out.extend(joins)
                legs = [(x, b) for x, b in legs if roles.get(x) != JOINING]
                for x in joins:
                    rows.ok('%s leg %s' % (mname, x), 'start refused member leg %s (%s) with '
                            'joining legs given: started again without them' % (lid, bad[0]))
                continue
            rows.error(mname, 'start refused: %s' % lrpc.err_text(e))
            return None, None
        return res, [x for x, _ in legs]
    rows.error(mname, 'start refused after %d legs left out: %s' % (len(left_out), left_out))
    return None, None


def _forced(agent, s, g, mname, leg_bdevs, rows, opts, force):
    sp, t = s['sp'], int(s['term'])
    ids = list(force.get('legs') or ())
    missing = [x for x in ids if x not in leg_bdevs]
    if missing:
        rows.pending(mname, 'forced start (term %d) waits for legs %s to be attached'
                     % (t, ', '.join(missing)))
        return None, None
    bdevs = [leg_bdevs[x] for x in ids]
    try:
        res = agent.c.dnv_mirror_start(mname, bdevs, t, s['lease_group'], force=True, **opts)
    except RpcError as e:
        _report(agent, sp, 'forced', g['id'], term=t)
        agent._event(sp, 'forced_start', mirror=mname, term=t, legs=ids,
                     refused=lrpc.err_text(e))
        rows.error(mname, 'forced start (term %d, legs %s) refused: %s'
                   % (t, ', '.join(ids), lrpc.err_text(e)))
        return None, None
    warning = res.get('warning') if isinstance(res, dict) else None
    forced = res.get('forced') if isinstance(res, dict) else None
    _report(agent, sp, 'forced', g['id'], term=t)
    agent._event(sp, 'forced_start', mirror=mname, term=t, legs=ids, warning=warning,
                 forced=forced)
    rows.ok(mname, 'forced start on %s, term %d (forced %s): %s'
            % (', '.join(bdevs), t, forced, warning))
    return res, ids


# -- worker-called ---------------------------------------------------------------------------------

def _primary_syncup(agent, sp):
    sp = names.hex16(names.id_of(sp))
    for s in agent.syncups():
        if s['sp'] == sp and s['role'] == 'primary':
            return s
    raise ValueError('%s holds no primary cntlr of pool %s' % (agent.name, sp))


def refresh_bitmaps(agent, sp, mirrors=None):
    """dnv_mirror_set_data_regions {name, token: 0, region_count, bitmap} from F3 read now, for
    every mirror of pool sp on this (primary) CN, or only those named: the metadata mirror gets
    every region. Safe while a resync runs (CONTRACTS 1: a region without a used cluster at the
    read is unused, and a cluster claimed later is zeroed on every leg before it is mapped).
    {mirror: (regions given, region count)}."""
    s = _primary_syncup(agent, sp)
    out = {}
    for slc in s.get('slices') or ():
        cname = names.slice_concat(agent.cluster, agent.cn, s['sp'], slc['id'])
        lvs = names.slice_store(agent.cluster, s['sp'], slc['id'])
        cst = agent.c.get_concat(cname)
        if cst is None:
            raise ValueError('%s: no concat %s' % (agent.name, cname))
        lay = bitmap.concat_layout(cst)
        used = bitmap.used_clusters(agent.c, lvs)
        regs = bitmap.slice_regions(used.ranges, lay, used.cluster_size, s['region_size'])
        for mem in lay:
            if mirrors is not None and mem.bdev not in mirrors:
                continue
            n = bitmap.region_count_of(mem.size, s['region_size'])
            r = range(n) if mem.index == 0 else regs.get(mem.bdev, range(n))
            bitmap.give(agent.c, mem.bdev, 0, n, r)
            out[mem.bdev] = (len(r), n)
    return out


def scrub(agent, sp, group, action='start', regions=None, rate_mib_s=None):
    """dnv_mirror_scrub of group's mirror on this primary: for 'start', its token-0 bitmap
    refreshed from F3 first; 'repair' with regions; 'stop'. The call's answer."""
    sp_hex = names.hex16(names.id_of(sp))
    mname = names.group_mirror(agent.cluster, agent.cn, sp_hex, names.id_of(group))
    if action == 'start':
        refresh_bitmaps(agent, sp, mirrors=[mname])
    res = agent.c.dnv_mirror_scrub(mname, action, rate_mib_s=rate_mib_s, regions=regions)
    agent._event(sp_hex, 'scrub', mirror=mname, action=action,
                 regions=None if regions is None else len(regions))
    return res
