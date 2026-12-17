# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""A node's local store: the files an agent keeps of its own, as main's agents keep theirs.

One folder per node (<case folder>/nodes/<node>/), one file per object, named by kind as main's
local store names them, so that a case can delete one file (the term file alone, say):

  file                                 node  content
  dn-{c}-{dn}.json                     DN    the SyncupDn, with its revision
  side-{c}-{dn}-{sp}-{side}.json       DN    a SyncupSide
  fence-{c}-{dn}-{sp}.json             DN    {"term": t, "host": <cntlr host NQN>}: the stored term
  cn-{c}-{cn}.json                     CN    the SyncupCn
  cntlr-{c}-{cn}-{sp}-{cntlr}.json     CN    a SyncupCntlr
  term-{c}-{cn}-{sp}-{cntlr}           CN    {"term": t}, written before anything is built under t
  made-{c}-{cn}-{sp}.json              CN    objects this node made and reported:
                                             {"groups": [...], "stores": [...], "lvols": [...],
                                             "snapshots": {td: term}}
  torn-{c}-{cn}-{sp}-{td}.json         CN    a snapshot's intent and what a torn delete found
                                             (a record for people, read by no decision)
  seen.json                            both  first-seen times of orphans, for the sweep's grace

Rules:
- Every write is atomic and durable: a temporary file, fsync, rename, fsync of the folder.
- Revision gate: a syncup with a lower revision than the held one is refused and changes
  nothing; an equal one is applied again; a higher one replaces it.
- Term gate (CN): a SyncupCntlr whose term is below the term file's is refused; raise_term()
  writes a higher term before any RPC of the converge.
- Fence record (DN): fence_decision() says what a fence for (term, host) must do given the
  stored record; the record is written before any RPC of the fence.

