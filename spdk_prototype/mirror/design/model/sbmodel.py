#!/usr/bin/env python3
# Carried 2026-12-06 with mirror/design/ (see the note atop its README.md): paths rewritten mechanically, nothing else changed.
"""Exhaustive model of the mirror's superblock and start rules.

It explores every interleaving of a small system: a few legs, a few
primaries (one per term), host writes, superblock writes that land leg by
leg, crashes, legs that go down and come back, fences, re-adds, a replace
and an orderly stop. It checks that the rules in ../DESIGN.md never lose an
acknowledged write and never let a read go back in time.

It models one data block. A leg's data is the set of write ids that have
landed on it, so a lost write stays visible even after later writes.

Run:
    python3 -B sbmodel.py           # the real rules, every configuration
    python3 -B sbmodel.py --mutants # also the deliberately broken variants
    python3 -B sbmodel.py --config two-legs --mutant any-start --trace

Every run stops at a state limit unless --limit 0 is given, so that a run
cannot take all the memory of a shared machine (see README.md for the
limits, and for the full runs that were made with --limit 0).

What is checked (see README.md in this folder):
    P1  a read returns every acknowledged write
    P2  a read returns every write that an earlier read returned
    I1  when a start completes, every healthy leg holds every acknowledged write
    A1  a write that an older primary acknowledges after a newer primary has
        started is on every leg of the newer primary's healthy set
    I3  once a newer primary has started, no older running primary can still
        reach a leg of its healthy set (so it can only freeze)

What is left out on purpose: the forced start (it may lose writes by
design), timing (the lease is modelled as "a primary opens its gate only
when every older primary has crashed, frozen or stopped"), regions (one
block), the blobstore, and the bitmap of regions with data.
"""

import argparse
import sys
import time
from collections import deque, namedtuple

SB = namedtuple("SB", "term gen healthy orderly")
Leg = namedtuple("Leg", "sb data adm up")
Prim = namedtuple(
    "Prim",
    "term status H gen recv need_eq gate inflight sbw no_orderly started",
)
Budget = namedtuple("Budget", "writes downs crashes elections readds")
State = namedtuple("State", "legs prims next_w acked observed removed budget")
Config = namedtuple(
    "Config",
    "name nlegs healthy spares replace_from writes downs crashes elections "
    "readds orderly",
)

EMPTY = frozenset()

# Default state limits. The depth-first search keeps a hash per state (about
# 80 bytes each in Python), the breadth-first search keeps whole states.
DFS_LIMIT = 20000000
BFS_LIMIT = 3000000

CONFIGS = [
    Config("two-legs", 2, frozenset({0, 1}), (), None,
           writes=2, downs=2, crashes=1, elections=2, readds=1, orderly=True),
    Config("three-legs", 3, frozenset({0, 1, 2}), (), None,
           writes=2, downs=2, crashes=1, elections=1, readds=1, orderly=True),
    Config("three-legs-two-takeovers", 3, frozenset({0, 1, 2}), (), None,
           writes=1, downs=2, crashes=1, elections=2, readds=1, orderly=False),
    Config("two-legs-takeovers", 2, frozenset({0, 1}), (), None,
           writes=1, downs=1, crashes=0, elections=2, readds=1, orderly=False),
    Config("one-leg-replaced", 2, frozenset({0}), (1,), 0,
           writes=2, downs=1, crashes=1, elections=1, readds=1, orderly=False),
    Config("two-legs-one-replaced", 3, frozenset({0, 1}), (2,), 0,
           writes=2, downs=1, crashes=1, elections=1, readds=1, orderly=False),
]

