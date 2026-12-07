#!/usr/bin/env python3
# Carried 2026-12-06 with the investigation record (see the note atop docs/investigation/README.md): paths rewritten mechanically, nothing else changed.
"""
Small explicit-state model of the label / in-sync-set / start rules of draft R4+R5.
Written by the mirror-protocol-breaker reviewer. It is a model, not a test of any code.

One data block. A write is a version number. Each leg keeps: label (term, gen, S, RB), val.
The model explores every interleaving up to a depth bound and checks:
  I2: at every start (takeover or same-term re-creation) the chosen source holds the
      highest acknowledged version.
  I3: while a primary is alive, every leg of its in-memory in-sync set holds the highest
      acknowledged version (so a read from any in-sync leg is not stale).
Fencing is assumed perfect: a takeover happens only after the old primary is gone
(except the grant case, where loss shows as I2 at the new primary).

Switches select the rule variants; see CONFIGS at the bottom.
"""
import sys
from collections import deque
from itertools import combinations


def subsets(mask):
    """all sub-masks of mask, including 0 and mask"""
    s = mask
    out = []
    while True:
        out.append(s)
        if s == 0:
            break
        s = (s - 1) & mask
    return out


def bits(mask):
    i = 0
    out = []
    while mask:
        if mask & 1:
            out.append(i)
        mask >>= 1
        i += 1
    return out


def popcount(m):
    return bin(m).count("1")


class Cfg:
    def __init__(self, **kw):
        self.name = "cfg"
        self.N = 3                 # configured legs
        self.MIN = 2               # minimum in-sync set for an ack without a grant
        self.RMIN = 2              # fenced legs needed for a takeover
        self.START = "fixed"       # 'literal' (R4 wording) or 'fixed' (newest label of any role decides)
        self.LABEL_TO_RB = True    # labels are also written to rebuilding legs
        self.GRANT = False         # control plane may grant one-leg operation
        self.GRANT_IN_ETCD = False # start rule honours the grant record
        self.GRANT_SUPERSEDE = True  # a label newer than the grant with >= MIN legs ends the grant
        self.GRANT_CLEARED_AT_ONCE = False  # worker clears the record the moment the set is back at MIN
        self.GRANT_RENEWED_PER_TERM = True  # a takeover that runs on the granted leg alone gets a new record (term, 0, leg)
        self.RECREATE = False      # same-term re-creation of the mirror on a chosen leg subset
        self.UNIQUE_GEN = True     # a re-creation never reuses a generation attempted before in this term
        self.PROMO = "safe"        # 'naive': new leg gates acks only after its label is on all legs
        self.RB_FAIL_RESETS = True # a failed write to a rebuilding leg cancels its 'copied' state
        self.TAKEOVER_PARTIAL = True  # first label of a new term may land on a subset, then crash
        self.ACK_COMMITTED = False # an ack needs >= MIN legs whose in-sync label is durable on all of them
        self.START_NO_SINGLE = False  # a start that finds < MIN in-sync legs writes no label until a second leg is caught up
        self.MAXV = 3
        self.MAXTERM = 3
        self.DEPTH = 9
        self.INIT_RB = 0           # legs that start as rebuilding (mask)
        self.INIT_S = None
        for k, v in kw.items():
            setattr(self, k, v)


def key(label):
    return (label[0], label[1])


def start_rule(cfg, legs, X, grant):
    """returns list of (source, S0, RB0, note) alternatives; empty list = refuse"""
    out = []
    xs = bits(X)
    if cfg.GRANT_IN_ETCD and grant is not None:
        gterm, ggen, gleg = grant
        superseded = False
        if cfg.GRANT_SUPERSEDE:
            for i in xs:
                lab = legs[i][0]
                if key(lab) > (gterm, ggen) and popcount(lab[2]) >= cfg.MIN:
                    superseded = True
        if not superseded:
            if not (X >> gleg) & 1:
                return []
            return [(gleg, 1 << gleg, X & ~(1 << gleg), "grant")]
    if cfg.START == "literal":
        cands = [i for i in xs if (legs[i][0][2] >> i) & 1]
        if not cands:
            return []
        mk = max(key(legs[i][0]) for i in cands)
        top = [i for i in cands if key(legs[i][0]) == mk]
        for src in top:
            lab = legs[src][0]
            S0 = 0
            for i in top:
                if legs[i][0] == lab:
                    S0 |= 1 << i
            out.append((src, S0, X & ~S0, "literal"))
        return out
    # fixed: the newest label of any role decides the in-sync set
    mk = max(key(legs[i][0]) for i in xs)
    newest = {legs[i][0] for i in xs if key(legs[i][0]) == mk}
    note = "fixed"
    if len(newest) > 1:
        note = "AMBIG"       # equal keys, different content: must be impossible by construction
    for lab in newest:
        cand = X & lab[2]
        if cand == 0:
            continue
        for src in bits(cand):
            out.append((src, cand, X & ~cand, note))
    return out