Rows: an agent reports one row per object, {object, status, text, time}, status one of ok,
missing, pending, error (Rows collects them).
"""

import json
import math
import os
import time

from . import names

ROW_STATUSES = ('ok', 'missing', 'pending', 'error')


class Refused(Exception):
    """A syncup, term or fence refused by a gate; nothing was changed."""

    def __init__(self, what, reason, held=None, given=None):
        Exception.__init__(self, '%s refused: %s (held %r, given %r)' % (what, reason, held, given))
        self.what = what
        self.reason = reason
        self.held = held
        self.given = given


# -- atomic files -------------------------------------------------------------------------------

def fsync_dir(folder):
    fd = os.open(folder, os.O_RDONLY | getattr(os, 'O_DIRECTORY', 0))
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def atomic_write_json(path, obj):
    """Write obj as JSON to path: a temporary file, fsync, rename, fsync of the folder."""
    folder = os.path.dirname(os.path.abspath(path))
    os.makedirs(folder, exist_ok=True)
    tmp = '%s.tmp.%d' % (path, os.getpid())
    with open(tmp, 'w') as f:
        json.dump(obj, f, indent=1, sort_keys=True)
        f.write('\n')
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)
    fsync_dir(folder)


def read_json(path, default=None):
    try:
        with open(path) as f:
            return json.load(f)
    except FileNotFoundError:
        return default


# -- rows ---------------------------------------------------------------------------------------

def row(obj, status, text=''):
    """One report row."""
    if status not in ROW_STATUSES:
        raise ValueError('row status %r' % (status,))
    return {'object': obj, 'status': status, 'text': text, 'time': round(time.time(), 3)}


class Rows(list):
    """The rows of one converge pass."""

    def ok(self, obj, text=''):
        self.append(row(obj, 'ok', text))

    def missing(self, obj, text=''):
        self.append(row(obj, 'missing', text))

    def pending(self, obj, text=''):
        self.append(row(obj, 'pending', text))

    def error(self, obj, text=''):
        self.append(row(obj, 'error', text))

    def all_ok(self):
        return all(r['status'] == 'ok' for r in self)

    def problems(self):
        return [r for r in self if r['status'] != 'ok']

    def of(self, obj):
        return [r for r in self if r['object'] == obj]

    def summary(self):
        out = {}
        for r in self:
            out[r['status']] = out.get(r['status'], 0) + 1
        return out


# -- the store ----------------------------------------------------------------------------------

def _h(i):
    return names.hex16(names.id_of(i))


class NodeStore:
    """The files of one node in folder. cluster: the cluster id (int or 16 hex digits)."""

    def __init__(self, folder, cluster, node_name=None):
        self.folder = folder
        self.cluster = names.id_of(cluster)
        self.node_name = node_name or os.path.basename(folder.rstrip(os.sep))
        os.makedirs(folder, exist_ok=True)

    def __repr__(self):
        return '%s(%s)' % (type(self).__name__, self.node_name)

    def path(self, fname):
        return os.path.join(self.folder, fname)

    def write(self, fname, obj):
        atomic_write_json(self.path(fname), obj)

    def read(self, fname, default=None):
        return read_json(self.path(fname), default)

    def exists(self, fname):
        return os.path.exists(self.path(fname))

    def delete(self, fname):
        """Remove a file (and sync the folder); False if it was not there."""
        try:
            os.unlink(self.path(fname))
        except FileNotFoundError:
            return False
        fsync_dir(self.folder)
        return True

    def files(self, prefix=''):
        try:
            return sorted(n for n in os.listdir(self.folder)
                          if n.startswith(prefix) and '.tmp.' not in n)
        except FileNotFoundError:
            return []

    def wipe(self):
        """Delete every file of the node (a case that loses the node's local store)."""
        for n in self.files():
            os.unlink(self.path(n))
        fsync_dir(self.folder)

    # -- the revision gate ----------------------------------------------------------------------

    def put_syncup(self, fname, syncup, what=None):
        """Apply a syncup to its file under the revision gate. Returns 'new', 'same' (equal
        revision: applied again) or 'newer'; raises Refused for a lower revision."""
        rev = int(syncup['revision'])
        held = self.read(fname)
        if held is not None and int(held.get('revision', 0)) > rev:
            raise Refused(what or fname, 'lower revision', int(held['revision']), rev)
        self.write(fname, syncup)
        if held is None:
            return 'new'
        return 'same' if int(held.get('revision', 0)) == rev else 'newer'

    # -- first-seen times (the sweep's grace; SPDK keeps no creation time) ---------------------

    SEEN = 'seen.json'

    def seen(self):
        return self.read(self.SEEN, {})

    def first_seen(self, key, now=None):
        """The time key (an orphan's name) was first seen; recorded now if new."""
        d = self.seen()
        if key not in d:
            # floored, never later than now: a time rounded up would put the key's
            # first sight after a later pass's now, and a grace of 0 would not be past
            d[key] = math.floor((time.time() if now is None else now) * 1000) / 1000
            self.write(self.SEEN, d)
        return d[key]

    def past_grace(self, key, grace_s, now=None):
        """True once key was first seen more than grace_s seconds ago (records it if new)."""
        now = time.time() if now is None else now
        return now - self.first_seen(key, now) > grace_s

    def forget(self, keys=None, keep=None):
        """Drop first-seen times: of keys, or of every key not in keep."""
        d = self.seen()
        if keys is not None:
            nd = {k: v for k, v in d.items() if k not in set(keys)}
        elif keep is not None:
            nd = {k: v for k, v in d.items() if k in set(keep)}
        else:
            nd = {}
        if nd != d:
            self.write(self.SEEN, nd)


class DnStore(NodeStore):
    """A DN agent's files."""

    def __init__(self, folder, cluster, dn, node_name=None):
        NodeStore.__init__(self, folder, cluster, node_name)
        self.dn = names.id_of(dn)

    def _k(self):
        return '%s-%s' % (_h(self.cluster), _h(self.dn))

    # the DN
    def dn_file(self):
        return 'dn-%s.json' % self._k()

    def put_dn(self, syncup):
        return self.put_syncup(self.dn_file(), syncup, 'SyncupDn')

    def get_dn(self):
        return self.read(self.dn_file())

    # sides
    def side_file(self, sp, side):
        return 'side-%s-%s-%s.json' % (self._k(), _h(sp), _h(side))

    def put_side(self, syncup):
        return self.put_syncup(self.side_file(syncup['sp'], syncup['side']), syncup, 'SyncupSide')

    def get_side(self, sp, side):
        return self.read(self.side_file(sp, side))

    def sides(self):
        """Every SyncupSide held, in file order."""
        return [self.read(n) for n in self.files('side-%s-' % self._k())]

    def drop_side(self, sp, side):
        return self.delete(self.side_file(sp, side))

    # fence records
    def fence_file(self, sp):
        return 'fence-%s-%s.json' % (self._k(), _h(sp))

    def fence(self, sp):
        """The stored fence record {"term", "host"} of pool sp, or None."""
        return self.read(self.fence_file(sp))

    def fences(self):
        """{sp (16 hex digits): record} of every pool with a stored fence."""
        out = {}
        prefix = 'fence-%s-' % self._k()
        for n in self.files(prefix):
            out[n[len(prefix):-len('.json')]] = self.read(n)
        return out

    def write_fence(self, sp, term, host):
        """Store {"term", "host"} for pool sp (synced): before any RPC of a fence."""
        self.write(self.fence_file(sp), {'term': int(term), 'host': host})

    def drop_fence(self, sp):
        return self.delete(self.fence_file(sp))


def fence_decision(record, term, host):
    """What a fence of a pool for (term, host) does, given the stored record ({"term", "host"}
    or None):

      'refuse_lower'  term below the stored one (FenceError)
      'refuse_other'  the stored term with another host: one term, one primary (FenceError)
      'idempotent'    the stored term and host: no remove of host; poll the other hosts only
      'self'          a higher term with the stored host (the same cntlr promoted again): its
                      host is removed too and added back once its earlier controllers are gone
      'new'           a higher term with another host (or nothing stored)
    """
    if record is None:
        return 'new'
    t0, h0 = int(record.get('term', 0)), record.get('host')
    if term < t0:
        return 'refuse_lower'
    if term == t0:
        return 'idempotent' if host == h0 else 'refuse_other'
    return 'self' if host == h0 else 'new'


class CnStore(NodeStore):
    """A CN agent's files."""

    def __init__(self, folder, cluster, cn, node_name=None):
        NodeStore.__init__(self, folder, cluster, node_name)
        self.cn = names.id_of(cn)

    def _k(self):
        return '%s-%s' % (_h(self.cluster), _h(self.cn))

    # the CN
    def cn_file(self):
        return 'cn-%s.json' % self._k()

    def put_cn(self, syncup):
        return self.put_syncup(self.cn_file(), syncup, 'SyncupCn')

    def get_cn(self):
        return self.read(self.cn_file())

    # cntlrs
    def cntlr_file(self, sp, cntlr):
        return 'cntlr-%s-%s-%s.json' % (self._k(), _h(sp), _h(cntlr))

    def put_cntlr(self, syncup):
        """Apply a SyncupCntlr under the term gate (refused if its term is below the term
        file's) and the revision gate."""
        sp, cntlr, t = syncup['sp'], syncup['cntlr'], int(syncup['term'])
        held_t = self.term(sp, cntlr)
        if held_t is not None and t < held_t:
            raise Refused('SyncupCntlr', 'lower term', held_t, t)
        return self.put_syncup(self.cntlr_file(sp, cntlr), syncup, 'SyncupCntlr')

    def get_cntlr(self, sp, cntlr):
        return self.read(self.cntlr_file(sp, cntlr))

    def cntlrs(self):
        """Every SyncupCntlr held."""
        return [self.read(n) for n in self.files('cntlr-%s-' % self._k())]

    def drop_cntlr(self, sp, cntlr):
        return self.delete(self.cntlr_file(sp, cntlr))

    # terms
    def term_file(self, sp, cntlr):
        return 'term-%s-%s-%s' % (self._k(), _h(sp), _h(cntlr))

    def term(self, sp, cntlr):
        """The stored term of (sp, cntlr), or None (no file: a term this node cannot prove)."""
        d = self.read(self.term_file(sp, cntlr))
        return None if d is None else int(d['term'])

    def raise_term(self, sp, cntlr, term):
        """The converge's first step: refuse a term below the stored one; write a higher one
        (synced) before any RPC. Returns the term held before (None if none)."""
        held = self.term(sp, cntlr)
        if held is not None and term < held:
            raise Refused('term', 'lower term', held, term)
        if held is None or term > held:
            self.write(self.term_file(sp, cntlr), {'term': int(term)})
        return held

    def drop_term(self, sp, cntlr):
        return self.delete(self.term_file(sp, cntlr))

    # objects made and reported
    MADE_KINDS = ('groups', 'stores', 'lvols')

    def made_file(self, sp):
        return 'made-%s-%s.json' % (self._k(), _h(sp))

    def made(self, sp):
        d = self.read(self.made_file(sp)) or {}
        return {k: list(d.get(k, [])) for k in self.MADE_KINDS}

    def add_made(self, sp, kind, name):
        """Record (synced) that this node made object name of kind ('groups', 'stores',
        'lvols'), before it builds on it."""
        if kind not in self.MADE_KINDS:
            raise ValueError('made kind %r' % (kind,))
        d = self.read(self.made_file(sp)) or {}     # the other keys kept (the snapshots)
        lst = list(d.get(kind, []))
        if name not in lst:
            d[kind] = lst + [name]
            self.write(self.made_file(sp), d)

    def drop_made(self, sp, kind=None, name=None):
        """Forget one object, or every object of sp (kind None)."""
        if kind is None:
            return self.delete(self.made_file(sp))
        d = self.read(self.made_file(sp)) or {}
        lst = list(d.get(kind, []))
        if name in lst:
            lst.remove(name)
            d[kind] = lst
            self.write(self.made_file(sp), d)
        return True

    # snapshot volumes made: {"snapshots": {td: term}} in the same file. A snapshot volume
    # is noted once for every slice together, after every clone exists and the take's window
    # was verified; the note counts only while the cntlr's term is still the one written.
    def snapshots_made(self, sp):
        """{td (16 hex digits): term} of the snapshot volumes this node noted made."""
        d = self.read(self.made_file(sp)) or {}
        return {k: int(v) for k, v in (d.get('snapshots') or {}).items()}

    def add_snapshot_made(self, sp, td, term):
        """Note (synced, one write) that snapshot volume td was made under term."""
        d = self.read(self.made_file(sp)) or {}
        snaps = dict(d.get('snapshots') or {})
        snaps[_h(td)] = int(term)
        d['snapshots'] = snaps
        self.write(self.made_file(sp), d)

    def drop_snapshot_made(self, sp, td):
        d = self.read(self.made_file(sp)) or {}
        snaps = dict(d.get('snapshots') or {})
        if snaps.pop(_h(td), None) is not None:
            d['snapshots'] = snaps
            self.write(self.made_file(sp), d)
        return True

    # snapshot intents
    def torn_file(self, sp, td):
        return 'torn-%s-%s-%s.json' % (self._k(), _h(sp), _h(td))

    def torn(self, sp, td):
        return self.read(self.torn_file(sp, td))

    def put_torn(self, sp, td, obj):
        self.write(self.torn_file(sp, td), obj)

    def drop_torn(self, sp, td):
        return self.delete(self.torn_file(sp, td))

    def torns(self):
        return [self.read(n) for n in self.files('torn-%s-' % self._k())]