# Each mutant breaks one rule of the design. The model should find a
# violation for each one that matters; the README lists the outcome.
MUTANTS = {
    "any-start": "start from whatever fenced legs call themselves healthy "
                 "(no check that every leg the newest superblock names is present)",
    "quorum-start": "start from any n-m+1 fenced legs, dropping missing healthy "
                    "legs (the floor rule, used without a floor or grant)",
    "single-swap": "replace in one superblock write (new leg in, old leg out), "
                   "written to the new healthy set only",
    "early-ack": "acknowledge a write that failed on a leg before the new "
                 "superblock is on the remaining healthy legs",
    "no-equalize": "after an unclean start, serve reads without first making "
                   "the healthy legs equal",
    "no-fence": "start without fencing: the DN admits every primary",
    "remove-no-tombstone": "remove a leg without writing a 'removed' "
                           "superblock to it",
    "copy-during-write": "copy a re-added leg while a write issued before it "
                         "joined is still in flight",
    "no-anchor": "when the superblock that adds a leg fails on every leg of "
                 "the previous healthy set, keep the new leg as the only "
                 "healthy leg",
    "start-retry": "when the first superblock of a start fails on a leg, "
                   "retry the start without that leg",
}

MUTANT_CONFIGS = {
    "any-start": ["two-legs", "three-legs"],
    "quorum-start": ["two-legs", "three-legs"],
    "single-swap": ["one-leg-replaced", "two-legs-one-replaced"],
    "early-ack": ["two-legs", "three-legs"],
    "no-equalize": ["two-legs", "three-legs"],
    "no-fence": ["two-legs", "three-legs"],
    "remove-no-tombstone": ["one-leg-replaced", "two-legs-one-replaced"],
    "copy-during-write": ["two-legs", "three-legs"],
    "no-anchor": ["one-leg-replaced", "two-legs"],
    # Its trace is 22 steps long; on the larger configurations the
    # breadth-first search reaches its state limit before that depth.
    "start-retry": ["two-legs-takeovers"],
}


def fmt(s):
    return "{" + ",".join(str(x) for x in sorted(s)) + "}"


def fmt_sb(sb):
    if sb is None:
        return "none"
    return "t%d.g%d%s%s" % (sb.term, sb.gen, fmt(sb.healthy),
                            "+orderly" if sb.orderly else "")


def setp(st, k, **kw):
    ps = list(st.prims)
    ps[k] = ps[k]._replace(**kw)
    return st._replace(prims=tuple(ps))


def setleg(st, i, **kw):
    ls = list(st.legs)
    ls[i] = ls[i]._replace(**kw)
    return st._replace(legs=tuple(ls))


def spend(st, **kw):
    b = st.budget
    return st._replace(budget=b._replace(
        **{key: getattr(b, key) - val for key, val in kw.items()}))