def explore(cfg):
    N = cfg.N
    ALL = (1 << N) - 1
    S_init = cfg.INIT_S if cfg.INIT_S is not None else (ALL & ~cfg.INIT_RB)
    lab0 = (1, 0, S_init, cfg.INIT_RB)
    legs0 = tuple((lab0, 0) for _ in range(N))
    # primary: (term, gen, attempted, S, RB, RBdone, promo, stuck, granted)
    P0 = (1, 0, 0, S_init, cfg.INIT_RB, 0, None, False, False)
    # globals: acked, nextv, nterm, grant
    s0 = (legs0, P0, 0, 1, 2, None)
    seen = {s0: (None, "init")}
    q = deque([(s0, 0)])
    violations = []
    ambig = []
    refused_with_intact = []

    def emit(s, parent, act, depth):
        if s in seen:
            return
        seen[s] = (parent, act)
        legs, P, acked, nextv, nterm, grant = s
        if P is not None:
            Sm = P[3]
            for i in bits(Sm):
                if legs[i][1] < acked:
                    violations.append(("I3 stale in-sync leg %d" % i, s))
                    return
        q.append((s, depth + 1))

    def setlabel(legs, mask, lab):
        l = list(legs)
        for i in bits(mask):
            l[i] = (lab, l[i][1])
        return tuple(l)

    def setval(legs, mask, v):
        l = list(legs)
        for i in bits(mask):
            l[i] = (l[i][0], v)
        return tuple(l)

    while q:
        s, depth = q.popleft()
        if depth >= cfg.DEPTH:
            continue
        legs, P, acked, nextv, nterm, grant = s
        if P is not None:
            term, gen, att, S, RB, RBdone, promo, stuck, granted = P
            # crash
            emit((legs, None, acked, nextv, nterm, grant), s, "crash", depth)
            Scommit = S
            if cfg.ACK_COMMITTED and promo is not None:
                Scommit = S & ~(1 << promo[0])
            can_ack = (popcount(Scommit) >= cfg.MIN) or granted
            if not stuck and nextv <= cfg.MAXV and can_ack:
                v = nextv
                T = S | RB
                for D in subsets(T):
                    legsD = setval(legs, D, v)
                    # crash after the data went out
                    emit((legsD, None, acked, nextv + 1, nterm, grant), s,
                         "write v%d lands on %s, crash" % (v, bits(D)), depth)
                    failed = S & ~D
                    RBn, RBdn = RB, RBdone
                    if cfg.RB_FAIL_RESETS:
                        lost = RB & ~D
                        RBdn = RBdone & ~lost
                    if failed == 0:
                        Pn = (term, gen, att, S, RBn, RBdn, promo, False, granted)
                        emit((legsD, Pn, v, nextv + 1, nterm, grant), s,
                             "write v%d on %s acked" % (v, bits(D)), depth)
                        continue
                    S2 = S & ~failed
                    g2 = att + 1
                    if popcount(S2) >= cfg.MIN:
                        lab = (term, g2, S2, RBn)
                        for L in subsets(S2):
                            tgt = L | (RBn if cfg.LABEL_TO_RB else 0)
                            legsL = setlabel(legsD, tgt, lab)
                            if L == S2:
                                Pn = (term, g2, g2, S2, RBn, RBdn, None, False, granted)
                                emit((legsL, Pn, v, nextv + 1, nterm, grant), s,
                                     "write v%d on %s; drop %s; label g%d on %s; acked" %
                                     (v, bits(D), bits(failed), g2, bits(L)), depth)
                            else:
                                Pn = (term, gen, g2, S, RBn, RBdn, None, True, granted)
                                emit((legsL, Pn, acked, nextv + 1, nterm, grant), s,
                                     "write v%d on %s; drop %s; label g%d lands only on %s; HOLD" %
                                     (v, bits(D), bits(failed), g2, bits(L)), depth)
                    else:
                        Pn = (term, gen, att, S, RBn, RBdn, promo, True, granted)
                        emit((legsD, Pn, acked, nextv + 1, nterm, grant), s,
                             "write v%d on %s; would leave %s; HOLD" % (v, bits(D), bits(S2)), depth)
                        if cfg.GRANT and popcount(S2) == 1:
                            lab = (term, g2, S2, RBn)
                            tgt = S2 | (RBn if cfg.LABEL_TO_RB else 0)
                            legsL = setlabel(legsD, tgt, lab)
                            Pn = (term, g2, g2, S2, RBn, RBdn, None, False, True)
                            emit((legsL, Pn, v, nextv + 1, nterm, (term, g2, bits(S2)[0])), s,
                                 "write v%d on %s; GRANT one leg %s; label g%d; acked" %
                                 (v, bits(D), bits(S2), g2), depth)
            if not stuck:
                # add an absent leg as rebuilding (re-creation with the same in-sync legs)
                absent = ALL & ~(S | RB)
                for z in bits(absent):
                    g2 = att + 1
                    RB2 = RB | (1 << z)
                    if cfg.START_NO_SINGLE and popcount(S) < cfg.MIN and not granted:
                        Pn = (term, gen, att, S, RB2, RBdone, promo, False, granted)
                        emit((legs, Pn, acked, nextv, nterm, grant), s, "add leg %d as rebuilding (no label yet)" % z, depth)
                        continue
                    lab = (term, g2, S, RB2)
                    tgt = S | (RB2 if cfg.LABEL_TO_RB else 0)
                    legsL = setlabel(legs, tgt, lab)
                    gr = granted and popcount(S) < cfg.MIN
                    Pn = (term, g2, g2, S, RB2, RBdone, None, False, gr)
                    emit((legsL, Pn, acked, nextv, nterm, None if (cfg.GRANT_CLEARED_AT_ONCE and not gr) else grant), s,
                         "add leg %d as rebuilding (g%d)" % (z, g2), depth)
                # copy to a rebuilding leg
                for z in bits(RB & ~RBdone):
                    src = bits(S)[0]
                    legs2 = setval(legs, 1 << z, legs[src][1])
                    Pn = (term, gen, att, S, RB, RBdone | (1 << z), promo, False, granted)
                    emit((legs2, Pn, acked, nextv, nterm, grant), s, "copy to leg %d done" % z, depth)
                # promote a copied leg
                if promo is None:
                    for z in bits(RBdone):
                        g2 = att + 1
                        Sn = S | (1 << z)
                        RBn = RB & ~(1 << z)
                        lab = (term, g2, Sn, RBn)
                        full = Sn | (RBn if cfg.LABEL_TO_RB else 0)
                        for L in subsets(Sn):
                            tgt = L | (RBn if cfg.LABEL_TO_RB else 0)
                            legsL = setlabel(legs, tgt, lab)
                            if L == Sn:
                                gr = granted and popcount(Sn) < cfg.MIN
                                Pn = (term, g2, g2, Sn, RBn, RBdone & ~(1 << z), None, False, gr)
                                emit((legsL, Pn, acked, nextv, nterm, None if (cfg.GRANT_CLEARED_AT_ONCE and not gr) else grant), s,
                                     "promote leg %d (g%d on all)" % (z, g2), depth)
                            else:
                                if cfg.PROMO == "naive":
                                    # z gates nothing until the label is everywhere
                                    Pn = (term, gen, g2, S, RB, RBdone, (z, lab, L), False, granted)
                                else:
                                    # z gates acks from the moment the label is first sent
                                    Pn = (term, gen, g2, Sn, RBn, RBdone & ~(1 << z), (z, lab, L), False, granted)
                                emit((legsL, Pn, acked, nextv, nterm, grant), s,
                                     "promotion label of leg %d (g%d) lands only on %s" % (z, g2, bits(L)), depth)
                else:
                    z, lab, L = promo
                    Sn = lab[2]
                    RBn = lab[3]
                    if cfg.PROMO == "naive" or (S == Sn):
                        tgt = Sn | (RBn if cfg.LABEL_TO_RB else 0)
                        legsL = setlabel(legs, tgt, lab)
                        gr = granted and popcount(Sn) < cfg.MIN
                        Pn = (term, lab[1], att, Sn, RBn, RBdone & ~(1 << z), None, False, gr)
                        emit((legsL, Pn, acked, nextv, nterm, None if (cfg.GRANT_CLEARED_AT_ONCE and not gr) else grant), s,
                             "promotion of leg %d completes" % z, depth)
            # same-term re-creation on a chosen subset of legs
            if cfg.RECREATE:
                for k in range(2, N + 1):
                    for comb in combinations(range(N), k):
                        X = 0
                        for i in comb:
                            X |= 1 << i
                        alts = start_rule(cfg, legs, X, grant)
                        for (src, S0, RB0, note) in alts:
                            if note == "AMBIG":
                                ambig.append(("recreate", s))
                            if legs[src][1] < acked:
                                violations.append(("I2 re-creation source leg %d lacks acked v%d" % (src, acked), s))
                                continue
                            if cfg.UNIQUE_GEN:
                                g2 = att + 1
                            else:
                                gs = [legs[i][0][1] for i in bits(X) if legs[i][0][0] == term]
                                g2 = (max(gs) if gs else 0) + 1
                            lab = (term, g2, S0, RB0)
                            tgt = S0 | (RB0 if cfg.LABEL_TO_RB else 0)
                            legs2 = setval(legs, S0, legs[src][1])
                            legs2 = setlabel(legs2, tgt, lab)
                            Pn = (term, g2, max(att, g2), S0, RB0, 0, None, False, False)
                            emit((legs2, Pn, acked, nextv, nterm, grant), s,
                                 "re-create on %s: source %d, in-sync %s, label g%d (%s)" %
                                 (list(comb), src, bits(S0), g2, note), depth)
        else:
            if nterm > cfg.MAXTERM:
                continue
            any_ok = False
            for k in range(cfg.RMIN, N + 1):
                for comb in combinations(range(N), k):
                    X = 0
                    for i in comb:
                        X |= 1 << i
                    alts = start_rule(cfg, legs, X, grant)
                    for (src, S0, RB0, note) in alts:
                        any_ok = True
                        if note == "AMBIG":
                            ambig.append(("takeover", s))
                        if legs[src][1] < acked:
                            violations.append(("I2 takeover on %s: source leg %d has v%d, acked v%d (%s)" %
                                               (list(comb), src, legs[src][1], acked, note), s))
                            continue
                        lab = (nterm, 0, S0, RB0)
                        tgt = S0 | (RB0 if cfg.LABEL_TO_RB else 0)
                        legs2 = setval(legs, S0, legs[src][1])
                        gr = (note == "grant")
                        if cfg.START_NO_SINGLE and popcount(S0) < cfg.MIN and not gr:
                            Pn = (nterm, -1, -1, S0, RB0, 0, None, False, False)
                            emit((legs2, Pn, acked, nextv, nterm + 1, grant if cfg.GRANT_IN_ETCD else None), s,
                                 "takeover term %d on %s: source %d alone in sync, no label yet (%s)" %
                                 (nterm, list(comb), src, note), depth)
                            continue
                        legsL = setlabel(legs2, tgt, lab)
                        Pn = (nterm, 0, 0, S0, RB0, 0, None, False, gr)
                        g_after = grant if cfg.GRANT_IN_ETCD else None
                        if gr and cfg.GRANT_RENEWED_PER_TERM:
                            g_after = (nterm, 0, src)
                        emit((legsL, Pn, acked, nextv, nterm + 1, g_after), s,
                             "takeover term %d on %s: source %d, in-sync %s (%s)" %
                             (nterm, list(comb), src, bits(S0), note), depth)
                        if cfg.TAKEOVER_PARTIAL:
                            for L in subsets(tgt):
                                if L == tgt:
                                    continue
                                legsP = setlabel(legs, L, lab)
                                emit((legsP, None, acked, nextv, nterm + 1, grant), s,
                                     "takeover term %d on %s: first label lands only on %s, crash" %
                                     (nterm, list(comb), bits(L)), depth)
    return seen, violations, ambig


