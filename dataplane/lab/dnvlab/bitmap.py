# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Data bitmaps, as the checks read them: the store's used clusters, mapped through the concat's
layout to the regions of each mirror of a slice (mirror/design/CONTRACTS.md 5.7;
mirror/design/DESIGN.md 9.2, 13). The CN agent answers a mirror's data-bitmap request from the
same map (agent/cnagent); the checks compare what a copy took with it.

- Used clusters (a fork RPC; the checks' texts call this read F3):
  bdev_lvol_get_lvstore_used_clusters {lvs_name, start_cluster, max_ranges} gives ranges
  [first, count] of clusters of the store's bdev (the concat), in pages: used_clusters() reads
  them all. Allocated clusters of one lvol (bdev_lvol_get_allocated_clusters, F4 in the checks'
  texts): allocated_clusters().
- Layout: dnv_concat_get's members[] (index, bdev, offset, size; bytes) (concat/design/DESIGN.md
  section 9). Member 0 is the metadata mirror, the data mirrors follow in order.
- Map: member_regions() gives the regions of one member (a mirror whose data is the member's
  bytes [offset, offset + size)) that hold at least one used cluster; member_regions_brute() the
  same cluster by cluster.

The mapping functions are pure; used_clusters() and allocated_clusters() read a target through
a client (rpc.RecordingClient or dnv_rpc.Client).
"""

import collections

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