class Model:
    def __init__(self, cfg, mutant=None):
        self.cfg = cfg
        self.mut = mutant
        self.members = cfg.healthy  # configured legs at creation

    # A primary reaches a leg when the leg is up and its DN admits that
    # primary's term (the fence). Without fencing every primary is admitted.
    def reach(self, s, p, i):
        leg = s.legs[i]
        if not leg.up:
            return False
        if self.mut == "no-fence":
            return True
        return leg.adm == p.term

    def initial(self):
        cfg = self.cfg
        legs = []
        for i in range(cfg.nlegs):
            if i in cfg.healthy:
                legs.append(Leg(SB(1, 1, cfg.healthy, False), EMPTY, 1, True))
            else:
                legs.append(Leg(None, EMPTY, 1, True))
        p = Prim(1, "run", cfg.healthy, 1, EMPTY, False, True, None, None,
                 False, True)
        return State(tuple(legs), (p,), 1, EMPTY, EMPTY, EMPTY,
                     Budget(cfg.writes, cfg.downs, cfg.crashes,
                            cfg.elections, cfg.readds))

    # ---- acknowledgement -------------------------------------------------
    def ack(self, s, k, w):
        # An older primary may still acknowledge a write that landed before
        # the fence; the write must then be on every healthy leg of every
        # newer primary that has started.
        viol = None
        for j in range(k + 1, len(s.prims)):
            p = s.prims[j]
            if p.started:
                for i in sorted(p.H):
                    if w not in s.legs[i].data:
                        viol = ("A1: t%d acknowledged w%d, which is missing "
                                "from L%d of t%d's healthy set"
                                % (s.prims[k].term, w, i, p.term))
        return s._replace(acked=s.acked | {w}), viol

    # ---- start -----------------------------------------------------------
    def try_start(self, s, k):
        p = s.prims[k]
        P = frozenset(i for i in range(len(s.legs)) if self.reach(s, p, i))
        sbs = [s.legs[i].sb for i in sorted(P) if s.legs[i].sb is not None]
        if not sbs:
            return None
        S = max(sbs, key=lambda x: (x.term, x.gen))
        if self.mut == "any-start":
            H = frozenset(i for i in P if s.legs[i].sb is not None
                          and i in s.legs[i].sb.healthy
                          and i not in s.removed)
            if not H:
                return None
        elif self.mut == "quorum-start":
            n = len(self.members)
            m = min(2, n)
            if len(P & self.members) < n - m + 1:
                return None
            H = S.healthy & P
            if not H:
                return None
        else:
            if not S.healthy <= P:
                return None  # refused: a leg the newest superblock names is missing
            H = S.healthy
        orderly_ok = S.orderly and all(s.legs[i].sb == S for i in H)
        need_eq = (not orderly_ok) and self.mut != "no-equalize"
        nsb = SB(p.term, S.gen + 1, H, False)
        s2 = setp(s, k, status="starting", H=H, gen=S.gen, need_eq=need_eq,
                  sbw=(nsb, H, EMPTY, EMPTY, ("start",)), started=True)
        label = ("t%d starts with legs %s: newest superblock %s, healthy %s%s"
                 % (p.term, fmt(P), fmt_sb(S), fmt(H),
                    "" if need_eq else ", no resync"))
        return (label, s2, None)

    # ---- superblock write completion ---------------------------------------
    def complete_sb(self, s, k):
        q = s.prims[k]
        nsb, tg, dn, fl, purpose = q.sbw
        failed_h = fl & nsb.healthy
        if failed_h and purpose[0] == "start" and self.mut != "start-retry":
            # A start counts only once its first superblock is on every leg
            # that the newest superblock named healthy. It is never retried
            # with fewer legs: the agent may try the whole start again.
            return [("t%d start superblock gen%d failed on %s: the start fails"
                     % (q.term, nsb.gen, fmt(failed_h)),
                     setp(s, k, status="idle", started=False, H=EMPTY,
                          gen=0, need_eq=False, sbw=None), None)]
        if failed_h:
            H2 = nsb.healthy - failed_h
            recv = q.recv
            if purpose[0] in ("readd", "swap"):
                joiner = purpose[-1]
                if joiner in failed_h:
                    recv = recv - {joiner}
                # Anchor rule: the retried superblock must still contain a
                # leg of the previous healthy set (q.H never holds the joiner
                # before the add completes). Without one, the joiner would
                # become healthy on its own and a start from the old legs
                # could not see it.
                if self.mut != "no-anchor" and not (H2 & (q.H - failed_h)):
                    return [("t%d superblock gen%d reached no leg of the "
                             "previous healthy set: joiner not promoted, stuck"
                             % (q.term, nsb.gen),
                             setp(s, k, status="frozen", gate=False, sbw=None,
                                  recv=recv - {joiner}), None)]
            if not H2:
                return [("t%d superblock gen%d reached no healthy leg: stuck"
                         % (q.term, nsb.gen),
                         setp(s, k, status="frozen", gate=False, sbw=None,
                              recv=recv), None)]
            nsb2 = SB(q.term, nsb.gen + 1, H2, nsb.orderly)
            return [("t%d superblock gen%d failed on %s, writes gen%d with %s"
                     % (q.term, nsb.gen, fmt(failed_h), nsb2.gen, fmt(H2)),
                     setp(s, k, H=q.H - failed_h, recv=recv,
                          sbw=(nsb2, H2, EMPTY, EMPTY, purpose)), None)]
        s2 = setp(s, k, sbw=None, H=nsb.healthy, gen=nsb.gen)
        viol = None
        kind = purpose[0]
        if kind == "start":
            s2 = setp(s2, k, status="run")
            for i in sorted(nsb.healthy):
                missing = s.acked - s2.legs[i].data
                if missing:
                    viol = ("I1: start of t%d completes with L%d missing "
                            "acknowledged write(s) %s" % (q.term, i, fmt(missing)))
        elif kind == "fail":
            s2, viol = self.ack(s2, k, purpose[1])
            s2 = setp(s2, k, inflight=None)
        elif kind in ("readd", "swap"):
            s2 = setp(s2, k, recv=s2.prims[k].recv - {purpose[-1]})
        elif kind == "orderly":
            s2 = setp(s2, k, status="stopped", gate=False)
        return [("t%d superblock gen%d %s is on every healthy leg (%s)"
                 % (q.term, nsb.gen, fmt(nsb.healthy), kind), s2, viol)]

    # ---- write completion --------------------------------------------------
    def complete_write(self, s, k):
        q = s.prims[k]
        w, tg, dn, fl = q.inflight
        failed_h = fl & q.H
        recv2 = q.recv - (fl & q.recv)
        if not failed_h:
            s2 = setp(s, k, inflight=None, recv=recv2)
            s2, viol = self.ack(s2, k, w)
            return [("t%d w%d done on every healthy leg: acknowledged"
                     % (q.term, w), s2, viol)]
        H2 = q.H - failed_h
        if not H2:
            s2 = setp(s, k, inflight=None, recv=recv2,
                      need_eq=self.mut != "no-equalize", no_orderly=True)
            return [("t%d w%d failed on every healthy leg: fails upward, "
                     "block marked may-differ" % (q.term, w), s2, None)]
        nsb = SB(q.term, q.gen + 1, H2, False)
        if self.mut == "early-ack":
            s2 = setp(s, k, inflight=None, recv=recv2, H=H2,
                      sbw=(nsb, H2, EMPTY, EMPTY, ("drop",)))
            s2, viol = self.ack(s2, k, w)
            return [("t%d w%d failed on %s: acknowledged before the superblock"
                     % (q.term, w, fmt(failed_h)), s2, viol)]
        s2 = setp(s, k, recv=recv2, H=H2,
                  sbw=(nsb, H2, EMPTY, EMPTY, ("fail", w)))
        return [("t%d w%d failed on %s: superblock gen%d %s first"
                 % (q.term, w, fmt(failed_h), nsb.gen, fmt(H2)), s2, None)]

    # ---- all transitions -----------------------------------------------------
    def successors(self, s):
        out = []
        cfg = self.cfg
        prims = s.prims
        newest = len(prims) - 1
        top = prims[newest]

        # A new owner is elected: a new term.
        if s.budget.elections > 0 and top.status != "idle":
            np_ = Prim(len(prims) + 1, "idle", EMPTY, 0, EMPTY, False, False,
                       None, None, False, False)
            out.append(("t%d elected" % np_.term,
                        spend(s._replace(prims=prims + (np_,)), elections=1),
                        None))

        # The newest owner's agent fences legs (DN stores the term first).
        if self.mut != "no-fence" and top.status in ("idle", "starting", "run"):
            for i, leg in enumerate(s.legs):
                if leg.up and leg.adm < top.term:
                    out.append(("L%d fenced for t%d" % (i, top.term),
                                setleg(s, i, adm=top.term), None))

        # The newest owner tries to start from every leg it has fenced.
        if top.status == "idle":
            r = self.try_start(s, newest)
            if r:
                out.append(r)

        for k, q in enumerate(prims):
            if q.status in ("idle", "starting", "run") and s.budget.crashes > 0:
                out.append(("t%d crashes" % q.term,
                            spend(setp(s, k, status="crashed", gate=False,
                                       inflight=None, sbw=None), crashes=1),
                            None))
            if q.status not in ("starting", "run"):
                continue

            # Lease: a primary that can reach no leg of its healthy set freezes.
            if not any(self.reach(s, q, i) for i in q.H):
                out.append(("t%d reaches no healthy leg: lease lost, frozen"
                            % q.term,
                            setp(s, k, status="frozen", gate=False), None))

            # Superblock write, one leg at a time.
            if q.sbw is not None:
                nsb, tg, dn, fl, purpose = q.sbw
                pending = tg - dn - fl
                for i in sorted(pending):
                    if self.reach(s, q, i):
                        s2 = setleg(s, i, sb=nsb)
                        s2 = setp(s2, k, sbw=(nsb, tg, dn | {i}, fl, purpose))
                        out.append(("t%d superblock gen%d lands on L%d"
                                    % (q.term, nsb.gen, i), s2, None))
                    else:
                        s2 = setp(s, k, sbw=(nsb, tg, dn, fl | {i}, purpose))
                        out.append(("t%d superblock gen%d fails on L%d"
                                    % (q.term, nsb.gen, i), s2, None))
                if not pending:
                    out.extend(self.complete_sb(s, k))

            if q.status != "run":
                continue

            # Host write: issue, land leg by leg, complete.
            if q.inflight is not None:
                w, tg, dn, fl = q.inflight
                pending = tg - dn - fl
                for i in sorted(pending):
                    if self.reach(s, q, i):
                        s2 = setleg(s, i, data=s.legs[i].data | {w})
                        s2 = setp(s2, k, inflight=(w, tg, dn | {i}, fl))
                        out.append(("t%d w%d lands on L%d" % (q.term, w, i),
                                    s2, None))
                    else:
                        s2 = setp(s, k, inflight=(w, tg, dn, fl | {i}))
                        out.append(("t%d w%d fails on L%d" % (q.term, w, i),
                                    s2, None))
                if not pending and q.sbw is None:
                    out.extend(self.complete_write(s, k))
            elif q.gate and q.sbw is None and s.budget.writes > 0:
                w = s.next_w
                s2 = setp(s, k, inflight=(w, q.H | q.recv, EMPTY, EMPTY))
                s2 = spend(s2._replace(next_w=w + 1), writes=1)
                out.append(("t%d issues w%d to %s" % (q.term, w, fmt(q.H | q.recv)),
                            s2, None))

            idle = q.inflight is None and q.sbw is None

            # The deadline drops an unreachable healthy leg (never the last).
            if idle and len(q.H) > 1:
                for i in sorted(q.H):
                    if not self.reach(s, q, i):
                        H2 = q.H - {i}
                        nsb = SB(q.term, q.gen + 1, H2, False)
                        out.append(("t%d drops unreachable L%d: superblock gen%d %s"
                                    % (q.term, i, nsb.gen, fmt(H2)),
                                    setp(s, k, H=H2,
                                         sbw=(nsb, H2, EMPTY, EMPTY, ("drop",))),
                                    None))
            for i in sorted(q.recv):
                if not self.reach(s, q, i):
                    out.append(("t%d stops filling unreachable L%d" % (q.term, i),
                                setp(s, k, recv=q.recv - {i}), None))

            # Resync after an unclean start: make the healthy legs equal.
            if q.need_eq and idle and all(self.reach(s, q, i) for i in q.H):
                src = min(q.H)
                d = s.legs[src].data
                diff = [i for i in sorted(q.H) if s.legs[i].data != d]
                for i in diff:
                    out.append(("t%d resync copies L%d to L%d" % (q.term, src, i),
                                setleg(s, i, data=d), None))
                if not diff:
                    out.append(("t%d resync done" % q.term,
                                setp(s, k, need_eq=False), None))

            # The gate opens once every older primary has stopped serving.
            if not q.gate and all(prims[j].status in ("crashed", "frozen", "stopped")
                                  for j in range(k)):
                out.append(("t%d opens its gate" % q.term,
                            setp(s, k, gate=True), None))

            # Reads, only between writes and after any resync.
            if q.gate and not q.need_eq and idle:
                for i in sorted(q.H):
                    if not self.reach(s, q, i):
                        continue
                    res = s.legs[i].data
                    viol = None
                    if not s.acked <= res:
                        viol = ("P1: t%d read from L%d misses acknowledged "
                                "write(s) %s" % (q.term, i, fmt(s.acked - res)))
                    elif not s.observed <= res:
                        viol = ("P2: t%d read from L%d lost write(s) %s that "
                                "an earlier read returned"
                                % (q.term, i, fmt(s.observed - res)))
                    out.append(("t%d reads L%d -> %s" % (q.term, i, fmt(res)),
                                s._replace(observed=s.observed | res), viol))

            # Re-add (or add the spare): the leg first receives writes ...
            if q.gate and q.sbw is None and s.budget.readds > 0:
                for x in range(len(s.legs)):
                    if x in q.H or x in q.recv or x in s.removed:
                        continue
                    if not self.reach(s, q, x):
                        continue
                    if s.legs[x].sb is None and x not in cfg.spares:
                        continue
                    out.append(("t%d starts filling L%d" % (q.term, x),
                                spend(setp(s, k, recv=q.recv | {x}), readds=1),
                                None))
            # ... then, once the writes issued before have ended, it is copied
            # and one superblock puts it in.
            for x in sorted(q.recv):
                ok_inflight = q.inflight is None or self.mut == "copy-during-write"
                if not (ok_inflight and q.sbw is None and not q.need_eq
                        and self.reach(s, q, x)):
                    continue
                srcs = [i for i in sorted(q.H) if self.reach(s, q, i)]
                if not srcs:
                    continue
                src = srcs[0]
                s2 = setleg(s, x, data=s.legs[src].data)
                if (self.mut == "single-swap" and x in cfg.spares
                        and cfg.replace_from in q.H):
                    old = cfg.replace_from
                    H2 = (q.H - {old}) | {x}
                    nsb = SB(q.term, q.gen + 1, H2, False)
                    s2 = setp(s2, k, sbw=(nsb, H2, EMPTY, EMPTY, ("swap", old, x)))
                    s2 = s2._replace(removed=s2.removed | {old})
                    label = ("t%d copies L%d from L%d and swaps out L%d: "
                             "superblock gen%d %s" % (q.term, x, src, old,
                                                      nsb.gen, fmt(H2)))
                else:
                    H2 = q.H | {x}
                    nsb = SB(q.term, q.gen + 1, H2, False)
                    s2 = setp(s2, k, sbw=(nsb, H2, EMPTY, EMPTY, ("readd", x)))
                    label = ("t%d copies L%d from L%d: superblock gen%d %s"
                             % (q.term, x, src, nsb.gen, fmt(H2)))
                out.append((label, s2, None))

            # Replace, second step: the old leg leaves, and gets a
            # "removed" superblock too.
            if (cfg.replace_from is not None and self.mut != "single-swap"
                    and idle and q.gate):
                old = cfg.replace_from
                new = cfg.spares[0]
                if old in q.H and new in q.H:
                    H2 = q.H - {old}
                    nsb = SB(q.term, q.gen + 1, H2, False)
                    tg = H2 if self.mut == "remove-no-tombstone" else H2 | {old}
                    s2 = setp(s, k, H=H2, sbw=(nsb, tg, EMPTY, EMPTY, ("out", old)))
                    s2 = s2._replace(removed=s2.removed | {old})
                    out.append(("t%d removes L%d: superblock gen%d %s"
                                % (q.term, old, nsb.gen, fmt(H2)), s2, None))

            # Orderly stop: after the drain, the superblock says so.
            if (cfg.orderly and idle and q.gate and not q.need_eq
                    and not q.no_orderly and not q.recv):
                nsb = SB(q.term, q.gen + 1, q.H, True)
                out.append(("t%d orderly stop: superblock gen%d" % (q.term, nsb.gen),
                            setp(s, k, sbw=(nsb, q.H, EMPTY, EMPTY, ("orderly",))),
                            None))

        # Legs go down and come back (the DN keeps the term it stored).
        for i, leg in enumerate(s.legs):
            if leg.up and s.budget.downs > 0:
                out.append(("L%d goes down" % i,
                            spend(setleg(s, i, up=False), downs=1), None))
            if not leg.up:
                out.append(("L%d comes back" % i, setleg(s, i, up=True), None))

        # I3 is checked on every state, not on one transition.
        return out

    def check_state(self, s):
        # A newer primary whose start has completed, and an older primary
        # that is still running (a "starting" one can neither serve nor
        # acknowledge, and its start fails once it loses a leg).
        started = [k for k, p in enumerate(s.prims)
                   if p.started and p.status in ("run", "stopped")]
        if not started:
            return None
        k_new = max(started)
        for j in range(k_new):
            q = s.prims[j]
            if q.status == "run":
                for i in q.H:
                    if self.reach(s, q, i):
                        return ("I3: t%d has started but older t%d can still "
                                "reach L%d of its healthy set"
                                % (s.prims[k_new].term, q.term, i))
        return None