def trace(seen, s):
    out = []
    while s is not None:
        parent, act = seen[s]
        out.append((act, s))
        s = parent
    out.reverse()
    return out


def fmt_state(s):
    legs, P, acked, nextv, nterm, grant = s
    ls = []
    for i, (lab, val) in enumerate(legs):
        ls.append("L%d[(t%d,g%d) S=%s RB=%s v%d]" % (i, lab[0], lab[1], bits(lab[2]), bits(lab[3]), val))
    p = "P=dead"
    if P is not None:
        p = "P[t%d g%d S=%s RB=%s%s%s]" % (P[0], P[1], bits(P[3]), bits(P[4]),
                                           " HOLD" if P[7] else "", " GRANT" if P[8] else "")
    return "  ".join(ls) + "  " + p + "  acked=v%d grant=%s" % (acked, grant)


def run(cfg, show=1):
    seen, viol, ambig = explore(cfg)
    print("=== %s: states=%d violations=%d ambiguous-equal-keys=%d" %
          (cfg.name, len(seen), len(viol), len(ambig)))
    kinds = {}
    for (msg, s) in viol:
        k = msg.split(":")[0] if msg.startswith("I2 takeover") else msg.split(" leg")[0]
        kinds.setdefault(k, []).append((msg, s))
    for k, lst in kinds.items():
        lst.sort(key=lambda ms: len(trace(seen, ms[1])))
        print("  kind %-28s count=%d" % (k, len(lst)))
        for (msg, s) in lst[:show]:
            print("  shortest:", msg)
            for (act, st) in trace(seen, s):
                print("     -", act)
                print("        ", fmt_state(st))
    if ambig and not viol:
        kind, s = min(ambig, key=lambda ks: len(trace(seen, ks[1])))
        print("  first ambiguity (%s):" % kind)
        for (act, st) in trace(seen, s):
            print("     -", act)
            print("        ", fmt_state(st))
    return len(viol), len(ambig)


