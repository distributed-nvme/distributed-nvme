# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Data bitmaps: the store's used clusters, mapped through the concat's layout to the regions
of each mirror of a slice (mirror/design/CONTRACTS.md 5.7; mirror/design/DESIGN.md 9.2, 13).

- Used clusters (a fork RPC; the checks' texts call this read F3):
  bdev_lvol_get_lvstore_used_clusters {lvs_name, start_cluster, max_ranges} gives ranges
  [first, count] of clusters of the store's bdev (the concat), in pages: used_clusters() reads
  them all. Allocated clusters of one lvol (bdev_lvol_get_allocated_clusters, F4 in the checks'
  texts): allocated_clusters().
- Layout: dnv_concat_get's members[] (index, bdev, offset, size; bytes) (concat/design/DESIGN.md
  section 9). Member 0 is the metadata mirror, the data mirrors follow in order.
- Map: member_regions() gives the regions of one member (a mirror whose data is the member's
  bytes [offset, offset + size)) that hold at least one used cluster. The metadata mirror always
  gets every region: the store's metadata region is the whole member.
- Token 0 narrows a resync after a start (give()); a mirror's request is answered with its own
  token by a Responder, whose provider reads the layout and the used clusters only after the
  request (SliceProvider). A superset is always safe (only a copy's length grows), so whatever
  cannot be read (no store loaded yet, no concat, a mirror not in the layout) is answered with
  every region.

The mapping functions are pure; used_clusters(), allocated_clusters(), give(), SliceProvider and
Responder talk to a target through a client (rpc.RecordingClient or dnv_rpc.Client).
"""

import collections
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
import dnv_rpc  # noqa: E402

DEFAULT_MAX_RANGES = 16384      # per page of both reads (the fork's default; at most 65536)

Member = collections.namedtuple('Member', 'index bdev offset size state')
UsedClusters = collections.namedtuple('UsedClusters',
                                      'name cluster_size num_clusters used_clusters ranges pages')
# external: the lvol's external snapshot (an esnap clone's parent), None without one
AllocatedClusters = collections.namedtuple(
    'AllocatedClusters',
    'name alias cluster_size num_clusters allocated_clusters ranges pages external',
    defaults=(None,))


# -- ranges -------------------------------------------------------------------------------------

def normalize_ranges(ranges):
    """Sorted, merged [first, count] ranges (adjacent and overlapping ones joined)."""
    out = []
    for first, count in sorted((int(f), int(c)) for f, c in ranges if int(c) > 0):
        if out and first <= out[-1][0] + out[-1][1]:
            end = max(out[-1][0] + out[-1][1], first + count)
            out[-1][1] = end - out[-1][0]
        else:
            out.append([first, count])
    return out


def ranges_from_clusters(clusters):
    """[first, count] ranges of a set of cluster numbers."""
    out = []
    for c in sorted(set(clusters)):
        if out and c == out[-1][0] + out[-1][1]:
            out[-1][1] += 1
        else:
            out.append([c, 1])
    return out


def clusters_of(ranges):
    """The set of clusters in [first, count] ranges."""
    out = set()
    for first, count in ranges:
        out.update(range(int(first), int(first) + int(count)))
    return out


def cluster_count(ranges):
    return sum(int(c) for _, c in normalize_ranges(ranges))


# -- the map ------------------------------------------------------------------------------------

def member_regions(ranges, offset, size, cluster_size, region_size):
    """Regions of the mirror that is the concat member at [offset, offset + size) holding at
    least one cluster of ranges (clusters of the concat). offset and size are multiples of the
    cluster and of the region."""
    if offset % cluster_size or size % cluster_size or offset % region_size or size % region_size:
        raise ValueError('member (%d, %d) is not aligned to the cluster %d and the region %d'
                         % (offset, size, cluster_size, region_size))
    out = set()
    lo_c, hi_c = offset // cluster_size, (offset + size) // cluster_size
    for first, count in ranges:
        first, count = int(first), int(count)
        a, b = max(first, lo_c), min(first + count, hi_c)
        if a < b:
            out.update(range((a * cluster_size - offset) // region_size,
                             ((b * cluster_size - offset) - 1) // region_size + 1))
    return out


def member_regions_brute(ranges, offset, size, cluster_size, region_size):
    """member_regions() cluster by cluster (the check of the data_bitmap flow)."""
    out = set()
    for c in clusters_of(ranges):
        b = c * cluster_size
        if offset <= b < offset + size:
            out.add((b - offset) // region_size)
    return out


def concat_layout(concat_status):
    """The members of a dnv_concat_get status, in index order."""
    ms = [Member(int(m['index']), m.get('bdev') or '', int(m['offset']), int(m['size']),
                 m.get('state')) for m in concat_status.get('members', [])]
    return sorted(ms, key=lambda m: m.index)


def region_count_of(size, region_size):
    if size % region_size:
        raise ValueError('size %d is not a whole number of regions of %d' % (size, region_size))
    return size // region_size


def slice_regions(ranges, layout, cluster_size, region_size, md_index=0):
    """{member bdev: set of regions} for every member of a slice's concat layout; the metadata
    member (md_index) gets every region."""
    out = {}
    for m in layout:
        n = region_count_of(m.size, region_size)
        if m.index == md_index:
            out[m.bdev] = set(range(n))
        else:
            out[m.bdev] = member_regions(ranges, m.offset, m.size, cluster_size, region_size)
    return out


def bitmap_of(region_count, regions):
    """The bitmap bytes of dnv_mirror_set_data_regions (bit i = byte i // 8, bit i % 8)."""
    if isinstance(regions, range):
        return dnv_rpc.bitmap_from_regions(region_count, regions)
    return dnv_rpc.bitmap_from_regions(region_count, sorted(set(regions)))


def slice_bitmaps(ranges, layout, cluster_size, region_size, md_index=0):
    """{member bdev: (region_count, bitmap bytes)} of slice_regions()."""
    out = {}
    for bdev, regs in slice_regions(ranges, layout, cluster_size, region_size, md_index).items():
        m = next(x for x in layout if x.bdev == bdev)
        n = region_count_of(m.size, region_size)
        out[bdev] = (n, bitmap_of(n, regs))
    return out


# -- reading the used and the allocated clusters ------------------------------------------------

def used_clusters(client, lvs_name, max_ranges=DEFAULT_MAX_RANGES):
    """Every page of bdev_lvol_get_lvstore_used_clusters, read now; ranges merged.
    num_clusters and used_clusters are the last page's (each page is its own instant)."""
    ranges, pages, start, res = [], 0, 0, None
    while True:
        res = client.call('bdev_lvol_get_lvstore_used_clusters',
                          {'lvs_name': lvs_name, 'start_cluster': start, 'max_ranges': max_ranges})
        pages += 1
        ranges.extend(res.get('ranges', []))
        if not res.get('more'):
            break
        start = int(res['next_cluster'])
    return UsedClusters(res.get('name', lvs_name), int(res['cluster_size']),
                        int(res['num_clusters']), int(res['used_clusters']),
                        normalize_ranges(ranges), pages)


def allocated_clusters(client, name, max_ranges=DEFAULT_MAX_RANGES):
    """Every page of bdev_lvol_get_allocated_clusters for the lvol name (UUID, alias or bdev
    name): its clusters (lvol cluster indexes) that hold data."""
    ranges, pages, start, res, first = [], 0, 0, None, None
    while True:
        res = client.call('bdev_lvol_get_allocated_clusters',
                          {'name': name, 'start_cluster': start, 'max_ranges': max_ranges})
        first = first if first is not None else res
        pages += 1
        ranges.extend(res.get('ranges', []))
        if not res.get('more'):
            break
        start = int(res['next_cluster'])
    return AllocatedClusters(res.get('uuid', name), res.get('alias'), int(res['cluster_size']),
                             int(res['num_clusters']), int(res['allocated_clusters']),
                             normalize_ranges(ranges), pages,
                             (first or {}).get('external_snapshot'))


# -- giving bitmaps -----------------------------------------------------------------------------

def give(client, mirror, token, region_count, regions):
    """dnv_mirror_set_data_regions for one mirror (token 0 after a start; else the token of
    the mirror's request). Pieces as dnv_rpc.Client does for a large bitmap."""
    return client.dnv_mirror_set_data_regions(mirror, token, region_count,
                                              bitmap_of(region_count, regions))


def _is_not_found(exc):
    if not isinstance(exc, dnv_rpc.RpcError):
        return False
    msg = (exc.message or '').lower()
    return exc.code in (-19, -2) or 'not found' in msg or 'no such' in msg


class SliceProvider:
    """The regions of a slice's mirror that may hold data, read when called.

    provider(client, status): status is the mirror's dnv_mirror_get object; the provider reads
    the concat's layout and then the store's used clusters with client, and returns the regions
    (a set, or a range for "every region"). md_mirror: the name of the slice's metadata mirror
    (every region, also before the concat exists)."""

    def __init__(self, lvs_name, concat_name, md_mirror=None):
        self.lvs_name = lvs_name
        self.concat_name = concat_name
        self.md_mirror = md_mirror
        self.last = None        # how the last answer was made (for the log and the checks)
        self.last_used = None   # the UsedClusters the last answer was made from (or None)

    def __call__(self, client, status):
        name = status['name']
        n = int(status['region_count'])
        rs = int(status['region_size'])
        self.last_used = None
        if name == self.md_mirror:
            self.last = 'metadata mirror: every region'
            return range(n)
        try:
            concat = client.call('dnv_concat_get', {'name': self.concat_name})
        except dnv_rpc.RpcError as e:
            if not _is_not_found(e):
                raise
            self.last = 'no concat: every region'
            return range(n)
        if isinstance(concat, list):
            concat = concat[0] if concat else None
        layout = concat_layout(concat) if concat else []
        m = next((x for x in layout if x.bdev == name), None)
        if m is None or m.index == 0 or m.size != n * rs:
            self.last = 'not a data member of %s: every region' % self.concat_name
            return range(n)
        try:
            used = used_clusters(client, self.lvs_name)
        except dnv_rpc.RpcError as e:
            if not _is_not_found(e):
                raise
            self.last = 'store %s not listed: every region' % self.lvs_name
            return range(n)
        regs = member_regions(used.ranges, m.offset, m.size, used.cluster_size, rs)
        self.last = 'member %d: %d of %d regions' % (m.index, len(regs), n)
        self.last_used = used
        self.last_member = m
        return regs


class Responder(threading.Thread):
    """Answers every data-bitmap request of one mirror.

    Polls dnv_mirror_get {name} every interval seconds through its own client
    (client_factory(): a new client for this thread, for example the world's
    client(node, actor=rpc.RESPONDER, log_reads=False)); when data_bitmap.wanted is true with a
    token it has not answered, it calls provider(client, status), which reads what it needs
    then, and answers with that token. A refused answer (the token moved on) is recorded in
    errors and the next request is answered. Like the mirror harness's agent.BitmapResponder,
    whose fields it keeps (requests, errors, mirror), with a client the lab records.

    A request record: token, time (the request seen), answered (the answer accepted),
    region_count, regions (how many), region_set (which, sorted), how, legs, and what the
    provider read: used_clusters and ranges (the used clusters as read for the answer; None
    when the answer was every region without a read), member_offset and member_size (the
    mirror's place in the concat), so that a check can compare the answered set with the used
    clusters."""

    def __init__(self, client_factory, mirror, provider, interval=0.1):
        threading.Thread.__init__(self, daemon=True, name='bitmap-%s' % mirror)
        self.client_factory = client_factory
        self.mirror = mirror
        self.provider = provider
        self.interval = interval
        self.requests = []      # {'token', 'time', 'legs', 'regions', 'region_count', 'how'}
        self.errors = []
        self._stop_ev = threading.Event()
        self._answered = set()

    def run(self):
        client = None
        while not self._stop_ev.is_set():
            try:
                if client is None:
                    client = self.client_factory()
                res = client.call('dnv_mirror_get', {'name': self.mirror})
                st = res[0] if isinstance(res, list) else res
                db = (st or {}).get('data_bitmap') or {}
                token = db.get('token')
                if db.get('wanted') and token and token not in self._answered:
                    t_req = time.monotonic()
                    regions = self.provider(client, st)
                    n = int(st['region_count'])
                    give(client, self.mirror, token, n, regions)
                    t_ans = time.monotonic()
                    self._answered.add(token)
                    used = getattr(self.provider, 'last_used', None)
                    mem = getattr(self.provider, 'last_member', None) if used else None
                    self.requests.append({
                        'token': token, 'time': t_req, 'answered': t_ans, 'region_count': n,
                        'regions': len(regions), 'region_set': sorted(regions),
                        'how': getattr(self.provider, 'last', None),
                        'used_clusters': None if used is None else used.used_clusters,
                        'ranges': None if used is None else [list(x) for x in used.ranges],
                        'member_offset': None if mem is None else mem.offset,
                        'member_size': None if mem is None else mem.size,
                        'legs': [(lg.get('slot'), lg.get('bdev'), lg.get('state'),
                                  (lg.get('fill') or {}).get('mode'))
                                 for lg in st.get('legs', [])]})
            except Exception as e:  # noqa: BLE001 - keep answering; a check reads errors
                msg = '%s: %s' % (type(e).__name__, getattr(e, 'message', None) or e)
                if not self.errors or self.errors[-1] != msg:
                    self.errors.append(msg)
                if not isinstance(e, dnv_rpc.RpcError):
                    try:
                        if client is not None:
                            client.close()
                    except Exception:  # noqa: BLE001
                        pass
                    client = None
            self._stop_ev.wait(self.interval)
        if client is not None:
            client.close()

    def stop(self, timeout=5.0):
        self._stop_ev.set()
        if self.is_alive():
            self.join(timeout)