def explore_dfs(model, limit=None, want_trace=False):
    """Depth-first search that keeps only a 64-bit hash of each visited state
    (hash compaction). It uses little memory, so the larger configurations
    fit; the price is a tiny chance that a hash collision hides a state, and
    traces that are not the shortest. The breadth-first search below gives
    shortest traces and is used for the mutants."""
    s0 = model.initial()
    seen = {hash(s0)}
    stats = {"states": 0, "transitions": 0, "starts": 0, "refused": 0,
             "takeover_reads": 0, "starts_with_leg_down": 0}
    labels = []
    stack = [(s0, None)]
    while stack:
        s, it = stack[-1]
        if it is None:
            stats["states"] += 1
            if limit and stats["states"] > limit:
                return None, stats, "state limit reached"
            v = model.check_state(s)
            if v:
                return {"violation": v, "steps": list(labels)}, stats, None
            top = s.prims[-1]
            if top.status == "idle":
                if any(model.reach(s, top, i) for i in range(len(s.legs))):
                    if model.try_start(s, len(s.prims) - 1) is None:
                        stats["refused"] += 1
            it = iter(model.successors(s))
            stack[-1] = (s, it)
        advanced = False
        for label, s2, viol in it:
            stats["transitions"] += 1
            if " starts with legs " in label:
                stats["starts"] += 1
                if not all(l.up for l in s2.legs):
                    stats["starts_with_leg_down"] += 1
            if " reads " in label and not label.startswith("t1 "):
                stats["takeover_reads"] += 1
            if viol:
                return {"violation": viol, "steps": labels + [label]}, stats, None
            h = hash(s2)
            if h not in seen:
                seen.add(h)
                labels.append(label)
                stack.append((s2, None))
                advanced = True
                break
        if not advanced:
            stack.pop()
            if labels and len(labels) >= len(stack):
                labels.pop()
    return None, stats, None