CONFIGS = {
    # the base rules as I would write them: 3 legs, sets >= 2, newest label of any role decides,
    # labels also on rebuilding legs, safe promotion, unique generations
    "base3": Cfg(name="base3"),
    # same, with same-term re-creation allowed (unique generations)
    "base3_recreate": Cfg(name="base3_recreate", RECREATE=True, DEPTH=8),
    # R4 wording: 'the in-sync-labelled leg with the highest (term, generation) in R'
    "literal3": Cfg(name="literal3", START="literal"),
    # one-leg grant, start rule does not know it
    "grant_not_in_start": Cfg(name="grant_not_in_start", GRANT=True),
    # one-leg grant, start rule honours the etcd record
    "grant_in_start": Cfg(name="grant_in_start", GRANT=True, GRANT_IN_ETCD=True),
    # R4 wording plus a grant
    "literal_grant": Cfg(name="literal_grant", START="literal", GRANT=True),
    # same-term re-creation that takes 'highest generation seen on my legs + 1'
    "recreate_reuse_gen": Cfg(name="recreate_reuse_gen", RECREATE=True, UNIQUE_GEN=False, DEPTH=8),
    # promotion where the new leg gates acks only after its label is on all legs
    "naive_promo": Cfg(name="naive_promo", PROMO="naive", INIT_RB=0b100, DEPTH=8),
    # failed write to a rebuilding leg does not cancel its 'copied' state
    "rb_fail_ignored": Cfg(name="rb_fail_ignored", RB_FAIL_RESETS=False, INIT_RB=0b100, DEPTH=8),
    # four configured in-sync legs (migration window), two fenced legs enough
    "four_legs_rmin2": Cfg(name="four_legs_rmin2", N=4, DEPTH=7, MAXV=2, MAXTERM=2, TAKEOVER_PARTIAL=False),
    # four legs, three fenced legs needed
    "four_legs_rmin3": Cfg(name="four_legs_rmin3", N=4, RMIN=3, DEPTH=7, MAXV=2, MAXTERM=2, TAKEOVER_PARTIAL=False),
    # four legs, minimum in-sync three, two fenced legs enough
    "four_legs_min3": Cfg(name="four_legs_min3", N=4, MIN=3, RMIN=2, DEPTH=7, MAXV=2, MAXTERM=2, TAKEOVER_PARTIAL=False),
    # labels not written to rebuilding legs
    "no_label_on_rb": Cfg(name="no_label_on_rb", LABEL_TO_RB=False),
    "no_label_on_rb_ackc": Cfg(name="no_label_on_rb_ackc", LABEL_TO_RB=False, ACK_COMMITTED=True),
    "literal3_ackc": Cfg(name="literal3_ackc", START="literal", ACK_COMMITTED=True),
    "base3_ackc": Cfg(name="base3_ackc", ACK_COMMITTED=True),
    "base3_deep": Cfg(name="base3_deep", DEPTH=11, MAXTERM=4),
    # everything I recommend together: newest label decides, ack on recorded set, grant in etcd,
    # same-term re-creation with unique generations
    "recommended_all": Cfg(name="recommended_all", ACK_COMMITTED=True, GRANT=True, GRANT_IN_ETCD=True,
                           RECREATE=True, DEPTH=7),
    "recommended_all_norecreate_deep": Cfg(name="recommended_all_norecreate_deep", ACK_COMMITTED=True, GRANT=True,
                                           GRANT_IN_ETCD=True, DEPTH=10, MAXTERM=4),
    # R4's own start wording, made safe: ack only on a recorded set, grant record in etcd with a generation
    "literal_ackc_grant_etcd": Cfg(name="literal_ackc_grant_etcd", START="literal", ACK_COMMITTED=True, GRANT=True,
                                   GRANT_IN_ETCD=True, DEPTH=10, MAXTERM=4),
    "literal_ackc_recreate": Cfg(name="literal_ackc_recreate", START="literal", ACK_COMMITTED=True, RECREATE=True, DEPTH=8),
    # R4's wording plus: record-then-ack, and no label for a start with one in-sync leg
    "literal_ackc_nosingle": Cfg(name="literal_ackc_nosingle", START="literal", ACK_COMMITTED=True,
                                 START_NO_SINGLE=True, DEPTH=10, MAXTERM=4),
    "literal_ackc_deep": Cfg(name="literal_ackc_deep", START="literal", ACK_COMMITTED=True, DEPTH=10, MAXTERM=4),
    "fixed_ackc_nosingle": Cfg(name="fixed_ackc_nosingle", ACK_COMMITTED=True, START_NO_SINGLE=True, DEPTH=10, MAXTERM=4),
    "literal_ackc_nosingle_grant": Cfg(name="literal_ackc_nosingle_grant", START="literal", ACK_COMMITTED=True,
                                       START_NO_SINGLE=True, GRANT=True, GRANT_IN_ETCD=True, DEPTH=9, MAXTERM=4),
    # R4 wording, record-then-ack, rebuilding legs never get a label (they keep their old 'in sync' label)
    "literal_ackc_nolabelrb_deep": Cfg(name="literal_ackc_nolabelrb_deep", START="literal", ACK_COMMITTED=True,
                                       LABEL_TO_RB=False, DEPTH=10, MAXTERM=4),
    # the rule set I recommend, all switches on
    "final_rules": Cfg(name="final_rules", ACK_COMMITTED=True, START_NO_SINGLE=True, GRANT=True, GRANT_IN_ETCD=True,
                       RECREATE=True, DEPTH=7, MAXTERM=3),
    "final_rules_norecreate_deep": Cfg(name="final_rules_norecreate_deep", ACK_COMMITTED=True, START_NO_SINGLE=True,
                                       GRANT=True, GRANT_IN_ETCD=True, DEPTH=10, MAXTERM=4),
    "grant_not_renewed": Cfg(name="grant_not_renewed", ACK_COMMITTED=True, GRANT=True, GRANT_IN_ETCD=True,
                             GRANT_RENEWED_PER_TERM=False, DEPTH=9, MAXTERM=4),
    # grant record without a generation: it stands until the worker clears it (never, here)
    "grant_record_absolute": Cfg(name="grant_record_absolute", ACK_COMMITTED=True, GRANT=True,
                                 GRANT_IN_ETCD=True, GRANT_SUPERSEDE=False, DEPTH=10, MAXTERM=3),
    "base3_ackc_deep": Cfg(name="base3_ackc_deep", ACK_COMMITTED=True, DEPTH=11, MAXTERM=4),
}

if __name__ == "__main__":
    names = sys.argv[1:] or list(CONFIGS)
    for n in names:
        run(CONFIGS[n])