def explore(model, limit=None, want_trace=False):
    s0 = model.initial()
    parent = {s0: None}
    queue = deque([s0])
    stats = {"states": 0, "transitions": 0, "starts": 0, "refused": 0,
             "takeover_reads": 0, "starts_with_leg_down": 0}
    while queue:
        s = queue.popleft()
        stats["states"] += 1
        if limit and stats["states"] > limit:
            return None, stats, "state limit reached"
        v = model.check_state(s)
        if v:
            return trace(parent, s, v, want_trace), stats, None
        top = s.prims[-1]
        if top.status == "idle":
            if any(model.reach(s, top, i) for i in range(len(s.legs))):
                if model.try_start(s, len(s.prims) - 1) is None:
                    stats["refused"] += 1
        for label, s2, viol in model.successors(s):
            stats["transitions"] += 1
            if label.startswith("t") and " starts with legs " in label:
                stats["starts"] += 1
                if not all(l.up for l in s2.legs):
                    stats["starts_with_leg_down"] += 1
            if " reads " in label and not label.startswith("t1 "):
                stats["takeover_reads"] += 1
            if viol:
                if s2 not in parent:
                    parent[s2] = (s, label)
                return trace(parent, s2, viol, want_trace), stats, None
            if s2 not in parent:
                parent[s2] = (s, label)
                queue.append(s2)
    return None, stats, None


def trace(parent, s, viol, want):
    steps = []
    cur = s
    while parent[cur] is not None:
        prev, label = parent[cur]
        steps.append(label)
        cur = prev
    steps.reverse()
    return {"violation": viol, "steps": steps if want else steps}


def run(cfg, mutant, show_trace, limit, dfs=False):
    m = Model(cfg, mutant)
    if limit is None:
        limit = DFS_LIMIT if dfs else BFS_LIMIT
    t0 = time.time()
    search = explore_dfs if dfs else explore
    res, stats, note = search(m, limit=limit, want_trace=show_trace)
    dt = time.time() - t0
    name = mutant or "design"
    head = "%-22s %-20s" % (cfg.name, name)
    if note:
        print("%s %s after %d states (%.1fs)" % (head, note, stats["states"], dt))
        return None
    if res:
        print("%s VIOLATION after %d states (%.1fs): %s"
              % (head, stats["states"], dt, res["violation"]))
        if show_trace:
            for n, st in enumerate(res["steps"], 1):
                print("    %2d. %s" % (n, st))
        return res
    print("%s ok: %d states, %d transitions, %d starts (%d with a leg down), "
          "%d refused-start states, %d reads by later primaries (%.1fs)"
          % (head, stats["states"], stats["transitions"], stats["starts"],
             stats["starts_with_leg_down"], stats["refused"],
             stats["takeover_reads"], dt))
    return None


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("--config", help="run one configuration")
    ap.add_argument("--mutant", help="run one mutant")
    ap.add_argument("--mutants", action="store_true", help="also run every mutant")
    ap.add_argument("--trace", action="store_true", help="print violation traces")
    ap.add_argument("--limit", type=int, default=None,
                    help="state limit per run; default %d for the depth-first "
                         "design runs and %d for the breadth-first runs; 0 "
                         "means no limit" % (DFS_LIMIT, BFS_LIMIT))
    ap.add_argument("--bfs", action="store_true",
                    help="breadth-first search with full states for the design "
                         "run too (shortest traces, much more memory)")
    args = ap.parse_args()
    cfgs = [c for c in CONFIGS if not args.config or c.name == args.config]
    if not cfgs:
        sys.exit("unknown configuration")
    bad = 0
    if args.mutant:
        for c in cfgs:
            run(c, args.mutant, args.trace, args.limit)
        return
    print("== the design's rules ==")
    for c in cfgs:
        if run(c, None, args.trace, args.limit, dfs=not args.bfs):
            bad += 1
    if args.mutants:
        print("== mutants (each breaks one rule) ==")
        for mname, desc in MUTANTS.items():
            print("-- %s: %s" % (mname, desc))
            for c in cfgs:
                if c.name in MUTANT_CONFIGS[mname]:
                    run(c, mname, args.trace, args.limit)
    sys.exit(1 if bad else 0)


if __name__ == "__main__":
    main()
